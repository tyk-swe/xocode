package tui

import (
	"context"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

// EventType identifies live updates streamed from the Backend into the TUI.
type EventType string

const (
	EventThreadUpdated   EventType = "thread.updated"
	EventThreadDeleted   EventType = "thread.deleted"
	EventShellUpdated    EventType = "shell.updated"
	EventWorkflowUpdated EventType = "workflow.updated"
	EventNotice          EventType = "notice"
)

// WorkflowOverview bundles a workflow run with its persisted steps and human ask gates.
type WorkflowOverview struct {
	Run   domain.WorkflowRun
	Steps []domain.WorkflowStep
	Asks  []domain.WorkflowAsk
}

// Event carries a live update pushed by Backend.Subscribe.
type Event struct {
	Type       EventType
	ThreadID   domain.ThreadID
	Projection *domain.ThreadProjection
	Shell      *domain.ThreadShell
	Workflow   *WorkflowOverview
	Message    string
	Err        error
}

// CreateThreadInput configures creating a new thread from the TUI.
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
}

// SendMessageInput dispatches a user message to a thread.
type SendMessageInput struct {
	ThreadID     domain.ThreadID
	Text         string
	DispatchMode domain.DispatchModeType
}

// ForkThreadInput forks an existing thread from a specific point.
type ForkThreadInput struct {
	SourceThreadID domain.ThreadID
	SourcePoint    domain.ThreadForkSourcePoint
	Title          string
	ModelSelection *domain.ModelSelection
}

// RespondRuntimeRequestInput submits an approval decision or structured question answers.
type RespondRuntimeRequestInput struct {
	ThreadID  domain.ThreadID
	RequestID domain.RuntimeRequestID
	Decision  *domain.ApprovalDecision
	Feedback  string
	Answers   domain.UserInputAnswers
}

// RollbackCheckpointInput triggers a coordinated conversation + workspace rollback.
type RollbackCheckpointInput struct {
	ThreadID     domain.ThreadID
	ScopeID      domain.CheckpointScopeID
	CheckpointID domain.CheckpointID
	RestoreFiles bool
}

// AnswerWorkflowAskInput submits a human choice for a pending workflow ask gate.
type AnswerWorkflowAskInput struct {
	RunID  domain.WorkflowRunID
	AskID  domain.WorkflowAskID
	Choice string
	Reason string
}

// Backend decouples the Bubble Tea UI from the concrete orchestrator, workflow,
// checkpoint, and provider registry wiring in internal/app.
type Backend interface {
	// Projects & threads
	LoadSnapshot(ctx context.Context) (domain.ShellSnapshot, error)
	GetThread(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, error)
	CreateThread(ctx context.Context, input CreateThreadInput) (domain.ThreadProjection, error)
	ArchiveThread(ctx context.Context, threadID domain.ThreadID) error
	UnarchiveThread(ctx context.Context, threadID domain.ThreadID) error
	DeleteThread(ctx context.Context, threadID domain.ThreadID) error
	ForkThread(ctx context.Context, input ForkThreadInput) (domain.ThreadProjection, error)

	// Thread runtime & model settings
	SwitchProvider(ctx context.Context, threadID domain.ThreadID, selection domain.ModelSelection) error
	SetModelSelection(ctx context.Context, threadID domain.ThreadID, selection domain.ModelSelection) error
	SetRuntimeMode(ctx context.Context, threadID domain.ThreadID, mode domain.RuntimeMode) error
	SetInteractionMode(ctx context.Context, threadID domain.ThreadID, mode domain.InteractionMode) error

	// Messaging & turn control
	SendMessage(ctx context.Context, input SendMessageInput) error
	InterruptRun(ctx context.Context, threadID domain.ThreadID, runID domain.RunID, reason string) error
	StopThread(ctx context.Context, threadID domain.ThreadID, reason string) error

	// Interactive runtime requests
	RespondRuntimeRequest(ctx context.Context, input RespondRuntimeRequestInput) error
	DismissRuntimeRequest(ctx context.Context, threadID domain.ThreadID, requestID domain.RuntimeRequestID) error

	// Checkpoints & unified diffs
	ListCheckpoints(ctx context.Context, threadID domain.ThreadID) ([]domain.Checkpoint, error)
	DiffCheckpoint(ctx context.Context, threadID domain.ThreadID, checkpointID domain.CheckpointID) (*checkpoint.DiffResult, error)
	DiffThread(ctx context.Context, threadID domain.ThreadID) (*checkpoint.DiffResult, error)
	RollbackCheckpoint(ctx context.Context, input RollbackCheckpointInput) error

	// Providers & capabilities
	ListProviders(ctx context.Context) ([]provider.ProbeResult, error)

	// Durable workflows
	ListWorkflows(ctx context.Context, projectID domain.ProjectID) ([]WorkflowOverview, error)
	AnswerWorkflowAsk(ctx context.Context, input AnswerWorkflowAskInput) error
	ResumeWorkflow(ctx context.Context, runID domain.WorkflowRunID) error

	// Live projection & workflow updates.
	// The returned unsubscribe function must be safe to call multiple times.
	Subscribe(ctx context.Context) (<-chan Event, func(), error)
}

// Option customizes the TUI Model created by NewModel or Run.
type Option func(*modelConfig)

type modelConfig struct {
	ctx            context.Context
	initialProject domain.ProjectID
	initialThread  domain.ThreadID
	theme          Theme
	hasTheme       bool
}

// WithContext sets the base context used by backend calls.
func WithContext(ctx context.Context) Option {
	return func(c *modelConfig) {
		if ctx != nil {
			c.ctx = ctx
		}
	}
}

// WithInitialProject pre-selects a project when loading the TUI.
func WithInitialProject(projectID domain.ProjectID) Option {
	return func(c *modelConfig) {
		c.initialProject = projectID
	}
}

// WithInitialThread pre-selects a thread when loading the TUI.
func WithInitialThread(threadID domain.ThreadID) Option {
	return func(c *modelConfig) {
		c.initialThread = threadID
	}
}

// WithTheme overrides the default dark terminal theme.
func WithTheme(theme Theme) Option {
	return func(c *modelConfig) {
		c.theme = theme
		c.hasTheme = true
	}
}
