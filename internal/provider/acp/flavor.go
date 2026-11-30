package acp

import (
	"context"
	"encoding/json"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	CancelBehaviorWaitForPrompt = "wait-for-prompt"
	CancelBehaviorInterrupt     = "interrupt"

	ResumeMethodLoad   = "load"
	ResumeMethodResume = "resume"
)

type ConfigOptionAssignment struct {
	ID    string
	Value any
}

type TurnContext struct {
	ThreadID         domain.ThreadID
	RunID            domain.RunID
	ProviderThreadID domain.ProviderThreadID
	ProviderTurnID   domain.ProviderTurnID
	RootNodeID       domain.NodeID
	NativeSessionID  string
}

type Flavor struct {
	DriverKind        domain.ProviderDriverKind
	Capabilities      *domain.ProviderCapabilities
	BuildCapabilities func(base domain.ProviderCapabilities, agentCaps AgentCapabilities, initResp *InitializeResponse) domain.ProviderCapabilities

	ClientInfo              *Implementation
	InitializeMeta          map[string]any
	BuildInitializeMeta     func(ctx context.Context, input provider.OpenSessionInput) map[string]any
	ClientCapabilities      *ClientCapabilities
	AllowTerminalCapability bool

	BuildSpawnSpec func(ctx context.Context, cfg Config, input provider.OpenSessionInput) (ProcessSpec, error)

	ChecksVersionAtHandshake bool
	OnInitializeResult       func(ctx context.Context, resp *InitializeResponse) error

	AuthenticateEagerly bool
	AuthMethod          string
	BuildAuthMeta       func(resp *InitializeResponse) map[string]any

	ResumeMethod                   string
	SessionLoadReplayIdleReadiness bool
	SessionLoadReplayIdleGap       time.Duration

	CancelBehavior string
	CancelMeta     map[string]any
	CancelTimeout  time.Duration

	SteersWithPrompt func(initResp *InitializeResponse) bool
	SteerTurn        func(ctx context.Context, s *Session, input provider.SteerTurnInput) error

	BuildSessionMeta       func(initResp *InitializeResponse, policy provider.RuntimePolicy, isResume bool) map[string]any
	AdditionalDirectories  func(policy provider.RuntimePolicy) []string
	MapModeToWire          func(policy provider.RuntimePolicy) string
	SessionConfigForPolicy func(policy provider.RuntimePolicy) []ConfigOptionAssignment

	ApplyModelSelection func(ctx context.Context, s *Session, nativeSessionID string, sel domain.ModelSelection) error
	AllowUnlistedModel  bool
	AlwaysSetModel      bool
	CustomModels        []string

	UseClientPolicy             bool
	PermissionDisposition       func(policy PolicyContext, req RequestPermissionRequest) PermissionDisposition
	AnswerablePermissionOptions func(req RequestPermissionRequest) []PermissionOption
	OnPermission                func(ctx context.Context, s *Session, req RequestPermissionRequest) (RequestPermissionResponse, bool, *RPCError)

	OnElicitation          func(ctx context.Context, s *Session, req CreateElicitationRequest) (CreateElicitationResponse, bool, *RPCError)
	ExtractElicitationForm func(req CreateElicitationRequest) *ElicitationQuestionForm
	AllowElicitationOther  bool

	OnExtRequest           func(ctx context.Context, s *Session, method string, params json.RawMessage) (any, bool, *RPCError)
	OnExtNotification      func(s *Session, method string, params json.RawMessage) bool
	TransformSessionUpdate func(notif SessionNotification, upd *SessionUpdateEnvelope) (SessionNotification, *SessionUpdateEnvelope)
	IgnoreSessionUpdate    func(notif SessionNotification, upd *SessionUpdateEnvelope) bool
	NormalizeToolCall      func(state *ToolCallState, upd *SessionUpdateEnvelope) *ToolCallState
	OnToolCall             func(s *Session, state *ToolCallState, upd *SessionUpdateEnvelope) bool

	RollbackByFreshSession bool

	PreferHTTPMCP   bool
	EnableACPMCP    bool
	BuildMCPServers func(tools *provider.ToolServer, agentCaps AgentCapabilities) []MCPServer

	UseTextCoalescer          bool
	TextDeltaCoalesceInterval time.Duration

	CompactThread           func(ctx context.Context, s *Session, pt domain.ProviderThread) error
	Probe                   func(ctx context.Context, cfg Config) provider.ProbeResult
	ClassifyError           func(err error, beforePrompt bool) *provider.AdapterError
	SupportsImagePrompts    bool
	PromptInactivityTimeout time.Duration
	OnStderr                func(text string)
}

