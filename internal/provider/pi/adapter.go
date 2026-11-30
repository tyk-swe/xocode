package pi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

const DriverKind = domain.ProviderDriverKind("pi")

const (
	defaultFlushInterval   = 50 * time.Millisecond
	defaultSessionTimeout  = 60 * time.Second
	defaultRPCTimeout      = 15 * time.Second
	settleProbeMaxAttempts = 3
	settleProbeRetryDelay  = 100 * time.Millisecond
	subagentAsyncPrefix    = "PI_SUBAGENT_ASYNC_JSON:"
	compactingRejection    = "Cannot submit a prompt while compaction is in progress"
	unsolicitedErrorText   = "Pi started agent work outside an active T3 turn. The session was stopped to prevent invisible tool execution."
)

var (
	_ provider.ProviderAdapter = (*Adapter)(nil)
	_ provider.ModelDiscoverer = (*Adapter)(nil)
	_ provider.SessionHandle   = (*Session)(nil)
)

type Config struct {
	InstanceID     domain.ProviderInstanceID
	DisplayName    string
	Binary         string
	Args           []string
	LaunchArgs     string
	Env            []string
	DefaultModel   string
	Models         []string
	CacheDir       string
	FlushInterval  time.Duration
	RequestTimeout time.Duration
	SessionTimeout time.Duration
}

type Adapter struct {
	cfg Config
}

func NewAdapter(cfg Config) *Adapter {
	if cfg.InstanceID == "" {
		cfg.InstanceID = domain.ProviderInstanceID(DriverKind)
	}
	if strings.TrimSpace(cfg.DisplayName) == "" {
		cfg.DisplayName = "Pi"
	}
	if strings.TrimSpace(cfg.Binary) == "" {
		cfg.Binary = "pi"
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = defaultFlushInterval
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = defaultRPCTimeout
	}
	if cfg.SessionTimeout <= 0 {
		cfg.SessionTimeout = defaultSessionTimeout
	}
	return &Adapter{cfg: cfg}
}

func (a *Adapter) InstanceID() domain.ProviderInstanceID { return a.cfg.InstanceID }
func (a *Adapter) Driver() domain.ProviderDriverKind     { return DriverKind }
func (a *Adapter) DisplayName() string                   { return a.cfg.DisplayName }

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
			CanReadThreadSnapshot:     true,
			CanRollbackThread:         true,
			CanForkThread:             true,
			CanForkFromTurn:           true,
			CanForkFromSubagentThread: false,
			ExposesNativeThreadID:     true,
		},
		Turns: domain.TurnCapabilities{
			ExposesNativeTurnID:                false,
			EmitsTurnStarted:                   true,
			EmitsTurnCompleted:                 true,
			SupportsInterrupt:                  true,
			SupportsNativeResume:               false,
			SupportsActiveSteering:             true,
			SupportsSteeringByInterruptRestart: false,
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
			SupportsFileReadApproval:          false,
			SupportsFileChangeApproval:        true,
			SupportsApplyPatchApproval:        false,
			ApprovalsHaveNativeRequestIDs:     true,
			ApprovalCallbacksAreLiveOnly:      true,
			ApprovalsCanOriginateFromSubagent: false,
		},
		Planning: domain.PlanningCapabilities{
			EmitsPlanUpdated:            false,
			EmitsTodoList:               false,
			EmitsProposedPlan:           false,
			SupportsStructuredQuestions: true,
			PlanDeltasHaveItemIDs:       false,
		},
		Subagents: domain.SubagentCapabilities{
			SupportsSubagents:        true,
			ExposesSubagentThreadIDs: false,
			EmitsSubagentLifecycle:   true,
			CanWaitForSubagents:      false,
			CanCloseSubagents:        false,
			CanForkSubagentThread:    false,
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
			ProviderCanRollbackConversation: true,
			ProviderRollbackReturnsSnapshot: true,
			ProviderCanReadConversationSnap: true,
		},
		Identity: domain.IdentityCapabilities{
			NativeThreadIDs:  domain.NativeRefStrong,
			NativeTurnIDs:    domain.NativeRefWeak,
			NativeItemIDs:    domain.NativeRefStrong,
			NativeRequestIDs: domain.NativeRefStrong,
		},
		RuntimePolicy: domain.RuntimePolicyCapabilities{
			Enforcement: domain.RuntimePolicyClientBoundary,
			SupportedRuntimeModes: []domain.RuntimeMode{
				domain.RuntimeModeApprovalRequired,
				domain.RuntimeModeAutoAcceptEdits,
				domain.RuntimeModeFullAccess,
			},
			SupportedInteractionModes: []domain.InteractionMode{
				domain.InteractionModeDefault,
			},
		},
	}
}

func (a *Adapter) resolvedLaunchArgs() ([]string, error) {
	if len(a.cfg.Args) > 0 {
		combined := append([]string(nil), a.cfg.Args...)
		if strings.TrimSpace(a.cfg.LaunchArgs) != "" {
			combined = append(combined, TokenizeCLIArgs(a.cfg.LaunchArgs)...)
		}
		return ValidateLaunchArgs(combined)
	}
	return ResolveLaunchArgs(a.cfg.LaunchArgs)
}

func (a *Adapter) baseEnv() []string {
	return mergeEnv(os.Environ(), a.cfg.Env)
}

func (a *Adapter) Probe(ctx context.Context) provider.ProbeResult {
	fallback := provider.MergeModelCatalog([]provider.ModelInfo{DefaultModelInfo()}, nil, a.cfg.Models)
	res := provider.ProbeResult{
		InstanceID:   a.cfg.InstanceID,
		Driver:       DriverKind,
		DisplayName:  a.cfg.DisplayName,
		DefaultModel: resolvePiDefaultModel(fallback, a.cfg.DefaultModel),
		Models:       fallback,
		Capabilities: a.Capabilities(),
	}

	execPath, err := exec.LookPath(a.cfg.Binary)
	if err != nil {
		res.Detail = "Pi CLI (`pi`) is not installed or not on PATH. Install with `npm install -g --ignore-scripts @earendil-works/pi-coding-agent`."
		res.Error = err.Error()
		return res
	}
	res.ExecutablePath = execPath
	res.Installed = true

	env := a.baseEnv()
	version, err := ProbeVersion(ctx, execPath, env)
	if err != nil {
		res.Detail = "Pi CLI is installed but failed to determine version."
		res.Error = err.Error()
		return res
	}
	res.Version = version
	if !IsVersionSupported(version) {
		res.Detail = fmt.Sprintf("Pi %s is unsupported (requires >=0.84.3, >=1.0.0 recommended).", version)
		res.Error = res.Detail
		return res
	}

	launchArgs, err := a.resolvedLaunchArgs()
	if err != nil {
		res.Detail = err.Error()
		res.Error = err.Error()
		return res
	}

	disc, err := DiscoverViaRPC(ctx, execPath, launchArgs, env, "")
	if err != nil {
		res.Available = true
		res.Detail = "Pi is available, but model and command discovery failed. The live session will retry startup."
		return res
	}

	merged := provider.MergeModelCatalog(append([]provider.ModelInfo{DefaultModelInfo()}, disc.Models...), nil, a.cfg.Models)
	res.Models = merged
	res.DefaultModel = resolvePiDefaultModel(merged, a.cfg.DefaultModel)
	res.Available = disc.Authenticated
	if disc.Detail != "" {
		res.Detail = disc.Detail
	} else if !IsVersionRecommended(version) {
		res.Detail = fmt.Sprintf("Pi %s is supported (>=1.0.0 recommended).", version)
	}
	return res
}

func (a *Adapter) DiscoverModels(ctx context.Context) (provider.ModelCatalog, error) {
	execPath, err := exec.LookPath(a.cfg.Binary)
	if err != nil {
		return provider.ModelCatalog{}, err
	}
	launchArgs, err := a.resolvedLaunchArgs()
	if err != nil {
		return provider.ModelCatalog{}, err
	}
	disc, err := DiscoverViaRPC(ctx, execPath, launchArgs, a.baseEnv(), "")
	if err != nil {
		return provider.ModelCatalog{}, err
	}
	models := provider.MergeModelCatalog(append([]provider.ModelInfo{DefaultModelInfo()}, disc.Models...), nil, a.cfg.Models)
	return provider.ModelCatalog{
		Models:       models,
		DefaultModel: resolvePiDefaultModel(models, a.cfg.DefaultModel),
		Source:       "live",
	}, nil
}

func resolvePiDefaultModel(models []provider.ModelInfo, configured string) string {
	trimmed := strings.TrimSpace(configured)
	if trimmed != "" {
		return trimmed
	}
	for _, m := range models {
		if m.IsDefault {
			return m.ID
		}
	}
	return DefaultModelSlug
}

func (a *Adapter) OpenSession(ctx context.Context, input provider.OpenSessionInput) (provider.SessionHandle, error) {
	if input.RuntimePolicy.InteractionMode == domain.InteractionModePlan {
		return nil, &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassValidationError,
			Message: "Pi does not support dedicated Plan mode",
			Err:     provider.ErrUnsupported,
		}
	}
	launchArgs, err := a.resolvedLaunchArgs()
	if err != nil {
		return nil, &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassValidationError,
			Message: err.Error(),
			Err:     provider.ErrProtocol,
		}
	}
	extPath, err := MaterializeExtension(a.cfg.CacheDir)
	if err != nil {
		return nil, &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassProviderError,
			Message: err.Error(),
			Err:     err,
		}
	}

	cwd := strings.TrimSpace(input.RuntimePolicy.Cwd)
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	now := time.Now().UTC()
	sessID := input.ProviderSessionID
	if sessID == "" {
		sessID = domain.NewProviderSessionID()
	}
	initialSessionPath := ""
	if input.InitialNativeThread != "" && sessionHeaderMatchesCwd(input.InitialNativeThread, cwd) {
		initialSessionPath = input.InitialNativeThread
	}

	s := &Session{
		adapter:            a,
		sessionID:          sessID,
		appThreadID:        input.ThreadID,
		cwd:                cwd,
		runtimePolicy:      input.RuntimePolicy,
		modelSelection:     input.ModelSelection,
		launchArgs:         launchArgs,
		extensionPath:      extPath,
		initialSessionPath: initialSessionPath,
		providerSess: domain.ProviderSession{
			ID:                 sessID,
			Driver:             DriverKind,
			ProviderInstanceID: a.cfg.InstanceID,
			Status:             domain.ProviderSessionReady,
			Cwd:                cwd,
			Model:              input.ModelSelection.Model,
			Capabilities:       a.Capabilities(),
			CreatedAt:          now,
			UpdatedAt:          now,
		},
		events:                make(chan provider.ProviderEvent, 256),
		pendingPrompts:        make(map[domain.RuntimeRequestID]*pendingPrompt),
		customAnswerFollowUps: make(map[string][]string),
		sessionApprovals:      make(map[string]struct{}),
		modelContextWindows:   make(map[string]int),
		piAsyncRuns:           make(map[string]*asyncSubagentRun),
	}
	return s, nil
}

type streamItemState struct {
	nativeItemID   string
	kind           string // "assistant_message" | "reasoning"
	messageID      domain.MessageID
	itemID         domain.TurnItemID
	nodeID         domain.NodeID
	text           string
	unflushed      string
	completed      bool
	flushScheduled bool
	published      bool
	startedAt      time.Time
}

type activeTurn struct {
	input                 provider.StartTurnInput
	providerTurn          domain.ProviderTurn
	startedAt             time.Time
	itemOrdinals          map[string]int
	nextItemOrdinal       int
	messageOrdinal        int
	streamItems           map[string]*streamItemState
	toolArgs              map[string]any
	toolStartedAt         map[string]time.Time
	commandOutputBytes    map[string]int
	interrupted           bool
	nativeAborted         bool
	sawAgentActivity      bool
	promptMayBeCmdOnly    bool
	settleProbeGen        int
	settleWhenIdle        bool
	compactionCancelled   bool
	manualCompactInFlight bool
	activeCompactionID    string
	activeCompactionStart time.Time
	activeRetry           *providerRetryState
	failure               *domain.ProviderFailure
	unreadSteers          []domain.MessageID
	reportedModel         string
	stopTreeRefs          *turnTreeRefs
	lastUsedTokens        int
}

type providerRetryState struct {
	retry     domain.ProviderRetry
	failure   domain.ProviderFailure
	startedAt time.Time
	itemID    domain.TurnItemID
	ordinal   int
}

type turnTreeRefs struct {
	nativeTurnRef *domain.ProviderRef
	leafID        string
	hasTurnRef    bool
}

type promptSend struct {
	id             string
	providerTurnID domain.ProviderTurnID
	kind           string // "turn_start" | "steer"
	messageID      domain.MessageID
	record         RPCRecord
}

type compactSend struct {
	providerTurnID domain.ProviderTurnID
	kind           string // "turn_start" | "steer"
}

type customAnswerRoute struct {
	optionLines         []string
	sentinel            string
	followUpTitlePrefix string
}

type pendingPrompt struct {
	requestID         domain.RuntimeRequestID
	nativeRequestID   string
	method            string // "select" | "confirm" | "input" | "editor"
	questionID        string
	approvalKey       string
	expiresAt         *time.Time
	timer             *time.Timer
	runtimeRequest    domain.RuntimeRequest
	customAnswerRoute *customAnswerRoute
}

type asyncSubagentRun struct {
	turn       *activeTurn
	toolCallID string
	emitted    map[string]string
}

type Session struct {
	adapter            *Adapter
	sessionID          domain.ProviderSessionID
	appThreadID        domain.ThreadID
	cwd                string
	runtimePolicy      provider.RuntimePolicy
	modelSelection     domain.ModelSelection
	launchArgs         []string
	extensionPath      string
	initialSessionPath string

	mu                    sync.Mutex
	client                *RPCClient
	providerSess          domain.ProviderSession
	providerThread        *domain.ProviderThread
	supersededFiles       map[string]struct{}
	activeTurn            *activeTurn
	tools                 *provider.ToolServer
	registrationDone      bool
	lastNativeThreadID    string
	appliedModel          string
	appliedThinking       string
	serviceTierMayBeSet   bool
	appliedSessionName    string
	baselineModel         *ReportedModel
	baselineThinking      string
	discoveredModels      []ReportedModel
	modelContextWindows   map[string]int
	contextWindow         int
	lastKnownLeaf         string
	leafCursorStale       bool
	nextPromptSeq         int64
	pendingPrompts        map[domain.RuntimeRequestID]*pendingPrompt
	customAnswerFollowUps map[string][]string
	sessionApprovals      map[string]struct{}
	pendingPromptResps    []promptSend
	pendingCompactResps   []compactSend
	nativeCompacting      bool
	heldPrompts           []promptSend
	rejectedHeldCount     int
	releasedPromptTurnID  domain.ProviderTurnID
	piAsyncRuns           map[string]*asyncSubagentRun
	latestAsyncRuns       []any
	stopRequested         bool
	unsolicitedDetected   bool
	closed                bool

	events        chan provider.ProviderEvent
	closeEventsMu sync.Mutex
	eventsClosed  bool
	pumpDone      chan struct{}
}

func (s *Session) SessionID() domain.ProviderSessionID   { return s.sessionID }
func (s *Session) InstanceID() domain.ProviderInstanceID { return s.adapter.cfg.InstanceID }
func (s *Session) Driver() domain.ProviderDriverKind     { return DriverKind }
func (s *Session) Events() <-chan provider.ProviderEvent { return s.events }

func (s *Session) ProviderSession() domain.ProviderSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.providerSess
}

