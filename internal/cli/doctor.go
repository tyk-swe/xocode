package cli

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/proc"
	"github.com/tyk-swe/xocode/internal/service"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/usererr"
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
				if report.AutoVacuum != "" {
					fmt.Fprintf(out, "SQLite Storage:    auto_vacuum=%s, freelist=%d bytes, wal=%d bytes\n",
						report.AutoVacuum, report.FreelistBytes, report.WALSizeBytes)
				}
				if report.OfflineCompactionNeeded {
					fmt.Fprintln(out, "  Offline compaction needed to enable incremental auto_vacuum: stop the server and run `xocode doctor compact`")
				}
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

				fmt.Fprintf(out, "Unused Checkpoints: %d\n", len(report.OrphanCheckpointRefs))
				for _, ref := range report.OrphanCheckpointRefs {
					fmt.Fprintf(out, "  - %s (%s)\n", ref.Ref, ref.RepoRoot)
				}
				fmt.Fprintf(out, "Unused Attachments: %d\n", len(report.OrphanAttachments))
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
				writeDoctorProcesses(out, report.Processes)
				if report.LastPrune != nil {
					pruneSummary := usererr.FormatDoctorLastPrune(
						report.LastPrune.RanAt,
						report.LastPrune.PrunedOutboxRows,
						report.LastPrune.PrunedToolItems,
						report.LastPrune.BytesSaved,
					)
					if report.LastPrune.PagesReclaimed > 0 {
						pruneSummary += fmt.Sprintf(", %d pages reclaimed", report.LastPrune.PagesReclaimed)
					}
					if report.LastPrune.DeferredByWAL {
						pruneSummary += " (vacuum paused at WAL limit)"
					}
					fmt.Fprintf(out, "Last Cleanup:      %s\n", pruneSummary)
				}

				if report.Fix.Applied {
					fmt.Fprintf(out, "\nMaintenance Applied:\n")
					fmt.Fprintf(out, "  Database Compacted:      %v\n", report.Fix.Vacuumed)
					if report.Fix.PagesReclaimed > 0 {
						fmt.Fprintf(out, "  Pages Reclaimed:         %d\n", report.Fix.PagesReclaimed)
					}
					if report.Fix.DeferredByWAL {
						fmt.Fprintln(out, "  Incremental Vacuum:      paused (WAL size limit reached)")
					}
					if report.Fix.OfflineCompactionNeeded {
						fmt.Fprintln(out, "  Offline Compaction:      needed (stop the server and run `xocode doctor compact`)")
					}
					fmt.Fprintf(out, "  Cleaned Queue Items:     %d\n", report.Fix.PrunedOutboxRows)
					fmt.Fprintf(out, "  Cleaned Checkpoints:     %d\n", report.Fix.PrunedCheckpointRefs)
					fmt.Fprintf(out, "  Cleaned Worktrees:       %d\n", report.Fix.PrunedWorktreeRepos)
					fmt.Fprintf(out, "  Cleaned Attachments:     %d\n", report.Fix.PrunedAttachments)
				}
				return doctorHealthError(report)
			})
		},
	}

	cmd.Flags().BoolVar(&fixFlag, "fix", false, "Run bounded incremental vacuum and clean up stale queue items, unused checkpoints, and stale worktrees")
	cmd.AddCommand(newDoctorCompactCmd(st))
	cmd.AddCommand(newDoctorSignalCmd(st))
	return cmd
}

func newDoctorCompactCmd(st *rootState) *cobra.Command {
	var tempDir string

	cmd := &cobra.Command{
		Use:   "compact",
		Short: "Run guarded offline SQLite compaction with exclusive-lock and free-space checks",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(st.envName) != "" {
				return fmt.Errorf("offline compaction only runs on a local database; omit --env")
			}
			homeDir, err := st.effectiveHomeDir()
			if err != nil {
				return err
			}
			cfg, err := config.LoadFromDir(homeDir)
			if err != nil {
				return err
			}
			res, err := app.CompactDatabaseOffline(cmd.Context(), cfg.EffectiveDBPath(), store.CompactOptions{
				TempDir: tempDir,
			})
			if err != nil {
				return err
			}
			if st.asJSON {
				return st.writeJSON(cmd, res)
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Database:          %s\n", res.DBPath)
			fmt.Fprintf(out, "Auto Vacuum:       %s -> %s\n", res.AutoVacuumBefore, res.AutoVacuumAfter)
			fmt.Fprintf(out, "Database Size:     %d bytes -> %d bytes\n", res.DBSizeBeforeBytes, res.DBSizeAfterBytes)
			fmt.Fprintf(out, "Freelist Size:     %d bytes -> %d bytes\n", res.FreelistBeforeBytes, res.FreelistAfterBytes)
			fmt.Fprintf(out, "WAL Size:          %d bytes -> %d bytes\n", res.WALSizeBeforeBytes, res.WALSizeAfterBytes)
			fmt.Fprintf(out, "Pages Reclaimed:   %d\n", res.PagesReclaimed)
			fmt.Fprintf(out, "Bytes Saved:       %d\n", res.BytesSaved)
			return nil
		},
	}

	cmd.Flags().StringVar(&tempDir, "temp-dir", "", "Override the SQLite temp directory used for free-space verification")
	return cmd
}

