package domain

import (
	"encoding/json"
	"slices"
	"time"
)

type EventType string

const (
	EventThreadCreated                        EventType = "thread.created"
	EventThreadArchived                       EventType = "thread.archived"
	EventThreadUnarchived                     EventType = "thread.unarchived"
	EventThreadDeleted                        EventType = "thread.deleted"
	EventThreadMetadataUpdated                EventType = "thread.metadata-updated"
	EventThreadGroupUpdated                   EventType = "thread.group-updated"
	EventThreadTitleGenerated                 EventType = "thread.title-generated"
	EventThreadBranchSynced                   EventType = "thread.branch-synced"
	EventThreadPinnedUpdated                  EventType = "thread.pinned-updated"
	EventThreadOrderUpdated                   EventType = "thread.order-updated"
	EventThreadSettledUpdated                 EventType = "thread.settled-updated"
	EventThreadAutoSettleUpdated              EventType = "thread.auto-settle-updated"
	EventThreadPendingSettleUpdated           EventType = "thread.pending-settle-updated"
	EventThreadSnoozedUpdated                 EventType = "thread.snoozed-updated"
	EventThreadReadMarked                     EventType = "thread.read-marked"
	EventThreadUnreadMarked                   EventType = "thread.unread-marked"
	EventThreadTagsUpdated                    EventType = "thread.tags-updated"
	EventThreadToolOverridesUpdated           EventType = "thread.tool-overrides-updated"
	EventThreadGoalUpdated                    EventType = "thread.goal-updated"
	EventThreadAdditionalDirsUpdated          EventType = "thread.additional-dirs-updated"
	EventThreadBackgroundWaitsUpdated         EventType = "thread.background-waits-updated"
	EventThreadCancelledBackgroundWorkUpdated EventType = "thread.cancelled-background-work-updated"
	EventThreadContinuationChainUpdated       EventType = "thread.continuation-chain-updated"
	EventThreadPullRequestsUpdated            EventType = "thread.pull-requests-updated"
	EventThreadIssuesUpdated                  EventType = "thread.issues-updated"
	EventThreadRuntimeModeUpdated             EventType = "thread.runtime-mode-updated"
	EventThreadInteractionModeUpdated         EventType = "thread.interaction-mode-updated"
	EventThreadModelSelectionUpdated          EventType = "thread.model-selection-updated"
	EventThreadProviderSwitched               EventType = "thread.provider-switched"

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
	EventCheckpointRedoRequested     EventType = "checkpoint.redo-requested"
	EventCheckpointRedoCompleted     EventType = "checkpoint.redo-completed"
	EventCheckpointRedoFailed        EventType = "checkpoint.redo-failed"
	EventCheckpointRedoCleared       EventType = "checkpoint.redo-cleared"

	EventContextHandoffUpdated  EventType = "context-handoff.updated"
	EventContextTransferCreated EventType = "context-transfer.created"
	EventContextTransferUpdated EventType = "context-transfer.updated"
)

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

func NewDomainEvent(eventType EventType, threadID ThreadID, payload any, occurredAt time.Time) (DomainEvent, error) {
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

type StoredEvent struct {
	Sequence  int64       `json:"sequence"`
	CommandID *CommandID  `json:"commandId,omitempty"`
	Event     DomainEvent `json:"event"`
}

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
	EffectCheckpointRollbackFinish    OutboxEffectType = "checkpoint.rollback-finish"
	EffectCheckpointRedo              OutboxEffectType = "checkpoint.redo"
	EffectCheckpointRedoPrune         OutboxEffectType = "checkpoint.redo-prune"
	EffectDelegatedTasksStop          OutboxEffectType = "delegated-tasks.stop"
	EffectAttachmentCleanup           OutboxEffectType = "attachment.cleanup"
	EffectThreadContentPurge          OutboxEffectType = "thread-content.purge"
	EffectWorktreeCleanup             OutboxEffectType = "worktree.cleanup"
	EffectProjectSettleScripts        OutboxEffectType = "project-settle-scripts.run"
	EffectWorkspacePrepare            OutboxEffectType = "workspace.prepare"
	EffectThreadTitleGenerate         OutboxEffectType = "thread-title.generate"
	EffectDelegatedTasksTighten       OutboxEffectType = "delegated-tasks.apply-permissions"
	EffectSubagentDeliver             OutboxEffectType = "subagent.deliver"
	EffectProviderSubagentsStop       OutboxEffectType = "provider-session.stop-subagents"
	EffectLifecycleHookRun            OutboxEffectType = "lifecycle-hook.run"
)

type LifecycleHookEvent string

