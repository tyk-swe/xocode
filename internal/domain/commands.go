package domain

import "time"

type CommandType string

const (
	CmdThreadCreate             CommandType = "thread.create"
	CmdThreadArchive            CommandType = "thread.archive"
	CmdThreadUnarchive          CommandType = "thread.unarchive"
	CmdThreadDelete             CommandType = "thread.delete"
	CmdThreadMetadataUpdate     CommandType = "thread.metadata.update"
	CmdThreadWorkspaceMove      CommandType = "thread.workspace.move"
	CmdThreadPinSet             CommandType = "thread.pin.set"
	CmdThreadOrderSet           CommandType = "thread.order.set"
	CmdThreadSettleSet          CommandType = "thread.settle.set"
	CmdThreadAutoSettleSet      CommandType = "thread.auto-settle.set"
	CmdThreadAutoSettle         CommandType = "thread.auto-settle"
	CmdThreadPendingSettleSet   CommandType = "thread.pending-settle.set"
	CmdThreadSnoozeSet          CommandType = "thread.snooze.set"
	CmdThreadReadMark           CommandType = "thread.read.mark"
	CmdThreadMarkUnread         CommandType = "thread.mark-unread"
	CmdThreadTagsUpdate         CommandType = "thread.tags.update"
	CmdThreadTitleRegenerate    CommandType = "thread.title.regenerate"
	CmdThreadTitleGenerated     CommandType = "thread.title.generated"
	CmdThreadToolOverridesSet   CommandType = "thread.tool-overrides.set"
	CmdThreadGoalUpdate         CommandType = "thread.goal.update"
	CmdThreadAdditionalDirsSet  CommandType = "thread.additional-dirs.set"
	CmdThreadBackgroundWaitSet  CommandType = "thread.background-wait.set"
	CmdThreadWorktreeAttach     CommandType = "thread.worktree.attach"
	CmdThreadBranchSync         CommandType = "thread.branch.sync"
	CmdThreadPullRequestLink    CommandType = "thread.pull-request.link"
	CmdThreadPullRequestUnlink  CommandType = "thread.pull-request.unlink"
	CmdThreadPullRequestWatch   CommandType = "thread.pull-request.watch"
	CmdThreadIssueLink          CommandType = "thread.issue.link"
	CmdThreadIssueUnlink        CommandType = "thread.issue.unlink"
	CmdThreadSendToUser         CommandType = "thread.send-to-user"
	CmdThreadModesSet           CommandType = "thread.modes.set"
	CmdThreadRuntimeModeSet     CommandType = "thread.runtime-mode.set"
	CmdThreadInteractionModeSet CommandType = "thread.interaction-mode.set"
	CmdThreadModelSelectionSet  CommandType = "thread.model-selection.set"
	CmdThreadStop               CommandType = "thread.stop"
	CmdThreadSessionRestart     CommandType = "thread.session.restart"
	CmdThreadResumeCancel       CommandType = "thread.resume.cancel"
	CmdThreadFork               CommandType = "thread.fork"
	CmdThreadMergeBack          CommandType = "thread.merge_back"
	CmdProviderSwitch           CommandType = "provider.switch"

	CmdMessageDispatch         CommandType = "message.dispatch"
	CmdRunInterrupt            CommandType = "run.interrupt"
	CmdRunForceStop            CommandType = "run.force-stop"
	CmdWorkflowCancel          CommandType = "workflow.cancel"
	CmdQueuedRunPromoteToSteer CommandType = "queued-message.promote-to-steer"
	CmdQueueResume             CommandType = "queue.resume"
	CmdQueuedRunStart          CommandType = "queued-run.start"
	CmdQueuedRunReorder        CommandType = "queued-run.reorder"
	CmdQueuedRunCancel         CommandType = "queued-run.cancel"
	CmdQueuedRunEdit           CommandType = "queued-run.edit"
	CmdPreparedRunRetry        CommandType = "prepared-run.retry"

	CmdRuntimeRequestRespond CommandType = "runtime-request.respond"

	CmdCheckpointRollback         CommandType = "checkpoint.rollback"
	CmdCheckpointCaptureComplete  CommandType = "checkpoint.capture.complete"
	CmdCheckpointRollbackComplete CommandType = "checkpoint.rollback.complete"
	CmdCheckpointRollbackFail     CommandType = "checkpoint.rollback.fail"
	CmdCheckpointRedo             CommandType = "checkpoint.redo"
	CmdCheckpointRedoComplete     CommandType = "checkpoint.redo.complete"
	CmdCheckpointRedoFail         CommandType = "checkpoint.redo.fail"

	CmdDelegatedTaskRequest     CommandType = "delegated_task.request"
	CmdDelegatedTaskQuestion    CommandType = "delegated_task.question"
	CmdDelegatedTaskComplete    CommandType = "delegated_task.complete"
	CmdDelegatedTaskWakePolicy  CommandType = "delegated_task.wake-policy"
	CmdDelegatedTaskAcknowledge CommandType = "delegated_task.completion-delivery.acknowledge"
	CmdDelegatedTaskDispose     CommandType = "delegated_task.completion-delivery.dispose"
	CmdSubagentStop             CommandType = "subagent.stop"

	CmdProviderSessionDetach       CommandType = "provider-session.detach"
	CmdProviderTurnFailed          CommandType = "provider-turn.failed"
	CmdRunOutputSubmit             CommandType = "run.output.submit"
	CmdProjectSettleScriptComplete CommandType = "project-settle-script.complete"
	CmdWorkspacePrepare            CommandType = "workspace.prepare"
	CmdLifecycleHookRecord         CommandType = "lifecycle-hook.record"
)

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

