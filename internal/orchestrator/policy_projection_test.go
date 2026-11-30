package orchestrator

import (
	"errors"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/mock"
)

func TestCommandPolicyModeAndRollbackValidation(t *testing.T) {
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
