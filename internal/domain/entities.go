package domain

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

type RepoScriptTrust struct {
	ScriptsHash string    `json:"scriptsHash"`
	TrustedAt   time.Time `json:"trustedAt"`
}

type WorktreeSubmoduleMode string

const (
	WorktreeSubmodulesNone      WorktreeSubmoduleMode = "none"
	WorktreeSubmodulesInit      WorktreeSubmoduleMode = "init"
	WorktreeSubmodulesRecursive WorktreeSubmoduleMode = "recursive"
)

func ValidWorktreeSubmoduleMode(mode WorktreeSubmoduleMode) bool {
	switch mode {
	case "", WorktreeSubmodulesNone, WorktreeSubmodulesInit, WorktreeSubmodulesRecursive:
		return true
	default:
		return false
	}
}

type WorktreePolicy struct {
	BaseDir            string                `json:"baseDir,omitempty"`
	BranchTemplate     string                `json:"branchTemplate,omitempty"`
	Submodules         WorktreeSubmoduleMode `json:"submodules,omitempty"`
	SparsePatternsPath string                `json:"sparsePatternsPath,omitempty"`
	LayoutHook         string                `json:"layoutHook,omitempty"`
}

type WorktreeCleanupPolicy struct {
	Enabled           *bool    `json:"enabled,omitempty"`
	InactiveAfterDays *float64 `json:"inactiveAfterDays,omitempty"`
	CleanSettled      *bool    `json:"cleanSettled,omitempty"`
	CleanMergedPR     *bool    `json:"cleanMergedPr,omitempty"`
	ProtectDirty      *bool    `json:"protectDirty,omitempty"`
}

type ProjectRepository struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Tracked bool   `json:"tracked,omitempty"`
}

type ThreadRepoWorktree struct {
	Name         string `json:"name"`
	RepoPath     string `json:"repoPath"`
	WorktreePath string `json:"worktreePath"`
	Branch       string `json:"branch,omitempty"`
	Owned        bool   `json:"owned,omitempty"`
}

type Project struct {
	TrustedWorkflowTriggers    []string                            `json:"trustedWorkflowTriggers,omitempty"`
	Scratch                    bool                                `json:"scratch,omitempty"`
	ID                         ProjectID                           `json:"id"`
	Title                      string                              `json:"title"`
	WorkspaceRoot              string                              `json:"workspaceRoot"`
	DefaultModelSelection      *ModelSelection                     `json:"defaultModelSelection,omitempty"`
	DefaultUseWorktree         bool                                `json:"defaultUseWorktree,omitempty"`
	DefaultUseWorktreeOverride *bool                               `json:"defaultUseWorktreeOverride,omitempty"`
	DefaultStartFromOrigin     *bool                               `json:"defaultStartFromOrigin,omitempty"`
	DefaultAutoPull            *bool                               `json:"defaultAutoPull,omitempty"`
	Scripts                    []ProjectScript                     `json:"scripts,omitempty"`
	PermissionRules            []PermissionRule                    `json:"permissionRules,omitempty"`
	TrustedRepoScripts         *RepoScriptTrust                    `json:"trustedRepoScripts,omitempty"`
	MCPServerOverrides         map[string]MCPServerProjectOverride `json:"mcpServerOverrides,omitempty"`
	DisabledSkillsOverride     map[string]bool                     `json:"disabledSkillsOverride,omitempty"`
	IssueTracker               *IssueTracker                       `json:"issueTracker,omitempty"`
	IssueTrackers              []IssueTracker                      `json:"issueTrackers,omitempty"`
	CreatedAt                  time.Time                           `json:"createdAt"`
	UpdatedAt                  time.Time                           `json:"updatedAt"`
	ArchivedAt                 *time.Time                          `json:"archivedAt,omitempty"`
	DeletedAt                  *time.Time                          `json:"deletedAt,omitempty"`
	Repositories               []ProjectRepository                 `json:"repositories,omitempty"`
	TrackedFolders             []string                            `json:"trackedFolders,omitempty"`
	IgnoredRepos               []string                            `json:"ignoredRepos,omitempty"`
	WorktreePolicy             *WorktreePolicy                     `json:"worktreePolicy,omitempty"`
	WorktreeCleanup            *WorktreeCleanupPolicy              `json:"worktreeCleanup,omitempty"`
}

type IssueTrackerKind string

const (
	IssueTrackerLinear IssueTrackerKind = "linear"
	IssueTrackerJira   IssueTrackerKind = "jira"
)

type IssueTracker struct {
	Kind             IssueTrackerKind `json:"kind"`
	Scope            string           `json:"scope"`
	AdditionalScopes []string         `json:"additionalScopes,omitempty"`
	Site             string           `json:"site,omitempty"`
	Email            string           `json:"email,omitempty"`
	TokenRef         SecretRef        `json:"tokenRef,omitempty"`
}

func (t IssueTracker) Scopes() []string {
	scopes := make([]string, 0, 1+len(t.AdditionalScopes))
	add := func(raw string) {
		key := strings.ToUpper(strings.TrimSpace(raw))
		if key == "" || slices.Contains(scopes, key) {
			return
		}
		scopes = append(scopes, key)
	}
	add(t.Scope)
	for _, s := range t.AdditionalScopes {
		add(s)
	}
	return scopes
}

func (t IssueTracker) MatchesScope(scope string) bool {
	target := strings.ToUpper(strings.TrimSpace(scope))
	if target == "" {
		return false
	}
	return slices.Contains(t.Scopes(), target)
}

func (t IssueTracker) WithScope(scope string) IssueTracker {
	out := t
	out.Scope = strings.ToUpper(strings.TrimSpace(scope))
	out.AdditionalScopes = nil
	return out
}

func (p *Project) UnmarshalJSON(raw []byte) error {
	type projectAlias Project
	var decoded projectAlias
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return err
	}
	*p = Project(decoded)
	if len(p.IssueTrackers) == 0 && p.IssueTracker != nil {
		p.IssueTrackers = []IssueTracker{*p.IssueTracker}
	}
	return nil
}

func (p Project) EffectiveIssueTrackers() []IssueTracker {
	if len(p.IssueTrackers) > 0 {
		return slices.Clone(p.IssueTrackers)
	}
	if p.IssueTracker != nil {
		return []IssueTracker{*p.IssueTracker}
	}
	return nil
}

func (p Project) HasIssueTrackers() bool {
	return len(p.EffectiveIssueTrackers()) > 0
}

type ThreadRelationship string

const (
	ThreadRelationshipFork     ThreadRelationship = "fork"
	ThreadRelationshipSubagent ThreadRelationship = "subagent"
)

type ThreadLineage struct {
	ParentThreadID          *ThreadID           `json:"parentThreadId,omitempty"`
	RelationshipToParent    *ThreadRelationship `json:"relationshipToParent,omitempty"`
	RootThreadID            ThreadID            `json:"rootThreadId"`
	WorkflowStep            bool                `json:"workflowStep,omitempty"`
	SideChat                bool                `json:"sideChat,omitempty"`
	SideChatContextThreadID *ThreadID           `json:"sideChatContextThreadId,omitempty"`
}

func (l ThreadLineage) IsDelegatedTask() bool {
	return l.ParentThreadID != nil && l.RelationshipToParent != nil && *l.RelationshipToParent == ThreadRelationshipSubagent
}

func IsListedThreadLineage(lineage ThreadLineage) bool {
	return !lineage.WorkflowStep && !lineage.SideChat && (lineage.RelationshipToParent == nil || *lineage.RelationshipToParent != ThreadRelationshipSubagent)
}

