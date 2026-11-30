package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type Config struct {
	InstanceID       domain.ProviderInstanceID
	DisplayName      string
	Binary           string
	Args             []string
	ExtraArgs        []string
	Env              []string
	HomePath         string
	DefaultModel     string
	Models           []string
	FlushInterval    time.Duration
	InterruptTimeout time.Duration
}

// Adapter implements provider.ProviderAdapter for `codex app-server` over JSON-RPC 2.0 stdio.
type Adapter struct {
	cfg Config
}

// NewAdapter creates a Codex ProviderAdapter.
func NewAdapter(cfg Config) *Adapter {
	if cfg.InstanceID == "" {
		cfg.InstanceID = domain.DefaultInstanceIDForDriver(domain.DriverCodex)
	}
	if cfg.DisplayName == "" {
		cfg.DisplayName = "Codex"
	}
	if cfg.Binary == "" {
		cfg.Binary = "codex"
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = 50 * time.Millisecond
	}
	if cfg.InterruptTimeout <= 0 {
		cfg.InterruptTimeout = 10 * time.Second
	}
	return &Adapter{cfg: cfg}
}

var (
	_ provider.ProviderAdapter = (*Adapter)(nil)
	_ provider.ModelDiscoverer = (*Adapter)(nil)
)

func (a *Adapter) InstanceID() domain.ProviderInstanceID { return a.cfg.InstanceID }
func (a *Adapter) Driver() domain.ProviderDriverKind     { return domain.DriverCodex }
func (a *Adapter) DisplayName() string                   { return a.cfg.DisplayName }

// Capabilities declares honest capabilities backed by Codex app-server JSON-RPC 2.0.
func (a *Adapter) Capabilities() domain.ProviderCapabilities {
	return domain.ProviderCapabilities{
		Sessions: domain.SessionCapabilities{
			SupportsMultipleProviderThreadsPerSession: true,
			SupportsModelSwitchInSession:              true,
			SupportsProviderSwitchingViaHandoff:       true,
			SupportsRuntimeModeSwitchInSession:        true,
			PendingRequestsSurviveRestart:             false,
		},
		Threads: domain.ThreadCapabilities{
			CanCreateEmptyThread:      true,
			CanReadThreadSnapshot:     true,
			CanRollbackThread:         true,
			CanForkThread:             true,
			CanForkFromTurn:           true,
			CanForkWhileSourceRunning: true,
			CanForkFromSubagentThread: false,
			ExposesNativeThreadID:     true,
		},
		Turns: domain.TurnCapabilities{
			ExposesNativeTurnID:                true,
			EmitsTurnStarted:                   true,
			EmitsTurnCompleted:                 true,
			SupportsInterrupt:                  true,
			SupportsNativeResume:               true,
			SupportsActiveSteering:             true,
			ActiveSteeringAcceptsAttachments:   true,
			ActiveSteeringInterruptsTools:      false,
			SupportsSteeringByInterruptRestart: true,
			SupportsQueuedMessages:             true,
			TerminalStatusQuality:              domain.TerminalStatusStrong,
		},
		Streaming: domain.StreamingCapabilities{
			StreamsAssistantText:  true,
			StreamsReasoning:      true,
			StreamsToolOutput:     true,
			StreamsPlanText:       true,
			EmitsMessageCompleted: true,
		},
		Tools: domain.ToolCapabilities{
			ExposesToolItemIDs:           true,
			EmitsToolStarted:             true,
			EmitsToolCompleted:           true,
			EmitsToolOutput:              true,
			SupportsMCPTools:             true,
			SupportsDynamicToolCallbacks: false,
			SupportsBackgroundWait:       false,
		},
		Approvals: domain.ApprovalCapabilities{
			SupportsCommandApproval:           true,
			SupportsFileReadApproval:          true,
			SupportsFileChangeApproval:        true,
			SupportsApplyPatchApproval:        true,
			ApprovalsHaveNativeRequestIDs:     true,
			ApprovalCallbacksAreLiveOnly:      true,
			ApprovalsCanOriginateFromSubagent: true,
		},
		Planning: domain.PlanningCapabilities{
			EmitsPlanUpdated:            true,
			EmitsTodoList:               true,
			EmitsProposedPlan:           true,
			SupportsStructuredQuestions: true,
			PlanDeltasHaveItemIDs:       true,
		},
		Subagents: domain.SubagentCapabilities{
			SupportsSubagents:        true,
			ExposesSubagentThreadIDs: true,
			EmitsSubagentLifecycle:   true,
		},
		Context: domain.ContextCapabilities{
			AcceptsSystemContext:        true,
			AcceptsDeveloperContext:     true,
			AcceptsSyntheticUserContext: true,
			CanGenerateSummaries:        false,
			CanConsumeHandoffSummaries:  true,
			SupportsDeltaHandoff:        true,
			SupportsFullThreadHandoff:   true,
		},
		Checkpointing: domain.CheckpointCapabilities{
			AppCanCheckpointFilesystem:      true,
			SupportsNestedCheckpointScopes:  true,
			ProviderCanRollbackConversation: true,
			ProviderRollbackReturnsSnapshot: true,
			ProviderCanReadConversationSnap: true,
		},
		Identity: domain.IdentityCapabilities{
			NativeThreadIDs:  domain.NativeRefStrong,
			NativeTurnIDs:    domain.NativeRefStrong,
			NativeItemIDs:    domain.NativeRefStrong,
			NativeRequestIDs: domain.NativeRefStrong,
		},
		RuntimePolicy: domain.RuntimePolicyCapabilities{
			Enforcement: domain.RuntimePolicyNative,
			SupportedRuntimeModes: []domain.RuntimeMode{
				domain.RuntimeModeApprovalRequired,
				domain.RuntimeModeAutoAcceptEdits,
				domain.RuntimeModeAuto,
				domain.RuntimeModeFullAccess,
			},
			SupportedInteractionModes: []domain.InteractionMode{
				domain.InteractionModeDefault,
				domain.InteractionModePlan,
			},
		},
	}
}

// Probe performs a passive `codex --version` check without launching app-server or opening a session.
func (a *Adapter) Probe(ctx context.Context) provider.ProbeResult {
	models := provider.MergeModelCatalog(nil, CuratedModels(), a.cfg.Models)
	res := provider.ProbeResult{
		InstanceID:   a.cfg.InstanceID,
		Driver:       domain.DriverCodex,
		DisplayName:  a.cfg.DisplayName,
		DefaultModel: provider.ResolveDefaultModel(models, a.cfg.DefaultModel),
		Models:       models,
		Capabilities: a.Capabilities(),
	}

	execPath, err := exec.LookPath(a.cfg.Binary)
	if err != nil {
		res.Detail = fmt.Sprintf("Codex CLI (%s) not found on PATH", a.cfg.Binary)
		res.Error = err.Error()
		return res
	}
	res.ExecutablePath = execPath
	res.Installed = true

	version, err := ProbeVersion(ctx, execPath, a.cfg.ExtraArgs, prepareCodexEnv(a.cfg.Env, a.cfg.HomePath))
	if err != nil {
		res.Detail = "Codex CLI found but version probe failed"
		res.Error = err.Error()
		return res
	}
	res.Version = version
	parsedVer := ParseCodexVersion(version)
	switch CodexVersionCompatibility(parsedVer) {
	case VersionBroken:
		res.Available = false
		res.Error = fmt.Sprintf("Codex CLI %s is below the minimum compatible version (%s); upgrade to %s or newer", parsedVer, CodexMinNonBrokenVersion, CodexMinSupportedVersion)
		res.Detail = res.Error
		return res
	case VersionUnsupported:
		res.Available = true
		res.Detail = fmt.Sprintf("Codex CLI %s is older than recommended (%s+)", version, CodexMinSupportedVersion)
		return res
	default:
		res.Available = true
		res.Detail = fmt.Sprintf("Codex CLI %s ready", version)
		return res
	}
}

// OpenSession spawns `codex app-server`, runs the `initialize` / `initialized` handshake,
// and returns a live SessionHandle.
func (a *Adapter) OpenSession(ctx context.Context, input provider.OpenSessionInput) (provider.SessionHandle, error) {
	sessionID := input.ProviderSessionID
	if sessionID == "" {
		sessionID = domain.NewProviderSessionID()
	}
	cwd := CanonicalizeCWD(input.RuntimePolicy.Cwd)
	model := NormalizeModel(input.ModelSelection.Model)
	now := time.Now().UTC()

	sess := &Session{
		adapter:         a,
		sessionID:       sessionID,
		threadID:        input.ThreadID,
		cwd:             cwd,
		model:           model,
		runtimePolicy:   input.RuntimePolicy,
		events:          make(chan provider.ProviderEvent, 256),
		stopEmitCh:      make(chan struct{}),
		activeByNative:  make(map[string]*activeTurnState),
		activeByAppID:   make(map[domain.ProviderTurnID]*activeTurnState),
		pendingByThread: make(map[string]*activeTurnState),
		ownThreads:      make(map[string]struct{}),
		toolThreads:     make(map[string]struct{}),
		agents:          make(map[string]*nativeAgent),
		pendingReqs:     make(map[domain.RuntimeRequestID]*pendingRequest),
		providerSess: domain.ProviderSession{
			ID:                 sessionID,
			Driver:             domain.DriverCodex,
			ProviderInstanceID: a.cfg.InstanceID,
			Status:             domain.ProviderSessionStarting,
			Cwd:                cwd,
			Model:              model,
			Capabilities:       a.Capabilities(),
			CreatedAt:          now,
			UpdatedAt:          now,
		},
	}
	sess.coalescer = NewTextDeltaCoalescer(a.cfg.FlushInterval, sess.onCoalescedDelta)

	strictVersion := ""
	if slices.Contains(a.cfg.ExtraArgs, "--strict-config") {
		if ver, verErr := ProbeVersion(ctx, a.cfg.Binary, nil, prepareCodexEnv(a.cfg.Env, a.cfg.HomePath)); verErr == nil {
			strictVersion = ParseCodexVersion(ver)
		}
	}

	clientCtx, cancel := context.WithCancel(context.Background())
	client, err := StartClient(clientCtx, LaunchOptions{
		Binary:              a.cfg.Binary,
		Args:                a.cfg.Args,
		ExtraArgs:           a.cfg.ExtraArgs,
		CWD:                 cwd,
		Env:                 a.cfg.Env,
		HomePath:            a.cfg.HomePath,
		StrictConfigVersion: strictVersion,
	}, sess.handleProcessExit)
	if err != nil {
		cancel()
		sess.coalescer.Close()
		sess.closeEvents()
		return nil, &provider.AdapterError{
			Driver:  domain.DriverCodex,
			Class:   domain.FailureClassTransportError,
			Message: err.Error(),
			Err:     err,
		}
	}
	sess.client = client
	sess.clientCancel = cancel
	sess.registerHandlers(client)

	initRes, err := client.Initialize(ctx)
	if err != nil {
		_ = sess.Close(context.Background())
		return nil, &provider.AdapterError{
			Driver:  domain.DriverCodex,
			Class:   domain.FailureClassTransportError,
			Message: fmt.Sprintf("codex initialize handshake failed: %v", err),
			Err:     err,
		}
	}
	if uaVer := ParseUserAgentVersion(initRes.UserAgent); CodexVersionCompatibility(uaVer) == VersionBroken {
		_ = sess.Close(context.Background())
		return nil, &provider.AdapterError{
			Driver:  domain.DriverCodex,
			Class:   domain.FailureClassProviderError,
			Code:    "unsupported_runtime_version",
			Message: fmt.Sprintf("Codex CLI %s is below the minimum compatible version (%s); upgrade to %s or newer", uaVer, CodexMinNonBrokenVersion, CodexMinSupportedVersion),
		}
	}

	sess.mu.Lock()
	sess.providerSess.Status = domain.ProviderSessionReady
	sess.providerSess.UpdatedAt = time.Now().UTC()
	sess.mu.Unlock()

	return sess, nil
}

