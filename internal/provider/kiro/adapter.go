package kiro

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/acp"
)

const (
	DefaultBinary        = "kiro-cli"
	DefaultDisplayName   = "Kiro"
	AutopilotConfigID    = "autopilot"
	ModelConfigID        = "model"
	EffortConfigID       = "effortLevel"
	AgentConfigID        = "mode"
	DefaultModelSlug     = "default"
	FallbackDefaultModel = "auto"
	ConfigTemplateMethod = "_kiro/config/template"
	CompactMethod        = "_kiro/session/compact"
	SteerMethod          = "_session/steer"
	CloudConfigToolID    = "fetch_cloud_config"
	EnvAPIKey            = "KIRO_API_KEY"
	ProbeClientName      = "t3-code-provider-probe"

	DefaultCancelHoldBound  = 2 * time.Second
	DefaultModelAdvertBound = 2 * time.Second

	steeringNotePrefix = "[STEERING steer-"
)

var (
	ACPArgs = []string{"acp", "--agent-engine=v3", "--auth-method=cli"}

	SupportedRuntimeModes = []domain.RuntimeMode{
		domain.RuntimeModeApprovalRequired,
		domain.RuntimeModeFullAccess,
	}
)

type Config struct {
	InstanceID       domain.ProviderInstanceID
	DisplayName      string
	BinaryPath       string
	Env              map[string]string
	DefaultModel     string
	CustomModels     []string
	Workdir          string
	HomeDir          string
	ProbeTimeout     time.Duration
	CancelHoldBound  time.Duration
	ModelAdvertBound time.Duration
}

type Adapter struct {
	*acp.Adapter
	cfg Config

	mu               sync.RWMutex
	defaultModelID   string
	sessions         map[string]*sessionTracker
	configWaiters    map[string][]chan struct{}
	cloudConfigTools map[string]struct{}
	steeringFilters  map[string]*steeringNoteState
}

type sessionTracker struct {
	mu                sync.Mutex
	session           *acp.Session
	promptStartedCh   chan struct{}
	promptStartedOnce sync.Once
	turnMessageIDs    map[domain.ProviderTurnID]string
	lastUserMessageID string
	pendingSteers     map[string]struct{}
}

type steeringNoteState struct {
	held   string
	inNote bool
}

type Session struct {
	*acp.Session
	adapter *Adapter
	tracker *sessionTracker

	mu             sync.Mutex
	registeredIDs  map[string]struct{}
	activeNativeID string
}

var (
	_ provider.ProviderAdapter      = (*Adapter)(nil)
	_ provider.ModelDiscoverer      = (*Adapter)(nil)
	_ provider.CompatibilityChecker = (*Adapter)(nil)
	_ provider.SessionHandle        = (*Session)(nil)
	_ provider.ModelApplier         = (*Session)(nil)
	_ provider.ThreadCompactor      = (*Session)(nil)
)

func NewAdapter(cfg Config) *Adapter {
	normalized := normalizeConfig(cfg)
	acpCfg := acp.Config{
		InstanceID:   normalized.InstanceID,
		DisplayName:  normalized.DisplayName,
		Command:      normalized.BinaryPath,
		Args:         append([]string(nil), ACPArgs...),
		Env:          cloneStringMap(normalized.Env),
		DefaultModel: normalized.DefaultModel,
		Models:       append([]string(nil), normalized.CustomModels...),
		Workdir:      normalized.Workdir,
	}
	a := &Adapter{
		cfg:              normalized,
		defaultModelID:   FallbackDefaultModel,
		sessions:         make(map[string]*sessionTracker),
		configWaiters:    make(map[string][]chan struct{}),
		cloudConfigTools: make(map[string]struct{}),
		steeringFilters:  make(map[string]*steeringNoteState),
	}
	a.Adapter = acp.NewFlavorAdapter(acpCfg, a.buildFlavor())
	return a
}

func NewAdapterFromConfig(instanceID domain.ProviderInstanceID, cfg config.ProviderInstanceConfig) *Adapter {
	bin := strings.TrimSpace(cfg.BinaryPath)
	if bin == "" {
		bin = strings.TrimSpace(cfg.Command)
	}
	env := cloneStringMap(cfg.Env)
	if strings.TrimSpace(cfg.APIKey) != "" {
		if env == nil {
			env = make(map[string]string, 1)
		}
		if _, exists := env[EnvAPIKey]; !exists {
			env[EnvAPIKey] = strings.TrimSpace(cfg.APIKey)
		}
	}
	return NewAdapter(Config{
		InstanceID:   instanceID,
		DisplayName:  cfg.DisplayName,
		BinaryPath:   bin,
		Env:          env,
		DefaultModel: cfg.DefaultModel,
		CustomModels: append([]string(nil), cfg.Models...),
		Workdir:      cfg.Workdir,
	})
}

