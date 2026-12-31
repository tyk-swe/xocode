package checkpoint

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func copyDirForTest(ctx context.Context, src, dst string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	srcInfo, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if err := os.Mkdir(dst, srcInfo.Mode().Perm()); err != nil {
		return err
	}
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if path == src {
			return nil
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := info.Mode()
		switch {
		case mode.IsDir():
			return os.Mkdir(target, mode.Perm())
		case mode&os.ModeSymlink != 0:
			linkTarget, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(linkTarget, target)
		default:
			in, err := os.Open(path)
			if err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode.Perm())
			if err != nil {
				_ = in.Close()
				return err
			}
			_, cpErr := io.Copy(out, in)
			inErr := in.Close()
			outErr := out.Close()
			if cpErr != nil {
				return cpErr
			}
			if inErr != nil {
				return inErr
			}
			if outErr != nil {
				return outErr
			}
			mtime := info.ModTime()
			_ = os.Chtimes(target, mtime, mtime)
			return nil
		}
	})
}

func newTestWorktreeCache(t *testing.T) *WorktreeCheckoutCache {
	t.Helper()
	cache := NewWorktreeCheckoutCache(filepath.Join(t.TempDir(), "worktree-cache"))
	cache.cloneDirFn = copyDirForTest
	cache.populateSync = true
	t.Cleanup(func() {
		_ = cache.Close()
	})
	return cache
}

func countDirEntries(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	return len(entries)
}

func assertCleanStatWorktree(t *testing.T, worktreePath string) {
	t.Helper()
	ctx := context.Background()

	statusRes, err := runGitArgs(ctx, worktreePath, "test.status", defaultCommandTimeout, "status", "--porcelain")
	if err != nil {
		t.Fatalf("git status: %v", err)
	}
	if got := strings.TrimSpace(string(statusRes.stdout)); got != "" {
		t.Fatalf("expected clean git status, got:\n%s", got)
	}

	diffFilesRes, err := runGitArgs(ctx, worktreePath, "test.diff-files", defaultCommandTimeout, "diff-files", "--raw")
	if err != nil {
		t.Fatalf("git diff-files: %v", err)
	}
	if got := strings.TrimSpace(string(diffFilesRes.stdout)); got != "" {
		t.Fatalf("expected zero stat-dirty entries from git diff-files --raw, got:\n%s", got)
	}
}

