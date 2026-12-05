package orchestrator

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/store"
)

func createWorkspaceThread(t *testing.T, env *orchestratorTestEnv, title, branch, worktreePath string) domain.ThreadProjection {
	t.Helper()
	proj, err := env.engine.CreateThread(context.Background(), CreateThreadInput{
		ProjectID:       env.project.ID,
		Title:           title,
		ModelSelection:  domain.ModelSelection{InstanceID: env.mockAdapter.InstanceID(), Model: "mock-v1"},
		RuntimeMode:     domain.RuntimeModeApprovalRequired,
		InteractionMode: domain.InteractionModeDefault,
		Branch:          branch,
		WorktreePath:    worktreePath,
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	return proj
}

func sendAndFinish(t *testing.T, ctx context.Context, env *orchestratorTestEnv, threadID domain.ThreadID, text string) domain.RunID {
	t.Helper()
	env.mockAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{text + " done"}})
	res, err := env.engine.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: threadID, Type: domain.CmdMessageDispatch},
		Text:        text,
	})
	if err != nil || res.RunID == nil {
		t.Fatalf("send %q: run=%v err=%v", text, res.RunID, err)
	}
	if _, err := env.engine.WaitForRun(ctx, threadID, *res.RunID); err != nil {
		t.Fatalf("wait for %q: %v", text, err)
	}
	return *res.RunID
}

func TestMoveThreadWorkspace(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, false)
	targetRoot := t.TempDir()
	target, err := env.engine.AddProject(ctx, AddProjectInput{Title: "Target", WorkspaceRoot: targetRoot})
	if err != nil {
		t.Fatalf("add target project: %v", err)
	}
	destination := t.TempDir()
	thread := createWorkspaceThread(t, env, "Move me", "feature/move", "")
	threadID := thread.Thread.ID
	sendAndFinish(t, ctx, env, threadID, "before move")

	moveCmd := domain.ThreadWorkspaceMoveCommand{
		BaseCommand:          domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: threadID, Type: domain.CmdThreadWorkspaceMove},
		ProjectID:            target.ID,
		WorktreePath:         destination,
		ExpectedProjectID:    thread.Thread.ProjectID,
		ExpectedWorktreePath: thread.Thread.WorktreePath,
	}
	if _, err := env.engine.MoveThreadWorkspace(ctx, moveCmd); err != nil {
		t.Fatalf("MoveThreadWorkspace: %v", err)
	}
	if err := env.engine.WaitIdle(ctx); err != nil {
		t.Fatalf("wait idle after move: %v", err)
	}

	proj, err := env.engine.WaitForCondition(ctx, threadID, func(p domain.ThreadProjection) bool {
		return len(p.ProviderSessions) > 0 && p.ProviderSessions[0].Status == domain.ProviderSessionStopped
	})
	if err != nil {
		t.Fatalf("wait for provider session detach: %v", err)
	}
	if proj.Thread.ProjectID != target.ID || proj.Thread.WorktreePath != destination {
		t.Fatalf("unexpected workspace after move: project=%q worktree=%q", proj.Thread.ProjectID, proj.Thread.WorktreePath)
	}
	if proj.Thread.Branch != "" {
		t.Fatalf("expected branch cleared after workspace move, got %q", proj.Thread.Branch)
	}

	rebuilt, found, err := env.engine.RebuildThreadProjection(ctx, threadID)
	if err != nil || !found {
		t.Fatalf("rebuild projection: found=%v err=%v", found, err)
	}
	if rebuilt.Thread.ProjectID != target.ID || rebuilt.Thread.WorktreePath != destination {
		t.Fatalf("events did not rebuild moved workspace: project=%q worktree=%q", rebuilt.Thread.ProjectID, rebuilt.Thread.WorktreePath)
	}
	shells, err := env.engine.ListThreadShells(ctx, store.ThreadListFilter{ProjectID: target.ID})
	if err != nil || len(shells) != 1 || shells[0].ID != threadID {
		t.Fatalf("target project shell listing: shells=%+v err=%v", shells, err)
	}

	sendAndFinish(t, ctx, env, threadID, "after move")
	calls := env.mockAdapter.StartCalls()
	if len(calls) != 2 {
		t.Fatalf("expected two provider turns, got %d", len(calls))
	}
	if calls[1].RuntimePolicy.Cwd != destination {
		t.Fatalf("next turn cwd = %q, want %q", calls[1].RuntimePolicy.Cwd, destination)
	}

	if err := os.RemoveAll(destination); err != nil {
		t.Fatalf("remove destination: %v", err)
	}
	if _, err := env.engine.MoveThreadWorkspace(ctx, moveCmd); err != nil {
		t.Fatalf("replaying the move after its destination is gone should return the saved receipt: %v", err)
	}
}

