package provider

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

// Sentinel errors for capability-driven handling and classification in the orchestrator.
var (
	ErrUnsupported             = errors.New("provider operation unsupported")
	ErrSteerUnsupported        = errors.New("provider does not support active-run steering")
	ErrSteerDeclined           = errors.New("provider declined active-run steer")
	ErrRollbackUnsupported     = errors.New("provider does not support conversation rollback")
	ErrForkUnsupported         = errors.New("provider does not support native thread fork")
	ErrSessionStopped          = errors.New("provider session stopped")
	ErrNativeThreadUnavailable = errors.New("provider conversation is no longer available")
	ErrThreadInUse             = errors.New("provider native thread is in use")
	ErrInterruptTimeout        = errors.New("provider did not confirm turn interrupt in time")
	ErrRequiresSignIn          = errors.New("provider requires sign-in or authentication")
	ErrProtocol                = errors.New("provider protocol error")
)

// AdapterError carries structured diagnostic context from a provider adapter.
type AdapterError struct {
	Driver              domain.ProviderDriverKind
	Code                string
	Class               domain.ProviderFailureClass
	Message             string
	Retryable           bool
	RefusedBeforePrompt bool
	ResetAt             *time.Time
	Err                 error
}

func (e *AdapterError) Error() string {
	if e.Message != "" {
		if e.Driver != "" {
			return fmt.Sprintf("%s adapter: %s", e.Driver, e.Message)
		}
		return e.Message
	}
	if e.Err != nil {
		if e.Driver != "" {
			return fmt.Sprintf("%s adapter: %v", e.Driver, e.Err)
		}
		return e.Err.Error()
	}
	return fmt.Sprintf("%s adapter error", e.Driver)
}

func (e *AdapterError) Unwrap() error { return e.Err }

// ToProviderFailure converts an AdapterError into a domain.ProviderFailure.
func (e *AdapterError) ToProviderFailure() domain.ProviderFailure {
	class := e.Class
	if class == "" {
		class = domain.FailureClassProviderError
	}
	retryable := e.Retryable
	return domain.ProviderFailure{
		Class:     class,
		Message:   e.Error(),
		Code:      e.Code,
		Retryable: &retryable,
		ResetAt:   e.ResetAt,
	}
}

type ModelOptionKind string

const (
	ModelOptionSelect  ModelOptionKind = "select"
	ModelOptionBoolean ModelOptionKind = "boolean"
)

type ModelOptionChoice struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	IsDefault   bool   `json:"isDefault,omitempty"`
}

type ModelOptionDescriptor struct {
	ID           string              `json:"id"`
	Label        string              `json:"label"`
	Description  string              `json:"description,omitempty"`
	Kind         ModelOptionKind     `json:"kind"`
	Role         string              `json:"role,omitempty"`
	Choices      []ModelOptionChoice `json:"choices,omitempty"`
	CurrentValue string              `json:"currentValue,omitempty"`
	DefaultBool  bool                `json:"defaultBool,omitempty"`
}

type ModelInfo struct {
	ID                string                  `json:"id"`
	DisplayName       string                  `json:"displayName,omitempty"`
	Description       string                  `json:"description,omitempty"`
	Aliases           []string                `json:"aliases,omitempty"`
	ContextWindow     int                     `json:"contextWindow,omitempty"`
	IsDefault         bool                    `json:"isDefault,omitempty"`
	IsLegacy          bool                    `json:"isLegacy,omitempty"`
	IsCustom          bool                    `json:"isCustom,omitempty"`
	SupportsReasoning bool                    `json:"supportsReasoning,omitempty"`
	SupportsPlanMode  bool                    `json:"supportsPlanMode,omitempty"`
	Options           []ModelOptionDescriptor `json:"options,omitempty"`
}

type ModelCatalog struct {
	Models       []ModelInfo `json:"models,omitempty"`
	DefaultModel string      `json:"defaultModel,omitempty"`
	Source       string      `json:"source,omitempty"`
}

type ModelDiscoverer interface {
	DiscoverModels(ctx context.Context) (ModelCatalog, error)
}

// ProbeResult is returned by passive provider health checks (no interactive turn started).
type ProbeResult struct {
	InstanceID     domain.ProviderInstanceID   `json:"instanceId"`
	Driver         domain.ProviderDriverKind   `json:"driver"`
	DisplayName    string                      `json:"displayName"`
	Installed      bool                        `json:"installed"`
	Available      bool                        `json:"available"`
	ExecutablePath string                      `json:"executablePath,omitempty"`
	Version        string                      `json:"version,omitempty"`
	Compatibility  *CompatibilityAdvisory      `json:"compatibility,omitempty"`
	DefaultModel   string                      `json:"defaultModel,omitempty"`
	Models         []ModelInfo                 `json:"models,omitempty"`
	Capabilities   domain.ProviderCapabilities `json:"capabilities"`
	Detail         string                      `json:"detail,omitempty"`
	Error          string                      `json:"error,omitempty"`
}

