package acpregistry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/acp"
)

const (
	MaxModels                  = 256
	ModelDiscoveryBatchSize    = 24
	DefaultProbeTimeout        = 60 * time.Second
	DefaultAdvertisementGrace  = 5 * time.Second
	ProbeSessionDeleteTimeout  = 5 * time.Second
	ModelDiscoveryBatchTimeout = 30 * time.Second
)

type ProbeModel struct {
	ID              string                          `json:"id"`
	Name            string                          `json:"name"`
	Description     string                          `json:"description,omitempty"`
	ReasoningEffort *provider.ModelOptionDescriptor `json:"reasoningEffort,omitempty"`
	HasNoReasoning  bool                            `json:"-"`
}

type SlashCommand struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	InputHint   string `json:"inputHint,omitempty"`
}

type Skill struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Path        string `json:"path"`
	Scope       string `json:"scope"`
	Enabled     bool   `json:"enabled"`
}

type AvailableCommands struct {
	SlashCommands []SlashCommand
	Skills        []Skill
}

type LiveConfiguration struct {
	Models                []ProbeModel
	CurrentModelID        string
	ConfigOptions         []provider.ModelOptionDescriptor
	ModelOptionIDs        []string
	ModelsFromModelSelect bool
}

type ConfigurationProbeResult struct {
	InstanceID            domain.ProviderInstanceID
	Ready                 bool
	ExecutablePath        string
	Icon                  string
	AgentVersion          string
	AuthMethods           []ProbeAuthMethod
	Models                []ProbeModel
	CurrentModelID        string
	ConfigOptions         []provider.ModelOptionDescriptor
	ModelOptionIDs        []string
	ModelsFromModelSelect bool
	SessionManagement     SessionManagementCapabilities
	SlashCommands         []SlashCommand
	Skills                []Skill
	LearnedModelOptions   map[string][]provider.ModelOptionDescriptor
}

type probeModelWire struct {
	ModelID     string         `json:"modelId"`
	Name        string         `json:"name"`
	Description *string        `json:"description,omitempty"`
	Meta        map[string]any `json:"_meta,omitempty"`
}

type probeModelStateWire struct {
	CurrentModelID  string           `json:"currentModelId"`
	AvailableModels []probeModelWire `json:"availableModels"`
}

type probeSessionResponse struct {
	SessionID     string                    `json:"sessionId"`
	Modes         *acp.SessionModeState     `json:"modes,omitempty"`
	Models        *probeModelStateWire      `json:"models,omitempty"`
	ConfigOptions []acp.SessionConfigOption `json:"configOptions,omitempty"`
}

var authFailurePattern = regexp.MustCompile(`(?i)\b(?:authenticat(?:e|ed|es|ing|ion)|credentials?|log(?:[\s-]+)?in)\b`)

func ProbeEnvironment(env map[string]string) map[string]string {
	out := effectiveEnvironment(env)
	out["MISE_OFFLINE"] = "1"
	return out
}

func findModelConfigOption(opts []acp.SessionConfigOption) *acp.SessionConfigOption {
	for i := range opts {
		if strings.TrimSpace(opts[i].Category) == "model" && opts[i].Type == "select" {
			cp := opts[i]
			return &cp
		}
	}
	return nil
}

func AdvertisesModelCatalog(configOptions []acp.SessionConfigOption, modelState *probeModelStateWire) bool {
	if opt := findModelConfigOption(configOptions); opt != nil && len(opt.SelectChoices()) > 1 {
		return true
	}
	return modelState != nil && len(modelState.AvailableModels) > 1
}

func advertisedReasoningEffort(
	effortOption *acp.SessionConfigOption,
	meta map[string]any,
) (*provider.ModelOptionDescriptor, bool, bool) {
	if effortOption == nil || effortOption.Type != "select" || len(meta) == 0 {
		return nil, false, false
	}
	if supports, ok := meta["supportsReasoningEffort"].(bool); ok && !supports {
		return nil, true, true
	}
	rawLevels, ok := meta["reasoningEfforts"].([]any)
	if !ok {
		return nil, false, false
	}
	choices := make([]acp.SessionConfigSelectOption, 0, len(rawLevels))
	for _, item := range rawLevels {
		obj, ok := asMap(item)
		if !ok {
			continue
		}
		val, ok := obj["value"].(string)
		if !ok {
			continue
		}
		label := stringField(obj, "label")
		if label == "" {
			label = val
		}
		choices = append(choices, acp.SessionConfigSelectOption{
			Value: val,
			Name:  label,
		})
	}
	curVal := stringField(meta, "reasoningEffort")
	curRaw, _ := json.Marshal(curVal)
	optsRaw, _ := json.Marshal(choices)
	synth := *effortOption
	synth.CurrentValue = curRaw
	synth.Options = optsRaw
	descs := acp.ProviderOptionDescriptors([]acp.SessionConfigOption{synth}, nil)
	if len(descs) == 0 {
		return nil, true, true
	}
	return &descs[0], false, true
}

