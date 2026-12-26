package acp

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	MethodInitialize               = "initialize"
	MethodAuthenticate             = "authenticate"
	MethodAuthLogin                = "auth/login"
	MethodAuthLogout               = "auth/logout"
	MethodLogoutV1                 = "logout"
	MethodSessionNew               = "session/new"
	MethodSessionLoad              = "session/load"
	MethodSessionResume            = "session/resume"
	MethodSessionFork              = "session/fork"
	MethodSessionList              = "session/list"
	MethodSessionClose             = "session/close"
	MethodSessionDelete            = "session/delete"
	MethodSessionPrompt            = "session/prompt"
	MethodSessionCancel            = "session/cancel"
	MethodSessionSetMode           = "session/set_mode"
	MethodSessionSetModel          = "session/set_model"
	MethodSessionSetConfigOption   = "session/set_config_option"
	MethodSessionUpdate            = "session/update"
	MethodSessionRequestPermission = "session/request_permission"
	MethodFSReadTextFile           = "fs/read_text_file"
	MethodFSWriteTextFile          = "fs/write_text_file"
	MethodTerminalCreate           = "terminal/create"
	MethodTerminalOutput           = "terminal/output"
	MethodTerminalWaitForExit      = "terminal/wait_for_exit"
	MethodTerminalKill             = "terminal/kill"
	MethodTerminalRelease          = "terminal/release"
)

const (
	ErrCodeParseError       = -32700
	ErrCodeInvalidRequest   = -32600
	ErrCodeMethodNotFound   = -32601
	ErrCodeInvalidParams    = -32602
	ErrCodeInternalError    = -32603
	ErrCodeAuthRequired     = -32000
	ErrCodeResourceNotFound = -32002
)

const (
	JSONRPCVersion    = "2.0"
	ProtocolVersionV1 = 1
	ProtocolVersionV2 = 2
)

type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("acp json-rpc error %d: %s", e.Code, e.Message)
}

func NewRPCError(code int, message string) *RPCError {
	return &RPCError{Code: code, Message: message}
}

type RPCMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

type Implementation struct {
	Name    string  `json:"name"`
	Title   *string `json:"title,omitempty"`
	Version string  `json:"version"`
}

type ClientFSCapabilities struct {
	ReadTextFile  bool `json:"readTextFile,omitempty"`
	WriteTextFile bool `json:"writeTextFile,omitempty"`
}

type ClientCapabilities struct {
	FS       *ClientFSCapabilities `json:"fs,omitempty"`
	Terminal bool                  `json:"terminal,omitempty"`
	Meta     map[string]any        `json:"_meta,omitempty"`
}

type InitializeRequest struct {
	ProtocolVersion    int                 `json:"protocolVersion"`
	ClientCapabilities *ClientCapabilities `json:"clientCapabilities,omitempty"`
	ClientInfo         *Implementation     `json:"clientInfo,omitempty"`
	Meta               map[string]any      `json:"_meta,omitempty"`
}

type PromptCapabilities struct {
	Image           bool           `json:"image,omitempty"`
	Audio           bool           `json:"audio,omitempty"`
	EmbeddedContext bool           `json:"embeddedContext,omitempty"`
	Steer           bool           `json:"steer,omitempty"`
	Meta            map[string]any `json:"_meta,omitempty"`
}

type MCPCapabilities struct {
	Stdio bool           `json:"stdio,omitempty"`
	HTTP  bool           `json:"http,omitempty"`
	SSE   bool           `json:"sse,omitempty"`
	ACP   bool           `json:"acp,omitempty"`
	Meta  map[string]any `json:"_meta,omitempty"`
}

type SessionCapabilities struct {
	List                  map[string]any `json:"list,omitempty"`
	Fork                  map[string]any `json:"fork,omitempty"`
	Resume                map[string]any `json:"resume,omitempty"`
	Close                 map[string]any `json:"close,omitempty"`
	Delete                map[string]any `json:"delete,omitempty"`
	AdditionalDirectories map[string]any `json:"additionalDirectories,omitempty"`
	Steer                 map[string]any `json:"steer,omitempty"`
}