// RuntimePolicy communicates permission, interaction, and workspace constraints to an adapter.
type RuntimePolicy struct {
	RuntimeMode     domain.RuntimeMode     `json:"runtimeMode"`
	InteractionMode domain.InteractionMode `json:"interactionMode"`
	Cwd             string                 `json:"cwd"`
	ApprovalPolicy  domain.ApprovalPolicy  `json:"approvalPolicy,omitempty"`
	SandboxPolicy   domain.SandboxMode     `json:"sandboxPolicy,omitempty"`
}

type PermissionApplier interface {
	ApplyRuntimePolicy(ctx context.Context, policy RuntimePolicy) error
}

type ModelApplier interface {
	ApplyModelSelection(ctx context.Context, selection domain.ModelSelection) error
}

type ThreadCompactor interface {
	CompactThread(ctx context.Context, providerThread domain.ProviderThread) error
}

type CompatibilityChecker interface {
	ChecksVersionAtHandshake() bool
}

// TurnMessage carries the user/system prompt payload passed to StartTurn or SteerTurn.
type TurnMessage struct {
	MessageID      domain.MessageID        `json:"messageId"`
	Text           string                  `json:"text"`
	Attachments    []domain.ChatAttachment `json:"attachments,omitempty"`
	CreatedBy      domain.Actor            `json:"createdBy"`
	CreationSource domain.CreationSource   `json:"creationSource"`
	SenderThreadID *domain.ThreadID        `json:"senderThreadId,omitempty"`
}

// AppContextNote is optional supplemental context (e.g. portable handoff or workspace metadata).
type AppContextNote struct {
	Key       string     `json:"key"`
	Text      string     `json:"text"`
	UpdatedAt *time.Time `json:"updatedAt,omitempty"`
}

// OpenSessionInput configures a new live provider session.
type OpenSessionInput struct {
	ThreadID            domain.ThreadID          `json:"threadId"`
	ProviderSessionID   domain.ProviderSessionID `json:"providerSessionId"`
	ModelSelection      domain.ModelSelection    `json:"modelSelection"`
	RuntimePolicy       RuntimePolicy            `json:"runtimePolicy"`
	ResumeFromSession   *domain.ProviderSession  `json:"resumeFromSession,omitempty"`
	InitialNativeThread string                   `json:"initialNativeThreadId,omitempty"`
}

const FailureNativeThreadUnavailable = "native_thread_unavailable"

// EnsureThreadInput creates or attaches a provider-native thread inside a live session.
type EnsureThreadInput struct {
	ThreadID       domain.ThreadID       `json:"threadId"`
	Title          string                `json:"title,omitempty"`
	ModelSelection domain.ModelSelection `json:"modelSelection"`
	RuntimePolicy  RuntimePolicy         `json:"runtimePolicy"`
	Tools          *ToolServer           `json:"-"`
}

// ResumeThreadInput resumes an existing provider-native thread inside a live session.
type ResumeThreadInput struct {
	ProviderThread domain.ProviderThread  `json:"providerThread"`
	ThreadID       domain.ThreadID        `json:"threadId,omitempty"`
	ModelSelection *domain.ModelSelection `json:"modelSelection,omitempty"`
	RuntimePolicy  *RuntimePolicy         `json:"runtimePolicy,omitempty"`
	Tools          *ToolServer            `json:"-"`
}

// StartTurnInput starts a new provider turn on an ensured/resumed provider thread.
type StartTurnInput struct {
	AppThread           domain.AppThread      `json:"appThread"`
	ThreadID            domain.ThreadID       `json:"threadId"`
	RunID               domain.RunID          `json:"runId"`
	RunOrdinal          int                   `json:"runOrdinal"`
	ProviderTurnOrdinal int                   `json:"providerTurnOrdinal"`
	AttemptID           domain.RunAttemptID   `json:"attemptId"`
	RootNodeID          domain.NodeID         `json:"rootNodeId"`
	ProviderThread      domain.ProviderThread `json:"providerThread"`
	Message             TurnMessage           `json:"message"`
	InlineContextLength int                   `json:"inlineContextLength,omitempty"`
	ModelSelection      domain.ModelSelection `json:"modelSelection"`
	RuntimePolicy       RuntimePolicy         `json:"runtimePolicy"`
	AppContext          []AppContextNote      `json:"appContext,omitempty"`
	Resume              bool                  `json:"resume,omitempty"`
	Continuation        bool                  `json:"continuation,omitempty"`
}

