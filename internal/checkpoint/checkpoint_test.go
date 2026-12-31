package checkpoint

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = buildGitEnv(map[string]string{
		"GIT_AUTHOR_NAME":     "Test User",
		"GIT_AUTHOR_EMAIL":    "test@example.com",
		"GIT_COMMITTER_NAME":  "Test User",
		"GIT_COMMITTER_EMAIL": "test@example.com",
	})
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s failed: %v\n%s", strings.Join(args, " "), dir, err, string(out))
	}
	return string(out)
}

func initTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runTestGit(t, dir, "init", "-b", "main")
	runTestGit(t, dir, "config", "user.name", "Test User")
	runTestGit(t, dir, "config", "user.email", "test@example.com")
	runTestGit(t, dir, "config", "gc.auto", "0")
	runTestGit(t, dir, "config", "maintenance.auto", "false")
	writeTestFile(t, filepath.Join(dir, "README.md"), "hello\nline2\n")
	writeTestFile(t, filepath.Join(dir, ".gitignore"), "*.log\nignored_dir/\n")
	runTestGit(t, dir, "add", "README.md", ".gitignore")
	runTestGit(t, dir, "commit", "-m", "initial commit")
	canon, err := CanonicalizePath(dir)
	if err != nil {
		t.Fatalf("canonicalize test repo: %v", err)
	}
	return canon
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

func mustCaptureBaseline(t *testing.T, ctx context.Context, store *Store, repo, threadID string, excluded ...string) *Checkpoint {
	t.Helper()
	cp, err := store.CaptureBaseline(ctx, repo, threadID, excluded...)
	if err != nil {
		t.Fatalf("capture baseline for %s: %v", threadID, err)
	}
	return cp
}

func mustCaptureTurn(t *testing.T, ctx context.Context, store *Store, repo, threadID string, ordinal int, excluded ...string) *Checkpoint {
	t.Helper()
	cp, err := store.CaptureTurn(ctx, repo, threadID, ordinal, excluded...)
	if err != nil {
		t.Fatalf("capture turn %d for %s: %v", ordinal, threadID, err)
	}
	return cp
}

func TestCaptureBaselineAndTurns_ParentChainAndDirtyIndexPreserved(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)
	store := NewStore()

	writeTestFile(t, filepath.Join(repo, "README.md"), "stashed change\n")
	runTestGit(t, repo, "stash", "push", "-m", "user-wip")

	writeTestFile(t, filepath.Join(repo, "staged.txt"), "staged v1\n")
	runTestGit(t, repo, "add", "staged.txt")
	writeTestFile(t, filepath.Join(repo, "README.md"), "staged readme\n")
	runTestGit(t, repo, "add", "README.md")
	writeTestFile(t, filepath.Join(repo, "README.md"), "unstaged readme\n")
	writeTestFile(t, filepath.Join(repo, "untracked.txt"), "untracked baseline\n")
	writeTestFile(t, filepath.Join(repo, "debug.log"), "secret log\n")
	writeTestFile(t, filepath.Join(repo, "ignored_dir", "cache.bin"), "cached\n")

	beforeHead := strings.TrimSpace(runTestGit(t, repo, "rev-parse", "HEAD"))
	beforeBranch := strings.TrimSpace(runTestGit(t, repo, "symbolic-ref", "--short", "HEAD"))
	beforeStagedDiff := runTestGit(t, repo, "diff", "--cached")
	beforeStatus := runTestGit(t, repo, "status", "--porcelain=v1", "-uall")
	beforeStash := runTestGit(t, repo, "stash", "list")
	beforeIndexBytes, err := os.ReadFile(filepath.Join(repo, ".git", "index"))
	if err != nil {
		t.Fatalf("read .git/index: %v", err)
	}

	cp0 := mustCaptureBaseline(t, ctx, store, repo, "thread-1")
	if cp0.Ref != "refs/xocode/checkpoints/thread-1/0" {
		t.Fatalf("unexpected ref: %s", cp0.Ref)
	}
	if cp0.ParentOID != beforeHead {
		t.Fatalf("baseline parent = %s, want HEAD %s", cp0.ParentOID, beforeHead)
	}

	cp0Again := mustCaptureBaseline(t, ctx, store, repo, "thread-1")
	if cp0Again.CommitOID != cp0.CommitOID {
		t.Fatalf("CaptureBaseline not idempotent: got %s, want %s", cp0Again.CommitOID, cp0.CommitOID)
	}

	afterHead := strings.TrimSpace(runTestGit(t, repo, "rev-parse", "HEAD"))
	afterBranch := strings.TrimSpace(runTestGit(t, repo, "symbolic-ref", "--short", "HEAD"))
	afterStagedDiff := runTestGit(t, repo, "diff", "--cached")
	afterStatus := runTestGit(t, repo, "status", "--porcelain=v1", "-uall")
	afterStash := runTestGit(t, repo, "stash", "list")
	afterIndexBytes, err := os.ReadFile(filepath.Join(repo, ".git", "index"))
	if err != nil {
		t.Fatalf("read .git/index after: %v", err)
	}
	if afterHead != beforeHead {
		t.Fatalf("HEAD changed: %s -> %s", beforeHead, afterHead)
	}
	if afterBranch != beforeBranch {
		t.Fatalf("branch changed: %s -> %s", beforeBranch, afterBranch)
	}
	if afterStagedDiff != beforeStagedDiff {
		t.Fatalf("staged diff changed:\nbefore:\n%s\nafter:\n%s", beforeStagedDiff, afterStagedDiff)
	}
	if afterStatus != beforeStatus {
		t.Fatalf("git status changed:\nbefore:\n%s\nafter:\n%s", beforeStatus, afterStatus)
	}
	if afterStash != beforeStash {
		t.Fatalf("stash changed: %q -> %q", beforeStash, afterStash)
	}
	if !bytes.Equal(beforeIndexBytes, afterIndexBytes) {
		t.Fatalf(".git/index bytes were mutated during checkpoint capture")
	}

	treeFiles := runTestGit(t, repo, "ls-tree", "-r", "--name-only", cp0.CommitOID)
	if !strings.Contains(treeFiles, "untracked.txt") {
		t.Fatalf("expected untracked.txt in checkpoint tree, got:\n%s", treeFiles)
	}
	if !strings.Contains(treeFiles, "staged.txt") {
		t.Fatalf("expected staged.txt in checkpoint tree, got:\n%s", treeFiles)
	}
	if strings.Contains(treeFiles, "debug.log") || strings.Contains(treeFiles, "ignored_dir") {
		t.Fatalf("ignored files should not be in checkpoint tree, got:\n%s", treeFiles)
	}
	cpReadme := runTestGit(t, repo, "show", cp0.CommitOID+":README.md")
	if cpReadme != "unstaged readme\n" {
		t.Fatalf("checkpoint README.md = %q, want working-tree content", cpReadme)
	}

	writeTestFile(t, filepath.Join(repo, "README.md"), "turn 1 readme\n")
	writeTestFile(t, filepath.Join(repo, "added_turn1.go"), "package foo\n")
	cp1 := mustCaptureTurn(t, ctx, store, repo, "thread-1", 1)
	if cp1.ParentOID != cp0.CommitOID {
		t.Fatalf("cp1 parent = %s, want cp0 %s", cp1.ParentOID, cp0.CommitOID)
	}
	actualParent := strings.TrimSpace(runTestGit(t, repo, "rev-parse", cp1.Ref+"^"))
	if actualParent != cp0.CommitOID {
		t.Fatalf("git rev-parse cp1^ = %s, want %s", actualParent, cp0.CommitOID)
	}

	writeTestFile(t, filepath.Join(repo, "README.md"), "turn 2 readme\n")
	cp2 := mustCaptureTurn(t, ctx, store, repo, "thread-1", 2)
	if cp2.ParentOID != cp1.CommitOID {
		t.Fatalf("cp2 parent = %s, want cp1 %s", cp2.ParentOID, cp1.CommitOID)
	}

	refs, err := store.ListRefs(ctx, repo, "thread-1")
	if err != nil {
		t.Fatalf("ListRefs: %v", err)
	}
	if len(refs) != 3 || refs[0].Ordinal != 0 || refs[1].Ordinal != 1 || refs[2].Ordinal != 2 {
		t.Fatalf("unexpected ListRefs: %+v", refs)
	}
}

func TestNonGitDirectoryReturnsErrNotGitRepo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	nonGit := t.TempDir()
	store := NewStore()

	if isRepo, err := IsGitRepo(ctx, nonGit); err != nil || isRepo {
		t.Fatalf("IsGitRepo(%s) = (%v, %v), want (false, nil)", nonGit, isRepo, err)
	}
	if _, err := store.CaptureBaseline(ctx, nonGit, "t1"); !errors.Is(err, ErrNotGitRepo) {
		t.Fatalf("CaptureBaseline err = %v, want ErrNotGitRepo", err)
	}
	if _, err := store.DiffRefs(ctx, nonGit, "HEAD", "HEAD"); !errors.Is(err, ErrNotGitRepo) {
		t.Fatalf("DiffRefs err = %v, want ErrNotGitRepo", err)
	}
	if err := store.RestoreRef(ctx, nonGit, "refs/xocode/checkpoints/t1/0"); !errors.Is(err, ErrNotGitRepo) {
		t.Fatalf("RestoreRef err = %v, want ErrNotGitRepo", err)
	}
	if _, err := RepoRoot(ctx, nonGit); !errors.Is(err, ErrNotGitRepo) {
		t.Fatalf("RepoRoot err = %v, want ErrNotGitRepo", err)
	}
	if _, err := CurrentBranch(ctx, nonGit); !errors.Is(err, ErrNotGitRepo) {
		t.Fatalf("CurrentBranch err = %v, want ErrNotGitRepo", err)
	}
	if _, err := ListWorktrees(ctx, nonGit); !errors.Is(err, ErrNotGitRepo) {
		t.Fatalf("ListWorktrees err = %v, want ErrNotGitRepo", err)
	}
}

func TestUnbornRepoCaptureDiffAndRestore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	runTestGit(t, dir, "init", "-b", "main")
	store := NewStore()

	branch, err := CurrentBranch(ctx, dir)
	if err != nil || branch != "main" {
		t.Fatalf("CurrentBranch on unborn repo = (%q, %v), want (\"main\", nil)", branch, err)
	}
	unbornStatus, err := InspectWorkspaceGit(ctx, dir)
	if err != nil {
		t.Fatalf("InspectWorkspaceGit on unborn repo: %v", err)
	}
	if unbornStatus.Branch != "main" || unbornStatus.DetachedHEAD {
		t.Fatalf("unexpected unborn workspace status: %+v", unbornStatus)
	}

	writeTestFile(t, filepath.Join(dir, "draft.txt"), "v1\n")
	cp0 := mustCaptureBaseline(t, ctx, store, dir, "unborn-thread")
	if cp0.ParentOID != "" {
		t.Fatalf("expected empty parent on unborn repo baseline, got %q", cp0.ParentOID)
	}

	writeTestFile(t, filepath.Join(dir, "draft.txt"), "v2\n")
	writeTestFile(t, filepath.Join(dir, "extra.txt"), "extra\n")
	cp1 := mustCaptureTurn(t, ctx, store, dir, "unborn-thread", 1)
	if cp1.ParentOID != cp0.CommitOID {
		t.Fatalf("cp1 parent = %s, want %s", cp1.ParentOID, cp0.CommitOID)
	}

	diff, err := store.DiffTurn(ctx, dir, "unborn-thread", 1)
	if err != nil {
		t.Fatalf("DiffTurn on unborn repo: %v", err)
	}
	if len(diff.Files) != 2 {
		t.Fatalf("expected 2 changed files, got %+v", diff.Files)
	}

	if err := store.RestoreRef(ctx, dir, cp0.Ref); err != nil {
		t.Fatalf("RestoreRef on unborn repo: %v", err)
	}
	if got := readTestFile(t, filepath.Join(dir, "draft.txt")); got != "v1\n" {
		t.Fatalf("draft.txt = %q, want v1", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "extra.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected extra.txt removed after restore, stat err = %v", err)
	}
	staged := strings.TrimSpace(runTestGit(t, dir, "ls-files", "--cached"))
	if staged != "" {
		t.Fatalf("expected empty index after unborn restore, got %q", staged)
	}
}

func TestDiffEngine_PerTurnFullThreadRenamesBinaryAndTruncation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)
	store := NewStore()

	writeTestFile(t, filepath.Join(repo, "rename_me.txt"), "alpha\nbeta\ngamma\ndelta\nepsilon\n")
	writeTestFile(t, filepath.Join(repo, "delete_me.txt"), "bye1\nbye2\n")
	writeTestFile(t, filepath.Join(repo, "space name.txt"), "hello world\n")
	runTestGit(t, repo, "add", ".")
	runTestGit(t, repo, "commit", "-m", "setup files")

	cp0 := mustCaptureBaseline(t, ctx, store, repo, "diff-thread")

	writeTestFile(t, filepath.Join(repo, "README.md"), "hello\nline2 modified\nline3 added\n")
	writeTestFile(t, filepath.Join(repo, "added.txt"), "a\nb\nc\n")
	if err := os.Rename(filepath.Join(repo, "rename_me.txt"), filepath.Join(repo, "renamed.txt")); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if err := os.Remove(filepath.Join(repo, "delete_me.txt")); err != nil {
		t.Fatalf("remove: %v", err)
	}
	writeTestFile(t, filepath.Join(repo, "space name.txt"), "hello    world\n")
	if err := os.WriteFile(filepath.Join(repo, "blob.bin"), []byte{0x00, 0x01, 0x02, 0xff, 0xfe}, 0o644); err != nil {
		t.Fatalf("write binary: %v", err)
	}

	cp1 := mustCaptureTurn(t, ctx, store, repo, "diff-thread", 1)

	writeTestFile(t, filepath.Join(repo, "turn2.txt"), "second turn\n")
	cp2 := mustCaptureTurn(t, ctx, store, repo, "diff-thread", 2)

	turn1Diff, err := store.DiffRefs(ctx, repo, cp0.Ref, cp1.Ref)
	if err != nil {
		t.Fatalf("DiffRefs(0->1): %v", err)
	}
	byPath := map[string]FileDiffStat{}
	for _, f := range turn1Diff.Files {
		byPath[f.Path] = f
	}
	if st, ok := byPath["added.txt"]; !ok || st.Status != FileAdded || st.Insertions != 3 || st.Deletions != 0 {
		t.Fatalf("added.txt stat mismatch: %+v", st)
	}
	if st, ok := byPath["README.md"]; !ok || st.Status != FileModified || st.Insertions != 2 || st.Deletions != 1 {
		t.Fatalf("README.md stat mismatch: %+v", st)
	}
	if st, ok := byPath["delete_me.txt"]; !ok || st.Status != FileDeleted || st.Deletions != 2 {
		t.Fatalf("delete_me.txt stat mismatch: %+v", st)
	}
	if st, ok := byPath["renamed.txt"]; !ok || st.Status != FileRenamed || st.PreviousPath != "rename_me.txt" {
		t.Fatalf("renamed.txt stat mismatch: %+v", st)
	}
	if st, ok := byPath["blob.bin"]; !ok || st.Status != FileAdded || !st.Binary {
		t.Fatalf("blob.bin stat mismatch: %+v", st)
	}
	if st, ok := byPath["space name.txt"]; !ok || st.Status != FileModified {
		t.Fatalf("space name.txt stat mismatch: %+v", st)
	}
	if !strings.Contains(turn1Diff.Patch, "diff --git a/README.md b/README.md") {
		t.Fatalf("expected unified patch for README.md, got:\n%s", turn1Diff.Patch)
	}

	wsDiff, err := store.DiffRefs(ctx, repo, cp0.Ref, cp1.Ref, WithIgnoreWhitespace(true), WithDiffFilePaths("space name.txt"))
	if err != nil {
		t.Fatalf("DiffRefs ignore whitespace: %v", err)
	}
	if strings.Contains(wsDiff.Patch, "+hello    world") {
		t.Fatalf("expected whitespace-only change to be ignored in patch:\n%s", wsDiff.Patch)
	}

	exclDiff, err := store.DiffRefs(ctx, repo, cp0.Ref, cp1.Ref, WithDiffExcludePaths("added.txt"))
	if err != nil {
		t.Fatalf("DiffRefs exclude: %v", err)
	}
	for _, f := range exclDiff.Files {
		if f.Path == "added.txt" {
			t.Fatalf("expected added.txt to be excluded from diff")
		}
	}

	fullDiff, err := store.DiffThread(ctx, repo, "diff-thread")
	if err != nil {
		t.Fatalf("DiffThread: %v", err)
	}
	if fullDiff.FromRef != cp0.Ref || fullDiff.ToRef != cp2.Ref {
		t.Fatalf("DiffThread refs = (%s -> %s), want (%s -> %s)", fullDiff.FromRef, fullDiff.ToRef, cp0.Ref, cp2.Ref)
	}
	foundTurn2 := false
	for _, f := range fullDiff.Files {
		if f.Path == "turn2.txt" && f.Status == FileAdded {
			foundTurn2 = true
		}
	}
	if !foundTurn2 {
		t.Fatalf("expected turn2.txt in full-thread diff: %+v", fullDiff.Files)
	}

	writeTestFile(t, filepath.Join(repo, "unicode.txt"), strings.Repeat("日本語テスト😀\n", 100))
	cp3 := mustCaptureTurn(t, ctx, store, repo, "diff-thread", 3)
	truncDiff, err := store.DiffRefs(ctx, repo, cp2.Ref, cp3.Ref, WithMaxPatchBytes(120))
	if err != nil {
		t.Fatalf("DiffRefs truncated: %v", err)
	}
	if !truncDiff.Truncated {
		t.Fatalf("expected Truncated=true")
	}
	if len(truncDiff.Patch) > 120 {
		t.Fatalf("truncated patch len %d > 120", len(truncDiff.Patch))
	}
	if !utf8.ValidString(truncDiff.Patch) {
		t.Fatalf("truncated patch contains invalid UTF-8")
	}
	if !strings.HasSuffix(truncDiff.Patch, diffTruncatedMarker) {
		t.Fatalf("truncated patch missing marker: %q", truncDiff.Patch)
	}

	if _, err := store.DiffRefs(ctx, repo, cp0.Ref, "refs/xocode/checkpoints/diff-thread/999"); !errors.Is(err, ErrCheckpointNotFound) {
		t.Fatalf("missing ref diff err = %v, want ErrCheckpointNotFound", err)
	}
}

