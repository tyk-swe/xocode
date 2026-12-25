package cli

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/client"
)

func newDoctorCmd(st *rootState) *cobra.Command {
	var fixFlag bool

	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Inspect Git availability, configured providers, SQLite DB integrity, state counts, and orphan hidden Git checkpoint refs",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				report, err := a.Doctor(ctx, fixFlag)
				if err != nil {
					return err
				}
				if st.asJSON {
					if err := st.writeJSON(cmd, report); err != nil {
						return err
					}
					return doctorHealthError(report)
				}

				out := cmd.OutOrStdout()
				fmt.Fprintf(out, "Home Dir:          %s\n", report.HomeDir)
				fmt.Fprintf(out, "Config Path:       %s\n", report.ConfigPath)
				fmt.Fprintf(out, "Database:          %s (%d bytes)\n", report.DBPath, report.DBSizeBytes)
				fmt.Fprintf(out, "Integrity Check:   %s\n", report.IntegrityCheck)
				if report.Git.Available {
					fmt.Fprintf(out, "Git:               available (%s, %s)\n", report.Git.Version, report.Git.Path)
				} else {
					fmt.Fprintf(out, "Git:               unavailable (%s)\n", report.Git.Error)
				}
				fmt.Fprintf(out, "Projects:          %d\n", report.ProjectCount)
				fmt.Fprintf(out, "Threads:           %d active, %d archived, %d deleted\n",
					report.ThreadCount, report.ArchivedThreadCount, report.DeletedThreadCount)
				fmt.Fprintf(out, "History Records:   %d events, %d command records\n", report.EventCount, report.ReceiptCount)
				fmt.Fprintf(out, "Workflows:         %d runs, %d pending asks\n", report.WorkflowRunCount, report.PendingWorkflowAsks)
				fmt.Fprintf(out, "Background Queue:  %s\n", formatDoctorQueueHealth(report.OutboxCounts))

				fmt.Fprintf(out, "Providers:         %d\n", len(report.Providers))
				hasAvailableProvider := false
				for _, p := range report.Providers {
					if p.Enabled && p.Available {
						hasAvailableProvider = true
					}
					detail := ""
					if p.Version != "" {
						detail = " (" + p.Version + ")"
					} else if p.Error != "" {
						detail = " (" + strings.ReplaceAll(strings.TrimSpace(p.Error), "\n", " ") + ")"
					}
					fmt.Fprintf(out, "  - %s [%s]: %s%s\n", p.InstanceID, p.Driver, providerProbeStatus(p.Enabled, p.Installed, p.Available), detail)
				}
				if !hasAvailableProvider {
					fmt.Fprintln(out, "  No enabled providers are currently available. Next steps:")
					fmt.Fprintln(out, "    - Install an ACP agent:    xocode provider install <agent-id> (list with `xocode provider registry`)")
					fmt.Fprintln(out, "    - Add a custom ACP agent:  xocode provider add-acp <id> --command <cmd>")
					fmt.Fprintln(out, "    - Or install Claude Code (`claude`) or Codex (`codex`) on your PATH")
				}

				fmt.Fprintf(out, "Orphan Refs:       %d\n", len(report.OrphanCheckpointRefs))
				for _, ref := range report.OrphanCheckpointRefs {
					fmt.Fprintf(out, "  - %s (%s)\n", ref.Ref, ref.RepoRoot)
				}
				fmt.Fprintf(out, "Orphan Attachments: %d\n", len(report.OrphanAttachments))
				for _, id := range report.OrphanAttachments {
					fmt.Fprintf(out, "  - %s\n", id)
				}

				fmt.Fprintf(out, "Host Resources:    %d cores", report.Host.CPUCores)
				if report.Host.CPULoad1m > 0 {
					fmt.Fprintf(out, ", load %.2f", report.Host.CPULoad1m)
				}
				if report.Host.MemoryTotalBytes > 0 {
					fmt.Fprintf(out, ", memory %.1f%% used", report.Host.MemoryUsedPercent)
				}
				if report.Host.DiskTotalBytes > 0 {
					fmt.Fprintf(out, ", disk %.1f%% used", report.Host.DiskUsedPercent)
				}
				fmt.Fprintln(out)
				for _, w := range report.Host.Warnings {
					fmt.Fprintf(out, "  WARNING [%s]: %s\n", w.Resource, w.Message)
				}
				if report.LastPrune != nil {
					fmt.Fprintf(out, "Last Auto Prune:   %s (outbox=%d, toolItems=%d, saved=%d bytes)\n",
						report.LastPrune.RanAt.Format("2006-01-02T15:04:05Z"),
						report.LastPrune.PrunedOutboxRows,
						report.LastPrune.PrunedToolItems,
						report.LastPrune.BytesSaved,
					)
				}

				if report.Fix.Applied {
					fmt.Fprintf(out, "\nFixes Applied:\n")
					fmt.Fprintf(out, "  VACUUM:                  %v\n", report.Fix.Vacuumed)
					fmt.Fprintf(out, "  Pruned Queue Rows:       %d\n", report.Fix.PrunedOutboxRows)
					fmt.Fprintf(out, "  Pruned Checkpoint Refs:  %d\n", report.Fix.PrunedCheckpointRefs)
					fmt.Fprintf(out, "  Pruned Worktree Repos:   %d\n", report.Fix.PrunedWorktreeRepos)
					fmt.Fprintf(out, "  Pruned Attachments:      %d\n", report.Fix.PrunedAttachments)
				}
				return doctorHealthError(report)
			})
		},
	}

	cmd.Flags().BoolVar(&fixFlag, "fix", false, "Run SQLite VACUUM and prune stale background queue rows, orphan checkpoint refs, and stale worktrees")
	return cmd
}

func doctorHealthError(report app.DoctorReport) error {
	if report.Healthy {
		return nil
	}
	var reasons []string
	if !strings.EqualFold(strings.TrimSpace(report.IntegrityCheck), "ok") {
		reasons = append(reasons, fmt.Sprintf("database integrity check %q", report.IntegrityCheck))
	}
	if !report.Git.Available {
		reasons = append(reasons, "git is unavailable")
	}
	if !slices.ContainsFunc(report.Providers, func(p app.DoctorProviderSummary) bool { return p.Enabled && p.Available }) {
		reasons = append(reasons, "no enabled providers are available")
	}
	if len(reasons) == 0 {
		return fmt.Errorf("doctor checks failed")
	}
	return fmt.Errorf("doctor checks failed: %s", strings.Join(reasons, ", "))
}

func formatDoctorQueueHealth(counts map[string]int64) string {
	if len(counts) == 0 {
		return "healthy (idle)"
	}
	parts := make([]string, 0, len(counts))
	for _, k := range slices.Sorted(maps.Keys(counts)) {
		parts = append(parts, fmt.Sprintf("%s=%d", k, counts[k]))
	}
	summary := strings.Join(parts, ", ")
	if counts["failed"] > 0 {
		return fmt.Sprintf("attention needed (%s; run `xocode doctor --fix` to prune stale entries)", summary)
	}
	if counts["pending"] > 0 || counts["running"] > 0 {
		return fmt.Sprintf("active (%s)", summary)
	}
	return fmt.Sprintf("healthy (%s)", summary)
}
