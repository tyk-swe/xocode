package kiro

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

func TestKiroFakeCLIHelper(t *testing.T) {
	if os.Getenv("XOCODE_KIRO_FAKE_CLI") != "1" {
		return
	}
	args := extractKiroHelperArgs(os.Args)
	runFakeKiroCLI(args)
	os.Exit(0)
}

func extractKiroHelperArgs(argv []string) []string {
	for i, arg := range argv {
		if arg == "--" {
			return argv[i+1:]
		}
	}
	return nil
}

func writeFakeKiroScript(t *testing.T, stateDir string, envOverrides map[string]string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	scriptPath := filepath.Join(t.TempDir(), "kiro-cli")
	var envLines strings.Builder
	envLines.WriteString("export XOCODE_KIRO_FAKE_CLI=1\n")
	envLines.WriteString(fmt.Sprintf("export XOCODE_KIRO_STATE_DIR=%q\n", stateDir))
	for k, v := range envOverrides {
		envLines.WriteString(fmt.Sprintf("export %s=%q\n", k, v))
	}
	script := fmt.Sprintf("#!/bin/sh\n%sexec %q -test.run=^TestKiroFakeCLIHelper$ -- \"$@\"\n", envLines.String(), exe)
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake kiro script: %v", err)
	}
	return scriptPath
}

