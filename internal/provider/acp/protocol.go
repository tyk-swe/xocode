package acp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
)

// ACP JSON-RPC 2.0 method names (strict ACP v1 / v2 compatible).
const (
	// Agent methods (client -> agent).
	MethodInitialize             = "initialize"
	MethodAuthenticate           = "authenticate"
	MethodAuthLogin              = "auth/login"
	MethodAuthLogout             = "auth/logout"
	MethodLogoutV1               = "logout"
	MethodSessionNew             = "session/new"
	MethodSessionLoad            = "session/load"
	MethodSessionResume          = "session/resume"
	MethodSessionFork            = "session/fork"
	MethodSessionList            = "session/list"
	MethodSessionClose           = "session/close"
	MethodSessionDelete          = "session/delete"
	MethodSessionPrompt          = "session/prompt"
	MethodSessionCancel          = "session/cancel"
	MethodSessionSetMode         = "session/set_mode"
	MethodSessionSetModel        = "session/set_model"
	MethodSessionSetConfigOption = "session/set_config_option"

	// Client methods (agent -> client).
	MethodSessionUpdate              = "session/update"
	MethodSessionRequestPermission   = "session/request_permission"
	MethodSessionElicitation         = "session/elicitation"
	MethodSessionElicitationComplete = "session/elicitation/complete"
	MethodElicitationCreate          = "elicitation/create"
	MethodElicitationComplete        = "elicitation/complete"
	MethodMCPConnect                 = "mcp/connect"
	MethodMCPMessage                 = "mcp/message"
	MethodMCPDisconnect              = "mcp/disconnect"
	MethodFSReadTextFile             = "fs/read_text_file"
	MethodFSWriteTextFile            = "fs/write_text_file"
	MethodTerminalCreate             = "terminal/create"
	MethodTerminalOutput             = "terminal/output"
	MethodTerminalWaitForExit        = "terminal/wait_for_exit"
	MethodTerminalKill               = "terminal/kill"
	MethodTerminalRelease            = "terminal/release"
)

// Standard JSON-RPC 2.0 and ACP error codes.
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
	JSONRPCVersion       = "2.0"
	ProtocolVersionV1    = 1
	ProtocolVersionV2    = 2
	DefaultClientName    = "t3-code"
	DefaultClientVersion = "0.0.0"
)

// RPCError represents a JSON-RPC 2.0 error object.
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

// NewRPCError constructs a JSON-RPC 2.0 error object.
func NewRPCError(code int, message string) *RPCError {
	return &RPCError{Code: code, Message: message}
}

// RPCMessage is a generic JSON-RPC 2.0 envelope for requests, notifications, and responses.
type RPCMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// Implementation identifies an ACP client or agent.
type Implementation struct {
	Name    string  `json:"name"`
	Title   *string `json:"title,omitempty"`
	Version string  `json:"version"`
}

// ClientFSCapabilities declares which client filesystem operations are offered.
type ClientFSCapabilities struct {
	ReadTextFile  bool `json:"readTextFile"`
	WriteTextFile bool `json:"writeTextFile"`
}

type ClientAuthCapabilities struct {
	Terminal bool `json:"terminal,omitempty"`
}

type ClientElicitationCapabilities struct {
	Form map[string]any `json:"form,omitempty"`
	URL  map[string]any `json:"url,omitempty"`
}

// ClientCapabilities declares capabilities honestly offered by the client.
type ClientCapabilities struct {
	FS          *ClientFSCapabilities          `json:"fs,omitempty"`
	Terminal    bool                           `json:"terminal"`
	Auth        *ClientAuthCapabilities        `json:"auth,omitempty"`
	Elicitation *ClientElicitationCapabilities `json:"elicitation,omitempty"`
	Meta        map[string]any                 `json:"_meta,omitempty"`
}

type V2ClientAuthCapabilities struct {
	Terminal map[string]any `json:"terminal,omitempty"`
}

type V2ClientCapabilities struct {
	Auth        *V2ClientAuthCapabilities      `json:"auth,omitempty"`
	Elicitation *ClientElicitationCapabilities `json:"elicitation,omitempty"`
	Meta        map[string]any                 `json:"_meta,omitempty"`
}

// InitializeRequest is sent by the client to begin an ACP connection.
type InitializeRequest struct {
	ProtocolVersion    int                   `json:"protocolVersion"`
	Info               *Implementation       `json:"info,omitempty"`
	Capabilities       *V2ClientCapabilities `json:"capabilities,omitempty"`
	ClientCapabilities *ClientCapabilities   `json:"clientCapabilities,omitempty"`
	ClientInfo         *Implementation       `json:"clientInfo,omitempty"`
	Meta               map[string]any        `json:"_meta,omitempty"`
}

