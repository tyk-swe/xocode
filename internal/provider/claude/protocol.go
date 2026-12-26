package claude

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aymanbagabas/go-udiff"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type LaunchOptions struct {
	Binary             string
	ExtraArgs          []string
	CWD                string
	AdditionalDirs     []string
	Env                []string
	ExactEnv           bool
	Model              string
	Effort             string
	Settings           map[string]any
	PermissionMode     string
	ResumeSessionID    string
	ForkSession        bool
	IncludePartials    bool
	ToolConfig         string
	AppendSystemPrompt string
	DisallowedTools    []string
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

func BuildCLIArgs(opts LaunchOptions) []string {
	args := make([]string, 0, 16+len(opts.ExtraArgs))
	args = append(args, opts.ExtraArgs...)
	args = append(args,
		"--print",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		"--permission-prompt-tool", "stdio",
	)
	if opts.IncludePartials {
		args = append(args, "--include-partial-messages")
	}
	if model := provider.NormalizeModelSlug(opts.Model); model != "" {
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
	if opts.AppendSystemPrompt != "" {
		args = append(args, "--append-system-prompt", opts.AppendSystemPrompt)
	}
	for _, disallowed := range opts.DisallowedTools {
		args = append(args, "--disallowedTools", disallowed)
	}
	for _, dir := range opts.AdditionalDirs {
		if trimmed := strings.TrimSpace(dir); trimmed != "" {
			args = append(args, "--add-dir", trimmed)
		}
	}
	if mode := strings.TrimSpace(opts.PermissionMode); mode != "" {
		args = append(args, "--permission-mode", mode)
		if mode == "bypassPermissions" {
			args = append(args, "--dangerously-skip-permissions")
		}
	}
	if resume := strings.TrimSpace(opts.ResumeSessionID); resume != "" {
		args = append(args, "--resume", resume)
		if opts.ForkSession {
			args = append(args, "--fork-session")
		}
	}
	return args
}

type Frame struct {
	Type            string  `json:"type"`
	Subtype         string  `json:"subtype,omitempty"`
	UUID            string  `json:"uuid,omitempty"`
	SessionID       string  `json:"session_id,omitempty"`
	ParentToolUseID *string `json:"parent_tool_use_id,omitempty"`
	RequestID       string  `json:"request_id,omitempty"`

	SystemInit      *SystemInitMessage      `json:"-"`
	SystemStatus    *SystemStatusMessage    `json:"-"`
	CompactBoundary bool                    `json:"-"`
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

type SystemStatusMessage struct {
	Type           string  `json:"type"`
	Subtype        string  `json:"subtype"`
	SessionID      string  `json:"session_id,omitempty"`
	Status         *string `json:"status,omitempty"`
	PermissionMode string  `json:"permissionMode,omitempty"`
}

type StreamEventMessage struct {
	Type            string          `json:"type"`
	UUID            string          `json:"uuid,omitempty"`
	SessionID       string          `json:"session_id,omitempty"`
	ParentToolUseID *string         `json:"parent_tool_use_id,omitempty"`
	Event           StreamEventBody `json:"event"`
}

type StreamEventBody struct {
	Type         string         `json:"type"`
	Index        int            `json:"index,omitempty"`
	Message      *MessageHeader `json:"message,omitempty"`
	ContentBlock *ContentBlock  `json:"content_block,omitempty"`
	Delta        *StreamDelta   `json:"delta,omitempty"`
	Usage        *Usage         `json:"usage,omitempty"`
}

type MessageHeader struct {
	ID    string `json:"id,omitempty"`
	Model string `json:"model,omitempty"`
	Role  string `json:"role,omitempty"`
	Usage *Usage `json:"usage,omitempty"`
}

type StreamDelta struct {
	Type        string `json:"type,omitempty"`
	Text        string `json:"text,omitempty"`
	Thinking    string `json:"thinking,omitempty"`
	PartialJSON string `json:"partial_json,omitempty"`
	StopReason  string `json:"stop_reason,omitempty"`
}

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

type Usage struct {
	InputTokens              *int64         `json:"input_tokens,omitempty"`
	CacheCreationInputTokens *int64         `json:"cache_creation_input_tokens,omitempty"`
	CacheReadInputTokens     *int64         `json:"cache_read_input_tokens,omitempty"`
	CacheCreation            *CacheCreation `json:"cache_creation,omitempty"`
	OutputTokens             *int64         `json:"output_tokens,omitempty"`
}

type CacheCreation struct {
	Ephemeral5mInputTokens *int64 `json:"ephemeral_5m_input_tokens,omitempty"`
	Ephemeral1hInputTokens *int64 `json:"ephemeral_1h_input_tokens,omitempty"`
}

func positiveInt64(p *int64) int64 {
	if p != nil && *p > 0 {
		return *p
	}
	return 0
}

func (u Usage) TotalInputTokens() int64 {
	return positiveInt64(u.InputTokens) + positiveInt64(u.CacheCreationInputTokens) + positiveInt64(u.CacheReadInputTokens)
}

func (u Usage) CachedInputTokens() int64 { return positiveInt64(u.CacheReadInputTokens) }
func (u Usage) OutputTokenCount() int64  { return positiveInt64(u.OutputTokens) }

func (u Usage) PromptCacheTTL() time.Duration {
	switch {
	case u.CacheCreation == nil:
		return 0
	case positiveInt64(u.CacheCreation.Ephemeral5mInputTokens) > 0:
		return 5 * time.Minute
	case positiveInt64(u.CacheCreation.Ephemeral1hInputTokens) > 0:
		return time.Hour
	default:
		return 0
	}
}

func overrideInt64Ptr(dst **int64, src *int64) {
	if src != nil {
		v := *src
		*dst = &v
	}
}

func MergeStreamUsage(current, delta Usage) Usage {
	out := current
	overrideInt64Ptr(&out.InputTokens, delta.InputTokens)
	overrideInt64Ptr(&out.CacheCreationInputTokens, delta.CacheCreationInputTokens)
	overrideInt64Ptr(&out.CacheReadInputTokens, delta.CacheReadInputTokens)
	overrideInt64Ptr(&out.OutputTokens, delta.OutputTokens)
	if delta.CacheCreation != nil {
		out.CacheCreation = delta.CacheCreation
	}
	return out
}

type AssistantMessagePayload struct {
	ID         string         `json:"id,omitempty"`
	Role       string         `json:"role,omitempty"`
	Model      string         `json:"model,omitempty"`
	Content    []ContentBlock `json:"content,omitempty"`
	StopReason string         `json:"stop_reason,omitempty"`
	Usage      *Usage         `json:"usage,omitempty"`
}

type APIErrorParams struct {
	RateLimitInfo *RateLimitInfo `json:"rate_limit_info,omitempty"`
}

type AssistantMessage struct {
	Type            string                  `json:"type"`
	UUID            string                  `json:"uuid,omitempty"`
	SessionID       string                  `json:"session_id,omitempty"`
	ParentToolUseID *string                 `json:"parent_tool_use_id,omitempty"`
	Error           string                  `json:"error,omitempty"`
	Message         AssistantMessagePayload `json:"message"`
	APIErrorParams  *APIErrorParams         `json:"api_error_params,omitempty"`
}

type UserMessagePayload struct {
	Role    string          `json:"role,omitempty"`
	Content json.RawMessage `json:"content,omitempty"`
}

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

func (u *UserMessage) ContentBlocks() []ContentBlock {
	if u == nil || len(u.Message.Content) == 0 || !strings.HasPrefix(strings.TrimSpace(string(u.Message.Content)), "[") {
		return nil
	}
	var blocks []ContentBlock
	if json.Unmarshal(u.Message.Content, &blocks) != nil {
		return nil
	}
	return blocks
}

type ModelUsageEntry struct {
	ContextWindow int64 `json:"contextWindow,omitempty"`
}

type ResultMessage struct {
	Type           string                     `json:"type"`
	Subtype        string                     `json:"subtype"`
	UUID           string                     `json:"uuid,omitempty"`
	SessionID      string                     `json:"session_id,omitempty"`
	IsError        bool                       `json:"is_error"`
	Result         string                     `json:"result,omitempty"`
	Errors         []string                   `json:"errors,omitempty"`
	DurationMS     int64                      `json:"duration_ms,omitempty"`
	NumTurns       int                        `json:"num_turns,omitempty"`
	TotalCostUSD   float64                    `json:"total_cost_usd,omitempty"`
	Usage          *Usage                     `json:"usage,omitempty"`
	ModelUsage     map[string]ModelUsageEntry `json:"modelUsage,omitempty"`
	TerminalReason string                     `json:"terminal_reason,omitempty"`
	APIErrorStatus *int                       `json:"api_error_status,omitempty"`
	Origin         *ResultOrigin              `json:"origin,omitempty"`
}

type RateLimitInfo struct {
	Status        string   `json:"status,omitempty"`
	RateLimitType string   `json:"rateLimitType,omitempty"`
	Utilization   *float64 `json:"utilization,omitempty"`
	ResetsAt      *float64 `json:"resetsAt,omitempty"`
	OverageStatus string   `json:"overageStatus,omitempty"`
}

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
	ToolUseID             string          `json:"tool_use_id,omitempty"`
	AgentID               string          `json:"agent_id,omitempty"`
	MessageUUID           string          `json:"message_uuid,omitempty"`
	Title                 string          `json:"title,omitempty"`
	Description           string          `json:"description,omitempty"`
	Mode                  string          `json:"mode,omitempty"`
	Model                 string          `json:"model,omitempty"`
	Settings              map[string]any  `json:"settings,omitempty"`
}

type ControlRequestMessage struct {
	Type      string             `json:"type"`
	RequestID string             `json:"request_id"`
	Request   ControlRequestBody `json:"request"`
}

type ControlResponseBody struct {
	Subtype   string          `json:"subtype"`
	RequestID string          `json:"request_id"`
	Response  json.RawMessage `json:"response,omitempty"`
	Error     string          `json:"error,omitempty"`
}

type ControlResponseMessage struct {
	Type     string              `json:"type"`
	Response ControlResponseBody `json:"response"`
}

type PermissionResult struct {
	Behavior           string          `json:"behavior"`
	UpdatedInput       json.RawMessage `json:"updatedInput,omitempty"`
	UpdatedPermissions json.RawMessage `json:"updatedPermissions,omitempty"`
	Message            string          `json:"message,omitempty"`
	Interrupt          bool            `json:"interrupt,omitempty"`
	ToolUseID          string          `json:"toolUseID,omitempty"`
}

type AskUserQuestionInput struct {
	Questions []AskUserQuestionItem `json:"questions"`
}

type AskUserQuestionItem struct {
	Header      string                  `json:"header,omitempty"`
	Question    string                  `json:"question"`
	MultiSelect bool                    `json:"multiSelect,omitempty"`
	Options     []AskUserQuestionOption `json:"options,omitempty"`
}

type AskUserQuestionOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type OutgoingUserMessage struct {
	Type            string              `json:"type"`
	UUID            string              `json:"uuid,omitempty"`
	SessionID       string              `json:"session_id,omitempty"`
	ParentToolUseID *string             `json:"parent_tool_use_id"`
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
	return OutgoingUserMessage{Type: "user", UUID: commandID, SessionID: sessionID, Message: body}
}

func NewControlRequestFrame(requestID string, body ControlRequestBody) ControlRequestMessage {
	return ControlRequestMessage{Type: "control_request", RequestID: requestID, Request: body}
}

func NewControlSuccessResponse(requestID string, payload any) (ControlResponseMessage, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return ControlResponseMessage{}, fmt.Errorf("marshal control response payload: %w", err)
	}
	return ControlResponseMessage{
		Type:     "control_response",
		Response: ControlResponseBody{Subtype: "success", RequestID: requestID, Response: raw},
	}, nil
}

