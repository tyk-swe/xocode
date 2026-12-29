package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

const (
	idleCompactionMinTokens = config.DefaultAutoCompactTokens
	idleCompactionLead      = config.DefaultIdleLeadSeconds * time.Second
)

type CapabilityLookup func(domain.ProviderInstanceID) (domain.ProviderCapabilities, error)

type idleCompactionSkipEntry struct {
	updatedAt time.Time
	minTokens int
}

func WithIdleCompaction(capabilities CapabilityLookup) Option {
	return func(s *Scheduler) { s.capabilities = capabilities }
}

func WithIdleCompactionConfig(fn func() config.CompactionConfig) Option {
	return func(s *Scheduler) { s.compactionConfig = fn }
}

func (s *Scheduler) effectiveCompactionConfig() config.CompactionConfig {
	if s.compactionConfig != nil {
		return s.compactionConfig()
	}
	return config.CompactionConfig{
		AutoCompactTokens: idleCompactionMinTokens,
		IdleMode:          config.IdleCompactionBeforeCacheExpiry,
		IdleLeadSeconds:   new(config.DefaultIdleLeadSeconds),
	}
}

func shellDisqualifiedForIdleCompaction(shell domain.ThreadShell) bool {
	return shell.SettledAt != nil ||
		shell.ArchivedAt != nil ||
		shell.DeletedAt != nil ||
		shell.ActiveRunID != nil ||
		shell.QueuedRunCount > 0 ||
		shell.PendingRuntimeRequest != nil ||
		shell.ActiveBackgroundWaitCount > 0 ||
		shell.RunningTaskCount > 0 ||
		shell.RunningNativeCount > 0
}

func (s *Scheduler) shouldSkipIdleCompaction(threadID domain.ThreadID, updatedAt time.Time, minTokens int) bool {
	s.mu.Lock()
	entry, ok := s.idleCompactionSkips[threadID]
	s.mu.Unlock()
	return ok && entry.updatedAt.Equal(updatedAt) && minTokens >= entry.minTokens
}

func (s *Scheduler) setIdleCompactionSkip(threadID domain.ThreadID, entry idleCompactionSkipEntry) {
	s.mu.Lock()
	if s.idleCompactionSkips == nil {
		s.idleCompactionSkips = map[domain.ThreadID]idleCompactionSkipEntry{}
	}
	s.idleCompactionSkips[threadID] = entry
	s.mu.Unlock()
}

func (s *Scheduler) clearIdleCompactionSkip(threadID domain.ThreadID) {
	s.mu.Lock()
	delete(s.idleCompactionSkips, threadID)
	s.mu.Unlock()
}

func (s *Scheduler) pruneIdleCompactionSkips(seen map[domain.ThreadID]struct{}) {
	s.mu.Lock()
	for id := range s.idleCompactionSkips {
		if _, ok := seen[id]; !ok {
			delete(s.idleCompactionSkips, id)
		}
	}
	s.mu.Unlock()
}

func (s *Scheduler) compactIdleShells(ctx context.Context, shells []domain.ThreadShell, now time.Time, cfg config.CompactionConfig) {
	if cfg.EffectiveIdleMode() != config.IdleCompactionBeforeCacheExpiry {
		return
	}
	minTokens := cfg.EffectiveAutoCompactTokens()
	lead := cfg.EffectiveIdleLead()
	seen := make(map[domain.ThreadID]struct{}, len(shells))
	for _, shell := range shells {
		if ctx.Err() != nil {
			return
		}
		if shell.IsSnoozed(now) || shellDisqualifiedForIdleCompaction(shell) {
			continue
		}
		if shell.PromptCacheExpiresAt == nil || !inCompactionWindow(*shell.PromptCacheExpiresAt, now, lead) || !s.canCompact(shell.ProviderInstanceID) {
			continue
		}
		seen[shell.ID] = struct{}{}
		if s.shouldSkipIdleCompaction(shell.ID, shell.UpdatedAt, minTokens) {
			continue
		}
		proj, found, err := s.store.Projections().Get(ctx, shell.ID)
		if err != nil || !found {
			continue
		}
		run, ok := idleCompactionDueWith(proj, now, minTokens, lead)
		if !ok {
			s.setIdleCompactionSkip(shell.ID, idleCompactionSkipEntry{
				updatedAt: shell.UpdatedAt,
				minTokens: minTokens,
			})
			continue
		}
		if !s.dispatchCompaction(ctx, proj.Thread.ID, run) {
			if ctx.Err() == nil {
				s.setIdleCompactionSkip(shell.ID, idleCompactionSkipEntry{
					updatedAt: shell.UpdatedAt,
					minTokens: minTokens,
				})
			}
			continue
		}
		s.clearIdleCompactionSkip(shell.ID)
	}
	s.pruneIdleCompactionSkips(seen)
}

