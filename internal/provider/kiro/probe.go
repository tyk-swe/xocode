package kiro

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/acp"
)

const (
	defaultVersionProbeTimeout = 10 * time.Second
	defaultAuthProbeTimeout    = 10 * time.Second
)

var (
	semverExtractPattern = regexp.MustCompile(`\bv?(\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?)\b`)

	claudeEffortLevels   = []string{"low", "medium", "high", "xhigh", "max"}
	claude46EffortLevels = []string{"low", "medium", "high", "max"}
	gpt56EffortLevels    = []string{"none", "low", "medium", "high", "xhigh", "max"}
	kimiK3EffortLevels   = []string{"low", "high", "max"}
	effortDisplayLabels  = map[string]string{
		"none":   "None",
		"low":    "Low",
		"medium": "Medium",
		"high":   "High",
		"xhigh":  "Extra High",
		"max":    "Max",
	}
	modelEffortTable = map[string]struct {
		levels       []string
		defaultLevel string
	}{
		"claude-fable-5.1":  {levels: claudeEffortLevels, defaultLevel: "high"},
		"claude-opus-5.5":   {levels: claudeEffortLevels, defaultLevel: "medium"},
		"claude-opus-5":     {levels: claudeEffortLevels, defaultLevel: "high"},
		"claude-opus-4.8":   {levels: claudeEffortLevels, defaultLevel: "high"},
		"claude-opus-4.7":   {levels: claudeEffortLevels, defaultLevel: "xhigh"},
		"claude-opus-4.6":   {levels: claude46EffortLevels, defaultLevel: "high"},
		"claude-sonnet-5.5": {levels: claudeEffortLevels, defaultLevel: "high"},
		"claude-sonnet-5":   {levels: claudeEffortLevels, defaultLevel: "high"},
		"claude-sonnet-4.6": {levels: claude46EffortLevels, defaultLevel: "high"},
		"gpt-5.6-sol":       {levels: gpt56EffortLevels, defaultLevel: "high"},
		"gpt-5.6-terra":     {levels: gpt56EffortLevels, defaultLevel: "high"},
		"gpt-5.6-luna":      {levels: gpt56EffortLevels, defaultLevel: "high"},
		"kimi-k3":           {levels: kimiK3EffortLevels, defaultLevel: "max"},
	}
)

type AuthInfo struct {
	Status string // "authenticated" | "unauthenticated" | "unknown"
	Type   string
	Label  string
	Email  string
}

func ProbeEnvironment(base map[string]string) map[string]string {
	out := cloneStringMap(base)
	if out == nil {
		out = make(map[string]string, 1)
	}
	out["MISE_OFFLINE"] = "1"
	return out
}

// AuthFromWhoami decodes only the first line of `kiro-cli whoami --format json`,
// because IAM Identity Center appends a plain-text `Profile:` block after the JSON object.
func AuthFromWhoami(exitCode int, stdout string, hasOutput bool, env map[string]string) AuthInfo {
	if !hasOutput {
		return AuthInfo{Status: "unknown"}
	}
	if exitCode != 0 {
		if strings.Contains(stdout, `"account":null`) {
			return AuthInfo{Status: "unauthenticated"}
		}
		return AuthInfo{Status: "unknown"}
	}

	trimmed := strings.TrimLeftFunc(stdout, unicode.IsSpace)
	firstLine, _, _ := strings.Cut(trimmed, "\n")
	firstLine = strings.TrimSpace(firstLine)

	var whoami struct {
		AccountType *string `json:"accountType"`
		Email       *string `json:"email"`
	}
	_ = json.Unmarshal([]byte(firstLine), &whoami)

	apiKeySet := false
	if v, ok := env[EnvAPIKey]; ok {
		apiKeySet = strings.TrimSpace(v) != ""
	} else {
		apiKeySet = strings.TrimSpace(os.Getenv(EnvAPIKey)) != ""
	}

	if (whoami.AccountType != nil && *whoami.AccountType == "ApiKey") || apiKeySet {
		return AuthInfo{
			Status: "authenticated",
			Type:   "api_key",
			Label:  "Kiro API key",
		}
	}
	email := ""
	if whoami.Email != nil {
		email = strings.TrimSpace(*whoami.Email)
	}
	return AuthInfo{
		Status: "authenticated",
		Label:  "Kiro account",
		Email:  email,
	}
}