type ThreadGroup struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

func NormalizeThreadGroupTitle(title string) string {
	normalized := strings.Join(strings.Fields(title), " ")
	if normalized == "" {
		return "Thread group"
	}
	return normalized
}

func NewThreadGroup(title string) ThreadGroup {
	return ThreadGroup{
		ID:    uuid.NewString(),
		Title: NormalizeThreadGroupTitle(title),
	}
}

func CanShareThreadGroup(thread AppThread) bool {
	return thread.DeletedAt == nil && IsListedThreadLineage(thread.Lineage)
}

type ThreadWorkflowOrigin struct {
	RunID    WorkflowRunID `json:"runId"`
	Workflow string        `json:"workflow"`
	Step     string        `json:"step"`
}

type ThreadForkOrigin struct {
	Type             string           `json:"type"` // "run" | "node" | "provider_thread" | "checkpoint"
	ThreadID         ThreadID         `json:"threadId,omitempty"`
	RunID            RunID            `json:"runId,omitempty"`
	NodeID           NodeID           `json:"nodeId,omitempty"`
	CheckpointID     CheckpointID     `json:"checkpointId,omitempty"`
	ProviderThreadID ProviderThreadID `json:"providerThreadId,omitempty"`
	ProviderTurnID   ProviderTurnID   `json:"providerTurnId,omitempty"`
}

type ThreadForkSourcePoint struct {
	Type         string       `json:"type"` // "latest_stable" | "run" | "checkpoint"
	RunID        RunID        `json:"runId,omitempty"`
	CheckpointID CheckpointID `json:"checkpointId,omitempty"`
}

const WorkspaceStrategyWorktree = "worktree"

type WorkspaceStrategy struct {
	Type            string `json:"type"` // "root" | "existing_worktree" | "worktree"
	Branch          string `json:"branch,omitempty"`
	BaseRef         string `json:"baseRef,omitempty"`
	StartFromOrigin *bool  `json:"startFromOrigin,omitempty"`
	WorktreePath    string `json:"worktreePath,omitempty"`
}

type PreparationPhase string

const (
	PreparationPhaseWorktree PreparationPhase = "worktree"
	PreparationPhaseSetup    PreparationPhase = "setup"
)

type RunPreparation struct {
	Phase        PreparationPhase `json:"phase"`
	WorktreePath string           `json:"worktreePath"`
	BaseRef      string           `json:"baseRef,omitempty"`
	RunSetup     bool             `json:"runSetup,omitempty"`
}

type ThreadGoalStatus string

const (
	ThreadGoalActive    ThreadGoalStatus = "active"
	ThreadGoalPaused    ThreadGoalStatus = "paused"
	ThreadGoalCompleted ThreadGoalStatus = "completed"
	ThreadGoalStopped   ThreadGoalStatus = "stopped"
)

const DefaultGoalMaxTurns = 10

type ThreadGoal struct {
	Criteria       string           `json:"criteria"`
	Status         ThreadGoalStatus `json:"status"`
	CompletedTurns int              `json:"completedTurns"`
	MaxTurns       int              `json:"maxTurns"`
	Summary        string           `json:"summary,omitempty"`
	UpdatedAt      time.Time        `json:"updatedAt"`
}

func (g *ThreadGoal) IsActive() bool {
	return g != nil && g.Status == ThreadGoalActive
}

func (g *ThreadGoal) EffectiveMaxTurns() int {
	if g == nil || g.MaxTurns <= 0 {
		return DefaultGoalMaxTurns
	}
	return g.MaxTurns
}

type ContinuationChain struct {
	Count      int         `json:"count,omitempty"`
	Timestamps []time.Time `json:"timestamps,omitempty"`
}

type AppThread struct {
	ID                      ThreadID                  `json:"id"`
	ProjectID               ProjectID                 `json:"projectId"`
	Title                   string                    `json:"title"`
	GenerateTitle           bool                      `json:"generateTitle,omitempty"`
	ProviderInstanceID      ProviderInstanceID        `json:"providerInstanceId"`
	ModelSelection          ModelSelection            `json:"modelSelection"`
	RuntimeMode             RuntimeMode               `json:"runtimeMode"`
	InteractionMode         InteractionMode           `json:"interactionMode"`
	Branch                  string                    `json:"branch,omitempty"`
	WorktreePath            string                    `json:"worktreePath,omitempty"`
	WorktreeOwned           bool                      `json:"worktreeOwned,omitempty"`
	RepoWorktrees           []ThreadRepoWorktree      `json:"repoWorktrees,omitempty"`
	WorktreeCleanedAt       *time.Time                `json:"worktreeCleanedAt,omitempty"`
	AdditionalDirs          []string                  `json:"additionalDirs,omitempty"`
	ActiveProviderThreadID  *ProviderThreadID         `json:"activeProviderThreadId,omitempty"`
	Lineage                 ThreadLineage             `json:"lineage"`
	Group                   *ThreadGroup              `json:"group,omitempty"`
	ForkedFrom              *ThreadForkOrigin         `json:"forkedFrom,omitempty"`
	WorkflowOrigin          *ThreadWorkflowOrigin     `json:"workflowOrigin,omitempty"`
	CreatedBy               Actor                     `json:"createdBy"`
	CreationSource          CreationSource            `json:"creationSource"`
	RollbackRequestID       *CommandID                `json:"rollbackRequestId,omitempty"`
	RollbackFailure         *RollbackFailure          `json:"rollbackFailure,omitempty"`
	RollbackRedo            *RollbackRedoSnapshot     `json:"rollbackRedo,omitempty"`
	CreatedAt               time.Time                 `json:"createdAt"`
	UpdatedAt               time.Time                 `json:"updatedAt"`
	PinnedAt                *time.Time                `json:"pinnedAt,omitempty"`
	ManualOrder             int64                     `json:"manualOrder,omitempty"`
	SettledAt               *time.Time                `json:"settledAt,omitempty"`
	AutoSettleDisabledAt    *time.Time                `json:"autoSettleDisabledAt,omitempty"`
	PendingSettle           bool                      `json:"pendingSettle,omitempty"`
	SnoozedUntil            *time.Time                `json:"snoozedUntil,omitempty"`
	Tags                    []string                  `json:"tags,omitempty"`
	ToolOverrides           *ThreadToolOverrides      `json:"toolOverrides,omitempty"`
	Goal                    *ThreadGoal               `json:"goal,omitempty"`
	BackgroundWaits         []BackgroundWaitTask      `json:"backgroundWaits,omitempty"`
	CancelledBackgroundWork []CancelledBackgroundWork `json:"cancelledBackgroundWork,omitempty"`
	ContinuationChain       *ContinuationChain        `json:"continuationChain,omitempty"`
	LinkedPullRequests      []ThreadLinkedPullRequest `json:"linkedPullRequests,omitempty"`
	LinkedIssues            []ThreadLinkedIssue       `json:"linkedIssues,omitempty"`
	ExplicitUnread          bool                      `json:"explicitUnread,omitempty"`
	LastReadAt              *time.Time                `json:"lastReadAt,omitempty"`
	ArchivedAt              *time.Time                `json:"archivedAt,omitempty"`
	DeletedAt               *time.Time                `json:"deletedAt,omitempty"`
}

func (t AppThread) IsIsolatedWorktree() bool {
	return strings.TrimSpace(t.WorktreePath) != "" || len(t.RepoWorktrees) > 0
}

