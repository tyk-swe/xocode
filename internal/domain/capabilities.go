package domain

import "slices"

type NativeRefStrength string

const (
	NativeRefStrong NativeRefStrength = "strong"
	NativeRefWeak   NativeRefStrength = "weak"
	NativeRefNone   NativeRefStrength = "none"
)

type ProviderRef struct {
	Driver      ProviderDriverKind `json:"driver"`
	NativeID    string             `json:"nativeId,omitempty"`
	Strength    NativeRefStrength  `json:"strength"`
	Fingerprint string             `json:"fingerprint,omitempty"`
	Ordinal     *int               `json:"ordinal,omitempty"`
}

type RuntimePolicyEnforcement string

const (
	RuntimePolicyNative         RuntimePolicyEnforcement = "native"
	RuntimePolicyClientBoundary RuntimePolicyEnforcement = "client-boundary"
)

type TerminalStatusQuality string

const (
	TerminalStatusStrong TerminalStatusQuality = "strong"
	TerminalStatusWeak   TerminalStatusQuality = "weak"
	TerminalStatusNone   TerminalStatusQuality = "none"
)

type SessionCapabilities struct {
	SupportsMultipleProviderThreadsPerSession bool `json:"supportsMultipleProviderThreadsPerSession"`
	SupportsModelSwitchInSession              bool `json:"supportsModelSwitchInSession"`
	SupportsProviderSwitchingViaHandoff       bool `json:"supportsProviderSwitchingViaHandoff"`
	SupportsRuntimeModeSwitchInSession        bool `json:"supportsRuntimeModeSwitchInSession"`
	PendingRequestsSurviveRestart             bool `json:"pendingRequestsSurviveRestart"`
}

type ThreadCapabilities struct {
	CanCreateEmptyThread      bool `json:"canCreateEmptyThread"`
	CanReadThreadSnapshot     bool `json:"canReadThreadSnapshot"`
	CanRollbackThread         bool `json:"canRollbackThread"`
	CanForkThread             bool `json:"canForkThread"`
	CanForkFromTurn           bool `json:"canForkFromTurn"`
	CanForkWhileSourceRunning bool `json:"canForkWhileSourceRunning,omitempty"`
	CanForkFromSubagentThread bool `json:"canForkFromSubagentThread"`
	ExposesNativeThreadID     bool `json:"exposesNativeThreadId"`
}

type TurnCapabilities struct {
	ExposesNativeTurnID                bool                  `json:"exposesNativeTurnId"`
	EmitsTurnStarted                   bool                  `json:"emitsTurnStarted"`
	EmitsTurnCompleted                 bool                  `json:"emitsTurnCompleted"`
	SupportsInterrupt                  bool                  `json:"supportsInterrupt"`
	SupportsNativeResume               bool                  `json:"supportsNativeResume,omitempty"`
	SupportsActiveSteering             bool                  `json:"supportsActiveSteering"`
	ActiveSteeringInterruptsTools      bool                  `json:"activeSteeringInterruptsTools,omitempty"`
	ActiveSteeringAcceptsAttachments   bool                  `json:"activeSteeringAcceptsAttachments,omitempty"`
	SupportsSteeringByInterruptRestart bool                  `json:"supportsSteeringByInterruptRestart"`
	SupportsQueuedMessages             bool                  `json:"supportsQueuedMessages"`
	TerminalStatusQuality              TerminalStatusQuality `json:"terminalStatusQuality"`
}

func (c TurnCapabilities) SteersByRestart() bool {
	return c.SupportsSteeringByInterruptRestart && c.SupportsInterrupt
}

func (c TurnCapabilities) CanSteer() bool {
	return c.SupportsActiveSteering || c.SteersByRestart()
}

type StreamingCapabilities struct {
	StreamsAssistantText  bool `json:"streamsAssistantText"`
	StreamsReasoning      bool `json:"streamsReasoning"`
	StreamsToolOutput     bool `json:"streamsToolOutput"`
	StreamsPlanText       bool `json:"streamsPlanText"`
	EmitsMessageCompleted bool `json:"emitsMessageCompleted"`
}

type ToolCapabilities struct {
	ExposesToolItemIDs           bool `json:"exposesToolItemIds"`
	EmitsToolStarted             bool `json:"emitsToolStarted"`
	EmitsToolCompleted           bool `json:"emitsToolCompleted"`
	EmitsToolOutput              bool `json:"emitsToolOutput"`
	SupportsMCPTools             bool `json:"supportsMcpTools"`
	SupportsDynamicToolCallbacks bool `json:"supportsDynamicToolCallbacks"`
	SupportsBackgroundWait       bool `json:"supportsBackgroundWait,omitempty"`
}

