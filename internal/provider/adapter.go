package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

var (
	ErrUnsupported             = errors.New("provider operation unsupported")
	ErrSteerUnsupported        = errors.New("provider does not support active-run steering")
	ErrSteerDeclined           = errors.New("provider declined active-run steer")
	ErrRollbackUnsupported     = errors.New("provider does not support conversation rollback")
	ErrForkUnsupported         = errors.New("provider does not support native thread fork")
	ErrSessionStopped          = errors.New("provider session stopped")
	ErrNativeThreadUnavailable = errors.New("provider conversation is no longer available")
	ErrNativeSessionNotFound   = errors.New("provider native session not found")
	ErrContextLengthExceeded   = errors.New("provider context length exceeded")
	ErrThreadInUse             = errors.New("provider native thread is in use")
	ErrInterruptTimeout        = errors.New("provider did not confirm turn interrupt in time")
	ErrRequiresSignIn          = errors.New("provider requires sign-in or authentication")
	ErrProtocol                = errors.New("provider protocol error")
)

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

const ModelOptionRoleMode = "mode"

type ModelOptionChoice struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	IsDefault   bool   `json:"isDefault,omitempty"`
}

type ModelOptionDescriptor struct {
	ID          string              `json:"id"`
	Label       string              `json:"label"`
	Kind        ModelOptionKind     `json:"kind"`
	Role        string              `json:"role,omitempty"`
	Choices     []ModelOptionChoice `json:"choices,omitempty"`
	DefaultBool bool                `json:"defaultBool,omitempty"`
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

type NativeSessionInfo struct {
	ProviderInstanceID domain.ProviderInstanceID `json:"providerInstanceId,omitempty"`
	Driver             domain.ProviderDriverKind `json:"driver,omitempty"`
	SessionID          string                    `json:"sessionId"`
	Cwd                string                    `json:"cwd,omitempty"`
	GitRoot            string                    `json:"gitRoot,omitempty"`
	ProjectID          domain.ProjectID          `json:"projectId,omitempty"`
	ProjectTitle       string                    `json:"projectTitle,omitempty"`
	Title              string                    `json:"title,omitempty"`
	UpdatedAt          string                    `json:"updatedAt,omitempty"`
	TranscriptPath     string                    `json:"transcriptPath,omitempty"`
}

type NativeSessionLister interface {
	ListNativeSessions(ctx context.Context, cwd string) ([]NativeSessionInfo, error)
}

type ImportedMessage struct {
	ExternalID string             `json:"externalId,omitempty"`
	Role       domain.MessageRole `json:"role"`
	Text       string             `json:"text"`
	Timestamp  time.Time          `json:"timestamp,omitempty"`
}

type NativeSessionTranscript struct {
	SessionID      string            `json:"sessionId"`
	Cwd            string            `json:"cwd,omitempty"`
	GitRoot        string            `json:"gitRoot,omitempty"`
	Title          string            `json:"title,omitempty"`
	Model          string            `json:"model,omitempty"`
	UpdatedAt      string            `json:"updatedAt,omitempty"`
	TranscriptPath string            `json:"transcriptPath,omitempty"`
	Fingerprint    string            `json:"fingerprint,omitempty"`
	Messages       []ImportedMessage `json:"messages,omitempty"`
}

type NativeSessionTranscriptReader interface {
	ReadNativeSessionTranscript(ctx context.Context, sessionID string) (NativeSessionTranscript, error)
}

type AuthMethodInfo struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Type        string   `json:"type,omitempty"`
	EnvVar      string   `json:"envVar,omitempty"`
	Command     string   `json:"command,omitempty"`
	Args        []string `json:"args,omitempty"`
}

type AuthResult struct {
	MethodID        string `json:"methodId,omitempty"`
	URL             string `json:"url,omitempty"`
	DeviceCode      string `json:"deviceCode,omitempty"`
	UserCode        string `json:"userCode,omitempty"`
	VerificationURI string `json:"verificationUri,omitempty"`
	Message         string `json:"message,omitempty"`
}

