package codex

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/transcript"
)

type Config struct {
	InstanceID        domain.ProviderInstanceID
	DisplayName       string
	Binary            string
	Args              []string
	ExtraArgs         []string
	Env               []string
	RevealSecret      provider.SecretRevealer
	EnvResolver       func(context.Context) ([]string, error)
	SessionStoreKey   string
	DefaultModel      string
	Models            []string
	RequirementsPaths []string
	MaxRuntimeMode    domain.RuntimeMode
	FlushInterval     time.Duration
	InterruptTimeout  time.Duration
}

type Adapter struct {
	cfg      Config
	reqCache requirementsCache
}

func NewAdapter(cfg Config) *Adapter {
	cfg.InstanceID = cmp.Or(cfg.InstanceID, domain.DefaultInstanceIDForDriver(domain.DriverCodex))
	cfg.DisplayName = cmp.Or(cfg.DisplayName, "Codex")
	cfg.Binary = cmp.Or(cfg.Binary, "codex")
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = 50 * time.Millisecond
	}
	if cfg.InterruptTimeout <= 0 {
		cfg.InterruptTimeout = 10 * time.Second
	}
	return &Adapter{cfg: cfg}
}

var (
	_ provider.ProviderAdapter               = (*Adapter)(nil)
	_ provider.NativeSessionLister           = (*Adapter)(nil)
	_ provider.NativeSessionTranscriptReader = (*Adapter)(nil)
)

func (a *Adapter) InstanceID() domain.ProviderInstanceID { return a.cfg.InstanceID }
func (a *Adapter) Driver() domain.ProviderDriverKind     { return domain.DriverCodex }
func (a *Adapter) DisplayName() string                   { return a.cfg.DisplayName }
func (a *Adapter) NativeSessionStoreKey() string         { return a.cfg.SessionStoreKey }

func (a *Adapter) transcriptRoot() string {
	if envHome := provider.ExpandPath(provider.LookupEnvSlice(a.cfg.Env, "CODEX_HOME")); envHome != "" {
		return filepath.Join(envHome, "sessions")
	}
	if key := strings.TrimSpace(a.cfg.SessionStoreKey); key != "" {
		return key
	}
	return filepath.Join(provider.DefaultCodexHome(), "sessions")
}

func (a *Adapter) ListNativeSessions(ctx context.Context, cwd string) ([]provider.NativeSessionInfo, error) {
	sessions, err := transcript.Scan(ctx, domain.DriverCodex, a.transcriptRoot(), cwd, transcript.DefaultBudget())
	if err != nil {
		return nil, err
	}
	for i := range sessions {
		sessions[i].ProviderInstanceID = a.cfg.InstanceID
	}
	return sessions, nil
}

func (a *Adapter) ReadNativeSessionTranscript(ctx context.Context, sessionID string) (provider.NativeSessionTranscript, error) {
	return transcript.ReadTranscript(ctx, domain.DriverCodex, a.transcriptRoot(), sessionID, transcript.DefaultBudget())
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
			SupportsMultipleProviderThreadsPerSession: true,
			SupportsModelSwitchInSession:              true,
			SupportsProviderSwitchingViaHandoff:       true,
			SupportsRuntimeModeSwitchInSession:        true,
		},
		Threads: domain.ThreadCapabilities{
			CanCreateEmptyThread:      true,
			CanReadThreadSnapshot:     true,
			CanRollbackThread:         true,
			CanForkThread:             true,
			CanForkFromTurn:           true,
			CanForkWhileSourceRunning: true,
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
			ExposesToolItemIDs: true,
			EmitsToolStarted:   true,
			EmitsToolCompleted: true,
			EmitsToolOutput:    true,
			SupportsMCPTools:   true,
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
			Enforcement:           domain.RuntimePolicyNative,
			SupportedRuntimeModes: a.supportedRuntimeModes(),
			SupportedInteractionModes: []domain.InteractionMode{
				domain.InteractionModeDefault,
				domain.InteractionModePlan,
			},
		},
	}
}

func isDigitsOnly(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isSemverIdentChar(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || b == '-'
}

func isValidSemverIdent(s string, rejectNumericLeadingZero bool) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isSemverIdentChar(s[i]) {
			return false
		}
	}
	if rejectNumericLeadingZero && isDigitsOnly(s) && len(s) > 1 && s[0] == '0' {
		return false
	}
	return true
}

func isStrictSemverToken(token string) bool {
	tok := strings.TrimPrefix(strings.TrimSpace(token), "v")
	if tok == "" {
		return false
	}
	coreAndPre := tok
	if beforeBuild, build, hasBuild := strings.Cut(tok, "+"); hasBuild {
		if build == "" || strings.Contains(build, "+") {
			return false
		}
		for _, ident := range strings.Split(build, ".") {
			if !isValidSemverIdent(ident, false) {
				return false
			}
		}
		coreAndPre = beforeBuild
	}
	core := coreAndPre
	if beforePre, pre, hasPre := strings.Cut(coreAndPre, "-"); hasPre {
		if pre == "" {
			return false
		}
		for _, ident := range strings.Split(pre, ".") {
			if !isValidSemverIdent(ident, true) {
				return false
			}
		}
		core = beforePre
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return false
	}
	for _, part := range parts {
		if !isDigitsOnly(part) || (len(part) > 1 && part[0] == '0') {
			return false
		}
	}
	return true
}

func hasValidCodexSemver(version string) bool {
	for _, field := range strings.Fields(version) {
		cleaned := strings.Trim(field, "(),;[]")
		if isStrictSemverToken(cleaned) {
			return true
		}
	}
	return false
}

func (a *Adapter) Probe(ctx context.Context) provider.ProbeResult {
	res := provider.ProbeCLI(ctx, provider.ProbeCLISpec{
		InstanceID:   a.cfg.InstanceID,
		Driver:       domain.DriverCodex,
		DisplayName:  a.cfg.DisplayName,
		CLIName:      "Codex",
		Binary:       a.cfg.Binary,
		ExtraArgs:    a.cfg.ExtraArgs,
		Env:          a.cfg.Env,
		DefaultModel: a.cfg.DefaultModel,
		Models:       a.cfg.Models,
		Curated:      CuratedModels(),
		Capabilities: a.Capabilities(),
	})
	if !res.Available {
		return res
	}
	if !hasValidCodexSemver(res.Version) {
		res.Available = false
		res.Detail = "Codex CLI version output is unrecognized"
		res.Error = fmt.Sprintf("unrecognized codex --version output: %q", res.Version)
		return res
	}
	helpArgs := append(buildAppServerArgs(a.cfg.Args, a.cfg.ExtraArgs), "--help")
	if _, err := provider.ProbeCommandExact(ctx, res.ExecutablePath, helpArgs, a.cfg.Env); err != nil {
		res.Available = false
		res.Detail = "Codex CLI found but app-server interface is unavailable"
		res.Error = err.Error()
		return res
	}
	return res
}

