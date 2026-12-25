package cli

import (
	"cmp"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/acpregistry"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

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
	var quietFlag bool

	cmd := &cobra.Command{
		Use:   "install <agent-id>",
		Short: "Install an agent from the ACP registry and add it as an ACP provider in config.toml",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			resolvedHome, err := st.localHomeDir()
			if err != nil {
				return err
			}
			homeDir, err := filepath.Abs(resolvedHome)
			if err != nil {
				return err
			}
			st.writeStatus(cmd, quietFlag, "Fetching ACP registry index...")
			idx, err := st.cfg.acpRegistry.Index(ctx)
			if err != nil {
				return err
			}
			agent, ok := idx.Agent(strings.TrimSpace(args[0]))
			if !ok {
				return fmt.Errorf("the ACP registry has no agent %q (run `xocode provider registry` to list them)", args[0])
			}
			platform := acpregistry.HostPlatform()
			if kind, _ := agent.Kind(platform); kind == acpregistry.KindBinary {
				st.writeStatus(cmd, quietFlag, "Installing and unpacking %s %s...", agent.Name, agent.Version)
			} else {
				st.writeStatus(cmd, quietFlag, "Installing %s %s...", agent.Name, agent.Version)
			}
			launch, err := st.cfg.acpRegistry.Install(ctx, agent, platform, filepath.Join(homeDir, config.AgentsDirName))
			if err != nil {
				return err
			}
			id := domain.ProviderInstanceID(agent.ID)
			driver := config.ACPDriver(id)
			var entry config.ProviderInstanceConfig
			cfg, err := mutateConfig(cmd, homeDir, func(cfg *config.Config) error {
				if cfg.Providers == nil {
					cfg.Providers = make(map[domain.ProviderInstanceID]config.ProviderInstanceConfig)
				}
				existing := cfg.Providers[id]
				if existing.Driver != "" && existing.Driver != domain.DriverACP && existing.Driver != driver {
					return fmt.Errorf("provider %q already exists with the %s driver", id, existing.Driver)
				}
				entry = registryProvider(existing, agent, driver, launch)
				cfg.Providers[id] = entry
				return nil
			})
			if err != nil {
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

	cmd.Flags().BoolVarP(&quietFlag, "quiet", "q", false, "Suppress progress updates")
	return cmd
}

func installedRegistryAgents(cfg config.Config, agentsDir string) []acpregistry.InstalledAgent {
	installed := make([]acpregistry.InstalledAgent, 0, len(cfg.Providers))
	for _, id := range slices.Sorted(maps.Keys(cfg.Providers)) {
		p := cfg.Providers[id]
		if !p.Driver.SpeaksACP() {
			continue
		}
		if !acpregistry.IsManagedInstall(string(id), p.RegistryVersion, p.Command, agentsDir) {
			continue
		}
		installed = append(installed, acpregistry.InstalledAgent{
			ID:      string(id),
			Version: p.RegistryVersion,
			Command: p.Command,
			Args:    p.Args,
		})
	}
	return installed
}

func newProviderUpdatesCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "updates",
		Short: "Check installed ACP registry agents for available updates",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			resolvedHome, err := st.localHomeDir()
			if err != nil {
				return err
			}
			homeDir, err := filepath.Abs(resolvedHome)
			if err != nil {
				return err
			}
			cfg, err := config.LoadFromDir(homeDir)
			if err != nil {
				return err
			}
			idx, err := st.cfg.acpRegistry.Index(cmd.Context())
			if err != nil {
				return err
			}
			platform := acpregistry.HostPlatform()
			agentsDir := filepath.Join(homeDir, config.AgentsDirName)
			statuses := acpregistry.CheckUpdates(idx, installedRegistryAgents(cfg, agentsDir), platform, agentsDir)
			return writeList(st, cmd, statuses, "No installed ACP registry agents found.",
				"ID\tNAME\tINSTALLED\tLATEST\tSTATUS\tINSTALLS AS",
				func(w io.Writer, s acpregistry.UpdateStatus) {
					status := "up-to-date"
					if s.UpdateAvailable {
						status = "update-available"
					}
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
						s.ID, s.Name, cmp.Or(s.InstalledVersion, "-"), s.LatestVersion, status, cmp.Or(string(s.Kind), "unavailable"))
				})
		},
	}
}

type providerUpgradeEntry struct {
	ID              domain.ProviderInstanceID     `json:"id"`
	Name            string                        `json:"name"`
	PreviousVersion string                        `json:"previousVersion,omitempty"`
	Version         string                        `json:"version"`
	InstallsAs      acpregistry.Kind              `json:"installsAs"`
	InstallDir      string                        `json:"installDir,omitempty"`
	Upgraded        bool                          `json:"upgraded"`
	Provider        config.ProviderInstanceConfig `json:"provider"`
}

