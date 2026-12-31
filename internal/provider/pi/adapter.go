package pi

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/transcript"
)

const (
	defaultFlushInterval    = 50 * time.Millisecond
	defaultInterruptTimeout = 10 * time.Second
	defaultDiscoverTimeout  = 15 * time.Second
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
	InterruptTimeout time.Duration
}

type Adapter struct {
	cfg Config
}

func NewAdapter(cfg Config) *Adapter {
	cfg.InstanceID = cmp.Or(cfg.InstanceID, domain.DefaultInstanceIDForDriver(domain.DriverPi))
	cfg.DisplayName = cmp.Or(cfg.DisplayName, "Pi")
	cfg.Binary = cmp.Or(strings.TrimSpace(cfg.Binary), "pi")
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = defaultFlushInterval
	}
	if cfg.InterruptTimeout <= 0 {
		cfg.InterruptTimeout = defaultInterruptTimeout
	}
	return &Adapter{cfg: cfg}
}

var (
	_ provider.ProviderAdapter               = (*Adapter)(nil)
	_ provider.NativeSessionLister           = (*Adapter)(nil)
	_ provider.NativeSessionTranscriptReader = (*Adapter)(nil)
	_ provider.SessionHandle                 = (*Session)(nil)
)

func (a *Adapter) InstanceID() domain.ProviderInstanceID { return a.cfg.InstanceID }
func (a *Adapter) Driver() domain.ProviderDriverKind     { return domain.DriverPi }
func (a *Adapter) DisplayName() string                   { return a.cfg.DisplayName }
func (a *Adapter) NativeSessionStoreKey() string         { return a.cfg.SessionStoreKey }

func (a *Adapter) transcriptRoot() string {
	if envDir := provider.ExpandPath(provider.LookupEnvSlice(a.cfg.Env, "PI_CODING_AGENT_DIR")); envDir != "" {
		return filepath.Join(envDir, "sessions")
	}
	if key := strings.TrimSpace(a.cfg.SessionStoreKey); key != "" {
		return key
	}
	return filepath.Join(provider.DefaultPiAgentDir(), "sessions")
}

func (a *Adapter) ListNativeSessions(ctx context.Context, cwd string) ([]provider.NativeSessionInfo, error) {
	sessions, err := transcript.Scan(ctx, domain.DriverPi, a.transcriptRoot(), cwd, transcript.DefaultBudget())
	if err != nil {
		return nil, err
	}
	for i := range sessions {
		sessions[i].ProviderInstanceID = a.cfg.InstanceID
	}
	return sessions, nil
}

func (a *Adapter) ReadNativeSessionTranscript(ctx context.Context, sessionID string) (provider.NativeSessionTranscript, error) {
	return transcript.ReadTranscript(ctx, domain.DriverPi, a.transcriptRoot(), sessionID, transcript.DefaultBudget())
}

func (a *Adapter) resolvedEnv(ctx context.Context) ([]string, error) {
	if a.cfg.EnvResolver != nil {
		return a.cfg.EnvResolver(ctx)
	}
	return provider.ResolveEnvSlice(ctx, a.cfg.Env, a.cfg.RevealSecret)
}

func isLegacyPiACPBinary(binary string) bool {
	trimmed := strings.TrimSpace(binary)
	if trimmed == "" {
		return false
	}
	base := strings.ToLower(filepath.Base(trimmed))
	base = strings.TrimSuffix(base, ".exe")
	return base == "pi-acp"
}

func ResolveBinary(binary string, extraArgs []string) (string, error) {
	bin := strings.TrimSpace(binary)
	if bin == "" {
		return "pi", nil
	}
	if isLegacyPiACPBinary(bin) {
		if len(extraArgs) > 0 {
			return "", &provider.AdapterError{
				Driver: domain.DriverPi,
				Class:  domain.FailureClassValidationError,
				Message: fmt.Sprintf(
					"legacy pi-acp arguments (%s) are not supported by the native Pi RPC driver; update your provider config to use command = \"pi\" without pi-acp arguments",
					strings.Join(extraArgs, " "),
				),
			}
		}
		return "pi", nil
	}
	return bin, nil
}

func (a *Adapter) resolveBinary() (string, error) {
	return ResolveBinary(a.cfg.Binary, a.cfg.ExtraArgs)
}

