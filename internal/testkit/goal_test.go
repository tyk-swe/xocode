package testkit

import (
	"context"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider/mock"
)

func TestScenario_PausingOrClearingAGoalStopsItsActiveTurn(t *testing.T) {
	t.Parallel()
	for _, action := range []domain.ThreadGoalAction{domain.ThreadGoalActionPause, domain.ThreadGoalActionClear} {
		t.Run(string(action), func(t *testing.T) {
			t.Parallel()
			h := NewScenarioHarness(t)
			id := h.CreateThread("Goal control").Thread.ID
			h.Mock.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
			_, err := h.Engine.Dispatch(t.Context(), domain.ThreadGoalUpdateCommand{
				BaseCommand: domain.NewBaseCommand(id, domain.CmdThreadGoalUpdate),
				Action:      domain.ThreadGoalActionSet,
				Criteria:    "Check the build",
			})
			if err != nil {
				t.Fatal(err)
			}
			started := h.WaitFor(id, "autonomous turn running", func(p domain.ThreadProjection) bool {
				return len(p.Runs) == 1 && p.Runs[0].Status == domain.RunStatusRunning
			})
			var followUp domain.RunID
			if action == domain.ThreadGoalActionPause {
				followUp = *h.Send(id, "Review the result", func(c *domain.MessageDispatchCommand) {
					c.ExplicitQueue = true
					c.CreatedBy = domain.ActorUser
				}).RunID
			}
			_, err = h.Engine.Dispatch(t.Context(), domain.ThreadGoalUpdateCommand{
				BaseCommand: domain.NewBaseCommand(id, domain.CmdThreadGoalUpdate),
				Action:      action,
			})
			if err != nil {
				t.Fatal(err)
			}
			if run := h.WaitForRun(id, started.Runs[0].ID); run.Status != domain.RunStatusInterrupted || len(h.Mock.InterruptCalls()) != 1 {
				t.Fatalf("goal turn ended as %s with %d provider interrupts", run.Status, len(h.Mock.InterruptCalls()))
			}
			if action == domain.ThreadGoalActionClear {
				followUp = *h.Send(id, "Result from a delegated task", func(c *domain.MessageDispatchCommand) {
					c.CreatedBy = domain.ActorAgent
				}).RunID
			}
			if run := h.WaitForRun(id, followUp); run.Status != domain.RunStatusCompleted {
				t.Fatalf("follow-up ended as %s", run.Status)
			}
		})
	}
}

func TestScenario_ThreadGoalAutonomousLoopAndRestartPersistence(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)

	thread := h.CreateThread("Autonomous goal thread")
	tid := thread.Thread.ID

	h.Mock.EnqueueScript(mock.TurnScript{
		TextDeltas:   []string{"Ran tests, fixing one failure."},
		DelayPerStep: 5 * time.Millisecond,
	})
	h.Mock.EnqueueScript(mock.TurnScript{
		TextDeltas:   []string{"Fixed failure, re-running tests."},
		DelayPerStep: 5 * time.Millisecond,
	})

	_, err := h.Engine.Dispatch(context.Background(), domain.ThreadGoalUpdateCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadGoalUpdate),
		Action:      domain.ThreadGoalActionSet,
		Criteria:    "All unit tests pass",
		MaxTurns:    2,
	})
	if err != nil {
		t.Fatalf("dispatch set goal: %v", err)
	}

	proj := h.WaitFor(tid, "goal completes 2 autonomous turns and pauses at cap", func(p domain.ThreadProjection) bool {
		return p.Thread.Goal != nil &&
			p.Thread.Goal.Status == domain.ThreadGoalPaused &&
			p.Thread.Goal.CompletedTurns == 2
	})
	if len(proj.Runs) != 2 {
		t.Fatalf("expected 2 autonomous goal runs, got %d", len(proj.Runs))
	}
	for i, run := range proj.Runs {
		if !run.GoalContinuation || run.Status != domain.RunStatusCompleted {
			t.Fatalf("run %d: expected completed GoalContinuation, got %+v", i, run)
		}
	}

	h.Mock.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
	_, err = h.Engine.Dispatch(context.Background(), domain.ThreadGoalUpdateCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadGoalUpdate),
		Action:      domain.ThreadGoalActionResume,
	})
	if err != nil {
		t.Fatalf("dispatch resume goal: %v", err)
	}
	h.WaitFor(tid, "resumed goal turn starts", func(p domain.ThreadProjection) bool {
		return p.Thread.Goal.IsActive() && len(p.Runs) == 3
	})

	if err := h.Engine.Close(context.Background()); err != nil {
		t.Fatalf("close engine: %v", err)
	}

	reopened, err := orchestrator.NewEngine(orchestrator.EngineConfig{
		Store:              h.Store,
		Registry:           h.Registry,
		DisableCheckpoints: true,
	})
	if err != nil {
		t.Fatalf("reopen engine: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close(context.Background()) })
	if _, err := reopened.Start(context.Background()); err != nil {
		t.Fatalf("start reopened engine: %v", err)
	}

	afterRestart, ok, err := reopened.Threads.GetThreadProjection(context.Background(), tid)
	if err != nil || !ok {
		t.Fatalf("get projection after restart: %v (ok=%v)", err, ok)
	}
	if afterRestart.Thread.Goal == nil || afterRestart.Thread.Goal.Status != domain.ThreadGoalPaused || afterRestart.Thread.Goal.Criteria != "All unit tests pass" {
		t.Fatalf("expected goal to pause cleanly on crash recovery, got %+v", afterRestart.Thread.Goal)
	}
	if afterRestart.Thread.Goal.Summary == "" {
		t.Fatalf("expected recovery pause summary to be set, got %+v", afterRestart.Thread.Goal)
	}
	if active := (orchestrator.CommandPolicy{}).ActiveRun(&afterRestart); active != nil {
		t.Fatalf("expected no active run after crash recovery, got %+v", active)
	}

	h.Mock.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
	_, err = reopened.Dispatch(context.Background(), domain.ThreadGoalUpdateCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadGoalUpdate),
		Action:      domain.ThreadGoalActionResume,
	})
	if err != nil {
		t.Fatalf("dispatch resume after restart: %v", err)
	}
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelWait()
	resumedProj, err := reopened.Threads.WaitForCondition(waitCtx, tid, func(p domain.ThreadProjection) bool {
		return p.Thread.Goal.IsActive() && len(p.Runs) == 4 && p.Runs[3].Status == domain.RunStatusRunning
	})
	if err != nil {
		t.Fatalf("wait for resumed goal turn after restart: %v", err)
	}
	if !resumedProj.Runs[3].GoalContinuation {
		t.Fatalf("expected resumed run to be a goal continuation, got %+v", resumedProj.Runs[3])
	}

	_, err = reopened.Dispatch(context.Background(), domain.ThreadGoalUpdateCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadGoalUpdate),
		Action:      domain.ThreadGoalActionComplete,
		Summary:     "Verified all unit tests pass after restart",
	})
	if err != nil {
		t.Fatalf("dispatch complete goal after restart: %v", err)
	}
	completedProj, ok, err := reopened.Threads.GetThreadProjection(context.Background(), tid)
	if err != nil || !ok {
		t.Fatalf("get completed projection: %v (ok=%v)", err, ok)
	}
	if completedProj.Thread.Goal == nil || completedProj.Thread.Goal.Status != domain.ThreadGoalCompleted ||
		completedProj.Thread.Goal.Summary != "Verified all unit tests pass after restart" {
		t.Fatalf("expected completed goal after resume, got %+v", completedProj.Thread.Goal)
	}
}
