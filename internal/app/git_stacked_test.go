package app_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/testkit/check"
)

type fakeForgeClient struct {
	mu           sync.Mutex
	prs          map[int]forge.PullRequestReadResult
	createdCalls []forge.CreatePRInput
	createErr    error
	createResult *forge.CreatePRResult
	createExists bool
}

func (f *fakeForgeClient) Available(context.Context, string) bool { return true }

func (f *fakeForgeClient) ReadPR(_ context.Context, _ string, target forge.PullRequestIdentity, _ []string) (forge.PullRequestReadResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if pr, ok := f.prs[target.Number]; ok {
		return pr, nil
	}
	return forge.PullRequestReadResult{}, errors.New("pull request not found")
}

func (f *fakeForgeClient) ReadPRs(context.Context, string, forge.PullRequestBatch) ([]forge.PullRequestReadResult, error) {
	return nil, nil
}

func (f *fakeForgeClient) ListPRs(context.Context, string, string, string, int) ([]forge.PullRequestSummary, error) {
	return nil, nil
}

func (f *fakeForgeClient) CreatePR(_ context.Context, in forge.CreatePRInput) (forge.CreatePRResult, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createdCalls = append(f.createdCalls, in)
	if f.createErr != nil {
		return forge.CreatePRResult{}, false, f.createErr
	}
	if f.createResult != nil {
		return *f.createResult, !f.createExists, nil
	}
	return forge.CreatePRResult{
		PullRequestIdentity: forge.PullRequestIdentity{
			Host:       "github.com",
			Repository: "example/demo",
			Number:     42,
			URL:        "https://github.com/example/demo/pull/42",
		},
		HeadBranch: in.Head,
	}, true, nil
}

func (f *fakeForgeClient) UpdatePR(context.Context, forge.UpdatePRInput) (forge.PullRequestIdentity, error) {
	return forge.PullRequestIdentity{}, nil
}

func (f *fakeForgeClient) ReviewPR(context.Context, forge.ReviewPRInput) (forge.PullRequestIdentity, error) {
	return forge.PullRequestIdentity{}, nil
}

func (f *fakeForgeClient) RespondPR(context.Context, string, forge.PullRequestIdentity, string, string, *bool) (bool, *bool, error) {
	return false, nil, nil
}

func (f *fakeForgeClient) MergePR(context.Context, forge.MergePRInput) (forge.PullRequestIdentity, *domain.PullRequestState, error) {
	return forge.PullRequestIdentity{}, nil, nil
}

func (f *fakeForgeClient) CILogs(context.Context, string, forge.PullRequestIdentity, string, int) ([]forge.CheckLogEntry, error) {
	return nil, nil
}

func (f *fakeForgeClient) CIRerun(context.Context, string, forge.PullRequestIdentity, string) ([]forge.RerunCheckEntry, error) {
	return nil, nil
}

func (f *fakeForgeClient) ReadIssue(context.Context, string, string) (forge.IssueItem, error) {
	return forge.IssueItem{}, nil
}

func (f *fakeForgeClient) ListIssues(context.Context, string, string, string, int) ([]forge.IssueItem, error) {
	return nil, nil
}

func (f *fakeForgeClient) CreateIssue(context.Context, string, string, string, []string, []string) (forge.IssueItem, error) {
	return forge.IssueItem{}, nil
}

func (f *fakeForgeClient) UpdateIssue(context.Context, string, string, forge.UpdateIssueInput) (forge.IssueItem, error) {
	return forge.IssueItem{}, nil
}

func (f *fakeForgeClient) CommentIssue(context.Context, string, string, string, bool) (forge.IssueItem, error) {
	return forge.IssueItem{}, nil
}

func (f *fakeForgeClient) SetIssueState(context.Context, string, string, string) (forge.IssueItem, error) {
	return forge.IssueItem{}, nil
}

func initRepoWithOrigin(t *testing.T) (repoDir, bareDir string) {
	t.Helper()
	base := t.TempDir()
	bareDir = filepath.Join(base, "origin.git")
	repoDir = filepath.Join(base, "repo")
	check.NoError(t, os.MkdirAll(bareDir, 0o755), "mkdir bare")
	check.NoError(t, os.MkdirAll(repoDir, 0o755), "mkdir repo")

	runGit(t, bareDir, "init", "--bare")
	runGit(t, repoDir, "init", "-b", "main")
	runGit(t, repoDir, "config", "user.name", "Test User")
	runGit(t, repoDir, "config", "user.email", "test@example.com")
	check.NoError(t, os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello\n"), 0o644), "write readme")
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "initial")
	runGit(t, repoDir, "remote", "add", "origin", bareDir)
	runGit(t, repoDir, "push", "-u", "origin", "main")
	runGit(t, bareDir, "symbolic-ref", "HEAD", "refs/heads/main")
	runGit(t, repoDir, "remote", "set-head", "origin", "main")
	return repoDir, bareDir
}