func (a *Adapter) Capabilities() domain.ProviderCapabilities {
	return domain.ProviderCapabilities{
		Sessions: domain.SessionCapabilities{
			SupportsModelSwitchInSession:        true,
			SupportsProviderSwitchingViaHandoff: true,
			SupportsRuntimeModeSwitchInSession:  false,
		},
		Threads: domain.ThreadCapabilities{
			CanCreateEmptyThread:  true,
			CanRollbackThread:     true,
			CanForkThread:         true,
			CanForkFromTurn:       true,
			ExposesNativeThreadID: true,
		},
		Turns: domain.TurnCapabilities{
			ExposesNativeTurnID:                true,
			EmitsTurnStarted:                   true,
			EmitsTurnCompleted:                 true,
			SupportsInterrupt:                  true,
			SupportsNativeResume:               true,
			SupportsActiveSteering:             true,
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
			SupportsMCPTools:   true,
		},
		Approvals: domain.ApprovalCapabilities{
			SupportsCommandApproval:       true,
			SupportsFileReadApproval:      true,
			SupportsFileChangeApproval:    true,
			SupportsApplyPatchApproval:    true,
			ApprovalsHaveNativeRequestIDs: true,
			ApprovalCallbacksAreLiveOnly:  true,
		},
		Planning: domain.PlanningCapabilities{
			EmitsPlanUpdated:            true,
			SupportsStructuredQuestions: true,
		},
		Context: domain.ContextCapabilities{
			AcceptsSystemContext:        true,
			AcceptsSyntheticUserContext: true,
			CanConsumeHandoffSummaries:  true,
			SupportsDeltaHandoff:        true,
			SupportsFullThreadHandoff:   true,
			CanCompactContext:           true,
		},
		Checkpointing: domain.CheckpointCapabilities{
			AppCanCheckpointFilesystem:      true,
			SupportsNestedCheckpointScopes:  true,
			ProviderCanRollbackConversation: true,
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

func (a *Adapter) probeSpec(binary string) provider.ProbeCLISpec {
	return provider.ProbeCLISpec{
		InstanceID:   a.cfg.InstanceID,
		Driver:       domain.DriverPi,
		DisplayName:  a.cfg.DisplayName,
		CLIName:      "Pi",
		Binary:       binary,
		ExtraArgs:    a.cfg.ExtraArgs,
		Env:          a.cfg.Env,
		DefaultModel: a.cfg.DefaultModel,
		Models:       a.cfg.Models,
		Capabilities: a.Capabilities(),
	}
}

func (a *Adapter) Probe(ctx context.Context) provider.ProbeResult {
	binary, err := a.resolveBinary()
	if err != nil {
		return provider.ProbeResult{
			InstanceID:   a.cfg.InstanceID,
			Driver:       domain.DriverPi,
			DisplayName:  a.cfg.DisplayName,
			Capabilities: a.Capabilities(),
			Error:        err.Error(),
		}
	}
	res := provider.ProbeCLI(ctx, a.probeSpec(binary))
	if isLegacyPiACPBinary(a.cfg.Binary) && res.Installed && res.Available {
		res.Detail = "Using native Pi RPC mode (migrated from legacy pi-acp config)"
	}
	return res
}

func (a *Adapter) DiscoverModels(ctx context.Context) (provider.ModelCatalog, error) {
	binary, err := a.resolveBinary()
	if err != nil {
		return provider.FallbackCatalog(nil, a.cfg.Models, a.cfg.DefaultModel), err
	}
	discoverCtx, cancel := provider.WithDefaultTimeout(ctx, defaultDiscoverTimeout)
	defer cancel()

	env, err := a.resolvedEnv(discoverCtx)
	if err != nil {
		return provider.FallbackCatalog(nil, a.cfg.Models, a.cfg.DefaultModel), nil
	}

	args := append(slices.Clone(a.cfg.ExtraArgs), "--mode", "rpc", "--no-session")
	client, err := spawnClient(discoverCtx, clientSpec{
		Binary: binary,
		Args:   args,
		Env:    env,
	}, nil, nil)
	if err != nil {
		return provider.FallbackCatalog(nil, a.cfg.Models, a.cfg.DefaultModel), nil
	}
	defer func() { _ = client.Close() }()

	var resp rpcAvailableModelsData
	if err := client.Call(discoverCtx, rpcCommand{Type: "get_available_models"}, &resp); err != nil {
		return provider.FallbackCatalog(nil, a.cfg.Models, a.cfg.DefaultModel), nil
	}
	var discovered []provider.ModelInfo
	for _, m := range resp.Models {
		id := formatPiModelID(m.Provider, m.ID)
		if id == "" {
			continue
		}
		discovered = append(discovered, provider.ModelInfo{
			ID:                id,
			DisplayName:       cmp.Or(strings.TrimSpace(m.Name), id),
			ContextWindow:     m.ContextWindow,
			SupportsReasoning: m.Reasoning,
		})
	}
	return provider.LiveCatalog(discovered, a.cfg.Models, a.cfg.DefaultModel, ""), nil
}

func formatPiModelID(providerName, modelID string) string {
	modelID = strings.TrimSpace(modelID)
	providerName = strings.TrimSpace(providerName)
	if modelID == "" {
		return ""
	}
	if providerName != "" && !strings.Contains(modelID, "/") {
		return providerName + "/" + modelID
	}
	return modelID
}

func splitPiModelID(model string) (string, string) {
	model = strings.TrimSpace(model)
	if prov, id, ok := strings.Cut(model, "/"); ok && prov != "" && id != "" {
		return prov, id
	}
	return "", model
}

func (a *Adapter) OpenSession(ctx context.Context, input provider.OpenSessionInput) (provider.SessionHandle, error) {
	binary, err := a.resolveBinary()
	if err != nil {
		return nil, err
	}
	if err := provider.ValidateSessionCompatibility(ctx, a.probeSpec(binary)); err != nil {
		return nil, err
	}
	sessionID := cmp.Or(input.ProviderSessionID, domain.NewProviderSessionID())
	now := time.Now().UTC()
	cwd := provider.CanonicalizeCWD(input.RuntimePolicy.Cwd)
	model := provider.NormalizeModelSlug(input.ModelSelection.Model)

	var ext *materializedExtension
	if input.Tools != nil {
		ext, err = materializePiExtension(sessionID, input.Tools)
		if err != nil {
			return nil, &provider.AdapterError{
				Driver:  domain.DriverPi,
				Class:   domain.FailureClassProviderError,
				Message: fmt.Sprintf("materialize Pi MCP extension: %v", err),
				Err:     err,
			}
		}
	}

	sess := &Session{
		adapter:       a,
		binary:        binary,
		sessionID:     sessionID,
		threadID:      input.ThreadID,
		cwd:           cwd,
		model:         model,
		sessionEnv:    maps.Clone(input.Env),
		runtimePolicy: input.RuntimePolicy,
		tools:         cloneToolServer(input.Tools),
		ext:           ext,
		nativeSessID:  strings.TrimSpace(input.InitialNativeThread),
		emitter:       provider.NewEventEmitter(domain.DriverPi, sessionID, 256),
		providerSess:  provider.NewProviderSession(sessionID, domain.DriverPi, a.cfg.InstanceID, domain.ProviderSessionReady, cwd, model, a.Capabilities(), now),
	}
	sess.sessionCtx, sess.sessionCancel = context.WithCancel(context.Background())
	sess.requests = provider.NewRuntimeRequests(&sess.mu, sess.emitter)
	sess.coalescer = provider.NewTextDeltaCoalescer(a.cfg.FlushInterval, sess.onCoalescedDelta)
	return sess, nil
}

func cloneToolServer(t *provider.ToolServer) *provider.ToolServer {
	if t == nil {
		return nil
	}
	cp := *t
	return &cp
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
	output    string
	settled   bool
}

type activeTurnState struct {
	scope            provider.TurnScope
	model            string
	nativeEntryID    string
	nextOrdinal      int
	msgID            domain.MessageID
	msgItemID        domain.TurnItemID
	msgCreatedAt     time.Time
	msgStartedAt     *time.Time
	reasoningID      domain.TurnItemID
	reasoningStarted *time.Time
	toolsByCallID    map[string]*activeToolState
	interrupted      bool
	failedMsg        string
	finished         bool
}

type Session struct {
	adapter       *Adapter
	binary        string
	sessionID     domain.ProviderSessionID
	threadID      domain.ThreadID
	cwd           string
	model         string
	sessionEnv    map[string]string
	runtimePolicy provider.RuntimePolicy

	emitter   *provider.EventEmitter
	coalescer *provider.TextDeltaCoalescer
	requests  *provider.RuntimeRequests

	sessionCtx    context.Context
	sessionCancel context.CancelFunc

	mu                     sync.Mutex
	closed                 bool
	tools                  *provider.ToolServer
	ext                    *materializedExtension
	client                 *rpcClient
	nativeSessID           string
	sessionFile            string
	providerSess           domain.ProviderSession
	activeTurn             *activeTurnState
	appliedModel           string
	appliedRuntimeMode     domain.RuntimeMode
	appliedInteractionMode domain.InteractionMode
}

func (s *Session) SessionID() domain.ProviderSessionID { return s.sessionID }
func (s *Session) InstanceID() domain.ProviderInstanceID {
	return s.adapter.cfg.InstanceID
}
func (s *Session) Driver() domain.ProviderDriverKind { return domain.DriverPi }
func (s *Session) Events() <-chan provider.ProviderEvent {
	return s.emitter.Channel()
}

func (s *Session) ProviderSession() domain.ProviderSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.providerSess
}

func (s *Session) ensureOpen() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return provider.ErrSessionStopped
	}
	return nil
}

func (s *Session) attachTools(tools *provider.ToolServer) error {
	if tools == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return provider.ErrSessionStopped
	}
	if s.client != nil {
		// Process already running; keep existing extension.
		return nil
	}
	s.tools = cloneToolServer(tools)
	if s.ext == nil {
		ext, err := materializePiExtension(s.sessionID, s.tools)
		if err != nil {
			return err
		}
		s.ext = ext
	}
	return nil
}

