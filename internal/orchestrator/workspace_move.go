package orchestrator

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"slices"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
)

func (e *Engine) MoveThreadWorkspace(ctx context.Context, cmd domain.ThreadWorkspaceMoveCommand) (domain.CommandReceipt, error) {
	target, destination, cwdChanged, preflightErr := e.prepareWorkspaceMove(ctx, cmd)
	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdThreadWorkspaceMove, func(change *threadChange) error {
		if preflightErr != nil {
			return preflightErr
		}
		thread := change.proj.Thread
		if thread.DeletedAt != nil {
			return ErrThreadDeleted
		}
		if thread.ProjectID != cmd.ExpectedProjectID || thread.WorktreePath != cmd.ExpectedWorktreePath {
			return policyErr(ErrCommandRejected, cmd.CommandID, cmd.ThreadID, "", "", "the thread's workspace changed, so the move was not applied")
		}
		if thread.ArchivedAt != nil || thread.Lineage.IsDelegatedTask() {
			return policyErr(ErrCommandRejected, cmd.CommandID, cmd.ThreadID, "", "", "only active threads outside a delegated task can change workspace")
		}
		if blocker := workspaceMoveBlocker(change.proj); blocker != "" {
			return policyErr(ErrActiveRunInProgress, cmd.CommandID, cmd.ThreadID, "", "", "cannot move the thread while "+blocker)
		}
		worktreePath := ""
		if cmd.WorktreePath != "" {
			worktreePath = destination
		}
		if !cwdChanged && target.ID == thread.ProjectID && worktreePath == thread.WorktreePath {
			return nil
		}
		payload := ThreadMetadataUpdatedPayload{
			ProjectID:     &target.ID,
			WorktreePath:  &worktreePath,
			WorktreeOwned: thread.WorktreeOwned && !cwdChanged && worktreePath != "",
		}
		if cwdChanged {
			noBranch := ""
			payload.Branch = &noBranch
			payload.StaleCheckpointIDs = checkpointIDs(change.proj.Checkpoints)
		}
		if err := change.emit(domain.EventThreadMetadataUpdated, payload, nil, nil); err != nil {
			return err
		}
		change.addEffect(cmd.CommandID, domain.OutboxEffectRequest{
			Type:   domain.EffectProviderSessionDetach,
			Reason: "Workspace changed",
		})
		return nil
	})
}

func (e *Engine) prepareWorkspaceMove(ctx context.Context, cmd domain.ThreadWorkspaceMoveCommand) (domain.Project, string, bool, error) {
	target, found, err := e.store.Projects().Get(ctx, cmd.ProjectID, false)
	if err != nil {
		return domain.Project{}, "", false, err
	}
	if !found || target.ArchivedAt != nil {
		return domain.Project{}, "", false, fmt.Errorf("%w: %s", ErrProjectNotFound, cmd.ProjectID)
	}
	expected, _, err := e.store.Projects().Get(ctx, cmd.ExpectedProjectID, true)
	if err != nil {
		return domain.Project{}, "", false, err
	}
	destination, err := existingDirectory(cmp.Or(cmd.WorktreePath, target.WorkspaceRoot))
	if err != nil {
		return domain.Project{}, "", false, fmt.Errorf("%w: destination directory: %v", ErrCommandRejected, err)
	}
	currentDir, err := checkpoint.CanonicalizePath(cmp.Or(cmd.ExpectedWorktreePath, expected.WorkspaceRoot))
	return target, destination, err != nil || currentDir != destination, nil
}

func checkpointIDs(checkpoints []domain.Checkpoint) []domain.CheckpointID {
	ids := make([]domain.CheckpointID, 0, len(checkpoints))
	for _, cp := range checkpoints {
		ids = append(ids, cp.ID)
	}
	return ids
}

func workspaceMoveBlocker(proj *domain.ThreadProjection) string {
	if busy := busyReason(proj); busy != "" {
		return busy
	}
	if slices.ContainsFunc(proj.Runs, func(run domain.Run) bool { return !domain.IsRunTerminal(run.Status) }) ||
		slices.ContainsFunc(proj.RuntimeRequests, func(req domain.RuntimeRequest) bool { return req.Status == domain.RuntimeRequestPending }) {
		return "unfinished work or a pending request"
	}
	if len(proj.Thread.BackgroundWaits) > 0 {
		return "background work is still running"
	}
	return ""
}

func existingDirectory(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", path)
	}
	return checkpoint.CanonicalizePath(path)
}
