package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

// Config configures a Claude Code ProviderAdapter instance.
type Config struct {
	InstanceID       domain.ProviderInstanceID
	DisplayName      string
	Binary           string
	ExtraArgs        []string
	Env              []string
	DefaultModel     string
	Models           []string
	FlushInterval    time.Duration
	IncludePartials  *bool
	InterruptTimeout time.Duration
}

// Adapter implements provider.ProviderAdapter for the Claude Code CLI over NDJSON stdio.
type Adapter struct {
	cfg Config
}

// NewAdapter creates a Claude Code ProviderAdapter.
func NewAdapter(cfg Config) *Adapter {
	if cfg.InstanceID == "" {
		cfg.InstanceID = domain.DefaultInstanceIDForDriver(domain.DriverClaude)
	}
	if cfg.DisplayName == "" {
		cfg.DisplayName = "Claude Code"
	}
	if cfg.Binary == "" {
		cfg.Binary = "claude"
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
func (a *Adapter) Driver() domain.ProviderDriverKind     { return domain.DriverClaude }
func (a *Adapter) DisplayName() string                   { return a.cfg.DisplayName }

// Capabilities returns honest capabilities for our native Claude CLI NDJSON adapter.
func (a *Adapter) Capabilities() domain.ProviderCapabilities {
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
			CanForkThread:             true,
			CanForkFromTurn:           false,
			CanForkWhileSourceRunning: false,
			CanForkFromSubagentThread: false,
			ExposesNativeThreadID:     true,
		},
		Turns: domain.TurnCapabilities{
			ExposesNativeTurnID:                false,
			EmitsTurnStarted:                   true,
			EmitsTurnCompleted:                 true,
			SupportsInterrupt:                  true,
			SupportsNativeResume:               true,
			SupportsActiveSteering:             true,
			ActiveSteeringInterruptsTools:      false,
			SupportsSteeringByInterruptRestart: false,
			SupportsQueuedMessages:             true,
			TerminalStatusQuality:              domain.TerminalStatusStrong,
		},
		Streaming: domain.StreamingCapabilities{
			StreamsAssistantText:  true,
			StreamsReasoning:      true,
			StreamsToolOutput:     false,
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
			SupportsBackgroundWait:       false,
		},
		Approvals: domain.ApprovalCapabilities{
			SupportsCommandApproval:           true,
			SupportsFileReadApproval:          true,
			SupportsFileChangeApproval:        true,
			SupportsApplyPatchApproval:        false,
			ApprovalsHaveNativeRequestIDs:     true,
			ApprovalCallbacksAreLiveOnly:      true,
			ApprovalsCanOriginateFromSubagent: false,
		},
		Planning: domain.PlanningCapabilities{
			EmitsPlanUpdated:            true,
			EmitsTodoList:               true,
			EmitsProposedPlan:           true,
			SupportsStructuredQuestions: true,
			PlanDeltasHaveItemIDs:       false,
		},
		Subagents: domain.SubagentCapabilities{
			SupportsSubagents:        false,
			ExposesSubagentThreadIDs: false,
			EmitsSubagentLifecycle:   false,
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
			ProviderCanRollbackConversation: false,
			ProviderRollbackReturnsSnapshot: false,
			ProviderCanReadConversationSnap: false,
		},
		Identity: domain.IdentityCapabilities{
			NativeThreadIDs:  domain.NativeRefStrong,
			NativeTurnIDs:    domain.NativeRefWeak,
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

// Probe performs a passive health check via `claude --version` (never opening a session or running hooks).
func (a *Adapter) Probe(ctx context.Context) provider.ProbeResult {
	models := provider.MergeModelCatalog(nil, CuratedModels(), a.cfg.Models)
	res := provider.ProbeResult{
		InstanceID:   a.cfg.InstanceID,
		Driver:       domain.DriverClaude,
		DisplayName:  a.cfg.DisplayName,
		DefaultModel: provider.ResolveDefaultModel(models, a.cfg.DefaultModel),
		Models:       models,
		Capabilities: a.Capabilities(),
	}

	execPath, err := exec.LookPath(a.cfg.Binary)
	if err != nil {
		res.Detail = fmt.Sprintf("Claude CLI (%s) not found on PATH", a.cfg.Binary)
		res.Error = err.Error()
		return res
	}
	res.ExecutablePath = execPath
	res.Installed = true

	version, err := ProbeVersion(ctx, execPath, a.cfg.ExtraArgs, a.cfg.Env)
	if err != nil {
		res.Detail = "Claude CLI found but version probe failed"
		res.Error = err.Error()
		return res
	}
	res.Version = version
	res.Available = true
	res.Detail = fmt.Sprintf("Claude CLI %s ready", version)
	return res
}

// OpenSession creates a live SessionHandle backed by the Claude CLI.
// The subprocess is launched lazily on StartTurn or immediately when resuming/forking if needed.
func (a *Adapter) OpenSession(_ context.Context, input provider.OpenSessionInput) (provider.SessionHandle, error) {
	sessionID := input.ProviderSessionID
	if sessionID == "" {
		sessionID = domain.NewProviderSessionID()
	}
	now := time.Now().UTC()
	cwd := CanonicalizeCWD(input.RuntimePolicy.Cwd)
	model := NormalizeModel(input.ModelSelection.Model)

	sess := &Session{
		adapter:       a,
		sessionID:     sessionID,
		threadID:      input.ThreadID,
		cwd:           cwd,
		model:         model,
		runtimePolicy: input.RuntimePolicy,
		nativeSessID:  strings.TrimSpace(input.InitialNativeThread),
		events:        make(chan provider.ProviderEvent, 256),
		stopEmitCh:    make(chan struct{}),
		turnsByID:     make(map[domain.ProviderTurnID]*activeTurnState),
		pendingReqs:   make(map[domain.RuntimeRequestID]*pendingRequest),
		providerSess: domain.ProviderSession{
			ID:                 sessionID,
			Driver:             domain.DriverClaude,
			ProviderInstanceID: a.cfg.InstanceID,
			Status:             domain.ProviderSessionReady,
			Cwd:                cwd,
			Model:              model,
			Capabilities:       a.Capabilities(),
			CreatedAt:          now,
			UpdatedAt:          now,
		},
	}
	sess.coalescer = NewTextDeltaCoalescer(a.cfg.FlushInterval, sess.onCoalescedDelta)
	return sess, nil
}

// PermissionModeForPolicy maps xocode's RuntimePolicy onto Claude CLI's native --permission-mode.
// Unrecognized modes always fall back to "default" (Supervised); we never emulate missing modes.
func PermissionModeForPolicy(policy provider.RuntimePolicy) string {
	if policy.InteractionMode == domain.InteractionModePlan {
		return "plan"
	}
	switch policy.RuntimeMode {
	case domain.RuntimeModeApprovalRequired:
		return "default"
	case domain.RuntimeModeAutoAcceptEdits:
		return "acceptEdits"
	case domain.RuntimeModeAuto:
		return "auto"
	case domain.RuntimeModeFullAccess:
		return "bypassPermissions"
	default:
		return "default"
	}
}

type pendingRequest struct {
	request    domain.RuntimeRequest
	turnItem   domain.TurnItem
	toolName   string
	toolUseID  string
	toolInput  json.RawMessage
	decisionCh chan provider.RespondToRequestInput
	cancelCh   chan struct{}
	cancelOnce sync.Once
}

func (p *pendingRequest) cancel() {
	p.cancelOnce.Do(func() {
		close(p.cancelCh)
	})
}

type activeToolState struct {
	itemID    domain.TurnItemID
	nodeID    domain.NodeID
	nativeID  string
	toolName  string
	itemType  domain.TurnItemType
	ordinal   int
	startedAt time.Time
	input     any
	command   string
	fileName  string
	pattern   string
	settled   bool
}

type activeStreamBlock struct {
	blockType string // "text", "thinking", "tool_use"
	itemID    domain.TurnItemID
	messageID domain.MessageID
	toolUseID string
	toolName  string
	inputBuf  strings.Builder
}

type activeTurnState struct {
	input            provider.StartTurnInput
	providerTurnID   domain.ProviderTurnID
	startedAt        time.Time
	turnStartedOnce  sync.Once
	turnStartedCh    chan struct{}
	interruptReq     atomic.Bool
	settled          atomic.Bool
	itemSeq          atomic.Int64
	streamBlocks     map[int]*activeStreamBlock
	openTools        map[string]*activeToolState
	currentUsage     Usage
	assistantMsgID   domain.MessageID
	assistantItemID  domain.TurnItemID
	assistantOrdinal int
	reasoningItemID  domain.TurnItemID
	reasoningOrdinal int
	usageLimited     bool
	rateLimitResetAt *time.Time
	finalText        string
}

func (t *activeTurnState) markStarted() {
	t.turnStartedOnce.Do(func() {
		close(t.turnStartedCh)
	})
}

func (t *activeTurnState) nextOrdinal() int {
	return int(t.itemSeq.Add(1))
}

type parsedClaudeOptions struct {
	effort                string
	hasFastMode           bool
	fastMode              bool
	hasUltracode          bool
	ultracode             bool
	thinking              *bool
	showThinkingSummaries *bool
}

func parseClaudeOptions(raw map[string]any) parsedClaudeOptions {
	var out parsedClaudeOptions
	if len(raw) == 0 {
		return out
	}
	if v, ok := raw["effort"].(string); ok && strings.TrimSpace(v) != "" {
		out.effort = strings.ToLower(strings.TrimSpace(v))
	} else if v, ok := raw["reasoningEffort"].(string); ok && strings.TrimSpace(v) != "" {
		out.effort = strings.ToLower(strings.TrimSpace(v))
	}
	if v, ok := raw["fastMode"].(bool); ok {
		out.hasFastMode = true
		out.fastMode = v
	}
	if v, ok := raw["ultracode"].(bool); ok {
		out.hasUltracode = true
		out.ultracode = v
	}
	if v, ok := raw["thinking"].(bool); ok {
		cp := v
		out.thinking = &cp
	}
	if v, ok := raw["showThinkingSummaries"].(bool); ok {
		cp := v
		out.showThinkingSummaries = &cp
	}
	return out
}

func cloneBoolPtr(v *bool) *bool {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func buildLaunchSettings(opts parsedClaudeOptions) map[string]any {
	settings := make(map[string]any)
	if opts.hasFastMode && opts.fastMode {
		settings["fastMode"] = true
	}
	if opts.hasUltracode && opts.ultracode {
		settings["ultracode"] = true
	}
	if opts.thinking != nil {
		settings["alwaysThinkingEnabled"] = *opts.thinking
		if *opts.thinking {
			settings["showThinkingSummaries"] = true
		}
	}
	if opts.showThinkingSummaries != nil {
		settings["showThinkingSummaries"] = *opts.showThinkingSummaries
	}
	if len(settings) == 0 {
		return nil
	}
	return settings
}

// Session implements provider.SessionHandle for one live Claude CLI session.
type Session struct {
	adapter               *Adapter
	sessionID             domain.ProviderSessionID
	threadID              domain.ThreadID
	cwd                   string
	model                 string
	effort                string
	fastMode              bool
	ultracode             bool
	thinking              *bool
	showThinkingSummaries *bool
	runtimePolicy         provider.RuntimePolicy
	nativeSessID          string
	forkOnLaunch          bool

	mu             sync.Mutex
	providerSess   domain.ProviderSession
	providerThread *domain.ProviderThread
	client         *Client
	clientCancel   context.CancelFunc
	activeTurn     *activeTurnState
	turnsByID      map[domain.ProviderTurnID]*activeTurnState
	pendingReqs    map[domain.RuntimeRequestID]*pendingRequest
	closed         bool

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
func (s *Session) Driver() domain.ProviderDriverKind     { return domain.DriverClaude }
func (s *Session) Events() <-chan provider.ProviderEvent { return s.events }

func (s *Session) ProviderSession() domain.ProviderSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.providerSess
}

func (s *Session) emit(ev provider.ProviderEvent) {
	if ev.Driver == "" {
		ev.Driver = domain.DriverClaude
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

func (s *Session) EnsureThread(_ context.Context, input provider.EnsureThreadInput) (domain.ProviderThread, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return domain.ProviderThread{}, provider.ErrSessionStopped
	}
	if cwd := CanonicalizeCWD(input.RuntimePolicy.Cwd); cwd != "" {
		s.cwd = cwd
		s.providerSess.Cwd = cwd
	}
	if model := NormalizeModel(input.ModelSelection.Model); model != "" {
		s.model = model
		s.providerSess.Model = model
	}
	s.runtimePolicy = input.RuntimePolicy

	if input.ExistingProviderThread != nil && !input.ForceNewNativeThread {
		pt := *input.ExistingProviderThread
		pt.ProviderSessionID = &s.sessionID
		pt.Status = domain.ProviderThreadIdle
		pt.UpdatedAt = time.Now().UTC()
		if pt.NativeThreadRef != nil && pt.NativeThreadRef.NativeID != "" {
			s.nativeSessID = pt.NativeThreadRef.NativeID
		}
		s.providerThread = &pt
		return pt, nil
	}

	now := time.Now().UTC()
	appThreadID := input.ThreadID
	pt := domain.ProviderThread{
		ID:                 domain.NewProviderThreadID(),
		Driver:             domain.DriverClaude,
		ProviderInstanceID: s.adapter.cfg.InstanceID,
		ProviderSessionID:  &s.sessionID,
		AppThreadID:        &appThreadID,
		Status:             domain.ProviderThreadIdle,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	if s.nativeSessID != "" && !input.ForceNewNativeThread {
		pt.NativeThreadRef = &domain.ProviderRef{
			Driver:   domain.DriverClaude,
			NativeID: s.nativeSessID,
			Strength: domain.NativeRefStrong,
		}
	}
	s.providerThread = &pt
	return pt, nil
}

func (s *Session) ResumeThread(_ context.Context, input provider.ResumeThreadInput) (domain.ProviderThread, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return domain.ProviderThread{}, provider.ErrSessionStopped
	}
	pt := input.ProviderThread
	pt.ProviderSessionID = &s.sessionID
	pt.Status = domain.ProviderThreadIdle
	pt.UpdatedAt = time.Now().UTC()
	if pt.NativeThreadRef != nil && pt.NativeThreadRef.NativeID != "" {
		s.nativeSessID = pt.NativeThreadRef.NativeID
	}
	if input.RuntimePolicy != nil {
		s.runtimePolicy = *input.RuntimePolicy
		if cwd := CanonicalizeCWD(input.RuntimePolicy.Cwd); cwd != "" {
			s.cwd = cwd
		}
	}
	if input.ModelSelection != nil {
		if m := NormalizeModel(input.ModelSelection.Model); m != "" {
			s.model = m
		}
	}
	s.providerThread = &pt
	return pt, nil
}

func (s *Session) ensureClientLocked(input provider.StartTurnInput) (*Client, error) {
	if s.client != nil {
		select {
		case <-s.client.Done():
			s.client = nil
		default:
			return s.client, nil
		}
	}

	cwd := CanonicalizeCWD(input.RuntimePolicy.Cwd)
	if cwd == "" {
		cwd = s.cwd
	}
	model := NormalizeModel(input.ModelSelection.Model)
	if model == "" {
		model = s.model
	}
	resumeID := s.nativeSessID
	if resumeID == "" && input.ProviderThread.NativeThreadRef != nil {
		resumeID = strings.TrimSpace(input.ProviderThread.NativeThreadRef.NativeID)
	}
	forkSession := s.forkOnLaunch
	if !forkSession && input.ProviderThread.Metadata != nil {
		if flag, ok := input.ProviderThread.Metadata["forkSession"].(bool); ok && flag {
			forkSession = true
		}
	}
	s.forkOnLaunch = false

	includePartials := true
	if s.adapter.cfg.IncludePartials != nil {
		includePartials = *s.adapter.cfg.IncludePartials
	}

	var sysNotes []string
	for _, note := range input.AppContext {
		if trimmed := strings.TrimSpace(note.Text); trimmed != "" {
			sysNotes = append(sysNotes, trimmed)
		}
	}

	parsedOpts := parseClaudeOptions(input.ModelSelection.Options)
	launchEffort := ""
	if IsValidCLIEffort(parsedOpts.effort) {
		launchEffort = parsedOpts.effort
	}

	opts := LaunchOptions{
		Binary:             s.adapter.cfg.Binary,
		ExtraArgs:          s.adapter.cfg.ExtraArgs,
		CWD:                cwd,
		Env:                s.adapter.cfg.Env,
		Model:              model,
		Effort:             launchEffort,
		Settings:           buildLaunchSettings(parsedOpts),
		PermissionMode:     PermissionModeForPolicy(input.RuntimePolicy),
		ResumeSessionID:    resumeID,
		ForkSession:        forkSession,
		AppendSystemPrompt: strings.Join(sysNotes, "\n\n"),
		IncludePartials:    includePartials,
	}

	clientCtx, cancel := context.WithCancel(context.Background())
	client, err := StartClient(clientCtx, opts, ClientHooks{
		OnFrame:          s.handleFrame,
		OnControlRequest: s.handleControlRequest,
		OnExit:           s.handleProcessExit,
	})
	if err != nil {
		cancel()
		return nil, err
	}
	s.client = client
	s.clientCancel = cancel
	s.model = model
	s.effort = parsedOpts.effort
	s.fastMode = parsedOpts.fastMode
	s.ultracode = parsedOpts.ultracode
	s.thinking = cloneBoolPtr(parsedOpts.thinking)
	s.showThinkingSummaries = cloneBoolPtr(parsedOpts.showThinkingSummaries)
	s.providerSess.Status = domain.ProviderSessionRunning
	s.providerSess.Cwd = cwd
	s.providerSess.Model = model
	s.providerSess.UpdatedAt = time.Now().UTC()
	return client, nil
}

func (s *Session) StartTurn(ctx context.Context, input provider.StartTurnInput) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return provider.ErrSessionStopped
	}
	if s.activeTurn != nil && !s.activeTurn.settled.Load() {
		s.mu.Unlock()
		return &provider.AdapterError{
			Driver:  domain.DriverClaude,
			Class:   domain.FailureClassValidationError,
			Message: "another Claude turn is already active on this session",
		}
	}

	requestedModel := NormalizeModel(input.ModelSelection.Model)
	parsedOpts := parseClaudeOptions(input.ModelSelection.Options)
	existingClient := s.client
	needModelSwitch := existingClient != nil && requestedModel != "" && requestedModel != s.model

	var flagUpdates map[string]any
	if existingClient != nil {
		flagUpdates = make(map[string]any)
		if IsValidCLIEffort(parsedOpts.effort) && parsedOpts.effort != s.effort {
			flagUpdates["effortLevel"] = parsedOpts.effort
		} else if parsedOpts.effort == "" && IsValidCLIEffort(s.effort) {
			flagUpdates["effortLevel"] = nil
		}
		if parsedOpts.hasFastMode && parsedOpts.fastMode != s.fastMode {
			if parsedOpts.fastMode {
				flagUpdates["fastMode"] = true
			} else {
				flagUpdates["fastMode"] = nil
			}
		}
		if parsedOpts.hasUltracode && parsedOpts.ultracode != s.ultracode {
			if parsedOpts.ultracode {
				flagUpdates["ultracode"] = true
			} else {
				flagUpdates["ultracode"] = nil
			}
		}
		if parsedOpts.thinking != nil && (s.thinking == nil || *parsedOpts.thinking != *s.thinking) {
			flagUpdates["alwaysThinkingEnabled"] = *parsedOpts.thinking
			if *parsedOpts.thinking {
				flagUpdates["showThinkingSummaries"] = true
			} else if parsedOpts.showThinkingSummaries == nil {
				flagUpdates["showThinkingSummaries"] = false
			}
		}
		if parsedOpts.showThinkingSummaries != nil && (s.showThinkingSummaries == nil || *parsedOpts.showThinkingSummaries != *s.showThinkingSummaries) {
			flagUpdates["showThinkingSummaries"] = *parsedOpts.showThinkingSummaries
		}
		if len(flagUpdates) == 0 {
			flagUpdates = nil
		}
	}

	client, err := s.ensureClientLocked(input)
	if err != nil {
		s.mu.Unlock()
		return &provider.AdapterError{
			Driver:              domain.DriverClaude,
			Class:               domain.FailureClassTransportError,
			Message:             err.Error(),
			RefusedBeforePrompt: true,
			Err:                 err,
		}
	}

	now := time.Now().UTC()
	turnID := domain.NewProviderTurnID()
	turn := &activeTurnState{
		input:          input,
		providerTurnID: turnID,
		startedAt:      now,
		turnStartedCh:  make(chan struct{}),
		streamBlocks:   make(map[int]*activeStreamBlock),
		openTools:      make(map[string]*activeToolState),
	}
	s.activeTurn = turn
	s.turnsByID[turnID] = turn
	nativeSessionID := s.nativeSessID
	if nativeSessionID == "" && input.ProviderThread.NativeThreadRef != nil {
		nativeSessionID = input.ProviderThread.NativeThreadRef.NativeID
	}
	effectiveEffort := parsedOpts.effort
	s.mu.Unlock()

	if needModelSwitch && existingClient != nil && existingClient == client {
		if err := existingClient.SetModel(ctx, requestedModel); err == nil {
			s.mu.Lock()
			s.model = requestedModel
			s.providerSess.Model = requestedModel
			s.mu.Unlock()
		}
	}
	if len(flagUpdates) > 0 && existingClient != nil && existingClient == client {
		if err := existingClient.ApplyFlagSettings(ctx, flagUpdates); err == nil {
			s.mu.Lock()
			s.effort = parsedOpts.effort
			if parsedOpts.hasFastMode {
				s.fastMode = parsedOpts.fastMode
			}
			if parsedOpts.hasUltracode {
				s.ultracode = parsedOpts.ultracode
			}
			if parsedOpts.thinking != nil {
				s.thinking = cloneBoolPtr(parsedOpts.thinking)
			}
			if parsedOpts.showThinkingSummaries != nil {
				s.showThinkingSummaries = cloneBoolPtr(parsedOpts.showThinkingSummaries)
			}
			s.mu.Unlock()
		}
	} else if existingClient != nil && existingClient == client {
		s.mu.Lock()
		s.effort = parsedOpts.effort
		s.mu.Unlock()
	}

	// Emit turn.started so the orchestrator tracks the ProviderTurnID.
	runID := input.RunID
	ptID := input.ProviderThread.ID
	attemptID := input.AttemptID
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
			Ordinal:          input.ProviderTurnOrdinal,
			Status:           domain.ProviderTurnRunning,
			Model:            requestedModel,
			StartedAt:        &now,
		},
	})

	promptText := input.Message.Text
	if IsUltrathinkEffort(effectiveEffort) {
		promptText = ApplyUltrathinkPrefix(promptText)
	}

	if err := client.SendUserMessage(nativeSessionID, promptText); err != nil {
		s.mu.Lock()
		turn.settled.Store(true)
		s.activeTurn = nil
		s.mu.Unlock()
		return &provider.AdapterError{
			Driver:              domain.DriverClaude,
			Class:               domain.FailureClassTransportError,
			Message:             err.Error(),
			RefusedBeforePrompt: true,
			Err:                 err,
		}
	}

	return nil
}

