package orchestrator

import (
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

func TestMayBeEligibleForWorktreeCleanupMatchesEvaluateWorktreeCleanup(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	recent := now.Add(-2 * time.Hour)
	old := now.Add(-10 * 24 * time.Hour)
	mergedState := domain.PullRequestStateMerged
	closedState := domain.PullRequestStateClosed
	openState := domain.PullRequestStateOpen

	defaultRule := WorktreeCleanupRule{
		Enabled:           true,
		InactiveAfterDays: 7,
		CleanSettled:      true,
		CleanMergedPR:     true,
		ProtectDirty:      true,
	}

	baseProjection := func(ts time.Time) domain.ThreadProjection {
		tid := domain.NewThreadID()
		return domain.ThreadProjection{
			Thread: domain.AppThread{
				ID:            tid,
				ProjectID:     domain.NewProjectID(),
				Title:         "cleanup candidate",
				WorktreePath:  "/tmp/wt/" + string(tid),
				WorktreeOwned: true,
				CreatedAt:     ts,
				UpdatedAt:     ts,
			},
			UpdatedAt: ts,
		}
	}

	tests := []struct {
		name         string
		build        func() (domain.ThreadProjection, []domain.ThreadLinkedPullRequest, WorktreeCleanupRule)
		wantMayBe    bool
		wantEligible bool
		wantReason   string
	}{
		{
			name: "rule disabled",
			build: func() (domain.ThreadProjection, []domain.ThreadLinkedPullRequest, WorktreeCleanupRule) {
				p := baseProjection(old)
				p.Thread.SettledAt = &old
				r := defaultRule
				r.Enabled = false
				return p, nil, r
			},
			wantMayBe:    false,
			wantEligible: false,
		},
		{
			name: "deleted thread",
			build: func() (domain.ThreadProjection, []domain.ThreadLinkedPullRequest, WorktreeCleanupRule) {
				p := baseProjection(old)
				p.Thread.DeletedAt = &recent
				p.Thread.SettledAt = &old
				return p, nil, defaultRule
			},
			wantMayBe:    false,
			wantEligible: false,
		},
		{
			name: "pinned thread",
			build: func() (domain.ThreadProjection, []domain.ThreadLinkedPullRequest, WorktreeCleanupRule) {
				p := baseProjection(old)
				p.Thread.PinnedAt = &recent
				p.Thread.SettledAt = &old
				return p, nil, defaultRule
			},
			wantMayBe:    false,
			wantEligible: false,
		},
		{
			name: "unowned worktree",
			build: func() (domain.ThreadProjection, []domain.ThreadLinkedPullRequest, WorktreeCleanupRule) {
				p := baseProjection(old)
				p.Thread.WorktreeOwned = false
				p.Thread.SettledAt = &old
				return p, nil, defaultRule
			},
			wantMayBe:    false,
			wantEligible: false,
		},
		{
			name: "already cleaned worktree",
			build: func() (domain.ThreadProjection, []domain.ThreadLinkedPullRequest, WorktreeCleanupRule) {
				p := baseProjection(old)
				p.Thread.WorktreeCleanedAt = &recent
				p.Thread.SettledAt = &old
				return p, nil, defaultRule
			},
			wantMayBe:    false,
			wantEligible: false,
		},
		{
			name: "empty worktree path and no repo worktrees",
			build: func() (domain.ThreadProjection, []domain.ThreadLinkedPullRequest, WorktreeCleanupRule) {
				p := baseProjection(old)
				p.Thread.WorktreePath = "   "
				p.Thread.SettledAt = &old
				return p, nil, defaultRule
			},
			wantMayBe:    false,
			wantEligible: false,
		},
		{
			name: "active run",
			build: func() (domain.ThreadProjection, []domain.ThreadLinkedPullRequest, WorktreeCleanupRule) {
				p := baseProjection(old)
				p.Thread.SettledAt = &old
				p.Runs = []domain.Run{{
					ID:          domain.NewRunID(),
					ThreadID:    p.Thread.ID,
					Ordinal:     1,
					Status:      domain.RunStatusRunning,
					RequestedAt: old,
				}}
				return p, nil, defaultRule
			},
			wantMayBe:    false,
			wantEligible: false,
		},
		{
			name: "queued run",
			build: func() (domain.ThreadProjection, []domain.ThreadLinkedPullRequest, WorktreeCleanupRule) {
				p := baseProjection(old)
				p.Thread.SettledAt = &old
				p.Runs = []domain.Run{{
					ID:          domain.NewRunID(),
					ThreadID:    p.Thread.ID,
					Ordinal:     1,
					Status:      domain.RunStatusQueued,
					RequestedAt: old,
				}}
				return p, nil, defaultRule
			},
			wantMayBe:    false,
			wantEligible: false,
		},
		{
			name: "running task subagent",
			build: func() (domain.ThreadProjection, []domain.ThreadLinkedPullRequest, WorktreeCleanupRule) {
				p := baseProjection(old)
				p.Thread.SettledAt = &old
				childID := domain.NewThreadID()
				p.Subagents = []domain.Subagent{{
					ID:            domain.NewNodeID(),
					ThreadID:      p.Thread.ID,
					Origin:        domain.SubagentOriginAppOwned,
					ChildThreadID: &childID,
					Status:        domain.SubagentStatusRunning,
					UpdatedAt:     recent,
				}}
				return p, nil, defaultRule
			},
			wantMayBe:    false,
			wantEligible: false,
		},
		{
			name: "running native subagent",
			build: func() (domain.ThreadProjection, []domain.ThreadLinkedPullRequest, WorktreeCleanupRule) {
				p := baseProjection(old)
				p.Thread.SettledAt = &old
				p.Subagents = []domain.Subagent{{
					ID:        domain.NewNodeID(),
					ThreadID:  p.Thread.ID,
					Origin:    domain.SubagentOriginProviderNative,
					Status:    domain.SubagentStatusWaiting,
					UpdatedAt: recent,
				}}
				return p, nil, defaultRule
			},
			wantMayBe:    false,
			wantEligible: false,
		},
		{
			name: "pending runtime request",
			build: func() (domain.ThreadProjection, []domain.ThreadLinkedPullRequest, WorktreeCleanupRule) {
				p := baseProjection(old)
				p.Thread.SettledAt = &old
				p.RuntimeRequests = []domain.RuntimeRequest{{
					ID:        domain.NewRuntimeRequestID(),
					ThreadID:  p.Thread.ID,
					Kind:      domain.RequestKindCommand,
					Status:    domain.RuntimeRequestPending,
					CreatedAt: recent,
				}}
				return p, nil, defaultRule
			},
			wantMayBe:    false,
			wantEligible: false,
		},
		{
			name: "active background wait",
			build: func() (domain.ThreadProjection, []domain.ThreadLinkedPullRequest, WorktreeCleanupRule) {
				p := baseProjection(old)
				p.Thread.SettledAt = &old
				p.Thread.BackgroundWaits = []domain.BackgroundWaitTask{{
					TaskID:  string(domain.NewNodeID()),
					Awaited: true,
				}}
				return p, nil, defaultRule
			},
			wantMayBe:    false,
			wantEligible: false,
		},
		{
			name: "active goal",
			build: func() (domain.ThreadProjection, []domain.ThreadLinkedPullRequest, WorktreeCleanupRule) {
				p := baseProjection(old)
				p.Thread.SettledAt = &old
				p.Thread.Goal = &domain.ThreadGoal{
					Criteria:  "finish task",
					Status:    domain.ThreadGoalActive,
					UpdatedAt: recent,
				}
				return p, nil, defaultRule
			},
			wantMayBe:    false,
			wantEligible: false,
		},
		{
			name: "recent activity with no triggers",
			build: func() (domain.ThreadProjection, []domain.ThreadLinkedPullRequest, WorktreeCleanupRule) {
				p := baseProjection(recent)
				return p, nil, defaultRule
			},
			wantMayBe:    false,
			wantEligible: false,
		},
		{
			name: "open pull request does not trigger merged pr cleanup",
			build: func() (domain.ThreadProjection, []domain.ThreadLinkedPullRequest, WorktreeCleanupRule) {
				p := baseProjection(recent)
				prs := []domain.ThreadLinkedPullRequest{{
					Host:       "github.com",
					Repository: "owner/repo",
					Number:     10,
					State:      &openState,
				}}
				return p, prs, defaultRule
			},
			wantMayBe:    false,
			wantEligible: false,
		},
		{
			name: "closed non-merged pull request does not trigger merged pr cleanup",
			build: func() (domain.ThreadProjection, []domain.ThreadLinkedPullRequest, WorktreeCleanupRule) {
				p := baseProjection(recent)
				closedAt := now.Add(-time.Hour)
				prs := []domain.ThreadLinkedPullRequest{{
					Host:       "github.com",
					Repository: "owner/repo",
					Number:     11,
					State:      &closedState,
					ClosedAt:   &closedAt,
				}}
				return p, prs, defaultRule
			},
			wantMayBe:    false,
			wantEligible: false,
		},
		{
			name: "rollback in progress passes pre-filter but is rejected by full evaluation",
			build: func() (domain.ThreadProjection, []domain.ThreadLinkedPullRequest, WorktreeCleanupRule) {
				p := baseProjection(old)
				p.Thread.SettledAt = &old
				cmdID := domain.NewCommandID()
				p.Thread.RollbackRequestID = &cmdID
				return p, nil, defaultRule
			},
			wantMayBe:    true,
			wantEligible: false,
		},
		{
			name: "settled thread",
			build: func() (domain.ThreadProjection, []domain.ThreadLinkedPullRequest, WorktreeCleanupRule) {
				p := baseProjection(recent)
				p.Thread.SettledAt = &recent
				return p, nil, defaultRule
			},
			wantMayBe:    true,
			wantEligible: true,
			wantReason:   "settled",
		},
		{
			name: "inactive thread",
			build: func() (domain.ThreadProjection, []domain.ThreadLinkedPullRequest, WorktreeCleanupRule) {
				p := baseProjection(old)
				return p, nil, defaultRule
			},
			wantMayBe:    true,
			wantEligible: true,
			wantReason:   "inactive",
		},
		{
			name: "repo worktrees only without primary worktree path",
			build: func() (domain.ThreadProjection, []domain.ThreadLinkedPullRequest, WorktreeCleanupRule) {
				p := baseProjection(recent)
				p.Thread.WorktreePath = ""
				p.Thread.RepoWorktrees = []domain.ThreadRepoWorktree{{
					Name:         "app",
					RepoPath:     "/tmp/repo",
					WorktreePath: "/tmp/wt/app",
					Owned:        true,
				}}
				p.Thread.SettledAt = &recent
				return p, nil, defaultRule
			},
			wantMayBe:    true,
			wantEligible: true,
			wantReason:   "settled",
		},
		{
			name: "merged pull request",
			build: func() (domain.ThreadProjection, []domain.ThreadLinkedPullRequest, WorktreeCleanupRule) {
				p := baseProjection(recent)
				mergedAt := now.Add(-time.Hour)
				prs := []domain.ThreadLinkedPullRequest{{
					Host:       "github.com",
					Repository: "owner/repo",
					Number:     42,
					State:      &mergedState,
					MergedAt:   &mergedAt,
				}}
				return p, prs, defaultRule
			},
			wantMayBe:    true,
			wantEligible: true,
			wantReason:   "merged_pr",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			proj, prs, rule := tc.build()
			shell := domain.BuildThreadShell(proj)

			gotMayBe := MayBeEligibleForWorktreeCleanup(shell, prs, rule, now)
			gotReason, gotEligible := EvaluateWorktreeCleanup(proj, prs, rule, now)

			if !gotMayBe && gotEligible {
				t.Fatalf("pre-filter rejected eligible thread: gotReason=%q", gotReason)
			}
			if gotMayBe != tc.wantMayBe {
				t.Fatalf("MayBeEligibleForWorktreeCleanup() = %v, want %v", gotMayBe, tc.wantMayBe)
			}
			if gotEligible != tc.wantEligible || gotReason != tc.wantReason {
				t.Fatalf("EvaluateWorktreeCleanup() = (%q, %v), want (%q, %v)", gotReason, gotEligible, tc.wantReason, tc.wantEligible)
			}
		})
	}
}

