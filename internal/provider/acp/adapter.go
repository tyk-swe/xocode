package acp

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

// Compile-time interface assertions.
var (
	_ provider.ProviderAdapter = (*Adapter)(nil)
	_ provider.ModelDiscoverer = (*Adapter)(nil)
	_ provider.SessionHandle   = (*Session)(nil)
)

// Config configures a generic strict ACP provider adapter.
// No vendor-specific fields or agent-ID hacks belong here; any ACP-compliant
// CLI binary plugs in purely through Command + Args + Env.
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

// Adapter implements provider.ProviderAdapter for any strict ACP JSON-RPC 2.0 CLI agent.
type Adapter struct {
	cfg Config

	catalogMu         sync.RWMutex
	discoveredModels  []provider.ModelInfo
	discoveredDefault string
	hasDiscovered     bool
}

// NewAdapter creates a strict generic ACP ProviderAdapter.
func NewAdapter(cfg Config) *Adapter {
	if cfg.InstanceID == "" {
		cfg.InstanceID = domain.DefaultInstanceIDForDriver(domain.DriverACP)
	}
	if strings.TrimSpace(cfg.DisplayName) == "" {
		cfg.DisplayName = string(cfg.InstanceID)
	}
	return &Adapter{cfg: cfg}
}

// NewAdapterFromConfig constructs an ACP Adapter from a user's ~/.xocode/config.toml provider entry.
func NewAdapterFromConfig(instanceID domain.ProviderInstanceID, cfg config.ProviderInstanceConfig) *Adapter {
	envCopy := make(map[string]string, len(cfg.Env))
	for k, v := range cfg.Env {
		envCopy[k] = v
	}
	return NewAdapter(Config{
		InstanceID:   instanceID,
		DisplayName:  cfg.DisplayName,
		Command:      cfg.Command,
		Args:         append([]string(nil), cfg.Args...),
		Env:          envCopy,
		DefaultModel: cfg.DefaultModel,
		Models:       append([]string(nil), cfg.Models...),
		Workdir:      cfg.Workdir,
	})
}

func (a *Adapter) InstanceID() domain.ProviderInstanceID { return a.cfg.InstanceID }
func (a *Adapter) Driver() domain.ProviderDriverKind     { return domain.DriverACP }
func (a *Adapter) DisplayName() string                   { return a.cfg.DisplayName }

// Capabilities returns the baseline honest capabilities for a generic ACP provider
// before a live `initialize` handshake negotiates agent-specific optional capabilities
// (such as `loadSession`, `session/fork`, or `mcpCapabilities`).
func (a *Adapter) Capabilities() domain.ProviderCapabilities {
	return buildCapabilities(AgentCapabilities{})
}