func ToNegotiatingInitializeRequest(info Implementation, clientCaps *ClientCapabilities, meta map[string]any) InitializeRequest {
	if info.Name == "" {
		info = Implementation{Name: DefaultClientName, Version: DefaultClientVersion}
	}
	v1Caps := &ClientCapabilities{}
	if clientCaps != nil {
		cp := *clientCaps
		v1Caps = &cp
	}
	v2Caps := &V2ClientCapabilities{}
	if v1Caps.Auth != nil && v1Caps.Auth.Terminal {
		v2Caps.Auth = &V2ClientAuthCapabilities{Terminal: map[string]any{}}
	}
	if v1Caps.Elicitation != nil {
		v2Caps.Elicitation = v1Caps.Elicitation
	}
	if len(v1Caps.Meta) > 0 {
		v2Caps.Meta = v1Caps.Meta
	}
	infoCopy := info
	return InitializeRequest{
		ProtocolVersion:    ProtocolVersionV2,
		Info:               &infoCopy,
		Capabilities:       v2Caps,
		ClientInfo:         &infoCopy,
		ClientCapabilities: v1Caps,
		Meta:               meta,
	}
}

type AuthenticateRequest struct {
	MethodID string         `json:"methodId"`
	Meta     map[string]any `json:"_meta,omitempty"`
}

// PromptCapabilities describes non-text prompt content supported by the agent.
type PromptCapabilities struct {
	Image           bool           `json:"image,omitempty"`
	Audio           bool           `json:"audio,omitempty"`
	EmbeddedContext bool           `json:"embeddedContext,omitempty"`
	Meta            map[string]any `json:"_meta,omitempty"`
}

// MCPCapabilities describes MCP transport modes supported by the agent.
type MCPCapabilities struct {
	Stdio bool           `json:"stdio,omitempty"`
	HTTP  bool           `json:"http,omitempty"`
	SSE   bool           `json:"sse,omitempty"`
	ACP   bool           `json:"acp,omitempty"`
	Meta  map[string]any `json:"_meta,omitempty"`
}

// SessionCapabilities describes optional session lifecycle methods supported by the agent.
type SessionCapabilities struct {
	List                  map[string]any `json:"list,omitempty"`
	Fork                  map[string]any `json:"fork,omitempty"`
	Resume                map[string]any `json:"resume,omitempty"`
	Close                 map[string]any `json:"close,omitempty"`
	Delete                map[string]any `json:"delete,omitempty"`
	AdditionalDirectories map[string]any `json:"additionalDirectories,omitempty"`
}

type AgentAuthCapabilities struct {
	Logout json.RawMessage `json:"logout,omitempty"`
}

func (c *AgentAuthCapabilities) SupportsLogout() bool {
	return c != nil && jsonPresent(c.Logout)
}

// AgentCapabilities describes capabilities advertised by the agent during initialize.
type AgentCapabilities struct {
	LoadSession         bool                   `json:"loadSession,omitempty"`
	Auth                *AgentAuthCapabilities `json:"auth,omitempty"`
	PromptCapabilities  *PromptCapabilities    `json:"promptCapabilities,omitempty"`
	MCPCapabilities     *MCPCapabilities       `json:"mcpCapabilities,omitempty"`
	SessionCapabilities *SessionCapabilities   `json:"sessionCapabilities,omitempty"`
	Meta                map[string]any         `json:"_meta,omitempty"`
}

type AuthEnvVar struct {
	Name  string `json:"name"`
	Label string `json:"label,omitempty"`
}

// AuthMethod describes an authentication method advertised by the agent.
type AuthMethod struct {
	ID          string         `json:"id,omitempty"`
	MethodID    string         `json:"methodId,omitempty"`
	Name        string         `json:"name"`
	Description *string        `json:"description,omitempty"`
	Type        string         `json:"type,omitempty"`
	Vars        []AuthEnvVar   `json:"vars,omitempty"`
	Link        string         `json:"link,omitempty"`
	Args        []string       `json:"args,omitempty"`
	Env         []EnvVariable  `json:"env,omitempty"`
	Meta        map[string]any `json:"_meta,omitempty"`
}

func (m *AuthMethod) UnmarshalJSON(data []byte) error {
	type method AuthMethod
	wire := struct {
		*method
		Env json.RawMessage `json:"env"`
	}{method: (*method)(m)}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	env := bytes.TrimSpace(wire.Env)
	if len(env) == 0 {
		return nil
	}
	if env[0] != '{' {
		return json.Unmarshal(env, &m.Env)
	}
	var values map[string]string
	if err := json.Unmarshal(env, &values); err != nil {
		return fmt.Errorf("decode auth environment: %w", err)
	}
	entries := make([]EnvVariable, 0, len(values))
	for _, name := range slices.Sorted(maps.Keys(values)) {
		entries = append(entries, EnvVariable{Name: name, Value: values[name]})
	}
	m.Env = entries
	return nil
}

