package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	defaultInterruptTimeout = 10 * time.Second
	restartReason           = "Restarted to deliver a new message"
)

func decideRestartAttempt(
	proj *domain.ThreadProjection,
	cmdID domain.CommandID,
	runID domain.RunID,
	messageID domain.MessageID,
	model *domain.ModelSelection,
	now time.Time,
) ([]domain.DomainEvent, domain.PendingOutboxEffect, error) {
	var none domain.PendingOutboxEffect
	run := findRun(proj, runID)
	if run == nil || run.ActiveAttemptID == nil {
		return nil, none, fmt.Errorf("%w: %s", ErrRunNotFound, runID)
	}
	restarted := *run
	index := slices.IndexFunc(proj.Attempts, func(attempt domain.RunAttempt) bool {
		return attempt.ID == *restarted.ActiveAttemptID
	})
	if index < 0 {
		return nil, none, fmt.Errorf("%w: attempt %s", ErrRunNotFound, *restarted.ActiveAttemptID)
	}
	previous := proj.Attempts[index]
	threadID := proj.Thread.ID
	attemptID := domain.RunAttemptID(deterministicPrefixedID("att", cmdID, threadID, "restart.attempt"))
	nodeID := domain.NodeID(deterministicPrefixedID("node", cmdID, threadID, "restart.node"))

	var events []domain.DomainEvent
	add := func(slot string, eventType domain.EventType, payload any) error {
		ev, err := newDeterministicEvent(cmdID, slot, eventType, threadID, payload, now)
		if err != nil {
			return err
		}
		ev.RunID = &runID
		if err := ApplyEvent(proj, ev); err != nil {
			return err
		}
		events = append(events, ev)
		return nil
	}

	for i, request := range slices.Clone(proj.RuntimeRequests) {
		if request.Status != domain.RuntimeRequestPending || request.RunID == nil || *request.RunID != runID {
			continue
		}
		request.Status = domain.RuntimeRequestCancelled
		request.ResolvedAt = &now
		request.Reason = restartReason
		request.ResponseCapability = domain.RuntimeRequestResponseCapability{Type: "not_resumable", Reason: restartReason}
		if err := add(fmt.Sprintf("restart.request.%d", i), domain.EventRuntimeRequestUpdated, request); err != nil {
			return nil, none, err
		}
	}

	superseded := previous
	superseded.Status = domain.RunAttemptStatusSuperseded
	superseded.CompletedAt = &now
	if err := add("restart.superseded", domain.EventRunAttemptUpdated, superseded); err != nil {
		return nil, none, err
	}
	if err := add("restart.attempt", domain.EventRunAttemptCreated, domain.RunAttempt{
		ID:                 attemptID,
		RunID:              runID,
		AttemptOrdinal:     previous.AttemptOrdinal + 1,
		RootNodeID:         nodeID,
		ProviderInstanceID: previous.ProviderInstanceID,
		ProviderThreadID:   previous.ProviderThreadID,
		Reason:             domain.RunAttemptSteeringRestart,
		Status:             domain.RunAttemptStatusPending,
		StartedModes: &domain.StartedModes{
			RuntimeMode:     proj.Thread.RuntimeMode,
			InteractionMode: proj.Thread.InteractionMode,
		},
		StartedAt: &now,
	}); err != nil {
		return nil, none, err
	}
	if err := add("restart.node", domain.EventNodeUpdated, domain.ExecutionNode{
		ID:           nodeID,
		ThreadID:     threadID,
		RunID:        &runID,
		RootNodeID:   nodeID,
		Kind:         domain.NodeKindRootTurn,
		Status:       domain.NodeStatusPending,
		CountsForRun: true,
		StartedAt:    &now,
	}); err != nil {
		return nil, none, err
	}
	restarted.ActiveAttemptID = &attemptID
	restarted.RootNodeID = &nodeID
	restarted.Status = domain.RunStatusStarting
	if model != nil && model.InstanceID == restarted.ModelSelection.InstanceID {
		restarted.ModelSelection = *model
	}
	if err := add("restart.run", domain.EventRunUpdated, restarted); err != nil {
		return nil, none, err
	}

	return events, domain.PendingOutboxEffect{
		ID:        domain.EffectID(deterministicPrefixedID("eff", cmdID, threadID, "restart")),
		CommandID: cmdID,
		ThreadID:  threadID,
		Request: domain.OutboxEffectRequest{
			Type:                 domain.EffectProviderTurnRestart,
			RunID:                &runID,
			MessageID:            &messageID,
			InterruptedAttemptID: &previous.ID,
		},
	}, nil
}