func normalizeConfig(cfg Config) Config {
	out := cfg
	if out.InstanceID == "" {
		out.InstanceID = domain.DefaultInstanceIDForDriver(domain.DriverKiro)
	}
	if strings.TrimSpace(out.DisplayName) == "" {
		out.DisplayName = DefaultDisplayName
	}
	if strings.TrimSpace(out.BinaryPath) == "" {
		out.BinaryPath = DefaultBinary
	} else {
		out.BinaryPath = expandHomePath(out.BinaryPath, out.HomeDir)
	}
	out.Env = cloneStringMap(cfg.Env)
	out.CustomModels = append([]string(nil), cfg.CustomModels...)
	if out.CancelHoldBound <= 0 {
		out.CancelHoldBound = DefaultCancelHoldBound
	}
	if out.ModelAdvertBound <= 0 {
		out.ModelAdvertBound = DefaultModelAdvertBound
	}
	return out
}

func Capabilities() domain.ProviderCapabilities {
	caps := acp.DefaultV2Capabilities()
	caps.Sessions.SupportsModelSwitchInSession = true
	caps.Threads.CanForkThread = true
	caps.Threads.CanForkFromTurn = true
	caps.Threads.CanRollbackThread = true
	caps.Turns.SupportsActiveSteering = true
	caps.Turns.ActiveSteeringInterruptsTools = false
	caps.Turns.ActiveSteeringAcceptsAttachments = false
	caps.Tools.SupportsMCPTools = true
	caps.Subagents.SupportsSubagents = true
	caps.Subagents.EmitsSubagentLifecycle = true
	caps.Checkpointing.ProviderRollbackReturnsSnapshot = true
	caps.RuntimePolicy.SupportedRuntimeModes = append([]domain.RuntimeMode(nil), SupportedRuntimeModes...)
	return caps
}

func BuildSpawnSpec(binaryPath, cwd string, env map[string]string) acp.ProcessSpec {
	cmd := strings.TrimSpace(binaryPath)
	if cmd == "" {
		cmd = DefaultBinary
	}
	return acp.ProcessSpec{
		Command: cmd,
		Args:    append([]string(nil), ACPArgs...),
		Cwd:     cwd,
		Env:     cloneStringMap(env),
	}
}

func AutopilotValue(policy provider.RuntimePolicy) string {
	if policy.RuntimeMode == domain.RuntimeModeFullAccess &&
		policy.ApprovalPolicy == "" &&
		policy.SandboxPolicy == "" {
		return "on"
	}
	return "off"
}

func hasAllowOnceOption(options []acp.PermissionOption) bool {
	for _, opt := range options {
		if opt.Kind == acp.PermissionAllowOnce && strings.TrimSpace(opt.OptionID) != "" {
			return true
		}
	}
	return false
}

// Kiro's allow_always persists a consent rule for the workspace or wider, so policy
// auto-approval is refused whenever allow_once is absent.
func PermissionDisposition(policy acp.PolicyContext, req acp.RequestPermissionRequest) acp.PermissionDisposition {
	disp := acp.EvaluateClientPermissionDisposition(policy, req)
	if disp == acp.DispositionAllow && !hasAllowOnceOption(req.Options) {
		return acp.DispositionAsk
	}
	return disp
}

func AnswerablePermissionOptions(req acp.RequestPermissionRequest) []acp.PermissionOption {
	offersOnce := hasAllowOnceOption(req.Options)
	filtered := make([]acp.PermissionOption, 0, len(req.Options))
	for _, opt := range req.Options {
		if strings.TrimSpace(opt.OptionID) == "" {
			continue
		}
		switch opt.Kind {
		case acp.PermissionAllowOnce:
			filtered = append(filtered, opt)
		case acp.PermissionAllowAlways:
			if !offersOnce {
				filtered = append(filtered, opt)
			}
		case acp.PermissionRejectOnce:
			filtered = append(filtered, opt)
		}
	}
	return filtered
}

func ApprovalOptions(req acp.RequestPermissionRequest) []domain.ApprovalOption {
	has := func(kind acp.PermissionOptionKind) bool {
		for _, opt := range req.Options {
			if opt.Kind == kind && strings.TrimSpace(opt.OptionID) != "" {
				return true
			}
		}
		return false
	}
	var opts []domain.ApprovalOption
	if has(acp.PermissionAllowOnce) {
		opts = append(opts, domain.ApprovalOption{Decision: domain.ApprovalAccept, Label: "Allow once"})
	} else if has(acp.PermissionAllowAlways) {
		opts = append(opts, domain.ApprovalOption{Decision: domain.ApprovalAcceptForSession, Label: "Always allow"})
	}
	if has(acp.PermissionRejectOnce) {
		opts = append(opts, domain.ApprovalOption{Decision: domain.ApprovalDecline, Label: "Deny"})
	}
	opts = append(opts, domain.ApprovalOption{Decision: domain.ApprovalCancel, Label: "Cancel"})
	return opts
}

