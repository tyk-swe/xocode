package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/rpc"
)

func newTraceCmd(st *rootState) *cobra.Command {
	group := &cobra.Command{
		Use:   "trace",
		Short: "Inspect run and tool latency summaries and export OTLP traces",
	}

	var (
		projectFlag  string
		threadFlag   string
		sinceFlag    time.Duration
		exportFlag   bool
		endpointFlag string
	)
	summaryCmd := &cobra.Command{
		Use:   "summary",
		Short: "Summarize run, provider, tool, and local daemon trace latency metrics",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var since *time.Time
			if sinceFlag > 0 {
				t := time.Now().UTC().Add(-sinceFlag)
				since = &t
			}

			var (
				summary   app.TraceSummary
				exportRes *app.TraceExportResult
			)

			canOffline := strings.TrimSpace(st.envName) == "" &&
				!exportFlag &&
				strings.TrimSpace(endpointFlag) == "" &&
				strings.TrimSpace(projectFlag) == "" &&
				strings.TrimSpace(threadFlag) == ""

			err := fetchTraceSummary(cmd, st, projectFlag, threadFlag, since, exportFlag, endpointFlag, canOffline, &summary, &exportRes)
			if err != nil {
				return err
			}

			if st.asJSON {
				if exportRes != nil {
					return st.writeJSON(cmd, map[string]any{"summary": summary, "export": exportRes})
				}
				return st.writeJSON(cmd, summary)
			}

			out := cmd.OutOrStdout()
			if summary.Offline {
				fmt.Fprintln(out, "Mode:        offline (local daemon stopped; showing rotated trace files)")
			} else {
				fmt.Fprintf(out, "Runs:        %d total (%d completed, %d failed, %d interrupted)\n",
					summary.TotalRuns, summary.CompletedRuns, summary.FailedRuns, summary.InterruptedRuns)
				fmt.Fprintf(out, "Run Latency: avg %.1fms  p50 %.1fms  p95 %.1fms  max %.1fms (n=%d)\n",
					summary.RunLatency.AvgMs, summary.RunLatency.P50Ms, summary.RunLatency.P95Ms, summary.RunLatency.MaxMs, summary.RunLatency.Count)
				fmt.Fprintf(out, "Queue Wait:  avg %.1fms  p50 %.1fms  p95 %.1fms  max %.1fms (n=%d)\n",
					summary.QueueWait.AvgMs, summary.QueueWait.P50Ms, summary.QueueWait.P95Ms, summary.QueueWait.MaxMs, summary.QueueWait.Count)
			}

			if len(summary.ByProvider) > 0 {
				fmt.Fprintln(out, "\nBy Provider:")
				tw := newTabWriter(out)
				fmt.Fprintln(tw, "PROVIDER\tMODEL\tRUNS\tAVG MS\tP95 MS\tIN TOKENS\tOUT TOKENS")
				for _, p := range summary.ByProvider {
					fmt.Fprintf(tw, "%s\t%s\t%d\t%.1f\t%.1f\t%d\t%d\n",
						p.ProviderInstanceID, p.Model, p.Runs.Count, p.Runs.AvgMs, p.Runs.P95Ms, p.InputTokens, p.OutputTokens)
				}
				_ = tw.Flush()
			}
			if len(summary.ByTool) > 0 {
				fmt.Fprintln(out, "\nBy Tool:")
				tw := newTabWriter(out)
				fmt.Fprintln(tw, "TOOL\tCALLS\tOK\tFAILED\tAVG MS\tP95 MS")
				for _, t := range summary.ByTool {
					fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%.1f\t%.1f\n",
						t.Tool, t.Calls.Count, t.Success, t.Failed, t.Calls.AvgMs, t.Calls.P95Ms)
				}
				_ = tw.Flush()
			}
			if lt := summary.LocalTraces; lt != nil && (lt.FilesScanned > 0 || lt.PartialFailure != nil) {
				fmt.Fprintf(out, "\nLocal Traces: %d spans across %d files (%d errors, %d interrupted)\n",
					lt.TotalSpans, lt.FilesScanned, lt.ErrorSpans, lt.InterruptedCount)
				if len(lt.LogLevels) > 0 {
					levels := slices.Sorted(maps.Keys(lt.LogLevels))
					parts := make([]string, 0, len(levels))
					for _, lvl := range levels {
						parts = append(parts, fmt.Sprintf("%s=%d", lvl, lt.LogLevels[lvl]))
					}
					fmt.Fprintf(out, "Log Levels:   %s\n", strings.Join(parts, "  "))
				}
				if len(lt.SlowSpans) > 0 {
					fmt.Fprintln(out, "\nSlowest Spans:")
					tw := newTabWriter(out)
					fmt.Fprintln(tw, "SPAN\tKIND\tDURATION MS\tWAIT MS\tSTATUS")
					for _, sp := range lt.SlowSpans {
						fmt.Fprintf(tw, "%s\t%s\t%.1f\t%.1f\t%s\n",
							sp.Name, cmp.Or(sp.Kind, "-"), sp.DurationMs, sp.WaitMs, sp.Status)
					}
					_ = tw.Flush()
				}
				if len(lt.GroupedFailures) > 0 {
					fmt.Fprintln(out, "\nGrouped Failures:")
					tw := newTabWriter(out)
					fmt.Fprintln(tw, "SPAN\tCOUNT\tCODE\tCAUSE")
					for _, grp := range lt.GroupedFailures {
						fmt.Fprintf(tw, "%s\t%d\t%s\t%s\n",
							grp.Name, grp.Count, valueOrDash(grp.ErrorCode), truncateText(grp.Cause, 100))
					}
					_ = tw.Flush()
				}
				if lt.PartialFailure != nil {
					fmt.Fprintf(out, "\nPartial Failure: %d unreadable files, %d malformed lines\n",
						lt.PartialFailure.UnreadableFiles, lt.PartialFailure.MalformedLines)
					for _, w := range lt.PartialFailure.Warnings {
						fmt.Fprintf(out, "  [%s] %s: %s\n", w.Code, w.File, w.Message)
					}
				}
			}
			if exportRes != nil {
				fmt.Fprintf(out, "\nExported %d spans to %s\n", exportRes.ExportedSpans, exportRes.Endpoint)
			}
			return nil
		},
	}
	summaryCmd.Flags().StringVar(&projectFlag, "project", "", "Filter traces by project ID, path, or title")
	summaryCmd.Flags().StringVar(&threadFlag, "thread", "", "Filter traces by thread ID")
	summaryCmd.Flags().DurationVar(&sinceFlag, "since", 0, "Include runs and spans within this duration (e.g. 24h)")
	summaryCmd.Flags().BoolVar(&exportFlag, "export", false, "Export matching spans to configured OTLP HTTP endpoint")
	summaryCmd.Flags().StringVar(&endpointFlag, "otlp-endpoint", "", "Override OTLP HTTP trace endpoint URL")

	group.AddCommand(summaryCmd)
	return group
}