func newProviderUpgradeCmd(st *rootState) *cobra.Command {
	var (
		allFlag   bool
		quietFlag bool
	)

	cmd := &cobra.Command{
		Use:   "upgrade [agent-id]",
		Short: "Upgrade one or all installed ACP registry agents while preserving user config overrides",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if len(args) == 0 && !allFlag {
				return fmt.Errorf("specify an agent id or pass --all to upgrade all outdated ACP registry agents")
			}
			if len(args) == 1 && allFlag {
				return fmt.Errorf("cannot combine an agent id with --all")
			}
			resolvedHome, err := st.localHomeDir()
			if err != nil {
				return err
			}
			homeDir, err := filepath.Abs(resolvedHome)
			if err != nil {
				return err
			}
			cfg, err := config.LoadFromDir(homeDir)
			if err != nil {
				return err
			}
			st.writeStatus(cmd, quietFlag, "Fetching ACP registry index...")
			idx, err := st.cfg.acpRegistry.Index(ctx)
			if err != nil {
				return err
			}
			platform := acpregistry.HostPlatform()
			agentsDir := filepath.Join(homeDir, config.AgentsDirName)

			var targets []acpregistry.UpdateStatus
			if len(args) == 1 {
				targetID := strings.TrimSpace(args[0])
				existing, exists := cfg.Providers[domain.ProviderInstanceID(targetID)]
				if !exists {
					return fmt.Errorf("provider %q is not installed in config.toml (run `xocode provider install %s` first)", targetID, targetID)
				}
				if !existing.Driver.SpeaksACP() {
					return fmt.Errorf("provider %q uses the %s driver, which is not an ACP registry agent", targetID, existing.Driver)
				}
				if !acpregistry.IsManagedInstall(targetID, existing.RegistryVersion, existing.Command, agentsDir) {
					return fmt.Errorf("provider %q is not managed by the ACP registry (run `xocode provider install %s` to switch it to the registry package)", targetID, targetID)
				}
				agent, ok := idx.Agent(targetID)
				if !ok {
					return fmt.Errorf("the ACP registry has no agent %q", targetID)
				}
				kind, _ := agent.Kind(platform)
				cur := acpregistry.InferInstalledVersion(targetID, existing.RegistryVersion, existing.Command, existing.Args, agentsDir)
				targets = []acpregistry.UpdateStatus{{
					ID:               agent.ID,
					Name:             agent.Name,
					InstalledVersion: cur,
					LatestVersion:    agent.Version,
					UpdateAvailable:  acpregistry.IsNewerVersion(agent.Version, cur),
					Kind:             kind,
				}}
			} else {
				for _, s := range acpregistry.CheckUpdates(idx, installedRegistryAgents(cfg, agentsDir), platform, agentsDir) {
					if s.UpdateAvailable {
						targets = append(targets, s)
					}
				}
			}

			if len(targets) == 0 {
				return st.writeResult(cmd, map[string]any{"upgraded": []providerUpgradeEntry{}}, "All installed ACP registry agents are up to date.\n")
			}

			results := make([]providerUpgradeEntry, 0, len(targets))
			for _, target := range targets {
				agent, ok := idx.Agent(target.ID)
				if !ok {
					continue
				}
				id := domain.ProviderInstanceID(agent.ID)
				if !target.UpdateAvailable && len(args) == 1 {
					existing := cfg.Providers[id]
					results = append(results, providerUpgradeEntry{
						ID:              id,
						Name:            agent.Name,
						PreviousVersion: target.InstalledVersion,
						Version:         agent.Version,
						InstallsAs:      target.Kind,
						Upgraded:        false,
						Provider:        existing,
					})
					continue
				}
				st.writeStatus(cmd, quietFlag, "Upgrading %s (%s -> %s)...", agent.Name, cmp.Or(target.InstalledVersion, "unknown"), agent.Version)
				launch, err := st.cfg.acpRegistry.Upgrade(ctx, agent, platform, agentsDir)
				if err != nil {
					return err
				}
				driver := config.ACPDriver(id)
				var entry config.ProviderInstanceConfig
				if _, err := mutateConfig(cmd, homeDir, func(next *config.Config) error {
					if next.Providers == nil {
						next.Providers = make(map[domain.ProviderInstanceID]config.ProviderInstanceConfig)
					}
					existing := next.Providers[id]
					if existing.Driver != "" && !existing.Driver.SpeaksACP() {
						return fmt.Errorf("provider %q already exists with the %s driver", id, existing.Driver)
					}
					effectiveDriver := cmp.Or(existing.Driver, driver)
					if effectiveDriver == domain.DriverACP && driver != domain.DriverACP {
						effectiveDriver = driver
					}
					entry = registryProvider(existing, agent, effectiveDriver, launch)
					next.Providers[id] = entry
					return nil
				}); err != nil {
					return err
				}
				results = append(results, providerUpgradeEntry{
					ID:              id,
					Name:            agent.Name,
					PreviousVersion: target.InstalledVersion,
					Version:         agent.Version,
					InstallsAs:      launch.Kind,
					InstallDir:      launch.Dir,
					Upgraded:        true,
					Provider:        entry,
				})
			}

			if st.asJSON {
				return st.writeJSON(cmd, map[string]any{"upgraded": results})
			}
			out := cmd.OutOrStdout()
			for _, r := range results {
				if !r.Upgraded {
					fmt.Fprintf(out, "%s is already at %s\n", r.ID, r.Version)
					continue
				}
				fmt.Fprintf(out, "Upgraded %s from %s to %s (%s)\n", r.ID, cmp.Or(r.PreviousVersion, "unknown"), r.Version, r.InstallsAs)
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&allFlag, "all", false, "Upgrade all outdated ACP registry agents")
	cmd.Flags().BoolVarP(&quietFlag, "quiet", "q", false, "Suppress progress updates")
	return cmd
}

func registryProvider(existing config.ProviderInstanceConfig, agent acpregistry.Agent, driver domain.ProviderDriverKind, launch acpregistry.Launch) config.ProviderInstanceConfig {
	enabled := true
	return config.ProviderInstanceConfig{
		Driver:          driver,
		DisplayName:     cmp.Or(existing.DisplayName, agent.Name),
		Enabled:         cmp.Or(existing.Enabled, &enabled),
		Command:         launch.Command,
		Args:            launch.Args,
		Env:             mergedEnv(existing.Env, launch.Env),
		DefaultModel:    existing.DefaultModel,
		Models:          existing.Models,
		Workdir:         existing.Workdir,
		AuthMethod:      existing.AuthMethod,
		RegistryVersion: agent.Version,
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
