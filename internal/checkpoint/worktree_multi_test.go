package checkpoint

import (
	"context"
	"errors"
	"fmt"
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

func TestSparseWorktreeStagePreservesSkipWorktreeBits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	mainRepo := initTestGitRepo(t, filepath.Join(t.TempDir(), "main-repo"), map[string]string{
		"src/app.go":       "package app\n",
		"src/remove.go":    "package app\nfunc removeMe() {}\n",
		"docs/guide.md":    "# guide\n",
		"other/secret.txt": "keep\n",
	})
	patternsFile := filepath.Join(t.TempDir(), "sparse-patterns.txt")
	if err := os.WriteFile(patternsFile, []byte("/*\n!/*/\n/src/\n"), 0o644); err != nil {
		t.Fatalf("write sparse patterns: %v", err)
	}

	wtSparse := filepath.Join(t.TempDir(), "wt-sparse")
	if _, err := CreateWorktree(ctx, mainRepo, "", "feat-sparse-stage", wtSparse,
		WithWorktreeSparsePatternsPath(patternsFile),
	); err != nil {
		t.Fatalf("CreateWorktree sparse: %v", err)
	}

	cleanDiff, err := UncommittedDiff(ctx, wtSparse)
	if err != nil {
		t.Fatalf("UncommittedDiff clean sparse worktree: %v", err)
	}
	if len(cleanDiff.Files) != 0 {
		t.Fatalf("expected clean sparse worktree diff to have 0 files, got %+v", cleanDiff.Files)
	}

	store := NewStore()
	cp0, err := store.CaptureBaseline(ctx, wtSparse, "sparse-wt")
	if err != nil {
		t.Fatalf("CaptureBaseline: %v", err)
	}
	baseTreeFiles := strings.Fields(runGitTest(t, wtSparse, "ls-tree", "-r", "--name-only", cp0.CommitOID))
	for _, keep := range []string{"docs/guide.md", "other/secret.txt", "src/app.go", "src/remove.go"} {
		if !strings.Contains(" "+strings.Join(baseTreeFiles, " ")+" ", " "+keep+" ") {
			t.Fatalf("baseline checkpoint tree lost %q: %v", keep, baseTreeFiles)
		}
	}

	if err := os.WriteFile(filepath.Join(wtSparse, "src", "app.go"), []byte("package app\n// edited\n"), 0o644); err != nil {
		t.Fatalf("edit src/app.go: %v", err)
	}
	if err := os.Remove(filepath.Join(wtSparse, "src", "remove.go")); err != nil {
		t.Fatalf("remove src/remove.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wtSparse, "src", "new.go"), []byte("package app\nfunc brandNew() {}\n"), 0o644); err != nil {
		t.Fatalf("write src/new.go: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(wtSparse, "docs"), 0o755); err != nil {
		t.Fatalf("mkdir docs: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wtSparse, "docs", "extra.md"), []byte("extra\n"), 0o644); err != nil {
		t.Fatalf("write docs/extra.md: %v", err)
	}

	dirtyDiff, err := UncommittedDiff(ctx, wtSparse)
	if err != nil {
		t.Fatalf("UncommittedDiff dirty sparse worktree: %v", err)
	}
	gotStatuses := make(map[string]FileChangeStatus, len(dirtyDiff.Files))
	for _, f := range dirtyDiff.Files {
		gotStatuses[f.Path] = f.Status
	}
	wantStatuses := map[string]FileChangeStatus{
		"docs/extra.md": FileAdded,
		"src/app.go":    FileModified,
		"src/new.go":    FileAdded,
		"src/remove.go": FileDeleted,
	}
	if len(gotStatuses) != len(wantStatuses) {
		t.Fatalf("dirty sparse diff files = %+v, want %+v", gotStatuses, wantStatuses)
	}
	for p, want := range wantStatuses {
		if gotStatuses[p] != want {
			t.Fatalf("dirty sparse diff %s = %q, want %q", p, gotStatuses[p], want)
		}
	}

	cp1, err := store.CaptureTurn(ctx, wtSparse, "sparse-wt", 1)
	if err != nil {
		t.Fatalf("CaptureTurn: %v", err)
	}
	turnTreeFiles := strings.Fields(runGitTest(t, wtSparse, "ls-tree", "-r", "--name-only", cp1.CommitOID))
	for _, keep := range []string{"docs/guide.md", "other/secret.txt"} {
		if !strings.Contains(" "+strings.Join(turnTreeFiles, " ")+" ", " "+keep+" ") {
			t.Fatalf("turn checkpoint tree lost sparse-excluded %q: %v", keep, turnTreeFiles)
		}
	}

	lsFiles := runGitTest(t, wtSparse, "ls-files", "-t")
	if !strings.Contains(lsFiles, "S docs/guide.md") || !strings.Contains(lsFiles, "S other/secret.txt") {
		t.Fatalf("real index lost SKIP_WORKTREE bits:\n%s", lsFiles)
	}
	if _, err := os.Stat(filepath.Join(wtSparse, "docs", "guide.md")); !os.IsNotExist(err) {
		t.Fatalf("docs/guide.md should remain absent from disk, stat err=%v", err)
	}

	if err := store.RestoreRef(ctx, wtSparse, cp0.Ref); err != nil {
		t.Fatalf("RestoreRef: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(wtSparse, "src", "app.go")); err != nil || string(got) != "package app\n" {
		t.Fatalf("restored src/app.go = %q, err=%v", string(got), err)
	}
	if _, err := os.Stat(filepath.Join(wtSparse, "src", "remove.go")); err != nil {
		t.Fatalf("expected src/remove.go restored: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wtSparse, "docs", "guide.md")); !os.IsNotExist(err) {
		t.Fatalf("docs/guide.md materialized on restore, stat err=%v", err)
	}
}

func TestMultiRepoDiffFilePathsAndRestorePreconditions(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "protocol.file.allow")
	t.Setenv("GIT_CONFIG_VALUE_0", "always")
	ctx := context.Background()

	nestedSub := initTestGitRepo(t, filepath.Join(t.TempDir(), "nested-sub"), map[string]string{"deep.txt": "deep-v1\n"})
	subRepo := initTestGitRepo(t, filepath.Join(t.TempDir(), "sub-repo"), map[string]string{"sub.txt": "sub-v1\n"})
	runGitTest(t, subRepo, "-c", "protocol.file.allow=always", "submodule", "add", nestedSub, "nested")
	runGitTest(t, subRepo, "commit", "-m", "add nested submodule")

	api := initTestGitRepo(t, filepath.Join(t.TempDir(), "api"), map[string]string{"handler.go": "v1\n"})
	runGitTest(t, api, "-c", "protocol.file.allow=always", "submodule", "add", subRepo, "deps/sub")
	runGitTest(t, api, "submodule", "update", "--init", "--recursive")
	runGitTest(t, api, "commit", "-m", "add submodule")

	web := initTestGitRepo(t, filepath.Join(t.TempDir(), "web"), map[string]string{"app.ts": "v1\n"})

	store := NewStore()
	targets := []RepoTarget{
		{Name: "web", Dir: web},
		{Name: "api", Dir: api},
	}

	baseRef, err := RefName("thr_multi_sub", 0)
	if err != nil {
		t.Fatalf("RefName base: %v", err)
	}
	if _, err := store.CaptureMulti(ctx, targets, "thr_multi_sub", 0, "", false); err != nil {
		t.Fatalf("CaptureMulti baseline: %v", err)
	}

	if err := os.WriteFile(filepath.Join(api, "handler.go"), []byte("v2\n"), 0o644); err != nil {
		t.Fatalf("write api: %v", err)
	}
	if err := os.WriteFile(filepath.Join(web, "app.ts"), []byte("v2\n"), 0o644); err != nil {
		t.Fatalf("write web: %v", err)
	}
	if err := os.WriteFile(filepath.Join(api, "deps", "sub", "nested", "deep.txt"), []byte("deep-v2\n"), 0o644); err != nil {
		t.Fatalf("write nested sub: %v", err)
	}

	turnRef, err := RefName("thr_multi_sub", 1)
	if err != nil {
		t.Fatalf("RefName turn 1: %v", err)
	}
	if _, err := store.CaptureMulti(ctx, targets, "thr_multi_sub", 1, baseRef, false); err != nil {
		t.Fatalf("CaptureMulti turn 1: %v", err)
	}

	filteredDiff, err := store.DiffRefsMulti(ctx, targets, baseRef, turnRef, WithDiffFilePaths("api/handler.go"))
	if err != nil {
		t.Fatalf("DiffRefsMulti filtered: %v", err)
	}
	if len(filteredDiff.Files) != 1 || filteredDiff.Files[0].Path != "api/handler.go" {
		t.Fatalf("DiffRefsMulti WithDiffFilePaths leaked non-matching repo files: %+v", filteredDiff.Files)
	}

	filteredUncommitted, err := UncommittedDiffMulti(ctx, targets, WithDiffFilePaths("api/handler.go"))
	if err != nil {
		t.Fatalf("UncommittedDiffMulti filtered: %v", err)
	}
	if len(filteredUncommitted.Files) != 1 || filteredUncommitted.Files[0].Path != "api/handler.go" {
		t.Fatalf("UncommittedDiffMulti WithDiffFilePaths leaked non-matching repo files: %+v", filteredUncommitted.Files)
	}

	nestedDir := filepath.Join(api, "deps", "sub", "nested")
	if err := store.DeleteRef(ctx, nestedDir, baseRef); err != nil {
		t.Fatalf("DeleteRef nested submodule: %v", err)
	}
	if err := store.RestoreRefMulti(ctx, targets, baseRef); err == nil {
		t.Fatal("expected RestoreRefMulti to fail when nested submodule lacks targetRef")
	}
	if got, _ := os.ReadFile(filepath.Join(web, "app.ts")); string(got) != "v2\n" {
		t.Fatalf("expected web untouched after nested submodule precondition failure, got %q", string(got))
	}

	if err := store.RestoreRefMulti(ctx, targets, baseRef, WithRestoreExcludePaths("api/deps/sub/nested", "api/handler.go")); err != nil {
		t.Fatalf("RestoreRefMulti with repo-prefixed excludes: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(web, "app.ts")); string(got) != "v1\n" {
		t.Fatalf("expected web/app.ts restored to v1, got %q", string(got))
	}
	if got, _ := os.ReadFile(filepath.Join(api, "handler.go")); string(got) != "v2\n" {
		t.Fatalf("expected excluded api/handler.go preserved at v2, got %q", string(got))
	}
	if got, _ := os.ReadFile(filepath.Join(nestedDir, "deep.txt")); string(got) != "deep-v2\n" {
		t.Fatalf("expected excluded nested submodule preserved at deep-v2, got %q", string(got))
	}
}

func TestIsWorktreeDirtyPausedStatesLooseAndReftable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	allStates := []struct {
		name           string
		isDir          bool
		updateRefInRef bool
	}{
		{name: "rebase-merge", isDir: true},
		{name: "rebase-apply", isDir: true},
		{name: "MERGE_HEAD"},
		{name: "MERGE_AUTOSTASH", updateRefInRef: true},
		{name: "CHERRY_PICK_HEAD", updateRefInRef: true},
		{name: "REVERT_HEAD", updateRefInRef: true},
		{name: "sequencer", isDir: true},
		{name: "BISECT_LOG"},
	}

	for _, refFormat := range []string{"files", "reftable"} {
		t.Run(refFormat, func(t *testing.T) {
			t.Parallel()
			bareRemote := filepath.Join(t.TempDir(), "origin.git")
			if err := os.MkdirAll(bareRemote, 0o755); err != nil {
				t.Fatalf("mkdir bare: %v", err)
			}
			runGitTest(t, bareRemote, "init", "--bare")

			repo := filepath.Join(t.TempDir(), "repo")
			if err := os.MkdirAll(repo, 0o755); err != nil {
				t.Fatalf("mkdir repo: %v", err)
			}
			runGitTest(t, repo, "init", "--ref-format="+refFormat)
			runGitTest(t, repo, "config", "user.name", "Test User")
			runGitTest(t, repo, "config", "user.email", "test@example.com")
			if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("v1\n"), 0o644); err != nil {
				t.Fatalf("write a.txt: %v", err)
			}
			runGitTest(t, repo, "add", ".")
			runGitTest(t, repo, "commit", "-m", "initial")
			runGitTest(t, repo, "remote", "add", "origin", bareRemote)
			defaultBranch := runGitTest(t, repo, "rev-parse", "--abbrev-ref", "HEAD")
			runGitTest(t, repo, "push", "-u", "origin", defaultBranch)

			wt := filepath.Join(t.TempDir(), "wt")
			if _, err := CreateWorktree(ctx, repo, "", "feat-"+refFormat, wt); err != nil {
				t.Fatalf("CreateWorktree: %v", err)
			}
			dirs, err := ResolveRepoMetadataDirs(ctx, wt)
			if err != nil {
				t.Fatalf("ResolveRepoMetadataDirs: %v", err)
			}
			headOID := runGitTest(t, wt, "rev-parse", "HEAD")

			for _, st := range allStates {
				t.Run(st.name, func(t *testing.T) {
					status, err := IsWorktreeDirty(ctx, wt)
					if err != nil {
						t.Fatalf("IsWorktreeDirty clean before %s: %v", st.name, err)
					}
					if status.Dirty() {
						t.Fatalf("expected clean before %s, got %+v", st.name, status)
					}

					statePath := filepath.Join(dirs.GitDir, st.name)
					usedReftableRef := refFormat == "reftable" && st.updateRefInRef
					switch {
					case usedReftableRef:
						runGitTest(t, wt, "update-ref", st.name, headOID)
						if _, statErr := os.Lstat(statePath); !os.IsNotExist(statErr) {
							t.Fatalf("expected %s to live in reftable rather than loose file, stat err=%v", st.name, statErr)
						}
					case st.isDir:
						if err := os.MkdirAll(statePath, 0o755); err != nil {
							t.Fatalf("mkdir %s: %v", statePath, err)
						}
					default:
						if err := os.WriteFile(statePath, []byte(headOID+"\n"), 0o644); err != nil {
							t.Fatalf("write %s: %v", statePath, err)
						}
					}

					status, err = IsWorktreeDirty(ctx, wt)
					if err != nil {
						t.Fatalf("IsWorktreeDirty with %s: %v", st.name, err)
					}
					if !status.Dirty() || status.PausedOperation != st.name {
						t.Fatalf("expected paused state %s to block cleanup, got %+v", st.name, status)
					}

					if usedReftableRef {
						runGitTest(t, wt, "update-ref", "-d", st.name)
					} else if err := os.RemoveAll(statePath); err != nil {
						t.Fatalf("remove %s: %v", statePath, err)
					}

					status, err = IsWorktreeDirty(ctx, wt)
					if err != nil {
						t.Fatalf("IsWorktreeDirty after clearing %s: %v", st.name, err)
					}
					if status.Dirty() {
						t.Fatalf("expected clean after clearing %s, got %+v", st.name, status)
					}
				})
			}
		})
	}
}

func TestIsWorktreeDirtySubmodulesNestedReposAndSymlinkBoundary(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "protocol.file.allow")
	t.Setenv("GIT_CONFIG_VALUE_0", "always")
	ctx := context.Background()

	subBare := filepath.Join(t.TempDir(), "sub-origin.git")
	if err := os.MkdirAll(subBare, 0o755); err != nil {
		t.Fatalf("mkdir subBare: %v", err)
	}
	runGitTest(t, subBare, "init", "--bare")

	subSeed := initTestGitRepo(t, filepath.Join(t.TempDir(), "sub-seed"), map[string]string{"sub.txt": "v1\n"})
	runGitTest(t, subSeed, "remote", "add", "origin", subBare)
	subBranch := runGitTest(t, subSeed, "rev-parse", "--abbrev-ref", "HEAD")
	runGitTest(t, subSeed, "push", "-u", "origin", subBranch)

	mainBare := filepath.Join(t.TempDir(), "main-origin.git")
	if err := os.MkdirAll(mainBare, 0o755); err != nil {
		t.Fatalf("mkdir mainBare: %v", err)
	}
	runGitTest(t, mainBare, "init", "--bare")

	mainRepo := initTestGitRepo(t, filepath.Join(t.TempDir(), "main-repo"), map[string]string{
		"app.txt":    "v1\n",
		".gitignore": "ext-link\n",
	})
	runGitTest(t, mainRepo, "-c", "protocol.file.allow=always", "submodule", "add", subBare, "deps/sub")
	runGitTest(t, mainRepo, "commit", "-m", "add submodule")
	runGitTest(t, mainRepo, "remote", "add", "origin", mainBare)
	mainBranch := runGitTest(t, mainRepo, "rev-parse", "--abbrev-ref", "HEAD")
	runGitTest(t, mainRepo, "push", "-u", "origin", mainBranch)

	wt := filepath.Join(t.TempDir(), "wt-sub")
	if _, err := CreateWorktree(ctx, mainRepo, "", "feat-sub", wt,
		WithWorktreeSubmodules(string(domain.WorktreeSubmodulesRecursive)),
	); err != nil {
		t.Fatalf("CreateWorktree: %v", err)
	}

	status, err := IsWorktreeDirty(ctx, wt)
	if err != nil {
		t.Fatalf("IsWorktreeDirty clean submodule: %v", err)
	}
	if status.Dirty() {
		t.Fatalf("expected clean worktree with clean submodule, got %+v", status)
	}

	subDir := filepath.Join(wt, "deps", "sub")
	if err := os.WriteFile(filepath.Join(subDir, "wip.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatalf("write submodule wip: %v", err)
	}
	status, err = IsWorktreeDirty(ctx, wt)
	if err != nil {
		t.Fatalf("IsWorktreeDirty dirty submodule: %v", err)
	}
	if !status.Dirty() || len(status.DirtySubmodules) == 0 {
		t.Fatalf("expected dirty submodule to block cleanup, got %+v", status)
	}

	runGitTest(t, subDir, "config", "user.name", "Test User")
	runGitTest(t, subDir, "config", "user.email", "test@example.com")
	runGitTest(t, subDir, "add", "wip.txt")
	runGitTest(t, subDir, "commit", "-m", "unpushed submodule commit")
	runGitTest(t, wt, "add", "deps/sub")
	runGitTest(t, wt, "commit", "-m", "bump submodule")
	runGitTest(t, wt, "push", "-u", "origin", "feat-sub")
	status, err = IsWorktreeDirty(ctx, wt)
	if err != nil {
		t.Fatalf("IsWorktreeDirty unpushed submodule: %v", err)
	}
	if !status.Dirty() || len(status.DirtySubmodules) == 0 {
		t.Fatalf("expected unpushed submodule commit to block cleanup even after parent push, got %+v", status)
	}

	runGitTest(t, subDir, "push", "origin", "HEAD:refs/heads/sub-feat")
	status, err = IsWorktreeDirty(ctx, wt)
	if err != nil {
		t.Fatalf("IsWorktreeDirty pushed submodule: %v", err)
	}
	if status.Dirty() {
		t.Fatalf("expected clean after pushing submodule, got %+v", status)
	}

	subMeta, err := ResolveRepoMetadataDirs(ctx, subDir)
	if err != nil {
		t.Fatalf("ResolveRepoMetadataDirs submodule: %v", err)
	}
	subPaused := filepath.Join(subMeta.GitDir, "rebase-merge")
	if err := os.MkdirAll(subPaused, 0o755); err != nil {
		t.Fatalf("mkdir submodule paused: %v", err)
	}
	status, err = IsWorktreeDirty(ctx, wt)
	if err != nil {
		t.Fatalf("IsWorktreeDirty paused submodule: %v", err)
	}
	if !status.Dirty() || len(status.DirtySubmodules) == 0 {
		t.Fatalf("expected paused submodule to block cleanup, got %+v", status)
	}
	if err := os.RemoveAll(subPaused); err != nil {
		t.Fatalf("remove submodule paused: %v", err)
	}

	nestedRepo := initTestGitRepo(t, filepath.Join(wt, "tools", "nested-repo"), map[string]string{"n.txt": "nested\n"})
	status, err = IsWorktreeDirty(ctx, wt)
	if err != nil {
		t.Fatalf("IsWorktreeDirty nested repo: %v", err)
	}
	if !status.Dirty() || len(status.NestedRepos) == 0 {
		t.Fatalf("expected nested repo to block cleanup, got %+v", status)
	}
	if err := os.RemoveAll(nestedRepo); err != nil {
		t.Fatalf("remove nested repo: %v", err)
	}

	outsideRepo := initTestGitRepo(t, filepath.Join(t.TempDir(), "outside-repo"), map[string]string{"o.txt": "outside\n"})
	if err := os.Symlink(outsideRepo, filepath.Join(wt, "ext-link")); err != nil {
		t.Fatalf("symlink outside repo: %v", err)
	}
	status, err = IsWorktreeDirty(ctx, wt)
	if err != nil {
		t.Fatalf("IsWorktreeDirty symlink outside: %v", err)
	}
	if status.Dirty() {
		t.Fatalf("expected symlink pointing outside worktree not to be followed, got %+v", status)
	}
}

func TestMultiRepoDiffPopulatesPerFileExpansionMetadata(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	container := t.TempDir()
	apiRepo := initTestGitRepo(t, filepath.Join(container, "api"), map[string]string{
		"handler.go": "line1\nline2\nline3\nline4\nline5\n",
	})
	webRepo := initTestGitRepo(t, filepath.Join(container, "web"), map[string]string{
		"app.ts": "w1\nw2\nw3\nw4\nw5\n",
	})

	wtRoot := filepath.Join(t.TempDir(), "wt")
	apiWT := filepath.Join(wtRoot, "api")
	webWT := filepath.Join(wtRoot, "web")
	if _, err := CreateWorktree(ctx, apiRepo, "", "wt-api-expand", apiWT); err != nil {
		t.Fatalf("CreateWorktree api: %v", err)
	}
	if _, err := CreateWorktree(ctx, webRepo, "", "wt-web-expand", webWT); err != nil {
		t.Fatalf("CreateWorktree web: %v", err)
	}

	targets := []RepoTarget{
		{Name: "api", Dir: apiWT},
		{Name: "web", Dir: webWT},
	}
	store := NewStore()
	baseRef, err := RefName("thr_multi_expand", 0)
	if err != nil {
		t.Fatalf("RefName base: %v", err)
	}
	if _, err := store.CaptureMulti(ctx, targets, "thr_multi_expand", 0, "", false); err != nil {
		t.Fatalf("CaptureMulti baseline: %v", err)
	}

	if err := os.WriteFile(filepath.Join(apiWT, "handler.go"), []byte("line1\nline2\nline3_cp1\nline4\nline5\n"), 0o644); err != nil {
		t.Fatalf("write api handler.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(webWT, "app.ts"), []byte("w1\nw2\nw3_cp1\nw4\nw5\n"), 0o644); err != nil {
		t.Fatalf("write web app.ts: %v", err)
	}

	turnRef, err := RefName("thr_multi_expand", 1)
	if err != nil {
		t.Fatalf("RefName turn: %v", err)
	}
	if _, err := store.CaptureMulti(ctx, targets, "thr_multi_expand", 1, baseRef, false); err != nil {
		t.Fatalf("CaptureMulti turn 1: %v", err)
	}

	cpDiff, err := store.DiffRefsMulti(ctx, targets, baseRef, turnRef)
	if err != nil {
		t.Fatalf("DiffRefsMulti: %v", err)
	}
	if len(cpDiff.Files) != 2 {
		t.Fatalf("DiffRefsMulti files = %+v, want 2 files", cpDiff.Files)
	}
	for _, f := range cpDiff.Files {
		if f.RepoDir == "" || f.RepoPath == "" || f.ContentRef == "" {
			t.Fatalf("DiffRefsMulti missing expansion metadata on %+v", f)
		}
		contents, err := ReadDiffFileContents(ctx, f.RepoDir, f.ContentRef, f.RepoPath)
		if err != nil {
			t.Fatalf("ReadDiffFileContents(%s) failed: %v", f.Path, err)
		}
		if len(contents.Lines) != 5 {
			t.Fatalf("ReadDiffFileContents(%s) lines = %v, want 5 lines", f.Path, contents.Lines)
		}
	}

	if err := os.WriteFile(filepath.Join(apiWT, "handler.go"), []byte("line1\nline2\nline3_working\nline4\nline5\n"), 0o644); err != nil {
		t.Fatalf("write working api handler.go: %v", err)
	}
	uncDiff, err := UncommittedDiffMulti(ctx, targets)
	if err != nil {
		t.Fatalf("UncommittedDiffMulti: %v", err)
	}
	if len(uncDiff.Files) != 2 {
		t.Fatalf("UncommittedDiffMulti files = %+v, want 2 files", uncDiff.Files)
	}
	if _, err := ReadDiffFileContents(ctx, container, "WORKING", uncDiff.Files[0].Path); !errors.Is(err, ErrNotGitRepo) {
		t.Fatalf("expected non-git container path to fail with ErrNotGitRepo, got %v", err)
	}
	for _, f := range uncDiff.Files {
		if f.RepoDir == "" || f.RepoPath == "" || f.ContentRef != "WORKING" {
			t.Fatalf("UncommittedDiffMulti unexpected expansion metadata on %+v", f)
		}
		contents, err := ReadDiffFileContents(ctx, f.RepoDir, f.ContentRef, f.RepoPath)
		if err != nil {
			t.Fatalf("ReadDiffFileContents(WORKING, %s) failed: %v", f.Path, err)
		}
		if f.Path == "api/handler.go" && (len(contents.Lines) < 3 || contents.Lines[2] != "line3_working") {
			t.Fatalf("expected working-tree content for api/handler.go, got %v", contents.Lines)
		}
	}
}

func TestIsWorktreeDirtyPrunesLargeIgnoredDirAndNegatedRules(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	repo := initTestGitRepo(t, filepath.Join(t.TempDir(), "large-ignored-repo"), map[string]string{
		".gitignore": "node_modules/\nbuild/*\n!build/keep/\n",
		"main.go":    "package main\n",
	})

	for dirIdx := range 100 {
		pkgDir := filepath.Join(repo, "node_modules", fmt.Sprintf("pkg-%03d", dirIdx))
		if err := os.MkdirAll(pkgDir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", pkgDir, err)
		}
		for fileIdx := range 1005 {
			f, err := os.Create(filepath.Join(pkgDir, fmt.Sprintf("f_%04d.js", fileIdx)))
			if err != nil {
				t.Fatalf("create ignored file: %v", err)
			}
			if err := f.Close(); err != nil {
				t.Fatalf("close ignored file: %v", err)
			}
		}
	}

	if err := os.MkdirAll(filepath.Join(repo, "build", "ignored-out"), 0o755); err != nil {
		t.Fatalf("mkdir build/ignored-out: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "build", "ignored-out", "artifact.bin"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write build/ignored-out/artifact.bin: %v", err)
	}

	status, err := IsWorktreeDirty(ctx, repo)
	if err != nil {
		t.Fatalf("IsWorktreeDirty with >%d ignored files: %v", maxNestedRepoWalkEntries, err)
	}
	if status.Dirty() {
		t.Fatalf("expected clean worktree with only ignored files, got %+v", status)
	}

	nestedRepo := initTestGitRepo(t, filepath.Join(repo, "build", "keep", "nested-repo"), map[string]string{
		"nested.txt": "hello\n",
	})
	status, err = IsWorktreeDirty(ctx, repo)
	if err != nil {
		t.Fatalf("IsWorktreeDirty with unignored nested repo: %v", err)
	}
	if !status.Dirty() || len(status.NestedRepos) != 1 || status.NestedRepos[0] != "build/keep/nested-repo" {
		t.Fatalf("expected unignored nested repo under negated gitignore rule, got %+v", status)
	}
	if err := os.RemoveAll(nestedRepo); err != nil {
		t.Fatalf("remove nested repo: %v", err)
	}
}
