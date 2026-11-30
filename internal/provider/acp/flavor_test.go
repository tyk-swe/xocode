package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

func TestFlavorHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_ACP_FLAVOR_HELPER") != "1" {
		return
	}
	runFlavorFakeAgent(os.Getenv("ACP_FLAVOR_SCENARIO"))
	os.Exit(0)
}

func runFlavorFakeAgent(scenario string) {
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	var outMu sync.Mutex
	send := func(msg RPCMessage) {
		b, _ := json.Marshal(msg)
		outMu.Lock()
		_, _ = os.Stdout.Write(append(b, '\n'))
		outMu.Unlock()
	}

	var authSeen string
	var initPayload map[string]any
	var sessionMeta map[string]any
	var setOptionOrder []string
	var activePromptMu sync.Mutex
	var promptCount int
	var firstPromptDone chan struct{}
	var cancelSeenMeta map[string]any
	pendingResps := make(map[string]chan RPCMessage)
	var pendingMu sync.Mutex

	callClient := func(id string, method string, params any) RPCMessage {
		rawID, _ := json.Marshal(id)
		rawParams, _ := json.Marshal(params)
		ch := make(chan RPCMessage, 1)
		pendingMu.Lock()
		pendingResps[canonicalIDKey(rawID)] = ch
		pendingMu.Unlock()
		send(RPCMessage{JSONRPC: JSONRPCVersion, ID: rawID, Method: method, Params: rawParams})
		return <-ch
	}

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var msg RPCMessage
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}

		if msg.Method == "" && len(msg.ID) > 0 {
			key := canonicalIDKey(msg.ID)
			pendingMu.Lock()
			ch, ok := pendingResps[key]
			delete(pendingResps, key)
			pendingMu.Unlock()
			if ok {
				ch <- msg
			}
			continue
		}

		switch msg.Method {
		case MethodInitialize:
			_ = json.Unmarshal(msg.Params, &initPayload)
			version := "1.5.12"
			if scenario == "broken_version" {
				version = "1.4.0"
			}
			var res any
			if scenario == "v2_full" {
				res = map[string]any{
					"protocolVersion": 2,
					"info":            map[string]any{"name": "fake-v2-flavor", "version": version},
					"capabilities": map[string]any{
						"session": map[string]any{
							"prompt": map[string]any{"image": map[string]any{}},
							"mcp":    map[string]any{"http": map[string]any{}, "stdio": map[string]any{}},
							"fork":   map[string]any{},
						},
					},
					"authMethods": []map[string]any{
						{"methodId": "oauth-vertex", "name": "Vertex OAuth", "type": "agent"},
					},
				}
			} else {
				res = map[string]any{
					"protocolVersion": 1,
					"agentInfo":       map[string]any{"name": "fake-v1-flavor", "version": version},
					"agentCapabilities": map[string]any{
						"loadSession": true,
					},
					"authMethods": []map[string]any{
						{"id": "cli-auth", "name": "CLI Auth"},
					},
				}
			}
			raw, _ := json.Marshal(res)
			send(RPCMessage{JSONRPC: JSONRPCVersion, ID: msg.ID, Result: raw})

		case MethodAuthenticate:
			var req AuthenticateRequest
			_ = json.Unmarshal(msg.Params, &req)
			authSeen = req.MethodID
			send(RPCMessage{JSONRPC: JSONRPCVersion, ID: msg.ID, Result: json.RawMessage(`{}`)})

		case MethodSessionNew:
			var req NewSessionRequest
			_ = json.Unmarshal(msg.Params, &req)
			sessionMeta = req.Meta
			sessID := fmt.Sprintf("sess-%d-%d", os.Getpid(), time.Now().UnixNano())
			res := map[string]any{
				"sessionId": sessID,
				"configOptions": []map[string]any{
					{
						"configId":     "provider",
						"name":         "Provider",
						"type":         "select",
						"currentValue": "p1",
						"options": []map[string]any{
							{"value": "p1", "name": "P1"},
							{"value": "p2", "name": "P2"},
						},
					},
					{
						"configId":     "model",
						"name":         "Model",
						"category":     "model",
						"type":         "select",
						"currentValue": "m1",
						"options": []map[string]any{
							{"value": "m1", "name": "M1"},
							{"value": "m2", "name": "M2"},
						},
					},
				},
			}
			raw, _ := json.Marshal(res)
			send(RPCMessage{JSONRPC: JSONRPCVersion, ID: msg.ID, Result: raw})

		case MethodSessionResume, MethodSessionLoad:
			if scenario == "replay_idle" {
				go func() {
					upd, _ := json.Marshal(map[string]any{
						"sessionId": "sess-replay",
						"update": map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content":       map[string]any{"type": "text", "text": "replayed"},
						},
					})
					send(RPCMessage{JSONRPC: JSONRPCVersion, Method: MethodSessionUpdate, Params: upd})
				}()
				continue
			}
			res, _ := json.Marshal(map[string]any{})
			send(RPCMessage{JSONRPC: JSONRPCVersion, ID: msg.ID, Result: res})

		case MethodSessionSetConfigOption:
			var req SetSessionConfigOptionRequest
			_ = json.Unmarshal(msg.Params, &req)
			setOptionOrder = append(setOptionOrder, fmt.Sprintf("%s=%v", req.ConfigID, req.Value))
			send(RPCMessage{JSONRPC: JSONRPCVersion, ID: msg.ID, Result: json.RawMessage(`{}`)})

		case MethodSessionCancel:
			var req CancelNotification
			_ = json.Unmarshal(msg.Params, &req)
			cancelSeenMeta = req.Meta

		case MethodSessionPrompt:
			var req PromptRequest
			_ = json.Unmarshal(msg.Params, &req)
			text := ""
			if len(req.Prompt) > 0 {
				text = req.Prompt[0].Text
			}

			go func(id json.RawMessage, sessionID, promptText string) {
				switch promptText {
				case "inspect_state":
					summary := map[string]any{
						"auth":           authSeen,
						"initProto":      initPayload["protocolVersion"],
						"initInfo":       initPayload["info"],
						"initClientInfo": initPayload["clientInfo"],
						"initMeta":       initPayload["_meta"],
						"sessionMeta":    sessionMeta,
						"setOptionOrder": setOptionOrder,
						"inheritedEnv":   os.Getenv("ACP_SHOULD_BE_SCRUBBED"),
						"customEnv":      os.Getenv("ACP_EXPLICIT_VAR"),
					}
					b, _ := json.Marshal(summary)
					upd, _ := json.Marshal(map[string]any{
						"sessionId": sessionID,
						"update": map[string]any{
							"sessionUpdate": "agent_message",
							"content":       []map[string]any{{"type": "text", "text": string(b)}},
						},
					})
					send(RPCMessage{JSONRPC: JSONRPCVersion, Method: MethodSessionUpdate, Params: upd})
					res, _ := json.Marshal(PromptResponse{StopReason: StopReasonEndTurn})
					send(RPCMessage{JSONRPC: JSONRPCVersion, ID: id, Result: res})

				case "steer_prompt":
					activePromptMu.Lock()
					promptCount++
					n := promptCount
					if n == 1 {
						firstPromptDone = make(chan struct{})
						ch := firstPromptDone
						activePromptMu.Unlock()
						upd, _ := json.Marshal(map[string]any{
							"sessionId": sessionID,
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]any{"type": "text", "text": "part1-"},
							},
						})
						send(RPCMessage{JSONRPC: JSONRPCVersion, Method: MethodSessionUpdate, Params: upd})
						<-ch
						res, _ := json.Marshal(PromptResponse{
							StopReason: StopReasonEndTurn,
							Usage:      &Usage{TotalTokens: 10, InputTokens: 6, OutputTokens: 4},
						})
						send(RPCMessage{JSONRPC: JSONRPCVersion, ID: id, Result: res})
						return
					}
					ch := firstPromptDone
					activePromptMu.Unlock()
					close(ch)
					time.Sleep(20 * time.Millisecond)
					upd, _ := json.Marshal(map[string]any{
						"sessionId": sessionID,
						"update": map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content":       map[string]any{"type": "text", "text": "part2"},
						},
					})
					send(RPCMessage{JSONRPC: JSONRPCVersion, Method: MethodSessionUpdate, Params: upd})
					res, _ := json.Marshal(PromptResponse{
						StopReason: StopReasonEndTurn,
						Usage:      &Usage{TotalTokens: 20, InputTokens: 12, OutputTokens: 8},
					})
					send(RPCMessage{JSONRPC: JSONRPCVersion, ID: id, Result: res})

				case "elicit_and_ext":
					elicResp := callClient("elicit-1", MethodSessionElicitation, map[string]any{
						"sessionId":     sessionID,
						"elicitationId": "el-1",
						"mode":          "form",
						"message":       "Pick target",
						"requestedSchema": map[string]any{
							"type":     "object",
							"required": []string{"env"},
							"properties": map[string]any{
								"env": map[string]any{
									"type":        "string",
									"title":       "Environment",
									"description": "Target env",
									"enum":        []string{"dev", "prod"},
								},
							},
						},
					})
					extResp := callClient("ext-1", "x.ai/ask_user_question", map[string]any{"question": "Proceed?"})
					extNotif, _ := json.Marshal(map[string]any{"phase": "done"})
					send(RPCMessage{JSONRPC: JSONRPCVersion, Method: "_kiro/status", Params: extNotif})

					upd, _ := json.Marshal(map[string]any{
						"sessionId": sessionID,
						"update": map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content": map[string]any{
								"type": "text",
								"text": fmt.Sprintf("elic=%s ext=%s", string(elicResp.Result), string(extResp.Result)),
							},
						},
					})
					send(RPCMessage{JSONRPC: JSONRPCVersion, Method: MethodSessionUpdate, Params: upd})
					res, _ := json.Marshal(PromptResponse{StopReason: StopReasonEndTurn})
					send(RPCMessage{JSONRPC: JSONRPCVersion, ID: id, Result: res})

				case "hang_cancel":
					time.Sleep(5 * time.Second)
					res, _ := json.Marshal(PromptResponse{StopReason: StopReasonCancelled, Meta: cancelSeenMeta})
					send(RPCMessage{JSONRPC: JSONRPCVersion, ID: id, Result: res})

				default:
					res, _ := json.Marshal(PromptResponse{StopReason: StopReasonEndTurn})
					send(RPCMessage{JSONRPC: JSONRPCVersion, ID: id, Result: res})
				}
			}(append(json.RawMessage(nil), msg.ID...), req.SessionID, text)
		}
	}
}

