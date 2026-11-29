package handoff

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/mock"
)

func sampleProjection() *domain.ThreadProjection {
	now := time.Now().UTC()
	tid := domain.NewThreadID()
	ptID := domain.NewProviderThreadID()
	run1 := domain.NewRunID()
	run2 := domain.NewRunID()
	run3 := domain.NewRunID()
	msg1 := domain.NewMessageID()
	msg2 := domain.NewMessageID()
	msg3 := domain.NewMessageID()

	return &domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                     tid,
			Title:                  "Refactor auth",
			ProviderInstanceID:     "claude",
			ActiveProviderThreadID: &ptID,
		},
		Runs: []domain.Run{
			{ID: run1, ThreadID: tid, Ordinal: 1, ProviderThreadID: &ptID, Status: domain.RunStatusCompleted, RequestedAt: now},
			{ID: run2, ThreadID: tid, Ordinal: 2, ProviderThreadID: &ptID, Status: domain.RunStatusCompleted, RequestedAt: now},
			{ID: run3, ThreadID: tid, Ordinal: 3, ProviderThreadID: &ptID, Status: domain.RunStatusRolledBack, RequestedAt: now},
		},
		TurnItems: []domain.TurnItem{
			{ID: domain.NewTurnItemID(), Type: domain.TurnItemUserMessage, ThreadID: tid, RunID: &run1, MessageID: &msg1, Text: "Fix token expiry bug", Status: domain.TurnItemStatusCompleted},
			{ID: domain.NewTurnItemID(), Type: domain.TurnItemAssistantMessage, ThreadID: tid, RunID: &run1, MessageID: &msg2, Text: "Updated JWT expiry check in auth.go", Status: domain.TurnItemStatusCompleted},
			{ID: domain.NewTurnItemID(), Type: domain.TurnItemCommandExecution, ThreadID: tid, RunID: &run2, Command: "go test ./...", Output: "PASS", Status: domain.TurnItemStatusCompleted},
			{ID: domain.NewTurnItemID(), Type: domain.TurnItemFileRead, ThreadID: tid, RunID: &run2, Command: "cat auth.go", Output: "package auth", Status: domain.TurnItemStatusCompleted},
			{ID: domain.NewTurnItemID(), Type: domain.TurnItemFileSearch, ThreadID: tid, RunID: &run2, Command: "rg Expiry", Output: "auth.go:9", Status: domain.TurnItemStatusCompleted},
			{ID: domain.NewTurnItemID(), Type: domain.TurnItemAssistantMessage, ThreadID: tid, RunID: &run2, Text: "All tests pass now.", Status: domain.TurnItemStatusCompleted},
			{ID: domain.NewTurnItemID(), Type: domain.TurnItemUserMessage, ThreadID: tid, RunID: &run3, MessageID: &msg3, Text: "Rolled back prompt that must NOT appear", Status: domain.TurnItemStatusCompleted},
		},
		ProviderThreads: []domain.ProviderThread{
			{
				ID:                 ptID,
				Driver:             domain.DriverClaude,
				ProviderInstanceID: "claude",
				NativeThreadRef: &domain.ProviderRef{
					Driver:   domain.DriverClaude,
					NativeID: "native-session-123",
					Strength: domain.NativeRefStrong,
				},
			},
		},
	}
}

func TestBuildHandoffExcludesRolledBackAndRespectsBudget(t *testing.T) {
	proj := sampleProjection()

	full := BuildHandoff(proj, 8000)
	if full.Status != domain.ContextHandoffReady {
		t.Fatalf("expected ready status, got %s", full.Status)
	}
	if full.CoveredFromOrdinal != 1 || full.CoveredToOrdinal != 2 {
		t.Fatalf("expected covered runs 1-2, got %d-%d", full.CoveredFromOrdinal, full.CoveredToOrdinal)
	}
	if strings.Contains(full.SummaryText, "Rolled back prompt") {
		t.Fatalf("rolled back run leaked into handoff: %s", full.SummaryText)
	}
	if !strings.Contains(full.SummaryText, "Fix token expiry bug") || !strings.Contains(full.SummaryText, "All tests pass now.") {
		t.Fatalf("expected visible conversation in summary, got: %s", full.SummaryText)
	}
	for _, command := range []string{"Command `cat auth.go` -> package auth", "Command `rg Expiry` -> auth.go:9"} {
		if !strings.Contains(full.SummaryText, command) {
			t.Fatalf("expected read and search commands to be handed off, missing %q in: %s", command, full.SummaryText)
		}
	}
	if full.History == nil || full.History.Coverage != "full" || full.History.OmittedItems != 0 {
		t.Fatalf("expected full history coverage, got %+v", full.History)
	}

	// Build with a very tight char budget to verify truncation prioritizes newest entries and never exceeds maxChars.
	proj2 := sampleProjection()
	run2 := proj2.Runs[1].ID
	for i := 0; i < 20; i++ {
		proj2.TurnItems = append(proj2.TurnItems, domain.TurnItem{
			ID:       domain.NewTurnItemID(),
			Type:     domain.TurnItemAssistantMessage,
			ThreadID: proj2.Thread.ID,
			RunID:    &run2,
			Text:     fmt.Sprintf("Step %02d: %s", i, strings.Repeat("x", 80)),
			Status:   domain.TurnItemStatusCompleted,
		})
	}
	bounded := BuildHandoff(proj2, 500)
	if len(bounded.SummaryText) > 500 {
		t.Fatalf("summary exceeded maxChars budget: got %d > 500", len(bounded.SummaryText))
	}
	if bounded.History.Coverage != "truncated" || bounded.History.OmittedItems == 0 {
		t.Fatalf("expected truncated history with omitted items, got %+v", bounded.History)
	}
	if !strings.Contains(bounded.SummaryText, "Step 19") {
		t.Fatalf("expected newest entry to be preserved in bounded handoff: %s", bounded.SummaryText)
	}
}