func NewControlErrorResponse(requestID, errMsg string) ControlResponseMessage {
	return ControlResponseMessage{
		Type:     "control_response",
		Response: ControlResponseBody{Subtype: "error", RequestID: requestID, Error: errMsg},
	}
}

func decodeFrameInto[T any](line []byte, dst **T, label string) error {
	var msg T
	if err := json.Unmarshal(line, &msg); err != nil {
		return fmt.Errorf("decode %s: %w", label, err)
	}
	*dst = &msg
	return nil
}

func ParseFrame(line []byte) (*Frame, error) {
	var frame Frame
	if err := json.Unmarshal(line, &frame); err != nil {
		return nil, fmt.Errorf("decode claude frame: %w", err)
	}

	var err error
	switch frame.Type {
	case "system":
		switch frame.Subtype {
		case "init":
			err = decodeFrameInto(line, &frame.SystemInit, "system init")
		case "status":
			err = decodeFrameInto(line, &frame.SystemStatus, "system status")
		case "compact_boundary":
			frame.CompactBoundary = true
		case "task_started", "task_progress", "task_updated", "task_notification":
			err = decodeFrameInto(line, &frame.Task, "system "+frame.Subtype)
		case "background_tasks_changed":
			err = decodeFrameInto(line, &frame.Background, "system "+frame.Subtype)
		}
	case "command_lifecycle":
		err = decodeFrameInto(line, &frame.Command, "command_lifecycle")
	case "stream_event":
		err = decodeFrameInto(line, &frame.StreamEvent, "stream_event")
	case "assistant":
		err = decodeFrameInto(line, &frame.Assistant, "assistant")
	case "user":
		err = decodeFrameInto(line, &frame.User, "user")
	case "result":
		err = decodeFrameInto(line, &frame.Result, "result")
	case "rate_limit_event":
		err = decodeFrameInto(line, &frame.RateLimitEvent, "rate_limit_event")
	case "control_request":
		err = decodeFrameInto(line, &frame.ControlRequest, "control_request")
	case "control_response":
		err = decodeFrameInto(line, &frame.ControlResponse, "control_response")
	}
	if err != nil {
		return nil, err
	}
	return &frame, nil
}

