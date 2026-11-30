package antigravity

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/acp"
)

const (
	DefaultClientName    = "t3-code"
	DefaultClientTitle   = "T3 Code"
	DefaultClientVersion = "0.1.13"
)

var (
	_ provider.ProviderAdapter      = (*Adapter)(nil)
	_ provider.ModelDiscoverer      = (*Adapter)(nil)
	_ provider.CompatibilityChecker = (*Adapter)(nil)
	_ provider.SessionHandle        = (*Session)(nil)
	_ provider.ModelApplier         = (*Session)(nil)
	_ provider.ThreadCompactor      = (*Session)(nil)
)

type Config struct {
	InstanceID           domain.ProviderInstanceID
	DisplayName          string
	BinaryPath           string
	StateDir             string
	UserHome             string
	Auth                 AuthConfig
	Workdir              string
	Env                  map[string]string
	DefaultModel         string
	Models               []string
	AttachmentsDir       string
	SystemPromptAppend   string
	BrowserHelperCommand string
	SkipBrowserPreflight bool
	Platform             string
	Arch                 string
}

type Adapter struct {
	cfg Config

	mu             sync.RWMutex
	cachedVersion  string
	rejectedVer    string
	rejectedPath   string
	cachedModels   []provider.ModelInfo
	cachedDefault  string
	advertisesAuto bool
}

func defaultClientInfo() acp.Implementation {
	title := DefaultClientTitle
	return acp.Implementation{
		Name:    DefaultClientName,
		Title:   &title,
		Version: DefaultClientVersion,
	}
}

func Capabilities(advertisesAuto bool) domain.ProviderCapabilities {
	caps := acp.DefaultV2Capabilities()
	caps.Sessions.SupportsModelSwitchInSession = true
	caps.Sessions.SupportsRuntimeModeSwitchInSession = true
	caps.Tools.SupportsMCPTools = true
	caps.Tools.SupportsBackgroundWait = true
	caps.Subagents.SupportsSubagents = true
	caps.Threads.CanRollbackThread = true
	caps.Checkpointing.ProviderCanRollbackConversation = false
	caps.Checkpointing.ProviderRollbackReturnsSnapshot = true
	modes := []domain.RuntimeMode{
		domain.RuntimeModeApprovalRequired,
		domain.RuntimeModeAutoAcceptEdits,
		domain.RuntimeModeFullAccess,
	}
	if advertisesAuto {
		modes = []domain.RuntimeMode{
			domain.RuntimeModeApprovalRequired,
			domain.RuntimeModeAutoAcceptEdits,
			domain.RuntimeModeAuto,
			domain.RuntimeModeFullAccess,
		}
	}
	caps.RuntimePolicy.SupportedRuntimeModes = modes
	return caps
}

func NewAdapter(cfg Config) *Adapter {
	if cfg.InstanceID == "" {
		cfg.InstanceID = domain.DefaultInstanceIDForDriver(domain.DriverAntigravity)
	}
	if strings.TrimSpace(cfg.DisplayName) == "" {
		cfg.DisplayName = "Antigravity"
	}
	cfg.Auth = normalizeAuthConfig(cfg.Auth)
	if cfg.Platform == "" {
		cfg.Platform = runtime.GOOS
	}
	if cfg.Arch == "" {
		cfg.Arch = runtime.GOARCH
	}
	return &Adapter{cfg: cfg}
}

func NewAdapterFromConfig(instanceID domain.ProviderInstanceID, cfg config.ProviderInstanceConfig) *Adapter {
	envCopy := make(map[string]string, len(cfg.Env))
	for k, v := range cfg.Env {
		envCopy[k] = v
	}
	binPath := strings.TrimSpace(cfg.BinaryPath)
	if binPath == "" {
		binPath = strings.TrimSpace(cfg.Command)
	}
	return NewAdapter(Config{
		InstanceID:  instanceID,
		DisplayName: cfg.DisplayName,
		BinaryPath:  binPath,
		StateDir:    cfg.StateDir,
		Auth: AuthConfig{
			AuthMethod:  AuthMethod(cfg.AuthMethod),
			APIKey:      cfg.APIKey,
			GCPProject:  cfg.GCPProject,
			GCPLocation: cfg.GCPLocation,
		},
		Workdir:      cfg.Workdir,
		Env:          envCopy,
		DefaultModel: cfg.DefaultModel,
		Models:       append([]string(nil), cfg.Models...),
	})
}

