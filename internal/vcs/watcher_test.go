package vcs

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
)

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
}

func initTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGit(t, dir, "add", "README.md")
	runGit(t, dir, "commit", "-m", "initial")
	canonical, err := checkpoint.CanonicalizePath(dir)
	if err != nil {
		t.Fatalf("canonicalize: %v", err)
	}
	return canonical
}

func waitForUpdate(t *testing.T, ch <-chan Update, timeout time.Duration, match func(Update) bool) Update {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		select {
		case upd, ok := <-ch:
			if !ok {
				t.Fatalf("update channel closed before matching update arrived")
			}
			if match(upd) {
				return upd
			}
		case <-deadline.C:
			t.Fatalf("timed out after %v waiting for matching VCS update", timeout)
		}
	}
}

func TestWatcherEmitsOnStageCommitAndBranchSwitch(t *testing.T) {
	repo := initTestRepo(t)
	w := NewWatcher(WithDebounce(50 * time.Millisecond))
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer w.Close()

	if err := w.Watch(context.Background(), repo); err != nil {
		t.Fatalf("Watch: %v", err)
	}

	updates, unsub := w.Subscribe()
	defer unsub()

	if err := os.WriteFile(filepath.Join(repo, "app.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatalf("write app.txt: %v", err)
	}
	runGit(t, repo, "add", "app.txt")

	staged := waitForUpdate(t, updates, 2*time.Second, func(u Update) bool {
		return u.Workdir == repo && u.Status.UncommittedFiles == 1 && u.Status.Branch == "main"
	})
	initialHead := staged.Status.HeadCommit

	runGit(t, repo, "commit", "-m", "add app")
	committed := waitForUpdate(t, updates, 2*time.Second, func(u Update) bool {
		return u.Workdir == repo && u.Status.UncommittedFiles == 0 && u.Status.HeadCommit != initialHead
	})
	if committed.Status.HeadCommit == "" {
		t.Fatalf("expected non-empty head commit after commit")
	}

	runGit(t, repo, "checkout", "-b", "feat/live-updates")
	switched := waitForUpdate(t, updates, 2*time.Second, func(u Update) bool {
		return u.Workdir == repo && u.Status.Branch == "feat/live-updates"
	})
	if switched.Status.HeadCommit != committed.Status.HeadCommit {
		t.Fatalf("expected head commit %s on new branch, got %s", committed.Status.HeadCommit, switched.Status.HeadCommit)
	}
}

func TestWatcherLinkedWorktreeBranchSwitch(t *testing.T) {
	repo := initTestRepo(t)
	wtPath := filepath.Join(t.TempDir(), "wt-linked")
	runGit(t, repo, "worktree", "add", "-b", "wt/start", wtPath)
	canonicalWT, err := checkpoint.CanonicalizePath(wtPath)
	if err != nil {
		t.Fatalf("canonicalize worktree: %v", err)
	}

	meta, err := checkpoint.ResolveRepoMetadataDirs(context.Background(), canonicalWT)
	if err != nil {
		t.Fatalf("ResolveRepoMetadataDirs: %v", err)
	}
	if !meta.IsWorktree || meta.GitDir == meta.CommonDir {
		t.Fatalf("expected linked worktree with distinct gitdir and commondir, got %+v", meta)
	}

	w := NewWatcher(WithDebounce(50 * time.Millisecond))
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer w.Close()

	if err := w.Watch(context.Background(), canonicalWT); err != nil {
		t.Fatalf("Watch worktree: %v", err)
	}

	updates, unsub := w.Subscribe()
	defer unsub()

	runGit(t, canonicalWT, "checkout", "-b", "wt/switched")
	upd := waitForUpdate(t, updates, 2*time.Second, func(u Update) bool {
		return u.Workdir == canonicalWT && u.Status.Branch == "wt/switched" && u.Status.IsWorktree
	})
	if upd.Status.RepoRoot != canonicalWT {
		t.Fatalf("expected repoRoot %s, got %s", canonicalWT, upd.Status.RepoRoot)
	}
}

func TestWatcherDeduplicatesUnchangedStatus(t *testing.T) {
	repo := initTestRepo(t)
	var inspectCalls atomic.Int32
	fixed := checkpoint.WorkspaceGitStatus{
		RepoRoot:   repo,
		Branch:     "main",
		HeadCommit: "abc123",
	}
	w := NewWatcher(
		WithDebounce(30*time.Millisecond),
		WithInspectFunc(func(context.Context, string) (checkpoint.WorkspaceGitStatus, error) {
			inspectCalls.Add(1)
			return fixed, nil
		}),
	)
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer w.Close()

	if err := w.Watch(context.Background(), repo); err != nil {
		t.Fatalf("Watch: %v", err)
	}
	updates, unsub := w.Subscribe()
	defer unsub()

	headLock := filepath.Join(repo, ".git", "HEAD.lock")
	if err := os.WriteFile(headLock, []byte("1"), 0o644); err != nil {
		t.Fatalf("write HEAD.lock: %v", err)
	}
	_ = os.Remove(headLock)
	waitForUpdate(t, updates, 2*time.Second, func(u Update) bool {
		return u.Workdir == repo && u.Status == fixed
	})

	if err := os.WriteFile(headLock, []byte("2"), 0o644); err != nil {
		t.Fatalf("write HEAD.lock again: %v", err)
	}
	_ = os.Remove(headLock)

	deadline := time.Now().Add(2 * time.Second)
	for inspectCalls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if inspectCalls.Load() < 2 {
		t.Fatalf("expected second inspection to run, got %d", inspectCalls.Load())
	}

	select {
	case dup := <-updates:
		t.Fatalf("expected duplicate status to be suppressed, got %+v", dup)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestWatcherPausesAndCoalescesDuringRepoMutation(t *testing.T) {
	repo := initTestRepo(t)
	var inspectCalls atomic.Int32
	w := NewWatcher(
		WithDebounce(30*time.Millisecond),
		WithInspectFunc(func(ctx context.Context, dir string) (checkpoint.WorkspaceGitStatus, error) {
			inspectCalls.Add(1)
			return checkpoint.InspectWorkspaceGit(ctx, dir)
		}),
	)
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer w.Close()

	if err := w.Watch(context.Background(), repo); err != nil {
		t.Fatalf("Watch: %v", err)
	}
	updates, unsub := w.Subscribe()
	defer unsub()

	resume := w.Pause(repo)
	if err := os.WriteFile(filepath.Join(repo, "f1.txt"), []byte("1\n"), 0o644); err != nil {
		t.Fatalf("write f1: %v", err)
	}
	runGit(t, repo, "add", "f1.txt")
	if err := os.WriteFile(filepath.Join(repo, "f2.txt"), []byte("2\n"), 0o644); err != nil {
		t.Fatalf("write f2: %v", err)
	}
	runGit(t, repo, "add", "f2.txt")

	time.Sleep(120 * time.Millisecond)
	if got := inspectCalls.Load(); got != 0 {
		t.Fatalf("expected 0 inspections while paused, got %d", got)
	}

	resume()
	upd := waitForUpdate(t, updates, 2*time.Second, func(u Update) bool {
		return u.Workdir == repo && u.Status.UncommittedFiles == 2
	})
	if upd.Status.UncommittedFiles != 2 {
		t.Fatalf("expected 2 uncommitted files after coalesced resume, got %d", upd.Status.UncommittedFiles)
	}
}

func TestWatcherCleanupAndZeroLeakedGoroutines(t *testing.T) {
	repo := initTestRepo(t)
	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	before := runtime.NumGoroutine()

	w := NewWatcher(WithDebounce(30 * time.Millisecond))
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := w.Watch(context.Background(), repo); err != nil {
		t.Fatalf("Watch: %v", err)
	}
	if w.WatchedDirCount() == 0 {
		t.Fatalf("expected watched metadata dirs > 0")
	}

	w.Unwatch(repo)
	if got := w.WatchedDirCount(); got != 0 {
		t.Fatalf("expected 0 watched dirs after Unwatch, got %d", got)
	}
	if got := len(w.WatchedWorkspaces()); got != 0 {
		t.Fatalf("expected 0 watched workspaces after Unwatch, got %d", got)
	}

	w.Close()

	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		runtime.GC()
		time.Sleep(15 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > before {
		t.Fatalf("goroutine leak detected: before=%d after=%d", before, after)
	}
}
