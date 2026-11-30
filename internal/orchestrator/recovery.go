package orchestrator

import (
	"context"
	"fmt"

	"github.com/tyk-swe/xocode/internal/domain"
)

// RecoverySummary reports what RecoverOnStartup reconciled after a previous process exit or crash.
type RecoverySummary struct {
	RetiredEffects   int
	RequeuedEffects  int
	SettledThreads   int
	InterruptedRuns  int
	StoppedSessions  int
	ClosedRequests   int
	SettledTurnItems int
	SettledSubagents int
}

const recoveryReason = "Interrupted when the previous xocode process ended."

// RecoverOnStartup enforces V2 Invariant #4 (Honest Crash & Exit Recovery):
//   - Retires unsettled process-bound outbox effects via OutboxStore.ReconcileAfterProcessLoss
//     (never blindly re-sending a prompt).
//   - Requeues running replay-safe effects (e.g. checkpoint.capture, cleanup).
//   - Settles any stale open sessions, runs, attempts, turns, tool items, subagents, and
//     pending runtime requests left open by the previous process.
func (e *Engine) RecoverOnStartup(ctx context.Context) (RecoverySummary, error) {
	now := e.now()
	var summary RecoverySummary

	// 1. Reconcile outbox effects first so dead-process turn/steer/request effects are retired.
	reconcileRes, err := e.store.Outbox().ReconcileAfterProcessLoss(ctx, now)
	if err != nil {
		return summary, fmt.Errorf("recovery: reconcile outbox: %w", err)
	}
	summary.RetiredEffects = reconcileRes.Cancelled
	summary.RequeuedEffects = reconcileRes.Requeued

	// 2. Inspect every non-deleted thread projection and settle any stale live runtime state.
	projections, err := e.store.Projections().ListAllProjections(ctx)
	if err != nil {
		return summary, fmt.Errorf("recovery: list projections: %w", err)
	}

	for _, storedProj := range projections {
		unlock := e.lockThread(storedProj.Thread.ID)
		threadSummary, err := e.recoverThreadLocked(ctx, storedProj.Thread.ID)
		unlock()
		if err != nil {
			return summary, err
		}
		if threadSummary.SettledThreads > 0 {
			summary.SettledThreads += threadSummary.SettledThreads
			summary.InterruptedRuns += threadSummary.InterruptedRuns
			summary.StoppedSessions += threadSummary.StoppedSessions
			summary.ClosedRequests += threadSummary.ClosedRequests
			summary.SettledTurnItems += threadSummary.SettledTurnItems
			summary.SettledSubagents += threadSummary.SettledSubagents
		}
	}

	return summary, nil
}

func (e *Engine) recoverThreadLocked(ctx context.Context, threadID domain.ThreadID) (RecoverySummary, error) {
	var summary RecoverySummary
	proj, ok, err := e.store.Projections().Get(ctx, threadID)
	if err != nil || !ok || proj.Thread.DeletedAt != nil {
		return summary, err
	}

	unsettledEffects, err := e.store.Outbox().ListByThread(ctx, threadID, true)
	if err != nil {
		return summary, fmt.Errorf("recovery: list thread outbox (%s): %w", threadID, err)
	}

	pendingCheckpointByRun := make(map[domain.RunID]bool)
	hasPendingRollback := false
	for _, eff := range unsettledEffects {
		if eff.Request.Type == domain.EffectCheckpointCapture && eff.Request.RunID != nil {
			pendingCheckpointByRun[*eff.Request.RunID] = true
		}
		if eff.Request.Type == domain.EffectProviderThreadRollback {
			hasPendingRollback = true
		}
	}

	change := &threadChange{proj: &proj, now: e.now()}

	// 1. Stop any provider sessions left open from the previous process.
	for _, ps := range proj.ProviderSessions {
		if ps.Status == domain.ProviderSessionStopped || ps.Status == domain.ProviderSessionError {
			continue
		}
		det := domain.ProviderSessionDetached{
			ProviderSessionID: ps.ID,
			DetachedAt:        change.now,
			Reason:            recoveryReason,
		}
		if err := change.emit(domain.EventProviderSessionDetached, det, nil, nil); err != nil {
			return summary, err
		}
		summary.StoppedSessions++
	}

	// 2. Mark active provider threads idle.
	if err := idleProviderThreads(change, func(domain.ProviderThread) bool { return true }); err != nil {
		return summary, err
	}

	// 3. Settle open runs (except RunStatusWaiting that still has a replayable checkpoint.capture effect).
	for _, run := range proj.Runs {
		if !domain.IsRunActive(run.Status) {
			continue
		}
		if run.Status == domain.RunStatusWaiting && pendingCheckpointByRun[run.ID] {
			continue
		}
		run.Status = domain.RunStatusInterrupted
		run.CompletedAt = &change.now
		run.RecoveryNote = recoveryReason
		if err := change.emit(domain.EventRunUpdated, run, &run.ID, run.RootNodeID); err != nil {
			return summary, err
		}
		summary.InterruptedRuns++
	}

	// 4. Settle everything the dead process left open, since live provider callbacks cannot survive it.
	settled, err := settleWork(change, workSettlement{
		status: domain.RunStatusInterrupted,
		reason: recoveryReason,
		covers: func(*domain.RunID) bool { return true },
	})
	if err != nil {
		return summary, err
	}
	summary.ClosedRequests = settled.requests
	summary.SettledTurnItems = settled.turnItems
	summary.SettledSubagents = settled.subagents

	// 5. Clear orphaned rollback request if no replayable rollback effect remains.
	if proj.Thread.RollbackRequestID != nil && !hasPendingRollback {
		payload := CheckpointRollbackFailedPayload{
			RequestID: *proj.Thread.RollbackRequestID,
			Message:   recoveryReason,
		}
		if err := change.emit(domain.EventCheckpointRollbackFailed, payload, nil, nil); err != nil {
			return summary, err
		}
	}

	if err := cancelQueuedRuns(change, domain.NewCommandID(), domain.Run.IsContinuation); err != nil {
		return summary, err
	}
	if err := holdQueue(change); err != nil {
		return summary, err
	}

	if len(change.events) == 0 {
		return summary, nil
	}

	cmdID := domain.NewCommandID()
	_, err = e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmdID,
		Events:      change.events,
		Projections: []domain.ThreadProjection{proj},
	})
	if err != nil {
		return summary, fmt.Errorf("recovery: commit settlement (%s): %w", threadID, err)
	}
	summary.SettledThreads = 1
	return summary, nil
}
