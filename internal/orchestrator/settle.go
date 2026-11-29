package orchestrator

import (
	"cmp"
	"fmt"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

type threadChange struct {
	proj    *domain.ThreadProjection
	now     time.Time
	driver  domain.ProviderDriverKind
	events  []domain.DomainEvent
	effects []domain.PendingOutboxEffect
}

func (c *threadChange) emit(evType domain.EventType, payload any, runID *domain.RunID, nodeID *domain.NodeID) error {
	ev, err := domain.NewDomainEvent(evType, c.proj.Thread.ID, payload, c.now)
	if err != nil {
		return err
	}
	ev.RunID = runID
	ev.NodeID = nodeID
	ev.Driver = c.driver
	ev.ProviderInstanceID = c.proj.Thread.ProviderInstanceID
	if err := ApplyEvent(c.proj, ev); err != nil {
		return err
	}
	c.events = append(c.events, ev)
	return nil
}

func (c *threadChange) emitItem(item domain.TurnItem) error {
	return c.emit(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{Item: item}, item.RunID, item.NodeID)
}

type workSettlement struct {
	status             domain.RunStatus
	reason             string
	covers             func(*domain.RunID) bool
	endsDelegatedTasks bool
	next               *nextAttempt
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
		appOwned := sub.Origin == domain.SubagentOriginAppOwned
		outlivesRun := appOwned && !s.endsDelegatedTasks
		stillWorking := !appOwned && s.status == domain.RunStatusCompleted
		if outlivesRun || stillWorking {
			untouched[sub.ID] = true
		}
	}

	if s.next != nil {
		untouched[s.next.node] = true
	}

	for _, req := range proj.RuntimeRequests {
		if req.Status != domain.RuntimeRequestPending || !s.covers(req.RunID) {
			continue
		}
		req.Status = domain.RuntimeRequestCancelled
		req.ResolvedAt = &now
		req.Reason = s.reason
		req.ResponseCapability = domain.RuntimeRequestResponseCapability{Type: "not_resumable", Reason: s.reason}
		if err := change.emit(domain.EventRuntimeRequestUpdated, req, req.RunID, &req.NodeID); err != nil {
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
		if err := change.emit(domain.EventMessageUpdated, MessageUpdatedPayload{Message: msg}, msg.RunID, msg.NodeID); err != nil {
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
		active := sub.Status == domain.SubagentStatusPending ||
			sub.Status == domain.SubagentStatusRunning ||
			sub.Status == domain.SubagentStatusWaiting
		if !active || untouched[sub.ID] || !s.covers(sub.RunID) {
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

func settledItemStatus(item domain.TurnItem, status domain.RunStatus) domain.TurnItemStatus {
	switch {
	case item.RequestID != nil:
		return domain.TurnItemStatusCancelled
	case item.Type == domain.TurnItemRunInterruptRequest:
		return domain.TurnItemStatusCompleted
	}
	switch status {
	case domain.RunStatusFailed:
		return domain.TurnItemStatusFailed
	case domain.RunStatusInterrupted:
		return domain.TurnItemStatusInterrupted
	case domain.RunStatusCancelled:
		return domain.TurnItemStatusCancelled
	default:
		return domain.TurnItemStatusCompleted
	}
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
			ID:          domain.NewTurnItemID(),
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
		ID:          domain.NewTurnItemID(),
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

func (e *Engine) concludeRun(change *threadChange, runID domain.RunID, outcome runOutcome) (*subagentCompletionNotice, error) {
	run := findRun(change.proj, runID)
	if run == nil || domain.IsRunTerminal(run.Status) {
		return nil, nil
	}
	stopped := interruptRequested(change.proj, runID)
	if err := settleRun(change, runID, outcome); err != nil {
		return nil, err
	}
	notice := e.buildSubagentNotice(change.proj, outcome.status)
	if outcome.status != domain.RunStatusCompleted && !stopped {
		return notice, holdQueue(change)
	}
	return notice, e.promoteQueue(change)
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
	for _, att := range proj.Attempts {
		if att.ID == *run.ActiveAttemptID {
			return att.ProviderSessionID != nil && *att.ProviderSessionID == sessionID
		}
	}
	return false
}

func cancelQueuedRuns(change *threadChange, cmdID domain.CommandID) error {
	for _, run := range change.proj.Runs {
		if run.Status != domain.RunStatusQueued {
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

func mapRunToProviderTurnStatus(s domain.RunStatus) domain.ProviderTurnStatus {
	switch s {
	case domain.RunStatusFailed:
		return domain.ProviderTurnFailed
	case domain.RunStatusInterrupted:
		return domain.ProviderTurnInterrupted
	case domain.RunStatusCancelled:
		return domain.ProviderTurnCancelled
	default:
		return domain.ProviderTurnCompleted
	}
}
