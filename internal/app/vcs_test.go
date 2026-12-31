package app

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/testkit/check"
	"github.com/tyk-swe/xocode/internal/tui"
	"github.com/tyk-swe/xocode/internal/vcs"
)

func runVCSGit(t *testing.T, dir string, args ...string) {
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

func initVCSRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runVCSGit(t, dir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	runVCSGit(t, dir, "add", "main.go")
	runVCSGit(t, dir, "commit", "-m", "initial")
	canonical, err := checkpoint.CanonicalizePath(dir)
	check.NoError(t, err, "CanonicalizePath")
	return canonical
}

func TestAppLiveVCSUpdatesAndImmediateWorktreeBranchSync(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	repo := initVCSRepo(t)
	adapter := mock.New()
	a, err := Open(ctx, WithHomeDir(t.TempDir()), WithDisableCheckpoints(true), WithExtraAdapters(adapter))
	check.NoError(t, err, "Open")
	defer func() { _ = a.Close(context.Background()) }()

	project, _, err := a.RegisterProject(ctx, repo, "vcs-demo")
	check.NoError(t, err, "RegisterProject")

	useWorktree := true
	thread, err := a.CreateThread(ctx, CreateThreadInput{
		ProjectID:      project.ID,
		Title:          "Worktree branch sync",
		ModelSelection: domain.ModelSelection{InstanceID: adapter.InstanceID()},
		Worktree:       &useWorktree,
		Branch:         "feat/initial",
	})
	check.NoError(t, err, "CreateThread")
	if thread.Thread.WorktreePath == "" {
		t.Fatalf("expected thread worktree path to be populated")
	}

	events, unsub, err := a.TUIBackend().Subscribe(ctx)
	check.NoError(t, err, "Subscribe")
	defer unsub()

	runVCSGit(t, thread.Thread.WorktreePath, "checkout", "-b", "feat/live-switched")

	var sawVCS bool
	var sawBranchSync bool
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	for !sawVCS || !sawBranchSync {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatalf("event stream closed early")
			}
			if ev.Type == tui.EventVCSUpdated && ev.GitStatus != nil &&
				sameCanonicalPath(ev.Workdir, thread.Thread.WorktreePath) &&
				ev.GitStatus.Branch == "feat/live-switched" {
				sawVCS = true
			}
			if ev.Type == tui.EventThreadUpdated && ev.ThreadID == thread.Thread.ID &&
				ev.Shell != nil && ev.Shell.Branch == "feat/live-switched" {
				sawBranchSync = true
			}
		case <-deadline.C:
			t.Fatalf("timed out waiting for live VCS update (sawVCS=%v) and immediate branch sync (sawBranchSync=%v)", sawVCS, sawBranchSync)
		}
	}

	proj, err := a.TUIBackend().GetThread(ctx, thread.Thread.ID)
	check.NoError(t, err, "GetThread")
	if proj.Thread.Branch != "feat/live-switched" {
		t.Fatalf("expected thread projection branch feat/live-switched, got %q", proj.Thread.Branch)
	}

	check.NoError(t, a.RemoveProject(ctx, project), "RemoveProject")
	if got := a.vcs.watcher.WatchedDirCount(); got != 0 {
		t.Fatalf("expected 0 watched dirs after RemoveProject, got %d", got)
	}
}

