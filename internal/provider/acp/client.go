package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// DefaultModelSentinel is the UI sentinel meaning "unset/default" — never sent to an ACP agent.
const DefaultModelSentinel = "Default"

// PermissionHandler handles an agent's `session/request_permission` request.
// It receives the native RequestPermissionRequest (preserving option IDs unchanged)
// and returns the RequestPermissionResponse to send back.
type PermissionHandler func(ctx context.Context, req RequestPermissionRequest) (RequestPermissionResponse, *RPCError)

// SessionUpdateHandler receives parsed `session/update` notifications in arrival order.
type SessionUpdateHandler func(notif SessionNotification, update *SessionUpdateEnvelope)

// ClientOptions configures a strict ACP Client.
type ClientOptions struct {
	ClientInfo         Implementation
	ClientCapabilities *ClientCapabilities
	ClientFS           *ClientFS
	OnSessionUpdate    SessionUpdateHandler
	OnPermission       PermissionHandler
	OnTermination      TerminationHandler
}

// Client implements the strict Agent Client Protocol (ACP) lifecycle over a Transport.
type Client struct {
	transport *Transport
	opts      ClientOptions

	mu                sync.RWMutex
	initResp          *InitializeResponse
	sessionID         string
	modes             *SessionModeState
	models            *SessionModelState
	configOptions     []SessionConfigOption
	availableCommands []AvailableCommand

	// Prompt-active gate for safe mid-turn cancellation (avoids Early Stop race).
	promptMu          sync.Mutex
	promptActive      bool
	promptSessionID   string
	cancelRequested   bool
	pendingPermCancel map[string]func()
}

// NewClient wraps a Transport with strict ACP lifecycle management.
// Caller should call Start() before Initialize().
func NewClient(transport *Transport, opts ClientOptions) *Client {
	if opts.ClientInfo.Name == "" {
		opts.ClientInfo = Implementation{Name: "xocode", Version: "0.1.0"}
	}
	c := &Client{
		transport:         transport,
		opts:              opts,
		pendingPermCancel: make(map[string]func()),
	}
	transport.SetHandlers(c.handleIncomingRequest, c.handleIncomingNotification, c.handleTermination)
	return c
}

// Start begins processing incoming ACP frames on the underlying transport.
func (c *Client) Start() {
	c.transport.Start()
}

// Close closes the ACP client and terminates its transport/subprocess.
func (c *Client) Close() error {
	c.cancelAllPendingPermissions()
	return c.transport.Close()
}

// Done returns a channel closed when the underlying transport terminates.
func (c *Client) Done() <-chan struct{} {
	return c.transport.Done()
}

// Initialize performs the ACP `initialize` handshake and records the agent's
// honestly advertised capabilities.
func (c *Client) Initialize(ctx context.Context) (*InitializeResponse, error) {
	caps := c.advertisedClientCapabilities()
	req := InitializeRequest{
		ProtocolVersion:    ProtocolVersionV1,
		ClientCapabilities: caps,
		ClientInfo:         &c.opts.ClientInfo,
	}

	var raw json.RawMessage
	if err := c.transport.Call(ctx, MethodInitialize, req, &raw); err != nil {
		return nil, fmt.Errorf("acp initialize: %w", err)
	}
	resp, err := ParseInitializeResponse(raw)
	if err != nil {
		return nil, fmt.Errorf("acp initialize: %w", err)
	}

	c.mu.Lock()
	c.initResp = resp
	c.mu.Unlock()
	return resp, nil
}

func (c *Client) advertisedClientCapabilities() *ClientCapabilities {
	if c.opts.ClientCapabilities != nil {
		// Defensive copy; never advertise fs if no ClientFS handler is attached.
		cp := *c.opts.ClientCapabilities
		if c.opts.ClientFS == nil {
			cp.FS = nil
		}
		// Never advertise client terminals unless implemented.
		cp.Terminal = false
		return &cp
	}
	caps := &ClientCapabilities{
		Terminal: false,
	}
	if c.opts.ClientFS != nil {
		caps.FS = &ClientFSCapabilities{
			ReadTextFile:  true,
			WriteTextFile: true,
		}
	}
	return caps
}

