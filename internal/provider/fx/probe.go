package fx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/acp"
)

const (
	defaultVersionProbeTimeout = 10 * time.Second
	defaultAuthProbeTimeout    = 10 * time.Second
)

var (
	semverExtractPattern     = regexp.MustCompile(`\bv?(\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?)\b`)
	configuredBackendPattern = regexp.MustCompile(`^[A-Za-z][\w-]*$`)
)

type builtInBackend struct {
	ID    string
	Name  string
	Login string
}

var builtInBackends = []builtInBackend{
	{ID: "gateway", Name: "Vercel AI Gateway", Login: "fx login"},
	{ID: "codex", Name: "Codex subscription", Login: "fx login codex"},
	{ID: "grok", Name: "Grok subscription", Login: "fx login grok"},
}

type StatusPayload struct {
	Auth        string `json:"auth,omitempty"`
	AuthHelp    string `json:"auth_help,omitempty"`
	Model       string `json:"model,omitempty"`
	ModelSource string `json:"model_source,omitempty"`
	Modes       []struct {
		ID string `json:"id"`
	} `json:"modes,omitempty"`
}

type ModelsPayload struct {
	IDs []string `json:"ids"`
}

type backendProbeResult struct {
	ID       string
	Name     string
	SignedIn *bool
	Models   []string
	HasList  bool
}

func ProbeEnvironment(base map[string]string) map[string]string {
	out := cloneStringMap(base)
	if out == nil {
		out = make(map[string]string, 1)
	}
	out["MISE_OFFLINE"] = "1"
	return out
}

func ParseStatusJSON(raw string) (*StatusPayload, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, false
	}
	var payload StatusPayload
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
		return nil, false
	}
	return &payload, true
}

func ParseModelsJSON(raw string) ([]string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, false
	}
	var payload ModelsPayload
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
		return nil, false
	}
	if payload.IDs == nil {
		return nil, false
	}
	out := make([]string, 0, len(payload.IDs))
	for _, id := range payload.IDs {
		if t := strings.TrimSpace(id); t != "" {
			out = append(out, t)
		}
	}
	return out, true
}

func StatusBackendID(modelSource string) string {
	trimmed := strings.TrimSpace(modelSource)
	if trimmed == "" {
		return "gateway"
	}
	for _, b := range builtInBackends {
		if b.Name == trimmed {
			return b.ID
		}
	}
	return trimmed
}

