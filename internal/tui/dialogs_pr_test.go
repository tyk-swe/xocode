package tui

import (
	"errors"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
)

func TestPRDialogStackedGitActionHookApprovalAndCheckout(t *testing.T) {
	t.Parallel()

	fb := newFakeBackend()
	calls := 0
	fb.stackedGitFn = func(in forge.StackedGitRequest) (forge.StackedGitResult, error) {
		calls++
		if calls == 1 {
			hooks := []forge.LocalGitHook{{Name: "pre-push", Source: "/repo/.git/hooks/pre-push"}}
			return forge.StackedGitResult{
				Action:          in.Action,
				Outcome:         "approval_required",
				Branch:          "feat/tui-stack",
				UnapprovedHooks: hooks,
				Phases: []forge.StackedPhaseResult{
					{Phase: forge.StackedPhaseBranch, Status: forge.StackedPhaseCompleted, Detail: "created branch feat/tui-stack"},
					{Phase: forge.StackedPhaseCommit, Status: forge.StackedPhaseCompleted, Detail: "abc1234 feat: tui change"},
					{Phase: forge.StackedPhasePush, Status: forge.StackedPhaseBlocked, Detail: "approval required"},
				},
			}, &forge.PushHooksApprovalError{Branch: "feat/tui-stack", Hooks: hooks}
		}
		return forge.StackedGitResult{
			Action:    in.Action,
			Outcome:   "completed",
			Branch:    "feat/tui-stack",
			Pushed:    true,
			PRCreated: true,
			PRURL:     "https://github.com/example/demo/pull/99",
			PRNumber:  99,
			Phases: []forge.StackedPhaseResult{
				{Phase: forge.StackedPhaseBranch, Status: forge.StackedPhaseSkipped, Detail: "using branch feat/tui-stack"},
				{Phase: forge.StackedPhaseCommit, Status: forge.StackedPhaseSkipped, Detail: "working tree clean"},
				{Phase: forge.StackedPhasePush, Status: forge.StackedPhaseCompleted, Detail: "pushed origin/feat/tui-stack"},
				{Phase: forge.StackedPhasePR, Status: forge.StackedPhaseCompleted, Detail: "https://github.com/example/demo/pull/99"},
			},
		}, nil
	}
	fb.prCheckoutFn = func(in forge.PRCheckoutRequest) (forge.PRCheckoutResult, error) {
		return forge.PRCheckoutResult{
			ThreadID:          domain.ThreadID("thr-pr-55"),
			ThreadTitle:       "PR #55: Fork fix",
			WorktreePath:      "/tmp/worktrees/pr-55",
			Branch:            "pr/55",
			Upstream:          "origin/pr/55",
			PRURL:             "https://github.com/example/demo/pull/55",
			PRNumber:          55,
			IsCrossRepository: true,
			Linked:            true,
		}, nil
	}

	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	m = typeText(t, m, "/prs")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Pull requests", "Commit, push, and PR...", "Check out PR into worktree"}, nil)

	m = typeText(t, m, "Commit, push")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Stacked Git action", "Commit, push, and open PR", "Commit and push", "Commit only"}, []string{"commit_push_pr", "commit_push"})
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Stacked Git · Commit, push, and open PR", "Base branch", "PR title", "Draft"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Run stacked Git action", "Commit, push, and open PR", "git add -A"}, nil)
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Approve local push hooks", "/repo/.git/hooks/pre-push"}, nil)
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Stacked Git", "https://github.com/example/demo/pull/99", "push: completed"}, nil)

	fb.mu.Lock()
	gotStacked := append([]forge.StackedGitRequest(nil), fb.stackedGitCalls...)
	fb.mu.Unlock()
	if len(gotStacked) != 2 || gotStacked[0].AllowPushHooks || !gotStacked[1].AllowPushHooks {
		t.Fatalf("expected 2 stacked calls (false then true), got %+v", gotStacked)
	}

	m = sendKey(t, m, press('c', tea.ModCtrl))
	m = typeText(t, m, "/prs")
	m = sendKey(t, m, press(tea.KeyEnter))
	m = typeText(t, m, "Check out PR")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Check out pull request"}, nil)
	m = typeText(t, m, "55")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Created worktree", "thr-pr-55", "/tmp/worktrees/pr-55", "origin/pr/55", "Open PR thread", "Stay here"}, nil)

	m = sendKey(t, m, press(tea.KeyEnter))
	if m.activeThreadID != domain.ThreadID("thr-pr-55") {
		t.Fatalf("expected Open PR thread to select thr-pr-55, got %q", m.activeThreadID)
	}
	if len(m.dialogs) != 0 {
		t.Fatalf("expected dialogs closed after opening PR thread, got %d", len(m.dialogs))
	}

	fb.mu.Lock()
	gotCheckout := append([]forge.PRCheckoutRequest(nil), fb.prCheckoutCalls...)
	fb.mu.Unlock()
	if len(gotCheckout) != 1 || gotCheckout[0].PR != "55" || gotCheckout[0].Source != domain.CreationSourceTUI {
		t.Fatalf("expected 1 TUI PR checkout call for #55, got %+v", gotCheckout)
	}
}