type ApprovalCapabilities struct {
	SupportsCommandApproval           bool `json:"supportsCommandApproval"`
	SupportsFileReadApproval          bool `json:"supportsFileReadApproval"`
	SupportsFileChangeApproval        bool `json:"supportsFileChangeApproval"`
	SupportsApplyPatchApproval        bool `json:"supportsApplyPatchApproval"`
	ApprovalsHaveNativeRequestIDs     bool `json:"approvalsHaveNativeRequestIds"`
	ApprovalCallbacksAreLiveOnly      bool `json:"approvalCallbacksAreLiveOnly"`
	ApprovalsCanOriginateFromSubagent bool `json:"approvalsCanOriginateFromSubagents"`
}

type PlanningCapabilities struct {
	EmitsPlanUpdated            bool `json:"emitsPlanUpdated"`
	EmitsTodoList               bool `json:"emitsTodoList"`
	EmitsProposedPlan           bool `json:"emitsProposedPlan"`
	SupportsStructuredQuestions bool `json:"supportsStructuredQuestions"`
	PlanDeltasHaveItemIDs       bool `json:"planDeltasHaveItemIds"`
}

type SubagentCapabilities struct {
	SupportsSubagents        bool `json:"supportsSubagents"`
	ExposesSubagentThreadIDs bool `json:"exposesSubagentThreadIds"`
	EmitsSubagentLifecycle   bool `json:"emitsSubagentLifecycle"`
	CanWaitForSubagents      bool `json:"canWaitForSubagents"`
	CanCloseSubagents        bool `json:"canCloseSubagents"`
	CanForkSubagentThread    bool `json:"canForkSubagentThread"`
}

type ContextCapabilities struct {
	AcceptsSystemContext        bool `json:"acceptsSystemContext"`
	AcceptsDeveloperContext     bool `json:"acceptsDeveloperContext"`
	AcceptsSyntheticUserContext bool `json:"acceptsSyntheticUserContext"`
	CanGenerateSummaries        bool `json:"canGenerateSummaries"`
	CanConsumeHandoffSummaries  bool `json:"canConsumeHandoffSummaries"`
	SupportsDeltaHandoff        bool `json:"supportsDeltaHandoff"`
	SupportsFullThreadHandoff   bool `json:"supportsFullThreadHandoff"`
	MaxRecommendedHandoffChars  *int `json:"maxRecommendedHandoffChars,omitempty"`
	CanCompactContext           bool `json:"canCompactContext,omitempty"`
}

type CheckpointCapabilities struct {
	AppCanCheckpointFilesystem      bool `json:"appCanCheckpointFilesystem"`
	SupportsNestedCheckpointScopes  bool `json:"supportsNestedCheckpointScopes"`
	ProviderCanRollbackConversation bool `json:"providerCanRollbackConversation"`
	ProviderRollbackReturnsSnapshot bool `json:"providerRollbackReturnsSnapshot"`
	ProviderCanReadConversationSnap bool `json:"providerCanReadConversationSnapshot"`
}

type RuntimePolicyCapabilities struct {
	Enforcement               RuntimePolicyEnforcement `json:"enforcement"`
	SupportedRuntimeModes     []RuntimeMode            `json:"supportedRuntimeModes,omitempty"`
	SupportedInteractionModes []InteractionMode        `json:"supportedInteractionModes,omitempty"`
}

type IdentityCapabilities struct {
	NativeThreadIDs  NativeRefStrength `json:"nativeThreadIds"`
	NativeTurnIDs    NativeRefStrength `json:"nativeTurnIds"`
	NativeItemIDs    NativeRefStrength `json:"nativeItemIds"`
	NativeRequestIDs NativeRefStrength `json:"nativeRequestIds"`
}

type ProviderCapabilities struct {
	Sessions      SessionCapabilities       `json:"sessions"`
	Threads       ThreadCapabilities        `json:"threads"`
	Turns         TurnCapabilities          `json:"turns"`
	Streaming     StreamingCapabilities     `json:"streaming"`
	Tools         ToolCapabilities          `json:"tools"`
	Approvals     ApprovalCapabilities      `json:"approvals"`
	Planning      PlanningCapabilities      `json:"planning"`
	Subagents     SubagentCapabilities      `json:"subagents"`
	Context       ContextCapabilities       `json:"context"`
	Checkpointing CheckpointCapabilities    `json:"checkpointing"`
	Identity      IdentityCapabilities      `json:"identity"`
	RuntimePolicy RuntimePolicyCapabilities `json:"runtimePolicy"`
}

func (c ProviderCapabilities) SupportsRuntimeMode(mode RuntimeMode) bool {
	if len(c.RuntimePolicy.SupportedRuntimeModes) == 0 {
		return mode == RuntimeModeApprovalRequired
	}
	return slices.Contains(c.RuntimePolicy.SupportedRuntimeModes, mode)
}

func (c ProviderCapabilities) SupportsInteractionMode(mode InteractionMode) bool {
	if len(c.RuntimePolicy.SupportedInteractionModes) == 0 {
		return mode == InteractionModeDefault
	}
	return slices.Contains(c.RuntimePolicy.SupportedInteractionModes, mode)
}

func (c ProviderCapabilities) CanRollbackWithConversation() bool {
	return c.Threads.CanRollbackThread && c.Checkpointing.ProviderCanRollbackConversation
}
