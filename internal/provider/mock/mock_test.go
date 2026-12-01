package mock_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
)

func collectUntilTerminal(t *testing.T, ch <-chan provider.ProviderEvent) []provider.ProviderEvent {
	t.Helper()
	var events []provider.ProviderEvent
	timeout := time.After(3 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return events
			}
			events = append(events, ev)
			if ev.Type == provider.EventTurnTerminal || ev.Type == provider.EventSessionExited {
				return events
			}
		case <-timeout:
			t.Fatalf("timed out waiting for terminal event; got %d events so far", len(events))
		}
	}
}

func TestMockAdapterStreamingToolsAndPlan(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	adapter := mock.New(mock.WithScripts(mock.TurnScript{
		ReasoningDeltas: []string{"Thinking..."},
		ToolCalls: []mock.ToolCallScript{
			{Command: "go test ./...", OutputChunks: []string{"PASS\n"}, ExitCode: 0},
		},
		ProposedPlan: "## Step 1\nBuild xocode",
		TextDeltas:   []string{"All ", "tests ", "pass."},
		TokenUsage:   &domain.TokenUsage{UsedTokens: 1200, InputTokens: 900, OutputTokens: 300},
	}))

	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:          domain.NewThreadID(),
		ProviderSessionID: domain.NewProviderSessionID(),
		ModelSelection:    domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
		RuntimePolicy:     provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, Cwd: "/tmp"},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	tid := domain.NewThreadID()
	pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: tid})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}

	err = sess.StartTurn(ctx, provider.StartTurnInput{
		ThreadID:            tid,
		RunID:               domain.NewRunID(),
		RunOrdinal:          1,
		ProviderTurnOrdinal: 1,
		AttemptID:           domain.NewRunAttemptID(),
		RootNodeID:          domain.NewNodeID(),
		ProviderThread:      pt,
		Message:             provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "Run tests"},
	})
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	events := collectUntilTerminal(t, sess.Events())
	var text strings.Builder
	var sawPlan, sawTool, sawTerminal bool
	for _, ev := range events {
		switch ev.Type {
		case provider.EventTextDelta:
			text.WriteString(ev.Delta)
		case provider.EventPlanUpdated:
			sawPlan = true
		case provider.EventTurnItemUpdated:
			if ev.TurnItem != nil && ev.TurnItem.Type == domain.TurnItemCommandExecution && ev.TurnItem.Status == domain.TurnItemStatusCompleted {
				sawTool = true
			}
		case provider.EventTurnTerminal:
			sawTerminal = ev.TerminalStatus == domain.RunStatusCompleted
		}
	}
	if text.String() != "All tests pass." || !sawPlan || !sawTool || !sawTerminal {
		t.Fatalf("unexpected stream: text=%q plan=%v tool=%v terminal=%v", text.String(), sawPlan, sawTool, sawTerminal)
	}
}

func TestMockAdapterApprovalQuestionSteerInterrupt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	approvalID := domain.NewRuntimeRequestID()
	questionID := domain.NewRuntimeRequestID()

	adapter := mock.New(mock.WithScripts(
		mock.TurnScript{
			Approval: &mock.ApprovalScript{
				RequestID: approvalID,
				Kind:      domain.RequestKindCommand,
				Prompt:    "Allow rm -rf tmp?",
			},
			Question: &mock.QuestionScript{
				RequestID: questionID,
				Questions: []domain.UserInputQuestion{{ID: "q1", Header: "Env", Question: "Which env?"}},
			},
			WaitForSteer: true,
			TextDeltas:   []string{"Done"},
		},
		mock.TurnScript{
			WaitForInterrupt: true,
		},
	))

	tid := domain.NewThreadID()
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{ThreadID: tid})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()
	pt, _ := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: tid})

	// Turn 1: approval -> question -> steer -> complete
	run1 := domain.NewRunID()
	if err := sess.StartTurn(ctx, provider.StartTurnInput{
		ThreadID: tid, RunID: run1, RunOrdinal: 1, ProviderTurnOrdinal: 1,
		AttemptID: domain.NewRunAttemptID(), RootNodeID: domain.NewNodeID(),
		ProviderThread: pt, Message: provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "go"},
	}); err != nil {
		t.Fatalf("StartTurn 1: %v", err)
	}

	var turn1ID domain.ProviderTurnID
	var finalMsg string
	timeout := time.After(3 * time.Second)