func (s *Session) ensureClient(ctx context.Context) (*rpcClient, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, provider.ErrSessionStopped
	}
	wantRuntime, wantInteraction := effectivePiModes(s.runtimePolicy)
	var staleClient *rpcClient
	if s.client != nil {
		if s.appliedRuntimeMode == wantRuntime && s.appliedInteractionMode == wantInteraction {
			c := s.client
			s.mu.Unlock()
			return c, nil
		}
		if s.activeTurn != nil {
			s.mu.Unlock()
			return nil, provider.ErrThreadInUse
		}
		staleClient = s.client
		staleClient.superseded.Store(true)
		s.client = nil
		s.appliedModel = ""
	}
	if s.ext == nil {
		ext, err := materializePiExtension(s.sessionID, s.tools)
		if err != nil {
			s.mu.Unlock()
			if staleClient != nil {
				_ = staleClient.Close()
			}
			return nil, &provider.AdapterError{
				Driver:  domain.DriverPi,
				Class:   domain.FailureClassProviderError,
				Message: fmt.Sprintf("materialize Pi extension: %v", err),
				Err:     err,
			}
		}
		s.ext = ext
	}
	extPath := s.ext.Path()
	tools := cloneToolServer(s.tools)
	policy := s.runtimePolicy
	cwd := s.cwd
	model := s.model
	nativeSessID := s.nativeSessID
	sessionEnv := maps.Clone(s.sessionEnv)
	s.mu.Unlock()

	if staleClient != nil {
		_ = staleClient.Close()
	}

	baseEnv, err := s.adapter.resolvedEnv(ctx)
	if err != nil {
		return nil, &provider.AdapterError{
			Driver:  domain.DriverPi,
			Class:   domain.FailureClassProviderError,
			Message: err.Error(),
			Err:     err,
		}
	}
	env := buildPiRpcEnv(baseEnv, sessionEnv, tools, policy, extPath)

	args := append(slices.Clone(s.adapter.cfg.ExtraArgs), "--mode", "rpc")
	if extPath != "" {
		args = append(args, "--extension", extPath)
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	if nativeSessID != "" {
		args = append(args, "--session", nativeSessID)
	}

	client, err := spawnClient(s.sessionCtx, clientSpec{
		Binary: s.binary,
		Args:   args,
		CWD:    cwd,
		Env:    env,
	}, s.handleEvent, s.handleProcessExit)
	if err != nil {
		return nil, &provider.AdapterError{
			Driver:  domain.DriverPi,
			Class:   domain.FailureClassTransportError,
			Message: fmt.Sprintf("launch Pi RPC (%s): %v", s.binary, err),
			Err:     err,
		}
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = client.Close()
		return nil, provider.ErrSessionStopped
	}
	s.client = client
	s.appliedModel = model
	s.appliedRuntimeMode, s.appliedInteractionMode = effectivePiModes(policy)
	s.mu.Unlock()
	return client, nil
}

func (s *Session) refreshState(ctx context.Context, client *rpcClient) (string, error) {
	var state rpcStateData
	if err := client.Call(ctx, rpcCommand{Type: "get_state"}, &state); err != nil {
		return "", err
	}
	nativeID := cmp.Or(strings.TrimSpace(state.SessionFile), strings.TrimSpace(state.SessionID))
	s.mu.Lock()
	if nativeID != "" {
		s.nativeSessID = nativeID
	}
	if strings.TrimSpace(state.SessionFile) != "" {
		s.sessionFile = strings.TrimSpace(state.SessionFile)
	}
	if state.Model != nil {
		if m := formatPiModelID(state.Model.Provider, state.Model.ID); m != "" {
			s.appliedModel = m
		}
	}
	resID := s.nativeSessID
	s.mu.Unlock()
	return resID, nil
}

func (s *Session) EnsureThread(ctx context.Context, input provider.EnsureThreadInput) (domain.ProviderThread, error) {
	if err := s.ensureOpen(); err != nil {
		return domain.ProviderThread{}, err
	}
	if input.RuntimePolicy.Cwd != "" {
		s.mu.Lock()
		if s.cwd == "" {
			s.cwd = provider.CanonicalizeCWD(input.RuntimePolicy.Cwd)
		}
		if input.RuntimePolicy.RuntimeMode != "" {
			s.runtimePolicy.RuntimeMode = input.RuntimePolicy.RuntimeMode
		}
		if input.RuntimePolicy.InteractionMode != "" {
			s.runtimePolicy.InteractionMode = input.RuntimePolicy.InteractionMode
		}
		s.mu.Unlock()
	}
	if err := s.attachTools(input.Tools); err != nil {
		return domain.ProviderThread{}, err
	}
	client, err := s.ensureClient(ctx)
	if err != nil {
		return domain.ProviderThread{}, err
	}
	nativeID, err := s.refreshState(ctx, client)
	if err != nil {
		return domain.ProviderThread{}, &provider.AdapterError{
			Driver:  domain.DriverPi,
			Class:   domain.FailureClassProviderError,
			Message: fmt.Sprintf("query Pi RPC state: %v", err),
			Err:     err,
		}
	}
	if nativeID == "" {
		nativeID = string(s.sessionID)
		s.mu.Lock()
		s.nativeSessID = nativeID
		s.mu.Unlock()
	}
	if model := provider.NormalizeModelSlug(input.ModelSelection.Model); model != "" {
		_ = s.applyModel(ctx, client, model)
	}
	pt := provider.NewProviderThread(domain.DriverPi, s.adapter.cfg.InstanceID, s.sessionID, input.ThreadID, nativeID, nil, nil)
	return pt, nil
}

func (s *Session) ResumeThread(ctx context.Context, input provider.ResumeThreadInput) (domain.ProviderThread, error) {
	if err := s.ensureOpen(); err != nil {
		return domain.ProviderThread{}, err
	}
	nativeID, err := provider.ValidateNativeThreadID(domain.DriverPi, input.ProviderThread, "cannot resume Pi thread without nativeThreadRef", true)
	if err != nil {
		return domain.ProviderThread{}, err
	}
	if input.RuntimePolicy != nil {
		s.mu.Lock()
		if input.RuntimePolicy.Cwd != "" && s.cwd == "" {
			s.cwd = provider.CanonicalizeCWD(input.RuntimePolicy.Cwd)
		}
		if input.RuntimePolicy.RuntimeMode != "" {
			s.runtimePolicy.RuntimeMode = input.RuntimePolicy.RuntimeMode
		}
		if input.RuntimePolicy.InteractionMode != "" {
			s.runtimePolicy.InteractionMode = input.RuntimePolicy.InteractionMode
		}
		s.mu.Unlock()
	}
	if err := s.attachTools(input.Tools); err != nil {
		return domain.ProviderThread{}, err
	}

	s.mu.Lock()
	alreadyRunning := s.client != nil
	currentNative := s.nativeSessID
	if !alreadyRunning {
		s.nativeSessID = nativeID
	}
	s.mu.Unlock()

	client, err := s.ensureClient(ctx)
	if err != nil {
		return domain.ProviderThread{}, err
	}
	if alreadyRunning && currentNative != nativeID {
		if err := client.Call(ctx, rpcCommand{Type: "switch_session", SessionPath: nativeID}, nil); err != nil {
			return domain.ProviderThread{}, &provider.AdapterError{
				Driver:  domain.DriverPi,
				Class:   domain.FailureClassProviderError,
				Message: fmt.Sprintf("switch Pi session %q: %v", nativeID, err),
				Err:     fmt.Errorf("%w: %w", provider.ErrNativeThreadUnavailable, err),
			}
		}
	}
	if refreshed, err := s.refreshState(ctx, client); err == nil && refreshed != "" {
		nativeID = refreshed
	}
	if input.ModelSelection != nil {
		if model := provider.NormalizeModelSlug(input.ModelSelection.Model); model != "" {
			_ = s.applyModel(ctx, client, model)
		}
	}

	pt := input.ProviderThread
	pt.ProviderInstanceID = s.adapter.cfg.InstanceID
	pt.ProviderSessionID = &s.sessionID
	pt.NativeThreadRef = &domain.ProviderRef{
		Driver:   domain.DriverPi,
		NativeID: nativeID,
		Strength: domain.NativeRefStrong,
	}
	pt.Status = domain.ProviderThreadIdle
	pt.UpdatedAt = time.Now().UTC()
	return pt, nil
}

