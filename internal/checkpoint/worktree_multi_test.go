package checkpoint

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/domain"
)

func initTestGitRepo(t *testing.T, dir string, files map[string]string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	runGitTest(t, dir, "init")
	runGitTest(t, dir, "config", "user.name", "Test User")
	runGitTest(t, dir, "config", "user.email", "test@example.com")
	runGitTest(t, dir, "config", "protocol.file.allow", "always")
	for rel, content := range files {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir parent %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}
	runGitTest(t, dir, "add", ".")
	runGitTest(t, dir, "commit", "-m", "initial")
	canon, err := CanonicalizePath(dir)
	if err != nil {
		t.Fatalf("canonicalize %s: %v", dir, err)
	}
	return canon
}

func runGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestDiscoverRepositoriesNestedTrackedAndIgnored(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	api := initTestGitRepo(t, filepath.Join(root, "api"), map[string]string{"main.go": "package api\n"})
	web := initTestGitRepo(t, filepath.Join(root, "web"), map[string]string{"index.ts": "export {}\n"})
	_ = initTestGitRepo(t, filepath.Join(root, "legacy"), map[string]string{"old.txt": "old\n"})
	ext := initTestGitRepo(t, filepath.Join(t.TempDir(), "shared-lib"), map[string]string{"lib.go": "package lib\n"})

	repos, err := DiscoverRepositories(ctx, root, []string{ext}, []string{"legacy"})
	if err != nil {
		t.Fatalf("DiscoverRepositories: %v", err)
	}
	if len(repos) != 3 {
		t.Fatalf("expected 3 repos (api, web, shared-lib), got %d: %+v", len(repos), repos)
	}
	paths := map[string]bool{}
	tracked := map[string]bool{}
	for _, r := range repos {
		paths[r.Path] = true
		if r.Tracked {
			tracked[r.Path] = true
		}
	}
	if !paths[api] || !paths[web] || !paths[ext] {
		t.Fatalf("unexpected discovered repo paths: %+v", repos)
	}
	if !tracked[ext] {
		t.Fatalf("expected external repo %s to be marked Tracked", ext)
	}

	single, err := DiscoverRepositories(ctx, api, nil, nil)
	if err != nil {
		t.Fatalf("DiscoverRepositories single: %v", err)
	}
	if len(single) != 1 || single[0].Path != api {
		t.Fatalf("expected single repo %s, got %+v", api, single)
	}
}

