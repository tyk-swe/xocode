package grok

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/acp"
)

func TestGrokFakeCLIHelper(t *testing.T) {
	if os.Getenv("XOCODE_GROK_FAKE_CLI") != "1" {
		return
	}
	args := extractHelperArgs(os.Args)
	runFakeGrokCLI(args)
	os.Exit(0)
}

func extractHelperArgs(argv []string) []string {
	for i, arg := range argv {
		if arg == "--" {
			return argv[i+1:]
		}
	}
	return nil
}

func writeFakeGrokScript(t *testing.T, stateDir string, envOverrides map[string]string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	scriptPath := filepath.Join(t.TempDir(), "grok")
	var envLines strings.Builder
	envLines.WriteString("export XOCODE_GROK_FAKE_CLI=1\n")
	envLines.WriteString(fmt.Sprintf("export XOCODE_GROK_STATE_DIR=%q\n", stateDir))
	for k, v := range envOverrides {
		envLines.WriteString(fmt.Sprintf("export %s=%q\n", k, v))
	}
	script := fmt.Sprintf("#!/bin/sh\n%sexec %q -test.run=^TestGrokFakeCLIHelper$ -- \"$@\"\n", envLines.String(), exe)
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake grok script: %v", err)
	}
	return scriptPath
}

func appendLogLine(stateDir, name string, payload any) {
	if stateDir == "" {
		return
	}
	b, _ := json.Marshal(payload)
	f, err := os.OpenFile(filepath.Join(stateDir, name), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	_, _ = f.Write(append(b, '\n'))
}

func runFakeGrokCLI(args []string) {
	stateDir := os.Getenv("XOCODE_GROK_STATE_DIR")
	version := os.Getenv("FAKE_GROK_VERSION")
	if version == "" {
		version = "1.0.52"
	}

	appendLogLine(stateDir, "invocations.jsonl", map[string]any{
		"args":               args,
		"referrer":           os.Getenv(EnvOAuth2Referrer),
		"disableAutoupdater": os.Getenv(EnvDisableAutoUpdater),
		"miseOffline":        os.Getenv("MISE_OFFLINE"),
	})

	if len(args) == 1 && args[0] == "--version" {
		fmt.Printf("grok %s\n", version)
		return
	}

	if len(args) == 1 && args[0] == "models" {
		mode := os.Getenv("FAKE_GROK_MODELS_MODE")
		switch mode {
		case "unauthenticated":
			fmt.Println("You are not authenticated. Run `grok login`.")
			return
		case "refresh_then_ok":
			marker := filepath.Join(stateDir, "refreshed")
			if _, err := os.Stat(marker); os.IsNotExist(err) {
				_ = os.WriteFile(marker, []byte("1"), 0o600)
				fmt.Println("You are not logged in.")
				return
			}
		}
		fmt.Println("You are logged in.")
		fmt.Println("Available models:")
		fmt.Println("  * grok-4.6-fast (default)")
		fmt.Println("  * grok-4.6")
		return
	}

	runFakeGrokACP(stateDir, version)
}

func runFakeGrokACP(stateDir, version string) {
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	var outMu sync.Mutex
	send := func(msg acp.RPCMessage) {
		b, _ := json.Marshal(msg)
		outMu.Lock()
		_, _ = os.Stdout.Write(append(b, '\n'))
		outMu.Unlock()
	}

	pendingResps := make(map[string]chan acp.RPCMessage)
	var pendingMu sync.Mutex

	callClient := func(id string, method string, params any) acp.RPCMessage {
		rawID, _ := json.Marshal(id)
		rawParams, _ := json.Marshal(params)
		ch := make(chan acp.RPCMessage, 1)
		pendingMu.Lock()
		pendingResps[id] = ch
		pendingMu.Unlock()
		send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, ID: rawID, Method: method, Params: rawParams})
		return <-ch
	}

	var cancelCh = make(chan map[string]any, 4)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var msg acp.RPCMessage
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}

		if msg.Method == "" && len(msg.ID) > 0 {
			var strID string
			if err := json.Unmarshal(msg.ID, &strID); err == nil {
				pendingMu.Lock()
				ch, ok := pendingResps[strID]
				delete(pendingResps, strID)
				pendingMu.Unlock()
				if ok {
					ch <- msg
				}
			}
			continue
		}

		appendLogLine(stateDir, "rpc.jsonl", map[string]any{
			"method": msg.Method,
			"params": json.RawMessage(msg.Params),
		})

		switch msg.Method {
		case acp.MethodInitialize:
			res := map[string]any{
				"protocolVersion": 1,
				"agentInfo":       map[string]any{"name": "grok", "version": version},
				"agentCapabilities": map[string]any{
					"loadSession": true,
				},
				"authMethods": []map[string]any{
					{"id": AuthMethodAPIKey, "name": "xAI API Key"},
					{"id": AuthMethodCachedToken, "name": "Cached Token"},
				},
				"_meta": map[string]any{
					"modelState": map[string]any{
						"currentModelId": "grok-4.6-fast",
						"availableModels": []map[string]any{
							{
								"modelId": "grok-4.6-fast",
								"name":    "Grok 4.6 Fast",
								"_meta": map[string]any{
									"totalContextTokens": 256000,
									"reasoningEffort":    "medium",
									"reasoningEfforts": []map[string]any{
										{"value": "high", "label": "High"},
										{"value": "medium", "label": "Medium", "default": true},
										{"value": "low", "label": "Low"},
									},
								},
							},
							{
								"modelId": "grok-4.6",
								"name":    "Grok 4.6",
							},
						},
					},
					"availableCommands": []map[string]any{
						{"name": "always-approve", "description": "skip"},
						{"name": "context", "description": "skip"},
						{"name": "plan", "description": "Enter plan mode"},
					},
				},
			}
			raw, _ := json.Marshal(res)
			send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, ID: msg.ID, Result: raw})

		case acp.MethodAuthenticate:
			send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, ID: msg.ID, Result: json.RawMessage(`{}`)})

		case acp.MethodSessionNew:
			var req acp.NewSessionRequest
			_ = json.Unmarshal(msg.Params, &req)
			sessionID := "grok-sess-1"
			if os.Getenv("FAKE_GROK_SESSION_FROM_CWD") == "1" {
				sessionID = filepath.Base(req.Cwd)
			}
			res := map[string]any{
				"sessionId": sessionID,
				"models": map[string]any{
					"currentModelId": "grok-4.6-fast",
					"availableModels": []map[string]any{
						{"modelId": "grok-4.6-fast", "name": "Grok 4.6 Fast"},
						{"modelId": "grok-4.6", "name": "Grok 4.6"},
					},
				},
			}
			raw, _ := json.Marshal(res)
			send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, ID: msg.ID, Result: raw})

		case acp.MethodSessionSetModel:
			var req acp.SetSessionModelRequest
			_ = json.Unmarshal(msg.Params, &req)
			if req.ModelID == DefaultModelSlug {
				send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, ID: msg.ID, Error: acp.NewRPCError(-32602, "grok-build sentinel must never be sent")})
				continue
			}
			send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, ID: msg.ID, Result: json.RawMessage(`{}`)})

		case InterjectMethod:
			res := map[string]any{"result": map[string]any{"status": "queued"}}
			raw, _ := json.Marshal(res)
			send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, ID: msg.ID, Result: raw})

		case acp.MethodSessionCancel:
			var notif acp.CancelNotification
			_ = json.Unmarshal(msg.Params, &notif)
			select {
			case cancelCh <- notif.Meta:
			default:
			}

		case acp.MethodSessionPrompt:
			var req acp.PromptRequest
			_ = json.Unmarshal(msg.Params, &req)
			promptText := ""
			if len(req.Prompt) > 0 {
				promptText = req.Prompt[0].Text
			}

			go func(id json.RawMessage, sessionID, text string) {
				switch text {
				case "rate_limit":
					send(acp.RPCMessage{
						JSONRPC: acp.JSONRPCVersion,
						ID:      id,
						Error:   acp.NewRPCError(RateLimitedErrorCode, "Rate limit exceeded"),
					})
				case "ask_and_plan":
					askResp := callClient("ask-1", "x.ai/ask_user_question", map[string]any{
						"sessionId":  sessionID,
						"toolCallId": "tc-ask-1",
						"mode":       "default",
						"questions": []map[string]any{{
							"id":       "q1",
							"question": "Pick database",
							"options": []map[string]any{
								{"label": "Postgres", "description": "Relational DB"},
								{"label": "SQLite", "description": "Embedded DB"},
							},
						}},
					})
					planResp := callClient("plan-1", "x.ai/exit_plan_mode", map[string]any{
						"sessionId":   sessionID,
						"toolCallId":  "tc-plan-1",
						"planContent": "# Rollout Plan\n1. Migrate\n2. Verify",
					})
					upd, _ := json.Marshal(map[string]any{
						"sessionId": sessionID,
						"update": map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content": map[string]any{
								"type": "text",
								"text": fmt.Sprintf("ask=%s plan=%s", string(askResp.Result), string(planResp.Result)),
							},
						},
					})
					send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, Method: acp.MethodSessionUpdate, Params: upd})
					res, _ := json.Marshal(acp.PromptResponse{StopReason: acp.StopReasonEndTurn})
					send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, ID: id, Result: res})

				case "wait_cancel":
					meta := <-cancelCh
					appendLogLine(stateDir, "cancel_meta.jsonl", meta)
					res, _ := json.Marshal(acp.PromptResponse{StopReason: acp.StopReasonCancelled})
					send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, ID: id, Result: res})

				case "write_plan":
					update, _ := json.Marshal(map[string]any{
						"sessionId": sessionID,
						"update": map[string]any{
							"sessionUpdate": "tool_call",
							"toolCallId":    "write-plan",
							"kind":          "edit",
							"status":        "completed",
							"rawInput": map[string]string{
								"file_path": "~/.grok/sessions/" + sessionID + "/plan.md",
								"content":   "Plan for " + sessionID,
							},
						},
					})
					send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, Method: acp.MethodSessionUpdate, Params: update})
					res, _ := json.Marshal(acp.PromptResponse{StopReason: acp.StopReasonEndTurn})
					send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, ID: id, Result: res})

				case "exit_plan":
					_ = callClient("plan-fallback", "x.ai/exit_plan_mode", map[string]string{
						"sessionId":  sessionID,
						"toolCallId": "plan-fallback",
					})
					res, _ := json.Marshal(acp.PromptResponse{StopReason: acp.StopReasonEndTurn})
					send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, ID: id, Result: res})

				default:
					upd, _ := json.Marshal(map[string]any{
						"sessionId": sessionID,
						"update": map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content":       map[string]any{"type": "text", "text": "echo:" + text},
						},
					})
					send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, Method: acp.MethodSessionUpdate, Params: upd})
					res, _ := json.Marshal(acp.PromptResponse{StopReason: acp.StopReasonEndTurn})
					send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, ID: id, Result: res})
				}
			}(msg.ID, req.SessionID, promptText)
		}
	}
}

