package orchestrator

import (
	"context"
	"fmt"

	"github.com/tyk-swe/xocode/internal/domain"
)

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

	if err := e.Workspaces.enqueueLeftoverPurges(ctx); err != nil {
		return summary, fmt.Errorf("recovery: queue purges of deleted threads: %w", err)
	}

	threadIDs, err := e.store.Projections().ListLiveThreadIDs(ctx)
	if err != nil {
		return summary, fmt.Errorf("recovery: list thread ids: %w", err)
	}

	for _, threadID := range threadIDs {
		unlock := e.lockThread(threadID)
		threadSummary, err := e.recoverThreadLocked(ctx, threadID, reconcileRes.RetiredRequests[threadID])
		unlock()
		if err != nil {
			return summary, err
		}
		summary.SettledThreads += threadSummary.SettledThreads
		summary.InterruptedRuns += threadSummary.InterruptedRuns
		summary.StoppedSessions += threadSummary.StoppedSessions
		summary.ClosedRequests += threadSummary.ClosedRequests
		summary.SettledTurnItems += threadSummary.SettledTurnItems
		summary.SettledSubagents += threadSummary.SettledSubagents
	}

	return summary, nil
}

func (e *Engine) recoverThreadLocked(ctx context.Context, threadID domain.ThreadID, retiredRequests []domain.RuntimeRequestID) (RecoverySummary, error) {
	var summary RecoverySummary
	e.evictCachedProjections(threadID)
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
		if eff.Request.Type == domain.EffectCheckpointRollbackFinish || eff.Request.Type == domain.EffectCheckpointRedo {
			hasPendingRollback = true
		}
	}

	change := &threadChange{cmdID: domain.NewCommandID(), proj: &proj, now: e.now()}

	if err := dropBackgroundWaits(change); err != nil {
		return summary, err
	}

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

	if err := idleProviderThreads(change, func(domain.ProviderThread) bool { return true }); err != nil {
		return summary, err
	}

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

	for _, reqID := range retiredRequests {
		req := findByID(change.proj.RuntimeRequests, reqID, func(r domain.RuntimeRequest) domain.RuntimeRequestID { return r.ID })
		if req == nil || req.Status != domain.RuntimeRequestResolved {
			continue
		}
		reason := "Answer delivery not confirmed. " + recoveryReason
		updatedReq := *req
		updatedReq.Status = domain.RuntimeRequestCancelled
		updatedReq.Reason = reason
		if err := change.emit(domain.EventRuntimeRequestUpdated, updatedReq, updatedReq.RunID, &updatedReq.NodeID); err != nil {
			return summary, err
		}
		summary.ClosedRequests++
		for _, item := range change.proj.TurnItems {
			if item.RequestID == nil || *item.RequestID != reqID {
				continue
			}
			item.Status = domain.TurnItemStatusFailed
			item.Reason = reason
			item.UpdatedAt = change.now
			if err := change.emitItem(item); err != nil {
				return summary, err
			}
			break
		}
		if req.RunID != nil {
			if run := findRun(change.proj, *req.RunID); run != nil {
				if err := change.emitItem(errorItem(change, *run, domain.ProviderFailure{
					Class:   domain.FailureClassTransportError,
					Message: reason,
				})); err != nil {
					return summary, err
				}
			}
		}
	}

	if !hasPendingRollback {
		if err := e.Checkpoints.abandonRollback(change, recoveryReason); err != nil {
			return summary, err
		}
	}

	if err := cancelQueuedRuns(change, change.cmdID, func(run domain.Run) bool {
		return run.IsContinuation() || run.GoalContinuation
	}); err != nil {
		return summary, err
	}
	if err := e.policy.pauseGoalOnDisruption(change, recoveryReason, fmt.Sprintf("Goal paused: %s", recoveryReason)); err != nil {
		return summary, err
	}
	if err := holdQueue(change); err != nil {
		return summary, err
	}
	if summary.InterruptedRuns > 0 {
		if err := e.policy.applyPendingSettle(change, domain.RunStatusInterrupted); err != nil {
			return summary, err
		}
	}

	if len(change.events) == 0 {
		return summary, nil
	}

	input := CommitInput{CommandID: &change.cmdID}
	input.include(change)
	_, err = e.sink.Commit(ctx, input)
	if err != nil {
		return summary, fmt.Errorf("recovery: commit settlement (%s): %w", threadID, err)
	}
	summary.SettledThreads = 1
	return summary, nil
}