type AgentCapabilities struct {
	LoadSession         bool                 `json:"loadSession,omitempty"`
	PromptCapabilities  *PromptCapabilities  `json:"promptCapabilities,omitempty"`
	MCPCapabilities     *MCPCapabilities     `json:"mcpCapabilities,omitempty"`
	SessionCapabilities *SessionCapabilities `json:"sessionCapabilities,omitempty"`
	Meta                map[string]any       `json:"_meta,omitempty"`
}

type AuthMethod struct {
	ID          string         `json:"id,omitempty"`
	MethodID    string         `json:"methodId,omitempty"`
	Name        string         `json:"name"`
	Description *string        `json:"description,omitempty"`
	Type        string         `json:"type,omitempty"`
	Meta        map[string]any `json:"_meta,omitempty"`
}

func (m AuthMethod) EffectiveID() string {
	return cmp.Or(m.ID, m.MethodID)
}

func (m AuthMethod) ToProviderInfo() provider.AuthMethodInfo {
	info := provider.AuthMethodInfo{
		ID:   m.EffectiveID(),
		Name: cmp.Or(strings.TrimSpace(m.Name), m.EffectiveID()),
		Type: strings.TrimSpace(m.Type),
	}
	if m.Description != nil {
		info.Description = strings.TrimSpace(*m.Description)
	}
	if len(m.Meta) > 0 {
		if envVar, ok := m.Meta["envVar"].(string); ok {
			info.EnvVar = strings.TrimSpace(envVar)
		}
		if termMeta, ok := m.Meta["terminal-auth"].(map[string]any); ok {
			if cmd, ok := termMeta["command"].(string); ok {
				info.Command = strings.TrimSpace(cmd)
			}
			if rawArgs, ok := termMeta["args"].([]any); ok {
				for _, a := range rawArgs {
					if s, ok := a.(string); ok {
						info.Args = append(info.Args, s)
					}
				}
			}
			if info.Type == "" && info.Command != "" {
				info.Type = "terminal"
			}
		}
		if cmd, ok := m.Meta["command"].(string); ok && info.Command == "" {
			info.Command = strings.TrimSpace(cmd)
		}
	}
	return info
}

type AuthenticateRequest struct {
	MethodID string `json:"methodId,omitempty"`
}

type AuthLoginResponse struct {
	URL             string `json:"url,omitempty"`
	DeviceCode      string `json:"deviceCode,omitempty"`
	UserCode        string `json:"userCode,omitempty"`
	VerificationURI string `json:"verificationUri,omitempty"`
	Message         string `json:"message,omitempty"`
}

type InitializeResponse struct {
	ProtocolVersion    int                `json:"protocolVersion"`
	AgentCapabilities  *AgentCapabilities `json:"agentCapabilities,omitempty"`
	AgentInfo          *Implementation    `json:"agentInfo,omitempty"`
	AuthMethods        []AuthMethod       `json:"authMethods,omitempty"`
	Meta               map[string]any     `json:"_meta,omitempty"`
	ProtocolGeneration int                `json:"-"`
}

type v2InitializeResponse struct {
	ProtocolVersion int             `json:"protocolVersion"`
	Info            *Implementation `json:"info,omitempty"`
	AgentInfo       *Implementation `json:"agentInfo,omitempty"`
	Capabilities    *struct {
		Session *struct {
			Prompt *struct {
				Image           json.RawMessage `json:"image,omitempty"`
				Audio           json.RawMessage `json:"audio,omitempty"`
				EmbeddedContext json.RawMessage `json:"embeddedContext,omitempty"`
				Steer           json.RawMessage `json:"steer,omitempty"`
			} `json:"prompt,omitempty"`
			MCP *struct {
				Stdio json.RawMessage `json:"stdio,omitempty"`
				HTTP  json.RawMessage `json:"http,omitempty"`
				ACP   json.RawMessage `json:"acp,omitempty"`
			} `json:"mcp,omitempty"`
			Fork                  json.RawMessage `json:"fork,omitempty"`
			Delete                json.RawMessage `json:"delete,omitempty"`
			AdditionalDirectories json.RawMessage `json:"additionalDirectories,omitempty"`
			Steer                 json.RawMessage `json:"steer,omitempty"`
		} `json:"session,omitempty"`
	} `json:"capabilities,omitempty"`
	AuthMethods []AuthMethod   `json:"authMethods,omitempty"`
	Meta        map[string]any `json:"_meta,omitempty"`
}

