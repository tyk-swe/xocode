package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/acpregistry"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type registryAgentEntry struct {
	ID          string           `json:"id"`
	Name        string           `json:"name"`
	Version     string           `json:"version"`
	Description string           `json:"description,omitempty"`
	InstallsAs  acpregistry.Kind `json:"installsAs,omitempty"`
}

type providerUpdateEntry struct {
	ID                  string                       `json:"id"`
	Name                string                       `json:"name"`
	Driver              domain.ProviderDriverKind    `json:"driver,omitempty"`
	InstalledVersion    string                       `json:"installedVersion,omitempty"`
	LatestVersion       string                       `json:"latestVersion"`
	UpdateAvailable     bool                         `json:"updateAvailable"`
	Kind                acpregistry.Kind             `json:"kind,omitempty"`
	Compatibility       provider.CompatibilityStatus `json:"compatibility,omitempty"`
	LatestCompatibility provider.CompatibilityStatus `json:"latestCompatibility,omitempty"`
	BlockedReason       string                       `json:"blockedReason,omitempty"`
	PackageManagerHint  string                       `json:"packageManagerHint,omitempty"`
	CheckError          string                       `json:"checkError,omitempty"`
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

func (st *rootState) vendorUpgradeCoordinator(homeDir string) *provider.UpgradeCoordinator {
	if st.cfg.vendorUpgrader != nil {
		if strings.TrimSpace(st.cfg.vendorUpgrader.HomeDir) == "" {
			st.cfg.vendorUpgrader.HomeDir = homeDir
		}
		if st.cfg.vendorUpgrader.ActiveTurns == nil {
			st.cfg.vendorUpgrader.ActiveTurns = st.vendorActiveTurnChecker(homeDir)
		}
		return st.cfg.vendorUpgrader
	}
	coord := provider.NewUpgradeCoordinator(homeDir, st.cfg.acpRegistry.HTTP)
	coord.ActiveTurns = st.vendorActiveTurnChecker(homeDir)
	return coord
}

func (st *rootState) vendorActiveTurnChecker(homeDir string) provider.ActiveTurnChecker {
	return func(ctx context.Context, id domain.ProviderInstanceID, driver domain.ProviderDriverKind) (bool, error) {
		if st.cfg.hasCustomConnect && st.cfg.connect != nil {
			c, cleanup, err := st.cfg.connect(ctx, homeDir)
			if err != nil {
				return false, nil
			}
			if cleanup != nil {
				defer cleanup()
			}
			checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			busy, checkErr := c.ProviderHasActiveTurns(checkCtx, id, driver)
			if checkErr != nil {
				return false, nil
			}
			return busy, nil
		}
		checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		c, err := client.Dial(checkCtx, homeDir)
		if err != nil || c == nil {
			return false, nil
		}
		defer c.Close()
		busy, checkErr := c.ProviderHasActiveTurns(checkCtx, id, driver)
		if checkErr != nil {
			return false, nil
		}
		return busy, nil
	}
}

func vendorLifecycleRequestFor(id domain.ProviderInstanceID, pcfg config.ProviderInstanceConfig, spec provider.VendorCLISpec) provider.VendorLifecycleRequest {
	return provider.VendorLifecycleRequest{
		InstanceID:     cmp.Or(id, spec.InstanceID),
		Spec:           spec,
		Binary:         cmp.Or(strings.TrimSpace(pcfg.Command), spec.Binary),
		ExtraArgs:      slices.Clone(pcfg.Args),
		UpgradeCommand: slices.Clone(pcfg.UpgradeCommand),
	}
}

func resolveVendorTarget(cfg config.Config, targetID string) (domain.ProviderInstanceID, config.ProviderInstanceConfig, provider.VendorCLISpec, bool) {
	id := domain.ProviderInstanceID(strings.TrimSpace(targetID))
	if existing, ok := cfg.Providers[id]; ok {
		if spec, isVendor := provider.VendorCLISpecByDriver(existing.Driver); isVendor {
			return id, existing, spec, true
		}
	}
	if spec, ok := provider.VendorCLISpecByID(targetID); ok {
		existing := cfg.Providers[spec.InstanceID]
		return spec.InstanceID, existing, spec, true
	}
	return "", config.ProviderInstanceConfig{}, provider.VendorCLISpec{}, false
}

func newProviderInstallCmd(st *rootState) *cobra.Command {
	var quietFlag bool

	cmd := &cobra.Command{
		Use:   "install <agent-id>",
		Short: "Install a vendor CLI (claude, codex, pi) or an ACP registry agent and configure it in config.toml",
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

			rawTarget := strings.TrimSpace(args[0])
			if spec, isVendor := provider.VendorCLISpecByID(rawTarget); isVendor {
				return runVendorInstall(ctx, st, cmd, homeDir, spec, quietFlag)
			}

			st.writeStatus(cmd, quietFlag, "Fetching ACP registry index...")
			idx, err := st.cfg.acpRegistry.Index(ctx)
			if err != nil {
				return err
			}
			agent, ok := idx.Agent(rawTarget)
			if !ok {
				return fmt.Errorf("the ACP registry has no agent %q (run `xocode provider registry` to list them, or install a vendor CLI: claude, codex, pi)", args[0])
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

func runVendorInstall(ctx context.Context, st *rootState, cmd *cobra.Command, homeDir string, spec provider.VendorCLISpec, quietFlag bool) error {
	cfg, err := config.LoadFromDir(homeDir)
	if err != nil {
		return err
	}
	existing := cfg.Providers[spec.InstanceID]
	st.writeStatus(cmd, quietFlag, "Installing %s CLI...", spec.DisplayName)
	coord := st.vendorUpgradeCoordinator(homeDir)
	res, err := coord.Install(ctx, vendorLifecycleRequestFor(spec.InstanceID, existing, spec))
	if err != nil {
		return err
	}

	var entry config.ProviderInstanceConfig
	savedCfg, err := mutateConfig(cmd, homeDir, func(next *config.Config) error {
		if next.Providers == nil {
			next.Providers = make(map[domain.ProviderInstanceID]config.ProviderInstanceConfig)
		}
		cur := next.Providers[spec.InstanceID]
		enabled := true
		cur.Driver = spec.Driver
		cur.DisplayName = cmp.Or(cur.DisplayName, spec.DisplayName)
		cur.Enabled = &enabled
		cur.Command = cmp.Or(cur.Command, spec.Binary)
		next.Providers[spec.InstanceID] = cur
		entry = cur
		return nil
	})
	if err != nil {
		return err
	}

	path := config.ConfigPath(savedCfg.HomeDir)
	return st.writeResult(cmd, map[string]any{
		"id":            res.InstanceID,
		"configPath":    path,
		"version":       res.Version,
		"compatibility": res.Compatibility,
		"executable":    res.ExecutablePath,
		"installsAs":    "vendor",
		"provider":      entry,
	}, "Installed %s %s (%s)\nSaved provider %q with the %s driver to %s\n",
		spec.DisplayName, res.Version, cmp.Or(string(res.Compatibility), "verified"), res.InstanceID, entry.Driver, path)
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

func configuredVendorInstances(cfg config.Config) []struct {
	id   domain.ProviderInstanceID
	cfg  config.ProviderInstanceConfig
	spec provider.VendorCLISpec
} {
	var items []struct {
		id   domain.ProviderInstanceID
		cfg  config.ProviderInstanceConfig
		spec provider.VendorCLISpec
	}
	for _, id := range slices.Sorted(maps.Keys(cfg.Providers)) {
		p := cfg.Providers[id]
		spec, ok := provider.VendorCLISpecByDriver(p.Driver)
		if !ok {
			continue
		}
		items = append(items, struct {
			id   domain.ProviderInstanceID
			cfg  config.ProviderInstanceConfig
			spec provider.VendorCLISpec
		}{id: id, cfg: p, spec: spec})
	}
	return items
}

func newProviderUpdatesCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "updates",
		Short: "Check installed vendor CLIs and ACP registry agents for available updates",
		Args:  cobra.NoArgs,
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
			cfg, err := config.LoadFromDir(homeDir)
			if err != nil {
				return err
			}

			agentsDir := filepath.Join(homeDir, config.AgentsDirName)
			acpInstalled := installedRegistryAgents(cfg, agentsDir)
			var statuses []providerUpdateEntry

			if len(acpInstalled) > 0 {
				idx, idxErr := st.cfg.acpRegistry.Index(ctx)
				if idxErr != nil {
					return idxErr
				}
				platform := acpregistry.HostPlatform()
				for _, s := range acpregistry.CheckUpdates(idx, acpInstalled, platform, agentsDir) {
					statuses = append(statuses, providerUpdateEntry{
						ID:               s.ID,
						Name:             s.Name,
						InstalledVersion: s.InstalledVersion,
						LatestVersion:    s.LatestVersion,
						UpdateAvailable:  s.UpdateAvailable,
						Kind:             s.Kind,
					})
				}
			}

			coord := st.vendorUpgradeCoordinator(homeDir)
			for _, item := range configuredVendorInstances(cfg) {
				req := vendorLifecycleRequestFor(item.id, item.cfg, item.spec)
				if _, resolveErr := provider.ResolveExecutable(req.Binary); resolveErr != nil {
					continue
				}
				vs := coord.CheckUpdate(ctx, req)
				if !vs.Installed {
					continue
				}
				statuses = append(statuses, providerUpdateEntry{
					ID:                  string(vs.InstanceID),
					Name:                vs.Name,
					Driver:              vs.Driver,
					InstalledVersion:    vs.InstalledVersion,
					LatestVersion:       vs.LatestVersion,
					UpdateAvailable:     vs.UpdateAvailable,
					Kind:                acpregistry.Kind("vendor"),
					Compatibility:       vs.InstalledCompatibility,
					LatestCompatibility: vs.LatestCompatibility,
					BlockedReason:       vs.BlockedReason,
					PackageManagerHint:  vs.PackageManagerHint,
					CheckError:          vs.CheckError,
				})
			}

			return writeList(st, cmd, statuses, "No installed vendor CLIs or ACP registry agents found.",
				"ID\tNAME\tINSTALLED\tLATEST\tSTATUS\tINSTALLS AS",
				func(w io.Writer, s providerUpdateEntry) {
					status := "up-to-date"
					switch {
					case s.CheckError != "":
						status = "check-failed"
					case s.BlockedReason != "":
						status = "blocked (" + string(s.LatestCompatibility) + ")"
					case s.UpdateAvailable:
						status = "update-available"
					}
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
						s.ID, s.Name, cmp.Or(s.InstalledVersion, "-"), cmp.Or(s.LatestVersion, "-"), status, cmp.Or(string(s.Kind), "unavailable"))
				})
		},
	}
}

type providerUpgradeEntry struct {
	ID              domain.ProviderInstanceID     `json:"id"`
	Name            string                        `json:"name"`
	PreviousVersion string                        `json:"previousVersion,omitempty"`
	Version         string                        `json:"version"`
	Compatibility   provider.CompatibilityStatus  `json:"compatibility,omitempty"`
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
		Short: "Upgrade one or all installed vendor CLIs and ACP registry agents while preserving user config overrides",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if len(args) == 0 && !allFlag {
				return fmt.Errorf("specify an agent id or pass --all to upgrade all outdated providers")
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

			if len(args) == 1 {
				targetID := strings.TrimSpace(args[0])
				if id, pcfg, spec, isVendor := resolveVendorTarget(cfg, targetID); isVendor {
					return runSingleVendorUpgrade(ctx, st, cmd, homeDir, id, pcfg, spec, quietFlag)
				}
			}

			agentsDir := filepath.Join(homeDir, config.AgentsDirName)
			results := make([]providerUpgradeEntry, 0)

			var acpTargets []acpregistry.UpdateStatus
			var idx acpregistry.Index
			acpInstalled := installedRegistryAgents(cfg, agentsDir)
			needACP := len(args) == 1 || len(acpInstalled) > 0
			if needACP {
				st.writeStatus(cmd, quietFlag, "Fetching ACP registry index...")
				var idxErr error
				idx, idxErr = st.cfg.acpRegistry.Index(ctx)
				if idxErr != nil {
					return idxErr
				}
				platform := acpregistry.HostPlatform()
				if len(args) == 1 {
					targetID := strings.TrimSpace(args[0])
					existing, exists := cfg.Providers[domain.ProviderInstanceID(targetID)]
					if !exists {
						return fmt.Errorf("provider %q is not installed in config.toml (run `xocode provider install %s` first)", targetID, targetID)
					}
					if !existing.Driver.SpeaksACP() {
						return fmt.Errorf("provider %q uses the %s driver, which does not support managed upgrades", targetID, existing.Driver)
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
					acpTargets = []acpregistry.UpdateStatus{{
						ID:               agent.ID,
						Name:             agent.Name,
						InstalledVersion: cur,
						LatestVersion:    agent.Version,
						UpdateAvailable:  acpregistry.IsNewerVersion(agent.Version, cur),
						Kind:             kind,
					}}
				} else {
					for _, s := range acpregistry.CheckUpdates(idx, acpInstalled, platform, agentsDir) {
						if s.UpdateAvailable {
							acpTargets = append(acpTargets, s)
						}
					}
				}
			}

			platform := acpregistry.HostPlatform()
			for _, target := range acpTargets {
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

			if allFlag {
				coord := st.vendorUpgradeCoordinator(homeDir)
				for _, item := range configuredVendorInstances(cfg) {
					req := vendorLifecycleRequestFor(item.id, item.cfg, item.spec)
					if _, resolveErr := provider.ResolveExecutable(req.Binary); resolveErr != nil {
						continue
					}
					status := coord.CheckUpdate(ctx, req)
					if !status.Installed || !status.UpdateAvailable {
						continue
					}
					st.writeStatus(cmd, quietFlag, "Upgrading %s (%s -> %s)...", item.spec.DisplayName, cmp.Or(status.InstalledVersion, "unknown"), status.LatestVersion)
					req.TargetVersion = status.LatestVersion
					up, upErr := coord.Upgrade(ctx, req)
					if upErr != nil {
						return upErr
					}
					results = append(results, providerUpgradeEntry{
						ID:              up.InstanceID,
						Name:            up.Name,
						PreviousVersion: up.PreviousVersion,
						Version:         up.Version,
						Compatibility:   up.Compatibility,
						InstallsAs:      acpregistry.Kind("vendor"),
						Upgraded:        up.Upgraded,
						Provider:        item.cfg,
					})
				}
			}

			if len(results) == 0 {
				return st.writeResult(cmd, map[string]any{"upgraded": []providerUpgradeEntry{}}, "All installed providers are up to date.\n")
			}

			return writeUpgradeResults(st, cmd, results)
		},
	}

	cmd.Flags().BoolVar(&allFlag, "all", false, "Upgrade all outdated vendor CLIs and ACP registry agents")
	cmd.Flags().BoolVarP(&quietFlag, "quiet", "q", false, "Suppress progress updates")
	return cmd
}

func runSingleVendorUpgrade(
	ctx context.Context,
	st *rootState,
	cmd *cobra.Command,
	homeDir string,
	id domain.ProviderInstanceID,
	pcfg config.ProviderInstanceConfig,
	spec provider.VendorCLISpec,
	quietFlag bool,
) error {
	coord := st.vendorUpgradeCoordinator(homeDir)
	req := vendorLifecycleRequestFor(id, pcfg, spec)
	st.writeStatus(cmd, quietFlag, "Checking and upgrading %s CLI...", spec.DisplayName)
	up, err := coord.Upgrade(ctx, req)
	if err != nil {
		return err
	}
	entry := providerUpgradeEntry{
		ID:              up.InstanceID,
		Name:            up.Name,
		PreviousVersion: up.PreviousVersion,
		Version:         up.Version,
		Compatibility:   up.Compatibility,
		InstallsAs:      acpregistry.Kind("vendor"),
		Upgraded:        up.Upgraded,
		Provider:        pcfg,
	}
	return writeUpgradeResults(st, cmd, []providerUpgradeEntry{entry})
}

func writeUpgradeResults(st *rootState, cmd *cobra.Command, results []providerUpgradeEntry) error {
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
}

func registryProvider(existing config.ProviderInstanceConfig, agent acpregistry.Agent, driver domain.ProviderDriverKind, launch acpregistry.Launch) config.ProviderInstanceConfig {
	enabled := true
	next := existing
	next.Driver = driver
	next.DisplayName = cmp.Or(existing.DisplayName, agent.Name)
	next.Enabled = cmp.Or(existing.Enabled, &enabled)
	next.Command = launch.Command
	next.Args = slices.Clone(launch.Args)
	next.Env = mergedEnv(existing.Env, launch.Env)
	next.SecretEnv = maps.Clone(existing.SecretEnv)
	next.Models = slices.Clone(existing.Models)
	next.RegistryVersion = agent.Version
	return next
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
