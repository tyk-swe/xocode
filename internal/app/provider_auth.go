package app

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/acp"
	"github.com/tyk-swe/xocode/internal/secrets"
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

func ResolveProviderEnv(ctx context.Context, p config.ProviderInstanceConfig, store *secrets.Store) (map[string]string, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	envMap := maps.Clone(p.Env)
	if envMap == nil && (len(p.SecretEnv) > 0 || strings.TrimSpace(p.ConfigDir) != "" || strings.TrimSpace(p.ShadowHome) != "") {
		envMap = make(map[string]string)
	}
	for k, ref := range p.SecretEnv {
		if store == nil {
			return nil, "", fmt.Errorf("secret store is unavailable for secret_env.%s", k)
		}
		val, ok, err := store.Get(ctx, ref)
		if err != nil {
			return nil, "", fmt.Errorf("resolve secret_env.%s: %w", k, err)
		}
		if !ok {
			return nil, "", fmt.Errorf("secret_env.%s reference %q not found", k, ref)
		}
		envMap[k] = val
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
				return nil, "", err
			}
			envMap["CODEX_HOME"] = sh
			sessionStoreKey = key
		} else {
			if dir := provider.ExpandPath(p.ConfigDir); dir != "" {
				envMap["CODEX_HOME"] = dir
			}
			sessionStoreKey = provider.ResolveCodexSessionStoreKey(p.ConfigDir, "", envMap)
		}
	}
	return envMap, sessionStoreKey, nil
}

func resolveProviderEnvBestEffort(ctx context.Context, p config.ProviderInstanceConfig, store *secrets.Store) (map[string]string, string) {
	if ctx == nil {
		ctx = context.Background()
	}
	envMap := maps.Clone(p.Env)
	if envMap == nil && (len(p.SecretEnv) > 0 || strings.TrimSpace(p.ConfigDir) != "" || strings.TrimSpace(p.ShadowHome) != "") {
		envMap = make(map[string]string)
	}
	if store != nil {
		for k, ref := range p.SecretEnv {
			if val, ok, err := store.Get(ctx, ref); err == nil && ok {
				envMap[k] = val
			}
		}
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
			if key, err := provider.PrepareCodexShadowHome(sh, baseHome); err == nil {
				sessionStoreKey = key
			} else {
				sessionStoreKey = provider.ResolveCodexSessionStoreKey(p.ConfigDir, p.ShadowHome, envMap)
			}
			envMap["CODEX_HOME"] = sh
		} else {
			if dir := provider.ExpandPath(p.ConfigDir); dir != "" {
				envMap["CODEX_HOME"] = dir
			}
			sessionStoreKey = provider.ResolveCodexSessionStoreKey(p.ConfigDir, "", envMap)
		}
	}
	return envMap, sessionStoreKey
}

func BuildProviderLoginPlan(ctx context.Context, id domain.ProviderInstanceID, p config.ProviderInstanceConfig, store *secrets.Store) (provider.LoginPlan, error) {
	envMap, _, err := ResolveProviderEnv(ctx, p, store)
	if err != nil {
		return provider.LoginPlan{}, err
	}
	var env []string
	if len(envMap) > 0 {
		env = provider.MergeEnv(nil, envMap)
	}
	plan := provider.LoginPlan{
		InstanceID:  id,
		Driver:      p.Driver,
		DisplayName: cmp.Or(strings.TrimSpace(p.DisplayName), string(id)),
		Env:         env,
		Dir:         strings.TrimSpace(p.Workdir),
	}
	switch p.Driver {
	case domain.DriverClaude:
		plan.Mode = "cli"
		plan.Command = cmp.Or(strings.TrimSpace(p.Command), "claude")
		plan.Args = []string{"login"}
		return plan, nil
	case domain.DriverCodex:
		plan.Mode = "cli"
		plan.Command = cmp.Or(strings.TrimSpace(p.Command), "codex")
		plan.Args = []string{"login"}
		return plan, nil
	default:
		if !p.Driver.SpeaksACP() {
			return provider.LoginPlan{}, fmt.Errorf("provider %q (driver %q) does not support interactive login", id, p.Driver)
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

func (a *App) LogoutProvider(ctx context.Context, id domain.ProviderInstanceID) (provider.ProbeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	adapter, err := a.registry.MustGet(id)
	if err != nil {
		return provider.ProbeResult{}, err
	}
	acpAdapter, ok := adapter.(*acp.Adapter)
	if !ok {
		return provider.ProbeResult{}, fmt.Errorf("provider %q does not support ACP logout", id)
	}
	if err := acpAdapter.Logout(ctx); err != nil {
		return provider.ProbeResult{}, err
	}
	a.InvalidateProbeCache(id)
	return a.ProbeProvider(ctx, id)
}
