package orchestrator

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/mock"
)

func TestCommandPolicyModeAndRollbackValidation(t *testing.T) {
	t.Parallel()
	policy := CommandPolicy{}
	caps := mock.DefaultCapabilities()

	// Restricted capabilities: only approval-required and default interaction mode; no rollback.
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
	if err := policy.ValidateRuntimeMode(domain.RuntimeModeApprovalRequired, "restricted", restricted); err != nil {
		t.Fatalf("unexpected error for supported runtime mode: %v", err)
	}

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
	if err != nil {
		t.Fatalf("unexpected error resolving dispatch during waiting: %v", err)
	}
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
		if err := ApplyEvent(&p1, ev); err != nil {
			t.Fatalf("ApplyEvent p1 failed: %v", err)
		}
		if err := ApplyEvent(&p2, ev); err != nil {
			t.Fatalf("ApplyEvent p2 failed: %v", err)
		}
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
		if err != nil {
			t.Fatalf("NewDomainEvent: %v", err)
		}
		return ev
	}
	thought := domain.TurnItem{ID: domain.NewTurnItemID(), Type: domain.TurnItemReasoning, ThreadID: tid, Status: domain.TurnItemStatusRunning}
	finished := thought
	finished.Status = domain.TurnItemStatusCompleted
	finished.CompletedAt = &later
	command := domain.TurnItem{ID: domain.NewTurnItemID(), Type: domain.TurnItemCommandExecution, ThreadID: tid, StartedAt: &reported}

	var proj domain.ThreadProjection
	for _, ev := range []domain.DomainEvent{update(thought, first), update(finished, later), update(command, later)} {
		if err := ApplyEvent(&proj, ev); err != nil {
			t.Fatalf("ApplyEvent: %v", err)
		}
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
		if err != nil {
			t.Fatalf("NewDomainEvent: %v", err)
		}
		if err := ApplyEvent(&proj, ev); err != nil {
			t.Fatalf("ApplyEvent: %v", err)
		}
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
	rid := domain.NewRunID()
	itemA := domain.NewTurnItemID()
	itemB := domain.NewTurnItemID()

	var proj domain.ThreadProjection
	events := []domain.DomainEvent{}
	appendEv := func(typ domain.EventType, payload any, at time.Time) {
		ev, err := domain.NewDomainEvent(typ, tid, payload, at)
		if err != nil {
			t.Fatalf("NewDomainEvent: %v", err)
		}
		events = append(events, ev)
	}
	appendEv(domain.EventRunCreated, domain.Run{
		ID: rid, ThreadID: tid, Ordinal: 1, Status: domain.RunStatusRunning, RequestedAt: now,
	}, now)
	appendEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{
		Item: domain.TurnItem{ID: itemA, ThreadID: tid, RunID: &rid, Type: domain.TurnItemCommandExecution, Output: "line 1\n", Status: domain.TurnItemStatusRunning},
	}, now.Add(time.Second))
	appendEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{
		Item: domain.TurnItem{ID: itemB, ThreadID: tid, RunID: &rid, Type: domain.TurnItemReasoning, Text: "step 1 ", Status: domain.TurnItemStatusRunning},
	}, now.Add(2*time.Second))
	appendEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{
		Item:              domain.TurnItem{ID: itemA, ThreadID: tid, RunID: &rid, Type: domain.TurnItemCommandExecution, Output: "line 2\n", Status: domain.TurnItemStatusRunning},
		AppendOutputDelta: true,
	}, now.Add(3*time.Second))
	appendEv(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{
		Item:            domain.TurnItem{ID: itemB, ThreadID: tid, RunID: &rid, Type: domain.TurnItemReasoning, Text: "step 2", Status: domain.TurnItemStatusCompleted},
		AppendTextDelta: true,
	}, now.Add(4*time.Second))

	for i, ev := range events {
		if err := ApplyEvent(&proj, ev); err != nil {
			t.Fatalf("ApplyEvent[%d]: %v", i, err)
		}
		rebuilt := CloneProjection(proj)
		RebuildVisibleTurnItems(&rebuilt)
		if !reflect.DeepEqual(proj.VisibleTurnItems, rebuilt.VisibleTurnItems) {
			t.Fatalf("after event %d, VisibleTurnItems diverged from RebuildVisibleTurnItems:\ngot:  %+v\nwant: %+v", i, proj.VisibleTurnItems, rebuilt.VisibleTurnItems)
		}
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
	if err != nil {
		t.Fatalf("RebuildProjectionFromEvents: %v", err)
	}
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