func jsonPresent(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) && !bytes.Equal(trimmed, []byte("false"))
}

func ParseInitializeResponse(raw json.RawMessage) (*InitializeResponse, error) {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil, fmt.Errorf("decode initialize response: %w", err)
	}
	_, hasInfo := probe["info"]
	_, hasCapabilities := probe["capabilities"]
	if hasInfo || hasCapabilities {
		var v2 v2InitializeResponse
		if err := json.Unmarshal(raw, &v2); err != nil {
			return nil, fmt.Errorf("decode v2 initialize response: %w", err)
		}
		resp := &InitializeResponse{
			ProtocolVersion:    cmp.Or(v2.ProtocolVersion, ProtocolVersionV2),
			AgentInfo:          cmp.Or(v2.Info, v2.AgentInfo),
			AuthMethods:        v2.AuthMethods,
			Meta:               v2.Meta,
			ProtocolGeneration: 2,
			AgentCapabilities:  &AgentCapabilities{},
		}
		if v2.Capabilities != nil && v2.Capabilities.Session != nil {
			sess := v2.Capabilities.Session
			resp.AgentCapabilities.LoadSession = true
			sc := &SessionCapabilities{List: map[string]any{}, Resume: map[string]any{}, Close: map[string]any{}}
			if jsonPresent(sess.Fork) {
				sc.Fork = map[string]any{}
			}
			if jsonPresent(sess.Delete) {
				sc.Delete = map[string]any{}
			}
			if jsonPresent(sess.AdditionalDirectories) {
				sc.AdditionalDirectories = map[string]any{}
			}
			if jsonPresent(sess.Steer) {
				sc.Steer = map[string]any{}
			}
			resp.AgentCapabilities.SessionCapabilities = sc
			if sess.Prompt != nil {
				resp.AgentCapabilities.PromptCapabilities = &PromptCapabilities{
					Image:           jsonPresent(sess.Prompt.Image),
					Audio:           jsonPresent(sess.Prompt.Audio),
					EmbeddedContext: jsonPresent(sess.Prompt.EmbeddedContext),
					Steer:           jsonPresent(sess.Prompt.Steer),
				}
			}
			if sess.MCP != nil {
				resp.AgentCapabilities.MCPCapabilities = &MCPCapabilities{
					Stdio: jsonPresent(sess.MCP.Stdio),
					HTTP:  jsonPresent(sess.MCP.HTTP),
					ACP:   jsonPresent(sess.MCP.ACP),
				}
			}
		}
		return resp, nil
	}

	var v1 InitializeResponse
	if err := json.Unmarshal(raw, &v1); err != nil {
		return nil, fmt.Errorf("decode v1 initialize response: %w", err)
	}
	if v1.ProtocolVersion >= ProtocolVersionV2 {
		v1.ProtocolGeneration = 2
	} else {
		v1.ProtocolGeneration = 1
	}
	if v1.AgentCapabilities == nil {
		v1.AgentCapabilities = &AgentCapabilities{}
	}
	return &v1, nil
}

type EnvVariable struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type MCPServer struct {
	Type    string         `json:"type,omitempty"`
	Name    string         `json:"name"`
	Command string         `json:"command,omitempty"`
	Args    []string       `json:"args,omitempty"`
	Env     []EnvVariable  `json:"env,omitempty"`
	Headers *[]EnvVariable `json:"headers,omitempty"`
	URL     string         `json:"url,omitempty"`
}

type NewSessionRequest struct {
	Cwd                   string         `json:"cwd"`
	AdditionalDirectories []string       `json:"additionalDirectories,omitempty"`
	MCPServers            []MCPServer    `json:"mcpServers"`
	Meta                  map[string]any `json:"_meta,omitempty"`
}

type SessionMode struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Description *string `json:"description,omitempty"`
}

