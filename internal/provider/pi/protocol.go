package pi

import "encoding/json"

// rpcCommand is a command sent to `pi --mode rpc` on stdin.
type rpcCommand struct {
	ID          string          `json:"id,omitempty"`
	Type        string          `json:"type"`
	Message     string          `json:"message,omitempty"`
	Images      []rpcImageInput `json:"images,omitempty"`
	Provider    string          `json:"provider,omitempty"`
	ModelID     string          `json:"modelId,omitempty"`
	Model       string          `json:"model,omitempty"`
	SessionPath string          `json:"sessionPath,omitempty"`
	EntryID     string          `json:"entryId,omitempty"`
}

type rpcImageInput struct {
	Type     string `json:"type"`
	Data     string `json:"data"`
	MimeType string `json:"mimeType"`
}

// rpcUIResponse is sent back to `pi --mode rpc` in reply to an extension_ui_request.
type rpcUIResponse struct {
	Type      string            `json:"type"`
	ID        string            `json:"id"`
	Confirmed *bool             `json:"confirmed,omitempty"`
	Value     string            `json:"value,omitempty"`
	Values    map[string]string `json:"values,omitempty"`
	Cancelled bool              `json:"cancelled,omitempty"`
}

// rpcEnvelope is any NDJSON frame received from `pi --mode rpc` on stdout.
type rpcEnvelope struct {
	Type    string          `json:"type"`
	ID      string          `json:"id,omitempty"`
	Command string          `json:"command,omitempty"`
	Success bool            `json:"success,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
	Error   string          `json:"error,omitempty"`

	// Message / assistant streaming fields
	Message               *rpcMessage               `json:"message,omitempty"`
	AssistantMessageEvent *rpcAssistantMessageEvent `json:"assistantMessageEvent,omitempty"`

	// Tool execution fields
	ToolCallID    string          `json:"toolCallId,omitempty"`
	ToolName      string          `json:"toolName,omitempty"`
	Args          json.RawMessage `json:"args,omitempty"`
	PartialResult *rpcToolResult  `json:"partialResult,omitempty"`
	Result        *rpcToolResult  `json:"result,omitempty"`
	IsError       bool            `json:"isError,omitempty"`

	// Turn / entry metadata
	EntryID string `json:"entryId,omitempty"`

	// Extension UI request fields (approvals and structured questions)
	Method      string          `json:"method,omitempty"`
	Title       string          `json:"title,omitempty"`
	Prompt      string          `json:"prompt,omitempty"`
	Body        string          `json:"body,omitempty"`
	Kind        string          `json:"kind,omitempty"`
	Placeholder string          `json:"placeholder,omitempty"`
	Options     []string        `json:"options,omitempty"`
	Questions   []rpcUIQuestion `json:"questions,omitempty"`
	RawMessage  json.RawMessage `json:"-"`
}

type rpcUIQuestion struct {
	ID          string            `json:"id"`
	Header      string            `json:"header,omitempty"`
	Question    string            `json:"question"`
	Placeholder string            `json:"placeholder,omitempty"`
	MultiSelect bool              `json:"multiSelect,omitempty"`
	Options     []rpcUIQuestionOp `json:"options,omitempty"`
}

type rpcUIQuestionOp struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type rpcMessage struct {
	ID           string            `json:"id,omitempty"`
	EntryID      string            `json:"entryId,omitempty"`
	Role         string            `json:"role,omitempty"`
	Text         string            `json:"text,omitempty"`
	Content      []rpcContentBlock `json:"content,omitempty"`
	StopReason   string            `json:"stopReason,omitempty"`
	ErrorMessage string            `json:"errorMessage,omitempty"`
	Usage        *rpcUsage         `json:"usage,omitempty"`
}

type rpcContentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Thinking string `json:"thinking,omitempty"`
}

type rpcUsage struct {
	Input       int64 `json:"input,omitempty"`
	Output      int64 `json:"output,omitempty"`
	CacheRead   int64 `json:"cacheRead,omitempty"`
	CacheWrite  int64 `json:"cacheWrite,omitempty"`
	TotalTokens int64 `json:"totalTokens,omitempty"`
}

type rpcAssistantMessageEvent struct {
	Type    string `json:"type"`
	Delta   string `json:"delta,omitempty"`
	Content string `json:"content,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Error   *struct {
		ErrorMessage string `json:"errorMessage,omitempty"`
		Message      string `json:"message,omitempty"`
	} `json:"error,omitempty"`
}

type rpcToolResult struct {
	Content []rpcContentBlock `json:"content,omitempty"`
	Text    string            `json:"text,omitempty"`
}

type rpcStateData struct {
	SessionID   string       `json:"sessionId,omitempty"`
	SessionFile string       `json:"sessionFile,omitempty"`
	IsStreaming bool         `json:"isStreaming,omitempty"`
	Model       *rpcModelRef `json:"model,omitempty"`
}

type rpcModelRef struct {
	ID            string `json:"id,omitempty"`
	Name          string `json:"name,omitempty"`
	Provider      string `json:"provider,omitempty"`
	ContextWindow int    `json:"contextWindow,omitempty"`
	Reasoning     bool   `json:"reasoning,omitempty"`
}

type rpcAvailableModelsData struct {
	Models []rpcModelRef `json:"models,omitempty"`
}

type rpcForkMessagesData struct {
	Messages []rpcForkMessage `json:"messages,omitempty"`
}

type rpcForkMessage struct {
	EntryID string `json:"entryId"`
	Text    string `json:"text,omitempty"`
}

type rpcForkResultData struct {
	SessionID   string `json:"sessionId,omitempty"`
	SessionFile string `json:"sessionFile,omitempty"`
	Text        string `json:"text,omitempty"`
	Cancelled   bool   `json:"cancelled,omitempty"`
}

type rpcResponse struct {
	ID      string
	Command string
	Success bool
	Data    json.RawMessage
	Error   string
	Err     error
}
