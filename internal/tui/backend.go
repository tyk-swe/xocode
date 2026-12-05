package tui

import (
	"context"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type EventType string

const (
	EventThreadUpdated   EventType = "thread.updated"
	EventThreadDeleted   EventType = "thread.deleted"
	EventShellUpdated    EventType = "shell.updated"
	EventWorkflowUpdated EventType = "workflow.updated"
	EventNotice          EventType = "notice"
	EventResync          EventType = "resync"
)

type WorkflowOverview struct {
	Run   domain.WorkflowRun
	Steps []domain.WorkflowStep
	Asks  []domain.WorkflowAsk
}

type WorkflowInputSpec struct {
	Name        string
	Description string
	Required    bool
	Default     string
}

type WorkflowDefinition struct {
	Name        string
	Version     int
	Description string
	SourcePath  string
	StepCount   int
	Inputs      []WorkflowInputSpec
}

type Event struct {
	Type       EventType
	ThreadID   domain.ThreadID
	Projection *domain.ThreadProjection
	Shell      *domain.ThreadShell
	Workflow   *WorkflowOverview
	Message    string
	Err        error
}

type CreateThreadInput struct {
	ProjectID       domain.ProjectID
	Title           string
	ModelSelection  domain.ModelSelection
	RuntimeMode     domain.RuntimeMode
	InteractionMode domain.InteractionMode
	UseWorktree     bool
	Branch          string
	BaseRef         string
	InitialMessage  string
	AttachmentPaths []string
}

type SendMessageInput struct {
	ThreadID        domain.ThreadID
	Text            string
	AttachmentPaths []string
	DispatchMode    domain.DispatchModeType
}

type ForkThreadInput struct {
	SourceThreadID domain.ThreadID
	SourcePoint    domain.ThreadForkSourcePoint
	Title          string
	ModelSelection *domain.ModelSelection
}

type RespondRuntimeRequestInput struct {
	ThreadID  domain.ThreadID
	RequestID domain.RuntimeRequestID
	Decision  *domain.ApprovalDecision
	Feedback  string
	Answers   domain.UserInputAnswers
}

type RollbackCheckpointInput struct {
	ThreadID     domain.ThreadID
	ScopeID      domain.CheckpointScopeID
	CheckpointID domain.CheckpointID
	RestoreFiles bool
	Force        bool
}

type AnswerWorkflowAskInput struct {
	RunID  domain.WorkflowRunID
	AskID  domain.WorkflowAskID
	Choice string
	Reason string
}

type EditQueuedRunInput struct {
	ThreadID        domain.ThreadID
	RunID           domain.RunID
	Text            string
	ModelSelection  *domain.ModelSelection
	AttachmentPaths []string
}

// Backend decouples the Bubble Tea UI from the concrete orchestrator, workflow,
// checkpoint, and provider registry wiring in internal/app.
type Backend interface {
	LoadSnapshot(ctx context.Context) (domain.ShellSnapshot, error)
	AddProject(ctx context.Context, path string) (domain.Project, error)
	GetThread(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, error)
	CreateThread(ctx context.Context, input CreateThreadInput) (domain.ThreadProjection, error)
	RenameThread(ctx context.Context, threadID domain.ThreadID, title string) (domain.ThreadProjection, error)
	SetThreadPinned(ctx context.Context, threadID domain.ThreadID, pinned bool) (domain.ThreadProjection, error)
	MoveThread(ctx context.Context, threadID domain.ThreadID, direction domain.ThreadMoveDirection) error
	SetThreadSettled(ctx context.Context, threadID domain.ThreadID, settled bool) (domain.ThreadProjection, error)
	SetThreadAutoSettleDisabled(ctx context.Context, threadID domain.ThreadID, disabled bool) (domain.ThreadProjection, error)
	MarkThreadRead(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, error)
	ArchiveThread(ctx context.Context, threadID domain.ThreadID) error
	UnarchiveThread(ctx context.Context, threadID domain.ThreadID) error
	DeleteThread(ctx context.Context, threadID domain.ThreadID) error
	ForkThread(ctx context.Context, input ForkThreadInput) (domain.ThreadProjection, error)
	MergeBackThread(ctx context.Context, forkID domain.ThreadID) (domain.ThreadProjection, error)

	SwitchProvider(ctx context.Context, threadID domain.ThreadID, selection domain.ModelSelection) error
	SetModelSelection(ctx context.Context, threadID domain.ThreadID, selection domain.ModelSelection) error
	SetRuntimeMode(ctx context.Context, threadID domain.ThreadID, mode domain.RuntimeMode) error
	SetInteractionMode(ctx context.Context, threadID domain.ThreadID, mode domain.InteractionMode) error

	SendMessage(ctx context.Context, input SendMessageInput) error
	CancelQueuedRun(ctx context.Context, threadID domain.ThreadID, runID domain.RunID) (domain.ThreadProjection, error)
	EditQueuedRun(ctx context.Context, input EditQueuedRunInput) (domain.ThreadProjection, error)
	PromoteQueuedRunToSteer(ctx context.Context, threadID domain.ThreadID, queuedRunID domain.RunID, targetRunID domain.RunID) (domain.ThreadProjection, error)
	ResumeQueue(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, error)
	StartQueuedRun(ctx context.Context, threadID domain.ThreadID, runID domain.RunID) (domain.ThreadProjection, error)
	MoveQueuedRun(ctx context.Context, threadID domain.ThreadID, runID domain.RunID, before *domain.RunID) (domain.ThreadProjection, error)
	InterruptRun(ctx context.Context, threadID domain.ThreadID, runID domain.RunID, reason string) error
	StopThread(ctx context.Context, threadID domain.ThreadID, reason string) error

	RespondRuntimeRequest(ctx context.Context, input RespondRuntimeRequestInput) error
	DismissRuntimeRequest(ctx context.Context, threadID domain.ThreadID, requestID domain.RuntimeRequestID) error

	DiffCheckpoint(ctx context.Context, threadID domain.ThreadID, checkpointID domain.CheckpointID) (*checkpoint.DiffResult, error)
	DiffThread(ctx context.Context, threadID domain.ThreadID) (*checkpoint.DiffResult, error)
	RollbackCheckpoint(ctx context.Context, input RollbackCheckpointInput) error
	InspectWorkspaceGit(ctx context.Context, workdir string) (checkpoint.WorkspaceGitStatus, error)
	UncommittedDiff(ctx context.Context, workdir string) (checkpoint.DiffResult, error)
	BranchDiff(ctx context.Context, workdir, baseRef string) (checkpoint.DiffResult, error)
	RecentCommits(ctx context.Context, workdir string, limit int) ([]checkpoint.GitCommitSummary, error)
	CommitDiff(ctx context.Context, workdir, sha string) (checkpoint.DiffResult, error)

	ListProviders(ctx context.Context) ([]provider.ProbeResult, error)
	DiscoverProviderModels(ctx context.Context) map[domain.ProviderInstanceID]provider.ProbeResult
	DefaultConfig() config.Config
	ListFavoriteModels(ctx context.Context) ([]domain.ModelRef, error)
	SetFavoriteModel(ctx context.Context, ref domain.ModelRef, favorite bool) ([]domain.ModelRef, error)

	ListWorkflows(ctx context.Context, projectID domain.ProjectID) ([]WorkflowOverview, error)
	ListWorkflowDefs(ctx context.Context, projectID domain.ProjectID) ([]WorkflowDefinition, error)
	StartWorkflow(ctx context.Context, projectID domain.ProjectID, name string, inputs map[string]any) (WorkflowOverview, error)
	CancelWorkflow(ctx context.Context, runID domain.WorkflowRunID, reason string) error
	AnswerWorkflowAsk(ctx context.Context, input AnswerWorkflowAskInput) error
	ResumeWorkflow(ctx context.Context, runID domain.WorkflowRunID) error

	// The returned unsubscribe function must be safe to call multiple times.
	Subscribe(ctx context.Context) (<-chan Event, func(), error)
}

type Option func(*modelConfig)

type modelConfig struct {
	ctx            context.Context
	initialProject domain.ProjectID
	initialThread  domain.ThreadID
	version        string
}

func WithVersion(version string) Option {
	return func(c *modelConfig) {
		c.version = version
	}
}

func WithContext(ctx context.Context) Option {
	return func(c *modelConfig) {
		if ctx != nil {
			c.ctx = ctx
		}
	}
}

func WithInitialProject(projectID domain.ProjectID) Option {
	return func(c *modelConfig) {
		c.initialProject = projectID
	}
}

func WithInitialThread(threadID domain.ThreadID) Option {
	return func(c *modelConfig) {
		c.initialThread = threadID
	}
}