func (m AuthMethod) EffectiveID() string {
	if m.ID != "" {
		return m.ID
	}
	return m.MethodID
}

// InitializeResponse is the normalized result of `initialize`.
type InitializeResponse struct {
	ProtocolVersion   int                `json:"protocolVersion"`
	AgentCapabilities *AgentCapabilities `json:"agentCapabilities,omitempty"`
	AgentInfo         *Implementation    `json:"agentInfo,omitempty"`
	AuthMethods       []AuthMethod       `json:"authMethods,omitempty"`
	Meta              map[string]any     `json:"_meta,omitempty"`

	// ProtocolGeneration is 1 for ACP v1 and 2 for ACP v2 response shapes.
	ProtocolGeneration int `json:"-"`
}

// v2InitializeResponse decodes the ACP v2 wire shape (`info` + `capabilities`).
type v2InitializeResponse struct {
	ProtocolVersion int             `json:"protocolVersion"`
	Info            *Implementation `json:"info,omitempty"`
	Capabilities    *struct {
		Auth    *AgentAuthCapabilities `json:"auth,omitempty"`
		Session *struct {
			Prompt *struct {
				Image           json.RawMessage `json:"image,omitempty"`
				Audio           json.RawMessage `json:"audio,omitempty"`
				EmbeddedContext json.RawMessage `json:"embeddedContext,omitempty"`
			} `json:"prompt,omitempty"`
			MCP *struct {
				Stdio json.RawMessage `json:"stdio,omitempty"`
				HTTP  json.RawMessage `json:"http,omitempty"`
				ACP   json.RawMessage `json:"acp,omitempty"`
			} `json:"mcp,omitempty"`
			Fork                  json.RawMessage `json:"fork,omitempty"`
			Delete                json.RawMessage `json:"delete,omitempty"`
			AdditionalDirectories json.RawMessage `json:"additionalDirectories,omitempty"`
		} `json:"session,omitempty"`
	} `json:"capabilities,omitempty"`
	AuthMethods []AuthMethod   `json:"authMethods,omitempty"`
	Meta        map[string]any `json:"_meta,omitempty"`
}

func jsonPresent(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	s := string(raw)
	return s != "null" && s != "false"
}