func TestAppVCSWatcherUnwatchesArchivedAndSettledWorktrees(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	repo := initVCSRepo(t)
	adapter := mock.New()
	a, err := Open(ctx, WithHomeDir(t.TempDir()), WithDisableCheckpoints(true), WithExtraAdapters(adapter))
	check.NoError(t, err, "Open")
	defer func() { _ = a.Close(context.Background()) }()

	project, _, err := a.RegisterProject(ctx, repo, "vcs-lifecycle")
	check.NoError(t, err, "RegisterProject")

	useWorktree := true
	thread, err := a.CreateThread(ctx, CreateThreadInput{
		ProjectID:      project.ID,
		Title:          "Lifecycle worktree",
		ModelSelection: domain.ModelSelection{InstanceID: adapter.InstanceID()},
		Worktree:       &useWorktree,
		Branch:         "feat/lifecycle",
	})
	check.NoError(t, err, "CreateThread")
	wtPath := thread.Thread.WorktreePath
	if wtPath == "" {
		t.Fatalf("expected thread worktree path to be populated")
	}

	isWatched := func(target string) bool {
		for _, dir := range a.vcs.watcher.WatchedWorkspaces() {
			if sameCanonicalPath(dir, target) {
				return true
			}
		}
		return false
	}

	waitForWatched := func(target string, want bool, label string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if isWatched(target) == want {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("%s: expected watched(%s)=%v, watched workspaces=%v", label, target, want, a.vcs.watcher.WatchedWorkspaces())
	}

	waitForWatched(repo, true, "project root initially watched")
	waitForWatched(wtPath, true, "active worktree initially watched")

	_, err = a.Engine().Dispatch(ctx, domain.ThreadArchiveCommand{
		BaseCommand: domain.NewBaseCommand(thread.Thread.ID, domain.CmdThreadArchive),
	})
	check.NoError(t, err, "ArchiveThread")
	waitForWatched(wtPath, false, "archived worktree unwatched")
	waitForWatched(repo, true, "project root remains watched after archive")

	_, err = a.Engine().Dispatch(ctx, domain.ThreadUnarchiveCommand{
		BaseCommand: domain.NewBaseCommand(thread.Thread.ID, domain.CmdThreadUnarchive),
	})
	check.NoError(t, err, "UnarchiveThread")
	waitForWatched(wtPath, true, "unarchived worktree re-watched")

	_, err = a.Engine().Dispatch(ctx, domain.ThreadSettleSetCommand{
		BaseCommand: domain.NewBaseCommand(thread.Thread.ID, domain.CmdThreadSettleSet),
		Settled:     true,
	})
	check.NoError(t, err, "SetThreadSettled(true)")
	waitForWatched(wtPath, false, "settled worktree unwatched")

	_, err = a.Engine().Dispatch(ctx, domain.ThreadSettleSetCommand{
		BaseCommand: domain.NewBaseCommand(thread.Thread.ID, domain.CmdThreadSettleSet),
		Settled:     false,
	})
	check.NoError(t, err, "SetThreadSettled(false)")
	waitForWatched(wtPath, true, "unsettled worktree re-watched")
}

func runVCSGitOutput(t *testing.T, dir string, args ...string) string {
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
	return strings.TrimSpace(string(out))
}

func initVCSRepoWithRemote(t *testing.T) (bare, seed, local string) {
	t.Helper()
	root := t.TempDir()
	bare = filepath.Join(root, "remote.git")
	seed = filepath.Join(root, "seed")
	localDir := filepath.Join(root, "local")

	runVCSGit(t, root, "init", "--bare", "-b", "main", bare)
	runVCSGit(t, root, "clone", bare, seed)
	runVCSGit(t, seed, "checkout", "-B", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("v1\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runVCSGit(t, seed, "add", "README.md")
	runVCSGit(t, seed, "commit", "-m", "initial")
	runVCSGit(t, seed, "push", "-u", "origin", "main")

	runVCSGit(t, root, "clone", bare, localDir)
	canonical, err := checkpoint.CanonicalizePath(localDir)
	check.NoError(t, err, "CanonicalizePath")
	return bare, seed, canonical
}

func pushUpstreamCommit(t *testing.T, seed, branch, filename, content, msg string) string {
	t.Helper()
	runVCSGit(t, seed, "checkout", branch)
	if err := os.WriteFile(filepath.Join(seed, filename), []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", filename, err)
	}
	runVCSGit(t, seed, "add", filename)
	runVCSGit(t, seed, "commit", "-m", msg)
	runVCSGit(t, seed, "push", "origin", branch)
	return runVCSGitOutput(t, seed, "rev-parse", "HEAD")
}

func openTestCoordinatorHarness(t *testing.T, opts ...vcsCoordinatorOption) (*store.Store, *orchestrator.Engine, *vcsCoordinator) {
	t.Helper()
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "state.db"))
	check.NoError(t, err, "store.Open")
	t.Cleanup(func() { _ = st.Close() })

	engine, err := orchestrator.NewEngine(orchestrator.EngineConfig{
		Store:    st,
		Registry: provider.NewRegistry(),
	})
	check.NoError(t, err, "orchestrator.NewEngine")

	coord := newVCSCoordinator(st, engine, opts...)
	return st, engine, coord
}

func TestVCSCoordinatorFetchDedupePauseAndBackoff(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	repo := initVCSRepo(t)
	wt1 := filepath.Join(t.TempDir(), "wt-1")
	wt2 := filepath.Join(t.TempDir(), "wt-2")
	runVCSGit(t, repo, "worktree", "add", "-b", "feat/one", wt1)
	runVCSGit(t, repo, "worktree", "add", "-b", "feat/two", wt2)

	var (
		mu         sync.Mutex
		fetchTimes []time.Time
		fetchRoots []string
		failFetch  atomic.Bool
	)
	coordOpts := []vcsCoordinatorOption{
		withVCSFetchInterval(25 * time.Millisecond),
		withVCSIdleBackoffAfter(40 * time.Millisecond),
		withVCSMaxIdleBackoff(200 * time.Millisecond),
		withVCSMaxFailureBackoff(200 * time.Millisecond),
		withVCSFetchFunc(func(_ context.Context, root string) error {
			mu.Lock()
			fetchTimes = append(fetchTimes, time.Now())
			fetchRoots = append(fetchRoots, root)
			mu.Unlock()
			if failFetch.Load() {
				return errors.New("network unreachable")
			}
			return nil
		}),
	}
	st, engine, coord := openTestCoordinatorHarness(t, coordOpts...)

	proj, err := engine.Projects.AddProject(ctx, orchestrator.AddProjectInput{
		Title:         "multi-wt",
		WorkspaceRoot: repo,
	})
	check.NoError(t, err, "AddProject")

	now := time.Now().UTC()
	for i, wt := range []string{wt1, wt2} {
		tid := domain.ThreadID("th-wt-" + string(rune('a'+i)))
		check.NoError(t, st.WithTx(ctx, func(tx *store.Tx) error {
			return tx.Projections().Upsert(ctx, domain.ThreadProjection{
				Thread: domain.AppThread{
					ID:           tid,
					ProjectID:    proj.ID,
					Title:        "wt",
					WorktreePath: wt,
					CreatedAt:    now,
					UpdatedAt:    now,
				},
			}, 1)
		}), "Upsert")
	}

	coord.Start(ctx)
	defer coord.Close()

	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		n := len(fetchTimes)
		mu.Unlock()
		if n >= 4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for background fetches, got %d", n)
		}
		time.Sleep(15 * time.Millisecond)
	}

	coord.mu.Lock()
	loopCount := len(coord.fetchLoops)
	coord.mu.Unlock()
	if loopCount != 1 {
		t.Fatalf("expected 1 deduplicated fetch loop for main repo + 2 worktrees, got %d", loopCount)
	}

	mu.Lock()
	rootsCopy := slices.Clone(fetchRoots)
	timesCopy := slices.Clone(fetchTimes)
	mu.Unlock()
	for _, r := range rootsCopy {
		if r != repo {
			t.Fatalf("expected fetch root %q, got %q", repo, r)
		}
	}
	firstGap := timesCopy[1].Sub(timesCopy[0])
	laterGap := timesCopy[len(timesCopy)-1].Sub(timesCopy[len(timesCopy)-2])
	if laterGap <= firstGap {
		t.Fatalf("expected idle backoff to increase interval (firstGap=%v, laterGap=%v)", firstGap, laterGap)
	}

	resume := coord.Pause(wt1)
	time.Sleep(40 * time.Millisecond)
	mu.Lock()
	countWhilePausedStart := len(fetchTimes)
	mu.Unlock()
	time.Sleep(140 * time.Millisecond)
	mu.Lock()
	countWhilePausedEnd := len(fetchTimes)
	mu.Unlock()
	if countWhilePausedEnd != countWhilePausedStart {
		t.Fatalf("expected 0 fetches while paused, got %d", countWhilePausedEnd-countWhilePausedStart)
	}
	resume()

	if got := coord.nextFetchDelay(0, 0); got != 25*time.Millisecond {
		t.Fatalf("nextFetchDelay(0, 0) = %v, want 25ms", got)
	}
	if got := coord.nextFetchDelay(1, 0); got != 50*time.Millisecond {
		t.Fatalf("nextFetchDelay(1, 0) = %v, want 50ms", got)
	}
	if got := coord.nextFetchDelay(2, 0); got != 100*time.Millisecond {
		t.Fatalf("nextFetchDelay(2, 0) = %v, want 100ms", got)
	}
	if got := coord.nextFetchDelay(3, 0); got != 200*time.Millisecond {
		t.Fatalf("nextFetchDelay(3, 0) = %v, want 200ms (capped)", got)
	}

	failFetch.Store(true)
	mu.Lock()
	beforeFail := len(fetchTimes)
	mu.Unlock()
	failDeadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		n := len(fetchTimes)
		mu.Unlock()
		if n >= beforeFail+3 {
			break
		}
		if time.Now().After(failDeadline) {
			t.Fatalf("timed out waiting for error-backed-off fetches, got %d", n-beforeFail)
		}
		time.Sleep(15 * time.Millisecond)
	}
	mu.Lock()
	errGap1 := fetchTimes[beforeFail+1].Sub(fetchTimes[beforeFail])
	errGap2 := fetchTimes[beforeFail+2].Sub(fetchTimes[beforeFail+1])
	mu.Unlock()
	if errGap2 <= errGap1 {
		t.Fatalf("expected exponential failure backoff (errGap1=%v, errGap2=%v)", errGap1, errGap2)
	}
}

