package orchestrator

import (
	"context"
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
