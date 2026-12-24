package orchestrator

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/testkit/check"
)

func TestCommandPolicyModeAndRollbackValidation(t *testing.T) {
	t.Parallel()
	policy := CommandPolicy{}
	caps := mock.DefaultCapabilities()

	restricted := caps
	restricted.RuntimePolicy.SupportedRuntimeModes = []domain.RuntimeMode{domain.RuntimeModeApprovalRequired}
	restricted.RuntimePolicy.SupportedInteractionModes = []domain.InteractionMode{domain.InteractionModeDefault}
	restricted.Threads.CanRollbackThread = false
	restricted.Checkpointing.ProviderCanRollbackConversation = false
	restricted.Turns.SupportsActiveSteering = false

	if err := policy.ValidateRuntimeMode(domain.RuntimeModeFullAccess, "restricted", restricted); !errors.Is(err, ErrCapabilityUnsupported) {
		t.Fatalf("expected ErrCapabilityUnsupported for unsupported full-access mode, got %v", err)
	}
	if err := policy.ValidateRuntimeMode(domain.RuntimeMode("bogus"), "restricted", restricted); !errors.Is(err, ErrInvalidMode) {
		t.Fatalf("expected ErrInvalidMode for unknown mode, got %v", err)
	}
	if err := policy.ValidateInteractionMode(domain.InteractionModePlan, "restricted", restricted); !errors.Is(err, ErrCapabilityUnsupported) {
		t.Fatalf("expected ErrCapabilityUnsupported for unsupported plan mode, got %v", err)
	}
	check.NoError(t, policy.ValidateRuntimeMode(domain.RuntimeModeApprovalRequired, "restricted", restricted), "unexpected error for supported runtime mode")

	cpID := domain.NewCheckpointID()
	proj := &domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                 domain.NewThreadID(),
			ProviderInstanceID: "restricted",
		},
		Checkpoints: []domain.Checkpoint{
			{ID: cpID, Status: domain.CheckpointStatusReady, OrdinalWithinScope: 1},
		},
	}

	_, err := policy.ValidateRollbackEligibility(proj, domain.CheckpointRollbackCommand{
		BaseCommand:  domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: proj.Thread.ID},
		CheckpointID: cpID,
		RestoreFiles: true,
	}, restricted)
	if !errors.Is(err, ErrCapabilityUnsupported) {
		t.Fatalf("expected rollback rejection with ErrCapabilityUnsupported, got %v", err)
	}

	rewindable := restricted
	rewindable.Threads.CanRollbackThread = true
	rewindable.Checkpointing.ProviderCanRollbackConversation = true
	delegating := *proj
	delegating.Subagents = []domain.Subagent{{
		ID: domain.NewNodeID(), Origin: domain.SubagentOriginAppOwned, Status: domain.SubagentStatusRunning,
	}}
	_, err = policy.ValidateRollbackEligibility(&delegating, domain.CheckpointRollbackCommand{
		BaseCommand:  domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: proj.Thread.ID},
		CheckpointID: cpID,
	}, rewindable)
	if !errors.Is(err, ErrActiveRunInProgress) {
		t.Fatalf("expected rollback to wait for delegated tasks, got %v", err)
	}

	// Waiting run (checkpoint capture pending) must cause auto dispatch to queue, not steer.
	runID := domain.NewRunID()
	proj.Runs = []domain.Run{{ID: runID, Ordinal: 1, Status: domain.RunStatusWaiting}}
	mode, err := policy.ResolveMessageDispatch(proj, domain.MessageDispatchCommand{
		BaseCommand:    domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: proj.Thread.ID},
		Text:           "follow up",
		DeliveryIntent: "auto",
	}, caps)
	check.NoError(t, err, "unexpected error resolving dispatch during waiting")
	if mode.Type != domain.DispatchQueueAfterActive {
		t.Fatalf("expected DispatchQueueAfterActive while waiting for checkpoint, got %s", mode.Type)
	}
}

func TestApplyEventDeterministicReplay(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Millisecond)
	tid := domain.NewThreadID()
	rid := domain.NewRunID()
	mid := domain.NewMessageID()

	ev1, _ := domain.NewDomainEvent(domain.EventThreadCreated, tid, domain.AppThread{
		ID:                 tid,
		ProjectID:          domain.NewProjectID(),
		Title:              "Replay Test",
		ProviderInstanceID: "mock",
		RuntimeMode:        domain.RuntimeModeApprovalRequired,
		InteractionMode:    domain.InteractionModeDefault,
		CreatedAt:          now,
		UpdatedAt:          now,
	}, now)
	ev2, _ := domain.NewDomainEvent(domain.EventRunCreated, tid, domain.Run{
		ID:            rid,
		ThreadID:      tid,
		Ordinal:       1,
		UserMessageID: mid,
		Status:        domain.RunStatusRunning,
		RequestedAt:   now,
	}, now.Add(time.Second))
	ev3, _ := domain.NewDomainEvent(domain.EventMessageUpdated, tid, MessageUpdatedPayload{
		Message: domain.ConversationMessage{
			ID:        mid,
			ThreadID:  tid,
			RunID:     &rid,
			Role:      domain.MessageRoleAssistant,
			Text:      "Hello ",
			Streaming: true,
			UpdatedAt: now.Add(2 * time.Second),
		},
		AppendDelta: true,
	}, now.Add(2*time.Second))
	ev4, _ := domain.NewDomainEvent(domain.EventMessageUpdated, tid, MessageUpdatedPayload{
		Message: domain.ConversationMessage{
			ID:        mid,
			ThreadID:  tid,
			RunID:     &rid,
			Role:      domain.MessageRoleAssistant,
			Text:      "world!",
			Streaming: false,
			UpdatedAt: now.Add(3 * time.Second),
		},
		AppendDelta: true,
	}, now.Add(3*time.Second))

	var p1, p2 domain.ThreadProjection
	for _, ev := range []domain.DomainEvent{ev1, ev2, ev3, ev4} {
		check.NoError(t, ApplyEvent(&p1, ev), "ApplyEvent p1 failed")
		check.NoError(t, ApplyEvent(&p2, ev), "ApplyEvent p2 failed")
	}

	if len(p1.Messages) != 1 || p1.Messages[0].Text != "Hello world!" || p1.Messages[0].Streaming {
		t.Fatalf("unexpected delta accumulation: %+v", p1.Messages)
	}
	if p1.Thread.Title != p2.Thread.Title || len(p1.Runs) != len(p2.Runs) || p1.Messages[0].Text != p2.Messages[0].Text {
		t.Fatalf("replay was not deterministic")
	}
}

func TestApplyEventKeepsTurnItemStartTime(t *testing.T) {
	t.Parallel()
	first := time.Now().UTC().Truncate(time.Millisecond)
	later := first.Add(4 * time.Second)
	tid := domain.NewThreadID()
	reported := first.Add(-time.Second)

	update := func(item domain.TurnItem, at time.Time) domain.DomainEvent {
		ev, err := domain.NewDomainEvent(domain.EventTurnItemUpdated, tid, TurnItemUpdatedPayload{Item: item}, at)
		check.NoError(t, err, "NewDomainEvent")
		return ev
	}
	thought := domain.TurnItem{ID: domain.NewTurnItemID(), Type: domain.TurnItemReasoning, ThreadID: tid, Status: domain.TurnItemStatusRunning}
	finished := thought
	finished.Status = domain.TurnItemStatusCompleted
	finished.CompletedAt = &later
	command := domain.TurnItem{ID: domain.NewTurnItemID(), Type: domain.TurnItemCommandExecution, ThreadID: tid, StartedAt: &reported}

	var proj domain.ThreadProjection
	for _, ev := range []domain.DomainEvent{update(thought, first), update(finished, later), update(command, later)} {
		check.NoError(t, ApplyEvent(&proj, ev), "ApplyEvent")
	}

	if got := proj.TurnItems[0].StartedAt; got == nil || !got.Equal(first) {
		t.Fatalf("expected the item to keep the time it first appeared %v, got %v", first, got)
	}
	if got := proj.TurnItems[1].StartedAt; got == nil || !got.Equal(reported) {
		t.Fatalf("expected the provider start time %v to win, got %v", reported, got)
	}
}

func TestApplyEventKeepsLastReportedContextUsage(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Millisecond)
	tid := domain.NewThreadID()
	window, cost := 200000, 0.5
	thread := domain.ProviderThread{ID: domain.NewProviderThreadID()}

	var proj domain.ThreadProjection
	apply := func(usage *domain.TokenUsage) *domain.TokenUsage {
		updated := thread
		updated.ContextUsage = usage
		ev, err := domain.NewDomainEvent(domain.EventProviderThreadUpdated, tid, updated, now)
		check.NoError(t, err, "NewDomainEvent")
		check.NoError(t, ApplyEvent(&proj, ev), "ApplyEvent")
		return proj.ProviderThreads[0].ContextUsage
	}

	apply(&domain.TokenUsage{UsedTokens: 1000, MaxTokens: &window, TotalCostUSD: &cost})
	if got := apply(nil); got == nil || got.UsedTokens != 1000 {
		t.Fatalf("a thread update without usage must keep the last usage, got %+v", got)
	}
	got := apply(&domain.TokenUsage{UsedTokens: 1500})
	if got.UsedTokens != 1500 || got.MaxTokens == nil || *got.MaxTokens != window || got.TotalCostUSD == nil || *got.TotalCostUSD != cost {
		t.Fatalf("a usage report without window or cost must keep the last ones, got %+v", got)
	}
}

