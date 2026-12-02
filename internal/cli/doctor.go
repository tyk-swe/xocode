package cli

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app"
)

func newDoctorCmd(st *rootState) *cobra.Command {
	var fixFlag bool

	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Inspect Git availability, configured providers, SQLite DB integrity, state counts, and orphan hidden Git checkpoint refs",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			open := st.openReader
			if fixFlag {
				open = func(ctx context.Context) (*app.App, error) { return st.openApp(ctx) }
			}
			return st.withApp(cmd, open, func(ctx context.Context, a *app.App) error {
				if err := a.Drain(ctx); err != nil {
					return err
				}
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
				fmt.Fprintf(out, "Events / Receipts: %d events, %d receipts\n", report.EventCount, report.ReceiptCount)
				fmt.Fprintf(out, "Workflows:         %d runs, %d pending asks\n", report.WorkflowRunCount, report.PendingWorkflowAsks)

				if len(report.OutboxCounts) == 0 {
					fmt.Fprintln(out, "Outbox Effects:    0")
				} else {
					parts := make([]string, 0, len(report.OutboxCounts))
					for _, k := range slices.Sorted(maps.Keys(report.OutboxCounts)) {
						parts = append(parts, fmt.Sprintf("%s=%d", k, report.OutboxCounts[k]))
					}
					fmt.Fprintf(out, "Outbox Effects:    %s\n", strings.Join(parts, ", "))
				}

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

				if report.Fix.Applied {
					fmt.Fprintf(out, "\nFixes Applied:\n")
					fmt.Fprintf(out, "  VACUUM:                  %v\n", report.Fix.Vacuumed)
					fmt.Fprintf(out, "  Pruned Outbox Rows:      %d\n", report.Fix.PrunedOutboxRows)
					fmt.Fprintf(out, "  Pruned Checkpoint Refs:  %d\n", report.Fix.PrunedCheckpointRefs)
					fmt.Fprintf(out, "  Pruned Worktree Repos:   %d\n", report.Fix.PrunedWorktreeRepos)
				}
				return nil
			})
		},
	}

	cmd.Flags().BoolVar(&fixFlag, "fix", false, "Run SQLite VACUUM and prune stale outbox rows, orphan checkpoint refs, and stale worktrees")
	return cmd
}