func (s *Session) emit(ev provider.ProviderEvent) {
	if ev.Driver == "" {
		ev.Driver = DriverKind
	}
	if ev.ProviderSessionID == "" {
		ev.ProviderSessionID = s.sessionID
	}
	if ev.ThreadID == "" {
		ev.ThreadID = s.appThreadID
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}

	s.closeEventsMu.Lock()
	defer s.closeEventsMu.Unlock()
	if s.eventsClosed {
		return
	}
	select {
	case s.events <- ev:
	default:
		// Grow backpressure safety: block briefly rather than dropping terminal/request events.
		s.events <- ev
	}
}

func (s *Session) closeEvents() {
	s.closeEventsMu.Lock()
	defer s.closeEventsMu.Unlock()
	if !s.eventsClosed {
		s.eventsClosed = true
		close(s.events)
	}
}

func (s *Session) ensureClientLocked(sessionPath string, tools *provider.ToolServer) (*RPCClient, error) {
	if s.closed {
		return nil, provider.ErrSessionStopped
	}
	if s.client != nil {
		return s.client, nil
	}
	if tools != nil {
		s.tools = tools
	}
	args, env := BuildRPCLaunch(LaunchBuildOptions{
		LaunchArgs:    s.launchArgs,
		BaseEnv:       s.adapter.baseEnv(),
		Tools:         s.tools,
		ExtensionPath: s.extensionPath,
		SessionPath:   sessionPath,
		ThreadID:      s.appThreadID,
		RuntimeMode:   s.runtimePolicy.RuntimeMode,
	})
	client, err := StartRPCClient(RPCSpawnOptions{
		Command: s.adapter.cfg.Binary,
		Args:    args,
		Cwd:     s.cwd,
		Env:     env,
	})
	if err != nil {
		return nil, &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassTransportError,
			Message: err.Error(),
			Err:     err,
		}
	}
	s.client = client
	s.pumpDone = make(chan struct{})
	go s.runEventPump(client, s.pumpDone)
	return client, nil
}

func (s *Session) EnsureThread(ctx context.Context, input provider.EnsureThreadInput) (domain.ProviderThread, error) {
	return s.registerThread(ctx, input.ThreadID, input.ModelSelection, input.RuntimePolicy, input.Tools, nil)
}

func (s *Session) ResumeThread(ctx context.Context, input provider.ResumeThreadInput) (domain.ProviderThread, error) {
	threadID := input.ThreadID
	if threadID == "" && input.ProviderThread.AppThreadID != nil {
		threadID = *input.ProviderThread.AppThreadID
	}
	if threadID == "" {
		threadID = s.appThreadID
	}
	sel := s.modelSelection
	if input.ModelSelection != nil {
		sel = *input.ModelSelection
	}
	policy := s.runtimePolicy
	if input.RuntimePolicy != nil {
		policy = *input.RuntimePolicy
	}
	existing := input.ProviderThread
	return s.registerThread(ctx, threadID, sel, policy, input.Tools, &existing)
}

func (s *Session) registerThread(
	ctx context.Context,
	threadID domain.ThreadID,
	sel domain.ModelSelection,
	policy provider.RuntimePolicy,
	tools *provider.ToolServer,
	existing *domain.ProviderThread,
) (domain.ProviderThread, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return domain.ProviderThread{}, provider.ErrSessionStopped
	}
	if s.activeTurn != nil {
		s.mu.Unlock()
		return domain.ProviderThread{}, &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassValidationError,
			Message: "Cannot register a Pi thread while a turn is active",
			Err:     provider.ErrProtocol,
		}
	}
	if threadID != "" {
		s.appThreadID = threadID
	}
	if strings.TrimSpace(policy.Cwd) != "" {
		s.cwd = policy.Cwd
		s.providerSess.Cwd = policy.Cwd
	}
	if policy.RuntimeMode != "" {
		s.runtimePolicy = policy
	}
	resumeID := ""
	if existing != nil && existing.NativeThreadRef != nil {
		resumeID = existing.NativeThreadRef.NativeID
	}
	spawnPath := s.initialSessionPath
	if spawnPath == "" && resumeID != "" && sessionHeaderMatchesCwd(resumeID, s.cwd) {
		spawnPath = resumeID
	}
	needsNewSession := resumeID == "" && s.registrationDone
	s.registrationDone = true
	client, err := s.ensureClientLocked(spawnPath, tools)
	cwd := s.cwd
	sessionTimeout := s.adapter.cfg.SessionTimeout
	reqTimeout := s.adapter.cfg.RequestTimeout
	s.mu.Unlock()
	if err != nil {
		return domain.ProviderThread{}, err
	}

	stateData, err := client.Request(ctx, RPCRecord{"type": "get_state"}, sessionTimeout)
	if err != nil {
		return domain.ProviderThread{}, wrapPiError(err)
	}
	liveSessionFile := recordString(stateData, "sessionFile")
	alreadyOnResume := resumeID != "" && liveSessionFile != "" &&
		resolvePathInCwd(cwd, liveSessionFile) == resolvePathInCwd(cwd, resumeID)

	if !alreadyOnResume && (resumeID != "" || needsNewSession) {
		s.mu.Lock()
		if resumeID != "" {
			s.lastNativeThreadID = resumeID
		}
		s.providerThread = nil
		s.appliedModel = ""
		s.appliedThinking = ""
		s.appliedSessionName = ""
		s.baselineModel = nil
		s.baselineThinking = ""
		s.contextWindow = 0
		s.mu.Unlock()

		var switchResult any
		if resumeID != "" {
			sessionPath := resumeID
			if !sessionHeaderMatchesCwd(resumeID, cwd) {
				forked, ferr := s.forkSessionIntoCwd(ctx, resumeID, forkBoundary{Kind: boundaryNothing}, existing.CreatedAt)
				if ferr != nil {
					return domain.ProviderThread{}, ferr
				}
				sessionPath = forked
			}
			switchResult, err = client.Request(ctx, RPCRecord{
				"type":        "switch_session",
				"sessionPath": sessionPath,
			}, sessionTimeout)
		} else {
			switchResult, err = client.Request(ctx, RPCRecord{"type": "new_session"}, sessionTimeout)
		}
		if err != nil {
			return domain.ProviderThread{}, wrapPiError(err)
		}
		if recordBool(switchResult, "cancelled") {
			return domain.ProviderThread{}, &provider.AdapterError{
				Driver:  DriverKind,
				Class:   domain.FailureClassProviderError,
				Message: "A Pi extension cancelled the session switch",
				Err:     provider.ErrProtocol,
			}
		}
		stateData, err = client.Request(ctx, RPCRecord{"type": "get_state"}, reqTimeout)
		if err != nil {
			return domain.ProviderThread{}, wrapPiError(err)
		}
	}

	modelsData, _ := client.Request(ctx, RPCRecord{"type": "get_available_models"}, reqTimeout)
	entriesData, entriesErr := client.Request(ctx, RPCRecord{"type": "get_entries"}, reqTimeout)

	nativeID := recordString(stateData, "sessionFile")
	if nativeID == "" {
		return domain.ProviderThread{}, &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassProviderError,
			Message: "get_state returned no persisted sessionFile",
			Err:     provider.ErrProtocol,
		}
	}

	now := time.Now().UTC()
	s.mu.Lock()
	if needsNewSession && nativeID == s.lastNativeThreadID {
		s.mu.Unlock()
		return domain.ProviderThread{}, &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassProviderError,
			Message: "Pi did not create a distinct session file",
			Err:     provider.ErrProtocol,
		}
	}
	s.lastNativeThreadID = nativeID
	s.recordDiscoveredModelsLocked(modelsData)
	s.contextWindow = s.rememberModelContextWindowLocked(recordField(stateData, "model"))
	if s.baselineModel == nil && s.appliedModel == "" {
		stateModel := recordField(stateData, "model")
		prov := recordString(stateModel, "provider")
		mid := recordString(stateModel, "id")
		if prov != "" && mid != "" {
			s.baselineModel = &ReportedModel{Provider: prov, ModelID: mid}
		}
	}
	if s.baselineThinking == "" && s.appliedThinking == "" {
		s.baselineThinking = recordString(stateData, "thinkingLevel")
		s.appliedThinking = s.baselineThinking
	}
	if entriesErr == nil {
		s.lastKnownLeaf = recordString(entriesData, "leafId")
		s.leafCursorStale = false
	} else {
		s.leafCursorStale = true
	}

	appTID := threadID
	sessID := s.sessionID
	var pt domain.ProviderThread
	if existing != nil {
		pt = *existing
		pt.ProviderSessionID = &sessID
		pt.NativeThreadRef = strongRef(nativeID)
		if needsNewSession {
			pt.NativeConversationHeadRef = nil
			pt.ContextUsage = nil
		}
		pt.Status = domain.ProviderThreadIdle
		pt.UpdatedAt = now
	} else {
		pt = domain.ProviderThread{
			ID:                 domain.NewProviderThreadID(),
			Driver:             DriverKind,
			ProviderInstanceID: s.adapter.cfg.InstanceID,
			ProviderSessionID:  &sessID,
			AppThreadID:        &appTID,
			NativeThreadRef:    strongRef(nativeID),
			Status:             domain.ProviderThreadIdle,
			CreatedAt:          now,
			UpdatedAt:          now,
		}
	}
	ptCopy := pt
	s.providerThread = &ptCopy
	s.supersededFiles = make(map[string]struct{})
	s.mu.Unlock()

	s.emit(provider.ProviderEvent{
		Type:             provider.EventThreadUpdated,
		ProviderThreadID: &pt.ID,
		ProviderThread:   &pt,
	})
	return pt, nil
}

func (s *Session) recordDiscoveredModelsLocked(modelsData any) {
	rawModels, ok := recordField(modelsData, "models").([]any)
	if !ok {
		return
	}
	reported := make([]ReportedModel, 0, len(rawModels))
	for _, entry := range rawModels {
		s.rememberModelContextWindowLocked(entry)
		prov := recordString(entry, "provider")
		id := recordString(entry, "id")
		if prov != "" && id != "" {
			reported = append(reported, ReportedModel{Provider: prov, ModelID: id})
		}
	}
	s.discoveredModels = reported
}

func (s *Session) rememberModelContextWindowLocked(model any) int {
	prov := recordString(model, "provider")
	id := recordString(model, "id")
	cw, ok := recordInt(model, "contextWindow")
	if prov != "" && id != "" && ok && cw > 0 {
		s.modelContextWindows[prov+"/"+id] = cw
		return cw
	}
	if ok && cw > 0 {
		return cw
	}
	return 0
}

func (s *Session) applySelection(ctx context.Context, client *RPCClient, sel domain.ModelSelection) error {
	s.mu.Lock()
	reqTimeout := s.adapter.cfg.RequestTimeout
	appliedModel := s.appliedModel
	appliedThinking := s.appliedThinking
	baselineModel := s.baselineModel
	baselineThinking := s.baselineThinking
	serviceTierMayBeSet := s.serviceTierMayBeSet
	discovered := append([]ReportedModel(nil), s.discoveredModels...)
	s.mu.Unlock()

	targetModel := strings.TrimSpace(sel.Model)
	if targetModel == "" {
		targetModel = DefaultModelSlug
	}
	thinking := optionString(sel.Options, "thinking")
	if thinking == "" {
		thinking = optionString(sel.Options, "effort")
	}
	if thinking == "" {
		thinking = optionString(sel.Options, "reasoningEffort")
	}

	modelCached := targetModel != DefaultModelSlug && targetModel == appliedModel
	modelDrifted := false
	if modelCached || (thinking != "" && thinking == appliedThinking) {
		stateData, err := client.Request(ctx, RPCRecord{"type": "get_state"}, reqTimeout)
		if err != nil {
			return wrapPiError(err)
		}
		stateModel := recordField(stateData, "model")
		piModel := recordString(stateModel, "provider") + "/" + recordString(stateModel, "id")
		modelDrifted = modelCached && piModel != appliedModel
		appliedThinking = recordString(stateData, "thinkingLevel")
		s.mu.Lock()
		s.appliedThinking = appliedThinking
		s.mu.Unlock()
	}

	if targetModel == DefaultModelSlug {
		if appliedModel != "" && baselineModel != nil {
			restored, err := client.Request(ctx, RPCRecord{
				"type":     "set_model",
				"provider": baselineModel.Provider,
				"modelId":  baselineModel.ModelID,
			}, reqTimeout)
			if err != nil {
				return wrapPiError(err)
			}
			now := time.Now().UTC()
			s.mu.Lock()
			s.appliedThinking = ""
			appliedThinking = ""
			s.contextWindow = s.rememberModelContextWindowLocked(restored)
			s.appliedModel = ""
			s.providerSess.Model = DefaultModelSlug
			s.providerSess.UpdatedAt = now
			sessCopy := s.providerSess
			s.mu.Unlock()
			s.emit(provider.ProviderEvent{
				Type:            provider.EventSessionUpdated,
				ProviderSession: &sessCopy,
			})
		}
		if thinking == "" && baselineThinking != "" && appliedThinking != baselineThinking {
			if _, err := client.Request(ctx, RPCRecord{
				"type":  "set_thinking_level",
				"level": baselineThinking,
			}, reqTimeout); err != nil {
				return wrapPiError(err)
			}
			s.mu.Lock()
			s.appliedThinking = baselineThinking
			s.mu.Unlock()
		}
	} else if modelDrifted || targetModel != appliedModel {
		if _, found := FindReportedModel(targetModel, discovered); !found {
			if modelsData, err := client.Request(ctx, RPCRecord{"type": "get_available_models"}, reqTimeout); err == nil {
				s.mu.Lock()
				s.recordDiscoveredModelsLocked(modelsData)
				discovered = append([]ReportedModel(nil), s.discoveredModels...)
				s.mu.Unlock()
			}
		}
		prov, modelID, ok := ResolveModelSlug(targetModel, discovered)
		if !ok {
			return &provider.AdapterError{
				Driver:  DriverKind,
				Class:   domain.FailureClassValidationError,
				Message: fmt.Sprintf("Pi model '%s' must use provider/model format", targetModel),
				Err:     provider.ErrProtocol,
			}
		}
		selectedModel, err := client.Request(ctx, RPCRecord{
			"type":     "set_model",
			"provider": prov,
			"modelId":  modelID,
		}, reqTimeout)
		if err != nil {
			return wrapPiError(err)
		}
		now := time.Now().UTC()
		s.mu.Lock()
		s.appliedThinking = ""
		appliedThinking = ""
		s.contextWindow = s.rememberModelContextWindowLocked(selectedModel)
		s.appliedModel = targetModel
		s.providerSess.Model = targetModel
		s.providerSess.UpdatedAt = now
		sessCopy := s.providerSess
		s.mu.Unlock()
		s.emit(provider.ProviderEvent{
			Type:            provider.EventSessionUpdated,
			ProviderSession: &sessCopy,
		})
	}

	if thinking != "" && thinking != appliedThinking && IsThinkingLevel(thinking) {
		if _, err := client.Request(ctx, RPCRecord{
			"type":  "set_thinking_level",
			"level": thinking,
		}, reqTimeout); err != nil {
			return wrapPiError(err)
		}
		s.mu.Lock()
		s.appliedThinking = thinking
		s.mu.Unlock()
	}

	requestedTier := optionString(sel.Options, "serviceTier")
	serviceTier := ""
	if requestedTier != "" && requestedTier != StandardServiceTier {
		serviceTier = requestedTier
	}
	if serviceTier != "" || serviceTierMayBeSet {
		s.mu.Lock()
		s.serviceTierMayBeSet = true
		s.mu.Unlock()
		msg := "/" + ServiceTierCommand
		if serviceTier != "" {
			msg += " " + serviceTier
		}
		res, err := client.Request(ctx, RPCRecord{
			"type":    "prompt",
			"message": msg,
		}, reqTimeout)
		if err != nil {
			return wrapPiError(err)
		}
		if disp := recordString(res, "disposition"); disp != "" && disp != "handled" {
			return &provider.AdapterError{
				Driver:  DriverKind,
				Class:   domain.FailureClassProviderError,
				Message: "T3 Code's Pi extension did not apply the service tier",
				Err:     provider.ErrProtocol,
			}
		}
		s.mu.Lock()
		s.serviceTierMayBeSet = serviceTier != ""
		s.mu.Unlock()
	}
	return nil
}