func (a *Adapter) InstanceID() domain.ProviderInstanceID { return a.cfg.InstanceID }
func (a *Adapter) Driver() domain.ProviderDriverKind     { return domain.DriverAntigravity }
func (a *Adapter) DisplayName() string                   { return a.cfg.DisplayName }
func (a *Adapter) ChecksVersionAtHandshake() bool        { return true }

func (a *Adapter) Capabilities() domain.ProviderCapabilities {
	a.mu.RLock()
	auto := a.advertisesAuto
	a.mu.RUnlock()
	return Capabilities(auto)
}

func (a *Adapter) effectiveStateDir() string {
	if strings.TrimSpace(a.cfg.StateDir) != "" {
		return a.cfg.StateDir
	}
	if home, err := config.ResolveHomeDir(); err == nil {
		return home
	}
	return filepath.Join(os.TempDir(), "xocode-antigravity")
}

func (a *Adapter) effectiveEnv() map[string]string {
	return mergeEnvMaps(currentProcessEnv(), a.cfg.Env)
}

// Probe NEVER spawns agy (PyInstaller unpacks ~1 GB per launch).
func (a *Adapter) Probe(_ context.Context) provider.ProbeResult {
	a.mu.RLock()
	cachedVer := a.cachedVersion
	rejectedVer := a.rejectedVer
	rejectedPath := a.rejectedPath
	models := append([]provider.ModelInfo(nil), a.cachedModels...)
	defModel := a.cachedDefault
	auto := a.advertisesAuto
	a.mu.RUnlock()

	if defModel == "" {
		defModel = a.cfg.DefaultModel
	}
	if len(models) == 0 && len(a.cfg.Models) > 0 {
		models = make([]provider.ModelInfo, 0, len(a.cfg.Models))
		for _, id := range a.cfg.Models {
			if strings.TrimSpace(id) != "" {
				models = append(models, provider.ModelInfo{ID: id, DisplayName: id})
			}
		}
	}

	res := provider.ProbeResult{
		InstanceID:   a.cfg.InstanceID,
		Driver:       domain.DriverAntigravity,
		DisplayName:  a.cfg.DisplayName,
		DefaultModel: defModel,
		Models:       models,
		Capabilities: Capabilities(auto),
	}

	if issue := AuthConfigIssue(a.cfg.Auth); issue != "" {
		res.Error = issue
		return res
	}

	execInfo, err := ResolveExecutable(a.cfg.BinaryPath, a.effectiveStateDir(), a.effectiveEnv(), a.cfg.Platform, a.cfg.Arch)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.Installed = true
	res.ExecutablePath = execInfo.ExecutablePath

	knownVer := execInfo.Version
	if knownVer == "" {
		if rejectedVer != "" && rejectedPath == execInfo.ExecutablePath {
			knownVer = rejectedVer
		} else {
			knownVer = cachedVer
		}
	}
	res.Version = knownVer

	if knownVer != "" {
		res.Compatibility = provider.ResolveCompatibility(domain.DriverAntigravity, knownVer)
		if refused := CheckVersionIncompatibility(knownVer, execInfo.Source, execInfo.ExecutablePath); refused != nil {
			res.Available = false
			res.Error = refused.Message
			return res
		}
	}

	res.Available = true
	res.Detail = "Antigravity ACP binary resolved without spawning"
	return res
}

func (a *Adapter) DiscoverModels(_ context.Context) (provider.ModelCatalog, error) {
	a.mu.RLock()
	models := append([]provider.ModelInfo(nil), a.cachedModels...)
	defModel := a.cachedDefault
	a.mu.RUnlock()
	if defModel == "" {
		defModel = a.cfg.DefaultModel
	}
	return provider.ModelCatalog{
		Models:       models,
		DefaultModel: defModel,
		Source:       "antigravity_session_cache",
	}, nil
}

