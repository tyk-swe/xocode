package cli

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/spf13/cobra"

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
					return st.writeJSON(cmd, report)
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
				for _, p := range report.Providers {
					detail := ""
					if p.Version != "" {
						detail = " (" + p.Version + ")"
					} else if p.Error != "" {
						detail = " (" + truncateText(p.Error, 60) + ")"
					}
					fmt.Fprintf(out, "  - %s [%s]: %s%s\n", p.InstanceID, p.Driver, providerProbeStatus(p.Enabled, p.Installed, p.Available), detail)
				}

				fmt.Fprintf(out, "Orphan Refs:       %d\n", len(report.OrphanCheckpointRefs))
				for _, ref := range report.OrphanCheckpointRefs {
					fmt.Fprintf(out, "  - %s (%s)\n", ref.Ref, ref.RepoRoot)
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
				}
				return nil
			})
		},
	}

	cmd.Flags().BoolVar(&fixFlag, "fix", false, "Run SQLite VACUUM and prune stale background queue rows, orphan checkpoint refs, and stale worktrees")
	return cmd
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