func TestRunStackedGitActionCommitPushPRAndLink(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "empty.gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	repoDir, bareDir := initRepoWithOrigin(t)
	cfg := config.DefaultConfig(homeDir)
	check.NoError(t, config.Save(cfg), "save config")

	mockAdapter := mock.New(mock.WithInstanceID("mock"))
	mockAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"feat/stacked-workflow"}})
	mockAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"feat: add stacked workflow"}})
	mockAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"TITLE: Add stacked workflow\n\nBODY:\nImplements one-shot commit, push, and PR creation."}})

	fakeForge := &fakeForgeClient{}
	a := openMockApp(t, ctx, homeDir, mockAdapter, app.WithForgeClient(fakeForge))

	project, _, err := a.EnsureProject(ctx, repoDir)
	check.NoError(t, err, "ensure project")

	noWorktree := false
	thread, err := a.CreateThread(ctx, app.CreateThreadInput{
		ProjectID: project.ID,
		Title:     "Stacked PR thread",
		Worktree:  &noWorktree,
	})
	check.NoError(t, err, "create thread")

	check.NoError(t, os.WriteFile(filepath.Join(repoDir, "feature.txt"), []byte("new feature\n"), 0o644), "write dirty file")

	res, err := a.RunStackedGitAction(ctx, forge.StackedGitRequest{
		Target: domain.WorkspaceTarget{ThreadID: thread.Thread.ID},
		Action: forge.StackedActionCommitPushPR,
	})
	check.NoError(t, err, "RunStackedGitAction commit_push_pr")

	if res.Outcome != "completed" {
		t.Fatalf("expected outcome completed, got %q", res.Outcome)
	}
	if !res.BranchCreated || res.Branch == "" || res.Branch == "main" {
		t.Fatalf("expected auto-created feature branch, got created=%v branch=%q", res.BranchCreated, res.Branch)
	}
	if res.CommitSHA == "" || res.CommitMessage == "" {
		t.Fatalf("expected generated commit sha and message, got sha=%q msg=%q", res.CommitSHA, res.CommitMessage)
	}
	if !res.Pushed || !res.PRCreated || !res.PRLinked {
		t.Fatalf("expected pushed, PRCreated, PRLinked true, got %+v", res)
	}
	if res.PRURL != "https://github.com/example/demo/pull/42" || res.PRNumber != 42 {
		t.Fatalf("unexpected PR metadata: %+v", res)
	}
	if len(res.Phases) != 4 {
		t.Fatalf("expected 4 phases, got %+v", res.Phases)
	}
	for i, want := range []forge.StackedPhaseName{forge.StackedPhaseBranch, forge.StackedPhaseCommit, forge.StackedPhasePush, forge.StackedPhasePR} {
		if res.Phases[i].Phase != want || res.Phases[i].Status != forge.StackedPhaseCompleted {
			t.Fatalf("phase %d = %+v, want %s completed", i, res.Phases[i], want)
		}
	}

	remoteRef := runGit(t, bareDir, "rev-parse", "refs/heads/"+res.Branch)
	if remoteRef != res.CommitSHA {
		t.Fatalf("remote branch SHA %s != local commit %s", remoteRef, res.CommitSHA)
	}

	links, err := a.Store().ThreadLinks().ListPullRequests(ctx, thread.Thread.ID)
	check.NoError(t, err, "list linked PRs")
	if len(links) != 1 || links[0].Number != 42 || links[0].URL != res.PRURL {
		t.Fatalf("expected PR #42 linked to thread, got %+v", links)
	}
}

