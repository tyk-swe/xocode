package orchestrator

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/testkit/check"
)

func TestCheckWorkspaceReachable(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	check.NoError(t, CheckWorkspaceReachable(dir), "existing directory should be reachable")

	missing := filepath.Join(dir, "does-not-exist")
	err := CheckWorkspaceReachable(missing)
	if !errors.Is(err, ErrWorkspaceMissing) {
		t.Fatalf("missing directory error = %v, want ErrWorkspaceMissing", err)
	}
	var missingErr *WorkspaceMissingError
	if !errors.As(err, &missingErr) || missingErr.Path != missing {
		t.Fatalf("expected WorkspaceMissingError naming %q, got %#v", missing, err)
	}
	if !strings.Contains(err.Error(), "xocode project relocate") {
		t.Fatalf("expected recovery hint in error message, got %q", err.Error())
	}

	filePath := filepath.Join(dir, "file.txt")
	check.NoError(t, os.WriteFile(filePath, []byte("hello"), 0o644), "write file")
	if err := CheckWorkspaceReachable(filePath); !errors.Is(err, ErrWorkspaceMissing) {
		t.Fatalf("regular file error = %v, want ErrWorkspaceMissing", err)
	}

	if err := CheckWorkspaceReachable("   "); !errors.Is(err, ErrWorkspaceMissing) {
		t.Fatalf("blank path error = %v, want ErrWorkspaceMissing", err)
	}
}

func TestHandleProviderTurnStartAbortsOnMissingWorkspaceBeforeLease(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, false)
	thread := createWorkspaceThread(t, env, "Disconnected workspace", "", "")
	threadID := thread.Thread.ID
	missingRoot := env.project.WorkspaceRoot

	check.NoError(t, os.RemoveAll(missingRoot), "remove workspace root")

	releaseExclusive, acquired := env.engine.Runs.leases.TryAcquireExclusive("test-exclusive-hold", missingRoot)
	if !acquired {
		t.Fatal("failed to acquire exclusive test lease")
	}
	defer releaseExclusive()

	env.mockAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"should not run"}})
	res, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: threadID, Type: domain.CmdMessageDispatch},
		Text:        "hello on missing drive",
	})
	check.NoError(t, err, "send message")
	if res.RunID == nil {
		t.Fatal("expected run id")
	}

	run, err := env.engine.Runs.WaitForRun(ctx, threadID, *res.RunID)
	check.NoError(t, err, "wait for failed run")
	if run.Status != domain.RunStatusFailed {
		t.Fatalf("run status = %s, want failed", run.Status)
	}
	proj, ok, err := env.engine.Threads.GetThreadProjection(ctx, threadID)
	check.NoError(t, err, "get thread projection")
	if !ok {
		t.Fatal("thread projection missing")
	}
	var errMsg string
	for _, item := range proj.TurnItems {
		if item.Type == domain.TurnItemError && item.Failure != nil {
			errMsg = item.Failure.Message
		}
	}
	if strings.Contains(errMsg, "orchestrator:") {
		t.Fatalf("error item message = %q, must not expose raw orchestrator: prefix", errMsg)
	}
	if !strings.Contains(errMsg, missingRoot) || !strings.Contains(errMsg, string(env.project.ID)) {
		t.Fatalf("error item message = %q, want missing path %q and project ID %q", errMsg, missingRoot, env.project.ID)
	}
	if strings.Contains(errMsg, "<project>") {
		t.Fatalf("error item message = %q, must not contain literal <project> placeholder", errMsg)
	}
	if calls := env.mockAdapter.StartCalls(); len(calls) != 0 {
		t.Fatalf("expected 0 provider start calls on missing workspace, got %d", len(calls))
	}
}