func TestCloneProjectionDeepIsolationAndTypes(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	tid := domain.NewThreadID()
	rid := domain.NewRunID()
	window := 128000
	cost := 0.25

	orig := domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:        tid,
			Title:     "Original",
			CreatedAt: now,
			UpdatedAt: now,
		},
		ProviderThreads: []domain.ProviderThread{
			{
				ID: domain.NewProviderThreadID(),
				ContextUsage: &domain.TokenUsage{
					UsedTokens:   500,
					MaxTokens:    &window,
					TotalCostUSD: &cost,
				},
				Metadata: map[string]any{"count": 3, "nested": map[string]any{"flag": true}},
			},
		},
		Runs: []domain.Run{
			{ID: rid, ThreadID: tid, Ordinal: 1, Status: domain.RunStatusRunning, RequestedAt: now},
		},
		TurnItems: []domain.TurnItem{
			{
				ID:       domain.NewTurnItemID(),
				ThreadID: tid,
				RunID:    &rid,
				Type:     domain.TurnItemCommandExecution,
				Text:     "initial",
			},
		},
	}
	RebuildVisibleTurnItems(&orig)

	cloned := CloneProjection(orig)
	cloned.TurnItems[0].Text = "mutated"
	cloned.ProviderThreads[0].Metadata["count"] = 99
	cloned.ProviderThreads[0].Metadata["nested"].(map[string]any)["flag"] = false
	*cloned.ProviderThreads[0].ContextUsage.MaxTokens = 1
	cloned.VisibleTurnItems[0].Item.Text = "changed"

	if orig.TurnItems[0].Text != "initial" {
		t.Fatalf("orig TurnItems mutated: %q", orig.TurnItems[0].Text)
	}
	if count, ok := orig.ProviderThreads[0].Metadata["count"].(int); !ok || count != 3 {
		t.Fatalf("orig Metadata[count] = %#v (%T), want int(3)", orig.ProviderThreads[0].Metadata["count"], orig.ProviderThreads[0].Metadata["count"])
	}
	if flag := orig.ProviderThreads[0].Metadata["nested"].(map[string]any)["flag"]; flag != true {
		t.Fatalf("orig nested Metadata mutated: %#v", flag)
	}
	if *orig.ProviderThreads[0].ContextUsage.MaxTokens != 128000 {
		t.Fatalf("orig ContextUsage.MaxTokens mutated: %d", *orig.ProviderThreads[0].ContextUsage.MaxTokens)
	}
	if orig.VisibleTurnItems[0].Item.Text != "initial" {
		t.Fatalf("orig VisibleTurnItems mutated: %q", orig.VisibleTurnItems[0].Item.Text)
	}
}

func TestApplyEventInPlaceTurnItemUpdatesMatchRebuild(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Millisecond)
	tid := domain.NewThreadID()
	runVisible := domain.NewRunID()
	runCancelUnstarted := domain.NewRunID()
	runCancelStarted := domain.NewRunID()
	runRollback := domain.NewRunID()
	runQueued := domain.NewRunID()
	itemA := domain.NewTurnItemID()
	itemB := domain.NewTurnItemID()
	itemCancelUnstarted := domain.NewTurnItemID()
	itemCancelStarted := domain.NewTurnItemID()
	itemRollback := domain.NewTurnItemID()
	itemQueued := domain.NewTurnItemID()
	itemReassigned := domain.NewTurnItemID()
	startedAt := now.Add(5 * time.Second)

	var proj domain.ThreadProjection
	events := []domain.DomainEvent{}
	appendEv := func(typ domain.EventType, payload any, at time.Time) {
		ev, err := domain.NewDomainEvent(typ, tid, payload, at)
		check.NoError(t, err, "NewDomainEvent")
		events = append(events, ev)
	}
	appendEv(domain.EventRunCreated, domain.Run{
		ID: runVisible, ThreadID: tid, Ordinal: 1, Status: domain.RunStatusRunning, RequestedAt: now, StartedAt: &now,
	}, now)
	appendEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{
		Item: domain.TurnItem{ID: itemA, ThreadID: tid, RunID: &runVisible, Type: domain.TurnItemCommandExecution, Output: "line 1\n", Status: domain.TurnItemStatusRunning},
	}, now.Add(time.Second))
	appendEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{
		Item: domain.TurnItem{ID: itemB, ThreadID: tid, RunID: &runVisible, Type: domain.TurnItemReasoning, Text: "step 1 ", Status: domain.TurnItemStatusRunning},
	}, now.Add(2*time.Second))
	appendEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{
		Item:              domain.TurnItem{ID: itemA, ThreadID: tid, RunID: &runVisible, Type: domain.TurnItemCommandExecution, Output: "line 2\n", Status: domain.TurnItemStatusRunning},
		AppendOutputDelta: true,
	}, now.Add(3*time.Second))
	appendEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{
		Item:            domain.TurnItem{ID: itemB, ThreadID: tid, RunID: &runVisible, Type: domain.TurnItemReasoning, Text: "step 2", Status: domain.TurnItemStatusCompleted},
		AppendTextDelta: true,
	}, now.Add(4*time.Second))
	appendEv(domain.EventRunUpdated, domain.Run{
		ID: runVisible, ThreadID: tid, Ordinal: 1, Status: domain.RunStatusCompleted, RequestedAt: now, StartedAt: &now, CompletedAt: &startedAt,
	}, now.Add(5*time.Second))
	appendEv(domain.EventRunCreated, domain.Run{
		ID: runCancelStarted, ThreadID: tid, Ordinal: 2, Status: domain.RunStatusRunning, RequestedAt: startedAt, StartedAt: &startedAt,
	}, now.Add(6*time.Second))
	appendEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{
		Item: domain.TurnItem{ID: itemCancelStarted, ThreadID: tid, RunID: &runCancelStarted, Type: domain.TurnItemReasoning, Text: "started then cancelled", Status: domain.TurnItemStatusRunning},
	}, now.Add(7*time.Second))
	appendEv(domain.EventRunUpdated, domain.Run{
		ID: runCancelStarted, ThreadID: tid, Ordinal: 2, Status: domain.RunStatusCancelled, RequestedAt: startedAt, StartedAt: &startedAt,
	}, now.Add(8*time.Second))
	appendEv(domain.EventRunCreated, domain.Run{
		ID: runCancelUnstarted, ThreadID: tid, Ordinal: 3, Status: domain.RunStatusQueued, RequestedAt: now.Add(9 * time.Second),
	}, now.Add(9*time.Second))
	appendEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{
		Item: domain.TurnItem{ID: itemCancelUnstarted, ThreadID: tid, RunID: &runCancelUnstarted, Type: domain.TurnItemUserMessage, Text: "queued prompt", Status: domain.TurnItemStatusPending},
	}, now.Add(10*time.Second))
	appendEv(domain.EventRunUpdated, domain.Run{
		ID: runCancelUnstarted, ThreadID: tid, Ordinal: 3, Status: domain.RunStatusCancelled, RequestedAt: now.Add(9 * time.Second),
	}, now.Add(11*time.Second))
	appendEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{
		Item: domain.TurnItem{ID: itemCancelUnstarted, ThreadID: tid, RunID: &runCancelUnstarted, Type: domain.TurnItemUserMessage, Text: "updated while hidden", Status: domain.TurnItemStatusCancelled},
	}, now.Add(12*time.Second))
	appendEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{
		Item: domain.TurnItem{ID: itemReassigned, ThreadID: tid, RunID: &runCancelUnstarted, Type: domain.TurnItemReasoning, Text: "appended hidden", Status: domain.TurnItemStatusRunning},
	}, now.Add(13*time.Second))
	appendEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{
		Item: domain.TurnItem{ID: itemReassigned, ThreadID: tid, RunID: &runVisible, Type: domain.TurnItemReasoning, Text: "moved to visible run", Status: domain.TurnItemStatusCompleted},
	}, now.Add(14*time.Second))
	appendEv(domain.EventRunCreated, domain.Run{
		ID: runQueued, ThreadID: tid, Ordinal: 4, Status: domain.RunStatusQueued, RequestedAt: now.Add(15 * time.Second),
	}, now.Add(15*time.Second))
	appendEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{
		Item: domain.TurnItem{ID: itemQueued, ThreadID: tid, RunID: &runQueued, Type: domain.TurnItemUserMessage, InputIntent: domain.InputIntentQueuedTurn, Text: "queued item", Status: domain.TurnItemStatusPending},
	}, now.Add(16*time.Second))
	appendEv(domain.EventRunCreated, domain.Run{
		ID: runRollback, ThreadID: tid, Ordinal: 5, Status: domain.RunStatusCompleted, RequestedAt: now.Add(17 * time.Second), StartedAt: &startedAt,
	}, now.Add(17*time.Second))
	appendEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{
		Item: domain.TurnItem{ID: itemRollback, ThreadID: tid, RunID: &runRollback, Type: domain.TurnItemReasoning, Text: "to roll back", Status: domain.TurnItemStatusCompleted},
	}, now.Add(18*time.Second))
	appendEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{
		Item: domain.TurnItem{ID: itemQueued, ThreadID: tid, RunID: &runQueued, Type: domain.TurnItemUserMessage, InputIntent: domain.InputIntentQueuedTurn, Text: "promoted item", Status: domain.TurnItemStatusRunning},
	}, now.Add(19*time.Second))
	appendEv(domain.EventCheckpointRollbackCompleted, CheckpointRollbackCompletedPayload{
		RequestID:        domain.NewCommandID(),
		CheckpointID:     domain.NewCheckpointID(),
		RolledBackRunIDs: []domain.RunID{runRollback},
	}, now.Add(20*time.Second))

	stored := make([]domain.StoredEvent, len(events))
	for i, ev := range events {
		stored[i] = domain.StoredEvent{Sequence: int64(i + 1), Event: ev}
		if err := ApplyEvent(&proj, ev); err != nil {
			t.Fatalf("ApplyEvent[%d]: %v", i, err)
		}
		rebuilt := CloneProjection(proj)
		RebuildVisibleTurnItems(&rebuilt)
		if !reflect.DeepEqual(proj.VisibleTurnItems, rebuilt.VisibleTurnItems) {
			t.Fatalf("after event %d (%s), VisibleTurnItems diverged from RebuildVisibleTurnItems:\ngot:  %+v\nwant: %+v", i, ev.Type, proj.VisibleTurnItems, rebuilt.VisibleTurnItems)
		}
	}

	replayed, err := RebuildProjectionFromEvents(stored)
	check.NoError(t, err, "RebuildProjectionFromEvents")
	if !reflect.DeepEqual(proj.VisibleTurnItems, replayed.VisibleTurnItems) {
		t.Fatalf("RebuildProjectionFromEvents VisibleTurnItems diverged from ApplyEvent:\ngot:  %+v\nwant: %+v", replayed.VisibleTurnItems, proj.VisibleTurnItems)
	}
}

