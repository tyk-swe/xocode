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

type RuntimeModeInfo struct {
	Mode        RuntimeMode
	Label       string
	Description string
	Aliases     []string
	Dangerous   bool
}

var runtimeModeCatalog = []RuntimeModeInfo{
	{
		Mode:        RuntimeModeApprovalRequired,
		Label:       "Supervised",
		Description: "Ask before commands and file changes",
		Aliases:     []string{"supervised", "approval"},
	},
	{
		Mode:        RuntimeModeAutoAcceptEdits,
		Label:       "Auto-accept edits",
		Description: "Approve edits, ask for the rest",
		Aliases:     []string{"auto-edits", "auto-edit"},
	},
	{
		Mode:        RuntimeModeAuto,
		Label:       "Auto",
		Description: "Approve routine actions",
	},
	{
		Mode:        RuntimeModeFullAccess,
		Label:       "Full access",
		Description: "Never ask",
		Aliases:     []string{"full"},
		Dangerous:   true,
	},
}

func RuntimeModes() []RuntimeModeInfo {
	out := make([]RuntimeModeInfo, len(runtimeModeCatalog))
	for i, info := range runtimeModeCatalog {
		info.Aliases = slices.Clone(info.Aliases)
		out[i] = info
	}
	return out
}

func RuntimeModeInfoFor(m RuntimeMode) RuntimeModeInfo {
	if i := slices.IndexFunc(runtimeModeCatalog, func(info RuntimeModeInfo) bool { return info.Mode == m }); i >= 0 {
		info := runtimeModeCatalog[i]
		info.Aliases = slices.Clone(info.Aliases)
		return info
	}
	info := runtimeModeCatalog[0]
	info.Aliases = slices.Clone(info.Aliases)
	return info
}

func ParseRuntimeMode(raw string) (RuntimeMode, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	for _, info := range runtimeModeCatalog {
		if v == string(info.Mode) || slices.Contains(info.Aliases, v) {
			return info.Mode, nil
		}
	}
	return "", fmt.Errorf("invalid runtime mode %q (expected %s)", raw, ValidRuntimeModesDescription())
}

func ValidRuntimeModesDescription() string {
	parts := make([]string, len(runtimeModeCatalog))
	for i, info := range runtimeModeCatalog {
		if len(info.Aliases) > 0 {
			parts[i] = fmt.Sprintf("%s (%s)", info.Mode, info.Aliases[0])
		} else {
			parts[i] = string(info.Mode)
		}
	}
	return strings.Join(parts, ", ")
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

func LoosensPermissions(fromRuntime, toRuntime RuntimeMode, fromInteraction, toInteraction InteractionMode) bool {
	return TightensPermissions(toRuntime, fromRuntime, toInteraction, fromInteraction)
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

type InteractionModeInfo struct {
	Mode        InteractionMode
	Label       string
	Description string
	Aliases     []string
}

var interactionModeCatalog = []InteractionModeInfo{
	{
		Mode:        InteractionModeDefault,
		Label:       "Build",
		Description: "Make changes and run commands",
		Aliases:     []string{"build"},
	},
	{
		Mode:        InteractionModePlan,
		Label:       "Plan",
		Description: "Propose a plan before changing anything",
	},
}

func InteractionModes() []InteractionModeInfo {
	out := make([]InteractionModeInfo, len(interactionModeCatalog))
	for i, info := range interactionModeCatalog {
		info.Aliases = slices.Clone(info.Aliases)
		out[i] = info
	}
	return out
}

func InteractionModeInfoFor(m InteractionMode) InteractionModeInfo {
	if i := slices.IndexFunc(interactionModeCatalog, func(info InteractionModeInfo) bool { return info.Mode == m }); i >= 0 {
		info := interactionModeCatalog[i]
		info.Aliases = slices.Clone(info.Aliases)
		return info
	}
	info := interactionModeCatalog[0]
	info.Aliases = slices.Clone(info.Aliases)
	return info
}

func ParseInteractionMode(raw string) (InteractionMode, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	for _, info := range interactionModeCatalog {
		if v == string(info.Mode) || slices.Contains(info.Aliases, v) {
			return info.Mode, nil
		}
	}
	return "", fmt.Errorf("invalid interaction mode %q (expected %s)", raw, ValidInteractionModesDescription())
}

func ValidInteractionModesDescription() string {
	parts := make([]string, len(interactionModeCatalog))
	for i, info := range interactionModeCatalog {
		if len(info.Aliases) > 0 {
			parts[i] = fmt.Sprintf("%s (%s)", info.Mode, info.Aliases[0])
		} else {
			parts[i] = string(info.Mode)
		}
	}
	return strings.Join(parts, ", ")
}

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