func TestHandleProviderTurnStartMissingWorktreeGivesWorktreeGuidance(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, false)
	missingWorktree := filepath.Join(t.TempDir(), "deleted-worktree")
	thread := createWorkspaceThread(t, env, "Missing worktree", "feat/gone", missingWorktree)
	threadID := thread.Thread.ID

	env.mockAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"should not run"}})
	res, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: threadID, Type: domain.CmdMessageDispatch},
		Text:        "hello on deleted worktree",
	})
	check.NoError(t, err, "send message")
	if res.RunID == nil {
		t.Fatal("expected run id")
	}

	run, err := env.engine.Runs.WaitForRun(ctx, threadID, *res.RunID)
	check.NoError(t, err, "wait for failed run")
	if run.Status != domain.RunStatusFailed {
		t.Fatalf("run status = %s, want failed", run.Status)
	}
	proj, ok, err := env.engine.Threads.GetThreadProjection(ctx, threadID)
	check.NoError(t, err, "get thread projection")
	if !ok {
		t.Fatal("thread projection missing")
	}
	var errMsg string
	for _, item := range proj.TurnItems {
		if item.Type == domain.TurnItemError && item.Failure != nil {
			errMsg = item.Failure.Message
		}
	}
	if !strings.Contains(strings.ToLower(errMsg), "worktree") || !strings.Contains(errMsg, missingWorktree) {
		t.Fatalf("error item message = %q, want worktree-specific error naming %q", errMsg, missingWorktree)
	}
	if strings.Contains(errMsg, "xocode project relocate") {
		t.Fatalf("error item message = %q, must not suggest relocating the project for a missing worktree", errMsg)
	}
	if strings.Contains(errMsg, "orchestrator:") {
		t.Fatalf("error item message = %q, must not contain raw orchestrator: prefix", errMsg)
	}
}

