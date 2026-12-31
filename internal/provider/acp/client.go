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
	"time"

	"github.com/tyk-swe/xocode/internal/buildinfo"
	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	DefaultModelSentinel = "Default"
	cancelWriteGrace     = 100 * time.Millisecond
	cancelNotifyTimeout  = 500 * time.Millisecond
)

type PermissionHandler func(ctx context.Context, req RequestPermissionRequest) (RequestPermissionResponse, *RPCError)
type SessionUpdateHandler func(notif SessionNotification, update *SessionUpdateEnvelope)

type ClientOptions struct {
	ClientInfo         Implementation
	ClientCapabilities *ClientCapabilities
	ClientFS           *ClientFS
	ClientTerminals    *ClientTerminals
	OnSessionUpdate    SessionUpdateHandler
	OnPermission       PermissionHandler
	OnTermination      TerminationHandler
}

type Client struct {
	transport *Transport
	opts      ClientOptions

	mu                      sync.RWMutex
	initResp                *InitializeResponse
	sessionID               string
	modes                   *SessionModeState
	models                  *SessionModelState
	configOptions           []SessionConfigOption
	customAgents            []customAgentDefinition
	availableCommands       []AvailableCommand
	modelSwitchRejected     bool
	configOptionUnsupported bool

	steerMu           sync.Mutex
	promptMu          sync.Mutex
	promptArmed       bool
	promptWriting     bool
	promptActive      bool
	promptSessionID   string
	cancelRequested   bool
	writeCancel       context.CancelFunc
	writeDone         chan struct{}
	pendingPermCancel map[string]func()
}

func NewClient(transport *Transport, opts ClientOptions) *Client {
	if opts.ClientInfo.Name == "" {
		opts.ClientInfo = Implementation{Name: "xocode", Version: buildinfo.Current().Version}
	}
	c := &Client{
		transport:         transport,
		opts:              opts,
		pendingPermCancel: make(map[string]func()),
	}
	transport.SetHandlers(c.handleIncomingRequest, c.handleIncomingNotification, c.handleTermination)
	return c
}

func (c *Client) Start()                  { c.transport.Start() }
func (c *Client) Done() <-chan struct{}   { return c.transport.Done() }
func (c *Client) TerminationError() error { return c.transport.TerminationError() }

func (c *Client) Close() error {
	c.cancelAllPendingPermissions()
	c.closeTerminals()
	return c.transport.Close()
}

func (c *Client) closeTerminals() {
	if c.opts.ClientTerminals != nil {
		c.opts.ClientTerminals.CloseAll()
	}
}