type promptPayload struct {
	message string
	images  []map[string]any
}

func buildPromptPayload(msg provider.TurnMessage, notes []provider.AppContextNote) (promptPayload, error) {
	directImages, attachmentNotes := provider.SplitAttachments(msg.Attachments, provider.IsImageAttachment)
	var sections []string
	for _, note := range notes {
		if trimmed := strings.TrimSpace(note.Text); trimmed != "" {
			sections = append(sections, trimmed)
		}
	}
	if strings.TrimSpace(msg.Text) != "" {
		sections = append(sections, msg.Text)
	}
	sections = append(sections, attachmentNotes...)

	images := make([]map[string]any, 0, len(directImages))
	for _, att := range directImages {
		data, err := provider.ReadAttachment(att)
		if err != nil {
			return promptPayload{}, err
		}
		mimeType := ImageMIMETypeFromBytes(data)
		if mimeType == "" {
			mimeType = att.MimeType
		}
		if mimeType == "" {
			mimeType = "image/png"
		}
		images = append(images, map[string]any{
			"type":     "image",
			"data":     base64.StdEncoding.EncodeToString(data),
			"mimeType": mimeType,
		})
	}
	return promptPayload{
		message: strings.Join(sections, "\n\n"),
		images:  images,
	}, nil
}

func (s *Session) StartTurn(ctx context.Context, input provider.StartTurnInput) error {
	s.mu.Lock()
	if s.closed || s.stopRequested {
		s.mu.Unlock()
		return provider.ErrSessionStopped
	}
	if s.providerThread == nil || s.client == nil {
		s.mu.Unlock()
		return &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassValidationError,
			Message: "Pi session has no registered thread",
			Err:     provider.ErrProtocol,
		}
	}
	if s.activeTurn != nil {
		s.mu.Unlock()
		return &provider.AdapterError{
			Driver:  DriverKind,
			Code:    "previous_turn_active",
			Class:   domain.FailureClassValidationError,
			Message: fmt.Sprintf("Pi provider thread %s already has an active turn", input.ProviderThread.ID),
			Err:     provider.ErrThreadInUse,
		}
	}
	if !s.isLiveSessionLocked(input.ProviderThread.NativeThreadRef) {
		s.mu.Unlock()
		return &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassValidationError,
			Message: "Pi turn requested for a different native session",
			Err:     provider.ErrProtocol,
		}
	}
	client := s.client
	appliedName := s.appliedSessionName
	reqTimeout := s.adapter.cfg.RequestTimeout
	s.mu.Unlock()

	if err := s.applySelection(ctx, client, input.ModelSelection); err != nil {
		return err
	}
	if title := strings.TrimSpace(input.AppThread.Title); title != "" && title != appliedName {
		if _, err := client.Request(ctx, RPCRecord{
			"type": "set_session_name",
			"name": title,
		}, reqTimeout); err == nil {
			s.mu.Lock()
			s.appliedSessionName = title
			s.mu.Unlock()
		}
	}

	compactCmd, isCompact := ParseCompactCommand(input.Message.Text)
	var payload promptPayload
	if !isCompact {
		var err error
		payload, err = buildPromptPayload(input.Message, input.AppContext)
		if err != nil {
			return &provider.AdapterError{
				Driver:  DriverKind,
				Class:   domain.FailureClassValidationError,
				Message: err.Error(),
				Err:     err,
			}
		}
	}

	now := time.Now().UTC()
	syntheticTurnID := fmt.Sprintf("%s:attempt:%s", input.ProviderThread.ID, input.AttemptID)
	attemptID := input.AttemptID
	pturnID := domain.NewProviderTurnID()

	s.mu.Lock()
	if s.closed || s.stopRequested || s.providerThread == nil || s.activeTurn != nil {
		s.mu.Unlock()
		return &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassProviderError,
			Message: "Pi turn ownership changed before it could start",
			Err:     provider.ErrProtocol,
		}
	}
	var nativeThreadRef *domain.ProviderRef
	if s.providerThread.NativeThreadRef != nil {
		refCopy := *s.providerThread.NativeThreadRef
		nativeThreadRef = &refCopy
	}
	pturn := domain.ProviderTurn{
		ID:               pturnID,
		ProviderThreadID: input.ProviderThread.ID,
		NodeID:           input.RootNodeID,
		RunAttemptID:     &attemptID,
		NativeTurnRef:    weakRef(syntheticTurnID),
		NativeThreadRef:  nativeThreadRef,
		Ordinal:          input.ProviderTurnOrdinal,
		Status:           domain.ProviderTurnRunning,
		StartedAt:        &now,
	}
	turn := &activeTurn{
		input:                 input,
		providerTurn:          pturn,
		startedAt:             now,
		itemOrdinals:          make(map[string]int),
		nextItemOrdinal:       input.ProviderTurnOrdinal*100 + 1,
		streamItems:           make(map[string]*streamItemState),
		toolArgs:              make(map[string]any),
		toolStartedAt:         make(map[string]time.Time),
		commandOutputBytes:    make(map[string]int),
		promptMayBeCmdOnly:    isCompact || strings.HasPrefix(strings.TrimLeft(payload.message, " \t\r\n"), "/"),
		manualCompactInFlight: isCompact,
	}
	s.activeTurn = turn
	s.providerThread.Status = domain.ProviderThreadActive
	if s.providerThread.FirstRunOrdinal == nil {
		ord := input.RunOrdinal
		s.providerThread.FirstRunOrdinal = &ord
	}
	ord := input.RunOrdinal
	s.providerThread.LastRunOrdinal = &ord
	s.providerThread.UpdatedAt = now
	threadCopy := *s.providerThread
	s.providerSess.Status = domain.ProviderSessionRunning
	s.providerSess.LastError = ""
	s.providerSess.UpdatedAt = now
	sessCopy := s.providerSess

	var sendErr error
	if isCompact {
		sendErr = client.Send(compactRPCRecord(compactCmd))
		if sendErr == nil {
			s.pendingCompactResps = append(s.pendingCompactResps, compactSend{
				providerTurnID: pturnID,
				kind:           "turn_start",
			})
		}
	} else {
		rec := RPCRecord{
			"type":              "prompt",
			"message":           payload.message,
			"streamingBehavior": "steer",
		}
		if len(payload.images) > 0 {
			rec["images"] = payload.images
		}
		sendErr = s.sendPromptLocked(client, promptSend{
			providerTurnID: pturnID,
			kind:           "turn_start",
			record:         rec,
		})
	}
	if sendErr != nil {
		s.activeTurn = nil
		s.mu.Unlock()
		return wrapPiError(sendErr)
	}
	s.mu.Unlock()

	runID := input.RunID
	s.emit(provider.ProviderEvent{
		Type:             provider.EventTurnStarted,
		RunID:            &runID,
		ProviderThreadID: &threadCopy.ID,
		ProviderTurnID:   &pturn.ID,
		ProviderTurn:     &pturn,
	})
	s.emit(provider.ProviderEvent{
		Type:             provider.EventThreadUpdated,
		RunID:            &runID,
		ProviderThreadID: &threadCopy.ID,
		ProviderThread:   &threadCopy,
	})
	s.emit(provider.ProviderEvent{
		Type:            provider.EventSessionUpdated,
		RunID:           &runID,
		ProviderSession: &sessCopy,
	})
	return nil
}

func (s *Session) sendPromptLocked(client *RPCClient, ps promptSend) error {
	if s.nativeCompacting {
		s.heldPrompts = append(s.heldPrompts, ps)
		return nil
	}
	id := fmt.Sprintf("t3-prompt-%d", s.nextPromptSeq)
	s.nextPromptSeq++
	ps.id = id
	rec := make(RPCRecord, len(ps.record)+1)
	for k, v := range ps.record {
		rec[k] = v
	}
	rec["id"] = id
	if err := client.Send(rec); err != nil {
		return err
	}
	s.pendingPromptResps = append(s.pendingPromptResps, ps)
	return nil
}

func (s *Session) SteerTurn(_ context.Context, input provider.SteerTurnInput) error {
	compactCmd, isCompact := ParseCompactCommand(input.Message.Text)
	var payload promptPayload
	if !isCompact {
		var err error
		payload, err = buildPromptPayload(input.Message, input.AppContext)
		if err != nil {
			return err
		}
	}

	s.mu.Lock()
	turn := s.activeTurn
	client := s.client
	if turn == nil || client == nil || turn.providerTurn.ID != input.ProviderTurnID {
		s.mu.Unlock()
		return &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassValidationError,
			Message: fmt.Sprintf("Pi turn %s is not active", input.ProviderTurnID),
			Err:     provider.ErrProtocol,
		}
	}
	var err error
	if isCompact {
		turn.manualCompactInFlight = true
		err = client.Send(compactRPCRecord(compactCmd))
		if err == nil {
			s.pendingCompactResps = append(s.pendingCompactResps, compactSend{
				providerTurnID: turn.providerTurn.ID,
				kind:           "steer",
			})
		}
	} else {
		rec := RPCRecord{
			"type":              "prompt",
			"message":           payload.message,
			"streamingBehavior": "steer",
		}
		if len(payload.images) > 0 {
			rec["images"] = payload.images
		}
		err = s.sendPromptLocked(client, promptSend{
			providerTurnID: turn.providerTurn.ID,
			kind:           "steer",
			messageID:      input.Message.MessageID,
			record:         rec,
		})
	}
	if err == nil {
		turn.settleProbeGen++
	}
	s.mu.Unlock()
	if err != nil {
		return wrapPiError(err)
	}
	return nil
}

func (s *Session) InterruptTurn(ctx context.Context, input provider.InterruptTurnInput) error {
	s.mu.Lock()
	turn := s.activeTurn
	client := s.client
	if turn == nil && input.RequestRuntimeRestart {
		s.mu.Unlock()
		return nil
	}
	if turn == nil || client == nil || turn.providerTurn.ID != input.ProviderTurnID {
		s.mu.Unlock()
		return &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassValidationError,
			Message: fmt.Sprintf("Pi turn %s is not active", input.ProviderTurnID),
			Err:     provider.ErrProtocol,
		}
	}
	turn.interrupted = true
	mustTerminate := input.RequestRuntimeRestart ||
		turn.settleWhenIdle ||
		turn.activeCompactionID != "" ||
		turn.manualCompactInFlight ||
		s.nativeCompacting
	reqTimeout := s.adapter.cfg.RequestTimeout
	s.mu.Unlock()

	if mustTerminate {
		s.mu.Lock()
		s.stopRequested = true
		s.mu.Unlock()
		if input.RequestRuntimeRestart && !turn.settleWhenIdle {
			_, _ = client.Request(ctx, RPCRecord{"type": "clear_queue"}, 2*time.Second)
			_, _ = client.Request(ctx, RPCRecord{"type": "abort"}, 2*time.Second)
		}
		liveState, _ := client.Request(ctx, RPCRecord{"type": "get_state"}, 2*time.Second)
		refs := s.captureTurnTreeRefs(ctx, client, 2*time.Second)
		s.mu.Lock()
		if s.activeTurn == turn {
			turn.settleProbeGen++
			s.adoptLiveSessionFileLocked(liveState)
			if turn.stopTreeRefs == nil {
				turn.stopTreeRefs = refs
			}
		}
		s.mu.Unlock()
		client.Terminate()
		return nil
	}

	_, _ = client.Request(ctx, RPCRecord{"type": "clear_queue"}, 2*time.Second)
	if _, err := client.Request(ctx, RPCRecord{"type": "abort"}, reqTimeout); err != nil {
		s.mu.Lock()
		turn.interrupted = false
		s.mu.Unlock()
		return wrapPiError(err)
	}
	return nil
}

func (s *Session) RespondToRuntimeRequest(_ context.Context, input provider.RespondToRequestInput) error {
	now := time.Now().UTC()
	s.mu.Lock()
	pending, ok := s.pendingPrompts[input.RequestID]
	client := s.client
	if !ok || client == nil {
		s.mu.Unlock()
		return &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassValidationError,
			Message: fmt.Sprintf("No pending Pi extension request %s", input.RequestID),
			Err:     provider.ErrProtocol,
		}
	}
	if pending.expiresAt != nil && !now.Before(*pending.expiresAt) {
		delete(s.pendingPrompts, input.RequestID)
		s.mu.Unlock()
		s.cancelPrompt(client, pending, now)
		return &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassValidationError,
			Message: fmt.Sprintf("Pi extension request %s has expired", input.RequestID),
			Err:     provider.ErrProtocol,
		}
	}
	respFields := buildUIResponse(pending, input.Decision, input.Answers)
	if route := pending.customAnswerRoute; route != nil {
		if val, ok := respFields["value"].(string); ok && strings.TrimSpace(val) != "" && !containsString(route.optionLines, val) {
			s.customAnswerFollowUps[route.followUpTitlePrefix] = append(s.customAnswerFollowUps[route.followUpTitlePrefix], val)
			respFields = RPCRecord{"value": route.sentinel}
		}
	}
	wire := RPCRecord{
		"type": "extension_ui_response",
		"id":   pending.nativeRequestID,
	}
	for k, v := range respFields {
		wire[k] = v
	}
	if err := client.Send(wire); err != nil {
		s.mu.Unlock()
		return wrapPiError(err)
	}
	delete(s.pendingPrompts, input.RequestID)
	if pending.timer != nil {
		pending.timer.Stop()
	}
	if pending.method == "confirm" && input.Decision != nil && *input.Decision == domain.ApprovalAcceptForSession {
		s.sessionApprovals[pending.approvalKey] = struct{}{}
	}
	reqCopy := pending.runtimeRequest
	reqCopy.Status = domain.RuntimeRequestResolved
	reqCopy.Decision = input.Decision
	reqCopy.Answers = input.Answers
	reqCopy.ResolvedAt = &now
	var pThreadID *domain.ProviderThreadID
	if s.providerThread != nil {
		id := s.providerThread.ID
		pThreadID = &id
	}
	s.mu.Unlock()

	s.emit(provider.ProviderEvent{
		Type:             provider.EventRuntimeRequestUpdate,
		RunID:            reqCopy.RunID,
		ProviderThreadID: pThreadID,
		ProviderTurnID:   reqCopy.ProviderTurnID,
		RuntimeRequest:   &reqCopy,
	})
	return nil
}

func (s *Session) ReadThreadSnapshot(ctx context.Context, providerThread domain.ProviderThread) (provider.ThreadSnapshot, error) {
	s.mu.Lock()
	client := s.client
	bound := s.providerThread
	reqTimeout := s.adapter.cfg.RequestTimeout
	s.mu.Unlock()

	wanted := ""
	if providerThread.NativeThreadRef != nil {
		wanted = providerThread.NativeThreadRef.NativeID
	}
	boundID := ""
	if bound != nil && bound.NativeThreadRef != nil {
		boundID = bound.NativeThreadRef.NativeID
	}
	if client == nil || bound == nil || wanted == "" || boundID != wanted {
		return provider.ThreadSnapshot{}, &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassValidationError,
			Message: "Pi snapshot requested for a thread this session does not host",
			Err:     provider.ErrProtocol,
		}
	}

	messagesData, err := client.Request(ctx, RPCRecord{"type": "get_messages"}, reqTimeout)
	if err != nil {
		return provider.ThreadSnapshot{}, wrapPiError(err)
	}
	rawMessages, _ := recordField(messagesData, "messages").([]any)
	threadID := s.appThreadID
	if bound.AppThreadID != nil {
		threadID = *bound.AppThreadID
	}
	messages := make([]domain.ConversationMessage, 0, len(rawMessages))
	for _, raw := range rawMessages {
		role := recordString(raw, "role")
		if role != "user" && role != "assistant" {
			continue
		}
		text := contentText(recordField(raw, "content"))
		if text == "" {
			continue
		}
		at := bound.CreatedAt
		if ts, ok := recordNumber(raw, "timestamp"); ok && ts > 0 {
			at = time.UnixMilli(int64(ts)).UTC()
		}
		msgRole := domain.MessageRoleUser
		createdBy := domain.ActorUser
		if role == "assistant" {
			msgRole = domain.MessageRoleAssistant
			createdBy = domain.ActorAgent
		}
		messages = append(messages, domain.ConversationMessage{
			ID:             domain.NewMessageID(),
			ThreadID:       threadID,
			Role:           msgRole,
			Text:           text,
			Streaming:      false,
			CreatedBy:      createdBy,
			CreationSource: domain.CreationSourceProvider,
			CreatedAt:      at,
			UpdatedAt:      at,
		})
	}
	return provider.ThreadSnapshot{
		ProviderThread: *bound,
		Messages:       messages,
	}, nil
}