// SteerTurnInput steers an active provider turn mid-flight.
type SteerTurnInput struct {
	ThreadID       domain.ThreadID        `json:"threadId"`
	RunID          domain.RunID           `json:"runId"`
	ProviderThread domain.ProviderThread  `json:"providerThread"`
	ProviderTurnID domain.ProviderTurnID  `json:"providerTurnId"`
	Message        TurnMessage            `json:"message"`
	ModelSelection *domain.ModelSelection `json:"modelSelection,omitempty"`
	AppContext     []AppContextNote       `json:"appContext,omitempty"`
}

// InterruptTurnInput requests cancellation/interruption of an active turn.
type InterruptTurnInput struct {
	ProviderThread        domain.ProviderThread `json:"providerThread"`
	ProviderTurnID        domain.ProviderTurnID `json:"providerTurnId"`
	RequestRuntimeRestart bool                  `json:"requestRuntimeRestart,omitempty"`
}

// RespondToRequestInput sends a user approval decision or question answers back to a live session.
type RespondToRequestInput struct {
	RequestID domain.RuntimeRequestID  `json:"requestId"`
	Decision  *domain.ApprovalDecision `json:"decision,omitempty"`
	Feedback  string                   `json:"feedback,omitempty"`
	Answers   domain.UserInputAnswers  `json:"answers,omitempty"`
}

// RollbackTarget specifies the point to which the provider conversation should roll back.
type RollbackTarget struct {
	Type          string               `json:"type"` // "thread_start" | "provider_turn"
	CheckpointID  domain.CheckpointID  `json:"checkpointId"`
	AppRunOrdinal int                  `json:"appRunOrdinal"`
	ProviderTurn  *domain.ProviderTurn `json:"providerTurn,omitempty"`
}

// RollbackThreadInput asks the provider to rewind its native conversation state.
type RollbackThreadInput struct {
	ProviderThread      domain.ProviderThread `json:"providerThread"`
	Target              RollbackTarget        `json:"target"`
	ProviderThreadTurns []domain.ProviderTurn `json:"providerThreadTurns,omitempty"`
	Tools               *ToolServer           `json:"-"`
}

// ForkThreadInput asks the provider to natively fork a conversation thread.
type ForkThreadInput struct {
	SourceProviderThread domain.ProviderThread  `json:"sourceProviderThread"`
	SourceProviderTurns  []domain.ProviderTurn  `json:"sourceProviderTurns,omitempty"`
	ProviderTurnID       *domain.ProviderTurnID `json:"providerTurnId,omitempty"`
	TargetThreadID       domain.ThreadID        `json:"targetThreadId"`
	ModelSelection       *domain.ModelSelection `json:"modelSelection,omitempty"`
	RuntimePolicy        *RuntimePolicy         `json:"runtimePolicy,omitempty"`
	Tools                *ToolServer            `json:"-"`
}

// ThreadSnapshot represents a conversation snapshot read back from a provider.
type ThreadSnapshot struct {
	ProviderThread  domain.ProviderThread        `json:"providerThread"`
	Messages        []domain.ConversationMessage `json:"messages,omitempty"`
	RuntimeRequests []domain.RuntimeRequest      `json:"runtimeRequests,omitempty"`
	RawPayload      any                          `json:"rawPayload,omitempty"`
}

// ProviderEventType enumerates normalized events emitted by a SessionHandle.
type ProviderEventType string

const (
	EventSessionUpdated        ProviderEventType = "provider_session.updated"
	EventThreadUpdated         ProviderEventType = "provider_thread.updated"
	EventTurnStarted           ProviderEventType = "turn.started"
	EventTurnUpdated           ProviderEventType = "provider_turn.updated"
	EventTurnTerminal          ProviderEventType = "turn.terminal"
	EventMessageUpdated        ProviderEventType = "message.updated"
	EventTextDelta             ProviderEventType = "text.delta"
	EventReasoningDelta        ProviderEventType = "reasoning.delta"
	EventTurnItemUpdated       ProviderEventType = "turn_item.updated"
	EventCommandOutputDelta    ProviderEventType = "command_output.delta"
	EventRuntimeRequestUpdate  ProviderEventType = "runtime_request.updated"
	EventPlanUpdated           ProviderEventType = "plan.updated"
	EventSubagentUpdated       ProviderEventType = "subagent.updated"
	EventNodeUpdated           ProviderEventType = "node.updated"
	EventSteerUpdated          ProviderEventType = "steer.updated"
	EventTokenUsageUpdated     ProviderEventType = "token_usage.updated"
	EventSessionExited         ProviderEventType = "session.exited"
	EventContinuationRequested ProviderEventType = "continuation.requested"
)