loop1:
	for {
		select {
		case ev := <-sess.Events():
			switch ev.Type {
			case provider.EventTurnStarted:
				turn1ID = *ev.ProviderTurnID
			case provider.EventRuntimeRequestUpdate:
				if ev.RuntimeRequest.Status == domain.RuntimeRequestPending {
					if ev.RuntimeRequest.ID == approvalID {
						dec := domain.ApprovalAccept
						if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{
							RequestID: approvalID, Decision: &dec,
						}); err != nil {
							t.Fatalf("respond approval: %v", err)
						}
					} else if ev.RuntimeRequest.ID == questionID {
						if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{
							RequestID: questionID, Answers: domain.UserInputAnswers{"q1": "staging"},
						}); err != nil {
							t.Fatalf("respond question: %v", err)
						}
						if err := sess.SteerTurn(ctx, provider.SteerTurnInput{
							ThreadID: tid, RunID: run1, ProviderThread: pt, ProviderTurnID: turn1ID,
							Message: provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "use Go 1.27"},
						}); err != nil {
							t.Fatalf("SteerTurn: %v", err)
						}
					}
				}
			case provider.EventMessageUpdated:
				finalMsg = ev.Message.Text
			case provider.EventTurnTerminal:
				if ev.TerminalStatus != domain.RunStatusCompleted {
					t.Fatalf("expected completed, got %s", ev.TerminalStatus)
				}
				break loop1
			}
		case <-timeout:
			t.Fatal("timed out on turn 1")
		}
	}
	if !strings.Contains(finalMsg, "use Go 1.27") {
		t.Fatalf("expected steered text in reply, got %q", finalMsg)
	}

	// Turn 2: interrupt mid-flight
	if err := sess.StartTurn(ctx, provider.StartTurnInput{
		ThreadID: tid, RunID: domain.NewRunID(), RunOrdinal: 2, ProviderTurnOrdinal: 2,
		AttemptID: domain.NewRunAttemptID(), RootNodeID: domain.NewNodeID(),
		ProviderThread: pt, Message: provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "long task"},
	}); err != nil {
		t.Fatalf("StartTurn 2: %v", err)
	}
	if err := sess.InterruptTurn(ctx, provider.InterruptTurnInput{ProviderThread: pt}); err != nil {
		t.Fatalf("InterruptTurn before the turn ID is known: %v", err)
	}
	timeout2 := time.After(3 * time.Second)
loop2:
	for {
		select {
		case ev := <-sess.Events():
			if ev.Type == provider.EventTurnTerminal {
				if ev.TerminalStatus != domain.RunStatusInterrupted {
					t.Fatalf("expected interrupted, got %s", ev.TerminalStatus)
				}
				break loop2
			}
		case <-timeout2:
			t.Fatal("timed out on turn 2 interrupt")
		}
	}
}

