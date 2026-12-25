package testkit

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/handoff"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/testkit/check"
)

func TestSameDriverMidThreadNativeReattach(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	codexA := mock.New(mock.WithInstanceID("codex-a"), mock.WithDriver(domain.DriverCodex))
	codexA.SetSessionStoreKey("codex:/shared/sessions")
	codexB := mock.New(mock.WithInstanceID("codex-b"), mock.WithDriver(domain.DriverCodex))
	codexB.SetSessionStoreKey("codex:/shared/sessions")

	h := NewScenarioHarness(t, WithAdapters(codexA, codexB), WithDisableCheckpoints(true))

	codexA.EnqueueScript(mock.TurnScript{TextDeltas: []string{"Account A completed step 1."}})
	created := h.CreateThread("Failover thread", func(in *orchestrator.CreateThreadInput) {
		in.ModelSelection = domain.ModelSelection{InstanceID: "codex-a", Model: "gpt-5-codex"}
	})
	r1 := h.Send(created.Thread.ID, "Start step 1")
	h.WaitForRun(created.Thread.ID, *r1.RunID)

	before, ok, err := h.Engine.Threads.GetThreadProjection(ctx, created.Thread.ID)
	check.NoError(t, err, "GetThreadProjection before")
	if !ok || before.Thread.ActiveProviderThreadID == nil {
		t.Fatalf("expected active provider thread before switch")
	}
	originalProviderThreadID := *before.Thread.ActiveProviderThreadID

	// Switch mid-thread from codex-a to codex-b sharing the same session store.
	sw, err := h.Engine.Transfers.SwitchProvider(ctx, domain.ProviderSwitchCommand{
		BaseCommand:    domain.NewBaseCommand(created.Thread.ID, domain.CmdProviderSwitch),
		ModelSelection: domain.ModelSelection{InstanceID: "codex-b", Model: "gpt-5-codex"},
	})
	check.NoError(t, err, "SwitchProvider native reattach")
	if sw.Strategy != handoff.StrategyNativeReattach {
		t.Fatalf("expected StrategyNativeReattach, got %s", sw.Strategy)
	}
	if sw.Handoff != nil {
		t.Fatalf("expected nil portable handoff for StrategyNativeReattach, got %+v", sw.Handoff)
	}

	afterSwitch, _, err := h.Engine.Threads.GetThreadProjection(ctx, created.Thread.ID)
	check.NoError(t, err, "GetThreadProjection after switch")
	if afterSwitch.Thread.ActiveProviderThreadID == nil || *afterSwitch.Thread.ActiveProviderThreadID != originalProviderThreadID {
		t.Fatalf("expected ActiveProviderThreadID %s preserved across native reattach, got %v", originalProviderThreadID, afterSwitch.Thread.ActiveProviderThreadID)
	}

	// Next turn on codex-b resumes the native thread without injecting portable handoff.
	codexB.EnqueueScript(mock.TurnScript{TextDeltas: []string{"Account B continued natively."}})
	r2 := h.Send(created.Thread.ID, "Continue step 2")
	h.WaitForRun(created.Thread.ID, *r2.RunID)

	bStarts := codexB.StartCalls()
	if len(bStarts) != 1 {
		t.Fatalf("expected 1 start call on codex-b, got %d", len(bStarts))
	}
	if len(bStarts[0].AppContext) != 0 {
		t.Fatalf("expected no portable handoff context on native reattach, got %+v", bStarts[0].AppContext)
	}
	afterTurn, _, err := h.Engine.Threads.GetThreadProjection(ctx, created.Thread.ID)
	check.NoError(t, err, "GetThreadProjection after turn")
	if afterTurn.Thread.ActiveProviderThreadID == nil || *afterTurn.Thread.ActiveProviderThreadID != originalProviderThreadID {
		t.Fatalf("expected same provider thread ID %s after native reattach turn, got %v", originalProviderThreadID, afterTurn.Thread.ActiveProviderThreadID)
	}
}

func TestSameDriverMidThreadNativeReattachFallbackToPortableContext(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	codexA := mock.New(mock.WithInstanceID("codex-a"), mock.WithDriver(domain.DriverCodex))
	codexA.SetSessionStoreKey("codex:/shared/sessions")
	codexB := mock.New(
		mock.WithInstanceID("codex-b"),
		mock.WithDriver(domain.DriverCodex),
		mock.WithResumeHook(func(context.Context) error {
			return errors.New("thread id not found on target account")
		}),
	)
	codexB.SetSessionStoreKey("codex:/shared/sessions")

	h := NewScenarioHarness(t, WithAdapters(codexA, codexB), WithDisableCheckpoints(true))

	codexA.EnqueueScript(mock.TurnScript{TextDeltas: []string{"Account A analyzed the auth bug."}})
	created := h.CreateThread("Fallback thread", func(in *orchestrator.CreateThreadInput) {
		in.ModelSelection = domain.ModelSelection{InstanceID: "codex-a", Model: "gpt-5-codex"}
	})
	r1 := h.Send(created.Thread.ID, "Inspect the auth bug")
	h.WaitForRun(created.Thread.ID, *r1.RunID)

	before, _, err := h.Engine.Threads.GetThreadProjection(ctx, created.Thread.ID)
	check.NoError(t, err, "GetThreadProjection before")
	originalProviderThreadID := *before.Thread.ActiveProviderThreadID

	sw, err := h.Engine.Transfers.SwitchProvider(ctx, domain.ProviderSwitchCommand{
		BaseCommand:    domain.NewBaseCommand(created.Thread.ID, domain.CmdProviderSwitch),
		ModelSelection: domain.ModelSelection{InstanceID: "codex-b", Model: "gpt-5-codex"},
	})
	check.NoError(t, err, "SwitchProvider")
	if sw.Strategy != handoff.StrategyNativeReattach {
		t.Fatalf("expected StrategyNativeReattach before runtime fallback, got %s", sw.Strategy)
	}

	// Next turn on codex-b fails ResumeThread and must fall back cleanly to portable context.
	codexB.EnqueueScript(mock.TurnScript{TextDeltas: []string{"Account B resumed with portable handoff."}})
	r2 := h.Send(created.Thread.ID, "Fix the auth bug now")
	h.WaitForRun(created.Thread.ID, *r2.RunID)

	bStarts := codexB.StartCalls()
	if len(bStarts) != 1 {
		t.Fatalf("expected 1 start call on codex-b after fallback, got %d", len(bStarts))
	}
	if len(bStarts[0].AppContext) == 0 || !strings.Contains(bStarts[0].AppContext[0].Text, "Account A analyzed the auth bug.") {
		t.Fatalf("expected portable handoff injected into codex-b after resume fallback, got %+v", bStarts[0].AppContext)
	}

	after, _, err := h.Engine.Threads.GetThreadProjection(ctx, created.Thread.ID)
	check.NoError(t, err, "GetThreadProjection after fallback")
	if after.Thread.ActiveProviderThreadID == nil || *after.Thread.ActiveProviderThreadID == originalProviderThreadID {
		t.Fatalf("expected new provider thread ID after fallback, still got %v", after.Thread.ActiveProviderThreadID)
	}

	foundNotice := false
	for _, item := range after.TurnItems {
		if item.Type == domain.TurnItemSystemNotice && strings.Contains(item.Text, "portable context handoff") {
			foundNotice = true
			break
		}
	}
	if !foundNotice {
		t.Fatalf("expected TurnItemSystemNotice informing user of portable context fallback, items=%+v", after.TurnItems)
	}
}
