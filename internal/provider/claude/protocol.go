package claude

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aymanbagabas/go-udiff"

	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	DriverName                = "claude"
	ClaudeEntrypointEnvVar    = "CLAUDE_CODE_ENTRYPOINT"
	ClaudeEntrypointValue     = "t3-code"
	ClaudeMinSupportedVersion = "2.1.280"
	ClaudeMinGracefulVersion  = "2.1.111"
)

type VersionCompatibility string

const (
	VersionSupported   VersionCompatibility = "supported"
	VersionGraceful    VersionCompatibility = "graceful"
	VersionUnsupported VersionCompatibility = "unsupported"
	VersionUnknown     VersionCompatibility = "unknown"
)

var claudeHostSessionVars = []string{
	"CLAUDECODE",
	"CLAUDE_CODE_SESSION_ID",
	"CLAUDE_CODE_HOST_SESSION_ID",
	"CLAUDE_CODE_CHILD_SESSION",
	"CLAUDE_CODE_SESSION_ATTENDED",
	"CLAUDE_CODE_MESSAGING_SOCKET",
	"CLAUDE_CODE_MESSAGING_TOKEN",
	"CLAUDE_CODE_EXECPATH",
	"CLAUDE_CODE_DESKTOP_APP_VERSION",
	"CLAUDE_EFFORT",
	"CLAUDE_PID",
	"CLAUDE_AGENT_SDK_VERSION",
	"ELECTRON_RUN_AS_NODE",
}

type LaunchOptions struct {
	Binary          string
	ExtraArgs       []string
	CWD             string
	Env             []string
	HomePath        string
	Model           string
	Effort          string
	Settings        map[string]any
	PermissionMode  string
	ResumeSessionID string
	ResumeSessionAt string
	ForkSession     bool
	IncludePartials bool
	ToolConfig      string
}

var claudeVersionPattern = regexp.MustCompile(`(\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?)`)

func ParseClaudeVersion(output string) string {
	m := claudeVersionPattern.FindStringSubmatch(output)
	if len(m) < 2 {
		return ""
	}
	return m[1]
}

type claudeSemver struct {
	major int
	minor int
	patch int
	pre   string
}

func parseClaudeSemver(raw string) (claudeSemver, bool) {
	trimmed := strings.TrimPrefix(strings.TrimSpace(raw), "v")
	if trimmed == "" {
		return claudeSemver{}, false
	}
	core, pre, _ := strings.Cut(trimmed, "-")
	core, _, _ = strings.Cut(core, "+")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return claudeSemver{}, false
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	patch, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil || major < 0 || minor < 0 || patch < 0 {
		return claudeSemver{}, false
	}
	return claudeSemver{major: major, minor: minor, patch: patch, pre: pre}, true
}

func compareClaudeSemver(a, b claudeSemver) int {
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

func ClaudeVersionCompatibility(raw string) VersionCompatibility {
	v, ok := parseClaudeSemver(raw)
	if !ok || v.pre != "" {
		return VersionUnknown
	}
	minSupported, _ := parseClaudeSemver(ClaudeMinSupportedVersion)
	minGraceful, _ := parseClaudeSemver(ClaudeMinGracefulVersion)
	if compareClaudeSemver(v, minGraceful) < 0 {
		return VersionUnsupported
	}
	if compareClaudeSemver(v, minSupported) < 0 {
		return VersionGraceful
	}
	return VersionSupported
}

func expandClaudeHomePath(raw, homeDir string) string {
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

func isScrubbedClaudeVar(name string) bool {
	return slices.Contains(claudeHostSessionVars, name)
}

func BuildClaudeEnv(hostEnv, overrideEnv []string, homePath, homeDir string) []string {
	entries := make(map[string]string, len(hostEnv)+len(overrideEnv)+2)
	order := make([]string, 0, len(hostEnv)+len(overrideEnv)+2)
	set := func(k, v string) {
		if _, exists := entries[k]; !exists {
			order = append(order, k)
		}
		entries[k] = v
	}

	for _, entry := range hostEnv {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || isScrubbedClaudeVar(k) {
			continue
		}
		set(k, v)
	}
	set(ClaudeEntrypointEnvVar, ClaudeEntrypointValue)
	for _, entry := range overrideEnv {
		if k, v, ok := strings.Cut(entry, "="); ok {
			set(k, v)
		}
	}
	if expandedHome := expandClaudeHomePath(homePath, homeDir); expandedHome != "" {
		set("CLAUDE_CONFIG_DIR", expandedHome)
	}

	out := make([]string, 0, len(order))
	for _, k := range order {
		out = append(out, k+"="+entries[k])
	}
	return out
}

func prepareClaudeEnv(cfgEnv []string, homePath string) []string {
	homeDir, _ := os.UserHomeDir()
	if len(cfgEnv) == 0 {
		return BuildClaudeEnv(os.Environ(), nil, homePath, homeDir)
	}
	hasPath := slices.ContainsFunc(cfgEnv, func(e string) bool {
		k, _, ok := strings.Cut(e, "=")
		return ok && strings.EqualFold(k, "PATH")
	})
	if !hasPath {
		return BuildClaudeEnv(os.Environ(), cfgEnv, homePath, homeDir)
	}
	hostEntrypoint, hostHasEntrypoint := os.LookupEnv(ClaudeEntrypointEnvVar)
	entrypointCount := 0
	var lastEntrypoint string
	for _, entry := range cfgEnv {
		if k, v, ok := strings.Cut(entry, "="); ok && k == ClaudeEntrypointEnvVar {
			entrypointCount++
			lastEntrypoint = v
		}
	}
	var overrides []string
	if entrypointCount > 1 || (entrypointCount == 1 && (!hostHasEntrypoint || lastEntrypoint != hostEntrypoint)) {
		overrides = append(overrides, ClaudeEntrypointEnvVar+"="+lastEntrypoint)
	}
	return BuildClaudeEnv(cfgEnv, overrides, homePath, homeDir)
}

func IsValidCLIEffort(effort string) bool {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "low", "medium", "high", "xhigh", "max":
		return true
	default:
		return false
	}
}

func IsUltrathinkEffort(effort string) bool {
	return strings.EqualFold(strings.TrimSpace(effort), "ultrathink")
}

func ApplyUltrathinkPrefix(text string) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || strings.HasPrefix(trimmed, "/") {
		return text
	}
	if len(trimmed) >= len("ultrathink:") && strings.EqualFold(trimmed[:len("ultrathink:")], "ultrathink:") {
		return text
	}
	return "Ultrathink:\n" + text
}