func TestWorktreeCacheFingerprintInvalidationAndBypasses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)
	dirs, err := resolveRepoDirs(ctx, repo, defaultCommandTimeout)
	if err != nil {
		t.Fatalf("resolveRepoDirs: %v", err)
	}
	treeOID, err := resolveTreeOID(ctx, repo, "HEAD")
	if err != nil {
		t.Fatalf("resolveTreeOID: %v", err)
	}

	fp1, hashLen, safe, err := computeCheckoutFingerprint(ctx, repo, dirs.commonDir, treeOID)
	if err != nil || !safe || fp1 == "" || hashLen != len(treeOID)/2 {
		t.Fatalf("initial fingerprint = (%q, %d, %v, %v), want non-empty safe fingerprint with repository object size", fp1, hashLen, safe, err)
	}

	runTestGit(t, repo, "config", "core.autocrlf", "input")
	fp2, _, safe, err := computeCheckoutFingerprint(ctx, repo, dirs.commonDir, treeOID)
	if err != nil || !safe {
		t.Fatalf("fingerprint after core.autocrlf: safe=%v err=%v", safe, err)
	}
	if fp2 == fp1 {
		t.Fatalf("expected fingerprint to change when core.autocrlf changes")
	}

	infoAttrPath := filepath.Join(dirs.commonDir, "info", "attributes")
	if err := os.MkdirAll(filepath.Dir(infoAttrPath), 0o755); err != nil {
		t.Fatalf("mkdir info: %v", err)
	}
	if err := os.WriteFile(infoAttrPath, []byte("*.txt text eol=lf\n"), 0o644); err != nil {
		t.Fatalf("write info/attributes: %v", err)
	}
	fp3, _, safe, err := computeCheckoutFingerprint(ctx, repo, dirs.commonDir, treeOID)
	if err != nil || !safe {
		t.Fatalf("fingerprint after info/attributes: safe=%v err=%v", safe, err)
	}
	if fp3 == fp2 {
		t.Fatalf("expected fingerprint to change when .git/info/attributes changes")
	}

	writeTestFile(t, filepath.Join(repo, ".gitattributes"), "*.md text\n")
	runTestGit(t, repo, "add", ".gitattributes")
	runTestGit(t, repo, "commit", "-m", "add gitattributes")
	treeOID2, err := resolveTreeOID(ctx, repo, "HEAD")
	if err != nil {
		t.Fatalf("resolveTreeOID(2): %v", err)
	}
	fp4, _, safe, err := computeCheckoutFingerprint(ctx, repo, dirs.commonDir, treeOID2)
	if err != nil || !safe {
		t.Fatalf("fingerprint after .gitattributes commit: safe=%v err=%v", safe, err)
	}
	if fp4 == fp3 {
		t.Fatalf("expected fingerprint to change when committed .gitattributes changes")
	}

	runTestGit(t, repo, "config", "filter.custom.smudge", "cat")
	_, _, safe, err = computeCheckoutFingerprint(ctx, repo, dirs.commonDir, treeOID2)
	if err != nil || !safe {
		t.Fatalf("expected unused filter.custom.smudge not to bypass warm cache, got safe=%v err=%v", safe, err)
	}

	writeTestFile(t, filepath.Join(repo, ".gitattributes"), "*.md text\n*.bin filter=custom\n")
	runTestGit(t, repo, "add", ".gitattributes")
	runTestGit(t, repo, "commit", "-m", "enable custom filter")
	treeOID3, err := resolveTreeOID(ctx, repo, "HEAD")
	if err != nil {
		t.Fatalf("resolveTreeOID(3): %v", err)
	}
	_, _, safe, err = computeCheckoutFingerprint(ctx, repo, dirs.commonDir, treeOID3)
	if err != nil || safe {
		t.Fatalf("expected filter.custom.smudge referenced by .gitattributes to bypass warm cache, got safe=%v err=%v", safe, err)
	}
	runTestGit(t, repo, "config", "--unset", "filter.custom.smudge")

	runTestGit(t, repo, "config", "submodule.recurse", "yes")
	_, _, safe, err = computeCheckoutFingerprint(ctx, repo, dirs.commonDir, treeOID3)
	if err != nil || safe {
		t.Fatalf("expected submodule.recurse=yes to bypass warm cache, got safe=%v err=%v", safe, err)
	}
	runTestGit(t, repo, "config", "--unset", "submodule.recurse")

	hooksDir := filepath.Join(dirs.commonDir, "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatalf("mkdir hooks: %v", err)
	}
	runTestGit(t, repo, "config", "core.hooksPath", hooksDir)
	hookPath := filepath.Join(hooksDir, "post-checkout")
	if err := os.WriteFile(hookPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write post-checkout hook: %v", err)
	}
	_, _, safe, err = computeCheckoutFingerprint(ctx, repo, dirs.commonDir, treeOID3)
	if err != nil || safe {
		t.Fatalf("expected executable post-checkout hook to bypass warm cache, got safe=%v err=%v", safe, err)
	}
}