func CodexPolicyParams(policy provider.RuntimePolicy) (approvalPolicy any, sandbox string, approvalsReviewer string) {
	switch policy.RuntimeMode {
	case domain.RuntimeModeApprovalRequired:
		approvalPolicy = "untrusted"
		sandbox = "read-only"
		approvalsReviewer = "user"
	case domain.RuntimeModeAutoAcceptEdits:
		approvalPolicy = "on-request"
		sandbox = "workspace-write"
		approvalsReviewer = "user"
	case domain.RuntimeModeAuto:
		approvalPolicy = "on-request"
		sandbox = "workspace-write"
		approvalsReviewer = "auto_review"
	case domain.RuntimeModeFullAccess:
		approvalPolicy = FullAccessApprovalPolicy()
		sandbox = "danger-full-access"
		approvalsReviewer = "user"
	default:
		approvalPolicy = "untrusted"
		sandbox = "read-only"
		approvalsReviewer = "user"
	}
	if policy.ApprovalPolicy != "" {
		if policy.ApprovalPolicy == domain.ApprovalPolicyOnFailure {
			approvalPolicy = "on-request"
		} else {
			approvalPolicy = string(policy.ApprovalPolicy)
		}
	}
	if policy.SandboxPolicy != "" {
		sandbox = string(policy.SandboxPolicy)
	}
	return approvalPolicy, sandbox, approvalsReviewer
}

func codexOptionsFromSelection(opts map[string]any) (effort string, serviceTier string, summary string) {
	summary = "auto"
	if len(opts) == 0 {
		return "", "", summary
	}
	if v, ok := opts["effort"].(string); ok && strings.TrimSpace(v) != "" {
		effort = strings.TrimSpace(v)
	} else if v, ok := opts["reasoningEffort"].(string); ok && strings.TrimSpace(v) != "" {
		effort = strings.TrimSpace(v)
	}
	if v, ok := opts["serviceTier"].(string); ok && strings.TrimSpace(v) != "" {
		serviceTier = strings.TrimSpace(v)
	} else if fast, ok := opts["fastMode"].(bool); ok && fast {
		serviceTier = "priority"
	}
	if v, ok := opts["summary"].(string); ok && strings.TrimSpace(v) != "" {
		summary = strings.TrimSpace(v)
	}
	return effort, serviceTier, summary
}

func turnSandbox(policy provider.RuntimePolicy, approval any, threadSandbox string) string {
	approvalStr, _ := approval.(string)
	if approvalStr == "untrusted" && policy.SandboxPolicy == "" && policy.InteractionMode != domain.InteractionModePlan {
		return "workspace-write"
	}
	return threadSandbox
}

func codexSandboxPolicyObject(sandbox string) map[string]any {
	switch sandbox {
	case "read-only":
		return map[string]any{"type": "readOnly"}
	case "danger-full-access":
		return map[string]any{"type": "dangerFullAccess"}
	default:
		return map[string]any{"type": "workspaceWrite"}
	}
}

type pendingRequest struct {
	request    domain.RuntimeRequest
	turnItem   domain.TurnItem
	agentID    string
	decisionCh chan provider.RespondToRequestInput
	cancelCh   chan struct{}
	cancelOnce sync.Once
}

func (p *pendingRequest) cancel() {
	p.cancelOnce.Do(func() {
		close(p.cancelCh)
	})
}

type activeItemState struct {
	itemID    domain.TurnItemID
	nodeID    domain.NodeID
	messageID domain.MessageID
	nativeID  string
	itemType  domain.TurnItemType
	ordinal   int
	startedAt time.Time
	toolName  string
	command   string
	fileName  string
	pattern   string
	input     any
	settled   bool
}

type activeTurnState struct {
	input           provider.StartTurnInput
	providerTurnID  domain.ProviderTurnID
	nativeThreadID  string
	nativeTurnID    string
	startedAt       time.Time
	turnStartedOnce sync.Once
	turnStartedCh   chan struct{}
	interruptReq    atomic.Bool
	settled         atomic.Bool
	itemSeq         atomic.Int64
	itemsByNative   map[string]*activeItemState
	fileChangeKinds map[string]map[string]PatchChangeKind
	latestError     *TurnErrorPayload
}

func (t *activeTurnState) signalStarted() {
	t.turnStartedOnce.Do(func() {
		close(t.turnStartedCh)
	})
}

func (t *activeTurnState) nextOrdinal() int {
	return int(t.itemSeq.Add(1))
}

// Session implements provider.SessionHandle for one live `codex app-server` child process.
type Session struct {
	adapter       *Adapter
	sessionID     domain.ProviderSessionID
	threadID      domain.ThreadID
	cwd           string
	model         string
	runtimePolicy provider.RuntimePolicy

	client       *Client
	clientCancel context.CancelFunc

	mu              sync.Mutex
	providerSess    domain.ProviderSession
	activeByNative  map[string]*activeTurnState
	activeByAppID   map[domain.ProviderTurnID]*activeTurnState
	pendingByThread map[string]*activeTurnState
	ownThreads      map[string]struct{}
	toolThreads     map[string]struct{}
	agents          map[string]*nativeAgent
	pendingReqs     map[domain.RuntimeRequestID]*pendingRequest
	rateLimitSnap   *RateLimitSnapshot
	closed          bool

	coalescer    *TextDeltaCoalescer
	events       chan provider.ProviderEvent
	stopEmitCh   chan struct{}
	stopEmitOnce sync.Once
	eventsMu     sync.RWMutex
	eventsClosed bool
	settleMu     sync.Mutex
	closeOnce    sync.Once
	exitNotified atomic.Bool
}

var _ provider.SessionHandle = (*Session)(nil)

func (s *Session) SessionID() domain.ProviderSessionID   { return s.sessionID }
func (s *Session) InstanceID() domain.ProviderInstanceID { return s.adapter.cfg.InstanceID }
func (s *Session) Driver() domain.ProviderDriverKind     { return domain.DriverCodex }
func (s *Session) Events() <-chan provider.ProviderEvent { return s.events }

func (s *Session) ProviderSession() domain.ProviderSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.providerSess
}

func (s *Session) markTurnStarted(turn *activeTurnState, nativeTurnID string) {
	if turn == nil {
		return
	}
	if nativeTurnID != "" {
		s.mu.Lock()
		turn.nativeTurnID = nativeTurnID
		if !turn.settled.Load() {
			s.activeByNative[nativeTurnID] = turn
		}
		delete(s.pendingByThread, turn.nativeThreadID)
		s.mu.Unlock()
	}
	turn.signalStarted()
}

func (s *Session) emit(ev provider.ProviderEvent) {
	if ev.Driver == "" {
		ev.Driver = domain.DriverCodex
	}
	if ev.ProviderSessionID == "" {
		ev.ProviderSessionID = s.sessionID
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	s.eventsMu.RLock()
	defer s.eventsMu.RUnlock()
	if s.eventsClosed {
		return
	}
	select {
	case s.events <- ev:
	case <-s.stopEmitCh:
	}
}

func (s *Session) closeEvents() {
	s.stopEmitOnce.Do(func() {
		close(s.stopEmitCh)
	})
	s.eventsMu.Lock()
	defer s.eventsMu.Unlock()
	if !s.eventsClosed {
		s.eventsClosed = true
		close(s.events)
	}
}

func (s *Session) EnsureThread(ctx context.Context, input provider.EnsureThreadInput) (domain.ProviderThread, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return domain.ProviderThread{}, provider.ErrSessionStopped
	}
	s.mu.Unlock()

	cwd := CanonicalizeCWD(input.RuntimePolicy.Cwd)
	if cwd == "" {
		cwd = s.cwd
	}
	model := NormalizeModel(input.ModelSelection.Model)
	approval, sandbox, reviewer := CodexPolicyParams(input.RuntimePolicy)
	_, serviceTier, _ := codexOptionsFromSelection(input.ModelSelection.Options)

	var res ThreadStartResult
	if err := s.client.Request(ctx, "thread/start", ThreadStartParams{
		Model:             model,
		CWD:               cwd,
		ApprovalPolicy:    approval,
		ApprovalsReviewer: reviewer,
		Sandbox:           sandbox,
		ServiceTier:       serviceTier,
		Config:            toolConfig(input.Tools),
	}, &res); err != nil {
		return domain.ProviderThread{}, wrapRPCError(err)
	}
	s.rememberToolThread(res.Thread.ID, input.Tools)
	if resModel := NormalizeModel(res.Thread.Model); resModel != "" {
		s.mu.Lock()
		if s.model == "" {
			s.model = resModel
			s.providerSess.Model = resModel
		}
		s.mu.Unlock()
	}

	now := time.Now().UTC()
	appThreadID := input.ThreadID
	pt := domain.ProviderThread{
		ID:                 domain.NewProviderThreadID(),
		Driver:             domain.DriverCodex,
		ProviderInstanceID: s.adapter.cfg.InstanceID,
		ProviderSessionID:  &s.sessionID,
		AppThreadID:        &appThreadID,
		NativeThreadRef: &domain.ProviderRef{
			Driver:   domain.DriverCodex,
			NativeID: res.Thread.ID,
			Strength: domain.NativeRefStrong,
		},
		Status:    domain.ProviderThreadIdle,
		CreatedAt: now,
		UpdatedAt: now,
	}
	return pt, nil
}

func (s *Session) ResumeThread(ctx context.Context, input provider.ResumeThreadInput) (domain.ProviderThread, error) {
	if input.ProviderThread.NativeThreadRef == nil || strings.TrimSpace(input.ProviderThread.NativeThreadRef.NativeID) == "" {
		return domain.ProviderThread{}, &provider.AdapterError{
			Driver:  domain.DriverCodex,
			Class:   domain.FailureClassValidationError,
			Message: "cannot resume Codex thread without nativeThreadRef",
		}
	}
	nativeID := strings.TrimSpace(input.ProviderThread.NativeThreadRef.NativeID)
	excludeTurns := true
	params := ThreadResumeParams{
		ThreadID:     nativeID,
		ExcludeTurns: &excludeTurns,
		Config:       toolConfig(input.Tools),
	}
	if input.ModelSelection != nil {
		params.Model = NormalizeModel(input.ModelSelection.Model)
	}
	if input.RuntimePolicy != nil {
		params.CWD = CanonicalizeCWD(input.RuntimePolicy.Cwd)
		approval, sandbox, _ := CodexPolicyParams(*input.RuntimePolicy)
		params.ApprovalPolicy = approval
		params.Sandbox = sandbox
	}

	var res ThreadResumeResult
	if err := s.client.Request(ctx, "thread/resume", params, &res); err != nil {
		return domain.ProviderThread{}, wrapRPCError(err)
	}
	s.rememberToolThread(nativeID, input.Tools)

	pt := input.ProviderThread
	pt.ProviderSessionID = &s.sessionID
	pt.Status = domain.ProviderThreadIdle
	pt.UpdatedAt = time.Now().UTC()
	if res.Thread.ID != "" {
		pt.NativeThreadRef = &domain.ProviderRef{
			Driver:   domain.DriverCodex,
			NativeID: res.Thread.ID,
			Strength: domain.NativeRefStrong,
		}
	}
	return pt, nil
}

