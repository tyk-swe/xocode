package pi

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

func TestPiHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_PI_HELPER") != "1" {
		return
	}
	defer os.Exit(0)

	args := os.Args
	idx := slices.Index(args, "--")
	if idx >= 0 {
		args = args[idx+1:]
	} else {
		args = nil
	}

	if slices.Contains(args, "--version") {
		ver := os.Getenv("PI_FAKE_VERSION")
		if ver == "" {
			ver = "1.2.0"
		}
		fmt.Println("pi " + ver)
		return
	}

	if len(args) >= 2 && args[0] == "auth" && args[1] == "check" {
		fmt.Println(`{"reason":"credentials_not_configured"}`)
		return
	}

	if recordPath := os.Getenv("PI_FAKE_RECORD_FILE"); recordPath != "" {
		meta := map[string]any{
			"args":        args,
			"mcpUrl":      os.Getenv(EnvMCPURL),
			"mcpToken":    os.Getenv(EnvMCPBearerToken),
			"runtimeMode": os.Getenv(EnvRuntimeMode),
			"extPath":     os.Getenv(EnvExtensionPath),
			"threadId":    os.Getenv(EnvThreadID),
		}
		if b, err := json.Marshal(meta); err == nil {
			_ = os.WriteFile(recordPath, b, 0o600)
		}
	}

	if os.Getenv("PI_FAKE_REQUIRE_NO_APPROVE") == "1" && !slices.Contains(args, "--no-approve") {
		os.Exit(1)
	}

	wireLog := os.Getenv("PI_FAKE_WIRE_LOG")
	appendWire := func(raw string) {
		if wireLog == "" {
			return
		}
		f, err := os.OpenFile(wireLog, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = f.WriteString(raw + "\n")
			_ = f.Close()
		}
	}

	sessionFile := os.Getenv("PI_FAKE_SESSION_FILE")
	if sessionFile == "" {
		sessionFile = "/tmp/pi-session-1.jsonl"
	}
	if forkIdx := slices.Index(args, "--fork"); forkIdx >= 0 && forkIdx+1 < len(args) {
		sessionFile = args[forkIdx+1] + ".forked.jsonl"
	}

	enc := json.NewEncoder(os.Stdout)
	send := func(v any) {
		_ = enc.Encode(v)
	}
	sendResp := func(id, command string, ok bool, data any, errMsg string) {
		rec := map[string]any{
			"type":    "response",
			"id":      id,
			"command": command,
			"success": ok,
		}
		if ok {
			rec["data"] = data
		} else {
			rec["error"] = errMsg
		}
		send(rec)
	}

	scenario := os.Getenv("PI_FAKE_SCENARIO")
	isStreaming := false
	isCompacting := false
	turnCount := 0
	var activeModel = map[string]any{"provider": "anthropic", "id": "claude-sonnet-4", "contextWindow": 200000}
	thinkingLevel := "medium"

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		appendWire(line)
		var req map[string]any
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			continue
		}
		reqType, _ := req["type"].(string)
		reqID, _ := req["id"].(string)

		switch reqType {
		case "get_state":
			sendResp(reqID, "get_state", true, map[string]any{
				"sessionFile":         sessionFile,
				"model":               activeModel,
				"thinkingLevel":       thinkingLevel,
				"isStreaming":         isStreaming,
				"isCompacting":        isCompacting,
				"pendingMessageCount": 0,
			}, "")

		case "get_available_models":
			sendResp(reqID, "get_available_models", true, map[string]any{
				"models": []any{
					map[string]any{
						"provider":      "anthropic",
						"id":            "claude-sonnet-4",
						"name":          "Claude Sonnet 4",
						"contextWindow": 200000,
						"reasoning":     true,
						"thinkingLevelMap": map[string]any{
							"max": "max",
						},
						"serviceTiers": []any{
							map[string]any{"id": "priority", "name": "Priority", "description": "Fast lane"},
						},
					},
					map[string]any{
						"provider":      "openrouter",
						"id":            "openai/gpt-5",
						"name":          "GPT-5 via OpenRouter",
						"contextWindow": 128000,
						"reasoning":     false,
					},
				},
			}, "")

		case "get_commands":
			sendResp(reqID, "get_commands", true, map[string]any{"commands": []any{}}, "")

		case "get_entries":
			entries := []any{}
			leafID := ""
			if turnCount >= 1 {
				entries = append(entries,
					map[string]any{
						"id":        "u1",
						"parentId":  nil,
						"type":      "message",
						"timestamp": "2026-01-01T00:00:01Z",
						"message":   map[string]any{"role": "user"},
					},
					map[string]any{
						"id":        "a1",
						"parentId":  "u1",
						"type":      "message",
						"timestamp": "2026-01-01T00:00:02Z",
						"message":   map[string]any{"role": "assistant"},
					},
				)
				leafID = "a1"
			}
			if turnCount >= 2 {
				entries = append(entries,
					map[string]any{
						"id":        "u2",
						"parentId":  "a1",
						"type":      "message",
						"timestamp": "2026-01-01T00:00:03Z",
						"message":   map[string]any{"role": "user"},
					},
					map[string]any{
						"id":        "a2",
						"parentId":  "u2",
						"type":      "message",
						"timestamp": "2026-01-01T00:00:04Z",
						"message":   map[string]any{"role": "assistant"},
					},
				)
				leafID = "a2"
			}
			sendResp(reqID, "get_entries", true, map[string]any{
				"leafId":  leafID,
				"entries": entries,
			}, "")

		case "get_messages":
			sendResp(reqID, "get_messages", true, map[string]any{
				"messages": []any{
					map[string]any{"role": "user", "content": "Hello Pi", "timestamp": float64(1700000001000)},
					map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "Hello human"}}, "timestamp": float64(1700000002000)},
				},
			}, "")

		case "set_model":
			activeModel = map[string]any{
				"provider":      req["provider"],
				"id":            req["modelId"],
				"contextWindow": 128000,
			}
			sendResp(reqID, "set_model", true, activeModel, "")

		case "set_thinking_level":
			if lvl, ok := req["level"].(string); ok {
				thinkingLevel = lvl
			}
			sendResp(reqID, "set_thinking_level", true, map[string]any{}, "")

		case "set_session_name":
			sendResp(reqID, "set_session_name", true, map[string]any{}, "")

		case "new_session":
			sessionFile = sessionFile + ".new.jsonl"
			sendResp(reqID, "new_session", true, map[string]any{"cancelled": false}, "")

		case "switch_session":
			if sp, ok := req["sessionPath"].(string); ok && sp != "" {
				sessionFile = sp
			}
			sendResp(reqID, "switch_session", true, map[string]any{"cancelled": false}, "")

		case "fork":
			sessionFile = sessionFile + ".forked-" + fmt.Sprint(req["entryId"]) + ".jsonl"
			sendResp(reqID, "fork", true, map[string]any{"cancelled": false}, "")

		case "clear_queue":
			sendResp(reqID, "clear_queue", true, map[string]any{"steering": []any{}, "followUp": []any{}}, "")

		case "abort":
			isStreaming = false
			sendResp(reqID, "abort", true, map[string]any{}, "")
			send(map[string]any{"type": "agent_settled", "aborted": true})

		case "compact":
			isCompacting = true
			send(map[string]any{"type": "compaction_start"})
			sendResp(reqID, "compact", true, map[string]any{}, "")
			isCompacting = false
			send(map[string]any{
				"type": "compaction_end",
				"result": map[string]any{
					"summary":              "Compacted conversation",
					"tokensBefore":         5000,
					"estimatedTokensAfter": 1200,
				},
			})

		case "prompt":
			msg, _ := req["message"].(string)
			if strings.HasPrefix(msg, "/"+ServiceTierCommand) {
				sendResp(reqID, "prompt", true, map[string]any{"disposition": "handled"}, "")
				continue
			}
			if isStreaming {
				sendResp(reqID, "prompt", true, map[string]any{"disposition": "queued"}, "")
				send(map[string]any{"type": "message_start", "message": map[string]any{"role": "user"}})
				continue
			}
			turnCount++
			isStreaming = true
			if scenario == "events_during_shutdown" {
				stopped := make(chan os.Signal, 1)
				signal.Notify(stopped, syscall.SIGTERM)
				sendResp(reqID, "prompt", true, map[string]any{"disposition": "started"}, "")
				send(map[string]any{"type": "agent_start"})
				if readyPath := os.Getenv("PI_FAKE_READY_FILE"); readyPath != "" {
					_ = os.WriteFile(readyPath, []byte("ready"), 0o600)
				}
				<-stopped
				signal.Stop(stopped)
				event := map[string]any{"type": "message_update", "assistantMessageEvent": map[string]any{
					"type": "text_delta", "delta": strings.Repeat("x", 256), "contentIndex": 0,
				}}
				for range 1024 {
					send(event)
				}
				return
			}
			sendResp(reqID, "prompt", true, map[string]any{"disposition": "started"}, "")
			send(map[string]any{"type": "agent_start"})
			send(map[string]any{"type": "message_start", "message": map[string]any{"role": "assistant"}})

			if scenario == "approval_and_question" {
				send(map[string]any{
					"type":    "extension_ui_request",
					"id":      "ui-confirm-1",
					"method":  "confirm",
					"title":   "Allow bash?",
					"message": `{"command":"echo hi"}`,
				})
				continue
			}
			if scenario == "wait_for_interrupt" {
				send(map[string]any{
					"type": "message_update",
					"assistantMessageEvent": map[string]any{
						"type":         "text_delta",
						"contentIndex": 0,
						"delta":        "working...",
					},
				})
				continue
			}

			send(map[string]any{
				"type": "message_update",
				"assistantMessageEvent": map[string]any{
					"type":         "thinking_delta",
					"contentIndex": 0,
					"delta":        "Let me check",
				},
			})
			send(map[string]any{
				"type": "message_update",
				"assistantMessageEvent": map[string]any{
					"type":         "thinking_end",
					"contentIndex": 0,
					"thinking":     "Let me check",
				},
			})
			send(map[string]any{
				"type":       "tool_execution_start",
				"toolCallId": "tc-1",
				"toolName":   "bash",
				"args":       map[string]any{"command": "echo hi"},
			})
			send(map[string]any{
				"type":       "tool_execution_update",
				"toolCallId": "tc-1",
				"toolName":   "bash",
				"partialResult": map[string]any{
					"content": []any{map[string]any{"type": "text", "text": "hi\n"}},
				},
			})
			send(map[string]any{
				"type":       "tool_execution_end",
				"toolCallId": "tc-1",
				"toolName":   "bash",
				"isError":    false,
				"result": map[string]any{
					"content":           []any{map[string]any{"type": "text", "text": "hi\n"}},
					"structuredContent": map[string]any{"exit_code": 0},
				},
			})
			send(map[string]any{
				"type":  "message_update",
				"usage": map[string]any{"totalTokens": 1500, "input": 1000, "output": 500},
				"assistantMessageEvent": map[string]any{
					"type":         "text_delta",
					"contentIndex": 1,
					"delta":        "Done!",
				},
			})
			send(map[string]any{
				"type": "message_update",
				"assistantMessageEvent": map[string]any{
					"type":         "text_end",
					"contentIndex": 1,
					"content":      "Done!",
				},
			})
			send(map[string]any{
				"type": "message_end",
				"message": map[string]any{
					"role":     "assistant",
					"provider": activeModel["provider"],
					"model":    activeModel["id"],
				},
			})
			isStreaming = false
			send(map[string]any{"type": "agent_settled", "aborted": false})

		case "extension_ui_response":
			if req["id"] == "ui-confirm-1" {
				// Ask the exact same confirmation again to verify acceptForSession caching!
				send(map[string]any{
					"type":    "extension_ui_request",
					"id":      "ui-confirm-2",
					"method":  "confirm",
					"title":   "Allow bash?",
					"message": `{"command":"echo hi"}`,
				})
				continue
			}
			if req["id"] == "ui-confirm-2" {
				send(map[string]any{
					"type":    "extension_ui_request",
					"id":      "ui-select-1",
					"method":  "select",
					"title":   "Pick target",
					"options": []any{"dev", "prod"},
				})
				continue
			}
			if req["id"] == "ui-select-1" {
				send(map[string]any{
					"type": "message_update",
					"assistantMessageEvent": map[string]any{
						"type":         "text_end",
						"contentIndex": 0,
						"content":      "Selected " + fmt.Sprint(req["value"]),
					},
				})
				send(map[string]any{
					"type":    "message_end",
					"message": map[string]any{"role": "assistant", "provider": "anthropic", "model": "claude-sonnet-4"},
				})
				isStreaming = false
				send(map[string]any{"type": "agent_settled", "aborted": false})
			}
		}
	}
}