func TestWorktreeCacheWarmCreateDeltaAndPrestaging(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)
	writeTestFile(t, filepath.Join(repo, "keep.txt"), "unchanged\n")
	writeTestFile(t, filepath.Join(repo, "modify.txt"), "v1\n")
	writeTestFile(t, filepath.Join(repo, "delete.txt"), "remove-me\n")
	if err := os.Symlink("keep.txt", filepath.Join(repo, "link.txt")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	runTestGit(t, repo, "add", "-A")
	runTestGit(t, repo, "commit", "-m", "v1")
	v1Head := strings.TrimSpace(runTestGit(t, repo, "rev-parse", "HEAD"))

	cache := newTestWorktreeCache(t)
	var cloneCalls atomic.Int32
	cache.cloneDirFn = func(ctx context.Context, src, dst string) error {
		cloneCalls.Add(1)
		return copyDirForTest(ctx, src, dst)
	}

	wtCold := filepath.Join(t.TempDir(), "wt-cold")
	info1, err := CreateWorktree(ctx, repo, v1Head, "feat/cold", wtCold, WithWorktreeCache(cache))
	if err != nil {
		t.Fatalf("CreateWorktree cold: %v", err)
	}
	if info1.Head != v1Head || info1.Branch != "feat/cold" {
		t.Fatalf("cold info = %+v, want head=%s branch=feat/cold", info1, v1Head)
	}
	if cloneCalls.Load() != 0 {
		t.Fatalf("expected 0 clone calls on cold miss, got %d", cloneCalls.Load())
	}

	wtWarm := filepath.Join(t.TempDir(), "wt-warm")
	cache.Prepare(ctx, repo, wtWarm, v1Head)
	info2, err := CreateWorktree(ctx, repo, v1Head, "feat/warm", wtWarm, WithWorktreeCache(cache))
	if err != nil {
		t.Fatalf("CreateWorktree warm: %v", err)
	}
	if info2.Head != v1Head || info2.Branch != "feat/warm" {
		t.Fatalf("warm info = %+v, want head=%s branch=feat/warm", info2, v1Head)
	}
	if cloneCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 clone call (claimed from pre-stage), got %d", cloneCalls.Load())
	}
	assertCleanStatWorktree(t, wtWarm)
	if got, err := os.Readlink(filepath.Join(wtWarm, "link.txt")); err != nil || got != "keep.txt" {
		t.Fatalf("symlink in warm worktree = (%q, %v), want keep.txt", got, err)
	}

	writeTestFile(t, filepath.Join(repo, "modify.txt"), "v2\n")
	writeTestFile(t, filepath.Join(repo, "added.txt"), "brand-new\n")
	if err := os.Remove(filepath.Join(repo, "delete.txt")); err != nil {
		t.Fatalf("remove delete.txt: %v", err)
	}
	runTestGit(t, repo, "add", "-A")
	runTestGit(t, repo, "commit", "-m", "v2")
	v2Head := strings.TrimSpace(runTestGit(t, repo, "rev-parse", "HEAD"))

	wtDelta := filepath.Join(t.TempDir(), "wt-delta")
	var hookRan bool
	hookMarker := filepath.Join(t.TempDir(), "hook.txt")
	info3, err := CreateWorktree(ctx, repo, v2Head, "feat/delta", wtDelta,
		WithWorktreeCache(cache),
		WithWorktreeLayoutHook("echo ok > "+hookMarker),
	)
	if err != nil {
		t.Fatalf("CreateWorktree delta: %v", err)
	}
	if info3.Head != v2Head || info3.Branch != "feat/delta" {
		t.Fatalf("delta info = %+v, want head=%s branch=feat/delta", info3, v2Head)
	}
	if _, err := os.Stat(hookMarker); err == nil {
		hookRan = true
	}
	if !hookRan {
		t.Fatalf("expected layout hook to run on warm-created worktree")
	}
	assertCleanStatWorktree(t, wtDelta)

	if got, err := os.ReadFile(filepath.Join(wtDelta, "modify.txt")); err != nil || string(got) != "v2\n" {
		t.Fatalf("modify.txt = (%q, %v), want v2", string(got), err)
	}
	if got, err := os.ReadFile(filepath.Join(wtDelta, "added.txt")); err != nil || string(got) != "brand-new\n" {
		t.Fatalf("added.txt = (%q, %v), want brand-new", string(got), err)
	}
	if _, err := os.Stat(filepath.Join(wtDelta, "delete.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("delete.txt should be removed in delta worktree, err=%v", err)
	}

	prevClones := cloneCalls.Load()
	runTestGit(t, repo, "config", "core.autocrlf", "input")
	wtInvalidated := filepath.Join(t.TempDir(), "wt-invalidated")
	if _, err := CreateWorktree(ctx, repo, v2Head, "feat/invalidated", wtInvalidated, WithWorktreeCache(cache)); err != nil {
		t.Fatalf("CreateWorktree after config change: %v", err)
	}
	if cloneCalls.Load() != prevClones {
		t.Fatalf("expected cache miss after git config change, but cloneCalls increased from %d to %d", prevClones, cloneCalls.Load())
	}

	if leftover := countDirEntries(t, filepath.Join(cache.RootDir(), "staging")); leftover != 0 {
		t.Fatalf("expected 0 leftover staging dirs, got %d", leftover)
	}
}