func (s *Session) SteerTurn(_ context.Context, input provider.SteerTurnInput) error {
	s.mu.Lock()
	client := s.client
	turn := s.activeTurn
	nativeSessionID := s.nativeSessID
	s.mu.Unlock()

	if client == nil || turn == nil || turn.settled.Load() {
		return provider.ErrSteerDeclined
	}
	if err := client.SendUserMessage(nativeSessionID, input.Message.Text); err != nil {
		return &provider.AdapterError{
			Driver:  domain.DriverClaude,
			Class:   domain.FailureClassTransportError,
			Message: err.Error(),
			Err:     err,
		}
	}
	runID := input.RunID
	ptID := input.ProviderThread.ID
	turnID := turn.providerTurnID
	s.emit(provider.ProviderEvent{
		Type:             provider.EventSteerUpdated,
		ThreadID:         input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &turnID,
		SteerStatus:      "completed",
	})
	return nil
}

func (s *Session) InterruptTurn(ctx context.Context, _ provider.InterruptTurnInput) error {
	s.mu.Lock()
	client := s.client
	turn := s.activeTurn
	s.mu.Unlock()

	if client == nil || turn == nil || turn.settled.Load() {
		return nil
	}
	turn.interruptReq.Store(true)

	// Critical V2 rule: gate early Stop on provider turn-started signal so the
	// interrupt is not ignored before Claude registers the prompt.
	interruptCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		interruptCtx, cancel = context.WithTimeout(ctx, s.adapter.cfg.InterruptTimeout)
		defer cancel()
	}

	select {
	case <-turn.turnStartedCh:
	case <-client.Done():
		return nil
	case <-interruptCtx.Done():
		return provider.ErrInterruptTimeout
	}

	if err := client.Interrupt(interruptCtx); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return provider.ErrInterruptTimeout
		}
		return err
	}
	return nil
}