// ParseInitializeResponse decodes either an ACP v1 or ACP v2 initialize response
// into the normalized InitializeResponse shape.
func ParseInitializeResponse(raw json.RawMessage) (*InitializeResponse, error) {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil, fmt.Errorf("decode initialize response: %w", err)
	}
	if _, hasInfo := probe["info"]; hasInfo {
		var v2 v2InitializeResponse
		if err := json.Unmarshal(raw, &v2); err != nil {
			return nil, fmt.Errorf("decode v2 initialize response: %w", err)
		}
		authMethods := make([]AuthMethod, len(v2.AuthMethods))
		for i, m := range v2.AuthMethods {
			if m.ID == "" && m.MethodID != "" {
				m.ID = m.MethodID
			}
			authMethods[i] = m
		}
		resp := &InitializeResponse{
			ProtocolVersion:    v2.ProtocolVersion,
			AgentInfo:          v2.Info,
			AuthMethods:        authMethods,
			Meta:               v2.Meta,
			ProtocolGeneration: 2,
			AgentCapabilities:  &AgentCapabilities{},
		}
		if v2.Capabilities != nil && v2.Capabilities.Auth != nil {
			resp.AgentCapabilities.Auth = v2.Capabilities.Auth
		}
		if v2.Capabilities != nil && v2.Capabilities.Session != nil {
			sess := v2.Capabilities.Session
			resp.AgentCapabilities.LoadSession = true
			sc := &SessionCapabilities{
				List:   map[string]any{},
				Resume: map[string]any{},
				Close:  map[string]any{},
			}
			if jsonPresent(sess.Fork) {
				sc.Fork = map[string]any{}
			}
			if jsonPresent(sess.Delete) {
				sc.Delete = map[string]any{}
			}
			if jsonPresent(sess.AdditionalDirectories) {
				sc.AdditionalDirectories = map[string]any{}
			}
			resp.AgentCapabilities.SessionCapabilities = sc
			if sess.Prompt != nil {
				resp.AgentCapabilities.PromptCapabilities = &PromptCapabilities{
					Image:           jsonPresent(sess.Prompt.Image),
					Audio:           jsonPresent(sess.Prompt.Audio),
					EmbeddedContext: jsonPresent(sess.Prompt.EmbeddedContext),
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
	v1.ProtocolGeneration = 1
	if v1.AgentCapabilities == nil {
		v1.AgentCapabilities = &AgentCapabilities{}
	}
	return &v1, nil
}

// EnvVariable is an ACP environment variable pair.
type EnvVariable struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type HTTPHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// MCPServer describes an MCP server passed on session setup.
type MCPServer struct {
	Type    string         `json:"type,omitempty"`
	Name    string         `json:"name"`
	Command string         `json:"command,omitempty"`
	Args    []string       `json:"args,omitempty"`
	Env     []EnvVariable  `json:"env,omitempty"`
	URL     string         `json:"url,omitempty"`
	Headers []HTTPHeader   `json:"headers,omitempty"`
	Meta    map[string]any `json:"_meta,omitempty"`
}

func ToV2MCPServers(servers []MCPServer) []MCPServer {
	if len(servers) == 0 {
		return []MCPServer{}
	}
	out := make([]MCPServer, len(servers))
	for i, srv := range servers {
		cp := srv
		if cp.Type == "" {
			cp.Type = "stdio"
		}
		out[i] = cp
	}
	return out
}

// NewSessionRequest is sent to `session/new`.
type NewSessionRequest struct {
	Cwd                   string         `json:"cwd"`
	MCPServers            []MCPServer    `json:"mcpServers"`
	AdditionalDirectories []string       `json:"additionalDirectories,omitempty"`
	Meta                  map[string]any `json:"_meta,omitempty"`
}

// SessionMode describes an agent-advertised session mode.
type SessionMode struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Description *string `json:"description,omitempty"`
}

// SessionModeState is returned by `session/new` or `session/load` on ACP v1 agents.
type SessionModeState struct {
	CurrentModeID  string        `json:"currentModeId"`
	AvailableModes []SessionMode `json:"availableModes"`
}

// ModelInfo describes a model advertised by an ACP agent.
type ModelInfo struct {
	ModelID     string  `json:"modelId"`
	Name        string  `json:"name"`
	Description *string `json:"description,omitempty"`
}

// SessionModelState describes available models in legacy v1 ACP agents.
type SessionModelState struct {
	CurrentModelID  string      `json:"currentModelId"`
	AvailableModels []ModelInfo `json:"availableModels"`
}

// SessionConfigSelectOption is a single choice in a select config option.
type SessionConfigSelectOption struct {
	Value       string  `json:"value"`
	Name        string  `json:"name"`
	Description *string `json:"description,omitempty"`
}

// SessionConfigSelectGroup is a grouped list of choices in a select config option.
type SessionConfigSelectGroup struct {
	GroupID string                      `json:"groupId"`
	Name    string                      `json:"name"`
	Options []SessionConfigSelectOption `json:"options"`
}

// SessionConfigOption describes a session-level configuration control advertised by the agent.
type SessionConfigOption struct {
	ID           string          `json:"id,omitempty"`
	ConfigID     string          `json:"configId,omitempty"`
	Type         string          `json:"type"` // "select" or "boolean"
	Name         string          `json:"name"`
	Description  *string         `json:"description,omitempty"`
	Category     string          `json:"category,omitempty"` // e.g. "model", "mode", "thought_level"
	CurrentValue json.RawMessage `json:"currentValue,omitempty"`
	Options      json.RawMessage `json:"options,omitempty"`
	Meta         map[string]any  `json:"_meta,omitempty"`
}

// EffectiveID returns the option identifier (handling both v1 `id` and v2 `configId`).
func (o SessionConfigOption) EffectiveID() string {
	if o.ID != "" {
		return o.ID
	}
	return o.ConfigID
}

// CurrentStringValue returns the string value if CurrentValue is a JSON string.
func (o SessionConfigOption) CurrentStringValue() string {
	var s string
	if err := json.Unmarshal(o.CurrentValue, &s); err == nil {
		return s
	}
	return ""
}

func (o SessionConfigOption) CurrentBoolValue() (bool, bool) {
	var b bool
	if err := json.Unmarshal(o.CurrentValue, &b); err == nil {
		return b, true
	}
	return false, false
}

// SelectChoices flattens both flat and grouped select options.
func (o SessionConfigOption) SelectChoices() []SessionConfigSelectOption {
	if o.Type != "select" || len(o.Options) == 0 {
		return nil
	}
	var rawEntries []json.RawMessage
	if err := json.Unmarshal(o.Options, &rawEntries); err != nil {
		return nil
	}
	var choices []SessionConfigSelectOption
	for _, entry := range rawEntries {
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(entry, &probe); err != nil {
			continue
		}
		if _, hasValue := probe["value"]; hasValue {
			var opt SessionConfigSelectOption
			if err := json.Unmarshal(entry, &opt); err == nil {
				choices = append(choices, opt)
			}
		} else if _, hasOptions := probe["options"]; hasOptions {
			var grp SessionConfigSelectGroup
			if err := json.Unmarshal(entry, &grp); err == nil {
				choices = append(choices, grp.Options...)
			}
		}
	}
	return choices
}

// NewSessionResponse is returned by `session/new`.
type NewSessionResponse struct {
	SessionID     string                `json:"sessionId"`
	Modes         *SessionModeState     `json:"modes,omitempty"`
	Models        *SessionModelState    `json:"models,omitempty"`
	ConfigOptions []SessionConfigOption `json:"configOptions,omitempty"`
	Meta          map[string]any        `json:"_meta,omitempty"`
}

// LoadSessionRequest is sent to `session/load` or `session/resume`.
type LoadSessionRequest struct {
	SessionID             string         `json:"sessionId"`
	Cwd                   string         `json:"cwd"`
	MCPServers            []MCPServer    `json:"mcpServers"`
	AdditionalDirectories []string       `json:"additionalDirectories,omitempty"`
	ReplayFrom            any            `json:"replayFrom,omitempty"`
	Meta                  map[string]any `json:"_meta,omitempty"`
}

// LoadSessionResponse is returned by `session/load` or `session/resume`.
type LoadSessionResponse struct {
	Modes         *SessionModeState     `json:"modes,omitempty"`
	Models        *SessionModelState    `json:"models,omitempty"`
	ConfigOptions []SessionConfigOption `json:"configOptions,omitempty"`
	Meta          map[string]any        `json:"_meta,omitempty"`
}

// ForkSessionRequest is sent to `session/fork`.
type ForkSessionRequest struct {
	SessionID             string         `json:"sessionId"`
	Cwd                   string         `json:"cwd"`
	MCPServers            []MCPServer    `json:"mcpServers,omitempty"`
	AdditionalDirectories []string       `json:"additionalDirectories,omitempty"`
	Meta                  map[string]any `json:"_meta,omitempty"`
}

// ForkSessionResponse is returned by `session/fork`.
type ForkSessionResponse = NewSessionResponse

// SetSessionModeRequest is sent to `session/set_mode`.
type SetSessionModeRequest struct {
	SessionID string         `json:"sessionId"`
	ModeID    string         `json:"modeId"`
	Meta      map[string]any `json:"_meta,omitempty"`
}

// SetSessionModeResponse is returned by `session/set_mode`.
type SetSessionModeResponse struct {
	Meta map[string]any `json:"_meta,omitempty"`
}

// SetSessionModelRequest is sent to `session/set_model`.
type SetSessionModelRequest struct {
	SessionID string         `json:"sessionId"`
	ModelID   string         `json:"modelId"`
	Meta      map[string]any `json:"_meta,omitempty"`
}

// SetSessionModelResponse is returned by `session/set_model`.
type SetSessionModelResponse struct {
	Meta map[string]any `json:"_meta,omitempty"`
}

// SetSessionConfigOptionRequest is sent to `session/set_config_option`.
type SetSessionConfigOptionRequest struct {
	SessionID string         `json:"sessionId"`
	ConfigID  string         `json:"configId"`
	Value     any            `json:"value"`
	Type      string         `json:"type,omitempty"` // "boolean" for v2 boolean options
	Meta      map[string]any `json:"_meta,omitempty"`
}

// SetSessionConfigOptionResponse is returned by `session/set_config_option`.
type SetSessionConfigOptionResponse struct {
	ConfigOptions []SessionConfigOption `json:"configOptions,omitempty"`
	Meta          map[string]any        `json:"_meta,omitempty"`
}

// ContentBlock represents an ACP content block (text, image, audio, resource_link, resource).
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

// EmbeddedResource represents an embedded text or blob resource.
type EmbeddedResource struct {
	URI      string `json:"uri,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	Text     string `json:"text,omitempty"`
	Blob     string `json:"blob,omitempty"`
}

// DisplayText extracts bounded human-readable text from a ContentBlock.
func (c ContentBlock) DisplayText() string {
	switch c.Type {
	case "text":
		return c.Text
	case "resource_link":
		label := c.Title
		if label == "" {
			label = c.Name
		}
		if label == "" {
			label = "resource"
		}
		if c.Description != "" {
			label = label + ": " + c.Description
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
		if c.Text != "" {
			return c.Text
		}
		return ""
	}
}

// PromptRequest is sent to `session/prompt`.
type PromptRequest struct {
	SessionID string         `json:"sessionId"`
	Prompt    []ContentBlock `json:"prompt"`
	Meta      map[string]any `json:"_meta,omitempty"`
}

// StopReason identifies why a prompt turn ended.
type StopReason string

const (
	StopReasonEndTurn         StopReason = "end_turn"
	StopReasonMaxTokens       StopReason = "max_tokens"
	StopReasonMaxTurnRequests StopReason = "max_turn_requests"
	StopReasonRefusal         StopReason = "refusal"
	StopReasonCancelled       StopReason = "cancelled"
)

// Usage reports token usage in a PromptResponse.
type Usage struct {
	TotalTokens       int64  `json:"totalTokens"`
	InputTokens       int64  `json:"inputTokens"`
	OutputTokens      int64  `json:"outputTokens"`
	ThoughtTokens     *int64 `json:"thoughtTokens,omitempty"`
	CachedReadTokens  *int64 `json:"cachedReadTokens,omitempty"`
	CachedWriteTokens *int64 `json:"cachedWriteTokens,omitempty"`
}

// PromptResponse is returned by `session/prompt`.
type PromptResponse struct {
	StopReason StopReason     `json:"stopReason"`
	Usage      *Usage         `json:"usage,omitempty"`
	Error      *RPCError      `json:"error,omitempty"`
	Meta       map[string]any `json:"_meta,omitempty"`
}

// CancelNotification is sent via `session/cancel` notification.
type CancelNotification struct {
	SessionID string         `json:"sessionId"`
	Meta      map[string]any `json:"_meta,omitempty"`
}

// ToolCallLocation identifies a file path and optional line referenced by a tool call.
type ToolCallLocation struct {
	Path string `json:"path"`
	Line *int   `json:"line,omitempty"`
}

type DiffChange struct {
	Operation string `json:"operation"`
	Path      string `json:"path,omitempty"`
	OldPath   string `json:"oldPath,omitempty"`
}

// ToolCallContent represents an item inside a tool call's content array.
type ToolCallContent struct {
	Type       string        `json:"type"` // "content", "diff", "terminal"
	Content    *ContentBlock `json:"content,omitempty"`
	Path       string        `json:"path,omitempty"`
	OldText    *string       `json:"oldText,omitempty"`
	NewText    string        `json:"newText,omitempty"`
	Changes    []DiffChange  `json:"changes,omitempty"`
	TerminalID string        `json:"terminalId,omitempty"`
}

// ToolCallUpdate describes fields of a tool_call, tool_call_update, or permission toolCall.
type ToolCallUpdate struct {
	ToolCallID    string             `json:"toolCallId"`
	Name          *string            `json:"name,omitempty"`
	Title         *string            `json:"title,omitempty"`
	Kind          *string            `json:"kind,omitempty"`   // read, edit, delete, move, search, execute, think, fetch, other
	Status        *string            `json:"status,omitempty"` // pending, in_progress, completed, failed, cancelled
	Content       []ToolCallContent  `json:"content,omitempty"`
	Locations     []ToolCallLocation `json:"locations,omitempty"`
	RawInput      any                `json:"rawInput,omitempty"`
	RawOutput     any                `json:"rawOutput,omitempty"`
	CommandResult json.RawMessage    `json:"command_result,omitempty"`
	Meta          map[string]any     `json:"_meta,omitempty"`
}

// PlanEntry is a single entry in a `plan` or `plan_update` notification.
type PlanEntry struct {
	Content  string `json:"content"`
	Priority string `json:"priority,omitempty"` // high, medium, low
	Status   string `json:"status"`             // pending, in_progress, completed, cancelled
}

// AvailableCommandInput describes optional input hint for a slash command.
type AvailableCommandInput struct {
	Type string `json:"type,omitempty"`
	Hint string `json:"hint,omitempty"`
}

// AvailableCommand is an agent-advertised slash command.
type AvailableCommand struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description,omitempty"`
	Input       *AvailableCommandInput `json:"input,omitempty"`
}

// SessionNotification is the params payload of `session/update`.
type SessionNotification struct {
	SessionID string          `json:"sessionId"`
	Update    json.RawMessage `json:"update"`
	Meta      map[string]any  `json:"_meta,omitempty"`
}

// SessionUpdateEnvelope extracts the `sessionUpdate` discriminator and common fields.
type SessionUpdateEnvelope struct {
	SessionUpdate string `json:"sessionUpdate"`

	// Message / thought chunks & v2 whole-message updates.
	Content       *ContentBlock  `json:"content,omitempty"`
	ContentBlocks []ContentBlock `json:"-"`
	MessageID     string         `json:"messageId,omitempty"`

	// Tool call updates (tool_call, tool_call_update, tool_call_content_chunk).
	ToolCallID    string             `json:"toolCallId,omitempty"`
	Name          *string            `json:"name,omitempty"`
	Title         *string            `json:"title,omitempty"`
	Kind          *string            `json:"kind,omitempty"`
	Status        *string            `json:"status,omitempty"`
	ToolItems     []ToolCallContent  `json:"-"` // populated for tool_call / tool_call_update
	Locations     []ToolCallLocation `json:"locations,omitempty"`
	RawInput      any                `json:"rawInput,omitempty"`
	RawOutput     any                `json:"rawOutput,omitempty"`
	CommandResult json.RawMessage    `json:"command_result,omitempty"`

	// Notice update fields.
	Severity    string  `json:"severity,omitempty"`
	Description *string `json:"description,omitempty"`

	// Plan updates.
	Entries []PlanEntry `json:"entries,omitempty"`
	Plan    *struct {
		PlanID  string      `json:"planId"`
		Type    string      `json:"type"`
		Entries []PlanEntry `json:"entries,omitempty"`
		Content string      `json:"content,omitempty"`
		URI     string      `json:"uri,omitempty"`
	} `json:"plan,omitempty"`
	PlanID string `json:"planId,omitempty"`

	// Available commands.
	AvailableCommands []AvailableCommand `json:"availableCommands,omitempty"`

	// Mode & config updates.
	CurrentModeID string                `json:"currentModeId,omitempty"`
	ConfigOptions []SessionConfigOption `json:"configOptions,omitempty"`

	// Usage update.
	Used int64 `json:"used,omitempty"`
	Size int64 `json:"size,omitempty"`
	Cost *struct {
		Amount   float64 `json:"amount"`
		Currency string  `json:"currency"`
	} `json:"cost,omitempty"`

	// Session info update.
	UpdatedAt *string `json:"updatedAt,omitempty"`

	// State update (ACP v2).
	State      string     `json:"state,omitempty"`
	StopReason StopReason `json:"stopReason,omitempty"`
	Usage      *Usage     `json:"usage,omitempty"`
	Error      *RPCError  `json:"error,omitempty"`

	Meta map[string]any `json:"_meta,omitempty"`
}

// ParseSessionUpdate parses a raw `session/update` `update` JSON object,
// handling polymorphic `content` (object on chunk updates vs array on tool updates).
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
		if err := json.Unmarshal(raw, &tc); err != nil {
			return nil, fmt.Errorf("decode %s: %w", disc.SessionUpdate, err)
		}
		env.ToolCallID = tc.ToolCallID
		env.Name = tc.Name
		env.Title = tc.Title
		env.Kind = tc.Kind
		env.Status = tc.Status
		env.ToolItems = tc.Content
		env.Locations = tc.Locations
		env.RawInput = tc.RawInput
		env.RawOutput = tc.RawOutput
		env.CommandResult = tc.CommandResult
		env.Meta = tc.Meta
	case "tool_call_content_chunk":
		var chunk struct {
			ToolCallID string          `json:"toolCallId"`
			Content    ToolCallContent `json:"content"`
			Meta       map[string]any  `json:"_meta,omitempty"`
		}
		if err := json.Unmarshal(raw, &chunk); err != nil {
			return nil, fmt.Errorf("decode tool_call_content_chunk: %w", err)
		}
		env.ToolCallID = chunk.ToolCallID
		env.ToolItems = []ToolCallContent{chunk.Content}
		env.Meta = chunk.Meta
	case "user_message", "agent_message", "agent_thought":
		var msg struct {
			MessageID string          `json:"messageId,omitempty"`
			Content   json.RawMessage `json:"content,omitempty"`
			Meta      map[string]any  `json:"_meta,omitempty"`
		}
		if err := json.Unmarshal(raw, &msg); err != nil {
			return nil, fmt.Errorf("decode %s: %w", disc.SessionUpdate, err)
		}
		env.MessageID = msg.MessageID
		env.Meta = msg.Meta
		if len(msg.Content) > 0 && string(msg.Content) != "null" {
			var blocks []ContentBlock
			if err := json.Unmarshal(msg.Content, &blocks); err == nil {
				env.ContentBlocks = blocks
			} else {
				var single ContentBlock
				if err := json.Unmarshal(msg.Content, &single); err == nil {
					env.Content = &single
					env.ContentBlocks = []ContentBlock{single}
				}
			}
		}
	default:
		if err := json.Unmarshal(raw, env); err != nil {
			return nil, fmt.Errorf("decode %s: %w", disc.SessionUpdate, err)
		}
		if disc.SessionUpdate == "config_option_update" {
			for i := range env.ConfigOptions {
				if env.ConfigOptions[i].ID == "" && env.ConfigOptions[i].ConfigID != "" {
					env.ConfigOptions[i].ID = env.ConfigOptions[i].ConfigID
				}
			}
		}
		if disc.SessionUpdate == "available_commands_update" {
			for i := range env.AvailableCommands {
				if env.AvailableCommands[i].Input != nil && env.AvailableCommands[i].Input.Type == "" {
					env.AvailableCommands[i].Input.Type = "text"
				}
			}
		}
	}
	return env, nil
}

