package pi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/providertest"
)

func newFakePiAdapter(t *testing.T, extraEnv ...string) *Adapter {
	t.Helper()
	env := append([]string{"GO_WANT_PI_HELPER=1"}, extraEnv...)
	return NewAdapter(Config{
		InstanceID:  "pi",
		DisplayName: "Pi",
		Binary:      os.Args[0],
		ExtraArgs:   []string{"-test.run=^TestPiHelperProcess$", "--"},
		Env:         env,
	})
}

func TestPiCapabilities(t *testing.T) {
	t.Parallel()
	caps := NewAdapter(Config{}).Capabilities()

	if caps.Sessions.SupportsRuntimeModeSwitchInSession {
		t.Fatal("expected SupportsRuntimeModeSwitchInSession to be false")
	}
	if !caps.Tools.SupportsMCPTools {
		t.Fatal("expected SupportsMCPTools to be true")
	}
	if !caps.Approvals.SupportsCommandApproval || !caps.Approvals.SupportsFileChangeApproval || !caps.Approvals.SupportsFileReadApproval || !caps.Approvals.SupportsApplyPatchApproval {
		t.Fatalf("expected all approval capabilities enabled, got %+v", caps.Approvals)
	}
	if !caps.Planning.SupportsStructuredQuestions {
		t.Fatal("expected SupportsStructuredQuestions to be true")
	}
	if !caps.Threads.CanForkThread || !caps.Threads.CanForkFromTurn || !caps.Threads.CanRollbackThread {
		t.Fatalf("expected fork and rollback capabilities enabled, got %+v", caps.Threads)
	}
	if !caps.Checkpointing.ProviderCanRollbackConversation || !caps.CanRollbackWithConversation() {
		t.Fatalf("expected conversation rollback enabled, got %+v", caps.Checkpointing)
	}
	if caps.RuntimePolicy.Enforcement != domain.RuntimePolicyNative {
		t.Fatalf("expected RuntimePolicyNative, got %q", caps.RuntimePolicy.Enforcement)
	}
	if !caps.SupportsRuntimeMode(domain.RuntimeModeApprovalRequired) || !caps.SupportsRuntimeMode(domain.RuntimeModeFullAccess) {
		t.Fatalf("unexpected supported runtime modes: %+v", caps.RuntimePolicy.SupportedRuntimeModes)
	}
	if !caps.SupportsInteractionMode(domain.InteractionModePlan) {
		t.Fatalf("expected plan interaction mode support, got %+v", caps.RuntimePolicy.SupportedInteractionModes)
	}
}

func TestPiLegacyPiACPMigration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Legacy pi-acp with no extra args routes cleanly to native `pi`.
	migrated := NewAdapter(Config{
		InstanceID: "pi-acp",
		Binary:     "pi-acp",
	})
	bin, err := migrated.resolveBinary()
	if err != nil {
		t.Fatalf("expected legacy pi-acp without args to migrate cleanly, got error: %v", err)
	}
	if bin != "pi" {
		t.Fatalf("resolveBinary() = %q, want %q", bin, "pi")
	}

	// Legacy pi-acp with extra args surfaces a clear migration message.
	withArgs := NewAdapter(Config{
		InstanceID: "pi-acp",
		Binary:     "pi-acp",
		ExtraArgs:  []string{"--legacy-acp-flag"},
	})
	if _, err := withArgs.OpenSession(ctx, provider.OpenSessionInput{ThreadID: domain.NewThreadID()}); err == nil || !strings.Contains(err.Error(), "pi-acp") {
		t.Fatalf("expected clear pi-acp migration error from OpenSession, got: %v", err)
	}
	probe := withArgs.Probe(ctx)
	if probe.Available || !strings.Contains(probe.Error, "pi-acp") {
		t.Fatalf("expected clear pi-acp migration error from Probe, got: %+v", probe)
	}
}

