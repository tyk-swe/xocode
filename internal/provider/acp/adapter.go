package acp

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

var (
	_ provider.ProviderAdapter     = (*Adapter)(nil)
	_ provider.TextGenerator       = (*Adapter)(nil)
	_ provider.NativeSessionLister = (*Adapter)(nil)
	_ provider.SessionHandle       = (*Session)(nil)
)

type Config struct {
	InstanceID     domain.ProviderInstanceID
	DisplayName    string
	Command        string
	Args           []string
	Env            map[string]string
	RevealSecret   provider.SecretRevealer
	EnvResolver    func(context.Context) (map[string]string, error)
	DefaultModel   string
	Models         []string
	Workdir        string
	HomeDir        string
	EnableClientFS bool
	FlushInterval  time.Duration
	Driver         domain.ProviderDriverKind
	AuthMethod     string
}

type Adapter struct {
	cfg Config

	catalogMu            sync.RWMutex
	discoveredModels     []provider.ModelInfo
	discoveredDefault    string
	hasDiscovered        bool
	discoveredCaps       *AgentCapabilities
	modelSwitchKnown     bool
	canSwitchModels      bool
	discoveredNativePlan bool
	discoveredCanCompact bool
	nonPlanModes         map[string]string
	legacyPlanSessions   map[string]bool
}

func NewAdapter(cfg Config) *Adapter {
	cfg.Driver = cmp.Or(cfg.Driver, domain.DriverACP)
	cfg.InstanceID = cmp.Or(cfg.InstanceID, domain.DefaultInstanceIDForDriver(cfg.Driver))
	if strings.TrimSpace(cfg.DisplayName) == "" {
		cfg.DisplayName = string(cfg.InstanceID)
	}
	if strings.TrimSpace(cfg.HomeDir) == "" {
		if homeDir, err := os.UserHomeDir(); err == nil {
			cfg.HomeDir = homeDir
		}
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = 50 * time.Millisecond
	}
	return &Adapter{cfg: cfg}
}

func NewAdapterFromConfig(instanceID domain.ProviderInstanceID, cfg config.ProviderInstanceConfig) *Adapter {
	homeDir, _ := os.UserHomeDir()
	return NewAdapter(Config{
		InstanceID:   instanceID,
		DisplayName:  cfg.DisplayName,
		Command:      cfg.Command,
		Args:         slices.Clone(cfg.Args),
		Env:          maps.Clone(cfg.Env),
		DefaultModel: cfg.DefaultModel,
		Models:       slices.Clone(cfg.Models),
		Workdir:      cfg.Workdir,
		HomeDir:      homeDir,
		Driver:       cfg.Driver,
		AuthMethod:   cfg.AuthMethod,
	})
}

func (a *Adapter) WithRevealSecret(reveal provider.SecretRevealer) *Adapter {
	a.cfg.RevealSecret = reveal
	return a
}

func (a *Adapter) InstanceID() domain.ProviderInstanceID { return a.cfg.InstanceID }
func (a *Adapter) Driver() domain.ProviderDriverKind     { return a.cfg.Driver }
func (a *Adapter) DisplayName() string                   { return a.cfg.DisplayName }

func (a *Adapter) resolvedEnv(ctx context.Context) (map[string]string, error) {
	if a.cfg.EnvResolver != nil {
		return a.cfg.EnvResolver(ctx)
	}
	return provider.ResolveEnvMap(ctx, a.cfg.Env, a.cfg.RevealSecret)
}

func (a *Adapter) Capabilities() domain.ProviderCapabilities {
	a.catalogMu.RLock()
	caps := a.discoveredCaps
	known, canSwitch := a.modelSwitchKnown, a.canSwitchModels
	nativePlan, canCompact := a.discoveredNativePlan, a.discoveredCanCompact
	a.catalogMu.RUnlock()
	if caps != nil {
		return buildCapabilities(*caps, a.profile(), known, canSwitch, nativePlan, canCompact)
	}
	return buildCapabilities(AgentCapabilities{}, a.profile(), known, canSwitch, nativePlan, canCompact)
}

func (a *Adapter) profile() profile {
	return profiles[a.cfg.Driver]
}

func (a *Adapter) rememberNonPlanMode(nativeSessionID, modeID string) {
	if nativeSessionID == "" || modeID == "" || strings.EqualFold(modeID, "plan") {
		return
	}
	a.catalogMu.Lock()
	if a.nonPlanModes == nil {
		a.nonPlanModes = make(map[string]string)
	}
	a.nonPlanModes[nativeSessionID] = modeID
	a.catalogMu.Unlock()
}

func (a *Adapter) savedNonPlanMode(nativeSessionID string) string {
	if nativeSessionID == "" {
		return ""
	}
	a.catalogMu.RLock()
	modeID := a.nonPlanModes[nativeSessionID]
	a.catalogMu.RUnlock()
	return modeID
}

func (a *Adapter) markLegacyPlanMode(nativeSessionID string) {
	if nativeSessionID == "" {
		return
	}
	a.catalogMu.Lock()
	if a.legacyPlanSessions == nil {
		a.legacyPlanSessions = make(map[string]bool)
	}
	a.legacyPlanSessions[nativeSessionID] = true
	a.catalogMu.Unlock()
}

func (a *Adapter) usesLegacyPlanMode(nativeSessionID string) bool {
	if nativeSessionID == "" {
		return false
	}
	a.catalogMu.RLock()
	useLegacy := a.legacyPlanSessions[nativeSessionID]
	a.catalogMu.RUnlock()
	return useLegacy
}

func (a *Adapter) cacheDiscoveredCapabilities(caps AgentCapabilities) {
	cp := caps
	a.catalogMu.Lock()
	a.discoveredCaps = &cp
	a.catalogMu.Unlock()
}

func (a *Adapter) cacheModelSwitchSupport(known, supported bool) {
	a.catalogMu.Lock()
	a.modelSwitchKnown = true
	a.canSwitchModels = known && supported
	a.catalogMu.Unlock()
}

func (a *Adapter) cacheDiscoveredSessionFeatures(nativePlan, canCompact bool) {
	a.catalogMu.Lock()
	a.discoveredNativePlan = nativePlan
	a.discoveredCanCompact = canCompact
	a.catalogMu.Unlock()
}

func (a *Adapter) cacheCompactSupport(supported bool) {
	a.catalogMu.Lock()
	a.discoveredCanCompact = supported
	a.catalogMu.Unlock()
}

func hasCompactCommand(cmds []AvailableCommand) bool {
	return slices.ContainsFunc(cmds, func(cmd AvailableCommand) bool {
		return strings.EqualFold(strings.TrimPrefix(strings.TrimSpace(cmd.Name), "/"), "compact")
	})
}

type nativePlanTarget struct {
	configOptionID string
	planValue      string
	currentValue   string
	fallbackValue  string
	offeredValues  []string
}

func findNativePlanTarget(modes *SessionModeState, opts []SessionConfigOption, runtimeModeOption string) (nativePlanTarget, bool) {
	for _, opt := range opts {
		cat := strings.ToLower(strings.TrimSpace(opt.Category))
		id := strings.ToLower(strings.TrimSpace(opt.EffectiveID()))
		if cat != "mode" && id != "mode" {
			continue
		}
		if runtimeModeOption != "" && strings.EqualFold(opt.EffectiveID(), runtimeModeOption) {
			continue
		}
		choices := opt.SelectChoices()
		var planVal, fallbackVal string
		offered := make([]string, 0, len(choices))
		for _, ch := range choices {
			val := strings.TrimSpace(ch.Value)
			if val == "" {
				continue
			}
			offered = append(offered, val)
			if strings.EqualFold(val, "plan") {
				if planVal == "" {
					planVal = val
				}
				continue
			}
			if fallbackVal == "" || strings.EqualFold(val, "default") {
				fallbackVal = val
			}
		}
		if planVal != "" {
			return nativePlanTarget{
				configOptionID: opt.EffectiveID(),
				planValue:      planVal,
				currentValue:   strings.TrimSpace(opt.CurrentStringValue()),
				fallbackValue:  fallbackVal,
				offeredValues:  offered,
			}, true
		}
	}
	if modes == nil {
		return nativePlanTarget{}, false
	}
	var planVal, fallbackVal string
	offered := make([]string, 0, len(modes.AvailableModes))
	for _, m := range modes.AvailableModes {
		val := strings.TrimSpace(m.ID)
		if val == "" {
			continue
		}
		offered = append(offered, val)
		if strings.EqualFold(val, "plan") {
			if planVal == "" {
				planVal = val
			}
			continue
		}
		if fallbackVal == "" || strings.EqualFold(val, "default") {
			fallbackVal = val
		}
	}
	if planVal == "" {
		return nativePlanTarget{}, false
	}
	return nativePlanTarget{
		planValue:     planVal,
		currentValue:  strings.TrimSpace(modes.CurrentModeID),
		fallbackValue: fallbackVal,
		offeredValues: offered,
	}, true
}

func hasNativePlanMode(modes *SessionModeState, opts []SessionConfigOption, runtimeModeOption string) bool {
	_, ok := findNativePlanTarget(modes, opts, runtimeModeOption)
	return ok
}

func allowsClientTerminals(policy provider.RuntimePolicy) bool {
	if policy.InteractionMode == domain.InteractionModePlan {
		return false
	}
	if policy.SandboxPolicy == domain.SandboxModeReadOnly || policy.SandboxPolicy == domain.SandboxModeWorkspaceWrite {
		return false
	}
	if policy.ApprovalPolicy != "" && policy.ApprovalPolicy != domain.ApprovalPolicyNever {
		return false
	}
	return policy.RuntimeMode == domain.RuntimeModeFullAccess
}

func buildCapabilities(agentCaps AgentCapabilities, p profile, modelSwitchKnown, canSwitchModels, hasNativePlan, canCompact bool) domain.ProviderCapabilities {
	canLoad := agentCaps.LoadSession || (agentCaps.SessionCapabilities != nil && agentCaps.SessionCapabilities.Resume != nil)
	canFork := agentCaps.SessionCapabilities != nil && agentCaps.SessionCapabilities.Fork != nil
	asks := slices.Contains(p.runtimeModes(), domain.RuntimeModeApprovalRequired)
	supportsModelSwitch := !modelSwitchKnown || canSwitchModels
	interactionModes := []domain.InteractionMode{domain.InteractionModeDefault}
	if hasNativePlan {
		interactionModes = append(interactionModes, domain.InteractionModePlan)
	}

	return domain.ProviderCapabilities{
		Sessions: domain.SessionCapabilities{
			SupportsModelSwitchInSession:        supportsModelSwitch,
			SupportsProviderSwitchingViaHandoff: true,
		},
		Threads: domain.ThreadCapabilities{
			CanCreateEmptyThread:  true,
			CanForkThread:         canFork,
			ExposesNativeThreadID: true,
		},
		Turns: domain.TurnCapabilities{
			EmitsTurnStarted:                   true,
			EmitsTurnCompleted:                 true,
			SupportsInterrupt:                  true,
			SupportsNativeResume:               canLoad,
			SupportsActiveSteering:             canSteerPrompt(agentCaps),
			SupportsSteeringByInterruptRestart: true,
			SupportsQueuedMessages:             true,
			TerminalStatusQuality:              domain.TerminalStatusStrong,
		},
		Streaming: domain.StreamingCapabilities{
			StreamsAssistantText:  true,
			StreamsReasoning:      true,
			StreamsToolOutput:     true,
			EmitsMessageCompleted: true,
		},
		Tools: domain.ToolCapabilities{
			ExposesToolItemIDs: true,
			EmitsToolStarted:   true,
			EmitsToolCompleted: true,
			EmitsToolOutput:    true,
			SupportsMCPTools:   !p.noTools,
		},
		Approvals: domain.ApprovalCapabilities{
			SupportsCommandApproval:       asks,
			SupportsFileReadApproval:      asks,
			SupportsFileChangeApproval:    asks,
			SupportsApplyPatchApproval:    asks,
			ApprovalsHaveNativeRequestIDs: true,
			ApprovalCallbacksAreLiveOnly:  true,
		},
		Planning: domain.PlanningCapabilities{
			EmitsPlanUpdated: true,
			EmitsTodoList:    true,
		},
		Context: domain.ContextCapabilities{
			AcceptsSyntheticUserContext: true,
			CanConsumeHandoffSummaries:  true,
			SupportsDeltaHandoff:        true,
			SupportsFullThreadHandoff:   true,
			CanCompactContext:           canCompact,
		},
		Checkpointing: domain.CheckpointCapabilities{
			AppCanCheckpointFilesystem: true,
		},
		Identity: domain.IdentityCapabilities{
			NativeThreadIDs:  domain.NativeRefStrong,
			NativeTurnIDs:    domain.NativeRefNone,
			NativeItemIDs:    domain.NativeRefStrong,
			NativeRequestIDs: domain.NativeRefStrong,
		},
		RuntimePolicy: domain.RuntimePolicyCapabilities{
			Enforcement:               p.enforcement(),
			SupportedRuntimeModes:     p.runtimeModes(),
			SupportedInteractionModes: interactionModes,
		},
	}
}

