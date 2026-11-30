package fx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/acp"
)

const (
	DefaultBinary      = "fx"
	DefaultDisplayName = "fx"
	DefaultModelSlug   = "default"
	ProviderConfigID   = "provider"
	ModelConfigID      = "model"
	ModeConfigID       = "mode"
	EffortConfigID     = "effort"
	DefaultEffort      = "medium"
	FullAccessModeID   = "full-access"
)

var (
	SupportedRuntimeModes = []domain.RuntimeMode{
		domain.RuntimeModeApprovalRequired,
		domain.RuntimeModeAuto,
	}

	EffortOptionDescriptor = provider.ModelOptionDescriptor{
		ID:    EffortConfigID,
		Label: "Effort",
		Kind:  provider.ModelOptionSelect,
		Role:  "reasoning",
		Choices: []provider.ModelOptionChoice{
			{ID: "auto", Label: "Auto"},
			{ID: "low", Label: "Low"},
			{ID: "medium", Label: "Medium", IsDefault: true},
			{ID: "high", Label: "High"},
			{ID: "xhigh", Label: "Extra High"},
			{ID: "max", Label: "Max"},
		},
		CurrentValue: DefaultEffort,
	}

	cancelledPlainTextPattern   = regexp.MustCompile(`^Cancelled\.?$`)
	errorJSONPrefixPattern      = regexp.MustCompile(`^\s*\{\s*"error"\s*:`)
	clippedSubagentRegex        = regexp.MustCompile(`^\{"ok":(true|false),"result":"((?:[^"\\]|\\.)*)`)
	trailingPartialUnicodeRegex = regexp.MustCompile(`\\u[0-9a-fA-F]{0,3}$`)
)

type ModelChoice struct {
	Backend string
	Model   string
}

type Config struct {
	InstanceID    domain.ProviderInstanceID
	DisplayName   string
	BinaryPath    string
	Env           map[string]string
	DefaultModel  string
	CustomModels  []string
	Workdir       string
	HomeDir       string
	ProbeTimeout  time.Duration
	DefaultChoice func(ctx context.Context, cwd string) (*ModelChoice, error)
}

type Adapter struct {
	*acp.Adapter
	cfg Config

	mu              sync.RWMutex
	supportsFullAcc bool
}

type Session struct {
	*acp.Session
	adapter *Adapter

	modeMu                  sync.Mutex
	pendingFirstModeSession string
}

var (
	_ provider.ProviderAdapter      = (*Adapter)(nil)
	_ provider.ModelDiscoverer      = (*Adapter)(nil)
	_ provider.CompatibilityChecker = (*Adapter)(nil)
	_ provider.SessionHandle        = (*Session)(nil)
	_ provider.ModelApplier         = (*Session)(nil)
	_ provider.ThreadCompactor      = (*Session)(nil)
)

func NewAdapter(cfg Config) *Adapter {
	normalized := normalizeConfig(cfg)
	acpCfg := acp.Config{
		InstanceID:   normalized.InstanceID,
		DisplayName:  normalized.DisplayName,
		Command:      normalized.BinaryPath,
		Args:         []string{"acp"},
		Env:          cloneStringMap(normalized.Env),
		DefaultModel: normalized.DefaultModel,
		Models:       append([]string(nil), normalized.CustomModels...),
		Workdir:      normalized.Workdir,
	}
	a := &Adapter{cfg: normalized}
	a.Adapter = acp.NewFlavorAdapter(acpCfg, a.buildFlavor())
	return a
}

func NewAdapterFromConfig(instanceID domain.ProviderInstanceID, cfg config.ProviderInstanceConfig) *Adapter {
	bin := strings.TrimSpace(cfg.BinaryPath)
	if bin == "" {
		bin = strings.TrimSpace(cfg.Command)
	}
	return NewAdapter(Config{
		InstanceID:   instanceID,
		DisplayName:  cfg.DisplayName,
		BinaryPath:   bin,
		Env:          cloneStringMap(cfg.Env),
		DefaultModel: cfg.DefaultModel,
		CustomModels: append([]string(nil), cfg.Models...),
		Workdir:      cfg.Workdir,
	})
}