func TestRestoreRefAndDeleteRefsAfter(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)
	store := NewStore()

	writeTestFile(t, filepath.Join(repo, "keep_untracked.txt"), "baseline untracked\n")
	writeTestFile(t, filepath.Join(repo, "keep.log"), "ignored must survive\n")

	cp0 := mustCaptureBaseline(t, ctx, store, repo, "rb-thread")
	otherCP := mustCaptureBaseline(t, ctx, store, repo, "other-thread")

	writeTestFile(t, filepath.Join(repo, "README.md"), "turn 1 edit\n")
	writeTestFile(t, filepath.Join(repo, "keep_untracked.txt"), "turn 1 untracked\n")
	writeTestFile(t, filepath.Join(repo, "sub", "turn1_new.txt"), "new in turn 1\n")
	cp1 := mustCaptureTurn(t, ctx, store, repo, "rb-thread", 1)

	if err := os.Remove(filepath.Join(repo, "keep_untracked.txt")); err != nil {
		t.Fatalf("remove: %v", err)
	}
	writeTestFile(t, filepath.Join(repo, "README.md"), "turn 2 edit\n")
	writeTestFile(t, filepath.Join(repo, ".gitignore"), "*.log\nignored_dir/\n*.tmp\n")
	writeTestFile(t, filepath.Join(repo, "newly_hidden.tmp"), "should be cleaned once .gitignore restored\n")
	writeTestFile(t, filepath.Join(repo, "turn2_new.txt"), "new in turn 2\n")
	writeTestFile(t, filepath.Join(repo, "staged.txt"), "staged addition\n")
	runTestGit(t, repo, "add", "README.md", "staged.txt")
	writeTestFile(t, filepath.Join(repo, "README.md"), "unstaged edit\n")
	stagedBefore := runTestGit(t, repo, "diff", "--cached", "--binary")
	cp2 := mustCaptureTurn(t, ctx, store, repo, "rb-thread", 2)

	if err := store.RestoreRef(ctx, repo, "refs/xocode/checkpoints/rb-thread/99"); !errors.Is(err, ErrCheckpointNotFound) {
		t.Fatalf("RestoreRef missing err = %v, want ErrCheckpointNotFound", err)
	}
	if got := readTestFile(t, filepath.Join(repo, "README.md")); got != "unstaged edit\n" {
		t.Fatalf("failed restore mutated README.md: %q", got)
	}

	if err := store.RestoreRef(ctx, repo, cp0.Ref); err != nil {
		t.Fatalf("RestoreRef(cp0): %v", err)
	}

	if got := readTestFile(t, filepath.Join(repo, "README.md")); got != "hello\nline2\n" {
		t.Fatalf("README.md = %q, want baseline", got)
	}
	if got := readTestFile(t, filepath.Join(repo, "keep_untracked.txt")); got != "baseline untracked\n" {
		t.Fatalf("keep_untracked.txt = %q, want baseline untracked", got)
	}
	// Post-checkpoint untracked files (including newly_hidden.tmp exposed when .gitignore reverted) must be gone.
	for _, gone := range []string{"sub/turn1_new.txt", "turn2_new.txt", "newly_hidden.tmp", "staged.txt"} {
		if _, err := os.Stat(filepath.Join(repo, gone)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s to be deleted after restore, stat err = %v", gone, err)
		}
	}
	if got := readTestFile(t, filepath.Join(repo, "keep.log")); got != "ignored must survive\n" {
		t.Fatalf("ignored keep.log lost or changed: %q", got)
	}
	if stagedAfter := runTestGit(t, repo, "diff", "--cached", "--binary"); stagedAfter != stagedBefore {
		t.Fatalf("staged diff changed after restore:\nbefore:\n%s\nafter:\n%s", stagedBefore, stagedAfter)
	}

	for _, ref := range []string{cp0.Ref, cp1.Ref, cp2.Ref, otherCP.Ref} {
		ok, err := store.HasRef(ctx, repo, ref)
		if err != nil || !ok {
			t.Fatalf("expected ref %s to remain intact after RestoreRef, got (%v, %v)", ref, ok, err)
		}
	}

	deleted, err := store.DeleteRefsAfter(ctx, repo, "rb-thread", 0)
	if err != nil {
		t.Fatalf("DeleteRefsAfter: %v", err)
	}
	if len(deleted) != 2 || deleted[0] != cp1.Ref || deleted[1] != cp2.Ref {
		t.Fatalf("unexpected deleted refs: %v", deleted)
	}
	remaining, err := store.ListRefs(ctx, repo, "rb-thread")
	if err != nil {
		t.Fatalf("ListRefs after prune: %v", err)
	}
	if len(remaining) != 1 || remaining[0].Ordinal != 0 {
		t.Fatalf("unexpected remaining refs: %+v", remaining)
	}
	if ok, err := store.HasRef(ctx, repo, otherCP.Ref); err != nil || !ok {
		t.Fatalf("other-thread ref should be untouched: (%v, %v)", ok, err)
	}
}

func TestSymlinkedWorkspaceCanonicalization(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)
	store := NewStore()

	linkParent := t.TempDir()
	symlinkRepo := filepath.Join(linkParent, "workspace-link")
	if err := os.Symlink(repo, symlinkRepo); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	root, err := RepoRoot(ctx, symlinkRepo)
	if err != nil {
		t.Fatalf("RepoRoot via symlink: %v", err)
	}
	if root != repo {
		t.Fatalf("RepoRoot = %q, want canonical %q", root, repo)
	}

	branch, err := CurrentBranch(ctx, symlinkRepo)
	if err != nil || branch != "main" {
		t.Fatalf("CurrentBranch via symlink = (%q, %v)", branch, err)
	}

	cp0 := mustCaptureBaseline(t, ctx, store, symlinkRepo, "sym-thread")
	if cp0.WorkspaceDir != repo || cp0.RepoRoot != repo {
		t.Fatalf("expected canonical paths (%q), got workspace=%q root=%q", repo, cp0.WorkspaceDir, cp0.RepoRoot)
	}

	writeTestFile(t, filepath.Join(symlinkRepo, "README.md"), "edited via symlink\n")
	cp1 := mustCaptureTurn(t, ctx, store, symlinkRepo, "sym-thread", 1)

	diff, err := store.DiffRefs(ctx, symlinkRepo, cp0.Ref, cp1.Ref)
	if err != nil {
		t.Fatalf("DiffRefs via symlink: %v", err)
	}
	if len(diff.Files) != 1 || diff.Files[0].Path != "README.md" {
		t.Fatalf("unexpected diff via symlink: %+v", diff.Files)
	}

	if err := store.RestoreRef(ctx, symlinkRepo, cp0.Ref); err != nil {
		t.Fatalf("RestoreRef via symlink: %v", err)
	}
	if got := readTestFile(t, filepath.Join(repo, "README.md")); got != "hello\nline2\n" {
		t.Fatalf("README.md not restored via symlink: %q", got)
	}
}

func TestCaptureBoundedTimeout(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)

	// Configure a slow git clean filter on *.slow so `git add` blocks until killed by timeout.
	runTestGit(t, repo, "config", "filter.slowcap.clean", "sleep 5")
	writeTestFile(t, filepath.Join(repo, ".gitattributes"), "*.slow filter=slowcap\n")
	writeTestFile(t, filepath.Join(repo, "hang.slow"), "trigger slow filter\n")

	store := NewStore()
	store.CaptureTimeout = 200 * time.Millisecond

	start := time.Now()
	_, err := store.Capture(ctx, CaptureOptions{
		RepoDir:  repo,
		ThreadID: "timeout-thread",
		Ordinal:  0,
		Timeout:  200 * time.Millisecond,
	})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("expected timeout error, got nil")
	}
	if !errors.Is(err, ErrTimeout) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected ErrTimeout + DeadlineExceeded, got: %v", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("timeout took too long (%v); process group may not have been killed promptly", elapsed)
	}
}

