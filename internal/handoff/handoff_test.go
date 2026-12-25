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
	t.Parallel()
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
	t.Parallel()
	proj := sampleProjection()
	caps := mock.DefaultCapabilities()
	pt := &proj.ProviderThreads[0]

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
	t.Parallel()
	proj := sampleProjection()
	caps := mock.DefaultCapabilities()
	maxCap := 400
	caps.Context.MaxRecommendedHandoffChars = &maxCap

	res := ResolveProviderSwitchStrategy(ProviderSwitchStrategyInput{
		SourceProjection:   proj,
		SourceInstanceID:   "claude",
		TargetInstanceID:   "acp-custom",
		TargetCapabilities: caps,
		MaxChars:           16000,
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

func TestResolveProviderSwitchStrategyNativeReattach(t *testing.T) {
	t.Parallel()
	proj := sampleProjection()
	caps := mock.DefaultCapabilities()
	caps.Turns.SupportsNativeResume = true
	srcThread := &domain.ProviderThread{
		ID:                 domain.NewProviderThreadID(),
		ProviderInstanceID: "codex-a",
		Driver:             domain.DriverCodex,
		NativeThreadRef: &domain.ProviderRef{
			Driver:   domain.DriverCodex,
			NativeID: "native-thread-123",
			Strength: domain.NativeRefStrong,
		},
	}

	// Same driver + matching non-empty session store + active native thread -> StrategyNativeReattach.
	reattach := ResolveProviderSwitchStrategy(ProviderSwitchStrategyInput{
		SourceProjection:      proj,
		SourceInstanceID:      "codex-a",
		TargetInstanceID:      "codex-b",
		SourceDriver:          domain.DriverCodex,
		TargetDriver:          domain.DriverCodex,
		SourceSessionStoreKey: "codex:/home/user/.codex/sessions",
		TargetSessionStoreKey: "codex:/home/user/.codex/sessions",
		SourceProviderThread:  srcThread,
		TargetCapabilities:    caps,
		MaxChars:              16000,
	})
	if reattach.Strategy != StrategyNativeReattach {
		t.Fatalf("expected StrategyNativeReattach, got %s", reattach.Strategy)
	}
	if reattach.Handoff != nil {
		t.Fatalf("expected nil portable handoff for StrategyNativeReattach, got %+v", reattach.Handoff)
	}

	// Same driver + different session stores -> StrategyPortableContext.
	diffStore := ResolveProviderSwitchStrategy(ProviderSwitchStrategyInput{
		SourceProjection:      proj,
		SourceInstanceID:      "claude-a",
		TargetInstanceID:      "claude-b",
		SourceDriver:          domain.DriverClaude,
		TargetDriver:          domain.DriverClaude,
		SourceSessionStoreKey: "claude:/home/user/.claude-a",
		TargetSessionStoreKey: "claude:/home/user/.claude-b",
		SourceProviderThread:  srcThread,
		TargetCapabilities:    caps,
		MaxChars:              16000,
	})
	if diffStore.Strategy != StrategyPortableContext || diffStore.Handoff == nil {
		t.Fatalf("expected StrategyPortableContext when session stores differ, got %+v", diffStore)
	}

	// Cross-driver even with same store string -> StrategyPortableContext.
	crossDriver := ResolveProviderSwitchStrategy(ProviderSwitchStrategyInput{
		SourceProjection:      proj,
		SourceInstanceID:      "codex-a",
		TargetInstanceID:      "claude-a",
		SourceDriver:          domain.DriverCodex,
		TargetDriver:          domain.DriverClaude,
		SourceSessionStoreKey: "shared",
		TargetSessionStoreKey: "shared",
		SourceProviderThread:  srcThread,
		TargetCapabilities:    caps,
		MaxChars:              16000,
	})
	if crossDriver.Strategy != StrategyPortableContext || crossDriver.Handoff == nil {
		t.Fatalf("expected StrategyPortableContext across drivers, got %+v", crossDriver)
	}

	// Same instance -> StrategyNativeFork.
	sameInst := ResolveProviderSwitchStrategy(ProviderSwitchStrategyInput{
		SourceProjection:   proj,
		SourceInstanceID:   "codex-a",
		TargetInstanceID:   "codex-a",
		SourceDriver:       domain.DriverCodex,
		TargetDriver:       domain.DriverCodex,
		TargetCapabilities: caps,
		MaxChars:           16000,
	})
	if sameInst.Strategy != StrategyNativeFork {
		t.Fatalf("expected StrategyNativeFork for same instance, got %s", sameInst.Strategy)
	}
}

func TestBuildHandoffKeepsTheRequestFileItemsAndDistinctReplies(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	tid := domain.NewThreadID()
	run1 := domain.NewRunID()
	dupMsgID := domain.NewMessageID()

	proj := &domain.ThreadProjection{
		Thread: domain.AppThread{ID: tid, Title: "Audit"},
		Runs: []domain.Run{
			{ID: run1, ThreadID: tid, Ordinal: 1, Status: domain.RunStatusCompleted, RequestedAt: now},
		},
		TurnItems: []domain.TurnItem{
			{ID: domain.NewTurnItemID(), Type: domain.TurnItemUserMessage, ThreadID: tid, RunID: &run1, Text: "older small prompt", Status: domain.TurnItemStatusCompleted},
			{ID: domain.NewTurnItemID(), Type: domain.TurnItemAssistantMessage, ThreadID: tid, RunID: &run1, Text: "MIDDLE_HUGE_" + strings.Repeat("m", 500), Status: domain.TurnItemStatusCompleted},
			{ID: domain.NewTurnItemID(), Type: domain.TurnItemFileRead, ThreadID: tid, RunID: &run1, FileName: "internal/auth.go", Output: "package auth", Status: domain.TurnItemStatusCompleted},
			{ID: domain.NewTurnItemID(), Type: domain.TurnItemFileSearch, ThreadID: tid, RunID: &run1, Pattern: "VerifyToken", FileName: "internal/", Output: "internal/auth.go:42", Status: domain.TurnItemStatusCompleted},
			{ID: domain.AssistantMessageItemID(dupMsgID), Type: domain.TurnItemAssistantMessage, ThreadID: tid, RunID: &run1, MessageID: &dupMsgID, Text: "unique reply once", Status: domain.TurnItemStatusCompleted},
			{ID: domain.NewTurnItemID(), Type: domain.TurnItemAssistantMessage, ThreadID: tid, RunID: &run1, MessageID: &dupMsgID, Text: "unique reply once", Status: domain.TurnItemStatusCompleted},
		},
		Messages: []domain.ConversationMessage{
			{
				ID:    dupMsgID,
				RunID: &run1,
				Role:  domain.MessageRoleUser,
				Text:  "with attachment",
				Attachments: []domain.ChatAttachment{
					{ID: "att_1", Kind: domain.AttachmentKindFile, Name: "spec.md", Path: "/tmp/spec.md"},
					{ID: "att_1", Kind: domain.AttachmentKindFile, Name: "spec.md", Path: "/tmp/spec.md"},
				},
			},
		},
	}

	full := BuildHandoff(proj, 8000)
	if !strings.Contains(full.SummaryText, "Read `internal/auth.go` -> package auth") {
		t.Fatalf("expected FileRead without Command to be preserved, got:\n%s", full.SummaryText)
	}
	if !strings.Contains(full.SummaryText, "Search `VerifyToken in internal/` -> internal/auth.go:42") {
		t.Fatalf("expected FileSearch without Command to be preserved, got:\n%s", full.SummaryText)
	}
	if count := strings.Count(full.SummaryText, "unique reply once"); count != 1 {
		t.Fatalf("expected duplicate TurnItems sharing MessageID to appear once, got %d in:\n%s", count, full.SummaryText)
	}
	if len(full.Attachments) != 1 {
		t.Fatalf("expected carriedAttachments to deduplicate repeated attachments, got %d", len(full.Attachments))
	}

	bounded := BuildHandoff(proj, 450)
	if !strings.Contains(bounded.SummaryText, "older small prompt") || !strings.Contains(bounded.SummaryText, "unique reply once") || !strings.Contains(bounded.SummaryText, "xo_thread_read") {
		t.Fatalf("truncation must keep the original request, latest answer and a way to recover the gap:\n%s", bounded.SummaryText)
	}

	singleBig := &domain.ThreadProjection{
		Thread: domain.AppThread{ID: tid, Title: "Single"},
		Runs:   []domain.Run{{ID: run1, ThreadID: tid, Ordinal: 1, Status: domain.RunStatusCompleted, RequestedAt: now}},
		TurnItems: []domain.TurnItem{
			{ID: domain.NewTurnItemID(), Type: domain.TurnItemAssistantMessage, ThreadID: tid, RunID: &run1, Text: strings.Repeat("z", 500), Status: domain.TurnItemStatusCompleted},
		},
	}
	truncSingle := BuildHandoff(singleBig, 250)
	if truncSingle.History == nil || truncSingle.History.Coverage != "truncated" {
		t.Fatalf("expected single truncated entry to report coverage=truncated, got %+v", truncSingle.History)
	}
	if len(truncSingle.History.Messages) != 1 || len(truncSingle.History.Messages[0].Text) > 250 {
		t.Fatalf("expected single truncated history message text bounded, got %d chars", len(truncSingle.History.Messages[0].Text))
	}
}

func TestBuildHandoffFidelityPendingMergeBackMissingThroughRunAndAttachmentCaps(t *testing.T) {
	t.Parallel()
	fixedNow := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	tid := domain.NewThreadID()
	run1 := domain.NewRunID()
	run2 := domain.NewRunID()
	pendingHandoffID := domain.NewContextHandoffID()

	msg1ID := domain.NewMessageID()
	msg2ID := domain.NewMessageID()
	proj := &domain.ThreadProjection{
		Thread: domain.AppThread{ID: tid, Title: "Fidelity"},
		Runs: []domain.Run{
			{ID: run1, ThreadID: tid, Ordinal: 1, Status: domain.RunStatusCompleted, RequestedAt: fixedNow},
			{ID: run2, ThreadID: tid, Ordinal: 2, Status: domain.RunStatusCompleted, RequestedAt: fixedNow},
		},
		TurnItems: []domain.TurnItem{
			{ID: domain.NewTurnItemID(), Type: domain.TurnItemUserMessage, ThreadID: tid, RunID: &run1, MessageID: &msg1ID, Text: strings.Repeat("old ", 80), Status: domain.TurnItemStatusCompleted},
			{ID: domain.NewTurnItemID(), Type: domain.TurnItemUserMessage, ThreadID: tid, RunID: &run2, MessageID: &msg2ID, Text: "new", Status: domain.TurnItemStatusCompleted},
			{ID: domain.NewTurnItemID(), Type: domain.TurnItemDynamicTool, ThreadID: tid, RunID: &run2, ToolName: "delegate_task", Output: "task spawned", Status: domain.TurnItemStatusCompleted},
			{ID: domain.NewTurnItemID(), Type: domain.TurnItemWebSearch, ThreadID: tid, RunID: &run2, Pattern: "golang sqlite wal", WebResults: []domain.WebSearchResult{{Title: "SQLite WAL Docs"}}, Status: domain.TurnItemStatusCompleted},
			{ID: domain.NewTurnItemID(), Type: domain.TurnItemTodoList, ThreadID: tid, RunID: &run2, Steps: []domain.PlanStep{{ID: "1", Text: "Add tests", Status: "completed"}}, Status: domain.TurnItemStatusCompleted},
			{ID: domain.NewTurnItemID(), Type: domain.TurnItemError, ThreadID: tid, RunID: &run2, Failure: &domain.ProviderFailure{Message: "rate limited"}, Status: domain.TurnItemStatusFailed},
		},
		Messages: []domain.ConversationMessage{
			{ID: msg1ID, RunID: &run1, Role: domain.MessageRoleUser, Text: "old", Attachments: []domain.ChatAttachment{{ID: "atch_old", Kind: domain.AttachmentKindFile, Name: "old.txt"}}},
			{ID: msg2ID, RunID: &run2, Role: domain.MessageRoleUser, Text: "new", Attachments: []domain.ChatAttachment{{ID: "atch_new", Kind: domain.AttachmentKindFile, Name: "new.txt"}}},
		},
		ContextHandoffs: []domain.ContextHandoff{
			{
				ID:          pendingHandoffID,
				ThreadID:    tid,
				Strategy:    domain.HandoffForkDeltaSummary,
				Status:      domain.ContextHandoffReady,
				SummaryText: "fork work",
				History: &domain.ContextHandoffHistory{
					Messages: []domain.HistoricalMessage{{Role: domain.MessageRoleAssistant, Text: "pending fork result", Kind: domain.TurnItemAssistantMessage}},
				},
			},
		},
		ContextTransfers: []domain.ContextTransfer{
			{
				ID:             domain.NewContextTransferID(),
				Type:           domain.ContextTransferMergeBack,
				SourceThreadID: domain.NewThreadID(),
				TargetThreadID: tid,
				Status:         domain.ContextTransferResolvedPortable,
				Resolution:     &domain.ContextTransferResolution{Strategy: string(StrategyPortableContext), ContextHandoffID: &pendingHandoffID},
			},
		},
	}

	full := BuildHandoffAt(proj, nil, 8000, fixedNow)
	if !full.CreatedAt.Equal(fixedNow) || !full.UpdatedAt.Equal(fixedNow) {
		t.Fatalf("expected injected timestamp %v, got created=%v updated=%v", fixedNow, full.CreatedAt, full.UpdatedAt)
	}
	for _, want := range []string{
		"Tool `delegate_task` -> task spawned",
		"WebSearch `golang sqlite wal` -> SQLite WAL Docs",
		"[completed] Add tests",
		"[Error]: rate limited",
		"pending fork result",
	} {
		if !strings.Contains(full.SummaryText, want) {
			t.Fatalf("expected %q in handoff summary:\n%s", want, full.SummaryText)
		}
	}

	missingRun := domain.RunID("run_does_not_exist")
	empty := BuildHandoffAt(proj, &missingRun, 8000, fixedNow)
	if strings.Contains(empty.SummaryText, "delegate_task") {
		t.Fatalf("missing throughRunID should not include all runs:\n%s", empty.SummaryText)
	}

	tight := BuildHandoffAt(proj, nil, 420, fixedNow)
	for _, att := range tight.Attachments {
		if att.ID == "atch_old" {
			t.Fatalf("expected attachment from omitted run to be excluded, got %+v", tight.Attachments)
		}
	}

	manyAtts := make([]domain.ChatAttachment, domain.MaxAttachmentsPerMessage+15)
	for i := range manyAtts {
		manyAtts[i] = domain.ChatAttachment{ID: fmt.Sprintf("atch_%03d", i), Kind: domain.AttachmentKindFile, Name: fmt.Sprintf("f%d.txt", i)}
	}
	projMany := &domain.ThreadProjection{
		Thread:   domain.AppThread{ID: tid, Title: "Many"},
		Runs:     []domain.Run{{ID: run1, ThreadID: tid, Ordinal: 1, Status: domain.RunStatusCompleted, RequestedAt: fixedNow}},
		Messages: []domain.ConversationMessage{{ID: domain.NewMessageID(), RunID: &run1, Role: domain.MessageRoleUser, Text: "files", Attachments: manyAtts}},
	}
	capped := BuildHandoffAt(projMany, nil, 8000, fixedNow)
	if len(capped.Attachments) != domain.MaxAttachmentsPerMessage {
		t.Fatalf("expected carriedAttachments capped at %d, got %d", domain.MaxAttachmentsPerMessage, len(capped.Attachments))
	}
	if capped.Attachments[len(capped.Attachments)-1].ID != manyAtts[len(manyAtts)-1].ID {
		t.Fatalf("expected newest attachments kept when capped")
	}
}

func TestHandoffPreservesOriginalAndLatestRequestsAroundAnOversizeReply(t *testing.T) {
	t.Parallel()
	tid := domain.NewThreadID()
	middle := domain.NewTurnItemID()
	proj := domain.ThreadProjection{
		Thread: domain.AppThread{ID: tid},
		TurnItems: []domain.TurnItem{
			{ID: domain.NewTurnItemID(), Type: domain.TurnItemUserMessage, ThreadID: tid, Text: "Keep the stable API"},
			{ID: middle, Type: domain.TurnItemAssistantMessage, ThreadID: tid, Text: strings.Repeat("long response ", 1000)},
			{ID: domain.NewTurnItemID(), Type: domain.TurnItemUserMessage, ThreadID: tid, Text: "Continue the port"},
		},
	}
	const budget = 1400
	text := FormatAppContextNote(BuildHandoff(&proj, budget)).Text
	for _, wanted := range []string{"Keep the stable API", "Continue the port", string(tid), string(middle), "xo_thread_read"} {
		if !strings.Contains(text, wanted) || len(text) > budget {
			t.Fatalf("missing %q or exceeded the budget: %s", wanted, text)
		}
	}
}

func TestChainedPortableHandoffsPreserveTruncationEvidence(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC)
	tidA := domain.NewThreadID()
	tidB := domain.NewThreadID()
	tidC := domain.NewThreadID()
	omittedItem := domain.NewTurnItemID()
	wantRef := string(tidA) + "/" + string(omittedItem)

	projA := &domain.ThreadProjection{
		Thread: domain.AppThread{ID: tidA, Title: "Source A"},
		TurnItems: []domain.TurnItem{
			{ID: domain.NewTurnItemID(), Type: domain.TurnItemUserMessage, ThreadID: tidA, Text: "Initial request"},
			{ID: omittedItem, Type: domain.TurnItemAssistantMessage, ThreadID: tidA, Text: strings.Repeat("verbose step ", 800)},
			{ID: domain.NewTurnItemID(), Type: domain.TurnItemUserMessage, ThreadID: tidA, Text: "Latest request"},
		},
	}
	first := BuildHandoffAt(projA, nil, 900, now)
	if first.History == nil || first.History.Coverage != "truncated" || first.History.OmittedItems != 1 {
		t.Fatalf("expected truncated first handoff with 1 omitted item, got %+v", first.History)
	}

	firstID := first.ID
	projB := &domain.ThreadProjection{
		Thread:          domain.AppThread{ID: tidB, Title: "Fork B"},
		ContextHandoffs: []domain.ContextHandoff{*first},
		ContextTransfers: []domain.ContextTransfer{{
			ID:             domain.NewContextTransferID(),
			Type:           domain.ContextTransferFork,
			SourceThreadID: tidA,
			TargetThreadID: tidB,
			Status:         domain.ContextTransferResolvedPortable,
			Resolution:     &domain.ContextTransferResolution{ContextHandoffID: &firstID},
		}},
		TurnItems: []domain.TurnItem{
			{ID: domain.NewTurnItemID(), Type: domain.TurnItemUserMessage, ThreadID: tidB, Text: "Follow up on B"},
		},
	}

	second := BuildHandoffAt(projB, nil, 16000, now.Add(time.Minute))
	if second.History == nil || second.History.Coverage != "truncated" || second.History.OmittedItems != 1 {
		t.Fatalf("second handoff must preserve truncated coverage and count 1, got %+v", second.History)
	}

	secondID := second.ID
	projC := &domain.ThreadProjection{
		Thread:          domain.AppThread{ID: tidC, Title: "Fork C"},
		ContextHandoffs: []domain.ContextHandoff{*second},
		ContextTransfers: []domain.ContextTransfer{{
			ID:             domain.NewContextTransferID(),
			Type:           domain.ContextTransferFork,
			SourceThreadID: tidB,
			TargetThreadID: tidC,
			Status:         domain.ContextTransferResolvedPortable,
			Resolution:     &domain.ContextTransferResolution{ContextHandoffID: &secondID},
		}},
		TurnItems: []domain.TurnItem{
			{ID: domain.NewTurnItemID(), Type: domain.TurnItemUserMessage, ThreadID: tidC, Text: "Follow up on C"},
		},
	}
	third := BuildHandoffAt(projC, nil, 16000, now.Add(2*time.Minute))
	if third.History == nil || third.History.Coverage != "truncated" || third.History.OmittedItems != 1 {
		t.Fatalf("third-generation handoff must preserve truncated coverage and count 1, got %+v", third.History)
	}
	if !strings.Contains(third.SummaryText, wantRef) || strings.Contains(third.SummaryText, string(tidB)+"/"+string(omittedItem)) {
		t.Fatalf("third-generation handoff must keep original thread ref %q, got:\n%s", wantRef, third.SummaryText)
	}

	dupID := domain.NewContextHandoffID()
	dupHandoff := *second
	dupHandoff.ID = dupID
	tidD := domain.NewThreadID()
	projDedup := &domain.ThreadProjection{
		Thread:          domain.AppThread{ID: tidD, Title: "Dedup"},
		ContextHandoffs: []domain.ContextHandoff{*second, dupHandoff},
		ContextTransfers: []domain.ContextTransfer{
			{
				ID:             domain.NewContextTransferID(),
				Type:           domain.ContextTransferFork,
				SourceThreadID: tidB,
				TargetThreadID: tidD,
				Status:         domain.ContextTransferResolvedPortable,
				Resolution:     &domain.ContextTransferResolution{ContextHandoffID: &secondID},
			},
			{
				ID:             domain.NewContextTransferID(),
				Type:           domain.ContextTransferMergeBack,
				SourceThreadID: tidB,
				TargetThreadID: tidD,
				Status:         domain.ContextTransferResolvedPortable,
				Resolution:     &domain.ContextTransferResolution{ContextHandoffID: &dupID},
			},
		},
	}
	deduped := BuildHandoffAt(projDedup, nil, 16000, now.Add(3*time.Minute))
	if deduped.History == nil || deduped.History.OmittedItems != 1 {
		t.Fatalf("duplicate inherited omitted item must not be double-counted, got %+v", deduped.History)
	}
}

func TestEffectiveBudgetTokenCapAndEnvOverride(t *testing.T) {
	caps := domain.ProviderCapabilities{}
	if got := EffectiveBudget(0, caps, 2048); got != 2048*CharsPerToken {
		t.Fatalf("configured token cap budget = %d, want %d", got, 2048*CharsPerToken)
	}
	if got := EffectiveBudget(0, caps, 100); got != MinHandoffTokenCap*CharsPerToken {
		t.Fatalf("below-min token cap budget = %d, want %d", got, MinHandoffTokenCap*CharsPerToken)
	}
	if got := EffectiveBudget(0, caps, 999999); got != MaxHandoffTokenCap*CharsPerToken {
		t.Fatalf("above-max token cap budget = %d, want %d", got, MaxHandoffTokenCap*CharsPerToken)
	}

	rec := 5000
	cappedCaps := domain.ProviderCapabilities{Context: domain.ContextCapabilities{MaxRecommendedHandoffChars: &rec}}
	if got := EffectiveBudget(0, cappedCaps, 8192); got != rec {
		t.Fatalf("provider cap not respected: got %d, want %d", got, rec)
	}

	t.Setenv(EnvContextHandoffTokenCap, "4096")
	if got := EffectiveBudget(12000, caps, 2048); got != 4096*CharsPerToken {
		t.Fatalf("env override budget = %d, want %d", got, 4096*CharsPerToken)
	}
	t.Setenv(EnvContextHandoffTokenCap, "128")
	if got := EffectiveBudget(0, caps, 8192); got != MinHandoffTokenCap*CharsPerToken {
		t.Fatalf("env override below min = %d, want %d", got, MinHandoffTokenCap*CharsPerToken)
	}
	t.Setenv(EnvContextHandoffTokenCap, "100000")
	if got := EffectiveBudget(0, caps, 2048); got != MaxHandoffTokenCap*CharsPerToken {
		t.Fatalf("env override above max = %d, want %d", got, MaxHandoffTokenCap*CharsPerToken)
	}
}

func TestEstimateTurnTokensAccountsForTextAndAttachments(t *testing.T) {
	t.Parallel()
	attachments := []domain.ChatAttachment{
		{ID: domain.NewAttachmentID(), Kind: domain.AttachmentKindImage, Name: "screen.png", Size: 4096},
		{ID: domain.NewAttachmentID(), Kind: domain.AttachmentKindFile, Name: "trace.log", Size: 8000},
		{ID: domain.NewAttachmentID(), Kind: domain.AttachmentKindFile, Name: "empty.txt", Size: 0},
	}
	got := EstimateTurnTokens(strings.Repeat("a", 400), attachments, nil)
	want := 100 + ImageAttachmentTokenEstimate + 2000 + MinFileAttachmentTokenEstimate
	if got != want {
		t.Fatalf("EstimateTurnTokens = %d, want %d", got, want)
	}
}
