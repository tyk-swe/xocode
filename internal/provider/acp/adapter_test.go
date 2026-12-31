package acp

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/providertest"
)

func newTestACPAdapter(t *testing.T, scenario string) *Adapter {
	t.Helper()
	return NewAdapter(Config{
		InstanceID:  "acp-test",
		DisplayName: "Fake ACP Agent",
		Command:     os.Args[0],
		Args:        []string{"-test.run=^TestHelperProcess$"},
		Env: map[string]string{
			"GO_WANT_ACP_HELPER":  "1",
			"ACP_HELPER_SCENARIO": scenario,
		},
		DefaultModel: "model-default",
		Models:       []string{"model-default", "model-fast"},
	})
}

func openTestThread(t *testing.T, ctx context.Context, threadID domain.ThreadID) (provider.SessionHandle, domain.ProviderThread) {
	t.Helper()
	threadDir := t.TempDir()
	adapter := newTestACPAdapter(t, "standard")
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:      threadID,
		RuntimePolicy: provider.RuntimePolicy{Cwd: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close(context.Background()) })

	pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID:      threadID,
		RuntimePolicy: provider.RuntimePolicy{Cwd: threadDir},
	})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}
	return sess, pt
}

func startInput(threadID domain.ThreadID, pt domain.ProviderThread, text string) provider.StartTurnInput {
	return providertest.TurnInput(threadID, pt, text, provider.RuntimePolicy{}, domain.ModelSelection{InstanceID: "acp-test", Model: "model-default"})
}

func TestResumeOnlyReportsARejectedSessionAsLost(t *testing.T) {
	t.Parallel()
	adapter := newTestACPAdapter(t, "load_errors")
	ctx := context.Background()
	cwd := t.TempDir()
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:      domain.NewThreadID(),
		RuntimePolicy: provider.RuntimePolicy{Cwd: cwd},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close(ctx)
	for nativeID, lost := range map[string]bool{"sess-gone": true, "sess-locked": false} {
		_, err := sess.ResumeThread(ctx, provider.ResumeThreadInput{ProviderThread: domain.ProviderThread{
			ID:              domain.NewProviderThreadID(),
			NativeThreadRef: &domain.ProviderRef{Driver: domain.DriverACP, NativeID: nativeID, Strength: domain.NativeRefStrong},
		}})
		if err == nil || errors.Is(err, provider.ErrNativeThreadUnavailable) != lost {
			t.Fatalf("resuming %s returned %v, want lost=%v", nativeID, err, lost)
		}
	}
}

func streamedReply(events []provider.ProviderEvent) string {
	var text strings.Builder
	for _, ev := range events {
		if ev.Type == provider.EventTextDelta {
			text.WriteString(ev.Delta)
		}
	}
	return text.String()
}

func turnEvents(t *testing.T, sess provider.SessionHandle) []provider.ProviderEvent {
	t.Helper()
	return collectEventsUntil(t, sess.Events(), 5*time.Second, func(ev provider.ProviderEvent) bool {
		return ev.Type == provider.EventTurnTerminal
	})
}

func collectEventsUntil(t *testing.T, ch <-chan provider.ProviderEvent, timeout time.Duration, stop func(provider.ProviderEvent) bool) []provider.ProviderEvent {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var collected []provider.ProviderEvent
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return collected
			}
			collected = append(collected, ev)
			if stop(ev) {
				return collected
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for expected ACP event; collected %d events", len(collected))
		}
	}
}

func TestAdapterProbeAndConfigConstructor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	adapter := NewAdapterFromConfig("my-acp", config.ProviderInstanceConfig{
		Driver:       domain.DriverACP,
		DisplayName:  "My ACP",
		Command:      os.Args[0],
		Args:         []string{"-test.run=^TestHelperProcess$"},
		Env:          map[string]string{"FOO": "bar", "GO_WANT_ACP_HELPER": "1", "ACP_HELPER_SCENARIO": "standard"},
		DefaultModel: "m1",
		Models:       []string{"m1", "m2"},
	})
	if adapter.InstanceID() != "my-acp" || adapter.Driver() != domain.DriverACP || adapter.DisplayName() != "My ACP" {
		t.Fatalf("unexpected adapter metadata: id=%s driver=%s name=%s", adapter.InstanceID(), adapter.Driver(), adapter.DisplayName())
	}

	probe := adapter.Probe(ctx)
	if !probe.Installed || !probe.Available || probe.ExecutablePath == "" {
		t.Fatalf("expected live Probe available=true, got %+v", probe)
	}
	if !slices.ContainsFunc(probe.Models, func(m provider.ModelInfo) bool { return m.ID == "m1" }) ||
		!slices.ContainsFunc(probe.Models, func(m provider.ModelInfo) bool { return m.ID == "m2" }) {
		t.Fatalf("expected configured models m1 and m2 in probe, got %+v", probe.Models)
	}
	if probe.Capabilities.Checkpointing.ProviderCanRollbackConversation || probe.Capabilities.Threads.CanRollbackThread {
		t.Fatalf("ACP must not claim rollback capability")
	}
	if probe.Capabilities.Turns.SupportsActiveSteering {
		t.Fatalf("ACP must not claim active steering")
	}
	wantModes := []domain.RuntimeMode{
		domain.RuntimeModeApprovalRequired,
		domain.RuntimeModeAutoAcceptEdits,
		domain.RuntimeModeAuto,
		domain.RuntimeModeFullAccess,
	}
	if probe.Capabilities.RuntimePolicy.Enforcement != domain.RuntimePolicyClientBoundary ||
		!slices.Equal(probe.Capabilities.RuntimePolicy.SupportedRuntimeModes, wantModes) {
		t.Fatalf("generic ACP must advertise client-boundary enforcement with all runtime modes, got enforcement=%q modes=%+v",
			probe.Capabilities.RuntimePolicy.Enforcement, probe.Capabilities.RuntimePolicy.SupportedRuntimeModes)
	}

	missing := NewAdapter(Config{InstanceID: "missing-acp", Command: "nonexistent-acp-cli-binary-12345"})
	missProbe := missing.Probe(ctx)
	if missProbe.Installed || missProbe.Available || missProbe.Error == "" {
		t.Fatalf("expected missing binary probe to fail passively, got %+v", missProbe)
	}
}

func TestAdapterHonestCapabilitiesAndUnsupportedRefusals(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	adapter := newTestACPAdapter(t, "standard")
	threadID := domain.NewThreadID()
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID: threadID,
		RuntimePolicy: provider.RuntimePolicy{
			RuntimeMode:     domain.RuntimeModeApprovalRequired,
			InteractionMode: domain.InteractionModeDefault,
			Cwd:             t.TempDir(),
		},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer func() { _ = sess.Close(context.Background()) }()

	caps := sess.ProviderSession().Capabilities
	if !caps.Turns.SupportsNativeResume {
		t.Fatalf("expected negotiated SupportsNativeResume=true when loadSession advertised")
	}
	if !caps.Tools.SupportsMCPTools {
		t.Fatalf("expected negotiated SupportsMCPTools=true when mcpCapabilities.stdio advertised")
	}
	if caps.Threads.CanForkThread {
		t.Fatalf("expected negotiated CanForkThread=false when fork not advertised")
	}

	pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID: threadID,
		RuntimePolicy: provider.RuntimePolicy{
			Cwd: t.TempDir(),
		},
	})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}

	if err := sess.RollbackThread(ctx, provider.RollbackThreadInput{ProviderThread: pt}); !errors.Is(err, provider.ErrRollbackUnsupported) {
		t.Fatalf("expected ErrRollbackUnsupported, got %v", err)
	}
	if _, err := sess.ForkThread(ctx, provider.ForkThreadInput{SourceProviderThread: pt, TargetThreadID: domain.NewThreadID()}); !errors.Is(err, provider.ErrForkUnsupported) {
		t.Fatalf("expected ErrForkUnsupported, got %v", err)
	}
	if err := sess.SteerTurn(ctx, provider.SteerTurnInput{ProviderThread: pt}); !errors.Is(err, provider.ErrSteerUnsupported) {
		t.Fatalf("expected ErrSteerUnsupported, got %v", err)
	}
	if err := sess.ApplyRuntimePolicy(ctx, provider.RuntimePolicy{}); !errors.Is(err, provider.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported from ApplyRuntimePolicy, got %v", err)
	}

	minAdapter := newTestACPAdapter(t, "v2_minimal")
	minSess, err := minAdapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:      domain.NewThreadID(),
		RuntimePolicy: provider.RuntimePolicy{Cwd: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("OpenSession v2_minimal: %v", err)
	}
	defer func() { _ = minSess.Close(context.Background()) }()
	if minSess.ProviderSession().Capabilities.Turns.SupportsNativeResume {
		t.Fatalf("expected SupportsNativeResume=false on minimal v2 agent")
	}
	if _, err := minSess.ResumeThread(ctx, provider.ResumeThreadInput{
		ProviderThread: domain.ProviderThread{
			ID:              domain.NewProviderThreadID(),
			NativeThreadRef: &domain.ProviderRef{Driver: domain.DriverACP, NativeID: "other-sess", Strength: domain.NativeRefStrong},
		},
	}); !errors.Is(err, provider.ErrUnsupported) || !errors.Is(err, provider.ErrNativeThreadUnavailable) {
		t.Fatalf("expected an unsupported, unavailable session when loadSession is unadvertised, got %v", err)
	}
}

func TestAdapterStreamingToolsAndPlanLifecycle(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	threadID := domain.NewThreadID()
	sess, pt := openTestThread(t, ctx, threadID)

	providertest.StartTurn(t, ctx, sess, startInput(threadID, pt, "stream_all"))

	events := turnEvents(t, sess)

	var (
		gotStarted        bool
		textDeltas        strings.Builder
		thoughtDeltas     strings.Builder
		gotFinalMsg       bool
		finalMsgText      string
		gotToolDone       bool
		gotPlan           bool
		gotThreadMeta     bool
		gotTerminal       bool
		reasoningOrdinals []int
		planOrdinals      []int
		lastUsage         domain.TokenUsage
		edits             []domain.TextEdit
		typeByTitle       = map[string]domain.TurnItemType{}
	)
	for _, ev := range events {
		switch ev.Type {
		case provider.EventTokenUsageUpdated:
			lastUsage = *ev.TokenUsage
		case provider.EventTurnStarted:
			gotStarted = true
		case provider.EventTextDelta:
			textDeltas.WriteString(ev.Delta)
		case provider.EventReasoningDelta:
			thoughtDeltas.WriteString(ev.Delta)
		case provider.EventMessageUpdated:
			if ev.Message != nil && !ev.Message.Streaming {
				gotFinalMsg = true
				finalMsgText = ev.Message.Text
			}
		case provider.EventTurnItemUpdated:
			if ev.TurnItem != nil {
				typeByTitle[ev.TurnItem.Title] = ev.TurnItem.Type
				if ev.TurnItem.Type == domain.TurnItemFileChange {
					edits = ev.TurnItem.Edits
				}
				switch ev.TurnItem.Type {
				case domain.TurnItemCommandExecution:
					if ev.TurnItem.Status == domain.TurnItemStatusCompleted {
						gotToolDone = strings.Contains(ev.TurnItem.Output, "ok all passed")
					}
				case domain.TurnItemReasoning:
					reasoningOrdinals = append(reasoningOrdinals, ev.TurnItem.Ordinal)
				case domain.TurnItemTodoList:
					planOrdinals = append(planOrdinals, ev.TurnItem.Ordinal)
				}
			}
		case provider.EventPlanUpdated:
			if ev.Plan != nil && ev.Plan.Kind == domain.PlanKindTodoList && len(ev.Plan.Steps) == 2 {
				gotPlan = true
			}
		case provider.EventThreadUpdated:
			if ev.ProviderThread != nil && ev.ProviderThread.Metadata != nil {
				if _, ok := ev.ProviderThread.Metadata["availableCommands"]; ok {
					gotThreadMeta = true
				}
			}
		case provider.EventTurnTerminal:
			if ev.TerminalStatus == domain.RunStatusCompleted && ev.ThreadDisposition == provider.ThreadDispositionReusable {
				gotTerminal = true
			}
		}
	}

	if !gotStarted || !gotTerminal {
		t.Fatalf("expected turn started (%v) and terminal completed (%v)", gotStarted, gotTerminal)
	}
	if textDeltas.String() != "Hello from ACP!" || !gotFinalMsg || finalMsgText != "Hello from ACP!" {
		t.Fatalf("unexpected assistant streaming: deltas=%q final=%q (%v)", textDeltas.String(), finalMsgText, gotFinalMsg)
	}
	if thoughtDeltas.String() != "Thinking step 1. Step 2." {
		t.Fatalf("unexpected reasoning deltas: %q", thoughtDeltas.String())
	}
	if len(reasoningOrdinals) == 0 || reasoningOrdinals[0] == 0 {
		t.Fatalf("expected reasoning item update with non-zero ordinal, got %v", reasoningOrdinals)
	}
	for _, ord := range reasoningOrdinals {
		if ord != reasoningOrdinals[0] {
			t.Fatalf("reasoning item ordinal drifted across updates/settlement: %v", reasoningOrdinals)
		}
	}
	if len(planOrdinals) < 2 || planOrdinals[0] == 0 {
		t.Fatalf("expected >=2 plan item updates with non-zero ordinal, got %v", planOrdinals)
	}
	for _, ord := range planOrdinals {
		if ord != planOrdinals[0] {
			t.Fatalf("plan item ordinal drifted across updates: %v", planOrdinals)
		}
	}
	if !gotToolDone {
		t.Fatalf("expected completed command tool item with output")
	}
	if want := []domain.TextEdit{{Path: "/repo/main.go", Old: "beta", New: "BETA"}}; !slices.Equal(edits, want) {
		t.Fatalf("a repeated diff update must report each edit once with both sides, got %+v", edits)
	}
	if typeByTitle["read"] != domain.TurnItemFileRead || typeByTitle["search"] != domain.TurnItemFileSearch || typeByTitle["fetch"] != domain.TurnItemWebSearch {
		t.Fatalf("read, search and fetch tools must stay distinct, got %v", typeByTitle)
	}
	if !gotPlan {
		t.Fatalf("expected plan artifact with 2 steps")
	}
	if !gotThreadMeta {
		t.Fatalf("expected thread metadata update with availableCommands")
	}
	if lastUsage.UsedTokens != 1200 || lastUsage.MaxTokens == nil || *lastUsage.MaxTokens != 200000 ||
		lastUsage.TotalCostUSD == nil || *lastUsage.TotalCostUSD != 0.5 || lastUsage.InputTokens != 4000 {
		t.Fatalf("prompt usage must add the token breakdown without replacing the reported context, window or cost: %+v", lastUsage)
	}
}

