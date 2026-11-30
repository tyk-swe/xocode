package muse

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

const DriverKind = domain.ProviderDriverKind("muse")

const (
	defaultFlushInterval = 50 * time.Millisecond
	maxCustomAnswerChars = 500
	defaultModelSentinel = "default"
)

var (
	_ provider.ProviderAdapter = (*Adapter)(nil)
	_ provider.ModelDiscoverer = (*Adapter)(nil)
	_ provider.SessionHandle   = (*Session)(nil)
)

var (
	toolsWithNativeRows = map[string]struct{}{
		"write_todos":        {},
		"request_user_input": {},
		"workflow":           {},
	}
	modelOutputKinds = map[string]struct{}{
		"agentMessage": {},
		"reasoning":    {},
		"toolCall":     {},
	}
	informationalNotifications = map[string]struct{}{
		"session/contextUsage":     {},
		"session/tokenUsage":       {},
		"session/todoListChanged":  {},
		"turn/retryScheduled":      {},
		"turn/modelRetryScheduled": {},
		"usage/changed":            {},
	}
)

type Config struct {
	InstanceID     domain.ProviderInstanceID
	DisplayName    string
	Binary         string
	Args           []string
	Env            []string
	DefaultModel   string
	Models         []string
	FlushInterval  time.Duration
	StartupTimeout time.Duration
	RequestTimeout time.Duration
}

type Adapter struct {
	cfg Config

	catalogMu        sync.RWMutex
	discoveredModels []provider.ModelInfo
}

func NewAdapter(cfg Config) *Adapter {
	if cfg.InstanceID == "" {
		cfg.InstanceID = domain.ProviderInstanceID(DriverKind)
	}
	if strings.TrimSpace(cfg.DisplayName) == "" {
		cfg.DisplayName = "Muse Code"
	}
	if strings.TrimSpace(cfg.Binary) == "" {
		cfg.Binary = "muse"
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = defaultFlushInterval
	}
	if cfg.StartupTimeout <= 0 {
		cfg.StartupTimeout = defaultStartupTimeout
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = defaultRequestTimeout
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
			CanRollbackThread:         false,
			CanForkThread:             false,
			CanForkFromTurn:           false,
			CanForkFromSubagentThread: false,
			ExposesNativeThreadID:     true,
		},
		Turns: domain.TurnCapabilities{
			ExposesNativeTurnID:                true,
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
			SupportsFileReadApproval:          true,
			SupportsFileChangeApproval:        true,
			SupportsApplyPatchApproval:        false,
			ApprovalsHaveNativeRequestIDs:     true,
			ApprovalCallbacksAreLiveOnly:      true,
			ApprovalsCanOriginateFromSubagent: true,
		},
		Planning: domain.PlanningCapabilities{
			EmitsPlanUpdated:            true,
			EmitsTodoList:               true,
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
			ProviderCanRollbackConversation: false,
			ProviderRollbackReturnsSnapshot: false,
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
				domain.RuntimeModeFullAccess,
			},
			SupportedInteractionModes: []domain.InteractionMode{
				domain.InteractionModeDefault,
			},
		},
	}
}

func (a *Adapter) buildEnv() []string {
	return MakeEnvironment(os.Environ(), a.cfg.Env)
}

func (a *Adapter) cachedModels() []provider.ModelInfo {
	a.catalogMu.RLock()
	defer a.catalogMu.RUnlock()
	out := make([]provider.ModelInfo, len(a.discoveredModels))
	for i, m := range a.discoveredModels {
		out[i] = provider.CloneModelInfo(m)
	}
	return out
}

func (a *Adapter) setCachedModels(models []provider.ModelInfo) {
	a.catalogMu.Lock()
	defer a.catalogMu.Unlock()
	out := make([]provider.ModelInfo, len(models))
	for i, m := range models {
		out[i] = provider.CloneModelInfo(m)
	}
	a.discoveredModels = out
}

func (a *Adapter) Probe(ctx context.Context) provider.ProbeResult {
	fallback := provider.MergeModelCatalog(nil, nil, a.cfg.Models)
	res := provider.ProbeResult{
		InstanceID:   a.cfg.InstanceID,
		Driver:       DriverKind,
		DisplayName:  a.cfg.DisplayName,
		DefaultModel: provider.ResolveDefaultModel(fallback, a.cfg.DefaultModel),
		Models:       fallback,
		Capabilities: a.Capabilities(),
	}

	execPath, err := exec.LookPath(a.cfg.Binary)
	if err != nil {
		res.Detail = "Muse Code CLI (`muse`) was not found. Install Muse Code and run `muse login` on this T3 server host."
		res.Error = err.Error()
		return res
	}
	res.ExecutablePath = execPath
	res.Installed = true

	env := a.buildEnv()
	version, detail, err := ProbeVersion(ctx, execPath, env)
	res.Version = version
	if err != nil {
		res.Detail = detail
		res.Error = err.Error()
		return res
	}

	models, err := DiscoverModelsViaMSP(ctx, execPath, a.cfg.Args, env, "", a.cfg.StartupTimeout)
	if err != nil {
		res.Detail = "Muse Code SDK could not read the model catalog. Check your Muse installation and run `muse login` on this T3 server host."
		res.Error = err.Error()
		return res
	}
	a.setCachedModels(models)

	merged := provider.MergeModelCatalog(models, nil, a.cfg.Models)
	res.Models = merged
	res.DefaultModel = provider.ResolveDefaultModel(merged, a.cfg.DefaultModel)
	res.Available = len(models) > 0
	if len(models) == 0 {
		res.Detail = "Muse Code returned no models. Run `muse login` on this T3 server host and refresh its status."
	} else if version != "" && !IsVersionSupported(version) {
		res.Detail = fmt.Sprintf("Muse Code %s is below the supported version (>=1.4.2).", version)
	}
	return res
}

func (a *Adapter) DiscoverModels(ctx context.Context) (provider.ModelCatalog, error) {
	execPath, err := exec.LookPath(a.cfg.Binary)
	if err != nil {
		return provider.ModelCatalog{}, err
	}
	models, err := DiscoverModelsViaMSP(ctx, execPath, a.cfg.Args, a.buildEnv(), "", a.cfg.StartupTimeout)
	if err != nil {
		return provider.ModelCatalog{}, err
	}
	a.setCachedModels(models)
	merged := provider.MergeModelCatalog(models, nil, a.cfg.Models)
	return provider.ModelCatalog{
		Models:       merged,
		DefaultModel: provider.ResolveDefaultModel(merged, a.cfg.DefaultModel),
		Source:       "live",
	}, nil
}

func (a *Adapter) OpenSession(ctx context.Context, input provider.OpenSessionInput) (provider.SessionHandle, error) {
	if input.RuntimePolicy.InteractionMode == domain.InteractionModePlan {
		return nil, &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassValidationError,
			Message: "Muse Code does not support dedicated Plan mode",
			Err:     provider.ErrUnsupported,
		}
	}

	cwd := strings.TrimSpace(input.RuntimePolicy.Cwd)
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	if canonical, err := filepath.EvalSymlinks(cwd); err == nil && canonical != "" {
		cwd = canonical
	}

	client, err := StartMSPClient(ctx, MSPClientOptions{
		Binary:         a.cfg.Binary,
		ExtraArgs:      a.cfg.Args,
		Cwd:            cwd,
		Env:            a.buildEnv(),
		ReadOnly:       false,
		RuntimeMode:    input.RuntimePolicy.RuntimeMode,
		StartupTimeout: a.cfg.StartupTimeout,
		OnServerReq: func(method string, _ json.RawMessage) (any, error) {
			if method == "approval/request" || method == "userInput/request" {
				return map[string]any{}, nil
			}
			return nil, fmt.Errorf("Unsupported Muse server request: %s", method)
		},
	})
	if err != nil {
		return nil, &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassTransportError,
			Message: err.Error(),
			Err:     err,
		}
	}

	now := time.Now().UTC()
	sessID := input.ProviderSessionID
	if sessID == "" {
		sessID = domain.NewProviderSessionID()
	}

	s := &Session{
		adapter:             a,
		sessionID:           sessID,
		appThreadID:         input.ThreadID,
		cwd:                 cwd,
		runtimePolicy:       input.RuntimePolicy,
		modelSelection:      input.ModelSelection,
		initialNativeThread: input.InitialNativeThread,
		client:              client,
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
		events:           make(chan provider.ProviderEvent, 256),
		pending:          make(map[domain.RuntimeRequestID]*pendingRequest),
		seenTerminals:    make(map[string]struct{}),
		observedChildren: make(map[string]*activeTurn),
		agentEndedAt:     make(map[string]time.Time),
		agentTitles:      make(map[string]string),
		pumpDone:         make(chan struct{}),
	}
	go s.runNotificationPump(client, s.pumpDone)
	return s, nil
}

type retryRow struct {
	method   string
	nativeID string
	itemID   domain.TurnItemID
	ordinal  int
	retry    domain.ProviderRetry
	cause    string
	code     string
	running  bool
}

type activeTurn struct {
	input              provider.StartTurnInput
	providerTurn       domain.ProviderTurn
	nativeID           string
	joined             map[string]struct{}
	items              map[string]MuseItem
	itemIDs            map[string]domain.TurnItemID
	msgIDs             map[string]domain.MessageID
	ordinals           map[string]int
	started            map[string]time.Time
	dirty              map[string]struct{}
	settledRequests    map[string]struct{}
	retries            []*retryRow
	done               chan struct{}
	doneOnce           sync.Once
	todoPlanID         domain.PlanID
	nextOrdinal        int
	flushScheduled     bool
	interruptRequested bool
	compact            bool
}

func (t *activeTurn) owns(turnID string) bool {
	if turnID == t.nativeID {
		return true
	}
	_, ok := t.joined[turnID]
	return ok
}

func (t *activeTurn) markDone() {
	t.doneOnce.Do(func() {
		close(t.done)
	})
}

type pendingRequest struct {
	kind     string // "approval" | "question"
	approval *MuseApproval
	question *MuseUserInput
	request  domain.RuntimeRequest
	decision *domain.ApprovalDecision
	answers  domain.UserInputAnswers
	shown    bool
}

type Session struct {
	adapter             *Adapter
	sessionID           domain.ProviderSessionID
	appThreadID         domain.ThreadID
	cwd                 string
	runtimePolicy       provider.RuntimePolicy
	modelSelection      domain.ModelSelection
	initialNativeThread string

	cmdMu sync.Mutex

	mu               sync.Mutex
	client           *MSPClient
	providerSess     domain.ProviderSession
	providerThread   *domain.ProviderThread
	nativeSessionID  string
	activeTurn       *activeTurn
	lastProviderTurn *domain.ProviderTurn
	latestSubUsage   *MuseSubscriptionUsage
	pending          map[domain.RuntimeRequestID]*pendingRequest
	seenTerminals    map[string]struct{}
	observedChildren map[string]*activeTurn
	agentEndedAt     map[string]time.Time
	agentTitles      map[string]string
	broken           bool
	closed           bool
	pumpDone         chan struct{}

	events        chan provider.ProviderEvent
	closeEventsMu sync.Mutex
	eventsClosed  bool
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
	s.events <- ev
}