// InitializeResponse returns the negotiated InitializeResponse, or nil if not initialized.
func (c *Client) InitializeResponse() *InitializeResponse {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.initResp
}

// AgentCapabilities returns the agent's advertised capabilities (empty struct if uninitialized).
func (c *Client) AgentCapabilities() AgentCapabilities {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.initResp == nil || c.initResp.AgentCapabilities == nil {
		return AgentCapabilities{}
	}
	return *c.initResp.AgentCapabilities
}

// CanLoadSession reports whether the agent honestly advertised `loadSession` (or v2 session resume).
func (c *Client) CanLoadSession() bool {
	caps := c.AgentCapabilities()
	if caps.LoadSession {
		return true
	}
	return caps.SessionCapabilities != nil && caps.SessionCapabilities.Resume != nil
}

// CanForkSession reports whether the agent honestly advertised `sessionCapabilities.fork`.
func (c *Client) CanForkSession() bool {
	caps := c.AgentCapabilities()
	return caps.SessionCapabilities != nil && caps.SessionCapabilities.Fork != nil
}

// NewSession calls `session/new` and records advertised modes, models, and config options.
func (c *Client) NewSession(ctx context.Context, cwd string, mcpServers []MCPServer) (*NewSessionResponse, error) {
	if mcpServers == nil {
		mcpServers = []MCPServer{}
	}
	req := NewSessionRequest{
		Cwd:        cwd,
		MCPServers: mcpServers,
	}
	var resp NewSessionResponse
	if err := c.transport.Call(ctx, MethodSessionNew, req, &resp); err != nil {
		return nil, fmt.Errorf("acp session/new: %w", err)
	}
	if strings.TrimSpace(resp.SessionID) == "" {
		return nil, errors.New("acp session/new returned empty sessionId")
	}

	c.mu.Lock()
	c.sessionID = resp.SessionID
	c.modes = resp.Modes
	c.models = resp.Models
	c.configOptions = resp.ConfigOptions
	c.mu.Unlock()
	return &resp, nil
}

// LoadSession calls `session/load` (v1) or `session/resume` (v2) ONLY if advertised by the agent.
func (c *Client) LoadSession(ctx context.Context, sessionID, cwd string, mcpServers []MCPServer) (*LoadSessionResponse, error) {
	if !c.CanLoadSession() {
		return nil, errors.New("acp agent does not advertise loadSession capability")
	}
	if mcpServers == nil {
		mcpServers = []MCPServer{}
	}
	method := MethodSessionLoad
	c.mu.RLock()
	gen := 1
	if c.initResp != nil && c.initResp.ProtocolGeneration == 2 {
		gen = 2
	}
	c.mu.RUnlock()
	if gen == 2 {
		method = MethodSessionResume
	}

	req := LoadSessionRequest{
		SessionID:  sessionID,
		Cwd:        cwd,
		MCPServers: mcpServers,
	}
	var resp LoadSessionResponse
	if err := c.transport.Call(ctx, method, req, &resp); err != nil {
		return nil, fmt.Errorf("acp %s: %w", method, err)
	}

	c.mu.Lock()
	c.sessionID = sessionID
	if resp.Modes != nil {
		c.modes = resp.Modes
	}
	if resp.Models != nil {
		c.models = resp.Models
	}
	if len(resp.ConfigOptions) > 0 {
		c.configOptions = resp.ConfigOptions
	}
	c.mu.Unlock()
	return &resp, nil
}

// ForkSession calls `session/fork` ONLY if advertised by the agent.
func (c *Client) ForkSession(ctx context.Context, sessionID, cwd string, mcpServers []MCPServer) (*ForkSessionResponse, error) {
	if !c.CanForkSession() {
		return nil, errors.New("acp agent does not advertise session/fork capability")
	}
	req := ForkSessionRequest{
		SessionID:  sessionID,
		Cwd:        cwd,
		MCPServers: mcpServers,
	}
	var resp ForkSessionResponse
	if err := c.transport.Call(ctx, MethodSessionFork, req, &resp); err != nil {
		return nil, fmt.Errorf("acp session/fork: %w", err)
	}
	if strings.TrimSpace(resp.SessionID) == "" {
		return nil, errors.New("acp session/fork returned empty sessionId")
	}
	c.mu.Lock()
	c.sessionID = resp.SessionID
	if resp.Modes != nil {
		c.modes = resp.Modes
	}
	if resp.Models != nil {
		c.models = resp.Models
	}
	if len(resp.ConfigOptions) > 0 {
		c.configOptions = resp.ConfigOptions
	}
	c.mu.Unlock()
	return &resp, nil
}

