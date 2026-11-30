package acpregistry

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/acp"
)

var (
	_ provider.ProviderAdapter = (*Adapter)(nil)
	_ provider.ModelDiscoverer = (*Adapter)(nil)
	_ provider.SessionHandle   = (*Session)(nil)
	_ provider.ModelApplier    = (*Session)(nil)
	_ provider.ThreadCompactor = (*Session)(nil)
)

type Config struct {
	InstanceID        domain.ProviderInstanceID
	DisplayName       string
	Settings          Settings
	StateDir          string
	RegistryURL       string
	AllowLoopbackHTTP bool
	HTTPClient        *http.Client
	Env               map[string]string
	DefaultModel      string
	Workdir           string
	EnableACPMCP      bool
	ProbeTimeout      time.Duration
	ProbeGraceWindow  time.Duration
	DiscoverModelOpts bool
	Platform          string
	Arch              string
	LinuxLibc         string
}

type Adapter struct {
	cfg          Config
	spec         AgentSpecialization
	catalog      *Catalog
	authStore    *AuthStateStore
	authManager  *AuthManager
	learnedStore *LearnedModelOptionsStore
	kimiHome     string

	mu            sync.RWMutex
	lastProbe     *ConfigurationProbeResult
	cachedModels  []provider.ModelInfo
	cachedDefault string
}

func defaultClientInfo() acp.Implementation {
	title := DefaultClientTitle
	return acp.Implementation{
		Name:    DefaultClientName,
		Title:   &title,
		Version: DefaultClientVersion,
	}
}

func BaseCapabilities(spec AgentSpecialization) domain.ProviderCapabilities {
	caps := acp.DefaultV2Capabilities()
	if spec.IsCopilot {
		caps.Turns.SupportsSteeringByInterruptRestart = false
	}
	if spec.IsClaude || spec.IsCopilot || spec.IsDevin {
		caps.Subagents.SupportsSubagents = true
	}
	return caps
}

func NewAdapter(cfg Config) *Adapter {
	if cfg.InstanceID == "" {
		cfg.InstanceID = domain.DefaultInstanceIDForDriver(domain.DriverACPRegistry)
	}
	cfg.Settings = NormalizeSettings(cfg.Settings)
	if strings.TrimSpace(cfg.DisplayName) == "" {
		if cfg.Settings.AgentID != "" {
			cfg.DisplayName = cfg.Settings.AgentID
		} else {
			cfg.DisplayName = string(cfg.InstanceID)
		}
	}
	if strings.TrimSpace(cfg.StateDir) == "" {
		if home, err := config.ResolveHomeDir(); err == nil {
			cfg.StateDir = home
		} else {
			cfg.StateDir = filepath.Join(os.TempDir(), "xocode-acp-registry")
		}
	}

	catalog := NewCatalog(CatalogOptions{
		StateDir:          cfg.StateDir,
		RegistryURL:       cfg.RegistryURL,
		AllowLoopbackHTTP: cfg.AllowLoopbackHTTP,
		HTTPClient:        cfg.HTTPClient,
		Platform:          cfg.Platform,
		Arch:              cfg.Arch,
		LinuxLibc:         cfg.LinuxLibc,
	})
	effectiveEnv := effectiveEnvironment(cfg.Env)
	authStore := NewAuthStateStore(catalog.RegistryDir(), cfg.InstanceID, cfg.Settings, effectiveEnv)
	learnedStore := NewLearnedModelOptionsStore(catalog.RegistryDir(), cfg.InstanceID, cfg.Settings)
	spec := DetectSpecialization(cfg.Settings)

	kimiHome := cfg.Env["KIMI_CODE_HOME"]
	if kimiHome == "" {
		kimiHome = os.Getenv("KIMI_CODE_HOME")
	}

	return &Adapter{
		cfg:          cfg,
		spec:         spec,
		catalog:      catalog,
		authStore:    authStore,
		authManager:  NewAuthManager(catalog, authStore),
		learnedStore: learnedStore,
		kimiHome:     kimiHome,
	}
}

