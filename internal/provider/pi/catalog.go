package pi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	DefaultModelSlug    = "default"
	StandardServiceTier = "default"
	minSupportedMajor   = 0
	minSupportedMinor   = 84
	minSupportedPatch   = 3
	recommendedMajor    = 1
	recommendedMinor    = 0
	recommendedPatch    = 0
	versionProbeTimeout = 10 * time.Second
	rpcDiscoveryTimeout = 30 * time.Second
)

var thinkingLevels = []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}

var thinkingLevelLabels = map[string]string{
	"off":     "Off",
	"minimal": "Minimal",
	"low":     "Low",
	"medium":  "Medium",
	"high":    "High",
	"xhigh":   "Extra High",
	"max":     "Max",
}

var semverPattern = regexp.MustCompile(`\b(\d+)\.(\d+)\.(\d+)(?:-[0-9A-Za-z.-]+)?\b`)

func DefaultModelInfo() provider.ModelInfo {
	return provider.ModelInfo{
		ID:          DefaultModelSlug,
		DisplayName: "Pi default",
		IsDefault:   true,
	}
}

func IsThinkingLevel(value string) bool {
	_, ok := thinkingLevelLabels[value]
	return ok
}

func ModelOptionsFromReported(model any, defaultThinking string) []provider.ModelOptionDescriptor {
	var descriptors []provider.ModelOptionDescriptor
	if desc, ok := thinkingDescriptor(model, defaultThinking); ok {
		descriptors = append(descriptors, desc)
	}
	if desc, ok := serviceTierDescriptor(model); ok {
		descriptors = append(descriptors, desc)
	}
	return descriptors
}

func thinkingDescriptor(model any, defaultThinking string) (provider.ModelOptionDescriptor, bool) {
	levels := supportedThinkingLevels(model)
	if len(levels) == 0 {
		return provider.ModelOptionDescriptor{}, false
	}
	defaultLevel := clampThinkingLevel(defaultThinking, levels)
	choices := make([]provider.ModelOptionChoice, 0, len(levels))
	for _, level := range levels {
		choices = append(choices, provider.ModelOptionChoice{
			ID:        level,
			Label:     thinkingLevelLabels[level],
			IsDefault: level == defaultLevel,
		})
	}
	return provider.ModelOptionDescriptor{
		ID:      "thinking",
		Label:   "Thinking",
		Kind:    provider.ModelOptionSelect,
		Role:    "reasoning",
		Choices: choices,
	}, true
}

func serviceTierDescriptor(model any) (provider.ModelOptionDescriptor, bool) {
	rawTiers, ok := recordField(model, "serviceTiers").([]any)
	if !ok || len(rawTiers) == 0 {
		return provider.ModelOptionDescriptor{}, false
	}
	seen := map[string]struct{}{StandardServiceTier: {}}
	extra := make([]provider.ModelOptionChoice, 0, len(rawTiers))
	for _, tier := range rawTiers {
		id := recordTrimmedString(tier, "id")
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		label := recordTrimmedString(tier, "name")
		if label == "" {
			label = id
		}
		extra = append(extra, provider.ModelOptionChoice{
			ID:          id,
			Label:       label,
			Description: recordTrimmedString(tier, "description"),
		})
	}
	if len(extra) == 0 {
		return provider.ModelOptionDescriptor{}, false
	}
	choices := make([]provider.ModelOptionChoice, 0, len(extra)+1)
	choices = append(choices, provider.ModelOptionChoice{
		ID:        StandardServiceTier,
		Label:     "Standard",
		IsDefault: true,
	})
	choices = append(choices, extra...)
	return provider.ModelOptionDescriptor{
		ID:      "serviceTier",
		Label:   "Service Tier",
		Kind:    provider.ModelOptionSelect,
		Role:    "service_tier",
		Choices: choices,
	}, true
}

func supportedThinkingLevels(model any) []string {
	if !recordBool(model, "reasoning") {
		return nil
	}
	levelMap, _ := recordField(model, "thinkingLevelMap").(map[string]any)
	levels := make([]string, 0, len(thinkingLevels))
	for _, level := range thinkingLevels {
		if levelMap != nil {
			mapped, exists := levelMap[level]
			if exists && mapped == nil {
				continue
			}
			if (level == "xhigh" || level == "max") && !exists {
				continue
			}
		} else if level == "xhigh" || level == "max" {
			continue
		}
		levels = append(levels, level)
	}
	return levels
}