// NormalizeModel strips the "Default" sentinel (case-insensitive) and whitespace
// so it is never sent to the Claude CLI as a literal model ID.
func NormalizeModel(model string) string {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" || strings.EqualFold(trimmed, "default") {
		return ""
	}
	return trimmed
}

// CanonicalizeCWD resolves symlinks in cwd (e.g. macOS /tmp -> /private/tmp)
// so path comparisons with provider-reported paths remain consistent.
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

// BuildCLIArgs builds the command-line arguments for spawning the Claude CLI
// in bidirectional NDJSON stream-json mode.
func BuildCLIArgs(opts LaunchOptions) []string {
	args := make([]string, 0, 16+len(opts.ExtraArgs))
	args = append(args, opts.ExtraArgs...)
	args = append(args,
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		"--permission-prompt-tool", "stdio",
	)
	if opts.IncludePartials {
		args = append(args, "--include-partial-messages")
	}
	if model := NormalizeModel(opts.Model); model != "" {
		args = append(args, "--model", model)
	}
	if effort := strings.ToLower(strings.TrimSpace(opts.Effort)); IsValidCLIEffort(effort) {
		args = append(args, "--effort", effort)
	}
	if len(opts.Settings) > 0 {
		if encoded, err := json.Marshal(opts.Settings); err == nil {
			args = append(args, "--settings", string(encoded))
		}
	}
	if opts.ToolConfig != "" {
		args = append(args, "--mcp-config", opts.ToolConfig, "--allowedTools", "mcp__"+provider.ToolServerName+"__*")
	}
	if mode := strings.TrimSpace(opts.PermissionMode); mode != "" {
		args = append(args, "--permission-mode", mode)
		if mode == "bypassPermissions" {
			args = append(args, "--dangerously-skip-permissions")
		}
	}
	if resume := strings.TrimSpace(opts.ResumeSessionID); resume != "" {
		args = append(args, "--resume", resume)
		if resumeAt := strings.TrimSpace(opts.ResumeSessionAt); resumeAt != "" {
			args = append(args, "--resume-session-at", resumeAt)
		}
		if opts.ForkSession {
			args = append(args, "--fork-session")
		}
	}
	return args
}

