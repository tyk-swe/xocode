package cli

import (
	"context"
	"fmt"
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
		Short: "Summarize run, provider, and tool latency metrics",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				projectID, err := resolveOptionalProjectID(ctx, a, projectFlag)
				if err != nil {
					return err
				}
				var since *time.Time
				if sinceFlag > 0 {
					t := time.Now().UTC().Add(-sinceFlag)
					since = &t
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
				var exportRes *app.TraceExportResult
				if exportFlag || endpointFlag != "" {
					res, err := a.ExportTraces(ctx, rpc.ExportTracesInput{Query: query, Endpoint: endpointFlag})
					if err != nil {
						return err
					}
					exportRes = &res
				}
				if st.asJSON {
					if exportRes != nil {
						return st.writeJSON(cmd, map[string]any{"summary": summary, "export": exportRes})
					}
					return st.writeJSON(cmd, summary)
				}

				out := cmd.OutOrStdout()
				fmt.Fprintf(out, "Runs:        %d total (%d completed, %d failed, %d interrupted)\n",
					summary.TotalRuns, summary.CompletedRuns, summary.FailedRuns, summary.InterruptedRuns)
				fmt.Fprintf(out, "Run Latency: avg %.1fms  p50 %.1fms  p95 %.1fms  max %.1fms (n=%d)\n",
					summary.RunLatency.AvgMs, summary.RunLatency.P50Ms, summary.RunLatency.P95Ms, summary.RunLatency.MaxMs, summary.RunLatency.Count)
				fmt.Fprintf(out, "Queue Wait:  avg %.1fms  p50 %.1fms  p95 %.1fms  max %.1fms (n=%d)\n",
					summary.QueueWait.AvgMs, summary.QueueWait.P50Ms, summary.QueueWait.P95Ms, summary.QueueWait.MaxMs, summary.QueueWait.Count)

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
				if exportRes != nil {
					fmt.Fprintf(out, "\nExported %d spans to %s\n", exportRes.ExportedSpans, exportRes.Endpoint)
				}
				return nil
			})
		},
	}
	summaryCmd.Flags().StringVar(&projectFlag, "project", "", "Filter traces by project ID, path, or title")
	summaryCmd.Flags().StringVar(&threadFlag, "thread", "", "Filter traces by thread ID")
	summaryCmd.Flags().DurationVar(&sinceFlag, "since", 0, "Include runs requested within this duration (e.g. 24h)")
	summaryCmd.Flags().BoolVar(&exportFlag, "export", false, "Export matching spans to configured OTLP HTTP endpoint")
	summaryCmd.Flags().StringVar(&endpointFlag, "otlp-endpoint", "", "Override OTLP HTTP trace endpoint URL")

	group.AddCommand(summaryCmd)
	return group
}