func (t *AppThread) UnmarshalJSON(data []byte) error {
	type alias AppThread
	var raw struct {
		*alias
		Tags json.RawMessage `json:"tags,omitempty"`
	}
	raw.alias = (*alias)(t)
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	t.Tags = DecodeStoredThreadTags(raw.Tags)
	return nil
}

type RollbackFailure struct {
	RequestID CommandID `json:"requestId"`
	Message   string    `json:"message"`
}

type RedoRunState struct {
	RunID          RunID     `json:"runId"`
	PreviousStatus RunStatus `json:"previousStatus"`
}

type RedoPlanState struct {
	PlanID         PlanID             `json:"planId"`
	PreviousStatus PlanArtifactStatus `json:"previousStatus"`
}

type RedoCheckpointState struct {
	CheckpointID   CheckpointID     `json:"checkpointId"`
	PreviousStatus CheckpointStatus `json:"previousStatus"`
}

type RollbackRedoSnapshot struct {
	RedoRef              CheckpointRef         `json:"redoRef,omitempty"`
	ScopeID              CheckpointScopeID     `json:"scopeId,omitempty"`
	TargetCheckpointID   CheckpointID          `json:"targetCheckpointId"`
	TargetOrdinal        int                   `json:"targetOrdinal"`
	RestoredFiles        bool                  `json:"restoredFiles"`
	RestoredConversation bool                  `json:"restoredConversation"`
	RolledBackRuns       []RedoRunState        `json:"rolledBackRuns,omitempty"`
	SupersededPlans      []RedoPlanState       `json:"supersededPlans,omitempty"`
	StaleCheckpoints     []RedoCheckpointState `json:"staleCheckpoints,omitempty"`
	CreatedAt            time.Time             `json:"createdAt"`
}

type ContextTransferType string

const (
	ContextTransferFork            ContextTransferType = "fork"
	ContextTransferProviderHandoff ContextTransferType = "provider_handoff"
	ContextTransferMergeBack       ContextTransferType = "merge_back"
	ContextTransferSubagentSpawn   ContextTransferType = "subagent_spawn"
	ContextTransferSubagentResult  ContextTransferType = "subagent_result"
)

type ContextTransferStatus string

const (
	ContextTransferPending          ContextTransferStatus = "pending"
	ContextTransferResolvedNative   ContextTransferStatus = "resolved_native"
	ContextTransferResolvedPortable ContextTransferStatus = "resolved_portable"
	ContextTransferFailed           ContextTransferStatus = "failed"
	ContextTransferConsumed         ContextTransferStatus = "consumed"
	ContextTransferSuperseded       ContextTransferStatus = "superseded"
)

type ContextSourcePoint struct {
	ThreadID          ThreadID      `json:"threadId"`
	RunID             *RunID        `json:"runId,omitempty"`
	CheckpointID      *CheckpointID `json:"checkpointId,omitempty"`
	TurnItemID        *TurnItemID   `json:"turnItemId,omitempty"`
	ProviderThreadRef *ProviderRef  `json:"providerThreadRef,omitempty"`
	ProviderTurnRef   *ProviderRef  `json:"providerTurnRef,omitempty"`
}

type ContextTransferResolution struct {
	Strategy          string            `json:"strategy"` // "native_fork" | "portable_context" | "delta_context" | "fork_delta_context" | "checkpoint_context"
	ProviderThreadRef *ProviderRef      `json:"providerThreadRef,omitempty"`
	ContextHandoffID  *ContextHandoffID `json:"contextHandoffId,omitempty"`
}

type ContextTransfer struct {
	ID                       ContextTransferID          `json:"id"`
	Type                     ContextTransferType        `json:"type"`
	SourceThreadID           ThreadID                   `json:"sourceThreadId"`
	TargetThreadID           ThreadID                   `json:"targetThreadId"`
	SourcePoint              ContextSourcePoint         `json:"sourcePoint"`
	BasePoint                *ContextSourcePoint        `json:"basePoint,omitempty"`
	SourceProviderInstanceID *ProviderInstanceID        `json:"sourceProviderInstanceId,omitempty"`
	TargetProviderInstanceID *ProviderInstanceID        `json:"targetProviderInstanceId,omitempty"`
	TargetRunID              *RunID                     `json:"targetRunId,omitempty"`
	Status                   ContextTransferStatus      `json:"status"`
	Resolution               *ContextTransferResolution `json:"resolution,omitempty"`
	CreatedBy                Actor                      `json:"createdBy"`
	Error                    string                     `json:"error,omitempty"`
	CreatedAt                time.Time                  `json:"createdAt"`
	UpdatedAt                time.Time                  `json:"updatedAt"`
	ConsumedAt               *time.Time                 `json:"consumedAt,omitempty"`
}

type HistoricalMessage struct {
	Role             MessageRole       `json:"role"`
	Text             string            `json:"text"`
	RunStatus        RunStatus         `json:"runStatus,omitempty"`
	ThreadID         ThreadID          `json:"threadId"`
	RunID            *RunID            `json:"runId,omitempty"`
	ItemID           TurnItemID        `json:"itemId"`
	ProviderThreadID *ProviderThreadID `json:"providerThreadId,omitempty"`
	Status           TurnItemStatus    `json:"status"`
	Kind             TurnItemType      `json:"kind"`
}

type ContextHandoffStrategy string

const (
	HandoffDeltaSinceTargetLastSeen ContextHandoffStrategy = "delta_since_target_last_seen"
	HandoffForkDeltaSummary         ContextHandoffStrategy = "fork_delta_summary"
	HandoffFullThreadSummary        ContextHandoffStrategy = "full_thread_summary"
	HandoffCheckpointSummary        ContextHandoffStrategy = "checkpoint_summary"
	HandoffManualContext            ContextHandoffStrategy = "manual_context"
)

const HandoffReasonContextOverflow = "context_overflow"

type ContextHandoffStatus string

const (
	ContextHandoffPending    ContextHandoffStatus = "pending"
	ContextHandoffReady      ContextHandoffStatus = "ready"
	ContextHandoffFailed     ContextHandoffStatus = "failed"
	ContextHandoffSuperseded ContextHandoffStatus = "superseded"
)

type ContextHandoffHistory struct {
	Messages        []HistoricalMessage `json:"messages"`
	Coverage        string              `json:"coverage"`
	OmittedItems    int                 `json:"omittedItems"`
	OmittedItemIDs  []TurnItemID        `json:"omittedItemIds,omitempty"`
	OmittedItemRefs []string            `json:"omittedItemRefs,omitempty"`
}

type ContextHandoffDelivery struct {
	NativeThreadID string       `json:"nativeThreadId"`
	Status         string       `json:"status"` // "pending" | "injected" | "inline"
	ItemIDs        []TurnItemID `json:"itemIds"`
	OmittedItemIDs []TurnItemID `json:"omittedItemIds,omitempty"`
}

type ContextHandoff struct {
	ID                          ContextHandoffID        `json:"id"`
	TransferID                  *ContextTransferID      `json:"transferId,omitempty"`
	ThreadID                    ThreadID                `json:"threadId"`
	TargetRunID                 RunID                   `json:"targetRunId"`
	FromProviderThreadIDs       []ProviderThreadID      `json:"fromProviderThreadIds"`
	ToProviderThreadID          ProviderThreadID        `json:"toProviderThreadId"`
	CoveredFromOrdinal          int                     `json:"coveredFromOrdinal"`
	CoveredToOrdinal            int                     `json:"coveredToOrdinal"`
	Strategy                    ContextHandoffStrategy  `json:"strategy"`
	Status                      ContextHandoffStatus    `json:"status"`
	SummaryMessageID            *MessageID              `json:"summaryMessageId,omitempty"`
	SummaryText                 string                  `json:"summaryText"`
	History                     *ContextHandoffHistory  `json:"history,omitempty"`
	Attachments                 []ChatAttachment        `json:"attachments,omitempty"`
	Delivery                    *ContextHandoffDelivery `json:"delivery,omitempty"`
	CreatedByProviderInstanceID *ProviderInstanceID     `json:"createdByProviderInstanceId,omitempty"`
	CreatedAt                   time.Time               `json:"createdAt"`
	UpdatedAt                   time.Time               `json:"updatedAt"`
}