func (s *Scheduler) TriggerReturnCompaction(threadID domain.ThreadID) {
	if s.capabilities == nil || s.effectiveCompactionConfig().EffectiveIdleMode() != config.IdleCompactionOnReturn {
		return
	}
	s.mu.Lock()
	ctx := s.runCtx
	if ctx == nil || ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		s.CompactOnReturn(ctx, threadID)
	}()
}

func (s *Scheduler) CompactOnReturn(ctx context.Context, threadID domain.ThreadID) bool {
	if s.capabilities == nil {
		return false
	}
	cfg := s.effectiveCompactionConfig()
	if cfg.EffectiveIdleMode() != config.IdleCompactionOnReturn {
		return false
	}
	proj, found, err := s.store.Projections().Get(ctx, threadID)
	if err != nil || !found || !s.canCompact(proj.Thread.ProviderInstanceID) {
		return false
	}
	run, ok := returnCompactionDue(proj, s.clock(), cfg.EffectiveAutoCompactTokens(), cfg.EffectiveIdleLead())
	if !ok {
		return false
	}
	return s.dispatchCompaction(ctx, proj.Thread.ID, run)
}

func (s *Scheduler) dispatchCompaction(ctx context.Context, threadID domain.ThreadID, run domain.Run) bool {
	_, err := s.runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.CommandID("cmd_idle_compact_" + string(run.ID)),
			ThreadID:  threadID,
			Type:      domain.CmdMessageDispatch,
		},
		MessageID:      domain.MessageID("msg_idle_compact_" + string(run.ID)),
		Text:           domain.CompactCommand,
		ModelSelection: &run.ModelSelection,
		DispatchMode:   domain.DispatchMode{Type: domain.DispatchStartImmediately},
		CreatedBy:      domain.ActorSystem,
		CreationSource: domain.CreationSourceSystem,
	})
	if err != nil {
		if errors.Is(err, context.Canceled) && ctx.Err() != nil {
			return false
		}
		slog.WarnContext(ctx, "idle compaction dispatch failed", "thread_id", threadID, "run_id", run.ID, "error", err)
		if s.claimCompactionFailureNotice(run.ID) {
			_ = s.runs.RecordSystemNotice(
				context.WithoutCancel(ctx),
				threadID,
				nil,
				"warning",
				fmt.Sprintf("Automatic idle compaction failed: %v", err),
			)
		}
		return false
	}
	return true
}

func (s *Scheduler) claimCompactionFailureNotice(runID domain.RunID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failedCompactions == nil {
		s.failedCompactions = map[domain.RunID]struct{}{}
	}
	if _, already := s.failedCompactions[runID]; already {
		return false
	}
	s.failedCompactions[runID] = struct{}{}
	return true
}

func (s *Scheduler) canCompact(instanceID domain.ProviderInstanceID) bool {
	caps, err := s.capabilities(instanceID)
	return err == nil && caps.Context.CanCompactContext
}

func inCompactionWindow(expiresAt, now time.Time, lead time.Duration) bool {
	return !now.Before(expiresAt.Add(-lead)) && now.Before(expiresAt)
}

func idleCompactionDue(proj domain.ThreadProjection, now time.Time) (domain.Run, bool) {
	return idleCompactionDueWith(proj, now, idleCompactionMinTokens, idleCompactionLead)
}

func idleCompactionDueWith(proj domain.ThreadProjection, now time.Time, minTokens int, lead time.Duration) (domain.Run, bool) {
	run, ok := quietCompactionCandidate(proj, now, minTokens)
	if !ok {
		return domain.Run{}, false
	}
	usage := proj.ActiveContextUsage()
	return run, usage.PromptCacheExpiresAt != nil && inCompactionWindow(*usage.PromptCacheExpiresAt, now, lead)
}

func returnCompactionDue(proj domain.ThreadProjection, now time.Time, minTokens int, lead time.Duration) (domain.Run, bool) {
	run, ok := quietCompactionCandidate(proj, now, minTokens)
	if !ok {
		return domain.Run{}, false
	}
	usage := proj.ActiveContextUsage()
	if usage.PromptCacheExpiresAt != nil {
		return run, !now.Before(usage.PromptCacheExpiresAt.Add(-lead))
	}
	lastActivity := lastTurnActivity(run, usage)
	return run, !lastActivity.IsZero() && !now.Before(lastActivity.Add(lead))
}

func lastTurnActivity(run domain.Run, usage domain.TokenUsage) time.Time {
	if run.CompletedAt != nil && !run.CompletedAt.IsZero() {
		return *run.CompletedAt
	}
	if !usage.UpdatedAt.IsZero() {
		return usage.UpdatedAt
	}
	if run.StartedAt != nil && !run.StartedAt.IsZero() {
		return *run.StartedAt
	}
	return run.RequestedAt
}

func quietCompactionCandidate(proj domain.ThreadProjection, now time.Time, minTokens int) (domain.Run, bool) {
	thread := proj.Thread
	run, ok := proj.LatestStartedRun()
	if !ok || run.IsScheduledSession() || run.Status != domain.RunStatusCompleted || proj.CompactsContext(run) ||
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
	return run, !busy && usage.UsedTokens >= minTokens
}