func (s *Session) StartTurn(ctx context.Context, input provider.StartTurnInput) error {
	if input.ProviderThread.NativeThreadRef == nil || strings.TrimSpace(input.ProviderThread.NativeThreadRef.NativeID) == "" {
		return &provider.AdapterError{
			Driver:              domain.DriverCodex,
			Class:               domain.FailureClassValidationError,
			Message:             "Codex providerThread missing nativeThreadRef",
			RefusedBeforePrompt: true,
		}
	}
	nativeThreadID := strings.TrimSpace(input.ProviderThread.NativeThreadRef.NativeID)

	now := time.Now().UTC()
	turnID := domain.NewProviderTurnID()
	turn := &activeTurnState{
		input:           input,
		providerTurnID:  turnID,
		nativeThreadID:  nativeThreadID,
		startedAt:       now,
		turnStartedCh:   make(chan struct{}),
		itemsByNative:   make(map[string]*activeItemState),
		fileChangeKinds: make(map[string]map[string]PatchChangeKind),
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return provider.ErrSessionStopped
	}
	s.pendingByThread[nativeThreadID] = turn
	s.ownThreads[nativeThreadID] = struct{}{}
	s.activeByAppID[turnID] = turn
	s.providerSess.Status = domain.ProviderSessionRunning
	s.providerSess.UpdatedAt = now
	s.mu.Unlock()

	cwd := CanonicalizeCWD(input.RuntimePolicy.Cwd)
	model := NormalizeModel(input.ModelSelection.Model)
	approval, sandbox, reviewer := CodexPolicyParams(input.RuntimePolicy)
	effort, serviceTier, summary := codexOptionsFromSelection(input.ModelSelection.Options)

	s.mu.Lock()
	effectiveModel := model
	if effectiveModel == "" {
		effectiveModel = s.model
	} else {
		s.model = effectiveModel
		s.providerSess.Model = effectiveModel
	}
	s.mu.Unlock()

	params := TurnStartParams{
		ThreadID:          nativeThreadID,
		Input:             userInput(input.Message, input.AppContext),
		Model:             model,
		CWD:               cwd,
		ApprovalPolicy:    approval,
		ApprovalsReviewer: reviewer,
		SandboxPolicy:     codexSandboxPolicyObject(turnSandbox(input.RuntimePolicy, approval, sandbox)),
		Effort:            effort,
		ServiceTier:       serviceTier,
		Summary:           summary,
	}
	collabMode := "default"
	if input.RuntimePolicy.InteractionMode == domain.InteractionModePlan {
		collabMode = "plan"
	}
	collabSettings := map[string]any{}
	if effectiveModel != "" {
		collabSettings["model"] = effectiveModel
	}
	if effort != "" {
		collabSettings["reasoning_effort"] = effort
	}
	params.CollaborationMode = &CollaborationMode{
		Mode:     collabMode,
		Settings: collabSettings,
	}

	var res TurnStartResult
	if err := s.client.Request(ctx, "turn/start", params, &res); err != nil {
		s.mu.Lock()
		delete(s.pendingByThread, nativeThreadID)
		delete(s.activeByAppID, turnID)
		turn.settled.Store(true)
		s.mu.Unlock()
		wrapped := wrapRPCError(err)
		if ae, ok := wrapped.(*provider.AdapterError); ok {
			ae.RefusedBeforePrompt = true
		}
		return wrapped
	}

	nativeTurnID := res.Turn.ID
	s.mu.Lock()
	delete(s.pendingByThread, nativeThreadID)
	if nativeTurnID != "" {
		turn.nativeTurnID = nativeTurnID
		if !turn.settled.Load() {
			s.activeByNative[nativeTurnID] = turn
		}
	}
	// Codex acknowledges queued turns with startedAt == nil; only mark started immediately if startedAt != nil.
	if res.Turn.StartedAt != nil {
		turn.signalStarted()
	}
	s.mu.Unlock()

	runID := input.RunID
	ptID := input.ProviderThread.ID
	attemptID := input.AttemptID
	var nativeTurnRef *domain.ProviderRef
	if nativeTurnID != "" {
		nativeTurnRef = &domain.ProviderRef{
			Driver:   domain.DriverCodex,
			NativeID: nativeTurnID,
			Strength: domain.NativeRefStrong,
		}
	}
	s.emit(provider.ProviderEvent{
		Type:             provider.EventTurnStarted,
		ThreadID:         input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &turnID,
		ProviderTurn: &domain.ProviderTurn{
			ID:               turnID,
			ProviderThreadID: ptID,
			NodeID:           input.RootNodeID,
			RunAttemptID:     &attemptID,
			NativeTurnRef:    nativeTurnRef,
			NativeThreadRef:  input.ProviderThread.NativeThreadRef,
			Ordinal:          input.ProviderTurnOrdinal,
			Status:           domain.ProviderTurnRunning,
			Model:            model,
			StartedAt:        &now,
		},
	})
	return nil
}

func (s *Session) SteerTurn(ctx context.Context, input provider.SteerTurnInput) error {
	s.mu.Lock()
	turn := s.activeByAppID[input.ProviderTurnID]
	if turn == nil && input.ProviderThread.NativeThreadRef != nil {
		nativeThreadID := input.ProviderThread.NativeThreadRef.NativeID
		for _, cand := range s.activeByNative {
			if cand.nativeThreadID == nativeThreadID && !cand.settled.Load() {
				turn = cand
				break
			}
		}
	}
	var nativeThreadID, nativeTurnID string
	var settled bool
	if turn != nil {
		nativeThreadID = turn.nativeThreadID
		nativeTurnID = turn.nativeTurnID
		settled = turn.settled.Load()
	}
	s.mu.Unlock()

	if turn == nil || settled || nativeTurnID == "" {
		return provider.ErrSteerDeclined
	}

	var res TurnSteerResult
	if err := s.client.Request(ctx, "turn/steer", TurnSteerParams{
		ThreadID:       nativeThreadID,
		ExpectedTurnID: nativeTurnID,
		Input:          userInput(input.Message, nil),
	}, &res); err != nil {
		return wrapRPCError(err)
	}

	runID := input.RunID
	messageID := input.Message.MessageID
	ptID := input.ProviderThread.ID
	turnID := turn.providerTurnID
	s.emit(provider.ProviderEvent{
		Type:             provider.EventSteerUpdated,
		MessageID:        &messageID,
		ThreadID:         input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &turnID,
		SteerStatus:      "completed",
	})
	return nil
}

func (s *Session) InterruptTurn(ctx context.Context, input provider.InterruptTurnInput) error {
	s.mu.Lock()
	turn := s.activeByAppID[input.ProviderTurnID]
	var parentThreadID string
	if input.ProviderThread.NativeThreadRef != nil {
		parentThreadID = input.ProviderThread.NativeThreadRef.NativeID
	}
	if turn != nil {
		parentThreadID = turn.nativeThreadID
	}
	if turn == nil && input.ProviderThread.NativeThreadRef != nil {
		nativeThreadID := input.ProviderThread.NativeThreadRef.NativeID
		turn = s.pendingByThread[nativeThreadID]
		if turn == nil {
			for _, cand := range s.activeByNative {
				if cand.nativeThreadID == nativeThreadID && !cand.settled.Load() {
					turn = cand
					break
				}
			}
		}
	}
	s.mu.Unlock()

	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.adapter.cfg.InterruptTimeout)
		defer cancel()
	}
	return errors.Join(s.interruptTurn(ctx, turn), s.interruptAgents(ctx, parentThreadID))
}

func (s *Session) interruptTurn(ctx context.Context, turn *activeTurnState) error {
	if turn == nil || turn.settled.Load() {
		return nil
	}
	turn.interruptReq.Store(true)

	// Critical V2 rule: gate early Stop on provider's turn/started signal.
	select {
	case <-turn.turnStartedCh:
	case <-s.client.Done():
		return nil
	case <-ctx.Done():
		return provider.ErrInterruptTimeout
	}

	s.mu.Lock()
	nativeThreadID := turn.nativeThreadID
	nativeTurnID := turn.nativeTurnID
	settled := turn.settled.Load()
	s.mu.Unlock()
	if settled || nativeTurnID == "" {
		return nil
	}

	return s.requestInterrupt(ctx, nativeThreadID, nativeTurnID)
}

func (s *Session) requestInterrupt(ctx context.Context, nativeThreadID, nativeTurnID string) error {
	if err := s.client.Request(ctx, "turn/interrupt", TurnInterruptParams{
		ThreadID: nativeThreadID,
		TurnID:   nativeTurnID,
	}, nil); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return provider.ErrInterruptTimeout
		}
		return wrapRPCError(err)
	}
	return nil
}

func (s *Session) RespondToRuntimeRequest(_ context.Context, input provider.RespondToRequestInput) error {
	s.mu.Lock()
	pending, ok := s.pendingReqs[input.RequestID]
	s.mu.Unlock()
	if !ok {
		return &provider.AdapterError{
			Driver:  domain.DriverCodex,
			Class:   domain.FailureClassValidationError,
			Message: fmt.Sprintf("no pending Codex runtime request %s", input.RequestID),
		}
	}

	select {
	case pending.decisionCh <- input:
		return nil
	case <-pending.cancelCh:
		return provider.ErrSessionStopped
	}
}

func (s *Session) RollbackThread(ctx context.Context, input provider.RollbackThreadInput) (provider.ThreadSnapshot, error) {
	if input.ProviderThread.NativeThreadRef == nil || strings.TrimSpace(input.ProviderThread.NativeThreadRef.NativeID) == "" {
		return provider.ThreadSnapshot{}, &provider.AdapterError{
			Driver:  domain.DriverCodex,
			Class:   domain.FailureClassValidationError,
			Message: "cannot roll back Codex thread without nativeThreadRef",
		}
	}
	nativeThreadID := strings.TrimSpace(input.ProviderThread.NativeThreadRef.NativeID)

	var turnsToRemove []domain.ProviderTurn
	var headRef *domain.ProviderRef
	switch input.Target.Type {
	case "thread_start":
		turnsToRemove = append(turnsToRemove, input.ProviderThreadTurns...)
	case "provider_turn":
		if input.Target.ProviderTurn == nil {
			return provider.ThreadSnapshot{}, &provider.AdapterError{
				Driver:  domain.DriverCodex,
				Class:   domain.FailureClassValidationError,
				Message: "cannot roll back Codex thread without a target turn",
			}
		}
		headRef = input.Target.ProviderTurn.NativeTurnRef
		for _, t := range input.ProviderThreadTurns {
			if t.Ordinal > input.Target.ProviderTurn.Ordinal {
				turnsToRemove = append(turnsToRemove, t)
			}
		}
	default:
		return provider.ThreadSnapshot{}, &provider.AdapterError{
			Driver:  domain.DriverCodex,
			Class:   domain.FailureClassValidationError,
			Message: fmt.Sprintf("unsupported rollback target type: %s", input.Target.Type),
		}
	}

	numTurns := len(turnsToRemove)
	if numTurns == 0 {
		pt := input.ProviderThread
		pt.NativeConversationHeadRef = headRef
		pt.Status = domain.ProviderThreadIdle
		pt.UpdatedAt = time.Now().UTC()
		return provider.ThreadSnapshot{ProviderThread: pt}, nil
	}

	excludeTurns := true
	resume := ThreadResumeParams{ThreadID: nativeThreadID, ExcludeTurns: &excludeTurns, Config: toolConfig(input.Tools)}
	if err := s.client.Request(ctx, "thread/resume", resume, &ThreadResumeResult{}); err != nil {
		return provider.ThreadSnapshot{}, wrapRPCError(err)
	}
	s.rememberToolThread(nativeThreadID, input.Tools)

	var res ThreadRevertResult
	err := s.client.Request(ctx, "thread/rollback", ThreadRollbackParams{
		ThreadID: nativeThreadID,
		NumTurns: numTurns,
	}, &res)
	if err != nil {
		var rpcErr *RPCError
		if errors.As(err, &rpcErr) && rpcErr.rejectsMethod("thread/rollback") {
			beforeTurnID := ""
			for _, t := range turnsToRemove {
				if t.NativeTurnRef != nil && t.NativeTurnRef.NativeID != "" {
					beforeTurnID = t.NativeTurnRef.NativeID
					break
				}
			}
			if beforeTurnID == "" {
				keptTurnID := ""
				if headRef != nil {
					keptTurnID = strings.TrimSpace(headRef.NativeID)
				}
				var revertErr error
				if keptTurnID != "" {
					beforeTurnID, revertErr = s.findBeforeTurnAfterKept(ctx, nativeThreadID, keptTurnID, numTurns)
				} else {
					beforeTurnID, revertErr = s.findBeforeTurnByCount(ctx, nativeThreadID, numTurns)
				}
				if revertErr != nil {
					return provider.ThreadSnapshot{}, wrapRPCError(revertErr)
				}
			}
			if beforeTurnID == "" {
				if err = s.client.Request(ctx, "thread/read", map[string]any{
					"threadId":     nativeThreadID,
					"includeTurns": false,
				}, &res); err != nil {
					return provider.ThreadSnapshot{}, wrapRPCError(err)
				}
			} else if err = s.client.Request(ctx, "thread/revert", ThreadRevertParams{
				ThreadID:     nativeThreadID,
				BeforeTurnID: beforeTurnID,
			}, &res); err != nil {
				return provider.ThreadSnapshot{}, wrapRPCError(err)
			}
		} else {
			return provider.ThreadSnapshot{}, wrapRPCError(err)
		}
	}

	pt := input.ProviderThread
	if res.Thread.ID != "" {
		pt.NativeThreadRef = &domain.ProviderRef{
			Driver:   domain.DriverCodex,
			NativeID: res.Thread.ID,
			Strength: domain.NativeRefStrong,
		}
	}
	pt.NativeConversationHeadRef = headRef
	pt.Status = domain.ProviderThreadIdle
	pt.UpdatedAt = time.Now().UTC()
	return provider.ThreadSnapshot{
		ProviderThread: pt,
		RawPayload:     res.Thread,
	}, nil
}