func (s *Session) RollbackThread(ctx context.Context, input provider.RollbackThreadInput) (provider.ThreadSnapshot, error) {
	s.mu.Lock()
	if s.providerThread == nil && input.ProviderThread.NativeThreadRef != nil && input.ProviderThread.NativeThreadRef.NativeID != "" {
		s.mu.Unlock()
		if _, err := s.ResumeThread(ctx, provider.ResumeThreadInput{
			ProviderThread: input.ProviderThread,
			Tools:          input.Tools,
		}); err != nil {
			return provider.ThreadSnapshot{}, err
		}
		s.mu.Lock()
	}
	if s.providerThread == nil || s.client == nil {
		s.mu.Unlock()
		return provider.ThreadSnapshot{}, &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassValidationError,
			Message: "Pi session has no registered thread",
			Err:     provider.ErrProtocol,
		}
	}
	if s.activeTurn != nil {
		s.mu.Unlock()
		return provider.ThreadSnapshot{}, &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassValidationError,
			Message: "Cannot roll back while a Pi turn is active",
			Err:     provider.ErrProtocol,
		}
	}
	client := s.client
	currentFile := ""
	if s.providerThread.NativeThreadRef != nil {
		currentFile = s.providerThread.NativeThreadRef.NativeID
	}
	cwd := s.cwd
	sessionTimeout := s.adapter.cfg.SessionTimeout
	reqTimeout := s.adapter.cfg.RequestTimeout
	s.mu.Unlock()

	targetFile := ""
	if input.Target.Type == "provider_turn" && input.Target.ProviderTurn != nil && input.Target.ProviderTurn.NativeThreadRef != nil {
		targetFile = input.Target.ProviderTurn.NativeThreadRef.NativeID
	}
	boundary := resolveForkBoundary(input.Target, input.ProviderThreadTurns, "")
	sourceFile := targetFile
	if sourceFile == "" && boundary.Turn != nil && boundary.Turn.NativeThreadRef != nil {
		sourceFile = boundary.Turn.NativeThreadRef.NativeID
	}
	if sourceFile != "" && resolvePathInCwd(cwd, sourceFile) != resolvePathInCwd(cwd, currentFile) {
		switchRes, err := client.Request(ctx, RPCRecord{
			"type":        "switch_session",
			"sessionPath": sourceFile,
		}, sessionTimeout)
		if err != nil {
			return provider.ThreadSnapshot{}, wrapPiError(err)
		}
		if recordBool(switchRes, "cancelled") {
			return provider.ThreadSnapshot{}, &provider.AdapterError{
				Driver:  DriverKind,
				Class:   domain.FailureClassProviderError,
				Message: "A Pi extension cancelled the session switch",
				Err:     provider.ErrProtocol,
			}
		}
	}

	if boundary.Kind == boundaryNothing && (sourceFile == "" || resolvePathInCwd(cwd, sourceFile) == resolvePathInCwd(cwd, currentFile)) {
		s.mu.Lock()
		pt := *s.providerThread
		s.mu.Unlock()
		return provider.ThreadSnapshot{ProviderThread: pt}, nil
	}

	forkEntryID := boundary.EntryID
	if boundary.Kind == boundaryUncaptured {
		entriesData, err := client.Request(ctx, RPCRecord{"type": "get_entries"}, reqTimeout)
		if err != nil {
			return provider.ThreadSnapshot{}, wrapPiError(err)
		}
		listing := parseSessionListing(entriesData)
		forkEntryID = findUncapturedForkEntry(listing, boundary, input.ProviderThread.CreatedAt)
		if forkEntryID == "" {
			return provider.ThreadSnapshot{}, &provider.AdapterError{
				Driver:  DriverKind,
				Class:   domain.FailureClassProviderError,
				Message: fmt.Sprintf("Pi turn %d has no captured session-tree entry and none was found in the session tree", boundary.Turn.Ordinal),
				Err:     provider.ErrProtocol,
			}
		}
	}

	if forkEntryID != "" {
		forkRes, err := client.Request(ctx, RPCRecord{
			"type":    "fork",
			"entryId": forkEntryID,
		}, sessionTimeout)
		if err != nil {
			return provider.ThreadSnapshot{}, wrapPiError(err)
		}
		if recordBool(forkRes, "cancelled") {
			return provider.ThreadSnapshot{}, &provider.AdapterError{
				Driver:  DriverKind,
				Class:   domain.FailureClassProviderError,
				Message: "A Pi extension cancelled the session fork",
				Err:     provider.ErrProtocol,
			}
		}
	}

	forkState, err := client.Request(ctx, RPCRecord{"type": "get_state"}, reqTimeout)
	if err != nil {
		return provider.ThreadSnapshot{}, wrapPiError(err)
	}
	forkSessionFile := recordString(forkState, "sessionFile")
	if forkSessionFile == "" {
		return provider.ThreadSnapshot{}, &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassProviderError,
			Message: "Pi fork did not return a persisted session file",
			Err:     provider.ErrProtocol,
		}
	}
	entriesData, entriesErr := client.Request(ctx, RPCRecord{"type": "get_entries"}, reqTimeout)
	leafID := recordString(entriesData, "leafId")

	now := time.Now().UTC()
	s.mu.Lock()
	s.lastNativeThreadID = forkSessionFile
	s.appliedModel = ""
	s.appliedThinking = ""
	s.appliedSessionName = ""
	s.lastKnownLeaf = leafID
	s.leafCursorStale = entriesErr != nil
	s.providerThread.NativeThreadRef = strongRef(forkSessionFile)
	if leafID != "" {
		s.providerThread.NativeConversationHeadRef = strongRef(leafID)
	} else {
		s.providerThread.NativeConversationHeadRef = nil
	}
	s.providerThread.Status = domain.ProviderThreadIdle
	s.providerThread.UpdatedAt = now
	pt := *s.providerThread
	s.mu.Unlock()

	s.emit(provider.ProviderEvent{
		Type:             provider.EventThreadUpdated,
		ProviderThreadID: &pt.ID,
		ProviderThread:   &pt,
	})
	return provider.ThreadSnapshot{ProviderThread: pt}, nil
}

func (s *Session) ForkThread(ctx context.Context, input provider.ForkThreadInput) (domain.ProviderThread, error) {
	s.mu.Lock()
	if s.activeTurn != nil {
		s.mu.Unlock()
		return domain.ProviderThread{}, &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassValidationError,
			Message: "Cannot fork while a Pi turn is active",
			Err:     provider.ErrProtocol,
		}
	}
	s.mu.Unlock()

	source := input.SourceProviderThread
	if source.NativeThreadRef == nil || source.NativeThreadRef.NativeID == "" {
		return domain.ProviderThread{}, &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassValidationError,
			Message: "Pi fork source has no session file",
			Err:     provider.ErrProtocol,
		}
	}
	currentFile := source.NativeThreadRef.NativeID

	var targetTurn *domain.ProviderTurn
	if input.ProviderTurnID != nil {
		for i := range input.SourceProviderTurns {
			t := input.SourceProviderTurns[i]
			if t.ProviderThreadID == source.ID && t.ID == *input.ProviderTurnID {
				tCopy := t
				targetTurn = &tCopy
				break
			}
		}
		if targetTurn == nil {
			return domain.ProviderThread{}, &provider.AdapterError{
				Driver:  DriverKind,
				Class:   domain.FailureClassValidationError,
				Message: "Pi fork target turn is missing",
				Err:     provider.ErrProtocol,
			}
		}
	}

	boundary := forkBoundary{Kind: boundaryNothing}
	targetFile := ""
	if targetTurn != nil {
		if targetTurn.NativeThreadRef != nil {
			targetFile = targetTurn.NativeThreadRef.NativeID
		}
		boundary = resolveForkBoundary(provider.RollbackTarget{
			Type:         "provider_turn",
			ProviderTurn: targetTurn,
		}, input.SourceProviderTurns, targetFile)
	}
	sourceFile := targetFile
	if sourceFile == "" && boundary.Turn != nil && boundary.Turn.NativeThreadRef != nil {
		sourceFile = boundary.Turn.NativeThreadRef.NativeID
	}
	if sourceFile == "" {
		sourceFile = currentFile
	}

	forkedFile, err := s.forkSessionIntoCwd(ctx, sourceFile, boundary, source.CreatedAt)
	if err != nil {
		return domain.ProviderThread{}, err
	}

	now := time.Now().UTC()
	targetThreadID := input.TargetThreadID
	sessID := s.sessionID
	forkOrigin := &domain.ProviderThreadForkOrigin{
		ProviderThreadID: source.ID,
		ProviderTurnID:   input.ProviderTurnID,
	}
	pt := domain.ProviderThread{
		ID:                 domain.NewProviderThreadID(),
		Driver:             DriverKind,
		ProviderInstanceID: s.adapter.cfg.InstanceID,
		ProviderSessionID:  &sessID,
		AppThreadID:        &targetThreadID,
		NativeThreadRef:    strongRef(forkedFile),
		Status:             domain.ProviderThreadIdle,
		ForkedFrom:         forkOrigin,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	return pt, nil
}

func (s *Session) forkSessionIntoCwd(ctx context.Context, sourceFile string, boundary forkBoundary, createdAt time.Time) (string, error) {
	args, env := BuildRPCLaunch(LaunchBuildOptions{
		LaunchArgs:        s.launchArgs,
		BaseEnv:           s.adapter.baseEnv(),
		ShortLived:        true,
		DisableExtensions: true,
		DisableTools:      true,
	})
	args = append(args, "--fork", sourceFile)
	client, err := StartRPCClient(RPCSpawnOptions{
		Command: s.adapter.cfg.Binary,
		Args:    args,
		Cwd:     s.cwd,
		Env:     env,
	})
	if err != nil {
		return "", wrapPiError(err)
	}
	defer client.Terminate()

	go func() {
		for range client.Events() {
		}
	}()

	reqTimeout := s.adapter.cfg.RequestTimeout
	entryID := boundary.EntryID
	if boundary.Kind == boundaryUncaptured {
		entriesData, err := client.Request(ctx, RPCRecord{"type": "get_entries"}, reqTimeout)
		if err != nil {
			return "", wrapPiError(err)
		}
		entryID = findUncapturedForkEntry(parseSessionListing(entriesData), boundary, createdAt)
		if entryID == "" {
			return "", &provider.AdapterError{
				Driver:  DriverKind,
				Class:   domain.FailureClassProviderError,
				Message: fmt.Sprintf("Pi turn %d has no captured session-tree entry and none was found in the session tree", boundary.Turn.Ordinal),
				Err:     provider.ErrProtocol,
			}
		}
	}
	if entryID != "" {
		res, err := client.Request(ctx, RPCRecord{
			"type":    "fork",
			"entryId": entryID,
		}, s.adapter.cfg.SessionTimeout)
		if err != nil {
			return "", wrapPiError(err)
		}
		if recordBool(res, "cancelled") {
			return "", &provider.AdapterError{
				Driver:  DriverKind,
				Class:   domain.FailureClassProviderError,
				Message: "A Pi extension cancelled the session fork",
				Err:     provider.ErrProtocol,
			}
		}
	}
	stateData, err := client.Request(ctx, RPCRecord{"type": "get_state"}, reqTimeout)
	if err != nil {
		return "", wrapPiError(err)
	}
	file := recordString(stateData, "sessionFile")
	if file == "" || file == sourceFile {
		return "", &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassProviderError,
			Message: "Pi fork did not create a distinct session file",
			Err:     provider.ErrProtocol,
		}
	}
	return file, nil
}

func (s *Session) Close(_ context.Context) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.stopRequested = true
	client := s.client
	pumpDone := s.pumpDone
	for _, p := range s.pendingPrompts {
		if p.timer != nil {
			p.timer.Stop()
		}
	}
	s.mu.Unlock()

	if client != nil {
		client.Terminate()
	}
	if pumpDone != nil {
		<-pumpDone
	} else {
		s.closeEvents()
	}
	return nil
}

func (s *Session) runEventPump(client *RPCClient, pumpDone chan struct{}) {
	defer close(pumpDone)
	defer s.closeEvents()

	for ev := range client.Events() {
		evType := recordString(ev, "type")
		if evType == "compaction_start" {
			s.mu.Lock()
			s.nativeCompacting = true
			s.mu.Unlock()
		}
		if evType == "compaction_end" {
			s.releaseHeldPrompts(client)
		}
		s.handleEvent(client, ev)
		s.mu.Lock()
		s.releasedPromptTurnID = ""
		s.mu.Unlock()
	}

	s.handleTransportClosed(client)
}

func (s *Session) releaseHeldPrompts(client *RPCClient) {
	s.mu.Lock()
	s.nativeCompacting = false
	s.rejectedHeldCount = 0
	held := s.heldPrompts
	s.heldPrompts = nil
	turn := s.activeTurn
	stopRequested := s.stopRequested
	for _, item := range held {
		if turn == nil || turn.providerTurn.ID != item.providerTurnID || turn.interrupted || stopRequested {
			continue
		}
		if err := s.sendPromptLocked(client, item); err == nil {
			s.releasedPromptTurnID = item.providerTurnID
		}
	}
	s.mu.Unlock()
}