func NormalizeLiveConfiguration(
	configOptions []acp.SessionConfigOption,
	modeState *acp.SessionModeState,
	modelState *probeModelStateWire,
) LiveConfiguration {
	normalizedOpts := make([]acp.SessionConfigOption, len(configOptions))
	for i, opt := range configOptions {
		if opt.ID == "" && opt.ConfigID != "" {
			opt.ID = opt.ConfigID
		}
		normalizedOpts[i] = opt
	}

	modelOpt := findModelConfigOption(normalizedOpts)
	rawCurrent := ""
	var candidates []ProbeModel
	if modelOpt != nil {
		rawCurrent = modelOpt.CurrentStringValue()
		for _, ch := range modelOpt.SelectChoices() {
			desc := ""
			if ch.Description != nil {
				desc = *ch.Description
			}
			candidates = append(candidates, ProbeModel{
				ID:          ch.Value,
				Name:        ch.Name,
				Description: desc,
			})
		}
	} else if modelState != nil {
		rawCurrent = modelState.CurrentModelID
		for _, m := range modelState.AvailableModels {
			desc := ""
			if m.Description != nil {
				desc = *m.Description
			}
			candidates = append(candidates, ProbeModel{
				ID:          m.ModelID,
				Name:        m.Name,
				Description: desc,
			})
		}
	}

	boundedCurrent, ok := boundedOpaque(rawCurrent, MaxProbeIDLength)
	if !ok {
		boundedCurrent = ""
	}
	models := normalizeProbeModels(candidates, boundedCurrent)

	var effortOpt *acp.SessionConfigOption
	for i := range normalizedOpts {
		if strings.TrimSpace(normalizedOpts[i].Category) == "thought_level" {
			cp := normalizedOpts[i]
			effortOpt = &cp
			break
		}
	}
	if effortOpt == nil {
		for i := range normalizedOpts {
			if acp.IsThoughtLevelOption(normalizedOpts[i]) {
				cp := normalizedOpts[i]
				effortOpt = &cp
				break
			}
		}
	}

	if modelState != nil && effortOpt != nil {
		metaByID := make(map[string]map[string]any, len(modelState.AvailableModels))
		for _, m := range modelState.AvailableModels {
			metaByID[m.ModelID] = m.Meta
		}
		for i := range models {
			if desc, none, has := advertisedReasoningEffort(effortOpt, metaByID[models[i].ID]); has {
				if none {
					models[i].HasNoReasoning = true
				} else {
					models[i].ReasoningEffort = desc
				}
			}
		}
	}

	descriptors := acp.ProviderOptionDescriptors(normalizedOpts, modeState)
	modelOptIDSet := make(map[string]struct{})
	for _, opt := range normalizedOpts {
		if acp.IsThoughtLevelOption(opt) || strings.TrimSpace(opt.Category) == "model_config" {
			modelOptIDSet[opt.EffectiveID()] = struct{}{}
		}
	}
	var modelOptionIDs []string
	for _, d := range descriptors {
		if _, isModelOpt := modelOptIDSet[d.ID]; isModelOpt {
			modelOptionIDs = append(modelOptionIDs, d.ID)
		}
	}

	resolvedCurrent := ""
	for _, m := range models {
		if m.ID == boundedCurrent {
			resolvedCurrent = boundedCurrent
			break
		}
	}

	return LiveConfiguration{
		Models:                models,
		CurrentModelID:        resolvedCurrent,
		ConfigOptions:         descriptors,
		ModelOptionIDs:        modelOptionIDs,
		ModelsFromModelSelect: modelOpt != nil,
	}
}

