package domain

import (
	"encoding/json"
	"time"
)

// EventType enumerates all domain events committed to the EventStore.
type EventType string

const (
	EventThreadCreated                EventType = "thread.created"
	EventThreadArchived               EventType = "thread.archived"
	EventThreadUnarchived             EventType = "thread.unarchived"
	EventThreadDeleted                EventType = "thread.deleted"
	EventThreadMetadataUpdated        EventType = "thread.metadata-updated"
	EventThreadPinnedUpdated          EventType = "thread.pinned-updated"
	EventThreadSettledUpdated         EventType = "thread.settled-updated"
	EventThreadReadMarked             EventType = "thread.read-marked"
	EventThreadRuntimeModeUpdated     EventType = "thread.runtime-mode-updated"
	EventThreadInteractionModeUpdated EventType = "thread.interaction-mode-updated"
	EventThreadModelSelectionUpdated  EventType = "thread.model-selection-updated"
	EventThreadProviderSwitched       EventType = "thread.provider-switched"

	EventRunCreated         EventType = "run.created"
	EventRunUpdated         EventType = "run.updated"
	EventRunOutputSubmitted EventType = "run.output-submitted"

	EventRunAttemptCreated EventType = "run-attempt.created"
	EventRunAttemptUpdated EventType = "run-attempt.updated"

	EventNodeUpdated     EventType = "node.updated"
	EventSubagentUpdated EventType = "subagent.updated"

	EventProviderSessionAttached EventType = "provider-session.attached"
	EventProviderSessionUpdated  EventType = "provider-session.updated"
	EventProviderSessionDetached EventType = "provider-session.detached"
	EventProviderThreadUpdated   EventType = "provider-thread.updated"
	EventProviderTurnUpdated     EventType = "provider-turn.updated"

	EventRuntimeRequestUpdated EventType = "runtime-request.updated"
	EventMessageUpdated        EventType = "message.updated"
	EventTurnItemUpdated       EventType = "turn-item.updated"
	EventPlanUpdated           EventType = "plan.updated"

	EventCheckpointScopeCreated      EventType = "checkpoint-scope.created"
	EventCheckpointCaptured          EventType = "checkpoint.captured"
	EventCheckpointRollbackRequested EventType = "checkpoint.rollback-requested"
	EventCheckpointRollbackCompleted EventType = "checkpoint.rollback-completed"
	EventCheckpointRollbackFailed    EventType = "checkpoint.rollback-failed"

	EventContextHandoffUpdated  EventType = "context-handoff.updated"
	EventContextTransferCreated EventType = "context-transfer.created"
	EventContextTransferUpdated EventType = "context-transfer.updated"
)

// DomainEvent is a single immutable fact emitted by command decision logic.
type DomainEvent struct {
	ID                 EventID            `json:"id"`
	Type               EventType          `json:"type"`
	ThreadID           ThreadID           `json:"threadId"`
	RunID              *RunID             `json:"runId,omitempty"`
	NodeID             *NodeID            `json:"nodeId,omitempty"`
	Driver             ProviderDriverKind `json:"driver,omitempty"`
	ProviderInstanceID ProviderInstanceID `json:"providerInstanceId,omitempty"`
	Payload            json.RawMessage    `json:"payload"`
	OccurredAt         time.Time          `json:"occurredAt"`
}

// NewDomainEvent marshals payload into a DomainEvent.
func NewDomainEvent(
	eventType EventType,
	threadID ThreadID,
	payload any,
	occurredAt time.Time,
) (DomainEvent, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return DomainEvent{}, err
	}
	return DomainEvent{
		ID:         NewEventID(),
		Type:       eventType,
		ThreadID:   threadID,
		Payload:    raw,
		OccurredAt: occurredAt.UTC(),
	}, nil
}

// StoredEvent wraps a committed DomainEvent with its monotonic global sequence number.
type StoredEvent struct {
	Sequence  int64       `json:"sequence"`
	CommandID *CommandID  `json:"commandId,omitempty"`
	Event     DomainEvent `json:"event"`
}

// OutboxEffectType identifies an asynchronous side-effect executed by EffectWorker
// on a per-thread ordered lane.
type OutboxEffectType string

const (
	EffectProviderSessionDetach       OutboxEffectType = "provider-session.detach"
	EffectProviderApplyModelSelection OutboxEffectType = "provider-session.apply-model-selection"
	EffectProviderApplyPermissionMode OutboxEffectType = "provider-session.apply-permission-mode"
	EffectProviderTurnStart           OutboxEffectType = "provider-turn.start"
	EffectProviderTurnInterrupt       OutboxEffectType = "provider-turn.interrupt"
	EffectProviderTurnSteer           OutboxEffectType = "provider-turn.steer"
	EffectProviderTurnRestart         OutboxEffectType = "provider-turn.restart"
	EffectRuntimeRequestRespond       OutboxEffectType = "runtime-request.respond"
	EffectProviderThreadRollback      OutboxEffectType = "provider-thread.rollback"
	EffectCheckpointCapture           OutboxEffectType = "checkpoint.capture"
	EffectDelegatedTasksStop          OutboxEffectType = "delegated-tasks.stop"
	EffectThreadContentPurge          OutboxEffectType = "thread-content.purge"
	EffectWorktreeCleanup             OutboxEffectType = "worktree.cleanup"
	EffectDelegatedTasksTighten       OutboxEffectType = "delegated-tasks.apply-permissions"
	EffectSubagentDeliver             OutboxEffectType = "subagent.deliver"
	EffectProviderSubagentsStop       OutboxEffectType = "provider-session.stop-subagents"
)