func isACPAuthError(err error) bool {
	if err == nil {
		return false
	}
	var rpcErr *RPCError
	if errors.As(err, &rpcErr) && rpcErr.Code == ErrCodeAuthRequired {
		return true
	}
	if errors.Is(err, provider.ErrRequiresSignIn) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "authenticat") || strings.Contains(lower, "sign in") || strings.Contains(lower, "login") || strings.Contains(lower, "credentials")
}

func (a *Adapter) Probe(ctx context.Context) provider.ProbeResult {
	res := ProbeBinary(ctx, a.cfg.Command)
	models, defModel := a.cachedModelsAndDefault()
	out := provider.ProbeResult{
		InstanceID:     a.cfg.InstanceID,
		Driver:         a.cfg.Driver,
		DisplayName:    a.cfg.DisplayName,
		Installed:      res.Available,
		Available:      false,
		ExecutablePath: res.ResolvedPath,
		DefaultModel:   defModel,
		Models:         models,
		Capabilities:   a.Capabilities(),
	}
	if !res.Available {
		out.Error = res.Reason
		return out
	}

	probeCtx, cancel := provider.WithDefaultTimeout(ctx, discoverDefaultTimeout)
	defer cancel()
	outcome, err := a.runLiveSessionProbe(probeCtx)
	if outcome.initResp != nil {
		if outcome.initResp.AgentInfo != nil {
			out.Version = strings.TrimSpace(outcome.initResp.AgentInfo.Version)
		}
		if len(outcome.initResp.AuthMethods) > 0 {
			out.AuthMethods = make([]provider.AuthMethodInfo, len(outcome.initResp.AuthMethods))
			for i, m := range outcome.initResp.AuthMethods {
				out.AuthMethods[i] = m.ToProviderInfo()
			}
		}
	}
	out.Models, out.DefaultModel = a.cachedModelsAndDefault()
	out.Capabilities = a.Capabilities()
	if err != nil {
		out.Error = err.Error()
		if isACPAuthError(err) {
			out.AuthRequired = true
			out.Detail = "ACP agent requires authentication"
		} else {
			out.Detail = "ACP agent failed readiness probe"
		}
		return out
	}
	out.Available = true
	if out.Version != "" {
		out.Detail = fmt.Sprintf("strict ACP stdio agent %s ready", out.Version)
	} else {
		out.Detail = "strict ACP stdio agent ready"
	}
	return out
}

func (a *Adapter) OpenSession(ctx context.Context, input provider.OpenSessionInput) (provider.SessionHandle, error) {
	cwd := cmp.Or(input.RuntimePolicy.Cwd, a.cfg.Workdir)
	runtimePolicy := mergeRuntimePolicy(provider.RuntimePolicy{Cwd: cwd}, input.RuntimePolicy)

	var openTools *provider.ToolServer
	if !a.profile().noTools {
		openTools = input.Tools
	}
	resolvedEnv, err := a.resolvedEnv(ctx)
	if err != nil {
		return nil, &provider.AdapterError{
			Driver:  a.cfg.Driver,
			Class:   domain.FailureClassProviderError,
			Message: err.Error(),
			Err:     err,
		}
	}
	mergedEnv := provider.MergeSessionEnvMap(resolvedEnv, input.Env)
	sessionEnv := mergeToolEnv(mergedEnv, openTools)
	exactEnv := len(mergedEnv) > 0
	tr, err := SpawnTransport(context.Background(), ProcessSpec{
		Command:  a.cfg.Command,
		Args:     a.profile().launchArgs(a.cfg.Args, runtimePolicy.RuntimeMode),
		Cwd:      cwd,
		Env:      sessionEnv,
		ExactEnv: exactEnv,
	})
	if err != nil {
		return nil, &provider.AdapterError{
			Driver:  a.cfg.Driver,
			Class:   domain.FailureClassTransportError,
			Message: fmt.Sprintf("failed to launch ACP command %q", a.cfg.Command),
			Err:     err,
		}
	}

	sessID := cmp.Or(input.ProviderSessionID, domain.NewProviderSessionID())
	now := time.Now().UTC()
	s := &Session{
		adapter:       a,
		driver:        a.cfg.Driver,
		profile:       a.profile(),
		runtimePolicy: runtimePolicy,
		id:            sessID,
		instanceID:    a.cfg.InstanceID,
		cwd:           cwd,
		threadID:      input.ThreadID,
		emitter:       provider.NewEventEmitter(a.cfg.Driver, sessID, 256),
		done:          make(chan struct{}),
		turnsByID:     make(map[domain.ProviderTurnID]*turnState),
		session:       provider.NewProviderSession(sessID, a.cfg.Driver, a.cfg.InstanceID, domain.ProviderSessionStarting, cwd, input.ModelSelection.Model, a.Capabilities(), now),
		pendingPerms:  make(map[domain.RuntimeRequestID]*pendingPermission),
	}
	s.coalescer = provider.NewTextDeltaCoalescer(a.cfg.FlushInterval, s.onCoalescedDelta)

	opts := ClientOptions{
		ClientInfo:      Implementation{Name: "xocode", Version: "0.1.0"},
		OnSessionUpdate: s.handleSessionUpdate,
		OnPermission:    s.handlePermissionRequest,
		OnTermination:   s.handleTransportTermination,
	}
	if a.cfg.EnableClientFS && cwd != "" {
		opts.ClientFS = &ClientFS{
			RootDir:        cwd,
			AdditionalDirs: slices.Clone(runtimePolicy.AdditionalDirs),
		}
	}
	if cwd != "" && allowsClientTerminals(runtimePolicy) {
		terminals := NewClientTerminals(cwd)
		terminals.AdditionalDirs = slices.Clone(runtimePolicy.AdditionalDirs)
		terminals.BaseEnv = maps.Clone(sessionEnv)
		terminals.ExactEnv = exactEnv
		terminals.CheckAllowed = s.checkClientTerminalAllowed
		opts.ClientTerminals = terminals
	}

	client := NewClient(tr, opts)
	if agents := a.discoverSessionCustomAgents(cwd); len(agents) > 0 {
		client.SetCustomAgents(agents)
	}
	s.client = client
	client.Start()

	initResp, err := a.handshake(ctx, client)
	if err != nil {
		s.coalescer.Close()
		_ = client.Close()
		s.emitter.Close()
		return nil, classifyACPError(a.cfg.Driver, err, true)
	}

	agentCaps := client.AgentCapabilities()
	a.cacheDiscoveredCapabilities(agentCaps)
	negotiatedCaps := a.Capabilities()
	now = time.Now().UTC()
	s.mu.Lock()
	s.initResp = initResp
	s.session.Capabilities = negotiatedCaps
	s.session.Status = domain.ProviderSessionReady
	s.session.UpdatedAt = now
	sessSnap := s.session
	s.mu.Unlock()

	s.emitSessionUpdated(s.threadID, nil, sessSnap, now)
	return s, nil
}

func (a *Adapter) handshake(ctx context.Context, client *Client) (*InitializeResponse, error) {
	initResp, err := client.Initialize(ctx)
	if err != nil {
		return nil, err
	}
	if a.cfg.AuthMethod == "" {
		return initResp, nil
	}
	if _, err := client.AuthLogin(ctx, a.cfg.AuthMethod); err != nil {
		return initResp, err
	}
	return initResp, nil
}

func (a *Adapter) ListNativeSessions(ctx context.Context, cwd string) ([]provider.NativeSessionInfo, error) {
	listCtx, cancel := provider.WithDefaultTimeout(ctx, discoverDefaultTimeout)
	defer cancel()

	resolvedEnv, err := a.resolvedEnv(listCtx)
	if err != nil {
		return nil, &provider.AdapterError{
			Driver:  a.cfg.Driver,
			Class:   domain.FailureClassProviderError,
			Message: err.Error(),
			Err:     err,
		}
	}

	effectiveCwd := cmp.Or(strings.TrimSpace(cwd), strings.TrimSpace(a.cfg.Workdir))
	tr, err := SpawnTransport(listCtx, ProcessSpec{
		Command: a.cfg.Command,
		Args:    a.cfg.Args,
		Cwd:     effectiveCwd,
		Env:     resolvedEnv,
	})
	if err != nil {
		return nil, &provider.AdapterError{
			Driver:  a.cfg.Driver,
			Class:   domain.FailureClassTransportError,
			Message: fmt.Sprintf("failed to launch ACP command %q", a.cfg.Command),
			Err:     err,
		}
	}

	client := NewClient(tr, ClientOptions{
		ClientInfo: Implementation{Name: "xocode", Version: "0.1.0"},
	})
	client.Start()
	defer func() { _ = client.Close() }()

	if _, err := a.handshake(listCtx, client); err != nil {
		return nil, classifyACPError(a.cfg.Driver, err, true)
	}
	a.cacheDiscoveredCapabilities(client.AgentCapabilities())
	if !client.CanListSessions() {
		return nil, &provider.AdapterError{
			Driver:  a.cfg.Driver,
			Class:   domain.FailureClassValidationError,
			Message: "ACP agent does not advertise session/list capability",
			Err:     provider.ErrUnsupported,
		}
	}

	const maxSessionPages = 20
	var out []provider.NativeSessionInfo
	cursor := ""
	for range maxSessionPages {
		resp, err := client.ListSessions(listCtx, effectiveCwd, cursor)
		if err != nil {
			return nil, classifyACPError(a.cfg.Driver, err, true)
		}
		for _, s := range resp.Sessions {
			out = append(out, provider.NativeSessionInfo{
				SessionID: s.SessionID,
				Cwd:       s.Cwd,
				Title:     s.Title,
				UpdatedAt: s.UpdatedAt,
			})
		}
		if strings.TrimSpace(resp.NextCursor) == "" || resp.NextCursor == cursor {
			break
		}
		cursor = resp.NextCursor
	}
	return out, nil
}

func (a *Adapter) openAuthClient(ctx context.Context) (*Client, *InitializeResponse, error) {
	cwd := strings.TrimSpace(a.cfg.Workdir)
	if cwd == "" {
		if wd, err := os.Getwd(); err == nil {
			cwd = wd
		}
	}
	resolvedEnv, err := a.resolvedEnv(ctx)
	if err != nil {
		return nil, nil, err
	}
	tr, err := SpawnTransport(ctx, ProcessSpec{
		Command: a.cfg.Command,
		Args:    a.cfg.Args,
		Cwd:     cwd,
		Env:     resolvedEnv,
	})
	if err != nil {
		return nil, nil, err
	}
	client := NewClient(tr, ClientOptions{
		ClientInfo: Implementation{Name: "xocode", Version: "0.1.0"},
	})
	client.Start()
	initResp, err := client.Initialize(ctx)
	if err != nil {
		_ = client.Close()
		return nil, nil, err
	}
	return client, initResp, nil
}

