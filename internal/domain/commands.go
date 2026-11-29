package domain

import "time"

// CommandType identifies every command accepted by the Orchestrator V2 engine.
type CommandType string

const (
	CmdThreadCreate             CommandType = "thread.create"
	CmdThreadArchive            CommandType = "thread.archive"
	CmdThreadUnarchive          CommandType = "thread.unarchive"
	CmdThreadDelete             CommandType = "thread.delete"
	CmdThreadMetadataUpdate     CommandType = "thread.metadata.update"
	CmdThreadPinSet             CommandType = "thread.pin.set"
	CmdThreadSettleSet          CommandType = "thread.settle.set"
	CmdThreadReadMark           CommandType = "thread.read.mark"
	CmdThreadRuntimeModeSet     CommandType = "thread.runtime-mode.set"
	CmdThreadInteractionModeSet CommandType = "thread.interaction-mode.set"
	CmdThreadModelSelectionSet  CommandType = "thread.model-selection.set"
	CmdThreadStop               CommandType = "thread.stop"
	CmdThreadFork               CommandType = "thread.fork"
	CmdProviderSwitch           CommandType = "provider.switch"

	CmdMessageDispatch         CommandType = "message.dispatch"
	CmdRunInterrupt            CommandType = "run.interrupt"
	CmdQueuedRunPromoteToSteer CommandType = "queued-message.promote-to-steer"
	CmdQueueResume             CommandType = "queue.resume"
	CmdQueuedRunStart          CommandType = "queued-run.start"
	CmdQueuedRunReorder        CommandType = "queued-run.reorder"
	CmdQueuedRunCancel         CommandType = "queued-run.cancel"
	CmdQueuedRunEdit           CommandType = "queued-run.edit"

	CmdRuntimeRequestRespond CommandType = "runtime-request.respond"
	CmdRuntimeRequestDismiss CommandType = "thread.user-input.dismiss"

	CmdCheckpointRollback         CommandType = "checkpoint.rollback"
	CmdCheckpointCaptureComplete  CommandType = "checkpoint.capture.complete"
	CmdCheckpointRollbackComplete CommandType = "checkpoint.rollback.complete"
	CmdCheckpointRollbackFail     CommandType = "checkpoint.rollback.fail"

	CmdDelegatedTaskRequest  CommandType = "delegated_task.request"
	CmdDelegatedTaskComplete CommandType = "delegated_task.complete"
	CmdSubagentStop          CommandType = "subagent.stop"

	// Internal commands emitted by EffectWorker, Provider adapters, and Recovery.
	CmdProviderSessionDetach  CommandType = "provider-session.detach"
	CmdProviderEventApply     CommandType = "provider.event.apply"
	CmdProviderTurnFailed     CommandType = "provider-turn.failed"
	CmdProviderRecoverySettle CommandType = "provider-recovery.settle"
	CmdRunOutputSubmit        CommandType = "run.output.submit"
)

// DispatchModeType determines how a dispatched message interacts with any active run.
type DispatchModeType string

const (
	DispatchStartImmediately DispatchModeType = "start_immediately"
	DispatchQueueAfterActive DispatchModeType = "queue_after_active"
	DispatchSteerActive      DispatchModeType = "steer_active"
	DispatchRestartActive    DispatchModeType = "restart_active"
	DispatchDeferStart       DispatchModeType = "defer_start"
)

type DispatchMode struct {
	Type              DispatchModeType   `json:"type"`
	TargetRunID       *RunID             `json:"targetRunId,omitempty"`
	WorkspaceStrategy *WorkspaceStrategy `json:"workspaceStrategy,omitempty"`
}

// Command is the common interface implemented by all V2 orchestration commands.
type Command interface {
	GetCommandID() CommandID
	GetThreadID() ThreadID
	GetType() CommandType
}

// BaseCommand provides the common routing and idempotency header for commands.
type BaseCommand struct {
	CommandID CommandID   `json:"commandId"`
	ThreadID  ThreadID    `json:"threadId"`
	Type      CommandType `json:"type"`
}

func (c BaseCommand) GetCommandID() CommandID { return c.CommandID }
func (c BaseCommand) GetThreadID() ThreadID   { return c.ThreadID }
func (c BaseCommand) GetType() CommandType    { return c.Type }