func TestPRDialogStackedGitCommitOnlyAndConfirmationPreviews(t *testing.T) {
	t.Parallel()

	fb := newFakeBackend()
	fb.gitStatus = checkpoint.WorkspaceGitStatus{
		RepoRoot:         "/repo/xocode",
		Branch:           "main",
		BaseBranch:       "main",
		UncommittedFiles: 3,
	}

	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	m = typeText(t, m, "/prs")
	m = sendKey(t, m, press(tea.KeyEnter))
	m = typeText(t, m, "Commit, push")
	m = sendKey(t, m, press(tea.KeyEnter))
	m = typeText(t, m, "Commit only")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Stacked Git · Commit only", "Auto-branch", "Branch", "Commit message"}, []string{"Base branch", "PR title", "Draft"})

	m = sendKey(t, m, press('c', tea.ModCtrl))
	m, _ = m.confirmStackedGit(forge.StackedGitRequest{
		Target:     m.target(),
		Action:     forge.StackedActionCommitPushPR,
		AutoBranch: false,
	})
	assertScreen(t, m, []string{
		"Run stacked Git action",
		"3 uncommitted files",
		"git add -A",
		"will auto-create a new branch from main",
		"Auto-branch: no",
	}, nil)
}

func TestPRDialogStackedGitAndCheckoutFailureRecoveryAndForceSync(t *testing.T) {
	t.Parallel()

	fb := newFakeBackend()
	fb.stackedGitFn = func(in forge.StackedGitRequest) (forge.StackedGitResult, error) {
		return forge.StackedGitResult{}, errors.New("branch rejected")
	}
	checkoutAttempts := 0
	fb.prCheckoutFn = func(in forge.PRCheckoutRequest) (forge.PRCheckoutResult, error) {
		checkoutAttempts++
		if checkoutAttempts == 1 {
			return forge.PRCheckoutResult{}, errors.New("PR not found")
		}
		if !in.ForceSync {
			return forge.PRCheckoutResult{}, &forge.PRForceSyncRequiredError{
				PRNumber:     77,
				WorktreePath: "/tmp/worktrees/pr-77",
				Branch:       "feat/rebased",
			}
		}
		return forge.PRCheckoutResult{
			ThreadID:     domain.ThreadID("thr-pr-77"),
			ThreadTitle:  "PR #77: Rebased",
			WorktreePath: "/tmp/worktrees/pr-77",
			Branch:       "feat/rebased",
			Upstream:     "origin/feat/rebased",
			PRURL:        "https://github.com/example/demo/pull/77",
			PRNumber:     77,
			Refreshed:    true,
			Linked:       true,
		}, nil
	}

	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	stackedReq := forge.StackedGitRequest{
		Target:        m.target(),
		Action:        forge.StackedActionCommitPushPR,
		AutoBranch:    true,
		Branch:        "feat/keep-inputs",
		Base:          "release/v1",
		CommitMessage: "fix: preserve draft",
		PRTitle:       "Preserve stacked inputs",
		Draft:         true,
	}
	m, _ = m.confirmStackedGit(stackedReq)
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Submission failed", "Return to draft"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Stacked Git · Commit, push, and open PR", "feat/keep-inputs", "release/v1", "fix: preserve draft", "Preserve stacked inputs"}, nil)

	m = sendKey(t, m, press('c', tea.ModCtrl))
	m, _ = m.confirmStackedGit(stackedReq)
	m = sendKey(t, m, press(tea.KeyDown))
	next, opCmd := m.Update(press(tea.KeyEnter))
	m = next.(Model)
	m = sendKey(t, m, press(tea.KeyEscape))
	m = drainMsg(t, m, opCmd())
	if len(m.recoveryQueue) != 1 {
		t.Fatalf("expected 1 stacked Git recovery item, got %d", len(m.recoveryQueue))
	}
	assertScreen(t, m, []string{"/recover"}, nil)
	m = typeText(t, m, "/recover")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Recovery queue", "Stacked Git · Commit, push, and open PR"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Stacked Git · Commit, push, and open PR", "feat/keep-inputs"}, nil)
	m = sendKey(t, m, press('c', tea.ModCtrl))

	checkoutReq := forge.PRCheckoutRequest{
		Target: m.target(),
		PR:     "77",
		Branch: "feat/rebased",
		Title:  "Custom PR title",
	}
	m, opCmd = m.runPRCheckout(checkoutReq)
	m = drainMsg(t, m, opCmd())
	assertScreen(t, m, []string{"Submission failed", "Return to draft"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Check out pull request", "77", "feat/rebased", "Custom PR title"}, nil)

	m = sendKey(t, m, press('c', tea.ModCtrl))
	m, opCmd = m.runPRCheckout(checkoutReq)
	m = sendKey(t, m, press(tea.KeyEscape))
	m = drainMsg(t, m, opCmd())
	if len(m.recoveryQueue) != 1 {
		t.Fatalf("expected 1 PR checkout recovery item, got %d", len(m.recoveryQueue))
	}
	m = typeText(t, m, "/recover")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Recovery queue", "Check out PR · 77"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Check out pull request", "77", "feat/rebased", "Custom PR title"}, nil)
	m = sendKey(t, m, press('c', tea.ModCtrl))

	m, opCmd = m.runPRCheckout(checkoutReq)
	m = drainMsg(t, m, opCmd())
	assertScreen(t, m, []string{"Force-sync PR worktree", "Cancel", "Force-sync worktree"}, nil)
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Refreshed worktree", "thr-pr-77", "Open PR thread"}, nil)

	fb.mu.Lock()
	gotCheckout := append([]forge.PRCheckoutRequest(nil), fb.prCheckoutCalls...)
	fb.mu.Unlock()
	if len(gotCheckout) != 4 || !gotCheckout[3].ForceSync {
		t.Fatalf("expected final checkout call to have ForceSync=true, got %+v", gotCheckout)
	}
}
