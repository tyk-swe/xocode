package muse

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
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

func TestMuseHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_MUSE_HELPER") != "1" {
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
		if os.Getenv("MUSE_FAKE_MISSING_BINARY") == "1" {
			fmt.Fprintln(os.Stderr, "launcher: installed binary is missing")
			os.Exit(1)
		}
		ver := os.Getenv("MUSE_FAKE_VERSION")
		if ver == "" {
			ver = "1.4.6-R2"
		}
		fmt.Println("muse " + ver)
		return
	}

	if recordPath := os.Getenv("MUSE_FAKE_RECORD_FILE"); recordPath != "" {
		meta := map[string]any{
			"args":       args,
			"metaApiKey": os.Getenv("META_API_KEY"),
			"noAutoUpd":  os.Getenv("MUSE_NO_AUTO_UPDATE"),
		}
		if b, err := json.Marshal(meta); err == nil {
			_ = os.WriteFile(recordPath, b, 0o600)
		}
	}

	wireLog := os.Getenv("MUSE_FAKE_WIRE_LOG")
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

	enc := json.NewEncoder(os.Stdout)
	send := func(v any) {
		_ = enc.Encode(v)
	}
	sendResult := func(id any, result any) {
		send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	}
	sendError := func(id any, code int, msg string, data any) {
		errObj := map[string]any{"code": code, "message": msg}
		if data != nil {
			errObj["data"] = data
		}
		send(map[string]any{"jsonrpc": "2.0", "id": id, "error": errObj})
	}
	sendNotif := func(method string, params any) {
		send(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
	}

	scenario := os.Getenv("MUSE_FAKE_SCENARIO")
	schemaVersion := 1
	if os.Getenv("MUSE_FAKE_BAD_SCHEMA") == "1" {
		schemaVersion = 2
	}
	grantSessionMCP := os.Getenv("MUSE_FAKE_NO_SESSION_MCP") != "1"

	var sessionID string
	var activeTurnID string
	var modelID = "muse-spark-1.3"
	var approvalAcked bool
	var userInputAcked bool

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		appendWire(line)
		var frame map[string]any
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			continue
		}
		method, _ := frame["method"].(string)
		id := frame["id"]
		params, _ := frame["params"].(map[string]any)

		// Handle client response to our server requests (approval/request, userInput/request)
		if method == "" && id != nil {
			result, ok := frame["result"].(map[string]any)
			acked := ok && len(result) == 0
			if fmt.Sprint(id) == "srv-approval-1" {
				approvalAcked = acked
			}
			if fmt.Sprint(id) == "srv-input-1" {
				userInputAcked = acked
			}
			continue
		}

		switch method {
		case "initialize":
			caps := []string{}
			if grantSessionMCP {
				caps = []string{"sessionMcp"}
			}
			sendResult(id, map[string]any{
				"grantedCapabilities": caps,
				"schema":              map[string]any{"version": schemaVersion, "fingerprint": "test-fp"},
			})

		case "model/list":
			rootProvider := "meta"
			if os.Getenv("MUSE_FAKE_BAD_CATALOG_PROVIDER") == "1" {
				rootProvider = "other"
			}
			sendResult(id, map[string]any{
				"providerId": rootProvider,
				"models": []any{
					map[string]any{
						"modelId":                "muse-spark-1.3",
						"displayLabel":           "muse-spark-1.3",
						"providerId":             "meta",
						"isDefault":              true,
						"variants":               []any{"low", "medium", "high", "max"},
						"defaultReasoningEffort": "high",
					},
					map[string]any{
						"modelId":      "non-meta-model",
						"displayLabel": "Should Be Filtered",
						"providerId":   "openai",
						"isDefault":    false,
					},
				},
			})

		case "session/start":
			sessionID, _ = params["sessionId"].(string)
			if mid, ok := params["modelId"].(string); ok && mid != "" {
				modelID = mid
			}
			sendResult(id, map[string]any{
				"session": map[string]any{"sessionId": sessionID, "modelId": modelID, "activeTurnId": nil},
				"history": map[string]any{"items": []any{}},
			})

		case "session/resume":
			sessionID, _ = params["sessionId"].(string)
			if scenario == "resume_not_found" {
				sendError(id, -32000, "Saved session is absent", map[string]any{"kind": "sessionNotFound"})
				continue
			}
			sendResult(id, map[string]any{
				"session": map[string]any{"sessionId": sessionID, "modelId": modelID, "activeTurnId": nil},
				"history": map[string]any{"items": []any{}},
			})

		case "session/setApprovalMode":
			sendResult(id, map[string]any{})

		case "session/setModel":
			if m, ok := params["model"].(map[string]any); ok {
				if mid, ok := m["modelId"].(string); ok {
					modelID = mid
				}
			}
			sendResult(id, map[string]any{})

		case "session/read":
			sendResult(id, map[string]any{
				"session": map[string]any{"sessionId": sessionID, "modelId": modelID},
				"history": map[string]any{
					"items": []any{
						map[string]any{"itemId": "u1", "kind": "userMessage", "revision": 1, "status": "completed", "text": "Hi Muse"},
						map[string]any{"itemId": "a1", "kind": "agentMessage", "revision": 1, "status": "completed", "text": "Hi there"},
					},
				},
			})

		case "session/compact":
			sendResult(id, map[string]any{"status": "accepted"})
			sendNotif("item/started", map[string]any{
				"sessionId": sessionID,
				"item": map[string]any{
					"itemId":   "cmp-1",
					"kind":     "compaction",
					"revision": 1,
					"status":   "inProgress",
				},
			})
			sendNotif("item/completed", map[string]any{
				"sessionId": sessionID,
				"item": map[string]any{
					"itemId":   "cmp-1",
					"kind":     "compaction",
					"revision": 2,
					"status":   "completed",
					"outcome":  "compacted",
					"text":     "Context compacted cleanly",
				},
			})

		case "turn/start":
			activeTurnID, _ = params["commandId"].(string)
			sendResult(id, map[string]any{"turnId": activeTurnID})

			if scenario == "approvals_and_questions" {
				// Emit server requests that client must immediately ack with {}
				send(map[string]any{"jsonrpc": "2.0", "id": "srv-approval-1", "method": "approval/request", "params": map[string]any{}})
				sendNotif("approval/requested", map[string]any{
					"approvalId":           "appr-1",
					"sessionId":            sessionID,
					"turnId":               activeTurnID,
					"toolName":             "bash",
					"currentRequirementId": map[string]any{"approvalId": "appr-1", "sourceIndex": 0},
					"availableChoices": []any{
						map[string]any{"choiceId": "c-allow", "label": "Allow once", "decision": "approved", "scope": "once"},
						map[string]any{"choiceId": "c-abort", "label": "Abort", "decision": "abort", "scope": "once"},
					},
					"subject": map[string]any{"kind": "shell", "command": "ls -la"},
				})
				continue
			}

			if scenario == "child_auto_approve" {
				sendNotif("approval/requested", map[string]any{
					"approvalId":           "appr-child-1",
					"sessionId":            sessionID,
					"turnId":               "child-run-99",
					"subagentOrigin":       map[string]any{"subagentId": "sub-99"},
					"currentRequirementId": map[string]any{"approvalId": "appr-child-1", "sourceIndex": 0},
					"availableChoices": []any{
						map[string]any{"choiceId": "c-child-allow", "label": "Allow", "decision": "approved", "scope": "once"},
					},
					"subject": map[string]any{"kind": "fileAccess", "access": "write", "path": "foo.go"},
				})
				continue
			}

			if scenario == "steer_and_interrupt" {
				sendNotif("item/started", map[string]any{
					"sessionId": sessionID,
					"turnId":    activeTurnID,
					"item": map[string]any{
						"itemId":   "msg-1",
						"kind":     "agentMessage",
						"revision": 1,
						"status":   "inProgress",
						"turnId":   activeTurnID,
						"text":     "Working",
					},
				})
				continue
			}

			if scenario == "usage_limit_429" {
				sendNotif("turn/completed", map[string]any{
					"sessionId": sessionID,
					"turnId":    activeTurnID,
					"terminal":  "failed",
					"error": map[string]any{
						"message": "HTTP 429 usage limit exceeded, resets at 2030-01-01T00:00:00Z",
					},
				})
				continue
			}

			// Default rich streaming scenario
			sendNotif("session/todoListChanged", map[string]any{
				"sessionId": sessionID,
				"turnId":    activeTurnID,
				"items": []any{
					map[string]any{"text": "Step 1", "status": "completed"},
					map[string]any{"text": "Step 2", "status": "inProgress"},
					map[string]any{"text": "Ignored", "status": "cancelled"},
				},
			})
			// Skipped housekeeping items
			sendNotif("item/started", map[string]any{
				"sessionId": sessionID,
				"turnId":    activeTurnID,
				"item":      map[string]any{"itemId": "rem-1", "kind": "reminderChild", "revision": 1, "status": "completed", "turnId": activeTurnID},
			})
			sendNotif("item/started", map[string]any{
				"sessionId": sessionID,
				"turnId":    activeTurnID,
				"item":      map[string]any{"itemId": "wt-1", "kind": "toolCall", "tool": "write_todos", "revision": 1, "status": "completed", "turnId": activeTurnID},
			})
			// Assistant message with deltas + stale revision ignored
			sendNotif("item/started", map[string]any{
				"sessionId": sessionID,
				"turnId":    activeTurnID,
				"item":      map[string]any{"itemId": "m1", "kind": "agentMessage", "revision": 2, "status": "inProgress", "turnId": activeTurnID, "text": "Hello"},
			})
			sendNotif("item/updated", map[string]any{
				"sessionId": sessionID,
				"turnId":    activeTurnID,
				"item":      map[string]any{"itemId": "m1", "kind": "agentMessage", "revision": 1, "status": "inProgress", "turnId": activeTurnID, "text": "STALE"},
			})
			sendNotif("item/delta", map[string]any{
				"sessionId": sessionID,
				"turnId":    activeTurnID,
				"itemId":    "m1",
				"field":     "text",
				"delta":     " Muse!",
			})
			time.Sleep(30 * time.Millisecond)
			sendNotif("item/completed", map[string]any{
				"sessionId": sessionID,
				"turnId":    activeTurnID,
				"item":      map[string]any{"itemId": "m1", "kind": "agentMessage", "revision": 3, "status": "completed", "turnId": activeTurnID, "text": "Hello Muse!"},
			})
			sendNotif("session/contextUsage", map[string]any{
				"sessionId":    sessionID,
				"usedTokens":   2400,
				"windowTokens": 128000,
			})
			sendNotif("turn/completed", map[string]any{
				"sessionId": sessionID,
				"turnId":    activeTurnID,
				"terminal":  "completed",
			})

		case "approval/decide":
			sendResult(id, map[string]any{})
			approvalID, _ := params["approvalId"].(string)
			sendNotif("approval/resolved", map[string]any{
				"sessionId":  sessionID,
				"approvalId": approvalID,
				"decision":   "approved",
			})
			if scenario == "child_auto_approve" {
				sendNotif("turn/completed", map[string]any{
					"sessionId": sessionID,
					"turnId":    activeTurnID,
					"terminal":  "completed",
				})
				continue
			}
			// Now send userInput/request + userInput/requested
			send(map[string]any{"jsonrpc": "2.0", "id": "srv-input-1", "method": "userInput/request", "params": map[string]any{}})
			sendNotif("userInput/requested", map[string]any{
				"userInputId": "ui-1",
				"sessionId":   sessionID,
				"turnId":      activeTurnID,
				"questions": []any{
					map[string]any{
						"id":       "q1",
						"header":   "Env",
						"question": "Which env?",
						"options": []any{
							map[string]any{"label": "staging", "description": "Staging env"},
							map[string]any{"label": "prod", "description": "Production env"},
						},
						"selection": map[string]any{"mode": "single"},
					},
				},
			})

		case "userInput/answer":
			sendResult(id, map[string]any{})
			sendNotif("userInput/settled", map[string]any{
				"sessionId":   sessionID,
				"userInputId": params["userInputId"],
			})
			summary := fmt.Sprintf("acked=%v,%v", approvalAcked, userInputAcked)
			sendNotif("item/completed", map[string]any{
				"sessionId": sessionID,
				"turnId":    activeTurnID,
				"item":      map[string]any{"itemId": "m-ui", "kind": "agentMessage", "revision": 1, "status": "completed", "turnId": activeTurnID, "text": summary},
			})
			sendNotif("turn/completed", map[string]any{
				"sessionId": sessionID,
				"turnId":    activeTurnID,
				"terminal":  "completed",
			})

		case "turn/steer":
			sendResult(id, map[string]any{"turnId": params["expectedTurnId"]})

		case "turn/interrupt":
			sendResult(id, map[string]any{})
			sendNotif("turn/completed", map[string]any{
				"sessionId": sessionID,
				"turnId":    params["turnId"],
				"terminal":  "cancelled",
			})
		}
	}
}

