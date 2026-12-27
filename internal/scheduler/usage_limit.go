package scheduler

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

const (
	usageLimitContinuationPrompt = "Continue where you left off."
	usageLimitMaxOverdue         = 24 * time.Hour
	usageLimitFailoverCooldown   = time.Minute
)

type failoverCacheVersion struct {
	epoch          uint64
	quotaVersion   uint64
	projectVersion uint64
}

type usageLimitWaitEntry struct {
	updatedAt         time.Time
	hasResetAt        bool
	resetAt           time.Time
	nextFailoverCheck time.Time
	failoverVersion   failoverCacheVersion
}

type failoverTickKey struct {
	projectID   domain.ProjectID
	instanceID  domain.ProviderInstanceID
	model       string
	optionsJSON string
}

type failoverTickResult struct {
	selection domain.ModelSelection
	notice    string
	ok        bool
}

func WithUsageLimitRetry(enabled bool) Option {
	return func(s *Scheduler) { s.usageLimitRetry = enabled }
}

func (s *Scheduler) InvalidateUsageLimitFailoverCache() {
	s.failoverEpoch.Add(1)
}

func (s *Scheduler) currentFailoverVersion() failoverCacheVersion {
	version := failoverCacheVersion{epoch: s.failoverEpoch.Load()}
	if s.store != nil {
		version.quotaVersion = s.store.QuotaVersion()
		version.projectVersion = s.store.ProjectVersion()
	}
	return version
}

func (s *Scheduler) shouldSkipUsageLimitShell(
	threadID domain.ThreadID,
	updatedAt time.Time,
	now time.Time,
	version failoverCacheVersion,
) bool {
	s.mu.Lock()
	entry, ok := s.usageLimitWaits[threadID]
	s.mu.Unlock()
	if !ok || !entry.updatedAt.Equal(updatedAt) {
		return false
	}
	if !entry.hasResetAt {
		return true
	}
	if !entry.resetAt.After(now) {
		return false
	}
	if s.usageLimitFailover == nil {
		return true
	}
	return entry.failoverVersion == version && now.Before(entry.nextFailoverCheck)
}

func (s *Scheduler) setUsageLimitWait(threadID domain.ThreadID, entry usageLimitWaitEntry) {
	s.mu.Lock()
	s.usageLimitWaits[threadID] = entry
	s.mu.Unlock()
}

func (s *Scheduler) clearUsageLimitWait(threadID domain.ThreadID) {
	s.mu.Lock()
	delete(s.usageLimitWaits, threadID)
	s.mu.Unlock()
}

func (s *Scheduler) pruneUsageLimitWaits(seen map[domain.ThreadID]struct{}) {
	s.mu.Lock()
	for id := range s.usageLimitWaits {
		if _, ok := seen[id]; !ok {
			delete(s.usageLimitWaits, id)
		}
	}
	s.mu.Unlock()
}

func makeFailoverTickKey(projectID domain.ProjectID, primary domain.ModelSelection) failoverTickKey {
	key := failoverTickKey{
		projectID:  projectID,
		instanceID: primary.InstanceID,
		model:      primary.Model,
	}
	if len(primary.Options) > 0 {
		if raw, err := json.Marshal(primary.Options); err == nil {
			key.optionsJSON = string(raw)
		}
	}
	return key
}

func (s *Scheduler) recordSystemNotice(ctx context.Context, threadID domain.ThreadID, runID *domain.RunID, severity, text string) {
	if text == "" {
		return
	}
	recorder, ok := s.threads.(systemNoticeRecorder)
	if !ok {
		return
	}
	_ = recorder.RecordSystemNotice(ctx, threadID, runID, severity, text)
}