func IsPromptActivity(upd *acp.SessionUpdateEnvelope) bool {
	if upd == nil {
		return false
	}
	switch upd.SessionUpdate {
	case "agent_message_chunk", "agent_message",
		"agent_thought_chunk", "agent_thought",
		"tool_call", "tool_call_update", "tool_call_content_chunk",
		"plan_update":
		return true
	case "session_info_update":
		return kiroMetaString(upd.Meta, "kind") == "turn_start"
	default:
		return false
	}
}

func SupportsCompactExtension(initResp *acp.InitializeResponse) bool {
	if initResp == nil || initResp.AgentCapabilities == nil || initResp.AgentCapabilities.Meta == nil {
		return false
	}
	kiroObj, ok := initResp.AgentCapabilities.Meta["kiro"].(map[string]any)
	if !ok {
		return false
	}
	methods, ok := kiroObj["extensionMethods"].([]any)
	if !ok {
		return false
	}
	for _, entry := range methods {
		if s, ok := entry.(string); ok && s == CompactMethod {
			return true
		}
	}
	return false
}

func SupportsForkFromTurn(initResp *acp.InitializeResponse) bool {
	if initResp == nil || initResp.AgentCapabilities == nil ||
		initResp.AgentCapabilities.SessionCapabilities == nil ||
		initResp.AgentCapabilities.SessionCapabilities.Fork == nil {
		return false
	}
	metaObj, ok := initResp.AgentCapabilities.SessionCapabilities.Fork["_meta"].(map[string]any)
	if !ok {
		return false
	}
	kiroObj, ok := metaObj["kiro"].(map[string]any)
	if !ok {
		return false
	}
	supported, _ := kiroObj["messageId"].(bool)
	return supported
}

func (a *Adapter) buildFlavor() acp.Flavor {
	caps := Capabilities()
	return acp.Flavor{
		DriverKind:   domain.DriverKiro,
		Capabilities: &caps,
		ClientInfo:   &acp.Implementation{Name: acp.DefaultClientName, Version: acp.DefaultClientVersion},
		ClientCapabilities: &acp.ClientCapabilities{
			Elicitation: &acp.ClientElicitationCapabilities{Form: map[string]any{}},
			Meta: map[string]any{
				"kiro": map[string]any{
					"hooks": map[string]any{
						"enabled": true,
						"v2":      true,
					},
				},
			},
		},
		CancelBehavior:              acp.CancelBehaviorWaitForPrompt,
		AllowUnlistedModel:          true,
		RollbackByFreshSession:      true,
		CustomModels:                append([]string(nil), a.cfg.CustomModels...),
		UseClientPolicy:             true,
		PermissionDisposition:       PermissionDisposition,
		AnswerablePermissionOptions: AnswerablePermissionOptions,
		BuildSpawnSpec: func(_ context.Context, cfg acp.Config, input provider.OpenSessionInput) (acp.ProcessSpec, error) {
			return BuildSpawnSpec(cfg.Command, input.RuntimePolicy.Cwd, cfg.Env), nil
		},
		SessionConfigForPolicy: func(policy provider.RuntimePolicy) []acp.ConfigOptionAssignment {
			return []acp.ConfigOptionAssignment{{
				ID:    AutopilotConfigID,
				Value: AutopilotValue(policy),
			}}
		},
		ApplyModelSelection: func(ctx context.Context, s *acp.Session, nativeSessionID string, sel domain.ModelSelection) error {
			return a.applyModelSelection(ctx, s, nativeSessionID, sel)
		},
		CompactThread: func(ctx context.Context, s *acp.Session, pt domain.ProviderThread) error {
			return compactKiroSession(ctx, s, pt)
		},
		SteerTurn: func(ctx context.Context, s *acp.Session, input provider.SteerTurnInput) error {
			return a.steerKiroTurn(ctx, s, input)
		},
		IgnoreSessionUpdate: func(notif acp.SessionNotification, upd *acp.SessionUpdateEnvelope) bool {
			return a.shouldIgnoreCloudConfigUpdate(notif, upd)
		},
		TransformSessionUpdate: func(notif acp.SessionNotification, upd *acp.SessionUpdateEnvelope) (acp.SessionNotification, *acp.SessionUpdateEnvelope) {
			return a.transformSessionUpdate(notif, upd)
		},
		Probe: func(ctx context.Context, _ acp.Config) provider.ProbeResult {
			return a.probe(ctx)
		},
	}
}

func (a *Adapter) OpenSession(ctx context.Context, input provider.OpenSessionInput) (provider.SessionHandle, error) {
	handle, err := a.Adapter.OpenSession(ctx, input)
	if err != nil {
		return nil, err
	}
	acpSess, ok := handle.(*acp.Session)
	if !ok {
		return handle, nil
	}
	return &Session{
		Session: acpSess,
		adapter: a,
		tracker: &sessionTracker{
			session:        acpSess,
			turnMessageIDs: make(map[domain.ProviderTurnID]string),
			pendingSteers:  make(map[string]struct{}),
		},
		registeredIDs: make(map[string]struct{}),
	}, nil
}

