package grok

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/acp"
)

const (
	defaultVersionProbeTimeout = 10 * time.Second
	defaultAuthProbeTimeout    = 10 * time.Second
	defaultInitProbeTimeout    = 20 * time.Second
)

var (
	semverExtractPattern = regexp.MustCompile(`\bv?(\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?)\b`)
	loggedInPattern      = regexp.MustCompile(`(?i)you are logged in`)
	notLoggedInPattern   = regexp.MustCompile(`(?i)not authenticated|not logged in`)
	modelBulletPattern   = regexp.MustCompile(`^\s*[*-]\s+(\S+)(.*)$`)
	defaultTagPattern    = regexp.MustCompile(`(?i)\(default\)`)
	effortOrder          = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}
)

type initModelInfo struct {
	ModelID     string         `json:"modelId"`
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Meta        map[string]any `json:"_meta,omitempty"`
}

type initModelState struct {
	CurrentModelID  string          `json:"currentModelId"`
	AvailableModels []initModelInfo `json:"availableModels"`
}

type ModelsCLIOutput struct {
	Authenticated *bool
	Models        []provider.ModelInfo
}

type ReasoningOptions struct {
	Choices      []provider.ModelOptionChoice
	CurrentValue string
}

func ProbeEnvironment(base map[string]string) map[string]string {
	out := cloneStringMap(base)
	if out == nil {
		out = make(map[string]string, 3)
	}
	out["MISE_OFFLINE"] = "1"
	out[EnvDisableAutoUpdater] = "1"
	out[EnvOAuth2Referrer] = OAuth2Referrer
	return out
}

func ParseModelsCLIOutput(output string) ModelsCLIOutput {
	var auth *bool
	if loggedInPattern.MatchString(output) {
		t := true
		auth = &t
	} else if notLoggedInPattern.MatchString(output) {
		f := false
		auth = &f
	}

	seen := make(map[string]struct{})
	var models []provider.ModelInfo
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSuffix(line, "\r")
		m := modelBulletPattern.FindStringSubmatch(line)
		if len(m) < 2 {
			continue
		}
		slug := ResolveBaseModelID(m[1])
		if _, dup := seen[slug]; dup {
			continue
		}
		seen[slug] = struct{}{}
		models = append(models, provider.ModelInfo{
			ID:          slug,
			DisplayName: displayNameFromSlug(slug),
			IsDefault:   defaultTagPattern.MatchString(m[2]),
		})
	}
	return ModelsCLIOutput{
		Authenticated: auth,
		Models:        models,
	}
}

func displayNameFromSlug(slug string) string {
	parts := strings.FieldsFunc(slug, func(r rune) bool { return r == '-' || r == '_' })
	for i, p := range parts {
		if strings.EqualFold(p, "grok") {
			parts[i] = "Grok"
		}
	}
	return strings.Join(parts, " ")
}

func ReasoningOptionsFromModel(model initModelInfo) ReasoningOptions {
	if model.Meta == nil {
		return ReasoningOptions{}
	}
	if supported, ok := model.Meta["supportsReasoningEffort"].(bool); ok && !supported {
		return ReasoningOptions{}
	}
	currentEffort, _ := model.Meta["reasoningEffort"].(string)
	currentEffort = strings.TrimSpace(currentEffort)

	rawList, ok := model.Meta["reasoningEfforts"].([]any)
	if !ok || len(rawList) == 0 {
		return ReasoningOptions{}
	}

	type parsedOpt struct {
		value      string
		label      string
		desc       string
		advDefault bool
	}

	seen := make(map[string]struct{}, len(rawList))
	parsed := make([]parsedOpt, 0, len(rawList))
	for _, entry := range rawList {
		obj, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		rawVal, _ := obj["value"].(string)
		rawID, _ := obj["id"].(string)
		val := ""
		if v := strings.TrimSpace(rawVal); v != "" && IsValidReasoningEffortToken(v) {
			val = v
		} else if id := strings.TrimSpace(rawID); id != "" && IsValidReasoningEffortToken(id) {
			val = id
		}
		if val == "" {
			continue
		}
		if _, dup := seen[val]; dup {
			continue
		}
		seen[val] = struct{}{}
		label, _ := obj["label"].(string)
		label = strings.TrimSpace(label)
		if label == "" {
			label = val
		}
		desc, _ := obj["description"].(string)
		defBool := false
		if b, ok := obj["default"].(bool); ok && b {
			defBool = true
		}
		if b, ok := obj["isDefault"].(bool); ok && b {
			defBool = true
		}
		parsed = append(parsed, parsedOpt{
			value:      val,
			label:      label,
			desc:       strings.TrimSpace(desc),
			advDefault: defBool,
		})
	}
	if len(parsed) == 0 {
		return ReasoningOptions{}
	}

	currentValue := ""
	for _, p := range parsed {
		if p.value == currentEffort {
			currentValue = currentEffort
			break
		}
	}
	selectedDefault := ""
	for _, p := range parsed {
		if p.advDefault && p.value == currentValue {
			selectedDefault = p.value
			break
		}
	}
	if selectedDefault == "" {
		for _, p := range parsed {
			if p.advDefault {
				selectedDefault = p.value
				break
			}
		}
	}

	allRanked := true
	for _, p := range parsed {
		if effortRank(p.value) < 0 {
			allRanked = false
			break
		}
	}
	if allRanked {
		sort.SliceStable(parsed, func(i, j int) bool {
			return effortRank(parsed[i].value) < effortRank(parsed[j].value)
		})
	}

	choices := make([]provider.ModelOptionChoice, len(parsed))
	for i, p := range parsed {
		choices[i] = provider.ModelOptionChoice{
			ID:          p.value,
			Label:       p.label,
			Description: p.desc,
			IsDefault:   p.value == selectedDefault,
		}
	}
	effectiveCurrent := currentValue
	if effectiveCurrent == "" {
		effectiveCurrent = selectedDefault
	}
	return ReasoningOptions{
		Choices:      choices,
		CurrentValue: effectiveCurrent,
	}
}

