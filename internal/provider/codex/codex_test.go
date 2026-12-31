package codex

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/providertest"
)

func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_CODEX_HELPER") != "1" {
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
		if v := os.Getenv("XOCODE_CODEX_FAKE_VERSION"); v != "" {
			fmt.Println(v)
			return
		}
		fmt.Println("codex-cli 0.156.0")
		return
	}
	if len(args) >= 2 && slices.Contains(args, "app-server") && args[len(args)-1] == "--help" {
		if os.Getenv("XOCODE_CODEX_FAKE_NO_APP_SERVER") == "1" || slices.Contains(args, "--bad-extra-flag") {
			fmt.Fprintln(os.Stderr, "unknown subcommand or flag")
			os.Exit(2)
		}
		fmt.Println("Usage: codex app-server")
		return
	}

	if path := os.Getenv("XOCODE_FAKE_PID_FILE"); path != "" {
		_ = os.WriteFile(path, []byte(strconv.Itoa(os.Getpid())), 0o600)
	}

	mode := os.Getenv("XOCODE_CODEX_FAKE_MODE")
	enc := json.NewEncoder(os.Stdout)
	send := func(v any) {
		_ = enc.Encode(v)
	}
	sendResult := func(id RPCID, result any) {
		send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	}
	sendError := func(id RPCID, code int, msg string) {
		send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": msg}})
	}
	sendNotif := func(method string, params any) {
		send(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
	}

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	readMsg := func() *RPCMessage {
		if !scanner.Scan() {
			return nil
		}
		var m RPCMessage
		_ = json.Unmarshal(scanner.Bytes(), &m)
		return &m
	}

	cwd, _ := os.Getwd()
	initialized := false
	threadSeq := 0
	turnSeq := 0
	threadSandbox := ""
	threadEphemeral := false
	loaded := make(map[string]bool)
	nativeHistory := []string{"codex_turn_1", "codex_turn_2", "codex_turn_3"}
	var offered []string
	sendOversizedHistory := func(id RPCID, threadID string) {
		fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"thread":{"id":%q,"turns":[{"id":"codex_turn_1","items":[{"id":"itm_big","type":"agentMessage","text":"%s"}]}]}}}`+"\n",
			id.Key(), threadID, strings.Repeat("x", MaxIncomingMessageBytes))
	}
	sendRevertedThread := func(id RPCID, threadID string) {
		sendResult(id, map[string]any{"thread": map[string]any{"id": threadID, "turns": []any{}}})
	}

	for {
		if mode == "stalled_input" && threadSeq > 0 {
			_, _ = os.Stdin.Read(make([]byte, 1))
			_ = os.WriteFile(os.Getenv("XOCODE_FAKE_GATE"), nil, 0o600)
			time.Sleep(time.Minute)
			return
		}
		msg := readMsg()
		if msg == nil {
			return
		}
		if msg.IsNotification() {
			if msg.Method == "initialized" {
				initialized = true
			}
			continue
		}
		if !msg.IsRequest() {
			continue
		}
		id := *msg.ID

		switch msg.Method {
		case "thread/start", "thread/resume", "thread/fork":
			var params struct {
				Config json.RawMessage `json:"config"`
			}
			_ = json.Unmarshal(msg.Params, &params)
			offered = append(offered, msg.Method+" "+string(params.Config))
		}

		switch msg.Method {
		case "initialize":
			sendResult(id, map[string]any{
				"codexHome":      "/tmp/codex",
				"platformFamily": "unix",
				"platformOs":     "linux",
				"userAgent":      "codex-app-server/0.156.0",
			})

		case "model/list":
			if mode == "model_list_error" {
				sendError(id, -32603, "catalog unavailable")
				continue
			}
			if mode == "model_list_timeout" {
				time.Sleep(5 * time.Second)
				continue
			}
			var p ModelListParams
			_ = json.Unmarshal(msg.Params, &p)
			if p.Cursor == nil {
				next := "page-2"
				sendResult(id, map[string]any{
					"data": []map[string]any{
						{
							"id":                     "synth-codex-1",
							"model":                  "synth-codex-1",
							"displayName":            "Synth Codex 1",
							"isDefault":              true,
							"defaultReasoningEffort": "low",
							"supportedReasoningEfforts": []map[string]any{
								{"reasoningEffort": "low", "description": "Fast"},
								{"reasoningEffort": "high", "description": "Deep"},
							},
							"serviceTiers": []map[string]any{
								{"id": "priority", "name": "Fast"},
							},
						},
						{
							"id":     "synth-hidden",
							"model":  "synth-hidden",
							"hidden": true,
						},
					},
					"nextCursor": next,
				})
				continue
			}
			sendResult(id, map[string]any{
				"data": []map[string]any{
					{
						"id":                     "synth-codex-2",
						"model":                  "synth-codex-2",
						"displayName":            "Synth Codex 2",
						"defaultReasoningEffort": "medium",
						"supportedReasoningEfforts": []map[string]any{
							{"reasoningEffort": "medium"},
						},
						"additionalSpeedTiers": []string{"fast"},
					},
				},
			})

		case "thread/start":
			if !initialized {
				sendError(id, -32600, "not initialized")
				continue
			}
			var p ThreadStartParams
			_ = json.Unmarshal(msg.Params, &p)
			threadSandbox = p.Sandbox
			threadEphemeral = p.Ephemeral != nil && *p.Ephemeral
			if strings.EqualFold(p.Model, "default") {
				sendError(id, -32602, "Default sentinel must never be sent as model")
				continue
			}
			threadSeq++
			loaded[fmt.Sprintf("codex_thr_%d", threadSeq)] = true
			sendResult(id, map[string]any{
				"thread": map[string]any{
					"id":    fmt.Sprintf("codex_thr_%d", threadSeq),
					"cwd":   p.CWD,
					"model": p.Model,
				},
			})

		case "thread/resume":
			var p ThreadResumeParams
			_ = json.Unmarshal(msg.Params, &p)
			if mode == "resume_errors" {
				if p.ThreadID == "codex_thr_gone" {
					// codex-cli 0.172.0 answered thread/resume this way on 2026-11-29.
					sendError(id, -32600, "no rollout found for thread id "+p.ThreadID)
					continue
				}
				sendError(id, -32603, "failed to read the thread store")
				continue
			}
			if mode == "huge_history" && (p.ExcludeTurns == nil || !*p.ExcludeTurns) {
				sendOversizedHistory(id, p.ThreadID)
				continue
			}
			loaded[p.ThreadID] = true
			resumedModel := p.Model
			if (mode == "resume_plan_mode" || mode == "resume_sticky_reset") && resumedModel == "" {
				resumedModel = "resumed-codex-model"
			}
			if mode == "resume_plan_mode" {
				rawResume, _ := json.Marshal(p)
				offered = append(offered, "resume_params "+string(rawResume))
			}
			resBody := map[string]any{
				"thread": map[string]any{
					"id":    p.ThreadID,
					"cwd":   p.CWD,
					"model": resumedModel,
				},
			}
			if mode == "resume_sticky_reset" {
				resBody["model"] = resumedModel
				resBody["serviceTier"] = "priority"
				resBody["reasoningEffort"] = "high"
			}
			sendResult(id, resBody)

		case "thread/fork":
			var p ThreadForkParams
			_ = json.Unmarshal(msg.Params, &p)
			if mode == "resume_plan_mode" {
				rawFork, _ := json.Marshal(p)
				offered = append(offered, "fork_params "+string(rawFork))
			}
			if mode == "huge_history" && (p.ExcludeTurns == nil || !*p.ExcludeTurns) {
				sendOversizedHistory(id, p.ThreadID)
				continue
			}
			sendResult(id, map[string]any{
				"thread": map[string]any{
					"id":    p.ThreadID + "_fork_" + p.LastTurnID,
					"cwd":   p.CWD,
					"model": p.Model,
				},
			})

		case "thread/rollback":
			if mode == "revert_fallback" {
				sendError(id, -32601, "Method not found: thread/rollback")
				continue
			}
			if mode == "revert_unknown_variant" {
				sendError(id, -32600, "Invalid request: unknown variant `thread/rollback`, expected one of `initialize`, `thread/revert`")
				continue
			}
			var p ThreadRollbackParams
			_ = json.Unmarshal(msg.Params, &p)
			if !loaded[p.ThreadID] {
				sendError(id, -32600, "thread not found: "+p.ThreadID)
				continue
			}
			nativeHistory = nativeHistory[:max(0, len(nativeHistory)-p.NumTurns)]
			sendRevertedThread(id, p.ThreadID)

		case "thread/revert":
			var p ThreadRevertParams
			_ = json.Unmarshal(msg.Params, &p)
			if p.BeforeTurnID == "" {
				sendError(id, -32602, "missing beforeTurnId")
				continue
			}
			if !loaded[p.ThreadID] {
				sendError(id, -32600, "thread not found: "+p.ThreadID)
				continue
			}
			if cut := slices.Index(nativeHistory, p.BeforeTurnID); cut >= 0 {
				nativeHistory = nativeHistory[:cut]
			}
			sendRevertedThread(id, p.ThreadID)

		case "thread/turns/list":
			var p ThreadTurnsListParams
			_ = json.Unmarshal(msg.Params, &p)
			listed := slices.Clone(nativeHistory)
			if p.SortDirection != "asc" {
				slices.Reverse(listed)
			}
			from := 0
			if p.Cursor != nil {
				from, _ = strconv.Atoi(*p.Cursor)
			}
			to := min(len(listed), from+cmp.Or(p.Limit, 2))
			data := make([]map[string]any, 0, to-from)
			for _, turnID := range listed[from:to] {
				data = append(data, map[string]any{"id": turnID, "status": "completed"})
			}
			page := map[string]any{"data": data}
			if to < len(listed) {
				page["nextCursor"] = strconv.Itoa(to)
			}
			sendResult(id, page)

		case "thread/read":
			var p map[string]any
			_ = json.Unmarshal(msg.Params, &p)
			thr := map[string]any{
				"id":  p["threadId"],
				"cwd": cwd,
			}
			if inc, _ := p["includeTurns"].(bool); inc {
				thr["turns"] = []map[string]any{
					{
						"id": "codex_turn_1",
						"items": []map[string]any{
							{"id": "itm_u1", "type": "userMessage", "content": []map[string]any{{"type": "text", "text": "hello codex"}}},
							{"id": "itm_a1", "type": "agentMessage", "text": "hello user"},
						},
					},
				}
			}
			sendResult(id, map[string]any{"thread": thr})

		case "turn/start":
			var p TurnStartParams
			_ = json.Unmarshal(msg.Params, &p)
			if strings.EqualFold(p.Model, "default") {
				sendError(id, -32602, "Default sentinel must never be sent as model")
				continue
			}
			turnSeq++
			nativeTurnID := fmt.Sprintf("codex_turn_%d", turnSeq)

			startTurn := func() {
				turn := map[string]any{"id": nativeTurnID, "status": "inProgress", "startedAt": time.Now().Unix()}
				sendResult(id, map[string]any{"turn": turn})
				sendNotif("turn/started", map[string]any{"threadId": p.ThreadID, "turn": turn})
			}
			finishTurn := func(status string) {
				sendNotif("turn/completed", map[string]any{
					"threadId": p.ThreadID, "turn": map[string]any{"id": nativeTurnID, "status": status},
				})
			}
			sendItem := func(method string, item map[string]any) {
				sendNotif(method, map[string]any{"threadId": p.ThreadID, "turnId": nativeTurnID, "item": item})
			}
			sendReply := func(itemID, text string) {
				sendItem("item/completed", map[string]any{"id": itemID, "type": "agentMessage", "text": text})
			}

			switch mode {
			case "one_shot", "one_shot_failed", "one_shot_interrupted":
				sendResult(id, map[string]any{"turn": map[string]any{"id": nativeTurnID, "status": "inProgress"}})
				text := fmt.Sprintf("%s via %s", p.Input[0].Text, p.Model)
				if !threadEphemeral || threadSandbox != "read-only" {
					text = fmt.Sprintf("not isolated: ephemeral=%v sandbox=%s", threadEphemeral, threadSandbox)
				}
				sendReply("itm_msg1", text)
				turn := map[string]any{"id": nativeTurnID, "status": "completed"}
				switch mode {
				case "one_shot_failed":
					turn = map[string]any{"id": nativeTurnID, "status": "failed", "error": map[string]any{"message": "usage limit reached"}}
				case "one_shot_interrupted":
					turn = map[string]any{"id": nativeTurnID, "status": "interrupted"}
				}
				sendNotif("turn/completed", map[string]any{"threadId": p.ThreadID, "turn": turn})

			case "async_question":
				startTurn()
				sendItem("item/completed", map[string]any{"id": "msg1", "type": "agentMessage", "delivery": "async", "text": "Reviewing", "questions": []any{map[string]any{"title": "Which format?", "options": []string{"JSON", "YAML"}}}})
				finishTurn("completed")
			case "stream_tools_plan":
				startTurn()
				sendItem("item/started", map[string]any{"id": "itm_r1", "type": "reasoning"})
				sendNotif("item/reasoning/textDelta", map[string]any{
					"threadId": p.ThreadID, "turnId": nativeTurnID, "itemId": "itm_r1", "delta": "Checking files...",
				})
				sendItem("item/completed", map[string]any{"id": "itm_r1", "type": "reasoning", "summary": []string{"Checking files..."}})
				sendItem("item/started", map[string]any{"id": "itm_cmd1", "type": "commandExecution", "command": "go test ./...", "status": "inProgress"})
				sendNotif("item/commandExecution/outputDelta", map[string]any{
					"threadId": p.ThreadID, "turnId": nativeTurnID, "itemId": "itm_cmd1", "delta": "PASS\n",
				})
				sendItem("item/completed", map[string]any{"id": "itm_cmd1", "type": "commandExecution", "command": "go test ./...", "status": "completed", "aggregatedOutput": "PASS\n", "exitCode": 0})
				readActions := []map[string]any{{"type": "read", "command": "cat main.go", "name": "main.go", "path": "/repo/main.go"}}
				sendItem("item/completed", map[string]any{"id": "itm_read1", "type": "commandExecution", "command": "cat main.go", "status": "completed", "commandActions": readActions})
				sendItem("item/completed", map[string]any{"id": "itm_search1", "type": "commandExecution", "command": "rg Decide", "status": "completed",
					"commandActions": []map[string]any{{"type": "search", "command": "rg Decide", "query": "Decide"}}})
				sendItem("item/completed", map[string]any{"id": "itm_mixed1", "type": "commandExecution", "command": "cat main.go && make", "status": "completed",
					"commandActions": append(readActions, map[string]any{"type": "unknown", "command": "make"})})
				sendItem("item/completed", map[string]any{
					"id": "itm_fc1", "type": "fileChange", "status": "completed",
					"changes": []map[string]any{
						{"path": "hello.txt", "kind": map[string]any{"type": "add"}, "diff": "hello world\n"},
					},
				})
				sendNotif("turn/plan/updated", map[string]any{
					"threadId": p.ThreadID, "turnId": nativeTurnID,
					"explanation": "Work plan",
					"plan": []map[string]any{
						{"step": "Run tests", "status": "completed"},
						{"step": "Summarize", "status": "inProgress"},
					},
				})
				sendItem("item/started", map[string]any{"id": "itm_msg1", "type": "agentMessage", "text": ""})
				sendNotif("item/agentMessage/delta", map[string]any{
					"threadId": p.ThreadID, "turnId": nativeTurnID, "itemId": "itm_msg1", "delta": "All tests ",
				})
				sendNotif("item/agentMessage/delta", map[string]any{
					"threadId": p.ThreadID, "turnId": nativeTurnID, "itemId": "itm_msg1", "delta": "passed!",
				})
				sendReply("itm_msg1", "All tests passed!")
				sendNotif("thread/tokenUsage/updated", map[string]any{
					"threadId": p.ThreadID, "turnId": nativeTurnID,
					"tokenUsage": map[string]any{
						"modelContextWindow": 200000,
						"last": map[string]any{
							"totalTokens":           320,
							"inputTokens":           200,
							"cachedInputTokens":     50,
							"outputTokens":          120,
							"reasoningOutputTokens": 30,
						},
					},
				})
				finishTurn("completed")

			case "approvals_and_questions":
				startTurn()

				sendItem("item/started", map[string]any{
					"type":    "commandExecution",
					"id":      "itm_cmd_req",
					"command": "git status",
					"cwd":     p.CWD,
					"status":  "inProgress",
				})

				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      "srv_cmd_1",
					"method":  "item/commandExecution/requestApproval",
					"params": map[string]any{
						"threadId": p.ThreadID,
						"turnId":   nativeTurnID,
						"itemId":   "itm_cmd_req",
						"command":  "git status",
						"cwd":      p.CWD,
						"reason":   "Inspect git status",
					},
				})
				r1 := readMsg()
				if r1 == nil || !r1.IsResponse() || r1.ID.Key() != "srv_cmd_1" {
					fmt.Fprintf(os.Stderr, "unexpected command approval reply: %+v\n", r1)
					os.Exit(1)
				}
				var dec1 map[string]any
				_ = json.Unmarshal(r1.Result, &dec1)
				if dec1["decision"] != "accept" {
					fmt.Fprintf(os.Stderr, "expected accept decision, got %+v\n", dec1)
					os.Exit(1)
				}

				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      77,
					"method":  "item/fileChange/requestApproval",
					"params": map[string]any{
						"threadId":  p.ThreadID,
						"turnId":    nativeTurnID,
						"itemId":    "itm_fc_req",
						"grantRoot": "/etc",
						"reason":    "Write outside workspace",
					},
				})
				r2 := readMsg()
				if r2 == nil || !r2.IsResponse() || r2.ID.Key() != "77" {
					fmt.Fprintf(os.Stderr, "unexpected fileChange approval reply: %+v\n", r2)
					os.Exit(1)
				}
				var dec2 map[string]any
				_ = json.Unmarshal(r2.Result, &dec2)
				if dec2["decision"] != "decline" {
					fmt.Fprintf(os.Stderr, "expected decline decision, got %+v\n", dec2)
					os.Exit(1)
				}

				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      "srv_q_1",
					"method":  "item/tool/requestUserInput",
					"params": map[string]any{
						"threadId":   p.ThreadID,
						"turnId":     nativeTurnID,
						"itemId":     "itm_q_1",
						"isBlocking": true,
						"questions": []map[string]any{
							{
								"id":       "target_env",
								"header":   "Environment",
								"question": "Which environment?",
								"options":  []map[string]any{{"label": "staging", "description": "Staging cluster"}},
							},
						},
					},
				})
				r3 := readMsg()
				if r3 == nil || !r3.IsResponse() || r3.ID.Key() != "srv_q_1" {
					fmt.Fprintf(os.Stderr, "unexpected user input reply: %+v\n", r3)
					os.Exit(1)
				}
				var ansResp ToolRequestUserInputResponse
				_ = json.Unmarshal(r3.Result, &ansResp)
				if len(ansResp.Answers["target_env"].Answers) != 1 || ansResp.Answers["target_env"].Answers[0] != "staging" {
					fmt.Fprintf(os.Stderr, "unexpected answers: %+v\n", ansResp)
					os.Exit(1)
				}

				finishTurn("completed")

			case "user_input_attachments":
				startTurn()
				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      "srv_q_att",
					"method":  "item/tool/requestUserInput",
					"params": map[string]any{
						"threadId":   p.ThreadID,
						"turnId":     nativeTurnID,
						"itemId":     "itm_q_att",
						"isBlocking": true,
						"questions": []map[string]any{
							{"id": "q_notes", "header": "Notes", "question": "Any notes?", "isOther": true},
							{"id": "q_only", "header": "Screenshot", "question": "Attach screenshot", "isOther": true},
						},
					},
				})
				r3 := readMsg()
				if r3 == nil || !r3.IsResponse() || r3.ID.Key() != "srv_q_att" {
					fmt.Fprintf(os.Stderr, "unexpected user input attachment reply: %+v\n", r3)
					os.Exit(1)
				}
				var ansResp ToolRequestUserInputResponse
				_ = json.Unmarshal(r3.Result, &ansResp)
				encoded, _ := json.Marshal(ansResp.Answers)
				send(map[string]any{
					"jsonrpc": "2.0",
					"method":  "item/completed",
					"params": map[string]any{
						"threadId": p.ThreadID,
						"turnId":   nativeTurnID,
						"item":     map[string]any{"type": "agentMessage", "id": "msg_att", "text": string(encoded)},
					},
				})
				finishTurn("completed")

			case "user_input_decline":
				startTurn()
				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      "srv_q_decline",
					"method":  "item/tool/requestUserInput",
					"params": map[string]any{
						"threadId":   p.ThreadID,
						"turnId":     nativeTurnID,
						"itemId":     "itm_q_decline",
						"isBlocking": true,
						"questions": []map[string]any{
							{
								"id":       "target_env",
								"header":   "Environment",
								"question": "Which environment?",
							},
						},
					},
				})
				reply := readMsg()
				if reply == nil || !reply.IsResponse() || reply.ID.Key() != "srv_q_decline" || reply.Error == nil {
					fmt.Fprintf(os.Stderr, "expected RPC error on declined user input, got %+v\n", reply)
					os.Exit(1)
				}
				finishTurn("completed")

			case "secret_user_input":
				sendResult(id, map[string]any{
					"turn": map[string]any{"id": nativeTurnID, "status": "inProgress", "startedAt": time.Now().Unix()},
				})
				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      "srv_q_secret",
					"method":  "item/tool/requestUserInput",
					"params": map[string]any{
						"threadId": p.ThreadID,
						"turnId":   nativeTurnID,
						"itemId":   "itm_q_secret",
						"questions": []map[string]any{
							{"id": "region", "question": "Which region?"},
							{"id": "token", "question": "Paste the deploy token", "isSecret": true},
						},
					},
				})
				reply := readMsg()
				status := "completed"
				if reply == nil || reply.ID.Key() != "srv_q_secret" || reply.Error == nil {
					status = "failed"
				}
				sendNotif("turn/completed", map[string]any{
					"threadId": p.ThreadID,
					"turn":     map[string]any{"id": nativeTurnID, "status": status},
				})

			case "subagent_and_mcp_requests":
				sendResult(id, map[string]any{
					"turn": map[string]any{"id": nativeTurnID, "status": "inProgress", "startedAt": time.Now().Unix()},
				})
				ask := func(requestID, method string, params map[string]any) string {
					send(map[string]any{"jsonrpc": "2.0", "id": requestID, "method": method, "params": params})
					reply := readMsg()
					if reply == nil || !reply.IsResponse() {
						return "no reply"
					}
					if reply.Error != nil {
						return "error"
					}
					var result map[string]any
					_ = json.Unmarshal(reply.Result, &result)
					if action, ok := result["action"]; ok {
						return fmt.Sprint(action)
					}
					return fmt.Sprint(result["decision"])
				}
				elicit := func(requestID string, properties map[string]any) string {
					return ask(requestID, "mcpServer/elicitation/request", map[string]any{
						"threadId": p.ThreadID, "turnId": nil, "serverName": "tickets", "mode": "form", "message": "Create a ticket?",
						"requestedSchema": map[string]any{"type": "object", "properties": properties},
					})
				}
				answers := []string{
					ask("srv_child", "item/commandExecution/requestApproval", map[string]any{
						"threadId": "codex_child_thread", "turnId": "codex_child_turn", "itemId": "itm_child", "command": "go test ./...",
					}),
					elicit("srv_confirm", map[string]any{}),
					elicit("srv_form", map[string]any{"title": map[string]any{"type": "string"}}),
				}
				sendReply("itm_answers", strings.Join(answers, " "))
				finishTurn("completed")

			case "subagents", "subagent_interrupt":
				sendResult(id, map[string]any{
					"turn": map[string]any{"id": nativeTurnID, "status": "inProgress", "startedAt": time.Now().Unix()},
				})
				item := func(method, threadID, turnID string, item map[string]any) {
					sendNotif(method, map[string]any{"threadId": threadID, "turnId": turnID, "item": item})
				}
				turn := func(method, threadID, turnID, status string) {
					sendNotif(method, map[string]any{"threadId": threadID, "turn": map[string]any{"id": turnID, "status": status}})
				}
				activity := func(method, activityID, kind string) {
					item(method, p.ThreadID, nativeTurnID, map[string]any{
						"id": activityID, "type": "subAgentActivity", "kind": kind,
						"agentThreadId": "codex_agent_thread", "agentPath": "/root/explore", "model": "agent-model",
					})
				}
				turn("turn/started", p.ThreadID, nativeTurnID, "inProgress")
				activity("item/started", "itm_spawn", "started")
				activity("item/completed", "itm_spawn", "started")
				turn("turn/started", "codex_agent_thread", "codex_agent_turn", "inProgress")
				ask := func(requestID string) {
					send(map[string]any{"jsonrpc": "2.0", "id": requestID, "method": "item/commandExecution/requestApproval", "params": map[string]any{
						"threadId": "codex_agent_thread", "turnId": "codex_agent_turn", "itemId": "itm_" + requestID, "command": "ls",
					}})
				}
				if mode == "subagents" {
					ask("srv_early")
					for range 1000 {
						if _, err := os.Stat(os.Getenv("XOCODE_FAKE_GATE")); err == nil {
							break
						}
						time.Sleep(5 * time.Millisecond)
					}
				}
				item("item/completed", p.ThreadID, nativeTurnID, map[string]any{"id": "itm_parent", "type": "agentMessage", "text": "launched"})
				turn("turn/completed", p.ThreadID, nativeTurnID, "completed")
				if mode == "subagent_interrupt" {
					request := readMsg()
					var target TurnInterruptParams
					if request == nil || request.Method != "turn/interrupt" || json.Unmarshal(request.Params, &target) != nil ||
						target.ThreadID != "codex_agent_thread" || target.TurnID != "codex_agent_turn" {
						continue
					}
					sendResult(*request.ID, map[string]any{})
					turn("turn/completed", "codex_agent_thread", "codex_agent_turn", "interrupted")
					continue
				}
				ask("srv_late")
				var decisions []string
				for range 2 {
					var decision struct {
						Decision string `json:"decision"`
					}
					if reply := readMsg(); reply != nil {
						_ = json.Unmarshal(reply.Result, &decision)
					}
					decisions = append(decisions, decision.Decision)
				}
				item("item/completed", "codex_agent_thread", "codex_agent_turn", map[string]any{
					"id": "itm_agent_cmd", "type": "commandExecution", "command": "ls", "status": "completed",
				})
				item("item/completed", "codex_agent_thread", "codex_agent_turn", map[string]any{
					"id": "itm_agent_answer", "type": "agentMessage", "phase": "final_answer", "text": "agent report: " + strings.Join(decisions, " "),
				})
				activity("item/completed", "subagent-completed-codex_agent_turn", "completed")
				turn("turn/completed", "codex_agent_thread", "codex_agent_turn", "completed")

			case "tool_server":
				sendResult(id, map[string]any{
					"turn": map[string]any{"id": nativeTurnID, "status": "inProgress", "startedAt": time.Now().Unix()},
				})
				elicit := func(server string, properties map[string]any) string {
					send(map[string]any{
						"jsonrpc": "2.0", "id": "srv_" + server + fmt.Sprint(len(properties)), "method": "mcpServer/elicitation/request",
						"params": map[string]any{
							"threadId": p.ThreadID, "turnId": nativeTurnID, "serverName": server, "mode": "form", "message": "Continue?",
							"requestedSchema": map[string]any{"type": "object", "properties": properties},
						},
					})
					reply := readMsg()
					if reply == nil || reply.Error != nil {
						return "failed"
					}
					var result elicitationResponse
					_ = json.Unmarshal(reply.Result, &result)
					return result.Action
				}
				report, _ := json.Marshal(map[string]any{
					"offered": offered,
					"context": p.AdditionalContext,
					"answers": []string{
						elicit(provider.ToolServerName, map[string]any{}),
						elicit(provider.ToolServerName, map[string]any{"title": map[string]any{"type": "string"}}),
						elicit("tickets", map[string]any{}),
					},
				})
				sendReply("itm_report", string(report))
				finishTurn("completed")

			case "request_for_idle_thread":
				sendResult(id, map[string]any{
					"turn": map[string]any{"id": nativeTurnID, "status": "inProgress", "startedAt": time.Now().Unix()},
				})
				outcome := "first"
				if turnSeq > 1 {
					ask := func(threadID, turnID string) string {
						send(map[string]any{
							"jsonrpc": "2.0", "id": "srv_" + threadID, "method": "item/commandExecution/requestApproval",
							"params": map[string]any{"threadId": threadID, "turnId": turnID, "itemId": "itm_" + threadID, "command": "rm -rf build"},
						})
						if reply := readMsg(); reply != nil && reply.Error == nil {
							return "attached"
						}
						return "refused"
					}
					outcome = ask("codex_child_thread", "codex_child_turn") + " " + ask("codex_thr_1", "codex_turn_1")
				}
				sendReply(fmt.Sprintf("itm_stale_%d", turnSeq), outcome)
				finishTurn("completed")

			case "late_duplicate_completion":
				if turnSeq == 1 {
					sendResult(id, map[string]any{
						"turn": map[string]any{"id": nativeTurnID, "status": "inProgress", "startedAt": time.Now().Unix()},
					})
					sendReply("itm_late_1", "turn1-ok")
					finishTurn("completed")
				} else {
					sendNotif("turn/completed", map[string]any{
						"threadId": p.ThreadID,
						"turn":     map[string]any{"id": "codex_turn_1", "status": "completed"},
					})
					sendNotif("turn/completed", map[string]any{
						"threadId": p.ThreadID,
						"turn":     map[string]any{"id": "codex_turn_unknown_old", "status": "completed"},
					})
					time.Sleep(25 * time.Millisecond)
					sendResult(id, map[string]any{
						"turn": map[string]any{"id": nativeTurnID, "status": "inProgress", "startedAt": time.Now().Unix()},
					})
					sendNotif("turn/completed", map[string]any{
						"threadId": p.ThreadID,
						"turn":     map[string]any{"id": "codex_turn_1", "status": "completed"},
					})
					sendReply("itm_late_2", "turn2-ok")
					finishTurn("completed")
				}

			case "early_interrupt":
				// Return startedAt=null so client MUST wait for turn/started before sending turn/interrupt!
				sendResult(id, map[string]any{
					"turn": map[string]any{"id": nativeTurnID, "status": "inProgress", "startedAt": nil},
				})
				time.Sleep(80 * time.Millisecond)
				nowSec := time.Now().Unix()
				sendNotif("turn/started", map[string]any{
					"threadId": p.ThreadID,
					"turn":     map[string]any{"id": nativeTurnID, "status": "inProgress", "startedAt": nowSec},
				})
				intReq := readMsg()
				if intReq == nil || intReq.Method != "turn/interrupt" {
					fmt.Fprintf(os.Stderr, "expected turn/interrupt after turn/started, got %+v\n", intReq)
					os.Exit(1)
				}
				sendResult(*intReq.ID, map[string]any{})
				finishTurn("interrupted")

			case "steer":
				startTurn()
				steerReq := readMsg()
				if steerReq == nil || steerReq.Method != "turn/steer" {
					fmt.Fprintf(os.Stderr, "expected turn/steer, got %+v\n", steerReq)
					os.Exit(1)
				}
				var sp TurnSteerParams
				_ = json.Unmarshal(steerReq.Params, &sp)
				if sp.ExpectedTurnID != nativeTurnID {
					sendError(*steerReq.ID, -32602, "expectedTurnId mismatch")
					os.Exit(1)
				}
				sendResult(*steerReq.ID, map[string]any{"turnId": nativeTurnID})
				sendReply("itm_s1", "Steered: "+sp.Input[0].Text)
				finishTurn("completed")

			case "attachments":
				sendResult(id, map[string]any{"turn": map[string]any{"id": nativeTurnID, "status": "inProgress"}})
				sendNotif("turn/started", map[string]any{
					"threadId": p.ThreadID,
					"turn":     map[string]any{"id": nativeTurnID, "status": "inProgress"},
				})
				steerReq := readMsg()
				if steerReq == nil || steerReq.Method != "turn/steer" {
					os.Exit(1)
				}
				var sp TurnSteerParams
				_ = json.Unmarshal(steerReq.Params, &sp)
				sendResult(*steerReq.ID, map[string]any{"turnId": nativeTurnID})
				report, _ := json.Marshal([][]UserInputItem{p.Input, sp.Input})
				sendReply("itm_att", string(report))
				finishTurn("completed")

			case "start_refused":
				if turnSeq == 1 {
					_ = os.WriteFile(os.Getenv("XOCODE_FAKE_GATE"), nil, 0o600)
					sendError(id, -32600, "thread already has an active turn")
					continue
				}
				sendResult(id, map[string]any{"turn": map[string]any{"id": nativeTurnID, "status": "inProgress"}})
				finishTurn("completed")

			case "start_reply_stalls":
				if turnSeq > 1 {
					sendResult(id, map[string]any{"turn": map[string]any{"id": nativeTurnID, "status": "inProgress"}})
					finishTurn("completed")
					continue
				}
				if release := readMsg(); release != nil && release.ID != nil {
					sendResult(*release.ID, map[string]any{})
				}
				sendNotif("turn/started", map[string]any{
					"threadId": p.ThreadID,
					"turn":     map[string]any{"id": nativeTurnID, "status": "inProgress"},
				})
				interrupt := readMsg()
				if interrupt == nil || interrupt.Method != "turn/interrupt" {
					continue
				}
				sendResult(*interrupt.ID, map[string]any{})
				finishTurn("interrupted")

			case "command_extra_permissions":
				sendResult(id, map[string]any{"turn": map[string]any{"id": nativeTurnID, "status": "inProgress"}})
				ask := func(method, requestID string, params map[string]any) string {
					maps.Copy(params, map[string]any{"threadId": p.ThreadID, "turnId": nativeTurnID, "itemId": "itm_" + requestID})
					send(map[string]any{"jsonrpc": "2.0", "id": requestID, "method": method, "params": params})
					reply := readMsg()
					if reply == nil || reply.Error != nil {
						return "error"
					}
					return string(reply.Result)
				}
				unshowable := map[string]any{"network": map[string]any{"enabled": true, "allowedDomains": []string{"example.invalid"}}}
				answers := []string{
					ask("item/commandExecution/requestApproval", "srv_shown", map[string]any{"command": "make deploy", "cwd": p.CWD, "additionalPermissions": map[string]any{
						"fileSystem": map[string]any{"write": []string{"/outside/workspace"}},
						"network":    map[string]any{"enabled": true},
					}}),
					ask("item/commandExecution/requestApproval", "srv_hidden", map[string]any{"command": "make deploy", "cwd": p.CWD, "additionalPermissions": unshowable}),
					ask("item/permissions/requestApproval", "srv_perm_hidden", map[string]any{"cwd": p.CWD, "permissions": unshowable}),
				}
				sendReply("itm_answers", strings.Join(answers, " "))
				finishTurn("completed")

			case "crash_mid_turn":
				startTurn()
				sendItem("item/started", map[string]any{"id": "itm_cmd_crash", "type": "commandExecution", "command": "make build", "status": "inProgress"})
				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      "srv_crash_req",
					"method":  "item/commandExecution/requestApproval",
					"params": map[string]any{
						"threadId": p.ThreadID, "turnId": nativeTurnID, "itemId": "itm_cmd_crash", "command": "make build",
					},
				})
				time.Sleep(40 * time.Millisecond)
				fmt.Fprintln(os.Stderr, "panic: codex app-server crashed")
				os.Exit(2)

			case "usage_limit":
				resetAt := time.Now().UTC().Add(45 * time.Minute).Unix()
				startTurn()
				sendNotif("account/rateLimits/updated", map[string]any{
					"rateLimits": map[string]any{
						"limitId": "codex",
						"primary": map[string]any{"usedPercent": 100, "resetsAt": resetAt},
					},
				})
				sendNotif("turn/completed", map[string]any{
					"threadId": p.ThreadID,
					"turn": map[string]any{
						"id":     nativeTurnID,
						"status": "failed",
						"error": map[string]any{
							"message":        "Usage limit exceeded.",
							"codexErrorInfo": "usageLimitExceeded",
						},
					},
				})

			case "echo_cwd":
				nowSec := time.Now().Unix()
				sendResult(id, map[string]any{
					"turn": map[string]any{"id": nativeTurnID, "status": "inProgress", "startedAt": nowSec},
				})
				sendReply("itm_cwd", fmt.Sprintf("cwd=%s model=%s", p.CWD, p.Model))
				finishTurn("completed")

			case "inspect_turn_params", "resume_plan_mode", "resume_sticky_reset":
				nowSec := time.Now().Unix()
				encoded, _ := json.Marshal(struct {
					TurnStartParams
					ThreadSandbox string   `json:"threadSandbox"`
					Offered       []string `json:"offered,omitempty"`
				}{p, threadSandbox, offered})
				sendResult(id, map[string]any{
					"turn": map[string]any{"id": nativeTurnID, "status": "inProgress", "startedAt": nowSec},
				})
				sendReply(fmt.Sprintf("itm_tp_%d", turnSeq), string(encoded))
				finishTurn("completed")

			case "permissions_entries":
				startTurn()
				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      "srv_perm_entries",
					"method":  "item/permissions/requestApproval",
					"params": map[string]any{
						"threadId": p.ThreadID,
						"turnId":   nativeTurnID,
						"itemId":   "itm_perm_entries",
						"reason":   "Need write access to output directory",
						"permissions": map[string]any{
							"fileSystem": map[string]any{
								"entries": []map[string]any{
									{"path": map[string]any{"type": "path", "path": "/tmp/out"}, "access": "write"},
									{"path": map[string]any{"type": "special", "value": map[string]any{"kind": "project_roots", "subpath": "out"}}, "access": "write"},
								},
								"globScanMaxDepth": 3,
							},
						},
					},
				})
				reply := readMsg()
				var echoed string
				if reply != nil {
					echoed = string(reply.Result)
				}
				sendReply("itm_perm_resp", echoed)
				finishTurn("completed")

			case "close_mid_turn":
				startTurn()
				sendItem("item/started", map[string]any{"id": "itm_open", "type": "commandExecution", "command": "sleep 60", "status": "inProgress"})
				for readMsg() != nil {
				}

			case "extra_items":
				startTurn()
				sendItem("item/completed", map[string]any{"id": "itm_ws", "type": "webSearch", "query": "golang 1.26", "status": "completed"})
				sendItem("item/completed", map[string]any{"id": "itm_iv", "type": "imageView", "path": "/tmp/chart.png", "status": "completed"})
				sendItem("item/completed", map[string]any{"id": "itm_ig", "type": "imageGeneration", "revisedPrompt": "clean diagram", "savedPath": "/tmp/out.png", "status": "completed"})
				sendItem("item/completed", map[string]any{"id": "itm_cc", "type": "contextCompaction", "status": "completed"})
				finishTurn("completed")
			}
		}
	}
}

func TestOneShotTextRunsInAThrowawayReadOnlyThread(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	reply, err := newFakeCodexAdapter(t, "one_shot").GenerateText(ctx, provider.TextRequest{Prompt: "name this thread", Model: "synth-codex-1"})
	if err != nil || reply != "name this thread via synth-codex-1" {
		t.Fatalf("GenerateText = %q, %v", reply, err)
	}
	if _, err := newFakeCodexAdapter(t, "one_shot_failed").GenerateText(ctx, provider.TextRequest{Prompt: "name this thread"}); err == nil || !strings.Contains(err.Error(), "usage limit reached") {
		t.Fatalf("a failed turn was not reported with its reason: %v", err)
	}
	if reply, err := newFakeCodexAdapter(t, "one_shot_interrupted").GenerateText(ctx, provider.TextRequest{Prompt: "name this thread"}); err == nil {
		t.Fatalf("an interrupted turn passed off %q as its reply", reply)
	}
}

func newFakeCodexAdapter(t *testing.T, mode string, extraEnv ...string) *Adapter {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	env := append(os.Environ(),
		"GO_WANT_CODEX_HELPER=1",
		"XOCODE_CODEX_FAKE_MODE="+mode,
	)
	env = append(env, extraEnv...)
	return NewAdapter(Config{
		Binary:        exe,
		Args:          []string{"-test.run=TestHelperProcess", "--", "app-server"},
		ExtraArgs:     nil,
		Env:           env,
		FlushInterval: 10 * time.Millisecond,
	})
}

func makeCodexTurnInput(threadID domain.ThreadID, pt domain.ProviderThread, text string, policy provider.RuntimePolicy, model string) provider.StartTurnInput {
	return providertest.TurnInput(threadID, pt, text, policy, domain.ModelSelection{InstanceID: domain.DefaultInstanceIDForDriver(domain.DriverCodex), Model: model})
}

func TestProbePassive(t *testing.T) {
	t.Parallel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	adapter := NewAdapter(Config{
		Binary:    exe,
		ExtraArgs: []string{"-test.run=TestHelperProcess", "--"},
		Env:       append(os.Environ(), "GO_WANT_CODEX_HELPER=1"),
	})
	res := adapter.Probe(context.Background())
	if !res.Installed || !res.Available || res.Version != "codex-cli 0.156.0" {
		t.Fatalf("unexpected probe result: %+v", res)
	}
	if !res.Capabilities.Threads.CanRollbackThread || !res.Capabilities.Threads.CanForkThread {
		t.Fatalf("expected Codex capabilities to advertise rollback and fork")
	}

	missing := NewAdapter(Config{Binary: "xocode-nonexistent-codex-binary-xyz"})
	mres := missing.Probe(context.Background())
	if mres.Installed || mres.Available {
		t.Fatalf("expected unavailable probe for missing binary, got %+v", mres)
	}
}

func TestStreamToolsPlanAndTokens(t *testing.T) {
	t.Parallel()
	adapter := newFakeCodexAdapter(t, "stream_tools_plan")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{
		RuntimeMode:     domain.RuntimeModeApprovalRequired,
		InteractionMode: domain.InteractionModeDefault,
		Cwd:             t.TempDir(),
	}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
	if pt.NativeThreadRef == nil || pt.NativeThreadRef.NativeID != "codex_thr_1" {
		t.Fatalf("unexpected native thread ref: %+v", pt.NativeThreadRef)
	}
	providertest.StartTurn(t, ctx, sess, makeCodexTurnInput(threadID, pt, "run tests", policy, "gpt-5.3-codex"))

	var (
		gotReasoning string
		gotCmdDelta  string
		gotCmdDone   bool
		gotFileDiff  string
		gotPlanSteps int
		gotText      string
		gotTokens    *domain.TokenUsage
		termEv       *provider.ProviderEvent
		byCommand    = map[string]domain.TurnItem{}
	)
	timeout := time.After(5 * time.Second)
loop:
	for {
		ev := providertest.NextEventBefore(t, sess, timeout)
		switch ev.Type {
		case provider.EventCommandOutputDelta:
			gotCmdDelta += ev.Delta
		case provider.EventPlanUpdated:
			if ev.Plan != nil && ev.Plan.Kind == domain.PlanKindTodoList {
				gotPlanSteps = len(ev.Plan.Steps)
			}
		case provider.EventTokenUsageUpdated:
			gotTokens = ev.TokenUsage
		case provider.EventTurnItemUpdated:
			if ev.TurnItem != nil {
				byCommand[ev.TurnItem.Command] = *ev.TurnItem
				switch ev.TurnItem.Type {
				case domain.TurnItemReasoning:
					if !ev.TurnItem.Streaming {
						gotReasoning = ev.TurnItem.Text
					}
				case domain.TurnItemCommandExecution:
					if ev.TurnItem.Status == domain.TurnItemStatusCompleted {
						gotCmdDone = true
					}
				case domain.TurnItemFileChange:
					gotFileDiff = ev.TurnItem.DiffStr
				case domain.TurnItemAssistantMessage:
					if !ev.TurnItem.Streaming {
						gotText = ev.TurnItem.Text
					}
				}
			}
		case provider.EventTurnTerminal:
			cp := ev
			termEv = &cp
			break loop
		}
	}

	if gotReasoning != "Checking files..." {
		t.Fatalf("unexpected reasoning: %q", gotReasoning)
	}
	if gotCmdDelta != "PASS\n" || !gotCmdDone {
		t.Fatalf("unexpected command execution: delta=%q done=%v", gotCmdDelta, gotCmdDone)
	}
	if got := byCommand["cat main.go"]; got.Type != domain.TurnItemFileRead || got.FileName != "/repo/main.go" {
		t.Fatalf("expected a command that only reads to be a file read, got %+v", got)
	}
	if got := byCommand["rg Decide"]; got.Type != domain.TurnItemFileSearch || got.Pattern != "Decide" {
		t.Fatalf("expected a search command to be a file search, got %+v", got)
	}
	if got := byCommand["cat main.go && make"]; got.Type != domain.TurnItemCommandExecution {
		t.Fatalf("a command that does more than explore must stay a command, got %q", got.Type)
	}
	if !strings.Contains(gotFileDiff, "+hello world") {
		t.Fatalf("expected unified patch diff, got %q", gotFileDiff)
	}
	if gotPlanSteps != 2 {
		t.Fatalf("expected 2 plan steps, got %d", gotPlanSteps)
	}
	if gotText != "All tests passed!" {
		t.Fatalf("unexpected assistant text: %q", gotText)
	}
	if gotTokens == nil || gotTokens.UsedTokens != 320 || gotTokens.MaxTokens == nil || *gotTokens.MaxTokens != 200000 {
		t.Fatalf("unexpected token usage: %+v", gotTokens)
	}
	if termEv == nil || termEv.TerminalStatus != domain.RunStatusCompleted {
		t.Fatalf("expected completed terminal event, got %+v", termEv)
	}
}

func TestAsyncQuestionDoesNotBlockTurnCompletion(t *testing.T) {
	t.Parallel()
	adapter := newFakeCodexAdapter(t, "async_question")
	id := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, t.Context(), adapter, id, policy)
	providertest.StartTurn(t, t.Context(), sess, makeCodexTurnInput(id, pt, "review", policy, ""))
	timeout := time.After(5 * time.Second)
	var pending *domain.RuntimeRequest
	for {
		ev := providertest.NextEventBefore(t, sess, timeout)
		if ev.RuntimeRequest != nil {
			pending = ev.RuntimeRequest
		}
		if ev.Type != provider.EventTurnTerminal {
			continue
		}
		if ev.TerminalStatus != domain.RunStatusCompleted || pending == nil || pending.Status != domain.RuntimeRequestPending || !pending.AnswerByMessage() || len(pending.Questions) != 1 {
			t.Fatalf("turn ended %s with question %+v", ev.TerminalStatus, pending)
		}
		q := pending.Questions[0]
		if q.Question != "Which format?" || len(q.Options) != 2 || q.Options[1].Label != "YAML" {
			t.Fatalf("question = %+v", q)
		}
		return
	}
}

func TestApprovalsAndUserInput(t *testing.T) {
	t.Parallel()
	adapter := newFakeCodexAdapter(t, "approvals_and_questions")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
	providertest.StartTurn(t, ctx, sess, makeCodexTurnInput(threadID, pt, "do work", policy, ""))

	var gotCmd, gotFile, gotQuestion bool
	var commandItemID domain.TurnItemID
	timeout := time.After(5 * time.Second)
	for {
		ev := providertest.NextEventBefore(t, sess, timeout)
		if ev.Type == provider.EventRuntimeRequestUpdate && ev.RuntimeRequest != nil && ev.RuntimeRequest.Status == domain.RuntimeRequestPending {
			req := ev.RuntimeRequest
			switch req.Kind {
			case domain.RequestKindCommand:
				gotCmd = true
				if req.ToolItemID == nil || *req.ToolItemID != commandItemID {
					t.Fatalf("approval must point at the command timeline item %q, got %v", commandItemID, req.ToolItemID)
				}
				d := domain.ApprovalAccept
				if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{RequestID: req.ID, Decision: &d}); err != nil {
					t.Fatalf("respond cmd approval: %v", err)
				}
			case domain.RequestKindFileChange:
				gotFile = true
				d := domain.ApprovalDecline
				if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{RequestID: req.ID, Decision: &d}); err != nil {
					t.Fatalf("respond file approval: %v", err)
				}
			case domain.RequestKindUserInput:
				gotQuestion = true
				if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{
					RequestID: req.ID,
					Answers:   domain.UserInputAnswers{"target_env": "staging"},
				}); err != nil {
					t.Fatalf("respond question: %v", err)
				}
			}
		}
		if ev.TurnItem != nil && ev.TurnItem.Type == domain.TurnItemCommandExecution {
			commandItemID = ev.TurnItem.ID
		}
		if ev.Type == provider.EventTurnTerminal {
			if !gotCmd || !gotFile || !gotQuestion || ev.TerminalStatus != domain.RunStatusCompleted {
				t.Fatalf("unexpected result: cmd=%v file=%v q=%v status=%v", gotCmd, gotFile, gotQuestion, ev.TerminalStatus)
			}
			return
		}
	}
}

func TestUserInputQuestionAttachments(t *testing.T) {
	t.Parallel()
	adapter := newFakeCodexAdapter(t, "user_input_attachments")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
	providertest.StartTurn(t, ctx, sess, makeCodexTurnInput(threadID, pt, "ask with attachments", policy, ""))

	noteAtt := domain.ChatAttachment{ID: domain.NewAttachmentID(), Kind: domain.AttachmentKindFile, Name: "trace.log", Path: "/tmp/trace.log"}
	imgAtt := domain.ChatAttachment{ID: domain.NewAttachmentID(), Kind: domain.AttachmentKindImage, Name: "bug.png", Path: "/tmp/bug.png"}

	var gotText string
	timeout := time.After(5 * time.Second)
	for {
		ev := providertest.NextEventBefore(t, sess, timeout)
		if ev.Type == provider.EventRuntimeRequestUpdate && ev.RuntimeRequest != nil && ev.RuntimeRequest.Status == domain.RuntimeRequestPending {
			if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{
				RequestID:         ev.RuntimeRequest.ID,
				Answers:           domain.UserInputAnswers{"q_notes": "see trace"},
				Attachments:       []domain.ChatAttachment{noteAtt, imgAtt},
				AnswerAttachments: map[string][]string{"q_notes": {noteAtt.ID}, "q_only": {imgAtt.ID}},
			}); err != nil {
				t.Fatalf("respond question with attachments: %v", err)
			}
		}
		if ev.Message != nil && !ev.Message.Streaming && ev.Message.Role == domain.MessageRoleAssistant {
			gotText = ev.Message.Text
		}
		if ev.Type == provider.EventTurnTerminal {
			if ev.TerminalStatus != domain.RunStatusCompleted {
				t.Fatalf("expected completed turn, got %v", ev.TerminalStatus)
			}
			var got map[string]ToolUserInputAnswer
			if err := json.Unmarshal([]byte(gotText), &got); err != nil {
				t.Fatalf("decode echoed answers %q: %v", gotText, err)
			}
			wantNotes := []string{"see trace", provider.AttachmentNote(noteAtt)}
			if !slices.Equal(got["q_notes"].Answers, wantNotes) {
				t.Fatalf("q_notes answers = %#v, want %#v", got["q_notes"].Answers, wantNotes)
			}
			wantOnly := []string{provider.AttachmentNote(imgAtt)}
			if !slices.Equal(got["q_only"].Answers, wantOnly) {
				t.Fatalf("q_only answers = %#v, want %#v", got["q_only"].Answers, wantOnly)
			}
			return
		}
	}
}

func TestApprovalsShowTheExtraAccessTheyGrant(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, newFakeCodexAdapter(t, "command_extra_permissions"), threadID, policy)
	providertest.StartTurn(t, ctx, sess, makeCodexTurnInput(threadID, pt, "deploy", policy, ""))
	var prompts []string
	decision := domain.ApprovalAccept
	for {
		ev := providertest.NextEvent(t, sess)
		if ev.RuntimeRequest != nil && ev.RuntimeRequest.Status == domain.RuntimeRequestPending {
			prompts = append(prompts, ev.RuntimeRequest.Prompt)
			if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{RequestID: ev.RuntimeRequest.ID, Decision: &decision}); err != nil {
				t.Fatalf("RespondToRuntimeRequest: %v", err)
			}
		}
		if ev.Message != nil && !ev.Message.Streaming && ev.Message.Role == domain.MessageRoleAssistant {
			if ev.Message.Text != `{"decision":"accept"} error error` {
				t.Fatalf("Codex received %q, want the shown request accepted and both unshowable ones refused", ev.Message.Text)
			}
			break
		}
	}
	if len(prompts) != 1 || !strings.Contains(prompts[0], "write /outside/workspace") || !strings.Contains(prompts[0], "network") {
		t.Fatalf("the user must see the extra access a command asks for and nothing they cannot see, got prompts %q", prompts)
	}
}

func finishCodexTurn(t *testing.T, sess provider.SessionHandle, decide domain.ApprovalDecision) (text string, asked []domain.RequestKind, notices []string) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		ev := providertest.NextEventBefore(t, sess, timeout)
		if ev.Type == provider.EventRuntimeRequestUpdate && ev.RuntimeRequest != nil && ev.RuntimeRequest.Status == domain.RuntimeRequestPending {
			asked = append(asked, ev.RuntimeRequest.Kind)
			response := provider.RespondToRequestInput{RequestID: ev.RuntimeRequest.ID, Decision: &decide}
			if err := sess.RespondToRuntimeRequest(context.Background(), response); err != nil {
				t.Fatalf("RespondToRuntimeRequest: %v", err)
			}
		}
		if ev.Message != nil && !ev.Message.Streaming && ev.Message.Role == domain.MessageRoleAssistant {
			text = ev.Message.Text
		}
		if ev.TurnItem != nil && ev.TurnItem.Type == domain.TurnItemSystemNotice {
			notices = append(notices, ev.TurnItem.Text)
		}
		if ev.Type == provider.EventTurnTerminal {
			return text, asked, notices
		}
	}
}

func TestSubagentAndMCPRequestsReachTheUser(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		mode     domain.RuntimeMode
		decision domain.ApprovalDecision
		answers  string
		asked    []domain.RequestKind
	}{
		{"approved", domain.RuntimeModeApprovalRequired, domain.ApprovalAccept, "accept accept cancel",
			[]domain.RequestKind{domain.RequestKindCommand, domain.RequestKindMCPElicitation}},
		{"declined", domain.RuntimeModeApprovalRequired, domain.ApprovalDecline, "decline decline cancel",
			[]domain.RequestKind{domain.RequestKindCommand, domain.RequestKindMCPElicitation}},
		{"full access", domain.RuntimeModeFullAccess, domain.ApprovalAccept, "accept accept cancel",
			[]domain.RequestKind{domain.RequestKindCommand}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			adapter := newFakeCodexAdapter(t, "subagent_and_mcp_requests")
			ctx := context.Background()
			threadID := domain.NewThreadID()
			policy := provider.RuntimePolicy{RuntimeMode: tc.mode, Cwd: t.TempDir()}
			sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
			providertest.StartTurn(t, ctx, sess, makeCodexTurnInput(threadID, pt, "delegate", policy, ""))
			answers, asked, notices := finishCodexTurn(t, sess, tc.decision)
			if answers != tc.answers {
				t.Errorf("Codex received %q, want %q", answers, tc.answers)
			}
			if !slices.Equal(asked, tc.asked) {
				t.Errorf("user was asked %v, want %v", asked, tc.asked)
			}
			if len(notices) != 1 || !strings.Contains(notices[0], "tickets") {
				t.Errorf("expected a notice naming the server whose form was cancelled, got %q", notices)
			}
		})
	}
}

func TestOnlyUnknownThreadsBorrowTheRunningTurn(t *testing.T) {
	t.Parallel()
	adapter := newFakeCodexAdapter(t, "request_for_idle_thread")
	ctx := context.Background()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess := providertest.OpenSession(t, ctx, adapter, provider.OpenSessionInput{ThreadID: domain.NewThreadID(), RuntimePolicy: policy})
	var outcome string
	var asked []domain.RequestKind
	for range 2 {
		threadID := domain.NewThreadID()
		pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy})
		if err != nil {
			t.Fatalf("EnsureThread: %v", err)
		}
		providertest.StartTurn(t, ctx, sess, makeCodexTurnInput(threadID, pt, "work", policy, ""))
		outcome, asked, _ = finishCodexTurn(t, sess, domain.ApprovalAccept)
	}
	if outcome != "attached refused" || len(asked) != 1 {
		t.Fatalf("subagent and finished thread requests were %q and the user was asked %v", outcome, asked)
	}
}

func TestEarlyInterruptGatedOnTurnStarted(t *testing.T) {
	t.Parallel()
	adapter := newFakeCodexAdapter(t, "early_interrupt")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
	providertest.StartTurn(t, ctx, sess, makeCodexTurnInput(threadID, pt, "queued turn", policy, ""))

	if err := sess.InterruptTurn(ctx, provider.InterruptTurnInput{ProviderThread: pt}); err != nil {
		t.Fatalf("InterruptTurn: %v", err)
	}

	timeout := time.After(5 * time.Second)
	for {
		ev := providertest.NextEventBefore(t, sess, timeout)
		if ev.Type == provider.EventTurnTerminal {
			if ev.TerminalStatus != domain.RunStatusInterrupted {
				t.Fatalf("expected interrupted terminal status, got %+v", ev)
			}
			return
		}
	}
}

func TestStoppingATurnDoesNotWaitForCodexToReadItsStart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	reading, pidFile := filepath.Join(dir, "reading"), filepath.Join(dir, "pid")
	adapter := newFakeCodexAdapter(t, "stalled_input", "XOCODE_FAKE_GATE="+reading, "XOCODE_FAKE_PID_FILE="+pidFile)
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)

	startCtx, stop := context.WithCancel(ctx)
	started := make(chan error, 1)
	go func() {
		started <- sess.StartTurn(startCtx, makeCodexTurnInput(threadID, pt, strings.Repeat("x", 4<<20), policy, ""))
	}()
	codex := providertest.AwaitStalledProcess(t, reading, pidFile)
	stop()
	select {
	case err := <-started:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("StartTurn returned %v, want it cancelled", err)
		}
	case <-time.After(5 * time.Second):
		_ = codex.Kill()
		t.Fatal("StartTurn ignored its cancellation while Codex was not reading its input")
	}
}

func TestStartTimeoutStopsATurnCodexAlreadyStarted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, newFakeCodexAdapter(t, "start_reply_stalls"), threadID, policy)
	startCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	startErr := sess.StartTurn(startCtx, makeCodexTurnInput(threadID, pt, "accepted but unanswered", policy, ""))
	var adapterErr *provider.AdapterError
	if !errors.Is(startErr, context.DeadlineExceeded) || (errors.As(startErr, &adapterErr) && adapterErr.RefusedBeforePrompt) {
		t.Fatalf("a start whose delivery is unknown must time out without claiming Codex refused it, got %v", startErr)
	}

	nextCtx, cancelNext := context.WithTimeout(ctx, 2*time.Second)
	defer cancelNext()
	nextErr := sess.StartTurn(nextCtx, makeCodexTurnInput(threadID, pt, "sent while Codex is silent", policy, ""))
	if !errors.As(nextErr, &adapterErr) || !adapterErr.RefusedBeforePrompt {
		t.Fatalf("a prompt sent before Codex confirms the abandoned turn must be refused before it reaches Codex, got %v", nextErr)
	}
	if err := sess.(*Session).client.Request(nextCtx, "test/release", nil, nil); err != nil {
		t.Fatalf("releasing the stalled turn: %v", err)
	}

	for {
		ev := providertest.NextEvent(t, sess)
		if ev.Type != provider.EventTurnTerminal {
			continue
		}
		if ev.TerminalStatus != domain.RunStatusInterrupted || ev.ProviderTurn == nil || ev.ProviderTurn.NativeTurnRef == nil || ev.ProviderTurn.NativeTurnRef.NativeID != "codex_turn_1" {
			t.Fatalf("the turn Codex started must be stopped and settled, got %+v", ev)
		}
		if got := sess.ProviderSession().Status; got != domain.ProviderSessionReady {
			t.Fatalf("session should be ready after the abandoned turn settles, got %s", got)
		}
		break
	}
	providertest.StartTurn(t, ctx, sess, makeCodexTurnInput(threadID, pt, "after the abandoned turn settled", policy, ""))
}

func TestStartTimeoutEndsTheSessionWhenCodexNeverConfirmsTheTurn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	adapter := newFakeCodexAdapter(t, "start_reply_stalls")
	adapter.cfg.InterruptTimeout = 100 * time.Millisecond
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
	startCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if err := sess.StartTurn(startCtx, makeCodexTurnInput(threadID, pt, "never confirmed", policy, "")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("StartTurn should time out while Codex withholds its reply, got %v", err)
	}

	var terminals []provider.ProviderEvent
	for {
		ev := providertest.NextEvent(t, sess)
		if ev.Type == provider.EventTurnTerminal {
			terminals = append(terminals, ev)
		}
		if ev.Type == provider.EventSessionExited {
			break
		}
	}
	if len(terminals) != 1 || terminals[0].TerminalStatus != domain.RunStatusInterrupted {
		t.Fatalf("the turn Codex never confirmed must be settled as interrupted when the session ends, got %+v", terminals)
	}
	if err := sess.StartTurn(ctx, makeCodexTurnInput(threadID, pt, "sent after the abandon window", policy, "")); !errors.Is(err, provider.ErrSessionStopped) {
		t.Fatalf("a prompt after the abandon window must not reach the app-server that may still run the unconfirmed turn, got %v", err)
	}
}

type expiresOnceCodexReads struct {
	context.Context
	gate string
}

func (c expiresOnceCodexReads) Err() error {
	if _, err := os.Stat(c.gate); err == nil {
		return context.DeadlineExceeded
	}
	return nil
}

func TestStartCodexRefusesAsItsDeadlinePassesStaysARefusal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	gate := filepath.Join(t.TempDir(), "turn-start-read")
	sess, pt := providertest.OpenThread(t, ctx, newFakeCodexAdapter(t, "start_refused", "XOCODE_FAKE_GATE="+gate), threadID, policy)
	var refused *provider.AdapterError
	if err := sess.StartTurn(expiresOnceCodexReads{Context: ctx, gate: gate}, makeCodexTurnInput(threadID, pt, "refused", policy, "")); !errors.As(err, &refused) || !refused.RefusedBeforePrompt {
		t.Fatalf("a start Codex refused must be reported as refused even when its deadline passes as the refusal arrives, got %v", err)
	}
	if err := sess.StartTurn(ctx, makeCodexTurnInput(threadID, pt, "sent next", policy, "")); err != nil {
		t.Fatalf("the next prompt must reach the same app-server, got %v", err)
	}
	for {
		ev := providertest.NextEvent(t, sess)
		if ev.Type == provider.EventSessionExited {
			t.Fatalf("a start Codex refused must not end the session, got %+v", ev)
		}
		if ev.Type == provider.EventTurnTerminal {
			if ev.TerminalStatus != domain.RunStatusCompleted {
				t.Fatalf("the next prompt must run to completion, got %+v", ev)
			}
			return
		}
	}
}

func TestStartStoppedBeforeItIsSentKeepsTheSessionForTheNextPrompt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, newFakeCodexAdapter(t, "extra_items"), threadID, policy)
	stopped, stop := context.WithCancel(ctx)
	stop()
	var refused *provider.AdapterError
	if err := sess.StartTurn(stopped, makeCodexTurnInput(threadID, pt, "stopped before sending", policy, "")); !errors.Is(err, context.Canceled) || !errors.As(err, &refused) || !refused.RefusedBeforePrompt {
		t.Fatalf("a start stopped before it reached Codex must be refused before the prompt, got %v", err)
	}
	if err := sess.StartTurn(ctx, makeCodexTurnInput(threadID, pt, "sent next", policy, "")); err != nil {
		t.Fatalf("the next prompt must reach the same app-server, got %v", err)
	}
	for {
		ev := providertest.NextEvent(t, sess)
		if ev.Type == provider.EventSessionExited {
			t.Fatalf("a start Codex never received must not end the session, got %+v", ev)
		}
		if ev.Type != provider.EventTurnTerminal {
			continue
		}
		if ev.TerminalStatus != domain.RunStatusCompleted {
			t.Fatalf("the next prompt must run to completion, got %+v", ev)
		}
		return
	}
}

func TestStartTimeoutFailsTheForkSharingTheSessionWithTheReason(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	threadID, forkID := domain.NewThreadID(), domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	adapter := newFakeCodexAdapter(t, "close_mid_turn")
	adapter.cfg.InterruptTimeout = 50 * time.Millisecond
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
	forked, err := sess.ForkThread(ctx, provider.ForkThreadInput{SourceProviderThread: pt, TargetThreadID: forkID, RuntimePolicy: &policy})
	if err != nil {
		t.Fatalf("ForkThread: %v", err)
	}
	providertest.StartTurn(t, ctx, sess, makeCodexTurnInput(forkID, forked, "keeps running", policy, ""))
	startCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if err := sess.StartTurn(startCtx, makeCodexTurnInput(threadID, pt, "never confirmed", policy, "")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("StartTurn should time out while Codex withholds its reply, got %v", err)
	}

	terminals := make(map[domain.ThreadID]provider.ProviderEvent)
	exited := providertest.NextEvent(t, sess)
	for ; exited.Type != provider.EventSessionExited; exited = providertest.NextEvent(t, sess) {
		if exited.Type == provider.EventTurnTerminal {
			terminals[exited.ThreadID] = exited
		}
	}
	fork := terminals[forkID]
	if fork.TerminalStatus != domain.RunStatusFailed || fork.Failure == nil || fork.Failure.Message == "" {
		t.Fatalf("the fork's turn must fail with the reason its session ended, got %+v", fork)
	}
	if exited.Failure == nil || exited.Failure.Message != fork.Failure.Message {
		t.Fatalf("the session exit must carry the same reason as the failed fork, got %+v", exited)
	}
	if got := terminals[threadID].TerminalStatus; got != domain.RunStatusInterrupted {
		t.Fatalf("the timed-out turn must still settle as interrupted, got %s", got)
	}
}

func TestResumeOnlyReportsAMissingThreadAsLost(t *testing.T) {
	t.Parallel()
	adapter := newFakeCodexAdapter(t, "resume_errors")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess := providertest.OpenSession(t, ctx, adapter, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
	for nativeID, lost := range map[string]bool{"codex_thr_gone": true, "codex_thr_kept": false} {
		_, err := sess.ResumeThread(ctx, provider.ResumeThreadInput{ProviderThread: domain.ProviderThread{
			ID:              domain.NewProviderThreadID(),
			NativeThreadRef: &domain.ProviderRef{Driver: domain.DriverCodex, NativeID: nativeID, Strength: domain.NativeRefStrong},
		}})
		if err == nil || errors.Is(err, provider.ErrNativeThreadUnavailable) != lost {
			t.Fatalf("resuming %s returned %v, want lost=%v", nativeID, err, lost)
		}
	}
}

func TestSteerForkAndRollback(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	t.Setenv("XOCODE_FAKE_PID_FILE", pidFile)
	adapter := newFakeCodexAdapter(t, "steer")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
	in := makeCodexTurnInput(threadID, pt, "initial", policy, "")
	startCtx, startReturned := context.WithCancel(ctx)
	providertest.StartTurn(t, startCtx, sess, in)
	startReturned()
	providertest.AssertOwnProcessGroup(t, pidFile)

	var turnID domain.ProviderTurnID
	timeout := time.After(5 * time.Second)
	for {
		ev := providertest.NextEventBefore(t, sess, timeout)
		if ev.Type == provider.EventTurnStarted && ev.ProviderTurnID != nil {
			turnID = *ev.ProviderTurnID
			goto doSteer
		}
	}
doSteer:
	steerID := domain.NewMessageID()
	if err := sess.SteerTurn(ctx, provider.SteerTurnInput{
		ThreadID:       threadID,
		RunID:          in.RunID,
		ProviderThread: pt,
		ProviderTurnID: turnID,
		Message:        provider.TurnMessage{MessageID: steerID, Text: "also check docs"},
	}); err != nil {
		t.Fatalf("SteerTurn: %v", err)
	}

	var gotText string
	var gotNativeTurnID string
	var steered, finished bool
	for {
		ev := providertest.NextEventBefore(t, sess, timeout)
		if ev.Type == provider.EventMessageUpdated && ev.Message != nil && !ev.Message.Streaming {
			gotText = ev.Message.Text
		}
		if ev.Type == provider.EventSteerUpdated {
			if ev.MessageID == nil || *ev.MessageID != steerID {
				t.Fatalf("the steer update should name its message, got %v", ev.MessageID)
			}
			steered = true
		}
		if ev.Type == provider.EventTurnTerminal {
			if ev.ProviderTurn != nil && ev.ProviderTurn.NativeTurnRef != nil {
				gotNativeTurnID = ev.ProviderTurn.NativeTurnRef.NativeID
			}
			finished = true
		}
		if steered && finished {
			goto testForkRollback
		}
	}

testForkRollback:
	if gotText != "Steered: also check docs" {
		t.Fatalf("unexpected steered text: %q", gotText)
	}
	t1 := domain.ProviderTurn{
		ID:      turnID,
		Ordinal: 1,
		NativeTurnRef: &domain.ProviderRef{
			Driver:   domain.DriverCodex,
			NativeID: gotNativeTurnID,
			Strength: domain.NativeRefStrong,
		},
	}
	t2 := domain.ProviderTurn{
		ID:      domain.NewProviderTurnID(),
		Ordinal: 2,
		NativeTurnRef: &domain.ProviderRef{
			Driver:   domain.DriverCodex,
			NativeID: "codex_turn_2",
			Strength: domain.NativeRefStrong,
		},
	}
	forked, err := sess.ForkThread(ctx, provider.ForkThreadInput{
		SourceProviderThread: pt,
		SourceProviderTurns:  []domain.ProviderTurn{t1, t2},
		ProviderTurnID:       &turnID,
		TargetThreadID:       domain.NewThreadID(),
	})
	if err != nil {
		t.Fatalf("ForkThread: %v", err)
	}
	if forked.NativeThreadRef == nil || forked.NativeThreadRef.NativeID != "codex_thr_1_fork_"+gotNativeTurnID {
		t.Fatalf("unexpected forked native ref: %+v", forked.NativeThreadRef)
	}

	if err := sess.RollbackThread(ctx, provider.RollbackThreadInput{
		ProviderThread:      pt,
		ProviderThreadTurns: []domain.ProviderTurn{t1, t2},
		Target: provider.RollbackTarget{
			Type:         "provider_turn",
			ProviderTurn: &t1,
		},
	}); err != nil {
		t.Fatalf("RollbackThread: %v", err)
	}

	for _, mode := range []string{"revert_fallback", "revert_unknown_variant"} {
		fallbackAdapter := newFakeCodexAdapter(t, mode)
		fsess := providertest.OpenSession(t, ctx, fallbackAdapter, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
		saved := domain.ProviderThread{
			ID:              domain.NewProviderThreadID(),
			NativeThreadRef: &domain.ProviderRef{Driver: domain.DriverCodex, NativeID: "codex_thr_saved", Strength: domain.NativeRefStrong},
		}
		if err := fsess.RollbackThread(ctx, provider.RollbackThreadInput{
			ProviderThread:      saved,
			ProviderThreadTurns: []domain.ProviderTurn{t1, t2},
			Target: provider.RollbackTarget{
				Type:         "provider_turn",
				ProviderTurn: &t1,
			},
		}); err != nil {
			t.Fatalf("RollbackThread %s: %v", mode, err)
		}
	}
}

func TestRollbackCutsNativeHistoryRightAfterTheTarget(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	saved := domain.ProviderThread{
		ID:              domain.NewProviderThreadID(),
		NativeThreadRef: &domain.ProviderRef{Driver: domain.DriverCodex, NativeID: "codex_thr_saved", Strength: domain.NativeRefStrong},
	}
	turn := func(ordinal int, nativeID string) domain.ProviderTurn {
		if nativeID == "" {
			return domain.ProviderTurn{ID: domain.NewProviderTurnID(), Ordinal: ordinal, Status: domain.ProviderTurnFailed}
		}
		ref := &domain.ProviderRef{Driver: domain.DriverCodex, NativeID: nativeID, Strength: domain.NativeRefStrong}
		return domain.ProviderTurn{ID: domain.NewProviderTurnID(), Ordinal: ordinal, Status: domain.ProviderTurnCompleted, NativeTurnRef: ref}
	}
	cases := []struct {
		name   string
		turns  []domain.ProviderTurn
		target int
		kept   []string
	}{
		{"later records never reached Codex", []domain.ProviderTurn{turn(1, "codex_turn_1"), turn(2, ""), turn(3, ""), turn(4, "codex_turn_3")}, 0, []string{"codex_turn_1"}},
		{"target never reached Codex", []domain.ProviderTurn{turn(1, "codex_turn_1"), turn(2, ""), turn(3, "codex_turn_2"), turn(4, "codex_turn_3")}, 1, []string{"codex_turn_1"}},
		{"first turn never reached Codex", []domain.ProviderTurn{turn(1, ""), turn(2, "codex_turn_1"), turn(3, "codex_turn_2"), turn(4, "codex_turn_3")}, 0, []string{}},
		{"target missing from Codex history", []domain.ProviderTurn{turn(1, "codex_turn_unknown"), turn(2, "codex_turn_2")}, 0, nil},
	}
	for _, mode := range []string{"rollback", "revert_unknown_variant"} {
		for _, tc := range cases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				sess := providertest.OpenSession(t, ctx, newFakeCodexAdapter(t, mode), provider.OpenSessionInput{ThreadID: domain.NewThreadID(), RuntimePolicy: policy})
				err := sess.RollbackThread(ctx, provider.RollbackThreadInput{
					ProviderThread:      saved,
					ProviderThreadTurns: tc.turns,
					Target:              provider.RollbackTarget{Type: "provider_turn", ProviderTurn: &tc.turns[tc.target]},
				})
				if tc.kept == nil {
					if err == nil {
						t.Fatal("rollback must fail when the target turn is not in Codex history")
					}
					return
				}
				if err != nil {
					t.Fatalf("RollbackThread: %v", err)
				}
				var page ThreadTurnsListResult
				if err := sess.(*Session).client.Request(ctx, "thread/turns/list", ThreadTurnsListParams{ThreadID: "codex_thr_saved", Limit: 10, SortDirection: "asc"}, &page); err != nil {
					t.Fatalf("thread/turns/list: %v", err)
				}
				kept := []string{}
				for _, summary := range page.Data {
					kept = append(kept, summary.ID)
				}
				if !slices.Equal(kept, tc.kept) {
					t.Fatalf("Codex kept %v after the rollback, want %v", kept, tc.kept)
				}
			})
		}
	}
}

func TestResumeForkAndRollbackSurviveHistoryTooLargeToRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess := providertest.OpenSession(t, ctx, newFakeCodexAdapter(t, "huge_history"), provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
	long := domain.ProviderThread{
		ID:              domain.NewProviderThreadID(),
		NativeThreadRef: &domain.ProviderRef{Driver: domain.DriverCodex, NativeID: "codex_thr_long", Strength: domain.NativeRefStrong},
	}
	if _, err := sess.ResumeThread(ctx, provider.ResumeThreadInput{ThreadID: threadID, ProviderThread: long, RuntimePolicy: &policy}); err != nil {
		t.Fatalf("ResumeThread: %v", err)
	}
	if _, err := sess.ForkThread(ctx, provider.ForkThreadInput{SourceProviderThread: long, TargetThreadID: domain.NewThreadID(), RuntimePolicy: &policy}); err != nil {
		t.Fatalf("ForkThread: %v", err)
	}
	turns := []domain.ProviderTurn{
		{ID: domain.NewProviderTurnID(), Ordinal: 1, NativeTurnRef: &domain.ProviderRef{NativeID: "codex_turn_1"}},
		{ID: domain.NewProviderTurnID(), Ordinal: 2, NativeTurnRef: &domain.ProviderRef{NativeID: "codex_turn_2"}},
	}
	if err := sess.RollbackThread(ctx, provider.RollbackThreadInput{
		ProviderThread:      long,
		ProviderThreadTurns: turns,
		Target:              provider.RollbackTarget{Type: "provider_turn", ProviderTurn: &turns[0]},
	}); err != nil {
		t.Fatalf("RollbackThread: %v", err)
	}
}

func TestProcessCrashSettlementAndEventsClosed(t *testing.T) {
	t.Parallel()
	adapter := newFakeCodexAdapter(t, "crash_mid_turn")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}

	pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}
	providertest.StartTurn(t, ctx, sess, makeCodexTurnInput(threadID, pt, "crash", policy, ""))

	var (
		events           []provider.ProviderEvent
		toolSettledFail  bool
		reqExpired       bool
		terminalIdx      = -1
		sessionExitedIdx = -1
	)
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-sess.Events():
			if !ok {
				goto verify
			}
			idx := len(events)
			events = append(events, ev)
			if ev.Type == provider.EventTurnItemUpdated && ev.TurnItem != nil &&
				ev.TurnItem.Type == domain.TurnItemCommandExecution && ev.TurnItem.Status == domain.TurnItemStatusFailed {
				toolSettledFail = true
			}
			if ev.Type == provider.EventRuntimeRequestUpdate && ev.RuntimeRequest != nil &&
				ev.RuntimeRequest.Status == domain.RuntimeRequestExpired {
				reqExpired = true
			}
			if ev.Type == provider.EventTurnTerminal {
				terminalIdx = idx
			}
			if ev.Type == provider.EventSessionExited {
				sessionExitedIdx = idx
			}
		case <-timeout:
			t.Fatal("timed out waiting for Events() to close on subprocess crash")
		}
	}

verify:
	if !toolSettledFail {
		t.Fatal("expected open command execution settled as failed on crash")
	}
	if !reqExpired {
		t.Fatal("expected pending runtime request settled as expired on crash")
	}
	if terminalIdx < 0 || sessionExitedIdx < 0 || terminalIdx >= sessionExitedIdx {
		t.Fatalf("expected EventTurnTerminal (%d) before EventSessionExited (%d)", terminalIdx, sessionExitedIdx)
	}
	if events[terminalIdx].TerminalStatus != domain.RunStatusFailed || events[terminalIdx].ThreadDisposition != provider.ThreadDispositionBroken {
		t.Fatalf("unexpected crash terminal event: %+v", events[terminalIdx])
	}
	if events[terminalIdx].Failure == nil || !strings.Contains(events[terminalIdx].Failure.Message, "codex app-server crashed") {
		t.Fatalf("expected stderr diagnostic in crash failure, got %+v", events[terminalIdx].Failure)
	}
	if ref := events[terminalIdx].ProviderTurn.NativeTurnRef; ref == nil || ref.NativeID != "codex_turn_1" {
		t.Fatalf("the crashed turn Codex already started must keep its native turn, got %+v", ref)
	}
}

func TestUsageLimitClassification(t *testing.T) {
	t.Parallel()
	adapter := newFakeCodexAdapter(t, "usage_limit")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
	providertest.StartTurn(t, ctx, sess, makeCodexTurnInput(threadID, pt, "limit", policy, ""))

	timeout := time.After(5 * time.Second)
	for {
		ev := providertest.NextEventBefore(t, sess, timeout)
		if ev.Type == provider.EventTurnTerminal {
			if ev.TerminalStatus != domain.RunStatusFailed || ev.Failure == nil {
				t.Fatalf("expected failed terminal with Failure, got %+v", ev)
			}
			if ev.Failure.Class != domain.FailureClassUsageLimit {
				t.Fatalf("expected FailureClassUsageLimit, got %q", ev.Failure.Class)
			}
			if ev.Failure.ResetAt == nil {
				t.Fatal("expected ResetAt populated from account/rateLimits/updated")
			}
			return
		}
	}
}

func TestDefaultSentinelSymlinkCWDAndWireReplay(t *testing.T) {
	t.Parallel()
	if got := provider.NormalizeModelSlug("Default"); got != "" {
		t.Fatalf("NormalizeModelSlug(Default) = %q, want empty", got)
	}

	realDir := t.TempDir()
	realCanonical, err := filepath.EvalSymlinks(realDir)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	linkDir := filepath.Join(t.TempDir(), "codex-ws")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	adapter := newFakeCodexAdapter(t, "echo_cwd")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: linkDir}
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:       threadID,
		ModelSelection: domain.ModelSelection{Model: "Default"},
		RuntimePolicy:  policy,
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close(ctx)

	pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID:       threadID,
		ModelSelection: domain.ModelSelection{Model: "Default"},
		RuntimePolicy:  policy,
	})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}
	gotText := providertest.TurnReply(t, ctx, sess, makeCodexTurnInput(threadID, pt, "echo", policy, "Default"))
	if gotText != fmt.Sprintf("cwd=%s model=", realCanonical) {
		t.Fatalf("unexpected canonical cwd / stripped model: %q", gotText)
	}

	// Prose reset timestamp parsing replay test (proxy stripped rate-limit snapshot).
	failedAt := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	classified := ClassifyTurnError(&TurnErrorPayload{
		Message:        "You have reached your usage limit. Try again at 3:37 PM.",
		CodexErrorInfo: json.RawMessage(`"usageLimitExceeded"`),
	}, failedAt, nil)
	if classified.Class != "usage_limit" || classified.ResetAt == nil {
		t.Fatalf("expected usage_limit with parsed prose ResetAt, got %+v", classified)
	}
}

func TestCodexPolicyParamsNeverEmitsOnFailure(t *testing.T) {
	t.Parallel()
	// Valid AskForApproval enum variants per codex-cli 0.172.0 JSON schema (verified 2026-11-29).
	validApproval := map[string]bool{
		"untrusted":  true,
		"on-request": true,
		"granular":   true,
		"never":      true,
	}

	policies := []provider.RuntimePolicy{
		{RuntimeMode: domain.RuntimeModeApprovalRequired},
		{RuntimeMode: domain.RuntimeModeAutoAcceptEdits},
		{RuntimeMode: domain.RuntimeModeAuto},
		{RuntimeMode: domain.RuntimeModeFullAccess},
		{RuntimeMode: domain.RuntimeMode("unknown")},
		{RuntimeMode: domain.RuntimeModeAutoAcceptEdits, ApprovalPolicy: domain.ApprovalPolicyOnFailure},
	}

	for _, pol := range policies {
		approval, sandbox, reviewer := CodexPolicyParams(pol)
		if approval == "on-failure" {
			t.Fatalf("CodexPolicyParams(%+v) emitted rejected approvalPolicy 'on-failure'", pol)
		}
		if !validApproval[approval] {
			t.Fatalf("CodexPolicyParams(%+v) emitted invalid approvalPolicy %q", pol, approval)
		}
		if sandbox == "" || reviewer == "" {
			t.Fatalf("CodexPolicyParams(%+v) returned empty sandbox=%q or reviewer=%q", pol, sandbox, reviewer)
		}
	}

	approval, sandbox, reviewer := CodexPolicyParams(provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeAuto})
	if approval != "on-request" || sandbox != "workspace-write" || reviewer != "auto_review" {
		t.Fatalf("RuntimeModeAuto mismatch: approval=%q sandbox=%q reviewer=%q", approval, sandbox, reviewer)
	}

	adapter := NewAdapter(Config{})
	if !adapter.Capabilities().SupportsRuntimeMode(domain.RuntimeModeAuto) {
		t.Fatal("Codex capabilities must advertise RuntimeModeAuto")
	}
}

func TestCuratedCatalogAndDiscoverModels(t *testing.T) {
	t.Parallel()
	curated := CuratedModels()
	if len(curated) == 0 {
		t.Fatal("expected non-empty curated Codex catalog")
	}
	seen := make(map[string]struct{}, len(curated))
	defaultCount := 0
	for _, m := range curated {
		if m.ID == "" || m.DisplayName == "" {
			t.Fatalf("curated model missing ID or DisplayName: %+v", m)
		}
		if _, dup := seen[m.ID]; dup {
			t.Fatalf("duplicate curated model ID: %q", m.ID)
		}
		seen[m.ID] = struct{}{}
		if m.IsDefault {
			defaultCount++
		}
	}
	if defaultCount != 1 {
		t.Fatalf("expected 1 default model in curated Codex catalog, got %d", defaultCount)
	}

	adapter := newFakeCodexAdapter(t, "model_list")
	adapter.cfg.Models = []string{"custom/codex-slug"}
	cat, err := adapter.DiscoverModels(context.Background())
	if err != nil {
		t.Fatalf("DiscoverModels: %v", err)
	}
	if cat.Source != "live" {
		t.Fatalf("expected Source=live, got %q", cat.Source)
	}
	if cat.DefaultModel != "synth-codex-1" {
		t.Fatalf("DefaultModel = %q, want synth-codex-1", cat.DefaultModel)
	}
	if len(cat.Models) != 3 {
		t.Fatalf("expected 3 models (2 non-hidden paginated + 1 custom), got %d: %+v", len(cat.Models), cat.Models)
	}
	for _, m := range cat.Models {
		if m.ID == "synth-hidden" {
			t.Fatal("hidden model must be filtered from DiscoverModels")
		}
	}
	if !cat.Models[2].IsCustom || cat.Models[2].ID != "custom/codex-slug" {
		t.Fatalf("expected custom model merged with IsCustom=true, got %+v", cat.Models[2])
	}

	var hasServiceTier bool
	for _, opt := range cat.Models[1].Options {
		if opt.ID == "serviceTier" && len(opt.Choices) >= 2 {
			hasServiceTier = true
		}
	}
	if !hasServiceTier {
		t.Fatalf("expected additionalSpeedTiers fallback mapped to serviceTier: %+v", cat.Models[1].Options)
	}

	errAdapter := newFakeCodexAdapter(t, "model_list_error")
	fb, err := errAdapter.DiscoverModels(context.Background())
	if err != nil || fb.Source != "fallback" || len(fb.Models) == 0 {
		t.Fatalf("expected clean fallback on model/list error, got %+v err=%v", fb, err)
	}

	timeoutAdapter := newFakeCodexAdapter(t, "model_list_timeout")
	tCtx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	tfb, err := timeoutAdapter.DiscoverModels(tCtx)
	if err != nil || tfb.Source != "fallback" || len(tfb.Models) == 0 {
		t.Fatalf("expected clean fallback on timeout, got %+v err=%v", tfb, err)
	}
}

func TestTurnStartParamsOptionsAndCollaborationMode(t *testing.T) {
	t.Parallel()
	adapter := newFakeCodexAdapter(t, "inspect_turn_params")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	planPolicy := provider.RuntimePolicy{
		RuntimeMode:     domain.RuntimeModeAuto,
		InteractionMode: domain.InteractionModePlan,
		Cwd:             t.TempDir(),
	}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, planPolicy)

	in1 := makeCodexTurnInput(threadID, pt, "plan feature", planPolicy, "synth-codex-1")
	in1.ModelSelection.Options = map[string]any{"effort": "high", "fastMode": true}
	raw1 := providertest.TurnReply(t, ctx, sess, in1)
	var got1 TurnStartParams
	if err := json.Unmarshal([]byte(raw1), &got1); err != nil {
		t.Fatalf("unmarshal turn 1 params (%q): %v", raw1, err)
	}
	if got1.Effort != "high" || got1.ServiceTier != "priority" || got1.Summary != "auto" || got1.ApprovalsReviewer != "auto_review" {
		t.Fatalf("unexpected turn 1 options: %+v", got1)
	}
	if got1.CollaborationMode == nil || got1.CollaborationMode.Mode != "plan" ||
		got1.CollaborationMode.Settings["model"] != "synth-codex-1" ||
		got1.CollaborationMode.Settings["reasoning_effort"] != "high" {
		t.Fatalf("unexpected plan collaborationMode: %+v", got1.CollaborationMode)
	}

	defaultPolicy := planPolicy
	defaultPolicy.InteractionMode = domain.InteractionModeDefault
	in2 := makeCodexTurnInput(threadID, pt, "implement feature", defaultPolicy, "synth-codex-1")
	in2.RunOrdinal = 2
	in2.ProviderTurnOrdinal = 2
	in2.ModelSelection.Options = map[string]any{"reasoningEffort": "medium", "serviceTier": "default"}
	raw2 := providertest.TurnReply(t, ctx, sess, in2)
	var got2 TurnStartParams
	if err := json.Unmarshal([]byte(raw2), &got2); err != nil {
		t.Fatalf("unmarshal turn 2 params (%q): %v", raw2, err)
	}
	if got2.Effort != "medium" || got2.ServiceTier != "default" {
		t.Fatalf("unexpected turn 2 options: %+v", got2)
	}
	if got2.CollaborationMode == nil || got2.CollaborationMode.Mode != "default" ||
		got2.CollaborationMode.Settings["model"] != "synth-codex-1" ||
		got2.CollaborationMode.Settings["reasoning_effort"] != "medium" {
		t.Fatalf("expected default collaborationMode when exiting plan mode: %+v", got2.CollaborationMode)
	}
}

func TestApprovedCommandsCanWriteWithoutTrustingTheProject(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		mode          domain.RuntimeMode
		interaction   domain.InteractionMode
		approval      string
		threadSandbox string
		turnSandbox   string
	}{
		{"supervised", domain.RuntimeModeApprovalRequired, domain.InteractionModeDefault, "untrusted", "read-only", "workspaceWrite"},
		{"supervised plan", domain.RuntimeModeApprovalRequired, domain.InteractionModePlan, "untrusted", "read-only", "readOnly"},
		{"full access", domain.RuntimeModeFullAccess, domain.InteractionModeDefault, "never", "danger-full-access", "dangerFullAccess"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			threadID := domain.NewThreadID()
			policy := provider.RuntimePolicy{RuntimeMode: tc.mode, InteractionMode: tc.interaction, Cwd: t.TempDir()}
			sess, pt := providertest.OpenThread(t, ctx, newFakeCodexAdapter(t, "inspect_turn_params"), threadID, policy)
			providertest.StartTurn(t, ctx, sess, makeCodexTurnInput(threadID, pt, "write it", policy, "synth-codex-1"))
			echoed, _, _ := finishCodexTurn(t, sess, domain.ApprovalAccept)
			var sent struct {
				TurnStartParams
				ThreadSandbox string `json:"threadSandbox"`
			}
			if err := json.Unmarshal([]byte(echoed), &sent); err != nil {
				t.Fatalf("unmarshal turn params (%q): %v", echoed, err)
			}
			turnPolicy, _ := sent.SandboxPolicy.(map[string]any)
			if sent.ApprovalPolicy != tc.approval || sent.ThreadSandbox != tc.threadSandbox || turnPolicy["type"] != tc.turnSandbox {
				t.Fatalf("got approval=%q thread sandbox=%q turn sandbox=%v", sent.ApprovalPolicy, sent.ThreadSandbox, sent.SandboxPolicy)
			}
		})
	}
}

func TestMapCodexModelListItemsLegacyClassification(t *testing.T) {
	t.Parallel()
	items := []ModelListItem{
		{ID: "gpt-6.2-sol", Model: "gpt-6.2-sol", DisplayName: "GPT-6.2 Sol", IsDefault: true},
		{ID: "gpt-6.2-astra", Model: "gpt-6.2-astra", DisplayName: "GPT-6.2 Astra"},
		{ID: "gpt-6.1-terra", Model: "gpt-6.1-terra", DisplayName: "GPT-6.1 Terra"},
		{ID: "gpt-6.1-sol", Model: "gpt-6.1-sol", DisplayName: "GPT-6.1 Sol"},
		{ID: "gpt-6-astra", Model: "gpt-6-astra", DisplayName: "GPT-6 Astra"},
		{ID: "gpt-6-luna", Model: "gpt-6-luna", DisplayName: "GPT-6 Luna"},
		{ID: "gpt-6.3-sol", Model: "gpt-6.3-sol", DisplayName: "GPT-6.3 Sol"},
		{ID: "gpt-7-sol", Model: "gpt-7-sol", DisplayName: "GPT-7 Sol"},
		{ID: "gpt-6-sol", Model: "gpt-6-sol", DisplayName: "GPT-6 Sol"},
		{ID: "gpt-5.6-sol", Model: "gpt-5.6-sol", DisplayName: "GPT-5.6 Sol"},
		{ID: "gpt-5.6-terra", Model: "gpt-5.6-terra", DisplayName: "GPT-5.6 Terra"},
		{ID: "gpt-5.6-luna", Model: "gpt-5.6-luna", DisplayName: "GPT-5.6 Luna"},
	}

	models, defSlug := mapCodexModelListItems(items)
	if defSlug != "gpt-6.2-sol" {
		t.Fatalf("defaultSlug = %q, want gpt-6.2-sol", defSlug)
	}

	wantLegacy := map[string]bool{
		"gpt-6.2-sol":   false,
		"gpt-6.2-astra": false,
		"gpt-6.1-terra": false,
		"gpt-6.1-sol":   false,
		"gpt-6-astra":   false,
		"gpt-6-luna":    false,
		"gpt-6.3-sol":   false,
		"gpt-7-sol":     false,
		"gpt-6-sol":     true,
		"gpt-5.6-sol":   true,
		"gpt-5.6-terra": true,
		"gpt-5.6-luna":  true,
	}
	for _, m := range models {
		want, ok := wantLegacy[m.ID]
		if !ok {
			t.Fatalf("unexpected model ID %q", m.ID)
		}
		if m.IsLegacy != want {
			t.Errorf("model %q IsLegacy = %v, want %v", m.ID, m.IsLegacy, want)
		}
	}

	defLegacyModels, _ := mapCodexModelListItems([]ModelListItem{
		{ID: "gpt-5.6-terra", Model: "gpt-5.6-terra", DisplayName: "GPT-5.6 Terra", IsDefault: true},
		{ID: "gpt-6-sol", Model: "gpt-6-sol", DisplayName: "GPT-6 Sol"},
	})
	for _, m := range defLegacyModels {
		if m.ID == "gpt-5.6-terra" && (!m.IsDefault || m.IsLegacy) {
			t.Fatalf("default Codex model must remain non-legacy: %+v", m)
		}
		if m.ID == "gpt-6-sol" && !m.IsLegacy {
			t.Fatalf("non-default legacy Codex model must be marked legacy: %+v", m)
		}
	}
}

func TestAttachmentsReachTurnsAndSteers(t *testing.T) {
	t.Parallel()
	adapter := newFakeCodexAdapter(t, "attachments")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)

	image := domain.ChatAttachment{ID: domain.NewAttachmentID(), Kind: domain.AttachmentKindImage, Name: "shot.png", Path: "/attached/shot.png", MimeType: "image/png"}
	file := domain.ChatAttachment{ID: domain.NewAttachmentID(), Kind: domain.AttachmentKindFile, Name: "notes.txt", Path: "/attached/notes.txt"}
	input := makeCodexTurnInput(threadID, pt, "look", policy, "")
	input.Message.Attachments = []domain.ChatAttachment{image, file}
	providertest.StartTurn(t, ctx, sess, input)
	var turnID domain.ProviderTurnID
	for turnID == "" {
		ev := providertest.NextEvent(t, sess)
		if ev.Type == provider.EventTurnStarted && ev.ProviderTurnID != nil {
			turnID = *ev.ProviderTurnID
		}
	}
	if err := sess.SteerTurn(ctx, provider.SteerTurnInput{
		ThreadID:       threadID,
		RunID:          input.RunID,
		ProviderThread: pt,
		ProviderTurnID: turnID,
		Message:        provider.TurnMessage{MessageID: domain.NewMessageID(), Attachments: []domain.ChatAttachment{image}},
	}); err != nil {
		t.Fatalf("SteerTurn: %v", err)
	}

	report, _, _ := finishCodexTurn(t, sess, domain.ApprovalDecline)
	var sent [][]UserInputItem
	if err := json.Unmarshal([]byte(report), &sent); err != nil || len(sent) != 2 {
		t.Fatalf("decode %q: %v", report, err)
	}
	started, steered := sent[0], sent[1]
	if len(started) != 2 || started[1].Type != "localImage" || started[1].Path != image.Path {
		t.Fatalf("the turn should send the image by path, got %+v", started)
	}
	if !strings.Contains(started[0].Text, provider.AttachmentNote(file)) || !strings.Contains(started[0].Text, "look") || strings.Contains(started[0].Text, image.Path) {
		t.Fatalf("the turn text should name only the other file, got %q", started[0].Text)
	}
	if len(steered) != 1 || steered[0].Type != "localImage" || steered[0].Path != image.Path {
		t.Fatalf("an image-only steer should send just the image, got %+v", steered)
	}
}

func TestAgentToolsReachCodexThreadsAndOnlyTheirConfirmationsAreAutomatic(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	custom := strings.Repeat("保留上下文", provider.CodexAdditionalContextValueMaxBytes/5) + " end of instructions"
	for _, tools := range []*provider.ToolServer{{ForgeAvailable: true, CustomInstructions: custom, URL: "http://127.0.0.1:4/mcp", Token: "tool-secret"}, nil} {
		t.Run(fmt.Sprintf("offered=%t", tools != nil), func(t *testing.T) {
			threadID := domain.NewThreadID()
			sess := providertest.OpenSession(t, ctx, newFakeCodexAdapter(t, "tool_server"), provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
			thread, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy, Tools: tools})
			if err != nil {
				t.Fatalf("EnsureThread: %v", err)
			}
			if _, err := sess.ResumeThread(ctx, provider.ResumeThreadInput{ThreadID: threadID, ProviderThread: thread, Tools: tools}); err != nil {
				t.Fatalf("ResumeThread: %v", err)
			}
			if _, err := sess.ForkThread(ctx, provider.ForkThreadInput{SourceProviderThread: thread, TargetThreadID: domain.NewThreadID(), Tools: tools}); err != nil {
				t.Fatalf("ForkThread: %v", err)
			}
			turns := []domain.ProviderTurn{
				{ID: domain.NewProviderTurnID(), ProviderThreadID: thread.ID, Ordinal: 1, NativeTurnRef: &domain.ProviderRef{NativeID: "codex_turn_1"}},
				{ID: domain.NewProviderTurnID(), ProviderThreadID: thread.ID, Ordinal: 2, NativeTurnRef: &domain.ProviderRef{NativeID: "codex_turn_2"}},
			}
			target := provider.RollbackTarget{Type: "provider_turn", ProviderTurn: &turns[0]}
			if err := sess.RollbackThread(ctx, provider.RollbackThreadInput{ProviderThread: thread, ProviderThreadTurns: turns, Target: target, Tools: tools}); err != nil {
				t.Fatalf("RollbackThread: %v", err)
			}
			providertest.StartTurn(t, ctx, sess, makeCodexTurnInput(threadID, thread, "delegate this", policy, ""))
			text, asked, notices := finishCodexTurn(t, sess, domain.ApprovalDecline)
			var report struct {
				Offered []string                          `json:"offered"`
				Context map[string]AdditionalContextEntry `json:"context"`
				Answers []string                          `json:"answers"`
			}
			if err := json.Unmarshal([]byte(text), &report); err != nil {
				t.Fatalf("decode report %q: %v", text, err)
			}

			if tools != nil {
				var instructions strings.Builder
				for _, key := range slices.Sorted(maps.Keys(report.Context)) {
					entry := report.Context[key]
					if len(entry.Value) > provider.CodexAdditionalContextValueMaxBytes {
						t.Fatalf("context %s is too large to send (%d bytes)", key, len(entry.Value))
					}
					instructions.WriteString(entry.Value)
				}
				if !strings.Contains(instructions.String(), custom) {
					t.Fatal("the provider did not receive the complete custom instructions")
				}
			}

			wantAnswers, wantAsked := []string{"accept", "cancel", "decline"}, 1
			if tools == nil {
				wantAnswers, wantAsked = []string{"decline", "cancel", "decline"}, 2
			}
			if !slices.Equal(report.Answers, wantAnswers) || len(asked) != wantAsked || len(notices) != 1 {
				t.Fatalf("answers=%v asked=%v notices=%v, want answers %v and %d questions", report.Answers, asked, notices, wantAnswers, wantAsked)
			}
			var methods []string
			for _, entry := range report.Offered {
				method, raw, _ := strings.Cut(entry, " ")
				methods = append(methods, method)
				if tools == nil {
					if raw != "" {
						t.Fatalf("%s should not configure a tool server: %s", method, raw)
					}
					continue
				}
				var config map[string]json.RawMessage
				if err := json.Unmarshal([]byte(raw), &config); err != nil {
					t.Fatalf("%s config %q: %v", method, raw, err)
				}
				var server struct {
					URL     string            `json:"url"`
					Headers map[string]string `json:"http_headers"`
				}
				if err := json.Unmarshal(config["mcp_servers."+provider.ToolServerName], &server); err != nil {
					t.Fatalf("%s mcp_servers.%s: %v", method, provider.ToolServerName, err)
				}
				if server.URL != tools.URL || server.Headers["Authorization"] != tools.Authorization() {
					t.Fatalf("%s should offer the tool server: %s", method, raw)
				}
			}
			if want := []string{"thread/start", "thread/resume", "thread/fork", "thread/resume"}; !slices.Equal(methods, want) {
				t.Fatalf("thread requests = %v, want %v", methods, want)
			}
		})
	}
}

func startSubagentTurn(t *testing.T, mode string, extraEnv ...string) (provider.SessionHandle, provider.StartTurnInput) {
	t.Helper()
	adapter := newFakeCodexAdapter(t, mode, extraEnv...)
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, thread := providertest.OpenThread(t, ctx, adapter, threadID, policy)
	input := makeCodexTurnInput(threadID, thread, "delegate", policy, "")
	providertest.StartTurn(t, ctx, sess, input)
	return sess, input
}

func TestChildAgentsAreReportedAsSubagentsThatCanAskForApproval(t *testing.T) {
	t.Parallel()
	gate := filepath.Join(t.TempDir(), "asked")
	sess, input := startSubagentTurn(t, "subagents", "XOCODE_FAKE_GATE="+gate)
	started := providertest.CheckSubagentApprovals(t, sess, input, gate, "explore", "agent report: accept accept")
	if started.Model != "agent-model" {
		t.Fatalf("unexpected subagent model: %+v", started)
	}
}

func TestInterruptingAThreadStopsItsChildAgents(t *testing.T) {
	t.Parallel()
	sess, input := startSubagentTurn(t, "subagent_interrupt")
	for providertest.NextEvent(t, sess).Type != provider.EventTurnTerminal {
	}
	if err := sess.InterruptTurn(context.Background(), provider.InterruptTurnInput{ProviderThread: input.ProviderThread}); err != nil {
		t.Fatalf("InterruptTurn: %v", err)
	}
	for {
		if ev := providertest.NextEvent(t, sess); ev.Subagent != nil && !ev.Subagent.IsRunning() {
			if ev.Subagent.Status != domain.SubagentStatusInterrupted {
				t.Fatalf("the child agent should be interrupted: %+v", ev.Subagent)
			}
			return
		}
	}
}

func TestCodexClassifyAuthErrorAndCapabilitiesAlignment(t *testing.T) {
	t.Parallel()
	classified := ClassifyTurnError(&TurnErrorPayload{
		Message:        "Unauthorized: invalid API key",
		CodexErrorInfo: json.RawMessage(`{"unauthorized":{"httpStatusCode":401}}`),
	}, time.Now(), nil)
	if classified.Class != string(domain.FailureClassPermissionError) || classified.Retryable {
		t.Fatalf("expected non-retryable permission_error for 401, got %+v", classified)
	}
	if !strings.Contains(classified.Message, "codex login") {
		t.Fatalf("expected actionable login hint in auth error message, got %q", classified.Message)
	}

	caps := NewAdapter(Config{}).Capabilities()
	if !caps.Threads.CanReadThreadSnapshot || !caps.Subagents.SupportsSubagents ||
		!caps.Subagents.ExposesSubagentThreadIDs || !caps.Subagents.EmitsSubagentLifecycle ||
		!caps.Approvals.ApprovalsCanOriginateFromSubagent {
		t.Fatalf("Codex capabilities must reflect implemented snapshot and subagent support: %+v", caps)
	}
}

func TestCodexUserInputDeclineCancelsRequest(t *testing.T) {
	t.Parallel()
	adapter := newFakeCodexAdapter(t, "user_input_decline")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)

	input := makeCodexTurnInput(threadID, pt, "ask me", policy, "")
	providertest.StartTurn(t, ctx, sess, input)

	var questionCancelled bool
	timeout := time.After(5 * time.Second)
	for {
		ev := providertest.NextEventBefore(t, sess, timeout)
		if ev.Type == provider.EventRuntimeRequestUpdate && ev.RuntimeRequest != nil {
			req := ev.RuntimeRequest
			if req.Status == domain.RuntimeRequestPending {
				if req.Kind == domain.RequestKindUserInput {
					dec := domain.ApprovalDecline
					if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{RequestID: req.ID, Decision: &dec}); err != nil {
						t.Fatalf("decline user input: %v", err)
					}
				} else {
					dec := domain.ApprovalAccept
					if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{RequestID: req.ID, Decision: &dec}); err != nil {
						t.Fatalf("accept approval: %v", err)
					}
				}
			} else if req.Kind == domain.RequestKindUserInput && req.Status == domain.RuntimeRequestCancelled {
				questionCancelled = true
			}
		}
		if ev.Type == provider.EventTurnTerminal {
			if !questionCancelled {
				t.Fatal("expected declined user input request to settle as cancelled")
			}
			return
		}
	}
}

func TestCodexSecretQuestionsAreRefusedWithoutAskingTheUser(t *testing.T) {
	t.Parallel()
	adapter := newFakeCodexAdapter(t, "secret_user_input")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
	providertest.StartTurn(t, ctx, sess, makeCodexTurnInput(threadID, pt, "deploy", policy, ""))

	timeout := time.After(5 * time.Second)
	for {
		ev := providertest.NextEventBefore(t, sess, timeout)
		if ev.RuntimeRequest != nil {
			t.Fatalf("a secret question must not be asked as an ordinary question: %+v", *ev.RuntimeRequest)
		}
		if ev.Type == provider.EventTurnTerminal {
			if ev.TerminalStatus != domain.RunStatusCompleted {
				t.Fatalf("Codex should be told the secret question was refused, turn ended %s", ev.TerminalStatus)
			}
			return
		}
	}
}

func TestCodexPlanModeAppliesWithoutExplicitModel(t *testing.T) {
	t.Parallel()
	adapter := newFakeCodexAdapter(t, "inspect_turn_params")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	planPolicy := provider.RuntimePolicy{
		RuntimeMode:     domain.RuntimeModeAuto,
		InteractionMode: domain.InteractionModePlan,
		Cwd:             t.TempDir(),
	}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, planPolicy)

	in := makeCodexTurnInput(threadID, pt, "plan without model", planPolicy, "")
	raw := providertest.TurnReply(t, ctx, sess, in)
	var got TurnStartParams
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("unmarshal turn params (%q): %v", raw, err)
	}
	if got.CollaborationMode == nil || got.CollaborationMode.Mode != "plan" {
		t.Fatalf("expected plan collaborationMode even with unset model, got %+v", got.CollaborationMode)
	}
	if got.CollaborationMode.Settings["model"] == "" {
		t.Fatalf("plan collaborationMode must include a non-empty settings.model, got %+v", got.CollaborationMode.Settings)
	}
}

func TestCodexPermissionsApprovalEntriesAndEchoBack(t *testing.T) {
	t.Parallel()
	adapter := newFakeCodexAdapter(t, "permissions_entries")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
	providertest.StartTurn(t, ctx, sess, makeCodexTurnInput(threadID, pt, "request entries", policy, ""))

	var req *domain.RuntimeRequest
	var echoed string
	timeout := time.After(5 * time.Second)
	for {
		ev := providertest.NextEventBefore(t, sess, timeout)
		if ev.Type == provider.EventRuntimeRequestUpdate && ev.RuntimeRequest != nil && ev.RuntimeRequest.Status == domain.RuntimeRequestPending {
			copyReq := *ev.RuntimeRequest
			req = &copyReq
			dec := domain.ApprovalAcceptForSession
			if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{RequestID: req.ID, Decision: &dec}); err != nil {
				t.Fatalf("RespondToRuntimeRequest: %v", err)
			}
		}
		if ev.Type == provider.EventMessageUpdated && ev.Message != nil && !ev.Message.Streaming {
			echoed = ev.Message.Text
		}
		if ev.Type == provider.EventTurnTerminal {
			goto verify
		}
	}
verify:
	if req == nil {
		t.Fatal("expected pending permissions runtime request")
	}
	if req.Kind != domain.RequestKindFileChange {
		t.Fatalf("expected RequestKindFileChange for fileSystem.entries, got %q", req.Kind)
	}
	if !strings.Contains(req.Prompt, "write /tmp/out") || !strings.Contains(req.Prompt, "write project_roots/out") {
		t.Fatalf("expected prompt to include path and special entries, got %q", req.Prompt)
	}
	if !strings.Contains(echoed, `"globScanMaxDepth":3`) || !strings.Contains(echoed, `"/tmp/out"`) || !strings.Contains(echoed, `"project_roots"`) || !strings.Contains(echoed, `"scope":"session"`) {
		t.Fatalf("expected full permissions JSON echoed back with session scope, got %s", echoed)
	}
}

func TestCodexCloseDuringActiveTurnSettlesAsInterrupted(t *testing.T) {
	t.Parallel()
	adapter := newFakeCodexAdapter(t, "close_mid_turn")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}
	providertest.StartTurn(t, ctx, sess, makeCodexTurnInput(threadID, pt, "stay open", policy, ""))
	for {
		ev := providertest.NextEvent(t, sess)
		if ev.Type == provider.EventTurnItemUpdated && ev.TurnItem != nil && ev.TurnItem.Type == domain.TurnItemCommandExecution {
			break
		}
	}
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	var terminal *provider.ProviderEvent
	for ev := range sess.Events() {
		if ev.Type == provider.EventTurnTerminal {
			copyEv := ev
			terminal = &copyEv
		}
	}
	if terminal == nil {
		t.Fatal("expected EventTurnTerminal on Close")
	}
	if terminal.TerminalStatus != domain.RunStatusInterrupted || terminal.Failure != nil {
		t.Fatalf("intentional Close must settle active turn as interrupted without failure, got status=%s failure=%+v", terminal.TerminalStatus, terminal.Failure)
	}
}

func TestCodexResumePopulatesModelAndPreservesReviewerAndServiceTier(t *testing.T) {
	t.Parallel()
	adapter := newFakeCodexAdapter(t, "resume_plan_mode")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	planPolicy := provider.RuntimePolicy{
		RuntimeMode:     domain.RuntimeModeAuto,
		InteractionMode: domain.InteractionModePlan,
		Cwd:             t.TempDir(),
	}
	sess := providertest.OpenSession(t, ctx, adapter, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: planPolicy})

	existing := domain.ProviderThread{
		ID:              domain.NewProviderThreadID(),
		Driver:          domain.DriverCodex,
		NativeThreadRef: &domain.ProviderRef{Driver: domain.DriverCodex, NativeID: "codex_existing_1", Strength: domain.NativeRefStrong},
	}
	sel := domain.ModelSelection{
		InstanceID: "codex",
		Options:    map[string]any{"fastMode": true},
	}
	resumed, err := sess.ResumeThread(ctx, provider.ResumeThreadInput{
		ThreadID:       threadID,
		ProviderThread: existing,
		RuntimePolicy:  &planPolicy,
		ModelSelection: &sel,
	})
	if err != nil {
		t.Fatalf("ResumeThread: %v", err)
	}
	if _, err := sess.ForkThread(ctx, provider.ForkThreadInput{
		SourceProviderThread: resumed,
		TargetThreadID:       domain.NewThreadID(),
		RuntimePolicy:        &planPolicy,
		ModelSelection:       &sel,
	}); err != nil {
		t.Fatalf("ForkThread: %v", err)
	}

	providertest.StartTurn(t, ctx, sess, makeCodexTurnInput(threadID, resumed, "plan after resume", planPolicy, ""))
	echoed, _, _ := finishCodexTurn(t, sess, domain.ApprovalAccept)
	var sent struct {
		TurnStartParams
		Offered []string `json:"offered"`
	}
	if err := json.Unmarshal([]byte(echoed), &sent); err != nil {
		t.Fatalf("unmarshal echoed params (%q): %v", echoed, err)
	}
	if sent.CollaborationMode == nil || sent.CollaborationMode.Mode != "plan" || sent.CollaborationMode.Settings["model"] != "resumed-codex-model" {
		t.Fatalf("expected plan collaborationMode using resumed thread model, got %+v", sent.CollaborationMode)
	}
	var sawResume, sawFork bool
	for _, entry := range sent.Offered {
		if strings.HasPrefix(entry, "resume_params ") {
			sawResume = true
			if !strings.Contains(entry, `"approvalsReviewer":"auto_review"`) || !strings.Contains(entry, `"serviceTier":"priority"`) {
				t.Fatalf("ResumeThread must preserve approvalsReviewer and serviceTier, got %s", entry)
			}
		}
		if strings.HasPrefix(entry, "fork_params ") {
			sawFork = true
			if !strings.Contains(entry, `"approvalsReviewer":"auto_review"`) || !strings.Contains(entry, `"serviceTier":"priority"`) {
				t.Fatalf("ForkThread must preserve approvalsReviewer and serviceTier, got %s", entry)
			}
		}
	}
	if !sawResume || !sawFork {
		t.Fatalf("expected both resume_params and fork_params recorded, got %v", sent.Offered)
	}
}

func TestDefaultModelTurnUsesItsOwnThreadsModel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	firstID := domain.NewThreadID()
	sess, first := providertest.OpenThread(t, ctx, newFakeCodexAdapter(t, "resume_plan_mode"), firstID, policy)
	providertest.StartTurn(t, ctx, sess, makeCodexTurnInput(firstID, first, "explicit", policy, "other-thread-model"))
	finishCodexTurn(t, sess, domain.ApprovalAccept)

	secondID := domain.NewThreadID()
	second, err := sess.ResumeThread(ctx, provider.ResumeThreadInput{
		ThreadID: secondID,
		ProviderThread: domain.ProviderThread{
			ID:              domain.NewProviderThreadID(),
			NativeThreadRef: &domain.ProviderRef{Driver: domain.DriverCodex, NativeID: "codex_other_thread", Strength: domain.NativeRefStrong},
		},
		RuntimePolicy: &policy,
	})
	if err != nil {
		t.Fatalf("ResumeThread: %v", err)
	}
	providertest.StartTurn(t, ctx, sess, makeCodexTurnInput(secondID, second, "default", policy, ""))
	echoed, _, _ := finishCodexTurn(t, sess, domain.ApprovalAccept)
	var sent TurnStartParams
	if err := json.Unmarshal([]byte(echoed), &sent); err != nil {
		t.Fatalf("unmarshal echoed params (%q): %v", echoed, err)
	}
	if sent.CollaborationMode == nil || sent.CollaborationMode.Settings["model"] != "resumed-codex-model" {
		t.Fatalf("a Default turn must run on its own thread's model, got %+v", sent.CollaborationMode)
	}
}

func TestCodexClearingFastModeAndEffortResetsPriorValues(t *testing.T) {
	t.Parallel()
	adapter := newFakeCodexAdapter(t, "inspect_turn_params")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)

	in1 := makeCodexTurnInput(threadID, pt, "turn 1", policy, "synth-codex-1")
	in1.ModelSelection.Options = map[string]any{"effort": "high", "fastMode": true}
	providertest.StartTurn(t, ctx, sess, in1)
	finishCodexTurn(t, sess, domain.ApprovalAccept)

	in2 := makeCodexTurnInput(threadID, pt, "turn 2", policy, "synth-codex-1")
	in2.RunOrdinal = 2
	in2.ProviderTurnOrdinal = 2
	in2.ModelSelection.Options = map[string]any{"fastMode": false}
	providertest.StartTurn(t, ctx, sess, in2)
	echoed2, _, _ := finishCodexTurn(t, sess, domain.ApprovalAccept)
	var got2 TurnStartParams
	if err := json.Unmarshal([]byte(echoed2), &got2); err != nil {
		t.Fatalf("unmarshal turn 2 (%q): %v", echoed2, err)
	}
	if got2.ServiceTier != "default" {
		t.Fatalf("clearing fastMode must send serviceTier=default, got %q", got2.ServiceTier)
	}
	if got2.CollaborationMode == nil {
		t.Fatalf("clearing prior effort must send collaborationMode with reasoning_effort=null, got nil")
	}
	if val, present := got2.CollaborationMode.Settings["reasoning_effort"]; !present || val != nil {
		t.Fatalf("expected collaborationMode.settings.reasoning_effort=nil, got present=%v val=%v", present, val)
	}
}

func TestCodexExtraItemsProjection(t *testing.T) {
	t.Parallel()
	adapter := newFakeCodexAdapter(t, "extra_items")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
	providertest.StartTurn(t, ctx, sess, makeCodexTurnInput(threadID, pt, "extras", policy, ""))

	var items []domain.TurnItem
	timeout := time.After(5 * time.Second)
	for {
		ev := providertest.NextEventBefore(t, sess, timeout)
		if ev.Type == provider.EventTurnItemUpdated && ev.TurnItem != nil {
			items = append(items, *ev.TurnItem)
		}
		if ev.Type == provider.EventTurnTerminal {
			goto checkItems
		}
	}
checkItems:
	var sawWebSearch, sawImageView, sawImageGen, sawCompact bool
	for _, it := range items {
		switch {
		case it.Type == domain.TurnItemWebSearch && it.ToolName == "webSearch" && it.Pattern == "golang 1.26":
			sawWebSearch = true
		case it.Type == domain.TurnItemFileRead && it.ToolName == "imageView" && it.FileName == "/tmp/chart.png":
			sawImageView = true
		case it.Type == domain.TurnItemDynamicTool && it.ToolName == "imageGeneration" && it.FileName == "/tmp/out.png":
			sawImageGen = true
		case it.Type == domain.TurnItemSystemNotice && strings.Contains(it.Text, "compacted"):
			sawCompact = true
		}
	}
	if !sawWebSearch || !sawImageView || !sawImageGen || !sawCompact {
		t.Fatalf("missing projected items: webSearch=%v imageView=%v imageGen=%v compact=%v (all=%+v)", sawWebSearch, sawImageView, sawImageGen, sawCompact, items)
	}
}

func TestCodexResumedStickyServiceTierAndEffortResetOnDefaultTurn(t *testing.T) {
	t.Parallel()
	adapter := newFakeCodexAdapter(t, "resume_sticky_reset")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess := providertest.OpenSession(t, ctx, adapter, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})

	existing := domain.ProviderThread{
		ID:              domain.NewProviderThreadID(),
		Driver:          domain.DriverCodex,
		NativeThreadRef: &domain.ProviderRef{Driver: domain.DriverCodex, NativeID: "codex_sticky_1", Strength: domain.NativeRefStrong},
	}
	resumed, err := sess.ResumeThread(ctx, provider.ResumeThreadInput{
		ThreadID:       threadID,
		ProviderThread: existing,
		RuntimePolicy:  &policy,
	})
	if err != nil {
		t.Fatalf("ResumeThread: %v", err)
	}

	providertest.StartTurn(t, ctx, sess, makeCodexTurnInput(threadID, resumed, "reset after restart", policy, ""))
	echoed, _, _ := finishCodexTurn(t, sess, domain.ApprovalAccept)
	var got TurnStartParams
	if err := json.Unmarshal([]byte(echoed), &got); err != nil {
		t.Fatalf("unmarshal echoed params (%q): %v", echoed, err)
	}
	if got.ServiceTier != "default" {
		t.Fatalf("clearing resumed sticky serviceTier must send serviceTier=default, got %q", got.ServiceTier)
	}
	if got.CollaborationMode == nil {
		t.Fatalf("clearing resumed sticky reasoningEffort must send collaborationMode with reasoning_effort=null, got nil")
	}
	if val, present := got.CollaborationMode.Settings["reasoning_effort"]; !present || val != nil {
		t.Fatalf("expected collaborationMode.settings.reasoning_effort=nil, got present=%v val=%v", present, val)
	}
}

func TestCodexProbeValidatesVersionAndAppServerInterface(t *testing.T) {
	t.Parallel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	for _, badVer := range []string{
		"not-a-codex-version",
		"codex-cli 1.2.3.4",
		"codex-cli 01.2.3",
		"codex-cli 1.2.3-01",
		"codex-cli 1.2.3-alpha..1",
		"codex-cli 1.2.3+build+extra",
		"codex-cli 1.2.3-",
	} {
		badVersion := NewAdapter(Config{
			Binary:    exe,
			ExtraArgs: []string{"-test.run=TestHelperProcess", "--"},
			Env:       append(os.Environ(), "GO_WANT_CODEX_HELPER=1", "XOCODE_CODEX_FAKE_VERSION="+badVer),
		})
		if res := badVersion.Probe(context.Background()); !res.Installed || res.Available {
			t.Fatalf("expected bogus --version %q to report Installed=true Available=false, got %+v", badVer, res)
		}
	}

	for _, goodVer := range []string{"codex-cli 0.156.0-alpha.1", "codex-cli 1.2.3-0", "codex-cli 1.2.3-rc.1+build.42", "codex-cli 18446744073709551616.0.0"} {
		goodVersion := NewAdapter(Config{
			Binary:    exe,
			ExtraArgs: []string{"-test.run=TestHelperProcess", "--"},
			Env:       append(os.Environ(), "GO_WANT_CODEX_HELPER=1", "XOCODE_CODEX_FAKE_VERSION="+goodVer),
		})
		if res := goodVersion.Probe(context.Background()); !res.Installed || !res.Available {
			t.Fatalf("expected valid semver %q to pass Probe, got %+v", goodVer, res)
		}
	}

	noAppServer := NewAdapter(Config{
		Binary:    exe,
		ExtraArgs: []string{"-test.run=TestHelperProcess", "--"},
		Env:       append(os.Environ(), "GO_WANT_CODEX_HELPER=1", "XOCODE_CODEX_FAKE_NO_APP_SERVER=1"),
	})
	if res := noAppServer.Probe(context.Background()); !res.Installed || res.Available || !strings.Contains(res.Detail, "app-server") {
		t.Fatalf("expected missing app-server --help to report Installed=true Available=false, got %+v", res)
	}

	badFlag := NewAdapter(Config{
		Binary:    exe,
		ExtraArgs: []string{"-test.run=TestHelperProcess", "--", "--bad-extra-flag"},
		Env:       append(os.Environ(), "GO_WANT_CODEX_HELPER=1"),
	})
	resBadFlag := badFlag.Probe(context.Background())
	if !resBadFlag.Installed || resBadFlag.Available || resBadFlag.Version != "codex-cli 0.156.0" || !strings.Contains(resBadFlag.Detail, "app-server") {
		t.Fatalf("expected valid --version with failing app-server ExtraArgs to fail at app-server probe, got %+v", resBadFlag)
	}
}

func TestLateTurnCompletedDoesNotTerminateNewerActiveOrPendingTurn(t *testing.T) {
	t.Parallel()
	adapter := newFakeCodexAdapter(t, "late_duplicate_completion")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)

	providertest.StartTurn(t, ctx, sess, makeCodexTurnInput(threadID, pt, "turn 1", policy, ""))
	t1Text, _, _ := finishCodexTurn(t, sess, domain.ApprovalAccept)
	if t1Text != "turn1-ok" {
		t.Fatalf("turn 1 text = %q, want turn1-ok", t1Text)
	}

	providertest.StartTurn(t, ctx, sess, makeCodexTurnInput(threadID, pt, "turn 2", policy, ""))
	var t2Text strings.Builder
	var t2NativeID string
	for {
		ev := providertest.NextEvent(t, sess)
		if ev.Type == provider.EventTextDelta {
			t2Text.WriteString(ev.Delta)
		}
		if ev.Type == provider.EventTurnTerminal {
			if ev.ProviderTurn != nil && ev.ProviderTurn.NativeTurnRef != nil {
				t2NativeID = ev.ProviderTurn.NativeTurnRef.NativeID
			}
			break
		}
	}
	if t2NativeID != "codex_turn_2" || t2Text.String() != "turn2-ok" {
		t.Fatalf("turn 2 was corrupted by late completion: nativeID=%q text=%q", t2NativeID, t2Text.String())
	}
}

func TestCodexMCPElicitationApprovalForms(t *testing.T) {
	t.Parallel()
	form := elicitationParams{
		ServerName: "calendar",
		Mode:       "form",
		Message:    "Allow access?",
		RequestedSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"scope": {
					"type": "string",
					"enum": ["once", "session", "always"],
					"enumNames": ["Allow once", "Allow for session", "Always allow"]
				},
				"remember": {
					"type": "boolean",
					"title": "Persist permanently"
				},
				"region": {
					"type": "string",
					"default": "us"
				}
			},
			"required": ["scope", "remember", "region"]
		}`),
	}
	opts := form.approvalOptions()
	var decisions []domain.ApprovalDecision
	for _, opt := range opts {
		decisions = append(decisions, opt.Decision)
	}
	for _, want := range []domain.ApprovalDecision{domain.ApprovalAccept, domain.ApprovalAcceptForSession, domain.ApprovalAcceptAlways, domain.ApprovalDecline} {
		if !slices.Contains(decisions, want) {
			t.Fatalf("expected option %s in %v", want, decisions)
		}
	}

	respOnce := form.buildResponse(domain.ApprovalAccept)
	if respOnce.Action != "accept" || respOnce.Meta != nil {
		t.Fatalf("unexpected once response: %+v", respOnce)
	}
	var content map[string]any
	if err := json.Unmarshal(respOnce.Content, &content); err != nil {
		t.Fatalf("unmarshal content: %v", err)
	}
	if content["scope"] != "once" || content["remember"] != false || content["region"] != "us" {
		t.Fatalf("unexpected once content: %+v", content)
	}

	respAlways := form.buildResponse(domain.ApprovalAcceptAlways)
	if respAlways.Action != "accept" || respAlways.Meta["persist"] != "always" {
		t.Fatalf("unexpected always response: %+v", respAlways)
	}
	content = nil
	if err := json.Unmarshal(respAlways.Content, &content); err != nil {
		t.Fatalf("unmarshal always content: %v", err)
	}
	if content["scope"] != "always" || content["remember"] != true || content["region"] != "us" {
		t.Fatalf("unexpected always content: %+v", content)
	}

	persistOnly := elicitationParams{
		ServerName: "calendar",
		Mode:       "form",
		RequestedSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"scope": {
					"type": "string",
					"enum": ["session", "always"],
					"default": "always"
				}
			},
			"required": ["scope"]
		}`),
	}
	if got := persistOnly.buildResponse(domain.ApprovalAccept); got.Action != "cancel" {
		t.Fatalf("ApprovalAccept must never fall back to persistent default, got %+v", got)
	}
	for _, opt := range persistOnly.approvalOptions() {
		if opt.Decision == domain.ApprovalAccept {
			t.Fatalf("ApprovalAccept must not be offered when only persistent options exist: %+v", persistOnly.approvalOptions())
		}
	}

	rememberDefaultTrue := elicitationParams{
		ServerName: "calendar",
		Mode:       "form",
		RequestedSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"remember": {
					"type": "boolean",
					"default": true
				}
			}
		}`),
	}
	onceRemember := rememberDefaultTrue.buildResponse(domain.ApprovalAccept)
	if onceRemember.Action != "accept" {
		t.Fatalf("expected ApprovalAccept to succeed with remember=false, got %+v", onceRemember)
	}
	content = nil
	if err := json.Unmarshal(onceRemember.Content, &content); err != nil {
		t.Fatalf("unmarshal onceRemember: %v", err)
	}
	if content["remember"] != false {
		t.Fatalf("ApprovalAccept must set remember=false rather than copying default=true, got %+v", content)
	}
	alwaysRemember := rememberDefaultTrue.buildResponse(domain.ApprovalAcceptAlways)
	content = nil
	if err := json.Unmarshal(alwaysRemember.Content, &content); err != nil {
		t.Fatalf("unmarshal alwaysRemember: %v", err)
	}
	if content["remember"] != true {
		t.Fatalf("ApprovalAcceptAlways must set remember=true, got %+v", content)
	}

	restoreDefaultTrue := elicitationParams{
		ServerName: "calendar",
		Mode:       "form",
		RequestedSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"restore": {
					"type": "boolean",
					"default": true
				},
				"possession": {
					"type": "boolean",
					"default": true
				}
			}
		}`),
	}
	onceRestore := restoreDefaultTrue.buildResponse(domain.ApprovalAccept)
	if onceRestore.Action != "accept" {
		t.Fatalf("expected restore/possession default=true to accept, got %+v", onceRestore)
	}
	content = nil
	if err := json.Unmarshal(onceRestore.Content, &content); err != nil {
		t.Fatalf("unmarshal onceRestore: %v", err)
	}
	if content["restore"] != true || content["possession"] != true {
		t.Fatalf("non-persistence fields must keep default=true, got %+v", content)
	}
	for _, opt := range restoreDefaultTrue.approvalOptions() {
		if opt.Decision == domain.ApprovalAcceptAlways || opt.Decision == domain.ApprovalAcceptForSession {
			t.Fatalf("non-persistence fields must not offer persistent approval: %+v", restoreDefaultTrue.approvalOptions())
		}
	}

	denyAlwaysEnum := elicitationParams{
		ServerName: "calendar",
		Mode:       "form",
		RequestedSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"decision": {
					"type": "string",
					"enum": ["once", "denyAlways", "doNotAllowAlways", "allowAlways"]
				}
			},
			"required": ["decision"]
		}`),
	}
	alwaysAllowed := denyAlwaysEnum.buildResponse(domain.ApprovalAcceptAlways)
	if alwaysAllowed.Action != "accept" {
		t.Fatalf("expected allowAlways to be accepted, got %+v", alwaysAllowed)
	}
	content = nil
	if err := json.Unmarshal(alwaysAllowed.Content, &content); err != nil {
		t.Fatalf("unmarshal alwaysAllowed: %v", err)
	}
	if content["decision"] != "allowAlways" {
		t.Fatalf("ApprovalAcceptAlways must select allowAlways and never denyAlways, got %+v", content)
	}

	projectPersistDefault := elicitationParams{
		ServerName: "calendar",
		Mode:       "form",
		RequestedSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"scope": {
					"type": "string",
					"enum": ["once", "allowAlwaysForProject"],
					"default": "allowAlwaysForProject"
				}
			},
			"required": ["scope"]
		}`),
	}
	onceProject := projectPersistDefault.buildResponse(domain.ApprovalAccept)
	if onceProject.Action != "accept" {
		t.Fatalf("expected ApprovalAccept to select once, got %+v", onceProject)
	}
	content = nil
	if err := json.Unmarshal(onceProject.Content, &content); err != nil {
		t.Fatalf("unmarshal onceProject: %v", err)
	}
	if content["scope"] != "once" {
		t.Fatalf("ApprovalAccept must select once rather than persistent default allowAlwaysForProject, got %+v", content)
	}

	for _, tc := range []struct {
		name   string
		schema string
	}{
		{"opaque labeled always", `{"type":"object","properties":{"scope":{"type":"string","enum":["a","b"],"enumNames":["Allow once","Always allow"],"default":"b"}},"required":["scope"]}`},
		{"opaque neutral choice", `{"type":"object","properties":{"choice":{"type":"string","enum":["a","b"],"enumNames":["Allow all future requests","Decline"],"default":"a"}}}`},
	} {
		opaqueEnum := elicitationParams{
			ServerName:      "calendar",
			Mode:            "form",
			RequestedSchema: json.RawMessage(tc.schema),
		}
		if got := opaqueEnum.buildResponse(domain.ApprovalAccept); got.Action != "cancel" {
			t.Fatalf("%s must cancel on ApprovalAccept, got %+v", tc.name, got)
		}
		if opts := opaqueEnum.approvalOptions(); len(opts) != 0 {
			t.Fatalf("%s must offer no approval options, got %+v", tc.name, opts)
		}
	}

	for _, badLabel := range []string{"Always allow", "Allow all future requests"} {
		mislabeledOnce := elicitationParams{
			ServerName: "calendar",
			Mode:       "form",
			RequestedSchema: json.RawMessage(fmt.Sprintf(`{
				"type": "object",
				"properties": {
					"scope": {
						"type": "string",
						"enum": ["allow", "deny"],
						"enumNames": [%q, "Decline"]
					}
				},
				"required": ["scope"]
			}`, badLabel)),
		}
		if got := mislabeledOnce.buildResponse(domain.ApprovalAccept); got.Action != "cancel" {
			t.Fatalf("one-time ApprovalAccept must reject option labeled %q, got %+v", badLabel, got)
		}
		if opts := mislabeledOnce.approvalOptions(); len(opts) != 0 {
			t.Fatalf("one-time option labeled %q must not be offered, got %+v", badLabel, opts)
		}
	}

	for _, tc := range []struct {
		name   string
		schema string
	}{
		{"persistent field title", `{"type":"object","properties":{"choice":{"type":"string","title":"Always allow future requests","enum":["allow","deny"]}}}`},
		{"futureRequests enum", `{"type":"object","properties":{"futureRequests":{"type":"string","enum":["allow","deny"]}}}`},
		{"futureRequests boolean default", `{"type":"object","properties":{"futureRequests":{"type":"boolean","default":true}}}`},
	} {
		persistentEnum := elicitationParams{
			ServerName:      "calendar",
			Mode:            "form",
			RequestedSchema: json.RawMessage(tc.schema),
		}
		if got := persistentEnum.buildResponse(domain.ApprovalAccept); got.Action != "cancel" {
			t.Fatalf("%s must cancel on ApprovalAccept, got %+v", tc.name, got)
		}
		if opts := persistentEnum.approvalOptions(); len(opts) != 0 {
			t.Fatalf("%s must offer no approval options, got %+v", tc.name, opts)
		}
	}

	for _, badLabel := range []string{"Allow once", "Allow for this session only"} {
		mislabeledAlways := elicitationParams{
			ServerName: "calendar",
			Mode:       "form",
			RequestedSchema: json.RawMessage(fmt.Sprintf(`{
				"type": "object",
				"properties": {
					"scope": {
						"type": "string",
						"enum": ["always", "deny"],
						"enumNames": [%q, "Decline"]
					}
				},
				"required": ["scope"]
			}`, badLabel)),
		}
		if got := mislabeledAlways.buildResponse(domain.ApprovalAcceptAlways); got.Action != "cancel" {
			t.Fatalf("ApprovalAcceptAlways must reject option labeled %q, got %+v", badLabel, got)
		}
		if opts := mislabeledAlways.approvalOptions(); len(opts) != 0 {
			t.Fatalf("mislabeled persistent option (%q) must not be offered, got %+v", badLabel, opts)
		}
	}

	for _, tc := range []struct {
		name   string
		schema string
	}{
		{"title Allow once", `{"type":"object","properties":{"remember":{"type":"boolean","title":"Allow once"}}}`},
		{"description session only", `{"type":"object","properties":{"remember":{"type":"boolean","description":"Remember for this session only"}}}`},
		{"description this time only", `{"type":"object","properties":{"remember":{"type":"boolean","description":"Allow this time only"}}}`},
		{"description 10 minutes", `{"type":"object","properties":{"remember":{"type":"boolean","description":"Remember for 10 minutes"}}}`},
	} {
		mislabeledBool := elicitationParams{
			ServerName:      "calendar",
			Mode:            "form",
			RequestedSchema: json.RawMessage(tc.schema),
		}
		if got := mislabeledBool.buildResponse(domain.ApprovalAcceptAlways); got.Action != "cancel" {
			t.Fatalf("boolean persistence field (%s) must reject ApprovalAcceptAlways, got %+v", tc.name, got)
		}
		for _, opt := range mislabeledBool.approvalOptions() {
			if opt.Decision == domain.ApprovalAcceptAlways {
				t.Fatalf("boolean persistence field (%s) must not offer ApprovalAcceptAlways: %+v", tc.name, mislabeledBool.approvalOptions())
			}
		}
	}

	for _, tc := range []struct {
		name   string
		schema string
	}{
		{"doNotRemember key", `{"type":"object","properties":{"doNotRemember":{"type":"boolean"}}}`},
		{"straight apostrophe contraction", `{"type":"object","properties":{"remember":{"type":"boolean","description":"Don't remember this approval"}}}`},
		{"curly apostrophe contraction", `{"type":"object","properties":{"remember":{"type":"boolean","description":"Don\u2019t remember this approval"}}}`},
	} {
		negatedBool := elicitationParams{
			ServerName:      "calendar",
			Mode:            "form",
			RequestedSchema: json.RawMessage(tc.schema),
		}
		if got := negatedBool.buildResponse(domain.ApprovalAccept); got.Action != "cancel" {
			t.Fatalf("%s must cancel on ApprovalAccept, got %+v", tc.name, got)
		}
		if got := negatedBool.buildResponse(domain.ApprovalAcceptAlways); got.Action != "cancel" {
			t.Fatalf("%s must cancel on ApprovalAcceptAlways, got %+v", tc.name, got)
		}
		if opts := negatedBool.approvalOptions(); len(opts) != 0 {
			t.Fatalf("%s must offer no approval options, got %+v", tc.name, opts)
		}
	}

	stringPersistDefault := elicitationParams{
		ServerName: "calendar",
		Mode:       "form",
		RequestedSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"persist": {
					"type": "string",
					"default": "always"
				}
			}
		}`),
	}
	if got := stringPersistDefault.buildResponse(domain.ApprovalAccept); got.Action != "cancel" {
		t.Fatalf("free-string persistence field with default always must cancel, got %+v", got)
	}
	if opts := stringPersistDefault.approvalOptions(); len(opts) != 0 {
		t.Fatalf("free-string persistence field must offer no approval options, got %+v", opts)
	}

	arrayDefault := elicitationParams{
		ServerName: "calendar",
		Mode:       "form",
		RequestedSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"scope": {
					"type": "array",
					"items": {"type": "string", "enum": ["once", "always"]},
					"default": ["always"]
				}
			}
		}`),
	}
	if got := arrayDefault.buildResponse(domain.ApprovalAccept); got.Action != "cancel" {
		t.Fatalf("array default field must cancel on ApprovalAccept, got %+v", got)
	}
	if opts := arrayDefault.approvalOptions(); len(opts) != 0 {
		t.Fatalf("array default field must offer no approval options, got %+v", opts)
	}

	unrepresentable := elicitationParams{
		ServerName: "calendar",
		Mode:       "form",
		RequestedSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"scope": {"type": "string", "enum": ["once", "always"]},
				"reason": {"type": "string"}
			},
			"required": ["scope", "reason"]
		}`),
	}
	if got := unrepresentable.buildResponse(domain.ApprovalAccept); got.Action != "cancel" {
		t.Fatalf("expected unrepresentable required field to cancel, got %+v", got)
	}

	for _, tc := range []struct {
		name      string
		onceValue string
	}{
		{name: "allow_once", onceValue: "allow_once"},
		{name: "this_time", onceValue: "this_time"},
	} {
		scopeForm := elicitationParams{
			ServerName: "calendar",
			Mode:       "form",
			RequestedSchema: json.RawMessage(fmt.Sprintf(`{
				"type": "object",
				"properties": {
					"scope": {
						"type": "string",
						"enum": [%q, "allow_always"]
					}
				},
				"required": ["scope"]
			}`, tc.onceValue)),
		}
		scopeOpts := scopeForm.approvalOptions()
		var hasOnce, hasAlways bool
		for _, opt := range scopeOpts {
			if opt.Decision == domain.ApprovalAccept {
				hasOnce = true
			}
			if opt.Decision == domain.ApprovalAcceptAlways {
				hasAlways = true
			}
		}
		if !hasOnce || !hasAlways {
			t.Fatalf("%s scope enum must offer both once and always options, got %+v", tc.name, scopeOpts)
		}
		if got := scopeForm.buildResponse(domain.ApprovalAccept); got.Action != "accept" || string(got.Content) != fmt.Sprintf(`{"scope":%q}`, tc.onceValue) {
			t.Fatalf("%s ApprovalAccept = %+v", tc.name, got)
		}
		if got := scopeForm.buildResponse(domain.ApprovalAcceptAlways); got.Action != "accept" || string(got.Content) != `{"scope":"allow_always"}` {
			t.Fatalf("%s ApprovalAcceptAlways = %+v", tc.name, got)
		}
	}
}