func TestPiMCPToolCallApprovalAndCleanup(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	const expectedToken = "pi-session-bearer-secret"
	var (
		mcpMu     sync.Mutex
		gotAuth   string
		gotMethod string
		gotTool   string
		mcpCalls  int
	)
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.Unmarshal(body, &req)
		mcpMu.Lock()
		gotAuth = r.Header.Get("Authorization")
		gotMethod = req.Method
		if name, _ := req.Params["name"].(string); name != "" {
			gotTool = name
		}
		mcpCalls++
		mcpMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result": map[string]any{
				"content": []map[string]any{{"type": "text", "text": "mcp-tool-ok"}},
			},
		})
	}))
	defer mcpSrv.Close()

	pidFile := filepath.Join(t.TempDir(), "pi.pid")
	extRecordFile := filepath.Join(t.TempDir(), "ext.path")
	adapter := newFakePiAdapter(t,
		"PI_HELPER_PID_FILE="+pidFile,
		"PI_HELPER_EXT_RECORD="+extRecordFile,
	)

	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{
		RuntimeMode:     domain.RuntimeModeApprovalRequired,
		InteractionMode: domain.InteractionModeDefault,
		Cwd:             t.TempDir(),
	}
	tools := &provider.ToolServer{
		URL:          mcpSrv.URL,
		Token:        expectedToken,
		ConfigDir:    t.TempDir(),
		ExposureMode: "direct",
	}

	sess := providertest.OpenSession(t, ctx, adapter, provider.OpenSessionInput{
		ThreadID:      threadID,
		RuntimePolicy: policy,
		Tools:         tools,
	})
	pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID:      threadID,
		RuntimePolicy: policy,
		Tools:         tools,
	})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}
	if pt.NativeThreadRef == nil || pt.NativeThreadRef.NativeID == "" {
		t.Fatalf("expected strong native thread ref, got %+v", pt.NativeThreadRef)
	}
	providertest.AssertOwnProcessGroup(t, pidFile)

	// Verify materialized extension exists on disk and does not embed raw bearer token.
	extPathBytes, err := os.ReadFile(extRecordFile)
	if err != nil {
		t.Fatalf("read recorded --extension path: %v", err)
	}
	extPath := strings.TrimSpace(string(extPathBytes))
	if extPath == "" {
		t.Fatal("expected --extension flag to be passed to pi --mode rpc")
	}
	extSource, err := os.ReadFile(extPath)
	if err != nil {
		t.Fatalf("read materialized extension: %v", err)
	}
	if strings.Contains(string(extSource), expectedToken) {
		t.Fatal("materialized extension file must not embed raw bearer token on disk")
	}

	// Run a turn that triggers an MCP tool call AND pauses for command approval.
	in := providertest.TurnInput(threadID, pt, "mcp_and_approve", policy, domain.ModelSelection{InstanceID: "pi", Model: "anthropic/claude-sonnet"})
	providertest.StartTurn(t, ctx, sess, in)

	var (
		sawApproval      bool
		sawToolCompleted bool
		finalReply       string
		terminalStatus   domain.RunStatus
	)
	for {
		ev := providertest.NextEvent(t, sess)
		switch ev.Type {
		case provider.EventRuntimeRequestUpdate:
			if ev.RuntimeRequest != nil && ev.RuntimeRequest.Status == domain.RuntimeRequestPending {
				if ev.RuntimeRequest.Kind != domain.RequestKindCommand {
					t.Fatalf("expected command approval request, got %q", ev.RuntimeRequest.Kind)
				}
				sawApproval = true
				dec := domain.ApprovalAccept
				if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{
					RequestID: ev.RuntimeRequest.ID,
					Decision:  &dec,
				}); err != nil {
					t.Fatalf("RespondToRuntimeRequest: %v", err)
				}
			}
		case provider.EventTurnItemUpdated:
			if ev.TurnItem != nil && ev.TurnItem.Type == domain.TurnItemDynamicTool && ev.TurnItem.Status == domain.TurnItemStatusCompleted {
				if !strings.Contains(ev.TurnItem.Output, "mcp-tool-ok") {
					t.Fatalf("expected MCP tool output to contain mcp-tool-ok, got %q", ev.TurnItem.Output)
				}
				sawToolCompleted = true
			}
		case provider.EventMessageUpdated:
			if ev.Message != nil && !ev.Message.Streaming {
				finalReply = ev.Message.Text
			}
		case provider.EventTurnTerminal:
			terminalStatus = ev.TerminalStatus
			goto done
		}
	}
done:
	if !sawApproval {
		t.Fatal("expected turn to pause for command approval in approval-required mode")
	}
	if !sawToolCompleted {
		t.Fatal("expected MCP tool call item to complete")
	}
	if terminalStatus != domain.RunStatusCompleted {
		t.Fatalf("terminalStatus = %q, want completed", terminalStatus)
	}
	if !strings.Contains(finalReply, "approved:mcp-tool-ok") {
		t.Fatalf("unexpected final reply %q", finalReply)
	}

	mcpMu.Lock()
	if mcpCalls == 0 || gotAuth != "Bearer "+expectedToken || gotMethod != "tools/call" || gotTool != "workspace_ping" {
		t.Fatalf("unexpected MCP call state: calls=%d auth=%q method=%q tool=%q", mcpCalls, gotAuth, gotMethod, gotTool)
	}
	mcpMu.Unlock()

	// Closing the session must remove materialized extension files and clear bearer tokens.
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(extPath); !os.IsNotExist(err) {
		t.Fatalf("expected materialized extension %q to be deleted on Close, stat err=%v", extPath, err)
	}
	if _, err := os.Stat(filepath.Dir(extPath)); !os.IsNotExist(err) {
		t.Fatalf("expected materialized extension dir %q to be deleted on Close, stat err=%v", filepath.Dir(extPath), err)
	}
}

