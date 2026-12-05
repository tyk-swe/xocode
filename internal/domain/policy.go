package domain

import (
	"fmt"
	"slices"
	"strings"
)

type Actor string

const (
	ActorUser   Actor = "user"
	ActorAgent  Actor = "agent"
	ActorSystem Actor = "system"
)

type CreationSource string

const (
	CreationSourceTUI      CreationSource = "tui"
	CreationSourceCLI      CreationSource = "cli"
	CreationSourceProvider CreationSource = "provider"
	CreationSourceWorkflow CreationSource = "workflow"
	CreationSourceSystem   CreationSource = "system"
)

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

func ValidRuntimeMode(m RuntimeMode) bool {
	_, ok := runtimeModeRank[m]
	return ok
}

func IsRuntimeModeAbove(mode, ceiling RuntimeMode) bool {
	mr, mok := runtimeModeRank[mode]
	cr, cok := runtimeModeRank[ceiling]
	return mok && cok && mr > cr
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

type PermissionCeiling struct {
	RuntimeMode     RuntimeMode     `json:"runtimeMode"`
	InteractionMode InteractionMode `json:"interactionMode"`
}

type InteractionMode string

const (
	InteractionModeDefault InteractionMode = "default"
	InteractionModePlan    InteractionMode = "plan"

	DefaultInteractionMode InteractionMode = InteractionModeDefault
)

func ValidInteractionMode(m InteractionMode) bool {
	return m == InteractionModeDefault || m == InteractionModePlan
}

type ApprovalPolicy string

const (
	ApprovalPolicyUntrusted ApprovalPolicy = "untrusted"
	ApprovalPolicyOnFailure ApprovalPolicy = "on-failure"
	ApprovalPolicyOnRequest ApprovalPolicy = "on-request"
	ApprovalPolicyNever     ApprovalPolicy = "never"
)

type SandboxMode string

const (
	SandboxModeReadOnly         SandboxMode = "read-only"
	SandboxModeWorkspaceWrite   SandboxMode = "workspace-write"
	SandboxModeDangerFullAccess SandboxMode = "danger-full-access"
)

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
	RequestKindSecret          RequestKind = "secret_request"
)

type ApprovalDecision string

const (
	ApprovalAccept           ApprovalDecision = "accept"
	ApprovalAcceptForSession ApprovalDecision = "acceptForSession"
	ApprovalAcceptAlways     ApprovalDecision = "acceptAlways"
	ApprovalDecline          ApprovalDecision = "decline"
	ApprovalCancel           ApprovalDecision = "cancel"
)

type ApprovalOption struct {
	Decision ApprovalDecision `json:"decision"`
	Label    string           `json:"label"`
	Warning  string           `json:"warning,omitempty"`
}

type UserInputQuestionOption struct {
	Label       string `json:"label"`
	Description string `json:"description"`
	Value       string `json:"value,omitempty"`
	Preview     string `json:"preview,omitempty"`
}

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

type UserInputAnswers map[string]any

type ModelSelection struct {
	InstanceID ProviderInstanceID `json:"instanceId"`
	Model      string             `json:"model"`
	Options    map[string]any     `json:"options,omitempty"`
}

type ModelRef struct {
	InstanceID ProviderInstanceID `json:"instanceId"`
	Model      string             `json:"model"`
}

var validEfforts = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra", "ultrathink"}

func NormalizeEffort(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" || slices.Contains(validEfforts, v) {
		return v, nil
	}
	return "", fmt.Errorf("invalid effort %q (expected one of %s)", raw, strings.Join(validEfforts, ", "))
}