type Command interface {
	GetCommandID() CommandID
	GetThreadID() ThreadID
	GetType() CommandType
}

type BaseCommand struct {
	CommandID CommandID   `json:"commandId"`
	ThreadID  ThreadID    `json:"threadId"`
	Type      CommandType `json:"type"`
}

func NewBaseCommand(threadID ThreadID, typ CommandType) BaseCommand {
	return BaseCommand{
		CommandID: NewCommandID(),
		ThreadID:  threadID,
		Type:      typ,
	}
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
	OutputSchema      map[string]any     `json:"outputSchema,omitzero"`
}

type ThreadArchiveCommand struct {
	BaseCommand
}

type ThreadUnarchiveCommand struct {
	BaseCommand
}

type ThreadSessionRestartCommand struct {
	BaseCommand
}

type ThreadDeleteCommand struct {
	BaseCommand
	OnlyIfUnused bool `json:"onlyIfUnused,omitempty"`
}

type ThreadMetadataUpdateCommand struct {
	BaseCommand
	Tags         []string `json:"tags,omitzero"`
	Title        *string  `json:"title,omitempty"`
	Branch       *string  `json:"branch,omitempty"`
	WorktreePath *string  `json:"worktreePath,omitempty"`
}

type ThreadTagsUpdateCommand struct {
	BaseCommand
	Tags []string `json:"tags"`
}

type ThreadWorkspaceMoveCommand struct {
	BaseCommand
	ProjectID            ProjectID `json:"projectId"`
	WorktreePath         string    `json:"worktreePath,omitempty"`
	ExpectedProjectID    ProjectID `json:"expectedProjectId"`
	ExpectedWorktreePath string    `json:"expectedWorktreePath,omitempty"`
}

type ThreadTitleRegenerateCommand struct {
	BaseCommand
}

type ThreadTitleGeneratedCommand struct {
	BaseCommand
	Title    string `json:"title"`
	Replaces string `json:"replaces"`
}

type ThreadPinSetCommand struct {
	BaseCommand
	Pinned bool `json:"pinned"`
}

type ThreadOrderSetCommand struct {
	BaseCommand
	Order int64 `json:"order"`
}

type ThreadSettleSetCommand struct {
	BaseCommand
	Settled bool `json:"settled"`
}

type ThreadAutoSettleSetCommand struct {
	BaseCommand
	Disabled bool `json:"disabled"`
}

type ThreadAutoSettleCommand struct {
	BaseCommand
	InactivityDays              float64                   `json:"inactivityDays"`
	SettleOnPullRequestTerminal bool                      `json:"settleOnPullRequestTerminal"`
	KeepThreadsWithPullRequests bool                      `json:"keepThreadsWithPullRequests"`
	PullRequests                []ThreadLinkedPullRequest `json:"pullRequests,omitempty"`
}

type ThreadGoalAction string

const (
	ThreadGoalActionSet      ThreadGoalAction = "set"
	ThreadGoalActionPause    ThreadGoalAction = "pause"
	ThreadGoalActionResume   ThreadGoalAction = "resume"
	ThreadGoalActionClear    ThreadGoalAction = "clear"
	ThreadGoalActionComplete ThreadGoalAction = "complete"
	ThreadGoalActionBlock    ThreadGoalAction = "blocked"
)

type ThreadGoalUpdateCommand struct {
	BaseCommand
	Action   ThreadGoalAction `json:"action"`
	Criteria string           `json:"criteria,omitempty"`
	MaxTurns int              `json:"maxTurns,omitempty"`
	Summary  string           `json:"summary,omitempty"`
}

type ThreadAdditionalDirsSetCommand struct {
	BaseCommand
	AdditionalDirs []string `json:"additionalDirs,omitempty"`
}