func TestVCSCoordinatorAutoPullEndToEndAndGuardrails(t *testing.T) {
	t.Run("opt-in disabled by default does not mutate local branch", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		_, seed, local := initVCSRepoWithRemote(t)
		initialHead := runVCSGitOutput(t, local, "rev-parse", "HEAD")

		_, engine, coord := openTestCoordinatorHarness(
			t,
			withVCSFetchInterval(40*time.Millisecond),
			withVCSWatcherOptions(vcs.WithDebounce(30*time.Millisecond)),
		)
		_, err := engine.Projects.AddProject(ctx, orchestrator.AddProjectInput{
			Title:         "no-auto-pull",
			WorkspaceRoot: local,
		})
		check.NoError(t, err, "AddProject")

		updates, unsub := coord.Subscribe()
		defer unsub()
		coord.Start(ctx)
		defer coord.Close()

		pushUpstreamCommit(t, seed, "main", "remote.txt", "upstream\n", "upstream commit")

		deadline := time.NewTimer(4 * time.Second)
		defer deadline.Stop()
		sawBehind := false
		for !sawBehind {
			select {
			case upd := <-updates:
				if sameCanonicalPath(upd.Workdir, local) && upd.Status.Behind == 1 {
					sawBehind = true
				}
			case <-deadline.C:
				t.Fatalf("timed out waiting for background fetch to report behind=1")
			}
		}
		time.Sleep(150 * time.Millisecond)
		if gotHead := runVCSGitOutput(t, local, "rev-parse", "HEAD"); gotHead != initialHead {
			t.Fatalf("expected local HEAD to remain %s when defaultAutoPull is disabled, got %s", initialHead, gotHead)
		}
	})

	t.Run("opt-in enabled fast-forwards clean default branch behind upstream", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		_, seed, local := initVCSRepoWithRemote(t)

		_, engine, coord := openTestCoordinatorHarness(
			t,
			withVCSFetchInterval(40*time.Millisecond),
			withVCSWatcherOptions(vcs.WithDebounce(30*time.Millisecond)),
		)
		_, err := engine.Projects.AddProject(ctx, orchestrator.AddProjectInput{
			Title:           "auto-pull-on",
			WorkspaceRoot:   local,
			DefaultAutoPull: new(true),
		})
		check.NoError(t, err, "AddProject")

		coord.Start(ctx)
		defer coord.Close()

		remoteHead := pushUpstreamCommit(t, seed, "main", "remote.txt", "upstream\n", "upstream commit")

		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if runVCSGitOutput(t, local, "rev-parse", "HEAD") == remoteHead {
				return
			}
			time.Sleep(40 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for defaultAutoPull to fast-forward HEAD to %s (got %s)", remoteHead, runVCSGitOutput(t, local, "rev-parse", "HEAD"))
	})

	t.Run("preserves ignored files and local edits after the watcher update", func(t *testing.T) {
		_, seed, local := initVCSRepoWithRemote(t)
		pushUpstreamCommit(t, seed, "main", "local.txt", "upstream\n", "upstream file")
		runVCSGit(t, local, "fetch", "origin")
		st, err := checkpoint.InspectWorkspaceGit(t.Context(), local)
		check.NoError(t, err, "InspectWorkspaceGit")
		file := filepath.Join(local, "private.txt")
		check.NoError(t, os.WriteFile(file, []byte("user data\n"), 0o600), "write local file")
		if err := checkpoint.FastForwardToUpstream(t.Context(), local, st); err == nil {
			t.Fatal("fast-forwarded despite a new local edit")
		}
		check.NoError(t, os.WriteFile(filepath.Join(local, ".git", "info", "exclude"), []byte("local.txt\n"), 0o600), "ignore local.txt")
		ignored := filepath.Join(local, "local.txt")
		check.NoError(t, os.Rename(file, ignored), "move file")
		if err := checkpoint.FastForwardToUpstream(t.Context(), local, st); err == nil {
			t.Fatal("fast-forwarded over an ignored file")
		}
		data, err := os.ReadFile(ignored)
		check.NoError(t, err, "read ignored file")
		if string(data) != "user data\n" || runVCSGitOutput(t, local, "rev-parse", "HEAD") != st.HeadCommit {
			t.Fatal("fast-forward overwrote local data")
		}
	})

	t.Run("skips dirty, diverged, non-default, detached, and paused branches", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		repo := initVCSRepo(t)
		var ffCalls atomic.Int32
		_, engine, coord := openTestCoordinatorHarness(
			t,
			withVCSFetchInterval(0),
			withVCSFastForwardFunc(func(context.Context, string, checkpoint.WorkspaceGitStatus) error {
				ffCalls.Add(1)
				return nil
			}),
		)
		_, err := engine.Projects.AddProject(ctx, orchestrator.AddProjectInput{
			Title:           "auto-pull-guards",
			WorkspaceRoot:   repo,
			DefaultAutoPull: new(true),
		})
		check.NoError(t, err, "AddProject")

		coord.Start(ctx)
		defer coord.Close()

		cases := []struct {
			name   string
			status checkpoint.WorkspaceGitStatus
			pause  bool
		}{
			{
				name: "dirty working tree",
				status: checkpoint.WorkspaceGitStatus{
					RepoRoot: repo, Branch: "main", BaseBranch: "origin/main", Upstream: "origin/main",
					Ahead: 0, Behind: 2, UncommittedFiles: 1,
				},
			},
			{
				name: "diverged branch with unpushed commits",
				status: checkpoint.WorkspaceGitStatus{
					RepoRoot: repo, Branch: "main", BaseBranch: "origin/main", Upstream: "origin/main",
					Ahead: 1, Behind: 2,
				},
			},
			{
				name: "non-default branch",
				status: checkpoint.WorkspaceGitStatus{
					RepoRoot: repo, Branch: "feat/work", BaseBranch: "origin/main", Upstream: "origin/feat/work",
					Ahead: 0, Behind: 2,
				},
			},
			{
				name: "detached HEAD",
				status: checkpoint.WorkspaceGitStatus{
					RepoRoot: repo, Branch: "", DetachedHEAD: true, BaseBranch: "origin/main", Upstream: "origin/main",
					Ahead: 0, Behind: 2,
				},
			},
			{
				name: "paused repo",
				status: checkpoint.WorkspaceGitStatus{
					RepoRoot: repo, Branch: "main", BaseBranch: "origin/main", Upstream: "origin/main",
					Ahead: 0, Behind: 2,
				},
				pause: true,
			},
		}

		for _, tc := range cases {
			var resume func()
			if tc.pause {
				resume = coord.Pause(repo)
			}
			coord.maybeAutoPull(ctx, vcs.Update{Workdir: repo, Status: tc.status})
			if resume != nil {
				resume()
			}
		}
		time.Sleep(50 * time.Millisecond)
		if got := ffCalls.Load(); got != 0 {
			t.Fatalf("expected 0 fast-forward calls for guarded states, got %d", got)
		}

		coord.maybeAutoPull(ctx, vcs.Update{
			Workdir: repo,
			Status: checkpoint.WorkspaceGitStatus{
				RepoRoot: repo, Branch: "main", BaseBranch: "origin/main", Upstream: "origin/main",
				Ahead: 0, Behind: 1,
			},
		})
		deadline := time.Now().Add(2 * time.Second)
		for ffCalls.Load() == 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if got := ffCalls.Load(); got != 1 {
			t.Fatalf("expected 1 fast-forward call for clean behind default branch, got %d", got)
		}
	})
}