func (s *Session) findBeforeTurnAfterKept(ctx context.Context, threadID, keptTurnID string, expected int) (string, error) {
	var oldestReverted string
	var cursor *string
	visited := make(map[string]struct{})
	for {
		cursorKey := ""
		if cursor != nil {
			cursorKey = *cursor
		}
		if _, seen := visited[cursorKey]; seen {
			return "", errors.New("thread history pagination repeated a cursor")
		}
		visited[cursorKey] = struct{}{}
		limit := min(max(expected+1, 1), 100)
		var page ThreadTurnsListResult
		if err := s.client.Request(ctx, "thread/turns/list", ThreadTurnsListParams{
			ThreadID:      threadID,
			Cursor:        cursor,
			Limit:         limit,
			SortDirection: "desc",
			ItemsView:     "summary",
		}, &page); err != nil {
			return "", err
		}
		for _, turn := range page.Data {
			if turn.ID == keptTurnID {
				return oldestReverted, nil
			}
			oldestReverted = turn.ID
		}
		if page.NextCursor == nil || *page.NextCursor == "" {
			return "", fmt.Errorf("turn %s is not in Codex thread %s", keptTurnID, threadID)
		}
		next := *page.NextCursor
		cursor = &next
	}
}

func (s *Session) findBeforeTurnFromKnown(ctx context.Context, threadID string, nativeTurnIDs []string) (string, error) {
	remaining := make(map[string]struct{}, len(nativeTurnIDs))
	for _, id := range nativeTurnIDs {
		remaining[id] = struct{}{}
	}
	var beforeTurnID string
	var cursor *string
	visited := make(map[string]struct{})
	for len(remaining) > 0 {
		cursorKey := ""
		if cursor != nil {
			cursorKey = *cursor
		}
		if _, seen := visited[cursorKey]; seen {
			return "", errors.New("thread history pagination repeated a cursor")
		}
		visited[cursorKey] = struct{}{}
		var page ThreadTurnsListResult
		if err := s.client.Request(ctx, "thread/turns/list", ThreadTurnsListParams{
			ThreadID:      threadID,
			Cursor:        cursor,
			Limit:         100,
			SortDirection: "desc",
			ItemsView:     "summary",
		}, &page); err != nil {
			return "", err
		}
		for _, turn := range page.Data {
			if _, ok := remaining[turn.ID]; ok {
				delete(remaining, turn.ID)
				beforeTurnID = turn.ID
			}
		}
		if page.NextCursor == nil || *page.NextCursor == "" {
			break
		}
		next := *page.NextCursor
		cursor = &next
	}
	return beforeTurnID, nil
}

func (s *Session) findBeforeTurnByCount(ctx context.Context, threadID string, numTurns int) (string, error) {
	remaining := numTurns
	var beforeTurnID string
	var cursor *string
	visited := make(map[string]struct{})
	for remaining > 0 {
		cursorKey := ""
		if cursor != nil {
			cursorKey = *cursor
		}
		if _, seen := visited[cursorKey]; seen {
			return "", errors.New("thread history pagination repeated a cursor")
		}
		visited[cursorKey] = struct{}{}
		var page ThreadTurnsListResult
		if err := s.client.Request(ctx, "thread/turns/list", ThreadTurnsListParams{
			ThreadID:      threadID,
			Cursor:        cursor,
			Limit:         min(remaining, 100),
			SortDirection: "desc",
			ItemsView:     "summary",
		}, &page); err != nil {
			return "", err
		}
		for _, turn := range page.Data {
			beforeTurnID = turn.ID
			remaining--
			if remaining == 0 {
				break
			}
		}
		if page.NextCursor == nil || *page.NextCursor == "" {
			break
		}
		next := *page.NextCursor
		cursor = &next
	}
	return beforeTurnID, nil
}

var archivedSessionPattern = regexp.MustCompile(`(?i)\bsession \S+ is archived\b|\bcodex unarchive\b`)

func (s *Session) ForkThread(ctx context.Context, input provider.ForkThreadInput) (domain.ProviderThread, error) {
	if input.SourceProviderThread.NativeThreadRef == nil || strings.TrimSpace(input.SourceProviderThread.NativeThreadRef.NativeID) == "" {
		return domain.ProviderThread{}, &provider.AdapterError{
			Driver:  domain.DriverCodex,
			Class:   domain.FailureClassValidationError,
			Message: "cannot fork Codex thread without nativeThreadRef",
		}
	}
	excludeTurns := true
	sourceThreadID := strings.TrimSpace(input.SourceProviderThread.NativeThreadRef.NativeID)
	params := ThreadForkParams{
		ThreadID:     sourceThreadID,
		ExcludeTurns: &excludeTurns,
		Config:       toolConfig(input.Tools),
	}
	if input.ProviderTurnID != nil {
		for _, t := range input.SourceProviderTurns {
			if t.ID == *input.ProviderTurnID && t.NativeTurnRef != nil && t.NativeTurnRef.NativeID != "" {
				params.LastTurnID = t.NativeTurnRef.NativeID
				break
			}
		}
	}
	if input.ModelSelection != nil {
		params.Model = NormalizeModel(input.ModelSelection.Model)
	}
	if input.RuntimePolicy != nil {
		params.CWD = CanonicalizeCWD(input.RuntimePolicy.Cwd)
		approval, sandbox, _ := CodexPolicyParams(*input.RuntimePolicy)
		params.ApprovalPolicy = approval
		params.Sandbox = sandbox
	}

	var res ThreadForkResult
	if err := s.client.Request(ctx, "thread/fork", params, &res); err != nil {
		var rpcErr *RPCError
		if errors.As(err, &rpcErr) && archivedSessionPattern.MatchString(rpcErr.Message) {
			if unarchiveErr := s.client.Request(ctx, "thread/unarchive", map[string]any{"threadId": sourceThreadID}, nil); unarchiveErr != nil {
				return domain.ProviderThread{}, wrapRPCError(unarchiveErr)
			}
			if retryErr := s.client.Request(ctx, "thread/fork", params, &res); retryErr != nil {
				return domain.ProviderThread{}, wrapRPCError(retryErr)
			}
		} else {
			return domain.ProviderThread{}, wrapRPCError(err)
		}
	}
	s.rememberToolThread(res.Thread.ID, input.Tools)

	now := time.Now().UTC()
	targetThreadID := input.TargetThreadID
	return domain.ProviderThread{
		ID:                 domain.NewProviderThreadID(),
		Driver:             domain.DriverCodex,
		ProviderInstanceID: s.adapter.cfg.InstanceID,
		ProviderSessionID:  &s.sessionID,
		AppThreadID:        &targetThreadID,
		NativeThreadRef: &domain.ProviderRef{
			Driver:   domain.DriverCodex,
			NativeID: res.Thread.ID,
			Strength: domain.NativeRefStrong,
		},
		Status: domain.ProviderThreadIdle,
		ForkedFrom: &domain.ProviderThreadForkOrigin{
			ProviderThreadID: input.SourceProviderThread.ID,
			ProviderTurnID:   input.ProviderTurnID,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}, nil
}

func (s *Session) ReadThreadSnapshot(ctx context.Context, providerThread domain.ProviderThread) (provider.ThreadSnapshot, error) {
	if providerThread.NativeThreadRef == nil || strings.TrimSpace(providerThread.NativeThreadRef.NativeID) == "" {
		return provider.ThreadSnapshot{}, &provider.AdapterError{
			Driver:  domain.DriverCodex,
			Class:   domain.FailureClassValidationError,
			Message: "cannot read Codex thread snapshot without nativeThreadRef",
		}
	}
	var res struct {
		Thread ThreadInfo `json:"thread"`
	}
	if err := s.client.Request(ctx, "thread/read", map[string]any{
		"threadId":     providerThread.NativeThreadRef.NativeID,
		"includeTurns": false,
	}, &res); err != nil {
		return provider.ThreadSnapshot{}, wrapRPCError(err)
	}
	pt := providerThread
	pt.UpdatedAt = time.Now().UTC()
	return provider.ThreadSnapshot{
		ProviderThread: pt,
		RawPayload:     res.Thread,
	}, nil
}

func (s *Session) Close(_ context.Context) error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.providerSess.Status = domain.ProviderSessionStopped
		s.providerSess.UpdatedAt = time.Now().UTC()
		s.mu.Unlock()

		s.coalescer.Close()
		s.cancelAllPendingRequests(domain.RuntimeRequestCancelled)

		if s.clientCancel != nil {
			s.clientCancel()
		}
		if s.client != nil {
			_ = s.client.Close()
		}

		s.settleMu.Lock()
		s.settleAllOnExit(nil, true)
		s.emitSessionExited(nil)
		s.settleMu.Unlock()
		s.closeEvents()
	})
	return nil
}

// --- JSON-RPC Notification & Server Request Handlers ---

func (s *Session) registerHandlers(c *Client) {
	c.HandleServerNotification("turn/started", s.onTurnStarted)
	c.HandleServerNotification("turn/completed", s.onTurnCompleted)
	c.HandleServerNotification("item/started", s.onItemStarted)
	c.HandleServerNotification("item/completed", s.onItemCompleted)
	c.HandleServerNotification("item/agentMessage/delta", s.onAgentMessageDelta)
	c.HandleServerNotification("item/reasoning/textDelta", s.onReasoningDelta)
	c.HandleServerNotification("item/reasoning/summaryTextDelta", s.onReasoningDelta)
	c.HandleServerNotification("item/plan/delta", s.onPlanDelta)
	c.HandleServerNotification("item/commandExecution/outputDelta", s.onCommandOutputDelta)
	c.HandleServerNotification("item/fileChange/outputDelta", s.onCommandOutputDelta)
	c.HandleServerNotification("turn/plan/updated", s.onTurnPlanUpdated)
	c.HandleServerNotification("thread/tokenUsage/updated", s.onTokenUsageUpdated)
	c.HandleServerNotification("account/rateLimits/updated", s.onRateLimitsUpdated)
	c.HandleServerNotification("error", s.onErrorNotification)

	c.HandleServerRequest("item/commandExecution/requestApproval", s.onCommandApprovalRequest)
	c.HandleServerRequest("item/fileChange/requestApproval", s.onFileChangeApprovalRequest)
	c.HandleServerRequest("item/permissions/requestApproval", s.onPermissionsApprovalRequest)
	c.HandleServerRequest("item/tool/requestUserInput", s.onUserInputRequest)
	c.HandleServerRequest("execCommandApproval", s.onLegacyExecApprovalRequest)
	c.HandleServerRequest("applyPatchApproval", s.onLegacyApplyPatchApprovalRequest)
	c.HandleServerRequest("mcpServer/elicitation/request", s.onElicitationRequest)
}

func (s *Session) findActiveTurn(threadID, nativeTurnID string) *activeTurnState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if nativeTurnID != "" {
		if t, ok := s.activeByNative[nativeTurnID]; ok {
			return t
		}
	}
	if threadID != "" {
		if t, ok := s.pendingByThread[threadID]; ok {
			if nativeTurnID != "" {
				t.nativeTurnID = nativeTurnID
				s.activeByNative[nativeTurnID] = t
				delete(s.pendingByThread, threadID)
			}
			return t
		}
		for _, t := range s.activeByNative {
			if t.nativeThreadID == threadID && !t.settled.Load() {
				return t
			}
		}
	}
	return nil
}

func (s *Session) onTurnStarted(params json.RawMessage) {
	var n TurnStartedNotification
	if err := json.Unmarshal(params, &n); err != nil {
		return
	}
	if s.startAgentTurn(n.ThreadID, n.Turn.ID) {
		return
	}
	turn := s.findActiveTurn(n.ThreadID, n.Turn.ID)
	if turn == nil {
		return
	}
	s.markTurnStarted(turn, n.Turn.ID)
}