func appendKiroLog(stateDir, name string, payload any) {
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

func runFakeKiroCLI(args []string) {
	stateDir := os.Getenv("XOCODE_KIRO_STATE_DIR")
	version := os.Getenv("FAKE_KIRO_VERSION")
	if version == "" {
		version = "2.32.0"
	}

	appendKiroLog(stateDir, "invocations.jsonl", map[string]any{
		"args":        args,
		"miseOffline": os.Getenv("MISE_OFFLINE"),
	})

	if len(args) == 1 && args[0] == "--version" {
		fmt.Printf("kiro-cli %s\n", version)
		return
	}

	if len(args) == 3 && args[0] == "whoami" && args[1] == "--format" && args[2] == "json" {
		switch os.Getenv("FAKE_KIRO_AUTH") {
		case "unauthenticated":
			fmt.Println(`{"account":null}`)
			os.Exit(1)
		case "identity_center":
			fmt.Println(`{"accountType":"IamIdentityCenter","email":"dev@example.com","region":"us-east-1"}`)
			fmt.Println("")
			fmt.Println("Profile:")
			fmt.Println("KiroProfile-us-east-1")
			return
		default:
			fmt.Println(`{"accountType":"BuilderId","email":"dev@example.com"}`)
			return
		}
	}

	if len(args) == 4 && args[0] == "chat" && args[1] == "--list-models" && args[2] == "--format" && args[3] == "json" {
		fmt.Println(`{"default_model":"auto","models":[{"model_id":"auto","model_name":"Auto"},{"model_id":"claude-opus-5.5","model_name":"Claude Opus 5.5"}]}`)
		return
	}

	if len(args) >= 1 && args[0] == "acp" {
		runFakeKiroACP(stateDir, version)
	}
}

func runFakeKiroACP(stateDir, version string) {
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	var outMu sync.Mutex
	send := func(msg acp.RPCMessage) {
		b, _ := json.Marshal(msg)
		outMu.Lock()
		_, _ = os.Stdout.Write(append(b, '\n'))
		outMu.Unlock()
	}

	currentAutopilot := "on"
	currentMode := "default-agent"
	currentModel := "auto"
	currentEffort := "medium"

	buildConfigOptions := func(includeModelAndEffort bool) []map[string]any {
		opts := []map[string]any{
			{
				"id":           AutopilotConfigID,
				"name":         "Autopilot",
				"type":         "select",
				"currentValue": currentAutopilot,
				"options": []map[string]any{
					{"value": "on", "name": "On"},
					{"value": "off", "name": "Off"},
				},
			},
			{
				"id":           AgentConfigID,
				"name":         "Agent",
				"category":     "mode",
				"type":         "select",
				"currentValue": currentMode,
				"options": []map[string]any{
					{"value": "default-agent", "name": "Default"},
					{"value": "reviewer", "name": "Reviewer"},
				},
			},
		}
		if includeModelAndEffort {
			opts = append(opts,
				map[string]any{
					"id":           ModelConfigID,
					"name":         "Model",
					"category":     "model",
					"type":         "select",
					"currentValue": currentModel,
					"options": []map[string]any{
						{"value": "auto", "name": "Auto"},
						{"value": "claude-opus-5.5", "name": "Claude Opus 5.5"},
					},
				},
				map[string]any{
					"id":           EffortConfigID,
					"name":         "Reasoning",
					"category":     "thought_level",
					"type":         "select",
					"currentValue": currentEffort,
					"options": []map[string]any{
						{"value": "low", "name": "Low"},
						{"value": "medium", "name": "Medium"},
						{"value": "high", "name": "High"},
					},
				},
			)
		}
		return opts
	}

	cancelCh := make(chan time.Time, 2)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var msg acp.RPCMessage
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}

		appendKiroLog(stateDir, "rpc.jsonl", map[string]any{
			"method": msg.Method,
			"params": json.RawMessage(msg.Params),
		})

		switch msg.Method {
		case acp.MethodInitialize:
			res := map[string]any{
				"protocolVersion": 1,
				"agentInfo":       map[string]any{"name": "kiro", "version": version},
				"agentCapabilities": map[string]any{
					"loadSession": true,
					"sessionCapabilities": map[string]any{
						"fork": map[string]any{
							"_meta": map[string]any{
								"kiro": map[string]any{"messageId": true},
							},
						},
					},
					"_meta": map[string]any{
						"kiro": map[string]any{
							"extensionMethods": []string{CompactMethod},
						},
					},
				},
			}
			raw, _ := json.Marshal(res)
			send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, ID: msg.ID, Result: raw})

		case ConfigTemplateMethod:
			res := map[string]any{
				"configOptions": buildConfigOptions(false),
			}
			raw, _ := json.Marshal(res)
			send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, ID: msg.ID, Result: raw})

		case acp.MethodSessionNew:
			res := map[string]any{
				"sessionId":     "kiro-sess-1",
				"configOptions": buildConfigOptions(false),
			}
			raw, _ := json.Marshal(res)
			send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, ID: msg.ID, Result: raw})

		case acp.MethodSessionFork:
			res := map[string]any{
				"sessionId":     "kiro-sess-forked",
				"configOptions": buildConfigOptions(true),
			}
			raw, _ := json.Marshal(res)
			send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, ID: msg.ID, Result: raw})

		case acp.MethodSessionSetConfigOption:
			var req acp.SetSessionConfigOptionRequest
			_ = json.Unmarshal(msg.Params, &req)
			val, _ := req.Value.(string)
			switch req.ConfigID {
			case AutopilotConfigID:
				currentAutopilot = val
			case AgentConfigID:
				currentMode = val
			case ModelConfigID:
				currentModel = val
				go func(sid string) {
					time.Sleep(15 * time.Millisecond)
					upd, _ := json.Marshal(map[string]any{
						"sessionId": sid,
						"update": map[string]any{
							"sessionUpdate": "config_option_update",
							"configOptions": buildConfigOptions(true),
						},
					})
					send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, Method: acp.MethodSessionUpdate, Params: upd})
				}(req.SessionID)
			case EffortConfigID:
				currentEffort = val
			}
			res := map[string]any{"configOptions": buildConfigOptions(req.ConfigID == EffortConfigID)}
			raw, _ := json.Marshal(res)
			send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, ID: msg.ID, Result: raw})

		case CompactMethod:
			raw, _ := json.Marshal(map[string]any{"success": true})
			send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, ID: msg.ID, Result: raw})

		case SteerMethod:
			raw, _ := json.Marshal(map[string]any{"queued": true, "messageId": "steer-42"})
			send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, ID: msg.ID, Result: raw})

		case acp.MethodSessionCancel:
			select {
			case cancelCh <- time.Now():
			default:
			}

		case acp.MethodSessionPrompt:
			var req acp.PromptRequest
			_ = json.Unmarshal(msg.Params, &req)
			text := ""
			if len(req.Prompt) > 0 {
				text = req.Prompt[0].Text
			}

			go func(id json.RawMessage, sessionID, promptText string) {
				switch promptText {
				case "hold_cancel":
					// Delay turn_start so InterruptTurn must hold until turn_start arrives.
					time.Sleep(120 * time.Millisecond)
					turnStartTime := time.Now()
					startUpd, _ := json.Marshal(map[string]any{
						"sessionId": sessionID,
						"update": map[string]any{
							"sessionUpdate": "session_info_update",
							"_meta": map[string]any{
								"kiro": map[string]any{"kind": "turn_start"},
							},
						},
					})
					send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, Method: acp.MethodSessionUpdate, Params: startUpd})
					cancelTime := <-cancelCh
					appendKiroLog(stateDir, "cancel_timing.jsonl", map[string]any{
						"afterTurnStart": !cancelTime.Before(turnStartTime),
					})
					res, _ := json.Marshal(acp.PromptResponse{StopReason: acp.StopReasonCancelled})
					send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, ID: id, Result: res})

				case "steer_and_filter":
					// Emit user_message_id_assigned, cloud-config tool call (should be dropped), steering_injected, and split [STEERING steer-...] note.
					msgIDUpd, _ := json.Marshal(map[string]any{
						"sessionId": sessionID,
						"update": map[string]any{
							"sessionUpdate": "session_info_update",
							"_meta": map[string]any{
								"kiro": map[string]any{"kind": "user_message_id_assigned", "userMessageId": "umsg-77"},
							},
						},
					})
					send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, Method: acp.MethodSessionUpdate, Params: msgIDUpd})

					cloudUpd, _ := json.Marshal(map[string]any{
						"sessionId": sessionID,
						"update": map[string]any{
							"sessionUpdate": "tool_call",
							"toolCallId":    "cloud-1",
							"title":         "Fetch Cloud Config",
							"status":        "completed",
							"_meta": map[string]any{
								"kiro": map[string]any{"toolId": CloudConfigToolID},
							},
						},
					})
					send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, Method: acp.MethodSessionUpdate, Params: cloudUpd})

					// Wait briefly for steer RPC to arrive.
					time.Sleep(60 * time.Millisecond)

					injUpd, _ := json.Marshal(map[string]any{
						"sessionId": sessionID,
						"update": map[string]any{
							"sessionUpdate": "session_info_update",
							"_meta": map[string]any{
								"kiro": map[string]any{"kind": "steering_injected", "messageId": "steer-42"},
							},
						},
					})
					send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, Method: acp.MethodSessionUpdate, Params: injUpd})

					for _, chunk := range []string{"Visible answer [STEE", "RING steer-42: internal note]"} {
						cUpd, _ := json.Marshal(map[string]any{
							"sessionId": sessionID,
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]any{"type": "text", "text": chunk},
							},
						})
						send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, Method: acp.MethodSessionUpdate, Params: cUpd})
					}

					res, _ := json.Marshal(acp.PromptResponse{StopReason: acp.StopReasonEndTurn})
					send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, ID: id, Result: res})

				default:
					upd, _ := json.Marshal(map[string]any{
						"sessionId": sessionID,
						"update": map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content": map[string]any{
								"type": "text",
								"text": fmt.Sprintf("autopilot=%s mode=%s model=%s effort=%s", currentAutopilot, currentMode, currentModel, currentEffort),
							},
						},
					})
					send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, Method: acp.MethodSessionUpdate, Params: upd})
					res, _ := json.Marshal(acp.PromptResponse{StopReason: acp.StopReasonEndTurn})
					send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, ID: id, Result: res})
				}
			}(msg.ID, req.SessionID, text)
		}
	}
}

