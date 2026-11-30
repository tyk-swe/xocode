package codex

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	DriverName                = "codex"
	CodexClientName           = "T3 Code"
	CodexClientTitle          = "T3 Code"
	CodexClientVersion        = "0.1.13"
	CodexOriginatorEnvVar     = "CODEX_INTERNAL_ORIGINATOR_OVERRIDE"
	MCPAppExtensionID         = "io.modelcontextprotocol/ui"
	MCPAppMIMEType            = "text/html;profile=mcp-app"
	CodexMinSupportedVersion  = "0.156.0"
	CodexMinNonBrokenVersion  = "0.149.0"
	CodexStrictConfigUnloadOK = "0.154.0"
)

type VersionCompatibility string

const (
	VersionSupported   VersionCompatibility = "supported"
	VersionUnsupported VersionCompatibility = "unsupported"
	VersionBroken      VersionCompatibility = "broken"
	VersionUnknown     VersionCompatibility = "unknown"
)

type GranularApprovalSettings struct {
	MCPElicitations    bool `json:"mcp_elicitations"`
	RequestPermissions bool `json:"request_permissions"`
	Rules              bool `json:"rules"`
	SandboxApproval    bool `json:"sandbox_approval"`
	SkillApproval      bool `json:"skill_approval"`
}

type GranularApprovalPolicy struct {
	Granular GranularApprovalSettings `json:"granular"`
}

func FullAccessApprovalPolicy() GranularApprovalPolicy {
	return GranularApprovalPolicy{
		Granular: GranularApprovalSettings{
			MCPElicitations:    true,
			RequestPermissions: false,
			Rules:              false,
			SandboxApproval:    false,
			SkillApproval:      false,
		},
	}
}

type LaunchOptions struct {
	Binary              string
	Args                []string
	ExtraArgs           []string
	CWD                 string
	Env                 []string
	HomePath            string
	StrictConfigVersion string
}

var (
	codexCLIVersionPattern  = regexp.MustCompile(`(?:^|\s)v?(\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?)(?:\s|$)`)
	codexUserAgentVerRegexp = regexp.MustCompile(`/([^\s]+)`)
)

func ParseCodexVersion(output string) string {
	m := codexCLIVersionPattern.FindStringSubmatch(output)
	if len(m) < 2 {
		return ""
	}
	return m[1]
}

func ParseUserAgentVersion(userAgent string) string {
	m := codexUserAgentVerRegexp.FindStringSubmatch(userAgent)
	if len(m) < 2 {
		return ""
	}
	return m[1]
}

type semver struct {
	major int
	minor int
	patch int
	pre   string
}

func parseSemver(raw string) (semver, bool) {
	trimmed := strings.TrimPrefix(strings.TrimSpace(raw), "v")
	if trimmed == "" {
		return semver{}, false
	}
	core, pre, _ := strings.Cut(trimmed, "-")
	core, _, _ = strings.Cut(core, "+")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return semver{}, false
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	patch, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil || major < 0 || minor < 0 || patch < 0 {
		return semver{}, false
	}
	return semver{major: major, minor: minor, patch: patch, pre: pre}, true
}

func compareSemver(a, b semver) int {
	if a.major != b.major {
		if a.major < b.major {
			return -1
		}
		return 1
	}
	if a.minor != b.minor {
		if a.minor < b.minor {
			return -1
		}
		return 1
	}
	if a.patch != b.patch {
		if a.patch < b.patch {
			return -1
		}
		return 1
	}
	return 0
}

func CodexVersionCompatibility(raw string) VersionCompatibility {
	v, ok := parseSemver(raw)
	if !ok || v.pre != "" {
		return VersionUnknown
	}
	minSupported, _ := parseSemver(CodexMinSupportedVersion)
	minNonBroken, _ := parseSemver(CodexMinNonBrokenVersion)
	if compareSemver(v, minNonBroken) < 0 {
		return VersionBroken
	}
	if compareSemver(v, minSupported) < 0 {
		return VersionUnsupported
	}
	return VersionSupported
}

func BuildAppServerArgs(baseArgs, extraArgs []string, strictConfigVersion string) []string {
	if len(baseArgs) > 0 {
		out := make([]string, 0, len(baseArgs)+len(extraArgs))
		out = append(out, baseArgs...)
		out = append(out, extraArgs...)
		return out
	}
	setUnloadDelay := true
	if slices.Contains(extraArgs, "--strict-config") {
		v, ok := parseSemver(strictConfigVersion)
		minOK, _ := parseSemver(CodexStrictConfigUnloadOK)
		setUnloadDelay = ok && compareSemver(v, minOK) >= 0
	}
	out := make([]string, 0, 3+len(extraArgs))
	out = append(out, "app-server")
	if setUnloadDelay {
		out = append(out, "-c", "thread_unload_delay_secs=0")
	}
	out = append(out, extraArgs...)
	return out
}

