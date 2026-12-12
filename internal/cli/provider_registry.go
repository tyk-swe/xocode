package cli

import (
	"cmp"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/acpregistry"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

var registryDrivers = map[string]domain.ProviderDriverKind{
	"antigravity-acp": domain.DriverAntigravity,
	"pi-acp":          domain.DriverPi,
}

type registryAgentEntry struct {
	ID          string           `json:"id"`
	Name        string           `json:"name"`
	Version     string           `json:"version"`
	Description string           `json:"description,omitempty"`
	InstallsAs  acpregistry.Kind `json:"installsAs,omitempty"`
}

func newProviderRegistryCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "registry",
		Short: "List the agents in the ACP registry and how each one installs on this machine",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			idx, err := st.cfg.acpRegistry.Index(cmd.Context())
			if err != nil {
				return err
			}
			platform := acpregistry.HostPlatform()
			entries := make([]registryAgentEntry, 0, len(idx.Agents))
			for _, agent := range idx.Agents {
				kind, _ := agent.Kind(platform)
				entries = append(entries, registryAgentEntry{
					ID:          agent.ID,
					Name:        agent.Name,
					Version:     agent.Version,
					Description: agent.Description,
					InstallsAs:  kind,
				})
			}
			return writeList(st, cmd, entries, "The ACP registry lists no agents.",
				"ID\tNAME\tVERSION\tINSTALLS AS",
				func(w io.Writer, e registryAgentEntry) {
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", e.ID, e.Name, e.Version, cmp.Or(string(e.InstallsAs), "unavailable"))
				})
		},
	}
}

func newProviderInstallCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "install <agent-id>",
		Short: "Install an agent from the ACP registry and add it as an ACP provider in config.toml",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			resolvedHome, err := st.effectiveHomeDir()
			if err != nil {
				return err
			}
			homeDir, err := filepath.Abs(resolvedHome)
			if err != nil {
				return err
			}
			idx, err := st.cfg.acpRegistry.Index(ctx)
			if err != nil {
				return err
			}
			agent, ok := idx.Agent(strings.TrimSpace(args[0]))
			if !ok {
				return fmt.Errorf("the ACP registry has no agent %q (run `xocode provider registry` to list them)", args[0])
			}
			launch, err := st.cfg.acpRegistry.Install(ctx, agent, acpregistry.HostPlatform(), filepath.Join(homeDir, config.AgentsDirName))
			if err != nil {
				return err
			}
			cfg, err := config.LoadFromDir(homeDir)
			if err != nil {
				return err
			}
			id := domain.ProviderInstanceID(agent.ID)
			existing := cfg.Providers[id]
			driver := cmp.Or(registryDrivers[agent.ID], domain.DriverACP)
			if existing.Driver != "" && existing.Driver != domain.DriverACP && existing.Driver != driver {
				return fmt.Errorf("provider %q already exists with the %s driver", id, existing.Driver)
			}
			entry := registryProvider(existing, agent, driver, launch)
			cfg.Providers[id] = entry
			if err := saveConfig(cmd, cfg); err != nil {
				return err
			}

			path := config.ConfigPath(cfg.HomeDir)
			installed := fmt.Sprintf("Installed %s %s in %s", agent.Name, agent.Version, launch.Dir)
			if launch.Kind != acpregistry.KindBinary {
				installed = fmt.Sprintf("%s %s runs through %s, which downloads it the first time it starts", agent.Name, agent.Version, launch.Kind)
			}
			return st.writeResult(cmd, map[string]any{
				"id":         id,
				"configPath": path,
				"agent":      map[string]string{"id": agent.ID, "name": agent.Name, "version": agent.Version},
				"installsAs": launch.Kind,
				"installDir": launch.Dir,
				"provider":   entry,
			}, "%s\nSaved provider %q with the %s driver to %s\n", installed, id, entry.Driver, path)
		},
	}
}

func registryProvider(existing config.ProviderInstanceConfig, agent acpregistry.Agent, driver domain.ProviderDriverKind, launch acpregistry.Launch) config.ProviderInstanceConfig {
	enabled := true
	return config.ProviderInstanceConfig{
		Driver:       driver,
		DisplayName:  cmp.Or(existing.DisplayName, agent.Name),
		Enabled:      cmp.Or(existing.Enabled, &enabled),
		Command:      launch.Command,
		Args:         launch.Args,
		Env:          mergedEnv(existing.Env, launch.Env),
		DefaultModel: existing.DefaultModel,
		Models:       existing.Models,
		Workdir:      existing.Workdir,
		AuthMethod:   existing.AuthMethod,
	}
}

func mergedEnv(user, registry map[string]string) map[string]string {
	if len(user)+len(registry) == 0 {
		return nil
	}
	env := make(map[string]string, len(user)+len(registry))
	maps.Copy(env, registry)
	maps.Copy(env, user)
	return env
}