func makeFakeMuseBinary(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "muse")
	script := fmt.Sprintf("#!/bin/sh\nGO_WANT_MUSE_HELPER=1 exec %q -test.run=^TestMuseHelperProcess$ -- \"$@\"\n", exe)
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake muse script: %v", err)
	}
	return bin
}

func TestMakeEnvironmentAndLaunchFlags(t *testing.T) {
	// Strip META_API_KEY case-insensitively and always set MUSE_NO_AUTO_UPDATE=1
	for _, key := range []string{"META_API_KEY", "meta_api_key", "Meta_Api_Key"} {
		env := MakeEnvironment([]string{"PATH=/bin", key + "=leaked-secret", "KEEP=1"}, nil)
		m := envToMap(env)
		if _, exists := m[key]; exists {
			t.Fatalf("expected %s to be stripped from env", key)
		}
		if _, exists := m["META_API_KEY"]; exists {
			t.Fatalf("expected META_API_KEY to be absent")
		}
		if m["MUSE_NO_AUTO_UPDATE"] != "1" || m["KEEP"] != "1" {
			t.Fatalf("unexpected env map: %v", m)
		}
	}

	// Explicit instance override still wins
	env := MakeEnvironment([]string{"META_API_KEY=inherited"}, []string{"META_API_KEY=instance-override"})
	if envToMap(env)["META_API_KEY"] != "instance-override" {
		t.Fatalf("expected explicit instance META_API_KEY override to win")
	}

	// ServeArgs + PermissionProfile + ApprovalMode
	if !slices.Equal(ServeArgs(ServeOptions{RuntimeMode: domain.RuntimeModeFullAccess}), []string{"serve", "--trust-workspace", "--disable-sandbox"}) {
		t.Fatalf("unexpected full-access serve args")
	}
	if !slices.Equal(ServeArgs(ServeOptions{RuntimeMode: domain.RuntimeModeApprovalRequired}), []string{"serve", "--trust-workspace"}) {
		t.Fatalf("unexpected approval-required serve args")
	}
	if !slices.Equal(ServeArgs(ServeOptions{ReadOnly: true}), []string{"serve", "--disable-shell", "--disable-write", "--no-session-log"}) {
		t.Fatalf("unexpected read-only serve args")
	}
	if PermissionProfile(domain.RuntimeModeFullAccess) != ":unrestricted" || PermissionProfile(domain.RuntimeModeApprovalRequired) != ":ask-me" {
		t.Fatalf("unexpected permission profiles")
	}
	if ApprovalMode(domain.RuntimeModeFullAccess) != "allowAll" || ApprovalMode(domain.RuntimeModeApprovalRequired) != "promptUnmatched" {
		t.Fatalf("unexpected approval modes")
	}
}

