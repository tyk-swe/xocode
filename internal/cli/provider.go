package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type providerListEntry struct {
	InstanceID   domain.ProviderInstanceID   `json:"instanceId"`
	Driver       domain.ProviderDriverKind   `json:"driver"`
	DisplayName  string                      `json:"displayName"`
	Enabled      bool                        `json:"enabled"`
	Status       string                      `json:"status"`
	DefaultModel string                      `json:"defaultModel,omitempty"`
	ModelCount   int                         `json:"modelCount"`
	Command      string                      `json:"command,omitempty"`
	Capabilities domain.ProviderCapabilities `json:"capabilities"`
}

type providerStatusEntry struct {
	provider.ProbeResult
	Enabled bool   `json:"enabled"`
	Status  string `json:"status"`
}

type providerModelsEntry struct {
	InstanceID   domain.ProviderInstanceID `json:"instanceId"`
	Driver       domain.ProviderDriverKind `json:"driver"`
	DisplayName  string                    `json:"displayName"`
	Available    bool                      `json:"available"`
	Source       string                    `json:"source"`
	DefaultModel string                    `json:"defaultModel,omitempty"`
	Models       []provider.ModelInfo      `json:"models"`
}

func newProviderCmd(st *rootState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "provider",
		Short: "Inspect configured providers, check installed CLIs, and add ACP agents",
	}

	cmd.AddCommand(
		newProviderListCmd(st),
		newProviderStatusCmd(st),
		newProviderModelsCmd(st),
		newProviderAddCmd(st),
		newProviderAddACPCmd(st),
		newProviderLoginCmd(st),
		newProviderLogoutCmd(st),
		newProviderRegistryCmd(st),
		newProviderInstallCmd(st),
		newProviderUpdatesCmd(st),
		newProviderUpgradeCmd(st),
		newProviderRemoveCmd(st),
		newProviderSetEnabledCmd(st, true),
		newProviderSetEnabledCmd(st, false),
	)
	return cmd
}

func newProviderListCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List configured provider instances, drivers, and capabilities",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				cfg, err := a.Config(ctx)
				if err != nil {
					return err
				}
				probes, err := a.ProbeProviders(ctx)
				if err != nil {
					return err
				}
				entries := make([]providerListEntry, 0, len(probes)+len(cfg.Providers))
				seen := make(map[domain.ProviderInstanceID]struct{}, len(probes))
				for _, probe := range probes {
					seen[probe.InstanceID] = struct{}{}
					pcfg, configured := cfg.Providers[probe.InstanceID]
					enabled := !configured || pcfg.IsEnabled()
					entries = append(entries, providerListEntry{
						InstanceID:   probe.InstanceID,
						Driver:       probe.Driver,
						DisplayName:  probe.DisplayName,
						Enabled:      enabled,
						Status:       providerProbeStatus(enabled, probe.Installed, probe.Available),
						DefaultModel: cmp.Or(pcfg.DefaultModel, probe.DefaultModel),
						ModelCount:   len(probe.Models),
						Command:      pcfg.Command,
						Capabilities: probe.Capabilities,
					})
				}
				for id, pcfg := range cfg.Providers {
					if _, ok := seen[id]; ok {
						continue
					}
					enabled := pcfg.IsEnabled()
					entries = append(entries, providerListEntry{
						InstanceID:   id,
						Driver:       pcfg.Driver,
						DisplayName:  cmp.Or(strings.TrimSpace(pcfg.DisplayName), string(id)),
						Enabled:      enabled,
						Status:       providerProbeStatus(enabled, false, false),
						DefaultModel: pcfg.DefaultModel,
						ModelCount:   len(pcfg.Models),
						Command:      pcfg.Command,
					})
				}
				slices.SortFunc(entries, func(a, b providerListEntry) int {
					return cmp.Compare(a.InstanceID, b.InstanceID)
				})

				return writeList(st, cmd, entries, "No providers configured.",
					"ID\tDRIVER\tNAME\tSTATUS\tDEFAULT MODEL\tMODELS\tCAPABILITIES",
					func(w io.Writer, e providerListEntry) {
						fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%s\n",
							e.InstanceID, e.Driver, e.DisplayName, e.Status, valueOrDash(e.DefaultModel), e.ModelCount, formatCapabilitiesSummary(e.Capabilities))
					})
			})
		},
	}
}

func newProviderStatusCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Run passive health probes to check installed provider CLIs without starting sessions",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				cfg, err := a.Config(ctx)
				if err != nil {
					return err
				}
				probes, err := a.ProbeProviders(ctx)
				if err != nil {
					return err
				}
				entries := make([]providerStatusEntry, 0, len(probes)+len(cfg.Providers))
				seen := make(map[domain.ProviderInstanceID]struct{}, len(probes))
				for _, r := range probes {
					seen[r.InstanceID] = struct{}{}
					pcfg, configured := cfg.Providers[r.InstanceID]
					enabled := !configured || pcfg.IsEnabled()
					entries = append(entries, providerStatusEntry{
						ProbeResult: r,
						Enabled:     enabled,
						Status:      providerProbeStatus(enabled, r.Installed, r.Available),
					})
				}
				for id, pcfg := range cfg.Providers {
					if _, ok := seen[id]; ok {
						continue
					}
					enabled := pcfg.IsEnabled()
					entries = append(entries, providerStatusEntry{
						ProbeResult: provider.ProbeResult{
							InstanceID:  id,
							Driver:      pcfg.Driver,
							DisplayName: cmp.Or(strings.TrimSpace(pcfg.DisplayName), string(id)),
							Detail:      "disabled in config.toml",
						},
						Enabled: enabled,
						Status:  providerProbeStatus(enabled, false, false),
					})
				}
				slices.SortFunc(entries, func(a, b providerStatusEntry) int {
					return cmp.Compare(a.InstanceID, b.InstanceID)
				})
				return writeList(st, cmd, entries, "No providers registered.",
					"ID\tDRIVER\tSTATUS\tVERSION\tEXECUTABLE\tDETAIL",
					func(w io.Writer, e providerStatusEntry) {
						fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
							e.InstanceID, e.Driver, e.Status,
							e.Version, e.ExecutablePath, truncateText(cmp.Or(e.Error, e.Detail), 60))
					})
			})
		},
	}
}

func collectProviderModels(ctx context.Context, a *client.Client, args []string, live bool) ([]providerModelsEntry, error) {
	if len(args) == 1 {
		id := domain.ProviderInstanceID(strings.TrimSpace(args[0]))
		if id == "" {
			return nil, fmt.Errorf("provider id must not be empty")
		}
		var (
			res    provider.ProbeResult
			source = "fallback"
			err    error
		)
		if live {
			res, source, err = a.DiscoverProviderModelsFor(ctx, id)
		} else {
			res, err = a.ProbeProvider(ctx, id)
		}
		if err != nil {
			return nil, err
		}
		return []providerModelsEntry{buildProviderModelsEntry(res, source)}, nil
	}
	if live {
		discovered, err := a.DiscoverAllProviderModels(ctx)
		if err != nil {
			return nil, err
		}
		entries := make([]providerModelsEntry, 0, len(discovered))
		for _, item := range discovered {
			entries = append(entries, buildProviderModelsEntry(item.Probe, item.Source))
		}
		return entries, nil
	}
	probes, err := a.ProbeProviders(ctx)
	if err != nil {
		return nil, err
	}
	entries := make([]providerModelsEntry, 0, len(probes))
	for _, res := range probes {
		entries = append(entries, buildProviderModelsEntry(res, "fallback"))
	}
	return entries, nil
}