func (a *Adapter) recordHandshakeVersion(execPath, version string, rejected bool) {
	if strings.TrimSpace(version) == "" {
		return
	}
	a.mu.Lock()
	if rejected {
		a.rejectedVer = version
		a.rejectedPath = execPath
	} else {
		a.cachedVersion = version
		if a.rejectedPath == execPath {
			a.rejectedVer = ""
			a.rejectedPath = ""
		}
	}
	a.mu.Unlock()
}

func (a *Adapter) recordSessionState(client *acp.Client) {
	if client == nil {
		return
	}
	modes := client.CurrentModes()
	hasAuto := false
	if modes != nil {
		for _, m := range modes.AvailableModes {
			if m.ID == "auto" {
				hasAuto = true
				break
			}
		}
	}
	cfgOpts := client.CurrentConfigOptions()
	modelChoices := ModelOptions(cfgOpts)
	thinking := ThinkingConfig(cfgOpts)

	var currentModel string
	for _, opt := range cfgOpts {
		if opt.EffectiveID() == "model" || opt.Category == "model" {
			currentModel = opt.CurrentStringValue()
			break
		}
	}
	if currentModel == "" {
		if ms := client.CurrentModels(); ms != nil {
			currentModel = ms.CurrentModelID
		}
	}

	var models []provider.ModelInfo
	if len(modelChoices) > 0 {
		var thinkingDesc []provider.ModelOptionDescriptor
		if thinking != nil {
			thinkingDesc = acp.ProviderOptionDescriptors([]acp.SessionConfigOption{*thinking}, nil)
		}
		seenNames := make(map[string]struct{}, len(modelChoices))
		for _, ch := range modelChoices {
			name := strings.TrimSpace(ch.Name)
			if name == "" {
				name = ch.Value
			}
			if _, dup := seenNames[name]; dup {
				name = fmt.Sprintf("%s (%s)", name, ch.Value)
			}
			seenNames[name] = struct{}{}
			info := provider.ModelInfo{
				ID:          ch.Value,
				DisplayName: name,
				IsDefault:   ch.Value == currentModel,
			}
			if ch.Value == currentModel && len(thinkingDesc) > 0 {
				info.Options = thinkingDesc
				info.SupportsReasoning = true
			}
			models = append(models, info)
		}
	}

	a.mu.Lock()
	a.advertisesAuto = hasAuto
	if len(models) > 0 {
		a.cachedModels = models
	}
	if currentModel != "" {
		a.cachedDefault = currentModel
	}
	a.mu.Unlock()
}

type sessionState struct {
	mu          sync.RWMutex
	exec        ResolvedExecutable
	profile     Profile
	readRepair  *ReadRepair
	updateSteps *UpdateStepsTracker
	stderrObs   *StderrAuthObserver
	client      *acp.Client
	modes       *acp.SessionModeState
	activeWatch *PromptOutcomeWatcher
}

func (st *sessionState) setClient(c *acp.Client) {
	st.mu.Lock()
	st.client = c
	st.mu.Unlock()
}

func (st *sessionState) getClient() *acp.Client {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.client
}

func (st *sessionState) setModes(modes *acp.SessionModeState) {
	st.mu.Lock()
	st.modes = modes
	st.mu.Unlock()
}

func (st *sessionState) getModes() *acp.SessionModeState {
	st.mu.RLock()
	modes := st.modes
	c := st.client
	st.mu.RUnlock()
	if modes != nil {
		return modes
	}
	if c != nil {
		return c.CurrentModes()
	}
	return nil
}

func (st *sessionState) setWatcher(w *PromptOutcomeWatcher) {
	st.mu.Lock()
	st.activeWatch = w
	st.mu.Unlock()
}

func (st *sessionState) takeWatcher() *PromptOutcomeWatcher {
	st.mu.Lock()
	w := st.activeWatch
	st.activeWatch = nil
	st.mu.Unlock()
	return w
}