func TestCapabilities(t *testing.T) {
	caps := NewAdapter(Config{}).Capabilities()
	if caps.RuntimePolicy.Enforcement != domain.RuntimePolicyNative {
		t.Fatalf("expected native enforcement, got %s", caps.RuntimePolicy.Enforcement)
	}
	if caps.Threads.CanRollbackThread || caps.Threads.CanForkThread || caps.Checkpointing.ProviderCanRollbackConversation {
		t.Fatalf("expected rollback and fork to be unsupported")
	}
	if !caps.SupportsRuntimeMode(domain.RuntimeModeApprovalRequired) || !caps.SupportsRuntimeMode(domain.RuntimeModeFullAccess) || caps.SupportsRuntimeMode(domain.RuntimeModeAutoAcceptEdits) {
		t.Fatalf("unexpected supported runtime modes: %v", caps.RuntimePolicy.SupportedRuntimeModes)
	}
	if caps.SupportsInteractionMode(domain.InteractionModePlan) {
		t.Fatalf("Muse must not advertise Plan interaction mode")
	}
	if !caps.Approvals.ApprovalsCanOriginateFromSubagent || !caps.Planning.EmitsTodoList || !caps.Planning.SupportsStructuredQuestions {
		t.Fatalf("unexpected approval/planning caps: %+v %+v", caps.Approvals, caps.Planning)
	}
	if caps.Identity.NativeThreadIDs != domain.NativeRefStrong || caps.Identity.NativeTurnIDs != domain.NativeRefStrong ||
		caps.Identity.NativeItemIDs != domain.NativeRefStrong || caps.Identity.NativeRequestIDs != domain.NativeRefStrong {
		t.Fatalf("expected all identity refs strong: %+v", caps.Identity)
	}
}

