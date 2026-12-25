package orchestrator

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/testkit/check"
)

func goalTestProjection() domain.ThreadProjection {
	now := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	tid := domain.NewThreadID()
	return domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                 tid,
			ProjectID:          domain.NewProjectID(),
			Title:              "Goal test thread",
			ProviderInstanceID: "mock",
			ModelSelection:     domain.ModelSelection{InstanceID: "mock", Model: "mock-model"},
			RuntimeMode:        domain.RuntimeModeApprovalRequired,
			InteractionMode:    domain.InteractionModeDefault,
			Lineage:            domain.ThreadLineage{RootThreadID: tid},
			CreatedBy:          domain.ActorUser,
			CreationSource:     domain.CreationSourceTUI,
			CreatedAt:          now,
			UpdatedAt:          now,
		},
		UpdatedAt: now,
	}
}

func TestThreadGoalLifecycleAndEventReplay(t *testing.T) {
	t.Parallel()
	policy := CommandPolicy{}
	now := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	proj := goalTestProjection()
	tid := proj.Thread.ID

	var stored []domain.StoredEvent
	appendEvents := func(events []domain.DomainEvent) {
		for _, ev := range events {
			stored = append(stored, domain.StoredEvent{Sequence: int64(len(stored) + 1), Event: ev})
		}
	}

	initEv, err := domain.NewDomainEvent(domain.EventThreadCreated, tid, proj.Thread, now)
	check.NoError(t, err, "new thread created event")
	appendEvents([]domain.DomainEvent{initEv})

	dec, err := policy.DecideThreadGoalUpdate(proj, domain.ThreadGoalUpdateCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadGoalUpdate),
		Action:      domain.ThreadGoalActionSet,
		Criteria:    "All unit tests pass and go vet reports zero issues",
		MaxTurns:    5,
	}, now.Add(time.Minute))
	check.NoError(t, err, "set goal")
	appendEvents(dec.Events)
	proj = dec.Projection

	if !proj.Thread.Goal.IsActive() {
		t.Fatalf("expected active goal, got %+v", proj.Thread.Goal)
	}
	if proj.Thread.Goal.MaxTurns != 5 || proj.Thread.Goal.CompletedTurns != 0 {
		t.Fatalf("unexpected goal counters: %+v", proj.Thread.Goal)
	}
	if active := policy.ActiveRun(&proj); active == nil || !active.GoalContinuation {
		t.Fatalf("expected idle thread to immediately start goal continuation run, got %+v", active)
	}

	dec, err = policy.DecideThreadGoalUpdate(proj, domain.ThreadGoalUpdateCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadGoalUpdate),
		Action:      domain.ThreadGoalActionPause,
	}, now.Add(2*time.Minute))
	check.NoError(t, err, "pause goal")
	appendEvents(dec.Events)
	proj = dec.Projection
	if proj.Thread.Goal == nil || proj.Thread.Goal.Status != domain.ThreadGoalPaused {
		t.Fatalf("expected paused goal, got %+v", proj.Thread.Goal)
	}

	dec, err = policy.DecideThreadGoalUpdate(proj, domain.ThreadGoalUpdateCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadGoalUpdate),
		Action:      domain.ThreadGoalActionResume,
	}, now.Add(3*time.Minute))
	check.NoError(t, err, "resume goal")
	appendEvents(dec.Events)
	proj = dec.Projection
	if !proj.Thread.Goal.IsActive() {
		t.Fatalf("expected resumed active goal, got %+v", proj.Thread.Goal)
	}

	dec, err = policy.DecideThreadGoalUpdate(proj, domain.ThreadGoalUpdateCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadGoalUpdate),
		Action:      domain.ThreadGoalActionComplete,
		Summary:     "go test and go vet passed with zero issues",
	}, now.Add(4*time.Minute))
	check.NoError(t, err, "complete goal")
	appendEvents(dec.Events)
	proj = dec.Projection
	if proj.Thread.Goal == nil || proj.Thread.Goal.Status != domain.ThreadGoalCompleted {
		t.Fatalf("expected completed goal, got %+v", proj.Thread.Goal)
	}
	if proj.Thread.Goal.CompletedTurns != 1 {
		t.Fatalf("expected completedTurns=1 when completed during active run, got %d", proj.Thread.Goal.CompletedTurns)
	}
	if proj.Thread.Goal.Summary != "go test and go vet passed with zero issues" {
		t.Fatalf("unexpected goal summary: %q", proj.Thread.Goal.Summary)
	}

	rebuilt, err := RebuildProjectionFromEvents(stored)
	check.NoError(t, err, "rebuild projection from stored events")
	if rebuilt.Thread.Goal == nil || rebuilt.Thread.Goal.Status != domain.ThreadGoalCompleted ||
		rebuilt.Thread.Goal.Criteria != proj.Thread.Goal.Criteria || rebuilt.Thread.Goal.Summary != proj.Thread.Goal.Summary {
		t.Fatalf("rebuilt goal mismatch: got %+v, want %+v", rebuilt.Thread.Goal, proj.Thread.Goal)
	}
	shell := domain.BuildThreadShell(rebuilt)
	if shell.Goal == nil || shell.Goal.Status != domain.ThreadGoalCompleted {
		t.Fatalf("expected ThreadShell.Goal to reflect completed goal, got %+v", shell.Goal)
	}

	dec, err = policy.DecideThreadGoalUpdate(proj, domain.ThreadGoalUpdateCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadGoalUpdate),
		Action:      domain.ThreadGoalActionClear,
	}, now.Add(5*time.Minute))
	check.NoError(t, err, "clear goal")
	if dec.Projection.Thread.Goal != nil {
		t.Fatalf("expected nil goal after clear, got %+v", dec.Projection.Thread.Goal)
	}
}