func TestApplyEventIncrementalVisibleTurnItemsAvoidsPerEventReallocation(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Millisecond)
	tid := domain.NewThreadID()
	runID := domain.NewRunID()
	hiddenRunID := domain.NewRunID()

	var proj domain.ThreadProjection
	apply := func(typ domain.EventType, payload any, offset time.Duration) {
		ev, err := domain.NewDomainEvent(typ, tid, payload, now.Add(offset))
		check.NoError(t, err, "NewDomainEvent")
		check.NoError(t, ApplyEvent(&proj, ev), "ApplyEvent")
	}

	apply(domain.EventThreadCreated, domain.AppThread{
		ID: tid, ProjectID: domain.NewProjectID(), Title: "Incremental", ProviderInstanceID: "mock", CreatedAt: now, UpdatedAt: now,
	}, 0)
	apply(domain.EventRunCreated, domain.Run{
		ID: runID, ThreadID: tid, Ordinal: 1, Status: domain.RunStatusRunning, RequestedAt: now, StartedAt: &now,
	}, time.Second)
	apply(domain.EventRunCreated, domain.Run{
		ID: hiddenRunID, ThreadID: tid, Ordinal: 2, Status: domain.RunStatusCancelled, RequestedAt: now,
	}, 2*time.Second)

	const totalItems = 64
	var prevBase *domain.ProjectedTurnItem
	reallocs := 0
	for i := range totalItems {
		itemID := domain.NewTurnItemID()
		hadSpareCap := len(proj.VisibleTurnItems) > 0 && len(proj.VisibleTurnItems) < cap(proj.VisibleTurnItems)
		apply(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{
			Item: domain.TurnItem{
				ID: itemID, ThreadID: tid, RunID: &runID, Type: domain.TurnItemReasoning, Text: "step", Status: domain.TurnItemStatusRunning,
			},
		}, time.Duration(i+3)*time.Second)
		base := &proj.VisibleTurnItems[0]
		if hadSpareCap && base != prevBase {
			t.Fatalf("append %d reallocated VisibleTurnItems despite spare capacity", i)
		}
		if prevBase != nil && base != prevBase {
			reallocs++
		}
		prevBase = base
	}
	if reallocs >= totalItems/2 {
		t.Fatalf("expected amortized slice growth for %d appends, got %d backing array reallocations", totalItems, reallocs)
	}

	baseBeforeNonHiddenRunUpdate := &proj.VisibleTurnItems[0]
	completedAt := now.Add(2 * time.Minute)
	apply(domain.EventRunUpdated, domain.Run{
		ID: runID, ThreadID: tid, Ordinal: 1, Status: domain.RunStatusCompleted, RequestedAt: now, StartedAt: &now, CompletedAt: &completedAt,
	}, 2*time.Minute)
	if &proj.VisibleTurnItems[0] != baseBeforeNonHiddenRunUpdate {
		t.Fatal("non-hidden run update reallocated VisibleTurnItems backing array")
	}

	hiddenItemID := domain.NewTurnItemID()
	apply(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{
		Item: domain.TurnItem{
			ID: hiddenItemID, ThreadID: tid, RunID: &hiddenRunID, Type: domain.TurnItemReasoning, Text: "hidden", Status: domain.TurnItemStatusRunning,
		},
	}, 3*time.Minute)
	apply(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{
		Item: domain.TurnItem{
			ID: hiddenItemID, ThreadID: tid, RunID: &hiddenRunID, Type: domain.TurnItemReasoning, Text: " updated", Status: domain.TurnItemStatusCompleted,
		},
		AppendTextDelta: true,
	}, 4*time.Minute)
	if &proj.VisibleTurnItems[0] != baseBeforeNonHiddenRunUpdate {
		t.Fatal("hidden item append or update reallocated VisibleTurnItems backing array")
	}

	rebuilt := CloneProjection(proj)
	RebuildVisibleTurnItems(&rebuilt)
	if !reflect.DeepEqual(proj.VisibleTurnItems, rebuilt.VisibleTurnItems) {
		t.Fatalf("VisibleTurnItems diverged from RebuildVisibleTurnItems")
	}
}

func TestQueuedRunCommandsRejectArchivedThread(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	tid := domain.NewThreadID()
	activeID := domain.NewRunID()
	queuedID := domain.NewRunID()
	msgID := domain.NewMessageID()
	archivedProj := domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                 tid,
			ProviderInstanceID: "mock",
			ArchivedAt:         &now,
		},
		Runs: []domain.Run{
			{ID: activeID, ThreadID: tid, Ordinal: 1, Status: domain.RunStatusRunning, RequestedAt: now},
			{ID: queuedID, ThreadID: tid, Ordinal: 2, Status: domain.RunStatusQueued, UserMessageID: msgID, RequestedAt: now},
		},
		Messages: []domain.ConversationMessage{
			{ID: msgID, ThreadID: tid, RunID: &queuedID, Role: domain.MessageRoleUser, Text: "queued"},
		},
	}

	policy := CommandPolicy{}
	if _, err := policy.DecideQueuedRunCancel(archivedProj, domain.QueuedRunCancelCommand{
		BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: tid, Type: domain.CmdQueuedRunCancel},
		RunID:       queuedID,
	}, now); !errors.Is(err, ErrThreadArchived) {
		t.Fatalf("DecideQueuedRunCancel on archived thread = %v, want ErrThreadArchived", err)
	}
	if _, err := policy.DecideQueuedRunEdit(archivedProj, domain.QueuedRunEditCommand{
		BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: tid, Type: domain.CmdQueuedRunEdit},
		RunID:       queuedID,
		Text:        "edited",
	}, now); !errors.Is(err, ErrThreadArchived) {
		t.Fatalf("DecideQueuedRunEdit on archived thread = %v, want ErrThreadArchived", err)
	}
	if _, err := policy.DecideQueuedRunPromoteToSteer(archivedProj, domain.QueuedRunPromoteToSteerCommand{
		BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: tid, Type: domain.CmdQueuedRunPromoteToSteer},
		QueuedRunID: queuedID,
		TargetRunID: activeID,
	}, mock.DefaultCapabilities(), now); !errors.Is(err, ErrThreadArchived) {
		t.Fatalf("DecideQueuedRunPromoteToSteer on archived thread = %v, want ErrThreadArchived", err)
	}
}