func (a *Adapter) OpenSession(ctx context.Context, input provider.OpenSessionInput) (provider.SessionHandle, error) {
	sessionID := cmp.Or(input.ProviderSessionID, domain.NewProviderSessionID())
	cwd := provider.CanonicalizeCWD(input.RuntimePolicy.Cwd)
	model := provider.NormalizeModelSlug(input.ModelSelection.Model)
	now := time.Now().UTC()

	sess := &Session{
		adapter:           a,
		sessionID:         sessionID,
		threadID:          input.ThreadID,
		cwd:               cwd,
		runtimePolicy:     input.RuntimePolicy,
		emitter:           provider.NewEventEmitter(domain.DriverCodex, sessionID, 256),
		activeByNative:    make(map[string]*activeTurnState),
		activeByAppID:     make(map[domain.ProviderTurnID]*activeTurnState),
		pendingByThread:   make(map[string]*activeTurnState),
		settledNative:     make(map[string]struct{}),
		earlyCompletions:  make(map[string]TurnCompletedNotification),
		ownThreads:        make(map[string]struct{}),
		toolThreads:       make(map[string]*provider.ToolServer),
		threadModel:       make(map[string]string),
		threadServiceTier: make(map[string]string),
		threadEffort:      make(map[string]string),
		agents:            make(map[string]*nativeAgent),
		providerSess:      provider.NewProviderSession(sessionID, domain.DriverCodex, a.cfg.InstanceID, domain.ProviderSessionStarting, cwd, model, a.Capabilities(), now),
	}
	sess.requests = provider.NewRuntimeRequests(&sess.mu, sess.emitter)
	sess.coalescer = provider.NewTextDeltaCoalescer(a.cfg.FlushInterval, sess.onCoalescedDelta)

	resolvedEnv, err := a.resolvedEnv(ctx)
	if err != nil {
		sess.coalescer.Close()
		sess.emitter.Close()
		return nil, &provider.AdapterError{
			Driver:  domain.DriverCodex,
			Class:   domain.FailureClassProviderError,
			Message: err.Error(),
			Err:     err,
		}
	}

	clientCtx, cancel := context.WithCancel(context.Background())
	client, err := StartClient(clientCtx, LaunchOptions{
		Binary:    a.cfg.Binary,
		Args:      a.cfg.Args,
		ExtraArgs: a.cfg.ExtraArgs,
		CWD:       cwd,
		Env:       provider.WithLocalNoProxyExact(provider.MergeSessionEnv(resolvedEnv, input.Env)),
		ExactEnv:  true,
	}, sess.handleProcessExit)
	if err != nil {
		cancel()
		sess.coalescer.Close()
		sess.emitter.Close()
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

	if _, err := client.Initialize(ctx); err != nil {
		_ = sess.Close(context.Background())
		return nil, &provider.AdapterError{
			Driver:  domain.DriverCodex,
			Class:   domain.FailureClassTransportError,
			Message: fmt.Sprintf("codex initialize handshake failed: %v", err),
			Err:     err,
		}
	}

	sess.mu.Lock()
	sess.providerSess.Status = domain.ProviderSessionReady
	sess.providerSess.UpdatedAt = time.Now().UTC()
	sess.mu.Unlock()
	return sess, nil
}

func CodexPolicyParams(policy provider.RuntimePolicy) (approvalPolicy, sandbox, approvalsReviewer string) {
	approvalPolicy, sandbox, approvalsReviewer = "untrusted", "read-only", "user"
	switch policy.RuntimeMode {
	case domain.RuntimeModeAutoAcceptEdits:
		approvalPolicy, sandbox = "on-request", "workspace-write"
	case domain.RuntimeModeAuto:
		approvalPolicy, sandbox, approvalsReviewer = "on-request", "workspace-write", "auto_review"
	case domain.RuntimeModeFullAccess:
		approvalPolicy, sandbox = "never", "danger-full-access"
	}
	if policy.ApprovalPolicy == domain.ApprovalPolicyOnFailure {
		approvalPolicy = "on-request"
	} else if policy.ApprovalPolicy != "" {
		approvalPolicy = string(policy.ApprovalPolicy)
	}
	if policy.SandboxPolicy != "" {
		sandbox = string(policy.SandboxPolicy)
	}
	return approvalPolicy, sandbox, approvalsReviewer
}

func codexOptionsFromSelection(opts map[string]any) (effort, serviceTier, summary string, explicitFastOff bool) {
	summary = "auto"
	if len(opts) == 0 {
		return "", "", summary, false
	}
	for _, key := range []string{"effort", "reasoningEffort"} {
		if v, ok := opts[key].(string); ok && strings.TrimSpace(v) != "" {
			effort = strings.TrimSpace(v)
			break
		}
	}
	if v, ok := opts["serviceTier"].(string); ok && strings.TrimSpace(v) != "" {
		serviceTier = strings.TrimSpace(v)
	} else if fast, ok := opts["fastMode"].(bool); ok {
		if fast {
			serviceTier = "priority"
		} else {
			explicitFastOff = true
		}
	}
	if v, ok := opts["summary"].(string); ok && strings.TrimSpace(v) != "" {
		summary = strings.TrimSpace(v)
	}
	return effort, serviceTier, summary, explicitFastOff
}

func turnSandbox(policy provider.RuntimePolicy, approval, threadSandbox string, allowWorkspaceWrite bool) string {
	if approval == "untrusted" && policy.SandboxPolicy == "" && policy.InteractionMode != domain.InteractionModePlan && allowWorkspaceWrite {
		return "workspace-write"
	}
	return threadSandbox
}

func codexSandboxPolicyObject(sandbox, cwd string, additionalDirs []string) map[string]any {
	switch sandbox {
	case "read-only":
		return map[string]any{"type": "readOnly"}
	case "danger-full-access":
		return map[string]any{"type": "dangerFullAccess"}
	default:
		if len(additionalDirs) == 0 {
			return map[string]any{"type": "workspaceWrite"}
		}
		roots := make([]string, 0, len(additionalDirs)+1)
		seen := make(map[string]struct{}, len(additionalDirs)+1)
		addRoot := func(dir string) {
			trimmed := strings.TrimSpace(dir)
			if trimmed == "" {
				return
			}
			if _, exists := seen[trimmed]; exists {
				return
			}
			seen[trimmed] = struct{}{}
			roots = append(roots, trimmed)
		}
		addRoot(cwd)
		for _, dir := range additionalDirs {
			addRoot(dir)
		}
		if len(roots) == 0 {
			return map[string]any{"type": "workspaceWrite"}
		}
		return map[string]any{
			"type":          "workspaceWrite",
			"writableRoots": roots,
		}
	}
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
	scope           provider.TurnScope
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
	fileChanges     map[string][]FileUpdateChange
	latestError     *TurnErrorPayload
}

func (t *activeTurnState) signalStarted() {
	t.turnStartedOnce.Do(func() { close(t.turnStartedCh) })
}

func (t *activeTurnState) nextOrdinal() int {
	return int(t.itemSeq.Add(1))
}

type Session struct {
	adapter       *Adapter
	sessionID     domain.ProviderSessionID
	threadID      domain.ThreadID
	cwd           string
	runtimePolicy provider.RuntimePolicy

	client       *Client
	clientCancel context.CancelFunc

	mu                sync.Mutex
	providerSess      domain.ProviderSession
	activeByNative    map[string]*activeTurnState
	activeByAppID     map[domain.ProviderTurnID]*activeTurnState
	pendingByThread   map[string]*activeTurnState
	settledNative     map[string]struct{}
	settledOrder      []string
	earlyCompletions  map[string]TurnCompletedNotification
	earlyCompOrder    []string
	ownThreads        map[string]struct{}
	toolThreads       map[string]*provider.ToolServer
	threadModel       map[string]string
	threadServiceTier map[string]string
	threadEffort      map[string]string
	agents            map[string]*nativeAgent
	requests          *provider.RuntimeRequests
	rateLimitSnap     *RateLimitSnapshot
	closed            bool
	closeReason       error

	coalescer    *provider.TextDeltaCoalescer
	emitter      *provider.EventEmitter
	settleMu     sync.Mutex
	closeOnce    sync.Once
	exitNotified atomic.Bool
}

var _ provider.SessionHandle = (*Session)(nil)

func (s *Session) SessionID() domain.ProviderSessionID   { return s.sessionID }
func (s *Session) InstanceID() domain.ProviderInstanceID { return s.adapter.cfg.InstanceID }
func (s *Session) Driver() domain.ProviderDriverKind     { return domain.DriverCodex }
func (s *Session) Events() <-chan provider.ProviderEvent { return s.emitter.Channel() }
func (s *Session) emit(ev provider.ProviderEvent)        { s.emitter.Emit(ev) }

func (s *Session) ProviderSession() domain.ProviderSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.providerSess
}

func (s *Session) newProviderThread(appThreadID domain.ThreadID, nativeID string, fork *domain.ProviderThreadForkOrigin) domain.ProviderThread {
	return provider.NewProviderThread(domain.DriverCodex, s.adapter.cfg.InstanceID, s.sessionID, appThreadID, nativeID, fork, nil)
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

func (s *Session) rememberThreadState(nativeThreadID string, res ThreadStartResult, fallbackServiceTier string) {
	tid := cmp.Or(res.Thread.ID, nativeThreadID)
	resModel := cmp.Or(provider.NormalizeModelSlug(res.Thread.Model), provider.NormalizeModelSlug(res.Model))
	serviceTier := cmp.Or(strings.TrimSpace(res.ServiceTier), strings.TrimSpace(fallbackServiceTier))
	effort := strings.TrimSpace(res.ReasoningEffort)

	s.mu.Lock()
	if resModel != "" && s.providerSess.Model == "" {
		s.providerSess.Model = resModel
	}
	if tid != "" {
		if resModel != "" {
			s.threadModel[tid] = resModel
		}
		if serviceTier != "" {
			s.threadServiceTier[tid] = serviceTier
		}
		if effort != "" {
			s.threadEffort[tid] = effort
		}
	}
	s.mu.Unlock()
}

func (s *Session) EnsureThread(ctx context.Context, input provider.EnsureThreadInput) (domain.ProviderThread, error) {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return domain.ProviderThread{}, provider.ErrSessionStopped
	}

	cwd := cmp.Or(provider.CanonicalizeCWD(input.RuntimePolicy.Cwd), s.cwd)
	model := provider.NormalizeModelSlug(input.ModelSelection.Model)
	approval, sandbox, reviewer := CodexPolicyParams(input.RuntimePolicy)
	_, serviceTier, _, _ := codexOptionsFromSelection(input.ModelSelection.Options)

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
	s.rememberThreadState(res.Thread.ID, res, serviceTier)
	return s.newProviderThread(input.ThreadID, res.Thread.ID, nil), nil
}