func TestResolveForkStrategyNativeVsPortable(t *testing.T) {
	proj := sampleProjection()
	caps := mock.DefaultCapabilities()
	pt := &proj.ProviderThreads[0]

	// 1. Same driver & instance, strong ref, native fork advertised -> native_fork.
	res := ResolveForkStrategy(ForkStrategyInput{
		SourceProjection:     proj,
		SourceDriver:         domain.DriverClaude,
		SourceInstanceID:     "claude",
		TargetDriver:         domain.DriverClaude,
		TargetInstanceID:     "claude",
		TargetCapabilities:   caps,
		SourceRun:            &proj.Runs[1],
		SourceProviderThread: pt,
	})
	if res.Strategy != StrategyNativeFork {
		t.Fatalf("expected native_fork, got %s (%s)", res.Strategy, res.Reason)
	}
	if res.Handoff != nil {
		t.Fatalf("expected nil handoff for native_fork")
	}

	// 2. Cross-driver fork (Claude -> Codex) -> portable_context.
	cross := ResolveForkStrategy(ForkStrategyInput{
		SourceProjection:     proj,
		SourceDriver:         domain.DriverClaude,
		SourceInstanceID:     "claude",
		TargetDriver:         domain.DriverCodex,
		TargetInstanceID:     "codex",
		TargetCapabilities:   caps,
		SourceRun:            &proj.Runs[1],
		SourceProviderThread: pt,
	})
	if cross.Strategy != StrategyPortableContext {
		t.Fatalf("expected portable_context for cross-driver fork, got %s", cross.Strategy)
	}
	if cross.Handoff == nil || !strings.Contains(cross.Handoff.SummaryText, "Fix token expiry bug") {
		t.Fatalf("expected populated portable handoff, got %+v", cross.Handoff)
	}

	// 3. Same driver, but provider lacks CanForkThread -> portable_context.
	noForkCaps := caps
	noForkCaps.Threads.CanForkThread = false
	fallback := ResolveForkStrategy(ForkStrategyInput{
		SourceProjection:     proj,
		SourceDriver:         domain.DriverClaude,
		SourceInstanceID:     "claude",
		TargetDriver:         domain.DriverClaude,
		TargetInstanceID:     "claude",
		TargetCapabilities:   noForkCaps,
		SourceRun:            &proj.Runs[1],
		SourceProviderThread: pt,
	})
	if fallback.Strategy != StrategyPortableContext || fallback.Handoff == nil {
		t.Fatalf("expected portable_context fallback when CanForkThread=false, got %+v", fallback)
	}

	elsewhere := ResolveForkStrategy(ForkStrategyInput{
		SourceProjection:     proj,
		SourceDriver:         domain.DriverClaude,
		SourceInstanceID:     "claude",
		TargetDriver:         domain.DriverClaude,
		TargetInstanceID:     "claude",
		TargetCapabilities:   caps,
		SourceRun:            &proj.Runs[0],
		SourceProviderThread: pt,
		FromSpecificTurn:     true,
	})
	if elsewhere.Strategy != StrategyPortableContext || elsewhere.Handoff == nil {
		t.Fatalf("a fork turn outside the provider thread must not fork it natively, got %+v", elsewhere)
	}
}

func TestResolveProviderSwitchStrategy(t *testing.T) {
	proj := sampleProjection()
	caps := mock.DefaultCapabilities()
	maxCap := 400
	caps.Context.MaxRecommendedHandoffChars = &maxCap

	res := ResolveProviderSwitchStrategy(ProviderSwitchStrategyInput{
		SourceProjection:     proj,
		SourceDriver:         domain.DriverClaude,
		SourceInstanceID:     "claude",
		TargetDriver:         domain.DriverACP,
		TargetInstanceID:     "acp-custom",
		TargetCapabilities:   caps,
		SourceProviderThread: &proj.ProviderThreads[0],
		MaxChars:             16000,
	})
	if res.Strategy != StrategyPortableContext {
		t.Fatalf("expected portable_context on provider switch, got %s", res.Strategy)
	}
	if res.Handoff == nil {
		t.Fatalf("expected non-nil handoff")
	}
	if len(res.Handoff.SummaryText) > maxCap {
		t.Fatalf("expected summary bounded by MaxRecommendedHandoffChars (%d), got %d", maxCap, len(res.Handoff.SummaryText))
	}
}
