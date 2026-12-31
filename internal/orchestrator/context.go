package orchestrator

import (
	"slices"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/handoff"
	"github.com/tyk-swe/xocode/internal/provider"
)

type contextDelivery struct {
	transfer                     domain.ContextTransferID
	handoff                      *domain.ContextHandoffID
	outcome                      domain.ContextTransferStatus
	clearCancelledBackgroundWork bool
}

func pendingContext(proj *domain.ThreadProjection) *domain.ContextTransfer {
	for _, transfer := range slices.Backward(proj.ContextTransfers) {
		if carriesContext(proj.Thread.ID, transfer) {
			if awaitsDelivery(transfer) {
				return &transfer
			}
			return nil
		}
	}
	return nil
}

func carriesContext(threadID domain.ThreadID, transfer domain.ContextTransfer) bool {
	if transfer.TargetThreadID != threadID || transfer.Resolution == nil {
		return false
	}
	switch transfer.Type {
	case domain.ContextTransferFork:
		return true
	case domain.ContextTransferProviderHandoff:
		return !resolvedNatively(transfer)
	default:
		return false
	}
}

func awaitsDelivery(transfer domain.ContextTransfer) bool {
	return transfer.ConsumedAt == nil &&
		(transfer.Status == domain.ContextTransferResolvedNative || transfer.Status == domain.ContextTransferResolvedPortable)
}

func resolvedNatively(transfer domain.ContextTransfer) bool {
	return transfer.Resolution.Strategy == string(handoff.StrategyNativeFork)
}

func acceptsContext(prompt string) bool {
	return !domain.IsSlashCommand(prompt)
}

func transferHandoff(proj *domain.ThreadProjection, transfer domain.ContextTransfer) *domain.ContextHandoff {
	if transfer.Resolution == nil || transfer.Resolution.ContextHandoffID == nil {
		return nil
	}
	index := slices.IndexFunc(proj.ContextHandoffs, func(h domain.ContextHandoff) bool {
		return h.ID == *transfer.Resolution.ContextHandoffID
	})
	if index < 0 {
		return nil
	}
	found := proj.ContextHandoffs[index]
	return &found
}

func appendTransfer(change *threadChange, transfer domain.ContextTransfer, history domain.ContextHandoff, origin *domain.ThreadForkOrigin) (domain.ContextTransfer, domain.ContextHandoff, error) {
	return appendTransferWithMeta(change, transfer, history, origin, "", 0)
}

func appendTransferWithMeta(change *threadChange, transfer domain.ContextTransfer, history domain.ContextHandoff, origin *domain.ThreadForkOrigin, reason string, tokenCap int) (domain.ContextTransfer, domain.ContextHandoff, error) {
	history.ID = domain.ContextHandoffID(change.id("hnd"))
	history.ThreadID = transfer.TargetThreadID
	history.TransferID = &transfer.ID
	resolution := *transfer.Resolution
	resolution.ContextHandoffID = &history.ID
	transfer.Resolution = &resolution

	if err := change.emit(domain.EventContextHandoffUpdated, history, nil, nil); err != nil {
		return transfer, history, err
	}
	if !resolvedNatively(transfer) {
		if err := change.emitItem(domain.TurnItem{
			ID:               domain.TurnItemID(change.id("itm")),
			Type:             domain.TurnItemHandoff,
			ThreadID:         transfer.TargetThreadID,
			Status:           domain.TurnItemStatusCompleted,
			ContextHandoffID: &history.ID,
			HandoffStrategy:  history.Strategy,
			HandoffTokenCap:  tokenCap,
			Reason:           reason,
			Summary:          history.SummaryText,
			ForkSource:       origin,
			UpdatedAt:        change.now,
		}); err != nil {
			return transfer, history, err
		}
	}
	return transfer, history, change.emit(domain.EventContextTransferCreated, transfer, nil, nil)
}

func supersedeContext(change *threadChange) error {
	for _, transfer := range slices.Clone(change.proj.ContextTransfers) {
		if !carriesContext(change.proj.Thread.ID, transfer) || !awaitsDelivery(transfer) {
			continue
		}
		if err := supersedeTransfer(change, transfer); err != nil {
			return err
		}
	}
	return nil
}