func (s *Session) applyModel(ctx context.Context, client *rpcClient, model string) error {
	model = provider.NormalizeModelSlug(model)
	if model == "" {
		return nil
	}
	s.mu.Lock()
	if s.appliedModel == model {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	provName, modelID := splitPiModelID(model)
	cmd := rpcCommand{
		Type:     "set_model",
		Provider: provName,
		ModelID:  modelID,
		Model:    model,
	}
	if err := client.Call(ctx, cmd, nil); err != nil {
		return err
	}
	s.mu.Lock()
	s.appliedModel = model
	s.model = model
	s.mu.Unlock()
	return nil
}

func (s *Session) StartTurn(ctx context.Context, input provider.StartTurnInput) error {
	if err := s.ensureOpen(); err != nil {
		return err
	}
	s.mu.Lock()
	if s.activeTurn != nil {
		s.mu.Unlock()
		return provider.ErrThreadInUse
	}
	if input.RuntimePolicy.RuntimeMode != "" {
		s.runtimePolicy.RuntimeMode = input.RuntimePolicy.RuntimeMode
	}
	if input.RuntimePolicy.InteractionMode != "" {
		s.runtimePolicy.InteractionMode = input.RuntimePolicy.InteractionMode
	}
	s.mu.Unlock()

	client, err := s.ensureClient(ctx)
	if err != nil {
		return err
	}

	model := provider.NormalizeModelSlug(input.ModelSelection.Model)
	if model != "" {
		if err := s.applyModel(ctx, client, model); err != nil {
			return &provider.AdapterError{
				Driver:              domain.DriverPi,
				Class:               domain.FailureClassProviderError,
				Message:             fmt.Sprintf("set Pi model %q: %v", model, err),
				RefusedBeforePrompt: true,
				Err:                 err,
			}
		}
	}

	promptText, images, err := buildPiPrompt(input)
	if err != nil {
		return &provider.AdapterError{
			Driver:              domain.DriverPi,
			Class:               domain.FailureClassValidationError,
			Message:             err.Error(),
			RefusedBeforePrompt: true,
			Err:                 err,
		}
	}

	now := time.Now().UTC()
	turnID := domain.NewProviderTurnID()
	turn := &activeTurnState{
		scope:         provider.NewTurnScope(domain.DriverPi, input, turnID, now),
		model:         cmp.Or(model, s.model),
		toolsByCallID: make(map[string]*activeToolState),
	}

	s.mu.Lock()
	if s.activeTurn != nil {
		s.mu.Unlock()
		return provider.ErrThreadInUse
	}
	s.activeTurn = turn
	s.mu.Unlock()

	pt := turn.scope.ProviderTurn(domain.ProviderTurnRunning, turn.model, nil, "")
	evStart := turn.scope.Event(provider.EventTurnStarted)
	evStart.ProviderTurn = pt
	evStart.Timestamp = now
	s.emitter.Emit(evStart)

	evUpd := turn.scope.Event(provider.EventTurnUpdated)
	evUpd.ProviderTurn = pt
	evUpd.Timestamp = now
	s.emitter.Emit(evUpd)

	if err := client.Call(ctx, rpcCommand{
		Type:    "prompt",
		Message: promptText,
		Images:  images,
	}, nil); err != nil {
		s.mu.Lock()
		if s.activeTurn == turn {
			s.activeTurn = nil
		}
		s.mu.Unlock()
		return &provider.AdapterError{
			Driver:              domain.DriverPi,
			Class:               domain.FailureClassProviderError,
			Message:             fmt.Sprintf("Pi RPC prompt failed: %v", err),
			RefusedBeforePrompt: true,
			Err:                 err,
		}
	}
	return nil
}

func buildPiPrompt(input provider.StartTurnInput) (string, []rpcImageInput, error) {
	var parts []string
	parts = append(parts, provider.AppContextTexts(input.AppContext)...)
	var images []rpcImageInput
	for _, att := range input.Message.Attachments {
		if provider.IsImageAttachment(att) {
			data, err := provider.ReadAttachment(att)
			if err != nil {
				return "", nil, err
			}
			images = append(images, rpcImageInput{
				Type:     "image",
				Data:     base64.StdEncoding.EncodeToString(data),
				MimeType: att.MimeType,
			})
			continue
		}
		parts = append(parts, provider.AttachmentNote(att))
	}
	if strings.TrimSpace(input.Message.Text) != "" {
		parts = append(parts, input.Message.Text)
	}
	return strings.Join(parts, "\n\n"), images, nil
}

func (s *Session) SteerTurn(ctx context.Context, input provider.SteerTurnInput) error {
	if err := s.ensureOpen(); err != nil {
		return err
	}
	s.mu.Lock()
	client := s.client
	turn := s.activeTurn
	s.mu.Unlock()
	if client == nil || turn == nil {
		return provider.ErrSteerDeclined
	}
	if err := client.Call(ctx, rpcCommand{
		Type:    "steer",
		Message: input.Message.Text,
	}, nil); err != nil {
		return &provider.AdapterError{
			Driver:  domain.DriverPi,
			Class:   domain.FailureClassProviderError,
			Message: fmt.Sprintf("Pi RPC steer failed: %v", err),
			Err:     err,
		}
	}
	s.emitter.Emit(turn.scope.SteerCompleted(input.Message.MessageID))
	return nil
}

func (s *Session) InterruptTurn(ctx context.Context, _ provider.InterruptTurnInput) error {
	if err := s.ensureOpen(); err != nil {
		return err
	}
	s.mu.Lock()
	client := s.client
	if s.activeTurn != nil {
		s.activeTurn.interrupted = true
	}
	s.mu.Unlock()
	if client == nil {
		return nil
	}
	s.requests.Cancel(domain.RuntimeRequestCancelled, nil)
	if err := client.Call(ctx, rpcCommand{Type: "abort"}, nil); err != nil {
		return &provider.AdapterError{
			Driver:  domain.DriverPi,
			Class:   domain.FailureClassProviderError,
			Message: fmt.Sprintf("Pi RPC abort failed: %v", err),
			Err:     err,
		}
	}
	return nil
}

func (s *Session) ApplyRuntimePolicy(ctx context.Context, policy provider.RuntimePolicy) error {
	if err := s.ensureOpen(); err != nil {
		return err
	}
	s.mu.Lock()
	next := s.runtimePolicy
	if policy.RuntimeMode != "" {
		next.RuntimeMode = policy.RuntimeMode
	}
	if policy.InteractionMode != "" {
		next.InteractionMode = policy.InteractionMode
	}
	if policy.Cwd != "" {
		next.Cwd = provider.CanonicalizeCWD(policy.Cwd)
	}
	wantRuntime, wantInteraction := effectivePiModes(next)
	needsRestart := s.client != nil && (s.appliedRuntimeMode != wantRuntime || s.appliedInteractionMode != wantInteraction)
	if needsRestart && s.activeTurn != nil {
		s.mu.Unlock()
		return provider.ErrUnsupported
	}
	s.runtimePolicy = next
	if policy.Cwd != "" {
		s.cwd = next.Cwd
	}
	s.mu.Unlock()
	if !needsRestart {
		return nil
	}
	_, err := s.ensureClient(ctx)
	return err
}

func (s *Session) RespondToRuntimeRequest(_ context.Context, input provider.RespondToRequestInput) error {
	return s.requests.Respond(input, "Pi")
}

func (s *Session) RollbackThread(ctx context.Context, input provider.RollbackThreadInput) error {
	if err := s.ensureOpen(); err != nil {
		return err
	}
	if err := s.attachTools(input.Tools); err != nil {
		return err
	}
	client, err := s.ensureClient(ctx)
	if err != nil {
		return err
	}

	if input.Target.Type == "thread_start" {
		if err := client.Call(ctx, rpcCommand{Type: "new_session"}, nil); err != nil {
			return &provider.AdapterError{
				Driver:  domain.DriverPi,
				Class:   domain.FailureClassProviderError,
				Message: fmt.Sprintf("Pi RPC new_session for rollback failed: %v", err),
				Err:     err,
			}
		}
		_, _ = s.refreshState(ctx, client)
		return nil
	}

	if input.Target.Type != "provider_turn" || input.Target.ProviderTurn == nil {
		return &provider.AdapterError{
			Driver:  domain.DriverPi,
			Class:   domain.FailureClassValidationError,
			Message: fmt.Sprintf("unsupported Pi rollback target %q", input.Target.Type),
		}
	}

	entryID, err := s.resolveForkEntryID(ctx, client, input.Target.ProviderTurn, input.ProviderThreadTurns)
	if err != nil {
		return err
	}
	var res rpcForkResultData
	if err := client.Call(ctx, rpcCommand{Type: "fork", EntryID: entryID}, &res); err != nil {
		return &provider.AdapterError{
			Driver:  domain.DriverPi,
			Class:   domain.FailureClassProviderError,
			Message: fmt.Sprintf("Pi RPC rollback fork(%q) failed: %v", entryID, err),
			Err:     err,
		}
	}
	if res.Cancelled {
		return &provider.AdapterError{
			Driver:  domain.DriverPi,
			Class:   domain.FailureClassProviderError,
			Message: "Pi RPC rollback was cancelled",
		}
	}
	_, _ = s.refreshState(ctx, client)
	return nil
}

func (s *Session) ForkThread(ctx context.Context, input provider.ForkThreadInput) (domain.ProviderThread, error) {
	if err := s.ensureOpen(); err != nil {
		return domain.ProviderThread{}, err
	}
	if _, err := provider.ValidateNativeThreadID(domain.DriverPi, input.SourceProviderThread, "cannot fork Pi thread without nativeThreadRef", false); err != nil {
		return domain.ProviderThread{}, err
	}
	if err := s.attachTools(input.Tools); err != nil {
		return domain.ProviderThread{}, err
	}
	client, err := s.ensureClient(ctx)
	if err != nil {
		return domain.ProviderThread{}, err
	}

	var targetTurn *domain.ProviderTurn
	if input.ProviderTurnID != nil {
		for i := range input.SourceProviderTurns {
			if input.SourceProviderTurns[i].ID == *input.ProviderTurnID {
				targetTurn = &input.SourceProviderTurns[i]
				break
			}
		}
	}
	entryID, err := s.resolveForkEntryID(ctx, client, targetTurn, input.SourceProviderTurns)
	if err != nil {
		return domain.ProviderThread{}, err
	}

	var res rpcForkResultData
	if err := client.Call(ctx, rpcCommand{Type: "fork", EntryID: entryID}, &res); err != nil {
		return domain.ProviderThread{}, &provider.AdapterError{
			Driver:  domain.DriverPi,
			Class:   domain.FailureClassProviderError,
			Message: fmt.Sprintf("Pi RPC fork(%q) failed: %v", entryID, err),
			Err:     err,
		}
	}
	if res.Cancelled {
		return domain.ProviderThread{}, &provider.AdapterError{
			Driver:  domain.DriverPi,
			Class:   domain.FailureClassProviderError,
			Message: "Pi RPC fork was cancelled",
		}
	}

	nativeID := cmp.Or(strings.TrimSpace(res.SessionFile), strings.TrimSpace(res.SessionID))
	if refreshed, err := s.refreshState(ctx, client); err == nil && refreshed != "" {
		nativeID = refreshed
	}
	if nativeID == "" {
		s.mu.Lock()
		nativeID = s.nativeSessID
		s.mu.Unlock()
	}

	return provider.NewProviderThread(
		domain.DriverPi,
		s.adapter.cfg.InstanceID,
		s.sessionID,
		input.TargetThreadID,
		nativeID,
		&domain.ProviderThreadForkOrigin{
			ProviderThreadID: input.SourceProviderThread.ID,
			ProviderTurnID:   input.ProviderTurnID,
		},
		nil,
	), nil
}

func (s *Session) resolveForkEntryID(ctx context.Context, client *rpcClient, targetTurn *domain.ProviderTurn, turns []domain.ProviderTurn) (string, error) {
	if targetTurn != nil && targetTurn.NativeTurnRef != nil && strings.TrimSpace(targetTurn.NativeTurnRef.NativeID) != "" {
		return strings.TrimSpace(targetTurn.NativeTurnRef.NativeID), nil
	}
	var forkMsgs rpcForkMessagesData
	if err := client.Call(ctx, rpcCommand{Type: "get_fork_messages"}, &forkMsgs); err != nil {
		return "", &provider.AdapterError{
			Driver:  domain.DriverPi,
			Class:   domain.FailureClassProviderError,
			Message: fmt.Sprintf("Pi RPC get_fork_messages failed: %v", err),
			Err:     err,
		}
	}
	if len(forkMsgs.Messages) == 0 {
		return "", &provider.AdapterError{
			Driver:  domain.DriverPi,
			Class:   domain.FailureClassValidationError,
			Message: "Pi session has no forkable messages",
		}
	}
	if targetTurn != nil && targetTurn.Ordinal > 0 && targetTurn.Ordinal <= len(forkMsgs.Messages) {
		return forkMsgs.Messages[targetTurn.Ordinal-1].EntryID, nil
	}
	if targetTurn != nil && len(turns) > 0 {
		for idx, t := range turns {
			if t.ID == targetTurn.ID && idx < len(forkMsgs.Messages) {
				return forkMsgs.Messages[idx].EntryID, nil
			}
		}
	}
	return forkMsgs.Messages[len(forkMsgs.Messages)-1].EntryID, nil
}

func (s *Session) Close(_ context.Context) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	client := s.client
	s.client = nil
	ext := s.ext
	s.ext = nil
	if s.tools != nil {
		s.tools.Token = ""
		s.tools = nil
	}
	s.mu.Unlock()

	s.sessionCancel()
	s.requests.Cancel(domain.RuntimeRequestCancelled, nil)
	if client != nil {
		_ = client.Close()
	}
	s.coalescer.Close()
	if ext != nil {
		ext.Cleanup()
	}
	s.emitter.Close()
	return nil
}