func TestFlavorV2HandshakeAuthScrubbedEnvAndOrdering(t *testing.T) {
	t.Setenv("ACP_SHOULD_BE_SCRUBBED", "leak-value")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	extendFalse := false
	adapter := NewFlavorAdapter(Config{
		InstanceID:  "fx-test",
		DisplayName: "FX Flavor",
		Command:     os.Args[0],
	}, Flavor{
		DriverKind:     domain.DriverFx,
		InitializeMeta: map[string]any{"origin": "xocode-v2"},
		ClientCapabilities: &ClientCapabilities{
			Elicitation: &ClientElicitationCapabilities{Form: map[string]any{}},
			Meta:        map[string]any{"fx/test": true},
		},
		BuildSpawnSpec: func(_ context.Context, cfg Config, _ provider.OpenSessionInput) (ProcessSpec, error) {
			return ProcessSpec{
				Command:   cfg.Command,
				Args:      []string{"-test.run=^TestFlavorHelperProcess$"},
				ExtendEnv: &extendFalse,
				Env: map[string]string{
					"GO_WANT_ACP_FLAVOR_HELPER": "1",
					"ACP_FLAVOR_SCENARIO":       "v2_full",
					"ACP_EXPLICIT_VAR":          "clean-only",
				},
			}, nil
		},
		AuthenticateEagerly: true,
		AuthMethod:          "oauth-vertex",
		BuildSessionMeta: func(_ *InitializeResponse, _ provider.RuntimePolicy, _ bool) map[string]any {
			return map[string]any{"fx.profileMcpServers": true}
		},
		ApplyModelSelection: func(ctx context.Context, s *Session, nativeSessionID string, sel domain.ModelSelection) error {
			if p, ok := sel.Options["provider"].(string); ok {
				if err := s.Client().SetConfigOption(ctx, nativeSessionID, "provider", p); err != nil {
					return err
				}
			}
			_, err := s.Client().SetModelWithOptions(ctx, nativeSessionID, sel.Model, true, true)
			return err
		},
		UseTextCoalescer:          true,
		TextDeltaCoalesceInterval: 10 * time.Millisecond,
	})

	if adapter.Driver() != domain.DriverFx {
		t.Fatalf("Driver() = %q, want fx", adapter.Driver())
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
	if sess.Client().ProtocolGeneration() != ProtocolVersionV2 {
		t.Fatalf("ProtocolGeneration = %d, want 2", sess.Client().ProtocolGeneration())
	}

	pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID:       threadID,
		ModelSelection: domain.ModelSelection{InstanceID: "fx-test", Model: "unlisted-model-x", Options: map[string]any{"provider": "p2"}},
		RuntimePolicy:  provider.RuntimePolicy{Cwd: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}
	if pt.Driver != domain.DriverFx {
		t.Fatalf("ProviderThread.Driver = %q, want fx", pt.Driver)
	}

	if err := sess.StartTurn(ctx, provider.StartTurnInput{
		ThreadID:            threadID,
		RunID:               domain.NewRunID(),
		RunOrdinal:          1,
		ProviderTurnOrdinal: 1,
		AttemptID:           domain.NewRunAttemptID(),
		RootNodeID:          domain.NewNodeID(),
		ProviderThread:      pt,
		Message:             provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "inspect_state"},
		ModelSelection:      domain.ModelSelection{InstanceID: "fx-test", Model: "unlisted-model-x", Options: map[string]any{"provider": "p2"}},
	}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	events := collectEventsUntil(t, sess.Events(), 5*time.Second, func(ev provider.ProviderEvent) bool {
		return ev.Type == provider.EventTurnTerminal
	})

	var msgText string
	for _, ev := range events {
		if ev.Type == provider.EventMessageUpdated && ev.Message != nil && !ev.Message.Streaming {
			msgText = ev.Message.Text
		}
	}
	var inspected struct {
		Auth           string         `json:"auth"`
		InitProto      float64        `json:"initProto"`
		InitInfo       Implementation `json:"initInfo"`
		InitClientInfo Implementation `json:"initClientInfo"`
		InitMeta       map[string]any `json:"initMeta"`
		SessionMeta    map[string]any `json:"sessionMeta"`
		SetOptionOrder []string       `json:"setOptionOrder"`
		InheritedEnv   string         `json:"inheritedEnv"`
		CustomEnv      string         `json:"customEnv"`
	}
	if err := json.Unmarshal([]byte(msgText), &inspected); err != nil {
		t.Fatalf("unmarshal inspected state (%q): %v", msgText, err)
	}
	if inspected.InitProto != 2 {
		t.Fatalf("expected protocolVersion 2, got %v", inspected.InitProto)
	}
	if inspected.InitInfo.Name != "t3-code" || inspected.InitInfo.Version != "0.0.0" {
		t.Fatalf("expected literal t3-code v0.0.0 info, got %+v", inspected.InitInfo)
	}
	if inspected.InitClientInfo.Name != "t3-code" || inspected.InitClientInfo.Version != "0.0.0" {
		t.Fatalf("expected literal t3-code v0.0.0 clientInfo, got %+v", inspected.InitClientInfo)
	}
	if inspected.InitMeta["origin"] != "xocode-v2" {
		t.Fatalf("expected initialize _meta, got %+v", inspected.InitMeta)
	}
	if inspected.Auth != "oauth-vertex" {
		t.Fatalf("expected eager auth method oauth-vertex, got %q", inspected.Auth)
	}
	if inspected.SessionMeta["fx.profileMcpServers"] != true {
		t.Fatalf("expected session _meta, got %+v", inspected.SessionMeta)
	}
	if len(inspected.SetOptionOrder) < 2 || inspected.SetOptionOrder[0] != "provider=p2" || inspected.SetOptionOrder[1] != "model=unlisted-model-x" {
		t.Fatalf("expected provider-before-model ordering, got %+v", inspected.SetOptionOrder)
	}
	if inspected.InheritedEnv != "" || inspected.CustomEnv != "clean-only" {
		t.Fatalf("expected scrubbed env, got inherited=%q custom=%q", inspected.InheritedEnv, inspected.CustomEnv)
	}
}

func TestFlavorHandshakeVersionGateRejectsBrokenVersion(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	adapter := NewFlavorAdapter(Config{
		InstanceID: "agy-gate",
		Command:    os.Args[0],
		Args:       []string{"-test.run=^TestFlavorHelperProcess$"},
		Env: map[string]string{
			"GO_WANT_ACP_FLAVOR_HELPER": "1",
			"ACP_FLAVOR_SCENARIO":       "broken_version",
		},
	}, Flavor{
		DriverKind:               domain.DriverAntigravity,
		ChecksVersionAtHandshake: true,
		OnInitializeResult: func(_ context.Context, resp *InitializeResponse) error {
			ver := ""
			if resp.AgentInfo != nil {
				ver = resp.AgentInfo.Version
			}
			adv := provider.ResolveCompatibility(domain.DriverAntigravity, ver)
			if err := provider.BrokenRuntimeError(domain.DriverAntigravity, "Antigravity", ver, adv, "Run agy update"); err != nil {
				return err
			}
			return nil
		},
	})

	if !adapter.ChecksVersionAtHandshake() {
		t.Fatal("expected ChecksVersionAtHandshake=true")
	}
	_, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:      domain.NewThreadID(),
		RuntimePolicy: provider.RuntimePolicy{Cwd: t.TempDir()},
	})
	if err == nil || !errors.Is(err, provider.ErrUnsupported) {
		t.Fatalf("expected handshake version gate refusal, got %v", err)
	}
}