// SetMode applies a session mode lazily: if the agent has not advertised modes
// or does not offer modeID, it returns (false, nil) without failing.
func (c *Client) SetMode(ctx context.Context, sessionID, modeID string) (bool, error) {
	modeID = strings.TrimSpace(modeID)
	if modeID == "" {
		return false, nil
	}

	c.mu.RLock()
	configOpt := c.findConfigOptionByCategoryLocked("mode")
	modes := c.modes
	c.mu.RUnlock()

	// Prefer config option with category "mode" if advertised.
	if configOpt != nil {
		if !optionOffersValue(*configOpt, modeID) {
			return false, nil
		}
		if configOpt.CurrentStringValue() == modeID {
			return true, nil
		}
		if err := c.SetConfigOption(ctx, sessionID, configOpt.EffectiveID(), modeID); err != nil {
			return false, err
		}
		return true, nil
	}

	// Fall back to v1 session/set_mode only if the mode was advertised in modes.availableModes.
	if modes == nil || !modeStateOffers(modes, modeID) {
		return false, nil
	}
	if modes.CurrentModeID == modeID {
		return true, nil
	}

	req := SetSessionModeRequest{SessionID: sessionID, ModeID: modeID}
	var resp SetSessionModeResponse
	if err := c.transport.Call(ctx, MethodSessionSetMode, req, &resp); err != nil {
		// If agent reports method not found, degrade cleanly.
		var rpcErr *RPCError
		if errors.As(err, &rpcErr) && rpcErr.Code == ErrCodeMethodNotFound {
			return false, nil
		}
		return false, fmt.Errorf("acp session/set_mode: %w", err)
	}
	c.mu.Lock()
	if c.modes != nil {
		cp := *c.modes
		cp.CurrentModeID = modeID
		c.modes = &cp
	}
	c.mu.Unlock()
	return true, nil
}

// SetModel applies a model selection lazily:
// - Never sends the "Default" sentinel to the agent.
// - Never fails if the agent does not advertise models or does not offer modelID.
func (c *Client) SetModel(ctx context.Context, sessionID, modelID string) (bool, error) {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" || strings.EqualFold(modelID, DefaultModelSentinel) {
		return false, nil
	}

	c.mu.RLock()
	configOpt := c.findConfigOptionByCategoryLocked("model")
	models := c.models
	c.mu.RUnlock()

	// Prefer config option with category "model" if advertised.
	if configOpt != nil {
		if !optionOffersValue(*configOpt, modelID) {
			return false, nil
		}
		if configOpt.CurrentStringValue() == modelID {
			return true, nil
		}
		if err := c.SetConfigOption(ctx, sessionID, configOpt.EffectiveID(), modelID); err != nil {
			return false, err
		}
		return true, nil
	}

	// Fall back to legacy v1 session/set_model only if modelID was advertised.
	if models == nil || !modelStateOffers(models, modelID) {
		return false, nil
	}
	if models.CurrentModelID == modelID {
		return true, nil
	}

	req := SetSessionModelRequest{SessionID: sessionID, ModelID: modelID}
	var resp SetSessionModelResponse
	if err := c.transport.Call(ctx, MethodSessionSetModel, req, &resp); err != nil {
		var rpcErr *RPCError
		if errors.As(err, &rpcErr) && rpcErr.Code == ErrCodeMethodNotFound {
			return false, nil
		}
		return false, fmt.Errorf("acp session/set_model: %w", err)
	}
	c.mu.Lock()
	if c.models != nil {
		cp := *c.models
		cp.CurrentModelID = modelID
		c.models = &cp
	}
	c.mu.Unlock()
	return true, nil
}

