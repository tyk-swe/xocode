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

func (s TurnScope) SteerCompleted(messageID domain.MessageID) ProviderEvent {
	ev := s.Event(EventSteerUpdated)
	ev.MessageID = &messageID
	ev.SteerStatus = "completed"
	return ev
}

func (s TurnScope) TerminalEvent(turn *domain.ProviderTurn, status domain.RunStatus, disposition TurnTerminalDisposition, failure *domain.ProviderFailure) ProviderEvent {
	ev := s.Event(EventTurnTerminal)
	ev.RunOrdinal = s.RunOrdinal
	ev.ProviderTurn = turn
	ev.TerminalStatus = status
	ev.ThreadDisposition = disposition
	ev.Failure = failure
	return ev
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

func NewProviderSession(
	id domain.ProviderSessionID,
	driver domain.ProviderDriverKind,
	instanceID domain.ProviderInstanceID,
	status domain.ProviderSessionStatus,
	cwd, model string,
	caps domain.ProviderCapabilities,
	now time.Time,
) domain.ProviderSession {
	return domain.ProviderSession{
		ID:                 id,
		Driver:             driver,
		ProviderInstanceID: instanceID,
		Status:             status,
		Cwd:                cwd,
		Model:              model,
		Capabilities:       caps,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
}

func NewProviderThread(
	driver domain.ProviderDriverKind,
	instanceID domain.ProviderInstanceID,
	sessionID domain.ProviderSessionID,
	appThreadID domain.ThreadID,
	nativeID string,
	fork *domain.ProviderThreadForkOrigin,
	metadata map[string]any,
) domain.ProviderThread {
	now := time.Now().UTC()
	var nativeRef *domain.ProviderRef
	if nativeID != "" {
		nativeRef = &domain.ProviderRef{
			Driver:   driver,
			NativeID: nativeID,
			Strength: domain.NativeRefStrong,
		}
	}
	return domain.ProviderThread{
		ID:                 domain.NewProviderThreadID(),
		Driver:             driver,
		ProviderInstanceID: instanceID,
		ProviderSessionID:  &sessionID,
		AppThreadID:        &appThreadID,
		NativeThreadRef:    nativeRef,
		Status:             domain.ProviderThreadIdle,
		ForkedFrom:         fork,
		Metadata:           metadata,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
}

func ExitTurnOutcome(interrupted bool, exitErr error, defaultMsg string) (domain.RunStatus, domain.ProviderTurnStatus, domain.TurnItemStatus, *domain.ProviderFailure) {
	if interrupted {
		return domain.RunStatusInterrupted, domain.ProviderTurnInterrupted, domain.TurnItemStatusInterrupted, nil
	}
	msg := defaultMsg
	if exitErr != nil {
		msg = exitErr.Error()
	}
	retryable := false
	return domain.RunStatusFailed, domain.ProviderTurnFailed, domain.TurnItemStatusFailed, &domain.ProviderFailure{
		Class:     domain.FailureClassTransportError,
		Code:      "process_exited",
		Message:   msg,
		Retryable: &retryable,
	}
}

func (s TurnScope) emitDeltaEvent(emitter *EventEmitter, upd TextDeltaUpdate, typ ProviderEventType, messageID *domain.MessageID, itemID *domain.TurnItemID, now time.Time) {
	if upd.Delta == "" {
		return
	}
	ev := s.Event(typ)
	ev.MessageID = messageID
	ev.ItemID = itemID
	ev.Delta = upd.Delta
	ev.Timestamp = now
	emitter.Emit(ev)
}

func (s TurnScope) EmitCoalescedReasoning(
	emitter *EventEmitter,
	upd TextDeltaUpdate,
	itemID domain.TurnItemID,
	nodeID *domain.NodeID,
	nativeID string,
	ordinal int,
	status domain.TurnItemStatus,
	startedAt *time.Time,
	now time.Time,
) {
	s.emitDeltaEvent(emitter, upd, EventReasoningDelta, nil, &itemID, now)
	if !upd.Completed {
		return
	}
	ti := s.TurnItem(itemID, domain.TurnItemReasoning, nodeID, ordinal, status, now)
	ti.NativeItemRef = s.StrongRef(nativeID)
	ti.Text = upd.Text
	ti.Streaming = false
	ti.StartedAt = startedAt
	ti.CompletedAt = &now
	ev := s.Event(EventTurnItemUpdated)
	ev.TurnItem = &ti
	ev.Timestamp = now
	emitter.Emit(ev)
}

func (s TurnScope) EmitCoalescedAssistant(
	emitter *EventEmitter,
	upd TextDeltaUpdate,
	msgID domain.MessageID,
	itemID domain.TurnItemID,
	nodeID *domain.NodeID,
	nativeID string,
	ordinal int,
	createdAt time.Time,
	startedAt *time.Time,
	emitTurnItem bool,
	now time.Time,
) {
	s.emitDeltaEvent(emitter, upd, EventTextDelta, &msgID, &itemID, now)
	if !upd.Completed {
		return
	}
	ev := s.Event(EventMessageUpdated)
	ev.Message = s.AssistantMessage(msgID, nodeID, upd.Text, createdAt, now)
	ev.Timestamp = now
	emitter.Emit(ev)
	if !emitTurnItem {
		return
	}
	ti := s.TurnItem(itemID, domain.TurnItemAssistantMessage, nodeID, ordinal, domain.TurnItemStatusCompleted, now)
	ti.NativeItemRef = s.StrongRef(nativeID)
	ti.MessageID = &msgID
	ti.Text = upd.Text
	ti.Streaming = false
	ti.CreatedBy = domain.ActorAgent
	ti.CreationSource = domain.CreationSourceProvider
	ti.StartedAt = startedAt
	ti.CompletedAt = &now
	itemEv := s.Event(EventTurnItemUpdated)
	itemEv.TurnItem = &ti
	itemEv.Timestamp = now
	emitter.Emit(itemEv)
}