func NewAdapterFromConfig(instanceID domain.ProviderInstanceID, cfg config.ProviderInstanceConfig) *Adapter {
	envCopy := cloneStringMap(cfg.Env)
	cmdPath := strings.TrimSpace(cfg.Command)
	if cmdPath == "" {
		cmdPath = strings.TrimSpace(cfg.BinaryPath)
	}
	args := append([]string(nil), cfg.Args...)
	if len(cfg.ExtraArgs) > 0 {
		args = append(args, cfg.ExtraArgs...)
	}

	source := SourceKind(optionString(cfg.Options, "source"))
	if source == "" {
		if strings.TrimSpace(cfg.AgentID) == "" && cmdPath != "" {
			source = SourceLocal
		} else {
			source = SourceRegistry
		}
	}
	distPref := DistributionPreference(optionString(cfg.Options, "distribution"))
	if distPref == "" {
		distPref = DistributionPrefAuto
	}
	regURL := optionString(cfg.Options, "registry_url", "registryUrl")
	allowHTTP := optionBool(cfg.Options, "allow_http", "allowHttp")
	enableACPMCP := optionBool(cfg.Options, "enable_acp_mcp", "enableAcpMcp")
	discoverOpts := optionBool(cfg.Options, "discover_model_options", "discoverModelOptions")

	var probeTimeout time.Duration
	if ms := optionInt(cfg.Options, "probe_timeout_ms", "probeTimeoutMs"); ms > 0 {
		probeTimeout = time.Duration(ms) * time.Millisecond
	}
	var probeGrace time.Duration
	if ms := optionInt(cfg.Options, "probe_grace_ms", "probeGraceMs"); ms > 0 {
		probeGrace = time.Duration(ms) * time.Millisecond
	}
	if kimiHome := optionString(cfg.Options, "kimi_code_home", "kimiCodeHome"); kimiHome != "" && envCopy["KIMI_CODE_HOME"] == "" {
		envCopy["KIMI_CODE_HOME"] = kimiHome
	}

	return NewAdapter(Config{
		InstanceID:  instanceID,
		DisplayName: cfg.DisplayName,
		Settings: Settings{
			Source:       source,
			Enabled:      cfg.IsEnabled(),
			AgentID:      cfg.AgentID,
			CommandPath:  cmdPath,
			CommandArgs:  args,
			AuthMethodID: cfg.AuthMethod,
			Distribution: distPref,
			CustomModels: append([]string(nil), cfg.Models...),
		},
		StateDir:          cfg.StateDir,
		RegistryURL:       regURL,
		AllowLoopbackHTTP: allowHTTP,
		Env:               envCopy,
		DefaultModel:      cfg.DefaultModel,
		Workdir:           cfg.Workdir,
		EnableACPMCP:      enableACPMCP,
		ProbeTimeout:      probeTimeout,
		ProbeGraceWindow:  probeGrace,
		DiscoverModelOpts: discoverOpts,
	})
}

func (a *Adapter) InstanceID() domain.ProviderInstanceID { return a.cfg.InstanceID }
func (a *Adapter) Driver() domain.ProviderDriverKind     { return domain.DriverACPRegistry }
func (a *Adapter) DisplayName() string                   { return a.cfg.DisplayName }
func (a *Adapter) Specialization() AgentSpecialization   { return a.spec }
func (a *Adapter) Catalog() *Catalog                     { return a.catalog }
func (a *Adapter) AuthManager() *AuthManager             { return a.authManager }
func (a *Adapter) Capabilities() domain.ProviderCapabilities {
	return BaseCapabilities(a.spec)
}

func (a *Adapter) effectiveCwd(override string) string {
	if strings.TrimSpace(override) != "" {
		return override
	}
	if strings.TrimSpace(a.cfg.Workdir) != "" {
		return a.cfg.Workdir
	}
	if cwd, err := os.Getwd(); err == nil {
		return cwd
	}
	return os.TempDir()
}