func normalizeConfig(cfg Config) Config {
	out := cfg
	if out.InstanceID == "" {
		out.InstanceID = domain.DefaultInstanceIDForDriver(domain.DriverFx)
	}
	if strings.TrimSpace(out.DisplayName) == "" {
		out.DisplayName = DefaultDisplayName
	}
	if strings.TrimSpace(out.BinaryPath) == "" {
		out.BinaryPath = DefaultBinary
	} else {
		out.BinaryPath = expandHomePath(out.BinaryPath, out.HomeDir)
	}
	out.Env = cloneStringMap(cfg.Env)
	out.CustomModels = append([]string(nil), cfg.CustomModels...)
	return out
}

func Capabilities(fullAccess bool) domain.ProviderCapabilities {
	caps := acp.DefaultV2Capabilities()
	caps.Sessions.SupportsModelSwitchInSession = true
	caps.Threads.CanReadThreadSnapshot = true
	caps.Threads.CanRollbackThread = true
	caps.Tools.SupportsMCPTools = true
	caps.Checkpointing.ProviderCanReadConversationSnap = true
	caps.Checkpointing.ProviderRollbackReturnsSnapshot = true
	caps.Subagents.SupportsSubagents = true
	caps.Subagents.EmitsSubagentLifecycle = true
	modes := append([]domain.RuntimeMode(nil), SupportedRuntimeModes...)
	if fullAccess {
		modes = append(modes, domain.RuntimeModeFullAccess)
	}
	caps.RuntimePolicy.SupportedRuntimeModes = modes
	return caps
}

func (a *Adapter) Capabilities() domain.ProviderCapabilities {
	a.mu.RLock()
	fullAcc := a.supportsFullAcc
	a.mu.RUnlock()
	return Capabilities(fullAcc)
}

func SessionMeta() map[string]any {
	return map[string]any{
		"fx": map[string]any{
			"profileMcpServers": true,
		},
	}
}

func SessionModeForPolicy(policy provider.RuntimePolicy) string {
	if policy.ApprovalPolicy != "" || policy.SandboxPolicy != "" {
		return "ask"
	}
	switch policy.RuntimeMode {
	case domain.RuntimeModeAuto:
		return "auto"
	case domain.RuntimeModeFullAccess:
		return FullAccessModeID
	default:
		return "ask"
	}
}

func ResolveModeID(requested string, advertised []string) (string, bool) {
	var candidates []string
	switch requested {
	case "ask", FullAccessModeID:
		candidates = []string{requested}
	case "auto", "code":
		candidates = []string{"auto", "code"}
	default:
		return "", false
	}
	for _, cand := range candidates {
		for _, adv := range advertised {
			if adv == cand {
				return cand, true
			}
		}
	}
	return "", false
}

func PermissionDisposition(policy acp.PolicyContext, req acp.RequestPermissionRequest) acp.PermissionDisposition {
	rtPolicy := provider.RuntimePolicy{
		RuntimeMode:    policy.RuntimeMode,
		Cwd:            policy.Cwd,
		ApprovalPolicy: policy.ApprovalPolicy,
		SandboxPolicy:  policy.SandboxPolicy,
	}
	switch SessionModeForPolicy(rtPolicy) {
	case "auto":
		return acp.DispositionAsk
	case FullAccessModeID:
		return acp.EvaluateClientPermissionDisposition(policy, req)
	default:
		confined := policy
		confined.RuntimeMode = domain.RuntimeModeApprovalRequired
		return acp.EvaluateClientPermissionDisposition(confined, req)
	}
}

func FormatModelSlug(backend, model string) string {
	return backend + ":" + model
}

func ParseModelSlug(slug string, knownBackends []string) ModelChoice {
	idx := strings.IndexByte(slug, ':')
	if idx > 0 {
		backend := slug[:idx]
		for _, known := range knownBackends {
			if known == backend {
				return ModelChoice{
					Backend: backend,
					Model:   slug[idx+1:],
				}
			}
		}
	}
	return ModelChoice{Model: slug}
}

func (a *Adapter) OpenSession(ctx context.Context, input provider.OpenSessionInput) (provider.SessionHandle, error) {
	handle, err := a.Adapter.OpenSession(ctx, input)
	if err != nil {
		return nil, err
	}
	acpSess, ok := handle.(*acp.Session)
	if !ok {
		return handle, nil
	}
	return &Session{
		Session: acpSess,
		adapter: a,
	}, nil
}

