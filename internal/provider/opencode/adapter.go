package opencode

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

const DriverKind = domain.DriverOpenCode

const (
	declinedPermissionMessage = "The user declined this request."
	defaultDisplayName        = "OpenCode"
	promptIDPrefix            = "msg_t3_turn_"
	steeringIDPrefix          = "msg_t3_steer_"
)

var (
	_ provider.ProviderAdapter   = (*Adapter)(nil)
	_ provider.ModelDiscoverer   = (*Adapter)(nil)
	_ provider.SessionHandle     = (*Session)(nil)
	_ provider.PermissionApplier = (*Session)(nil)
	_ provider.ModelApplier      = (*Session)(nil)
	_ provider.ThreadCompactor   = (*Session)(nil)
)

type Config struct {
	InstanceID     domain.ProviderInstanceID
	DisplayName    string
	Binary         string
	Args           []string
	Env            []string
	ServerURL      string
	ServerPassword string
	DefaultModel   string
	Models         []string
	HTTPClient     *http.Client
}

type Adapter struct {
	cfg Config

	mu           sync.Mutex
	probedV2     *ProbedVersion
	sharedV2     *ManagedServer
	sharedV2Refs int
}

func NewAdapter(cfg Config) *Adapter {
	if cfg.InstanceID == "" {
		cfg.InstanceID = domain.DefaultInstanceIDForDriver(DriverKind)
	}
	if strings.TrimSpace(cfg.DisplayName) == "" {
		cfg.DisplayName = defaultDisplayName
	}
	if strings.TrimSpace(cfg.Binary) == "" {
		cfg.Binary = "opencode"
	}
	return &Adapter{cfg: cfg}
}

func NewAdapterFromConfig(instanceID domain.ProviderInstanceID, pcfg config.ProviderInstanceConfig) *Adapter {
	bin := strings.TrimSpace(pcfg.BinaryPath)
	if bin == "" {
		bin = strings.TrimSpace(pcfg.Command)
	}
	if bin == "" {
		bin = "opencode"
	}
	args := make([]string, 0, len(pcfg.Args)+len(pcfg.ExtraArgs))
	args = append(args, pcfg.Args...)
	args = append(args, pcfg.ExtraArgs...)

	var serverURL, serverPassword string
	if pcfg.Options != nil {
		if v, ok := pcfg.Options["serverUrl"].(string); ok {
			serverURL = strings.TrimSpace(v)
		}
		if v, ok := pcfg.Options["server_url"].(string); ok && serverURL == "" {
			serverURL = strings.TrimSpace(v)
		}
		if v, ok := pcfg.Options["serverPassword"].(string); ok {
			serverPassword = v
		}
		if v, ok := pcfg.Options["server_password"].(string); ok && serverPassword == "" {
			serverPassword = v
		}
	}

	envKeys := make([]string, 0, len(pcfg.Env))
	for k := range pcfg.Env {
		envKeys = append(envKeys, k)
	}
	sort.Strings(envKeys)
	env := make([]string, 0, len(envKeys))
	for _, k := range envKeys {
		env = append(env, k+"="+pcfg.Env[k])
	}

	return NewAdapter(Config{
		InstanceID:     instanceID,
		DisplayName:    pcfg.DisplayName,
		Binary:         bin,
		Args:           args,
		Env:            env,
		ServerURL:      serverURL,
		ServerPassword: serverPassword,
		DefaultModel:   pcfg.DefaultModel,
		Models:         append([]string(nil), pcfg.Models...),
	})
}

func (a *Adapter) InstanceID() domain.ProviderInstanceID { return a.cfg.InstanceID }
func (a *Adapter) Driver() domain.ProviderDriverKind     { return DriverKind }
func (a *Adapter) DisplayName() string                   { return a.cfg.DisplayName }

func (a *Adapter) Capabilities() domain.ProviderCapabilities {
	return OpenCode2Capabilities()
}

func OpenCode2Capabilities() domain.ProviderCapabilities {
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
			ActiveSteeringAcceptsAttachments:   true,
			SupportsSteeringByInterruptRestart: true,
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
			SupportsMCPTools:             false,
			SupportsDynamicToolCallbacks: false,
			SupportsBackgroundWait:       true,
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
			EmitsPlanUpdated:            false,
			EmitsTodoList:               true,
			EmitsProposedPlan:           false,
			PlanDeltasHaveItemIDs:       false,
			SupportsStructuredQuestions: true,
		},
		Subagents: domain.SubagentCapabilities{
			SupportsSubagents:        true,
			ExposesSubagentThreadIDs: true,
			EmitsSubagentLifecycle:   true,
			CanWaitForSubagents:      true,
			CanCloseSubagents:        false,
			CanForkSubagentThread:    false,
		},
		Context: domain.ContextCapabilities{
			AcceptsSystemContext:        false,
			AcceptsDeveloperContext:     true,
			AcceptsSyntheticUserContext: true,
			CanGenerateSummaries:        false,
			CanConsumeHandoffSummaries:  true,
			SupportsDeltaHandoff:        true,
			SupportsFullThreadHandoff:   true,
		},
		Checkpointing: domain.CheckpointCapabilities{
			AppCanCheckpointFilesystem:      true,
			ProviderCanReadConversationSnap: true,
			ProviderCanRollbackConversation: true,
			ProviderRollbackReturnsSnapshot: false,
			SupportsNestedCheckpointScopes:  true,
		},
		Identity: domain.IdentityCapabilities{
			NativeThreadIDs:  domain.NativeRefStrong,
			NativeTurnIDs:    domain.NativeRefWeak,
			NativeItemIDs:    domain.NativeRefStrong,
			NativeRequestIDs: domain.NativeRefStrong,
		},
		RuntimePolicy: domain.RuntimePolicyCapabilities{
			SupportedRuntimeModes: []domain.RuntimeMode{
				domain.RuntimeModeApprovalRequired,
				domain.RuntimeModeAuto,
				domain.RuntimeModeFullAccess,
			},
			SupportedInteractionModes: []domain.InteractionMode{
				domain.InteractionModeDefault,
				domain.InteractionModePlan,
			},
			Enforcement: domain.RuntimePolicyNative,
		},
	}
}

func (a *Adapter) probeRuntime(ctx context.Context) (ProbedVersion, error) {
	a.mu.Lock()
	if a.probedV2 != nil {
		p := *a.probedV2
		a.mu.Unlock()
		return p, nil
	}
	a.mu.Unlock()

	var (
		probed ProbedVersion
		err    error
	)
	if strings.TrimSpace(a.cfg.ServerURL) != "" {
		probed, err = ProbeServerURL(ctx, a.cfg.HTTPClient, a.cfg.ServerURL, a.cfg.ServerPassword)
	} else {
		probed, err = ProbeBinaryVersion(ctx, a.cfg.Binary, a.cfg.Env)
	}
	if err != nil {
		return ProbedVersion{}, err
	}
	if probed.Generation == GenerationV2 {
		a.mu.Lock()
		cp := probed
		a.probedV2 = &cp
		a.mu.Unlock()
	}
	return probed, nil
}

func (a *Adapter) Probe(ctx context.Context) provider.ProbeResult {
	res := provider.ProbeResult{
		InstanceID:   a.cfg.InstanceID,
		Driver:       DriverKind,
		DisplayName:  a.cfg.DisplayName,
		Capabilities: a.Capabilities(),
		DefaultModel: a.cfg.DefaultModel,
	}
	if len(a.cfg.Models) > 0 {
		res.Models = provider.MergeModelCatalog(nil, nil, a.cfg.Models)
	}
	if strings.TrimSpace(a.cfg.ServerURL) == "" {
		if path, err := exec.LookPath(a.cfg.Binary); err == nil {
			res.Installed = true
			res.ExecutablePath = path
		} else {
			res.Error = fmt.Sprintf("opencode binary %q not found on PATH", a.cfg.Binary)
			return res
		}
	} else {
		res.Installed = true
	}
	probed, err := a.probeRuntime(ctx)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.Version = probed.Version
	compat := ResolveCompat(probed)
	res.Compatibility = &compat
	switch compat.Status {
	case provider.CompatibilityBroken, provider.CompatibilityUnsupported:
		res.Available = false
		res.Error = fmt.Sprintf("OpenCode %s is not supported (%s)", probed.Version, compat.Message)
		return res
	case provider.CompatibilityGraceful:
		res.Available = true
		res.Detail = fmt.Sprintf("OpenCode %s (v1 compatibility mode; upgrade to %s recommended)", probed.Version, compat.RecommendedRange)
		return res
	default:
		res.Available = true
		res.Detail = fmt.Sprintf("OpenCode %s (%s)", probed.Version, probed.Generation)
		return res
	}
}