func (w *EffectWorker) handleProviderTurnRestart(ctx context.Context, eff domain.OutboxEffect) error {
	proj, ok, err := w.engine.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok || proj.Thread.DeletedAt != nil {
		return err
	}
	target := eff.Request
	if target.RunID == nil || target.MessageID == nil || target.InterruptedAttemptID == nil {
		return fmt.Errorf("provider-turn.restart is missing its target")
	}
	run := findRun(&proj, *target.RunID)
	if run == nil || domain.IsRunTerminal(run.Status) {
		return nil
	}
	if err := w.stopAttemptTurn(ctx, proj, *target.InterruptedAttemptID); err != nil {
		return err
	}
	if err := w.engine.updateThread(ctx, eff.ThreadID, func(change *threadChange) error {
		return closeSupersededWork(change, *target.RunID, *target.MessageID)
	}); err != nil {
		return err
	}
	return w.handleProviderTurnStart(ctx, eff)
}

func (w *EffectWorker) stopAttemptTurn(ctx context.Context, proj domain.ThreadProjection, attemptID domain.RunAttemptID) error {
	index := slices.IndexFunc(proj.ProviderTurns, openTurnOf(attemptID))
	handle, live := w.engine.sessions.GetByThread(proj.Thread.ID)
	if index < 0 || !live {
		return nil
	}
	turn := proj.ProviderTurns[index]
	var providerThread domain.ProviderThread
	if found := findProviderThread(&proj, turn.ProviderThreadID); found != nil {
		providerThread = *found
	}

	stopCtx, cancel := context.WithTimeout(ctx, w.engine.interruptTimeout)
	defer cancel()
	err := handle.InterruptTurn(stopCtx, provider.InterruptTurnInput{ProviderThread: providerThread, ProviderTurnID: turn.ID})
	if err == nil || isNonRetryableInterruptError(err) {
		_, err = w.engine.WaitForCondition(stopCtx, proj.Thread.ID, func(latest domain.ThreadProjection) bool {
			return !slices.ContainsFunc(latest.ProviderTurns, openTurnOf(attemptID))
		})
	}
	if ctx.Err() != nil || errors.Is(err, ErrPersistence) {
		return err
	}
	if err != nil {
		_ = w.engine.sessions.DetachSession(ctx, handle.SessionID())
	}
	return nil
}

func openTurnOf(attemptID domain.RunAttemptID) func(domain.ProviderTurn) bool {
	return func(turn domain.ProviderTurn) bool {
		open := turn.Status == domain.ProviderTurnPending || turn.Status == domain.ProviderTurnRunning
		return open && turn.RunAttemptID != nil && *turn.RunAttemptID == attemptID
	}
}

func closeSupersededWork(change *threadChange, runID domain.RunID, messageID domain.MessageID) error {
	run := findRun(change.proj, runID)
	if run == nil || run.ActiveAttemptID == nil || run.RootNodeID == nil {
		return nil
	}
	_, err := settleWork(change, workSettlement{
		status: domain.RunStatusInterrupted,
		reason: restartReason,
		covers: onlyRun(runID),
		next:   &nextAttempt{attempt: *run.ActiveAttemptID, node: *run.RootNodeID, message: messageID},
	})
	return err
}

func markSteerDelivered(change *threadChange, messageID domain.MessageID) error {
	index := slices.IndexFunc(change.proj.TurnItems, func(item domain.TurnItem) bool {
		return item.Type == domain.TurnItemUserMessage && item.MessageID != nil && *item.MessageID == messageID
	})
	if index < 0 {
		return nil
	}
	item := change.proj.TurnItems[index]
	item.Status = domain.TurnItemStatusCompleted
	item.CompletedAt = &change.now
	item.UpdatedAt = change.now
	return change.emitItem(item)
}

func historyWithoutMessage(proj domain.ThreadProjection, messageID domain.MessageID) domain.ThreadProjection {
	proj.Messages = slices.DeleteFunc(slices.Clone(proj.Messages), func(message domain.ConversationMessage) bool {
		return message.ID == messageID
	})
	proj.TurnItems = slices.DeleteFunc(slices.Clone(proj.TurnItems), func(item domain.TurnItem) bool {
		return item.MessageID != nil && *item.MessageID == messageID
	})
	return proj
}