func (s *Session) EnsureThread(ctx context.Context, input provider.EnsureThreadInput) (domain.ProviderThread, error) {
	pt, err := s.Session.EnsureThread(ctx, input)
	if err != nil {
		return domain.ProviderThread{}, err
	}
	if pt.NativeThreadRef != nil && pt.NativeThreadRef.NativeID != "" {
		s.markActivated(pt.NativeThreadRef.NativeID)
		_ = s.applySessionMode(ctx, pt.NativeThreadRef.NativeID, input.RuntimePolicy)
	}
	return pt, nil
}

func (s *Session) ResumeThread(ctx context.Context, input provider.ResumeThreadInput) (domain.ProviderThread, error) {
	pt, err := s.Session.ResumeThread(ctx, input)
	if err != nil {
		return domain.ProviderThread{}, err
	}
	if pt.NativeThreadRef != nil && pt.NativeThreadRef.NativeID != "" {
		s.markActivated(pt.NativeThreadRef.NativeID)
		policy := s.RuntimePolicy()
		if input.RuntimePolicy != nil {
			policy = *input.RuntimePolicy
		}
		_ = s.applySessionMode(ctx, pt.NativeThreadRef.NativeID, policy)
	}
	return pt, nil
}

func (s *Session) RollbackThread(ctx context.Context, input provider.RollbackThreadInput) (provider.ThreadSnapshot, error) {
	snap, err := s.Session.RollbackThread(ctx, input)
	if err != nil {
		return provider.ThreadSnapshot{}, err
	}
	if snap.ProviderThread.NativeThreadRef != nil && snap.ProviderThread.NativeThreadRef.NativeID != "" {
		s.markActivated(snap.ProviderThread.NativeThreadRef.NativeID)
		_ = s.applySessionMode(ctx, snap.ProviderThread.NativeThreadRef.NativeID, s.RuntimePolicy())
	}
	return snap, nil
}

func (s *Session) StartTurn(ctx context.Context, input provider.StartTurnInput) error {
	nativeID := s.NativeSessionID()
	if input.ProviderThread.NativeThreadRef != nil && input.ProviderThread.NativeThreadRef.NativeID != "" {
		nativeID = input.ProviderThread.NativeThreadRef.NativeID
	}
	if nativeID != "" {
		policy := input.RuntimePolicy
		if policy.RuntimeMode == "" && policy.ApprovalPolicy == "" && policy.SandboxPolicy == "" {
			policy = s.RuntimePolicy()
		}
		if err := s.applySessionMode(ctx, nativeID, policy); err != nil {
			return &provider.AdapterError{
				Driver:              domain.DriverFx,
				Class:               domain.FailureClassProviderError,
				Message:             fmt.Sprintf("fx rejected the session policy: %v", err),
				RefusedBeforePrompt: true,
				Err:                 err,
			}
		}
	}
	return s.Session.StartTurn(ctx, input)
}

func (s *Session) markActivated(nativeSessionID string) {
	s.modeMu.Lock()
	s.pendingFirstModeSession = nativeSessionID
	s.modeMu.Unlock()
}

// fx 0.0.13 reports `ask` on new/loaded sessions while enforcing its saved default until
// a client writes `configId: "mode"`, so the first mode write always goes on the wire.
func (s *Session) applySessionMode(ctx context.Context, nativeSessionID string, policy provider.RuntimePolicy) error {
	client := s.Client()
	if client == nil {
		return nil
	}
	requested := SessionModeForPolicy(policy)
	advertised, currentMode := advertisedModesAndCurrent(client)
	if len(advertised) == 0 {
		return nil
	}
	target, ok := ResolveModeID(requested, advertised)
	if !ok {
		return acp.NewRPCError(
			acp.ErrCodeInvalidParams,
			fmt.Sprintf("fx cannot run in mode %q; it advertises %s.", requested, strings.Join(advertised, ", ")),
		)
	}

	s.modeMu.Lock()
	forceWrite := s.pendingFirstModeSession == nativeSessionID
	s.modeMu.Unlock()

	if !forceWrite && currentMode == target {
		return nil
	}
	if forceWrite || hasModeConfigOption(client) {
		if err := client.SetConfigOption(ctx, nativeSessionID, ModeConfigID, target); err != nil {
			return err
		}
	} else {
		if _, err := client.SetMode(ctx, nativeSessionID, target); err != nil {
			return err
		}
	}

	s.modeMu.Lock()
	if s.pendingFirstModeSession == nativeSessionID {
		s.pendingFirstModeSession = ""
	}
	s.modeMu.Unlock()
	return nil
}