func (s *Session) ResumeThread(ctx context.Context, input provider.ResumeThreadInput) (domain.ProviderThread, error) {
	nativeID, err := provider.ValidateNativeThreadID(domain.DriverCodex, input.ProviderThread, "cannot resume Codex thread without nativeThreadRef", false)
	if err != nil {
		return domain.ProviderThread{}, err
	}
	params := ThreadResumeParams{ThreadID: nativeID, ExcludeTurns: new(true), Config: toolConfig(input.Tools)}
	if input.ModelSelection != nil {
		params.Model = provider.NormalizeModelSlug(input.ModelSelection.Model)
		_, params.ServiceTier, _, _ = codexOptionsFromSelection(input.ModelSelection.Options)
	}
	if input.RuntimePolicy != nil {
		params.CWD = provider.CanonicalizeCWD(input.RuntimePolicy.Cwd)
		params.ApprovalPolicy, params.Sandbox, params.ApprovalsReviewer = CodexPolicyParams(*input.RuntimePolicy)
	}

	var res ThreadResumeResult
	if err := s.client.Request(ctx, "thread/resume", params, &res); err != nil {
		return domain.ProviderThread{}, wrapRPCError(err)
	}
	s.rememberToolThread(nativeID, input.Tools)
	s.rememberThreadState(nativeID, res, params.ServiceTier)

	pt := input.ProviderThread
	pt.ProviderInstanceID = s.adapter.cfg.InstanceID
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
	nativeThreadID, err := provider.ValidateNativeThreadID(domain.DriverCodex, input.ProviderThread, "Codex providerThread missing nativeThreadRef", true)
	if err != nil {
		return err
	}

	now := time.Now().UTC()
	turnID := domain.NewProviderTurnID()
	turn := &activeTurnState{
		input:          input,
		scope:          provider.NewTurnScope(domain.DriverCodex, input, turnID, now),
		providerTurnID: turnID,
		nativeThreadID: nativeThreadID,
		startedAt:      now,
		turnStartedCh:  make(chan struct{}),
		itemsByNative:  make(map[string]*activeItemState),
		fileChanges:    make(map[string][]FileUpdateChange),
	}

	model := provider.NormalizeModelSlug(input.ModelSelection.Model)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return provider.ErrSessionStopped
	}
	if s.pendingByThread[nativeThreadID] != nil {
		s.mu.Unlock()
		return &provider.AdapterError{
			Driver:              domain.DriverCodex,
			Class:               domain.FailureClassProviderError,
			Message:             "Codex has not confirmed whether the previous turn on this thread started, try again shortly",
			RefusedBeforePrompt: true,
		}
	}
	s.pendingByThread[nativeThreadID] = turn
	s.ownThreads[nativeThreadID] = struct{}{}
	s.activeByAppID[turnID] = turn
	s.providerSess.Status = domain.ProviderSessionRunning
	s.providerSess.UpdatedAt = now
	effectiveModel := cmp.Or(model, s.threadModel[nativeThreadID])
	s.mu.Unlock()

	approval, sandbox, reviewer := CodexPolicyParams(input.RuntimePolicy)
	effort, serviceTier, summary, explicitFastOff := codexOptionsFromSelection(input.ModelSelection.Options)

	s.mu.Lock()
	prevServiceTier := s.threadServiceTier[nativeThreadID]
	prevEffort := s.threadEffort[nativeThreadID]
	if serviceTier == "" && (explicitFastOff || (prevServiceTier != "" && !strings.EqualFold(prevServiceTier, "default"))) {
		serviceTier = "default"
	}
	s.mu.Unlock()

	canonicalCWD := provider.CanonicalizeCWD(input.RuntimePolicy.Cwd)
	allowWorkspaceWrite := s.adapter == nil || s.adapter.allowsSandboxMode("workspace-write")
	params := TurnStartParams{
		ThreadID:          nativeThreadID,
		Input:             userInput(input.Message, input.AppContext),
		AdditionalContext: buildCodexAdditionalContext(model, effort, s.toolsForThread(nativeThreadID)),
		Model:             model,
		CWD:               canonicalCWD,
		ApprovalPolicy:    approval,
		ApprovalsReviewer: reviewer,
		SandboxPolicy:     codexSandboxPolicyObject(turnSandbox(input.RuntimePolicy, approval, sandbox, allowWorkspaceWrite), canonicalCWD, input.RuntimePolicy.AdditionalDirs),
		Effort:            effort,
		ServiceTier:       serviceTier,
		Summary:           summary,
	}
	collabModel := effectiveModel
	if collabModel == "" && input.RuntimePolicy.InteractionMode == domain.InteractionModePlan {
		collabModel = provider.ResolveDefaultModel(CuratedModels(), s.adapter.cfg.DefaultModel)
	}
	if collabModel != "" {
		collabMode := "default"
		if input.RuntimePolicy.InteractionMode == domain.InteractionModePlan {
			collabMode = "plan"
		}
		settings := map[string]any{"model": collabModel}
		if effort != "" {
			settings["reasoning_effort"] = effort
		} else if prevEffort != "" {
			settings["reasoning_effort"] = nil
		}
		params.CollaborationMode = &CollaborationMode{Mode: collabMode, Settings: settings}
	}

	var res TurnStartResult
	if err := s.client.Request(ctx, "turn/start", params, &res); err != nil {
		if (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) && !errors.Is(err, errRequestNotSent) {
			go s.abandonTurn(turn)
			return wrapRPCError(err)
		}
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
	if model != "" {
		s.threadModel[nativeThreadID] = model
		s.providerSess.Model = model
	}
	if serviceTier != "" {
		s.threadServiceTier[nativeThreadID] = serviceTier
	}
	s.threadEffort[nativeThreadID] = effort
	delete(s.pendingByThread, nativeThreadID)
	settled := turn.settled.Load()
	var buffered *TurnCompletedNotification
	if nativeTurnID != "" {
		turn.nativeTurnID = nativeTurnID
		if !settled {
			s.activeByNative[nativeTurnID] = turn
			if early, ok := s.earlyCompletions[nativeTurnID]; ok {
				delete(s.earlyCompletions, nativeTurnID)
				cp := early
				buffered = &cp
			}
		}
	}
	if res.Turn.StartedAt != nil {
		turn.signalStarted()
	}
	s.mu.Unlock()

	if settled {
		return nil
	}

	ev := turn.scope.Event(provider.EventTurnStarted)
	ev.ProviderTurn = turn.scope.ProviderTurn(domain.ProviderTurnRunning, model, nil, nativeTurnID)
	s.emit(ev)
	if buffered != nil {
		s.finishTurn(turn, buffered.Turn)
	}
	return nil
}

func (s *Session) activeTurnForThreadLocked(nativeThreadID string, includePending bool) *activeTurnState {
	if includePending {
		if t := s.pendingByThread[nativeThreadID]; t != nil {
			return t
		}
	}
	for _, cand := range s.activeByNative {
		if cand.nativeThreadID == nativeThreadID && !cand.settled.Load() {
			return cand
		}
	}
	return nil
}

func (s *Session) SteerTurn(ctx context.Context, input provider.SteerTurnInput) error {
	s.mu.Lock()
	turn := s.activeByAppID[input.ProviderTurnID]
	if turn == nil && input.ProviderThread.NativeThreadRef != nil {
		turn = s.activeTurnForThreadLocked(input.ProviderThread.NativeThreadRef.NativeID, false)
	}
	var nativeThreadID, nativeTurnID string
	var settled bool
	if turn != nil {
		nativeThreadID, nativeTurnID, settled = turn.nativeThreadID, turn.nativeTurnID, turn.settled.Load()
	}
	s.mu.Unlock()

	if turn == nil || settled || nativeTurnID == "" {
		return provider.ErrSteerDeclined
	}

	var res TurnSteerResult
	if err := s.client.Request(ctx, "turn/steer", TurnSteerParams{
		ThreadID:       nativeThreadID,
		ExpectedTurnID: nativeTurnID,
		Input:          userInput(input.Message, input.AppContext),
	}, &res); err != nil {
		return wrapRPCError(err)
	}

	s.emit(turn.scope.SteerCompleted(input.Message.MessageID))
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
	} else if parentThreadID != "" {
		turn = s.activeTurnForThreadLocked(parentThreadID, true)
	}
	s.mu.Unlock()

	interruptCtx, cancel := provider.WithDefaultTimeout(ctx, s.adapter.cfg.InterruptTimeout)
	defer cancel()
	return errors.Join(s.interruptTurn(interruptCtx, turn), s.interruptAgents(interruptCtx, parentThreadID))
}