const (
	HookEventPreToolUse        LifecycleHookEvent = "PreToolUse"
	HookEventPostToolUse       LifecycleHookEvent = "PostToolUse"
	HookEventPermissionRequest LifecycleHookEvent = "PermissionRequest"
	HookEventStop              LifecycleHookEvent = "Stop"
)

func ValidLifecycleHookEvent(ev LifecycleHookEvent) bool {
	switch ev {
	case HookEventPreToolUse, HookEventPostToolUse, HookEventPermissionRequest, HookEventStop:
		return true
	default:
		return false
	}
}

var ProcessBoundEffectTypes = []OutboxEffectType{
	EffectProviderApplyModelSelection,
	EffectProviderApplyPermissionMode,
	EffectProviderTurnStart,
	EffectProviderTurnInterrupt,
	EffectProviderTurnSteer,
	EffectProviderTurnRestart,
	EffectRuntimeRequestRespond,
	EffectProviderThreadRollback,
	EffectProviderSubagentsStop,
	EffectLifecycleHookRun,
}

var ReplaySafeEffectTypes = []OutboxEffectType{
	EffectProviderSessionDetach,
	EffectCheckpointCapture,
	EffectCheckpointRollbackFinish,
	EffectCheckpointRedo,
	EffectCheckpointRedoPrune,
	EffectDelegatedTasksStop,
	EffectDelegatedTasksTighten,
	EffectSubagentDeliver,
	EffectAttachmentCleanup,
	EffectThreadContentPurge,
	EffectWorktreeCleanup,
	EffectProjectSettleScripts,
	EffectWorkspacePrepare,
	EffectThreadTitleGenerate,
}

func IsProcessBoundEffect(effectType OutboxEffectType) bool {
	return slices.Contains(ProcessBoundEffectTypes, effectType)
}

func IsReplaySafeEffect(effectType OutboxEffectType) bool {
	return slices.Contains(ReplaySafeEffectTypes, effectType)
}

type OutboxEffectRequest struct {
	AttachmentIDs []string         `json:"attachmentIds,omitempty"`
	Type          OutboxEffectType `json:"type"`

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

	RequestID         *RuntimeRequestID   `json:"requestId,omitempty"`
	Decision          *ApprovalDecision   `json:"decision,omitempty"`
	Feedback          string              `json:"feedback,omitempty"`
	Answers           UserInputAnswers    `json:"answers,omitempty"`
	Attachments       []ChatAttachment    `json:"attachments,omitempty"`
	AnswerAttachments map[string][]string `json:"answerAttachments,omitempty"`

	CheckpointID        *CheckpointID      `json:"checkpointId,omitempty"`
	ScopeID             *CheckpointScopeID `json:"scopeId,omitempty"`
	RestoreFiles        bool               `json:"restoreFiles,omitempty"`
	RestoreConversation *bool              `json:"restoreConversation,omitempty"`
	KeepOrdinal         *int               `json:"keepOrdinal,omitempty"`

	SubagentID   *NodeID `json:"subagentId,omitempty"`
	NativeTaskID string  `json:"nativeTaskId,omitempty"`

	ChildThreadID *ThreadID `json:"childThreadId,omitempty"`

	WorktreePath  string               `json:"worktreePath,omitempty"`
	RepoWorktrees []ThreadRepoWorktree `json:"repoWorktrees,omitempty"`
	ProtectDirty  bool                 `json:"protectDirty,omitempty"`
	SettledAt     *time.Time           `json:"settledAt,omitempty"`

	HookEvent              LifecycleHookEvent `json:"hookEvent,omitempty"`
	TurnItemID             *TurnItemID        `json:"turnItemId,omitempty"`
	HookContinueCheckpoint bool               `json:"hookContinueCheckpoint,omitempty"`
}

func (r OutboxEffectRequest) ShouldRestoreConversation() bool {
	return r.RestoreConversation == nil || *r.RestoreConversation
}

type OutboxEffectStatus string

const (
	OutboxStatusPending   OutboxEffectStatus = "pending"
	OutboxStatusRunning   OutboxEffectStatus = "running"
	OutboxStatusSucceeded OutboxEffectStatus = "succeeded"
	OutboxStatusFailed    OutboxEffectStatus = "failed"
	OutboxStatusCancelled OutboxEffectStatus = "cancelled"
)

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

type PendingOutboxEffect struct {
	ID          EffectID            `json:"id"`
	CommandID   CommandID           `json:"commandId"`
	ThreadID    ThreadID            `json:"threadId"`
	Request     OutboxEffectRequest `json:"request"`
	AvailableAt *time.Time          `json:"availableAt,omitempty"`
}