type FailureClassification struct {
	Class     string
	Code      string
	Message   string
	Retryable bool
	ResetAt   *time.Time
}

var gatewayResetAfterPattern = regexp.MustCompile(`\(reset after (?:(\d+)h ?)?(?:(\d+)m ?)?(?:(\d+)s)?\)`)
var gateway503RateLimitPattern = regexp.MustCompile(`^API Error: 503 \[[^\]\r\n]+\] \[429\]: \{"type":"error","error":\{"type":"rate_limit_error",[^\r\n]*\} \(reset after (?:(\d+)h ?)?(?:(\d+)m ?)?(?:(\d+)s)?\)`)

func ParseResetAfter(text string, now time.Time) *time.Time {
	m := gatewayResetAfterPattern.FindStringSubmatch(text)
	if len(m) == 0 {
		return nil
	}
	multipliers := [3]int64{3600, 60, 1}
	var secs int64
	for i, mult := range multipliers {
		if m[i+1] == "" {
			continue
		}
		if v, err := strconv.ParseInt(m[i+1], 10, 64); err == nil {
			secs += v * mult
		}
	}
	if secs <= 0 {
		return nil
	}
	t := now.UTC().Add(time.Duration(secs) * time.Second)
	return &t
}

func ResetTimeFromEpochSeconds(resetsAt *float64) *time.Time {
	if resetsAt == nil || *resetsAt <= 0 {
		return nil
	}
	sec := int64(*resetsAt)
	nsec := int64((*resetsAt - float64(sec)) * 1e9)
	t := time.Unix(sec, nsec).UTC()
	return &t
}