func TestGrokSpawnArgsAndCapabilities(t *testing.T) {
	t.Parallel()

	if got := SpawnArgs(""); !slices.Equal(got, []string{"agent", "stdio"}) {
		t.Fatalf("SpawnArgs(\"\") = %v", got)
	}
	if got := SpawnArgs(domain.RuntimeModeAuto); !slices.Equal(got, []string{"--permission-mode", "auto", "agent", "stdio"}) {
		t.Fatalf("SpawnArgs(auto) = %v", got)
	}
	if got := SpawnArgs(domain.RuntimeModeFullAccess); !slices.Equal(got, []string{"agent", "--always-approve", "stdio"}) {
		t.Fatalf("SpawnArgs(full-access) = %v", got)
	}
	if got := SpawnArgs(domain.RuntimeModeApprovalRequired); !slices.Equal(got, []string{"--permission-mode", "default", "agent", "stdio"}) {
		t.Fatalf("SpawnArgs(approval-required) = %v", got)
	}

	if mode := LaunchRuntimeMode(provider.RuntimePolicy{
		RuntimeMode:    domain.RuntimeModeFullAccess,
		ApprovalPolicy: domain.ApprovalPolicyOnRequest,
	}); mode != domain.RuntimeModeApprovalRequired {
		t.Fatalf("explicit approval policy must force approval-required, got %q", mode)
	}

	caps := Capabilities()
	if !caps.SupportsRuntimeMode(domain.RuntimeModeApprovalRequired) ||
		!caps.SupportsRuntimeMode(domain.RuntimeModeAuto) ||
		!caps.SupportsRuntimeMode(domain.RuntimeModeFullAccess) {
		t.Fatalf("missing expected runtime modes: %v", caps.RuntimePolicy.SupportedRuntimeModes)
	}
	if caps.SupportsRuntimeMode(domain.RuntimeModeAutoAcceptEdits) {
		t.Fatalf("grok must NOT support auto-accept-edits")
	}
	if !caps.Turns.SupportsActiveSteering || caps.Turns.SupportsSteeringByInterruptRestart {
		t.Fatalf("unexpected steering capabilities: %+v", caps.Turns)
	}
}

