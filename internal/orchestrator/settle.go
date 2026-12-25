package orchestrator

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/tyk-swe/xocode/internal/domain"
)

type workSettlement struct {
	status domain.RunStatus
	reason string
	covers func(*domain.RunID) bool
	next   *nextAttempt
}

type nextAttempt struct {
	attempt domain.RunAttemptID
	node    domain.NodeID
	message domain.MessageID
}

type settledWork struct {
	turnItems int
	requests  int
	subagents int
}

func onlyRun(runID domain.RunID) func(*domain.RunID) bool {
	return func(candidate *domain.RunID) bool {
		return candidate != nil && *candidate == runID
	}
}

func settleWork(change *threadChange, s workSettlement) (settledWork, error) {
	var settled settledWork
	proj := change.proj
	now := change.now

	untouched := make(map[domain.NodeID]bool)
	for _, sub := range proj.Subagents {
		if sub.Origin == domain.SubagentOriginAppOwned || (s.status == domain.RunStatusCompleted && sub.IsRunning()) {
			untouched[sub.ID] = true
		}
	}
	if s.next != nil {
		untouched[s.next.node] = true
	}

	for _, req := range proj.RuntimeRequests {
		outlives := req.SubagentID != nil && untouched[*req.SubagentID]
		if req.Status != domain.RuntimeRequestPending || outlives || !s.covers(req.RunID) {
			continue
		}
		if s.status == domain.RunStatusCompleted && req.AnswerByMessage() && req.RunID != nil {
			if run := findRun(proj, *req.RunID); run != nil && !run.IsScheduledSession() {
				untouched[req.NodeID] = true
				continue
			}
		}
		if err := cancelRequest(change, req, s.reason); err != nil {
			return settled, err
		}
		settled.requests++
	}

	attemptRuns := make(map[domain.RunAttemptID]domain.RunID, len(proj.Attempts))
	for _, att := range proj.Attempts {
		attemptRuns[att.ID] = att.RunID
		open := att.Status == domain.RunAttemptStatusPending || att.Status == domain.RunAttemptStatusRunning
		continuing := s.next != nil && att.ID == s.next.attempt
		if !open || continuing || !s.covers(&att.RunID) {
			continue
		}
		att.Status = mapRunToAttemptStatus(s.status)
		att.CompletedAt = &now
		if err := change.emit(domain.EventRunAttemptUpdated, att, &att.RunID, &att.RootNodeID); err != nil {
			return settled, err
		}
	}

	for _, turn := range proj.ProviderTurns {
		if turn.Status != domain.ProviderTurnPending && turn.Status != domain.ProviderTurnRunning {
			continue
		}
		var runID *domain.RunID
		if turn.RunAttemptID != nil {
			if id, ok := attemptRuns[*turn.RunAttemptID]; ok {
				runID = &id
			}
		}
		if !s.covers(runID) {
			continue
		}
		turn.Status = mapRunToProviderTurnStatus(s.status)
		turn.CompletedAt = &now
		if err := change.emit(domain.EventProviderTurnUpdated, turn, runID, &turn.NodeID); err != nil {
			return settled, err
		}
	}

	for _, node := range proj.Nodes {
		if !domain.IsWorkActive(node.Status) || untouched[node.ID] || !s.covers(node.RunID) {
			continue
		}
		node.Status = mapRunToNodeStatus(s.status)
		node.CompletedAt = &now
		if err := change.emit(domain.EventNodeUpdated, node, node.RunID, &node.ID); err != nil {
			return settled, err
		}
	}

	for _, msg := range proj.Messages {
		if !msg.Streaming || !s.covers(msg.RunID) {
			continue
		}
		msg.Streaming = false
		msg.UpdatedAt = now
		if err := change.emitMessage(msg, false); err != nil {
			return settled, err
		}
	}

	for _, item := range proj.TurnItems {
		open := item.Status == domain.TurnItemStatusPending ||
			item.Status == domain.TurnItemStatusRunning ||
			item.Status == domain.TurnItemStatusWaiting
		queued := item.Type == domain.TurnItemUserMessage && item.InputIntent == domain.InputIntentQueuedTurn
		delegated := item.SubagentID != nil && untouched[*item.SubagentID]
		delivering := s.next != nil && item.MessageID != nil && *item.MessageID == s.next.message
		if item.RequestID != nil && item.NodeID != nil && untouched[*item.NodeID] {
			continue
		}
		if (!open && !item.Streaming) || queued || delegated || delivering || !s.covers(item.RunID) {
			continue
		}
		if open {
			item.Status = settledItemStatus(item, s.status)
			item.CompletedAt = &now
		}
		item.Streaming = false
		item.UpdatedAt = now
		if err := change.emitItem(item); err != nil {
			return settled, err
		}
		settled.turnItems++
	}

	for _, sub := range proj.Subagents {
		if !sub.IsRunning() || untouched[sub.ID] || !s.covers(sub.RunID) {
			continue
		}
		sub.Status = mapRunToSubagentStatus(s.status)
		sub.CompletedAt = &now
		sub.UpdatedAt = now
		if err := change.emit(domain.EventSubagentUpdated, sub, sub.RunID, &sub.ID); err != nil {
			return settled, err
		}
		settled.subagents++
	}

	return settled, nil
}

