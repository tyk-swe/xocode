package scheduler

import (
	"context"
	"slices"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
)

const (
	idleCompactionMinTokens = 100_000
	idleCompactionLead      = 2 * time.Minute
)

type CapabilityLookup func(domain.ProviderInstanceID) (domain.ProviderCapabilities, error)

func WithIdleCompaction(capabilities CapabilityLookup) Option {
	return func(s *Scheduler) { s.capabilities = capabilities }
}

func (s *Scheduler) compactIdleThreads(ctx context.Context, now time.Time) {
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
		if shell.PromptCacheExpiresAt == nil || !inCompactionWindow(*shell.PromptCacheExpiresAt, now) || !s.canCompact(shell.ProviderInstanceID) {
			continue
		}
		proj, found, err := s.store.Projections().Get(ctx, shell.ID)
		if err != nil || !found {
			continue
		}
		run, ok := idleCompactionDue(proj, now)
		if !ok {
			continue
		}
		_, _ = s.runs.SendMessage(ctx, domain.MessageDispatchCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: domain.CommandID("cmd_idle_compact_" + string(run.ID)),
				ThreadID:  proj.Thread.ID,
				Type:      domain.CmdMessageDispatch,
			},
			MessageID:      domain.MessageID("msg_idle_compact_" + string(run.ID)),
			Text:           domain.CompactCommand,
			ModelSelection: &run.ModelSelection,
			DispatchMode:   domain.DispatchMode{Type: domain.DispatchStartImmediately},
			CreatedBy:      domain.ActorSystem,
			CreationSource: domain.CreationSourceSystem,
		})
	}
}

func (s *Scheduler) canCompact(instanceID domain.ProviderInstanceID) bool {
	caps, err := s.capabilities(instanceID)
	return err == nil && caps.Context.CanCompactContext
}

func inCompactionWindow(expiresAt, now time.Time) bool {
	return !now.Before(expiresAt.Add(-idleCompactionLead)) && now.Before(expiresAt)
}

func idleCompactionDue(proj domain.ThreadProjection, now time.Time) (domain.Run, bool) {
	thread := proj.Thread
	run, ok := proj.LatestStartedRun()
	if !ok || run.Status != domain.RunStatusCompleted || proj.CompactsContext(run) ||
		thread.SettledAt != nil || thread.ArchivedAt != nil || thread.DeletedAt != nil ||
		(thread.SnoozedUntil != nil && thread.SnoozedUntil.After(now)) ||
		run.ProviderInstanceID != thread.ProviderInstanceID ||
		run.ProviderThreadID == nil || thread.ActiveProviderThreadID == nil || *run.ProviderThreadID != *thread.ActiveProviderThreadID {
		return domain.Run{}, false
	}
	busy := slices.ContainsFunc(proj.Runs, func(r domain.Run) bool { return domain.IsRunActive(r.Status) || r.Status == domain.RunStatusQueued }) ||
		slices.ContainsFunc(proj.RuntimeRequests, func(req domain.RuntimeRequest) bool { return req.Status == domain.RuntimeRequestPending }) ||
		slices.ContainsFunc(thread.BackgroundWaits, func(wait domain.BackgroundWaitTask) bool { return wait.Awaited }) ||
		slices.ContainsFunc(proj.TurnItems, func(item domain.TurnItem) bool {
			return item.Type == domain.TurnItemProposedPlan && item.Status != domain.TurnItemStatusCancelled && item.RunID != nil && *item.RunID == run.ID
		}) ||
		len(proj.RunningSubagents()) > 0
	usage := proj.ActiveContextUsage()
	return run, !busy && usage.UsedTokens >= idleCompactionMinTokens &&
		usage.PromptCacheExpiresAt != nil && inCompactionWindow(*usage.PromptCacheExpiresAt, now)
}