func TestWorktreeCacheFaultInjectionAndFallback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)
	writeTestFile(t, filepath.Join(repo, "file.txt"), "v1\n")
	runTestGit(t, repo, "add", "-A")
	runTestGit(t, repo, "commit", "-m", "v1")
	v1Head := strings.TrimSpace(runTestGit(t, repo, "rev-parse", "HEAD"))

	cache := newTestWorktreeCache(t)
	if _, err := CreateWorktree(ctx, repo, v1Head, "feat/seed", filepath.Join(t.TempDir(), "wt-seed"), WithWorktreeCache(cache)); err != nil {
		t.Fatalf("seed CreateWorktree: %v", err)
	}

	writeTestFile(t, filepath.Join(repo, "file.txt"), "v2\n")
	runTestGit(t, repo, "add", "-A")
	runTestGit(t, repo, "commit", "-m", "v2")
	v2Head := strings.TrimSpace(runTestGit(t, repo, "rev-parse", "HEAD"))

	cases := []struct {
		name   string
		branch string
		setup  func()
		reset  func()
	}{
		{
			name:   "clone-unsupported",
			branch: "feat/fallback-clone-unsupported",
			setup: func() {
				cache.cloneDirFn = func(context.Context, string, string) error {
					return ErrCloneUnsupported
				}
			},
			reset: func() { cache.cloneDirFn = copyDirForTest },
		},
		{
			name:   "index-rewrite-failure",
			branch: "feat/fallback-index-rewrite",
			setup: func() {
				cache.rewriteIndexFn = func(string, string, string, int) error {
					return errors.New("injected index rewrite failure")
				}
			},
			reset: func() { cache.rewriteIndexFn = nil },
		},
		{
			name:   "read-tree-failure",
			branch: "feat/fallback-read-tree",
			setup: func() {
				cache.readTreeFn = func(context.Context, string, string, string) error {
					return errors.New("injected read-tree failure")
				}
			},
			reset: func() { cache.readTreeFn = nil },
		},
	}

	for _, tc := range cases {
		tc.setup()
		wtPath := filepath.Join(t.TempDir(), tc.name)
		info, err := CreateWorktree(ctx, repo, v2Head, tc.branch, wtPath, WithWorktreeCache(cache))
		tc.reset()
		if err != nil {
			t.Fatalf("%s: expected fallback to succeed, got error: %v", tc.name, err)
		}
		if info.Head != v2Head || info.Branch != tc.branch {
			t.Fatalf("%s: info = %+v, want head=%s branch=%s", tc.name, info, v2Head, tc.branch)
		}
		if got, err := os.ReadFile(filepath.Join(wtPath, "file.txt")); err != nil || string(got) != "v2\n" {
			t.Fatalf("%s: file.txt = (%q, %v), want v2", tc.name, string(got), err)
		}
		assertCleanStatWorktree(t, wtPath)
		if leftover := countDirEntries(t, filepath.Join(cache.RootDir(), "staging")); leftover != 0 {
			t.Fatalf("%s: expected 0 leftover staging dirs, got %d", tc.name, leftover)
		}
	}

	var sparseCloneCalls atomic.Int32
	cache.cloneDirFn = func(ctx context.Context, src, dst string) error {
		sparseCloneCalls.Add(1)
		return copyDirForTest(ctx, src, dst)
	}
	patternsPath := filepath.Join(t.TempDir(), "sparse-patterns")
	writeTestFile(t, patternsPath, "README.md\n")
	wtSparse := filepath.Join(t.TempDir(), "wt-sparse")
	if _, err := CreateWorktree(ctx, repo, v2Head, "feat/sparse-bypass", wtSparse,
		WithWorktreeCache(cache),
		WithWorktreeSparsePatternsPath(patternsPath),
	); err != nil {
		t.Fatalf("CreateWorktree sparse bypass: %v", err)
	}
	if sparseCloneCalls.Load() != 0 {
		t.Fatalf("expected sparse-checkout worktree to bypass warm cache, got %d clone calls", sparseCloneCalls.Load())
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	cache.readTreeFn = func(context.Context, string, string, string) error {
		cancel()
		return context.Canceled
	}
	wtCancel := filepath.Join(t.TempDir(), "wt-canceled")
	if _, err := CreateWorktree(cancelCtx, repo, v2Head, "feat/canceled", wtCancel, WithWorktreeCache(cache)); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	cache.readTreeFn = nil
	if _, err := os.Stat(wtCancel); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected canceled worktree dir to be cleaned up, err=%v", err)
	}
	exists, err := localBranchExists(ctx, repo, "feat/canceled")
	if err != nil || exists {
		t.Fatalf("expected canceled branch to be rolled back, exists=%v err=%v", exists, err)
	}
	assertCleanStatWorktree(t, repo)
	if leftover := countDirEntries(t, filepath.Join(cache.RootDir(), "staging")); leftover != 0 {
		t.Fatalf("expected 0 leftover staging dirs after cancel, got %d", leftover)
	}
}

