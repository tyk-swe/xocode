package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

const DefaultModelSentinel = "Default"

const defaultReplayIdleGap = 2 * time.Second

type PermissionHandler func(ctx context.Context, req RequestPermissionRequest) (RequestPermissionResponse, *RPCError)
type ElicitationHandler func(ctx context.Context, req CreateElicitationRequest) (CreateElicitationResponse, *RPCError)
type SessionUpdateHandler func(notif SessionNotification, update *SessionUpdateEnvelope)
type ExtRequestHandler func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError)
type ExtNotificationHandler func(method string, params json.RawMessage)

type ClientOptions struct {
	ClientInfo              Implementation
	ClientCapabilities      *ClientCapabilities
	InitializeMeta          map[string]any
	AllowTerminalCapability bool
	ClientFS                *ClientFS
	TransformSessionUpdate  func(SessionNotification, *SessionUpdateEnvelope) (SessionNotification, *SessionUpdateEnvelope)
	OnSessionUpdate         SessionUpdateHandler
	OnPermission            PermissionHandler
	OnElicitation           ElicitationHandler
	OnExtRequest            ExtRequestHandler
	OnExtNotification       ExtNotificationHandler
	OnTermination           TerminationHandler
}

type SessionSetupOptions struct {
	Cwd                   string
	MCPServers            []MCPServer
	AdditionalDirectories []string
	Meta                  map[string]any
	ResumeMethod          string // "", "load", "resume"
	ReplayFrom            any
	ReplayIdleReadiness   bool
	ReplayIdleGap         time.Duration
}

type PromptOptions struct {
	Meta                  map[string]any
	AllowConcurrentPrompt bool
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

	replayMu       sync.Mutex
	replayActivity chan struct{}

	promptMu          sync.Mutex
	promptActive      bool
	activePrompts     int
	promptSessionID   string
	cancelRequested   bool
	pendingPermCancel map[string]func()
}

func NewClient(transport *Transport, opts ClientOptions) *Client {
	if opts.ClientInfo.Name == "" {
		opts.ClientInfo = Implementation{Name: DefaultClientName, Version: DefaultClientVersion}
	}
	c := &Client{
		transport:         transport,
		opts:              opts,
		pendingPermCancel: make(map[string]func()),
	}
	transport.SetHandlers(c.handleIncomingRequest, c.handleIncomingNotification, c.handleTermination)
	return c
}

func (c *Client) Start() {
	c.transport.Start()
}

func (c *Client) Close() error {
	c.cancelAllPendingPermissions()
	return c.transport.Close()
}

func (c *Client) Done() <-chan struct{} {
	return c.transport.Done()
}

func (c *Client) ProtocolGeneration() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.initResp != nil && c.initResp.ProtocolGeneration > 0 {
		return c.initResp.ProtocolGeneration
	}
	return ProtocolVersionV1
}