func (s *Session) handleProcessExit(exited *rpcClient, exitErr error) {
	if exited != nil && exited.superseded.Load() {
		return
	}
	s.mu.Lock()
	if s.client != nil && s.client != exited {
		s.mu.Unlock()
		return
	}
	closed := s.closed
	turn := s.activeTurn
	s.activeTurn = nil
	s.client = nil
	s.mu.Unlock()

	s.requests.Cancel(domain.RuntimeRequestCancelled, nil)
	if turn != nil && !turn.finished {
		s.coalescer.FlushTurn(string(turn.scope.ProviderTurnID))
		now := time.Now().UTC()
		runStatus, turnStatus, _, failure := provider.ExitTurnOutcome(turn.interrupted, exitErr, "pi rpc process exited unexpectedly")
		pt := turn.scope.ProviderTurn(turnStatus, turn.model, &now, turn.nativeEntryID)
		s.emitter.Emit(turn.scope.TerminalEvent(pt, runStatus, provider.ThreadDispositionBroken, failure))
	}
	if !closed {
		s.emitter.Emit(provider.ProcessExitedEvent(s.threadID, exitErr))
	}
}

func (s *Session) handleEvent(env rpcEnvelope) {
	switch env.Type {
	case "turn_start":
		if env.EntryID != "" {
			s.mu.Lock()
			if s.activeTurn != nil {
				s.activeTurn.nativeEntryID = env.EntryID
			}
			s.mu.Unlock()
		}
	case "message_start":
		s.handleMessageStart(env)
	case "message_update":
		s.handleMessageUpdate(env)
	case "message_end":
		s.handleMessageEnd(env)
	case "tool_execution_start":
		s.handleToolStart(env)
	case "tool_execution_update":
		s.handleToolUpdate(env)
	case "tool_execution_end":
		s.handleToolEnd(env)
	case "extension_ui_request":
		go s.handleUIRequest(env)
	case "agent_end":
		s.finishActiveTurn()
	case "turn_end":
		if env.EntryID != "" {
			s.mu.Lock()
			if s.activeTurn != nil && s.activeTurn.nativeEntryID == "" {
				s.activeTurn.nativeEntryID = env.EntryID
			}
			s.mu.Unlock()
		}
	}
}

