package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type Config struct {
	InstanceID       domain.ProviderInstanceID
	DisplayName      string
	Binary           string
	ExtraArgs        []string
	Env              []string
	HomePath         string
	DefaultModel     string
	Models           []string
	FlushInterval    time.Duration
	IncludePartials  *bool
	InterruptTimeout time.Duration
	WakeGrace        time.Duration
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
	if cfg.WakeGrace <= 0 {
		cfg.WakeGrace = 2 * time.Second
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
			CanRollbackThread:         true,
			CanForkThread:             true,
			CanForkFromTurn:           true,
			CanForkWhileSourceRunning: true,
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
			ActiveSteeringAcceptsAttachments:   true,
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
			SupportsDynamicToolCallbacks: true,
			SupportsBackgroundWait:       true,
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
			EmitsTodoList:               false,
			EmitsProposedPlan:           true,
			SupportsStructuredQuestions: true,
			PlanDeltasHaveItemIDs:       false,
		},
		Subagents: domain.SubagentCapabilities{
			SupportsSubagents:        true,
			ExposesSubagentThreadIDs: false,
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

	version, err := ProbeVersion(ctx, execPath, a.cfg.ExtraArgs, prepareClaudeEnv(a.cfg.Env, a.cfg.HomePath))
	if err != nil {
		res.Detail = "Claude CLI found but version probe failed"
		res.Error = err.Error()
		return res
	}
	res.Version = version
	parsedVer := ParseClaudeVersion(version)
	switch ClaudeVersionCompatibility(parsedVer) {
	case VersionUnsupported:
		res.Available = false
		res.Error = fmt.Sprintf("Claude CLI %s is below the minimum supported version (%s); upgrade to %s or newer", parsedVer, ClaudeMinGracefulVersion, ClaudeMinSupportedVersion)
		res.Detail = res.Error
		return res
	case VersionGraceful:
		res.Available = true
		res.Detail = fmt.Sprintf("Claude CLI %s ready (upgrade to %s+ recommended)", version, ClaudeMinSupportedVersion)
		return res
	default:
		res.Available = true
		res.Detail = fmt.Sprintf("Claude CLI %s ready", version)
		return res
	}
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
		adapter:              a,
		sessionID:            sessionID,
		threadID:             input.ThreadID,
		cwd:                  cwd,
		model:                model,
		runtimePolicy:        input.RuntimePolicy,
		nativeSessID:         strings.TrimSpace(input.InitialNativeThread),
		attached:             make(map[string]struct{}),
		events:               make(chan provider.ProviderEvent, 256),
		stopEmitCh:           make(chan struct{}),
		turnsByID:            make(map[domain.ProviderTurnID]*activeTurnState),
		pendingReqs:          make(map[domain.RuntimeRequestID]*pendingRequest),
		tasks:                make(map[string]*nativeTask),
		noticedShells:        make(map[string]struct{}),
		mcpElicitationGrants: make(map[string]struct{}),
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

const (
	pendingForkKey   = "forkSession"
	forkHeadMsgIDKey = "forkHeadMessageId"
)

type pendingRequest struct {
	request    domain.RuntimeRequest
	turnItem   domain.TurnItem
	toolName   string
	toolUseID  string
	toolInput  json.RawMessage
	taskID     string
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
	edits     []domain.TextEdit
	output    string
	patch     string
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
	input             provider.StartTurnInput
	providerTurnID    domain.ProviderTurnID
	startedAt         time.Time
	turnStartedOnce   sync.Once
	turnStartedCh     chan struct{}
	interruptReq      atomic.Bool
	settled           atomic.Bool
	itemSeq           atomic.Int64
	streamBlocks      map[int]*activeStreamBlock
	openTools         map[string]*activeToolState
	currentUsage      Usage
	apiMessageID      string
	replies           []replyItem
	messageStart      int
	usageLimited      bool
	rateLimitResetAt  *time.Time
	finalText         string
	lastAssistantUUID string
	promptCommand     string
	commands          map[string]bool
	deferredResult    *ResultMessage
}

func (t *activeTurnState) markStarted() {
	t.turnStartedOnce.Do(func() {
		close(t.turnStartedCh)
	})
}

func (t *activeTurnState) nextOrdinal() int {
	return int(t.itemSeq.Add(1))
}

type replyItem struct {
	kind        string
	id          domain.TurnItemID
	messageID   domain.MessageID
	ordinal     int
	snapshotted bool
}

func (t *activeTurnState) beginAPIMessage(id string) {
	if id == "" || id == t.apiMessageID {
		return
	}
	t.apiMessageID = id
	t.messageStart = len(t.replies)
}

func (t *activeTurnState) newReply(kind string) replyItem {
	reply := replyItem{kind: kind, id: domain.NewTurnItemID(), messageID: domain.NewMessageID(), ordinal: t.nextOrdinal()}
	t.replies = append(t.replies, reply)
	return reply
}

func (t *activeTurnState) openReply(kind string) replyItem {
	open := t.replies[t.messageStart:]
	if i := slices.IndexFunc(open, func(r replyItem) bool { return r.kind == kind }); i >= 0 {
		return open[i]
	}
	return t.newReply(kind)
}

func (t *activeTurnState) snapshotReply(kind string) replyItem {
	open := t.replies[t.messageStart:]
	i := slices.IndexFunc(open, func(r replyItem) bool { return r.kind == kind && !r.snapshotted })
	if i < 0 {
		t.newReply(kind)
		i = len(t.replies) - 1 - t.messageStart
	}
	t.replies[t.messageStart+i].snapshotted = true
	return t.replies[t.messageStart+i]
}

func (t *activeTurnState) reply(id domain.TurnItemID) replyItem {
	if i := slices.IndexFunc(t.replies, func(r replyItem) bool { return r.id == id }); i >= 0 {
		return t.replies[i]
	}
	return replyItem{}
}

type parsedClaudeOptions struct {
	effort                string
	fastMode              bool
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
		out.fastMode = v
	}
	if v, ok := raw["ultracode"].(bool); ok {
		out.ultracode = v
	}
	if v, ok := raw["thinking"].(bool); ok {
		out.thinking = &v
	}
	if v, ok := raw["showThinkingSummaries"].(bool); ok {
		out.showThinkingSummaries = &v
	}
	return out
}

const effortSetting = "effortLevel"

func flagSettings(opts parsedClaudeOptions) map[string]any {
	settings := make(map[string]any)
	if IsValidCLIEffort(opts.effort) {
		settings[effortSetting] = opts.effort
	}
	if opts.fastMode {
		settings["fastMode"] = true
	}
	if opts.ultracode {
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
	return settings
}

func changedSettings(applied, wanted map[string]any) map[string]any {
	changes := make(map[string]any)
	for key, value := range wanted {
		if applied[key] != value {
			changes[key] = value
		}
	}
	for key := range applied {
		if _, kept := wanted[key]; !kept {
			changes[key] = nil
		}
	}
	return changes
}

// Session implements provider.SessionHandle for one live Claude CLI session.
type Session struct {
	adapter         *Adapter
	sessionID       domain.ProviderSessionID
	threadID        domain.ThreadID
	cwd             string
	model           string
	appliedModel    string
	appliedSettings map[string]any
	runtimePolicy   provider.RuntimePolicy
	nativeSessID    string

	mu                   sync.Mutex
	providerSess         domain.ProviderSession
	providerThread       *domain.ProviderThread
	client               *Client
	clientCancel         context.CancelFunc
	clientGen            uint64
	activeTurn           *activeTurnState
	turnsByID            map[domain.ProviderTurnID]*activeTurnState
	pendingReqs          map[domain.RuntimeRequestID]*pendingRequest
	tasks                map[string]*nativeTask
	lastInput            provider.StartTurnInput
	reportsCommand       bool
	idleInit             bool
	wake                 *bufferedWake
	reportTimer          *time.Timer
	shells               []string
	noticedShells        map[string]struct{}
	mcpElicitationGrants map[string]struct{}
	attached             map[string]struct{}
	tools                *provider.ToolServer
	toolConfig           string
	closed               bool

	coalescer    *TextDeltaCoalescer
	events       chan provider.ProviderEvent
	stopEmitCh   chan struct{}
	stopEmitOnce sync.Once
	eventsMu     sync.RWMutex
	eventsClosed bool
	settleMu     sync.Mutex
	frameMu      sync.Mutex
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
	s.tools = input.Tools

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
	if s.nativeSessID != "" {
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
	s.tools = input.Tools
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
	resumeAt := ""
	if input.ProviderThread.NativeConversationHeadRef != nil {
		resumeAt = strings.TrimSpace(input.ProviderThread.NativeConversationHeadRef.NativeID)
	}

	includePartials := true
	if s.adapter.cfg.IncludePartials != nil {
		includePartials = *s.adapter.cfg.IncludePartials
	}

	settings := flagSettings(parseClaudeOptions(input.ModelSelection.Options))
	launchEffort, _ := settings[effortSetting].(string)
	launchSettings := maps.Clone(settings)
	delete(launchSettings, effortSetting)

	opts := LaunchOptions{
		Binary:          s.adapter.cfg.Binary,
		ExtraArgs:       s.adapter.cfg.ExtraArgs,
		CWD:             cwd,
		Env:             s.adapter.cfg.Env,
		HomePath:        s.adapter.cfg.HomePath,
		Model:           model,
		Effort:          launchEffort,
		Settings:        launchSettings,
		PermissionMode:  PermissionModeForPolicy(input.RuntimePolicy),
		ResumeSessionID: resumeID,
		ResumeSessionAt: resumeAt,
		ForkSession:     awaitsFork(input.ProviderThread, resumeID),
		IncludePartials: includePartials,
	}

	if s.tools != nil {
		path, err := writeToolConfig(*s.tools)
		if err != nil {
			return nil, err
		}
		opts.ToolConfig = path
	}

	clientCtx, cancel := context.WithCancel(context.Background())
	s.clientGen++
	gen := s.clientGen
	client, err := StartClient(clientCtx, opts, ClientHooks{
		OnFrame:          s.handleFrame,
		OnControlRequest: s.handleControlRequest,
		OnExit: func(exitErr error) {
			s.handleClientExit(gen, exitErr)
		},
	})
	if err != nil {
		cancel()
		removeToolConfig(opts.ToolConfig)
		return nil, err
	}
	if opts.ToolConfig != "" {
		go func() {
			<-client.Done()
			removeToolConfig(opts.ToolConfig)
		}()
	}
	s.client = client
	s.toolConfig = opts.ToolConfig
	s.clientCancel = cancel
	s.model = model
	s.appliedModel = model
	s.appliedSettings = settings
	s.providerSess.Status = domain.ProviderSessionRunning
	s.providerSess.Cwd = cwd
	s.providerSess.Model = model
	s.providerSess.UpdatedAt = time.Now().UTC()
	return client, nil
}

func (s *Session) StartTurn(ctx context.Context, input provider.StartTurnInput) error {
	if input.Continuation {
		return s.continueTurn(input)
	}
	parsedOpts := parseClaudeOptions(input.ModelSelection.Options)
	promptText := input.Message.Text
	if IsUltrathinkEffort(parsedOpts.effort) {
		promptText = ApplyUltrathinkPrefix(promptText)
	}
	prompt, err := userMessage(input.Message.Attachments, promptText, promptContext(input.AppContext))
	if err != nil {
		return &provider.AdapterError{
			Driver:              domain.DriverClaude,
			Class:               domain.FailureClassValidationError,
			Message:             err.Error(),
			RefusedBeforePrompt: true,
			Err:                 err,
		}
	}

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
	s.runtimePolicy = input.RuntimePolicy
	s.mu.Unlock()

	if err := s.applySelection(ctx, client, requestedModel, flagSettings(parsedOpts)); err != nil {
		return &provider.AdapterError{
			Driver:              domain.DriverClaude,
			Class:               domain.FailureClassProviderError,
			Message:             err.Error(),
			RefusedBeforePrompt: true,
			Err:                 err,
		}
	}

	commandID := uuid.NewString()
	s.frameMu.Lock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.frameMu.Unlock()
		return provider.ErrSessionStopped
	}
	turn := s.beginTurnLocked(input)
	turn.promptCommand = commandID
	turn.commands[commandID] = false
	nativeSessionID := s.nativeSessID
	if nativeSessionID == "" && input.ProviderThread.NativeThreadRef != nil {
		nativeSessionID = input.ProviderThread.NativeThreadRef.NativeID
	}
	wake := s.takeWakeLocked()
	s.mu.Unlock()

	s.emitTurnStarted(turn, requestedModel)
	s.allowReadingOf(input.Message.Attachments)
	s.replay(wake)
	s.frameMu.Unlock()
	s.releaseReports()

	if err := client.SendUserMessage(nativeSessionID, commandID, prompt); err != nil {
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

func (s *Session) beginTurnLocked(input provider.StartTurnInput) *activeTurnState {
	turn := &activeTurnState{
		input:          input,
		providerTurnID: domain.NewProviderTurnID(),
		startedAt:      time.Now().UTC(),
		turnStartedCh:  make(chan struct{}),
		streamBlocks:   make(map[int]*activeStreamBlock),
		openTools:      make(map[string]*activeToolState),
		commands:       make(map[string]bool),
	}
	s.activeTurn = turn
	s.turnsByID[turn.providerTurnID] = turn
	s.lastInput = input
	return turn
}

func (s *Session) emitTurnStarted(turn *activeTurnState, model string) {
	input := turn.input
	runID := input.RunID
	ptID := input.ProviderThread.ID
	attemptID := input.AttemptID
	turnID := turn.providerTurnID
	startedAt := turn.startedAt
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
			Model:            model,
			StartedAt:        &startedAt,
		},
	})
}

func (s *Session) applySelection(ctx context.Context, client *Client, model string, settings map[string]any) error {
	s.mu.Lock()
	appliedModel, changes := s.appliedModel, changedSettings(s.appliedSettings, settings)
	s.mu.Unlock()

	if model != "" && model != appliedModel {
		if err := client.SetModel(ctx, model); err != nil {
			return fmt.Errorf("claude could not switch to model %s: %w", model, err)
		}
		s.mu.Lock()
		s.model, s.appliedModel, s.providerSess.Model = model, model, model
		s.mu.Unlock()
	}
	if len(changes) == 0 {
		return nil
	}
	if err := client.ApplyFlagSettings(ctx, changes); err != nil {
		return fmt.Errorf("claude could not apply the model options: %w", err)
	}
	s.mu.Lock()
	s.appliedSettings = settings
	s.mu.Unlock()
	return nil
}

func promptContext(notes []provider.AppContextNote) []string {
	var blocks []string
	for _, note := range notes {
		if text := strings.TrimSpace(note.Text); text != "" {
			blocks = append(blocks, text)
		}
	}
	return blocks
}

func (s *Session) SteerTurn(_ context.Context, input provider.SteerTurnInput) error {
	prompt, err := userMessage(input.Message.Attachments, input.Message.Text, nil)
	commandID := uuid.NewString()
	s.mu.Lock()
	client := s.client
	turn := s.activeTurn
	nativeSessionID := s.nativeSessID
	attended := client != nil && s.attendedLocked()
	if attended && err == nil {
		turn.commands[commandID] = false
	}
	s.mu.Unlock()

	if !attended {
		return provider.ErrSteerDeclined
	}
	if err != nil {
		return &provider.AdapterError{
			Driver:  domain.DriverClaude,
			Class:   domain.FailureClassValidationError,
			Message: err.Error(),
			Err:     err,
		}
	}
	s.allowReadingOf(input.Message.Attachments)
	if err := client.SendSteerUserMessage(nativeSessionID, commandID, prompt); err != nil {
		s.mu.Lock()
		delete(turn.commands, commandID)
		s.mu.Unlock()
		return &provider.AdapterError{
			Driver:  domain.DriverClaude,
			Class:   domain.FailureClassTransportError,
			Message: err.Error(),
			Err:     err,
		}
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

func (s *Session) InterruptTurn(ctx context.Context, _ provider.InterruptTurnInput) error {
	s.mu.Lock()
	client := s.client
	turn := s.activeTurn
	background := s.hasRunningTaskLocked()
	s.mu.Unlock()

	if client == nil {
		return nil
	}
	if turn == nil || turn.settled.Load() {
		if !background {
			return nil
		}
		return s.interrupt(ctx, client)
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

	for _, commandID := range s.queuedCommands(turn) {
		_ = client.CancelQueuedMessage(interruptCtx, commandID)
	}
	return s.interrupt(interruptCtx, client)
}

func (s *Session) interrupt(ctx context.Context, client *Client) error {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.adapter.cfg.InterruptTimeout)
		defer cancel()
	}
	if err := client.Interrupt(ctx); err != nil {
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

func (s *Session) closeLiveClient() {
	s.mu.Lock()
	client := s.client
	cancel := s.clientCancel
	toolConfig := s.toolConfig
	s.client = nil
	s.clientCancel = nil
	s.toolConfig = ""
	s.clientGen++
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if client != nil {
		_ = client.Close()
	}
	removeToolConfig(toolConfig)
}

func (s *Session) RollbackThread(_ context.Context, input provider.RollbackThreadInput) (provider.ThreadSnapshot, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return provider.ThreadSnapshot{}, provider.ErrSessionStopped
	}
	if s.attendedLocked() {
		s.mu.Unlock()
		return provider.ThreadSnapshot{}, &provider.AdapterError{
			Driver:  domain.DriverClaude,
			Class:   domain.FailureClassValidationError,
			Message: "cannot roll back Claude provider thread while a turn is active",
		}
	}
	s.mu.Unlock()

	s.closeLiveClient()

	now := time.Now().UTC()
	pt := input.ProviderThread
	pt.ProviderSessionID = &s.sessionID
	pt.Status = domain.ProviderThreadIdle
	pt.UpdatedAt = now

	switch input.Target.Type {
	case "thread_start":
		forkHead, _ := pt.Metadata[forkHeadMsgIDKey].(string)
		forkHead = strings.TrimSpace(forkHead)
		if forkHead == "" {
			pt.ID = domain.NewProviderThreadID()
			pt.NativeThreadRef = nil
			pt.NativeConversationHeadRef = nil
			s.mu.Lock()
			s.nativeSessID = ""
			cp := pt
			s.providerThread = &cp
			s.tools = input.Tools
			s.mu.Unlock()
			return provider.ThreadSnapshot{ProviderThread: pt}, nil
		}
		pt.NativeConversationHeadRef = &domain.ProviderRef{
			Driver:   domain.DriverClaude,
			NativeID: forkHead,
			Strength: domain.NativeRefWeak,
		}
		s.mu.Lock()
		cp := pt
		s.providerThread = &cp
		s.tools = input.Tools
		s.mu.Unlock()
		return provider.ThreadSnapshot{ProviderThread: pt}, nil

	case "provider_turn":
		if input.Target.ProviderTurn == nil {
			return provider.ThreadSnapshot{}, &provider.AdapterError{
				Driver:  domain.DriverClaude,
				Class:   domain.FailureClassValidationError,
				Message: "cannot roll back Claude thread without a target turn",
			}
		}
		if input.Target.ProviderTurn.ProviderThreadID != input.ProviderThread.ID {
			return provider.ThreadSnapshot{}, &provider.AdapterError{
				Driver:  domain.DriverClaude,
				Class:   domain.FailureClassValidationError,
				Message: fmt.Sprintf("cannot roll back Claude thread %s to turn from thread %s", input.ProviderThread.ID, input.Target.ProviderTurn.ProviderThreadID),
			}
		}
		cursor := ""
		if input.Target.ProviderTurn.NativeTurnRef != nil {
			cursor = strings.TrimSpace(input.Target.ProviderTurn.NativeTurnRef.NativeID)
		}
		if cursor == "" {
			hasLaterTerminal := false
			for _, t := range input.ProviderThreadTurns {
				if t.Ordinal > input.Target.ProviderTurn.Ordinal && t.Status != domain.ProviderTurnRunning {
					hasLaterTerminal = true
					break
				}
			}
			if hasLaterTerminal {
				return provider.ThreadSnapshot{}, &provider.AdapterError{
					Driver:  domain.DriverClaude,
					Class:   domain.FailureClassProviderError,
					Message: fmt.Sprintf("cannot roll back Claude thread %s to provider turn %s: no assistant message cursor recorded", input.ProviderThread.ID, input.Target.ProviderTurn.ID),
				}
			}
			pt.NativeConversationHeadRef = nil
		} else {
			pt.NativeConversationHeadRef = &domain.ProviderRef{
				Driver:   domain.DriverClaude,
				NativeID: cursor,
				Strength: domain.NativeRefWeak,
			}
		}
		s.mu.Lock()
		cp := pt
		s.providerThread = &cp
		s.tools = input.Tools
		s.mu.Unlock()
		return provider.ThreadSnapshot{ProviderThread: pt}, nil

	default:
		return provider.ThreadSnapshot{}, &provider.AdapterError{
			Driver:  domain.DriverClaude,
			Class:   domain.FailureClassValidationError,
			Message: fmt.Sprintf("unsupported rollback target type: %s", input.Target.Type),
		}
	}
}

func (s *Session) ForkThread(_ context.Context, input provider.ForkThreadInput) (domain.ProviderThread, error) {
	if input.SourceProviderThread.NativeThreadRef == nil || strings.TrimSpace(input.SourceProviderThread.NativeThreadRef.NativeID) == "" {
		return domain.ProviderThread{}, &provider.AdapterError{
			Driver:  domain.DriverClaude,
			Class:   domain.FailureClassValidationError,
			Message: "cannot fork Claude thread without a native session ID",
		}
	}
	var upToMessageID string
	if input.ProviderTurnID != nil {
		sourceTurns := make([]domain.ProviderTurn, 0, len(input.SourceProviderTurns))
		for _, t := range input.SourceProviderTurns {
			if t.ProviderThreadID == input.SourceProviderThread.ID {
				sourceTurns = append(sourceTurns, t)
			}
		}
		slices.SortFunc(sourceTurns, func(a, b domain.ProviderTurn) int {
			return a.Ordinal - b.Ordinal
		})
		boundaryIdx := slices.IndexFunc(sourceTurns, func(t domain.ProviderTurn) bool {
			return t.ID == *input.ProviderTurnID
		})
		if boundaryIdx < 0 {
			return domain.ProviderThread{}, &provider.AdapterError{
				Driver:  domain.DriverClaude,
				Class:   domain.FailureClassValidationError,
				Message: fmt.Sprintf("cannot fork Claude thread from provider turn %s: source turn not found", *input.ProviderTurnID),
			}
		}
		if ref := sourceTurns[boundaryIdx].NativeTurnRef; ref != nil && strings.TrimSpace(ref.NativeID) != "" {
			upToMessageID = strings.TrimSpace(ref.NativeID)
		} else if boundaryIdx == len(sourceTurns)-1 && input.SourceProviderThread.NativeConversationHeadRef != nil {
			upToMessageID = strings.TrimSpace(input.SourceProviderThread.NativeConversationHeadRef.NativeID)
		} else {
			return domain.ProviderThread{}, &provider.AdapterError{
				Driver:  domain.DriverClaude,
				Class:   domain.FailureClassProviderError,
				Message: fmt.Sprintf("cannot fork Claude thread from prior provider turn %s: no assistant message cursor recorded", *input.ProviderTurnID),
			}
		}
	}
	now := time.Now().UTC()
	targetThreadID := input.TargetThreadID
	srcID := input.SourceProviderThread.ID
	nativeID := strings.TrimSpace(input.SourceProviderThread.NativeThreadRef.NativeID)

	metadata := map[string]any{pendingForkKey: true}
	var headRef *domain.ProviderRef
	if upToMessageID != "" {
		metadata[forkHeadMsgIDKey] = upToMessageID
		headRef = &domain.ProviderRef{
			Driver:   domain.DriverClaude,
			NativeID: upToMessageID,
			Strength: domain.NativeRefWeak,
		}
	}

	forked := domain.ProviderThread{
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
		NativeConversationHeadRef: headRef,
		Status:                    domain.ProviderThreadIdle,
		ForkedFrom: &domain.ProviderThreadForkOrigin{
			ProviderThreadID: srcID,
			ProviderTurnID:   input.ProviderTurnID,
		},
		Metadata:  metadata,
		CreatedAt: now,
		UpdatedAt: now,
	}
	tracked := forked

	s.mu.Lock()
	s.nativeSessID = nativeID
	s.providerThread = &tracked
	s.tools = input.Tools
	s.mu.Unlock()

	return forked, nil
}

func awaitsFork(pt domain.ProviderThread, resumeID string) bool {
	pending, _ := pt.Metadata[pendingForkKey].(bool)
	return pending && pt.NativeThreadRef != nil && strings.TrimSpace(pt.NativeThreadRef.NativeID) == resumeID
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
		s.mu.Lock()
		removeToolConfig(s.toolConfig)
		s.mu.Unlock()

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

	s.mu.Lock()
	reply := turn.reply(itemID)
	if upd.Kind != "thinking" && upd.Text != "" {
		turn.finalText = upd.Text
	}
	s.mu.Unlock()

	if upd.Kind == "thinking" {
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
				Ordinal:          reply.ordinal,
				Status:           status,
				Text:             upd.Text,
				Streaming:        !upd.Completed,
				CompletedAt:      completedAt,
				UpdatedAt:        now,
			},
		})
		return
	}

	msgID := reply.messageID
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
			Ordinal:          reply.ordinal,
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
	s.frameMu.Lock()
	defer s.frameMu.Unlock()
	if frame.SessionID != "" {
		s.recordNativeSessionID(frame.SessionID)
	}

	switch {
	case frame.Task != nil:
		s.handleTask(frame.Task)
	case frame.Command != nil:
		s.handleCommand(*frame.Command)
	case frame.Background != nil:
		s.trackShells(frame.Background)
	default:
		s.route(frame)
	}
}