type LoginPlan struct {
	InstanceID  domain.ProviderInstanceID `json:"instanceId"`
	Driver      domain.ProviderDriverKind `json:"driver"`
	DisplayName string                    `json:"displayName"`
	Mode        string                    `json:"mode"`
	Command     string                    `json:"command,omitempty"`
	Args        []string                  `json:"args,omitempty"`
	Env         []string                  `json:"env,omitempty"`
	Dir         string                    `json:"dir,omitempty"`
	Guidance    string                    `json:"guidance,omitempty"`
	AuthMethods []AuthMethodInfo          `json:"authMethods,omitempty"`
}

type LogoutPlan struct {
	InstanceID  domain.ProviderInstanceID `json:"instanceId"`
	Driver      domain.ProviderDriverKind `json:"driver"`
	DisplayName string                    `json:"displayName"`
	Mode        string                    `json:"mode"`
	Command     string                    `json:"command,omitempty"`
	Args        []string                  `json:"args,omitempty"`
	Env         []string                  `json:"env,omitempty"`
	Dir         string                    `json:"dir,omitempty"`
	Guidance    string                    `json:"guidance,omitempty"`
}

type LogoutResult struct {
	LoggedOut bool        `json:"loggedOut"`
	Guidance  string      `json:"guidance,omitempty"`
	Probe     ProbeResult `json:"probe"`
}
type ProbeResult struct {
	InstanceID         domain.ProviderInstanceID   `json:"instanceId"`
	Driver             domain.ProviderDriverKind   `json:"driver"`
	DisplayName        string                      `json:"displayName"`
	Installed          bool                        `json:"installed"`
	Available          bool                        `json:"available"`
	AuthRequired       bool                        `json:"authRequired,omitempty"`
	AuthMethods        []AuthMethodInfo            `json:"authMethods,omitempty"`
	ExecutablePath     string                      `json:"executablePath,omitempty"`
	Version            string                      `json:"version,omitempty"`
	Compatibility      CompatibilityStatus         `json:"compatibility,omitempty"`
	PolicyDetail       string                      `json:"policyDetail,omitempty"`
	Remediation        string                      `json:"remediation,omitempty"`
	PackageManagerHint string                      `json:"packageManagerHint,omitempty"`
	DefaultModel       string                      `json:"defaultModel,omitempty"`
	Models             []ModelInfo                 `json:"models,omitempty"`
	Capabilities       domain.ProviderCapabilities `json:"capabilities"`
	Detail             string                      `json:"detail,omitempty"`
	Error              string                      `json:"error,omitempty"`
}

type RuntimePolicy struct {
	RuntimeMode     domain.RuntimeMode     `json:"runtimeMode"`
	InteractionMode domain.InteractionMode `json:"interactionMode"`
	Cwd             string                 `json:"cwd"`
	AdditionalDirs  []string               `json:"additionalDirs,omitempty"`
	ApprovalPolicy  domain.ApprovalPolicy  `json:"approvalPolicy,omitempty"`
	SandboxPolicy   domain.SandboxMode     `json:"sandboxPolicy,omitempty"`
}

type TurnMessage struct {
	MessageID      domain.MessageID        `json:"messageId"`
	Text           string                  `json:"text"`
	Attachments    []domain.ChatAttachment `json:"attachments,omitempty"`
	CreatedBy      domain.Actor            `json:"createdBy"`
	CreationSource domain.CreationSource   `json:"creationSource"`
	SenderThreadID *domain.ThreadID        `json:"senderThreadId,omitempty"`
}

type AppContextNote struct {
	Key       string     `json:"key"`
	Text      string     `json:"text"`
	UpdatedAt *time.Time `json:"updatedAt,omitempty"`
}

type OpenSessionInput struct {
	AppThread           *domain.AppThread        `json:"-"`
	Tools               *ToolServer              `json:"-"`
	Env                 map[string]string        `json:"-"`
	ThreadID            domain.ThreadID          `json:"threadId"`
	ProviderSessionID   domain.ProviderSessionID `json:"providerSessionId"`
	ModelSelection      domain.ModelSelection    `json:"modelSelection"`
	RuntimePolicy       RuntimePolicy            `json:"runtimePolicy"`
	ResumeFromSession   *domain.ProviderSession  `json:"resumeFromSession,omitempty"`
	InitialNativeThread string                   `json:"initialNativeThreadId,omitempty"`
}