func (s *Session) handleMessageStart(env rpcEnvelope) {
	if env.Message == nil {
		return
	}
	s.mu.Lock()
	turn := s.activeTurn
	if turn == nil {
		s.mu.Unlock()
		return
	}
	if env.Message.EntryID != "" {
		turn.nativeEntryID = env.Message.EntryID
	}
	if env.Message.Role == "assistant" {
		now := time.Now().UTC()
		if turn.msgID == "" {
			turn.msgID = domain.NewMessageID()
			turn.msgItemID = domain.AssistantMessageItemID(turn.msgID)
			turn.msgCreatedAt = now
			turn.msgStartedAt = &now
		}
	}
	s.mu.Unlock()
}

func (s *Session) handleMessageUpdate(env rpcEnvelope) {
	ame := env.AssistantMessageEvent
	if ame == nil {
		return
	}
	s.mu.Lock()
	turn := s.activeTurn
	if turn == nil {
		s.mu.Unlock()
		return
	}
	now := time.Now().UTC()
	turnID := string(turn.scope.ProviderTurnID)
	switch ame.Type {
	case "text_delta":
		if turn.msgID == "" {
			turn.msgID = domain.NewMessageID()
			turn.msgItemID = domain.AssistantMessageItemID(turn.msgID)
			turn.msgCreatedAt = now
			turn.msgStartedAt = &now
		}
		itemID := string(turn.msgItemID)
		s.mu.Unlock()
		s.coalescer.Append(turnID, itemID, "assistant", ame.Delta)
	case "thinking_delta":
		if turn.reasoningID == "" {
			turn.reasoningID = domain.NewTurnItemID()
			turn.reasoningStarted = &now
		}
		itemID := string(turn.reasoningID)
		s.mu.Unlock()
		s.coalescer.Append(turnID, itemID, "reasoning", ame.Delta)
	case "text_end":
		itemID := string(turn.msgItemID)
		s.mu.Unlock()
		if itemID != "" {
			s.coalescer.Complete(turnID, itemID, "assistant", ame.Content, false)
		}
	case "thinking_end":
		itemID := string(turn.reasoningID)
		s.mu.Unlock()
		if itemID != "" {
			s.coalescer.Complete(turnID, itemID, "reasoning", ame.Content, false)
		}
	case "error":
		msg := ame.Reason
		if ame.Error != nil {
			msg = cmp.Or(ame.Error.ErrorMessage, ame.Error.Message, msg)
		}
		if msg != "" {
			turn.failedMsg = msg
		}
		s.mu.Unlock()
	default:
		s.mu.Unlock()
	}
}

func (s *Session) handleMessageEnd(env rpcEnvelope) {
	if env.Message == nil {
		return
	}
	s.mu.Lock()
	turn := s.activeTurn
	if turn == nil {
		s.mu.Unlock()
		return
	}
	if env.Message.EntryID != "" {
		turn.nativeEntryID = env.Message.EntryID
	}
	if env.Message.Role != "assistant" {
		s.mu.Unlock()
		return
	}
	if env.Message.StopReason == "aborted" {
		turn.interrupted = true
	} else if env.Message.StopReason == "error" || env.Message.ErrorMessage != "" {
		turn.failedMsg = cmp.Or(env.Message.ErrorMessage, "Pi assistant turn failed")
	}

	var textBuf, thinkBuf strings.Builder
	for _, b := range env.Message.Content {
		switch b.Type {
		case "text":
			textBuf.WriteString(b.Text)
		case "thinking":
			thinkBuf.WriteString(cmp.Or(b.Thinking, b.Text))
		}
	}
	if textBuf.Len() == 0 && env.Message.Text != "" {
		textBuf.WriteString(env.Message.Text)
	}

	now := time.Now().UTC()
	if textBuf.Len() > 0 && turn.msgID == "" {
		turn.msgID = domain.NewMessageID()
		turn.msgItemID = domain.AssistantMessageItemID(turn.msgID)
		turn.msgCreatedAt = now
		turn.msgStartedAt = &now
	}
	msgItemID := string(turn.msgItemID)
	rID := string(turn.reasoningID)
	scope := turn.scope
	turnID := string(turn.scope.ProviderTurnID)
	usage := env.Message.Usage
	s.mu.Unlock()

	if rID != "" {
		s.coalescer.Complete(turnID, rID, "reasoning", thinkBuf.String(), false)
	}
	if msgItemID != "" {
		s.coalescer.Complete(turnID, msgItemID, "assistant", textBuf.String(), false)
	}
	if usage != nil {
		used := int(usage.TotalTokens)
		if used == 0 {
			used = int(usage.Input + usage.Output)
		}
		ev := scope.Event(provider.EventTokenUsageUpdated)
		ev.TokenUsage = &domain.TokenUsage{
			UsedTokens:        used,
			InputTokens:       int(usage.Input),
			CachedInputTokens: int(usage.CacheRead),
			OutputTokens:      int(usage.Output),
			UpdatedAt:         now,
		}
		ev.Timestamp = now
		s.emitter.Emit(ev)
	}
}

