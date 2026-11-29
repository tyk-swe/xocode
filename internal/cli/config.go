package cli

import (
	"fmt"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

type configShowOutput struct {
	ConfigPath         string                                                      `json:"configPath"`
	HomeDir            string                                                      `json:"homeDir"`
	DBPath             string                                                      `json:"dbPath"`
	Defaults           config.DefaultsConfig                                       `json:"defaults"`
	EffectiveSelection domain.ModelSelection                                       `json:"effectiveSelection"`
	Providers          map[domain.ProviderInstanceID]config.ProviderInstanceConfig `json:"providers"`
}

func newConfigCmd(st *rootState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Inspect effective xocode configuration",
	}
	cmd.AddCommand(newConfigShowCmd(st))
	return cmd
}

func newConfigShowCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "show",
		Short: "Show effective defaults and configured providers",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			homeDir, err := st.effectiveHomeDir()
			if err != nil {
				return err
			}
			cfg, err := config.LoadFromDir(homeDir)
			if err != nil {
				return err
			}

			outPayload := configShowOutput{
				ConfigPath:         config.ConfigPath(cfg.HomeDir),
				HomeDir:            cfg.HomeDir,
				DBPath:             cfg.EffectiveDBPath(),
				Defaults:           cfg.Defaults,
				EffectiveSelection: cfg.DefaultModelSelection(),
				Providers:          cfg.Providers,
			}

			if st.asJSON {
				return st.writeJSON(cmd, outPayload)
			}

			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Config File:        %s\n", outPayload.ConfigPath)
			fmt.Fprintf(out, "Home Dir:           %s\n", outPayload.HomeDir)
			fmt.Fprintf(out, "Database:           %s\n", outPayload.DBPath)
			fmt.Fprintln(out)
			fmt.Fprintln(out, "Defaults:")
			fmt.Fprintf(out, "  Provider:           %s\n", valueOrDash(string(cfg.Defaults.Provider)))
			fmt.Fprintf(out, "  Model:              %s\n", valueOrDash(outPayload.EffectiveSelection.Model))
			fmt.Fprintf(out, "  Effort:             %s\n", valueOrDash(cfg.Defaults.Effort))
			fmt.Fprintf(out, "  Fast Mode:          %t\n", cfg.Defaults.FastMode)
			fmt.Fprintf(out, "  Follow-Up Behavior: %s\n", valueOrDash(cfg.Defaults.FollowUpBehavior))
			fmt.Fprintf(out, "  Runtime Mode:       %s\n", valueOrDash(string(cfg.Defaults.RuntimeMode)))
			fmt.Fprintf(out, "  Interaction Mode:   %s\n", valueOrDash(string(cfg.Defaults.InteractionMode)))
			fmt.Fprintf(out, "  Use Worktree:       %t\n", cfg.Defaults.UseWorktree)
			fmt.Fprintf(out, "  Auto Checkpoint:    %t\n", cfg.Defaults.AutoCheckpointEnabled())

			ids := make([]domain.ProviderInstanceID, 0, len(cfg.Providers))
			for id := range cfg.Providers {
				ids = append(ids, id)
			}
			sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

			fmt.Fprintf(out, "\nProviders (%d):\n", len(ids))
			if len(ids) == 0 {
				fmt.Fprintln(out, "  None configured.")
				return nil
			}

			tw := newTabWriter(out)
			fmt.Fprintln(tw, "ID\tDRIVER\tENABLED\tDEFAULT MODEL\tMODELS\tCOMMAND")
			for _, id := range ids {
				p := cfg.Providers[id]
				modelsSummary := "-"
				if len(p.Models) > 0 {
					modelsSummary = strings.Join(p.Models, ",")
				}
				fmt.Fprintf(tw, "%s\t%s\t%t\t%s\t%s\t%s\n",
					id,
					p.Driver,
					p.IsEnabled(),
					valueOrDash(p.DefaultModel),
					modelsSummary,
					valueOrDash(p.Command),
				)
			}
			return tw.Flush()
		},
	}
}

func valueOrDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}