func makeFakePiBinary(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "pi")
	script := fmt.Sprintf("#!/bin/sh\nGO_WANT_PI_HELPER=1 exec %q -test.run=^TestPiHelperProcess$ -- \"$@\"\n", exe)
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake pi script: %v", err)
	}
	return bin
}

func TestRPCClientStopsWhileAgentIsWritingEvents(t *testing.T) {
	client, err := StartRPCClient(RPCSpawnOptions{
		Command: makeFakePiBinary(t), Cwd: t.TempDir(),
		Env: append(os.Environ(), "PI_FAKE_SCENARIO=events_during_shutdown", "GORACE=atexit_sleep_ms=0"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Terminate)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := client.Request(ctx, RPCRecord{"type": "prompt", "message": "keep working"}, 0); err != nil {
		t.Fatal(err)
	}
	client.Terminate()
	for {
		select {
		case _, ok := <-client.Events():
			if !ok {
				return
			}
		case <-ctx.Done():
			t.Fatal("Pi event stream did not close after stopping the process")
		}
	}
}

func TestLaunchArgsValidation(t *testing.T) {
	valid, err := ResolveLaunchArgs(`--approve --model=anthropic/claude-sonnet-4 --custom-ext-flag val`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []string{"--approve", "--model", "anthropic/claude-sonnet-4", "--custom-ext-flag", "val"}
	if !slices.Equal(valid, want) {
		t.Fatalf("got %v, want %v", valid, want)
	}

	invalidCases := []string{
		"--mode rpc",
		"--session=/tmp/a.jsonl",
		"--no-session",
		"--fork /tmp/a.jsonl",
		"-- hello",
		"positional-prompt",
		"--provider anthropic",
		"--model",
		"-z",
	}
	for _, tc := range invalidCases {
		if _, err := ResolveLaunchArgs(tc); err == nil {
			t.Fatalf("expected ResolveLaunchArgs(%q) to fail", tc)
		}
	}
}

func TestExtensionMaterializationAndSource(t *testing.T) {
	src := ExtensionSource()
	for _, needle := range []string{
		`const URL_ENV = "T3_MCP_URL";`,
		`const TOKEN_ENV = "T3_MCP_BEARER_TOKEN";`,
		`const RUNTIME_MODE_ENV = "T3_PI_RUNTIME_MODE";`,
		`const EXTENSION_PATH_ENV = "T3_PI_MCP_EXTENSION_PATH";`,
		`const PROTOCOL = "2025-06-18";`,
		`clientInfo: { name: "t3-pi-mcp", version: "1.0.0" }`,
		`mcp__t3-code__`,
		`mcp__t3_code__`,
		`const SERVICE_TIER_COMMAND = "t3-service-tier";`,
		`Allow ${event.toolName}?`,
		`function toolInputSummary`,
		`before_agent_start`,
	} {
		if !strings.Contains(src, needle) {
			t.Fatalf("extension source missing %q", needle)
		}
	}

	cacheDir := t.TempDir()
	path1, err := MaterializeExtension(cacheDir)
	if err != nil {
		t.Fatalf("MaterializeExtension: %v", err)
	}
	if filepath.Base(path1) != ExtensionFilename {
		t.Fatalf("unexpected filename %q", path1)
	}
	data, err := os.ReadFile(path1)
	if err != nil {
		t.Fatalf("read materialized extension: %v", err)
	}
	if string(data) != src {
		t.Fatalf("materialized source mismatch")
	}
	path2, err := MaterializeExtension(cacheDir)
	if err != nil || path2 != path1 {
		t.Fatalf("second MaterializeExtension failed: %q, %v", path2, err)
	}
}

func TestBuildRPCLaunchEnvScrubbingAndOffline(t *testing.T) {
	inherited := []string{
		"PATH=/usr/bin",
		"T3_MCP_URL=http://stale.local",
		"T3_MCP_BEARER_TOKEN=stale-secret",
		"T3_PI_MCP_EXTENSION_PATH=/stale/ext.ts",
	}

	// Short-lived probe MUST pass --offline and --no-session and scrub stale MCP creds.
	probeArgs, probeEnv := BuildRPCLaunch(LaunchBuildOptions{
		LaunchArgs: []string{"--verbose"},
		BaseEnv:    inherited,
		Ephemeral:  true,
		ShortLived: true,
	})
	if !slices.Equal(probeArgs, []string{"--mode", "rpc", "--no-session", "--verbose", "--offline"}) {
		t.Fatalf("unexpected probe args: %v", probeArgs)
	}
	for _, entry := range probeEnv {
		if strings.HasPrefix(entry, "T3_MCP_URL=") || strings.HasPrefix(entry, "T3_MCP_BEARER_TOKEN=") || strings.HasPrefix(entry, "T3_PI_MCP_EXTENSION_PATH=") {
			t.Fatalf("inherited credential leaked into probe env: %s", entry)
		}
	}

	// Live session passes --extension, normalizes auto -> approval-required, strips Bearer prefix.
	liveArgs, liveEnv := BuildRPCLaunch(LaunchBuildOptions{
		LaunchArgs:    []string{"--approve"},
		BaseEnv:       inherited,
		Tools:         &provider.ToolServer{URL: "http://127.0.0.1:9999/mcp", Token: "Bearer tok-123"},
		ExtensionPath: "/cache/pi-t3-mcp-extension.ts",
		SessionPath:   "/sessions/s1.jsonl",
		ThreadID:      "thr-42",
		RuntimeMode:   domain.RuntimeModeAuto,
	})
	wantArgs := []string{"--mode", "rpc", "--session", "/sessions/s1.jsonl", "--approve", "--extension", "/cache/pi-t3-mcp-extension.ts"}
	if !slices.Equal(liveArgs, wantArgs) {
		t.Fatalf("got liveArgs %v, want %v", liveArgs, wantArgs)
	}
	envMap := envSliceToMap(liveEnv)
	if envMap[EnvMCPURL] != "http://127.0.0.1:9999/mcp" {
		t.Fatalf("unexpected T3_MCP_URL: %q", envMap[EnvMCPURL])
	}
	if envMap[EnvMCPBearerToken] != "tok-123" {
		t.Fatalf("unexpected T3_MCP_BEARER_TOKEN: %q", envMap[EnvMCPBearerToken])
	}
	if envMap[EnvRuntimeMode] != "approval-required" {
		t.Fatalf("expected auto to normalize to approval-required, got %q", envMap[EnvRuntimeMode])
	}
	if envMap[EnvExtensionPath] != "/cache/pi-t3-mcp-extension.ts" {
		t.Fatalf("unexpected T3_PI_MCP_EXTENSION_PATH: %q", envMap[EnvExtensionPath])
	}
	if envMap[EnvThreadID] != "thr-42" {
		t.Fatalf("unexpected T3CODE_THREAD_ID: %q", envMap[EnvThreadID])
	}
}

func TestCapabilities(t *testing.T) {
	caps := NewAdapter(Config{}).Capabilities()
	if caps.RuntimePolicy.Enforcement != domain.RuntimePolicyClientBoundary {
		t.Fatalf("expected client-boundary enforcement, got %s", caps.RuntimePolicy.Enforcement)
	}
	if !caps.Threads.CanRollbackThread || !caps.Threads.CanForkThread || !caps.Threads.CanForkFromTurn || !caps.Threads.CanReadThreadSnapshot {
		t.Fatalf("expected Pi rollback/fork/snapshot capabilities true")
	}
	if !caps.Checkpointing.ProviderCanRollbackConversation || !caps.Checkpointing.ProviderRollbackReturnsSnapshot {
		t.Fatalf("expected Pi conversation rollback checkpointing capabilities true")
	}
	if !caps.Turns.SupportsActiveSteering || caps.Turns.SupportsSteeringByInterruptRestart {
		t.Fatalf("unexpected steering capabilities: %+v", caps.Turns)
	}
	if caps.SupportsInteractionMode(domain.InteractionModePlan) {
		t.Fatalf("Pi must not advertise Plan interaction mode")
	}
	if !caps.Approvals.SupportsCommandApproval || !caps.Approvals.SupportsFileChangeApproval || caps.Approvals.SupportsFileReadApproval {
		t.Fatalf("unexpected approval capabilities: %+v", caps.Approvals)
	}
}

func TestProbeVersionAndOfflineDiscovery(t *testing.T) {
	bin := makeFakePiBinary(t)
	recordFile := filepath.Join(t.TempDir(), "probe-record.json")

	// Reject unsupported version < 0.84.3
	oldAdapter := NewAdapter(Config{
		Binary: bin,
		Env:    []string{"PI_FAKE_VERSION=0.84.2"},
	})
	oldProbe := oldAdapter.Probe(context.Background())
	if !oldProbe.Installed || oldProbe.Available {
		t.Fatalf("expected <0.84.3 to be installed=true available=false, got %+v", oldProbe)
	}

	// Supported version with --no-approve retry on startup dialog failure + --offline check
	adapter := NewAdapter(Config{
		Binary: bin,
		Env: []string{
			"PI_FAKE_VERSION=1.2.0",
			"PI_FAKE_RECORD_FILE=" + recordFile,
			"PI_FAKE_REQUIRE_NO_APPROVE=1",
		},
	})
	res := adapter.Probe(context.Background())
	if !res.Installed || !res.Available || res.Version != "1.2.0" {
		t.Fatalf("unexpected probe result: %+v", res)
	}
	rawRecord, err := os.ReadFile(recordFile)
	if err != nil {
		t.Fatalf("read probe record: %v", err)
	}
	var rec struct {
		Args []string `json:"args"`
	}
	if err := json.Unmarshal(rawRecord, &rec); err != nil {
		t.Fatalf("unmarshal record: %v", err)
	}
	if !slices.Contains(rec.Args, "--offline") || !slices.Contains(rec.Args, "--no-session") || !slices.Contains(rec.Args, "--no-approve") {
		t.Fatalf("expected --offline, --no-session, and retry --no-approve in probe args, got %v", rec.Args)
	}

	// Verify discovered models include "default", anthropic/claude-sonnet-4 with thinking+serviceTier, and openrouter/openai/gpt-5.
	var foundSonnet *provider.ModelInfo
	for i := range res.Models {
		if res.Models[i].ID == "anthropic/claude-sonnet-4" {
			foundSonnet = &res.Models[i]
		}
	}
	if foundSonnet == nil {
		t.Fatalf("expected anthropic/claude-sonnet-4 in models: %+v", res.Models)
	}
	if len(foundSonnet.Options) != 2 {
		t.Fatalf("expected 2 model options (thinking + serviceTier), got %+v", foundSonnet.Options)
	}
	if foundSonnet.Options[0].ID != "thinking" || foundSonnet.Options[1].ID != "serviceTier" {
		t.Fatalf("unexpected option descriptors: %+v", foundSonnet.Options)
	}
}

func TestSessionLifecycleStreamingRollbackForkAndCompact(t *testing.T) {
	bin := makeFakePiBinary(t)
	tmp := t.TempDir()
	recordFile := filepath.Join(tmp, "live-record.json")
	wireLog := filepath.Join(tmp, "wire.jsonl")
	imgFile := filepath.Join(tmp, "pixel.png")
	// Minimal PNG magic header bytes
	if err := os.WriteFile(imgFile, []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00}, 0o600); err != nil {
		t.Fatalf("write png: %v", err)
	}

	adapter := NewAdapter(Config{
		Binary:        bin,
		CacheDir:      filepath.Join(tmp, "cache"),
		FlushInterval: 10 * time.Millisecond,
		Env: []string{
			"PI_FAKE_RECORD_FILE=" + recordFile,
			"PI_FAKE_WIRE_LOG=" + wireLog,
			"PI_FAKE_SESSION_FILE=" + filepath.Join(tmp, "sess-1.jsonl"),
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Reject Plan mode
	if _, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:      "thr-plan",
		RuntimePolicy: provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: domain.InteractionModePlan, Cwd: tmp},
	}); err == nil {
		t.Fatalf("expected Plan mode to be rejected")
	}

	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:          "thr-1",
		ProviderSessionID: "psess-1",
		ModelSelection:    domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "default"},
		RuntimePolicy:     provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: domain.InteractionModeDefault, Cwd: tmp},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close(context.Background())

	pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID:       "thr-1",
		ModelSelection: domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "default"},
		RuntimePolicy:  provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: domain.InteractionModeDefault, Cwd: tmp},
		Tools:          &provider.ToolServer{URL: "http://127.0.0.1:4321/mcp", Token: "secret-tok"},
	})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}
	wantSessionFile := filepath.Join(tmp, "sess-1.jsonl")
	if pt.NativeThreadRef == nil || pt.NativeThreadRef.NativeID != wantSessionFile || pt.NativeThreadRef.Strength != domain.NativeRefStrong {
		t.Fatalf("expected strong NativeThreadRef=%q, got %+v", wantSessionFile, pt.NativeThreadRef)
	}

	// Verify spawn env and --extension flag.
	rawRec, err := os.ReadFile(recordFile)
	if err != nil {
		t.Fatalf("read record: %v", err)
	}
	var launchRec struct {
		Args        []string `json:"args"`
		MCPURL      string   `json:"mcpUrl"`
		MCPToken    string   `json:"mcpToken"`
		RuntimeMode string   `json:"runtimeMode"`
		ExtPath     string   `json:"extPath"`
		ThreadID    string   `json:"threadId"`
	}
	if err := json.Unmarshal(rawRec, &launchRec); err != nil {
		t.Fatalf("unmarshal record: %v", err)
	}
	if !slices.Contains(launchRec.Args, "--extension") || launchRec.MCPURL != "http://127.0.0.1:4321/mcp" || launchRec.MCPToken != "secret-tok" || launchRec.RuntimeMode != "approval-required" || launchRec.ThreadID != "thr-1" {
		t.Fatalf("unexpected launch record: %+v", launchRec)
	}

	// Start turn with explicit model + thinking + serviceTier + image attachment.
	err = sess.StartTurn(ctx, provider.StartTurnInput{
		AppThread:           domain.AppThread{ID: "thr-1", Title: "Demo Thread"},
		ThreadID:            "thr-1",
		RunID:               "run-1",
		RunOrdinal:          1,
		ProviderTurnOrdinal: 1,
		AttemptID:           "att-1",
		RootNodeID:          "node-1",
		ProviderThread:      pt,
		Message: provider.TurnMessage{
			MessageID: "msg-1",
			Text:      "Run echo",
			Attachments: []domain.ChatAttachment{
				{Kind: domain.AttachmentKindImage, Name: "pixel.png", Path: imgFile, MimeType: "image/jpeg"},
			},
		},
		ModelSelection: domain.ModelSelection{
			InstanceID: adapter.InstanceID(),
			Model:      "openrouter/openai/gpt-5",
			Options:    map[string]any{"thinking": "high", "serviceTier": "priority"},
		},
		RuntimePolicy: provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: domain.InteractionModeDefault, Cwd: tmp},
	})
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	var sawCmdDelta, sawMsg, sawUsage bool
	var termTurn *domain.ProviderTurn
	for {
		select {
		case ev := <-sess.Events():
			switch ev.Type {
			case provider.EventCommandOutputDelta:
				if ev.Delta == "hi\n" {
					sawCmdDelta = true
				}
			case provider.EventMessageUpdated:
				if ev.Message != nil && !ev.Message.Streaming && ev.Message.Text == "Done!" {
					sawMsg = true
				}
			case provider.EventTokenUsageUpdated:
				if ev.TokenUsage != nil && ev.TokenUsage.UsedTokens == 1500 {
					sawUsage = true
				}
			case provider.EventTurnTerminal:
				if ev.TerminalStatus != domain.RunStatusCompleted {
					t.Fatalf("expected completed terminal status, got %s (failure=%+v)", ev.TerminalStatus, ev.Failure)
				}
				termTurn = ev.ProviderTurn
				goto turn1Done
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for turn 1 completion")
		}
	}
turn1Done:
	if !sawCmdDelta || !sawMsg || !sawUsage {
		t.Fatalf("missing expected streaming events: cmdDelta=%v msg=%v usage=%v", sawCmdDelta, sawMsg, sawUsage)
	}
	if termTurn == nil || termTurn.NativeTurnRef == nil || termTurn.NativeTurnRef.NativeID != "u1" || termTurn.NativeTurnRef.Strength != domain.NativeRefStrong {
		t.Fatalf("expected captured strong NativeTurnRef=u1, got %+v", termTurn)
	}

	// Verify wire log recorded set_model with nested "/" intact, set_thinking_level, /t3-service-tier, and sniffed PNG MIME.
	wireBytes, err := os.ReadFile(wireLog)
	if err != nil {
		t.Fatalf("read wire log: %v", err)
	}
	wireStr := string(wireBytes)
	for _, needle := range []string{
		`"provider":"openrouter"`,
		`"modelId":"openai/gpt-5"`,
		`"type":"set_thinking_level"`,
		`"level":"high"`,
		`"/t3-service-tier priority"`,
		`"type":"set_session_name"`,
		`"mimeType":"image/png"`,
	} {
		if !strings.Contains(wireStr, needle) {
			t.Fatalf("wire log missing %s\nfull log:\n%s", needle, wireStr)
		}
	}

	// ReadThreadSnapshot calls get_messages
	snap, err := sess.ReadThreadSnapshot(ctx, pt)
	if err != nil {
		t.Fatalf("ReadThreadSnapshot: %v", err)
	}
	if len(snap.Messages) != 2 || snap.Messages[0].Text != "Hello Pi" || snap.Messages[1].Text != "Hello human" {
		t.Fatalf("unexpected snapshot messages: %+v", snap.Messages)
	}

	// RollbackThread forks at first discarded user entry u2
	turn2 := domain.ProviderTurn{
		ID:               "pturn-2",
		ProviderThreadID: pt.ID,
		Ordinal:          2,
		NativeTurnRef:    strongRef("u2"),
		NativeThreadRef:  pt.NativeThreadRef,
	}
	rbSnap, err := sess.RollbackThread(ctx, provider.RollbackThreadInput{
		ProviderThread: pt,
		Target: provider.RollbackTarget{
			Type:         "provider_turn",
			ProviderTurn: termTurn,
		},
		ProviderThreadTurns: []domain.ProviderTurn{*termTurn, turn2},
	})
	if err != nil {
		t.Fatalf("RollbackThread: %v", err)
	}
	if rbSnap.ProviderThread.NativeThreadRef == nil || !strings.Contains(rbSnap.ProviderThread.NativeThreadRef.NativeID, ".forked-u2.jsonl") {
		t.Fatalf("expected forked sessionFile on rollback, got %+v", rbSnap.ProviderThread.NativeThreadRef)
	}

	// ForkThread forks into a distinct session file
	forkedPT, err := sess.ForkThread(ctx, provider.ForkThreadInput{
		SourceProviderThread: rbSnap.ProviderThread,
		SourceProviderTurns:  []domain.ProviderTurn{*termTurn, turn2},
		ProviderTurnID:       &termTurn.ID,
		TargetThreadID:       "thr-forked",
	})
	if err != nil {
		t.Fatalf("ForkThread: %v", err)
	}
	if forkedPT.NativeThreadRef == nil || forkedPT.NativeThreadRef.NativeID == rbSnap.ProviderThread.NativeThreadRef.NativeID {
		t.Fatalf("expected distinct forked sessionFile, got %+v", forkedPT.NativeThreadRef)
	}

	// /compact command sends compact RPC with customInstructions
	if err := sess.StartTurn(ctx, provider.StartTurnInput{
		AppThread:           domain.AppThread{ID: "thr-1", Title: "Demo Thread"},
		ThreadID:            "thr-1",
		RunID:               "run-compact",
		RunOrdinal:          2,
		ProviderTurnOrdinal: 2,
		AttemptID:           "att-2",
		RootNodeID:          "node-2",
		ProviderThread:      rbSnap.ProviderThread,
		Message:             provider.TurnMessage{MessageID: "msg-c", Text: "/compact keep tests"},
		ModelSelection:      domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "openrouter/openai/gpt-5"},
		RuntimePolicy:       provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: domain.InteractionModeDefault, Cwd: tmp},
	}); err != nil {
		t.Fatalf("StartTurn(/compact): %v", err)
	}
	var sawCompact bool
	for {
		select {
		case ev := <-sess.Events():
			if ev.Type == provider.EventTurnItemUpdated && ev.TurnItem != nil && ev.TurnItem.Type == domain.TurnItemCompaction && ev.TurnItem.Status == domain.TurnItemStatusCompleted {
				sawCompact = true
			}
			if ev.Type == provider.EventTurnTerminal {
				if ev.TerminalStatus != domain.RunStatusCompleted {
					t.Fatalf("expected completed compact turn, got %s", ev.TerminalStatus)
				}
				goto compactDone
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for compact turn")
		}
	}
compactDone:
	if !sawCompact {
		t.Fatalf("expected completed compaction item")
	}
}