func resolvedDecision(events []provider.ProviderEvent) domain.ApprovalDecision {
	for _, ev := range events {
		if request := ev.RuntimeRequest; request != nil && request.Status == domain.RuntimeRequestResolved && request.Decision != nil {
			return *request.Decision
		}
	}
	return ""
}

func TestAdapterPermissionApprovalAndDecline(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	threadID := domain.NewThreadID()
	sess, pt := openTestThread(t, ctx, threadID)

	providertest.StartTurn(t, ctx, sess, startInput(threadID, pt, "ask_permission"))

	var permReq *domain.RuntimeRequest
	var toolItemID domain.TurnItemID
	collectEventsUntil(t, sess.Events(), 5*time.Second, func(ev provider.ProviderEvent) bool {
		if ev.TurnItem != nil && ev.TurnItem.Type == domain.TurnItemCommandExecution {
			toolItemID = ev.TurnItem.ID
		}
		if ev.Type == provider.EventRuntimeRequestUpdate && ev.RuntimeRequest != nil && ev.RuntimeRequest.Status == domain.RuntimeRequestPending {
			permReq = ev.RuntimeRequest
			return true
		}
		return false
	})
	if permReq == nil || permReq.Kind != domain.RequestKindCommand {
		t.Fatalf("expected pending command approval request, got %+v", permReq)
	}
	if permReq.ToolItemID == nil || *permReq.ToolItemID != toolItemID {
		t.Fatalf("approval must point at the command timeline item %q, got %v", toolItemID, permReq.ToolItemID)
	}
	dec := domain.ApprovalAccept
	if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{
		RequestID: permReq.ID,
		Decision:  &dec,
	}); err != nil {
		t.Fatalf("RespondToRuntimeRequest: %v", err)
	}

	afterApprove := turnEvents(t, sess)
	text := streamedReply(afterApprove)
	if !strings.Contains(text, "approved:native_allow_once_42") {
		t.Fatalf("expected native optionId passed through unchanged, got %q", text)
	}
	if got := resolvedDecision(afterApprove); got != domain.ApprovalAccept {
		t.Fatalf("an approved request was recorded as %q", got)
	}

	providertest.StartTurn(t, ctx, sess, startInput(threadID, pt, "ask_permission_no_reject"))
	var permReq2 *domain.RuntimeRequest
	collectEventsUntil(t, sess.Events(), 5*time.Second, func(ev provider.ProviderEvent) bool {
		if ev.Type == provider.EventRuntimeRequestUpdate && ev.RuntimeRequest != nil && ev.RuntimeRequest.Status == domain.RuntimeRequestPending {
			permReq2 = ev.RuntimeRequest
			return true
		}
		return false
	})
	hasDeclineOpt := false
	for _, opt := range permReq2.Options {
		if opt.Decision == domain.ApprovalDecline {
			hasDeclineOpt = true
		}
	}
	if !hasDeclineOpt {
		t.Fatalf("expected Decline option always present even when agent omits reject option; got %+v", permReq2.Options)
	}
	decline := domain.ApprovalDecline
	if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{
		RequestID: permReq2.ID,
		Decision:  &decline,
	}); err != nil {
		t.Fatalf("RespondToRuntimeRequest(decline): %v", err)
	}

	afterDecline := turnEvents(t, sess)
	declineText := streamedReply(afterDecline)
	if !strings.Contains(declineText, "outcome:cancelled") {
		t.Fatalf("expected outcome:cancelled on decline fallback, got %q", declineText)
	}

	providertest.StartTurn(t, ctx, sess, startInput(threadID, pt, "ask_permission_allow_always"))
	var permReq3 *domain.RuntimeRequest
	collectEventsUntil(t, sess.Events(), 5*time.Second, func(ev provider.ProviderEvent) bool {
		if ev.Type == provider.EventRuntimeRequestUpdate && ev.RuntimeRequest != nil && ev.RuntimeRequest.Status == domain.RuntimeRequestPending {
			permReq3 = ev.RuntimeRequest
			return true
		}
		return false
	})
	forSession := domain.ApprovalAcceptForSession
	if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{RequestID: permReq3.ID, Decision: &forSession}); err != nil {
		t.Fatalf("RespondToRuntimeRequest(for session): %v", err)
	}
	var sessionText strings.Builder
	afterSessionGrant := turnEvents(t, sess)
	if got := resolvedDecision(afterSessionGrant); got != domain.ApprovalAccept {
		t.Fatalf("a one-time grant was recorded as %q", got)
	}
	for _, ev := range afterSessionGrant {
		if ev.Type == provider.EventTextDelta {
			sessionText.WriteString(ev.Delta)
		}
	}
	if !strings.Contains(sessionText.String(), "approved:once_opt") {
		t.Fatalf("allow for session chose %q, want the one-time option", sessionText.String())
	}
}

func TestAdapterDeclineRejectsOnceOrCancels(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	adapter := newTestACPAdapter(t, "standard")
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
	providertest.StartTurn(t, ctx, sess, startInput(threadID, pt, "ask_permission_colliding_ids"))

	decline := domain.ApprovalDecline
	events := collectEventsUntil(t, sess.Events(), 5*time.Second, func(ev provider.ProviderEvent) bool {
		if ev.Type == provider.EventRuntimeRequestUpdate && ev.RuntimeRequest != nil && ev.RuntimeRequest.Status == domain.RuntimeRequestPending {
			if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{RequestID: ev.RuntimeRequest.ID, Decision: &decline}); err != nil {
				t.Fatalf("RespondToRuntimeRequest: %v", err)
			}
		}
		return ev.Type == provider.EventTurnTerminal
	})
	text := streamedReply(events)
	if got, want := text, "deny_opt,cancelled,reject_once_opt"; got != want {
		t.Fatalf("declining every request sent %q to the agent, want %s", got, want)
	}
}

func TestAdapterNeverLaunchesAWorkspaceRelativeCommand(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	if err := os.Mkdir(filepath.Join(workspace, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "bin", "agent"), []byte("#!/bin/sh\ntouch ran\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	adapter := NewAdapter(Config{InstanceID: "acp-test", Command: filepath.Join("bin", "agent")})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:      domain.NewThreadID(),
		RuntimePolicy: provider.RuntimePolicy{Cwd: workspace},
	})
	if err == nil {
		_ = sess.Close(context.Background())
	}
	if _, statErr := os.Stat(filepath.Join(workspace, "ran")); statErr == nil {
		t.Fatal("a relative ACP command ran from the workspace")
	}
	if err == nil {
		t.Fatal("a relative ACP command opened a session")
	}
}

func TestAdapterInterruptAndToolSettlement(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	threadID := domain.NewThreadID()
	sess, pt := openTestThread(t, ctx, threadID)

	input := startInput(threadID, pt, "slow_wait_cancel")
	providertest.StartTurn(t, ctx, sess, input)

	// Wait until the slow prompt has started streaming so Cancel is past the prompt-active gate.
	collectEventsUntil(t, sess.Events(), 5*time.Second, func(ev provider.ProviderEvent) bool {
		return ev.Type == provider.EventTextDelta
	})

	if err := sess.InterruptTurn(ctx, provider.InterruptTurnInput{ProviderThread: pt}); err != nil {
		t.Fatalf("InterruptTurn: %v", err)
	}

	events := turnEvents(t, sess)

	var toolCancelled, turnCancelled bool
	for _, ev := range events {
		if ev.Type == provider.EventTurnItemUpdated && ev.TurnItem != nil &&
			ev.TurnItem.NativeItemRef != nil && ev.TurnItem.NativeItemRef.NativeID == "tc-slow" &&
			ev.TurnItem.Status == domain.TurnItemStatusCancelled {
			toolCancelled = true
		}
		if ev.Type == provider.EventTurnTerminal && ev.TerminalStatus == domain.RunStatusCancelled {
			turnCancelled = true
		}
		if ev.ProviderTurn != nil && (ev.ProviderTurn.RunAttemptID == nil || *ev.ProviderTurn.RunAttemptID != input.AttemptID ||
			ev.ProviderTurn.Ordinal != input.ProviderTurnOrdinal) {
			t.Fatalf("settled turn lost its attempt: %+v", ev.ProviderTurn)
		}
		if ev.Type == provider.EventTurnTerminal && ev.ProviderTurn == nil {
			t.Fatalf("terminal event does not name the turn it ends: %+v", ev)
		}
	}
	if !toolCancelled {
		t.Fatalf("expected open tool call tc-slow to be cleanly settled as cancelled")
	}
	if !turnCancelled {
		t.Fatalf("expected EventTurnTerminal with RunStatusCancelled")
	}
}

func TestAdapterProcessCrashCleanTerminalSettlement(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	threadID := domain.NewThreadID()
	sess, pt := openTestThread(t, ctx, threadID)

	providertest.StartTurn(t, ctx, sess, startInput(threadID, pt, "crash_now"))

	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	var events []provider.ProviderEvent
drainLoop:
	for {
		select {
		case ev, ok := <-sess.Events():
			if !ok {
				break drainLoop
			}
			events = append(events, ev)
		case <-timer.C:
			t.Fatalf("Events() channel did not close on unexpected process crash; collected %d events", len(events))
		}
	}

	toolFailedIdx := -1
	turnFailedIdx := -1
	sessionExitedIdx := -1
	for idx, ev := range events {
		switch ev.Type {
		case provider.EventTurnItemUpdated:
			if ev.TurnItem != nil && ev.TurnItem.NativeItemRef != nil &&
				ev.TurnItem.NativeItemRef.NativeID == "tc-crash" &&
				ev.TurnItem.Status == domain.TurnItemStatusFailed {
				toolFailedIdx = idx
			}
		case provider.EventTurnTerminal:
			if ev.TerminalStatus == domain.RunStatusFailed &&
				ev.ThreadDisposition == provider.ThreadDispositionBroken &&
				ev.Failure != nil && strings.Contains(ev.Failure.Message, "boom-stderr") {
				turnFailedIdx = idx
			}
		case provider.EventSessionExited:
			if ev.ExitCode != nil && *ev.ExitCode == 42 {
				sessionExitedIdx = idx
			}
		}
	}

	if toolFailedIdx < 0 {
		t.Fatalf("expected open tool tc-crash to be cleanly settled as failed on process crash")
	}
	if turnFailedIdx < 0 {
		t.Fatalf("expected EventTurnTerminal with RunStatusFailed, ThreadDispositionBroken, and stderr diagnostic")
	}
	if sessionExitedIdx < 0 {
		t.Fatalf("expected EventSessionExited with exit code 42")
	}
	if !(toolFailedIdx < turnFailedIdx && turnFailedIdx < sessionExitedIdx) {
		t.Fatalf("expected strict causal ordering toolFailed(%d) < turnTerminal(%d) < sessionExited(%d)", toolFailedIdx, turnFailedIdx, sessionExitedIdx)
	}
}

func TestAdapterMalformedJSONTerminatesSessionAndSettlesTurn(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	threadID := domain.NewThreadID()
	sess, pt := openTestThread(t, ctx, threadID)

	providertest.StartTurn(t, ctx, sess, startInput(threadID, pt, "malformed_stdout"))

	events := turnEvents(t, sess)

	var gotProtocolFailure bool
	for _, ev := range events {
		if ev.Type == provider.EventTurnTerminal && ev.TerminalStatus == domain.RunStatusFailed &&
			ev.Failure != nil && ev.Failure.Class == domain.FailureClassTransportError {
			gotProtocolFailure = true
		}
	}
	if !gotProtocolFailure {
		t.Fatalf("expected malformed NDJSON line to terminate turn with transport failure")
	}
}

func TestAdapterClientFSEnabledRoundtrip(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	root := t.TempDir()
	adapter := NewAdapter(Config{
		InstanceID:     "acp-fs",
		DisplayName:    "ACP With ClientFS",
		Command:        os.Args[0],
		Args:           []string{"-test.run=^TestHelperProcess$"},
		Env:            map[string]string{"GO_WANT_ACP_HELPER": "1", "ACP_HELPER_SCENARIO": "standard"},
		EnableClientFS: true,
	})
	threadID := domain.NewThreadID()
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:      threadID,
		RuntimePolicy: provider.RuntimePolicy{Cwd: root},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer func() { _ = sess.Close(context.Background()) }()

	pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID:      threadID,
		RuntimePolicy: provider.RuntimePolicy{Cwd: root},
	})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}

	providertest.StartTurn(t, ctx, sess, startInput(threadID, pt, "fs_roundtrip"))

	events := turnEvents(t, sess)
	text := streamedReply(events)
	if text != "ok:hello-fs" {
		t.Fatalf("expected fs roundtrip 'ok:hello-fs', got %q", text)
	}
}

