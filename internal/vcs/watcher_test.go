package vcs

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
)

func runGit(t testing.TB, dir string, args ...string) {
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

func initTestRepo(t testing.TB) string {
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

func addLinkedWorktree(t testing.TB, repo, branch string) string {
	t.Helper()
	wtPath := filepath.Join(t.TempDir(), filepath.Base(branch))
	runGit(t, repo, "worktree", "add", "-b", branch, wtPath)
	canonical, err := checkpoint.CanonicalizePath(wtPath)
	if err != nil {
		t.Fatalf("canonicalize worktree: %v", err)
	}
	return canonical
}

func recordPeakAtomic(peak *atomic.Int32, value int32) {
	for {
		prev := peak.Load()
		if value <= prev {
			return
		}
		if peak.CompareAndSwap(prev, value) {
			return
		}
	}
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

func TestWatcherBoundedConcurrentInspects(t *testing.T) {
	const (
		worktreeCount = 16
		maxConcurrent = 3
	)
	repo := initTestRepo(t)
	workdirs := make([]string, 0, worktreeCount)
	workdirs = append(workdirs, repo)
	for i := 1; i < worktreeCount; i++ {
		workdirs = append(workdirs, addLinkedWorktree(t, repo, fmt.Sprintf("pool/wt-%02d", i)))
	}

	var (
		active atomic.Int32
		peak   atomic.Int32
		mu     sync.Mutex
		seen   = make(map[string]struct{}, worktreeCount)
		done   = make(chan struct{})
	)

	w := NewWatcher(
		WithDebounce(20*time.Millisecond),
		WithMaxConcurrentInspects(maxConcurrent),
		WithInspectFunc(func(ctx context.Context, dir string) (checkpoint.WorkspaceGitStatus, error) {
			cur := active.Add(1)
			recordPeakAtomic(&peak, cur)
			defer active.Add(-1)

			timer := time.NewTimer(25 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return checkpoint.WorkspaceGitStatus{}, ctx.Err()
			case <-timer.C:
			}

			mu.Lock()
			if _, ok := seen[dir]; !ok {
				seen[dir] = struct{}{}
				if len(seen) == worktreeCount {
					close(done)
				}
			}
			mu.Unlock()

			return checkpoint.WorkspaceGitStatus{
				RepoRoot:   dir,
				Branch:     "main",
				HeadCommit: "packed-rev",
			}, nil
		}),
	)
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer w.Close()

	for _, dir := range workdirs {
		if err := w.Watch(context.Background(), dir); err != nil {
			t.Fatalf("Watch %s: %v", dir, err)
		}
	}

	packedRefs := filepath.Join(repo, ".git", "packed-refs")
	if err := os.WriteFile(packedRefs, []byte("# pack-refs with: peeled fully-peeled sorted\n"), 0o644); err != nil {
		t.Fatalf("write packed-refs: %v", err)
	}

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		mu.Lock()
		completed := len(seen)
		mu.Unlock()
		t.Fatalf("timed out waiting for all %d worktrees to complete, got %d", worktreeCount, completed)
	}

	if got := peak.Load(); got > maxConcurrent {
		t.Fatalf("peak concurrent inspects = %d, want <= %d", got, maxConcurrent)
	}
	if got := peak.Load(); got < 1 {
		t.Fatalf("expected at least 1 inspect call, got peak=%d", got)
	}
}

func TestWatcherIsolatesPerWorktreeRootAndBranchRefEvents(t *testing.T) {
	repo := initTestRepo(t)
	wtAlpha := addLinkedWorktree(t, repo, "feat/alpha")
	wtBeta := addLinkedWorktree(t, repo, "feat/beta")

	branches := map[string]string{
		repo:    "main",
		wtAlpha: "feat/alpha",
		wtBeta:  "feat/beta",
	}

	var (
		mu     sync.Mutex
		counts = make(map[string]int)
		seq    atomic.Int64
	)

	w := NewWatcher(
		WithDebounce(25*time.Millisecond),
		WithInspectFunc(func(_ context.Context, dir string) (checkpoint.WorkspaceGitStatus, error) {
			n := seq.Add(1)
			mu.Lock()
			counts[dir]++
			mu.Unlock()
			return checkpoint.WorkspaceGitStatus{
				RepoRoot:   dir,
				Branch:     branches[dir],
				BaseBranch: "main",
				HeadCommit: fmt.Sprintf("rev-%d", n),
			}, nil
		}),
	)
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer w.Close()

	for _, dir := range []string{repo, wtAlpha, wtBeta} {
		if err := w.Watch(context.Background(), dir); err != nil {
			t.Fatalf("Watch %s: %v", dir, err)
		}
	}

	waitForCount := func(dir string, want int) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			got := counts[dir]
			mu.Unlock()
			if got >= want {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		mu.Lock()
		got := counts[dir]
		mu.Unlock()
		t.Fatalf("timed out waiting for %s inspect count >= %d, got %d", dir, want, got)
	}

	resetCounts := func() {
		mu.Lock()
		clear(counts)
		mu.Unlock()
	}

	countFor := func(dir string) int {
		mu.Lock()
		defer mu.Unlock()
		return counts[dir]
	}

	packedRefs := filepath.Join(repo, ".git", "packed-refs")
	if err := os.WriteFile(packedRefs, []byte("# warmup\n"), 0o644); err != nil {
		t.Fatalf("write packed-refs warmup: %v", err)
	}
	waitForCount(repo, 1)
	waitForCount(wtAlpha, 1)
	waitForCount(wtBeta, 1)
	time.Sleep(80 * time.Millisecond)

	resetCounts()
	headLock := filepath.Join(repo, ".git", "HEAD.lock")
	if err := os.WriteFile(headLock, []byte("1"), 0o644); err != nil {
		t.Fatalf("write HEAD.lock: %v", err)
	}
	_ = os.Remove(headLock)
	waitForCount(repo, 1)

	indexLock := filepath.Join(repo, ".git", "index.lock")
	if err := os.WriteFile(indexLock, []byte("1"), 0o644); err != nil {
		t.Fatalf("write index.lock: %v", err)
	}
	_ = os.Remove(indexLock)
	waitForCount(repo, 2)
	time.Sleep(150 * time.Millisecond)

	if got := countFor(wtAlpha); got != 0 {
		t.Fatalf("expected wtAlpha not to be inspected on main HEAD/index changes, got %d", got)
	}
	if got := countFor(wtBeta); got != 0 {
		t.Fatalf("expected wtBeta not to be inspected on main HEAD/index changes, got %d", got)
	}

	resetCounts()
	alphaRefLock := filepath.Join(repo, ".git", "refs", "heads", "feat", "alpha.lock")
	if err := os.WriteFile(alphaRefLock, []byte("1"), 0o644); err != nil {
		t.Fatalf("write alpha.lock: %v", err)
	}
	_ = os.Remove(alphaRefLock)
	waitForCount(wtAlpha, 1)
	time.Sleep(150 * time.Millisecond)

	if got := countFor(repo); got != 0 {
		t.Fatalf("expected main worktree not to be inspected on feat/alpha ref update, got %d", got)
	}
	if got := countFor(wtBeta); got != 0 {
		t.Fatalf("expected wtBeta not to be inspected on feat/alpha ref update, got %d", got)
	}

	resetCounts()
	mainRefLock := filepath.Join(repo, ".git", "refs", "heads", "main.lock")
	if err := os.WriteFile(mainRefLock, []byte("1"), 0o644); err != nil {
		t.Fatalf("write main.lock: %v", err)
	}
	_ = os.Remove(mainRefLock)
	waitForCount(repo, 1)
	waitForCount(wtAlpha, 1)
	waitForCount(wtBeta, 1)
}

func BenchmarkWatcherSharedRefFanout(b *testing.B) {
	const worktreeCount = 16
	repo := initTestRepo(b)
	workdirs := make([]string, 0, worktreeCount)
	workdirs = append(workdirs, repo)
	for i := 1; i < worktreeCount; i++ {
		workdirs = append(workdirs, addLinkedWorktree(b, repo, fmt.Sprintf("bench/wt-%02d", i)))
	}

	var (
		active        atomic.Int32
		peak          atomic.Int32
		totalInspects atomic.Int64
		roundMu       sync.Mutex
		roundSeen     map[string]struct{}
		roundDone     chan struct{}
	)

	w := NewWatcher(
		WithDebounce(10*time.Millisecond),
		WithInspectFunc(func(ctx context.Context, dir string) (checkpoint.WorkspaceGitStatus, error) {
			cur := active.Add(1)
			recordPeakAtomic(&peak, cur)
			defer active.Add(-1)
			totalInspects.Add(1)

			timer := time.NewTimer(5 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return checkpoint.WorkspaceGitStatus{}, ctx.Err()
			case <-timer.C:
			}

			roundMu.Lock()
			if roundSeen != nil {
				if _, ok := roundSeen[dir]; !ok {
					roundSeen[dir] = struct{}{}
					if len(roundSeen) == worktreeCount && roundDone != nil {
						close(roundDone)
						roundDone = nil
					}
				}
			}
			roundMu.Unlock()

			return checkpoint.WorkspaceGitStatus{
				RepoRoot:   dir,
				Branch:     "main",
				HeadCommit: fmt.Sprintf("rev-%d", totalInspects.Load()),
			}, nil
		}),
	)
	if err := w.Start(context.Background()); err != nil {
		b.Fatalf("Start: %v", err)
	}
	defer w.Close()

	for _, dir := range workdirs {
		if err := w.Watch(context.Background(), dir); err != nil {
			b.Fatalf("Watch %s: %v", dir, err)
		}
	}

	packedRefs := filepath.Join(repo, ".git", "packed-refs")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		done := make(chan struct{})
		roundMu.Lock()
		roundSeen = make(map[string]struct{}, worktreeCount)
		roundDone = done
		roundMu.Unlock()

		payload := fmt.Sprintf("# pack-refs with: peeled fully-peeled sorted\n%040d refs/heads/bench\n", i+1)
		if err := os.WriteFile(packedRefs, []byte(payload), 0o644); err != nil {
			b.Fatalf("write packed-refs: %v", err)
		}

		select {
		case <-done:
		case <-time.After(10 * time.Second):
			b.Fatalf("timed out waiting for %d worktrees to complete inspection", worktreeCount)
		}
	}
	b.StopTimer()

	b.ReportMetric(float64(peak.Load()), "peak_concurrency")
	b.ReportMetric(float64(totalInspects.Load())/float64(b.N), "inspects/op")
}

func TestWatcherEmitsOnRemoteRefCreateAndUpdate(t *testing.T) {
	bare := filepath.Join(t.TempDir(), "remote.git")
	runGit(t, filepath.Dir(bare), "init", "--bare", "-b", "main", bare)

	seed := filepath.Join(t.TempDir(), "seed")
	runGit(t, filepath.Dir(seed), "clone", bare, seed)
	runGit(t, seed, "checkout", "-B", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("v1\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGit(t, seed, "add", "README.md")
	runGit(t, seed, "commit", "-m", "initial")
	runGit(t, seed, "push", "-u", "origin", "main")

	localDir := filepath.Join(t.TempDir(), "local")
	runGit(t, filepath.Dir(localDir), "clone", bare, localDir)
	repo, err := checkpoint.CanonicalizePath(localDir)
	if err != nil {
		t.Fatalf("canonicalize: %v", err)
	}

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

	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("v2\n"), 0o644); err != nil {
		t.Fatalf("write README v2: %v", err)
	}
	runGit(t, seed, "add", "README.md")
	runGit(t, seed, "commit", "-m", "upstream commit")
	runGit(t, seed, "push", "origin", "main")

	runGit(t, repo, "fetch", "origin")
	upd := waitForUpdate(t, updates, 2*time.Second, func(u Update) bool {
		return u.Workdir == repo && u.Status.Branch == "main" && u.Status.Behind == 1 && u.Status.Ahead == 0
	})
	if upd.Status.Upstream != "origin/main" {
		t.Fatalf("expected upstream origin/main, got %q", upd.Status.Upstream)
	}
}

func TestWatcherDynamicallyRegistersNewRemoteSubdirs(t *testing.T) {
	repo := initTestRepo(t)
	var inspectCalls atomic.Int32
	w := NewWatcher(
		WithDebounce(30*time.Millisecond),
		WithInspectFunc(func(context.Context, string) (checkpoint.WorkspaceGitStatus, error) {
			n := int(inspectCalls.Add(1))
			return checkpoint.WorkspaceGitStatus{
				RepoRoot: repo,
				Branch:   "main",
				Behind:   n,
			}, nil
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

	remotesDir := filepath.Join(repo, ".git", "refs", "remotes")
	originDir := filepath.Join(remotesDir, "origin")
	if err := os.MkdirAll(originDir, 0o755); err != nil {
		t.Fatalf("mkdir refs/remotes/origin: %v", err)
	}
	first := waitForUpdate(t, updates, 2*time.Second, func(u Update) bool {
		return u.Workdir == repo && u.Status.Behind >= 1
	})

	nestedDir := filepath.Join(originDir, "feat")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatalf("mkdir refs/remotes/origin/feat: %v", err)
	}
	refFile := filepath.Join(nestedDir, "topic")
	if err := os.WriteFile(refFile, []byte("0123456789abcdef0123456789abcdef01234567\n"), 0o644); err != nil {
		t.Fatalf("write remote ref: %v", err)
	}
	second := waitForUpdate(t, updates, 2*time.Second, func(u Update) bool {
		return u.Workdir == repo && u.Status.Behind > first.Status.Behind
	})

	if err := os.WriteFile(refFile, []byte("fedcba9876543210fedcba9876543210fedcba98\n"), 0o644); err != nil {
		t.Fatalf("update remote ref: %v", err)
	}
	waitForUpdate(t, updates, 2*time.Second, func(u Update) bool {
		return u.Workdir == repo && u.Status.Behind > second.Status.Behind
	})
}

func TestShouldScheduleForRemoteRef(t *testing.T) {
	remotesRoot := filepath.Join(t.TempDir(), "refs", "remotes")

	cases := []struct {
		name        string
		ws          *watchedWorkspace
		evPath      string
		isDirCreate bool
		want        bool
	}{
		{
			name:   "no cached status falls back to scheduling",
			ws:     &watchedWorkspace{hasStatus: false},
			evPath: filepath.Join(remotesRoot, "origin", "unrelated"),
			want:   true,
		},
		{
			name: "path outside remotes root falls back to scheduling",
			ws: &watchedWorkspace{
				hasStatus:  true,
				lastStatus: checkpoint.WorkspaceGitStatus{Upstream: "origin/feature-a", BaseBranch: "main"},
			},
			evPath: filepath.Dir(remotesRoot),
			want:   true,
		},
		{
			name: "remotes root itself falls back to scheduling",
			ws: &watchedWorkspace{
				hasStatus:  true,
				lastStatus: checkpoint.WorkspaceGitStatus{Upstream: "origin/feature-a", BaseBranch: "main"},
			},
			evPath: remotesRoot,
			want:   true,
		},
		{
			name: "matches tracked upstream ref and strips lock suffix",
			ws: &watchedWorkspace{
				hasStatus:  true,
				lastStatus: checkpoint.WorkspaceGitStatus{Upstream: "origin/feature-a", BaseBranch: "main"},
			},
			evPath: filepath.Join(remotesRoot, "origin", "feature-a.lock"),
			want:   true,
		},
		{
			name: "skips unrelated remote ref",
			ws: &watchedWorkspace{
				hasStatus:  true,
				lastStatus: checkpoint.WorkspaceGitStatus{Upstream: "origin/feature-b", BaseBranch: "main"},
			},
			evPath: filepath.Join(remotesRoot, "origin", "feature-a"),
			want:   false,
		},
		{
			name: "matches unqualified base branch under origin",
			ws: &watchedWorkspace{
				hasStatus:  true,
				lastStatus: checkpoint.WorkspaceGitStatus{Upstream: "origin/feature-b", BaseBranch: "main"},
			},
			evPath: filepath.Join(remotesRoot, "origin", "main"),
			want:   true,
		},
		{
			name: "matches remote-qualified base branch exactly",
			ws: &watchedWorkspace{
				hasStatus:  true,
				lastStatus: checkpoint.WorkspaceGitStatus{Upstream: "upstream/feature-b", BaseBranch: "upstream/release"},
			},
			evPath: filepath.Join(remotesRoot, "upstream", "release"),
			want:   true,
		},
		{
			name: "skips origin ref when base branch is qualified on another remote",
			ws: &watchedWorkspace{
				hasStatus:  true,
				lastStatus: checkpoint.WorkspaceGitStatus{Upstream: "upstream/feature-b", BaseBranch: "upstream/release"},
			},
			evPath: filepath.Join(remotesRoot, "origin", "main"),
			want:   false,
		},
		{
			name: "schedules on remote HEAD symbolic ref",
			ws: &watchedWorkspace{
				hasStatus:  true,
				lastStatus: checkpoint.WorkspaceGitStatus{Upstream: "origin/feature-b", BaseBranch: "main"},
			},
			evPath: filepath.Join(remotesRoot, "origin", "HEAD.lock"),
			want:   true,
		},
		{
			name: "dir creation matches tracked upstream prefix",
			ws: &watchedWorkspace{
				hasStatus:  true,
				lastStatus: checkpoint.WorkspaceGitStatus{Upstream: "origin/feat/topic", BaseBranch: "main"},
			},
			evPath:      filepath.Join(remotesRoot, "origin", "feat"),
			isDirCreate: true,
			want:        true,
		},
		{
			name: "dir creation skips unrelated directory prefix",
			ws: &watchedWorkspace{
				hasStatus:  true,
				lastStatus: checkpoint.WorkspaceGitStatus{Upstream: "origin/feature-b", BaseBranch: "main"},
			},
			evPath:      filepath.Join(remotesRoot, "origin", "feat"),
			isDirCreate: true,
			want:        false,
		},
		{
			name: "dir creation matches remote-qualified base branch prefix",
			ws: &watchedWorkspace{
				hasStatus:  true,
				lastStatus: checkpoint.WorkspaceGitStatus{Upstream: "", BaseBranch: "main"},
			},
			evPath:      filepath.Join(remotesRoot, "origin"),
			isDirCreate: true,
			want:        true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldScheduleForRemoteRef(tc.ws, remotesRoot, tc.evPath, tc.isDirCreate); got != tc.want {
				t.Fatalf("shouldScheduleForRemoteRef(%q, isDirCreate=%v) = %v, want %v", tc.evPath, tc.isDirCreate, got, tc.want)
			}
		})
	}
}

func TestWatcherFiltersRemoteRefEventsByUpstreamAndBaseBranch(t *testing.T) {
	repo := initTestRepo(t)
	wtFeatureA := addLinkedWorktree(t, repo, "feature-a")
	wtFeatureB := addLinkedWorktree(t, repo, "feature-b")
	wtRemoteBase := addLinkedWorktree(t, repo, "release-work")
	wtFresh := addLinkedWorktree(t, repo, "fresh-work")

	originDir := filepath.Join(repo, ".git", "refs", "remotes", "origin")
	upstreamDir := filepath.Join(repo, ".git", "refs", "remotes", "upstream")
	if err := os.MkdirAll(originDir, 0o755); err != nil {
		t.Fatalf("mkdir origin remotes: %v", err)
	}
	if err := os.MkdirAll(upstreamDir, 0o755); err != nil {
		t.Fatalf("mkdir upstream remotes: %v", err)
	}

	statuses := map[string]checkpoint.WorkspaceGitStatus{
		repo: {
			RepoRoot:   repo,
			Branch:     "main",
			BaseBranch: "main",
			Upstream:   "origin/main",
		},
		wtFeatureA: {
			RepoRoot:   wtFeatureA,
			Branch:     "feature-a",
			BaseBranch: "main",
			Upstream:   "origin/feature-a",
		},
		wtFeatureB: {
			RepoRoot:   wtFeatureB,
			Branch:     "feature-b",
			BaseBranch: "main",
			Upstream:   "origin/feature-b",
		},
		wtRemoteBase: {
			RepoRoot:   wtRemoteBase,
			Branch:     "release-work",
			BaseBranch: "upstream/release",
			Upstream:   "upstream/release-work",
		},
		wtFresh: {
			RepoRoot:   wtFresh,
			Branch:     "fresh-work",
			BaseBranch: "main",
			Upstream:   "origin/fresh-work",
		},
	}

	var (
		mu     sync.Mutex
		counts = make(map[string]int)
		seq    atomic.Int64
	)

	w := NewWatcher(
		WithDebounce(25*time.Millisecond),
		WithInspectFunc(func(_ context.Context, dir string) (checkpoint.WorkspaceGitStatus, error) {
			n := seq.Add(1)
			mu.Lock()
			counts[dir]++
			mu.Unlock()
			st := statuses[dir]
			st.HeadCommit = fmt.Sprintf("rev-%d", n)
			return st, nil
		}),
	)
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer w.Close()

	initialWorktrees := []string{repo, wtFeatureA, wtFeatureB, wtRemoteBase}
	for _, dir := range initialWorktrees {
		if err := w.Watch(context.Background(), dir); err != nil {
			t.Fatalf("Watch %s: %v", dir, err)
		}
	}

	waitForCount := func(dir string, want int) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			got := counts[dir]
			mu.Unlock()
			if got >= want {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		mu.Lock()
		got := counts[dir]
		mu.Unlock()
		t.Fatalf("timed out waiting for %s inspect count >= %d, got %d", dir, want, got)
	}

	resetCounts := func() {
		mu.Lock()
		clear(counts)
		mu.Unlock()
	}

	countFor := func(dir string) int {
		mu.Lock()
		defer mu.Unlock()
		return counts[dir]
	}

	packedRefs := filepath.Join(repo, ".git", "packed-refs")
	if err := os.WriteFile(packedRefs, []byte("# warmup\n"), 0o644); err != nil {
		t.Fatalf("write packed-refs warmup: %v", err)
	}
	for _, dir := range initialWorktrees {
		waitForCount(dir, 1)
	}
	time.Sleep(80 * time.Millisecond)

	resetCounts()
	featureARef := filepath.Join(originDir, "feature-a")
	if err := os.WriteFile(featureARef, []byte("0123456789abcdef0123456789abcdef01234567\n"), 0o644); err != nil {
		t.Fatalf("write origin/feature-a: %v", err)
	}
	waitForCount(wtFeatureA, 1)
	time.Sleep(150 * time.Millisecond)

	if got := countFor(repo); got != 0 {
		t.Fatalf("expected repo not to be inspected on origin/feature-a update, got %d", got)
	}
	if got := countFor(wtFeatureB); got != 0 {
		t.Fatalf("expected wtFeatureB not to be inspected on origin/feature-a update, got %d", got)
	}
	if got := countFor(wtRemoteBase); got != 0 {
		t.Fatalf("expected wtRemoteBase not to be inspected on origin/feature-a update, got %d", got)
	}

	resetCounts()
	originMainRef := filepath.Join(originDir, "main")
	if err := os.WriteFile(originMainRef, []byte("1111111111111111111111111111111111111111\n"), 0o644); err != nil {
		t.Fatalf("write origin/main: %v", err)
	}
	waitForCount(repo, 1)
	waitForCount(wtFeatureA, 1)
	waitForCount(wtFeatureB, 1)
	time.Sleep(150 * time.Millisecond)

	if got := countFor(wtRemoteBase); got != 0 {
		t.Fatalf("expected wtRemoteBase not to be inspected on origin/main update, got %d", got)
	}

	resetCounts()
	upstreamReleaseRef := filepath.Join(upstreamDir, "release")
	if err := os.WriteFile(upstreamReleaseRef, []byte("2222222222222222222222222222222222222222\n"), 0o644); err != nil {
		t.Fatalf("write upstream/release: %v", err)
	}
	waitForCount(wtRemoteBase, 1)
	time.Sleep(150 * time.Millisecond)

	if got := countFor(repo); got != 0 {
		t.Fatalf("expected repo not to be inspected on upstream/release update, got %d", got)
	}
	if got := countFor(wtFeatureA); got != 0 {
		t.Fatalf("expected wtFeatureA not to be inspected on upstream/release update, got %d", got)
	}
	if got := countFor(wtFeatureB); got != 0 {
		t.Fatalf("expected wtFeatureB not to be inspected on upstream/release update, got %d", got)
	}

	resetCounts()
	originHeadRef := filepath.Join(originDir, "HEAD")
	if err := os.WriteFile(originHeadRef, []byte("ref: refs/remotes/origin/main\n"), 0o644); err != nil {
		t.Fatalf("write origin/HEAD: %v", err)
	}
	for _, dir := range initialWorktrees {
		waitForCount(dir, 1)
	}
	time.Sleep(80 * time.Millisecond)

	if err := w.Watch(context.Background(), wtFresh); err != nil {
		t.Fatalf("Watch wtFresh: %v", err)
	}
	resetCounts()
	unrelatedRef := filepath.Join(originDir, "unrelated")
	if err := os.WriteFile(unrelatedRef, []byte("3333333333333333333333333333333333333333\n"), 0o644); err != nil {
		t.Fatalf("write origin/unrelated: %v", err)
	}
	waitForCount(wtFresh, 1)
	time.Sleep(150 * time.Millisecond)

	for _, dir := range initialWorktrees {
		if got := countFor(dir); got != 0 {
			t.Fatalf("expected %s not to be inspected on origin/unrelated update, got %d", dir, got)
		}
	}

	resetCounts()
	if err := os.WriteFile(packedRefs, []byte("# packed-refs update\n"), 0o644); err != nil {
		t.Fatalf("write packed-refs update: %v", err)
	}
	for _, dir := range append(initialWorktrees, wtFresh) {
		waitForCount(dir, 1)
	}
}
