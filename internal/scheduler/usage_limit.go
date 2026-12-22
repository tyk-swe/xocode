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
		if shell.IsSnoozed(now) {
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
			PermissionCeiling: retryCeiling(proj, run),
			OutputSchema:      run.OutputSchema,
			DispatchMode:      domain.DispatchMode{Type: domain.DispatchStartImmediately},
			CreatedBy:         domain.ActorAgent,
			CreationSource:    domain.CreationSourceSystem,
			UsageLimitRetryOf: run.ID,
		})
	}
}

func retryCeiling(proj domain.ThreadProjection, run domain.Run) *domain.PermissionCeiling {
	for _, attempt := range slices.Backward(proj.Attempts) {
		if attempt.RunID != run.ID || attempt.StartedModes == nil {
			continue
		}
		modes := *attempt.StartedModes
		if limit := run.PermissionCeiling; limit != nil {
			modes.RuntimeMode = domain.StricterRuntimeMode(modes.RuntimeMode, limit.RuntimeMode)
			if limit.InteractionMode == domain.InteractionModePlan {
				modes.InteractionMode = domain.InteractionModePlan
			}
		}
		return new(domain.PermissionCeiling(modes))
	}
	return run.PermissionCeiling
}

func usageLimitRetryDue(proj domain.ThreadProjection, now time.Time) (domain.Run, bool) {
	if proj.Thread.ArchivedAt != nil || proj.Thread.SettledAt != nil ||
		(proj.Thread.SnoozedUntil != nil && proj.Thread.SnoozedUntil.After(now)) ||
		hasPendingRuntimeRequest(proj) {
		return domain.Run{}, false
	}
	run, resetAt, ok := proj.UsageLimitRetry()
	return run, ok && !resetAt.After(now) && now.Sub(resetAt) <= usageLimitMaxOverdue
}

func hasPendingRuntimeRequest(proj domain.ThreadProjection) bool {
	return slices.ContainsFunc(proj.RuntimeRequests, func(req domain.RuntimeRequest) bool {
		return req.Status == domain.RuntimeRequestPending
	})
}