type ThreadCreateCommand struct {
	BaseCommand
	ProjectID       ProjectID             `json:"projectId"`
	Title           string                `json:"title"`
	ModelSelection  ModelSelection        `json:"modelSelection"`
	RuntimeMode     RuntimeMode           `json:"runtimeMode"`
	InteractionMode InteractionMode       `json:"interactionMode"`
	Branch          string                `json:"branch,omitempty"`
	WorktreePath    string                `json:"worktreePath,omitempty"`
	Lineage         *ThreadLineage        `json:"lineage,omitempty"`
	ForkedFrom      *ThreadForkOrigin     `json:"forkedFrom,omitempty"`
	WorkflowOrigin  *ThreadWorkflowOrigin `json:"workflowOrigin,omitempty"`
	CreatedBy       Actor                 `json:"createdBy"`
	CreationSource  CreationSource        `json:"creationSource"`
	InitialMessage  *InitialMessageInput  `json:"initialMessage,omitempty"`
}

type InitialMessageInput struct {
	MessageID         MessageID          `json:"messageId"`
	Text              string             `json:"text"`
	Attachments       []ChatAttachment   `json:"attachments,omitempty"`
	WorkspaceStrategy *WorkspaceStrategy `json:"workspaceStrategy,omitempty"`
}

type ThreadArchiveCommand struct {
	BaseCommand
}

type ThreadUnarchiveCommand struct {
	BaseCommand
}

type ThreadDeleteCommand struct {
	BaseCommand
	OnlyIfUnused bool `json:"onlyIfUnused,omitempty"`
}

type ThreadMetadataUpdateCommand struct {
	BaseCommand
	Title        *string `json:"title,omitempty"`
	Branch       *string `json:"branch,omitempty"`
	WorktreePath *string `json:"worktreePath,omitempty"`
}

type ThreadPinSetCommand struct {
	BaseCommand
	Pinned bool `json:"pinned"`
}

type ThreadSettleSetCommand struct {
	BaseCommand
	Settled bool `json:"settled"`
}

type ThreadReadMarkCommand struct {
	BaseCommand
}

type ThreadRuntimeModeSetCommand struct {
	BaseCommand
	RuntimeMode RuntimeMode `json:"runtimeMode"`
}

type ThreadInteractionModeSetCommand struct {
	BaseCommand
	InteractionMode InteractionMode `json:"interactionMode"`
}

type ThreadModelSelectionSetCommand struct {
	BaseCommand
	ModelSelection ModelSelection `json:"modelSelection"`
}

type ThreadStopCommand struct {
	BaseCommand
	Reason             string `json:"reason,omitempty"`
	StopDelegatedTasks bool   `json:"stopDelegatedTasks,omitempty"`
}

type ThreadForkCommand struct {
	BaseCommand
	SourceThreadID ThreadID              `json:"sourceThreadId"`
	TargetThreadID ThreadID              `json:"targetThreadId"`
	SourcePoint    ThreadForkSourcePoint `json:"sourcePoint"`
	Title          string                `json:"title,omitempty"`
	ModelSelection *ModelSelection       `json:"modelSelection,omitempty"`
	CreatedBy      Actor                 `json:"createdBy"`
	CreationSource CreationSource        `json:"creationSource"`
}

type ProviderSwitchCommand struct {
	BaseCommand
	ModelSelection ModelSelection `json:"modelSelection"`
}

type MessageDispatchCommand struct {
	BaseCommand
	MessageID      MessageID        `json:"messageId"`
	Text           string           `json:"text"`
	Attachments    []ChatAttachment `json:"attachments,omitempty"`
	ModelSelection *ModelSelection  `json:"modelSelection,omitempty"`
	DispatchMode   DispatchMode     `json:"dispatchMode"`
	DeliveryIntent string           `json:"deliveryIntent,omitempty"` // "auto" | "steer" | "restart"
	ExplicitQueue  bool             `json:"explicitQueue,omitempty"`
	FreshContext   bool             `json:"freshContext,omitempty"`
	CreatedBy      Actor            `json:"createdBy"`
	CreationSource CreationSource   `json:"creationSource"`
	SenderThreadID *ThreadID        `json:"senderThreadId,omitempty"`
}

type RunInterruptCommand struct {
	BaseCommand
	RunID     RunID  `json:"runId"`
	Reason    string `json:"reason,omitempty"`
	HoldQueue bool   `json:"holdQueue,omitempty"`
}

type QueuedRunPromoteToSteerCommand struct {
	BaseCommand
	QueuedRunID RunID `json:"queuedRunId"`
	TargetRunID RunID `json:"targetRunId"`
}

type QueueResumeCommand struct {
	BaseCommand
}

type QueuedRunStartCommand struct {
	BaseCommand
	RunID RunID `json:"runId"`
}

type QueuedRunCancelCommand struct {
	BaseCommand
	RunID RunID `json:"runId"`
}