// PermissionOptionKind classifies a permission option per ACP spec.
type PermissionOptionKind string

const (
	PermissionAllowOnce    PermissionOptionKind = "allow_once"
	PermissionAllowAlways  PermissionOptionKind = "allow_always"
	PermissionRejectOnce   PermissionOptionKind = "reject_once"
	PermissionRejectAlways PermissionOptionKind = "reject_always"
)

// PermissionOption is an option offered by the agent in `session/request_permission`.
type PermissionOption struct {
	OptionID string               `json:"optionId"`
	Name     string               `json:"name"`
	Kind     PermissionOptionKind `json:"kind"`
	Meta     map[string]any       `json:"_meta,omitempty"`
}

// RequestPermissionRequest is sent by the agent to `session/request_permission`.
type RequestPermissionRequest struct {
	SessionID   string             `json:"sessionId"`
	Title       string             `json:"title,omitempty"`
	Description *string            `json:"description,omitempty"`
	Subject     map[string]any     `json:"subject,omitempty"`
	ToolCall    ToolCallUpdate     `json:"toolCall"`
	Options     []PermissionOption `json:"options"`
	Meta        map[string]any     `json:"_meta,omitempty"`
}

func NormalizePermissionRequest(raw json.RawMessage, requestID string) (RequestPermissionRequest, error) {
	var req RequestPermissionRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return RequestPermissionRequest{}, err
	}
	if req.ToolCall.ToolCallID == "" && req.Subject != nil {
		subjType, _ := req.Subject["type"].(string)
		if subjType == "tool_call" {
			if tcRaw, ok := req.Subject["toolCall"]; ok {
				if b, err := json.Marshal(tcRaw); err == nil {
					var tc ToolCallUpdate
					if err := json.Unmarshal(b, &tc); err == nil {
						req.ToolCall = tc
					}
				}
			}
		} else {
			tcID := requestID
			if subjType == "command" {
				if id, ok := req.Subject["toolCallId"].(string); ok && id != "" {
					tcID = id
				}
			}
			kind := "other"
			if subjType == "command" {
				kind = "execute"
			}
			title := req.Title
			req.ToolCall = ToolCallUpdate{
				ToolCallID: tcID,
				Title:      &title,
				Kind:       &kind,
			}
		}
	}
	return req, nil
}