func (s *Session) registerNativeID(nativeID string) {
	if nativeID == "" {
		return
	}
	s.mu.Lock()
	s.activeNativeID = nativeID
	s.registeredIDs[nativeID] = struct{}{}
	s.mu.Unlock()

	s.adapter.mu.Lock()
	s.adapter.sessions[nativeID] = s.tracker
	s.adapter.mu.Unlock()
}

func (s *Session) EnsureThread(ctx context.Context, input provider.EnsureThreadInput) (domain.ProviderThread, error) {
	pt, err := s.Session.EnsureThread(ctx, input)
	if err != nil {
		return domain.ProviderThread{}, err
	}
	if pt.NativeThreadRef != nil {
		s.registerNativeID(pt.NativeThreadRef.NativeID)
	}
	return pt, nil
}

func (s *Session) ResumeThread(ctx context.Context, input provider.ResumeThreadInput) (domain.ProviderThread, error) {
	if input.ProviderThread.NativeThreadRef != nil {
		s.registerNativeID(input.ProviderThread.NativeThreadRef.NativeID)
	}
	pt, err := s.Session.ResumeThread(ctx, input)
	if err != nil {
		return domain.ProviderThread{}, err
	}
	if pt.NativeThreadRef != nil {
		s.registerNativeID(pt.NativeThreadRef.NativeID)
	}
	return pt, nil
}

func (s *Session) StartTurn(ctx context.Context, input provider.StartTurnInput) error {
	nativeID := s.NativeSessionID()
	if input.ProviderThread.NativeThreadRef != nil && input.ProviderThread.NativeThreadRef.NativeID != "" {
		nativeID = input.ProviderThread.NativeThreadRef.NativeID
	}
	s.registerNativeID(nativeID)

	s.tracker.mu.Lock()
	s.tracker.promptStartedCh = make(chan struct{})
	s.tracker.promptStartedOnce = sync.Once{}
	s.tracker.mu.Unlock()

	return s.Session.StartTurn(ctx, input)
}

// Kiro 2.27.1 can drop a cancel sent just after session/prompt before turn activity starts,
// so InterruptTurn holds briefly until prompt activity arrives or CancelHoldBound elapses.
func (s *Session) InterruptTurn(ctx context.Context, input provider.InterruptTurnInput) error {
	s.tracker.mu.Lock()
	startedCh := s.tracker.promptStartedCh
	s.tracker.mu.Unlock()

	if startedCh != nil {
		timer := time.NewTimer(s.adapter.cfg.CancelHoldBound)
		select {
		case <-startedCh:
			timer.Stop()
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
		}
	}
	return s.Session.InterruptTurn(ctx, input)
}