func newProviderModelsCmd(st *rootState) *cobra.Command {
	var (
		liveFlag  bool
		quietFlag bool
	)

	cmd := &cobra.Command{
		Use:               "models [provider-id]",
		Short:             "List discovered or fallback models, context windows, efforts, and speed tiers",
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: st.completeProviderArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				if liveFlag {
					if len(args) == 1 {
						st.writeStatus(cmd, quietFlag, "Probing provider %s for live models...", strings.TrimSpace(args[0]))
					} else {
						st.writeStatus(cmd, quietFlag, "Probing enabled providers for live models...")
					}
				}
				entries, err := collectProviderModels(ctx, a, args, liveFlag)
				if err != nil {
					return err
				}
				if st.asJSON {
					return st.writeJSON(cmd, entries)
				}
				out := cmd.OutOrStdout()
				if len(entries) == 0 {
					fmt.Fprintln(out, "No providers registered.")
					return nil
				}
				for idx, entry := range entries {
					if idx > 0 {
						fmt.Fprintln(out)
					}
					fmt.Fprintf(out, "Provider: %s (%s, driver=%s, source=%s)\n",
						entry.InstanceID, entry.DisplayName, entry.Driver, entry.Source)
					if len(entry.Models) == 0 {
						fmt.Fprintln(out, "  No models reported.")
						continue
					}
					tw := newTabWriter(out)
					fmt.Fprintln(tw, "MODEL\tNAME\tCONTEXT\tEFFORTS\tSPEED\tFLAGS")
					for _, m := range entry.Models {
						isDef := m.IsDefault || (entry.DefaultModel != "" && m.ID == entry.DefaultModel)
						modelLabel := m.ID
						if isDef {
							modelLabel = "* " + modelLabel
						}
						fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
							modelLabel,
							cmp.Or(m.DisplayName, m.ID),
							formatContextWindow(m.ContextWindow),
							formatModelEfforts(m.Options),
							formatModelSpeed(m.Options),
							formatModelFlags(m, isDef),
						)
					}
					if err := tw.Flush(); err != nil {
						return err
					}
				}
				return nil
			})
		},
	}

	cmd.Flags().BoolVar(&liveFlag, "live", true, "Run live model discovery against enabled provider CLIs")
	cmd.Flags().BoolVarP(&quietFlag, "quiet", "q", false, "Suppress progress updates")
	return cmd
}

func buildProviderModelsEntry(res provider.ProbeResult, source string) providerModelsEntry {
	models := res.Models
	if models == nil {
		models = []provider.ModelInfo{}
	}
	return providerModelsEntry{
		InstanceID:   res.InstanceID,
		Driver:       res.Driver,
		DisplayName:  res.DisplayName,
		Available:    res.Available,
		Source:       source,
		DefaultModel: res.DefaultModel,
		Models:       models,
	}
}

func formatContextWindow(tokens int) string {
	if tokens <= 0 {
		return "-"
	}
	if tokens >= 1000000 && tokens%1000000 == 0 {
		return fmt.Sprintf("%dM", tokens/1000000)
	}
	if tokens >= 1000 && tokens%1000 == 0 {
		return fmt.Sprintf("%dk", tokens/1000)
	}
	return fmt.Sprintf("%d", tokens)
}

func formatModelEfforts(options []provider.ModelOptionDescriptor) string {
	for _, opt := range options {
		if opt.ID != "effort" && opt.Role != "reasoning" {
			continue
		}
		if opt.Kind == provider.ModelOptionSelect && len(opt.Choices) > 0 {
			parts := make([]string, 0, len(opt.Choices))
			for _, ch := range opt.Choices {
				if ch.IsDefault {
					parts = append(parts, ch.ID+"*")
				} else {
					parts = append(parts, ch.ID)
				}
			}
			return strings.Join(parts, ",")
		}
		if opt.Kind == provider.ModelOptionBoolean {
			return opt.ID
		}
	}
	return "-"
}

func formatModelSpeed(options []provider.ModelOptionDescriptor) string {
	for _, opt := range options {
		if opt.ID != "fastMode" && opt.ID != "serviceTier" && opt.Role != "speed" {
			continue
		}
		if opt.Kind == provider.ModelOptionBoolean {
			return "fast"
		}
		if opt.ID == "fastMode" {
			continue
		}
		var badges []string
		for _, ch := range opt.Choices {
			switch id := strings.ToLower(strings.TrimSpace(ch.ID)); id {
			case "", "default", "standard":
			case "priority", "fast":
				badges = append(badges, "fast")
			default:
				badges = append(badges, id)
			}
		}
		if len(badges) > 0 {
			return strings.Join(badges, ",")
		}
	}
	return "-"
}