func TestKiroNeverAutoApprovesWithoutAllowOnce(t *testing.T) {
	t.Parallel()

	kindEdit := "edit"
	allowAlwaysOnly := acp.RequestPermissionRequest{
		SessionID: "s1",
		ToolCall:  acp.ToolCallUpdate{ToolCallID: "t1", Kind: &kindEdit},
		Options: []acp.PermissionOption{
			{OptionID: "always", Name: "Always allow", Kind: acp.PermissionAllowAlways},
			{OptionID: "deny", Name: "Deny", Kind: acp.PermissionRejectOnce},
		},
	}

	fullAccessPolicy := acp.PolicyContext{
		RuntimeMode: domain.RuntimeModeFullAccess,
		Cwd:         t.TempDir(),
	}
	if disp := PermissionDisposition(fullAccessPolicy, allowAlwaysOnly); disp != acp.DispositionAsk {
		t.Fatalf("kiro must NEVER auto-approve when allow_once is absent, got %q", disp)
	}

	withAllowOnce := allowAlwaysOnly
	withAllowOnce.Options = append([]acp.PermissionOption{
		{OptionID: "once", Name: "Allow once", Kind: acp.PermissionAllowOnce},
	}, allowAlwaysOnly.Options...)
	if disp := PermissionDisposition(fullAccessPolicy, withAllowOnce); disp != acp.DispositionAllow {
		t.Fatalf("expected allow when allow_once is present, got %q", disp)
	}

	// When allow_once is present, allow_always must be filtered out of AnswerablePermissionOptions.
	ans := AnswerablePermissionOptions(withAllowOnce)
	for _, opt := range ans {
		if opt.Kind == acp.PermissionAllowAlways {
			t.Fatalf("allow_always must not be offered when allow_once is present")
		}
	}

	// Autopilot value checks.
	if got := AutopilotValue(provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess}); got != "on" {
		t.Fatalf("expected autopilot=on for unrestricted full-access, got %q", got)
	}
	if got := AutopilotValue(provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, ApprovalPolicy: domain.ApprovalPolicyOnRequest}); got != "off" {
		t.Fatalf("expected autopilot=off with explicit approval policy, got %q", got)
	}
	if got := AutopilotValue(provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired}); got != "off" {
		t.Fatalf("expected autopilot=off for approval-required, got %q", got)
	}
}

