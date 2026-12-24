package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/usage"
)

func newUsageCmd(st *rootState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "usage",
		Short: "Inspect live provider rate limits, token usage, cache savings, and estimated costs",
	}

	cmd.AddCommand(
		newUsageLimitsCmd(st),
		newUsageTokensCmd(st),
		newUsageCostCmd(st),
	)
	return cmd
}

func newUsageLimitsCmd(st *rootState) *cobra.Command {
	var providerFlag string

	cmd := &cobra.Command{
		Use:   "limits",
		Short: "Show latest subscription quota utilization and reset times per provider",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				providerID := domain.ProviderInstanceID(strings.TrimSpace(providerFlag))
				snaps, err := a.UsageLimits(ctx, providerID)
				if err != nil {
					return err
				}
				if st.asJSON {
					if snaps == nil {
						snaps = []domain.RateLimitSnapshot{}
					}
					return st.writeJSON(cmd, snaps)
				}
				if len(snaps) == 0 {
					fmt.Fprintln(cmd.OutOrStdout(), "No provider quota snapshots recorded yet.")
					return nil
				}
				tw := newTabWriter(cmd.OutOrStdout())
				fmt.Fprintln(tw, "PROVIDER\tDRIVER\tWINDOW\tUSED\tDURATION\tRESETS AT\tSTATUS\tUPDATED")
				for _, snap := range snaps {
					status := cmp.Or(snap.Status, "ok")
					updated := snap.UpdatedAt.UTC().Format(time.RFC3339)
					if len(snap.Windows) == 0 {
						fmt.Fprintf(tw, "%s\t%s\t-\t-\t-\t-\t%s\t%s\n",
							snap.ProviderInstanceID, snap.Driver, status, updated)
						continue
					}
					for _, w := range snap.Windows {
						fmt.Fprintf(tw, "%s\t%s\t%s\t%.0f%%\t%s\t%s\t%s\t%s\n",
							snap.ProviderInstanceID,
							snap.Driver,
							valueOrDash(w.Name),
							math.Round(w.UsedPercent),
							formatWindowDuration(w.WindowDurationMins),
							formatResetTime(w.ResetsAt),
							status,
							updated,
						)
					}
				}
				return tw.Flush()
			})
		},
	}
	cmd.Flags().StringVar(&providerFlag, "provider", "", "Filter by provider instance ID")
	return cmd
}

func newUsageTokensCmd(st *rootState) *cobra.Command {
	var (
		windowFlag   string
		projectFlag  string
		providerFlag string
	)

	cmd := &cobra.Command{
		Use:   "tokens",
		Short: "Show cross-thread token usage rollups across projects, providers, and models",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			win, _, err := usage.ParseWindow(windowFlag)
			if err != nil {
				return err
			}
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				projectID, err := resolveOptionalProjectID(ctx, a, projectFlag)
				if err != nil {
					return err
				}
				report, err := a.UsageReport(ctx, usage.Query{
					Window:             win,
					ProjectID:          projectID,
					ProviderInstanceID: domain.ProviderInstanceID(strings.TrimSpace(providerFlag)),
				})
				if err != nil {
					return err
				}
				if st.asJSON {
					return st.writeJSON(cmd, report)
				}
				return writeUsageTokensTable(cmd.OutOrStdout(), report)
			})
		},
	}
	cmd.Flags().StringVar(&windowFlag, "window", string(usage.Window7d), "Time window: 24h, 7d, 30d, or 90d")
	cmd.Flags().StringVar(&projectFlag, "project", "", "Filter by project ID or path")
	cmd.Flags().StringVar(&providerFlag, "provider", "", "Filter by provider instance ID")
	return cmd
}

func newUsageCostCmd(st *rootState) *cobra.Command {
	var (
		windowFlag   string
		projectFlag  string
		providerFlag string
	)

	cmd := &cobra.Command{
		Use:   "cost",
		Short: "Show reported costs, API-equivalent cost estimates, and prompt-cache savings",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			win, _, err := usage.ParseWindow(windowFlag)
			if err != nil {
				return err
			}
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				projectID, err := resolveOptionalProjectID(ctx, a, projectFlag)
				if err != nil {
					return err
				}
				report, err := a.UsageReport(ctx, usage.Query{
					Window:             win,
					ProjectID:          projectID,
					ProviderInstanceID: domain.ProviderInstanceID(strings.TrimSpace(providerFlag)),
				})
				if err != nil {
					return err
				}
				if st.asJSON {
					return st.writeJSON(cmd, report)
				}
				return writeUsageCostTable(cmd.OutOrStdout(), report)
			})
		},
	}
	cmd.Flags().StringVar(&windowFlag, "window", string(usage.Window7d), "Time window: 24h, 7d, 30d, or 90d")
	cmd.Flags().StringVar(&projectFlag, "project", "", "Filter by project ID or path")
	cmd.Flags().StringVar(&providerFlag, "provider", "", "Filter by provider instance ID")
	return cmd
}