func TestCheckRestoreIsolation(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	wtA := filepath.Join(base, "wt-a")
	wtB := filepath.Join(base, "wt-b")
	nested := filepath.Join(wtA, "packages", "sub")
	for _, d := range []string{wtA, wtB, nested} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	wtASymlink := filepath.Join(base, "wt-a-link")
	if err := os.Symlink(wtA, wtASymlink); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	t.Run("isolated worktree with separate sibling thread", func(t *testing.T) {
		res, err := CheckRestoreIsolation(RestoreIsolationRequest{
			Target: ThreadWorkspace{
				ThreadID:     "t1",
				WorkspaceDir: wtA,
				WorktreePath: wtA,
			},
			OtherThreads: []ThreadWorkspace{
				{ThreadID: "t2", WorkspaceDir: wtB, WorktreePath: wtB, Active: true},
			},
			RequireWorktree: true,
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !res.Isolated || res.Err() != nil {
			t.Fatalf("expected isolated, got %+v", res)
		}
	})

	t.Run("shared workspace detected via symlink", func(t *testing.T) {
		res, err := CheckRestoreIsolation(RestoreIsolationRequest{
			Target: ThreadWorkspace{
				ThreadID:     "t1",
				WorkspaceDir: wtA,
				WorktreePath: wtA,
			},
			OtherThreads: []ThreadWorkspace{
				{ThreadID: "t2", WorkspaceDir: wtASymlink, WorktreePath: wtASymlink, Active: true},
			},
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if res.Isolated || res.Violation != ViolationSharedWorkspace {
			t.Fatalf("expected shared workspace violation, got %+v", res)
		}
		if !errors.Is(res.Err(), ErrSharedWorkspace) {
			t.Fatalf("expected ErrSharedWorkspace, got %v", res.Err())
		}
		if strings.Contains(res.Message, "--worktree") || strings.Contains(res.Message, "--no-files") {
			t.Fatalf("shared workspace violation message must be surface-neutral, got %q", res.Message)
		}
		if len(res.ConflictingThreadIDs) != 1 || res.ConflictingThreadIDs[0] != "t2" {
			t.Fatalf("unexpected conflicting threads: %v", res.ConflictingThreadIDs)
		}
	})

	t.Run("nested directory overlap blocks restore", func(t *testing.T) {
		res, err := CheckRestoreIsolation(RestoreIsolationRequest{
			Target: ThreadWorkspace{
				ThreadID:     "t1",
				WorkspaceDir: wtA,
				WorktreePath: wtA,
			},
			OtherThreads: []ThreadWorkspace{
				{ThreadID: "t2", WorkspaceDir: nested, Active: true},
			},
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if res.Isolated || res.Violation != ViolationSharedWorkspace {
			t.Fatalf("expected nested overlap violation, got %+v", res)
		}
	})

	t.Run("deleted thread and idle non-mutating side chat are exempt", func(t *testing.T) {
		res, err := CheckRestoreIsolation(RestoreIsolationRequest{
			Target: ThreadWorkspace{
				ThreadID:     "t1",
				WorkspaceDir: wtA,
				WorktreePath: wtA,
			},
			OtherThreads: []ThreadWorkspace{
				{ThreadID: "deleted", WorkspaceDir: wtA, WorktreePath: wtA, Deleted: true},
				{ThreadID: "side-clean", WorkspaceDir: wtA, WorktreePath: wtA, IsSideChat: true, Active: false, HasWorkspaceMutations: false},
			},
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !res.Isolated {
			t.Fatalf("expected isolated, got %+v", res)
		}
	})

	t.Run("mutating side chat blocks restore", func(t *testing.T) {
		res, err := CheckRestoreIsolation(RestoreIsolationRequest{
			Target: ThreadWorkspace{
				ThreadID:     "t1",
				WorkspaceDir: wtA,
				WorktreePath: wtA,
			},
			OtherThreads: []ThreadWorkspace{
				{ThreadID: "side-dirty", WorkspaceDir: wtA, WorktreePath: wtA, IsSideChat: true, Active: false, HasWorkspaceMutations: true},
			},
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if res.Isolated {
			t.Fatalf("expected mutating side chat to block restore")
		}
	})

	t.Run("completed descendant subagent is exempt while active subagent blocks", func(t *testing.T) {
		res, err := CheckRestoreIsolation(RestoreIsolationRequest{
			Target: ThreadWorkspace{
				ThreadID:     "parent",
				WorkspaceDir: wtA,
				WorktreePath: wtA,
			},
			OtherThreads: []ThreadWorkspace{
				{ThreadID: "child", WorkspaceDir: wtA, WorktreePath: wtA, IsSubagent: true, ParentThreadID: "parent", Completed: true, Active: false},
				{ThreadID: "grandchild", WorkspaceDir: wtA, WorktreePath: wtA, IsSubagent: true, ParentThreadID: "child", Completed: true, Active: false},
			},
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !res.Isolated {
			t.Fatalf("expected completed descendant subagents to be exempt, got %+v", res)
		}

		resActive, err := CheckRestoreIsolation(RestoreIsolationRequest{
			Target: ThreadWorkspace{
				ThreadID:     "parent",
				WorkspaceDir: wtA,
				WorktreePath: wtA,
			},
			OtherThreads: []ThreadWorkspace{
				{ThreadID: "child", WorkspaceDir: wtA, WorktreePath: wtA, IsSubagent: true, ParentThreadID: "parent", Active: true},
			},
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if resActive.Isolated {
			t.Fatalf("expected active subagent to block restore")
		}
	})

	t.Run("strict RequireWorktree rejects main checkout", func(t *testing.T) {
		res, err := CheckRestoreIsolation(RestoreIsolationRequest{
			Target: ThreadWorkspace{
				ThreadID:     "t1",
				WorkspaceDir: wtA,
				WorktreePath: "",
			},
			RequireWorktree: true,
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if res.Isolated || res.Violation != ViolationNoWorktree || !res.UsesMainWorktree {
			t.Fatalf("expected ViolationNoWorktree, got %+v", res)
		}
		if strings.Contains(res.Message, "--worktree") || strings.Contains(res.Message, "--no-files") {
			t.Fatalf("no-worktree violation message must be surface-neutral, got %q", res.Message)
		}
	})

	t.Run("worktree mismatch blocks restore", func(t *testing.T) {
		res, err := CheckRestoreIsolation(RestoreIsolationRequest{
			Target: ThreadWorkspace{
				ThreadID:     "t1",
				WorkspaceDir: wtB,
				WorktreePath: wtA,
			},
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if res.Isolated || res.Violation != ViolationWorktreeMismatch {
			t.Fatalf("expected ViolationWorktreeMismatch, got %+v", res)
		}
	})

	t.Run("main checkout exempts completed descendant subagent and clean side chat", func(t *testing.T) {
		res, err := CheckRestoreIsolation(RestoreIsolationRequest{
			Target: ThreadWorkspace{
				ThreadID:     "parent-main",
				WorkspaceDir: wtA,
			},
			OtherThreads: []ThreadWorkspace{
				{ThreadID: "child-main", WorkspaceDir: wtASymlink, IsSubagent: true, ParentThreadID: "parent-main", Completed: true},
				{ThreadID: "side-main", WorkspaceDir: wtASymlink, IsSideChat: true},
			},
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !res.Isolated || !res.UsesMainWorktree {
			t.Fatalf("expected main-workspace parent isolated from completed descendant subagent, got %+v", res)
		}

		resActive, err := CheckRestoreIsolation(RestoreIsolationRequest{
			Target: ThreadWorkspace{
				ThreadID:     "parent-main",
				WorkspaceDir: wtA,
			},
			OtherThreads: []ThreadWorkspace{
				{ThreadID: "child-main", WorkspaceDir: wtA, IsSubagent: true, ParentThreadID: "parent-main", Active: true},
			},
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if resActive.Isolated || resActive.Violation != ViolationSharedWorkspace {
			t.Fatalf("expected active main-workspace subagent to block restore, got %+v", resActive)
		}
	})
}

func TestWorktreeLifecycleAndCheckpointsInsideWorktree(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)
	wtBase := t.TempDir()
	wt1Path := filepath.Join(wtBase, "wt-feature-1")
	wt2Path := filepath.Join(wtBase, "wt-detached")

	if _, err := CreateWorktree(ctx, repo, "main", "--evil", wt1Path); !errors.Is(err, ErrInvalidRef) {
		t.Fatalf("expected ErrInvalidRef for option-like branch, got %v", err)
	}

	wt1, err := CreateWorktree(ctx, repo, "main", "feature/wt-1", wt1Path)
	if err != nil {
		t.Fatalf("CreateWorktree(wt1): %v", err)
	}
	if wt1.Branch != "feature/wt-1" || wt1.IsMain || wt1.Detached {
		t.Fatalf("unexpected wt1 info: %+v", wt1)
	}

	if _, err := CreateWorktree(ctx, repo, "main", "feature/wt-1", filepath.Join(wtBase, "other")); !errors.Is(err, ErrBranchExists) {
		t.Fatalf("expected ErrBranchExists, got %v", err)
	}
	if _, err := CreateWorktree(ctx, repo, "main", "feature/wt-dup", wt1Path); !errors.Is(err, ErrWorktreeExists) {
		t.Fatalf("expected ErrWorktreeExists, got %v", err)
	}

	wt2, err := CreateWorktree(ctx, repo, "main", "", wt2Path)
	if err != nil {
		t.Fatalf("CreateWorktree(detached): %v", err)
	}
	if !wt2.Detached || wt2.Branch != "" {
		t.Fatalf("expected detached worktree, got %+v", wt2)
	}

	b1, err := CurrentBranch(ctx, wt1.Path)
	if err != nil || b1 != "feature/wt-1" {
		t.Fatalf("CurrentBranch(wt1) = (%q, %v)", b1, err)
	}
	b2, err := CurrentBranch(ctx, wt2.Path)
	if err != nil || b2 != "" {
		t.Fatalf("CurrentBranch(detached) = (%q, %v), want empty", b2, err)
	}

	nested := filepath.Join(wt1.Path, "nested", "dir")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	root, err := RepoRoot(ctx, nested)
	if err != nil || root != wt1.Path {
		t.Fatalf("RepoRoot(nested) = (%q, %v), want %q", root, err, wt1.Path)
	}

	list, err := ListWorktrees(ctx, repo)
	if err != nil {
		t.Fatalf("ListWorktrees: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("expected 3 worktrees, got %d: %+v", len(list), list)
	}
	if !list[0].IsMain || list[0].Path != repo {
		t.Fatalf("expected first worktree to be main repo %q, got %+v", repo, list[0])
	}

	store := NewStore()
	cp0 := mustCaptureBaseline(t, ctx, store, wt1.Path, "wt1-thread")
	writeTestFile(t, filepath.Join(wt1.Path, "README.md"), "wt1 modified\n")
	writeTestFile(t, filepath.Join(wt1.Path, "wt1_only.txt"), "dirty\n")
	cp1 := mustCaptureTurn(t, ctx, store, wt1.Path, "wt1-thread", 1)
	diff, err := store.DiffRefs(ctx, wt1.Path, cp0.Ref, cp1.Ref)
	if err != nil || len(diff.Files) != 2 {
		t.Fatalf("DiffRefs in wt1 = (%+v, %v)", diff, err)
	}
	if got := readTestFile(t, filepath.Join(repo, "README.md")); got != "hello\nline2\n" {
		t.Fatalf("main repo README.md changed: %q", got)
	}

	if err := RemoveWorktree(ctx, repo, wt1.Path, false); err == nil {
		t.Fatalf("expected RemoveWorktree(force=false) to fail on dirty worktree")
	}
	if err := RemoveWorktree(ctx, repo, wt1.Path, true); err != nil {
		t.Fatalf("RemoveWorktree(force=true): %v", err)
	}
	if err := RemoveWorktree(ctx, repo, wt1.Path, true); err != nil {
		t.Fatalf("second RemoveWorktree should be idempotent, got: %v", err)
	}
	if err := RemoveWorktree(ctx, repo, wt2.Path, false); err != nil {
		t.Fatalf("RemoveWorktree(wt2): %v", err)
	}

	listAfter, err := ListWorktrees(ctx, repo)
	if err != nil {
		t.Fatalf("ListWorktrees after remove: %v", err)
	}
	if len(listAfter) != 1 || listAfter[0].Path != repo {
		t.Fatalf("expected only main worktree remaining, got %+v", listAfter)
	}
}

func TestConcurrentCapturesRaceSafety(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)
	store := NewStore()

	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tid := fmt.Sprintf("concurrent-%d", idx)
			if _, err := store.CaptureBaseline(ctx, repo, tid); err != nil {
				errs <- err
				return
			}
			if _, err := store.CaptureTurn(ctx, repo, tid, 1); err != nil {
				errs <- err
				return
			}
		}(i)
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent capture error: %v", err)
	}

	for i := 0; i < workers; i++ {
		tid := fmt.Sprintf("concurrent-%d", i)
		refs, err := store.ListRefs(ctx, repo, tid)
		if err != nil || len(refs) != 2 {
			t.Fatalf("thread %s refs = (%+v, %v), want 2 refs", tid, refs, err)
		}
	}
}

func TestRefValidation(t *testing.T) {
	t.Parallel()
	badThreadIDs := []string{"", "-flag", ".dot", "dot.", "a..b", "a/b", "a\\b", "a b", "foo.lock", "a@{0}", "a:b"}
	for _, id := range badThreadIDs {
		if _, err := RefName(id, 0); !errors.Is(err, ErrInvalidThreadID) {
			t.Fatalf("RefName(%q, 0) err = %v, want ErrInvalidThreadID", id, err)
		}
	}
	if _, err := RefName("valid-thread_1", -1); !errors.Is(err, ErrInvalidOrdinal) {
		t.Fatalf("RefName negative ordinal err = %v, want ErrInvalidOrdinal", err)
	}
	ref, err := RefName("valid-thread_1", 42)
	if err != nil || ref != "refs/xocode/checkpoints/valid-thread_1/42" {
		t.Fatalf("RefName = (%q, %v)", ref, err)
	}
	if ord, ok := ParseRefOrdinal("valid-thread_1", ref); !ok || ord != 42 {
		t.Fatalf("ParseRefOrdinal = (%d, %v), want (42, true)", ord, ok)
	}
}

func TestRestoreDeletedTrackedFileAndExcludePaths(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)
	store := NewStore()

	if err := os.Remove(filepath.Join(repo, "README.md")); err != nil {
		t.Fatalf("remove README.md: %v", err)
	}
	writeTestFile(t, filepath.Join(repo, "nested_scope", "keep.txt"), "nested v1\n")

	cp0 := mustCaptureBaseline(t, ctx, store, repo, "del-thread", "nested_scope")

	writeTestFile(t, filepath.Join(repo, "README.md"), "recreated\n")
	writeTestFile(t, filepath.Join(repo, "nested_scope", "keep.txt"), "nested v2\n")
	mustCaptureTurn(t, ctx, store, repo, "del-thread", 1, "nested_scope")

	if err := store.RestoreRef(ctx, repo, cp0.Ref, WithRestoreExcludePaths("nested_scope")); err != nil {
		t.Fatalf("RestoreRef: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "README.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected README.md deleted after restore to cp0, stat err = %v", err)
	}
	if got := readTestFile(t, filepath.Join(repo, "nested_scope", "keep.txt")); got != "nested v2\n" {
		t.Fatalf("excluded nested_scope/keep.txt = %q, want nested v2", got)
	}
}

func TestCreateWorktreeExistingBranchAndSymlinkRepo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)

	runTestGit(t, repo, "branch", "existing-branch")

	linkDir := filepath.Join(t.TempDir(), "repo-sym")
	if err := os.Symlink(repo, linkDir); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	wtPath := filepath.Join(t.TempDir(), "wt-existing")
	info, err := CreateWorktree(ctx, linkDir, "", "existing-branch", wtPath)
	if err != nil {
		t.Fatalf("CreateWorktree existing branch: %v", err)
	}
	if info.Branch != "existing-branch" || info.Detached {
		t.Fatalf("unexpected worktree info: %+v", info)
	}
	if err := RemoveWorktree(ctx, linkDir, wtPath, false); err != nil {
		t.Fatalf("RemoveWorktree via symlink: %v", err)
	}
}

func TestWorkspaceGitInspectAndFourModeDiffs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Create a bare origin remote and local clone so origin/HEAD, upstream, ahead, and behind are real.
	bareOrigin := filepath.Join(t.TempDir(), "origin.git")
	runTestGit(t, filepath.Dir(bareOrigin), "init", "--bare", "-b", "main", bareOrigin)

	repo := initTestRepo(t)
	runTestGit(t, repo, "remote", "add", "origin", bareOrigin)
	runTestGit(t, repo, "push", "-u", "origin", "main")
	runTestGit(t, repo, "remote", "set-head", "origin", "main")

	rootCommit := strings.TrimSpace(runTestGit(t, repo, "rev-parse", "HEAD"))

	// Create a second clone to push an upstream commit on main so main is behind origin/main later.
	peerDir := filepath.Join(t.TempDir(), "peer")
	runTestGit(t, filepath.Dir(peerDir), "clone", bareOrigin, peerDir)
	runTestGit(t, peerDir, "config", "user.name", "Peer User")
	runTestGit(t, peerDir, "config", "user.email", "peer@example.com")
	writeTestFile(t, filepath.Join(peerDir, "upstream.txt"), "from upstream\n")
	runTestGit(t, peerDir, "add", "upstream.txt")
	runTestGit(t, peerDir, "commit", "-m", "upstream commit")
	runTestGit(t, peerDir, "push", "origin", "main")

	runTestGit(t, repo, "fetch", "origin")
	writeTestFile(t, filepath.Join(repo, "local1.txt"), "local one\n")
	runTestGit(t, repo, "add", "local1.txt")
	runTestGit(t, repo, "commit", "-m", "local commit 1")
	writeTestFile(t, filepath.Join(repo, "local2.txt"), "local two\n")
	runTestGit(t, repo, "add", "local2.txt")
	runTestGit(t, repo, "commit", "-m", "local commit 2")

	cleanStatus, err := InspectWorkspaceGit(ctx, repo)
	if err != nil {
		t.Fatalf("InspectWorkspaceGit(clean): %v", err)
	}
	if cleanStatus.Branch != "main" || cleanStatus.DetachedHEAD {
		t.Fatalf("unexpected branch state: %+v", cleanStatus)
	}
	if cleanStatus.BaseBranch != "origin/main" {
		t.Fatalf("BaseBranch = %q, want origin/main", cleanStatus.BaseBranch)
	}
	if cleanStatus.Upstream != "origin/main" || cleanStatus.Ahead != 2 || cleanStatus.Behind != 1 {
		t.Fatalf("expected upstream origin/main ahead=2 behind=1, got %+v", cleanStatus)
	}
	if cleanStatus.IsWorktree {
		t.Fatalf("expected main checkout IsWorktree=false")
	}
	if cleanStatus.UncommittedFiles != 0 || cleanStatus.Additions != 0 || cleanStatus.Deletions != 0 {
		t.Fatalf("expected clean working tree counts, got %+v", cleanStatus)
	}

	runTestGit(t, repo, "checkout", "-b", "feat/ux")
	writeTestFile(t, filepath.Join(repo, "feature.txt"), "feat line 1\nfeat line 2\n")
	runTestGit(t, repo, "add", "feature.txt")
	runTestGit(t, repo, "commit", "-m", "feat: add feature file")
	featCommit1 := strings.TrimSpace(runTestGit(t, repo, "rev-parse", "HEAD"))

	writeTestFile(t, filepath.Join(repo, "README.md"), "hello\nline2\nfeat line 3\n")
	runTestGit(t, repo, "add", "README.md")
	runTestGit(t, repo, "commit", "-m", "feat: update readme")
	featCommit2 := strings.TrimSpace(runTestGit(t, repo, "rev-parse", "HEAD"))

	commits, err := RecentCommits(ctx, repo, 3)
	if err != nil {
		t.Fatalf("RecentCommits: %v", err)
	}
	if len(commits) != 3 {
		t.Fatalf("expected 3 commits, got %d", len(commits))
	}
	if commits[0].SHA != featCommit2 || commits[0].Subject != "feat: update readme" || commits[0].Author != "Test User" || commits[0].CommittedAt.IsZero() {
		t.Fatalf("unexpected newest commit: %+v", commits[0])
	}
	if commits[1].SHA != featCommit1 || commits[1].Subject != "feat: add feature file" {
		t.Fatalf("unexpected second commit: %+v", commits[1])
	}

	headDiff, err := CommitDiff(ctx, repo, featCommit2)
	if err != nil {
		t.Fatalf("CommitDiff(head): %v", err)
	}
	if len(headDiff.Files) != 1 || headDiff.Files[0].Path != "README.md" || headDiff.TotalInsertions != 1 || !strings.Contains(headDiff.Patch, "+feat line 3") {
		t.Fatalf("unexpected head CommitDiff: %+v", headDiff)
	}

	rootDiff, err := CommitDiff(ctx, repo, rootCommit)
	if err != nil {
		t.Fatalf("CommitDiff(root): %v", err)
	}
	if len(rootDiff.Files) != 2 || rootDiff.FromCommit != "" || rootDiff.ToCommit != rootCommit || !strings.Contains(rootDiff.Patch, "+hello") {
		t.Fatalf("unexpected root CommitDiff: %+v", rootDiff)
	}

	branchVsMain, err := BranchDiff(ctx, repo, "main")
	if err != nil {
		t.Fatalf("BranchDiff(main): %v", err)
	}
	if len(branchVsMain.Files) != 2 || branchVsMain.TotalInsertions != 3 || !strings.Contains(branchVsMain.Patch, "+feat line 1") {
		t.Fatalf("unexpected BranchDiff(main): %+v", branchVsMain)
	}
	branchAuto, err := BranchDiff(ctx, repo, "")
	if err != nil {
		t.Fatalf("BranchDiff(auto): %v", err)
	}
	// Since origin/main diverged at rootCommit, merge-base(origin/main, feat/ux) == rootCommit,
	// so upstream.txt from origin/main MUST NOT appear in our branch diff!
	if branchAuto.FromRef != "origin/main" || strings.Contains(branchAuto.Patch, "from upstream") {
		t.Fatalf("expected BranchDiff(auto) to diff against merge-base without upstream noise: fromRef=%q files=%+v", branchAuto.FromRef, branchAuto.Files)
	}
	if len(branchAuto.Files) != 4 {
		t.Fatalf("expected 4 files (local1, local2, feature, README) in BranchDiff(auto), got %+v", branchAuto.Files)
	}

	writeTestFile(t, filepath.Join(repo, "staged_only.txt"), "staged line\n")
	runTestGit(t, repo, "add", "staged_only.txt")
	writeTestFile(t, filepath.Join(repo, "README.md"), "hello\nchanged line\nfeat line 3\n")
	if err := os.Remove(filepath.Join(repo, "local2.txt")); err != nil {
		t.Fatalf("remove local2.txt: %v", err)
	}
	writeTestFile(t, filepath.Join(repo, "brand_new.txt"), "untracked a\nuntracked b\n")
	writeTestFile(t, filepath.Join(repo, "skip.log"), "ignored\n")

	indexPath := filepath.Join(repo, ".git", "index")
	beforeInfo, err := os.Stat(indexPath)
	if err != nil {
		t.Fatalf("stat .git/index: %v", err)
	}
	beforeBytes, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatalf("read .git/index: %v", err)
	}

	uncommitted, err := UncommittedDiff(ctx, repo)
	if err != nil {
		t.Fatalf("UncommittedDiff: %v", err)
	}
	if len(uncommitted.Files) != 4 {
		t.Fatalf("expected 4 uncommitted files (README.md, brand_new.txt, local2.txt, staged_only.txt), got %+v", uncommitted.Files)
	}
	if uncommitted.TotalInsertions != 4 || uncommitted.TotalDeletions != 2 {
		t.Fatalf("unexpected uncommitted totals: +%d -%d (files=%+v)", uncommitted.TotalInsertions, uncommitted.TotalDeletions, uncommitted.Files)
	}
	if !strings.Contains(uncommitted.Patch, "+untracked a") || !strings.Contains(uncommitted.Patch, "+staged line") || strings.Contains(uncommitted.Patch, "skip.log") {
		t.Fatalf("unexpected uncommitted patch:\n%s", uncommitted.Patch)
	}

	dirtyStatus, err := InspectWorkspaceGit(ctx, repo)
	if err != nil {
		t.Fatalf("InspectWorkspaceGit(dirty): %v", err)
	}
	if dirtyStatus.UncommittedFiles != 4 || dirtyStatus.Additions != 4 || dirtyStatus.Deletions != 2 {
		t.Fatalf("unexpected dirty WorkspaceGitStatus: %+v", dirtyStatus)
	}

	afterInfo, err := os.Stat(indexPath)
	if err != nil {
		t.Fatalf("stat .git/index after: %v", err)
	}
	afterBytes, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatalf("read .git/index after: %v", err)
	}
	if !afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
		t.Fatalf(".git/index mtime changed: before=%v after=%v", beforeInfo.ModTime(), afterInfo.ModTime())
	}
	if !bytes.Equal(beforeBytes, afterBytes) {
		t.Fatalf(".git/index contents were mutated by UncommittedDiff/InspectWorkspaceGit")
	}

	wtPath := filepath.Join(t.TempDir(), "linked-wt")
	if _, err := CreateWorktree(ctx, repo, "", "", wtPath); err != nil {
		t.Fatalf("CreateWorktree detached: %v", err)
	}
	wtStatus, err := InspectWorkspaceGit(ctx, wtPath)
	if err != nil {
		t.Fatalf("InspectWorkspaceGit(worktree): %v", err)
	}
	if !wtStatus.IsWorktree || !wtStatus.DetachedHEAD || wtStatus.Branch != "" {
		t.Fatalf("expected linked detached worktree status, got %+v", wtStatus)
	}
}

func TestListAllCheckpointRefsIgnoresInheritedGitEnv(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	store := NewStore()

	mustCaptureBaseline(t, ctx, store, repo, "thr_alpha")
	writeTestFile(t, filepath.Join(repo, "alpha.txt"), "one\n")
	mustCaptureTurn(t, ctx, store, repo, "thr_alpha", 1)
	mustCaptureBaseline(t, ctx, store, repo, "thr_beta")

	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "bogus.git"))
	t.Setenv("GIT_INDEX_FILE", filepath.Join(t.TempDir(), "bogus.index"))

	refs, err := store.ListAllCheckpointRefs(ctx, repo)
	if err != nil {
		t.Fatalf("ListAllCheckpointRefs: %v", err)
	}
	want := []string{
		"refs/xocode/checkpoints/thr_alpha/0",
		"refs/xocode/checkpoints/thr_alpha/1",
		"refs/xocode/checkpoints/thr_beta/0",
	}
	if len(refs) != len(want) {
		t.Fatalf("ListAllCheckpointRefs returned %v, want %v", refs, want)
	}
	for i := range want {
		if refs[i] != want[i] {
			t.Fatalf("refs[%d] = %q, want %q (all=%v)", i, refs[i], want[i], refs)
		}
	}
}

func TestUntrackedNestedGitRepoDoesNotBreakCaptureOrInspect(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)
	store := NewStore()

	emptyNested := filepath.Join(repo, "scratch_repo")
	if err := os.MkdirAll(emptyNested, 0o755); err != nil {
		t.Fatalf("mkdir scratch_repo: %v", err)
	}
	runTestGit(t, emptyNested, "init", "-b", "main")

	deepNested := filepath.Join(repo, "vendor_tmp", "unborn_sub")
	if err := os.MkdirAll(deepNested, 0o755); err != nil {
		t.Fatalf("mkdir unborn_sub: %v", err)
	}
	runTestGit(t, deepNested, "init", "-b", "main")
	writeTestFile(t, filepath.Join(repo, "vendor_tmp", "keep.txt"), "kept\n")

	cp0 := mustCaptureBaseline(t, ctx, store, repo, "nested-git")
	treeFiles := runTestGit(t, repo, "ls-tree", "-r", "--name-only", cp0.CommitOID)
	if !strings.Contains(treeFiles, "vendor_tmp/keep.txt") {
		t.Fatalf("expected sibling file captured, got:\n%s", treeFiles)
	}
	if strings.Contains(treeFiles, "scratch_repo") || strings.Contains(treeFiles, "unborn_sub") {
		t.Fatalf("expected untracked nested git repos excluded, got:\n%s", treeFiles)
	}

	writeTestFile(t, filepath.Join(repo, "README.md"), "updated with nested repo\n")
	mustCaptureTurn(t, ctx, store, repo, "nested-git", 1)
	if _, err := InspectWorkspaceGit(ctx, repo); err != nil {
		t.Fatalf("InspectWorkspaceGit with unborn nested git repo: %v", err)
	}
	diff, err := UncommittedDiff(ctx, repo)
	if err != nil {
		t.Fatalf("UncommittedDiff with unborn nested git repo: %v", err)
	}
	if len(diff.Files) != 2 {
		t.Fatalf("expected README.md and vendor_tmp/keep.txt in UncommittedDiff, got %+v", diff.Files)
	}
	if err := store.RestoreRef(ctx, repo, cp0.Ref); err != nil {
		t.Fatalf("RestoreRef with unborn nested git repo: %v", err)
	}
	if got := readTestFile(t, filepath.Join(repo, "README.md")); got != "hello\nline2\n" {
		t.Fatalf("README.md = %q, want baseline", got)
	}
	if _, err := os.Stat(filepath.Join(emptyNested, ".git")); err != nil {
		t.Fatalf("expected nested git repo preserved after restore: %v", err)
	}
}

func TestSubdirectoryWorkspaceCaptureDiffAndRestoreConsistency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)
	subdir := filepath.Join(repo, "packages", "app")
	writeTestFile(t, filepath.Join(subdir, "main.go"), "package app\n")
	writeTestFile(t, filepath.Join(repo, "root_file.txt"), "root v1\n")
	runTestGit(t, repo, "add", ".")
	runTestGit(t, repo, "commit", "-m", "add subdir and root file")

	store := NewStore()
	cp0 := mustCaptureBaseline(t, ctx, store, subdir, "subdir-thread")
	if cp0.RepoRoot != repo || cp0.WorkspaceDir != subdir {
		t.Fatalf("unexpected paths: root=%q workspace=%q", cp0.RepoRoot, cp0.WorkspaceDir)
	}

	writeTestFile(t, filepath.Join(subdir, "main.go"), "package app // turn 1\n")
	writeTestFile(t, filepath.Join(repo, "root_file.txt"), "root v2\n")
	writeTestFile(t, filepath.Join(repo, "sibling_new.txt"), "outside subdir\n")
	writeTestFile(t, filepath.Join(repo, "excluded.txt"), "skip me\n")

	cp1 := mustCaptureTurn(t, ctx, store, subdir, "subdir-thread", 1, "excluded.txt")
	diff, err := store.DiffRefs(ctx, subdir, cp0.Ref, cp1.Ref)
	if err != nil {
		t.Fatalf("DiffRefs from subdir: %v", err)
	}
	paths := make(map[string]bool, len(diff.Files))
	for _, f := range diff.Files {
		paths[f.Path] = true
	}
	for _, wantPath := range []string{"packages/app/main.go", "root_file.txt", "sibling_new.txt"} {
		if !paths[wantPath] {
			t.Fatalf("expected %s in subdir capture diff, got %+v", wantPath, diff.Files)
		}
	}
	if paths["excluded.txt"] {
		t.Fatalf("expected excluded.txt omitted from capture, got %+v", diff.Files)
	}

	if err := store.RestoreRef(ctx, subdir, cp0.Ref, WithRestoreExcludePaths("excluded.txt")); err != nil {
		t.Fatalf("RestoreRef from subdir: %v", err)
	}
	if got := readTestFile(t, filepath.Join(repo, "root_file.txt")); got != "root v1\n" {
		t.Fatalf("root_file.txt = %q, want root v1", got)
	}
	if _, err := os.Stat(filepath.Join(repo, "sibling_new.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected sibling_new.txt removed on restore, stat err = %v", err)
	}
	if got := readTestFile(t, filepath.Join(repo, "excluded.txt")); got != "skip me\n" {
		t.Fatalf("excluded.txt should be preserved, got %q", got)
	}
}

func TestDiffTurnAndCaptureTurnWithOrdinalGaps(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)
	store := NewStore()

	cp0 := mustCaptureBaseline(t, ctx, store, repo, "gap-thread")
	writeTestFile(t, filepath.Join(repo, "README.md"), "turn 1\n")
	cp1 := mustCaptureTurn(t, ctx, store, repo, "gap-thread", 1)
	writeTestFile(t, filepath.Join(repo, "README.md"), "turn 2\n")
	mustCaptureTurn(t, ctx, store, repo, "gap-thread", 2)
	if _, err := store.DeleteRefsAfter(ctx, repo, "gap-thread", 1); err != nil {
		t.Fatalf("DeleteRefsAfter(1): %v", err)
	}

	writeTestFile(t, filepath.Join(repo, "README.md"), "turn 3 after rollback\n")
	cp3 := mustCaptureTurn(t, ctx, store, repo, "gap-thread", 3)
	if cp3.ParentOID != cp1.CommitOID {
		t.Fatalf("cp3 parent = %s, want cp1 %s (cp0=%s)", cp3.ParentOID, cp1.CommitOID, cp0.CommitOID)
	}

	diff, err := store.DiffTurn(ctx, repo, "gap-thread", 3)
	if err != nil {
		t.Fatalf("DiffTurn(3) across ordinal gap: %v", err)
	}
	if diff.FromRef != cp1.Ref || diff.ToRef != cp3.Ref {
		t.Fatalf("DiffTurn(3) refs = (%s -> %s), want (%s -> %s)", diff.FromRef, diff.ToRef, cp1.Ref, cp3.Ref)
	}
	if !strings.Contains(diff.Patch, "-turn 1") || !strings.Contains(diff.Patch, "+turn 3 after rollback") {
		t.Fatalf("unexpected gap diff patch:\n%s", diff.Patch)
	}
}

func TestReadOnlyInspectAndUncommittedDiffDoNotWriteGitObjects(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)

	listObjects := func() []string {
		var files []string
		err := filepath.WalkDir(filepath.Join(repo, ".git", "objects"), func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() {
				files = append(files, path)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk .git/objects: %v", err)
		}
		return files
	}

	writeTestFile(t, filepath.Join(repo, "README.md"), "dirty tracked change\n")
	writeTestFile(t, filepath.Join(repo, "untracked_blob.txt"), "do not persist into .git/objects\n")
	before := listObjects()

	status, err := InspectWorkspaceGit(ctx, repo)
	if err != nil {
		t.Fatalf("InspectWorkspaceGit: %v", err)
	}
	if status.UncommittedFiles != 2 {
		t.Fatalf("expected 2 uncommitted files, got %+v", status)
	}
	diff, err := UncommittedDiff(ctx, repo)
	if err != nil {
		t.Fatalf("UncommittedDiff: %v", err)
	}
	if len(diff.Files) != 2 || !strings.Contains(diff.Patch, "+do not persist into .git/objects") {
		t.Fatalf("unexpected UncommittedDiff: %+v", diff)
	}

	after := listObjects()
	if len(before) != len(after) {
		t.Fatalf(".git/objects grew during read-only inspection: before=%d after=%d", len(before), len(after))
	}
	for i := range before {
		if before[i] != after[i] {
			t.Fatalf(".git/objects changed at %d: %s vs %s", i, before[i], after[i])
		}
	}
}

func TestRestoreRefRestoresSameSizeRacyGitEdit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)
	store := NewStore()

	target := filepath.Join(repo, "same_size.txt")
	writeTestFile(t, target, "value 01\n")
	runTestGit(t, repo, "add", "same_size.txt")
	runTestGit(t, repo, "commit", "-m", "add same_size.txt")

	indexPath := filepath.Join(repo, ".git", "index")
	indexInfo, err := os.Stat(indexPath)
	if err != nil {
		t.Fatalf("stat .git/index: %v", err)
	}
	racyTime := indexInfo.ModTime().Add(-2 * time.Second).Truncate(time.Second)
	if err := os.Chtimes(indexPath, racyTime, racyTime); err != nil {
		t.Fatalf("chtimes index: %v", err)
	}
	if err := os.Chtimes(target, racyTime, racyTime); err != nil {
		t.Fatalf("chtimes target: %v", err)
	}
	runTestGit(t, repo, "update-index", "--refresh")
	if err := os.Chtimes(indexPath, racyTime, racyTime); err != nil {
		t.Fatalf("chtimes index after refresh: %v", err)
	}

	cp0 := mustCaptureBaseline(t, ctx, store, repo, "racy-thread")

	writeTestFile(t, target, "value 02\n")
	if err := os.Chtimes(target, racyTime, racyTime); err != nil {
		t.Fatalf("chtimes target after same-size edit: %v", err)
	}

	if err := store.RestoreRef(ctx, repo, cp0.Ref); err != nil {
		t.Fatalf("RestoreRef: %v", err)
	}
	if got := readTestFile(t, target); got != "value 01\n" {
		t.Fatalf("same_size.txt = %q, want %q", got, "value 01\n")
	}
}

func TestFetchingAWorktreeBaseUsesTheRemoteTipWithoutChangingTheProject(t *testing.T) {
	t.Parallel()
	remote := initTestRepo(t)
	runTestGit(t, remote, "branch", "-m", "stable")
	project := filepath.Join(t.TempDir(), "local")
	runTestGit(t, remote, "clone", "--", remote, project)
	oldHead := runTestGit(t, project, "rev-parse", "HEAD")
	writeTestFile(t, filepath.Join(project, "README.md"), "local edits")
	runTestGit(t, project, "add", "README.md")
	index := runTestGit(t, project, "write-tree")
	runTestGit(t, remote, "commit", "--allow-empty", "-m", "published")
	newHead := strings.TrimSpace(runTestGit(t, remote, "rev-parse", "HEAD"))
	for _, base := range []string{"", "origin/stable", "stable"} {
		commit, err := FetchWorktreeBase(t.Context(), project, base)
		if err != nil || commit != newHead {
			t.Fatalf("base %q resolved to %s, want remote HEAD %s, %v", base, commit, newHead, err)
		}
	}
	if runTestGit(t, project, "rev-parse", "HEAD") != oldHead || runTestGit(t, project, "write-tree") != index || readTestFile(t, filepath.Join(project, "README.md")) != "local edits" {
		t.Fatal("fetching an independent base altered the shared checkout")
	}
	if _, err := FetchWorktreeBase(t.Context(), project, "origin/missing"); err == nil {
		t.Fatal("a missing remote branch should not fall back to local work")
	}
}

func TestInspectWorkspaceGitReportsStagedOnlyChanges(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)
	readme := filepath.Join(repo, "README.md")
	original := readTestFile(t, readme)
	writeTestFile(t, readme, original+"staged line\n")
	runTestGit(t, repo, "add", "README.md")
	writeTestFile(t, readme, original)

	st, err := InspectWorkspaceGit(ctx, repo)
	if err != nil {
		t.Fatalf("InspectWorkspaceGit: %v", err)
	}
	if st.UncommittedFiles != 1 || st.Additions != 1 {
		t.Fatalf("expected 1 staged-only uncommitted file with 1 addition, got %+v", st)
	}
}

func TestInspectWorkspaceGitDirtyEdgeCases(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("untracked_binary_symlink_no_trailing_newline_and_spaces", func(t *testing.T) {
		t.Parallel()
		repo := initTestRepo(t)

		if err := os.WriteFile(filepath.Join(repo, "blob.bin"), []byte{0x89, 'P', 'N', 'G', 0x00, '\n', 'a', '\n'}, 0o644); err != nil {
			t.Fatalf("write blob.bin: %v", err)
		}
		writeTestFile(t, filepath.Join(repo, "empty.txt"), "")
		writeTestFile(t, filepath.Join(repo, "no_newline.txt"), "alpha\nbeta")
		writeTestFile(t, filepath.Join(repo, "dir with spaces", "my notes.txt"), "one\ntwo\nthree\n")

		wantFiles := 4
		wantAdditions := 5
		if err := os.Symlink("README.md", filepath.Join(repo, "readme_link")); err == nil {
			wantFiles++
			wantAdditions++
		} else if runtime.GOOS != "windows" {
			t.Fatalf("symlink: %v", err)
		}

		st, err := InspectWorkspaceGit(ctx, repo)
		if err != nil {
			t.Fatalf("InspectWorkspaceGit: %v", err)
		}
		if st.UncommittedFiles != wantFiles || st.Additions != wantAdditions || st.Deletions != 0 {
			t.Fatalf("InspectWorkspaceGit = (%d files, +%d -%d), want (%d files, +%d -0)",
				st.UncommittedFiles, st.Additions, st.Deletions, wantFiles, wantAdditions)
		}

		diff, err := UncommittedDiff(ctx, repo, WithStatOnly(true))
		if err != nil {
			t.Fatalf("UncommittedDiff: %v", err)
		}
		if st.UncommittedFiles != len(diff.Files) || st.Additions != diff.TotalInsertions || st.Deletions != diff.TotalDeletions {
			t.Fatalf("InspectWorkspaceGit (%d, +%d -%d) diverged from UncommittedDiff (%d, +%d -%d)",
				st.UncommittedFiles, st.Additions, st.Deletions, len(diff.Files), diff.TotalInsertions, diff.TotalDeletions)
		}
	})

	t.Run("renamed_tracked_file_with_spaces", func(t *testing.T) {
		t.Parallel()
		repo := initTestRepo(t)
		writeTestFile(t, filepath.Join(repo, "old name.txt"), "line1\nline2\n")
		runTestGit(t, repo, "add", "old name.txt")
		runTestGit(t, repo, "commit", "-m", "add spaced file")

		runTestGit(t, repo, "mv", "old name.txt", "new name.txt")
		writeTestFile(t, filepath.Join(repo, "new name.txt"), "line1\nline2\nline3\n")
		writeTestFile(t, filepath.Join(repo, "zzz after rename.txt"), "after\n")

		st, err := InspectWorkspaceGit(ctx, repo)
		if err != nil {
			t.Fatalf("InspectWorkspaceGit: %v", err)
		}
		if st.UncommittedFiles != 2 || st.Additions != 2 || st.Deletions != 0 {
			t.Fatalf("InspectWorkspaceGit = %+v, want 2 files +2 -0", st)
		}
	})

	t.Run("staged_only_reverted_with_unstaged_and_untracked", func(t *testing.T) {
		t.Parallel()
		repo := initTestRepo(t)
		writeTestFile(t, filepath.Join(repo, "other.txt"), "old\n")
		runTestGit(t, repo, "add", "other.txt")
		runTestGit(t, repo, "commit", "-m", "add other.txt")

		readme := filepath.Join(repo, "README.md")
		original := readTestFile(t, readme)
		writeTestFile(t, readme, original+"staged 1\nstaged 2\n")
		runTestGit(t, repo, "add", "README.md")
		writeTestFile(t, readme, original)

		writeTestFile(t, filepath.Join(repo, "other.txt"), "new\n")
		writeTestFile(t, filepath.Join(repo, "fresh.txt"), "u1\nu2")

		st, err := InspectWorkspaceGit(ctx, repo)
		if err != nil {
			t.Fatalf("InspectWorkspaceGit: %v", err)
		}
		if st.UncommittedFiles != 3 || st.Additions != 5 || st.Deletions != 1 {
			t.Fatalf("InspectWorkspaceGit = %+v, want 3 files +5 -1", st)
		}
	})

	t.Run("unborn_repo_with_staged_and_untracked", func(t *testing.T) {
		t.Parallel()
		repo := t.TempDir()
		runTestGit(t, repo, "init", "-b", "main")

		writeTestFile(t, filepath.Join(repo, "staged.txt"), "s1\ns2\n")
		runTestGit(t, repo, "add", "staged.txt")

		stagedDeleted := filepath.Join(repo, "staged_deleted.txt")
		writeTestFile(t, stagedDeleted, "sd1\n")
		runTestGit(t, repo, "add", "staged_deleted.txt")
		if err := os.Remove(stagedDeleted); err != nil {
			t.Fatalf("remove staged_deleted.txt: %v", err)
		}

		writeTestFile(t, filepath.Join(repo, "untracked.txt"), "u1\nu2")

		st, err := InspectWorkspaceGit(ctx, repo)
		if err != nil {
			t.Fatalf("InspectWorkspaceGit on unborn repo: %v", err)
		}
		if st.Branch != "main" || st.DetachedHEAD || st.HeadCommit != "" {
			t.Fatalf("unexpected unborn branch metadata: %+v", st)
		}
		if st.UncommittedFiles != 3 || st.Additions != 5 || st.Deletions != 0 {
			t.Fatalf("InspectWorkspaceGit on unborn repo = %+v, want 3 files +5 -0", st)
		}
	})

	t.Run("untracked_nested_git_repo", func(t *testing.T) {
		t.Parallel()
		repo := initTestRepo(t)
		nested := filepath.Join(repo, "nested_repo")
		if err := os.MkdirAll(nested, 0o755); err != nil {
			t.Fatalf("mkdir nested_repo: %v", err)
		}
		runTestGit(t, nested, "init", "-b", "main")
		writeTestFile(t, filepath.Join(nested, "inner.txt"), "ignored by parent\n")

		st, err := InspectWorkspaceGit(ctx, repo)
		if err != nil {
			t.Fatalf("InspectWorkspaceGit with nested repo only: %v", err)
		}
		if st.UncommittedFiles != 0 || st.Additions != 0 || st.Deletions != 0 {
			t.Fatalf("expected nested repo excluded from counts, got %+v", st)
		}

		writeTestFile(t, filepath.Join(repo, "sibling.txt"), "hi\n")
		writeTestFile(t, filepath.Join(repo, "README.md"), "hello\nline2\nline3\n")

		st, err = InspectWorkspaceGit(ctx, repo)
		if err != nil {
			t.Fatalf("InspectWorkspaceGit with nested repo and dirty files: %v", err)
		}
		if st.UncommittedFiles != 2 || st.Additions != 2 || st.Deletions != 0 {
			t.Fatalf("InspectWorkspaceGit = %+v, want 2 files +2 -0", st)
		}
	})
}

func TestInspectWorkspaceGitWithoutWritableTempDir(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	writeTestFile(t, filepath.Join(repo, "README.md"), "hello\nline2\nline3\n")
	writeTestFile(t, filepath.Join(repo, "staged.txt"), "staged\n")
	runTestGit(t, repo, "add", "staged.txt")
	writeTestFile(t, filepath.Join(repo, "untracked.txt"), "untracked\n")

	tmpDir := filepath.Join(t.TempDir(), "missing")
	t.Setenv("TMPDIR", tmpDir)
	t.Setenv("TEMP", tmpDir)
	t.Setenv("TMP", tmpDir)

	st, err := InspectWorkspaceGit(ctx, repo)
	if err != nil {
		t.Fatalf("InspectWorkspaceGit: %v", err)
	}
	if st.UncommittedFiles != 3 || st.Additions != 3 || st.Deletions != 0 {
		t.Fatalf("InspectWorkspaceGit = %+v, want 3 files +3 -0", st)
	}
}

func TestCaptureAndRestoreSubmoduleUncommittedEdits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	subRemote := initTestRepo(t)
	parent := initTestRepo(t)
	runTestGit(t, parent, "-c", "protocol.file.allow=always", "submodule", "add", subRemote, "sub")
	runTestGit(t, parent, "commit", "-m", "add submodule")

	subFile := filepath.Join(parent, "sub", "README.md")
	writeTestFile(t, subFile, "submodule state 1\n")
	store := NewStore()
	cp0, err := store.CaptureBaseline(ctx, parent, "sub-thread")
	if err != nil {
		t.Fatalf("CaptureBaseline: %v", err)
	}
	writeTestFile(t, subFile, "submodule state 2\n")
	if _, err := store.CaptureTurn(ctx, parent, "sub-thread", 1); err != nil {
		t.Fatalf("CaptureTurn: %v", err)
	}
	if err := store.RestoreRef(ctx, parent, cp0.Ref); err != nil {
		t.Fatalf("RestoreRef: %v", err)
	}
	if got := readTestFile(t, subFile); got != "submodule state 1\n" {
		t.Fatalf("submodule README.md = %q, want %q", got, "submodule state 1\n")
	}
}

func TestRestoreRefPreservesSparseCheckoutExclusions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)
	writeTestFile(t, filepath.Join(repo, "in", "a.txt"), "in v1\n")
	writeTestFile(t, filepath.Join(repo, "out", "b.txt"), "out v1\n")
	runTestGit(t, repo, "add", ".")
	runTestGit(t, repo, "commit", "-m", "add in and out")

	store := NewStore()
	cp0, err := store.CaptureBaseline(ctx, repo, "sparse-thread")
	if err != nil {
		t.Fatalf("CaptureBaseline: %v", err)
	}
	runTestGit(t, repo, "sparse-checkout", "set", "--cone", "in")
	if _, err := os.Stat(filepath.Join(repo, "out", "b.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected sparse checkout to exclude out/b.txt, stat err = %v", err)
	}
	writeTestFile(t, filepath.Join(repo, "in", "a.txt"), "in v2\n")
	if err := store.RestoreRef(ctx, repo, cp0.Ref); err != nil {
		t.Fatalf("RestoreRef: %v", err)
	}
	if got := readTestFile(t, filepath.Join(repo, "in", "a.txt")); got != "in v1\n" {
		t.Fatalf("in/a.txt = %q, want in v1", got)
	}
	if _, err := os.Stat(filepath.Join(repo, "out", "b.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sparse-excluded out/b.txt materialized on restore, stat err = %v", err)
	}
}

func TestAuthoredPathsBetweenExcludesFetchedUpstreamCommits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	remote := initTestRepo(t)
	local := filepath.Join(t.TempDir(), "local")
	runTestGit(t, remote, "clone", "--", remote, local)
	runTestGit(t, local, "config", "user.email", "test@example.com")
	runTestGit(t, local, "config", "user.name", "Test")

	store := NewStore()
	cp0, err := store.CaptureBaseline(ctx, local, "upstream-thread")
	if err != nil {
		t.Fatalf("CaptureBaseline: %v", err)
	}
	writeTestFile(t, filepath.Join(remote, "upstream1.txt"), "from remote 1\n")
	writeTestFile(t, filepath.Join(remote, "upstream2.txt"), "from remote 2\n")
	runTestGit(t, remote, "add", ".")
	runTestGit(t, remote, "commit", "-m", "upstream update")

	runTestGit(t, local, "pull", "--ff-only")
	writeTestFile(t, filepath.Join(local, "agent.txt"), "agent edit\n")
	cp1, err := store.CaptureTurn(ctx, local, "upstream-thread", 1)
	if err != nil {
		t.Fatalf("CaptureTurn: %v", err)
	}

	authored, filtered, err := store.AuthoredPathsBetween(ctx, local, cp0.Ref, cp1.Ref)
	if err != nil || !filtered {
		t.Fatalf("AuthoredPathsBetween = (%v, %v, %v), want filtered=true", authored, filtered, err)
	}
	if !slices.Equal(authored, []string{"agent.txt"}) {
		t.Fatalf("authored = %v, want [agent.txt]", authored)
	}
}