func normalizeProbeModels(candidates []ProbeModel, currentModelID string) []ProbeModel {
	seen := make(map[string]struct{}, len(candidates))
	out := make([]ProbeModel, 0, min(len(candidates), MaxModels))
	for _, cand := range candidates {
		if len(out) == MaxModels {
			break
		}
		id, ok := boundedOpaque(cand.ID, MaxProbeIDLength)
		if !ok {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, normalizeSingleProbeModel(id, cand))
	}
	if currentModelID != "" && len(out) == MaxModels {
		if _, ok := seen[currentModelID]; !ok {
			for _, cand := range candidates {
				if cand.ID == currentModelID {
					out[MaxModels-1] = normalizeSingleProbeModel(currentModelID, cand)
					break
				}
			}
		}
	}
	return out
}

func normalizeSingleProbeModel(id string, cand ProbeModel) ProbeModel {
	name := boundedText(cand.Name, MaxProbeNameLength)
	if name == "" {
		name = id
	}
	return ProbeModel{
		ID:          id,
		Name:        name,
		Description: boundedText(cand.Description, MaxProbeDescLength),
	}
}

func NormalizeCommands(commands []acp.AvailableCommand) AvailableCommands {
	seen := make(map[string]struct{}, len(commands))
	var slash []SlashCommand
	var skills []Skill
	for _, cmd := range commands {
		name, ok := boundedOpaque(cmd.Name, MaxProbeIDLength)
		if !ok {
			continue
		}
		key := strings.ToLower(name)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		desc := boundedText(cmd.Description, MaxProbeDescLength)
		hint := ""
		if cmd.Input != nil {
			hint = boundedText(cmd.Input.Hint, MaxProbeDescLength)
		}
		if strings.HasPrefix(name, "$") {
			skillName, ok := boundedOpaque(name[1:], MaxProbeIDLength)
			if !ok {
				continue
			}
			skills = append(skills, Skill{
				Name:        skillName,
				Description: desc,
				Path:        "acp://skill/" + url.PathEscape(skillName),
				Scope:       "agent",
				Enabled:     true,
			})
		} else {
			slash = append(slash, SlashCommand{
				Name:        name,
				Description: desc,
				InputHint:   hint,
			})
		}
	}
	return AvailableCommands{SlashCommands: slash, Skills: skills}
}

func CurrentModelSpecificOptions(cfg LiveConfiguration) (string, []provider.ModelOptionDescriptor, bool) {
	if cfg.CurrentModelID == "" || (len(cfg.ConfigOptions) == 0 && !cfg.ModelsFromModelSelect) {
		return "", nil, false
	}
	idSet := make(map[string]struct{}, len(cfg.ModelOptionIDs))
	for _, id := range cfg.ModelOptionIDs {
		idSet[id] = struct{}{}
	}
	var opts []provider.ModelOptionDescriptor
	for _, desc := range cfg.ConfigOptions {
		if _, ok := idSet[desc.ID]; ok {
			opts = append(opts, desc)
		}
	}
	return cfg.CurrentModelID, opts, true
}

type LearnedModelOptionsStore struct {
	filePath string
	binding  string

	mu      sync.Mutex
	version string
	models  map[string][]provider.ModelOptionDescriptor
	saved   *storedLearnedModelOptions
}

type storedLearnedModelOptions struct {
	Binding string                                      `json:"binding"`
	Version string                                      `json:"version"`
	Models  map[string][]provider.ModelOptionDescriptor `json:"models"`
}

func NewLearnedModelOptionsStore(cacheDir string, instanceID domain.ProviderInstanceID, settings Settings) *LearnedModelOptionsStore {
	idHash := sha256HexString([]byte(string(instanceID)))
	filePath := filepath.Join(cacheDir, fmt.Sprintf("acp-model-options-%s.json", idHash))
	norm := NormalizeSettings(settings)
	bindBytes, _ := json.Marshal(map[string]any{
		"source":       norm.Source,
		"agentId":      norm.AgentID,
		"commandPath":  norm.CommandPath,
		"commandArgs":  norm.CommandArgs,
		"distribution": norm.Distribution,
	})
	binding := sha256HexString(bindBytes)
	store := &LearnedModelOptionsStore{
		filePath: filePath,
		binding:  binding,
		models:   make(map[string][]provider.ModelOptionDescriptor),
	}
	if data, err := os.ReadFile(filePath); err == nil {
		var saved storedLearnedModelOptions
		if json.Unmarshal(data, &saved) == nil && saved.Binding == binding {
			if saved.Models == nil {
				saved.Models = make(map[string][]provider.ModelOptionDescriptor)
			}
			store.saved = &saved
		}
	}
	return store
}