func fetchTraceSummary(
	cmd *cobra.Command,
	st *rootState,
	projectFlag, threadFlag string,
	since *time.Time,
	exportFlag bool,
	endpointFlag string,
	canOffline bool,
	outSummary *app.TraceSummary,
	outExport **app.TraceExportResult,
) error {
	if canOffline && !st.cfg.hasCustomConnect {
		homeDir, err := st.home()
		if err == nil {
			c, dialErr := client.Dial(cmd.Context(), homeDir)
			if errors.Is(dialErr, client.ErrStopped) {
				*outSummary = app.BuildOfflineTraceSummary(homeDir, since)
				return nil
			}
			if dialErr == nil {
				defer c.Close()
				res, sumErr := c.TraceSummary(cmd.Context(), app.TraceSummaryInput{Since: since})
				if sumErr == nil {
					*outSummary = res
					return nil
				}
			}
		}
	}

	err := st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
		projectID, err := resolveOptionalProjectID(ctx, a, projectFlag)
		if err != nil {
			return err
		}
		query := app.TraceSummaryInput{
			ProjectID: projectID,
			ThreadID:  domain.ThreadID(threadFlag),
			Since:     since,
		}
		summary, err := a.TraceSummary(ctx, query)
		if err != nil {
			return err
		}
		*outSummary = summary
		if exportFlag || endpointFlag != "" {
			res, err := a.ExportTraces(ctx, rpc.ExportTracesInput{Query: query, Endpoint: endpointFlag})
			if err != nil {
				return err
			}
			*outExport = &res
		}
		return nil
	})
	if err != nil && canOffline {
		if homeDir, homeErr := st.effectiveHomeDir(); homeErr == nil {
			*outSummary = app.BuildOfflineTraceSummary(homeDir, since)
			return nil
		}
	}
	return err
}