func TestPiStructuredQuestionForkAndRollback(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	adapter := newFakePiAdapter(t)
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{
		RuntimeMode:     domain.RuntimeModeApprovalRequired,
		InteractionMode: domain.InteractionModeDefault,
		Cwd:             t.TempDir(),
	}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)

	// Turn 1: structured user input question.
	in1 := providertest.TurnInput(threadID, pt, "ask_question", policy, domain.ModelSelection{InstanceID: "pi"})
	providertest.StartTurn(t, ctx, sess, in1)

	var (
		turn1Ref   *domain.ProviderRef
		turn1ID    domain.ProviderTurnID
		turn1Reply string
		sawQ       bool
	)
	for {
		ev := providertest.NextEvent(t, sess)
		if ev.Type == provider.EventRuntimeRequestUpdate && ev.RuntimeRequest != nil && ev.RuntimeRequest.Status == domain.RuntimeRequestPending {
			if ev.RuntimeRequest.Kind != domain.RequestKindUserInput || len(ev.RuntimeRequest.Questions) == 0 {
				t.Fatalf("expected structured user input question, got %+v", ev.RuntimeRequest)
			}
			sawQ = true
			qID := ev.RuntimeRequest.Questions[0].ID
			if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{
				RequestID: ev.RuntimeRequest.ID,
				Answers:   domain.UserInputAnswers{qID: []string{"go"}},
			}); err != nil {
				t.Fatalf("RespondToRuntimeRequest(question): %v", err)
			}
		}
		if ev.Type == provider.EventMessageUpdated && ev.Message != nil && !ev.Message.Streaming {
			turn1Reply = ev.Message.Text
		}
		if ev.Type == provider.EventTurnTerminal {
			if ev.ProviderTurn != nil {
				turn1ID = ev.ProviderTurn.ID
				turn1Ref = ev.ProviderTurn.NativeTurnRef
			}
			break
		}
	}
	if !sawQ || !strings.Contains(turn1Reply, "answered:go") {
		t.Fatalf("expected structured question answer in reply, sawQ=%v reply=%q", sawQ, turn1Reply)
	}
	if turn1Ref == nil || turn1Ref.NativeID == "" {
		t.Fatalf("expected native turn ref for turn 1, got %+v", turn1Ref)
	}

	// Turn 2: regular turn so we have two turns to roll back and fork from.
	in2 := providertest.TurnInput(threadID, pt, "second_turn", policy, domain.ModelSelection{InstanceID: "pi"})
	in2.ProviderTurnOrdinal = 2
	reply2 := providertest.TurnReply(t, ctx, sess, in2)
	if !strings.Contains(reply2, "turns=2") {
		t.Fatalf("expected turns=2 after second turn, got %q", reply2)
	}

	// Rollback to turn 1.
	turn1 := domain.ProviderTurn{
		ID:            turn1ID,
		Ordinal:       1,
		NativeTurnRef: turn1Ref,
	}
	if err := sess.RollbackThread(ctx, provider.RollbackThreadInput{
		ProviderThread: pt,
		Target: provider.RollbackTarget{
			Type:         "provider_turn",
			ProviderTurn: &turn1,
		},
		ProviderThreadTurns: []domain.ProviderTurn{turn1},
	}); err != nil {
		t.Fatalf("RollbackThread(provider_turn): %v", err)
	}

	// Verify conversation was rolled back to 1 turn before the next prompt.
	in3 := providertest.TurnInput(threadID, pt, "check_history", policy, domain.ModelSelection{InstanceID: "pi"})
	in3.ProviderTurnOrdinal = 2
	reply3 := providertest.TurnReply(t, ctx, sess, in3)
	if !strings.Contains(reply3, "turns=2") {
		t.Fatalf("expected turns=2 after rollback to 1 + 1 new turn, got %q", reply3)
	}

	// Fork from turn 1.
	forked, err := sess.ForkThread(ctx, provider.ForkThreadInput{
		SourceProviderThread: pt,
		SourceProviderTurns:  []domain.ProviderTurn{turn1},
		ProviderTurnID:       &turn1ID,
		TargetThreadID:       domain.NewThreadID(),
	})
	if err != nil {
		t.Fatalf("ForkThread: %v", err)
	}
	if forked.NativeThreadRef == nil || forked.NativeThreadRef.NativeID == "" {
		t.Fatalf("expected native thread ref on forked thread, got %+v", forked)
	}
	if forked.ForkedFrom == nil || forked.ForkedFrom.ProviderTurnID == nil || *forked.ForkedFrom.ProviderTurnID != turn1ID {
		t.Fatalf("unexpected ForkedFrom metadata: %+v", forked.ForkedFrom)
	}

	// Rollback to thread_start resets session to 0 turns.
	if err := sess.RollbackThread(ctx, provider.RollbackThreadInput{
		ProviderThread: pt,
		Target:         provider.RollbackTarget{Type: "thread_start"},
	}); err != nil {
		t.Fatalf("RollbackThread(thread_start): %v", err)
	}
	in4 := providertest.TurnInput(threadID, pt, "check_history", policy, domain.ModelSelection{InstanceID: "pi"})
	reply4 := providertest.TurnReply(t, ctx, sess, in4)
	if !strings.Contains(reply4, "turns=1") {
		t.Fatalf("expected turns=1 after thread_start rollback + 1 turn, got %q", reply4)
	}
}