func supersedeTransfer(change *threadChange, transfer domain.ContextTransfer) error {
	transfer.Status = domain.ContextTransferSuperseded
	transfer.UpdatedAt = change.now
	return change.emit(domain.EventContextTransferUpdated, transfer, nil, nil)
}

func retireConversation(change *threadChange, instanceID domain.ProviderInstanceID) error {
	conversation := activeProviderThread(change.proj, instanceID)
	if conversation == nil && change.proj.Thread.ActiveProviderThreadID != nil {
		if active := findProviderThread(change.proj, *change.proj.Thread.ActiveProviderThreadID); active != nil && !active.ScheduledSession && !isRetired(*active) {
			conversation = active
		}
	}
	if conversation == nil {
		return nil
	}
	return change.emit(domain.EventProviderThreadUpdated, closedConversation(*conversation, change.now), nil, nil)
}

func closedConversation(conversation domain.ProviderThread, now time.Time) domain.ProviderThread {
	closed := conversation
	closed.Status = domain.ProviderThreadClosed
	closed.UpdatedAt = now
	return closed
}

func retireConversationsHolding(change *threadChange, runs []domain.RunID, rewound *domain.ProviderThreadID) error {
	holds := func(conversation domain.ProviderThreadID) bool {
		return slices.ContainsFunc(change.proj.ProviderTurns, func(turn domain.ProviderTurn) bool {
			return turn.ProviderThreadID == conversation && turn.RunAttemptID != nil &&
				slices.ContainsFunc(change.proj.Attempts, func(attempt domain.RunAttempt) bool {
					return attempt.ID == *turn.RunAttemptID && slices.Contains(runs, attempt.RunID)
				})
		})
	}
	for _, conversation := range slices.Clone(change.proj.ProviderThreads) {
		if (rewound != nil && conversation.ID == *rewound) || isRetired(conversation) || !holds(conversation.ID) {
			continue
		}
		if err := change.emit(domain.EventProviderThreadUpdated, closedConversation(conversation, change.now), nil, nil); err != nil {
			return err
		}
	}
	return nil
}

func conversationRetired(proj *domain.ThreadProjection, instanceID domain.ProviderInstanceID) bool {
	return activeProviderThread(proj, instanceID) == nil &&
		slices.ContainsFunc(proj.ProviderThreads, func(thread domain.ProviderThread) bool {
			return thread.ProviderInstanceID == instanceID && thread.Status == domain.ProviderThreadClosed
		})
}

func (e *Transfers) rebuildConversation(change *threadChange, instanceID domain.ProviderInstanceID, history domain.ThreadProjection) error {
	return e.rebuildConversationWithReason(change, instanceID, history, "")
}

func (e *Transfers) rebuildConversationWithReason(change *threadChange, instanceID domain.ProviderInstanceID, history domain.ThreadProjection, reason string) error {
	adapter, err := e.registry.MustGet(instanceID)
	if err != nil {
		return err
	}
	return e.policy.rebuildConversationWithReason(change, instanceID, history, e.effectiveHandoffBudget(adapter.Capabilities()), reason)
}

func (p CommandPolicy) rebuildConversation(change *threadChange, instanceID domain.ProviderInstanceID, history domain.ThreadProjection, budget int) error {
	return p.rebuildConversationWithReason(change, instanceID, history, budget, "")
}

func (p CommandPolicy) rebuildConversationWithReason(change *threadChange, instanceID domain.ProviderInstanceID, history domain.ThreadProjection, budget int, reason string) error {
	change.invalidateCompaction = true
	if err := retireConversation(change, instanceID); err != nil {
		return err
	}
	return p.rebuildPendingContextWithReason(change, instanceID, history, budget, reason)
}

func (p CommandPolicy) appendHistory(change *threadChange, instanceID domain.ProviderInstanceID, history domain.ThreadProjection, budget int) error {
	return p.appendHistoryWithReason(change, instanceID, history, budget, "")
}