// RequestPermissionOutcome is the outcome nested inside RequestPermissionResponse.
type RequestPermissionOutcome struct {
	Outcome  string         `json:"outcome"`            // "selected" or "cancelled"
	OptionID string         `json:"optionId,omitempty"` // required when outcome == "selected"
	Meta     map[string]any `json:"_meta,omitempty"`
}

// RequestPermissionResponse is the client's response to `session/request_permission`.
type RequestPermissionResponse struct {
	Outcome RequestPermissionOutcome `json:"outcome"`
}

// SelectedPermissionResponse builds a `selected` response preserving the native optionId unchanged.
func SelectedPermissionResponse(optionID string) RequestPermissionResponse {
	return RequestPermissionResponse{
		Outcome: RequestPermissionOutcome{
			Outcome:  "selected",
			OptionID: optionID,
		},
	}
}

// CancelledPermissionResponse builds a `cancelled` response (used on cancel or decline fallback).
func CancelledPermissionResponse() RequestPermissionResponse {
	return RequestPermissionResponse{
		Outcome: RequestPermissionOutcome{
			Outcome: "cancelled",
		},
	}
}

// ReadTextFileRequest is sent by the agent to `fs/read_text_file` (only when advertised).
type ReadTextFileRequest struct {
	SessionID string `json:"sessionId"`
	Path      string `json:"path"`
	Line      *int   `json:"line,omitempty"`
	Limit     *int   `json:"limit,omitempty"`
}