func effortRank(val string) int {
	for i, tok := range effortOrder {
		if tok == val {
			return i
		}
	}
	return -1
}

func parseInitModelState(resp *acp.InitializeResponse) *initModelState {
	if resp == nil || resp.Meta == nil {
		return nil
	}
	rawState, ok := resp.Meta["modelState"]
	if !ok || rawState == nil {
		return nil
	}
	b, err := json.Marshal(rawState)
	if err != nil {
		return nil
	}
	var state initModelState
	if err := json.Unmarshal(b, &state); err != nil {
		return nil
	}
	return &state
}

func ModelsFromInitializeMeta(resp *acp.InitializeResponse) []provider.ModelInfo {
	state := parseInitModelState(resp)
	if state == nil || len(state.AvailableModels) == 0 {
		return nil
	}
	currentID := strings.TrimSpace(state.CurrentModelID)
	seen := make(map[string]struct{}, len(state.AvailableModels))
	out := make([]provider.ModelInfo, 0, len(state.AvailableModels))
	for _, m := range state.AvailableModels {
		slug := ResolveBaseModelID(m.ModelID)
		if slug == "" {
			continue
		}
		if _, dup := seen[slug]; dup {
			continue
		}
		seen[slug] = struct{}{}
		name := strings.TrimSpace(m.Name)
		if name == "" {
			name = slug
		}
		info := provider.ModelInfo{
			ID:          slug,
			DisplayName: name,
			Description: strings.TrimSpace(m.Description),
			IsDefault:   strings.TrimSpace(m.ModelID) == currentID,
		}
		if m.Meta != nil {
			if ctxWin, ok := m.Meta["totalContextTokens"].(float64); ok && ctxWin > 0 {
				info.ContextWindow = int(ctxWin)
			}
		}
		reasoning := ReasoningOptionsFromModel(m)
		if len(reasoning.Choices) > 0 {
			info.SupportsReasoning = true
			info.Options = []provider.ModelOptionDescriptor{{
				ID:           ReasoningEffortOptionID,
				Label:        "Reasoning",
				Kind:         provider.ModelOptionSelect,
				Role:         "reasoning",
				Choices:      reasoning.Choices,
				CurrentValue: reasoning.CurrentValue,
			}}
		}
		out = append(out, info)
	}
	return out
}