func (s *Session) RespondToRuntimeRequest(_ context.Context, input provider.RespondToRequestInput) error {
	s.mu.Lock()
	pending, ok := s.pendingReqs[input.RequestID]
	s.mu.Unlock()
	if !ok {
		return &provider.AdapterError{
			Driver:  domain.DriverClaude,
			Class:   domain.FailureClassValidationError,
			Message: fmt.Sprintf("no pending Claude runtime request %s", input.RequestID),
		}
	}

	select {
	case pending.decisionCh <- input:
		return nil
	case <-pending.cancelCh:
		return provider.ErrSessionStopped
	}
}

// RollbackThread honestly returns ErrRollbackUnsupported because native Claude CLI stdio
// does not expose conversation rollback; orchestration checks Capabilities() before touching files.
func (s *Session) RollbackThread(_ context.Context, _ provider.RollbackThreadInput) (provider.ThreadSnapshot, error) {
	return provider.ThreadSnapshot{}, provider.ErrRollbackUnsupported
}

// ForkThread prepares a forked provider thread referencing the source's native Claude session ID.
// When the forked thread starts its next turn on a new session, `--resume <id> --fork-session` is passed.
func (s *Session) ForkThread(_ context.Context, input provider.ForkThreadInput) (domain.ProviderThread, error) {
	if input.SourceProviderThread.NativeThreadRef == nil || strings.TrimSpace(input.SourceProviderThread.NativeThreadRef.NativeID) == "" {
		return domain.ProviderThread{}, &provider.AdapterError{
			Driver:  domain.DriverClaude,
			Class:   domain.FailureClassValidationError,
			Message: "cannot fork Claude thread without a native session ID",
		}
	}
	if input.ProviderTurnID != nil {
		return domain.ProviderThread{}, provider.ErrForkUnsupported
	}
	now := time.Now().UTC()
	targetThreadID := input.TargetThreadID
	srcID := input.SourceProviderThread.ID
	nativeID := strings.TrimSpace(input.SourceProviderThread.NativeThreadRef.NativeID)

	s.mu.Lock()
	s.nativeSessID = nativeID
	s.forkOnLaunch = true
	s.mu.Unlock()

	return domain.ProviderThread{
		ID:                 domain.NewProviderThreadID(),
		Driver:             domain.DriverClaude,
		ProviderInstanceID: s.adapter.cfg.InstanceID,
		ProviderSessionID:  &s.sessionID,
		AppThreadID:        &targetThreadID,
		NativeThreadRef: &domain.ProviderRef{
			Driver:   domain.DriverClaude,
			NativeID: nativeID,
			Strength: domain.NativeRefStrong,
		},
		Status: domain.ProviderThreadIdle,
		ForkedFrom: &domain.ProviderThreadForkOrigin{
			ProviderThreadID: srcID,
		},
		Metadata: map[string]any{
			"forkSession": true,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}, nil
}

func (s *Session) ReadThreadSnapshot(_ context.Context, _ domain.ProviderThread) (provider.ThreadSnapshot, error) {
	return provider.ThreadSnapshot{}, provider.ErrUnsupported
}

func (s *Session) Close(_ context.Context) error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		client := s.client
		cancel := s.clientCancel
		s.providerSess.Status = domain.ProviderSessionStopped
		s.providerSess.UpdatedAt = time.Now().UTC()
		s.mu.Unlock()

		s.coalescer.Close()
		s.cancelAllPendingRequests(domain.RuntimeRequestCancelled)

		if cancel != nil {
			cancel()
		}
		if client != nil {
			_ = client.Close()
		}

		// Settle any active turn that did not get a terminal result before Close.
		s.settleMu.Lock()
		s.settleOnExit(nil, true)
		s.emitSessionExited(nil)
		s.settleMu.Unlock()
		s.closeEvents()
	})
	return nil
}