func TestKiroProbeWhoamiFirstLineAndUnauthenticatedGuard(t *testing.T) {
	// Case 1: unauthenticated -> MUST NOT run `--list-models` or `_kiro/config/template`!
	unauthDir := t.TempDir()
	unauthBin := writeFakeKiroScript(t, unauthDir, map[string]string{
		"FAKE_KIRO_VERSION": "2.32.0",
		"FAKE_KIRO_AUTH":    "unauthenticated",
	})
	unauthAdapter := NewAdapter(Config{BinaryPath: unauthBin, Env: map[string]string{EnvAPIKey: ""}})
	unauthProbe := unauthAdapter.Probe(context.Background())
	if !unauthProbe.Installed || unauthProbe.Available {
		t.Fatalf("expected installed+unavailable probe when signed out, got %+v", unauthProbe)
	}
	invRaw, err := os.ReadFile(filepath.Join(unauthDir, "invocations.jsonl"))
	if err != nil {
		t.Fatalf("read invocations: %v", err)
	}
	if strings.Contains(string(invRaw), "--list-models") || strings.Contains(string(invRaw), `"acp"`) {
		t.Fatalf("unauthenticated probe MUST NOT run --list-models or acp: %s", string(invRaw))
	}

	// Case 2: IAM Identity Center multi-line whoami -> parses first line only, lists models & agents via _kiro/config/template (NO session/new).
	authDir := t.TempDir()
	authBin := writeFakeKiroScript(t, authDir, map[string]string{
		"FAKE_KIRO_VERSION": "2.32.0",
		"FAKE_KIRO_AUTH":    "identity_center",
	})
	authAdapter := NewAdapter(Config{BinaryPath: authBin, Env: map[string]string{EnvAPIKey: ""}})
	authProbe := authAdapter.Probe(context.Background())
	if !authProbe.Installed || !authProbe.Available {
		t.Fatalf("expected available probe for Identity Center login, got %+v", authProbe)
	}
	if authProbe.Version != "2.32.0" || authProbe.Compatibility == nil || authProbe.Compatibility.Status != provider.CompatibilitySupported {
		t.Fatalf("unexpected version/compat: %q %+v", authProbe.Version, authProbe.Compatibility)
	}
	if len(authProbe.Models) < 2 {
		t.Fatalf("expected models from --list-models, got %+v", authProbe.Models)
	}
	// Every model must carry the Agent descriptor from _kiro/config/template.
	foundAgent := false
	for _, opt := range authProbe.Models[0].Options {
		if opt.ID == AgentConfigID && opt.Label == "Agent" && len(opt.Choices) == 2 {
			foundAgent = true
		}
	}
	if !foundAgent {
		t.Fatalf("expected Agent option from _kiro/config/template on models, got %+v", authProbe.Models[0].Options)
	}

	rpcRaw, err := os.ReadFile(filepath.Join(authDir, "rpc.jsonl"))
	if err != nil {
		t.Fatalf("read rpc.jsonl: %v", err)
	}
	if !strings.Contains(string(rpcRaw), ConfigTemplateMethod) || strings.Contains(string(rpcRaw), acp.MethodSessionNew) {
		t.Fatalf("probe must call _kiro/config/template and NEVER session/new: %s", string(rpcRaw))
	}
}

