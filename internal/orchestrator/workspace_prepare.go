package orchestrator

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/proc"
)

func isSetupScript(script domain.ProjectScript) bool {
	return script.Setup && strings.TrimSpace(script.Command) != ""
}

func (e *Workspaces) handleWorkspacePrepare(ctx context.Context, eff domain.OutboxEffect) error {
	if eff.Request.RunID == nil {
		proj, project, found, err := e.liveThreadProject(ctx, eff.ThreadID)
		if err != nil || !found {
			return err
		}
		failure, err := e.runSetupScripts(ctx, eff.ThreadID, nil, proj.Thread.WorktreePath, project, string(eff.ID))
		if err != nil {
			return err
		}
		if failure != "" {
			return errors.New(failure)
		}
		return nil
	}
	runID := *eff.Request.RunID
	prepCtx, cancel := context.WithCancel(ctx)
	defer e.worker.registerStartCancel(eff.ThreadID, runID, cancel)()

	proj, project, found, err := e.liveThreadProject(ctx, eff.ThreadID)
	if err != nil || !found {
		return err
	}
	run := findRun(&proj, runID)
	if run == nil || run.Status != domain.RunStatusPreparing || run.WorkspacePreparation == nil {
		return nil
	}
	if interruptRequested(&proj, runID) {
		e.runsService.settleCancelledStart(ctx, eff, runID)
		return nil
	}
	failure, err := e.prepareWorkspace(prepCtx, eff, proj.Thread, *run, project)
	switch {
	case prepCtx.Err() != nil && ctx.Err() == nil:
		e.runsService.settleCancelledStart(ctx, eff, runID)
		return nil
	case err != nil:
		return err
	case failure != "":
		return e.failPreparedRun(ctx, eff.ThreadID, domain.CommandID("cmd_prepare_fail_"+string(eff.ID)), runID, failure)
	default:
		return e.releasePreparedRun(ctx, eff, runID)
	}
}

func (e *Workspaces) liveThreadProject(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, domain.Project, bool, error) {
	proj, ok, err := e.threadsService.GetThreadProjection(ctx, threadID)
	if err != nil || !ok || proj.Thread.DeletedAt != nil {
		return proj, domain.Project{}, false, err
	}
	project, found, err := e.store.Projects().Get(ctx, proj.Thread.ProjectID, true)
	switch {
	case err != nil:
		return proj, project, false, err
	case !found:
		return proj, project, false, fmt.Errorf("%w: %s", ErrProjectNotFound, proj.Thread.ProjectID)
	}
	return proj, project, true, nil
}

func (e *Workspaces) prepareWorkspace(ctx context.Context, eff domain.OutboxEffect, thread domain.AppThread, run domain.Run, project domain.Project) (string, error) {
	cwd, failure, err := e.prepareWorktree(ctx, eff, thread, run, project)
	if failure != "" || err != nil || !run.WorkspacePreparation.RunSetup {
		return failure, err
	}
	return e.runSetupScripts(ctx, thread.ID, &run.ID, cwd, project, string(eff.ID))
}

func (e *Workspaces) prepareWorktree(ctx context.Context, eff domain.OutboxEffect, thread domain.AppThread, run domain.Run, project domain.Project) (string, string, error) {
	prep := *run.WorkspacePreparation
	if prep.Phase != domain.PreparationPhaseWorktree {
		return thread.WorktreePath, "", nil
	}
	started := domain.TurnItem{
		ID:       domain.TurnItemID("prepare_worktree_" + string(eff.ID)),
		Type:     domain.TurnItemCommandExecution,
		ThreadID: thread.ID,
		RunID:    &run.ID,
		Status:   domain.TurnItemStatusRunning,
		Title:    "Create worktree",
	}
	if err := e.recordPreparationItem(ctx, domain.CommandID("cmd_prepare_worktree_start_"+string(eff.ID)), started); err != nil {
		return "", "", err
	}
	doneID := domain.CommandID("cmd_prepare_worktree_done_" + string(eff.ID))
	planned := plannedWorkspaceFromThread(project, thread, e.worktreeCache)
	ws, createErr := planned.create(ctx, prep.BaseRef)
	if ctx.Err() != nil {
		return "", "", errors.Join(ctx.Err(), ws.discard(ctx))
	}
	if createErr != nil {
		failed := started
		failed.Status, failed.Output = domain.TurnItemStatusFailed, createErr.Error()
		return "", createErr.Error(), e.recordPreparationItem(ctx, doneID, failed)
	}
	created := started
	created.Status, created.Output = domain.TurnItemStatusCompleted, fmt.Sprintf("Created %s on branch %s", ws.worktreePath, ws.branch)
	_, err := e.amendLiveThread(ctx, thread.ID, doneID, domain.CmdWorkspacePrepare, func(change *threadChange) error {
		branch, path := ws.branch, ws.worktreePath
		repoWTs := slices.Clone(ws.repoWorktrees)
		if err := change.emit(domain.EventThreadMetadataUpdated, ThreadMetadataUpdatedPayload{
			Branch:        &branch,
			WorktreePath:  &path,
			WorktreeOwned: true,
			RepoWorktrees: &repoWTs,
		}, nil, nil); err != nil {
			return err
		}
		if err := change.emitItem(stampedItem(created, change.now)); err != nil {
			return err
		}
		current := findRun(change.proj, run.ID)
		if current == nil || current.WorkspacePreparation == nil {
			return nil
		}
		advanced := *current
		advanced.WorkspacePreparation = &domain.RunPreparation{Phase: domain.PreparationPhaseSetup, WorktreePath: ws.worktreePath, BaseRef: prep.BaseRef, RunSetup: prep.RunSetup}
		return change.emit(domain.EventRunUpdated, advanced, &advanced.ID, advanced.RootNodeID)
	})
	if err != nil {
		return "", "", errors.Join(err, ws.discard(ctx))
	}
	return ws.worktreePath, "", nil
}