func (s *Session) closeEvents() {
	s.closeEventsMu.Lock()
	defer s.closeEventsMu.Unlock()
	if !s.eventsClosed {
		s.eventsClosed = true
		close(s.events)
	}
}

func (s *Session) sendCommand(ctx context.Context, method string, params map[string]any, commandID string) (json.RawMessage, error) {
	s.mu.Lock()
	client := s.client
	nativeSessID := s.nativeSessionID
	timeout := s.adapter.cfg.RequestTimeout
	s.mu.Unlock()
	if client == nil {
		return nil, provider.ErrSessionStopped
	}
	merged := make(map[string]any, len(params)+1)
	if nativeSessID != "" {
		merged["sessionId"] = nativeSessID
	}
	for k, v := range params {
		merged[k] = v
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	raw, err := client.Command(reqCtx, method, merged, commandID)
	if err != nil {
		return nil, wrapMSPError(method, err)
	}
	return raw, nil
}

func (s *Session) sendReadRequest(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	s.mu.Lock()
	client := s.client
	nativeSessID := s.nativeSessionID
	timeout := s.adapter.cfg.RequestTimeout
	s.mu.Unlock()
	if client == nil {
		return nil, provider.ErrSessionStopped
	}
	merged := make(map[string]any, len(params)+1)
	if nativeSessID != "" {
		merged["sessionId"] = nativeSessID
	}
	for k, v := range params {
		merged[k] = v
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	raw, err := client.Request(reqCtx, method, merged)
	if err != nil {
		return nil, wrapMSPError(method, err)
	}
	return raw, nil
}

func (s *Session) EnsureThread(ctx context.Context, input provider.EnsureThreadInput) (domain.ProviderThread, error) {
	s.cmdMu.Lock()
	defer s.cmdMu.Unlock()
	return s.registerThread(ctx, input.ThreadID, input.ModelSelection, input.RuntimePolicy, input.Tools, nil)
}

func (s *Session) ResumeThread(ctx context.Context, input provider.ResumeThreadInput) (domain.ProviderThread, error) {
	s.cmdMu.Lock()
	defer s.cmdMu.Unlock()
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
	if s.closed || s.broken || s.client == nil {
		s.mu.Unlock()
		return domain.ProviderThread{}, &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassTransportError,
			Message: "Muse host is unavailable; reopen the session",
			Err:     provider.ErrSessionStopped,
		}
	}
	if s.activeTurn != nil {
		s.mu.Unlock()
		return domain.ProviderThread{}, &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassValidationError,
			Message: "Cannot change Muse sessions during an active turn",
			Err:     provider.ErrThreadInUse,
		}
	}
	if existing != nil && (existing.Driver != DriverKind || existing.ProviderInstanceID != s.adapter.cfg.InstanceID) {
		s.mu.Unlock()
		return domain.ProviderThread{}, &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassValidationError,
			Message: "Muse thread belongs to another provider instance",
			Err:     provider.ErrProtocol,
		}
	}
	requestedID := s.initialNativeThread
	if existing != nil && existing.NativeThreadRef != nil {
		requestedID = existing.NativeThreadRef.NativeID
	}
	if s.providerThread != nil {
		if (requestedID == "" || requestedID == s.nativeSessionID) &&
			(s.providerThread.AppThreadID == nil || *s.providerThread.AppThreadID == threadID) {
			pt := *s.providerThread
			s.mu.Unlock()
			return pt, nil
		}
		s.mu.Unlock()
		return domain.ProviderThread{}, &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassValidationError,
			Message: "Open a new host to attach another Muse session",
			Err:     provider.ErrProtocol,
		}
	}

	client := s.client
	hasSessionMCP := client.InitializeResult().HasCapability("sessionMcp")
	if tools != nil && strings.TrimSpace(tools.URL) != "" && !hasSessionMCP {
		s.mu.Unlock()
		return domain.ProviderThread{}, &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassProviderError,
			Message: "Update Muse Code to a version that supports session MCP servers",
			Err:     provider.ErrProtocol,
		}
	}

	nativeID := requestedID
	if nativeID == "" {
		nativeID = client.MintCommandID()
	}
	s.nativeSessionID = nativeID
	if threadID != "" {
		s.appThreadID = threadID
	}
	cwd := s.cwd
	mode := policy.RuntimeMode
	if mode == "" {
		mode = s.runtimePolicy.RuntimeMode
	}
	s.mu.Unlock()

	var mcpConfig map[string]any
	if tools != nil && strings.TrimSpace(tools.URL) != "" {
		mcpConfig = map[string]any{
			"mcpServers": map[string]any{
				"t3-code": map[string]any{
					"transport": "streamableHttp",
					"mode":      "optional",
					"url":       tools.URL,
					"headers": map[string]any{
						"Authorization": tools.Authorization(),
					},
				},
			},
		}
	}

	permProfile := PermissionProfile(mode)
	approvalMode := ApprovalMode(mode)
	startModel := s.resolveModelSlug(sel)

	var method string
	var params map[string]any
	if requestedID != "" {
		method = "session/resume"
		params = map[string]any{
			"excludeItems":      true,
			"permissionProfile": permProfile,
		}
		if mcpConfig != nil {
			params["config"] = mcpConfig
		}
	} else {
		method = "session/start"
		params = map[string]any{
			"workspaceRoot":     cwd,
			"providerId":        StrictProviderID,
			"approvalMode":      approvalMode,
			"permissionProfile": permProfile,
		}
		if mcpConfig != nil {
			params["config"] = mcpConfig
		}
		if startModel != "" {
			params["modelId"] = startModel
		}
	}

	raw, err := s.sendCommand(ctx, method, params, "")
	if err != nil {
		var mspErr *MSPError
		if requestedID != "" && errors.As(err, &mspErr) && (mspErr.Kind == "sessionNotFound" || mspErr.Kind == "notFound") {
			s.mu.Lock()
			s.nativeSessionID = ""
			s.mu.Unlock()
			return domain.ProviderThread{}, &provider.AdapterError{
				Driver:  DriverKind,
				Code:    provider.FailureNativeThreadUnavailable,
				Class:   domain.FailureClassProviderError,
				Message: err.Error(),
				Err:     fmt.Errorf("%w: %w", provider.ErrNativeThreadUnavailable, err),
			}
		}
		s.failHost(err)
		return domain.ProviderThread{}, err
	}

	var result MuseSessionResult
	if err := json.Unmarshal(raw, &result); err != nil {
		pErr := &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassProviderError,
			Message: "Invalid Muse protocol response",
			Err:     fmt.Errorf("%w: %w", provider.ErrProtocol, err),
		}
		s.failHost(pErr)
		return domain.ProviderThread{}, pErr
	}
	if result.Session.SessionID != nativeID {
		pErr := &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassProviderError,
			Message: "Muse returned a different session identity",
			Err:     provider.ErrProtocol,
		}
		s.failHost(pErr)
		return domain.ProviderThread{}, pErr
	}
	if result.History != nil && result.History.NoneReason == "projectionUnavailable" {
		pErr := &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassProviderError,
			Message: "Muse cannot stream this session because its live view is unavailable",
			Err:     provider.ErrProtocol,
		}
		s.failHost(pErr)
		return domain.ProviderThread{}, pErr
	}

	if requestedID != "" {
		if _, err := s.sendCommand(ctx, "session/setApprovalMode", map[string]any{
			"mode": approvalMode,
		}, ""); err != nil {
			s.failHost(err)
			return domain.ProviderThread{}, err
		}
	}

	now := time.Now().UTC()
	appTID := threadID
	sessID := s.sessionID
	var pt domain.ProviderThread
	if existing != nil {
		pt = *existing
		pt.ProviderSessionID = &sessID
		pt.NativeThreadRef = strongRef(result.Session.SessionID)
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

	s.mu.Lock()
	ptCopy := pt
	s.providerThread = &ptCopy
	if result.Session.ModelID != nil && *result.Session.ModelID != "" {
		s.providerSess.Model = *result.Session.ModelID
	} else if sel.Model != "" {
		s.providerSess.Model = sel.Model
	}
	s.providerSess.UpdatedAt = now
	s.mu.Unlock()

	s.emit(provider.ProviderEvent{
		Type:             provider.EventThreadUpdated,
		ProviderThreadID: &pt.ID,
		ProviderThread:   &pt,
	})
	return pt, nil
}