func TestWorktreeCacheRetentionAndPruning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)
	dirs, err := resolveRepoDirs(ctx, repo, defaultCommandTimeout)
	if err != nil {
		t.Fatalf("resolveRepoDirs: %v", err)
	}
	cache := newTestWorktreeCache(t)

	for i := 1; i <= 5; i++ {
		writeTestFile(t, filepath.Join(repo, "seq.txt"), fmt.Sprintf("commit-%d\n", i))
		runTestGit(t, repo, "add", "seq.txt")
		runTestGit(t, repo, "commit", "-m", fmt.Sprintf("commit %d", i))
		head := strings.TrimSpace(runTestGit(t, repo, "rev-parse", "HEAD"))
		wt := filepath.Join(t.TempDir(), fmt.Sprintf("wt-%d", i))
		if _, err := CreateWorktree(ctx, repo, head, fmt.Sprintf("feat/seq-%d", i), wt, WithWorktreeCache(cache)); err != nil {
			t.Fatalf("CreateWorktree(%d): %v", i, err)
		}
	}

	entriesDir := filepath.Join(cache.RootDir(), "repos", repoCacheKey(dirs.commonDir), "entries")
	if got := countDirEntries(t, entriesDir); got != maxCachedCheckoutsPerRepo {
		t.Fatalf("cached entries = %d, want %d", got, maxCachedCheckoutsPerRepo)
	}

	staleDir := filepath.Join(cache.RootDir(), "staging", "stale-leftover")
	if err := os.MkdirAll(staleDir, 0o755); err != nil {
		t.Fatalf("mkdir staleDir: %v", err)
	}
	if err := cache.Prune(ctx); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if _, err := os.Stat(staleDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected stale staging dir to be pruned, err=%v", err)
	}
}