func formatModelFlags(m provider.ModelInfo, isDefault bool) string {
	var flags []string
	if isDefault {
		flags = append(flags, "default")
	}
	if m.IsLegacy {
		flags = append(flags, "legacy")
	}
	if m.IsCustom {
		flags = append(flags, "custom")
	}
	return cmp.Or(strings.Join(flags, ","), "-")
}

func newProviderAddACPCmd(st *rootState) *cobra.Command {
	var (
		commandFlag      string
		argsFlag         []string
		displayNameFlag  string
		defaultModelFlag string
		modelsFlag       []string
		agentEnvFlag     []string
		workdirFlag      string
	)

	cmd := &cobra.Command{
		Use:   "add-acp <id>",
		Short: "Register a custom strict ACP-compliant CLI agent in config.toml",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.Contains(st.envName, "=") {
				return fmt.Errorf("--env selects a linked remote peer environment; pass agent process environment variables with --agent-env %s", st.envName)
			}
			id := domain.ProviderInstanceID(strings.TrimSpace(args[0]))
			if id == "" {
				return fmt.Errorf("provider id must not be empty")
			}
			if strings.TrimSpace(commandFlag) == "" {
				return fmt.Errorf("--command is required")
			}
			command := strings.TrimSpace(commandFlag)
			if strings.TrimSpace(st.envName) == "" {
				resolved, err := commandPath(commandFlag)
				if err != nil {
					return err
				}
				command = resolved
			}

			envMap, err := parseKeyValuePairs(agentEnvFlag, "--agent-env")
			if err != nil {
				return err
			}

			var models []string
			for _, raw := range modelsFlag {
				if slug := strings.TrimSpace(raw); slug != "" && !slices.Contains(models, slug) {
					models = append(models, slug)
				}
			}

			enabled := true
			entry := config.ProviderInstanceConfig{
				Driver:       domain.DriverACP,
				DisplayName:  cmp.Or(strings.TrimSpace(displayNameFlag), string(id)),
				Enabled:      &enabled,
				Command:      command,
				Args:         slices.Clone(argsFlag),
				Env:          envMap,
				DefaultModel: strings.TrimSpace(defaultModelFlag),
				Models:       models,
				Workdir:      strings.TrimSpace(workdirFlag),
			}
			cfg, err := st.mutateConfig(cmd, func(cfg *config.Config) error {
				if cfg.Providers == nil {
					cfg.Providers = make(map[domain.ProviderInstanceID]config.ProviderInstanceConfig)
				}
				cfg.Providers[id] = entry
				return nil
			})
			if err != nil {
				return err
			}

			configPath := config.ConfigPath(cfg.HomeDir)
			if strings.TrimSpace(cfg.HomeDir) == "" {
				configPath = "remote:" + strings.TrimSpace(st.envName)
			}
			return st.writeResult(cmd, map[string]any{
				"id":         id,
				"configPath": configPath,
				"provider":   entry,
			}, "Saved ACP provider %q (%s) to %s\n", id, entry.Command, configPath)
		},
	}

	cmd.Flags().StringVar(&commandFlag, "command", "", "Executable command for the ACP agent (required)")
	cmd.Flags().StringArrayVar(&argsFlag, "arg", nil, "Command-line argument for the ACP agent (repeatable)")
	cmd.Flags().StringVar(&displayNameFlag, "display-name", "", "Human-friendly display name")
	cmd.Flags().StringVar(&defaultModelFlag, "default-model", "", "Default model ID")
	cmd.Flags().StringArrayVar(&modelsFlag, "model", nil, "Configured model ID for the ACP agent (repeatable)")
	cmd.Flags().StringArrayVar(&agentEnvFlag, "agent-env", nil, "Environment variable for the ACP agent process in KEY=VALUE format (repeatable)")
	cmd.Flags().StringVar(&workdirFlag, "workdir", "", "Optional default working directory")
	_ = cmd.MarkFlagRequired("command")
	return cmd
}

func newProviderRemoveCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:               "remove <id>",
		Aliases:           []string{"rm", "delete"},
		Short:             "Remove a custom provider instance from config.toml",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: st.completeProviderArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			id := domain.ProviderInstanceID(strings.TrimSpace(args[0]))
			if id == "" {
				return fmt.Errorf("provider id must not be empty")
			}
			homeDir, err := st.localHomeDir()
			if err != nil {
				return err
			}
			cfg, err := mutateConfig(cmd, homeDir, func(cfg *config.Config) error {
				if _, ok := cfg.ProviderForEdit(id); !ok {
					return fmt.Errorf("provider %q is not configured", id)
				}
				_, saved := cfg.Providers[id]
				if _, isBuiltIn := config.DefaultConfig(homeDir).Providers[id]; isBuiltIn || !saved {
					return fmt.Errorf("cannot remove built-in provider %q (use `xocode provider disable %s` instead)", id, id)
				}
				delete(cfg.Providers, id)
				reconcileDefaultProvider(cfg)
				return nil
			})
			if err != nil {
				return err
			}
			path := config.ConfigPath(cfg.HomeDir)
			return st.writeResult(cmd, map[string]any{
				"removed":    true,
				"id":         id,
				"configPath": path,
			}, "Removed provider %q from %s\n", id, path)
		},
	}
}

func newProviderSetEnabledCmd(st *rootState, enable bool) *cobra.Command {
	use, short, verb := "disable <id>", "Disable a configured provider in config.toml", "Disabled"
	if enable {
		use, short, verb = "enable <id>", "Enable a configured provider in config.toml", "Enabled"
	}
	return &cobra.Command{
		Use:               use,
		Short:             short,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: st.completeProviderArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			id := domain.ProviderInstanceID(strings.TrimSpace(args[0]))
			if id == "" {
				return fmt.Errorf("provider id must not be empty")
			}
			homeDir, err := st.localHomeDir()
			if err != nil {
				return err
			}
			var updated config.ProviderInstanceConfig
			cfg, err := mutateConfig(cmd, homeDir, func(cfg *config.Config) error {
				p, ok := cfg.ProviderForEdit(id)
				if !ok {
					return fmt.Errorf("provider %q is not configured", id)
				}
				enabled := enable
				p.Enabled = &enabled
				cfg.Providers[id] = p
				reconcileDefaultProvider(cfg)
				updated = p
				return nil
			})
			if err != nil {
				return err
			}
			path := config.ConfigPath(cfg.HomeDir)
			return st.writeResult(cmd, map[string]any{
				"id":         id,
				"enabled":    enable,
				"configPath": path,
				"provider":   updated,
			}, "%s provider %q in %s\n", verb, id, path)
		},
	}
}

func reconcileDefaultProvider(cfg *config.Config) {
	if cfg.Defaults.Provider == "" {
		return
	}
	if prov, ok := cfg.Providers[cfg.Defaults.Provider]; ok && prov.IsEnabled() {
		return
	}
	fallback := config.FallbackEnabledProvider(cfg.Providers)
	cfg.Defaults.Provider = fallback
	if fallback != "" {
		cfg.Defaults.Model = strings.TrimSpace(cfg.Providers[fallback].DefaultModel)
		return
	}
	cfg.Defaults.Model = ""
}

func formatCapabilitiesSummary(c domain.ProviderCapabilities) string {
	var flags []string
	if c.Threads.CanForkThread {
		flags = append(flags, "fork")
	}
	if c.CanRollbackWithConversation() {
		flags = append(flags, "rollback")
	}
	switch {
	case c.Turns.SupportsActiveSteering:
		flags = append(flags, "steer")
	case c.Turns.SteersByRestart():
		flags = append(flags, "steer-by-restart")
	}
	if c.SupportsInteractionMode(domain.InteractionModePlan) {
		flags = append(flags, "plan")
	}
	if c.Subagents.SupportsSubagents {
		flags = append(flags, "subagents")
	}
	return cmp.Or(strings.Join(flags, ","), "basic")
}

func commandPath(raw string) (string, error) {
	command := strings.TrimSpace(raw)
	if provider.IsBareCommand(command) {
		return command, nil
	}
	return filepath.Abs(command)
}
