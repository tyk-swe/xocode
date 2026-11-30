package fx

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/acp"
)

func TestFxFakeCLIHelper(t *testing.T) {
	if os.Getenv("XOCODE_FX_FAKE_CLI") != "1" {
		return
	}
	args := extractFxHelperArgs(os.Args)
	runFakeFxCLI(args)
	os.Exit(0)
}

func extractFxHelperArgs(argv []string) []string {
	for i, arg := range argv {
		if arg == "--" {
			return argv[i+1:]
		}
	}
	return nil
}

func writeFakeFxScript(t *testing.T, stateDir string, envOverrides map[string]string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	scriptPath := filepath.Join(t.TempDir(), "fx")
	var envLines strings.Builder
	envLines.WriteString("export XOCODE_FX_FAKE_CLI=1\n")
	envLines.WriteString(fmt.Sprintf("export XOCODE_FX_STATE_DIR=%q\n", stateDir))
	for k, v := range envOverrides {
		envLines.WriteString(fmt.Sprintf("export %s=%q\n", k, v))
	}
	script := fmt.Sprintf("#!/bin/sh\n%sexec %q -test.run=^TestFxFakeCLIHelper$ -- \"$@\"\n", envLines.String(), exe)
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake fx script: %v", err)
	}
	return scriptPath
}

