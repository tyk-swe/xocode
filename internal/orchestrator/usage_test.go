package orchestrator

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/store"
)

func TestIngestPersistsUsageLedgerAndQuotasAtomically(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)
	eng, err := NewEngine(EngineConfig{
		Store:    st,
		Registry: provider.NewRegistry(),
		Clock:    func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close(ctx)

	projID := domain.ProjectID("proj_orch_usage")
	if err := st.Projects().Upsert(ctx, domain.Project{
		ID:            projID,
		Title:         "Orch Usage",
		WorkspaceRoot: t.TempDir(),
		CreatedAt:     now,
		UpdatedAt:     now,
	}); err != nil {
		t.Fatalf("Upsert project: %v", err)
	}

	threadID := domain.NewThreadID()
	ptID := domain.NewProviderThreadID()
	turnID := domain.NewProviderTurnID()
	nodeID := domain.NewNodeID()
	if err := st.Projections().Upsert(ctx, domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                 threadID,
			ProjectID:          projID,
			Title:              "Usage thread",
			ProviderInstanceID: "codex-default",
			ModelSelection:     domain.ModelSelection{Model: "gpt-5.3-codex"},
			CreatedAt:          now,
			UpdatedAt:          now,
		},
		ProviderThreads: []domain.ProviderThread{{
			ID:                 ptID,
			Driver:             domain.DriverCodex,
			ProviderInstanceID: "codex-default",
			Status:             domain.ProviderThreadActive,
			CreatedAt:          now,
			UpdatedAt:          now,
		}},
		ProviderTurns: []domain.ProviderTurn{{
			ID:               turnID,
			ProviderThreadID: ptID,
			NodeID:           nodeID,
			Ordinal:          1,
			Status:           domain.ProviderTurnRunning,
			Model:            "gpt-5.3-codex",
		}},
		UpdatedAt: now,
	}, 1); err != nil {
		t.Fatalf("Upsert projection: %v", err)
	}

	if err := eng.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
		Type:             provider.EventTokenUsageUpdated,
		Driver:           domain.DriverCodex,
		ThreadID:         threadID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &turnID,
		Timestamp:        now,
		TokenUsage: &domain.TokenUsage{
			UsedTokens:            12_000,
			InputTokens:           10_000,
			CachedInputTokens:     4_000,
			OutputTokens:          2_000,
			ReasoningOutputTokens: 500,
			UpdatedAt:             now,
		},
	}); err != nil {
		t.Fatalf("IngestProviderEvent token usage: %v", err)
	}

	resetAt := now.Add(2 * time.Hour)
	dur := 300
	if err := eng.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
		Type:      provider.EventRateLimitsUpdated,
		Driver:    domain.DriverCodex,
		ThreadID:  threadID,
		Timestamp: now,
		RateLimitSnapshot: &domain.RateLimitSnapshot{
			ProviderInstanceID: "codex-default",
			Driver:             domain.DriverCodex,
			PlanType:           "pro",
			Windows: []domain.QuotaWindow{
				{Name: "primary", UsedPercent: 35, WindowDurationMins: &dur, ResetsAt: &resetAt},
			},
			UpdatedAt: now,
		},
	}); err != nil {
		t.Fatalf("IngestProviderEvent rate limits: %v", err)
	}

	// Also verify a quota event without a ThreadID persists directly.
	if err := eng.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
		Type:      provider.EventRateLimitsUpdated,
		Driver:    domain.DriverClaude,
		Timestamp: now,
		RateLimitSnapshot: &domain.RateLimitSnapshot{
			ProviderInstanceID: "claude-default",
			Driver:             domain.DriverClaude,
			Status:             "allowed",
			Windows: []domain.QuotaWindow{
				{Name: "five_hour", UsedPercent: 60, WindowDurationMins: &dur, ResetsAt: &resetAt},
			},
			UpdatedAt: now,
		},
	}); err != nil {
		t.Fatalf("IngestProviderEvent threadless rate limits: %v", err)
	}

	records, err := st.Usage().ListUsageRecords(ctx, store.UsageFilter{ProjectID: projID})
	if err != nil {
		t.Fatalf("ListUsageRecords: %v", err)
	}
	if len(records) != 1 || records[0].TotalTokens != 12_000 || records[0].CachedInputTokens != 4_000 || records[0].Model != "gpt-5.3-codex" {
		t.Fatalf("unexpected usage records: %+v", records)
	}

	quotas, err := st.Usage().ListProviderQuotas(ctx, "")
	if err != nil {
		t.Fatalf("ListProviderQuotas: %v", err)
	}
	if len(quotas) != 2 {
		t.Fatalf("expected 2 provider quotas, got %+v", quotas)
	}
}