func TestAuthoredPathsBetweenScenarios(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("identical refs return unfiltered", func(t *testing.T) {
		t.Parallel()
		repo := initTestRepo(t)
		store := NewStore()
		cp0, err := store.CaptureBaseline(ctx, repo, "same-ref-thread")
		if err != nil {
			t.Fatalf("CaptureBaseline: %v", err)
		}
		authored, filtered, err := store.AuthoredPathsBetween(ctx, repo, cp0.Ref, cp0.Ref)
		if err != nil || filtered || len(authored) != 0 {
			t.Fatalf("AuthoredPathsBetween(same ref) = (%v, %v, %v), want (nil, false, nil)", authored, filtered, err)
		}
	})

	t.Run("missing checkpoint ref returns error", func(t *testing.T) {
		t.Parallel()
		repo := initTestRepo(t)
		store := NewStore()
		cp0, err := store.CaptureBaseline(ctx, repo, "missing-ref-thread")
		if err != nil {
			t.Fatalf("CaptureBaseline: %v", err)
		}
		missingRef, err := RefName("missing-ref-thread", 99)
		if err != nil {
			t.Fatalf("RefName: %v", err)
		}
		if _, _, err := store.AuthoredPathsBetween(ctx, repo, cp0.Ref, missingRef); !errors.Is(err, ErrCheckpointNotFound) {
			t.Fatalf("AuthoredPathsBetween(missing ref) err = %v, want ErrCheckpointNotFound", err)
		}
	})

	t.Run("all local commits return unfiltered", func(t *testing.T) {
		t.Parallel()
		repo := initTestRepo(t)
		store := NewStore()
		cp0, err := store.CaptureBaseline(ctx, repo, "all-local-thread")
		if err != nil {
			t.Fatalf("CaptureBaseline: %v", err)
		}
		writeTestFile(t, filepath.Join(repo, "local1.txt"), "one\n")
		runTestGit(t, repo, "add", "local1.txt")
		runTestGit(t, repo, "commit", "-m", "local 1")
		writeTestFile(t, filepath.Join(repo, "local2.txt"), "two\n")
		runTestGit(t, repo, "add", "local2.txt")
		runTestGit(t, repo, "commit", "-m", "local 2")

		cp1, err := store.CaptureTurn(ctx, repo, "all-local-thread", 1)
		if err != nil {
			t.Fatalf("CaptureTurn: %v", err)
		}
		authored, filtered, err := store.AuthoredPathsBetween(ctx, repo, cp0.Ref, cp1.Ref)
		if err != nil || filtered || len(authored) != 0 {
			t.Fatalf("AuthoredPathsBetween(all local) = (%v, %v, %v), want (nil, false, nil)", authored, filtered, err)
		}
	})

	t.Run("zero local commits with upstream only", func(t *testing.T) {
		t.Parallel()
		remote := initTestRepo(t)
		local := filepath.Join(t.TempDir(), "local")
		runTestGit(t, remote, "clone", "--", remote, local)
		runTestGit(t, local, "config", "user.email", "test@example.com")
		runTestGit(t, local, "config", "user.name", "Test")

		store := NewStore()
		cp0, err := store.CaptureBaseline(ctx, local, "zero-local-thread")
		if err != nil {
			t.Fatalf("CaptureBaseline: %v", err)
		}
		writeTestFile(t, filepath.Join(remote, "upstream.txt"), "upstream\n")
		runTestGit(t, remote, "add", "upstream.txt")
		runTestGit(t, remote, "commit", "-m", "upstream commit")
		runTestGit(t, local, "pull", "--ff-only")

		cp1, err := store.CaptureTurn(ctx, local, "zero-local-thread", 1)
		if err != nil {
			t.Fatalf("CaptureTurn: %v", err)
		}
		authored, filtered, err := store.AuthoredPathsBetween(ctx, local, cp0.Ref, cp1.Ref)
		if err != nil || !filtered || len(authored) != 0 {
			t.Fatalf("AuthoredPathsBetween(zero local) = (%v, %v, %v), want ([], true, nil)", authored, filtered, err)
		}
	})

	t.Run("multiple local commits mixed with upstream commits", func(t *testing.T) {
		t.Parallel()
		remote := initTestRepo(t)
		local := filepath.Join(t.TempDir(), "local")
		runTestGit(t, remote, "clone", "--", remote, local)
		runTestGit(t, local, "config", "user.email", "test@example.com")
		runTestGit(t, local, "config", "user.name", "Test")

		store := NewStore()
		cp0, err := store.CaptureBaseline(ctx, local, "mixed-commits-thread")
		if err != nil {
			t.Fatalf("CaptureBaseline: %v", err)
		}
		writeTestFile(t, filepath.Join(remote, "upstream_a.txt"), "up a\n")
		runTestGit(t, remote, "add", "upstream_a.txt")
		runTestGit(t, remote, "commit", "-m", "upstream a")
		writeTestFile(t, filepath.Join(remote, "upstream_b.txt"), "up b\n")
		runTestGit(t, remote, "add", "upstream_b.txt")
		runTestGit(t, remote, "commit", "-m", "upstream b")
		runTestGit(t, local, "pull", "--ff-only")

		for _, name := range []string{"local_a.txt", "local_b.txt", "local_c.txt"} {
			writeTestFile(t, filepath.Join(local, name), name+"\n")
			runTestGit(t, local, "add", name)
			runTestGit(t, local, "commit", "-m", "add "+name)
		}
		writeTestFile(t, filepath.Join(local, "dirty.txt"), "dirty\n")

		cp1, err := store.CaptureTurn(ctx, local, "mixed-commits-thread", 1)
		if err != nil {
			t.Fatalf("CaptureTurn: %v", err)
		}
		authored, filtered, err := store.AuthoredPathsBetween(ctx, local, cp0.Ref, cp1.Ref)
		if err != nil || !filtered {
			t.Fatalf("AuthoredPathsBetween(mixed) = (%v, %v, %v), want filtered=true", authored, filtered, err)
		}
		want := []string{"dirty.txt", "local_a.txt", "local_b.txt", "local_c.txt"}
		if !slices.Equal(authored, want) {
			t.Fatalf("authored = %v, want %v", authored, want)
		}
	})

	t.Run("reflog matched cherry-picked commit pushed to remote", func(t *testing.T) {
		t.Parallel()
		remote := initTestRepo(t)
		local := filepath.Join(t.TempDir(), "local")
		runTestGit(t, remote, "clone", "--", remote, local)
		runTestGit(t, local, "config", "user.email", "test@example.com")
		runTestGit(t, local, "config", "user.name", "Test")

		baseBranch := strings.TrimSpace(runTestGit(t, local, "rev-parse", "--abbrev-ref", "HEAD"))
		runTestGit(t, local, "checkout", "-b", "side")
		writeTestFile(t, filepath.Join(local, "picked.txt"), "cherry-picked\n")
		runTestGit(t, local, "add", "picked.txt")
		runTestGit(t, local, "commit", "-m", "side commit")
		pickedOID := strings.TrimSpace(runTestGit(t, local, "rev-parse", "HEAD"))
		runTestGit(t, local, "checkout", baseBranch)

		store := NewStore()
		cp0, err := store.CaptureBaseline(ctx, local, "reflog-match-thread")
		if err != nil {
			t.Fatalf("CaptureBaseline: %v", err)
		}
		writeTestFile(t, filepath.Join(remote, "upstream.txt"), "upstream\n")
		runTestGit(t, remote, "add", "upstream.txt")
		runTestGit(t, remote, "commit", "-m", "upstream commit")
		runTestGit(t, local, "pull", "--ff-only")
		runTestGit(t, local, "cherry-pick", pickedOID)
		runTestGit(t, local, "push", "origin", "HEAD:refs/heads/pushed-check")

		cp1, err := store.CaptureTurn(ctx, local, "reflog-match-thread", 1)
		if err != nil {
			t.Fatalf("CaptureTurn: %v", err)
		}
		authored, filtered, err := store.AuthoredPathsBetween(ctx, local, cp0.Ref, cp1.Ref)
		if err != nil || !filtered {
			t.Fatalf("AuthoredPathsBetween(reflog cherry-pick) = (%v, %v, %v), want filtered=true", authored, filtered, err)
		}
		if !slices.Equal(authored, []string{"picked.txt"}) {
			t.Fatalf("authored = %v, want [picked.txt]", authored)
		}
	})
}