func writeUsageTokensTable(out io.Writer, report usage.Report) error {
	if report.Totals.Turns == 0 {
		fmt.Fprintf(out, "No token usage recorded in the last %s.\n", report.Window)
		return nil
	}
	fmt.Fprintf(out, "Token usage (%s, %d turns)\n", report.Window, report.Totals.Turns)
	tw := newTabWriter(out)
	fmt.Fprintln(tw, "SCOPE\tTURNS\tINPUT\tCACHED\tOUTPUT\tREASONING\tTOTAL")
	fmt.Fprintf(tw, "Total\t%d\t%s\t%s\t%s\t%s\t%s\n",
		report.Totals.Turns,
		humanize.Comma(report.Totals.InputTokens),
		humanize.Comma(report.Totals.CachedInputTokens),
		humanize.Comma(report.Totals.OutputTokens),
		humanize.Comma(report.Totals.ReasoningOutputTokens),
		humanize.Comma(report.Totals.TotalTokens),
	)
	for _, b := range report.ByProvider {
		fmt.Fprintf(tw, "provider:%s\t%d\t%s\t%s\t%s\t%s\t%s\n",
			b.Key, b.Totals.Turns,
			humanize.Comma(b.Totals.InputTokens),
			humanize.Comma(b.Totals.CachedInputTokens),
			humanize.Comma(b.Totals.OutputTokens),
			humanize.Comma(b.Totals.ReasoningOutputTokens),
			humanize.Comma(b.Totals.TotalTokens),
		)
	}
	for _, b := range report.ByModel {
		fmt.Fprintf(tw, "model:%s\t%d\t%s\t%s\t%s\t%s\t%s\n",
			b.Key, b.Totals.Turns,
			humanize.Comma(b.Totals.InputTokens),
			humanize.Comma(b.Totals.CachedInputTokens),
			humanize.Comma(b.Totals.OutputTokens),
			humanize.Comma(b.Totals.ReasoningOutputTokens),
			humanize.Comma(b.Totals.TotalTokens),
		)
	}
	for _, b := range report.ByProject {
		fmt.Fprintf(tw, "project:%s\t%d\t%s\t%s\t%s\t%s\t%s\n",
			b.Key, b.Totals.Turns,
			humanize.Comma(b.Totals.InputTokens),
			humanize.Comma(b.Totals.CachedInputTokens),
			humanize.Comma(b.Totals.OutputTokens),
			humanize.Comma(b.Totals.ReasoningOutputTokens),
			humanize.Comma(b.Totals.TotalTokens),
		)
	}
	return tw.Flush()
}

func writeUsageCostTable(out io.Writer, report usage.Report) error {
	if report.Totals.Turns == 0 {
		fmt.Fprintf(out, "No usage costs recorded in the last %s.\n", report.Window)
		return nil
	}
	fmt.Fprintf(out, "Usage cost (%s, %d turns)\n", report.Window, report.Totals.Turns)
	tw := newTabWriter(out)
	fmt.Fprintln(tw, "SCOPE\tTURNS\tEFFECTIVE\tREPORTED\tESTIMATED\tCACHE SAVINGS")
	writeCostRow(tw, "Total", report.Totals)
	for _, b := range report.ByProvider {
		writeCostRow(tw, "provider:"+b.Key, b.Totals)
	}
	for _, b := range report.ByModel {
		writeCostRow(tw, "model:"+b.Key, b.Totals)
	}
	for _, b := range report.ByProject {
		writeCostRow(tw, "project:"+b.Key, b.Totals)
	}
	return tw.Flush()
}

func writeCostRow(w io.Writer, label string, t usage.Totals) {
	reported := "-"
	if t.HasReportedCost {
		reported = formatUSD(t.ReportedCostUSD)
	}
	fmt.Fprintf(w, "%s\t%d\t%s\t%s\t%s\t%s\n",
		label,
		t.Turns,
		formatUSD(t.EffectiveCostUSD),
		reported,
		formatUSD(t.EstimatedCostUSD),
		formatUSD(t.CacheSavingsUSD),
	)
}

func formatUSD(v float64) string {
	return fmt.Sprintf("$%.4f", v)
}

func formatWindowDuration(mins *int) string {
	if mins == nil || *mins <= 0 {
		return "-"
	}
	m := *mins
	switch {
	case m%(24*60) == 0:
		return fmt.Sprintf("%dd", m/(24*60))
	case m%60 == 0:
		return fmt.Sprintf("%dh", m/60)
	default:
		return fmt.Sprintf("%dm", m)
	}
}

func formatResetTime(t *time.Time) string {
	if t == nil || t.IsZero() {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}