func newDoctorSignalCmd(st *rootState) *cobra.Command {
	var pid int
	var startTimeMs int64
	var signalName string

	cmd := &cobra.Command{
		Use:   "signal",
		Short: "Send a guarded SIGTERM or SIGKILL to a verified xocode descendant process",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			sigKind, err := proc.ParseSignalKind(signalName)
			if err != nil {
				return err
			}
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				res, err := a.SignalProcess(ctx, service.SignalProcessInput{
					PID:         pid,
					StartTimeMs: startTimeMs,
					Signal:      sigKind,
				})
				if err != nil {
					return err
				}
				if st.asJSON {
					return st.writeJSON(cmd, res)
				}
				out := cmd.OutOrStdout()
				fmt.Fprintf(out, "Sent %s to pid %d (remaining child processes: %d)\n", res.Signal, res.PID, len(res.Snapshot.Processes))
				return nil
			})
		},
	}

	cmd.Flags().IntVar(&pid, "pid", 0, "PID of the descendant process to signal")
	cmd.Flags().Int64Var(&startTimeMs, "start-time-ms", 0, "Observed startTimeMs from `xocode doctor` to guard against PID reuse")
	cmd.Flags().StringVar(&signalName, "signal", string(proc.SignalTerm), "Signal to send (SIGTERM or SIGKILL)")
	_ = cmd.MarkFlagRequired("pid")
	_ = cmd.MarkFlagRequired("start-time-ms")
	return cmd
}

func writeDoctorProcesses(out io.Writer, diag service.ProcessDiagnostics) {
	switch {
	case !diag.Supported:
		fmt.Fprintln(out, "Child Processes:   unsupported on this platform")
		return
	case diag.Error != "":
		fmt.Fprintf(out, "Child Processes:   unavailable (%s)\n", diag.Error)
		return
	case len(diag.Processes) == 0:
		fmt.Fprintf(out, "Child Processes:   0 active (root pid %d)\n", diag.RootPID)
		return
	}
	fmt.Fprintf(out, "Child Processes:   %d active (root pid %d)\n", len(diag.Processes), diag.RootPID)
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "  PID\tPPID\tDEPTH\tCATEGORY\tCPU%\tRSS\tELAPSED\tSTARTED\tSTART_MS\tCOMMAND")
	for _, p := range diag.Processes {
		fmt.Fprintf(tw, "  %d\t%d\t%d\t%s\t%.1f%%\t%s\t%s\t%s\t%d\t%s\n",
			p.PID,
			p.ParentPID,
			p.Depth,
			p.Category,
			p.CPUPercent,
			humanize.Bytes(p.RSSBytes),
			usererr.FormatDoctorProcessElapsed(p.ElapsedMs),
			usererr.FormatDoctorProcessStart(p.StartTimeMs),
			p.StartTimeMs,
			p.Command,
		)
	}
	_ = tw.Flush()
	fmt.Fprintln(out, "  Stop a child process: xocode doctor signal --pid <PID> --start-time-ms <START_MS> [--signal SIGTERM|SIGKILL]")
}

func doctorHealthError(report app.DoctorReport) error {
	if report.Healthy {
		return nil
	}
	reasons := report.HealthIssues
	if len(reasons) == 0 {
		hasAvailableProvider := slices.ContainsFunc(report.Providers, func(p app.DoctorProviderSummary) bool { return p.Enabled && p.Available })
		reasons = usererr.DoctorHealthIssues(report.IntegrityCheck, report.Git.Available, hasAvailableProvider)
	}
	if len(reasons) == 0 {
		return fmt.Errorf("doctor checks failed")
	}
	return fmt.Errorf("doctor checks failed: %s", strings.Join(reasons, ", "))
}

func formatDoctorQueueHealth(counts map[string]int64) string {
	return usererr.FormatDoctorQueueHealth(usererr.CLI, counts)
}
