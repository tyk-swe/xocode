package mcpserver_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/mock"
)

func TestMCPGoalToolReadCompleteAndBlocked(t *testing.T) {
	t.Parallel()
	h, _ := serveHarness(t, t.TempDir())
	tid, tools := runningThread(t, h, "MCP goal thread")

	sess := agent(t, overHTTP(tools))

	// Read with no goal set.
	text, failed := call(t, sess, "xo_goal", map[string]any{"action": "read"})
	if failed {
		t.Fatalf("xo_goal read failed: %s", text)
	}
	var out struct {
		HasGoal        bool                    `json:"hasGoal"`
		Criteria       string                  `json:"criteria"`
		Status         domain.ThreadGoalStatus `json:"status"`
		CompletedTurns int                     `json:"completedTurns"`
		MaxTurns       int                     `json:"maxTurns"`
		Summary        string                  `json:"summary"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("unmarshal read output: %v (%s)", err, text)
	}
	if out.HasGoal {
		t.Fatalf("expected hasGoal=false before goal is set, got %+v", out)
	}

	// Set a goal on the thread while turn is active.
	_, err := h.Engine.Dispatch(context.Background(), domain.ThreadGoalUpdateCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadGoalUpdate),
		Action:      domain.ThreadGoalActionSet,
		Criteria:    "Ensure all tests pass",
		MaxTurns:    6,
	})
	if err != nil {
		t.Fatalf("dispatch set goal: %v", err)
	}

	// Read active goal (default action="read").
	text, failed = call(t, sess, "xo_goal", map[string]any{})
	if failed {
		t.Fatalf("xo_goal default read failed: %s", text)
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("unmarshal active read output: %v (%s)", err, text)
	}
	if !out.HasGoal || out.Status != domain.ThreadGoalActive || out.Criteria != "Ensure all tests pass" || out.MaxTurns != 6 {
		t.Fatalf("unexpected active goal output: %+v", out)
	}

	// Missing summary is rejected.
	if _, failed := call(t, sess, "xo_goal", map[string]any{"action": "complete"}); !failed {
		t.Fatalf("expected xo_goal complete without summary to fail")
	}

	// Mark goal blocked.
	text, failed = call(t, sess, "xo_goal", map[string]any{
		"action":  "blocked",
		"summary": "Need database credentials to run integration tests",
	})
	if failed {
		t.Fatalf("xo_goal blocked failed: %s", text)
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("unmarshal blocked output: %v (%s)", err, text)
	}
	if out.Status != domain.ThreadGoalStopped || out.Summary != "Need database credentials to run integration tests" {
		t.Fatalf("unexpected blocked goal output: %+v", out)
	}

	// Resume and then mark goal complete.
	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"done"}})
	_, err = h.Engine.Dispatch(context.Background(), domain.ThreadGoalUpdateCommand{
		BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadGoalUpdate),
		Action:      domain.ThreadGoalActionResume,
	})
	if err != nil {
		t.Fatalf("dispatch resume goal: %v", err)
	}

	text, failed = call(t, sess, "xo_goal", map[string]any{
		"action":  "complete",
		"summary": "All unit and integration tests passed",
	})
	if failed {
		t.Fatalf("xo_goal complete failed: %s", text)
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("unmarshal complete output: %v (%s)", err, text)
	}
	if out.Status != domain.ThreadGoalCompleted || out.Summary != "All unit and integration tests passed" {
		t.Fatalf("unexpected completed goal output: %+v", out)
	}
}
