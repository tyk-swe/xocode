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

	now := e.now()
	var events []domain.DomainEvent
	appendEv := func(evType domain.EventType, payload any, runID *domain.RunID, nodeID *domain.NodeID) error {
		ev, err := domain.NewDomainEvent(evType, threadID, payload, now)
		if err != nil {
			return err
		}
		ev.RunID = runID
		ev.NodeID = nodeID
		if err := ApplyEvent(&proj, ev); err != nil {
			return err
		}
		events = append(events, ev)
		return nil
	}

	// 1. Stop any provider sessions left open from the previous process.
	for _, ps := range proj.ProviderSessions {
		if ps.Status == domain.ProviderSessionStopped || ps.Status == domain.ProviderSessionError {
			continue
		}
		det := domain.ProviderSessionDetached{
			ProviderSessionID: ps.ID,
			DetachedAt:        now,
			Reason:            recoveryReason,
		}
		if err := appendEv(domain.EventProviderSessionDetached, det, nil, nil); err != nil {
			return summary, err
		}
		summary.StoppedSessions++
	}

	// 2. Mark active provider threads idle.
	for _, pt := range proj.ProviderThreads {
		if pt.Status != domain.ProviderThreadActive {
			continue
		}
		updated := pt
		updated.Status = domain.ProviderThreadIdle
		updated.UpdatedAt = now
		if err := appendEv(domain.EventProviderThreadUpdated, updated, nil, nil); err != nil {
			return summary, err
		}
	}

	// 3. Settle open runs (except RunStatusWaiting that still has a replayable checkpoint.capture effect).
	for _, run := range proj.Runs {
		if !domain.IsRunActive(run.Status) {
			continue
		}
		if run.Status == domain.RunStatusWaiting && pendingCheckpointByRun[run.ID] {
			continue
		}
		updated := run
		updated.Status = domain.RunStatusInterrupted
		updated.CompletedAt = &now
		updated.RecoveryNote = recoveryReason
		rid := updated.ID
		if err := appendEv(domain.EventRunUpdated, updated, &rid, updated.RootNodeID); err != nil {
			return summary, err
		}
		summary.InterruptedRuns++
	}

	// 4. Settle open attempts.
	for _, att := range proj.Attempts {
		if att.Status != domain.RunAttemptStatusPending && att.Status != domain.RunAttemptStatusRunning {
			continue
		}
		updated := att
		updated.Status = domain.RunAttemptStatusInterrupted
		updated.CompletedAt = &now
		rid := updated.RunID
		nid := updated.RootNodeID
		if err := appendEv(domain.EventRunAttemptUpdated, updated, &rid, &nid); err != nil {
			return summary, err
		}
	}

	// 5. Settle open provider turns.
	for _, pt := range proj.ProviderTurns {
		if pt.Status != domain.ProviderTurnPending && pt.Status != domain.ProviderTurnRunning {
			continue
		}
		updated := pt
		updated.Status = domain.ProviderTurnInterrupted
		updated.CompletedAt = &now
		nid := updated.NodeID
		if err := appendEv(domain.EventProviderTurnUpdated, updated, nil, &nid); err != nil {
			return summary, err
		}
	}

	// 6. Settle open execution nodes.
	for _, node := range proj.Nodes {
		if !domain.IsWorkActive(node.Status) {
			continue
		}
		updated := node
		updated.Status = domain.NodeStatusInterrupted
		updated.CompletedAt = &now
		nid := updated.ID
		if err := appendEv(domain.EventNodeUpdated, updated, updated.RunID, &nid); err != nil {
			return summary, err
		}
	}

	// 7. Settle pending runtime requests (live provider callbacks cannot survive process exit).
	for _, req := range proj.RuntimeRequests {
		if req.Status != domain.RuntimeRequestPending {
			continue
		}
		updated := req
		updated.Status = domain.RuntimeRequestCancelled
		updated.ResolvedAt = &now
		updated.Reason = recoveryReason
		updated.ResponseCapability = domain.RuntimeRequestResponseCapability{
			Type:   "not_resumable",
			Reason: recoveryReason,
		}
		nid := updated.NodeID
		if err := appendEv(domain.EventRuntimeRequestUpdated, updated, updated.RunID, &nid); err != nil {
			return summary, err
		}
		summary.ClosedRequests++
	}

	// 8. Settle streaming messages.
	for _, msg := range proj.Messages {
		if !msg.Streaming {
			continue
		}
		updated := msg
		updated.Streaming = false
		updated.UpdatedAt = now
		if err := appendEv(domain.EventMessageUpdated, MessageUpdatedPayload{Message: updated}, updated.RunID, updated.NodeID); err != nil {
			return summary, err
		}
	}

	// 9. Settle open tool calls / streaming turn items.
	for _, item := range proj.TurnItems {
		openStatus := item.Status == domain.TurnItemStatusPending ||
			item.Status == domain.TurnItemStatusRunning ||
			item.Status == domain.TurnItemStatusWaiting
		if !openStatus && !item.Streaming {
			continue
		}
		// Keep queued user messages intact unless they were actively running.
		if item.Type == domain.TurnItemUserMessage && item.InputIntent == domain.InputIntentQueuedTurn {
			continue
		}
		updated := item
		if openStatus {
			updated.Status = domain.TurnItemStatusInterrupted
			updated.CompletedAt = &now
		}
		updated.Streaming = false
		updated.UpdatedAt = now
		if err := appendEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{Item: updated}, updated.RunID, updated.NodeID); err != nil {
			return summary, err
		}
		summary.SettledTurnItems++
	}

	// 10. Settle active subagents.
	for _, sub := range proj.Subagents {
		active := sub.Status == domain.SubagentStatusPending ||
			sub.Status == domain.SubagentStatusRunning ||
			sub.Status == domain.SubagentStatusWaiting
		if !active {
			continue
		}
		updated := sub
		updated.Status = domain.SubagentStatusInterrupted
		updated.CompletedAt = &now
		updated.UpdatedAt = now
		nid := updated.ID
		if err := appendEv(domain.EventSubagentUpdated, updated, updated.RunID, &nid); err != nil {
			return summary, err
		}
		summary.SettledSubagents++
	}

	// 11. Clear orphaned rollback request if no replayable rollback effect remains.
	if proj.Thread.RollbackRequestID != nil && !hasPendingRollback {
		payload := CheckpointRollbackFailedPayload{
			RequestID: *proj.Thread.RollbackRequestID,
			Message:   recoveryReason,
		}
		if err := appendEv(domain.EventCheckpointRollbackFailed, payload, nil, nil); err != nil {
			return summary, err
		}
	}

	if len(events) == 0 {
		return summary, nil
	}

	cmdID := domain.NewCommandID()
	_, err = e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmdID,
		Events:      events,
		Projections: []domain.ThreadProjection{proj},
	})
	if err != nil {
		return summary, fmt.Errorf("recovery: commit settlement (%s): %w", threadID, err)
	}
	summary.SettledThreads = 1
	return summary, nil
}