func TestGrokPermissionPolicyAndOptions(t *testing.T) {
	t.Parallel()

	kindEdit := "edit"
	req := acp.RequestPermissionRequest{
		SessionID: "s1",
		ToolCall:  acp.ToolCallUpdate{ToolCallID: "tc1", Kind: &kindEdit},
		Options: []acp.PermissionOption{
			{OptionID: "allow-once", Name: "Allow once", Kind: acp.PermissionAllowOnce},
			{OptionID: AllowEditsSessionOptionID, Name: "Allow edits", Kind: acp.PermissionAllowAlways},
			{OptionID: "allow-project", Name: "Persist project", Kind: acp.PermissionAllowAlways},
			{OptionID: "reject-once", Name: "Reject", Kind: acp.PermissionRejectOnce},
		},
	}

	disp := PermissionDisposition(acp.PolicyContext{
		RuntimeMode: domain.RuntimeModeAuto,
		Cwd:         t.TempDir(),
	}, req)
	if disp != acp.DispositionAsk {
		t.Fatalf("auto mode must ask on refusals, got %q", disp)
	}

	filtered := AnswerablePermissionOptions(req)
	for _, opt := range filtered {
		if opt.OptionID == "allow-project" {
			t.Fatalf("persistent allow_always option must be stripped")
		}
	}
	if len(filtered) != 3 {
		t.Fatalf("expected 3 answerable options, got %d: %+v", len(filtered), filtered)
	}
}