func (a *Adapter) Probe(ctx context.Context) provider.ProbeResult {
	res := provider.ProbeResult{
		InstanceID:   a.cfg.InstanceID,
		Driver:       domain.DriverACPRegistry,
		DisplayName:  a.cfg.DisplayName,
		DefaultModel: a.cfg.DefaultModel,
		Capabilities: a.Capabilities(),
	}

	if !a.cfg.Settings.Enabled {
		res.Error = "ACP Registry is disabled in settings."
		return res
	}

	inspection, err := a.catalog.Inspect(ctx, a.cfg.Settings, a.cfg.Env)
	if err != nil {
		res.Error = fmt.Sprintf("Could not inspect ACP Registry agent: %v", err)
		return res
	}
	switch inspection.Status {
	case InspectionUnconfigured:
		res.Error = "Select an ACP Registry agent or configure a local ACP executable before starting a thread."
		return res
	case InspectionNotFound:
		res.Error = fmt.Sprintf("ACP Registry does not contain agent '%s'.", inspection.AgentID)
		return res
	case InspectionUnsupported:
		res.Version = inspection.Version
		res.Error = fmt.Sprintf("ACP Registry agent '%s' has no compatible distribution for this environment.", inspection.AgentID)
		return res
	case InspectionMissingRunner:
		res.Version = inspection.Version
		if inspection.Distribution == DistributionLocal {
			res.Error = "Local ACP executable is not available on this environment's PATH."
		} else {
			res.Error = fmt.Sprintf("ACP executable '%s' is not available on this environment's PATH.", inspection.Runner)
		}
		return res
	case InspectionUnprepared:
		res.Version = inspection.Version
		res.Error = fmt.Sprintf("ACP Registry agent '%s' has not been prepared on this environment.", inspection.AgentID)
		return res
	}

	res.Installed = true
	res.Version = inspection.Version

	probeRes, probeErr := ProbeConfiguration(ctx, a.catalog, ProbeInput{
		InstanceID:          a.cfg.InstanceID,
		Settings:            a.cfg.Settings,
		Cwd:                 a.effectiveCwd(""),
		Env:                 a.cfg.Env,
		Timeout:             a.cfg.ProbeTimeout,
		GraceWindow:         a.cfg.ProbeGraceWindow,
		DiscoverModelOpts:   a.cfg.DiscoverModelOpts,
		LearnedOptionsStore: a.learnedStore,
	})
	if probeErr != nil {
		res.Available = false
		res.Error = probeErr.Error()
		return res
	}

	if a.cfg.Settings.Source == SourceLocal && probeRes.AgentVersion != "" {
		res.Version = probeRes.AgentVersion
	} else if res.Version == "" && probeRes.AgentVersion != "" {
		res.Version = probeRes.AgentVersion
	}

	models := BuildModelInfos(probeRes, a.cfg.Settings.CustomModels)
	defModel := probeRes.CurrentModelID
	if defModel == "" {
		defModel = a.cfg.DefaultModel
	}
	a.mu.Lock()
	a.lastProbe = probeRes
	a.cachedModels = models
	a.cachedDefault = defModel
	a.mu.Unlock()

	res.Available = true
	res.ExecutablePath = probeRes.ExecutablePath
	res.DefaultModel = defModel
	res.Models = models
	res.Detail = fmt.Sprintf("ACP Registry agent ready (%d models)", len(models))
	return res
}

func (a *Adapter) DiscoverModels(ctx context.Context) (provider.ModelCatalog, error) {
	a.mu.RLock()
	cached := append([]provider.ModelInfo(nil), a.cachedModels...)
	defModel := a.cachedDefault
	a.mu.RUnlock()

	if len(cached) > 0 {
		return provider.ModelCatalog{
			Models:       cached,
			DefaultModel: defModel,
			Source:       "acp_registry_cache",
		}, nil
	}

	probeRes, err := ProbeConfiguration(ctx, a.catalog, ProbeInput{
		InstanceID:          a.cfg.InstanceID,
		Settings:            a.cfg.Settings,
		Cwd:                 a.effectiveCwd(""),
		Env:                 a.cfg.Env,
		Timeout:             a.cfg.ProbeTimeout,
		GraceWindow:         a.cfg.ProbeGraceWindow,
		DiscoverModelOpts:   true,
		LearnedOptionsStore: a.learnedStore,
	})
	if err != nil {
		return provider.ModelCatalog{}, err
	}
	models := BuildModelInfos(probeRes, a.cfg.Settings.CustomModels)
	defModel = probeRes.CurrentModelID
	if defModel == "" {
		defModel = a.cfg.DefaultModel
	}

	a.mu.Lock()
	a.lastProbe = probeRes
	a.cachedModels = models
	a.cachedDefault = defModel
	a.mu.Unlock()

	return provider.ModelCatalog{
		Models:       models,
		DefaultModel: defModel,
		Source:       "acp_registry_probe",
	}, nil
}

type sessionRuntimeState struct {
	mu                      sync.RWMutex
	resolved                ResolvedAgent
	copilotRouting          *CopilotRouting
	kimiWatcher             *KimiPromptWatcher
	kimiCheck               *KimiTurnCheck
	isHermes                bool
	postSettleContinuation  bool
	deferFinalizeBackground bool
	subagentNodes           map[string]domain.NodeID
	lastCompactedSessionID  string
	foregroundWorkState     string
	unsetReasoningDefault   *acp.ConfigOptionAssignment
	emitFn                  func(provider.ProviderEvent)
	activeTurnContextFn     func() (acp.TurnContext, bool)
	sessionID               domain.ProviderSessionID
	instanceID              domain.ProviderInstanceID
}

