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
	Command      string                      `json:"command,omitempty"`
	Capabilities domain.ProviderCapabilities `json:"capabilities"`
}

func newProviderCmd(st *rootState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "provider",
		Short: "Inspect configured providers, check installed CLIs, and add custom ACP agents",
	}

	cmd.AddCommand(
		newProviderListCmd(st),
		newProviderStatusCmd(st),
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
			a, err := st.openApp(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = a.Close(context.Background()) }()

			cfg := a.Config()
			adapters := a.Registry().List()
			entries := make([]providerListEntry, 0, len(adapters))
			for _, ad := range adapters {
				pcfg := cfg.Providers[ad.InstanceID()]
				entries = append(entries, providerListEntry{
					InstanceID:   ad.InstanceID(),
					Driver:       ad.Driver(),
					DisplayName:  ad.DisplayName(),
					DefaultModel: pcfg.DefaultModel,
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
			fmt.Fprintln(tw, "ID\tDRIVER\tNAME\tDEFAULT MODEL\tCAPABILITIES")
			for _, e := range entries {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
					e.InstanceID, e.Driver, e.DisplayName, e.DefaultModel, formatCapabilitiesSummary(e.Capabilities))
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
			a, err := st.openApp(ctx)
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

func newProviderAddACPCmd(st *rootState) *cobra.Command {
	var (
		commandFlag      string
		argsFlag         []string
		displayNameFlag  string
		defaultModelFlag string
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
				Workdir:      strings.TrimSpace(workdirFlag),
			}
			if len(entry.Env) == 0 {
				entry.Env = nil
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
	if c.Turns.SupportsActiveSteering {
		flags = append(flags, "steer")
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