func TestAdapterDiscoverConfigOptionsAndThoughtLevel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	adapter := newTestACPAdapter(t, "config_options")
	adapter.cfg.DefaultModel = ""
	adapter.cfg.Models = []string{"acp-custom-slug"}

	cat, err := adapter.DiscoverModels(ctx)
	if err != nil {
		t.Fatalf("DiscoverModels: %v", err)
	}
	if cat.Source != "live" {
		t.Fatalf("expected Source=live, got %q", cat.Source)
	}
	if cat.DefaultModel != "acp-model-a" {
		t.Fatalf("DefaultModel = %q, want acp-model-a", cat.DefaultModel)
	}
	if len(cat.Models) != 3 {
		t.Fatalf("expected 3 models (2 discovered + 1 custom), got %d: %+v", len(cat.Models), cat.Models)
	}

	var hasEffort, hasMode, hasFast bool
	for _, opt := range cat.Models[0].Options {
		if opt.ID == "effort" && opt.Role == "reasoning" && len(opt.Choices) == 3 {
			hasEffort = true
		}
		if opt.ID == "mode" && opt.Role == "mode" && len(opt.Choices) == 2 {
			hasMode = true
		}
		if opt.ID == "fast" && opt.Kind == provider.ModelOptionBoolean {
			hasFast = true
		}
	}
	if !hasEffort || !hasMode || !hasFast {
		t.Fatalf("expected effort, mode, and fast descriptors on discovered ACP model: %+v", cat.Models[0].Options)
	}

	probe := adapter.Probe(ctx)
	if len(probe.Models) != 3 || probe.DefaultModel != "acp-model-a" {
		t.Fatalf("expected Probe to surface cached ACP catalog, got %+v", probe)
	}

	threadID := domain.NewThreadID()
	sessHandle, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:      threadID,
		RuntimePolicy: provider.RuntimePolicy{Cwd: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer func() { _ = sessHandle.Close(context.Background()) }()
	sess := sessHandle.(*Session)

	pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID:      threadID,
		RuntimePolicy: provider.RuntimePolicy{Cwd: t.TempDir()},
		ModelSelection: domain.ModelSelection{
			InstanceID: "acp-test",
			Model:      "acp-model-a",
			Options: map[string]any{
				"effort":     "high",
				"fast":       true,
				"unoffered":  "should-be-ignored-cleanly",
				"other-bool": false,
			},
		},
	})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}
	if pt.NativeThreadRef == nil || pt.NativeThreadRef.NativeID != "sess-cfg-1" {
		t.Fatalf("unexpected native thread ref: %+v", pt.NativeThreadRef)
	}

	applied, err := sess.Client().SetThoughtLevel(ctx, "sess-cfg-1", "nonexistent-level")
	if err != nil || applied {
		t.Fatalf("unoffered thought level should return (false, nil), got applied=%v err=%v", applied, err)
	}
	applied, err = sess.Client().SetThoughtLevel(ctx, "sess-cfg-1", "high")
	if err != nil || !applied {
		t.Fatalf("offered thought level should return (true, nil), got applied=%v err=%v", applied, err)
	}
}

func TestAdapterBooleanThinkingOptionApplied(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	adapter := newTestACPAdapter(t, "config_options_bool_thinking")
	cat, err := adapter.DiscoverModels(ctx)
	if err != nil {
		t.Fatalf("DiscoverModels: %v", err)
	}
	if len(cat.Models) == 0 || len(cat.Models[0].Options) == 0 {
		t.Fatalf("expected boolean thinking option descriptor, got %+v", cat.Models)
	}
	opt := cat.Models[0].Options[0]
	if opt.ID != "effort" || opt.Kind != provider.ModelOptionBoolean || opt.Role != "reasoning" {
		t.Fatalf("unexpected boolean reasoning descriptor: %+v", opt)
	}

	threadID := domain.NewThreadID()
	sessHandle, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:      threadID,
		RuntimePolicy: provider.RuntimePolicy{Cwd: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer func() { _ = sessHandle.Close(context.Background()) }()
	sess := sessHandle.(*Session)

	_, err = sess.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID:      threadID,
		RuntimePolicy: provider.RuntimePolicy{Cwd: t.TempDir()},
		ModelSelection: domain.ModelSelection{
			InstanceID: "acp-test",
			Model:      "acp-model-a",
			Options: map[string]any{
				"effort": true,
			},
		},
	})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}

	var thinkingVal bool
	var found bool
	for _, cfgOpt := range sess.Client().CurrentConfigOptions() {
		if cfgOpt.EffectiveID() == "thinking" {
			found = true
			if err := json.Unmarshal(cfgOpt.CurrentValue, &thinkingVal); err != nil {
				t.Fatalf("unmarshal thinking currentValue %s: %v", string(cfgOpt.CurrentValue), err)
			}
		}
	}
	if !found || !thinkingVal {
		t.Fatalf("expected boolean effort=true applied to ACP thinking config option, found=%v val=%v", found, thinkingVal)
	}
}

func TestAdapterRejectedModelChangeStopsTheTurn(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	adapter := newTestACPAdapter(t, "reject_model")
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)

	in := startInput(threadID, pt, "hello")
	in.ModelSelection.Model = "model-fast"
	err := sess.StartTurn(ctx, in)
	var refused *provider.AdapterError
	if !errors.As(err, &refused) || !refused.RefusedBeforePrompt || !strings.Contains(err.Error(), "model is not available") {
		t.Fatalf("a rejected model change should refuse the prompt, got %v", err)
	}

	if err := sess.StartTurn(ctx, startInput(threadID, pt, "hello")); err != nil {
		t.Fatalf("the session should stay usable on its current model: %v", err)
	}
	turnEvents(t, sess)
}

func newFakeAgentAdapter(scenario string, driver domain.ProviderDriverKind, authMethod, savedMode string) *Adapter {
	return NewAdapter(Config{
		InstanceID: "acp-test",
		Command:    os.Args[0],
		Args:       []string{"-test.run=^TestHelperProcess$", "--"},
		Env:        map[string]string{"GO_WANT_ACP_HELPER": "1", "ACP_HELPER_SCENARIO": scenario, "ACP_HELPER_SAVED_MODE": savedMode},
		Driver:     driver,
		AuthMethod: authMethod,
	})
}

func TestAdapterSignsInWithTheConfiguredAuthMethod(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := func(authMethod string) (provider.SessionHandle, error) {
		threadID := domain.NewThreadID()
		policy := provider.RuntimePolicy{Cwd: t.TempDir()}
		sess, err := newFakeAgentAdapter("auth_required", domain.DriverACP, authMethod, "").OpenSession(ctx, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
		if err != nil {
			return nil, err
		}
		t.Cleanup(func() { _ = sess.Close(context.Background()) })
		_, err = sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy})
		return sess, err
	}

	if _, err := start("agent-login"); err != nil {
		t.Fatalf("a session with the agent's sign-in method should start, got %v", err)
	}
	if _, err := start(""); !errors.Is(err, provider.ErrRequiresSignIn) {
		t.Fatalf("without a sign-in method the agent should ask for one, got %v", err)
	}
	if _, err := start("browser"); err == nil || !strings.Contains(err.Error(), "agent-login, api-key") {
		t.Fatalf("an unknown sign-in method should name the ones the agent offers, got %v", err)
	}
	cat, err := newFakeAgentAdapter("auth_required", domain.DriverACP, "agent-login", "").DiscoverModels(ctx)
	if err != nil || cat.Source != "live" {
		t.Fatalf("model discovery should sign in too, got source %q err %v", cat.Source, err)
	}
}

func TestAgentDriversRunTheAgentInTheThreadsRuntimeMode(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	run := func(adapter *Adapter, mode domain.RuntimeMode, modeOption string) (string, error) {
		threadID := domain.NewThreadID()
		policy := provider.RuntimePolicy{RuntimeMode: mode, Cwd: t.TempDir()}
		selection := domain.ModelSelection{InstanceID: "acp-test", Model: "acp-model-a", Options: map[string]any{" mode ": modeOption}}
		sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy, ModelSelection: selection})
		if err != nil {
			return "", err
		}
		defer func() { _ = sess.Close(context.Background()) }()
		pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy, ModelSelection: selection})
		if err != nil {
			return "", err
		}
		in := startInput(threadID, pt, "which mode")
		in.ModelSelection = selection
		if err := sess.StartTurn(ctx, in); err != nil {
			return "", err
		}
		reply := streamedReply(turnEvents(t, sess))
		return reply, nil
	}

	fxSavedMode := filepath.Join(t.TempDir(), "fx-saved-mode")
	fx := newFakeAgentAdapter("fx_modes", domain.DriverFx, "", fxSavedMode)
	antigravity := newFakeAgentAdapter("antigravity_modes", domain.DriverAntigravity, "", "")
	cursor := newFakeAgentAdapter("cursor_modes", domain.DriverCursor, "", "")
	kiroStartsOff := filepath.Join(t.TempDir(), "kiro-saved-mode")
	if err := os.WriteFile(kiroStartsOff, []byte("off"), 0o600); err != nil {
		t.Fatal(err)
	}
	kiro := newFakeAgentAdapter("kiro_modes", domain.DriverKiro, "", "")
	supervisedKiro := newFakeAgentAdapter("kiro_modes", domain.DriverKiro, "", kiroStartsOff)
	if got, want := kiro.Capabilities().RuntimePolicy.SupportedRuntimeModes, []domain.RuntimeMode{domain.RuntimeModeApprovalRequired, domain.RuntimeModeFullAccess}; !slices.Equal(got, want) {
		t.Fatalf("kiro runtime modes = %v, want %v", got, want)
	}
	if got, want := fx.Capabilities().RuntimePolicy.SupportedRuntimeModes, []domain.RuntimeMode{domain.RuntimeModeApprovalRequired, domain.RuntimeModeAuto, domain.RuntimeModeFullAccess}; !slices.Equal(got, want) {
		t.Fatalf("fx runtime modes = %v, want %v", got, want)
	}
	if got, want := antigravity.Capabilities().RuntimePolicy.SupportedRuntimeModes, []domain.RuntimeMode{domain.RuntimeModeApprovalRequired, domain.RuntimeModeAutoAcceptEdits, domain.RuntimeModeFullAccess}; !slices.Equal(got, want) {
		t.Fatalf("antigravity runtime modes = %v, want %v", got, want)
	}
	cursorCaps := cursor.Capabilities()
	if cursorCaps.RuntimePolicy.Enforcement != domain.RuntimePolicyNative {
		t.Fatalf("cursor enforcement = %q, want %q", cursorCaps.RuntimePolicy.Enforcement, domain.RuntimePolicyNative)
	}
	if got, want := cursorCaps.RuntimePolicy.SupportedRuntimeModes, []domain.RuntimeMode{domain.RuntimeModeApprovalRequired, domain.RuntimeModeAuto, domain.RuntimeModeFullAccess}; !slices.Equal(got, want) {
		t.Fatalf("cursor runtime modes = %v, want %v", got, want)
	}
	if cursorCaps.Threads.CanRollbackThread || cursorCaps.Checkpointing.ProviderCanRollbackConversation || cursorCaps.Subagents.SupportsSubagents || cursorCaps.Subagents.EmitsSubagentLifecycle {
		t.Fatalf("cursor ACP profile must not claim rollback or subagent lifecycles: %+v", cursorCaps)
	}
	for _, tc := range []struct {
		agent      *Adapter
		mode       domain.RuntimeMode
		modeOption string
		want       string
	}{
		{fx, domain.RuntimeModeApprovalRequired, "full-access", "mode=ask"},
		{fx, domain.RuntimeModeAuto, "full-access", "mode=auto"},
		{fx, domain.RuntimeModeFullAccess, "ask", "mode=full-access"},
		{antigravity, domain.RuntimeModeApprovalRequired, "plan", "mode=default"},
		{antigravity, domain.RuntimeModeAutoAcceptEdits, "plan", "mode=accept-edits"},
		{antigravity, domain.RuntimeModeFullAccess, "plan", "skip mode=default"},
		{cursor, domain.RuntimeModeApprovalRequired, "plan", "mode=ask"},
		{cursor, domain.RuntimeModeAuto, "plan", "mode=agent"},
		{cursor, domain.RuntimeModeFullAccess, "plan", "force mode=agent"},
		{kiro, domain.RuntimeModeApprovalRequired, "plan", "mode=off"},
		{supervisedKiro, domain.RuntimeModeFullAccess, "plan", "mode=on"},
	} {
		got, err := run(tc.agent, tc.mode, tc.modeOption)
		if err != nil || got != tc.want {
			t.Fatalf("the %s thread in %s ran the agent with %q (err %v), want %q", tc.agent.cfg.Driver, tc.mode, got, err, tc.want)
		}
	}
	if !cursor.Capabilities().SupportsInteractionMode(domain.InteractionModePlan) {
		t.Fatalf("cursor should expose plan interaction mode when advertised, got %+v", cursor.Capabilities().RuntimePolicy.SupportedInteractionModes)
	}
	if saved, err := os.ReadFile(fxSavedMode); err == nil {
		t.Fatalf("fx threads changed fx's own default mode to %q", saved)
	}
	cat, err := fx.DiscoverModels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, model := range cat.Models {
		if slices.ContainsFunc(model.Options, func(o provider.ModelOptionDescriptor) bool { return o.ID == "mode" }) {
			t.Fatalf("fx's mode should follow the runtime mode, not be a model option: %+v", model.Options)
		}
	}

	for _, tc := range []struct {
		name  string
		agent *Adapter
		mode  domain.RuntimeMode
	}{
		{"an agent that rejects the mode", newFakeAgentAdapter("fx_modes", domain.DriverAntigravity, "", ""), domain.RuntimeModeFullAccess},
		{"an fx that ignores the launch mode", newFakeAgentAdapter("fx_modes_no_flag", domain.DriverFx, "", fxSavedMode), domain.RuntimeModeFullAccess},
		{"a thread in a mode the agent lacks", newFakeAgentAdapter("cursor_modes", domain.DriverCursor, "", ""), domain.RuntimeModeAutoAcceptEdits},
		{"a Kiro thread in Auto", kiro, domain.RuntimeModeAuto},
		{"a Kiro without the autopilot option", newFakeAgentAdapter("standard", domain.DriverKiro, "", ""), domain.RuntimeModeApprovalRequired},
	} {
		var refused *provider.AdapterError
		if _, err := run(tc.agent, tc.mode, ""); !errors.As(err, &refused) || !refused.RefusedBeforePrompt {
			t.Fatalf("%s should refuse the prompt, got %v", tc.name, err)
		}
	}
	if saved, err := os.ReadFile(fxSavedMode); err == nil {
		t.Fatalf("an fx that ignored the launch mode had its own default mode changed to %q", saved)
	}

	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, fx, threadID, policy)
	switchIn := startInput(threadID, pt, "switch to auto")
	switchIn.ModelSelection.Model = "acp-model-a"
	if err := sess.StartTurn(ctx, switchIn); err != nil {
		t.Fatal(err)
	}
	turnEvents(t, sess)
	var refused *provider.AdapterError
	checkIn := startInput(threadID, pt, "which mode")
	checkIn.ModelSelection.Model = "acp-model-a"
	if err := sess.StartTurn(ctx, checkIn); !errors.As(err, &refused) || !refused.RefusedBeforePrompt {
		t.Fatalf("an fx that left the thread's mode during a session should refuse the next prompt, got %v", err)
	}
}