func (s *LearnedModelOptionsStore) SetVersion(version string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if version == "" || version == s.version {
		return
	}
	next := make(map[string][]provider.ModelOptionDescriptor)
	if s.saved != nil && s.saved.Version == version {
		for k, v := range s.saved.Models {
			next[k] = append([]provider.ModelOptionDescriptor(nil), v...)
		}
	}
	if s.version == "" {
		for k, v := range s.models {
			next[k] = append([]provider.ModelOptionDescriptor(nil), v...)
		}
	}
	s.version = version
	s.models = next
	s.saved = nil
	_ = s.persistLocked()
}

func (s *LearnedModelOptionsStore) Learn(modelID string, options []provider.ModelOptionDescriptor, source string) {
	if modelID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.models[modelID]; exists && source == "discovered" {
		return
	}
	cp := make([]provider.ModelOptionDescriptor, len(options))
	copy(cp, options)
	s.models[modelID] = cp
	_ = s.persistLocked()
}

func (s *LearnedModelOptionsStore) Snapshot() map[string][]provider.ModelOptionDescriptor {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string][]provider.ModelOptionDescriptor, len(s.models))
	for k, v := range s.models {
		out[k] = append([]provider.ModelOptionDescriptor(nil), v...)
	}
	return out
}

func (s *LearnedModelOptionsStore) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.models = make(map[string][]provider.ModelOptionDescriptor)
	s.saved = nil
	_ = s.persistLocked()
}