func TestWorktreeCacheAgeEvictionStagingTrashAndInUseProtection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	staleRepo := initTestRepo(t)
	staleDirs, err := resolveRepoDirs(ctx, staleRepo, defaultCommandTimeout)
	if err != nil {
		t.Fatalf("resolveRepoDirs(staleRepo): %v", err)
	}
	staleHead := strings.TrimSpace(runTestGit(t, staleRepo, "rev-parse", "HEAD"))

	freshRepo := initTestRepo(t)
	freshDirs, err := resolveRepoDirs(ctx, freshRepo, defaultCommandTimeout)
	if err != nil {
		t.Fatalf("resolveRepoDirs(freshRepo): %v", err)
	}
	freshHead := strings.TrimSpace(runTestGit(t, freshRepo, "rev-parse", "HEAD"))

	baseNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var currentNow atomic.Int64
	currentNow.Store(baseNow.UnixNano())

	cache := newTestWorktreeCache(t)
	cache.nowFn = func() time.Time { return time.Unix(0, currentNow.Load()).UTC() }

	if _, err := CreateWorktree(ctx, staleRepo, staleHead, "feat/stale-seed", filepath.Join(t.TempDir(), "stale-seed"), WithWorktreeCache(cache)); err != nil {
		t.Fatalf("CreateWorktree(staleRepo): %v", err)
	}
	staleBucket := filepath.Join(cache.RootDir(), "repos", repoCacheKey(staleDirs.commonDir))
	if _, err := os.Stat(staleBucket); err != nil {
		t.Fatalf("expected staleBucket to exist after seed: %v", err)
	}

	// Advance clock by 31 days so staleRepo bucket is expired, while freshRepo is brand new.
	nowAfter31Days := baseNow.Add(31 * 24 * time.Hour)
	currentNow.Store(nowAfter31Days.UnixNano())

	// Seed staging (24h threshold), trash (10m threshold), and activeStaging before cache build.
	abandonedStage := filepath.Join(cache.RootDir(), "staging", "abandoned-stage")
	recentStage := filepath.Join(cache.RootDir(), "staging", "recent-stage")
	abandonedTrash := filepath.Join(cache.RootDir(), "trash", "abandoned-trash")
	recentTrash := filepath.Join(cache.RootDir(), "trash", "recent-trash")
	for _, dir := range []string{abandonedStage, recentStage, abandonedTrash, recentTrash} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	oldStageAt := nowAfter31Days.Add(-(abandonedStagingMaxAge + time.Minute))
	recentStageAt := nowAfter31Days.Add(-(abandonedStagingMaxAge - time.Hour))
	oldTrashAt := nowAfter31Days.Add(-(abandonedTrashMaxAge + time.Minute))
	recentTrashAt := nowAfter31Days.Add(-(abandonedTrashMaxAge - time.Minute))
	if err := os.Chtimes(abandonedStage, oldStageAt, oldStageAt); err != nil {
		t.Fatalf("chtimes abandonedStage: %v", err)
	}
	if err := os.Chtimes(recentStage, recentStageAt, recentStageAt); err != nil {
		t.Fatalf("chtimes recentStage: %v", err)
	}
	if err := os.Chtimes(abandonedTrash, oldTrashAt, oldTrashAt); err != nil {
		t.Fatalf("chtimes abandonedTrash: %v", err)
	}
	if err := os.Chtimes(recentTrash, recentTrashAt, recentTrashAt); err != nil {
		t.Fatalf("chtimes recentTrash: %v", err)
	}

	activeStage, err := cache.allocateStagingDir("active")
	if err != nil {
		t.Fatalf("allocateStagingDir: %v", err)
	}
	defer cache.releaseStagingDir(activeStage)
	if err := os.Chtimes(activeStage, oldStageAt, oldStageAt); err != nil {
		t.Fatalf("chtimes activeStage: %v", err)
	}

	if _, err := CreateWorktree(ctx, freshRepo, freshHead, "feat/fresh-seed", filepath.Join(t.TempDir(), "fresh-seed"), WithWorktreeCache(cache)); err != nil {
		t.Fatalf("CreateWorktree(freshRepo): %v", err)
	}
	// Cache build for freshRepo should have evicted the 31-day-old staleRepo bucket, >24h staging, and >10m trash without an explicit Prune call.
	if _, err := os.Stat(staleBucket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected 31-day idle repo bucket to be evicted during cache build, err=%v", err)
	}
	freshBucket := filepath.Join(cache.RootDir(), "repos", repoCacheKey(freshDirs.commonDir))
	if _, err := os.Stat(freshBucket); err != nil {
		t.Fatalf("expected freshBucket to remain after build maintenance: %v", err)
	}
	if _, err := os.Stat(abandonedStage); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected abandoned staging dir (>24h) to be removed during build, err=%v", err)
	}
	if _, err := os.Stat(recentStage); err != nil {
		t.Fatalf("expected recent staging dir (<24h) to be preserved during build, err=%v", err)
	}
	if _, err := os.Stat(activeStage); err != nil {
		t.Fatalf("expected active staging dir to be preserved even when old, err=%v", err)
	}
	if _, err := os.Stat(abandonedTrash); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected abandoned trash dir (>10m) to be removed during build, err=%v", err)
	}
	if _, err := os.Stat(recentTrash); err != nil {
		t.Fatalf("expected recent trash dir (<10m) to be preserved during build, err=%v", err)
	}

	if err := cache.Prune(ctx); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if _, err := os.Stat(activeStage); err != nil {
		t.Fatalf("expected active staging dir to be preserved during Prune, err=%v", err)
	}
	if _, err := os.Stat(recentTrash); err != nil {
		t.Fatalf("expected recent trash dir (<10m) to be preserved during Prune, err=%v", err)
	}

	// Verify in-use entry is preserved during 30-day bucket eviction until released.
	freshTree, err := resolveTreeOID(ctx, freshRepo, freshHead)
	if err != nil {
		t.Fatalf("resolveTreeOID: %v", err)
	}
	fp, _, safe, err := computeCheckoutFingerprint(ctx, freshRepo, freshDirs.commonDir, freshTree)
	if err != nil || !safe {
		t.Fatalf("computeCheckoutFingerprint: safe=%v err=%v", safe, err)
	}
	entry, release, ok := cache.acquireBestEntry(repoCacheKey(freshDirs.commonDir), fp, freshTree)
	if !ok {
		t.Fatalf("expected to acquire cached entry for freshRepo")
	}

	currentNow.Store(nowAfter31Days.Add(31 * 24 * time.Hour).UnixNano())
	if err := cache.Prune(ctx); err != nil {
		t.Fatalf("Prune while inUse: %v", err)
	}
	if _, err := os.Stat(entry.dir); err != nil {
		t.Fatalf("expected in-use cache entry to be preserved during prune, err=%v", err)
	}
	release()
	if _, err := os.Stat(entry.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected pendingDelete entry to be removed on release, err=%v", err)
	}
}

