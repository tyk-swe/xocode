package domain

import (
	"fmt"
	"strings"
)

// Actor identifies who initiated a thread, message, or command.
type Actor string

const (
	ActorUser   Actor = "user"
	ActorAgent  Actor = "agent"
	ActorSystem Actor = "system"
)

// CreationSource identifies the surface that originated a record.
type CreationSource string

const (
	CreationSourceTUI      CreationSource = "tui"
	CreationSourceCLI      CreationSource = "cli"
	CreationSourceProvider CreationSource = "provider"
	CreationSourceWorkflow CreationSource = "workflow"
	CreationSourceSystem   CreationSource = "system"
)

// RuntimeMode controls the native permission / sandbox policy enforced by the provider.
// Never emulate missing modes by auto-approving requests.
type RuntimeMode string

const (
	RuntimeModeApprovalRequired RuntimeMode = "approval-required"
	RuntimeModeAutoAcceptEdits  RuntimeMode = "auto-accept-edits"
	RuntimeModeAuto             RuntimeMode = "auto"
	RuntimeModeFullAccess       RuntimeMode = "full-access"

	DefaultRuntimeMode RuntimeMode = RuntimeModeApprovalRequired
)

var runtimeModeRank = map[RuntimeMode]int{
	RuntimeModeApprovalRequired: 0,
	RuntimeModeAutoAcceptEdits:  1,
	RuntimeModeAuto:             2,
	RuntimeModeFullAccess:       3,
}

// ValidRuntimeMode reports whether m is a recognized RuntimeMode.
func ValidRuntimeMode(m RuntimeMode) bool {
	_, ok := runtimeModeRank[m]
	return ok
}

// IsRuntimeModeAbove reports whether mode grants more access than ceiling.
func IsRuntimeModeAbove(mode, ceiling RuntimeMode) bool {
	if ceiling == "" {
		return false
	}
	mr, mok := runtimeModeRank[mode]
	cr, cok := runtimeModeRank[ceiling]
	if !mok || !cok {
		return false
	}
	return mr > cr
}

func StricterRuntimeMode(a, b RuntimeMode) RuntimeMode {
	if IsRuntimeModeAbove(a, b) {
		return b
	}
	return a
}

func TightensPermissions(fromRuntime, toRuntime RuntimeMode, fromInteraction, toInteraction InteractionMode) bool {
	return IsRuntimeModeAbove(fromRuntime, toRuntime) ||
		(fromInteraction != InteractionModePlan && toInteraction == InteractionModePlan)
}

// InteractionMode controls whether the agent runs normally or in planning mode.
type InteractionMode string

const (
	InteractionModeDefault InteractionMode = "default"
	InteractionModePlan    InteractionMode = "plan"

	DefaultInteractionMode InteractionMode = InteractionModeDefault
)

// ValidInteractionMode reports whether m is a recognized InteractionMode.
func ValidInteractionMode(m InteractionMode) bool {
	return m == InteractionModeDefault || m == InteractionModePlan
}

// ApprovalPolicy is an optional provider-specific approval hint (e.g. Codex).
type ApprovalPolicy string

const (
	ApprovalPolicyUntrusted ApprovalPolicy = "untrusted"
	ApprovalPolicyOnFailure ApprovalPolicy = "on-failure"
	ApprovalPolicyOnRequest ApprovalPolicy = "on-request"
	ApprovalPolicyNever     ApprovalPolicy = "never"
)

// SandboxMode is an optional provider-specific sandbox hint (e.g. Codex).
type SandboxMode string

const (
	SandboxModeReadOnly         SandboxMode = "read-only"
	SandboxModeWorkspaceWrite   SandboxMode = "workspace-write"
	SandboxModeDangerFullAccess SandboxMode = "danger-full-access"
)

// RequestKind categorizes a provider runtime request (approval or user input).
type RequestKind string

const (
	RequestKindCommand         RequestKind = "command"
	RequestKindFileRead        RequestKind = "file-read"
	RequestKindFileChange      RequestKind = "file-change"
	RequestKindMCPElicitation  RequestKind = "mcp-elicitation"
	RequestKindPermission      RequestKind = "permission"
	RequestKindDynamicToolCall RequestKind = "dynamic_tool_call"
	RequestKindUserInput       RequestKind = "user_input"
	RequestKindAuthRefresh     RequestKind = "auth_refresh"
)

// ApprovalDecision is the user's decision on a provider approval request.
type ApprovalDecision string

const (
	ApprovalAccept           ApprovalDecision = "accept"
	ApprovalAcceptForSession ApprovalDecision = "acceptForSession"
	ApprovalAcceptAlways     ApprovalDecision = "acceptAlways"
	ApprovalDecline          ApprovalDecision = "decline"
	ApprovalCancel           ApprovalDecision = "cancel"
)

// ApprovalOption describes a selectable option rendered for an approval card.
type ApprovalOption struct {
	Decision ApprovalDecision `json:"decision"`
	Label    string           `json:"label"`
	Warning  string           `json:"warning,omitempty"`
}

// UserInputQuestionOption is a selectable choice for a structured agent question.
type UserInputQuestionOption struct {
	Label       string `json:"label"`
	Description string `json:"description"`
	Value       string `json:"value,omitempty"`
	Preview     string `json:"preview,omitempty"`
}

// UserInputQuestion is a structured question posed by an agent (e.g., AskUserQuestion).
type UserInputQuestion struct {
	ID                string                    `json:"id"`
	Header            string                    `json:"header"`
	Question          string                    `json:"question"`
	Options           []UserInputQuestionOption `json:"options,omitempty"`
	MultiSelect       bool                      `json:"multiSelect,omitempty"`
	AllowCustomAnswer bool                      `json:"allowCustomAnswer,omitempty"`
	InitialAnswer     string                    `json:"initialAnswer,omitempty"`
	Required          bool                      `json:"required,omitempty"`
}

// UserInputAnswers maps question IDs to user-provided answer values.
type UserInputAnswers map[string]any

// ModelSelection identifies a provider instance, model ID, and optional provider-specific options.
type ModelSelection struct {
	InstanceID ProviderInstanceID `json:"instanceId"`
	Model      string             `json:"model"`
	Options    map[string]any     `json:"options,omitempty"`
}

func NormalizeEffort(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" {
		return "", nil
	}
	switch v {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra", "ultrathink":
		return v, nil
	default:
		return "", fmt.Errorf("invalid effort %q (expected one of none, minimal, low, medium, high, xhigh, max, ultra, ultrathink)", raw)
	}
}