func TestCodexRateLimitsUpdatedEmitsTelemetryAndPreservesHardLimitReset(t *testing.T) {
	t.Parallel()
	adapter := NewAdapter(Config{InstanceID: "codex-test", FlushInterval: 5 * time.Millisecond})
	sessID := domain.NewProviderSessionID()
	sess := &Session{
		adapter:   adapter,
		sessionID: sessID,
		threadID:  domain.NewThreadID(),
		emitter:   provider.NewEventEmitter(domain.DriverCodex, sessID, 16),
	}

	// Non-codex limitId arriving before any codex limit must not panic or emit.
	sess.onRateLimitsUpdated(json.RawMessage(`{"rateLimits":{"limitId":"other_service","primary":{"usedPercent":50}}}`))
	select {
	case ev := <-sess.Events():
		t.Fatalf("unexpected event for non-codex limitId before any codex limit: %+v", ev)
	default:
	}

	resetEpoch := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC).Unix()
	payload := fmt.Sprintf(`{"rateLimits":{"limitId":"codex","planType":"pro","primary":{"usedPercent":45.5,"resetsAt":%d,"windowDurationMins":300},"secondary":{"usedPercent":12,"resetsAt":%d,"windowDurationMins":10080}}}`, resetEpoch, resetEpoch+3600)
	sess.onRateLimitsUpdated(json.RawMessage(payload))

	select {
	case ev := <-sess.Events():
		if ev.Type != provider.EventRateLimitsUpdated || ev.RateLimitSnapshot == nil {
			t.Fatalf("expected EventRateLimitsUpdated with snapshot, got %+v", ev)
		}
		snap := ev.RateLimitSnapshot
		if snap.ProviderInstanceID != "codex-test" || snap.Driver != domain.DriverCodex || snap.PlanType != "pro" {
			t.Fatalf("unexpected snapshot metadata: %+v", snap)
		}
		if len(snap.Windows) != 2 || snap.Windows[0].UsedPercent != 45.5 || snap.Windows[1].UsedPercent != 12 {
			t.Fatalf("unexpected quota windows: %+v", snap.Windows)
		}
		if snap.Windows[0].ResetsAt == nil || snap.Windows[0].ResetsAt.Unix() != resetEpoch {
			t.Fatalf("unexpected primary ResetsAt: %+v", snap.Windows[0].ResetsAt)
		}
	default:
		t.Fatal("expected EventRateLimitsUpdated to be emitted for sub-100% quota snapshot")
	}

	// Below 100%, UsageLimitResetAt must still return nil so retry classification is unchanged.
	sess.mu.Lock()
	belowReset := UsageLimitResetAt(sess.rateLimitSnap)
	sess.mu.Unlock()
	if belowReset != nil {
		t.Fatalf("expected UsageLimitResetAt nil below 100%%, got %v", belowReset)
	}

	// At 100%, UsageLimitResetAt must still return the reset timestamp.
	fullPayload := fmt.Sprintf(`{"rateLimits":{"primary":{"usedPercent":100,"resetsAt":%d,"windowDurationMins":300}}}`, resetEpoch)
	sess.onRateLimitsUpdated(json.RawMessage(fullPayload))
	sess.mu.Lock()
	fullReset := UsageLimitResetAt(sess.rateLimitSnap)
	sess.mu.Unlock()
	if fullReset == nil || fullReset.Unix() != resetEpoch {
		t.Fatalf("expected UsageLimitResetAt %d at 100%%, got %v", resetEpoch, fullReset)
	}
}