func advertisedModesAndCurrent(client *acp.Client) ([]string, string) {
	for _, opt := range client.CurrentConfigOptions() {
		if opt.EffectiveID() == ModeConfigID && opt.Type == "select" {
			choices := opt.SelectChoices()
			vals := make([]string, 0, len(choices))
			for _, ch := range choices {
				vals = append(vals, ch.Value)
			}
			return vals, opt.CurrentStringValue()
		}
	}
	if modes := client.CurrentModes(); modes != nil {
		vals := make([]string, 0, len(modes.AvailableModes))
		for _, m := range modes.AvailableModes {
			vals = append(vals, m.ID)
		}
		return vals, modes.CurrentModeID
	}
	return nil, ""
}

func hasModeConfigOption(client *acp.Client) bool {
	for _, opt := range client.CurrentConfigOptions() {
		if opt.EffectiveID() == ModeConfigID {
			return true
		}
	}
	return false
}

func (a *Adapter) buildFlavor() acp.Flavor {
	caps := Capabilities(false)
	return acp.Flavor{
		DriverKind:             domain.DriverFx,
		Capabilities:           &caps,
		ClientInfo:             &acp.Implementation{Name: acp.DefaultClientName, Version: acp.DefaultClientVersion},
		CancelBehavior:         acp.CancelBehaviorWaitForPrompt,
		AllowUnlistedModel:     true,
		RollbackByFreshSession: true,
		CustomModels:           append([]string(nil), a.cfg.CustomModels...),
		UseClientPolicy:        true,
		PermissionDisposition:  PermissionDisposition,
		BuildSpawnSpec: func(_ context.Context, cfg acp.Config, input provider.OpenSessionInput) (acp.ProcessSpec, error) {
			cmd := strings.TrimSpace(cfg.Command)
			if cmd == "" {
				cmd = DefaultBinary
			}
			return acp.ProcessSpec{
				Command: cmd,
				Args:    []string{"acp"},
				Cwd:     input.RuntimePolicy.Cwd,
				Env:     cloneStringMap(cfg.Env),
			}, nil
		},
		BuildSessionMeta: func(_ *acp.InitializeResponse, _ provider.RuntimePolicy, _ bool) map[string]any {
			return SessionMeta()
		},
		ApplyModelSelection: func(ctx context.Context, s *acp.Session, nativeSessionID string, sel domain.ModelSelection) error {
			return a.applyModelAndEffort(ctx, s, nativeSessionID, sel)
		},
		NormalizeToolCall: func(state *acp.ToolCallState, upd *acp.SessionUpdateEnvelope) *acp.ToolCallState {
			if state == nil {
				return nil
			}
			if ToolCallWasCancelled(upd) {
				next := *state
				next.Status = "cancelled"
				return &next
			}
			return state
		},
		Probe: func(ctx context.Context, _ acp.Config) provider.ProbeResult {
			return a.probe(ctx)
		},
	}
}

func (a *Adapter) applyModelAndEffort(ctx context.Context, s *acp.Session, nativeSessionID string, sel domain.ModelSelection) error {
	client := s.Client()
	if client == nil {
		return nil
	}

	cwd := s.RuntimePolicy().Cwd
	if cwd == "" {
		cwd = a.cfg.Workdir
	}

	if err := ApplyModelSelection(ctx, client, nativeSessionID, sel, func(callCtx context.Context) (*ModelChoice, error) {
		if a.cfg.DefaultChoice != nil {
			return a.cfg.DefaultChoice(callCtx, cwd)
		}
		return a.ReadDefaultChoice(callCtx, cwd), nil
	}); err != nil {
		return err
	}

	return applyEffortSelection(ctx, client, nativeSessionID, sel)
}

