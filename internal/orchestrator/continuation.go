package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

const continuationNotice = "Continuing after background work finished"

func isPendingContinuation(run domain.Run) bool {
	return run.IsContinuation() && !domain.IsRunTerminal(run.Status)
}

func (e *Engine) requestContinuation(change *threadChange, sessionID domain.ProviderSessionID) error {
	proj, now := change.proj, change.now
	if proj.Thread.DeletedAt != nil || proj.Thread.ArchivedAt != nil || slices.ContainsFunc(proj.Runs, isPendingContinuation) {
		return nil
	}
	if active := e.policy.ActiveRun(proj); active != nil && active.Status != domain.RunStatusWaiting {
		return nil
	}
	earlier, known := lastAttemptOnSession(proj, sessionID)
	if !known {
		return nil
	}

	runID := domain.NewRunID()
	messageID := domain.NewMessageID()
	position := headQueuePosition(proj)
	run := domain.Run{
		ID:                 runID,
		ThreadID:           proj.Thread.ID,
		Ordinal:            nextRunOrdinal(proj),
		ProviderInstanceID: proj.Thread.ModelSelection.InstanceID,
		ModelSelection:     proj.Thread.ModelSelection,
		ProviderThreadID:   &earlier.ProviderThreadID,
		UserMessageID:      messageID,
		ContinuesSessionID: &sessionID,
		Status:             domain.RunStatusQueued,
		QueuePosition:      &position,
		RequestedAt:        now,
	}
	message := domain.ConversationMessage{
		ID:             messageID,
		ThreadID:       proj.Thread.ID,
		RunID:          &runID,
		Role:           domain.MessageRoleSystem,
		Text:           continuationNotice,
		CreatedBy:      domain.ActorSystem,
		CreationSource: domain.CreationSourceSystem,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	notice := domain.TurnItem{
		ID:          domain.NewTurnItemID(),
		Type:        domain.TurnItemSystemNotice,
		ThreadID:    proj.Thread.ID,
		RunID:       &runID,
		Status:      domain.TurnItemStatusCompleted,
		MessageID:   &messageID,
		Text:        continuationNotice,
		NoticeLevel: "info",
		CreatedBy:   domain.ActorSystem,
		CompletedAt: &now,
		UpdatedAt:   now,
	}
	if err := change.emit(domain.EventRunCreated, run, &runID, nil); err != nil {
		return err
	}
	if err := change.emit(domain.EventMessageUpdated, MessageUpdatedPayload{Message: message}, &runID, nil); err != nil {
		return err
	}
	if err := change.emitItem(notice); err != nil {
		return err
	}
	return e.promoteQueue(change)
}

func lastAttemptOnSession(proj *domain.ThreadProjection, sessionID domain.ProviderSessionID) (domain.RunAttempt, bool) {
	for _, attempt := range slices.Backward(proj.Attempts) {
		if attempt.ProviderSessionID != nil && *attempt.ProviderSessionID == sessionID {
			return attempt, true
		}
	}
	return domain.RunAttempt{}, false
}

func headQueuePosition(proj *domain.ThreadProjection) int {
	head := nextQueuePosition(proj)
	for _, run := range proj.Runs {
		if isQueued(run) && run.QueuePosition != nil {
			head = min(head, *run.QueuePosition-1)
		}
	}
	return head
}

func (w *EffectWorker) continueRun(ctx context.Context, proj domain.ThreadProjection, run domain.Run) error {
	handle, live := w.engine.sessions.GetByThread(proj.Thread.ID)
	if !live {
		return fmt.Errorf("the session ended before its background results could be read: %w", provider.ErrSessionStopped)
	}
	if run.ProviderThreadID == nil || run.ActiveAttemptID == nil || run.RootNodeID == nil {
		return fmt.Errorf("continuation run %s has no conversation to continue", run.ID)
	}
	pt := findProviderThread(&proj, *run.ProviderThreadID)
	if pt == nil {
		return fmt.Errorf("continuation run %s is missing provider thread %s", run.ID, *run.ProviderThreadID)
	}

	if err := w.holdContinuationToPermissions(ctx, proj, handle.SessionID()); err != nil {
		return err
	}

	attemptID := *run.ActiveAttemptID
	if err := w.engine.bindRunProviderThread(ctx, proj.Thread.ID, run.ID, attemptID, handle.SessionID(), *pt); err != nil {
		return err
	}
	providerCtx, cancelStart := context.WithTimeout(ctx, w.engine.setupTimeout)
	defer cancelStart()
	return handle.StartTurn(providerCtx, provider.StartTurnInput{
		AppThread:           proj.Thread,
		ThreadID:            proj.Thread.ID,
		RunID:               run.ID,
		RunOrdinal:          run.Ordinal,
		ProviderTurnOrdinal: countProviderTurnsForThread(&proj, pt.ID) + 1,
		AttemptID:           attemptID,
		RootNodeID:          *run.RootNodeID,
		ProviderThread:      *pt,
		ModelSelection:      run.ModelSelection,
		RuntimePolicy: provider.RuntimePolicy{
			RuntimeMode:     proj.Thread.RuntimeMode,
			InteractionMode: proj.Thread.InteractionMode,
		},
		Continuation: true,
	})
}

func (w *EffectWorker) holdContinuationToPermissions(
	ctx context.Context,
	proj domain.ThreadProjection,
	sessionID domain.ProviderSessionID,
) error {
	earlier, _ := lastAttemptOnSession(&proj, sessionID)
	modes := earlier.StartedModes
	if modes == nil || !domain.TightensPermissions(
		modes.RuntimeMode, proj.Thread.RuntimeMode,
		modes.InteractionMode, proj.Thread.InteractionMode,
	) {
		return nil
	}
	applyCtx, cancel := context.WithTimeout(ctx, permissionApplyTimeout)
	defer cancel()
	switch w.engine.sessions.TightenPermissions(applyCtx, proj.Thread.ID, proj.Thread.RuntimeMode, proj.Thread.InteractionMode) {
	case permissionDeferred, permissionFailed:
		return errors.Join(
			errors.New("the tighter permissions could not be applied, so the session was closed"),
			w.engine.sessions.DetachSession(ctx, sessionID),
		)
	}
	return nil
}