type RunStatus string

const (
	RunStatusPreparing   RunStatus = "preparing"
	RunStatusQueued      RunStatus = "queued"
	RunStatusStarting    RunStatus = "starting"
	RunStatusRunning     RunStatus = "running"
	RunStatusWaiting     RunStatus = "waiting"
	RunStatusCompleted   RunStatus = "completed"
	RunStatusInterrupted RunStatus = "interrupted"
	RunStatusFailed      RunStatus = "failed"
	RunStatusCancelled   RunStatus = "cancelled"
	RunStatusRolledBack  RunStatus = "rolled_back"
)

const RunStoppedByProviderReason = "The provider stopped the turn"

func CompareQueueOrder(a, b Run) int {
	if a.QueuePosition != nil && b.QueuePosition != nil && *a.QueuePosition != *b.QueuePosition {
		return cmp.Compare(*a.QueuePosition, *b.QueuePosition)
	}
	return cmp.Compare(a.Ordinal, b.Ordinal)
}

func IsRunActive(s RunStatus) bool {
	switch s {
	case RunStatusPreparing, RunStatusStarting, RunStatusRunning, RunStatusWaiting:
		return true
	default:
		return false
	}
}

func IsRunTerminal(s RunStatus) bool {
	switch s {
	case RunStatusCompleted, RunStatusInterrupted, RunStatusFailed, RunStatusCancelled, RunStatusRolledBack:
		return true
	default:
		return false
	}
}

type RunOutput struct {
	Value       any       `json:"value"`
	SubmittedAt time.Time `json:"submittedAt"`
}

func (out *RunOutput) UnmarshalJSON(raw []byte) error {
	type fields RunOutput
	return UnmarshalWithNumbers(raw, (*fields)(out))
}

type Run struct {
	ID                         RunID              `json:"id"`
	ThreadID                   ThreadID           `json:"threadId"`
	Ordinal                    int                `json:"ordinal"`
	ProviderInstanceID         ProviderInstanceID `json:"providerInstanceId"`
	ModelSelection             ModelSelection     `json:"modelSelection"`
	RuntimeMode                *RuntimeMode       `json:"runtimeMode,omitempty"`
	InteractionMode            *InteractionMode   `json:"interactionMode,omitempty"`
	ProviderThreadID           *ProviderThreadID  `json:"providerThreadId,omitempty"`
	UserMessageID              MessageID          `json:"userMessageId"`
	RootNodeID                 *NodeID            `json:"rootNodeId,omitempty"`
	ActiveAttemptID            *RunAttemptID      `json:"activeAttemptId,omitempty"`
	Status                     RunStatus          `json:"status"`
	QueuePosition              *int               `json:"queuePosition,omitempty"`
	QueueHeld                  bool               `json:"queueHeld,omitempty"`
	ExplicitQueue              bool               `json:"explicitQueue,omitempty"`
	SteerWhenReadyRunID        *RunID             `json:"steerWhenReadyRunId,omitempty"`
	CheckpointID               *CheckpointID      `json:"checkpointId,omitempty"`
	ContextHandoffID           *ContextHandoffID  `json:"contextHandoffId,omitempty"`
	RestartContinuationOfRunID *RunID             `json:"restartContinuationOfRunId,omitempty"`
	ManualContinuationOfRunID  *RunID             `json:"manualContinuationOfRunId,omitempty"`
	DelegatedTaskID            *NodeID            `json:"delegatedTaskId,omitempty"`
	Notification               bool               `json:"notification,omitempty"`
	CompletionTaskIDs          []NodeID           `json:"completionTaskIds,omitempty"`
	ContinuesSessionID         *ProviderSessionID `json:"continuesSessionId,omitempty"`
	GoalContinuation           bool               `json:"goalContinuation,omitempty"`
	UsageLimitRetryCancelled   bool               `json:"usageLimitRetryCancelled,omitempty"`
	ScheduledTaskID            ScheduledTaskID    `json:"scheduledTaskId,omitempty"`
	FreshContext               bool               `json:"freshContext,omitempty"`
	WorkspacePreparation       *RunPreparation    `json:"workspacePreparation,omitempty"`
	OutputSchema               map[string]any     `json:"outputSchema,omitzero"`
	PermissionCeiling          *PermissionCeiling `json:"permissionCeiling,omitempty"`
	ExecutedModel              string             `json:"executedModel,omitempty"`
	Output                     *RunOutput         `json:"output,omitempty"`
	RecoveryNote               string             `json:"recoveryNote,omitempty"`
	RequestedAt                time.Time          `json:"requestedAt"`
	StartedAt                  *time.Time         `json:"startedAt,omitempty"`
	CompletedAt                *time.Time         `json:"completedAt,omitempty"`
}

func (r Run) IsScheduledSession() bool {
	return r.FreshContext && r.ScheduledTaskID != ""
}

func (r Run) Hidden() bool {
	return r.Status == RunStatusRolledBack || r.Status == RunStatusCancelled && r.StartedAt == nil
}

func HiddenRuns(runs []Run) func(*RunID) bool {
	hidden := make(map[RunID]bool)
	for i := range runs {
		if runs[i].Hidden() {
			hidden[runs[i].ID] = true
		}
	}
	return func(id *RunID) bool { return id != nil && hidden[*id] }
}

type RunAttemptReason string

const (
	RunAttemptInitial          RunAttemptReason = "initial"
	RunAttemptSteeringRestart  RunAttemptReason = "steering_restart"
	RunAttemptRetry            RunAttemptReason = "retry"
	RunAttemptProviderRecovery RunAttemptReason = "provider_recovery"
)

type RunAttemptStatus string

const (
	RunAttemptStatusPending     RunAttemptStatus = "pending"
	RunAttemptStatusRunning     RunAttemptStatus = "running"
	RunAttemptStatusCompleted   RunAttemptStatus = "completed"
	RunAttemptStatusInterrupted RunAttemptStatus = "interrupted"
	RunAttemptStatusFailed      RunAttemptStatus = "failed"
	RunAttemptStatusCancelled   RunAttemptStatus = "cancelled"
	RunAttemptStatusSuperseded  RunAttemptStatus = "superseded"
)

type StartedModes struct {
	RuntimeMode     RuntimeMode     `json:"runtimeMode"`
	InteractionMode InteractionMode `json:"interactionMode"`
}

type RunAttempt struct {
	ID                 RunAttemptID       `json:"id"`
	RunID              RunID              `json:"runId"`
	AttemptOrdinal     int                `json:"attemptOrdinal"`
	RootNodeID         NodeID             `json:"rootNodeId"`
	ProviderInstanceID ProviderInstanceID `json:"providerInstanceId"`
	ProviderThreadID   ProviderThreadID   `json:"providerThreadId"`
	ProviderSessionID  *ProviderSessionID `json:"providerSessionId,omitempty"`
	ProviderTurnID     *ProviderTurnID    `json:"providerTurnId,omitempty"`
	NativeThreadID     string             `json:"nativeThreadId,omitempty"`
	Reason             RunAttemptReason   `json:"reason"`
	Status             RunAttemptStatus   `json:"status"`
	StartedModes       *StartedModes      `json:"startedModes,omitempty"`
	StartedAt          *time.Time         `json:"startedAt,omitempty"`
	CompletedAt        *time.Time         `json:"completedAt,omitempty"`
}

