package orchestrator

import (
	"errors"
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

func TestCancelResumeDropsOnlyTheUsageLimitRetry(t *testing.T) {
	t.Parallel()
	policy := CommandPolicy{}
	now := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	resetAt := now.Add(time.Hour)
	failed := domain.RunID("run_failed")
	proj := goalTestProjection()
	proj.Thread.Goal = &domain.ThreadGoal{Criteria: "ship", Status: domain.ThreadGoalActive, MaxTurns: 5}
	proj.Runs = []domain.Run{
		{ID: failed, ThreadID: proj.Thread.ID, Ordinal: 1, Status: domain.RunStatusFailed, CompletedAt: &now},
		{ID: "run_queued", ThreadID: proj.Thread.ID, Ordinal: 2, Status: domain.RunStatusQueued},
	}
	proj.TurnItems = []domain.TurnItem{{
		ID: "itm_err", Type: domain.TurnItemError, RunID: &failed,
		Failure: &domain.ProviderFailure{Class: domain.FailureClassUsageLimit, Message: "usage limit reached", ResetAt: &resetAt},
	}}

	change := newThreadChange(proj, domain.NewCommandID(), now.Add(time.Minute))
	check.NoError(t, policy.DecideThreadResumeCancel(change), "cancel resume")

	if _, _, pending := change.proj.UsageLimitRetry(); pending {
		t.Fatal("usage limit retry is still pending")
	}
	if queued := findRun(change.proj, "run_queued"); queued.QueueHeld {
		t.Fatal("cancel-resume held the queue")
	}
	if goal := change.proj.Thread.Goal; goal.Status != domain.ThreadGoalActive {
		t.Fatalf("cancel-resume changed the goal to %s", goal.Status)
	}
	if len(change.effects) != 0 {
		t.Fatalf("cancel-resume requested effects: %+v", change.effects)
	}
	if err := policy.DecideThreadResumeCancel(change); !errors.Is(err, ErrCommandRejected) {
		t.Fatalf("second cancel-resume = %v, want ErrCommandRejected", err)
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

	t.Run("provider failure pauses goal and resume or set restarts turn", func(t *testing.T) {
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
		if !queueIsHeld(change.proj) {
			t.Fatalf("expected queue to be held after failure")
		}

		resumed, err := policy.DecideThreadGoalUpdate(*change.proj, domain.ThreadGoalUpdateCommand{
			BaseCommand: domain.NewBaseCommand(proj.Thread.ID, domain.CmdThreadGoalUpdate),
			Action:      domain.ThreadGoalActionResume,
		}, now.Add(2*time.Minute))
		check.NoError(t, err, "resume goal after failure")
		if !resumed.Projection.Thread.Goal.IsActive() {
			t.Fatalf("expected active goal after resume, got %+v", resumed.Projection.Thread.Goal)
		}
		nextRun := policy.ActiveRun(&resumed.Projection)
		if nextRun == nil || nextRun.ID == runID || !nextRun.GoalContinuation {
			t.Fatalf("expected resumed goal after failure to start a new goal continuation run, got %+v", nextRun)
		}

		restarted, err := policy.DecideThreadGoalUpdate(*change.proj, domain.ThreadGoalUpdateCommand{
			BaseCommand: domain.NewBaseCommand(proj.Thread.ID, domain.CmdThreadGoalUpdate),
			Action:      domain.ThreadGoalActionSet,
			Criteria:    "New criteria after failure",
		}, now.Add(2*time.Minute))
		check.NoError(t, err, "set new goal after failure")
		setRun := policy.ActiveRun(&restarted.Projection)
		if setRun == nil || setRun.ID == runID || !setRun.GoalContinuation {
			t.Fatalf("expected new goal set after failure to start a goal continuation run, got %+v", setRun)
		}
	})

	t.Run("manual interrupt pauses goal and resume restarts after settle", func(t *testing.T) {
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

		whileStopping, err := policy.DecideThreadGoalUpdate(*change.proj, domain.ThreadGoalUpdateCommand{
			BaseCommand: domain.NewBaseCommand(proj.Thread.ID, domain.CmdThreadGoalUpdate),
			Action:      domain.ThreadGoalActionResume,
		}, now.Add(90*time.Second))
		check.NoError(t, err, "resume while interrupt is still settling")
		if len(whileStopping.Projection.Runs) != len(change.proj.Runs) {
			t.Fatalf("expected resume to defer while interrupted run is still active")
		}

		settleChange := newThreadChange(*change.proj, domain.NewCommandID(), now.Add(2*time.Minute))
		err = policy.concludeRun(settleChange, runID, runOutcome{status: domain.RunStatusInterrupted, reason: "User hit esc"})
		check.NoError(t, err, "conclude interrupted run")

		resumed, err := policy.DecideThreadGoalUpdate(*settleChange.proj, domain.ThreadGoalUpdateCommand{
			BaseCommand: domain.NewBaseCommand(proj.Thread.ID, domain.CmdThreadGoalUpdate),
			Action:      domain.ThreadGoalActionResume,
		}, now.Add(3*time.Minute))
		check.NoError(t, err, "resume goal after interrupt")
		nextRun := policy.ActiveRun(&resumed.Projection)
		if nextRun == nil || nextRun.ID == runID || !nextRun.GoalContinuation {
			t.Fatalf("expected resumed goal after interrupt to start a new goal continuation run, got %+v", nextRun)
		}
	})

	t.Run("thread stop pauses goal and resume restarts after settle", func(t *testing.T) {
		proj, runID := startWithGoal()
		change := newThreadChange(proj, domain.NewCommandID(), now.Add(time.Minute))
		err := policy.DecideThreadStop(change, domain.ThreadStopCommand{
			BaseCommand: domain.NewBaseCommand(proj.Thread.ID, domain.CmdThreadStop),
			Reason:      "Stop all work",
		})
		check.NoError(t, err, "stop thread")
		if change.proj.Thread.Goal == nil || change.proj.Thread.Goal.Status != domain.ThreadGoalPaused {
			t.Fatalf("expected paused goal on thread stop, got %+v", change.proj.Thread.Goal)
		}

		settleChange := newThreadChange(*change.proj, domain.NewCommandID(), now.Add(2*time.Minute))
		err = policy.concludeRun(settleChange, runID, runOutcome{status: domain.RunStatusInterrupted, reason: "Stop all work"})
		check.NoError(t, err, "conclude stopped run")

		resumed, err := policy.DecideThreadGoalUpdate(*settleChange.proj, domain.ThreadGoalUpdateCommand{
			BaseCommand: domain.NewBaseCommand(proj.Thread.ID, domain.CmdThreadGoalUpdate),
			Action:      domain.ThreadGoalActionResume,
		}, now.Add(3*time.Minute))
		check.NoError(t, err, "resume goal after stop")
		nextRun := policy.ActiveRun(&resumed.Projection)
		if nextRun == nil || nextRun.ID == runID || !nextRun.GoalContinuation {
			t.Fatalf("expected resumed goal after stop to start a new goal continuation run, got %+v", nextRun)
		}

		heldChange := newThreadChange(*settleChange.proj, domain.NewCommandID(), now.Add(2*time.Minute+30*time.Second))
		_, err = appendQueuedRun(heldChange, queuedMessage{
			model: proj.Thread.ModelSelection,
			message: domain.ConversationMessage{
				ID:             domain.NewMessageID(),
				Text:           "User queued message",
				CreatedBy:      domain.ActorUser,
				CreationSource: domain.CreationSourceTUI,
			},
		}, true)
		check.NoError(t, err, "enqueue held user run")
		deferred, err := policy.DecideThreadGoalUpdate(*heldChange.proj, domain.ThreadGoalUpdateCommand{
			BaseCommand: domain.NewBaseCommand(proj.Thread.ID, domain.CmdThreadGoalUpdate),
			Action:      domain.ThreadGoalActionResume,
		}, now.Add(3*time.Minute))
		check.NoError(t, err, "resume goal with queued user run")
		if active := policy.ActiveRun(&deferred.Projection); active != nil {
			t.Fatalf("expected resume to defer while user queued run exists, got %+v", active)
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

		changeC := newThreadChange(proj, domain.NewCommandID(), now.Add(20*time.Second))
		err = policy.concludeRun(changeC, firstRun.ID, runOutcome{status: domain.RunStatusCompleted})
		check.NoError(t, err, "conclude run 1")
		nextActive := policy.ActiveRun(changeC.proj)
		if nextActive == nil || nextActive.ID != userRunID || nextActive.GoalContinuation {
			t.Fatalf("expected user queued run %s to start before goal continuation, got %+v", userRunID, nextActive)
		}
		paused, err := policy.DecideThreadGoalUpdate(*changeC.proj, domain.ThreadGoalUpdateCommand{
			BaseCommand: domain.NewBaseCommand(proj.Thread.ID, domain.CmdThreadGoalUpdate),
			Action:      domain.ThreadGoalActionPause,
		}, now.Add(time.Minute))
		check.NoError(t, err, "pause during a user turn")
		if _, stopping := paused.Projection.StopRequest(userRunID); stopping {
			t.Fatal("pausing the goal should leave the user's own turn running")
		}
	})

	t.Run("pending runtime request blocks then resumes goal on resolution", func(t *testing.T) {
		caps := mock.DefaultCapabilities()
		proj := goalTestProjection()
		dec, err := policy.DecideThreadGoalUpdate(proj, domain.ThreadGoalUpdateCommand{
			BaseCommand: domain.NewBaseCommand(proj.Thread.ID, domain.CmdThreadGoalUpdate),
			Action:      domain.ThreadGoalActionSet,
			Criteria:    "Fix all bugs",
		}, now)
		check.NoError(t, err, "set goal")
		proj = dec.Projection
		firstRun := policy.ActiveRun(&proj)
		reqID := domain.NewRuntimeRequestID()
		proj.RuntimeRequests = append(proj.RuntimeRequests, domain.RuntimeRequest{
			ID:       reqID,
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

		decision := domain.ApprovalAccept
		changeR := newThreadChange(*changeC.proj, domain.NewCommandID(), now.Add(30*time.Second))
		err = policy.DecideRuntimeRequestRespond(changeR, domain.RuntimeRequestRespondCommand{
			BaseCommand: domain.NewBaseCommand(proj.Thread.ID, domain.CmdRuntimeRequestRespond),
			RequestID:   reqID,
			Decision:    &decision,
		}, caps)
		check.NoError(t, err, "resolve runtime request")
		resumedRun := policy.ActiveRun(changeR.proj)
		if resumedRun == nil || resumedRun.ID == firstRun.ID || !resumedRun.GoalContinuation {
			t.Fatalf("expected goal continuation to resume once runtime request resolved, got %+v", resumedRun)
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

func TestThreadGoalRejectsInvalidStateTransitions(t *testing.T) {
	t.Parallel()
	policy := CommandPolicy{}
	now := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)

	makeWithStatus := func(status domain.ThreadGoalStatus) domain.ThreadProjection {
		proj := goalTestProjection()
		proj.Thread.Goal = &domain.ThreadGoal{
			Criteria:  "All checks pass",
			Status:    status,
			MaxTurns:  5,
			UpdatedAt: now,
		}
		return proj
	}

	cases := []struct {
		name   string
		status domain.ThreadGoalStatus
		action domain.ThreadGoalAction
	}{
		{name: "complete paused goal", status: domain.ThreadGoalPaused, action: domain.ThreadGoalActionComplete},
		{name: "complete stopped goal", status: domain.ThreadGoalStopped, action: domain.ThreadGoalActionComplete},
		{name: "block paused goal", status: domain.ThreadGoalPaused, action: domain.ThreadGoalActionBlock},
		{name: "block completed goal", status: domain.ThreadGoalCompleted, action: domain.ThreadGoalActionBlock},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			proj := makeWithStatus(tc.status)
			_, err := policy.DecideThreadGoalUpdate(proj, domain.ThreadGoalUpdateCommand{
				BaseCommand: domain.NewBaseCommand(proj.Thread.ID, domain.CmdThreadGoalUpdate),
				Action:      tc.action,
				Summary:     "summary",
			}, now.Add(time.Minute))
			if !errors.Is(err, ErrCommandRejected) {
				t.Fatalf("expected ErrCommandRejected for %s, got %v", tc.name, err)
			}
		})
	}
}

func TestThreadGoalResumesWhenNonRunBlockersClear(t *testing.T) {
	t.Parallel()
	policy := CommandPolicy{}
	now := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)

	idleWithActiveGoal := func() domain.ThreadProjection {
		proj := goalTestProjection()
		proj.Thread.Goal = &domain.ThreadGoal{
			Criteria:  "Ship cleanly",
			Status:    domain.ThreadGoalActive,
			MaxTurns:  5,
			UpdatedAt: now,
		}
		return proj
	}

	t.Run("background wait cleared resumes goal", func(t *testing.T) {
		proj := idleWithActiveGoal()
		proj.Thread.BackgroundWaits = []domain.BackgroundWaitTask{{TaskID: "bg-1", Awaited: true}}
		change := newThreadChange(proj, domain.NewCommandID(), now.Add(time.Minute))
		check.NoError(t, endBackgroundWaits(change, "", []string{"bg-1"}), "end background wait")
		active := policy.ActiveRun(change.proj)
		if active == nil || !active.GoalContinuation {
			t.Fatalf("expected goal continuation after background wait cleared, got %+v", active)
		}
	})

	t.Run("native subagent completion resumes goal", func(t *testing.T) {
		proj := idleWithActiveGoal()
		runID := domain.NewRunID()
		subID := domain.NewNodeID()
		proj.Runs = []domain.Run{{
			ID:          runID,
			ThreadID:    proj.Thread.ID,
			Ordinal:     1,
			Status:      domain.RunStatusCompleted,
			RequestedAt: now,
			CompletedAt: &now,
		}}
		proj.Subagents = []domain.Subagent{{
			ID:        subID,
			ThreadID:  proj.Thread.ID,
			RunID:     &runID,
			Origin:    domain.SubagentOriginProviderNative,
			Status:    domain.SubagentStatusRunning,
			StartedAt: &now,
			UpdatedAt: now,
		}}
		change := newThreadChange(proj, domain.NewCommandID(), now.Add(time.Minute))
		err := recordNativeSubagent(change, domain.Subagent{
			ID:     subID,
			RunID:  &runID,
			Status: domain.SubagentStatusCompleted,
		})
		check.NoError(t, err, "complete native subagent")
		active := policy.ActiveRun(change.proj)
		if active == nil || !active.GoalContinuation {
			t.Fatalf("expected goal continuation after native subagent finished, got %+v", active)
		}
	})

	t.Run("rollback completion resumes goal", func(t *testing.T) {
		proj := idleWithActiveGoal()
		reqID := domain.NewCommandID()
		cpID := domain.NewCheckpointID()
		scID := domain.NewCheckpointScopeID()
		proj.Thread.RollbackRequestID = &reqID
		proj.Checkpoints = []domain.Checkpoint{{
			ID:                 cpID,
			ScopeID:            scID,
			ThreadID:           proj.Thread.ID,
			OrdinalWithinScope: 1,
			Status:             domain.CheckpointStatusReady,
		}}
		change := newThreadChange(proj, domain.NewCommandID(), now.Add(time.Minute))
		err := policy.DecideCheckpointRollbackComplete(change, domain.CheckpointRollbackCompleteCommand{
			BaseCommand:  domain.NewBaseCommand(proj.Thread.ID, domain.CmdCheckpointRollbackComplete),
			RequestID:    reqID,
			ScopeID:      scID,
			CheckpointID: cpID,
		}, 4000)
		check.NoError(t, err, "complete rollback")
		active := policy.ActiveRun(change.proj)
		if active == nil || !active.GoalContinuation {
			t.Fatalf("expected goal continuation after rollback completed, got %+v", active)
		}
	})

	t.Run("worktree handoff without continuation prompt resumes goal", func(t *testing.T) {
		proj := goalTestProjection()
		dec, err := policy.DecideThreadGoalUpdate(proj, domain.ThreadGoalUpdateCommand{
			BaseCommand: domain.NewBaseCommand(proj.Thread.ID, domain.CmdThreadGoalUpdate),
			Action:      domain.ThreadGoalActionSet,
			Criteria:    "Continue in worktree",
		}, now)
		check.NoError(t, err, "set goal")
		firstRun := policy.ActiveRun(&dec.Projection)
		change := newThreadChange(dec.Projection, domain.NewCommandID(), now.Add(time.Minute))
		_, err = policy.DecideWorktreeHandoff(change, threadWorkspace{
			branch:       "xocode/wt",
			worktreePath: "/tmp/wt",
			owned:        true,
		}, "")
		check.NoError(t, err, "handoff worktree")
		active := policy.ActiveRun(change.proj)
		if active == nil || active.ID == firstRun.ID || !active.GoalContinuation {
			t.Fatalf("expected goal continuation after worktree handoff, got %+v", active)
		}
	})

	t.Run("cancelling blocking queued run resumes goal", func(t *testing.T) {
		proj := idleWithActiveGoal()
		changeQ := newThreadChange(proj, domain.NewCommandID(), now.Add(10*time.Second))
		qID, err := appendQueuedRun(changeQ, queuedMessage{
			model: proj.Thread.ModelSelection,
			message: domain.ConversationMessage{
				ID:             domain.NewMessageID(),
				Text:           "User queued prompt",
				CreatedBy:      domain.ActorUser,
				CreationSource: domain.CreationSourceTUI,
			},
		}, false)
		check.NoError(t, err, "append queued run")
		cancelled, err := policy.DecideQueuedRunCancel(*changeQ.proj, domain.QueuedRunCancelCommand{
			BaseCommand: domain.NewBaseCommand(proj.Thread.ID, domain.CmdQueuedRunCancel),
			RunID:       qID,
		}, now.Add(20*time.Second))
		check.NoError(t, err, "cancel queued run")
		active := policy.ActiveRun(&cancelled.Projection)
		if active == nil || !active.GoalContinuation {
			t.Fatalf("expected goal continuation after cancelling blocking queued run, got %+v", active)
		}
	})
}

func TestThreadGoalBlocksManualSettleAndPausesOnArchive(t *testing.T) {
	t.Parallel()
	policy := CommandPolicy{}
	now := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)

	proj := goalTestProjection()
	proj.Thread.Goal = &domain.ThreadGoal{
		Criteria:  "Complete task",
		Status:    domain.ThreadGoalActive,
		MaxTurns:  5,
		UpdatedAt: now,
	}

	_, err := policy.DecideThreadSettleSet(proj, domain.ThreadSettleSetCommand{
		BaseCommand: domain.NewBaseCommand(proj.Thread.ID, domain.CmdThreadSettleSet),
		Settled:     true,
	}, now.Add(time.Minute))
	if !errors.Is(err, ErrActiveRunInProgress) {
		t.Fatalf("expected ErrActiveRunInProgress when settling thread with active goal, got %v", err)
	}

	archiveChange := newThreadChange(proj, domain.NewCommandID(), now.Add(2*time.Minute))
	err = policy.DecideThreadArchive(archiveChange, domain.ThreadArchiveCommand{
		BaseCommand: domain.NewBaseCommand(proj.Thread.ID, domain.CmdThreadArchive),
	})
	check.NoError(t, err, "archive thread with active goal")
	if archiveChange.proj.Thread.ArchivedAt == nil {
		t.Fatalf("expected thread to be archived")
	}
	if archiveChange.proj.Thread.Goal == nil || archiveChange.proj.Thread.Goal.Status != domain.ThreadGoalPaused {
		t.Fatalf("expected active goal to pause on archive, got %+v", archiveChange.proj.Thread.Goal)
	}
}