func TestWorktreeCacheConcurrentCreations(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)
	for i := 0; i < 40; i++ {
		writeTestFile(t, filepath.Join(repo, fmt.Sprintf("dir%d/file%d.txt", i%5, i)), fmt.Sprintf("content-%d\n", i))
	}
	runTestGit(t, repo, "add", "-A")
	runTestGit(t, repo, "commit", "-m", "bulk")
	head := strings.TrimSpace(runTestGit(t, repo, "rev-parse", "HEAD"))

	cache := NewWorktreeCheckoutCache(filepath.Join(t.TempDir(), "concurrent-cache"))
	cache.cloneDirFn = copyDirForTest
	t.Cleanup(func() { _ = cache.Close() })

	cache.populateSync = true
	if _, err := CreateWorktree(ctx, repo, head, "feat/seed", filepath.Join(t.TempDir(), "seed"), WithWorktreeCache(cache)); err != nil {
		t.Fatalf("seed CreateWorktree: %v", err)
	}
	cache.populateSync = false

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	wtDirs := make([]string, workers)
	for i := 0; i < workers; i++ {
		wtDirs[i] = filepath.Join(t.TempDir(), fmt.Sprintf("wt-%d", i))
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			cache.Prepare(ctx, repo, wtDirs[idx], head)
			info, err := CreateWorktree(ctx, repo, head, fmt.Sprintf("feat/concurrent-%d", idx), wtDirs[idx], WithWorktreeCache(cache))
			if err != nil {
				errs <- fmt.Errorf("worker %d: %w", idx, err)
				return
			}
			if info.Head != head {
				errs <- fmt.Errorf("worker %d: head=%s want %s", idx, info.Head, head)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	for _, wt := range wtDirs {
		assertCleanStatWorktree(t, wt)
	}
	if err := cache.Close(); err != nil {
		t.Fatalf("cache.Close: %v", err)
	}
	if leftover := countDirEntries(t, filepath.Join(cache.RootDir(), "staging")); leftover != 0 {
		t.Fatalf("expected 0 leftover staging dirs after concurrent runs, got %d", leftover)
	}
}

func setupLargeBenchRepo(b *testing.B, fileCount int) (string, string) {
	b.Helper()
	repo := b.TempDir()
	run := func(args ...string) string {
		res, err := runGitArgs(context.Background(), repo, "bench.git", defaultCommandTimeout, args...)
		if err != nil {
			b.Fatalf("git %v: %v (%s)", args, err, string(res.stderr))
		}
		return strings.TrimSpace(string(res.stdout))
	}
	run("init", "-b", "main")
	run("config", "user.name", "Bench")
	run("config", "user.email", "bench@example.com")
	payload := strings.Repeat("0123456789abcdef\n", 128)
	for i := 0; i < fileCount; i++ {
		dir := filepath.Join(repo, fmt.Sprintf("pkg%02d", i%32))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("file_%04d.txt", i)), []byte(payload), 0o644); err != nil {
			b.Fatalf("write: %v", err)
		}
	}
	run("add", "-A")
	run("commit", "-m", "initial large repo")
	head := run("rev-parse", "HEAD")
	return repo, head
}