func TestApplyEventRollbackSupersedesPlansCancelsRequestsAndMatchesReplay(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Millisecond)
	tid := domain.NewThreadID()
	run1 := domain.NewRunID()
	run2 := domain.NewRunID()
	planID := domain.NewPlanID()
	reqID := domain.NewRuntimeRequestID()
	cp1 := domain.NewCheckpointID()
	cp2 := domain.NewCheckpointID()

	makeEvent := func(seq int64, typ domain.EventType, payload any, at time.Time) domain.StoredEvent {
		ev, err := domain.NewDomainEvent(typ, tid, payload, at)
		if err != nil {
			t.Fatalf("NewDomainEvent(%s): %v", typ, err)
		}
		return domain.StoredEvent{Sequence: seq, Event: ev}
	}

	stored := []domain.StoredEvent{
		makeEvent(1, domain.EventThreadCreated, domain.AppThread{
			ID: tid, ProjectID: domain.NewProjectID(), Title: "Rollback Replay", ProviderInstanceID: "mock",
			RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: domain.InteractionModePlan, CreatedAt: now, UpdatedAt: now,
		}, now),
		makeEvent(2, domain.EventRunCreated, domain.Run{ID: run1, ThreadID: tid, Ordinal: 1, Status: domain.RunStatusCompleted, RequestedAt: now}, now.Add(time.Second)),
		makeEvent(3, domain.EventCheckpointCaptured, domain.Checkpoint{ID: cp1, ThreadID: tid, RunID: &run1, OrdinalWithinScope: 1, Status: domain.CheckpointStatusReady}, now.Add(2*time.Second)),
		makeEvent(4, domain.EventRunCreated, domain.Run{ID: run2, ThreadID: tid, Ordinal: 2, Status: domain.RunStatusCompleted, RequestedAt: now.Add(3 * time.Second)}, now.Add(3*time.Second)),
		makeEvent(5, domain.EventPlanUpdated, domain.PlanArtifact{ID: planID, ThreadID: tid, RunID: &run2, Kind: domain.PlanKindProposedPlan, Status: domain.PlanStatusActive, Markdown: "# Plan"}, now.Add(4*time.Second)),
		makeEvent(6, domain.EventRuntimeRequestUpdated, domain.RuntimeRequest{ID: reqID, ThreadID: tid, RunID: &run2, Kind: domain.RequestKindUserInput, Status: domain.RuntimeRequestPending, Prompt: "Pick one"}, now.Add(5*time.Second)),
		makeEvent(7, domain.EventCheckpointCaptured, domain.Checkpoint{ID: cp2, ThreadID: tid, RunID: &run2, OrdinalWithinScope: 2, Status: domain.CheckpointStatusReady}, now.Add(6*time.Second)),
		makeEvent(8, domain.EventCheckpointRollbackCompleted, CheckpointRollbackCompletedPayload{
			RequestID:          domain.NewCommandID(),
			CheckpointID:       cp1,
			RolledBackRunIDs:   []domain.RunID{run2},
			StaleCheckpointIDs: []domain.CheckpointID{cp2},
		}, now.Add(7*time.Second)),
	}

	rebuilt, err := RebuildProjectionFromEvents(stored)
	check.NoError(t, err, "RebuildProjectionFromEvents")
	if rebuilt.Plans[0].Status != domain.PlanStatusSuperseded {
		t.Fatalf("expected rolled-back plan superseded, got %s", rebuilt.Plans[0].Status)
	}
	if rebuilt.RuntimeRequests[0].Status != domain.RuntimeRequestCancelled {
		t.Fatalf("expected rolled-back pending request cancelled, got %s", rebuilt.RuntimeRequests[0].Status)
	}
	shell := domain.BuildThreadShell(rebuilt)
	if shell.HasActionablePlan || shell.PendingRuntimeRequest != nil {
		t.Fatalf("expected shell cleared after rollback, plan=%v req=%+v", shell.HasActionablePlan, shell.PendingRuntimeRequest)
	}
}