func (st *sessionRuntimeState) subagentNodeID(nativeTaskID string) domain.NodeID {
	st.mu.Lock()
	defer st.mu.Unlock()
	if id, ok := st.subagentNodes[nativeTaskID]; ok {
		return id
	}
	id := domain.NewNodeID()
	st.subagentNodes[nativeTaskID] = id
	return id
}

func (st *sessionRuntimeState) emitSubagentUpdate(upd SubagentUpdate) {
	st.mu.RLock()
	emit := st.emitFn
	turnCtxFn := st.activeTurnContextFn
	sessID := st.sessionID
	instID := st.instanceID
	st.mu.RUnlock()
	if emit == nil {
		return
	}
	var tc acp.TurnContext
	hasTC := false
	if turnCtxFn != nil {
		tc, hasTC = turnCtxFn()
	}
	now := time.Now().UTC()
	nodeID := st.subagentNodeID(upd.NativeTaskID)
	sub := &domain.Subagent{
		ID:                 nodeID,
		Origin:             domain.SubagentOriginProviderNative,
		CreatedBy:          domain.ActorAgent,
		Driver:             domain.DriverACPRegistry,
		ProviderInstanceID: instID,
		NativeTaskRef: &domain.ProviderRef{
			Driver:   domain.DriverACPRegistry,
			NativeID: upd.NativeTaskID,
			Strength: domain.NativeRefStrong,
		},
		Prompt:    upd.Prompt,
		Title:     upd.Title,
		Model:     upd.Model,
		Status:    upd.Status,
		Result:    upd.Result,
		UpdatedAt: now,
	}
	ev := provider.ProviderEvent{
		Type:              provider.EventSubagentUpdated,
		Driver:            domain.DriverACPRegistry,
		ProviderSessionID: sessID,
		Timestamp:         now,
		Subagent:          sub,
	}
	if hasTC {
		sub.ThreadID = tc.ThreadID
		runID := tc.RunID
		ptID := tc.ProviderThreadID
		sub.RunID = &runID
		sub.ProviderThreadID = &ptID
		sub.ParentNodeID = tc.RootNodeID
		ev.ThreadID = tc.ThreadID
		ev.RunID = &runID
		ev.ProviderThreadID = &ptID
		pTurnID := tc.ProviderTurnID
		ev.ProviderTurnID = &pTurnID
	}
	emit(ev)
}

