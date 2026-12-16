package scheduler

import (
	"context"
	"slices"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
)

const (
	usageLimitContinuationPrompt = "Continue where you left off."
	usageLimitMaxOverdue         = 24 * time.Hour
)

func WithUsageLimitRetry(enabled bool) Option {
	return func(s *Scheduler) { s.usageLimitRetry = enabled }
}

func (s *Scheduler) resumeUsageLimitedRuns(ctx context.Context, now time.Time) {
	shells, err := s.store.Projections().ListShells(ctx, store.ThreadListFilter{})
	if err != nil {
		return
	}
	for _, shell := range shells {
		if ctx.Err() != nil {
			return
		}
		if shell.SnoozedUntil != nil && shell.SnoozedUntil.After(now) {
			continue
		}
		if shell.LastErrorClass != domain.FailureClassUsageLimit {
			continue
		}
		if shell.Status != domain.ShellStatusFailed && !(shell.Status == domain.ShellStatusQueued && shell.HeldQueuedRunCount > 0) {
			continue
		}
		proj, found, err := s.store.Projections().Get(ctx, shell.ID)
		if err != nil || !found {
			continue
		}
		run, ok := usageLimitRetryDue(proj, now)
		if !ok {
			continue
		}
		_, _ = s.runs.SendMessage(ctx, domain.MessageDispatchCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: domain.CommandID("cmd_usage_limit_" + string(run.ID)),
				ThreadID:  proj.Thread.ID,
				Type:      domain.CmdMessageDispatch,
			},
			MessageID:         domain.MessageID("msg_usage_limit_" + string(run.ID)),
			Text:              usageLimitContinuationPrompt,
			ModelSelection:    &run.ModelSelection,
			PermissionCeiling: run.PermissionCeiling,
			OutputSchema:      run.OutputSchema,
			DispatchMode:      domain.DispatchMode{Type: domain.DispatchStartImmediately},
			CreatedBy:         domain.ActorAgent,
			CreationSource:    domain.CreationSourceSystem,
			ResumesUsageLimit: true,
		})
	}
}

func usageLimitRetryDue(proj domain.ThreadProjection, now time.Time) (domain.Run, bool) {
	if proj.Thread.ArchivedAt != nil || proj.Thread.SettledAt != nil ||
		(proj.Thread.SnoozedUntil != nil && proj.Thread.SnoozedUntil.After(now)) ||
		hasPendingRuntimeRequest(proj) {
		return domain.Run{}, false
	}
	run, ok := proj.LatestStartedRun()
	if !ok || run.Status != domain.RunStatusFailed || run.CompletedAt == nil || proj.CompactsContext(run) {
		return domain.Run{}, false
	}
	failure, ok := runFailure(proj, run.ID)
	if !ok || failure.Class != domain.FailureClassUsageLimit || failure.ResetAt == nil {
		return domain.Run{}, false
	}
	resetAt := *failure.ResetAt
	return run, resetAt.After(*run.CompletedAt) && !resetAt.After(now) && now.Sub(resetAt) <= usageLimitMaxOverdue
}

func runFailure(proj domain.ThreadProjection, runID domain.RunID) (domain.ProviderFailure, bool) {
	for _, item := range slices.Backward(proj.TurnItems) {
		if item.Type == domain.TurnItemError && item.RunID != nil && *item.RunID == runID && item.Failure != nil {
			return *item.Failure, true
		}
	}
	return domain.ProviderFailure{}, false
}

func hasPendingRuntimeRequest(proj domain.ThreadProjection) bool {
	return slices.ContainsFunc(proj.RuntimeRequests, func(req domain.RuntimeRequest) bool {
		return req.Status == domain.RuntimeRequestPending
	})
}
