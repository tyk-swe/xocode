package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type providerListEntry struct {
	InstanceID   domain.ProviderInstanceID   `json:"instanceId"`
	Driver       domain.ProviderDriverKind   `json:"driver"`
	DisplayName  string                      `json:"displayName"`
	DefaultModel string                      `json:"defaultModel,omitempty"`
	ModelCount   int                         `json:"modelCount"`
	Command      string                      `json:"command,omitempty"`
	Capabilities domain.ProviderCapabilities `json:"capabilities"`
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
		Short: "Inspect configured providers, check installed CLIs, and add custom ACP agents",
	}

	cmd.AddCommand(
		newProviderListCmd(st),
		newProviderStatusCmd(st),
		newProviderModelsCmd(st),
		newProviderAddACPCmd(st),
	)
	return cmd
}

func newProviderListCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List configured provider instances, drivers, and capabilities",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			a, err := st.openReader(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = a.Close(context.Background()) }()

			cfg := a.Config()
			probes := a.ProbeProviders(ctx)
			probeByID := make(map[domain.ProviderInstanceID]provider.ProbeResult, len(probes))
			for _, pr := range probes {
				probeByID[pr.InstanceID] = pr
			}

			adapters := a.Registry().List()
			entries := make([]providerListEntry, 0, len(adapters))
			for _, ad := range adapters {
				pcfg := cfg.Providers[ad.InstanceID()]
				probe := probeByID[ad.InstanceID()]
				defaultModel := pcfg.DefaultModel
				if defaultModel == "" {
					defaultModel = probe.DefaultModel
				}
				entries = append(entries, providerListEntry{
					InstanceID:   ad.InstanceID(),
					Driver:       ad.Driver(),
					DisplayName:  ad.DisplayName(),
					DefaultModel: defaultModel,
					ModelCount:   len(probe.Models),
					Command:      pcfg.Command,
					Capabilities: ad.Capabilities(),
				})
			}

			if st.asJSON {
				return st.writeJSON(cmd, entries)
			}
			if len(entries) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No providers configured.")
				return nil
			}

			tw := newTabWriter(cmd.OutOrStdout())
			fmt.Fprintln(tw, "ID\tDRIVER\tNAME\tDEFAULT MODEL\tMODELS\tCAPABILITIES")
			for _, e := range entries {
				def := e.DefaultModel
				if def == "" {
					def = "-"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\n",
					e.InstanceID, e.Driver, e.DisplayName, def, e.ModelCount, formatCapabilitiesSummary(e.Capabilities))
			}
			return tw.Flush()
		},
	}
}

func newProviderStatusCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Run passive health probes to check installed provider CLIs without starting sessions",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			a, err := st.openReader(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = a.Close(context.Background()) }()

			results := a.Registry().ProbeAll(ctx)
			if results == nil {
				results = []provider.ProbeResult{}
			}
			if st.asJSON {
				return st.writeJSON(cmd, results)
			}
			if len(results) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No providers registered.")
				return nil
			}

			tw := newTabWriter(cmd.OutOrStdout())
			fmt.Fprintln(tw, "ID\tDRIVER\tSTATUS\tVERSION\tEXECUTABLE\tDETAIL")
			for _, r := range results {
				status := "missing"
				if r.Available {
					status = "available"
				} else if r.Installed {
					status = "installed (unavailable)"
				}
				detail := r.Detail
				if r.Error != "" {
					detail = r.Error
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
					r.InstanceID, r.Driver, status, r.Version, r.ExecutablePath, truncateText(detail, 60))
			}
			return tw.Flush()
		},
	}
}