func ApplyModelSelection(
	ctx context.Context,
	client *acp.Client,
	nativeSessionID string,
	sel domain.ModelSelection,
	resolveDefault func(ctx context.Context) (*ModelChoice, error),
) error {
	originalOptions := client.CurrentConfigOptions()
	backendOpt := findSelectOption(originalOptions, ProviderConfigID)
	modelOpt := findSelectOption(originalOptions, ModelConfigID)

	var originalBackend string
	var knownBackends []string
	if backendOpt != nil {
		originalBackend = backendOpt.CurrentStringValue()
		knownBackends = selectOptionValues(*backendOpt)
	}
	var originalModel string
	if modelOpt != nil {
		originalModel = modelOpt.CurrentStringValue()
	}

	requested := strings.TrimSpace(sel.Model)
	isDefault := requested == "" || strings.EqualFold(requested, DefaultModelSlug)

	var target *ModelChoice
	if isDefault {
		if resolveDefault != nil {
			choice, err := resolveDefault(ctx)
			if err == nil && choice != nil {
				target = choice
			}
		}
	} else {
		parsed := ParseModelSlug(requested, knownBackends)
		target = &parsed
	}

	canSelectBackend := target == nil || target.Backend == "" ||
		(backendOpt != nil && (target.Backend == originalBackend || containsString(knownBackends, target.Backend)))
	changingBackend := target != nil && target.Backend != "" && backendOpt != nil && canSelectBackend && target.Backend != originalBackend

	restoreOnError := func() {
		if !changingBackend || originalBackend == "" {
			return
		}
		_ = client.SetConfigOption(ctx, nativeSessionID, ProviderConfigID, originalBackend)
		restoredModel := findSelectOption(client.CurrentConfigOptions(), ModelConfigID)
		if originalModel != "" && (restoredModel == nil || restoredModel.CurrentStringValue() != originalModel) {
			_ = client.SetConfigOption(ctx, nativeSessionID, ModelConfigID, originalModel)
		}
	}

	if changingBackend {
		if err := client.SetConfigOption(ctx, nativeSessionID, ProviderConfigID, target.Backend); err != nil {
			restoreOnError()
			return err
		}
	}

	latestModelOpt := findSelectOption(client.CurrentConfigOptions(), ModelConfigID)
	currentModel := ""
	if latestModelOpt != nil {
		currentModel = latestModelOpt.CurrentStringValue()
	}

	if target == nil || target.Model == "" || target.Model == currentModel {
		return nil
	}
	if isDefault && !canSelectBackend {
		return nil
	}
	if isDefault && (latestModelOpt == nil || !containsString(selectOptionValues(*latestModelOpt), target.Model)) {
		restoreOnError()
		return acp.NewRPCError(acp.ErrCodeInvalidParams, "The default fx model is unavailable on its configured backend.")
	}

	if err := client.SetConfigOption(ctx, nativeSessionID, ModelConfigID, target.Model); err != nil {
		restoreOnError()
		return err
	}
	return nil
}

func applyEffortSelection(ctx context.Context, client *acp.Client, nativeSessionID string, sel domain.ModelSelection) error {
	effortOpt := findSelectOption(client.CurrentConfigOptions(), EffortConfigID)
	if effortOpt == nil {
		return nil
	}

	requested := ""
	if len(sel.Options) > 0 {
		if v, ok := sel.Options[EffortConfigID].(string); ok {
			requested = strings.TrimSpace(v)
		} else if v, ok := sel.Options["reasoningEffort"].(string); ok {
			requested = strings.TrimSpace(v)
		}
	}

	target := requested
	if target == "" {
		if !containsString(selectOptionValues(*effortOpt), DefaultEffort) {
			return nil
		}
		target = DefaultEffort
	}

	if !containsString(selectOptionValues(*effortOpt), target) {
		return nil
	}
	if effortOpt.CurrentStringValue() == target {
		return nil
	}
	if err := client.SetConfigOption(ctx, nativeSessionID, EffortConfigID, target); err != nil {
		var rpcErr *acp.RPCError
		if errors.As(err, &rpcErr) && rpcErr.Code == acp.ErrCodeMethodNotFound {
			return nil
		}
		return err
	}
	return nil
}