func TestProbeCatalogFilteringAndSchemaReject(t *testing.T) {
	bin := makeFakeMuseBinary(t)
	tmp := t.TempDir()
	recordFile := filepath.Join(tmp, "probe-rec.json")
	wireLog := filepath.Join(tmp, "probe-wire.jsonl")

	// Set inherited META_API_KEY to verify probe strips it!
	t.Setenv("META_API_KEY", "must-be-stripped")

	adapter := NewAdapter(Config{
		Binary: bin,
		Env: []string{
			"MUSE_FAKE_VERSION=1.4.6-R2",
			"MUSE_FAKE_RECORD_FILE=" + recordFile,
			"MUSE_FAKE_WIRE_LOG=" + wireLog,
		},
	})
	res := adapter.Probe(context.Background())
	if !res.Installed || !res.Available || res.Version != "1.4.6-R2" {
		t.Fatalf("unexpected probe result: %+v", res)
	}
	// Strict providerId == "meta" filters out non-meta model
	if len(res.Models) != 1 || res.Models[0].ID != "muse-spark-1.3" || res.Models[0].DisplayName != "Muse Spark 1.3" {
		t.Fatalf("expected only meta model muse-spark-1.3, got %+v", res.Models)
	}
	if len(res.Models[0].Options) != 1 || res.Models[0].Options[0].ID != "reasoningEffort" {
		t.Fatalf("expected reasoningEffort option, got %+v", res.Models[0].Options)
	}

	// Verify env stripping and literal clientInfo on probe wire
	rawRec, _ := os.ReadFile(recordFile)
	var rec struct {
		Args       []string `json:"args"`
		MetaAPIKey string   `json:"metaApiKey"`
		NoAutoUpd  string   `json:"noAutoUpd"`
	}
	_ = json.Unmarshal(rawRec, &rec)
	if rec.MetaAPIKey != "" || rec.NoAutoUpd != "1" {
		t.Fatalf("env invariant violated: %+v", rec)
	}
	if !slices.Contains(rec.Args, "--disable-shell") || !slices.Contains(rec.Args, "--no-session-log") {
		t.Fatalf("unexpected read-only probe args: %v", rec.Args)
	}
	wireBytes, _ := os.ReadFile(wireLog)
	if !strings.Contains(string(wireBytes), `"name":"t3_code"`) || !strings.Contains(string(wireBytes), `"title":"T3 Code"`) || !strings.Contains(string(wireBytes), `"version":"1"`) {
		t.Fatalf("expected literal clientInfo in initialize wire:\n%s", string(wireBytes))
	}

	// Reject unsupported schema version != 1
	badSchema := NewAdapter(Config{
		Binary: bin,
		Env:    []string{"MUSE_FAKE_BAD_SCHEMA=1"},
	})
	if _, err := badSchema.OpenSession(context.Background(), provider.OpenSessionInput{
		ThreadID:      "thr-bad",
		RuntimePolicy: provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: domain.InteractionModeDefault, Cwd: tmp},
	}); err == nil || !strings.Contains(err.Error(), "unsupported protocol envelope version") {
		t.Fatalf("expected schema version rejection, got %v", err)
	}

	// Missing binary launcher stderr message
	missingAdapter := NewAdapter(Config{
		Binary: bin,
		Env:    []string{"MUSE_FAKE_MISSING_BINARY=1"},
	})
	missingProbe := missingAdapter.Probe(context.Background())
	if missingProbe.Available || !strings.Contains(missingProbe.Detail, "Run `muse --version`") {
		t.Fatalf("expected missing launcher binary message, got %+v", missingProbe)
	}

	// Non-meta root catalog rejected
	badCatalog := NewAdapter(Config{
		Binary: bin,
		Env:    []string{"MUSE_FAKE_BAD_CATALOG_PROVIDER=1"},
	})
	if _, err := badCatalog.DiscoverModels(context.Background()); err == nil {
		t.Fatalf("expected non-meta catalog providerId to be rejected")
	}
}