func (s *Session) handleEvent(client *RPCClient, ev RPCRecord) {
	evType := recordString(ev, "type")
	switch evType {
	case "agent_start":
		s.mu.Lock()
		turn := s.activeTurn
		if turn == nil {
			s.unsolicitedDetected = true
			now := time.Now().UTC()
			s.providerSess.Status = domain.ProviderSessionError
			s.providerSess.LastError = unsolicitedErrorText
			s.providerSess.UpdatedAt = now
			sessCopy := s.providerSess
			s.mu.Unlock()
			s.emit(provider.ProviderEvent{
				Type:            provider.EventSessionUpdated,
				ProviderSession: &sessCopy,
			})
			client.Terminate()
			return
		}
		turn.sawAgentActivity = true
		turn.nativeAborted = false
		turn.settleProbeGen++
		s.mu.Unlock()

	case "message_start":
		msg := recordField(ev, "message")
		role := recordString(msg, "role")
		var readSteer domain.MessageID
		var turn *activeTurn
		s.mu.Lock()
		turn = s.activeTurn
		if turn != nil {
			if role == "assistant" {
				turn.sawAgentActivity = true
				turn.messageOrdinal++
			}
			if role == "user" && len(turn.unreadSteers) > 0 {
				readSteer = turn.unreadSteers[0]
				turn.unreadSteers = turn.unreadSteers[1:]
			}
		}
		s.mu.Unlock()
		if turn != nil && readSteer != "" {
			s.emitSteerStatus(turn, readSteer, "completed")
		}

	case "message_update":
		s.handleMessageUpdate(ev)

	case "message_end":
		msg := recordField(ev, "message")
		if recordString(msg, "role") != "assistant" {
			return
		}
		s.mu.Lock()
		turn := s.activeTurn
		s.mu.Unlock()
		if turn == nil {
			return
		}
		s.completeOpenStreamItems(turn)
		s.mu.Lock()
		prov := recordString(msg, "provider")
		mid := recordString(msg, "model")
		if prov != "" && mid != "" {
			turn.reportedModel = prov + "/" + mid
		}
		if recordString(msg, "stopReason") == "error" && turn.failure == nil {
			errMsg := recordString(msg, "errorMessage")
			if errMsg == "" {
				errMsg = "Pi reported a model error."
			}
			turn.failure = &domain.ProviderFailure{
				Class:   domain.FailureClassProviderError,
				Message: errMsg,
			}
		}
		s.mu.Unlock()

	case "tool_execution_start":
		s.handleToolExecution(ev, "start")
	case "tool_execution_update":
		s.handleToolExecution(ev, "update")
	case "tool_execution_end":
		s.handleToolExecution(ev, "end")

	case "compaction_start":
		s.handleCompactionStart()
	case "compaction_end":
		s.handleCompactionEnd(client, ev)

	case "auto_retry_start":
		s.handleAutoRetryStart(ev)
	case "auto_retry_end":
		s.handleAutoRetryEnd(ev)

	case "extension_ui_request":
		s.handleExtensionUIRequest(client, ev)

	case "extension_error":
		s.handleExtensionError(ev)

	case "agent_settled":
		s.mu.Lock()
		turn := s.activeTurn
		if turn == nil {
			s.mu.Unlock()
			return
		}
		if turn.interrupted {
			s.mu.Unlock()
			liveState, _ := client.Request(context.Background(), RPCRecord{"type": "get_state"}, 2*time.Second)
			s.mu.Lock()
			s.adoptLiveSessionFileLocked(liveState)
			s.mu.Unlock()
			s.finalizeTurn(client, turn, true)
			return
		}
		turn.nativeAborted = recordBool(ev, "aborted")
		turn.settleWhenIdle = true
		turn.settleProbeGen++
		gen := turn.settleProbeGen
		s.mu.Unlock()
		go s.runSettleProbe(client, turn, true, gen, 1)

	case "response":
		s.handleAsyncResponse(client, ev)
	}
}

func (s *Session) handleMessageUpdate(ev RPCRecord) {
	s.mu.Lock()
	turn := s.activeTurn
	if turn == nil {
		s.mu.Unlock()
		return
	}
	turn.sawAgentActivity = true
	var recoveredRetry *providerRetryState
	if turn.activeRetry != nil {
		recoveredRetry = turn.activeRetry
		turn.activeRetry = nil
	}
	s.mu.Unlock()

	if recoveredRetry != nil {
		s.emitProviderRetry(turn, recoveredRetry, domain.TurnItemStatusCompleted)
	}

	if usage := recordField(ev, "usage"); usage != nil {
		s.reportLiveUsage(turn, usage)
	}

	deltaEv := recordField(ev, "assistantMessageEvent")
	deltaType := recordString(deltaEv, "type")
	contentIndex, _ := recordInt(deltaEv, "contentIndex")

	switch deltaType {
	case "text_start", "thinking_start":
		s.mu.Lock()
		id := streamKey(turn, contentIndex)
		if item, ok := turn.streamItems[id]; ok && !item.completed {
			item.text = ""
			item.unflushed = ""
		}
		s.mu.Unlock()

	case "text_delta", "thinking_delta":
		kind := "assistant_message"
		if deltaType == "thinking_delta" {
			kind = "reasoning"
		}
		delta := recordString(deltaEv, "delta")
		s.mu.Lock()
		item := s.getOrCreateStreamItemLocked(turn, kind, contentIndex)
		item.text += delta
		item.unflushed += delta
		shouldSchedule := !item.flushScheduled && !item.completed
		if shouldSchedule {
			item.flushScheduled = true
		}
		flushInterval := s.adapter.cfg.FlushInterval
		s.mu.Unlock()
		if shouldSchedule {
			time.AfterFunc(flushInterval, func() {
				s.flushStreamItem(turn, item)
			})
		}

	case "text_end", "thinking_end":
		kind := "assistant_message"
		if deltaType == "thinking_end" {
			kind = "reasoning"
		}
		finalText := recordString(deltaEv, "content")
		if finalText == "" {
			finalText = recordString(deltaEv, "thinking")
		}
		s.mu.Lock()
		item := s.getOrCreateStreamItemLocked(turn, kind, contentIndex)
		s.mu.Unlock()
		s.completeStreamItem(turn, item, finalText)
	}
}

func streamKey(turn *activeTurn, contentIndex int) string {
	return fmt.Sprintf("%s:m%d:c%d", turn.providerTurn.ID, turn.messageOrdinal, contentIndex)
}

func (s *Session) getOrCreateStreamItemLocked(turn *activeTurn, kind string, contentIndex int) *streamItemState {
	key := streamKey(turn, contentIndex)
	if existing, ok := turn.streamItems[key]; ok {
		return existing
	}
	now := time.Now().UTC()
	item := &streamItemState{
		nativeItemID: key,
		kind:         kind,
		messageID:    domain.NewMessageID(),
		itemID:       domain.NewTurnItemID(),
		nodeID:       domain.NewNodeID(),
		startedAt:    now,
	}
	turn.streamItems[key] = item
	itemOrdinalLocked(turn, key)
	return item
}

func (s *Session) flushStreamItem(turn *activeTurn, item *streamItemState) {
	s.mu.Lock()
	item.flushScheduled = false
	if item.completed || item.text == "" {
		s.mu.Unlock()
		return
	}
	delta := item.unflushed
	item.unflushed = ""
	item.published = true
	text := item.text
	kind := item.kind
	msgID := item.messageID
	itemID := item.itemID
	nodeID := item.nodeID
	startedAt := item.startedAt
	ordinal := itemOrdinalLocked(turn, item.nativeItemID)
	s.mu.Unlock()

	s.emitStreamItem(turn, kind, msgID, itemID, nodeID, item.nativeItemID, ordinal, startedAt, text, delta, true)
}

func (s *Session) completeStreamItem(turn *activeTurn, item *streamItemState, finalText string) {
	s.mu.Lock()
	if item.completed {
		s.mu.Unlock()
		return
	}
	item.completed = true
	if finalText != "" {
		item.text = finalText
	}
	if item.text == "" && !item.published {
		s.mu.Unlock()
		return
	}
	delta := item.unflushed
	item.unflushed = ""
	item.published = true
	text := item.text
	kind := item.kind
	msgID := item.messageID
	itemID := item.itemID
	nodeID := item.nodeID
	startedAt := item.startedAt
	ordinal := itemOrdinalLocked(turn, item.nativeItemID)
	s.mu.Unlock()

	s.emitStreamItem(turn, kind, msgID, itemID, nodeID, item.nativeItemID, ordinal, startedAt, text, delta, false)
}

func (s *Session) completeOpenStreamItems(turn *activeTurn) {
	s.mu.Lock()
	open := make([]*streamItemState, 0, len(turn.streamItems))
	for _, item := range turn.streamItems {
		if !item.completed {
			open = append(open, item)
		}
	}
	s.mu.Unlock()
	for _, item := range open {
		s.completeStreamItem(turn, item, "")
	}
}

func (s *Session) emitStreamItem(
	turn *activeTurn,
	kind string,
	msgID domain.MessageID,
	itemID domain.TurnItemID,
	nodeID domain.NodeID,
	nativeItemID string,
	ordinal int,
	startedAt time.Time,
	text string,
	delta string,
	streaming bool,
) {
	now := time.Now().UTC()
	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	pturnID := turn.providerTurn.ID
	status := domain.TurnItemStatusCompleted
	var completedAt *time.Time
	if streaming {
		status = domain.TurnItemStatusRunning
	} else {
		completedAt = &now
	}

	if kind == "assistant_message" {
		if delta != "" && streaming {
			s.emit(provider.ProviderEvent{
				Type:             provider.EventTextDelta,
				ThreadID:         turn.input.ThreadID,
				RunID:            &runID,
				ProviderThreadID: &ptID,
				ProviderTurnID:   &pturnID,
				MessageID:        &msgID,
				ItemID:           &itemID,
				Delta:            delta,
			})
		}
		s.emit(provider.ProviderEvent{
			Type:             provider.EventMessageUpdated,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &pturnID,
			Message: &domain.ConversationMessage{
				ID:             msgID,
				ThreadID:       turn.input.ThreadID,
				RunID:          &runID,
				NodeID:         &nodeID,
				Role:           domain.MessageRoleAssistant,
				Text:           text,
				Streaming:      streaming,
				CreatedBy:      domain.ActorAgent,
				CreationSource: domain.CreationSourceProvider,
				CreatedAt:      startedAt,
				UpdatedAt:      now,
			},
		})
		s.emit(provider.ProviderEvent{
			Type:             provider.EventTurnItemUpdated,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &pturnID,
			TurnItem: &domain.TurnItem{
				ID:               itemID,
				Type:             domain.TurnItemAssistantMessage,
				ThreadID:         turn.input.ThreadID,
				RunID:            &runID,
				NodeID:           &nodeID,
				ProviderThreadID: &ptID,
				ProviderTurnID:   &pturnID,
				NativeItemRef:    strongRef(nativeItemID),
				Ordinal:          ordinal,
				Status:           status,
				MessageID:        &msgID,
				Text:             text,
				Streaming:        streaming,
				StartedAt:        &startedAt,
				CompletedAt:      completedAt,
				UpdatedAt:        now,
			},
		})
		return
	}

	if delta != "" && streaming {
		s.emit(provider.ProviderEvent{
			Type:             provider.EventReasoningDelta,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &pturnID,
			ItemID:           &itemID,
			Delta:            delta,
		})
	}
	s.emit(provider.ProviderEvent{
		Type:             provider.EventTurnItemUpdated,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &pturnID,
		TurnItem: &domain.TurnItem{
			ID:               itemID,
			Type:             domain.TurnItemReasoning,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			NodeID:           &nodeID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &pturnID,
			NativeItemRef:    strongRef(nativeItemID),
			Ordinal:          ordinal,
			Status:           status,
			Text:             text,
			Streaming:        streaming,
			StartedAt:        &startedAt,
			CompletedAt:      completedAt,
			UpdatedAt:        now,
		},
	})
}

func (s *Session) handleToolExecution(ev RPCRecord, phase string) {
	toolCallID := recordString(ev, "toolCallId")
	if toolCallID == "" {
		return
	}
	toolName := recordString(ev, "toolName")
	if toolName == "" {
		toolName = "tool"
	}

	s.mu.Lock()
	turn := s.activeTurn
	if turn == nil {
		s.mu.Unlock()
		return
	}
	if phase == "start" {
		turn.sawAgentActivity = true
		turn.toolArgs[toolCallID] = ev["args"]
	}
	if phase == "update" && (toolName == "bash" || toolName == "powershell") {
		chunk := extractCommandOutputDelta(turn, toolCallID, ev["partialResult"])
		s.mu.Unlock()
		if chunk != "" {
			runID := turn.input.RunID
			ptID := turn.input.ProviderThread.ID
			pturnID := turn.providerTurn.ID
			itemID := domain.TurnItemID("pi_tool_" + toolCallID)
			s.emit(provider.ProviderEvent{
				Type:             provider.EventCommandOutputDelta,
				ThreadID:         turn.input.ThreadID,
				RunID:            &runID,
				ProviderThreadID: &ptID,
				ProviderTurnID:   &pturnID,
				ItemID:           &itemID,
				Delta:            chunk,
			})
		}
		return
	}

	args := ev["args"]
	if args == nil {
		args = turn.toolArgs[toolCallID]
	}
	now := time.Now().UTC()
	startedAt, ok := turn.toolStartedAt[toolCallID]
	if !ok {
		startedAt = now
		turn.toolStartedAt[toolCallID] = startedAt
	}
	ordinal := itemOrdinalLocked(turn, toolCallID)
	interrupted := turn.interrupted
	s.mu.Unlock()

	completed := phase == "end"
	isErr := recordBool(ev, "isError")
	resultRec := ev["partialResult"]
	if completed {
		resultRec = ev["result"]
	}
	outputText := contentText(recordField(resultRec, "content"))
	status := domain.TurnItemStatusRunning
	var completedAt *time.Time
	if completed {
		completedAt = &now
		if isErr {
			if interrupted {
				status = domain.TurnItemStatusInterrupted
			} else {
				status = domain.TurnItemStatusFailed
			}
		} else {
			status = domain.TurnItemStatusCompleted
		}
	}

	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	pturnID := turn.providerTurn.ID
	itemID := domain.TurnItemID("pi_tool_" + toolCallID)
	nodeID := domain.NodeID("pi_node_" + toolCallID)
	item := domain.TurnItem{
		ID:               itemID,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		NodeID:           &nodeID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &pturnID,
		NativeItemRef:    strongRef(toolCallID),
		Ordinal:          ordinal,
		Status:           status,
		Title:            toolName,
		StartedAt:        &startedAt,
		CompletedAt:      completedAt,
		UpdatedAt:        now,
	}

	switch toolName {
	case "bash", "powershell":
		item.Type = domain.TurnItemCommandExecution
		item.Command = recordString(args, "command")
		item.Input = args
		item.Output = outputText
		if code, ok := recordInt(recordField(resultRec, "structuredContent"), "exit_code"); ok {
			item.ExitCode = &code
		} else if code, ok := recordInt(recordField(resultRec, "details"), "exitCode"); ok {
			item.ExitCode = &code
		}
	case "edit", "write":
		fileName := recordString(args, "path")
		if fileName == "" {
			fileName = recordString(args, "file_path")
		}
		if fileName != "" {
			item.Type = domain.TurnItemFileChange
			item.FileName = fileName
			diffStr := recordString(recordField(resultRec, "details"), "patch")
			if diffStr == "" && isErr {
				diffStr = strings.TrimSpace(outputText)
			}
			item.DiffStr = diffStr
		} else {
			item.Type = domain.TurnItemDynamicTool
			item.ToolName = toolName
			item.Input = args
			item.Output = outputText
		}
	default:
		item.Type = domain.TurnItemDynamicTool
		item.ToolName = toolName
		item.Input = args
		item.Output = outputText
	}

	s.emit(provider.ProviderEvent{
		Type:             provider.EventTurnItemUpdated,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &pturnID,
		TurnItem:         &item,
	})

	if toolName == "subagent" {
		s.emitSubagentTasks(turn, toolCallID, resultRec, completed)
	}
}

func extractCommandOutputDelta(turn *activeTurn, toolCallID string, result any) string {
	text := contentText(recordField(result, "content"))
	tail := []byte(text)
	totalBytes := len(tail)
	if n, ok := recordInt(recordField(recordField(result, "details"), "truncation"), "totalBytes"); ok {
		totalBytes = n
	}
	prev := turn.commandOutputBytes[toolCallID]
	turn.commandOutputBytes[toolCallID] = totalBytes
	if totalBytes <= prev {
		return ""
	}
	start := len(tail) - (totalBytes - prev)
	if start < 0 {
		start = 0
	}
	for start < len(tail) && (tail[start]&0xc0) == 0x80 {
		start++
	}
	return string(tail[start:])
}