const (
	FailureNativeThreadUnavailable = "native_thread_unavailable"
	FailureContextLengthExceeded   = "context_length_exceeded"
)

func IsContextOverflowError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrContextLengthExceeded) {
		return true
	}
	var adapterErr *AdapterError
	if errors.As(err, &adapterErr) && strings.EqualFold(strings.TrimSpace(adapterErr.Code), FailureContextLengthExceeded) {
		return true
	}
	return looksLikeContextOverflow(err.Error())
}

func IsContextOverflowFailure(failure *domain.ProviderFailure) bool {
	if failure == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(failure.Code), FailureContextLengthExceeded) {
		return true
	}
	return looksLikeContextOverflow(failure.Message)
}

func looksLikeContextOverflow(msg string) bool {
	lower := strings.ToLower(msg)
	for _, needle := range []string{
		"context_length_exceeded",
		"context length exceeded",
		"prompt is too long",
		"maximum context length",
		"context window exceeded",
		"exceeds the context window",
		"input is too long",
		"too many tokens",
		"token limit exceeded",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

type EnsureThreadInput struct {
	ThreadID       domain.ThreadID       `json:"threadId"`
	Title          string                `json:"title,omitempty"`
	ModelSelection domain.ModelSelection `json:"modelSelection"`
	RuntimePolicy  RuntimePolicy         `json:"runtimePolicy"`
	Tools          *ToolServer           `json:"-"`
}

type ResumeThreadInput struct {
	ProviderThread domain.ProviderThread  `json:"providerThread"`
	ThreadID       domain.ThreadID        `json:"threadId,omitempty"`
	ModelSelection *domain.ModelSelection `json:"modelSelection,omitempty"`
	RuntimePolicy  *RuntimePolicy         `json:"runtimePolicy,omitempty"`
	Tools          *ToolServer            `json:"-"`
}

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

type SteerTurnInput struct {
	ThreadID       domain.ThreadID        `json:"threadId"`
	RunID          domain.RunID           `json:"runId"`
	ProviderThread domain.ProviderThread  `json:"providerThread"`
	ProviderTurnID domain.ProviderTurnID  `json:"providerTurnId"`
	Message        TurnMessage            `json:"message"`
	ModelSelection *domain.ModelSelection `json:"modelSelection,omitempty"`
	AppContext     []AppContextNote       `json:"appContext,omitempty"`
}

type InterruptTurnInput struct {
	ProviderThread        domain.ProviderThread `json:"providerThread"`
	ProviderTurnID        domain.ProviderTurnID `json:"providerTurnId"`
	RequestRuntimeRestart bool                  `json:"requestRuntimeRestart,omitempty"`
}

type RespondToRequestInput struct {
	RequestID         domain.RuntimeRequestID  `json:"requestId"`
	Decision          *domain.ApprovalDecision `json:"decision,omitempty"`
	Feedback          string                   `json:"feedback,omitempty"`
	Answers           domain.UserInputAnswers  `json:"answers,omitempty"`
	Attachments       []domain.ChatAttachment  `json:"attachments,omitempty"`
	AnswerAttachments map[string][]string      `json:"answerAttachments,omitempty"`
}

type RollbackTarget struct {
	Type          string               `json:"type"` // "thread_start" | "provider_turn"
	CheckpointID  domain.CheckpointID  `json:"checkpointId"`
	AppRunOrdinal int                  `json:"appRunOrdinal"`
	ProviderTurn  *domain.ProviderTurn `json:"providerTurn,omitempty"`
}

type RollbackThreadInput struct {
	ProviderThread      domain.ProviderThread `json:"providerThread"`
	Target              RollbackTarget        `json:"target"`
	ProviderThreadTurns []domain.ProviderTurn `json:"providerThreadTurns,omitempty"`
	Tools               *ToolServer           `json:"-"`
}

type ForkThreadInput struct {
	SourceProviderThread domain.ProviderThread  `json:"sourceProviderThread"`
	SourceProviderTurns  []domain.ProviderTurn  `json:"sourceProviderTurns,omitempty"`
	ProviderTurnID       *domain.ProviderTurnID `json:"providerTurnId,omitempty"`
	TargetThreadID       domain.ThreadID        `json:"targetThreadId"`
	ModelSelection       *domain.ModelSelection `json:"modelSelection,omitempty"`
	RuntimePolicy        *RuntimePolicy         `json:"runtimePolicy,omitempty"`
	Tools                *ToolServer            `json:"-"`
}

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
	EventRateLimitsUpdated     ProviderEventType = "rate_limits.updated"
	EventBackgroundTasksEnded  ProviderEventType = "background_tasks.ended"
	EventSessionExited         ProviderEventType = "session.exited"
	EventContinuationRequested ProviderEventType = "continuation.requested"
)

type TurnTerminalDisposition string

const (
	ThreadDispositionReusable TurnTerminalDisposition = "reusable"
	ThreadDispositionBroken   TurnTerminalDisposition = "broken"
)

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
	ProviderSession   *domain.ProviderSession     `json:"providerSession,omitempty"`
	ProviderThread    *domain.ProviderThread      `json:"providerThread,omitempty"`
	ProviderTurn      *domain.ProviderTurn        `json:"providerTurn,omitempty"`
	Message           *domain.ConversationMessage `json:"message,omitempty"`
	TurnItem          *domain.TurnItem            `json:"turnItem,omitempty"`
	RuntimeRequest    *domain.RuntimeRequest      `json:"runtimeRequest,omitempty"`
	Plan              *domain.PlanArtifact        `json:"plan,omitempty"`
	Subagent          *domain.Subagent            `json:"subagent,omitempty"`
	Node              *domain.ExecutionNode       `json:"node,omitempty"`
	TokenUsage        *domain.TokenUsage          `json:"tokenUsage,omitempty"`
	RateLimitSnapshot *domain.RateLimitSnapshot   `json:"rateLimitSnapshot,omitempty"`
	EndedTaskIDs      []string                    `json:"endedTaskIds,omitempty"`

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
	ApplyRuntimePolicy(ctx context.Context, policy RuntimePolicy) error
	RespondToRuntimeRequest(ctx context.Context, input RespondToRequestInput) error
	RollbackThread(ctx context.Context, input RollbackThreadInput) error
	ForkThread(ctx context.Context, input ForkThreadInput) (domain.ProviderThread, error)
	Close(ctx context.Context) error
}

