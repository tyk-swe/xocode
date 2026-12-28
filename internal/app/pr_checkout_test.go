package app_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/testkit/check"
)

func execCommandGit(dir string, args ...string) *exec.Cmd {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	return cmd
}

func TestCheckoutPullRequestSameRepoRefreshAndDirtyProtection(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	repoDir, bareDir := initRepoWithOrigin(t)
	check.NoError(t, config.Save(config.DefaultConfig(homeDir)), "save config")

	setupMarker := filepath.Join(t.TempDir(), "setup-ran.txt")
	if runtime.GOOS != "windows" {
		repoConfig := "[[scripts]]\nname = \"setup\"\ncommand = \"echo ok > " + setupMarker + "\"\nsetup = true\n"
		check.NoError(t, os.WriteFile(filepath.Join(repoDir, "xocode.toml"), []byte(repoConfig), 0o644), "write repo config")
		runGit(t, repoDir, "add", "xocode.toml")
		runGit(t, repoDir, "commit", "-m", "add setup script")
		runGit(t, repoDir, "push", "origin", "main")
	}

	peerDir := filepath.Join(t.TempDir(), "peer")
	runGit(t, filepath.Dir(peerDir), "clone", bareDir, peerDir)
	runGit(t, peerDir, "config", "user.name", "Author")
	runGit(t, peerDir, "config", "user.email", "author@example.com")
	runGit(t, peerDir, "checkout", "-b", "feat/same-repo-pr")
	check.NoError(t, os.WriteFile(filepath.Join(peerDir, "pr.txt"), []byte("v1\n"), 0o644), "write pr.txt")
	runGit(t, peerDir, "add", "pr.txt")
	runGit(t, peerDir, "commit", "-m", "pr commit 1")
	runGit(t, peerDir, "push", "-u", "origin", "feat/same-repo-pr")
	v1SHA := runGit(t, peerDir, "rev-parse", "HEAD")

	fakeForge := &fakeForgeClient{
		prs: map[int]forge.PullRequestReadResult{
			101: {
				PullRequestIdentity: forge.PullRequestIdentity{
					Host:       "github.com",
					Repository: "example/demo",
					Number:     101,
					URL:        "https://github.com/example/demo/pull/101",
				},
				Title:      "Same-repo PR",
				State:      domain.PullRequestStateOpen,
				HeadBranch: "feat/same-repo-pr",
				BaseBranch: "main",
				HeadSHA:    v1SHA,
			},
		},
	}

	a := openMockApp(t, ctx, homeDir, mock.New(mock.WithInstanceID("mock")), app.WithForgeClient(fakeForge), app.WithWorkerCount(2))
	project, _, err := a.EnsureProject(ctx, repoDir)
	check.NoError(t, err, "ensure project")

	if runtime.GOOS != "windows" {
		_, err := a.TrustProjectRepoScripts(ctx, project.ID, false)
		check.NoError(t, err, "trust repo scripts")
	}

	res, err := a.CheckoutPullRequest(ctx, forge.PRCheckoutRequest{
		Target: domain.WorkspaceTarget{ProjectID: project.ID},
		PR:     "101",
	})
	check.NoError(t, err, "CheckoutPullRequest #101")

	if res.Refreshed || !res.Linked || res.IsCrossRepository {
		t.Fatalf("unexpected checkout result: %+v", res)
	}
	if res.Branch != "feat/same-repo-pr" || res.Upstream != "origin/feat/same-repo-pr" {
		t.Fatalf("expected branch/upstream feat/same-repo-pr -> origin/feat/same-repo-pr, got %+v", res)
	}
	if gotSHA := runGit(t, res.WorktreePath, "rev-parse", "HEAD"); gotSHA != v1SHA {
		t.Fatalf("worktree HEAD = %s, want %s", gotSHA, v1SHA)
	}
	if gotUpstream := runGit(t, res.WorktreePath, "rev-parse", "--abbrev-ref", "@{upstream}"); gotUpstream != "origin/feat/same-repo-pr" {
		t.Fatalf("worktree upstream = %q, want origin/feat/same-repo-pr", gotUpstream)
	}

	if runtime.GOOS != "windows" {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if _, statErr := os.Stat(setupMarker); statErr == nil {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if _, statErr := os.Stat(setupMarker); statErr != nil {
			t.Fatalf("expected setup script to run in PR worktree, marker err: %v", statErr)
		}
	}

	links, err := a.Store().ThreadLinks().ListPullRequests(ctx, res.ThreadID)
	check.NoError(t, err, "list linked PRs")
	if len(links) != 1 || links[0].Number != 101 {
		t.Fatalf("expected PR #101 linked to thread %s, got %+v", res.ThreadID, links)
	}

	check.NoError(t, os.WriteFile(filepath.Join(peerDir, "pr.txt"), []byte("v2\n"), 0o644), "update pr.txt")
	runGit(t, peerDir, "add", "pr.txt")
	runGit(t, peerDir, "commit", "-m", "pr commit 2")
	runGit(t, peerDir, "push", "origin", "feat/same-repo-pr")
	v2SHA := runGit(t, peerDir, "rev-parse", "HEAD")

	if _, err := a.CheckoutPullRequest(ctx, forge.PRCheckoutRequest{
		Target: domain.WorkspaceTarget{ProjectID: project.ID},
		PR:     "101",
	}); err == nil || runGit(t, res.WorktreePath, "rev-parse", "HEAD") != v1SHA {
		t.Fatalf("checkout accepted a different commit from the PR head, err=%v", err)
	}
	fakeForge.mu.Lock()
	updated := fakeForge.prs[101]
	updated.HeadSHA = v2SHA
	fakeForge.prs[101] = updated
	fakeForge.mu.Unlock()

	runGit(t, res.WorktreePath, "switch", "-c", "unrelated")
	if _, err := a.CheckoutPullRequest(ctx, forge.PRCheckoutRequest{
		Target: domain.WorkspaceTarget{ProjectID: project.ID},
		PR:     "101",
	}); err == nil || runGit(t, res.WorktreePath, "rev-parse", "HEAD") != v1SHA {
		t.Fatalf("checkout updated an unrelated branch, err=%v", err)
	}
	runGit(t, res.WorktreePath, "switch", res.Branch)

	refreshed, err := a.CheckoutPullRequest(ctx, forge.PRCheckoutRequest{
		Target: domain.WorkspaceTarget{ProjectID: project.ID},
		PR:     "https://github.com/example/demo/pull/101",
	})
	check.NoError(t, err, "refresh PR #101")
	if !refreshed.Refreshed || refreshed.ThreadID != res.ThreadID || refreshed.WorktreePath != res.WorktreePath {
		t.Fatalf("expected existing worktree to be refreshed, got %+v (orig %+v)", refreshed, res)
	}
	if gotSHA := runGit(t, refreshed.WorktreePath, "rev-parse", "HEAD"); gotSHA != v2SHA {
		t.Fatalf("refreshed HEAD = %s, want %s", gotSHA, v2SHA)
	}

	dirtyFile := filepath.Join(refreshed.WorktreePath, "pr.txt")
	check.NoError(t, os.WriteFile(dirtyFile, []byte("local uncommitted edit\n"), 0o644), "dirty worktree")

	_, err = a.CheckoutPullRequest(ctx, forge.PRCheckoutRequest{
		Target: domain.WorkspaceTarget{ProjectID: project.ID},
		PR:     "101",
	})
	if err == nil || !strings.Contains(err.Error(), "uncommitted") {
		t.Fatalf("expected dirty worktree refusal error, got %v", err)
	}
	content, err := os.ReadFile(dirtyFile)
	check.NoError(t, err, "read dirty file")
	if string(content) != "local uncommitted edit\n" {
		t.Fatalf("uncommitted edits were overwritten: %q", string(content))
	}
}

func TestCheckoutPullRequestCrossRepositoryFork(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	repoDir, bareDir := initRepoWithOrigin(t)
	check.NoError(t, config.Save(config.DefaultConfig(homeDir)), "save config")

	forkDir := filepath.Join(t.TempDir(), "fork")
	runGit(t, filepath.Dir(forkDir), "clone", bareDir, forkDir)
	runGit(t, forkDir, "config", "user.name", "Fork Contributor")
	runGit(t, forkDir, "config", "user.email", "fork@example.com")
	runGit(t, forkDir, "checkout", "-b", "fork-fix")
	check.NoError(t, os.WriteFile(filepath.Join(forkDir, "fork.txt"), []byte("from fork\n"), 0o644), "write fork file")
	runGit(t, forkDir, "add", "fork.txt")
	runGit(t, forkDir, "commit", "-m", "fork contribution")
	forkSHA := runGit(t, forkDir, "rev-parse", "HEAD")
	runGit(t, forkDir, "push", "origin", "HEAD:refs/pull/202/head")

	fakeForge := &fakeForgeClient{
		prs: map[int]forge.PullRequestReadResult{
			202: {
				PullRequestIdentity: forge.PullRequestIdentity{
					Host:       "github.com",
					Repository: "example/demo",
					Number:     202,
					URL:        "https://github.com/example/demo/pull/202",
				},
				Title:             "External fork PR",
				State:             domain.PullRequestStateOpen,
				HeadBranch:        "main",
				BaseBranch:        "main",
				HeadSHA:           forkSHA,
				IsCrossRepository: true,
			},
		},
	}

	a := openMockApp(t, ctx, homeDir, mock.New(mock.WithInstanceID("mock")), app.WithForgeClient(fakeForge))
	project, _, err := a.EnsureProject(ctx, repoDir)
	check.NoError(t, err, "ensure project")

	res, err := a.CheckoutPullRequest(ctx, forge.PRCheckoutRequest{
		Target: domain.WorkspaceTarget{ProjectID: project.ID},
		PR:     "202",
	})
	check.NoError(t, err, "CheckoutPullRequest fork #202")

	if !res.IsCrossRepository || !res.Linked || res.Refreshed {
		t.Fatalf("unexpected fork checkout result: %+v", res)
	}
	if res.Branch != "pr/202" || res.Upstream != "origin/pr/202" {
		t.Fatalf("expected fork branch pr/202 -> origin/pr/202, got %+v", res)
	}
	if gotSHA := runGit(t, res.WorktreePath, "rev-parse", "HEAD"); gotSHA != forkSHA {
		t.Fatalf("fork worktree HEAD = %s, want %s", gotSHA, forkSHA)
	}
	if gotUpstream := runGit(t, res.WorktreePath, "rev-parse", "--abbrev-ref", "@{upstream}"); gotUpstream != "origin/pr/202" {
		t.Fatalf("fork worktree upstream = %q, want origin/pr/202", gotUpstream)
	}
}

func TestCheckoutPullRequestCreationSourceAndRollbackOnLinkFailure(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	repoDir, bareDir := initRepoWithOrigin(t)
	check.NoError(t, config.Save(config.DefaultConfig(homeDir)), "save config")

	peerDir := filepath.Join(t.TempDir(), "peer")
	runGit(t, filepath.Dir(peerDir), "clone", bareDir, peerDir)
	runGit(t, peerDir, "config", "user.name", "Author")
	runGit(t, peerDir, "config", "user.email", "author@example.com")
	runGit(t, peerDir, "checkout", "-b", "feat/rollback-pr")
	check.NoError(t, os.WriteFile(filepath.Join(peerDir, "rollback.txt"), []byte("v1\n"), 0o644), "write rollback.txt")
	runGit(t, peerDir, "add", "rollback.txt")
	runGit(t, peerDir, "commit", "-m", "rollback commit")
	runGit(t, peerDir, "push", "-u", "origin", "feat/rollback-pr")
	headSHA := runGit(t, peerDir, "rev-parse", "HEAD")

	fakeForge := &fakeForgeClient{
		prs: map[int]forge.PullRequestReadResult{
			303: {
				PullRequestIdentity: forge.PullRequestIdentity{
					Host:       "github.com",
					Repository: "example/demo",
					Number:     303,
					URL:        "https://github.com/example/demo/pull/303",
				},
				Title:      "Rollback PR",
				State:      domain.PullRequestStateOpen,
				HeadBranch: "feat/rollback-pr",
				BaseBranch: "main",
				HeadSHA:    headSHA,
			},
			304: {
				PullRequestIdentity: forge.PullRequestIdentity{
					Host:       "github.com",
					Repository: "example/demo",
					Number:     304,
					URL:        "https://github.com/example/demo/pull/304",
				},
				Title:      "CLI Source PR",
				State:      domain.PullRequestStateOpen,
				HeadBranch: "feat/rollback-pr",
				BaseBranch: "main",
				HeadSHA:    headSHA,
			},
		},
	}

	a := openMockApp(t, ctx, homeDir, mock.New(mock.WithInstanceID("mock")), app.WithForgeClient(fakeForge), app.WithWorkerCount(2))
	project, _, err := a.EnsureProject(ctx, repoDir)
	check.NoError(t, err, "ensure project")

	_, err = a.Store().DB().ExecContext(ctx, `
		CREATE TRIGGER fail_pr_link_insert
		BEFORE INSERT ON thread_pull_requests
		BEGIN
			SELECT RAISE(ABORT, 'simulated link failure');
		END;
	`)
	check.NoError(t, err, "create link failure trigger")

	_, err = a.CheckoutPullRequest(ctx, forge.PRCheckoutRequest{
		Target: domain.WorkspaceTarget{ProjectID: project.ID},
		PR:     "303",
	})
	if err == nil || !strings.Contains(err.Error(), "simulated link failure") {
		t.Fatalf("expected simulated link failure, got %v", err)
	}

	threadsAfterFail, err := a.ListThreads(ctx, app.ThreadFilter{ProjectID: project.ID})
	check.NoError(t, err, "list threads after rollback")
	if len(threadsAfterFail) != 0 {
		t.Fatalf("expected rolled-back thread to be deleted, got %d active threads: %+v", len(threadsAfterFail), threadsAfterFail)
	}

	_, err = a.Store().DB().ExecContext(ctx, `DROP TRIGGER fail_pr_link_insert`)
	check.NoError(t, err, "drop link failure trigger")

	tuiBackend := app.NewTUIBackend(a)
	tuiRes, err := tuiBackend.CheckoutPullRequest(ctx, forge.PRCheckoutRequest{
		Target: domain.WorkspaceTarget{ProjectID: project.ID},
		PR:     "303",
	})
	check.NoError(t, err, "retry PR #303 via TUIBackend")

	tuiProj, ok, err := a.GetThread(ctx, tuiRes.ThreadID)
	check.NoError(t, err, "get TUI PR thread")
	if !ok || tuiProj.Thread.CreationSource != domain.CreationSourceTUI {
		t.Fatalf("TUI checkout source = %q (found=%v), want %q", tuiProj.Thread.CreationSource, ok, domain.CreationSourceTUI)
	}

	cliRes, err := a.CheckoutPullRequest(ctx, forge.PRCheckoutRequest{
		Target: domain.WorkspaceTarget{ProjectID: project.ID},
		PR:     "304",
	})
	check.NoError(t, err, "checkout PR #304 via CLI default")

	cliProj, ok, err := a.GetThread(ctx, cliRes.ThreadID)
	check.NoError(t, err, "get CLI PR thread")
	if !ok || cliProj.Thread.CreationSource != domain.CreationSourceCLI {
		t.Fatalf("CLI checkout source = %q (found=%v), want %q", cliProj.Thread.CreationSource, ok, domain.CreationSourceCLI)
	}

	threadsAfterRetry, err := a.ListThreads(ctx, app.ThreadFilter{ProjectID: project.ID})
	check.NoError(t, err, "list threads after retry")
	if len(threadsAfterRetry) != 2 {
		t.Fatalf("expected exactly 2 threads after rollback and two checkouts, got %d", len(threadsAfterRetry))
	}
}

func TestCheckoutPullRequestForcePushRecovery(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	repoDir, bareDir := initRepoWithOrigin(t)
	check.NoError(t, config.Save(config.DefaultConfig(homeDir)), "save config")

	peerDir := filepath.Join(t.TempDir(), "peer")
	runGit(t, filepath.Dir(peerDir), "clone", bareDir, peerDir)
	runGit(t, peerDir, "config", "user.name", "Author")
	runGit(t, peerDir, "config", "user.email", "author@example.com")
	runGit(t, peerDir, "checkout", "-b", "feat/force-push")
	check.NoError(t, os.WriteFile(filepath.Join(peerDir, "fp.txt"), []byte("v1\n"), 0o644), "write v1")
	runGit(t, peerDir, "add", "fp.txt")
	runGit(t, peerDir, "commit", "-m", "initial pr commit")
	runGit(t, peerDir, "push", "-u", "origin", "feat/force-push")
	v1SHA := runGit(t, peerDir, "rev-parse", "HEAD")

	fakeForge := &fakeForgeClient{
		prs: map[int]forge.PullRequestReadResult{
			404: {
				PullRequestIdentity: forge.PullRequestIdentity{
					Host:       "github.com",
					Repository: "example/demo",
					Number:     404,
					URL:        "https://github.com/example/demo/pull/404",
				},
				Title:      "Force-pushed PR",
				State:      domain.PullRequestStateOpen,
				HeadBranch: "feat/force-push",
				BaseBranch: "main",
				HeadSHA:    v1SHA,
			},
		},
	}

	a := openMockApp(t, ctx, homeDir, mock.New(mock.WithInstanceID("mock")), app.WithForgeClient(fakeForge))
	project, _, err := a.EnsureProject(ctx, repoDir)
	check.NoError(t, err, "ensure project")

	_, err = a.CheckoutPullRequest(ctx, forge.PRCheckoutRequest{
		Target: domain.WorkspaceTarget{ProjectID: project.ID},
		PR:     "404",
	})
	check.NoError(t, err, "initial checkout")

	check.NoError(t, os.WriteFile(filepath.Join(peerDir, "fp.txt"), []byte("v2-rebased\n"), 0o644), "rewrite fp.txt")
	runGit(t, peerDir, "add", "fp.txt")
	runGit(t, peerDir, "commit", "--amend", "-m", "rebased pr commit")
	runGit(t, peerDir, "push", "--force", "origin", "feat/force-push")
	v2SHA := runGit(t, peerDir, "rev-parse", "HEAD")

	fakeForge.mu.Lock()
	pr404 := fakeForge.prs[404]
	pr404.HeadSHA = v2SHA
	fakeForge.prs[404] = pr404
	fakeForge.mu.Unlock()

	refreshed, err := a.CheckoutPullRequest(ctx, forge.PRCheckoutRequest{
		Target: domain.WorkspaceTarget{ProjectID: project.ID},
		PR:     "404",
	})
	check.NoError(t, err, "refresh clean worktree after force-push without local commits")
	if !refreshed.Refreshed || runGit(t, refreshed.WorktreePath, "rev-parse", "HEAD") != v2SHA {
		t.Fatalf("expected clean force-pushed refresh to %s, got %+v (HEAD=%s)", v2SHA, refreshed, runGit(t, refreshed.WorktreePath, "rev-parse", "HEAD"))
	}

	runGit(t, refreshed.WorktreePath, "config", "user.name", "Local")
	runGit(t, refreshed.WorktreePath, "config", "user.email", "local@example.com")
	check.NoError(t, os.WriteFile(filepath.Join(refreshed.WorktreePath, "local.txt"), []byte("local commit\n"), 0o644), "write local.txt")
	runGit(t, refreshed.WorktreePath, "add", "local.txt")
	runGit(t, refreshed.WorktreePath, "commit", "-m", "local only commit")
	localSHA := runGit(t, refreshed.WorktreePath, "rev-parse", "HEAD")

	check.NoError(t, os.WriteFile(filepath.Join(peerDir, "fp.txt"), []byte("v3-rebased\n"), 0o644), "rewrite fp.txt v3")
	runGit(t, peerDir, "add", "fp.txt")
	runGit(t, peerDir, "commit", "--amend", "-m", "rebased pr commit v3")
	runGit(t, peerDir, "push", "--force", "origin", "feat/force-push")
	v3SHA := runGit(t, peerDir, "rev-parse", "HEAD")

	fakeForge.mu.Lock()
	pr404 = fakeForge.prs[404]
	pr404.HeadSHA = v3SHA
	fakeForge.prs[404] = pr404
	fakeForge.mu.Unlock()

	_, err = a.CheckoutPullRequest(ctx, forge.PRCheckoutRequest{
		Target: domain.WorkspaceTarget{ProjectID: project.ID},
		PR:     "404",
	})
	if !errors.Is(err, forge.ErrPRForceSyncRequired) {
		t.Fatalf("expected ErrPRForceSyncRequired when local commits exist, got %v", err)
	}
	if gotSHA := runGit(t, refreshed.WorktreePath, "rev-parse", "HEAD"); gotSHA != localSHA {
		t.Fatalf("expected local commit %s preserved, got %s", localSHA, gotSHA)
	}

	forced, err := a.CheckoutPullRequest(ctx, forge.PRCheckoutRequest{
		Target:    domain.WorkspaceTarget{ProjectID: project.ID},
		PR:        "404",
		ForceSync: true,
	})
	check.NoError(t, err, "force-sync clean worktree with local commits")
	if !forced.Refreshed || runGit(t, forced.WorktreePath, "rev-parse", "HEAD") != v3SHA {
		t.Fatalf("expected force-sync HEAD=%s, got %s", v3SHA, runGit(t, forced.WorktreePath, "rev-parse", "HEAD"))
	}

	check.NoError(t, os.WriteFile(filepath.Join(forced.WorktreePath, "fp.txt"), []byte("uncommitted\n"), 0o644), "dirty worktree")
	_, err = a.CheckoutPullRequest(ctx, forge.PRCheckoutRequest{
		Target:    domain.WorkspaceTarget{ProjectID: project.ID},
		PR:        "404",
		ForceSync: true,
	})
	if err == nil || !strings.Contains(err.Error(), "uncommitted") {
		t.Fatalf("expected dirty worktree refusal even with ForceSync=true, got %v", err)
	}
}