// SetConfigOption calls `session/set_config_option` and updates cached config options.
func (c *Client) SetConfigOption(ctx context.Context, sessionID, configID string, value any) error {
	req := SetSessionConfigOptionRequest{
		SessionID: sessionID,
		ConfigID:  configID,
		Value:     value,
	}
	if _, ok := value.(bool); ok {
		req.Type = "boolean"
	}
	var resp SetSessionConfigOptionResponse
	if err := c.transport.Call(ctx, MethodSessionSetConfigOption, req, &resp); err != nil {
		return fmt.Errorf("acp session/set_config_option(%s): %w", configID, err)
	}
	if len(resp.ConfigOptions) > 0 {
		c.mu.Lock()
		c.configOptions = resp.ConfigOptions
		c.mu.Unlock()
	}
	return nil
}

func (c *Client) SetThoughtLevel(ctx context.Context, sessionID, level string) (bool, error) {
	trimmed := strings.TrimSpace(level)
	if trimmed == "" || strings.EqualFold(trimmed, DefaultModelSentinel) {
		return false, nil
	}

	c.mu.RLock()
	configOpt := c.findConfigOptionByCategoryLocked("thought_level")
	if configOpt == nil {
		configOpt = c.findConfigOptionByCategoryLocked("thinking")
	}
	c.mu.RUnlock()
	if configOpt == nil {
		return false, nil
	}

	if configOpt.Type == "boolean" {
		var boolVal bool
		switch strings.ToLower(trimmed) {
		case "true", "on", "1":
			boolVal = true
		case "false", "off", "0":
			boolVal = false
		default:
			return false, nil
		}
		return c.applyConfigOptionValue(ctx, sessionID, *configOpt, boolVal)
	}

	return c.applyConfigOptionValue(ctx, sessionID, *configOpt, trimmed)
}

func (c *Client) SetOption(ctx context.Context, sessionID, configID string, value any) (bool, error) {
	id := strings.TrimSpace(configID)
	if id == "" || value == nil {
		return false, nil
	}

	c.mu.RLock()
	var target *SessionConfigOption
	for i := range c.configOptions {
		if c.configOptions[i].EffectiveID() == id {
			opt := c.configOptions[i]
			target = &opt
			break
		}
	}
	c.mu.RUnlock()
	if target == nil {
		return false, nil
	}

	return c.applyConfigOptionValue(ctx, sessionID, *target, value)
}

func (c *Client) applyConfigOptionValue(ctx context.Context, sessionID string, opt SessionConfigOption, value any) (bool, error) {
	switch opt.Type {
	case "select":
		strVal, ok := value.(string)
		if !ok {
			return false, nil
		}
		trimmed := strings.TrimSpace(strVal)
		if trimmed == "" || strings.EqualFold(trimmed, DefaultModelSentinel) {
			return false, nil
		}
		if !optionOffersValue(opt, trimmed) {
			return false, nil
		}
		if opt.CurrentStringValue() == trimmed {
			return true, nil
		}
		if err := c.SetConfigOption(ctx, sessionID, opt.EffectiveID(), trimmed); err != nil {
			var rpcErr *RPCError
			if errors.As(err, &rpcErr) && rpcErr.Code == ErrCodeMethodNotFound {
				return false, nil
			}
			return false, err
		}
		return true, nil

	case "boolean":
		boolVal, ok := value.(bool)
		if !ok {
			return false, nil
		}
		if cur, hasCur := opt.CurrentBoolValue(); hasCur && cur == boolVal {
			return true, nil
		}
		if err := c.SetConfigOption(ctx, sessionID, opt.EffectiveID(), boolVal); err != nil {
			var rpcErr *RPCError
			if errors.As(err, &rpcErr) && rpcErr.Code == ErrCodeMethodNotFound {
				return false, nil
			}
			return false, err
		}
		return true, nil

	default:
		return false, nil
	}
}