func (a *Adapter) DiscoverAuthMethods(ctx context.Context) ([]provider.AuthMethodInfo, error) {
	authCtx, cancel := provider.WithDefaultTimeout(ctx, discoverDefaultTimeout)
	defer cancel()

	client, initResp, err := a.openAuthClient(authCtx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()

	if initResp == nil || len(initResp.AuthMethods) == 0 {
		return nil, nil
	}
	methods := make([]provider.AuthMethodInfo, len(initResp.AuthMethods))
	for i, m := range initResp.AuthMethods {
		methods[i] = m.ToProviderInfo()
	}
	return methods, nil
}

func (a *Adapter) Authenticate(ctx context.Context, methodID string) (provider.AuthResult, error) {
	authCtx, cancel := provider.WithDefaultTimeout(ctx, 2*time.Minute)
	defer cancel()

	client, initResp, err := a.openAuthClient(authCtx)
	if err != nil {
		return provider.AuthResult{}, err
	}
	defer func() { _ = client.Close() }()

	chosen := strings.TrimSpace(methodID)
	if chosen == "" && initResp != nil && len(initResp.AuthMethods) == 1 {
		chosen = initResp.AuthMethods[0].EffectiveID()
	}
	resp, err := client.AuthLogin(authCtx, chosen)
	if err != nil {
		return provider.AuthResult{}, err
	}
	return provider.AuthResult{
		MethodID:        chosen,
		URL:             resp.URL,
		DeviceCode:      resp.DeviceCode,
		UserCode:        resp.UserCode,
		VerificationURI: resp.VerificationURI,
		Message:         resp.Message,
	}, nil
}

func (a *Adapter) Logout(ctx context.Context) error {
	authCtx, cancel := provider.WithDefaultTimeout(ctx, discoverDefaultTimeout)
	defer cancel()

	client, _, err := a.openAuthClient(authCtx)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	return client.AuthLogout(authCtx)
}

type Session struct {
	adapter       *Adapter
	driver        domain.ProviderDriverKind
	profile       profile
	runtimePolicy provider.RuntimePolicy
	id            domain.ProviderSessionID
	instanceID    domain.ProviderInstanceID
	cwd           string
	threadID      domain.ThreadID
	client        *Client

	mu                        sync.Mutex
	initResp                  *InitializeResponse
	session                   domain.ProviderSession
	providerThread            *domain.ProviderThread
	nativeSessionID           string
	nonPlanModeSessionID      string
	nonPlanModeID             string
	tools                     *provider.ToolServer
	instructionState          *provider.ACPInstructionState
	skippedHTTP               bool
	unsupportedAdditionalDirs bool
	activeTurn                *turnState
	lastTurn                  *turnState
	turnsByID                 map[domain.ProviderTurnID]*turnState
	contextReport             *domain.TokenUsage
	closed                    bool
	exitedEmitted             bool

	permMu       sync.Mutex
	pendingPerms map[domain.RuntimeRequestID]*pendingPermission

	coalescer *provider.TextDeltaCoalescer
	emitter   *provider.EventEmitter

	turnWg sync.WaitGroup
	done   chan struct{}
}

type openRequestRecord struct {
	request domain.RuntimeRequest
	item    *domain.TurnItem
}

type turnState struct {
	scope         provider.TurnScope
	runtimePolicy provider.RuntimePolicy
	model         string
	cancelFunc    context.CancelFunc
	settleDone    chan struct{}

	mu                   sync.Mutex
	settled              bool
	interrupted          bool
	termStatus           domain.RunStatus
	nextOrdinal          int
	assistantMsgID       *domain.MessageID
	assistantNativeMsgID string
	msgOrdinals          map[domain.MessageID]int
	msgByNativeID        map[string]domain.MessageID
	userMsgByNativeID    map[string]domain.MessageID
	reasoningItemID      *domain.TurnItemID
	reasoningNativeID    string
	reasoningByNativeID  map[string]domain.TurnItemID
	reasoningOrdinals    map[domain.TurnItemID]int
	reasoningOrdinal     int
	planID               *domain.PlanID
	planItemID           *domain.TurnItemID
	planOrdinal          int
	tools                map[string]*trackedTool
	permPaths            map[string]changedPaths
	openRequests         map[domain.RuntimeRequestID]openRequestRecord
}

type trackedTool struct {
	itemID        domain.TurnItemID
	ordinal       int
	state         *ToolCallState
	cacheConsumed bool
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
func (s *Session) Driver() domain.ProviderDriverKind     { return s.driver }
func (s *Session) Events() <-chan provider.ProviderEvent { return s.emitter.Channel() }
func (s *Session) Client() *Client                       { return s.client }
func (s *Session) emit(ev provider.ProviderEvent)        { s.emitter.Emit(ev) }

func (s *Session) ProviderSession() domain.ProviderSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.session
}

func (s *Session) emitSessionUpdated(threadID domain.ThreadID, runID *domain.RunID, sess domain.ProviderSession, now time.Time) {
	s.emit(provider.ProviderEvent{
		Type:            provider.EventSessionUpdated,
		ThreadID:        threadID,
		RunID:           runID,
		Timestamp:       now,
		ProviderSession: &sess,
	})
}

func (s *Session) offeredTools(tools *provider.ToolServer) *provider.ToolServer {
	if s.profile.noTools {
		return nil
	}
	return tools
}

func (s *Session) newProviderThread(appThreadID domain.ThreadID, nativeSessionID string, fork *domain.ProviderThreadForkOrigin) domain.ProviderThread {
	pt := provider.NewProviderThread(s.driver, s.instanceID, s.id, appThreadID, nativeSessionID, fork, s.buildThreadMetadata())
	s.setProviderThread(pt, nativeSessionID)
	return pt
}

func (s *Session) sessionCwd() string {
	s.mu.Lock()
	cwd := s.cwd
	s.mu.Unlock()
	if cwd != "" {
		return cwd
	}
	if s.adapter != nil {
		return s.adapter.cfg.Workdir
	}
	return ""
}

func (s *Session) checkClientTerminalAllowed(_ TerminalCreateRequest) *RPCError {
	s.mu.Lock()
	policy := s.runtimePolicy
	if s.activeTurn != nil {
		policy = s.activeTurn.runtimePolicy
	}
	s.mu.Unlock()
	if !allowsClientTerminals(policy) {
		return NewRPCError(ErrCodeInvalidRequest, "client terminal execution is disabled by the active runtime policy")
	}
	return nil
}

func (s *Session) syncCustomAgents(cwd string) {
	if s.adapter == nil || s.client == nil {
		return
	}
	if agents := s.adapter.discoverSessionCustomAgents(cwd); len(agents) > 0 {
		s.client.SetCustomAgents(agents)
	}
}

func (s *Session) EnsureThread(ctx context.Context, input provider.EnsureThreadInput) (domain.ProviderThread, error) {
	if err := s.ensureOpen(); err != nil {
		return domain.ProviderThread{}, err
	}
	cwd := cmp.Or(input.RuntimePolicy.Cwd, s.sessionCwd())
	if cwd != "" {
		s.mu.Lock()
		if s.cwd == "" {
			s.cwd = cwd
		}
		s.mu.Unlock()
	}
	s.syncCustomAgents(cwd)
	tools := s.offeredTools(input.Tools)
	additionalDirs := input.RuntimePolicy.AdditionalDirs
	if len(additionalDirs) == 0 {
		s.mu.Lock()
		additionalDirs = slices.Clone(s.runtimePolicy.AdditionalDirs)
		s.mu.Unlock()
	}
	if len(additionalDirs) > 0 && !s.client.CanUseAdditionalDirectories() {
		s.mu.Lock()
		s.unsupportedAdditionalDirs = true
		s.mu.Unlock()
	}
	resp, err := s.client.NewSession(ctx, cwd, s.mcpServers(tools), additionalDirs...)
	if err != nil {
		return domain.ProviderThread{}, classifyACPError(s.driver, err, true)
	}
	s.rememberTools(tools)
	s.syncDiscoveredCatalog(cwd)
	effectivePolicy := mergeRuntimePolicy(s.runtimePolicy, input.RuntimePolicy)
	_, _ = s.applyLazySessionSettings(ctx, resp.SessionID, input.ModelSelection, effectivePolicy.InteractionMode)
	_ = s.applyInteractionMode(ctx, resp.SessionID, effectivePolicy.InteractionMode)
	return s.newProviderThread(input.ThreadID, resp.SessionID, nil), nil
}

func (s *Session) ResumeThread(ctx context.Context, input provider.ResumeThreadInput) (domain.ProviderThread, error) {
	if err := s.ensureOpen(); err != nil {
		return domain.ProviderThread{}, err
	}
	if input.ProviderThread.NativeThreadRef == nil || input.ProviderThread.NativeThreadRef.NativeID == "" {
		return domain.ProviderThread{}, &provider.AdapterError{
			Driver:  s.driver,
			Class:   domain.FailureClassValidationError,
			Message: "cannot resume ACP thread without native sessionId",
			Err:     provider.ErrUnsupported,
		}
	}

	nativeID := input.ProviderThread.NativeThreadRef.NativeID
	s.mu.Lock()
	alreadyAttached := s.nativeSessionID == nativeID
	s.mu.Unlock()

	cwd := s.sessionCwd()
	if input.RuntimePolicy != nil && input.RuntimePolicy.Cwd != "" {
		cwd = input.RuntimePolicy.Cwd
		s.mu.Lock()
		if s.cwd == "" {
			s.cwd = cwd
		}
		s.mu.Unlock()
	}
	s.syncCustomAgents(cwd)

	if !alreadyAttached {
		if !s.client.CanLoadSession() {
			return domain.ProviderThread{}, &provider.AdapterError{
				Driver:  s.driver,
				Class:   domain.FailureClassValidationError,
				Message: "ACP agent does not advertise loadSession capability",
				Err:     fmt.Errorf("%w: %w", provider.ErrNativeThreadUnavailable, provider.ErrUnsupported),
			}
		}
		tools := s.offeredTools(input.Tools)
		if _, err := s.client.LoadSession(ctx, nativeID, cwd, s.mcpServers(tools)); err != nil {
			return domain.ProviderThread{}, classifyResumeError(s.driver, err)
		}
		s.rememberTools(tools)
		s.syncDiscoveredCatalog(cwd)
	}

	effectivePolicy := s.runtimePolicy
	if input.RuntimePolicy != nil {
		effectivePolicy = mergeRuntimePolicy(s.runtimePolicy, *input.RuntimePolicy)
	}
	if input.ModelSelection != nil {
		_, _ = s.applyLazySessionSettings(ctx, nativeID, *input.ModelSelection, effectivePolicy.InteractionMode)
	}
	_ = s.applyInteractionMode(ctx, nativeID, effectivePolicy.InteractionMode)

	pt := input.ProviderThread
	pt.ProviderInstanceID = s.instanceID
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
			Driver:  s.driver,
			Class:   domain.FailureClassValidationError,
			Message: "ACP session has no native sessionId; call EnsureThread first",
		}
	}

	turnPolicy := mergeRuntimePolicy(s.runtimePolicy, input.RuntimePolicy)
	if err := s.applyRuntimeMode(ctx, nativeID); err != nil {
		return &provider.AdapterError{
			Driver:              s.driver,
			Class:               domain.FailureClassProviderError,
			Message:             fmt.Sprintf("the agent refused the %s runtime mode: %v", s.runtimePolicy.RuntimeMode, err),
			RefusedBeforePrompt: true,
			Err:                 err,
		}
	}

	resolvedModel, err := s.applyLazySessionSettings(ctx, nativeID, input.ModelSelection, turnPolicy.InteractionMode)
	if err != nil {
		return &provider.AdapterError{
			Driver:              s.driver,
			Class:               domain.FailureClassProviderError,
			Message:             fmt.Sprintf("the ACP agent rejected the model settings: %v", err),
			RefusedBeforePrompt: true,
			Err:                 err,
		}
	}

	if err := s.applyInteractionMode(ctx, nativeID, turnPolicy.InteractionMode); err != nil {
		return &provider.AdapterError{
			Driver:              s.driver,
			Class:               domain.FailureClassProviderError,
			Message:             fmt.Sprintf("the ACP agent rejected the %s interaction mode: %v", turnPolicy.InteractionMode, err),
			RefusedBeforePrompt: true,
			Err:                 err,
		}
	}

	blocks, err := s.buildPromptBlocks(input)
	if err != nil {
		return &provider.AdapterError{
			Driver:              s.driver,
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
		scope:               provider.NewTurnScope(s.driver, input, turnID, now),
		runtimePolicy:       turnPolicy,
		model:               resolvedModel,
		cancelFunc:          turnCancel,
		settleDone:          make(chan struct{}),
		msgOrdinals:         make(map[domain.MessageID]int),
		msgByNativeID:       make(map[string]domain.MessageID),
		userMsgByNativeID:   make(map[string]domain.MessageID),
		reasoningByNativeID: make(map[string]domain.TurnItemID),
		reasoningOrdinals:   make(map[domain.TurnItemID]int),
		tools:               make(map[string]*trackedTool),
		permPaths:           make(map[string]changedPaths),
		openRequests:        make(map[domain.RuntimeRequestID]openRequestRecord),
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		turnCancel()
		return provider.ErrSessionStopped
	}
	skippedHTTP := s.skippedHTTP
	s.skippedHTTP = false
	unsupportedAdditionalDirs := s.unsupportedAdditionalDirs
	s.unsupportedAdditionalDirs = false
	noticeCount := 0
	if skippedHTTP {
		noticeCount++
	}
	if unsupportedAdditionalDirs {
		noticeCount++
	}
	if noticeCount > 0 {
		ts.nextOrdinal = noticeCount
	}
	s.client.ArmPrompt(nativeID)
	s.activeTurn, s.lastTurn = ts, ts
	s.turnsByID[turnID] = ts
	s.nativeSessionID = nativeID
	s.session.Status = domain.ProviderSessionRunning
	s.session.Model = resolvedModel
	s.session.UpdatedAt = now
	sessSnap := s.session
	s.mu.Unlock()

	runIDCopy := input.RunID
	s.emitSessionUpdated(input.ThreadID, &runIDCopy, sessSnap, now)

	evStart := ts.scope.Event(provider.EventTurnStarted)
	evStart.RunOrdinal = input.RunOrdinal
	evStart.Timestamp = now
	evStart.ProviderTurn = ts.scope.ProviderTurn(domain.ProviderTurnRunning, ts.model, nil, "")
	s.emit(evStart)
	noticeOrdinal := 0
	if skippedHTTP {
		noticeOrdinal++
		s.emit(ts.scope.SystemNoticeEvent(noticeOrdinal, "This agent does not support HTTP MCP servers. xocode only sent command servers.", "warning", now))
	}
	if unsupportedAdditionalDirs {
		noticeOrdinal++
		s.emit(ts.scope.SystemNoticeEvent(noticeOrdinal, "This agent does not advertise additionalDirectories support. xocode still allows client-handled file and terminal operations in the attached directories.", "warning", now))
	}

	s.turnWg.Add(1)
	go func() {
		defer s.turnWg.Done()
		defer turnCancel()
		resp, err := s.client.Prompt(turnCtx, nativeID, blocks)
		s.settleTurn(ts, resp, err)
	}()
	return nil
}