func TestThreadGoalContinuationTurnCapAndCheckpointPath(t *testing.T) {
	t.Parallel()
	policy := CommandPolicy{}
	now := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	proj := goalTestProjection()
	tid := proj.Thread.ID

	dec, err := policy.DecideThreadGoalUpdate(proj, domain.ThreadGoalUpdateCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadGoalUpdate),
		Action:      domain.ThreadGoalActionSet,
		Criteria:    "All checks pass",
		MaxTurns:    2,
	}, now)
	check.NoError(t, err, "set goal")
	proj = dec.Projection

	firstRun := policy.ActiveRun(&proj)
	if firstRun == nil {
		t.Fatalf("expected first goal run to start immediately")
	}

	// Complete turn 1 via checkpoint capture path (RunStatusWaiting -> DecideCheckpointCaptureComplete).
	firstRunID := firstRun.ID
	for i := range proj.Runs {
		if proj.Runs[i].ID == firstRunID {
			proj.Runs[i].Status = domain.RunStatusWaiting
		}
	}
	change := newThreadChange(proj, domain.NewCommandID(), now.Add(time.Minute))
	cpID := domain.NewCheckpointID()
	scID := domain.NewCheckpointScopeID()
	err = policy.DecideCheckpointCaptureComplete(change, domain.CheckpointCaptureCompleteCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdCheckpointCaptureComplete),
		Checkpoint: domain.Checkpoint{
			ID:                 cpID,
			ScopeID:            scID,
			ThreadID:           tid,
			RunID:              &firstRunID,
			OrdinalWithinScope: 1,
			Status:             domain.CheckpointStatusReady,
		},
	})
	check.NoError(t, err, "complete turn 1 via checkpoint")
	proj = *change.proj

	if proj.Thread.Goal == nil || proj.Thread.Goal.CompletedTurns != 1 || proj.Thread.Goal.Status != domain.ThreadGoalActive {
		t.Fatalf("expected active goal at 1/2 after turn 1, got %+v", proj.Thread.Goal)
	}
	secondRun := policy.ActiveRun(&proj)
	if secondRun == nil || secondRun.ID == firstRunID || !secondRun.GoalContinuation {
		t.Fatalf("expected second goal continuation run to start automatically, got %+v", secondRun)
	}
	prompt, ok := proj.RunPrompt(*secondRun)
	if !ok || !strings.Contains(prompt.Text, "All checks pass") || !strings.Contains(prompt.Text, "xo_goal") {
		t.Fatalf("expected goal prompt with criteria and xo_goal instructions, got %q", prompt.Text)
	}

	// Complete turn 2 via concludeRun -> hits turn cap (2/2) and pauses with notice.
	change2 := newThreadChange(proj, domain.NewCommandID(), now.Add(2*time.Minute))
	err = policy.concludeRun(change2, secondRun.ID, runOutcome{status: domain.RunStatusCompleted})
	check.NoError(t, err, "conclude turn 2")
	proj = *change2.proj

	if proj.Thread.Goal == nil || proj.Thread.Goal.Status != domain.ThreadGoalPaused || proj.Thread.Goal.CompletedTurns != 2 {
		t.Fatalf("expected goal paused at turn cap 2/2, got %+v", proj.Thread.Goal)
	}
	if active := policy.ActiveRun(&proj); active != nil {
		t.Fatalf("expected no active run after turn cap pause, got %+v", active)
	}
	hasCapNotice := slices.ContainsFunc(proj.TurnItems, func(it domain.TurnItem) bool {
		return it.Type == domain.TurnItemSystemNotice && strings.Contains(it.Text, "turn cap (2/2)")
	})
	if !hasCapNotice {
		t.Fatalf("expected warning system notice about turn cap, got items: %+v", proj.TurnItems)
	}

	// Resuming after hitting the cap extends MaxTurns and starts the next turn.
	resumed, err := policy.DecideThreadGoalUpdate(proj, domain.ThreadGoalUpdateCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadGoalUpdate),
		Action:      domain.ThreadGoalActionResume,
	}, now.Add(3*time.Minute))
	check.NoError(t, err, "resume after cap")
	if resumed.Projection.Thread.Goal.MaxTurns <= 2 || !resumed.Projection.Thread.Goal.IsActive() {
		t.Fatalf("expected resumed goal to extend turn cap, got %+v", resumed.Projection.Thread.Goal)
	}
	if active := policy.ActiveRun(&resumed.Projection); active == nil || !active.GoalContinuation {
		t.Fatalf("expected resumed goal to start next turn, got %+v", active)
	}
}