func TestFlavorSteersWithPromptAndRollbackByFreshSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	adapter := NewFlavorAdapter(Config{
		InstanceID: "agy-steer",
		Command:    os.Args[0],
		Args:       []string{"-test.run=^TestFlavorHelperProcess$"},
		Env: map[string]string{
			"GO_WANT_ACP_FLAVOR_HELPER": "1",
			"ACP_FLAVOR_SCENARIO":       "v2_full",
		},
	}, Flavor{
		DriverKind:             domain.DriverAntigravity,
		RollbackByFreshSession: true,
		SteersWithPrompt: func(initResp *InitializeResponse) bool {
			return initResp != nil && initResp.ProtocolGeneration == 2
		},
	})

	threadID := domain.NewThreadID()
	sessHandle, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:      threadID,
		RuntimePolicy: provider.RuntimePolicy{Cwd: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer func() { _ = sessHandle.Close(context.Background()) }()

	if !sessHandle.ProviderSession().Capabilities.Turns.SupportsActiveSteering {
		t.Fatal("expected negotiated SupportsActiveSteering=true from SteersWithPrompt")
	}

	pt, err := sessHandle.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID:      threadID,
		RuntimePolicy: provider.RuntimePolicy{Cwd: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}

	if err := sessHandle.StartTurn(ctx, provider.StartTurnInput{
		ThreadID:            threadID,
		RunID:               domain.NewRunID(),
		RunOrdinal:          1,
		ProviderTurnOrdinal: 1,
		AttemptID:           domain.NewRunAttemptID(),
		RootNodeID:          domain.NewNodeID(),
		ProviderThread:      pt,
		Message:             provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "steer_prompt"},
	}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	// Wait for first chunk before steering mid-turn.
	_ = collectEventsUntil(t, sessHandle.Events(), 5*time.Second, func(ev provider.ProviderEvent) bool {
		return ev.Type == provider.EventTextDelta && ev.Delta == "part1-"
	})

	// Rollback must be rejected while a turn is active.
	if _, err := sessHandle.RollbackThread(ctx, provider.RollbackThreadInput{
		ProviderThread: pt,
		Target:         provider.RollbackTarget{Type: "thread_start"},
	}); !errors.Is(err, provider.ErrThreadInUse) {
		t.Fatalf("expected ErrThreadInUse during active turn rollback, got %v", err)
	}

	if err := sessHandle.SteerTurn(ctx, provider.SteerTurnInput{
		ThreadID:       threadID,
		ProviderThread: pt,
		Message:        provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "steer_prompt"},
	}); err != nil {
		t.Fatalf("SteerTurn: %v", err)
	}

	events := collectEventsUntil(t, sessHandle.Events(), 5*time.Second, func(ev provider.ProviderEvent) bool {
		return ev.Type == provider.EventTurnTerminal
	})

	var sawPart2 bool
	var totalTokens int
	for _, ev := range events {
		if ev.Type == provider.EventTextDelta && ev.Delta == "part2" {
			sawPart2 = true
		}
		if ev.Type == provider.EventTurnTerminal && ev.ProviderTurn != nil && ev.ProviderTurn.TokenUsage != nil {
			totalTokens = ev.ProviderTurn.TokenUsage.UsedTokens
		}
	}
	if !sawPart2 {
		t.Fatal("expected part2 from steered prompt")
	}
	if totalTokens != 30 {
		t.Fatalf("expected accumulated usage 30 tokens across steered prompts, got %d", totalTokens)
	}

	if _, err := sessHandle.RollbackThread(ctx, provider.RollbackThreadInput{
		ProviderThread: pt,
		Target:         provider.RollbackTarget{Type: "provider_turn", AppRunOrdinal: 1},
	}); !errors.Is(err, provider.ErrRollbackUnsupported) {
		t.Fatalf("expected ErrRollbackUnsupported for rollback to a turn, got %v", err)
	}
	if err := sessHandle.StartTurn(ctx, provider.StartTurnInput{
		ThreadID:            threadID,
		RunID:               domain.NewRunID(),
		RunOrdinal:          2,
		ProviderTurnOrdinal: 2,
		AttemptID:           domain.NewRunAttemptID(),
		RootNodeID:          domain.NewNodeID(),
		ProviderThread:      pt,
		Message:             provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "Continue after rejected rollback"},
	}); err != nil {
		t.Fatalf("StartTurn after rejected rollback: %v", err)
	}
	collectEventsUntil(t, sessHandle.Events(), 5*time.Second, func(ev provider.ProviderEvent) bool {
		if ev.Type != provider.EventTurnTerminal {
			return false
		}
		if ev.TerminalStatus != domain.RunStatusCompleted || ev.ProviderTurn == nil ||
			ev.ProviderTurn.NativeThreadRef == nil || ev.ProviderTurn.NativeThreadRef.NativeID != pt.NativeThreadRef.NativeID {
			t.Fatalf("expected a completed turn in the original session, got %+v", ev)
		}
		return true
	})

	oldNativeID := pt.NativeThreadRef.NativeID
	snap, err := sessHandle.RollbackThread(ctx, provider.RollbackThreadInput{
		ProviderThread: pt,
		Target:         provider.RollbackTarget{Type: "thread_start"},
	})
	if err != nil {
		t.Fatalf("RollbackThread: %v", err)
	}
	if snap.ProviderThread.NativeThreadRef == nil || snap.ProviderThread.NativeThreadRef.NativeID == "" || snap.ProviderThread.NativeThreadRef.NativeID == oldNativeID {
		t.Fatalf("expected fresh native session ID after rollback, old=%q new=%+v", oldNativeID, snap.ProviderThread.NativeThreadRef)
	}
	if len(snap.Messages) != 0 || len(snap.RuntimeRequests) != 0 {
		t.Fatalf("expected empty snapshot messages/requests after fresh-session rollback, got %+v", snap)
	}
}