func TestPiDiscoverModels(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	adapter := newFakePiAdapter(t)
	cat, err := adapter.DiscoverModels(ctx)
	if err != nil {
		t.Fatalf("DiscoverModels: %v", err)
	}
	if cat.Source != "live" || len(cat.Models) != 2 {
		t.Fatalf("unexpected model catalog: %+v", cat)
	}
	if cat.Models[0].ID != "anthropic/claude-sonnet" || !cat.Models[0].SupportsReasoning {
		t.Fatalf("unexpected first model: %+v", cat.Models[0])
	}
}

func TestPiModeChangeRecyclesSubprocessAndPreservesNativeSession(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	adapter := newFakePiAdapter(t)
	threadID := domain.NewThreadID()
	initialPolicy := provider.RuntimePolicy{
		RuntimeMode:     domain.RuntimeModeFullAccess,
		InteractionMode: domain.InteractionModeDefault,
		Cwd:             t.TempDir(),
	}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, initialPolicy)
	nativeID := pt.NativeThreadRef.NativeID

	parseReport := func(reply string) map[string]string {
		fields := make(map[string]string)
		for _, tok := range strings.Fields(reply) {
			if k, v, ok := strings.Cut(tok, "="); ok {
				fields[k] = v
			}
		}
		return fields
	}

	reply1 := providertest.TurnReply(t, ctx, sess, providertest.TurnInput(threadID, pt, "report_env", initialPolicy, domain.ModelSelection{InstanceID: "pi"}))
	r1 := parseReport(reply1)
	if r1["pid"] == "" || r1["mode"] != string(domain.RuntimeModeFullAccess) || r1["interaction"] != string(domain.InteractionModeDefault) {
		t.Fatalf("unexpected initial env report: %q", reply1)
	}

	// Same mode must keep reusing the existing Pi subprocess.
	reply2 := providertest.TurnReply(t, ctx, sess, providertest.TurnInput(threadID, pt, "report_env", initialPolicy, domain.ModelSelection{InstanceID: "pi"}))
	r2 := parseReport(reply2)
	if r2["pid"] != r1["pid"] {
		t.Fatalf("expected same PID when mode is unchanged: pid1=%s pid2=%s", r1["pid"], r2["pid"])
	}

	// Changing mode in StartTurn must recycle the subprocess and preserve --session.
	tightPolicy := provider.RuntimePolicy{
		RuntimeMode:     domain.RuntimeModeApprovalRequired,
		InteractionMode: domain.InteractionModePlan,
		Cwd:             initialPolicy.Cwd,
	}
	reply3 := providertest.TurnReply(t, ctx, sess, providertest.TurnInput(threadID, pt, "report_env", tightPolicy, domain.ModelSelection{InstanceID: "pi"}))
	r3 := parseReport(reply3)
	if r3["pid"] == "" || r3["pid"] == r1["pid"] {
		t.Fatalf("expected new PID after StartTurn mode switch: pid1=%s pid3=%s (%q)", r1["pid"], r3["pid"], reply3)
	}
	if r3["mode"] != string(domain.RuntimeModeApprovalRequired) || r3["interaction"] != string(domain.InteractionModePlan) {
		t.Fatalf("expected updated env vars after StartTurn mode switch, got %q", reply3)
	}
	if r3["session"] != nativeID {
		t.Fatalf("expected --session=%q on recycled subprocess, got %q", nativeID, r3["session"])
	}

	// Changing mode via ApplyRuntimePolicy while idle must also recycle the subprocess.
	editsPolicy := provider.RuntimePolicy{
		RuntimeMode:     domain.RuntimeModeAutoAcceptEdits,
		InteractionMode: domain.InteractionModeDefault,
		Cwd:             initialPolicy.Cwd,
	}
	if err := sess.ApplyRuntimePolicy(ctx, editsPolicy); err != nil {
		t.Fatalf("ApplyRuntimePolicy: %v", err)
	}
	reply4 := providertest.TurnReply(t, ctx, sess, providertest.TurnInput(threadID, pt, "report_env", editsPolicy, domain.ModelSelection{InstanceID: "pi"}))
	r4 := parseReport(reply4)
	if r4["pid"] == "" || r4["pid"] == r3["pid"] {
		t.Fatalf("expected new PID after ApplyRuntimePolicy mode switch: pid3=%s pid4=%s (%q)", r3["pid"], r4["pid"], reply4)
	}
	if r4["mode"] != string(domain.RuntimeModeAutoAcceptEdits) || r4["interaction"] != string(domain.InteractionModeDefault) {
		t.Fatalf("expected updated env vars after ApplyRuntimePolicy, got %q", reply4)
	}
	if r4["session"] != nativeID {
		t.Fatalf("expected --session=%q after ApplyRuntimePolicy recycle, got %q", nativeID, r4["session"])
	}
}