func DefaultV2Capabilities() domain.ProviderCapabilities {
	return domain.ProviderCapabilities{
		Sessions: domain.SessionCapabilities{
			SupportsMultipleProviderThreadsPerSession: false,
			SupportsModelSwitchInSession:              false,
			SupportsProviderSwitchingViaHandoff:       true,
			SupportsRuntimeModeSwitchInSession:        false,
			PendingRequestsSurviveRestart:             false,
		},
		Threads: domain.ThreadCapabilities{
			CanCreateEmptyThread:      true,
			CanReadThreadSnapshot:     false,
			CanRollbackThread:         true,
			CanForkThread:             false,
			CanForkFromTurn:           false,
			CanForkFromSubagentThread: false,
			ExposesNativeThreadID:     true,
		},
		Turns: domain.TurnCapabilities{
			ExposesNativeTurnID:                false,
			EmitsTurnStarted:                   true,
			EmitsTurnCompleted:                 true,
			SupportsInterrupt:                  true,
			SupportsNativeResume:               false,
			SupportsActiveSteering:             false,
			SupportsSteeringByInterruptRestart: true,
			SupportsQueuedMessages:             true,
			TerminalStatusQuality:              domain.TerminalStatusStrong,
		},
		Streaming: domain.StreamingCapabilities{
			StreamsAssistantText:  true,
			StreamsReasoning:      true,
			StreamsToolOutput:     true,
			StreamsPlanText:       false,
			EmitsMessageCompleted: true,
		},
		Tools: domain.ToolCapabilities{
			ExposesToolItemIDs:           true,
			EmitsToolStarted:             true,
			EmitsToolCompleted:           true,
			EmitsToolOutput:              true,
			SupportsMCPTools:             false,
			SupportsDynamicToolCallbacks: false,
		},
		Approvals: domain.ApprovalCapabilities{
			SupportsCommandApproval:           true,
			SupportsFileReadApproval:          true,
			SupportsFileChangeApproval:        true,
			SupportsApplyPatchApproval:        false,
			ApprovalsHaveNativeRequestIDs:     false,
			ApprovalCallbacksAreLiveOnly:      true,
			ApprovalsCanOriginateFromSubagent: false,
		},
		Planning: domain.PlanningCapabilities{
			EmitsPlanUpdated:            true,
			EmitsTodoList:               true,
			EmitsProposedPlan:           false,
			SupportsStructuredQuestions: true,
			PlanDeltasHaveItemIDs:       false,
		},
		Subagents: domain.SubagentCapabilities{
			SupportsSubagents: false,
		},
		Context: domain.ContextCapabilities{
			AcceptsSystemContext:        false,
			AcceptsDeveloperContext:     false,
			AcceptsSyntheticUserContext: true,
			CanGenerateSummaries:        true,
			CanConsumeHandoffSummaries:  true,
			SupportsDeltaHandoff:        true,
			SupportsFullThreadHandoff:   true,
		},
		Checkpointing: domain.CheckpointCapabilities{
			AppCanCheckpointFilesystem:      true,
			SupportsNestedCheckpointScopes:  true,
			ProviderCanRollbackConversation: false,
			ProviderRollbackReturnsSnapshot: true,
			ProviderCanReadConversationSnap: false,
		},
		Identity: domain.IdentityCapabilities{
			NativeThreadIDs:  domain.NativeRefStrong,
			NativeTurnIDs:    domain.NativeRefWeak,
			NativeItemIDs:    domain.NativeRefWeak,
			NativeRequestIDs: domain.NativeRefWeak,
		},
		RuntimePolicy: domain.RuntimePolicyCapabilities{
			Enforcement:               domain.RuntimePolicyClientBoundary,
			SupportedRuntimeModes:     []domain.RuntimeMode{domain.RuntimeModeApprovalRequired, domain.RuntimeModeAutoAcceptEdits, domain.RuntimeModeFullAccess},
			SupportedInteractionModes: []domain.InteractionMode{domain.InteractionModeDefault},
		},
	}
}

func NewFlavorAdapter(cfg Config, flavor Flavor) *Adapter {
	driver := flavor.DriverKind
	if driver == "" {
		driver = domain.DriverACP
	}
	if cfg.InstanceID == "" {
		cfg.InstanceID = domain.DefaultInstanceIDForDriver(driver)
	}
	if cfg.DisplayName == "" {
		cfg.DisplayName = string(cfg.InstanceID)
	}
	flavor.DriverKind = driver
	return &Adapter{
		cfg:    cfg,
		flavor: &flavor,
	}
}

func NewFlavorAdapterFromConfig(instanceID domain.ProviderInstanceID, cfg config.ProviderInstanceConfig, flavor Flavor) *Adapter {
	envCopy := make(map[string]string, len(cfg.Env))
	for k, v := range cfg.Env {
		envCopy[k] = v
	}
	cmd := cfg.Command
	if cmd == "" {
		cmd = cfg.BinaryPath
	}
	args := append([]string(nil), cfg.Args...)
	if len(cfg.ExtraArgs) > 0 {
		args = append(args, cfg.ExtraArgs...)
	}
	return NewFlavorAdapter(Config{
		InstanceID:   instanceID,
		DisplayName:  cfg.DisplayName,
		Command:      cmd,
		Args:         args,
		Env:          envCopy,
		DefaultModel: cfg.DefaultModel,
		Models:       append([]string(nil), cfg.Models...),
		Workdir:      cfg.Workdir,
	}, flavor)
}
