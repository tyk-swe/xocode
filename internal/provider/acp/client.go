package acp

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
)

const DefaultModelSentinel = "Default"

type PermissionHandler func(ctx context.Context, req RequestPermissionRequest) (RequestPermissionResponse, *RPCError)
type SessionUpdateHandler func(notif SessionNotification, update *SessionUpdateEnvelope)

type ClientOptions struct {
	ClientInfo         Implementation
	ClientCapabilities *ClientCapabilities
	ClientFS           *ClientFS
	OnSessionUpdate    SessionUpdateHandler
	OnPermission       PermissionHandler
	OnTermination      TerminationHandler
}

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

	promptMu          sync.Mutex
	promptActive      bool
	promptSessionID   string
	cancelRequested   bool
	pendingPermCancel map[string]func()
}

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

func (c *Client) Start()                { c.transport.Start() }
func (c *Client) Done() <-chan struct{} { return c.transport.Done() }

func (c *Client) Close() error {
	c.cancelAllPendingPermissions()
	return c.transport.Close()
}

func (c *Client) Initialize(ctx context.Context) (*InitializeResponse, error) {
	req := InitializeRequest{
		ProtocolVersion:    ProtocolVersionV1,
		ClientCapabilities: c.advertisedClientCapabilities(),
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

func (c *Client) Authenticate(ctx context.Context, methodID string) error {
	c.mu.RLock()
	var methods []AuthMethod
	if c.initResp != nil {
		methods = c.initResp.AuthMethods
	}
	c.mu.RUnlock()
	if !slices.ContainsFunc(methods, func(m AuthMethod) bool { return m.EffectiveID() == methodID }) {
		ids := make([]string, len(methods))
		for i, m := range methods {
			ids[i] = m.EffectiveID()
		}
		return fmt.Errorf("acp authenticate: the agent offers no sign-in method %q (it offers %s)", methodID, cmp.Or(strings.Join(ids, ", "), "none"))
	}
	var raw json.RawMessage
	if err := c.transport.Call(ctx, MethodAuthenticate, AuthenticateRequest{MethodID: methodID}, &raw); err != nil {
		return fmt.Errorf("acp authenticate %s: %w", methodID, err)
	}
	return nil
}

func (c *Client) advertisedClientCapabilities() *ClientCapabilities {
	if c.opts.ClientCapabilities != nil {
		cp := *c.opts.ClientCapabilities
		if c.opts.ClientFS == nil {
			cp.FS = nil
		}
		cp.Terminal = false
		return &cp
	}
	caps := &ClientCapabilities{}
	if c.opts.ClientFS != nil {
		caps.FS = &ClientFSCapabilities{ReadTextFile: true, WriteTextFile: true}
	}
	return caps
}

func (c *Client) AgentCapabilities() AgentCapabilities {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.initResp == nil || c.initResp.AgentCapabilities == nil {
		return AgentCapabilities{}
	}
	return *c.initResp.AgentCapabilities
}

func (c *Client) CanLoadSession() bool {
	caps := c.AgentCapabilities()
	return caps.LoadSession || (caps.SessionCapabilities != nil && caps.SessionCapabilities.Resume != nil)
}

func (c *Client) CanForkSession() bool {
	caps := c.AgentCapabilities()
	return caps.SessionCapabilities != nil && caps.SessionCapabilities.Fork != nil
}

func (c *Client) recordSessionState(sessionID string, modes *SessionModeState, models *SessionModelState, opts []SessionConfigOption, overwrite bool) {
	c.mu.Lock()
	c.sessionID = sessionID
	if overwrite || modes != nil {
		c.modes = modes
	}
	if overwrite || models != nil {
		c.models = models
	}
	if overwrite || len(opts) > 0 {
		c.configOptions = opts
	}
	c.mu.Unlock()
}

func (c *Client) NewSession(ctx context.Context, cwd string, mcpServers []MCPServer) (*NewSessionResponse, error) {
	if mcpServers == nil {
		mcpServers = []MCPServer{}
	}
	var resp NewSessionResponse
	if err := c.transport.Call(ctx, MethodSessionNew, NewSessionRequest{Cwd: cwd, MCPServers: mcpServers}, &resp); err != nil {
		return nil, fmt.Errorf("acp session/new: %w", err)
	}
	if strings.TrimSpace(resp.SessionID) == "" {
		return nil, errors.New("acp session/new returned empty sessionId")
	}
	c.recordSessionState(resp.SessionID, resp.Modes, resp.Models, resp.ConfigOptions, true)
	return &resp, nil
}

func (c *Client) LoadSession(ctx context.Context, sessionID, cwd string, mcpServers []MCPServer) (*LoadSessionResponse, error) {
	if !c.CanLoadSession() {
		return nil, errors.New("acp agent does not advertise loadSession capability")
	}
	if mcpServers == nil {
		mcpServers = []MCPServer{}
	}
	caps := c.AgentCapabilities()
	method := MethodSessionLoad
	c.mu.RLock()
	gen := 0
	if c.initResp != nil {
		gen = c.initResp.ProtocolGeneration
	}
	c.mu.RUnlock()
	if gen == 2 || (!caps.LoadSession && caps.SessionCapabilities != nil && caps.SessionCapabilities.Resume != nil) {
		method = MethodSessionResume
	}

	var resp LoadSessionResponse
	if err := c.transport.Call(ctx, method, LoadSessionRequest{SessionID: sessionID, Cwd: cwd, MCPServers: mcpServers}, &resp); err != nil {
		return nil, fmt.Errorf("acp %s: %w", method, err)
	}
	c.recordSessionState(sessionID, resp.Modes, resp.Models, resp.ConfigOptions, false)
	return &resp, nil
}

func (c *Client) ForkSession(ctx context.Context, sessionID, cwd string, mcpServers []MCPServer) (*ForkSessionResponse, error) {
	if !c.CanForkSession() {
		return nil, errors.New("acp agent does not advertise session/fork capability")
	}
	var resp ForkSessionResponse
	if err := c.transport.Call(ctx, MethodSessionFork, ForkSessionRequest{SessionID: sessionID, Cwd: cwd, MCPServers: mcpServers}, &resp); err != nil {
		return nil, fmt.Errorf("acp session/fork: %w", err)
	}
	if strings.TrimSpace(resp.SessionID) == "" {
		return nil, errors.New("acp session/fork returned empty sessionId")
	}
	c.recordSessionState(resp.SessionID, resp.Modes, resp.Models, resp.ConfigOptions, false)
	return &resp, nil
}

func isMethodNotFound(err error) bool {
	var rpcErr *RPCError
	return errors.As(err, &rpcErr) && rpcErr.Code == ErrCodeMethodNotFound
}

func (c *Client) trySetCategoryConfigOption(ctx context.Context, sessionID string, opt *SessionConfigOption, value string) (handled, applied bool, err error) {
	if opt == nil {
		return false, false, nil
	}
	if !optionOffersValue(*opt, value) {
		return true, false, nil
	}
	if opt.CurrentStringValue() == value {
		return true, true, nil
	}
	if err := c.SetConfigOption(ctx, sessionID, opt.EffectiveID(), value); err != nil {
		return true, false, err
	}
	return true, true, nil
}

func (c *Client) SetMode(ctx context.Context, sessionID, modeID string) (bool, error) {
	modeID = strings.TrimSpace(modeID)
	if modeID == "" {
		return false, nil
	}

	c.mu.RLock()
	configOpt, modes := c.findConfigOptionByCategoryLocked("mode"), c.modes
	c.mu.RUnlock()

	if handled, applied, err := c.trySetCategoryConfigOption(ctx, sessionID, configOpt, modeID); handled {
		return applied, err
	}
	if modes == nil || !slices.ContainsFunc(modes.AvailableModes, func(m SessionMode) bool { return m.ID == modeID }) {
		return false, nil
	}
	if modes.CurrentModeID == modeID {
		return true, nil
	}

	var resp SetSessionModeResponse
	if err := c.transport.Call(ctx, MethodSessionSetMode, SetSessionModeRequest{SessionID: sessionID, ModeID: modeID}, &resp); err != nil {
		if isMethodNotFound(err) {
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

func (c *Client) SetModel(ctx context.Context, sessionID, modelID string) (bool, error) {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" || strings.EqualFold(modelID, DefaultModelSentinel) {
		return false, nil
	}

	c.mu.RLock()
	configOpt, models := c.findConfigOptionByCategoryLocked("model"), c.models
	c.mu.RUnlock()

	if handled, applied, err := c.trySetCategoryConfigOption(ctx, sessionID, configOpt, modelID); handled {
		return applied, err
	}
	if models == nil || !slices.ContainsFunc(models.AvailableModels, func(m ModelInfo) bool { return m.ModelID == modelID }) {
		return false, nil
	}
	if models.CurrentModelID == modelID {
		return true, nil
	}

	var resp SetSessionModelResponse
	if err := c.transport.Call(ctx, MethodSessionSetModel, SetSessionModelRequest{SessionID: sessionID, ModelID: modelID}, &resp); err != nil {
		if isMethodNotFound(err) {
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

func (c *Client) SetConfigOption(ctx context.Context, sessionID, configID string, value any) error {
	req := SetSessionConfigOptionRequest{SessionID: sessionID, ConfigID: configID, Value: value}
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
		switch strings.ToLower(trimmed) {
		case "true", "on", "1":
			return c.applyConfigOptionValue(ctx, sessionID, *configOpt, true)
		case "false", "off", "0":
			return c.applyConfigOptionValue(ctx, sessionID, *configOpt, false)
		default:
			return false, nil
		}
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
	var sendVal any
	switch opt.Type {
	case "select":
		strVal, ok := value.(string)
		if !ok {
			return false, nil
		}
		trimmed := strings.TrimSpace(strVal)
		if trimmed == "" || strings.EqualFold(trimmed, DefaultModelSentinel) || !optionOffersValue(opt, trimmed) {
			return false, nil
		}
		if opt.CurrentStringValue() == trimmed {
			return true, nil
		}
		sendVal = trimmed
	case "boolean":
		boolVal, ok := value.(bool)
		if !ok {
			return false, nil
		}
		if cur, hasCur := opt.CurrentBoolValue(); hasCur && cur == boolVal {
			return true, nil
		}
		sendVal = boolVal
	default:
		return false, nil
	}

	if err := c.SetConfigOption(ctx, sessionID, opt.EffectiveID(), sendVal); err != nil {
		if isMethodNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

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

	var resp PromptResponse
	if err := c.transport.Call(ctx, MethodSessionPrompt, PromptRequest{SessionID: sessionID, Prompt: blocks}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) Cancel(ctx context.Context, sessionID string) (bool, error) {
	c.promptMu.Lock()
	active, activeSess := c.promptActive, c.promptSessionID
	c.promptMu.Unlock()
	if !active {
		return false, nil
	}
	if sessionID == "" {
		sessionID = activeSess
	}

	c.cancelAllPendingPermissions()
	if err := c.transport.Notify(ctx, MethodSessionCancel, CancelNotification{SessionID: sessionID}); err != nil {
		return false, fmt.Errorf("acp session/cancel: %w", err)
	}
	return true, nil
}

func (c *Client) CurrentModes() *SessionModeState {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.modes == nil {
		return nil
	}
	cp := *c.modes
	cp.AvailableModes = slices.Clone(c.modes.AvailableModes)
	return &cp
}

func (c *Client) CurrentModels() *SessionModelState {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.models == nil {
		return nil
	}
	cp := *c.models
	cp.AvailableModels = slices.Clone(c.models.AvailableModels)
	return &cp
}

func (c *Client) CurrentConfigOptions() []SessionConfigOption {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return slices.Clone(c.configOptions)
}

func (c *Client) AvailableCommands() []AvailableCommand {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return slices.Clone(c.availableCommands)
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
	return slices.ContainsFunc(opt.SelectChoices(), func(ch SessionConfigSelectOption) bool { return ch.Value == value })
}

func (c *Client) handleIncomingNotification(method string, params json.RawMessage) {
	if method != MethodSessionUpdate {
		return
	}
	var notif SessionNotification
	if json.Unmarshal(params, &notif) != nil {
		return
	}
	update, err := ParseSessionUpdate(notif.Update)
	if err != nil {
		return
	}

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
			return CancelledPermissionResponse(), nil
		}
		permCtx, permCancel := context.WithCancel(ctx)
		permKey := fmt.Sprintf("perm-%p", &req)
		c.promptMu.Lock()
		c.pendingPermCancel[permKey] = permCancel
		c.promptMu.Unlock()
		defer func() {
			c.promptMu.Lock()
			delete(c.pendingPermCancel, permKey)
			c.promptMu.Unlock()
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
		return nil, NewRPCError(ErrCodeMethodNotFound, fmt.Sprintf("method not found: %s", method))
	}
}

func (c *Client) handleTermination(err error) {
	c.cancelAllPendingPermissions()
	if c.opts.OnTermination != nil {
		c.opts.OnTermination(err)
	}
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