func TestRunStackedGitActionPushHookApprovalGateAndRetry(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "empty.gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	repoDir, bareDir := initRepoWithOrigin(t)
	cfg := config.DefaultConfig(homeDir)
	check.NoError(t, config.Save(cfg), "save config")

	hooksDir := filepath.Join(repoDir, ".git", "hooks")
	check.NoError(t, os.MkdirAll(hooksDir, 0o755), "mkdir hooks")
	marker := filepath.Join(t.TempDir(), "hook-ran")
	hookPath := filepath.Join(hooksDir, "pre-push")
	script := "#!/bin/sh\necho ran > " + marker + "\nexit 0\n"
	check.NoError(t, os.WriteFile(hookPath, []byte(script), 0o755), "write pre-push hook")
	if runtime.GOOS != "windows" {
		check.NoError(t, os.Chmod(hookPath, 0o755), "chmod pre-push")
	}

	mockAdapter := mock.New(mock.WithInstanceID("mock"))
	fakeForge := &fakeForgeClient{}
	a := openMockApp(t, ctx, homeDir, mockAdapter, app.WithForgeClient(fakeForge))

	project, _, err := a.EnsureProject(ctx, repoDir)
	check.NoError(t, err, "ensure project")

	runGit(t, repoDir, "checkout", "-b", "feat/hook-guard")
	check.NoError(t, os.WriteFile(filepath.Join(repoDir, "change.txt"), []byte("hooked\n"), 0o644), "write change")

	blockedRes, err := a.RunStackedGitAction(ctx, forge.StackedGitRequest{
		Target:        domain.WorkspaceTarget{ProjectID: project.ID},
		Action:        forge.StackedActionCommitPush,
		CommitMessage: "chore: test hook guard",
	})
	if !errors.Is(err, forge.ErrPushHooksApprovalRequired) {
		t.Fatalf("expected ErrPushHooksApprovalRequired, got %v", err)
	}
	if blockedRes.Outcome != "approval_required" {
		t.Fatalf("expected outcome approval_required, got %q", blockedRes.Outcome)
	}
	if blockedRes.Pushed {
		t.Fatal("push must not execute when hooks are unapproved")
	}
	if !slices.ContainsFunc(blockedRes.UnapprovedHooks, func(h forge.LocalGitHook) bool {
		return h.Name == "pre-push" && strings.HasSuffix(h.Source, "pre-push")
	}) {
		t.Fatalf("expected pre-push hook in UnapprovedHooks, got %+v", blockedRes.UnapprovedHooks)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatal("pre-push hook executed without approval")
	}
	if out, refErr := runGitAllowErr(bareDir, "show-ref", "--verify", "refs/heads/feat/hook-guard"); refErr == nil {
		t.Fatalf("branch should not exist on remote before approval, got %s", out)
	}

	approvedRes, err := a.RunStackedGitAction(ctx, forge.StackedGitRequest{
		Target:         domain.WorkspaceTarget{ProjectID: project.ID},
		Action:         forge.StackedActionCommitPush,
		AllowPushHooks: true,
	})
	check.NoError(t, err, "retry with AllowPushHooks=true")
	if !approvedRes.Pushed || approvedRes.Outcome != "completed" {
		t.Fatalf("expected completed push after approval, got %+v", approvedRes)
	}
	if _, statErr := os.Stat(marker); statErr != nil && runtime.GOOS != "windows" {
		t.Fatalf("expected approved pre-push hook to run, marker stat err: %v", statErr)
	}
	remoteSHA := runGit(t, bareDir, "rev-parse", "refs/heads/feat/hook-guard")
	if remoteSHA != blockedRes.CommitSHA {
		t.Fatalf("remote SHA %s != committed SHA %s", remoteSHA, blockedRes.CommitSHA)
	}
}

func TestRunStackedGitActionRejectsDirectBasePush(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "empty.gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	repoDir, _ := initRepoWithOrigin(t)
	check.NoError(t, config.Save(config.DefaultConfig(homeDir)), "save config")

	a := openMockApp(t, ctx, homeDir, mock.New(mock.WithInstanceID("mock")))
	project, _, err := a.EnsureProject(ctx, repoDir)
	check.NoError(t, err, "ensure project")

	check.NoError(t, os.WriteFile(filepath.Join(repoDir, "base.txt"), []byte("oops\n"), 0o644), "write file")

	res, err := a.RunStackedGitAction(ctx, forge.StackedGitRequest{
		Target:        domain.WorkspaceTarget{ProjectID: project.ID},
		Action:        forge.StackedActionCommitPush,
		CommitMessage: "chore: direct on main",
	})
	if err == nil || !strings.Contains(err.Error(), "protected base branch") {
		t.Fatalf("expected protected base branch error, got %v", err)
	}
	if res.Outcome != "partial" || res.Pushed {
		t.Fatalf("expected partial outcome with Pushed=false, got %+v", res)
	}
}

func runGitAllowErr(dir string, args ...string) (string, error) {
	cmd := execCommandGit(dir, args...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}