func cancelRequest(change *threadChange, req domain.RuntimeRequest, reason string) error {
	req.Status = domain.RuntimeRequestCancelled
	req.ResolvedAt = &change.now
	req.Reason = reason
	req.ResponseCapability = domain.RuntimeRequestResponseCapability{Type: "not_resumable", Reason: reason}
	return change.emit(domain.EventRuntimeRequestUpdated, req, req.RunID, &req.NodeID)
}

func settledItemStatus(item domain.TurnItem, status domain.RunStatus) domain.TurnItemStatus {
	if item.RequestID != nil {
		return domain.TurnItemStatusCancelled
	}
	if item.Type == domain.TurnItemRunInterruptRequest {
		return domain.TurnItemStatusCompleted
	}
	return mapRunStatus(status, domain.TurnItemStatusCompleted, domain.TurnItemStatusInterrupted, domain.TurnItemStatusFailed, domain.TurnItemStatusCancelled)
}

type runOutcome struct {
	status       domain.RunStatus
	reason       string
	recoveryNote string
	failure      *domain.ProviderFailure
}

func settleRun(change *threadChange, runID domain.RunID, outcome runOutcome) error {
	if _, err := settleWork(change, workSettlement{status: outcome.status, reason: outcome.reason, covers: onlyRun(runID)}); err != nil {
		return err
	}
	run := findRun(change.proj, runID)
	if run == nil {
		return fmt.Errorf("%w: %s", ErrRunNotFound, runID)
	}
	settled := *run

	if outcome.failure != nil {
		if err := change.emitItem(errorItem(change, settled, *outcome.failure)); err != nil {
			return err
		}
	}
	if outcome.status == domain.RunStatusInterrupted {
		if err := change.emitItem(domain.TurnItem{
			ID:          domain.TurnItemID(change.id("itm")),
			Type:        domain.TurnItemRunInterruptResult,
			ThreadID:    change.proj.Thread.ID,
			RunID:       &settled.ID,
			NodeID:      settled.RootNodeID,
			Status:      domain.TurnItemStatusInterrupted,
			Reason:      outcome.reason,
			CompletedAt: &change.now,
			UpdatedAt:   change.now,
		}); err != nil {
			return err
		}
	}

	settled.Status = outcome.status
	settled.CompletedAt = &change.now
	settled.QueuePosition = nil
	settled.QueueHeld = false
	settled.RecoveryNote = cmp.Or(outcome.recoveryNote, settled.RecoveryNote)
	return change.emit(domain.EventRunUpdated, settled, &settled.ID, settled.RootNodeID)
}

func errorItem(change *threadChange, run domain.Run, failure domain.ProviderFailure) domain.TurnItem {
	return domain.TurnItem{
		ID:          domain.TurnItemID(change.id("itm")),
		Type:        domain.TurnItemError,
		ThreadID:    change.proj.Thread.ID,
		RunID:       &run.ID,
		NodeID:      run.RootNodeID,
		Status:      domain.TurnItemStatusFailed,
		Failure:     &failure,
		CompletedAt: &change.now,
		UpdatedAt:   change.now,
	}
}