func (s *Session) StartTurn(ctx context.Context, input provider.StartTurnInput) error {
	s.cmdMu.Lock()
	defer s.cmdMu.Unlock()

	s.mu.Lock()
	if s.closed || s.broken || s.client == nil || !s.validateThreadLocked(input.ProviderThread) {
		s.mu.Unlock()
		return &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassValidationError,
			Message: "Muse thread is not attached to this host",
			Err:     provider.ErrProtocol,
		}
	}
	if s.activeTurn != nil {
		s.mu.Unlock()
		return &provider.AdapterError{
			Driver:  DriverKind,
			Code:    "previous_turn_active",
			Class:   domain.FailureClassValidationError,
			Message: "Muse already has an active turn; queue through the orchestrator",
			Err:     provider.ErrThreadInUse,
		}
	}
	if input.RuntimePolicy.InteractionMode == domain.InteractionModePlan {
		s.mu.Unlock()
		return &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassValidationError,
			Message: "Muse does not support dedicated Plan mode",
			Err:     provider.ErrUnsupported,
		}
	}
	if input.RuntimePolicy.RuntimeMode != "" && input.RuntimePolicy.RuntimeMode != s.runtimePolicy.RuntimeMode {
		s.mu.Unlock()
		return &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassValidationError,
			Message: "Runtime policy changes require a fresh Muse host",
			Err:     provider.ErrProtocol,
		}
	}
	client := s.client
	currentModel := s.providerSess.Model
	cwd := s.cwd
	s.mu.Unlock()

	isCompact := strings.TrimSpace(input.Message.Text) == "/compact"
	targetModel := s.resolveModelSlug(input.ModelSelection)
	effort := s.resolveEffort(input.ModelSelection, targetModel)

	var parts []map[string]any
	if !isCompact {
		var err error
		parts, err = buildInputParts(input.Message, input.AppContext)
		if err != nil {
			return err
		}
	}

	if targetModel != "" && currentModel != targetModel {
		if _, err := s.sendCommand(ctx, "session/setModel", map[string]any{
			"model": map[string]any{
				"modelId":    targetModel,
				"providerId": StrictProviderID,
			},
		}, ""); err != nil {
			return err
		}
		s.mu.Lock()
		s.providerSess.Model = targetModel
		currentModel = targetModel
		s.mu.Unlock()
	}

	nativeID := client.MintCommandID()
	now := time.Now().UTC()
	attemptID := input.AttemptID
	pturnID := domain.NewProviderTurnID()
	nativeRef := strongRef(nativeID)
	if isCompact {
		nativeRef.Strength = domain.NativeRefWeak
	}

	pturn := domain.ProviderTurn{
		ID:               pturnID,
		ProviderThreadID: input.ProviderThread.ID,
		NodeID:           input.RootNodeID,
		RunAttemptID:     &attemptID,
		NativeTurnRef:    nativeRef,
		Ordinal:          input.ProviderTurnOrdinal,
		Status:           domain.ProviderTurnRunning,
		Model:            currentModel,
		StartedAt:        &now,
	}
	turn := &activeTurn{
		input:           input,
		providerTurn:    pturn,
		nativeID:        nativeID,
		joined:          make(map[string]struct{}),
		items:           make(map[string]MuseItem),
		itemIDs:         make(map[string]domain.TurnItemID),
		msgIDs:          make(map[string]domain.MessageID),
		ordinals:        make(map[string]int),
		started:         make(map[string]time.Time),
		dirty:           make(map[string]struct{}),
		settledRequests: make(map[string]struct{}),
		done:            make(chan struct{}),
		nextOrdinal:     input.ProviderTurnOrdinal*100 + 1,
		compact:         isCompact,
	}

	s.mu.Lock()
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
	s.mu.Unlock()

	runID := input.RunID
	s.emit(provider.ProviderEvent{
		Type:             provider.EventTurnStarted,
		ThreadID:         input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &threadCopy.ID,
		ProviderTurnID:   &pturn.ID,
		ProviderTurn:     &pturn,
	})
	s.emit(provider.ProviderEvent{
		Type:             provider.EventThreadUpdated,
		ThreadID:         input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &threadCopy.ID,
		ProviderThread:   &threadCopy,
	})
	s.emit(provider.ProviderEvent{
		Type:            provider.EventSessionUpdated,
		ThreadID:        input.ThreadID,
		RunID:           &runID,
		ProviderSession: &sessCopy,
	})

	if isCompact {
		raw, err := s.sendCommand(ctx, "session/compact", map[string]any{}, nativeID)
		if err != nil {
			s.finishTurn(turn, domain.RunStatusFailed, err.Error(), provider.ThreadDispositionReusable, nil)
			return nil
		}
		var res MuseCompactResult
		if err := json.Unmarshal(raw, &res); err != nil {
			s.finishTurn(turn, domain.RunStatusFailed, "Invalid Muse compaction response", provider.ThreadDispositionReusable, nil)
			return nil
		}
		switch res.Status {
		case "accepted":
			return nil
		case "noop":
			msg := res.Reason
			if msg == "" {
				msg = "Muse has no context to compact."
			}
			s.finishTurn(turn, domain.RunStatusFailed, msg, provider.ThreadDispositionReusable, nil)
			return nil
		default:
			s.finishTurn(turn, domain.RunStatusFailed, fmt.Sprintf("Muse returned an unsupported compaction status: %s", res.Status), provider.ThreadDispositionReusable, nil)
			return nil
		}
	}

	allParts := make([]map[string]any, 0, len(parts)+1)
	allParts = append(allParts, map[string]any{
		"type": "text",
		"text": BuildRuntimeInstructions(currentModel, effort),
	})
	allParts = append(allParts, parts...)

	displayText := input.Message.Text
	if displayText == "" {
		displayText = "Image attachment"
	}
	turnParams := map[string]any{
		"input":          allParts,
		"displayText":    displayText,
		"workspaceRoots": []string{cwd},
		"ifBusy":         "queue",
	}
	if effort != "" {
		turnParams["reasoningEffort"] = effort
	}

	raw, err := s.sendCommand(ctx, "turn/start", turnParams, nativeID)
	if err != nil {
		s.finishTurn(turn, domain.RunStatusFailed, err.Error(), provider.ThreadDispositionReusable, nil)
		return err
	}
	var startRes MuseTurnStartResult
	if err := json.Unmarshal(raw, &startRes); err != nil || startRes.TurnID != nativeID {
		pErr := &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassProviderError,
			Message: "Muse admitted the turn under an unexpected identity",
			Err:     provider.ErrProtocol,
		}
		s.failHost(pErr)
		return pErr
	}
	return nil
}

func (s *Session) SteerTurn(ctx context.Context, input provider.SteerTurnInput) error {
	s.cmdMu.Lock()
	defer s.cmdMu.Unlock()

	s.mu.Lock()
	turn := s.activeTurn
	valid := turn != nil && turn.providerTurn.ID == input.ProviderTurnID && s.validateThreadLocked(input.ProviderThread) && !turn.compact
	s.mu.Unlock()
	if !valid {
		return &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassValidationError,
			Message: "This Muse turn cannot be steered",
			Err:     provider.ErrProtocol,
		}
	}

	parts, err := buildInputParts(input.Message, input.AppContext)
	if err != nil {
		return err
	}
	raw, err := s.sendCommand(ctx, "turn/steer", map[string]any{
		"expectedTurnId": turn.nativeID,
		"input":          parts,
	}, "")
	if err != nil {
		return err
	}
	var res MuseTurnStartResult
	if err := json.Unmarshal(raw, &res); err != nil || res.TurnID != turn.nativeID {
		return &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassProviderError,
			Message: "Muse steering targeted a different turn",
			Err:     provider.ErrProtocol,
		}
	}
	return nil
}

func (s *Session) InterruptTurn(ctx context.Context, input provider.InterruptTurnInput) error {
	s.cmdMu.Lock()
	defer s.cmdMu.Unlock()

	s.mu.Lock()
	turn := s.activeTurn
	if turn == nil && input.RequestRuntimeRestart && len(s.observedChildren) == 0 {
		s.mu.Unlock()
		return nil
	}
	if turn == nil || turn.providerTurn.ID != input.ProviderTurnID || !s.validateThreadLocked(input.ProviderThread) {
		s.mu.Unlock()
		return &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassValidationError,
			Message: "This Muse turn is no longer active",
			Err:     provider.ErrProtocol,
		}
	}
	turn.interruptRequested = true
	isCompact := turn.compact
	joined := make([]string, 0, len(turn.joined))
	for jid := range turn.joined {
		joined = append(joined, jid)
	}
	nativeID := turn.nativeID
	client := s.client
	timeout := s.adapter.cfg.RequestTimeout
	s.mu.Unlock()

	if isCompact {
		if client != nil {
			client.Close()
		}
		s.mu.Lock()
		s.broken = true
		s.mu.Unlock()
		s.finishTurn(turn, domain.RunStatusInterrupted, "", provider.ThreadDispositionBroken, nil)
		return nil
	}

	for _, jid := range joined {
		_, _ = s.sendCommand(ctx, "turn/interrupt", map[string]any{"turnId": jid}, "")
	}
	if _, err := s.sendCommand(ctx, "turn/interrupt", map[string]any{"turnId": nativeID}, ""); err != nil {
		return err
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-turn.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		err := &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassTransportError,
			Message: "Muse did not confirm interruption",
			Err:     provider.ErrInterruptTimeout,
		}
		s.failHost(err)
		return err
	}
}

func (s *Session) RespondToRuntimeRequest(ctx context.Context, input provider.RespondToRequestInput) error {
	s.mu.Lock()
	entry, ok := s.pending[input.RequestID]
	s.mu.Unlock()
	if !ok {
		return &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassValidationError,
			Message: "This Muse request is no longer pending",
			Err:     provider.ErrProtocol,
		}
	}

	if entry.kind == "approval" {
		return s.decideApproval(ctx, entry, input.Decision)
	}

	qReq := entry.question
	answers := make([]map[string]any, 0, len(qReq.Questions))
	for _, q := range qReq.Questions {
		values, err := extractAnswerValues(input.Answers, q.ID)
		if err != nil {
			return &provider.AdapterError{
				Driver:  DriverKind,
				Class:   domain.FailureClassValidationError,
				Message: err.Error(),
				Err:     provider.ErrProtocol,
			}
		}
		optionLabels := make(map[string]struct{}, len(q.Options))
		for _, opt := range q.Options {
			optionLabels[opt.Label] = struct{}{}
		}
		var selected []string
		var custom []string
		for _, v := range values {
			if _, isOpt := optionLabels[v]; isOpt {
				selected = append(selected, v)
			} else {
				custom = append(custom, v)
			}
		}
		freeText := strings.Join(custom, "\n")
		if len([]rune(freeText)) > maxCustomAnswerChars || (freeText == "" && len(selected) == 0) {
			return &provider.AdapterError{
				Driver:  DriverKind,
				Class:   domain.FailureClassValidationError,
				Message: "Muse needs a nonempty answer with at most 500 custom characters",
				Err:     provider.ErrProtocol,
			}
		}
		if q.Selection.Mode == "single" && len(selected) > 1 {
			return &provider.AdapterError{
				Driver:  DriverKind,
				Class:   domain.FailureClassValidationError,
				Message: "Muse question selection count is invalid",
				Err:     provider.ErrProtocol,
			}
		}
		if len(selected) > 0 {
			if q.Selection.MinSelections != nil && len(selected) < *q.Selection.MinSelections {
				return &provider.AdapterError{
					Driver:  DriverKind,
					Class:   domain.FailureClassValidationError,
					Message: "Muse question selection count is invalid",
					Err:     provider.ErrProtocol,
				}
			}
			if q.Selection.MaxSelections != nil && len(selected) > *q.Selection.MaxSelections {
				return &provider.AdapterError{
					Driver:  DriverKind,
					Class:   domain.FailureClassValidationError,
					Message: "Muse question selection count is invalid",
					Err:     provider.ErrProtocol,
				}
			}
		}
		ans := map[string]any{"questionId": q.ID}
		if len(selected) > 0 {
			if q.Selection.Mode == "single" {
				ans["selectedLabel"] = selected[0]
			} else {
				ans["selectedLabels"] = selected
			}
		}
		if freeText != "" {
			if len(selected) > 0 {
				ans["note"] = freeText
			} else {
				ans["freeText"] = freeText
			}
		}
		answers = append(answers, ans)
	}

	s.mu.Lock()
	entry.answers = input.Answers
	s.mu.Unlock()

	if _, err := s.sendCommand(ctx, "userInput/answer", map[string]any{
		"userInputId": qReq.UserInputID,
		"answers":     answers,
	}, ""); err != nil {
		s.mu.Lock()
		entry.answers = nil
		s.mu.Unlock()
		return err
	}
	return nil
}

