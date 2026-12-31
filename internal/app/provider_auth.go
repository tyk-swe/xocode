package app

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/proc"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/acp"
	"github.com/tyk-swe/xocode/internal/provider/pi"
	"github.com/tyk-swe/xocode/internal/secrets"
)

const (
	providerEnvResolveTimeout = 10 * time.Second
	providerLogoutTimeout     = 15 * time.Second
)

type AuthenticateProviderInput struct {
	InstanceID domain.ProviderInstanceID `json:"instanceId"`
	MethodID   string                    `json:"methodId,omitempty"`
	SaveMethod bool                      `json:"saveMethod,omitempty"`
}

type AuthenticateProviderResult struct {
	Auth  provider.AuthResult  `json:"auth"`
	Probe provider.ProbeResult `json:"probe"`
}

type SetProviderSecretEnvInput struct {
	InstanceID domain.ProviderInstanceID `json:"instanceId"`
	EnvVar     string                    `json:"envVar"`
	Value      string                    `json:"value"`
	MethodID   string                    `json:"methodId,omitempty"`
	SaveMethod bool                      `json:"saveMethod,omitempty"`
}

func isSensitiveEnvEntry(key, val string) bool {
	trimmedVal := strings.TrimSpace(val)
	if strings.HasPrefix(trimmedVal, "op://") || strings.HasPrefix(trimmedVal, "sec_") {
		return true
	}
	upper := strings.ToUpper(strings.TrimSpace(key))
	for _, token := range []string{"SECRET", "TOKEN", "PASSWORD", "PASSWD", "API_KEY", "APIKEY", "PRIVATE_KEY", "CREDENTIAL", "AUTH", "COOKIE"} {
		if strings.Contains(upper, token) {
			return true
		}
	}
	return false
}

func FormatEnvOverrides(overrides map[string]string) []string {
	if len(overrides) == 0 {
		return nil
	}
	keys := slices.Sorted(maps.Keys(overrides))
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+overrides[k])
	}
	return out
}

func applyProviderIsolationEnv(p config.ProviderInstanceConfig, envMap map[string]string, strict bool) (map[string]string, string, error) {
	if envMap == nil && (strings.TrimSpace(p.ConfigDir) != "" || strings.TrimSpace(p.ShadowHome) != "") {
		envMap = make(map[string]string)
	}
	var sessionStoreKey string
	switch p.Driver {
	case domain.DriverClaude:
		if dir := provider.ExpandPath(p.ConfigDir); dir != "" {
			envMap["CLAUDE_CONFIG_DIR"] = dir
		}
		sessionStoreKey = provider.ResolveClaudeSessionStoreKey(p.ConfigDir, envMap)
	case domain.DriverCodex:
		if sh := provider.ExpandPath(p.ShadowHome); sh != "" {
			baseHome := provider.ResolveCodexBaseHome(p.ConfigDir, envMap)
			key, err := provider.PrepareCodexShadowHome(sh, baseHome)
			if err != nil {
				if strict {
					return nil, "", err
				}
				sessionStoreKey = provider.ResolveCodexSessionStoreKey(p.ConfigDir, p.ShadowHome, envMap)
			} else {
				sessionStoreKey = key
			}
			envMap["CODEX_HOME"] = sh
		} else {
			if dir := provider.ExpandPath(p.ConfigDir); dir != "" {
				envMap["CODEX_HOME"] = dir
			}
			sessionStoreKey = provider.ResolveCodexSessionStoreKey(p.ConfigDir, "", envMap)
		}
	case domain.DriverPi:
		if dir := provider.ExpandPath(p.ConfigDir); dir != "" {
			envMap["PI_CODING_AGENT_DIR"] = dir
		}
		sessionStoreKey = provider.ResolvePiSessionStoreKey(p.ConfigDir, envMap)
	}
	return envMap, sessionStoreKey, nil
}

func ProviderIsolationEnvOverrides(p config.ProviderInstanceConfig) (map[string]string, string, error) {
	var envMap map[string]string
	for k, v := range p.Env {
		if _, isSecret := p.SecretEnv[k]; isSecret {
			continue
		}
		if isSensitiveEnvEntry(k, v) {
			continue
		}
		if envMap == nil {
			envMap = make(map[string]string)
		}
		envMap[k] = v
	}
	return applyProviderIsolationEnv(p, envMap, true)
}

func resolveProviderStaticEnv(p config.ProviderInstanceConfig) (map[string]string, string) {
	envMap := maps.Clone(p.Env)
	envMap, sessionStoreKey, _ := applyProviderIsolationEnv(p, envMap, false)
	return envMap, sessionStoreKey
}