func TestRelocateProjectUpdatesRootNormalizesReposAndPreservesThreads(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, false)
	oldRoot := env.project.WorkspaceRoot
	externalRepo := t.TempDir()
	externalWorktree := t.TempDir()
	nestedWorktree := filepath.Join(oldRoot, ".xocode-worktrees", "nested-wt")
	check.NoError(t, os.MkdirAll(nestedWorktree, 0o755), "mkdir nested worktree")

	_, err := env.engine.Projects.MutateProject(ctx, env.project.ID, func(p *domain.Project) error {
		p.TrackedFolders = []string{
			filepath.Join(oldRoot, "services", "api"),
			externalRepo,
		}
		p.Repositories = []domain.ProjectRepository{
			{Name: filepath.Base(oldRoot), Path: oldRoot, Tracked: false},
			{Name: "services/api", Path: filepath.Join(oldRoot, "services", "api"), Tracked: true},
			{Name: filepath.Base(externalRepo), Path: externalRepo, Tracked: true},
		}
		p.TrustedRepoScripts = &domain.RepoScriptTrust{
			ScriptsHash: "old-hash",
			TrustedAt:   time.Now().UTC(),
		}
		p.TrustedWorkflowTriggers = []string{"wf-hash"}
		return nil
	})
	check.NoError(t, err, "seed project repositories and trust")

	tRoot := createWorkspaceThread(t, env, "Root thread", "", "")
	tNested := createWorkspaceThread(t, env, "Nested worktree thread", "feat/nested", nestedWorktree)
	tExternal := createWorkspaceThread(t, env, "External worktree thread", "feat/external", externalWorktree)

	sub := env.engine.SubscribeDeltas()
	defer sub.Close()

	newParent := t.TempDir()
	newRoot := filepath.Join(newParent, "moved-project")
	check.NoError(t, os.MkdirAll(filepath.Join(newRoot, "services", "api"), 0o755), "mkdir moved project")
	check.NoError(t, os.RemoveAll(oldRoot), "remove old root")

	relocated, err := env.engine.Projects.RelocateProject(ctx, RelocateProjectInput{
		ProjectID:                    env.project.ID,
		NewWorkspaceRoot:             newRoot,
		ExpectedMissingWorkspaceRoot: oldRoot,
	})
	check.NoError(t, err, "relocate project")

	canonNewRoot, err := checkpoint.CanonicalizePath(newRoot)
	check.NoError(t, err, "canonicalize new root")
	if relocated.WorkspaceRoot != canonNewRoot {
		t.Fatalf("WorkspaceRoot = %q, want %q", relocated.WorkspaceRoot, canonNewRoot)
	}
	if relocated.TrustedRepoScripts != nil {
		t.Fatalf("expected TrustedRepoScripts cleared, got %+v", relocated.TrustedRepoScripts)
	}
	if len(relocated.TrustedWorkflowTriggers) != 0 {
		t.Fatalf("expected TrustedWorkflowTriggers cleared, got %+v", relocated.TrustedWorkflowTriggers)
	}

	wantAPI, err := checkpoint.CanonicalizePath(filepath.Join(canonNewRoot, "services", "api"))
	check.NoError(t, err, "canonicalize moved api")
	if len(relocated.TrackedFolders) != 2 || relocated.TrackedFolders[0] != wantAPI || relocated.TrackedFolders[1] != externalRepo {
		t.Fatalf("TrackedFolders = %+v, want [%q, %q]", relocated.TrackedFolders, wantAPI, externalRepo)
	}
	if len(relocated.Repositories) != 3 {
		t.Fatalf("expected 3 repositories, got %+v", relocated.Repositories)
	}
	if relocated.Repositories[0].Path != canonNewRoot || relocated.Repositories[0].Name != filepath.Base(canonNewRoot) {
		t.Fatalf("root repository = %+v, want path=%q name=%q", relocated.Repositories[0], canonNewRoot, filepath.Base(canonNewRoot))
	}
	if relocated.Repositories[1].Path != wantAPI || relocated.Repositories[1].Name != "services/api" || !relocated.Repositories[1].Tracked {
		t.Fatalf("nested repository = %+v, want path=%q", relocated.Repositories[1], wantAPI)
	}
	if relocated.Repositories[2].Path != externalRepo {
		t.Fatalf("external repository = %+v, want path=%q", relocated.Repositories[2], externalRepo)
	}

	var storedPaths []string
	rows, err := env.engine.store.DB().QueryContext(ctx, "SELECT repo_path FROM project_repositories WHERE project_id = ? ORDER BY repo_path", string(env.project.ID))
	check.NoError(t, err, "query project_repositories")
	defer rows.Close()
	for rows.Next() {
		var p string
		check.NoError(t, rows.Scan(&p), "scan repo_path")
		storedPaths = append(storedPaths, p)
	}
	if len(storedPaths) != 3 {
		t.Fatalf("expected 3 rows in project_repositories, got %+v", storedPaths)
	}
	for _, p := range storedPaths {
		if strings.HasPrefix(p, oldRoot) {
			t.Fatalf("stale old root path %q remained in project_repositories", p)
		}
	}

	select {
	case ev := <-sub.Events():
		if !ev.ProjectsChanged {
			t.Fatalf("expected ProjectsChanged event, got %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ProjectsChanged event")
	}

	shells, err := env.engine.Threads.ListThreadShells(ctx, store.ThreadListFilter{ProjectID: env.project.ID})
	check.NoError(t, err, "list threads after relocate")
	if len(shells) != 3 {
		t.Fatalf("expected all 3 threads preserved, got %d", len(shells))
	}

	gotNested, ok, err := env.engine.Threads.GetThreadProjection(ctx, tNested.Thread.ID)
	check.NoError(t, err, "get nested thread")
	if !ok {
		t.Fatal("nested thread missing")
	}
	wantNestedWT := filepath.Join(canonNewRoot, ".xocode-worktrees", "nested-wt")
	if gotNested.Thread.WorktreePath != wantNestedWT {
		t.Fatalf("nested thread WorktreePath = %q, want %q", gotNested.Thread.WorktreePath, wantNestedWT)
	}

	rebuilt, ok, err := env.engine.Threads.RebuildThreadProjection(ctx, tNested.Thread.ID)
	check.NoError(t, err, "rebuild relocated thread")
	if !ok || rebuilt.Thread.WorktreePath != wantNestedWT || rebuilt.Thread.WorktreeOwned != gotNested.Thread.WorktreeOwned {
		t.Fatalf("rebuilt thread lost relocated worktree: %+v", rebuilt.Thread)
	}

	gotExternal, ok, err := env.engine.Threads.GetThreadProjection(ctx, tExternal.Thread.ID)
	check.NoError(t, err, "get external thread")
	if !ok {
		t.Fatal("external thread missing")
	}
	if gotExternal.Thread.WorktreePath != externalWorktree {
		t.Fatalf("external thread WorktreePath mutated to %q, want %q", gotExternal.Thread.WorktreePath, externalWorktree)
	}

	sendAndFinish(t, ctx, env, tRoot.Thread.ID, "turn after relocate")
	calls := env.mockAdapter.StartCalls()
	if len(calls) != 1 || calls[0].RuntimePolicy.Cwd != canonNewRoot {
		t.Fatalf("expected turn cwd %q after relocate, got %+v", canonNewRoot, calls)
	}
}

