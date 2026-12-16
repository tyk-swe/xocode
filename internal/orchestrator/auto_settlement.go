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
	terminal := make([]time.Time, 0, len(prs))
	for _, pr := range prs {
		at := pullRequestTerminalAt(pr)
		if at == nil {
			return time.Time{}, false
		}
		terminal = append(terminal, *at)
	}
	if len(terminal) == 0 {
		return time.Time{}, false
	}
	return slices.MaxFunc(terminal, time.Time.Compare), true
}

func autoSettlementBlocked(proj domain.ThreadProjection, prs []domain.ThreadLinkedPullRequest) bool {
	thread := proj.Thread
	if thread.SettledAt != nil || thread.ArchivedAt != nil || thread.DeletedAt != nil ||
		thread.PinnedAt != nil || thread.AutoSettleDisabledAt != nil || busyReason(&proj) != "" {
		return true
	}
	return slices.ContainsFunc(proj.Runs, isQueued) ||
		slices.ContainsFunc(proj.RuntimeRequests, func(req domain.RuntimeRequest) bool { return req.Status == domain.RuntimeRequestPending }) ||
		slices.ContainsFunc(thread.BackgroundWaits, func(wait domain.BackgroundWaitTask) bool { return wait.Awaited }) ||
		slices.ContainsFunc(prs, func(pr domain.ThreadLinkedPullRequest) bool { return pr.Watching })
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
	b.addEffect(b.cmdID, domain.OutboxEffectRequest{Type: domain.EffectProjectSettleScripts, SettledAt: &settledAt})
	return b.result(), nil
}