func TestMockAdapterForkRollbackAndUnsupportedCapabilities(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	full := mock.New()
	tid := domain.NewThreadID()
	sess, _ := full.OpenSession(ctx, provider.OpenSessionInput{ThreadID: tid})
	defer func() { _ = sess.Close(ctx) }()
	pt, _ := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: tid})

	forked, err := sess.ForkThread(ctx, provider.ForkThreadInput{
		SourceProviderThread: pt,
		TargetThreadID:       domain.NewThreadID(),
	})
	if err != nil || forked.ForkedFrom == nil || forked.ForkedFrom.ProviderThreadID != pt.ID {
		t.Fatalf("ForkThread failed: %+v err=%v", forked, err)
	}

	snap, err := sess.RollbackThread(ctx, provider.RollbackThreadInput{
		ProviderThread: pt,
		Target:         provider.RollbackTarget{Type: "thread_start", AppRunOrdinal: 0},
	})
	if err != nil || len(snap.Messages) != 0 {
		t.Fatalf("RollbackThread failed: %+v err=%v", snap, err)
	}

	// Restricted capabilities must honestly return unsupported errors.
	restricted := mock.New(mock.WithCapabilities(domain.ProviderCapabilities{}))
	rsess, _ := restricted.OpenSession(ctx, provider.OpenSessionInput{ThreadID: tid})
	defer func() { _ = rsess.Close(ctx) }()
	if _, err := rsess.ForkThread(ctx, provider.ForkThreadInput{SourceProviderThread: pt}); !errors.Is(err, provider.ErrForkUnsupported) {
		t.Fatalf("expected ErrForkUnsupported, got %v", err)
	}
	if _, err := rsess.RollbackThread(ctx, provider.RollbackThreadInput{ProviderThread: pt}); !errors.Is(err, provider.ErrRollbackUnsupported) {
		t.Fatalf("expected ErrRollbackUnsupported, got %v", err)
	}
	if err := rsess.SteerTurn(ctx, provider.SteerTurnInput{ProviderThread: pt}); !errors.Is(err, provider.ErrSteerUnsupported) {
		t.Fatalf("expected ErrSteerUnsupported, got %v", err)
	}
}

func TestMockAdapterSimulatedProcessExit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	exitCode := 137
	adapter := mock.New(mock.WithScripts(mock.TurnScript{
		SimulateExitCode: &exitCode,
	}))
	tid := domain.NewThreadID()
	sess, _ := adapter.OpenSession(ctx, provider.OpenSessionInput{ThreadID: tid})
	pt, _ := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: tid})
	_ = sess.StartTurn(ctx, provider.StartTurnInput{
		ThreadID: tid, RunID: domain.NewRunID(), RunOrdinal: 1, ProviderTurnOrdinal: 1,
		AttemptID: domain.NewRunAttemptID(), RootNodeID: domain.NewNodeID(),
		ProviderThread: pt, Message: provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "crash"},
	})
	events := collectUntilTerminal(t, sess.Events())
	last := events[len(events)-1]
	if last.Type != provider.EventSessionExited || last.ExitCode == nil || *last.ExitCode != 137 {
		t.Fatalf("expected session.exited(137), got %+v", last)
	}
}

func TestMockAdapterCatalogAndOptions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	adapter := mock.New()

	probe := adapter.Probe(ctx)
	if len(probe.Models) != 2 {
		t.Fatalf("expected 2 mock models, got %d", len(probe.Models))
	}
	if probe.DefaultModel != "mock-model-1" || !probe.Models[0].IsDefault || probe.Models[1].IsDefault {
		t.Fatalf("unexpected mock model defaults: default=%q models=%+v", probe.DefaultModel, probe.Models)
	}
	for _, m := range probe.Models {
		var hasEffort, hasFast bool
		for _, opt := range m.Options {
			if opt.ID == "effort" && opt.Kind == provider.ModelOptionSelect && len(opt.Choices) == 5 {
				hasEffort = true
			}
			if opt.ID == "fastMode" && opt.Kind == provider.ModelOptionBoolean {
				hasFast = true
			}
		}
		if !hasEffort || !hasFast {
			t.Fatalf("mock model %q missing effort or fastMode option: %+v", m.ID, m.Options)
		}
	}

	cat, err := adapter.DiscoverModels(ctx)
	if err != nil || len(cat.Models) != 2 || cat.DefaultModel != probe.DefaultModel {
		t.Fatalf("unexpected DiscoverModels result: %+v err=%v", cat, err)
	}
}

func TestMockAdapterCloseReportsTheSessionExit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	threadID := domain.NewThreadID()
	sess, err := mock.New().OpenSession(ctx, provider.OpenSessionInput{ThreadID: threadID})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	var exits []provider.ProviderEvent
	for ev := range sess.Events() {
		if ev.Type == provider.EventSessionExited {
			exits = append(exits, ev)
		}
	}
	if len(exits) != 1 || exits[0].ThreadID != threadID || exits[0].ProviderSessionID != sess.SessionID() {
		t.Fatalf("expected one exit for the closed session, got %+v", exits)
	}
}