func TestSessionLifecycleMCPStreamingCompactSnapshotAndErrors(t *testing.T) {
	bin := makeFakeMuseBinary(t)
	tmp := t.TempDir()
	wireLog := filepath.Join(tmp, "live-wire.jsonl")
	imgFile := filepath.Join(tmp, "shot.png")
	if err := os.WriteFile(imgFile, []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}, 0o600); err != nil {
		t.Fatalf("write png: %v", err)
	}

	adapter := NewAdapter(Config{
		Binary:        bin,
		FlushInterval: 10 * time.Millisecond,
		Env:           []string{"MUSE_FAKE_WIRE_LOG=" + wireLog},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Reject Plan mode
	if _, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:      "thr-plan",
		RuntimePolicy: provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, InteractionMode: domain.InteractionModePlan, Cwd: tmp},
	}); err == nil {
		t.Fatalf("expected Plan mode to be rejected")
	}

	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:          "thr-1",
		ProviderSessionID: "msess-1",
		ModelSelection:    domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "muse-spark-1.3"},
		RuntimePolicy:     provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, InteractionMode: domain.InteractionModeDefault, Cwd: tmp},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close(context.Background())

	pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID:       "thr-1",
		ModelSelection: domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "muse-spark-1.3"},
		RuntimePolicy:  provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, InteractionMode: domain.InteractionModeDefault, Cwd: tmp},
		Tools:          &provider.ToolServer{URL: "http://127.0.0.1:7777/mcp", Token: "tok-abc"},
	})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}

	// Rollback & Fork explicitly unsupported
	if _, err := sess.RollbackThread(ctx, provider.RollbackThreadInput{ProviderThread: pt}); !errors.Is(err, provider.ErrRollbackUnsupported) {
		t.Fatalf("expected ErrRollbackUnsupported, got %v", err)
	}
	if _, err := sess.ForkThread(ctx, provider.ForkThreadInput{SourceProviderThread: pt}); !errors.Is(err, provider.ErrForkUnsupported) {
		t.Fatalf("expected ErrForkUnsupported, got %v", err)
	}

	// Start turn with model switch, reasoningEffort, and image attachment
	if err := sess.StartTurn(ctx, provider.StartTurnInput{
		AppThread:           domain.AppThread{ID: "thr-1", Title: "Muse Demo"},
		ThreadID:            "thr-1",
		RunID:               "run-1",
		RunOrdinal:          1,
		ProviderTurnOrdinal: 1,
		AttemptID:           "att-1",
		RootNodeID:          "node-1",
		ProviderThread:      pt,
		Message: provider.TurnMessage{
			MessageID: "m1",
			Text:      "Say hello",
			Attachments: []domain.ChatAttachment{
				{Kind: domain.AttachmentKindImage, Name: "shot.png", Path: imgFile, MimeType: "image/jpeg"},
			},
		},
		ModelSelection: domain.ModelSelection{
			InstanceID: adapter.InstanceID(),
			Model:      "muse-spark-2.0",
			Options:    map[string]any{"reasoningEffort": "max"},
		},
		RuntimePolicy: provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, InteractionMode: domain.InteractionModeDefault, Cwd: tmp},
	}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	var sawTodo, sawUsage, sawFinalMsg bool
	var sawStale, sawHousekeeping bool
	for {
		select {
		case ev := <-sess.Events():
			switch ev.Type {
			case provider.EventPlanUpdated:
				if ev.Plan != nil && ev.Plan.Kind == domain.PlanKindTodoList && len(ev.Plan.Steps) == 2 {
					sawTodo = true
				}
			case provider.EventTokenUsageUpdated:
				if ev.TokenUsage != nil && ev.TokenUsage.UsedTokens == 2400 {
					sawUsage = true
				}
			case provider.EventMessageUpdated:
				if ev.Message != nil {
					if strings.Contains(ev.Message.Text, "STALE") {
						sawStale = true
					}
					if !ev.Message.Streaming && ev.Message.Text == "Hello Muse!" {
						sawFinalMsg = true
					}
				}
			case provider.EventTurnItemUpdated:
				if ev.TurnItem != nil && (ev.TurnItem.ToolName == "write_todos" || ev.TurnItem.Title == "reminderChild") {
					sawHousekeeping = true
				}
			case provider.EventTurnTerminal:
				if ev.TerminalStatus != domain.RunStatusCompleted {
					t.Fatalf("expected completed terminal status, got %s (%+v)", ev.TerminalStatus, ev.Failure)
				}
				goto turnDone
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for Muse turn")
		}
	}
turnDone:
	if !sawTodo || !sawUsage || !sawFinalMsg || sawStale || sawHousekeeping {
		t.Fatalf("unexpected streaming assertions: todo=%v usage=%v final=%v stale=%v housekeeping=%v",
			sawTodo, sawUsage, sawFinalMsg, sawStale, sawHousekeeping)
	}

	// ReadThreadSnapshot calls session/read with excludeItems: false
	snap, err := sess.ReadThreadSnapshot(ctx, pt)
	if err != nil {
		t.Fatalf("ReadThreadSnapshot: %v", err)
	}
	if len(snap.Messages) != 2 || snap.Messages[0].Text != "Hi Muse" || snap.Messages[1].Text != "Hi there" {
		t.Fatalf("unexpected snapshot: %+v", snap.Messages)
	}

	// /compact triggers session/compact and settles on item/completed kind=compaction
	if err := sess.StartTurn(ctx, provider.StartTurnInput{
		AppThread:           domain.AppThread{ID: "thr-1", Title: "Muse Demo"},
		ThreadID:            "thr-1",
		RunID:               "run-c",
		RunOrdinal:          2,
		ProviderTurnOrdinal: 2,
		AttemptID:           "att-c",
		RootNodeID:          "node-c",
		ProviderThread:      pt,
		Message:             provider.TurnMessage{MessageID: "mc", Text: "/compact"},
		ModelSelection:      domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "muse-spark-2.0"},
		RuntimePolicy:       provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, InteractionMode: domain.InteractionModeDefault, Cwd: tmp},
	}); err != nil {
		t.Fatalf("StartTurn(/compact): %v", err)
	}
	for {
		select {
		case ev := <-sess.Events():
			if ev.Type == provider.EventTurnTerminal {
				if ev.TerminalStatus != domain.RunStatusCompleted {
					t.Fatalf("expected completed compact, got %s", ev.TerminalStatus)
				}
				goto compactDone
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for compact")
		}
	}
compactDone:

	wireBytes, _ := os.ReadFile(wireLog)
	wireStr := string(wireBytes)
	for _, needle := range []string{
		`"requestedCapabilities":["sessionMcp"]`,
		`"t3-code"`,
		`"transport":"streamableHttp"`,
		`"mode":"optional"`,
		`"providerId":"meta"`,
		`"permissionProfile":":unrestricted"`,
		`"approvalMode":"allowAll"`,
		`"method":"session/setModel"`,
		`"ifBusy":"queue"`,
		`"mediaType":"image/png"`,
		`"reasoningEffort":"max"`,
		`"method":"session/compact"`,
		`"method":"session/read"`,
		`"excludeItems":false`,
	} {
		if !strings.Contains(wireStr, needle) {
			t.Fatalf("wire log missing %s\nfull log:\n%s", needle, wireStr)
		}
	}
}

