package usage

import (
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

func TestEstimateCostInvariants(t *testing.T) {
	t.Parallel()

	base := domain.UsageRecord{
		ID:                 "rec_1",
		ProviderInstanceID: "claude-default",
		Driver:             domain.DriverClaude,
		Model:              "claude-sonnet-4-5",
		InputTokens:        10_000,
		CachedInputTokens:  4_000,
		OutputTokens:       2_000,
		TotalTokens:        12_000,
	}
	estBase := EstimateCost(base)
	if !estBase.IsEstimated {
		t.Fatalf("expected IsEstimated=true when ReportedCostUSD is nil")
	}
	if estBase.EstimatedCostUSD <= 0 || estBase.EffectiveCostUSD != estBase.EstimatedCostUSD {
		t.Fatalf("expected positive estimated cost equal to effective cost, got %+v", estBase)
	}
	if estBase.CacheSavingsUSD <= 0 {
		t.Fatalf("expected positive cache savings when cached tokens > 0, got %+v", estBase)
	}

	moreTokens := base
	moreTokens.InputTokens = 20_000
	moreTokens.OutputTokens = 4_000
	estMore := EstimateCost(moreTokens)
	if estMore.EstimatedCostUSD <= estBase.EstimatedCostUSD {
		t.Fatalf("expected cost to scale monotonically with tokens: base=%f more=%f", estBase.EstimatedCostUSD, estMore.EstimatedCostUSD)
	}

	moreCached := base
	moreCached.CachedInputTokens = 8_000
	estMoreCached := EstimateCost(moreCached)
	if estMoreCached.CacheSavingsUSD <= estBase.CacheSavingsUSD {
		t.Fatalf("expected cache savings to increase with cached tokens: base=%f more=%f", estBase.CacheSavingsUSD, estMoreCached.CacheSavingsUSD)
	}
	if estMoreCached.EstimatedCostUSD >= estBase.EstimatedCostUSD {
		t.Fatalf("expected higher cache hit ratio to reduce estimated cost: base=%f moreCached=%f", estBase.EstimatedCostUSD, estMoreCached.EstimatedCostUSD)
	}

	noCache := base
	noCache.CachedInputTokens = 0
	estNoCache := EstimateCost(noCache)
	if estNoCache.CacheSavingsUSD != 0 {
		t.Fatalf("expected zero cache savings with zero cached tokens, got %f", estNoCache.CacheSavingsUSD)
	}

	reported := 0.1234
	withReported := base
	withReported.ReportedCostUSD = &reported
	estReported := EstimateCost(withReported)
	if estReported.IsEstimated {
		t.Fatalf("expected IsEstimated=false when ReportedCostUSD is set")
	}
	if estReported.EffectiveCostUSD != reported {
		t.Fatalf("EffectiveCostUSD = %f, want %f", estReported.EffectiveCostUSD, reported)
	}
	if estReported.CacheSavingsUSD < 0 {
		t.Fatalf("expected non-negative cache savings, got %f", estReported.CacheSavingsUSD)
	}
}

func TestParseWindowAndAggregate(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{"", "24h", "7d", "30d", "90d"} {
		w, d, err := ParseWindow(raw)
		if err != nil || w == "" || d <= 0 {
			t.Fatalf("ParseWindow(%q) = (%q, %v, %v)", raw, w, d, err)
		}
	}
	if _, _, err := ParseWindow("14d"); err == nil {
		t.Fatal("expected error for unsupported window")
	}

	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	reported := 0.25
	records := []domain.UsageRecord{
		{
			ID:                 "r1",
			ProviderInstanceID: "claude-default",
			Driver:             domain.DriverClaude,
			Model:              "claude-sonnet-4-5",
			ProjectID:          "proj_a",
			InputTokens:        5_000,
			CachedInputTokens:  2_000,
			OutputTokens:       1_000,
			TotalTokens:        6_000,
			ReportedCostUSD:    &reported,
			RecordedAt:         now.Add(-2 * time.Hour),
		},
		{
			ID:                    "r2",
			ProviderInstanceID:    "codex-default",
			Driver:                domain.DriverCodex,
			Model:                 "gpt-5.3-codex",
			ProjectID:             "proj_b",
			InputTokens:           8_000,
			CachedInputTokens:     3_000,
			OutputTokens:          2_000,
			ReasoningOutputTokens: 500,
			TotalTokens:           10_000,
			RecordedAt:            now.Add(-1 * time.Hour),
		},
	}

	report := Aggregate(records, Window7d, now.Add(-7*24*time.Hour), now)
	if report.Totals.Turns != 2 {
		t.Fatalf("Turns = %d, want 2", report.Totals.Turns)
	}
	if report.Totals.InputTokens != 13_000 || report.Totals.CachedInputTokens != 5_000 || report.Totals.OutputTokens != 3_000 || report.Totals.ReasoningOutputTokens != 500 || report.Totals.TotalTokens != 16_000 {
		t.Fatalf("unexpected token totals: %+v", report.Totals)
	}
	if !report.Totals.HasReportedCost || !report.Totals.HasEstimatedCost {
		t.Fatalf("expected both reported and estimated flags set: %+v", report.Totals)
	}
	if report.Totals.EffectiveCostUSD <= reported {
		t.Fatalf("expected effective cost > reported cost due to codex fallback estimate: %+v", report.Totals)
	}
	if report.Totals.CacheSavingsUSD <= 0 {
		t.Fatalf("expected positive total cache savings: %+v", report.Totals)
	}
	if len(report.ByProvider) != 2 || len(report.ByModel) != 2 || len(report.ByProject) != 2 {
		t.Fatalf("expected 2 entries in each breakdown: prov=%d model=%d proj=%d", len(report.ByProvider), len(report.ByModel), len(report.ByProject))
	}
}
