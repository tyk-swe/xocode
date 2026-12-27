package app

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/testkit/check"
	"github.com/tyk-swe/xocode/internal/tui"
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