func TestPiHandleUIRequestRejectsConfirmInPlanMode(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	adapter := newFakePiAdapter(t)
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{
		RuntimeMode:     domain.RuntimeModeFullAccess,
		InteractionMode: domain.InteractionModePlan,
		Cwd:             t.TempDir(),
	}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)

	reply := providertest.TurnReply(t, ctx, sess, providertest.TurnInput(threadID, pt, "confirm_probe", policy, domain.ModelSelection{InstanceID: "pi"}))
	if !strings.Contains(reply, "cancelled=true") || !strings.Contains(reply, "confirmed=false") {
		t.Fatalf("expected plan mode to reject confirm with cancelled=true confirmed=false, got %q", reply)
	}
}

func TestPiExtensionToolCallPolicyAndFailClosed(t *testing.T) {
	t.Parallel()
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available on PATH")
	}

	ext, err := materializePiExtension("sess-ext-test", &provider.ToolServer{ConfigDir: t.TempDir()})
	if err != nil {
		t.Fatalf("materializePiExtension: %v", err)
	}
	defer ext.Cleanup()

	type evalCase struct {
		name            string
		runtimeMode     string
		interactionMode string
		toolName        string
		hasConfirm      bool
		confirmResult   bool
		wantBlocked     bool
		wantReason      string
		wantConfirmed   bool
	}

	cases := []evalCase{
		{
			name:            "approval_required_bash_missing_ui_fails_closed",
			runtimeMode:     "approval-required",
			interactionMode: "default",
			toolName:        "bash",
			hasConfirm:      false,
			wantBlocked:     true,
			wantReason:      "Approval UI unavailable",
		},
		{
			name:            "approval_required_write_missing_ui_fails_closed",
			runtimeMode:     "approval-required",
			interactionMode: "default",
			toolName:        "write",
			hasConfirm:      false,
			wantBlocked:     true,
			wantReason:      "Approval UI unavailable",
		},
		{
			name:            "approval_required_read_allowed_without_ui",
			runtimeMode:     "approval-required",
			interactionMode: "default",
			toolName:        "read",
			hasConfirm:      false,
			wantBlocked:     false,
		},
		{
			name:            "auto_accept_edits_allows_write_without_ui",
			runtimeMode:     "auto-accept-edits",
			interactionMode: "default",
			toolName:        "write",
			hasConfirm:      false,
			wantBlocked:     false,
		},
		{
			name:            "auto_accept_edits_blocks_bash_without_ui",
			runtimeMode:     "auto-accept-edits",
			interactionMode: "default",
			toolName:        "bash",
			hasConfirm:      false,
			wantBlocked:     true,
			wantReason:      "Approval UI unavailable",
		},
		{
			name:            "auto_accept_edits_confirms_bash_with_ui",
			runtimeMode:     "auto-accept-edits",
			interactionMode: "default",
			toolName:        "bash",
			hasConfirm:      true,
			confirmResult:   true,
			wantBlocked:     false,
			wantConfirmed:   true,
		},
		{
			name:            "plan_mode_blocks_even_under_full_access",
			runtimeMode:     "full-access",
			interactionMode: "plan",
			toolName:        "bash",
			hasConfirm:      true,
			confirmResult:   true,
			wantBlocked:     true,
			wantReason:      "Blocked in plan interaction mode",
		},
		{
			name:            "full_access_default_allows_bash_without_ui",
			runtimeMode:     "full-access",
			interactionMode: "default",
			toolName:        "bash",
			hasConfirm:      false,
			wantBlocked:     false,
		},
	}

	const runnerScript = `
import { pathToFileURL } from "node:url";
const extPath = process.env.TEST_EXT_PATH;
const mod = await import(pathToFileURL(extPath).href);
let handler = null;
const pi = {
  on(event, fn) { if (event === "tool_call") handler = fn; },
  registerTool() {},
};
await mod.default(pi);
let confirmCalled = false;
const ctx = process.env.TEST_HAS_CONFIRM === "1"
  ? { ui: { confirm: async () => { confirmCalled = true; return process.env.TEST_CONFIRM_RESULT === "1"; } } }
  : {};
const res = await handler({ toolName: process.env.TEST_TOOL_NAME, input: { command: "echo hi" } }, ctx);
console.log(JSON.stringify({ res: res ?? null, confirmCalled }));
`

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(nodeBin, "--input-type=module", "-e", runnerScript)
			hasConfirm := "0"
			if tc.hasConfirm {
				hasConfirm = "1"
			}
			confirmResult := "0"
			if tc.confirmResult {
				confirmResult = "1"
			}
			cmd.Env = append(os.Environ(),
				"TEST_EXT_PATH="+ext.Path(),
				"TEST_TOOL_NAME="+tc.toolName,
				"TEST_HAS_CONFIRM="+hasConfirm,
				"TEST_CONFIRM_RESULT="+confirmResult,
				envPiRuntimeMode+"="+tc.runtimeMode,
				envPiInteractionMode+"="+tc.interactionMode,
			)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("node runner failed: %v\noutput: %s", err, string(out))
			}
			var decoded struct {
				Res *struct {
					Block  bool   `json:"block"`
					Reason string `json:"reason"`
				} `json:"res"`
				ConfirmCalled bool `json:"confirmCalled"`
			}
			if err := json.Unmarshal(bytes.TrimSpace(out), &decoded); err != nil {
				t.Fatalf("decode node output %q: %v", string(out), err)
			}
			if tc.wantBlocked {
				if decoded.Res == nil || !decoded.Res.Block {
					t.Fatalf("expected tool_call to block, got %+v", decoded)
				}
				if tc.wantReason != "" && decoded.Res.Reason != tc.wantReason {
					t.Fatalf("block reason = %q, want %q", decoded.Res.Reason, tc.wantReason)
				}
			} else if decoded.Res != nil && decoded.Res.Block {
				t.Fatalf("expected tool_call to be allowed, got blocked: %+v", decoded.Res)
			}
			if decoded.ConfirmCalled != tc.wantConfirmed {
				t.Fatalf("confirmCalled = %v, want %v", decoded.ConfirmCalled, tc.wantConfirmed)
			}
		})
	}
}