type BackgroundTaskSource interface {
	BackgroundTaskIDs() []string
}

type PrepareCompactionInput struct {
	ThreadID             domain.ThreadID       `json:"threadId"`
	AppThread            domain.AppThread      `json:"appThread"`
	SourceProviderThread domain.ProviderThread `json:"sourceProviderThread"`
	ModelSelection       domain.ModelSelection `json:"modelSelection"`
	RuntimePolicy        RuntimePolicy         `json:"runtimePolicy"`
	Env                  map[string]string     `json:"-"`
}

type PreparedCompaction struct {
	ProviderThread domain.ProviderThread `json:"providerThread"`
	Summary        string                `json:"summary,omitempty"`
	Metadata       map[string]any        `json:"metadata,omitempty"`
}

type PreparedCompactionAdapter interface {
	PrepareCompaction(ctx context.Context, input PrepareCompactionInput) (PreparedCompaction, error)
}

type ProviderAdapter interface {
	InstanceID() domain.ProviderInstanceID
	Driver() domain.ProviderDriverKind
	DisplayName() string
	Capabilities() domain.ProviderCapabilities
	Probe(ctx context.Context) ProbeResult
	DiscoverModels(ctx context.Context) (ModelCatalog, error)
	OpenSession(ctx context.Context, input OpenSessionInput) (SessionHandle, error)
}
