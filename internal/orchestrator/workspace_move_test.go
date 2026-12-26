package orchestrator

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/testkit/check"
)

func createWorkspaceThread(t *testing.T, env *orchestratorTestEnv, title, branch, worktreePath string) domain.ThreadProjection {
	t.Helper()
	proj, err := env.engine.Threads.CreateThread(context.Background(), CreateThreadInput{
		ProjectID:       env.project.ID,
		Title:           title,
		ModelSelection:  domain.ModelSelection{InstanceID: env.mockAdapter.InstanceID(), Model: "mock-v1"},
		RuntimeMode:     domain.RuntimeModeApprovalRequired,
		InteractionMode: domain.InteractionModeDefault,
		Branch:          branch,
		WorktreePath:    worktreePath,
	})
	check.NoError(t, err, "CreateThread")
	return proj
}

func sendAndFinish(t *testing.T, ctx context.Context, env *orchestratorTestEnv, threadID domain.ThreadID, text string) domain.RunID {
	t.Helper()
	env.mockAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{text + " done"}})
	res, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: threadID, Type: domain.CmdMessageDispatch},
		Text:        text,
	})
	if err != nil || res.RunID == nil {
		t.Fatalf("send %q: run=%v err=%v", text, res.RunID, err)
	}
	if _, err := env.engine.Runs.WaitForRun(ctx, threadID, *res.RunID); err != nil {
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
	target, err := env.engine.Projects.AddProject(ctx, AddProjectInput{Title: "Target", WorkspaceRoot: targetRoot})
	check.NoError(t, err, "add target project")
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
	env.dispatch(ctx, moveCmd)
	check.NoError(t, env.engine.WaitIdle(ctx), "wait idle after move")

	proj, err := env.engine.Threads.WaitForCondition(ctx, threadID, func(p domain.ThreadProjection) bool {
		return len(p.ProviderSessions) > 0 && p.ProviderSessions[0].Status == domain.ProviderSessionStopped
	})
	check.NoError(t, err, "wait for provider session detach")
	if proj.Thread.ProjectID != target.ID || proj.Thread.WorktreePath != destination {
		t.Fatalf("unexpected workspace after move: project=%q worktree=%q", proj.Thread.ProjectID, proj.Thread.WorktreePath)
	}
	if proj.Thread.Branch != "" {
		t.Fatalf("expected branch cleared after workspace move, got %q", proj.Thread.Branch)
	}

	rebuilt, found, err := env.engine.Threads.RebuildThreadProjection(ctx, threadID)
	if err != nil || !found {
		t.Fatalf("rebuild projection: found=%v err=%v", found, err)
	}
	if rebuilt.Thread.ProjectID != target.ID || rebuilt.Thread.WorktreePath != destination {
		t.Fatalf("events did not rebuild moved workspace: project=%q worktree=%q", rebuilt.Thread.ProjectID, rebuilt.Thread.WorktreePath)
	}
	shells, err := env.engine.Threads.ListThreadShells(ctx, store.ThreadListFilter{ProjectID: target.ID})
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

	check.NoError(t, os.RemoveAll(destination), "remove destination")
	env.dispatch(ctx, moveCmd)
}