func TestResolveScheduledBaseBranchFailsClosedOnCorruptGitConfig(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)
	writeTestFile(t, filepath.Join(repo, ".git", "config"), "[broken\n")

	if isGit, err := IsGitRepo(ctx, repo); err == nil || isGit {
		t.Fatalf("IsGitRepo on corrupt .git/config = (%v, %v), want error", isGit, err)
	}
	if _, _, isGit, err := ResolveScheduledBaseBranch(ctx, repo); err == nil || isGit {
		t.Fatalf("ResolveScheduledBaseBranch on corrupt .git/config = (isGit=%v, err=%v), want error", isGit, err)
	}

	emptyRepo := t.TempDir()
	runTestGit(t, emptyRepo, "init", "-b", "main")
	if _, _, isGit, err := ResolveScheduledBaseBranch(ctx, emptyRepo); err == nil || !isGit || !strings.Contains(err.Error(), "no commits") {
		t.Fatalf("ResolveScheduledBaseBranch on unborn repo = (isGit=%v, err=%v), want no-commits error", isGit, err)
	}

	tagConflictRepo := initTestRepo(t)
	runTestGit(t, tagConflictRepo, "branch", "-m", "develop")
	oldCommit := strings.TrimSpace(runTestGit(t, tagConflictRepo, "rev-parse", "HEAD"))
	runTestGit(t, tagConflictRepo, "tag", "develop", oldCommit)
	writeTestFile(t, filepath.Join(tagConflictRepo, "new.txt"), "new\n")
	runTestGit(t, tagConflictRepo, "add", "new.txt")
	runTestGit(t, tagConflictRepo, "commit", "-m", "advance branch")
	newCommit := strings.TrimSpace(runTestGit(t, tagConflictRepo, "rev-parse", "HEAD"))

	baseRef, hasRemote, isGit, err := ResolveScheduledBaseBranch(ctx, tagConflictRepo)
	if err != nil || !isGit || hasRemote || baseRef != "refs/heads/develop" {
		t.Fatalf("ResolveScheduledBaseBranch with conflicting develop tag = (%q, %v, %v, %v), want refs/heads/develop", baseRef, hasRemote, isGit, err)
	}
	wt, err := CreateWorktree(ctx, tagConflictRepo, baseRef, "sched/test", filepath.Join(t.TempDir(), "wt"))
	if err != nil {
		t.Fatalf("CreateWorktree(%s): %v", baseRef, err)
	}
	if wtHead := strings.TrimSpace(runTestGit(t, wt.Path, "rev-parse", "HEAD")); wtHead != newCommit {
		t.Fatalf("worktree started at %s (tag=%s), want branch tip %s", wtHead, oldCommit, newCommit)
	}
}