func TestRelocateProjectConflictGuards(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, false)
	oldRoot := env.project.WorkspaceRoot
	newRoot := t.TempDir()
	otherRoot := t.TempDir()

	_, err := env.engine.Projects.AddProject(ctx, AddProjectInput{
		Title:         "Other",
		WorkspaceRoot: otherRoot,
	})
	check.NoError(t, err, "add competing project")

	missingTarget := filepath.Join(t.TempDir(), "does-not-exist")
	if _, err := env.engine.Projects.RelocateProject(ctx, RelocateProjectInput{
		ProjectID:        env.project.ID,
		NewWorkspaceRoot: missingTarget,
	}); !errors.Is(err, ErrInvalidRelocateTarget) {
		t.Fatalf("missing target error = %v, want ErrInvalidRelocateTarget", err)
	} else if strings.Contains(err.Error(), "xocode project relocate") {
		t.Fatalf("missing target error = %q, must not contain circular relocation hint", err.Error())
	}

	fileTarget := filepath.Join(t.TempDir(), "not-a-dir.txt")
	check.NoError(t, os.WriteFile(fileTarget, []byte("file"), 0o644), "write non-dir file")
	if _, err := env.engine.Projects.RelocateProject(ctx, RelocateProjectInput{
		ProjectID:        env.project.ID,
		NewWorkspaceRoot: fileTarget,
	}); !errors.Is(err, ErrInvalidRelocateTarget) {
		t.Fatalf("file target error = %v, want ErrInvalidRelocateTarget", err)
	}

	if _, err := env.engine.Projects.RelocateProject(ctx, RelocateProjectInput{
		ProjectID:                    env.project.ID,
		NewWorkspaceRoot:             newRoot,
		ExpectedMissingWorkspaceRoot: filepath.Join(t.TempDir(), "wrong-root"),
	}); !errors.Is(err, ErrProjectRelocateConflict) {
		t.Fatalf("mismatched expected root error = %v, want ErrProjectRelocateConflict", err)
	}

	if _, err := env.engine.Projects.RelocateProject(ctx, RelocateProjectInput{
		ProjectID:                    env.project.ID,
		NewWorkspaceRoot:             newRoot,
		ExpectedMissingWorkspaceRoot: oldRoot,
	}); !errors.Is(err, ErrProjectRelocateConflict) {
		t.Fatalf("reachable expected missing root error = %v, want ErrProjectRelocateConflict", err)
	}

	if _, err := env.engine.Projects.RelocateProject(ctx, RelocateProjectInput{
		ProjectID:        env.project.ID,
		NewWorkspaceRoot: otherRoot,
	}); !errors.Is(err, ErrProjectRelocateConflict) {
		t.Fatalf("colliding target root error = %v, want ErrProjectRelocateConflict", err)
	}
}