func expandHomePath(raw, homeDir string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || homeDir == "" {
		return trimmed
	}
	if trimmed == "~" {
		return homeDir
	}
	if strings.HasPrefix(trimmed, "~/") || strings.HasPrefix(trimmed, `~\`) {
		return filepath.Join(homeDir, trimmed[2:])
	}
	return trimmed
}

func BuildCodexEnv(hostEnv, overrideEnv []string, homePath, homeDir string) []string {
	entries := make(map[string]string, len(hostEnv)+len(overrideEnv)+2)
	order := make([]string, 0, len(hostEnv)+len(overrideEnv)+2)
	set := func(k, v string) {
		if _, exists := entries[k]; !exists {
			order = append(order, k)
		}
		entries[k] = v
	}

	set(CodexOriginatorEnvVar, CodexClientName)
	for _, entry := range hostEnv {
		if k, v, ok := strings.Cut(entry, "="); ok {
			set(k, v)
		}
	}
	for _, entry := range overrideEnv {
		if k, v, ok := strings.Cut(entry, "="); ok {
			set(k, v)
		}
	}
	if expandedHome := expandHomePath(homePath, homeDir); expandedHome != "" {
		set("CODEX_HOME", expandedHome)
	} else if cur, ok := entries["CODEX_HOME"]; ok && strings.TrimSpace(cur) != "" {
		set("CODEX_HOME", expandHomePath(cur, homeDir))
	}

	out := make([]string, 0, len(order))
	for _, k := range order {
		out = append(out, k+"="+entries[k])
	}
	return out
}

func prepareCodexEnv(cfgEnv []string, homePath string) []string {
	homeDir, _ := os.UserHomeDir()
	if len(cfgEnv) == 0 {
		return BuildCodexEnv(os.Environ(), nil, homePath, homeDir)
	}
	hasPath := slices.ContainsFunc(cfgEnv, func(e string) bool {
		k, _, ok := strings.Cut(e, "=")
		return ok && strings.EqualFold(k, "PATH")
	})
	if hasPath {
		return BuildCodexEnv(cfgEnv, nil, homePath, homeDir)
	}
	return BuildCodexEnv(os.Environ(), cfgEnv, homePath, homeDir)
}

// NormalizeModel strips the "Default" sentinel (case-insensitive) and whitespace
// so it is never sent to Codex as a literal model ID.
func NormalizeModel(model string) string {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" || strings.EqualFold(trimmed, "default") {
		return ""
	}
	return trimmed
}

// CanonicalizeCWD resolves symlinks in cwd (e.g. macOS /tmp -> /private/tmp).
func CanonicalizeCWD(cwd string) string {
	trimmed := strings.TrimSpace(cwd)
	if trimmed == "" {
		return ""
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return trimmed
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return abs
	}
	return resolved
}

// RPCID represents a JSON-RPC 2.0 request/response identifier (number or string),
// preserving its exact wire JSON encoding while providing a canonical map key.
type RPCID struct {
	Raw json.RawMessage
}

// IntRPCID constructs a numeric JSON-RPC ID.
func IntRPCID(n int64) RPCID {
	return RPCID{Raw: json.RawMessage(strconv.FormatInt(n, 10))}
}

// StringRPCID constructs a string JSON-RPC ID.
func StringRPCID(s string) RPCID {
	b, _ := json.Marshal(s)
	return RPCID{Raw: b}
}

// IsValid reports whether id is a valid JSON string or number (not null/empty).
func (id RPCID) IsValid() bool {
	trimmed := strings.TrimSpace(string(id.Raw))
	if trimmed == "" || trimmed == "null" {
		return false
	}
	if strings.HasPrefix(trimmed, "\"") {
		var s string
		return json.Unmarshal(id.Raw, &s) == nil
	}
	var n float64
	return json.Unmarshal(id.Raw, &n) == nil
}

// Key returns a normalized string representation suitable as a map key.
func (id RPCID) Key() string {
	trimmed := strings.TrimSpace(string(id.Raw))
	if strings.HasPrefix(trimmed, "\"") {
		var s string
		if err := json.Unmarshal(id.Raw, &s); err == nil {
			return s
		}
	}
	return trimmed
}

// MarshalJSON encodes the raw JSON-RPC ID verbatim.
func (id RPCID) MarshalJSON() ([]byte, error) {
	if len(id.Raw) == 0 {
		return []byte("null"), nil
	}
	return id.Raw, nil
}

// UnmarshalJSON captures the raw JSON-RPC ID verbatim.
func (id *RPCID) UnmarshalJSON(data []byte) error {
	cp := make([]byte, len(data))
	copy(cp, data)
	id.Raw = cp
	return nil
}

// RPCError is the JSON-RPC 2.0 error object.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) rejectsMethod(method string) bool {
	return e.Code == -32601 || e.Code == -32600 && strings.Contains(e.Message, "unknown variant `"+method+"`")
}

func (e *RPCError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("codex json-rpc error (%d): %s", e.Code, e.Message)
}

// RPCMessage is a generic incoming JSON-RPC 2.0 envelope (request, response, or notification).
type RPCMessage struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      *RPCID          `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// IsRequest reports whether msg is a server-to-client JSON-RPC request (has method and valid id).
func (m *RPCMessage) IsRequest() bool {
	return m != nil && m.Method != "" && m.ID != nil && m.ID.IsValid()
}

// IsNotification reports whether msg is a server notification (has method and no id).
func (m *RPCMessage) IsNotification() bool {
	return m != nil && m.Method != "" && (m.ID == nil || !m.ID.IsValid())
}

// IsResponse reports whether msg is a JSON-RPC response (has valid id and no method).
func (m *RPCMessage) IsResponse() bool {
	return m != nil && m.Method == "" && m.ID != nil && m.ID.IsValid()
}

// OutgoingRequest is a client-to-server JSON-RPC 2.0 request.
type OutgoingRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      RPCID  `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

// OutgoingNotification is a client-to-server JSON-RPC 2.0 notification.
type OutgoingNotification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

// OutgoingResponse is a client-to-server JSON-RPC 2.0 response for a server request.
type OutgoingResponse struct {
	JSONRPC string    `json:"jsonrpc"`
	ID      RPCID     `json:"id"`
	Result  any       `json:"result,omitempty"`
	Error   *RPCError `json:"error,omitempty"`
}

// --- Handshake ---

type ClientInfo struct {
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Version string `json:"version"`
}

type InitializeCapabilities struct {
	ExperimentalAPI           bool           `json:"experimentalApi,omitempty"`
	OptOutNotificationMethods []string       `json:"optOutNotificationMethods,omitempty"`
	Extensions                map[string]any `json:"extensions,omitempty"`
}

type InitializeParams struct {
	ClientInfo   ClientInfo              `json:"clientInfo"`
	Capabilities *InitializeCapabilities `json:"capabilities,omitempty"`
}

type InitializeResult struct {
	CodexHome      string `json:"codexHome,omitempty"`
	PlatformFamily string `json:"platformFamily,omitempty"`
	PlatformOS     string `json:"platformOs,omitempty"`
	UserAgent      string `json:"userAgent,omitempty"`
}

type ModelListParams struct {
	IncludeHidden bool    `json:"includeHidden"`
	Cursor        *string `json:"cursor,omitempty"`
	Limit         int     `json:"limit,omitempty"`
}

type ModelReasoningEffortOption struct {
	ReasoningEffort string `json:"reasoningEffort"`
	Description     string `json:"description,omitempty"`
}

type ModelServiceTierOption struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
}

type ModelListItem struct {
	ID                        string                       `json:"id"`
	Model                     string                       `json:"model"`
	DisplayName               string                       `json:"displayName,omitempty"`
	Description               string                       `json:"description,omitempty"`
	Hidden                    bool                         `json:"hidden,omitempty"`
	IsDefault                 bool                         `json:"isDefault,omitempty"`
	DefaultReasoningEffort    string                       `json:"defaultReasoningEffort,omitempty"`
	SupportedReasoningEfforts []ModelReasoningEffortOption `json:"supportedReasoningEfforts,omitempty"`
	DefaultServiceTier        string                       `json:"defaultServiceTier,omitempty"`
	ServiceTiers              []ModelServiceTierOption     `json:"serviceTiers,omitempty"`
	AdditionalSpeedTiers      []string                     `json:"additionalSpeedTiers,omitempty"`
}

type ModelListResult struct {
	Data       []ModelListItem `json:"data"`
	NextCursor *string         `json:"nextCursor,omitempty"`
}

// --- Thread lifecycle ---

type ThreadStartParams struct {
	Model                 string         `json:"model,omitempty"`
	CWD                   string         `json:"cwd,omitempty"`
	ApprovalPolicy        any            `json:"approvalPolicy,omitempty"`
	ApprovalsReviewer     string         `json:"approvalsReviewer,omitempty"`
	Sandbox               string         `json:"sandbox,omitempty"`
	ServiceTier           string         `json:"serviceTier,omitempty"`
	BaseInstructions      string         `json:"baseInstructions,omitempty"`
	DeveloperInstructions string         `json:"developerInstructions,omitempty"`
	Ephemeral             *bool          `json:"ephemeral,omitempty"`
	Config                map[string]any `json:"config,omitempty"`
}

type ThreadInfo struct {
	ID        string `json:"id"`
	CWD       string `json:"cwd,omitempty"`
	Model     string `json:"model,omitempty"`
	CreatedAt int64  `json:"createdAt,omitempty"`
	UpdatedAt int64  `json:"updatedAt,omitempty"`
}

type ThreadStartResult struct {
	Thread ThreadInfo `json:"thread"`
}

type ThreadResumeParams struct {
	ThreadID       string         `json:"threadId"`
	Model          string         `json:"model,omitempty"`
	CWD            string         `json:"cwd,omitempty"`
	ApprovalPolicy any            `json:"approvalPolicy,omitempty"`
	Sandbox        string         `json:"sandbox,omitempty"`
	ExcludeTurns   *bool          `json:"excludeTurns,omitempty"`
	Config         map[string]any `json:"config,omitempty"`
}

type ThreadResumeResult struct {
	Thread ThreadInfo `json:"thread"`
}

type ThreadForkParams struct {
	ThreadID       string         `json:"threadId"`
	LastTurnID     string         `json:"lastTurnId,omitempty"`
	ExcludeTurns   *bool          `json:"excludeTurns,omitempty"`
	Model          string         `json:"model,omitempty"`
	CWD            string         `json:"cwd,omitempty"`
	ApprovalPolicy any            `json:"approvalPolicy,omitempty"`
	Sandbox        string         `json:"sandbox,omitempty"`
	Config         map[string]any `json:"config,omitempty"`
}

type ThreadForkResult struct {
	Thread ThreadInfo `json:"thread"`
}

type ThreadRollbackParams struct {
	ThreadID string `json:"threadId"`
	NumTurns int    `json:"numTurns"`
}

type ThreadRevertParams struct {
	ThreadID     string `json:"threadId"`
	BeforeTurnID string `json:"beforeTurnId"`
}

type ThreadRevertResult struct {
	Thread ThreadInfo `json:"thread"`
}

type ThreadTurnsListParams struct {
	ThreadID      string  `json:"threadId"`
	Cursor        *string `json:"cursor,omitempty"`
	Limit         int     `json:"limit,omitempty"`
	SortDirection string  `json:"sortDirection,omitempty"`
	ItemsView     string  `json:"itemsView,omitempty"`
}

type ThreadTurnSummary struct {
	ID     string `json:"id"`
	Status string `json:"status,omitempty"`
}

type ThreadTurnsListResult struct {
	Data       []ThreadTurnSummary `json:"data"`
	NextCursor *string             `json:"nextCursor,omitempty"`
}

// --- Turn lifecycle ---

type UserInputItem struct {
	Type string `json:"type"` // "text", "localImage", "image", etc.
	Text string `json:"text,omitempty"`
	Path string `json:"path,omitempty"`
	URL  string `json:"url,omitempty"`
}

type CollaborationMode struct {
	Mode     string         `json:"mode"`
	Settings map[string]any `json:"settings,omitempty"`
}

type TurnStartParams struct {
	ThreadID          string             `json:"threadId"`
	Input             []UserInputItem    `json:"input"`
	Model             string             `json:"model,omitempty"`
	CWD               string             `json:"cwd,omitempty"`
	ApprovalPolicy    any                `json:"approvalPolicy,omitempty"`
	ApprovalsReviewer string             `json:"approvalsReviewer,omitempty"`
	SandboxPolicy     any                `json:"sandboxPolicy,omitempty"`
	Effort            string             `json:"effort,omitempty"`
	ServiceTier       string             `json:"serviceTier,omitempty"`
	Summary           string             `json:"summary,omitempty"`
	CollaborationMode *CollaborationMode `json:"collaborationMode,omitempty"`
}

type TurnErrorPayload struct {
	Message           string          `json:"message"`
	AdditionalDetails string          `json:"additionalDetails,omitempty"`
	CodexErrorInfo    json.RawMessage `json:"codexErrorInfo,omitempty"`
}

type TurnObject struct {
	ID        string            `json:"id"`
	Status    string            `json:"status,omitempty"` // "inProgress", "completed", "interrupted", "failed"
	StartedAt *int64            `json:"startedAt,omitempty"`
	Error     *TurnErrorPayload `json:"error,omitempty"`
}

type TurnStartResult struct {
	Turn TurnObject `json:"turn"`
}

type TurnSteerParams struct {
	ThreadID       string          `json:"threadId"`
	ExpectedTurnID string          `json:"expectedTurnId"`
	Input          []UserInputItem `json:"input"`
}

type TurnSteerResult struct {
	TurnID string `json:"turnId"`
}

type TurnInterruptParams struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
}

// --- Server Notifications ---

type TurnStartedNotification struct {
	ThreadID string     `json:"threadId"`
	Turn     TurnObject `json:"turn"`
}

type TurnCompletedNotification struct {
	ThreadID string     `json:"threadId"`
	Turn     TurnObject `json:"turn"`
}

type PatchChangeKind struct {
	Type     string `json:"type"` // "add", "delete", "update"
	MovePath string `json:"move_path,omitempty"`
}

type FileUpdateChange struct {
	Path string          `json:"path"`
	Kind PatchChangeKind `json:"kind"`
	Diff string          `json:"diff"`
}

type McpToolCallError struct {
	Message string `json:"message"`
}

type ThreadItem struct {
	ID               string             `json:"id"`
	Type             string             `json:"type"` // agentMessage, reasoning, plan, commandExecution, fileChange, mcpToolCall, dynamicToolCall, userMessage
	Status           string             `json:"status,omitempty"`
	Text             string             `json:"text,omitempty"`
	Summary          []string           `json:"summary,omitempty"`
	Content          json.RawMessage    `json:"content,omitempty"`
	Command          string             `json:"command,omitempty"`
	CWD              string             `json:"cwd,omitempty"`
	AggregatedOutput string             `json:"aggregatedOutput,omitempty"`
	ExitCode         *int               `json:"exitCode,omitempty"`
	DurationMS       *int64             `json:"durationMs,omitempty"`
	Changes          []FileUpdateChange `json:"changes,omitempty"`
	Server           string             `json:"server,omitempty"`
	Tool             string             `json:"tool,omitempty"`
	Namespace        string             `json:"namespace,omitempty"`
	Arguments        json.RawMessage    `json:"arguments,omitempty"`
	Result           json.RawMessage    `json:"result,omitempty"`
	Error            *McpToolCallError  `json:"error,omitempty"`
	ContentItems     json.RawMessage    `json:"contentItems,omitempty"`
	Success          *bool              `json:"success,omitempty"`
	CommandActions   []CommandAction    `json:"commandActions,omitempty"`

	Phase             string                      `json:"phase,omitempty"`
	Kind              string                      `json:"kind,omitempty"`
	AgentThreadID     string                      `json:"agentThreadId,omitempty"`
	AgentPath         string                      `json:"agentPath,omitempty"`
	Model             string                      `json:"model,omitempty"`
	Prompt            string                      `json:"prompt,omitempty"`
	ReceiverThreadIDs []string                    `json:"receiverThreadIds,omitempty"`
	AgentsStates      map[string]CollabAgentState `json:"agentsStates,omitempty"`
}

type CollabAgentState struct {
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

type CommandAction struct {
	Type  string `json:"type"`
	Path  string `json:"path,omitempty"`
	Query string `json:"query,omitempty"`
}

type ItemNotification struct {
	ThreadID string     `json:"threadId"`
	TurnID   string     `json:"turnId"`
	Item     ThreadItem `json:"item"`
}

type TextDeltaNotification struct {
	ThreadID     string `json:"threadId"`
	TurnID       string `json:"turnId"`
	ItemID       string `json:"itemId"`
	Delta        string `json:"delta"`
	SummaryIndex int    `json:"summaryIndex,omitempty"`
	ContentIndex int    `json:"contentIndex,omitempty"`
}

type TurnPlanStep struct {
	Step   string `json:"step"`
	Status string `json:"status"` // "pending", "inProgress", "completed"
}

type TurnPlanUpdatedNotification struct {
	ThreadID    string         `json:"threadId"`
	TurnID      string         `json:"turnId"`
	Explanation string         `json:"explanation,omitempty"`
	Plan        []TurnPlanStep `json:"plan"`
}

type TokenUsageCounts struct {
	TotalTokens           int64 `json:"totalTokens"`
	InputTokens           int64 `json:"inputTokens"`
	CachedInputTokens     int64 `json:"cachedInputTokens"`
	OutputTokens          int64 `json:"outputTokens"`
	ReasoningOutputTokens int64 `json:"reasoningOutputTokens"`
}

type ThreadTokenUsage struct {
	Last               TokenUsageCounts `json:"last"`
	Total              TokenUsageCounts `json:"total"`
	ModelContextWindow *int64           `json:"modelContextWindow,omitempty"`
}

type ThreadTokenUsageUpdatedNotification struct {
	ThreadID   string           `json:"threadId"`
	TurnID     string           `json:"turnId"`
	TokenUsage ThreadTokenUsage `json:"tokenUsage"`
}

type RateLimitWindow struct {
	UsedPercent        float64 `json:"usedPercent"`
	ResetsAt           *int64  `json:"resetsAt,omitempty"`
	WindowDurationMins *int64  `json:"windowDurationMins,omitempty"`
}

type RateLimitSnapshot struct {
	LimitID              string           `json:"limitId,omitempty"`
	PlanType             string           `json:"planType,omitempty"`
	RateLimitReachedType string           `json:"rateLimitReachedType,omitempty"`
	Primary              *RateLimitWindow `json:"primary,omitempty"`
	Secondary            *RateLimitWindow `json:"secondary,omitempty"`
}

type AccountRateLimitsUpdatedNotification struct {
	RateLimits RateLimitSnapshot `json:"rateLimits"`
}

type ErrorNotification struct {
	ThreadID  string           `json:"threadId,omitempty"`
	TurnID    string           `json:"turnId,omitempty"`
	WillRetry bool             `json:"willRetry"`
	Error     TurnErrorPayload `json:"error"`
}

type ServerRequestResolvedNotification struct {
	RequestID RPCID `json:"requestId"`
}

// --- Server-Initiated Requests ---

type NetworkApprovalContext struct {
	Protocol string `json:"protocol"`
	Host     string `json:"host"`
}

type CommandExecutionRequestApprovalParams struct {
	ThreadID                        string                  `json:"threadId"`
	TurnID                          string                  `json:"turnId"`
	ItemID                          string                  `json:"itemId"`
	ApprovalID                      string                  `json:"approvalId,omitempty"`
	Command                         string                  `json:"command,omitempty"`
	CWD                             string                  `json:"cwd,omitempty"`
	Reason                          string                  `json:"reason,omitempty"`
	NetworkApprovalContext          *NetworkApprovalContext `json:"networkApprovalContext,omitempty"`
	ProposedNetworkPolicyAmendments []json.RawMessage       `json:"proposedNetworkPolicyAmendments,omitempty"`
}

type ApprovalDecisionResponse struct {
	Decision any `json:"decision"`
}

type FileChangeRequestApprovalParams struct {
	ThreadID  string `json:"threadId"`
	TurnID    string `json:"turnId"`
	ItemID    string `json:"itemId"`
	GrantRoot string `json:"grantRoot,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

type FileSystemPermissions struct {
	Read  []string `json:"read,omitempty"`
	Write []string `json:"write,omitempty"`
}

type NetworkPermissions struct {
	Enabled bool `json:"enabled,omitempty"`
}

type PermissionProfile struct {
	FileSystem *FileSystemPermissions `json:"fileSystem,omitempty"`
	Network    *NetworkPermissions    `json:"network,omitempty"`
}

type PermissionsRequestApprovalParams struct {
	ThreadID    string            `json:"threadId"`
	TurnID      string            `json:"turnId"`
	ItemID      string            `json:"itemId"`
	Reason      string            `json:"reason,omitempty"`
	Permissions PermissionProfile `json:"permissions"`
}

type PermissionsRequestApprovalResponse struct {
	Permissions PermissionProfile `json:"permissions"`
	Scope       string            `json:"scope"` // "turn" or "session"
}

type UserInputQuestionOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type UserInputQuestion struct {
	ID       string                    `json:"id"`
	Header   string                    `json:"header,omitempty"`
	Question string                    `json:"question"`
	IsOther  bool                      `json:"isOther,omitempty"`
	IsSecret bool                      `json:"isSecret,omitempty"`
	Options  []UserInputQuestionOption `json:"options,omitempty"`
}

type ToolRequestUserInputParams struct {
	ThreadID   string              `json:"threadId"`
	TurnID     string              `json:"turnId"`
	ItemID     string              `json:"itemId"`
	IsBlocking bool                `json:"isBlocking,omitempty"`
	Questions  []UserInputQuestion `json:"questions"`
}

type ToolUserInputAnswer struct {
	Answers []string `json:"answers"`
}

type ToolRequestUserInputResponse struct {
	Answers map[string]ToolUserInputAnswer `json:"answers"`
}

type LegacyExecCommandApprovalParams struct {
	ConversationID string   `json:"conversationId"`
	CallID         string   `json:"callId"`
	ApprovalID     string   `json:"approvalId,omitempty"`
	Command        []string `json:"command"`
	CWD            string   `json:"cwd,omitempty"`
	Reason         string   `json:"reason,omitempty"`
}

type LegacyApplyPatchApprovalParams struct {
	ConversationID string `json:"conversationId"`
	CallID         string `json:"callId"`
	GrantRoot      string `json:"grantRoot,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

// --- Formatting & Error Classification Helpers ---

// FormatCommandApprovalPrompt builds a concise prompt for command execution approval.
func FormatCommandApprovalPrompt(command, cwd string, netCtx *NetworkApprovalContext) string {
	var lines []string
	if c := strings.TrimSpace(command); c != "" {
		lines = append(lines, c)
	}
	if d := strings.TrimSpace(cwd); d != "" {
		lines = append(lines, "cwd "+d)
	}
	if netCtx != nil {
		lines = append(lines, fmt.Sprintf("network %s %s", netCtx.Protocol, netCtx.Host))
	}
	return strings.Join(lines, "\n")
}

// FormatFileChangeApprovalPrompt builds a concise prompt for file change approval.
func FormatFileChangeApprovalPrompt(grantRoot string, changes map[string]PatchChangeKind) string {
	paths := make([]string, 0, len(changes))
	for p := range changes {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	lines := make([]string, 0, len(paths)+1)
	for _, p := range paths {
		ch := changes[p]
		if ch.Type == "update" && ch.MovePath != "" {
			lines = append(lines, fmt.Sprintf("%s %s -> %s", ch.Type, p, ch.MovePath))
		} else {
			lines = append(lines, fmt.Sprintf("%s %s", ch.Type, p))
		}
	}
	if r := strings.TrimSpace(grantRoot); r != "" {
		lines = append(lines, "write "+r)
	}
	return strings.Join(lines, "\n")
}

// FormatPermissionsApprovalPrompt formats requested filesystem/network permissions.
func FormatPermissionsApprovalPrompt(perms PermissionProfile) string {
	var lines []string
	if perms.FileSystem != nil {
		for _, p := range perms.FileSystem.Read {
			lines = append(lines, "read "+p)
		}
		for _, p := range perms.FileSystem.Write {
			lines = append(lines, "write "+p)
		}
	}
	if perms.Network != nil && perms.Network.Enabled {
		lines = append(lines, "network")
	}
	return strings.Join(lines, "\n")
}

// FormatMultiFilePatch produces a unified git diff patch for Codex fileChange items.
func FormatMultiFilePatch(changes []FileUpdateChange) string {
	var b strings.Builder
	for _, ch := range changes {
		oldPath := ch.Path
		newPath := ch.Path
		if ch.Kind.Type == "update" && ch.Kind.MovePath != "" {
			newPath = ch.Kind.MovePath
		}
		gitHeader := fmt.Sprintf("diff --git %q %q\n", "a/"+oldPath, "b/"+newPath)
		var section string
		if ch.Kind.Type == "update" && strings.HasPrefix(ch.Diff, "diff --git ") {
			section = ch.Diff
		} else if ch.Kind.Type == "update" && strings.HasPrefix(ch.Diff, "--- ") {
			section = gitHeader + ch.Diff
		} else {
			hunks := ch.Diff
			if ch.Kind.Type != "update" {
				lines := strings.Split(ch.Diff, "\n")
				hasFinalNL := strings.HasSuffix(ch.Diff, "\n")
				if hasFinalNL && len(lines) > 0 {
					lines = lines[:len(lines)-1]
				}
				added := ch.Kind.Type == "add"
				rng := fmt.Sprintf("1,%d", len(lines))
				prefix := "-"
				hdr := fmt.Sprintf("@@ -%s +0,0 @@\n", rng)
				if added {
					prefix = "+"
					hdr = fmt.Sprintf("@@ -0,0 +%s @@\n", rng)
				}
				var hb strings.Builder
				hb.WriteString(hdr)
				for _, l := range lines {
					hb.WriteString(prefix)
					hb.WriteString(l)
					hb.WriteByte('\n')
				}
				if !hasFinalNL {
					hb.WriteString("\\ No newline at end of file\n")
				}
				hunks = hb.String()
			}
			before := fmt.Sprintf("%q", "a/"+oldPath)
			after := fmt.Sprintf("%q", "b/"+newPath)
			if ch.Kind.Type == "add" {
				before = "/dev/null"
			}
			if ch.Kind.Type == "delete" {
				after = "/dev/null"
			}
			section = fmt.Sprintf("%s--- %s\n+++ %s\n%s", gitHeader, before, after, hunks)
		}
		b.WriteString(section)
		if !strings.HasSuffix(section, "\n") {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// FailureClassification represents a normalized provider failure derived from Codex errors.
type FailureClassification struct {
	Class     string // "usage_limit", "transport_error", "provider_error"
	Code      string
	Message   string
	Retryable bool
	ResetAt   *time.Time
}

// ParseCodexErrorInfo extracts the discriminator code and optional HTTP status code from codexErrorInfo.
func ParseCodexErrorInfo(raw json.RawMessage) (code string, httpStatus int) {
	if len(raw) == 0 {
		return "", 0
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, 0
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return "", 0
	}
	for k, v := range obj {
		code = k
		var detail struct {
			HTTPStatusCode *int `json:"httpStatusCode"`
		}
		if err := json.Unmarshal(v, &detail); err == nil && detail.HTTPStatusCode != nil {
			httpStatus = *detail.HTTPStatusCode
		}
		break
	}
	return code, httpStatus
}

// MergeRateLimits merges a partial rate-limit notification into the previous snapshot.
func MergeRateLimits(prev *RateLimitSnapshot, upd RateLimitSnapshot) *RateLimitSnapshot {
	if upd.LimitID != "" && upd.LimitID != "codex" {
		return prev
	}
	if prev == nil {
		cp := upd
		return &cp
	}
	merged := *prev
	if upd.LimitID != "" {
		merged.LimitID = upd.LimitID
	}
	if upd.PlanType != "" {
		merged.PlanType = upd.PlanType
	}
	if upd.RateLimitReachedType != "" {
		merged.RateLimitReachedType = upd.RateLimitReachedType
	}
	if upd.Primary != nil {
		merged.Primary = upd.Primary
	}
	if upd.Secondary != nil {
		merged.Secondary = upd.Secondary
	}
	return &merged
}

// UsageLimitResetAt computes the latest reset time among exhausted (>=100%) rate-limit windows.
func UsageLimitResetAt(snap *RateLimitSnapshot) *time.Time {
	if snap == nil {
		return nil
	}
	var latest *time.Time
	for _, w := range []*RateLimitWindow{snap.Primary, snap.Secondary} {
		if w == nil || w.UsedPercent < 100 || w.ResetsAt == nil || *w.ResetsAt <= 0 {
			continue
		}
		t := time.Unix(*w.ResetsAt, 0).UTC()
		if latest == nil || t.After(*latest) {
			latest = &t
		}
	}
	return latest
}

var codexResetTextRe = regexp.MustCompile(`[Tt]ry again at (?:([A-Z][a-z]{2}) (\d{1,2})(?:st|nd|rd|th), (\d{4}) )?(\d{1,2}):(\d{2}) ([AP]M)\.`)

var shortMonths = map[string]time.Month{
	"Jan": time.January, "Feb": time.February, "Mar": time.March,
	"Apr": time.April, "May": time.May, "Jun": time.June,
	"Jul": time.July, "Aug": time.August, "Sep": time.September,
	"Oct": time.October, "Nov": time.November, "Dec": time.December,
}

// ParseCodexResetText parses Codex's prose reset timestamps such as
// "Try again at 3:37 PM." or "try again at Nov 11th, 2026 3:37 PM.".
func ParseCodexResetText(message string, failedAt time.Time, loc *time.Location) *time.Time {
	m := codexResetTextRe.FindStringSubmatch(message)
	if len(m) == 0 {
		return nil
	}
	if loc == nil {
		loc = time.Local
	}
	localFail := failedAt.In(loc)
	year, month, day := localFail.Year(), localFail.Month(), localFail.Day()
	if m[1] != "" {
		mon, ok := shortMonths[m[1]]
		if !ok {
			return nil
		}
		d, err1 := strconv.Atoi(m[2])
		y, err2 := strconv.Atoi(m[3])
		if err1 != nil || err2 != nil {
			return nil
		}
		year, month, day = y, mon, d
	}
	hour, err1 := strconv.Atoi(m[4])
	minute, err2 := strconv.Atoi(m[5])
	if err1 != nil || err2 != nil {
		return nil
	}
	hour = hour % 12
	if m[6] == "PM" {
		hour += 12
	}
	// Codex omits seconds, so advance by 1 minute so resumption never fires early.
	reset := time.Date(year, month, day, hour, minute, 0, 0, loc).Add(time.Minute).UTC()
	if !reset.After(failedAt.UTC()) {
		return nil
	}
	return &reset
}

// ClassifyTurnError maps a Codex TurnErrorPayload into a normalized FailureClassification.
func ClassifyTurnError(errPayload *TurnErrorPayload, failedAt time.Time, snap *RateLimitSnapshot) FailureClassification {
	if errPayload == nil {
		return FailureClassification{
			Class:   "provider_error",
			Message: "Codex turn failed.",
		}
	}
	code, httpStatus := ParseCodexErrorInfo(errPayload.CodexErrorInfo)
	msg := strings.TrimSpace(errPayload.AdditionalDetails)
	if msg == "" {
		msg = strings.TrimSpace(errPayload.Message)
	}
	if msg == "" {
		msg = "Codex turn failed."
	}

	lower := strings.ToLower(msg + " " + errPayload.Message)
	isUsageLimit := code == "usageLimitExceeded" ||
		code == "rateLimitExceeded" ||
		httpStatus == 429 ||
		strings.Contains(lower, "usage limit") ||
		strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "subscription sharing usage limit") ||
		strings.Contains(lower, "subscription_sharing_usage_limit_exceeded") ||
		strings.Contains(lower, "subscription_sharing_workplace_individual_usage_limit_exceeded")

	class := "provider_error"
	if isUsageLimit {
		class = "usage_limit"
	} else if (code == "responseStreamDisconnected" || code == "responseStreamConnectionFailed" || code == "httpConnectionFailed") && httpStatus == 0 {
		class = "transport_error"
	}

	var resetAt *time.Time
	if class == "usage_limit" {
		resetAt = UsageLimitResetAt(snap)
		if resetAt == nil {
			resetAt = ParseCodexResetText(msg, failedAt, time.Local)
		}
	}

	return FailureClassification{
		Class:     class,
		Code:      code,
		Message:   msg,
		Retryable: class == "usage_limit" || class == "transport_error",
		ResetAt:   resetAt,
	}
}