func (s *Session) onCoalescedDelta(upd provider.TextDeltaUpdate) {
	s.mu.Lock()
	turn := s.activeTurn
	if turn == nil || string(turn.scope.ProviderTurnID) != upd.TurnID {
		s.mu.Unlock()
		return
	}
	scope := turn.scope
	msgID := turn.msgID
	msgItemID := turn.msgItemID
	msgCreatedAt := turn.msgCreatedAt
	msgStartedAt := turn.msgStartedAt
	rID := turn.reasoningID
	rStarted := turn.reasoningStarted
	turn.nextOrdinal++
	ordinal := turn.nextOrdinal
	s.mu.Unlock()

	now := time.Now().UTC()
	if upd.Kind == "reasoning" && rID != "" {
		scope.EmitCoalescedReasoning(s.emitter, upd, rID, nil, string(rID), ordinal, domain.TurnItemStatusCompleted, rStarted, now)
		return
	}
	if upd.Kind == "assistant" && msgID != "" {
		scope.EmitCoalescedAssistant(s.emitter, upd, msgID, msgItemID, nil, string(msgID), ordinal, msgCreatedAt, msgStartedAt, true, now)
	}
}

func classifyPiToolType(toolName string) domain.TurnItemType {
	lower := strings.ToLower(strings.TrimSpace(toolName))
	switch lower {
	case "bash", "exec", "shell", "run_command":
		return domain.TurnItemCommandExecution
	case "write", "edit", "multi_edit", "patch", "apply_patch":
		return domain.TurnItemFileChange
	case "read", "read_file", "grep", "find", "glob", "ls":
		return domain.TurnItemFileRead
	default:
		return domain.TurnItemDynamicTool
	}
}

func extractToolFields(rawArgs json.RawMessage) (any, string, string) {
	if len(rawArgs) == 0 {
		return nil, "", ""
	}
	var obj map[string]any
	if err := json.Unmarshal(rawArgs, &obj); err != nil {
		return nil, "", ""
	}
	cmd, _ := obj["command"].(string)
	if cmd == "" {
		cmd, _ = obj["cmd"].(string)
	}
	fileName, _ := obj["path"].(string)
	if fileName == "" {
		fileName, _ = obj["file_path"].(string)
	}
	return obj, cmd, fileName
}