func appendFxLog(stateDir, name string, payload any) {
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

func runFakeFxCLI(args []string) {
	stateDir := os.Getenv("XOCODE_FX_STATE_DIR")
	version := os.Getenv("FAKE_FX_VERSION")
	if version == "" {
		version = "0.0.14"
	}

	appendFxLog(stateDir, "invocations.jsonl", map[string]any{
		"args":        args,
		"fxProvider":  os.Getenv("FX_PROVIDER"),
		"fxModel":     os.Getenv("FX_MODEL"),
		"miseOffline": os.Getenv("MISE_OFFLINE"),
	})

	if len(args) == 1 && args[0] == "--version" {
		fmt.Printf("fx %s\n", version)
		return
	}
	if len(args) == 2 && args[0] == "status" && args[1] == "--json" {
		prov := os.Getenv("FX_PROVIDER")
		if prov == "grok" {
			fmt.Println(`{"auth":"missing","model":"grok-4"}`)
			return
		}
		if os.Getenv("FAKE_FX_WITH_FULL_ACCESS") == "1" {
			fmt.Println(`{"auth":"oauth","model":"claude-sonnet-5","model_source":"Vercel AI Gateway","modes":[{"id":"ask"},{"id":"auto"},{"id":"full-access"}]}`)
			return
		}
		fmt.Println(`{"auth":"oauth","model":"claude-sonnet-5","model_source":"Vercel AI Gateway"}`)
		return
	}
	if len(args) == 2 && args[0] == "models" && args[1] == "--json" {
		switch os.Getenv("FX_PROVIDER") {
		case "codex":
			fmt.Println(`{"ids":["gpt-6.1-sol"]}`)
		case "custom-ep":
			fmt.Println(`{"ids":["custom-model-1"]}`)
		default:
			fmt.Println(`{"ids":["claude-sonnet-5","claude-opus-5"]}`)
		}
		return
	}

	if len(args) == 1 && args[0] == "acp" {
		runFakeFxACP(stateDir, version)
	}
}

func runFakeFxACP(stateDir, version string) {
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	var outMu sync.Mutex
	send := func(msg acp.RPCMessage) {
		b, _ := json.Marshal(msg)
		outMu.Lock()
		_, _ = os.Stdout.Write(append(b, '\n'))
		outMu.Unlock()
	}

	currentProvider := "gateway"
	currentModel := "claude-sonnet-5"
	currentMode := "ask"
	currentEffort := "high"
	autoModeID := "auto"
	if os.Getenv("FAKE_FX_LEGACY_CODE_MODE") == "1" {
		autoModeID = "code"
	}

	buildConfigOptions := func() []map[string]any {
		models := []map[string]any{
			{"value": "claude-sonnet-5", "name": "Claude Sonnet 5"},
			{"value": "claude-opus-5", "name": "Claude Opus 5"},
		}
		if currentProvider == "codex" {
			models = []map[string]any{
				{"value": "gpt-6.1-sol", "name": "GPT 6.1 Sol"},
			}
		}
		return []map[string]any{
			{
				"id":           ProviderConfigID,
				"name":         "Provider",
				"type":         "select",
				"currentValue": currentProvider,
				"options": []map[string]any{
					{"value": "gateway", "name": "Vercel AI Gateway"},
					{"value": "codex", "name": "Codex"},
				},
			},
			{
				"id":           ModelConfigID,
				"name":         "Model",
				"category":     "model",
				"type":         "select",
				"currentValue": currentModel,
				"options":      models,
			},
			{
				"id":           ModeConfigID,
				"name":         "Mode",
				"category":     "mode",
				"type":         "select",
				"currentValue": currentMode,
				"options": []map[string]any{
					{"value": "ask", "name": "Ask"},
					{"value": autoModeID, "name": "Auto"},
				},
			},
			{
				"id":           EffortConfigID,
				"name":         "Effort",
				"category":     "thought_level",
				"type":         "select",
				"currentValue": currentEffort,
				"options": []map[string]any{
					{"value": "low", "name": "Low"},
					{"value": "medium", "name": "Medium"},
					{"value": "high", "name": "High"},
				},
			},
		}
	}

	cancelCh := make(chan struct{}, 2)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var msg acp.RPCMessage
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}

		appendFxLog(stateDir, "rpc.jsonl", map[string]any{
			"method": msg.Method,
			"params": json.RawMessage(msg.Params),
		})

		switch msg.Method {
		case acp.MethodInitialize:
			res := map[string]any{
				"protocolVersion": 1,
				"agentInfo":       map[string]any{"name": "fx", "version": version},
				"agentCapabilities": map[string]any{
					"loadSession": true,
				},
			}
			raw, _ := json.Marshal(res)
			send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, ID: msg.ID, Result: raw})

		case acp.MethodSessionNew:
			res := map[string]any{
				"sessionId":     "fx-sess-1",
				"configOptions": buildConfigOptions(),
			}
			raw, _ := json.Marshal(res)
			send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, ID: msg.ID, Result: raw})

		case acp.MethodSessionSetConfigOption:
			var req acp.SetSessionConfigOptionRequest
			_ = json.Unmarshal(msg.Params, &req)
			val, _ := req.Value.(string)
			switch req.ConfigID {
			case ProviderConfigID:
				currentProvider = val
				if val == "codex" {
					currentModel = "gpt-6.1-sol"
				} else {
					currentModel = "claude-sonnet-5"
				}
			case ModelConfigID:
				if val == "reject-me" {
					send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, ID: msg.ID, Error: acp.NewRPCError(-32602, "model rejected")})
					continue
				}
				currentModel = val
			case ModeConfigID:
				currentMode = val
			case EffortConfigID:
				currentEffort = val
			}
			res := map[string]any{"configOptions": buildConfigOptions()}
			raw, _ := json.Marshal(res)
			send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, ID: msg.ID, Result: raw})

		case acp.MethodSessionCancel:
			select {
			case cancelCh <- struct{}{}:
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
				if promptText == "wait_cancel" {
					upd, _ := json.Marshal(map[string]any{
						"sessionId": sessionID,
						"update": map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content":       map[string]any{"type": "text", "text": "waiting"},
						},
					})
					send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, Method: acp.MethodSessionUpdate, Params: upd})
					<-cancelCh
					res, _ := json.Marshal(acp.PromptResponse{StopReason: acp.StopReasonCancelled})
					send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, ID: id, Result: res})
					return
				}
				upd, _ := json.Marshal(map[string]any{
					"sessionId": sessionID,
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]any{"type": "text", "text": fmt.Sprintf("%s:%s mode=%s effort=%s", currentProvider, currentModel, currentMode, currentEffort)},
					},
				})
				send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, Method: acp.MethodSessionUpdate, Params: upd})
				res, _ := json.Marshal(acp.PromptResponse{StopReason: acp.StopReasonEndTurn})
				send(acp.RPCMessage{JSONRPC: acp.JSONRPCVersion, ID: id, Result: res})
			}(msg.ID, req.SessionID, text)
		}
	}
}