func (a *Adapter) OpenSession(ctx context.Context, input provider.OpenSessionInput) (provider.SessionHandle, error) {
	if issue := AuthConfigIssue(a.cfg.Auth); issue != "" {
		return nil, &provider.AdapterError{
			Driver:              domain.DriverAntigravity,
			Code:                "invalid_auth_config",
			Class:               domain.FailureClassValidationError,
			Message:             issue,
			RefusedBeforePrompt: true,
		}
	}

	baseEnv := a.effectiveEnv()
	execInfo, err := ResolveExecutable(a.cfg.BinaryPath, a.effectiveStateDir(), baseEnv, a.cfg.Platform, a.cfg.Arch)
	if err != nil {
		return nil, &provider.AdapterError{
			Driver:              domain.DriverAntigravity,
			Code:                "executable_not_found",
			Class:               domain.FailureClassValidationError,
			Message:             err.Error(),
			RefusedBeforePrompt: true,
			Err:                 err,
		}
	}

	dirs := ResolveInstanceDirectories(a.effectiveStateDir(), a.cfg.InstanceID)
	profile, err := PrepareProfile(ctx, ProfileInput{
		ProfileDirectory:     dirs.Profile,
		BaseEnv:              baseEnv,
		Platform:             a.cfg.Platform,
		Auth:                 a.cfg.Auth,
		UserHome:             a.cfg.UserHome,
		BrowserHelperCommand: a.cfg.BrowserHelperCommand,
		SkipBrowserPreflight: a.cfg.SkipBrowserPreflight,
	})
	if err != nil {
		return nil, &provider.AdapterError{
			Driver:              domain.DriverAntigravity,
			Code:                "profile_setup_failed",
			Class:               domain.FailureClassTransportError,
			Message:             err.Error(),
			RefusedBeforePrompt: true,
			Err:                 err,
		}
	}

	state := &sessionState{
		exec:        execInfo,
		profile:     profile,
		readRepair:  NewReadRepair(),
		updateSteps: NewUpdateStepsTracker(),
		stderrObs:   NewStderrAuthObserver(nil, nil),
	}

	flavor := a.buildFlavor(state, baseEnv)
	acpCfg := acp.Config{
		InstanceID:     a.cfg.InstanceID,
		DisplayName:    a.cfg.DisplayName,
		Command:        execInfo.ExecutablePath,
		DefaultModel:   a.cfg.DefaultModel,
		Models:         append([]string(nil), a.cfg.Models...),
		Workdir:        a.cfg.Workdir,
		EnableClientFS: true,
	}
	innerAdapter := acp.NewFlavorAdapter(acpCfg, flavor)
	handle, err := innerAdapter.OpenSession(ctx, input)
	if err != nil {
		return nil, err
	}
	innerSession, ok := handle.(*acp.Session)
	if !ok {
		return handle, nil
	}
	state.setClient(innerSession.Client())

	sess := &Session{
		adapter: a,
		inner:   innerSession,
		state:   state,
		events:  make(chan provider.ProviderEvent, 256),
		done:    make(chan struct{}),
	}
	go sess.forwardEvents()
	return sess, nil
}