func TestMoveThreadWorkspaceRejectsStaleExpectationAndBusyWork(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, false)
	target, err := env.engine.AddProject(ctx, AddProjectInput{Title: "Target", WorkspaceRoot: t.TempDir()})
	if err != nil {
		t.Fatalf("add target project: %v", err)
	}
	thread := env.createThread("Busy", false)
	threadID := thread.Thread.ID

	stale := domain.ThreadWorkspaceMoveCommand{
		BaseCommand:          domain.BaseCommand{ThreadID: threadID, Type: domain.CmdThreadWorkspaceMove},
		ProjectID:            target.ID,
		ExpectedProjectID:    target.ID,
		ExpectedWorktreePath: thread.Thread.WorktreePath,
	}
	if _, err := env.engine.MoveThreadWorkspace(ctx, stale); !errors.Is(err, ErrCommandRejected) {
		t.Fatalf("stale expectation error = %v, want ErrCommandRejected", err)
	}

	if _, err := env.engine.SetBackgroundWait(ctx, threadID, []string{"bg_move"}, true); err != nil {
		t.Fatalf("set background wait: %v", err)
	}
	idleMove := domain.ThreadWorkspaceMoveCommand{
		BaseCommand:          domain.BaseCommand{ThreadID: threadID, Type: domain.CmdThreadWorkspaceMove},
		ProjectID:            target.ID,
		ExpectedProjectID:    thread.Thread.ProjectID,
		ExpectedWorktreePath: thread.Thread.WorktreePath,
	}
	if _, err := env.engine.MoveThreadWorkspace(ctx, idleMove); !errors.Is(err, ErrActiveRunInProgress) {
		t.Fatalf("background work error = %v, want ErrActiveRunInProgress", err)
	}
	if _, err := env.engine.SetBackgroundWait(ctx, threadID, []string{"bg_move"}, false); err != nil {
		t.Fatalf("clear background wait: %v", err)
	}

	env.mockAdapter.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
	res, err := env.engine.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: threadID, Type: domain.CmdMessageDispatch},
		Text:        "keep working",
	})
	if err != nil || res.RunID == nil {
		t.Fatalf("send active run: run=%v err=%v", res.RunID, err)
	}
	if _, err := env.engine.WaitForCondition(ctx, threadID, func(p domain.ThreadProjection) bool {
		active := CommandPolicy{}.ActiveRun(&p)
		return active != nil && active.Status == domain.RunStatusRunning
	}); err != nil {
		t.Fatalf("wait for active run: %v", err)
	}

	current := domain.ThreadWorkspaceMoveCommand{
		BaseCommand:          domain.BaseCommand{ThreadID: threadID, Type: domain.CmdThreadWorkspaceMove},
		ProjectID:            target.ID,
		ExpectedProjectID:    thread.Thread.ProjectID,
		ExpectedWorktreePath: thread.Thread.WorktreePath,
	}
	if _, err := env.engine.MoveThreadWorkspace(ctx, current); !errors.Is(err, ErrActiveRunInProgress) {
		t.Fatalf("active run error = %v, want ErrActiveRunInProgress", err)
	}
	proj, ok, err := env.engine.GetThreadProjection(ctx, threadID)
	if err != nil || !ok {
		t.Fatalf("get projection: found=%v err=%v", ok, err)
	}
	if proj.Thread.ProjectID != thread.Thread.ProjectID {
		t.Fatalf("rejected move changed project to %q", proj.Thread.ProjectID)
	}
}