func TestCreateWorktreeWithSubmodulesSparseAndLayoutHook(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "protocol.file.allow")
	t.Setenv("GIT_CONFIG_VALUE_0", "always")
	ctx := context.Background()

	nestedSub := initTestGitRepo(t, filepath.Join(t.TempDir(), "nested-sub"), map[string]string{"deep.txt": "deep\n"})
	subRepo := initTestGitRepo(t, filepath.Join(t.TempDir(), "sub-repo"), map[string]string{"sub.txt": "sub\n"})
	runGitTest(t, subRepo, "-c", "protocol.file.allow=always", "submodule", "add", nestedSub, "nested")
	runGitTest(t, subRepo, "commit", "-m", "add nested submodule")

	mainRepo := initTestGitRepo(t, filepath.Join(t.TempDir(), "main-repo"), map[string]string{
		"src/app.go":    "package app\n",
		"docs/guide.md": "# guide\n",
	})
	runGitTest(t, mainRepo, "-c", "protocol.file.allow=always", "submodule", "add", subRepo, "deps/sub")
	runGitTest(t, mainRepo, "commit", "-m", "add submodule")

	patternsFile := filepath.Join(t.TempDir(), "sparse-patterns.txt")
	if err := os.WriteFile(patternsFile, []byte("/*\n!/*/\n/src/\n"), 0o644); err != nil {
		t.Fatalf("write sparse patterns: %v", err)
	}

	wtSparse := filepath.Join(t.TempDir(), "wt-sparse")
	if _, err := CreateWorktree(ctx, mainRepo, "", "feat-sparse", wtSparse,
		WithWorktreeSubmodules(string(domain.WorktreeSubmodulesNone)),
		WithWorktreeSparsePatternsPath(patternsFile),
		WithWorktreeLayoutHook("echo hook-ran > .layout-hook-marker"),
	); err != nil {
		t.Fatalf("CreateWorktree sparse+hook: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wtSparse, "src/app.go")); err != nil {
		t.Fatalf("expected src/app.go in sparse worktree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wtSparse, "docs/guide.md")); !os.IsNotExist(err) {
		t.Fatalf("expected docs/guide.md to be excluded by sparse-checkout, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(wtSparse, ".layout-hook-marker")); err != nil {
		t.Fatalf("expected layout hook marker: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wtSparse, "deps/sub/sub.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected submodule not initialized under mode none")
	}

	wtRec := filepath.Join(t.TempDir(), "wt-recursive")
	if _, err := CreateWorktree(ctx, mainRepo, "", "feat-recursive", wtRec,
		WithWorktreeSubmodules(string(domain.WorktreeSubmodulesRecursive)),
	); err != nil {
		t.Fatalf("CreateWorktree recursive submodules: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wtRec, "deps/sub/sub.txt")); err != nil {
		t.Fatalf("expected submodule sub.txt initialized: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wtRec, "deps/sub/nested/deep.txt")); err != nil {
		t.Fatalf("expected nested submodule deep.txt initialized recursively: %v", err)
	}
}

func TestIsWorktreeDirty(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	bareRemote := filepath.Join(t.TempDir(), "origin.git")
	if err := os.MkdirAll(bareRemote, 0o755); err != nil {
		t.Fatalf("mkdir bare: %v", err)
	}
	runGitTest(t, bareRemote, "init", "--bare")

	repo := initTestGitRepo(t, filepath.Join(t.TempDir(), "repo"), map[string]string{"a.txt": "v1\n"})
	runGitTest(t, repo, "remote", "add", "origin", bareRemote)
	defaultBranch := runGitTest(t, repo, "rev-parse", "--abbrev-ref", "HEAD")
	runGitTest(t, repo, "push", "-u", "origin", defaultBranch)

	wt := filepath.Join(t.TempDir(), "wt-clean")
	if _, err := CreateWorktree(ctx, repo, "", "feature-clean", wt); err != nil {
		t.Fatalf("CreateWorktree: %v", err)
	}

	status, err := IsWorktreeDirty(ctx, wt)
	if err != nil {
		t.Fatalf("IsWorktreeDirty clean: %v", err)
	}
	if status.Dirty() {
		t.Fatalf("expected clean worktree, got %+v", status)
	}

	// Uncommitted file triggers dirty protection.
	untracked := filepath.Join(wt, "untracked.txt")
	if err := os.WriteFile(untracked, []byte("wip\n"), 0o644); err != nil {
		t.Fatalf("write untracked: %v", err)
	}
	status, err = IsWorktreeDirty(ctx, wt)
	if err != nil {
		t.Fatalf("IsWorktreeDirty uncommitted: %v", err)
	}
	if !status.Dirty() || !status.HasUncommitted {
		t.Fatalf("expected uncommitted dirty status, got %+v", status)
	}

	// Commit locally without pushing -> unpushed triggers dirty protection.
	runGitTest(t, wt, "add", "untracked.txt")
	runGitTest(t, wt, "commit", "-m", "local work")
	status, err = IsWorktreeDirty(ctx, wt)
	if err != nil {
		t.Fatalf("IsWorktreeDirty unpushed: %v", err)
	}
	if !status.Dirty() || !status.HasUnpushed {
		t.Fatalf("expected unpushed dirty status, got %+v", status)
	}

	// Push to origin -> clean again.
	runGitTest(t, wt, "push", "-u", "origin", "feature-clean")
	status, err = IsWorktreeDirty(ctx, wt)
	if err != nil {
		t.Fatalf("IsWorktreeDirty pushed: %v", err)
	}
	if status.Dirty() {
		t.Fatalf("expected clean after push, got %+v", status)
	}
}

func TestMultiRepoCaptureDiffAndAtomicRestore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	api := initTestGitRepo(t, filepath.Join(t.TempDir(), "api"), map[string]string{"handler.go": "v1\n"})
	web := initTestGitRepo(t, filepath.Join(t.TempDir(), "web"), map[string]string{"app.ts": "v1\n"})

	store := NewStore()
	targets := []RepoTarget{
		{Name: "api", Dir: api},
		{Name: "web", Dir: web},
	}

	baseRef, err := RefName("thr_multi", 0)
	if err != nil {
		t.Fatalf("RefName base: %v", err)
	}
	baseCommits, err := store.CaptureMulti(ctx, targets, "thr_multi", 0, "", false)
	if err != nil {
		t.Fatalf("CaptureMulti baseline: %v", err)
	}
	if len(baseCommits) != 2 {
		t.Fatalf("expected 2 repo commits, got %+v", baseCommits)
	}

	if err := os.WriteFile(filepath.Join(api, "handler.go"), []byte("v2\n"), 0o644); err != nil {
		t.Fatalf("write api: %v", err)
	}
	if err := os.WriteFile(filepath.Join(web, "app.ts"), []byte("v2\n"), 0o644); err != nil {
		t.Fatalf("write web: %v", err)
	}

	turnRef, err := RefName("thr_multi", 1)
	if err != nil {
		t.Fatalf("RefName turn 1: %v", err)
	}
	if _, err := store.CaptureMulti(ctx, targets, "thr_multi", 1, baseRef, false); err != nil {
		t.Fatalf("CaptureMulti turn 1: %v", err)
	}

	diff, err := store.DiffRefsMulti(ctx, targets, baseRef, turnRef)
	if err != nil {
		t.Fatalf("DiffRefsMulti: %v", err)
	}
	if len(diff.Files) != 2 {
		t.Fatalf("expected 2 changed files across repos, got %+v", diff.Files)
	}
	if !strings.Contains(diff.Patch, "api/handler.go") || !strings.Contains(diff.Patch, "web/app.ts") {
		t.Fatalf("expected prefixed paths in aggregated patch:\n%s", diff.Patch)
	}

	// Verify atomic precondition check: if one repo lacks the target ref, neither repo is mutated.
	missingRef, err := RefName("thr_multi", 99)
	if err != nil {
		t.Fatalf("RefName missing: %v", err)
	}
	if err := store.RestoreRefMulti(ctx, targets, missingRef); err == nil {
		t.Fatal("expected RestoreRefMulti to fail when ref is missing")
	}
	apiData, _ := os.ReadFile(filepath.Join(api, "handler.go"))
	if string(apiData) != "v2\n" {
		t.Fatalf("expected api untouched after failed precondition check, got %q", string(apiData))
	}

	// Now perform valid atomic multi-repo restore to baseline.
	if err := store.RestoreRefMulti(ctx, targets, baseRef); err != nil {
		t.Fatalf("RestoreRefMulti baseline: %v", err)
	}
	apiData, _ = os.ReadFile(filepath.Join(api, "handler.go"))
	webData, _ := os.ReadFile(filepath.Join(web, "app.ts"))
	if string(apiData) != "v1\n" || string(webData) != "v1\n" {
		t.Fatalf("expected both repos restored to v1, got api=%q web=%q", string(apiData), string(webData))
	}
}
