package acp

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

var (
	_ provider.ProviderAdapter      = (*Adapter)(nil)
	_ provider.ModelDiscoverer      = (*Adapter)(nil)
	_ provider.CompatibilityChecker = (*Adapter)(nil)
	_ provider.SessionHandle        = (*Session)(nil)
	_ provider.ModelApplier         = (*Session)(nil)
	_ provider.ThreadCompactor      = (*Session)(nil)
)

type Config struct {
	InstanceID     domain.ProviderInstanceID
	DisplayName    string
	Command        string
	Args           []string
	Env            map[string]string
	DefaultModel   string
	Models         []string
	Workdir        string
	EnableClientFS bool
}

type Adapter struct {
	cfg    Config
	flavor *Flavor

	catalogMu         sync.RWMutex
	discoveredModels  []provider.ModelInfo
	discoveredDefault string
	hasDiscovered     bool
}

func NewAdapter(cfg Config) *Adapter {
	if cfg.InstanceID == "" {
		cfg.InstanceID = domain.DefaultInstanceIDForDriver(domain.DriverACP)
	}
	if strings.TrimSpace(cfg.DisplayName) == "" {
		cfg.DisplayName = string(cfg.InstanceID)
	}
	return &Adapter{cfg: cfg}
}

func NewAdapterFromConfig(instanceID domain.ProviderInstanceID, cfg config.ProviderInstanceConfig) *Adapter {
	envCopy := make(map[string]string, len(cfg.Env))
	for k, v := range cfg.Env {
		envCopy[k] = v
	}
	cmd := cfg.Command
	if cmd == "" {
		cmd = cfg.BinaryPath
	}
	args := append([]string(nil), cfg.Args...)
	if len(cfg.ExtraArgs) > 0 {
		args = append(args, cfg.ExtraArgs...)
	}
	return NewAdapter(Config{
		InstanceID:   instanceID,
		DisplayName:  cfg.DisplayName,
		Command:      cmd,
		Args:         args,
		Env:          envCopy,
		DefaultModel: cfg.DefaultModel,
		Models:       append([]string(nil), cfg.Models...),
		Workdir:      cfg.Workdir,
	})
}

func (a *Adapter) InstanceID() domain.ProviderInstanceID { return a.cfg.InstanceID }
func (a *Adapter) DisplayName() string                   { return a.cfg.DisplayName }

func (a *Adapter) Driver() domain.ProviderDriverKind {
	if a.flavor != nil && a.flavor.DriverKind != "" {
		return a.flavor.DriverKind
	}
	return domain.DriverACP
}

func (a *Adapter) ChecksVersionAtHandshake() bool {
	return a.flavor != nil && a.flavor.ChecksVersionAtHandshake
}

func (a *Adapter) Capabilities() domain.ProviderCapabilities {
	return a.negotiatedCapabilities(AgentCapabilities{}, nil)
}

func (a *Adapter) negotiatedCapabilities(agentCaps AgentCapabilities, initResp *InitializeResponse) domain.ProviderCapabilities {
	var base domain.ProviderCapabilities
	if a.flavor != nil && a.flavor.Capabilities != nil {
		base = *a.flavor.Capabilities
		if agentCaps.LoadSession || (agentCaps.SessionCapabilities != nil && agentCaps.SessionCapabilities.Resume != nil) {
			base.Turns.SupportsNativeResume = true
		}
		if agentCaps.SessionCapabilities != nil && agentCaps.SessionCapabilities.Fork != nil {
			base.Threads.CanForkThread = true
		}
	} else {
		base = buildCapabilities(agentCaps)
	}
	if a.flavor != nil && a.flavor.RollbackByFreshSession {
		base.Threads.CanRollbackThread = true
		base.Checkpointing.ProviderRollbackReturnsSnapshot = true
	}
	if a.flavor != nil && a.flavor.SteersWithPrompt != nil && initResp != nil && a.flavor.SteersWithPrompt(initResp) {
		base.Turns.SupportsActiveSteering = true
	}
	if a.flavor != nil && a.flavor.BuildCapabilities != nil {
		return a.flavor.BuildCapabilities(base, agentCaps, initResp)
	}
	return base
}

func buildCapabilities(agentCaps AgentCapabilities) domain.ProviderCapabilities {
	canLoad := agentCaps.LoadSession || (agentCaps.SessionCapabilities != nil && agentCaps.SessionCapabilities.Resume != nil)
	canFork := agentCaps.SessionCapabilities != nil && agentCaps.SessionCapabilities.Fork != nil

	return domain.ProviderCapabilities{
		Sessions: domain.SessionCapabilities{
			SupportsMultipleProviderThreadsPerSession: false,
			SupportsModelSwitchInSession:              true,
			SupportsProviderSwitchingViaHandoff:       true,
			SupportsRuntimeModeSwitchInSession:        false,
			PendingRequestsSurviveRestart:             false,
		},
		Threads: domain.ThreadCapabilities{
			CanCreateEmptyThread:      true,
			CanReadThreadSnapshot:     false,
			CanRollbackThread:         false,
			CanForkThread:             canFork,
			CanForkFromTurn:           false,
			CanForkFromSubagentThread: false,
			ExposesNativeThreadID:     true,
		},
		Turns: domain.TurnCapabilities{
			ExposesNativeTurnID:                false,
			EmitsTurnStarted:                   true,
			EmitsTurnCompleted:                 true,
			SupportsInterrupt:                  true,
			SupportsNativeResume:               canLoad,
			SupportsActiveSteering:             false,
			SupportsSteeringByInterruptRestart: true,
			SupportsQueuedMessages:             true,
			TerminalStatusQuality:              domain.TerminalStatusStrong,
		},
		Streaming: domain.StreamingCapabilities{
			StreamsAssistantText:  true,
			StreamsReasoning:      true,
			StreamsToolOutput:     true,
			StreamsPlanText:       false,
			EmitsMessageCompleted: true,
		},
		Tools: domain.ToolCapabilities{
			ExposesToolItemIDs:           true,
			EmitsToolStarted:             true,
			EmitsToolCompleted:           true,
			EmitsToolOutput:              true,
			SupportsMCPTools:             true,
			SupportsDynamicToolCallbacks: false,
		},
		Approvals: domain.ApprovalCapabilities{
			SupportsCommandApproval:           true,
			SupportsFileReadApproval:          true,
			SupportsFileChangeApproval:        true,
			SupportsApplyPatchApproval:        true,
			ApprovalsHaveNativeRequestIDs:     true,
			ApprovalCallbacksAreLiveOnly:      true,
			ApprovalsCanOriginateFromSubagent: false,
		},
		Planning: domain.PlanningCapabilities{
			EmitsPlanUpdated:            true,
			EmitsTodoList:               true,
			EmitsProposedPlan:           false,
			SupportsStructuredQuestions: false,
			PlanDeltasHaveItemIDs:       false,
		},
		Subagents: domain.SubagentCapabilities{
			SupportsSubagents: false,
		},
		Context: domain.ContextCapabilities{
			AcceptsSystemContext:        false,
			AcceptsDeveloperContext:     false,
			AcceptsSyntheticUserContext: true,
			CanGenerateSummaries:        false,
			CanConsumeHandoffSummaries:  true,
			SupportsDeltaHandoff:        true,
			SupportsFullThreadHandoff:   true,
		},
		Checkpointing: domain.CheckpointCapabilities{
			AppCanCheckpointFilesystem:      true,
			SupportsNestedCheckpointScopes:  false,
			ProviderCanRollbackConversation: false,
			ProviderRollbackReturnsSnapshot: false,
			ProviderCanReadConversationSnap: false,
		},
		Identity: domain.IdentityCapabilities{
			NativeThreadIDs:  domain.NativeRefStrong,
			NativeTurnIDs:    domain.NativeRefNone,
			NativeItemIDs:    domain.NativeRefStrong,
			NativeRequestIDs: domain.NativeRefStrong,
		},
		RuntimePolicy: domain.RuntimePolicyCapabilities{
			Enforcement:               domain.RuntimePolicyClientBoundary,
			SupportedRuntimeModes:     []domain.RuntimeMode{domain.RuntimeModeApprovalRequired},
			SupportedInteractionModes: []domain.InteractionMode{domain.InteractionModeDefault},
		},
	}
}

func (a *Adapter) resolveClientInfo() Implementation {
	if a.flavor != nil && a.flavor.ClientInfo != nil && a.flavor.ClientInfo.Name != "" {
		return *a.flavor.ClientInfo
	}
	return Implementation{Name: DefaultClientName, Version: DefaultClientVersion}
}

func (a *Adapter) resolveInitializeMeta(ctx context.Context, input provider.OpenSessionInput) map[string]any {
	if a.flavor == nil {
		return nil
	}
	if a.flavor.BuildInitializeMeta != nil {
		return a.flavor.BuildInitializeMeta(ctx, input)
	}
	return a.flavor.InitializeMeta
}

func (a *Adapter) buildSpawnSpec(ctx context.Context, input provider.OpenSessionInput, cwd string) (ProcessSpec, error) {
	if a.flavor != nil && a.flavor.BuildSpawnSpec != nil {
		spec, err := a.flavor.BuildSpawnSpec(ctx, a.cfg, input)
		if err != nil {
			return ProcessSpec{}, err
		}
		if spec.Cwd == "" {
			spec.Cwd = cwd
		}
		if spec.OnStderr == nil && a.flavor.OnStderr != nil {
			spec.OnStderr = a.flavor.OnStderr
		}
		return spec, nil
	}
	spec := ProcessSpec{
		Command: a.cfg.Command,
		Args:    a.cfg.Args,
		Cwd:     cwd,
		Env:     a.cfg.Env,
	}
	if a.flavor != nil && a.flavor.OnStderr != nil {
		spec.OnStderr = a.flavor.OnStderr
	}
	return spec, nil
}