func TestCommitDiffRejectsShallowBoundaryAndDiffsGenuineRoot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	origin := initTestRepo(t)
	rootSHA := strings.TrimSpace(runTestGit(t, origin, "rev-parse", "HEAD"))
	writeTestFile(t, filepath.Join(origin, "second.txt"), "second commit\n")
	runTestGit(t, origin, "add", "second.txt")
	runTestGit(t, origin, "commit", "-m", "second commit")

	rootDiff, err := CommitDiff(ctx, origin, rootSHA)
	if err != nil {
		t.Fatalf("CommitDiff on genuine root commit: %v", err)
	}
	if len(rootDiff.Files) == 0 {
		t.Fatal("expected root commit diff to include files")
	}

	shallow := filepath.Join(t.TempDir(), "shallow")
	runTestGit(t, t.TempDir(), "clone", "--depth", "1", "file://"+origin, shallow)
	if _, err := CommitDiff(ctx, shallow, "HEAD"); !errors.Is(err, ErrInvalidRef) {
		t.Fatalf("CommitDiff on shallow boundary = %v, want ErrInvalidRef", err)
	}
}

func TestParseDiffTreeForTargetedRestoreThresholdsAndUnsafeCases(t *testing.T) {
	t.Parallel()

	makeEntry := func(srcMode, dstMode, status, path string) []byte {
		return []byte(fmt.Sprintf(":%s %s 1111111 2222222 %s\x00%s\x00", srcMode, dstMode, status, path))
	}

	var atLimit bytes.Buffer
	for i := range maxTargetedRestorePaths {
		atLimit.Write(makeEntry("100644", "000000", "D", fmt.Sprintf("gen/file_%04d.txt", i)))
	}
	plan, ok := parseDiffTreeForTargetedRestore(atLimit.Bytes(), nil, maxTargetedRestorePaths)
	if !ok || len(plan.toDelete) != maxTargetedRestorePaths || len(plan.toRestore) != 0 {
		t.Fatalf("at 512 limit = (ok=%v, del=%d, res=%d), want (true, 512, 0)", ok, len(plan.toDelete), len(plan.toRestore))
	}

	var overLimit bytes.Buffer
	overLimit.Write(atLimit.Bytes())
	overLimit.Write(makeEntry("000000", "100644", "A", "gen/extra.txt"))
	if _, ok := parseDiffTreeForTargetedRestore(overLimit.Bytes(), nil, maxTargetedRestorePaths); ok {
		t.Fatal("expected > 512 paths to fall back to full restore")
	}

	var withExcludes bytes.Buffer
	withExcludes.Write(makeEntry("100644", "000000", "D", "keep_excluded/a.txt"))
	withExcludes.Write(makeEntry("100644", "100644", "M", "src/main.go"))
	withExcludes.Write(makeEntry("100644", "000000", "D", "added.txt"))
	plan, ok = parseDiffTreeForTargetedRestore(withExcludes.Bytes(), []string{"keep_excluded"}, maxTargetedRestorePaths)
	if !ok {
		t.Fatal("expected valid plan with excluded path filtered")
	}
	if !slices.Equal(plan.toDelete, []string{"added.txt"}) || !slices.Equal(plan.toRestore, []string{"src/main.go"}) {
		t.Fatalf("plan = %+v, want toDelete=[added.txt] toRestore=[src/main.go]", plan)
	}

	unsafeCases := map[string][]byte{
		"submodule":       makeEntry("160000", "160000", "M", "deps/sub"),
		"type_change":     makeEntry("100644", "120000", "T", "link.txt"),
		"gitignore":       makeEntry("100644", "100644", "M", ".gitignore"),
		"traversal":       makeEntry("100644", "000000", "D", "../escape.txt"),
		"dotgit":          makeEntry("100644", "000000", "D", ".git/config"),
		"prefix_conflict": append(makeEntry("100644", "000000", "D", "dir/child.txt"), makeEntry("000000", "100644", "A", "dir")...),
	}
	for name, raw := range unsafeCases {
		if _, ok := parseDiffTreeForTargetedRestore(raw, nil, maxTargetedRestorePaths); ok {
			t.Errorf("case %s: expected fallback (ok=false), got ok=true", name)
		}
	}
}

func TestTargetedRestoreAndLargeFallbackProduceExactWorkingTree(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("targeted rollback within 512 paths skips full git clean and preserves excludes and index", func(t *testing.T) {
		t.Parallel()
		repo := initTestRepo(t)
		privateDir := filepath.Join(repo, ".private_state")
		store := NewStore(privateDir)

		writeTestFile(t, filepath.Join(repo, "keep.txt"), "baseline keep\n")
		writeTestFile(t, filepath.Join(repo, "delete_me_later.txt"), "will be deleted\n")
		runTestGit(t, repo, "add", "keep.txt", "delete_me_later.txt")
		runTestGit(t, repo, "commit", "-m", "add tracked files")

		writeTestFile(t, filepath.Join(privateDir, "secret.txt"), "private v1\n")
		writeTestFile(t, filepath.Join(repo, "excluded_dir", "note.txt"), "excluded v1\n")
		cp0 := mustCaptureBaseline(t, ctx, store, repo, "targeted-thread", "excluded_dir")

		writeTestFile(t, filepath.Join(repo, "keep.txt"), "modified\n")
		if err := os.Remove(filepath.Join(repo, "delete_me_later.txt")); err != nil {
			t.Fatalf("remove delete_me_later.txt: %v", err)
		}
		writeTestFile(t, filepath.Join(repo, "nested", "new_file.txt"), "new untracked\n")
		writeTestFile(t, filepath.Join(privateDir, "secret.txt"), "private v2\n")
		writeTestFile(t, filepath.Join(repo, "excluded_dir", "note.txt"), "excluded v2\n")
		emptyUntrackedDir := filepath.Join(repo, "empty_untracked_dir")
		if err := os.MkdirAll(emptyUntrackedDir, 0o755); err != nil {
			t.Fatalf("mkdir empty_untracked_dir: %v", err)
		}

		indexBefore, err := os.ReadFile(filepath.Join(repo, ".git", "index"))
		if err != nil {
			t.Fatalf("read .git/index: %v", err)
		}

		if err := store.RestoreRef(ctx, repo, cp0.Ref, WithRestoreExcludePaths("excluded_dir")); err != nil {
			t.Fatalf("RestoreRef targeted: %v", err)
		}

		if got := readTestFile(t, filepath.Join(repo, "keep.txt")); got != "baseline keep\n" {
			t.Fatalf("keep.txt = %q, want baseline keep", got)
		}
		if got := readTestFile(t, filepath.Join(repo, "delete_me_later.txt")); got != "will be deleted\n" {
			t.Fatalf("delete_me_later.txt = %q, want restored", got)
		}
		if _, err := os.Stat(filepath.Join(repo, "nested", "new_file.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected nested/new_file.txt deleted, stat err = %v", err)
		}
		if _, err := os.Stat(filepath.Join(repo, "nested")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected empty parent dir nested pruned, stat err = %v", err)
		}
		if _, err := os.Stat(emptyUntrackedDir); err != nil {
			t.Fatalf("expected targeted restore to skip full git clean -fd (empty_untracked_dir should remain), stat err = %v", err)
		}
		if got := readTestFile(t, filepath.Join(privateDir, "secret.txt")); got != "private v2\n" {
			t.Fatalf("private file mutated = %q, want private v2", got)
		}
		if got := readTestFile(t, filepath.Join(repo, "excluded_dir", "note.txt")); got != "excluded v2\n" {
			t.Fatalf("excluded file mutated = %q, want excluded v2", got)
		}
		indexAfter, err := os.ReadFile(filepath.Join(repo, ".git", "index"))
		if err != nil {
			t.Fatalf("read .git/index after: %v", err)
		}
		if !bytes.Equal(indexBefore, indexAfter) {
			t.Fatal("targeted RestoreRef must not mutate user's .git/index")
		}
	})

	t.Run("rollback exceeding 512 paths falls back cleanly to full-tree restore", func(t *testing.T) {
		t.Parallel()
		repo := initTestRepo(t)
		store := NewStore()

		writeTestFile(t, filepath.Join(repo, "keep.log"), "ignored stays\n")
		cp0 := mustCaptureBaseline(t, ctx, store, repo, "large-thread")

		writeTestFile(t, filepath.Join(repo, "README.md"), "edited before big refactor\n")
		for i := range maxTargetedRestorePaths + 8 {
			writeTestFile(t, filepath.Join(repo, "bulk", fmt.Sprintf("f_%04d.txt", i)), "generated\n")
		}

		if err := store.RestoreRef(ctx, repo, cp0.Ref); err != nil {
			t.Fatalf("RestoreRef >512 fallback: %v", err)
		}
		if got := readTestFile(t, filepath.Join(repo, "README.md")); got != "hello\nline2\n" {
			t.Fatalf("README.md = %q, want baseline", got)
		}
		if _, err := os.Stat(filepath.Join(repo, "bulk")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected bulk directory cleaned by fallback restore, stat err = %v", err)
		}
		if got := readTestFile(t, filepath.Join(repo, "keep.log")); got != "ignored stays\n" {
			t.Fatalf("ignored keep.log = %q, want preserved", got)
		}
	})

	t.Run("file replaced by directory falls back cleanly to full-tree restore", func(t *testing.T) {
		t.Parallel()
		repo := initTestRepo(t)
		store := NewStore()

		writeTestFile(t, filepath.Join(repo, "entry"), "regular file\n")
		runTestGit(t, repo, "add", "entry")
		runTestGit(t, repo, "commit", "-m", "add entry")
		cp0 := mustCaptureBaseline(t, ctx, store, repo, "type-conflict-thread")

		if err := os.Remove(filepath.Join(repo, "entry")); err != nil {
			t.Fatalf("remove entry: %v", err)
		}
		writeTestFile(t, filepath.Join(repo, "entry", "nested.txt"), "now a directory\n")

		if err := store.RestoreRef(ctx, repo, cp0.Ref); err != nil {
			t.Fatalf("RestoreRef type conflict fallback: %v", err)
		}
		if got := readTestFile(t, filepath.Join(repo, "entry")); got != "regular file\n" {
			t.Fatalf("entry = %q, want regular file", got)
		}
	})
}

func TestReadDiffFileContentsAcrossSourcesAndGuardrails(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)
	store := NewStore()

	writeTestFile(t, filepath.Join(repo, "app.go"), "package main\n\nfunc main() {}\n")
	writeTestFile(t, filepath.Join(repo, "img.bin"), "abc\x00def")
	runTestGit(t, repo, "add", "app.go", "img.bin")
	runTestGit(t, repo, "commit", "-m", "add app and bin")
	headSHA := strings.TrimSpace(runTestGit(t, repo, "rev-parse", "HEAD"))

	cp0 := mustCaptureBaseline(t, ctx, store, repo, "diff-content-thread")
	writeTestFile(t, filepath.Join(repo, "app.go"), "package main\n\nfunc main() { println(1) }\n")
	cp1 := mustCaptureTurn(t, ctx, store, repo, "diff-content-thread", 1)

	writeTestFile(t, filepath.Join(repo, "app.go"), "package main\r\n\r\nfunc main() { println(2) }\r\n")

	fromHead, err := ReadDiffFileContents(ctx, repo, headSHA, "app.go")
	if err != nil {
		t.Fatalf("ReadDiffFileContents(HEAD): %v", err)
	}
	if !slices.Equal(fromHead.Lines, []string{"package main", "", "func main() {}"}) {
		t.Fatalf("HEAD lines = %q", fromHead.Lines)
	}

	fromCP, err := ReadDiffFileContents(ctx, repo, cp1.CommitOID, "app.go")
	if err != nil {
		t.Fatalf("ReadDiffFileContents(cp1): %v", err)
	}
	if !slices.Equal(fromCP.Lines, []string{"package main", "", "func main() { println(1) }"}) {
		t.Fatalf("cp1 lines = %q", fromCP.Lines)
	}
	_ = cp0

	fromWorking, err := ReadDiffFileContents(ctx, repo, "WORKING", "app.go")
	if err != nil {
		t.Fatalf("ReadDiffFileContents(WORKING): %v", err)
	}
	if !slices.Equal(fromWorking.Lines, []string{"package main", "", "func main() { println(2) }"}) {
		t.Fatalf("WORKING lines = %q", fromWorking.Lines)
	}

	binWorking, err := ReadDiffFileContents(ctx, repo, "WORKING", "img.bin")
	if err != nil || !binWorking.Binary || len(binWorking.Lines) != 0 {
		t.Fatalf("binary WORKING = (%+v, %v), want Binary=true", binWorking, err)
	}
	binCommit, err := ReadDiffFileContents(ctx, repo, headSHA, "img.bin")
	if err != nil || !binCommit.Binary || len(binCommit.Lines) != 0 {
		t.Fatalf("binary commit = (%+v, %v), want Binary=true", binCommit, err)
	}

	largePath := filepath.Join(repo, "large.txt")
	if err := os.WriteFile(largePath, bytes.Repeat([]byte("a"), DefaultMaxDiffFileBytes+16), 0o644); err != nil {
		t.Fatalf("write large.txt: %v", err)
	}
	largeRes, err := ReadDiffFileContents(ctx, repo, "WORKING", "large.txt")
	if err != nil || !largeRes.Truncated || len(largeRes.Lines) != 0 {
		t.Fatalf("large WORKING = (%+v, %v), want Truncated=true", largeRes, err)
	}

	if _, err := ReadDiffFileContents(ctx, repo, "WORKING", "../escape.txt"); err == nil {
		t.Fatal("expected path traversal error")
	}
}