func ModelsFromList(exitCode int, stdout string) ([]provider.ModelInfo, bool) {
	if exitCode != 0 {
		return nil, false
	}
	var payload struct {
		Models []struct {
			ModelID   string `json:"model_id"`
			ModelName string `json:"model_name,omitempty"`
		} `json:"models"`
		DefaultModel string `json:"default_model,omitempty"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &payload); err != nil || len(payload.Models) == 0 {
		return nil, false
	}

	defaultID := strings.TrimSpace(payload.DefaultModel)
	if defaultID == "" {
		defaultID = FallbackDefaultModel
	}

	listedDefaultIdx := -1
	for i, m := range payload.Models {
		if m.ModelID == defaultID {
			listedDefaultIdx = i
			break
		}
	}

	defaultDisplayName := "Kiro default"
	if listedDefaultIdx >= 0 {
		if name := strings.TrimSpace(payload.Models[listedDefaultIdx].ModelName); name != "" {
			defaultDisplayName = name
		} else {
			defaultDisplayName = payload.Models[listedDefaultIdx].ModelID
		}
	}
	defaultModel := provider.ModelInfo{
		ID:          DefaultModelSlug,
		DisplayName: defaultDisplayName,
		Aliases:     []string{defaultID},
		IsDefault:   true,
	}

	models := make([]provider.ModelInfo, 0, len(payload.Models)+1)
	if listedDefaultIdx < 0 {
		models = append(models, defaultModel)
	}
	for i, m := range payload.Models {
		if i == listedDefaultIdx {
			models = append(models, defaultModel)
			continue
		}
		name := strings.TrimSpace(m.ModelName)
		if name == "" {
			name = m.ModelID
		}
		info := provider.ModelInfo{
			ID:          m.ModelID,
			DisplayName: name,
		}
		if effortOpt := effortDescriptorForModel(m.ModelID); effortOpt != nil {
			info.SupportsReasoning = true
			info.Options = []provider.ModelOptionDescriptor{*effortOpt}
		}
		models = append(models, info)
	}
	return models, true
}

func DefaultModelID(models []provider.ModelInfo) string {
	for _, m := range models {
		if m.ID == DefaultModelSlug && len(m.Aliases) > 0 && strings.TrimSpace(m.Aliases[0]) != "" {
			return strings.TrimSpace(m.Aliases[0])
		}
	}
	return FallbackDefaultModel
}

func effortDescriptorForModel(modelID string) *provider.ModelOptionDescriptor {
	spec, ok := modelEffortTable[modelID]
	if !ok {
		return nil
	}
	choices := make([]provider.ModelOptionChoice, len(spec.levels))
	for i, lvl := range spec.levels {
		label := effortDisplayLabels[lvl]
		if label == "" {
			label = lvl
		}
		choices[i] = provider.ModelOptionChoice{
			ID:        lvl,
			Label:     label,
			IsDefault: lvl == spec.defaultLevel,
		}
	}
	return &provider.ModelOptionDescriptor{
		ID:           "reasoningEffort",
		Label:        "Reasoning",
		Kind:         provider.ModelOptionSelect,
		Role:         "reasoning",
		Choices:      choices,
		CurrentValue: spec.defaultLevel,
	}
}

func AgentDescriptorFromTemplate(raw json.RawMessage) *provider.ModelOptionDescriptor {
	if len(raw) == 0 {
		return nil
	}
	var tmpl struct {
		ConfigOptions []struct {
			ID           string `json:"id"`
			Type         string `json:"type"`
			CurrentValue any    `json:"currentValue"`
			Options      []struct {
				Value       string  `json:"value"`
				Name        string  `json:"name"`
				Description *string `json:"description"`
			} `json:"options"`
		} `json:"configOptions"`
	}
	if err := json.Unmarshal(raw, &tmpl); err != nil {
		return nil
	}
	for _, opt := range tmpl.ConfigOptions {
		if opt.ID != AgentConfigID || opt.Type != "select" {
			continue
		}
		defaultAgent, _ := opt.CurrentValue.(string)
		choices := make([]provider.ModelOptionChoice, 0, len(opt.Options))
		hasDefault := false
		for _, ch := range opt.Options {
			id := strings.TrimSpace(ch.Value)
			if id == "" {
				continue
			}
			label := strings.TrimSpace(ch.Name)
			if label == "" {
				label = id
			}
			desc := ""
			if ch.Description != nil {
				desc = strings.TrimSpace(*ch.Description)
			}
			isDef := id == defaultAgent
			if isDef {
				hasDefault = true
			}
			choices = append(choices, provider.ModelOptionChoice{
				ID:          id,
				Label:       label,
				Description: desc,
				IsDefault:   isDef,
			})
		}
		if len(choices) < 2 {
			return nil
		}
		desc := &provider.ModelOptionDescriptor{
			ID:      AgentConfigID,
			Label:   "Agent",
			Kind:    provider.ModelOptionSelect,
			Role:    "mode",
			Choices: choices,
		}
		if hasDefault {
			desc.CurrentValue = defaultAgent
		}
		return desc
	}
	return nil
}

func attachAgentDescriptor(models []provider.ModelInfo, agentOpt *provider.ModelOptionDescriptor) []provider.ModelInfo {
	if agentOpt == nil {
		return models
	}
	out := make([]provider.ModelInfo, len(models))
	for i, m := range models {
		cp := provider.CloneModelInfo(m)
		hasAgent := false
		for _, opt := range cp.Options {
			if opt.ID == agentOpt.ID {
				hasAgent = true
				break
			}
		}
		if !hasAgent {
			optCopy := *agentOpt
			optCopy.Choices = append([]provider.ModelOptionChoice(nil), agentOpt.Choices...)
			cp.Options = append(cp.Options, optCopy)
		}
		out[i] = cp
	}
	return out
}

func (a *Adapter) DiscoverModels(ctx context.Context) (provider.ModelCatalog, error) {
	res := a.probe(ctx)
	source := "fallback"
	if res.Available && len(res.Models) > 0 {
		source = "live"
	}
	return provider.ModelCatalog{
		Models:       res.Models,
		DefaultModel: res.DefaultModel,
		Source:       source,
	}, nil
}

func (a *Adapter) probe(ctx context.Context) provider.ProbeResult {
	builtIn := []provider.ModelInfo{{
		ID:          DefaultModelSlug,
		DisplayName: "Kiro default",
		IsDefault:   true,
	}}
	fallbackModels := mergeKiroModels(builtIn, a.cfg.CustomModels, nil)
	out := provider.ProbeResult{
		InstanceID:   a.cfg.InstanceID,
		Driver:       domain.DriverKiro,
		DisplayName:  a.cfg.DisplayName,
		DefaultModel: DefaultModelSlug,
		Models:       fallbackModels,
		Capabilities: a.Capabilities(),
	}

	bin := acp.ProbeBinary(ctx, a.cfg.BinaryPath)
	if !bin.Available {
		out.Error = "Kiro CLI (`kiro-cli`) is not installed or not on PATH."
		return out
	}
	out.Installed = true
	out.ExecutablePath = bin.ResolvedPath

	probeEnv := ProbeEnvironment(a.cfg.Env)

	verOut, verCode, verErr := a.runCLI(ctx, bin.ResolvedPath, []string{"--version"}, probeEnv, a.timeout(defaultVersionProbeTimeout))
	if verErr != nil {
		out.Error = "Failed to run `kiro-cli --version`."
		return out
	}
	version := extractSemver(verOut)
	out.Version = version
	if version != "" {
		out.Compatibility = provider.ResolveCompatibility(domain.DriverKiro, version)
	}
	if verCode != 0 {
		out.Error = "Kiro CLI is installed but failed to run."
		return out
	}

	whoamiOut, whoamiCode, whoamiErr := a.runCLI(ctx, bin.ResolvedPath, []string{"whoami", "--format", "json"}, probeEnv, a.timeout(defaultAuthProbeTimeout))
	auth := AuthFromWhoami(whoamiCode, whoamiOut, whoamiErr == nil, a.cfg.Env)
	if auth.Status == "unauthenticated" {
		out.Available = false
		out.Error = "Kiro CLI is installed but not signed in. Run `kiro-cli login`."
		return out
	}

	// Only run `--list-models` and `_kiro/config/template` when authenticated,
	// because `--list-models` launches a browser login when signed out.
	var listedModels []provider.ModelInfo
	var agentOpt *provider.ModelOptionDescriptor
	if auth.Status == "authenticated" {
		if listOut, listCode, listErr := a.runCLI(ctx, bin.ResolvedPath, []string{"chat", "--list-models", "--format", "json"}, probeEnv, a.timeout(defaultAuthProbeTimeout)); listErr == nil {
			if parsed, ok := ModelsFromList(listCode, listOut); ok {
				listedModels = parsed
			}
		}
		agentOpt = a.probeAgentsViaTemplate(ctx, bin.ResolvedPath, probeEnv)
	}

	baseModels := builtIn
	if len(listedModels) > 0 {
		baseModels = listedModels
	}
	merged := mergeKiroModels(baseModels, a.cfg.CustomModels, agentOpt)
	out.Models = merged
	if cfgDef := strings.TrimSpace(a.cfg.DefaultModel); cfgDef != "" {
		out.DefaultModel = cfgDef
	} else {
		out.DefaultModel = DefaultModelSlug
	}

	a.mu.Lock()
	a.defaultModelID = DefaultModelID(merged)
	a.mu.Unlock()

	out.Available = true
	if auth.Status == "authenticated" {
		out.Detail = "Kiro CLI ready"
	} else {
		out.Detail = "Could not confirm the Kiro sign-in. Run `kiro-cli whoami` to check."
	}
	return out
}

func mergeKiroModels(listed []provider.ModelInfo, customModels []string, agentOpt *provider.ModelOptionDescriptor) []provider.ModelInfo {
	seen := make(map[string]struct{}, len(listed)+len(customModels))
	out := make([]provider.ModelInfo, 0, len(listed)+len(customModels))
	for _, m := range listed {
		id := strings.TrimSpace(m.ID)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, provider.CloneModelInfo(m))
	}
	for _, raw := range customModels {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, provider.ModelInfo{
			ID:          id,
			DisplayName: id,
			IsCustom:    true,
		})
	}
	return attachAgentDescriptor(out, agentOpt)
}

func (a *Adapter) probeAgentsViaTemplate(ctx context.Context, binPath string, probeEnv map[string]string) *provider.ModelOptionDescriptor {
	probeCtx, cancel := context.WithTimeout(ctx, a.timeout(defaultAuthProbeTimeout))
	defer cancel()

	cwd := strings.TrimSpace(a.cfg.Workdir)
	if cwd == "" {
		if wd, err := os.Getwd(); err == nil {
			cwd = wd
		}
	}

	tr, err := acp.SpawnTransport(probeCtx, BuildSpawnSpec(binPath, cwd, probeEnv))
	if err != nil {
		return nil
	}
	client := acp.NewClient(tr, acp.ClientOptions{
		ClientInfo: acp.Implementation{
			Name:    ProbeClientName,
			Version: acp.DefaultClientVersion,
		},
	})
	client.Start()
	defer func() { _ = client.Close() }()

	if _, err := client.Initialize(probeCtx); err != nil {
		return nil
	}
	var raw json.RawMessage
	if err := client.CallExt(probeCtx, ConfigTemplateMethod, map[string]any{}, &raw); err != nil {
		return nil
	}
	return AgentDescriptorFromTemplate(raw)
}

func (a *Adapter) timeout(fallback time.Duration) time.Duration {
	if a.cfg.ProbeTimeout > 0 {
		return a.cfg.ProbeTimeout
	}
	return fallback
}

func (a *Adapter) runCLI(ctx context.Context, binPath string, args []string, env map[string]string, timeout time.Duration) (string, int, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(cmdCtx, binPath, args...)
	if strings.TrimSpace(a.cfg.Workdir) != "" {
		cmd.Dir = a.cfg.Workdir
	}
	cmd.Env = mergeProcessEnv(env)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err == nil {
		return stdout.String(), 0, nil
	}
	if cmdCtx.Err() != nil {
		return stdout.String(), -1, cmdCtx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return stdout.String(), exitErr.ExitCode(), nil
	}
	return stdout.String(), -1, err
}

func mergeProcessEnv(overrides map[string]string) []string {
	base := os.Environ()
	merged := make(map[string]string, len(base)+len(overrides))
	for _, entry := range base {
		if k, v, ok := strings.Cut(entry, "="); ok {
			merged[k] = v
		}
	}
	for k, v := range overrides {
		merged[k] = v
	}
	out := make([]string, 0, len(merged))
	for k, v := range merged {
		out = append(out, fmt.Sprintf("%s=%s", k, v))
	}
	return out
}

func extractSemver(text string) string {
	if m := semverExtractPattern.FindStringSubmatch(text); len(m) > 1 {
		return m[1]
	}
	return ""
}