func (s *Scheduler) resumeUsageLimitedShells(ctx context.Context, shells []domain.ThreadShell, now time.Time) {
	version := s.currentFailoverVersion()
	seen := make(map[domain.ThreadID]struct{}, len(shells))
	tickFailovers := make(map[failoverTickKey]failoverTickResult)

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
		seen[shell.ID] = struct{}{}
		if s.shouldSkipUsageLimitShell(shell.ID, shell.UpdatedAt, now, version) {
			continue
		}
		proj, found, err := s.store.Projections().Get(ctx, shell.ID)
		if err != nil || !found {
			continue
		}
		run, resetAt, ok := usageLimitPending(proj, now)
		if !ok {
			s.setUsageLimitWait(shell.ID, usageLimitWaitEntry{updatedAt: shell.UpdatedAt})
			continue
		}
		selection := run.ModelSelection
		allowProviderOverride := false
		var fallbackNotice string
		if resetAt.After(now) {
			if s.usageLimitFailover == nil {
				s.setUsageLimitWait(shell.ID, usageLimitWaitEntry{
					updatedAt:  shell.UpdatedAt,
					hasResetAt: true,
					resetAt:    resetAt,
				})
				continue
			}
			key := makeFailoverTickKey(proj.Thread.ProjectID, run.ModelSelection)
			fb, checked := tickFailovers[key]
			if !checked {
				fbSel, notice, ok := s.usageLimitFailover(ctx, proj.Thread.ProjectID, run.ModelSelection, now)
				fb = failoverTickResult{selection: fbSel, notice: notice, ok: ok}
				tickFailovers[key] = fb
			}
			if !fb.ok {
				s.setUsageLimitWait(shell.ID, usageLimitWaitEntry{
					updatedAt:         shell.UpdatedAt,
					hasResetAt:        true,
					resetAt:           resetAt,
					nextFailoverCheck: now.Add(usageLimitFailoverCooldown),
					failoverVersion:   version,
				})
				continue
			}
			selection = fb.selection
			allowProviderOverride = fb.selection.InstanceID != proj.Thread.ProviderInstanceID
			fallbackNotice = fb.notice
		} else if now.Sub(resetAt) > usageLimitMaxOverdue {
			s.setUsageLimitWait(shell.ID, usageLimitWaitEntry{updatedAt: shell.UpdatedAt})
			continue
		}
		s.clearUsageLimitWait(shell.ID)
		res, err := s.runs.SendMessage(ctx, domain.MessageDispatchCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: domain.CommandID("cmd_usage_limit_" + string(run.ID)),
				ThreadID:  proj.Thread.ID,
				Type:      domain.CmdMessageDispatch,
			},
			MessageID:             domain.MessageID("msg_usage_limit_" + string(run.ID)),
			Text:                  usageLimitContinuationPrompt,
			ModelSelection:        &selection,
			AllowProviderOverride: allowProviderOverride,
			PermissionCeiling:     retryCeiling(proj, run),
			OutputSchema:          run.OutputSchema,
			DispatchMode:          domain.DispatchMode{Type: domain.DispatchStartImmediately},
			CreatedBy:             domain.ActorAgent,
			CreationSource:        domain.CreationSourceSystem,
			UsageLimitRetryOf:     run.ID,
		})
		if err == nil && !res.Duplicate && fallbackNotice != "" {
			s.recordSystemNotice(ctx, proj.Thread.ID, nil, "warning", fallbackNotice)
		}
	}
	s.pruneUsageLimitWaits(seen)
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

func usageLimitPending(proj domain.ThreadProjection, now time.Time) (domain.Run, time.Time, bool) {
	if proj.Thread.ArchivedAt != nil || proj.Thread.SettledAt != nil ||
		(proj.Thread.SnoozedUntil != nil && proj.Thread.SnoozedUntil.After(now)) ||
		hasPendingRuntimeRequest(proj) {
		return domain.Run{}, time.Time{}, false
	}
	return proj.UsageLimitRetry()
}

func usageLimitRetryDue(proj domain.ThreadProjection, now time.Time) (domain.Run, bool) {
	run, resetAt, ok := usageLimitPending(proj, now)
	return run, ok && !resetAt.After(now) && now.Sub(resetAt) <= usageLimitMaxOverdue
}

func hasPendingRuntimeRequest(proj domain.ThreadProjection) bool {
	return slices.ContainsFunc(proj.RuntimeRequests, func(req domain.RuntimeRequest) bool {
		return req.Status == domain.RuntimeRequestPending
	})
}
