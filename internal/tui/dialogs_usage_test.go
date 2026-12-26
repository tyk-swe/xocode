package tui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/usage"
)

func TestStatusAndUsageSlashCommandDisplayQuotasAndRollups(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	resetAt := now.Add(2*time.Hour + 15*time.Minute)
	dur := 300

	fb.usageLimits = []domain.RateLimitSnapshot{
		{
			ProviderInstanceID: "claude-default",
			Driver:             domain.DriverClaude,
			Status:             "allowed",
			Windows: []domain.QuotaWindow{
				{Name: "five_hour", UsedPercent: 60, WindowDurationMins: &dur, ResetsAt: &resetAt},
			},
			UpdatedAt: now,
		},
	}
	fb.usageReports = map[usage.Window]usage.Report{
		usage.Window24h: {
			Window: usage.Window24h,
			Totals: usage.Totals{
				Turns:             3,
				InputTokens:       15_000,
				CachedInputTokens: 6_000,
				OutputTokens:      3_000,
				TotalTokens:       18_000,
				EffectiveCostUSD:  0.24,
				CacheSavingsUSD:   0.0162,
				HasReportedCost:   true,
			},
		},
		usage.Window7d: {
			Window: usage.Window7d,
			Totals: usage.Totals{
				Turns:             12,
				InputTokens:       60_000,
				CachedInputTokens: 24_000,
				OutputTokens:      12_000,
				TotalTokens:       72_000,
				EffectiveCostUSD:  0.96,
				CacheSavingsUSD:   0.0648,
				HasReportedCost:   true,
			},
		},
	}

	m := bootModel(t, fb, 140, 40)
	defer m.Close()
	m.now = func() time.Time { return now }

	m = typeText(t, m, "/status")
	m = sendKey(t, m, press(tea.KeyEnter))
	statusView := ansi.Strip(m.View().Content)
	for _, want := range []string{"Status", "Thread", "Provider capabilities"} {
		if !strings.Contains(statusView, want) {
			t.Fatalf("/status missing %q in view:\n%s", want, statusView)
		}
	}
	for _, unwanted := range []string{"Provider quotas", "Last 24h (all)", "Last 7d (all)"} {
		if strings.Contains(statusView, unwanted) {
			t.Fatalf("/status should not duplicate %q rendered by /usage:\n%s", unwanted, statusView)
		}
	}

	m = sendKey(t, m, press(tea.KeyEscape))
	m = typeText(t, m, "/usage")
	m = sendKey(t, m, press(tea.KeyEnter))
	usageView := ansi.Strip(m.View().Content)
	for _, want := range []string{"Usage & Limits", "Provider quotas", "five_hour", "60%", "resets in 2h15m", "Last 24 hours", "Last 7 days", "Cache savings", "18,000 tokens"} {
		if !strings.Contains(usageView, want) {
			t.Fatalf("/usage missing %q in view:\n%s", want, usageView)
		}
	}
}