// Prompt executes a `session/prompt` turn and returns its PromptResponse.
// It tracks prompt-active state so Cancel() is safely gated on an active prompt.
func (c *Client) Prompt(ctx context.Context, sessionID string, blocks []ContentBlock) (*PromptResponse, error) {
	c.promptMu.Lock()
	if c.promptActive {
		c.promptMu.Unlock()
		return nil, errors.New("acp prompt already active on this session")
	}
	c.promptActive = true
	c.promptSessionID = sessionID
	shouldCancelImmediately := c.cancelRequested
	c.cancelRequested = false
	c.promptMu.Unlock()

	defer func() {
		c.promptMu.Lock()
		c.promptActive = false
		c.promptSessionID = ""
		c.cancelRequested = false
		c.promptMu.Unlock()
		c.cancelAllPendingPermissions()
	}()

	if shouldCancelImmediately {
		return &PromptResponse{StopReason: StopReasonCancelled}, nil
	}

	req := PromptRequest{
		SessionID: sessionID,
		Prompt:    blocks,
	}
	var resp PromptResponse
	err := c.transport.Call(ctx, MethodSessionPrompt, req, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// Cancel sends `session/cancel` if a prompt is currently active.
// Per ACP spec, it also cancels any pending `session/request_permission` requests
// so the agent receives `{outcome: {outcome: "cancelled"}}` immediately.
// Returns true if a `session/cancel` notification was sent.
func (c *Client) Cancel(ctx context.Context, sessionID string) (bool, error) {
	c.promptMu.Lock()
	active := c.promptActive
	activeSess := c.promptSessionID
	if !active {
		// Gate cancellation on prompt active — never send spurious session/cancel when idle.
		c.promptMu.Unlock()
		return false, nil
	}
	c.promptMu.Unlock()

	if sessionID == "" {
		sessionID = activeSess
	}

	// Per ACP spec: when cancelling active work, respond to all pending permission
	// requests with `RequestPermissionOutcome::Cancelled`.
	c.cancelAllPendingPermissions()

	if err := c.transport.Notify(ctx, MethodSessionCancel, CancelNotification{SessionID: sessionID}); err != nil {
		return false, fmt.Errorf("acp session/cancel: %w", err)
	}
	return true, nil
}

// IsPromptActive reports whether a `session/prompt` request is currently in flight.
func (c *Client) IsPromptActive() bool {
	c.promptMu.Lock()
	defer c.promptMu.Unlock()
	return c.promptActive
}

// CurrentModes returns a snapshot of the agent's advertised modes.
func (c *Client) CurrentModes() *SessionModeState {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.modes == nil {
		return nil
	}
	cp := *c.modes
	cp.AvailableModes = append([]SessionMode(nil), c.modes.AvailableModes...)
	return &cp
}

// CurrentModels returns a snapshot of the agent's advertised models.
func (c *Client) CurrentModels() *SessionModelState {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.models == nil {
		return nil
	}
	cp := *c.models
	cp.AvailableModels = append([]ModelInfo(nil), c.models.AvailableModels...)
	return &cp
}

// CurrentConfigOptions returns a snapshot of the agent's advertised config options.
func (c *Client) CurrentConfigOptions() []SessionConfigOption {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]SessionConfigOption(nil), c.configOptions...)
}

// AvailableCommands returns a snapshot of the agent's advertised slash commands.
func (c *Client) AvailableCommands() []AvailableCommand {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]AvailableCommand(nil), c.availableCommands...)
}

func (c *Client) findConfigOptionByCategoryLocked(category string) *SessionConfigOption {
	for i := range c.configOptions {
		if c.configOptions[i].Category == category {
			opt := c.configOptions[i]
			return &opt
		}
	}
	return nil
}

func optionOffersValue(opt SessionConfigOption, value string) bool {
	if opt.Type != "select" {
		return false
	}
	for _, ch := range opt.SelectChoices() {
		if ch.Value == value {
			return true
		}
	}
	return false
}

func modeStateOffers(modes *SessionModeState, modeID string) bool {
	for _, m := range modes.AvailableModes {
		if m.ID == modeID {
			return true
		}
	}
	return false
}

func modelStateOffers(models *SessionModelState, modelID string) bool {
	for _, m := range models.AvailableModels {
		if m.ModelID == modelID {
			return true
		}
	}
	return false
}