func ReadConfiguredBackends(env map[string]string, homeOverride string) []string {
	fxHome := strings.TrimSpace(env["FX_HOME"])
	if fxHome == "" {
		fxHome = strings.TrimSpace(os.Getenv("FX_HOME"))
	}
	profile := fxHome
	if profile == "" {
		home := strings.TrimSpace(homeOverride)
		if home == "" {
			home = strings.TrimSpace(env["HOME"])
		}
		if home == "" {
			if h, err := os.UserHomeDir(); err == nil {
				home = h
			}
		}
		if home == "" {
			return nil
		}
		profile = filepath.Join(home, ".fx")
	}

	data, err := os.ReadFile(filepath.Join(profile, "settings.json"))
	if err != nil {
		return nil
	}
	var settings struct {
		Providers map[string]any `json:"providers"`
	}
	if err := json.Unmarshal(data, &settings); err != nil || len(settings.Providers) == 0 {
		return nil
	}
	var out []string
	for id := range settings.Providers {
		if !configuredBackendPattern.MatchString(id) {
			continue
		}
		lower := strings.ToLower(id)
		reserved := false
		for _, b := range builtInBackends {
			if b.ID == lower {
				reserved = true
				break
			}
		}
		if !reserved {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

func (a *Adapter) ReadDefaultChoice(ctx context.Context, cwd string) *ModelChoice {
	bin := acp.ProbeBinary(ctx, a.cfg.BinaryPath)
	if !bin.Available {
		return nil
	}
	stdout, code, err := a.runCLI(ctx, bin.ResolvedPath, []string{"status", "--json"}, a.cfg.Env, cwd, a.timeout(defaultAuthProbeTimeout))
	if err != nil || code != 0 {
		return nil
	}
	st, ok := ParseStatusJSON(stdout)
	if !ok {
		return nil
	}
	model := strings.TrimSpace(st.Model)
	if model == "" {
		return nil
	}
	return &ModelChoice{
		Backend: StatusBackendID(st.ModelSource),
		Model:   model,
	}
}

// DiscoverModels uses fx CLI commands exclusively and never spawns `fx acp` or `session/new`,
// which would persist ghost sessions in `~/.fx`.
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
	fallbackModels := buildFxModels("", nil, a.cfg.CustomModels)
	out := provider.ProbeResult{
		InstanceID:   a.cfg.InstanceID,
		Driver:       domain.DriverFx,
		DisplayName:  a.cfg.DisplayName,
		DefaultModel: DefaultModelSlug,
		Models:       fallbackModels,
		Capabilities: a.Capabilities(),
	}

	bin := acp.ProbeBinary(ctx, a.cfg.BinaryPath)
	if !bin.Available {
		out.Error = "fx is not installed or not on PATH."
		return out
	}
	out.Installed = true
	out.ExecutablePath = bin.ResolvedPath

	probeEnv := ProbeEnvironment(a.cfg.Env)

	verOut, verCode, verErr := a.runCLI(ctx, bin.ResolvedPath, []string{"--version"}, probeEnv, a.cfg.Workdir, a.timeout(defaultVersionProbeTimeout))
	if verErr != nil {
		out.Error = "Failed to run `fx --version`."
		return out
	}
	version := extractSemver(verOut)
	out.Version = version
	if version != "" {
		out.Compatibility = provider.ResolveCompatibility(domain.DriverFx, version)
	}
	if verCode != 0 {
		out.Error = "fx is installed but failed to run."
		return out
	}

	var topStatus *StatusPayload
	if statusOut, statusCode, statusErr := a.runCLI(ctx, bin.ResolvedPath, []string{"status", "--json"}, probeEnv, a.cfg.Workdir, a.timeout(defaultAuthProbeTimeout)); statusErr == nil && statusCode == 0 {
		if parsed, ok := ParseStatusJSON(statusOut); ok {
			topStatus = parsed
		}
	}

	fullAccess := false
	if topStatus != nil {
		for _, m := range topStatus.Modes {
			if m.ID == FullAccessModeID {
				fullAccess = true
				break
			}
		}
	}
	a.mu.Lock()
	a.supportsFullAcc = fullAccess
	a.mu.Unlock()
	out.Capabilities = Capabilities(fullAccess)

	backendsToProbe := make([]builtInBackend, 0, len(builtInBackends)+4)
	backendsToProbe = append(backendsToProbe, builtInBackends...)
	for _, id := range ReadConfiguredBackends(a.cfg.Env, a.cfg.HomeDir) {
		backendsToProbe = append(backendsToProbe, builtInBackend{ID: id, Name: id})
	}

	probed := make([]backendProbeResult, len(backendsToProbe))
	var wg sync.WaitGroup
	for i, b := range backendsToProbe {
		wg.Add(1)
		go func(idx int, backend builtInBackend) {
			defer wg.Done()
			probed[idx] = a.probeBackend(ctx, bin.ResolvedPath, probeEnv, backend)
		}(i, b)
	}
	wg.Wait()

	defaultModelName := ""
	defaultBackendID := "gateway"
	if topStatus != nil {
		defaultModelName = strings.TrimSpace(topStatus.Model)
		defaultBackendID = StatusBackendID(topStatus.ModelSource)
	}
	out.Models = buildFxModels(defaultModelName, probed, a.cfg.CustomModels)
	if cfgDef := strings.TrimSpace(a.cfg.DefaultModel); cfgDef != "" {
		out.DefaultModel = cfgDef
	} else {
		out.DefaultModel = DefaultModelSlug
	}

	var defaultBackend *backendProbeResult
	var anySignedIn bool
	listedCount := 0
	listingFailed := false
	for i := range probed {
		b := &probed[i]
		if b.ID == defaultBackendID {
			defaultBackend = b
		}
		if b.SignedIn != nil && *b.SignedIn {
			anySignedIn = true
		}
		if b.SignedIn == nil || *b.SignedIn {
			listedCount++
			if !b.HasList {
				listingFailed = true
			}
		}
	}
	if listedCount == 0 {
		listingFailed = true
	}

	authState := classifyFxAuth(topStatus)
	if authState != "authenticated" && anySignedIn {
		authState = "authenticated"
	}

	switch authState {
	case "unauthenticated":
		out.Available = false
		out.Error = "Run `fx login` to sign in."
		return out
	case "unknown":
		out.Available = true
		out.Detail = "fx is installed but login state could not be determined."
		return out
	}

	out.Available = true
	if defaultBackend != nil && defaultBackend.SignedIn != nil && !*defaultBackend.SignedIn {
		out.Detail = fmt.Sprintf("fx's default backend, %s, is signed out. Pick a model on another backend or sign in.", defaultBackend.Name)
		return out
	}
	if listingFailed {
		out.Detail = "fx is installed but model listing failed. Model options may be incomplete."
		return out
	}
	out.Detail = "fx CLI ready"
	return out
}

func (a *Adapter) probeBackend(ctx context.Context, binPath string, baseEnv map[string]string, b builtInBackend) backendProbeResult {
	env := cloneStringMap(baseEnv)
	if env == nil {
		env = make(map[string]string, 2)
	}
	env["FX_PROVIDER"] = b.ID
	env["FX_MODEL"] = DefaultModelSlug

	res := backendProbeResult{ID: b.ID, Name: b.Name}
	if stOut, stCode, stErr := a.runCLI(ctx, binPath, []string{"status", "--json"}, env, a.cfg.Workdir, a.timeout(defaultAuthProbeTimeout)); stErr == nil && stCode == 0 {
		if st, ok := ParseStatusJSON(stOut); ok {
			switch classifyFxAuth(st) {
			case "authenticated":
				t := true
				res.SignedIn = &t
			case "unauthenticated":
				f := false
				res.SignedIn = &f
			}
		}
	}

	if res.SignedIn != nil && !*res.SignedIn {
		return res
	}

	if modOut, modCode, modErr := a.runCLI(ctx, binPath, []string{"models", "--json"}, env, a.cfg.Workdir, a.timeout(defaultAuthProbeTimeout)); modErr == nil && modCode == 0 {
		if ids, ok := ParseModelsJSON(modOut); ok {
			res.Models = ids
			res.HasList = true
		}
	}
	return res
}

func classifyFxAuth(st *StatusPayload) string {
	if st == nil {
		return "unknown"
	}
	method := strings.TrimSpace(st.Auth)
	if method == "" {
		return "unknown"
	}
	if method == "missing" {
		return "unauthenticated"
	}
	return "authenticated"
}

func buildFxModels(defaultModel string, backends []backendProbeResult, customModels []string) []provider.ModelInfo {
	defaultLabel := "Default"
	if defaultModel != "" {
		defaultLabel = fmt.Sprintf("Default (%s)", defaultModel)
	}
	effortOpt := cloneEffortDescriptor()
	models := []provider.ModelInfo{{
		ID:                DefaultModelSlug,
		DisplayName:       defaultLabel,
		IsDefault:         true,
		SupportsReasoning: true,
		Options:           []provider.ModelOptionDescriptor{effortOpt},
	}}

	seen := map[string]struct{}{DefaultModelSlug: {}}
	for _, b := range backends {
		if b.SignedIn != nil && !*b.SignedIn {
			continue
		}
		for _, id := range b.Models {
			slug := FormatModelSlug(b.ID, id)
			if _, dup := seen[slug]; dup {
				continue
			}
			seen[slug] = struct{}{}
			models = append(models, provider.ModelInfo{
				ID:                slug,
				DisplayName:       id,
				Description:       b.Name,
				SupportsReasoning: true,
				Options:           []provider.ModelOptionDescriptor{cloneEffortDescriptor()},
			})
		}
	}

	for _, raw := range customModels {
		slug := strings.TrimSpace(raw)
		if slug == "" {
			continue
		}
		if _, dup := seen[slug]; dup {
			continue
		}
		seen[slug] = struct{}{}
		models = append(models, provider.ModelInfo{
			ID:                slug,
			DisplayName:       slug,
			IsCustom:          true,
			SupportsReasoning: true,
			Options:           []provider.ModelOptionDescriptor{cloneEffortDescriptor()},
		})
	}
	return models
}

func cloneEffortDescriptor() provider.ModelOptionDescriptor {
	cp := EffortOptionDescriptor
	cp.Choices = append([]provider.ModelOptionChoice(nil), EffortOptionDescriptor.Choices...)
	return cp
}

func (a *Adapter) timeout(fallback time.Duration) time.Duration {
	if a.cfg.ProbeTimeout > 0 {
		return a.cfg.ProbeTimeout
	}
	return fallback
}

func (a *Adapter) runCLI(ctx context.Context, binPath string, args []string, env map[string]string, cwd string, timeout time.Duration) (string, int, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(cmdCtx, binPath, args...)
	if strings.TrimSpace(cwd) != "" {
		cmd.Dir = cwd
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