func (e *Workspaces) runSetupScripts(ctx context.Context, threadID domain.ThreadID, runID *domain.RunID, cwd string, project domain.Project, key string) (string, error) {
	resolved, err := resolveEffectiveScripts(project, isSetupScript)
	if err != nil {
		return err.Error(), nil
	}
	proj, _, err := e.threadsService.GetThreadProjection(ctx, threadID)
	if err != nil {
		return "", err
	}
	for index, entry := range resolved {
		script := entry.ProjectScript
		if !isSetupScript(script) {
			continue
		}
		step := fmt.Sprintf("%s_%d", key, index)
		itemID := domain.TurnItemID("setup_script_" + step)
		replayed := findByID(proj.TurnItems, itemID, func(item domain.TurnItem) domain.TurnItemID { return item.ID })
		if replayed != nil && replayed.Status == domain.TurnItemStatusFailed {
			return setupFailure(script, *replayed), nil
		}
		if replayed != nil && replayed.Status == domain.TurnItemStatusCompleted {
			continue
		}
		started := domain.TurnItem{
			ID:       itemID,
			Type:     domain.TurnItemCommandExecution,
			ThreadID: threadID,
			RunID:    runID,
			Status:   domain.TurnItemStatusRunning,
			Title:    strings.TrimSpace(script.Name),
			Command:  script.Command,
		}
		if err := e.recordPreparationItem(ctx, domain.CommandID("cmd_setup_script_start_"+step), started); err != nil {
			return "", err
		}
		if script.Async {
			finished := e.startAsyncSetupScript(threadID, cwd, script, started)
			if err := e.recordPreparationItem(ctx, domain.CommandID("cmd_setup_script_done_"+step), finished); err != nil {
				return "", err
			}
			if finished.Status == domain.TurnItemStatusFailed {
				return setupFailure(script, finished), nil
			}
			continue
		}
		finished := runProjectScript(ctx, cwd, started)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err := e.recordPreparationItem(ctx, domain.CommandID("cmd_setup_script_done_"+step), finished); err != nil {
			return "", err
		}
		if finished.Status == domain.TurnItemStatusFailed {
			return setupFailure(script, finished), nil
		}
	}
	return "", nil
}

func (e *Workspaces) startAsyncSetupScript(threadID domain.ThreadID, cwd string, script domain.ProjectScript, started domain.TurnItem) domain.TurnItem {
	cmd := exec.Command("sh", "-c", script.Command)
	cmd.Dir = cwd
	output := &proc.CappedBuffer{Limit: projectScriptOutputLimit}
	cmd.Stdout, cmd.Stderr = output, output
	mp, err := proc.StartGroup(cmd)
	finished := started
	if err != nil {
		finished.Status = domain.TurnItemStatusFailed
		finished.Output = err.Error()
		return finished
	}
	e.trackBackgroundProcess(threadID, &trackedScriptProcess{
		name:         strings.TrimSpace(script.Name),
		command:      script.Command,
		stopOnSettle: script.StopOnSettle,
		proc:         mp,
	})
	finished.Status = domain.TurnItemStatusCompleted
	finished.ExitCode = new(0)
	finished.Output = fmt.Sprintf("Started async setup script (pid %d)", mp.PID())
	return finished
}

func setupFailure(script domain.ProjectScript, finished domain.TurnItem) string {
	reason := fmt.Sprintf("setup script %q %s", cmp.Or(strings.TrimSpace(script.Name), script.Command), scriptOutcome(finished.ExitCode))
	lines := strings.Split(strings.TrimSpace(finished.Output), "\n")
	if last := strings.TrimSpace(lines[len(lines)-1]); last != "" && (finished.ExitCode == nil || len(finished.Output) < projectScriptOutputLimit) {
		return reason + ": " + last
	}
	return reason
}

func scriptOutcome(exitCode *int) string {
	if exitCode == nil {
		return "failed"
	}
	return fmt.Sprintf("exited with status %d", *exitCode)
}

func stampedItem(item domain.TurnItem, now time.Time) domain.TurnItem {
	stamped := item
	stamped.UpdatedAt = now
	if item.Status != domain.TurnItemStatusRunning {
		stamped.CompletedAt = &now
	}
	return stamped
}

