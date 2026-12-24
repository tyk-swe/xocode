package cli_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/usage"
)

func TestUsageCLILimitsTokensAndCost(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	ctx := context.Background()

	st, err := store.Open(ctx, filepath.Join(homeDir, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	now := time.Now().UTC()
	projDir := newCLIRepo(t, "usage-proj")
	projID := domain.ProjectID("proj_cli_usage")
	if err := st.Projects().Upsert(ctx, domain.Project{
		ID:            projID,
		Title:         "usage-proj",
		WorkspaceRoot: projDir,
		CreatedAt:     now,
		UpdatedAt:     now,
	}); err != nil {
		t.Fatalf("Upsert project: %v", err)
	}

	resetAt := now.Add(90 * time.Minute)
	dur := 300
	if err := st.Usage().UpsertProviderQuota(ctx, domain.RateLimitSnapshot{
		ProviderInstanceID: "claude-default",
		Driver:             domain.DriverClaude,
		Status:             "allowed",
		Windows: []domain.QuotaWindow{
			{Name: "five_hour", UsedPercent: 48, WindowDurationMins: &dur, ResetsAt: &resetAt},
		},
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("UpsertProviderQuota: %v", err)
	}

	reported := 0.15
	if err := st.Usage().UpsertUsageRecord(ctx, domain.UsageRecord{
		ID:                 "rec_cli_1",
		ProviderInstanceID: "claude-default",
		Driver:             domain.DriverClaude,
		Model:              "claude-sonnet-4-5",
		ProjectID:          projID,
		ThreadID:           "thr_cli_1",
		InputTokens:        10_000,
		CachedInputTokens:  4_000,
		OutputTokens:       2_000,
		TotalTokens:        12_000,
		ReportedCostUSD:    &reported,
		RecordedAt:         now.Add(-2 * time.Hour),
	}); err != nil {
		t.Fatalf("UpsertUsageRecord 1: %v", err)
	}
	if err := st.Usage().UpsertUsageRecord(ctx, domain.UsageRecord{
		ID:                    "rec_cli_2",
		ProviderInstanceID:    "codex-default",
		Driver:                domain.DriverCodex,
		Model:                 "gpt-5.3-codex",
		ProjectID:             projID,
		ThreadID:              "thr_cli_2",
		InputTokens:           20_000,
		CachedInputTokens:     8_000,
		OutputTokens:          3_000,
		ReasoningOutputTokens: 1_000,
		TotalTokens:           23_000,
		RecordedAt:            now.Add(-10 * 24 * time.Hour),
	}); err != nil {
		t.Fatalf("UpsertUsageRecord 2: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}

	limitsOut := mustRunCLI(t, homeDir, nil, "usage", "limits")
	if !strings.Contains(limitsOut, "claude-default") || !strings.Contains(limitsOut, "48%") || !strings.Contains(limitsOut, "five_hour") {
		t.Fatalf("unexpected usage limits output:\n%s", limitsOut)
	}

	limitsJSON := mustRunCLI(t, homeDir, nil, "usage", "limits", "--json")
	var snaps []domain.RateLimitSnapshot
	if err := json.Unmarshal([]byte(limitsJSON), &snaps); err != nil {
		t.Fatalf("unmarshal limits json: %v\n%s", err, limitsJSON)
	}
	if len(snaps) != 1 || snaps[0].ProviderInstanceID != "claude-default" {
		t.Fatalf("unexpected limits json: %+v", snaps)
	}

	tokens7d := mustRunCLI(t, homeDir, nil, "usage", "tokens", "--window", "7d", "--json")
	var rep7d usage.Report
	if err := json.Unmarshal([]byte(tokens7d), &rep7d); err != nil {
		t.Fatalf("unmarshal tokens 7d json: %v\n%s", err, tokens7d)
	}
	if rep7d.Totals.Turns != 1 || rep7d.Totals.TotalTokens != 12_000 {
		t.Fatalf("expected only 7d record in 7d window, got %+v", rep7d.Totals)
	}

	cost30d := mustRunCLI(t, homeDir, nil, "usage", "cost", "--window", "30d", "--project", projDir, "--json")
	var rep30d usage.Report
	if err := json.Unmarshal([]byte(cost30d), &rep30d); err != nil {
		t.Fatalf("unmarshal cost 30d json: %v\n%s", err, cost30d)
	}
	if rep30d.Totals.Turns != 2 || rep30d.Totals.TotalTokens != 35_000 {
		t.Fatalf("expected both records in 30d window, got %+v", rep30d.Totals)
	}
	if rep30d.Totals.CacheSavingsUSD <= 0 || rep30d.Totals.EffectiveCostUSD <= reported {
		t.Fatalf("expected positive cache savings and fallback cost estimate, got %+v", rep30d.Totals)
	}

	costTable := mustRunCLI(t, homeDir, nil, "usage", "cost", "--window", "30d")
	if !strings.Contains(costTable, "CACHE SAVINGS") || !strings.Contains(costTable, "provider:claude-default") || !strings.Contains(costTable, "provider:codex-default") {
		t.Fatalf("unexpected usage cost table:\n%s", costTable)
	}
}