func TestSessionApprovalsCachingAndQuestions(t *testing.T) {
	bin := makeFakePiBinary(t)
	tmp := t.TempDir()
	adapter := NewAdapter(Config{
		Binary:   bin,
		CacheDir: filepath.Join(tmp, "cache"),
		Env: []string{
			"PI_FAKE_SCENARIO=approval_and_question",
			"PI_FAKE_SESSION_FILE=" + filepath.Join(tmp, "sess-ui.jsonl"),
		},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:          "thr-ui",
		ProviderSessionID: "psess-ui",
		ModelSelection:    domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "default"},
		RuntimePolicy:     provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: domain.InteractionModeDefault, Cwd: tmp},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close(context.Background())

	pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID:       "thr-ui",
		ModelSelection: domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "default"},
		RuntimePolicy:  provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: domain.InteractionModeDefault, Cwd: tmp},
	})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}

	if err := sess.StartTurn(ctx, provider.StartTurnInput{
		AppThread:           domain.AppThread{ID: "thr-ui", Title: "UI Test"},
		ThreadID:            "thr-ui",
		RunID:               "run-ui",
		RunOrdinal:          1,
		ProviderTurnOrdinal: 1,
		AttemptID:           "att-ui",
		RootNodeID:          "node-ui",
		ProviderThread:      pt,
		Message:             provider.TurnMessage{MessageID: "msg-ui", Text: "Run approval flow"},
		ModelSelection:      domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "default"},
		RuntimePolicy:       provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: domain.InteractionModeDefault, Cwd: tmp},
	}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	confirmCount := 0
	var finalText string
	for {
		select {
		case ev := <-sess.Events():
			if ev.Type == provider.EventRuntimeRequestUpdate && ev.RuntimeRequest != nil && ev.RuntimeRequest.Status == domain.RuntimeRequestPending {
				req := ev.RuntimeRequest
				if req.Kind == domain.RequestKindCommand {
					confirmCount++
					dec := domain.ApprovalAcceptForSession
					if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{
						RequestID: req.ID,
						Decision:  &dec,
					}); err != nil {
						t.Fatalf("RespondToRuntimeRequest(confirm): %v", err)
					}
				} else if req.Kind == domain.RequestKindUserInput {
					qID := req.Questions[0].ID
					if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{
						RequestID: req.ID,
						Answers:   domain.UserInputAnswers{qID: "prod"},
					}); err != nil {
						t.Fatalf("RespondToRuntimeRequest(select): %v", err)
					}
				}
			}
			if ev.Type == provider.EventMessageUpdated && ev.Message != nil && !ev.Message.Streaming {
				finalText = ev.Message.Text
			}
			if ev.Type == provider.EventTurnTerminal {
				if ev.TerminalStatus != domain.RunStatusCompleted {
					t.Fatalf("expected completed turn, got %s", ev.TerminalStatus)
				}
				goto uiDone
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for approval/question flow")
		}
	}