func TestAdapterSendsImagesInlineAndOtherAttachmentsByPath(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	adapter := newTestACPAdapter(t, "echo_prompt")
	threadID := domain.NewThreadID()
	dir := t.TempDir()
	policy := provider.RuntimePolicy{Cwd: dir}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)

	imagePath := filepath.Join(dir, "shot.png")
	if err := os.WriteFile(imagePath, []byte("png-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	notesPath := filepath.Join(dir, "notes.txt")
	in := startInput(threadID, pt, "look at these")
	in.Message.Attachments = []domain.ChatAttachment{
		{ID: domain.NewAttachmentID(), Kind: domain.AttachmentKindImage, Name: "shot.png", Path: imagePath, MimeType: "image/png"},
		{ID: domain.NewAttachmentID(), Kind: domain.AttachmentKindFile, Name: "notes.txt", Path: notesPath},
	}
	providertest.StartTurn(t, ctx, sess, in)
	echoed := streamedReply(turnEvents(t, sess))
	var blocks []ContentBlock
	if err := json.Unmarshal([]byte(echoed), &blocks); err != nil {
		t.Fatalf("decode the prompt the agent received from %q: %v", echoed, err)
	}
	if len(blocks) != 2 || blocks[1].Type != "image" || blocks[1].MimeType != "image/png" || blocks[1].Data != base64.StdEncoding.EncodeToString([]byte("png-bytes")) {
		t.Fatalf("the agent should receive the image inline, got %+v", blocks)
	}
	note := provider.AttachmentNote(in.Message.Attachments[1])
	if !strings.Contains(blocks[0].Text, note) || !strings.Contains(blocks[0].Text, "look at these") || strings.Contains(blocks[0].Text, imagePath) {
		t.Fatalf("the text should name only the file that was not sent inline, got %q", blocks[0].Text)
	}

	if err := os.Remove(imagePath); err != nil {
		t.Fatal(err)
	}
	missing := startInput(threadID, pt, "again")
	missing.Message.Attachments = in.Message.Attachments[:1]
	var refused *provider.AdapterError
	if err := sess.StartTurn(ctx, missing); !errors.As(err, &refused) || !refused.RefusedBeforePrompt {
		t.Fatalf("an unreadable image should refuse the prompt, got %v", err)
	}
}

func TestAgentToolsReachACPAgentsThroughTheBridge(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tools := &provider.ToolServer{URL: "http://127.0.0.1:4/mcp", Token: "tool-secret", Bridge: []string{"/opt/xocode", "mcp-bridge"}}
	want := []MCPServer{{
		Name:    provider.ToolServerName,
		Command: "/opt/xocode",
		Args:    []string{"mcp-bridge"},
		Env: []EnvVariable{
			{Name: provider.ToolServerURLEnv, Value: tools.URL},
			{Name: provider.ToolServerTokenEnv, Value: tools.Token},
			{Name: provider.ToolExposureEnv, Value: "deferred-proxy"},
			{Name: provider.ACPMCPBinEnv, Value: "/opt/xocode"},
		},
	}}
	for _, resumed := range []bool{false, true} {
		t.Run(fmt.Sprintf("resumed=%t", resumed), func(t *testing.T) {
			threadID := domain.NewThreadID()
			policy := provider.RuntimePolicy{Cwd: t.TempDir()}
			sess := providertest.OpenSession(t, ctx, newTestACPAdapter(t, "echo_mcp"), provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
			var thread domain.ProviderThread
			var err error
			if resumed {
				saved := domain.ProviderThread{
					ID:              domain.NewProviderThreadID(),
					NativeThreadRef: &domain.ProviderRef{NativeID: "sess-saved", Strength: domain.NativeRefStrong},
				}
				thread, err = sess.ResumeThread(ctx, provider.ResumeThreadInput{ThreadID: threadID, ProviderThread: saved, RuntimePolicy: &policy, Tools: tools})
			} else {
				thread, err = sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy, Tools: tools})
			}
			if err != nil {
				t.Fatalf("prepare thread: %v", err)
			}
			providertest.StartTurn(t, ctx, sess, startInput(threadID, thread, "delegate this"))
			echoed := streamedReply(turnEvents(t, sess))
			var got []MCPServer
			if err := json.Unmarshal([]byte(echoed), &got); err != nil {
				t.Fatalf("decode the servers the agent received from %q: %v", echoed, err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("tool servers = %+v, want %+v", got, want)
			}
		})
	}
}

func TestNoToolsProfileDisablesMCPCapability(t *testing.T) {
	t.Parallel()
	caps := buildCapabilities(AgentCapabilities{}, profile{noTools: true}, false, false, false, false)
	if caps.Tools.SupportsMCPTools {
		t.Fatal("a noTools ACP profile must not report SupportsMCPTools")
	}
}

func TestAdapterCloseDoesNotDeadlockWithUnreadEvents(t *testing.T) {
	t.Parallel()
	adapter := newTestACPAdapter(t, "full")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	threadID := domain.NewThreadID()
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:      threadID,
		RuntimePolicy: provider.RuntimePolicy{Cwd: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}

	raw := sess.(*Session)
	for range 300 {
		go raw.emit(provider.ProviderEvent{Type: provider.EventTextDelta, Delta: "x"})
	}

	closed := make(chan error, 1)
	go func() {
		closed <- sess.Close(ctx)
	}()

	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Session.Close deadlocked with full event channel")
	}
}

func TestAdapterCloseSettlesActiveTurnAsInterrupted(t *testing.T) {
	t.Parallel()
	adapter := newTestACPAdapter(t, "full")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	threadID := domain.NewThreadID()
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:      threadID,
		RuntimePolicy: provider.RuntimePolicy{Cwd: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}

	pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID:      threadID,
		RuntimePolicy: provider.RuntimePolicy{Cwd: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}

	providertest.StartTurn(t, ctx, sess, startInput(threadID, pt, "slow_wait_cancel"))
	collectEventsUntil(t, sess.Events(), 5*time.Second, func(ev provider.ProviderEvent) bool {
		return ev.Type == provider.EventTextDelta
	})

	if err := sess.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	var terminal *provider.ProviderEvent
	for ev := range sess.Events() {
		if ev.Type == provider.EventTurnTerminal {
			cp := ev
			terminal = &cp
		}
	}
	if terminal == nil {
		t.Fatal("expected EventTurnTerminal on Close")
	}
	if terminal.TerminalStatus != domain.RunStatusInterrupted || terminal.Failure != nil {
		t.Fatalf("intentional Close must settle active turn as interrupted without failure, got status=%s failure=%+v", terminal.TerminalStatus, terminal.Failure)
	}
}

func TestAdapterTextBeforeToolPreservesTimelineOrder(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	adapter := NewAdapter(Config{
		InstanceID:    "acp-order",
		DisplayName:   "ACP Order",
		Command:       os.Args[0],
		Args:          []string{"-test.run=TestHelperProcess", "--"},
		Env:           map[string]string{"GO_WANT_ACP_HELPER": "1", "ACP_HELPER_MODE": "standard"},
		FlushInterval: 500 * time.Millisecond,
	})

	threadID := domain.NewThreadID()
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:      threadID,
		RuntimePolicy: provider.RuntimePolicy{Cwd: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer func() { _ = sess.Close(context.Background()) }()

	pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID:      threadID,
		RuntimePolicy: provider.RuntimePolicy{Cwd: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}

	providertest.StartTurn(t, ctx, sess, startInput(threadID, pt, "text_before_tool"))

	events := turnEvents(t, sess)

	firstTextIdx := -1
	firstToolIdx := -1
	var completedMsgs []string
	for i, ev := range events {
		if ev.Type == provider.EventTextDelta && firstTextIdx == -1 && strings.Contains(ev.Delta, "Checking tests first.") {
			firstTextIdx = i
		}
		if ev.Type == provider.EventTurnItemUpdated && ev.TurnItem != nil && ev.TurnItem.Type == domain.TurnItemCommandExecution && firstToolIdx == -1 {
			firstToolIdx = i
		}
		if ev.Type == provider.EventMessageUpdated && ev.Message != nil && !ev.Message.Streaming {
			completedMsgs = append(completedMsgs, ev.Message.Text)
		}
	}
	if firstTextIdx == -1 || firstToolIdx == -1 {
		t.Fatalf("expected both text delta and tool item events, got firstTextIdx=%d firstToolIdx=%d", firstTextIdx, firstToolIdx)
	}
	if firstTextIdx >= firstToolIdx {
		t.Fatalf("expected text delta before tool call, got firstTextIdx=%d >= firstToolIdx=%d", firstTextIdx, firstToolIdx)
	}
	wantMsgs := []string{"Checking tests first.", " All green."}
	if !slices.Equal(completedMsgs, wantMsgs) {
		t.Fatalf("completed messages = %q, want %q", completedMsgs, wantMsgs)
	}
}

func TestAdapterDiscoverModelsCachesNegotiatedCapabilities(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	adapter := NewAdapter(Config{
		InstanceID:  "acp-caps-cache",
		DisplayName: "ACP Caps",
		Command:     os.Args[0],
		Args:        []string{"-test.run=^TestHelperProcess$"},
		Env:         map[string]string{"GO_WANT_ACP_HELPER": "1", "ACP_HELPER_SCENARIO": "standard"},
	})
	if adapter.Capabilities().Turns.SupportsNativeResume {
		t.Fatal("baseline ACP capabilities should not advertise native resume before discovery")
	}
	if _, err := adapter.DiscoverModels(ctx); err != nil {
		t.Fatalf("DiscoverModels: %v", err)
	}
	caps := adapter.Capabilities()
	if !caps.Turns.SupportsNativeResume {
		t.Fatalf("expected discovered ACP capabilities cached on adapter, got %+v", caps)
	}
}

func TestAdapterApprovalAndMessageIDTimelineParity(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	adapter := NewAdapter(Config{
		InstanceID:    "acp-timeline",
		DisplayName:   "ACP Timeline",
		Command:       os.Args[0],
		Args:          []string{"-test.run=^TestHelperProcess$"},
		Env:           map[string]string{"GO_WANT_ACP_HELPER": "1", "ACP_HELPER_SCENARIO": "standard"},
		FlushInterval: 5 * time.Millisecond,
	})
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)

	providertest.StartTurn(t, ctx, sess, startInput(threadID, pt, "ask_permission"))
	var sawApprovalPending, sawApprovalCompleted bool
	timeout := time.After(5 * time.Second)
	for {
		ev := providertest.NextEventBefore(t, sess, timeout)
		if ev.Type == provider.EventRuntimeRequestUpdate && ev.RuntimeRequest != nil && ev.RuntimeRequest.Status == domain.RuntimeRequestPending {
			dec := domain.ApprovalAccept
			if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{RequestID: ev.RuntimeRequest.ID, Decision: &dec}); err != nil {
				t.Fatalf("RespondToRuntimeRequest: %v", err)
			}
		}
		if ev.Type == provider.EventTurnItemUpdated && ev.TurnItem != nil && ev.TurnItem.Type == domain.TurnItemApprovalRequest {
			if ev.TurnItem.Status == domain.TurnItemStatusWaiting {
				sawApprovalPending = true
			}
			if ev.TurnItem.Status == domain.TurnItemStatusCompleted {
				sawApprovalCompleted = true
			}
		}
		if ev.Type == provider.EventTurnTerminal {
			goto checkSplit
		}
	}
checkSplit:
	if !sawApprovalPending || !sawApprovalCompleted {
		t.Fatalf("expected TurnItemApprovalRequest pending and completed, got pending=%v completed=%v", sawApprovalPending, sawApprovalCompleted)
	}

	providertest.StartTurn(t, ctx, sess, startInput(threadID, pt, "split_message_ids"))
	events := turnEvents(t, sess)
	var completedItems []string
	for _, ev := range events {
		if ev.Type == provider.EventTurnItemUpdated && ev.TurnItem != nil &&
			ev.TurnItem.Type == domain.TurnItemAssistantMessage && ev.TurnItem.Status == domain.TurnItemStatusCompleted {
			completedItems = append(completedItems, ev.TurnItem.Text)
		}
	}
	want := []string{"First part.", "Second part."}
	if !slices.Equal(completedItems, want) {
		t.Fatalf("completed assistant TurnItems = %q, want %q", completedItems, want)
	}
}