func (a *Adapter) runHandshakeHooks(ctx context.Context, client *Client, initResp *InitializeResponse) error {
	if a.flavor == nil {
		return nil
	}
	if a.flavor.OnInitializeResult != nil {
		if err := a.flavor.OnInitializeResult(ctx, initResp); err != nil {
			return err
		}
	}
	if a.flavor.AuthenticateEagerly {
		methodID := strings.TrimSpace(a.flavor.AuthMethod)
		if methodID == "" && initResp != nil && len(initResp.AuthMethods) > 0 {
			methodID = initResp.AuthMethods[0].EffectiveID()
		}
		if methodID != "" {
			var authMeta map[string]any
			if a.flavor.BuildAuthMeta != nil {
				authMeta = a.flavor.BuildAuthMeta(initResp)
			}
			if err := client.Authenticate(ctx, methodID, authMeta); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *Adapter) Probe(ctx context.Context) provider.ProbeResult {
	if a.flavor != nil && a.flavor.Probe != nil {
		return a.flavor.Probe(ctx, a.cfg)
	}
	res := ProbeBinary(ctx, a.cfg.Command)
	models, defModel := a.cachedModelsAndDefault()
	out := provider.ProbeResult{
		InstanceID:     a.cfg.InstanceID,
		Driver:         a.Driver(),
		DisplayName:    a.cfg.DisplayName,
		Installed:      res.Available,
		Available:      res.Available,
		ExecutablePath: res.ResolvedPath,
		DefaultModel:   defModel,
		Models:         models,
		Capabilities:   a.Capabilities(),
	}
	if !res.Available {
		out.Error = res.Reason
	} else {
		out.Detail = "strict ACP stdio agent ready"
	}
	return out
}

func (a *Adapter) OpenSession(ctx context.Context, input provider.OpenSessionInput) (provider.SessionHandle, error) {
	cwd := input.RuntimePolicy.Cwd
	if cwd == "" {
		cwd = a.cfg.Workdir
	}

	sessID := input.ProviderSessionID
	if sessID == "" {
		sessID = domain.NewProviderSessionID()
	}

	now := time.Now().UTC()
	s := &Session{
		adapter:       a,
		id:            sessID,
		instanceID:    a.cfg.InstanceID,
		cwd:           cwd,
		threadID:      input.ThreadID,
		openInput:     input,
		runtimePolicy: input.RuntimePolicy,
		events:        make(chan provider.ProviderEvent, 256),
		done:          make(chan struct{}),
		session: domain.ProviderSession{
			ID:                 sessID,
			Driver:             a.Driver(),
			ProviderInstanceID: a.cfg.InstanceID,
			Status:             domain.ProviderSessionStarting,
			Cwd:                cwd,
			Model:              input.ModelSelection.Model,
			Capabilities:       a.Capabilities(),
			CreatedAt:          now,
			UpdatedAt:          now,
		},
		pendingPerms:  make(map[domain.RuntimeRequestID]*pendingPermission),
		pendingCustom: make(map[domain.RuntimeRequestID]*pendingCustomRequest),
	}

	if a.flavor != nil && a.flavor.UseTextCoalescer {
		s.coalescer = NewTextDeltaCoalescer(a.flavor.TextDeltaCoalesceInterval, s.handleCoalescedDelta)
	}

	client, initResp, err := s.startClient(ctx, input, cwd)
	if err != nil {
		if s.coalescer != nil {
			s.coalescer.Close()
		}
		s.closeEvents()
		return nil, err
	}

	negotiatedCaps := a.negotiatedCapabilities(client.AgentCapabilities(), initResp)
	s.mu.Lock()
	s.client = client
	s.initResp = initResp
	s.session.Capabilities = negotiatedCaps
	s.session.Status = domain.ProviderSessionReady
	s.session.UpdatedAt = time.Now().UTC()
	sessSnap := s.session
	s.mu.Unlock()

	s.emit(provider.ProviderEvent{
		Type:              provider.EventSessionUpdated,
		Driver:            s.Driver(),
		ProviderSessionID: s.id,
		ThreadID:          s.threadID,
		Timestamp:         time.Now().UTC(),
		ProviderSession:   &sessSnap,
	})

	return s, nil
}

func (s *Session) startClient(ctx context.Context, input provider.OpenSessionInput, cwd string) (*Client, *InitializeResponse, error) {
	spec, err := s.adapter.buildSpawnSpec(ctx, input, cwd)
	if err != nil {
		return nil, nil, s.classifyError(err, true)
	}
	tr, err := SpawnTransport(context.Background(), spec)
	if err != nil {
		return nil, nil, &provider.AdapterError{
			Driver:  s.Driver(),
			Class:   domain.FailureClassTransportError,
			Message: fmt.Sprintf("failed to launch ACP command %q", spec.Command),
			Err:     err,
		}
	}

	var clientRef *Client
	opts := ClientOptions{
		ClientInfo:        s.adapter.resolveClientInfo(),
		InitializeMeta:    s.adapter.resolveInitializeMeta(ctx, input),
		OnSessionUpdate:   s.handleSessionUpdate,
		OnPermission:      s.handlePermissionRequest,
		OnElicitation:     s.handleElicitationRequest,
		OnExtRequest:      s.handleExtRequest,
		OnExtNotification: s.handleExtNotification,
		OnTermination: func(termErr error) {
			s.handleTransportTermination(clientRef, termErr)
		},
	}
	if s.adapter.flavor != nil {
		fl := s.adapter.flavor
		if fl.ClientCapabilities != nil {
			cp := *fl.ClientCapabilities
			opts.ClientCapabilities = &cp
		}
		opts.AllowTerminalCapability = fl.AllowTerminalCapability
		opts.TransformSessionUpdate = fl.TransformSessionUpdate
	}
	if (s.adapter.cfg.EnableClientFS || (opts.ClientCapabilities != nil && opts.ClientCapabilities.FS != nil)) && cwd != "" {
		opts.ClientFS = &ClientFS{RootDir: cwd}
	}

	client := NewClient(tr, opts)
	clientRef = client
	client.Start()

	initResp, err := client.Initialize(ctx)
	if err != nil {
		_ = client.Close()
		return nil, nil, s.classifyError(err, true)
	}
	if err := s.adapter.runHandshakeHooks(ctx, client, initResp); err != nil {
		_ = client.Close()
		return nil, nil, s.classifyError(err, true)
	}
	return client, initResp, nil
}

type Session struct {
	adapter    *Adapter
	id         domain.ProviderSessionID
	instanceID domain.ProviderInstanceID
	cwd        string
	threadID   domain.ThreadID
	openInput  provider.OpenSessionInput
	coalescer  *TextDeltaCoalescer

	mu              sync.Mutex
	client          *Client
	initResp        *InitializeResponse
	runtimePolicy   provider.RuntimePolicy
	session         domain.ProviderSession
	providerThread  *domain.ProviderThread
	nativeSessionID string
	activeTurn      *turnState
	lastTurn        *turnState
	contextReport   *domain.TokenUsage
	closed          bool
	exitedEmitted   bool

	permMu        sync.Mutex
	pendingPerms  map[domain.RuntimeRequestID]*pendingPermission
	pendingCustom map[domain.RuntimeRequestID]*pendingCustomRequest

	eventsMu     sync.Mutex
	eventsClosed bool
	events       chan provider.ProviderEvent

	turnWg sync.WaitGroup
	done   chan struct{}
}

type turnState struct {
	threadID         domain.ThreadID
	runID            domain.RunID
	runOrdinal       int
	providerThreadID domain.ProviderThreadID
	providerTurnID   domain.ProviderTurnID
	attemptID        domain.RunAttemptID
	turnOrdinal      int
	nativeThreadRef  *domain.ProviderRef
	rootNodeID       domain.NodeID
	model            string
	startedAt        time.Time
	cancelFunc       context.CancelFunc
	settleDone       chan struct{}

	mu               sync.Mutex
	settled          bool
	interrupted      bool
	pendingPrompts   int
	accumulatedUsage *Usage
	nextOrdinal      int
	assistantMsgID   *domain.MessageID
	assistantText    strings.Builder
	reasoningItemID  *domain.TurnItemID
	reasoningOrdinal int
	reasoningText    strings.Builder
	planID           *domain.PlanID
	planItemID       *domain.TurnItemID
	planOrdinal      int
	tools            map[string]*trackedTool
	openRequests     map[domain.RuntimeRequestID]domain.RuntimeRequest
}

type trackedTool struct {
	itemID       domain.TurnItemID
	ordinal      int
	state        *ToolCallState
	changedPaths ChangedPaths
}

func (s *Session) SessionID() domain.ProviderSessionID   { return s.id }
func (s *Session) InstanceID() domain.ProviderInstanceID { return s.instanceID }
func (s *Session) Driver() domain.ProviderDriverKind {
	if s.adapter != nil {
		return s.adapter.Driver()
	}
	return domain.DriverACP
}
func (s *Session) Events() <-chan provider.ProviderEvent { return s.events }

func (s *Session) Emit(ev provider.ProviderEvent) {
	if ev.Driver == "" {
		ev.Driver = s.Driver()
	}
	if ev.ProviderSessionID == "" {
		ev.ProviderSessionID = s.id
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	s.emit(ev)
}

func (s *Session) ProviderSession() domain.ProviderSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.session
}

func (s *Session) Client() *Client {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.client
}

func (s *Session) InitializeResponse() *InitializeResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.initResp
}

func (s *Session) NativeSessionID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nativeSessionID
}

func (s *Session) RuntimePolicy() provider.RuntimePolicy {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runtimePolicy
}

func (s *Session) ActiveTurnContext() (TurnContext, bool) {
	s.mu.Lock()
	ts := s.activeTurn
	nativeID := s.nativeSessionID
	s.mu.Unlock()
	if ts == nil {
		return TurnContext{}, false
	}
	return TurnContext{
		ThreadID:         ts.threadID,
		RunID:            ts.runID,
		ProviderThreadID: ts.providerThreadID,
		ProviderTurnID:   ts.providerTurnID,
		RootNodeID:       ts.rootNodeID,
		NativeSessionID:  nativeID,
	}, true
}

func (s *Session) selectMCPServers(tools *provider.ToolServer) []MCPServer {
	client := s.Client()
	agentCaps := AgentCapabilities{}
	if client != nil {
		agentCaps = client.AgentCapabilities()
	}
	if s.adapter != nil && s.adapter.flavor != nil {
		if s.adapter.flavor.BuildMCPServers != nil {
			return s.adapter.flavor.BuildMCPServers(tools, agentCaps)
		}
		return SelectMCPServers(tools, agentCaps, MCPTransportOptions{
			PreferHTTP:   s.adapter.flavor.PreferHTTPMCP,
			EnableACPMCP: s.adapter.flavor.EnableACPMCP,
		})
	}
	return mcpServers(tools)
}

func (s *Session) buildSessionSetupOptions(cwd string, policy provider.RuntimePolicy, tools *provider.ToolServer, isResume bool) SessionSetupOptions {
	opts := SessionSetupOptions{
		Cwd:        cwd,
		MCPServers: s.selectMCPServers(tools),
	}
	if s.adapter != nil && s.adapter.flavor != nil {
		fl := s.adapter.flavor
		if fl.BuildSessionMeta != nil {
			opts.Meta = fl.BuildSessionMeta(s.InitializeResponse(), policy, isResume)
		}
		if fl.AdditionalDirectories != nil {
			opts.AdditionalDirectories = fl.AdditionalDirectories(policy)
		}
		if isResume {
			opts.ResumeMethod = fl.ResumeMethod
			opts.ReplayIdleReadiness = fl.SessionLoadReplayIdleReadiness
			opts.ReplayIdleGap = fl.SessionLoadReplayIdleGap
		}
	}
	return opts
}