func (s *Session) SteerTurn(ctx context.Context, input provider.SteerTurnInput) error {
	if s.client == nil || !s.client.CanSteerSession() {
		return &provider.AdapterError{
			Driver:  s.driver,
			Class:   domain.FailureClassValidationError,
			Message: "ACP agent does not advertise active-run steering capability",
			Err:     provider.ErrSteerUnsupported,
		}
	}
	if err := s.ensureOpen(); err != nil {
		return err
	}
	s.mu.Lock()
	ts, nativeID := s.activeTurn, s.nativeSessionID
	s.mu.Unlock()
	if ts == nil || nativeID == "" {
		return provider.ErrSteerDeclined
	}
	if input.ProviderThread.NativeThreadRef != nil && input.ProviderThread.NativeThreadRef.NativeID != "" {
		nativeID = input.ProviderThread.NativeThreadRef.NativeID
	}
	blocks, err := s.buildMessageBlocks(input.Message, input.AppContext, false, provider.StartTurnInput{})
	if err != nil {
		return &provider.AdapterError{
			Driver:  s.driver,
			Class:   domain.FailureClassValidationError,
			Message: err.Error(),
			Err:     err,
		}
	}
	if err := s.client.SteerPrompt(ctx, nativeID, blocks); err != nil {
		if errors.Is(err, provider.ErrSteerUnsupported) || errors.Is(err, provider.ErrSteerDeclined) {
			return err
		}
		var rpcErr *RPCError
		if errors.As(err, &rpcErr) {
			return fmt.Errorf("%w: %v", provider.ErrSteerDeclined, rpcErr)
		}
		return classifyACPError(s.driver, err, false)
	}
	s.emit(ts.scope.SteerCompleted(input.Message.MessageID))
	return nil
}

func (s *Session) InterruptTurn(ctx context.Context, input provider.InterruptTurnInput) error {
	s.mu.Lock()
	ts, nativeID := s.activeTurn, s.nativeSessionID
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

	s.cancelAllPendingPermissions()
	if _, err := s.client.Cancel(ctx, nativeID); err != nil {
		var exitErr *ProcessExitedError
		if errors.As(err, &exitErr) {
			return nil
		}
		return classifyACPError(s.driver, err, false)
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
			Driver:  s.driver,
			Class:   domain.FailureClassValidationError,
			Message: fmt.Sprintf("runtime request %s is not pending", input.RequestID),
		}
	}
	select {
	case pending.ch <- mapApprovalInputToACPResponse(pending, input):
	default:
	}
	return nil
}

func (s *Session) ApplyRuntimePolicy(_ context.Context, _ provider.RuntimePolicy) error {
	return provider.ErrUnsupported
}

func (s *Session) RollbackThread(_ context.Context, _ provider.RollbackThreadInput) error {
	return &provider.AdapterError{
		Driver:  s.driver,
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
			Driver:  s.driver,
			Class:   domain.FailureClassValidationError,
			Message: "ACP agent does not advertise session/fork capability",
			Err:     provider.ErrForkUnsupported,
		}
	}
	if input.SourceProviderThread.NativeThreadRef == nil || input.SourceProviderThread.NativeThreadRef.NativeID == "" {
		return domain.ProviderThread{}, &provider.AdapterError{
			Driver:  s.driver,
			Class:   domain.FailureClassValidationError,
			Message: "source ACP thread missing native sessionId",
			Err:     provider.ErrForkUnsupported,
		}
	}

	cwd := s.sessionCwd()
	if input.RuntimePolicy != nil && input.RuntimePolicy.Cwd != "" {
		cwd = input.RuntimePolicy.Cwd
	}
	s.syncCustomAgents(cwd)

	tools := s.offeredTools(input.Tools)
	resp, err := s.client.ForkSession(ctx, input.SourceProviderThread.NativeThreadRef.NativeID, cwd, s.mcpServers(tools))
	if err != nil {
		return domain.ProviderThread{}, classifyACPError(s.driver, err, true)
	}
	s.rememberTools(tools)
	s.syncDiscoveredCatalog(cwd)
	forkPolicy := s.runtimePolicy
	if input.RuntimePolicy != nil {
		forkPolicy = mergeRuntimePolicy(s.runtimePolicy, *input.RuntimePolicy)
	}
	if input.ModelSelection != nil {
		_, _ = s.applyLazySessionSettings(ctx, resp.SessionID, *input.ModelSelection, forkPolicy.InteractionMode)
	}
	_ = s.applyInteractionMode(ctx, resp.SessionID, forkPolicy.InteractionMode)
	return s.newProviderThread(input.TargetThreadID, resp.SessionID, &domain.ProviderThreadForkOrigin{
		ProviderThreadID: input.SourceProviderThread.ID,
		ProviderTurnID:   input.ProviderTurnID,
	}), nil
}

func (s *Session) Close(_ context.Context) error {
	s.mu.Lock()
	alreadyClosed, ts := s.closed, s.activeTurn
	s.closed = true
	s.mu.Unlock()
	if alreadyClosed {
		<-s.done
		return nil
	}

	s.emitter.Stop()
	s.cancelAllPendingPermissions()
	if ts != nil && ts.cancelFunc != nil {
		ts.cancelFunc()
	}

	err := s.client.Close()
	s.turnWg.Wait()
	if ts != nil {
		s.settleTurn(ts, nil, provider.ErrSessionStopped)
	}

	s.coalescer.Close()
	s.emitSessionExited(nil)
	s.emitter.Close()
	close(s.done)
	return err
}

func (s *Session) ensureOpen() error {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return provider.ErrSessionStopped
	}
	if termErr := s.client.transport.TerminationError(); termErr != nil {
		return classifyACPError(s.driver, termErr, true)
	}
	return nil
}

func (s *Session) syncDiscoveredCatalog(cwd string) {
	if s.client == nil {
		return
	}
	effectiveCwd := cmp.Or(strings.TrimSpace(cwd), s.sessionCwd())
	known, supported := s.client.SupportsModelSwitching()
	opts := s.client.CurrentConfigOptions()
	modes := s.client.CurrentModes()
	cmds := s.client.AvailableCommands()
	nativePlan := hasNativePlanMode(modes, opts, s.profile.modeOption)
	canCompact := hasCompactCommand(cmds)
	if s.adapter != nil {
		s.adapter.cacheDiscoveredCatalog(opts, s.client.CurrentModels(), effectiveCwd)
		s.adapter.cacheModelSwitchSupport(known, supported)
		s.adapter.cacheDiscoveredSessionFeatures(nativePlan, canCompact)
	}
	interactionModes := []domain.InteractionMode{domain.InteractionModeDefault}
	if nativePlan {
		interactionModes = append(interactionModes, domain.InteractionModePlan)
	}
	now := time.Now().UTC()
	s.mu.Lock()
	prevPlan := slices.Contains(s.session.Capabilities.RuntimePolicy.SupportedInteractionModes, domain.InteractionModePlan)
	prevCompact := s.session.Capabilities.Context.CanCompactContext
	prevSwitch := s.session.Capabilities.Sessions.SupportsModelSwitchInSession
	s.session.Capabilities.Sessions.SupportsModelSwitchInSession = known && supported
	s.session.Capabilities.Context.CanCompactContext = canCompact
	s.session.Capabilities.RuntimePolicy.SupportedInteractionModes = interactionModes
	changed := prevPlan != nativePlan || prevCompact != canCompact || prevSwitch != (known && supported)
	var sessSnap domain.ProviderSession
	if changed {
		s.session.UpdatedAt = now
		sessSnap = s.session
	}
	s.mu.Unlock()
	if changed {
		s.emitSessionUpdated(s.threadID, nil, sessSnap, now)
	}
}

func optionStringOrBool(opts map[string]any, keys ...string) string {
	for _, key := range keys {
		switch v := opts[key].(type) {
		case string:
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				return trimmed
			}
		case bool:
			return strconv.FormatBool(v)
		}
	}
	return ""
}

func (s *Session) applyRuntimeMode(ctx context.Context, nativeSessionID string) error {
	if len(s.profile.modes) == 0 {
		return nil
	}
	mode, ok := s.profile.agentModeFor(s.runtimePolicy.RuntimeMode)
	if !ok {
		return fmt.Errorf("%s has no %s mode", s.driver, s.runtimePolicy.RuntimeMode)
	}
	if s.profile.modeOption == "" {
		return nil
	}
	current, hasOption := s.currentOptionValue(s.profile.modeOption)
	if s.profile.modeFlag != "" {
		if !hasOption || current == mode {
			return nil
		}
		return fmt.Errorf("%s is in %q mode instead of %q", s.driver, current, mode)
	}
	if !hasOption {
		return fmt.Errorf("%s does not offer the %q option that sets its permission mode", s.driver, s.profile.modeOption)
	}
	return s.client.SetConfigOption(ctx, nativeSessionID, s.profile.modeOption, mode)
}