// ReadTextFileResponse is returned by `fs/read_text_file`.
type ReadTextFileResponse struct {
	Content string `json:"content"`
}

// WriteTextFileRequest is sent by the agent to `fs/write_text_file` (only when advertised).
type WriteTextFileRequest struct {
	SessionID string `json:"sessionId"`
	Path      string `json:"path"`
	Content   string `json:"content"`
}

// WriteTextFileResponse is returned by `fs/write_text_file`.
type WriteTextFileResponse struct{}

type CreateElicitationRequest struct {
	SessionID       string         `json:"sessionId,omitempty"`
	ElicitationID   string         `json:"elicitationId,omitempty"`
	Mode            string         `json:"mode,omitempty"`
	Message         string         `json:"message,omitempty"`
	URL             string         `json:"url,omitempty"`
	RequestedSchema any            `json:"requestedSchema,omitempty"`
	Meta            map[string]any `json:"_meta,omitempty"`
}

type CreateElicitationResponse struct {
	Action  string         `json:"action"` // "accept", "decline", "cancel"
	Content map[string]any `json:"content,omitempty"`
	Meta    map[string]any `json:"_meta,omitempty"`
}

type CompleteElicitationNotification struct {
	ElicitationID string         `json:"elicitationId"`
	Meta          map[string]any `json:"_meta,omitempty"`
}