func TestDecideThreadAutoSettle(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	threadID := domain.NewThreadID()
	createdAt := now.Add(-8 * 24 * time.Hour)

	baseProjection := func() domain.ThreadProjection {
		runID := domain.NewRunID()
		completedAt := createdAt.Add(time.Hour)
		return domain.ThreadProjection{
			Thread: domain.AppThread{
				ID:        threadID,
				CreatedAt: createdAt,
				UpdatedAt: createdAt,
			},
			Runs: []domain.Run{{
				ID:          runID,
				ThreadID:    threadID,
				Ordinal:     1,
				Status:      domain.RunStatusCompleted,
				RequestedAt: createdAt,
				CompletedAt: &completedAt,
			}},
		}
	}
	baseCommand := func() domain.ThreadAutoSettleCommand {
		return domain.ThreadAutoSettleCommand{
			BaseCommand:                 domain.NewBaseCommand(threadID, domain.CmdThreadAutoSettle),
			InactivityDays:              7,
			SettleOnPullRequestTerminal: true,
		}
	}

	t.Run("settles after the configured inactivity", func(t *testing.T) {
		decision, err := CommandPolicy{}.DecideThreadAutoSettle(baseProjection(), baseCommand(), now)
		check.NoError(t, err, "DecideThreadAutoSettle")
		if decision.Projection.Thread.SettledAt == nil || !decision.Projection.Thread.SettledAt.Equal(now) {
			t.Fatalf("expected the inactive thread settled at %v, got %+v", now, decision.Projection.Thread.SettledAt)
		}
	})

	blockers := []struct {
		name  string
		alter func(*domain.ThreadProjection, *domain.ThreadAutoSettleCommand)
	}{
		{"pinned", func(p *domain.ThreadProjection, _ *domain.ThreadAutoSettleCommand) { p.Thread.PinnedAt = &createdAt }},
		{"opted out", func(p *domain.ThreadProjection, _ *domain.ThreadAutoSettleCommand) {
			p.Thread.AutoSettleDisabledAt = &createdAt
		}},
		{"active run", func(p *domain.ThreadProjection, _ *domain.ThreadAutoSettleCommand) {
			p.Runs[0].Status = domain.RunStatusRunning
		}},
		{"queued message", func(p *domain.ThreadProjection, _ *domain.ThreadAutoSettleCommand) {
			p.Runs[0].Status = domain.RunStatusQueued
		}},
		{"pending request", func(p *domain.ThreadProjection, _ *domain.ThreadAutoSettleCommand) {
			p.RuntimeRequests = []domain.RuntimeRequest{{ID: domain.NewRuntimeRequestID(), ThreadID: threadID, Status: domain.RuntimeRequestPending}}
		}},
		{"waited background work", func(p *domain.ThreadProjection, _ *domain.ThreadAutoSettleCommand) {
			p.Thread.BackgroundWaits = []domain.BackgroundWaitTask{{TaskID: "bg", Awaited: true}}
		}},
		{"watched pull request", func(_ *domain.ThreadProjection, c *domain.ThreadAutoSettleCommand) {
			c.PullRequests = []domain.ThreadLinkedPullRequest{{Host: "github.com", Repository: "owner/repo", Number: 1, Watching: true}}
		}},
		{"kept pull request", func(_ *domain.ThreadProjection, c *domain.ThreadAutoSettleCommand) {
			c.KeepThreadsWithPullRequests = true
			c.PullRequests = []domain.ThreadLinkedPullRequest{{Host: "github.com", Repository: "owner/repo", Number: 1}}
		}},
	}
	for _, tc := range blockers {
		t.Run("blocked by "+tc.name, func(t *testing.T) {
			proj, cmd := baseProjection(), baseCommand()
			tc.alter(&proj, &cmd)
			decision, err := CommandPolicy{}.DecideThreadAutoSettle(proj, cmd, now)
			check.NoError(t, err, "DecideThreadAutoSettle")
			if decision.Projection.Thread.SettledAt != nil || len(decision.Events) != 0 {
				t.Fatalf("expected no settlement, got settledAt=%v events=%d", decision.Projection.Thread.SettledAt, len(decision.Events))
			}
		})
	}

	t.Run("system messages do not reset inactivity", func(t *testing.T) {
		proj := baseProjection()
		proj.Messages = []domain.ConversationMessage{{
			ID: domain.NewMessageID(), ThreadID: threadID, Role: domain.MessageRoleSystem, Text: "notification", CreatedAt: now, UpdatedAt: now,
		}}
		decision, err := CommandPolicy{}.DecideThreadAutoSettle(proj, baseCommand(), now)
		check.NoError(t, err, "DecideThreadAutoSettle")
		if decision.Projection.Thread.SettledAt == nil {
			t.Fatal("expected a system notification not to keep the thread active")
		}
	})

	t.Run("context links cannot settle unrelated work", func(t *testing.T) {
		proj := baseProjection()
		proj.Thread.UpdatedAt = now.Add(-2 * time.Hour)
		merged := domain.PullRequestStateMerged
		recent, old := now.Add(-time.Hour), now.Add(-3*time.Hour)
		context := domain.ThreadLinkedPullRequest{Source: domain.PRLinkAgent, Number: 2, HeadBranch: "related", State: &merged, MergedAt: &recent}
		owned := domain.ThreadLinkedPullRequest{Source: domain.PRLinkCreated, Number: 1, HeadBranch: "mine", State: &merged, MergedAt: &old}
		settles := func(links ...domain.ThreadLinkedPullRequest) bool {
			cmd := baseCommand()
			cmd.PullRequests = links
			return EvaluateAutoSettlement(proj, cmd, now)
		}
		if settles(context) || settles(owned, context) {
			t.Fatal("unrelated PR settled the thread")
		}
		context.BaseBranch = owned.HeadBranch
		if !settles(owned, context) {
			t.Fatal("the last PR in the thread's stack should settle it")
		}
		context.LinkedAt = &now
		if settles(owned, context) {
			t.Fatal("linking an already merged PR settled the thread")
		}
	})

	t.Run("merged pull request settles recent work", func(t *testing.T) {
		proj := baseProjection()
		userAt := now.Add(-3 * time.Hour)
		proj.Messages = []domain.ConversationMessage{{
			ID: domain.NewMessageID(), ThreadID: threadID, Role: domain.MessageRoleUser, CreatedBy: domain.ActorUser, Text: "finish it", CreatedAt: userAt, UpdatedAt: userAt,
		}}
		mergedAt := now.Add(-time.Hour)
		state := domain.PullRequestStateMerged
		cmd := baseCommand()
		cmd.PullRequests = []domain.ThreadLinkedPullRequest{{
			Host: "github.com", Repository: "owner/repo", Number: 1, State: &state, MergedAt: &mergedAt,
		}}
		decision, err := CommandPolicy{}.DecideThreadAutoSettle(proj, cmd, now)
		check.NoError(t, err, "DecideThreadAutoSettle")
		if decision.Projection.Thread.SettledAt == nil {
			t.Fatal("expected the merged pull request to settle its thread")
		}
	})

	t.Run("run completion after merge does not block settlement", func(t *testing.T) {
		proj := baseProjection()
		userAt := now.Add(-3 * time.Hour)
		completedAt := now.Add(-time.Hour)
		proj.Messages = []domain.ConversationMessage{{
			ID: domain.NewMessageID(), ThreadID: threadID, Role: domain.MessageRoleUser, CreatedBy: domain.ActorUser, Text: "finish it", CreatedAt: userAt, UpdatedAt: userAt,
		}}
		proj.Runs[0].CompletedAt = &completedAt
		mergedAt := now.Add(-2 * time.Hour)
		state := domain.PullRequestStateMerged
		cmd := baseCommand()
		cmd.PullRequests = []domain.ThreadLinkedPullRequest{{
			Host: "github.com", Repository: "owner/repo", Number: 1, State: &state, MergedAt: &mergedAt,
		}}
		decision, err := CommandPolicy{}.DecideThreadAutoSettle(proj, cmd, now)
		check.NoError(t, err, "DecideThreadAutoSettle")
		if decision.Projection.Thread.SettledAt == nil {
			t.Fatal("expected the merged pull request to settle the thread after its run completed")
		}
	})

	t.Run("user activity after merge wins", func(t *testing.T) {
		proj := baseProjection()
		userAt := now.Add(-time.Hour)
		proj.Messages = []domain.ConversationMessage{{
			ID: domain.NewMessageID(), ThreadID: threadID, Role: domain.MessageRoleUser, CreatedBy: domain.ActorUser, Text: "continue", CreatedAt: userAt, UpdatedAt: userAt,
		}}
		mergedAt := now.Add(-2 * time.Hour)
		state := domain.PullRequestStateMerged
		cmd := baseCommand()
		cmd.PullRequests = []domain.ThreadLinkedPullRequest{{
			Host: "github.com", Repository: "owner/repo", Number: 1, State: &state, MergedAt: &mergedAt,
		}}
		decision, err := CommandPolicy{}.DecideThreadAutoSettle(proj, cmd, now)
		check.NoError(t, err, "DecideThreadAutoSettle")
		if decision.Projection.Thread.SettledAt != nil {
			t.Fatal("expected user activity after the merge to keep the thread active")
		}
	})

	t.Run("work another agent sent after a merge keeps the thread open", func(t *testing.T) {
		proj := baseProjection()
		sentAt := now.Add(-time.Hour)
		proj.Messages = []domain.ConversationMessage{{
			ID: domain.NewMessageID(), ThreadID: threadID, Role: domain.MessageRoleUser, CreatedBy: domain.ActorAgent, CreationSource: domain.CreationSourceProvider, Text: "follow up", CreatedAt: sentAt, UpdatedAt: sentAt,
		}}
		mergedAt := now.Add(-2 * time.Hour)
		state := domain.PullRequestStateMerged
		cmd := baseCommand()
		cmd.PullRequests = []domain.ThreadLinkedPullRequest{{
			Host: "github.com", Repository: "owner/repo", Number: 1, State: &state, MergedAt: &mergedAt,
		}}
		decision, err := CommandPolicy{}.DecideThreadAutoSettle(proj, cmd, now)
		check.NoError(t, err, "DecideThreadAutoSettle")
		if decision.Projection.Thread.SettledAt != nil {
			t.Fatal("an old merge settled a thread that an agent sent new work to")
		}
	})

	t.Run("follow-ups xocode generates after a merge do not count as user activity", func(t *testing.T) {
		proj := baseProjection()
		followUpAt := now.Add(-time.Hour)
		proj.Messages = []domain.ConversationMessage{{
			ID: domain.NewMessageID(), ThreadID: threadID, Role: domain.MessageRoleUser, CreatedBy: domain.ActorSystem, CreationSource: domain.CreationSourceSystem, Text: "PR merged", CreatedAt: followUpAt, UpdatedAt: followUpAt,
		}, {
			ID: domain.NewMessageID(), ThreadID: threadID, Role: domain.MessageRoleUser, CreatedBy: domain.ActorAgent, CreationSource: domain.CreationSourceSystem, Text: "delegated task finished", CreatedAt: followUpAt, UpdatedAt: followUpAt,
		}}
		completedAt := now.Add(-30 * time.Minute)
		proj.Runs = append(proj.Runs, domain.Run{
			ID: domain.NewRunID(), ThreadID: threadID, Ordinal: 2, Status: domain.RunStatusCompleted, RequestedAt: followUpAt, CompletedAt: &completedAt,
		})
		mergedAt := now.Add(-2 * time.Hour)
		state := domain.PullRequestStateMerged
		cmd := baseCommand()
		cmd.PullRequests = []domain.ThreadLinkedPullRequest{{
			Host: "github.com", Repository: "owner/repo", Number: 1, State: &state, MergedAt: &mergedAt,
		}}
		decision, err := CommandPolicy{}.DecideThreadAutoSettle(proj, cmd, now)
		check.NoError(t, err, "DecideThreadAutoSettle")
		if decision.Projection.Thread.SettledAt == nil {
			t.Fatal("a system follow-up after the merge kept the thread from settling")
		}
	})

	t.Run("a snoozed thread does not settle for inactivity until its snooze ends", func(t *testing.T) {
		proj := baseProjection()
		snoozedUntil := now.Add(time.Hour)
		proj.Thread.SnoozedUntil = &snoozedUntil
		decision, err := CommandPolicy{}.DecideThreadAutoSettle(proj, baseCommand(), now)
		check.NoError(t, err, "DecideThreadAutoSettle")
		if decision.Projection.Thread.SettledAt != nil {
			t.Fatal("an inactive thread settled while it was still snoozed")
		}
		woken, err := CommandPolicy{}.DecideThreadAutoSettle(proj, baseCommand(), snoozedUntil.Add(6*24*time.Hour))
		check.NoError(t, err, "DecideThreadAutoSettle")
		if woken.Projection.Thread.SettledAt != nil {
			t.Fatal("inactivity was not measured from the end of the snooze")
		}
		woken, err = CommandPolicy{}.DecideThreadAutoSettle(proj, baseCommand(), snoozedUntil.Add(8*24*time.Hour))
		check.NoError(t, err, "DecideThreadAutoSettle")
		if woken.Projection.Thread.SettledAt == nil {
			t.Fatal("a thread that stayed inactive after its snooze ended never settled")
		}
	})

	t.Run("keeping threads with pull requests also keeps them after a merge", func(t *testing.T) {
		mergedAt := now.Add(-time.Hour)
		state := domain.PullRequestStateMerged
		cmd := baseCommand()
		cmd.KeepThreadsWithPullRequests = true
		cmd.PullRequests = []domain.ThreadLinkedPullRequest{{
			Host: "github.com", Repository: "owner/repo", Number: 1, State: &state, MergedAt: &mergedAt,
		}}
		decision, err := CommandPolicy{}.DecideThreadAutoSettle(baseProjection(), cmd, now)
		check.NoError(t, err, "DecideThreadAutoSettle")
		if decision.Projection.Thread.SettledAt != nil {
			t.Fatal("a merged pull request settled a thread kept open by keep_threads_with_pull_requests")
		}
	})

	t.Run("never setting blocks evaluation", func(t *testing.T) {
		setting, err := CommandPolicy{}.DecideThreadAutoSettleSet(baseProjection(), domain.ThreadAutoSettleSetCommand{
			BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: threadID, Type: domain.CmdThreadAutoSettleSet},
			Disabled:    true,
		}, now)
		check.NoError(t, err, "DecideThreadAutoSettleSet")
		decision, err := CommandPolicy{}.DecideThreadAutoSettle(setting.Projection, baseCommand(), now.Add(365*24*time.Hour))
		check.NoError(t, err, "DecideThreadAutoSettle")
		if decision.Projection.Thread.SettledAt != nil {
			t.Fatal("expected the per-thread never setting to block automatic settlement")
		}
	})
}

