package testkit

import (
	"context"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider/mock"
)

func TestScenario_ThreadGoalAutonomousLoopAndRestartPersistence(t *testing.T) {
	t.Parallel()
	h := NewScenarioHarness(t)

	thread := h.CreateThread("Autonomous goal thread")
	tid := thread.Thread.ID

	// Queue 2 mock turns: turn 1 completes cleanly, turn 2 completes cleanly and hits MaxTurns=2.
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

	// Verify active goal survives engine restart on the same SQLite store.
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
	if afterRestart.Thread.Goal == nil || !afterRestart.Thread.Goal.IsActive() || afterRestart.Thread.Goal.Criteria != "All unit tests pass" {
		t.Fatalf("expected active goal to survive server restart, got %+v", afterRestart.Thread.Goal)
	}
}