func TestFxProbeUsesCLIOnlyAndNeverSpawnsACP(t *testing.T) {
	stateDir := t.TempDir()
	fxHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(fxHome, "settings.json"), []byte(`{"providers":{"custom-ep":{"url":"https://example.test"}}}`), 0o600); err != nil {
		t.Fatalf("write settings.json: %v", err)
	}
	binPath := writeFakeFxScript(t, stateDir, map[string]string{
		"FAKE_FX_VERSION":          "0.0.14",
		"FAKE_FX_WITH_FULL_ACCESS": "1",
	})

	adapter := NewAdapter(Config{
		BinaryPath: binPath,
		Env:        map[string]string{"FX_HOME": fxHome},
	})
	res := adapter.Probe(context.Background())
	if !res.Installed || !res.Available {
		t.Fatalf("expected available fx probe, got %+v", res)
	}
	if res.Version != "0.0.14" || res.Compatibility == nil || res.Compatibility.Status != provider.CompatibilitySupported {
		t.Fatalf("unexpected version/compat: %q %+v", res.Version, res.Compatibility)
	}
	if !res.Capabilities.SupportsRuntimeMode(domain.RuntimeModeFullAccess) {
		t.Fatalf("expected full-access capability when status advertises full-access")
	}

	// Verify model slugs include <backend>:<model> and skip signed-out grok backend.
	var slugs []string
	for _, m := range res.Models {
		slugs = append(slugs, m.ID)
	}
	joined := strings.Join(slugs, ",")
	if !strings.Contains(joined, "default") ||
		!strings.Contains(joined, "gateway:claude-sonnet-5") ||
		!strings.Contains(joined, "codex:gpt-6.1-sol") ||
		!strings.Contains(joined, "custom-ep:custom-model-1") {
		t.Fatalf("unexpected fx models: %v", slugs)
	}
	if strings.Contains(joined, "grok:") {
		t.Fatalf("signed-out grok backend must not list models: %v", slugs)
	}

	// DiscoverModels must also NEVER spawn `fx acp`.
	cat, err := adapter.DiscoverModels(context.Background())
	if err != nil || cat.Source != "live" {
		t.Fatalf("DiscoverModels = (%+v, %v)", cat, err)
	}

	invRaw, err := os.ReadFile(filepath.Join(stateDir, "invocations.jsonl"))
	if err != nil {
		t.Fatalf("read invocations: %v", err)
	}
	if strings.Contains(string(invRaw), `"acp"`) {
		t.Fatalf("fx probe/DiscoverModels MUST NEVER spawn `fx acp`: %s", string(invRaw))
	}
	if _, err := os.Stat(filepath.Join(stateDir, "rpc.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("fx probe must never open ACP RPC transport")
	}
}