func clampThinkingLevel(requested string, available []string) string {
	if requested == "" || len(available) == 0 {
		return ""
	}
	reqIdx := -1
	for i, level := range thinkingLevels {
		if level == requested {
			reqIdx = i
			break
		}
	}
	if reqIdx < 0 {
		return ""
	}
	if containsString(available, requested) {
		return requested
	}
	for i := reqIdx + 1; i < len(thinkingLevels); i++ {
		if containsString(available, thinkingLevels[i]) {
			return thinkingLevels[i]
		}
	}
	for i := reqIdx - 1; i >= 0; i-- {
		if containsString(available, thinkingLevels[i]) {
			return thinkingLevels[i]
		}
	}
	return available[0]
}

type semver struct {
	major int
	minor int
	patch int
	raw   string
}

func ParseVersion(output string) (string, bool) {
	v, ok := parseSemver(output)
	if !ok {
		return "", false
	}
	return v.raw, true
}

func parseSemver(output string) (semver, bool) {
	match := semverPattern.FindStringSubmatch(output)
	if len(match) < 4 {
		return semver{}, false
	}
	major, err1 := strconv.Atoi(match[1])
	minor, err2 := strconv.Atoi(match[2])
	patch, err3 := strconv.Atoi(match[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return semver{}, false
	}
	return semver{major: major, minor: minor, patch: patch, raw: match[0]}, true
}

func compareSemver(a, b semver) int {
	if a.major != b.major {
		if a.major < b.major {
			return -1
		}
		return 1
	}
	if a.minor != b.minor {
		if a.minor < b.minor {
			return -1
		}
		return 1
	}
	if a.patch != b.patch {
		if a.patch < b.patch {
			return -1
		}
		return 1
	}
	return 0
}

func IsVersionSupported(version string) bool {
	v, ok := parseSemver(version)
	if !ok {
		return false
	}
	return compareSemver(v, semver{major: minSupportedMajor, minor: minSupportedMinor, patch: minSupportedPatch}) >= 0
}

func IsVersionRecommended(version string) bool {
	v, ok := parseSemver(version)
	if !ok {
		return false
	}
	return compareSemver(v, semver{major: recommendedMajor, minor: recommendedMinor, patch: recommendedPatch}) >= 0
}

func ProbeVersion(ctx context.Context, binary string, env []string) (string, error) {
	probeCtx, cancel := context.WithTimeout(ctx, versionProbeTimeout)
	defer cancel()

	cmd := exec.CommandContext(probeCtx, binary, "--version")
	if len(env) > 0 {
		cmd.Env = env
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("run %s --version: %w (%s)", binary, err, strings.TrimSpace(stderr.String()))
	}
	combined := strings.TrimSpace(stdout.String() + "\n" + stderr.String())
	version, ok := ParseVersion(combined)
	if !ok {
		return "", fmt.Errorf("could not parse Pi version from %q", combined)
	}
	return version, nil
}

type DiscoveryResult struct {
	Models                 []provider.ModelInfo
	Authenticated          bool
	UnavailableActiveModel *ReportedModel
	Detail                 string
}

func DiscoverViaRPC(ctx context.Context, binary string, launchArgs []string, env []string, cwd string) (DiscoveryResult, error) {
	discCtx, cancel := context.WithTimeout(ctx, rpcDiscoveryTimeout)
	defer cancel()

	stateData, modelsData, err := readInventory(discCtx, binary, launchArgs, env, cwd)
	if err != nil {
		var rpcErr *RPCError
		if errors.As(err, &rpcErr) && (rpcErr.Operation == "read" || rpcErr.Operation == "exit") && !hasProjectTrustArg(launchArgs) {
			retryArgs := append(append([]string(nil), launchArgs...), "--no-approve")
			stateData, modelsData, err = readInventory(discCtx, binary, retryArgs, env, cwd)
		}
		if err != nil {
			return DiscoveryResult{}, err
		}
	}

	discovered, err := parseDiscoveredModels(modelsData, stateData)
	if err != nil {
		return DiscoveryResult{}, err
	}

	activeModel := recordField(stateData, "model")
	activeProvider := recordTrimmedString(activeModel, "provider")
	activeModelID := recordTrimmedString(activeModel, "id")

	var unavailable *ReportedModel
	if activeProvider != "" && activeModelID != "" {
		foundProvider := false
		for _, m := range discovered {
			if strings.HasPrefix(m.ID, activeProvider+"/") {
				foundProvider = true
				break
			}
		}
		if !foundProvider {
			unavailable = &ReportedModel{Provider: activeProvider, ModelID: activeModelID}
		}
	}

	result := DiscoveryResult{
		Models:                 discovered,
		Authenticated:          len(discovered) > 0,
		UnavailableActiveModel: unavailable,
	}
	if !result.Authenticated {
		result.Detail = "Pi has no usable models. Run `pi` in a terminal and use /login, or configure an API key in ~/.pi/agent."
	} else if unavailable != nil {
		result.Detail = describeUnavailableModel(discCtx, binary, env, launchArgs, *unavailable)
	}
	return result, nil
}

func hasProjectTrustArg(args []string) bool {
	for _, arg := range args {
		if arg == "--approve" || arg == "-a" || arg == "--no-approve" || arg == "-na" {
			return true
		}
	}
	return false
}

func readInventory(ctx context.Context, binary string, launchArgs []string, env []string, cwd string) (any, any, error) {
	args, launchEnv := BuildRPCLaunch(LaunchBuildOptions{
		LaunchArgs: launchArgs,
		BaseEnv:    env,
		Ephemeral:  true,
		ShortLived: true,
	})
	client, err := StartRPCClient(RPCSpawnOptions{
		Command: binary,
		Args:    args,
		Cwd:     cwd,
		Env:     launchEnv,
	})
	if err != nil {
		return nil, nil, err
	}
	defer client.Terminate()

	go func() {
		for range client.Events() {
		}
	}()

	stateData, err := client.Request(ctx, RPCRecord{"type": "get_state"}, rpcDiscoveryTimeout)
	if err != nil {
		return nil, nil, err
	}
	modelsData, err := client.Request(ctx, RPCRecord{"type": "get_available_models"}, rpcDiscoveryTimeout)
	if err != nil {
		return nil, nil, err
	}
	_, _ = client.Request(ctx, RPCRecord{"type": "get_commands"}, 5*time.Second)
	return stateData, modelsData, nil
}

func parseDiscoveredModels(modelsData any, stateData any) ([]provider.ModelInfo, error) {
	rawModels, ok := recordField(modelsData, "models").([]any)
	if !ok {
		return nil, &RPCError{Operation: "get_available_models", Detail: "Invalid model inventory"}
	}
	activeModel := recordField(stateData, "model")
	activeProvider := recordTrimmedString(activeModel, "provider")
	activeModelID := recordTrimmedString(activeModel, "id")
	activeThinking := recordTrimmedString(stateData, "thinkingLevel")

	seen := make(map[string]struct{}, len(rawModels))
	out := make([]provider.ModelInfo, 0, len(rawModels))
	for _, entry := range rawModels {
		prov := recordTrimmedString(entry, "provider")
		id := recordTrimmedString(entry, "id")
		if prov == "" || id == "" {
			return nil, &RPCError{Operation: "get_available_models", Detail: "Invalid model identity"}
		}
		slug := prov + "/" + id
		if _, dup := seen[slug]; dup {
			continue
		}
		seen[slug] = struct{}{}

		name := recordTrimmedString(entry, "name")
		if name == "" {
			name = slug
		}
		defaultThinking := ""
		if prov == activeProvider && id == activeModelID {
			defaultThinking = activeThinking
		}
		ctxWindow, _ := recordInt(entry, "contextWindow")
		out = append(out, provider.ModelInfo{
			ID:                slug,
			DisplayName:       name,
			ContextWindow:     ctxWindow,
			SupportsReasoning: recordBool(entry, "reasoning"),
			Options:           ModelOptionsFromReported(entry, defaultThinking),
		})
	}
	return out, nil
}

func describeUnavailableModel(ctx context.Context, binary string, env []string, launchArgs []string, model ReportedModel) string {
	label := fmt.Sprintf("Pi default (%s/%s)", model.Provider, model.ModelID)
	unavailable := fmt.Sprintf("%s uses %s, which has no available models in Pi. Choose another model, or check that provider's setup and the Pi launch arguments.", label, model.Provider)
	if containsString(launchArgs, "--api-key") {
		return unavailable
	}
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(checkCtx, binary, "auth", "check", "--provider", model.Provider, "--json", "--no-refresh")
	if len(env) > 0 {
		cmd.Env = env
	}
	out, err := cmd.Output()
	if err != nil {
		return unavailable
	}
	var payload struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(out, &payload); err == nil && payload.Reason == "credentials_not_configured" {
		return fmt.Sprintf("%s has no credentials configured for %s. Choose another model, or run `pi` in a terminal and use /login or configure its API key.", label, model.Provider)
	}
	return unavailable
}