func (s *Session) ForkThread(ctx context.Context, input provider.ForkThreadInput) (domain.ProviderThread, error) {
	if input.ProviderTurnID == nil {
		pt, err := s.Session.ForkThread(ctx, input)
		if err == nil && pt.NativeThreadRef != nil {
			s.registerNativeID(pt.NativeThreadRef.NativeID)
		}
		return pt, err
	}

	client := s.Client()
	if client == nil {
		return domain.ProviderThread{}, provider.ErrSessionStopped
	}
	if !client.CanForkSession() || !SupportsForkFromTurn(s.InitializeResponse()) {
		return domain.ProviderThread{}, &provider.AdapterError{
			Driver:  domain.DriverKiro,
			Class:   domain.FailureClassValidationError,
			Message: "Kiro agent does not advertise fork-from-turn capability",
			Err:     provider.ErrForkUnsupported,
		}
	}
	if input.SourceProviderThread.NativeThreadRef == nil || input.SourceProviderThread.NativeThreadRef.NativeID == "" {
		return domain.ProviderThread{}, &provider.AdapterError{
			Driver:  domain.DriverKiro,
			Class:   domain.FailureClassValidationError,
			Message: "source Kiro thread missing native sessionId",
			Err:     provider.ErrForkUnsupported,
		}
	}

	messageID := s.resolveTurnMessageID(input)
	if messageID == "" {
		return domain.ProviderThread{}, &provider.AdapterError{
			Driver:  domain.DriverKiro,
			Class:   domain.FailureClassValidationError,
			Message: "source Kiro turn has no assigned userMessageId",
			Err:     provider.ErrForkUnsupported,
		}
	}

	policy := s.RuntimePolicy()
	if input.RuntimePolicy != nil {
		policy = *input.RuntimePolicy
	}
	cwd := policy.Cwd
	if cwd == "" {
		cwd = s.adapter.cfg.Workdir
	}

	resp, err := client.ForkSessionWithOptions(ctx, input.SourceProviderThread.NativeThreadRef.NativeID, acp.SessionSetupOptions{
		Cwd:        cwd,
		MCPServers: acp.SelectMCPServers(input.Tools, client.AgentCapabilities(), acp.MCPTransportOptions{}),
		Meta: map[string]any{
			"kiro": map[string]any{
				"messageId": messageID,
			},
		},
	})
	if err != nil {
		return domain.ProviderThread{}, &provider.AdapterError{
			Driver:              domain.DriverKiro,
			Class:               domain.FailureClassProviderError,
			Message:             fmt.Sprintf("kiro session/fork failed: %v", err),
			RefusedBeforePrompt: true,
			Err:                 err,
		}
	}

	s.registerNativeID(resp.SessionID)
	_, _ = client.SetOption(ctx, resp.SessionID, AutopilotConfigID, AutopilotValue(policy))
	if input.ModelSelection != nil {
		_ = s.adapter.applyModelSelection(ctx, s.Session, resp.SessionID, *input.ModelSelection)
	}

	now := time.Now().UTC()
	targetID := input.TargetThreadID
	pt := domain.ProviderThread{
		ID:                 domain.NewProviderThreadID(),
		Driver:             domain.DriverKiro,
		ProviderInstanceID: s.InstanceID(),
		ProviderSessionID:  ptrSessionID(s.SessionID()),
		AppThreadID:        &targetID,
		NativeThreadRef: &domain.ProviderRef{
			Driver:   domain.DriverKiro,
			NativeID: resp.SessionID,
			Strength: domain.NativeRefStrong,
		},
		Status: domain.ProviderThreadIdle,
		ForkedFrom: &domain.ProviderThreadForkOrigin{
			ProviderThreadID: input.SourceProviderThread.ID,
			ProviderTurnID:   input.ProviderTurnID,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	ptID := pt.ID
	ptCopy := pt
	s.Emit(provider.ProviderEvent{
		Type:             provider.EventThreadUpdated,
		ThreadID:         targetID,
		ProviderThreadID: &ptID,
		Timestamp:        now,
		ProviderThread:   &ptCopy,
	})
	return pt, nil
}

func (s *Session) resolveTurnMessageID(input provider.ForkThreadInput) string {
	if input.ProviderTurnID == nil {
		return ""
	}
	targetID := *input.ProviderTurnID
	for _, t := range input.SourceProviderTurns {
		if t.ID == targetID && t.NativeTurnRef != nil && strings.TrimSpace(t.NativeTurnRef.NativeID) != "" {
			return strings.TrimSpace(t.NativeTurnRef.NativeID)
		}
	}
	s.tracker.mu.Lock()
	defer s.tracker.mu.Unlock()
	if id := s.tracker.turnMessageIDs[targetID]; id != "" {
		return id
	}
	return s.tracker.lastUserMessageID
}

func (s *Session) Close(ctx context.Context) error {
	s.mu.Lock()
	ids := make([]string, 0, len(s.registeredIDs))
	for id := range s.registeredIDs {
		ids = append(ids, id)
	}
	s.mu.Unlock()

	s.adapter.mu.Lock()
	for _, id := range ids {
		delete(s.adapter.sessions, id)
		delete(s.adapter.steeringFilters, id)
	}
	s.adapter.mu.Unlock()

	return s.Session.Close(ctx)
}

func ptrSessionID(id domain.ProviderSessionID) *domain.ProviderSessionID {
	return &id
}

func (a *Adapter) applyModelSelection(ctx context.Context, s *acp.Session, nativeSessionID string, sel domain.ModelSelection) error {
	client := s.Client()
	if client == nil {
		return nil
	}

	agentSwitched, err := applyKiroAgent(ctx, client, nativeSessionID, sel)
	if err != nil {
		return err
	}

	appliedModel, wroteModel, err := a.applyKiroModel(ctx, client, nativeSessionID, sel, agentSwitched)
	if err != nil {
		return err
	}

	return a.applyKiroEffort(ctx, client, nativeSessionID, sel, appliedModel, wroteModel)
}

func applyKiroAgent(ctx context.Context, client *acp.Client, nativeSessionID string, sel domain.ModelSelection) (bool, error) {
	if len(sel.Options) == 0 {
		return false, nil
	}
	requested, ok := sel.Options[AgentConfigID].(string)
	if !ok {
		return false, nil
	}
	requested = strings.TrimSpace(requested)
	if requested == "" {
		return false, nil
	}
	agentOpt := findConfigOption(client.CurrentConfigOptions(), AgentConfigID)
	if agentOpt == nil || agentOpt.Type != "select" || agentOpt.CurrentStringValue() == requested {
		return false, nil
	}
	if !containsOptionValue(*agentOpt, requested) {
		return false, nil
	}
	if err := client.SetConfigOption(ctx, nativeSessionID, AgentConfigID, requested); err != nil {
		return false, err
	}
	return true, nil
}

func (a *Adapter) applyKiroModel(ctx context.Context, client *acp.Client, nativeSessionID string, sel domain.ModelSelection, agentSwitched bool) (string, bool, error) {
	modelOpt := findModelOption(client.CurrentConfigOptions())
	current := ""
	if modelOpt != nil && modelOpt.Type == "select" {
		current = modelOpt.CurrentStringValue()
	}

	selected := strings.TrimSpace(sel.Model)
	isDefault := selected == "" || strings.EqualFold(selected, DefaultModelSlug)
	if isDefault && (modelOpt == nil || modelOpt.Type != "select") && !agentSwitched {
		return current, false, nil
	}

	requested := selected
	if isDefault {
		a.mu.RLock()
		requested = a.defaultModelID
		a.mu.RUnlock()
		if requested == "" {
			requested = FallbackDefaultModel
		}
	}
	if requested == current {
		return current, false, nil
	}

	configID := ModelConfigID
	if modelOpt != nil && modelOpt.EffectiveID() != "" {
		configID = modelOpt.EffectiveID()
	}
	if err := client.SetConfigOption(ctx, nativeSessionID, configID, requested); err != nil {
		return "", false, err
	}
	return requested, true, nil
}

func (a *Adapter) applyKiroEffort(ctx context.Context, client *acp.Client, nativeSessionID string, sel domain.ModelSelection, appliedModel string, wroteModel bool) error {
	requested := extractKiroEffort(sel.Options)
	if requested == "" {
		return nil
	}

	opts := client.CurrentConfigOptions()
	if wroteModel && !modelOptionMatches(opts, appliedModel) {
		opts = a.waitForModelAdvert(ctx, client, nativeSessionID, appliedModel)
	}

	effortOpt := findConfigOption(opts, EffortConfigID)
	if effortOpt == nil || effortOpt.Type != "select" || !containsOptionValue(*effortOpt, requested) {
		return nil
	}
	if effortOpt.CurrentStringValue() == requested {
		return nil
	}
	if err := client.SetConfigOption(ctx, nativeSessionID, EffortConfigID, requested); err != nil {
		var rpcErr *acp.RPCError
		if errors.As(err, &rpcErr) {
			return nil
		}
		return err
	}
	return nil
}

func (a *Adapter) waitForModelAdvert(ctx context.Context, client *acp.Client, nativeSessionID, appliedModel string) []acp.SessionConfigOption {
	deadline := time.NewTimer(a.cfg.ModelAdvertBound)
	defer deadline.Stop()

	for {
		opts := client.CurrentConfigOptions()
		if modelOptionMatches(opts, appliedModel) {
			return opts
		}
		waitCh := make(chan struct{}, 1)
		a.mu.Lock()
		a.configWaiters[nativeSessionID] = append(a.configWaiters[nativeSessionID], waitCh)
		a.mu.Unlock()

		// Re-check after registering to avoid missing a notification that arrived right before Lock.
		if opts = client.CurrentConfigOptions(); modelOptionMatches(opts, appliedModel) {
			return opts
		}

		select {
		case <-waitCh:
		case <-deadline.C:
			return client.CurrentConfigOptions()
		case <-ctx.Done():
			return client.CurrentConfigOptions()
		}
	}
}

func modelOptionMatches(opts []acp.SessionConfigOption, appliedModel string) bool {
	if appliedModel == "" {
		return true
	}
	m := findModelOption(opts)
	return m != nil && m.Type == "select" && m.CurrentStringValue() == appliedModel
}

func extractKiroEffort(options map[string]any) string {
	if len(options) == 0 {
		return ""
	}
	for _, key := range []string{"reasoningEffort", EffortConfigID, "effort"} {
		if v, ok := options[key].(string); ok {
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func findModelOption(opts []acp.SessionConfigOption) *acp.SessionConfigOption {
	for i := range opts {
		if opts[i].EffectiveID() == ModelConfigID || strings.TrimSpace(opts[i].Category) == "model" {
			cp := opts[i]
			return &cp
		}
	}
	return nil
}

func findConfigOption(opts []acp.SessionConfigOption, id string) *acp.SessionConfigOption {
	for i := range opts {
		if opts[i].EffectiveID() == id {
			cp := opts[i]
			return &cp
		}
	}
	return nil
}

func containsOptionValue(opt acp.SessionConfigOption, target string) bool {
	for _, ch := range opt.SelectChoices() {
		if ch.Value == target {
			return true
		}
	}
	return false
}

func compactKiroSession(ctx context.Context, s *acp.Session, pt domain.ProviderThread) error {
	if !SupportsCompactExtension(s.InitializeResponse()) {
		return &provider.AdapterError{
			Driver:  domain.DriverKiro,
			Class:   domain.FailureClassValidationError,
			Message: "Kiro agent does not advertise _kiro/session/compact",
			Err:     provider.ErrUnsupported,
		}
	}
	client := s.Client()
	if client == nil {
		return provider.ErrSessionStopped
	}
	nativeID := s.NativeSessionID()
	if pt.NativeThreadRef != nil && pt.NativeThreadRef.NativeID != "" {
		nativeID = pt.NativeThreadRef.NativeID
	}
	var res struct {
		Success bool `json:"success"`
	}
	if err := client.CallExt(ctx, CompactMethod, map[string]any{"sessionId": nativeID}, &res); err != nil {
		return &provider.AdapterError{
			Driver:  domain.DriverKiro,
			Class:   domain.FailureClassProviderError,
			Message: fmt.Sprintf("Kiro compaction failed: %v", err),
			Err:     err,
		}
	}
	if !res.Success {
		return &provider.AdapterError{
			Driver:  domain.DriverKiro,
			Code:    fmt.Sprintf("%d", acp.ErrCodeInternalError),
			Class:   domain.FailureClassProviderError,
			Message: "Kiro could not compact the conversation.",
		}
	}
	return nil
}

func (a *Adapter) steerKiroTurn(ctx context.Context, s *acp.Session, input provider.SteerTurnInput) error {
	if len(input.Message.Attachments) > 0 {
		return &provider.AdapterError{
			Driver:  domain.DriverKiro,
			Class:   domain.FailureClassValidationError,
			Message: "Kiro _session/steer accepts text only",
			Err:     provider.ErrSteerDeclined,
		}
	}
	client := s.Client()
	if client == nil {
		return provider.ErrSessionStopped
	}
	turnCtx, active := s.ActiveTurnContext()
	if !active {
		return provider.ErrSteerDeclined
	}
	nativeID := turnCtx.NativeSessionID
	if input.ProviderThread.NativeThreadRef != nil && input.ProviderThread.NativeThreadRef.NativeID != "" {
		nativeID = input.ProviderThread.NativeThreadRef.NativeID
	}

	var res struct {
		Queued    bool   `json:"queued"`
		MessageID string `json:"messageId"`
	}
	if err := client.CallExt(ctx, SteerMethod, map[string]any{
		"sessionId": nativeID,
		"message":   input.Message.Text,
	}, &res); err != nil {
		return &provider.AdapterError{
			Driver:  domain.DriverKiro,
			Class:   domain.FailureClassProviderError,
			Message: fmt.Sprintf("Kiro steer failed: %v", err),
			Err:     err,
		}
	}
	if !res.Queued || strings.TrimSpace(res.MessageID) == "" {
		return &provider.AdapterError{
			Driver:  domain.DriverKiro,
			Code:    fmt.Sprintf("%d", acp.ErrCodeInternalError),
			Class:   domain.FailureClassProviderError,
			Message: "Kiro did not queue the steering message.",
			Err:     provider.ErrSteerDeclined,
		}
	}

	a.mu.RLock()
	tracker := a.sessions[nativeID]
	a.mu.RUnlock()
	if tracker != nil {
		tracker.mu.Lock()
		tracker.pendingSteers[res.MessageID] = struct{}{}
		tracker.mu.Unlock()
	}

	runID := turnCtx.RunID
	ptID := turnCtx.ProviderThreadID
	turnID := turnCtx.ProviderTurnID
	s.Emit(provider.ProviderEvent{
		Type:             provider.EventSteerUpdated,
		ThreadID:         turnCtx.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &turnID,
		SteerStatus:      "pending",
	})
	return nil
}

func (a *Adapter) shouldIgnoreCloudConfigUpdate(notif acp.SessionNotification, upd *acp.SessionUpdateEnvelope) bool {
	if upd == nil {
		return false
	}
	switch upd.SessionUpdate {
	case "tool_call", "tool_call_update", "tool_call_content_chunk":
	default:
		return false
	}
	key := notif.SessionID + "\n" + upd.ToolCallID
	toolID := kiroMetaString(upd.Meta, "toolId")

	a.mu.Lock()
	defer a.mu.Unlock()
	if toolID == CloudConfigToolID {
		a.cloudConfigTools[key] = struct{}{}
	} else if _, tracked := a.cloudConfigTools[key]; !tracked {
		return false
	}
	if upd.Status != nil {
		st := acp.NormalizeToolStatus(*upd.Status)
		if st == "completed" || st == "failed" {
			delete(a.cloudConfigTools, key)
		}
	}
	return true
}

func (a *Adapter) transformSessionUpdate(notif acp.SessionNotification, upd *acp.SessionUpdateEnvelope) (acp.SessionNotification, *acp.SessionUpdateEnvelope) {
	if upd == nil {
		return notif, upd
	}

	a.mu.RLock()
	tracker := a.sessions[notif.SessionID]
	a.mu.RUnlock()

	if tracker != nil && IsPromptActivity(upd) {
		tracker.mu.Lock()
		if tracker.promptStartedCh != nil {
			tracker.promptStartedOnce.Do(func() {
				close(tracker.promptStartedCh)
			})
		}
		tracker.mu.Unlock()
	}

	if upd.SessionUpdate == "config_option_update" {
		a.notifyConfigWaiters(notif.SessionID)
	}

	if upd.SessionUpdate == "session_info_update" {
		kind := kiroMetaString(upd.Meta, "kind")
		if tracker != nil {
			switch kind {
			case "user_message_id_assigned":
				if msgID := kiroMetaString(upd.Meta, "userMessageId"); msgID != "" {
					tracker.mu.Lock()
					tracker.lastUserMessageID = msgID
					if tc, active := tracker.session.ActiveTurnContext(); active {
						tracker.turnMessageIDs[tc.ProviderTurnID] = msgID
					}
					tracker.mu.Unlock()
				}
			case "steering_injected":
				if msgID := kiroMetaString(upd.Meta, "messageId"); msgID != "" {
					tracker.mu.Lock()
					_, wasPending := tracker.pendingSteers[msgID]
					delete(tracker.pendingSteers, msgID)
					tracker.mu.Unlock()
					if wasPending {
						if tc, active := tracker.session.ActiveTurnContext(); active {
							runID := tc.RunID
							ptID := tc.ProviderThreadID
							turnID := tc.ProviderTurnID
							tracker.session.Emit(provider.ProviderEvent{
								Type:             provider.EventSteerUpdated,
								ThreadID:         tc.ThreadID,
								RunID:            &runID,
								ProviderThreadID: &ptID,
								ProviderTurnID:   &turnID,
								SteerStatus:      "completed",
							})
						}
					}
				}
			}
		}
	}

	if subtaskID := kiroMetaString(upd.Meta, "agentSubtaskId"); subtaskID != "" && kiroMetaString(upd.Meta, "kind") != "agent-subtask" {
		notif.SessionID = subtaskID
	}

	upd = a.stripSteeringNote(notif.SessionID, upd)
	return notif, upd
}

func (a *Adapter) notifyConfigWaiters(sessionID string) {
	a.mu.Lock()
	waiters := a.configWaiters[sessionID]
	delete(a.configWaiters, sessionID)
	a.mu.Unlock()

	for _, ch := range waiters {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (a *Adapter) stripSteeringNote(sessionID string, upd *acp.SessionUpdateEnvelope) *acp.SessionUpdateEnvelope {
	a.mu.Lock()
	defer a.mu.Unlock()

	if upd.SessionUpdate == "session_info_update" {
		switch kiroMetaString(upd.Meta, "kind") {
		case "steering_injected":
			a.steeringFilters[sessionID] = &steeringNoteState{}
		case "steering_cleared":
			delete(a.steeringFilters, sessionID)
		}
		return upd
	}

	state, active := a.steeringFilters[sessionID]
	if !active || upd.SessionUpdate != "agent_message_chunk" || upd.Content == nil || upd.Content.Type != "text" {
		return upd
	}

	pending := state.held + upd.Content.Text
	state.held = ""
	var visible strings.Builder

	for len(pending) > 0 {
		if state.inNote {
			end := strings.IndexByte(pending, ']')
			if end < 0 {
				break
			}
			pending = pending[end+1:]
			state.inNote = false
			continue
		}
		start := strings.Index(pending, steeringNotePrefix)
		if start >= 0 {
			visible.WriteString(strings.TrimRight(pending[:start], " \t\r\n"))
			pending = pending[start+len(steeringNotePrefix):]
			state.inNote = true
			continue
		}
		heldLen := steeringNotePrefixLength(pending)
		visible.WriteString(pending[:len(pending)-heldLen])
		state.held = pending[len(pending)-heldLen:]
		break
	}

	updCopy := *upd
	contentCopy := *upd.Content
	contentCopy.Text = visible.String()
	updCopy.Content = &contentCopy
	return &updCopy
}

func steeringNotePrefixLength(text string) int {
	limit := min(len(text), len(steeringNotePrefix)-1)
	for length := limit; length > 0; length-- {
		if strings.HasPrefix(steeringNotePrefix, text[len(text)-length:]) {
			return length
		}
	}
	return 0
}

func kiroMetaString(meta map[string]any, key string) string {
	if meta == nil {
		return ""
	}
	kiroObj, ok := meta["kiro"].(map[string]any)
	if !ok {
		return ""
	}
	s, _ := kiroObj[key].(string)
	return strings.TrimSpace(s)
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func expandHomePath(raw, homeOverride string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || (trimmed != "~" && !strings.HasPrefix(trimmed, "~/") && !strings.HasPrefix(trimmed, `~\`)) {
		return trimmed
	}
	home := strings.TrimSpace(homeOverride)
	if home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			home = h
		}
	}
	if home == "" {
		return trimmed
	}
	if trimmed == "~" {
		return home
	}
	return filepath.Join(home, trimmed[2:])
}
