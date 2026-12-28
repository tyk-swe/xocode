package orchestrator

import (
	"slices"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

func pullRequestTerminalAt(pr domain.ThreadLinkedPullRequest) *time.Time {
	if pr.State == nil {
		return nil
	}
	switch *pr.State {
	case domain.PullRequestStateMerged:
		return pr.MergedAt
	case domain.PullRequestStateClosed:
		return pr.ClosedAt
	}
	return nil
}

func pullRequestsTerminalAt(prs []domain.ThreadLinkedPullRequest) (time.Time, bool) {
	eligible := make([]bool, len(prs))
	for i, pr := range prs {
		at := pullRequestTerminalAt(pr)
		if at == nil {
			return time.Time{}, false
		}
		eligible[i] = pr.Source != domain.PRLinkAgent && (pr.LinkedAt == nil || !at.Before(*pr.LinkedAt))
	}
	for _, stack := range domain.PullRequestStacks(prs) {
		if slices.ContainsFunc(stack, func(i int) bool { return eligible[i] }) {
			for _, i := range stack {
				eligible[i] = true
			}
		}
	}
	var latest time.Time
	for i, pr := range prs {
		if !eligible[i] {
			continue
		}
		at := pullRequestTerminalAt(pr)
		if at.After(latest) && (pr.LinkedAt == nil || !at.Before(*pr.LinkedAt)) {
			latest = *at
		}
	}
	return latest, !latest.IsZero()
}

func autoSettlementBlocked(proj domain.ThreadProjection, prs []domain.ThreadLinkedPullRequest) bool {
	thread := proj.Thread
	if thread.SettledAt != nil || thread.ArchivedAt != nil || thread.DeletedAt != nil ||
		thread.PinnedAt != nil || thread.AutoSettleDisabledAt != nil || thread.Goal.IsActive() || busyReason(&proj) != "" {
		return true
	}
	return slices.ContainsFunc(proj.Runs, isQueued) ||
		slices.ContainsFunc(proj.RuntimeRequests, func(req domain.RuntimeRequest) bool { return req.Status == domain.RuntimeRequestPending }) ||
		slices.ContainsFunc(thread.BackgroundWaits, func(wait domain.BackgroundWaitTask) bool { return wait.Awaited }) ||
		slices.ContainsFunc(prs, func(pr domain.ThreadLinkedPullRequest) bool { return pr.Watching })
}

func autoSettlementShellBlocked(shell domain.ThreadShell, prs []domain.ThreadLinkedPullRequest) bool {
	if shell.Settled || shell.SettledAt != nil || shell.ArchivedAt != nil || shell.DeletedAt != nil ||
		shell.Pinned || shell.PinnedAt != nil || shell.AutoSettleDisabled || shell.AutoSettleDisabledAt != nil ||
		shell.Goal.IsActive() || shell.ActiveRunID != nil || shell.QueuedRunCount > 0 ||
		shell.RunningTaskCount > 0 || shell.RunningNativeCount > 0 ||
		shell.PendingRuntimeRequest != nil || shell.ActiveBackgroundWaitCount > 0 {
		return true
	}
	return slices.ContainsFunc(prs, func(pr domain.ThreadLinkedPullRequest) bool { return pr.Watching })
}

func EvaluateAutoSettlementShell(shell domain.ThreadShell, cmd domain.ThreadAutoSettleCommand, now time.Time) bool {
	if autoSettlementShellBlocked(shell, cmd.PullRequests) || cmd.KeepThreadsWithPullRequests && len(cmd.PullRequests) > 0 {
		return false
	}
	if cmd.SettleOnPullRequestTerminal && len(cmd.PullRequests) > 0 {
		if _, ok := pullRequestsTerminalAt(cmd.PullRequests); ok {
			return true
		}
	}
	return shell.ActivityAt.Add(time.Duration(cmd.InactivityDays * float64(24*time.Hour))).Before(now)
}

func EvaluateAutoSettlement(proj domain.ThreadProjection, cmd domain.ThreadAutoSettleCommand, now time.Time) bool {
	if autoSettlementBlocked(proj, cmd.PullRequests) || cmd.KeepThreadsWithPullRequests && len(cmd.PullRequests) > 0 {
		return false
	}
	if terminalAt, ok := pullRequestsTerminalAt(cmd.PullRequests); ok && cmd.SettleOnPullRequestTerminal && !terminalAt.Before(proj.UserActivityAt()) {
		return true
	}
	return proj.ActivityAt().Add(time.Duration(cmd.InactivityDays * float64(24*time.Hour))).Before(now)
}

func (CommandPolicy) DecideThreadAutoSettleSet(
	proj domain.ThreadProjection,
	cmd domain.ThreadAutoSettleSetCommand,
	now time.Time,
) (CommandDecision, error) {
	if err := liveThread(proj); err != nil {
		return CommandDecision{}, err
	}
	b := newThreadChange(proj, cmd.CommandID, now)
	payload := ThreadAutoSettleUpdatedPayload{Disabled: cmd.Disabled, DisabledAt: optionalEventTime(cmd.Disabled, nil, now)}
	if err := b.emitAt("thread.auto-settle", domain.EventThreadAutoSettleUpdated, payload, nil, nil); err != nil {
		return CommandDecision{}, err
	}
	return b.result(), nil
}

func (CommandPolicy) DecideThreadAutoSettle(
	proj domain.ThreadProjection,
	cmd domain.ThreadAutoSettleCommand,
	now time.Time,
) (CommandDecision, error) {
	if err := liveThread(proj); err != nil {
		return CommandDecision{}, err
	}
	b := newThreadChange(proj, cmd.CommandID, now)
	if !EvaluateAutoSettlement(*b.proj, cmd, now) {
		return b.result(), nil
	}
	payload := ThreadSettledUpdatedPayload{Settled: true, SettledAt: &now}
	if err := b.emitAt("thread.settled", domain.EventThreadSettledUpdated, payload, nil, nil); err != nil {
		return CommandDecision{}, err
	}
	settledAt := now
	b.addEffect(b.cmdID, domain.OutboxEffectRequest{Type: domain.EffectProviderSessionDetach, Reason: "Thread settled"})
	b.addEffect(b.cmdID, domain.OutboxEffectRequest{Type: domain.EffectProjectSettleScripts, SettledAt: &settledAt})
	return b.result(), nil
}
