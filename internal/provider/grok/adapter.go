package grok

import (
	"context"
	"encoding/base64"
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
	DefaultBinary             = "grok"
	DefaultDisplayName        = "Grok"
	DefaultModelSlug          = "grok-build"
	EnvAPIKey                 = "XAI_API_KEY"
	EnvOAuth2Referrer         = "GROK_OAUTH2_REFERRER"
	OAuth2Referrer            = "t3code"
	EnvDisableAutoUpdater     = "GROK_DISABLE_AUTOUPDATER"
	AuthMethodAPIKey          = "xai.api_key"
	AuthMethodCachedToken     = "cached_token"
	AllowEditsSessionOptionID = "allow-edits-session"
	RateLimitedErrorCode      = -32003
	InterjectMethod           = "_x.ai/interject"
	ReasoningEffortOptionID   = "reasoningEffort"
	ProbeClientName           = "t3-code-provider-probe"
)

var (
	SupportedRuntimeModes = []domain.RuntimeMode{
		domain.RuntimeModeApprovalRequired,
		domain.RuntimeModeAuto,
		domain.RuntimeModeFullAccess,
	}

	reasoningEffortTokenPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,31}$`)
)

type Config struct {
	InstanceID   domain.ProviderInstanceID
	DisplayName  string
	BinaryPath   string
	Env          map[string]string
	DefaultModel string
	CustomModels []string
	Workdir      string
	HomeDir      string
	ProbeTimeout time.Duration
}

type Adapter struct {
	*acp.Adapter
	cfg Config
}

var (
	_ provider.ProviderAdapter      = (*Adapter)(nil)
	_ provider.ModelDiscoverer      = (*Adapter)(nil)
	_ provider.CompatibilityChecker = (*Adapter)(nil)
)

func NewAdapter(cfg Config) *Adapter {
	normalized := normalizeConfig(cfg)
	acpCfg := acp.Config{
		InstanceID:   normalized.InstanceID,
		DisplayName:  normalized.DisplayName,
		Command:      normalized.BinaryPath,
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
	env := cloneStringMap(cfg.Env)
	if strings.TrimSpace(cfg.APIKey) != "" {
		if env == nil {
			env = make(map[string]string, 1)
		}
		if _, exists := env[EnvAPIKey]; !exists {
			env[EnvAPIKey] = strings.TrimSpace(cfg.APIKey)
		}
	}
	return NewAdapter(Config{
		InstanceID:   instanceID,
		DisplayName:  cfg.DisplayName,
		BinaryPath:   bin,
		Env:          env,
		DefaultModel: cfg.DefaultModel,
		CustomModels: append([]string(nil), cfg.Models...),
		Workdir:      cfg.Workdir,
	})
}

func normalizeConfig(cfg Config) Config {
	out := cfg
	if out.InstanceID == "" {
		out.InstanceID = domain.DefaultInstanceIDForDriver(domain.DriverGrok)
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

func Capabilities() domain.ProviderCapabilities {
	caps := acp.DefaultV2Capabilities()
	caps.Sessions.SupportsModelSwitchInSession = true
	caps.Sessions.SupportsRuntimeModeSwitchInSession = false
	caps.Threads.CanReadThreadSnapshot = true
	caps.Threads.CanForkThread = false
	caps.Threads.CanForkFromTurn = false
	caps.Threads.CanRollbackThread = true
	caps.Subagents.SupportsSubagents = true
	caps.Subagents.ExposesSubagentThreadIDs = true
	caps.Subagents.EmitsSubagentLifecycle = true
	caps.Tools.SupportsMCPTools = true
	caps.Checkpointing.ProviderCanReadConversationSnap = true
	caps.Checkpointing.ProviderRollbackReturnsSnapshot = true
	caps.Turns.SupportsActiveSteering = true
	caps.Turns.ActiveSteeringInterruptsTools = false
	caps.Turns.SupportsSteeringByInterruptRestart = false
	caps.Planning.EmitsProposedPlan = true
	caps.RuntimePolicy.SupportedRuntimeModes = append([]domain.RuntimeMode(nil), SupportedRuntimeModes...)
	return caps
}

func LaunchRuntimeMode(policy provider.RuntimePolicy) domain.RuntimeMode {
	if policy.ApprovalPolicy != "" || policy.SandboxPolicy != "" {
		return domain.RuntimeModeApprovalRequired
	}
	return policy.RuntimeMode
}

func SpawnArgs(runtimeMode domain.RuntimeMode) []string {
	switch runtimeMode {
	case "":
		return []string{"agent", "stdio"}
	case domain.RuntimeModeAuto:
		return []string{"--permission-mode", "auto", "agent", "stdio"}
	case domain.RuntimeModeFullAccess:
		return []string{"agent", "--always-approve", "stdio"}
	default:
		return []string{"--permission-mode", "default", "agent", "stdio"}
	}
}

func ResolveAuthMethod(env map[string]string) string {
	if v, ok := env[EnvAPIKey]; ok {
		if strings.TrimSpace(v) != "" {
			return AuthMethodAPIKey
		}
		return AuthMethodCachedToken
	}
	if strings.TrimSpace(os.Getenv(EnvAPIKey)) != "" {
		return AuthMethodAPIKey
	}
	return AuthMethodCachedToken
}

func ResolveBaseModelID(model string) string {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return DefaultModelSlug
	}
	return trimmed
}

func IsValidReasoningEffortToken(value string) bool {
	return reasoningEffortTokenPattern.MatchString(value)
}

func normalizeReasoningEffort(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed != "" && IsValidReasoningEffortToken(trimmed) {
		return trimmed
	}
	return ""
}

func PermissionDisposition(policy acp.PolicyContext, req acp.RequestPermissionRequest) acp.PermissionDisposition {
	rtPolicy := provider.RuntimePolicy{
		RuntimeMode:    policy.RuntimeMode,
		Cwd:            policy.Cwd,
		ApprovalPolicy: policy.ApprovalPolicy,
		SandboxPolicy:  policy.SandboxPolicy,
	}
	if LaunchRuntimeMode(rtPolicy) == domain.RuntimeModeAuto {
		return acp.DispositionAsk
	}
	return acp.EvaluateClientPermissionDisposition(policy, req)
}

func AnswerablePermissionOptions(req acp.RequestPermissionRequest) []acp.PermissionOption {
	filtered := make([]acp.PermissionOption, 0, len(req.Options))
	for _, opt := range req.Options {
		switch opt.Kind {
		case acp.PermissionAllowOnce, acp.PermissionRejectOnce:
			filtered = append(filtered, opt)
		case acp.PermissionAllowAlways:
			if strings.TrimSpace(opt.OptionID) == AllowEditsSessionOptionID {
				filtered = append(filtered, opt)
			}
		}
	}
	return filtered
}

func ApprovalOptions(req acp.RequestPermissionRequest) []domain.ApprovalOption {
	has := func(kind acp.PermissionOptionKind, optionID string) bool {
		for _, opt := range req.Options {
			if opt.Kind != kind {
				continue
			}
			if optionID == "" || strings.TrimSpace(opt.OptionID) == optionID {
				return true
			}
		}
		return false
	}
	opts := []domain.ApprovalOption{{Decision: domain.ApprovalCancel, Label: "Cancel"}}
	if has(acp.PermissionRejectOnce, "") {
		opts = append(opts, domain.ApprovalOption{Decision: domain.ApprovalDecline, Label: "Decline"})
	}
	if has(acp.PermissionAllowAlways, AllowEditsSessionOptionID) {
		opts = append(opts, domain.ApprovalOption{Decision: domain.ApprovalAcceptForSession, Label: "Allow all edits this session"})
	}
	if has(acp.PermissionAllowOnce, "") {
		opts = append(opts, domain.ApprovalOption{Decision: domain.ApprovalAccept, Label: "Approve"})
	}
	return opts
}

func (a *Adapter) buildFlavor() acp.Flavor {
	caps := Capabilities()
	homeDir := a.resolvedHomeDir()
	planMu := &sync.Mutex{}
	lastPlanBySession := make(map[string]string)
	modelMu := &sync.Mutex{}
	lastModelBySession := make(map[string]string)

	return acp.Flavor{
		DriverKind:   domain.DriverGrok,
		Capabilities: &caps,
		ClientInfo: &acp.Implementation{
			Name:    acp.DefaultClientName,
			Version: acp.DefaultClientVersion,
		},
		InitializeMeta: map[string]any{
			"clientType": "extension",
		},
		CancelBehavior:                 acp.CancelBehaviorWaitForPrompt,
		CancelMeta:                     map[string]any{"cancelTrigger": "ctrl_c"},
		SessionLoadReplayIdleReadiness: true,
		SupportsImagePrompts:           true,
		RollbackByFreshSession:         true,
		ChecksVersionAtHandshake:       true,
		AuthenticateEagerly:            true,
		AuthMethod:                     ResolveAuthMethod(a.cfg.Env),
		CustomModels:                   append([]string(nil), a.cfg.CustomModels...),
		UseClientPolicy:                true,
		PermissionDisposition:          PermissionDisposition,
		AnswerablePermissionOptions:    AnswerablePermissionOptions,
		BuildSpawnSpec: func(_ context.Context, cfg acp.Config, input provider.OpenSessionInput) (acp.ProcessSpec, error) {
			cmd := strings.TrimSpace(cfg.Command)
			if cmd == "" {
				cmd = DefaultBinary
			}
			env := cloneStringMap(cfg.Env)
			if env == nil {
				env = make(map[string]string, 1)
			}
			env[EnvOAuth2Referrer] = OAuth2Referrer
			return acp.ProcessSpec{
				Command: cmd,
				Args:    SpawnArgs(LaunchRuntimeMode(input.RuntimePolicy)),
				Cwd:     input.RuntimePolicy.Cwd,
				Env:     env,
			}, nil
		},
		OnInitializeResult: func(_ context.Context, resp *acp.InitializeResponse) error {
			if resp == nil || resp.AgentInfo == nil {
				return nil
			}
			version := strings.TrimSpace(resp.AgentInfo.Version)
			if version == "" {
				return nil
			}
			advisory := provider.ResolveCompatibility(domain.DriverGrok, version)
			if brokenErr := provider.BrokenRuntimeError(domain.DriverGrok, "Grok CLI", version, advisory, "Run `grok update`"); brokenErr != nil {
				return brokenErr
			}
			return nil
		},
		ApplyModelSelection: func(ctx context.Context, s *acp.Session, nativeSessionID string, sel domain.ModelSelection) error {
			return applyGrokModelSelection(ctx, s, nativeSessionID, sel, modelMu, lastModelBySession)
		},
		SteerTurn: func(ctx context.Context, s *acp.Session, input provider.SteerTurnInput) error {
			return steerGrokTurn(ctx, s, input)
		},
		OnExtRequest: func(ctx context.Context, s *acp.Session, method string, params json.RawMessage) (any, bool, *acp.RPCError) {
			return handleGrokExtRequest(ctx, s, method, params, func(sessionID string) string {
				planMu.Lock()
				defer planMu.Unlock()
				return lastPlanBySession[sessionID]
			})
		},
		OnExtNotification: func(s *acp.Session, method string, params json.RawMessage) bool {
			return handleGrokExtNotification(s, method, params)
		},
		IgnoreSessionUpdate: func(notif acp.SessionNotification, _ *acp.SessionUpdateEnvelope) bool {
			return IsTaskCompletedWakeNotification(notif)
		},
		NormalizeToolCall: NormalizeToolCallState,
		OnToolCall: func(s *acp.Session, state *acp.ToolCallState, upd *acp.SessionUpdateEnvelope) bool {
			if md, ok := ExtractPlanMarkdownFromToolCall(state, upd, homeDir, a.cfg.Env); ok && md != "" {
				nativeSessionID := s.NativeSessionID()
				planMu.Lock()
				lastPlanBySession[nativeSessionID] = md
				planMu.Unlock()
			}
			return false
		},
		ClassifyError: ClassifyError,
		Probe: func(ctx context.Context, _ acp.Config) provider.ProbeResult {
			return a.probe(ctx)
		},
	}
}

func (a *Adapter) resolvedHomeDir() string {
	if strings.TrimSpace(a.cfg.HomeDir) != "" {
		return a.cfg.HomeDir
	}
	if h, ok := a.cfg.Env["HOME"]; ok && strings.TrimSpace(h) != "" {
		return h
	}
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	return ""
}

func applyGrokModelSelection(ctx context.Context, s *acp.Session, nativeSessionID string, sel domain.ModelSelection, modelMu *sync.Mutex, lastModelBySession map[string]string) error {
	client := s.Client()
	if client == nil {
		return nil
	}

	requestedBase := ResolveBaseModelID(sel.Model)
	requestedModelID := ""
	if requestedBase != DefaultModelSlug && !strings.EqualFold(requestedBase, acp.DefaultModelSentinel) {
		requestedModelID = requestedBase
	}

	requestedEffort := extractRequestedEffort(sel.Options)
	hasModelConfigOption := false
	for _, opt := range client.CurrentConfigOptions() {
		if strings.TrimSpace(opt.Category) == "model" {
			hasModelConfigOption = true
			break
		}
	}

	if client.ProtocolGeneration() == acp.ProtocolVersionV1 && !hasModelConfigOption {
		return applyGrokV1ModelSelection(ctx, s, client, nativeSessionID, requestedModelID, requestedEffort, modelMu, lastModelBySession)
	}

	if requestedModelID != "" {
		if _, err := client.SetModelWithOptions(ctx, nativeSessionID, requestedModelID, false, false); err != nil {
			return err
		}
	}

	if requestedEffort == "" {
		return nil
	}

	var effortOpt *acp.SessionConfigOption
	for _, opt := range client.CurrentConfigOptions() {
		if opt.Type == "select" && strings.TrimSpace(opt.Category) == "thought_level" {
			cp := opt
			effortOpt = &cp
			break
		}
	}
	if effortOpt == nil {
		return nil
	}
	_, err := client.SetOption(ctx, nativeSessionID, effortOpt.EffectiveID(), requestedEffort)
	if err != nil {
		var rpcErr *acp.RPCError
		if errors.As(err, &rpcErr) {
			return nil
		}
		return err
	}
	return nil
}

func applyGrokV1ModelSelection(
	ctx context.Context,
	s *acp.Session,
	client *acp.Client,
	nativeSessionID string,
	requestedModelID string,
	requestedEffort string,
	modelMu *sync.Mutex,
	lastModelBySession map[string]string,
) error {
	var currentModelID string
	modelMu.Lock()
	currentModelID = lastModelBySession[nativeSessionID]
	modelMu.Unlock()
	if currentModelID == "" {
		if models := client.CurrentModels(); models != nil {
			currentModelID = strings.TrimSpace(models.CurrentModelID)
		}
	}
	if currentModelID == "" {
		if metaState := parseInitModelState(s.InitializeResponse()); metaState != nil {
			currentModelID = strings.TrimSpace(metaState.CurrentModelID)
		}
	}

	targetModelID := requestedModelID
	if targetModelID == "" {
		targetModelID = currentModelID
	}
	if targetModelID == "" || targetModelID == DefaultModelSlug {
		return nil
	}

	effortToSend := requestedEffort
	if effortToSend != "" {
		if metaState := parseInitModelState(s.InitializeResponse()); metaState != nil {
			for _, m := range metaState.AvailableModels {
				if strings.TrimSpace(m.ModelID) == targetModelID {
					opts := ReasoningOptionsFromModel(m)
					if len(opts.Choices) > 0 && !containsChoiceID(opts.Choices, effortToSend) {
						effortToSend = ""
					}
					break
				}
			}
		}
	}

	modelChanged := requestedModelID != "" && requestedModelID != currentModelID
	if !modelChanged && effortToSend == "" {
		return nil
	}

	sendSetModel := func(effort string) error {
		req := acp.SetSessionModelRequest{
			SessionID: nativeSessionID,
			ModelID:   targetModelID,
		}
		if effort != "" {
			req.Meta = map[string]any{"reasoningEffort": effort}
		}
		var resp acp.SetSessionModelResponse
		if err := client.CallExt(ctx, acp.MethodSessionSetModel, req, &resp); err != nil {
			return err
		}
		modelMu.Lock()
		lastModelBySession[nativeSessionID] = targetModelID
		modelMu.Unlock()
		return nil
	}

	if effortToSend == "" {
		return sendSetModel("")
	}
	if err := sendSetModel(effortToSend); err != nil {
		var rpcErr *acp.RPCError
		if errors.As(err, &rpcErr) {
			if modelChanged {
				return sendSetModel("")
			}
			return nil
		}
		return err
	}
	return nil
}

func extractRequestedEffort(options map[string]any) string {
	if len(options) == 0 {
		return ""
	}
	for _, key := range []string{ReasoningEffortOptionID, "effort"} {
		if raw, ok := options[key].(string); ok {
			if effort := normalizeReasoningEffort(raw); effort != "" {
				return effort
			}
		}
	}
	return ""
}

func containsChoiceID(choices []provider.ModelOptionChoice, id string) bool {
	for _, ch := range choices {
		if ch.ID == id {
			return true
		}
	}
	return false
}

func steerGrokTurn(ctx context.Context, s *acp.Session, input provider.SteerTurnInput) error {
	client := s.Client()
	if client == nil {
		return provider.ErrSessionStopped
	}
	turnCtx, active := s.ActiveTurnContext()
	if !active {
		return provider.ErrSteerDeclined
	}
	nativeID := turnCtx.NativeSessionID
	if input.ProviderThread.NativeThreadRef != nil && input.ProviderThread.NativeThreadRef.NativeID != "" {
		nativeID = input.ProviderThread.NativeThreadRef.NativeID
	}

	images, notes := provider.SplitAttachments(input.Message.Attachments, provider.IsImageAttachment)
	textParts := make([]string, 0, len(input.AppContext)+len(notes)+1)
	for _, note := range input.AppContext {
		if strings.TrimSpace(note.Text) != "" {
			textParts = append(textParts, fmt.Sprintf("<external_%s>%s</external_%s>", note.Key, note.Text, note.Key))
		}
	}
	textParts = append(textParts, notes...)
	if input.Message.Text != "" {
		textParts = append(textParts, input.Message.Text)
	}
	text := strings.Join(textParts, "\n\n")

	params := map[string]any{
		"sessionId": nativeID,
		"text":      text,
	}
	if len(images) > 0 {
		contentBlocks := make([]acp.ContentBlock, 0, len(images))
		for _, img := range images {
			data, err := provider.ReadAttachment(img)
			if err != nil {
				return err
			}
			contentBlocks = append(contentBlocks, acp.ContentBlock{
				Type:     "image",
				Data:     base64.StdEncoding.EncodeToString(data),
				MimeType: img.MimeType,
			})
		}
		params["content"] = contentBlocks
	}

	var resp struct {
		Result *struct {
			Status string `json:"status"`
		} `json:"result"`
	}
	if err := client.CallExt(ctx, InterjectMethod, params, &resp); err != nil {
		return ClassifyError(err, false)
	}
	if resp.Result == nil || resp.Result.Status != "queued" {
		return &provider.AdapterError{
			Driver:  domain.DriverGrok,
			Code:    fmt.Sprintf("%d", acp.ErrCodeInternalError),
			Class:   domain.FailureClassProviderError,
			Message: "Grok did not queue the interjection.",
			Err:     provider.ErrSteerDeclined,
		}
	}

	runID := turnCtx.RunID
	ptID := turnCtx.ProviderThreadID
	turnID := turnCtx.ProviderTurnID
	s.Emit(provider.ProviderEvent{
		Type:             provider.EventSteerUpdated,
		ThreadID:         turnCtx.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &turnID,
		SteerStatus:      "completed",
	})
	return nil
}

func ClassifyError(err error, beforePrompt bool) *provider.AdapterError {
	if err == nil {
		return nil
	}
	var ae *provider.AdapterError
	if errors.As(err, &ae) {
		return ae
	}
	var rpcErr *acp.RPCError
	if errors.As(err, &rpcErr) && rpcErr.Code == RateLimitedErrorCode {
		msg := strings.TrimSpace(rpcErr.Message)
		if msg == "" {
			msg = "Grok usage limit reached. Try again later."
		}
		return &provider.AdapterError{
			Driver:              domain.DriverGrok,
			Code:                fmt.Sprintf("%d", RateLimitedErrorCode),
			Class:               domain.FailureClassUsageLimit,
			Message:             msg,
			Retryable:           true,
			RefusedBeforePrompt: beforePrompt,
			Err:                 err,
		}
	}
	return nil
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