func (c *Client) Initialize(ctx context.Context) (*InitializeResponse, error) {
	caps := c.advertisedClientCapabilities()
	req := ToNegotiatingInitializeRequest(c.opts.ClientInfo, caps, c.opts.InitializeMeta)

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

func (c *Client) Authenticate(ctx context.Context, methodID string, meta map[string]any) error {
	req := AuthenticateRequest{
		MethodID: methodID,
		Meta:     meta,
	}
	if err := c.transport.Call(ctx, MethodAuthenticate, req, nil); err != nil {
		return fmt.Errorf("acp authenticate: %w", err)
	}
	return nil
}

func (c *Client) advertisedClientCapabilities() *ClientCapabilities {
	if c.opts.ClientCapabilities != nil {
		cp := *c.opts.ClientCapabilities
		if c.opts.ClientFS == nil {
			cp.FS = nil
		}
		if !c.opts.AllowTerminalCapability {
			cp.Terminal = false
		}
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
	if c.opts.OnElicitation != nil {
		caps.Elicitation = &ClientElicitationCapabilities{
			Form: map[string]any{},
		}
	}
	return caps
}

func (c *Client) InitializeResponse() *InitializeResponse {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.initResp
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
	if caps.LoadSession {
		return true
	}
	return caps.SessionCapabilities != nil && caps.SessionCapabilities.Resume != nil
}

func (c *Client) CanForkSession() bool {
	caps := c.AgentCapabilities()
	return caps.SessionCapabilities != nil && caps.SessionCapabilities.Fork != nil
}

func (c *Client) prepareMCPServers(servers []MCPServer) []MCPServer {
	if c.ProtocolGeneration() == ProtocolVersionV2 {
		return ToV2MCPServers(servers)
	}
	if servers == nil {
		return []MCPServer{}
	}
	return servers
}

func (c *Client) NewSession(ctx context.Context, cwd string, mcpServers []MCPServer) (*NewSessionResponse, error) {
	return c.NewSessionWithOptions(ctx, SessionSetupOptions{
		Cwd:        cwd,
		MCPServers: mcpServers,
	})
}

func (c *Client) NewSessionWithOptions(ctx context.Context, opts SessionSetupOptions) (*NewSessionResponse, error) {
	req := NewSessionRequest{
		Cwd:                   opts.Cwd,
		MCPServers:            c.prepareMCPServers(opts.MCPServers),
		AdditionalDirectories: opts.AdditionalDirectories,
		Meta:                  opts.Meta,
	}
	var resp NewSessionResponse
	if err := c.transport.Call(ctx, MethodSessionNew, req, &resp); err != nil {
		return nil, fmt.Errorf("acp session/new: %w", err)
	}
	if strings.TrimSpace(resp.SessionID) == "" {
		return nil, errors.New("acp session/new returned empty sessionId")
	}

	c.normalizeConfigOptions(resp.ConfigOptions)
	c.mu.Lock()
	c.sessionID = resp.SessionID
	c.modes = resp.Modes
	c.models = resp.Models
	c.configOptions = resp.ConfigOptions
	c.mu.Unlock()
	return &resp, nil
}

func (c *Client) LoadSession(ctx context.Context, sessionID, cwd string, mcpServers []MCPServer) (*LoadSessionResponse, error) {
	return c.LoadSessionWithOptions(ctx, sessionID, SessionSetupOptions{
		Cwd:        cwd,
		MCPServers: mcpServers,
	})
}

func (c *Client) LoadSessionWithOptions(ctx context.Context, sessionID string, opts SessionSetupOptions) (*LoadSessionResponse, error) {
	if !c.CanLoadSession() && opts.ResumeMethod == "" {
		return nil, errors.New("acp agent does not advertise loadSession capability")
	}
	method := MethodSessionLoad
	switch opts.ResumeMethod {
	case "resume":
		method = MethodSessionResume
	case "load":
		method = MethodSessionLoad
	default:
		if c.ProtocolGeneration() == ProtocolVersionV2 {
			method = MethodSessionResume
		}
	}

	req := LoadSessionRequest{
		SessionID:             sessionID,
		Cwd:                   opts.Cwd,
		MCPServers:            c.prepareMCPServers(opts.MCPServers),
		AdditionalDirectories: opts.AdditionalDirectories,
		ReplayFrom:            opts.ReplayFrom,
		Meta:                  opts.Meta,
	}

	if !opts.ReplayIdleReadiness {
		var resp LoadSessionResponse
		if err := c.transport.Call(ctx, method, req, &resp); err != nil {
			return nil, fmt.Errorf("acp %s: %w", method, err)
		}
		c.applyLoadSessionResponse(sessionID, &resp)
		return &resp, nil
	}

	idleGap := opts.ReplayIdleGap
	if idleGap <= 0 {
		idleGap = defaultReplayIdleGap
	}

	activityCh := make(chan struct{}, 1)
	c.replayMu.Lock()
	c.replayActivity = activityCh
	c.replayMu.Unlock()
	defer func() {
		c.replayMu.Lock()
		if c.replayActivity == activityCh {
			c.replayActivity = nil
		}
		c.replayMu.Unlock()
	}()

	type loadResult struct {
		resp LoadSessionResponse
		err  error
	}
	doneCh := make(chan loadResult, 1)
	go func() {
		var resp LoadSessionResponse
		err := c.transport.Call(context.Background(), method, req, &resp)
		if err == nil {
			c.applyLoadSessionResponse(sessionID, &resp)
		}
		doneCh <- loadResult{resp: resp, err: err}
	}()

	sawReplay := false
	var idleTimer *time.Timer
	var idleCh <-chan time.Time
	defer func() {
		if idleTimer != nil {
			idleTimer.Stop()
		}
	}()

	for {
		select {
		case res := <-doneCh:
			if res.err != nil {
				return nil, fmt.Errorf("acp %s: %w", method, res.err)
			}
			return &res.resp, nil
		case <-activityCh:
			sawReplay = true
			if idleTimer == nil {
				idleTimer = time.NewTimer(idleGap)
				idleCh = idleTimer.C
			} else {
				if !idleTimer.Stop() {
					select {
					case <-idleTimer.C:
					default:
					}
				}
				idleTimer.Reset(idleGap)
			}
		case <-idleCh:
			if sawReplay {
				c.mu.Lock()
				c.sessionID = sessionID
				c.mu.Unlock()
				return &LoadSessionResponse{}, nil
			}
		case <-ctx.Done():
			return nil, fmt.Errorf("acp %s: %w", method, ctx.Err())
		}
	}
}

func (c *Client) applyLoadSessionResponse(sessionID string, resp *LoadSessionResponse) {
	c.normalizeConfigOptions(resp.ConfigOptions)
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
}

func (c *Client) normalizeConfigOptions(opts []SessionConfigOption) {
	for i := range opts {
		if opts[i].ID == "" && opts[i].ConfigID != "" {
			opts[i].ID = opts[i].ConfigID
		}
	}
}

func (c *Client) ForkSession(ctx context.Context, sessionID, cwd string, mcpServers []MCPServer) (*ForkSessionResponse, error) {
	return c.ForkSessionWithOptions(ctx, sessionID, SessionSetupOptions{
		Cwd:        cwd,
		MCPServers: mcpServers,
	})
}

func (c *Client) ForkSessionWithOptions(ctx context.Context, sessionID string, opts SessionSetupOptions) (*ForkSessionResponse, error) {
	if !c.CanForkSession() {
		return nil, errors.New("acp agent does not advertise session/fork capability")
	}
	req := ForkSessionRequest{
		SessionID:             sessionID,
		Cwd:                   opts.Cwd,
		MCPServers:            c.prepareMCPServers(opts.MCPServers),
		AdditionalDirectories: opts.AdditionalDirectories,
		Meta:                  opts.Meta,
	}
	var resp ForkSessionResponse
	if err := c.transport.Call(ctx, MethodSessionFork, req, &resp); err != nil {
		return nil, fmt.Errorf("acp session/fork: %w", err)
	}
	if strings.TrimSpace(resp.SessionID) == "" {
		return nil, errors.New("acp session/fork returned empty sessionId")
	}
	c.normalizeConfigOptions(resp.ConfigOptions)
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

func (c *Client) SetMode(ctx context.Context, sessionID, modeID string) (bool, error) {
	modeID = strings.TrimSpace(modeID)
	if modeID == "" {
		return false, nil
	}

	c.mu.RLock()
	configOpt := c.findConfigOptionByCategoryLocked("mode")
	modes := c.modes
	c.mu.RUnlock()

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

	if modes == nil || !modeStateOffers(modes, modeID) {
		return false, nil
	}
	if modes.CurrentModeID == modeID {
		return true, nil
	}

	req := SetSessionModeRequest{SessionID: sessionID, ModeID: modeID}
	var resp SetSessionModeResponse
	if err := c.transport.Call(ctx, MethodSessionSetMode, req, &resp); err != nil {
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

func (c *Client) SetModel(ctx context.Context, sessionID, modelID string) (bool, error) {
	return c.SetModelWithOptions(ctx, sessionID, modelID, false, false)
}

func (c *Client) SetModelWithOptions(ctx context.Context, sessionID, modelID string, allowUnlisted, alwaysSet bool) (bool, error) {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" || strings.EqualFold(modelID, DefaultModelSentinel) {
		return false, nil
	}

	c.mu.RLock()
	configOpt := c.findConfigOptionByCategoryLocked("model")
	models := c.models
	c.mu.RUnlock()

	if configOpt != nil {
		if !allowUnlisted && !optionOffersValue(*configOpt, modelID) {
			return false, nil
		}
		if !alwaysSet && configOpt.CurrentStringValue() == modelID {
			return true, nil
		}
		if err := c.SetConfigOption(ctx, sessionID, configOpt.EffectiveID(), modelID); err != nil {
			return false, err
		}
		return true, nil
	}

	if models == nil || (!allowUnlisted && !modelStateOffers(models, modelID)) {
		return false, nil
	}
	if !alwaysSet && models.CurrentModelID == modelID {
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

func (c *Client) SetConfigOption(ctx context.Context, sessionID, configID string, value any) error {
	if s, ok := value.(string); ok {
		value = DecodeOptionValue(s)
	}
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
		c.normalizeConfigOptions(resp.ConfigOptions)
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
		return c.applyConfigOptionValue(ctx, sessionID, *configOpt, boolVal, false)
	}

	return c.applyConfigOptionValue(ctx, sessionID, *configOpt, trimmed, false)
}

func (c *Client) SetOption(ctx context.Context, sessionID, configID string, value any) (bool, error) {
	return c.SetOptionWithOptions(ctx, sessionID, configID, value, false)
}

func (c *Client) SetOptionWithOptions(ctx context.Context, sessionID, configID string, value any, allowUnlisted bool) (bool, error) {
	id := strings.TrimSpace(configID)
	if id == "" || value == nil {
		return false, nil
	}
	if id == SessionModeOptionID {
		if s, ok := value.(string); ok {
			return c.SetMode(ctx, sessionID, DecodeOptionValue(s))
		}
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

	return c.applyConfigOptionValue(ctx, sessionID, *target, value, allowUnlisted)
}

func (c *Client) applyConfigOptionValue(ctx context.Context, sessionID string, opt SessionConfigOption, value any, allowUnlisted bool) (bool, error) {
	switch opt.Type {
	case "select":
		strVal, ok := value.(string)
		if !ok {
			return false, nil
		}
		decoded := DecodeOptionValue(strVal)
		trimmed := strings.TrimSpace(decoded)
		if decoded != "" && strings.EqualFold(trimmed, DefaultModelSentinel) {
			return false, nil
		}
		if decoded == "" && strVal != EmptyOptionValue {
			return false, nil
		}
		if !allowUnlisted && !optionOffersValue(opt, decoded) {
			return false, nil
		}
		if opt.CurrentStringValue() == decoded {
			return true, nil
		}
		if err := c.SetConfigOption(ctx, sessionID, opt.EffectiveID(), decoded); err != nil {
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

func (c *Client) Prompt(ctx context.Context, sessionID string, blocks []ContentBlock) (*PromptResponse, error) {
	return c.PromptWithOptions(ctx, sessionID, blocks, PromptOptions{})
}

func (c *Client) PromptWithOptions(ctx context.Context, sessionID string, blocks []ContentBlock, opts PromptOptions) (*PromptResponse, error) {
	c.promptMu.Lock()
	if c.promptActive && !opts.AllowConcurrentPrompt {
		c.promptMu.Unlock()
		return nil, errors.New("acp prompt already active on this session")
	}
	c.activePrompts++
	c.promptActive = true
	c.promptSessionID = sessionID
	shouldCancelImmediately := c.cancelRequested && !opts.AllowConcurrentPrompt
	c.cancelRequested = false
	c.promptMu.Unlock()

	defer func() {
		c.promptMu.Lock()
		c.activePrompts--
		if c.activePrompts <= 0 {
			c.activePrompts = 0
			c.promptActive = false
			c.promptSessionID = ""
			c.cancelRequested = false
		}
		stillActive := c.promptActive
		c.promptMu.Unlock()
		if !stillActive {
			c.cancelAllPendingPermissions()
		}
	}()

	if shouldCancelImmediately {
		return &PromptResponse{StopReason: StopReasonCancelled}, nil
	}

	req := PromptRequest{
		SessionID: sessionID,
		Prompt:    blocks,
		Meta:      opts.Meta,
	}
	var resp PromptResponse
	err := c.transport.Call(ctx, MethodSessionPrompt, req, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) Cancel(ctx context.Context, sessionID string) (bool, error) {
	return c.CancelWithMeta(ctx, sessionID, nil)
}

func (c *Client) CancelWithMeta(ctx context.Context, sessionID string, meta map[string]any) (bool, error) {
	c.promptMu.Lock()
	active := c.promptActive
	activeSess := c.promptSessionID
	if !active {
		c.promptMu.Unlock()
		return false, nil
	}
	c.promptMu.Unlock()

	if sessionID == "" {
		sessionID = activeSess
	}

	c.cancelAllPendingPermissions()

	if err := c.transport.Notify(ctx, MethodSessionCancel, CancelNotification{SessionID: sessionID, Meta: meta}); err != nil {
		return false, fmt.Errorf("acp session/cancel: %w", err)
	}
	return true, nil
}

func (c *Client) CallExt(ctx context.Context, method string, params any, out any) error {
	return c.transport.Call(ctx, method, params, out)
}

func (c *Client) NotifyExt(ctx context.Context, method string, params any) error {
	return c.transport.Notify(ctx, method, params)
}

func (c *Client) IsPromptActive() bool {
	c.promptMu.Lock()
	defer c.promptMu.Unlock()
	return c.promptActive
}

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

func (c *Client) CurrentConfigOptions() []SessionConfigOption {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]SessionConfigOption(nil), c.configOptions...)
}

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

func (c *Client) signalReplayActivity() {
	c.replayMu.Lock()
	ch := c.replayActivity
	c.replayMu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (c *Client) handleIncomingNotification(method string, params json.RawMessage) {
	if method != MethodSessionUpdate {
		if c.opts.OnExtNotification != nil {
			c.opts.OnExtNotification(method, params)
		}
		return
	}
	var notif SessionNotification
	if err := json.Unmarshal(params, &notif); err != nil {
		return
	}
	update, err := ParseSessionUpdate(notif.Update)
	if err != nil {
		return
	}
	if c.opts.TransformSessionUpdate != nil {
		notif, update = c.opts.TransformSessionUpdate(notif, update)
		if update == nil {
			return
		}
	}

	c.signalReplayActivity()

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
		c.normalizeConfigOptions(update.ConfigOptions)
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
		req, err := NormalizePermissionRequest(params, RequestIDFromContext(ctx))
		if err != nil {
			return nil, NewRPCError(ErrCodeInvalidParams, fmt.Sprintf("invalid permission request: %v", err))
		}
		if c.opts.OnPermission == nil {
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

	case MethodSessionElicitation, MethodElicitationCreate:
		var req CreateElicitationRequest
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, NewRPCError(ErrCodeInvalidParams, fmt.Sprintf("invalid elicitation request: %v", err))
		}
		if c.opts.OnElicitation == nil {
			return CreateElicitationResponse{Action: "decline"}, nil
		}
		elicCtx, elicCancel := context.WithCancel(ctx)
		elicKey := fmt.Sprintf("elic-%p", &req)
		c.registerPendingPermission(elicKey, elicCancel)
		defer func() {
			c.unregisterPendingPermission(elicKey)
			elicCancel()
		}()
		resp, rpcErr := c.opts.OnElicitation(elicCtx, req)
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
		if c.opts.OnExtRequest != nil {
			return c.opts.OnExtRequest(ctx, method, params)
		}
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
