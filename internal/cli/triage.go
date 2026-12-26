package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/domain"
)

type TriageLookPath func(file string) (string, error)

type TriageLaunchRequest struct {
	AgentName string
	Command   string
	Args      []string
	Bundle    app.TriageBundle
	Stdin     io.Reader
	Stdout    io.Writer
	Stderr    io.Writer
}

type TriageLauncher func(ctx context.Context, req TriageLaunchRequest) error

type triageAgentPlan struct {
	Name    string
	Command string
	Args    []string
}

type triageJSONResult struct {
	Bundle        app.TriageBundle `json:"bundle"`
	DetectedAgent string           `json:"detectedAgent,omitempty"`
	Launched      bool             `json:"launched"`
}

func defaultTriageLauncher(ctx context.Context, req TriageLaunchRequest) error {
	cmd := exec.CommandContext(ctx, req.Command, req.Args...)
	cmd.Stdin = req.Stdin
	cmd.Stdout = req.Stdout
	cmd.Stderr = req.Stderr
	return cmd.Run()
}

func newTriageCmd(st *rootState) *cobra.Command {
	var (
		agentFlag  string
		bundleOnly bool
	)

	cmd := &cobra.Command{
		Use:   "triage",
		Short: "Collect a redacted diagnostic bundle and launch a guided triage agent session",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			bundle, err := prepareTriageBundle(cmd, st)
			if err != nil {
				return err
			}

			lookPath := st.cfg.triageLookPath
			if lookPath == nil {
				lookPath = exec.LookPath
			}
			launcher := st.cfg.triageLauncher
			if launcher == nil {
				launcher = defaultTriageLauncher
			}

			if st.asJSON {
				plan, _ := resolveTriageAgent(agentFlag, bundle, lookPath)
				return st.writeJSON(cmd, triageJSONResult{
					Bundle:        bundle,
					DetectedAgent: plan.Name,
					Launched:      false,
				})
			}

			out := cmd.OutOrStdout()
			writeTriageBundleSummary(out, bundle)

			if bundleOnly {
				writeTriageManualNextSteps(out, bundle)
				return nil
			}

			plan, found := resolveTriageAgent(agentFlag, bundle, lookPath)
			if !found {
				if trimmed := strings.TrimSpace(agentFlag); trimmed != "" {
					writeTriageManualNextSteps(out, bundle)
					return fmt.Errorf("agent CLI %q not found on PATH", trimmed)
				}
				fmt.Fprintln(out, "\nNo supported agent CLI (claude, codex, or enabled local provider command) was found on PATH.")
				writeTriageManualNextSteps(out, bundle)
				return nil
			}

			fmt.Fprintf(out, "\nLaunching interactive triage session with %s...\n", plan.Name)
			launchArgs := append(append([]string(nil), plan.Args...), bundle.Prompt)
			return launcher(cmd.Context(), TriageLaunchRequest{
				AgentName: plan.Name,
				Command:   plan.Command,
				Args:      launchArgs,
				Bundle:    bundle,
				Stdin:     st.cfg.stdin,
				Stdout:    st.cfg.stdout,
				Stderr:    st.cfg.stderr,
			})
		},
	}

	cmd.Flags().StringVar(&agentFlag, "agent", "", "Agent CLI to launch (claude, codex, or a configured provider ID/command)")
	cmd.Flags().BoolVar(&bundleOnly, "bundle-only", false, "Write the redacted diagnostic bundle and exit without launching an agent")
	return cmd
}

func prepareTriageBundle(cmd *cobra.Command, st *rootState) (app.TriageBundle, error) {
	info := currentBuildInfo()
	input := app.TriageBundleInput{
		BuildInfo: app.TriageBuildInfo{
			Version:   info.Version,
			Commit:    info.Commit,
			BuildDate: info.BuildDate,
			GoVersion: info.GoVersion,
			OS:        info.OS,
			Arch:      info.Arch,
		},
	}

	var bundle app.TriageBundle
	err := st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
		var prepErr error
		bundle, prepErr = a.PrepareTriage(ctx, input)
		return prepErr
	})
	if err == nil {
		return bundle, nil
	}
	if strings.TrimSpace(st.envName) != "" {
		return app.TriageBundle{}, err
	}

	homeDir, homeErr := st.effectiveHomeDir()
	if homeErr != nil {
		return app.TriageBundle{}, err
	}
	return app.BuildOfflineTriageBundle(cmd.Context(), homeDir, input, err)
}

func resolveTriageAgent(agentFlag string, bundle app.TriageBundle, lookPath TriageLookPath) (triageAgentPlan, bool) {
	if trimmed := strings.TrimSpace(agentFlag); trimmed != "" {
		return resolveExplicitTriageAgent(trimmed, bundle, lookPath)
	}

	for _, candidate := range []string{"claude", "codex"} {
		if path, err := lookPath(candidate); err == nil {
			return triageAgentPlan{Name: candidate, Command: path}, true
		}
	}

	for _, p := range bundle.Summary.Config.Providers {
		if !p.Enabled || p.Driver == domain.DriverMock {
			continue
		}
		command := strings.TrimSpace(p.Command)
		if command == "" {
			continue
		}
		if path, err := lookPath(command); err == nil {
			return triageAgentPlan{
				Name:    cmp.Or(string(p.InstanceID), command),
				Command: path,
				Args:    append([]string(nil), p.Args...),
			}, true
		}
	}

	return triageAgentPlan{}, false
}

func resolveExplicitTriageAgent(agent string, bundle app.TriageBundle, lookPath TriageLookPath) (triageAgentPlan, bool) {
	for _, p := range bundle.Summary.Config.Providers {
		if !strings.EqualFold(string(p.InstanceID), agent) {
			continue
		}
		command := strings.TrimSpace(p.Command)
		if command == "" {
			switch p.Driver {
			case domain.DriverClaude:
				command = "claude"
			case domain.DriverCodex:
				command = "codex"
			}
		}
		if command == "" {
			break
		}
		if path, err := lookPath(command); err == nil {
			return triageAgentPlan{
				Name:    string(p.InstanceID),
				Command: path,
				Args:    append([]string(nil), p.Args...),
			}, true
		}
		return triageAgentPlan{}, false
	}

	if path, err := lookPath(agent); err == nil {
		return triageAgentPlan{Name: agent, Command: path}, true
	}
	return triageAgentPlan{}, false
}

func writeTriageBundleSummary(out io.Writer, bundle app.TriageBundle) {
	fmt.Fprintf(out, "Triage Bundle:     %s\n", bundle.Dir)
	fmt.Fprintf(out, "Playbook:          %s\n", bundle.PlaybookPath)
	fmt.Fprintf(out, "Context:           %s\n", bundle.ContextPath)
	fmt.Fprintf(out, "Summary JSON:      %s\n", bundle.SummaryPath)
	fmt.Fprintf(out, "Prompt:            %s\n", bundle.PromptPath)
	if bundle.Summary.Offline {
		fmt.Fprintln(out, "Collection Mode:   offline fallback (local server unavailable)")
	}
}

func writeTriageManualNextSteps(out io.Writer, bundle app.TriageBundle) {
	fmt.Fprintln(out, "\nNext steps:")
	fmt.Fprintf(out, "  1. Review %s and confirm no sensitive data is present.\n", bundle.ContextPath)
	fmt.Fprintf(out, "  2. Run `xocode triage --agent <cli>` if you install claude, codex, or another agent CLI.\n")
	fmt.Fprintf(out, "  3. Or open a GitHub issue at https://github.com/tyk-swe/xocode/issues/new and attach %s.\n", bundle.ContextPath)
}