func (p CommandPolicy) concludeRun(change *threadChange, runID domain.RunID, outcome runOutcome) error {
	run := findRun(change.proj, runID)
	if run == nil || domain.IsRunTerminal(run.Status) {
		return nil
	}
	holds := outcome.status != domain.RunStatusCompleted && !run.IsContinuation() && !interruptRequested(change.proj, runID)
	if err := settleRun(change, runID, outcome); err != nil {
		return err
	}
	if outcome.status == domain.RunStatusCompleted {
		return p.afterRunCompleted(change)
	}
	if err := p.pauseGoalOnRunOutcome(change, outcome); err != nil {
		return err
	}
	if holds {
		if err := holdQueue(change); err != nil {
			return err
		}
	}
	if err := p.promoteQueue(change); err != nil {
		return err
	}
	return p.applyPendingSettle(change, outcome.status)
}

func (p CommandPolicy) pauseGoalOnRunOutcome(change *threadChange, outcome runOutcome) error {
	switch outcome.status {
	case domain.RunStatusInterrupted:
		reason := cmp.Or(outcome.reason, "Run interrupted.")
		return p.pauseGoalOnDisruption(change, reason, fmt.Sprintf("Goal paused because the run was interrupted: %s", reason))
	case domain.RunStatusFailed:
		reason := outcome.reason
		if reason == "" && outcome.failure != nil {
			reason = outcome.failure.Message
		}
		reason = cmp.Or(reason, "Run failed.")
		return p.pauseGoalOnDisruption(change, reason, fmt.Sprintf("Goal paused because the run failed: %s", reason))
	case domain.RunStatusCancelled:
		reason := cmp.Or(outcome.reason, "Run cancelled.")
		return p.pauseGoalOnDisruption(change, reason, fmt.Sprintf("Goal paused because the run was cancelled: %s", reason))
	default:
		return nil
	}
}

func (p CommandPolicy) applyPendingSettle(change *threadChange, status domain.RunStatus) error {
	if !change.proj.Thread.PendingSettle {
		return nil
	}
	if status != domain.RunStatusCompleted {
		return change.emit(domain.EventThreadPendingSettleUpdated, ThreadPendingSettleUpdatedPayload{
			PendingSettle: false,
		}, nil, nil)
	}
	return settleWhenIdle(change)
}

func settleWhenIdle(change *threadChange) error {
	if !change.proj.Thread.PendingSettle || change.proj.Thread.Goal.IsActive() || busyReason(change.proj) != "" || slices.ContainsFunc(change.proj.Runs, isQueued) {
		return nil
	}
	for _, w := range change.proj.Thread.BackgroundWaits {
		if w.Awaited {
			return nil
		}
	}
	if err := change.emit(domain.EventThreadPendingSettleUpdated, ThreadPendingSettleUpdatedPayload{
		PendingSettle: false,
	}, nil, nil); err != nil {
		return err
	}
	wasSettled := change.proj.Thread.SettledAt != nil
	now := change.now
	if err := change.emit(domain.EventThreadSettledUpdated, ThreadSettledUpdatedPayload{
		Settled:   true,
		SettledAt: &now,
	}, nil, nil); err != nil {
		return err
	}
	if !wasSettled {
		change.addEffect(change.cmdID, domain.OutboxEffectRequest{Type: domain.EffectProviderSessionDetach, Reason: "Thread settled"})
		change.addEffect(change.cmdID, domain.OutboxEffectRequest{Type: domain.EffectProjectSettleScripts, SettledAt: &now})
	}
	return nil
}

func idleProviderThreads(change *threadChange, covers func(domain.ProviderThread) bool) error {
	for _, pt := range change.proj.ProviderThreads {
		if pt.Status != domain.ProviderThreadActive || !covers(pt) {
			continue
		}
		pt.Status = domain.ProviderThreadIdle
		pt.UpdatedAt = change.now
		if err := change.emit(domain.EventProviderThreadUpdated, pt, nil, nil); err != nil {
			return err
		}
	}
	return nil
}