func TestGrokProbeAuthAndVersionCompatibility(t *testing.T) {
	stateDir := t.TempDir()
	binPath := writeFakeGrokScript(t, stateDir, map[string]string{
		"FAKE_GROK_VERSION":     "1.0.52",
		"FAKE_GROK_MODELS_MODE": "refresh_then_ok",
	})

	adapter := NewAdapter(Config{
		BinaryPath: binPath,
		Env:        map[string]string{EnvAPIKey: ""},
	})
	res := adapter.Probe(context.Background())
	if !res.Installed || !res.Available {
		t.Fatalf("expected ready probe, got %+v", res)
	}
	if res.Version != "1.0.52" || res.Compatibility == nil || res.Compatibility.Status != provider.CompatibilitySupported {
		t.Fatalf("unexpected version/compat: version=%q compat=%+v", res.Version, res.Compatibility)
	}
	if len(res.Models) != 2 || res.Models[0].ID != "grok-4.6-fast" || !res.Models[0].SupportsReasoning {
		t.Fatalf("expected initialize metadata models with reasoning options, got %+v", res.Models)
	}
	// Verify reasoning efforts are sorted low -> medium -> high.
	if choices := res.Models[0].Options[0].Choices; len(choices) != 3 || choices[0].ID != "low" || choices[1].ID != "medium" || choices[2].ID != "high" {
		t.Fatalf("unexpected reasoning effort order: %+v", choices)
	}

	// Verify probe env vars and that authenticate/session/new were NEVER called during probe.
	invRaw, err := os.ReadFile(filepath.Join(stateDir, "invocations.jsonl"))
	if err != nil {
		t.Fatalf("read invocations: %v", err)
	}
	invText := string(invRaw)
	if !strings.Contains(invText, `"disableAutoupdater":"1"`) || !strings.Contains(invText, `"referrer":"t3code"`) {
		t.Fatalf("probe env missing required vars: %s", invText)
	}
	rpcRaw, err := os.ReadFile(filepath.Join(stateDir, "rpc.jsonl"))
	if err != nil {
		t.Fatalf("read rpc log: %v", err)
	}
	if strings.Contains(string(rpcRaw), acp.MethodAuthenticate) || strings.Contains(string(rpcRaw), acp.MethodSessionNew) {
		t.Fatalf("probe must never call authenticate or session/new: %s", string(rpcRaw))
	}

	// Broken version (<1.0.13) must fail probe and handshake.
	brokenDir := t.TempDir()
	brokenBin := writeFakeGrokScript(t, brokenDir, map[string]string{
		"FAKE_GROK_VERSION": "1.0.12",
	})
	brokenAdapter := NewAdapter(Config{BinaryPath: brokenBin, Env: map[string]string{EnvAPIKey: "xai-key"}})
	brokenProbe := brokenAdapter.Probe(context.Background())
	if brokenProbe.Available || brokenProbe.Compatibility == nil || brokenProbe.Compatibility.Status != provider.CompatibilityBroken {
		t.Fatalf("expected broken compatibility for 1.0.12, got %+v", brokenProbe)
	}
	_, openErr := brokenAdapter.OpenSession(context.Background(), provider.OpenSessionInput{
		RuntimePolicy: provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()},
	})
	if openErr == nil || !errors.Is(openErr, provider.ErrUnsupported) {
		t.Fatalf("expected broken runtime handshake error, got %v", openErr)
	}
}