func (s *Session) interruptTurn(ctx context.Context, turn *activeTurnState) error {
	if turn == nil || turn.settled.Load() {
		return nil
	}
	turn.interruptReq.Store(true)

	// Gate early Stop on provider's turn/started signal.
	select {
	case <-turn.turnStartedCh:
	case <-s.client.Done():
		return nil
	case <-ctx.Done():
		return provider.ErrInterruptTimeout
	}

	s.mu.Lock()
	nativeThreadID, nativeTurnID, settled := turn.nativeThreadID, turn.nativeTurnID, turn.settled.Load()
	s.mu.Unlock()
	if settled || nativeTurnID == "" {
		return nil
	}
	return s.requestInterrupt(ctx, nativeThreadID, nativeTurnID)
}

var errUnconfirmedTurn = errors.New("codex did not confirm or stop a timed-out turn, so xocode closed its app-server")

func (s *Session) abandonTurn(turn *activeTurnState) {
	ctx, cancel := context.WithTimeout(context.Background(), s.adapter.cfg.InterruptTimeout)
	defer cancel()
	if s.interruptTurn(ctx, turn) == nil || turn.settled.Load() {
		return
	}
	s.close(errUnconfirmedTurn)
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
	return s.requests.Respond(input, "Codex")
}

func (s *Session) ApplyRuntimePolicy(_ context.Context, _ provider.RuntimePolicy) error {
	return provider.ErrUnsupported
}

func (s *Session) RollbackThread(ctx context.Context, input provider.RollbackThreadInput) error {
	nativeThreadID, err := provider.ValidateNativeThreadID(domain.DriverCodex, input.ProviderThread, "cannot roll back Codex thread without nativeThreadRef", false)
	if err != nil {
		return err
	}

	switch input.Target.Type {
	case "thread_start":
	case "provider_turn":
		if input.Target.ProviderTurn == nil {
			return &provider.AdapterError{
				Driver:  domain.DriverCodex,
				Class:   domain.FailureClassValidationError,
				Message: "cannot roll back Codex thread without a target turn",
			}
		}
	default:
		return &provider.AdapterError{
			Driver:  domain.DriverCodex,
			Class:   domain.FailureClassValidationError,
			Message: fmt.Sprintf("unsupported rollback target type: %s", input.Target.Type),
		}
	}

	headRef := nativeRollbackHead(input.Target, input.ProviderThreadTurns)
	laterTurns := slices.ContainsFunc(input.ProviderThreadTurns, func(t domain.ProviderTurn) bool {
		return input.Target.Type == "thread_start" || t.Ordinal > input.Target.ProviderTurn.Ordinal
	})
	if !laterTurns {
		return nil
	}

	if err := s.client.Request(ctx, "thread/resume", ThreadResumeParams{
		ThreadID:     nativeThreadID,
		ExcludeTurns: new(true),
		Config:       toolConfig(input.Tools),
	}, &ThreadResumeResult{}); err != nil {
		return wrapRPCError(err)
	}
	s.rememberToolThread(nativeThreadID, input.Tools)

	return s.rollbackOrRevert(ctx, nativeThreadID, headRef)
}

func (s *Session) rollbackOrRevert(ctx context.Context, nativeThreadID string, head *domain.ProviderRef) error {
	removed, err := s.nativeTurnsAfter(ctx, nativeThreadID, head)
	if err != nil || len(removed) == 0 {
		return err
	}
	err = s.client.Request(ctx, "thread/rollback", ThreadRollbackParams{
		ThreadID: nativeThreadID,
		NumTurns: len(removed),
	}, nil)
	if err == nil {
		return nil
	}
	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) || !rpcErr.rejectsMethod("thread/rollback") {
		return wrapRPCError(err)
	}
	if err := s.client.Request(ctx, "thread/revert", ThreadRevertParams{
		ThreadID:     nativeThreadID,
		BeforeTurnID: removed[len(removed)-1],
	}, nil); err != nil {
		return wrapRPCError(err)
	}
	return nil
}

func nativeRollbackHead(target provider.RollbackTarget, turns []domain.ProviderTurn) *domain.ProviderRef {
	if target.Type != "provider_turn" {
		return nil
	}
	reached := slices.DeleteFunc(append(slices.Clone(turns), *target.ProviderTurn), func(t domain.ProviderTurn) bool {
		return t.Ordinal > target.ProviderTurn.Ordinal || t.NativeTurnRef == nil || t.NativeTurnRef.NativeID == ""
	})
	if len(reached) == 0 {
		return nil
	}
	return slices.MaxFunc(reached, func(a, b domain.ProviderTurn) int { return cmp.Compare(a.Ordinal, b.Ordinal) }).NativeTurnRef
}

func (s *Session) nativeTurnsAfter(ctx context.Context, nativeThreadID string, head *domain.ProviderRef) ([]string, error) {
	targetID := ""
	if head != nil {
		targetID = head.NativeID
	}
	var newestFirst []string
	var cursor *string
	for {
		var page ThreadTurnsListResult
		if err := s.client.Request(ctx, "thread/turns/list", ThreadTurnsListParams{
			ThreadID:      nativeThreadID,
			Cursor:        cursor,
			SortDirection: "desc",
			ItemsView:     "notLoaded",
		}, &page); err != nil {
			return nil, wrapRPCError(err)
		}
		for _, turn := range page.Data {
			if targetID != "" && turn.ID == targetID {
				return newestFirst, nil
			}
			newestFirst = append(newestFirst, turn.ID)
		}
		if page.NextCursor == nil || *page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	if targetID != "" {
		return nil, rollbackBoundaryError(fmt.Sprintf("native Codex turn %s is not in the thread history", targetID))
	}
	return newestFirst, nil
}

func rollbackBoundaryError(msg string) error {
	return &provider.AdapterError{
		Driver:  domain.DriverCodex,
		Class:   domain.FailureClassProviderError,
		Message: "cannot verify where to roll back the Codex conversation: " + msg,
	}
}

func (s *Session) ForkThread(ctx context.Context, input provider.ForkThreadInput) (domain.ProviderThread, error) {
	nativeID, err := provider.ValidateNativeThreadID(domain.DriverCodex, input.SourceProviderThread, "cannot fork Codex thread without nativeThreadRef", false)
	if err != nil {
		return domain.ProviderThread{}, err
	}
	params := ThreadForkParams{ThreadID: nativeID, ExcludeTurns: new(true), Config: toolConfig(input.Tools)}
	if input.ProviderTurnID != nil {
		for _, t := range input.SourceProviderTurns {
			if t.ID == *input.ProviderTurnID && t.NativeTurnRef != nil && t.NativeTurnRef.NativeID != "" {
				params.LastTurnID = t.NativeTurnRef.NativeID
				break
			}
		}
	}
	if input.ModelSelection != nil {
		params.Model = provider.NormalizeModelSlug(input.ModelSelection.Model)
		_, params.ServiceTier, _, _ = codexOptionsFromSelection(input.ModelSelection.Options)
	}
	if input.RuntimePolicy != nil {
		params.CWD = provider.CanonicalizeCWD(input.RuntimePolicy.Cwd)
		params.ApprovalPolicy, params.Sandbox, params.ApprovalsReviewer = CodexPolicyParams(*input.RuntimePolicy)
	}

	var res ThreadForkResult
	if err := s.client.Request(ctx, "thread/fork", params, &res); err != nil {
		return domain.ProviderThread{}, wrapRPCError(err)
	}
	s.rememberToolThread(res.Thread.ID, input.Tools)
	s.rememberThreadState(res.Thread.ID, res, params.ServiceTier)

	return s.newProviderThread(input.TargetThreadID, res.Thread.ID, &domain.ProviderThreadForkOrigin{
		ProviderThreadID: input.SourceProviderThread.ID,
		ProviderTurnID:   input.ProviderTurnID,
	}), nil
}

func (s *Session) Close(_ context.Context) error {
	s.close(nil)
	return nil
}

func (s *Session) close(reason error) {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.closeReason = reason
		s.providerSess.Status = domain.ProviderSessionStopped
		s.providerSess.UpdatedAt = time.Now().UTC()
		s.mu.Unlock()

		s.emitter.Stop()
		s.coalescer.Close()
		s.requests.Cancel(domain.RuntimeRequestCancelled, nil)

		if s.clientCancel != nil {
			s.clientCancel()
		}
		if s.client != nil {
			_ = s.client.Close()
		}

		s.settleMu.Lock()
		s.settleAllOnExit(reason, reason == nil)
		s.emitSessionExited(reason)
		s.settleMu.Unlock()
		s.emitter.Close()
	})
}