func (s *Session) decideApproval(ctx context.Context, entry *pendingRequest, decision *domain.ApprovalDecision) error {
	if entry.approval == nil || decision == nil {
		return &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassValidationError,
			Message: "Muse did not offer this approval decision",
			Err:     provider.ErrProtocol,
		}
	}
	choices := ResolveApprovalChoices(*entry.approval)
	choice, ok := choices[*decision]
	if !ok {
		return &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassValidationError,
			Message: "Muse did not offer this approval decision",
			Err:     provider.ErrProtocol,
		}
	}
	s.mu.Lock()
	decCopy := *decision
	entry.decision = &decCopy
	s.mu.Unlock()

	_, err := s.sendCommand(ctx, "approval/decide", map[string]any{
		"approvalId":    entry.approval.ApprovalID,
		"requirementId": entry.approval.CurrentRequirementID,
		"choiceId":      choice.ChoiceID,
	}, "")
	if err != nil {
		s.mu.Lock()
		entry.decision = nil
		s.mu.Unlock()
		return err
	}
	return nil
}

func (s *Session) ReadThreadSnapshot(ctx context.Context, providerThread domain.ProviderThread) (provider.ThreadSnapshot, error) {
	s.cmdMu.Lock()
	defer s.cmdMu.Unlock()

	s.mu.Lock()
	valid := s.validateThreadLocked(providerThread)
	nativeSessID := s.nativeSessionID
	s.mu.Unlock()
	if !valid {
		return provider.ThreadSnapshot{}, &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassValidationError,
			Message: "Snapshot requested for a different Muse thread",
			Err:     provider.ErrProtocol,
		}
	}

	raw, err := s.sendReadRequest(ctx, "session/read", map[string]any{"excludeItems": false})
	if err != nil {
		return provider.ThreadSnapshot{}, err
	}
	var res MuseSessionResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return provider.ThreadSnapshot{}, &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassProviderError,
			Message: "Invalid Muse session/read response",
			Err:     err,
		}
	}
	if res.Session.SessionID != nativeSessID {
		return provider.ThreadSnapshot{}, &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassProviderError,
			Message: "Muse snapshot belongs to a different session",
			Err:     provider.ErrProtocol,
		}
	}

	var items []MuseItem
	if res.History != nil {
		if len(res.History.Items) > 0 {
			items = res.History.Items
		} else if res.History.Snapshot != nil {
			items = res.History.Snapshot.State.Items
		}
	}

	now := time.Now().UTC()
	threadID := s.appThreadID
	if providerThread.AppThreadID != nil {
		threadID = *providerThread.AppThreadID
	}
	messages := make([]domain.ConversationMessage, 0, len(items))
	for _, item := range items {
		if item.Kind != "agentMessage" && item.Kind != "userMessage" {
			continue
		}
		role := domain.MessageRoleUser
		createdBy := domain.ActorUser
		if item.Kind == "agentMessage" {
			role = domain.MessageRoleAssistant
			createdBy = domain.ActorAgent
		}
		messages = append(messages, domain.ConversationMessage{
			ID:             domain.NewMessageID(),
			ThreadID:       threadID,
			Role:           role,
			Text:           item.Text,
			Streaming:      item.Status == "inProgress",
			CreatedBy:      createdBy,
			CreationSource: domain.CreationSourceProvider,
			CreatedAt:      now,
			UpdatedAt:      now,
		})
	}

	s.mu.Lock()
	var reqs []domain.RuntimeRequest
	for _, entry := range s.pending {
		if entry.shown {
			reqs = append(reqs, entry.request)
		}
	}
	s.mu.Unlock()

	return provider.ThreadSnapshot{
		ProviderThread:  providerThread,
		Messages:        messages,
		RuntimeRequests: reqs,
		RawPayload:      items,
	}, nil
}

func (s *Session) RollbackThread(_ context.Context, _ provider.RollbackThreadInput) (provider.ThreadSnapshot, error) {
	return provider.ThreadSnapshot{}, &provider.AdapterError{
		Driver:  DriverKind,
		Class:   domain.FailureClassValidationError,
		Message: "Muse Code does not support conversation rollback in T3 Code.",
		Err:     provider.ErrRollbackUnsupported,
	}
}

func (s *Session) ForkThread(_ context.Context, _ provider.ForkThreadInput) (domain.ProviderThread, error) {
	return domain.ProviderThread{}, &provider.AdapterError{
		Driver:  DriverKind,
		Class:   domain.FailureClassValidationError,
		Message: "Muse Code does not support native forks in T3 Code.",
		Err:     provider.ErrForkUnsupported,
	}
}

func (s *Session) Close(_ context.Context) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	client := s.client
	pumpDone := s.pumpDone
	s.mu.Unlock()

	if client != nil {
		client.Close()
	}
	if pumpDone != nil {
		<-pumpDone
	} else {
		s.closeEvents()
	}
	return nil
}

func (s *Session) runNotificationPump(client *MSPClient, pumpDone chan struct{}) {
	defer close(pumpDone)
	defer s.closeEvents()

	for notif := range client.Notifications() {
		if err := s.handleNotification(notif.Method, notif.Params); err != nil {
			if _, ok := informationalNotifications[notif.Method]; !ok {
				s.failHost(err)
			}
		}
	}

	s.mu.Lock()
	closed := s.closed
	broken := s.broken
	turn := s.activeTurn
	s.mu.Unlock()

	if !closed && !broken {
		cause := client.DownErr()
		if cause == nil {
			cause = errors.New("Muse connection closed unexpectedly")
		}
		s.failHost(cause)
	} else if turn != nil {
		s.finishTurn(turn, domain.RunStatusCancelled, "Muse session closed", provider.ThreadDispositionBroken, nil)
	}

	var exitCodePtr *int
	if code, ok := client.ExitCode(); ok {
		exitCodePtr = &code
	}
	reason := ""
	if !closed && client.DownErr() != nil {
		reason = client.DownErr().Error()
	}
	s.emit(provider.ProviderEvent{
		Type:     provider.EventSessionExited,
		Reason:   reason,
		ExitCode: exitCodePtr,
	})
}