type ThreadReadMarkCommand struct {
	BaseCommand
}

type ThreadModesSetCommand struct {
	BaseCommand
	RuntimeMode     RuntimeMode     `json:"runtimeMode"`
	InteractionMode InteractionMode `json:"interactionMode"`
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

type WorkflowCancelCommand struct {
	BaseCommand
	RunID  WorkflowRunID `json:"runId"`
	Reason string        `json:"reason,omitempty"`
}

type ThreadStopCommand struct {
	BaseCommand
	Reason             string `json:"reason,omitempty"`
	StopDelegatedTasks bool   `json:"stopDelegatedTasks,omitempty"`
}

type ThreadResumeCancelCommand struct {
	BaseCommand
}

type ThreadForkCommand struct {
	BaseCommand
	PermissionCeiling *PermissionCeiling    `json:"permissionCeiling,omitempty"`
	SourceThreadID    ThreadID              `json:"sourceThreadId"`
	TargetThreadID    ThreadID              `json:"targetThreadId"`
	SourcePoint       ThreadForkSourcePoint `json:"sourcePoint"`
	Title             string                `json:"title,omitempty"`
	SideChat          bool                  `json:"sideChat,omitempty"`
	Group             *ThreadGroup          `json:"group,omitempty"`
	ModelSelection    *ModelSelection       `json:"modelSelection,omitempty"`
	Workspace         *WorkspaceStrategy    `json:"workspace,omitempty"`
	CreatedBy         Actor                 `json:"createdBy"`
	CreationSource    CreationSource        `json:"creationSource"`
}

type ThreadMergeBackCommand struct {
	BaseCommand
	SourceRunID *RunID `json:"sourceRunId,omitempty"`
}

type ProviderSwitchCommand struct {
	BaseCommand
	ModelSelection  ModelSelection   `json:"modelSelection"`
	RuntimeMode     *RuntimeMode     `json:"runtimeMode,omitempty"`
	InteractionMode *InteractionMode `json:"interactionMode,omitempty"`
}

type MessageDispatchCommand struct {
	BaseCommand
	MessageID             MessageID          `json:"messageId"`
	Text                  string             `json:"text"`
	Attachments           []ChatAttachment   `json:"attachments,omitempty"`
	ModelSelection        *ModelSelection    `json:"modelSelection,omitempty"`
	AllowProviderOverride bool               `json:"allowProviderOverride,omitempty"`
	RuntimeMode           *RuntimeMode       `json:"runtimeMode,omitempty"`
	InteractionMode       *InteractionMode   `json:"interactionMode,omitempty"`
	DispatchMode          DispatchMode       `json:"dispatchMode"`
	DeliveryIntent        string             `json:"deliveryIntent,omitempty"` // "auto" | "steer" | "restart"
	ExplicitQueue         bool               `json:"explicitQueue,omitempty"`
	FreshContext          bool               `json:"freshContext,omitempty"`
	OutputSchema          map[string]any     `json:"outputSchema,omitzero"`
	CreatedBy             Actor              `json:"createdBy"`
	CreationSource        CreationSource     `json:"creationSource"`
	SenderThreadID        *ThreadID          `json:"senderThreadId,omitempty"`
	PermissionCeiling     *PermissionCeiling `json:"permissionCeiling,omitempty"`
	Notification          bool               `json:"notification,omitempty"`
	UsageLimitRetryOf     RunID              `json:"usageLimitRetryOf,omitempty"`
	ScheduledTaskID       ScheduledTaskID    `json:"scheduledTaskId,omitempty"`
}

type MessageDelivery struct {
	DispatchMode   DispatchMode
	DeliveryIntent string
	ExplicitQueue  bool
}

func DeliveryFor(mode DispatchModeType) MessageDelivery {
	return MessageDelivery{
		DispatchMode:   DispatchMode{Type: mode},
		DeliveryIntent: deliveryIntent(mode),
		ExplicitQueue:  mode == DispatchQueueAfterActive,
	}
}

func deliveryIntent(mode DispatchModeType) string {
	switch mode {
	case DispatchSteerActive:
		return "steer"
	case DispatchRestartActive:
		return "restart"
	default:
		return "auto"
	}
}

type RunInterruptCommand struct {
	BaseCommand
	RunID  RunID  `json:"runId"`
	Reason string `json:"reason,omitempty"`
}

type RunForceStopCommand struct {
	BaseCommand
	RunID  RunID  `json:"runId"`
	Reason string `json:"reason,omitempty"`
}

type QueuedRunPromoteToSteerCommand struct {
	BaseCommand
	QueuedRunID RunID `json:"queuedRunId"`
	TargetRunID RunID `json:"targetRunId"`
}

type QueueResumeCommand struct {
	BaseCommand
}

type PreparedRunRetryCommand struct {
	BaseCommand
}

type QueuedRunStartCommand struct {
	BaseCommand
	RunID RunID `json:"runId"`
}

type QueuedRunReorderCommand struct {
	BaseCommand
	RunID       RunID  `json:"runId"`
	BeforeRunID *RunID `json:"beforeRunId,omitempty"`
}

type QueuedRunCancelCommand struct {
	BaseCommand
	RunID RunID `json:"runId"`
}

const NewAttachmentSlot = ""

type QueueAttachmentEdit struct {
	OriginalIDs []string `json:"originalIds"`
	Order       []string `json:"order"`
}

type QueuedRunEditCommand struct {
	BaseCommand
	AttachmentEdit *QueueAttachmentEdit `json:"attachmentEdit,omitempty"`
	RunID          RunID                `json:"runId"`
	Text           string               `json:"text"`
	ModelSelection *ModelSelection      `json:"modelSelection,omitempty"`
	Attachments    []ChatAttachment     `json:"attachments,omitempty"`
}

type RuntimeRequestRespondCommand struct {
	BaseCommand
	SenderThreadID    *ThreadID           `json:"senderThreadId,omitempty"`
	PermissionCeiling *PermissionCeiling  `json:"permissionCeiling,omitempty"`
	RequestID         RuntimeRequestID    `json:"requestId"`
	Decision          *ApprovalDecision   `json:"decision,omitempty"`
	Feedback          string              `json:"feedback,omitempty"`
	Answers           UserInputAnswers    `json:"answers,omitempty"`
	Attachments       []ChatAttachment    `json:"attachments,omitempty"`
	AnswerAttachments map[string][]string `json:"answerAttachments,omitempty"`
}

type CheckpointRollbackCommand struct {
	BaseCommand
	ScopeID             CheckpointScopeID `json:"scopeId"`
	CheckpointID        CheckpointID      `json:"checkpointId"`
	RestoreFiles        bool              `json:"restoreFiles"`
	RestoreConversation *bool             `json:"restoreConversation,omitempty"`
}

func (c CheckpointRollbackCommand) ShouldRestoreConversation() bool {
	return c.RestoreConversation == nil || *c.RestoreConversation
}

type CheckpointCaptureCompleteCommand struct {
	BaseCommand
	Checkpoint Checkpoint       `json:"checkpoint"`
	Scope      *CheckpointScope `json:"scope,omitempty"`
}

type CheckpointRollbackCompleteCommand struct {
	BaseCommand
	RequestID               CommandID         `json:"requestId"`
	ScopeID                 CheckpointScopeID `json:"scopeId"`
	CheckpointID            CheckpointID      `json:"checkpointId"`
	RestoredRef             CheckpointRef     `json:"restoredRef,omitempty"`
	RedoRef                 CheckpointRef     `json:"redoRef,omitempty"`
	RestoreFiles            bool              `json:"restoreFiles,omitempty"`
	RestoreConversation     *bool             `json:"restoreConversation,omitempty"`
	RewoundProviderThreadID *ProviderThreadID `json:"rewoundProviderThreadId,omitempty"`
}

func (c CheckpointRollbackCompleteCommand) ShouldRestoreConversation() bool {
	return c.RestoreConversation == nil || *c.RestoreConversation
}

type CheckpointRollbackFailCommand struct {
	BaseCommand
	RequestID CommandID `json:"requestId"`
	Message   string    `json:"message"`
}

type CheckpointRedoCommand struct {
	BaseCommand
}

type CheckpointRedoCompleteCommand struct {
	BaseCommand
	RequestID CommandID `json:"requestId"`
}

type CheckpointRedoFailCommand struct {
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
	CompletionWake  CompletionWake     `json:"completionWake,omitempty"`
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

type DelegatedTaskWakePolicyCommand struct {
	BaseCommand
	SubagentID     NodeID         `json:"subagentId"`
	CompletionWake CompletionWake `json:"completionWake"`
}

type DelegatedTaskAcknowledgeCommand struct {
	BaseCommand
	SubagentID NodeID `json:"subagentId"`
}

type DelegatedTaskDisposeCommand struct {
	BaseCommand
	SubagentID NodeID `json:"subagentId"`
}

type SubagentStopCommand struct {
	BaseCommand
	Reason     string `json:"reason,omitempty"`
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

type RunOutputSubmitCommand struct {
	BaseCommand
	RunID RunID `json:"runId"`
	Value any   `json:"value"`
}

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

type ThreadInboxInput struct {
	ThreadID ThreadID
	Action   CommandType
	Until    string
}