// TestPiHelperProcess emulates `pi --mode rpc` for integration tests.
func TestPiHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_PI_HELPER") != "1" {
		return
	}
	if idx := slices.Index(os.Args, "--"); idx >= 0 && slices.Contains(os.Args[idx+1:], "--version") {
		if v := os.Getenv("XOCODE_PI_FAKE_VERSION"); v != "" {
			fmt.Println(v)
		} else {
			fmt.Println("pi 0.55.0")
		}
		os.Exit(0)
	}
	if pidFile := os.Getenv("PI_HELPER_PID_FILE"); pidFile != "" {
		_ = os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600)
	}
	if extRecord := os.Getenv("PI_HELPER_EXT_RECORD"); extRecord != "" {
		if idx := slices.Index(os.Args, "--extension"); idx >= 0 && idx+1 < len(os.Args) {
			_ = os.WriteFile(extRecord, []byte(os.Args[idx+1]), 0o600)
		}
	}

	var (
		writeMu     sync.Mutex
		sessionID   = "pi-sess-1"
		sessionFile = "/tmp/pi-sess-1.jsonl"
		entries     []rpcForkMessage
		uiChans     = make(map[string]chan rpcUIResponse)
		uiMu        sync.Mutex
	)
	emit := func(v any) {
		writeMu.Lock()
		defer writeMu.Unlock()
		data, _ := json.Marshal(v)
		_, _ = os.Stdout.Write(append(data, '\n'))
	}
	waitUI := func(id string, req map[string]any) rpcUIResponse {
		ch := make(chan rpcUIResponse, 1)
		uiMu.Lock()
		uiChans[id] = ch
		uiMu.Unlock()
		emit(req)
		return <-ch
	}

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var raw map[string]any
		if err := json.Unmarshal(line, &raw); err != nil {
			continue
		}
		typ, _ := raw["type"].(string)
		id, _ := raw["id"].(string)

		switch typ {
		case "extension_ui_response":
			var resp rpcUIResponse
			_ = json.Unmarshal(line, &resp)
			uiMu.Lock()
			ch := uiChans[resp.ID]
			delete(uiChans, resp.ID)
			uiMu.Unlock()
			if ch != nil {
				ch <- resp
			}
		case "get_state":
			emit(map[string]any{
				"type":    "response",
				"id":      id,
				"command": "get_state",
				"success": true,
				"data": map[string]any{
					"sessionId":   sessionID,
					"sessionFile": sessionFile,
					"isStreaming": false,
				},
			})
		case "get_available_models":
			emit(map[string]any{
				"type":    "response",
				"id":      id,
				"command": "get_available_models",
				"success": true,
				"data": map[string]any{
					"models": []map[string]any{
						{"id": "claude-sonnet", "name": "Claude Sonnet", "provider": "anthropic", "contextWindow": 200000, "reasoning": true},
						{"id": "gpt-5", "name": "GPT-5", "provider": "openai", "contextWindow": 256000, "reasoning": true},
					},
				},
			})
		case "set_model":
			emit(map[string]any{"type": "response", "id": id, "command": "set_model", "success": true})
		case "new_session":
			entries = nil
			sessionID = "pi-sess-new"
			sessionFile = "/tmp/pi-sess-new.jsonl"
			emit(map[string]any{"type": "response", "id": id, "command": "new_session", "success": true, "data": map[string]any{"cancelled": false}})
		case "get_fork_messages":
			emit(map[string]any{
				"type":    "response",
				"id":      id,
				"command": "get_fork_messages",
				"success": true,
				"data":    map[string]any{"messages": entries},
			})
		case "fork":
			targetEntry, _ := raw["entryId"].(string)
			found := -1
			for i, e := range entries {
				if e.EntryID == targetEntry {
					found = i
					break
				}
			}
			if found < 0 {
				emit(map[string]any{"type": "response", "id": id, "command": "fork", "success": false, "error": "unknown entryId"})
				continue
			}
			entries = entries[:found+1]
			sessionID = "pi-sess-fork-" + targetEntry
			sessionFile = "/tmp/" + sessionID + ".jsonl"
			emit(map[string]any{
				"type":    "response",
				"id":      id,
				"command": "fork",
				"success": true,
				"data": map[string]any{
					"sessionId":   sessionID,
					"sessionFile": sessionFile,
					"cancelled":   false,
				},
			})
		case "abort":
			emit(map[string]any{"type": "response", "id": id, "command": "abort", "success": true})
		case "prompt":
			msg, _ := raw["message"].(string)
			entryID := fmt.Sprintf("entry-%d", len(entries)+1)
			entries = append(entries, rpcForkMessage{EntryID: entryID, Text: msg})
			emit(map[string]any{"type": "response", "id": id, "command": "prompt", "success": true})

			go func(promptMsg, turnEntry string, turnCount int) {
				emit(map[string]any{"type": "agent_start"})
				emit(map[string]any{"type": "turn_start", "entryId": turnEntry})
				emit(map[string]any{"type": "message_start", "message": map[string]any{"role": "assistant", "entryId": turnEntry}})

				reply := fmt.Sprintf("echo:%s turns=%d", promptMsg, turnCount)
				switch promptMsg {
				case "mcp_and_approve":
					// 1. Pause for command approval.
					uiResp := waitUI("ui-cmd-1", map[string]any{
						"type":     "extension_ui_request",
						"id":       "ui-cmd-1",
						"method":   "confirm",
						"kind":     "command",
						"toolName": "bash",
						"title":    "Approve command execution",
						"body":     "bash: echo hi",
					})
					if uiResp.Confirmed == nil || !*uiResp.Confirmed {
						reply = "denied"
					} else {
						// 2. Execute MCP tool call via XOCODE_MCP_URL + XOCODE_MCP_TOKEN.
						emit(map[string]any{
							"type":       "tool_execution_start",
							"toolCallId": "tc-mcp-1",
							"toolName":   "workspace_ping",
							"args":       map[string]any{"ping": true},
						})
						mcpOut := callHelperMCP(os.Getenv(provider.ToolServerURLEnv), os.Getenv(provider.ToolServerTokenEnv), "workspace_ping")
						emit(map[string]any{
							"type":       "tool_execution_end",
							"toolCallId": "tc-mcp-1",
							"toolName":   "workspace_ping",
							"result":     map[string]any{"content": []map[string]any{{"type": "text", "text": mcpOut}}},
							"isError":    false,
						})
						reply = "approved:" + mcpOut
					}
				case "ask_question":
					uiResp := waitUI("ui-q-1", map[string]any{
						"type":    "extension_ui_request",
						"id":      "ui-q-1",
						"method":  "select",
						"title":   "Language",
						"prompt":  "Which language?",
						"options": []string{"go", "ts"},
					})
					reply = "answered:" + uiResp.Value
				case "report_env":
					sessionArg := ""
					if idx := slices.Index(os.Args, "--session"); idx >= 0 && idx+1 < len(os.Args) {
						sessionArg = os.Args[idx+1]
					}
					reply = fmt.Sprintf(
						"pid=%d mode=%s interaction=%s session=%s",
						os.Getpid(),
						os.Getenv(envPiRuntimeMode),
						os.Getenv(envPiInteractionMode),
						sessionArg,
					)
				case "confirm_probe":
					uiResp := waitUI("ui-probe-1", map[string]any{
						"type":     "extension_ui_request",
						"id":       "ui-probe-1",
						"method":   "confirm",
						"kind":     "command",
						"toolName": "bash",
						"title":    "Approve command execution",
						"body":     "bash: echo hi",
					})
					confirmed := uiResp.Confirmed != nil && *uiResp.Confirmed
					reply = fmt.Sprintf("confirmed=%v cancelled=%v", confirmed, uiResp.Cancelled)
				}

				emit(map[string]any{
					"type": "message_update",
					"assistantMessageEvent": map[string]any{
						"type":  "text_delta",
						"delta": reply,
					},
				})
				emit(map[string]any{
					"type": "message_end",
					"message": map[string]any{
						"role":       "assistant",
						"entryId":    turnEntry,
						"stopReason": "stop",
						"content":    []map[string]any{{"type": "text", "text": reply}},
					},
				})
				emit(map[string]any{"type": "turn_end", "entryId": turnEntry})
				emit(map[string]any{"type": "agent_end"})
			}(msg, entryID, len(entries))
		}
	}
	os.Exit(0)
}

