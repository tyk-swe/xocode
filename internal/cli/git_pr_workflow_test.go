package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/cli"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/server"
	"github.com/tyk-swe/xocode/internal/testkit/check"
)

type cliFakeForge struct {
	prs map[int]forge.PullRequestReadResult
}

func (f *cliFakeForge) Available(context.Context, string) bool { return true }
func (f *cliFakeForge) ReadPR(_ context.Context, _ string, target forge.PullRequestIdentity, _ []string) (forge.PullRequestReadResult, error) {
	if pr, ok := f.prs[target.Number]; ok {
		return pr, nil
	}
	return forge.PullRequestReadResult{}, errors.New("pull request not found")
}
func (f *cliFakeForge) ReadPRs(context.Context, string, forge.PullRequestBatch) ([]forge.PullRequestReadResult, error) {
	return nil, nil
}
func (f *cliFakeForge) ListPRs(context.Context, string, string, string, int) ([]forge.PullRequestSummary, error) {
	return nil, nil
}
func (f *cliFakeForge) CreatePR(_ context.Context, in forge.CreatePRInput) (forge.CreatePRResult, bool, error) {
	return forge.CreatePRResult{
		PullRequestIdentity: forge.PullRequestIdentity{
			Host:       "github.com",
			Repository: "example/cli-demo",
			Number:     77,
			URL:        "https://github.com/example/cli-demo/pull/77",
		},
		HeadBranch: in.Head,
	}, true, nil
}
func (f *cliFakeForge) UpdatePR(context.Context, forge.UpdatePRInput) (forge.PullRequestIdentity, error) {
	return forge.PullRequestIdentity{}, nil
}
func (f *cliFakeForge) ReviewPR(context.Context, forge.ReviewPRInput) (forge.PullRequestIdentity, error) {
	return forge.PullRequestIdentity{}, nil
}
func (f *cliFakeForge) RespondPR(context.Context, string, forge.PullRequestIdentity, string, string, *bool) (bool, *bool, error) {
	return false, nil, nil
}
func (f *cliFakeForge) MergePR(context.Context, forge.MergePRInput) (forge.PullRequestIdentity, *domain.PullRequestState, error) {
	return forge.PullRequestIdentity{}, nil, nil
}
func (f *cliFakeForge) CILogs(context.Context, string, forge.PullRequestIdentity, string, int) ([]forge.CheckLogEntry, error) {
	return nil, nil
}
func (f *cliFakeForge) CIRerun(context.Context, string, forge.PullRequestIdentity, string) ([]forge.RerunCheckEntry, error) {
	return nil, nil
}
func (f *cliFakeForge) ReadIssue(context.Context, string, string) (forge.IssueItem, error) {
	return forge.IssueItem{}, nil
}
func (f *cliFakeForge) ListIssues(context.Context, string, string, string, int) ([]forge.IssueItem, error) {
	return nil, nil
}
func (f *cliFakeForge) CreateIssue(context.Context, string, string, string, []string, []string) (forge.IssueItem, error) {
	return forge.IssueItem{}, nil
}
func (f *cliFakeForge) UpdateIssue(context.Context, string, string, forge.UpdateIssueInput) (forge.IssueItem, error) {
	return forge.IssueItem{}, nil
}
func (f *cliFakeForge) CommentIssue(context.Context, string, string, string, bool) (forge.IssueItem, error) {
	return forge.IssueItem{}, nil
}
func (f *cliFakeForge) SetIssueState(context.Context, string, string, string) (forge.IssueItem, error) {
	return forge.IssueItem{}, nil
}

func startTestServerWithForge(t *testing.T, homeDir string, adapter *mock.Adapter, fakeForge forge.Client) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	srv, err := server.Start(ctx, homeDir,
		app.WithWorkerCount(2),
		app.WithWorkerPollInterval(10*time.Millisecond),
		app.WithExtraAdapters(adapter),
		app.WithForgeClient(fakeForge),
	)
	check.NoError(t, err, "start server")
	t.Cleanup(func() {
		cancel()
		_ = srv.Wait()
	})
}

func runAgainstServer(t *testing.T, homeDir string, args ...string) (string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	root := cli.NewRootCommand(cli.WithStreams(&stdout, &stderr))
	root.SetArgs(append([]string{"--home", homeDir}, args...))
	err := root.ExecuteContext(ctx)
	return stdout.String(), stderr.String(), err
}