func (a *Adapter) buildFlavor(state *sessionState, baseEnv map[string]string) acp.Flavor {
	clientInfo := defaultClientInfo()
	baseCaps := Capabilities(false)

	return acp.Flavor{
		DriverKind:   domain.DriverAntigravity,
		Capabilities: &baseCaps,
		BuildCapabilities: func(base domain.ProviderCapabilities, _ acp.AgentCapabilities, initResp *acp.InitializeResponse) domain.ProviderCapabilities {
			modes := state.getModes()
			hasAuto := false
			if modes != nil {
				for _, m := range modes.AvailableModes {
					if m.ID == "auto" {
						hasAuto = true
						break
					}
				}
			}
			caps := Capabilities(hasAuto)
			caps.Turns.SupportsNativeResume = base.Turns.SupportsNativeResume
			caps.Threads.CanForkThread = base.Threads.CanForkThread
			if initResp != nil && SteersWithPrompt(initResp) {
				caps.Turns.SupportsActiveSteering = true
			}
			return caps
		},
		ClientInfo: &clientInfo,
		ClientCapabilities: &acp.ClientCapabilities{
			FS: &acp.ClientFSCapabilities{
				ReadTextFile:  true,
				WriteTextFile: false,
			},
			Terminal: false,
			Elicitation: &acp.ClientElicitationCapabilities{
				Form: map[string]any{},
			},
		},
		AllowTerminalCapability:  false,
		ChecksVersionAtHandshake: true,
		BuildSpawnSpec: func(_ context.Context, _ acp.Config, openInput provider.OpenSessionInput) (acp.ProcessSpec, error) {
			cwd := openInput.RuntimePolicy.Cwd
			if cwd == "" {
				cwd = a.cfg.Workdir
			}
			spec := BuildSpawnSpec(state.exec.ExecutablePath, state.profile, cwd, baseEnv, a.cfg.Auth)
			spec.OnStderr = state.stderrObs.Feed
			spec.OnStdoutLine = interceptAntigravityStdoutLine
			return spec, nil
		},
		OnInitializeResult: func(_ context.Context, resp *acp.InitializeResponse) error {
			err := ValidateInitializeResponse(resp, state.exec.Source, state.exec.ExecutablePath)
			if resp != nil && resp.AgentInfo != nil && resp.AgentInfo.Version != "" {
				a.recordHandshakeVersion(state.exec.ExecutablePath, resp.AgentInfo.Version, err != nil)
			}
			return err
		},
		AuthenticateEagerly: true,
		AuthMethod:          string(a.cfg.Auth.AuthMethod),
		ResumeMethod:        acp.ResumeMethodResume,
		CancelBehavior:      acp.CancelBehaviorWaitForPrompt,
		SteersWithPrompt:    SteersWithPrompt,
		BuildSessionMeta: func(initResp *acp.InitializeResponse, _ provider.RuntimePolicy, _ bool) map[string]any {
			return SessionMeta(initResp, a.cfg.SystemPromptAppend)
		},
		MapModeToWire: func(policy provider.RuntimePolicy) string {
			return SessionMode(PermissionMode(policy.RuntimeMode), state.getModes())
		},
		ApplyModelSelection: func(ctx context.Context, s *acp.Session, nativeSessionID string, sel domain.ModelSelection) error {
			return a.applyModelSelection(ctx, s, nativeSessionID, sel)
		},
		UseClientPolicy:       true,
		PermissionDisposition: PermissionDisposition,
		OnPermission: func(ctx context.Context, s *acp.Session, req acp.RequestPermissionRequest) (acp.RequestPermissionResponse, bool, *acp.RPCError) {
			return handleAntigravityPermission(ctx, s, req)
		},
		ExtractElicitationForm: ExtractElicitationForm,
		TransformSessionUpdate: func(notif acp.SessionNotification, upd *acp.SessionUpdateEnvelope) (acp.SessionNotification, *acp.SessionUpdateEnvelope) {
			if upd == nil {
				return notif, nil
			}
			if upd.SessionUpdate == "tool_call" || upd.SessionUpdate == "tool_call_update" {
				if stripped := StripT3MCPToolSummary(upd); stripped != nil {
					cp := *upd
					cp.RawInput = stripped
					upd = &cp
				}
			}
			notif, upd = state.readRepair.Repair(notif, upd)
			notif, upd = state.updateSteps.Transform(notif, upd)
			return notif, upd
		},
		NormalizeToolCall:         NormalizeToolCall,
		RollbackByFreshSession:    true,
		PreferHTTPMCP:             true,
		BuildMCPServers:           buildAntigravityMCPServers,
		UseTextCoalescer:          true,
		TextDeltaCoalesceInterval: 50 * time.Millisecond,
		SupportsImagePrompts:      true,
		PromptInactivityTimeout:   15 * time.Minute,
		ClassifyError:             classifyAntigravityError,
		OnStderr:                  state.stderrObs.Feed,
	}
}