func (s *Session) emitSubagentTasks(turn *activeTurn, toolCallID string, resultRec any, completed bool) {
	details := recordField(resultRec, "details")
	results, _ := recordField(details, "results").([]any)
	emitted := false
	for idx, raw := range results {
		agent := recordString(raw, "agent")
		task := recordString(raw, "task")
		if agent == "" || task == "" {
			continue
		}
		emitted = true
		finished := completed || recordBool(raw, "finished")
		stopReason := recordString(raw, "stopReason")
		exitCode, _ := recordInt(raw, "exitCode")
		status := domain.SubagentStatusRunning
		if finished {
			switch {
			case stopReason == "aborted":
				status = domain.SubagentStatusInterrupted
			case exitCode != 0 || stopReason == "error":
				status = domain.SubagentStatusFailed
			default:
				status = domain.SubagentStatusCompleted
			}
		}
		stepKey := fmt.Sprintf("%d", idx)
		if step, ok := recordInt(raw, "step"); ok {
			stepKey = fmt.Sprintf("%d", step)
		}
		s.emitSubagent(turn, toolCallID, stepKey, agent, task, recordString(raw, "model"), status, "")
	}
	if !emitted {
		asyncID := recordString(details, "asyncId")
		if asyncID != "" {
			s.mu.Lock()
			if _, exists := s.piAsyncRuns[asyncID]; !exists {
				tracked := &asyncSubagentRun{
					turn:       turn,
					toolCallID: toolCallID,
					emitted:    make(map[string]string),
				}
				s.piAsyncRuns[asyncID] = tracked
				latestRuns := append([]any(nil), s.latestAsyncRuns...)
				s.mu.Unlock()
				for _, run := range latestRuns {
					if recordString(run, "id") == asyncID {
						s.updateAsyncRun(asyncID, tracked, run)
					}
				}
				return
			}
			s.mu.Unlock()
		}
	}
}

func (s *Session) updateAsyncSubagents(ev RPCRecord) {
	lines, ok := recordField(ev, "widgetLines").([]any)
	if !ok {
		return
	}
	for _, rawLine := range lines {
		line, ok := rawLine.(string)
		if !ok || !strings.HasPrefix(line, subagentAsyncPrefix) {
			continue
		}
		var snapshot map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, subagentAsyncPrefix)), &snapshot); err != nil {
			continue
		}
		runs, ok := snapshot["runs"].([]any)
		if !ok {
			continue
		}
		s.mu.Lock()
		s.latestAsyncRuns = runs
		s.mu.Unlock()
		for _, run := range runs {
			runID := recordString(run, "id")
			if runID == "" {
				continue
			}
			s.mu.Lock()
			tracked := s.piAsyncRuns[runID]
			s.mu.Unlock()
			if tracked != nil {
				s.updateAsyncRun(runID, tracked, run)
			}
		}
	}
}

func (s *Session) updateAsyncRun(runID string, tracked *asyncSubagentRun, run any) {
	children, _ := recordField(run, "children").([]any)
	childrenSettled := true
	for _, child := range children {
		if recordString(child, "kind") != "step" {
			continue
		}
		id := recordString(child, "id")
		agent := recordString(child, "agent")
		status, ok := parseAsyncSubagentStatus(recordString(child, "state"))
		if id == "" || agent == "" || !ok {
			continue
		}
		if status == domain.SubagentStatusRunning || status == domain.SubagentStatusPending {
			childrenSettled = false
		}
		model := recordString(child, "model")
		key := string(status) + ":" + model
		s.mu.Lock()
		prev := tracked.emitted[id]
		if prev == key {
			s.mu.Unlock()
			continue
		}
		tracked.emitted[id] = key
		s.mu.Unlock()
		s.emitSubagent(tracked.turn, tracked.toolCallID, id, agent, "", model, status, "")
	}
	runStatus, ok := parseAsyncSubagentStatus(recordString(run, "state"))
	if !ok || runStatus == domain.SubagentStatusRunning || runStatus == domain.SubagentStatusPending || !childrenSettled {
		return
	}
	s.mu.Lock()
	delete(s.piAsyncRuns, runID)
	s.mu.Unlock()
}

func (s *Session) emitSubagent(
	turn *activeTurn,
	toolCallID string,
	taskKey string,
	agent string,
	task string,
	model string,
	status domain.SubagentStatus,
	result string,
) {
	now := time.Now().UTC()
	nativeTaskID := toolCallID + ":subagent:" + taskKey
	subID := domain.NodeID("pi_sub_" + nativeTaskID)
	parentNodeID := domain.NodeID("pi_node_" + toolCallID)
	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	var completedAt *time.Time
	if status != domain.SubagentStatusRunning && status != domain.SubagentStatusPending && status != domain.SubagentStatusWaiting {
		completedAt = &now
	}
	s.emit(provider.ProviderEvent{
		Type:             provider.EventSubagentUpdated,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		Subagent: &domain.Subagent{
			ID:                 subID,
			ThreadID:           turn.input.ThreadID,
			RunID:              &runID,
			ParentNodeID:       parentNodeID,
			Origin:             domain.SubagentOriginProviderNative,
			CreatedBy:          domain.ActorAgent,
			Driver:             DriverKind,
			ProviderInstanceID: s.adapter.cfg.InstanceID,
			ProviderThreadID:   &ptID,
			NativeTaskRef:      strongRef(nativeTaskID),
			Prompt:             task,
			Title:              agent,
			Model:              model,
			Status:             status,
			Result:             result,
			StartedAt:          &now,
			CompletedAt:        completedAt,
			UpdatedAt:          now,
		},
	})
}

func parseAsyncSubagentStatus(state string) (domain.SubagentStatus, bool) {
	switch state {
	case "queued":
		return domain.SubagentStatusPending, true
	case "running":
		return domain.SubagentStatusRunning, true
	case "paused":
		return domain.SubagentStatusWaiting, true
	case "complete", "partial":
		return domain.SubagentStatusCompleted, true
	case "failed", "rejected":
		return domain.SubagentStatusFailed, true
	case "stopped":
		return domain.SubagentStatusInterrupted, true
	default:
		return "", false
	}
}

func (s *Session) handleCompactionStart() {
	s.mu.Lock()
	turn := s.activeTurn
	if turn == nil {
		s.mu.Unlock()
		return
	}
	turn.settleProbeGen++
	now := time.Now().UTC()
	id := fmt.Sprintf("compaction:%s:%d", turn.providerTurn.ID, turn.nextItemOrdinal)
	turn.activeCompactionID = id
	turn.activeCompactionStart = now
	ordinal := itemOrdinalLocked(turn, id)
	s.mu.Unlock()

	s.emitCompaction(turn, id, ordinal, now, domain.TurnItemStatusRunning, "")
}

func (s *Session) handleCompactionEnd(client *RPCClient, ev RPCRecord) {
	s.mu.Lock()
	turn := s.activeTurn
	if turn == nil {
		s.mu.Unlock()
		return
	}
	now := time.Now().UTC()
	id := turn.activeCompactionID
	startedAt := turn.activeCompactionStart
	if id == "" {
		id = fmt.Sprintf("compaction:%s:%d", turn.providerTurn.ID, turn.nextItemOrdinal)
		startedAt = now
	}
	ordinal := itemOrdinalLocked(turn, id)
	turn.activeCompactionID = ""
	turn.compactionCancelled = recordBool(ev, "aborted")
	releasedMatch := s.releasedPromptTurnID == turn.providerTurn.ID
	shouldProbe := (turn.settleWhenIdle || !turn.sawAgentActivity) && !releasedMatch
	settleAfter := turn.settleWhenIdle
	gen := turn.settleProbeGen
	result := recordField(ev, "result")
	if result != nil && recordBool(ev, "willRetry") {
		turn.failure = nil
	}
	s.mu.Unlock()

	if result == nil {
		if recordBool(ev, "aborted") {
			s.emitCompaction(turn, id, ordinal, startedAt, domain.TurnItemStatusCancelled, "")
		} else {
			errMsg := recordString(ev, "errorMessage")
			if errMsg == "" {
				errMsg = "Pi context compaction failed."
			}
			s.emitCompaction(turn, id, ordinal, startedAt, domain.TurnItemStatusFailed, errMsg)
		}
	} else {
		s.emitCompaction(turn, id, ordinal, startedAt, domain.TurnItemStatusCompleted, recordString(result, "summary"))
	}

	if shouldProbe {
		go s.runSettleProbe(client, turn, settleAfter, gen, 1)
	}
}

func (s *Session) emitCompaction(turn *activeTurn, nativeID string, ordinal int, startedAt time.Time, status domain.TurnItemStatus, summary string) {
	now := time.Now().UTC()
	var completedAt *time.Time
	if status != domain.TurnItemStatusRunning {
		completedAt = &now
	}
	title := "Compacting context..."
	switch status {
	case domain.TurnItemStatusCompleted:
		title = "Context compacted"
	case domain.TurnItemStatusFailed:
		title = "Context compaction failed"
	case domain.TurnItemStatusCancelled:
		title = "Context compaction stopped"
	}
	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	pturnID := turn.providerTurn.ID
	s.emit(provider.ProviderEvent{
		Type:             provider.EventTurnItemUpdated,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &pturnID,
		TurnItem: &domain.TurnItem{
			ID:               domain.TurnItemID("pi_" + nativeID),
			Type:             domain.TurnItemCompaction,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &pturnID,
			NativeItemRef:    strongRef(nativeID),
			Ordinal:          ordinal,
			Status:           status,
			Title:            title,
			Summary:          summary,
			Driver:           DriverKind,
			StartedAt:        &startedAt,
			CompletedAt:      completedAt,
			UpdatedAt:        now,
		},
	})
}

func (s *Session) handleAutoRetryStart(ev RPCRecord) {
	s.mu.Lock()
	turn := s.activeTurn
	if turn == nil {
		s.mu.Unlock()
		return
	}
	now := time.Now().UTC()
	attempt, _ := recordInt(ev, "attempt")
	if attempt < 1 {
		attempt = 1
	}
	maxAttempts, _ := recordInt(ev, "maxAttempts")
	if maxAttempts < attempt {
		maxAttempts = attempt
	}
	delayMs, _ := recordInt(ev, "delayMs")
	if delayMs < 0 {
		delayMs = 0
	}
	errMsg := recordString(ev, "errorMessage")
	if errMsg == "" {
		errMsg = "Pi provider request failed."
	}
	retryable := true
	state := &providerRetryState{
		retry: domain.ProviderRetry{
			Attempt:      attempt,
			MaxAttempts:  &maxAttempts,
			RetryDelayMs: &delayMs,
		},
		failure: domain.ProviderFailure{
			Class:     domain.FailureClassProviderError,
			Message:   errMsg,
			Retryable: &retryable,
		},
		startedAt: now,
		itemID:    domain.TurnItemID(fmt.Sprintf("pi_retry_%s", turn.providerTurn.ID)),
		ordinal:   itemOrdinalLocked(turn, "terminal-failure:"+string(turn.providerTurn.ID)),
	}
	if turn.activeRetry != nil {
		state.startedAt = turn.activeRetry.startedAt
		state.ordinal = turn.activeRetry.ordinal
	}
	turn.activeRetry = state
	s.mu.Unlock()
	s.emitProviderRetry(turn, state, domain.TurnItemStatusRunning)
}

func (s *Session) handleAutoRetryEnd(ev RPCRecord) {
	s.mu.Lock()
	turn := s.activeTurn
	if turn == nil {
		s.mu.Unlock()
		return
	}
	if recordBool(ev, "success") {
		prev := turn.activeRetry
		turn.activeRetry = nil
		turn.failure = nil
		s.mu.Unlock()
		if prev != nil {
			if attempt, ok := recordInt(ev, "attempt"); ok && attempt >= 1 {
				prev.retry.Attempt = attempt
			}
			s.emitProviderRetry(turn, prev, domain.TurnItemStatusCompleted)
		}
		return
	}
	now := time.Now().UTC()
	attempt, _ := recordInt(ev, "attempt")
	if attempt < 1 {
		attempt = 1
	}
	errMsg := recordString(ev, "finalError")
	if errMsg == "" {
		errMsg = "Pi auto-retry failed."
	}
	retryable := false
	failure := domain.ProviderFailure{
		Class:     domain.FailureClassProviderError,
		Message:   errMsg,
		Retryable: &retryable,
	}
	maxAttempts := attempt
	state := &providerRetryState{
		retry: domain.ProviderRetry{
			Attempt:     attempt,
			MaxAttempts: &maxAttempts,
		},
		failure:   failure,
		startedAt: now,
		itemID:    domain.TurnItemID(fmt.Sprintf("pi_retry_%s", turn.providerTurn.ID)),
		ordinal:   itemOrdinalLocked(turn, "terminal-failure:"+string(turn.providerTurn.ID)),
	}
	if turn.activeRetry != nil {
		state.startedAt = turn.activeRetry.startedAt
		state.ordinal = turn.activeRetry.ordinal
		state.retry.MaxAttempts = turn.activeRetry.retry.MaxAttempts
		state.retry.RetryDelayMs = turn.activeRetry.retry.RetryDelayMs
	}
	turn.activeRetry = state
	turn.failure = &failure
	s.mu.Unlock()
	s.emitProviderRetry(turn, state, domain.TurnItemStatusFailed)
}

func (s *Session) emitProviderRetry(turn *activeTurn, state *providerRetryState, status domain.TurnItemStatus) {
	now := time.Now().UTC()
	var completedAt *time.Time
	if status != domain.TurnItemStatusRunning {
		completedAt = &now
	}
	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	pturnID := turn.providerTurn.ID
	failCopy := state.failure
	retryCopy := state.retry
	s.emit(provider.ProviderEvent{
		Type:             provider.EventTurnItemUpdated,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &pturnID,
		TurnItem: &domain.TurnItem{
			ID:               state.itemID,
			Type:             domain.TurnItemError,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &pturnID,
			Ordinal:          state.ordinal,
			Status:           status,
			Failure:          &failCopy,
			Retry:            &retryCopy,
			StartedAt:        &state.startedAt,
			CompletedAt:      completedAt,
			UpdatedAt:        now,
		},
	})
}