func (p CommandPolicy) appendHistoryWithReason(change *threadChange, instanceID domain.ProviderInstanceID, history domain.ThreadProjection, budget int, reason string) error {
	summary := handoff.BuildHandoffAt(&history, nil, budget, change.now)
	if len(summary.History.Messages) == 0 {
		return nil
	}
	tokenCap := budget / handoff.CharsPerToken
	threadID := change.proj.Thread.ID
	_, _, err := appendTransferWithMeta(change, domain.ContextTransfer{
		ID:                       domain.ContextTransferID(change.id("xfr")),
		Type:                     domain.ContextTransferProviderHandoff,
		SourceThreadID:           threadID,
		TargetThreadID:           threadID,
		SourcePoint:              domain.ContextSourcePoint{ThreadID: threadID},
		TargetProviderInstanceID: &instanceID,
		Status:                   domain.ContextTransferResolvedPortable,
		Resolution:               &domain.ContextTransferResolution{Strategy: string(handoff.StrategyPortableContext)},
		CreatedBy:                domain.ActorSystem,
		CreatedAt:                change.now,
		UpdatedAt:                change.now,
	}, *summary, nil, reason, tokenCap)
	return err
}

func (p CommandPolicy) rebuildPendingContext(change *threadChange, instanceID domain.ProviderInstanceID, history domain.ThreadProjection, budget int) error {
	return p.rebuildPendingContextWithReason(change, instanceID, history, budget, "")
}

func (p CommandPolicy) rebuildPendingContextWithReason(change *threadChange, instanceID domain.ProviderInstanceID, history domain.ThreadProjection, budget int, reason string) error {
	if err := supersedeContext(change); err != nil {
		return err
	}
	return p.appendHistoryWithReason(change, instanceID, history, budget, reason)
}

func historyWithout(proj domain.ThreadProjection, runID domain.RunID) domain.ThreadProjection {
	proj.Runs = slices.DeleteFunc(slices.Clone(proj.Runs), func(run domain.Run) bool { return run.ID == runID })
	return proj
}

func lostConversation(failure *domain.ProviderFailure) bool {
	return failure != nil && failure.Code == provider.FailureNativeThreadUnavailable
}

func fallBackToPortable(change *threadChange, transferID domain.ContextTransferID, built *domain.ContextHandoff) error {
	index := slices.IndexFunc(change.proj.ContextTransfers, func(transfer domain.ContextTransfer) bool {
		return transfer.ID == transferID
	})
	if index < 0 {
		return nil
	}
	transfer := change.proj.ContextTransfers[index]
	resolution := *transfer.Resolution
	resolution.Strategy = string(handoff.StrategyPortableContext)
	if resolution.ContextHandoffID == nil && built != nil {
		history := *built
		history.ThreadID = change.proj.Thread.ID
		history.TransferID = &transfer.ID
		if err := change.emit(domain.EventContextHandoffUpdated, history, nil, nil); err != nil {
			return err
		}
		resolution.ContextHandoffID = &history.ID
	}
	transfer.Resolution = &resolution
	transfer.Status = domain.ContextTransferResolvedPortable
	transfer.UpdatedAt = change.now
	return change.emit(domain.EventContextTransferUpdated, transfer, nil, nil)
}

func (d contextDelivery) record(change *threadChange, runID domain.RunID, conversation domain.ProviderThread) error {
	if d.clearCancelledBackgroundWork {
		if err := clearCancelledBackgroundWork(change); err != nil {
			return err
		}
		if d.transfer == "" && d.handoff == nil {
			return nil
		}
	}
	for _, transfer := range slices.Clone(change.proj.ContextTransfers) {
		if transfer.ID != d.transfer || !awaitsDelivery(transfer) {
			continue
		}
		transfer.Status = d.outcome
		transfer.TargetRunID = &runID
		transfer.ConsumedAt = &change.now
		transfer.UpdatedAt = change.now
		if err := change.emit(domain.EventContextTransferUpdated, transfer, &runID, nil); err != nil {
			return err
		}
	}
	if d.handoff == nil {
		return nil
	}
	for _, history := range slices.Clone(change.proj.ContextHandoffs) {
		if history.ID != *d.handoff {
			continue
		}
		delivery := &domain.ContextHandoffDelivery{Status: "injected"}
		if conversation.NativeThreadRef != nil {
			delivery.NativeThreadID = conversation.NativeThreadRef.NativeID
		}
		history.TargetRunID = runID
		history.ToProviderThreadID = conversation.ID
		history.Delivery = delivery
		history.UpdatedAt = change.now
		if err := change.emit(domain.EventContextHandoffUpdated, history, &runID, nil); err != nil {
			return err
		}
	}
	return nil
}