func TestMessageDecisionDeterministicThroughRunCreation(t *testing.T) {
	t.Parallel()
	proj := domain.ThreadProjection{Thread: domain.AppThread{ID: domain.NewThreadID(), ProviderInstanceID: domain.ProviderInstanceID(domain.DriverMock)}}
	cmd := domain.MessageDispatchCommand{BaseCommand: domain.NewBaseCommand(proj.Thread.ID, domain.CmdMessageDispatch), Text: "first"}
	now := time.Now().UTC()
	decide := func() CommandDecision {
		change := newThreadChange(proj, cmd.CommandID, now)
		_, err := (CommandPolicy{}).DecideMessageDispatch(change, cmd, domain.ProviderCapabilities{})
		if err != nil {
			t.Fatal(err)
		}
		return change.result()
	}
	first := decide()
	if len(first.Projection.Attempts) != 1 || len(first.Effects) != 1 || !reflect.DeepEqual(first, decide()) {
		t.Fatal("message replay changed the run, events or outbox")
	}
}

func TestProviderSwitchReplayPreservesHandoffAndQueuedRun(t *testing.T) {
	t.Parallel()
	p := CommandPolicy{}
	id := domain.NewThreadID()
	proj := domain.ThreadProjection{Thread: domain.AppThread{ID: id, ProviderInstanceID: "source", RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: domain.InteractionModeDefault}}
	caps := mock.DefaultCapabilities()
	now := time.Now().UTC()
	queue := domain.MessageDispatchCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdMessageDispatch), DispatchMode: domain.DispatchMode{Type: domain.DispatchDeferStart}, Text: "pending"}
	staged := newThreadChange(proj, queue.CommandID, now)
	_, err := p.DecideMessageDispatch(staged, queue, caps)
	check.NoError(t, err, "queue message")
	cmd := domain.ProviderSwitchCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdProviderSwitch), ModelSelection: domain.ModelSelection{InstanceID: "target"}}
	decide := func() CommandDecision {
		change := newThreadChange(*staged.proj, cmd.CommandID, now)
		_, err := p.DecideProviderSwitch(change, cmd, "source", caps, 512)
		check.NoError(t, err, "switch")
		return change.result()
	}
	first := decide()
	if len(first.Projection.ContextHandoffs) != 1 || first.Projection.Runs[0].ProviderInstanceID != "target" || !reflect.DeepEqual(first, decide()) {
		t.Fatal("replaying a provider switch must reproduce the handoff and retarget the queued run")
	}
}

func TestCheckpointCaptureCompleteAppliesPendingSettle(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	tid := domain.NewThreadID()
	rid := domain.NewRunID()
	scID := domain.NewCheckpointScopeID()
	cpID := domain.NewCheckpointID()
	proj := domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:            tid,
			PendingSettle: true,
			WorktreeOwned: true,
		},
		Runs: []domain.Run{
			{ID: rid, ThreadID: tid, Ordinal: 1, Status: domain.RunStatusWaiting, RequestedAt: now},
		},
		CheckpointScopes: []domain.CheckpointScope{
			{ID: scID, ThreadID: tid, Kind: domain.CheckpointScopeRootRun},
		},
	}
	change := newThreadChange(proj, domain.NewCommandID(), now)
	err := (CommandPolicy{}).DecideCheckpointCaptureComplete(change, domain.CheckpointCaptureCompleteCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdCheckpointCaptureComplete),
		Checkpoint: domain.Checkpoint{
			ID:                 cpID,
			ThreadID:           tid,
			ScopeID:            scID,
			RunID:              &rid,
			OrdinalWithinScope: 1,
			Status:             domain.CheckpointStatusReady,
			CapturedAt:         now,
		},
	})
	check.NoError(t, err, "DecideCheckpointCaptureComplete")
	if change.proj.Thread.PendingSettle {
		t.Fatal("expected PendingSettle to clear once checkpoint capture completed the run")
	}
	if change.proj.Thread.SettledAt == nil {
		t.Fatal("expected SettledAt to be recorded after checkpoint capture completed a pending-settle run")
	}
	var settleEffect *domain.PendingOutboxEffect
	for i := range change.effects {
		if change.effects[i].Request.Type == domain.EffectProjectSettleScripts {
			settleEffect = &change.effects[i]
			break
		}
	}
	if settleEffect == nil || settleEffect.Request.SettledAt == nil || !settleEffect.Request.SettledAt.Equal(*change.proj.Thread.SettledAt) {
		t.Fatalf("expected EffectProjectSettleScripts carrying SettledAt=%v, got %+v", change.proj.Thread.SettledAt, settleEffect)
	}
}