func TestReadDiffFileContentsDecodesUTF16WithBOM(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)

	le := []byte{0xff, 0xfe, 'h', 0, 0xe9, 0, '\r', 0, '\n', 0, 0x3d, 0xd8, 0x00, 0xde, '\n', 0}
	be := []byte{0xfe, 0xff, 0, 'h', 0, 0xe9, 0, '\n', 0xd8, 0x3d, 0xde, 0x00, 0, '\n'}
	bomBinary := []byte{0xff, 0xfe, 'a', 0, 0, 0, 'b', 0}
	files := map[string][]byte{"le.txt": le, "be.txt": be, "bom.bin": bomBinary}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(repo, name), data, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	runTestGit(t, repo, "add", ".")
	runTestGit(t, repo, "commit", "-m", "utf16 files")
	headSHA := strings.TrimSpace(runTestGit(t, repo, "rev-parse", "HEAD"))

	want := []string{"hé", "😀"}
	for _, ref := range []string{"WORKING", headSHA} {
		for _, name := range []string{"le.txt", "be.txt"} {
			got, err := ReadDiffFileContents(ctx, repo, ref, name)
			if err != nil || got.Binary || !slices.Equal(got.Lines, want) {
				t.Fatalf("%s at %s = (%+v, %v), want lines %q", name, ref, got, err, want)
			}
		}
		bin, err := ReadDiffFileContents(ctx, repo, ref, "bom.bin")
		if err != nil || !bin.Binary || len(bin.Lines) != 0 {
			t.Fatalf("bom.bin at %s = (%+v, %v), want Binary=true", ref, bin, err)
		}
	}
}

func TestUncommittedDiffShowsEditedUTF16FileAsText(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)
	utf16LE := func(s string) []byte {
		out := []byte{0xff, 0xfe}
		for _, r := range s {
			out = append(out, byte(r), byte(r>>8))
		}
		return out
	}
	path := filepath.Join(repo, "notes.txt")
	if err := os.WriteFile(path, utf16LE("one\ntwo\nthree\n"), 0o644); err != nil {
		t.Fatalf("write notes.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "blob.bin"), []byte{0x00, 0x01}, 0o644); err != nil {
		t.Fatalf("write blob.bin: %v", err)
	}
	runTestGit(t, repo, "add", ".")
	runTestGit(t, repo, "commit", "-m", "utf16 notes")
	if err := os.WriteFile(path, utf16LE("one\nTWO é\nthree\n"), 0o644); err != nil {
		t.Fatalf("edit notes.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "blob.bin"), []byte{0x00, 0x02}, 0o644); err != nil {
		t.Fatalf("edit blob.bin: %v", err)
	}

	diff, err := UncommittedDiff(ctx, repo)
	if err != nil {
		t.Fatalf("UncommittedDiff: %v", err)
	}
	byPath := map[string]FileDiffStat{}
	for _, f := range diff.Files {
		byPath[f.Path] = f
	}
	if st := byPath["notes.txt"]; st.Binary || st.Insertions != 1 || st.Deletions != 1 {
		t.Fatalf("notes.txt stat = %+v, want text with +1 -1", st)
	}
	if st := byPath["blob.bin"]; !st.Binary {
		t.Fatalf("blob.bin stat = %+v, want Binary=true", st)
	}
	if !strings.Contains(diff.Patch, "--- a/notes.txt\n+++ b/notes.txt\n@@ -1,3 +1,3 @@\n one\n-two\n+TWO é\n three\n") {
		t.Fatalf("patch lacks decoded UTF-16 hunk:\n%s", diff.Patch)
	}
	if strings.Contains(diff.Patch, "Binary files a/notes.txt") || !strings.Contains(diff.Patch, "Binary files a/blob.bin and b/blob.bin differ") {
		t.Fatalf("unexpected binary sections:\n%s", diff.Patch)
	}
}

func TestRedoSnapshotSingleAndMultiRepoLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewStore()

	repo := initTestRepo(t)
	cp0 := mustCaptureBaseline(t, ctx, store, repo, "redo-single")
	writeTestFile(t, filepath.Join(repo, "README.md"), "turn 1 edit\n")
	writeTestFile(t, filepath.Join(repo, "extra.txt"), "untracked before rollback\n")
	mustCaptureTurn(t, ctx, store, repo, "redo-single", 1)

	redoSnap, err := store.CaptureRedo(ctx, repo, "redo-single")
	if err != nil {
		t.Fatalf("CaptureRedo: %v", err)
	}
	wantRedoRef, err := RedoRefName("redo-single")
	if err != nil || redoSnap.Ref != wantRedoRef {
		t.Fatalf("CaptureRedo ref = %q, want %q (err=%v)", redoSnap.Ref, wantRedoRef, err)
	}

	if err := store.RestoreRef(ctx, repo, cp0.Ref); err != nil {
		t.Fatalf("RestoreRef(cp0): %v", err)
	}
	if got := readTestFile(t, filepath.Join(repo, "README.md")); got != "hello\nline2\n" {
		t.Fatalf("README.md after rollback = %q, want baseline", got)
	}
	if _, err := os.Stat(filepath.Join(repo, "extra.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected extra.txt removed on rollback, stat err=%v", err)
	}

	if err := store.RestoreRef(ctx, repo, redoSnap.Ref); err != nil {
		t.Fatalf("RestoreRef(redo): %v", err)
	}
	if got := readTestFile(t, filepath.Join(repo, "README.md")); got != "turn 1 edit\n" {
		t.Fatalf("README.md after redo = %q, want turn 1 edit", got)
	}
	if got := readTestFile(t, filepath.Join(repo, "extra.txt")); got != "untracked before rollback\n" {
		t.Fatalf("extra.txt after redo = %q, want untracked before rollback", got)
	}

	if err := store.DeleteRedoRef(ctx, repo, "redo-single"); err != nil {
		t.Fatalf("DeleteRedoRef: %v", err)
	}
	if has, err := store.HasRef(ctx, repo, redoSnap.Ref); err != nil || has {
		t.Fatalf("expected redo ref deleted, has=%v err=%v", has, err)
	}

	if _, err := store.CaptureRedo(ctx, repo, "redo-single"); err != nil {
		t.Fatalf("second CaptureRedo: %v", err)
	}
	if _, err := store.DeleteThreadRefs(ctx, repo, "redo-single"); err != nil {
		t.Fatalf("DeleteThreadRefs: %v", err)
	}
	if has, err := store.HasRef(ctx, repo, redoSnap.Ref); err != nil || has {
		t.Fatalf("expected DeleteThreadRefs to delete redo ref, has=%v err=%v", has, err)
	}

	repoA := initTestRepo(t)
	repoB := initTestRepo(t)
	repos := []RepoTarget{{Name: "a", Dir: repoA}, {Name: "b", Dir: repoB}}
	multi0, err := store.CaptureMulti(ctx, repos, "redo-multi", 0, "", false)
	if err != nil {
		t.Fatalf("CaptureMulti(0): %v", err)
	}
	writeTestFile(t, filepath.Join(repoA, "README.md"), "repoA edited\n")
	writeTestFile(t, filepath.Join(repoB, "README.md"), "repoB edited\n")
	multiRedo, err := store.CaptureRedoMulti(ctx, repos, "redo-multi")
	if err != nil {
		t.Fatalf("CaptureRedoMulti: %v", err)
	}
	if err := store.RestoreRefMulti(ctx, repos, multi0["a"].Ref); err != nil {
		t.Fatalf("RestoreRefMulti(0): %v", err)
	}
	if err := store.RestoreRefMulti(ctx, repos, multiRedo["a"].Ref); err != nil {
		t.Fatalf("RestoreRefMulti(redo): %v", err)
	}
	if got := readTestFile(t, filepath.Join(repoA, "README.md")); got != "repoA edited\n" {
		t.Fatalf("repoA README.md after multi redo = %q", got)
	}
	if got := readTestFile(t, filepath.Join(repoB, "README.md")); got != "repoB edited\n" {
		t.Fatalf("repoB README.md after multi redo = %q", got)
	}
	if err := store.DeleteRedoRefMulti(ctx, repos, "redo-multi"); err != nil {
		t.Fatalf("DeleteRedoRefMulti: %v", err)
	}
	for _, r := range repos {
		if has, err := store.HasRef(ctx, r.Dir, multiRedo[r.Name].Ref); err != nil || has {
			t.Fatalf("expected multi redo ref deleted in %s, has=%v err=%v", r.Name, has, err)
		}
	}
}

func BenchmarkInspectWorkspaceGitDirty(b *testing.B) {
	ctx := context.Background()
	repo := b.TempDir()
	runBenchGit := func(args ...string) {
		b.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = buildGitEnv(map[string]string{
			"GIT_AUTHOR_NAME":     "Bench User",
			"GIT_AUTHOR_EMAIL":    "bench@example.com",
			"GIT_COMMITTER_NAME":  "Bench User",
			"GIT_COMMITTER_EMAIL": "bench@example.com",
		})
		if out, err := cmd.CombinedOutput(); err != nil {
			b.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, string(out))
		}
	}
	runBenchGit("init", "-b", "main")
	runBenchGit("config", "user.name", "Bench User")
	runBenchGit("config", "user.email", "bench@example.com")

	for i := range 300 {
		dir := filepath.Join(repo, fmt.Sprintf("pkg%02d", i%10))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatalf("mkdir %s: %v", dir, err)
		}
		path := filepath.Join(dir, fmt.Sprintf("file_%03d.txt", i))
		content := fmt.Sprintf("line 1 of %d\nline 2 of %d\nline 3 of %d\n", i, i, i)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			b.Fatalf("write %s: %v", path, err)
		}
	}
	runBenchGit("add", ".")
	runBenchGit("commit", "-m", "initial 300 files")

	if err := os.WriteFile(filepath.Join(repo, "pkg00", "file_000.txt"), []byte("line 1 of 0\nchanged\nline 3 of 0\n"), 0o644); err != nil {
		b.Fatalf("modify tracked file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "pkg01", "file_001.txt"), []byte("line 1 of 1\nstaged\nline 3 of 1\n"), 0o644); err != nil {
		b.Fatalf("modify staged file: %v", err)
	}
	runBenchGit("add", filepath.Join("pkg01", "file_001.txt"))
	if err := os.WriteFile(filepath.Join(repo, "untracked_bench.txt"), []byte("new line 1\nnew line 2\n"), 0o644); err != nil {
		b.Fatalf("write untracked file: %v", err)
	}

	b.ResetTimer()
	for b.Loop() {
		st, err := InspectWorkspaceGit(ctx, repo)
		if err != nil {
			b.Fatalf("InspectWorkspaceGit: %v", err)
		}
		if st.UncommittedFiles != 3 || st.Additions != 4 || st.Deletions != 2 {
			b.Fatalf("unexpected status: %+v", st)
		}
	}
}

func TestCurrentBranchDirectMetadataWithoutGit(t *testing.T) {
	ctx := context.Background()

	looseRepo := initTestRepo(t)
	runTestGit(t, looseRepo, "checkout", "-b", "feat/direct-read")

	packedRepo := initTestRepo(t)
	runTestGit(t, packedRepo, "pack-refs", "--all", "--prune")
	if _, err := os.Stat(filepath.Join(packedRepo, ".git", "refs", "heads", "main")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected loose ref to be pruned after pack-refs, stat err = %v", err)
	}

	unbornRepo := t.TempDir()
	runTestGit(t, unbornRepo, "init", "-b", "trunk")

	wtBase := initTestRepo(t)
	wtPath := filepath.Join(t.TempDir(), "linked-wt")
	runTestGit(t, wtBase, "worktree", "add", "-b", "wt/direct", wtPath)

	detachedRepo := initTestRepo(t)
	runTestGit(t, detachedRepo, "checkout", "--detach", "HEAD")

	nonGit := t.TempDir()

	t.Setenv("PATH", t.TempDir())

	if got, err := CurrentBranch(ctx, looseRepo); err != nil || got != "feat/direct-read" {
		t.Fatalf("loose CurrentBranch = (%q, %v), want (\"feat/direct-read\", nil)", got, err)
	}
	if got, err := CurrentBranch(ctx, packedRepo); err != nil || got != "main" {
		t.Fatalf("packed CurrentBranch = (%q, %v), want (\"main\", nil)", got, err)
	}
	if got, err := CurrentBranch(ctx, unbornRepo); err != nil || got != "trunk" {
		t.Fatalf("unborn CurrentBranch = (%q, %v), want (\"trunk\", nil)", got, err)
	}
	if got, err := CurrentBranch(ctx, wtPath); err != nil || got != "wt/direct" {
		t.Fatalf("worktree CurrentBranch = (%q, %v), want (\"wt/direct\", nil)", got, err)
	}
	if got, err := CurrentBranch(ctx, detachedRepo); err != nil || got != "" {
		t.Fatalf("detached CurrentBranch = (%q, %v), want (\"\", nil)", got, err)
	}
	if _, err := CurrentBranch(ctx, nonGit); !errors.Is(err, ErrNotGitRepo) {
		t.Fatalf("non-git CurrentBranch err = %v, want ErrNotGitRepo", err)
	}

	meta, err := ResolveRepoMetadataDirs(ctx, wtPath)
	if err != nil {
		t.Fatalf("ResolveRepoMetadataDirs without git: %v", err)
	}
	if !meta.IsWorktree || meta.GitDir == meta.CommonDir {
		t.Fatalf("expected worktree metadata dirs without git, got %+v", meta)
	}
	mainRoot, err := MainRepoRoot(ctx, wtPath)
	if err != nil {
		t.Fatalf("MainRepoRoot without git: %v", err)
	}
	if mainRoot != wtBase {
		t.Fatalf("MainRepoRoot = %q, want %q", mainRoot, wtBase)
	}
}

func TestCurrentBranchReftableFallback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	dir := t.TempDir()
	cmd := exec.Command("git", "init", "--ref-format=reftable", "-b", "main")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("git does not support --ref-format=reftable: %v (%s)", err, string(out))
	}
	writeTestFile(t, filepath.Join(dir, "README.md"), "reftable\n")
	runTestGit(t, dir, "add", "README.md")
	runTestGit(t, dir, "commit", "-m", "initial")

	if _, err := os.Stat(filepath.Join(dir, ".git", "reftable", "tables.list")); err != nil {
		t.Fatalf("expected reftable tables.list to exist: %v", err)
	}

	if got, err := CurrentBranch(ctx, dir); err != nil || got != "main" {
		t.Fatalf("reftable CurrentBranch = (%q, %v), want (\"main\", nil)", got, err)
	}
	runTestGit(t, dir, "checkout", "-b", "feat/reftable")
	if got, err := CurrentBranch(ctx, dir); err != nil || got != "feat/reftable" {
		t.Fatalf("reftable switched CurrentBranch = (%q, %v), want (\"feat/reftable\", nil)", got, err)
	}
	status, err := InspectWorkspaceGit(ctx, dir)
	if err != nil {
		t.Fatalf("InspectWorkspaceGit on reftable repo: %v", err)
	}
	if status.Branch != "feat/reftable" || status.BaseBranch != "main" {
		t.Fatalf("unexpected reftable workspace status: %+v", status)
	}
	runTestGit(t, dir, "checkout", "--detach", "HEAD")
	if got, err := CurrentBranch(ctx, dir); err != nil || got != "" {
		t.Fatalf("reftable detached CurrentBranch = (%q, %v), want (\"\", nil)", got, err)
	}
}