func extractToolResultText(res *rpcToolResult) string {
	if res == nil {
		return ""
	}
	if res.Text != "" {
		return res.Text
	}
	var parts []string
	for _, c := range res.Content {
		if c.Text != "" {
			parts = append(parts, c.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func (s *Session) handleToolStart(env rpcEnvelope) {
	s.mu.Lock()
	turn := s.activeTurn
	if turn == nil {
		s.mu.Unlock()
		return
	}
	now := time.Now().UTC()
	turn.nextOrdinal++
	callID := cmp.Or(strings.TrimSpace(env.ToolCallID), fmt.Sprintf("call_%d", turn.nextOrdinal))
	inputObj, cmd, fileName := extractToolFields(env.Args)
	st := &activeToolState{
		itemID:    domain.NewTurnItemID(),
		nodeID:    domain.NewNodeID(),
		nativeID:  callID,
		toolName:  env.ToolName,
		itemType:  classifyPiToolType(env.ToolName),
		ordinal:   turn.nextOrdinal,
		startedAt: now,
		input:     inputObj,
		command:   cmd,
		fileName:  fileName,
	}
	turn.toolsByCallID[callID] = st
	scope := turn.scope
	s.mu.Unlock()

	nodeID := st.nodeID
	ti := scope.TurnItem(st.itemID, st.itemType, &nodeID, st.ordinal, domain.TurnItemStatusRunning, now)
	ti.NativeItemRef = scope.StrongRef(st.nativeID)
	ti.ToolName = st.toolName
	ti.Command = st.command
	ti.FileName = st.fileName
	ti.Input = st.input
	ti.StartedAt = &now
	ev := scope.Event(provider.EventTurnItemUpdated)
	ev.TurnItem = &ti
	ev.Timestamp = now
	s.emitter.Emit(ev)
}

func (s *Session) handleToolUpdate(env rpcEnvelope) {
	delta := extractToolResultText(env.PartialResult)
	if delta == "" {
		return
	}
	s.mu.Lock()
	turn := s.activeTurn
	if turn == nil {
		s.mu.Unlock()
		return
	}
	st := turn.toolsByCallID[env.ToolCallID]
	if st == nil {
		s.mu.Unlock()
		return
	}
	st.output += delta
	itemID := st.itemID
	scope := turn.scope
	s.mu.Unlock()

	ev := scope.Event(provider.EventCommandOutputDelta)
	ev.ItemID = &itemID
	ev.Delta = delta
	ev.Timestamp = time.Now().UTC()
	s.emitter.Emit(ev)
}

func (s *Session) handleToolEnd(env rpcEnvelope) {
	s.mu.Lock()
	turn := s.activeTurn
	if turn == nil {
		s.mu.Unlock()
		return
	}
	st := turn.toolsByCallID[env.ToolCallID]
	if st == nil {
		s.mu.Unlock()
		return
	}
	st.settled = true
	out := extractToolResultText(env.Result)
	if out != "" {
		st.output = out
	}
	scope := turn.scope
	s.mu.Unlock()

	now := time.Now().UTC()
	status := domain.TurnItemStatusCompleted
	if env.IsError {
		status = domain.TurnItemStatusFailed
	}
	nodeID := st.nodeID
	ti := scope.TurnItem(st.itemID, st.itemType, &nodeID, st.ordinal, status, now)
	ti.NativeItemRef = scope.StrongRef(st.nativeID)
	ti.ToolName = st.toolName
	ti.Command = st.command
	ti.FileName = st.fileName
	ti.Input = st.input
	ti.Output = st.output
	ti.StartedAt = &st.startedAt
	ti.CompletedAt = &now
	ev := scope.Event(provider.EventTurnItemUpdated)
	ev.TurnItem = &ti
	ev.Timestamp = now
	s.emitter.Emit(ev)
}

func (s *Session) handleUIRequest(env rpcEnvelope) {
	method := strings.ToLower(strings.TrimSpace(env.Method))
	switch method {
	case "notify", "setstatus", "set_status", "setwidget", "set_widget":
		return
	}

	s.mu.Lock()
	client := s.client
	turn := s.activeTurn
	policy := s.runtimePolicy
	s.mu.Unlock()
	if client == nil {
		return
	}

	if method == "confirm" && policy.InteractionMode == domain.InteractionModePlan {
		confirmed := false
		_ = client.Send(s.sessionCtx, rpcUIResponse{
			Type:      "extension_ui_response",
			ID:        env.ID,
			Confirmed: &confirmed,
			Cancelled: true,
		})
		return
	}

	if method == "confirm" && policy.RuntimeMode == domain.RuntimeModeFullAccess {
		confirmed := true
		_ = client.Send(s.sessionCtx, rpcUIResponse{
			Type:      "extension_ui_response",
			ID:        env.ID,
			Confirmed: &confirmed,
		})
		return
	}

	if turn == nil {
		_ = client.Send(s.sessionCtx, rpcUIResponse{
			Type:      "extension_ui_response",
			ID:        env.ID,
			Cancelled: true,
		})
		return
	}

	spec := buildUIRequestSpec(env, method)
	s.mu.Lock()
	turn.nextOrdinal++
	ordinal := turn.nextOrdinal
	scope := turn.scope
	if env.ToolCallID != "" {
		if st := turn.toolsByCallID[env.ToolCallID]; st != nil {
			id := st.itemID
			spec.ToolItemID = &id
			if spec.ToolName == "" {
				spec.ToolName = st.toolName
			}
		}
	}
	s.mu.Unlock()

	pending := s.requests.Open(scope, ordinal, nil, spec, func(string) bool {
		return !s.closed
	})
	if pending == nil {
		_ = client.Send(s.sessionCtx, rpcUIResponse{
			Type:      "extension_ui_response",
			ID:        env.ID,
			Cancelled: true,
		})
		return
	}

	resolved, err := pending.Wait(s.sessionCtx)
	if err != nil {
		_ = client.Send(s.sessionCtx, rpcUIResponse{
			Type:      "extension_ui_response",
			ID:        env.ID,
			Cancelled: true,
		})
		return
	}

	resp := rpcUIResponse{
		Type: "extension_ui_response",
		ID:   env.ID,
	}
	if spec.Kind == domain.RequestKindUserInput {
		if resolved.Status == domain.RuntimeRequestCancelled {
			resp.Cancelled = true
		} else {
			flat := make(map[string]string, len(resolved.Answers))
			for k, rawVal := range resolved.Answers {
				joined := formatAnswerValue(rawVal)
				flat[k] = joined
				if resp.Value == "" && joined != "" {
					resp.Value = joined
				}
			}
			if len(flat) > 0 {
				resp.Values = flat
			}
		}
	} else {
		accepted := resolved.Decision != nil && provider.IsAcceptedDecision(*resolved.Decision)
		resp.Confirmed = &accepted
		if !accepted {
			resp.Cancelled = true
		}
	}
	_ = client.Send(s.sessionCtx, resp)
}

func buildUIRequestSpec(env rpcEnvelope, method string) provider.RequestSpec {
	prompt := cmp.Or(strings.TrimSpace(env.Prompt), strings.TrimSpace(env.Body), strings.TrimSpace(env.Title))
	if env.Title != "" && env.Body != "" && env.Title != env.Body {
		prompt = env.Title + ": " + env.Body
	}
	if method == "select" || method == "input" || method == "editor" || env.Kind == "user_input" {
		questions := make([]domain.UserInputQuestion, 0, max(1, len(env.Questions)))
		if len(env.Questions) > 0 {
			for i, q := range env.Questions {
				opts := make([]domain.UserInputQuestionOption, 0, len(q.Options))
				for _, o := range q.Options {
					opts = append(opts, domain.UserInputQuestionOption{
						Label:       o.Label,
						Description: o.Description,
					})
				}
				questions = append(questions, domain.UserInputQuestion{
					ID:          cmp.Or(strings.TrimSpace(q.ID), fmt.Sprintf("q%d", i+1)),
					Header:      q.Header,
					Question:    cmp.Or(q.Question, prompt),
					MultiSelect: q.MultiSelect,
					Options:     opts,
				})
			}
		} else {
			opts := make([]domain.UserInputQuestionOption, 0, len(env.Options))
			for _, o := range env.Options {
				opts = append(opts, domain.UserInputQuestionOption{Label: o})
			}
			questions = append(questions, domain.UserInputQuestion{
				ID:       cmp.Or(env.ID, "answer"),
				Header:   env.Title,
				Question: cmp.Or(prompt, "Provide input"),
				Options:  opts,
			})
		}
		return provider.RequestSpec{
			NativeID:  env.ID,
			ToolName:  env.ToolName,
			Kind:      domain.RequestKindUserInput,
			Prompt:    prompt,
			Questions: questions,
		}
	}

	kind := domain.RequestKindCommand
	switch strings.ToLower(strings.TrimSpace(env.Kind)) {
	case "file_change", "filechange", "edit", "write":
		kind = domain.RequestKindFileChange
	case "file_read", "fileread", "read":
		kind = domain.RequestKindFileRead
	default:
		if classifyPiToolType(env.ToolName) == domain.TurnItemFileChange ||
			strings.Contains(strings.ToLower(env.Title), "file") {
			kind = domain.RequestKindFileChange
		}
	}
	return provider.RequestSpec{
		NativeID: env.ID,
		ToolName: env.ToolName,
		Kind:     kind,
		Prompt:   cmp.Or(prompt, "Approve tool execution"),
		Options: []domain.ApprovalOption{
			{Decision: domain.ApprovalAccept, Label: "Allow"},
			{Decision: domain.ApprovalDecline, Label: "Deny"},
		},
	}
}

func formatAnswerValue(raw any) string {
	switch v := raw.(type) {
	case nil:
		return ""
	case string:
		return v
	case []string:
		return strings.Join(v, ", ")
	case []any:
		parts := make([]string, 0, len(v))
		for _, item := range v {
			if s := strings.TrimSpace(fmt.Sprint(item)); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, ", ")
	default:
		return fmt.Sprint(v)
	}
}

func (s *Session) finishActiveTurn() {
	s.mu.Lock()
	turn := s.activeTurn
	if turn == nil || turn.finished {
		s.mu.Unlock()
		return
	}
	turnID := string(turn.scope.ProviderTurnID)
	s.mu.Unlock()

	s.coalescer.FlushTurn(turnID)

	s.mu.Lock()
	turn = s.activeTurn
	if turn == nil || turn.finished {
		s.mu.Unlock()
		return
	}
	turn.finished = true
	s.activeTurn = nil
	s.mu.Unlock()

	now := time.Now().UTC()
	runStatus := domain.RunStatusCompleted
	turnStatus := domain.ProviderTurnCompleted
	var failure *domain.ProviderFailure
	if turn.interrupted {
		runStatus = domain.RunStatusInterrupted
		turnStatus = domain.ProviderTurnInterrupted
	} else if turn.failedMsg != "" {
		runStatus = domain.RunStatusFailed
		turnStatus = domain.ProviderTurnFailed
		failure = &domain.ProviderFailure{
			Class:   domain.FailureClassProviderError,
			Message: turn.failedMsg,
		}
	}
	pt := turn.scope.ProviderTurn(turnStatus, turn.model, &now, turn.nativeEntryID)
	ev := turn.scope.TerminalEvent(pt, runStatus, provider.ThreadDispositionReusable, failure)
	ev.Timestamp = now
	s.emitter.Emit(ev)
}