func TestThreadGoalPausesOnFailureInterruptAndStop(t *testing.T) {
	t.Parallel()
	policy := CommandPolicy{}
	caps := mock.DefaultCapabilities()
	now := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)

	startWithGoal := func() (domain.ThreadProjection, domain.RunID) {
		proj := goalTestProjection()
		dec, err := policy.DecideThreadGoalUpdate(proj, domain.ThreadGoalUpdateCommand{
			BaseCommand: domain.NewBaseCommand(proj.Thread.ID, domain.CmdThreadGoalUpdate),
			Action:      domain.ThreadGoalActionSet,
			Criteria:    "Keep going until green",
		}, now)
		check.NoError(t, err, "set goal")
		active := policy.ActiveRun(&dec.Projection)
		if active == nil {
			t.Fatalf("expected active goal run")
		}
		return dec.Projection, active.ID
	}

	t.Run("provider failure pauses goal", func(t *testing.T) {
		proj, runID := startWithGoal()
		change := newThreadChange(proj, domain.NewCommandID(), now.Add(time.Minute))
		err := policy.concludeRun(change, runID, runOutcome{
			status:  domain.RunStatusFailed,
			reason:  "rate limit exceeded",
			failure: &domain.ProviderFailure{Class: domain.FailureClassProviderError, Message: "rate limit exceeded"},
		})
		check.NoError(t, err, "conclude failed run")
		if change.proj.Thread.Goal == nil || change.proj.Thread.Goal.Status != domain.ThreadGoalPaused {
			t.Fatalf("expected paused goal on failure, got %+v", change.proj.Thread.Goal)
		}
		if policy.ActiveRun(change.proj) != nil {
			t.Fatalf("expected no continuation after failure")
		}
	})

	t.Run("manual interrupt pauses goal", func(t *testing.T) {
		proj, runID := startWithGoal()
		change := newThreadChange(proj, domain.NewCommandID(), now.Add(time.Minute))
		err := policy.DecideRunInterrupt(change, domain.RunInterruptCommand{
			BaseCommand: domain.NewBaseCommand(proj.Thread.ID, domain.CmdRunInterrupt),
			RunID:       runID,
			Reason:      "User hit esc",
		}, caps)
		check.NoError(t, err, "interrupt run")
		if change.proj.Thread.Goal == nil || change.proj.Thread.Goal.Status != domain.ThreadGoalPaused {
			t.Fatalf("expected paused goal on interrupt, got %+v", change.proj.Thread.Goal)
		}
	})

	t.Run("thread stop pauses goal", func(t *testing.T) {
		proj, _ := startWithGoal()
		change := newThreadChange(proj, domain.NewCommandID(), now.Add(time.Minute))
		err := policy.DecideThreadStop(change, domain.ThreadStopCommand{
			BaseCommand: domain.NewBaseCommand(proj.Thread.ID, domain.CmdThreadStop),
			Reason:      "Stop all work",
		})
		check.NoError(t, err, "stop thread")
		if change.proj.Thread.Goal == nil || change.proj.Thread.Goal.Status != domain.ThreadGoalPaused {
			t.Fatalf("expected paused goal on thread stop, got %+v", change.proj.Thread.Goal)
		}
	})
}