func (s *Session) currentOptionValue(id string) (string, bool) {
	opts := s.client.CurrentConfigOptions()
	i := slices.IndexFunc(opts, func(o SessionConfigOption) bool { return o.EffectiveID() == id })
	if i < 0 {
		return "", false
	}
	return opts[i].CurrentStringValue(), true
}

func (s *Session) rememberNonPlanMode(nativeSessionID string, target nativePlanTarget) {
	s.mu.Lock()
	if s.nonPlanModeSessionID != nativeSessionID {
		s.nonPlanModeSessionID = nativeSessionID
		s.nonPlanModeID = ""
	}
	if target.currentValue != "" && !strings.EqualFold(target.currentValue, "plan") {
		s.nonPlanModeID = target.currentValue
	}
	s.mu.Unlock()
	if s.adapter != nil {
		s.adapter.rememberNonPlanMode(nativeSessionID, target.currentValue)
	}
}

func (s *Session) savedNonPlanMode(nativeSessionID string) string {
	s.mu.Lock()
	saved := ""
	if s.nonPlanModeSessionID == nativeSessionID {
		saved = s.nonPlanModeID
	}
	s.mu.Unlock()
	if saved != "" {
		return saved
	}
	if s.adapter != nil {
		return s.adapter.savedNonPlanMode(nativeSessionID)
	}
	return ""
}

func (s *Session) desiredModeForTarget(nativeSessionID string, target nativePlanTarget, mode domain.InteractionMode) (string, bool) {
	inPlan := strings.EqualFold(target.currentValue, "plan")
	if mode == domain.InteractionModePlan {
		if inPlan {
			return "", false
		}
		return target.planValue, target.planValue != ""
	}
	if !inPlan {
		return "", false
	}
	saved := s.savedNonPlanMode(nativeSessionID)
	if saved != "" && slices.Contains(target.offeredValues, saved) {
		return saved, true
	}
	if target.fallbackValue == "" {
		return "", false
	}
	return target.fallbackValue, true
}

func (s *Session) currentNativePlanTarget(nativeSessionID string) (nativePlanTarget, bool) {
	if s.client == nil {
		return nativePlanTarget{}, false
	}
	modes := s.client.CurrentModes()
	var opts []SessionConfigOption
	if s.adapter == nil || !s.adapter.usesLegacyPlanMode(nativeSessionID) {
		opts = s.client.CurrentConfigOptions()
	}
	return findNativePlanTarget(modes, opts, s.profile.modeOption)
}

func (s *Session) applyInteractionMode(ctx context.Context, nativeSessionID string, mode domain.InteractionMode) error {
	if s.client == nil {
		return nil
	}
	target, ok := s.currentNativePlanTarget(nativeSessionID)
	if !ok {
		return nil
	}
	s.rememberNonPlanMode(nativeSessionID, target)

	desired, needsSwitch := s.desiredModeForTarget(nativeSessionID, target, mode)
	if !needsSwitch {
		return nil
	}

	if target.configOptionID != "" {
		err := s.client.SetConfigOption(ctx, nativeSessionID, target.configOptionID, desired)
		if err == nil {
			return nil
		}
		if !isMethodNotFound(err) {
			return fmt.Errorf("switch ACP mode to %q: %w", desired, err)
		}
		legacyTarget, hasLegacy := findNativePlanTarget(s.client.CurrentModes(), nil, s.profile.modeOption)
		if !hasLegacy {
			return fmt.Errorf("switch ACP mode to %q: %w", desired, err)
		}
		if s.adapter != nil {
			s.adapter.markLegacyPlanMode(nativeSessionID)
		}
		s.rememberNonPlanMode(nativeSessionID, legacyTarget)
		legacyDesired, legacyNeedsSwitch := s.desiredModeForTarget(nativeSessionID, legacyTarget, mode)
		if !legacyNeedsSwitch {
			return nil
		}
		applied, modeErr := s.client.SetLegacyMode(ctx, nativeSessionID, legacyDesired)
		if modeErr != nil {
			return fmt.Errorf("switch ACP mode to %q: %w", legacyDesired, modeErr)
		}
		if !applied {
			return fmt.Errorf("ACP session did not switch mode to %q", legacyDesired)
		}
		return nil
	}
	applied, err := s.client.SetLegacyMode(ctx, nativeSessionID, desired)
	if err != nil {
		return fmt.Errorf("switch ACP mode to %q: %w", desired, err)
	}
	if !applied {
		return fmt.Errorf("ACP session did not switch mode to %q", desired)
	}
	return nil
}

func (s *Session) applyLazySessionSettings(ctx context.Context, nativeSessionID string, sel domain.ModelSelection, interactionMode domain.InteractionMode) (string, error) {
	requestedModel := strings.TrimSpace(sel.Model)
	resolvedModel := s.client.CurrentModelID()
	if requestedModel != "" && !strings.EqualFold(requestedModel, DefaultModelSentinel) {
		applied, err := s.client.SetModel(ctx, nativeSessionID, requestedModel)
		if err != nil {
			return "", err
		}
		s.syncDiscoveredCatalog(s.sessionCwd())
		actualModel := s.client.CurrentModelID()
		known, _ := s.client.SupportsModelSwitching()
		if !applied {
			if actualModel != "" && !strings.EqualFold(actualModel, requestedModel) {
				return "", fmt.Errorf("agent is running model %q and did not switch to %q", actualModel, requestedModel)
			}
			if known {
				return "", fmt.Errorf("model %q is not available on this ACP session", requestedModel)
			}
			resolvedModel = actualModel
		} else {
			if actualModel != "" && !strings.EqualFold(actualModel, requestedModel) {
				return "", fmt.Errorf("agent kept model %q instead of switching to %q", actualModel, requestedModel)
			}
			resolvedModel = cmp.Or(actualModel, requestedModel)
		}
	}
	if len(sel.Options) == 0 {
		return resolvedModel, nil
	}
	if effort := optionStringOrBool(sel.Options, "effort", "reasoningEffort"); effort != "" {
		if _, err := s.client.SetThoughtLevel(ctx, nativeSessionID, effort); err != nil {
			return "", err
		}
	}

	modelOptID := s.client.ModelConfigOptionID()
	planOptID := ""
	if interactionMode == domain.InteractionModePlan {
		if target, ok := s.currentNativePlanTarget(nativeSessionID); ok {
			planOptID = target.configOptionID
		}
	}
	for _, k := range slices.Sorted(maps.Keys(sel.Options)) {
		trimmedKey := strings.TrimSpace(k)
		if k == "effort" || k == "reasoningEffort" || trimmedKey == s.profile.modeOption || (modelOptID != "" && trimmedKey == modelOptID) || (planOptID != "" && trimmedKey == planOptID) {
			continue
		}
		if _, err := s.client.SetOption(ctx, nativeSessionID, k, sel.Options[k]); err != nil {
			return "", err
		}
	}
	if requestedModel != "" && !strings.EqualFold(requestedModel, DefaultModelSentinel) {
		if finalModel := s.client.CurrentModelID(); finalModel != "" && !strings.EqualFold(finalModel, requestedModel) {
			return "", fmt.Errorf("agent switched to model %q instead of requested %q", finalModel, requestedModel)
		}
	}
	return resolvedModel, nil
}