// Frame is the parsed outer NDJSON envelope received from Claude CLI stdout.
type Frame struct {
	Type            string          `json:"type"`
	Subtype         string          `json:"subtype,omitempty"`
	UUID            string          `json:"uuid,omitempty"`
	SessionID       string          `json:"session_id,omitempty"`
	ParentToolUseID *string         `json:"parent_tool_use_id,omitempty"`
	RequestID       string          `json:"request_id,omitempty"`
	Raw             json.RawMessage `json:"-"`

	// Decoded typed payloads (only the one matching Type is populated).
	SystemInit      *SystemInitMessage      `json:"-"`
	SystemStatus    *SystemStatusMessage    `json:"-"`
	StreamEvent     *StreamEventMessage     `json:"-"`
	Assistant       *AssistantMessage       `json:"-"`
	User            *UserMessage            `json:"-"`
	Result          *ResultMessage          `json:"-"`
	RateLimitEvent  *RateLimitEventMessage  `json:"-"`
	ControlRequest  *ControlRequestMessage  `json:"-"`
	ControlResponse *ControlResponseMessage `json:"-"`
	Task            *TaskMessage            `json:"-"`
	Command         *CommandLifecycle       `json:"-"`
	Background      *BackgroundTasksMessage `json:"-"`
}

type CommandLifecycle struct {
	CommandUUID string `json:"command_uuid"`
	State       string `json:"state"`
}

type BackgroundTasksMessage struct {
	Tasks []BackgroundTask `json:"tasks"`
}

type BackgroundTask struct {
	TaskID   string `json:"task_id"`
	TaskType string `json:"task_type"`
}

type ResultOrigin struct {
	Kind string `json:"kind"`
}

type TaskMessage struct {
	Subtype      string     `json:"subtype"`
	TaskID       string     `json:"task_id"`
	ParentTaskID string     `json:"parent_task_id,omitempty"`
	TaskType     string     `json:"task_type,omitempty"`
	SubagentType string     `json:"subagent_type,omitempty"`
	Description  string     `json:"description,omitempty"`
	Prompt       string     `json:"prompt,omitempty"`
	LastToolName string     `json:"last_tool_name,omitempty"`
	Status       string     `json:"status,omitempty"`
	Summary      string     `json:"summary,omitempty"`
	Patch        *TaskPatch `json:"patch,omitempty"`
}

type TaskPatch struct {
	Status string `json:"status,omitempty"`
}

// SystemInitMessage is emitted as {"type":"system","subtype":"init",...}.
type SystemInitMessage struct {
	Type              string   `json:"type"`
	Subtype           string   `json:"subtype"`
	SessionID         string   `json:"session_id"`
	CWD               string   `json:"cwd,omitempty"`
	Model             string   `json:"model,omitempty"`
	PermissionMode    string   `json:"permissionMode,omitempty"`
	Tools             []string `json:"tools,omitempty"`
	ClaudeCodeVersion string   `json:"claude_code_version,omitempty"`
}

// SystemStatusMessage is emitted as {"type":"system","subtype":"status",...}.
type SystemStatusMessage struct {
	Type           string  `json:"type"`
	Subtype        string  `json:"subtype"`
	SessionID      string  `json:"session_id,omitempty"`
	Status         *string `json:"status,omitempty"`
	PermissionMode string  `json:"permissionMode,omitempty"`
}

// StreamEventMessage wraps Anthropic SSE events emitted with --include-partial-messages.
type StreamEventMessage struct {
	Type            string          `json:"type"`
	UUID            string          `json:"uuid,omitempty"`
	SessionID       string          `json:"session_id,omitempty"`
	ParentToolUseID *string         `json:"parent_tool_use_id,omitempty"`
	Event           StreamEventBody `json:"event"`
}

// StreamEventBody represents an Anthropic streaming event payload.
type StreamEventBody struct {
	Type         string         `json:"type"`
	Index        int            `json:"index,omitempty"`
	Message      *MessageHeader `json:"message,omitempty"`
	ContentBlock *ContentBlock  `json:"content_block,omitempty"`
	Delta        *StreamDelta   `json:"delta,omitempty"`
	Usage        *Usage         `json:"usage,omitempty"`
}

// MessageHeader appears inside message_start stream events.
type MessageHeader struct {
	ID    string `json:"id,omitempty"`
	Model string `json:"model,omitempty"`
	Role  string `json:"role,omitempty"`
	Usage *Usage `json:"usage,omitempty"`
}

// StreamDelta represents content_block_delta / message_delta payloads.
type StreamDelta struct {
	Type        string `json:"type,omitempty"`
	Text        string `json:"text,omitempty"`
	Thinking    string `json:"thinking,omitempty"`
	PartialJSON string `json:"partial_json,omitempty"`
	StopReason  string `json:"stop_reason,omitempty"`
}

// ContentBlock represents an Anthropic message content block.
type ContentBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Text      string          `json:"text,omitempty"`
	Thinking  string          `json:"thinking,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   json.RawMessage `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
}

// Usage captures token counts reported by Claude API / CLI messages.
type Usage struct {
	InputTokens              *int64 `json:"input_tokens,omitempty"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens,omitempty"`
	CacheReadInputTokens     *int64 `json:"cache_read_input_tokens,omitempty"`
	OutputTokens             *int64 `json:"output_tokens,omitempty"`
}