func (s *LearnedModelOptionsStore) persistLocked() error {
	payload := storedLearnedModelOptions{
		Binding: s.binding,
		Version: s.version,
		Models:  s.models,
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return writeFileAtomically(s.filePath, b, 0o644)
}

type ProbeInput struct {
	InstanceID          domain.ProviderInstanceID
	Settings            Settings
	Cwd                 string
	Env                 map[string]string
	Timeout             time.Duration
	GraceWindow         time.Duration
	AllowTerminalAuth   bool
	DiscoverModelOpts   bool
	DiscoveryBatchSize  int
	LearnedOptionsStore *LearnedModelOptionsStore
	OnURLElicitation    func(ctx context.Context, action URLAuthAction) (bool, error)
}

func classifyProbeFailure(err error, authMethods []ProbeAuthMethod, authAction *URLAuthAction) *RegistryError {
	var regErr *RegistryError
	if errors.As(err, &regErr) {
		return regErr
	}
	authFailed := false
	var rpcErr *acp.RPCError
	if errors.As(err, &rpcErr) && rpcErr.Code == acp.ErrCodeAuthRequired {
		authFailed = true
	}
	if !authFailed && err != nil && authFailurePattern.MatchString(err.Error()) {
		authFailed = true
	}
	reason := ErrReasonProbeFailed
	msg := "The ACP agent could not create a test session."
	if authFailed {
		reason = ErrReasonAuthenticationFailed
		msg = "The ACP agent could not complete authentication."
	}
	return &RegistryError{
		Reason:      reason,
		Message:     msg,
		AuthMethods: authMethods,
		AuthAction:  authAction,
		Cause:       err,
	}
}

func ProbeConfiguration(ctx context.Context, catalog *Catalog, input ProbeInput) (*ConfigurationProbeResult, error) {
	timeout := input.Timeout
	if timeout <= 0 {
		timeout = DefaultProbeTimeout
	}
	grace := input.GraceWindow
	if grace <= 0 {
		grace = DefaultAdvertisementGrace
	}
	batchSize := input.DiscoveryBatchSize
	if batchSize <= 0 {
		batchSize = ModelDiscoveryBatchSize
	}

	probeEnv := ProbeEnvironment(input.Env)
	spec := DetectSpecialization(input.Settings)
	probeEnv = ApplySpecializationEnv(probeEnv, spec)

	resolved, err := catalog.Resolve(ctx, input.Settings, input.Cwd, probeEnv)
	if err != nil {
		return nil, err
	}
	if resolved.RuntimeTempDir != "" {
		defer os.RemoveAll(resolved.RuntimeTempDir)
	}

	spawn, dshCleanup, err := IsolateDeepSeekProbeHistory(input.Settings.CommandPath, resolved.Spawn)
	if err != nil {
		return nil, err
	}
	defer dshCleanup()

	setupCtx, setupCancel := context.WithTimeout(ctx, timeout)
	defer setupCancel()

	transport, err := acp.SpawnTransport(setupCtx, spawn)
	if err != nil {
		return nil, classifyProbeFailure(err, nil, nil)
	}
	defer transport.Close()

	var (
		mu              sync.Mutex
		authMethods     []ProbeAuthMethod
		authAction      *URLAuthAction
		latestCommands  AvailableCommands
		latestCfgOpts   []acp.SessionConfigOption
		hasCfgUpdate    bool
		commandsReadyCh = make(chan struct{})
		modelsReadyCh   = make(chan struct{})
		commandsOnce    sync.Once
		modelsOnce      sync.Once
	)

	reqHandler := makeAuthURLElicitationHandler(input.OnURLElicitation, func(action URLAuthAction) {
		mu.Lock()
		cp := action
		authAction = &cp
		mu.Unlock()
	})
	notifHandler := func(method string, params json.RawMessage) {
		if method != acp.MethodSessionUpdate {
			return
		}
		var notif acp.SessionNotification
		if json.Unmarshal(params, &notif) != nil {
			return
		}
		upd, err := acp.ParseSessionUpdate(notif.Update)
		if err != nil || upd == nil {
			return
		}
		switch upd.SessionUpdate {
		case "available_commands_update":
			mu.Lock()
			latestCommands = NormalizeCommands(upd.AvailableCommands)
			mu.Unlock()
			commandsOnce.Do(func() { close(commandsReadyCh) })
		case "config_option_update":
			mu.Lock()
			latestCfgOpts = append([]acp.SessionConfigOption(nil), upd.ConfigOptions...)
			hasCfgUpdate = true
			mu.Unlock()
			if AdvertisesModelCatalog(upd.ConfigOptions, nil) {
				modelsOnce.Do(func() { close(modelsReadyCh) })
			}
		}
	}

	transport.SetHandlers(reqHandler, notifHandler, nil)
	transport.Start()

	initInfo, err := initializeWire(
		setupCtx,
		transport,
		acp.Implementation{Name: ProbeClientName, Version: DefaultClientVersion},
		authClientCapabilities(input.AllowTerminalAuth),
	)
	if err != nil {
		return nil, classifyProbeFailure(err, nil, nil)
	}

	spawnCtx := &AuthSpawnContext{Command: resolved.Spawn.Command, Args: resolved.Spawn.Args}
	authMethods = NormalizeAuthMethods(initInfo.Parsed.AuthMethods, spawnCtx)

	var sessResp probeSessionResponse
	newSessReq := acp.NewSessionRequest{
		Cwd:        input.Cwd,
		MCPServers: []acp.MCPServer{},
	}
	if err := transport.Call(setupCtx, acp.MethodSessionNew, newSessReq, &sessResp); err != nil {
		mu.Lock()
		capturedAction := authAction
		mu.Unlock()
		return nil, classifyProbeFailure(err, authMethods, capturedAction)
	}
	if strings.TrimSpace(sessResp.SessionID) == "" {
		return nil, classifyProbeFailure(errors.New("acp session/new returned empty sessionId"), authMethods, nil)
	}

	if initInfo.SessionManagement.CanDelete {
		defer func() {
			delCtx, cancel := context.WithTimeout(context.Background(), ProbeSessionDeleteTimeout)
			defer cancel()
			_ = transport.Call(delCtx, acp.MethodSessionDelete, map[string]any{"sessionId": sessResp.SessionID}, nil)
		}()
	}

	hasInitialModels := AdvertisesModelCatalog(sessResp.ConfigOptions, sessResp.Models)
	waitGrace(setupCtx, grace, hasInitialModels, modelsReadyCh, commandsReadyCh)

	mu.Lock()
	cfgOpts := sessResp.ConfigOptions
	if hasCfgUpdate {
		cfgOpts = latestCfgOpts
	}
	cmds := latestCommands
	mu.Unlock()

	liveCfg := NormalizeLiveConfiguration(cfgOpts, sessResp.Modes, sessResp.Models)

	agentVersion := ""
	if initInfo.Parsed != nil && initInfo.Parsed.AgentInfo != nil {
		agentVersion = boundedText(initInfo.Parsed.AgentInfo.Version, MaxProbeIDLength)
	}
	icon := ""
	if resolved.Agent != nil {
		icon = resolved.Agent.Icon
	}

	learnedMap := make(map[string][]provider.ModelOptionDescriptor)
	if input.LearnedOptionsStore != nil {
		if agentVersion != "" {
			input.LearnedOptionsStore.SetVersion(agentVersion)
		}
		if curModel, curOpts, ok := CurrentModelSpecificOptions(liveCfg); ok {
			input.LearnedOptionsStore.Learn(curModel, curOpts, "discovered")
		}
	}
	if curModel, curOpts, ok := CurrentModelSpecificOptions(liveCfg); ok {
		learnedMap[curModel] = curOpts
	}

	if input.DiscoverModelOpts {
		discoverModelOptionsInSession(
			ctx,
			transport,
			sessResp.SessionID,
			cfgOpts,
			sessResp.Modes,
			liveCfg,
			batchSize,
			input.LearnedOptionsStore,
			learnedMap,
		)
	}

	if input.LearnedOptionsStore != nil {
		for k, v := range input.LearnedOptionsStore.Snapshot() {
			learnedMap[k] = v
		}
	}

	return &ConfigurationProbeResult{
		InstanceID:            input.InstanceID,
		Ready:                 true,
		ExecutablePath:        resolved.Spawn.Command,
		Icon:                  icon,
		AgentVersion:          agentVersion,
		AuthMethods:           authMethods,
		Models:                liveCfg.Models,
		CurrentModelID:        liveCfg.CurrentModelID,
		ConfigOptions:         liveCfg.ConfigOptions,
		ModelOptionIDs:        liveCfg.ModelOptionIDs,
		ModelsFromModelSelect: liveCfg.ModelsFromModelSelect,
		SessionManagement:     initInfo.SessionManagement,
		SlashCommands:         cmds.SlashCommands,
		Skills:                cmds.Skills,
		LearnedModelOptions:   learnedMap,
	}, nil
}

func waitGrace(
	ctx context.Context,
	grace time.Duration,
	hasInitialModels bool,
	modelsReadyCh <-chan struct{},
	commandsReadyCh <-chan struct{},
) {
	if grace <= 0 {
		return
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()

	needModels := !hasInitialModels
	needCommands := true
	for needModels || needCommands {
		var mCh <-chan struct{}
		if needModels {
			mCh = modelsReadyCh
		}
		var cCh <-chan struct{}
		if needCommands {
			cCh = commandsReadyCh
		}
		select {
		case <-mCh:
			needModels = false
		case <-cCh:
			needCommands = false
		case <-timer.C:
			return
		case <-ctx.Done():
			return
		}
	}
}

func discoverModelOptionsInSession(
	ctx context.Context,
	transport *acp.Transport,
	sessionID string,
	initialConfigOpts []acp.SessionConfigOption,
	modeState *acp.SessionModeState,
	initialLive LiveConfiguration,
	batchSize int,
	store *LearnedModelOptionsStore,
	learned map[string][]provider.ModelOptionDescriptor,
) {
	modelOpt := findModelConfigOption(initialConfigOpts)
	if modelOpt == nil || initialLive.CurrentModelID == "" {
		return
	}
	originalModelID := initialLive.CurrentModelID
	offered := make(map[string]struct{})
	var candidateOrder []string
	for _, ch := range modelOpt.SelectChoices() {
		offered[ch.Value] = struct{}{}
		candidateOrder = append(candidateOrder, ch.Value)
	}

	attempted := map[string]struct{}{originalModelID: {}}
	defer func() {
		if len(attempted) <= 1 {
			return
		}
		restoreCtx, cancel := context.WithTimeout(context.Background(), ProbeSessionDeleteTimeout)
		defer cancel()
		_ = transport.Call(restoreCtx, acp.MethodSessionSetConfigOption, acp.SetSessionConfigOptionRequest{
			SessionID: sessionID,
			ConfigID:  modelOpt.EffectiveID(),
			Value:     originalModelID,
		}, nil)
	}()

	for {
		batch := make([]string, 0, batchSize)
		for _, id := range candidateOrder {
			if _, seen := attempted[id]; seen {
				continue
			}
			if _, ok := offered[id]; !ok {
				continue
			}
			if _, alreadyLearned := learned[id]; alreadyLearned {
				attempted[id] = struct{}{}
				continue
			}
			batch = append(batch, id)
			if len(batch) == batchSize {
				break
			}
		}
		if len(batch) == 0 {
			return
		}

		batchCtx, cancel := context.WithTimeout(ctx, ModelDiscoveryBatchTimeout)
		timedOut := false
		for _, modelID := range batch {
			attempted[modelID] = struct{}{}
			var resp acp.SetSessionConfigOptionResponse
			err := transport.Call(batchCtx, acp.MethodSessionSetConfigOption, acp.SetSessionConfigOptionRequest{
				SessionID: sessionID,
				ConfigID:  modelOpt.EffectiveID(),
				Value:     modelID,
			}, &resp)
			if err != nil {
				if batchCtx.Err() != nil {
					timedOut = true
					break
				}
				continue
			}
			cfg := NormalizeLiveConfiguration(resp.ConfigOptions, modeState, nil)
			if cfg.CurrentModelID == modelID {
				if _, opts, ok := CurrentModelSpecificOptions(cfg); ok {
					learned[modelID] = opts
					if store != nil {
						store.Learn(modelID, opts, "discovered")
					}
				}
			}
		}
		cancel()
		if timedOut || ctx.Err() != nil {
			return
		}
	}
}

func BuildModelInfos(probe *ConfigurationProbeResult, customModels []string) []provider.ModelInfo {
	if probe == nil {
		return nil
	}
	modelOptIDs := make(map[string]struct{}, len(probe.ModelOptionIDs))
	for _, id := range probe.ModelOptionIDs {
		modelOptIDs[id] = struct{}{}
	}
	var shared []provider.ModelOptionDescriptor
	sharedIDs := make(map[string]struct{})
	for _, desc := range probe.ConfigOptions {
		if _, isModelSpecific := modelOptIDs[desc.ID]; !isModelSpecific {
			shared = append(shared, desc)
			sharedIDs[desc.ID] = struct{}{}
		}
	}

	out := make([]provider.ModelInfo, 0, len(probe.Models)+len(customModels))
	seen := make(map[string]struct{}, len(probe.Models)+len(customModels))
	if len(probe.Models) == 0 {
		out = append(out, provider.ModelInfo{
			ID:                "default",
			DisplayName:       "Default",
			IsDefault:         true,
			Options:           append([]provider.ModelOptionDescriptor(nil), probe.ConfigOptions...),
			SupportsReasoning: hasReasoningDescriptor(probe.ConfigOptions),
		})
		seen["default"] = struct{}{}
	} else {
		for _, m := range probe.Models {
			seen[m.ID] = struct{}{}
			var opts []provider.ModelOptionDescriptor
			if m.ID == probe.CurrentModelID {
				opts = append([]provider.ModelOptionDescriptor(nil), probe.ConfigOptions...)
			} else {
				opts = append(opts, shared...)
				if learned, ok := probe.LearnedModelOptions[m.ID]; ok {
					for _, desc := range learned {
						if _, dup := sharedIDs[desc.ID]; dup {
							continue
						}
						if (m.ReasoningEffort != nil || m.HasNoReasoning) && desc.Kind == provider.ModelOptionSelect && desc.Role == "reasoning" {
							continue
						}
						opts = append(opts, desc)
					}
				}
				if m.ReasoningEffort != nil {
					opts = append(opts, *m.ReasoningEffort)
				}
			}
			out = append(out, provider.ModelInfo{
				ID:                m.ID,
				DisplayName:       m.Name,
				Description:       m.Description,
				IsDefault:         m.ID == probe.CurrentModelID,
				Options:           opts,
				SupportsReasoning: hasReasoningDescriptor(opts),
			})
		}
	}

	for _, cm := range customModels {
		id := strings.TrimSpace(cm)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, provider.ModelInfo{
			ID:                id,
			DisplayName:       id,
			IsCustom:          true,
			Options:           append([]provider.ModelOptionDescriptor(nil), probe.ConfigOptions...),
			SupportsReasoning: hasReasoningDescriptor(probe.ConfigOptions),
		})
	}
	return out
}

func hasReasoningDescriptor(opts []provider.ModelOptionDescriptor) bool {
	for _, opt := range opts {
		if opt.Role == "reasoning" {
			return true
		}
	}
	return false
}
