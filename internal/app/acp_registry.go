package app

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"strings"

	"github.com/tyk-swe/xocode/internal/acpregistry"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/acp"
	"github.com/tyk-swe/xocode/internal/tui"
)

func (a *App) ListACPRegistryAgents(ctx context.Context) ([]tui.ACPRegistryAgent, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	idx, err := a.acpRegistry.Index(ctx)
	if err != nil {
		return nil, err
	}
	platform := acpregistry.HostPlatform()
	cfg := a.Config()
	configured := cfg.Providers
	agentsDir := filepath.Join(cfg.HomeDir, config.AgentsDirName)
	agents := make([]tui.ACPRegistryAgent, 0, len(idx.Agents))
	for _, agent := range idx.Agents {
		kind, _ := agent.Kind(platform)
		existing, exists := configured[domain.ProviderInstanceID(agent.ID)]
		installedVersion := ""
		updateAvailable := false
		if exists && acpregistry.IsManagedInstall(agent.ID, existing.RegistryVersion, existing.Command, agentsDir) {
			installedVersion = acpregistry.InferInstalledVersion(agent.ID, existing.RegistryVersion, existing.Command, existing.Args, agentsDir)
			updateAvailable = acpregistry.IsNewerVersion(agent.Version, installedVersion)
		}
		agents = append(agents, tui.ACPRegistryAgent{
			ID:               agent.ID,
			Name:             agent.Name,
			Version:          agent.Version,
			InstalledVersion: installedVersion,
			UpdateAvailable:  updateAvailable,
			Description:      agent.Description,
			InstallsAs:       kind,
			Configured:       exists,
		})
	}
	return agents, nil
}

func (a *App) InstallACPRegistryAgent(ctx context.Context, agentID string) (provider.ProbeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmedID := strings.TrimSpace(agentID)
	if trimmedID == "" {
		return provider.ProbeResult{}, fmt.Errorf("acp registry: agent id is required")
	}
	idx, err := a.acpRegistry.Index(ctx)
	if err != nil {
		return provider.ProbeResult{}, err
	}
	agent, ok := idx.Agent(trimmedID)
	if !ok {
		return provider.ProbeResult{}, fmt.Errorf("acp registry: unknown agent %q", trimmedID)
	}

	id := domain.ProviderInstanceID(agent.ID)
	driver := config.ACPDriver(id)
	cfg := a.Config()
	if existing, exists := cfg.Providers[id]; exists && existing.Driver != "" && existing.Driver != domain.DriverACP && existing.Driver != driver {
		return provider.ProbeResult{}, fmt.Errorf("provider %q already exists with the %s driver", id, existing.Driver)
	}

	launch, err := a.acpRegistry.Install(ctx, agent, acpregistry.HostPlatform(), filepath.Join(cfg.HomeDir, config.AgentsDirName))
	if err != nil {
		return provider.ProbeResult{}, err
	}

	var entry config.ProviderInstanceConfig
	if _, err := a.UpdateConfig(func(next *config.Config) error {
		if next.Providers == nil {
			next.Providers = make(map[domain.ProviderInstanceID]config.ProviderInstanceConfig)
		}
		existing := next.Providers[id]
		if existing.Driver != "" && existing.Driver != domain.DriverACP && existing.Driver != driver {
			return fmt.Errorf("provider %q already exists with the %s driver", id, existing.Driver)
		}
		entry = registryProviderConfig(existing, agent, driver, launch)
		next.Providers[id] = entry
		return nil
	}); err != nil {
		return provider.ProbeResult{}, err
	}

	a.probeCacheMu.Lock()
	delete(a.probeCache, id)
	a.probeCacheMu.Unlock()

	if !entry.IsEnabled() {
		return provider.ProbeResult{
			InstanceID:  id,
			Driver:      entry.Driver,
			DisplayName: entry.DisplayName,
			Error:       "provider is disabled in config.toml",
		}, nil
	}

	adapter := acp.NewAdapterFromConfig(id, entry)
	if err := a.registry.Register(adapter); err != nil {
		return provider.ProbeResult{}, fmt.Errorf("register provider %q: %w", id, err)
	}
	return a.ProbeProvider(ctx, id)
}

func registryProviderConfig(existing config.ProviderInstanceConfig, agent acpregistry.Agent, driver domain.ProviderDriverKind, launch acpregistry.Launch) config.ProviderInstanceConfig {
	enabled := true
	return config.ProviderInstanceConfig{
		Driver:          driver,
		DisplayName:     cmp.Or(existing.DisplayName, agent.Name),
		Enabled:         cmp.Or(existing.Enabled, &enabled),
		Command:         launch.Command,
		Args:            launch.Args,
		Env:             mergedRegistryEnv(existing.Env, launch.Env),
		DefaultModel:    existing.DefaultModel,
		Models:          existing.Models,
		Workdir:         existing.Workdir,
		AuthMethod:      existing.AuthMethod,
		RegistryVersion: agent.Version,
	}
}

func mergedRegistryEnv(user, registry map[string]string) map[string]string {
	if len(user)+len(registry) == 0 {
		return nil
	}
	env := make(map[string]string, len(user)+len(registry))
	maps.Copy(env, registry)
	maps.Copy(env, user)
	return env
}