type QueuedRunEditCommand struct {
	BaseCommand
	RunID          RunID            `json:"runId"`
	Text           string           `json:"text"`
	ModelSelection *ModelSelection  `json:"modelSelection,omitempty"`
	Attachments    []ChatAttachment `json:"attachments,omitempty"`
}

type RuntimeRequestRespondCommand struct {
	BaseCommand
	RequestID RuntimeRequestID  `json:"requestId"`
	Decision  *ApprovalDecision `json:"decision,omitempty"`
	Feedback  string            `json:"feedback,omitempty"`
	Answers   UserInputAnswers  `json:"answers,omitempty"`
}

type RuntimeRequestDismissCommand struct {
	BaseCommand
	RequestID RuntimeRequestID `json:"requestId"`
}

type CheckpointRollbackCommand struct {
	BaseCommand
	ScopeID      CheckpointScopeID `json:"scopeId"`
	CheckpointID CheckpointID      `json:"checkpointId"`
	RestoreFiles bool              `json:"restoreFiles"`
}

type CheckpointCaptureCompleteCommand struct {
	BaseCommand
	Checkpoint Checkpoint       `json:"checkpoint"`
	Scope      *CheckpointScope `json:"scope,omitempty"`
}

type CheckpointRollbackCompleteCommand struct {
	BaseCommand
	RequestID    CommandID         `json:"requestId"`
	ScopeID      CheckpointScopeID `json:"scopeId"`
	CheckpointID CheckpointID      `json:"checkpointId"`
	RestoredRef  CheckpointRef     `json:"restoredRef,omitempty"`
}

type CheckpointRollbackFailCommand struct {
	BaseCommand
	RequestID CommandID `json:"requestId"`
	Message   string    `json:"message"`
}

type DelegatedTaskRequestCommand struct {
	BaseCommand
	ParentThreadID  ThreadID           `json:"parentThreadId"`
	ParentRunID     RunID              `json:"parentRunId"`
	ParentNodeID    NodeID             `json:"parentNodeId"`
	ChildThreadID   ThreadID           `json:"childThreadId"`
	Task            string             `json:"task"`
	Title           string             `json:"title,omitempty"`
	ModelSelection  ModelSelection     `json:"modelSelection"`
	RuntimeMode     RuntimeMode        `json:"runtimeMode"`
	InteractionMode InteractionMode    `json:"interactionMode"`
	Workspace       *WorkspaceStrategy `json:"workspace,omitempty"`
	CreatedBy       Actor              `json:"createdBy"`
	CreationSource  CreationSource     `json:"creationSource"`
}

type DelegatedTaskCompleteCommand struct {
	BaseCommand
	ParentThreadID ThreadID       `json:"parentThreadId"`
	SubagentID     NodeID         `json:"subagentId"`
	Status         SubagentStatus `json:"status"`
	Result         string         `json:"result,omitempty"`
}

type SubagentStopCommand struct {
	BaseCommand
	RunID      RunID  `json:"runId"`
	SubagentID NodeID `json:"subagentId"`
}

type ProviderSessionDetachCommand struct {
	BaseCommand
	ProviderSessionID ProviderSessionID `json:"providerSessionId"`
	Reason            string            `json:"reason,omitempty"`
}

type ProviderTurnFailedCommand struct {
	BaseCommand
	RunID               RunID           `json:"runId"`
	AttemptID           *RunAttemptID   `json:"attemptId,omitempty"`
	Failure             ProviderFailure `json:"failure"`
	RefusedBeforePrompt bool            `json:"refusedBeforePrompt,omitempty"`
}

type ProviderRecoverySettleCommand struct {
	BaseCommand
	Reason string `json:"reason"`
}

type RunOutputSubmitCommand struct {
	BaseCommand
	RunID RunID `json:"runId"`
	Value any   `json:"value"`
}

// CommandReceipt records idempotent processing of a dispatched command.
type CommandReceiptStatus string

const (
	ReceiptAccepted CommandReceiptStatus = "accepted"
	ReceiptRejected CommandReceiptStatus = "rejected"
)

type AggregateKind string

const (
	AggregateThread  AggregateKind = "thread"
	AggregateProject AggregateKind = "project"
)

type CommandReceipt struct {
	CommandID      CommandID            `json:"commandId"`
	AggregateKind  AggregateKind        `json:"aggregateKind"`
	AggregateID    string               `json:"aggregateId"`
	CommandType    CommandType          `json:"commandType"`
	AcceptedAt     time.Time            `json:"acceptedAt"`
	ResultSequence int64                `json:"resultSequence"`
	Status         CommandReceiptStatus `json:"status"`
	Error          string               `json:"error,omitempty"`
}