// --- Frame & Control Request Handling ---

func (s *Session) onCoalescedDelta(upd TextDeltaUpdate) {
	s.mu.Lock()
	turn := s.turnsByID[domain.ProviderTurnID(upd.TurnID)]
	s.mu.Unlock()
	if turn == nil {
		return
	}

	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	turnID := turn.providerTurnID
	itemID := domain.TurnItemID(upd.ItemID)
	now := time.Now().UTC()

	if upd.Kind == "thinking" {
		s.mu.Lock()
		if turn.reasoningOrdinal == 0 {
			turn.reasoningOrdinal = turn.nextOrdinal()
		}
		ord := turn.reasoningOrdinal
		s.mu.Unlock()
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
		status := domain.TurnItemStatusRunning
		if upd.Completed {
			status = domain.TurnItemStatusCompleted
		}
		var completedAt *time.Time
		if upd.Completed {
			completedAt = &now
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
				ProviderThreadID: &ptID,
				ProviderTurnID:   &turnID,
				Ordinal:          ord,
				Status:           status,
				Text:             upd.Text,
				Streaming:        !upd.Completed,
				CompletedAt:      completedAt,
				UpdatedAt:        now,
			},
		})
		return
	}

	// Assistant text delta / completion.
	s.mu.Lock()
	msgID := turn.assistantMsgID
	if msgID == "" {
		msgID = domain.NewMessageID()
		turn.assistantMsgID = msgID
	}
	if turn.assistantOrdinal == 0 {
		turn.assistantOrdinal = turn.nextOrdinal()
	}
	ord := turn.assistantOrdinal
	if upd.Text != "" {
		turn.finalText = upd.Text
	}
	s.mu.Unlock()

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
	msgStatus := domain.TurnItemStatusRunning
	var completedAt *time.Time
	if upd.Completed {
		msgStatus = domain.TurnItemStatusCompleted
		completedAt = &now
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
			Role:           domain.MessageRoleAssistant,
			Text:           upd.Text,
			Streaming:      !upd.Completed,
			CreatedBy:      domain.ActorAgent,
			CreationSource: domain.CreationSourceProvider,
			CreatedAt:      turn.startedAt,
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
			ProviderThreadID: &ptID,
			ProviderTurnID:   &turnID,
			Ordinal:          ord,
			MessageID:        &msgID,
			Status:           msgStatus,
			Text:             upd.Text,
			Streaming:        !upd.Completed,
			CreatedBy:        domain.ActorAgent,
			CreationSource:   domain.CreationSourceProvider,
			CompletedAt:      completedAt,
			UpdatedAt:        now,
		},
	})
}

func (s *Session) handleFrame(frame *Frame) {
	if frame == nil {
		return
	}
	if frame.SessionID != "" {
		s.recordNativeSessionID(frame.SessionID)
	}

	switch {
	case frame.SystemInit != nil:
		s.handleSystemInit(frame.SystemInit)
	case frame.StreamEvent != nil:
		s.handleStreamEvent(frame.StreamEvent)
	case frame.Assistant != nil:
		s.handleAssistantMessage(frame.Assistant)
	case frame.User != nil:
		s.handleUserMessage(frame.User)
	case frame.RateLimitEvent != nil:
		s.handleRateLimitEvent(frame.RateLimitEvent)
	case frame.Result != nil:
		s.handleResultMessage(frame.Result)
	}
}