func findSelectOption(opts []acp.SessionConfigOption, id string) *acp.SessionConfigOption {
	for i := range opts {
		if opts[i].EffectiveID() == id && opts[i].Type == "select" {
			cp := opts[i]
			return &cp
		}
	}
	return nil
}

func selectOptionValues(opt acp.SessionConfigOption) []string {
	choices := opt.SelectChoices()
	out := make([]string, 0, len(choices))
	for _, ch := range choices {
		out = append(out, ch.Value)
	}
	return out
}

func containsString(list []string, target string) bool {
	for _, item := range list {
		if item == target {
			return true
		}
	}
	return false
}

func ToolCallWasCancelled(upd *acp.SessionUpdateEnvelope) bool {
	if upd == nil {
		return false
	}

	texts := make([]string, 0, len(upd.ToolItems))
	hasNonTextBeforeFirst := false
	firstTextSet := false
	firstText := ""
	for _, item := range upd.ToolItems {
		if item.Content != nil && item.Content.Type == "text" {
			if !firstTextSet {
				firstTextSet = true
				if !hasNonTextBeforeFirst {
					firstText = item.Content.Text
				}
			}
			texts = append(texts, item.Content.Text)
		} else if !firstTextSet {
			hasNonTextBeforeFirst = true
		}
	}

	if firstTextSet && !hasNonTextBeforeFirst {
		if cancelledPlainTextPattern.MatchString(firstText) || isCancelledErrorJSON(firstText) {
			return true
		}
	}

	if len(upd.CommandResult) == 0 {
		return false
	}
	var cmdRes struct {
		ExitCode                 *int    `json:"exit_code"`
		Signal                   *string `json:"signal"`
		TimedOut                 bool    `json:"timed_out"`
		TerminationIndeterminate bool    `json:"termination_indeterminate"`
	}
	if err := json.Unmarshal(upd.CommandResult, &cmdRes); err != nil {
		return false
	}
	if cmdRes.ExitCode != nil || cmdRes.Signal != nil || cmdRes.TimedOut || !cmdRes.TerminationIndeterminate {
		return false
	}
	for _, t := range texts {
		if errorJSONPrefixPattern.MatchString(t) {
			return false
		}
	}
	return true
}

func isCancelledErrorJSON(text string) bool {
	var parsed struct {
		Error *struct {
			Code    string `json:"code"`
			Details *struct {
				Error string `json:"error"`
			} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(text), &parsed); err != nil || parsed.Error == nil {
		return false
	}
	if parsed.Error.Code == "Cancelled" {
		return true
	}
	return parsed.Error.Details != nil && parsed.Error.Details.Error == "Cancelled"
}

type SubagentOutcome struct {
	OK     bool
	Result *string
}

func ParseSubagentOutcome(text string) (*SubagentOutcome, bool) {
	var whole struct {
		OK     *bool   `json:"ok"`
		Result *string `json:"result"`
	}
	if err := json.Unmarshal([]byte(text), &whole); err == nil && whole.OK != nil {
		return &SubagentOutcome{OK: *whole.OK, Result: whole.Result}, true
	}
	m := clippedSubagentRegex.FindStringSubmatch(text)
	if len(m) < 3 {
		return nil, false
	}
	okVal := m[1] == "true"
	fragment := m[2]
	var decoded string
	if err := json.Unmarshal([]byte(`"`+fragment+`"`), &decoded); err != nil {
		trimmed := trailingPartialUnicodeRegex.ReplaceAllString(fragment, "")
		if err2 := json.Unmarshal([]byte(`"`+trimmed+`"`), &decoded); err2 != nil {
			return &SubagentOutcome{OK: okVal}, true
		}
	}
	cut := len(m[0]) >= len(text) || text[len(m[0])] != '"'
	if cut {
		decoded += "…"
	}
	return &SubagentOutcome{OK: okVal, Result: &decoded}, true
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func expandHomePath(raw, homeOverride string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || (trimmed != "~" && !strings.HasPrefix(trimmed, "~/") && !strings.HasPrefix(trimmed, `~\`)) {
		return trimmed
	}
	home := strings.TrimSpace(homeOverride)
	if home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			home = h
		}
	}
	if home == "" {
		return trimmed
	}
	if trimmed == "~" {
		return home
	}
	return filepath.Join(home, trimmed[2:])
}
