package tui

import (
	"cmp"
	"fmt"
	"math"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/dustin/go-humanize"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/usage"
)

type usageState struct {
	loaded    bool
	limits    []domain.RateLimitSnapshot
	report24h *usage.Report
	report7d  *usage.Report
	err       string
}

func newUsageState(limits []domain.RateLimitSnapshot, r24, r7 *usage.Report, err error) usageState {
	st := usageState{
		loaded:    true,
		limits:    limits,
		report24h: r24,
		report7d:  r7,
	}
	if err != nil {
		st.err = formatError(err)
	}
	return st
}

func (m Model) openUsage() (Model, tea.Cmd) {
	m = m.openTextWithDomains("Usage & Limits", dialog.Large, domainUsage|domainThreadProj|domainProviders|domainTheme, usageBody)
	return m, m.loadUsageCmd()
}

func usageBody(m Model, width int) []string {
	sections := []statusSection{
		m.quotaStatus(),
		m.aggregateUsageSection("Last 24 hours", m.usage.report24h),
		m.aggregateUsageSection("Last 7 days", m.usage.report7d),
		m.usageStatus(),
	}
	lines := renderStatusSections(m, width, sections)
	if len(lines) == 0 {
		if m.usage.err != "" {
			return []string{"Usage unavailable: " + m.usage.err}
		}
		if !m.usage.loaded {
			return []string{"Loading usage and provider quotas..."}
		}
		return []string{"No usage or provider quota snapshots recorded yet."}
	}
	return lines
}

func (m Model) quotaStatus() statusSection {
	if m.usage.err != "" && len(m.usage.limits) == 0 {
		return statusSection{title: "Provider quotas", rows: []statusRow{{"Unavailable", m.usage.err}}}
	}
	if len(m.usage.limits) == 0 {
		return statusSection{}
	}
	var rows []statusRow
	for _, snap := range m.usage.limits {
		name := m.providerDisplayName(snap.ProviderInstanceID)
		if len(snap.Windows) == 0 {
			rows = append(rows, statusRow{label: name, value: cmp.Or(snap.Status, "active")})
			continue
		}
		for _, w := range snap.Windows {
			rows = append(rows, statusRow{label: quotaWindowLabel(name, w.Name), value: formatQuotaWindowLine(w, m.now())})
		}
	}
	return statusSection{title: "Provider quotas", rows: rows}
}

func (m Model) aggregateUsageSection(title string, report *usage.Report) statusSection {
	if report == nil || report.Totals.Turns == 0 {
		return statusSection{}
	}
	t := report.Totals
	rows := []statusRow{
		{"Summary", formatAggregateSummary(t)},
		{"Input", humanize.Comma(t.InputTokens)},
		{"Cached input", humanize.Comma(t.CachedInputTokens)},
		{"Output", humanize.Comma(t.OutputTokens)},
	}
	if t.ReasoningOutputTokens > 0 {
		rows = append(rows, statusRow{"Reasoning", humanize.Comma(t.ReasoningOutputTokens)})
	}
	if t.CacheSavingsUSD > 0 {
		rows = append(rows, statusRow{"Cache savings", fmt.Sprintf("$%.4f", t.CacheSavingsUSD)})
	}
	for _, b := range report.ByProvider {
		rows = append(rows, statusRow{
			label: "Provider " + b.Key,
			value: formatAggregateSummary(b.Totals),
		})
	}
	return statusSection{title: title, rows: rows}
}

func formatAggregateSummary(t usage.Totals) string {
	costLabel := fmt.Sprintf("$%.4f", t.EffectiveCostUSD)
	if t.HasEstimatedCost && !t.HasReportedCost {
		costLabel += " est."
	}
	summary := fmt.Sprintf("%s tokens (%d turns) · %s", humanize.Comma(t.TotalTokens), t.Turns, costLabel)
	if t.CacheSavingsUSD > 0 {
		summary += fmt.Sprintf(" · saved $%.4f", t.CacheSavingsUSD)
	}
	return summary
}

func quotaWindowLabel(provider, window string) string {
	if window == "" {
		return provider
	}
	return provider + " (" + window + ")"
}

func formatQuotaWindowLine(w domain.QuotaWindow, now time.Time) string {
	pct := max(0.0, min(100.0, w.UsedPercent))
	bar := renderQuotaBar(pct, 10)
	parts := []string{fmt.Sprintf("%s %.0f%%", bar, math.Round(pct))}
	if w.ResetsAt != nil && !w.ResetsAt.IsZero() {
		if w.ResetsAt.After(now) {
			parts = append(parts, "resets in "+formatResetCountdown(w.ResetsAt.Sub(now)))
		} else {
			parts = append(parts, "resets "+w.ResetsAt.UTC().Format(time.RFC3339))
		}
	}
	return strings.Join(parts, " · ")
}

func renderQuotaBar(percent float64, width int) string {
	if width <= 0 {
		return ""
	}
	filled := int(math.Round(percent / 100.0 * float64(width)))
	filled = max(0, min(width, filled))
	return "[" + strings.Repeat("█", filled) + strings.Repeat("░", width-filled) + "]"
}

func formatResetCountdown(d time.Duration) string {
	if d < time.Minute {
		return "<1m"
	}
	mins := int(d.Round(time.Minute) / time.Minute)
	if mins < 60 {
		return fmt.Sprintf("%dm", mins)
	}
	hours := mins / 60
	remMins := mins % 60
	if hours < 24 {
		if remMins == 0 {
			return fmt.Sprintf("%dh", hours)
		}
		return fmt.Sprintf("%dh%dm", hours, remMins)
	}
	days := hours / 24
	remHours := hours % 24
	if remHours == 0 {
		return fmt.Sprintf("%dd", days)
	}
	return fmt.Sprintf("%dd%dh", days, remHours)
}