type SessionModeState struct {
	CurrentModeID  string        `json:"currentModeId"`
	AvailableModes []SessionMode `json:"availableModes"`
}

type ModelInfo struct {
	ModelID     string  `json:"modelId"`
	Name        string  `json:"name"`
	Description *string `json:"description,omitempty"`
}

type SessionModelState struct {
	CurrentModelID  string      `json:"currentModelId"`
	AvailableModels []ModelInfo `json:"availableModels"`
}

type SessionConfigSelectOption struct {
	Value       string  `json:"value"`
	Name        string  `json:"name"`
	Description *string `json:"description,omitempty"`
}

type SessionConfigSelectGroup struct {
	GroupID string                      `json:"groupId"`
	Name    string                      `json:"name"`
	Options []SessionConfigSelectOption `json:"options"`
}

type SessionConfigOption struct {
	ID           string          `json:"id,omitempty"`
	ConfigID     string          `json:"configId,omitempty"`
	Type         string          `json:"type"`
	Name         string          `json:"name"`
	Description  *string         `json:"description,omitempty"`
	Category     string          `json:"category,omitempty"`
	CurrentValue json.RawMessage `json:"currentValue,omitempty"`
	Options      json.RawMessage `json:"options,omitempty"`
	Meta         map[string]any  `json:"_meta,omitempty"`
}

func (o SessionConfigOption) EffectiveID() string { return cmp.Or(o.ID, o.ConfigID) }

func (o SessionConfigOption) CurrentStringValue() string {
	var s string
	if json.Unmarshal(o.CurrentValue, &s) == nil {
		return s
	}
	return ""
}

func (o SessionConfigOption) CurrentBoolValue() (bool, bool) {
	var b bool
	if json.Unmarshal(o.CurrentValue, &b) == nil {
		return b, true
	}
	return false, false
}

func (o SessionConfigOption) SelectChoices() []SessionConfigSelectOption {
	if o.Type != "select" || len(o.Options) == 0 {
		return nil
	}
	var rawEntries []json.RawMessage
	if json.Unmarshal(o.Options, &rawEntries) != nil {
		return nil
	}
	var choices []SessionConfigSelectOption
	for _, entry := range rawEntries {
		var probe map[string]json.RawMessage
		if json.Unmarshal(entry, &probe) != nil {
			continue
		}
		if _, hasValue := probe["value"]; hasValue {
			var opt SessionConfigSelectOption
			if json.Unmarshal(entry, &opt) == nil {
				choices = append(choices, opt)
			}
		} else if _, hasOptions := probe["options"]; hasOptions {
			var grp SessionConfigSelectGroup
			if json.Unmarshal(entry, &grp) == nil {
				choices = append(choices, grp.Options...)
			}
		}
	}
	return choices
}

type NewSessionResponse struct {
	SessionID     string                `json:"sessionId"`
	Modes         *SessionModeState     `json:"modes,omitempty"`
	Models        *SessionModelState    `json:"models,omitempty"`
	ConfigOptions []SessionConfigOption `json:"configOptions,omitempty"`
	Meta          map[string]any        `json:"_meta,omitempty"`
}

type LoadSessionRequest struct {
	SessionID  string         `json:"sessionId"`
	Cwd        string         `json:"cwd"`
	MCPServers []MCPServer    `json:"mcpServers"`
	Meta       map[string]any `json:"_meta,omitempty"`
}

type LoadSessionResponse struct {
	Modes         *SessionModeState     `json:"modes,omitempty"`
	Models        *SessionModelState    `json:"models,omitempty"`
	ConfigOptions []SessionConfigOption `json:"configOptions,omitempty"`
	Meta          map[string]any        `json:"_meta,omitempty"`
}

type ForkSessionRequest struct {
	SessionID  string         `json:"sessionId"`
	Cwd        string         `json:"cwd"`
	MCPServers []MCPServer    `json:"mcpServers,omitempty"`
	Meta       map[string]any `json:"_meta,omitempty"`
}

type ForkSessionResponse = NewSessionResponse

type ListSessionsRequest struct {
	Cwd    string         `json:"cwd,omitempty"`
	Cursor string         `json:"cursor,omitempty"`
	Meta   map[string]any `json:"_meta,omitempty"`
}