func (e *Workspaces) recordPreparationItem(ctx context.Context, cmdID domain.CommandID, item domain.TurnItem) error {
	_, err := e.amendThread(ctx, item.ThreadID, cmdID, domain.CmdWorkspacePrepare, func(change *threadChange) error {
		if change.proj.Thread.DeletedAt != nil {
			return nil
		}
		return change.emitItem(stampedItem(item, change.now))
	})
	return err
}

func (e *Workspaces) failPreparedRun(ctx context.Context, threadID domain.ThreadID, cmdID domain.CommandID, runID domain.RunID, failure string) error {
	_, err := e.amendThread(ctx, threadID, cmdID, domain.CmdWorkspacePrepare, func(change *threadChange) error {
		run := findRun(change.proj, runID)
		if change.proj.Thread.DeletedAt != nil || run == nil || run.Status != domain.RunStatusPreparing {
			return nil
		}
		reason := "Workspace preparation failed: " + failure
		return e.policy.concludeRun(change, runID, runOutcome{
			status:  domain.RunStatusFailed,
			reason:  reason,
			failure: &domain.ProviderFailure{Class: domain.FailureClassValidationError, Message: reason},
		})
	})
	return err
}

func (e *Workspaces) releasePreparedRun(ctx context.Context, eff domain.OutboxEffect, runID domain.RunID) error {
	cmdID := domain.CommandID("cmd_prepare_release_" + string(eff.ID))
	_, err := e.amendThread(ctx, eff.ThreadID, cmdID, domain.CmdWorkspacePrepare, func(change *threadChange) error {
		run := findRun(change.proj, runID)
		if change.proj.Thread.DeletedAt != nil || run == nil || run.Status != domain.RunStatusPreparing {
			return nil
		}
		released := *run
		released.Status, released.WorkspacePreparation = domain.RunStatusStarting, nil
		if err := change.emit(domain.EventRunUpdated, released, &released.ID, released.RootNodeID); err != nil {
			return err
		}
		change.addEffect(cmdID, domain.OutboxEffectRequest{Type: domain.EffectProviderTurnStart, RunID: &released.ID, MessageID: &released.UserMessageID})
		return nil
	})
	return err
}

func (e *Workspaces) retryPreparedRun(ctx context.Context, cmd domain.PreparedRunRetryCommand) (domain.CommandReceipt, error) {
	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdPreparedRunRetry, func(change *threadChange) error {

		return e.policy.DecidePreparedRunRetry(change, cmd)
	})
}

func (p CommandPolicy) DecidePreparedRunRetry(change *threadChange, cmd domain.PreparedRunRetryCommand) error {
	cmdID := change.cmdID

	if err := queueableThread(*change.proj); err != nil {
		return err
	}
	run, retriable := change.proj.PreparationToRetry()
	if !retriable {
		return policyErr(ErrCommandRejected, cmdID, cmd.ThreadID, "", "", "the thread has no failed workspace preparation to retry")
	}
	if active := p.ActiveRun(change.proj); active != nil {
		return policyErr(ErrActiveRunInProgress, cmdID, cmd.ThreadID, "", "", fmt.Sprintf("run %s is %s", active.ID, active.Status))
	}
	return reopenPreparedRun(change, cmdID, run)
}

func reopenPreparedRun(change *threadChange, cmdID domain.CommandID, run domain.Run) error {
	for _, item := range slices.Clone(change.proj.TurnItems) {
		if item.Type != domain.TurnItemRunInterruptRequest || item.RunID == nil || *item.RunID != run.ID || item.Status == domain.TurnItemStatusCancelled {
			continue
		}
		withdrawn := item
		withdrawn.Status, withdrawn.UpdatedAt = domain.TurnItemStatusCancelled, change.now
		if err := change.emitItem(withdrawn); err != nil {
			return err
		}
	}
	if attempt := findByID(change.proj.Attempts, *run.ActiveAttemptID, func(a domain.RunAttempt) domain.RunAttemptID { return a.ID }); attempt != nil {
		reopened := *attempt
		reopened.Status, reopened.CompletedAt = domain.RunAttemptStatusPending, nil
		if err := change.emit(domain.EventRunAttemptUpdated, reopened, &run.ID, &reopened.RootNodeID); err != nil {
			return err
		}
	}
	if node := findByID(change.proj.Nodes, *run.RootNodeID, func(n domain.ExecutionNode) domain.NodeID { return n.ID }); node != nil {
		reopened := *node
		reopened.Status, reopened.CompletedAt = domain.NodeStatusPending, nil
		if err := change.emit(domain.EventNodeUpdated, reopened, &run.ID, &reopened.ID); err != nil {
			return err
		}
	}
	reopened := run
	reopened.Status, reopened.CompletedAt, reopened.RecoveryNote = domain.RunStatusPreparing, nil, ""
	if err := change.emit(domain.EventRunUpdated, reopened, &reopened.ID, reopened.RootNodeID); err != nil {
		return err
	}
	if err := releaseQueue(change); err != nil {
		return err
	}
	change.addEffect(cmdID, domain.OutboxEffectRequest{Type: domain.EffectWorkspacePrepare, RunID: &run.ID, MessageID: &run.UserMessageID})
	return nil
}