func TestThreadGoalYieldsToUserQueuedMessagesAndPendingRequests(t *testing.T) {
	t.Parallel()
	policy := CommandPolicy{}
	now := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)

	t.Run("user queued message runs before goal continuation", func(t *testing.T) {
		proj := goalTestProjection()
		dec, err := policy.DecideThreadGoalUpdate(proj, domain.ThreadGoalUpdateCommand{
			BaseCommand: domain.NewBaseCommand(proj.Thread.ID, domain.CmdThreadGoalUpdate),
			Action:      domain.ThreadGoalActionSet,
			Criteria:    "Fix all bugs",
		}, now)
		check.NoError(t, err, "set goal")
		proj = dec.Projection
		firstRun := policy.ActiveRun(&proj)

		// Enqueue a user message while run 1 is active.
		changeQ := newThreadChange(proj, domain.NewCommandID(), now.Add(10*time.Second))
		userMsgID := domain.NewMessageID()
		userRunID, err := policy.enqueueMessage(changeQ, queuedMessage{
			model: proj.Thread.ModelSelection,
			message: domain.ConversationMessage{
				ID:             userMsgID,
				Text:           "Please check edge case X first",
				CreatedBy:      domain.ActorUser,
				CreationSource: domain.CreationSourceTUI,
			},
		})
		check.NoError(t, err, "enqueue user message")
		proj = *changeQ.proj

		// Complete run 1 -> user queued message must start, NOT a goal continuation.
		changeC := newThreadChange(proj, domain.NewCommandID(), now.Add(20*time.Second))
		err = policy.concludeRun(changeC, firstRun.ID, runOutcome{status: domain.RunStatusCompleted})
		check.NoError(t, err, "conclude run 1")
		nextActive := policy.ActiveRun(changeC.proj)
		if nextActive == nil || nextActive.ID != userRunID || nextActive.GoalContinuation {
			t.Fatalf("expected user queued run %s to start before goal continuation, got %+v", userRunID, nextActive)
		}
	})

	t.Run("pending runtime request prevents goal continuation", func(t *testing.T) {
		proj := goalTestProjection()
		dec, err := policy.DecideThreadGoalUpdate(proj, domain.ThreadGoalUpdateCommand{
			BaseCommand: domain.NewBaseCommand(proj.Thread.ID, domain.CmdThreadGoalUpdate),
			Action:      domain.ThreadGoalActionSet,
			Criteria:    "Fix all bugs",
		}, now)
		check.NoError(t, err, "set goal")
		proj = dec.Projection
		firstRun := policy.ActiveRun(&proj)
		proj.RuntimeRequests = append(proj.RuntimeRequests, domain.RuntimeRequest{
			ID:       domain.NewRuntimeRequestID(),
			ThreadID: proj.Thread.ID,
			Kind:     domain.RequestKindCommand,
			Status:   domain.RuntimeRequestPending,
		})

		changeC := newThreadChange(proj, domain.NewCommandID(), now.Add(20*time.Second))
		err = policy.concludeRun(changeC, firstRun.ID, runOutcome{status: domain.RunStatusCompleted})
		check.NoError(t, err, "conclude run 1 with pending request")
		if active := policy.ActiveRun(changeC.proj); active != nil {
			t.Fatalf("expected no goal continuation while runtime request is pending, got %+v", active)
		}
	})
}

func TestThreadGoalBlocksAutoSettlement(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 4, 10, 10, 0, 0, 0, time.UTC)
	proj := goalTestProjection()
	cmd := domain.ThreadAutoSettleCommand{
		BaseCommand:    domain.NewBaseCommand(proj.Thread.ID, domain.CmdThreadAutoSettle),
		InactivityDays: 1,
	}

	if !EvaluateAutoSettlement(proj, cmd, now) {
		t.Fatalf("expected idle thread without goal to be eligible for auto-settlement")
	}

	proj.Thread.Goal = &domain.ThreadGoal{
		Criteria:  "Ship feature",
		Status:    domain.ThreadGoalActive,
		MaxTurns:  10,
		UpdatedAt: now.Add(-48 * time.Hour),
	}
	if EvaluateAutoSettlement(proj, cmd, now) {
		t.Fatalf("expected active goal to block auto-settlement")
	}

	proj.Thread.Goal.Status = domain.ThreadGoalPaused
	if !EvaluateAutoSettlement(proj, cmd, now) {
		t.Fatalf("expected paused goal not to block auto-settlement")
	}

	proj.Thread.Goal.Status = domain.ThreadGoalCompleted
	if !EvaluateAutoSettlement(proj, cmd, now) {
		t.Fatalf("expected completed goal not to block auto-settlement")
	}
}