func TestRestoreRefWithCurrentRefMatchesUnhintedAndSkipsStaging(t *testing.T) {
	t.Parallel()

	setupFixture := func(t *testing.T, threadID string) (repo string, store *Store, cp0 *Checkpoint, indexBefore []byte) {
		t.Helper()
		ctx := context.Background()
		subRemote := initTestRepo(t)
		repo = initTestRepo(t)
		runTestGit(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", subRemote, "sub")
		writeTestFile(t, filepath.Join(repo, "keep.txt"), "baseline keep\n")
		writeTestFile(t, filepath.Join(repo, "deleted_later.txt"), "restore me\n")
		runTestGit(t, repo, "add", "keep.txt", "deleted_later.txt")
		runTestGit(t, repo, "commit", "-m", "add tracked files and submodule")

		writeTestFile(t, filepath.Join(repo, "sub", "README.md"), "sub baseline\n")
		store = NewStore()
		cp0 = mustCaptureBaseline(t, ctx, store, repo, threadID)

		writeTestFile(t, filepath.Join(repo, "keep.txt"), "modified tracked\n")
		if err := os.Remove(filepath.Join(repo, "deleted_later.txt")); err != nil {
			t.Fatalf("remove deleted_later.txt: %v", err)
		}
		writeTestFile(t, filepath.Join(repo, "nested", "untracked.txt"), "remove on rollback\n")
		writeTestFile(t, filepath.Join(repo, "sub", "README.md"), "sub modified\n")
		writeTestFile(t, filepath.Join(repo, "sub", "sub_untracked.txt"), "sub untracked\n")

		writeTestFile(t, filepath.Join(repo, "README.md"), "staged user edit\n")
		runTestGit(t, repo, "add", "README.md")
		writeTestFile(t, filepath.Join(repo, "README.md"), "unstaged user edit\n")

		var err error
		indexBefore, err = os.ReadFile(filepath.Join(repo, ".git", "index"))
		if err != nil {
			t.Fatalf("read .git/index: %v", err)
		}
		return repo, store, cp0, indexBefore
	}

	recordOps := func(ctx context.Context) (context.Context, func() map[string]int) {
		var mu sync.Mutex
		counts := make(map[string]int)
		obsCtx := withGitOpObserver(ctx, func(op string) {
			mu.Lock()
			counts[op]++
			mu.Unlock()
		})
		return obsCtx, func() map[string]int {
			mu.Lock()
			defer mu.Unlock()
			out := make(map[string]int, len(counts))
			for k, v := range counts {
				out[k] = v
			}
			return out
		}
	}

	repoUnhinted, storeUnhinted, cp0Unhinted, idxBeforeUnhinted := setupFixture(t, "parity-unhinted")
	repoHinted, storeHinted, cp0Hinted, idxBeforeHinted := setupFixture(t, "parity-hinted")

	ctx := context.Background()
	if _, err := storeUnhinted.CaptureRedo(ctx, repoUnhinted, "parity-unhinted"); err != nil {
		t.Fatalf("CaptureRedo unhinted: %v", err)
	}
	unhintedCtx, getUnhintedOps := recordOps(ctx)
	if err := storeUnhinted.RestoreRef(unhintedCtx, repoUnhinted, cp0Unhinted.Ref); err != nil {
		t.Fatalf("RestoreRef unhinted: %v", err)
	}

	redoSnap, err := storeHinted.CaptureRedo(ctx, repoHinted, "parity-hinted")
	if err != nil {
		t.Fatalf("CaptureRedo hinted: %v", err)
	}
	hintedCtx, getHintedOps := recordOps(ctx)
	if err := storeHinted.RestoreRef(hintedCtx, repoHinted, cp0Hinted.Ref, WithRestoreCurrentRef(redoSnap.Ref)); err != nil {
		t.Fatalf("RestoreRef hinted: %v", err)
	}

	unhintedOps := getUnhintedOps()
	if unhintedOps["restore.plan.add"] == 0 || unhintedOps["restore.plan.write-tree"] == 0 {
		t.Fatalf("expected unhinted RestoreRef to stage working tree, ops = %v", unhintedOps)
	}

	hintedOps := getHintedOps()
	for _, forbidden := range []string{"restore.plan.read-tree", "restore.plan.add", "restore.plan.write-tree"} {
		if hintedOps[forbidden] != 0 {
			t.Fatalf("expected zero %s calls with WithRestoreCurrentRef, got %d (ops=%v)", forbidden, hintedOps[forbidden], hintedOps)
		}
	}
	if hintedOps["restore.plan.diff-tree"] != 2 {
		t.Fatalf("expected 2 restore.plan.diff-tree calls (root + submodule), got %d (ops=%v)", hintedOps["restore.plan.diff-tree"], hintedOps)
	}

	for _, rel := range []string{"README.md", "keep.txt", "deleted_later.txt", filepath.Join("sub", "README.md")} {
		want := readTestFile(t, filepath.Join(repoUnhinted, rel))
		got := readTestFile(t, filepath.Join(repoHinted, rel))
		if got != want {
			t.Fatalf("file %s mismatch: hinted=%q unhinted=%q", rel, got, want)
		}
	}
	for _, removed := range []string{filepath.Join("nested", "untracked.txt"), filepath.Join("sub", "sub_untracked.txt")} {
		if _, err := os.Stat(filepath.Join(repoUnhinted, removed)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected unhinted %s deleted, stat err = %v", removed, err)
		}
		if _, err := os.Stat(filepath.Join(repoHinted, removed)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected hinted %s deleted, stat err = %v", removed, err)
		}
	}
	idxAfterUnhinted, err := os.ReadFile(filepath.Join(repoUnhinted, ".git", "index"))
	if err != nil {
		t.Fatalf("read unhinted .git/index: %v", err)
	}
	idxAfterHinted, err := os.ReadFile(filepath.Join(repoHinted, ".git", "index"))
	if err != nil {
		t.Fatalf("read hinted .git/index: %v", err)
	}
	if !bytes.Equal(idxBeforeUnhinted, idxAfterUnhinted) {
		t.Fatal("unhinted RestoreRef mutated .git/index")
	}
	if !bytes.Equal(idxBeforeHinted, idxAfterHinted) {
		t.Fatal("hinted RestoreRef mutated .git/index")
	}

	t.Run("multi-repo forwards WithRestoreCurrentRef and skips staging for every repo", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		store := NewStore()
		repoA := initTestRepo(t)
		repoB := initTestRepo(t)
		repos := []RepoTarget{{Name: "a", Dir: repoA}, {Name: "b", Dir: repoB}}

		multi0, err := store.CaptureMulti(ctx, repos, "multi-hinted", 0, "", false)
		if err != nil {
			t.Fatalf("CaptureMulti: %v", err)
		}
		writeTestFile(t, filepath.Join(repoA, "README.md"), "repoA changed\n")
		writeTestFile(t, filepath.Join(repoA, "extra_a.txt"), "untracked a\n")
		writeTestFile(t, filepath.Join(repoB, "README.md"), "repoB changed\n")
		writeTestFile(t, filepath.Join(repoB, "extra_b.txt"), "untracked b\n")

		multiRedo, err := store.CaptureRedoMulti(ctx, repos, "multi-hinted")
		if err != nil {
			t.Fatalf("CaptureRedoMulti: %v", err)
		}
		obsCtx, getOps := recordOps(ctx)
		if err := store.RestoreRefMulti(obsCtx, repos, multi0["a"].Ref, WithRestoreCurrentRef(multiRedo["a"].Ref)); err != nil {
			t.Fatalf("RestoreRefMulti hinted: %v", err)
		}
		ops := getOps()
		for _, forbidden := range []string{"restore.plan.read-tree", "restore.plan.add", "restore.plan.write-tree"} {
			if ops[forbidden] != 0 {
				t.Fatalf("expected zero %s calls in multi-repo hinted restore, got %d (ops=%v)", forbidden, ops[forbidden], ops)
			}
		}
		if ops["restore.plan.diff-tree"] != 2 {
			t.Fatalf("expected 2 restore.plan.diff-tree calls across repos, got %d (ops=%v)", ops["restore.plan.diff-tree"], ops)
		}
		if got := readTestFile(t, filepath.Join(repoA, "README.md")); got != "hello\nline2\n" {
			t.Fatalf("repoA README.md = %q, want baseline", got)
		}
		if got := readTestFile(t, filepath.Join(repoB, "README.md")); got != "hello\nline2\n" {
			t.Fatalf("repoB README.md = %q, want baseline", got)
		}
		if _, err := os.Stat(filepath.Join(repoA, "extra_a.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected repoA extra_a.txt removed, stat err = %v", err)
		}
		if _, err := os.Stat(filepath.Join(repoB, "extra_b.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected repoB extra_b.txt removed, stat err = %v", err)
		}
	})
}

func TestRestoreRefWithCurrentRefFallbacksAndValidation(t *testing.T) {
	t.Parallel()

	t.Run("invalid currentRef rejected by RestoreRef and RestoreRefMulti", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		repo := initTestRepo(t)
		store := NewStore()
		cp0 := mustCaptureBaseline(t, ctx, store, repo, "invalid-current-ref")

		if err := store.RestoreRef(ctx, repo, cp0.Ref, WithRestoreCurrentRef("-bad-ref")); !errors.Is(err, ErrInvalidRef) {
			t.Fatalf("RestoreRef invalid currentRef err = %v, want ErrInvalidRef", err)
		}
		repos := []RepoTarget{{Name: "main", Dir: repo}}
		if err := store.RestoreRefMulti(ctx, repos, cp0.Ref, WithRestoreCurrentRef("-bad-ref")); !errors.Is(err, ErrInvalidRef) {
			t.Fatalf("RestoreRefMulti invalid currentRef err = %v, want ErrInvalidRef", err)
		}
	})

	t.Run("unresolvable currentRef falls back to staging without error", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		repo := initTestRepo(t)
		store := NewStore()
		cp0 := mustCaptureBaseline(t, ctx, store, repo, "missing-current-ref")

		writeTestFile(t, filepath.Join(repo, "README.md"), "edited\n")
		writeTestFile(t, filepath.Join(repo, "temp.txt"), "untracked\n")

		var mu sync.Mutex
		ops := make(map[string]int)
		obsCtx := withGitOpObserver(ctx, func(op string) {
			mu.Lock()
			ops[op]++
			mu.Unlock()
		})
		if err := store.RestoreRef(obsCtx, repo, cp0.Ref, WithRestoreCurrentRef("refs/xocode/checkpoints/does-not-exist/redo")); err != nil {
			t.Fatalf("RestoreRef with missing currentRef: %v", err)
		}
		if ops["restore.plan.add"] == 0 || ops["restore.plan.write-tree"] == 0 {
			t.Fatalf("expected fallback to staging when currentRef is missing, ops = %v", ops)
		}
		if got := readTestFile(t, filepath.Join(repo, "README.md")); got != "hello\nline2\n" {
			t.Fatalf("README.md = %q, want baseline", got)
		}
		if _, err := os.Stat(filepath.Join(repo, "temp.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected temp.txt deleted, stat err = %v", err)
		}
	})

	t.Run("sparse checkout falls back safely when currentRef is provided", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		repo := initTestRepo(t)
		writeTestFile(t, filepath.Join(repo, "in", "a.txt"), "in v1\n")
		writeTestFile(t, filepath.Join(repo, "out", "b.txt"), "out v1\n")
		runTestGit(t, repo, "add", ".")
		runTestGit(t, repo, "commit", "-m", "add in and out")

		store := NewStore()
		cp0 := mustCaptureBaseline(t, ctx, store, repo, "sparse-current-ref")
		runTestGit(t, repo, "sparse-checkout", "set", "--cone", "in")
		writeTestFile(t, filepath.Join(repo, "in", "a.txt"), "in v2\n")
		redo, err := store.CaptureRedo(ctx, repo, "sparse-current-ref")
		if err != nil {
			t.Fatalf("CaptureRedo sparse: %v", err)
		}
		if err := store.RestoreRef(ctx, repo, cp0.Ref, WithRestoreCurrentRef(redo.Ref)); err != nil {
			t.Fatalf("RestoreRef sparse with currentRef: %v", err)
		}
		if got := readTestFile(t, filepath.Join(repo, "in", "a.txt")); got != "in v1\n" {
			t.Fatalf("in/a.txt = %q, want in v1", got)
		}
		if _, err := os.Stat(filepath.Join(repo, "out", "b.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("sparse-excluded out/b.txt materialized on restore, stat err = %v", err)
		}
	})

	t.Run("caller excludePaths falls back to staging when currentRef is provided", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		repo := initTestRepo(t)
		store := NewStore()
		writeTestFile(t, filepath.Join(repo, "excluded_dir", "keep.txt"), "v1\n")
		cp0 := mustCaptureBaseline(t, ctx, store, repo, "exclude-current-ref", "excluded_dir")

		writeTestFile(t, filepath.Join(repo, "README.md"), "edited\n")
		writeTestFile(t, filepath.Join(repo, "excluded_dir", "keep.txt"), "v2\n")
		redo, err := store.CaptureRedo(ctx, repo, "exclude-current-ref")
		if err != nil {
			t.Fatalf("CaptureRedo: %v", err)
		}

		var mu sync.Mutex
		ops := make(map[string]int)
		obsCtx := withGitOpObserver(ctx, func(op string) {
			mu.Lock()
			ops[op]++
			mu.Unlock()
		})
		if err := store.RestoreRef(obsCtx, repo, cp0.Ref, WithRestoreCurrentRef(redo.Ref), WithRestoreExcludePaths("excluded_dir")); err != nil {
			t.Fatalf("RestoreRef with excludes and currentRef: %v", err)
		}
		if ops["restore.plan.add"] == 0 {
			t.Fatalf("expected fallback to staging when caller excludePaths is non-empty, ops = %v", ops)
		}
		if got := readTestFile(t, filepath.Join(repo, "README.md")); got != "hello\nline2\n" {
			t.Fatalf("README.md = %q, want baseline", got)
		}
		if got := readTestFile(t, filepath.Join(repo, "excluded_dir", "keep.txt")); got != "v2\n" {
			t.Fatalf("excluded_dir/keep.txt = %q, want v2", got)
		}
	})
}

func initLargeBenchRepo(b *testing.B, fileCount int) string {
	b.Helper()
	repo := b.TempDir()
	runBenchGit := func(args ...string) {
		b.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = buildGitEnv(map[string]string{
			"GIT_AUTHOR_NAME":     "Bench User",
			"GIT_AUTHOR_EMAIL":    "bench@example.com",
			"GIT_COMMITTER_NAME":  "Bench User",
			"GIT_COMMITTER_EMAIL": "bench@example.com",
		})
		if out, err := cmd.CombinedOutput(); err != nil {
			b.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, string(out))
		}
	}
	runBenchGit("init", "-b", "main")
	runBenchGit("config", "user.name", "Bench User")
	runBenchGit("config", "user.email", "bench@example.com")
	runBenchGit("config", "gc.auto", "0")
	runBenchGit("config", "maintenance.auto", "false")

	for i := range fileCount {
		dir := filepath.Join(repo, fmt.Sprintf("pkg%02d", i%50))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatalf("mkdir %s: %v", dir, err)
		}
		path := filepath.Join(dir, fmt.Sprintf("file_%05d.txt", i))
		content := fmt.Sprintf("file %d baseline content\n", i)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			b.Fatalf("write %s: %v", path, err)
		}
	}
	runBenchGit("add", ".")
	runBenchGit("commit", "-m", fmt.Sprintf("initial %d files", fileCount))
	canon, err := CanonicalizePath(repo)
	if err != nil {
		b.Fatalf("canonicalize bench repo: %v", err)
	}
	return canon
}

func BenchmarkRollbackSingleRepo5000Files(b *testing.B) {
	ctx := context.Background()
	repo := initLargeBenchRepo(b, 5000)
	store := NewStore()
	cp0, err := store.CaptureBaseline(ctx, repo, "bench-single")
	if err != nil {
		b.Fatalf("CaptureBaseline: %v", err)
	}
	targetFile := filepath.Join(repo, "pkg00", "file_00000.txt")
	untrackedFile := filepath.Join(repo, "bench_untracked.txt")

	for _, tc := range []struct {
		name     string
		passHint bool
	}{
		{name: "unhinted", passHint: false},
		{name: "with_current_ref", passHint: true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				if err := os.WriteFile(targetFile, []byte(fmt.Sprintf("edited iter %d\n", i)), 0o644); err != nil {
					b.Fatalf("write targetFile: %v", err)
				}
				if err := os.WriteFile(untrackedFile, []byte("temp\n"), 0o644); err != nil {
					b.Fatalf("write untrackedFile: %v", err)
				}
				b.StartTimer()

				redo, err := store.CaptureRedo(ctx, repo, "bench-single")
				if err != nil {
					b.Fatalf("CaptureRedo: %v", err)
				}
				var opts []RestoreOption
				if tc.passHint {
					opts = append(opts, WithRestoreCurrentRef(redo.Ref))
				}
				if err := store.RestoreRef(ctx, repo, cp0.Ref, opts...); err != nil {
					b.Fatalf("RestoreRef: %v", err)
				}
			}
		})
	}
}

func BenchmarkRollbackMultiRepo5000Files(b *testing.B) {
	ctx := context.Background()
	repoA := initLargeBenchRepo(b, 2500)
	repoB := initLargeBenchRepo(b, 2500)
	repos := []RepoTarget{{Name: "a", Dir: repoA}, {Name: "b", Dir: repoB}}
	store := NewStore()
	multi0, err := store.CaptureMulti(ctx, repos, "bench-multi", 0, "", false)
	if err != nil {
		b.Fatalf("CaptureMulti: %v", err)
	}
	fileA := filepath.Join(repoA, "pkg00", "file_00000.txt")
	fileB := filepath.Join(repoB, "pkg00", "file_00000.txt")

	for _, tc := range []struct {
		name     string
		passHint bool
	}{
		{name: "unhinted", passHint: false},
		{name: "with_current_ref", passHint: true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				if err := os.WriteFile(fileA, []byte(fmt.Sprintf("edited A %d\n", i)), 0o644); err != nil {
					b.Fatalf("write fileA: %v", err)
				}
				if err := os.WriteFile(fileB, []byte(fmt.Sprintf("edited B %d\n", i)), 0o644); err != nil {
					b.Fatalf("write fileB: %v", err)
				}
				b.StartTimer()

				redo, err := store.CaptureRedoMulti(ctx, repos, "bench-multi")
				if err != nil {
					b.Fatalf("CaptureRedoMulti: %v", err)
				}
				var opts []RestoreOption
				if tc.passHint {
					opts = append(opts, WithRestoreCurrentRef(redo["a"].Ref))
				}
				if err := store.RestoreRefMulti(ctx, repos, multi0["a"].Ref, opts...); err != nil {
					b.Fatalf("RestoreRefMulti: %v", err)
				}
			}
		})
	}
}