type SessionInfo struct {
	SessionID string         `json:"sessionId"`
	Cwd       string         `json:"cwd,omitempty"`
	Title     string         `json:"title,omitempty"`
	UpdatedAt string         `json:"updatedAt,omitempty"`
	Meta      map[string]any `json:"_meta,omitempty"`
}

type ListSessionsResponse struct {
	Sessions   []SessionInfo  `json:"sessions"`
	NextCursor string         `json:"nextCursor,omitempty"`
	Meta       map[string]any `json:"_meta,omitempty"`
}

type SetSessionModeRequest struct {
	SessionID string         `json:"sessionId"`
	ModeID    string         `json:"modeId"`
	Meta      map[string]any `json:"_meta,omitempty"`
}

type SetSessionModeResponse struct {
	Meta map[string]any `json:"_meta,omitempty"`
}

type SetSessionModelRequest struct {
	SessionID string         `json:"sessionId"`
	ModelID   string         `json:"modelId"`
	Meta      map[string]any `json:"_meta,omitempty"`
}

type SetSessionModelResponse = SetSessionModeResponse

type SetSessionConfigOptionRequest struct {
	SessionID string         `json:"sessionId"`
	ConfigID  string         `json:"configId"`
	Value     any            `json:"value"`
	Type      string         `json:"type,omitempty"`
	Meta      map[string]any `json:"_meta,omitempty"`
}

type SetSessionConfigOptionResponse struct {
	ConfigOptions []SessionConfigOption `json:"configOptions,omitempty"`
	Meta          map[string]any        `json:"_meta,omitempty"`
}

type ContentBlock struct {
	Type        string            `json:"type"`
	Text        string            `json:"text,omitempty"`
	Data        string            `json:"data,omitempty"`
	MimeType    string            `json:"mimeType,omitempty"`
	URI         string            `json:"uri,omitempty"`
	Name        string            `json:"name,omitempty"`
	Title       string            `json:"title,omitempty"`
	Description string            `json:"description,omitempty"`
	Resource    *EmbeddedResource `json:"resource,omitempty"`
	Meta        map[string]any    `json:"_meta,omitempty"`
}