func TestCodexRequirementsCapPreventsTurnSandboxEscalation(t *testing.T) {
	t.Parallel()

	runInspect := func(t *testing.T, reqPath string) (threadSandbox, turnSandboxType string) {
		t.Helper()
		ctx := context.Background()
		threadID := domain.NewThreadID()
		policy := provider.RuntimePolicy{
			RuntimeMode:     domain.RuntimeModeApprovalRequired,
			InteractionMode: domain.InteractionModeDefault,
			Cwd:             t.TempDir(),
		}
		adapter := newFakeCodexAdapter(t, "inspect_turn_params")
		adapter.cfg.RequirementsPaths = []string{reqPath}
		sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
		providertest.StartTurn(t, ctx, sess, makeCodexTurnInput(threadID, pt, "write it", policy, "synth-codex-1"))
		echoed, _, _ := finishCodexTurn(t, sess, domain.ApprovalAccept)
		var sent struct {
			TurnStartParams
			ThreadSandbox string `json:"threadSandbox"`
		}
		if err := json.Unmarshal([]byte(echoed), &sent); err != nil {
			t.Fatalf("unmarshal turn params (%q): %v", echoed, err)
		}
		turnPolicy, _ := sent.SandboxPolicy.(map[string]any)
		tp, _ := turnPolicy["type"].(string)
		return sent.ThreadSandbox, tp
	}

	t.Run("read-only requirements cap keeps StartTurn sandbox at readOnly", func(t *testing.T) {
		t.Parallel()
		reqPath := filepath.Join(t.TempDir(), "requirements.toml")
		if err := os.WriteFile(reqPath, []byte("allowed_sandbox_modes = [\"read-only\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		threadSB, turnSB := runInspect(t, reqPath)
		if threadSB != "read-only" || turnSB != "readOnly" {
			t.Fatalf("got threadSandbox=%q turnSandbox=%q, want read-only / readOnly", threadSB, turnSB)
		}
	})

	t.Run("unreadable requirements file fails closed and keeps StartTurn sandbox at readOnly", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("requires non-root Unix permissions")
		}
		t.Parallel()
		reqPath := filepath.Join(t.TempDir(), "requirements.toml")
		if err := os.WriteFile(reqPath, []byte("allowed_sandbox_modes = [\"danger-full-access\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(reqPath, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(reqPath, 0o600) })

		threadSB, turnSB := runInspect(t, reqPath)
		if threadSB != "read-only" || turnSB != "readOnly" {
			t.Fatalf("got threadSandbox=%q turnSandbox=%q, want read-only / readOnly", threadSB, turnSB)
		}
	})
}

func TestCodexOpenSessionGatesIncompatibleCLIVersions(t *testing.T) {
	t.Parallel()

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	for _, tc := range []struct {
		name    string
		version string
	}{
		{name: "unsupported version fails fast", version: "codex-cli 0.10.0"},
		{name: "broken version fails fast", version: "codex-cli 0.98.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			adapter := NewAdapter(Config{
				Binary:    exe,
				Args:      []string{"-test.run=TestHelperProcess", "--", "app-server"},
				ExtraArgs: []string{"-test.run=TestHelperProcess", "--"},
				Env:       append(os.Environ(), "GO_WANT_CODEX_HELPER=1", "XOCODE_CODEX_FAKE_VERSION="+tc.version),
			})
			sess, openErr := adapter.OpenSession(context.Background(), provider.OpenSessionInput{
				ThreadID: domain.NewThreadID(),
				RuntimePolicy: provider.RuntimePolicy{
					Cwd: t.TempDir(),
				},
			})
			if openErr == nil {
				_ = sess.Close(context.Background())
				t.Fatalf("expected OpenSession error for version %q", tc.version)
			}
			var adapterErr *provider.AdapterError
			if !errors.As(openErr, &adapterErr) || adapterErr.Code != provider.FailureIncompatibleCLIVersion || !adapterErr.RefusedBeforePrompt {
				t.Fatalf("expected incompatible_cli_version AdapterError with RefusedBeforePrompt, got %#v", openErr)
			}
			if !strings.Contains(openErr.Error(), "xocode provider upgrade codex") {
				t.Fatalf("expected upgrade guidance in error, got %q", openErr.Error())
			}
		})
	}
}