// ProcessBoundEffectTypes are tied to a live child provider process and MUST be
// cancelled/retired on startup recovery after process loss (never blindly replayed).
var ProcessBoundEffectTypes = []OutboxEffectType{
	EffectProviderApplyModelSelection,
	EffectProviderApplyPermissionMode,
	EffectProviderTurnStart,
	EffectProviderTurnInterrupt,
	EffectProviderTurnSteer,
	EffectProviderTurnRestart,
	EffectRuntimeRequestRespond,
	EffectProviderSubagentsStop,
}

// ReplaySafeEffectTypes can be safely requeued after process loss.
var ReplaySafeEffectTypes = []OutboxEffectType{
	EffectProviderSessionDetach,
	EffectProviderThreadRollback,
	EffectCheckpointCapture,
	EffectDelegatedTasksStop,
	EffectDelegatedTasksTighten,
	EffectSubagentDeliver,
	EffectThreadContentPurge,
	EffectWorktreeCleanup,
}

// IsProcessBoundEffect reports whether effectType must be retired on process loss.
func IsProcessBoundEffect(effectType OutboxEffectType) bool {
	for _, t := range ProcessBoundEffectTypes {
		if t == effectType {
			return true
		}
	}
	return false
}

// IsReplaySafeEffect reports whether effectType can be safely requeued after process loss.
func IsReplaySafeEffect(effectType OutboxEffectType) bool {
	for _, t := range ReplaySafeEffectTypes {
		if t == effectType {
			return true
		}
	}
	return false
}

// OutboxEffectRequest is the typed payload for an outbox effect row.
type OutboxEffectRequest struct {
	Type OutboxEffectType `json:"type"`

	// Turn / run targeting
	RunID                *RunID             `json:"runId,omitempty"`
	SourceRunID          *RunID             `json:"sourceRunId,omitempty"`
	InterruptedAttemptID *RunAttemptID      `json:"interruptedAttemptId,omitempty"`
	ProviderSessionID    *ProviderSessionID `json:"providerSessionId,omitempty"`
	ProviderThreadID     *ProviderThreadID  `json:"providerThreadId,omitempty"`
	ProviderTurnID       *ProviderTurnID    `json:"providerTurnId,omitempty"`
	MessageID            *MessageID         `json:"messageId,omitempty"`
	ModelSelection       *ModelSelection    `json:"modelSelection,omitempty"`
	Title                string             `json:"title,omitempty"`
	Detail               string             `json:"detail,omitempty"`
	Reason               string             `json:"reason,omitempty"`
	Cause                string             `json:"cause,omitempty"` // e.g., "provider_exit"

	// Runtime request response fields
	RequestID *RuntimeRequestID `json:"requestId,omitempty"`
	Decision  *ApprovalDecision `json:"decision,omitempty"`
	Feedback  string            `json:"feedback,omitempty"`
	Answers   UserInputAnswers  `json:"answers,omitempty"`

	// Checkpoint / rollback fields
	CheckpointID *CheckpointID      `json:"checkpointId,omitempty"`
	ScopeID      *CheckpointScopeID `json:"scopeId,omitempty"`
	RestoreFiles bool               `json:"restoreFiles,omitempty"`

	// Subagent targeting (for subagent interrupt)
	SubagentID   *NodeID `json:"subagentId,omitempty"`
	NativeTaskID string  `json:"nativeTaskId,omitempty"`

	ChildThreadID *ThreadID `json:"childThreadId,omitempty"`

	// Worktree cleanup
	WorktreePath string `json:"worktreePath,omitempty"`
}

type OutboxEffectStatus string

const (
	OutboxStatusPending   OutboxEffectStatus = "pending"
	OutboxStatusRunning   OutboxEffectStatus = "running"
	OutboxStatusSucceeded OutboxEffectStatus = "succeeded"
	OutboxStatusFailed    OutboxEffectStatus = "failed"
	OutboxStatusCancelled OutboxEffectStatus = "cancelled"
)

// OutboxEffect is a persisted row in the effect outbox table.
type OutboxEffect struct {
	ID           EffectID            `json:"id"`
	CommandID    CommandID           `json:"commandId"`
	ThreadID     ThreadID            `json:"threadId"`
	Request      OutboxEffectRequest `json:"request"`
	Status       OutboxEffectStatus  `json:"status"`
	AttemptCount int                 `json:"attemptCount"`
	AvailableAt  time.Time           `json:"availableAt"`
	LeaseOwner   string              `json:"leaseOwner,omitempty"`
	CreatedAt    time.Time           `json:"createdAt"`
	UpdatedAt    time.Time           `json:"updatedAt"`
	CompletedAt  *time.Time          `json:"completedAt,omitempty"`
	LastError    string              `json:"lastError,omitempty"`
}

// PendingOutboxEffect is passed to OutboxStore.Enqueue within the atomic commit TX.
type PendingOutboxEffect struct {
	ID          EffectID            `json:"id"`
	CommandID   CommandID           `json:"commandId"`
	ThreadID    ThreadID            `json:"threadId"`
	Request     OutboxEffectRequest `json:"request"`
	AvailableAt *time.Time          `json:"availableAt,omitempty"`
}