type EmbeddedResource struct {
	URI      string `json:"uri,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	Text     string `json:"text,omitempty"`
	Blob     string `json:"blob,omitempty"`
}

func (c ContentBlock) DisplayText() string {
	switch c.Type {
	case "text":
		return c.Text
	case "resource_link":
		label := cmp.Or(c.Title, c.Name, "resource")
		if c.Description != "" {
			label += ": " + c.Description
		}
		if c.URI != "" {
			return label + "\n" + c.URI
		}
		return label
	case "resource":
		if c.Resource != nil {
			if c.Resource.Text != "" {
				return c.Resource.Text
			}
			if c.Resource.URI != "" {
				return fmt.Sprintf("[ACP resource (%s): %s]", c.Resource.MimeType, c.Resource.URI)
			}
		}
		return "[ACP resource]"
	case "image":
		return fmt.Sprintf("[ACP image (%s)]", c.MimeType)
	case "audio":
		return fmt.Sprintf("[ACP audio (%s)]", c.MimeType)
	default:
		return c.Text
	}
}

type PromptRequest struct {
	SessionID string         `json:"sessionId"`
	Prompt    []ContentBlock `json:"prompt"`
	Meta      map[string]any `json:"_meta,omitempty"`
}

type StopReason string

const (
	StopReasonEndTurn         StopReason = "end_turn"
	StopReasonMaxTokens       StopReason = "max_tokens"
	StopReasonMaxTurnRequests StopReason = "max_turn_requests"
	StopReasonRefusal         StopReason = "refusal"
	StopReasonCancelled       StopReason = "cancelled"
)

type Usage struct {
	TotalTokens       int64  `json:"totalTokens"`
	InputTokens       int64  `json:"inputTokens"`
	OutputTokens      int64  `json:"outputTokens"`
	ThoughtTokens     *int64 `json:"thoughtTokens,omitempty"`
	CachedReadTokens  *int64 `json:"cachedReadTokens,omitempty"`
	CachedWriteTokens *int64 `json:"cachedWriteTokens,omitempty"`
}

type PromptResponse struct {
	StopReason StopReason     `json:"stopReason"`
	Usage      *Usage         `json:"usage,omitempty"`
	Error      *RPCError      `json:"error,omitempty"`
	Meta       map[string]any `json:"_meta,omitempty"`
}

type CancelNotification struct {
	SessionID string         `json:"sessionId"`
	Meta      map[string]any `json:"_meta,omitempty"`
}

type ToolCallLocation struct {
	Path string `json:"path"`
	Line *int   `json:"line,omitempty"`
}

type ToolCallDiffChange struct {
	Operation string `json:"operation"`
	Path      string `json:"path,omitempty"`
	OldPath   string `json:"oldPath,omitempty"`
}

type ToolCallContent struct {
	Type       string               `json:"type"`
	Content    *ContentBlock        `json:"content,omitempty"`
	Path       string               `json:"path,omitempty"`
	OldText    *string              `json:"oldText,omitempty"`
	NewText    string               `json:"newText,omitempty"`
	Changes    []ToolCallDiffChange `json:"changes,omitempty"`
	TerminalID string               `json:"terminalId,omitempty"`
}

type ToolCallUpdate struct {
	ToolCallID string             `json:"toolCallId"`
	Name       *string            `json:"name,omitempty"`
	Title      *string            `json:"title,omitempty"`
	Kind       *string            `json:"kind,omitempty"`
	Status     *string            `json:"status,omitempty"`
	Content    []ToolCallContent  `json:"content,omitempty"`
	Locations  []ToolCallLocation `json:"locations,omitempty"`
	RawInput   any                `json:"rawInput,omitempty"`
	RawOutput  any                `json:"rawOutput,omitempty"`
	Meta       map[string]any     `json:"_meta,omitempty"`
}

type PlanEntry struct {
	Content  string `json:"content"`
	Priority string `json:"priority,omitempty"`
	Status   string `json:"status"`
}

type AvailableCommandInput struct {
	Type string `json:"type,omitempty"`
	Hint string `json:"hint,omitempty"`
}

type AvailableCommand struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description,omitempty"`
	Input       *AvailableCommandInput `json:"input,omitempty"`
}

type SessionNotification struct {
	SessionID string          `json:"sessionId"`
	Update    json.RawMessage `json:"update"`
	Meta      map[string]any  `json:"_meta,omitempty"`
}

type SessionUpdateEnvelope struct {
	SessionUpdate string             `json:"sessionUpdate"`
	Content       *ContentBlock      `json:"-"`
	ContentBlocks []ContentBlock     `json:"-"`
	RawContent    json.RawMessage    `json:"content,omitempty"`
	MessageID     string             `json:"messageId,omitempty"`
	ToolCallID    string             `json:"toolCallId,omitempty"`
	Name          *string            `json:"name,omitempty"`
	Title         *string            `json:"title,omitempty"`
	Kind          *string            `json:"kind,omitempty"`
	Status        *string            `json:"status,omitempty"`
	ToolItems     []ToolCallContent  `json:"-"`
	Locations     []ToolCallLocation `json:"locations,omitempty"`
	RawInput      any                `json:"rawInput,omitempty"`
	RawOutput     any                `json:"rawOutput,omitempty"`
	Entries       []PlanEntry        `json:"entries,omitempty"`
	Plan          *struct {
		PlanID  string      `json:"planId"`
		Type    string      `json:"type"`
		Entries []PlanEntry `json:"entries,omitempty"`
		Content string      `json:"content,omitempty"`
		URI     string      `json:"uri,omitempty"`
	} `json:"plan,omitempty"`
	PlanID            string                `json:"planId,omitempty"`
	AvailableCommands []AvailableCommand    `json:"availableCommands,omitempty"`
	CurrentModeID     string                `json:"currentModeId,omitempty"`
	ConfigOptions     []SessionConfigOption `json:"configOptions,omitempty"`
	Used              int64                 `json:"used,omitempty"`
	Size              int64                 `json:"size,omitempty"`
	Cost              *struct {
		Amount   float64 `json:"amount"`
		Currency string  `json:"currency"`
	} `json:"cost,omitempty"`
	UpdatedAt  *string        `json:"updatedAt,omitempty"`
	State      string         `json:"state,omitempty"`
	StopReason StopReason     `json:"stopReason,omitempty"`
	Usage      *Usage         `json:"usage,omitempty"`
	Error      *RPCError      `json:"error,omitempty"`
	Meta       map[string]any `json:"_meta,omitempty"`
}