func ClassifyResultFailure(msg *ResultMessage, receivedAt time.Time, rateLimitResetAt *time.Time, usageLimited bool) *FailureClassification {
	if msg == nil || msg.Subtype == "success" && !msg.IsError {
		return nil
	}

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

	status := 0
	if msg.APIErrorStatus != nil {
		status = *msg.APIErrorStatus
	}
	textLower := strings.ToLower(msg.Result + " " + strings.Join(msg.Errors, " "))
	looksLikeAuthError := status == 401 ||
		provider.ContainsAny(textLower, "authentication_error", "invalid api key", "not logged in", "please run /login", "claude login", "unauthorized")
	looksLikeUsageLimit := usageLimited || status == 429 ||
		provider.ContainsAny(textLower, "rate limit", "rate_limit", "usage limit", "quota exceeded", "hit your limit")

	class := string(domain.FailureClassProviderError)
	if looksLikeAuthError {
		class = string(domain.FailureClassPermissionError)
	} else if looksLikeUsageLimit {
		class = string(domain.FailureClassUsageLimit)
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
	switch {
	case looksLikeAuthError:
		if message == "" {
			message = "Claude authentication failed. Run `claude login` or set ANTHROPIC_API_KEY."
		} else if !provider.ContainsAny(textLower, "claude login", "anthropic_api_key") {
			message += " (run `claude login` or check ANTHROPIC_API_KEY)"
		}
	case status == 529:
		message = "Claude API is overloaded (529). Try again shortly."
	case status == 429 && message == "":
		message = "Claude API rate limit reached. Try again later."
	}
	if message == "" {
		message = fmt.Sprintf("Claude turn failed (%s).", code)
	}

	resetAt := rateLimitResetAt
	if resetAt == nil && (status == 429 || looksLikeUsageLimit) {
		resetAt = ParseResetAfter(msg.Result, receivedAt)
	}

	return &FailureClassification{
		Class:     class,
		Code:      code,
		Message:   message,
		Retryable: !looksLikeAuthError && (status == 429 || status == 529 || class == string(domain.FailureClassUsageLimit)),
		ResetAt:   resetAt,
	}
}

func ExtractToolResultText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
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

func ExtractProposedPlanMarkdown(input json.RawMessage) string {
	var obj map[string]any
	if len(input) == 0 || json.Unmarshal(input, &obj) != nil {
		return ""
	}
	for _, key := range []string{"plan", "markdown", "content"} {
		if v, ok := obj[key].(string); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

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