func TestFlavorElicitationExtRequestAndReplayIdleReadiness(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var gotExtNotif string
	var notifMu sync.Mutex

	adapter := NewFlavorAdapter(Config{
		InstanceID: "grok-test",
		Command:    os.Args[0],
		Args:       []string{"-test.run=^TestFlavorHelperProcess$"},
		Env: map[string]string{
			"GO_WANT_ACP_FLAVOR_HELPER": "1",
			"ACP_FLAVOR_SCENARIO":       "v2_full",
		},
	}, Flavor{
		DriverKind: domain.DriverGrok,
		OnExtRequest: func(_ context.Context, _ *Session, method string, _ json.RawMessage) (any, bool, *RPCError) {
			if method == "x.ai/ask_user_question" {
				return map[string]any{"answer": "yes"}, true, nil
			}
			return nil, false, nil
		},
		OnExtNotification: func(_ *Session, method string, _ json.RawMessage) bool {
			notifMu.Lock()
			gotExtNotif = method
			notifMu.Unlock()
			return true
		},
	})

	threadID := domain.NewThreadID()
	sessHandle, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:      threadID,
		RuntimePolicy: provider.RuntimePolicy{Cwd: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer func() { _ = sessHandle.Close(context.Background()) }()

	pt, err := sessHandle.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID:      threadID,
		RuntimePolicy: provider.RuntimePolicy{Cwd: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}

	if err := sessHandle.StartTurn(ctx, provider.StartTurnInput{
		ThreadID:            threadID,
		RunID:               domain.NewRunID(),
		RunOrdinal:          1,
		ProviderTurnOrdinal: 1,
		AttemptID:           domain.NewRunAttemptID(),
		RootNodeID:          domain.NewNodeID(),
		ProviderThread:      pt,
		Message:             provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "elicit_and_ext"},
	}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	reqEvents := collectEventsUntil(t, sessHandle.Events(), 5*time.Second, func(ev provider.ProviderEvent) bool {
		return ev.Type == provider.EventRuntimeRequestUpdate && ev.RuntimeRequest != nil && ev.RuntimeRequest.Status == domain.RuntimeRequestPending
	})
	var pendingReq *domain.RuntimeRequest
	for _, ev := range reqEvents {
		if ev.RuntimeRequest != nil && ev.RuntimeRequest.Status == domain.RuntimeRequestPending {
			pendingReq = ev.RuntimeRequest
		}
	}
	if pendingReq == nil || pendingReq.Kind != domain.RequestKindMCPElicitation || len(pendingReq.Questions) != 1 {
		t.Fatalf("expected pending MCP elicitation request with 1 question, got %+v", pendingReq)
	}

	if err := sessHandle.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{
		RequestID: pendingReq.ID,
		Answers:   domain.UserInputAnswers{"env": "prod"},
	}); err != nil {
		t.Fatalf("RespondToRuntimeRequest: %v", err)
	}

	termEvents := collectEventsUntil(t, sessHandle.Events(), 5*time.Second, func(ev provider.ProviderEvent) bool {
		return ev.Type == provider.EventTurnTerminal
	})
	var text strings.Builder
	for _, ev := range termEvents {
		if ev.Type == provider.EventTextDelta {
			text.WriteString(ev.Delta)
		}
	}
	if !strings.Contains(text.String(), `"env":"prod"`) || !strings.Contains(text.String(), `"answer":"yes"`) {
		t.Fatalf("unexpected elicitation/ext output: %q", text.String())
	}
	notifMu.Lock()
	notif := gotExtNotif
	notifMu.Unlock()
	if notif != "_kiro/status" {
		t.Fatalf("expected ext notification _kiro/status, got %q", notif)
	}

	// Test SessionLoadReplayIdleReadiness when agent never replies to session/load.
	replayAdapter := NewFlavorAdapter(Config{
		InstanceID: "replay-test",
		Command:    os.Args[0],
		Args:       []string{"-test.run=^TestFlavorHelperProcess$"},
		Env: map[string]string{
			"GO_WANT_ACP_FLAVOR_HELPER": "1",
			"ACP_FLAVOR_SCENARIO":       "replay_idle",
		},
	}, Flavor{
		DriverKind:                     domain.DriverKiro,
		ResumeMethod:                   ResumeMethodLoad,
		SessionLoadReplayIdleReadiness: true,
		SessionLoadReplayIdleGap:       50 * time.Millisecond,
	})
	replaySess, err := replayAdapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:      domain.NewThreadID(),
		RuntimePolicy: provider.RuntimePolicy{Cwd: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("OpenSession replay: %v", err)
	}
	defer func() { _ = replaySess.Close(context.Background()) }()

	resumed, err := replaySess.ResumeThread(ctx, provider.ResumeThreadInput{
		ProviderThread: domain.ProviderThread{
			ID:              domain.NewProviderThreadID(),
			NativeThreadRef: &domain.ProviderRef{Driver: domain.DriverKiro, NativeID: "sess-replay", Strength: domain.NativeRefStrong},
		},
	})
	if err != nil {
		t.Fatalf("ResumeThread with replay idle readiness failed: %v", err)
	}
	if resumed.NativeThreadRef.NativeID != "sess-replay" {
		t.Fatalf("unexpected resumed thread: %+v", resumed)
	}
}