func runsOnSession(proj *domain.ThreadProjection, run domain.Run, sessionID domain.ProviderSessionID) bool {
	if run.ActiveAttemptID == nil {
		return false
	}
	att := findByID(proj.Attempts, *run.ActiveAttemptID, func(a domain.RunAttempt) domain.RunAttemptID { return a.ID })
	return att != nil && att.ProviderSessionID != nil && *att.ProviderSessionID == sessionID
}

func everyRun(domain.Run) bool { return true }

func cancelQueuedRuns(change *threadChange, cmdID domain.CommandID, covers func(domain.Run) bool) error {
	for _, run := range slices.Clone(change.proj.Runs) {
		if !isQueued(run) || !covers(run) {
			continue
		}
		decision, err := CommandPolicy{}.DecideQueuedRunCancel(*change.proj, domain.QueuedRunCancelCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: domain.CommandID(fmt.Sprintf("%s:%s", cmdID, run.ID)),
				ThreadID:  change.proj.Thread.ID,
				Type:      domain.CmdQueuedRunCancel,
			},
			RunID: run.ID,
		}, change.now)
		if err != nil {
			return err
		}
		*change.proj = decision.Projection
		change.events = append(change.events, decision.Events...)
	}
	return nil
}

func mapRunStatus[T any](s domain.RunStatus, completed, interrupted, failed, cancelled T) T {
	switch s {
	case domain.RunStatusInterrupted:
		return interrupted
	case domain.RunStatusFailed:
		return failed
	case domain.RunStatusCancelled:
		return cancelled
	default:
		return completed
	}
}

func mapSubagentStatus[T any](s domain.SubagentStatus, completed, failed, interrupted, cancelled, fallback T) T {
	switch s {
	case domain.SubagentStatusCompleted:
		return completed
	case domain.SubagentStatusFailed:
		return failed
	case domain.SubagentStatusInterrupted:
		return interrupted
	case domain.SubagentStatusCancelled:
		return cancelled
	default:
		return fallback
	}
}

func mapRunToProviderTurnStatus(s domain.RunStatus) domain.ProviderTurnStatus {
	return mapRunStatus(s, domain.ProviderTurnCompleted, domain.ProviderTurnInterrupted, domain.ProviderTurnFailed, domain.ProviderTurnCancelled)
}

func mapRunToAttemptStatus(s domain.RunStatus) domain.RunAttemptStatus {
	return mapRunStatus(s, domain.RunAttemptStatusCompleted, domain.RunAttemptStatusInterrupted, domain.RunAttemptStatusFailed, domain.RunAttemptStatusCancelled)
}

func mapRunToNodeStatus(s domain.RunStatus) domain.ExecutionNodeStatus {
	return mapRunStatus(s, domain.NodeStatusCompleted, domain.NodeStatusInterrupted, domain.NodeStatusFailed, domain.NodeStatusCancelled)
}

func MapRunToSubagentStatus(s domain.RunStatus) domain.SubagentStatus {
	return mapRunStatus(s, domain.SubagentStatusCompleted, domain.SubagentStatusInterrupted, domain.SubagentStatusFailed, domain.SubagentStatusCancelled)
}

func mapRunToSubagentStatus(s domain.RunStatus) domain.SubagentStatus {
	return MapRunToSubagentStatus(s)
}

func mapSubagentToNodeStatus(s domain.SubagentStatus) domain.ExecutionNodeStatus {
	return mapSubagentStatus(s, domain.NodeStatusCompleted, domain.NodeStatusFailed, domain.NodeStatusInterrupted, domain.NodeStatusCancelled, domain.NodeStatusRunning)
}

func mapSubagentToTurnItemStatus(s domain.SubagentStatus) domain.TurnItemStatus {
	return mapSubagentStatus(s, domain.TurnItemStatusCompleted, domain.TurnItemStatusFailed, domain.TurnItemStatusInterrupted, domain.TurnItemStatusCancelled, domain.TurnItemStatusRunning)
}