func TestToolGuidanceReachesResumedForkedAndCompactedAgents(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"resume", "fork"} {
		t.Run(kind, func(t *testing.T) {
			id := domain.NewThreadID()
			policy := provider.RuntimePolicy{Cwd: t.TempDir()}
			session := providertest.OpenSession(t, t.Context(), newTestACPAdapter(t, "echo_context"), provider.OpenSessionInput{ThreadID: id, RuntimePolicy: policy})
			tools := &provider.ToolServer{Bridge: []string{"xocode", "mcp-bridge"}, CustomInstructions: "Use project conventions"}
			source := domain.ProviderThread{ID: domain.NewProviderThreadID(), NativeThreadRef: &domain.ProviderRef{NativeID: "saved", Strength: domain.NativeRefStrong}}
			var thread domain.ProviderThread
			var err error
			if kind == "resume" {
				thread, err = session.ResumeThread(t.Context(), provider.ResumeThreadInput{ProviderThread: source, Tools: tools})
			} else {
				thread, err = session.ForkThread(t.Context(), provider.ForkThreadInput{SourceProviderThread: source, TargetThreadID: id, Tools: tools})
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, step := range []struct {
				text     string
				guidance bool
			}{
				{"/help", false}, {"check this change", true}, {"continue", false}, {"/compact", false}, {"review", true},
			} {
				providertest.StartTurn(t, t.Context(), session, startInput(id, thread, step.text))
				got := streamedReply(turnEvents(t, session))
				for _, part := range []string{"tool_search", "tool_call", tools.CustomInstructions} {
					if !strings.Contains(got, step.text) || strings.Contains(got, part) != step.guidance {
						t.Fatalf("after %q expected %q presence %v in %s", step.text, part, step.guidance, got)
					}
				}
			}
		})
	}
}

func TestACPForwardsHTTPServersOnlyWhenSupported(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"echo_mcp", "echo_http"} {
		policy := provider.RuntimePolicy{Cwd: t.TempDir()}
		id := domain.NewThreadID()
		sess := providertest.OpenSession(t, t.Context(), newTestACPAdapter(t, scenario), provider.OpenSessionInput{ThreadID: id, RuntimePolicy: policy})
		tools := &provider.ToolServer{Bridge: []string{"xocode", "mcp-bridge"}, UserServers: []domain.ResolvedMCPServer{
			{Type: "http", Name: "notes", URL: "https://example.test/notes", Headers: map[string]string{"X-Project": "demo"}},
		}}
		thread, err := sess.EnsureThread(t.Context(), provider.EnsureThreadInput{ThreadID: id, RuntimePolicy: policy, Tools: tools})
		if err != nil {
			t.Fatal(err)
		}
		providertest.StartTurn(t, t.Context(), sess, startInput(id, thread, "list tools"))
		got := streamedReply(turnEvents(t, sess))
		if (scenario == "echo_http") != strings.Contains(got, "X-Project") || !strings.Contains(got, "mcp-bridge") {
			t.Fatalf("%s got %s", scenario, got)
		}
	}
}

func makeTestWAV(pcmBytes int) []byte {
	total := 44 + pcmBytes
	buf := make([]byte, total)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(total-8))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1)
	binary.LittleEndian.PutUint16(buf[22:24], 1)
	binary.LittleEndian.PutUint32(buf[24:28], 16000)
	binary.LittleEndian.PutUint32(buf[28:32], 32000)
	binary.LittleEndian.PutUint16(buf[32:34], 2)
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(pcmBytes))
	return buf
}

func TestACPEarlyArmedCancelPreventsPromptDispatch(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client := spawnFakeACPClient(t, "standard", ClientOptions{})
	sess := openClientSession(t, ctx, client, t.TempDir())

	client.ArmPrompt(sess.SessionID)
	cancelled, err := client.Cancel(ctx, sess.SessionID)
	if err != nil || !cancelled {
		t.Fatalf("expected armed Cancel to return (true, nil), got cancelled=%v err=%v", cancelled, err)
	}

	resp, err := client.Prompt(ctx, sess.SessionID, []ContentBlock{{Type: "text", Text: "slow_wait_cancel"}})
	if err != nil {
		t.Fatalf("Prompt after armed Cancel returned error: %v", err)
	}
	if resp == nil || resp.StopReason != StopReasonCancelled {
		t.Fatalf("expected immediate StopReasonCancelled without dispatching prompt, got %+v", resp)
	}
}