func ResolveProviderEnv(ctx context.Context, p config.ProviderInstanceConfig, store *secrets.Store) (map[string]string, string, error) {
	resolveCtx, cancel := provider.WithDefaultTimeout(ctx, providerEnvResolveTimeout)
	defer cancel()

	envMap := maps.Clone(p.Env)
	if envMap == nil && (len(p.SecretEnv) > 0 || strings.TrimSpace(p.ConfigDir) != "" || strings.TrimSpace(p.ShadowHome) != "") {
		envMap = make(map[string]string)
	}
	if store != nil && len(envMap) > 0 {
		for k := range p.SecretEnv {
			delete(envMap, k)
		}
		resolvedBase, err := provider.ResolveEnvMap(resolveCtx, envMap, store.Reveal)
		if err != nil {
			return nil, "", err
		}
		envMap = resolvedBase
	}
	for k, ref := range p.SecretEnv {
		if store == nil {
			return nil, "", fmt.Errorf("secret store is unavailable for secret_env.%s", k)
		}
		val, ok, err := store.Get(resolveCtx, ref)
		if err != nil {
			return nil, "", fmt.Errorf("resolve secret_env.%s: %w", k, err)
		}
		if !ok {
			return nil, "", fmt.Errorf("secret_env.%s reference %q not found", k, ref)
		}
		envMap[k] = val
	}
	return applyProviderIsolationEnv(p, envMap, true)
}

func BuildProviderLoginPlan(ctx context.Context, id domain.ProviderInstanceID, p config.ProviderInstanceConfig, store *secrets.Store) (provider.LoginPlan, error) {
	plan := provider.LoginPlan{
		InstanceID:  id,
		Driver:      p.Driver,
		DisplayName: cmp.Or(strings.TrimSpace(p.DisplayName), string(id)),
		Dir:         strings.TrimSpace(p.Workdir),
	}
	switch p.Driver {
	case domain.DriverClaude:
		overrides, _, err := ProviderIsolationEnvOverrides(p)
		if err != nil {
			return provider.LoginPlan{}, err
		}
		plan.Mode = "cli"
		plan.Command = cmp.Or(strings.TrimSpace(p.Command), "claude")
		plan.Args = []string{"auth", "login"}
		plan.Env = FormatEnvOverrides(overrides)
		return plan, nil
	case domain.DriverCodex:
		overrides, _, err := ProviderIsolationEnvOverrides(p)
		if err != nil {
			return provider.LoginPlan{}, err
		}
		plan.Mode = "cli"
		plan.Command = cmp.Or(strings.TrimSpace(p.Command), "codex")
		plan.Args = []string{"login"}
		plan.Env = FormatEnvOverrides(overrides)
		return plan, nil
	case domain.DriverPi:
		bin, err := pi.ResolveBinary(p.Command, p.Args)
		if err != nil {
			return provider.LoginPlan{}, err
		}
		overrides, _, err := ProviderIsolationEnvOverrides(p)
		if err != nil {
			return provider.LoginPlan{}, err
		}
		plan.Mode = "cli"
		plan.Command = bin
		plan.Env = FormatEnvOverrides(overrides)
		plan.Guidance = "Opening Pi interactively. Complete sign-in inside Pi, then exit to return to xocode."
		return plan, nil
	default:
		if !p.Driver.SpeaksACP() {
			return provider.LoginPlan{}, fmt.Errorf("provider %q (driver %q) does not support interactive login", id, p.Driver)
		}
		envMap, _, err := ResolveProviderEnv(ctx, p, store)
		if err != nil {
			return provider.LoginPlan{}, err
		}
		resolved := p
		resolved.Env = envMap
		adapter := acp.NewAdapterFromConfig(id, resolved)
		methods, err := adapter.DiscoverAuthMethods(ctx)
		if err != nil {
			return provider.LoginPlan{}, err
		}
		plan.Mode = "acp"
		plan.AuthMethods = methods
		return plan, nil
	}
}

func (a *App) InvalidateProbeCache(id domain.ProviderInstanceID) {
	a.probeCacheMu.Lock()
	if id == "" {
		clear(a.probeCache)
	} else {
		delete(a.probeCache, id)
	}
	a.probeCacheGen++
	a.probeCacheMu.Unlock()
	a.invalidateUsageLimitFailoverCache()
}

