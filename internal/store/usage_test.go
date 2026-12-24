package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

func TestUsageLedgerPersistsAcrossThreadDeletionAndPrunesOldRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	threadID := domain.ThreadID("thr_usage_1")
	projID := domain.ProjectID("proj_usage_1")
	turnID := domain.ProviderTurnID("pturn_1")

	if err := st.Projects().Upsert(ctx, domain.Project{
		ID:            projID,
		Title:         "Usage Project",
		WorkspaceRoot: t.TempDir(),
		CreatedAt:     now,
		UpdatedAt:     now,
	}); err != nil {
		t.Fatalf("Upsert project: %v", err)
	}
	if err := st.Projections().Upsert(ctx, domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                 threadID,
			ProjectID:          projID,
			Title:              "Temp thread",
			ProviderInstanceID: "claude-default",
			CreatedAt:          now,
			UpdatedAt:          now,
		},
		UpdatedAt: now,
	}, 1); err != nil {
		t.Fatalf("Upsert projection: %v", err)
	}

	cost := 0.042
	rec := domain.UsageRecord{
		ID:                    "turn_" + string(turnID),
		ProviderInstanceID:    "claude-default",
		Driver:                domain.DriverClaude,
		Model:                 "claude-sonnet-4-5",
		ProjectID:             projID,
		ThreadID:              threadID,
		ProviderTurnID:        &turnID,
		InputTokens:           4000,
		CachedInputTokens:     1500,
		OutputTokens:          800,
		ReasoningOutputTokens: 200,
		TotalTokens:           4800,
		ReportedCostUSD:       &cost,
		RecordedAt:            now.Add(-2 * time.Hour),
	}
	if err := st.Usage().UpsertUsageRecord(ctx, rec); err != nil {
		t.Fatalf("UpsertUsageRecord: %v", err)
	}

	// Simulate an updated token snapshot for the same turn.
	recUpdated := rec
	recUpdated.InputTokens = 5000
	recUpdated.TotalTokens = 5800
	recUpdated.ReportedCostUSD = nil
	if err := st.Usage().UpsertUsageRecord(ctx, recUpdated); err != nil {
		t.Fatalf("UpsertUsageRecord update: %v", err)
	}

	// Add an old record outside 92-day retention.
	if err := st.Usage().UpsertUsageRecord(ctx, domain.UsageRecord{
		ID:                 "old_turn",
		ProviderInstanceID: "codex-default",
		Driver:             domain.DriverCodex,
		Model:              "gpt-5.3-codex",
		ProjectID:          projID,
		ThreadID:           threadID,
		InputTokens:        1000,
		OutputTokens:       500,
		TotalTokens:        1500,
		RecordedAt:         now.Add(-95 * 24 * time.Hour),
	}); err != nil {
		t.Fatalf("UpsertUsageRecord old: %v", err)
	}

	// Mark thread archived and deleted; usage_ledger must retain its rows.
	deletedAt := now
	if err := st.Projections().Upsert(ctx, domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                 threadID,
			ProjectID:          projID,
			Title:              "Temp thread",
			ProviderInstanceID: "claude-default",
			CreatedAt:          now,
			UpdatedAt:          now,
			ArchivedAt:         &deletedAt,
			DeletedAt:          &deletedAt,
		},
		UpdatedAt: now,
	}, 2); err != nil {
		t.Fatalf("Upsert deleted projection: %v", err)
	}

	recent, err := st.Usage().ListUsageRecords(ctx, UsageFilter{
		Since:     now.Add(-7 * 24 * time.Hour),
		ProjectID: projID,
	})
	if err != nil {
		t.Fatalf("ListUsageRecords: %v", err)
	}
	if len(recent) != 1 {
		t.Fatalf("expected 1 recent record after thread deletion, got %d", len(recent))
	}
	if recent[0].InputTokens != 5000 || recent[0].TotalTokens != 5800 {
		t.Fatalf("expected merged MAX token counts, got %+v", recent[0])
	}
	if recent[0].ReportedCostUSD == nil || *recent[0].ReportedCostUSD != cost {
		t.Fatalf("expected reported cost preserved across nil update, got %+v", recent[0].ReportedCostUSD)
	}

	pruned, err := st.Usage().PruneUsageRecords(ctx, now.Add(-92*24*time.Hour))
	if err != nil {
		t.Fatalf("PruneUsageRecords: %v", err)
	}
	if pruned != 1 {
		t.Fatalf("pruned = %d, want 1", pruned)
	}
}

func TestProviderQuotaUpsertMergesWindows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	reset5h := now.Add(3 * time.Hour)
	reset7d := now.Add(4 * 24 * time.Hour)
	dur5h := 300
	dur7d := 7 * 24 * 60

	if err := st.Usage().UpsertProviderQuota(ctx, domain.RateLimitSnapshot{
		ProviderInstanceID: "claude-default",
		Driver:             domain.DriverClaude,
		Status:             "allowed",
		Windows: []domain.QuotaWindow{
			{Name: "five_hour", UsedPercent: 42, WindowDurationMins: &dur5h, ResetsAt: &reset5h},
		},
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("UpsertProviderQuota 5h: %v", err)
	}
	if err := st.Usage().UpsertProviderQuota(ctx, domain.RateLimitSnapshot{
		ProviderInstanceID: "claude-default",
		Driver:             domain.DriverClaude,
		Status:             "allowed_warning",
		Windows: []domain.QuotaWindow{
			{Name: "seven_day", UsedPercent: 78, WindowDurationMins: &dur7d, ResetsAt: &reset7d},
		},
		UpdatedAt: now.Add(time.Minute),
	}); err != nil {
		t.Fatalf("UpsertProviderQuota 7d: %v", err)
	}

	snaps, err := st.Usage().ListProviderQuotas(ctx, "claude-default")
	if err != nil {
		t.Fatalf("ListProviderQuotas: %v", err)
	}
	if len(snaps) != 1 || len(snaps[0].Windows) != 2 {
		t.Fatalf("expected 1 snapshot with 2 merged windows, got %+v", snaps)
	}
	if snaps[0].Status != "allowed_warning" {
		t.Fatalf("status = %q, want allowed_warning", snaps[0].Status)
	}
}
