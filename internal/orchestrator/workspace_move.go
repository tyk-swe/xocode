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

func (e *Workspaces) moveThreadWorkspace(ctx context.Context, cmd domain.ThreadWorkspaceMoveCommand) (domain.CommandReceipt, error) {
	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdThreadWorkspaceMove, func(change *threadChange) error {
		target, destination, cwdChanged, err := e.prepareWorkspaceMove(ctx, cmd)
		if err != nil {
			return err
		}

		return e.policy.DecideThreadWorkspaceMove(change, cmd, target, destination, cwdChanged)
	})
}

func (p CommandPolicy) DecideThreadWorkspaceMove(change *threadChange, cmd domain.ThreadWorkspaceMoveCommand, target domain.Project, destination string, cwdChanged bool) error {
	thread := change.proj.Thread
	if thread.DeletedAt != nil {
		return ErrThreadDeleted
	}
	if thread.ProjectID != cmd.ExpectedProjectID || thread.WorktreePath != cmd.ExpectedWorktreePath {
		return policyErr(ErrCommandRejected, change.cmdID, cmd.ThreadID, "", "", "the thread's workspace changed, so the move was not applied")
	}
	if thread.ArchivedAt != nil || thread.Lineage.IsDelegatedTask() {
		return policyErr(ErrCommandRejected, change.cmdID, cmd.ThreadID, "", "", "only active threads outside a delegated task can change workspace")
	}
	if blocker := workspaceMoveBlocker(change.proj); blocker != "" {
		return policyErr(ErrActiveRunInProgress, change.cmdID, cmd.ThreadID, "", "", "cannot move the thread while "+blocker)
	}
	worktreePath := ""
	if cmd.WorktreePath != "" {
		worktreePath = destination
	}
	if !cwdChanged && target.ID == thread.ProjectID && worktreePath == thread.WorktreePath {
		return nil
	}
	payload := ThreadMetadataUpdatedPayload{
		ProjectID: &target.ID,
	}
	if worktreePath == "" {
		payload.ClearWorktree = true
	} else {
		payload.WorktreePath = &worktreePath
		payload.WorktreeOwned = thread.WorktreeOwned && !cwdChanged
		if cwdChanged || target.ID != thread.ProjectID {
			empty := []domain.ThreadRepoWorktree{}
			payload.RepoWorktrees = &empty
		}
	}
	if cwdChanged {
		noBranch := ""
		payload.Branch = &noBranch
		payload.StaleCheckpointIDs = checkpointIDs(change.proj.Checkpoints)
	}
	if err := change.emit(domain.EventThreadMetadataUpdated, payload, nil, nil); err != nil {
		return err
	}
	change.addEffect(change.cmdID, domain.OutboxEffectRequest{
		Type:   domain.EffectProviderSessionDetach,
		Reason: "Workspace changed",
	})
	return p.maybeStartGoalContinuation(change)
}

func (e *Workspaces) prepareWorkspaceMove(ctx context.Context, cmd domain.ThreadWorkspaceMoveCommand) (domain.Project, string, bool, error) {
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