func (s *Session) onTurnCompleted(params json.RawMessage) {
	var n TurnCompletedNotification
	if err := json.Unmarshal(params, &n); err != nil {
		return
	}
	if s.endAgentTurn(n.ThreadID, n.Turn) {
		return
	}
	turn := s.findActiveTurn(n.ThreadID, n.Turn.ID)
	if turn == nil {
		return
	}

	s.mu.Lock()
	if !turn.settled.CompareAndSwap(false, true) {
		s.mu.Unlock()
		return
	}
	if n.Turn.ID != "" {
		turn.nativeTurnID = n.Turn.ID
	}
	nativeTurnID := turn.nativeTurnID
	delete(s.activeByNative, nativeTurnID)
	delete(s.pendingByThread, turn.nativeThreadID)
	snap := s.rateLimitSnap
	latestErr := turn.latestError
	if len(s.activeByNative) == 0 && len(s.pendingByThread) == 0 {
		s.providerSess.Status = domain.ProviderSessionReady
		s.providerSess.UpdatedAt = time.Now().UTC()
	}
	s.mu.Unlock()

	turn.signalStarted()
	s.coalescer.FlushTurn(turn.providerTurnID.String())
	s.mu.Lock()
	delete(s.activeByAppID, turn.providerTurnID)
	s.mu.Unlock()

	now := time.Now().UTC()
	var termStatus domain.RunStatus
	var turnStatus domain.ProviderTurnStatus
	var toolStatus domain.TurnItemStatus
	var domFailure *domain.ProviderFailure

	switch n.Turn.Status {
	case "interrupted":
		termStatus = domain.RunStatusInterrupted
		turnStatus = domain.ProviderTurnInterrupted
		toolStatus = domain.TurnItemStatusInterrupted
	case "failed":
		termStatus = domain.RunStatusFailed
		turnStatus = domain.ProviderTurnFailed
		toolStatus = domain.TurnItemStatusFailed
		errPayload := n.Turn.Error
		if errPayload == nil {
			errPayload = latestErr
		}
		classified := ClassifyTurnError(errPayload, now, snap)
		retryable := classified.Retryable
		domFailure = &domain.ProviderFailure{
			Class:     domain.ProviderFailureClass(classified.Class),
			Message:   classified.Message,
			Code:      classified.Code,
			Retryable: &retryable,
			ResetAt:   classified.ResetAt,
		}
	default:
		if turn.interruptReq.Load() {
			termStatus = domain.RunStatusInterrupted
			turnStatus = domain.ProviderTurnInterrupted
			toolStatus = domain.TurnItemStatusInterrupted
		} else {
			termStatus = domain.RunStatusCompleted
			turnStatus = domain.ProviderTurnCompleted
			toolStatus = domain.TurnItemStatusCompleted
		}
	}

	s.settleOpenItems(turn, toolStatus)
	s.cancelPendingRequestsForTurn(turn.providerTurnID, domain.RuntimeRequestCancelled)

	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	turnID := turn.providerTurnID
	attemptID := turn.input.AttemptID
	var nativeTurnRef *domain.ProviderRef
	if nativeTurnID != "" {
		nativeTurnRef = &domain.ProviderRef{
			Driver:   domain.DriverCodex,
			NativeID: nativeTurnID,
			Strength: domain.NativeRefStrong,
		}
	}
	s.emit(provider.ProviderEvent{
		Type:              provider.EventTurnTerminal,
		ThreadID:          turn.input.ThreadID,
		RunID:             &runID,
		ProviderThreadID:  &ptID,
		ProviderTurnID:    &turnID,
		RunOrdinal:        turn.input.RunOrdinal,
		TerminalStatus:    termStatus,
		Failure:           domFailure,
		ThreadDisposition: provider.ThreadDispositionReusable,
		ProviderTurn: &domain.ProviderTurn{
			ID:               turnID,
			ProviderThreadID: ptID,
			NodeID:           turn.input.RootNodeID,
			RunAttemptID:     &attemptID,
			NativeTurnRef:    nativeTurnRef,
			NativeThreadRef:  turn.input.ProviderThread.NativeThreadRef,
			Ordinal:          turn.input.ProviderTurnOrdinal,
			Status:           turnStatus,
			StartedAt:        &turn.startedAt,
			CompletedAt:      &now,
		},
	})
}

func (s *Session) getOrCreateItem(turn *activeTurnState, nativeID string, itemType domain.TurnItemType) *activeItemState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := turn.itemsByNative[nativeID]; ok {
		return st
	}
	st := &activeItemState{
		itemID:    domain.NewTurnItemID(),
		nodeID:    domain.NewNodeID(),
		nativeID:  nativeID,
		itemType:  itemType,
		ordinal:   turn.nextOrdinal(),
		startedAt: time.Now().UTC(),
	}
	if itemType == domain.TurnItemAssistantMessage {
		st.messageID = domain.NewMessageID()
	}
	turn.itemsByNative[nativeID] = st
	return st
}

func (s *Session) onItemStarted(params json.RawMessage) {
	var n ItemNotification
	if err := json.Unmarshal(params, &n); err != nil {
		return
	}
	if s.handleAgentItem(n, false) {
		return
	}
	turn := s.findActiveTurn(n.ThreadID, n.TurnID)
	if turn == nil {
		return
	}
	s.markTurnStarted(turn, n.TurnID)
	s.projectItem(turn, n.Item, false)
}

func (s *Session) onItemCompleted(params json.RawMessage) {
	var n ItemNotification
	if err := json.Unmarshal(params, &n); err != nil {
		return
	}
	if s.handleAgentItem(n, true) {
		return
	}
	turn := s.findActiveTurn(n.ThreadID, n.TurnID)
	if turn == nil {
		return
	}
	s.markTurnStarted(turn, n.TurnID)
	s.projectItem(turn, n.Item, true)
}

func classifyCommand(actions []CommandAction) (itemType domain.TurnItemType, fileName, pattern string) {
	if len(actions) == 0 {
		return domain.TurnItemCommandExecution, "", ""
	}
	itemType = domain.TurnItemFileRead
	for _, action := range actions {
		switch action.Type {
		case "read":
		case "search", "listFiles":
			itemType = domain.TurnItemFileSearch
		default:
			return domain.TurnItemCommandExecution, "", ""
		}
	}
	switch {
	case len(actions) > 1:
		return itemType, "", ""
	case itemType == domain.TurnItemFileRead:
		return itemType, actions[0].Path, ""
	default:
		return itemType, "", actions[0].Query
	}
}

func (s *Session) projectItem(turn *activeTurnState, item ThreadItem, completed bool) {
	now := time.Now().UTC()
	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	turnID := turn.providerTurnID

	switch item.Type {
	case "agentMessage":
		st := s.getOrCreateItem(turn, item.ID, domain.TurnItemAssistantMessage)
		if completed {
			s.mu.Lock()
			st.settled = true
			s.mu.Unlock()
			s.coalescer.Complete(turn.providerTurnID.String(), item.ID, "text", item.Text, false)
		}

	case "reasoning":
		st := s.getOrCreateItem(turn, item.ID, domain.TurnItemReasoning)
		if completed {
			s.mu.Lock()
			st.settled = true
			s.mu.Unlock()
			finalText := strings.Join(item.Summary, "\n")
			if finalText == "" {
				var contentParts []string
				_ = json.Unmarshal(item.Content, &contentParts)
				finalText = strings.Join(contentParts, "\n")
			}
			s.coalescer.Complete(turn.providerTurnID.String(), item.ID, "reasoning", finalText, false)
		}

	case "plan":
		st := s.getOrCreateItem(turn, item.ID, domain.TurnItemProposedPlan)
		if completed {
			s.mu.Lock()
			st.settled = true
			s.mu.Unlock()
			s.coalescer.Complete(turn.providerTurnID.String(), item.ID, "plan", item.Text, false)
			planID := domain.NewPlanID()
			s.emit(provider.ProviderEvent{
				Type:             provider.EventPlanUpdated,
				ThreadID:         turn.input.ThreadID,
				RunID:            &runID,
				ProviderThreadID: &ptID,
				ProviderTurnID:   &turnID,
				Plan: &domain.PlanArtifact{
					ID:       planID,
					ThreadID: turn.input.ThreadID,
					RunID:    &runID,
					NodeID:   st.nodeID,
					Kind:     domain.PlanKindProposedPlan,
					Status:   domain.PlanStatusActive,
					Markdown: item.Text,
				},
			})
		}

	case "commandExecution":
		st := s.getOrCreateItem(turn, item.ID, domain.TurnItemCommandExecution)
		s.mu.Lock()
		st.command = item.Command
		st.toolName = "command"
		st.itemType, st.fileName, st.pattern = classifyCommand(item.CommandActions)
		if completed {
			st.settled = true
		}
		stCopy := *st
		s.mu.Unlock()

		status := mapCodexItemStatus(item.Status, completed)
		var completedAt *time.Time
		if completed {
			completedAt = &now
		}
		s.emit(provider.ProviderEvent{
			Type:             provider.EventTurnItemUpdated,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &turnID,
			TurnItem: &domain.TurnItem{
				ID:               stCopy.itemID,
				Type:             stCopy.itemType,
				ThreadID:         turn.input.ThreadID,
				RunID:            &runID,
				NodeID:           &stCopy.nodeID,
				ProviderThreadID: &ptID,
				ProviderTurnID:   &turnID,
				NativeItemRef: &domain.ProviderRef{
					Driver:   domain.DriverCodex,
					NativeID: item.ID,
					Strength: domain.NativeRefStrong,
				},
				Ordinal:     stCopy.ordinal,
				Status:      status,
				ToolName:    "command",
				Command:     item.Command,
				FileName:    stCopy.fileName,
				Pattern:     stCopy.pattern,
				Output:      item.AggregatedOutput,
				ExitCode:    item.ExitCode,
				StartedAt:   &stCopy.startedAt,
				CompletedAt: completedAt,
				UpdatedAt:   now,
			},
		})

	case "fileChange":
		st := s.getOrCreateItem(turn, item.ID, domain.TurnItemFileChange)
		s.mu.Lock()
		if len(item.Changes) > 0 {
			kinds := make(map[string]PatchChangeKind, len(item.Changes))
			for _, ch := range item.Changes {
				kinds[ch.Path] = ch.Kind
			}
			turn.fileChangeKinds[item.ID] = kinds
		}
		if completed {
			st.settled = true
		}
		stCopy := *st
		s.mu.Unlock()

		changes := make([]domain.FileChangeDetail, 0, len(item.Changes))
		for _, ch := range item.Changes {
			detail := domain.FileChangeDetail{
				Operation: ch.Kind.Type,
				Path:      ch.Path,
			}
			if ch.Kind.Type == "update" && ch.Kind.MovePath != "" {
				detail.OldPath = ch.Path
				detail.Path = ch.Kind.MovePath
			}
			changes = append(changes, detail)
		}
		diffStr := FormatMultiFilePatch(item.Changes)
		fileName := ""
		if len(changes) > 0 {
			fileName = changes[0].Path
		}
		status := mapCodexItemStatus(item.Status, completed)
		var completedAt *time.Time
		if completed {
			completedAt = &now
		}
		s.emit(provider.ProviderEvent{
			Type:             provider.EventTurnItemUpdated,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &turnID,
			TurnItem: &domain.TurnItem{
				ID:               stCopy.itemID,
				Type:             domain.TurnItemFileChange,
				ThreadID:         turn.input.ThreadID,
				RunID:            &runID,
				NodeID:           &stCopy.nodeID,
				ProviderThreadID: &ptID,
				ProviderTurnID:   &turnID,
				NativeItemRef: &domain.ProviderRef{
					Driver:   domain.DriverCodex,
					NativeID: item.ID,
					Strength: domain.NativeRefStrong,
				},
				Ordinal:     stCopy.ordinal,
				Status:      status,
				ToolName:    "fileChange",
				FileName:    fileName,
				DiffStr:     diffStr,
				FileChanges: changes,
				StartedAt:   &stCopy.startedAt,
				CompletedAt: completedAt,
				UpdatedAt:   now,
			},
		})

	case "mcpToolCall", "dynamicToolCall":
		st := s.getOrCreateItem(turn, item.ID, domain.TurnItemDynamicTool)
		toolName := item.Tool
		if item.Type == "mcpToolCall" && item.Server != "" {
			toolName = item.Server + "." + item.Tool
		} else if item.Namespace != "" {
			toolName = item.Namespace + "." + item.Tool
		}
		var args any
		if len(item.Arguments) > 0 {
			_ = json.Unmarshal(item.Arguments, &args)
		}
		output := ""
		if item.Error != nil && item.Error.Message != "" {
			output = item.Error.Message
		} else if len(item.Result) > 0 {
			output = string(item.Result)
		} else if len(item.ContentItems) > 0 {
			output = string(item.ContentItems)
		}

		s.mu.Lock()
		st.toolName = toolName
		st.input = args
		if completed {
			st.settled = true
		}
		stCopy := *st
		s.mu.Unlock()

		status := mapCodexItemStatus(item.Status, completed)
		var completedAt *time.Time
		if completed {
			completedAt = &now
		}
		s.emit(provider.ProviderEvent{
			Type:             provider.EventTurnItemUpdated,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &turnID,
			TurnItem: &domain.TurnItem{
				ID:               stCopy.itemID,
				Type:             domain.TurnItemDynamicTool,
				ThreadID:         turn.input.ThreadID,
				RunID:            &runID,
				NodeID:           &stCopy.nodeID,
				ProviderThreadID: &ptID,
				ProviderTurnID:   &turnID,
				NativeItemRef: &domain.ProviderRef{
					Driver:   domain.DriverCodex,
					NativeID: item.ID,
					Strength: domain.NativeRefStrong,
				},
				Ordinal:     stCopy.ordinal,
				Status:      status,
				ToolName:    toolName,
				Input:       args,
				Output:      output,
				StartedAt:   &stCopy.startedAt,
				CompletedAt: completedAt,
				UpdatedAt:   now,
			},
		})
	}
}