type ExecutionNodeKind string

const (
	NodeKindRootTurn         ExecutionNodeKind = "root_turn"
	NodeKindAssistantMessage ExecutionNodeKind = "assistant_message"
	NodeKindReasoning        ExecutionNodeKind = "reasoning"
	NodeKindPlan             ExecutionNodeKind = "plan"
	NodeKindTodoList         ExecutionNodeKind = "todo_list"
	NodeKindToolCall         ExecutionNodeKind = "tool_call"
	NodeKindApprovalRequest  ExecutionNodeKind = "approval_request"
	NodeKindUserInputRequest ExecutionNodeKind = "user_input_request"
	NodeKindSubagent         ExecutionNodeKind = "subagent"
	NodeKindSystem           ExecutionNodeKind = "system"
)

type ExecutionNodeStatus string

const (
	NodeStatusIdle        ExecutionNodeStatus = "idle"
	NodeStatusPending     ExecutionNodeStatus = "pending"
	NodeStatusRunning     ExecutionNodeStatus = "running"
	NodeStatusWaiting     ExecutionNodeStatus = "waiting"
	NodeStatusCompleted   ExecutionNodeStatus = "completed"
	NodeStatusInterrupted ExecutionNodeStatus = "interrupted"
	NodeStatusFailed      ExecutionNodeStatus = "failed"
	NodeStatusCancelled   ExecutionNodeStatus = "cancelled"
	NodeStatusRolledBack  ExecutionNodeStatus = "rolled_back"
)

func IsWorkActive(s ExecutionNodeStatus) bool {
	return s == NodeStatusPending || s == NodeStatusRunning || s == NodeStatusWaiting
}

type ExecutionNode struct {
	ID                NodeID              `json:"id"`
	ThreadID          ThreadID            `json:"threadId"`
	RunID             *RunID              `json:"runId,omitempty"`
	ParentNodeID      *NodeID             `json:"parentNodeId,omitempty"`
	RootNodeID        NodeID              `json:"rootNodeId"`
	Kind              ExecutionNodeKind   `json:"kind"`
	Status            ExecutionNodeStatus `json:"status"`
	CountsForRun      bool                `json:"countsForRun"`
	ProviderThreadID  *ProviderThreadID   `json:"providerThreadId,omitempty"`
	ProviderTurnID    *ProviderTurnID     `json:"providerTurnId,omitempty"`
	NativeItemRef     *ProviderRef        `json:"nativeItemRef,omitempty"`
	RuntimeRequestID  *RuntimeRequestID   `json:"runtimeRequestId,omitempty"`
	CheckpointScopeID *CheckpointScopeID  `json:"checkpointScopeId,omitempty"`
	StartedAt         *time.Time          `json:"startedAt,omitempty"`
	CompletedAt       *time.Time          `json:"completedAt,omitempty"`
}

type ProviderSessionStatus string

const (
	ProviderSessionStarting ProviderSessionStatus = "starting"
	ProviderSessionReady    ProviderSessionStatus = "ready"
	ProviderSessionRunning  ProviderSessionStatus = "running"
	ProviderSessionWaiting  ProviderSessionStatus = "waiting"
	ProviderSessionStopped  ProviderSessionStatus = "stopped"
	ProviderSessionError    ProviderSessionStatus = "error"
)

type ProviderSession struct {
	ID                 ProviderSessionID     `json:"id"`
	Driver             ProviderDriverKind    `json:"driver"`
	ProviderInstanceID ProviderInstanceID    `json:"providerInstanceId"`
	Status             ProviderSessionStatus `json:"status"`
	Cwd                string                `json:"cwd"`
	Model              string                `json:"model,omitempty"`
	Capabilities       ProviderCapabilities  `json:"capabilities"`
	CreatedAt          time.Time             `json:"createdAt"`
	UpdatedAt          time.Time             `json:"updatedAt"`
	LastError          string                `json:"lastError,omitempty"`
}

type ProviderSessionDetached struct {
	ProviderSessionID ProviderSessionID `json:"providerSessionId"`
	DetachedAt        time.Time         `json:"detachedAt"`
	Reason            string            `json:"reason,omitempty"`
}

type ProviderThreadStatus string

const (
	ProviderThreadNotLoaded ProviderThreadStatus = "not_loaded"
	ProviderThreadIdle      ProviderThreadStatus = "idle"
	ProviderThreadActive    ProviderThreadStatus = "active"
	ProviderThreadArchived  ProviderThreadStatus = "archived"
	ProviderThreadClosed    ProviderThreadStatus = "closed"
	ProviderThreadError     ProviderThreadStatus = "error"
)

type TokenUsage struct {
	UsedTokens            int        `json:"usedTokens"`
	MaxTokens             *int       `json:"maxTokens,omitempty"`
	InputTokens           int        `json:"inputTokens,omitempty"`
	CachedInputTokens     int        `json:"cachedInputTokens,omitempty"`
	OutputTokens          int        `json:"outputTokens,omitempty"`
	ReasoningOutputTokens int        `json:"reasoningOutputTokens,omitempty"`
	TotalCostUSD          *float64   `json:"totalCostUsd,omitempty"`
	PromptCacheExpiresAt  *time.Time `json:"promptCacheExpiresAt,omitempty"`
	UpdatedAt             time.Time  `json:"updatedAt"`
}

type ProviderThreadForkOrigin struct {
	ProviderThreadID ProviderThreadID `json:"providerThreadId"`
	ProviderTurnID   *ProviderTurnID  `json:"providerTurnId,omitempty"`
	CheckpointID     *CheckpointID    `json:"checkpointId,omitempty"`
}

type ProviderThread struct {
	ScheduledSession          bool                      `json:"scheduledSession,omitempty"`
	ID                        ProviderThreadID          `json:"id"`
	Driver                    ProviderDriverKind        `json:"driver"`
	ProviderInstanceID        ProviderInstanceID        `json:"providerInstanceId"`
	ProviderSessionID         *ProviderSessionID        `json:"providerSessionId,omitempty"`
	AppThreadID               *ThreadID                 `json:"appThreadId,omitempty"`
	OwnerNodeID               *NodeID                   `json:"ownerNodeId,omitempty"`
	NativeThreadRef           *ProviderRef              `json:"nativeThreadRef,omitempty"`
	NativeConversationHeadRef *ProviderRef              `json:"nativeConversationHeadRef,omitempty"`
	Status                    ProviderThreadStatus      `json:"status"`
	FirstRunOrdinal           *int                      `json:"firstRunOrdinal,omitempty"`
	LastRunOrdinal            *int                      `json:"lastRunOrdinal,omitempty"`
	HandoffIDs                []ContextHandoffID        `json:"handoffIds,omitempty"`
	ForkedFrom                *ProviderThreadForkOrigin `json:"forkedFrom,omitempty"`
	ContextUsage              *TokenUsage               `json:"contextUsage,omitempty"`
	Metadata                  map[string]any            `json:"metadata,omitempty"`
	CreatedAt                 time.Time                 `json:"createdAt"`
	UpdatedAt                 time.Time                 `json:"updatedAt"`
}