func (s *Session) applyPolicySettings(ctx context.Context, nativeSessionID string, policy provider.RuntimePolicy) error {
	if s.adapter == nil || s.adapter.flavor == nil {
		return nil
	}
	fl := s.adapter.flavor
	client := s.Client()
	if fl.MapModeToWire != nil {
		if modeID := strings.TrimSpace(fl.MapModeToWire(policy)); modeID != "" {
			if _, err := client.SetMode(ctx, nativeSessionID, modeID); err != nil {
				return err
			}
		}
	}
	if fl.SessionConfigForPolicy != nil {
		for _, assign := range fl.SessionConfigForPolicy(policy) {
			if _, err := client.SetOption(ctx, nativeSessionID, assign.ID, assign.Value); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Session) EnsureThread(ctx context.Context, input provider.EnsureThreadInput) (domain.ProviderThread, error) {
	if err := s.ensureOpen(); err != nil {
		return domain.ProviderThread{}, err
	}

	cwd := input.RuntimePolicy.Cwd
	if cwd == "" {
		cwd = s.cwd
	}
	s.mu.Lock()
	if input.RuntimePolicy.RuntimeMode != "" || input.RuntimePolicy.Cwd != "" {
		s.runtimePolicy = input.RuntimePolicy
	}
	policy := s.runtimePolicy
	client := s.client
	s.mu.Unlock()

	setupOpts := s.buildSessionSetupOptions(cwd, policy, input.Tools, false)
	resp, err := client.NewSessionWithOptions(ctx, setupOpts)
	if err != nil {
		return domain.ProviderThread{}, s.classifyError(err, true)
	}
	s.syncDiscoveredCatalog()

	_ = s.applyPolicySettings(ctx, resp.SessionID, policy)
	_ = s.applySessionModelSettings(ctx, resp.SessionID, input.ModelSelection)

	now := time.Now().UTC()
	appThreadID := input.ThreadID
	pt := domain.ProviderThread{
		ID:                 domain.NewProviderThreadID(),
		Driver:             s.Driver(),
		ProviderInstanceID: s.instanceID,
		ProviderSessionID:  &s.id,
		AppThreadID:        &appThreadID,
		NativeThreadRef: &domain.ProviderRef{
			Driver:   s.Driver(),
			NativeID: resp.SessionID,
			Strength: domain.NativeRefStrong,
		},
		Status:    domain.ProviderThreadIdle,
		Metadata:  s.buildThreadMetadata(),
		CreatedAt: now,
		UpdatedAt: now,
	}
	s.setProviderThread(pt, resp.SessionID)
	return pt, nil
}

func (s *Session) ResumeThread(ctx context.Context, input provider.ResumeThreadInput) (domain.ProviderThread, error) {
	if err := s.ensureOpen(); err != nil {
		return domain.ProviderThread{}, err
	}
	if input.ProviderThread.NativeThreadRef == nil || input.ProviderThread.NativeThreadRef.NativeID == "" {
		return domain.ProviderThread{}, &provider.AdapterError{
			Driver:  s.Driver(),
			Class:   domain.FailureClassValidationError,
			Message: "cannot resume ACP thread without native sessionId",
			Err:     provider.ErrUnsupported,
		}
	}

	nativeID := input.ProviderThread.NativeThreadRef.NativeID
	s.mu.Lock()
	alreadyAttached := s.nativeSessionID == nativeID
	if input.RuntimePolicy != nil {
		s.runtimePolicy = *input.RuntimePolicy
	}
	policy := s.runtimePolicy
	client := s.client
	s.mu.Unlock()

	if !alreadyAttached {
		resumeMethod := ""
		if s.adapter != nil && s.adapter.flavor != nil {
			resumeMethod = s.adapter.flavor.ResumeMethod
		}
		if !client.CanLoadSession() && resumeMethod == "" {
			return domain.ProviderThread{}, &provider.AdapterError{
				Driver:  s.Driver(),
				Class:   domain.FailureClassValidationError,
				Message: "ACP agent does not advertise loadSession capability",
				Err:     fmt.Errorf("%w: %w", provider.ErrNativeThreadUnavailable, provider.ErrUnsupported),
			}
		}
		cwd := s.cwd
		if policy.Cwd != "" {
			cwd = policy.Cwd
		}
		setupOpts := s.buildSessionSetupOptions(cwd, policy, input.Tools, true)
		if _, err := client.LoadSessionWithOptions(ctx, nativeID, setupOpts); err != nil {
			return domain.ProviderThread{}, s.classifyResumeError(err)
		}
		s.syncDiscoveredCatalog()
	}

	_ = s.applyPolicySettings(ctx, nativeID, policy)
	if input.ModelSelection != nil {
		_ = s.applySessionModelSettings(ctx, nativeID, *input.ModelSelection)
	}

	pt := input.ProviderThread
	pt.ProviderSessionID = &s.id
	pt.Status = domain.ProviderThreadIdle
	pt.Metadata = s.buildThreadMetadata()
	pt.UpdatedAt = time.Now().UTC()
	s.setProviderThread(pt, nativeID)
	return pt, nil
}

func (s *Session) ApplyModelSelection(ctx context.Context, selection domain.ModelSelection) error {
	if err := s.ensureOpen(); err != nil {
		return err
	}
	nativeID := s.NativeSessionID()
	if nativeID == "" {
		return nil
	}
	if err := s.applySessionModelSettings(ctx, nativeID, selection); err != nil {
		return s.classifyError(err, true)
	}
	s.mu.Lock()
	s.session.Model = selection.Model
	s.session.UpdatedAt = time.Now().UTC()
	s.mu.Unlock()
	return nil
}

func (s *Session) CompactThread(ctx context.Context, pt domain.ProviderThread) error {
	if err := s.ensureOpen(); err != nil {
		return err
	}
	if s.adapter != nil && s.adapter.flavor != nil && s.adapter.flavor.CompactThread != nil {
		return s.adapter.flavor.CompactThread(ctx, s, pt)
	}
	return &provider.AdapterError{
		Driver:  s.Driver(),
		Class:   domain.FailureClassValidationError,
		Message: "ACP agent does not support compaction",
		Err:     provider.ErrUnsupported,
	}
}

func (s *Session) StartTurn(ctx context.Context, input provider.StartTurnInput) error {
	if err := s.ensureOpen(); err != nil {
		return err
	}

	nativeID := ""
	if input.ProviderThread.NativeThreadRef != nil {
		nativeID = input.ProviderThread.NativeThreadRef.NativeID
	}
	s.mu.Lock()
	if nativeID == "" {
		nativeID = s.nativeSessionID
	}
	if s.activeTurn != nil {
		s.mu.Unlock()
		return provider.ErrThreadInUse
	}
	if input.RuntimePolicy.RuntimeMode != "" || input.RuntimePolicy.Cwd != "" {
		s.runtimePolicy = input.RuntimePolicy
	}
	policy := s.runtimePolicy
	client := s.client
	s.mu.Unlock()

	if nativeID == "" {
		return &provider.AdapterError{
			Driver:  s.Driver(),
			Class:   domain.FailureClassValidationError,
			Message: "ACP session has no native sessionId; call EnsureThread first",
		}
	}

	if err := s.applyPolicySettings(ctx, nativeID, policy); err != nil {
		return &provider.AdapterError{
			Driver:              s.Driver(),
			Class:               domain.FailureClassProviderError,
			Message:             fmt.Sprintf("the ACP agent rejected the session policy: %v", err),
			RefusedBeforePrompt: true,
			Err:                 err,
		}
	}
	if err := s.applySessionModelSettings(ctx, nativeID, input.ModelSelection); err != nil {
		return &provider.AdapterError{
			Driver:              s.Driver(),
			Class:               domain.FailureClassProviderError,
			Message:             fmt.Sprintf("the ACP agent rejected the model settings: %v", err),
			RefusedBeforePrompt: true,
			Err:                 err,
		}
	}

	blocks, err := s.buildPromptBlocksFromMessage(input.Message, input.AppContext)
	if err != nil {
		return &provider.AdapterError{
			Driver:              s.Driver(),
			Class:               domain.FailureClassValidationError,
			Message:             err.Error(),
			RefusedBeforePrompt: true,
			Err:                 err,
		}
	}

	turnCtx, turnCancel := context.WithCancel(context.Background())
	now := time.Now().UTC()
	turnID := domain.NewProviderTurnID()
	ts := &turnState{
		threadID:         input.ThreadID,
		runID:            input.RunID,
		runOrdinal:       input.RunOrdinal,
		providerThreadID: input.ProviderThread.ID,
		providerTurnID:   turnID,
		attemptID:        input.AttemptID,
		turnOrdinal:      input.ProviderTurnOrdinal,
		nativeThreadRef:  input.ProviderThread.NativeThreadRef,
		rootNodeID:       input.RootNodeID,
		model:            input.ModelSelection.Model,
		startedAt:        now,
		cancelFunc:       turnCancel,
		settleDone:       make(chan struct{}),
		pendingPrompts:   1,
		tools:            make(map[string]*trackedTool),
		openRequests:     make(map[domain.RuntimeRequestID]domain.RuntimeRequest),
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		turnCancel()
		return provider.ErrSessionStopped
	}
	s.activeTurn = ts
	s.lastTurn = ts
	s.nativeSessionID = nativeID
	s.session.Status = domain.ProviderSessionRunning
	s.session.Model = input.ModelSelection.Model
	s.session.UpdatedAt = now
	sessSnap := s.session
	s.mu.Unlock()

	runIDCopy := input.RunID
	ptIDCopy := input.ProviderThread.ID
	turnIDCopy := turnID
	pturn := domain.ProviderTurn{
		ID:               turnID,
		ProviderThreadID: input.ProviderThread.ID,
		NodeID:           input.RootNodeID,
		RunAttemptID:     &input.AttemptID,
		NativeThreadRef:  input.ProviderThread.NativeThreadRef,
		Ordinal:          input.ProviderTurnOrdinal,
		Status:           domain.ProviderTurnRunning,
		Model:            input.ModelSelection.Model,
		StartedAt:        &now,
	}

	s.emit(provider.ProviderEvent{
		Type:              provider.EventSessionUpdated,
		Driver:            s.Driver(),
		ProviderSessionID: s.id,
		ThreadID:          input.ThreadID,
		RunID:             &runIDCopy,
		Timestamp:         now,
		ProviderSession:   &sessSnap,
	})
	s.emit(provider.ProviderEvent{
		Type:              provider.EventTurnStarted,
		Driver:            s.Driver(),
		ProviderSessionID: s.id,
		ThreadID:          input.ThreadID,
		RunID:             &runIDCopy,
		ProviderThreadID:  &ptIDCopy,
		ProviderTurnID:    &turnIDCopy,
		RunOrdinal:        input.RunOrdinal,
		Timestamp:         now,
		ProviderTurn:      &pturn,
	})

	s.turnWg.Add(1)
	go func() {
		defer s.turnWg.Done()
		resp, err := client.PromptWithOptions(turnCtx, nativeID, blocks, PromptOptions{})
		s.completePromptAttempt(ts, resp, err, turnCancel)
	}()

	return nil
}

func (s *Session) completePromptAttempt(ts *turnState, resp *PromptResponse, promptErr error, cancelFn context.CancelFunc) {
	ts.mu.Lock()
	if resp != nil && resp.Usage != nil {
		ts.accumulatedUsage = addUsage(ts.accumulatedUsage, resp.Usage)
	}
	ts.pendingPrompts--
	remaining := ts.pendingPrompts
	mergedUsage := ts.accumulatedUsage
	ts.mu.Unlock()

	if remaining > 0 && promptErr == nil {
		return
	}
	if cancelFn != nil {
		cancelFn()
	}
	if resp != nil && mergedUsage != nil {
		cp := *resp
		cp.Usage = mergedUsage
		resp = &cp
	}
	s.settleTurn(ts, resp, promptErr)
}

func addUsage(total, sample *Usage) *Usage {
	if sample == nil {
		return total
	}
	if total == nil {
		cp := *sample
		return &cp
	}
	out := &Usage{
		TotalTokens:  total.TotalTokens + sample.TotalTokens,
		InputTokens:  total.InputTokens + sample.InputTokens,
		OutputTokens: total.OutputTokens + sample.OutputTokens,
	}
	out.ThoughtTokens = addOptInt64(total.ThoughtTokens, sample.ThoughtTokens)
	out.CachedReadTokens = addOptInt64(total.CachedReadTokens, sample.CachedReadTokens)
	out.CachedWriteTokens = addOptInt64(total.CachedWriteTokens, sample.CachedWriteTokens)
	return out
}

func addOptInt64(a, b *int64) *int64 {
	if a == nil && b == nil {
		return nil
	}
	var sum int64
	if a != nil {
		sum += *a
	}
	if b != nil {
		sum += *b
	}
	return &sum
}

func (s *Session) SteerTurn(ctx context.Context, input provider.SteerTurnInput) error {
	if err := s.ensureOpen(); err != nil {
		return err
	}
	if s.adapter != nil && s.adapter.flavor != nil {
		if s.adapter.flavor.SteerTurn != nil {
			return s.adapter.flavor.SteerTurn(ctx, s, input)
		}
		if s.adapter.flavor.SteersWithPrompt != nil && s.adapter.flavor.SteersWithPrompt(s.InitializeResponse()) {
			return s.steerWithConcurrentPrompt(ctx, input)
		}
	}
	return &provider.AdapterError{
		Driver:  s.Driver(),
		Class:   domain.FailureClassValidationError,
		Message: "strict ACP does not support active-run steering",
		Err:     provider.ErrSteerUnsupported,
	}
}

func (s *Session) steerWithConcurrentPrompt(ctx context.Context, input provider.SteerTurnInput) error {
	s.mu.Lock()
	ts := s.activeTurn
	nativeID := s.nativeSessionID
	client := s.client
	s.mu.Unlock()

	if ts == nil {
		return provider.ErrSteerDeclined
	}
	if input.ProviderThread.NativeThreadRef != nil && input.ProviderThread.NativeThreadRef.NativeID != "" {
		nativeID = input.ProviderThread.NativeThreadRef.NativeID
	}

	blocks, err := s.buildPromptBlocksFromMessage(input.Message, input.AppContext)
	if err != nil {
		return s.classifyError(err, true)
	}

	ts.mu.Lock()
	if ts.settled {
		ts.mu.Unlock()
		return provider.ErrSteerDeclined
	}
	ts.pendingPrompts++
	runID := ts.runID
	ptID := ts.providerThreadID
	turnID := ts.providerTurnID
	ts.mu.Unlock()

	now := time.Now().UTC()
	s.emit(provider.ProviderEvent{
		Type:              provider.EventSteerUpdated,
		Driver:            s.Driver(),
		ProviderSessionID: s.id,
		ThreadID:          ts.threadID,
		RunID:             &runID,
		ProviderThreadID:  &ptID,
		ProviderTurnID:    &turnID,
		SteerStatus:       "pending",
		Timestamp:         now,
	})

	steerCtx, steerCancel := context.WithCancel(context.Background())
	s.turnWg.Add(1)
	go func() {
		defer s.turnWg.Done()
		resp, promptErr := client.PromptWithOptions(steerCtx, nativeID, blocks, PromptOptions{
			AllowConcurrentPrompt: true,
		})
		status := "completed"
		if promptErr != nil {
			status = "cancelled"
		}
		s.emit(provider.ProviderEvent{
			Type:              provider.EventSteerUpdated,
			Driver:            s.Driver(),
			ProviderSessionID: s.id,
			ThreadID:          ts.threadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			SteerStatus:       status,
			Timestamp:         time.Now().UTC(),
		})
		s.completePromptAttempt(ts, resp, promptErr, steerCancel)
	}()

	return nil
}

func (s *Session) InterruptTurn(ctx context.Context, input provider.InterruptTurnInput) error {
	s.mu.Lock()
	ts := s.activeTurn
	nativeID := s.nativeSessionID
	client := s.client
	s.mu.Unlock()

	if ts == nil {
		return nil
	}
	if input.ProviderThread.NativeThreadRef != nil && input.ProviderThread.NativeThreadRef.NativeID != "" {
		nativeID = input.ProviderThread.NativeThreadRef.NativeID
	}

	ts.mu.Lock()
	ts.interrupted = true
	cancelFn := ts.cancelFunc
	ts.mu.Unlock()

	s.cancelAllPendingPermissions()

	var cancelMeta map[string]any
	cancelBehavior := CancelBehaviorWaitForPrompt
	if s.adapter != nil && s.adapter.flavor != nil {
		cancelMeta = s.adapter.flavor.CancelMeta
		if s.adapter.flavor.CancelBehavior != "" {
			cancelBehavior = s.adapter.flavor.CancelBehavior
		}
	}

	if cancelBehavior == CancelBehaviorInterrupt && cancelFn != nil {
		cancelFn()
	}

	_, err := client.CancelWithMeta(ctx, nativeID, cancelMeta)
	if err != nil {
		var exitErr *ProcessExitedError
		if errors.As(err, &exitErr) {
			return nil
		}
		return s.classifyError(err, false)
	}
	return nil
}

func (s *Session) RollbackThread(ctx context.Context, input provider.RollbackThreadInput) (provider.ThreadSnapshot, error) {
	if s.adapter == nil || s.adapter.flavor == nil || !s.adapter.flavor.RollbackByFreshSession {
		return provider.ThreadSnapshot{}, &provider.AdapterError{
			Driver:  s.Driver(),
			Class:   domain.FailureClassValidationError,
			Message: "strict ACP does not support conversation rollback",
			Err:     provider.ErrRollbackUnsupported,
		}
	}
	if input.Target.Type != "thread_start" {
		return provider.ThreadSnapshot{}, &provider.AdapterError{
			Driver:  s.Driver(),
			Class:   domain.FailureClassValidationError,
			Message: "ACP can only reset the conversation to thread start",
			Err:     provider.ErrRollbackUnsupported,
		}
	}
	if err := s.ensureOpen(); err != nil {
		return provider.ThreadSnapshot{}, err
	}

	s.mu.Lock()
	if s.activeTurn != nil {
		activeID := s.activeTurn.providerTurnID
		s.mu.Unlock()
		return provider.ThreadSnapshot{}, &provider.AdapterError{
			Driver:  s.Driver(),
			Class:   domain.FailureClassValidationError,
			Message: fmt.Sprintf("cannot roll back ACP provider thread %s while turn %s is active", input.ProviderThread.ID, activeID),
			Err:     provider.ErrThreadInUse,
		}
	}
	oldClient := s.client
	policy := s.runtimePolicy
	cwd := s.cwd
	if policy.Cwd != "" {
		cwd = policy.Cwd
	}
	s.client = nil
	s.mu.Unlock()

	if oldClient != nil {
		_ = oldClient.Close()
	}

	newClient, initResp, err := s.startClient(ctx, s.openInput, cwd)
	if err != nil {
		return provider.ThreadSnapshot{}, err
	}

	s.mu.Lock()
	s.client = newClient
	s.initResp = initResp
	s.session.Capabilities = s.adapter.negotiatedCapabilities(newClient.AgentCapabilities(), initResp)
	s.session.Status = domain.ProviderSessionReady
	s.session.UpdatedAt = time.Now().UTC()
	s.mu.Unlock()

	setupOpts := s.buildSessionSetupOptions(cwd, policy, input.Tools, false)
	resp, err := newClient.NewSessionWithOptions(ctx, setupOpts)
	if err != nil {
		return provider.ThreadSnapshot{}, s.classifyError(err, true)
	}
	s.syncDiscoveredCatalog()
	_ = s.applyPolicySettings(ctx, resp.SessionID, policy)

	now := time.Now().UTC()
	pt := input.ProviderThread
	pt.Driver = s.Driver()
	pt.ProviderSessionID = &s.id
	pt.NativeThreadRef = &domain.ProviderRef{
		Driver:   s.Driver(),
		NativeID: resp.SessionID,
		Strength: domain.NativeRefStrong,
	}
	pt.Status = domain.ProviderThreadIdle
	pt.Metadata = s.buildThreadMetadata()
	pt.UpdatedAt = now
	s.setProviderThread(pt, resp.SessionID)

	return provider.ThreadSnapshot{
		ProviderThread:  pt,
		Messages:        []domain.ConversationMessage{},
		RuntimeRequests: []domain.RuntimeRequest{},
	}, nil
}

func (s *Session) ForkThread(ctx context.Context, input provider.ForkThreadInput) (domain.ProviderThread, error) {
	if err := s.ensureOpen(); err != nil {
		return domain.ProviderThread{}, err
	}
	client := s.Client()
	if !client.CanForkSession() {
		return domain.ProviderThread{}, &provider.AdapterError{
			Driver:  s.Driver(),
			Class:   domain.FailureClassValidationError,
			Message: "ACP agent does not advertise session/fork capability",
			Err:     provider.ErrForkUnsupported,
		}
	}
	if input.SourceProviderThread.NativeThreadRef == nil || input.SourceProviderThread.NativeThreadRef.NativeID == "" {
		return domain.ProviderThread{}, &provider.AdapterError{
			Driver:  s.Driver(),
			Class:   domain.FailureClassValidationError,
			Message: "source ACP thread missing native sessionId",
			Err:     provider.ErrForkUnsupported,
		}
	}

	policy := s.RuntimePolicy()
	if input.RuntimePolicy != nil {
		policy = *input.RuntimePolicy
	}
	cwd := s.cwd
	if policy.Cwd != "" {
		cwd = policy.Cwd
	}

	setupOpts := s.buildSessionSetupOptions(cwd, policy, input.Tools, false)
	resp, err := client.ForkSessionWithOptions(ctx, input.SourceProviderThread.NativeThreadRef.NativeID, setupOpts)
	if err != nil {
		return domain.ProviderThread{}, s.classifyError(err, true)
	}
	s.syncDiscoveredCatalog()

	_ = s.applyPolicySettings(ctx, resp.SessionID, policy)
	if input.ModelSelection != nil {
		_ = s.applySessionModelSettings(ctx, resp.SessionID, *input.ModelSelection)
	}

	now := time.Now().UTC()
	targetID := input.TargetThreadID
	pt := domain.ProviderThread{
		ID:                 domain.NewProviderThreadID(),
		Driver:             s.Driver(),
		ProviderInstanceID: s.instanceID,
		ProviderSessionID:  &s.id,
		AppThreadID:        &targetID,
		NativeThreadRef: &domain.ProviderRef{
			Driver:   s.Driver(),
			NativeID: resp.SessionID,
			Strength: domain.NativeRefStrong,
		},
		Status: domain.ProviderThreadIdle,
		ForkedFrom: &domain.ProviderThreadForkOrigin{
			ProviderThreadID: input.SourceProviderThread.ID,
			ProviderTurnID:   input.ProviderTurnID,
		},
		Metadata:  s.buildThreadMetadata(),
		CreatedAt: now,
		UpdatedAt: now,
	}
	s.setProviderThread(pt, resp.SessionID)
	return pt, nil
}

func (s *Session) ReadThreadSnapshot(_ context.Context, _ domain.ProviderThread) (provider.ThreadSnapshot, error) {
	return provider.ThreadSnapshot{}, &provider.AdapterError{
		Driver:  s.Driver(),
		Class:   domain.FailureClassValidationError,
		Message: "strict ACP does not support reading conversation snapshots",
		Err:     provider.ErrUnsupported,
	}
}

func (s *Session) Close(_ context.Context) error {
	s.mu.Lock()
	alreadyClosed := s.closed
	s.closed = true
	ts := s.activeTurn
	client := s.client
	s.mu.Unlock()

	if alreadyClosed {
		<-s.done
		return nil
	}

	s.cancelAllPendingPermissions()
	if ts != nil && ts.cancelFunc != nil {
		ts.cancelFunc()
	}

	var err error
	if client != nil {
		err = client.Close()
	}
	s.turnWg.Wait()

	if ts != nil {
		s.settleTurn(ts, nil, provider.ErrSessionStopped)
	}
	if s.coalescer != nil {
		s.coalescer.Close()
	}

	s.emitSessionExited(nil)
	s.closeEvents()
	close(s.done)
	return err
}

func (s *Session) ensureOpen() error {
	s.mu.Lock()
	closed := s.closed
	client := s.client
	s.mu.Unlock()
	if closed {
		return provider.ErrSessionStopped
	}
	if client != nil {
		if termErr := client.transport.TerminationError(); termErr != nil {
			return s.classifyError(termErr, true)
		}
	}
	return nil
}

func (s *Session) syncDiscoveredCatalog() {
	client := s.Client()
	if s.adapter == nil || client == nil {
		return
	}
	s.adapter.cacheDiscoveredCatalog(client.CurrentConfigOptions(), client.CurrentModels(), client.CurrentModes())
}

func (s *Session) applySessionModelSettings(ctx context.Context, nativeSessionID string, sel domain.ModelSelection) error {
	if s.adapter != nil && s.adapter.flavor != nil && s.adapter.flavor.ApplyModelSelection != nil {
		return s.adapter.flavor.ApplyModelSelection(ctx, s, nativeSessionID, sel)
	}
	return s.applyLazySessionSettings(ctx, nativeSessionID, sel)
}

func (s *Session) applyLazySessionSettings(ctx context.Context, nativeSessionID string, sel domain.ModelSelection) error {
	allowUnlisted := false
	alwaysSet := false
	if s.adapter != nil && s.adapter.flavor != nil {
		allowUnlisted = s.adapter.flavor.AllowUnlistedModel
		alwaysSet = s.adapter.flavor.AlwaysSetModel
	}
	client := s.Client()
	if _, err := client.SetModelWithOptions(ctx, nativeSessionID, sel.Model, allowUnlisted, alwaysSet); err != nil {
		return err
	}
	if len(sel.Options) == 0 {
		return nil
	}
	effort := ""
	if v, ok := sel.Options["effort"].(string); ok && strings.TrimSpace(v) != "" {
		effort = strings.TrimSpace(v)
	} else if v, ok := sel.Options["effort"].(bool); ok {
		effort = strconv.FormatBool(v)
	} else if v, ok := sel.Options["reasoningEffort"].(string); ok && strings.TrimSpace(v) != "" {
		effort = strings.TrimSpace(v)
	} else if v, ok := sel.Options["reasoningEffort"].(bool); ok {
		effort = strconv.FormatBool(v)
	}
	if effort != "" {
		if _, err := client.SetThoughtLevel(ctx, nativeSessionID, effort); err != nil {
			return err
		}
	}

	keys := make([]string, 0, len(sel.Options))
	for k := range sel.Options {
		if k == "effort" || k == "reasoningEffort" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if _, err := client.SetOptionWithOptions(ctx, nativeSessionID, k, sel.Options[k], allowUnlisted); err != nil {
			return err
		}
	}
	return nil
}

func (s *Session) setProviderThread(pt domain.ProviderThread, nativeID string) {
	s.mu.Lock()
	s.providerThread = &pt
	s.nativeSessionID = nativeID
	s.mu.Unlock()

	ptCopy := pt
	ptID := pt.ID
	var threadID domain.ThreadID
	if pt.AppThreadID != nil {
		threadID = *pt.AppThreadID
	}
	s.emit(provider.ProviderEvent{
		Type:              provider.EventThreadUpdated,
		Driver:            s.Driver(),
		ProviderSessionID: s.id,
		ThreadID:          threadID,
		ProviderThreadID:  &ptID,
		Timestamp:         time.Now().UTC(),
		ProviderThread:    &ptCopy,
	})
}

func (s *Session) buildThreadMetadata() map[string]any {
	client := s.Client()
	if client == nil {
		return nil
	}
	meta := make(map[string]any)
	if modes := client.CurrentModes(); modes != nil {
		meta["currentModeId"] = modes.CurrentModeID
		meta["availableModes"] = modes.AvailableModes
	}
	if models := client.CurrentModels(); models != nil {
		meta["currentModelId"] = models.CurrentModelID
		meta["availableModels"] = models.AvailableModels
	}
	if opts := client.CurrentConfigOptions(); len(opts) > 0 {
		meta["configOptions"] = opts
	}
	if cmds := client.AvailableCommands(); len(cmds) > 0 {
		meta["availableCommands"] = cmds
	}
	if len(meta) == 0 {
		return nil
	}
	return meta
}

func (s *Session) buildPromptBlocks(input provider.StartTurnInput) ([]ContentBlock, error) {
	return s.buildPromptBlocksFromMessage(input.Message, input.AppContext)
}

func (s *Session) buildPromptBlocksFromMessage(msg provider.TurnMessage, appContext []provider.AppContextNote) ([]ContentBlock, error) {
	client := s.Client()
	caps := AgentCapabilities{}
	if client != nil {
		caps = client.AgentCapabilities()
	}
	supportsImages := (caps.PromptCapabilities != nil && caps.PromptCapabilities.Image) ||
		(s.adapter != nil && s.adapter.flavor != nil && s.adapter.flavor.SupportsImagePrompts)

	images, notes := provider.SplitAttachments(msg.Attachments, func(attachment domain.ChatAttachment) bool {
		return supportsImages && provider.IsImageAttachment(attachment)
	})

	var textParts []string
	for _, note := range appContext {
		if strings.TrimSpace(note.Text) != "" {
			textParts = append(textParts, fmt.Sprintf("<external_%s>%s</external_%s>", note.Key, note.Text, note.Key))
		}
	}
	textParts = append(textParts, notes...)
	if msg.Text != "" {
		textParts = append(textParts, msg.Text)
	}

	blocks := make([]ContentBlock, 0, 1+len(images))
	if combined := strings.Join(textParts, "\n\n"); combined != "" || len(images) == 0 {
		blocks = append(blocks, ContentBlock{Type: "text", Text: combined})
	}
	for _, image := range images {
		data, err := provider.ReadAttachment(image)
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, ContentBlock{Type: "image", Data: base64.StdEncoding.EncodeToString(data), MimeType: image.MimeType})
	}
	return blocks, nil
}

func (s *Session) handleCoalescedDelta(u TextDeltaUpdate) {
	s.mu.Lock()
	ts := s.activeTurn
	if ts == nil || string(ts.providerTurnID) != u.TurnID {
		ts = s.lastTurn
	}
	s.mu.Unlock()
	if ts == nil || string(ts.providerTurnID) != u.TurnID {
		return
	}

	now := time.Now().UTC()
	runID := ts.runID
	ptID := ts.providerThreadID
	turnID := ts.providerTurnID
	nodeID := ts.rootNodeID

	switch u.Kind {
	case "text":
		msgID := domain.MessageID(u.ItemID)
		if u.Delta != "" {
			s.emit(provider.ProviderEvent{
				Type:              provider.EventTextDelta,
				Driver:            s.Driver(),
				ProviderSessionID: s.id,
				ThreadID:          ts.threadID,
				RunID:             &runID,
				ProviderThreadID:  &ptID,
				ProviderTurnID:    &turnID,
				MessageID:         &msgID,
				Delta:             u.Delta,
				Timestamp:         now,
			})
		}
		s.emit(provider.ProviderEvent{
			Type:              provider.EventMessageUpdated,
			Driver:            s.Driver(),
			ProviderSessionID: s.id,
			ThreadID:          ts.threadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			Timestamp:         now,
			Message: &domain.ConversationMessage{
				ID:             msgID,
				ThreadID:       ts.threadID,
				RunID:          &runID,
				NodeID:         &nodeID,
				Role:           domain.MessageRoleAssistant,
				Text:           u.Text,
				Streaming:      !u.Completed,
				CreatedBy:      domain.ActorAgent,
				CreationSource: domain.CreationSourceProvider,
				CreatedAt:      ts.startedAt,
				UpdatedAt:      now,
			},
		})

	case "thinking":
		itemID := domain.TurnItemID(u.ItemID)
		ts.mu.Lock()
		ord := ts.reasoningOrdinal
		ts.mu.Unlock()
		if u.Delta != "" {
			s.emit(provider.ProviderEvent{
				Type:              provider.EventReasoningDelta,
				Driver:            s.Driver(),
				ProviderSessionID: s.id,
				ThreadID:          ts.threadID,
				RunID:             &runID,
				ProviderThreadID:  &ptID,
				ProviderTurnID:    &turnID,
				ItemID:            &itemID,
				Delta:             u.Delta,
				Timestamp:         now,
			})
		}
		status := domain.TurnItemStatusRunning
		var completedAt *time.Time
		if u.Completed {
			status = domain.TurnItemStatusCompleted
			completedAt = &now
		}
		s.emit(provider.ProviderEvent{
			Type:              provider.EventTurnItemUpdated,
			Driver:            s.Driver(),
			ProviderSessionID: s.id,
			ThreadID:          ts.threadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			Timestamp:         now,
			TurnItem: &domain.TurnItem{
				ID:               itemID,
				Type:             domain.TurnItemReasoning,
				ThreadID:         ts.threadID,
				RunID:            &runID,
				NodeID:           &nodeID,
				ProviderThreadID: &ptID,
				ProviderTurnID:   &turnID,
				Ordinal:          ord,
				Status:           status,
				Text:             u.Text,
				Streaming:        !u.Completed,
				CompletedAt:      completedAt,
				UpdatedAt:        now,
			},
		})
	}
}

func (s *Session) handleSessionUpdate(notif SessionNotification, upd *SessionUpdateEnvelope) {
	if s.adapter != nil && s.adapter.flavor != nil && s.adapter.flavor.IgnoreSessionUpdate != nil {
		if s.adapter.flavor.IgnoreSessionUpdate(notif, upd) {
			return
		}
	}

	now := time.Now().UTC()

	switch upd.SessionUpdate {
	case "available_commands_update", "current_mode_update", "config_option_update":
		if upd.SessionUpdate == "config_option_update" {
			s.syncDiscoveredCatalog()
		}
		s.mu.Lock()
		pt := s.providerThread
		nativeID := s.nativeSessionID
		s.mu.Unlock()
		if pt != nil {
			updated := *pt
			updated.Metadata = s.buildThreadMetadata()
			updated.UpdatedAt = now
			s.setProviderThread(updated, nativeID)
		}
		return
	}

	s.mu.Lock()
	ts := s.activeTurn
	s.mu.Unlock()
	if ts == nil {
		return
	}

	ts.mu.Lock()
	if ts.settled {
		ts.mu.Unlock()
		return
	}

	runID := ts.runID
	ptID := ts.providerThreadID
	turnID := ts.providerTurnID
	nodeID := ts.rootNodeID

	switch upd.SessionUpdate {
	case "agent_message_chunk", "agent_message":
		delta := extractUpdateContentText(upd)
		if delta == "" {
			ts.mu.Unlock()
			return
		}
		if ts.assistantMsgID == nil {
			mid := domain.NewMessageID()
			ts.assistantMsgID = &mid
		}
		msgID := *ts.assistantMsgID
		ts.assistantText.WriteString(delta)
		fullText := ts.assistantText.String()
		ts.mu.Unlock()

		if s.coalescer != nil {
			s.coalescer.Append(string(turnID), string(msgID), "text", delta)
			return
		}

		s.emit(provider.ProviderEvent{
			Type:              provider.EventTextDelta,
			Driver:            s.Driver(),
			ProviderSessionID: s.id,
			ThreadID:          ts.threadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			MessageID:         &msgID,
			Delta:             delta,
			Timestamp:         now,
		})
		s.emit(provider.ProviderEvent{
			Type:              provider.EventMessageUpdated,
			Driver:            s.Driver(),
			ProviderSessionID: s.id,
			ThreadID:          ts.threadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			Timestamp:         now,
			Message: &domain.ConversationMessage{
				ID:             msgID,
				ThreadID:       ts.threadID,
				RunID:          &runID,
				NodeID:         &nodeID,
				Role:           domain.MessageRoleAssistant,
				Text:           fullText,
				Streaming:      true,
				CreatedBy:      domain.ActorAgent,
				CreationSource: domain.CreationSourceProvider,
				CreatedAt:      ts.startedAt,
				UpdatedAt:      now,
			},
		})

	case "agent_thought_chunk", "agent_thought":
		delta := extractUpdateContentText(upd)
		if delta == "" {
			ts.mu.Unlock()
			return
		}
		if ts.reasoningItemID == nil {
			iid := domain.NewTurnItemID()
			ts.reasoningItemID = &iid
			ts.nextOrdinal++
			ts.reasoningOrdinal = ts.nextOrdinal
		}
		itemID := *ts.reasoningItemID
		ord := ts.reasoningOrdinal
		ts.reasoningText.WriteString(delta)
		fullThought := ts.reasoningText.String()
		ts.mu.Unlock()

		if s.coalescer != nil {
			s.coalescer.Append(string(turnID), string(itemID), "thinking", delta)
			return
		}

		s.emit(provider.ProviderEvent{
			Type:              provider.EventReasoningDelta,
			Driver:            s.Driver(),
			ProviderSessionID: s.id,
			ThreadID:          ts.threadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			ItemID:            &itemID,
			Delta:             delta,
			Timestamp:         now,
		})
		s.emit(provider.ProviderEvent{
			Type:              provider.EventTurnItemUpdated,
			Driver:            s.Driver(),
			ProviderSessionID: s.id,
			ThreadID:          ts.threadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			Timestamp:         now,
			TurnItem: &domain.TurnItem{
				ID:               itemID,
				Type:             domain.TurnItemReasoning,
				ThreadID:         ts.threadID,
				RunID:            &runID,
				NodeID:           &nodeID,
				ProviderThreadID: &ptID,
				ProviderTurnID:   &turnID,
				Ordinal:          ord,
				Status:           domain.TurnItemStatusRunning,
				Text:             fullThought,
				Streaming:        true,
				UpdatedAt:        now,
			},
		})

	case "tool_call", "tool_call_update", "tool_call_content_chunk":
		if strings.TrimSpace(upd.ToolCallID) == "" {
			ts.mu.Unlock()
			return
		}
		tracked := ts.tools[upd.ToolCallID]
		prevOutput := ""
		if tracked == nil {
			ts.nextOrdinal++
			tracked = &trackedTool{
				itemID:  domain.NewTurnItemID(),
				ordinal: ts.nextOrdinal,
			}
			ts.tools[upd.ToolCallID] = tracked
		} else if tracked.state != nil {
			prevOutput = tracked.state.Output
		}
		nextState := MergeToolCallUpdate(tracked.state, upd)
		if s.adapter != nil && s.adapter.flavor != nil && s.adapter.flavor.NormalizeToolCall != nil {
			if normalized := s.adapter.flavor.NormalizeToolCall(nextState, upd); normalized != nil {
				nextState = normalized
			}
		}
		tracked.state = nextState
		tracked.changedPaths = MergeChangedPaths(tracked.changedPaths, ExtractChangedPaths(ToolCallUpdate{
			ToolCallID: upd.ToolCallID,
			Content:    upd.ToolItems,
			Locations:  upd.Locations,
			RawInput:   upd.RawInput,
		}))
		item := buildToolTurnItem(tracked, ts, s.Driver(), now)
		itemID := tracked.itemID
		outputDelta := ""
		if len(tracked.state.Output) > len(prevOutput) && strings.HasPrefix(tracked.state.Output, prevOutput) {
			outputDelta = tracked.state.Output[len(prevOutput):]
		}
		stateSnap := *tracked.state
		ts.mu.Unlock()

		if s.coalescer != nil {
			s.coalescer.FlushPending(string(turnID))
		}

		if s.adapter != nil && s.adapter.flavor != nil && s.adapter.flavor.OnToolCall != nil {
			if s.adapter.flavor.OnToolCall(s, &stateSnap, upd) {
				return
			}
		}

		if outputDelta != "" && item.Type == domain.TurnItemCommandExecution {
			s.emit(provider.ProviderEvent{
				Type:              provider.EventCommandOutputDelta,
				Driver:            s.Driver(),
				ProviderSessionID: s.id,
				ThreadID:          ts.threadID,
				RunID:             &runID,
				ProviderThreadID:  &ptID,
				ProviderTurnID:    &turnID,
				ItemID:            &itemID,
				Delta:             outputDelta,
				Timestamp:         now,
			})
		}
		s.emit(provider.ProviderEvent{
			Type:              provider.EventTurnItemUpdated,
			Driver:            s.Driver(),
			ProviderSessionID: s.id,
			ThreadID:          ts.threadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			Timestamp:         now,
			TurnItem:          &item,
		})

	case "plan", "plan_update":
		if ts.planID == nil {
			pid := domain.NewPlanID()
			ts.planID = &pid
		}
		if ts.planItemID == nil {
			iid := domain.NewTurnItemID()
			ts.planItemID = &iid
			ts.nextOrdinal++
			ts.planOrdinal = ts.nextOrdinal
		}
		planID := *ts.planID
		planItemID := *ts.planItemID
		ord := ts.planOrdinal
		ts.mu.Unlock()

		planArtifact, turnItem := buildPlanEvents(upd, planID, planItemID, ord, ts, now)
		if planArtifact != nil {
			s.emit(provider.ProviderEvent{
				Type:              provider.EventPlanUpdated,
				Driver:            s.Driver(),
				ProviderSessionID: s.id,
				ThreadID:          ts.threadID,
				RunID:             &runID,
				ProviderThreadID:  &ptID,
				ProviderTurnID:    &turnID,
				Timestamp:         now,
				Plan:              planArtifact,
			})
		}
		if turnItem != nil {
			s.emit(provider.ProviderEvent{
				Type:              provider.EventTurnItemUpdated,
				Driver:            s.Driver(),
				ProviderSessionID: s.id,
				ThreadID:          ts.threadID,
				RunID:             &runID,
				ProviderThreadID:  &ptID,
				ProviderTurnID:    &turnID,
				Timestamp:         now,
				TurnItem:          turnItem,
			})
		}

	case "usage_update":
		ts.mu.Unlock()
		usage := &domain.TokenUsage{
			UsedTokens: int(upd.Used),
			UpdatedAt:  now,
		}
		if upd.Size > 0 {
			maxTok := int(upd.Size)
			usage.MaxTokens = &maxTok
		}
		if upd.Cost != nil {
			amt := upd.Cost.Amount
			usage.TotalCostUSD = &amt
		}
		s.mu.Lock()
		s.contextReport = usage
		s.mu.Unlock()
		s.emit(provider.ProviderEvent{
			Type:              provider.EventTokenUsageUpdated,
			Driver:            s.Driver(),
			ProviderSessionID: s.id,
			ThreadID:          ts.threadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			Timestamp:         now,
			TokenUsage:        usage,
		})

	default:
		ts.mu.Unlock()
	}
}

func extractUpdateContentText(upd *SessionUpdateEnvelope) string {
	if upd.Content != nil {
		return upd.Content.DisplayText()
	}
	if len(upd.ContentBlocks) == 0 {
		return ""
	}
	var sb strings.Builder
	for _, b := range upd.ContentBlocks {
		sb.WriteString(b.DisplayText())
	}
	return sb.String()
}

func (ts *turnState) toolItemID(toolCallID string) *domain.TurnItemID {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	tracked, ok := ts.tools[toolCallID]
	if !ok {
		return nil
	}
	id := tracked.itemID
	return &id
}

func (s *Session) handleTransportTermination(source *Client, err error) {
	s.mu.Lock()
	if source != nil && s.client != source {
		s.mu.Unlock()
		return
	}
	ts := s.activeTurn
	last := s.lastTurn
	s.mu.Unlock()

	s.cancelAllPendingPermissions()

	if ts != nil {
		s.settleTurn(ts, nil, err)
	} else if last != nil {
		<-last.settleDone
	}
	s.emitSessionExited(err)
	s.closeEvents()
}

func (s *Session) settleTurn(ts *turnState, resp *PromptResponse, promptErr error) {
	ts.mu.Lock()
	if ts.settled {
		ts.mu.Unlock()
		<-ts.settleDone
		return
	}
	ts.settled = true
	interrupted := ts.interrupted

	var (
		assistantMsgID   = ts.assistantMsgID
		assistantText    = ts.assistantText.String()
		reasoningItemID  = ts.reasoningItemID
		reasoningOrdinal = ts.reasoningOrdinal
		reasoningText    = ts.reasoningText.String()
		openTools        []*trackedTool
		openReqs         []domain.RuntimeRequest
	)
	for _, t := range ts.tools {
		if t.state != nil && !IsTerminalToolStatus(t.state.Status) {
			openTools = append(openTools, t)
		}
	}
	for id, r := range ts.openRequests {
		openReqs = append(openReqs, r)
		delete(ts.openRequests, id)
	}
	ts.mu.Unlock()
	defer close(ts.settleDone)

	if s.coalescer != nil {
		s.coalescer.FlushTurn(string(ts.providerTurnID))
	}

	now := time.Now().UTC()
	runID := ts.runID
	ptID := ts.providerThreadID
	turnID := ts.providerTurnID
	nodeID := ts.rootNodeID

	var (
		termStatus        = domain.RunStatusCompleted
		turnStatus        = domain.ProviderTurnCompleted
		toolSettleStatus  = domain.TurnItemStatusCompleted
		failure           *domain.ProviderFailure
		threadDisposition = provider.ThreadDispositionReusable
		reason            string
	)

	switch {
	case promptErr != nil:
		var exitErr *ProcessExitedError
		if interrupted && (errors.Is(promptErr, context.Canceled) || errors.Is(promptErr, provider.ErrSessionStopped)) {
			termStatus = domain.RunStatusCancelled
			turnStatus = domain.ProviderTurnCancelled
			toolSettleStatus = domain.TurnItemStatusCancelled
			reason = "cancelled by user"
		} else if errors.As(promptErr, &exitErr) {
			termStatus = domain.RunStatusFailed
			turnStatus = domain.ProviderTurnFailed
			toolSettleStatus = domain.TurnItemStatusFailed
			threadDisposition = provider.ThreadDispositionBroken
			ae := s.classifyError(promptErr, false)
			f := ae.ToProviderFailure()
			failure = &f
			reason = exitErr.Error()
		} else if errors.Is(promptErr, provider.ErrSessionStopped) {
			termStatus = domain.RunStatusInterrupted
			turnStatus = domain.ProviderTurnInterrupted
			toolSettleStatus = domain.TurnItemStatusInterrupted
			threadDisposition = provider.ThreadDispositionBroken
			reason = "session stopped"
		} else {
			termStatus = domain.RunStatusFailed
			turnStatus = domain.ProviderTurnFailed
			toolSettleStatus = domain.TurnItemStatusFailed
			ae := s.classifyError(promptErr, false)
			f := ae.ToProviderFailure()
			failure = &f
			reason = ae.Error()
		}
	case resp != nil && resp.StopReason == StopReasonCancelled:
		termStatus = domain.RunStatusCancelled
		turnStatus = domain.ProviderTurnCancelled
		toolSettleStatus = domain.TurnItemStatusCancelled
		reason = "cancelled"
	case resp != nil && resp.Error != nil:
		termStatus = domain.RunStatusFailed
		turnStatus = domain.ProviderTurnFailed
		toolSettleStatus = domain.TurnItemStatusFailed
		ae := s.classifyError(resp.Error, false)
		f := ae.ToProviderFailure()
		failure = &f
		reason = resp.Error.Error()
	case resp != nil && resp.StopReason == StopReasonRefusal:
		termStatus = domain.RunStatusFailed
		turnStatus = domain.ProviderTurnFailed
		toolSettleStatus = domain.TurnItemStatusFailed
		reason = "refusal"
		failure = &domain.ProviderFailure{
			Class:   domain.FailureClassProviderError,
			Message: "ACP agent refused to continue the turn",
			Code:    string(StopReasonRefusal),
		}
	default:
		if resp != nil {
			reason = string(resp.StopReason)
		}
	}

	if assistantMsgID != nil && s.coalescer == nil {
		s.emit(provider.ProviderEvent{
			Type:              provider.EventMessageUpdated,
			Driver:            s.Driver(),
			ProviderSessionID: s.id,
			ThreadID:          ts.threadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			Timestamp:         now,
			Message: &domain.ConversationMessage{
				ID:             *assistantMsgID,
				ThreadID:       ts.threadID,
				RunID:          &runID,
				NodeID:         &nodeID,
				Role:           domain.MessageRoleAssistant,
				Text:           assistantText,
				Streaming:      false,
				CreatedBy:      domain.ActorAgent,
				CreationSource: domain.CreationSourceProvider,
				CreatedAt:      ts.startedAt,
				UpdatedAt:      now,
			},
		})
	}

	if reasoningItemID != nil && s.coalescer == nil {
		rStatus := domain.TurnItemStatusCompleted
		if termStatus == domain.RunStatusCancelled || termStatus == domain.RunStatusInterrupted {
			rStatus = domain.TurnItemStatusCancelled
		} else if termStatus == domain.RunStatusFailed {
			rStatus = domain.TurnItemStatusFailed
		}
		s.emit(provider.ProviderEvent{
			Type:              provider.EventTurnItemUpdated,
			Driver:            s.Driver(),
			ProviderSessionID: s.id,
			ThreadID:          ts.threadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			Timestamp:         now,
			TurnItem: &domain.TurnItem{
				ID:               *reasoningItemID,
				Type:             domain.TurnItemReasoning,
				ThreadID:         ts.threadID,
				RunID:            &runID,
				NodeID:           &nodeID,
				ProviderThreadID: &ptID,
				ProviderTurnID:   &turnID,
				Ordinal:          reasoningOrdinal,
				Status:           rStatus,
				Text:             reasoningText,
				Streaming:        false,
				CompletedAt:      &now,
				UpdatedAt:        now,
			},
		})
	}

	for _, t := range openTools {
		if toolSettleStatus == domain.TurnItemStatusCompleted {
			t.state.Status = "completed"
		} else if toolSettleStatus == domain.TurnItemStatusCancelled {
			t.state.Status = "cancelled"
		} else {
			t.state.Status = "failed"
		}
		item := buildToolTurnItem(t, ts, s.Driver(), now)
		item.Status = toolSettleStatus
		item.CompletedAt = &now
		s.emit(provider.ProviderEvent{
			Type:              provider.EventTurnItemUpdated,
			Driver:            s.Driver(),
			ProviderSessionID: s.id,
			ThreadID:          ts.threadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			Timestamp:         now,
			TurnItem:          &item,
		})
	}

	for _, r := range openReqs {
		r.Status = domain.RuntimeRequestCancelled
		r.ResolvedAt = &now
		dec := domain.ApprovalCancel
		r.Decision = &dec
		reqCopy := r
		s.emit(provider.ProviderEvent{
			Type:              provider.EventRuntimeRequestUpdate,
			Driver:            s.Driver(),
			ProviderSessionID: s.id,
			ThreadID:          ts.threadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			Timestamp:         now,
			RuntimeRequest:    &reqCopy,
		})
	}

	var turnUsage *domain.TokenUsage
	if resp != nil && resp.Usage != nil {
		u := &domain.TokenUsage{
			UsedTokens:   int(resp.Usage.TotalTokens),
			InputTokens:  int(resp.Usage.InputTokens),
			OutputTokens: int(resp.Usage.OutputTokens),
			UpdatedAt:    now,
		}
		if resp.Usage.CachedReadTokens != nil {
			u.CachedInputTokens = int(*resp.Usage.CachedReadTokens)
		}
		if resp.Usage.ThoughtTokens != nil {
			u.ReasoningOutputTokens = int(*resp.Usage.ThoughtTokens)
		}
		s.mu.Lock()
		report := s.contextReport
		s.mu.Unlock()
		if report != nil {
			u.UsedTokens, u.MaxTokens, u.TotalCostUSD = report.UsedTokens, report.MaxTokens, report.TotalCostUSD
		}
		turnUsage = u
		s.emit(provider.ProviderEvent{
			Type:              provider.EventTokenUsageUpdated,
			Driver:            s.Driver(),
			ProviderSessionID: s.id,
			ThreadID:          ts.threadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			Timestamp:         now,
			TokenUsage:        u,
		})
	}

	s.mu.Lock()
	if s.activeTurn == ts {
		s.activeTurn = nil
	}
	if threadDisposition == provider.ThreadDispositionBroken {
		s.session.Status = domain.ProviderSessionError
		if failure != nil {
			s.session.LastError = failure.Message
		}
	} else if !s.closed {
		s.session.Status = domain.ProviderSessionReady
	}
	s.session.UpdatedAt = now
	sessSnap := s.session
	s.mu.Unlock()

	pturn := domain.ProviderTurn{
		ID:               turnID,
		ProviderThreadID: ptID,
		NodeID:           nodeID,
		RunAttemptID:     &ts.attemptID,
		NativeThreadRef:  ts.nativeThreadRef,
		Ordinal:          ts.turnOrdinal,
		Status:           turnStatus,
		TokenUsage:       turnUsage,
		Model:            ts.model,
		StartedAt:        &ts.startedAt,
		CompletedAt:      &now,
	}

	s.emit(provider.ProviderEvent{
		Type:              provider.EventTurnUpdated,
		Driver:            s.Driver(),
		ProviderSessionID: s.id,
		ThreadID:          ts.threadID,
		RunID:             &runID,
		ProviderThreadID:  &ptID,
		ProviderTurnID:    &turnID,
		Timestamp:         now,
		ProviderTurn:      &pturn,
	})
	s.emit(provider.ProviderEvent{
		Type:              provider.EventTurnTerminal,
		Driver:            s.Driver(),
		ProviderSessionID: s.id,
		ThreadID:          ts.threadID,
		RunID:             &runID,
		ProviderThreadID:  &ptID,
		ProviderTurnID:    &turnID,
		RunOrdinal:        ts.runOrdinal,
		ProviderTurn:      &pturn,
		TerminalStatus:    termStatus,
		Failure:           failure,
		Reason:            reason,
		ThreadDisposition: threadDisposition,
		Timestamp:         now,
	})
	s.emit(provider.ProviderEvent{
		Type:              provider.EventSessionUpdated,
		Driver:            s.Driver(),
		ProviderSessionID: s.id,
		ThreadID:          ts.threadID,
		Timestamp:         now,
		ProviderSession:   &sessSnap,
	})
}

func (s *Session) emitSessionExited(err error) {
	s.mu.Lock()
	if s.exitedEmitted {
		s.mu.Unlock()
		return
	}
	s.exitedEmitted = true
	now := time.Now().UTC()
	var exitCode *int
	var failure *domain.ProviderFailure
	reason := "session closed"
	if err != nil {
		var exitErr *ProcessExitedError
		if errors.As(err, &exitErr) {
			code := exitErr.ExitCode
			exitCode = &code
			reason = exitErr.Error()
			if exitErr.ExitCode != 0 || exitErr.Signal != "" {
				s.session.Status = domain.ProviderSessionError
				s.session.LastError = exitErr.Error()
				ae := s.classifyError(err, false)
				f := ae.ToProviderFailure()
				failure = &f
			} else {
				s.session.Status = domain.ProviderSessionStopped
			}
		} else {
			s.session.Status = domain.ProviderSessionError
			s.session.LastError = err.Error()
			reason = err.Error()
			ae := s.classifyError(err, false)
			f := ae.ToProviderFailure()
			failure = &f
		}
	} else {
		s.session.Status = domain.ProviderSessionStopped
	}
	s.session.UpdatedAt = now
	sessSnap := s.session
	s.mu.Unlock()

	s.emit(provider.ProviderEvent{
		Type:              provider.EventSessionExited,
		Driver:            s.Driver(),
		ProviderSessionID: s.id,
		ThreadID:          s.threadID,
		Timestamp:         now,
		ProviderSession:   &sessSnap,
		Failure:           failure,
		Reason:            reason,
		ExitCode:          exitCode,
	})
}

func (s *Session) emit(ev provider.ProviderEvent) {
	s.eventsMu.Lock()
	defer s.eventsMu.Unlock()
	if s.eventsClosed {
		return
	}
	select {
	case s.events <- ev:
	default:
		s.events <- ev
	}
}

func (s *Session) closeEvents() {
	s.eventsMu.Lock()
	defer s.eventsMu.Unlock()
	if !s.eventsClosed {
		s.eventsClosed = true
		close(s.events)
	}
}

func buildToolTurnItem(tracked *trackedTool, ts *turnState, driver domain.ProviderDriverKind, now time.Time) domain.TurnItem {
	st := tracked.state
	runID := ts.runID
	ptID := ts.providerThreadID
	turnID := ts.providerTurnID
	nodeID := ts.rootNodeID

	itemType := domain.TurnItemDynamicTool
	switch st.Kind {
	case "execute":
		itemType = domain.TurnItemCommandExecution
	case "edit", "delete", "move":
		itemType = domain.TurnItemFileChange
	case "read":
		itemType = domain.TurnItemFileRead
	case "search":
		itemType = domain.TurnItemFileSearch
	case "fetch":
		itemType = domain.TurnItemWebSearch
	}

	status := domain.TurnItemStatusRunning
	var completedAt *time.Time
	switch NormalizeToolStatus(st.Status) {
	case "pending":
		status = domain.TurnItemStatusPending
	case "in_progress":
		status = domain.TurnItemStatusRunning
	case "completed":
		status = domain.TurnItemStatusCompleted
		completedAt = &now
	case "failed":
		status = domain.TurnItemStatusFailed
		completedAt = &now
	case "cancelled":
		status = domain.TurnItemStatusCancelled
		completedAt = &now
	}

	var fileChanges []domain.FileChangeDetail
	var fileName string
	for _, loc := range st.Locations {
		if fileName == "" {
			fileName = loc.Path
		}
		if itemType == domain.TurnItemFileChange {
			op := st.Kind
			if op == "" {
				op = "modify"
			}
			fileChanges = append(fileChanges, domain.FileChangeDetail{
				Operation: op,
				Path:      loc.Path,
			})
		}
	}

	var edits []domain.TextEdit
	for _, d := range st.Diffs {
		if d.Path == "" {
			continue
		}
		edit := domain.TextEdit{Path: d.Path, New: d.NewText}
		if d.OldText != nil {
			edit.Old = *d.OldText
		}
		edits = append(edits, edit)
	}

	toolName := st.Name
	if toolName == "" {
		toolName = st.Kind
	}

	return domain.TurnItem{
		ID:               tracked.itemID,
		Type:             itemType,
		ThreadID:         ts.threadID,
		RunID:            &runID,
		NodeID:           &nodeID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &turnID,
		NativeItemRef: &domain.ProviderRef{
			Driver:   driver,
			NativeID: st.ToolCallID,
			Strength: domain.NativeRefStrong,
		},
		Ordinal:     tracked.ordinal,
		Status:      status,
		Title:       st.Title,
		ToolName:    toolName,
		Command:     st.Command,
		Input:       st.RawInput,
		Output:      st.Output,
		FileName:    fileName,
		FileChanges: fileChanges,
		Edits:       edits,
		CompletedAt: completedAt,
		UpdatedAt:   now,
	}
}

func buildPlanEvents(upd *SessionUpdateEnvelope, planID domain.PlanID, itemID domain.TurnItemID, ordinal int, ts *turnState, now time.Time) (*domain.PlanArtifact, *domain.TurnItem) {
	runID := ts.runID
	ptID := ts.providerThreadID
	turnID := ts.providerTurnID
	nodeID := ts.rootNodeID

	entries := upd.Entries
	markdown := ""
	if upd.SessionUpdate == "plan_update" && upd.Plan != nil {
		if upd.Plan.Type == "markdown" {
			markdown = upd.Plan.Content
		} else {
			entries = upd.Plan.Entries
		}
	}

	if markdown != "" {
		artifact := &domain.PlanArtifact{
			ID:       planID,
			ThreadID: ts.threadID,
			RunID:    &runID,
			NodeID:   nodeID,
			Kind:     domain.PlanKindProposedPlan,
			Status:   domain.PlanStatusActive,
			Markdown: markdown,
		}
		item := &domain.TurnItem{
			ID:               itemID,
			Type:             domain.TurnItemProposedPlan,
			ThreadID:         ts.threadID,
			RunID:            &runID,
			NodeID:           &nodeID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &turnID,
			Ordinal:          ordinal,
			Status:           domain.TurnItemStatusCompleted,
			PlanID:           &planID,
			Markdown:         markdown,
			UpdatedAt:        now,
		}
		return artifact, item
	}

	steps := make([]domain.PlanStep, 0, len(entries))
	allCompleted := len(entries) > 0
	for i, e := range entries {
		st := "pending"
		switch strings.ToLower(strings.TrimSpace(e.Status)) {
		case "in_progress", "inprogress", "running":
			st = "running"
			allCompleted = false
		case "completed", "done":
			st = "completed"
		default:
			st = "pending"
			allCompleted = false
		}
		text := strings.TrimSpace(e.Content)
		if text == "" {
			text = fmt.Sprintf("Step %d", i+1)
		}
		steps = append(steps, domain.PlanStep{
			ID:     fmt.Sprintf("step_%d", i+1),
			Text:   text,
			Status: st,
		})
	}

	planStatus := domain.PlanStatusActive
	itemStatus := domain.TurnItemStatusRunning
	if allCompleted {
		planStatus = domain.PlanStatusCompleted
		itemStatus = domain.TurnItemStatusCompleted
	}

	artifact := &domain.PlanArtifact{
		ID:       planID,
		ThreadID: ts.threadID,
		RunID:    &runID,
		NodeID:   nodeID,
		Kind:     domain.PlanKindTodoList,
		Status:   planStatus,
		Steps:    steps,
	}
	item := &domain.TurnItem{
		ID:               itemID,
		Type:             domain.TurnItemTodoList,
		ThreadID:         ts.threadID,
		RunID:            &runID,
		NodeID:           &nodeID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &turnID,
		Ordinal:          ordinal,
		Status:           itemStatus,
		PlanID:           &planID,
		Steps:            steps,
		UpdatedAt:        now,
	}
	return artifact, item
}

func (s *Session) classifyResumeError(err error) error {
	failure := s.classifyError(err, true)
	var rpcErr *RPCError
	if errors.As(err, &rpcErr) && failure.Class == domain.FailureClassProviderError {
		failure.Err = fmt.Errorf("%w: %w", provider.ErrNativeThreadUnavailable, err)
	}
	return failure
}

func (s *Session) classifyError(err error, beforePrompt bool) *provider.AdapterError {
	if s.adapter != nil && s.adapter.flavor != nil && s.adapter.flavor.ClassifyError != nil {
		if custom := s.adapter.flavor.ClassifyError(err, beforePrompt); custom != nil {
			return custom
		}
	}
	return classifyACPErrorForDriver(s.Driver(), err, beforePrompt)
}

func classifyACPError(err error, beforePrompt bool) *provider.AdapterError {
	return classifyACPErrorForDriver(domain.DriverACP, err, beforePrompt)
}

func classifyACPErrorForDriver(driver domain.ProviderDriverKind, err error, beforePrompt bool) *provider.AdapterError {
	if err == nil {
		return nil
	}
	var ae *provider.AdapterError
	if errors.As(err, &ae) {
		return ae
	}

	out := &provider.AdapterError{
		Driver:              driver,
		Class:               domain.FailureClassProviderError,
		Message:             err.Error(),
		RefusedBeforePrompt: beforePrompt,
		Err:                 err,
	}

	var rpcErr *RPCError
	if errors.As(err, &rpcErr) {
		out.Code = fmt.Sprintf("%d", rpcErr.Code)
		if rpcErr.Code == ErrCodeAuthRequired {
			out.Class = domain.FailureClassPermissionError
			out.Err = fmt.Errorf("%w: %v", provider.ErrRequiresSignIn, rpcErr)
			return out
		}
		lower := strings.ToLower(rpcErr.Message)
		if strings.Contains(lower, "rate limit") || strings.Contains(lower, "quota") || strings.Contains(lower, "usage limit") {
			out.Class = domain.FailureClassUsageLimit
			out.Retryable = true
			return out
		}
		return out
	}

	var exitErr *ProcessExitedError
	if errors.As(err, &exitErr) {
		out.Class = domain.FailureClassTransportError
		out.Code = fmt.Sprintf("exit_%d", exitErr.ExitCode)
		return out
	}

	var parseErr *ProtocolParseError
	if errors.As(err, &parseErr) {
		out.Class = domain.FailureClassTransportError
		out.Err = fmt.Errorf("%w: %v", provider.ErrProtocol, parseErr)
		return out
	}

	return out
}