func (a *Adapter) DiscoverModels(ctx context.Context) (provider.ModelCatalog, error) {
	probed, err := a.probeRuntime(ctx)
	if err != nil {
		return provider.ModelCatalog{}, err
	}
	compat := ResolveCompat(probed)
	if compat.Status == provider.CompatibilityBroken || compat.Status == provider.CompatibilityUnsupported {
		return provider.ModelCatalog{}, fmt.Errorf("OpenCode %s is not supported", probed.Version)
	}

	srv, release, err := a.acquireServer(ctx, probed.Generation, "")
	if err != nil {
		return provider.ModelCatalog{}, err
	}
	defer release()

	client := NewHTTPClient(srv.URL, srv.Password, srv.Generation, a.cfg.HTTPClient)
	models, err := discoverModels(ctx, client)
	if err != nil {
		return provider.ModelCatalog{}, err
	}
	merged := provider.MergeModelCatalog(models, nil, a.cfg.Models)
	return provider.ModelCatalog{
		Models:       merged,
		DefaultModel: provider.ResolveDefaultModel(merged, a.cfg.DefaultModel),
		Source:       "live",
	}, nil
}

func discoverModels(ctx context.Context, client *HTTPClient) ([]provider.ModelInfo, error) {
	if client.Generation == GenerationV1 {
		raw, err := client.ListProviders(ctx, "")
		if err != nil {
			return nil, err
		}
		return normalizeCatalogModels(raw), nil
	}
	records, err := client.ListModelsV2(ctx)
	if err != nil {
		return nil, err
	}
	models := make([]provider.ModelInfo, 0, len(records))
	for _, rec := range records {
		if rec.ProviderID == "" || rec.ID == "" {
			continue
		}
		slug := rec.ProviderID + "/" + rec.ID
		models = append(models, provider.ModelInfo{ID: slug, DisplayName: cmp.Or(strings.TrimSpace(rec.Name), slug)})
	}
	return models, nil
}