func buildAntigravityMCPServers(tools *provider.ToolServer, agentCaps acp.AgentCapabilities) []acp.MCPServer {
	if tools == nil {
		return []acp.MCPServer{}
	}
	if tools.URL != "" && (agentCaps.MCPCapabilities == nil || agentCaps.MCPCapabilities.HTTP || len(tools.Bridge) == 0) {
		srv := acp.MCPServer{
			Type: "http",
			Name: T3MCPServerName,
			URL:  tools.URL,
		}
		if tools.Token != "" {
			srv.Headers = []acp.HTTPHeader{{
				Name:  "Authorization",
				Value: "Bearer " + tools.Token,
			}}
		}
		return []acp.MCPServer{srv}
	}
	if len(tools.Bridge) == 0 {
		return []acp.MCPServer{}
	}
	return []acp.MCPServer{{
		Name:    T3MCPServerName,
		Command: tools.Bridge[0],
		Args:    tools.Bridge[1:],
		Env: []acp.EnvVariable{
			{Name: provider.ToolServerURLEnv, Value: tools.URL},
			{Name: provider.ToolServerTokenEnv, Value: tools.Token},
		},
	}}
}

func handleAntigravityPermission(
	ctx context.Context,
	s *acp.Session,
	req acp.RequestPermissionRequest,
) (acp.RequestPermissionResponse, bool, *acp.RPCError) {
	if question := ExtractUserInputQuestion(req); question != nil {
		answers, status, err := s.RequestUserInput(ctx, domain.RuntimeRequest{
			Kind:      domain.RequestKindUserInput,
			Prompt:    question.Question,
			Questions: []domain.UserInputQuestion{*question},
			NativeRequestRef: &domain.ProviderRef{
				Driver:   domain.DriverAntigravity,
				NativeID: req.ToolCall.ToolCallID,
				Strength: domain.NativeRefStrong,
			},
		})
		if err != nil || status != domain.RuntimeRequestResolved {
			return acp.CancelledPermissionResponse(), true, nil
		}
		if resp, ok := MakeUserInputResponse(req, answers); ok {
			return resp, true, nil
		}
		return acp.CancelledPermissionResponse(), true, nil
	}

	policy := acp.PolicyContextFromRuntime(s.RuntimePolicy(), nil, nil)
	switch PermissionDisposition(policy, req) {
	case acp.DispositionAllow:
		for _, opt := range req.Options {
			if opt.Kind == acp.PermissionAllowOnce && strings.TrimSpace(opt.OptionID) != "" {
				return acp.SelectedPermissionResponse(opt.OptionID), true, nil
			}
		}
		for _, opt := range req.Options {
			if opt.Kind == acp.PermissionAllowAlways && strings.TrimSpace(opt.OptionID) != "" {
				return acp.SelectedPermissionResponse(opt.OptionID), true, nil
			}
		}
	case acp.DispositionDeny:
		return acp.ResolvePermissionDecision(req, "", true), true, nil
	}

	reason := ""
	if req.Description != nil {
		reason = *req.Description
	}
	decision, _, status, err := s.RequestApproval(ctx, domain.RuntimeRequest{
		Kind:    requestKindForTool(req.ToolCall.Kind),
		Prompt:  acp.FormatPermissionSummary(req),
		Reason:  reason,
		Options: ApprovalOptions(req),
		NativeRequestRef: &domain.ProviderRef{
			Driver:   domain.DriverAntigravity,
			NativeID: req.ToolCall.ToolCallID,
			Strength: domain.NativeRefStrong,
		},
	})
	if err != nil || status != domain.RuntimeRequestResolved || decision == nil {
		return acp.CancelledPermissionResponse(), true, nil
	}
	resp, _ := selectOptionIDForDecision(req, *decision)
	return resp, true, nil
}