func TestApprovalsQuestionsServerRequestAckAndChildAutoApprove(t *testing.T) {
	bin := makeFakeMuseBinary(t)
	tmp := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Part 1: interactive approval + question + >500 char validation + immediate {} server-request ack
	adapter := NewAdapter(Config{
		Binary: bin,
		Env:    []string{"MUSE_FAKE_SCENARIO=approvals_and_questions"},
	})
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:          "thr-aq",
		ProviderSessionID: "msess-aq",
		ModelSelection:    domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "muse-spark-1.3"},
		RuntimePolicy:     provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: domain.InteractionModeDefault, Cwd: tmp},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close(context.Background())

	pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID:       "thr-aq",
		ModelSelection: domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "muse-spark-1.3"},
		RuntimePolicy:  provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: domain.InteractionModeDefault, Cwd: tmp},
	})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}

	if err := sess.StartTurn(ctx, provider.StartTurnInput{
		AppThread:           domain.AppThread{ID: "thr-aq", Title: "AQ"},
		ThreadID:            "thr-aq",
		RunID:               "run-aq",
		RunOrdinal:          1,
		ProviderTurnOrdinal: 1,
		AttemptID:           "att-aq",
		RootNodeID:          "node-aq",
		ProviderThread:      pt,
		Message:             provider.TurnMessage{MessageID: "m-aq", Text: "Run"},
		ModelSelection:      domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "muse-spark-1.3"},
		RuntimePolicy:       provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: domain.InteractionModeDefault, Cwd: tmp},
	}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	var finalText string
	for {
		select {
		case ev := <-sess.Events():
			if ev.Type == provider.EventRuntimeRequestUpdate && ev.RuntimeRequest != nil && ev.RuntimeRequest.Status == domain.RuntimeRequestPending {
				req := ev.RuntimeRequest
				if req.Kind == domain.RequestKindCommand {
					dec := domain.ApprovalAccept
					if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{
						RequestID: req.ID,
						Decision:  &dec,
					}); err != nil {
						t.Fatalf("RespondToRuntimeRequest(approval): %v", err)
					}
				} else if req.Kind == domain.RequestKindUserInput {
					// Custom text > 500 chars must be rejected
					tooLong := strings.Repeat("x", 501)
					if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{
						RequestID: req.ID,
						Answers:   domain.UserInputAnswers{"q1": tooLong},
					}); err == nil {
						t.Fatalf("expected >500 char custom answer to fail")
					}
					if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{
						RequestID: req.ID,
						Answers:   domain.UserInputAnswers{"q1": "prod"},
					}); err != nil {
						t.Fatalf("RespondToRuntimeRequest(question): %v", err)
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
				goto aqDone
			}
		case <-ctx.Done():
			t.Fatalf("timed out in approval/question flow")
		}
	}