func (s *Session) registerHandlers(c *Client) {
	c.HandleServerNotification("turn/started", s.onTurnStarted)
	c.HandleServerNotification("turn/completed", s.onTurnCompleted)
	c.HandleServerNotification("item/started", s.onItem(false))
	c.HandleServerNotification("item/completed", s.onItem(true))
	c.HandleServerNotification("item/agentMessage/delta", s.onTextDelta(domain.TurnItemAssistantMessage, "text"))
	c.HandleServerNotification("item/reasoning/textDelta", s.onTextDelta(domain.TurnItemReasoning, "reasoning"))
	c.HandleServerNotification("item/reasoning/summaryTextDelta", s.onTextDelta(domain.TurnItemReasoning, "reasoning"))
	c.HandleServerNotification("item/plan/delta", s.onTextDelta(domain.TurnItemProposedPlan, "plan"))
	c.HandleServerNotification("item/commandExecution/outputDelta", s.onOutputDelta(domain.TurnItemCommandExecution))
	c.HandleServerNotification("item/fileChange/outputDelta", s.onOutputDelta(domain.TurnItemFileChange))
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

func (s *Session) recordSettledNativeLocked(nativeTurnID string) {
	if nativeTurnID == "" {
		return
	}
	if _, exists := s.settledNative[nativeTurnID]; exists {
		return
	}
	const maxSettledNative = 1024
	if len(s.settledOrder) >= maxSettledNative {
		evict := s.settledOrder[0]
		s.settledOrder = s.settledOrder[1:]
		delete(s.settledNative, evict)
	}
	s.settledNative[nativeTurnID] = struct{}{}
	s.settledOrder = append(s.settledOrder, nativeTurnID)
}

func (s *Session) bufferEarlyCompletionLocked(n TurnCompletedNotification) {
	if n.Turn.ID == "" {
		return
	}
	if _, exists := s.earlyCompletions[n.Turn.ID]; !exists {
		const maxEarly = 128
		if len(s.earlyCompOrder) >= maxEarly {
			evict := s.earlyCompOrder[0]
			s.earlyCompOrder = s.earlyCompOrder[1:]
			delete(s.earlyCompletions, evict)
		}
		s.earlyCompOrder = append(s.earlyCompOrder, n.Turn.ID)
	}
	s.earlyCompletions[n.Turn.ID] = n
}

func (s *Session) findActiveTurn(threadID, nativeTurnID string) *activeTurnState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if nativeTurnID != "" {
		if t, ok := s.activeByNative[nativeTurnID]; ok {
			return t
		}
		if _, settled := s.settledNative[nativeTurnID]; settled {
			return nil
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
		if nativeTurnID == "" {
			return s.activeTurnForThreadLocked(threadID, false)
		}
	}
	return nil
}

func (s *Session) onTurnStarted(params json.RawMessage) {
	var n TurnStartedNotification
	if json.Unmarshal(params, &n) != nil || s.startAgentTurn(n.ThreadID, n.Turn.ID) {
		return
	}
	turn := s.findActiveTurn(n.ThreadID, n.Turn.ID)
	if turn == nil {
		return
	}
	s.markTurnStarted(turn, n.Turn.ID)
	var buffered *TurnCompletedNotification
	if n.Turn.ID != "" {
		s.mu.Lock()
		if early, ok := s.earlyCompletions[n.Turn.ID]; ok {
			delete(s.earlyCompletions, n.Turn.ID)
			cp := early
			buffered = &cp
		}
		s.mu.Unlock()
	}
	if buffered != nil {
		s.finishTurn(turn, buffered.Turn)
	}
}

func (s *Session) onTurnCompleted(params json.RawMessage) {
	var n TurnCompletedNotification
	if json.Unmarshal(params, &n) != nil || s.endAgentTurn(n.ThreadID, n.Turn) {
		return
	}
	var turn *activeTurnState
	s.mu.Lock()
	if n.Turn.ID != "" {
		if t, ok := s.activeByNative[n.Turn.ID]; ok {
			turn = t
		} else if _, settled := s.settledNative[n.Turn.ID]; !settled {
			if s.pendingByThread[n.ThreadID] != nil {
				s.bufferEarlyCompletionLocked(n)
			}
		}
	} else if n.ThreadID != "" {
		turn = s.activeTurnForThreadLocked(n.ThreadID, false)
	}
	s.mu.Unlock()
	if turn == nil {
		return
	}
	s.finishTurn(turn, n.Turn)
}

func (s *Session) finishTurn(turn *activeTurnState, completed TurnObject) {
	s.mu.Lock()
	if !turn.settled.CompareAndSwap(false, true) {
		s.mu.Unlock()
		return
	}
	if completed.ID != "" {
		turn.nativeTurnID = completed.ID
	}
	nativeTurnID := turn.nativeTurnID
	delete(s.activeByNative, nativeTurnID)
	s.recordSettledNativeLocked(nativeTurnID)
	delete(s.pendingByThread, turn.nativeThreadID)
	snap, latestErr := s.rateLimitSnap, turn.latestError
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
	termStatus := domain.RunStatusCompleted
	turnStatus := domain.ProviderTurnCompleted
	toolStatus := domain.TurnItemStatusCompleted
	var domFailure *domain.ProviderFailure

	switch {
	case completed.Status == "interrupted" || (completed.Status != "failed" && turn.interruptReq.Load()):
		termStatus, turnStatus, toolStatus = domain.RunStatusInterrupted, domain.ProviderTurnInterrupted, domain.TurnItemStatusInterrupted
	case completed.Status == "failed":
		termStatus, turnStatus, toolStatus = domain.RunStatusFailed, domain.ProviderTurnFailed, domain.TurnItemStatusFailed
		errPayload := cmp.Or(completed.Error, latestErr)
		classified := ClassifyTurnError(errPayload, now, snap)
		retryable := classified.Retryable
		domFailure = &domain.ProviderFailure{
			Class:     domain.ProviderFailureClass(classified.Class),
			Message:   classified.Message,
			Code:      classified.Code,
			Retryable: &retryable,
			ResetAt:   classified.ResetAt,
		}
	}

	s.settleOpenItems(turn, toolStatus)
	s.requests.Cancel(domain.RuntimeRequestCancelled, func(turnID domain.ProviderTurnID, agentID string) bool {
		_, asking := s.askingAgentLocked(agentID)
		return turnID == turn.providerTurnID && asking == nil
	})

	finished := turn.scope.ProviderTurn(turnStatus, "", &now, nativeTurnID)
	s.emit(turn.scope.TerminalEvent(finished, termStatus, provider.ThreadDispositionReusable, domFailure))
}

func (s *Session) getOrCreateItem(turn *activeTurnState, nativeID string, itemType domain.TurnItemType) *activeItemState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := turn.itemsByNative[nativeID]; ok {
		return st
	}
	itemID := domain.NewTurnItemID()
	var msgID domain.MessageID
	if itemType == domain.TurnItemAssistantMessage {
		msgID = domain.NewMessageID()
		itemID = domain.AssistantMessageItemID(msgID)
	}
	st := &activeItemState{
		itemID:    itemID,
		nodeID:    domain.NewNodeID(),
		messageID: msgID,
		nativeID:  nativeID,
		itemType:  itemType,
		ordinal:   turn.nextOrdinal(),
		startedAt: time.Now().UTC(),
	}
	turn.itemsByNative[nativeID] = st
	return st
}