func (s *Session) handleExtensionUIRequest(client *RPCClient, ev RPCRecord) {
	method := recordString(ev, "method")
	if method == "" {
		return
	}
	if method == "notify" {
		msg := recordString(ev, "message")
		if msg == "" {
			return
		}
		s.mu.Lock()
		turn := s.activeTurn
		if turn == nil {
			s.mu.Unlock()
			return
		}
		ordinal := itemOrdinalLocked(turn, fmt.Sprintf("notify:%s:%d", turn.providerTurn.ID, turn.nextItemOrdinal))
		s.mu.Unlock()
		level := recordString(ev, "notifyType")
		if level != "warning" && level != "error" {
			level = "info"
		}
		now := time.Now().UTC()
		runID := turn.input.RunID
		ptID := turn.input.ProviderThread.ID
		pturnID := turn.providerTurn.ID
		s.emit(provider.ProviderEvent{
			Type:             provider.EventTurnItemUpdated,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &pturnID,
			TurnItem: &domain.TurnItem{
				ID:               domain.NewTurnItemID(),
				Type:             domain.TurnItemSystemNotice,
				ThreadID:         turn.input.ThreadID,
				RunID:            &runID,
				ProviderThreadID: &ptID,
				ProviderTurnID:   &pturnID,
				Ordinal:          ordinal,
				Status:           domain.TurnItemStatusCompleted,
				Title:            msg,
				Text:             msg,
				NoticeLevel:      level,
				StartedAt:        &now,
				CompletedAt:      &now,
				UpdatedAt:        now,
			},
		})
		return
	}
	if method == "setWidget" && recordString(ev, "widgetKey") == "subagent-async" {
		s.updateAsyncSubagents(ev)
		return
	}
	if method != "select" && method != "confirm" && method != "input" && method != "editor" {
		return
	}
	nativeReqID := recordString(ev, "id")
	if nativeReqID == "" {
		return
	}

	// Handle ask_user_question custom answer follow-up input dialog transparently.
	if method == "input" {
		if placeholder, ok := ev["placeholder"].(string); ok && placeholder == "" {
			inputTitle := recordString(ev, "title")
			s.mu.Lock()
			bestPrefix := ""
			for prefix := range s.customAnswerFollowUps {
				if strings.HasPrefix(inputTitle, prefix) && len(prefix) > len(bestPrefix) {
					bestPrefix = prefix
				}
			}
			if bestPrefix != "" {
				queue := s.customAnswerFollowUps[bestPrefix]
				value := ""
				if len(queue) > 0 {
					value = queue[0]
					if len(queue) == 1 {
						delete(s.customAnswerFollowUps, bestPrefix)
					} else {
						s.customAnswerFollowUps[bestPrefix] = queue[1:]
					}
				}
				s.mu.Unlock()
				_ = client.Send(RPCRecord{
					"type":  "extension_ui_response",
					"id":    nativeReqID,
					"value": value,
				})
				return
			}
			s.mu.Unlock()
		}
	}

	approvalTitle := recordString(ev, "title")
	approvalMsg := recordString(ev, "message")
	approvalKey := fmt.Sprintf("%d:%s%s", len(approvalTitle), approvalTitle, approvalMsg)

	s.mu.Lock()
	if method == "confirm" {
		if _, approved := s.sessionApprovals[approvalKey]; approved {
			s.mu.Unlock()
			_ = client.Send(RPCRecord{
				"type":      "extension_ui_response",
				"id":        nativeReqID,
				"confirmed": true,
			})
			return
		}
	}
	turn := s.activeTurn
	threadID := s.appThreadID
	if turn != nil {
		threadID = turn.input.ThreadID
	}
	var runID *domain.RunID
	var pturnID *domain.ProviderTurnID
	var pThreadID *domain.ProviderThreadID
	if turn != nil {
		rid := turn.input.RunID
		runID = &rid
		tid := turn.providerTurn.ID
		pturnID = &tid
	}
	if s.providerThread != nil {
		pid := s.providerThread.ID
		pThreadID = &pid
	}

	now := time.Now().UTC()
	var expiresAt *time.Time
	if timeoutMs, ok := recordNumber(ev, "timeout"); ok && timeoutMs != 0 {
		if timeoutMs < 0 {
			timeoutMs = 0
		}
		t := now.Add(time.Duration(timeoutMs) * time.Millisecond)
		expiresAt = &t
	}

	reqID := domain.NewRuntimeRequestID()
	nodeID := domain.NewNodeID()
	sessID := s.sessionID
	title := approvalTitle
	if title == "" {
		title = method
	}
	reqKind := domain.RequestKindUserInput
	promptText := approvalMsg
	var options []domain.ApprovalOption
	var questions []domain.UserInputQuestion
	var route *customAnswerRoute

	if method == "confirm" {
		reqKind = approvalRequestKind(title)
		if promptText == "" {
			promptText = title
		}
		options = []domain.ApprovalOption{
			{Decision: domain.ApprovalAccept, Label: "Allow"},
			{Decision: domain.ApprovalAcceptForSession, Label: "Allow for session"},
			{Decision: domain.ApprovalDecline, Label: "Decline"},
		}
	} else {
		q := buildPiQuestion(nativeReqID, method, title, ev)
		questions = []domain.UserInputQuestion{q}
	}

	runtimeReq := domain.RuntimeRequest{
		ID:               reqID,
		ThreadID:         threadID,
		RunID:            runID,
		NodeID:           nodeID,
		ProviderTurnID:   pturnID,
		NativeRequestRef: strongRef(nativeReqID),
		Kind:             reqKind,
		Status:           domain.RuntimeRequestPending,
		Prompt:           promptText,
		Options:          options,
		Questions:        questions,
		ResponseCapability: domain.RuntimeRequestResponseCapability{
			Type:              "live",
			ProviderSessionID: &sessID,
		},
		CreatedAt: now,
	}
	pending := &pendingPrompt{
		requestID:         reqID,
		nativeRequestID:   nativeReqID,
		method:            method,
		questionID:        nativeReqID,
		approvalKey:       approvalKey,
		expiresAt:         expiresAt,
		runtimeRequest:    runtimeReq,
		customAnswerRoute: route,
	}
	if expiresAt != nil {
		delay := time.Until(*expiresAt)
		if delay < 0 {
			delay = 0
		}
		pending.timer = time.AfterFunc(delay, func() {
			s.expirePrompt(client, reqID, pending)
		})
	}
	s.pendingPrompts[reqID] = pending
	s.mu.Unlock()

	s.emit(provider.ProviderEvent{
		Type:             provider.EventRuntimeRequestUpdate,
		ThreadID:         threadID,
		RunID:            runID,
		ProviderThreadID: pThreadID,
		ProviderTurnID:   pturnID,
		RuntimeRequest:   &runtimeReq,
	})
}

func (s *Session) expirePrompt(client *RPCClient, reqID domain.RuntimeRequestID, target *pendingPrompt) {
	s.mu.Lock()
	current, ok := s.pendingPrompts[reqID]
	if !ok || current != target {
		s.mu.Unlock()
		return
	}
	delete(s.pendingPrompts, reqID)
	s.mu.Unlock()
	s.cancelPrompt(client, target, time.Now().UTC())
}

func (s *Session) cancelPrompt(client *RPCClient, pending *pendingPrompt, resolvedAt time.Time) {
	if pending.timer != nil {
		pending.timer.Stop()
	}
	if client != nil {
		_ = client.Send(RPCRecord{
			"type":      "extension_ui_response",
			"id":        pending.nativeRequestID,
			"cancelled": true,
		})
	}
	reqCopy := pending.runtimeRequest
	reqCopy.Status = domain.RuntimeRequestCancelled
	reqCopy.ResolvedAt = &resolvedAt
	s.mu.Lock()
	var pThreadID *domain.ProviderThreadID
	if s.providerThread != nil {
		id := s.providerThread.ID
		pThreadID = &id
	}
	s.mu.Unlock()
	s.emit(provider.ProviderEvent{
		Type:             provider.EventRuntimeRequestUpdate,
		ThreadID:         reqCopy.ThreadID,
		RunID:            reqCopy.RunID,
		ProviderThreadID: pThreadID,
		ProviderTurnID:   reqCopy.ProviderTurnID,
		RuntimeRequest:   &reqCopy,
	})
}

func (s *Session) handleExtensionError(ev RPCRecord) {
	s.mu.Lock()
	turn := s.activeTurn
	if turn == nil {
		s.mu.Unlock()
		return
	}
	ordinal := itemOrdinalLocked(turn, fmt.Sprintf("extension-error:%s:%d", turn.providerTurn.ID, turn.nextItemOrdinal))
	s.mu.Unlock()

	extName := extensionDisplayName(recordString(ev, "extensionPath"))
	extEvent := recordString(ev, "event")
	detail := strings.TrimSpace(recordString(ev, "error"))
	msg := extName + " failed"
	if extEvent != "" {
		msg += " during " + extEvent
	}
	msg += "."
	if detail != "" {
		if len(detail) > 2000 {
			detail = detail[:2000]
		}
		msg += "\n\n" + detail
	}
	retryable := false
	now := time.Now().UTC()
	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	pturnID := turn.providerTurn.ID
	s.emit(provider.ProviderEvent{
		Type:             provider.EventTurnItemUpdated,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &pturnID,
		TurnItem: &domain.TurnItem{
			ID:               domain.NewTurnItemID(),
			Type:             domain.TurnItemError,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &pturnID,
			Ordinal:          ordinal,
			Status:           domain.TurnItemStatusFailed,
			Title:            extName,
			Failure: &domain.ProviderFailure{
				Class:     domain.FailureClassProviderError,
				Message:   msg,
				Retryable: &retryable,
			},
			StartedAt:   &now,
			CompletedAt: &now,
			UpdatedAt:   now,
		},
	})
}

func (s *Session) handleAsyncResponse(client *RPCClient, ev RPCRecord) {
	command := recordString(ev, "command")
	if command == "compact" {
		s.mu.Lock()
		turn := s.activeTurn
		var pending *compactSend
		if len(s.pendingCompactResps) > 0 {
			p := s.pendingCompactResps[0]
			s.pendingCompactResps = s.pendingCompactResps[1:]
			pending = &p
		}
		var compactTurn *activeTurn
		if pending != nil && turn != nil && pending.providerTurnID == turn.providerTurn.ID {
			compactTurn = turn
			compactTurn.manualCompactInFlight = false
		}
		success, hasSuccess := ev["success"].(bool)
		if !hasSuccess || compactTurn == nil {
			s.mu.Unlock()
			return
		}
		if success {
			shouldProbe := compactTurn.settleWhenIdle || (compactTurn.promptMayBeCmdOnly && !compactTurn.sawAgentActivity)
			settleAfter := compactTurn.settleWhenIdle
			gen := compactTurn.settleProbeGen
			s.mu.Unlock()
			if shouldProbe {
				go s.runSettleProbe(client, compactTurn, settleAfter, gen, 1)
			}
			return
		}
		if compactTurn.activeCompactionID != "" {
			s.mu.Unlock()
			return
		}
		if pending.kind == "steer" {
			shouldProbe := compactTurn.settleWhenIdle || (compactTurn.promptMayBeCmdOnly && !compactTurn.sawAgentActivity)
			settleAfter := compactTurn.settleWhenIdle
			gen := compactTurn.settleProbeGen
			s.mu.Unlock()
			if shouldProbe {
				go s.runSettleProbe(client, compactTurn, settleAfter, gen, 1)
			}
			return
		}
		if !compactTurn.compactionCancelled {
			errMsg := recordString(ev, "error")
			if errMsg == "" {
				errMsg = "Pi compact failed."
			}
			compactTurn.failure = &domain.ProviderFailure{
				Class:   domain.FailureClassProviderError,
				Message: errMsg,
			}
			s.mu.Unlock()
			s.finalizeTurn(client, compactTurn, true)
			return
		}
		shouldProbe := !compactTurn.sawAgentActivity
		gen := compactTurn.settleProbeGen
		s.mu.Unlock()
		if shouldProbe {
			go s.runSettleProbe(client, compactTurn, false, gen, 1)
		}
		return
	}

	responseID := recordString(ev, "id")
	s.mu.Lock()
	turn := s.activeTurn
	var pending *promptSend
	if command == "prompt" {
		idx := -1
		if responseID == "" && len(s.pendingPromptResps) > 0 {
			idx = 0
		} else {
			for i, p := range s.pendingPromptResps {
				if p.id == responseID {
					idx = i
					break
				}
			}
		}
		if idx >= 0 {
			p := s.pendingPromptResps[idx]
			s.pendingPromptResps = append(s.pendingPromptResps[:idx], s.pendingPromptResps[idx+1:]...)
			pending = &p
		}
	}
	var responseTurn *activeTurn
	if pending != nil && turn != nil && pending.providerTurnID == turn.providerTurn.ID {
		responseTurn = turn
	}
	success, hasSuccess := ev["success"].(bool)
	if hasSuccess && !success && s.nativeCompacting &&
		strings.HasPrefix(recordString(ev, "error"), compactingRejection) &&
		pending != nil && responseTurn != nil {
		idx := s.rejectedHeldCount
		if idx > len(s.heldPrompts) {
			idx = len(s.heldPrompts)
		}
		s.heldPrompts = append(s.heldPrompts[:idx], append([]promptSend{*pending}, s.heldPrompts[idx:]...)...)
		s.rejectedHeldCount++
		s.mu.Unlock()
		return
	}
	if hasSuccess && success && pending != nil && pending.kind == "turn_start" && responseTurn != nil &&
		recordString(recordField(ev, "data"), "disposition") == "handled" {
		responseTurn.promptMayBeCmdOnly = true
	}
	hasMorePending := false
	if responseTurn != nil {
		for _, p := range s.pendingPromptResps {
			if p.providerTurnID == responseTurn.providerTurn.ID {
				hasMorePending = true
				break
			}
		}
	}
	idleCandidate := responseTurn != nil &&
		(responseTurn.settleWhenIdle || (responseTurn.promptMayBeCmdOnly && !responseTurn.sawAgentActivity)) &&
		!hasMorePending

	if hasSuccess && success {
		var queuedSteer domain.MessageID
		if pending != nil && pending.messageID != "" && responseTurn != nil &&
			recordString(recordField(ev, "data"), "disposition") == "queued" {
			responseTurn.unreadSteers = append(responseTurn.unreadSteers, pending.messageID)
			queuedSteer = pending.messageID
		}
		settleAfter := responseTurn != nil && responseTurn.settleWhenIdle
		gen := 0
		if responseTurn != nil {
			gen = responseTurn.settleProbeGen
		}
		s.mu.Unlock()
		if queuedSteer != "" {
			s.emitSteerStatus(responseTurn, queuedSteer, "pending")
		}
		if idleCandidate {
			go s.runSettleProbe(client, responseTurn, settleAfter, gen, 1)
		}
		return
	}
	if !hasSuccess {
		s.mu.Unlock()
		return
	}
	if command == "steer" || (pending != nil && pending.kind == "steer") {
		settleAfter := responseTurn != nil && responseTurn.settleWhenIdle
		gen := 0
		if responseTurn != nil {
			gen = responseTurn.settleProbeGen
		}
		s.mu.Unlock()
		if idleCandidate {
			go s.runSettleProbe(client, responseTurn, settleAfter, gen, 1)
		}
		return
	}
	var failedTurn *activeTurn
	if command == "prompt" && pending != nil && pending.kind == "turn_start" {
		failedTurn = responseTurn
	} else if command == "parse" {
		failedTurn = turn
	}
	if failedTurn != nil {
		errMsg := recordString(ev, "error")
		if errMsg == "" {
			errMsg = "Pi rejected the prompt."
		}
		failedTurn.failure = &domain.ProviderFailure{
			Class:   domain.FailureClassProviderError,
			Message: errMsg,
		}
		s.mu.Unlock()
		s.finalizeTurn(client, failedTurn, true)
		return
	}
	s.mu.Unlock()
}

func (s *Session) runSettleProbe(client *RPCClient, turn *activeTurn, settleAfterActivity bool, gen int, attempt int) {
	data, err := client.Request(context.Background(), RPCRecord{"type": "get_state"}, 2*time.Second)
	s.mu.Lock()
	if s.activeTurn != turn || turn.settleProbeGen != gen || (!settleAfterActivity && turn.sawAgentActivity) || turn.activeCompactionID != "" {
		s.mu.Unlock()
		return
	}
	if turn.manualCompactInFlight || s.hasPendingForTurnLocked(turn.providerTurn.ID) {
		turn.settleWhenIdle = true
		s.mu.Unlock()
		return
	}
	if err != nil {
		if !settleAfterActivity {
			s.mu.Unlock()
			s.finalizeTurn(client, turn, true)
			return
		}
		if attempt < settleProbeMaxAttempts {
			s.mu.Unlock()
			time.Sleep(settleProbeRetryDelay)
			s.runSettleProbe(client, turn, true, gen, attempt+1)
			return
		}
		s.stopRequested = true
		s.mu.Unlock()
		client.Terminate()
		return
	}
	pendingCount, _ := recordInt(data, "pendingMessageCount")
	if !recordBool(data, "isStreaming") && !recordBool(data, "isCompacting") && pendingCount == 0 {
		turn.settleWhenIdle = false
		s.adoptLiveSessionFileLocked(data)
		s.mu.Unlock()
		s.finalizeTurn(client, turn, true)
		return
	}
	s.mu.Unlock()
}

func (s *Session) hasPendingForTurnLocked(turnID domain.ProviderTurnID) bool {
	for _, p := range s.pendingCompactResps {
		if p.providerTurnID == turnID {
			return true
		}
	}
	for _, p := range s.pendingPromptResps {
		if p.providerTurnID == turnID {
			return true
		}
	}
	return false
}