aqDone:
	if finalText != "acked=true,true" {
		t.Fatalf("expected both approval/request and userInput/request immediate {} acks, got %q", finalText)
	}

	// Part 2: workflow child subagentOrigin approval auto-accepted in full-access without showing card
	childWire := filepath.Join(tmp, "child-wire.jsonl")
	childAdapter := NewAdapter(Config{
		Binary: bin,
		Env: []string{
			"MUSE_FAKE_SCENARIO=child_auto_approve",
			"MUSE_FAKE_WIRE_LOG=" + childWire,
		},
	})
	childSess, err := childAdapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:          "thr-child",
		ProviderSessionID: "msess-child",
		ModelSelection:    domain.ModelSelection{InstanceID: childAdapter.InstanceID(), Model: "muse-spark-1.3"},
		RuntimePolicy:     provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, InteractionMode: domain.InteractionModeDefault, Cwd: tmp},
	})
	if err != nil {
		t.Fatalf("OpenSession(child): %v", err)
	}
	defer childSess.Close(context.Background())

	childPT, err := childSess.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID:       "thr-child",
		ModelSelection: domain.ModelSelection{InstanceID: childAdapter.InstanceID(), Model: "muse-spark-1.3"},
		RuntimePolicy:  provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, InteractionMode: domain.InteractionModeDefault, Cwd: tmp},
	})
	if err != nil {
		t.Fatalf("EnsureThread(child): %v", err)
	}
	if err := childSess.StartTurn(ctx, provider.StartTurnInput{
		AppThread:           domain.AppThread{ID: "thr-child", Title: "Child"},
		ThreadID:            "thr-child",
		RunID:               "run-child",
		RunOrdinal:          1,
		ProviderTurnOrdinal: 1,
		AttemptID:           "att-child",
		RootNodeID:          "node-child",
		ProviderThread:      childPT,
		Message:             provider.TurnMessage{MessageID: "mc1", Text: "Run workflow"},
		ModelSelection:      domain.ModelSelection{InstanceID: childAdapter.InstanceID(), Model: "muse-spark-1.3"},
		RuntimePolicy:       provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, InteractionMode: domain.InteractionModeDefault, Cwd: tmp},
	}); err != nil {
		t.Fatalf("StartTurn(child): %v", err)
	}
	for {
		select {
		case ev := <-childSess.Events():
			if ev.Type == provider.EventRuntimeRequestUpdate && ev.RuntimeRequest != nil && ev.RuntimeRequest.Status == domain.RuntimeRequestPending {
				t.Fatalf("workflow child approval should be auto-accepted in full-access without showing pending card")
			}
			if ev.Type == provider.EventTurnTerminal {
				goto childDone
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for child auto-approve turn")
		}
	}
childDone:
	childWireBytes, _ := os.ReadFile(childWire)
	if !strings.Contains(string(childWireBytes), `"method":"approval/decide"`) || !strings.Contains(string(childWireBytes), `"choiceId":"c-child-allow"`) {
		t.Fatalf("expected auto approval/decide for child approval:\n%s", string(childWireBytes))
	}
}