func initVCSRepoWithRemoteAt(t *testing.T, remotesRoot, localParent, name string) (bare, seed, local string) {
	t.Helper()
	bare = filepath.Join(remotesRoot, name+"-remote.git")
	seed = filepath.Join(remotesRoot, name+"-seed")
	localDir := filepath.Join(localParent, name)

	runVCSGit(t, remotesRoot, "init", "--bare", "-b", "main", bare)
	runVCSGit(t, remotesRoot, "clone", bare, seed)
	runVCSGit(t, seed, "checkout", "-B", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("v1\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runVCSGit(t, seed, "add", "README.md")
	runVCSGit(t, seed, "commit", "-m", "initial")
	runVCSGit(t, seed, "push", "-u", "origin", "main")

	runVCSGit(t, localParent, "clone", bare, localDir)
	canonical, err := checkpoint.CanonicalizePath(localDir)
	check.NoError(t, err, "CanonicalizePath")
	return bare, seed, canonical
}

func TestVCSCoordinatorMultiRepoDiscoveryAutoPullAndIgnoredRepos(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	base := t.TempDir()
	remotesDir := filepath.Join(base, "remotes")
	parentDir := filepath.Join(base, "workspace")
	trackedBase := filepath.Join(base, "tracked-external")
	check.NoError(t, os.MkdirAll(remotesDir, 0o755), "MkdirAll remotes")
	check.NoError(t, os.MkdirAll(parentDir, 0o755), "MkdirAll workspace")
	check.NoError(t, os.MkdirAll(trackedBase, 0o755), "MkdirAll tracked-external")

	_, seedA, repoA := initVCSRepoWithRemoteAt(t, remotesDir, parentDir, "repo-a")
	_, seedIgnored, repoIgnored := initVCSRepoWithRemoteAt(t, remotesDir, parentDir, "repo-ignored")
	_, seedB, repoB := initVCSRepoWithRemoteAt(t, remotesDir, trackedBase, "repo-b")

	ignoredInitialHead := runVCSGitOutput(t, repoIgnored, "rev-parse", "HEAD")

	_, engine, coord := openTestCoordinatorHarness(
		t,
		withVCSFetchInterval(40*time.Millisecond),
		withVCSWatcherOptions(vcs.WithDebounce(30*time.Millisecond)),
	)
	proj, err := engine.Projects.AddProject(ctx, orchestrator.AddProjectInput{
		Title:           "multi-repo-parent",
		WorkspaceRoot:   parentDir,
		DefaultAutoPull: new(true),
	})
	check.NoError(t, err, "AddProject")
	proj.TrackedFolders = []string{repoB}
	proj.IgnoredRepos = []string{"repo-ignored"}
	check.NoError(t, engine.Projects.UpdateProject(ctx, proj), "UpdateProject")

	coord.Start(ctx)
	defer coord.Close()

	waitForLoops := time.Now().Add(4 * time.Second)
	for time.Now().Before(waitForLoops) {
		snap := coord.HealthSnapshot(40 * time.Millisecond)
		if snap.TrackedRepos == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	snap := coord.HealthSnapshot(40 * time.Millisecond)
	if snap.TrackedRepos != 2 {
		t.Fatalf("expected 2 tracked repos (repo-a and repo-b, skipping repo-ignored), got %d: %+v", snap.TrackedRepos, snap.Repos)
	}
	for _, r := range snap.Repos {
		if sameCanonicalPath(r.RepoRoot, repoIgnored) {
			t.Fatalf("ignored repo %s should not be tracked", repoIgnored)
		}
	}

	headA := pushUpstreamCommit(t, seedA, "main", "a.txt", "from-a\n", "upstream a")
	headB := pushUpstreamCommit(t, seedB, "main", "b.txt", "from-b\n", "upstream b")
	_ = pushUpstreamCommit(t, seedIgnored, "main", "ig.txt", "from-ignored\n", "upstream ignored")

	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		gotA := runVCSGitOutput(t, repoA, "rev-parse", "HEAD")
		gotB := runVCSGitOutput(t, repoB, "rev-parse", "HEAD")
		if gotA == headA && gotB == headB {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if gotA := runVCSGitOutput(t, repoA, "rev-parse", "HEAD"); gotA != headA {
		t.Fatalf("nested repo-a did not auto-pull: got %s want %s", gotA, headA)
	}
	if gotB := runVCSGitOutput(t, repoB, "rev-parse", "HEAD"); gotB != headB {
		t.Fatalf("tracked repo-b did not auto-pull: got %s want %s", gotB, headB)
	}
	if gotIgnored := runVCSGitOutput(t, repoIgnored, "rev-parse", "HEAD"); gotIgnored != ignoredInitialHead {
		t.Fatalf("ignored repo should not have been auto-pulled: got %s want %s", gotIgnored, ignoredInitialHead)
	}
}

func TestVCSCoordinatorSyncHealthNoticesAndLiveReload(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	repo := initVCSRepo(t)
	notices := newNoticeHub()
	noticeCh, unsubNotices := notices.Subscribe()
	defer unsubNotices()

	var (
		failFetch  atomic.Bool
		fetchCount atomic.Int32
		failFF     atomic.Bool
	)
	failFetch.Store(true)

	_, engine, coord := openTestCoordinatorHarness(
		t,
		withVCSFetchInterval(30*time.Millisecond),
		withVCSMaxFailureBackoff(60*time.Millisecond),
		withVCSNotices(notices),
		withVCSFetchFunc(func(_ context.Context, _ string) error {
			fetchCount.Add(1)
			if failFetch.Load() {
				return errors.New("remote origin unreachable")
			}
			return nil
		}),
		withVCSFastForwardFunc(func(_ context.Context, _ string, _ checkpoint.WorkspaceGitStatus) error {
			if failFF.Load() {
				return errors.New("fast-forward refused")
			}
			return nil
		}),
	)

	_, err := engine.Projects.AddProject(ctx, orchestrator.AddProjectInput{
		Title:           "health-demo",
		WorkspaceRoot:   repo,
		DefaultAutoPull: new(true),
	})
	check.NoError(t, err, "AddProject")

	healthCh, unsubHealth := coord.SubscribeHealth()
	defer unsubHealth()

	coord.Start(ctx)
	defer coord.Close()

	deadline := time.Now().Add(4 * time.Second)
	for fetchCount.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if fetchCount.Load() < 3 {
		t.Fatalf("expected at least 3 failed fetch attempts, got %d", fetchCount.Load())
	}

	snap := coord.HealthSnapshot(30 * time.Millisecond)
	if snap.FailingRepos != 1 || len(snap.Repos) != 1 {
		t.Fatalf("expected 1 failing repo in health snapshot, got %+v", snap)
	}
	if snap.Repos[0].FailureStreak < 3 || !strings.Contains(snap.Repos[0].LastFetchError, "remote origin unreachable") {
		t.Fatalf("unexpected failing repo health: %+v", snap.Repos[0])
	}
	if got := coord.SyncErrorForWorkdir(repo); !strings.Contains(got, "remote origin unreachable") {
		t.Fatalf("expected SyncErrorForWorkdir to report fetch error, got %q", got)
	}

	var failureNotices []string
drainFailNotices:
	for {
		select {
		case msg := <-noticeCh:
			failureNotices = append(failureNotices, msg)
		default:
			break drainFailNotices
		}
	}
	if len(failureNotices) != 1 || !strings.Contains(failureNotices[0], "VCS fetch failed") {
		t.Fatalf("expected exactly 1 deduplicated fetch failure notice across >=3 failures, got %v", failureNotices)
	}

	var sawErrHealth bool
drainHealth1:
	for {
		select {
		case ev := <-healthCh:
			if strings.Contains(ev.syncError, "remote origin unreachable") {
				sawErrHealth = true
			}
		default:
			break drainHealth1
		}
	}
	if !sawErrHealth {
		t.Fatalf("expected health event carrying fetch sync error")
	}

	failFetch.Store(false)
	recoverDeadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(recoverDeadline) {
		s := coord.HealthSnapshot(30 * time.Millisecond)
		if s.FailingRepos == 0 && s.Repos[0].FailureStreak == 0 && !s.Repos[0].LastFetchSuccessAt.IsZero() {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	snap = coord.HealthSnapshot(30 * time.Millisecond)
	if snap.FailingRepos != 0 || snap.Repos[0].LastFetchError != "" {
		t.Fatalf("expected recovered fetch health, got %+v", snap)
	}

	select {
	case msg := <-noticeCh:
		if !strings.Contains(msg, "VCS fetch recovered") {
			t.Fatalf("expected recovery notice, got %q", msg)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for fetch recovery notice")
	}

	failFF.Store(true)
	coord.maybeAutoPull(ctx, vcs.Update{
		Workdir: repo,
		Status: checkpoint.WorkspaceGitStatus{
			RepoRoot: repo, Branch: "main", BaseBranch: "origin/main", Upstream: "origin/main",
			Ahead: 0, Behind: 1,
		},
	})
	ffDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(ffDeadline) {
		if s := coord.HealthSnapshot(30 * time.Millisecond); len(s.Repos) > 0 && s.Repos[0].LastAutoPullError != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	snap = coord.HealthSnapshot(30 * time.Millisecond)
	if !strings.Contains(snap.Repos[0].LastAutoPullError, "fast-forward refused") {
		t.Fatalf("expected auto-pull error in health snapshot, got %+v", snap.Repos[0])
	}

	coord.SetFetchInterval(0)
	time.Sleep(50 * time.Millisecond)
	countStopped := fetchCount.Load()
	time.Sleep(120 * time.Millisecond)
	if got := fetchCount.Load(); got != countStopped {
		t.Fatalf("expected SetFetchInterval(0) to stop fetch loops, got %d new fetches", got-countStopped)
	}
	if s := coord.HealthSnapshot(0); s.Enabled {
		t.Fatalf("expected HealthSnapshot.Enabled=false after SetFetchInterval(0)")
	}

	coord.SetFetchInterval(25 * time.Millisecond)
	restartDeadline := time.Now().Add(3 * time.Second)
	for fetchCount.Load() <= countStopped && time.Now().Before(restartDeadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if fetchCount.Load() <= countStopped {
		t.Fatalf("expected SetFetchInterval(25ms) to restart fetch loops")
	}
}

func TestAppConfigReloadUpdatesVCSFetchIntervalWithoutRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	repo := initVCSRepo(t)
	adapter := mock.New()
	a, err := Open(ctx, WithHomeDir(t.TempDir()), WithDisableCheckpoints(true), WithExtraAdapters(adapter))
	check.NoError(t, err, "Open")
	defer func() { _ = a.Close(context.Background()) }()

	_, _, err = a.RegisterProject(ctx, repo, "reload-vcs")
	check.NoError(t, err, "RegisterProject")

	cfg := a.Config()
	zero := 0
	cfg.VCS.FetchIntervalSeconds = &zero
	saved, restartRequired, err := a.SaveConfigChecked(cfg, "", false)
	check.NoError(t, err, "SaveConfigChecked(0)")
	if restartRequired {
		t.Fatalf("expected changing vcs.fetch_interval_seconds not to require server restart")
	}
	if saved.VCS.EffectiveFetchInterval() != 0 {
		t.Fatalf("expected saved fetch interval 0, got %v", saved.VCS.EffectiveFetchInterval())
	}

	report, err := a.Doctor(ctx, false)
	check.NoError(t, err, "Doctor(0)")
	if report.VCS.Enabled || report.VCS.FetchIntervalSeconds != 0 || report.VCS.TrackedRepos != 1 {
		t.Fatalf("unexpected DoctorReport.VCS after disabling fetch: %+v", report.VCS)
	}

	fifteen := 15
	_, err = a.UpdateConfig(func(c *config.Config) error {
		c.VCS.FetchIntervalSeconds = &fifteen
		return nil
	})
	check.NoError(t, err, "UpdateConfig(15)")

	report, err = a.Doctor(ctx, false)
	check.NoError(t, err, "Doctor(15)")
	if !report.VCS.Enabled || report.VCS.FetchIntervalSeconds != 15 {
		t.Fatalf("unexpected DoctorReport.VCS after re-enabling fetch: %+v", report.VCS)
	}
}