// buildCapabilities derives honest domain.ProviderCapabilities strictly from the
// agent's advertised ACP AgentCapabilities. Never fakes permission modes, never
// claims rollback or steering, and enables fork/resume/MCP only when advertised.
func buildCapabilities(agentCaps AgentCapabilities) domain.ProviderCapabilities {
	canLoad := agentCaps.LoadSession || (agentCaps.SessionCapabilities != nil && agentCaps.SessionCapabilities.Resume != nil)
	canFork := agentCaps.SessionCapabilities != nil && agentCaps.SessionCapabilities.Fork != nil
	hasMCP := agentCaps.MCPCapabilities != nil && (agentCaps.MCPCapabilities.Stdio || agentCaps.MCPCapabilities.HTTP || agentCaps.MCPCapabilities.SSE || agentCaps.MCPCapabilities.ACP)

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
			SupportsMCPTools:             hasMCP,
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

// Probe passively verifies the configured ACP binary exists on PATH without
// launching an agent process, MCP server, hooks, or login flow.
func (a *Adapter) Probe(ctx context.Context) provider.ProbeResult {
	res := ProbeBinary(ctx, a.cfg.Command)
	models, defModel := a.cachedModelsAndDefault()
	out := provider.ProbeResult{
		InstanceID:     a.cfg.InstanceID,
		Driver:         domain.DriverACP,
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

// OpenSession spawns the configured ACP agent subprocess and completes the
// `initialize` handshake with honest capability negotiation.
func (a *Adapter) OpenSession(ctx context.Context, input provider.OpenSessionInput) (provider.SessionHandle, error) {
	cwd := input.RuntimePolicy.Cwd
	if cwd == "" {
		cwd = a.cfg.Workdir
	}

	tr, err := SpawnTransport(context.Background(), ProcessSpec{
		Command: a.cfg.Command,
		Args:    a.cfg.Args,
		Cwd:     cwd,
		Env:     a.cfg.Env,
	})
	if err != nil {
		return nil, &provider.AdapterError{
			Driver:  domain.DriverACP,
			Class:   domain.FailureClassTransportError,
			Message: fmt.Sprintf("failed to launch ACP command %q", a.cfg.Command),
			Err:     err,
		}
	}

	sessID := input.ProviderSessionID
	if sessID == "" {
		sessID = domain.NewProviderSessionID()
	}

	now := time.Now().UTC()
	s := &Session{
		adapter:    a,
		id:         sessID,
		instanceID: a.cfg.InstanceID,
		cwd:        cwd,
		threadID:   input.ThreadID,
		events:     make(chan provider.ProviderEvent, 256),
		done:       make(chan struct{}),
		session: domain.ProviderSession{
			ID:                 sessID,
			Driver:             domain.DriverACP,
			ProviderInstanceID: a.cfg.InstanceID,
			Status:             domain.ProviderSessionStarting,
			Cwd:                cwd,
			Model:              input.ModelSelection.Model,
			Capabilities:       a.Capabilities(),
			CreatedAt:          now,
			UpdatedAt:          now,
		},
		pendingPerms: make(map[domain.RuntimeRequestID]*pendingPermission),
	}

	opts := ClientOptions{
		ClientInfo:      Implementation{Name: "xocode", Version: "0.1.0"},
		OnSessionUpdate: s.handleSessionUpdate,
		OnPermission:    s.handlePermissionRequest,
		OnTermination:   s.handleTransportTermination,
	}
	if a.cfg.EnableClientFS && cwd != "" {
		opts.ClientFS = &ClientFS{RootDir: cwd}
	}

	client := NewClient(tr, opts)
	s.client = client
	client.Start()

	initResp, err := client.Initialize(ctx)
	if err != nil {
		_ = client.Close()
		s.closeEvents()
		return nil, classifyACPError(err, true)
	}

	negotiatedCaps := buildCapabilities(client.AgentCapabilities())
	s.mu.Lock()
	s.initResp = initResp
	s.session.Capabilities = negotiatedCaps
	s.session.Status = domain.ProviderSessionReady
	s.session.UpdatedAt = time.Now().UTC()
	sessSnap := s.session
	s.mu.Unlock()

	s.emit(provider.ProviderEvent{
		Type:              provider.EventSessionUpdated,
		Driver:            domain.DriverACP,
		ProviderSessionID: s.id,
		ThreadID:          s.threadID,
		Timestamp:         time.Now().UTC(),
		ProviderSession:   &sessSnap,
	})

	return s, nil
}

// Session implements provider.SessionHandle over a live strict ACP Client.
type Session struct {
	adapter    *Adapter
	id         domain.ProviderSessionID
	instanceID domain.ProviderInstanceID
	cwd        string
	threadID   domain.ThreadID
	client     *Client

	mu              sync.Mutex
	initResp        *InitializeResponse
	session         domain.ProviderSession
	providerThread  *domain.ProviderThread
	nativeSessionID string
	activeTurn      *turnState
	lastTurn        *turnState
	contextReport   *domain.TokenUsage
	closed          bool
	exitedEmitted   bool

	permMu       sync.Mutex
	pendingPerms map[domain.RuntimeRequestID]*pendingPermission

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
	rootNodeID       domain.NodeID
	model            string
	startedAt        time.Time
	cancelFunc       context.CancelFunc
	settleDone       chan struct{}

	mu               sync.Mutex
	settled          bool
	interrupted      bool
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
	itemID  domain.TurnItemID
	ordinal int
	state   *ToolCallState
}

type pendingPermission struct {
	req             RequestPermissionRequest
	domainReq       domain.RuntimeRequest
	decisionToOptID map[domain.ApprovalDecision]string
	optIDs          map[string]PermissionOption
	ch              chan RequestPermissionResponse
}

func (s *Session) SessionID() domain.ProviderSessionID   { return s.id }
func (s *Session) InstanceID() domain.ProviderInstanceID { return s.instanceID }
func (s *Session) Driver() domain.ProviderDriverKind     { return domain.DriverACP }
func (s *Session) Events() <-chan provider.ProviderEvent { return s.events }

func (s *Session) ProviderSession() domain.ProviderSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.session
}

// Client exposes the underlying strict ACP Client for inspection/testing.
func (s *Session) Client() *Client { return s.client }

func (s *Session) EnsureThread(ctx context.Context, input provider.EnsureThreadInput) (domain.ProviderThread, error) {
	if err := s.ensureOpen(); err != nil {
		return domain.ProviderThread{}, err
	}

	cwd := input.RuntimePolicy.Cwd
	if cwd == "" {
		cwd = s.cwd
	}

	// Reuse existing native session if already attached, or load if advertised.
	if input.ExistingProviderThread != nil && !input.ForceNewNativeThread &&
		input.ExistingProviderThread.NativeThreadRef != nil &&
		input.ExistingProviderThread.NativeThreadRef.NativeID != "" {
		existingNativeID := input.ExistingProviderThread.NativeThreadRef.NativeID
		s.mu.Lock()
		currentNative := s.nativeSessionID
		s.mu.Unlock()

		if currentNative == existingNativeID {
			pt := *input.ExistingProviderThread
			pt.ProviderSessionID = &s.id
			pt.Status = domain.ProviderThreadIdle
			pt.UpdatedAt = time.Now().UTC()
			s.applyLazySessionSettings(ctx, existingNativeID, input.ModelSelection)
			s.setProviderThread(pt, existingNativeID)
			return pt, nil
		}

		if s.client.CanLoadSession() {
			if _, err := s.client.LoadSession(ctx, existingNativeID, cwd, nil); err == nil {
				s.syncDiscoveredCatalog()
				pt := *input.ExistingProviderThread
				pt.ProviderSessionID = &s.id
				pt.Status = domain.ProviderThreadIdle
				pt.UpdatedAt = time.Now().UTC()
				s.applyLazySessionSettings(ctx, existingNativeID, input.ModelSelection)
				s.setProviderThread(pt, existingNativeID)
				return pt, nil
			}
		}
	}

	resp, err := s.client.NewSession(ctx, cwd, nil)
	if err != nil {
		return domain.ProviderThread{}, classifyACPError(err, true)
	}
	s.syncDiscoveredCatalog()

	s.applyLazySessionSettings(ctx, resp.SessionID, input.ModelSelection)

	now := time.Now().UTC()
	appThreadID := input.ThreadID
	pt := domain.ProviderThread{
		ID:                 domain.NewProviderThreadID(),
		Driver:             domain.DriverACP,
		ProviderInstanceID: s.instanceID,
		ProviderSessionID:  &s.id,
		AppThreadID:        &appThreadID,
		NativeThreadRef: &domain.ProviderRef{
			Driver:   domain.DriverACP,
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
			Driver:  domain.DriverACP,
			Class:   domain.FailureClassValidationError,
			Message: "cannot resume ACP thread without native sessionId",
			Err:     provider.ErrUnsupported,
		}
	}

	nativeID := input.ProviderThread.NativeThreadRef.NativeID
	s.mu.Lock()
	alreadyAttached := s.nativeSessionID == nativeID
	s.mu.Unlock()

	if !alreadyAttached {
		if !s.client.CanLoadSession() {
			return domain.ProviderThread{}, &provider.AdapterError{
				Driver:  domain.DriverACP,
				Class:   domain.FailureClassValidationError,
				Message: "ACP agent does not advertise loadSession capability",
				Err:     provider.ErrUnsupported,
			}
		}
		cwd := s.cwd
		if input.RuntimePolicy != nil && input.RuntimePolicy.Cwd != "" {
			cwd = input.RuntimePolicy.Cwd
		}
		if _, err := s.client.LoadSession(ctx, nativeID, cwd, nil); err != nil {
			return domain.ProviderThread{}, classifyACPError(err, true)
		}
		s.syncDiscoveredCatalog()
	}

	if input.ModelSelection != nil {
		s.applyLazySessionSettings(ctx, nativeID, *input.ModelSelection)
	}

	pt := input.ProviderThread
	pt.ProviderSessionID = &s.id
	pt.Status = domain.ProviderThreadIdle
	pt.Metadata = s.buildThreadMetadata()
	pt.UpdatedAt = time.Now().UTC()
	s.setProviderThread(pt, nativeID)
	return pt, nil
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
	s.mu.Unlock()

	if nativeID == "" {
		return &provider.AdapterError{
			Driver:  domain.DriverACP,
			Class:   domain.FailureClassValidationError,
			Message: "ACP session has no native sessionId; call EnsureThread first",
		}
	}

	// Lazy config application: never fails on unoffered models or "Default" sentinel.
	s.applyLazySessionSettings(ctx, nativeID, input.ModelSelection)

	blocks := s.buildPromptBlocks(input)

	turnCtx, turnCancel := context.WithCancel(context.Background())
	now := time.Now().UTC()
	turnID := domain.NewProviderTurnID()
	ts := &turnState{
		threadID:         input.ThreadID,
		runID:            input.RunID,
		runOrdinal:       input.RunOrdinal,
		providerThreadID: input.ProviderThread.ID,
		providerTurnID:   turnID,
		rootNodeID:       input.RootNodeID,
		model:            input.ModelSelection.Model,
		startedAt:        now,
		cancelFunc:       turnCancel,
		settleDone:       make(chan struct{}),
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
		Driver:            domain.DriverACP,
		ProviderSessionID: s.id,
		ThreadID:          input.ThreadID,
		RunID:             &runIDCopy,
		Timestamp:         now,
		ProviderSession:   &sessSnap,
	})
	s.emit(provider.ProviderEvent{
		Type:              provider.EventTurnStarted,
		Driver:            domain.DriverACP,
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
		defer turnCancel()
		resp, err := s.client.Prompt(turnCtx, nativeID, blocks)
		s.settleTurn(ts, resp, err)
	}()

	return nil
}

func (s *Session) SteerTurn(_ context.Context, _ provider.SteerTurnInput) error {
	return &provider.AdapterError{
		Driver:  domain.DriverACP,
		Class:   domain.FailureClassValidationError,
		Message: "strict ACP does not support active-run steering",
		Err:     provider.ErrSteerUnsupported,
	}
}

func (s *Session) InterruptTurn(ctx context.Context, input provider.InterruptTurnInput) error {
	s.mu.Lock()
	ts := s.activeTurn
	nativeID := s.nativeSessionID
	s.mu.Unlock()

	if ts == nil {
		return nil
	}
	if input.ProviderThread.NativeThreadRef != nil && input.ProviderThread.NativeThreadRef.NativeID != "" {
		nativeID = input.ProviderThread.NativeThreadRef.NativeID
	}

	ts.mu.Lock()
	ts.interrupted = true
	ts.mu.Unlock()

	// Cancel pending permission requests immediately and send session/cancel
	// gated on prompt-active state in Client.Cancel.
	s.cancelAllPendingPermissions()
	_, err := s.client.Cancel(ctx, nativeID)
	if err != nil {
		var exitErr *ProcessExitedError
		if errors.As(err, &exitErr) {
			return nil
		}
		return classifyACPError(err, false)
	}
	return nil
}

func (s *Session) RespondToRuntimeRequest(_ context.Context, input provider.RespondToRequestInput) error {
	s.permMu.Lock()
	pending, ok := s.pendingPerms[input.RequestID]
	if ok {
		delete(s.pendingPerms, input.RequestID)
	}
	s.permMu.Unlock()

	if !ok {
		return &provider.AdapterError{
			Driver:  domain.DriverACP,
			Class:   domain.FailureClassValidationError,
			Message: fmt.Sprintf("runtime request %s is not pending", input.RequestID),
		}
	}

	resp := mapApprovalInputToACPResponse(pending, input)
	select {
	case pending.ch <- resp:
	default:
	}
	return nil
}

func (s *Session) RollbackThread(_ context.Context, _ provider.RollbackThreadInput) (provider.ThreadSnapshot, error) {
	return provider.ThreadSnapshot{}, &provider.AdapterError{
		Driver:  domain.DriverACP,
		Class:   domain.FailureClassValidationError,
		Message: "strict ACP does not support conversation rollback",
		Err:     provider.ErrRollbackUnsupported,
	}
}

func (s *Session) ForkThread(ctx context.Context, input provider.ForkThreadInput) (domain.ProviderThread, error) {
	if err := s.ensureOpen(); err != nil {
		return domain.ProviderThread{}, err
	}
	if !s.client.CanForkSession() {
		return domain.ProviderThread{}, &provider.AdapterError{
			Driver:  domain.DriverACP,
			Class:   domain.FailureClassValidationError,
			Message: "ACP agent does not advertise session/fork capability",
			Err:     provider.ErrForkUnsupported,
		}
	}
	if input.SourceProviderThread.NativeThreadRef == nil || input.SourceProviderThread.NativeThreadRef.NativeID == "" {
		return domain.ProviderThread{}, &provider.AdapterError{
			Driver:  domain.DriverACP,
			Class:   domain.FailureClassValidationError,
			Message: "source ACP thread missing native sessionId",
			Err:     provider.ErrForkUnsupported,
		}
	}

	cwd := s.cwd
	if input.RuntimePolicy != nil && input.RuntimePolicy.Cwd != "" {
		cwd = input.RuntimePolicy.Cwd
	}

	resp, err := s.client.ForkSession(ctx, input.SourceProviderThread.NativeThreadRef.NativeID, cwd, nil)
	if err != nil {
		return domain.ProviderThread{}, classifyACPError(err, true)
	}
	s.syncDiscoveredCatalog()

	if input.ModelSelection != nil {
		s.applyLazySessionSettings(ctx, resp.SessionID, *input.ModelSelection)
	}

	now := time.Now().UTC()
	targetID := input.TargetThreadID
	pt := domain.ProviderThread{
		ID:                 domain.NewProviderThreadID(),
		Driver:             domain.DriverACP,
		ProviderInstanceID: s.instanceID,
		ProviderSessionID:  &s.id,
		AppThreadID:        &targetID,
		NativeThreadRef: &domain.ProviderRef{
			Driver:   domain.DriverACP,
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
		Driver:  domain.DriverACP,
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
	s.mu.Unlock()

	if alreadyClosed {
		<-s.done
		return nil
	}

	s.cancelAllPendingPermissions()
	if ts != nil && ts.cancelFunc != nil {
		ts.cancelFunc()
	}

	err := s.client.Close()
	s.turnWg.Wait()

	// Ensure any active turn is cleanly settled before emitting session exit.
	if ts != nil {
		s.settleTurn(ts, nil, provider.ErrSessionStopped)
	}

	s.emitSessionExited(nil)
	s.closeEvents()
	close(s.done)
	return err
}

// --- Internal helpers ---

func (s *Session) ensureOpen() error {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return provider.ErrSessionStopped
	}
	if termErr := s.client.transport.TerminationError(); termErr != nil {
		return classifyACPError(termErr, true)
	}
	return nil
}

func (s *Session) syncDiscoveredCatalog() {
	if s.adapter == nil || s.client == nil {
		return
	}
	s.adapter.cacheDiscoveredCatalog(s.client.CurrentConfigOptions(), s.client.CurrentModels())
}

func (s *Session) applyLazySessionSettings(ctx context.Context, nativeSessionID string, sel domain.ModelSelection) {
	_, _ = s.client.SetModel(ctx, nativeSessionID, sel.Model)
	if len(sel.Options) == 0 {
		return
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
		_, _ = s.client.SetThoughtLevel(ctx, nativeSessionID, effort)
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
		_, _ = s.client.SetOption(ctx, nativeSessionID, k, sel.Options[k])
	}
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
		Driver:            domain.DriverACP,
		ProviderSessionID: s.id,
		ThreadID:          threadID,
		ProviderThreadID:  &ptID,
		Timestamp:         time.Now().UTC(),
		ProviderThread:    &ptCopy,
	})
}

func (s *Session) buildThreadMetadata() map[string]any {
	meta := make(map[string]any)
	if modes := s.client.CurrentModes(); modes != nil {
		meta["currentModeId"] = modes.CurrentModeID
		meta["availableModes"] = modes.AvailableModes
	}
	if models := s.client.CurrentModels(); models != nil {
		meta["currentModelId"] = models.CurrentModelID
		meta["availableModels"] = models.AvailableModels
	}
	if opts := s.client.CurrentConfigOptions(); len(opts) > 0 {
		meta["configOptions"] = opts
	}
	if cmds := s.client.AvailableCommands(); len(cmds) > 0 {
		meta["availableCommands"] = cmds
	}
	if len(meta) == 0 {
		return nil
	}
	return meta
}

func (s *Session) buildPromptBlocks(input provider.StartTurnInput) []ContentBlock {
	var textParts []string
	for _, note := range input.AppContext {
		if strings.TrimSpace(note.Text) != "" {
			textParts = append(textParts, fmt.Sprintf("<external_%s>%s</external_%s>", note.Key, note.Text, note.Key))
		}
	}
	if input.Message.Text != "" {
		textParts = append(textParts, input.Message.Text)
	}

	caps := s.client.AgentCapabilities()
	supportsImages := caps.PromptCapabilities != nil && caps.PromptCapabilities.Image

	var imageBlocks []ContentBlock
	var fallbackPaths []string
	for _, att := range input.Message.Attachments {
		if att.Kind == "image" && supportsImages && att.Path != "" {
			if data, err := os.ReadFile(att.Path); err == nil {
				mime := att.MimeType
				if mime == "" {
					mime = "image/png"
				}
				imageBlocks = append(imageBlocks, ContentBlock{
					Type:     "image",
					Data:     base64.StdEncoding.EncodeToString(data),
					MimeType: mime,
				})
				continue
			}
		}
		if att.Path != "" {
			fallbackPaths = append(fallbackPaths, att.Path)
		}
	}
	if len(fallbackPaths) > 0 {
		textParts = append(textParts, "Attached files:\n- "+strings.Join(fallbackPaths, "\n- "))
	}

	blocks := make([]ContentBlock, 0, 1+len(imageBlocks))
	if combined := strings.Join(textParts, "\n\n"); combined != "" || len(imageBlocks) == 0 {
		blocks = append(blocks, ContentBlock{Type: "text", Text: combined})
	}
	blocks = append(blocks, imageBlocks...)
	return blocks
}

func (s *Session) handleSessionUpdate(_ SessionNotification, upd *SessionUpdateEnvelope) {
	now := time.Now().UTC()

	// Metadata-level updates can arrive even outside a prompt turn.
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
	case "agent_message_chunk":
		if upd.Content == nil {
			ts.mu.Unlock()
			return
		}
		delta := upd.Content.DisplayText()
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

		s.emit(provider.ProviderEvent{
			Type:              provider.EventTextDelta,
			Driver:            domain.DriverACP,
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
			Driver:            domain.DriverACP,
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

	case "agent_thought_chunk":
		if upd.Content == nil {
			ts.mu.Unlock()
			return
		}
		delta := upd.Content.DisplayText()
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

		s.emit(provider.ProviderEvent{
			Type:              provider.EventReasoningDelta,
			Driver:            domain.DriverACP,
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
			Driver:            domain.DriverACP,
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
		tracked.state = MergeToolCallUpdate(tracked.state, upd)
		item := buildToolTurnItem(tracked, ts, now)
		itemID := tracked.itemID
		outputDelta := ""
		if len(tracked.state.Output) > len(prevOutput) && strings.HasPrefix(tracked.state.Output, prevOutput) {
			outputDelta = tracked.state.Output[len(prevOutput):]
		}
		ts.mu.Unlock()

		if outputDelta != "" && item.Type == domain.TurnItemCommandExecution {
			s.emit(provider.ProviderEvent{
				Type:              provider.EventCommandOutputDelta,
				Driver:            domain.DriverACP,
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
			Driver:            domain.DriverACP,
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
				Driver:            domain.DriverACP,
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
				Driver:            domain.DriverACP,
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
			Driver:            domain.DriverACP,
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

func (s *Session) handlePermissionRequest(ctx context.Context, req RequestPermissionRequest) (RequestPermissionResponse, *RPCError) {
	now := time.Now().UTC()
	reqID := domain.NewRuntimeRequestID()

	s.mu.Lock()
	ts := s.activeTurn
	s.session.Status = domain.ProviderSessionWaiting
	s.session.UpdatedAt = now
	sessSnap := s.session
	s.mu.Unlock()

	var (
		threadID   = s.threadID
		runID      *domain.RunID
		ptID       *domain.ProviderThreadID
		turnID     *domain.ProviderTurnID
		nodeID     domain.NodeID
		toolItemID *domain.TurnItemID
	)
	if ts != nil {
		toolItemID = ts.toolItemID(req.ToolCall.ToolCallID)
		r := ts.runID
		p := ts.providerThreadID
		t := ts.providerTurnID
		threadID = ts.threadID
		runID = &r
		ptID = &p
		turnID = &t
		nodeID = ts.rootNodeID
	}

	options, decToOpt, optByID := buildApprovalOptions(req.Options)
	kind := mapToolKindToRequestKind(req.ToolCall.Kind)
	prompt := FormatPermissionSummary(req)
	reason := ""
	if req.Description != nil {
		reason = *req.Description
	}

	domainReq := domain.RuntimeRequest{
		ID:             reqID,
		ThreadID:       threadID,
		RunID:          runID,
		NodeID:         nodeID,
		ProviderTurnID: turnID,
		NativeRequestRef: &domain.ProviderRef{
			Driver:   domain.DriverACP,
			NativeID: req.ToolCall.ToolCallID,
			Strength: domain.NativeRefStrong,
		},
		ToolItemID: toolItemID,
		Kind:       kind,
		Status:     domain.RuntimeRequestPending,
		Prompt:     prompt,
		Reason:     reason,
		Options:    options,
		ResponseCapability: domain.RuntimeRequestResponseCapability{
			Type:              "live",
			ProviderSessionID: &s.id,
			SupportsFeedback:  false,
		},
		CreatedAt: now,
	}

	pending := &pendingPermission{
		req:             req,
		domainReq:       domainReq,
		decisionToOptID: decToOpt,
		optIDs:          optByID,
		ch:              make(chan RequestPermissionResponse, 1),
	}

	s.permMu.Lock()
	s.pendingPerms[reqID] = pending
	s.permMu.Unlock()

	if ts != nil {
		ts.mu.Lock()
		if !ts.settled {
			ts.openRequests[reqID] = domainReq
		}
		ts.mu.Unlock()
	}

	s.emit(provider.ProviderEvent{
		Type:              provider.EventSessionUpdated,
		Driver:            domain.DriverACP,
		ProviderSessionID: s.id,
		ThreadID:          threadID,
		RunID:             runID,
		Timestamp:         now,
		ProviderSession:   &sessSnap,
	})
	reqCopy := domainReq
	s.emit(provider.ProviderEvent{
		Type:              provider.EventRuntimeRequestUpdate,
		Driver:            domain.DriverACP,
		ProviderSessionID: s.id,
		ThreadID:          threadID,
		RunID:             runID,
		ProviderThreadID:  ptID,
		ProviderTurnID:    turnID,
		Timestamp:         now,
		RuntimeRequest:    &reqCopy,
	})

	// Wait for user decision OR cancellation/process exit.
	var acpResp RequestPermissionResponse
	var resolvedStatus domain.RuntimeRequestStatus
	select {
	case acpResp = <-pending.ch:
		if acpResp.Outcome.Outcome == "cancelled" {
			resolvedStatus = domain.RuntimeRequestCancelled
		} else {
			resolvedStatus = domain.RuntimeRequestResolved
		}
	case <-ctx.Done():
		acpResp = CancelledPermissionResponse()
		resolvedStatus = domain.RuntimeRequestCancelled
	}

	s.permMu.Lock()
	delete(s.pendingPerms, reqID)
	s.permMu.Unlock()

	resolvedAt := time.Now().UTC()
	domainReq.Status = resolvedStatus
	domainReq.ResolvedAt = &resolvedAt
	if acpResp.Outcome.Outcome == "selected" {
		dec := domain.ApprovalDecision(acpResp.Outcome.OptionID)
		domainReq.Decision = &dec
	} else {
		dec := domain.ApprovalCancel
		domainReq.Decision = &dec
	}

	if ts != nil {
		ts.mu.Lock()
		delete(ts.openRequests, reqID)
		settled := ts.settled
		ts.mu.Unlock()
		if !settled {
			reqDone := domainReq
			s.emit(provider.ProviderEvent{
				Type:              provider.EventRuntimeRequestUpdate,
				Driver:            domain.DriverACP,
				ProviderSessionID: s.id,
				ThreadID:          threadID,
				RunID:             runID,
				ProviderThreadID:  ptID,
				ProviderTurnID:    turnID,
				Timestamp:         resolvedAt,
				RuntimeRequest:    &reqDone,
			})
			s.mu.Lock()
			if s.session.Status == domain.ProviderSessionWaiting {
				s.session.Status = domain.ProviderSessionRunning
				s.session.UpdatedAt = resolvedAt
				sn := s.session
				s.mu.Unlock()
				s.emit(provider.ProviderEvent{
					Type:              provider.EventSessionUpdated,
					Driver:            domain.DriverACP,
					ProviderSessionID: s.id,
					ThreadID:          threadID,
					RunID:             runID,
					Timestamp:         resolvedAt,
					ProviderSession:   &sn,
				})
			} else {
				s.mu.Unlock()
			}
		}
	}

	return acpResp, nil
}

func (s *Session) cancelAllPendingPermissions() {
	s.permMu.Lock()
	perms := make([]*pendingPermission, 0, len(s.pendingPerms))
	for id, p := range s.pendingPerms {
		perms = append(perms, p)
		delete(s.pendingPerms, id)
	}
	s.permMu.Unlock()

	for _, p := range perms {
		select {
		case p.ch <- CancelledPermissionResponse():
		default:
		}
	}
}

func (s *Session) handleTransportTermination(err error) {
	s.cancelAllPendingPermissions()

	s.mu.Lock()
	ts := s.activeTurn
	last := s.lastTurn
	s.mu.Unlock()

	if ts != nil {
		s.settleTurn(ts, nil, err)
	} else if last != nil {
		// Wait for any concurrently settling turn to finish emitting EventTurnTerminal
		// before emitting EventSessionExited and closing Events().
		<-last.settleDone
	}
	s.emitSessionExited(err)
	s.closeEvents()
}

// settleTurn guarantees clean terminal settlement for every exit path:
// completion, Stop/Cancel, provider RPC error, or unexpected process crash.
// All open tool calls, open reasoning/assistant items, and pending runtime
// requests are settled before EventTurnTerminal is emitted.
func (s *Session) settleTurn(ts *turnState, resp *PromptResponse, promptErr error) {
	ts.mu.Lock()
	if ts.settled {
		ts.mu.Unlock()
		<-ts.settleDone
		return
	}
	ts.settled = true
	interrupted := ts.interrupted

	// Snapshot open state to settle outside lock.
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

	now := time.Now().UTC()
	runID := ts.runID
	ptID := ts.providerThreadID
	turnID := ts.providerTurnID
	nodeID := ts.rootNodeID

	// Determine terminal status, failure, and thread disposition.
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
			ae := classifyACPError(promptErr, false)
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
			ae := classifyACPError(promptErr, false)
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
		ae := classifyACPError(resp.Error, false)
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

	// 1. Settle streaming assistant message.
	if assistantMsgID != nil {
		s.emit(provider.ProviderEvent{
			Type:              provider.EventMessageUpdated,
			Driver:            domain.DriverACP,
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

	// 2. Settle open reasoning item.
	if reasoningItemID != nil {
		rStatus := domain.TurnItemStatusCompleted
		if termStatus == domain.RunStatusCancelled || termStatus == domain.RunStatusInterrupted {
			rStatus = domain.TurnItemStatusCancelled
		} else if termStatus == domain.RunStatusFailed {
			rStatus = domain.TurnItemStatusFailed
		}
		s.emit(provider.ProviderEvent{
			Type:              provider.EventTurnItemUpdated,
			Driver:            domain.DriverACP,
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

	// 3. Settle any still-open tool calls cleanly.
	for _, t := range openTools {
		if toolSettleStatus == domain.TurnItemStatusCompleted {
			// A tool still marked pending/in_progress when turn ended cleanly is completed;
			// on cancel/error/crash it settles as cancelled/failed/interrupted.
			t.state.Status = "completed"
		} else if toolSettleStatus == domain.TurnItemStatusCancelled {
			t.state.Status = "cancelled"
		} else {
			t.state.Status = "failed"
		}
		item := buildToolTurnItem(t, ts, now)
		item.Status = toolSettleStatus
		item.CompletedAt = &now
		s.emit(provider.ProviderEvent{
			Type:              provider.EventTurnItemUpdated,
			Driver:            domain.DriverACP,
			ProviderSessionID: s.id,
			ThreadID:          ts.threadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			Timestamp:         now,
			TurnItem:          &item,
		})
	}

	// 4. Settle any still-pending runtime requests cleanly.
	for _, r := range openReqs {
		r.Status = domain.RuntimeRequestCancelled
		r.ResolvedAt = &now
		dec := domain.ApprovalCancel
		r.Decision = &dec
		reqCopy := r
		s.emit(provider.ProviderEvent{
			Type:              provider.EventRuntimeRequestUpdate,
			Driver:            domain.DriverACP,
			ProviderSessionID: s.id,
			ThreadID:          ts.threadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			Timestamp:         now,
			RuntimeRequest:    &reqCopy,
		})
	}

	// 5. Emit prompt-level token usage if reported.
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
			Driver:            domain.DriverACP,
			ProviderSessionID: s.id,
			ThreadID:          ts.threadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			Timestamp:         now,
			TokenUsage:        u,
		})
	}

	// 6. Clear active turn & update session state.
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
		Status:           turnStatus,
		TokenUsage:       turnUsage,
		Model:            ts.model,
		StartedAt:        &ts.startedAt,
		CompletedAt:      &now,
	}

	s.emit(provider.ProviderEvent{
		Type:              provider.EventTurnUpdated,
		Driver:            domain.DriverACP,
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
		Driver:            domain.DriverACP,
		ProviderSessionID: s.id,
		ThreadID:          ts.threadID,
		RunID:             &runID,
		ProviderThreadID:  &ptID,
		ProviderTurnID:    &turnID,
		RunOrdinal:        ts.runOrdinal,
		TerminalStatus:    termStatus,
		Failure:           failure,
		Reason:            reason,
		ThreadDisposition: threadDisposition,
		Timestamp:         now,
	})
	s.emit(provider.ProviderEvent{
		Type:              provider.EventSessionUpdated,
		Driver:            domain.DriverACP,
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
				ae := classifyACPError(err, false)
				f := ae.ToProviderFailure()
				failure = &f
			} else {
				s.session.Status = domain.ProviderSessionStopped
			}
		} else {
			s.session.Status = domain.ProviderSessionError
			s.session.LastError = err.Error()
			reason = err.Error()
			ae := classifyACPError(err, false)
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
		Driver:            domain.DriverACP,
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
		// If consumer is slow, block briefly rather than dropping terminal/lifecycle events.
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

// --- Mapping helpers ---

func buildApprovalOptions(native []PermissionOption) ([]domain.ApprovalOption, map[domain.ApprovalDecision]string, map[string]PermissionOption) {
	decToOpt := make(map[domain.ApprovalDecision]string, len(native))
	optByID := make(map[string]PermissionOption, len(native))
	opts := make([]domain.ApprovalOption, 0, len(native)+1)
	hasDecline := false

	for _, o := range native {
		optByID[o.OptionID] = o
		var dec domain.ApprovalDecision
		switch o.Kind {
		case PermissionAllowOnce:
			dec = domain.ApprovalAccept
		case PermissionAllowAlways:
			dec = domain.ApprovalAcceptAlways
		case PermissionRejectOnce, PermissionRejectAlways:
			dec = domain.ApprovalDecline
			hasDecline = true
		default:
			// Pass unknown native option IDs directly as the decision value.
			dec = domain.ApprovalDecision(o.OptionID)
		}
		if _, exists := decToOpt[dec]; !exists {
			decToOpt[dec] = o.OptionID
		}
		label := strings.TrimSpace(o.Name)
		if label == "" {
			label = o.OptionID
		}
		opts = append(opts, domain.ApprovalOption{
			Decision: dec,
			Label:    label,
		})
	}

	// Invariant: every permission request must always allow decline.
	if !hasDecline {
		opts = append(opts, domain.ApprovalOption{
			Decision: domain.ApprovalDecline,
			Label:    "Decline",
		})
	}
	return opts, decToOpt, optByID
}

func mapApprovalInputToACPResponse(pending *pendingPermission, input provider.RespondToRequestInput) RequestPermissionResponse {
	if input.Decision == nil {
		return CancelledPermissionResponse()
	}
	dec := *input.Decision

	// 1. Direct native optionId pass-through unchanged!
	if opt, ok := pending.optIDs[string(dec)]; ok {
		return SelectedPermissionResponse(opt.OptionID)
	}

	// 2. Explicit cancel.
	if dec == domain.ApprovalCancel {
		return CancelledPermissionResponse()
	}

	// 3. Explicit decline: use native reject option if offered, otherwise cancelled.
	if dec == domain.ApprovalDecline {
		return ResolvePermissionDecision(pending.req, "", true)
	}

	// 4. Standard accept / acceptForSession / acceptAlways -> exact native optionId.
	if nativeID, ok := pending.decisionToOptID[dec]; ok {
		return SelectedPermissionResponse(nativeID)
	}
	if dec == domain.ApprovalAcceptForSession {
		if nativeID, ok := pending.decisionToOptID[domain.ApprovalAcceptAlways]; ok {
			return SelectedPermissionResponse(nativeID)
		}
		if nativeID, ok := pending.decisionToOptID[domain.ApprovalAccept]; ok {
			return SelectedPermissionResponse(nativeID)
		}
	}

	// Never fabricate an approval if no matching option was offered.
	return CancelledPermissionResponse()
}

func mapToolKindToRequestKind(kind *string) domain.RequestKind {
	if kind == nil {
		return domain.RequestKindPermission
	}
	switch strings.ToLower(strings.TrimSpace(*kind)) {
	case "execute":
		return domain.RequestKindCommand
	case "read":
		return domain.RequestKindFileRead
	case "edit", "delete", "move":
		return domain.RequestKindFileChange
	default:
		return domain.RequestKindPermission
	}
}

func buildToolTurnItem(tracked *trackedTool, ts *turnState, now time.Time) domain.TurnItem {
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
			Driver:   domain.DriverACP,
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

func classifyACPError(err error, beforePrompt bool) *provider.AdapterError {
	if err == nil {
		return nil
	}
	var ae *provider.AdapterError
	if errors.As(err, &ae) {
		return ae
	}

	out := &provider.AdapterError{
		Driver:              domain.DriverACP,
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
