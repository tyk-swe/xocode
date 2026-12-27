package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"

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
	assertScreen(t, m, []string{"Stacked Git action"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Run stacked Git action"}, nil)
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
	assertScreen(t, m, []string{"Created worktree", "thr-pr-55", "/tmp/worktrees/pr-55", "origin/pr/55"}, nil)

	fb.mu.Lock()
	gotCheckout := append([]forge.PRCheckoutRequest(nil), fb.prCheckoutCalls...)
	fb.mu.Unlock()
	if len(gotCheckout) != 1 || gotCheckout[0].PR != "55" {
		t.Fatalf("expected 1 PR checkout call for #55, got %+v", gotCheckout)
	}
}
