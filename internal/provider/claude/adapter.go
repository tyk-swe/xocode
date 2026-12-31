package claude

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/transcript"
)

type Config struct {
	InstanceID       domain.ProviderInstanceID
	DisplayName      string
	Binary           string
	ExtraArgs        []string
	Env              []string
	RevealSecret     provider.SecretRevealer
	EnvResolver      func(context.Context) ([]string, error)
	SessionStoreKey  string
	DefaultModel     string
	Models           []string
	FlushInterval    time.Duration
	IncludePartials  *bool
	InterruptTimeout time.Duration
	WakeGrace        time.Duration
}

type Adapter struct {
	cfg Config
}

func NewAdapter(cfg Config) *Adapter {
	cfg.InstanceID = cmp.Or(cfg.InstanceID, domain.DefaultInstanceIDForDriver(domain.DriverClaude))
	cfg.DisplayName = cmp.Or(cfg.DisplayName, "Claude Code")
	cfg.Binary = cmp.Or(cfg.Binary, "claude")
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
	_ provider.ProviderAdapter               = (*Adapter)(nil)
	_ provider.NativeSessionLister           = (*Adapter)(nil)
	_ provider.NativeSessionTranscriptReader = (*Adapter)(nil)
)

func (a *Adapter) InstanceID() domain.ProviderInstanceID { return a.cfg.InstanceID }
func (a *Adapter) Driver() domain.ProviderDriverKind     { return domain.DriverClaude }
func (a *Adapter) DisplayName() string                   { return a.cfg.DisplayName }
func (a *Adapter) NativeSessionStoreKey() string         { return a.cfg.SessionStoreKey }

func (a *Adapter) transcriptRoot() string {
	dir := provider.ExpandPath(provider.LookupEnvSlice(a.cfg.Env, "CLAUDE_CONFIG_DIR"))
	if dir == "" {
		dir = strings.TrimSpace(a.cfg.SessionStoreKey)
	}
	if dir == "" {
		dir = provider.DefaultClaudeConfigDir()
	}
	return filepath.Join(dir, "projects")
}

func (a *Adapter) ListNativeSessions(ctx context.Context, cwd string) ([]provider.NativeSessionInfo, error) {
	sessions, err := transcript.Scan(ctx, domain.DriverClaude, a.transcriptRoot(), cwd, transcript.DefaultBudget())
	if err != nil {
		return nil, err
	}
	for i := range sessions {
		sessions[i].ProviderInstanceID = a.cfg.InstanceID
	}
	return sessions, nil
}

func (a *Adapter) ReadNativeSessionTranscript(ctx context.Context, sessionID string) (provider.NativeSessionTranscript, error) {
	return transcript.ReadTranscript(ctx, domain.DriverClaude, a.transcriptRoot(), sessionID, transcript.DefaultBudget())
}

func (a *Adapter) resolvedEnv(ctx context.Context) ([]string, error) {
	if a.cfg.EnvResolver != nil {
		return a.cfg.EnvResolver(ctx)
	}
	return provider.ResolveEnvSlice(ctx, a.cfg.Env, a.cfg.RevealSecret)
}