func (s *Session) recordNativeSessionID(nativeID string) {
	nativeID = strings.TrimSpace(nativeID)
	if nativeID == "" {
		return
	}
	s.mu.Lock()
	changed := s.nativeSessID != nativeID
	s.nativeSessID = nativeID
	var ptCopy *domain.ProviderThread
	var threadID domain.ThreadID
	if s.providerThread != nil {
		if s.providerThread.NativeThreadRef == nil || s.providerThread.NativeThreadRef.NativeID != nativeID {
			s.providerThread.NativeThreadRef = &domain.ProviderRef{
				Driver:   domain.DriverClaude,
				NativeID: nativeID,
				Strength: domain.NativeRefStrong,
			}
			s.providerThread.UpdatedAt = time.Now().UTC()
			cp := *s.providerThread
			ptCopy = &cp
			if cp.AppThreadID != nil {
				threadID = *cp.AppThreadID
			}
		}
	}
	s.mu.Unlock()

	if changed && ptCopy != nil {
		ptID := ptCopy.ID
		s.emit(provider.ProviderEvent{
			Type:             provider.EventThreadUpdated,
			ThreadID:         threadID,
			ProviderThreadID: &ptID,
			ProviderThread:   ptCopy,
		})
	}
}

func (s *Session) handleSystemInit(init *SystemInitMessage) {
	if init.SessionID != "" {
		s.recordNativeSessionID(init.SessionID)
	}
	s.mu.Lock()
	if init.Model != "" {
		s.model = init.Model
		s.providerSess.Model = init.Model
	}
	if init.CWD != "" {
		s.cwd = CanonicalizeCWD(init.CWD)
		s.providerSess.Cwd = s.cwd
	}
	s.providerSess.Status = domain.ProviderSessionRunning
	s.providerSess.UpdatedAt = time.Now().UTC()
	sessCopy := s.providerSess
	turn := s.activeTurn
	s.mu.Unlock()

	if turn != nil {
		turn.markStarted()
	}

	s.emit(provider.ProviderEvent{
		Type:            provider.EventSessionUpdated,
		ThreadID:        s.threadID,
		ProviderSession: &sessCopy,
	})
}

func (s *Session) handleStreamEvent(ev *StreamEventMessage) {
	s.mu.Lock()
	turn := s.activeTurn
	s.mu.Unlock()
	if turn == nil || turn.settled.Load() {
		return
	}
	turn.markStarted()

	body := ev.Event
	switch body.Type {
	case "message_start":
		if ev.ParentToolUseID == nil && body.Message != nil && body.Message.Usage != nil {
			s.mu.Lock()
			turn.currentUsage = *body.Message.Usage
			usageCopy := turn.currentUsage
			s.mu.Unlock()
			s.emitTokenUsage(turn, usageCopy, nil)
		}

	case "content_block_start":
		if body.ContentBlock == nil {
			return
		}
		cb := body.ContentBlock
		s.mu.Lock()
		blk := &activeStreamBlock{
			blockType: cb.Type,
			toolUseID: cb.ID,
			toolName:  cb.Name,
		}
		switch cb.Type {
		case "text":
			if turn.assistantItemID == "" {
				turn.assistantItemID = domain.NewTurnItemID()
			}
			if turn.assistantMsgID == "" {
				turn.assistantMsgID = domain.NewMessageID()
			}
			blk.itemID = turn.assistantItemID
			blk.messageID = turn.assistantMsgID
		case "thinking":
			if turn.reasoningItemID == "" {
				turn.reasoningItemID = domain.NewTurnItemID()
			}
			blk.itemID = turn.reasoningItemID
		case "tool_use":
			blk.itemID = domain.NewTurnItemID()
		}
		turn.streamBlocks[body.Index] = blk
		s.mu.Unlock()

		if cb.Type == "text" && cb.Text != "" {
			s.coalescer.Append(turn.providerTurnID.String(), blk.itemID.String(), "text", cb.Text)
		} else if cb.Type == "thinking" && cb.Thinking != "" {
			s.coalescer.Append(turn.providerTurnID.String(), blk.itemID.String(), "thinking", cb.Thinking)
		} else if cb.Type == "tool_use" && cb.ID != "" {
			s.ensureToolStarted(turn, cb.ID, cb.Name, cb.Input)
		}

	case "content_block_delta":
		if body.Delta == nil {
			return
		}
		s.mu.Lock()
		blk := turn.streamBlocks[body.Index]
		s.mu.Unlock()
		if blk == nil {
			return
		}
		switch body.Delta.Type {
		case "text_delta":
			s.coalescer.Append(turn.providerTurnID.String(), blk.itemID.String(), "text", body.Delta.Text)
		case "thinking_delta":
			s.coalescer.Append(turn.providerTurnID.String(), blk.itemID.String(), "thinking", body.Delta.Thinking)
		case "input_json_delta":
			s.mu.Lock()
			blk.inputBuf.WriteString(body.Delta.PartialJSON)
			s.mu.Unlock()
		}

	case "content_block_stop":
		s.mu.Lock()
		blk := turn.streamBlocks[body.Index]
		delete(turn.streamBlocks, body.Index)
		s.mu.Unlock()
		if blk == nil {
			return
		}
		switch blk.blockType {
		case "text":
			s.coalescer.Complete(turn.providerTurnID.String(), blk.itemID.String(), "text", "", false)
		case "thinking":
			s.coalescer.Complete(turn.providerTurnID.String(), blk.itemID.String(), "thinking", "", false)
		case "tool_use":
			if blk.toolUseID != "" && blk.inputBuf.Len() > 0 {
				s.ensureToolStarted(turn, blk.toolUseID, blk.toolName, json.RawMessage(blk.inputBuf.String()))
			}
		}

	case "message_delta":
		if ev.ParentToolUseID == nil && body.Usage != nil {
			s.mu.Lock()
			turn.currentUsage = MergeStreamUsage(turn.currentUsage, *body.Usage)
			usageCopy := turn.currentUsage
			s.mu.Unlock()
			s.emitTokenUsage(turn, usageCopy, nil)
		}
	}
}

func (s *Session) handleAssistantMessage(msg *AssistantMessage) {
	s.mu.Lock()
	turn := s.activeTurn
	s.mu.Unlock()
	if turn == nil || turn.settled.Load() {
		return
	}
	turn.markStarted()

	// Check blocked rate-limit assistant frame.
	if msg.Error == "rate_limit" {
		s.mu.Lock()
		turn.usageLimited = true
		if msg.APIErrorParams != nil && msg.APIErrorParams.RateLimitInfo != nil {
			if rt := ResetTimeFromEpochSeconds(msg.APIErrorParams.RateLimitInfo.ResetsAt); rt != nil {
				turn.rateLimitResetAt = rt
			}
		}
		s.mu.Unlock()
	}

	if msg.ParentToolUseID == nil && msg.Message.Usage != nil {
		s.mu.Lock()
		turn.currentUsage = MergeStreamUsage(turn.currentUsage, *msg.Message.Usage)
		usageCopy := turn.currentUsage
		s.mu.Unlock()
		s.emitTokenUsage(turn, usageCopy, nil)
	}

	var textParts []string
	var thinkingParts []string
	for _, blk := range msg.Message.Content {
		switch blk.Type {
		case "text":
			if blk.Text != "" {
				textParts = append(textParts, blk.Text)
			}
		case "thinking":
			if blk.Thinking != "" {
				thinkingParts = append(thinkingParts, blk.Thinking)
			}
		case "tool_use":
			if blk.ID != "" {
				s.ensureToolStarted(turn, blk.ID, blk.Name, blk.Input)
			}
		}
	}

	if len(thinkingParts) > 0 {
		s.mu.Lock()
		if turn.reasoningItemID == "" {
			turn.reasoningItemID = domain.NewTurnItemID()
		}
		itemID := turn.reasoningItemID
		s.mu.Unlock()
		s.coalescer.Complete(turn.providerTurnID.String(), itemID.String(), "thinking", strings.Join(thinkingParts, "\n"), false)
	}

	if len(textParts) > 0 {
		s.mu.Lock()
		if turn.assistantItemID == "" {
			turn.assistantItemID = domain.NewTurnItemID()
		}
		if turn.assistantMsgID == "" {
			turn.assistantMsgID = domain.NewMessageID()
		}
		itemID := turn.assistantItemID
		s.mu.Unlock()
		s.coalescer.Complete(turn.providerTurnID.String(), itemID.String(), "text", strings.Join(textParts, ""), false)
	}
}