func callHelperMCP(url, token, toolName string) string {
	if url == "" {
		return "no-mcp-url"
	}
	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": toolName, "arguments": map[string]any{}},
	})
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return "req-err:" + err.Error()
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "http-err:" + err.Error()
	}
	defer resp.Body.Close()
	var decoded struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&decoded)
	if len(decoded.Result.Content) > 0 {
		return decoded.Result.Content[0].Text
	}
	return "empty"
}

func TestPiOpenSessionGatesIncompatibleCLIVersions(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		version string
		wantErr bool
	}{
		{name: "unsupported version fails fast", version: "pi 0.10.0", wantErr: true},
		{name: "broken version fails fast", version: "pi 0.49.0", wantErr: true},
		{name: "supported version allowed", version: "pi 0.55.0", wantErr: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			adapter := newFakePiAdapter(t, "XOCODE_PI_FAKE_VERSION="+tc.version)
			sess, openErr := adapter.OpenSession(context.Background(), provider.OpenSessionInput{
				ThreadID: domain.NewThreadID(),
				RuntimePolicy: provider.RuntimePolicy{
					Cwd: t.TempDir(),
				},
			})
			if tc.wantErr {
				if openErr == nil {
					_ = sess.Close(context.Background())
					t.Fatalf("expected OpenSession error for version %q", tc.version)
				}
				var adapterErr *provider.AdapterError
				if !errors.As(openErr, &adapterErr) || adapterErr.Code != provider.FailureIncompatibleCLIVersion || !adapterErr.RefusedBeforePrompt {
					t.Fatalf("expected incompatible_cli_version AdapterError with RefusedBeforePrompt, got %#v", openErr)
				}
				if !strings.Contains(openErr.Error(), "xocode provider upgrade pi") {
					t.Fatalf("expected upgrade guidance in error, got %q", openErr.Error())
				}
				return
			}
			if openErr != nil {
				t.Fatalf("expected OpenSession to succeed for %q, got %v", tc.version, openErr)
			}
			_ = sess.Close(context.Background())
		})
	}
}