// TotalInputTokens sums uncached, cache-creation, and cache-read input tokens.
func (u Usage) TotalInputTokens() int64 {
	var total int64
	if u.InputTokens != nil && *u.InputTokens > 0 {
		total += *u.InputTokens
	}
	if u.CacheCreationInputTokens != nil && *u.CacheCreationInputTokens > 0 {
		total += *u.CacheCreationInputTokens
	}
	if u.CacheReadInputTokens != nil && *u.CacheReadInputTokens > 0 {
		total += *u.CacheReadInputTokens
	}
	return total
}

// CachedInputTokens returns cache_read_input_tokens (clamped >= 0).
func (u Usage) CachedInputTokens() int64 {
	if u.CacheReadInputTokens != nil && *u.CacheReadInputTokens > 0 {
		return *u.CacheReadInputTokens
	}
	return 0
}

// OutputTokenCount returns output_tokens (clamped >= 0).
func (u Usage) OutputTokenCount() int64 {
	if u.OutputTokens != nil && *u.OutputTokens > 0 {
		return *u.OutputTokens
	}
	return 0
}

// MergeStreamUsage merges a cumulative message_delta Usage into message_start Usage.
// Absent/null fields retain previous values; explicit non-nil values replace them.
func MergeStreamUsage(current, delta Usage) Usage {
	out := current
	if delta.InputTokens != nil {
		v := *delta.InputTokens
		out.InputTokens = &v
	}
	if delta.CacheCreationInputTokens != nil {
		v := *delta.CacheCreationInputTokens
		out.CacheCreationInputTokens = &v
	}
	if delta.CacheReadInputTokens != nil {
		v := *delta.CacheReadInputTokens
		out.CacheReadInputTokens = &v
	}
	if delta.OutputTokens != nil {
		v := *delta.OutputTokens
		out.OutputTokens = &v
	}
	return out
}

// AssistantMessagePayload is the nested Anthropic message object on assistant frames.
type AssistantMessagePayload struct {
	ID         string         `json:"id,omitempty"`
	Role       string         `json:"role,omitempty"`
	Model      string         `json:"model,omitempty"`
	Content    []ContentBlock `json:"content,omitempty"`
	StopReason string         `json:"stop_reason,omitempty"`
	Usage      *Usage         `json:"usage,omitempty"`
}

// APIErrorParams carries undeclared rate-limit metadata repeated on blocked assistant responses.
type APIErrorParams struct {
	RateLimitInfo *RateLimitInfo `json:"rate_limit_info,omitempty"`
}

// AssistantMessage is emitted as {"type":"assistant",...}.
type AssistantMessage struct {
	Type            string                  `json:"type"`
	UUID            string                  `json:"uuid,omitempty"`
	SessionID       string                  `json:"session_id,omitempty"`
	ParentToolUseID *string                 `json:"parent_tool_use_id,omitempty"`
	Error           string                  `json:"error,omitempty"`
	Message         AssistantMessagePayload `json:"message"`
	APIErrorParams  *APIErrorParams         `json:"api_error_params,omitempty"`
}

// UserMessagePayload is the nested message object on user frames (tool results).
type UserMessagePayload struct {
	Role    string          `json:"role,omitempty"`
	Content json.RawMessage `json:"content,omitempty"`
}

// UserMessage is emitted as {"type":"user",...}, typically carrying tool_result blocks.
type UserMessage struct {
	Type            string             `json:"type"`
	UUID            string             `json:"uuid,omitempty"`
	SessionID       string             `json:"session_id,omitempty"`
	ParentToolUseID *string            `json:"parent_tool_use_id,omitempty"`
	Message         UserMessagePayload `json:"message"`
	ToolUseResult   json.RawMessage    `json:"tool_use_result,omitempty"`
}

type fileEditResult struct {
	Type            string `json:"type"`
	FilePath        string `json:"filePath"`
	Content         string `json:"content"`
	StructuredPatch []struct {
		OldStart int      `json:"oldStart"`
		OldLines int      `json:"oldLines"`
		NewStart int      `json:"newStart"`
		NewLines int      `json:"newLines"`
		Lines    []string `json:"lines"`
	} `json:"structuredPatch"`
}