func (a *App) PrepareProviderLogin(ctx context.Context, id domain.ProviderInstanceID) (provider.LoginPlan, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := a.Config()
	p, ok := cfg.Providers[id]
	if !ok {
		return provider.LoginPlan{}, fmt.Errorf("provider %q is not configured", id)
	}
	return BuildProviderLoginPlan(ctx, id, p, a.secrets)
}

func (a *App) AuthenticateProvider(ctx context.Context, input AuthenticateProviderInput) (AuthenticateProviderResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	adapter, err := a.registry.MustGet(input.InstanceID)
	if err != nil {
		return AuthenticateProviderResult{}, err
	}
	acpAdapter, ok := adapter.(*acp.Adapter)
	if !ok {
		return AuthenticateProviderResult{}, fmt.Errorf("provider %q does not support ACP authentication", input.InstanceID)
	}
	authRes, err := acpAdapter.Authenticate(ctx, input.MethodID)
	if err != nil {
		return AuthenticateProviderResult{}, err
	}
	if input.SaveMethod && strings.TrimSpace(authRes.MethodID) != "" {
		methodID := strings.TrimSpace(authRes.MethodID)
		_, _ = a.UpdateConfig(func(cfg *config.Config) error {
			p, ok := cfg.ProviderForEdit(input.InstanceID)
			if !ok {
				return nil
			}
			p.AuthMethod = methodID
			cfg.Providers[input.InstanceID] = p
			return nil
		})
	}
	a.InvalidateProbeCache(input.InstanceID)
	probe, err := a.ProbeProvider(ctx, input.InstanceID)
	if err != nil {
		return AuthenticateProviderResult{Auth: authRes}, err
	}
	return AuthenticateProviderResult{Auth: authRes, Probe: probe}, nil
}

func (a *App) SetProviderSecretEnv(ctx context.Context, input SetProviderSecretEnvInput) (provider.ProbeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if input.InstanceID == "" {
		return provider.ProbeResult{}, fmt.Errorf("provider ID is required")
	}
	envVar := strings.TrimSpace(input.EnvVar)
	if envVar == "" {
		return provider.ProbeResult{}, fmt.Errorf("environment variable name is required")
	}
	value := strings.TrimSpace(input.Value)
	if value == "" {
		return provider.ProbeResult{}, fmt.Errorf("secret value for %s is required", envVar)
	}
	if _, ok := a.Config().ProviderForEdit(input.InstanceID); !ok {
		return provider.ProbeResult{}, fmt.Errorf("provider %q is not configured", input.InstanceID)
	}
	ref, isRef, err := secrets.ParseSecretRef(value)
	if err != nil {
		return provider.ProbeResult{}, fmt.Errorf("invalid secret reference for %s: expected op:// or sec_... reference", envVar)
	}
	if !isRef {
		if a.secrets == nil {
			return provider.ProbeResult{}, fmt.Errorf("secret store is unavailable for %s", envVar)
		}
		ref, err = a.secrets.Put(ctx, value)
		if err != nil {
			return provider.ProbeResult{}, fmt.Errorf("store secret for %s: %w", envVar, err)
		}
	}
	methodID := strings.TrimSpace(input.MethodID)
	if _, err := a.UpdateConfig(func(cfg *config.Config) error {
		p, ok := cfg.ProviderForEdit(input.InstanceID)
		if !ok {
			return fmt.Errorf("provider %q is not configured", input.InstanceID)
		}
		secretEnv := maps.Clone(p.SecretEnv)
		if secretEnv == nil {
			secretEnv = make(map[string]domain.SecretRef, 1)
		}
		secretEnv[envVar] = ref
		p.SecretEnv = secretEnv
		if input.SaveMethod && methodID != "" {
			p.AuthMethod = methodID
		}
		cfg.Providers[input.InstanceID] = p
		return nil
	}); err != nil {
		return provider.ProbeResult{}, err
	}
	a.InvalidateProbeCache(input.InstanceID)
	return a.ProbeProvider(ctx, input.InstanceID)
}

