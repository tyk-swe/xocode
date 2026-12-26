package cli

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/config"
)

type policyValidateOutput struct {
	Valid  bool                      `json:"valid"`
	Policy config.ManagedPolicyState `json:"policy"`
}

func newPolicyCmd(st *rootState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "policy",
		Short: "Inspect and validate machine-wide managed policy",
	}
	cmd.AddCommand(
		newPolicyStatusCmd(st),
		newPolicyValidateCmd(st),
	)
	return cmd
}

func newPolicyStatusCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show active machine-wide managed policy status and locked settings",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			homeDir, err := st.localHomeDir()
			if err != nil {
				return err
			}
			cfg, err := effectiveConfig(cmd.Context(), homeDir)
			if err != nil {
				return err
			}
			policy := cfg.ManagedPolicy
			if policy.Source == "" {
				policy.Source = config.ManagedPolicyPath()
			}
			if st.asJSON {
				return st.writeJSON(cmd, policy)
			}
			out := cmd.OutOrStdout()
			status := "inactive"
			if policy.Active {
				status = "active"
			}
			fmt.Fprintf(out, "Managed Policy: %s\n", status)
			fmt.Fprintf(out, "Source:         %s\n", policy.Source)
			if !policy.Active {
				fmt.Fprintln(out, "No machine-wide managed policy file is active.")
				return nil
			}
			writePolicyLimits(cmd, policy)
			return nil
		},
	}
}

func newPolicyValidateCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "validate <path>",
		Short: "Validate a managed-policy.toml file before deployment",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			policy, err := config.ValidateManagedPolicyFile(args[0])
			if err != nil {
				return err
			}
			if st.asJSON {
				return st.writeJSON(cmd, policyValidateOutput{
					Valid:  true,
					Policy: policy,
				})
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Valid managed policy: %s\n", policy.Source)
			writePolicyLimits(cmd, policy)
			return nil
		},
	}
}

func writePolicyLimits(cmd *cobra.Command, policy config.ManagedPolicyState) {
	out := cmd.OutOrStdout()
	if policy.MaxRuntimeMode != "" {
		fmt.Fprintf(out, "Max Runtime Mode: %s\n", policy.MaxRuntimeMode)
	}
	if len(policy.AllowedDrivers) > 0 {
		drivers := make([]string, len(policy.AllowedDrivers))
		for i, d := range policy.AllowedDrivers {
			drivers[i] = string(d)
		}
		fmt.Fprintf(out, "Allowed Drivers:  %s\n", strings.Join(drivers, ", "))
	}
	if policy.AllowRemote != nil {
		fmt.Fprintf(out, "Remote Server:    %s\n", allowDenyLabel(*policy.AllowRemote))
	}
	if policy.AllowPairing != nil {
		fmt.Fprintf(out, "Remote Pairing:   %s\n", allowDenyLabel(*policy.AllowPairing))
	}
	if policy.AllowExternalMCP != nil {
		fmt.Fprintf(out, "External MCP:     %s\n", allowDenyLabel(*policy.AllowExternalMCP))
	}
	if len(policy.Providers) > 0 {
		fmt.Fprintf(out, "\nProvider Locks (%d):\n", len(policy.Providers))
		tw := newTabWriter(out)
		fmt.Fprintln(tw, "PROVIDER\tDRIVER\tENABLED\tCOMMAND\tARGS\tLOCKED ENV")
		for _, id := range slices.Sorted(maps.Keys(policy.Providers)) {
			p := policy.Providers[id]
			enabled := "-"
			if p.Enabled != nil {
				enabled = fmt.Sprintf("%t", *p.Enabled)
			}
			command := "-"
			if p.Command != nil {
				command = *p.Command
			}
			argsStr := "-"
			if p.Args != nil {
				if len(*p.Args) == 0 {
					argsStr = "[]"
				} else {
					argsStr = strings.Join(*p.Args, " ")
				}
			}
			envKeys := cmp.Or(strings.Join(p.LockedEnvKeys, ","), "-")
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
				id, valueOrDash(string(p.Driver)), enabled, command, argsStr, envKeys)
		}
		_ = tw.Flush()
	}
	if len(policy.LockedFields) > 0 {
		fmt.Fprintf(out, "\nLocked Fields (%d):\n", len(policy.LockedFields))
		for _, field := range policy.LockedFields {
			fmt.Fprintf(out, "  - %s\n", field)
		}
	}
}

func allowDenyLabel(allowed bool) string {
	if allowed {
		return "allowed"
	}
	return "disallowed"
}