func TestMoveThreadWorkspaceRejectsStaleExpectationAndBusyWork(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, false)
	target, err := env.engine.Projects.AddProject(ctx, AddProjectInput{Title: "Target", WorkspaceRoot: t.TempDir()})
	check.NoError(t, err, "add target project")
	thread := env.createThread("Busy", false)
	threadID := thread.Thread.ID

	stale := domain.ThreadWorkspaceMoveCommand{
		BaseCommand:          domain.BaseCommand{ThreadID: threadID, Type: domain.CmdThreadWorkspaceMove},
		ProjectID:            target.ID,
		ExpectedProjectID:    target.ID,
		ExpectedWorktreePath: thread.Thread.WorktreePath,
	}
	if _, err := env.engine.Dispatch(ctx, stale); !errors.Is(err, ErrCommandRejected) {
		t.Fatalf("stale expectation error = %v, want ErrCommandRejected", err)
	}

	if _, err := env.engine.Runs.SetBackgroundWait(ctx, threadID, []string{"bg_move"}, true); err != nil {
		t.Fatalf("set background wait: %v", err)
	}
	idleMove := domain.ThreadWorkspaceMoveCommand{
		BaseCommand:          domain.BaseCommand{ThreadID: threadID, Type: domain.CmdThreadWorkspaceMove},
		ProjectID:            target.ID,
		ExpectedProjectID:    thread.Thread.ProjectID,
		ExpectedWorktreePath: thread.Thread.WorktreePath,
	}
	if _, err := env.engine.Dispatch(ctx, idleMove); !errors.Is(err, ErrActiveRunInProgress) {
		t.Fatalf("background work error = %v, want ErrActiveRunInProgress", err)
	}
	if _, err := env.engine.Runs.SetBackgroundWait(ctx, threadID, []string{"bg_move"}, false); err != nil {
		t.Fatalf("clear background wait: %v", err)
	}

	env.mockAdapter.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
	res, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: threadID, Type: domain.CmdMessageDispatch},
		Text:        "keep working",
	})
	if err != nil || res.RunID == nil {
		t.Fatalf("send active run: run=%v err=%v", res.RunID, err)
	}
	if _, err := env.engine.Threads.WaitForCondition(ctx, threadID, func(p domain.ThreadProjection) bool {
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
	if _, err := env.engine.Dispatch(ctx, current); !errors.Is(err, ErrActiveRunInProgress) {
		t.Fatalf("active run error = %v, want ErrActiveRunInProgress", err)
	}
	proj, ok, err := env.engine.Threads.GetThreadProjection(ctx, threadID)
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
	target, err := env.engine.Projects.AddProject(ctx, AddProjectInput{Title: "Folder", WorkspaceRoot: folder})
	check.NoError(t, err, "add folder project")
	thread := createWorkspaceThread(t, env, "Adopt me", "feature/stays", folder)
	threadID := thread.Thread.ID
	sendAndFinish(t, ctx, env, threadID, "before adopt")

	env.dispatch(ctx, domain.ThreadWorkspaceMoveCommand{
		BaseCommand:          domain.BaseCommand{ThreadID: threadID, Type: domain.CmdThreadWorkspaceMove},
		ProjectID:            target.ID,
		ExpectedProjectID:    thread.Thread.ProjectID,
		ExpectedWorktreePath: thread.Thread.WorktreePath,
	})
	check.NoError(t, env.engine.WaitIdle(ctx), "wait idle after move")
	proj, ok, err := env.engine.Threads.GetThreadProjection(ctx, threadID)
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
	target, err := env.engine.Projects.AddProject(ctx, AddProjectInput{Title: "Target", WorkspaceRoot: targetRoot})
	check.NoError(t, err, "add target project")
	thread := env.createThread("Checkpointed", false)
	threadID := thread.Thread.ID
	sendAndFinish(t, ctx, env, threadID, "before move")
	before, err := env.engine.Threads.WaitForCondition(ctx, threadID, func(p domain.ThreadProjection) bool {
		return len(p.Checkpoints) >= 2
	})
	check.NoError(t, err, "wait for checkpoints before move")

	env.dispatch(ctx, domain.ThreadWorkspaceMoveCommand{
		BaseCommand:          domain.BaseCommand{ThreadID: threadID, Type: domain.CmdThreadWorkspaceMove},
		ProjectID:            target.ID,
		ExpectedProjectID:    thread.Thread.ProjectID,
		ExpectedWorktreePath: thread.Thread.WorktreePath,
	})
	if _, err := env.engine.Checkpoints.RollbackToCheckpoint(ctx, domain.CheckpointRollbackCommand{
		BaseCommand:  domain.BaseCommand{ThreadID: threadID, Type: domain.CmdCheckpointRollback},
		CheckpointID: before.Checkpoints[0].ID,
		RestoreFiles: true,
	}); !errors.Is(err, ErrRollbackNotAllowed) {
		t.Fatalf("rollback to a checkpoint from the old checkout: err = %v, want ErrRollbackNotAllowed", err)
	}

	sendAndFinish(t, ctx, env, threadID, "after move in target repo")
	after, err := env.engine.Threads.WaitForCondition(ctx, threadID, func(p domain.ThreadProjection) bool {
		var readyBaseline, readyTurn bool
		for _, cp := range p.Checkpoints {
			if cp.Status == domain.CheckpointStatusReady && cp.OrdinalWithinScope == 0 {
				readyBaseline = true
			}
			if cp.Status == domain.CheckpointStatusReady && cp.OrdinalWithinScope > 0 {
				readyTurn = true
			}
		}
		return readyBaseline && readyTurn
	})
	check.NoError(t, err, "expected destination repo to record a ready ordinal-0 baseline and turn checkpoint")
	if len(after.CheckpointScopes) < 2 {
		t.Fatalf("expected a new checkpoint scope after workspace move, got %+v", after.CheckpointScopes)
	}

	env.dispatch(ctx, domain.ThreadDeleteCommand{
		BaseCommand: domain.BaseCommand{ThreadID: threadID, Type: domain.CmdThreadDelete},
	})
	check.NoError(t, env.engine.WaitIdle(ctx), "wait idle after delete")

	oldRefs, err := env.engine.Checkpoints.checkpoints.ListRefs(ctx, env.project.WorkspaceRoot, string(threadID))
	check.NoError(t, err, "list old repo refs")
	newRefs, err := env.engine.Checkpoints.checkpoints.ListRefs(ctx, targetRoot, string(threadID))
	check.NoError(t, err, "list target repo refs")
	if len(oldRefs) != 0 || len(newRefs) != 0 {
		t.Fatalf("expected checkpoint refs cleaned in both repos after move+delete, old=%+v new=%+v", oldRefs, newRefs)
	}
}

func TestWorkspaceLeaseBlocksConcurrentTurnStartDuringRollback(t *testing.T) {
	t.Parallel()
	leases := newWorkspaceLeases(nil)
	dir := t.TempDir()
	releaseRollback, ok := leases.TryAcquireExclusive("rb-1", dir)
	if !ok {
		t.Fatal("expected TryAcquireExclusive to succeed")
	}
	if _, ok := leases.TryAcquireShared(dir); ok {
		t.Fatal("shared turn lease succeeded while exclusive rollback lease was held")
	}
	releaseRollback()
	releaseShared, ok := leases.TryAcquireShared(dir)
	if !ok {
		t.Fatal("shared turn lease did not succeed after rollback lease release")
	}
	releaseShared()
}

func TestMoveMultiRepoWorktreeThreadClearsStaleRepoWorktrees(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, false)
	multiRoot := t.TempDir()
	apiRepo := initOrchestratorRepo(t, filepath.Join(multiRoot, "api"), map[string]string{"server.go": "package api\n"})
	webRepo := initOrchestratorRepo(t, filepath.Join(multiRoot, "web"), map[string]string{"index.ts": "export const v = 1;\n"})

	multiProj, err := env.engine.Projects.AddProject(ctx, AddProjectInput{Title: "Multi", WorkspaceRoot: multiRoot})
	check.NoError(t, err, "add multi project")
	multiProj, err = env.engine.Projects.MutateProject(ctx, multiProj.ID, func(p *domain.Project) error {
		p.Repositories = []domain.ProjectRepository{
			{Name: "api", Path: apiRepo},
			{Name: "web", Path: webRepo},
		}
		return nil
	})
	check.NoError(t, err, "configure multi project repos")

	targetRoot := t.TempDir()
	targetProj, err := env.engine.Projects.AddProject(ctx, AddProjectInput{Title: "Target", WorkspaceRoot: targetRoot})
	check.NoError(t, err, "add target project")
	explicitDest := t.TempDir()

	assertNoRepoWorktrees := func(threadID domain.ThreadID) {
		t.Helper()
		proj, ok, err := env.engine.Threads.GetThreadProjection(ctx, threadID)
		if err != nil || !ok {
			t.Fatalf("get projection %s: ok=%v err=%v", threadID, ok, err)
		}
		if len(proj.Thread.RepoWorktrees) != 0 {
			t.Fatalf("expected stale RepoWorktrees cleared, got %+v", proj.Thread.RepoWorktrees)
		}
		rebuilt, ok, err := env.engine.Threads.RebuildThreadProjection(ctx, threadID)
		if err != nil || !ok {
			t.Fatalf("rebuild projection %s: ok=%v err=%v", threadID, ok, err)
		}
		if len(rebuilt.Thread.RepoWorktrees) != 0 {
			t.Fatalf("rebuilt projection retained stale RepoWorktrees: %+v", rebuilt.Thread.RepoWorktrees)
		}
		var wtRows int
		if err := env.engine.store.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM thread_worktrees WHERE thread_id = ?", string(threadID)).Scan(&wtRows); err != nil {
			t.Fatalf("count thread_worktrees: %v", err)
		}
		if wtRows != 0 {
			t.Fatalf("thread_worktrees rows = %d, want 0", wtRows)
		}
	}

	toRoot, err := env.engine.Threads.CreateThread(ctx, CreateThreadInput{
		ProjectID:      multiProj.ID,
		Title:          "Move to root",
		ModelSelection: domain.ModelSelection{InstanceID: env.mockAdapter.InstanceID(), Model: "mock-v1"},
		CreateWorktree: true,
	})
	check.NoError(t, err, "create multi-repo thread for root move")
	if len(toRoot.Thread.RepoWorktrees) != 2 {
		t.Fatalf("expected 2 initial RepoWorktrees, got %+v", toRoot.Thread.RepoWorktrees)
	}
	env.dispatch(ctx, domain.ThreadWorkspaceMoveCommand{
		BaseCommand:          domain.NewBaseCommand(toRoot.Thread.ID, domain.CmdThreadWorkspaceMove),
		ProjectID:            targetProj.ID,
		ExpectedProjectID:    toRoot.Thread.ProjectID,
		ExpectedWorktreePath: toRoot.Thread.WorktreePath,
	})
	assertNoRepoWorktrees(toRoot.Thread.ID)

	toExplicit, err := env.engine.Threads.CreateThread(ctx, CreateThreadInput{
		ProjectID:      multiProj.ID,
		Title:          "Move to explicit worktree",
		ModelSelection: domain.ModelSelection{InstanceID: env.mockAdapter.InstanceID(), Model: "mock-v1"},
		CreateWorktree: true,
	})
	check.NoError(t, err, "create multi-repo thread for explicit move")
	env.dispatch(ctx, domain.ThreadWorkspaceMoveCommand{
		BaseCommand:          domain.NewBaseCommand(toExplicit.Thread.ID, domain.CmdThreadWorkspaceMove),
		ProjectID:            targetProj.ID,
		WorktreePath:         explicitDest,
		ExpectedProjectID:    toExplicit.Thread.ProjectID,
		ExpectedWorktreePath: toExplicit.Thread.WorktreePath,
	})
	assertNoRepoWorktrees(toExplicit.Thread.ID)
}