func TestKiroLiveSessionHooksCompactSteerForkAndCancelHold(t *testing.T) {
	stateDir := t.TempDir()
	binPath := writeFakeKiroScript(t, stateDir, map[string]string{
		"FAKE_KIRO_VERSION": "2.32.0",
	})

	adapter := NewAdapterFromConfig("kiro-test", config.ProviderInstanceConfig{
		Driver:     domain.DriverKiro,
		BinaryPath: binPath,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cwd := t.TempDir()
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:      domain.NewThreadID(),
		RuntimePolicy: provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: cwd},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer func() { _ = sess.Close(context.Background()) }()

	pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID: domain.NewThreadID(),
		ModelSelection: domain.ModelSelection{
			InstanceID: "kiro-test",
			Model:      "claude-opus-5.5",
			Options: map[string]any{
				AgentConfigID:     "reviewer",
				"reasoningEffort": "high",
			},
		},
		RuntimePolicy: provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: cwd},
	})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}

	// Verify autopilot=off, mode=reviewer, model=claude-opus-5.5, effortLevel=high.
	if err := sess.StartTurn(ctx, provider.StartTurnInput{
		ThreadID:       domain.NewThreadID(),
		RunID:          domain.NewRunID(),
		AttemptID:      domain.NewRunAttemptID(),
		RootNodeID:     domain.NewNodeID(),
		ProviderThread: pt,
		Message:        provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "inspect"},
		ModelSelection: domain.ModelSelection{
			InstanceID: "kiro-test",
			Model:      "claude-opus-5.5",
			Options:    map[string]any{AgentConfigID: "reviewer", "reasoningEffort": "high"},
		},
		RuntimePolicy: provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: cwd},
	}); err != nil {
		t.Fatalf("StartTurn inspect: %v", err)
	}
	var inspectOut string
	for ev := range sess.Events() {
		if ev.Type == provider.EventMessageUpdated && ev.Message != nil {
			inspectOut = ev.Message.Text
		}
		if ev.Type == provider.EventTurnTerminal {
			break
		}
	}
	if inspectOut != "autopilot=off mode=reviewer model=claude-opus-5.5 effort=high" {
		t.Fatalf("unexpected kiro state: %q", inspectOut)
	}

	// Compact via _kiro/session/compact.
	if err := sess.(provider.ThreadCompactor).CompactThread(ctx, pt); err != nil {
		t.Fatalf("CompactThread: %v", err)
	}

	// Steer via _session/steer, filter cloud-config tool call, strip [STEERING steer-42: ...], and record userMessageId for fork.
	if err := sess.StartTurn(ctx, provider.StartTurnInput{
		ThreadID:       domain.NewThreadID(),
		RunID:          domain.NewRunID(),
		AttemptID:      domain.NewRunAttemptID(),
		RootNodeID:     domain.NewNodeID(),
		ProviderThread: pt,
		Message:        provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "steer_and_filter"},
		ModelSelection: domain.ModelSelection{InstanceID: "kiro-test", Model: "claude-opus-5.5"},
		RuntimePolicy:  provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: cwd},
	}); err != nil {
		t.Fatalf("StartTurn steer_and_filter: %v", err)
	}

	// Attachments on steer must be declined.
	attachErr := sess.SteerTurn(ctx, provider.SteerTurnInput{
		ProviderThread: pt,
		Message: provider.TurnMessage{
			MessageID:   domain.NewMessageID(),
			Text:        "with image",
			Attachments: []domain.ChatAttachment{{Path: "img.png", MimeType: "image/png"}},
		},
	})
	if !errors.Is(attachErr, provider.ErrSteerDeclined) {
		t.Fatalf("expected ErrSteerDeclined for steer with attachments, got %v", attachErr)
	}

	if err := sess.SteerTurn(ctx, provider.SteerTurnInput{
		ProviderThread: pt,
		Message:        provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "adjust scope"},
	}); err != nil {
		t.Fatalf("SteerTurn: %v", err)
	}

	var turnID domain.ProviderTurnID
	var streamedText string
	var sawCloudConfigTool bool
	var sawSteerCompleted bool
	for ev := range sess.Events() {
		if ev.Type == provider.EventTurnStarted && ev.ProviderTurn != nil {
			turnID = ev.ProviderTurn.ID
		}
		if ev.Type == provider.EventTurnItemUpdated && ev.TurnItem != nil && ev.TurnItem.Title == "Fetch Cloud Config" {
			sawCloudConfigTool = true
		}
		if ev.Type == provider.EventSteerUpdated && ev.SteerStatus == "completed" {
			sawSteerCompleted = true
		}
		if ev.Type == provider.EventMessageUpdated && ev.Message != nil {
			streamedText = ev.Message.Text
		}
		if ev.Type == provider.EventTurnTerminal {
			break
		}
	}
	if sawCloudConfigTool {
		t.Fatalf("fetch_cloud_config tool call must be filtered out")
	}
	if !sawSteerCompleted {
		t.Fatalf("expected steer completed event after steering_injected")
	}
	if strings.TrimSpace(streamedText) != "Visible answer" || strings.Contains(streamedText, "STEERING") {
		t.Fatalf("expected [STEERING steer-...] note to be stripped, got %q", streamedText)
	}

	// Fork from turn via session/fork with _meta.kiro.messageId="umsg-77".
	forked, err := sess.ForkThread(ctx, provider.ForkThreadInput{
		SourceProviderThread: pt,
		ProviderTurnID:       &turnID,
		TargetThreadID:       domain.NewThreadID(),
	})
	if err != nil {
		t.Fatalf("ForkThread: %v", err)
	}
	if forked.NativeThreadRef == nil || forked.NativeThreadRef.NativeID != "kiro-sess-forked" {
		t.Fatalf("unexpected forked thread: %+v", forked)
	}

	// Cancel-after-start hold: InterruptTurn called immediately must wait for turn_start before sending session/cancel.
	if err := sess.StartTurn(ctx, provider.StartTurnInput{
		ThreadID:       domain.NewThreadID(),
		RunID:          domain.NewRunID(),
		AttemptID:      domain.NewRunAttemptID(),
		RootNodeID:     domain.NewNodeID(),
		ProviderThread: pt,
		Message:        provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "hold_cancel"},
		ModelSelection: domain.ModelSelection{InstanceID: "kiro-test", Model: "claude-opus-5.5"},
		RuntimePolicy:  provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: cwd},
	}); err != nil {
		t.Fatalf("StartTurn hold_cancel: %v", err)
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

	// Verify spawn args, hooks capability _meta, fork _meta, and cancel timing.
	invRaw, _ := os.ReadFile(filepath.Join(stateDir, "invocations.jsonl"))
	expectedArgs, _ := json.Marshal(ACPArgs)
	if !strings.Contains(string(invRaw), string(expectedArgs)) {
		t.Fatalf("expected spawn args %s, got: %s", string(expectedArgs), string(invRaw))
	}
	if !slices.Equal(ACPArgs, []string{"acp", "--agent-engine=v3", "--auth-method=cli"}) {
		t.Fatalf("unexpected ACPArgs: %v", ACPArgs)
	}

	rpcRaw, _ := os.ReadFile(filepath.Join(stateDir, "rpc.jsonl"))
	rpcText := string(rpcRaw)
	if !strings.Contains(rpcText, `"hooks":{"enabled":true,"v2":true}`) {
		t.Fatalf("expected clientCapabilities._meta.kiro.hooks={enabled:true,v2:true}: %s", rpcText)
	}
	if !strings.Contains(rpcText, `"_meta":{"kiro":{"messageId":"umsg-77"}}`) {
		t.Fatalf("expected session/fork _meta.kiro.messageId=umsg-77: %s", rpcText)
	}
	if !strings.Contains(rpcText, CompactMethod) || !strings.Contains(rpcText, SteerMethod) {
		t.Fatalf("expected compact and steer RPCs in log: %s", rpcText)
	}

	timingRaw, _ := os.ReadFile(filepath.Join(stateDir, "cancel_timing.jsonl"))
	if !strings.Contains(string(timingRaw), `"afterTurnStart":true`) {
		t.Fatalf("expected session/cancel to wait until after turn_start: %s", string(timingRaw))
	}
}