// FilePatch returns the unified diff of a file edit result, or "" for any other tool result.
func (u *UserMessage) FilePatch() string {
	var res fileEditResult
	if json.Unmarshal(u.ToolUseResult, &res) != nil || res.FilePath == "" {
		return ""
	}
	if res.Type == "create" {
		return udiff.Unified("/dev/null", res.FilePath, "", res.Content)
	}
	if len(res.StructuredPatch) == 0 {
		return ""
	}
	var patch strings.Builder
	fmt.Fprintf(&patch, "--- %s\n+++ %s\n", res.FilePath, res.FilePath)
	for _, h := range res.StructuredPatch {
		fmt.Fprintf(&patch, "@@ -%d,%d +%d,%d @@\n%s\n", h.OldStart, h.OldLines, h.NewStart, h.NewLines, strings.Join(h.Lines, "\n"))
	}
	return patch.String()
}

// ContentBlocks decodes UserMessage.Message.Content if it is a JSON array of ContentBlocks.
func (u *UserMessage) ContentBlocks() []ContentBlock {
	if u == nil || len(u.Message.Content) == 0 {
		return nil
	}
	trimmed := strings.TrimSpace(string(u.Message.Content))
	if !strings.HasPrefix(trimmed, "[") {
		return nil
	}
	var blocks []ContentBlock
	if err := json.Unmarshal(u.Message.Content, &blocks); err != nil {
		return nil
	}
	return blocks
}

// ResultMessage is emitted at turn completion as {"type":"result",...}.
type ResultMessage struct {
	Type           string   `json:"type"`
	Subtype        string   `json:"subtype"`
	UUID           string   `json:"uuid,omitempty"`
	SessionID      string   `json:"session_id,omitempty"`
	IsError        bool     `json:"is_error"`
	Result         string   `json:"result,omitempty"`
	Errors         []string `json:"errors,omitempty"`
	DurationMS     int64    `json:"duration_ms,omitempty"`
	NumTurns       int      `json:"num_turns,omitempty"`
	TotalCostUSD   float64  `json:"total_cost_usd,omitempty"`
	Usage          *Usage   `json:"usage,omitempty"`
	TerminalReason string   `json:"terminal_reason,omitempty"`
	APIErrorStatus *int     `json:"api_error_status,omitempty"`

	Origin *ResultOrigin `json:"origin,omitempty"`
}

// RateLimitInfo describes a Claude rate-limit window or rejection.
type RateLimitInfo struct {
	Status        string   `json:"status,omitempty"`
	RateLimitType string   `json:"rateLimitType,omitempty"`
	Utilization   *float64 `json:"utilization,omitempty"`
	ResetsAt      *float64 `json:"resetsAt,omitempty"`
	OverageStatus string   `json:"overageStatus,omitempty"`
}

// RateLimitEventMessage is emitted as {"type":"rate_limit_event",...}.
type RateLimitEventMessage struct {
	Type          string        `json:"type"`
	SessionID     string        `json:"session_id,omitempty"`
	RateLimitInfo RateLimitInfo `json:"rate_limit_info"`
}

type ControlRequestBody struct {
	Subtype               string          `json:"subtype"`
	ToolName              string          `json:"tool_name,omitempty"`
	Input                 json.RawMessage `json:"input,omitempty"`
	PermissionSuggestions json.RawMessage `json:"permission_suggestions,omitempty"`
	BlockedPath           string          `json:"blocked_path,omitempty"`
	DecisionReason        string          `json:"decision_reason,omitempty"`
	MatchedAskRule        json.RawMessage `json:"matched_ask_rule,omitempty"`
	ToolUseID             string          `json:"tool_use_id,omitempty"`
	AgentID               string          `json:"agent_id,omitempty"`
	MessageUUID           string          `json:"message_uuid,omitempty"`
	Title                 string          `json:"title,omitempty"`
	Description           string          `json:"description,omitempty"`
	Mode                  string          `json:"mode,omitempty"`
	Model                 string          `json:"model,omitempty"`
	Settings              map[string]any  `json:"settings,omitempty"`
	Servers               map[string]any  `json:"servers,omitempty"`
	MCPServerName         string          `json:"mcp_server_name,omitempty"`
	Message               string          `json:"message,omitempty"`
	URL                   string          `json:"url,omitempty"`
	ElicitationID         string          `json:"elicitation_id,omitempty"`
	RequestedSchema       json.RawMessage `json:"requested_schema,omitempty"`
}

// ControlRequestMessage is sent in either direction as {"type":"control_request",...}.
type ControlRequestMessage struct {
	Type      string             `json:"type"`
	RequestID string             `json:"request_id"`
	Request   ControlRequestBody `json:"request"`
}

// ControlResponseBody is the inner "response" object inside a control_response frame.
type ControlResponseBody struct {
	Subtype   string          `json:"subtype"` // "success" or "error"
	RequestID string          `json:"request_id"`
	Response  json.RawMessage `json:"response,omitempty"`
	Error     string          `json:"error,omitempty"`
}