func (s *Session) handleUserMessage(msg *UserMessage) {
	s.mu.Lock()
	turn := s.activeTurn
	s.mu.Unlock()
	if turn == nil || turn.settled.Load() {
		return
	}
	for _, blk := range msg.ContentBlocks() {
		if blk.Type != "tool_result" || blk.ToolUseID == "" {
			continue
		}
		output := ExtractToolResultText(blk.Content)
		s.completeTool(turn, blk.ToolUseID, output, blk.IsError)
	}
}

func (s *Session) handleRateLimitEvent(ev *RateLimitEventMessage) {
	if ev.RateLimitInfo.Status == "rejected" {
		s.mu.Lock()
		if s.activeTurn != nil {
			s.activeTurn.usageLimited = true
			if rt := ResetTimeFromEpochSeconds(ev.RateLimitInfo.ResetsAt); rt != nil {
				s.activeTurn.rateLimitResetAt = rt
			}
		}
		s.mu.Unlock()
	}
}

func (s *Session) handleResultMessage(res *ResultMessage) {
	s.mu.Lock()
	turn := s.activeTurn
	if turn == nil || !turn.settled.CompareAndSwap(false, true) {
		s.mu.Unlock()
		return
	}
	s.activeTurn = nil
	usageLimited := turn.usageLimited
	rateLimitResetAt := turn.rateLimitResetAt
	finalUsage := turn.currentUsage
	if finalUsage == (Usage{}) && res.Usage != nil {
		finalUsage = *res.Usage
	}
	hasText := turn.finalText != ""
	var fallbackItemID domain.TurnItemID
	if !hasText && !res.IsError && strings.TrimSpace(res.Result) != "" {
		if turn.assistantItemID == "" {
			turn.assistantItemID = domain.NewTurnItemID()
		}
		if turn.assistantMsgID == "" {
			turn.assistantMsgID = domain.NewMessageID()
		}
		fallbackItemID = turn.assistantItemID
	}
	s.providerSess.Status = domain.ProviderSessionReady
	s.providerSess.UpdatedAt = time.Now().UTC()
	s.mu.Unlock()

	turn.markStarted()
	s.coalescer.FlushTurn(turn.providerTurnID.String())
	if fallbackItemID != "" {
		s.onCoalescedDelta(TextDeltaUpdate{
			TurnID:    turn.providerTurnID.String(),
			ItemID:    fallbackItemID.String(),
			Kind:      "text",
			Text:      res.Result,
			Delta:     res.Result,
			Completed: true,
		})
	}
	s.mu.Lock()
	delete(s.turnsByID, turn.providerTurnID)
	s.mu.Unlock()

	var costPtr *float64
	if res.TotalCostUSD > 0 {
		c := res.TotalCostUSD
		costPtr = &c
	}
	if finalUsage.TotalInputTokens() > 0 || finalUsage.OutputTokenCount() > 0 || costPtr != nil {
		s.emitTokenUsage(turn, finalUsage, costPtr)
	}

	now := time.Now().UTC()
	failureInfo := ClassifyResultFailure(res, now, rateLimitResetAt, usageLimited)

	var termStatus domain.RunStatus
	var turnStatus domain.ProviderTurnStatus
	var toolStatus domain.TurnItemStatus
	var domFailure *domain.ProviderFailure

	if turn.interruptReq.Load() && failureInfo == nil {
		termStatus = domain.RunStatusInterrupted
		turnStatus = domain.ProviderTurnInterrupted
		toolStatus = domain.TurnItemStatusInterrupted
	} else if turn.interruptReq.Load() && res.Subtype == "error_during_execution" && strings.Contains(strings.ToLower(res.Result+strings.Join(res.Errors, " ")), "interrupt") {
		termStatus = domain.RunStatusInterrupted
		turnStatus = domain.ProviderTurnInterrupted
		toolStatus = domain.TurnItemStatusInterrupted
	} else if failureInfo != nil {
		termStatus = domain.RunStatusFailed
		turnStatus = domain.ProviderTurnFailed
		toolStatus = domain.TurnItemStatusFailed
		retryable := failureInfo.Retryable
		domFailure = &domain.ProviderFailure{
			Class:     domain.ProviderFailureClass(failureInfo.Class),
			Message:   failureInfo.Message,
			Code:      failureInfo.Code,
			Retryable: &retryable,
			ResetAt:   failureInfo.ResetAt,
		}
	} else {
		termStatus = domain.RunStatusCompleted
		turnStatus = domain.ProviderTurnCompleted
		toolStatus = domain.TurnItemStatusCompleted
	}

	// Settle any still-open tool calls and pending runtime requests on terminal path.
	s.settleOpenTools(turn, toolStatus)
	s.cancelAllPendingRequests(domain.RuntimeRequestCancelled)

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
		Failure:           domFailure,
		ThreadDisposition: provider.ThreadDispositionReusable,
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

func (s *Session) handleControlRequest(req *ControlRequestMessage) {
	if req == nil || s.client == nil {
		return
	}
	if req.Request.Subtype != "can_use_tool" {
		_ = s.client.RespondControlError(req.RequestID, fmt.Sprintf("unsupported control_request subtype: %s", req.Request.Subtype))
		return
	}

	s.mu.Lock()
	turn := s.activeTurn
	s.mu.Unlock()
	if turn == nil || turn.settled.Load() {
		_ = s.client.RespondControlSuccess(req.RequestID, PermissionResult{
			Behavior:  "deny",
			Message:   "No active turn for tool approval request.",
			ToolUseID: req.Request.ToolUseID,
		})
		return
	}
	turn.markStarted()

	toolName := req.Request.ToolName
	toolUseID := req.Request.ToolUseID
	if toolUseID == "" {
		toolUseID = req.RequestID
	}

	// ExitPlanMode captures the proposed plan and denies the tool so Claude stops and waits for user feedback.
	if toolName == "ExitPlanMode" {
		if md := ExtractProposedPlanMarkdown(req.Request.Input); md != "" {
			s.emitProposedPlan(turn, md)
		}
		_ = s.client.RespondControlSuccess(req.RequestID, PermissionResult{
			Behavior:  "deny",
			Message:   "The client captured your proposed plan. Stop here and wait for the user's feedback or implementation request in a later turn.",
			ToolUseID: req.Request.ToolUseID,
		})
		return
	}

	// Ensure the corresponding tool call exists in the timeline.
	if toolName != "AskUserQuestion" {
		s.ensureToolStarted(turn, toolUseID, toolName, req.Request.Input)
	}

	// Structured user input via AskUserQuestion.
	if toolName == "AskUserQuestion" {
		s.handleAskUserQuestion(turn, req)
		return
	}

	// Standard tool approval request — never auto-approve to fake a permission mode!
	s.handleToolApproval(turn, req, toolUseID)
}

func (s *Session) handleAskUserQuestion(turn *activeTurnState, req *ControlRequestMessage) {
	var parsed AskUserQuestionInput
	_ = json.Unmarshal(req.Request.Input, &parsed)

	questions := make([]domain.UserInputQuestion, 0, len(parsed.Questions))
	for i, q := range parsed.Questions {
		opts := make([]domain.UserInputQuestionOption, 0, len(q.Options))
		for _, opt := range q.Options {
			opts = append(opts, domain.UserInputQuestionOption{
				Label:       opt.Label,
				Description: opt.Description,
				Value:       opt.Label,
			})
		}
		qID := fmt.Sprintf("q_%d", i)
		if q.Question != "" {
			qID = q.Question
		}
		questions = append(questions, domain.UserInputQuestion{
			ID:                qID,
			Header:            q.Header,
			Question:          q.Question,
			Options:           opts,
			MultiSelect:       q.MultiSelect,
			AllowCustomAnswer: true,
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
			Driver:   domain.DriverClaude,
			NativeID: req.RequestID,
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

	pending := &pendingRequest{
		request:    rtReq,
		turnItem:   turnItem,
		toolName:   req.Request.ToolName,
		toolUseID:  req.Request.ToolUseID,
		toolInput:  req.Request.Input,
		decisionCh: make(chan provider.RespondToRequestInput, 1),
		cancelCh:   make(chan struct{}),
	}

	s.mu.Lock()
	if s.closed || turn.settled.Load() {
		s.mu.Unlock()
		return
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
		if resp.Decision != nil && (*resp.Decision == domain.ApprovalDecline || *resp.Decision == domain.ApprovalCancel) {
			rtReq.Status = domain.RuntimeRequestCancelled
			rtReq.Decision = resp.Decision
			rtReq.ResolvedAt = &resolvedAt
			turnItem.Status = domain.TurnItemStatusCancelled
			turnItem.CompletedAt = &resolvedAt
			turnItem.UpdatedAt = resolvedAt
			s.emitResolvedRequest(turn, rtReq, turnItem)
			_ = s.client.RespondControlSuccess(req.RequestID, PermissionResult{
				Behavior:  "deny",
				Message:   "User declined to answer the question.",
				ToolUseID: req.Request.ToolUseID,
			})
			return
		}

		answersMap := make(map[string]string, len(resp.Answers))
		for k, v := range resp.Answers {
			answersMap[k] = formatAnswerValue(v)
		}
		updatedInputObj := map[string]any{
			"questions": parsed.Questions,
			"answers":   answersMap,
		}
		updatedRaw, _ := json.Marshal(updatedInputObj)

		rtReq.Status = domain.RuntimeRequestResolved
		rtReq.Answers = resp.Answers
		rtReq.ResolvedAt = &resolvedAt
		turnItem.Status = domain.TurnItemStatusCompleted
		turnItem.Answers = resp.Answers
		turnItem.CompletedAt = &resolvedAt
		turnItem.UpdatedAt = resolvedAt
		s.emitResolvedRequest(turn, rtReq, turnItem)

		_ = s.client.RespondControlSuccess(req.RequestID, PermissionResult{
			Behavior:     "allow",
			UpdatedInput: updatedRaw,
			ToolUseID:    req.Request.ToolUseID,
		})

	case <-pending.cancelCh:
		_ = s.client.RespondControlSuccess(req.RequestID, PermissionResult{
			Behavior:  "deny",
			Message:   "User cancelled tool execution.",
			ToolUseID: req.Request.ToolUseID,
		})
	}
}

func (s *Session) handleToolApproval(turn *activeTurnState, req *ControlRequestMessage, toolUseID string) {
	now := time.Now().UTC()
	reqID := domain.NewRuntimeRequestID()
	itemID := domain.NewTurnItemID()
	nodeID := domain.NewNodeID()
	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	turnID := turn.providerTurnID

	kind := requestKindForClaudeTool(req.Request.ToolName)
	prompt := SummarizeToolRequest(req.Request.ToolName, req.Request.Input)
	if req.Request.Title != "" && prompt == fmt.Sprintf("Run tool %s", req.Request.ToolName) {
		prompt = req.Request.Title
	}
	reason := strings.TrimSpace(req.Request.DecisionReason)
	if reason == "" {
		reason = strings.TrimSpace(req.Request.Description)
	}

	options := []domain.ApprovalOption{
		{Decision: domain.ApprovalAccept, Label: "Allow once"},
		{Decision: domain.ApprovalAcceptForSession, Label: "Allow for session"},
		{Decision: domain.ApprovalDecline, Label: "Deny"},
	}

	rtReq := domain.RuntimeRequest{
		ID:             reqID,
		ThreadID:       turn.input.ThreadID,
		RunID:          &runID,
		NodeID:         nodeID,
		ProviderTurnID: &turnID,
		NativeRequestRef: &domain.ProviderRef{
			Driver:   domain.DriverClaude,
			NativeID: req.RequestID,
			Strength: domain.NativeRefStrong,
		},
		ToolItemID: s.toolItemID(turn, toolUseID),
		Kind:       kind,
		Status:     domain.RuntimeRequestPending,
		Prompt:     prompt,
		Reason:     reason,
		Options:    options,
		ResponseCapability: domain.RuntimeRequestResponseCapability{
			Type:              "live",
			ProviderSessionID: &s.sessionID,
			SupportsFeedback:  true,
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
		ToolName:         req.Request.ToolName,
		StartedAt:        &now,
		UpdatedAt:        now,
	}

	pending := &pendingRequest{
		request:    rtReq,
		turnItem:   turnItem,
		toolName:   req.Request.ToolName,
		toolUseID:  toolUseID,
		toolInput:  req.Request.Input,
		decisionCh: make(chan provider.RespondToRequestInput, 1),
		cancelCh:   make(chan struct{}),
	}

	s.mu.Lock()
	if s.closed || turn.settled.Load() {
		s.mu.Unlock()
		return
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
		rtReq.Feedback = resp.Feedback
		rtReq.ResolvedAt = &resolvedAt

		switch decision {
		case domain.ApprovalAccept, domain.ApprovalAcceptForSession, domain.ApprovalAcceptAlways:
			rtReq.Status = domain.RuntimeRequestResolved
			turnItem.Status = domain.TurnItemStatusCompleted
			turnItem.CompletedAt = &resolvedAt
			turnItem.UpdatedAt = resolvedAt
			s.emitResolvedRequest(turn, rtReq, turnItem)

			permRes := PermissionResult{
				Behavior:     "allow",
				UpdatedInput: req.Request.Input,
				ToolUseID:    req.Request.ToolUseID,
			}
			if (decision == domain.ApprovalAcceptForSession || decision == domain.ApprovalAcceptAlways) && len(req.Request.PermissionSuggestions) > 0 {
				permRes.UpdatedPermissions = req.Request.PermissionSuggestions
			}
			_ = s.client.RespondControlSuccess(req.RequestID, permRes)

		default:
			rtReq.Status = domain.RuntimeRequestResolved
			turnItem.Status = domain.TurnItemStatusCancelled
			turnItem.CompletedAt = &resolvedAt
			turnItem.UpdatedAt = resolvedAt
			s.emitResolvedRequest(turn, rtReq, turnItem)

			denyMsg := strings.TrimSpace(resp.Feedback)
			if denyMsg == "" {
				denyMsg = "User declined tool execution."
			}
			_ = s.client.RespondControlSuccess(req.RequestID, PermissionResult{
				Behavior:  "deny",
				Message:   denyMsg,
				Interrupt: decision == domain.ApprovalCancel,
				ToolUseID: req.Request.ToolUseID,
			})
		}

	case <-pending.cancelCh:
		_ = s.client.RespondControlSuccess(req.RequestID, PermissionResult{
			Behavior:  "deny",
			Message:   "Request cancelled.",
			ToolUseID: req.Request.ToolUseID,
		})
	}
}

func (s *Session) emitResolvedRequest(turn *activeTurnState, rtReq domain.RuntimeRequest, turnItem domain.TurnItem) {
	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	turnID := turn.providerTurnID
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
}

func (s *Session) emitProposedPlan(turn *activeTurnState, markdown string) {
	now := time.Now().UTC()
	planID := domain.NewPlanID()
	nodeID := domain.NewNodeID()
	itemID := domain.NewTurnItemID()
	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	turnID := turn.providerTurnID

	plan := &domain.PlanArtifact{
		ID:       planID,
		ThreadID: turn.input.ThreadID,
		RunID:    &runID,
		NodeID:   nodeID,
		Kind:     domain.PlanKindProposedPlan,
		Status:   domain.PlanStatusActive,
		Markdown: markdown,
	}
	s.emit(provider.ProviderEvent{
		Type:             provider.EventPlanUpdated,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &turnID,
		Plan:             plan,
	})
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
			NodeID:           &nodeID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &turnID,
			Ordinal:          turn.nextOrdinal(),
			Status:           domain.TurnItemStatusCompleted,
			PlanID:           &planID,
			Markdown:         markdown,
			StartedAt:        &now,
			CompletedAt:      &now,
			UpdatedAt:        now,
		},
	})
}

func (s *Session) toolItemID(turn *activeTurnState, nativeToolID string) *domain.TurnItemID {
	s.mu.Lock()
	defer s.mu.Unlock()
	state, ok := turn.openTools[nativeToolID]
	if !ok {
		return nil
	}
	id := state.itemID
	return &id
}

func (s *Session) ensureToolStarted(turn *activeTurnState, nativeToolID, toolName string, rawInput json.RawMessage) {
	if nativeToolID == "" {
		return
	}
	var decodedInput any
	var inputMap map[string]any
	if len(rawInput) > 0 {
		_ = json.Unmarshal(rawInput, &decodedInput)
		_ = json.Unmarshal(rawInput, &inputMap)
	}

	s.mu.Lock()
	state, exists := turn.openTools[nativeToolID]
	if !exists {
		state = &activeToolState{
			itemID:    domain.NewTurnItemID(),
			nodeID:    domain.NewNodeID(),
			nativeID:  nativeToolID,
			toolName:  toolName,
			itemType:  turnItemTypeForClaudeTool(toolName),
			ordinal:   turn.nextOrdinal(),
			startedAt: time.Now().UTC(),
		}
		turn.openTools[nativeToolID] = state
	}
	if decodedInput != nil {
		state.input = decodedInput
	}
	if cmd, ok := inputMap["command"].(string); ok && cmd != "" {
		state.command = cmd
	}
	if fp, ok := inputMap["file_path"].(string); ok && fp != "" {
		state.fileName = fp
	} else if fp, ok := inputMap["path"].(string); ok && fp != "" {
		state.fileName = fp
	}
	if pat, ok := inputMap["pattern"].(string); ok && pat != "" {
		state.pattern = pat
	}
	stCopy := *state
	s.mu.Unlock()

	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	turnID := turn.providerTurnID
	now := time.Now().UTC()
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
				Driver:   domain.DriverClaude,
				NativeID: stCopy.nativeID,
				Strength: domain.NativeRefStrong,
			},
			Ordinal:   stCopy.ordinal,
			Status:    domain.TurnItemStatusRunning,
			ToolName:  stCopy.toolName,
			Command:   stCopy.command,
			FileName:  stCopy.fileName,
			Pattern:   stCopy.pattern,
			Input:     stCopy.input,
			StartedAt: &stCopy.startedAt,
			UpdatedAt: now,
		},
	})
}

