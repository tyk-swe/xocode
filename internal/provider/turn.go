package provider

import (
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

type TurnScope struct {
	Driver           domain.ProviderDriverKind
	ThreadID         domain.ThreadID
	RunID            domain.RunID
	RunOrdinal       int
	ProviderThreadID domain.ProviderThreadID
	ProviderTurnID   domain.ProviderTurnID
	AttemptID        domain.RunAttemptID
	RootNodeID       domain.NodeID
	TurnOrdinal      int
	NativeThreadRef  *domain.ProviderRef
	StartedAt        time.Time
}

func NewTurnScope(driver domain.ProviderDriverKind, input StartTurnInput, turnID domain.ProviderTurnID, startedAt time.Time) TurnScope {
	return TurnScope{
		Driver:           driver,
		ThreadID:         input.ThreadID,
		RunID:            input.RunID,
		RunOrdinal:       input.RunOrdinal,
		ProviderThreadID: input.ProviderThread.ID,
		ProviderTurnID:   turnID,
		AttemptID:        input.AttemptID,
		RootNodeID:       input.RootNodeID,
		TurnOrdinal:      input.ProviderTurnOrdinal,
		NativeThreadRef:  input.ProviderThread.NativeThreadRef,
		StartedAt:        startedAt,
	}
}

func (s TurnScope) Event(typ ProviderEventType) ProviderEvent {
	runID := s.RunID
	ptID := s.ProviderThreadID
	turnID := s.ProviderTurnID
	return ProviderEvent{
		Type:             typ,
		ThreadID:         s.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &turnID,
	}
}

func (s TurnScope) StrongRef(nativeID string) *domain.ProviderRef {
	if nativeID == "" {
		return nil
	}
	return &domain.ProviderRef{
		Driver:   s.Driver,
		NativeID: nativeID,
		Strength: domain.NativeRefStrong,
	}
}

func (s TurnScope) ProviderTurn(
	status domain.ProviderTurnStatus,
	model string,
	completedAt *time.Time,
	nativeTurnID string,
) *domain.ProviderTurn {
	attemptID := s.AttemptID
	startedAt := s.StartedAt
	return &domain.ProviderTurn{
		ID:               s.ProviderTurnID,
		ProviderThreadID: s.ProviderThreadID,
		NodeID:           s.RootNodeID,
		RunAttemptID:     &attemptID,
		NativeTurnRef:    s.StrongRef(nativeTurnID),
		NativeThreadRef:  s.NativeThreadRef,
		Ordinal:          s.TurnOrdinal,
		Status:           status,
		Model:            model,
		StartedAt:        &startedAt,
		CompletedAt:      completedAt,
	}
}

func (s TurnScope) TurnItem(
	id domain.TurnItemID,
	typ domain.TurnItemType,
	nodeID *domain.NodeID,
	ordinal int,
	status domain.TurnItemStatus,
	now time.Time,
) domain.TurnItem {
	runID := s.RunID
	ptID := s.ProviderThreadID
	turnID := s.ProviderTurnID
	return domain.TurnItem{
		ID:               id,
		Type:             typ,
		ThreadID:         s.ThreadID,
		RunID:            &runID,
		NodeID:           nodeID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &turnID,
		Ordinal:          ordinal,
		Status:           status,
		UpdatedAt:        now,
	}
}

func (s TurnScope) AssistantMessage(
	id domain.MessageID,
	nodeID *domain.NodeID,
	text string,
	createdAt, now time.Time,
) *domain.ConversationMessage {
	runID := s.RunID
	return &domain.ConversationMessage{
		ID:             id,
		ThreadID:       s.ThreadID,
		RunID:          &runID,
		NodeID:         nodeID,
		Role:           domain.MessageRoleAssistant,
		Text:           text,
		Streaming:      false,
		CreatedBy:      domain.ActorAgent,
		CreationSource: domain.CreationSourceProvider,
		CreatedAt:      createdAt,
		UpdatedAt:      now,
	}
}

func (s TurnScope) SystemNoticeEvent(ordinal int, text, level string, now time.Time) ProviderEvent {
	item := s.TurnItem(domain.NewTurnItemID(), domain.TurnItemSystemNotice, nil, ordinal, domain.TurnItemStatusCompleted, now)
	item.Text = text
	item.NoticeLevel = level
	item.CreatedBy = domain.ActorSystem
	item.CompletedAt = &now
	ev := s.Event(EventTurnItemUpdated)
	ev.TurnItem = &item
	return ev
}

func (s TurnScope) EmitRequestPair(emitter *EventEmitter, req domain.RuntimeRequest, item domain.TurnItem) {
	evReq := s.Event(EventRuntimeRequestUpdate)
	evReq.RuntimeRequest = &req
	emitter.Emit(evReq)

	evItem := s.Event(EventTurnItemUpdated)
	evItem.TurnItem = &item
	emitter.Emit(evItem)
}

func EmitCancelledRequest(
	emitter *EventEmitter,
	req domain.RuntimeRequest,
	item domain.TurnItem,
	status domain.RuntimeRequestStatus,
	now time.Time,
) {
	req.Status = status
	req.ResolvedAt = &now
	item.Status = domain.TurnItemStatusCancelled
	item.CompletedAt = &now
	item.UpdatedAt = now
	emitter.Emit(ProviderEvent{
		Type:           EventRuntimeRequestUpdate,
		ThreadID:       req.ThreadID,
		RunID:          req.RunID,
		ProviderTurnID: req.ProviderTurnID,
		RuntimeRequest: &req,
	})
	emitter.Emit(ProviderEvent{
		Type:           EventTurnItemUpdated,
		ThreadID:       item.ThreadID,
		RunID:          item.RunID,
		ProviderTurnID: item.ProviderTurnID,
		TurnItem:       &item,
	})
}

func SubagentEvent(sub domain.Subagent) ProviderEvent {
	return ProviderEvent{
		Type:             EventSubagentUpdated,
		ThreadID:         sub.ThreadID,
		RunID:            sub.RunID,
		ProviderThreadID: sub.ProviderThreadID,
		Subagent:         &sub,
	}
}

func ProcessExitedEvent(threadID domain.ThreadID, exitErr error) ProviderEvent {
	ev := ProviderEvent{
		Type:     EventSessionExited,
		ThreadID: threadID,
	}
	if exitErr != nil {
		ev.Reason = exitErr.Error()
		ev.Failure = &domain.ProviderFailure{
			Class:   domain.FailureClassTransportError,
			Code:    "process_exited",
			Message: exitErr.Error(),
		}
	}
	return ev
}
