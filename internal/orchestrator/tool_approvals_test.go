package orchestrator_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/testkit"
)

func TestRequestToolApprovalDecisions(t *testing.T) {
	t.Parallel()
	h := testkit.NewScenarioHarness(t, testkit.WithAdapters(mock.New(mock.WithScripts(mock.TurnScript{WaitForInterrupt: true}))))
	thread := h.CreateThread("approvals")
	h.Send(thread.Thread.ID, "start")
	h.WaitFor(thread.Thread.ID, "running", func(p domain.ThreadProjection) bool {
		return slices.ContainsFunc(p.ProviderTurns, func(turn domain.ProviderTurn) bool {
			return turn.Status == domain.ProviderTurnRunning
		})
	})

	decisions := []domain.ApprovalDecision{
		domain.ApprovalAccept,
		domain.ApprovalAcceptForSession,
		domain.ApprovalAcceptAlways,
		domain.ApprovalDecline,
	}

	for _, want := range decisions {
		resCh := make(chan orchestrator.ToolApprovalResponse, 1)
		errCh := make(chan error, 1)
		go func() {
			_, resp, err := h.Engine.Runtime.RequestToolApproval(t.Context(), thread.Thread.ID, orchestrator.ToolApprovalSpec{
				Prompt:           "Allow delegate_task",
				Reason:           "mutating tool",
				SupportsFeedback: true,
			}, 5*time.Second)
			if err != nil {
				errCh <- err
				return
			}
			resCh <- resp
		}()

		proj := h.WaitFor(thread.Thread.ID, "pending approval", func(p domain.ThreadProjection) bool {
			return slices.ContainsFunc(p.RuntimeRequests, func(r domain.RuntimeRequest) bool {
				return r.Status == domain.RuntimeRequestPending && r.IsLocalApproval()
			})
		})
		var req domain.RuntimeRequest
		for _, r := range proj.RuntimeRequests {
			if r.Status == domain.RuntimeRequestPending && r.IsLocalApproval() {
				req = r
				break
			}
		}
		if req.ID == "" {
			t.Fatal("missing pending local approval request")
		}
		if !req.ResponseCapability.SupportsFeedback {
			t.Fatal("expected SupportsFeedback=true on emitted runtime request")
		}
		d := want
		wantFeedback := ""
		if want == domain.ApprovalDecline {
			wantFeedback = "not right now"
		}
		_, err := h.Engine.Dispatch(t.Context(), domain.RuntimeRequestRespondCommand{
			BaseCommand: domain.NewBaseCommand(thread.Thread.ID, domain.CmdRuntimeRequestRespond),
			RequestID:   req.ID,
			Decision:    &d,
			Feedback:    wantFeedback,
		})
		if err != nil {
			t.Fatalf("respond %s: %v", want, err)
		}
		select {
		case err := <-errCh:
			t.Fatalf("RequestToolApproval(%s): %v", want, err)
		case got := <-resCh:
			if got.Decision != want || got.Feedback != wantFeedback {
				t.Fatalf("response = %+v, want decision=%s feedback=%q", got, want, wantFeedback)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for decision %s", want)
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err := h.Engine.Runtime.RequestToolApproval(ctx, thread.Thread.ID, orchestrator.ToolApprovalSpec{
		Prompt: "Cancelled",
	}, time.Second)
	if err == nil {
		t.Fatal("expected error on cancelled context")
	}
}

type dynamicCapsAdapter struct {
	*mock.Adapter
	caps func() domain.ProviderCapabilities
}

func (a *dynamicCapsAdapter) Capabilities() domain.ProviderCapabilities {
	return a.caps()
}

func TestEnforceAllowedRuntimeModeDowngradesAndEmitsNotice(t *testing.T) {
	t.Parallel()
	base := mock.New(mock.WithScripts(mock.TurnScript{TextDeltas: []string{"done"}}))
	fullCaps := base.Capabilities()
	cappedCaps := fullCaps
	cappedCaps.RuntimePolicy.SupportedRuntimeModes = []domain.RuntimeMode{
		domain.RuntimeModeApprovalRequired,
		domain.RuntimeModeAuto,
	}
	capped := false
	adapter := &dynamicCapsAdapter{
		Adapter: base,
		caps: func() domain.ProviderCapabilities {
			if capped {
				return cappedCaps
			}
			return fullCaps
		},
	}
	h := testkit.NewScenarioHarness(t, testkit.WithAdapters(adapter))
	thread := h.CreateThread("downgrade", func(in *orchestrator.CreateThreadInput) {
		in.RuntimeMode = domain.RuntimeModeFullAccess
	})
	capped = true
	h.Send(thread.Thread.ID, "hello")

	proj := h.WaitFor(thread.Thread.ID, "turn completed", func(p domain.ThreadProjection) bool {
		return len(p.Runs) == 1 && p.Runs[0].Status == domain.RunStatusCompleted
	})
	if proj.Thread.RuntimeMode != domain.RuntimeModeApprovalRequired {
		t.Fatalf("RuntimeMode = %s, want %s", proj.Thread.RuntimeMode, domain.RuntimeModeApprovalRequired)
	}
	calls := base.StartCalls()
	if len(calls) != 1 || calls[0].RuntimePolicy.RuntimeMode != domain.RuntimeModeApprovalRequired {
		t.Fatalf("provider received mode %v, want %s", calls, domain.RuntimeModeApprovalRequired)
	}
	hasNotice := slices.ContainsFunc(proj.TurnItems, func(item domain.TurnItem) bool {
		return item.Type == domain.TurnItemSystemNotice && strings.Contains(item.Text, "downgraded")
	})
	if !hasNotice {
		t.Fatalf("expected downgrade system notice, got %+v", proj.TurnItems)
	}
}

func TestEnforceAllowedRuntimeModeFallsBackToFirstSupportedMode(t *testing.T) {
	t.Parallel()
	base := mock.New()
	fullCaps := base.Capabilities()
	autoOnlyCaps := fullCaps
	autoOnlyCaps.RuntimePolicy.SupportedRuntimeModes = []domain.RuntimeMode{
		domain.RuntimeModeAuto,
	}
	capped := false
	adapter := &dynamicCapsAdapter{
		Adapter: base,
		caps: func() domain.ProviderCapabilities {
			if capped {
				return autoOnlyCaps
			}
			return fullCaps
		},
	}
	h := testkit.NewScenarioHarness(t, testkit.WithAdapters(adapter))
	thread := h.CreateThread("auto-only-fallback", func(in *orchestrator.CreateThreadInput) {
		in.RuntimeMode = domain.RuntimeModeFullAccess
	})
	capped = true

	resolved, downgraded, err := h.Engine.Runtime.EnforceAllowedRuntimeMode(t.Context(), thread.Thread.ID, adapter, nil)
	if err != nil {
		t.Fatalf("EnforceAllowedRuntimeMode: %v", err)
	}
	if !downgraded || resolved != domain.RuntimeModeAuto {
		t.Fatalf("got (%s, %v), want (%s, true)", resolved, downgraded, domain.RuntimeModeAuto)
	}
}