// ControlResponseMessage is sent in either direction as {"type":"control_response",...}.
type ControlResponseMessage struct {
	Type     string              `json:"type"`
	Response ControlResponseBody `json:"response"`
}

type PermissionResult struct {
	Behavior               string          `json:"behavior"`
	UpdatedInput           json.RawMessage `json:"updatedInput,omitempty"`
	UpdatedPermissions     json.RawMessage `json:"updatedPermissions,omitempty"`
	DecisionClassification string          `json:"decisionClassification,omitempty"`
	Message                string          `json:"message,omitempty"`
	Interrupt              bool            `json:"interrupt,omitempty"`
	ToolUseID              string          `json:"toolUseID,omitempty"`
}

type ElicitationResult struct {
	Action  string          `json:"action"`
	Content json.RawMessage `json:"content,omitempty"`
}

// AskUserQuestionInput decodes the tool input of Claude's AskUserQuestion tool.
type AskUserQuestionInput struct {
	Questions []AskUserQuestionItem `json:"questions"`
}

// AskUserQuestionItem represents one structured question from AskUserQuestion.
type AskUserQuestionItem struct {
	Header      string                  `json:"header,omitempty"`
	Question    string                  `json:"question"`
	MultiSelect bool                    `json:"multiSelect,omitempty"`
	Options     []AskUserQuestionOption `json:"options,omitempty"`
}

// AskUserQuestionOption represents a selectable option in AskUserQuestion.
type AskUserQuestionOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type OutgoingUserMessage struct {
	Type            string              `json:"type"`
	UUID            string              `json:"uuid,omitempty"`
	SessionID       string              `json:"session_id,omitempty"`
	ParentToolUseID *string             `json:"parent_tool_use_id"`
	Priority        string              `json:"priority,omitempty"`
	Message         OutgoingMessageBody `json:"message"`
}

type OutgoingMessageBody struct {
	Role    string
	Context []string
	Images  []ImageSource
	Text    string
}

type ImageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

type outgoingBlock struct {
	Type   string       `json:"type"`
	Text   string       `json:"text,omitempty"`
	Source *ImageSource `json:"source,omitempty"`
}

func (b OutgoingMessageBody) MarshalJSON() ([]byte, error) {
	if len(b.Context) == 0 && len(b.Images) == 0 {
		return json.Marshal(struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		}{b.Role, b.Text})
	}
	blocks := make([]outgoingBlock, 0, len(b.Context)+len(b.Images)+1)
	for _, text := range b.Context {
		blocks = append(blocks, outgoingBlock{Type: "text", Text: text})
	}
	for _, image := range b.Images {
		blocks = append(blocks, outgoingBlock{Type: "image", Source: &image})
	}
	if b.Text != "" {
		blocks = append(blocks, outgoingBlock{Type: "text", Text: b.Text})
	}
	return json.Marshal(struct {
		Role    string          `json:"role"`
		Content []outgoingBlock `json:"content"`
	}{b.Role, blocks})
}

func NewUserPromptFrame(sessionID, commandID string, body OutgoingMessageBody) OutgoingUserMessage {
	return OutgoingUserMessage{
		Type:            "user",
		UUID:            commandID,
		SessionID:       sessionID,
		ParentToolUseID: nil,
		Message:         body,
	}
}

func NewSteerUserPromptFrame(sessionID, commandID string, body OutgoingMessageBody) OutgoingUserMessage {
	return OutgoingUserMessage{
		Type:            "user",
		UUID:            commandID,
		SessionID:       sessionID,
		ParentToolUseID: nil,
		Priority:        "next",
		Message:         body,
	}
}

// NewControlRequestFrame constructs an outgoing client->CLI control_request frame.
func NewControlRequestFrame(requestID string, body ControlRequestBody) ControlRequestMessage {
	return ControlRequestMessage{
		Type:      "control_request",
		RequestID: requestID,
		Request:   body,
	}
}

// NewControlSuccessResponse constructs a client->CLI control_response with subtype "success".
func NewControlSuccessResponse(requestID string, payload any) (ControlResponseMessage, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return ControlResponseMessage{}, fmt.Errorf("marshal control response payload: %w", err)
	}
	return ControlResponseMessage{
		Type: "control_response",
		Response: ControlResponseBody{
			Subtype:   "success",
			RequestID: requestID,
			Response:  raw,
		},
	}, nil
}

// NewControlErrorResponse constructs a client->CLI control_response with subtype "error".
func NewControlErrorResponse(requestID, errMsg string) ControlResponseMessage {
	return ControlResponseMessage{
		Type: "control_response",
		Response: ControlResponseBody{
			Subtype:   "error",
			RequestID: requestID,
			Error:     errMsg,
		},
	}
}