func TestResolveMessageDispatchAutoDoesNotSteerDuringInterruptOrBehindSameSenderQueue(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	tid := domain.NewThreadID()
	sender := domain.NewThreadID()
	activeID := domain.NewRunID()
	attemptID := domain.NewRunAttemptID()
	queuedID := domain.NewRunID()
	queuedMsgID := domain.NewMessageID()
	ptID := domain.NewProviderThreadID()
	caps := mock.DefaultCapabilities()
	caps.Turns.SupportsActiveSteering = true
	caps.Turns.SupportsQueuedMessages = true

	baseProj := domain.ThreadProjection{
		Thread: domain.AppThread{ID: tid, ProviderInstanceID: "mock"},
		ProviderThreads: []domain.ProviderThread{
			{ID: ptID, ProviderInstanceID: "mock", Status: domain.ProviderThreadActive},
		},
		Runs: []domain.Run{
			{ID: activeID, ThreadID: tid, Ordinal: 1, Status: domain.RunStatusRunning, ActiveAttemptID: &attemptID, RequestedAt: now},
		},
		Attempts: []domain.RunAttempt{
			{ID: attemptID, RunID: activeID, AttemptOrdinal: 1, Status: domain.RunAttemptStatusRunning},
		},
		ProviderTurns: []domain.ProviderTurn{
			{ID: domain.NewProviderTurnID(), RunAttemptID: &attemptID, ProviderThreadID: ptID, Status: domain.ProviderTurnRunning},
		},
	}

	baselineMode, err := (CommandPolicy{}).ResolveMessageDispatch(&baseProj, domain.MessageDispatchCommand{
		BaseCommand:    domain.NewBaseCommand(tid, domain.CmdMessageDispatch),
		Text:           "baseline steer",
		DeliveryIntent: "auto",
		CreatedBy:      domain.ActorUser,
	}, caps)
	check.NoError(t, err, "baseline ResolveMessageDispatch")
	if baselineMode.Type != domain.DispatchSteerActive {
		t.Fatalf("baseline mode = %s, want %s", baselineMode.Type, domain.DispatchSteerActive)
	}

	t.Run("commands wait even when steering would restart the provider", func(t *testing.T) {
		for _, intent := range []string{"auto", "steer", "restart"} {
			for _, text := range []string{"/context", "/compact focus on tests", "/tool:inspect-code now"} {
				mode, err := (CommandPolicy{}).ResolveMessageDispatch(&baseProj, domain.MessageDispatchCommand{Text: text, DeliveryIntent: intent}, caps)
				if err != nil || mode.Type != domain.DispatchQueueAfterActive {
					t.Fatalf("%s %q: %v %v", intent, text, mode, err)
				}
			}
		}
		for _, cmd := range []domain.MessageDispatchCommand{{Text: "/home/me/x.go fails", DeliveryIntent: "auto"}, {Text: "/context", DeliveryIntent: "steer", Attachments: []domain.ChatAttachment{{Name: "info"}}}} {
			mode, err := (CommandPolicy{}).ResolveMessageDispatch(&baseProj, cmd, caps)
			if err != nil || mode.Type != domain.DispatchSteerActive {
				t.Fatalf("%s: %v %v", cmd.Text, mode, err)
			}
		}
	})

	t.Run("promoting a command keeps the current turn and moves it first", func(t *testing.T) {
		proj := CloneProjection(baseProj)
		proj.Runs = append(proj.Runs, domain.Run{ID: "first", Ordinal: 2, Status: domain.RunStatusQueued}, domain.Run{ID: queuedID, Ordinal: 3, Status: domain.RunStatusQueued, UserMessageID: queuedMsgID})
		proj.Messages = []domain.ConversationMessage{{ID: queuedMsgID, Text: "/context"}}
		decision, err := (CommandPolicy{}).DecideQueuedRunPromoteToSteer(proj, domain.QueuedRunPromoteToSteerCommand{BaseCommand: domain.NewBaseCommand(tid, domain.CmdQueuedRunPromoteToSteer), QueuedRunID: queuedID}, caps, now)
		check.NoError(t, err, "promote command")
		if q := decision.Projection.QueuedPrompts(); len(q) != 2 || q[0].ID != queuedID || len(decision.Effects) > 0 {
			t.Fatalf("command should run next, queue %v effects %v", q, decision.Effects)
		}
	})

	t.Run("active run with pending interrupt queues instead of steering", func(t *testing.T) {
		proj := CloneProjection(baseProj)
		proj.TurnItems = []domain.TurnItem{
			{ID: domain.NewTurnItemID(), Type: domain.TurnItemRunInterruptRequest, ThreadID: tid, RunID: &activeID, Status: domain.TurnItemStatusPending},
		}
		mode, err := (CommandPolicy{}).ResolveMessageDispatch(&proj, domain.MessageDispatchCommand{
			BaseCommand:    domain.NewBaseCommand(tid, domain.CmdMessageDispatch),
			Text:           "next prompt",
			DeliveryIntent: "auto",
			CreatedBy:      domain.ActorUser,
		}, caps)
		check.NoError(t, err, "ResolveMessageDispatch")
		if mode.Type != domain.DispatchQueueAfterActive {
			t.Fatalf("mode = %s, want %s when active run is interrupting", mode.Type, domain.DispatchQueueAfterActive)
		}
	})

	t.Run("same sender with unheld implicit queued run queues behind it", func(t *testing.T) {
		proj := CloneProjection(baseProj)
		proj.Runs = append(proj.Runs, domain.Run{
			ID: queuedID, ThreadID: tid, Ordinal: 2, Status: domain.RunStatusQueued, UserMessageID: queuedMsgID, RequestedAt: now,
		})
		proj.Messages = []domain.ConversationMessage{
			{ID: queuedMsgID, ThreadID: tid, RunID: &queuedID, Role: domain.MessageRoleUser, Text: "first", CreatedBy: domain.ActorAgent, SenderThreadID: &sender},
		}
		mode, err := (CommandPolicy{}).ResolveMessageDispatch(&proj, domain.MessageDispatchCommand{
			BaseCommand:    domain.NewBaseCommand(tid, domain.CmdMessageDispatch),
			Text:           "second",
			DeliveryIntent: "auto",
			CreatedBy:      domain.ActorAgent,
			SenderThreadID: &sender,
		}, caps)
		check.NoError(t, err, "ResolveMessageDispatch")
		if mode.Type != domain.DispatchQueueAfterActive {
			t.Fatalf("mode = %s, want %s when same sender already has an unheld queued message", mode.Type, domain.DispatchQueueAfterActive)
		}
	})
}

func TestSnoozeWakesOnNewRequestsFailuresAndExplicitPrompts(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	until := now.Add(time.Hour)
	tid := domain.NewThreadID()
	base := domain.ThreadProjection{Thread: domain.AppThread{ID: tid, ProviderInstanceID: "mock", SnoozedUntil: &until}}
	request := func(kind domain.RequestKind) domain.DomainEvent {
		event, err := domain.NewDomainEvent(domain.EventRuntimeRequestUpdated, tid, domain.RuntimeRequest{ID: domain.NewRuntimeRequestID(), Status: domain.RuntimeRequestPending, Kind: kind}, now)
		check.NoError(t, err, "request")
		return event
	}
	failure, err := domain.NewDomainEvent(domain.EventRunUpdated, tid, domain.Run{ID: domain.NewRunID(), Status: domain.RunStatusFailed}, now)
	check.NoError(t, err, "failure")
	for _, event := range []domain.DomainEvent{failure, request(domain.RequestKindCommand), request(domain.RequestKindUserInput)} {
		p := CloneProjection(base)
		check.NoError(t, ApplyEvent(&p, event), "apply")
		if domain.BuildThreadShell(p).IsSnoozed(now) {
			t.Fatalf("missed %s", event.Type)
		}
		p.Thread.SnoozedUntil = &until
		check.NoError(t, ApplyEvent(&p, event), "refresh")
		if !domain.BuildThreadShell(p).IsSnoozed(now) {
			t.Fatal("a previously snoozed item woke the thread again")
		}
	}
	for _, source := range []domain.CreationSource{domain.CreationSourceSystem, domain.CreationSourceCLI, domain.CreationSourceTUI} {
		change := newThreadChange(base, domain.NewCommandID(), now)
		_, err := (CommandPolicy{}).DecideMessageDispatch(change, domain.MessageDispatchCommand{Text: "message", CreationSource: source}, mock.DefaultCapabilities())
		check.NoError(t, err, "send")
		if domain.BuildThreadShell(*change.proj).IsSnoozed(now) != (source == domain.CreationSourceSystem) {
			t.Fatalf("wrong snooze after %s", source)
		}
	}
}

func TestExplicitSteerAndPromoteRespectStoppingRun(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	tid := domain.NewThreadID()
	runID := domain.NewRunID()
	queuedID := domain.NewRunID()
	attID := domain.NewRunAttemptID()
	msgID := domain.NewMessageID()
	queuedMsgID := domain.NewMessageID()

	proj := domain.ThreadProjection{
		Thread: domain.AppThread{ID: tid, ProviderInstanceID: "mock"},
		Messages: []domain.ConversationMessage{
			{ID: msgID, ThreadID: tid, RunID: &runID, Role: domain.MessageRoleUser, Text: "initial", CreatedAt: now, UpdatedAt: now},
			{ID: queuedMsgID, ThreadID: tid, RunID: &queuedID, Role: domain.MessageRoleUser, Text: "queued", CreatedAt: now, UpdatedAt: now},
		},
		Runs: []domain.Run{
			{ID: runID, ThreadID: tid, Ordinal: 1, Status: domain.RunStatusRunning, ActiveAttemptID: &attID, UserMessageID: msgID, RequestedAt: now},
			{ID: queuedID, ThreadID: tid, Ordinal: 2, Status: domain.RunStatusQueued, QueuePosition: new(1), UserMessageID: queuedMsgID, RequestedAt: now},
		},
		TurnItems: []domain.TurnItem{
			{ID: domain.NewTurnItemID(), Type: domain.TurnItemRunInterruptRequest, ThreadID: tid, RunID: &runID, Status: domain.TurnItemStatusPending, UpdatedAt: now},
		},
		ProviderTurns: []domain.ProviderTurn{
			{ID: domain.NewProviderTurnID(), RunAttemptID: &attID, Status: domain.ProviderTurnRunning},
		},
	}

	caps := mock.DefaultCapabilities()
	mode, err := (CommandPolicy{}).ResolveMessageDispatch(&proj, domain.MessageDispatchCommand{
		BaseCommand:    domain.NewBaseCommand(tid, domain.CmdMessageDispatch),
		Text:           "steer while stopping",
		DeliveryIntent: "steer",
	}, caps)
	check.NoError(t, err, "ResolveMessageDispatch")
	if mode.Type != domain.DispatchQueueAfterActive {
		t.Fatalf("explicit steer while stopping resolved to %s, want %s", mode.Type, domain.DispatchQueueAfterActive)
	}

	_, err = (CommandPolicy{}).DecideQueuedRunPromoteToSteer(proj, domain.QueuedRunPromoteToSteerCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdQueuedRunPromoteToSteer),
		QueuedRunID: queuedID,
		TargetRunID: runID,
	}, caps, now)
	if !errors.Is(err, ErrCommandRejected) {
		t.Fatalf("DecideQueuedRunPromoteToSteer while stopping = %v, want ErrCommandRejected", err)
	}
}