func TestGrokPlanFallbackStaysInItsSession(t *testing.T) {
	stateDir := t.TempDir()
	bin := writeFakeGrokScript(t, stateDir, map[string]string{"FAKE_GROK_SESSION_FROM_CWD": "1"})
	adapter := NewAdapter(Config{BinaryPath: bin})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	type conversation struct {
		session provider.SessionHandle
		thread  domain.ProviderThread
		policy  provider.RuntimePolicy
	}
	open := func(name string) conversation {
		t.Helper()
		cwd := filepath.Join(stateDir, name)
		if err := os.Mkdir(cwd, 0o700); err != nil {
			t.Fatal(err)
		}
		threadID := domain.NewThreadID()
		policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: cwd}
		session, err := adapter.OpenSession(ctx, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = session.Close(context.Background()) })
		thread, err := session.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy})
		if err != nil {
			t.Fatal(err)
		}
		return conversation{session: session, thread: thread, policy: policy}
	}
	run := func(c conversation, text string) string {
		t.Helper()
		err := c.session.StartTurn(ctx, provider.StartTurnInput{
			ThreadID: *c.thread.AppThreadID, RunID: domain.NewRunID(), AttemptID: domain.NewRunAttemptID(),
			RootNodeID: domain.NewNodeID(), ProviderThread: c.thread, RuntimePolicy: c.policy,
			Message: provider.TurnMessage{MessageID: domain.NewMessageID(), Text: text},
		})
		if err != nil {
			t.Fatal(err)
		}
		var plan string
		for {
			select {
			case event, ok := <-c.session.Events():
				if !ok {
					t.Fatal("session exited before the turn finished")
				}
				if event.Plan != nil {
					plan = event.Plan.Markdown
				}
				if event.Type == provider.EventTurnTerminal {
					if event.TerminalStatus != domain.RunStatusCompleted {
						t.Fatalf("turn %q ended with %s: %s", text, event.TerminalStatus, event.Reason)
					}
					return plan
				}
			case <-ctx.Done():
				t.Fatalf("waiting for turn %q: %v", text, ctx.Err())
			}
		}
	}

	first, second := open("first"), open("second")
	run(first, "write_plan")
	run(second, "write_plan")
	if plan := run(first, "exit_plan"); plan != "Plan for first" {
		t.Fatalf("first session received %q", plan)
	}
	if plan := run(second, "exit_plan"); plan != "Plan for second" {
		t.Fatalf("second session received %q", plan)
	}
}