func TestMovingAThreadToAProjectRootedAtItsOwnFolderKeepsItsBranchAndFolder(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, false)
	folder := t.TempDir()
	target, err := env.engine.AddProject(ctx, AddProjectInput{Title: "Folder", WorkspaceRoot: folder})
	if err != nil {
		t.Fatalf("add folder project: %v", err)
	}
	thread := createWorkspaceThread(t, env, "Adopt me", "feature/stays", folder)
	threadID := thread.Thread.ID
	sendAndFinish(t, ctx, env, threadID, "before adopt")

	if _, err := env.engine.MoveThreadWorkspace(ctx, domain.ThreadWorkspaceMoveCommand{
		BaseCommand:          domain.BaseCommand{ThreadID: threadID, Type: domain.CmdThreadWorkspaceMove},
		ProjectID:            target.ID,
		ExpectedProjectID:    thread.Thread.ProjectID,
		ExpectedWorktreePath: thread.Thread.WorktreePath,
	}); err != nil {
		t.Fatalf("MoveThreadWorkspace: %v", err)
	}
	if err := env.engine.WaitIdle(ctx); err != nil {
		t.Fatalf("wait idle after move: %v", err)
	}
	proj, ok, err := env.engine.GetThreadProjection(ctx, threadID)
	if err != nil || !ok {
		t.Fatalf("get projection: found=%v err=%v", ok, err)
	}
	if proj.Thread.ProjectID != target.ID || proj.Thread.WorktreePath != "" {
		t.Fatalf("unexpected adopted workspace: project=%q worktree=%q", proj.Thread.ProjectID, proj.Thread.WorktreePath)
	}
	if proj.Thread.Branch != "feature/stays" {
		t.Fatalf("a move that keeps the folder must keep the branch, got %q", proj.Thread.Branch)
	}

	sendAndFinish(t, ctx, env, threadID, "after adopt")
	calls := env.mockAdapter.StartCalls()
	if len(calls) != 2 {
		t.Fatalf("expected two provider turns, got %d", len(calls))
	}
	if calls[0].RuntimePolicy.Cwd != calls[1].RuntimePolicy.Cwd {
		t.Fatalf("adopting changed cwd from %q to %q", calls[0].RuntimePolicy.Cwd, calls[1].RuntimePolicy.Cwd)
	}
}

func TestAThreadMovedToAnotherCheckoutCannotRollBackToItsOldCheckpoints(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, true)
	targetRoot := t.TempDir()
	initTestGitRepo(t, targetRoot)
	target, err := env.engine.AddProject(ctx, AddProjectInput{Title: "Target", WorkspaceRoot: targetRoot})
	if err != nil {
		t.Fatalf("add target project: %v", err)
	}
	thread := env.createThread("Checkpointed", false)
	threadID := thread.Thread.ID
	sendAndFinish(t, ctx, env, threadID, "before move")
	before, err := env.engine.WaitForCondition(ctx, threadID, func(p domain.ThreadProjection) bool {
		return len(p.Checkpoints) >= 2
	})
	if err != nil {
		t.Fatalf("wait for checkpoints before move: %v", err)
	}

	if _, err := env.engine.MoveThreadWorkspace(ctx, domain.ThreadWorkspaceMoveCommand{
		BaseCommand:          domain.BaseCommand{ThreadID: threadID, Type: domain.CmdThreadWorkspaceMove},
		ProjectID:            target.ID,
		ExpectedProjectID:    thread.Thread.ProjectID,
		ExpectedWorktreePath: thread.Thread.WorktreePath,
	}); err != nil {
		t.Fatalf("MoveThreadWorkspace: %v", err)
	}
	if _, err := env.engine.RollbackToCheckpoint(ctx, domain.CheckpointRollbackCommand{
		BaseCommand:  domain.BaseCommand{ThreadID: threadID, Type: domain.CmdCheckpointRollback},
		CheckpointID: before.Checkpoints[0].ID,
		RestoreFiles: true,
	}); !errors.Is(err, ErrRollbackNotAllowed) {
		t.Fatalf("rollback to a checkpoint from the old checkout: err = %v, want ErrRollbackNotAllowed", err)
	}
}