func ParseSessionUpdate(raw json.RawMessage) (*SessionUpdateEnvelope, error) {
	var disc struct {
		SessionUpdate string `json:"sessionUpdate"`
	}
	if err := json.Unmarshal(raw, &disc); err != nil {
		return nil, fmt.Errorf("decode session update discriminator: %w", err)
	}
	if disc.SessionUpdate == "" {
		return nil, fmt.Errorf("missing sessionUpdate field")
	}

	env := &SessionUpdateEnvelope{SessionUpdate: disc.SessionUpdate}
	switch disc.SessionUpdate {
	case "tool_call", "tool_call_update":
		var tc ToolCallUpdate
		if err := domain.UnmarshalWithNumbers(raw, &tc); err != nil {
			return nil, fmt.Errorf("decode %s: %w", disc.SessionUpdate, err)
		}
		env.ToolCallID, env.Name, env.Title, env.Kind, env.Status = tc.ToolCallID, tc.Name, tc.Title, tc.Kind, tc.Status
		env.ToolItems, env.Locations, env.RawInput, env.RawOutput, env.Meta = tc.Content, tc.Locations, tc.RawInput, tc.RawOutput, tc.Meta
	case "tool_call_content_chunk":
		var chunk struct {
			ToolCallID string          `json:"toolCallId"`
			Content    ToolCallContent `json:"content"`
			Meta       map[string]any  `json:"_meta,omitempty"`
		}
		if err := json.Unmarshal(raw, &chunk); err != nil {
			return nil, fmt.Errorf("decode tool_call_content_chunk: %w", err)
		}
		env.ToolCallID, env.ToolItems, env.Meta = chunk.ToolCallID, []ToolCallContent{chunk.Content}, chunk.Meta
	default:
		if err := json.Unmarshal(raw, env); err != nil {
			return nil, fmt.Errorf("decode %s: %w", disc.SessionUpdate, err)
		}
		if err := decodeEnvelopeContent(env); err != nil {
			return nil, fmt.Errorf("decode %s content: %w", disc.SessionUpdate, err)
		}
	}
	return env, nil
}

func decodeEnvelopeContent(env *SessionUpdateEnvelope) error {
	trimmed := bytes.TrimSpace(env.RawContent)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '[' {
		var blocks []ContentBlock
		if err := json.Unmarshal(trimmed, &blocks); err != nil {
			return err
		}
		env.ContentBlocks = blocks
		if len(blocks) > 0 {
			first := blocks[0]
			env.Content = &first
		}
		return nil
	}
	var block ContentBlock
	if err := json.Unmarshal(trimmed, &block); err != nil {
		return err
	}
	env.Content = &block
	env.ContentBlocks = []ContentBlock{block}
	return nil
}

func (e *SessionUpdateEnvelope) DisplayText() string {
	if len(e.ContentBlocks) > 0 {
		parts := make([]string, 0, len(e.ContentBlocks))
		for _, block := range e.ContentBlocks {
			if txt := block.DisplayText(); txt != "" {
				parts = append(parts, txt)
			}
		}
		return strings.Join(parts, "\n")
	}
	if e.Content != nil {
		return e.Content.DisplayText()
	}
	return ""
}

type PermissionOptionKind string

const (
	PermissionAllowOnce    PermissionOptionKind = "allow_once"
	PermissionAllowAlways  PermissionOptionKind = "allow_always"
	PermissionRejectOnce   PermissionOptionKind = "reject_once"
	PermissionRejectAlways PermissionOptionKind = "reject_always"
)

type PermissionOption struct {
	OptionID string               `json:"optionId"`
	Name     string               `json:"name"`
	Kind     PermissionOptionKind `json:"kind"`
	Meta     map[string]any       `json:"_meta,omitempty"`
}