func (c *Client) handleIncomingNotification(method string, params json.RawMessage) {
	if method != MethodSessionUpdate {
		return
	}
	var notif SessionNotification
	if err := json.Unmarshal(params, &notif); err != nil {
		// Drop undecodable notifications without terminating working sessions.
		return
	}
	update, err := ParseSessionUpdate(notif.Update)
	if err != nil {
		// Newer ACP specs may send unknown/unparseable update shapes; ignore safely.
		return
	}

	// Keep cached session metadata up to date from lazy updates.
	switch update.SessionUpdate {
	case "current_mode_update":
		if modeID := strings.TrimSpace(update.CurrentModeID); modeID != "" {
			c.mu.Lock()
			if c.modes != nil {
				cp := *c.modes
				cp.CurrentModeID = modeID
				c.modes = &cp
			} else {
				c.modes = &SessionModeState{CurrentModeID: modeID}
			}
			c.mu.Unlock()
		}
	case "config_option_update":
		c.mu.Lock()
		c.configOptions = update.ConfigOptions
		c.mu.Unlock()
	case "available_commands_update":
		c.mu.Lock()
		c.availableCommands = update.AvailableCommands
		c.mu.Unlock()
	}

	if c.opts.OnSessionUpdate != nil {
		c.opts.OnSessionUpdate(notif, update)
	}
}

func (c *Client) handleIncomingRequest(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
	switch method {
	case MethodSessionRequestPermission:
		var req RequestPermissionRequest
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, NewRPCError(ErrCodeInvalidParams, fmt.Sprintf("invalid permission request: %v", err))
		}
		if c.opts.OnPermission == nil {
			// Honest fallback: never auto-approve when no handler is registered.
			return CancelledPermissionResponse(), nil
		}
		permCtx, permCancel := context.WithCancel(ctx)
		permKey := fmt.Sprintf("perm-%p", &req)
		c.registerPendingPermission(permKey, permCancel)
		defer func() {
			c.unregisterPendingPermission(permKey)
			permCancel()
		}()
		resp, rpcErr := c.opts.OnPermission(permCtx, req)
		if rpcErr != nil {
			return nil, rpcErr
		}
		return resp, nil

	case MethodFSReadTextFile:
		caps := c.advertisedClientCapabilities()
		if c.opts.ClientFS == nil || caps.FS == nil || !caps.FS.ReadTextFile {
			return nil, NewRPCError(ErrCodeMethodNotFound, "fs/read_text_file capability not advertised")
		}
		var req ReadTextFileRequest
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, NewRPCError(ErrCodeInvalidParams, fmt.Sprintf("invalid fs/read_text_file params: %v", err))
		}
		return c.opts.ClientFS.ReadTextFile(req)

	case MethodFSWriteTextFile:
		caps := c.advertisedClientCapabilities()
		if c.opts.ClientFS == nil || caps.FS == nil || !caps.FS.WriteTextFile {
			return nil, NewRPCError(ErrCodeMethodNotFound, "fs/write_text_file capability not advertised")
		}
		var req WriteTextFileRequest
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, NewRPCError(ErrCodeInvalidParams, fmt.Sprintf("invalid fs/write_text_file params: %v", err))
		}
		return c.opts.ClientFS.WriteTextFile(req)

	default:
		// Honest non-advertisement for terminal/* and unknown methods.
		return nil, NewRPCError(ErrCodeMethodNotFound, fmt.Sprintf("method not found: %s", method))
	}
}

func (c *Client) handleTermination(err error) {
	c.cancelAllPendingPermissions()
	if c.opts.OnTermination != nil {
		c.opts.OnTermination(err)
	}
}

func (c *Client) registerPendingPermission(key string, cancel func()) {
	c.promptMu.Lock()
	c.pendingPermCancel[key] = cancel
	c.promptMu.Unlock()
}

func (c *Client) unregisterPendingPermission(key string) {
	c.promptMu.Lock()
	delete(c.pendingPermCancel, key)
	c.promptMu.Unlock()
}

func (c *Client) cancelAllPendingPermissions() {
	c.promptMu.Lock()
	cancels := make([]func(), 0, len(c.pendingPermCancel))
	for k, fn := range c.pendingPermCancel {
		cancels = append(cancels, fn)
		delete(c.pendingPermCancel, k)
	}
	c.promptMu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}