uiDone:
	if confirmCount != 1 {
		t.Fatalf("expected second identical confirm to be auto-approved via sessionApprovals cache, got %d user prompts", confirmCount)
	}
	if finalText != "Selected prod" {
		t.Fatalf("unexpected final assistant text: %q", finalText)
	}
}

func TestSessionSteerAndInterrupt(t *testing.T) {
	bin := makeFakePiBinary(t)
	tmp := t.TempDir()
	wireLog := filepath.Join(tmp, "wire.jsonl")
	adapter := NewAdapter(Config{
		Binary:   bin,
		CacheDir: filepath.Join(tmp, "cache"),
		Env: []string{
			"PI_FAKE_SCENARIO=wait_for_interrupt",
			"PI_FAKE_WIRE_LOG=" + wireLog,
			"PI_FAKE_SESSION_FILE=" + filepath.Join(tmp, "sess-int.jsonl"),
		},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:          "thr-int",
		ProviderSessionID: "psess-int",
		ModelSelection:    domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "default"},
		RuntimePolicy:     provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, InteractionMode: domain.InteractionModeDefault, Cwd: tmp},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close(context.Background())

	pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID:       "thr-int",
		ModelSelection: domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "default"},
		RuntimePolicy:  provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, InteractionMode: domain.InteractionModeDefault, Cwd: tmp},
	})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}

	if err := sess.StartTurn(ctx, provider.StartTurnInput{
		AppThread:           domain.AppThread{ID: "thr-int", Title: "Interrupt Test"},
		ThreadID:            "thr-int",
		RunID:               "run-int",
		RunOrdinal:          1,
		ProviderTurnOrdinal: 1,
		AttemptID:           "att-int",
		RootNodeID:          "node-int",
		ProviderThread:      pt,
		Message:             provider.TurnMessage{MessageID: "msg-int", Text: "long work"},
		ModelSelection:      domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "default"},
		RuntimePolicy:       provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, InteractionMode: domain.InteractionModeDefault, Cwd: tmp},
	}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	var activeTurnID domain.ProviderTurnID
	for activeTurnID == "" {
		select {
		case ev := <-sess.Events():
			if ev.Type == provider.EventTurnStarted && ev.ProviderTurnID != nil {
				activeTurnID = *ev.ProviderTurnID
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for turn start")
		}
	}

	if err := sess.SteerTurn(ctx, provider.SteerTurnInput{
		ThreadID:       "thr-int",
		RunID:          "run-int",
		ProviderThread: pt,
		ProviderTurnID: activeTurnID,
		Message:        provider.TurnMessage{MessageID: "msg-steer-1", Text: "change direction"},
	}); err != nil {
		t.Fatalf("SteerTurn: %v", err)
	}

	// Wait for steer completed then interrupt
	sawSteerCompleted := false
	for !sawSteerCompleted {
		select {
		case ev := <-sess.Events():
			if ev.Type == provider.EventSteerUpdated && ev.SteerStatus == "completed" {
				sawSteerCompleted = true
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for steer completion")
		}
	}

	if err := sess.InterruptTurn(ctx, provider.InterruptTurnInput{
		ProviderThread: pt,
		ProviderTurnID: activeTurnID,
	}); err != nil {
		t.Fatalf("InterruptTurn: %v", err)
	}

	for {
		select {
		case ev := <-sess.Events():
			if ev.Type == provider.EventTurnTerminal {
				if ev.TerminalStatus != domain.RunStatusInterrupted {
					t.Fatalf("expected interrupted status, got %s", ev.TerminalStatus)
				}
				goto done
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for interrupted terminal event")
		}
	}
done:
	wireBytes, _ := os.ReadFile(wireLog)
	if !strings.Contains(string(wireBytes), `"type":"clear_queue"`) || !strings.Contains(string(wireBytes), `"type":"abort"`) {
		t.Fatalf("expected clear_queue and abort in wire log:\n%s", string(wireBytes))
	}
}

func envSliceToMap(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, entry := range env {
		if eq := strings.IndexByte(entry, '='); eq > 0 {
			out[entry[:eq]] = entry[eq+1:]
		}
	}
	return out
}