// ParseFrame decodes one NDJSON line from Claude CLI stdout into a typed Frame.
func ParseFrame(line []byte) (*Frame, error) {
	var frame Frame
	if err := json.Unmarshal(line, &frame); err != nil {
		return nil, fmt.Errorf("decode claude frame: %w", err)
	}
	rawCopy := make([]byte, len(line))
	copy(rawCopy, line)
	frame.Raw = rawCopy

	switch frame.Type {
	case "system":
		switch frame.Subtype {
		case "init":
			var msg SystemInitMessage
			if err := json.Unmarshal(line, &msg); err != nil {
				return nil, fmt.Errorf("decode system init: %w", err)
			}
			frame.SystemInit = &msg
		case "status":
			var msg SystemStatusMessage
			if err := json.Unmarshal(line, &msg); err != nil {
				return nil, fmt.Errorf("decode system status: %w", err)
			}
			frame.SystemStatus = &msg
		case "task_started", "task_progress", "task_updated", "task_notification":
			var msg TaskMessage
			if err := json.Unmarshal(line, &msg); err != nil {
				return nil, fmt.Errorf("decode system %s: %w", frame.Subtype, err)
			}
			frame.Task = &msg
		case "background_tasks_changed":
			var msg BackgroundTasksMessage
			if err := json.Unmarshal(line, &msg); err != nil {
				return nil, fmt.Errorf("decode system %s: %w", frame.Subtype, err)
			}
			frame.Background = &msg
		}
	case "command_lifecycle":
		var msg CommandLifecycle
		if err := json.Unmarshal(line, &msg); err != nil {
			return nil, fmt.Errorf("decode command_lifecycle: %w", err)
		}
		frame.Command = &msg
	case "stream_event":
		var msg StreamEventMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			return nil, fmt.Errorf("decode stream_event: %w", err)
		}
		frame.StreamEvent = &msg
	case "assistant":
		var msg AssistantMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			return nil, fmt.Errorf("decode assistant: %w", err)
		}
		frame.Assistant = &msg
	case "user":
		var msg UserMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			return nil, fmt.Errorf("decode user: %w", err)
		}
		frame.User = &msg
	case "result":
		var msg ResultMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			return nil, fmt.Errorf("decode result: %w", err)
		}
		frame.Result = &msg
	case "rate_limit_event":
		var msg RateLimitEventMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			return nil, fmt.Errorf("decode rate_limit_event: %w", err)
		}
		frame.RateLimitEvent = &msg
	case "control_request":
		var msg ControlRequestMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			return nil, fmt.Errorf("decode control_request: %w", err)
		}
		frame.ControlRequest = &msg
	case "control_response":
		var msg ControlResponseMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			return nil, fmt.Errorf("decode control_response: %w", err)
		}
		frame.ControlResponse = &msg
	}

	return &frame, nil
}

// FailureClassification represents a normalized provider failure derived from Claude frames.
type FailureClassification struct {
	Class     string // "usage_limit", "provider_error", "transport_error"
	Code      string
	Message   string
	Retryable bool
	ResetAt   *time.Time
}

var gatewayResetAfterPattern = regexp.MustCompile(`\(reset after (?:(\d+)h ?)?(?:(\d+)m ?)?(?:(\d+)s)?\)`)
var gateway503RateLimitPattern = regexp.MustCompile(`^API Error: 503 \[[^\]\r\n]+\] \[429\]: \{"type":"error","error":\{"type":"rate_limit_error",[^\r\n]*\} \(reset after (?:(\d+)h ?)?(?:(\d+)m ?)?(?:(\d+)s)?\)`)

// ParseResetAfter extracts a "(reset after 1h 2m 3s)" duration relative to now.
func ParseResetAfter(text string, now time.Time) *time.Time {
	m := gatewayResetAfterPattern.FindStringSubmatch(text)
	if len(m) == 0 {
		return nil
	}
	var secs int64
	if m[1] != "" {
		if v, err := strconv.ParseInt(m[1], 10, 64); err == nil {
			secs += v * 3600
		}
	}
	if m[2] != "" {
		if v, err := strconv.ParseInt(m[2], 10, 64); err == nil {
			secs += v * 60
		}
	}
	if m[3] != "" {
		if v, err := strconv.ParseInt(m[3], 10, 64); err == nil {
			secs += v
		}
	}
	if secs <= 0 {
		return nil
	}
	t := now.UTC().Add(time.Duration(secs) * time.Second)
	return &t
}

// ResetTimeFromEpochSeconds converts a positive Unix epoch seconds float to *time.Time.
func ResetTimeFromEpochSeconds(resetsAt *float64) *time.Time {
	if resetsAt == nil || *resetsAt <= 0 {
		return nil
	}
	sec := int64(*resetsAt)
	nsec := int64((*resetsAt - float64(sec)) * 1e9)
	t := time.Unix(sec, nsec).UTC()
	return &t
}