func (a *Adapter) OpenSession(ctx context.Context, input provider.OpenSessionInput) (provider.SessionHandle, error) {
	cwd := a.effectiveCwd(input.RuntimePolicy.Cwd)
	env := ApplySpecializationEnv(effectiveEnvironment(a.cfg.Env), a.spec)

	resolved, err := a.catalog.Resolve(ctx, a.cfg.Settings, cwd, env)
	if err != nil {
		return nil, &provider.AdapterError{
			Driver:              domain.DriverACPRegistry,
			Code:                "resolve_failed",
			Class:               domain.FailureClassValidationError,
			Message:             err.Error(),
			RefusedBeforePrompt: true,
			Err:                 err,
		}
	}

	st := &sessionRuntimeState{
		resolved:                resolved,
		postSettleContinuation:  a.spec.EnablePostSettleContinuation,
		deferFinalizeBackground: a.spec.DeferFinalizeForBackground,
		subagentNodes:           make(map[string]domain.NodeID),
		sessionID:               input.ProviderSessionID,
		instanceID:              a.cfg.InstanceID,
	}
	if a.spec.IsCopilot {
		st.copilotRouting = NewCopilotRouting(CopilotCallbacks{
			OnSubagentFinished: func(_, childSessID string, status domain.SubagentStatus, result string) {
				taskID := strings.TrimPrefix(childSessID, "copilot-task:")
				st.emitSubagentUpdate(SubagentUpdate{
					NativeTaskID:   taskID,
					ChildSessionID: childSessID,
					Status:         status,
					Result:         result,
				})
			},
			OnSessionCompacted: func(sessID string) {
				st.mu.Lock()
				st.lastCompactedSessionID = sessID
				st.mu.Unlock()
			},
			OnForegroundWork: func(_ string, workState string) {
				st.mu.Lock()
				st.foregroundWorkState = workState
				st.mu.Unlock()
			},
		})
		a.mu.RLock()
		if a.lastProbe != nil {
			for _, desc := range a.lastProbe.ConfigOptions {
				if desc.Kind == provider.ModelOptionSelect && desc.Role == "reasoning" && desc.CurrentValue != "" {
					st.unsetReasoningDefault = &acp.ConfigOptionAssignment{ID: desc.ID, Value: desc.CurrentValue}
					break
				}
			}
		}
		a.mu.RUnlock()
	}
	if a.spec.IsKimi {
		st.kimiWatcher = NewKimiPromptWatcher(a.kimiHome)
	}

	flavor := a.buildFlavor(st)
	acpCfg := acp.Config{
		InstanceID:     a.cfg.InstanceID,
		DisplayName:    a.cfg.DisplayName,
		Command:        resolved.Spawn.Command,
		Args:           append([]string(nil), resolved.Spawn.Args...),
		Env:            cloneStringMap(resolved.Spawn.Env),
		DefaultModel:   a.cfg.DefaultModel,
		Models:         append([]string(nil), a.cfg.Settings.CustomModels...),
		Workdir:        cwd,
		EnableClientFS: true,
	}

	innerAdapter := acp.NewFlavorAdapter(acpCfg, flavor)
	handle, err := innerAdapter.OpenSession(ctx, input)
	if err != nil {
		if resolved.RuntimeTempDir != "" {
			_ = os.RemoveAll(resolved.RuntimeTempDir)
		}
		return nil, err
	}
	innerSession, ok := handle.(*acp.Session)
	if !ok {
		return handle, nil
	}
	st.mu.Lock()
	st.emitFn = innerSession.Emit
	st.activeTurnContextFn = innerSession.ActiveTurnContext
	st.mu.Unlock()

	sess := &Session{
		adapter: a,
		inner:   innerSession,
		state:   st,
		events:  make(chan provider.ProviderEvent, 256),
		done:    make(chan struct{}),
	}
	go sess.forwardEvents()
	return sess, nil
}