func requestKindForTool(kind *string) domain.RequestKind {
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

func (a *Adapter) applyModelSelection(ctx context.Context, s *acp.Session, nativeSessionID string, sel domain.ModelSelection) error {
	client := s.Client()
	if client == nil {
		return nil
	}
	cfgOpts := client.CurrentConfigOptions()
	resolved, explicit, current := ResolveModelToSet(cfgOpts, sel.Model, a.cfg.DefaultModel)

	if resolved != "" && resolved != DefaultModelSentinel && (explicit || resolved != current) {
		options := ModelOptions(cfgOpts)
		listed := false
		for _, opt := range options {
			if opt.Value == resolved {
				listed = true
				break
			}
		}
		if listed {
			if _, err := client.SetModel(ctx, nativeSessionID, resolved); err != nil {
				return err
			}
		} else if len(options) > 0 {
			if legacyModelFamily(cfgOpts, resolved) != "" {
				if err := client.SetConfigOption(ctx, nativeSessionID, "model", resolved); err != nil {
					return err
				}
			} else {
				return acp.NewRPCError(
					acp.ErrCodeInvalidParams,
					fmt.Sprintf("Antigravity model '%s' is unavailable for this Google account. Select an available model.", resolved),
				)
			}
		} else if models := client.CurrentModels(); models != nil {
			if _, err := client.SetModelWithOptions(ctx, nativeSessionID, resolved, false, false); err != nil {
				return err
			}
		}
	}

	if len(sel.Options) == 0 {
		return nil
	}
	effort := ""
	for _, key := range []string{"effort", "reasoningEffort"} {
		if v, ok := sel.Options[key].(string); ok && strings.TrimSpace(v) != "" {
			effort = strings.TrimSpace(v)
			break
		}
		if v, ok := sel.Options[key].(bool); ok {
			effort = strconv.FormatBool(v)
			break
		}
	}
	if effort != "" {
		if _, err := client.SetThoughtLevel(ctx, nativeSessionID, effort); err != nil {
			return err
		}
	}

	keys := make([]string, 0, len(sel.Options))
	for k := range sel.Options {
		if k == "effort" || k == "reasoningEffort" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if _, err := client.SetOptionWithOptions(ctx, nativeSessionID, k, sel.Options[k], false); err != nil {
			return err
		}
	}
	return nil
}

func interceptAntigravityStdoutLine(line []byte) (bool, error) {
	msg := strings.TrimSuffix(string(line), "\r")
	if !strings.HasPrefix(msg, AuthStdoutPrefix) {
		return false, nil
	}
	rawURL := strings.TrimSpace(msg[len(AuthStdoutPrefix):])
	if _, err := ParseAuthorizationURL(rawURL, AuthURLKindLoopback); err != nil {
		return false, nil
	}
	return true, fmt.Errorf("%w: %s", provider.ErrRequiresSignIn, SignInRequiredMessage)
}

func classifyAntigravityError(err error, beforePrompt bool) *provider.AdapterError {
	if err == nil {
		return nil
	}
	var ae *provider.AdapterError
	if errors.As(err, &ae) {
		return ae
	}
	if IsSignInRequiredError(err) {
		return &provider.AdapterError{
			Driver:              domain.DriverAntigravity,
			Code:                "sign_in_required",
			Class:               domain.FailureClassPermissionError,
			Message:             SignInRequiredMessage,
			RefusedBeforePrompt: beforePrompt,
			Err:                 fmt.Errorf("%w: %w", provider.ErrRequiresSignIn, err),
		}
	}
	return nil
}

type Session struct {
	adapter *Adapter
	inner   *acp.Session
	state   *sessionState
	events  chan provider.ProviderEvent
	done    chan struct{}
}

func (s *Session) SessionID() domain.ProviderSessionID   { return s.inner.SessionID() }
func (s *Session) InstanceID() domain.ProviderInstanceID { return s.inner.InstanceID() }
func (s *Session) Driver() domain.ProviderDriverKind     { return domain.DriverAntigravity }
func (s *Session) ProviderSession() domain.ProviderSession {
	return s.inner.ProviderSession()
}
func (s *Session) Events() <-chan provider.ProviderEvent { return s.events }

func (s *Session) EnsureThread(ctx context.Context, input provider.EnsureThreadInput) (domain.ProviderThread, error) {
	pt, err := s.inner.EnsureThread(ctx, input)
	if err != nil {
		return pt, err
	}
	s.syncSessionMetadata(ctx, pt, input.RuntimePolicy)
	return pt, nil
}

func (s *Session) ResumeThread(ctx context.Context, input provider.ResumeThreadInput) (domain.ProviderThread, error) {
	pt, err := s.inner.ResumeThread(ctx, input)
	if err != nil {
		return pt, err
	}
	policy := s.inner.RuntimePolicy()
	if input.RuntimePolicy != nil {
		policy = *input.RuntimePolicy
	}
	s.syncSessionMetadata(ctx, pt, policy)
	return pt, nil
}

func (s *Session) syncSessionMetadata(ctx context.Context, pt domain.ProviderThread, policy provider.RuntimePolicy) {
	client := s.inner.Client()
	if client == nil {
		return
	}
	s.state.setClient(client)
	modes := client.CurrentModes()
	s.state.setModes(modes)
	s.adapter.recordSessionState(client)

	if policy.RuntimeMode == domain.RuntimeModeAuto && pt.NativeThreadRef != nil && pt.NativeThreadRef.NativeID != "" {
		wireMode := SessionMode(PermissionMode(policy.RuntimeMode), modes)
		if wireMode == "auto" {
			_, _ = client.SetMode(ctx, pt.NativeThreadRef.NativeID, wireMode)
		}
	}
}

func (s *Session) StartTurn(ctx context.Context, input provider.StartTurnInput) error {
	s.state.readRepair.Reset()
	nativeID := ""
	if input.ProviderThread.NativeThreadRef != nil {
		nativeID = input.ProviderThread.NativeThreadRef.NativeID
	}
	if nativeID == "" {
		nativeID = s.inner.NativeSessionID()
	}
	if nativeID != "" {
		s.state.setWatcher(WatchPromptOutcome(s.state.profile.GeminiHome, nativeID))
	}
	if err := s.inner.StartTurn(ctx, input); err != nil {
		s.state.setWatcher(nil)
		return err
	}
	return nil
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
	snap, err := s.inner.RollbackThread(ctx, input)
	if err == nil {
		s.syncSessionMetadata(ctx, snap.ProviderThread, s.inner.RuntimePolicy())
	}
	return snap, err
}

func (s *Session) ForkThread(ctx context.Context, input provider.ForkThreadInput) (domain.ProviderThread, error) {
	return s.inner.ForkThread(ctx, input)
}

func (s *Session) ReadThreadSnapshot(ctx context.Context, pt domain.ProviderThread) (provider.ThreadSnapshot, error) {
	return s.inner.ReadThreadSnapshot(ctx, pt)
}

func (s *Session) ApplyModelSelection(ctx context.Context, selection domain.ModelSelection) error {
	return s.inner.ApplyModelSelection(ctx, selection)
}

func (s *Session) CompactThread(ctx context.Context, pt domain.ProviderThread) error {
	return s.inner.CompactThread(ctx, pt)
}

func (s *Session) Close(ctx context.Context) error {
	err := s.inner.Close(ctx)
	<-s.done
	return err
}

func (s *Session) forwardEvents() {
	defer func() {
		close(s.events)
		close(s.done)
	}()
	for ev := range s.inner.Events() {
		if ev.Type == provider.EventTurnTerminal {
			ev = s.enrichTerminalOutcome(ev)
		}
		s.events <- ev
	}
}

func (s *Session) enrichTerminalOutcome(ev provider.ProviderEvent) provider.ProviderEvent {
	watcher := s.state.takeWatcher()
	if watcher == nil {
		return ev
	}
	stopReason := acp.StopReason(ev.Reason)
	if ev.TerminalStatus == domain.RunStatusCancelled || ev.TerminalStatus == domain.RunStatusInterrupted {
		return ev
	}
	outcome := watcher.Check(stopReason, false, time.Now().UTC())
	if outcome.Failure == nil {
		return ev
	}
	f := outcome.Failure.Failure
	ev.TerminalStatus = domain.RunStatusFailed
	ev.Failure = &f
	ev.Reason = f.Message
	ev.ThreadDisposition = outcome.Failure.ThreadDisposition
	if ev.ProviderTurn != nil {
		ptCopy := *ev.ProviderTurn
		ptCopy.Status = domain.ProviderTurnFailed
		ev.ProviderTurn = &ptCopy
	}
	return ev
}
