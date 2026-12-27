package orchestrator

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/store"
)

func initOrchestratorRepo(t *testing.T, dir string, files map[string]string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	git := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	git("init")
	git("config", "user.name", "Orchestrator Test")
	git("config", "user.email", "orch@test.local")
	for rel, content := range files {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir parent: %v", err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}
	git("add", ".")
	git("commit", "-m", "initial")
	canon, err := checkpoint.CanonicalizePath(dir)
	if err != nil {
		t.Fatalf("canonicalize: %v", err)
	}
	return canon
}

func TestMultiRepoWorktreeCreationPolicyAndAggregatedDiff(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	workspaceRoot := t.TempDir()
	apiRepo := initOrchestratorRepo(t, filepath.Join(workspaceRoot, "api"), map[string]string{"server.go": "package api\n"})
	webRepo := initOrchestratorRepo(t, filepath.Join(workspaceRoot, "web"), map[string]string{"index.ts": "export const v = 1;\n"})
	customBase := filepath.Join(t.TempDir(), "custom-worktrees")

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	reg := provider.NewRegistry()
	if err := reg.Register(mock.New(mock.WithInstanceID("mock"))); err != nil {
		t.Fatalf("register mock: %v", err)
	}
	cpStore := checkpoint.NewStore()
	engine, err := NewEngine(EngineConfig{
		Store:              st,
		Registry:           reg,
		Checkpoints:        cpStore,
		WorkerCount:        1,
		WorkerPollInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := engine.Start(ctx); err != nil {
		t.Fatalf("engine.Start: %v", err)
	}
	defer func() { _ = engine.Close(context.Background()) }()

	proj, err := engine.Projects.AddProject(ctx, AddProjectInput{
		Title:         "Platform",
		WorkspaceRoot: workspaceRoot,
	})
	if err != nil {
		t.Fatalf("AddProject: %v", err)
	}
	proj, err = engine.Projects.MutateProject(ctx, proj.ID, func(p *domain.Project) error {
		p.Repositories = []domain.ProjectRepository{
			{Name: "api", Path: apiRepo},
			{Name: "web", Path: webRepo},
		}
		p.WorktreePolicy = &domain.WorktreePolicy{
			BaseDir:        customBase,
			BranchTemplate: "feat/{title}-{repo}",
			LayoutHook:     "echo ready > .hook-ok",
		}
		return nil
	})
	if err != nil {
		t.Fatalf("MutateProject: %v", err)
	}

	created, err := engine.Threads.CreateThread(ctx, CreateThreadInput{
		ProjectID:      proj.ID,
		Title:          "Add Auth Flow",
		ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
		CreateWorktree: true,
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	if len(created.Thread.RepoWorktrees) != 2 {
		t.Fatalf("expected 2 per-repo worktrees, got %+v", created.Thread.RepoWorktrees)
	}
	for _, rw := range created.Thread.RepoWorktrees {
		if !strings.HasPrefix(rw.WorktreePath, customBase) {
			t.Fatalf("expected worktree %s under custom base %s", rw.WorktreePath, customBase)
		}
		if !strings.Contains(rw.Branch, "feat/add-auth-flow-") {
			t.Fatalf("expected semantic branch name, got %q", rw.Branch)
		}
		if _, err := os.Stat(filepath.Join(rw.WorktreePath, ".hook-ok")); err != nil {
			t.Fatalf("expected layout hook output in %s: %v", rw.WorktreePath, err)
		}
	}

	// Modify files in both repo worktrees and verify DiffThread aggregates across repos.
	for _, rw := range created.Thread.RepoWorktrees {
		if rw.Name == "api" {
			if err := os.WriteFile(filepath.Join(rw.WorktreePath, "server.go"), []byte("package api\n// auth\n"), 0o644); err != nil {
				t.Fatalf("write api worktree: %v", err)
			}
		} else {
			if err := os.WriteFile(filepath.Join(rw.WorktreePath, "index.ts"), []byte("export const v = 2;\n"), 0o644); err != nil {
				t.Fatalf("write web worktree: %v", err)
			}
		}
	}

	diff, err := engine.Checkpoints.DiffThread(ctx, created.Thread.ID)
	if err != nil {
		t.Fatalf("DiffThread: %v", err)
	}
	changed := map[string]bool{}
	for _, f := range diff.Files {
		changed[f.Path] = true
	}
	if !changed["api/server.go"] || !changed["web/index.ts"] {
		t.Fatalf("expected api/server.go and web/index.ts in aggregated multi-repo diff, got %+v", diff.Files)
	}
}

func TestWorktreeCreateHonorsProjectPolicyOverRepoConfig(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	repoDir := initOrchestratorRepo(t, filepath.Join(t.TempDir(), "repo"), map[string]string{
		"a/one.txt":    "one\n",
		"b/two.txt":    "two\n",
		".repo-sparse": "a/\n",
		"xocode.toml":  "worktree_sparse_patterns_path = \".repo-sparse\"\n",
	})
	projectSparse := filepath.Join(t.TempDir(), "project-sparse")
	if err := os.WriteFile(projectSparse, []byte("b/\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ws := threadWorkspace{
		branch:       "xocode/test-policy",
		worktreePath: filepath.Join(t.TempDir(), "wt"),
		repoDir:      repoDir,
		policy: &domain.WorktreePolicy{
			Submodules:         domain.WorktreeSubmodulesNone,
			SparsePatternsPath: projectSparse,
			LayoutHook:         "echo hook > .hook-ran",
		},
	}
	created, err := ws.create(ctx, "")
	if err != nil {
		t.Fatalf("threadWorkspace.create: %v", err)
	}
	defer func() { _ = created.discard(context.Background()) }()

	if _, err := os.Stat(filepath.Join(created.worktreePath, "b", "two.txt")); err != nil {
		t.Fatalf("expected project sparse pattern b/two.txt present: %v", err)
	}
	if _, err := os.Stat(filepath.Join(created.worktreePath, "a", "one.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected repo sparse pattern a/one.txt overridden by project policy, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(created.worktreePath, ".hook-ran")); err != nil {
		t.Fatalf("expected layout hook file present: %v", err)
	}
}

func TestWorktreeCleanupAllowsNestedWorktreeUnderProjectRootButProtectsProjectAndSiblings(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	parentDir := t.TempDir()
	workspaceRoot := initOrchestratorRepo(t, filepath.Join(parentDir, "repo"), map[string]string{"main.go": "package main\n"})

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	reg := provider.NewRegistry()
	if err := reg.Register(mock.New(mock.WithInstanceID("mock"))); err != nil {
		t.Fatalf("register mock: %v", err)
	}
	engine, err := NewEngine(EngineConfig{
		Store:              st,
		Registry:           reg,
		Checkpoints:        checkpoint.NewStore(),
		WorkerCount:        1,
		WorkerPollInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := engine.Start(ctx); err != nil {
		t.Fatalf("engine.Start: %v", err)
	}
	defer func() { _ = engine.Close(context.Background()) }()

	if _, err := engine.Projects.AddProject(ctx, AddProjectInput{
		Title:         "Parent Code Root",
		WorkspaceRoot: parentDir,
	}); err != nil {
		t.Fatalf("AddProject parent: %v", err)
	}
	proj, err := engine.Projects.AddProject(ctx, AddProjectInput{
		Title:         "Repo",
		WorkspaceRoot: workspaceRoot,
	})
	if err != nil {
		t.Fatalf("AddProject repo: %v", err)
	}
	proj, err = engine.Projects.MutateProject(ctx, proj.ID, func(p *domain.Project) error {
		p.WorktreePolicy = &domain.WorktreePolicy{BaseDir: ".worktrees"}
		return nil
	})
	if err != nil {
		t.Fatalf("MutateProject: %v", err)
	}

	t1, err := engine.Threads.CreateThread(ctx, CreateThreadInput{
		ProjectID:      proj.ID,
		Title:          "Nested WT 1",
		ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
		CreateWorktree: true,
	})
	if err != nil {
		t.Fatalf("CreateThread t1: %v", err)
	}
	t2, err := engine.Threads.CreateThread(ctx, CreateThreadInput{
		ProjectID:      proj.ID,
		Title:          "Nested WT 2",
		ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
		CreateWorktree: true,
	})
	if err != nil {
		t.Fatalf("CreateThread t2: %v", err)
	}
	if !checkpoint.PathContains(workspaceRoot, t1.Thread.WorktreePath) {
		t.Fatalf("expected t1 worktree %q nested inside %q", t1.Thread.WorktreePath, workspaceRoot)
	}

	if _, err := engine.Dispatch(ctx, domain.ThreadDeleteCommand{
		BaseCommand: domain.BaseCommand{ThreadID: t1.Thread.ID, Type: domain.CmdThreadDelete},
	}); err != nil {
		t.Fatalf("delete t1: %v", err)
	}
	if err := engine.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}

	if _, err := os.Stat(t1.Thread.WorktreePath); !os.IsNotExist(err) {
		t.Fatalf("expected nested worktree %q removed on thread delete, stat err=%v", t1.Thread.WorktreePath, err)
	}
	if _, err := os.Stat(t2.Thread.WorktreePath); err != nil {
		t.Fatalf("sibling worktree %q must remain intact: %v", t2.Thread.WorktreePath, err)
	}
	if _, err := os.Stat(workspaceRoot); err != nil {
		t.Fatalf("project root %q must remain intact: %v", workspaceRoot, err)
	}

	if err := engine.Workspaces.handleWorktreeCleanup(ctx, domain.OutboxEffect{
		ID:       domain.NewEffectID(),
		ThreadID: t2.Thread.ID,
		Request:  domain.OutboxEffectRequest{Type: domain.EffectWorktreeCleanup, WorktreePath: workspaceRoot},
	}); err != nil {
		t.Fatalf("handleWorktreeCleanup on project root: %v", err)
	}
	if _, err := os.Stat(workspaceRoot); err != nil {
		t.Fatalf("project root must never be deleted: %v", err)
	}
}

func TestMultiRepoForkAndDelegationPreserveAndProvisionRepoWorktrees(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	workspaceRoot := t.TempDir()
	apiRepo := initOrchestratorRepo(t, filepath.Join(workspaceRoot, "api"), map[string]string{"server.go": "package api\n"})
	webRepo := initOrchestratorRepo(t, filepath.Join(workspaceRoot, "web"), map[string]string{"index.ts": "export const v = 1;\n"})

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	adapter := mock.New(mock.WithInstanceID("mock"))
	reg := provider.NewRegistry()
	if err := reg.Register(adapter); err != nil {
		t.Fatalf("register mock: %v", err)
	}
	engine, err := NewEngine(EngineConfig{
		Store:              st,
		Registry:           reg,
		Checkpoints:        checkpoint.NewStore(),
		WorkerCount:        1,
		WorkerPollInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := engine.Start(ctx); err != nil {
		t.Fatalf("engine.Start: %v", err)
	}
	defer func() { _ = engine.Close(context.Background()) }()

	proj, err := engine.Projects.AddProject(ctx, AddProjectInput{
		Title:         "Platform",
		WorkspaceRoot: workspaceRoot,
	})
	if err != nil {
		t.Fatalf("AddProject: %v", err)
	}
	proj, err = engine.Projects.MutateProject(ctx, proj.ID, func(p *domain.Project) error {
		p.Repositories = []domain.ProjectRepository{
			{Name: "api", Path: apiRepo},
			{Name: "web", Path: webRepo},
		}
		return nil
	})
	if err != nil {
		t.Fatalf("MutateProject: %v", err)
	}

	parent, err := engine.Threads.CreateThread(ctx, CreateThreadInput{
		ProjectID:      proj.ID,
		Title:          "Parent Multi",
		ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
		CreateWorktree: true,
	})
	if err != nil {
		t.Fatalf("CreateThread parent: %v", err)
	}
	if len(parent.Thread.RepoWorktrees) != 2 {
		t.Fatalf("expected 2 parent repo worktrees, got %+v", parent.Thread.RepoWorktrees)
	}

	parentAPIWT := parent.Thread.RepoWorktrees[0].WorktreePath
	if err := os.WriteFile(filepath.Join(parentAPIWT, "parent_only.go"), []byte("package api\n// parent-only\n"), 0o644); err != nil {
		t.Fatalf("write parent-only file: %v", err)
	}
	for _, args := range [][]string{{"add", "parent_only.go"}, {"commit", "-m", "parent-only commit"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = parentAPIWT
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}

	reusedFork, err := engine.Transfers.ForkThread(ctx, domain.ThreadForkCommand{
		BaseCommand:    domain.NewBaseCommand(parent.Thread.ID, domain.CmdThreadFork),
		SourceThreadID: parent.Thread.ID,
		Title:          "Reused Fork",
	})
	if err != nil {
		t.Fatalf("ForkThread reuse: %v", err)
	}
	if len(reusedFork.Projection.Thread.RepoWorktrees) != 2 {
		t.Fatalf("reused fork lost RepoWorktrees: %+v", reusedFork.Projection.Thread.RepoWorktrees)
	}
	if reusedFork.Projection.Thread.RepoWorktrees[0].WorktreePath != parent.Thread.RepoWorktrees[0].WorktreePath {
		t.Fatalf("reused fork worktree path mismatch: got %+v want %+v", reusedFork.Projection.Thread.RepoWorktrees, parent.Thread.RepoWorktrees)
	}

	newWTFork, err := engine.Transfers.ForkThread(ctx, domain.ThreadForkCommand{
		BaseCommand:    domain.NewBaseCommand(parent.Thread.ID, domain.CmdThreadFork),
		SourceThreadID: parent.Thread.ID,
		Title:          "Isolated Fork",
		Workspace:      &domain.WorkspaceStrategy{Type: domain.WorkspaceStrategyWorktree},
	})
	if err != nil {
		t.Fatalf("ForkThread new worktree: %v", err)
	}
	if len(newWTFork.Projection.Thread.RepoWorktrees) != 2 {
		t.Fatalf("new-worktree fork missing RepoWorktrees: %+v", newWTFork.Projection.Thread.RepoWorktrees)
	}
	for i, rw := range newWTFork.Projection.Thread.RepoWorktrees {
		if rw.WorktreePath == parent.Thread.RepoWorktrees[i].WorktreePath {
			t.Fatalf("new-worktree fork reused parent repo worktree path %q", rw.WorktreePath)
		}
		if _, err := os.Stat(rw.WorktreePath); err != nil {
			t.Fatalf("fork repo worktree %q missing on disk: %v", rw.WorktreePath, err)
		}
	}
	if _, err := os.Stat(filepath.Join(newWTFork.Projection.Thread.RepoWorktrees[0].WorktreePath, "parent_only.go")); err != nil {
		t.Fatalf("isolated fork did not inherit parent-only commit: %v", err)
	}

	adapter.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
	sent, err := engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.NewBaseCommand(parent.Thread.ID, domain.CmdMessageDispatch),
		Text:        "delegate work",
	})
	if err != nil || sent.RunID == nil {
		t.Fatalf("SendMessage parent: run=%v err=%v", sent.RunID, err)
	}
	if _, err := engine.Threads.WaitForCondition(ctx, parent.Thread.ID, func(p domain.ThreadProjection) bool {
		active := CommandPolicy{}.ActiveRun(&p)
		return active != nil && active.Status == domain.RunStatusRunning
	}); err != nil {
		t.Fatalf("wait for running parent: %v", err)
	}

	adapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"reused child done"}})
	reusedChild, err := engine.Delegation.SpawnSubagent(ctx, domain.DelegatedTaskRequestCommand{
		BaseCommand: domain.NewBaseCommand(parent.Thread.ID, domain.CmdDelegatedTaskRequest),
		Task:        "inspect repos",
	})
	if err != nil {
		t.Fatalf("SpawnSubagent reuse: %v", err)
	}
	reusedChildProj, ok, err := engine.Threads.GetThreadProjection(ctx, reusedChild.ChildThreadID)
	if err != nil || !ok {
		t.Fatalf("GetThreadProjection reused child: ok=%v err=%v", ok, err)
	}
	if len(reusedChildProj.Thread.RepoWorktrees) != 2 || reusedChildProj.Thread.RepoWorktrees[0].WorktreePath != parent.Thread.RepoWorktrees[0].WorktreePath {
		t.Fatalf("delegated task lost parent RepoWorktrees: %+v", reusedChildProj.Thread.RepoWorktrees)
	}

	adapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"isolated child done"}})
	isolatedChild, err := engine.Delegation.SpawnSubagent(ctx, domain.DelegatedTaskRequestCommand{
		BaseCommand: domain.NewBaseCommand(parent.Thread.ID, domain.CmdDelegatedTaskRequest),
		Task:        "edit in isolated worktree",
		Workspace:   &domain.WorkspaceStrategy{Type: domain.WorkspaceStrategyWorktree},
	})
	if err != nil {
		t.Fatalf("SpawnSubagent isolated worktree: %v", err)
	}
	isolatedChildProj, ok, err := engine.Threads.GetThreadProjection(ctx, isolatedChild.ChildThreadID)
	if err != nil || !ok {
		t.Fatalf("GetThreadProjection isolated child: ok=%v err=%v", ok, err)
	}
	if len(isolatedChildProj.Thread.RepoWorktrees) != 2 {
		t.Fatalf("isolated delegated task missing RepoWorktrees: %+v", isolatedChildProj.Thread.RepoWorktrees)
	}
	for i, rw := range isolatedChildProj.Thread.RepoWorktrees {
		if rw.WorktreePath == parent.Thread.RepoWorktrees[i].WorktreePath {
			t.Fatalf("isolated delegated task reused parent repo worktree path %q", rw.WorktreePath)
		}
		if _, err := os.Stat(rw.WorktreePath); err != nil {
			t.Fatalf("isolated child repo worktree %q missing on disk: %v", rw.WorktreePath, err)
		}
	}
}

func TestWorktreeCleanupGuardsPausedNestedAndInspectionError(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	repo := initOrchestratorRepo(t, filepath.Join(t.TempDir(), "repo"), map[string]string{"main.go": "package main\n"})
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	reg := provider.NewRegistry()
	if err := reg.Register(mock.New(mock.WithInstanceID("mock"))); err != nil {
		t.Fatalf("register mock: %v", err)
	}
	engine, err := NewEngine(EngineConfig{
		Store:              st,
		Registry:           reg,
		Checkpoints:        checkpoint.NewStore(),
		WorkerCount:        1,
		WorkerPollInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := engine.Start(ctx); err != nil {
		t.Fatalf("engine.Start: %v", err)
	}
	defer func() { _ = engine.Close(context.Background()) }()

	proj, err := engine.Projects.AddProject(ctx, AddProjectInput{
		Title:         "CleanupSafety",
		WorkspaceRoot: repo,
	})
	if err != nil {
		t.Fatalf("AddProject: %v", err)
	}

	newWT := func(title string) domain.ThreadProjection {
		tp, err := engine.Threads.CreateThread(ctx, CreateThreadInput{
			ProjectID:      proj.ID,
			Title:          title,
			ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
			CreateWorktree: true,
		})
		if err != nil {
			t.Fatalf("CreateThread %s: %v", title, err)
		}
		return tp
	}

	pausedThread := newWT("paused")
	pausedDirs, err := checkpoint.ResolveRepoMetadataDirs(ctx, pausedThread.Thread.WorktreePath)
	if err != nil {
		t.Fatalf("ResolveRepoMetadataDirs: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pausedDirs.GitDir, "CHERRY_PICK_HEAD"), []byte("deadbeef\n"), 0o644); err != nil {
		t.Fatalf("write CHERRY_PICK_HEAD: %v", err)
	}
	if err := engine.Workspaces.handleWorktreeCleanup(ctx, domain.OutboxEffect{
		ID:       domain.NewEffectID(),
		ThreadID: pausedThread.Thread.ID,
		Request: domain.OutboxEffectRequest{
			Type:         domain.EffectWorktreeCleanup,
			WorktreePath: pausedThread.Thread.WorktreePath,
			ProtectDirty: true,
		},
	}); err != nil {
		t.Fatalf("handleWorktreeCleanup paused: %v", err)
	}
	if _, err := os.Stat(pausedThread.Thread.WorktreePath); err != nil {
		t.Fatalf("expected paused worktree preserved, stat err=%v", err)
	}

	nestedThread := newWT("nested")
	_ = initOrchestratorRepo(t, filepath.Join(nestedThread.Thread.WorktreePath, "sub-nested"), map[string]string{"x.txt": "x\n"})
	if err := engine.Workspaces.handleWorktreeCleanup(ctx, domain.OutboxEffect{
		ID:       domain.NewEffectID(),
		ThreadID: nestedThread.Thread.ID,
		Request: domain.OutboxEffectRequest{
			Type:         domain.EffectWorktreeCleanup,
			WorktreePath: nestedThread.Thread.WorktreePath,
			ProtectDirty: true,
		},
	}); err != nil {
		t.Fatalf("handleWorktreeCleanup nested: %v", err)
	}
	if _, err := os.Stat(nestedThread.Thread.WorktreePath); err != nil {
		t.Fatalf("expected worktree with nested repo preserved, stat err=%v", err)
	}

	brokenThread := newWT("broken")
	if err := os.WriteFile(filepath.Join(brokenThread.Thread.WorktreePath, ".git"), []byte("gitdir: /nonexistent/path\n"), 0o644); err != nil {
		t.Fatalf("corrupt .git: %v", err)
	}
	if err := engine.Workspaces.handleWorktreeCleanup(ctx, domain.OutboxEffect{
		ID:       domain.NewEffectID(),
		ThreadID: brokenThread.Thread.ID,
		Request: domain.OutboxEffectRequest{
			Type:         domain.EffectWorktreeCleanup,
			WorktreePath: brokenThread.Thread.WorktreePath,
			ProtectDirty: true,
		},
	}); err == nil {
		t.Fatal("expected handleWorktreeCleanup to fail closed on corrupted worktree metadata")
	}
	if _, err := os.Stat(brokenThread.Thread.WorktreePath); err != nil {
		t.Fatalf("expected broken worktree preserved on inspection failure, stat err=%v", err)
	}

	forceThread := newWT("force-delete")
	if err := os.WriteFile(filepath.Join(forceThread.Thread.WorktreePath, "uncommitted.txt"), []byte("wip\n"), 0o644); err != nil {
		t.Fatalf("write uncommitted: %v", err)
	}
	if err := engine.Workspaces.handleWorktreeCleanup(ctx, domain.OutboxEffect{
		ID:       domain.NewEffectID(),
		ThreadID: forceThread.Thread.ID,
		Request: domain.OutboxEffectRequest{
			Type:         domain.EffectWorktreeCleanup,
			WorktreePath: forceThread.Thread.WorktreePath,
			ProtectDirty: false,
		},
	}); err != nil {
		t.Fatalf("handleWorktreeCleanup force: %v", err)
	}
	if _, err := os.Stat(forceThread.Thread.WorktreePath); !os.IsNotExist(err) {
		t.Fatalf("expected force cleanup to remove worktree, stat err=%v", err)
	}
}

func TestSharedCheckoutGuardBlocksConcurrentBranchMutation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	repo := initOrchestratorRepo(t, filepath.Join(t.TempDir(), "shared-repo"), map[string]string{"main.go": "package main\n"})
	cmd := exec.Command("git", "branch", "feature-switch")
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git branch: %v\n%s", err, string(out))
	}
	initialBranch, err := checkpoint.CurrentBranch(ctx, repo)
	if err != nil {
		t.Fatalf("CurrentBranch: %v", err)
	}

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	adapter := mock.New(mock.WithInstanceID("mock"))
	adapter.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
	reg := provider.NewRegistry()
	if err := reg.Register(adapter); err != nil {
		t.Fatalf("register mock: %v", err)
	}
	engine, err := NewEngine(EngineConfig{
		Store:              st,
		Registry:           reg,
		Checkpoints:        checkpoint.NewStore(),
		WorkerCount:        2,
		WorkerPollInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := engine.Start(ctx); err != nil {
		t.Fatalf("engine.Start: %v", err)
	}
	defer func() { _ = engine.Close(context.Background()) }()

	proj, err := engine.Projects.AddProject(ctx, AddProjectInput{
		Title:         "SharedCheckout",
		WorkspaceRoot: repo,
	})
	if err != nil {
		t.Fatalf("AddProject: %v", err)
	}

	activeThread, err := engine.Threads.CreateThread(ctx, CreateThreadInput{
		ProjectID:      proj.ID,
		Title:          "Active Agent Thread",
		ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
	})
	if err != nil {
		t.Fatalf("CreateThread active: %v", err)
	}
	otherThread, err := engine.Threads.CreateThread(ctx, CreateThreadInput{
		ProjectID:      proj.ID,
		Title:          "Second Shared Thread",
		ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
	})
	if err != nil {
		t.Fatalf("CreateThread other: %v", err)
	}
	isolatedThread, err := engine.Threads.CreateThread(ctx, CreateThreadInput{
		ProjectID:      proj.ID,
		Title:          "Isolated Worktree Thread",
		ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
		CreateWorktree: true,
	})
	if err != nil {
		t.Fatalf("CreateThread isolated: %v", err)
	}

	if _, err := engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.NewBaseCommand(activeThread.Thread.ID, domain.CmdMessageDispatch),
		Text:        "hold checkout",
	}); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		p, ok, err := engine.Threads.GetThreadProjection(ctx, activeThread.Thread.ID)
		if err == nil && ok && engine.policy.ActiveRun(&p) != nil && engine.policy.ActiveRun(&p).Status == domain.RunStatusRunning {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for active thread run to start")
		}
		time.Sleep(15 * time.Millisecond)
	}

	err = engine.Workspaces.SwitchBranch(ctx, repo, "feature-switch", otherThread.Thread.ID)
	if !errors.Is(err, ErrSharedCheckoutBusy) || !errors.Is(err, ErrActiveRunInProgress) {
		t.Fatalf("expected ErrSharedCheckoutBusy on shared checkout switch, got %v", err)
	}
	if !strings.Contains(err.Error(), string(activeThread.Thread.ID)) || !strings.Contains(err.Error(), "Active Agent Thread") {
		t.Fatalf("expected error to identify holding thread, got %q", err.Error())
	}
	curBranch, err := checkpoint.CurrentBranch(ctx, repo)
	if err != nil || curBranch != initialBranch {
		t.Fatalf("branch mutated despite conflict: got %q, want %q (err=%v)", curBranch, initialBranch, err)
	}

	targetBranch := "feature-switch"
	if _, err := engine.Dispatch(ctx, domain.ThreadMetadataUpdateCommand{
		BaseCommand: domain.NewBaseCommand(otherThread.Thread.ID, domain.CmdThreadMetadataUpdate),
		Branch:      &targetBranch,
	}); !errors.Is(err, ErrSharedCheckoutBusy) {
		t.Fatalf("expected ErrSharedCheckoutBusy on metadata branch mutation, got %v", err)
	}

	if err := engine.Workspaces.AssertCheckoutIdle(ctx, isolatedThread.Thread.WorktreePath, isolatedThread.Thread.ID); err != nil {
		t.Fatalf("expected isolated worktree checkout to remain idle, got %v", err)
	}

	if _, err := engine.Dispatch(ctx, domain.RunInterruptCommand{
		BaseCommand: domain.NewBaseCommand(activeThread.Thread.ID, domain.CmdRunInterrupt),
	}); err != nil {
		t.Fatalf("RunInterrupt: %v", err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		p, ok, err := engine.Threads.GetThreadProjection(ctx, activeThread.Thread.ID)
		if err == nil && ok && engine.policy.ActiveRun(&p) == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for active thread run to stop")
		}
		time.Sleep(15 * time.Millisecond)
	}

	if err := engine.Workspaces.SwitchBranch(ctx, repo, "feature-switch", otherThread.Thread.ID); err != nil {
		t.Fatalf("SwitchBranch after active run stopped: %v", err)
	}
	curBranch, err = checkpoint.CurrentBranch(ctx, repo)
	if err != nil || curBranch != "feature-switch" {
		t.Fatalf("expected branch feature-switch after switch, got %q (err=%v)", curBranch, err)
	}
}