func (s *Session) route(frame *Frame) {
	if !s.holdFrame(frame) {
		s.deliver(frame)
	}
}

func (s *Session) deliver(frame *Frame) {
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
			metadata := maps.Clone(s.providerThread.Metadata)
			delete(metadata, pendingForkKey)
			s.providerThread.Metadata = metadata
			s.providerThread.NativeConversationHeadRef = nil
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
	if ev.ParentToolUseID != nil {
		return
	}

	body := ev.Event
	switch body.Type {
	case "message_start":
		if body.Message == nil {
			return
		}
		s.mu.Lock()
		turn.beginAPIMessage(body.Message.ID)
		s.mu.Unlock()
		if body.Message.Usage != nil {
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
		case "text", "thinking":
			reply := turn.newReply(cb.Type)
			blk.itemID, blk.messageID = reply.id, reply.messageID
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

	if msg.ParentToolUseID != nil {
		return
	}
	if uuid := strings.TrimSpace(msg.UUID); uuid != "" {
		s.mu.Lock()
		turn.lastAssistantUUID = uuid
		s.mu.Unlock()
	}

	if msg.Message.Usage != nil {
		s.mu.Lock()
		turn.currentUsage = MergeStreamUsage(turn.currentUsage, *msg.Message.Usage)
		usageCopy := turn.currentUsage
		s.mu.Unlock()
		s.emitTokenUsage(turn, usageCopy, nil)
	}

	s.mu.Lock()
	turn.beginAPIMessage(msg.Message.ID)
	s.mu.Unlock()

	for _, blk := range msg.Message.Content {
		switch {
		case blk.Type == "tool_use" && blk.ID != "":
			s.ensureToolStarted(turn, blk.ID, blk.Name, blk.Input)
		case blk.Type == "text":
			s.completeReply(turn, blk.Type, blk.Text)
		case blk.Type == "thinking":
			s.completeReply(turn, blk.Type, blk.Thinking)
		}
	}
}

func (s *Session) completeReply(turn *activeTurnState, kind, text string) {
	s.mu.Lock()
	itemID := turn.snapshotReply(kind).id
	s.mu.Unlock()
	if text != "" {
		s.coalescer.Complete(turn.providerTurnID.String(), itemID.String(), kind, text, false)
	}
}

func (s *Session) handleUserMessage(msg *UserMessage) {
	s.mu.Lock()
	turn := s.activeTurn
	s.mu.Unlock()
	if turn == nil || turn.settled.Load() || msg.ParentToolUseID != nil {
		return
	}
	results := slices.DeleteFunc(msg.ContentBlocks(), func(blk ContentBlock) bool {
		return blk.Type != "tool_result" || blk.ToolUseID == ""
	})
	patch := ""
	if len(results) == 1 {
		patch = msg.FilePatch()
	}
	for _, blk := range results {
		s.completeTool(turn, blk.ToolUseID, ExtractToolResultText(blk.Content), patch, blk.IsError)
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
	if turn == nil || !s.settlesLocked(turn, res) || !turn.settled.CompareAndSwap(false, true) {
		s.mu.Unlock()
		return
	}
	s.activeTurn = nil
	s.idleInit = false
	usageLimited := turn.usageLimited
	rateLimitResetAt := turn.rateLimitResetAt
	finalUsage := turn.currentUsage
	if finalUsage == (Usage{}) && res.Usage != nil {
		finalUsage = *res.Usage
	}
	hasText := turn.finalText != ""
	var fallbackItemID domain.TurnItemID
	if !hasText && !res.IsError && strings.TrimSpace(res.Result) != "" {
		fallbackItemID = turn.openReply("text").id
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

	if turn.interruptReq.Load() && (failureInfo == nil || strings.HasPrefix(res.TerminalReason, "aborted")) {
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
	s.noticeShells(turn)
	s.cancelPendingRequests(domain.RuntimeRequestCancelled, func(pr *pendingRequest) bool {
		return !s.outlivesTurnLocked(pr)
	})

	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	turnID := turn.providerTurnID
	attemptID := turn.input.AttemptID
	s.mu.Lock()
	assistantUUID := turn.lastAssistantUUID
	s.mu.Unlock()
	var nativeTurnRef *domain.ProviderRef
	if assistantUUID != "" {
		nativeTurnRef = &domain.ProviderRef{
			Driver:   domain.DriverClaude,
			NativeID: assistantUUID,
			Strength: domain.NativeRefWeak,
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
			Ordinal:          turn.input.ProviderTurnOrdinal,
			Status:           turnStatus,
			StartedAt:        &turn.startedAt,
			CompletedAt:      &now,
		},
	})
}

var (
	ansiEscapePattern       = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)
	dangerousRmLeadPattern  = regexp.MustCompile(`(?i)^Dangerous rm(?:dir)?\b`)
	dangerousRemovalPattern = regexp.MustCompile(`(?i)\bdangerous removal\b`)
)

func isClaudeDangerousRemovalReason(reason string) bool {
	cleaned := strings.TrimSpace(ansiEscapePattern.ReplaceAllString(reason, ""))
	if cleaned == "" {
		return false
	}
	return dangerousRmLeadPattern.MatchString(cleaned) ||
		dangerousRemovalPattern.MatchString(cleaned) ||
		cleaned == "This shell -c script runs rm and could not be checked" ||
		cleaned == "A permission rule denies a command in this shell -c script"
}

func (s *Session) handleControlRequest(req *ControlRequestMessage) {
	if req == nil || s.client == nil {
		return
	}
	if req.Request.Subtype == "elicitation" {
		s.handleElicitation(req)
		return
	}
	if req.Request.Subtype != "can_use_tool" {
		_ = s.client.RespondControlError(req.RequestID, fmt.Sprintf("unsupported control_request subtype: %s", req.Request.Subtype))
		return
	}

	if s.holdRequest(req) {
		return
	}

	s.mu.Lock()
	turn := s.activeTurn
	asking := s.askerLocked(req.Request.AgentID)
	activePermMode := PermissionModeForPolicy(s.runtimePolicy)
	s.mu.Unlock()
	if asking != nil {
		turn = asking.turn
	}
	if turn == nil || asking == nil && turn.settled.Load() {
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

	if toolName != "AskUserQuestion" && req.Request.AgentID == "" {
		s.ensureToolStarted(turn, toolUseID, toolName, req.Request.Input)
	}

	if toolName == "AskUserQuestion" {
		s.handleAskUserQuestion(turn, req, asking)
		return
	}

	if toolName == "Read" && s.readsAttachment(req.Request.Input) {
		_ = s.client.RespondControlSuccess(req.RequestID, PermissionResult{
			Behavior:     "allow",
			UpdatedInput: req.Request.Input,
			ToolUseID:    req.Request.ToolUseID,
		})
		return
	}

	if turn.input.RuntimePolicy.InteractionMode == domain.InteractionModePlan &&
		turn.input.RuntimePolicy.ApprovalPolicy == domain.ApprovalPolicyNever {
		_ = s.client.RespondControlSuccess(req.RequestID, PermissionResult{
			Behavior:  "deny",
			Message:   "This tool requires approval in Plan mode, but approvals are disabled for this thread.",
			ToolUseID: req.Request.ToolUseID,
		})
		return
	}

	if toolName == "Bash" &&
		activePermMode == "bypassPermissions" &&
		(len(req.Request.MatchedAskRule) == 0 || string(req.Request.MatchedAskRule) == "null") &&
		isClaudeDangerousRemovalReason(req.Request.DecisionReason) {
		safetyReason := strings.TrimSpace(ansiEscapePattern.ReplaceAllString(req.Request.DecisionReason, ""))
		_ = s.client.RespondControlSuccess(req.RequestID, PermissionResult{
			Behavior:  "deny",
			Message:   fmt.Sprintf("Claude Code's removal safety check denied this command; the user did not reject it. The command did not run. Do not bypass the check by splitting the removal, putting it in a script, or using another tool or shell. If the warning below supplies a safe rewrite, use it and let the same check evaluate it. Otherwise continue the rest of the task without the removal and tell the user what you needed to delete and why. Warning: %s", safetyReason),
			ToolUseID: req.Request.ToolUseID,
		})
		return
	}

	s.handleToolApproval(turn, req, toolUseID, asking)
}

func (s *Session) handleElicitation(req *ControlRequestMessage) {
	if req.Request.Mode == "url" {
		_ = s.client.RespondControlSuccess(req.RequestID, ElicitationResult{Action: "cancel"})
		return
	}
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if len(req.Request.RequestedSchema) > 0 && (json.Unmarshal(req.Request.RequestedSchema, &schema) != nil || len(schema.Properties) > 0) {
		_ = s.client.RespondControlSuccess(req.RequestID, ElicitationResult{Action: "cancel"})
		return
	}

	s.mu.Lock()
	turn := s.activeTurn
	grantKey := req.Request.MCPServerName + "\x00" + req.Request.Message
	_, grantedForSession := s.mcpElicitationGrants[grantKey]
	s.mu.Unlock()
	if turn == nil || turn.settled.Load() {
		_ = s.client.RespondControlSuccess(req.RequestID, ElicitationResult{Action: "cancel"})
		return
	}
	if grantedForSession {
		_ = s.client.RespondControlSuccess(req.RequestID, ElicitationResult{Action: "accept", Content: json.RawMessage(`{}`)})
		return
	}

	now := time.Now().UTC()
	reqID := domain.NewRuntimeRequestID()
	itemID := domain.NewTurnItemID()
	nodeID := domain.NewNodeID()
	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	turnID := turn.providerTurnID
	prompt := req.Request.Message
	if req.Request.MCPServerName != "" {
		prompt = fmt.Sprintf("MCP server %s: %s", req.Request.MCPServerName, req.Request.Message)
	}
	options := []domain.ApprovalOption{
		{Decision: domain.ApprovalAccept, Label: "Allow once"},
		{Decision: domain.ApprovalAcceptForSession, Label: "Allow for session"},
		{Decision: domain.ApprovalDecline, Label: "Decline"},
	}

	rtReq := domain.RuntimeRequest{
		ID:             reqID,
		ThreadID:       turn.input.ThreadID,
		RunID:          &runID,
		NodeID:         nodeID,
		ProviderTurnID: &turnID,
		NativeRequestRef: &domain.ProviderRef{
			Driver:   domain.DriverClaude,
			NativeID: "mcp-elicitation:" + req.RequestID,
			Strength: domain.NativeRefStrong,
		},
		Kind:    domain.RequestKindMCPElicitation,
		Status:  domain.RuntimeRequestPending,
		Prompt:  prompt,
		Options: options,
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
		RequestKind:      domain.RequestKindMCPElicitation,
		Prompt:           prompt,
		Options:          options,
		StartedAt:        &now,
		UpdatedAt:        now,
	}

	pending := &pendingRequest{
		request:    rtReq,
		turnItem:   turnItem,
		decisionCh: make(chan provider.RespondToRequestInput, 1),
		cancelCh:   make(chan struct{}),
	}

	s.mu.Lock()
	if s.closed || turn.settled.Load() {
		s.mu.Unlock()
		_ = s.client.RespondControlSuccess(req.RequestID, ElicitationResult{Action: "cancel"})
		return
	}
	s.pendingReqs[reqID] = pending
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.pendingReqs, reqID)
		s.mu.Unlock()
	}()

	s.emitResolvedRequest(turn, rtReq, turnItem)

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
		turnItem.CompletedAt = &resolvedAt
		turnItem.UpdatedAt = resolvedAt
		switch decision {
		case domain.ApprovalAccept, domain.ApprovalAcceptForSession, domain.ApprovalAcceptAlways:
			turnItem.Status = domain.TurnItemStatusCompleted
			if decision == domain.ApprovalAcceptForSession || decision == domain.ApprovalAcceptAlways {
				s.mu.Lock()
				s.mcpElicitationGrants[grantKey] = struct{}{}
				s.mu.Unlock()
			}
			s.emitResolvedRequest(turn, rtReq, turnItem)
			_ = s.client.RespondControlSuccess(req.RequestID, ElicitationResult{Action: "accept", Content: json.RawMessage(`{}`)})
		case domain.ApprovalCancel:
			turnItem.Status = domain.TurnItemStatusCancelled
			s.emitResolvedRequest(turn, rtReq, turnItem)
			_ = s.client.RespondControlSuccess(req.RequestID, ElicitationResult{Action: "cancel"})
		default:
			turnItem.Status = domain.TurnItemStatusCancelled
			s.emitResolvedRequest(turn, rtReq, turnItem)
			_ = s.client.RespondControlSuccess(req.RequestID, ElicitationResult{Action: "decline"})
		}
	case <-pending.cancelCh:
		_ = s.client.RespondControlSuccess(req.RequestID, ElicitationResult{Action: "cancel"})
	}
}

func (s *Session) handleAskUserQuestion(turn *activeTurnState, req *ControlRequestMessage, asking *taskAsker) {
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

	asking.tag(&rtReq, &turnItem)
	pending := &pendingRequest{
		request:    rtReq,
		turnItem:   turnItem,
		toolName:   req.Request.ToolName,
		toolUseID:  req.Request.ToolUseID,
		toolInput:  req.Request.Input,
		decisionCh: make(chan provider.RespondToRequestInput, 1),
		cancelCh:   make(chan struct{}),
	}

	pending.taskID = asking.task()
	s.mu.Lock()
	if s.closed || turn.settled.Load() && !s.outlivesTurnLocked(pending) {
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

func (s *Session) handleToolApproval(turn *activeTurnState, req *ControlRequestMessage, toolUseID string, asking *taskAsker) {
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
	prompt = asking.attribute(prompt)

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

	asking.tag(&rtReq, &turnItem)
	pending := &pendingRequest{
		request:    rtReq,
		turnItem:   turnItem,
		toolName:   req.Request.ToolName,
		toolUseID:  toolUseID,
		toolInput:  req.Request.Input,
		decisionCh: make(chan provider.RespondToRequestInput, 1),
		cancelCh:   make(chan struct{}),
	}

	pending.taskID = asking.task()
	s.mu.Lock()
	if s.closed || turn.settled.Load() && !s.outlivesTurnLocked(pending) {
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

			classification := "user_temporary"
			if decision == domain.ApprovalAcceptForSession || decision == domain.ApprovalAcceptAlways {
				classification = "user_permanent"
			}
			permRes := PermissionResult{
				Behavior:               "allow",
				UpdatedInput:           req.Request.Input,
				DecisionClassification: classification,
				ToolUseID:              req.Request.ToolUseID,
			}
			switch decision {
			case domain.ApprovalAcceptAlways:
				permRes.UpdatedPermissions = req.Request.PermissionSuggestions
			case domain.ApprovalAcceptForSession:
				permRes.UpdatedPermissions = sessionScopedPermissions(req.Request.PermissionSuggestions, s.isPlanning(turn), req.Request.ToolName)
			}
			_ = s.client.RespondControlSuccess(req.RequestID, permRes)

		default:
			rtReq.Status = domain.RuntimeRequestResolved
			turnItem.Status = domain.TurnItemStatusCancelled
			turnItem.CompletedAt = &resolvedAt
			turnItem.UpdatedAt = resolvedAt
			s.emitResolvedRequest(turn, rtReq, turnItem)

			feedback := strings.TrimSpace(resp.Feedback)
			denyMsg := "User declined tool execution."
			if feedback != "" {
				denyMsg = "The user declined this tool call and said:\n" + feedback
			} else if decision == domain.ApprovalCancel {
				denyMsg = "User cancelled tool execution."
			}
			_ = s.client.RespondControlSuccess(req.RequestID, PermissionResult{
				Behavior:               "deny",
				DecisionClassification: "user_reject",
				Message:                denyMsg,
				Interrupt:              decision == domain.ApprovalCancel,
				ToolUseID:              req.Request.ToolUseID,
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
	if edits := claudeEdits(toolName, rawInput); edits != nil {
		state.edits = edits
	}
	stCopy := *state
	s.mu.Unlock()

	s.emit(toolItemEvent(turn, stCopy, domain.TurnItemStatusRunning, nil))
}

func (s *Session) completeTool(turn *activeTurnState, nativeToolID, output, patch string, isError bool) {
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
	state.output = output
	if patch != "" && state.itemType == domain.TurnItemFileChange {
		state.patch = patch
		state.edits = nil
	}
	stCopy := *state
	s.mu.Unlock()

	now := time.Now().UTC()
	status := domain.TurnItemStatusCompleted
	if isError {
		status = domain.TurnItemStatusFailed
	}
	s.emit(toolItemEvent(turn, stCopy, status, &now))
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
	for _, st := range toSettle {
		s.emit(toolItemEvent(turn, st, terminalStatus, &now))
	}
}

func toolItemEvent(turn *activeTurnState, state activeToolState, status domain.TurnItemStatus, completedAt *time.Time) provider.ProviderEvent {
	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	turnID := turn.providerTurnID
	return provider.ProviderEvent{
		Type:             provider.EventTurnItemUpdated,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &turnID,
		TurnItem: &domain.TurnItem{
			ID:               state.itemID,
			Type:             state.itemType,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			NodeID:           &state.nodeID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &turnID,
			NativeItemRef: &domain.ProviderRef{
				Driver:   domain.DriverClaude,
				NativeID: state.nativeID,
				Strength: domain.NativeRefStrong,
			},
			Ordinal:     state.ordinal,
			Status:      status,
			ToolName:    state.toolName,
			Command:     state.command,
			FileName:    state.fileName,
			Pattern:     state.pattern,
			Input:       state.input,
			Output:      state.output,
			Edits:       state.edits,
			DiffStr:     state.patch,
			StartedAt:   &state.startedAt,
			CompletedAt: completedAt,
			UpdatedAt:   time.Now().UTC(),
		},
	}
}

func (s *Session) cancelAllPendingRequests(status domain.RuntimeRequestStatus) {
	s.cancelPendingRequests(status, func(*pendingRequest) bool { return true })
}

func (s *Session) cancelPendingRequests(status domain.RuntimeRequestStatus, covers func(*pendingRequest) bool) {
	s.mu.Lock()
	reqs := make([]*pendingRequest, 0, len(s.pendingReqs))
	for id, pr := range s.pendingReqs {
		if !covers(pr) {
			continue
		}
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

func (s *Session) handleClientExit(gen uint64, exitErr error) {
	s.mu.Lock()
	current := s.clientGen == gen
	s.mu.Unlock()
	if !current {
		return
	}
	s.handleProcessExit(exitErr)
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
	s.releaseReports()
	s.mu.Lock()
	s.wake, s.idleInit, s.shells = nil, false, nil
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

func claudeEdits(toolName string, rawInput json.RawMessage) []domain.TextEdit {
	var in struct {
		FilePath  string `json:"file_path"`
		OldString string `json:"old_string"`
		NewString string `json:"new_string"`
		Content   string `json:"content"`
		Edits     []struct {
			OldString string `json:"old_string"`
			NewString string `json:"new_string"`
		} `json:"edits"`
	}
	if json.Unmarshal(rawInput, &in) != nil || in.FilePath == "" {
		return nil
	}
	switch toolName {
	case "Edit":
		return []domain.TextEdit{{Path: in.FilePath, Old: in.OldString, New: in.NewString}}
	case "MultiEdit":
		edits := make([]domain.TextEdit, 0, len(in.Edits))
		for _, e := range in.Edits {
			edits = append(edits, domain.TextEdit{Path: in.FilePath, Old: e.OldString, New: e.NewString})
		}
		return edits
	case "Write":
		return []domain.TextEdit{{Path: in.FilePath, New: in.Content}}
	default:
		return nil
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