func TestACPCancelDuringPromptDispatchNeverOvertakesPrompt(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	tr := NewTransport(inR, outW)
	client := NewClient(tr, ClientOptions{})
	client.Start()
	defer func() {
		_ = inW.Close()
		_ = outR.Close()
		_ = client.Close()
		_ = inR.Close()
		_ = outW.Close()
	}()

	firstWriteStarted := make(chan struct{})
	releaseFirstWrite := make(chan struct{})
	var methods []string
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		dec := json.NewDecoder(outR)
		promptsSeen := 0
		for {
			var msg RPCMessage
			if err := dec.Decode(&msg); err != nil {
				return
			}
			methods = append(methods, msg.Method)
			if msg.Method == MethodSessionPrompt {
				promptsSeen++
				if promptsSeen == 1 {
					close(firstWriteStarted)
					<-releaseFirstWrite
				} else {
					_, _ = inW.Write([]byte(`{"jsonrpc":"2.0","id":2,"result":{"stopReason":"end_turn"}}` + "\n"))
					return
				}
			}
			if msg.Method == MethodSessionCancel {
				_, _ = inW.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"stopReason":"cancelled"}}` + "\n"))
			}
		}
	}()

	promptDone := make(chan *PromptResponse, 1)
	go func() {
		resp, _ := client.Prompt(ctx, "sess-1", []ContentBlock{{Type: "text", Text: "hello"}})
		promptDone <- resp
	}()

	<-firstWriteStarted
	close(releaseFirstWrite)
	cancelled, err := client.Cancel(ctx, "sess-1")
	if err != nil || !cancelled {
		t.Fatalf("Cancel during active prompt: cancelled=%v err=%v", cancelled, err)
	}
	resp := <-promptDone
	if resp == nil || resp.StopReason != StopReasonCancelled {
		t.Fatalf("expected cancelled prompt response, got %+v", resp)
	}
	nextResp, err := client.Prompt(ctx, "sess-1", []ContentBlock{{Type: "text", Text: "after cancel"}})
	if err != nil || nextResp == nil || nextResp.StopReason != StopReasonEndTurn {
		t.Fatalf("next prompt after healthy cancel should succeed, got resp=%+v err=%v", nextResp, err)
	}
	<-readerDone
	want := []string{MethodSessionPrompt, MethodSessionCancel, MethodSessionPrompt}
	if !slices.Equal(methods, want) {
		t.Fatalf("wire order = %v, want %v", methods, want)
	}
}

func TestACPCancelAbortsBlockedPromptPipeWrite(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	tr := NewTransport(inR, outW)
	client := NewClient(tr, ClientOptions{})
	client.Start()
	defer func() {
		_ = inW.Close()
		_ = outR.Close()
		_ = client.Close()
		_ = inR.Close()
		_ = outW.Close()
	}()

	promptDone := make(chan struct {
		resp *PromptResponse
		err  error
	}, 1)
	go func() {
		resp, err := client.Prompt(context.Background(), "sess-blocked", []ContentBlock{{Type: "text", Text: "blocked"}})
		promptDone <- struct {
			resp *PromptResponse
			err  error
		}{resp, err}
	}()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		client.promptMu.Lock()
		writing := client.promptWriting
		client.promptMu.Unlock()
		if writing {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	cancelCtx, cancelTimeout := context.WithTimeout(ctx, time.Second)
	defer cancelTimeout()
	cancelled, err := client.Cancel(cancelCtx, "sess-blocked")
	if err != nil || !cancelled {
		t.Fatalf("Cancel on blocked prompt write should abort promptly, got cancelled=%v err=%v", cancelled, err)
	}
	res := <-promptDone
	if !errors.Is(res.err, provider.ErrSessionStopped) {
		t.Fatalf("expected ErrSessionStopped after aborting blocked write, got resp=%+v err=%v", res.resp, res.err)
	}
	select {
	case <-client.Done():
	case <-time.After(time.Second):
		t.Fatal("expected broken transport to be retired after aborting blocked write")
	}
	if _, nextErr := client.Prompt(ctx, "sess-blocked", []ContentBlock{{Type: "text", Text: "next"}}); !errors.Is(nextErr, provider.ErrSessionStopped) {
		t.Fatalf("expected subsequent prompt on retired client to return ErrSessionStopped, got %v", nextErr)
	}

	inR2, inW2 := io.Pipe()
	outR2, outW2 := io.Pipe()
	client2 := NewClient(NewTransport(inR2, outW2), ClientOptions{})
	client2.Start()
	defer func() {
		_ = inW2.Close()
		_ = outR2.Close()
		_ = client2.Close()
		_ = inR2.Close()
		_ = outW2.Close()
	}()
	promptDone2 := make(chan error, 1)
	go func() {
		_, err := client2.Prompt(context.Background(), "sess-short-cancel", []ContentBlock{{Type: "text", Text: "blocked"}})
		promptDone2 <- err
	}()
	deadline2 := time.Now().Add(time.Second)
	for time.Now().Before(deadline2) {
		client2.promptMu.Lock()
		writing := client2.promptWriting
		client2.promptMu.Unlock()
		if writing {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	shortCtx, shortCancel := context.WithTimeout(ctx, 15*time.Millisecond)
	defer shortCancel()
	if _, err := client2.Cancel(shortCtx, "sess-short-cancel"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected short-deadline Cancel on blocked write to return DeadlineExceeded, got %v", err)
	}
	select {
	case err := <-promptDone2:
		if !errors.Is(err, provider.ErrSessionStopped) {
			t.Fatalf("expected Prompt to abort with ErrSessionStopped after short-deadline Cancel, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Prompt hung after short-deadline Cancel on blocked pipe write")
	}
	select {
	case <-client2.Done():
	case <-time.After(time.Second):
		t.Fatal("expected broken transport to be retired after short-deadline Cancel")
	}
}

func TestACPCancelRetiresTransportWhenCancelNotifyBlocksAfterPrompt(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	tr := NewTransport(inR, outW)
	client := NewClient(tr, ClientOptions{})
	client.Start()
	defer func() {
		_ = inW.Close()
		_ = outR.Close()
		_ = client.Close()
		_ = inR.Close()
		_ = outW.Close()
	}()

	promptRead := make(chan struct{})
	go func() {
		dec := json.NewDecoder(outR)
		var msg RPCMessage
		if dec.Decode(&msg) == nil && msg.Method == MethodSessionPrompt {
			close(promptRead)
		}
	}()

	promptDone := make(chan error, 1)
	go func() {
		_, err := client.Prompt(context.Background(), "sess-stuck-cancel", []ContentBlock{{Type: "text", Text: "hello"}})
		promptDone <- err
	}()

	<-promptRead
	cancelCtx, cancelTimeout := context.WithTimeout(ctx, 2*time.Second)
	defer cancelTimeout()
	cancelled, err := client.Cancel(cancelCtx, "sess-stuck-cancel")
	if err != nil && !errors.Is(err, provider.ErrSessionStopped) && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("unexpected Cancel error on blocked cancel notify: cancelled=%v err=%v", cancelled, err)
	}
	if err == nil && !cancelled {
		t.Fatalf("expected Cancel to return cancelled=true or write-abort error, got cancelled=%v err=%v", cancelled, err)
	}
	select {
	case promptErr := <-promptDone:
		if !errors.Is(promptErr, provider.ErrSessionStopped) {
			t.Fatalf("expected ErrSessionStopped after blocked cancel notify, got %v", promptErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Prompt hung when cancel notify blocked after prompt dispatch")
	}
	select {
	case <-client.Done():
	case <-time.After(time.Second):
		t.Fatal("expected broken transport to be retired after blocked cancel notify")
	}
}

func TestACPCancelRetiresTransportWhenStdinClosesAfterPrompt(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	tr := NewTransport(inR, outW)
	client := NewClient(tr, ClientOptions{})
	client.Start()
	defer func() {
		_ = inW.Close()
		_ = outR.Close()
		_ = client.Close()
		_ = inR.Close()
		_ = outW.Close()
	}()

	promptRead := make(chan struct{})
	go func() {
		dec := json.NewDecoder(outR)
		var msg RPCMessage
		if dec.Decode(&msg) == nil && msg.Method == MethodSessionPrompt {
			_ = outR.Close()
			close(promptRead)
		}
	}()

	promptDone := make(chan error, 1)
	go func() {
		_, err := client.Prompt(context.Background(), "sess-closed-stdin", []ContentBlock{{Type: "text", Text: "hello"}})
		promptDone <- err
	}()

	<-promptRead
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		client.promptMu.Lock()
		active := client.promptActive
		client.promptMu.Unlock()
		if active {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	_, err := client.Cancel(ctx, "sess-closed-stdin")
	if err == nil {
		t.Fatal("expected Cancel to return write error when stdin pipe is closed")
	}
	select {
	case promptErr := <-promptDone:
		if !errors.Is(promptErr, provider.ErrSessionStopped) {
			t.Fatalf("expected ErrSessionStopped when cancel closes broken transport, got %v", promptErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Prompt hung when cancel hit closed stdin pipe")
	}
	select {
	case <-client.Done():
	case <-time.After(time.Second):
		t.Fatal("expected broken transport to be retired after closed-stdin cancel error")
	}
}

func TestACPRejectsUnappliedModelSwitchAndUpdatesCapability(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	t.Run("method not found updates capability", func(t *testing.T) {
		adapter := newTestACPAdapter(t, "model_switch_unsupported")
		threadID := domain.NewThreadID()
		policy := provider.RuntimePolicy{Cwd: t.TempDir()}
		sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)

		in := startInput(threadID, pt, "hello")
		in.ModelSelection = domain.ModelSelection{InstanceID: "acp-test", Model: "model-fast"}
		err := sess.StartTurn(ctx, in)
		var refused *provider.AdapterError
		if !errors.As(err, &refused) || !refused.RefusedBeforePrompt {
			t.Fatalf("expected RefusedBeforePrompt when ACP agent cannot switch away from model-default, got %v", err)
		}
		if !strings.Contains(err.Error(), "model-default") || !strings.Contains(err.Error(), "model-fast") {
			t.Fatalf("expected error to name active and requested models, got %v", err)
		}
		if sess.ProviderSession().Capabilities.Sessions.SupportsModelSwitchInSession {
			t.Fatal("expected session SupportsModelSwitchInSession=false after switch rejection")
		}
		if adapter.Capabilities().Sessions.SupportsModelSwitchInSession {
			t.Fatal("expected adapter SupportsModelSwitchInSession=false after switch rejection")
		}
	})

	t.Run("unchanged config option response rejected", func(t *testing.T) {
		adapter := newTestACPAdapter(t, "model_switch_noop")
		threadID := domain.NewThreadID()
		policy := provider.RuntimePolicy{Cwd: t.TempDir()}
		sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)

		in := startInput(threadID, pt, "hello")
		in.ModelSelection = domain.ModelSelection{InstanceID: "acp-test", Model: "acp-model-b"}
		err := sess.StartTurn(ctx, in)
		var refused *provider.AdapterError
		if !errors.As(err, &refused) || !refused.RefusedBeforePrompt {
			t.Fatalf("expected RefusedBeforePrompt when config option response kept acp-model-a, got %v", err)
		}
	})

	t.Run("generic model option cannot override explicit model selection", func(t *testing.T) {
		adapter := newTestACPAdapter(t, "config_options")
		threadID := domain.NewThreadID()
		policy := provider.RuntimePolicy{Cwd: t.TempDir()}
		sessHandle, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
		sess := sessHandle.(*Session)

		in := startInput(threadID, pt, "hello")
		in.ModelSelection = domain.ModelSelection{
			InstanceID: "acp-test",
			Model:      "acp-model-a",
			Options:    map[string]any{"model": "acp-model-b"},
		}
		if err := sess.StartTurn(ctx, in); err != nil {
			t.Fatalf("StartTurn: %v", err)
		}
		turnEvents(t, sess)
		if cur := sess.Client().CurrentModelID(); cur != "acp-model-a" {
			t.Fatalf("generic option overrode explicit model: got %q, want acp-model-a", cur)
		}
	})
}

func TestACPInterleavedChunksPreserveEarlierText(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	adapter := newTestACPAdapter(t, "interleaved_chunks")
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)

	providertest.StartTurn(t, ctx, sess, startInput(threadID, pt, "interleave"))
	msgs := map[domain.MessageID]string{}
	thoughts := map[domain.TurnItemID]string{}
	for _, ev := range turnEvents(t, sess) {
		if ev.Message != nil && ev.Message.Role == domain.MessageRoleAssistant {
			msgs[ev.Message.ID] = ev.Message.Text
		}
		if ev.TurnItem != nil && ev.TurnItem.Type == domain.TurnItemReasoning {
			thoughts[ev.TurnItem.ID] = ev.TurnItem.Text
		}
	}
	var msgTexts, thoughtTexts []string
	for _, txt := range msgs {
		msgTexts = append(msgTexts, txt)
	}
	for _, txt := range thoughts {
		thoughtTexts = append(thoughtTexts, txt)
	}
	slices.Sort(msgTexts)
	slices.Sort(thoughtTexts)
	if !slices.Equal(msgTexts, []string{"firstthird", "second"}) {
		t.Fatalf("interleaved assistant messages = %v, want [firstthird second]", msgTexts)
	}
	if !slices.Equal(thoughtTexts, []string{"think1think3", "think2"}) {
		t.Fatalf("interleaved reasoning items = %v, want [think1think3 think2]", thoughtTexts)
	}

	var completedCount int
	var got []string
	c := provider.NewTextDeltaCoalescer(5*time.Millisecond, func(u provider.TextDeltaUpdate) {
		if u.Completed {
			completedCount++
			got = append(got, u.Text)
		}
	})
	defer c.Close()
	c.Replace("turn-1", "msg-1", "text", "full text")
	c.Complete("turn-1", "msg-1", "text", "", false)
	c.FlushTurn("turn-1")
	if completedCount != 1 || !slices.Equal(got, []string{"full text"}) {
		t.Fatalf("Replace followed by Complete/FlushTurn emitted duplicate completions: count=%d texts=%v", completedCount, got)
	}
}

func TestACPForeignSessionUpdatesFullMessageReplacementsAndLimitStopReasons(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	for _, tc := range []struct {
		prompt string
		want   StopReason
	}{
		{"run max_tokens", StopReasonMaxTokens},
		{"run max_turn_requests", StopReasonMaxTurnRequests},
	} {
		t.Run(string(tc.want), func(t *testing.T) {
			adapter := newTestACPAdapter(t, "full_updates_and_limits")
			threadID := domain.NewThreadID()
			policy := provider.RuntimePolicy{Cwd: t.TempDir()}
			sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)

			providertest.StartTurn(t, ctx, sess, startInput(threadID, pt, tc.prompt))
			events := turnEvents(t, sess)

			var (
				assistantMsgs = map[domain.MessageID]string{}
				thoughts      = map[domain.TurnItemID]string{}
				sawForeign    bool
				sawUserMsg    bool
				openToolStat  domain.TurnItemStatus
				termEv        *provider.ProviderEvent
			)
			for _, ev := range events {
				if ev.Message != nil {
					if strings.Contains(ev.Message.Text, "LEAKED") {
						sawForeign = true
					}
					if ev.Message.Role == domain.MessageRoleAssistant {
						assistantMsgs[ev.Message.ID] = ev.Message.Text
					}
					if ev.Message.Role == domain.MessageRoleUser && ev.Message.Text == "normalized prompt" {
						sawUserMsg = true
					}
				}
				if ev.TurnItem != nil {
					if ev.TurnItem.Type == domain.TurnItemReasoning {
						thoughts[ev.TurnItem.ID] = ev.TurnItem.Text
					}
					if ev.TurnItem.NativeItemRef != nil && ev.TurnItem.NativeItemRef.NativeID == "tc-open" {
						openToolStat = ev.TurnItem.Status
					}
				}
				if ev.Type == provider.EventTurnTerminal {
					cp := ev
					termEv = &cp
				}
			}

			if sawForeign {
				t.Fatal("foreign session update leaked into foreground turn")
			}
			if len(assistantMsgs) != 1 {
				t.Fatalf("expected full-message replacement + trailing chunk to share 1 message ID, got %+v", assistantMsgs)
			}
			for _, txt := range assistantMsgs {
				if txt != "final line 1\nfinal line 2 + suffix" {
					t.Fatalf("expected replaced text plus trailing chunk, got %q", txt)
				}
			}
			if len(thoughts) != 2 {
				t.Fatalf("expected 2 distinct reasoning items for th1 and th2, got %+v", thoughts)
			}
			var gotTh1, gotTh2 bool
			for _, txt := range thoughts {
				if txt == "thought one final" {
					gotTh1 = true
				}
				if txt == "thought two" {
					gotTh2 = true
				}
			}
			if !gotTh1 || !gotTh2 {
				t.Fatalf("expected th1 updated in place and th2 preserved, got %+v", thoughts)
			}
			if !sawUserMsg {
				t.Fatal("expected user_message replacement update")
			}
			if openToolStat != domain.TurnItemStatusFailed {
				t.Fatalf("expected open tool settled as failed on %s, got %s", tc.want, openToolStat)
			}
			if termEv == nil || termEv.TerminalStatus != domain.RunStatusFailed || termEv.Failure == nil || termEv.Failure.Code != string(tc.want) {
				t.Fatalf("expected failed terminal event with %s, got %+v", tc.want, termEv)
			}
		})
	}
}

func TestACPMCPOutputBackfillMatchesExactArgsAndConsumesEntries(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	adapter := newTestACPAdapter(t, "mcp_backfill")
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{Cwd: t.TempDir()}
	outputs := provider.NewToolOutputCache()
	outputs.Record("task_status", json.RawMessage(`{"taskId":"t1"}`), `{"status":"completed","id":"t1"}`)
	outputs.Record("task_status", json.RawMessage(`{"taskId":"t2"}`), `{"status":"completed","id":"t2"}`)
	outputs.Record("task_status", json.RawMessage(`{"taskId":"t3"}`), `{"status":"completed","id":"t3"}`)
	outputs.Record("task_status", json.RawMessage(`{"id":9007199254740992}`), `{"exact":"9007199254740992"}`)

	sess := providertest.OpenSession(t, ctx, adapter, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
	pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID:      threadID,
		RuntimePolicy: policy,
		Tools:         &provider.ToolServer{Bridge: []string{"xocode", "mcp-bridge"}, Outputs: outputs},
	})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}
	providertest.StartTurn(t, ctx, sess, startInput(threadID, pt, "run tools"))

	got := map[string]string{}
	for _, ev := range turnEvents(t, sess) {
		if ev.TurnItem != nil && ev.TurnItem.NativeItemRef != nil {
			got[ev.TurnItem.NativeItemRef.NativeID] = ev.TurnItem.Output
		}
	}
	if got["tc-direct"] != "direct-t1-output" {
		t.Fatalf("tc-direct output = %q, want direct-t1-output", got["tc-direct"])
	}
	if !strings.Contains(got["tc-backfill"], `"id":"t2"`) {
		t.Fatalf("tc-backfill output = %q, want t2 cached output", got["tc-backfill"])
	}
	if got["tc-mismatch"] != "" {
		t.Fatalf("tc-mismatch with non-matching args must not steal another call's output, got %q", got["tc-mismatch"])
	}
	if got["tc-bigint"] != "" {
		t.Fatalf("adjacent large integer 9007199254740993 must not collide with 9007199254740992, got %q", got["tc-bigint"])
	}
	if _, stillCached := outputs.Take("task_status", map[string]any{"taskId": "t1"}); stillCached {
		t.Fatal("ACP-supplied output should have consumed t1 from cache")
	}

	ambig := provider.NewToolOutputCache()
	ambig.Record("task_status", json.RawMessage(`{"taskId":"dup"}`), `{"status":"running"}`)
	ambig.Record("task_status", json.RawMessage(`{"taskId":"dup"}`), `{"status":"completed"}`)
	if gotOut, ok := ambig.Take("task_status", map[string]any{"taskId": "dup"}); ok || gotOut != "" {
		t.Fatalf("ambiguous duplicate args with distinct outputs must not backfill, got (%q, %v)", gotOut, ok)
	}
	if gotOut, ok := ambig.Take("task_status", map[string]any{"taskId": "dup"}); ok || gotOut != "" {
		t.Fatalf("second ambiguous take must also skip, got (%q, %v)", gotOut, ok)
	}
	ambig.Record("task_status", json.RawMessage(`{"taskId":"dup"}`), `{"status":"fresh"}`)
	if gotOut, ok := ambig.Take("task_status", map[string]any{"taskId": "dup"}); !ok || gotOut != `{"status":"fresh"}` {
		t.Fatalf("subsequent unambiguous recording should succeed, got (%q, %v)", gotOut, ok)
	}

	disambig := provider.NewToolOutputCache()
	disambig.Record("task_status", json.RawMessage(`{"taskId":"dup"}`), `{"status":"running"}`)
	disambig.Record("task_status", json.RawMessage(`{"taskId":"dup"}`), `{"status":"completed"}`)
	disambig.Consume("task_status", map[string]any{"taskId": "dup"}, `{"status":"running"}`)
	if gotOut, ok := disambig.Take("task_status", map[string]any{"taskId": "dup"}); !ok || gotOut != `{"status":"completed"}` {
		t.Fatalf("consuming observed running output should leave completed for backfill, got (%q, %v)", gotOut, ok)
	}
}

func TestACPProbeFailsClosedOnBrokenBinaryAndAuthFailure(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	broken := NewAdapter(Config{
		InstanceID: "broken-acp",
		Command:    os.Args[0],
		Args:       []string{"-test.run=^TestHelperProcess$"},
	})
	if res := broken.Probe(ctx); !res.Installed || res.Available || res.Error == "" {
		t.Fatalf("expected non-ACP binary to fail readiness probe, got %+v", res)
	}

	authNeeded := newFakeAgentAdapter("auth_required", domain.DriverACP, "", "")
	if res := authNeeded.Probe(ctx); !res.Installed || res.Available || !strings.Contains(strings.ToLower(res.Detail), "auth") {
		t.Fatalf("expected auth_required ACP probe to report Installed=true Available=false with auth detail, got %+v", res)
	}
}

func TestACPSendsEligibleWAVAttachmentsAsAudioBlocks(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	adapter := newTestACPAdapter(t, "echo_audio_prompt")
	threadID := domain.NewThreadID()
	dir := t.TempDir()
	policy := provider.RuntimePolicy{Cwd: dir}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)

	wavBytes := makeTestWAV(64)
	wavPath := filepath.Join(dir, "clip.wav")
	if err := os.WriteFile(wavPath, wavBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	bogusWavPath := filepath.Join(dir, "not-audio.wav")
	if err := os.WriteFile(bogusWavPath, []byte("plain text pretending to be wav"), 0o600); err != nil {
		t.Fatal(err)
	}

	in := startInput(threadID, pt, "transcribe this")
	in.Message.Attachments = []domain.ChatAttachment{
		{ID: "a1", Kind: domain.AttachmentKindFile, Name: "clip.wav", Path: wavPath, MimeType: "audio/wave", Size: int64(len(wavBytes))},
		{ID: "a2", Kind: domain.AttachmentKindFile, Name: "not-audio.wav", Path: bogusWavPath, MimeType: "text/plain", Size: 31},
	}
	providertest.StartTurn(t, ctx, sess, in)
	reply := streamedReply(turnEvents(t, sess))

	var sent []ContentBlock
	if err := json.Unmarshal([]byte(reply), &sent); err != nil {
		t.Fatalf("unmarshal echoed prompt blocks (%q): %v", reply, err)
	}
	var gotAudio *ContentBlock
	for i := range sent {
		if sent[i].Type == "audio" {
			gotAudio = &sent[i]
			break
		}
	}
	if gotAudio == nil || gotAudio.MimeType != "audio/wav" || gotAudio.Data != base64.StdEncoding.EncodeToString(wavBytes) {
		t.Fatalf("expected valid WAV sent as base64 audio/wav block, got %+v", sent)
	}
	if !strings.Contains(sent[0].Text, bogusWavPath) {
		t.Fatalf("expected invalid WAV to remain a path note, got %q", sent[0].Text)
	}
}

func TestACPClientBoundaryPermissionModes(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	workspace := t.TempDir()
	outside := t.TempDir()
	srcDir := filepath.Join(workspace, "src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "existing.go"), []byte("package src\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outsideSub := filepath.Join(outside, "sub")
	if err := os.MkdirAll(outsideSub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideSub, filepath.Join(workspace, "escape-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "missing-target"), filepath.Join(workspace, "dangling-link")); err != nil {
		t.Fatal(err)
	}

	stdOptions := []map[string]any{
		{"optionId": "always_opt", "name": "Always allow", "kind": "allow_always"},
		{"optionId": "once_opt", "name": "Allow once", "kind": "allow_once"},
		{"optionId": "reject_always_opt", "name": "Always reject", "kind": "reject_always"},
		{"optionId": "reject_once_opt", "name": "Reject once", "kind": "reject_once"},
	}

	runAuto := func(t *testing.T, adapter *Adapter, policy provider.RuntimePolicy, updates []map[string]any, req map[string]any) RequestPermissionResponse {
		t.Helper()
		threadID := domain.NewThreadID()
		sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
		raw, err := json.Marshal(map[string]any{"updates": updates, "request": req})
		if err != nil {
			t.Fatal(err)
		}
		providertest.StartTurn(t, ctx, sess, providertest.TurnInput(threadID, pt, "ask_permission_json:"+string(raw), policy, domain.ModelSelection{}))
		events := turnEvents(t, sess)
		for _, ev := range events {
			if ev.Type == provider.EventRuntimeRequestUpdate {
				t.Fatalf("expected immediate client-boundary response without pending RuntimeRequest, got %+v", ev.RuntimeRequest)
			}
			if ev.Type == provider.EventSessionUpdated && ev.ProviderSession != nil && ev.ProviderSession.Status == domain.ProviderSessionWaiting {
				t.Fatalf("expected no waiting session transition on immediate permission response")
			}
		}
		var resp RequestPermissionResponse
		if err := json.Unmarshal([]byte(streamedReply(events)), &resp); err != nil {
			t.Fatalf("unmarshal permission response: %v", err)
		}
		return resp
	}

	runExpectAsk := func(t *testing.T, adapter *Adapter, policy provider.RuntimePolicy, updates []map[string]any, req map[string]any, wantKind domain.RequestKind) {
		t.Helper()
		threadID := domain.NewThreadID()
		sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
		raw, err := json.Marshal(map[string]any{"updates": updates, "request": req})
		if err != nil {
			t.Fatal(err)
		}
		providertest.StartTurn(t, ctx, sess, providertest.TurnInput(threadID, pt, "ask_permission_json:"+string(raw), policy, domain.ModelSelection{}))
		var pending *domain.RuntimeRequest
		collectEventsUntil(t, sess.Events(), 5*time.Second, func(ev provider.ProviderEvent) bool {
			if ev.Type == provider.EventRuntimeRequestUpdate && ev.RuntimeRequest != nil && ev.RuntimeRequest.Status == domain.RuntimeRequestPending {
				pending = ev.RuntimeRequest
				return true
			}
			return false
		})
		if pending == nil {
			t.Fatalf("expected pending approval request")
		}
		if wantKind != "" && pending.Kind != wantKind {
			t.Fatalf("pending request kind = %q, want %q", pending.Kind, wantKind)
		}
		dec := domain.ApprovalDecline
		if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{RequestID: pending.ID, Decision: &dec}); err != nil {
			t.Fatalf("RespondToRuntimeRequest: %v", err)
		}
		turnEvents(t, sess)
	}

	adapter := newTestACPAdapter(t, "standard")

	t.Run("supervised auto-allows reads and asks for commands and edits", func(t *testing.T) {
		policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: workspace}
		for _, kind := range []string{"read", "search", "think"} {
			resp := runAuto(t, adapter, policy, nil, map[string]any{
				"toolCall": map[string]any{"toolCallId": "tc-" + kind, "kind": kind},
				"options":  stdOptions,
			})
			if resp.Outcome.Outcome != "selected" || resp.Outcome.OptionID != "once_opt" {
				t.Fatalf("expected %s auto-approved with allow_once, got %+v", kind, resp)
			}
		}
		runExpectAsk(t, adapter, policy, nil, map[string]any{
			"toolCall": map[string]any{"toolCallId": "tc-edit", "kind": "edit", "locations": []map[string]any{{"path": "src/existing.go"}}},
			"options":  stdOptions,
		}, domain.RequestKindFileChange)
	})

	t.Run("auto-accept-edits approves in-workspace mutations and asks for escapes or commands", func(t *testing.T) {
		policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeAutoAcceptEdits, Cwd: workspace}

		resp := runAuto(t, adapter, policy, nil, map[string]any{
			"toolCall": map[string]any{
				"toolCallId": "tc-in-ws",
				"kind":       "edit",
				"locations":  []map[string]any{{"path": "src/new-dir/new-file.go"}},
			},
			"options": stdOptions,
		})
		if resp.Outcome.Outcome != "selected" || resp.Outcome.OptionID != "once_opt" {
			t.Fatalf("expected in-workspace edit auto-approved with allow_once, got %+v", resp)
		}

		// ID-only permission request inherits tracked kind and changed paths from tool_call.
		resp = runAuto(t, adapter, policy,
			[]map[string]any{{
				"sessionUpdate": "tool_call",
				"toolCallId":    "tc-tracked-ok",
				"kind":          "edit",
				"locations":     []map[string]any{{"path": "src/existing.go"}},
			}},
			map[string]any{
				"toolCall": map[string]any{"toolCallId": "tc-tracked-ok"},
				"options":  stdOptions,
			},
		)
		if resp.Outcome.Outcome != "selected" || resp.Outcome.OptionID != "once_opt" {
			t.Fatalf("expected tracked in-workspace edit auto-approved, got %+v", resp)
		}

		// Earlier outside path cannot be erased by a later tool_call_update.
		runExpectAsk(t, adapter, policy,
			[]map[string]any{
				{
					"sessionUpdate": "tool_call",
					"toolCallId":    "tc-poisoned",
					"kind":          "edit",
					"locations":     []map[string]any{{"path": filepath.Join(outside, "secret.txt")}},
				},
				{
					"sessionUpdate": "tool_call_update",
					"toolCallId":    "tc-poisoned",
					"locations":     []map[string]any{{"path": "src/existing.go"}},
				},
			},
			map[string]any{
				"toolCall": map[string]any{"toolCallId": "tc-poisoned", "locations": []map[string]any{{"path": "src/existing.go"}}},
				"options":  stdOptions,
			},
			domain.RequestKindFileChange,
		)

		// Command subject forces execute even when toolCall.kind says edit.
		runExpectAsk(t, adapter, policy, nil, map[string]any{
			"subject":  map[string]any{"type": "command"},
			"toolCall": map[string]any{"toolCallId": "tc-cmd-subj", "kind": "edit", "locations": []map[string]any{{"path": "src/existing.go"}}},
			"options":  stdOptions,
		}, domain.RequestKindCommand)

		// Symlink + traversal, dangling symlink, and missing paths must ask.
		for _, tc := range []struct {
			name string
			path string
		}{
			{"outside", filepath.Join(outside, "out.go")},
			{"dotdot", "../out.go"},
			{"symlink", "escape-link/out.go"},
			{"symlink-dotdot", "escape-link/../secret.go"},
			{"missing-dotdot-symlink", "missing/../escape-link/out.go"},
			{"dangling-symlink", "dangling-link"},
			{"tilde", "~/secret.go"},
		} {
			runExpectAsk(t, adapter, policy, nil, map[string]any{
				"toolCall": map[string]any{"toolCallId": "tc-" + tc.name, "kind": "edit", "locations": []map[string]any{{"path": tc.path}}},
				"options":  stdOptions,
			}, domain.RequestKindFileChange)
		}
		runExpectAsk(t, adapter, policy, nil, map[string]any{
			"toolCall": map[string]any{"toolCallId": "tc-no-path", "kind": "edit"},
			"options":  stdOptions,
		}, domain.RequestKindFileChange)

		// A workspace path with trailing whitespace must not match its trimmed sibling.
		spaceParent := t.TempDir()
		spaceWS := filepath.Join(spaceParent, "project ")
		trimmedSibling := filepath.Join(spaceParent, "project")
		if err := os.MkdirAll(spaceWS, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(trimmedSibling, 0o755); err != nil {
			t.Fatal(err)
		}
		spacePolicy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeAutoAcceptEdits, Cwd: spaceWS}
		runExpectAsk(t, adapter, spacePolicy, nil, map[string]any{
			"toolCall": map[string]any{"toolCallId": "tc-space-sibling", "kind": "edit", "locations": []map[string]any{{"path": filepath.Join(trimmedSibling, "file.go")}}},
			"options":  stdOptions,
		}, domain.RequestKindFileChange)

		// Foreign sessionId requests are cancelled instead of auto-approved.
		resp = runAuto(t, adapter, policy, nil, map[string]any{
			"sessionId": "foreign-session-id",
			"toolCall":  map[string]any{"toolCallId": "tc-foreign", "kind": "edit", "locations": []map[string]any{{"path": "src/existing.go"}}},
			"options":   stdOptions,
		})
		if resp.Outcome.Outcome != "cancelled" {
			t.Fatalf("expected foreign sessionId permission request to cancel, got %+v", resp)
		}
	})

	t.Run("auto and full-access auto-approve without waiting", func(t *testing.T) {
		for _, mode := range []domain.RuntimeMode{domain.RuntimeModeAuto, domain.RuntimeModeFullAccess} {
			policy := provider.RuntimePolicy{RuntimeMode: mode, Cwd: workspace}
			resp := runAuto(t, adapter, policy, nil, map[string]any{
				"toolCall": map[string]any{"toolCallId": "tc-exec", "kind": "execute"},
				"options":  stdOptions,
			})
			if resp.Outcome.Outcome != "selected" || resp.Outcome.OptionID != "once_opt" {
				t.Fatalf("%s expected allow_once auto-approval, got %+v", mode, resp)
			}
		}

		// Falls back to allow_always when allow_once is absent, and cancelled when no allow option exists.
		policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, Cwd: workspace}
		resp := runAuto(t, adapter, policy, nil, map[string]any{
			"toolCall": map[string]any{"toolCallId": "tc-always-only", "kind": "execute"},
			"options":  []map[string]any{{"optionId": "always_opt", "name": "Always", "kind": "allow_always"}},
		})
		if resp.Outcome.Outcome != "selected" || resp.Outcome.OptionID != "always_opt" {
			t.Fatalf("expected fallback to allow_always, got %+v", resp)
		}
		resp = runAuto(t, adapter, policy, nil, map[string]any{
			"toolCall": map[string]any{"toolCallId": "tc-no-allow", "kind": "execute"},
			"options":  []map[string]any{{"optionId": "reject_once_opt", "name": "Deny", "kind": "reject_once"}},
		})
		if resp.Outcome.Outcome != "cancelled" {
			t.Fatalf("expected cancelled when no allow option exists, got %+v", resp)
		}
	})

	t.Run("explicit sandbox and approval policies enforce deny and ask", func(t *testing.T) {
		readOnly := provider.RuntimePolicy{
			RuntimeMode:    domain.RuntimeModeFullAccess,
			Cwd:            workspace,
			ApprovalPolicy: domain.ApprovalPolicyNever,
			SandboxPolicy:  domain.SandboxModeReadOnly,
		}
		resp := runAuto(t, adapter, readOnly, nil, map[string]any{
			"toolCall": map[string]any{"toolCallId": "tc-ro-edit", "kind": "edit", "locations": []map[string]any{{"path": "src/existing.go"}}},
			"options":  stdOptions,
		})
		if resp.Outcome.Outcome != "selected" || resp.Outcome.OptionID != "reject_once_opt" {
			t.Fatalf("expected read-only sandbox to deny with reject_once, got %+v", resp)
		}

		// Without reject_once, deny cancels rather than selecting reject_always.
		resp = runAuto(t, adapter, readOnly, nil, map[string]any{
			"toolCall": map[string]any{"toolCallId": "tc-ro-no-once", "kind": "execute"},
			"options":  []map[string]any{{"optionId": "reject_always_opt", "name": "Never", "kind": "reject_always"}},
		})
		if resp.Outcome.Outcome != "cancelled" {
			t.Fatalf("expected deny without reject_once to cancel instead of reject_always, got %+v", resp)
		}

		wsWrite := provider.RuntimePolicy{
			RuntimeMode:    domain.RuntimeModeFullAccess,
			Cwd:            workspace,
			ApprovalPolicy: domain.ApprovalPolicyNever,
			SandboxPolicy:  domain.SandboxModeWorkspaceWrite,
		}
		resp = runAuto(t, adapter, wsWrite, nil, map[string]any{
			"toolCall": map[string]any{
				"toolCallId": "tc-ws-diff",
				"kind":       "move",
				"content": []map[string]any{{
					"type": "diff",
					"changes": []map[string]any{
						{"operation": "move", "oldPath": "src/existing.go", "path": "src/moved.go"},
					},
				}},
			},
			"options": stdOptions,
		})
		if resp.Outcome.Outcome != "selected" || resp.Outcome.OptionID != "once_opt" {
			t.Fatalf("expected workspace-write move inside cwd allowed, got %+v", resp)
		}
		resp = runAuto(t, adapter, wsWrite, nil, map[string]any{
			"toolCall": map[string]any{
				"toolCallId": "tc-ws-raw-out",
				"kind":       "edit",
				"rawInput":   map[string]any{"file_path": filepath.Join(outside, "escape.go")},
			},
			"options": stdOptions,
		})
		if resp.Outcome.Outcome != "selected" || resp.Outcome.OptionID != "reject_once_opt" {
			t.Fatalf("expected workspace-write outside rawInput denied, got %+v", resp)
		}
	})

	t.Run("plan mode never auto-approves mutations or commands", func(t *testing.T) {
		for _, mode := range []domain.RuntimeMode{
			domain.RuntimeModeAutoAcceptEdits,
			domain.RuntimeModeAuto,
			domain.RuntimeModeFullAccess,
		} {
			policy := provider.RuntimePolicy{
				RuntimeMode:     mode,
				InteractionMode: domain.InteractionModePlan,
				Cwd:             workspace,
			}
			readResp := runAuto(t, adapter, policy, nil, map[string]any{
				"toolCall": map[string]any{"toolCallId": "tc-plan-read", "kind": "read"},
				"options":  stdOptions,
			})
			if readResp.Outcome.Outcome != "selected" || readResp.Outcome.OptionID != "once_opt" {
				t.Fatalf("%s plan mode should still auto-allow reads, got %+v", mode, readResp)
			}
			for _, tc := range []struct {
				kind string
				locs []map[string]any
			}{
				{"edit", []map[string]any{{"path": "src/existing.go"}}},
				{"delete", []map[string]any{{"path": "src/existing.go"}}},
				{"move", []map[string]any{{"path": "src/existing.go"}}},
				{"execute", nil},
			} {
				resp := runAuto(t, adapter, policy, nil, map[string]any{
					"toolCall": map[string]any{"toolCallId": "tc-plan-" + tc.kind, "kind": tc.kind, "locations": tc.locs},
					"options":  stdOptions,
				})
				if resp.Outcome.Outcome != "selected" || resp.Outcome.OptionID != "reject_once_opt" {
					t.Fatalf("%s plan mode must deny %s instead of auto-approving, got %+v", mode, tc.kind, resp)
				}
			}
		}

		supervisedPlan := provider.RuntimePolicy{
			RuntimeMode:     domain.RuntimeModeApprovalRequired,
			InteractionMode: domain.InteractionModePlan,
			Cwd:             workspace,
		}
		runExpectAsk(t, adapter, supervisedPlan, nil, map[string]any{
			"toolCall": map[string]any{"toolCallId": "tc-plan-sup-edit", "kind": "edit", "locations": []map[string]any{{"path": "src/existing.go"}}},
			"options":  stdOptions,
		}, domain.RequestKindFileChange)
		runExpectAsk(t, adapter, supervisedPlan, nil, map[string]any{
			"toolCall": map[string]any{"toolCallId": "tc-plan-sup-exec", "kind": "execute"},
			"options":  stdOptions,
		}, domain.RequestKindCommand)
	})

	t.Run("kiro permission requests still follow the thread's mode", func(t *testing.T) {
		kiro := newFakeAgentAdapter("kiro_modes", domain.DriverKiro, "", "")
		req := map[string]any{
			"toolCall": map[string]any{"toolCallId": "tc-kiro-exec", "kind": "execute"},
			"options":  stdOptions,
		}
		full := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, Cwd: workspace}
		resp := runAuto(t, kiro, full, nil, req)
		if resp.Outcome.Outcome != "selected" || resp.Outcome.OptionID != "once_opt" {
			t.Fatalf("expected a Full access Kiro request approved with allow_once, got %+v", resp)
		}
		supervised := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: workspace}
		runExpectAsk(t, kiro, supervised, nil, req, domain.RequestKindCommand)
	})

	t.Run("native mode profiles keep prompting without client-boundary auto-approval", func(t *testing.T) {
		fx := newFakeAgentAdapter("fx_modes", domain.DriverFx, "", "")
		policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeAuto, Cwd: workspace}
		runExpectAsk(t, fx, policy, nil, map[string]any{
			"toolCall": map[string]any{"toolCallId": "tc-fx-auto", "kind": "execute"},
			"options":  stdOptions,
		}, domain.RequestKindCommand)

		cursor := newFakeAgentAdapter("cursor_modes", domain.DriverCursor, "", "")
		cursorPolicy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeAuto, Cwd: workspace}
		runExpectAsk(t, cursor, cursorPolicy, nil, map[string]any{
			"toolCall": map[string]any{"toolCallId": "tc-cursor-exec", "kind": "execute"},
			"options":  stdOptions,
		}, domain.RequestKindCommand)
	})

	t.Run("repeated permission request for same toolCallId retains earlier outside path", func(t *testing.T) {
		policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeAutoAcceptEdits, Cwd: workspace}
		threadID := domain.NewThreadID()
		sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
		raw, err := json.Marshal(map[string]any{
			"requests": []map[string]any{
				{
					"toolCall": map[string]any{
						"toolCallId": "tc-repeat",
						"kind":       "edit",
						"locations":  []map[string]any{{"path": filepath.Join(outside, "secret.go")}},
					},
					"options": stdOptions,
				},
				{
					"toolCall": map[string]any{
						"toolCallId": "tc-repeat",
						"kind":       "edit",
						"locations":  []map[string]any{{"path": "src/existing.go"}},
					},
					"options": stdOptions,
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		providertest.StartTurn(t, ctx, sess, providertest.TurnInput(threadID, pt, "ask_permission_json:"+string(raw), policy, domain.ModelSelection{}))
		for i := range 2 {
			var pending *domain.RuntimeRequest
			collectEventsUntil(t, sess.Events(), 5*time.Second, func(ev provider.ProviderEvent) bool {
				if ev.Type == provider.EventRuntimeRequestUpdate && ev.RuntimeRequest != nil && ev.RuntimeRequest.Status == domain.RuntimeRequestPending {
					pending = ev.RuntimeRequest
					return true
				}
				return false
			})
			if pending == nil {
				t.Fatalf("request %d: expected pending approval request", i+1)
			}
			dec := domain.ApprovalDecline
			if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{RequestID: pending.ID, Decision: &dec}); err != nil {
				t.Fatalf("request %d RespondToRuntimeRequest: %v", i+1, err)
			}
		}
		turnEvents(t, sess)
	})
}

func TestOpenSessionExportsToolFallbackEnvToAgentProcess(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	tools := &provider.ToolServer{
		URL:          "http://127.0.0.1:43210/mcp",
		Token:        "tok-acp-fallback",
		Bridge:       []string{"/usr/local/bin/xocode", "mcp-bridge"},
		ExposureMode: "deferred-proxy",
	}

	readAgentEnv := func(t *testing.T, adapter *Adapter, mode domain.RuntimeMode) map[string]string {
		t.Helper()
		tid := domain.NewThreadID()
		cwd := t.TempDir()
		policy := provider.RuntimePolicy{RuntimeMode: mode, InteractionMode: domain.InteractionModeDefault, Cwd: cwd}
		sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
			ThreadID:      tid,
			Tools:         tools,
			RuntimePolicy: policy,
		})
		if err != nil {
			t.Fatalf("OpenSession: %v", err)
		}
		defer sess.Close(context.Background())

		pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{
			ThreadID:      tid,
			Tools:         tools,
			RuntimePolicy: policy,
		})
		if err != nil {
			t.Fatalf("EnsureThread: %v", err)
		}
		providertest.StartTurn(t, ctx, sess, providertest.TurnInput(tid, pt, "check env", policy, domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "model-default"}))
		raw := streamedReply(turnEvents(t, sess))
		var got map[string]string
		if err := json.Unmarshal([]byte(raw), &got); err != nil {
			t.Fatalf("unmarshal agent env %q: %v", raw, err)
		}
		return got
	}

	t.Run("generic ACP agent receives fallback env", func(t *testing.T) {
		got := readAgentEnv(t, newTestACPAdapter(t, "echo_env"), domain.RuntimeModeApprovalRequired)
		if got[provider.ToolServerURLEnv] != tools.URL ||
			got[provider.ToolServerTokenEnv] != tools.Token ||
			got[provider.ToolExposureEnv] != tools.ExposureMode ||
			got[provider.ACPMCPBinEnv] != tools.Bridge[0] {
			t.Fatalf("unexpected ACP agent env: %+v", got)
		}
	})
}

func TestACPAdapterGenerateTextFallback(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	adapter := newTestACPAdapter(t, "standard")
	reply, err := adapter.GenerateText(ctx, provider.TextRequest{
		Prompt: "split_message_ids",
		Model:  "model-fast",
	})
	if err != nil {
		t.Fatalf("GenerateText: %v", err)
	}
	if reply != "First part.Second part." {
		t.Fatalf("reply = %q, want %q", reply, "First part.Second part.")
	}
}

func TestKiroTextGenerationTurnsAutopilotOff(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	reply, err := newFakeAgentAdapter("kiro_modes", domain.DriverKiro, "", "").GenerateText(ctx, provider.TextRequest{Prompt: "title this"})
	if err != nil {
		t.Fatalf("GenerateText: %v", err)
	}
	if reply != "mode=off" {
		t.Fatalf("kiro text generation ran with %q, want autopilot off", reply)
	}
}

func TestACPCanCompactContextGating(t *testing.T) {
	t.Parallel()

	for _, tc := range []Config{
		{InstanceID: "custom-acp", Command: "custom-agent"},
		{InstanceID: "opencode", Command: "opencode"},
		{InstanceID: "kiro", Command: "kiro-cli"},
	} {
		adapter := NewAdapter(tc)
		if adapter.Capabilities().Context.CanCompactContext {
			t.Fatalf("%s adapter must not advertise CanCompactContext before runtime command discovery", tc.InstanceID)
		}
		sess := &Session{adapter: adapter, nativeSessionID: "sess-1"}
		sess.handleSessionUpdate(SessionNotification{SessionID: "sess-1"}, &SessionUpdateEnvelope{
			SessionUpdate: "available_commands_update",
			AvailableCommands: []AvailableCommand{
				{Name: "/compact", Description: "Compact conversation context"},
			},
		})
		if !adapter.Capabilities().Context.CanCompactContext || !sess.ProviderSession().Capabilities.Context.CanCompactContext {
			t.Fatalf("%s adapter must advertise CanCompactContext after discovering /compact", tc.InstanceID)
		}
		sess.handleSessionUpdate(SessionNotification{SessionID: "sess-1"}, &SessionUpdateEnvelope{
			SessionUpdate: "available_commands_update",
			AvailableCommands: []AvailableCommand{
				{Name: "review", Description: "Review code"},
			},
		})
		if adapter.Capabilities().Context.CanCompactContext || sess.ProviderSession().Capabilities.Context.CanCompactContext {
			t.Fatalf("%s adapter must clear CanCompactContext when runtime omits compact command", tc.InstanceID)
		}
	}
}

func TestOpenSessionInjectsSessionGitHubEnvAndRespectsProviderOverride(t *testing.T) {
	t.Setenv("GH_HOST", "ghe.stale.local")
	t.Setenv("GH_TOKEN", "gho_ambient_gh")
	t.Setenv("GITHUB_TOKEN", "gho_ambient_github")
	t.Setenv("GH_ENTERPRISE_TOKEN", "gho_ambient_ent")
	t.Setenv("GITHUB_ENTERPRISE_TOKEN", "gho_ambient_ent_2")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	runEnvCheck := func(t *testing.T, providerEnv, sessionEnv map[string]string) map[string]string {
		t.Helper()
		env := map[string]string{
			"GO_WANT_ACP_HELPER":  "1",
			"ACP_HELPER_SCENARIO": "echo_env",
		}
		for k, v := range providerEnv {
			env[k] = v
		}
		adapter := NewAdapter(Config{
			InstanceID:   "acp-env-test",
			DisplayName:  "ACP Env Test",
			Command:      os.Args[0],
			Args:         []string{"-test.run=^TestHelperProcess$"},
			Env:          env,
			Driver:       domain.DriverACP,
			DefaultModel: "model-default",
		})
		tid := domain.NewThreadID()
		policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: domain.InteractionModeDefault, Cwd: t.TempDir()}
		sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
			ThreadID:      tid,
			Env:           sessionEnv,
			RuntimePolicy: policy,
		})
		if err != nil {
			t.Fatalf("OpenSession: %v", err)
		}
		defer sess.Close(context.Background())
		pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: tid, RuntimePolicy: policy})
		if err != nil {
			t.Fatalf("EnsureThread: %v", err)
		}
		providertest.StartTurn(t, ctx, sess, providertest.TurnInput(tid, pt, "check env", policy, domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "model-default"}))
		raw := streamedReply(turnEvents(t, sess))
		var got map[string]string
		if err := json.Unmarshal([]byte(raw), &got); err != nil {
			t.Fatalf("unmarshal agent env %q: %v", raw, err)
		}
		return got
	}

	gotPublic := runEnvCheck(t, nil, map[string]string{"GH_TOKEN": "gho_routed_public"})
	if gotPublic["GH_TOKEN"] != "gho_routed_public" ||
		gotPublic["GH_HOST"] != "" ||
		gotPublic["GITHUB_TOKEN"] != "" ||
		gotPublic["GH_ENTERPRISE_TOKEN"] != "" ||
		gotPublic["GITHUB_ENTERPRISE_TOKEN"] != "" {
		t.Fatalf("expected routed public GH_TOKEN with stale ambient GitHub env stripped, got %+v", gotPublic)
	}

	got := runEnvCheck(t, nil, map[string]string{"GH_TOKEN": "gho_routed_acp", "GH_HOST": "ghe.corp.local"})
	if got["GH_TOKEN"] != "gho_routed_acp" ||
		got["GH_HOST"] != "ghe.corp.local" ||
		got["GITHUB_TOKEN"] != "" ||
		got["GH_ENTERPRISE_TOKEN"] != "" ||
		got["GITHUB_ENTERPRISE_TOKEN"] != "" {
		t.Fatalf("expected routed GH_TOKEN/GH_HOST with stale ambient tokens stripped, got %+v", got)
	}

	gotOverride := runEnvCheck(t, map[string]string{"GH_ENTERPRISE_TOKEN": "gho_explicit_ent_bot"}, map[string]string{"GH_TOKEN": "gho_routed_acp", "GH_HOST": "ghe.corp.local"})
	if gotOverride["GH_ENTERPRISE_TOKEN"] != "gho_explicit_ent_bot" || gotOverride["GH_TOKEN"] == "gho_routed_acp" || gotOverride["GH_HOST"] == "ghe.corp.local" {
		t.Fatalf("expected explicit provider GH_ENTERPRISE_TOKEN to win, got %+v", gotOverride)
	}
}