func (a *Adapter) Capabilities() domain.ProviderCapabilities {
	return domain.ProviderCapabilities{
		Sessions: domain.SessionCapabilities{
			SupportsModelSwitchInSession:        true,
			SupportsProviderSwitchingViaHandoff: true,
		},
		Threads: domain.ThreadCapabilities{
			CanCreateEmptyThread:  true,
			CanForkThread:         true,
			ExposesNativeThreadID: true,
		},
		Turns: domain.TurnCapabilities{
			EmitsTurnStarted:                 true,
			EmitsTurnCompleted:               true,
			SupportsInterrupt:                true,
			SupportsNativeResume:             true,
			SupportsActiveSteering:           true,
			ActiveSteeringAcceptsAttachments: true,
			SupportsQueuedMessages:           true,
			TerminalStatusQuality:            domain.TerminalStatusStrong,
		},
		Streaming: domain.StreamingCapabilities{
			StreamsAssistantText:  true,
			StreamsReasoning:      true,
			EmitsMessageCompleted: true,
		},
		Tools: domain.ToolCapabilities{
			ExposesToolItemIDs:     true,
			EmitsToolStarted:       true,
			EmitsToolCompleted:     true,
			EmitsToolOutput:        true,
			SupportsMCPTools:       true,
			SupportsBackgroundWait: true,
		},
		Approvals: domain.ApprovalCapabilities{
			SupportsCommandApproval:           true,
			SupportsFileReadApproval:          true,
			SupportsFileChangeApproval:        true,
			ApprovalsHaveNativeRequestIDs:     true,
			ApprovalCallbacksAreLiveOnly:      true,
			ApprovalsCanOriginateFromSubagent: true,
		},
		Planning: domain.PlanningCapabilities{
			EmitsPlanUpdated:            true,
			EmitsProposedPlan:           true,
			SupportsStructuredQuestions: true,
		},
		Subagents: domain.SubagentCapabilities{
			SupportsSubagents:      true,
			EmitsSubagentLifecycle: true,
		},
		Context: domain.ContextCapabilities{
			AcceptsSystemContext:        true,
			AcceptsDeveloperContext:     true,
			AcceptsSyntheticUserContext: true,
			CanConsumeHandoffSummaries:  true,
			SupportsDeltaHandoff:        true,
			SupportsFullThreadHandoff:   true,
			CanCompactContext:           true,
		},
		Checkpointing: domain.CheckpointCapabilities{
			AppCanCheckpointFilesystem:     true,
			SupportsNestedCheckpointScopes: true,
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

func (a *Adapter) probeSpec() provider.ProbeCLISpec {
	return provider.ProbeCLISpec{
		InstanceID:   a.cfg.InstanceID,
		Driver:       domain.DriverClaude,
		DisplayName:  a.cfg.DisplayName,
		CLIName:      "Claude",
		Binary:       a.cfg.Binary,
		ExtraArgs:    a.cfg.ExtraArgs,
		Env:          a.cfg.Env,
		DefaultModel: a.cfg.DefaultModel,
		Models:       a.cfg.Models,
		Curated:      CuratedModels(),
		Capabilities: a.Capabilities(),
	}
}

func (a *Adapter) Probe(ctx context.Context) provider.ProbeResult {
	return provider.ProbeCLI(ctx, a.probeSpec())
}

func (a *Adapter) OpenSession(ctx context.Context, input provider.OpenSessionInput) (provider.SessionHandle, error) {
	if err := provider.ValidateSessionCompatibility(ctx, a.probeSpec()); err != nil {
		return nil, err
	}
	sessionID := cmp.Or(input.ProviderSessionID, domain.NewProviderSessionID())
	now := time.Now().UTC()
	cwd := provider.CanonicalizeCWD(input.RuntimePolicy.Cwd)
	model := provider.NormalizeModelSlug(input.ModelSelection.Model)

	sess := &Session{
		adapter:       a,
		sessionID:     sessionID,
		threadID:      input.ThreadID,
		cwd:           cwd,
		model:         model,
		sessionEnv:    maps.Clone(input.Env),
		runtimePolicy: input.RuntimePolicy,
		nativeSessID:  strings.TrimSpace(input.InitialNativeThread),
		attached:      make(map[string]struct{}),
		emitter:       provider.NewEventEmitter(domain.DriverClaude, sessionID, 256),
		turnsByID:     make(map[domain.ProviderTurnID]*activeTurnState),
		tasks:         make(map[string]*nativeTask),
		noticedShells: make(map[string]struct{}),
		providerSess:  provider.NewProviderSession(sessionID, domain.DriverClaude, a.cfg.InstanceID, domain.ProviderSessionReady, cwd, model, a.Capabilities(), now),
	}
	sess.requests = provider.NewRuntimeRequests(&sess.mu, sess.emitter)
	sess.coalescer = provider.NewTextDeltaCoalescer(a.cfg.FlushInterval, sess.onCoalescedDelta)
	return sess, nil
}

func PermissionModeForPolicy(policy provider.RuntimePolicy) string {
	if policy.InteractionMode == domain.InteractionModePlan {
		return "plan"
	}
	switch policy.RuntimeMode {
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

const pendingForkKey = "forkSession"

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
	blockType string
	itemID    domain.TurnItemID
	messageID domain.MessageID
	toolUseID string
	toolName  string
	inputBuf  strings.Builder
}

type activeTurnState struct {
	input            provider.StartTurnInput
	scope            provider.TurnScope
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
	apiMessageID     string
	requestedAt      time.Time
	replies          []replyItem
	messageStart     int
	usageLimited     bool
	rateLimitResetAt *time.Time
	finalText        string
	promptCommand    string
	commands         map[string]bool
	deferredResult   *ResultMessage
}

func (t *activeTurnState) markStarted() {
	t.turnStartedOnce.Do(func() { close(t.turnStartedCh) })
}

func (t *activeTurnState) nextOrdinal() int {
	return int(t.itemSeq.Add(1))
}

func (t *activeTurnState) providerTurn(status domain.ProviderTurnStatus, model string, completedAt *time.Time) *domain.ProviderTurn {
	pt := t.scope.ProviderTurn(status, model, completedAt, "")
	pt.NativeThreadRef = nil
	return pt
}

type replyItem struct {
	kind         string
	id           domain.TurnItemID
	messageID    domain.MessageID
	ordinal      int
	snapshotted  bool
	streamed     bool
	streamedText string
}

func (t *activeTurnState) markStreamed(id domain.TurnItemID, text string) {
	if i := slices.IndexFunc(t.replies, func(r replyItem) bool { return r.id == id }); i >= 0 {
		t.replies[i].streamed = true
		t.replies[i].streamedText = text
	}
}

func (t *activeTurnState) beginAPIMessage(id string) {
	if id == "" || id == t.apiMessageID {
		return
	}
	t.requestedAt = time.Time{}
	if t.apiMessageID == "" {
		t.apiMessageID = id
		return
	}
	t.apiMessageID = id
	t.messageStart = len(t.replies)
}

func (t *activeTurnState) newReply(kind string) replyItem {
	msgID := domain.NewMessageID()
	itemID := domain.NewTurnItemID()
	if kind == "text" {
		itemID = domain.AssistantMessageItemID(msgID)
	}
	reply := replyItem{kind: kind, id: itemID, messageID: msgID, ordinal: t.nextOrdinal()}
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
	for _, key := range []string{"effort", "reasoningEffort"} {
		if v, ok := raw[key].(string); ok && strings.TrimSpace(v) != "" {
			out.effort = strings.ToLower(strings.TrimSpace(v))
			break
		}
	}
	out.fastMode, _ = raw["fastMode"].(bool)
	out.ultracode, _ = raw["ultracode"].(bool)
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

type Session struct {
	adapter         *Adapter
	sessionID       domain.ProviderSessionID
	threadID        domain.ThreadID
	cwd             string
	model           string
	sessionEnv      map[string]string
	appliedModel    string
	appliedSettings map[string]any
	runtimePolicy   provider.RuntimePolicy
	nativeSessID    string

	mu               sync.Mutex
	providerSess     domain.ProviderSession
	providerThread   *domain.ProviderThread
	client           *Client
	clientCancel     context.CancelFunc
	activeTurn       *activeTurnState
	turnsByID        map[domain.ProviderTurnID]*activeTurnState
	requests         *provider.RuntimeRequests
	tasks            map[string]*nativeTask
	lastInput        provider.StartTurnInput
	reportsCommand   bool
	initialized      bool
	idleInit         bool
	wake             []*Frame
	reportTimer      *time.Timer
	shells           []string
	noticedShells    map[string]struct{}
	attached         map[string]struct{}
	rateLimitWindows map[string]domain.QuotaWindow
	tools            *provider.ToolServer
	toolConfig       string
	closed           bool

	coalescer    *provider.TextDeltaCoalescer
	emitter      *provider.EventEmitter
	settleMu     sync.Mutex
	frameMu      sync.Mutex
	closeOnce    sync.Once
	exitNotified atomic.Bool
}

var _ provider.SessionHandle = (*Session)(nil)

func (s *Session) SessionID() domain.ProviderSessionID   { return s.sessionID }
func (s *Session) InstanceID() domain.ProviderInstanceID { return s.adapter.cfg.InstanceID }
func (s *Session) Driver() domain.ProviderDriverKind     { return domain.DriverClaude }
func (s *Session) Events() <-chan provider.ProviderEvent { return s.emitter.Channel() }
func (s *Session) emit(ev provider.ProviderEvent)        { s.emitter.Emit(ev) }

func (s *Session) ProviderSession() domain.ProviderSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.providerSess
}

func claudeErr(class domain.ProviderFailureClass, refused bool, err error) *provider.AdapterError {
	return &provider.AdapterError{
		Driver:              domain.DriverClaude,
		Class:               class,
		Message:             err.Error(),
		RefusedBeforePrompt: refused,
		Err:                 err,
	}
}

func (s *Session) EnsureThread(_ context.Context, input provider.EnsureThreadInput) (domain.ProviderThread, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return domain.ProviderThread{}, provider.ErrSessionStopped
	}
	if cwd := provider.CanonicalizeCWD(input.RuntimePolicy.Cwd); cwd != "" {
		s.cwd, s.providerSess.Cwd = cwd, cwd
	}
	if model := provider.NormalizeModelSlug(input.ModelSelection.Model); model != "" {
		s.model, s.providerSess.Model = model, model
	}
	s.runtimePolicy = input.RuntimePolicy
	s.tools = input.Tools

	pt := provider.NewProviderThread(domain.DriverClaude, s.adapter.cfg.InstanceID, s.sessionID, input.ThreadID, s.nativeSessID, nil, nil)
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
	pt.ProviderInstanceID = s.adapter.cfg.InstanceID
	pt.ProviderSessionID = &s.sessionID
	pt.Status = domain.ProviderThreadIdle
	pt.UpdatedAt = time.Now().UTC()
	if pt.NativeThreadRef != nil && pt.NativeThreadRef.NativeID != "" {
		s.nativeSessID = pt.NativeThreadRef.NativeID
	}
	if input.RuntimePolicy != nil {
		s.runtimePolicy = *input.RuntimePolicy
		if cwd := provider.CanonicalizeCWD(input.RuntimePolicy.Cwd); cwd != "" {
			s.cwd = cwd
		}
	}
	if input.ModelSelection != nil {
		if m := provider.NormalizeModelSlug(input.ModelSelection.Model); m != "" {
			s.model = m
		}
	}
	s.providerThread = &pt
	return pt, nil
}

func (s *Session) ensureClient(ctx context.Context, input provider.StartTurnInput) (*Client, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, provider.ErrSessionStopped
	}
	if s.activeTurn != nil && !s.activeTurn.settled.Load() {
		s.mu.Unlock()
		return nil, &provider.AdapterError{
			Driver:  domain.DriverClaude,
			Class:   domain.FailureClassValidationError,
			Message: "another Claude turn is already active on this session",
		}
	}
	var staleClient *Client
	if s.client != nil {
		select {
		case <-s.client.Done():
			s.client = nil
		default:
			if !slices.Equal(s.runtimePolicy.AdditionalDirs, input.RuntimePolicy.AdditionalDirs) {
				staleClient = s.client
				s.client = nil
			} else {
				client := s.client
				s.runtimePolicy = input.RuntimePolicy
				s.mu.Unlock()
				return client, nil
			}
		}
	}
	s.mu.Unlock()
	if staleClient != nil {
		_ = staleClient.Close()
	}

	resolvedEnv, err := s.adapter.resolvedEnv(ctx)
	if err != nil {
		return nil, claudeErr(domain.FailureClassProviderError, true, err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, provider.ErrSessionStopped
	}
	if s.activeTurn != nil && !s.activeTurn.settled.Load() {
		return nil, &provider.AdapterError{
			Driver:  domain.DriverClaude,
			Class:   domain.FailureClassValidationError,
			Message: "another Claude turn is already active on this session",
		}
	}
	client, err := s.ensureClientLocked(input, resolvedEnv)
	if err != nil {
		return nil, claudeErr(domain.FailureClassTransportError, true, err)
	}
	s.runtimePolicy = input.RuntimePolicy
	return client, nil
}

func (s *Session) ensureClientLocked(input provider.StartTurnInput, resolvedEnv []string) (*Client, error) {
	if s.client != nil {
		select {
		case <-s.client.Done():
			s.client = nil
		default:
			return s.client, nil
		}
	}

	cwd := cmp.Or(provider.CanonicalizeCWD(input.RuntimePolicy.Cwd), s.cwd)
	model := cmp.Or(provider.NormalizeModelSlug(input.ModelSelection.Model), s.model)
	resumeID := s.nativeSessID
	if resumeID == "" && input.ProviderThread.NativeThreadRef != nil {
		resumeID = strings.TrimSpace(input.ProviderThread.NativeThreadRef.NativeID)
	}

	includePartials := true
	if s.adapter.cfg.IncludePartials != nil {
		includePartials = *s.adapter.cfg.IncludePartials
	}

	settings := flagSettings(parseClaudeOptions(input.ModelSelection.Options))
	launchEffort, _ := settings[effortSetting].(string)
	launchSettings := maps.Clone(settings)
	delete(launchSettings, effortSetting)

	sessionEnv := provider.MergeSessionEnv(resolvedEnv, s.sessionEnv)

	opts := LaunchOptions{
		Binary:          s.adapter.cfg.Binary,
		ExtraArgs:       s.adapter.cfg.ExtraArgs,
		CWD:             cwd,
		AdditionalDirs:  slices.Clone(input.RuntimePolicy.AdditionalDirs),
		Env:             sessionEnv,
		ExactEnv:        len(sessionEnv) > 0,
		Model:           model,
		Effort:          launchEffort,
		Settings:        launchSettings,
		PermissionMode:  PermissionModeForPolicy(input.RuntimePolicy),
		ResumeSessionID: resumeID,
		ForkSession:     awaitsFork(input.ProviderThread, resumeID),
		IncludePartials: includePartials,
	}

	if s.tools != nil {
		path, err := writeToolConfig(*s.tools)
		if err != nil {
			return nil, err
		}
		opts.ToolConfig = path
		opts.Env = provider.WithLocalNoProxyExact(opts.Env)
		opts.ExactEnv = true
		opts.AppendSystemPrompt = buildClaudeSystemPromptAppend(s.tools)
		for _, skill := range s.tools.DisabledSkills {
			opts.DisallowedTools = append(opts.DisallowedTools, "Skill("+skill+")")
		}
		if opts.Settings == nil {
			opts.Settings = map[string]any{}
		}
		if envMap, ok := opts.Settings["env"].(map[string]any); ok {
			envMap["ENABLE_TOOL_SEARCH"] = "true"
		} else {
			opts.Settings["env"] = map[string]any{"ENABLE_TOOL_SEARCH": "true"}
		}
	}

	clientCtx, cancel := context.WithCancel(context.Background())
	client, err := StartClient(clientCtx, opts, ClientHooks{
		OnFrame: s.handleFrame,
		OnExit:  s.handleProcessExit,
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
	s.client, s.toolConfig, s.clientCancel = client, opts.ToolConfig, cancel
	s.initialized = false
	s.model, s.appliedModel, s.appliedSettings = model, model, settings
	s.providerSess.Status = domain.ProviderSessionRunning
	s.providerSess.Cwd, s.providerSess.Model = cwd, model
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
	prompt, err := userMessage(input.Message.Attachments, promptText, provider.AppContextTexts(input.AppContext))
	if err != nil {
		return claudeErr(domain.FailureClassValidationError, true, err)
	}

	requestedModel := provider.NormalizeModelSlug(input.ModelSelection.Model)
	client, err := s.ensureClient(ctx, input)
	if err != nil {
		return err
	}

	if err := s.applySelection(ctx, client, requestedModel, flagSettings(parsedOpts)); err != nil {
		return claudeErr(domain.FailureClassProviderError, true, err)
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

	if err := client.SendUserMessage(ctx, nativeSessionID, commandID, prompt); err != nil {
		s.mu.Lock()
		turn.settled.Store(true)
		delete(s.turnsByID, turn.providerTurnID)
		s.activeTurn = nil
		s.mu.Unlock()
		return claudeErr(domain.FailureClassTransportError, true, err)
	}
	s.mu.Lock()
	initialized := s.initialized
	s.mu.Unlock()
	if initialized {
		turn.markStarted()
	}
	return nil
}

func (s *Session) beginTurnLocked(input provider.StartTurnInput) *activeTurnState {
	now := time.Now().UTC()
	turnID := domain.NewProviderTurnID()
	turn := &activeTurnState{
		input:          input,
		scope:          provider.NewTurnScope(domain.DriverClaude, input, turnID, now),
		providerTurnID: turnID,
		startedAt:      now,
		turnStartedCh:  make(chan struct{}),
		streamBlocks:   make(map[int]*activeStreamBlock),
		openTools:      make(map[string]*activeToolState),
		commands:       make(map[string]bool),
	}
	s.activeTurn = turn
	s.turnsByID[turnID] = turn
	s.lastInput = input
	return turn
}

func (s *Session) emitTurnStarted(turn *activeTurnState, model string) {
	ev := turn.scope.Event(provider.EventTurnStarted)
	ev.ProviderTurn = turn.providerTurn(domain.ProviderTurnRunning, model, nil)
	s.emit(ev)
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

func (s *Session) SteerTurn(ctx context.Context, input provider.SteerTurnInput) error {
	prompt, err := userMessage(input.Message.Attachments, input.Message.Text, provider.AppContextTexts(input.AppContext))
	commandID := uuid.NewString()
	s.mu.Lock()
	client, turn, nativeSessionID := s.client, s.activeTurn, s.nativeSessID
	attended := client != nil && s.attendedLocked()
	if attended && err == nil {
		turn.commands[commandID] = false
	}
	s.mu.Unlock()

	if !attended {
		return provider.ErrSteerDeclined
	}
	if err != nil {
		return claudeErr(domain.FailureClassValidationError, false, err)
	}
	s.allowReadingOf(input.Message.Attachments)
	if err := client.SendUserMessage(ctx, nativeSessionID, commandID, prompt); err != nil {
		var settle *ResultMessage
		s.mu.Lock()
		delete(turn.commands, commandID)
		if turn.deferredResult != nil {
			hasUnstarted := false
			for _, started := range turn.commands {
				if !started {
					hasUnstarted = true
					break
				}
			}
			if !hasUnstarted {
				settle = turn.deferredResult
				turn.deferredResult = nil
			}
		}
		s.mu.Unlock()
		if settle != nil {
			s.handleResultMessage(settle)
		}
		return claudeErr(domain.FailureClassTransportError, false, err)
	}
	s.emit(turn.scope.SteerCompleted(input.Message.MessageID))
	return nil
}

func (s *Session) InterruptTurn(ctx context.Context, _ provider.InterruptTurnInput) error {
	s.mu.Lock()
	client, turn, background := s.client, s.activeTurn, s.hasRunningTaskLocked()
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

	// Gate early Stop on provider turn-started signal so interrupt is not ignored before registration.
	interruptCtx, cancel := provider.WithDefaultTimeout(ctx, s.adapter.cfg.InterruptTimeout)
	defer cancel()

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
	interruptCtx, cancel := provider.WithDefaultTimeout(ctx, s.adapter.cfg.InterruptTimeout)
	defer cancel()
	if err := client.Interrupt(interruptCtx); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return provider.ErrInterruptTimeout
		}
		return err
	}
	return nil
}

func (s *Session) RespondToRuntimeRequest(_ context.Context, input provider.RespondToRequestInput) error {
	return s.requests.Respond(input, "Claude")
}

func (s *Session) RollbackThread(_ context.Context, _ provider.RollbackThreadInput) error {
	return provider.ErrRollbackUnsupported
}

func (s *Session) ForkThread(_ context.Context, input provider.ForkThreadInput) (domain.ProviderThread, error) {
	nativeID, err := provider.ValidateNativeThreadID(domain.DriverClaude, input.SourceProviderThread, "cannot fork Claude thread without a native session ID", false)
	if err != nil {
		return domain.ProviderThread{}, err
	}
	if input.ProviderTurnID != nil {
		return domain.ProviderThread{}, provider.ErrForkUnsupported
	}
	forked := provider.NewProviderThread(
		domain.DriverClaude,
		s.adapter.cfg.InstanceID,
		s.sessionID,
		input.TargetThreadID,
		nativeID,
		&domain.ProviderThreadForkOrigin{ProviderThreadID: input.SourceProviderThread.ID},
		map[string]any{pendingForkKey: true},
	)
	tracked := forked

	s.mu.Lock()
	s.nativeSessID, s.providerThread, s.tools = nativeID, &tracked, input.Tools
	s.mu.Unlock()
	return forked, nil
}

func awaitsFork(pt domain.ProviderThread, resumeID string) bool {
	pending, _ := pt.Metadata[pendingForkKey].(bool)
	return pending && pt.NativeThreadRef != nil && strings.TrimSpace(pt.NativeThreadRef.NativeID) == resumeID
}

func (s *Session) Close(_ context.Context) error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		client, cancel := s.client, s.clientCancel
		s.providerSess.Status = domain.ProviderSessionStopped
		s.providerSess.UpdatedAt = time.Now().UTC()
		s.mu.Unlock()

		s.emitter.Stop()
		s.coalescer.Close()
		s.requests.Cancel(domain.RuntimeRequestCancelled, nil)

		if cancel != nil {
			cancel()
		}
		if client != nil {
			_ = client.Close()
		}
		s.mu.Lock()
		removeToolConfig(s.toolConfig)
		s.mu.Unlock()

		s.settleMu.Lock()
		s.settleOnExit(nil, true)
		s.emitSessionExited(nil)
		s.settleMu.Unlock()
		s.emitter.Close()
	})
	return nil
}

func (s *Session) onCoalescedDelta(upd provider.TextDeltaUpdate) {
	s.mu.Lock()
	turn := s.turnsByID[domain.ProviderTurnID(upd.TurnID)]
	if turn == nil {
		s.mu.Unlock()
		return
	}
	itemID := domain.TurnItemID(upd.ItemID)
	reply := turn.reply(itemID)
	if upd.Kind != "thinking" {
		if text := cmp.Or(upd.Text, upd.Delta); text != "" {
			turn.finalText = text
		}
	}
	s.mu.Unlock()

	now := time.Now().UTC()
	if upd.Kind == "thinking" {
		status := domain.TurnItemStatusRunning
		if upd.Completed {
			status = domain.TurnItemStatusCompleted
		}
		turn.scope.EmitCoalescedReasoning(s.emitter, upd, itemID, nil, "", reply.ordinal, status, nil, now)
		return
	}
	turn.scope.EmitCoalescedAssistant(s.emitter, upd, reply.messageID, itemID, nil, "", reply.ordinal, turn.startedAt, nil, true, now)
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
	case frame.ControlRequest != nil:
		s.handleControlRequest(frame.ControlRequest)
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
	case frame.CompactBoundary:
		s.handleCompactBoundary()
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
	if s.providerThread != nil && (s.providerThread.NativeThreadRef == nil || s.providerThread.NativeThreadRef.NativeID != nativeID) {
		s.providerThread.NativeThreadRef = &domain.ProviderRef{
			Driver:   domain.DriverClaude,
			NativeID: nativeID,
			Strength: domain.NativeRefStrong,
		}
		metadata := maps.Clone(s.providerThread.Metadata)
		delete(metadata, pendingForkKey)
		s.providerThread.Metadata = metadata
		s.providerThread.UpdatedAt = time.Now().UTC()
		cp := *s.providerThread
		ptCopy = &cp
		if cp.AppThreadID != nil {
			threadID = *cp.AppThreadID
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
	s.initialized = true
	if init.Model != "" {
		s.model, s.providerSess.Model = init.Model, init.Model
	}
	if init.CWD != "" {
		s.cwd = provider.CanonicalizeCWD(init.CWD)
		s.providerSess.Cwd = s.cwd
	}
	s.providerSess.Status = domain.ProviderSessionRunning
	s.providerSess.UpdatedAt = time.Now().UTC()
	sessCopy, turn := s.providerSess, s.activeTurn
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
		turn.requestedAt = time.Now().UTC()
		var usageCopy *Usage
		if body.Message.Usage != nil {
			turn.currentUsage = *body.Message.Usage
			u := turn.currentUsage
			usageCopy = &u
		}
		s.mu.Unlock()
		if usageCopy != nil {
			s.emitTokenUsage(turn, *usageCopy, nil, nil)
		}

	case "content_block_start":
		if body.ContentBlock == nil {
			return
		}
		cb := body.ContentBlock
		s.mu.Lock()
		blk := &activeStreamBlock{blockType: cb.Type, toolUseID: cb.ID, toolName: cb.Name}
		switch cb.Type {
		case "text", "thinking":
			reply := turn.newReply(cb.Type)
			blk.itemID, blk.messageID = reply.id, reply.messageID
		case "tool_use":
			blk.itemID = domain.NewTurnItemID()
		}
		turn.streamBlocks[body.Index] = blk
		s.mu.Unlock()

		switch {
		case cb.Type == "text" && cb.Text != "":
			s.coalescer.Append(turn.providerTurnID.String(), blk.itemID.String(), "text", cb.Text)
		case cb.Type == "thinking" && cb.Thinking != "":
			s.coalescer.Append(turn.providerTurnID.String(), blk.itemID.String(), "thinking", cb.Thinking)
		case cb.Type == "tool_use" && cb.ID != "":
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
		case "text", "thinking":
			text := s.coalescer.Complete(turn.providerTurnID.String(), blk.itemID.String(), blk.blockType, "", false)
			s.mu.Lock()
			turn.markStreamed(blk.itemID, text)
			s.mu.Unlock()
		case "tool_use":
			if blk.toolUseID != "" && blk.inputBuf.Len() > 0 {
				s.ensureToolStarted(turn, blk.toolUseID, blk.toolName, json.RawMessage(blk.inputBuf.String()))
			}
		}

	case "message_delta":
		if body.Usage != nil {
			s.mu.Lock()
			turn.currentUsage = MergeStreamUsage(turn.currentUsage, *body.Usage)
			usageCopy := turn.currentUsage
			s.mu.Unlock()
			s.emitTokenUsage(turn, usageCopy, nil, nil)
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

	if msg.ParentToolUseID != nil {
		return
	}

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

	s.mu.Lock()
	var usageCopy *Usage
	if msg.Message.Usage != nil {
		turn.currentUsage = MergeStreamUsage(turn.currentUsage, *msg.Message.Usage)
		u := turn.currentUsage
		usageCopy = &u
	}
	turn.beginAPIMessage(msg.Message.ID)
	s.mu.Unlock()
	if usageCopy != nil {
		s.emitTokenUsage(turn, *usageCopy, nil, nil)
	}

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
	reply := turn.snapshotReply(kind)
	if reply.streamed && text != "" && kind != "thinking" {
		turn.finalText = text
	}
	s.mu.Unlock()
	if text == "" {
		return
	}
	if reply.streamed {
		if text == reply.streamedText {
			return
		}
		now := time.Now().UTC()
		upd := provider.TextDeltaUpdate{
			TurnID:    turn.providerTurnID.String(),
			ItemID:    reply.id.String(),
			Kind:      kind,
			Text:      text,
			Completed: true,
		}
		if kind == "thinking" {
			turn.scope.EmitCoalescedReasoning(s.emitter, upd, reply.id, nil, "", reply.ordinal, domain.TurnItemStatusCompleted, nil, now)
			return
		}
		turn.scope.EmitCoalescedAssistant(s.emitter, upd, reply.messageID, reply.id, nil, "", reply.ordinal, turn.startedAt, nil, true, now)
		return
	}
	s.coalescer.Complete(turn.providerTurnID.String(), reply.id.String(), kind, text, false)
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
	if ev == nil {
		return
	}
	info := ev.RateLimitInfo
	resetAt := ResetTimeFromEpochSeconds(info.ResetsAt)
	now := time.Now().UTC()

	s.mu.Lock()
	if info.Status == "rejected" && s.activeTurn != nil {
		s.activeTurn.usageLimited = true
		if resetAt != nil {
			s.activeTurn.rateLimitResetAt = resetAt
		}
	}
	if w, ok := claudeQuotaWindow(info, resetAt); ok {
		if s.rateLimitWindows == nil {
			s.rateLimitWindows = make(map[string]domain.QuotaWindow)
		}
		s.rateLimitWindows[w.Name] = w
	}
	windows := make([]domain.QuotaWindow, 0, len(s.rateLimitWindows))
	for _, w := range s.rateLimitWindows {
		windows = append(windows, w)
	}
	slices.SortFunc(windows, func(a, b domain.QuotaWindow) int {
		return strings.Compare(a.Name, b.Name)
	})
	threadID := s.threadID
	s.mu.Unlock()

	snap := domain.RateLimitSnapshot{
		ProviderInstanceID: s.InstanceID(),
		Driver:             domain.DriverClaude,
		LimitID:            info.RateLimitType,
		Status:             info.Status,
		OverageStatus:      info.OverageStatus,
		Windows:            windows,
		UpdatedAt:          now,
	}
	s.emit(provider.ProviderEvent{
		Type:              provider.EventRateLimitsUpdated,
		Driver:            domain.DriverClaude,
		ProviderSessionID: s.sessionID,
		ThreadID:          threadID,
		Timestamp:         now,
		RateLimitSnapshot: &snap,
	})
}

func claudeQuotaWindow(info RateLimitInfo, resetAt *time.Time) (domain.QuotaWindow, bool) {
	if info.Utilization == nil && resetAt == nil && strings.TrimSpace(info.RateLimitType) == "" {
		return domain.QuotaWindow{}, false
	}
	name := cmp.Or(strings.TrimSpace(info.RateLimitType), "primary")
	var usedPct float64
	if info.Utilization != nil {
		u := *info.Utilization
		if u <= 1.0 {
			usedPct = max(0.0, u*100.0)
		} else {
			usedPct = max(0.0, u)
		}
	} else if info.Status == "rejected" {
		usedPct = 100.0
	}
	return domain.QuotaWindow{
		Name:               name,
		UsedPercent:        usedPct,
		WindowDurationMins: claudeWindowDurationMins(name),
		ResetsAt:           resetAt,
	}, true
}

func claudeWindowDurationMins(rateLimitType string) *int {
	switch strings.ToLower(strings.TrimSpace(rateLimitType)) {
	case "five_hour", "5h":
		v := 5 * 60
		return &v
	case "seven_day", "seven_day_opus", "seven_day_sonnet", "7d":
		v := 7 * 24 * 60
		return &v
	default:
		return nil
	}
}

func (s *Session) handleResultMessage(res *ResultMessage) {
	s.mu.Lock()
	turn := s.activeTurn
	if turn == nil || !s.settlesLocked(turn, res) || !turn.settled.CompareAndSwap(false, true) {
		s.mu.Unlock()
		return
	}
	s.activeTurn, s.idleInit = nil, false
	usageLimited, rateLimitResetAt := turn.usageLimited, turn.rateLimitResetAt
	finalUsage := turn.currentUsage
	if finalUsage == (Usage{}) && res.Usage != nil {
		finalUsage = *res.Usage
	}
	var fallbackItemID domain.TurnItemID
	if turn.finalText == "" && !res.IsError && strings.TrimSpace(res.Result) != "" {
		fallbackItemID = turn.openReply("text").id
	}
	s.providerSess.Status = domain.ProviderSessionReady
	s.providerSess.UpdatedAt = time.Now().UTC()
	s.mu.Unlock()

	turn.markStarted()
	s.coalescer.FlushTurn(turn.providerTurnID.String())
	if fallbackItemID != "" {
		s.onCoalescedDelta(provider.TextDeltaUpdate{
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
	s.mu.Lock()
	currentModel := s.model
	s.mu.Unlock()
	maxTokens := contextWindowFromModelUsage(res.ModelUsage, currentModel)
	if finalUsage.TotalInputTokens() > 0 || finalUsage.OutputTokenCount() > 0 || costPtr != nil || maxTokens != nil {
		s.emitTokenUsage(turn, finalUsage, costPtr, maxTokens)
	}

	now := time.Now().UTC()
	failureInfo := ClassifyResultFailure(res, now, rateLimitResetAt, usageLimited)

	termStatus, turnStatus, toolStatus := domain.RunStatusCompleted, domain.ProviderTurnCompleted, domain.TurnItemStatusCompleted
	var domFailure *domain.ProviderFailure
	interrupted := turn.interruptReq.Load() && (failureInfo == nil ||
		strings.HasPrefix(res.TerminalReason, "aborted") ||
		res.Subtype == "error_during_execution" && strings.Contains(strings.ToLower(res.Result+strings.Join(res.Errors, " ")), "interrupt"))

	if interrupted {
		termStatus, turnStatus, toolStatus = domain.RunStatusInterrupted, domain.ProviderTurnInterrupted, domain.TurnItemStatusInterrupted
	} else if failureInfo != nil {
		termStatus, turnStatus, toolStatus = domain.RunStatusFailed, domain.ProviderTurnFailed, domain.TurnItemStatusFailed
		retryable := failureInfo.Retryable
		domFailure = &domain.ProviderFailure{
			Class:     domain.ProviderFailureClass(failureInfo.Class),
			Message:   failureInfo.Message,
			Code:      failureInfo.Code,
			Retryable: &retryable,
			ResetAt:   failureInfo.ResetAt,
		}
	}

	s.settleOpenTools(turn, toolStatus)
	s.noticeShells(turn)
	s.requests.Cancel(domain.RuntimeRequestCancelled, func(turnID domain.ProviderTurnID, agentID string) bool {
		_, asking := s.askingAgentLocked(agentID)
		return asking == nil
	})

	finished := turn.providerTurn(turnStatus, "", &now)
	s.emit(turn.scope.TerminalEvent(finished, termStatus, provider.ThreadDispositionReusable, domFailure))
}

func (s *Session) handleControlRequest(req *ControlRequestMessage) {
	if req == nil {
		return
	}
	s.mu.Lock()
	client := s.client
	s.mu.Unlock()
	if client == nil {
		return
	}
	if req.Request.Subtype != "can_use_tool" {
		go client.RespondControlError(req.RequestID, fmt.Sprintf("unsupported control_request subtype: %s", req.Request.Subtype))
		return
	}

	s.mu.Lock()
	turn := s.activeTurn
	agentTurn, asking := s.askingAgentLocked(req.Request.AgentID)
	s.mu.Unlock()
	if asking != nil {
		turn = agentTurn
	}
	if turn == nil || asking == nil && turn.settled.Load() {
		go client.RespondControlSuccess(req.RequestID, PermissionResult{
			Behavior:  "deny",
			Message:   "No active turn for tool approval request.",
			ToolUseID: req.Request.ToolUseID,
		})
		return
	}
	turn.markStarted()

	toolName := req.Request.ToolName
	toolUseID := cmp.Or(req.Request.ToolUseID, req.RequestID)

	if toolName == "ExitPlanMode" {
		if md := ExtractProposedPlanMarkdown(req.Request.Input); md != "" {
			s.emitProposedPlan(turn, md)
		}
		go client.RespondControlSuccess(req.RequestID, PermissionResult{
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
		s.handleAskUserQuestion(client, turn, req, asking)
		return
	}
	if toolName == "Read" && s.readsAttachment(req.Request.Input) {
		go client.RespondControlSuccess(req.RequestID, PermissionResult{
			Behavior:     "allow",
			UpdatedInput: req.Request.Input,
			ToolUseID:    req.Request.ToolUseID,
		})
		return
	}
	s.handleToolApproval(client, turn, req, toolUseID, asking)
}

func (s *Session) openRequest(turn *activeTurnState, asking *provider.RequestAgent, spec provider.RequestSpec) *provider.PendingRequest {
	return s.requests.Open(turn.scope, turn.nextOrdinal(), asking, spec, func(agentID string) bool {
		if s.closed {
			return false
		}
		if !turn.settled.Load() {
			return true
		}
		_, agent := s.askingAgentLocked(agentID)
		return agent != nil
	})
}

func (s *Session) handleAskUserQuestion(client *Client, turn *activeTurnState, req *ControlRequestMessage, asking *provider.RequestAgent) {
	var parsed AskUserQuestionInput
	_ = json.Unmarshal(req.Request.Input, &parsed)

	questions := make([]domain.UserInputQuestion, 0, len(parsed.Questions))
	for i, q := range parsed.Questions {
		opts := make([]domain.UserInputQuestionOption, 0, len(q.Options))
		for _, opt := range q.Options {
			opts = append(opts, domain.UserInputQuestionOption{Label: opt.Label, Description: opt.Description, Value: opt.Label})
		}
		questions = append(questions, domain.UserInputQuestion{
			ID:                cmp.Or(q.Question, fmt.Sprintf("q_%d", i)),
			Header:            q.Header,
			Question:          q.Question,
			Options:           opts,
			MultiSelect:       q.MultiSelect,
			AllowCustomAnswer: true,
			Required:          true,
		})
	}

	pending := s.openRequest(turn, asking, provider.RequestSpec{NativeID: req.RequestID, Kind: domain.RequestKindUserInput, Questions: questions})
	if pending != nil {
		go s.answerQuestion(client, req, pending, parsed, questions)
	}
}

func (s *Session) answerQuestion(client *Client, req *ControlRequestMessage, pending *provider.PendingRequest, parsed AskUserQuestionInput, questions []domain.UserInputQuestion) {
	resp, err := pending.Wait(context.Background())
	if err != nil {
		_ = client.RespondControlSuccess(req.RequestID, PermissionResult{
			Behavior:  "deny",
			Message:   "User cancelled tool execution.",
			ToolUseID: req.Request.ToolUseID,
		})
		return
	}

	if resp.Status == domain.RuntimeRequestCancelled {
		_ = client.RespondControlSuccess(req.RequestID, PermissionResult{
			Behavior:  "deny",
			Message:   "User declined to answer the question.",
			ToolUseID: req.Request.ToolUseID,
		})
		return
	}

	if len(resp.Attachments) > 0 {
		s.allowReadingOf(resp.Attachments)
	}

	answersMap := make(map[string]string, max(len(resp.Answers), len(questions)))
	seen := make(map[string]struct{}, len(questions))
	addAnswer := func(k string) {
		if _, ok := seen[k]; ok {
			return
		}
		seen[k] = struct{}{}
		text := strings.Join(provider.AnswerStrings(resp.Answers[k]), ", ")
		notes := provider.QuestionAttachmentNotes(resp.Attachments, resp.AnswerAttachments, k, len(questions))
		switch {
		case text != "" && len(notes) > 0:
			answersMap[k] = text + "\n" + strings.Join(notes, "\n")
		case len(notes) > 0:
			answersMap[k] = strings.Join(notes, "\n")
		case text != "":
			answersMap[k] = text
		default:
			if _, hasAnswer := resp.Answers[k]; hasAnswer {
				answersMap[k] = ""
			}
		}
	}
	for _, q := range questions {
		addAnswer(q.ID)
	}
	for k := range resp.Answers {
		addAnswer(k)
	}
	for k := range resp.AnswerAttachments {
		addAnswer(k)
	}
	updatedRaw, _ := json.Marshal(map[string]any{"questions": parsed.Questions, "answers": answersMap})

	_ = client.RespondControlSuccess(req.RequestID, PermissionResult{
		Behavior:     "allow",
		UpdatedInput: updatedRaw,
		ToolUseID:    req.Request.ToolUseID,
	})
}

func (s *Session) handleToolApproval(client *Client, turn *activeTurnState, req *ControlRequestMessage, toolUseID string, asking *provider.RequestAgent) {
	kind := requestKindForClaudeTool(req.Request.ToolName)
	prompt := SummarizeToolRequest(req.Request.ToolName, req.Request.Input)
	if req.Request.Title != "" && prompt == fmt.Sprintf("Run tool %s", req.Request.ToolName) {
		prompt = req.Request.Title
	}
	reason := cmp.Or(strings.TrimSpace(req.Request.DecisionReason), strings.TrimSpace(req.Request.Description))

	options := []domain.ApprovalOption{
		{Decision: domain.ApprovalAccept, Label: "Allow once"},
		{Decision: domain.ApprovalAcceptForSession, Label: "Allow for session"},
		{Decision: domain.ApprovalAcceptAlways, Label: "Always allow"},
		{Decision: domain.ApprovalDecline, Label: "Deny"},
	}

	pending := s.openRequest(turn, asking, provider.RequestSpec{
		NativeID: req.RequestID, ToolItemID: s.toolItemID(turn, toolUseID), ToolName: req.Request.ToolName,
		Kind: kind, Prompt: prompt, Reason: reason, Options: options, SupportsFeedback: true,
	})
	if pending != nil {
		go answerApproval(client, req, pending)
	}
}

func answerApproval(client *Client, req *ControlRequestMessage, pending *provider.PendingRequest) {
	resp, err := pending.Wait(context.Background())
	if err != nil {
		_ = client.RespondControlSuccess(req.RequestID, PermissionResult{
			Behavior:  "deny",
			Message:   "Request cancelled.",
			ToolUseID: req.Request.ToolUseID,
		})
		return
	}

	decision := *resp.Decision
	if provider.IsAcceptedDecision(decision) {
		_ = client.RespondControlSuccess(req.RequestID, PermissionResult{
			Behavior:           "allow",
			UpdatedInput:       req.Request.Input,
			ToolUseID:          req.Request.ToolUseID,
			UpdatedPermissions: grantedPermissions(req.Request.ToolName, req.Request.PermissionSuggestions, decision),
		})
		return
	}

	_ = client.RespondControlSuccess(req.RequestID, PermissionResult{
		Behavior:  "deny",
		Message:   cmp.Or(strings.TrimSpace(resp.Feedback), "User declined tool execution."),
		Interrupt: decision == domain.ApprovalCancel,
		ToolUseID: req.Request.ToolUseID,
	})
}

func (s *Session) emitProposedPlan(turn *activeTurnState, markdown string) {
	now := time.Now().UTC()
	planID := domain.NewPlanID()
	nodeID := domain.NewNodeID()
	runID := turn.input.RunID

	evPlan := turn.scope.Event(provider.EventPlanUpdated)
	evPlan.Plan = &domain.PlanArtifact{
		ID:       planID,
		ThreadID: turn.input.ThreadID,
		RunID:    &runID,
		NodeID:   nodeID,
		Kind:     domain.PlanKindProposedPlan,
		Status:   domain.PlanStatusActive,
		Markdown: markdown,
	}
	s.emit(evPlan)

	ti := turn.scope.TurnItem(domain.NewTurnItemID(), domain.TurnItemProposedPlan, &nodeID, turn.nextOrdinal(), domain.TurnItemStatusCompleted, now)
	ti.PlanID = &planID
	ti.Markdown = markdown
	ti.StartedAt = &now
	ti.CompletedAt = &now
	evItem := turn.scope.Event(provider.EventTurnItemUpdated)
	evItem.TurnItem = &ti
	s.emit(evItem)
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
	if len(rawInput) > 0 && json.Unmarshal(rawInput, &decodedInput) == nil {
		inputMap, _ = decodedInput.(map[string]any)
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
	if edits := claudeEdits(toolName, inputMap); edits != nil {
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
	state.settled, state.output = true, output
	if patch != "" && state.itemType == domain.TurnItemFileChange {
		state.patch, state.edits = patch, nil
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
	nodeID := state.nodeID
	startedAt := state.startedAt
	ti := turn.scope.TurnItem(state.itemID, state.itemType, &nodeID, state.ordinal, status, time.Now().UTC())
	ti.NativeItemRef = turn.scope.StrongRef(state.nativeID)
	ti.ToolName = state.toolName
	ti.Command = state.command
	ti.FileName = state.fileName
	ti.Pattern = state.pattern
	ti.Input = state.input
	ti.Output = state.output
	ti.Edits = state.edits
	ti.DiffStr = state.patch
	ti.StartedAt = &startedAt
	ti.CompletedAt = completedAt
	ev := turn.scope.Event(provider.EventTurnItemUpdated)
	ev.TurnItem = &ti
	return ev
}

func contextWindowFromModelUsage(usage map[string]ModelUsageEntry, currentModel string) *int {
	if len(usage) == 0 {
		return nil
	}
	if currentModel != "" {
		if entry, ok := usage[currentModel]; ok && entry.ContextWindow > 0 {
			v := int(entry.ContextWindow)
			return &v
		}
	}
	var best int64
	for _, entry := range usage {
		if entry.ContextWindow > best {
			best = entry.ContextWindow
		}
	}
	if best <= 0 {
		return nil
	}
	v := int(best)
	return &v
}

func (s *Session) emitTokenUsage(turn *activeTurnState, usage Usage, costUSD *float64, maxTokens *int) {
	inTok, cachedTok, outTok := int(usage.TotalInputTokens()), int(usage.CachedInputTokens()), int(usage.OutputTokenCount())
	s.mu.Lock()
	requestedAt := turn.requestedAt
	s.mu.Unlock()
	ev := turn.scope.Event(provider.EventTokenUsageUpdated)
	ev.TokenUsage = &domain.TokenUsage{
		UsedTokens:           inTok + outTok,
		MaxTokens:            maxTokens,
		InputTokens:          inTok,
		CachedInputTokens:    cachedTok,
		OutputTokens:         outTok,
		TotalCostUSD:         costUSD,
		PromptCacheExpiresAt: promptCacheExpiry(requestedAt, usage.PromptCacheTTL()),
		UpdatedAt:            time.Now().UTC(),
	}
	s.emit(ev)
}

func promptCacheExpiry(requestedAt time.Time, ttl time.Duration) *time.Time {
	if requestedAt.IsZero() || ttl == 0 {
		return nil
	}
	return new(requestedAt.Add(ttl))
}

func (s *Session) handleCompactBoundary() {
	s.mu.Lock()
	turn := s.activeTurn
	s.mu.Unlock()
	if turn == nil || turn.settled.Load() {
		return
	}
	now := time.Now().UTC()
	item := turn.scope.TurnItem(domain.NewTurnItemID(), domain.TurnItemCompaction, nil, turn.nextOrdinal(), domain.TurnItemStatusCompleted, now)
	item.Text = "Context compacted"
	item.CreatedBy = domain.ActorSystem
	item.CompletedAt = &now
	ev := turn.scope.Event(provider.EventTurnItemUpdated)
	ev.TurnItem = &item
	s.emit(ev)
}

func (s *Session) handleProcessExit(exitErr error) {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	s.settleMu.Lock()
	s.settleOnExit(exitErr, closed)
	s.emitSessionExited(exitErr)
	s.settleMu.Unlock()
	if !closed {
		s.emitter.Close()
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

	s.requests.Cancel(domain.RuntimeRequestExpired, nil)
	if turn == nil {
		return
	}

	turn.markStarted()
	s.coalescer.FlushTurn(turn.providerTurnID.String())
	s.mu.Lock()
	delete(s.turnsByID, turn.providerTurnID)
	s.mu.Unlock()

	now := time.Now().UTC()
	termStatus, turnStatus, toolStatus, failure := provider.ExitTurnOutcome(
		intentionalClose || turn.interruptReq.Load(),
		exitErr,
		"Claude CLI process exited unexpectedly before completing the turn.",
	)

	s.settleOpenTools(turn, toolStatus)

	finished := turn.providerTurn(turnStatus, "", &now)
	s.emit(turn.scope.TerminalEvent(finished, termStatus, provider.ThreadDispositionBroken, failure))
}

func (s *Session) emitSessionExited(exitErr error) {
	if s.exitNotified.CompareAndSwap(false, true) {
		s.emit(provider.ProcessExitedEvent(s.threadID, exitErr))
	}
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

func claudeEdits(toolName string, inputMap map[string]any) []domain.TextEdit {
	filePath, _ := inputMap["file_path"].(string)
	if filePath == "" {
		return nil
	}
	switch toolName {
	case "Edit":
		oldStr, _ := inputMap["old_string"].(string)
		newStr, _ := inputMap["new_string"].(string)
		return []domain.TextEdit{{Path: filePath, Old: oldStr, New: newStr}}
	case "MultiEdit":
		rawEdits, _ := inputMap["edits"].([]any)
		edits := make([]domain.TextEdit, 0, len(rawEdits))
		for _, raw := range rawEdits {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			oldStr, _ := m["old_string"].(string)
			newStr, _ := m["new_string"].(string)
			edits = append(edits, domain.TextEdit{Path: filePath, Old: oldStr, New: newStr})
		}
		return edits
	case "Write":
		content, _ := inputMap["content"].(string)
		return []domain.TextEdit{{Path: filePath, New: content}}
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