func (s *Session) setProviderThread(pt domain.ProviderThread, nativeID string) {
	s.mu.Lock()
	s.providerThread, s.nativeSessionID = &pt, nativeID
	s.mu.Unlock()

	ptCopy, ptID := pt, pt.ID
	var threadID domain.ThreadID
	if pt.AppThreadID != nil {
		threadID = *pt.AppThreadID
	}
	s.emit(provider.ProviderEvent{
		Type:             provider.EventThreadUpdated,
		ThreadID:         threadID,
		ProviderThreadID: &ptID,
		ProviderThread:   &ptCopy,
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
	opts := s.client.CurrentConfigOptions()
	if s.adapter != nil {
		opts = s.adapter.withCustomAgentOptions(opts, s.sessionCwd())
	}
	if len(opts) > 0 {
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

func (s *Session) buildPromptBlocks(input provider.StartTurnInput) ([]ContentBlock, error) {
	return s.buildMessageBlocks(input.Message, input.AppContext, true, input)
}

func (s *Session) buildMessageBlocks(msg provider.TurnMessage, appContext []provider.AppContextNote, includeInstructions bool, startInput provider.StartTurnInput) ([]ContentBlock, error) {
	caps := s.client.AgentCapabilities()
	supportsImages := caps.PromptCapabilities != nil && caps.PromptCapabilities.Image
	supportsAudio := caps.PromptCapabilities != nil && caps.PromptCapabilities.Audio

	var mediaBlocks []ContentBlock
	var notes []string
	remainingAudio := int64(provider.MaxACPAudioBudgetBytes)
	multipleAttachments := len(msg.Attachments) > 1

	for _, attachment := range msg.Attachments {
		if supportsImages && provider.IsImageAttachment(attachment) {
			data, err := provider.ReadAttachment(attachment)
			if err != nil {
				return nil, err
			}
			mediaBlocks = append(mediaBlocks, ContentBlock{Type: "image", Data: base64.StdEncoding.EncodeToString(data), MimeType: attachment.MimeType})
			continue
		}
		if supportsAudio && provider.IsWAVAttachmentCandidate(attachment) &&
			(attachment.Size == 0 || (attachment.Size > 44 && attachment.Size <= remainingAudio)) {
			data, err := provider.ReadAttachment(attachment)
			if err == nil && int64(len(data)) <= remainingAudio && provider.IsValidWAVAudio(data) {
				remainingAudio -= int64(len(data))
				if multipleAttachments && attachment.Path != "" {
					mediaBlocks = append(mediaBlocks, ContentBlock{Type: "text", Text: fmt.Sprintf("[Audio from %s]", attachment.Path)})
				}
				mediaBlocks = append(mediaBlocks, ContentBlock{
					Type:     "audio",
					Data:     base64.StdEncoding.EncodeToString(data),
					MimeType: "audio/wav",
				})
				continue
			}
		}
		notes = append(notes, provider.AttachmentNote(attachment))
	}

	textParts := append(provider.AppContextTexts(appContext), notes...)
	promptText := msg.Text
	if includeInstructions {
		promptText = s.promptWithInstructions(startInput)
	}
	if promptText != "" {
		textParts = append(textParts, promptText)
	}
	if combined := strings.Join(textParts, "\n\n"); combined != "" || len(mediaBlocks) == 0 {
		return slices.Insert(mediaBlocks, 0, ContentBlock{Type: "text", Text: combined}), nil
	}
	return mediaBlocks, nil
}

func (s *Session) promptWithInstructions(input provider.StartTurnInput) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	text := input.Message.Text
	if s.tools == nil || strings.HasPrefix(strings.TrimSpace(text), "/") {
		return text
	}
	current := provider.ACPInstructionState{
		InteractionMode:     input.RuntimePolicy.InteractionMode,
		HasMCP:              true,
		ExposureMode:        cmp.Or(s.tools.ExposureMode, "deferred-proxy"),
		ForgeAvailable:      s.tools.ForgeAvailable,
		IsSubagent:          s.tools.IsSubagent,
		ProjectInstructions: s.tools.ProjectInstructions.RenderForDriver(domain.DriverACP),
		CustomInstructions:  s.tools.CustomInstructions,
		Model:               input.ModelSelection.Model,
	}
	prompt := provider.ACPPromptWithInstructions(text, current, s.instructionState)
	s.instructionState = &current
	return prompt
}

func (s *Session) handleSessionUpdate(notification SessionNotification, upd *SessionUpdateEnvelope) {
	now := time.Now().UTC()

	s.mu.Lock()
	activeNativeID := s.nativeSessionID
	s.mu.Unlock()
	if notification.SessionID != "" && activeNativeID != "" && notification.SessionID != activeNativeID {
		return
	}

	switch upd.SessionUpdate {
	case "compaction_update":
		if upd.Status != nil && *upd.Status == "completed" {
			s.mu.Lock()
			if s.nativeSessionID == notification.SessionID {
				s.instructionState = nil
			}
			s.mu.Unlock()
		}
		return
	case "available_commands_update", "current_mode_update", "config_option_update":
		if s.client != nil {
			s.syncDiscoveredCatalog(s.sessionCwd())
			if upd.SessionUpdate == "current_mode_update" || upd.SessionUpdate == "config_option_update" {
				targetSessionID := cmp.Or(notification.SessionID, activeNativeID)
				if target, ok := s.currentNativePlanTarget(targetSessionID); ok {
					s.rememberNonPlanMode(targetSessionID, target)
				}
			}
		} else if upd.SessionUpdate == "available_commands_update" && s.adapter != nil {
			s.adapter.cacheCompactSupport(hasCompactCommand(upd.AvailableCommands))
			s.mu.Lock()
			s.session.Capabilities = s.adapter.Capabilities()
			s.mu.Unlock()
		}
		s.mu.Lock()
		pt, nativeID := s.providerThread, s.nativeSessionID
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
	tools := s.tools
	s.mu.Unlock()
	if ts == nil {
		return
	}

	ts.mu.Lock()
	if ts.settled {
		ts.mu.Unlock()
		return
	}
	turnID := ts.scope.ProviderTurnID

	switch upd.SessionUpdate {
	case "agent_message_chunk", "agent_thought_chunk":
		delta := upd.DisplayText()
		if delta == "" {
			ts.mu.Unlock()
			return
		}
		var itemKey, kind string
		var prevMsgID *domain.MessageID
		var prevReasoningID *domain.TurnItemID
		if upd.SessionUpdate == "agent_message_chunk" {
			if ts.assistantMsgID != nil && upd.MessageID != "" && ts.assistantNativeMsgID != "" && upd.MessageID != ts.assistantNativeMsgID {
				prev := *ts.assistantMsgID
				prevMsgID = &prev
				ts.assistantMsgID = nil
				ts.assistantNativeMsgID = ""
			}
			if ts.assistantMsgID == nil {
				if upd.MessageID != "" {
					if existing, ok := ts.msgByNativeID[upd.MessageID]; ok {
						id := existing
						ts.assistantMsgID = &id
						ts.assistantNativeMsgID = upd.MessageID
					}
				}
				if ts.assistantMsgID == nil {
					mid := domain.NewMessageID()
					ts.assistantMsgID = &mid
					ts.nextOrdinal++
					ts.msgOrdinals[mid] = ts.nextOrdinal
					ts.assistantNativeMsgID = upd.MessageID
					if upd.MessageID != "" {
						ts.msgByNativeID[upd.MessageID] = mid
					}
				}
			} else if ts.assistantNativeMsgID == "" && upd.MessageID != "" {
				ts.assistantNativeMsgID = upd.MessageID
				ts.msgByNativeID[upd.MessageID] = *ts.assistantMsgID
			}
			itemKey, kind = string(*ts.assistantMsgID), "text"
		} else {
			if ts.reasoningItemID != nil && upd.MessageID != "" && ts.reasoningNativeID != "" && upd.MessageID != ts.reasoningNativeID {
				prev := *ts.reasoningItemID
				prevReasoningID = &prev
				ts.reasoningItemID = nil
				ts.reasoningNativeID = ""
			}
			if ts.reasoningItemID == nil {
				if upd.MessageID != "" {
					if existing, ok := ts.reasoningByNativeID[upd.MessageID]; ok {
						id := existing
						ts.reasoningItemID = &id
						ts.reasoningNativeID = upd.MessageID
					}
				}
				if ts.reasoningItemID == nil {
					iid := domain.NewTurnItemID()
					ts.reasoningItemID = &iid
					ts.nextOrdinal++
					ts.reasoningOrdinal = ts.nextOrdinal
					ts.reasoningOrdinals[iid] = ts.nextOrdinal
					ts.reasoningNativeID = upd.MessageID
					if upd.MessageID != "" {
						ts.reasoningByNativeID[upd.MessageID] = iid
					}
				}
			} else if ts.reasoningNativeID == "" && upd.MessageID != "" {
				ts.reasoningNativeID = upd.MessageID
				ts.reasoningByNativeID[upd.MessageID] = *ts.reasoningItemID
			}
			itemKey, kind = string(*ts.reasoningItemID), "reasoning"
		}
		ts.mu.Unlock()
		if prevMsgID != nil {
			s.coalescer.Complete(turnID.String(), string(*prevMsgID), "text", "", false)
		}
		if prevReasoningID != nil {
			s.coalescer.Complete(turnID.String(), string(*prevReasoningID), "reasoning", "", false)
		}
		s.coalescer.Append(turnID.String(), itemKey, kind, delta)

	case "agent_message", "agent_thought", "user_message":
		if len(upd.RawContent) == 0 && upd.Content == nil && len(upd.ContentBlocks) == 0 {
			ts.mu.Unlock()
			return
		}
		fullText := upd.DisplayText()
		switch upd.SessionUpdate {
		case "agent_message":
			var mid domain.MessageID
			if upd.MessageID != "" {
				if existing, ok := ts.msgByNativeID[upd.MessageID]; ok {
					mid = existing
				}
			}
			if mid == "" && ts.assistantMsgID != nil && (upd.MessageID == "" || ts.assistantNativeMsgID == "" || ts.assistantNativeMsgID == upd.MessageID) {
				mid = *ts.assistantMsgID
			}
			if mid == "" {
				mid = domain.NewMessageID()
				ts.nextOrdinal++
				ts.msgOrdinals[mid] = ts.nextOrdinal
			}
			if upd.MessageID != "" {
				ts.msgByNativeID[upd.MessageID] = mid
			}
			idCopy := mid
			ts.assistantMsgID = &idCopy
			ts.assistantNativeMsgID = upd.MessageID
			ts.mu.Unlock()
			s.coalescer.Replace(turnID.String(), string(mid), "text", fullText)

		case "agent_thought":
			var iid domain.TurnItemID
			if upd.MessageID != "" {
				if existing, ok := ts.reasoningByNativeID[upd.MessageID]; ok {
					iid = existing
				}
			}
			if iid == "" && ts.reasoningItemID != nil && (upd.MessageID == "" || ts.reasoningNativeID == "" || ts.reasoningNativeID == upd.MessageID) {
				iid = *ts.reasoningItemID
			}
			if iid == "" {
				iid = domain.NewTurnItemID()
				ts.nextOrdinal++
				ts.reasoningOrdinal = ts.nextOrdinal
				ts.reasoningOrdinals[iid] = ts.nextOrdinal
			}
			if upd.MessageID != "" {
				ts.reasoningByNativeID[upd.MessageID] = iid
			}
			idCopy := iid
			ts.reasoningItemID = &idCopy
			ts.reasoningNativeID = upd.MessageID
			ts.mu.Unlock()
			s.coalescer.Replace(turnID.String(), string(iid), "reasoning", fullText)

		case "user_message":
			var mid domain.MessageID
			if upd.MessageID != "" {
				if existing, ok := ts.userMsgByNativeID[upd.MessageID]; ok {
					mid = existing
				}
			}
			if mid == "" {
				mid = domain.NewMessageID()
				ts.nextOrdinal++
				ts.msgOrdinals[mid] = ts.nextOrdinal
			}
			if upd.MessageID != "" {
				ts.userMsgByNativeID[upd.MessageID] = mid
			}
			ord := ts.msgOrdinals[mid]
			ts.mu.Unlock()
			runID := ts.scope.RunID
			nodeID := ts.scope.RootNodeID
			evMsg := ts.scope.Event(provider.EventMessageUpdated)
			evMsg.Timestamp = now
			evMsg.Message = &domain.ConversationMessage{
				ID:             mid,
				ThreadID:       ts.scope.ThreadID,
				RunID:          &runID,
				NodeID:         &nodeID,
				Role:           domain.MessageRoleUser,
				Text:           fullText,
				CreatedBy:      domain.ActorUser,
				CreationSource: domain.CreationSourceProvider,
				CreatedAt:      ts.scope.StartedAt,
				UpdatedAt:      now,
			}
			s.emit(evMsg)
			ti := ts.scope.TurnItem(domain.TurnItemID("usr_"+string(mid)), domain.TurnItemUserMessage, &nodeID, ord, domain.TurnItemStatusCompleted, now)
			ti.NativeItemRef = ts.scope.StrongRef(upd.MessageID)
			ti.MessageID = &mid
			ti.Text = fullText
			ti.CreatedBy = domain.ActorUser
			ti.CreationSource = domain.CreationSourceProvider
			ti.CompletedAt = &now
			evItem := ts.scope.Event(provider.EventTurnItemUpdated)
			evItem.TurnItem = &ti
			evItem.Timestamp = now
			s.emit(evItem)
		}

	case "tool_call", "tool_call_update", "tool_call_content_chunk":
		if strings.TrimSpace(upd.ToolCallID) == "" {
			ts.mu.Unlock()
			return
		}
		var prevMsgID *domain.MessageID
		if ts.assistantMsgID != nil {
			prev := *ts.assistantMsgID
			prevMsgID = &prev
			ts.assistantMsgID = nil
			ts.assistantNativeMsgID = ""
		}
		tracked := ts.tools[upd.ToolCallID]
		prevOutput := ""
		if tracked == nil {
			ts.nextOrdinal++
			tracked = &trackedTool{itemID: domain.NewTurnItemID(), ordinal: ts.nextOrdinal}
			ts.tools[upd.ToolCallID] = tracked
		} else if tracked.state != nil {
			prevOutput = tracked.state.Output
		}
		tracked.state = MergeToolCallUpdate(tracked.state, upd)
		if tools != nil && tools.Outputs != nil && !tracked.cacheConsumed && IsTerminalToolStatus(tracked.state.Status) {
			tracked.cacheConsumed = true
			lookupName := cmp.Or(tracked.state.Name, tracked.state.Title)
			if tracked.state.Output == "" && tracked.state.RawOutput == nil {
				if cached, ok := tools.Outputs.Take(lookupName, tracked.state.RawInput); ok {
					tracked.state.Output = BoundToolOutput(cached)
				}
			} else {
				tools.Outputs.Consume(lookupName, tracked.state.RawInput, tracked.state.Output)
			}
		}
		item := buildToolTurnItem(tracked, ts, now)
		itemID := tracked.itemID
		outputDelta := ""
		if len(tracked.state.Output) > len(prevOutput) && strings.HasPrefix(tracked.state.Output, prevOutput) {
			outputDelta = tracked.state.Output[len(prevOutput):]
		}
		ts.mu.Unlock()
		if prevMsgID != nil {
			s.coalescer.Complete(turnID.String(), string(*prevMsgID), "text", "", false)
		}
		s.coalescer.FlushPending(turnID.String())

		if outputDelta != "" && item.Type == domain.TurnItemCommandExecution {
			evDelta := ts.scope.Event(provider.EventCommandOutputDelta)
			evDelta.ItemID = &itemID
			evDelta.Delta = outputDelta
			evDelta.Timestamp = now
			s.emit(evDelta)
		}
		evItem := ts.scope.Event(provider.EventTurnItemUpdated)
		evItem.TurnItem = &item
		evItem.Timestamp = now
		s.emit(evItem)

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
		planID, planItemID, ord := *ts.planID, *ts.planItemID, ts.planOrdinal
		ts.mu.Unlock()
		s.coalescer.FlushPending(turnID.String())

		planArtifact, turnItem := buildPlanEvents(upd, planID, planItemID, ord, ts, now)
		if planArtifact != nil {
			ev := ts.scope.Event(provider.EventPlanUpdated)
			ev.Plan = planArtifact
			ev.Timestamp = now
			s.emit(ev)
		}
		if turnItem != nil {
			ev := ts.scope.Event(provider.EventTurnItemUpdated)
			ev.TurnItem = turnItem
			ev.Timestamp = now
			s.emit(ev)
		}

	case "usage_update":
		ts.mu.Unlock()
		usage := &domain.TokenUsage{UsedTokens: int(upd.Used), UpdatedAt: now}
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

		ev := ts.scope.Event(provider.EventTokenUsageUpdated)
		ev.TokenUsage = usage
		ev.Timestamp = now
		s.emit(ev)

	default:
		ts.mu.Unlock()
	}
}

func (ts *turnState) trackedToolSnapshot(toolCallID string, reqPaths changedPaths) (*domain.TurnItemID, *ToolCallState) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	mergedPerm := mergeChangedPaths(ts.permPaths[toolCallID], reqPaths)
	if mergedPerm.unknown || len(mergedPerm.paths) > 0 {
		ts.permPaths[toolCallID] = mergedPerm
	}
	tracked, ok := ts.tools[toolCallID]
	if !ok {
		if !mergedPerm.unknown && len(mergedPerm.paths) == 0 {
			return nil, nil
		}
		return nil, &ToolCallState{ToolCallID: toolCallID, ChangedPaths: cloneChangedPaths(mergedPerm)}
	}
	id := tracked.itemID
	if tracked.state == nil {
		if !mergedPerm.unknown && len(mergedPerm.paths) == 0 {
			return &id, nil
		}
		return &id, &ToolCallState{ToolCallID: toolCallID, ChangedPaths: cloneChangedPaths(mergedPerm)}
	}
	cp := *tracked.state
	cp.Locations = slices.Clone(tracked.state.Locations)
	cp.Diffs = slices.Clone(tracked.state.Diffs)
	cp.ChangedPaths = mergeChangedPaths(tracked.state.ChangedPaths, mergedPerm)
	return &id, &cp
}

func (s *Session) handlePermissionRequest(ctx context.Context, req RequestPermissionRequest) (RequestPermissionResponse, *RPCError) {
	s.mu.Lock()
	ts := s.activeTurn
	activeNativeID := s.nativeSessionID
	s.mu.Unlock()

	useClientBoundary := s.profile.answersByPolicy()
	if useClientBoundary && req.SessionID != "" && activeNativeID != "" && req.SessionID != activeNativeID {
		return CancelledPermissionResponse(), nil
	}
	policy := s.runtimePolicy
	var (
		toolItemID   *domain.TurnItemID
		trackedState *ToolCallState
	)
	if ts != nil {
		policy = ts.runtimePolicy
		if req.SessionID == "" || activeNativeID == "" || req.SessionID == activeNativeID {
			toolItemID, trackedState = ts.trackedToolSnapshot(req.ToolCall.ToolCallID, changedPathsOfToolCall(req.ToolCall))
		}
	}

	if useClientBoundary {
		switch evaluatePermissionDisposition(policy, req, trackedState) {
		case dispositionAllow:
			return selectAutoApprovedPermissionOption(req), nil
		case dispositionDeny:
			return selectAutoDeniedPermissionOption(req), nil
		}
	}

	now := time.Now().UTC()
	reqID := domain.NewRuntimeRequestID()

	s.mu.Lock()
	s.session.Status = domain.ProviderSessionWaiting
	s.session.UpdatedAt = now
	sessSnap := s.session
	s.mu.Unlock()

	var (
		threadID = s.threadID
		runID    *domain.RunID
		ptID     *domain.ProviderThreadID
		turnID   *domain.ProviderTurnID
		nodeID   domain.NodeID
	)
	if ts != nil {
		r, p, t := ts.scope.RunID, ts.scope.ProviderThreadID, ts.scope.ProviderTurnID
		threadID, runID, ptID, turnID, nodeID = ts.scope.ThreadID, &r, &p, &t, ts.scope.RootNodeID
		s.coalescer.FlushPending(t.String())
	}

	options, decToOpt, optByID := buildApprovalOptions(req.Options)
	reason := ""
	if req.Description != nil {
		reason = *req.Description
	}
	reqKind := req.ToolCall.Kind
	if useClientBoundary {
		eff := effectivePermissionKind(req, trackedState)
		reqKind = &eff
	}
	domainReq := domain.RuntimeRequest{
		ID:             reqID,
		ThreadID:       threadID,
		RunID:          runID,
		NodeID:         nodeID,
		ProviderTurnID: turnID,
		NativeRequestRef: &domain.ProviderRef{
			Driver:   s.driver,
			NativeID: req.ToolCall.ToolCallID,
			Strength: domain.NativeRefStrong,
		},
		ToolItemID: toolItemID,
		Kind:       mapToolKindToRequestKind(reqKind),
		Status:     domain.RuntimeRequestPending,
		Prompt:     FormatPermissionSummary(req),
		Reason:     reason,
		Options:    options,
		ResponseCapability: domain.RuntimeRequestResponseCapability{
			Type:              "live",
			ProviderSessionID: &s.id,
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

	var approvalItem *domain.TurnItem
	if ts != nil {
		ts.mu.Lock()
		ts.nextOrdinal++
		ord := ts.nextOrdinal
		itemNodeID := nodeID
		ti := ts.scope.TurnItem(domain.TurnItemID("reqitem_"+string(reqID)), domain.TurnItemApprovalRequest, &itemNodeID, ord, domain.TurnItemStatusWaiting, now)
		ti.RequestID = &reqID
		ti.RequestKind = domainReq.Kind
		ti.Prompt = domainReq.Prompt
		ti.Reason = domainReq.Reason
		ti.Options = domainReq.Options
		ti.ToolName = cmp.Or(derefString(req.ToolCall.Name), derefString(req.ToolCall.Kind))
		ti.StartedAt = &now
		approvalItem = &ti
		if !ts.settled {
			ts.openRequests[reqID] = openRequestRecord{request: domainReq, item: &ti}
		}
		ts.mu.Unlock()
	}

	s.emitSessionUpdated(threadID, runID, sessSnap, now)
	reqCopy := domainReq
	s.emit(provider.ProviderEvent{
		Type:             provider.EventRuntimeRequestUpdate,
		ThreadID:         threadID,
		RunID:            runID,
		ProviderThreadID: ptID,
		ProviderTurnID:   turnID,
		Timestamp:        now,
		RuntimeRequest:   &reqCopy,
	})
	if approvalItem != nil {
		itemCopy := *approvalItem
		s.emit(provider.ProviderEvent{
			Type:             provider.EventTurnItemUpdated,
			ThreadID:         threadID,
			RunID:            runID,
			ProviderThreadID: ptID,
			ProviderTurnID:   turnID,
			Timestamp:        now,
			TurnItem:         &itemCopy,
		})
	}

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
	dec := domain.ApprovalCancel
	if acpResp.Outcome.Outcome == "selected" {
		dec = optionDecision(pending.optIDs[acpResp.Outcome.OptionID])
	}
	domainReq.Decision = &dec

	if ts != nil {
		ts.mu.Lock()
		delete(ts.openRequests, reqID)
		settled := ts.settled
		ts.mu.Unlock()
		if !settled {
			reqDone := domainReq
			s.emit(provider.ProviderEvent{
				Type:             provider.EventRuntimeRequestUpdate,
				ThreadID:         threadID,
				RunID:            runID,
				ProviderThreadID: ptID,
				ProviderTurnID:   turnID,
				Timestamp:        resolvedAt,
				RuntimeRequest:   &reqDone,
			})
			if approvalItem != nil {
				itemDone := *approvalItem
				itemDone.Status = domain.TurnItemStatusCancelled
				if resolvedStatus == domain.RuntimeRequestResolved && provider.IsAcceptedDecision(dec) {
					itemDone.Status = domain.TurnItemStatusCompleted
				}
				itemDone.CompletedAt = &resolvedAt
				itemDone.UpdatedAt = resolvedAt
				s.emit(provider.ProviderEvent{
					Type:             provider.EventTurnItemUpdated,
					ThreadID:         threadID,
					RunID:            runID,
					ProviderThreadID: ptID,
					ProviderTurnID:   turnID,
					Timestamp:        resolvedAt,
					TurnItem:         &itemDone,
				})
			}
			s.mu.Lock()
			if s.session.Status == domain.ProviderSessionWaiting {
				s.session.Status = domain.ProviderSessionRunning
				s.session.UpdatedAt = resolvedAt
				sn := s.session
				s.mu.Unlock()
				s.emitSessionUpdated(threadID, runID, sn, resolvedAt)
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

func (s *Session) onCoalescedDelta(upd provider.TextDeltaUpdate) {
	s.mu.Lock()
	ts := s.turnsByID[domain.ProviderTurnID(upd.TurnID)]
	s.mu.Unlock()
	if ts == nil {
		return
	}

	now := time.Now().UTC()
	nodeID := ts.scope.RootNodeID

	if upd.Kind == "reasoning" {
		itemID := domain.TurnItemID(upd.ItemID)
		ts.mu.Lock()
		ord := ts.reasoningOrdinals[itemID]
		if ord == 0 {
			ord = ts.reasoningOrdinal
		}
		termStatus := ts.termStatus
		ts.mu.Unlock()
		status := domain.TurnItemStatusRunning
		if upd.Completed {
			switch termStatus {
			case domain.RunStatusCancelled, domain.RunStatusInterrupted:
				status = domain.TurnItemStatusCancelled
			case domain.RunStatusFailed:
				status = domain.TurnItemStatusFailed
			default:
				status = domain.TurnItemStatusCompleted
			}
		}
		ts.scope.EmitCoalescedReasoning(s.emitter, upd, itemID, &nodeID, "", ord, status, nil, now)
		return
	}

	msgID := domain.MessageID(upd.ItemID)
	ts.mu.Lock()
	ord := ts.msgOrdinals[msgID]
	ts.mu.Unlock()
	ts.scope.EmitCoalescedAssistant(s.emitter, upd, msgID, domain.AssistantMessageItemID(msgID), &nodeID, "", ord, ts.scope.StartedAt, nil, true, now)
}

func (s *Session) handleTransportTermination(err error) {
	s.cancelAllPendingPermissions()

	s.mu.Lock()
	ts, last, closed := s.activeTurn, s.lastTurn, s.closed
	s.mu.Unlock()

	if closed {
		err = provider.ErrSessionStopped
	}
	if ts != nil {
		s.settleTurn(ts, nil, err)
	} else if last != nil {
		<-last.settleDone
	}
	if closed {
		s.emitSessionExited(nil)
	} else {
		s.emitSessionExited(err)
	}
	s.emitter.Close()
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

	var openTools []*trackedTool
	var openReqs []openRequestRecord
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
	termStatus := domain.RunStatusCompleted
	turnStatus := domain.ProviderTurnCompleted
	toolSettleStatus := domain.TurnItemStatusCompleted
	threadDisposition := provider.ThreadDispositionReusable
	var failure *domain.ProviderFailure
	var reason string

	s.mu.Lock()
	sessionClosed := s.closed
	s.mu.Unlock()

	setFailed := func(err error, msg string) {
		termStatus, turnStatus, toolSettleStatus = domain.RunStatusFailed, domain.ProviderTurnFailed, domain.TurnItemStatusFailed
		ae := classifyACPError(s.driver, err, false)
		f := ae.ToProviderFailure()
		failure = &f
		reason = cmp.Or(msg, ae.Error())
	}

	switch {
	case promptErr != nil:
		var exitErr *ProcessExitedError
		if interrupted && (errors.Is(promptErr, context.Canceled) || errors.Is(promptErr, provider.ErrSessionStopped)) {
			termStatus, turnStatus, toolSettleStatus, reason = domain.RunStatusCancelled, domain.ProviderTurnCancelled, domain.TurnItemStatusCancelled, "cancelled by user"
			if errors.Is(promptErr, provider.ErrSessionStopped) || s.client.TerminationError() != nil {
				threadDisposition = provider.ThreadDispositionBroken
			}
		} else if errors.Is(promptErr, provider.ErrSessionStopped) || (sessionClosed && errors.Is(promptErr, context.Canceled)) {
			termStatus, turnStatus, toolSettleStatus = domain.RunStatusInterrupted, domain.ProviderTurnInterrupted, domain.TurnItemStatusInterrupted
			threadDisposition, reason = provider.ThreadDispositionBroken, "session stopped"
		} else if errors.As(promptErr, &exitErr) {
			threadDisposition = provider.ThreadDispositionBroken
			setFailed(promptErr, exitErr.Error())
		} else {
			setFailed(promptErr, "")
		}
	case resp != nil && resp.StopReason == StopReasonCancelled:
		termStatus, turnStatus, toolSettleStatus, reason = domain.RunStatusCancelled, domain.ProviderTurnCancelled, domain.TurnItemStatusCancelled, "cancelled"
	case resp != nil && resp.Error != nil:
		setFailed(resp.Error, resp.Error.Error())
	case resp != nil && resp.StopReason == StopReasonRefusal:
		termStatus, turnStatus, toolSettleStatus, reason = domain.RunStatusFailed, domain.ProviderTurnFailed, domain.TurnItemStatusFailed, "refusal"
		failure = &domain.ProviderFailure{
			Class:   domain.FailureClassProviderError,
			Message: "ACP agent refused to continue the turn",
			Code:    string(StopReasonRefusal),
		}
	case resp != nil && resp.StopReason == StopReasonMaxTokens:
		termStatus, turnStatus, toolSettleStatus, reason = domain.RunStatusFailed, domain.ProviderTurnFailed, domain.TurnItemStatusFailed, string(StopReasonMaxTokens)
		failure = &domain.ProviderFailure{
			Class:   domain.FailureClassProviderError,
			Message: "ACP agent reached the maximum token limit for this turn",
			Code:    string(StopReasonMaxTokens),
		}
	case resp != nil && resp.StopReason == StopReasonMaxTurnRequests:
		termStatus, turnStatus, toolSettleStatus, reason = domain.RunStatusFailed, domain.ProviderTurnFailed, domain.TurnItemStatusFailed, string(StopReasonMaxTurnRequests)
		failure = &domain.ProviderFailure{
			Class:   domain.FailureClassProviderError,
			Message: "ACP agent reached the maximum turn request limit",
			Code:    string(StopReasonMaxTurnRequests),
		}
	case resp != nil:
		reason = string(resp.StopReason)
	}

	ts.mu.Lock()
	ts.termStatus = termStatus
	ts.mu.Unlock()
	s.coalescer.FlushTurn(ts.scope.ProviderTurnID.String())

	s.mu.Lock()
	delete(s.turnsByID, ts.scope.ProviderTurnID)
	s.mu.Unlock()

	for _, t := range openTools {
		switch toolSettleStatus {
		case domain.TurnItemStatusCompleted:
			t.state.Status = "completed"
		case domain.TurnItemStatusCancelled:
			t.state.Status = "cancelled"
		default:
			t.state.Status = "failed"
		}
		item := buildToolTurnItem(t, ts, now)
		item.Status = toolSettleStatus
		item.CompletedAt = &now
		ev := ts.scope.Event(provider.EventTurnItemUpdated)
		ev.TurnItem = &item
		ev.Timestamp = now
		s.emit(ev)
	}

	for _, rec := range openReqs {
		dec := domain.ApprovalCancel
		r := rec.request
		r.Status, r.ResolvedAt, r.Decision = domain.RuntimeRequestCancelled, &now, &dec
		reqCopy := r
		ev := ts.scope.Event(provider.EventRuntimeRequestUpdate)
		ev.RuntimeRequest = &reqCopy
		ev.Timestamp = now
		s.emit(ev)
		if rec.item != nil {
			itemCopy := *rec.item
			itemCopy.Status = domain.TurnItemStatusCancelled
			itemCopy.CompletedAt = &now
			itemCopy.UpdatedAt = now
			evItem := ts.scope.Event(provider.EventTurnItemUpdated)
			evItem.TurnItem = &itemCopy
			evItem.Timestamp = now
			s.emit(evItem)
		}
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
		ev := ts.scope.Event(provider.EventTokenUsageUpdated)
		ev.TokenUsage = u
		ev.Timestamp = now
		s.emit(ev)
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

	pturn := ts.scope.ProviderTurn(turnStatus, ts.model, &now, "")
	pturn.TokenUsage = turnUsage

	evUpd := ts.scope.Event(provider.EventTurnUpdated)
	evUpd.ProviderTurn = pturn
	evUpd.Timestamp = now
	s.emit(evUpd)

	evTerm := ts.scope.TerminalEvent(pturn, termStatus, threadDisposition, failure)
	evTerm.Reason = reason
	evTerm.Timestamp = now
	s.emit(evTerm)

	s.emitSessionUpdated(ts.scope.ThreadID, nil, sessSnap, now)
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
			exitCode, reason = &code, exitErr.Error()
			if exitErr.ExitCode != 0 || exitErr.Signal != "" {
				s.session.Status, s.session.LastError = domain.ProviderSessionError, exitErr.Error()
				f := classifyACPError(s.driver, err, false).ToProviderFailure()
				failure = &f
			} else {
				s.session.Status = domain.ProviderSessionStopped
			}
		} else {
			s.session.Status, s.session.LastError, reason = domain.ProviderSessionError, err.Error(), err.Error()
			f := classifyACPError(s.driver, err, false).ToProviderFailure()
			failure = &f
		}
	} else {
		s.session.Status = domain.ProviderSessionStopped
	}
	s.session.UpdatedAt = now
	sessSnap := s.session
	s.mu.Unlock()

	s.emit(provider.ProviderEvent{
		Type:            provider.EventSessionExited,
		ThreadID:        s.threadID,
		Timestamp:       now,
		ProviderSession: &sessSnap,
		Failure:         failure,
		Reason:          reason,
		ExitCode:        exitCode,
	})
}

func buildApprovalOptions(native []PermissionOption) ([]domain.ApprovalOption, map[domain.ApprovalDecision]string, map[string]PermissionOption) {
	decToOpt := make(map[domain.ApprovalDecision]string, len(native))
	optByID := make(map[string]PermissionOption, len(native))
	opts := make([]domain.ApprovalOption, 0, len(native)+1)
	hasDecline := false

	for _, o := range native {
		optByID[o.OptionID] = o
		dec := optionDecision(o)
		hasDecline = hasDecline || o.Kind == PermissionRejectOnce || o.Kind == PermissionRejectAlways
		if current, exists := decToOpt[dec]; !exists || o.Kind == PermissionRejectOnce && optByID[current].Kind != PermissionRejectOnce {
			decToOpt[dec] = o.OptionID
		}
		opts = append(opts, domain.ApprovalOption{
			Decision: dec,
			Label:    cmp.Or(strings.TrimSpace(o.Name), o.OptionID),
		})
	}
	if !hasDecline {
		opts = append(opts, domain.ApprovalOption{Decision: domain.ApprovalDecline, Label: "Decline"})
	}
	return opts, decToOpt, optByID
}

func optionDecision(option PermissionOption) domain.ApprovalDecision {
	switch option.Kind {
	case PermissionAllowOnce:
		return domain.ApprovalAccept
	case PermissionAllowAlways:
		return domain.ApprovalAcceptAlways
	case PermissionRejectOnce, PermissionRejectAlways:
		return domain.ApprovalDecline
	default:
		return domain.ApprovalDecision("option:" + option.OptionID)
	}
}

func mapApprovalInputToACPResponse(pending *pendingPermission, input provider.RespondToRequestInput) RequestPermissionResponse {
	if input.Decision == nil {
		return CancelledPermissionResponse()
	}
	dec := *input.Decision
	if nativeID, ok := pending.decisionToOptID[dec]; ok {
		return SelectedPermissionResponse(nativeID)
	}
	if dec == domain.ApprovalAcceptForSession {
		if nativeID, ok := pending.decisionToOptID[domain.ApprovalAccept]; ok {
			return SelectedPermissionResponse(nativeID)
		}
	}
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
	nodeID := ts.scope.RootNodeID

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
	case "completed":
		status, completedAt = domain.TurnItemStatusCompleted, &now
	case "failed":
		status, completedAt = domain.TurnItemStatusFailed, &now
	case "cancelled":
		status, completedAt = domain.TurnItemStatusCancelled, &now
	}

	var fileChanges []domain.FileChangeDetail
	var fileName string
	for _, loc := range st.Locations {
		if fileName == "" {
			fileName = loc.Path
		}
		if itemType == domain.TurnItemFileChange {
			fileChanges = append(fileChanges, domain.FileChangeDetail{Operation: cmp.Or(st.Kind, "modify"), Path: loc.Path})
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

	item := ts.scope.TurnItem(tracked.itemID, itemType, &nodeID, tracked.ordinal, status, now)
	item.NativeItemRef = ts.scope.StrongRef(st.ToolCallID)
	item.Title = st.Title
	item.ToolName = cmp.Or(st.Name, st.Kind)
	item.Command = st.Command
	item.Input = st.RawInput
	item.Output = st.Output
	item.FileName = fileName
	item.FileChanges = fileChanges
	item.Edits = edits
	item.CompletedAt = completedAt
	return item
}

func buildPlanEvents(upd *SessionUpdateEnvelope, planID domain.PlanID, itemID domain.TurnItemID, ordinal int, ts *turnState, now time.Time) (*domain.PlanArtifact, *domain.TurnItem) {
	runID := ts.scope.RunID
	nodeID := ts.scope.RootNodeID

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
			ThreadID: ts.scope.ThreadID,
			RunID:    &runID,
			NodeID:   nodeID,
			Kind:     domain.PlanKindProposedPlan,
			Status:   domain.PlanStatusActive,
			Markdown: markdown,
		}
		item := ts.scope.TurnItem(itemID, domain.TurnItemProposedPlan, &nodeID, ordinal, domain.TurnItemStatusCompleted, now)
		item.PlanID = &planID
		item.Markdown = markdown
		return artifact, &item
	}

	steps := make([]domain.PlanStep, 0, len(entries))
	allCompleted := len(entries) > 0
	for i, e := range entries {
		st := "pending"
		switch strings.ToLower(strings.TrimSpace(e.Status)) {
		case "in_progress", "inprogress", "running":
			st, allCompleted = "running", false
		case "completed", "done":
			st = "completed"
		default:
			allCompleted = false
		}
		steps = append(steps, domain.PlanStep{
			ID:     fmt.Sprintf("step_%d", i+1),
			Text:   cmp.Or(strings.TrimSpace(e.Content), fmt.Sprintf("Step %d", i+1)),
			Status: st,
		})
	}

	planStatus, itemStatus := domain.PlanStatusActive, domain.TurnItemStatusRunning
	if allCompleted {
		planStatus, itemStatus = domain.PlanStatusCompleted, domain.TurnItemStatusCompleted
	}

	artifact := &domain.PlanArtifact{
		ID:       planID,
		ThreadID: ts.scope.ThreadID,
		RunID:    &runID,
		NodeID:   nodeID,
		Kind:     domain.PlanKindTodoList,
		Status:   planStatus,
		Steps:    steps,
	}
	item := ts.scope.TurnItem(itemID, domain.TurnItemTodoList, &nodeID, ordinal, itemStatus, now)
	item.PlanID = &planID
	item.Steps = steps
	return artifact, &item
}

func classifyResumeError(driver domain.ProviderDriverKind, err error) error {
	failure := classifyACPError(driver, err, true)
	var rpcErr *RPCError
	if errors.As(err, &rpcErr) && failure.Class == domain.FailureClassProviderError {
		failure.Err = fmt.Errorf("%w: %w", provider.ErrNativeThreadUnavailable, err)
	}
	return failure
}

func classifyACPError(driver domain.ProviderDriverKind, err error, beforePrompt bool) *provider.AdapterError {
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