type ProviderTurnStatus string

const (
	ProviderTurnPending     ProviderTurnStatus = "pending"
	ProviderTurnRunning     ProviderTurnStatus = "running"
	ProviderTurnCompleted   ProviderTurnStatus = "completed"
	ProviderTurnInterrupted ProviderTurnStatus = "interrupted"
	ProviderTurnFailed      ProviderTurnStatus = "failed"
	ProviderTurnCancelled   ProviderTurnStatus = "cancelled"
)

type ProviderTurn struct {
	ID               ProviderTurnID     `json:"id"`
	ProviderThreadID ProviderThreadID   `json:"providerThreadId"`
	NodeID           NodeID             `json:"nodeId"`
	RunAttemptID     *RunAttemptID      `json:"runAttemptId,omitempty"`
	NativeTurnRef    *ProviderRef       `json:"nativeTurnRef,omitempty"`
	NativeThreadRef  *ProviderRef       `json:"nativeThreadRef,omitempty"`
	Ordinal          int                `json:"ordinal"`
	Status           ProviderTurnStatus `json:"status"`
	TokenUsage       *TokenUsage        `json:"tokenUsage,omitempty"`
	Model            string             `json:"model,omitempty"`
	PromptDropped    bool               `json:"promptDropped,omitempty"`
	StartedAt        *time.Time         `json:"startedAt,omitempty"`
	CompletedAt      *time.Time         `json:"completedAt,omitempty"`
}

type RuntimeRequestStatus string

const (
	RuntimeRequestPending   RuntimeRequestStatus = "pending"
	RuntimeRequestResolved  RuntimeRequestStatus = "resolved"
	RuntimeRequestExpired   RuntimeRequestStatus = "expired"
	RuntimeRequestCancelled RuntimeRequestStatus = "cancelled"
)

type RuntimeRequestResponseCapability struct {
	Type              string             `json:"type"` // "live" | "message" | "not_resumable"
	ProviderSessionID *ProviderSessionID `json:"providerSessionId,omitempty"`
	SupportsFeedback  bool               `json:"supportsFeedback,omitempty"`
	Reason            string             `json:"reason,omitempty"`
}

type RuntimeRequest struct {
	ID                 RuntimeRequestID                 `json:"id"`
	ThreadID           ThreadID                         `json:"threadId"`
	RunID              *RunID                           `json:"runId,omitempty"`
	NodeID             NodeID                           `json:"nodeId"`
	SubagentID         *NodeID                          `json:"subagentId,omitempty"`
	ProviderTurnID     *ProviderTurnID                  `json:"providerTurnId,omitempty"`
	NativeRequestRef   *ProviderRef                     `json:"nativeRequestRef,omitempty"`
	ToolItemID         *TurnItemID                      `json:"toolItemId,omitempty"`
	Kind               RequestKind                      `json:"kind"`
	Status             RuntimeRequestStatus             `json:"status"`
	Prompt             string                           `json:"prompt,omitempty"`
	Reason             string                           `json:"reason,omitempty"`
	Options            []ApprovalOption                 `json:"options,omitempty"`
	Questions          []UserInputQuestion              `json:"questions,omitempty"`
	SecretRequest      *SecretRequestSpec               `json:"secretRequest,omitempty"`
	ResponseCapability RuntimeRequestResponseCapability `json:"responseCapability"`
	Decision           *ApprovalDecision                `json:"decision,omitempty"`
	Feedback           string                           `json:"feedback,omitempty"`
	Answers            UserInputAnswers                 `json:"answers,omitempty"`
	Attachments        []ChatAttachment                 `json:"attachments,omitempty"`
	AnswerAttachments  map[string][]string              `json:"answerAttachments,omitempty"`
	CreatedAt          time.Time                        `json:"createdAt"`
	ResolvedAt         *time.Time                       `json:"resolvedAt,omitempty"`
}

func (r RuntimeRequest) AnswerByMessage() bool {
	return r.Kind == RequestKindUserInput && r.ResponseCapability.Type == "message"
}

func (r RuntimeRequest) IsLocalApproval() bool {
	return r.ResponseCapability.Type == RequestResponseTypeLocalApproval
}

type MessageRole string

const (
	MessageRoleUser      MessageRole = "user"
	MessageRoleAssistant MessageRole = "assistant"
	MessageRoleSystem    MessageRole = "system"
)

type ConversationMessage struct {
	ID             MessageID        `json:"id"`
	ThreadID       ThreadID         `json:"threadId"`
	RunID          *RunID           `json:"runId,omitempty"`
	NodeID         *NodeID          `json:"nodeId,omitempty"`
	Role           MessageRole      `json:"role"`
	Text           string           `json:"text"`
	Attachments    []ChatAttachment `json:"attachments,omitempty"`
	Streaming      bool             `json:"streaming"`
	CreatedBy      Actor            `json:"createdBy"`
	CreationSource CreationSource   `json:"creationSource"`
	SenderThreadID *ThreadID        `json:"senderThreadId,omitempty"`
	CreatedAt      time.Time        `json:"createdAt"`
	UpdatedAt      time.Time        `json:"updatedAt"`
}

type PlanArtifactKind string

const (
	PlanKindProposedPlan PlanArtifactKind = "proposed_plan"
	PlanKindTodoList     PlanArtifactKind = "todo_list"
)

type PlanArtifactStatus string

const (
	PlanStatusDraft      PlanArtifactStatus = "draft"
	PlanStatusActive     PlanArtifactStatus = "active"
	PlanStatusCompleted  PlanArtifactStatus = "completed"
	PlanStatusSuperseded PlanArtifactStatus = "superseded"
)

type PlanStep struct {
	ID     string `json:"id"`
	Text   string `json:"text"`
	Status string `json:"status"` // "pending" | "running" | "completed"
}

type PlanArtifact struct {
	ID          PlanID             `json:"id"`
	ThreadID    ThreadID           `json:"threadId"`
	RunID       *RunID             `json:"runId,omitempty"`
	NodeID      NodeID             `json:"nodeId"`
	Kind        PlanArtifactKind   `json:"kind"`
	Status      PlanArtifactStatus `json:"status"`
	Markdown    string             `json:"markdown,omitempty"`
	Steps       []PlanStep         `json:"steps,omitempty"`
	Explanation string             `json:"explanation,omitempty"`
}

type CheckpointScopeKind string

const (
	CheckpointScopeRootRun        CheckpointScopeKind = "root_run"
	CheckpointScopeSubagent       CheckpointScopeKind = "subagent"
	CheckpointScopeTool           CheckpointScopeKind = "tool"
	CheckpointScopeProviderThread CheckpointScopeKind = "provider_thread"
	CheckpointScopeManual         CheckpointScopeKind = "manual"
)

type CheckpointScope struct {
	ID                  CheckpointScopeID   `json:"id"`
	ThreadID            ThreadID            `json:"threadId"`
	RunID               *RunID              `json:"runId,omitempty"`
	NodeID              NodeID              `json:"nodeId"`
	ParentScopeID       *CheckpointScopeID  `json:"parentScopeId,omitempty"`
	ProviderThreadID    *ProviderThreadID   `json:"providerThreadId,omitempty"`
	Kind                CheckpointScopeKind `json:"kind"`
	OrdinalWithinParent int                 `json:"ordinalWithinParent"`
	AdvancesAppRunCount bool                `json:"advancesAppRunCount"`
	Cwd                 string              `json:"cwd"`
	Label               string              `json:"label,omitempty"`
	RepositoryPath      string              `json:"repositoryPath,omitempty"`
	CreatedAt           time.Time           `json:"createdAt"`
}