func (c *Client) Initialize(ctx context.Context) (*InitializeResponse, error) {
	caps := c.advertisedClientCapabilities()
	raw, err := c.callInitialize(ctx, ProtocolVersionV2, caps)
	if err != nil && shouldFallbackToV1(err) {
		raw, err = c.callInitialize(ctx, ProtocolVersionV1, caps)
	}
	if err != nil {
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

func (c *Client) callInitialize(ctx context.Context, version int, caps *ClientCapabilities) (json.RawMessage, error) {
	req := InitializeRequest{
		ProtocolVersion:    version,
		ClientCapabilities: caps,
		ClientInfo:         &c.opts.ClientInfo,
	}
	var raw json.RawMessage
	if err := c.transport.Call(ctx, MethodInitialize, req, &raw); err != nil {
		return nil, err
	}
	return raw, nil
}

func shouldFallbackToV1(err error) bool {
	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) {
		return false
	}
	if rpcErr.Code == ErrCodeInvalidParams || rpcErr.Code == ErrCodeInvalidRequest {
		return true
	}
	lower := strings.ToLower(rpcErr.Message)
	return strings.Contains(lower, "protocol") || strings.Contains(lower, "version") || strings.Contains(lower, "unsupported")
}

func (c *Client) AuthMethods() []AuthMethod {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.initResp == nil || len(c.initResp.AuthMethods) == 0 {
		return nil
	}
	return slices.Clone(c.initResp.AuthMethods)
}

func (c *Client) Authenticate(ctx context.Context, methodID string) error {
	methods := c.AuthMethods()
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

func isMethodNotFound(err error) bool {
	var rpcErr *RPCError
	return errors.As(err, &rpcErr) && rpcErr.Code == ErrCodeMethodNotFound
}

func decodeAuthLoginResponse(raw json.RawMessage) AuthLoginResponse {
	if len(raw) == 0 || string(raw) == "null" {
		return AuthLoginResponse{}
	}
	var resp AuthLoginResponse
	_ = json.Unmarshal(raw, &resp)
	return resp
}

func (c *Client) AuthLogin(ctx context.Context, methodID string) (AuthLoginResponse, error) {
	c.mu.RLock()
	gen := 0
	var methods []AuthMethod
	if c.initResp != nil {
		gen = c.initResp.ProtocolGeneration
		methods = c.initResp.AuthMethods
	}
	c.mu.RUnlock()

	if methodID != "" && len(methods) > 0 && !slices.ContainsFunc(methods, func(m AuthMethod) bool { return m.EffectiveID() == methodID }) {
		ids := make([]string, len(methods))
		for i, m := range methods {
			ids[i] = m.EffectiveID()
		}
		return AuthLoginResponse{}, fmt.Errorf("acp authenticate: the agent offers no sign-in method %q (it offers %s)", methodID, strings.Join(ids, ", "))
	}

	req := AuthenticateRequest{MethodID: methodID}
	var raw json.RawMessage
	if gen == 2 || methodID == "" {
		err := c.transport.Call(ctx, MethodAuthLogin, req, &raw)
		if err == nil {
			return decodeAuthLoginResponse(raw), nil
		}
		if !isMethodNotFound(err) || methodID == "" {
			return AuthLoginResponse{}, fmt.Errorf("acp %s: %w", MethodAuthLogin, err)
		}
		if err := c.transport.Call(ctx, MethodAuthenticate, req, &raw); err != nil {
			return AuthLoginResponse{}, fmt.Errorf("acp %s %s: %w", MethodAuthenticate, methodID, err)
		}
		return decodeAuthLoginResponse(raw), nil
	}

	err := c.transport.Call(ctx, MethodAuthenticate, req, &raw)
	if err == nil {
		return decodeAuthLoginResponse(raw), nil
	}
	if !isMethodNotFound(err) {
		return AuthLoginResponse{}, fmt.Errorf("acp %s %s: %w", MethodAuthenticate, methodID, err)
	}
	if err := c.transport.Call(ctx, MethodAuthLogin, req, &raw); err != nil {
		return AuthLoginResponse{}, fmt.Errorf("acp %s %s: %w", MethodAuthLogin, methodID, err)
	}
	return decodeAuthLoginResponse(raw), nil
}

func (c *Client) AuthLogout(ctx context.Context) error {
	var raw json.RawMessage
	err := c.transport.Call(ctx, MethodAuthLogout, map[string]any{}, &raw)
	if err == nil {
		return nil
	}
	if !isMethodNotFound(err) {
		return fmt.Errorf("acp %s: %w", MethodAuthLogout, err)
	}
	if err := c.transport.Call(ctx, MethodLogoutV1, map[string]any{}, &raw); err != nil {
		return fmt.Errorf("acp %s: %w", MethodLogoutV1, err)
	}
	return nil
}

func (c *Client) advertisedClientCapabilities() *ClientCapabilities {
	if c.opts.ClientCapabilities != nil {
		cp := *c.opts.ClientCapabilities
		if c.opts.ClientFS == nil {
			cp.FS = nil
		}
		if c.opts.ClientTerminals == nil {
			cp.Terminal = false
		}
		return &cp
	}
	caps := &ClientCapabilities{}
	if c.opts.ClientFS != nil {
		caps.FS = &ClientFSCapabilities{ReadTextFile: true, WriteTextFile: true}
	}
	if c.opts.ClientTerminals != nil {
		caps.Terminal = true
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

func (c *Client) CanListSessions() bool {
	caps := c.AgentCapabilities()
	return caps.SessionCapabilities != nil && caps.SessionCapabilities.List != nil
}

func (c *Client) CanUseAdditionalDirectories() bool {
	caps := c.AgentCapabilities()
	return caps.SessionCapabilities != nil && caps.SessionCapabilities.AdditionalDirectories != nil
}

func canSteerPrompt(caps AgentCapabilities) bool {
	if caps.PromptCapabilities != nil && caps.PromptCapabilities.Steer {
		return true
	}
	return caps.SessionCapabilities != nil && caps.SessionCapabilities.Steer != nil
}

func (c *Client) CanSteerSession() bool {
	return canSteerPrompt(c.AgentCapabilities())
}

func (c *Client) SetCustomAgents(agents []customAgentDefinition) {
	c.mu.Lock()
	c.customAgents = slices.Clone(agents)
	c.configOptions = mergeCustomAgentConfigOption(c.configOptions, c.customAgents)
	c.mu.Unlock()
}

func (c *Client) ListSessions(ctx context.Context, cwd, cursor string) (*ListSessionsResponse, error) {
	if !c.CanListSessions() {
		return nil, errors.New("acp agent does not advertise session/list capability")
	}
	var resp ListSessionsResponse
	if err := c.transport.Call(ctx, MethodSessionList, ListSessionsRequest{Cwd: cwd, Cursor: cursor}, &resp); err != nil {
		return nil, fmt.Errorf("acp session/list: %w", err)
	}
	return &resp, nil
}

func (c *Client) recordSessionState(sessionID string, modes *SessionModeState, models *SessionModelState, opts []SessionConfigOption, overwrite bool) {
	c.mu.Lock()
	if sessionID != "" && sessionID != c.sessionID {
		c.modelSwitchRejected = false
	}
	c.sessionID = sessionID
	if overwrite || modes != nil {
		c.modes = modes
	}
	if overwrite || models != nil {
		c.models = models
	}
	if overwrite || len(opts) > 0 {
		c.configOptions = mergeCustomAgentConfigOption(opts, c.customAgents)
	} else if len(c.customAgents) > 0 {
		c.configOptions = mergeCustomAgentConfigOption(c.configOptions, c.customAgents)
	}
	c.mu.Unlock()
}

func (c *Client) NewSession(ctx context.Context, cwd string, mcpServers []MCPServer, additionalDirs ...string) (*NewSessionResponse, error) {
	if mcpServers == nil {
		mcpServers = []MCPServer{}
	}
	req := NewSessionRequest{Cwd: cwd, MCPServers: mcpServers}
	if len(additionalDirs) > 0 && c.CanUseAdditionalDirectories() {
		req.AdditionalDirectories = slices.Clone(additionalDirs)
	}
	var resp NewSessionResponse
	if err := c.transport.Call(ctx, MethodSessionNew, req, &resp); err != nil {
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

func (c *Client) trySetCategoryConfigOption(ctx context.Context, sessionID string, opt *SessionConfigOption, value string) (handled, applied bool, err error) {
	if opt == nil {
		return false, false, nil
	}
	c.mu.RLock()
	unsupported := c.configOptionUnsupported
	c.mu.RUnlock()
	if unsupported {
		return false, false, nil
	}
	if opt.CurrentStringValue() == value {
		return true, true, nil
	}
	if !optionOffersValue(*opt, value) {
		return true, false, nil
	}
	if err := c.SetConfigOption(ctx, sessionID, opt.EffectiveID(), value); err != nil {
		if isMethodNotFound(err) {
			return true, false, nil
		}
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
	configOpt := c.findConfigOptionByCategoryLocked("mode")
	c.mu.RUnlock()

	if handled, applied, err := c.trySetCategoryConfigOption(ctx, sessionID, configOpt, modeID); handled && (applied || err != nil) {
		return applied, err
	}
	return c.SetLegacyMode(ctx, sessionID, modeID)
}

func (c *Client) SetLegacyMode(ctx context.Context, sessionID, modeID string) (bool, error) {
	modeID = strings.TrimSpace(modeID)
	if modeID == "" {
		return false, nil
	}

	c.mu.RLock()
	modes := c.modes
	c.mu.RUnlock()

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
		if !applied && err == nil && configOpt != nil && optionOffersValue(*configOpt, modelID) {
			c.mu.Lock()
			c.modelSwitchRejected = true
			c.mu.Unlock()
		}
		return applied, err
	}
	if models != nil && strings.EqualFold(strings.TrimSpace(models.CurrentModelID), modelID) {
		return true, nil
	}
	if models == nil || !slices.ContainsFunc(models.AvailableModels, func(m ModelInfo) bool { return m.ModelID == modelID }) {
		return false, nil
	}

	var resp SetSessionModelResponse
	if err := c.transport.Call(ctx, MethodSessionSetModel, SetSessionModelRequest{SessionID: sessionID, ModelID: modelID}, &resp); err != nil {
		if isMethodNotFound(err) {
			c.mu.Lock()
			c.modelSwitchRejected = true
			c.mu.Unlock()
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
		if isMethodNotFound(err) {
			c.mu.Lock()
			c.configOptionUnsupported = true
			c.mu.Unlock()
		}
		return fmt.Errorf("acp session/set_config_option(%s): %w", configID, err)
	}
	c.mu.Lock()
	if len(resp.ConfigOptions) > 0 {
		hasConfigInResp := slices.ContainsFunc(resp.ConfigOptions, func(o SessionConfigOption) bool {
			return o.EffectiveID() == configID
		})
		c.configOptions = mergeCustomAgentConfigOption(resp.ConfigOptions, c.customAgents)
		if !hasConfigInResp {
			if rawVal, err := json.Marshal(value); err == nil {
				for i := range c.configOptions {
					if c.configOptions[i].EffectiveID() == configID {
						c.configOptions[i].CurrentValue = rawVal
						break
					}
				}
			}
		}
	} else if rawVal, err := json.Marshal(value); err == nil {
		for i := range c.configOptions {
			if c.configOptions[i].EffectiveID() == configID {
				c.configOptions[i].CurrentValue = rawVal
				break
			}
		}
	}
	c.mu.Unlock()
	return nil
}

func (c *Client) SetThoughtLevel(ctx context.Context, sessionID, level string) (bool, error) {
	trimmed := strings.TrimSpace(level)
	if trimmed == "" {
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
		if trimmed == "" || !optionOffersValue(opt, trimmed) {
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

func (c *Client) ArmPrompt(sessionID string) {
	c.promptMu.Lock()
	c.promptArmed = true
	c.promptSessionID = sessionID
	c.cancelRequested = false
	c.promptMu.Unlock()
}

func (c *Client) Prompt(ctx context.Context, sessionID string, blocks []ContentBlock) (*PromptResponse, error) {
	c.promptMu.Lock()
	if c.promptActive || c.promptWriting {
		c.promptMu.Unlock()
		return nil, errors.New("acp prompt already active on this session")
	}
	shouldCancelImmediately := c.cancelRequested
	c.promptArmed = false
	c.cancelRequested = false
	if shouldCancelImmediately {
		c.promptSessionID = ""
		cancels := c.detachPendingPermissionsLocked()
		c.promptMu.Unlock()
		for _, fn := range cancels {
			fn()
		}
		return &PromptResponse{StopReason: StopReasonCancelled}, nil
	}
	writeCtx, writeCancel := context.WithCancel(ctx)
	writeDone := make(chan struct{})
	c.promptWriting = true
	c.promptSessionID = sessionID
	c.writeCancel = writeCancel
	c.writeDone = writeDone
	c.promptMu.Unlock()

	call, err := c.transport.StartCall(writeCtx, MethodSessionPrompt, PromptRequest{SessionID: sessionID, Prompt: blocks})

	c.promptMu.Lock()
	writeCancel()
	c.promptWriting = false
	c.writeCancel = nil
	c.writeDone = nil
	cancelDuringWrite := c.cancelRequested
	c.cancelRequested = false
	if err != nil {
		c.promptSessionID = ""
		cancels := c.detachPendingPermissionsLocked()
		c.promptMu.Unlock()
		for _, fn := range cancels {
			fn()
		}
		if cancelDuringWrite {
			_ = c.transport.Close()
			close(writeDone)
			return nil, provider.ErrSessionStopped
		}
		close(writeDone)
		return nil, err
	}
	c.promptActive = true
	c.promptSessionID = sessionID
	c.promptMu.Unlock()

	defer func() {
		c.promptMu.Lock()
		c.promptActive = false
		c.promptArmed = false
		c.promptSessionID = ""
		c.cancelRequested = false
		cancels := c.detachPendingPermissionsLocked()
		c.promptMu.Unlock()
		for _, fn := range cancels {
			fn()
		}
	}()

	if cancelDuringWrite {
		c.cancelAllPendingPermissions()
		notifyCtx, notifyCancel := context.WithTimeout(ctx, cancelNotifyTimeout)
		notifyErr := c.transport.Notify(notifyCtx, MethodSessionCancel, CancelNotification{SessionID: sessionID})
		notifyCancel()
		if notifyErr != nil {
			_ = c.transport.Close()
			close(writeDone)
			return nil, provider.ErrSessionStopped
		}
	}
	close(writeDone)

	var resp PromptResponse
	if err := call.Wait(ctx, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) SteerPrompt(ctx context.Context, sessionID string, blocks []ContentBlock) error {
	if !c.CanSteerSession() {
		return provider.ErrSteerUnsupported
	}
	c.steerMu.Lock()
	defer c.steerMu.Unlock()

	for {
		c.promptMu.Lock()
		if c.promptWriting && c.writeDone != nil {
			wd := c.writeDone
			c.promptMu.Unlock()
			select {
			case <-wd:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if !c.promptActive || c.cancelRequested || (c.promptSessionID != "" && sessionID != "" && c.promptSessionID != sessionID) {
			c.promptMu.Unlock()
			return provider.ErrSteerDeclined
		}
		c.promptMu.Unlock()
		break
	}

	var raw json.RawMessage
	if err := c.transport.Call(ctx, MethodSessionPrompt, PromptRequest{SessionID: sessionID, Prompt: blocks}, &raw); err != nil {
		return err
	}
	return nil
}

func (c *Client) Cancel(ctx context.Context, sessionID string) (bool, error) {
	c.promptMu.Lock()
	if c.promptWriting {
		c.cancelRequested = true
		wc, wd := c.writeCancel, c.writeDone
		cancels := c.detachPendingPermissionsLocked()
		c.promptMu.Unlock()
		for _, fn := range cancels {
			fn()
		}
		timer := time.NewTimer(cancelWriteGrace)
		select {
		case <-wd:
			timer.Stop()
			return true, nil
		case <-ctx.Done():
			timer.Stop()
			if wc != nil {
				wc()
			}
			return false, ctx.Err()
		case <-timer.C:
		}
		if wc != nil {
			wc()
		}
		select {
		case <-wd:
			return true, nil
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	active, armed, activeSess := c.promptActive, c.promptArmed, c.promptSessionID
	if !active && armed {
		c.cancelRequested = true
		cancels := c.detachPendingPermissionsLocked()
		c.promptMu.Unlock()
		for _, fn := range cancels {
			fn()
		}
		return true, nil
	}
	if !active {
		c.promptMu.Unlock()
		return false, nil
	}
	targetSess := cmp.Or(sessionID, activeSess)
	cancels := c.detachPendingPermissionsLocked()
	c.promptMu.Unlock()
	for _, fn := range cancels {
		fn()
	}
	notifyCtx, notifyCancel := context.WithTimeout(ctx, cancelNotifyTimeout)
	err := c.transport.Notify(notifyCtx, MethodSessionCancel, CancelNotification{SessionID: targetSess})
	notifyCancel()
	if err != nil {
		_ = c.transport.Close()
		return false, fmt.Errorf("acp session/cancel: %w", err)
	}
	return true, nil
}

func (c *Client) ModelConfigOptionID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if opt := c.findConfigOptionByCategoryLocked("model"); opt != nil {
		return strings.TrimSpace(opt.EffectiveID())
	}
	return ""
}

func (c *Client) CurrentModelID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if opt := c.findConfigOptionByCategoryLocked("model"); opt != nil {
		if v := strings.TrimSpace(opt.CurrentStringValue()); v != "" {
			return v
		}
	}
	if c.models != nil {
		return strings.TrimSpace(c.models.CurrentModelID)
	}
	return ""
}

func (c *Client) SupportsModelSwitching() (known bool, supported bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.modelSwitchRejected {
		return true, false
	}
	if opt := c.findConfigOptionByCategoryLocked("model"); opt != nil {
		return true, opt.Type == "select" && len(opt.SelectChoices()) > 1
	}
	if c.models != nil {
		return true, len(c.models.AvailableModels) > 1
	}
	return false, false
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

	c.mu.RLock()
	activeSessID := c.sessionID
	c.mu.RUnlock()
	foreignSession := notif.SessionID != "" && activeSessID != "" && notif.SessionID != activeSessID

	if !foreignSession {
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
			c.configOptions = mergeCustomAgentConfigOption(update.ConfigOptions, c.customAgents)
			c.mu.Unlock()
		case "available_commands_update":
			c.mu.Lock()
			c.availableCommands = update.AvailableCommands
			c.mu.Unlock()
		}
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

	case MethodTerminalCreate:
		if !c.terminalCapabilityEnabled() {
			return nil, NewRPCError(ErrCodeMethodNotFound, "terminal/create capability not advertised")
		}
		var req TerminalCreateRequest
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, NewRPCError(ErrCodeInvalidParams, fmt.Sprintf("invalid terminal/create params: %v", err))
		}
		return c.opts.ClientTerminals.Create(req)

	case MethodTerminalOutput:
		if !c.terminalCapabilityEnabled() {
			return nil, NewRPCError(ErrCodeMethodNotFound, "terminal/output capability not advertised")
		}
		var req TerminalOutputRequest
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, NewRPCError(ErrCodeInvalidParams, fmt.Sprintf("invalid terminal/output params: %v", err))
		}
		return c.opts.ClientTerminals.Output(req)

	case MethodTerminalWaitForExit:
		if !c.terminalCapabilityEnabled() {
			return nil, NewRPCError(ErrCodeMethodNotFound, "terminal/wait_for_exit capability not advertised")
		}
		var req TerminalWaitForExitRequest
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, NewRPCError(ErrCodeInvalidParams, fmt.Sprintf("invalid terminal/wait_for_exit params: %v", err))
		}
		return c.opts.ClientTerminals.WaitForExit(ctx, req)

	case MethodTerminalKill:
		if !c.terminalCapabilityEnabled() {
			return nil, NewRPCError(ErrCodeMethodNotFound, "terminal/kill capability not advertised")
		}
		var req TerminalKillRequest
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, NewRPCError(ErrCodeInvalidParams, fmt.Sprintf("invalid terminal/kill params: %v", err))
		}
		return c.opts.ClientTerminals.Kill(req)

	case MethodTerminalRelease:
		if !c.terminalCapabilityEnabled() {
			return nil, NewRPCError(ErrCodeMethodNotFound, "terminal/release capability not advertised")
		}
		var req TerminalReleaseRequest
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, NewRPCError(ErrCodeInvalidParams, fmt.Sprintf("invalid terminal/release params: %v", err))
		}
		return c.opts.ClientTerminals.Release(req)

	default:
		return nil, NewRPCError(ErrCodeMethodNotFound, fmt.Sprintf("method not found: %s", method))
	}
}

func (c *Client) terminalCapabilityEnabled() bool {
	caps := c.advertisedClientCapabilities()
	return c.opts.ClientTerminals != nil && caps != nil && caps.Terminal
}

func (c *Client) handleTermination(err error) {
	c.cancelAllPendingPermissions()
	c.closeTerminals()
	if c.opts.OnTermination != nil {
		c.opts.OnTermination(err)
	}
}

func (c *Client) detachPendingPermissionsLocked() []func() {
	if len(c.pendingPermCancel) == 0 {
		return nil
	}
	cancels := make([]func(), 0, len(c.pendingPermCancel))
	for k, fn := range c.pendingPermCancel {
		cancels = append(cancels, fn)
		delete(c.pendingPermCancel, k)
	}
	return cancels
}

func (c *Client) cancelAllPendingPermissions() {
	c.promptMu.Lock()
	cancels := c.detachPendingPermissionsLocked()
	c.promptMu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}