func TestSettleBlockersDetachPinInteractionAndArchiveRequestCleanup(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	tid := domain.NewThreadID()
	until := now.Add(time.Hour)

	base := func() domain.ThreadProjection {
		return domain.ThreadProjection{
			Thread: domain.AppThread{
				ID:                 tid,
				ProviderInstanceID: "mock",
				PinnedAt:           &now,
				SnoozedUntil:       &until,
			},
		}
	}

	for name, alter := range map[string]func(*domain.ThreadProjection){
		"queued run": func(p *domain.ThreadProjection) {
			p.Runs = []domain.Run{{ID: domain.NewRunID(), ThreadID: tid, Status: domain.RunStatusQueued, QueuePosition: new(1)}}
		},
		"pending request": func(p *domain.ThreadProjection) {
			p.RuntimeRequests = []domain.RuntimeRequest{{ID: domain.NewRuntimeRequestID(), ThreadID: tid, Status: domain.RuntimeRequestPending}}
		},
		"awaited background work": func(p *domain.ThreadProjection) {
			p.Thread.BackgroundWaits = []domain.BackgroundWaitTask{{TaskID: "bg_1", Awaited: true}}
		},
	} {
		proj := base()
		alter(&proj)
		if _, err := (CommandPolicy{}).DecideThreadSettleSet(proj, domain.ThreadSettleSetCommand{
			BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadSettleSet),
			Settled:     true,
		}, now); !errors.Is(err, ErrActiveRunInProgress) {
			t.Fatalf("settle with %s = %v, want ErrActiveRunInProgress", name, err)
		}
	}

	settled, err := (CommandPolicy{}).DecideThreadSettleSet(base(), domain.ThreadSettleSetCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadSettleSet),
		Settled:     true,
	}, now)
	check.NoError(t, err, "DecideThreadSettleSet")
	if settled.Projection.Thread.SettledAt == nil || settled.Projection.Thread.PinnedAt != nil || settled.Projection.Thread.SnoozedUntil != nil {
		t.Fatalf("settling should set SettledAt and clear pin/snooze, got %+v", settled.Projection.Thread)
	}
	hasDetach := slices.ContainsFunc(settled.Effects, func(eff domain.PendingOutboxEffect) bool {
		return eff.Request.Type == domain.EffectProviderSessionDetach
	})
	if !hasDetach {
		t.Fatalf("expected EffectProviderSessionDetach on settle, got %+v", settled.Effects)
	}

	reopened, err := (CommandPolicy{}).DecideThreadPinSet(settled.Projection, domain.ThreadPinSetCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadPinSet),
		Pinned:      true,
	}, now.Add(time.Minute))
	check.NoError(t, err, "DecideThreadPinSet")
	if reopened.Projection.Thread.PinnedAt == nil || reopened.Projection.Thread.SettledAt != nil {
		t.Fatalf("pinning a settled thread should reopen it, got pinned=%v settled=%v", reopened.Projection.Thread.PinnedAt, reopened.Projection.Thread.SettledAt)
	}

	pendingProj := base()
	pendingProj.Thread.PinnedAt = nil
	pendingProj.Thread.PendingSettle = true
	pinnedPending, err := (CommandPolicy{}).DecideThreadPinSet(pendingProj, domain.ThreadPinSetCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadPinSet),
		Pinned:      true,
	}, now.Add(2*time.Minute))
	check.NoError(t, err, "DecideThreadPinSet pending settle")
	if pinnedPending.Projection.Thread.PendingSettle {
		t.Fatal("pinning should clear PendingSettle")
	}
	settleChange := newThreadChange(pinnedPending.Projection, domain.NewCommandID(), now.Add(3*time.Minute))
	check.NoError(t, settleWhenIdle(settleChange), "settleWhenIdle after pin")
	if settleChange.proj.Thread.SettledAt != nil || settleChange.proj.Thread.PinnedAt == nil {
		t.Fatalf("completing run after pinning should preserve pin, got pinned=%v settled=%v", settleChange.proj.Thread.PinnedAt, settleChange.proj.Thread.SettledAt)
	}

	withPending := base()
	reqID := domain.NewRuntimeRequestID()
	withPending.RuntimeRequests = []domain.RuntimeRequest{{ID: reqID, ThreadID: tid, Kind: domain.RequestKindCommand, Status: domain.RuntimeRequestPending}}
	change := newThreadChange(withPending, domain.NewCommandID(), now)
	check.NoError(t, (CommandPolicy{}).DecideThreadArchive(change, domain.ThreadArchiveCommand{BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadArchive)}), "DecideThreadArchive")
	if change.proj.RuntimeRequests[0].Status != domain.RuntimeRequestCancelled {
		t.Fatalf("expected archiving to cancel pending runtime request, got %s", change.proj.RuntimeRequests[0].Status)
	}
}

func buildProjectionBenchmarkEvents(b *testing.B, itemCount int) []domain.StoredEvent {
	b.Helper()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tid := domain.NewThreadID()
	events := make([]domain.StoredEvent, 0, itemCount*3+itemCount/10*4+2)
	var seq int64
	appendEv := func(typ domain.EventType, payload any) {
		seq++
		ev, err := domain.NewDomainEvent(typ, tid, payload, now.Add(time.Duration(seq)*time.Millisecond))
		if err != nil {
			b.Fatalf("NewDomainEvent(%s): %v", typ, err)
		}
		events = append(events, domain.StoredEvent{Sequence: seq, Event: ev})
	}

	appendEv(domain.EventThreadCreated, domain.AppThread{
		ID:                 tid,
		ProjectID:          domain.NewProjectID(),
		Title:              "Benchmark Thread",
		ProviderInstanceID: "mock",
		RuntimeMode:        domain.RuntimeModeApprovalRequired,
		InteractionMode:    domain.InteractionModeDefault,
		CreatedAt:          now,
		UpdatedAt:          now,
	})

	var activeRun domain.Run
	var activeMsgID domain.MessageID
	runOrdinal := 0
	startRun := func() {
		if activeRun.ID != "" {
			done := activeRun
			done.Status = domain.RunStatusCompleted
			ts := now.Add(time.Duration(seq+1) * time.Millisecond)
			done.CompletedAt = &ts
			appendEv(domain.EventRunUpdated, done)
		}
		runOrdinal++
		rid := domain.NewRunID()
		started := now.Add(time.Duration(seq+1) * time.Millisecond)
		activeRun = domain.Run{
			ID:          rid,
			ThreadID:    tid,
			Ordinal:     runOrdinal,
			Status:      domain.RunStatusRunning,
			RequestedAt: started,
			StartedAt:   &started,
		}
		appendEv(domain.EventRunCreated, activeRun)
		activeMsgID = domain.NewMessageID()
		appendEv(domain.EventMessageUpdated, MessageUpdatedPayload{
			Message: domain.ConversationMessage{
				ID:        activeMsgID,
				ThreadID:  tid,
				RunID:     &rid,
				Role:      domain.MessageRoleAssistant,
				Text:      "start ",
				Streaming: true,
				UpdatedAt: started,
			},
			AppendDelta: true,
		})
	}

	for i := range itemCount {
		if i%20 == 0 {
			startRun()
		}
		rid := activeRun.ID
		itemID := domain.NewTurnItemID()
		ts := now.Add(time.Duration(seq+1) * time.Millisecond)
		appendEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{
			Item: domain.TurnItem{
				ID:        itemID,
				ThreadID:  tid,
				RunID:     &rid,
				Type:      domain.TurnItemReasoning,
				Text:      "chunk 0 ",
				Streaming: true,
				Status:    domain.TurnItemStatusRunning,
				UpdatedAt: ts,
			},
		})
		appendEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{
			Item: domain.TurnItem{
				ID:        itemID,
				ThreadID:  tid,
				RunID:     &rid,
				Type:      domain.TurnItemReasoning,
				Text:      "chunk 1 ",
				Streaming: true,
				Status:    domain.TurnItemStatusRunning,
				UpdatedAt: ts,
			},
			AppendTextDelta: true,
		})
		appendEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{
			Item: domain.TurnItem{
				ID:        itemID,
				ThreadID:  tid,
				RunID:     &rid,
				Type:      domain.TurnItemReasoning,
				Text:      "chunk 2",
				Streaming: false,
				Status:    domain.TurnItemStatusCompleted,
				UpdatedAt: ts,
			},
			AppendTextDelta: true,
		})
		appendEv(domain.EventMessageUpdated, MessageUpdatedPayload{
			Message: domain.ConversationMessage{
				ID:        activeMsgID,
				ThreadID:  tid,
				RunID:     &rid,
				Role:      domain.MessageRoleAssistant,
				Text:      "delta ",
				Streaming: true,
				UpdatedAt: ts,
			},
			AppendDelta: true,
		})
	}
	return events
}

func BenchmarkApplyEvent(b *testing.B) {
	for _, n := range []int{100, 500, 2000} {
		events := buildProjectionBenchmarkEvents(b, n)
		b.Run(fmt.Sprintf("items=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				var proj domain.ThreadProjection
				for _, se := range events {
					if err := ApplyEvent(&proj, se.Event); err != nil {
						b.Fatalf("ApplyEvent: %v", err)
					}
				}
			}
		})
	}
}

func BenchmarkRebuildProjectionFromEvents(b *testing.B) {
	for _, n := range []int{100, 500, 2000} {
		events := buildProjectionBenchmarkEvents(b, n)
		b.Run(fmt.Sprintf("items=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := RebuildProjectionFromEvents(events); err != nil {
					b.Fatalf("RebuildProjectionFromEvents: %v", err)
				}
			}
		})
	}
}