func (s *Session) onAgentMessageDelta(params json.RawMessage) {
	var n TextDeltaNotification
	if err := json.Unmarshal(params, &n); err != nil {
		return
	}
	turn := s.findActiveTurn(n.ThreadID, n.TurnID)
	if turn == nil {
		return
	}
	s.markTurnStarted(turn, n.TurnID)
	s.getOrCreateItem(turn, n.ItemID, domain.TurnItemAssistantMessage)
	s.coalescer.Append(turn.providerTurnID.String(), n.ItemID, "text", n.Delta)
}

func (s *Session) onReasoningDelta(params json.RawMessage) {
	var n TextDeltaNotification
	if err := json.Unmarshal(params, &n); err != nil {
		return
	}
	turn := s.findActiveTurn(n.ThreadID, n.TurnID)
	if turn == nil {
		return
	}
	s.markTurnStarted(turn, n.TurnID)
	s.getOrCreateItem(turn, n.ItemID, domain.TurnItemReasoning)
	s.coalescer.Append(turn.providerTurnID.String(), n.ItemID, "reasoning", n.Delta)
}

func (s *Session) onPlanDelta(params json.RawMessage) {
	var n TextDeltaNotification
	if err := json.Unmarshal(params, &n); err != nil {
		return
	}
	turn := s.findActiveTurn(n.ThreadID, n.TurnID)
	if turn == nil {
		return
	}
	s.markTurnStarted(turn, n.TurnID)
	s.getOrCreateItem(turn, n.ItemID, domain.TurnItemProposedPlan)
	s.coalescer.Append(turn.providerTurnID.String(), n.ItemID, "plan", n.Delta)
}

func (s *Session) onCommandOutputDelta(params json.RawMessage) {
	var n TextDeltaNotification
	if err := json.Unmarshal(params, &n); err != nil {
		return
	}
	turn := s.findActiveTurn(n.ThreadID, n.TurnID)
	if turn == nil {
		return
	}
	st := s.getOrCreateItem(turn, n.ItemID, domain.TurnItemCommandExecution)
	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	turnID := turn.providerTurnID
	itemID := st.itemID
	s.emit(provider.ProviderEvent{
		Type:             provider.EventCommandOutputDelta,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &turnID,
		ItemID:           &itemID,
		Delta:            n.Delta,
	})
}

func (s *Session) onTurnPlanUpdated(params json.RawMessage) {
	var n TurnPlanUpdatedNotification
	if err := json.Unmarshal(params, &n); err != nil {
		return
	}
	turn := s.findActiveTurn(n.ThreadID, n.TurnID)
	if turn == nil {
		return
	}
	steps := make([]domain.PlanStep, 0, len(n.Plan))
	for i, step := range n.Plan {
		st := "pending"
		switch step.Status {
		case "inProgress":
			st = "running"
		case "completed":
			st = "completed"
		}
		text := strings.TrimSpace(step.Step)
		if text == "" {
			text = fmt.Sprintf("Step %d", i+1)
		}
		steps = append(steps, domain.PlanStep{
			ID:     fmt.Sprintf("step-%d", i+1),
			Text:   text,
			Status: st,
		})
	}

	now := time.Now().UTC()
	st := s.getOrCreateItem(turn, "turn-plan:"+n.TurnID, domain.TurnItemTodoList)
	planID := domain.NewPlanID()
	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	turnID := turn.providerTurnID

	s.emit(provider.ProviderEvent{
		Type:             provider.EventPlanUpdated,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &turnID,
		Plan: &domain.PlanArtifact{
			ID:          planID,
			ThreadID:    turn.input.ThreadID,
			RunID:       &runID,
			NodeID:      st.nodeID,
			Kind:        domain.PlanKindTodoList,
			Status:      domain.PlanStatusActive,
			Steps:       steps,
			Explanation: n.Explanation,
		},
	})
	s.emit(provider.ProviderEvent{
		Type:             provider.EventTurnItemUpdated,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &turnID,
		TurnItem: &domain.TurnItem{
			ID:               st.itemID,
			Type:             domain.TurnItemTodoList,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			NodeID:           &st.nodeID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &turnID,
			Ordinal:          st.ordinal,
			Status:           domain.TurnItemStatusCompleted,
			PlanID:           &planID,
			Steps:            steps,
			Explanation:      n.Explanation,
			StartedAt:        &st.startedAt,
			CompletedAt:      &now,
			UpdatedAt:        now,
		},
	})
}

func (s *Session) onTokenUsageUpdated(params json.RawMessage) {
	var n ThreadTokenUsageUpdatedNotification
	if err := json.Unmarshal(params, &n); err != nil {
		return
	}
	turn := s.findActiveTurn(n.ThreadID, n.TurnID)
	if turn == nil {
		return
	}
	now := time.Now().UTC()
	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	turnID := turn.providerTurnID

	var maxTok *int
	if n.TokenUsage.ModelContextWindow != nil {
		v := int(*n.TokenUsage.ModelContextWindow)
		maxTok = &v
	}
	s.emit(provider.ProviderEvent{
		Type:             provider.EventTokenUsageUpdated,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &turnID,
		TokenUsage: &domain.TokenUsage{
			UsedTokens:            max(0, int(n.TokenUsage.Last.TotalTokens)),
			MaxTokens:             maxTok,
			InputTokens:           max(0, int(n.TokenUsage.Last.InputTokens)),
			CachedInputTokens:     max(0, int(n.TokenUsage.Last.CachedInputTokens)),
			OutputTokens:          max(0, int(n.TokenUsage.Last.OutputTokens)),
			ReasoningOutputTokens: max(0, int(n.TokenUsage.Last.ReasoningOutputTokens)),
			UpdatedAt:             now,
		},
	})
}

func (s *Session) onRateLimitsUpdated(params json.RawMessage) {
	var n AccountRateLimitsUpdatedNotification
	if err := json.Unmarshal(params, &n); err != nil {
		return
	}
	s.mu.Lock()
	s.rateLimitSnap = MergeRateLimits(s.rateLimitSnap, n.RateLimits)
	s.mu.Unlock()
}

func (s *Session) onErrorNotification(params json.RawMessage) {
	var n ErrorNotification
	if err := json.Unmarshal(params, &n); err != nil {
		return
	}
	turn := s.findActiveTurn(n.ThreadID, n.TurnID)
	if turn == nil {
		return
	}
	if !n.WillRetry {
		s.mu.Lock()
		cp := n.Error
		turn.latestError = &cp
		s.mu.Unlock()
	}
}

func (s *Session) onCoalescedDelta(upd TextDeltaUpdate) {
	s.mu.Lock()
	turn := s.activeByAppID[domain.ProviderTurnID(upd.TurnID)]
	var st *activeItemState
	if turn != nil {
		st = turn.itemsByNative[upd.ItemID]
	}
	s.mu.Unlock()
	if turn == nil || st == nil {
		return
	}

	now := time.Now().UTC()
	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	turnID := turn.providerTurnID
	itemID := st.itemID
	var completedAt *time.Time
	status := domain.TurnItemStatusRunning
	if upd.Completed {
		status = domain.TurnItemStatusCompleted
		completedAt = &now
	}

	switch upd.Kind {
	case "reasoning":
		if upd.Delta != "" {
			s.emit(provider.ProviderEvent{
				Type:             provider.EventReasoningDelta,
				ThreadID:         turn.input.ThreadID,
				RunID:            &runID,
				ProviderThreadID: &ptID,
				ProviderTurnID:   &turnID,
				ItemID:           &itemID,
				Delta:            upd.Delta,
			})
		}
		s.emit(provider.ProviderEvent{
			Type:             provider.EventTurnItemUpdated,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &turnID,
			TurnItem: &domain.TurnItem{
				ID:               itemID,
				Type:             domain.TurnItemReasoning,
				ThreadID:         turn.input.ThreadID,
				RunID:            &runID,
				NodeID:           &st.nodeID,
				ProviderThreadID: &ptID,
				ProviderTurnID:   &turnID,
				NativeItemRef: &domain.ProviderRef{
					Driver:   domain.DriverCodex,
					NativeID: upd.ItemID,
					Strength: domain.NativeRefStrong,
				},
				Ordinal:     st.ordinal,
				Status:      status,
				Text:        upd.Text,
				Streaming:   !upd.Completed,
				StartedAt:   &st.startedAt,
				CompletedAt: completedAt,
				UpdatedAt:   now,
			},
		})

	case "plan":
		s.emit(provider.ProviderEvent{
			Type:             provider.EventTurnItemUpdated,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &turnID,
			TurnItem: &domain.TurnItem{
				ID:               itemID,
				Type:             domain.TurnItemProposedPlan,
				ThreadID:         turn.input.ThreadID,
				RunID:            &runID,
				NodeID:           &st.nodeID,
				ProviderThreadID: &ptID,
				ProviderTurnID:   &turnID,
				NativeItemRef: &domain.ProviderRef{
					Driver:   domain.DriverCodex,
					NativeID: upd.ItemID,
					Strength: domain.NativeRefStrong,
				},
				Ordinal:     st.ordinal,
				Status:      status,
				Markdown:    upd.Text,
				Streaming:   !upd.Completed,
				StartedAt:   &st.startedAt,
				CompletedAt: completedAt,
				UpdatedAt:   now,
			},
		})

	default: // assistant text
		msgID := st.messageID
		if upd.Delta != "" {
			s.emit(provider.ProviderEvent{
				Type:             provider.EventTextDelta,
				ThreadID:         turn.input.ThreadID,
				RunID:            &runID,
				ProviderThreadID: &ptID,
				ProviderTurnID:   &turnID,
				MessageID:        &msgID,
				ItemID:           &itemID,
				Delta:            upd.Delta,
			})
		}
		s.emit(provider.ProviderEvent{
			Type:             provider.EventMessageUpdated,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &turnID,
			Message: &domain.ConversationMessage{
				ID:             msgID,
				ThreadID:       turn.input.ThreadID,
				RunID:          &runID,
				NodeID:         &st.nodeID,
				Role:           domain.MessageRoleAssistant,
				Text:           upd.Text,
				Streaming:      !upd.Completed,
				CreatedBy:      domain.ActorAgent,
				CreationSource: domain.CreationSourceProvider,
				CreatedAt:      st.startedAt,
				UpdatedAt:      now,
			},
		})
		s.emit(provider.ProviderEvent{
			Type:             provider.EventTurnItemUpdated,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &turnID,
			TurnItem: &domain.TurnItem{
				ID:               itemID,
				Type:             domain.TurnItemAssistantMessage,
				ThreadID:         turn.input.ThreadID,
				RunID:            &runID,
				NodeID:           &st.nodeID,
				ProviderThreadID: &ptID,
				ProviderTurnID:   &turnID,
				NativeItemRef: &domain.ProviderRef{
					Driver:   domain.DriverCodex,
					NativeID: upd.ItemID,
					Strength: domain.NativeRefStrong,
				},
				Ordinal:        st.ordinal,
				Status:         status,
				MessageID:      &msgID,
				Text:           upd.Text,
				Streaming:      !upd.Completed,
				CreatedBy:      domain.ActorAgent,
				CreationSource: domain.CreationSourceProvider,
				StartedAt:      &st.startedAt,
				CompletedAt:    completedAt,
				UpdatedAt:      now,
			},
		})
	}
}

// --- Server-Initiated Request Handlers (Approvals & User Input) ---

func (s *Session) toolItemID(turn *activeTurnState, nativeItemID string) *domain.TurnItemID {
	s.mu.Lock()
	defer s.mu.Unlock()
	state, ok := turn.itemsByNative[nativeItemID]
	if !ok {
		return nil
	}
	id := state.itemID
	return &id
}