func (s *Session) handleNotification(method string, raw json.RawMessage) error {
	if method == "usage/changed" {
		var usage MuseSubscriptionUsage
		if err := json.Unmarshal(raw, &usage); err != nil {
			return err
		}
		s.mu.Lock()
		s.latestSubUsage = &usage
		s.mu.Unlock()
		return nil
	}

	var envelope struct {
		SessionID      string          `json:"sessionId"`
		TurnID         string          `json:"turnId"`
		SubagentOrigin json.RawMessage `json:"subagentOrigin"`
		ApprovalID     string          `json:"approvalId"`
		UserInputID    string          `json:"userInputId"`
		Decision       string          `json:"decision"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return err
	}

	s.mu.Lock()
	nativeSessID := s.nativeSessionID
	s.mu.Unlock()
	if envelope.SessionID != nativeSessID {
		return nil
	}
	if method == "view/gap" {
		return errors.New("Muse delivery gap requires session recovery")
	}

	if method == "session/contextUsage" {
		var usage MuseContextUsage
		if err := json.Unmarshal(raw, &usage); err != nil {
			return err
		}
		now := time.Now().UTC()
		tu := domain.TokenUsage{
			UsedTokens: usage.UsedTokens,
			MaxTokens:  usage.WindowTokens,
			UpdatedAt:  now,
		}
		s.mu.Lock()
		if s.providerThread != nil {
			if tu.MaxTokens == nil && s.providerThread.ContextUsage != nil {
				tu.MaxTokens = s.providerThread.ContextUsage.MaxTokens
			}
			tuCopy := tu
			s.providerThread.ContextUsage = &tuCopy
		}
		var runID *domain.RunID
		var ptID *domain.ProviderThreadID
		var pturnID *domain.ProviderTurnID
		if s.activeTurn != nil {
			rid := s.activeTurn.input.RunID
			runID = &rid
			tid := s.activeTurn.providerTurn.ID
			pturnID = &tid
		}
		if s.providerThread != nil {
			pid := s.providerThread.ID
			ptID = &pid
		}
		s.mu.Unlock()
		s.emit(provider.ProviderEvent{
			Type:             provider.EventTokenUsageUpdated,
			RunID:            runID,
			ProviderThreadID: ptID,
			ProviderTurnID:   pturnID,
			TokenUsage:       &tu,
		})
		return nil
	}

	// Subagent child approvals carry their own run ID and can outlive parent turns.
	if len(envelope.SubagentOrigin) > 0 && string(envelope.SubagentOrigin) != "null" && strings.HasPrefix(method, "approval/") {
		return s.handleRequestNotification(method, raw, nil)
	}

	if method == "item/started" || method == "item/updated" || method == "item/completed" {
		var ev MuseItemEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return err
		}
		item := ev.Item
		s.mu.Lock()
		owner := s.observedChildren[item.ItemID]
		active := s.activeTurn
		if owner != nil && owner != active && item.TurnID == owner.nativeID {
			prev, hasPrev := owner.items[item.ItemID]
			if !hasPrev || item.Revision > prev.Revision {
				owner.items[item.ItemID] = item
				s.mu.Unlock()
				s.publishItem(owner, item, "")
				return nil
			}
			s.mu.Unlock()
			return nil
		}
		s.mu.Unlock()
	}

	if method == "turn/started" && envelope.TurnID != "" {
		s.mu.Lock()
		if s.activeTurn != nil && !s.activeTurn.compact && envelope.TurnID != s.activeTurn.nativeID {
			s.activeTurn.joined[envelope.TurnID] = struct{}{}
		}
		s.mu.Unlock()
		return nil
	}

	s.mu.Lock()
	turn := s.activeTurn
	s.mu.Unlock()
	if turn == nil {
		return nil
	}
	if envelope.TurnID != "" && !turn.owns(envelope.TurnID) && !turn.compact {
		return nil
	}

	switch method {
	case "item/started", "item/updated", "item/completed":
		var ev MuseItemEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return err
		}
		item := ev.Item
		if item.TurnID != "" && !turn.owns(item.TurnID) && !(turn.compact && item.Kind == "compaction") {
			return nil
		}
		s.mu.Lock()
		prev, hasPrev := turn.items[item.ItemID]
		if hasPrev && prev.Revision >= item.Revision {
			s.mu.Unlock()
			return nil
		}
		_, isModelOut := modelOutputKinds[item.Kind]
		turn.items[item.ItemID] = item
		delete(turn.dirty, item.ItemID)
		s.mu.Unlock()

		if method == "item/started" && isModelOut {
			s.settleRetries(turn, domain.TurnItemStatusCompleted)
		}
		s.publishItem(turn, item, "")
		if turn.compact && item.Kind == "compaction" && item.Status != "inProgress" {
			term := domain.RunStatusFailed
			if item.Status == "completed" && (item.Outcome == "" || item.Outcome == "compacted") {
				term = domain.RunStatusCompleted
			} else if item.Status == "cancelled" {
				term = domain.RunStatusCancelled
			}
			detail := firstNonEmpty(item.FailureReason, item.Reason)
			s.finishTurn(turn, term, detail, provider.ThreadDispositionReusable, nil)
		}

	case "item/delta":
		var delta MuseDelta
		if err := json.Unmarshal(raw, &delta); err != nil {
			return err
		}
		s.mu.Lock()
		prev, ok := turn.items[delta.ItemID]
		if !ok || prev.Status != "inProgress" {
			s.mu.Unlock()
			return nil
		}
		field := delta.Field
		if field == "" {
			field = "text"
		}
		changed := false
		switch {
		case field == "text":
			prev.Text += delta.Delta
			changed = true
		case field == "output" || field == "visibleOutput":
			prev.VisibleOutput += delta.Delta
			changed = true
		case strings.HasPrefix(field, "summary."):
			if idx, err := strconv.Atoi(strings.TrimPrefix(field, "summary.")); err == nil && idx >= 0 && idx < 100 {
				if idx >= len(prev.Summary) {
					grown := make([]string, idx+1)
					copy(grown, prev.Summary)
					prev.Summary = grown
				}
				prev.Summary[idx] += delta.Delta
				changed = true
			}
		}
		if !changed {
			s.mu.Unlock()
			return nil
		}
		turn.items[delta.ItemID] = prev
		turn.dirty[delta.ItemID] = struct{}{}
		shouldSchedule := !turn.flushScheduled
		if shouldSchedule {
			turn.flushScheduled = true
		}
		interval := s.adapter.cfg.FlushInterval
		s.mu.Unlock()

		if shouldSchedule {
			time.AfterFunc(interval, func() {
				s.flushDirtyItems(turn)
			})
		}

	case "turn/completed":
		if turn.compact {
			return nil
		}
		var done MuseTurnCompleted
		if err := json.Unmarshal(raw, &done); err != nil {
			return err
		}
		if done.TurnID != turn.nativeID {
			return nil
		}
		status := domain.RunStatusFailed
		switch done.Terminal {
		case "completed":
			status = domain.RunStatusCompleted
		case "cancelled":
			s.mu.Lock()
			wasInt := turn.interruptRequested
			s.mu.Unlock()
			if wasInt {
				status = domain.RunStatusInterrupted
			} else {
				status = domain.RunStatusCancelled
			}
		}
		detail := done.Reason
		var quotaResetMs *float64
		if done.Error != nil {
			if done.Error.Message != "" {
				detail = done.Error.Message
			}
			if done.Error.Quota != nil {
				v := done.Error.Quota.ResetsAtMs
				quotaResetMs = &v
			}
		}
		s.finishTurn(turn, status, detail, provider.ThreadDispositionReusable, quotaResetMs)

	case "approval/requested", "approval/updated", "approval/resolved",
		"userInput/requested", "userInput/settled":
		return s.handleRequestNotification(method, raw, turn)

	case "session/tokenUsage":
		var ev MuseTokenUsageEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return err
		}
		s.settleRetries(turn, domain.TurnItemStatusCompleted)
		cached := ev.Usage.CachedTokens
		if ev.Usage.CacheReadTokens != nil {
			cached = *ev.Usage.CacheReadTokens
		}
		s.mu.Lock()
		used := ev.PromptTokens + ev.Usage.OutputTokens
		var maxTok *int
		if s.providerThread != nil && s.providerThread.ContextUsage != nil {
			used = s.providerThread.ContextUsage.UsedTokens
			maxTok = s.providerThread.ContextUsage.MaxTokens
		}
		s.mu.Unlock()
		tu := domain.TokenUsage{
			UsedTokens:            used,
			MaxTokens:             maxTok,
			InputTokens:           ev.Usage.InputTokens,
			CachedInputTokens:     cached,
			OutputTokens:          ev.Usage.OutputTokens,
			ReasoningOutputTokens: ev.Usage.ReasoningTokens,
			UpdatedAt:             time.Now().UTC(),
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

	case "session/todoListChanged":
		var todo MuseTodoList
		if err := json.Unmarshal(raw, &todo); err != nil {
			return err
		}
		steps := make([]domain.PlanStep, 0, len(todo.Items))
		allDone := true
		for idx, item := range todo.Items {
			text := strings.TrimSpace(item.Text)
			if text == "" || item.Status == "cancelled" {
				continue
			}
			st := "pending"
			switch item.Status {
			case "completed":
				st = "completed"
			case "inProgress":
				st = "running"
				allDone = false
			default:
				allDone = false
			}
			steps = append(steps, domain.PlanStep{
				ID:     fmt.Sprintf("%s:todo:%d", turn.nativeID, idx),
				Text:   text,
				Status: st,
			})
		}
		s.mu.Lock()
		if turn.todoPlanID == "" {
			turn.todoPlanID = domain.NewPlanID()
		}
		planID := turn.todoPlanID
		s.mu.Unlock()
		planStatus := domain.PlanStatusActive
		if len(steps) > 0 && allDone {
			planStatus = domain.PlanStatusCompleted
		}
		runID := turn.input.RunID
		ptID := turn.input.ProviderThread.ID
		pturnID := turn.providerTurn.ID
		s.emit(provider.ProviderEvent{
			Type:             provider.EventPlanUpdated,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &pturnID,
			Plan: &domain.PlanArtifact{
				ID:       planID,
				ThreadID: turn.input.ThreadID,
				RunID:    &runID,
				NodeID:   turn.input.RootNodeID,
				Kind:     domain.PlanKindTodoList,
				Status:   planStatus,
				Steps:    steps,
			},
		})

	case "turn/retryScheduled", "turn/modelRetryScheduled":
		var retry MuseRetryScheduled
		if err := json.Unmarshal(raw, &retry); err != nil {
			return err
		}
		cause := retry.Reason
		if cause == "" {
			if retry.HTTPStatus != nil {
				cause = fmt.Sprintf("Model request failed (HTTP %d)", *retry.HTTPStatus)
			} else if retry.ErrorKind != "" {
				cause = fmt.Sprintf("Model request failed (%s)", retry.ErrorKind)
			} else {
				cause = "Model request failed"
			}
		}
		maxAttempts := retry.MaxAttempts - 1
		if maxAttempts < 1 {
			maxAttempts = 1
		}
		delayMs := int(retry.RetryDelayMs)
		s.mu.Lock()
		existingIdx := -1
		if retry.Attempt > 1 {
			for i := len(turn.retries) - 1; i >= 0; i-- {
				if turn.retries[i].method == method {
					existingIdx = i
					break
				}
			}
		}
		var row *retryRow
		if existingIdx >= 0 {
			row = turn.retries[existingIdx]
			row.retry = domain.ProviderRetry{Attempt: retry.Attempt, MaxAttempts: &maxAttempts, RetryDelayMs: &delayMs}
			row.cause = cause
			row.code = retry.ErrorKind
			row.running = true
		} else {
			nativeID := "retry:" + retry.SourceRange.First.ID
			row = &retryRow{
				method:   method,
				nativeID: nativeID,
				itemID:   domain.NewTurnItemID(),
				ordinal:  s.itemOrdinalLocked(turn, nativeID),
				retry:    domain.ProviderRetry{Attempt: retry.Attempt, MaxAttempts: &maxAttempts, RetryDelayMs: &delayMs},
				cause:    cause,
				code:     retry.ErrorKind,
				running:  true,
			}
			turn.retries = append(turn.retries, row)
		}
		s.mu.Unlock()
		s.emitRetry(turn, row, domain.TurnItemStatusRunning)
	}
	return nil
}

func (s *Session) handleRequestNotification(method string, raw json.RawMessage, turn *activeTurn) error {
	switch method {
	case "approval/requested", "approval/updated":
		var approval MuseApproval
		if err := json.Unmarshal(raw, &approval); err != nil {
			return err
		}
		if method == "approval/updated" {
			s.mu.Lock()
			found := false
			for _, p := range s.pending {
				if p.kind == "approval" && p.approval != nil && p.approval.ApprovalID == approval.ApprovalID {
					found = true
					break
				}
			}
			s.mu.Unlock()
			if !found {
				return nil
			}
		}
		s.publishApprovalRequest(approval)
		return nil

	case "userInput/requested":
		var req MuseUserInput
		if err := json.Unmarshal(raw, &req); err != nil {
			return err
		}
		s.publishUserInputRequest(req)
		return nil

	case "approval/resolved", "userInput/settled":
		var ev struct {
			ApprovalID  string `json:"approvalId"`
			UserInputID string `json:"userInputId"`
			Decision    string `json:"decision"`
		}
		if err := json.Unmarshal(raw, &ev); err != nil {
			return err
		}
		isApproval := method == "approval/resolved"
		id := ev.UserInputID
		kindPrefix := "question:"
		if isApproval {
			id = ev.ApprovalID
			kindPrefix = "approval:"
		}
		s.mu.Lock()
		if turn != nil && id != "" {
			turn.settledRequests[kindPrefix+id] = struct{}{}
		}
		var match *pendingRequest
		for _, p := range s.pending {
			if p.request.NativeRequestRef != nil && p.request.NativeRequestRef.NativeID == id {
				match = p
				break
			}
		}
		if match != nil && isApproval && match.decision == nil && ev.Decision != "" {
			if dec, ok := MapApprovalDecision(MuseApprovalChoice{Decision: ev.Decision, Scope: "once"}); ok {
				match.decision = &dec
			}
		}
		s.mu.Unlock()
		if match != nil {
			s.resolvePending(match, domain.RuntimeRequestResolved)
		}
		s.updateSessionWaitingStatus()
		return nil
	}
	return nil
}

func (s *Session) publishApprovalRequest(approval MuseApproval) {
	isChild := approval.SubagentOrigin != nil
	s.mu.Lock()
	var turn *activeTurn
	if !isChild {
		turn = s.activeTurn
	}
	if s.providerThread == nil || (!isChild && turn == nil) || approval.SessionID != s.nativeSessionID {
		s.mu.Unlock()
		return
	}
	if turn != nil && approval.TurnID != "" && !turn.owns(approval.TurnID) {
		s.mu.Unlock()
		return
	}
	if turn != nil {
		if _, settled := turn.settledRequests["approval:"+approval.ApprovalID]; settled {
			s.mu.Unlock()
			return
		}
	}
	var prev *pendingRequest
	for _, p := range s.pending {
		if p.kind == "approval" && p.request.NativeRequestRef != nil && p.request.NativeRequestRef.NativeID == approval.ApprovalID {
			prev = p
			break
		}
	}

	reqKind := domain.RequestKindPermission
	switch approval.Subject.Kind {
	case "shell":
		reqKind = domain.RequestKindCommand
	case "fileAccess":
		if approval.Subject.Access == "read" {
			reqKind = domain.RequestKindFileRead
		} else {
			reqKind = domain.RequestKindFileChange
		}
	}
	prompt := firstNonEmpty(
		approval.Subject.Command,
		approval.Subject.Path,
		approval.Subject.Host,
		approval.Subject.Target,
		approval.ToolName,
		"Muse requests permission",
	)

	now := time.Now().UTC()
	reqID := domain.NewRuntimeRequestID()
	createdAt := now
	if prev != nil {
		reqID = prev.request.ID
		createdAt = prev.request.CreatedAt
	}
	var runID *domain.RunID
	var pturnID *domain.ProviderTurnID
	if turn != nil {
		rid := turn.input.RunID
		runID = &rid
		tid := turn.providerTurn.ID
		pturnID = &tid
	}
	sessID := s.sessionID
	threadID := s.appThreadID
	if turn != nil {
		threadID = turn.input.ThreadID
	}
	runtimeReq := domain.RuntimeRequest{
		ID:               reqID,
		ThreadID:         threadID,
		RunID:            runID,
		NodeID:           domain.NewNodeID(),
		ProviderTurnID:   pturnID,
		NativeRequestRef: strongRef(approval.ApprovalID),
		Kind:             reqKind,
		Status:           domain.RuntimeRequestPending,
		Prompt:           prompt,
		Options:          ApprovalOptions(approval),
		ResponseCapability: domain.RuntimeRequestResponseCapability{
			Type:              "live",
			ProviderSessionID: &sessID,
		},
		CreatedAt: createdAt,
	}

	// Muse does not propagate allowAll to workflow children; auto-accept them in full-access mode.
	autoApprove := isChild && s.runtimePolicy.RuntimeMode == domain.RuntimeModeFullAccess
	shown := !autoApprove || (prev != nil && prev.shown)
	approvalCopy := approval
	entry := &pendingRequest{
		kind:     "approval",
		approval: &approvalCopy,
		request:  runtimeReq,
		shown:    shown,
	}
	s.pending[reqID] = entry
	s.mu.Unlock()

	if shown {
		s.showRequest(entry)
	}
	if autoApprove {
		go func() {
			dec := domain.ApprovalAccept
			if err := s.decideApproval(context.Background(), entry, &dec); err != nil {
				s.mu.Lock()
				stillSame := !s.closed && !s.broken && s.pending[reqID] == entry
				if stillSame {
					entry.shown = true
				}
				s.mu.Unlock()
				if stillSame {
					s.showRequest(entry)
				}
			}
		}()
	}
}

func (s *Session) publishUserInputRequest(req MuseUserInput) {
	s.mu.Lock()
	turn := s.activeTurn
	if s.providerThread == nil || turn == nil || req.SessionID != s.nativeSessionID {
		s.mu.Unlock()
		return
	}
	if req.TurnID != "" && !turn.owns(req.TurnID) {
		s.mu.Unlock()
		return
	}
	if _, settled := turn.settledRequests["question:"+req.UserInputID]; settled {
		s.mu.Unlock()
		return
	}

	now := time.Now().UTC()
	reqID := domain.NewRuntimeRequestID()
	runID := turn.input.RunID
	pturnID := turn.providerTurn.ID
	sessID := s.sessionID

	questions := make([]domain.UserInputQuestion, 0, len(req.Questions))
	for _, q := range req.Questions {
		header := q.Header
		if header == "" {
			header = "Question"
		}
		opts := make([]domain.UserInputQuestionOption, 0, len(q.Options))
		for _, o := range q.Options {
			desc := o.Description
			if desc == "" {
				desc = o.Label
			}
			opts = append(opts, domain.UserInputQuestionOption{
				Label:       o.Label,
				Description: desc,
			})
		}
		questions = append(questions, domain.UserInputQuestion{
			ID:                q.ID,
			Header:            header,
			Question:          q.Question,
			Options:           opts,
			MultiSelect:       q.Selection.Mode == "multiple",
			AllowCustomAnswer: true,
			Required:          true,
		})
	}

	reqCopy := req
	runtimeReq := domain.RuntimeRequest{
		ID:               reqID,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		NodeID:           domain.NewNodeID(),
		ProviderTurnID:   &pturnID,
		NativeRequestRef: strongRef(req.UserInputID),
		Kind:             domain.RequestKindUserInput,
		Status:           domain.RuntimeRequestPending,
		Questions:        questions,
		ResponseCapability: domain.RuntimeRequestResponseCapability{
			Type:              "live",
			ProviderSessionID: &sessID,
		},
		CreatedAt: now,
	}
	entry := &pendingRequest{
		kind:     "question",
		question: &reqCopy,
		request:  runtimeReq,
		shown:    true,
	}
	s.pending[reqID] = entry
	s.mu.Unlock()

	s.showRequest(entry)
}

func (s *Session) showRequest(entry *pendingRequest) {
	s.mu.Lock()
	var ptID *domain.ProviderThreadID
	if s.providerThread != nil {
		id := s.providerThread.ID
		ptID = &id
	}
	s.providerSess.Status = domain.ProviderSessionWaiting
	s.providerSess.UpdatedAt = time.Now().UTC()
	sessCopy := s.providerSess
	reqCopy := entry.request
	s.mu.Unlock()

	s.emit(provider.ProviderEvent{
		Type:             provider.EventRuntimeRequestUpdate,
		ThreadID:         reqCopy.ThreadID,
		RunID:            reqCopy.RunID,
		ProviderThreadID: ptID,
		ProviderTurnID:   reqCopy.ProviderTurnID,
		RuntimeRequest:   &reqCopy,
	})
	s.emit(provider.ProviderEvent{
		Type:            provider.EventSessionUpdated,
		ProviderSession: &sessCopy,
	})
}

func (s *Session) resolvePending(entry *pendingRequest, status domain.RuntimeRequestStatus) {
	now := time.Now().UTC()
	s.mu.Lock()
	delete(s.pending, entry.request.ID)
	reqCopy := entry.request
	reqCopy.Status = status
	reqCopy.ResolvedAt = &now
	reqCopy.ResponseCapability = domain.RuntimeRequestResponseCapability{
		Type:   "not_resumable",
		Reason: "This Muse request has ended.",
	}
	if status == domain.RuntimeRequestResolved {
		reqCopy.Decision = entry.decision
		reqCopy.Answers = entry.answers
	}
	var ptID *domain.ProviderThreadID
	if s.providerThread != nil {
		id := s.providerThread.ID
		ptID = &id
	}
	s.mu.Unlock()

	s.emit(provider.ProviderEvent{
		Type:             provider.EventRuntimeRequestUpdate,
		ThreadID:         reqCopy.ThreadID,
		RunID:            reqCopy.RunID,
		ProviderThreadID: ptID,
		ProviderTurnID:   reqCopy.ProviderTurnID,
		RuntimeRequest:   &reqCopy,
	})
}

func (s *Session) updateSessionWaitingStatus() {
	s.mu.Lock()
	anyShown := false
	for _, p := range s.pending {
		if p.shown {
			anyShown = true
			break
		}
	}
	if anyShown {
		s.mu.Unlock()
		return
	}
	if s.activeTurn != nil {
		s.providerSess.Status = domain.ProviderSessionRunning
	} else {
		s.providerSess.Status = domain.ProviderSessionReady
	}
	s.providerSess.UpdatedAt = time.Now().UTC()
	sessCopy := s.providerSess
	s.mu.Unlock()

	s.emit(provider.ProviderEvent{
		Type:            provider.EventSessionUpdated,
		ProviderSession: &sessCopy,
	})
}

func (s *Session) flushDirtyItems(turn *activeTurn) {
	s.mu.Lock()
	turn.flushScheduled = false
	if s.activeTurn != turn {
		s.mu.Unlock()
		return
	}
	toFlush := make([]MuseItem, 0, len(turn.dirty))
	for id := range turn.dirty {
		if item, ok := turn.items[id]; ok {
			toFlush = append(toFlush, item)
		}
	}
	clear(turn.dirty)
	s.mu.Unlock()

	for _, item := range toFlush {
		s.publishItem(turn, item, "")
	}
}

func (s *Session) publishItem(turn *activeTurn, item MuseItem, overrideStatus domain.TurnItemStatus) {
	if item.Kind == "userMessage" || item.Kind == "reminderChild" {
		return
	}
	if item.Kind == "toolCall" && item.Status != "failed" {
		if _, skip := toolsWithNativeRows[item.Tool]; skip {
			return
		}
	}

	status := overrideStatus
	if status == "" {
		status = ItemStatus(item)
	}
	now := time.Now().UTC()
	streaming := status == domain.TurnItemStatusRunning
	var completedAt *time.Time
	if !streaming {
		completedAt = &now
	}

	s.mu.Lock()
	if item.Kind == "subagent" || item.Kind == "workflow" {
		if status == domain.TurnItemStatusRunning {
			s.observedChildren[item.ItemID] = turn
		} else {
			delete(s.observedChildren, item.ItemID)
		}
	}
	itemID := s.itemIDLocked(turn, item.ItemID)
	ordinal := s.itemOrdinalLocked(turn, item.ItemID)
	startedAt := s.itemStartedLocked(turn, item.ItemID, now)
	msgID := s.msgIDLocked(turn, item.ItemID)
	s.mu.Unlock()

	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	pturnID := turn.providerTurn.ID
	nodeID := domain.NodeID("muse_node_" + string(itemID))

	if item.Kind == "subagent" {
		s.publishNativeSubagent(turn, item, itemID, nodeID, ordinal, startedAt, status, now)
		return
	}

	text := firstNonEmpty(item.Text, strings.Join(item.Summary, "\n"), item.FallbackText)
	turnItem := domain.TurnItem{
		ID:               itemID,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		NodeID:           &nodeID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &pturnID,
		NativeItemRef:    strongRef(item.ItemID),
		Ordinal:          ordinal,
		Status:           status,
		Title:            item.Tool,
		StartedAt:        &startedAt,
		CompletedAt:      completedAt,
		UpdatedAt:        now,
	}

	switch item.Kind {
	case "agentMessage":
		turnItem.Type = domain.TurnItemAssistantMessage
		turnItem.MessageID = &msgID
		turnItem.Text = text
		turnItem.Streaming = streaming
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
	case "reasoning":
		turnItem.Type = domain.TurnItemReasoning
		turnItem.Text = text
		turnItem.Streaming = streaming
	case "compaction":
		turnItem.Type = domain.TurnItemCompaction
		turnItem.Driver = DriverKind
		turnItem.Summary = firstNonEmpty(text, item.Reason)
	default:
		ApplyToolPresentation(&turnItem, item, status)
	}

	s.emit(provider.ProviderEvent{
		Type:             provider.EventTurnItemUpdated,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &pturnID,
		TurnItem:         &turnItem,
	})

	if item.Kind == "workflow" {
		s.publishWorkflowAgents(turn, item, itemID, nodeID, status)
	}
}

func (s *Session) publishNativeSubagent(
	turn *activeTurn,
	item MuseItem,
	itemID domain.TurnItemID,
	nodeID domain.NodeID,
	ordinal int,
	startedAt time.Time,
	status domain.TurnItemStatus,
	now time.Time,
) {
	prompt := firstNonEmpty(item.Objective, item.FallbackText)
	settled := status != domain.TurnItemStatusRunning && status != domain.TurnItemStatusPending
	endKey := "subagent:" + item.ItemID
	s.mu.Lock()
	var completedAt *time.Time
	if settled {
		if prev, ok := s.agentEndedAt[endKey]; ok {
			t := prev
			completedAt = &t
		} else {
			s.agentEndedAt[endKey] = now
			t := now
			completedAt = &t
		}
	} else {
		delete(s.agentEndedAt, endKey)
	}
	title := s.agentTitles[endKey]
	if title == "" {
		title = firstNonEmpty(item.Role, item.Objective, "Muse agent")
		s.agentTitles[endKey] = title
	}
	s.mu.Unlock()

	result := ""
	if item.Result != nil {
		result = firstNonEmpty(item.Result.Text, item.Result.Summary)
	} else if status == domain.TurnItemStatusFailed {
		result = item.FailureReason
	}
	taskID := firstNonEmpty(item.ChildSessionID, item.SubagentID, item.ItemID)
	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	pturnID := turn.providerTurn.ID
	subStatus := mapTurnItemStatusToSubagent(status)

	s.emit(provider.ProviderEvent{
		Type:             provider.EventSubagentUpdated,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		Subagent: &domain.Subagent{
			ID:                 nodeID,
			ThreadID:           turn.input.ThreadID,
			RunID:              &runID,
			ParentNodeID:       turn.input.RootNodeID,
			Origin:             domain.SubagentOriginProviderNative,
			CreatedBy:          domain.ActorAgent,
			Driver:             DriverKind,
			ProviderInstanceID: s.adapter.cfg.InstanceID,
			ProviderThreadID:   &ptID,
			NativeTaskRef:      strongRef(taskID),
			Prompt:             prompt,
			Title:              title,
			Status:             subStatus,
			Result:             result,
			StartedAt:          &startedAt,
			CompletedAt:        completedAt,
			UpdatedAt:          now,
		},
	})
	s.emit(provider.ProviderEvent{
		Type:             provider.EventTurnItemUpdated,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &pturnID,
		TurnItem: &domain.TurnItem{
			ID:                 itemID,
			Type:               domain.TurnItemSubagent,
			ThreadID:           turn.input.ThreadID,
			RunID:              &runID,
			NodeID:             &nodeID,
			ProviderThreadID:   &ptID,
			ProviderTurnID:     &pturnID,
			NativeItemRef:      strongRef(taskID),
			Ordinal:            ordinal,
			Status:             status,
			Title:              title,
			SubagentID:         &nodeID,
			SubagentOrigin:     domain.SubagentOriginProviderNative,
			Driver:             DriverKind,
			ProviderInstanceID: s.adapter.cfg.InstanceID,
			Result:             result,
			StartedAt:          &startedAt,
			CompletedAt:        completedAt,
			UpdatedAt:          now,
		},
	})
}

func (s *Session) publishWorkflowAgents(
	turn *activeTurn,
	item MuseItem,
	workflowItemID domain.TurnItemID,
	workflowNodeID domain.NodeID,
	workflowStatus domain.TurnItemStatus,
) {
	latest := make(map[string]MuseWorkflowChild, len(item.Children))
	order := make([]string, 0, len(item.Children))
	for _, ch := range item.Children {
		if _, seen := latest[ch.ChildID]; !seen {
			order = append(order, ch.ChildID)
		}
		latest[ch.ChildID] = ch
	}

	now := time.Now().UTC()
	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	pturnID := turn.providerTurn.ID
	for idx, cid := range order {
		child := latest[cid]
		status := domain.TurnItemStatusRunning
		switch {
		case child.Terminal == "completed" && child.FailureKind == "":
			status = domain.TurnItemStatusCompleted
		case child.Terminal == "cancelled":
			status = domain.TurnItemStatusCancelled
		case child.Terminal != "":
			status = domain.TurnItemStatusFailed
		case workflowStatus != domain.TurnItemStatusRunning:
			status = workflowStatus
		case child.Status == "scheduled":
			status = domain.TurnItemStatusPending
		}
		settled := status != domain.TurnItemStatusRunning && status != domain.TurnItemStatusPending
		endKey := fmt.Sprintf("%s:%s:%d", item.ItemID, child.ChildID, child.Attempt)
		nativeKey := fmt.Sprintf("%s:agent:%s", item.ItemID, child.ChildID)
		s.mu.Lock()
		var completedAt *time.Time
		if settled {
			if prev, ok := s.agentEndedAt[endKey]; ok {
				t := prev
				completedAt = &t
			} else {
				s.agentEndedAt[endKey] = now
				t := now
				completedAt = &t
			}
		}
		if trimmed := strings.TrimSpace(child.Label); trimmed != "" {
			s.agentTitles[endKey] = trimmed
		}
		title := s.agentTitles[endKey]
		if title == "" {
			title = fmt.Sprintf("Agent %d", idx+1)
		}
		itemID := s.itemIDLocked(turn, nativeKey)
		ordinal := s.itemOrdinalLocked(turn, nativeKey)
		startedAt := s.itemStartedLocked(turn, nativeKey, now)
		s.mu.Unlock()

		nodeID := domain.NodeID("muse_wf_" + string(itemID))
		result := firstNonEmpty(child.FailureReason, child.FailureKind)
		s.emit(provider.ProviderEvent{
			Type:             provider.EventSubagentUpdated,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			ProviderThreadID: &ptID,
			Subagent: &domain.Subagent{
				ID:                 nodeID,
				ThreadID:           turn.input.ThreadID,
				RunID:              &runID,
				ParentNodeID:       workflowNodeID,
				Origin:             domain.SubagentOriginProviderNative,
				CreatedBy:          domain.ActorAgent,
				Driver:             DriverKind,
				ProviderInstanceID: s.adapter.cfg.InstanceID,
				ProviderThreadID:   &ptID,
				NativeTaskRef:      strongRef(child.ChildID),
				Prompt:             title,
				Title:              title,
				Status:             mapTurnItemStatusToSubagent(status),
				Result:             result,
				StartedAt:          &startedAt,
				CompletedAt:        completedAt,
				UpdatedAt:          now,
			},
		})
		s.emit(provider.ProviderEvent{
			Type:             provider.EventTurnItemUpdated,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &pturnID,
			TurnItem: &domain.TurnItem{
				ID:                 itemID,
				Type:               domain.TurnItemSubagent,
				ThreadID:           turn.input.ThreadID,
				RunID:              &runID,
				NodeID:             &nodeID,
				ProviderThreadID:   &ptID,
				ProviderTurnID:     &pturnID,
				NativeItemRef:      strongRef(child.ChildID),
				ParentItemID:       &workflowItemID,
				Ordinal:            ordinal,
				Status:             status,
				Title:              title,
				SubagentID:         &nodeID,
				SubagentOrigin:     domain.SubagentOriginProviderNative,
				Driver:             DriverKind,
				ProviderInstanceID: s.adapter.cfg.InstanceID,
				Result:             result,
				StartedAt:          &startedAt,
				CompletedAt:        completedAt,
				UpdatedAt:          now,
			},
		})
	}
}

func (s *Session) settleRetries(turn *activeTurn, status domain.TurnItemStatus) {
	s.mu.Lock()
	var toEmit []*retryRow
	for _, r := range turn.retries {
		if r.running {
			r.running = false
			toEmit = append(toEmit, r)
		}
	}
	s.mu.Unlock()
	for _, r := range toEmit {
		s.emitRetry(turn, r, status)
	}
}

func (s *Session) emitRetry(turn *activeTurn, row *retryRow, status domain.TurnItemStatus) {
	now := time.Now().UTC()
	var completedAt *time.Time
	if status != domain.TurnItemStatusRunning {
		completedAt = &now
	}
	retryable := true
	msg := row.cause
	if status == domain.TurnItemStatusRunning && row.retry.RetryDelayMs != nil {
		msg = fmt.Sprintf("%s. Retrying in %dms.", row.cause, *row.retry.RetryDelayMs)
	}
	runID := turn.input.RunID
	ptID := turn.input.ProviderThread.ID
	pturnID := turn.providerTurn.ID
	retryCopy := row.retry
	s.emit(provider.ProviderEvent{
		Type:             provider.EventTurnItemUpdated,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &pturnID,
		TurnItem: &domain.TurnItem{
			ID:               row.itemID,
			Type:             domain.TurnItemError,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &pturnID,
			Ordinal:          row.ordinal,
			Status:           status,
			Failure: &domain.ProviderFailure{
				Class:     domain.FailureClassProviderError,
				Message:   msg,
				Code:      row.code,
				Retryable: &retryable,
			},
			Retry:       &retryCopy,
			CompletedAt: completedAt,
			UpdatedAt:   now,
		},
	})
}

func (s *Session) finishTurn(
	turn *activeTurn,
	status domain.RunStatus,
	detail string,
	disposition provider.TurnTerminalDisposition,
	quotaResetMs *float64,
) {
	s.mu.Lock()
	if s.activeTurn != turn {
		s.mu.Unlock()
		return
	}
	if _, seen := s.seenTerminals[turn.nativeID]; seen {
		s.mu.Unlock()
		return
	}
	s.seenTerminals[turn.nativeID] = struct{}{}

	itemsToFinish := make([]MuseItem, 0, len(turn.items))
	for _, item := range turn.items {
		if (item.Kind == "subagent" || item.Kind == "workflow") &&
			item.Status == "inProgress" &&
			status == domain.RunStatusCompleted &&
			disposition == provider.ThreadDispositionReusable {
			continue
		}
		_, isDirty := turn.dirty[item.ItemID]
		if isDirty || item.Status == "inProgress" {
			itemsToFinish = append(itemsToFinish, item)
		}
	}
	clear(turn.dirty)

	var pendingToCancel []*pendingRequest
	for _, entry := range s.pending {
		if entry.request.ProviderTurnID != nil {
			pendingToCancel = append(pendingToCancel, entry)
		}
	}
	latestUsage := s.latestSubUsage
	s.mu.Unlock()

	termItemStatus := mapRunStatusToTurnItem(status)
	for _, item := range itemsToFinish {
		override := domain.TurnItemStatus("")
		if item.Status == "inProgress" {
			override = termItemStatus
		}
		s.publishItem(turn, item, override)
	}
	if status == domain.RunStatusCompleted {
		s.settleRetries(turn, domain.TurnItemStatusCompleted)
	} else {
		s.settleRetries(turn, domain.TurnItemStatusInterrupted)
	}
	for _, entry := range pendingToCancel {
		s.resolvePending(entry, domain.RuntimeRequestCancelled)
	}

	now := time.Now().UTC()
	var failure *domain.ProviderFailure
	if status == domain.RunStatusFailed {
		usageLimited := disposition == provider.ThreadDispositionReusable && (quotaResetMs != nil || IsUsageLimitFailure(detail))
		class := domain.FailureClassProviderError
		if disposition == provider.ThreadDispositionBroken {
			class = domain.FailureClassTransportError
		} else if usageLimited {
			class = domain.FailureClassUsageLimit
		}
		msg := detail
		if msg == "" {
			msg = "Muse turn failed."
		}
		f := domain.ProviderFailure{
			Class:   class,
			Message: msg,
		}
		if usageLimited {
			f.ResetAt = UsageLimitResetAt(latestUsage, now, quotaResetMs, detail)
		}
		failure = &f
	}

	s.mu.Lock()
	s.activeTurn = nil
	pturn := turn.providerTurn
	pturn.Status = mapRunStatusToProviderTurn(status)
	pturn.CompletedAt = &now
	pturnCopy := pturn
	s.lastProviderTurn = &pturnCopy

	var threadCopy *domain.ProviderThread
	if s.providerThread != nil {
		if disposition == provider.ThreadDispositionBroken {
			s.providerThread.Status = domain.ProviderThreadError
		} else {
			s.providerThread.Status = domain.ProviderThreadIdle
		}
		if !turn.compact && status == domain.RunStatusCompleted {
			s.providerThread.NativeConversationHeadRef = strongRef(turn.nativeID)
		}
		s.providerThread.UpdatedAt = now
		tc := *s.providerThread
		threadCopy = &tc
	}
	if disposition == provider.ThreadDispositionBroken {
		s.providerSess.Status = domain.ProviderSessionError
	} else {
		s.providerSess.Status = domain.ProviderSessionReady
	}
	s.providerSess.LastError = detail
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
		TerminalStatus:    status,
		Failure:           failure,
		Reason:            detail,
		ThreadDisposition: disposition,
	})
	turn.markDone()
}

func (s *Session) failHost(cause error) {
	s.mu.Lock()
	if s.closed || s.broken {
		s.mu.Unlock()
		return
	}
	s.broken = true
	turn := s.activeTurn
	client := s.client
	detail := "Muse transport failed."
	if cause != nil && cause.Error() != "" {
		detail = cause.Error()
	}
	s.mu.Unlock()

	if turn != nil {
		s.finishTurn(turn, domain.RunStatusFailed, detail, provider.ThreadDispositionBroken, nil)
	} else {
		now := time.Now().UTC()
		s.mu.Lock()
		var threadCopy *domain.ProviderThread
		if s.providerThread != nil {
			s.providerThread.Status = domain.ProviderThreadError
			s.providerThread.UpdatedAt = now
			tc := *s.providerThread
			threadCopy = &tc
		}
		s.providerSess.Status = domain.ProviderSessionError
		s.providerSess.LastError = detail
		s.providerSess.UpdatedAt = now
		sessCopy := s.providerSess
		s.mu.Unlock()
		if threadCopy != nil {
			s.emit(provider.ProviderEvent{
				Type:             provider.EventThreadUpdated,
				ProviderThreadID: &threadCopy.ID,
				ProviderThread:   threadCopy,
			})
		}
		s.emit(provider.ProviderEvent{
			Type:            provider.EventSessionUpdated,
			ProviderSession: &sessCopy,
		})
	}

	s.mu.Lock()
	pendingList := make([]*pendingRequest, 0, len(s.pending))
	for _, entry := range s.pending {
		pendingList = append(pendingList, entry)
	}
	clear(s.observedChildren)
	s.mu.Unlock()
	for _, entry := range pendingList {
		s.resolvePending(entry, domain.RuntimeRequestCancelled)
	}

	if client != nil {
		go client.Close()
	}
}

func (s *Session) validateThreadLocked(candidate domain.ProviderThread) bool {
	return s.providerThread != nil &&
		candidate.Driver == DriverKind &&
		candidate.ProviderInstanceID == s.adapter.cfg.InstanceID &&
		candidate.NativeThreadRef != nil &&
		candidate.NativeThreadRef.NativeID == s.nativeSessionID
}

func (s *Session) resolveModelSlug(sel domain.ModelSelection) string {
	trimmed := strings.TrimSpace(sel.Model)
	if trimmed != "" && !strings.EqualFold(trimmed, defaultModelSentinel) {
		return trimmed
	}
	for _, m := range s.adapter.cachedModels() {
		if m.IsDefault && !m.IsCustom {
			return m.ID
		}
	}
	return strings.TrimSpace(s.adapter.cfg.DefaultModel)
}

func (s *Session) resolveEffort(sel domain.ModelSelection, modelID string) string {
	selected := ""
	if sel.Options != nil {
		if v, ok := sel.Options["reasoningEffort"].(string); ok {
			selected = strings.TrimSpace(v)
		} else if v, ok := sel.Options["effort"].(string); ok {
			selected = strings.TrimSpace(v)
		}
	}
	var opts []provider.ModelOptionDescriptor
	for _, m := range s.adapter.cachedModels() {
		if m.ID == modelID {
			opts = m.Options
			break
		}
	}
	if len(opts) == 0 {
		opts = ModelOptions(nil)
	}
	return ResolveReasoningEffort(opts, selected)
}

func (s *Session) itemOrdinalLocked(turn *activeTurn, nativeID string) int {
	if ord, ok := turn.ordinals[nativeID]; ok {
		return ord
	}
	ord := turn.nextOrdinal
	turn.nextOrdinal++
	turn.ordinals[nativeID] = ord
	return ord
}

func (s *Session) itemStartedLocked(turn *activeTurn, nativeID string, now time.Time) time.Time {
	if t, ok := turn.started[nativeID]; ok {
		return t
	}
	turn.started[nativeID] = now
	return now
}

func (s *Session) itemIDLocked(turn *activeTurn, nativeID string) domain.TurnItemID {
	if id, ok := turn.itemIDs[nativeID]; ok {
		return id
	}
	id := domain.NewTurnItemID()
	turn.itemIDs[nativeID] = id
	return id
}

func (s *Session) msgIDLocked(turn *activeTurn, nativeID string) domain.MessageID {
	if id, ok := turn.msgIDs[nativeID]; ok {
		return id
	}
	id := domain.NewMessageID()
	turn.msgIDs[nativeID] = id
	return id
}

func buildInputParts(msg provider.TurnMessage, notes []provider.AppContextNote) ([]map[string]any, error) {
	directImages, attachmentNotes := provider.SplitAttachments(msg.Attachments, provider.IsImageAttachment)
	var textParts []string
	for _, note := range notes {
		if trimmed := strings.TrimSpace(note.Text); trimmed != "" {
			textParts = append(textParts, trimmed)
		}
	}
	if strings.TrimSpace(msg.Text) != "" {
		textParts = append(textParts, msg.Text)
	}
	textParts = append(textParts, attachmentNotes...)

	parts := make([]map[string]any, 0, len(directImages)+1)
	if joined := strings.Join(textParts, "\n\n"); joined != "" {
		parts = append(parts, map[string]any{
			"type": "text",
			"text": joined,
		})
	}
	for _, att := range directImages {
		data, err := provider.ReadAttachment(att)
		if err != nil {
			return nil, &provider.AdapterError{
				Driver:  DriverKind,
				Class:   domain.FailureClassValidationError,
				Message: "Cannot read Muse image",
				Err:     err,
			}
		}
		mediaType := ImageMIMETypeFromBytes(data)
		if mediaType == "" {
			mediaType = att.MimeType
		}
		if mediaType == "" {
			mediaType = "image/png"
		}
		parts = append(parts, map[string]any{
			"type":       "image",
			"base64Data": base64.StdEncoding.EncodeToString(data),
			"mediaType":  mediaType,
		})
	}
	if len(parts) == 0 {
		return nil, &provider.AdapterError{
			Driver:  DriverKind,
			Class:   domain.FailureClassValidationError,
			Message: "Muse needs text or an image",
			Err:     provider.ErrProtocol,
		}
	}
	return parts, nil
}

func extractAnswerValues(answers domain.UserInputAnswers, questionID string) ([]string, error) {
	if answers == nil {
		return nil, errors.New("Muse question answer is missing")
	}
	raw, ok := answers[questionID]
	if !ok || raw == nil {
		return nil, errors.New("Muse question answer is missing")
	}
	switch v := raw.(type) {
	case string:
		return []string{v}, nil
	case []string:
		return dedupeStrings(v), nil
	case []any:
		out := make([]string, 0, len(v))
		for _, elem := range v {
			s, ok := elem.(string)
			if !ok {
				return nil, errors.New("Muse question answer must be string or string array")
			}
			out = append(out, s)
		}
		return dedupeStrings(out), nil
	default:
		return nil, errors.New("Muse question answer must be string or string array")
	}
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func strongRef(nativeID string) *domain.ProviderRef {
	return &domain.ProviderRef{
		Driver:   DriverKind,
		NativeID: nativeID,
		Strength: domain.NativeRefStrong,
	}
}

func wrapMSPError(method string, err error) error {
	if err == nil {
		return nil
	}
	var adapterErr *provider.AdapterError
	if errors.As(err, &adapterErr) {
		return adapterErr
	}
	msg := fmt.Sprintf("Muse %s failed", method)
	if err.Error() != "" {
		msg = fmt.Sprintf("Muse %s failed: %s", method, err.Error())
	}
	return &provider.AdapterError{
		Driver:  DriverKind,
		Class:   domain.FailureClassProviderError,
		Message: msg,
		Err:     err,
	}
}

func mapRunStatusToTurnItem(s domain.RunStatus) domain.TurnItemStatus {
	switch s {
	case domain.RunStatusCompleted:
		return domain.TurnItemStatusCompleted
	case domain.RunStatusInterrupted:
		return domain.TurnItemStatusInterrupted
	case domain.RunStatusCancelled:
		return domain.TurnItemStatusCancelled
	default:
		return domain.TurnItemStatusFailed
	}
}

func mapRunStatusToProviderTurn(s domain.RunStatus) domain.ProviderTurnStatus {
	switch s {
	case domain.RunStatusCompleted:
		return domain.ProviderTurnCompleted
	case domain.RunStatusInterrupted:
		return domain.ProviderTurnInterrupted
	case domain.RunStatusCancelled:
		return domain.ProviderTurnCancelled
	default:
		return domain.ProviderTurnFailed
	}
}

func mapTurnItemStatusToSubagent(s domain.TurnItemStatus) domain.SubagentStatus {
	switch s {
	case domain.TurnItemStatusPending:
		return domain.SubagentStatusPending
	case domain.TurnItemStatusRunning:
		return domain.SubagentStatusRunning
	case domain.TurnItemStatusWaiting:
		return domain.SubagentStatusWaiting
	case domain.TurnItemStatusCompleted:
		return domain.SubagentStatusCompleted
	case domain.TurnItemStatusCancelled:
		return domain.SubagentStatusCancelled
	case domain.TurnItemStatusInterrupted:
		return domain.SubagentStatusInterrupted
	default:
		return domain.SubagentStatusFailed
	}
}