func normalizeCatalogModels(raw ProviderCatalogResponse) []provider.ModelInfo {
	providers := raw.All
	if len(providers) == 0 {
		providers = raw.Providers
	}
	if len(providers) == 0 {
		providers = raw.Data
	}
	connected := make(map[string]struct{}, len(raw.Connected))
	for _, id := range raw.Connected {
		connected[id] = struct{}{}
	}
	var out []provider.ModelInfo
	for _, p := range providers {
		if len(connected) > 0 {
			if _, ok := connected[p.ID]; !ok {
				continue
			}
		}
		for mid, m := range p.Models {
			slug := mid
			if p.ID != "" && !strings.Contains(mid, "/") {
				slug = p.ID + "/" + mid
			}
			name := strings.TrimSpace(m.Name)
			if name == "" {
				name = slug
			}
			out = append(out, provider.ModelInfo{
				ID:          slug,
				DisplayName: name,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (a *Adapter) acquireServer(ctx context.Context, gen Generation, cwd string) (*ManagedServer, func(), error) {
	if strings.TrimSpace(a.cfg.ServerURL) != "" {
		probed, err := ProbeServerURL(ctx, a.cfg.HTTPClient, a.cfg.ServerURL, a.cfg.ServerPassword)
		if err != nil {
			return nil, nil, err
		}
		srv := &ManagedServer{
			URL:        strings.TrimRight(a.cfg.ServerURL, "/"),
			Password:   a.cfg.ServerPassword,
			Generation: probed.Generation,
			Version:    probed.Version,
			External:   true,
		}
		return srv, func() {}, nil
	}

	if gen == GenerationV2 {
		a.mu.Lock()
		if a.sharedV2 != nil && a.sharedV2.IsAlive() {
			srv := a.sharedV2
			a.sharedV2Refs++
			a.mu.Unlock()
			return srv, a.releaseSharedV2, nil
		}
		a.mu.Unlock()

		srv, err := StartManagedServer(ctx, a.cfg.HTTPClient, a.cfg.Binary, cwd, a.cfg.Args, a.cfg.Env, GenerationV2, a.cfg.ServerPassword)
		if err != nil {
			return nil, nil, err
		}
		a.mu.Lock()
		if a.sharedV2 != nil && a.sharedV2.IsAlive() {
			existing := a.sharedV2
			a.sharedV2Refs++
			a.mu.Unlock()
			_ = srv.Stop()
			return existing, a.releaseSharedV2, nil
		}
		a.sharedV2 = srv
		a.sharedV2Refs = 1
		a.mu.Unlock()
		return srv, a.releaseSharedV2, nil
	}

	srv, err := StartManagedServer(ctx, a.cfg.HTTPClient, a.cfg.Binary, cwd, a.cfg.Args, a.cfg.Env, GenerationV1, a.cfg.ServerPassword)
	if err != nil {
		return nil, nil, err
	}
	return srv, func() { _ = srv.Stop() }, nil
}

func (a *Adapter) releaseSharedV2() {
	a.mu.Lock()
	if a.sharedV2Refs > 0 {
		a.sharedV2Refs--
	}
	if a.sharedV2Refs > 0 || a.sharedV2 == nil {
		a.mu.Unlock()
		return
	}
	srv := a.sharedV2
	a.sharedV2 = nil
	a.mu.Unlock()
	_ = srv.Stop()
}

func (a *Adapter) OpenSession(ctx context.Context, input provider.OpenSessionInput) (provider.SessionHandle, error) {
	probed, err := a.probeRuntime(ctx)
	if err != nil {
		return nil, err
	}
	compat := ResolveCompat(probed)
	if compat.Status == provider.CompatibilityBroken || compat.Status == provider.CompatibilityUnsupported {
		return nil, fmt.Errorf("OpenCode %s is not supported (%s)", probed.Version, compat.Message)
	}

	srv, release, err := a.acquireServer(ctx, probed.Generation, input.RuntimePolicy.Cwd)
	if err != nil {
		return nil, err
	}

	sessionCtx, cancel := context.WithCancel(context.Background())
	client := NewHTTPClient(srv.URL, srv.Password, srv.Generation, a.cfg.HTTPClient)

	sseCh, sseErrCh, err := client.SubscribeEvents(sessionCtx, input.RuntimePolicy.Cwd)
	if err != nil {
		cancel()
		release()
		return nil, fmt.Errorf("subscribe opencode events: %w", err)
	}

	now := time.Now().UTC()
	sessionID := input.ProviderSessionID
	if sessionID == "" {
		sessionID = domain.NewProviderSessionID()
	}

	s := &Session{
		adapter:         a,
		sessionID:       sessionID,
		server:          srv,
		releaseServer:   release,
		client:          client,
		policy:          input.RuntimePolicy,
		model:           input.ModelSelection,
		createdAt:       now,
		updatedAt:       now,
		status:          domain.ProviderSessionReady,
		events:          make(chan provider.ProviderEvent, 256),
		ctx:             sessionCtx,
		cancel:          cancel,
		threadsByNative: make(map[string]*threadState),
		threadsByApp:    make(map[domain.ThreadID]*threadState),
		pendingRequests: make(map[domain.RuntimeRequestID]pendingReq),
		registeredMCPs:  make(map[string]struct{}),
		streamDone:      make(chan struct{}),
	}

	go s.pumpSSE(sseCh, sseErrCh)
	return s, nil
}

type threadState struct {
	appThreadID      domain.ThreadID
	providerThreadID domain.ProviderThreadID
	nativeID         string
	cwd              string
	mcpName          string
	activeRun        *activeTurnState
}

type activeTurnState struct {
	runID     domain.RunID
	turnID    domain.ProviderTurnID
	messageID domain.MessageID
	assistant strings.Builder
	reasoning strings.Builder
	emitted   bool
}

type pendingReq struct {
	kind           domain.RequestKind
	nativeThreadID string
	nativeReqID    string
	appThreadID    domain.ThreadID
	isForm         bool
	questions      []domain.UserInputQuestion
}

type Session struct {
	adapter       *Adapter
	sessionID     domain.ProviderSessionID
	server        *ManagedServer
	releaseServer func()
	client        *HTTPClient

	mu              sync.Mutex
	closed          bool
	status          domain.ProviderSessionStatus
	lastError       string
	createdAt       time.Time
	updatedAt       time.Time
	policy          provider.RuntimePolicy
	model           domain.ModelSelection
	threadsByNative map[string]*threadState
	threadsByApp    map[domain.ThreadID]*threadState
	pendingRequests map[domain.RuntimeRequestID]pendingReq
	registeredMCPs  map[string]struct{}

	events     chan provider.ProviderEvent
	ctx        context.Context
	cancel     context.CancelFunc
	streamDone chan struct{}
}

func (s *Session) SessionID() domain.ProviderSessionID   { return s.sessionID }
func (s *Session) InstanceID() domain.ProviderInstanceID { return s.adapter.cfg.InstanceID }
func (s *Session) Driver() domain.ProviderDriverKind     { return DriverKind }
func (s *Session) Events() <-chan provider.ProviderEvent { return s.events }

func (s *Session) ProviderSession() domain.ProviderSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return domain.ProviderSession{
		ID:                 s.sessionID,
		Driver:             DriverKind,
		ProviderInstanceID: s.adapter.cfg.InstanceID,
		Status:             s.status,
		Cwd:                s.policy.Cwd,
		Model:              s.model.Model,
		Capabilities:       s.adapter.Capabilities(),
		CreatedAt:          s.createdAt,
		UpdatedAt:          s.updatedAt,
		LastError:          s.lastError,
	}
}

func (s *Session) emit(ev provider.ProviderEvent) {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	ev.Driver = DriverKind
	ev.ProviderSessionID = s.sessionID
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	select {
	case s.events <- ev:
	case <-s.ctx.Done():
	}
}

func (s *Session) Close(_ context.Context) error {
	s.cancel()
	<-s.streamDone
	return nil
}

func (s *Session) closeResources() {
	s.cancel()
	s.mu.Lock()
	s.closed = true
	if s.status != domain.ProviderSessionError {
		s.status = domain.ProviderSessionStopped
	}
	s.updatedAt = time.Now().UTC()
	mcps := make([]string, 0, len(s.registeredMCPs))
	for name := range s.registeredMCPs {
		mcps = append(mcps, name)
	}
	close(s.events)
	s.mu.Unlock()

	cleanupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, name := range mcps {
		_ = s.client.RemoveMCP(cleanupCtx, name)
	}
	s.releaseServer()
}

func nativeIDOf(pt domain.ProviderThread) string {
	if pt.NativeThreadRef != nil && strings.TrimSpace(pt.NativeThreadRef.NativeID) != "" {
		return strings.TrimSpace(pt.NativeThreadRef.NativeID)
	}
	return ""
}

func cwdOf(pt domain.ProviderThread, fallback string) string {
	if pt.Metadata != nil {
		if v, ok := pt.Metadata["cwd"].(string); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return fallback
}

func parseModelSlug(slug string, generation Generation) map[string]string {
	slug = strings.TrimSpace(slug)
	if slug == "" {
		return nil
	}
	idKey := "modelID"
	if generation == GenerationV2 {
		idKey = "id"
	}
	if p, m, ok := strings.Cut(slug, "/"); ok && p != "" && m != "" {
		return map[string]string{"providerID": p, idKey: m}
	}
	return map[string]string{idKey: slug}
}

func buildPermissionsV1(policy provider.RuntimePolicy) []map[string]string {
	if policy.RuntimeMode == domain.RuntimeModeFullAccess && policy.InteractionMode != domain.InteractionModePlan {
		return []map[string]string{
			{"permission": "*", "pattern": "*", "action": "allow"},
			{"permission": "external_directory", "pattern": "*", "action": "allow"},
		}
	}
	rules := []map[string]string{
		{"permission": "*", "pattern": "*", "action": "deny"},
		{"permission": "question", "pattern": "*", "action": "allow"},
		{"permission": "read", "pattern": "*", "action": "allow"},
		{"permission": "glob", "pattern": "*", "action": "allow"},
		{"permission": "grep", "pattern": "*", "action": "allow"},
		{"permission": "lsp", "pattern": "*", "action": "allow"},
		{"permission": "todowrite", "pattern": "*", "action": "allow"},
	}
	if policy.InteractionMode == domain.InteractionModePlan {
		rules = append(rules, map[string]string{"permission": "edit", "pattern": "*", "action": "deny"})
		return rules
	}
	editAction := "ask"
	if policy.RuntimeMode == domain.RuntimeModeAuto {
		editAction = "allow"
	}
	rules = append(rules,
		map[string]string{"permission": "bash", "pattern": "*", "action": "ask"},
		map[string]string{"permission": "edit", "pattern": "*", "action": editAction},
		map[string]string{"permission": "external_directory", "pattern": "*", "action": "ask"},
	)
	return rules
}

func buildPermissionsV2(policy provider.RuntimePolicy, allowedMCP string) []map[string]string {
	var rules []map[string]string
	if policy.RuntimeMode == domain.RuntimeModeFullAccess && policy.InteractionMode != domain.InteractionModePlan {
		rules = append(rules, map[string]string{"action": "*", "resource": "*", "effect": "allow"})
	} else {
		editEffect := "ask"
		if policy.RuntimeMode == domain.RuntimeModeAuto {
			editEffect = "allow"
		}
		rules = append(rules,
			map[string]string{"action": "shell", "resource": "*", "effect": "ask"},
			map[string]string{"action": "edit", "resource": "*", "effect": editEffect},
			map[string]string{"action": "external_directory", "resource": "*", "effect": "ask"},
		)
		if policy.InteractionMode == domain.InteractionModePlan {
			rules = append(rules, map[string]string{"action": "edit", "resource": "*", "effect": "deny"})
		}
	}
	rules = append(rules,
		map[string]string{"action": "mcp", "resource": "t3-code-*", "effect": "deny"},
		map[string]string{"action": "mcp", "resource": "t3u-*", "effect": "deny"},
	)
	if allowedMCP != "" {
		rules = append(rules, map[string]string{"action": "mcp", "resource": allowedMCP, "effect": "allow"})
	}
	return rules
}

func (s *Session) registerThreadMCP(ctx context.Context, threadID domain.ThreadID, cwd string, tools *provider.ToolServer) string {
	if tools == nil || strings.TrimSpace(tools.URL) == "" || s.server.External {
		return ""
	}
	name := "t3-code"
	if s.server.Generation == GenerationV2 {
		name = ThreadMCPServerName(string(threadID))
	}
	if err := s.client.RegisterRemoteMCP(ctx, cwd, name, tools.URL, tools.Token); err == nil {
		s.mu.Lock()
		s.registeredMCPs[name] = struct{}{}
		s.mu.Unlock()
	}
	return name
}

func (s *Session) EnsureThread(ctx context.Context, input provider.EnsureThreadInput) (domain.ProviderThread, error) {
	cwd := input.RuntimePolicy.Cwd
	if cwd == "" {
		cwd = s.policy.Cwd
	}
	mcpName := s.registerThreadMCP(ctx, input.ThreadID, cwd, input.Tools)

	var perms any
	if s.server.Generation == GenerationV1 {
		perms = buildPermissionsV1(input.RuntimePolicy)
	} else {
		perms = buildPermissionsV2(input.RuntimePolicy, mcpName)
	}
	rec, err := s.client.CreateSession(ctx, cwd, parseModelSlug(input.ModelSelection.Model, s.server.Generation), perms)
	if err != nil {
		return domain.ProviderThread{}, err
	}

	ptID := domain.NewProviderThreadID()
	ts := &threadState{
		appThreadID:      input.ThreadID,
		providerThreadID: ptID,
		nativeID:         rec.ID,
		cwd:              cwd,
		mcpName:          mcpName,
	}
	s.mu.Lock()
	s.threadsByNative[rec.ID] = ts
	s.threadsByApp[input.ThreadID] = ts
	s.policy = input.RuntimePolicy
	s.model = input.ModelSelection
	s.mu.Unlock()

	now := time.Now().UTC()
	appThreadID := input.ThreadID
	sessID := s.sessionID
	return domain.ProviderThread{
		ID:                 ptID,
		Driver:             DriverKind,
		ProviderInstanceID: s.adapter.cfg.InstanceID,
		ProviderSessionID:  &sessID,
		AppThreadID:        &appThreadID,
		NativeThreadRef: &domain.ProviderRef{
			Driver:   DriverKind,
			NativeID: rec.ID,
			Strength: domain.NativeRefStrong,
		},
		Status:    domain.ProviderThreadIdle,
		Metadata:  map[string]any{"cwd": cwd},
		CreatedAt: now,
		UpdatedAt: now,
	}, nil
}

func (s *Session) ResumeThread(ctx context.Context, input provider.ResumeThreadInput) (domain.ProviderThread, error) {
	nativeID := nativeIDOf(input.ProviderThread)
	if nativeID == "" {
		return domain.ProviderThread{}, provider.ErrNativeThreadUnavailable
	}
	policy := s.policy
	if input.RuntimePolicy != nil {
		policy = *input.RuntimePolicy
	}
	cwd := policy.Cwd
	if cwd == "" {
		cwd = cwdOf(input.ProviderThread, s.policy.Cwd)
	}

	rec, err := s.client.GetSession(ctx, nativeID, cwd)
	if err != nil {
		return domain.ProviderThread{}, fmt.Errorf("%w: %v", provider.ErrNativeThreadUnavailable, err)
	}
	if cwd != "" && rec.Directory != "" && rec.Directory != cwd {
		_ = s.client.MoveSession(ctx, nativeID, cwd)
	}

	appThreadID := input.ThreadID
	if appThreadID == "" && input.ProviderThread.AppThreadID != nil {
		appThreadID = *input.ProviderThread.AppThreadID
	}
	mcpName := s.registerThreadMCP(ctx, appThreadID, cwd, input.Tools)

	var perms any
	if s.server.Generation == GenerationV1 {
		perms = buildPermissionsV1(policy)
	} else {
		perms = buildPermissionsV2(policy, mcpName)
	}
	if err := s.client.UpdateSessionPermissions(ctx, nativeID, cwd, perms); err != nil {
		return domain.ProviderThread{}, fmt.Errorf("update OpenCode session permissions: %w", err)
	}

	ptID := input.ProviderThread.ID
	if ptID == "" {
		ptID = domain.NewProviderThreadID()
	}
	ts := &threadState{
		appThreadID:      appThreadID,
		providerThreadID: ptID,
		nativeID:         nativeID,
		cwd:              cwd,
		mcpName:          mcpName,
	}
	s.mu.Lock()
	s.threadsByNative[nativeID] = ts
	s.threadsByApp[appThreadID] = ts
	s.policy = policy
	if input.ModelSelection != nil {
		s.model = *input.ModelSelection
	}
	s.mu.Unlock()

	pt := input.ProviderThread
	pt.ID = ptID
	sessID := s.sessionID
	pt.ProviderSessionID = &sessID
	pt.Status = domain.ProviderThreadIdle
	if pt.Metadata == nil {
		pt.Metadata = map[string]any{}
	}
	pt.Metadata["cwd"] = cwd
	pt.UpdatedAt = time.Now().UTC()
	return pt, nil
}

func (s *Session) ApplyRuntimePolicy(ctx context.Context, policy provider.RuntimePolicy) error {
	s.mu.Lock()
	s.policy = policy
	threads := make([]*threadState, 0, len(s.threadsByNative))
	for _, ts := range s.threadsByNative {
		threads = append(threads, ts)
	}
	s.mu.Unlock()

	for _, ts := range threads {
		var perms any
		if s.server.Generation == GenerationV1 {
			perms = buildPermissionsV1(policy)
		} else {
			perms = buildPermissionsV2(policy, ts.mcpName)
		}
		if err := s.client.UpdateSessionPermissions(ctx, ts.nativeID, ts.cwd, perms); err != nil {
			return err
		}
	}
	return nil
}

func (s *Session) ApplyModelSelection(ctx context.Context, selection domain.ModelSelection) error {
	s.mu.Lock()
	s.model = selection
	threads := make([]*threadState, 0, len(s.threadsByNative))
	for _, ts := range s.threadsByNative {
		threads = append(threads, ts)
	}
	s.mu.Unlock()

	if s.server.Generation != GenerationV2 {
		return nil
	}
	modelObj := parseModelSlug(selection.Model, GenerationV2)
	if len(modelObj) == 0 {
		return nil
	}
	for _, ts := range threads {
		if err := s.client.SwitchModelV2(ctx, ts.nativeID, modelObj); err != nil {
			return err
		}
	}
	return nil
}

func (s *Session) CompactThread(ctx context.Context, providerThread domain.ProviderThread) error {
	nativeID := nativeIDOf(providerThread)
	if nativeID == "" {
		return provider.ErrNativeThreadUnavailable
	}
	return s.client.CompactSession(ctx, nativeID, cwdOf(providerThread, s.policy.Cwd), fmt.Sprintf("msg_t3_compact_%s:%d", nativeID, time.Now().UnixNano()))
}

func buildPrompt(msg provider.TurnMessage, notes []provider.AppContextNote) (string, []map[string]any) {
	images, attachmentNotes := provider.SplitAttachments(msg.Attachments, provider.IsImageAttachment)
	var parts []string
	for _, n := range notes {
		if strings.TrimSpace(n.Text) != "" {
			parts = append(parts, n.Text)
		}
	}
	parts = append(parts, attachmentNotes...)
	if msg.Text != "" {
		parts = append(parts, msg.Text)
	}
	return strings.Join(parts, "\n\n"), buildImageFiles(images)
}

func buildImageFiles(attachments []domain.ChatAttachment) []map[string]any {
	var files []map[string]any
	for _, att := range attachments {
		data, err := provider.ReadAttachment(att)
		if err != nil {
			continue
		}
		mime := att.MimeType
		if mime == "" {
			mime = "image/png"
		}
		files = append(files, map[string]any{
			"type":     "file",
			"mime":     mime,
			"filename": att.Name,
			"url":      "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data),
		})
	}
	return files
}

func (s *Session) StartTurn(ctx context.Context, input provider.StartTurnInput) error {
	nativeID := nativeIDOf(input.ProviderThread)
	if nativeID == "" {
		return provider.ErrNativeThreadUnavailable
	}
	compact := strings.TrimSpace(input.Message.Text) == "/compact"
	if s.ctx.Err() != nil {
		return provider.ErrSessionStopped
	}
	if s.server.Generation == GenerationV2 && !compact {
		agent := "build"
		if input.RuntimePolicy.InteractionMode == domain.InteractionModePlan {
			agent = "plan"
		}
		if err := s.client.SwitchAgentV2(ctx, nativeID, agent); err != nil {
			return err
		}
		if model := parseModelSlug(input.ModelSelection.Model, GenerationV2); model != nil {
			if err := s.client.SwitchModelV2(ctx, nativeID, model); err != nil {
				return fmt.Errorf("select OpenCode model: %w", err)
			}
		}
		var notes []string
		for _, note := range input.AppContext {
			if strings.TrimSpace(note.Text) != "" {
				notes = append(notes, note.Text)
			}
		}
		if len(notes) > 0 {
			if err := s.client.PutSessionInstructions(ctx, nativeID, strings.Join(notes, "\n\n")); err != nil {
				return fmt.Errorf("apply OpenCode session instructions: %w", err)
			}
		}
	}

	turnID := domain.NewProviderTurnID()
	msgID := domain.NewMessageID()
	now := time.Now().UTC()
	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		return provider.ErrSessionStopped
	}
	cwd := input.RuntimePolicy.Cwd
	if cwd == "" {
		cwd = cwdOf(input.ProviderThread, s.policy.Cwd)
	}
	ts, ok := s.threadsByNative[nativeID]
	if !ok {
		ts = &threadState{
			appThreadID:      input.ThreadID,
			providerThreadID: input.ProviderThread.ID,
			nativeID:         nativeID,
			cwd:              cwd,
		}
		s.threadsByNative[nativeID] = ts
		s.threadsByApp[input.ThreadID] = ts
	}
	ts.activeRun = &activeTurnState{
		runID:     input.RunID,
		turnID:    turnID,
		messageID: msgID,
	}
	s.status = domain.ProviderSessionRunning
	s.updatedAt = now
	s.mu.Unlock()

	runID := input.RunID
	ptID := ts.providerThreadID
	attemptID := input.AttemptID
	turn := domain.ProviderTurn{
		ID:               turnID,
		ProviderThreadID: ptID,
		NodeID:           input.RootNodeID,
		RunAttemptID:     &attemptID,
		NativeThreadRef:  input.ProviderThread.NativeThreadRef,
		Ordinal:          input.ProviderTurnOrdinal,
		Status:           domain.ProviderTurnRunning,
		StartedAt:        &now,
		Model:            input.ModelSelection.Model,
	}
	s.emit(provider.ProviderEvent{
		Type:             provider.EventTurnStarted,
		ThreadID:         input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &turnID,
		ProviderTurn:     &turn,
	})

	promptID := turnPromptID(nativeID, attemptID)
	if compact {
		return s.client.CompactSession(ctx, nativeID, cwd, promptID)
	}

	if s.server.Generation == GenerationV1 {
		text, files := buildPrompt(input.Message, input.AppContext)
		parts := []map[string]any{{"type": "text", "text": text}}
		parts = append(parts, files...)
		payload := map[string]any{"parts": parts}
		if m := parseModelSlug(input.ModelSelection.Model, GenerationV1); m != nil {
			payload["model"] = m
		}
		if input.RuntimePolicy.InteractionMode == domain.InteractionModePlan {
			payload["agent"] = "plan"
		}
		return s.client.PromptV1(ctx, nativeID, cwd, payload)
	}

	text, files := buildPrompt(input.Message, nil)
	payload := map[string]any{
		"id":   promptID,
		"text": text,
	}
	if len(files) > 0 {
		payload["files"] = files
	}
	return s.client.PromptV2(ctx, nativeID, payload)
}

func turnPromptID(nativeID string, attemptID domain.RunAttemptID) string {
	return promptIDPrefix + nativeID + ":" + string(attemptID)
}

func (s *Session) SteerTurn(ctx context.Context, input provider.SteerTurnInput) error {
	nativeID := nativeIDOf(input.ProviderThread)
	if nativeID == "" {
		return provider.ErrNativeThreadUnavailable
	}
	text, files := buildPrompt(input.Message, input.AppContext)

	if s.server.Generation == GenerationV1 {
		parts := []map[string]any{{"type": "text", "text": text}}
		parts = append(parts, files...)
		payload := map[string]any{"parts": parts}
		return s.client.PromptV1(ctx, nativeID, cwdOf(input.ProviderThread, s.policy.Cwd), payload)
	}

	inboxID := steeringIDPrefix + nativeID + ":" + string(input.Message.MessageID)
	payload := map[string]any{
		"id":       inboxID,
		"text":     text,
		"delivery": "steer",
	}
	if len(files) > 0 {
		payload["files"] = files
	}
	return s.client.PromptV2(ctx, nativeID, payload)
}

func (s *Session) InterruptTurn(ctx context.Context, input provider.InterruptTurnInput) error {
	nativeID := nativeIDOf(input.ProviderThread)
	if nativeID == "" {
		return provider.ErrNativeThreadUnavailable
	}
	return s.client.InterruptSession(ctx, nativeID, cwdOf(input.ProviderThread, s.policy.Cwd))
}

func stringifyAnswer(v any) string {
	switch tv := v.(type) {
	case string:
		return tv
	case []string:
		return strings.Join(tv, ", ")
	default:
		return fmt.Sprint(v)
	}
}

func (s *Session) RespondToRuntimeRequest(ctx context.Context, input provider.RespondToRequestInput) error {
	s.mu.Lock()
	req, ok := s.pendingRequests[input.RequestID]
	if ok {
		delete(s.pendingRequests, input.RequestID)
	}
	s.mu.Unlock()
	if !ok {
		return fmt.Errorf("unknown runtime request %s", input.RequestID)
	}

	if req.kind == domain.RequestKindUserInput {
		if s.server.Generation == GenerationV1 {
			if len(input.Answers) == 0 {
				return s.client.RejectQuestionV1(ctx, req.nativeReqID, s.policy.Cwd)
			}
			answers := make([][]string, 0, len(req.questions))
			for _, q := range req.questions {
				if ans, exists := input.Answers[q.ID]; exists {
					answers = append(answers, []string{stringifyAnswer(ans)})
				} else {
					answers = append(answers, []string{})
				}
			}
			if len(answers) == 0 {
				for _, v := range input.Answers {
					answers = append(answers, []string{stringifyAnswer(v)})
				}
			}
			return s.client.ReplyQuestionV1(ctx, req.nativeReqID, s.policy.Cwd, answers)
		}
		if len(input.Answers) == 0 {
			return s.client.CancelFormV2(ctx, req.nativeThreadID, req.nativeReqID, input.Feedback)
		}
		answerMap := make(map[string]any, len(input.Answers))
		for k, v := range input.Answers {
			answerMap[k] = v
		}
		return s.client.ReplyFormV2(ctx, req.nativeThreadID, req.nativeReqID, answerMap)
	}

	decision := domain.ApprovalDecline
	if input.Decision != nil {
		decision = *input.Decision
	}

	if s.server.Generation == GenerationV1 {
		switch decision {
		case domain.ApprovalAccept:
			return s.client.ReplyPermissionV1(ctx, req.nativeReqID, s.policy.Cwd, "once", "")
		case domain.ApprovalAcceptForSession, domain.ApprovalAcceptAlways:
			return s.client.ReplyPermissionV1(ctx, req.nativeReqID, s.policy.Cwd, "always", "")
		default:
			msg := strings.TrimSpace(input.Feedback)
			if msg == "" {
				msg = declinedPermissionMessage
			}
			return s.client.ReplyPermissionV1(ctx, req.nativeReqID, s.policy.Cwd, "reject", msg)
		}
	}

	switch decision {
	case domain.ApprovalAccept, domain.ApprovalAcceptForSession, domain.ApprovalAcceptAlways:
		return s.client.ReplyPermissionV2(ctx, req.nativeThreadID, req.nativeReqID, "once", "")
	default:
		msg := strings.TrimSpace(input.Feedback)
		if msg == "" {
			msg = declinedPermissionMessage
		}
		_ = s.client.SendSyntheticV2(ctx, req.nativeThreadID, "Permission request declined: "+msg)
		return s.client.ReplyPermissionV2(ctx, req.nativeThreadID, req.nativeReqID, "reject", msg)
	}
}

func (s *Session) RollbackThread(ctx context.Context, input provider.RollbackThreadInput) (provider.ThreadSnapshot, error) {
	nativeID := nativeIDOf(input.ProviderThread)
	if nativeID == "" {
		return provider.ThreadSnapshot{}, provider.ErrNativeThreadUnavailable
	}
	cwd := cwdOf(input.ProviderThread, s.policy.Cwd)
	msgs, err := s.client.ListMessages(ctx, nativeID, cwd)
	if err != nil {
		return provider.ThreadSnapshot{}, err
	}

	boundaryID, err := rollbackBoundary(s.server.Generation, nativeID, msgs, input)
	if err != nil {
		return provider.ThreadSnapshot{}, err
	}
	if boundaryID == "" {
		return s.ReadThreadSnapshot(ctx, input.ProviderThread)
	}

	pt := input.ProviderThread
	if s.server.Generation == GenerationV1 {
		forked, err := s.client.ForkSession(ctx, nativeID, cwd, boundaryID)
		if err != nil {
			return provider.ThreadSnapshot{}, err
		}
		pt.NativeThreadRef = &domain.ProviderRef{
			Driver:   DriverKind,
			NativeID: forked.ID,
			Strength: domain.NativeRefStrong,
		}
		pt.UpdatedAt = time.Now().UTC()
		s.mu.Lock()
		if ts, ok := s.threadsByNative[nativeID]; ok {
			delete(s.threadsByNative, nativeID)
			ts.nativeID = forked.ID
			s.threadsByNative[forked.ID] = ts
		}
		s.mu.Unlock()
		return s.ReadThreadSnapshot(ctx, pt)
	}

	if err := s.client.RevertV2(ctx, nativeID, boundaryID); err != nil {
		return provider.ThreadSnapshot{}, err
	}
	pt.UpdatedAt = time.Now().UTC()
	return s.ReadThreadSnapshot(ctx, pt)
}

func rollbackBoundary(generation Generation, nativeID string, messages []StoredMessage, input provider.RollbackThreadInput) (string, error) {
	var promptIDs []string
	for _, message := range messages {
		id := message.MessageID()
		if id == "" || strings.HasPrefix(id, steeringIDPrefix) {
			continue
		}
		if message.MessageRole() == "user" || strings.HasPrefix(id, promptIDPrefix) {
			promptIDs = append(promptIDs, id)
		}
	}
	if input.Target.Type == "thread_start" {
		if len(promptIDs) == 0 {
			return "", nil
		}
		return promptIDs[0], nil
	}
	target := input.Target.ProviderTurn
	if input.Target.Type != "provider_turn" || target == nil || target.ProviderThreadID != input.ProviderThread.ID {
		return "", provider.ErrRollbackUnsupported
	}
	index := -1
	if generation == GenerationV2 && target.RunAttemptID != nil {
		index = slices.Index(promptIDs, turnPromptID(nativeID, *target.RunAttemptID))
	}
	if generation == GenerationV1 && len(promptIDs) == len(input.ProviderThreadTurns) {
		if slices.ContainsFunc(input.ProviderThreadTurns, func(turn domain.ProviderTurn) bool {
			return turn.Status != domain.ProviderTurnCompleted
		}) {
			return "", fmt.Errorf("OpenCode V1 history cannot be matched to completed turns: %w", provider.ErrRollbackUnsupported)
		}
		index = slices.IndexFunc(input.ProviderThreadTurns, func(turn domain.ProviderTurn) bool { return turn.ID == target.ID })
	}
	if index < 0 {
		return "", fmt.Errorf("OpenCode history does not identify the target turn: %w", provider.ErrRollbackUnsupported)
	}
	if index+1 == len(promptIDs) {
		return "", nil
	}
	return promptIDs[index+1], nil
}

func (s *Session) ForkThread(ctx context.Context, input provider.ForkThreadInput) (domain.ProviderThread, error) {
	nativeID := nativeIDOf(input.SourceProviderThread)
	if nativeID == "" {
		return domain.ProviderThread{}, provider.ErrNativeThreadUnavailable
	}
	before := ""
	if input.ProviderTurnID != nil {
		before = string(*input.ProviderTurnID)
	}
	srcCwd := cwdOf(input.SourceProviderThread, s.policy.Cwd)
	forked, err := s.client.ForkSession(ctx, nativeID, srcCwd, before)
	if err != nil {
		return domain.ProviderThread{}, err
	}
	targetCwd := srcCwd
	if input.RuntimePolicy != nil && input.RuntimePolicy.Cwd != "" {
		targetCwd = input.RuntimePolicy.Cwd
	}
	if targetCwd != "" && forked.Directory != "" && forked.Directory != targetCwd {
		_ = s.client.MoveSession(ctx, forked.ID, targetCwd)
	}
	now := time.Now().UTC()
	targetThreadID := input.TargetThreadID
	sessID := s.sessionID
	return domain.ProviderThread{
		ID:                 domain.NewProviderThreadID(),
		Driver:             DriverKind,
		ProviderInstanceID: s.adapter.cfg.InstanceID,
		ProviderSessionID:  &sessID,
		AppThreadID:        &targetThreadID,
		NativeThreadRef: &domain.ProviderRef{
			Driver:   DriverKind,
			NativeID: forked.ID,
			Strength: domain.NativeRefStrong,
		},
		Status:    domain.ProviderThreadIdle,
		Metadata:  map[string]any{"cwd": targetCwd},
		CreatedAt: now,
		UpdatedAt: now,
	}, nil
}

func (s *Session) ReadThreadSnapshot(ctx context.Context, providerThread domain.ProviderThread) (provider.ThreadSnapshot, error) {
	nativeID := nativeIDOf(providerThread)
	if nativeID == "" {
		return provider.ThreadSnapshot{}, provider.ErrNativeThreadUnavailable
	}
	msgs, err := s.client.ListMessages(ctx, nativeID, cwdOf(providerThread, s.policy.Cwd))
	if err != nil {
		return provider.ThreadSnapshot{}, err
	}
	var threadID domain.ThreadID
	if providerThread.AppThreadID != nil {
		threadID = *providerThread.AppThreadID
	}
	snap := provider.ThreadSnapshot{
		ProviderThread: providerThread,
		Messages:       make([]domain.ConversationMessage, 0, len(msgs)),
	}
	now := time.Now().UTC()
	for _, m := range msgs {
		role := domain.MessageRole(m.MessageRole())
		if role != domain.MessageRoleAssistant && role != domain.MessageRoleUser {
			continue
		}
		snap.Messages = append(snap.Messages, domain.ConversationMessage{
			ID:        domain.MessageID(m.MessageID()),
			ThreadID:  threadID,
			Role:      role,
			Text:      m.MessageText(),
			CreatedAt: now,
			UpdatedAt: now,
		})
	}
	return snap, nil
}

func (s *Session) pumpSSE(events <-chan SSEEvent, errs <-chan error) {
	defer close(s.streamDone)
	defer s.closeResources()
	for {
		select {
		case <-s.ctx.Done():
			return
		case ev, ok := <-events:
			if !ok {
				s.streamExited(<-errs)
				return
			}
			if strings.TrimSpace(ev.Data) == "" {
				continue
			}
			s.handleSSEData(ev.Data)
		}
	}
}

func (s *Session) streamExited(err error) {
	if s.ctx.Err() != nil {
		return
	}
	reason := "OpenCode event stream closed"
	if err != nil {
		reason = err.Error()
	}
	s.mu.Lock()
	s.status = domain.ProviderSessionError
	s.lastError = reason
	s.mu.Unlock()
	s.emit(provider.ProviderEvent{
		Type:   provider.EventSessionExited,
		Reason: reason,
		Failure: &domain.ProviderFailure{
			Class:   domain.FailureClassTransportError,
			Message: reason,
		},
	})
}

func (s *Session) lookupThread(nativeSessionID string) *threadState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if nativeSessionID != "" {
		return s.threadsByNative[nativeSessionID]
	}
	if len(s.threadsByNative) == 1 {
		for _, ts := range s.threadsByNative {
			return ts
		}
	}
	return nil
}

func (s *Session) handleSSEData(raw string) {
	var env struct {
		Type       string         `json:"type"`
		Data       map[string]any `json:"data"`
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		return
	}
	payload := env.Data
	if payload == nil {
		payload = env.Properties
	}
	if payload == nil {
		payload = map[string]any{}
	}

	sessionID := strField(payload, "sessionID")
	if sessionID == "" {
		if part, ok := payload["part"].(map[string]any); ok {
			sessionID = strField(part, "sessionID")
		}
	}
	ts := s.lookupThread(sessionID)
	if ts == nil {
		return
	}

	s.mu.Lock()
	var runIDPtr *domain.RunID
	var turnIDPtr *domain.ProviderTurnID
	var msgIDPtr *domain.MessageID
	ptID := ts.providerThreadID
	if ts.activeRun != nil {
		r := ts.activeRun.runID
		t := ts.activeRun.turnID
		m := ts.activeRun.messageID
		runIDPtr = &r
		turnIDPtr = &t
		msgIDPtr = &m
	}
	s.mu.Unlock()

	switch env.Type {
	case "session.text.delta":
		delta := strField(payload, "delta")
		if delta == "" {
			delta = strField(payload, "text")
		}
		if delta != "" {
			s.mu.Lock()
			if ts.activeRun != nil {
				ts.activeRun.assistant.WriteString(delta)
			}
			s.mu.Unlock()
			s.emit(provider.ProviderEvent{
				Type:             provider.EventTextDelta,
				ThreadID:         ts.appThreadID,
				RunID:            runIDPtr,
				ProviderThreadID: &ptID,
				ProviderTurnID:   turnIDPtr,
				MessageID:        msgIDPtr,
				Delta:            delta,
			})
		}

	case "session.reasoning.delta":
		delta := strField(payload, "delta")
		if delta == "" {
			delta = strField(payload, "text")
		}
		if delta != "" {
			s.mu.Lock()
			if ts.activeRun != nil {
				ts.activeRun.reasoning.WriteString(delta)
			}
			s.mu.Unlock()
			s.emit(provider.ProviderEvent{
				Type:             provider.EventReasoningDelta,
				ThreadID:         ts.appThreadID,
				RunID:            runIDPtr,
				ProviderThreadID: &ptID,
				ProviderTurnID:   turnIDPtr,
				Delta:            delta,
			})
		}

	case "session.tool.called", "session.tool.input.started":
		itemID := strField(payload, "callID")
		if itemID == "" {
			itemID = strField(payload, "id")
		}
		toolName := strField(payload, "tool")
		if toolName == "" {
			toolName = strField(payload, "name")
		}
		now := time.Now().UTC()
		s.emit(provider.ProviderEvent{
			Type:             provider.EventTurnItemUpdated,
			ThreadID:         ts.appThreadID,
			RunID:            runIDPtr,
			ProviderThreadID: &ptID,
			ProviderTurnID:   turnIDPtr,
			TurnItem: &domain.TurnItem{
				ID:       domain.TurnItemID(itemID),
				Type:     domain.TurnItemDynamicTool,
				ThreadID: ts.appThreadID,
				RunID:    runIDPtr,
				NativeItemRef: &domain.ProviderRef{
					Driver:   DriverKind,
					NativeID: itemID,
					Strength: domain.NativeRefStrong,
				},
				Status:    domain.TurnItemStatusRunning,
				Title:     toolName,
				ToolName:  toolName,
				StartedAt: &now,
				UpdatedAt: now,
			},
		})

	case "session.tool.success", "session.tool.failed":
		itemID := strField(payload, "callID")
		if itemID == "" {
			itemID = strField(payload, "id")
		}
		toolName := strField(payload, "tool")
		if toolName == "" {
			toolName = strField(payload, "name")
		}
		status := domain.TurnItemStatusCompleted
		if env.Type == "session.tool.failed" {
			status = domain.TurnItemStatusFailed
		}
		output := strField(payload, "output")
		if output == "" {
			output = strField(payload, "error")
		}
		now := time.Now().UTC()
		s.emit(provider.ProviderEvent{
			Type:             provider.EventTurnItemUpdated,
			ThreadID:         ts.appThreadID,
			RunID:            runIDPtr,
			ProviderThreadID: &ptID,
			ProviderTurnID:   turnIDPtr,
			TurnItem: &domain.TurnItem{
				ID:       domain.TurnItemID(itemID),
				Type:     domain.TurnItemDynamicTool,
				ThreadID: ts.appThreadID,
				RunID:    runIDPtr,
				NativeItemRef: &domain.ProviderRef{
					Driver:   DriverKind,
					NativeID: itemID,
					Strength: domain.NativeRefStrong,
				},
				Status:      status,
				Title:       toolName,
				ToolName:    toolName,
				Output:      output,
				CompletedAt: &now,
				UpdatedAt:   now,
			},
		})

	case "session.step.ended":
		if tokens, ok := payload["tokens"].(map[string]any); ok {
			inTok := int(numField(tokens, "input"))
			outTok := int(numField(tokens, "output"))
			usage := &domain.TokenUsage{
				UsedTokens:   inTok + outTok,
				InputTokens:  inTok,
				OutputTokens: outTok,
				UpdatedAt:    time.Now().UTC(),
			}
			s.emit(provider.ProviderEvent{
				Type:             provider.EventTokenUsageUpdated,
				ThreadID:         ts.appThreadID,
				RunID:            runIDPtr,
				ProviderThreadID: &ptID,
				ProviderTurnID:   turnIDPtr,
				TokenUsage:       usage,
			})
		}

	case "session.execution.succeeded", "session.execution.interrupted", "session.execution.failed":
		status := domain.RunStatusCompleted
		var failure *domain.ProviderFailure
		if env.Type == "session.execution.interrupted" {
			status = domain.RunStatusInterrupted
		} else if env.Type == "session.execution.failed" {
			status = domain.RunStatusFailed
			msg := strField(payload, "error")
			if msg == "" {
				msg = "OpenCode execution failed"
			}
			failure = &domain.ProviderFailure{Class: domain.FailureClassProviderError, Message: msg}
		}
		s.finishTurn(ts, status, failure)

	case "permission.asked", "permission.requested":
		reqNativeID := strField(payload, "requestID")
		if reqNativeID == "" {
			reqNativeID = strField(payload, "id")
		}
		if reqNativeID == "" {
			return
		}
		reqID := domain.NewRuntimeRequestID()
		tool := strField(payload, "permission")
		if tool == "" {
			tool = strField(payload, "action")
		}
		kind := domain.RequestKindCommand
		if strings.Contains(strings.ToLower(tool), "edit") || strings.Contains(strings.ToLower(tool), "file") {
			kind = domain.RequestKindFileChange
		} else if strings.Contains(strings.ToLower(tool), "mcp") {
			kind = domain.RequestKindPermission
		}
		s.mu.Lock()
		s.pendingRequests[reqID] = pendingReq{
			kind:           kind,
			nativeThreadID: ts.nativeID,
			nativeReqID:    reqNativeID,
			appThreadID:    ts.appThreadID,
		}
		s.mu.Unlock()
		sessID := s.sessionID
		s.emit(provider.ProviderEvent{
			Type:             provider.EventRuntimeRequestUpdate,
			ThreadID:         ts.appThreadID,
			RunID:            runIDPtr,
			ProviderThreadID: &ptID,
			ProviderTurnID:   turnIDPtr,
			RuntimeRequest: &domain.RuntimeRequest{
				ID:             reqID,
				ThreadID:       ts.appThreadID,
				RunID:          runIDPtr,
				ProviderTurnID: turnIDPtr,
				NativeRequestRef: &domain.ProviderRef{
					Driver:   DriverKind,
					NativeID: reqNativeID,
					Strength: domain.NativeRefStrong,
				},
				Kind:   kind,
				Status: domain.RuntimeRequestPending,
				Prompt: tool,
				Reason: strField(payload, "resource"),
				ResponseCapability: domain.RuntimeRequestResponseCapability{
					Type:              "live",
					ProviderSessionID: &sessID,
					SupportsFeedback:  true,
				},
				CreatedAt: time.Now().UTC(),
			},
		})

	case "question.asked", "form.created":
		reqNativeID := strField(payload, "id")
		if reqNativeID == "" {
			reqNativeID = strField(payload, "formID")
		}
		if reqNativeID == "" {
			return
		}
		questions := extractQuestions(payload)
		reqID := domain.NewRuntimeRequestID()
		s.mu.Lock()
		s.pendingRequests[reqID] = pendingReq{
			kind:           domain.RequestKindUserInput,
			nativeThreadID: ts.nativeID,
			nativeReqID:    reqNativeID,
			appThreadID:    ts.appThreadID,
			isForm:         env.Type == "form.created",
			questions:      questions,
		}
		s.mu.Unlock()
		sessID := s.sessionID
		s.emit(provider.ProviderEvent{
			Type:             provider.EventRuntimeRequestUpdate,
			ThreadID:         ts.appThreadID,
			RunID:            runIDPtr,
			ProviderThreadID: &ptID,
			ProviderTurnID:   turnIDPtr,
			RuntimeRequest: &domain.RuntimeRequest{
				ID:             reqID,
				ThreadID:       ts.appThreadID,
				RunID:          runIDPtr,
				ProviderTurnID: turnIDPtr,
				NativeRequestRef: &domain.ProviderRef{
					Driver:   DriverKind,
					NativeID: reqNativeID,
					Strength: domain.NativeRefStrong,
				},
				Kind:      domain.RequestKindUserInput,
				Status:    domain.RuntimeRequestPending,
				Prompt:    strField(payload, "title"),
				Questions: questions,
				ResponseCapability: domain.RuntimeRequestResponseCapability{
					Type:              "live",
					ProviderSessionID: &sessID,
					SupportsFeedback:  true,
				},
				CreatedAt: time.Now().UTC(),
			},
		})

	case "message.part.delta":
		delta := strField(payload, "delta")
		field := strField(payload, "field")
		if delta != "" {
			evType := provider.EventTextDelta
			if field == "reasoning" {
				evType = provider.EventReasoningDelta
			}
			s.mu.Lock()
			if ts.activeRun != nil {
				if evType == provider.EventTextDelta {
					ts.activeRun.assistant.WriteString(delta)
				} else {
					ts.activeRun.reasoning.WriteString(delta)
				}
			}
			s.mu.Unlock()
			s.emit(provider.ProviderEvent{
				Type:             evType,
				ThreadID:         ts.appThreadID,
				RunID:            runIDPtr,
				ProviderThreadID: &ptID,
				ProviderTurnID:   turnIDPtr,
				MessageID:        msgIDPtr,
				Delta:            delta,
			})
		}

	case "message.part.updated":
		part, ok := payload["part"].(map[string]any)
		if !ok {
			return
		}
		switch strField(part, "type") {
		case "text":
			delta := strField(payload, "delta")
			if delta == "" {
				delta = strField(part, "text")
			}
			if delta != "" {
				s.mu.Lock()
				if ts.activeRun != nil {
					ts.activeRun.assistant.WriteString(delta)
				}
				s.mu.Unlock()
				s.emit(provider.ProviderEvent{
					Type:             provider.EventTextDelta,
					ThreadID:         ts.appThreadID,
					RunID:            runIDPtr,
					ProviderThreadID: &ptID,
					ProviderTurnID:   turnIDPtr,
					MessageID:        msgIDPtr,
					Delta:            delta,
				})
			}
		case "reasoning":
			delta := strField(payload, "delta")
			if delta == "" {
				delta = strField(part, "text")
			}
			if delta != "" {
				s.emit(provider.ProviderEvent{
					Type:             provider.EventReasoningDelta,
					ThreadID:         ts.appThreadID,
					RunID:            runIDPtr,
					ProviderThreadID: &ptID,
					ProviderTurnID:   turnIDPtr,
					Delta:            delta,
				})
			}
		case "tool":
			callID := strField(part, "callID")
			if callID == "" {
				callID = strField(part, "id")
			}
			toolName := strField(part, "tool")
			state, _ := part["state"].(map[string]any)
			st := strField(state, "status")
			itemStatus := domain.TurnItemStatusRunning
			if st == "completed" {
				itemStatus = domain.TurnItemStatusCompleted
			} else if st == "error" {
				itemStatus = domain.TurnItemStatusFailed
			}
			now := time.Now().UTC()
			s.emit(provider.ProviderEvent{
				Type:             provider.EventTurnItemUpdated,
				ThreadID:         ts.appThreadID,
				RunID:            runIDPtr,
				ProviderThreadID: &ptID,
				ProviderTurnID:   turnIDPtr,
				TurnItem: &domain.TurnItem{
					ID:       domain.TurnItemID(callID),
					Type:     domain.TurnItemDynamicTool,
					ThreadID: ts.appThreadID,
					RunID:    runIDPtr,
					NativeItemRef: &domain.ProviderRef{
						Driver:   DriverKind,
						NativeID: callID,
						Strength: domain.NativeRefStrong,
					},
					Status:    itemStatus,
					Title:     toolName,
					ToolName:  toolName,
					Output:    strField(state, "output"),
					UpdatedAt: now,
				},
			})
		}

	case "session.status":
		statusObj, _ := payload["status"].(map[string]any)
		if strField(statusObj, "type") == "idle" {
			s.finishTurn(ts, domain.RunStatusCompleted, nil)
		}

	case "session.error":
		msg := strField(payload, "error")
		if msg == "" {
			if errObj, ok := payload["error"].(map[string]any); ok {
				msg = strField(errObj, "message")
			}
		}
		if msg == "" {
			msg = "OpenCode session error"
		}
		s.finishTurn(ts, domain.RunStatusFailed, &domain.ProviderFailure{
			Class:   domain.FailureClassProviderError,
			Message: msg,
		})
	}
}

func (s *Session) finishTurn(ts *threadState, status domain.RunStatus, failure *domain.ProviderFailure) {
	s.mu.Lock()
	active := ts.activeRun
	if active == nil || active.emitted {
		s.mu.Unlock()
		return
	}
	active.emitted = true
	text := active.assistant.String()
	runID := active.runID
	turnID := active.turnID
	msgID := active.messageID
	ptID := ts.providerThreadID
	ts.activeRun = nil
	s.status = domain.ProviderSessionReady
	s.updatedAt = time.Now().UTC()
	s.mu.Unlock()

	now := time.Now().UTC()
	if text != "" && status == domain.RunStatusCompleted {
		s.emit(provider.ProviderEvent{
			Type:             provider.EventMessageUpdated,
			ThreadID:         ts.appThreadID,
			RunID:            &runID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &turnID,
			Message: &domain.ConversationMessage{
				ID:        msgID,
				ThreadID:  ts.appThreadID,
				RunID:     &runID,
				Role:      domain.MessageRoleAssistant,
				Text:      text,
				Streaming: false,
				CreatedAt: now,
				UpdatedAt: now,
			},
		})
	}
	s.emit(provider.ProviderEvent{
		Type:              provider.EventTurnTerminal,
		ThreadID:          ts.appThreadID,
		RunID:             &runID,
		ProviderThreadID:  &ptID,
		ProviderTurnID:    &turnID,
		TerminalStatus:    status,
		ThreadDisposition: provider.ThreadDispositionReusable,
		Failure:           failure,
	})
}

func extractQuestions(payload map[string]any) []domain.UserInputQuestion {
	var rawList []any
	if list, ok := payload["questions"].([]any); ok {
		rawList = list
	} else if list, ok := payload["fields"].([]any); ok {
		rawList = list
	}
	out := make([]domain.UserInputQuestion, 0, len(rawList))
	for i, item := range rawList {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id := strField(m, "id")
		if id == "" {
			id = strField(m, "name")
		}
		if id == "" {
			id = fmt.Sprintf("q%d", i+1)
		}
		prompt := strField(m, "question")
		if prompt == "" {
			prompt = strField(m, "label")
		}
		q := domain.UserInputQuestion{
			ID:       id,
			Header:   strField(m, "header"),
			Question: prompt,
		}
		if opts, ok := m["options"].([]any); ok {
			for _, o := range opts {
				om, ok := o.(map[string]any)
				if !ok {
					continue
				}
				label := strField(om, "label")
				if label == "" {
					label = strField(om, "value")
				}
				q.Options = append(q.Options, domain.UserInputQuestionOption{
					Label:       label,
					Description: strField(om, "description"),
				})
			}
		}
		out = append(out, q)
	}
	return out
}

func strField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func numField(m map[string]any, key string) float64 {
	if m == nil {
		return 0
	}
	if v, ok := m[key].(float64); ok {
		return v
	}
	return 0
}