func TestFxSessionMetaFirstModeWriteAndBackendBeforeModelOrder(t *testing.T) {
	stateDir := t.TempDir()
	binPath := writeFakeFxScript(t, stateDir, map[string]string{
		"FAKE_FX_VERSION":          "0.0.13",
		"FAKE_FX_LEGACY_CODE_MODE": "1",
	})

	adapter := NewAdapterFromConfig("fx-test", config.ProviderInstanceConfig{
		Driver:     domain.DriverFx,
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

	// EnsureThread with approval-required ("ask") MUST force-write configId:"mode" value:"ask" even though fx reports currentModeId:"ask"!
	pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID:       domain.NewThreadID(),
		ModelSelection: domain.ModelSelection{InstanceID: "fx-test", Model: "codex:unlisted-codex-model"},
		RuntimePolicy:  provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: cwd},
	})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}

	// StartTurn with auto mode (maps to legacy "code" on fx 0.0.13) and unlisted model on codex backend.
	if err := sess.StartTurn(ctx, provider.StartTurnInput{
		ThreadID:       domain.NewThreadID(),
		RunID:          domain.NewRunID(),
		AttemptID:      domain.NewRunAttemptID(),
		RootNodeID:     domain.NewNodeID(),
		ProviderThread: pt,
		Message:        provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "hello"},
		ModelSelection: domain.ModelSelection{InstanceID: "fx-test", Model: "codex:unlisted-codex-model"},
		RuntimePolicy:  provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeAuto, Cwd: cwd},
	}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	var output string
	for ev := range sess.Events() {
		if ev.Type == provider.EventMessageUpdated && ev.Message != nil {
			output = ev.Message.Text
		}
		if ev.Type == provider.EventTurnTerminal {
			if ev.TerminalStatus != domain.RunStatusCompleted {
				t.Fatalf("expected completed turn, got %s (%s)", ev.TerminalStatus, ev.Reason)
			}
			break
		}
	}
	if output != "codex:unlisted-codex-model mode=code effort=medium" {
		t.Fatalf("unexpected fx session state output: %q", output)
	}

	// Verify rollback when switching backend to gateway fails on rejected model.
	if err := sess.(provider.ModelApplier).ApplyModelSelection(ctx, domain.ModelSelection{
		InstanceID: "fx-test",
		Model:      "gateway:reject-me",
	}); err == nil {
		t.Fatalf("expected error on rejected model")
	}

	// Verify wait-for-prompt cancel behavior.
	if err := sess.StartTurn(ctx, provider.StartTurnInput{
		ThreadID:       domain.NewThreadID(),
		RunID:          domain.NewRunID(),
		AttemptID:      domain.NewRunAttemptID(),
		RootNodeID:     domain.NewNodeID(),
		ProviderThread: pt,
		Message:        provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "wait_cancel"},
		ModelSelection: domain.ModelSelection{InstanceID: "fx-test", Model: "codex:unlisted-codex-model"},
		RuntimePolicy:  provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeAuto, Cwd: cwd},
	}); err != nil {
		t.Fatalf("StartTurn wait_cancel: %v", err)
	}
	interrupted := false
	for ev := range sess.Events() {
		if !interrupted && ev.Type == provider.EventTextDelta {
			interrupted = true
			if err := sess.InterruptTurn(ctx, provider.InterruptTurnInput{ProviderThread: pt}); err != nil {
				t.Fatalf("InterruptTurn: %v", err)
			}
		}
		if ev.Type == provider.EventTurnTerminal {
			if ev.TerminalStatus != domain.RunStatusCancelled {
				t.Fatalf("expected cancelled turn, got %s", ev.TerminalStatus)
			}
			break
		}
	}

	// Inspect RPC log: verify session/new _meta, provider written BEFORE model, and forced first mode=ask write.
	rpcRaw, err := os.ReadFile(filepath.Join(stateDir, "rpc.jsonl"))
	if err != nil {
		t.Fatalf("read rpc.jsonl: %v", err)
	}
	rpcText := string(rpcRaw)
	if !strings.Contains(rpcText, `"profileMcpServers":true`) {
		t.Fatalf("expected session/new _meta.fx.profileMcpServers=true: %s", rpcText)
	}
	provIdx := strings.Index(rpcText, `"configId":"provider","value":"codex"`)
	modIdx := strings.Index(rpcText, `"configId":"model","value":"unlisted-codex-model"`)
	if provIdx < 0 || modIdx < 0 || provIdx >= modIdx {
		t.Fatalf("expected provider=codex written BEFORE model=unlisted-codex-model: %s", rpcText)
	}
	if !strings.Contains(rpcText, `"configId":"mode","value":"ask"`) {
		t.Fatalf("expected forced first configId=mode value=ask write for fx 0.0.13 quirk: %s", rpcText)
	}
}

func TestFxHelpersPermissionCancellationAndSubagentOutcome(t *testing.T) {
	t.Parallel()

	kindEdit := "edit"
	req := acp.RequestPermissionRequest{
		SessionID: "s1",
		ToolCall:  acp.ToolCallUpdate{ToolCallID: "t1", Kind: &kindEdit},
	}
	if got := PermissionDisposition(acp.PolicyContext{RuntimeMode: domain.RuntimeModeAuto, Cwd: t.TempDir()}, req); got != acp.DispositionAsk {
		t.Fatalf("auto mode must ask, got %q", got)
	}
	if got := PermissionDisposition(acp.PolicyContext{RuntimeMode: domain.RuntimeModeFullAccess, Cwd: t.TempDir()}, req); got != acp.DispositionAllow {
		t.Fatalf("full-access must allow, got %q", got)
	}

	if !ToolCallWasCancelled(&acp.SessionUpdateEnvelope{
		ToolItems: []acp.ToolCallContent{{Type: "content", Content: &acp.ContentBlock{Type: "text", Text: "Cancelled."}}},
	}) {
		t.Fatalf("expected Cancelled. to be detected as cancelled")
	}
	if !ToolCallWasCancelled(&acp.SessionUpdateEnvelope{
		CommandResult: json.RawMessage(`{"exit_code":null,"signal":null,"timed_out":false,"termination_indeterminate":true}`),
	}) {
		t.Fatalf("expected indeterminate command_result without error JSON to be cancelled")
	}

	clipped, ok := ParseSubagentOutcome(`{"ok":true,"result":"partial reply`)
	if !ok || !clipped.OK || clipped.Result == nil || *clipped.Result != "partial reply…" {
		t.Fatalf("unexpected clipped subagent outcome: %+v (%v)", clipped, ok)
	}
}