func TestResumeSteerInterruptAndUsageLimit(t *testing.T) {
	bin := makeFakeMuseBinary(t)
	tmp := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Resume notFound maps to ErrNativeThreadUnavailable
	nfAdapter := NewAdapter(Config{
		Binary: bin,
		Env:    []string{"MUSE_FAKE_SCENARIO=resume_not_found"},
	})
	nfSess, err := nfAdapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:          "thr-nf",
		ProviderSessionID: "msess-nf",
		ModelSelection:    domain.ModelSelection{InstanceID: nfAdapter.InstanceID(), Model: "muse-spark-1.3"},
		RuntimePolicy:     provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: domain.InteractionModeDefault, Cwd: tmp},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer nfSess.Close(context.Background())

	_, err = nfSess.ResumeThread(ctx, provider.ResumeThreadInput{
		ProviderThread: domain.ProviderThread{
			ID:                 "pt-nf",
			Driver:             DriverKind,
			ProviderInstanceID: nfAdapter.InstanceID(),
			NativeThreadRef:    strongRef("missing-session"),
		},
	})
	if !errors.Is(err, provider.ErrNativeThreadUnavailable) {
		t.Fatalf("expected ErrNativeThreadUnavailable on sessionNotFound, got %v", err)
	}

	// Steer + Interrupt + Resume with excludeItems: true + session/setApprovalMode
	wireLog := filepath.Join(tmp, "si-wire.jsonl")
	siAdapter := NewAdapter(Config{
		Binary: bin,
		Env: []string{
			"MUSE_FAKE_SCENARIO=steer_and_interrupt",
			"MUSE_FAKE_WIRE_LOG=" + wireLog,
		},
	})
	siSess, err := siAdapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:          "thr-si",
		ProviderSessionID: "msess-si",
		ModelSelection:    domain.ModelSelection{InstanceID: siAdapter.InstanceID(), Model: "muse-spark-1.3"},
		RuntimePolicy:     provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: domain.InteractionModeDefault, Cwd: tmp},
	})
	if err != nil {
		t.Fatalf("OpenSession(si): %v", err)
	}
	defer siSess.Close(context.Background())

	pt, err := siSess.ResumeThread(ctx, provider.ResumeThreadInput{
		ThreadID: "thr-si",
		ProviderThread: domain.ProviderThread{
			ID:                 "pt-si",
			Driver:             DriverKind,
			ProviderInstanceID: siAdapter.InstanceID(),
			NativeThreadRef:    strongRef("resumed-sess-1"),
		},
	})
	if err != nil {
		t.Fatalf("ResumeThread(si): %v", err)
	}
	if err := siSess.StartTurn(ctx, provider.StartTurnInput{
		AppThread:           domain.AppThread{ID: "thr-si", Title: "SI"},
		ThreadID:            "thr-si",
		RunID:               "run-si",
		RunOrdinal:          1,
		ProviderTurnOrdinal: 1,
		AttemptID:           "att-si",
		RootNodeID:          "node-si",
		ProviderThread:      pt,
		Message:             provider.TurnMessage{MessageID: "m-si", Text: "start"},
		ModelSelection:      domain.ModelSelection{InstanceID: siAdapter.InstanceID(), Model: "muse-spark-1.3"},
		RuntimePolicy:       provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: domain.InteractionModeDefault, Cwd: tmp},
	}); err != nil {
		t.Fatalf("StartTurn(si): %v", err)
	}

	var activeTurnID domain.ProviderTurnID
	for activeTurnID == "" {
		select {
		case ev := <-siSess.Events():
			if ev.Type == provider.EventTurnStarted && ev.ProviderTurnID != nil {
				activeTurnID = *ev.ProviderTurnID
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for turn start")
		}
	}

	if err := siSess.SteerTurn(ctx, provider.SteerTurnInput{
		ThreadID:       "thr-si",
		RunID:          "run-si",
		ProviderThread: pt,
		ProviderTurnID: activeTurnID,
		Message:        provider.TurnMessage{MessageID: "m-steer", Text: "pivot"},
	}); err != nil {
		t.Fatalf("SteerTurn: %v", err)
	}
	if err := siSess.InterruptTurn(ctx, provider.InterruptTurnInput{
		ProviderThread: pt,
		ProviderTurnID: activeTurnID,
	}); err != nil {
		t.Fatalf("InterruptTurn: %v", err)
	}

	wireBytes, _ := os.ReadFile(wireLog)
	wireStr := string(wireBytes)
	for _, needle := range []string{
		`"method":"session/resume"`,
		`"excludeItems":true`,
		`"permissionProfile":":ask-me"`,
		`"method":"session/setApprovalMode"`,
		`"mode":"promptUnmatched"`,
		`"method":"turn/steer"`,
		`"method":"turn/interrupt"`,
	} {
		if !strings.Contains(wireStr, needle) {
			t.Fatalf("wire log missing %s\nfull log:\n%s", needle, wireStr)
		}
	}

	// Usage limit 429 classification with ResetAt
	ulAdapter := NewAdapter(Config{
		Binary: bin,
		Env:    []string{"MUSE_FAKE_SCENARIO=usage_limit_429"},
	})
	ulSess, err := ulAdapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:          "thr-ul",
		ProviderSessionID: "msess-ul",
		ModelSelection:    domain.ModelSelection{InstanceID: ulAdapter.InstanceID(), Model: "muse-spark-1.3"},
		RuntimePolicy:     provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, InteractionMode: domain.InteractionModeDefault, Cwd: tmp},
	})
	if err != nil {
		t.Fatalf("OpenSession(ul): %v", err)
	}
	defer ulSess.Close(context.Background())

	ulPT, err := ulSess.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID:       "thr-ul",
		ModelSelection: domain.ModelSelection{InstanceID: ulAdapter.InstanceID(), Model: "muse-spark-1.3"},
		RuntimePolicy:  provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, InteractionMode: domain.InteractionModeDefault, Cwd: tmp},
	})
	if err != nil {
		t.Fatalf("EnsureThread(ul): %v", err)
	}
	if err := ulSess.StartTurn(ctx, provider.StartTurnInput{
		AppThread:           domain.AppThread{ID: "thr-ul", Title: "UL"},
		ThreadID:            "thr-ul",
		RunID:               "run-ul",
		RunOrdinal:          1,
		ProviderTurnOrdinal: 1,
		AttemptID:           "att-ul",
		RootNodeID:          "node-ul",
		ProviderThread:      ulPT,
		Message:             provider.TurnMessage{MessageID: "m-ul", Text: "go"},
		ModelSelection:      domain.ModelSelection{InstanceID: ulAdapter.InstanceID(), Model: "muse-spark-1.3"},
		RuntimePolicy:       provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, InteractionMode: domain.InteractionModeDefault, Cwd: tmp},
	}); err != nil {
		t.Fatalf("StartTurn(ul): %v", err)
	}
	for {
		select {
		case ev := <-ulSess.Events():
			if ev.Type == provider.EventTurnTerminal {
				if ev.Failure == nil || ev.Failure.Class != domain.FailureClassUsageLimit || ev.Failure.ResetAt == nil {
					t.Fatalf("expected usage_limit failure with ResetAt, got %+v", ev.Failure)
				}
				return
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for usage_limit terminal")
		}
	}
}

func envToMap(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, e := range env {
		if eq := strings.IndexByte(e, '='); eq > 0 {
			out[e[:eq]] = e[eq+1:]
		}
	}
	return out
}