func (a *Adapter) buildFlavor(st *sessionRuntimeState) acp.Flavor {
	clientInfo := defaultClientInfo()
	baseCaps := BaseCapabilities(a.spec)

	clientCaps := &acp.ClientCapabilities{
		FS: &acp.ClientFSCapabilities{
			ReadTextFile:  true,
			WriteTextFile: true,
		},
		Terminal: a.spec.AllowTerminalCapability,
		Elicitation: &acp.ClientElicitationCapabilities{
			Form: map[string]any{},
			URL:  map[string]any{},
		},
		Meta: a.spec.ClientCapabilitiesMeta,
	}

	var extractForm func(acp.CreateElicitationRequest) *acp.ElicitationQuestionForm
	switch {
	case a.spec.IsDroid:
		extractForm = ExtractDroidElicitationForm
	case a.spec.IsOmp:
		extractForm = ExtractOmpElicitationForm
	case a.spec.IsOpenCode:
		extractForm = ExtractOpenCodeElicitationForm
	}

	var answerablePerm func(acp.RequestPermissionRequest) []acp.PermissionOption
	if a.spec.IsDevin {
		answerablePerm = DevinAnswerablePermissionOptions
	}

	var normalizeTool func(*acp.ToolCallState, *acp.SessionUpdateEnvelope) *acp.ToolCallState
	if a.spec.IsDevin {
		normalizeTool = NormalizeDevinToolCall
	}

	preferHTTP := a.spec.PreferHTTPMCP
	enableACPMCP := a.spec.EnableACPMCP || a.cfg.EnableACPMCP

	agentIDForErrors := a.cfg.Settings.AgentID
	if a.spec.IsMistralVibe {
		agentIDForErrors = "mistral-vibe"
	}

	return acp.Flavor{
		DriverKind:              domain.DriverACPRegistry,
		Capabilities:            &baseCaps,
		ClientInfo:              &clientInfo,
		ClientCapabilities:      clientCaps,
		AllowTerminalCapability: a.spec.AllowTerminalCapability,
		BuildCapabilities: func(base domain.ProviderCapabilities, _ acp.AgentCapabilities, initResp *acp.InitializeResponse) domain.ProviderCapabilities {
			caps := base
			if a.spec.IsCopilot {
				caps.Turns.SupportsSteeringByInterruptRestart = false
			}
			if a.spec.IsClaude || a.spec.IsCopilot || a.spec.IsDevin {
				caps.Subagents.SupportsSubagents = true
			}
			return caps
		},
		BuildSpawnSpec: func(_ context.Context, _ acp.Config, openInput provider.OpenSessionInput) (acp.ProcessSpec, error) {
			spec := st.resolved.Spawn
			if openInput.RuntimePolicy.Cwd != "" {
				spec.Cwd = openInput.RuntimePolicy.Cwd
			}
			return spec, nil
		},
		OnInitializeResult: func(ctx context.Context, resp *acp.InitializeResponse) error {
			if IsHermesAgent(resp) {
				st.mu.Lock()
				st.isHermes = true
				st.postSettleContinuation = true
				st.deferFinalizeBackground = true
				st.mu.Unlock()
			}
			return nil
		},
		AuthenticateEagerly:         a.spec.AuthenticateEagerly,
		AuthMethod:                  a.cfg.Settings.AuthMethodID,
		ResumeMethod:                a.spec.ResumeMethod,
		CancelBehavior:              a.spec.CancelBehavior,
		AlwaysSetModel:              a.spec.AlwaysSetModel,
		CustomModels:                append([]string(nil), a.cfg.Settings.CustomModels...),
		UseClientPolicy:             true,
		AnswerablePermissionOptions: answerablePerm,
		ExtractElicitationForm:      extractForm,
		OnExtNotification: func(s *acp.Session, method string, params json.RawMessage) bool {
			if st.copilotRouting != nil && st.copilotRouting.HandleExtNotification(method, params) {
				return true
			}
			if a.spec.IsMistralVibe && method == MistralVibeRetryingExt {
				if _, failure, ok := ParseMistralVibeRetryingNotification(params); ok && failure != nil {
					now := time.Now().UTC()
					ev := provider.ProviderEvent{
						Type:              provider.EventTurnUpdated,
						Driver:            domain.DriverACPRegistry,
						ProviderSessionID: s.SessionID(),
						Timestamp:         now,
						Failure:           failure,
						Retry:             &domain.ProviderRetry{Attempt: 1},
					}
					if tc, ok := s.ActiveTurnContext(); ok {
						runID := tc.RunID
						ptID := tc.ProviderThreadID
						pTurnID := tc.ProviderTurnID
						ev.ThreadID = tc.ThreadID
						ev.RunID = &runID
						ev.ProviderThreadID = &ptID
						ev.ProviderTurnID = &pTurnID
					}
					s.Emit(ev)
				}
				return true
			}
			return false
		},
		TransformSessionUpdate: func(notif acp.SessionNotification, upd *acp.SessionUpdateEnvelope) (acp.SessionNotification, *acp.SessionUpdateEnvelope) {
			if st.copilotRouting != nil {
				notif, upd = st.copilotRouting.TransformSessionUpdate(notif, upd)
			}
			if a.spec.IsDevin {
				notif, upd = NormalizeDevinSessionUpdate(notif, upd)
			}
			if a.spec.IsClaude {
				if subEv := ExtractClaudeSubagentSessionEvent(notif, upd); subEv != nil {
					if subEv.Type == "state" {
						st.emitSubagentUpdate(SubagentUpdate{
							NativeTaskID:   subEv.ChildSessionID,
							ChildSessionID: subEv.ChildSessionID,
							Status:         subEv.Status,
							Result:         subEv.Result,
						})
					} else if subEv.Type == "delegation" {
						st.emitSubagentUpdate(SubagentUpdate{
							NativeTaskID:   subEv.DelegationID,
							ChildSessionID: subEv.ChildSessionID,
							Prompt:         subEv.Prompt,
							Status:         domain.SubagentStatusRunning,
						})
					}
				}
			}
			return notif, upd
		},
		NormalizeToolCall: normalizeTool,
		OnToolCall: func(_ *acp.Session, state *acp.ToolCallState, upd *acp.SessionUpdateEnvelope) bool {
			if state == nil {
				return false
			}
			if a.spec.IsClaude {
				if IsClaudeProvisionalSubagentTool(*state) {
					return false
				}
				var meta map[string]any
				if upd != nil {
					meta = upd.Meta
				}
				if sub := ExtractClaudeSubagentUpdate(*state, meta); sub != nil {
					st.emitSubagentUpdate(*sub)
				}
			}
			if a.spec.IsCopilot {
				if sub := ExtractCopilotSubagentUpdate(*state); sub != nil {
					st.emitSubagentUpdate(*sub)
				}
			}
			if a.spec.IsDevin && upd != nil {
				if sub := ExtractDevinSubagentUpdate(upd.Meta); sub != nil {
					st.emitSubagentUpdate(*sub)
				}
			}
			return false
		},
		RollbackByFreshSession: true,
		PreferHTTPMCP:          preferHTTP,
		EnableACPMCP:           enableACPMCP,
		BuildMCPServers: func(tools *provider.ToolServer, agentCaps acp.AgentCapabilities) []acp.MCPServer {
			return BuildMCPServers(tools, agentCaps, preferHTTP, enableACPMCP)
		},
		SessionConfigForPolicy: func(_ provider.RuntimePolicy) []acp.ConfigOptionAssignment {
			if a.spec.IsCopilot {
				st.mu.RLock()
				def := st.unsetReasoningDefault
				st.mu.RUnlock()
				if def != nil {
					return []acp.ConfigOptionAssignment{*def}
				}
			}
			return nil
		},
		CompactThread: func(ctx context.Context, s *acp.Session, pt domain.ProviderThread) error {
			return compactViaAdvertisedCommand(ctx, s, pt)
		},
		UseTextCoalescer:          true,
		TextDeltaCoalesceInterval: 50 * time.Millisecond,
		SupportsImagePrompts:      true,
		ClassifyError: func(err error, beforePrompt bool) *provider.AdapterError {
			return ClassifyPromptFailure(agentIDForErrors, err, beforePrompt)
		},
	}
}