func (s *Session) awaitApproval(
	ctx context.Context,
	turn *activeTurnState,
	asking *agentAsker,
	nativeReqID string,
	nativeItemID string,
	kind domain.RequestKind,
	prompt string,
	reason string,
	options []domain.ApprovalOption,
) (domain.ApprovalDecision, error) {
	now := time.Now().UTC()
	reqID := domain.NewRuntimeRequestID()
	itemID := domain.NewTurnItemID()
	nodeID := domain.NewNodeID()
	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	turnID := turn.providerTurnID

	rtReq := domain.RuntimeRequest{
		ID:             reqID,
		ThreadID:       turn.input.ThreadID,
		RunID:          &runID,
		NodeID:         nodeID,
		ProviderTurnID: &turnID,
		NativeRequestRef: &domain.ProviderRef{
			Driver:   domain.DriverCodex,
			NativeID: nativeReqID,
			Strength: domain.NativeRefStrong,
		},
		ToolItemID: s.toolItemID(turn, nativeItemID),
		Kind:       kind,
		Status:     domain.RuntimeRequestPending,
		Prompt:     prompt,
		Reason:     reason,
		Options:    options,
		ResponseCapability: domain.RuntimeRequestResponseCapability{
			Type:              "live",
			ProviderSessionID: &s.sessionID,
		},
		CreatedAt: now,
	}
	turnItem := domain.TurnItem{
		ID:               itemID,
		Type:             domain.TurnItemApprovalRequest,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		NodeID:           &nodeID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &turnID,
		Ordinal:          turn.nextOrdinal(),
		Status:           domain.TurnItemStatusWaiting,
		RequestID:        &reqID,
		RequestKind:      kind,
		Prompt:           prompt,
		Reason:           reason,
		Options:          options,
		StartedAt:        &now,
		UpdatedAt:        now,
	}

	asking.tag(&rtReq, &turnItem)
	pending := &pendingRequest{
		request:    rtReq,
		turnItem:   turnItem,
		agentID:    asking.thread(),
		decisionCh: make(chan provider.RespondToRequestInput, 1),
		cancelCh:   make(chan struct{}),
	}

	s.mu.Lock()
	if s.closed || turn.settled.Load() && s.askerLocked(pending.agentID) == nil {
		s.mu.Unlock()
		return domain.ApprovalCancel, provider.ErrSessionStopped
	}
	s.pendingReqs[reqID] = pending
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.pendingReqs, reqID)
		s.mu.Unlock()
	}()

	s.emit(provider.ProviderEvent{
		Type:             provider.EventRuntimeRequestUpdate,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &turnID,
		RuntimeRequest:   &rtReq,
	})
	s.emit(provider.ProviderEvent{
		Type:             provider.EventTurnItemUpdated,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &turnID,
		TurnItem:         &turnItem,
	})

	select {
	case resp := <-pending.decisionCh:
		resolvedAt := time.Now().UTC()
		decision := domain.ApprovalDecline
		if resp.Decision != nil {
			decision = *resp.Decision
		}
		rtReq.Decision = &decision
		rtReq.Status = domain.RuntimeRequestResolved
		rtReq.ResolvedAt = &resolvedAt
		if decision == domain.ApprovalAccept || decision == domain.ApprovalAcceptForSession || decision == domain.ApprovalAcceptAlways {
			turnItem.Status = domain.TurnItemStatusCompleted
		} else {
			turnItem.Status = domain.TurnItemStatusCancelled
		}
		turnItem.CompletedAt = &resolvedAt
		turnItem.UpdatedAt = resolvedAt
		s.emit(provider.ProviderEvent{
			Type:             provider.EventRuntimeRequestUpdate,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &turnID,
			RuntimeRequest:   &rtReq,
		})
		s.emit(provider.ProviderEvent{
			Type:             provider.EventTurnItemUpdated,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &turnID,
			TurnItem:         &turnItem,
		})
		return decision, nil

	case <-pending.cancelCh:
		return domain.ApprovalCancel, provider.ErrSessionStopped
	case <-ctx.Done():
		s.mu.Lock()
		pr, stillPending := s.pendingReqs[reqID]
		if stillPending {
			delete(s.pendingReqs, reqID)
		}
		s.mu.Unlock()
		if stillPending {
			s.emitCancelledRequests([]*pendingRequest{pr}, domain.RuntimeRequestCancelled)
		}
		return domain.ApprovalCancel, ctx.Err()
	}
}

var nativeApprovalOptions = []domain.ApprovalOption{
	{Decision: domain.ApprovalAccept, Label: "Allow once"},
	{Decision: domain.ApprovalAcceptForSession, Label: "Allow for session"},
	{Decision: domain.ApprovalDecline, Label: "Decline"},
}

func (s *Session) onCommandApprovalRequest(ctx context.Context, _ RPCID, params json.RawMessage) (any, error) {
	var p CommandExecutionRequestApprovalParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &RPCError{Code: -32602, Message: err.Error()}
	}
	turn, asking := s.findRequestTurn(p.ThreadID, p.TurnID)
	if turn == nil {
		return nil, &RPCError{Code: -32602, Message: fmt.Sprintf("no active Codex turn %s", p.TurnID)}
	}
	policy := turn.input.RuntimePolicy
	if policy.RuntimeMode == domain.RuntimeModeFullAccess &&
		policy.ApprovalPolicy == "" &&
		policy.SandboxPolicy == "" &&
		p.NetworkApprovalContext == nil &&
		len(p.ProposedNetworkPolicyAmendments) == 0 {
		return ApprovalDecisionResponse{Decision: "accept"}, nil
	}
	nativeID := p.ApprovalID
	if nativeID == "" {
		nativeID = p.ItemID
	}
	prompt := FormatCommandApprovalPrompt(p.Command, p.CWD, p.NetworkApprovalContext)
	decision, err := s.awaitApproval(ctx, turn, asking, nativeID, p.ItemID, domain.RequestKindCommand, prompt, p.Reason, nativeApprovalOptions)
	if err != nil {
		return nil, err
	}
	return ApprovalDecisionResponse{Decision: normalizeCodexDecision(decision)}, nil
}

func (s *Session) onFileChangeApprovalRequest(ctx context.Context, _ RPCID, params json.RawMessage) (any, error) {
	var p FileChangeRequestApprovalParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &RPCError{Code: -32602, Message: err.Error()}
	}
	turn, asking := s.findRequestTurn(p.ThreadID, p.TurnID)
	if turn == nil {
		return nil, &RPCError{Code: -32602, Message: fmt.Sprintf("no active Codex turn %s", p.TurnID)}
	}
	s.mu.Lock()
	kinds := turn.fileChangeKinds[p.ItemID]
	s.mu.Unlock()
	prompt := FormatFileChangeApprovalPrompt(p.GrantRoot, kinds)
	decision, err := s.awaitApproval(ctx, turn, asking, p.ItemID, p.ItemID, domain.RequestKindFileChange, prompt, p.Reason, nativeApprovalOptions)
	if err != nil {
		return nil, err
	}
	return ApprovalDecisionResponse{Decision: normalizeCodexDecision(decision)}, nil
}

func (s *Session) onPermissionsApprovalRequest(ctx context.Context, _ RPCID, params json.RawMessage) (any, error) {
	var p PermissionsRequestApprovalParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &RPCError{Code: -32602, Message: err.Error()}
	}
	turn, asking := s.findRequestTurn(p.ThreadID, p.TurnID)
	if turn == nil {
		return nil, &RPCError{Code: -32602, Message: fmt.Sprintf("no active Codex turn %s", p.TurnID)}
	}
	kind := domain.RequestKindCommand
	if p.Permissions.FileSystem != nil {
		if len(p.Permissions.FileSystem.Write) > 0 {
			kind = domain.RequestKindFileChange
		} else if len(p.Permissions.FileSystem.Read) > 0 {
			kind = domain.RequestKindFileRead
		}
	}
	prompt := FormatPermissionsApprovalPrompt(p.Permissions)
	decision, err := s.awaitApproval(ctx, turn, asking, p.ItemID, p.ItemID, kind, prompt, p.Reason, nativeApprovalOptions)
	if err != nil {
		return nil, err
	}
	if decision != domain.ApprovalAccept && decision != domain.ApprovalAcceptForSession && decision != domain.ApprovalAcceptAlways {
		return PermissionsRequestApprovalResponse{
			Permissions: PermissionProfile{},
			Scope:       "turn",
		}, nil
	}
	scope := "turn"
	if decision == domain.ApprovalAcceptForSession || decision == domain.ApprovalAcceptAlways {
		scope = "session"
	}
	return PermissionsRequestApprovalResponse{
		Permissions: p.Permissions,
		Scope:       scope,
	}, nil
}

func (s *Session) onLegacyExecApprovalRequest(ctx context.Context, _ RPCID, params json.RawMessage) (any, error) {
	var p LegacyExecCommandApprovalParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &RPCError{Code: -32602, Message: err.Error()}
	}
	turn, asking := s.findRequestTurn(p.ConversationID, "")
	if turn == nil {
		return nil, &RPCError{Code: -32602, Message: fmt.Sprintf("no active Codex thread %s", p.ConversationID)}
	}
	nativeID := p.ApprovalID
	if nativeID == "" {
		nativeID = p.CallID
	}
	prompt := FormatCommandApprovalPrompt(strings.Join(p.Command, " "), p.CWD, nil)
	decision, err := s.awaitApproval(ctx, turn, asking, nativeID, p.CallID, domain.RequestKindCommand, prompt, p.Reason, nativeApprovalOptions)
	if err != nil {
		return nil, err
	}
	return ApprovalDecisionResponse{Decision: legacyReviewDecision(decision)}, nil
}

func (s *Session) onLegacyApplyPatchApprovalRequest(ctx context.Context, _ RPCID, params json.RawMessage) (any, error) {
	var p LegacyApplyPatchApprovalParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &RPCError{Code: -32602, Message: err.Error()}
	}
	turn, asking := s.findRequestTurn(p.ConversationID, "")
	if turn == nil {
		return nil, &RPCError{Code: -32602, Message: fmt.Sprintf("no active Codex thread %s", p.ConversationID)}
	}
	prompt := FormatFileChangeApprovalPrompt(p.GrantRoot, nil)
	decision, err := s.awaitApproval(ctx, turn, asking, p.CallID, p.CallID, domain.RequestKindFileChange, prompt, p.Reason, nativeApprovalOptions)
	if err != nil {
		return nil, err
	}
	return ApprovalDecisionResponse{Decision: legacyReviewDecision(decision)}, nil
}

func (s *Session) onUserInputRequest(ctx context.Context, _ RPCID, params json.RawMessage) (any, error) {
	var p ToolRequestUserInputParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &RPCError{Code: -32602, Message: err.Error()}
	}
	turn, asking := s.findRequestTurn(p.ThreadID, p.TurnID)
	if turn == nil {
		return nil, &RPCError{Code: -32602, Message: fmt.Sprintf("no active Codex turn %s", p.TurnID)}
	}

	questions := make([]domain.UserInputQuestion, 0, len(p.Questions))
	for _, q := range p.Questions {
		opts := make([]domain.UserInputQuestionOption, 0, len(q.Options))
		for _, opt := range q.Options {
			opts = append(opts, domain.UserInputQuestionOption{
				Label:       opt.Label,
				Description: opt.Description,
				Value:       opt.Label,
			})
		}
		questions = append(questions, domain.UserInputQuestion{
			ID:                q.ID,
			Header:            q.Header,
			Question:          q.Question,
			Options:           opts,
			AllowCustomAnswer: q.IsOther || len(opts) == 0,
			Required:          true,
		})
	}

	now := time.Now().UTC()
	reqID := domain.NewRuntimeRequestID()
	itemID := domain.NewTurnItemID()
	nodeID := domain.NewNodeID()
	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	turnID := turn.providerTurnID

	rtReq := domain.RuntimeRequest{
		ID:             reqID,
		ThreadID:       turn.input.ThreadID,
		RunID:          &runID,
		NodeID:         nodeID,
		ProviderTurnID: &turnID,
		NativeRequestRef: &domain.ProviderRef{
			Driver:   domain.DriverCodex,
			NativeID: p.ItemID,
			Strength: domain.NativeRefStrong,
		},
		Kind:      domain.RequestKindUserInput,
		Status:    domain.RuntimeRequestPending,
		Questions: questions,
		ResponseCapability: domain.RuntimeRequestResponseCapability{
			Type:              "live",
			ProviderSessionID: &s.sessionID,
		},
		CreatedAt: now,
	}
	turnItem := domain.TurnItem{
		ID:               itemID,
		Type:             domain.TurnItemUserInputRequest,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		NodeID:           &nodeID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &turnID,
		Ordinal:          turn.nextOrdinal(),
		Status:           domain.TurnItemStatusWaiting,
		RequestID:        &reqID,
		RequestKind:      domain.RequestKindUserInput,
		Questions:        questions,
		StartedAt:        &now,
		UpdatedAt:        now,
	}

	asking.tag(&rtReq, &turnItem)
	pending := &pendingRequest{
		request:    rtReq,
		turnItem:   turnItem,
		agentID:    asking.thread(),
		decisionCh: make(chan provider.RespondToRequestInput, 1),
		cancelCh:   make(chan struct{}),
	}

	s.mu.Lock()
	if s.closed || turn.settled.Load() && s.askerLocked(pending.agentID) == nil {
		s.mu.Unlock()
		return nil, provider.ErrSessionStopped
	}
	s.pendingReqs[reqID] = pending
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.pendingReqs, reqID)
		s.mu.Unlock()
	}()

	s.emit(provider.ProviderEvent{
		Type:             provider.EventRuntimeRequestUpdate,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &turnID,
		RuntimeRequest:   &rtReq,
	})
	s.emit(provider.ProviderEvent{
		Type:             provider.EventTurnItemUpdated,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &turnID,
		TurnItem:         &turnItem,
	})

	select {
	case resp := <-pending.decisionCh:
		resolvedAt := time.Now().UTC()
		rtReq.Answers = resp.Answers
		rtReq.Status = domain.RuntimeRequestResolved
		rtReq.ResolvedAt = &resolvedAt
		turnItem.Answers = resp.Answers
		turnItem.Status = domain.TurnItemStatusCompleted
		turnItem.CompletedAt = &resolvedAt
		turnItem.UpdatedAt = resolvedAt
		s.emit(provider.ProviderEvent{
			Type:             provider.EventRuntimeRequestUpdate,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &turnID,
			RuntimeRequest:   &rtReq,
		})
		s.emit(provider.ProviderEvent{
			Type:             provider.EventTurnItemUpdated,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &turnID,
			TurnItem:         &turnItem,
		})

		answers := make(map[string]ToolUserInputAnswer, len(resp.Answers))
		for k, v := range resp.Answers {
			answers[k] = ToolUserInputAnswer{Answers: answerValueToStrings(v)}
		}
		return ToolRequestUserInputResponse{Answers: answers}, nil

	case <-pending.cancelCh:
		return nil, provider.ErrSessionStopped
	case <-ctx.Done():
		s.mu.Lock()
		pr, stillPending := s.pendingReqs[reqID]
		if stillPending {
			delete(s.pendingReqs, reqID)
		}
		s.mu.Unlock()
		if stillPending {
			s.emitCancelledRequests([]*pendingRequest{pr}, domain.RuntimeRequestCancelled)
		}
		return nil, ctx.Err()
	}
}