func BuildProviderLogoutPlan(id domain.ProviderInstanceID, p config.ProviderInstanceConfig) (provider.LogoutPlan, error) {
	plan := provider.LogoutPlan{
		InstanceID:  id,
		Driver:      p.Driver,
		DisplayName: cmp.Or(strings.TrimSpace(p.DisplayName), string(id)),
		Dir:         strings.TrimSpace(p.Workdir),
	}
	switch p.Driver {
	case domain.DriverClaude, domain.DriverCodex:
		overrides, _, err := ProviderIsolationEnvOverrides(p)
		if err != nil {
			return provider.LogoutPlan{}, err
		}
		plan.Mode = "cli"
		plan.Command, plan.Args = CLIProviderLogoutCommand(p)
		plan.Env = FormatEnvOverrides(overrides)
		return plan, nil
	case domain.DriverPi:
		bin, err := pi.ResolveBinary(p.Command, p.Args)
		if err != nil {
			return provider.LogoutPlan{}, err
		}
		overrides, _, err := ProviderIsolationEnvOverrides(p)
		if err != nil {
			return provider.LogoutPlan{}, err
		}
		plan.Mode = "guidance"
		plan.Command = bin
		plan.Env = FormatEnvOverrides(overrides)
		plan.Guidance = fmt.Sprintf("Pi manages credentials inside its own CLI or via configured secret_env values. Run %q to sign out or switch accounts, or update secret_env in config.toml.", bin)
		return plan, nil
	default:
		if !p.Driver.SpeaksACP() {
			return provider.LogoutPlan{}, fmt.Errorf("provider %q (driver %q) does not support logout", id, p.Driver)
		}
		plan.Mode = "acp"
		return plan, nil
	}
}

func (a *App) LogoutProvider(ctx context.Context, id domain.ProviderInstanceID) (provider.LogoutResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := a.Config()
	if p, ok := cfg.Providers[id]; ok {
		plan, err := BuildProviderLogoutPlan(id, p)
		if err != nil {
			return provider.LogoutResult{}, err
		}
		switch plan.Mode {
		case "cli":
			if err := runCLIProviderLogoutPlan(ctx, id, plan); err != nil {
				return provider.LogoutResult{}, err
			}
			a.InvalidateProbeCache(id)
			probe, err := a.ProbeProvider(ctx, id)
			if err != nil {
				return provider.LogoutResult{}, err
			}
			return provider.LogoutResult{LoggedOut: true, Probe: probe}, nil
		case "guidance":
			a.InvalidateProbeCache(id)
			probe, err := a.ProbeProvider(ctx, id)
			if err != nil {
				return provider.LogoutResult{}, err
			}
			return provider.LogoutResult{LoggedOut: false, Guidance: plan.Guidance, Probe: probe}, nil
		case "acp":
		default:
			return provider.LogoutResult{}, fmt.Errorf("unsupported logout mode %q for provider %q", plan.Mode, id)
		}
	}
	adapter, err := a.registry.MustGet(id)
	if err != nil {
		return provider.LogoutResult{}, err
	}
	acpAdapter, ok := adapter.(*acp.Adapter)
	if !ok {
		return provider.LogoutResult{}, fmt.Errorf("provider %q does not support logout", id)
	}
	if err := acpAdapter.Logout(ctx); err != nil {
		return provider.LogoutResult{}, err
	}
	a.InvalidateProbeCache(id)
	probe, err := a.ProbeProvider(ctx, id)
	if err != nil {
		return provider.LogoutResult{}, err
	}
	return provider.LogoutResult{LoggedOut: true, Probe: probe}, nil
}

func CLIProviderLogoutCommand(p config.ProviderInstanceConfig) (string, []string) {
	bin := cmp.Or(strings.TrimSpace(p.Command), string(p.Driver))
	if p.Driver == domain.DriverClaude {
		return bin, []string{"auth", "logout"}
	}
	return bin, []string{"logout"}
}

func runCLIProviderLogoutPlan(ctx context.Context, id domain.ProviderInstanceID, plan provider.LogoutPlan) error {
	logoutCtx, cancel := provider.WithDefaultTimeout(ctx, providerLogoutTimeout)
	defer cancel()

	cmd := exec.CommandContext(logoutCtx, plan.Command, plan.Args...)
	proc.KillGroupOnCancel(cmd)
	if plan.Dir != "" {
		cmd.Dir = plan.Dir
	}
	if len(plan.Env) > 0 {
		overrides := make(map[string]string, len(plan.Env))
		for _, entry := range plan.Env {
			if k, v, ok := strings.Cut(entry, "="); ok && k != "" {
				overrides[k] = v
			}
		}
		cmd.Env = provider.MergeEnv(os.Environ(), overrides)
	}
	out := &proc.CappedBuffer{Limit: 4 << 10}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(out.String())
		if detail != "" {
			return fmt.Errorf("%s logout failed: %s", id, detail)
		}
		return fmt.Errorf("%s logout failed: %w", id, err)
	}
	return nil
}
