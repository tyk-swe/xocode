package cli

import (
	"context"
	"fmt"
	"sort"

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
			ctx := cmd.Context()
			a, err := st.openDoctor(ctx, fixFlag)
			if err != nil {
				return err
			}
			defer func() { _ = a.Close(context.Background()) }()

			if err := st.drain(ctx, a); err != nil {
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

			if len(report.OutboxCounts) > 0 {
				keys := make([]string, 0, len(report.OutboxCounts))
				for k := range report.OutboxCounts {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				fmt.Fprint(out, "Outbox Effects:    ")
				for i, k := range keys {
					if i > 0 {
						fmt.Fprint(out, ", ")
					}
					fmt.Fprintf(out, "%s=%d", k, report.OutboxCounts[k])
				}
				fmt.Fprintln(out)
			} else {
				fmt.Fprintln(out, "Outbox Effects:    0")
			}

			fmt.Fprintf(out, "Providers:         %d\n", len(report.Providers))
			for _, p := range report.Providers {
				status := "missing"
				switch {
				case !p.Enabled:
					status = "disabled"
				case p.Available:
					status = "available"
				case p.Installed:
					status = "installed (unavailable)"
				}
				detail := ""
				if p.Version != "" {
					detail = " (" + p.Version + ")"
				} else if p.Error != "" {
					detail = " (" + truncateText(p.Error, 60) + ")"
				}
				fmt.Fprintf(out, "  - %s [%s]: %s%s\n", p.InstanceID, p.Driver, status, detail)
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
		},
	}

	cmd.Flags().BoolVar(&fixFlag, "fix", false, "Run SQLite VACUUM and prune stale outbox rows, orphan checkpoint refs, and stale worktrees")
	return cmd
}

func (s *rootState) openDoctor(ctx context.Context, fix bool) (*app.App, error) {
	if fix {
		return s.openApp(ctx)
	}
	return s.openReader(ctx)
}