func TestCLIGitRunAndPRCheckoutEndToEnd(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "empty.gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	homeDir := t.TempDir()
	base := t.TempDir()
	bareDir := filepath.Join(base, "origin.git")
	repoDir := filepath.Join(base, "repo")
	check.NoError(t, os.MkdirAll(bareDir, 0o755), "mkdir bare")
	check.NoError(t, os.MkdirAll(repoDir, 0o755), "mkdir repo")

	execGit(t, bareDir, "init", "--bare")
	execGit(t, repoDir, "init", "-b", "main")
	execGit(t, repoDir, "config", "user.name", "CLI User")
	execGit(t, repoDir, "config", "user.email", "cli@example.com")
	check.NoError(t, os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello\n"), 0o644), "write readme")
	execGit(t, repoDir, "add", ".")
	execGit(t, repoDir, "commit", "-m", "initial")
	execGit(t, repoDir, "remote", "add", "origin", bareDir)
	execGit(t, repoDir, "push", "-u", "origin", "main")
	execGit(t, bareDir, "symbolic-ref", "HEAD", "refs/heads/main")
	execGit(t, repoDir, "remote", "set-head", "origin", "main")

	peerDir := filepath.Join(base, "peer")
	execGit(t, base, "clone", bareDir, peerDir)
	execGit(t, peerDir, "config", "user.name", "Peer")
	execGit(t, peerDir, "config", "user.email", "peer@example.com")
	execGit(t, peerDir, "checkout", "-b", "feat/review-me")
	check.NoError(t, os.WriteFile(filepath.Join(peerDir, "review.txt"), []byte("review\n"), 0o644), "write review.txt")
	execGit(t, peerDir, "add", "review.txt")
	execGit(t, peerDir, "commit", "-m", "reviewable change")
	execGit(t, peerDir, "push", "-u", "origin", "feat/review-me")

	check.NoError(t, config.Save(config.DefaultConfig(homeDir)), "save config")

	fakeForge := &cliFakeForge{
		prs: map[int]forge.PullRequestReadResult{
			88: {
				PullRequestIdentity: forge.PullRequestIdentity{
					Host:       "github.com",
					Repository: "example/cli-demo",
					Number:     88,
					URL:        "https://github.com/example/cli-demo/pull/88",
				},
				Title:      "CLI checkout PR",
				State:      domain.PullRequestStateOpen,
				HeadBranch: "feat/review-me",
				BaseBranch: "main",
			},
		},
	}
	adapter := mock.New(mock.WithInstanceID("mock"))
	startTestServerWithForge(t, homeDir, adapter, fakeForge)

	_, _, err := runAgainstServer(t, homeDir, "project", "add", repoDir)
	check.NoError(t, err, "project add")

	hooksDir := filepath.Join(repoDir, ".git", "hooks")
	check.NoError(t, os.MkdirAll(hooksDir, 0o755), "mkdir hooks")
	hookPath := filepath.Join(hooksDir, "pre-push")
	check.NoError(t, os.WriteFile(hookPath, []byte("#!/bin/sh\nexit 0\n"), 0o755), "write pre-push")
	if runtime.GOOS != "windows" {
		check.NoError(t, os.Chmod(hookPath, 0o755), "chmod pre-push")
	}

	check.NoError(t, os.WriteFile(filepath.Join(repoDir, "cli-feature.txt"), []byte("hi\n"), 0o644), "write dirty file")

	out, _, err := runAgainstServer(t, homeDir,
		"git", "run", "commit_push_pr",
		"--project", repoDir,
		"--branch", "feat/cli-stacked",
		"--message", "feat: cli stacked commit",
		"--title", "CLI stacked PR",
		"--body", "Opened from xocode git run",
	)
	if err == nil || !strings.Contains(err.Error(), "push hooks require approval") {
		t.Fatalf("expected push hook approval error, got err=%v out=%s", err, out)
	}
	if !strings.Contains(out, "Unapproved push hooks detected") || !strings.Contains(out, "--allow-push-hooks") {
		t.Fatalf("expected hook approval hint in stdout, got:\n%s", out)
	}

	out, _, err = runAgainstServer(t, homeDir,
		"git", "run", "commit_push_pr",
		"--project", repoDir,
		"--title", "CLI stacked PR",
		"--body", "Opened from xocode git run",
		"--allow-push-hooks",
		"--json",
	)
	check.NoError(t, err, "git run with --allow-push-hooks")

	var stackedRes forge.StackedGitResult
	check.NoError(t, json.Unmarshal([]byte(out), &stackedRes), "unmarshal stacked result")
	if stackedRes.Outcome != "completed" || !stackedRes.Pushed || !stackedRes.PRCreated || stackedRes.PRNumber != 77 {
		t.Fatalf("unexpected stacked CLI result: %+v", stackedRes)
	}

	out, _, err = runAgainstServer(t, homeDir, "pr", "checkout", "88", "--project", repoDir, "--json")
	check.NoError(t, err, "pr checkout 88")

	var checkoutRes forge.PRCheckoutResult
	check.NoError(t, json.Unmarshal([]byte(out), &checkoutRes), "unmarshal checkout result")
	if checkoutRes.PRNumber != 88 || checkoutRes.Branch != "feat/review-me" || checkoutRes.Upstream != "origin/feat/review-me" || checkoutRes.WorktreePath == "" {
		t.Fatalf("unexpected pr checkout result: %+v", checkoutRes)
	}
	if _, statErr := os.Stat(filepath.Join(checkoutRes.WorktreePath, "review.txt")); statErr != nil {
		t.Fatalf("expected review.txt in checked-out worktree: %v", statErr)
	}
}