func newProviderModelsCmd(st *rootState) *cobra.Command {
	var liveFlag bool

	cmd := &cobra.Command{
		Use:   "models [provider-id]",
		Short: "List discovered or fallback models, context windows, efforts, and speed tiers",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			a, err := st.openReader(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = a.Close(context.Background()) }()

			var entries []providerModelsEntry
			if len(args) == 1 {
				id := domain.ProviderInstanceID(strings.TrimSpace(args[0]))
				if id == "" {
					return fmt.Errorf("provider id must not be empty")
				}
				var res provider.ProbeResult
				source := "fallback"
				if liveFlag {
					res, source, err = a.DiscoverProviderModelsFor(ctx, id)
				} else {
					res, err = a.Registry().Probe(ctx, id)
				}
				if err != nil {
					return err
				}
				entries = append(entries, buildProviderModelsEntry(res, source))
			} else {
				adapters := a.Registry().List()
				entries = make([]providerModelsEntry, 0, len(adapters))
				if liveFlag {
					discovered := a.DiscoverProviderModels(ctx)
					for _, ad := range adapters {
						res, ok := discovered[ad.InstanceID()]
						if !ok {
							res = ad.Probe(ctx)
						}
						source := "fallback"
						if res.Available {
							source = "live"
						}
						entries = append(entries, buildProviderModelsEntry(res, source))
					}
				} else {
					probes := a.ProbeProviders(ctx)
					for _, res := range probes {
						entries = append(entries, buildProviderModelsEntry(res, "fallback"))
					}
				}
			}

			if st.asJSON {
				return st.writeJSON(cmd, entries)
			}
			if len(entries) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No providers registered.")
				return nil
			}

			out := cmd.OutOrStdout()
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
					displayName := m.DisplayName
					if displayName == "" {
						displayName = m.ID
					}
					fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
						modelLabel,
						displayName,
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
		},
	}

	cmd.Flags().BoolVar(&liveFlag, "live", true, "Run live model discovery against enabled provider CLIs")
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
		if opt.ID == "fastMode" && opt.Kind == provider.ModelOptionBoolean {
			return "fast"
		}
		if opt.ID == "serviceTier" || opt.Role == "speed" {
			if opt.Kind == provider.ModelOptionBoolean {
				return "fast"
			}
			var badges []string
			for _, ch := range opt.Choices {
				id := strings.ToLower(strings.TrimSpace(ch.ID))
				switch id {
				case "", "default", "standard":
					continue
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
	if len(flags) == 0 {
		return "-"
	}
	return strings.Join(flags, ",")
}

func newProviderAddACPCmd(st *rootState) *cobra.Command {
	var (
		commandFlag      string
		argsFlag         []string
		displayNameFlag  string
		defaultModelFlag string
		modelsFlag       []string
		envFlag          []string
		workdirFlag      string
	)

	cmd := &cobra.Command{
		Use:   "add-acp <id>",
		Short: "Register a custom strict ACP-compliant CLI agent in config.toml",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := domain.ProviderInstanceID(strings.TrimSpace(args[0]))
			if id == "" {
				return fmt.Errorf("provider id must not be empty")
			}
			if strings.TrimSpace(commandFlag) == "" {
				return fmt.Errorf("--command is required")
			}

			envMap := make(map[string]string)
			for _, kv := range envFlag {
				k, v, ok := strings.Cut(kv, "=")
				if !ok || strings.TrimSpace(k) == "" {
					return fmt.Errorf("invalid --env %q (expected KEY=VALUE)", kv)
				}
				envMap[strings.TrimSpace(k)] = v
			}

			models := make([]string, 0, len(modelsFlag))
			seenModels := make(map[string]struct{}, len(modelsFlag))
			for _, raw := range modelsFlag {
				slug := strings.TrimSpace(raw)
				if slug == "" {
					continue
				}
				if _, exists := seenModels[slug]; exists {
					continue
				}
				seenModels[slug] = struct{}{}
				models = append(models, slug)
			}

			homeDir, err := st.effectiveHomeDir()
			if err != nil {
				return err
			}
			cfg, err := config.LoadFromDir(homeDir)
			if err != nil {
				return err
			}

			displayName := strings.TrimSpace(displayNameFlag)
			if displayName == "" {
				displayName = string(id)
			}
			enabled := true
			entry := config.ProviderInstanceConfig{
				Driver:       domain.DriverACP,
				DisplayName:  displayName,
				Enabled:      &enabled,
				Command:      strings.TrimSpace(commandFlag),
				Args:         append([]string(nil), argsFlag...),
				Env:          envMap,
				DefaultModel: strings.TrimSpace(defaultModelFlag),
				Models:       models,
				Workdir:      strings.TrimSpace(workdirFlag),
			}
			if len(entry.Env) == 0 {
				entry.Env = nil
			}
			if len(entry.Models) == 0 {
				entry.Models = nil
			}
			if cfg.Providers == nil {
				cfg.Providers = make(map[domain.ProviderInstanceID]config.ProviderInstanceConfig)
			}
			cfg.Providers[id] = entry

			if err := config.Save(cfg); err != nil {
				return err
			}

			if st.asJSON {
				return st.writeJSON(cmd, map[string]any{
					"id":         id,
					"configPath": config.ConfigPath(cfg.HomeDir),
					"provider":   entry,
				})
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Saved ACP provider %q (%s) to %s\n", id, entry.Command, config.ConfigPath(cfg.HomeDir))
			return nil
		},
	}

	cmd.Flags().StringVar(&commandFlag, "command", "", "Executable command for the ACP agent (required)")
	cmd.Flags().StringArrayVar(&argsFlag, "arg", nil, "Command-line argument for the ACP agent (repeatable)")
	cmd.Flags().StringVar(&displayNameFlag, "display-name", "", "Human-friendly display name")
	cmd.Flags().StringVar(&defaultModelFlag, "default-model", "", "Default model ID")
	cmd.Flags().StringArrayVar(&modelsFlag, "model", nil, "Configured model ID for the ACP agent (repeatable)")
	cmd.Flags().StringArrayVar(&envFlag, "env", nil, "Environment variable in KEY=VALUE format (repeatable)")
	cmd.Flags().StringVar(&workdirFlag, "workdir", "", "Optional default working directory")
	_ = cmd.MarkFlagRequired("command")
	return cmd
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
	if len(flags) == 0 {
		return "basic"
	}
	return strings.Join(flags, ",")
}