func (s *Session) completeTool(turn *activeTurnState, nativeToolID, output string, isError bool) {
	s.mu.Lock()
	state, ok := turn.openTools[nativeToolID]
	if !ok {
		state = &activeToolState{
			itemID:    domain.NewTurnItemID(),
			nodeID:    domain.NewNodeID(),
			nativeID:  nativeToolID,
			itemType:  domain.TurnItemDynamicTool,
			ordinal:   turn.nextOrdinal(),
			startedAt: time.Now().UTC(),
		}
		turn.openTools[nativeToolID] = state
	}
	state.settled = true
	stCopy := *state
	s.mu.Unlock()

	now := time.Now().UTC()
	status := domain.TurnItemStatusCompleted
	if isError {
		status = domain.TurnItemStatusFailed
	}
	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	turnID := turn.providerTurnID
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
				Driver:   domain.DriverClaude,
				NativeID: stCopy.nativeID,
				Strength: domain.NativeRefStrong,
			},
			Ordinal:     stCopy.ordinal,
			Status:      status,
			ToolName:    stCopy.toolName,
			Command:     stCopy.command,
			FileName:    stCopy.fileName,
			Pattern:     stCopy.pattern,
			Input:       stCopy.input,
			Output:      output,
			StartedAt:   &stCopy.startedAt,
			CompletedAt: &now,
			UpdatedAt:   now,
		},
	})
}