type CheckpointStatus string

const (
	CheckpointStatusReady   CheckpointStatus = "ready"
	CheckpointStatusMissing CheckpointStatus = "missing"
	CheckpointStatusError   CheckpointStatus = "error"
	CheckpointStatusStale   CheckpointStatus = "stale"
)

type CheckpointFileSummary struct {
	Path      string `json:"path"`
	Kind      string `json:"kind"` // "added" | "modified" | "deleted" | "renamed"
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
}

type CheckpointFileTotals struct {
	Count     int `json:"count"`
	Additions int `json:"additions"`
	Deletions int `json:"deletions"`
}

type Checkpoint struct {
	ID                    CheckpointID            `json:"id"`
	ThreadID              ThreadID                `json:"threadId"`
	ScopeID               CheckpointScopeID       `json:"scopeId"`
	RunID                 *RunID                  `json:"runId,omitempty"`
	NodeID                NodeID                  `json:"nodeId"`
	ParentCheckpointID    *CheckpointID           `json:"parentCheckpointId,omitempty"`
	OrdinalWithinScope    int                     `json:"ordinalWithinScope"`
	AppRunOrdinal         *int                    `json:"appRunOrdinal,omitempty"`
	Ref                   CheckpointRef           `json:"ref"`
	CommitSHA             string                  `json:"commitSha,omitempty"`
	RepoCommits           map[string]string       `json:"repoCommits,omitempty"`
	Status                CheckpointStatus        `json:"status"`
	Files                 []CheckpointFileSummary `json:"files,omitempty"`
	FilesTotal            *CheckpointFileTotals   `json:"filesTotal,omitempty"`
	AuthoredPaths         []string                `json:"authoredPaths,omitempty"`
	AuthoredPathsFiltered bool                    `json:"authoredPathsFiltered,omitempty"`
	CapturedAt            time.Time               `json:"capturedAt"`
}

type SubagentOrigin string

const (
	SubagentOriginProviderNative SubagentOrigin = "provider_native"
	SubagentOriginAppOwned       SubagentOrigin = "app_owned"
)

type SubagentStatus string

const (
	SubagentStatusIdle        SubagentStatus = "idle"
	SubagentStatusPending     SubagentStatus = "pending"
	SubagentStatusRunning     SubagentStatus = "running"
	SubagentStatusWaiting     SubagentStatus = "waiting"
	SubagentStatusCompleted   SubagentStatus = "completed"
	SubagentStatusFailed      SubagentStatus = "failed"
	SubagentStatusCancelled   SubagentStatus = "cancelled"
	SubagentStatusInterrupted SubagentStatus = "interrupted"
)

type Subagent struct {
	ChildRunID              RunID                 `json:"childRunId,omitempty"`
	ID                      NodeID                `json:"id"`
	ThreadID                ThreadID              `json:"threadId"`
	RunID                   *RunID                `json:"runId,omitempty"`
	ParentNodeID            NodeID                `json:"parentNodeId"`
	StopRequested           bool                  `json:"stopRequested,omitempty"`
	Origin                  SubagentOrigin        `json:"origin"`
	CreatedBy               Actor                 `json:"createdBy"`
	Driver                  ProviderDriverKind    `json:"driver"`
	ProviderInstanceID      ProviderInstanceID    `json:"providerInstanceId"`
	ProviderThreadID        *ProviderThreadID     `json:"providerThreadId,omitempty"`
	ChildThreadID           *ThreadID             `json:"childThreadId,omitempty"`
	NativeTaskRef           *ProviderRef          `json:"nativeTaskRef,omitempty"`
	Prompt                  string                `json:"prompt"`
	Title                   string                `json:"title,omitempty"`
	Model                   string                `json:"model,omitempty"`
	ModelSelection          *ModelSelection       `json:"modelSelection,omitempty"`
	Status                  SubagentStatus        `json:"status"`
	CompletionWake          CompletionWake        `json:"completionWake,omitempty"`
	DeliveryState           SubagentDeliveryState `json:"deliveryState,omitempty"`
	ObservedByRunID         *RunID                `json:"observedByRunId,omitempty"`
	WorkState               SubagentWorkState     `json:"workState,omitempty"`
	ResultContextTransferID *ContextTransferID    `json:"resultContextTransferId,omitempty"`
	Progress                string                `json:"progress,omitempty"`
	Result                  string                `json:"result,omitempty"`
	StartedAt               *time.Time            `json:"startedAt,omitempty"`
	CompletedAt             *time.Time            `json:"completedAt,omitempty"`
	UpdatedAt               time.Time             `json:"updatedAt"`
}

func (s Subagent) IsRunning() bool {
	return s.Status == SubagentStatusPending || s.Status == SubagentStatusRunning || s.Status == SubagentStatusWaiting
}

func (r Run) IsAutomatic() bool {
	return r.Notification || r.DelegatedTaskID != nil || r.IsContinuation() || r.GoalContinuation || r.RestartContinuationOfRunID != nil
}

func (r Run) IsContinuation() bool {
	return r.ContinuesSessionID != nil
}

func (r Run) Started() bool {
	return r.Status != RunStatusQueued && r.Status != RunStatusRolledBack &&
		(r.Status != RunStatusCancelled || r.StartedAt != nil)
}

func (s Subagent) IsRunningTask() bool {
	return s.Origin == SubagentOriginAppOwned && s.IsRunning()
}

type ProviderFailureClass string

const (
	FailureClassUsageLimit      ProviderFailureClass = "usage_limit"
	FailureClassProviderError   ProviderFailureClass = "provider_error"
	FailureClassTransportError  ProviderFailureClass = "transport_error"
	FailureClassPermissionError ProviderFailureClass = "permission_error"
	FailureClassValidationError ProviderFailureClass = "validation_error"
	FailureClassUnknown         ProviderFailureClass = "unknown"
)

type ProviderFailure struct {
	Class     ProviderFailureClass `json:"class"`
	Message   string               `json:"message"`
	Code      string               `json:"code,omitempty"`
	Retryable *bool                `json:"retryable,omitempty"`
	ResetAt   *time.Time           `json:"resetAt,omitempty"`
}

type ProviderRetry struct {
	Attempt      int  `json:"attempt"`
	MaxAttempts  *int `json:"maxAttempts,omitempty"`
	RetryDelayMs *int `json:"retryDelayMs,omitempty"`
}

type TurnItemType string

const (
	TurnItemUserMessage         TurnItemType = "user_message"
	TurnItemAssistantMessage    TurnItemType = "assistant_message"
	TurnItemReasoning           TurnItemType = "reasoning"
	TurnItemProposedPlan        TurnItemType = "proposed_plan"
	TurnItemTodoList            TurnItemType = "todo_list"
	TurnItemUserInputRequest    TurnItemType = "user_input_request"
	TurnItemApprovalRequest     TurnItemType = "approval_request"
	TurnItemFileChange          TurnItemType = "file_change"
	TurnItemCommandExecution    TurnItemType = "command_execution"
	TurnItemFileRead            TurnItemType = "file_read"
	TurnItemFileSearch          TurnItemType = "file_search"
	TurnItemWebSearch           TurnItemType = "web_search"
	TurnItemDynamicTool         TurnItemType = "dynamic_tool"
	TurnItemCheckpoint          TurnItemType = "checkpoint"
	TurnItemRunInterruptRequest TurnItemType = "run_interrupt_request"
	TurnItemRunInterruptResult  TurnItemType = "run_interrupt_result"
	TurnItemSystemNotice        TurnItemType = "system_notice"
	TurnItemError               TurnItemType = "error"
	TurnItemCompaction          TurnItemType = "compaction"
	TurnItemHandoff             TurnItemType = "handoff"
	TurnItemFork                TurnItemType = "fork"
	TurnItemSubagent            TurnItemType = "subagent"
	TurnItemSendToUser          TurnItemType = "send_to_user"
)