type RequestPermissionSubject struct {
	Type string `json:"type"`
}

type RequestPermissionRequest struct {
	SessionID   string                    `json:"sessionId"`
	Title       string                    `json:"title,omitempty"`
	Description *string                   `json:"description,omitempty"`
	Subject     *RequestPermissionSubject `json:"subject,omitempty"`
	ToolCall    ToolCallUpdate            `json:"toolCall"`
	Options     []PermissionOption        `json:"options"`
	Meta        map[string]any            `json:"_meta,omitempty"`
}

type RequestPermissionOutcome struct {
	Outcome  string         `json:"outcome"`
	OptionID string         `json:"optionId,omitempty"`
	Meta     map[string]any `json:"_meta,omitempty"`
}

type RequestPermissionResponse struct {
	Outcome RequestPermissionOutcome `json:"outcome"`
}

func SelectedPermissionResponse(optionID string) RequestPermissionResponse {
	return RequestPermissionResponse{Outcome: RequestPermissionOutcome{Outcome: "selected", OptionID: optionID}}
}

func CancelledPermissionResponse() RequestPermissionResponse {
	return RequestPermissionResponse{Outcome: RequestPermissionOutcome{Outcome: "cancelled"}}
}

type ReadTextFileRequest struct {
	SessionID string `json:"sessionId"`
	Path      string `json:"path"`
	Line      *int   `json:"line,omitempty"`
	Limit     *int   `json:"limit,omitempty"`
}

type ReadTextFileResponse struct {
	Content string `json:"content"`
}

type WriteTextFileRequest struct {
	SessionID string `json:"sessionId"`
	Path      string `json:"path"`
	Content   string `json:"content"`
}

type WriteTextFileResponse struct{}

type TerminalCreateRequest struct {
	SessionID       string         `json:"sessionId,omitempty"`
	Command         string         `json:"command"`
	Args            []string       `json:"args,omitempty"`
	Env             []EnvVariable  `json:"env,omitempty"`
	Cwd             string         `json:"cwd,omitempty"`
	OutputByteLimit *int           `json:"outputByteLimit,omitempty"`
	Meta            map[string]any `json:"_meta,omitempty"`
}

type TerminalCreateResponse struct {
	TerminalID string         `json:"terminalId"`
	Meta       map[string]any `json:"_meta,omitempty"`
}

type TerminalOutputRequest struct {
	SessionID  string         `json:"sessionId,omitempty"`
	TerminalID string         `json:"terminalId"`
	Meta       map[string]any `json:"_meta,omitempty"`
}

type TerminalExitStatus struct {
	ExitCode *int    `json:"exitCode,omitempty"`
	Signal   *string `json:"signal,omitempty"`
}

type TerminalOutputResponse struct {
	Output     string              `json:"output"`
	Truncated  bool                `json:"truncated"`
	ExitStatus *TerminalExitStatus `json:"exitStatus,omitempty"`
	Meta       map[string]any      `json:"_meta,omitempty"`
}

type TerminalWaitForExitRequest struct {
	SessionID  string         `json:"sessionId,omitempty"`
	TerminalID string         `json:"terminalId"`
	Meta       map[string]any `json:"_meta,omitempty"`
}

type TerminalWaitForExitResponse struct {
	ExitCode *int           `json:"exitCode,omitempty"`
	Signal   *string        `json:"signal,omitempty"`
	Meta     map[string]any `json:"_meta,omitempty"`
}

type TerminalKillRequest struct {
	SessionID  string         `json:"sessionId,omitempty"`
	TerminalID string         `json:"terminalId"`
	Meta       map[string]any `json:"_meta,omitempty"`
}

type TerminalKillResponse struct {
	Meta map[string]any `json:"_meta,omitempty"`
}

type TerminalReleaseRequest struct {
	SessionID  string         `json:"sessionId,omitempty"`
	TerminalID string         `json:"terminalId"`
	Meta       map[string]any `json:"_meta,omitempty"`
}

type TerminalReleaseResponse struct {
	Meta map[string]any `json:"_meta,omitempty"`
}