func (s *Session) captureTurnTreeRefs(ctx context.Context, client *RPCClient, timeout time.Duration) *turnTreeRefs {
	s.mu.Lock()
	cursorStale := s.leafCursorStale
	prevLeaf := s.lastKnownLeaf
	s.mu.Unlock()

	rec := RPCRecord{"type": "get_entries"}
	if !cursorStale && prevLeaf != "" {
		rec["since"] = prevLeaf
	}
	data, err := client.Request(ctx, rec, timeout)
	if err != nil {
		s.mu.Lock()
		s.leafCursorStale = true
		s.mu.Unlock()
		return nil
	}
	listing := parseSessionListing(data)
	if listing == nil {
		s.mu.Lock()
		s.leafCursorStale = true
		s.mu.Unlock()
		return nil
	}
	stopAt := ""
	if !cursorStale {
		stopAt = prevLeaf
	}
	walk := walkBranch(listing.Entries, listing.LeafID, stopAt)
	if walk == nil {
		s.mu.Lock()
		s.leafCursorStale = true
		s.mu.Unlock()
		return nil
	}
	s.mu.Lock()
	s.lastKnownLeaf = listing.LeafID
	s.leafCursorStale = false
	s.mu.Unlock()

	refs := &turnTreeRefs{leafID: listing.LeafID}
	if !cursorStale {
		if len(walk.UserEntryIDs) > 0 {
			refs.nativeTurnRef = strongRef(walk.UserEntryIDs[len(walk.UserEntryIDs)-1])
			refs.hasTurnRef = true
		} else if walk.EntryCount == 0 {
			refs.nativeTurnRef = nil
			refs.hasTurnRef = true
		}
	}
	return refs
}

func (s *Session) finalizeTurn(client *RPCClient, turn *activeTurn, captureTree bool) {
	s.mu.Lock()
	if s.activeTurn != turn {
		s.mu.Unlock()
		return
	}
	s.activeTurn = nil
	interrupted := turn.interrupted || turn.nativeAborted
	steers := append([]domain.MessageID(nil), turn.unreadSteers...)
	turn.unreadSteers = nil
	pendingList := make([]*pendingPrompt, 0, len(s.pendingPrompts))
	for id, p := range s.pendingPrompts {
		delete(s.pendingPrompts, id)
		pendingList = append(pendingList, p)
	}
	clear(s.customAnswerFollowUps)
	stopRefs := turn.stopTreeRefs
	reqTimeout := s.adapter.cfg.RequestTimeout
	s.mu.Unlock()

	now := time.Now().UTC()
	s.completeOpenStreamItems(turn)

	for _, p := range pendingList {
		s.cancelPrompt(client, p, now)
	}
	steerStatus := "completed"
	if interrupted {
		steerStatus = "cancelled"
	}
	for _, msgID := range steers {
		s.emitSteerStatus(turn, msgID, steerStatus)
	}

	var refs *turnTreeRefs
	if stopRefs != nil {
		refs = stopRefs
	} else if captureTree && client != nil {
		refs = s.captureTurnTreeRefs(context.Background(), client, reqTimeout)
	}

	s.mu.Lock()
	failure := turn.failure
	if interrupted {
		failure = nil
	}
	pturn := turn.providerTurn
	if refs != nil && refs.hasTurnRef {
		pturn.NativeTurnRef = refs.nativeTurnRef
	}
	if s.providerThread != nil && s.providerThread.NativeThreadRef != nil {
		refCopy := *s.providerThread.NativeThreadRef
		pturn.NativeThreadRef = &refCopy
	}
	if turn.reportedModel != "" {
		pturn.Model = turn.reportedModel
	}
	pturn.CompletedAt = &now
	termStatus := domain.RunStatusCompleted
	switch {
	case interrupted:
		pturn.Status = domain.ProviderTurnInterrupted
		termStatus = domain.RunStatusInterrupted
	case failure != nil:
		pturn.Status = domain.ProviderTurnFailed
		termStatus = domain.RunStatusFailed
	default:
		pturn.Status = domain.ProviderTurnCompleted
		termStatus = domain.RunStatusCompleted
	}

	var threadCopy *domain.ProviderThread
	if s.providerThread != nil {
		s.providerThread.Status = domain.ProviderThreadIdle
		if refs != nil {
			if refs.leafID != "" {
				s.providerThread.NativeConversationHeadRef = strongRef(refs.leafID)
			} else {
				s.providerThread.NativeConversationHeadRef = nil
			}
		}
		s.providerThread.UpdatedAt = now
		tc := *s.providerThread
		threadCopy = &tc
	}
	if failure != nil {
		s.providerSess.Status = domain.ProviderSessionError
		s.providerSess.LastError = failure.Message
	} else {
		s.providerSess.Status = domain.ProviderSessionReady
		s.providerSess.LastError = ""
	}
	s.providerSess.UpdatedAt = now
	sessCopy := s.providerSess
	s.mu.Unlock()

	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	pturnID := pturn.ID

	s.emit(provider.ProviderEvent{
		Type:             provider.EventTurnUpdated,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &pturnID,
		ProviderTurn:     &pturn,
	})
	if threadCopy != nil {
		s.emit(provider.ProviderEvent{
			Type:             provider.EventThreadUpdated,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			ProviderThreadID: &threadCopy.ID,
			ProviderThread:   threadCopy,
		})
	}
	s.emit(provider.ProviderEvent{
		Type:            provider.EventSessionUpdated,
		ThreadID:        turn.input.ThreadID,
		RunID:           &runID,
		ProviderSession: &sessCopy,
	})
	s.emit(provider.ProviderEvent{
		Type:              provider.EventTurnTerminal,
		ThreadID:          turn.input.ThreadID,
		RunID:             &runID,
		ProviderThreadID:  &ptID,
		ProviderTurnID:    &pturnID,
		ProviderTurn:      &pturn,
		RunOrdinal:        turn.input.RunOrdinal,
		TerminalStatus:    termStatus,
		Failure:           failure,
		ThreadDisposition: provider.ThreadDispositionReusable,
	})
}

func (s *Session) handleTransportClosed(client *RPCClient) {
	now := time.Now().UTC()
	s.mu.Lock()
	turn := s.activeTurn
	stopRequested := s.stopRequested
	unsolicited := s.unsolicitedDetected
	s.closed = true
	pendingList := make([]*pendingPrompt, 0, len(s.pendingPrompts))
	for id, p := range s.pendingPrompts {
		delete(s.pendingPrompts, id)
		pendingList = append(pendingList, p)
	}
	s.mu.Unlock()

	if turn != nil {
		s.mu.Lock()
		if !turn.interrupted && turn.failure == nil {
			msg := "Pi process exited unexpectedly."
			if downErr := client.DownErr(); downErr != nil {
				msg = downErr.Error()
			}
			turn.failure = &domain.ProviderFailure{
				Class:   domain.FailureClassTransportError,
				Message: msg,
			}
		}
		s.mu.Unlock()
		s.finalizeTurn(nil, turn, false)
	} else {
		for _, p := range pendingList {
			s.cancelPrompt(nil, p, now)
		}
	}

	var exitCodePtr *int
	if code, ok := client.ExitCode(); ok {
		exitCodePtr = &code
	}
	reason := ""
	status := domain.ProviderSessionStopped
	if unsolicited {
		status = domain.ProviderSessionError
		reason = unsolicitedErrorText
	} else if !stopRequested && turn != nil {
		status = domain.ProviderSessionError
		reason = "Pi process exited unexpectedly."
	}

	s.mu.Lock()
	s.providerSess.Status = status
	s.providerSess.LastError = reason
	s.providerSess.UpdatedAt = now
	sessCopy := s.providerSess
	s.mu.Unlock()

	s.emit(provider.ProviderEvent{
		Type:            provider.EventSessionUpdated,
		ProviderSession: &sessCopy,
	})
	s.emit(provider.ProviderEvent{
		Type:     provider.EventSessionExited,
		Reason:   reason,
		ExitCode: exitCodePtr,
	})
}

func (s *Session) reportLiveUsage(turn *activeTurn, usage any) {
	total, ok := recordInt(usage, "totalTokens")
	if !ok {
		inTok, _ := recordInt(usage, "input")
		outTok, _ := recordInt(usage, "output")
		cacheRead, _ := recordInt(usage, "cacheRead")
		cacheWrite, _ := recordInt(usage, "cacheWrite")
		total = inTok + outTok + cacheRead + cacheWrite
	}
	if total <= 0 {
		return
	}
	s.mu.Lock()
	if total == turn.lastUsedTokens {
		s.mu.Unlock()
		return
	}
	turn.lastUsedTokens = total
	cw := s.contextWindow
	s.mu.Unlock()

	inTok, _ := recordInt(usage, "input")
	outTok, _ := recordInt(usage, "output")
	cacheRead, _ := recordInt(usage, "cacheRead")
	tu := domain.TokenUsage{
		UsedTokens:        total,
		InputTokens:       inTok,
		CachedInputTokens: cacheRead,
		OutputTokens:      outTok,
		UpdatedAt:         time.Now().UTC(),
	}
	if cw > 0 {
		tu.MaxTokens = &cw
	}
	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	pturnID := turn.providerTurn.ID
	s.emit(provider.ProviderEvent{
		Type:             provider.EventTokenUsageUpdated,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &pturnID,
		TokenUsage:       &tu,
	})
}

func (s *Session) adoptLiveSessionFileLocked(stateData any) {
	if s.providerThread == nil {
		return
	}
	sessionFile := recordString(stateData, "sessionFile")
	if sessionFile == "" {
		return
	}
	prev := ""
	if s.providerThread.NativeThreadRef != nil {
		prev = s.providerThread.NativeThreadRef.NativeID
	}
	if sessionFile == prev {
		return
	}
	if prev != "" {
		if s.supersededFiles == nil {
			s.supersededFiles = make(map[string]struct{})
		}
		s.supersededFiles[prev] = struct{}{}
	}
	delete(s.supersededFiles, sessionFile)
	s.providerThread.NativeThreadRef = strongRef(sessionFile)
	s.lastNativeThreadID = sessionFile
}

func (s *Session) isLiveSessionLocked(ref *domain.ProviderRef) bool {
	if s.providerThread == nil {
		return false
	}
	wanted := ""
	if ref != nil {
		wanted = ref.NativeID
	}
	live := ""
	if s.providerThread.NativeThreadRef != nil {
		live = s.providerThread.NativeThreadRef.NativeID
	}
	if wanted == live {
		return true
	}
	_, superseded := s.supersededFiles[wanted]
	return wanted != "" && superseded
}

func (s *Session) emitSteerStatus(turn *activeTurn, messageID domain.MessageID, status string) {
	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	pturnID := turn.providerTurn.ID
	s.emit(provider.ProviderEvent{
		Type:             provider.EventSteerUpdated,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &pturnID,
		MessageID:        &messageID,
		SteerStatus:      status,
	})
}

func itemOrdinalLocked(turn *activeTurn, nativeItemID string) int {
	if ord, ok := turn.itemOrdinals[nativeItemID]; ok {
		return ord
	}
	ord := turn.nextItemOrdinal
	turn.nextItemOrdinal++
	turn.itemOrdinals[nativeItemID] = ord
	return ord
}

func compactRPCRecord(cmd *CompactCommand) RPCRecord {
	if cmd == nil || cmd.CustomInstructions == "" {
		return RPCRecord{"type": "compact"}
	}
	return RPCRecord{"type": "compact", "customInstructions": cmd.CustomInstructions}
}

func contentText(content any) string {
	if s, ok := content.(string); ok {
		return s
	}
	blocks, ok := content.([]any)
	if !ok {
		return ""
	}
	var b strings.Builder
	for _, block := range blocks {
		if recordString(block, "type") == "text" {
			b.WriteString(recordString(block, "text"))
		}
	}
	return b.String()
}

var allowToolPattern = regexp.MustCompile(`^Allow (\S+)\?$`)

func approvalRequestKind(title string) domain.RequestKind {
	match := allowToolPattern.FindStringSubmatch(title)
	if len(match) == 2 && containsString(FileChangeTools, match[1]) {
		return domain.RequestKindFileChange
	}
	return domain.RequestKindCommand
}

func buildPiQuestion(questionID, method, title string, ev RPCRecord) domain.UserInputQuestion {
	var options []domain.UserInputQuestionOption
	switch method {
	case "select":
		if rawOpts, ok := ev["options"].([]any); ok {
			for _, raw := range rawOpts {
				opt, ok := raw.(string)
				if !ok {
					continue
				}
				label := opt
				if label == "" {
					label = "Empty value"
				}
				options = append(options, domain.UserInputQuestionOption{
					Label:       label,
					Description: label,
					Value:       opt,
				})
			}
		}
	case "editor":
		options = nil
	default:
		options = []domain.UserInputQuestionOption{
			{
				Label:       "Submit empty value",
				Description: "Send an empty string to the extension.",
				Value:       "",
			},
		}
	}
	detail := strings.TrimSpace(recordString(ev, "message"))
	if detail == "" {
		detail = strings.TrimSpace(recordString(ev, "placeholder"))
	}
	qTitle := strings.TrimSpace(title)
	if qTitle == "" {
		qTitle = "Question"
	}
	header := "Question"
	question := qTitle
	if detail != "" {
		header = qTitle
		question = detail
	}
	q := domain.UserInputQuestion{
		ID:                questionID,
		Header:            header,
		Question:          question,
		Options:           options,
		AllowCustomAnswer: true,
	}
	if method == "editor" {
		q.InitialAnswer = recordString(ev, "prefill")
	}
	return q
}

func buildUIResponse(pending *pendingPrompt, decision *domain.ApprovalDecision, answers domain.UserInputAnswers) RPCRecord {
	if pending.method == "confirm" {
		if decision != nil {
			switch *decision {
			case domain.ApprovalAccept, domain.ApprovalAcceptForSession, domain.ApprovalAcceptAlways:
				return RPCRecord{"confirmed": true}
			case domain.ApprovalDecline:
				return RPCRecord{"confirmed": false}
			}
		}
		return RPCRecord{"cancelled": true}
	}
	if answers != nil {
		if raw, ok := answers[pending.questionID]; ok {
			if s, ok := raw.(string); ok {
				return RPCRecord{"value": s}
			}
		}
	}
	return RPCRecord{"cancelled": true}
}

func extensionDisplayName(extPath string) string {
	if extPath == "" {
		return "Pi extension"
	}
	clean := strings.ReplaceAll(extPath, "\\", "/")
	parts := strings.Split(clean, "/")
	var nonEmpty []string
	for _, p := range parts {
		if p != "" {
			nonEmpty = append(nonEmpty, p)
		}
	}
	if len(nonEmpty) == 0 {
		return "Pi extension"
	}
	last := nonEmpty[len(nonEmpty)-1]
	base := strings.TrimSuffix(last, filepath.Ext(last))
	if base == "index" && len(nonEmpty) >= 2 {
		base = nonEmpty[len(nonEmpty)-2]
	}
	if base == "" {
		return "Pi extension"
	}
	return base
}

func optionString(opts map[string]any, key string) string {
	if opts == nil {
		return ""
	}
	v, ok := opts[key]
	if !ok || v == nil {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func strongRef(nativeID string) *domain.ProviderRef {
	return &domain.ProviderRef{
		Driver:   DriverKind,
		NativeID: nativeID,
		Strength: domain.NativeRefStrong,
	}
}

func weakRef(nativeID string) *domain.ProviderRef {
	return &domain.ProviderRef{
		Driver:   DriverKind,
		NativeID: nativeID,
		Strength: domain.NativeRefWeak,
	}
}

func wrapPiError(err error) error {
	if err == nil {
		return nil
	}
	var adapterErr *provider.AdapterError
	if errors.As(err, &adapterErr) {
		return adapterErr
	}
	return &provider.AdapterError{
		Driver:  DriverKind,
		Class:   domain.FailureClassProviderError,
		Message: err.Error(),
		Err:     err,
	}
}