func TestGrokLiveSessionMetaAuthSentinelSteerExtensionsAndRateLimit(t *testing.T) {
	stateDir := t.TempDir()
	binPath := writeFakeGrokScript(t, stateDir, map[string]string{
		"FAKE_GROK_VERSION": "1.0.52",
	})

	adapter := NewAdapterFromConfig("grok-test", config.ProviderInstanceConfig{
		Driver:     domain.DriverGrok,
		BinaryPath: binPath,
		APIKey:     "xai-secret-test",
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cwd := t.TempDir()
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID: domain.NewThreadID(),
		RuntimePolicy: provider.RuntimePolicy{
			RuntimeMode: domain.RuntimeModeAuto,
			Cwd:         cwd,
		},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer func() { _ = sess.Close(context.Background()) }()

	// EnsureThread with sentinel "grok-build" must NOT send session/set_model with "grok-build".
	pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID:       domain.NewThreadID(),
		ModelSelection: domain.ModelSelection{InstanceID: "grok-test", Model: DefaultModelSlug},
		RuntimePolicy:  provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeAuto, Cwd: cwd},
	})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}

	// Test custom requests x.ai/ask_user_question and x.ai/exit_plan_mode during a turn.
	if err := sess.StartTurn(ctx, provider.StartTurnInput{
		ThreadID:       domain.NewThreadID(),
		RunID:          domain.NewRunID(),
		AttemptID:      domain.NewRunAttemptID(),
		RootNodeID:     domain.NewNodeID(),
		ProviderThread: pt,
		Message:        provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "ask_and_plan"},
		ModelSelection: domain.ModelSelection{InstanceID: "grok-test", Model: DefaultModelSlug},
		RuntimePolicy:  provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeAuto, Cwd: cwd},
	}); err != nil {
		t.Fatalf("StartTurn ask_and_plan: %v", err)
	}

	var sawPlan bool
	var finalText string
	for ev := range sess.Events() {
		if ev.Type == provider.EventRuntimeRequestUpdate && ev.RuntimeRequest != nil && ev.RuntimeRequest.Status == domain.RuntimeRequestPending {
			if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{
				RequestID: ev.RuntimeRequest.ID,
				Answers:   domain.UserInputAnswers{"q1": "Postgres"},
			}); err != nil {
				t.Fatalf("RespondToRuntimeRequest: %v", err)
			}
		}
		if ev.Type == provider.EventPlanUpdated && ev.Plan != nil && strings.Contains(ev.Plan.Markdown, "Rollout Plan") {
			sawPlan = true
		}
		if ev.Type == provider.EventMessageUpdated && ev.Message != nil {
			finalText = ev.Message.Text
		}
		if ev.Type == provider.EventTurnTerminal {
			if ev.TerminalStatus != domain.RunStatusCompleted {
				t.Fatalf("expected completed turn, got %s (%s)", ev.TerminalStatus, ev.Reason)
			}
			break
		}
	}
	if !sawPlan {
		t.Fatalf("expected proposed plan event from x.ai/exit_plan_mode")
	}
	if !strings.Contains(finalText, `"Postgres"`) || !strings.Contains(finalText, `"outcome":"abandoned"`) {
		t.Fatalf("unexpected ask/plan response text: %s", finalText)
	}

	// Test active steering via _x.ai/interject and cancelMeta {"cancelTrigger":"ctrl_c"}.
	if err := sess.StartTurn(ctx, provider.StartTurnInput{
		ThreadID:       domain.NewThreadID(),
		RunID:          domain.NewRunID(),
		AttemptID:      domain.NewRunAttemptID(),
		RootNodeID:     domain.NewNodeID(),
		ProviderThread: pt,
		Message:        provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "wait_cancel"},
		ModelSelection: domain.ModelSelection{InstanceID: "grok-test", Model: DefaultModelSlug},
		RuntimePolicy:  provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeAuto, Cwd: cwd},
	}); err != nil {
		t.Fatalf("StartTurn wait_cancel: %v", err)
	}

	if err := sess.SteerTurn(ctx, provider.SteerTurnInput{
		ProviderThread: pt,
		Message:        provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "focus on tests"},
	}); err != nil {
		t.Fatalf("SteerTurn: %v", err)
	}

	if err := sess.InterruptTurn(ctx, provider.InterruptTurnInput{ProviderThread: pt}); err != nil {
		t.Fatalf("InterruptTurn: %v", err)
	}
	for ev := range sess.Events() {
		if ev.Type == provider.EventTurnTerminal {
			if ev.TerminalStatus != domain.RunStatusCancelled {
				t.Fatalf("expected cancelled turn, got %s", ev.TerminalStatus)
			}
			break
		}
	}

	// Test rate limit error code -32003 classification.
	if err := sess.StartTurn(ctx, provider.StartTurnInput{
		ThreadID:       domain.NewThreadID(),
		RunID:          domain.NewRunID(),
		AttemptID:      domain.NewRunAttemptID(),
		RootNodeID:     domain.NewNodeID(),
		ProviderThread: pt,
		Message:        provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "rate_limit"},
		ModelSelection: domain.ModelSelection{InstanceID: "grok-test", Model: DefaultModelSlug},
		RuntimePolicy:  provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeAuto, Cwd: cwd},
	}); err != nil {
		t.Fatalf("StartTurn rate_limit: %v", err)
	}
	for ev := range sess.Events() {
		if ev.Type == provider.EventTurnTerminal {
			if ev.Failure == nil || ev.Failure.Class != domain.FailureClassUsageLimit || ev.Failure.Code != "-32003" {
				t.Fatalf("expected usage_limit failure -32003, got %+v", ev.Failure)
			}
			break
		}
	}

	// Verify spawn args, env, initialize._meta, authenticate method, interject, and cancel._meta on disk logs.
	invRaw, _ := os.ReadFile(filepath.Join(stateDir, "invocations.jsonl"))
	if !strings.Contains(string(invRaw), `"--permission-mode","auto","agent","stdio"`) {
		t.Fatalf("expected auto spawn args, got: %s", string(invRaw))
	}
	if !strings.Contains(string(invRaw), `"referrer":"t3code"`) {
		t.Fatalf("expected GROK_OAUTH2_REFERRER=t3code, got: %s", string(invRaw))
	}
	rpcRaw, _ := os.ReadFile(filepath.Join(stateDir, "rpc.jsonl"))
	rpcText := string(rpcRaw)
	if !strings.Contains(rpcText, `"clientType":"extension"`) {
		t.Fatalf("expected initialize _meta clientType=extension, got: %s", rpcText)
	}
	if !strings.Contains(rpcText, `"methodId":"xai.api_key"`) {
		t.Fatalf("expected authenticate xai.api_key, got: %s", rpcText)
	}
	if !strings.Contains(rpcText, `"method":"_x.ai/interject"`) {
		t.Fatalf("expected _x.ai/interject call, got: %s", rpcText)
	}
	if strings.Contains(rpcText, `"modelId":"grok-build"`) {
		t.Fatalf("grok-build sentinel must never be sent to ACP: %s", rpcText)
	}
	cancelRaw, _ := os.ReadFile(filepath.Join(stateDir, "cancel_meta.jsonl"))
	if !strings.Contains(string(cancelRaw), `"cancelTrigger":"ctrl_c"`) {
		t.Fatalf("expected cancelTrigger=ctrl_c, got: %s", string(cancelRaw))
	}
}