// TurnTerminalDisposition indicates whether the provider thread remains reusable after turn end.
type TurnTerminalDisposition string

const (
	ThreadDispositionReusable TurnTerminalDisposition = "reusable"
	ThreadDispositionBroken   TurnTerminalDisposition = "broken"
)

// ProviderEvent is the normalized event envelope emitted by every ProviderAdapter session.
type ProviderEvent struct {
	Type              ProviderEventType         `json:"type"`
	Driver            domain.ProviderDriverKind `json:"driver"`
	ProviderSessionID domain.ProviderSessionID  `json:"providerSessionId,omitempty"`
	ThreadID          domain.ThreadID           `json:"threadId,omitempty"`
	RunID             *domain.RunID             `json:"runId,omitempty"`
	ProviderThreadID  *domain.ProviderThreadID  `json:"providerThreadId,omitempty"`
	ProviderTurnID    *domain.ProviderTurnID    `json:"providerTurnId,omitempty"`
	Timestamp         time.Time                 `json:"timestamp"`

	// Typed payloads populated according to Type:
	ProviderSession *domain.ProviderSession     `json:"providerSession,omitempty"`
	ProviderThread  *domain.ProviderThread      `json:"providerThread,omitempty"`
	ProviderTurn    *domain.ProviderTurn        `json:"providerTurn,omitempty"`
	Message         *domain.ConversationMessage `json:"message,omitempty"`
	TurnItem        *domain.TurnItem            `json:"turnItem,omitempty"`
	RuntimeRequest  *domain.RuntimeRequest      `json:"runtimeRequest,omitempty"`
	Plan            *domain.PlanArtifact        `json:"plan,omitempty"`
	Subagent        *domain.Subagent            `json:"subagent,omitempty"`
	Node            *domain.ExecutionNode       `json:"node,omitempty"`
	TokenUsage      *domain.TokenUsage          `json:"tokenUsage,omitempty"`

	// Streaming delta fields (EventTextDelta, EventReasoningDelta, EventCommandOutputDelta)
	MessageID *domain.MessageID  `json:"messageId,omitempty"`
	ItemID    *domain.TurnItemID `json:"itemId,omitempty"`
	Delta     string             `json:"delta,omitempty"`

	// Steer update fields (EventSteerUpdated)
	SteerStatus string `json:"steerStatus,omitempty"` // "pending" | "completed" | "cancelled"

	// Terminal fields (EventTurnTerminal, EventSessionExited)
	RunOrdinal        int                     `json:"runOrdinal,omitempty"`
	TerminalStatus    domain.RunStatus        `json:"terminalStatus,omitempty"` // completed | interrupted | cancelled | failed
	Failure           *domain.ProviderFailure `json:"failure,omitempty"`
	Retry             *domain.ProviderRetry   `json:"retry,omitempty"`
	Reason            string                  `json:"reason,omitempty"`
	ThreadDisposition TurnTerminalDisposition `json:"threadDisposition,omitempty"`
	PromptDropped     bool                    `json:"promptDropped,omitempty"`
	ExitCode          *int                    `json:"exitCode,omitempty"`
}

// SessionHandle represents one live running provider session (e.g., child stdio process).
// Adapters must close Events() when the session exits or Close is called.
type SessionHandle interface {
	SessionID() domain.ProviderSessionID
	InstanceID() domain.ProviderInstanceID
	Driver() domain.ProviderDriverKind
	ProviderSession() domain.ProviderSession
	Events() <-chan ProviderEvent

	EnsureThread(ctx context.Context, input EnsureThreadInput) (domain.ProviderThread, error)
	ResumeThread(ctx context.Context, input ResumeThreadInput) (domain.ProviderThread, error)
	StartTurn(ctx context.Context, input StartTurnInput) error
	SteerTurn(ctx context.Context, input SteerTurnInput) error
	InterruptTurn(ctx context.Context, input InterruptTurnInput) error
	RespondToRuntimeRequest(ctx context.Context, input RespondToRequestInput) error
	RollbackThread(ctx context.Context, input RollbackThreadInput) (ThreadSnapshot, error)
	ForkThread(ctx context.Context, input ForkThreadInput) (domain.ProviderThread, error)
	ReadThreadSnapshot(ctx context.Context, providerThread domain.ProviderThread) (ThreadSnapshot, error)
	Close(ctx context.Context) error
}

// ProviderAdapter is the driver-level factory and capability descriptor registered in Registry.
type ProviderAdapter interface {
	InstanceID() domain.ProviderInstanceID
	Driver() domain.ProviderDriverKind
	DisplayName() string
	Capabilities() domain.ProviderCapabilities
	Probe(ctx context.Context) ProbeResult
	OpenSession(ctx context.Context, input OpenSessionInput) (SessionHandle, error)
}