func (s *Session) settleOpenTools(turn *activeTurnState, terminalStatus domain.TurnItemStatus) {
	s.mu.Lock()
	var toSettle []activeToolState
	for _, st := range turn.openTools {
		if !st.settled {
			st.settled = true
			toSettle = append(toSettle, *st)
		}
	}
	s.mu.Unlock()

	now := time.Now().UTC()
	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	turnID := turn.providerTurnID
	for _, st := range toSettle {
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
					Driver:   domain.DriverClaude,
					NativeID: st.nativeID,
					Strength: domain.NativeRefStrong,
				},
				Ordinal:     st.ordinal,
				Status:      terminalStatus,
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

func (s *Session) cancelAllPendingRequests(status domain.RuntimeRequestStatus) {
	s.mu.Lock()
	reqs := make([]*pendingRequest, 0, len(s.pendingReqs))
	for id, pr := range s.pendingReqs {
		reqs = append(reqs, pr)
		delete(s.pendingReqs, id)
	}
	s.mu.Unlock()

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

func (s *Session) emitTokenUsage(turn *activeTurnState, usage Usage, costUSD *float64) {
	inTok := int(usage.TotalInputTokens())
	cachedTok := int(usage.CachedInputTokens())
	outTok := int(usage.OutputTokenCount())
	now := time.Now().UTC()
	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	turnID := turn.providerTurnID

	s.emit(provider.ProviderEvent{
		Type:             provider.EventTokenUsageUpdated,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &turnID,
		TokenUsage: &domain.TokenUsage{
			UsedTokens:        inTok + outTok,
			InputTokens:       inTok,
			CachedInputTokens: cachedTok,
			OutputTokens:      outTok,
			TotalCostUSD:      costUSD,
			UpdatedAt:         now,
		},
	})
}

func (s *Session) handleProcessExit(exitErr error) {
	s.settleMu.Lock()
	s.settleOnExit(exitErr, false)
	s.emitSessionExited(exitErr)
	s.settleMu.Unlock()
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if !closed {
		s.closeEvents()
	}
}

func (s *Session) settleOnExit(exitErr error, intentionalClose bool) {
	s.mu.Lock()
	turn := s.activeTurn
	if turn != nil && turn.settled.CompareAndSwap(false, true) {
		s.activeTurn = nil
	} else {
		turn = nil
	}
	if exitErr != nil {
		s.providerSess.Status = domain.ProviderSessionError
		s.providerSess.LastError = exitErr.Error()
	} else {
		s.providerSess.Status = domain.ProviderSessionStopped
	}
	s.providerSess.UpdatedAt = time.Now().UTC()
	s.mu.Unlock()

	s.cancelAllPendingRequests(domain.RuntimeRequestExpired)

	if turn == nil {
		return
	}
	turn.markStarted()
	s.coalescer.FlushTurn(turn.providerTurnID.String())
	s.mu.Lock()
	delete(s.turnsByID, turn.providerTurnID)
	s.mu.Unlock()

	now := time.Now().UTC()
	termStatus := domain.RunStatusFailed
	turnStatus := domain.ProviderTurnFailed
	toolStatus := domain.TurnItemStatusFailed
	var failure *domain.ProviderFailure

	if intentionalClose || turn.interruptReq.Load() {
		termStatus = domain.RunStatusInterrupted
		turnStatus = domain.ProviderTurnInterrupted
		toolStatus = domain.TurnItemStatusInterrupted
	} else {
		msg := "Claude CLI process exited unexpectedly before completing the turn."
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

	s.settleOpenTools(turn, toolStatus)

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

func turnItemTypeForClaudeTool(toolName string) domain.TurnItemType {
	switch toolName {
	case "Bash":
		return domain.TurnItemCommandExecution
	case "Edit", "Write", "MultiEdit", "NotebookEdit":
		return domain.TurnItemFileChange
	case "Read":
		return domain.TurnItemFileRead
	case "Glob", "Grep":
		return domain.TurnItemFileSearch
	case "WebSearch", "WebFetch":
		return domain.TurnItemWebSearch
	default:
		return domain.TurnItemDynamicTool
	}
}

func requestKindForClaudeTool(toolName string) domain.RequestKind {
	switch toolName {
	case "Bash":
		return domain.RequestKindCommand
	case "Read", "Glob", "Grep":
		return domain.RequestKindFileRead
	case "Edit", "Write", "MultiEdit", "NotebookEdit":
		return domain.RequestKindFileChange
	default:
		return domain.RequestKindPermission
	}
}

func formatAnswerValue(v any) string {
	switch val := v.(type) {
	case string:
		return val
	case []string:
		return strings.Join(val, ", ")
	case []any:
		parts := make([]string, 0, len(val))
		for _, item := range val {
			parts = append(parts, fmt.Sprint(item))
		}
		return strings.Join(parts, ", ")
	case nil:
		return ""
	default:
		return fmt.Sprint(val)
	}
}