// ClassifyResultFailure converts a Claude ResultMessage into a FailureClassification if it failed.
// Returns nil when the result represents a normal success.
func ClassifyResultFailure(msg *ResultMessage, receivedAt time.Time, rateLimitResetAt *time.Time, usageLimited bool) *FailureClassification {
	if msg == nil {
		return nil
	}

	// Gateway 503 wrapping 429 rate_limit_error.
	if msg.Subtype == "success" && msg.IsError && msg.TerminalReason == "api_error" &&
		msg.APIErrorStatus != nil && *msg.APIErrorStatus == 503 &&
		gateway503RateLimitPattern.MatchString(msg.Result) {
		resetAt := ParseResetAfter(msg.Result, receivedAt)
		if resetAt == nil {
			resetAt = rateLimitResetAt
		}
		return &FailureClassification{
			Class:     "usage_limit",
			Code:      "api_error_429",
			Message:   "Claude API rate limit reached. Try again later.",
			Retryable: true,
			ResetAt:   resetAt,
		}
	}

	is429 := msg.APIErrorStatus != nil && *msg.APIErrorStatus == 429
	is529 := msg.APIErrorStatus != nil && *msg.APIErrorStatus == 529
	textLower := strings.ToLower(msg.Result + " " + strings.Join(msg.Errors, " "))
	looksLikeUsageLimit := usageLimited || is429 ||
		strings.Contains(textLower, "rate limit") ||
		strings.Contains(textLower, "rate_limit") ||
		strings.Contains(textLower, "usage limit") ||
		strings.Contains(textLower, "quota exceeded") ||
		strings.Contains(textLower, "hit your limit")

	if msg.Subtype == "success" && !msg.IsError && !looksLikeUsageLimit {
		return nil
	}

	class := "provider_error"
	if looksLikeUsageLimit {
		class = "usage_limit"
	}

	code := msg.Subtype
	if msg.APIErrorStatus != nil {
		code = fmt.Sprintf("api_error_%d", *msg.APIErrorStatus)
	} else if msg.TerminalReason != "" {
		code = msg.TerminalReason
	}

	if strings.Contains(textLower, "no conversation found with session id") {
		code = provider.FailureNativeThreadUnavailable
	}

	message := strings.TrimSpace(msg.Result)
	if message == "" && len(msg.Errors) > 0 {
		message = strings.TrimSpace(strings.Join(msg.Errors, "\n"))
	}
	if is529 {
		message = "Claude API is overloaded (529). Try again shortly."
	} else if is429 && message == "" {
		message = "Claude API rate limit reached. Try again later."
	}
	if message == "" {
		message = fmt.Sprintf("Claude turn failed (%s).", code)
	}

	resetAt := rateLimitResetAt
	if resetAt == nil && (is429 || looksLikeUsageLimit) {
		resetAt = ParseResetAfter(msg.Result, receivedAt)
	}

	return &FailureClassification{
		Class:     class,
		Code:      code,
		Message:   message,
		Retryable: is429 || is529 || class == "usage_limit",
		ResetAt:   resetAt,
	}
}

// ExtractToolResultText extracts a human-readable string from a tool_result content field.
func ExtractToolResultText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err == nil {
		parts := make([]string, 0, len(blocks))
		for _, b := range blocks {
			if b.Text != "" {
				parts = append(parts, b.Text)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	return string(raw)
}

// ExtractProposedPlanMarkdown reads the plan markdown from an ExitPlanMode tool input.
func ExtractProposedPlanMarkdown(input json.RawMessage) string {
	if len(input) == 0 {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal(input, &obj); err != nil {
		return ""
	}
	for _, key := range []string{"plan", "markdown", "content"} {
		if v, ok := obj[key].(string); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// SummarizeToolRequest builds a concise prompt description for a Claude tool approval.
func SummarizeToolRequest(toolName string, input json.RawMessage) string {
	var obj map[string]any
	if len(input) > 0 {
		_ = json.Unmarshal(input, &obj)
	}
	if cmd, ok := obj["command"].(string); ok && strings.TrimSpace(cmd) != "" {
		return strings.TrimSpace(cmd)
	}
	for _, key := range []string{"file_path", "path", "pattern", "url", "query"} {
		if v, ok := obj[key].(string); ok && strings.TrimSpace(v) != "" {
			return fmt.Sprintf("%s: %s", toolName, strings.TrimSpace(v))
		}
	}
	return fmt.Sprintf("Run tool %s", toolName)
}