type TurnItemStatus string

const (
	TurnItemStatusIdle        TurnItemStatus = "idle"
	TurnItemStatusPending     TurnItemStatus = "pending"
	TurnItemStatusRunning     TurnItemStatus = "running"
	TurnItemStatusWaiting     TurnItemStatus = "waiting"
	TurnItemStatusCompleted   TurnItemStatus = "completed"
	TurnItemStatusFailed      TurnItemStatus = "failed"
	TurnItemStatusCancelled   TurnItemStatus = "cancelled"
	TurnItemStatusInterrupted TurnItemStatus = "interrupted"
)

type UserMessageInputIntent string

const (
	InputIntentTurnStart             UserMessageInputIntent = "turn_start"
	InputIntentQueuedTurn            UserMessageInputIntent = "queued_turn"
	InputIntentSteer                 UserMessageInputIntent = "steer"
	InputIntentPromotedQueuedToSteer UserMessageInputIntent = "promoted_queued_to_steer"
)

type FileChangeDetail struct {
	Operation string `json:"operation"`
	Path      string `json:"path"`
	OldPath   string `json:"oldPath,omitempty"`
}

type FileSearchResult struct {
	FileName string `json:"fileName"`
	Line     int    `json:"line,omitempty"`
	Column   int    `json:"column,omitempty"`
	Preview  string `json:"preview,omitempty"`
}

type WebSearchResult struct {
	Title   string `json:"title,omitempty"`
	URL     string `json:"url,omitempty"`
	Snippet string `json:"snippet,omitempty"`
}

type TextEdit struct {
	Path string `json:"path"`
	Old  string `json:"old,omitempty"`
	New  string `json:"new,omitempty"`
}

type TurnItem struct {
	ID               TurnItemID        `json:"id"`
	Type             TurnItemType      `json:"type"`
	ThreadID         ThreadID          `json:"threadId"`
	RunID            *RunID            `json:"runId,omitempty"`
	NodeID           *NodeID           `json:"nodeId,omitempty"`
	ProviderThreadID *ProviderThreadID `json:"providerThreadId,omitempty"`
	ProviderTurnID   *ProviderTurnID   `json:"providerTurnId,omitempty"`
	NativeItemRef    *ProviderRef      `json:"nativeItemRef,omitempty"`
	ParentItemID     *TurnItemID       `json:"parentItemId,omitempty"`
	Ordinal          int               `json:"ordinal"`
	Status           TurnItemStatus    `json:"status"`
	Title            string            `json:"title,omitempty"`

	MessageID      *MessageID             `json:"messageId,omitempty"`
	Text           string                 `json:"text,omitempty"`
	Streaming      bool                   `json:"streaming,omitempty"`
	Attachments    []ChatAttachment       `json:"attachments,omitempty"`
	InputIntent    UserMessageInputIntent `json:"inputIntent,omitempty"`
	NoticeLevel    string                 `json:"noticeLevel,omitempty"` // "info" | "warning" | "error"
	CreatedBy      Actor                  `json:"createdBy,omitempty"`
	CreationSource CreationSource         `json:"creationSource,omitempty"`

	PlanID      *PlanID    `json:"planId,omitempty"`
	Markdown    string     `json:"markdown,omitempty"`
	Steps       []PlanStep `json:"steps,omitempty"`
	Explanation string     `json:"explanation,omitempty"`

	ToolName    string             `json:"toolName,omitempty"`
	Command     string             `json:"command,omitempty"`
	Input       any                `json:"input,omitempty"`
	Output      string             `json:"output,omitempty"`
	ExitCode    *int               `json:"exitCode,omitempty"`
	FileName    string             `json:"fileName,omitempty"`
	Additions   int                `json:"additions,omitempty"`
	Deletions   int                `json:"deletions,omitempty"`
	DiffStr     string             `json:"diffStr,omitempty"`
	Edits       []TextEdit         `json:"edits,omitempty"`
	FileChanges []FileChangeDetail `json:"fileChanges,omitempty"`
	Pattern     string             `json:"pattern,omitempty"`
	FileResults []FileSearchResult `json:"fileResults,omitempty"`
	WebResults  []WebSearchResult  `json:"webResults,omitempty"`

	RequestID         *RuntimeRequestID   `json:"requestId,omitempty"`
	RequestKind       RequestKind         `json:"requestKind,omitempty"`
	Prompt            string              `json:"prompt,omitempty"`
	Reason            string              `json:"reason,omitempty"`
	Options           []ApprovalOption    `json:"options,omitempty"`
	Questions         []UserInputQuestion `json:"questions,omitempty"`
	Answers           UserInputAnswers    `json:"answers,omitempty"`
	AnswerAttachments map[string][]string `json:"answerAttachments,omitempty"`

	CheckpointID *CheckpointID           `json:"checkpointId,omitempty"`
	ScopeID      *CheckpointScopeID      `json:"scopeId,omitempty"`
	Files        []CheckpointFileSummary `json:"files,omitempty"`
	FilesTotal   *CheckpointFileTotals   `json:"filesTotal,omitempty"`

	Failure *ProviderFailure `json:"failure,omitempty"`
	Retry   *ProviderRetry   `json:"retry,omitempty"`

	ContextHandoffID *ContextHandoffID      `json:"contextHandoffId,omitempty"`
	HandoffStrategy  ContextHandoffStrategy `json:"handoffStrategy,omitempty"`
	HandoffTokenCap  int                    `json:"handoffTokenCap,omitempty"`
	Summary          string                 `json:"summary,omitempty"`
	TargetThreadID   *ThreadID              `json:"targetThreadId,omitempty"`
	ForkSource       *ThreadForkOrigin      `json:"forkSource,omitempty"`

	SubagentID         *NodeID            `json:"subagentId,omitempty"`
	SubagentOrigin     SubagentOrigin     `json:"subagentOrigin,omitempty"`
	Driver             ProviderDriverKind `json:"driver,omitempty"`
	ProviderInstanceID ProviderInstanceID `json:"providerInstanceId,omitempty"`
	ChildThreadID      *ThreadID          `json:"childThreadId,omitempty"`
	Progress           string             `json:"progress,omitempty"`
	Result             string             `json:"result,omitempty"`

	GoalOnly       bool       `json:"goalOnly,omitempty"`
	UnresponsiveAt *time.Time `json:"unresponsiveAt,omitempty"`
	StartedAt      *time.Time `json:"startedAt,omitempty"`
	CompletedAt    *time.Time `json:"completedAt,omitempty"`
	UpdatedAt      time.Time  `json:"updatedAt"`
}

type ProjectedTurnItem struct {
	Position       int        `json:"position"`
	Visibility     string     `json:"visibility"` // "local" | "inherited" | "synthetic"
	SourceThreadID ThreadID   `json:"sourceThreadId"`
	SourceItemID   TurnItemID `json:"sourceItemId"`
	Item           TurnItem   `json:"item"`
}

type WorkspaceTarget struct {
	ProjectID ProjectID
	ThreadID  ThreadID
}

func (id ThreadID) Link() string { return "xocode://thread/" + string(id) }