func (s *Session) onItem(completed bool) ServerNotificationHandler {
	return func(params json.RawMessage) {
		var n ItemNotification
		if json.Unmarshal(params, &n) != nil || s.handleAgentItem(n, completed) {
			return
		}
		turn := s.findActiveTurn(n.ThreadID, n.TurnID)
		if turn == nil {
			return
		}
		s.markTurnStarted(turn, n.TurnID)
		s.projectItem(turn, n.Item, completed)
	}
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

func (s *Session) emitTurnItem(turn *activeTurnState, st activeItemState, status domain.TurnItemStatus, now time.Time, completedAt *time.Time, fill func(*domain.TurnItem)) {
	nodeID := st.nodeID
	startedAt := st.startedAt
	ti := turn.scope.TurnItem(st.itemID, st.itemType, &nodeID, st.ordinal, status, now)
	ti.NativeItemRef = turn.scope.StrongRef(st.nativeID)
	ti.StartedAt = &startedAt
	ti.CompletedAt = completedAt
	if fill != nil {
		fill(&ti)
	}
	ev := turn.scope.Event(provider.EventTurnItemUpdated)
	ev.TurnItem = &ti
	s.emit(ev)
}

func (s *Session) projectItem(turn *activeTurnState, item ThreadItem, completed bool) {
	now := time.Now().UTC()
	var completedAt *time.Time
	if completed {
		completedAt = &now
	}

	switch item.Type {
	case "agentMessage":
		st := s.getOrCreateItem(turn, item.ID, domain.TurnItemAssistantMessage)
		if completed {
			s.mu.Lock()
			st.settled = true
			s.mu.Unlock()
			s.coalescer.Complete(turn.providerTurnID.String(), item.ID, "text", item.Text, false)
			if item.Delivery == "async" && len(item.Questions) > 0 {
				s.emitQuestions(turn, item)
			}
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
			runID := turn.input.RunID
			ev := turn.scope.Event(provider.EventPlanUpdated)
			ev.Plan = &domain.PlanArtifact{
				ID:       domain.NewPlanID(),
				ThreadID: turn.input.ThreadID,
				RunID:    &runID,
				NodeID:   st.nodeID,
				Kind:     domain.PlanKindProposedPlan,
				Status:   domain.PlanStatusActive,
				Markdown: item.Text,
			}
			s.emit(ev)
		}

	case "commandExecution":
		st := s.getOrCreateItem(turn, item.ID, domain.TurnItemCommandExecution)
		s.mu.Lock()
		st.command = item.Command
		st.toolName = "command"
		st.itemType, st.fileName, st.pattern = classifyCommand(item.CommandActions)
		st.settled = st.settled || completed
		stCopy := *st
		s.mu.Unlock()

		s.emitTurnItem(turn, stCopy, mapCodexItemStatus(item.Status, completed), now, completedAt, func(ti *domain.TurnItem) {
			ti.ToolName = "command"
			ti.Command = item.Command
			ti.FileName = stCopy.fileName
			ti.Pattern = stCopy.pattern
			ti.Output = item.AggregatedOutput
			ti.ExitCode = item.ExitCode
		})

	case "fileChange":
		st := s.getOrCreateItem(turn, item.ID, domain.TurnItemFileChange)
		s.mu.Lock()
		if len(item.Changes) > 0 {
			turn.fileChanges[item.ID] = item.Changes
		}
		st.settled = st.settled || completed
		stCopy := *st
		s.mu.Unlock()

		changes := make([]domain.FileChangeDetail, 0, len(item.Changes))
		for _, ch := range item.Changes {
			detail := domain.FileChangeDetail{Operation: ch.Kind.Type, Path: ch.Path}
			if ch.Kind.Type == "update" && ch.Kind.MovePath != "" {
				detail.OldPath, detail.Path = ch.Path, ch.Kind.MovePath
			}
			changes = append(changes, detail)
		}
		fileName := ""
		if len(changes) > 0 {
			fileName = changes[0].Path
		}
		s.emitTurnItem(turn, stCopy, mapCodexItemStatus(item.Status, completed), now, completedAt, func(ti *domain.TurnItem) {
			ti.ToolName = "fileChange"
			ti.FileName = fileName
			ti.DiffStr = FormatMultiFilePatch(item.Changes)
			ti.FileChanges = changes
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
		switch {
		case item.Error != nil && item.Error.Message != "":
			output = item.Error.Message
		case len(item.Result) > 0:
			output = string(item.Result)
		case len(item.ContentItems) > 0:
			output = string(item.ContentItems)
		}

		s.mu.Lock()
		st.toolName, st.input = toolName, args
		st.settled = st.settled || completed
		stCopy := *st
		s.mu.Unlock()

		s.emitTurnItem(turn, stCopy, mapCodexItemStatus(item.Status, completed), now, completedAt, func(ti *domain.TurnItem) {
			ti.ToolName = toolName
			ti.Input = args
			ti.Output = output
		})

	case "webSearch":
		st := s.getOrCreateItem(turn, item.ID, domain.TurnItemWebSearch)
		output := ""
		if len(item.Results) > 0 && string(item.Results) != "null" {
			output = string(item.Results)
		}
		s.mu.Lock()
		st.toolName, st.pattern = "webSearch", item.Query
		st.settled = st.settled || completed
		stCopy := *st
		s.mu.Unlock()

		s.emitTurnItem(turn, stCopy, mapCodexItemStatus(item.Status, completed), now, completedAt, func(ti *domain.TurnItem) {
			ti.ToolName = "webSearch"
			ti.Pattern = item.Query
			ti.Output = output
		})

	case "imageView":
		st := s.getOrCreateItem(turn, item.ID, domain.TurnItemFileRead)
		s.mu.Lock()
		st.toolName, st.fileName = "imageView", item.Path
		st.settled = st.settled || completed
		stCopy := *st
		s.mu.Unlock()

		s.emitTurnItem(turn, stCopy, mapCodexItemStatus(item.Status, completed), now, completedAt, func(ti *domain.TurnItem) {
			ti.ToolName = "imageView"
			ti.FileName = item.Path
		})

	case "imageGeneration":
		st := s.getOrCreateItem(turn, item.ID, domain.TurnItemDynamicTool)
		output := cmp.Or(item.RevisedPrompt, item.SavedPath)
		if len(item.Failure) > 0 && string(item.Failure) != "null" {
			output = string(item.Failure)
		}
		s.mu.Lock()
		st.toolName, st.fileName = "imageGeneration", item.SavedPath
		st.settled = st.settled || completed
		stCopy := *st
		s.mu.Unlock()

		s.emitTurnItem(turn, stCopy, mapCodexItemStatus(item.Status, completed), now, completedAt, func(ti *domain.TurnItem) {
			ti.ToolName = "imageGeneration"
			ti.FileName = item.SavedPath
			ti.Output = output
		})

	case "contextCompaction":
		if completed {
			s.emit(turn.scope.SystemNoticeEvent(turn.nextOrdinal(), "Context compacted", "info", now))
		}
	}
}

func (s *Session) onTextDelta(itemType domain.TurnItemType, kind string) ServerNotificationHandler {
	return func(params json.RawMessage) {
		var n TextDeltaNotification
		if json.Unmarshal(params, &n) != nil {
			return
		}
		turn := s.findActiveTurn(n.ThreadID, n.TurnID)
		if turn == nil {
			return
		}
		s.markTurnStarted(turn, n.TurnID)
		s.getOrCreateItem(turn, n.ItemID, itemType)
		s.coalescer.Append(turn.providerTurnID.String(), n.ItemID, kind, n.Delta)
	}
}

func (s *Session) onOutputDelta(itemType domain.TurnItemType) ServerNotificationHandler {
	return func(params json.RawMessage) {
		var n TextDeltaNotification
		if json.Unmarshal(params, &n) != nil {
			return
		}
		turn := s.findActiveTurn(n.ThreadID, n.TurnID)
		if turn == nil {
			return
		}
		itemID := s.getOrCreateItem(turn, n.ItemID, itemType).itemID
		ev := turn.scope.Event(provider.EventCommandOutputDelta)
		ev.ItemID = &itemID
		ev.Delta = n.Delta
		s.emit(ev)
	}
}

func (s *Session) onTurnPlanUpdated(params json.RawMessage) {
	var n TurnPlanUpdatedNotification
	if json.Unmarshal(params, &n) != nil {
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
		text := cmp.Or(strings.TrimSpace(step.Step), fmt.Sprintf("Step %d", i+1))
		steps = append(steps, domain.PlanStep{ID: fmt.Sprintf("step-%d", i+1), Text: text, Status: st})
	}

	now := time.Now().UTC()
	st := s.getOrCreateItem(turn, "turn-plan:"+n.TurnID, domain.TurnItemTodoList)
	planID := domain.NewPlanID()
	runID := turn.input.RunID

	evPlan := turn.scope.Event(provider.EventPlanUpdated)
	evPlan.Plan = &domain.PlanArtifact{
		ID:          planID,
		ThreadID:    turn.input.ThreadID,
		RunID:       &runID,
		NodeID:      st.nodeID,
		Kind:        domain.PlanKindTodoList,
		Status:      domain.PlanStatusActive,
		Steps:       steps,
		Explanation: n.Explanation,
	}
	s.emit(evPlan)

	nodeID := st.nodeID
	startedAt := st.startedAt
	ti := turn.scope.TurnItem(st.itemID, domain.TurnItemTodoList, &nodeID, st.ordinal, domain.TurnItemStatusCompleted, now)
	ti.PlanID = &planID
	ti.Steps = steps
	ti.Explanation = n.Explanation
	ti.StartedAt = &startedAt
	ti.CompletedAt = &now
	evItem := turn.scope.Event(provider.EventTurnItemUpdated)
	evItem.TurnItem = &ti
	s.emit(evItem)
}

func (s *Session) onTokenUsageUpdated(params json.RawMessage) {
	var n ThreadTokenUsageUpdatedNotification
	if json.Unmarshal(params, &n) != nil {
		return
	}
	turn := s.findActiveTurn(n.ThreadID, n.TurnID)
	if turn == nil {
		return
	}
	var maxTok *int
	if n.TokenUsage.ModelContextWindow != nil {
		v := int(*n.TokenUsage.ModelContextWindow)
		maxTok = &v
	}
	ev := turn.scope.Event(provider.EventTokenUsageUpdated)
	ev.TokenUsage = &domain.TokenUsage{
		UsedTokens:            max(0, int(n.TokenUsage.Last.TotalTokens)),
		MaxTokens:             maxTok,
		InputTokens:           max(0, int(n.TokenUsage.Last.InputTokens)),
		CachedInputTokens:     max(0, int(n.TokenUsage.Last.CachedInputTokens)),
		OutputTokens:          max(0, int(n.TokenUsage.Last.OutputTokens)),
		ReasoningOutputTokens: max(0, int(n.TokenUsage.Last.ReasoningOutputTokens)),
		UpdatedAt:             time.Now().UTC(),
	}
	s.emit(ev)
}

func (s *Session) onRateLimitsUpdated(params json.RawMessage) {
	var n AccountRateLimitsUpdatedNotification
	if json.Unmarshal(params, &n) != nil {
		return
	}
	s.mu.Lock()
	s.rateLimitSnap = MergeRateLimits(s.rateLimitSnap, n.RateLimits)
	if s.rateLimitSnap == nil {
		s.mu.Unlock()
		return
	}
	merged := *s.rateLimitSnap
	threadID := s.threadID
	s.mu.Unlock()

	now := time.Now().UTC()
	snap := domainRateLimitSnapshotFromCodex(s.InstanceID(), merged, now)
	s.emit(provider.ProviderEvent{
		Type:              provider.EventRateLimitsUpdated,
		Driver:            domain.DriverCodex,
		ProviderSessionID: s.sessionID,
		ThreadID:          threadID,
		Timestamp:         now,
		RateLimitSnapshot: &snap,
	})
}

func domainRateLimitSnapshotFromCodex(instanceID domain.ProviderInstanceID, snap RateLimitSnapshot, now time.Time) domain.RateLimitSnapshot {
	out := domain.RateLimitSnapshot{
		ProviderInstanceID: instanceID,
		Driver:             domain.DriverCodex,
		LimitID:            snap.LimitID,
		PlanType:           snap.PlanType,
		Status:             snap.RateLimitReachedType,
		UpdatedAt:          now,
	}
	if w := codexQuotaWindow("primary", snap.Primary); w != nil {
		out.Windows = append(out.Windows, *w)
	}
	if w := codexQuotaWindow("secondary", snap.Secondary); w != nil {
		out.Windows = append(out.Windows, *w)
	}
	return out
}

func codexQuotaWindow(name string, w *RateLimitWindow) *domain.QuotaWindow {
	if w == nil {
		return nil
	}
	qw := domain.QuotaWindow{
		Name:        name,
		UsedPercent: max(0.0, w.UsedPercent),
	}
	if w.WindowDurationMins != nil && *w.WindowDurationMins > 0 {
		mins := int(*w.WindowDurationMins)
		qw.WindowDurationMins = &mins
	}
	if w.ResetsAt != nil && *w.ResetsAt > 0 {
		t := time.Unix(*w.ResetsAt, 0).UTC()
		qw.ResetsAt = &t
	}
	return &qw
}

func (s *Session) onErrorNotification(params json.RawMessage) {
	var n ErrorNotification
	if json.Unmarshal(params, &n) != nil || n.WillRetry {
		return
	}
	if turn := s.findActiveTurn(n.ThreadID, n.TurnID); turn != nil {
		s.mu.Lock()
		cp := n.Error
		turn.latestError = &cp
		s.mu.Unlock()
	}
}

func (s *Session) onCoalescedDelta(upd provider.TextDeltaUpdate) {
	s.mu.Lock()
	turn := s.activeByAppID[domain.ProviderTurnID(upd.TurnID)]
	var st activeItemState
	var hasSt bool
	if turn != nil {
		if item, ok := turn.itemsByNative[upd.ItemID]; ok {
			st, hasSt = *item, true
		}
	}
	s.mu.Unlock()
	if turn == nil || !hasSt {
		return
	}

	now := time.Now().UTC()
	status := domain.TurnItemStatusRunning
	var completedAt *time.Time
	if upd.Completed {
		status = domain.TurnItemStatusCompleted
		completedAt = &now
	}
	nodeID, startedAt := st.nodeID, st.startedAt

	switch upd.Kind {
	case "reasoning":
		turn.scope.EmitCoalescedReasoning(s.emitter, upd, st.itemID, &nodeID, upd.ItemID, st.ordinal, status, &startedAt, now)
	case "plan":
		st.itemType = domain.TurnItemProposedPlan
		s.emitTurnItem(turn, st, status, now, completedAt, func(ti *domain.TurnItem) {
			ti.Markdown = cmp.Or(upd.Text, s.coalescer.Text(upd.TurnID, upd.ItemID, upd.Kind))
			ti.Streaming = !upd.Completed
		})
	default:
		turn.scope.EmitCoalescedAssistant(s.emitter, upd, st.messageID, st.itemID, &nodeID, upd.ItemID, st.ordinal, st.startedAt, &startedAt, true, now)
	}
}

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

func (s *Session) awaitApproval(
	ctx context.Context,
	turn *activeTurnState,
	asking *provider.RequestAgent,
	nativeReqID, nativeItemID string,
	kind domain.RequestKind,
	prompt, reason string,
	options []domain.ApprovalOption,
) (domain.ApprovalDecision, error) {
	pending := s.openRequest(turn, asking, provider.RequestSpec{
		NativeID: nativeReqID, ToolItemID: s.toolItemID(turn, nativeItemID),
		Kind: kind, Prompt: prompt, Reason: reason, Options: options,
	})
	if pending == nil {
		return domain.ApprovalCancel, provider.ErrSessionStopped
	}
	resp, err := pending.Wait(ctx)
	if err != nil {
		return domain.ApprovalCancel, err
	}
	return *resp.Decision, nil
}

var nativeApprovalOptions = []domain.ApprovalOption{
	{Decision: domain.ApprovalAccept, Label: "Allow once"},
	{Decision: domain.ApprovalAcceptForSession, Label: "Allow for session"},
	{Decision: domain.ApprovalAcceptAlways, Label: "Always allow"},
	{Decision: domain.ApprovalDecline, Label: "Decline"},
}

func decodeRequestParams[T any](params json.RawMessage) (T, error) {
	var p T
	if err := json.Unmarshal(params, &p); err != nil {
		return p, &RPCError{Code: -32602, Message: err.Error()}
	}
	return p, nil
}

func decodeStrict[T any](raw json.RawMessage) (T, error) {
	var v T
	if len(raw) == 0 {
		return v, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return v, &RPCError{Code: -32602, Message: fmt.Sprintf("cannot show everything this request would grant: %v", err)}
	}
	return v, nil
}

func (s *Session) requireRequestTurn(threadID, turnID string) (*activeTurnState, *provider.RequestAgent, error) {
	turn, asking := s.findRequestTurn(threadID, turnID)
	if turn != nil {
		return turn, asking, nil
	}
	if turnID != "" {
		return nil, nil, &RPCError{Code: -32602, Message: fmt.Sprintf("no active Codex turn %s", turnID)}
	}
	return nil, nil, &RPCError{Code: -32602, Message: fmt.Sprintf("no active Codex thread %s", threadID)}
}

func (s *Session) onCommandApprovalRequest(ctx context.Context, _ RPCID, params json.RawMessage) (any, error) {
	p, err := decodeRequestParams[CommandExecutionRequestApprovalParams](params)
	if err != nil {
		return nil, err
	}
	extra, err := decodeStrict[PermissionProfile](p.AdditionalPermissions)
	if err != nil {
		return nil, err
	}
	turn, asking, err := s.requireRequestTurn(p.ThreadID, p.TurnID)
	if err != nil {
		return nil, err
	}
	prompt := FormatCommandApprovalPrompt(p.Command, p.CWD, p.NetworkApprovalContext, extra)
	decision, err := s.awaitApproval(ctx, turn, asking, cmp.Or(p.ApprovalID, p.ItemID), p.ItemID, domain.RequestKindCommand, prompt, p.Reason, nativeApprovalOptions)
	if err != nil {
		return nil, err
	}
	return ApprovalDecisionResponse{Decision: normalizeCodexDecision(decision)}, nil
}

func (s *Session) onFileChangeApprovalRequest(ctx context.Context, _ RPCID, params json.RawMessage) (any, error) {
	p, err := decodeRequestParams[FileChangeRequestApprovalParams](params)
	if err != nil {
		return nil, err
	}
	turn, asking, err := s.requireRequestTurn(p.ThreadID, p.TurnID)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	changes := turn.fileChanges[p.ItemID]
	s.mu.Unlock()
	decision, err := s.awaitApproval(ctx, turn, asking, p.ItemID, p.ItemID, domain.RequestKindFileChange, FormatFileChangeApprovalPrompt(p.GrantRoot, changes), p.Reason, nativeApprovalOptions)
	if err != nil {
		return nil, err
	}
	return ApprovalDecisionResponse{Decision: normalizeCodexDecision(decision)}, nil
}

func (s *Session) onPermissionsApprovalRequest(ctx context.Context, _ RPCID, params json.RawMessage) (any, error) {
	p, err := decodeRequestParams[PermissionsRequestApprovalParams](params)
	if err != nil {
		return nil, err
	}
	perms, err := decodeStrict[PermissionProfile](p.Permissions)
	if err != nil {
		return nil, err
	}
	turn, asking, err := s.requireRequestTurn(p.ThreadID, p.TurnID)
	if err != nil {
		return nil, err
	}
	kind := domain.RequestKindCommand
	if fs := perms.FileSystem; fs != nil {
		hasWrite := len(fs.Write) > 0
		hasRead := len(fs.Read) > 0
		for _, entry := range fs.Entries {
			switch strings.ToLower(strings.TrimSpace(entry.Access)) {
			case "write":
				hasWrite = true
			case "read":
				hasRead = true
			}
		}
		if hasWrite {
			kind = domain.RequestKindFileChange
		} else if hasRead {
			kind = domain.RequestKindFileRead
		}
	}
	decision, err := s.awaitApproval(ctx, turn, asking, p.ItemID, p.ItemID, kind, FormatPermissionsApprovalPrompt(perms), p.Reason, nativeApprovalOptions)
	if err != nil {
		return nil, err
	}
	if !provider.IsAcceptedDecision(decision) {
		return PermissionsRequestApprovalResponse{Permissions: PermissionProfile{}, Scope: "turn"}, nil
	}
	scope := "turn"
	if decision == domain.ApprovalAcceptForSession || decision == domain.ApprovalAcceptAlways {
		scope = "session"
	}
	return PermissionsRequestApprovalResponse{Permissions: perms, Scope: scope}, nil
}

func (s *Session) onLegacyExecApprovalRequest(ctx context.Context, _ RPCID, params json.RawMessage) (any, error) {
	p, err := decodeRequestParams[LegacyExecCommandApprovalParams](params)
	if err != nil {
		return nil, err
	}
	turn, asking, err := s.requireRequestTurn(p.ConversationID, "")
	if err != nil {
		return nil, err
	}
	prompt := FormatCommandApprovalPrompt(strings.Join(p.Command, " "), p.CWD, nil, PermissionProfile{})
	decision, err := s.awaitApproval(ctx, turn, asking, cmp.Or(p.ApprovalID, p.CallID), p.CallID, domain.RequestKindCommand, prompt, p.Reason, nativeApprovalOptions)
	if err != nil {
		return nil, err
	}
	return ApprovalDecisionResponse{Decision: legacyReviewDecision(decision)}, nil
}

func (s *Session) onLegacyApplyPatchApprovalRequest(ctx context.Context, _ RPCID, params json.RawMessage) (any, error) {
	p, err := decodeRequestParams[LegacyApplyPatchApprovalParams](params)
	if err != nil {
		return nil, err
	}
	turn, asking, err := s.requireRequestTurn(p.ConversationID, "")
	if err != nil {
		return nil, err
	}
	decision, err := s.awaitApproval(ctx, turn, asking, p.CallID, p.CallID, domain.RequestKindFileChange, FormatFileChangeApprovalPrompt(p.GrantRoot, nil), p.Reason, nativeApprovalOptions)
	if err != nil {
		return nil, err
	}
	return ApprovalDecisionResponse{Decision: legacyReviewDecision(decision)}, nil
}

func (s *Session) emitQuestions(turn *activeTurnState, item ThreadItem) {
	questions := make([]domain.UserInputQuestion, len(item.Questions))
	for i, q := range item.Questions {
		options := make([]domain.UserInputQuestionOption, len(q.Options))
		for j, label := range q.Options {
			options[j] = domain.UserInputQuestionOption{Label: label}
		}
		questions[i] = domain.UserInputQuestion{ID: strconv.Itoa(i), Header: "Question", Question: q.Title, Options: options, AllowCustomAnswer: true, Required: true}
	}
	ev := turn.scope.Event(provider.EventRuntimeRequestUpdate)
	ev.RuntimeRequest = &domain.RuntimeRequest{
		ID:                 domain.NewRuntimeRequestID(),
		ThreadID:           ev.ThreadID,
		RunID:              ev.RunID,
		NodeID:             domain.NewNodeID(),
		ProviderTurnID:     ev.ProviderTurnID,
		NativeRequestRef:   turn.scope.StrongRef(item.ID),
		Kind:               domain.RequestKindUserInput,
		Status:             domain.RuntimeRequestPending,
		Questions:          questions,
		ResponseCapability: domain.RuntimeRequestResponseCapability{Type: "message"},
		CreatedAt:          time.Now().UTC(),
	}
	s.emit(ev)
}

func (s *Session) onUserInputRequest(ctx context.Context, _ RPCID, params json.RawMessage) (any, error) {
	p, err := decodeRequestParams[ToolRequestUserInputParams](params)
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(p.Questions, func(q UserInputQuestion) bool { return q.IsSecret }) {
		return nil, &RPCError{Code: -32000, Message: "xocode does not take secrets as question answers. Ask for the secret with the request_secret tool instead."}
	}
	turn, asking, err := s.requireRequestTurn(p.ThreadID, p.TurnID)
	if err != nil {
		return nil, err
	}

	questions := make([]domain.UserInputQuestion, 0, len(p.Questions))
	for _, q := range p.Questions {
		opts := make([]domain.UserInputQuestionOption, 0, len(q.Options))
		for _, opt := range q.Options {
			opts = append(opts, domain.UserInputQuestionOption{Label: opt.Label, Description: opt.Description, Value: opt.Label})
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

	pending := s.openRequest(turn, asking, provider.RequestSpec{NativeID: p.ItemID, Kind: domain.RequestKindUserInput, Questions: questions})
	if pending == nil {
		return nil, provider.ErrSessionStopped
	}
	resp, err := pending.Wait(ctx)
	if err != nil {
		return nil, err
	}
	if resp.Status == domain.RuntimeRequestCancelled {
		return nil, &RPCError{Code: -32000, Message: "User declined to answer the question."}
	}

	answers := make(map[string]ToolUserInputAnswer, max(len(resp.Answers), len(questions)))
	seen := make(map[string]struct{}, len(questions))
	addAnswer := func(k string) {
		if _, ok := seen[k]; ok {
			return
		}
		seen[k] = struct{}{}
		vals := slices.Clone(provider.AnswerStrings(resp.Answers[k]))
		vals = append(vals, provider.QuestionAttachmentNotes(resp.Attachments, resp.AnswerAttachments, k, len(questions))...)
		if len(vals) > 0 {
			answers[k] = ToolUserInputAnswer{Answers: vals}
		} else if _, hasAnswer := resp.Answers[k]; hasAnswer {
			answers[k] = ToolUserInputAnswer{Answers: vals}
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
	return ToolRequestUserInputResponse{Answers: answers}, nil
}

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
	for _, st := range open {
		s.emitTurnItem(turn, st, status, now, &now, func(ti *domain.TurnItem) {
			ti.ToolName = st.toolName
			ti.Command = st.command
			ti.FileName = st.fileName
			ti.Pattern = st.pattern
			ti.Input = st.input
		})
	}
}

func (s *Session) handleProcessExit(exitErr error) {
	s.mu.Lock()
	closed, closeReason := s.closed, s.closeReason
	s.mu.Unlock()
	reason := cmp.Or(exitErr, closeReason)
	s.settleMu.Lock()
	s.settleAllOnExit(reason, closed && closeReason == nil)
	s.emitSessionExited(reason)
	s.settleMu.Unlock()
	if !closed {
		s.emitter.Close()
	}
}

func (s *Session) settleAllOnExit(exitErr error, intentionalClose bool) {
	s.mu.Lock()
	var unsettled []*activeTurnState
	seen := make(map[domain.ProviderTurnID]struct{})
	collect := func(t *activeTurnState) {
		if _, ok := seen[t.providerTurnID]; !ok && t.settled.CompareAndSwap(false, true) {
			seen[t.providerTurnID] = struct{}{}
			unsettled = append(unsettled, t)
		}
	}
	for _, t := range s.activeByAppID {
		collect(t)
	}
	for _, t := range s.activeByNative {
		collect(t)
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

	s.requests.Cancel(domain.RuntimeRequestExpired, nil)

	now := time.Now().UTC()
	for _, turn := range unsettled {
		turn.signalStarted()
		s.coalescer.FlushTurn(turn.providerTurnID.String())
		s.mu.Lock()
		delete(s.activeByAppID, turn.providerTurnID)
		nativeTurnID := turn.nativeTurnID
		s.mu.Unlock()

		termStatus, turnStatus, toolStatus, failure := provider.ExitTurnOutcome(
			intentionalClose || turn.interruptReq.Load(),
			exitErr,
			"Codex app-server exited unexpectedly before completing the turn.",
		)

		s.settleOpenItems(turn, toolStatus)

		finished := turn.scope.ProviderTurn(turnStatus, "", &now, nativeTurnID)
		s.emit(turn.scope.TerminalEvent(finished, termStatus, provider.ThreadDispositionBroken, failure))
	}
}

func (s *Session) emitSessionExited(exitErr error) {
	if s.exitNotified.CompareAndSwap(false, true) {
		s.emit(provider.ProcessExitedEvent(s.threadID, exitErr))
	}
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
		return map[string]any{"denied": map[string]any{"rejection": "User declined the request."}}
	}
}