func compactViaAdvertisedCommand(ctx context.Context, s *acp.Session, pt domain.ProviderThread) error {
	client := s.Client()
	if client == nil {
		return provider.ErrUnsupported
	}
	hasCompact := false
	for _, cmd := range client.AvailableCommands() {
		name := strings.TrimPrefix(strings.TrimSpace(cmd.Name), "/")
		if strings.EqualFold(name, "compact") {
			hasCompact = true
			break
		}
	}
	if !hasCompact {
		return &provider.AdapterError{
			Driver:  domain.DriverACPRegistry,
			Class:   domain.FailureClassValidationError,
			Message: "ACP agent does not advertise a /compact command",
			Err:     provider.ErrUnsupported,
		}
	}
	nativeID := s.NativeSessionID()
	if pt.NativeThreadRef != nil && pt.NativeThreadRef.NativeID != "" {
		nativeID = pt.NativeThreadRef.NativeID
	}
	if nativeID == "" {
		return provider.ErrUnsupported
	}
	_, err := client.Prompt(ctx, nativeID, []acp.ContentBlock{{Type: "text", Text: "/compact"}})
	return err
}

type Session struct {
	adapter *Adapter
	inner   *acp.Session
	state   *sessionRuntimeState

	events    chan provider.ProviderEvent
	done      chan struct{}
	closeOnce sync.Once
}

func (s *Session) forwardEvents() {
	defer close(s.events)
	defer close(s.done)

	for ev := range s.inner.Events() {
		if ev.Type == provider.EventTurnTerminal && ev.TerminalStatus == domain.RunStatusCompleted && s.adapter.spec.IsKimi {
			s.state.mu.Lock()
			check := s.state.kimiCheck
			s.state.kimiCheck = nil
			s.state.mu.Unlock()
			if check != nil {
				if failure := check.Check(context.Background(), acp.StopReasonEndTurn); failure != nil {
					ev.TerminalStatus = domain.RunStatusFailed
					ev.Failure = failure
					ev.ThreadDisposition = provider.ThreadDispositionReusable
				}
			}
		}
		s.events <- ev
	}
}

func (s *Session) SessionID() domain.ProviderSessionID   { return s.inner.SessionID() }
func (s *Session) InstanceID() domain.ProviderInstanceID { return s.inner.InstanceID() }
func (s *Session) Driver() domain.ProviderDriverKind     { return domain.DriverACPRegistry }
func (s *Session) ProviderSession() domain.ProviderSession {
	return s.inner.ProviderSession()
}
func (s *Session) Events() <-chan provider.ProviderEvent { return s.events }
func (s *Session) IsHermes() bool {
	s.state.mu.RLock()
	defer s.state.mu.RUnlock()
	return s.state.isHermes
}