// --- Terminal Settlement & Exit ---

func (s *Session) settleOpenItems(turn *activeTurnState, status domain.TurnItemStatus) {
	s.mu.Lock()
	var open []activeItemState
	for _, st := range turn.itemsByNative {
		if !st.settled {
			st.settled = true
			open = append(open, *st)
		}
	}
	s.mu.Unlock()

	now := time.Now().UTC()
	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	turnID := turn.providerTurnID
	for _, st := range open {
		s.emit(provider.ProviderEvent{
			Type:             provider.EventTurnItemUpdated,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &turnID,
			TurnItem: &domain.TurnItem{
				ID:               st.itemID,
				Type:             st.itemType,
				ThreadID:         turn.input.ThreadID,
				RunID:            &runID,
				NodeID:           &st.nodeID,
				ProviderThreadID: &ptID,
				ProviderTurnID:   &turnID,
				NativeItemRef: &domain.ProviderRef{
					Driver:   domain.DriverCodex,
					NativeID: st.nativeID,
					Strength: domain.NativeRefStrong,
				},
				Ordinal:     st.ordinal,
				Status:      status,
				ToolName:    st.toolName,
				Command:     st.command,
				FileName:    st.fileName,
				Pattern:     st.pattern,
				Input:       st.input,
				StartedAt:   &st.startedAt,
				CompletedAt: &now,
				UpdatedAt:   now,
			},
		})
	}
}

func (s *Session) cancelPendingRequestsForTurn(turnID domain.ProviderTurnID, status domain.RuntimeRequestStatus) {
	s.mu.Lock()
	var toCancel []*pendingRequest
	for id, pr := range s.pendingReqs {
		if pr.request.ProviderTurnID != nil && *pr.request.ProviderTurnID == turnID && s.askerLocked(pr.agentID) == nil {
			toCancel = append(toCancel, pr)
			delete(s.pendingReqs, id)
		}
	}
	s.mu.Unlock()
	s.emitCancelledRequests(toCancel, status)
}

func (s *Session) cancelAllPendingRequests(status domain.RuntimeRequestStatus) {
	s.mu.Lock()
	toCancel := make([]*pendingRequest, 0, len(s.pendingReqs))
	for id, pr := range s.pendingReqs {
		toCancel = append(toCancel, pr)
		delete(s.pendingReqs, id)
	}
	s.mu.Unlock()
	s.emitCancelledRequests(toCancel, status)
}

func (s *Session) emitCancelledRequests(reqs []*pendingRequest, status domain.RuntimeRequestStatus) {
	now := time.Now().UTC()
	for _, pr := range reqs {
		pr.cancel()
		rtReq := pr.request
		rtReq.Status = status
		rtReq.ResolvedAt = &now
		item := pr.turnItem
		item.Status = domain.TurnItemStatusCancelled
		item.CompletedAt = &now
		item.UpdatedAt = now
		s.emit(provider.ProviderEvent{
			Type:           provider.EventRuntimeRequestUpdate,
			ThreadID:       rtReq.ThreadID,
			RunID:          rtReq.RunID,
			ProviderTurnID: rtReq.ProviderTurnID,
			RuntimeRequest: &rtReq,
		})
		s.emit(provider.ProviderEvent{
			Type:           provider.EventTurnItemUpdated,
			ThreadID:       item.ThreadID,
			RunID:          item.RunID,
			ProviderTurnID: item.ProviderTurnID,
			TurnItem:       &item,
		})
	}
}

func (s *Session) handleProcessExit(exitErr error) {
	s.settleMu.Lock()
	s.settleAllOnExit(exitErr, false)
	s.emitSessionExited(exitErr)
	s.settleMu.Unlock()
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if !closed {
		s.closeEvents()
	}
}

func (s *Session) settleAllOnExit(exitErr error, intentionalClose bool) {
	s.mu.Lock()
	var unsettled []*activeTurnState
	seen := make(map[domain.ProviderTurnID]struct{})
	for _, t := range s.activeByAppID {
		if t.settled.CompareAndSwap(false, true) {
			seen[t.providerTurnID] = struct{}{}
			unsettled = append(unsettled, t)
		}
	}
	for _, t := range s.activeByNative {
		if _, ok := seen[t.providerTurnID]; !ok {
			if t.settled.CompareAndSwap(false, true) {
				seen[t.providerTurnID] = struct{}{}
				unsettled = append(unsettled, t)
			}
		}
	}
	clear(s.activeByNative)
	clear(s.pendingByThread)
	if exitErr != nil {
		s.providerSess.Status = domain.ProviderSessionError
		s.providerSess.LastError = exitErr.Error()
	} else {
		s.providerSess.Status = domain.ProviderSessionStopped
	}
	s.providerSess.UpdatedAt = time.Now().UTC()
	s.mu.Unlock()

	s.cancelAllPendingRequests(domain.RuntimeRequestExpired)

	now := time.Now().UTC()
	for _, turn := range unsettled {
		turn.signalStarted()
		s.coalescer.FlushTurn(turn.providerTurnID.String())
		s.mu.Lock()
		delete(s.activeByAppID, turn.providerTurnID)
		s.mu.Unlock()

		termStatus := domain.RunStatusFailed
		turnStatus := domain.ProviderTurnFailed
		toolStatus := domain.TurnItemStatusFailed
		var failure *domain.ProviderFailure

		if intentionalClose || turn.interruptReq.Load() {
			termStatus = domain.RunStatusInterrupted
			turnStatus = domain.ProviderTurnInterrupted
			toolStatus = domain.TurnItemStatusInterrupted
		} else {
			msg := "Codex app-server exited unexpectedly before completing the turn."
			if exitErr != nil {
				msg = exitErr.Error()
			}
			retryable := false
			failure = &domain.ProviderFailure{
				Class:     domain.FailureClassTransportError,
				Code:      "process_exited",
				Message:   msg,
				Retryable: &retryable,
			}
		}

		s.settleOpenItems(turn, toolStatus)

		runID := turn.input.RunID
		ptID := turn.input.ProviderThread.ID
		turnID := turn.providerTurnID
		attemptID := turn.input.AttemptID
		s.emit(provider.ProviderEvent{
			Type:              provider.EventTurnTerminal,
			ThreadID:          turn.input.ThreadID,
			RunID:             &runID,
			ProviderThreadID:  &ptID,
			ProviderTurnID:    &turnID,
			RunOrdinal:        turn.input.RunOrdinal,
			TerminalStatus:    termStatus,
			Failure:           failure,
			ThreadDisposition: provider.ThreadDispositionBroken,
			ProviderTurn: &domain.ProviderTurn{
				ID:               turnID,
				ProviderThreadID: ptID,
				NodeID:           turn.input.RootNodeID,
				RunAttemptID:     &attemptID,
				Ordinal:          turn.input.ProviderTurnOrdinal,
				Status:           turnStatus,
				StartedAt:        &turn.startedAt,
				CompletedAt:      &now,
			},
		})
	}
}

func (s *Session) emitSessionExited(exitErr error) {
	if !s.exitNotified.CompareAndSwap(false, true) {
		return
	}
	ev := provider.ProviderEvent{
		Type:     provider.EventSessionExited,
		ThreadID: s.threadID,
	}
	if exitErr != nil {
		ev.Reason = exitErr.Error()
		ev.Failure = &domain.ProviderFailure{
			Class:   domain.FailureClassTransportError,
			Code:    "process_exited",
			Message: exitErr.Error(),
		}
	}
	s.emit(ev)
}

func wrapRPCError(err error) error {
	if err == nil {
		return nil
	}
	var rpcErr *RPCError
	if errors.As(err, &rpcErr) {
		if rpcErr.Code == -32600 && strings.Contains(rpcErr.Message, "already has an active writer") {
			return &provider.AdapterError{
				Driver:  domain.DriverCodex,
				Code:    "thread_in_use",
				Class:   domain.FailureClassProviderError,
				Message: rpcErr.Message,
				Err:     provider.ErrThreadInUse,
			}
		}
		if rpcErr.Code == -32600 && strings.Contains(rpcErr.Message, "no rollout found") {
			return &provider.AdapterError{
				Driver:  domain.DriverCodex,
				Code:    provider.FailureNativeThreadUnavailable,
				Class:   domain.FailureClassProviderError,
				Message: rpcErr.Message,
				Err:     provider.ErrNativeThreadUnavailable,
			}
		}
		return &provider.AdapterError{
			Driver:  domain.DriverCodex,
			Code:    fmt.Sprintf("rpc_%d", rpcErr.Code),
			Class:   domain.FailureClassProviderError,
			Message: rpcErr.Message,
			Err:     err,
		}
	}
	return &provider.AdapterError{
		Driver:  domain.DriverCodex,
		Class:   domain.FailureClassTransportError,
		Message: err.Error(),
		Err:     err,
	}
}

func mapCodexItemStatus(status string, completed bool) domain.TurnItemStatus {
	switch status {
	case "inProgress":
		if completed {
			return domain.TurnItemStatusCompleted
		}
		return domain.TurnItemStatusRunning
	case "completed":
		return domain.TurnItemStatusCompleted
	case "failed":
		return domain.TurnItemStatusFailed
	case "declined":
		return domain.TurnItemStatusCancelled
	default:
		if completed {
			return domain.TurnItemStatusCompleted
		}
		return domain.TurnItemStatusRunning
	}
}

func normalizeCodexDecision(d domain.ApprovalDecision) string {
	switch d {
	case domain.ApprovalAccept:
		return "accept"
	case domain.ApprovalAcceptForSession, domain.ApprovalAcceptAlways:
		return "acceptForSession"
	case domain.ApprovalCancel:
		return "cancel"
	default:
		return "decline"
	}
}

func legacyReviewDecision(d domain.ApprovalDecision) any {
	switch d {
	case domain.ApprovalAccept:
		return "approved"
	case domain.ApprovalAcceptForSession, domain.ApprovalAcceptAlways:
		return "approved_for_session"
	case domain.ApprovalCancel:
		return "abort"
	default:
		return map[string]any{
			"denied": map[string]any{
				"rejection": "User declined the request.",
			},
		}
	}
}

func answerValueToStrings(v any) []string {
	switch val := v.(type) {
	case nil:
		return nil
	case string:
		return []string{val}
	case []string:
		return val
	case []any:
		out := make([]string, 0, len(val))
		for _, item := range val {
			out = append(out, fmt.Sprint(item))
		}
		return out
	default:
		return []string{fmt.Sprint(val)}
	}
}