func TestClientPolicyWorkspaceContainmentAndFailClosed(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	insideFile := filepath.Join(root, "src", "main.go")
	if err := os.MkdirAll(filepath.Dir(insideFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(insideFile, []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Symlink inside workspace pointing outside must fail closed!
	escapeLink := filepath.Join(root, "escape-link")
	if err := os.Symlink(outside, escapeLink); err != nil {
		t.Fatal(err)
	}
	// Broken symlink inside workspace must also fail closed!
	brokenLink := filepath.Join(root, "broken-link")
	if err := os.Symlink(filepath.Join(outside, "missing"), brokenLink); err != nil {
		t.Fatal(err)
	}

	strPtr := func(s string) *string { return &s }
	autoEditPolicy := PolicyContext{
		RuntimeMode: domain.RuntimeModeAutoAcceptEdits,
		Cwd:         root,
	}

	// Read is always allowed unless unknown sandbox.
	if got := EvaluateClientPermissionDisposition(PolicyContext{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: root}, RequestPermissionRequest{
		ToolCall: ToolCallUpdate{Kind: strPtr("read")},
	}); got != DispositionAllow {
		t.Fatalf("read in approval-required = %q, want allow", got)
	}

	// Edit inside workspace in auto-accept-edits -> allow.
	if got := EvaluateClientPermissionDisposition(autoEditPolicy, RequestPermissionRequest{
		ToolCall: ToolCallUpdate{
			Kind:      strPtr("edit"),
			Locations: []ToolCallLocation{{Path: "src/main.go"}},
		},
	}); got != DispositionAllow {
		t.Fatalf("edit inside workspace = %q, want allow", got)
	}

	// Edit escaping via symlink -> ask (fail closed).
	if got := EvaluateClientPermissionDisposition(autoEditPolicy, RequestPermissionRequest{
		ToolCall: ToolCallUpdate{
			Kind:      strPtr("edit"),
			Locations: []ToolCallLocation{{Path: filepath.Join(escapeLink, "evil.txt")}},
		},
	}); got != DispositionAsk {
		t.Fatalf("edit via escaping symlink = %q, want ask", got)
	}

	// Edit via broken symlink -> ask (fail closed).
	if got := EvaluateClientPermissionDisposition(autoEditPolicy, RequestPermissionRequest{
		ToolCall: ToolCallUpdate{
			Kind:      strPtr("edit"),
			Locations: []ToolCallLocation{{Path: brokenLink}},
		},
	}); got != DispositionAsk {
		t.Fatalf("edit via broken symlink = %q, want ask", got)
	}

	// Fail closed on ~, URL schemes, NUL bytes, and >256 paths.
	for _, bad := range []string{"~/secret", "file:///etc/passwd", "foo\x00bar"} {
		if got := EvaluateClientPermissionDisposition(autoEditPolicy, RequestPermissionRequest{
			ToolCall: ToolCallUpdate{
				Kind:     strPtr("edit"),
				RawInput: map[string]any{"path": bad},
			},
		}); got != DispositionAsk {
			t.Fatalf("edit with bad path %q = %q, want ask", bad, got)
		}
	}

	tooMany := make([]ToolCallLocation, MaxChangedPaths+1)
	for i := range tooMany {
		tooMany[i] = ToolCallLocation{Path: fmt.Sprintf("f%d.txt", i)}
	}
	if got := EvaluateClientPermissionDisposition(autoEditPolicy, RequestPermissionRequest{
		ToolCall: ToolCallUpdate{Kind: strPtr("edit"), Locations: tooMany},
	}); got != DispositionAsk {
		t.Fatalf("edit with >256 paths = %q, want ask", got)
	}

	// Workspace-write sandbox denies outside paths and execute commands.
	wsPolicy := PolicyContext{
		RuntimeMode:   domain.RuntimeModeFullAccess,
		Cwd:           root,
		SandboxPolicy: domain.SandboxModeWorkspaceWrite,
		ExtraRoots:    []string{outside},
	}
	if got := EvaluateClientPermissionDisposition(wsPolicy, RequestPermissionRequest{
		ToolCall: ToolCallUpdate{
			Kind:      strPtr("edit"),
			Locations: []ToolCallLocation{{Path: filepath.Join(outside, "ok.txt")}},
		},
	}); got != DispositionAllow {
		t.Fatalf("edit in extraRoot under workspace-write = %q, want allow", got)
	}
	if got := EvaluateClientExecuteDisposition(wsPolicy); got != DispositionDeny {
		t.Fatalf("execute under workspace-write = %q, want deny", got)
	}
}

func TestElicitationFormParsingAndSessionConfigDescriptors(t *testing.T) {
	schema := map[string]any{
		"type":     "object",
		"required": []any{"count"},
		"properties": map[string]any{
			"choice": map[string]any{
				"type":  "string",
				"title": "Pick one",
				"oneOf": []any{
					map[string]any{"const": "a", "title": "Alpha", "description": "First"},
					map[string]any{"const": "b", "title": "Beta"},
				},
			},
			"choice__other": map[string]any{
				"type": "string",
			},
			"count": map[string]any{
				"type":  "integer",
				"title": "Count",
			},
			"tags": map[string]any{
				"type":     "array",
				"minItems": 1,
				"maxItems": 2,
				"items": map[string]any{
					"type": "string",
					"enum": []any{"go", "rust", "ts"},
				},
			},
		},
	}

	form, ok := ParseElicitationForm(schema, "Fallback prompt", false)
	if !ok {
		t.Fatal("expected ParseElicitationForm to succeed")
	}
	// choice__other must be folded into choice, leaving 3 questions.
	if len(form.Questions) != 3 {
		t.Fatalf("expected 3 questions after folding companion, got %d: %+v", len(form.Questions), form.Questions)
	}

	content, valid := form.Content(domain.UserInputAnswers{
		"choice": "custom free text",
		"count":  "42",
		"tags":   []any{"go", "ts"},
	})
	if !valid {
		t.Fatal("expected valid elicitation content")
	}
	if content["choice__other"] != "custom free text" || content["count"] != int64(42) {
		t.Fatalf("unexpected elicitation content: %+v", content)
	}

	// Missing required field fails validation.
	if _, valid := form.Content(domain.UserInputAnswers{"choice": "a"}); valid {
		t.Fatal("expected missing required count to fail validation")
	}

	// Test ProviderOptionDescriptors with modeState fallback & thought_level.
	rawThoughtChoices, _ := json.Marshal([]SessionConfigSelectOption{
		{Value: "", Name: "Default"},
		{Value: "high", Name: "High"},
	})
	rawCur, _ := json.Marshal("high")
	opts := []SessionConfigOption{
		{ConfigID: "model", Type: "select", Category: "model", Name: "Model"},
		{ConfigID: "reasoning", Type: "select", Category: "thinking", Name: "Thinking", CurrentValue: rawCur, Options: rawThoughtChoices},
	}
	modeState := &SessionModeState{
		CurrentModeID: "code",
		AvailableModes: []SessionMode{
			{ID: "code", Name: "Code"},
			{ID: "plan", Name: "Plan"},
		},
	}
	descs := ProviderOptionDescriptors(opts, modeState)
	if len(descs) != 2 {
		t.Fatalf("expected 2 descriptors (reasoning + synthesized session-mode), got %d: %+v", len(descs), descs)
	}
	if descs[0].Role != "reasoning" || descs[0].Choices[0].ID != EmptyOptionValue || descs[0].CurrentValue != "high" {
		t.Fatalf("unexpected reasoning descriptor: %+v", descs[0])
	}
	if descs[1].ID != SessionModeOptionID || descs[1].Role != "mode" || descs[1].CurrentValue != "code" {
		t.Fatalf("unexpected modeState descriptor: %+v", descs[1])
	}
}

func TestSelectMCPServersPriority(t *testing.T) {
	tools := &provider.ToolServer{
		URL:    "http://127.0.0.1:9999/mcp",
		Token:  "secret-tok",
		Bridge: []string{"/usr/bin/xocode", "mcp-bridge"},
	}

	// 1. ACP transport takes top priority when enabled and advertised.
	acpSrvs := SelectMCPServers(tools, AgentCapabilities{
		MCPCapabilities: &MCPCapabilities{ACP: true, HTTP: true, Stdio: true},
	}, MCPTransportOptions{EnableACPMCP: true})
	if len(acpSrvs) != 1 || acpSrvs[0].Type != "acp" {
		t.Fatalf("expected acp MCP server, got %+v", acpSrvs)
	}

	// 2. HTTP transport chosen when advertised (or preferred).
	httpSrvs := SelectMCPServers(tools, AgentCapabilities{
		MCPCapabilities: &MCPCapabilities{HTTP: true, Stdio: true},
	}, MCPTransportOptions{})
	if len(httpSrvs) != 1 || httpSrvs[0].Type != "http" || httpSrvs[0].URL != tools.URL || len(httpSrvs[0].Headers) != 1 {
		t.Fatalf("expected http MCP server with auth header, got %+v", httpSrvs)
	}

	// 3. Stdio bridge fallback.
	stdioSrvs := SelectMCPServers(tools, AgentCapabilities{
		MCPCapabilities: &MCPCapabilities{Stdio: true},
	}, MCPTransportOptions{})
	if len(stdioSrvs) != 1 || stdioSrvs[0].Command != "/usr/bin/xocode" {
		t.Fatalf("expected stdio bridge fallback, got %+v", stdioSrvs)
	}
}