func (s *Session) EnsureThread(ctx context.Context, input provider.EnsureThreadInput) (domain.ProviderThread, error) {
	pt, err := s.inner.EnsureThread(ctx, input)
	if err == nil {
		s.recordLiveOptions()
	}
	return pt, err
}

func (s *Session) ResumeThread(ctx context.Context, input provider.ResumeThreadInput) (domain.ProviderThread, error) {
	pt, err := s.inner.ResumeThread(ctx, input)
	if err == nil {
		s.recordLiveOptions()
	}
	return pt, err
}

func (s *Session) StartTurn(ctx context.Context, input provider.StartTurnInput) error {
	if s.state.kimiWatcher != nil {
		nativeID := s.inner.NativeSessionID()
		if input.ProviderThread.NativeThreadRef != nil && input.ProviderThread.NativeThreadRef.NativeID != "" {
			nativeID = input.ProviderThread.NativeThreadRef.NativeID
		}
		s.state.mu.Lock()
		s.state.kimiCheck = s.state.kimiWatcher.BeginTurn(nativeID)
		s.state.mu.Unlock()
	}
	return s.inner.StartTurn(ctx, input)
}

func (s *Session) SteerTurn(ctx context.Context, input provider.SteerTurnInput) error {
	return s.inner.SteerTurn(ctx, input)
}

func (s *Session) InterruptTurn(ctx context.Context, input provider.InterruptTurnInput) error {
	return s.inner.InterruptTurn(ctx, input)
}

func (s *Session) RespondToRuntimeRequest(ctx context.Context, input provider.RespondToRequestInput) error {
	return s.inner.RespondToRuntimeRequest(ctx, input)
}

func (s *Session) RollbackThread(ctx context.Context, input provider.RollbackThreadInput) (provider.ThreadSnapshot, error) {
	return s.inner.RollbackThread(ctx, input)
}

func (s *Session) ForkThread(ctx context.Context, input provider.ForkThreadInput) (domain.ProviderThread, error) {
	return s.inner.ForkThread(ctx, input)
}

func (s *Session) ReadThreadSnapshot(ctx context.Context, pt domain.ProviderThread) (provider.ThreadSnapshot, error) {
	return s.inner.ReadThreadSnapshot(ctx, pt)
}

func (s *Session) ApplyModelSelection(ctx context.Context, selection domain.ModelSelection) error {
	err := s.inner.ApplyModelSelection(ctx, selection)
	if err == nil {
		s.recordLiveOptions()
	}
	return err
}

func (s *Session) CompactThread(ctx context.Context, pt domain.ProviderThread) error {
	return s.inner.CompactThread(ctx, pt)
}

func (s *Session) Close(ctx context.Context) error {
	var err error
	s.closeOnce.Do(func() {
		err = s.inner.Close(ctx)
		if s.state.resolved.RuntimeTempDir != "" {
			_ = os.RemoveAll(s.state.resolved.RuntimeTempDir)
		}
	})
	return err
}

func (s *Session) recordLiveOptions() {
	client := s.inner.Client()
	if client == nil || s.adapter.learnedStore == nil {
		return
	}
	var modelState *probeModelStateWire
	if ms := client.CurrentModels(); ms != nil {
		avail := make([]probeModelWire, 0, len(ms.AvailableModels))
		for _, m := range ms.AvailableModels {
			avail = append(avail, probeModelWire{
				ModelID:     m.ModelID,
				Name:        m.Name,
				Description: m.Description,
			})
		}
		modelState = &probeModelStateWire{
			CurrentModelID:  ms.CurrentModelID,
			AvailableModels: avail,
		}
	}
	live := NormalizeLiveConfiguration(client.CurrentConfigOptions(), client.CurrentModes(), modelState)
	if resp := client.InitializeResponse(); resp != nil && resp.AgentInfo != nil && resp.AgentInfo.Version != "" {
		s.adapter.learnedStore.SetVersion(resp.AgentInfo.Version)
	}
	if modelID, opts, ok := CurrentModelSpecificOptions(live); ok {
		s.adapter.learnedStore.Learn(modelID, opts, "live")
	}
}

func optionString(opts map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := opts[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func optionBool(opts map[string]any, keys ...string) bool {
	for _, k := range keys {
		if v, ok := opts[k].(bool); ok {
			return v
		}
	}
	return false
}

func optionInt(opts map[string]any, keys ...string) int {
	for _, k := range keys {
		switch v := opts[k].(type) {
		case int:
			return v
		case int64:
			return int(v)
		case float64:
			return int(v)
		}
	}
	return 0
}