func TestMayBeEligibleForWorktreeCleanupMergedPRBetweenUserActivityAndActivityAt(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	userAt := now.Add(-3 * time.Hour)
	mergedAt := now.Add(-2 * time.Hour)
	runCompletedAt := now.Add(-1 * time.Hour)

	tid := domain.NewThreadID()
	proj := domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:            tid,
			ProjectID:     domain.NewProjectID(),
			Title:         "merged pr with later run activity",
			WorktreePath:  "/tmp/wt/" + string(tid),
			WorktreeOwned: true,
			CreatedAt:     userAt,
			UpdatedAt:     userAt,
		},
		Messages: []domain.ConversationMessage{{
			ID:             domain.NewMessageID(),
			ThreadID:       tid,
			Role:           domain.MessageRoleUser,
			Text:           "please merge",
			CreationSource: domain.CreationSourceTUI,
			CreatedAt:      userAt,
			UpdatedAt:      userAt,
		}},
		Runs: []domain.Run{{
			ID:          domain.NewRunID(),
			ThreadID:    tid,
			Ordinal:     1,
			Status:      domain.RunStatusCompleted,
			RequestedAt: userAt,
			CompletedAt: &runCompletedAt,
		}},
		UpdatedAt: runCompletedAt,
	}

	if !proj.UserActivityAt().Before(mergedAt) || !mergedAt.Before(proj.ActivityAt()) {
		t.Fatalf("expected UserActivityAt (%v) < mergedAt (%v) < ActivityAt (%v)",
			proj.UserActivityAt(), mergedAt, proj.ActivityAt())
	}

	mergedState := domain.PullRequestStateMerged
	prs := []domain.ThreadLinkedPullRequest{{
		Host:       "github.com",
		Repository: "owner/repo",
		Number:     77,
		State:      &mergedState,
		MergedAt:   &mergedAt,
	}}
	rule := WorktreeCleanupRule{
		Enabled:           true,
		InactiveAfterDays: 7,
		CleanSettled:      false,
		CleanMergedPR:     true,
		ProtectDirty:      true,
	}

	shell := domain.BuildThreadShell(proj)
	if !MayBeEligibleForWorktreeCleanup(shell, prs, rule, now) {
		t.Fatal("MayBeEligibleForWorktreeCleanup() = false, want true when merged PR terminalAt is between UserActivityAt and ActivityAt")
	}
	reason, eligible := EvaluateWorktreeCleanup(proj, prs, rule, now)
	if !eligible || reason != "merged_pr" {
		t.Fatalf("EvaluateWorktreeCleanup() = (%q, %v), want (%q, true)", reason, eligible, "merged_pr")
	}
}