func SlashCommandsFromInitialize(resp *acp.InitializeResponse) []acp.AvailableCommand {
	byName := map[string]acp.AvailableCommand{
		"compact": {Name: "compact", Description: "Compact conversation history"},
	}
	order := []string{"compact"}

	if resp != nil && resp.Meta != nil {
		if rawCmds, ok := resp.Meta["availableCommands"]; ok {
			if b, err := json.Marshal(rawCmds); err == nil {
				var parsed []acp.AvailableCommand
				if err := json.Unmarshal(b, &parsed); err == nil {
					for _, cmd := range parsed {
						name := strings.TrimSpace(cmd.Name)
						lower := strings.ToLower(name)
						if name == "" || lower == "always-approve" || lower == "context" {
							continue
						}
						if _, exists := byName[name]; !exists {
							order = append(order, name)
						}
						cmd.Name = name
						cmd.Description = strings.TrimSpace(cmd.Description)
						byName[name] = cmd
					}
				}
			}
		}
	}

	out := make([]acp.AvailableCommand, 0, len(order))
	for _, name := range order {
		out = append(out, byName[name])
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
	fallbackModels := provider.MergeModelCatalog(
		[]provider.ModelInfo{{ID: DefaultModelSlug, DisplayName: "Grok Build"}},
		nil,
		a.cfg.CustomModels,
	)
	out := provider.ProbeResult{
		InstanceID:   a.cfg.InstanceID,
		Driver:       domain.DriverGrok,
		DisplayName:  a.cfg.DisplayName,
		DefaultModel: provider.ResolveDefaultModel(fallbackModels, a.cfg.DefaultModel),
		Models:       fallbackModels,
		Capabilities: a.Capabilities(),
	}

	bin := acp.ProbeBinary(ctx, a.cfg.BinaryPath)
	if !bin.Available {
		out.Error = "Grok CLI (`grok`) is not installed or not on PATH."
		return out
	}
	out.Installed = true
	out.ExecutablePath = bin.ResolvedPath

	probeEnv := ProbeEnvironment(a.cfg.Env)

	verOut, verCode, verErr := a.runCLI(ctx, bin.ResolvedPath, []string{"--version"}, probeEnv, a.timeout(defaultVersionProbeTimeout))
	if verErr != nil {
		if errors.Is(verErr, context.DeadlineExceeded) {
			out.Error = "Grok CLI is installed but timed out while running `grok --version`."
		} else {
			out.Error = "Failed to execute Grok CLI health check."
		}
		return out
	}
	version := extractSemver(verOut)
	out.Version = version
	if version != "" {
		out.Compatibility = provider.ResolveCompatibility(domain.DriverGrok, version)
	}
	if verCode != 0 {
		out.Error = "Grok CLI is installed but failed to run."
		return out
	}

	hasAPIKey := ResolveAuthMethod(a.cfg.Env) == AuthMethodAPIKey
	cliModels := a.probeModelsCLI(ctx, bin.ResolvedPath, probeEnv)
	if !hasAPIKey && cliModels.Authenticated != nil && !*cliModels.Authenticated {
		recheck := a.probeModelsCLI(ctx, bin.ResolvedPath, probeEnv)
		if recheck.Authenticated != nil {
			cliModels = recheck
		}
	}

	initModels, initErr := a.probeInitializeOnly(ctx, bin.ResolvedPath, probeEnv)
	discovered := initModels
	if len(discovered) == 0 {
		discovered = cliModels.Models
	}
	if len(discovered) > 0 {
		out.Models = provider.MergeModelCatalog(discovered, nil, a.cfg.CustomModels)
		out.DefaultModel = provider.ResolveDefaultModel(out.Models, a.cfg.DefaultModel)
	}

	if out.Compatibility != nil && out.Compatibility.Status == provider.CompatibilityBroken {
		out.Available = false
		out.Error = provider.BrokenVersionDetail("Grok CLI", version, out.Compatibility, "Run `grok update`")
		return out
	}

	if !hasAPIKey && cliModels.Authenticated != nil && !*cliModels.Authenticated {
		out.Available = false
		out.Error = "Grok CLI is installed but not logged in. Run `grok login`."
		return out
	}

	out.Available = true
	if initErr != nil {
		out.Detail = "Grok CLI is installed but ACP initialize failed. Model options may be incomplete."
	} else if len(discovered) == 0 {
		out.Detail = "Grok CLI did not list any models. Model options may be incomplete."
	} else {
		out.Detail = "Grok CLI ready"
	}
	return out
}

func (a *Adapter) probeModelsCLI(ctx context.Context, binPath string, probeEnv map[string]string) ModelsCLIOutput {
	output, code, err := a.runCLI(ctx, binPath, []string{"models"}, probeEnv, a.timeout(defaultAuthProbeTimeout))
	if err != nil || code != 0 {
		return ModelsCLIOutput{}
	}
	return ParseModelsCLIOutput(output)
}

func (a *Adapter) probeInitializeOnly(ctx context.Context, binPath string, probeEnv map[string]string) ([]provider.ModelInfo, error) {
	probeCtx, cancel := context.WithTimeout(ctx, a.timeout(defaultInitProbeTimeout))
	defer cancel()

	cwd := strings.TrimSpace(a.cfg.Workdir)
	if cwd == "" {
		if wd, err := os.Getwd(); err == nil {
			cwd = wd
		}
	}

	tr, err := acp.SpawnTransport(probeCtx, acp.ProcessSpec{
		Command: binPath,
		Args:    SpawnArgs(""),
		Cwd:     cwd,
		Env:     probeEnv,
	})
	if err != nil {
		return nil, err
	}

	client := acp.NewClient(tr, acp.ClientOptions{
		ClientInfo: acp.Implementation{
			Name:    ProbeClientName,
			Version: acp.DefaultClientVersion,
		},
		InitializeMeta: map[string]any{"clientType": "extension"},
	})
	client.Start()
	defer func() { _ = client.Close() }()

	initResp, err := client.Initialize(probeCtx)
	if err != nil {
		return nil, err
	}
	return ModelsFromInitializeMeta(initResp), nil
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
	combined := stdout.String()
	if stderr.Len() > 0 {
		if combined != "" {
			combined += "\n"
		}
		combined += stderr.String()
	}
	if err == nil {
		return combined, 0, nil
	}
	if cmdCtx.Err() != nil {
		return combined, -1, cmdCtx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return combined, exitErr.ExitCode(), nil
	}
	return combined, -1, err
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