func BenchmarkCreateWorktreeCold(b *testing.B) {
	ctx := context.Background()
	repo, head := setupLargeBenchRepo(b, 2500)
	baseDir := b.TempDir()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		wt := filepath.Join(baseDir, fmt.Sprintf("cold-%d", i))
		info, err := CreateWorktree(ctx, repo, head, fmt.Sprintf("bench/cold-%d", i), wt)
		if err != nil {
			b.Fatalf("CreateWorktree cold: %v", err)
		}
		b.StopTimer()
		_ = DiscardWorktree(ctx, repo, *info)
		b.StartTimer()
	}
}

func BenchmarkCreateWorktreeWarm(b *testing.B) {
	ctx := context.Background()
	repo, head := setupLargeBenchRepo(b, 2500)
	baseDir := b.TempDir()

	cache := NewWorktreeCheckoutCache(filepath.Join(b.TempDir(), "bench-cache"))
	if !cache.supportsCoW() {
		b.Skip("copy-on-write cloning unavailable on this filesystem")
	}
	cache.populateSync = true
	b.Cleanup(func() { _ = cache.Close() })

	seedWT := filepath.Join(baseDir, "seed")
	seedInfo, err := CreateWorktree(ctx, repo, head, "bench/seed", seedWT, WithWorktreeCache(cache))
	if err != nil {
		b.Fatalf("seed CreateWorktree: %v", err)
	}
	_ = DiscardWorktree(ctx, repo, *seedInfo)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		wt := filepath.Join(baseDir, fmt.Sprintf("warm-%d", i))
		info, err := CreateWorktree(ctx, repo, head, fmt.Sprintf("bench/warm-%d", i), wt, WithWorktreeCache(cache))
		if err != nil {
			b.Fatalf("CreateWorktree warm: %v", err)
		}
		b.StopTimer()
		_ = DiscardWorktree(ctx, repo, *info)
		b.StartTimer()
	}
}
