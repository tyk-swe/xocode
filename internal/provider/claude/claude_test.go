package claude

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

// TestHelperProcess acts as a fake `claude` CLI binary when GO_WANT_CLAUDE_HELPER=1.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_CLAUDE_HELPER") != "1" {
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

	// Passive --version probe: must never open a session.
	if slices.Contains(args, "--version") {
		if os.Getenv("XOCODE_CLAUDE_PROBE_FAIL") == "1" {
			fmt.Fprintln(os.Stderr, "broken claude binary")
			os.Exit(1)
		}
		fakeVer := os.Getenv("XOCODE_CLAUDE_FAKE_VERSION")
		if fakeVer == "" {
			fakeVer = "2.1.305"
		}
		fmt.Println(fakeVer + " (Claude Code)")
		return
	}

	if path := os.Getenv("XOCODE_FAKE_PID_FILE"); path != "" {
		_ = os.WriteFile(path, []byte(strconv.Itoa(os.Getpid())), 0o600)
	}

	mode := os.Getenv("XOCODE_CLAUDE_FAKE_MODE")
	enc := json.NewEncoder(os.Stdout)
	writeLine := func(v any) {
		_ = enc.Encode(v)
	}

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	readFrame := func() map[string]any {
		if !scanner.Scan() {
			return nil
		}
		var m map[string]any
		_ = json.Unmarshal(scanner.Bytes(), &m)
		return m
	}

	cwd, _ := os.Getwd()

	switch mode {
	case "option_changes":
		var controls []string
		prompts := 0
		for {
			frame := readFrame()
			if frame == nil {
				return
			}
			if frame["type"] == "control_request" {
				reqID, _ := frame["request_id"].(string)
				body, _ := frame["request"].(map[string]any)
				settings, _ := body["settings"].(map[string]any)
				encoded, _ := json.Marshal(body)
				response := map[string]any{"subtype": "success", "request_id": reqID, "response": map[string]any{}}
				if body["model"] == "model-missing" || settings["ultracode"] == true {
					response = map[string]any{"subtype": "error", "request_id": reqID, "error": "Model 'model-missing' not found"}
				} else {
					controls = append(controls, string(encoded))
				}
				writeLine(map[string]any{"type": "control_response", "response": response})
				continue
			}
			if frame["type"] == "user" {
				prompts++
				writeLine(map[string]any{
					"type":       "result",
					"subtype":    "success",
					"is_error":   false,
					"session_id": "sess_changes",
					"result":     fmt.Sprintf("prompts=%d controls=%s", prompts, strings.Join(controls, " ")),
				})
				controls = nil
			}
		}

	case "stream_and_tools":
		userMsg := readFrame()
		if userMsg == nil {
			return
		}
		writeLine(map[string]any{
			"type":                "system",
			"subtype":             "init",
			"session_id":          "sess_claude_001",
			"cwd":                 cwd,
			"model":               "claude-sonnet-4-5",
			"permissionMode":      "default",
			"claude_code_version": "2.1.305",
		})
		writeLine(map[string]any{
			"type":       "stream_event",
			"session_id": "sess_claude_001",
			"event": map[string]any{
				"type": "message_start",
				"message": map[string]any{
					"id":    "msg_1",
					"model": "claude-sonnet-4-5",
					"usage": map[string]any{
						"input_tokens":            100,
						"cache_read_input_tokens": 40,
						"output_tokens":           1,
					},
				},
			},
		})
		// Thinking block
		writeLine(map[string]any{
			"type":       "stream_event",
			"session_id": "sess_claude_001",
			"event": map[string]any{
				"type":          "content_block_start",
				"index":         0,
				"content_block": map[string]any{"type": "thinking", "thinking": ""},
			},
		})
		writeLine(map[string]any{
			"type":       "stream_event",
			"session_id": "sess_claude_001",
			"event": map[string]any{
				"type":  "content_block_delta",
				"index": 0,
				"delta": map[string]any{"type": "thinking_delta", "thinking": "Let me inspect "},
			},
		})
		writeLine(map[string]any{
			"type":       "stream_event",
			"session_id": "sess_claude_001",
			"event": map[string]any{
				"type":  "content_block_delta",
				"index": 0,
				"delta": map[string]any{"type": "thinking_delta", "thinking": "the repo."},
			},
		})
		writeLine(map[string]any{
			"type":       "stream_event",
			"session_id": "sess_claude_001",
			"event":      map[string]any{"type": "content_block_stop", "index": 0},
		})
		// Tool use block
		writeLine(map[string]any{
			"type":       "stream_event",
			"session_id": "sess_claude_001",
			"event": map[string]any{
				"type":  "content_block_start",
				"index": 1,
				"content_block": map[string]any{
					"type": "tool_use",
					"id":   "toolu_bash_1",
					"name": "Bash",
				},
			},
		})
		writeLine(map[string]any{
			"type":       "stream_event",
			"session_id": "sess_claude_001",
			"event": map[string]any{
				"type":  "content_block_delta",
				"index": 1,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": `{"command":"echo hi"}`},
			},
		})
		writeLine(map[string]any{
			"type":       "stream_event",
			"session_id": "sess_claude_001",
			"event":      map[string]any{"type": "content_block_stop", "index": 1},
		})
		// Tool result
		writeLine(map[string]any{
			"type":       "user",
			"session_id": "sess_claude_001",
			"message": map[string]any{
				"role": "user",
				"content": []map[string]any{
					{"type": "tool_result", "tool_use_id": "toolu_bash_1", "content": "hi\n", "is_error": false},
				},
			},
		})
		writeLine(map[string]any{
			"type":       "assistant",
			"session_id": "sess_claude_001",
			"message": map[string]any{
				"role": "assistant",
				"content": []map[string]any{
					{"type": "tool_use", "id": "toolu_read_1", "name": "Read", "input": map[string]any{"file_path": "/repo/main.go"}},
				},
			},
		})
		writeLine(map[string]any{
			"type":       "user",
			"session_id": "sess_claude_001",
			"message": map[string]any{
				"role": "user",
				"content": []map[string]any{
					{"type": "tool_result", "tool_use_id": "toolu_read_1", "content": "package main\n", "is_error": false},
				},
			},
		})
		for _, edit := range []struct {
			id, name      string
			input, result map[string]any
		}{
			{
				id: "toolu_edit_1", name: "Edit",
				input: map[string]any{"file_path": "/repo/main.go", "old_string": "beta", "new_string": "BETA"},
				result: map[string]any{"filePath": "/repo/main.go", "structuredPatch": []map[string]any{
					{"oldStart": 7, "oldLines": 2, "newStart": 7, "newLines": 2, "lines": []string{" alpha", "-beta", "+BETA"}},
				}},
			},
			{
				id: "toolu_write_1", name: "Write",
				input:  map[string]any{"file_path": "/repo/new.txt", "content": "hi\n"},
				result: map[string]any{"type": "create", "filePath": "/repo/new.txt", "content": "hi\n", "structuredPatch": []any{}},
			},
		} {
			writeLine(map[string]any{
				"type":       "assistant",
				"session_id": "sess_claude_001",
				"message": map[string]any{
					"role":    "assistant",
					"content": []map[string]any{{"type": "tool_use", "id": edit.id, "name": edit.name, "input": edit.input}},
				},
			})
			writeLine(map[string]any{
				"type":       "user",
				"session_id": "sess_claude_001",
				"message": map[string]any{
					"role":    "user",
					"content": []map[string]any{{"type": "tool_result", "tool_use_id": edit.id, "content": "ok"}},
				},
				"tool_use_result": edit.result,
			})
		}
		// Assistant text deltas
		writeLine(map[string]any{
			"type":       "stream_event",
			"session_id": "sess_claude_001",
			"event": map[string]any{
				"type":          "content_block_start",
				"index":         2,
				"content_block": map[string]any{"type": "text", "text": ""},
			},
		})
		writeLine(map[string]any{
			"type":       "stream_event",
			"session_id": "sess_claude_001",
			"event": map[string]any{
				"type":  "content_block_delta",
				"index": 2,
				"delta": map[string]any{"type": "text_delta", "text": "Hello "},
			},
		})
		writeLine(map[string]any{
			"type":       "stream_event",
			"session_id": "sess_claude_001",
			"event": map[string]any{
				"type":  "content_block_delta",
				"index": 2,
				"delta": map[string]any{"type": "text_delta", "text": "world!"},
			},
		})
		writeLine(map[string]any{
			"type":       "stream_event",
			"session_id": "sess_claude_001",
			"event":      map[string]any{"type": "content_block_stop", "index": 2},
		})
		writeLine(map[string]any{
			"type":       "stream_event",
			"session_id": "sess_claude_001",
			"event": map[string]any{
				"type":  "message_delta",
				"usage": map[string]any{"output_tokens": 25},
			},
		})
		writeLine(map[string]any{
			"type":               "stream_event",
			"session_id":         "sess_claude_001",
			"parent_tool_use_id": "toolu_task_1",
			"event": map[string]any{
				"type": "message_start",
				"message": map[string]any{
					"id":    "msg_subagent",
					"usage": map[string]any{"input_tokens": 9000, "output_tokens": 700},
				},
			},
		})
		writeLine(map[string]any{
			"type":           "result",
			"subtype":        "success",
			"is_error":       false,
			"session_id":     "sess_claude_001",
			"result":         "Hello world!",
			"total_cost_usd": 0.0123,
			"usage": map[string]any{
				"input_tokens":            9300,
				"cache_read_input_tokens": 120,
				"output_tokens":           900,
			},
		})

	case "replies_around_tool":
		if readFrame() == nil {
			return
		}
		frame := func(kind string, fields map[string]any) {
			fields["type"] = kind
			fields["session_id"] = "sess_replies"
			writeLine(fields)
		}
		event := func(fields map[string]any) {
			frame("stream_event", map[string]any{"event": fields})
		}
		textBlock := func(text string) map[string]any { return map[string]any{"type": "text", "text": text} }
		snapshot := func(messageID string, blocks ...any) {
			frame("assistant", map[string]any{"message": map[string]any{"id": messageID, "role": "assistant", "content": blocks}})
		}
		stream := func(index int, text string) {
			event(map[string]any{"type": "content_block_start", "index": index, "content_block": textBlock("")})
			event(map[string]any{"type": "content_block_delta", "index": index, "delta": map[string]any{"type": "text_delta", "text": text}})
		}
		event(map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_before"}})
		for index, text := range []string{"Checking the tests.", "Running them now."} {
			stream(index, text)
			snapshot("msg_before", textBlock(text))
			event(map[string]any{"type": "content_block_stop", "index": index})
		}
		frame("assistant", map[string]any{"message": map[string]any{"id": "msg_before", "role": "assistant", "content": []any{
			map[string]any{"type": "tool_use", "id": "toolu_between", "name": "Bash", "input": map[string]any{"command": "go test"}},
		}}})
		frame("assistant", map[string]any{"parent_tool_use_id": "toolu_between", "message": map[string]any{"id": "msg_sub", "role": "assistant", "content": []any{textBlock("Subagent chatter.")}}})
		frame("user", map[string]any{"message": map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "toolu_between", "content": "ok"},
		}}})
		event(map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_after"}})
		stream(0, "All tests pass.")
		stream(1, "Nothing else to do.")
		snapshot("msg_after", textBlock("All tests pass."), textBlock("Nothing else to do."))
		event(map[string]any{"type": "content_block_stop", "index": 0})
		event(map[string]any{"type": "content_block_stop", "index": 1})
		frame("result", map[string]any{"subtype": "success", "is_error": false, "result": "All tests pass."})

	case "approval_and_question":
		if readFrame() == nil {
			return
		}
		writeLine(map[string]any{
			"type":       "system",
			"subtype":    "init",
			"session_id": "sess_claude_req",
		})
		// 1) Tool approval prompt
		writeLine(map[string]any{
			"type":       "control_request",
			"request_id": "cli_req_bash",
			"request": map[string]any{
				"subtype":         "can_use_tool",
				"tool_name":       "Bash",
				"tool_use_id":     "toolu_1",
				"input":           map[string]any{"command": "rm -rf build"},
				"decision_reason": "Command modifies filesystem",
			},
		})
		resp1 := readFrame()
		resp1Body, _ := resp1["response"].(map[string]any)
		resp1Inner, _ := resp1Body["response"].(map[string]any)
		if resp1Inner["behavior"] != "allow" {
			fmt.Fprintf(os.Stderr, "expected allow, got %#v\n", resp1)
			os.Exit(1)
		}

		// 2) AskUserQuestion prompt
		writeLine(map[string]any{
			"type":       "control_request",
			"request_id": "cli_req_q",
			"request": map[string]any{
				"subtype":     "can_use_tool",
				"tool_name":   "AskUserQuestion",
				"tool_use_id": "toolu_q1",
				"input": map[string]any{
					"questions": []map[string]any{
						{
							"header":   "Database",
							"question": "Which DB?",
							"options": []map[string]any{
								{"label": "SQLite", "description": "Embedded"},
								{"label": "Postgres", "description": "Server"},
							},
						},
					},
				},
			},
		})
		resp2 := readFrame()
		resp2Body, _ := resp2["response"].(map[string]any)
		resp2Inner, _ := resp2Body["response"].(map[string]any)
		updatedInput, _ := resp2Inner["updatedInput"].(map[string]any)
		answers, _ := updatedInput["answers"].(map[string]any)
		if resp2Inner["behavior"] != "allow" || answers["Which DB?"] != "SQLite" {
			fmt.Fprintf(os.Stderr, "unexpected question response: %#v\n", resp2)
			os.Exit(1)
		}

		writeLine(map[string]any{
			"type":       "result",
			"subtype":    "success",
			"is_error":   false,
			"session_id": "sess_claude_req",
			"result":     "Approved and answered SQLite.",
		})

	case "plan_mode":
		if readFrame() == nil {
			return
		}
		writeLine(map[string]any{"type": "system", "subtype": "init", "session_id": "sess_plan"})
		writeLine(map[string]any{
			"type":       "control_request",
			"request_id": "cli_plan_exit",
			"request": map[string]any{
				"subtype":     "can_use_tool",
				"tool_name":   "ExitPlanMode",
				"tool_use_id": "toolu_plan_1",
				"input":       map[string]any{"plan": "# Plan\n- Step 1\n- Step 2"},
			},
		})
		resp := readFrame()
		body, _ := resp["response"].(map[string]any)
		inner, _ := body["response"].(map[string]any)
		if inner["behavior"] != "deny" {
			fmt.Fprintf(os.Stderr, "expected ExitPlanMode deny, got %#v\n", resp)
			os.Exit(1)
		}
		writeLine(map[string]any{
			"type":       "result",
			"subtype":    "success",
			"is_error":   false,
			"session_id": "sess_plan",
			"result":     "Plan presented.",
		})

	case "early_interrupt":
		if readFrame() == nil {
			return
		}
		// Delay init to ensure InterruptTurn arrives before turn-started and must wait.
		time.Sleep(80 * time.Millisecond)
		writeLine(map[string]any{"type": "system", "subtype": "init", "session_id": "sess_int"})
		ctrl := readFrame()
		reqID, _ := ctrl["request_id"].(string)
		reqBody, _ := ctrl["request"].(map[string]any)
		if ctrl["type"] != "control_request" || reqBody["subtype"] != "interrupt" {
			fmt.Fprintf(os.Stderr, "expected interrupt control_request, got %#v\n", ctrl)
			os.Exit(1)
		}
		writeLine(map[string]any{
			"type": "control_response",
			"response": map[string]any{
				"subtype":    "success",
				"request_id": reqID,
				"response":   map[string]any{},
			},
		})
		writeLine(map[string]any{
			"type":       "result",
			"subtype":    "success",
			"is_error":   false,
			"session_id": "sess_int",
			"result":     "",
		})

	case "steer":
		first := readFrame()
		if first == nil {
			return
		}
		writeLine(map[string]any{"type": "system", "subtype": "init", "session_id": "sess_steer"})
		steer := readFrame()
		if steer == nil {
			return
		}
		msgObj, _ := steer["message"].(map[string]any)
		text, _ := msgObj["content"].(string)
		priority, _ := steer["priority"].(string)
		if priority != "next" {
			writeLine(map[string]any{
				"type":       "result",
				"subtype":    "error_during_execution",
				"is_error":   true,
				"session_id": "sess_steer",
				"result":     fmt.Sprintf("wrong steer priority: %q", priority),
			})
			return
		}
		writeLine(map[string]any{
			"type":       "result",
			"subtype":    "success",
			"is_error":   false,
			"session_id": "sess_steer",
			"result":     "Steered: " + text,
		})

	case "inspect_env":
		frame := readFrame()
		if frame == nil {
			return
		}
		scrubbedPresent := make([]string, 0)
		for _, k := range claudeHostSessionVars {
			if _, ok := os.LookupEnv(k); ok {
				scrubbedPresent = append(scrubbedPresent, k)
			}
		}
		payload, _ := json.Marshal(map[string]any{
			"entrypoint":      os.Getenv(ClaudeEntrypointEnvVar),
			"configDir":       os.Getenv("CLAUDE_CONFIG_DIR"),
			"home":            os.Getenv("HOME"),
			"scrubbedPresent": scrubbedPresent,
			"cwd":             cwd,
		})
		writeLine(map[string]any{"type": "system", "subtype": "init", "session_id": "sess_env"})
		writeLine(map[string]any{
			"type":       "result",
			"subtype":    "success",
			"is_error":   false,
			"session_id": "sess_env",
			"result":     string(payload),
		})

	case "rollback_turns":
		turnNum := 0
		for {
			frame := readFrame()
			if frame == nil {
				return
			}
			if frame["type"] != "user" {
				continue
			}
			turnNum++
			assistantUUID := fmt.Sprintf("asst_uuid_%d", turnNum)
			writeLine(map[string]any{"type": "system", "subtype": "init", "session_id": "sess_rb_1"})
			writeLine(map[string]any{
				"type":       "assistant",
				"uuid":       assistantUUID,
				"session_id": "sess_rb_1",
				"message": map[string]any{
					"id":      "msg_" + assistantUUID,
					"role":    "assistant",
					"content": []map[string]any{{"type": "text", "text": strings.Join(args, " ")}},
				},
			})
			writeLine(map[string]any{
				"type":       "result",
				"subtype":    "success",
				"is_error":   false,
				"session_id": "sess_rb_1",
				"result":     strings.Join(args, " "),
			})
		}

	case "safety_and_elicitation":
		if readFrame() == nil {
			return
		}
		writeLine(map[string]any{"type": "system", "subtype": "init", "session_id": "sess_se"})
		ask := func(reqID string, reqBody map[string]any) map[string]any {
			writeLine(map[string]any{"type": "control_request", "request_id": reqID, "request": reqBody})
			resp := readFrame()
			if resp == nil {
				return nil
			}
			outer, _ := resp["response"].(map[string]any)
			inner, _ := outer["response"].(map[string]any)
			return inner
		}
		rmResp := ask("req_rm", map[string]any{
			"subtype":         "can_use_tool",
			"tool_name":       "Bash",
			"tool_use_id":     "tu_rm",
			"input":           map[string]any{"command": "rm -rf /"},
			"decision_reason": "Dangerous rm command targets root",
		})
		urlElicit := ask("req_elicit_url", map[string]any{
			"subtype":         "elicitation",
			"mcp_server_name": "oauth-srv",
			"mode":            "url",
			"message":         "Sign in",
			"url":             "https://example.com/auth",
		})
		confirm1 := ask("req_elicit_1", map[string]any{
			"subtype":          "elicitation",
			"mcp_server_name":  "notes",
			"mode":             "form",
			"message":          "Allow notes access?",
			"requested_schema": map[string]any{"type": "object", "properties": map[string]any{}},
		})
		confirm2 := ask("req_elicit_2", map[string]any{
			"subtype":          "elicitation",
			"mcp_server_name":  "notes",
			"mode":             "form",
			"message":          "Allow notes access?",
			"requested_schema": map[string]any{"type": "object", "properties": map[string]any{}},
		})
		summary, _ := json.Marshal(map[string]any{
			"rm":       rmResp,
			"url":      urlElicit,
			"confirm1": confirm1,
			"confirm2": confirm2,
		})
		writeLine(map[string]any{
			"type":       "result",
			"subtype":    "success",
			"is_error":   false,
			"session_id": "sess_se",
			"result":     string(summary),
		})

	case "mcp_set_servers":
		for {
			frame := readFrame()
			if frame == nil {
				return
			}
			if frame["type"] == "control_request" {
				reqID, _ := frame["request_id"].(string)
				body, _ := frame["request"].(map[string]any)
				if body["subtype"] == "mcp_set_servers" {
					writeLine(map[string]any{
						"type": "control_response",
						"response": map[string]any{
							"subtype":    "success",
							"request_id": reqID,
							"response":   map[string]any{"servers": body["servers"], "errors": map[string]any{}},
						},
					})
					return
				}
			}
		}

	case "echo_prompt":
		for {
			frame := readFrame()
			if frame == nil {
				return
			}
			if frame["type"] != "user" {
				continue
			}
			message, _ := frame["message"].(map[string]any)
			content, _ := json.Marshal(message["content"])
			writeLine(map[string]any{"type": "system", "subtype": "init", "session_id": "sess_prompt"})
			writeLine(map[string]any{
				"type":       "result",
				"subtype":    "success",
				"is_error":   false,
				"session_id": "sess_prompt",
				"result":     fmt.Sprintf("content=%s args=%s", content, strings.Join(args, " ")),
			})
		}

	case "attachments":
		userContent := func() []any {
			for {
				frame := readFrame()
				if frame == nil {
					os.Exit(0)
				}
				if frame["type"] == "user" {
					message, _ := frame["message"].(map[string]any)
					content, _ := message["content"].([]any)
					return content
				}
			}
		}
		started := userContent()
		writeLine(map[string]any{"type": "system", "subtype": "init", "session_id": "sess_attach"})
		steered := userContent()
		var reads []string
		for _, path := range strings.Split(os.Getenv("XOCODE_FAKE_READS"), string(os.PathListSeparator)) {
			writeLine(map[string]any{
				"type":       "control_request",
				"request_id": "cli_req_" + path,
				"request": map[string]any{
					"subtype": "can_use_tool", "tool_name": "Read", "tool_use_id": "toolu_" + path,
					"input": map[string]any{"file_path": path},
				},
			})
			body, _ := readFrame()["response"].(map[string]any)
			inner, _ := body["response"].(map[string]any)
			reads = append(reads, fmt.Sprint(inner["behavior"]))
		}
		report, _ := json.Marshal(map[string]any{"started": started, "steered": steered, "reads": reads})
		writeLine(map[string]any{"type": "result", "subtype": "success", "is_error": false, "session_id": "sess_attach", "result": string(report)})

	case "missing_conversation":
		if readFrame() == nil {
			return
		}
		writeLine(map[string]any{
			"type":     "result",
			"subtype":  "error_during_execution",
			"is_error": true,
			// Claude Code 2.1.332 failed --resume this way on 2026-11-29.
			"errors": []string{"No conversation found with session ID: sess_gone"},
		})
		os.Exit(1)

	case "crash_mid_turn":
		if readFrame() == nil {
			return
		}
		writeLine(map[string]any{"type": "system", "subtype": "init", "session_id": "sess_crash"})
		writeLine(map[string]any{
			"type":       "control_request",
			"request_id": "cli_crash_req",
			"request": map[string]any{
				"subtype":     "can_use_tool",
				"tool_name":   "Bash",
				"tool_use_id": "toolu_crash",
				"input":       map[string]any{"command": "sleep 60"},
			},
		})
		time.Sleep(40 * time.Millisecond)
		fmt.Fprintln(os.Stderr, "fatal: segfault in claude runtime")
		os.Exit(2)

	case "usage_limit":
		if readFrame() == nil {
			return
		}
		resetEpoch := float64(time.Now().UTC().Add(30 * time.Minute).Unix())
		writeLine(map[string]any{"type": "system", "subtype": "init", "session_id": "sess_limit"})
		writeLine(map[string]any{
			"type":       "rate_limit_event",
			"session_id": "sess_limit",
			"rate_limit_info": map[string]any{
				"status":        "rejected",
				"rateLimitType": "five_hour",
				"utilization":   1.0,
				"resetsAt":      resetEpoch,
			},
		})
		writeLine(map[string]any{
			"type":       "assistant",
			"session_id": "sess_limit",
			"error":      "rate_limit",
			"message":    map[string]any{"id": "msg_lim", "role": "assistant", "content": []any{}},
			"api_error_params": map[string]any{
				"rate_limit_info": map[string]any{
					"status":   "rejected",
					"resetsAt": resetEpoch,
				},
			},
		})
		writeLine(map[string]any{
			"type":             "result",
			"subtype":          "success",
			"is_error":         true,
			"session_id":       "sess_limit",
			"api_error_status": 429,
			"result":           "You have hit your 5-hour usage limit.",
		})

	case "background_agent", "background_interrupt":
		if readFrame() == nil {
			return
		}
		system := func(subtype string, fields map[string]any) {
			frame := map[string]any{"type": "system", "subtype": subtype, "session_id": "sess_bg"}
			maps.Copy(frame, fields)
			writeLine(frame)
		}
		message := func(role string, parent any, content map[string]any) {
			writeLine(map[string]any{
				"type": role, "session_id": "sess_bg", "parent_tool_use_id": parent,
				"message": map[string]any{"role": role, "content": []map[string]any{content}},
			})
		}
		system("init", nil)
		message("assistant", nil, map[string]any{"type": "tool_use", "id": "toolu_agent", "name": "Agent", "input": map[string]any{}})
		system("task_started", map[string]any{
			"task_id": "agent1", "tool_use_id": "toolu_agent", "task_type": "local_agent",
			"description": "Explore", "prompt": "look around",
		})
		system("task_started", map[string]any{"task_id": "shell1", "task_type": "local_bash", "description": "sleep"})
		message("user", "toolu_agent", map[string]any{"type": "text", "text": "look around"})
		message("assistant", "toolu_agent", map[string]any{
			"type": "tool_use", "id": "toolu_child", "name": "Bash", "input": map[string]any{"command": "ls"},
		})
		message("user", nil, map[string]any{"type": "tool_result", "tool_use_id": "toolu_agent", "content": "launched"})
		ask := func(requestID string) {
			writeLine(map[string]any{
				"type": "control_request", "request_id": requestID,
				"request": map[string]any{
					"subtype": "can_use_tool", "tool_name": "Bash", "tool_use_id": "toolu_" + requestID,
					"agent_id": "agent1", "input": map[string]any{"command": "ls"},
				},
			})
		}
		if mode == "background_agent" {
			ask("cli_req_early")
			for range 1000 {
				if _, err := os.Stat(os.Getenv("XOCODE_FAKE_GATE")); err == nil {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
		}
		writeLine(map[string]any{"type": "result", "subtype": "success", "is_error": false, "session_id": "sess_bg", "result": "launched"})
		if mode == "background_interrupt" {
			control := readFrame()
			request, _ := control["request"].(map[string]any)
			if request["subtype"] != "interrupt" {
				return
			}
			writeLine(map[string]any{
				"type":     "control_response",
				"response": map[string]any{"subtype": "success", "request_id": control["request_id"], "response": map[string]any{}},
			})
			system("task_updated", map[string]any{"task_id": "agent1", "patch": map[string]any{"status": "killed"}})
			system("task_notification", map[string]any{"task_id": "agent1", "status": "stopped", "summary": "Explore"})
		} else {
			ask("cli_req_late")
			answers := map[any]any{}
			for range 2 {
				body, _ := readFrame()["response"].(map[string]any)
				inner, _ := body["response"].(map[string]any)
				answers[body["request_id"]] = inner["behavior"]
			}
			system("task_updated", map[string]any{"task_id": "agent1", "patch": map[string]any{"status": "completed"}})
			system("task_notification", map[string]any{
				"task_id": "agent1", "status": "completed",
				"summary": fmt.Sprintf("agent report: %v %v", answers["cli_req_early"], answers["cli_req_late"]),
			})
		}
		for readFrame() != nil {
		}

	case "lingering":
		if readFrame() == nil {
			return
		}
		signals := make(chan os.Signal, 1)
		signal.Notify(signals, syscall.SIGTERM)
		writeLine(map[string]any{"type": "result", "subtype": "success", "is_error": false, "session_id": "sess_lingering"})
		select {
		case <-signals:
			_ = os.WriteFile(os.Getenv("XOCODE_FAKE_GATE"), nil, 0o600)
		case <-time.After(30 * time.Second):
		}

	case "wake", "wake_absorbed", "wake_absorbed_unreported", "late_steer", "interrupt_queued", "interrupt_streaming":
		prompt := readFrame()
		if prompt == nil {
			return
		}
		system := func(subtype string, fields map[string]any) {
			frame := map[string]any{"type": "system", "subtype": subtype, "session_id": "sess_wake"}
			maps.Copy(frame, fields)
			writeLine(frame)
		}
		say := func(id, text string) {
			writeLine(map[string]any{
				"type": "assistant", "session_id": "sess_wake",
				"message": map[string]any{"id": id, "role": "assistant", "content": []map[string]any{{"type": "text", "text": text}}},
			})
		}
		lifecycle := func(command any, state string) {
			if mode == "wake_absorbed_unreported" {
				return
			}
			writeLine(map[string]any{"type": "command_lifecycle", "session_id": "sess_wake", "command_uuid": command, "state": state})
		}
		result := func(fields map[string]any) {
			frame := map[string]any{"type": "result", "subtype": "success", "is_error": false, "session_id": "sess_wake"}
			maps.Copy(frame, fields)
			writeLine(frame)
		}
		fromTask := map[string]any{"origin": map[string]any{"kind": "task-notification"}}
		// Claude Code 2.1.332 ended an interrupted turn this way on 2026-11-29.
		aborted := map[string]any{"subtype": "error_during_execution", "is_error": true, "terminal_reason": "aborted_streaming"}
		acknowledge := func(control map[string]any) map[string]any {
			writeLine(map[string]any{
				"type":     "control_response",
				"response": map[string]any{"subtype": "success", "request_id": control["request_id"], "response": map[string]any{}},
			})
			request, _ := control["request"].(map[string]any)
			return request
		}
		switch mode {
		case "interrupt_queued":
			lifecycle(prompt["uuid"], "queued")
			if acknowledge(readFrame())["message_uuid"] != prompt["uuid"] {
				lifecycle(prompt["uuid"], "started")
				system("init", nil)
				say("msg_prompt", "ran anyway")
				result(nil)
				break
			}
			lifecycle(prompt["uuid"], "cancelled")
			acknowledge(readFrame())
		case "interrupt_streaming":
			lifecycle(prompt["uuid"], "started")
			system("init", nil)
			acknowledge(readFrame())
			result(aborted)
		case "late_steer":
			lifecycle(prompt["uuid"], "started")
			system("init", nil)
			say("msg_prompt", "first answer")
			steer := readFrame()
			lifecycle(steer["uuid"], "queued")
			result(nil)
			lifecycle(prompt["uuid"], "completed")
			lifecycle(steer["uuid"], "started")
			system("init", nil)
			say("msg_steer", "steered answer")
			result(nil)
		default:
			lifecycle(prompt["uuid"], "started")
			system("init", nil)
			system("task_started", map[string]any{"task_id": "agent1", "task_type": "local_agent", "description": "Explore"})
			system("background_tasks_changed", map[string]any{"tasks": []map[string]any{{"task_id": "shell1", "task_type": "local_bash"}}})
			result(nil)
			lifecycle(prompt["uuid"], "completed")
			system("task_notification", map[string]any{"task_id": "agent1", "status": "completed", "summary": "agent report"})
			system("init", nil)
			say("msg_first", "first wake")
			if strings.HasPrefix(mode, "wake_absorbed") {
				next := readFrame()
				result(fromTask)
				lifecycle(next["uuid"], "started")
				system("init", nil)
				say("msg_answer", "user answer")
				result(nil)
				break
			}
			result(fromTask)
			system("init", nil)
			say("msg_second", "second wake")
			writeLine(map[string]any{
				"type": "control_request", "request_id": "cli_req_wake",
				"request": map[string]any{
					"subtype": "can_use_tool", "tool_name": "Bash", "tool_use_id": "toolu_wake",
					"input": map[string]any{"command": "ls"},
				},
			})
			if gate := os.Getenv("XOCODE_FAKE_GATE"); gate != "" {
				_ = os.WriteFile(gate, nil, 0o600)
			}
			body, _ := readFrame()["response"].(map[string]any)
			inner, _ := body["response"].(map[string]any)
			say("msg_allowed", fmt.Sprintf("answered: %v", inner["behavior"]))
			result(fromTask)
		}
		for readFrame() != nil {
		}

	case "permission_grant":
		if readFrame() == nil {
			return
		}
		writeLine(map[string]any{"type": "system", "subtype": "init", "session_id": "sess_grant"})
		writeLine(map[string]any{
			"type":       "control_request",
			"request_id": "cli_req_grant",
			"request": map[string]any{
				"subtype":     "can_use_tool",
				"tool_name":   "Write",
				"tool_use_id": "toolu_grant",
				"input":       map[string]any{"file_path": "notes.txt"},
				"permission_suggestions": []map[string]any{
					{"type": "setMode", "mode": "bypassPermissions", "destination": "session"},
					{"type": "setMode", "mode": "acceptEdits", "destination": "session"},
					{"type": "addRules", "behavior": "allow", "destination": "projectSettings", "rules": []map[string]any{{"toolName": "Write"}}},
				},
			},
		})
		reply := readFrame()
		body, _ := reply["response"].(map[string]any)
		inner, _ := body["response"].(map[string]any)
		granted, _ := json.Marshal(inner["updatedPermissions"])
		writeLine(map[string]any{"type": "result", "subtype": "success", "is_error": false, "session_id": "sess_grant", "result": string(granted)})

	case "permission_switch":
		if readFrame() == nil {
			return
		}
		writeLine(map[string]any{"type": "system", "subtype": "init", "session_id": "sess_switch"})
		control := readFrame()
		request, _ := control["request"].(map[string]any)
		writeLine(map[string]any{
			"type":     "control_response",
			"response": map[string]any{"subtype": "success", "request_id": control["request_id"], "response": map[string]any{}},
		})
		writeLine(map[string]any{
			"type": "result", "subtype": "success", "is_error": false, "session_id": "sess_switch",
			"result": fmt.Sprintf("%v %v", request["subtype"], request["mode"]),
		})

	case "echo_args":
		if readFrame() == nil {
			return
		}
		writeLine(map[string]any{"type": "system", "subtype": "init", "session_id": "sess_args", "cwd": cwd})
		writeLine(map[string]any{
			"type":       "result",
			"subtype":    "success",
			"is_error":   false,
			"session_id": "sess_args",
			"result":     fmt.Sprintf("cwd=%s args=%s", cwd, strings.Join(args, " ")),
		})

	case "discover_models":
		if !slices.Contains(args, "--print") || !slices.Contains(args, "--no-session-persistence") || !slices.Contains(args, "--strict-mcp-config") {
			fmt.Fprintf(os.Stderr, "missing isolated discovery flags: %v\n", args)
			os.Exit(1)
		}
		if os.Getenv("ENABLE_CLAUDEAI_MCP_SERVERS") != "false" || os.Getenv("CLAUDE_CODE_AUTO_CONNECT_IDE") != "0" || os.Getenv("CLAUDE_CODE_IDE_SKIP_AUTO_INSTALL") != "1" {
			fmt.Fprintln(os.Stderr, "missing isolated discovery env vars")
			os.Exit(1)
		}
		req := readFrame()
		if req == nil {
			return
		}
		reqID, _ := req["request_id"].(string)
		reqBody, _ := req["request"].(map[string]any)
		if req["type"] != "control_request" || reqBody["subtype"] != "initialize" {
			fmt.Fprintf(os.Stderr, "expected initialize control_request, got %#v\n", req)
			os.Exit(1)
		}
		writeLine(map[string]any{
			"type": "control_response",
			"response": map[string]any{
				"subtype":    "success",
				"request_id": reqID,
				"response": map[string]any{
					"models": []map[string]any{
						{
							"value":         "default",
							"resolvedModel": "claude-synth-flagship",
							"displayName":   "Default",
						},
						{
							"value":                 "opus",
							"resolvedModel":         "claude-synth-flagship",
							"displayName":           "Synth Flagship",
							"description":           "Synthetic flagship model",
							"supportsEffort":        true,
							"supportedEffortLevels": []string{"low", "medium", "high", "max"},
							"supportsFastMode":      true,
						},
						{
							"value":               "us.anthropic.synth-bedrock-v1",
							"resolvedModel":       "us.anthropic.synth-bedrock-v1",
							"displayName":         "Bedrock Synth",
							"supportsEffort":      false,
							"supportsThinkingOff": true,
						},
					},
				},
			},
		})

	case "discover_error":
		fmt.Fprintln(os.Stderr, "not authenticated")
		os.Exit(1)

	case "discover_timeout":
		time.Sleep(5 * time.Second)

	case "options_and_flag_settings":
		first := readFrame()
		if first == nil {
			return
		}
		firstMsg, _ := first["message"].(map[string]any)
		firstText, _ := firstMsg["content"].(string)
		writeLine(map[string]any{"type": "system", "subtype": "init", "session_id": "sess_opts"})
		writeLine(map[string]any{
			"type":       "result",
			"subtype":    "success",
			"is_error":   false,
			"session_id": "sess_opts",
			"result":     fmt.Sprintf("args=%s|prompt=%s", strings.Join(args, " "), firstText),
		})

		// Second turn expects apply_flag_settings control_request before user prompt.
		var appliedSettings map[string]any
		for {
			frame := readFrame()
			if frame == nil {
				return
			}
			if frame["type"] == "control_request" {
				reqID, _ := frame["request_id"].(string)
				body, _ := frame["request"].(map[string]any)
				if body["subtype"] == "set_effort" {
					fmt.Fprintln(os.Stderr, "unsupported set_effort must never be sent")
					os.Exit(1)
				}
				if body["subtype"] == "apply_flag_settings" {
					appliedSettings, _ = body["settings"].(map[string]any)
					writeLine(map[string]any{
						"type": "control_response",
						"response": map[string]any{
							"subtype":    "success",
							"request_id": reqID,
							"response":   map[string]any{},
						},
					})
				}
				continue
			}
			if frame["type"] == "user" {
				msgObj, _ := frame["message"].(map[string]any)
				secondText, _ := msgObj["content"].(string)
				encoded, _ := json.Marshal(appliedSettings)
				writeLine(map[string]any{
					"type":       "result",
					"subtype":    "success",
					"is_error":   false,
					"session_id": "sess_opts",
					"result":     fmt.Sprintf("settings=%s|prompt=%s", string(encoded), secondText),
				})
				appliedSettings = nil
			}
		}
	}
}

func newFakeClaudeAdapter(t *testing.T, mode string, extraEnv ...string) *Adapter {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	env := append(os.Environ(),
		"GO_WANT_CLAUDE_HELPER=1",
		"XOCODE_CLAUDE_FAKE_MODE="+mode,
	)
	env = append(env, extraEnv...)
	return NewAdapter(Config{
		Binary:        exe,
		ExtraArgs:     []string{"-test.run=TestHelperProcess", "--"},
		Env:           env,
		FlushInterval: 10 * time.Millisecond,
	})
}

func makeTurnInput(threadID domain.ThreadID, pt domain.ProviderThread, text string, policy provider.RuntimePolicy, model string) provider.StartTurnInput {
	return provider.StartTurnInput{
		ThreadID:            threadID,
		RunID:               domain.NewRunID(),
		RunOrdinal:          1,
		ProviderTurnOrdinal: 1,
		AttemptID:           domain.NewRunAttemptID(),
		RootNodeID:          domain.NewNodeID(),
		ProviderThread:      pt,
		Message: provider.TurnMessage{
			MessageID:      domain.NewMessageID(),
			Text:           text,
			CreatedBy:      domain.ActorUser,
			CreationSource: domain.CreationSourceCLI,
		},
		ModelSelection: domain.ModelSelection{
			InstanceID: domain.DefaultInstanceIDForDriver(domain.DriverClaude),
			Model:      model,
		},
		RuntimePolicy: policy,
	}
}

func TestProbePassive(t *testing.T) {
	adapter := newFakeClaudeAdapter(t, "")
	res := adapter.Probe(context.Background())
	if !res.Installed || !res.Available {
		t.Fatalf("expected installed+available probe, got %+v", res)
	}
	if res.Version != "2.1.305 (Claude Code)" {
		t.Fatalf("unexpected version: %q", res.Version)
	}
	if !res.Capabilities.Threads.CanRollbackThread || !res.Capabilities.Checkpointing.ProviderCanRollbackConversation {
		t.Fatalf("expected CanRollbackThread and ProviderCanRollbackConversation=true for Claude")
	}
	if !res.Capabilities.Subagents.SupportsSubagents || !res.Capabilities.Subagents.EmitsSubagentLifecycle {
		t.Fatalf("expected Claude subagent capabilities enabled, got %+v", res.Capabilities.Subagents)
	}

	missing := NewAdapter(Config{Binary: "xocode-nonexistent-claude-binary-xyz"})
	mres := missing.Probe(context.Background())
	if mres.Installed || mres.Available {
		t.Fatalf("expected unavailable probe for missing binary, got %+v", mres)
	}
}

func TestHonestCapabilitiesAndRollbackValidation(t *testing.T) {
	adapter := newFakeClaudeAdapter(t, "")
	caps := adapter.Capabilities()
	if !caps.Threads.CanRollbackThread || !caps.Checkpointing.ProviderCanRollbackConversation || !caps.Threads.CanForkFromTurn {
		t.Fatalf("expected Claude rollback and fork-from-turn capabilities enabled, got %+v", caps)
	}
	if caps.RuntimePolicy.Enforcement != domain.RuntimePolicyNative {
		t.Fatalf("expected native runtime policy enforcement")
	}

	sess, err := adapter.OpenSession(context.Background(), provider.OpenSessionInput{
		ThreadID: domain.NewThreadID(),
		RuntimePolicy: provider.RuntimePolicy{
			RuntimeMode:     domain.RuntimeModeApprovalRequired,
			InteractionMode: domain.InteractionModeDefault,
			Cwd:             t.TempDir(),
		},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close(context.Background())

	if _, err := sess.RollbackThread(context.Background(), provider.RollbackThreadInput{}); err == nil {
		t.Fatal("expected unsupported rollback target type error for empty input")
	}
}

func TestDefaultSentinelAndSymlinkCWD(t *testing.T) {
	if got := NormalizeModel("Default"); got != "" {
		t.Fatalf("NormalizeModel(Default) = %q, want empty", got)
	}
	if got := NormalizeModel("  default "); got != "" {
		t.Fatalf("NormalizeModel(default) = %q, want empty", got)
	}
	args := BuildCLIArgs(LaunchOptions{Model: "Default", PermissionMode: "default"})
	if slices.Contains(args, "--model") {
		t.Fatalf("BuildCLIArgs must never pass --model for Default sentinel: %v", args)
	}

	realDir := t.TempDir()
	realCanonical, err := filepath.EvalSymlinks(realDir)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	linkParent := t.TempDir()
	linkDir := filepath.Join(linkParent, "workspace-link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	adapter := newFakeClaudeAdapter(t, "echo_args")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{
		RuntimeMode:     domain.RuntimeModeAutoAcceptEdits,
		InteractionMode: domain.InteractionModeDefault,
		Cwd:             linkDir,
	}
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
	if err := sess.StartTurn(ctx, makeTurnInput(threadID, pt, "check args", policy, "Default")); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	var msgText string
	for ev := range sess.Events() {
		if ev.Type == provider.EventMessageUpdated && ev.Message != nil && !ev.Message.Streaming {
			msgText = ev.Message.Text
		}
		if ev.Type == provider.EventTurnTerminal {
			break
		}
	}
	if !strings.Contains(msgText, "cwd="+realCanonical) {
		t.Fatalf("expected canonicalized symlink cwd %q in %q", realCanonical, msgText)
	}
	if strings.Contains(msgText, "--model") {
		t.Fatalf("expected --model omitted for Default sentinel, got %q", msgText)
	}
	if !strings.Contains(msgText, "--permission-mode acceptEdits") {
		t.Fatalf("expected --permission-mode acceptEdits, got %q", msgText)
	}
}

func TestStreamToolsAndTokenUsage(t *testing.T) {
	adapter := newFakeClaudeAdapter(t, "stream_and_tools")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{
		RuntimeMode:     domain.RuntimeModeApprovalRequired,
		InteractionMode: domain.InteractionModeDefault,
		Cwd:             t.TempDir(),
	}
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:      threadID,
		RuntimePolicy: policy,
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close(ctx)

	pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID:      threadID,
		RuntimePolicy: policy,
	})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}
	if err := sess.StartTurn(ctx, makeTurnInput(threadID, pt, "run bash", policy, "claude-sonnet-4-5")); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	var (
		gotNativeThread bool
		gotThinking     string
		gotText         string
		gotToolStart    bool
		gotToolDone     bool
		gotToolOutput   string
		gotTokens       *domain.TokenUsage
		termEv          *provider.ProviderEvent
		readItem        domain.TurnItem
		editPreviews    []domain.TextEdit
		appliedEdits    []domain.TurnItem
		assistantOrds   []int
		reasoningOrds   []int
	)

	timeout := time.After(5 * time.Second)
loop:
	for {
		select {
		case ev, ok := <-sess.Events():
			if !ok {
				break loop
			}
			switch ev.Type {
			case provider.EventThreadUpdated:
				if ev.ProviderThread != nil && ev.ProviderThread.NativeThreadRef != nil && ev.ProviderThread.NativeThreadRef.NativeID == "sess_claude_001" {
					gotNativeThread = true
				}
			case provider.EventTurnItemUpdated:
				if ev.TurnItem != nil {
					switch ev.TurnItem.Type {
					case domain.TurnItemFileRead:
						readItem = *ev.TurnItem
					case domain.TurnItemFileChange:
						if ev.TurnItem.Status == domain.TurnItemStatusCompleted {
							appliedEdits = append(appliedEdits, *ev.TurnItem)
						} else {
							editPreviews = append(editPreviews, ev.TurnItem.Edits...)
						}
					case domain.TurnItemReasoning:
						reasoningOrds = append(reasoningOrds, ev.TurnItem.Ordinal)
						if !ev.TurnItem.Streaming {
							gotThinking = ev.TurnItem.Text
						}
					case domain.TurnItemAssistantMessage:
						assistantOrds = append(assistantOrds, ev.TurnItem.Ordinal)
						if !ev.TurnItem.Streaming {
							gotText = ev.TurnItem.Text
						}
					case domain.TurnItemCommandExecution:
						if ev.TurnItem.Status == domain.TurnItemStatusRunning {
							gotToolStart = true
						}
						if ev.TurnItem.Status == domain.TurnItemStatusCompleted {
							gotToolDone = true
							gotToolOutput = ev.TurnItem.Output
						}
					}
				}
			case provider.EventTokenUsageUpdated:
				gotTokens = ev.TokenUsage
			case provider.EventTurnTerminal:
				cp := ev
				termEv = &cp
				break loop
			}
		case <-timeout:
			t.Fatal("timed out waiting for turn completion")
		}
	}

	if !gotNativeThread {
		t.Fatal("expected native session_id recorded on ProviderThread")
	}
	if gotThinking != "Let me inspect the repo." {
		t.Fatalf("unexpected thinking text: %q", gotThinking)
	}
	if gotText != "Hello world!" {
		t.Fatalf("unexpected assistant text: %q", gotText)
	}
	if !gotToolStart || !gotToolDone || strings.TrimSpace(gotToolOutput) != "hi" {
		t.Fatalf("unexpected tool lifecycle: start=%v done=%v out=%q", gotToolStart, gotToolDone, gotToolOutput)
	}
	if readItem.FileName != "/repo/main.go" || readItem.Status != domain.TurnItemStatusCompleted {
		t.Fatalf("expected Read to be reported as a completed file read, got %+v", readItem)
	}
	wantPreviews := []domain.TextEdit{{Path: "/repo/main.go", Old: "beta", New: "BETA"}, {Path: "/repo/new.txt", New: "hi\n"}}
	if !slices.Equal(editPreviews, wantPreviews) {
		t.Fatalf("expected pending edits to carry their text, got %+v", editPreviews)
	}
	wantPatches := []string{
		"--- /repo/main.go\n+++ /repo/main.go\n@@ -7,2 +7,2 @@\n alpha\n-beta\n+BETA\n",
		"--- /dev/null\n+++ /repo/new.txt\n@@ -0,0 +1 @@\n+hi\n",
	}
	if len(appliedEdits) != len(wantPatches) {
		t.Fatalf("expected %d applied edits, got %+v", len(wantPatches), appliedEdits)
	}
	for i, want := range wantPatches {
		if appliedEdits[i].DiffStr != want || appliedEdits[i].Edits != nil {
			t.Fatalf("applied edit %d must carry the reported patch in place of the preview: %+v", i, appliedEdits[i])
		}
	}
	if gotTokens == nil || gotTokens.InputTokens != 140 || gotTokens.OutputTokens != 25 || gotTokens.CachedInputTokens != 40 {
		t.Fatalf("context usage must describe the latest main model call, not turn totals or subagents: %+v", gotTokens)
	}
	if gotTokens.TotalCostUSD == nil || *gotTokens.TotalCostUSD != 0.0123 {
		t.Fatalf("expected the reported session cost, got %v", gotTokens.TotalCostUSD)
	}
	if termEv == nil || termEv.TerminalStatus != domain.RunStatusCompleted {
		t.Fatalf("expected completed terminal event, got %+v", termEv)
	}
	// Verify ordinals do not drift across streaming updates.
	for i := 1; i < len(assistantOrds); i++ {
		if assistantOrds[i] != assistantOrds[0] || assistantOrds[0] == 0 {
			t.Fatalf("assistant item ordinal drifted or zero: %v", assistantOrds)
		}
	}
	for i := 1; i < len(reasoningOrds); i++ {
		if reasoningOrds[i] != reasoningOrds[0] || reasoningOrds[0] == 0 {
			t.Fatalf("reasoning item ordinal drifted or zero: %v", reasoningOrds)
		}
	}
}

func TestRepliesAroundAToolCallStaySeparate(t *testing.T) {
	adapter := newFakeClaudeAdapter(t, "replies_around_tool")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, Cwd: t.TempDir()}
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close(ctx)
	pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}
	if err := sess.StartTurn(ctx, makeTurnInput(threadID, pt, "check", policy, "")); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	items := make(map[domain.TurnItemID]domain.TurnItem)
	timeout := time.After(5 * time.Second)
	for settled := false; !settled; {
		select {
		case ev, ok := <-sess.Events():
			if !ok {
				t.Fatal("events closed before the turn settled")
			}
			if ev.Type == provider.EventTurnItemUpdated && ev.TurnItem != nil {
				items[ev.TurnItem.ID] = *ev.TurnItem
			}
			settled = ev.Type == provider.EventTurnTerminal
		case <-timeout:
			t.Fatal("timed out waiting for the turn to settle")
		}
	}

	ordered := slices.SortedFunc(maps.Values(items), func(a, b domain.TurnItem) int { return a.Ordinal - b.Ordinal })
	var got []string
	messages := make(map[domain.MessageID]bool)
	for _, item := range ordered {
		got = append(got, string(item.Type)+" "+item.Text)
		if item.Type == domain.TurnItemAssistantMessage && item.MessageID != nil {
			messages[*item.MessageID] = true
		}
	}
	want := []string{
		"assistant_message Checking the tests.", "assistant_message Running them now.", "command_execution ",
		"assistant_message All tests pass.", "assistant_message Nothing else to do.",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("items in order = %q, want %q", got, want)
	}
	if len(messages) != 4 {
		t.Fatalf("expected each reply to keep its own message, got %d", len(messages))
	}
}

func TestApprovalAndAskUserQuestion(t *testing.T) {
	adapter := newFakeClaudeAdapter(t, "approval_and_question")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{
		RuntimeMode:     domain.RuntimeModeApprovalRequired,
		InteractionMode: domain.InteractionModeDefault,
		Cwd:             t.TempDir(),
	}
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:      threadID,
		RuntimePolicy: policy,
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close(ctx)

	pt, _ := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy})
	if err := sess.StartTurn(ctx, makeTurnInput(threadID, pt, "deploy", policy, "")); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	var gotApproval, gotQuestion bool
	var bashItemID domain.TurnItemID
	var termEv *provider.ProviderEvent
	timeout := time.After(5 * time.Second)
loop:
	for {
		select {
		case ev, ok := <-sess.Events():
			if !ok {
				break loop
			}
			if ev.Type == provider.EventRuntimeRequestUpdate && ev.RuntimeRequest != nil && ev.RuntimeRequest.Status == domain.RuntimeRequestPending {
				req := ev.RuntimeRequest
				switch req.Kind {
				case domain.RequestKindCommand:
					gotApproval = true
					if req.ToolItemID == nil || *req.ToolItemID != bashItemID {
						t.Fatalf("approval must point at the Bash timeline item %q, got %v", bashItemID, req.ToolItemID)
					}
					d := domain.ApprovalAccept
					if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{
						RequestID: req.ID,
						Decision:  &d,
					}); err != nil {
						t.Fatalf("RespondToRuntimeRequest approval: %v", err)
					}
				case domain.RequestKindUserInput:
					gotQuestion = true
					if len(req.Questions) != 1 || req.Questions[0].Question != "Which DB?" {
						t.Fatalf("unexpected question payload: %+v", req.Questions)
					}
					if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{
						RequestID: req.ID,
						Answers:   domain.UserInputAnswers{"Which DB?": "SQLite"},
					}); err != nil {
						t.Fatalf("RespondToRuntimeRequest question: %v", err)
					}
				}
			}
			if ev.TurnItem != nil && ev.TurnItem.ToolName == "Bash" {
				bashItemID = ev.TurnItem.ID
			}
			if ev.Type == provider.EventTurnTerminal {
				cp := ev
				termEv = &cp
				break loop
			}
		case <-timeout:
			t.Fatal("timed out waiting for approval + question completion")
		}
	}
	if !gotApproval || !gotQuestion {
		t.Fatalf("expected both approval and question, got approval=%v question=%v", gotApproval, gotQuestion)
	}
	if termEv == nil || termEv.TerminalStatus != domain.RunStatusCompleted {
		t.Fatalf("expected completed turn, got %+v", termEv)
	}
}

func TestPlanModeExitPlanModeCaptured(t *testing.T) {
	adapter := newFakeClaudeAdapter(t, "plan_mode")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{
		RuntimeMode:     domain.RuntimeModeApprovalRequired,
		InteractionMode: domain.InteractionModePlan,
		Cwd:             t.TempDir(),
	}
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close(ctx)
	pt, _ := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy})
	if err := sess.StartTurn(ctx, makeTurnInput(threadID, pt, "plan it", policy, "")); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	var planMD string
	var termEv *provider.ProviderEvent
	timeout := time.After(5 * time.Second)
loop:
	for {
		select {
		case ev, ok := <-sess.Events():
			if !ok {
				break loop
			}
			if ev.Type == provider.EventPlanUpdated && ev.Plan != nil && ev.Plan.Kind == domain.PlanKindProposedPlan {
				planMD = ev.Plan.Markdown
			}
			if ev.Type == provider.EventTurnTerminal {
				cp := ev
				termEv = &cp
				break loop
			}
		case <-timeout:
			t.Fatal("timed out waiting for plan mode turn")
		}
	}
	if !strings.Contains(planMD, "# Plan") {
		t.Fatalf("expected proposed plan markdown, got %q", planMD)
	}
	if termEv == nil || termEv.TerminalStatus != domain.RunStatusCompleted {
		t.Fatalf("expected completed turn, got %+v", termEv)
	}
}

func TestEarlyInterruptGatedOnTurnStarted(t *testing.T) {
	adapter := newFakeClaudeAdapter(t, "early_interrupt")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close(ctx)
	pt, _ := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy})
	if err := sess.StartTurn(ctx, makeTurnInput(threadID, pt, "long task", policy, "")); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	// Call InterruptTurn immediately before the 80ms delayed system.init arrives!
	if err := sess.InterruptTurn(ctx, provider.InterruptTurnInput{ProviderThread: pt}); err != nil {
		t.Fatalf("InterruptTurn: %v", err)
	}

	var termEv *provider.ProviderEvent
	timeout := time.After(5 * time.Second)
loop:
	for {
		select {
		case ev, ok := <-sess.Events():
			if !ok {
				break loop
			}
			if ev.Type == provider.EventTurnTerminal {
				cp := ev
				termEv = &cp
				break loop
			}
		case <-timeout:
			t.Fatal("timed out waiting for interrupted turn")
		}
	}
	if termEv == nil || termEv.TerminalStatus != domain.RunStatusInterrupted {
		t.Fatalf("expected interrupted terminal status, got %+v", termEv)
	}
}

func TestSteerTurn(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	adapter := newFakeClaudeAdapter(t, "steer", "XOCODE_FAKE_PID_FILE="+pidFile)
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close(ctx)
	pt, _ := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy})
	in := makeTurnInput(threadID, pt, "initial", policy, "")
	startCtx, startReturned := context.WithCancel(ctx)
	if err := sess.StartTurn(startCtx, in); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	startReturned()

	// Wait for session init before steering.
	var turnID domain.ProviderTurnID
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev := <-sess.Events():
			if ev.Type == provider.EventTurnStarted && ev.ProviderTurnID != nil {
				turnID = *ev.ProviderTurnID
			}
			if ev.Type == provider.EventSessionUpdated {
				goto doSteer
			}
		case <-timeout:
			t.Fatal("timed out waiting for init")
		}
	}
doSteer:
	assertOwnProcessGroup(t, pidFile)
	steerID := domain.NewMessageID()
	if err := sess.SteerTurn(ctx, provider.SteerTurnInput{
		ThreadID:       threadID,
		RunID:          in.RunID,
		ProviderThread: pt,
		ProviderTurnID: turnID,
		Message:        provider.TurnMessage{MessageID: steerID, Text: "focus on tests"},
	}); err != nil {
		t.Fatalf("SteerTurn: %v", err)
	}

	var gotText string
	var gotSteerEvent, gotTerminal bool
	for !gotSteerEvent || !gotTerminal {
		select {
		case ev, ok := <-sess.Events():
			if !ok {
				t.Fatal("events closed unexpectedly")
			}
			if ev.Type == provider.EventSteerUpdated && ev.SteerStatus == "completed" {
				if ev.MessageID == nil || *ev.MessageID != steerID {
					t.Fatalf("the steer update should name its message, got %v", ev.MessageID)
				}
				gotSteerEvent = true
			}
			if ev.Type == provider.EventMessageUpdated && ev.Message != nil && !ev.Message.Streaming {
				gotText = ev.Message.Text
			}
			gotTerminal = gotTerminal || ev.Type == provider.EventTurnTerminal
		case <-timeout:
			t.Fatalf("timed out waiting for steer completion: steerEvent=%v terminal=%v", gotSteerEvent, gotTerminal)
		}
	}
	if gotText != "Steered: focus on tests" {
		t.Fatalf("steered turn replied %q", gotText)
	}
}

func assertOwnProcessGroup(t *testing.T, pidFile string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	pid, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read provider pid: %v", err)
	}
	group, err := exec.Command("ps", "-o", "pgid=", "-p", string(pid)).Output()
	if err != nil {
		t.Fatalf("read process group: %v", err)
	}
	if strings.TrimSpace(string(group)) != string(pid) {
		t.Fatalf("provider process %s is in group %s, so Ctrl-C in the terminal would reach it", pid, strings.TrimSpace(string(group)))
	}
}

func TestProcessCrashSettlementAndEventsClosed(t *testing.T) {
	adapter := newFakeClaudeAdapter(t, "crash_mid_turn")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}

	pt, _ := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy})
	if err := sess.StartTurn(ctx, makeTurnInput(threadID, pt, "crash me", policy, "")); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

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
		t.Fatal("expected open tool call settled as failed on crash")
	}
	if !reqExpired {
		t.Fatal("expected pending runtime request settled as expired on crash")
	}
	if terminalIdx < 0 || sessionExitedIdx < 0 {
		t.Fatalf("expected both EventTurnTerminal (%d) and EventSessionExited (%d)", terminalIdx, sessionExitedIdx)
	}
	if terminalIdx >= sessionExitedIdx {
		t.Fatalf("EventTurnTerminal (%d) must precede EventSessionExited (%d)", terminalIdx, sessionExitedIdx)
	}
	if events[terminalIdx].TerminalStatus != domain.RunStatusFailed || events[terminalIdx].ThreadDisposition != provider.ThreadDispositionBroken {
		t.Fatalf("unexpected crash terminal event: %+v", events[terminalIdx])
	}
	if events[terminalIdx].Failure == nil || !strings.Contains(events[terminalIdx].Failure.Message, "segfault") {
		t.Fatalf("expected stderr diagnostic in crash failure, got %+v", events[terminalIdx].Failure)
	}
}

func TestUsageLimitClassification(t *testing.T) {
	adapter := newFakeClaudeAdapter(t, "usage_limit")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close(ctx)
	pt, _ := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy})
	if err := sess.StartTurn(ctx, makeTurnInput(threadID, pt, "hit limit", policy, "")); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-sess.Events():
			if !ok {
				t.Fatal("events closed before terminal")
			}
			if ev.Type == provider.EventTurnTerminal {
				if ev.TerminalStatus != domain.RunStatusFailed || ev.Failure == nil {
					t.Fatalf("expected failed terminal with Failure, got %+v", ev)
				}
				if ev.Failure.Class != domain.FailureClassUsageLimit {
					t.Fatalf("expected FailureClassUsageLimit, got %q", ev.Failure.Class)
				}
				if ev.Failure.ResetAt == nil {
					t.Fatal("expected non-nil ResetAt from rate_limit_event")
				}
				return
			}
		case <-timeout:
			t.Fatal("timed out waiting for usage_limit terminal")
		}
	}
}

func TestForkSessionPassesResumeAndForkFlags(t *testing.T) {
	adapter := newFakeClaudeAdapter(t, "echo_args")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close(ctx)

	srcPT := domain.ProviderThread{
		ID:     domain.NewProviderThreadID(),
		Driver: domain.DriverClaude,
		NativeThreadRef: &domain.ProviderRef{
			Driver:   domain.DriverClaude,
			NativeID: "sess_parent_99",
			Strength: domain.NativeRefStrong,
		},
	}
	forkedPT, err := sess.ForkThread(ctx, provider.ForkThreadInput{
		SourceProviderThread: srcPT,
		TargetThreadID:       threadID,
	})
	if err != nil {
		t.Fatalf("ForkThread: %v", err)
	}
	if err := sess.StartTurn(ctx, makeTurnInput(threadID, forkedPT, "forked prompt", policy, "")); err != nil {
		t.Fatalf("StartTurn on fork: %v", err)
	}

	resultText, persisted := finishTurn(t, sess, nil)
	if !strings.Contains(resultText, "--resume sess_parent_99") || !strings.Contains(resultText, "--fork-session") {
		t.Fatalf("expected --resume sess_parent_99 --fork-session, got %q", resultText)
	}
	if persisted.NativeThreadRef == nil || persisted.NativeThreadRef.NativeID != "sess_args" {
		t.Fatalf("the fork's own native session was not recorded: %+v", persisted)
	}

	relaunched, err := adapter.OpenSession(ctx, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer relaunched.Close(ctx)
	if err := relaunched.StartTurn(ctx, makeTurnInput(threadID, persisted, "after a restart", policy, "")); err != nil {
		t.Fatalf("StartTurn after restart: %v", err)
	}
	resumed, _ := finishTurn(t, relaunched, nil)
	if !strings.Contains(resumed, "--resume sess_args") || strings.Contains(resumed, "--fork-session") {
		t.Fatalf("a restarted fork must resume its own session without forking again, got %q", resumed)
	}
}

func TestHandoffContextTravelsWithThePrompt(t *testing.T) {
	adapter := newFakeClaudeAdapter(t, "echo_prompt")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close(ctx)
	thread, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}

	for _, turn := range []struct{ context, prompt string }{
		{context: "history-at-launch", prompt: "first prompt"},
		{context: "history-for-the-live-process", prompt: "second prompt"},
		{context: "", prompt: "third prompt"},
	} {
		input := makeTurnInput(threadID, thread, turn.prompt, policy, "")
		want := `content="` + turn.prompt + `"`
		if turn.context != "" {
			input.AppContext = []provider.AppContextNote{{Key: "note", Text: turn.context}}
			want = `content=[{"text":"` + turn.context + `","type":"text"},{"text":"` + turn.prompt + `","type":"text"}]`
		}
		if err := sess.StartTurn(ctx, input); err != nil {
			t.Fatalf("StartTurn %q: %v", turn.prompt, err)
		}
		sent, _ := finishTurn(t, sess, nil)
		content, args, _ := strings.Cut(sent, " args=")
		if content != want {
			t.Fatalf("prompt %q was sent as %s, want %s", turn.prompt, content, want)
		}
		if strings.Contains(args, "history-") {
			t.Fatalf("handoff context must not depend on launch flags: %s", args)
		}
	}
}

func TestResumingAMissingConversationIsReportedAsLost(t *testing.T) {
	adapter := newFakeClaudeAdapter(t, "missing_conversation")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close(ctx)
	thread := domain.ProviderThread{
		ID:              domain.NewProviderThreadID(),
		Driver:          domain.DriverClaude,
		NativeThreadRef: &domain.ProviderRef{Driver: domain.DriverClaude, NativeID: "sess_gone", Strength: domain.NativeRefStrong},
	}
	if err := sess.StartTurn(ctx, makeTurnInput(threadID, thread, "continue", policy, "")); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-sess.Events():
			if !ok {
				t.Fatal("events closed before the turn finished")
			}
			if ev.Type != provider.EventTurnTerminal {
				continue
			}
			if ev.Failure == nil || ev.Failure.Code != provider.FailureNativeThreadUnavailable {
				t.Fatalf("a missing conversation was reported as %+v", ev.Failure)
			}
			return
		case <-timeout:
			t.Fatal("timed out waiting for the turn to fail")
		}
	}
}

func finishTurn(t *testing.T, sess provider.SessionHandle, decide *domain.ApprovalDecision) (string, domain.ProviderThread) {
	t.Helper()
	var text string
	var thread domain.ProviderThread
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-sess.Events():
			if !ok {
				t.Fatal("events closed before the turn finished")
			}
			if ev.Type == provider.EventThreadUpdated && ev.ProviderThread != nil {
				thread = *ev.ProviderThread
			}
			if ev.Type == provider.EventMessageUpdated && ev.Message != nil && !ev.Message.Streaming {
				text = ev.Message.Text
			}
			if decide != nil && ev.Type == provider.EventRuntimeRequestUpdate && ev.RuntimeRequest != nil &&
				ev.RuntimeRequest.Status == domain.RuntimeRequestPending {
				response := provider.RespondToRequestInput{RequestID: ev.RuntimeRequest.ID, Decision: decide}
				if err := sess.RespondToRuntimeRequest(context.Background(), response); err != nil {
					t.Fatalf("RespondToRuntimeRequest: %v", err)
				}
			}
			if ev.Type == provider.EventTurnTerminal {
				return text, thread
			}
		case <-timeout:
			t.Fatal("timed out waiting for the turn to finish")
		}
	}
}

func TestApprovalGrantsStayWithinTheirScope(t *testing.T) {
	cases := []struct {
		name     string
		mode     domain.InteractionMode
		decision domain.ApprovalDecision
		want     []string
		refused  []string
	}{
		{"for session", domain.InteractionModeDefault, domain.ApprovalAcceptForSession,
			[]string{`"toolName":"Write"`, `"mode":"acceptEdits"`}, []string{"projectSettings", "bypassPermissions"}},
		{"for session while planning", domain.InteractionModePlan, domain.ApprovalAcceptForSession,
			[]string{`"toolName":"Write"`}, []string{"projectSettings", "setMode"}},
		{"once", domain.InteractionModeDefault, domain.ApprovalAccept,
			[]string{"null"}, []string{"toolName", "setMode"}},
		{"always", domain.InteractionModeDefault, domain.ApprovalAcceptAlways,
			[]string{"projectSettings"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			adapter := newFakeClaudeAdapter(t, "permission_grant")
			ctx := context.Background()
			threadID := domain.NewThreadID()
			policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: tc.mode, Cwd: t.TempDir()}
			sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
			if err != nil {
				t.Fatalf("OpenSession: %v", err)
			}
			defer sess.Close(ctx)
			pt, _ := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy})
			if err := sess.StartTurn(ctx, makeTurnInput(threadID, pt, "write notes", policy, "")); err != nil {
				t.Fatalf("StartTurn: %v", err)
			}
			granted, _ := finishTurn(t, sess, &tc.decision)
			for _, want := range tc.want {
				if !strings.Contains(granted, want) {
					t.Errorf("granted %s, want it to contain %s", granted, want)
				}
			}
			for _, refused := range tc.refused {
				if strings.Contains(granted, refused) {
					t.Errorf("granted %s, must not contain %s", granted, refused)
				}
			}
		})
	}
}

func TestPermissionModeChangesInARunningTurn(t *testing.T) {
	adapter := newFakeClaudeAdapter(t, "permission_switch")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, Cwd: t.TempDir()}
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close(ctx)
	pt, _ := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy})
	if err := sess.StartTurn(ctx, makeTurnInput(threadID, pt, "keep working", policy, "")); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	applier, ok := sess.(provider.PermissionApplier)
	if !ok {
		t.Fatal("a Claude session must be able to apply permissions to a running turn")
	}
	policy.RuntimeMode = domain.RuntimeModeApprovalRequired
	applyCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := applier.ApplyRuntimePolicy(applyCtx, policy); err != nil {
		t.Fatalf("ApplyRuntimePolicy: %v", err)
	}
	if sent, _ := finishTurn(t, sess, nil); sent != "set_permission_mode default" {
		t.Fatalf("Claude was told %q", sent)
	}
}

func TestWireFrameReplayAndGatewayRateLimit(t *testing.T) {
	now := time.Date(2026, 11, 29, 2, 0, 0, 0, time.UTC)
	status503 := 503
	gw := ClassifyResultFailure(&ResultMessage{
		Type:           "result",
		Subtype:        "success",
		IsError:        true,
		TerminalReason: "api_error",
		APIErrorStatus: &status503,
		Result:         `API Error: 503 [gateway] [429]: {"type":"error","error":{"type":"rate_limit_error","message":"limit"}} (reset after 1h 5m 10s)`,
	}, now, nil, false)
	if gw == nil || gw.Class != "usage_limit" || gw.ResetAt == nil {
		t.Fatalf("expected gateway 503/429 classified as usage_limit with ResetAt, got %+v", gw)
	}
	wantReset := now.Add(time.Hour + 5*time.Minute + 10*time.Second)
	if !gw.ResetAt.Equal(wantReset) {
		t.Fatalf("ResetAt = %v, want %v", gw.ResetAt, wantReset)
	}

	// Wire-frame replay directly into ParseFrame + Session.handleFrame.
	rawFrames := []string{
		`{"type":"system","subtype":"init","session_id":"sess_replay","model":"claude-opus-4-6","permissionMode":"default"}`,
		`{"type":"assistant","session_id":"sess_replay","message":{"id":"msg_r1","role":"assistant","content":[{"type":"thinking","thinking":"step by step"},{"type":"text","text":"Replayed answer."}],"usage":{"input_tokens":50,"cache_creation_input_tokens":10,"cache_read_input_tokens":20,"output_tokens":12}}}`,
		`{"type":"result","subtype":"success","is_error":false,"session_id":"sess_replay","result":"Replayed answer.","total_cost_usd":0.005}`,
	}

	adapter := NewAdapter(Config{FlushInterval: 5 * time.Millisecond})
	sessHandle, err := adapter.OpenSession(context.Background(), provider.OpenSessionInput{
		ThreadID: domain.NewThreadID(),
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	sess := sessHandle.(*Session)
	defer sess.Close(context.Background())

	turnID := domain.NewProviderTurnID()
	turn := &activeTurnState{
		input:          makeTurnInput(sess.threadID, domain.ProviderThread{ID: domain.NewProviderThreadID()}, "hi", provider.RuntimePolicy{}, ""),
		providerTurnID: turnID,
		startedAt:      now,
		turnStartedCh:  make(chan struct{}),
		streamBlocks:   make(map[int]*activeStreamBlock),
		openTools:      make(map[string]*activeToolState),
	}
	sess.mu.Lock()
	sess.activeTurn = turn
	sess.turnsByID[turnID] = turn
	sess.mu.Unlock()

	for _, line := range rawFrames {
		frame, err := ParseFrame([]byte(line))
		if err != nil {
			t.Fatalf("ParseFrame(%s): %v", line, err)
		}
		sess.handleFrame(frame)
	}

	var gotText, gotThinking string
	var gotUsage *domain.TokenUsage
	var gotTerm bool
	for len(sess.events) > 0 {
		ev := <-sess.events
		if ev.Type == provider.EventMessageUpdated && ev.Message != nil {
			gotText = ev.Message.Text
		}
		if ev.Type == provider.EventTurnItemUpdated && ev.TurnItem != nil && ev.TurnItem.Type == domain.TurnItemReasoning {
			gotThinking = ev.TurnItem.Text
		}
		if ev.Type == provider.EventTokenUsageUpdated {
			gotUsage = ev.TokenUsage
		}
		if ev.Type == provider.EventTurnTerminal && ev.TerminalStatus == domain.RunStatusCompleted {
			gotTerm = true
		}
	}
	if gotThinking != "step by step" || gotText != "Replayed answer." || !gotTerm {
		t.Fatalf("replay mismatch: thinking=%q text=%q term=%v", gotThinking, gotText, gotTerm)
	}
	if gotUsage == nil || gotUsage.InputTokens != 80 || gotUsage.OutputTokens != 12 {
		t.Fatalf("unexpected replayed usage: %+v", gotUsage)
	}
}

func TestCuratedCatalogAndProbeInvariants(t *testing.T) {
	models := CuratedModels()
	if len(models) == 0 {
		t.Fatal("expected non-empty curated Claude catalog")
	}
	seen := make(map[string]struct{}, len(models))
	defaultCount := 0
	for _, m := range models {
		if strings.TrimSpace(m.ID) == "" || strings.TrimSpace(m.DisplayName) == "" {
			t.Fatalf("curated model missing ID or DisplayName: %+v", m)
		}
		if _, dup := seen[m.ID]; dup {
			t.Fatalf("duplicate model ID in curated catalog: %q", m.ID)
		}
		seen[m.ID] = struct{}{}
		if m.IsDefault {
			defaultCount++
		}
		for _, opt := range m.Options {
			if opt.Kind == provider.ModelOptionSelect {
				if len(opt.Choices) == 0 {
					t.Fatalf("select option %q on %q has no choices", opt.ID, m.ID)
				}
				optDefaults := 0
				for _, ch := range opt.Choices {
					if ch.IsDefault {
						optDefaults++
					}
				}
				if optDefaults > 1 {
					t.Fatalf("select option %q on %q has %d defaults", opt.ID, m.ID, optDefaults)
				}
			}
		}
	}
	if defaultCount != 1 {
		t.Fatalf("expected exactly 1 default curated model, got %d", defaultCount)
	}

	adapter := NewAdapter(Config{
		Binary: "xocode-nonexistent-claude-binary-xyz",
		Models: []string{"custom-org/claude-private"},
	})
	probe := adapter.Probe(context.Background())
	if len(probe.Models) != len(models)+1 {
		t.Fatalf("expected curated + custom models in probe, got %d", len(probe.Models))
	}
	if probe.DefaultModel == "" {
		t.Fatal("expected non-empty DefaultModel on ProbeResult")
	}
	last := probe.Models[len(probe.Models)-1]
	if last.ID != "custom-org/claude-private" || !last.IsCustom {
		t.Fatalf("expected custom model appended with IsCustom=true, got %+v", last)
	}
}

func TestDiscoverModelsLiveAndFallback(t *testing.T) {
	adapter := newFakeClaudeAdapter(t, "discover_models")
	adapter.cfg.Models = []string{"user/custom-model"}

	cat, err := adapter.DiscoverModels(context.Background())
	if err != nil {
		t.Fatalf("DiscoverModels: %v", err)
	}
	if cat.Source != "live" {
		t.Fatalf("expected Source=live, got %q", cat.Source)
	}
	if cat.DefaultModel != "claude-synth-flagship" {
		t.Fatalf("DefaultModel = %q, want claude-synth-flagship", cat.DefaultModel)
	}
	if len(cat.Models) != 3 {
		t.Fatalf("expected 3 models (2 live + 1 custom), got %d: %+v", len(cat.Models), cat.Models)
	}
	if cat.Models[0].ID != "claude-synth-flagship" || !cat.Models[0].IsDefault {
		t.Fatalf("unexpected primary discovered model: %+v", cat.Models[0])
	}
	if cat.Models[1].ID != "us.anthropic.synth-bedrock-v1" {
		t.Fatalf("expected bedrock value preserved verbatim, got %+v", cat.Models[1])
	}
	if cat.Models[2].ID != "user/custom-model" || !cat.Models[2].IsCustom {
		t.Fatalf("expected custom model merged, got %+v", cat.Models[2])
	}

	// Error fallback
	errAdapter := newFakeClaudeAdapter(t, "discover_error")
	fb, err := errAdapter.DiscoverModels(context.Background())
	if err != nil {
		t.Fatalf("DiscoverModels error fallback: %v", err)
	}
	if fb.Source != "fallback" || len(fb.Models) == 0 || fb.DefaultModel == "" {
		t.Fatalf("expected clean fallback catalog on error, got %+v", fb)
	}

	// Timeout fallback
	timeoutAdapter := newFakeClaudeAdapter(t, "discover_timeout")
	tCtx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	tfb, err := timeoutAdapter.DiscoverModels(tCtx)
	if err != nil {
		t.Fatalf("DiscoverModels timeout fallback: %v", err)
	}
	if tfb.Source != "fallback" || len(tfb.Models) == 0 {
		t.Fatalf("expected clean fallback catalog on timeout, got %+v", tfb)
	}
}

func TestBuildCLIArgsEffortUltrathinkAndApplyFlagSettings(t *testing.T) {
	argsValid := BuildCLIArgs(LaunchOptions{
		Effort:   "high",
		Settings: map[string]any{"fastMode": true, "ultracode": true},
	})
	if !slices.Contains(argsValid, "--effort") || !slices.Contains(argsValid, "high") {
		t.Fatalf("expected --effort high in args: %v", argsValid)
	}
	if !slices.Contains(argsValid, "--settings") {
		t.Fatalf("expected --settings in args: %v", argsValid)
	}

	argsUltra := BuildCLIArgs(LaunchOptions{Effort: "ultrathink"})
	if slices.Contains(argsUltra, "--effort") {
		t.Fatalf("BuildCLIArgs must never pass --effort ultrathink: %v", argsUltra)
	}
	if got := ApplyUltrathinkPrefix("/help"); got != "/help" {
		t.Fatalf("slash commands must not receive Ultrathink prefix: %q", got)
	}
	if got := ApplyUltrathinkPrefix("solve bug"); got != "Ultrathink:\nsolve bug" {
		t.Fatalf("unexpected Ultrathink prefix: %q", got)
	}

	adapter := newFakeClaudeAdapter(t, "options_and_flag_settings")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close(ctx)
	pt, _ := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy})

	// Turn 1: ultrathink + fastMode=true + thinking=true on launch.
	in1 := makeTurnInput(threadID, pt, "fix parser", policy, "synth-model")
	in1.ModelSelection.Options = map[string]any{"effort": "ultrathink", "fastMode": true, "thinking": true}
	if err := sess.StartTurn(ctx, in1); err != nil {
		t.Fatalf("StartTurn 1: %v", err)
	}
	var turn1Out string
	for ev := range sess.Events() {
		if ev.Type == provider.EventMessageUpdated && ev.Message != nil && !ev.Message.Streaming {
			turn1Out = ev.Message.Text
		}
		if ev.Type == provider.EventTurnTerminal {
			break
		}
	}
	if strings.Contains(turn1Out, "--effort") {
		t.Fatalf("ultrathink must not pass --effort CLI flag: %q", turn1Out)
	}
	if !strings.Contains(turn1Out, "--settings") || !strings.Contains(turn1Out, `"fastMode":true`) || !strings.Contains(turn1Out, `"alwaysThinkingEnabled":true`) {
		t.Fatalf("expected --settings with fastMode:true and alwaysThinkingEnabled:true: %q", turn1Out)
	}
	if !strings.Contains(turn1Out, "|prompt=Ultrathink:\nfix parser") {
		t.Fatalf("expected Ultrathink prefix on prompt: %q", turn1Out)
	}

	// Turn 2: switch effort -> high, fastMode -> false, ultracode -> true, thinking -> false mid-session via apply_flag_settings.
	in2 := makeTurnInput(threadID, pt, "follow up", policy, "synth-model")
	in2.RunOrdinal = 2
	in2.ProviderTurnOrdinal = 2
	in2.ModelSelection.Options = map[string]any{"effort": "high", "fastMode": false, "ultracode": true, "thinking": false}
	if err := sess.StartTurn(ctx, in2); err != nil {
		t.Fatalf("StartTurn 2: %v", err)
	}
	var turn2Out string
	for ev := range sess.Events() {
		if ev.Type == provider.EventMessageUpdated && ev.Message != nil && !ev.Message.Streaming {
			turn2Out = ev.Message.Text
		}
		if ev.Type == provider.EventTurnTerminal {
			break
		}
	}
	if !strings.Contains(turn2Out, `"effortLevel":"high"`) || !strings.Contains(turn2Out, `"fastMode":null`) || !strings.Contains(turn2Out, `"ultracode":true`) || !strings.Contains(turn2Out, `"alwaysThinkingEnabled":false`) {
		t.Fatalf("expected apply_flag_settings update including alwaysThinkingEnabled:false, got %q", turn2Out)
	}
	if !strings.Contains(turn2Out, "|prompt=follow up") {
		t.Fatalf("turn 2 prompt should not have Ultrathink prefix: %q", turn2Out)
	}

	// Turn 3: reset effort to default (empty options) must clear effortLevel via apply_flag_settings
	// and must not re-apply remembered Ultrathink prefix on subsequent turns.
	in3 := makeTurnInput(threadID, pt, "default effort turn", policy, "synth-model")
	in3.RunOrdinal = 3
	in3.ProviderTurnOrdinal = 3
	in3.ModelSelection.Options = nil
	if err := sess.StartTurn(ctx, in3); err != nil {
		t.Fatalf("StartTurn 3: %v", err)
	}
	var turn3Out string
	for ev := range sess.Events() {
		if ev.Type == provider.EventMessageUpdated && ev.Message != nil && !ev.Message.Streaming {
			turn3Out = ev.Message.Text
		}
		if ev.Type == provider.EventTurnTerminal {
			break
		}
	}
	if !strings.Contains(turn3Out, `"effortLevel":null`) {
		t.Fatalf("expected effortLevel:null when resetting effort to default, got %q", turn3Out)
	}
	if !strings.Contains(turn3Out, "|prompt=default effort turn") {
		t.Fatalf("turn 3 prompt should not have Ultrathink prefix: %q", turn3Out)
	}

	// Turn 4 -> Turn 5: ultrathink followed directly by empty effort must clear remembered ultrathink.
	in4 := makeTurnInput(threadID, pt, "deep thought", policy, "synth-model")
	in4.RunOrdinal = 4
	in4.ProviderTurnOrdinal = 4
	in4.ModelSelection.Options = map[string]any{"effort": "ultrathink"}
	if err := sess.StartTurn(ctx, in4); err != nil {
		t.Fatalf("StartTurn 4: %v", err)
	}
	var turn4Out string
	for ev := range sess.Events() {
		if ev.Type == provider.EventMessageUpdated && ev.Message != nil && !ev.Message.Streaming {
			turn4Out = ev.Message.Text
		}
		if ev.Type == provider.EventTurnTerminal {
			break
		}
	}
	if !strings.Contains(turn4Out, "|prompt=Ultrathink:\ndeep thought") {
		t.Fatalf("turn 4 prompt should include Ultrathink prefix: %q", turn4Out)
	}

	in5 := makeTurnInput(threadID, pt, "plain turn", policy, "synth-model")
	in5.RunOrdinal = 5
	in5.ProviderTurnOrdinal = 5
	in5.ModelSelection.Options = nil
	if err := sess.StartTurn(ctx, in5); err != nil {
		t.Fatalf("StartTurn 5: %v", err)
	}
	var turn5Out string
	for ev := range sess.Events() {
		if ev.Type == provider.EventMessageUpdated && ev.Message != nil && !ev.Message.Streaming {
			turn5Out = ev.Message.Text
		}
		if ev.Type == provider.EventTurnTerminal {
			break
		}
	}
	if strings.Contains(turn5Out, "Ultrathink:") || !strings.Contains(turn5Out, "|prompt=plain turn") {
		t.Fatalf("turn 5 after resetting ultrathink to default must not prefix Ultrathink: %q", turn5Out)
	}
}

func TestParseInitializeModelsLegacyClassification(t *testing.T) {
	payload, err := json.Marshal(map[string]any{
		"models": []map[string]any{
			{"value": "default", "resolvedModel": "claude-opus-5-5", "displayName": "Default"},
			{"value": "claude-opus-5-5", "displayName": "Opus 5.5"},
			{"value": "claude-sonnet-5-5", "displayName": "Sonnet 5.5"},
			{"value": "claude-fable-5-2", "displayName": "Fable 5.2"},
			{"value": "claude-haiku-5-5", "displayName": "Haiku 5.5"},
			{"value": "claude-opus-6-0", "displayName": "Opus 6.0"},
			{"value": "claude-fable-5-1", "displayName": "Fable 5.1"},
			{"value": "claude-fable-5", "displayName": "Fable 5"},
			{"value": "claude-opus-5", "displayName": "Opus 5"},
			{"value": "claude-sonnet-5", "displayName": "Sonnet 5"},
			{"value": "claude-opus-4-8", "displayName": "Opus 4.8"},
			{"value": "claude-opus-4-7", "displayName": "Opus 4.7"},
			{"value": "claude-opus-4-6", "displayName": "Opus 4.6"},
			{"value": "claude-sonnet-4-6", "displayName": "Sonnet 4.6"},
			{"value": "claude-haiku-4-5-20251001", "displayName": "Haiku 4.5"},
		},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	models, defSlug, err := parseInitializeModels(payload)
	if err != nil {
		t.Fatalf("parseInitializeModels: %v", err)
	}
	if defSlug != "claude-opus-5-5" {
		t.Fatalf("defaultSlug = %q, want claude-opus-5-5", defSlug)
	}

	wantLegacy := map[string]bool{
		"claude-opus-5-5":           false,
		"claude-sonnet-5-5":         false,
		"claude-fable-5-2":          false,
		"claude-haiku-5-5":          false,
		"claude-opus-6-0":           false,
		"claude-fable-5-1":          true,
		"claude-fable-5":            true,
		"claude-opus-5":             true,
		"claude-sonnet-5":           true,
		"claude-opus-4-8":           true,
		"claude-opus-4-7":           true,
		"claude-opus-4-6":           true,
		"claude-sonnet-4-6":         true,
		"claude-haiku-4-5-20251001": true,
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

	// Default model is never collapsed as legacy even if its slug matches a legacy pattern.
	legacyDefaultPayload, err := json.Marshal(map[string]any{
		"models": []map[string]any{
			{"value": "default", "resolvedModel": "claude-sonnet-5", "displayName": "Default"},
			{"value": "claude-sonnet-5", "displayName": "Sonnet 5"},
			{"value": "claude-opus-4-7", "displayName": "Opus 4.7"},
		},
	})
	if err != nil {
		t.Fatalf("marshal legacy default payload: %v", err)
	}
	legacyDefModels, _, err := parseInitializeModels(legacyDefaultPayload)
	if err != nil {
		t.Fatalf("parseInitializeModels legacy default: %v", err)
	}
	for _, m := range legacyDefModels {
		if m.ID == "claude-sonnet-5" && (!m.IsDefault || m.IsLegacy) {
			t.Fatalf("default model must remain non-legacy: %+v", m)
		}
		if m.ID == "claude-opus-4-7" && !m.IsLegacy {
			t.Fatalf("non-default older model must be marked legacy: %+v", m)
		}
	}
}

func TestModelAndOptionChangesReachARunningSession(t *testing.T) {
	adapter := newFakeClaudeAdapter(t, "option_changes")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close(ctx)
	pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}
	start := func(model string, options map[string]any) error {
		t.Helper()
		in := makeTurnInput(threadID, pt, "prompt", policy, model)
		in.ModelSelection.Options = options
		resumed := provider.ResumeThreadInput{
			ProviderThread: pt, ThreadID: threadID, ModelSelection: &in.ModelSelection, RuntimePolicy: &policy,
		}
		if _, err := sess.ResumeThread(ctx, resumed); err != nil {
			t.Fatalf("ResumeThread: %v", err)
		}
		return sess.StartTurn(ctx, in)
	}
	expect := func(model string, options map[string]any, prompts string, controls ...string) {
		t.Helper()
		if err := start(model, options); err != nil {
			t.Fatalf("StartTurn %s %v: %v", model, options, err)
		}
		reply, _ := finishTurn(t, sess, nil)
		if !strings.HasPrefix(reply, prompts+" ") {
			t.Fatalf("expected %s, got %q", prompts, reply)
		}
		if len(controls) == 0 && !strings.HasSuffix(reply, "controls=") {
			t.Fatalf("expected no changes, got %q", reply)
		}
		for _, control := range controls {
			if !strings.Contains(reply, control) {
				t.Fatalf("expected the session to receive %s, got %q", control, reply)
			}
		}
	}

	expect("model-a", nil, "prompts=1")
	expect("model-b", nil, "prompts=2", `"model":"model-b"`)
	if err := start("model-missing", nil); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("a rejected model change should fail the turn, got %v", err)
	}
	expect("model-b", nil, "prompts=3")
	expect("model-b", map[string]any{"effort": "high", "fastMode": true}, "prompts=4", `"effortLevel":"high"`, `"fastMode":true`)
	expect("model-b", nil, "prompts=5", `"effortLevel":null`, `"fastMode":null`)
	expect("model-b", map[string]any{"effort": "high"}, "prompts=6", `"effortLevel":"high"`)
	expect("model-b", map[string]any{"effort": "ultrathink"}, "prompts=7", `"effortLevel":null`)
	if err := start("model-b", map[string]any{"ultracode": true}); err == nil {
		t.Fatal("a rejected option change should fail the turn")
	}
	expect("model-b", nil, "prompts=8")
}

func TestAttachmentsAreSentAndOnlyThoseFilesMayBeReadUnasked(t *testing.T) {
	dir := t.TempDir()
	imagePath := filepath.Join(dir, "shot.png")
	if err := os.WriteFile(imagePath, []byte("png-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	attached := domain.ChatAttachment{ID: domain.NewAttachmentID(), Kind: domain.AttachmentKindFile, Name: "notes.txt", Path: filepath.Join(dir, "notes.txt")}
	steered := domain.ChatAttachment{ID: domain.NewAttachmentID(), Kind: domain.AttachmentKindFile, Name: "more.txt", Path: filepath.Join(dir, "more.txt")}
	image := domain.ChatAttachment{ID: domain.NewAttachmentID(), Kind: domain.AttachmentKindImage, Name: "shot.png", Path: imagePath, MimeType: "image/png"}
	secret := filepath.Join(dir, "secret.txt")
	reads := strings.Join([]string{attached.Path, steered.Path, secret}, string(os.PathListSeparator))

	adapter := newFakeClaudeAdapter(t, "attachments", "XOCODE_FAKE_READS="+reads)
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close(ctx)
	thread, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}

	unreadable := makeTurnInput(threadID, thread, "look", policy, "")
	unreadable.Message.Attachments = []domain.ChatAttachment{{ID: domain.NewAttachmentID(), Kind: domain.AttachmentKindImage, Name: "gone.png", Path: filepath.Join(dir, "gone.png"), MimeType: "image/png"}}
	var refused *provider.AdapterError
	if err := sess.StartTurn(ctx, unreadable); !errors.As(err, &refused) || !refused.RefusedBeforePrompt {
		t.Fatalf("an unreadable image should refuse the prompt, got %v", err)
	}

	input := makeTurnInput(threadID, thread, "look", policy, "")
	input.Message.Attachments = []domain.ChatAttachment{attached}
	if err := sess.StartTurn(ctx, input); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	if err := sess.SteerTurn(ctx, provider.SteerTurnInput{
		ThreadID:       threadID,
		RunID:          input.RunID,
		ProviderThread: thread,
		Message:        provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "and these", Attachments: []domain.ChatAttachment{image, steered}},
	}); err != nil {
		t.Fatalf("SteerTurn: %v", err)
	}

	var asked []string
	var report string
	timeout := time.After(5 * time.Second)
	for finished := false; !finished; {
		select {
		case ev, ok := <-sess.Events():
			if !ok {
				t.Fatal("events closed before the turn finished")
			}
			if ev.Type == provider.EventMessageUpdated && ev.Message != nil && !ev.Message.Streaming {
				report = ev.Message.Text
			}
			if ev.Type == provider.EventRuntimeRequestUpdate && ev.RuntimeRequest != nil && ev.RuntimeRequest.Status == domain.RuntimeRequestPending {
				asked = append(asked, ev.RuntimeRequest.Prompt+" "+ev.RuntimeRequest.Reason)
				decline := domain.ApprovalDecline
				if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{RequestID: ev.RuntimeRequest.ID, Decision: &decline}); err != nil {
					t.Fatalf("RespondToRuntimeRequest: %v", err)
				}
			}
			finished = ev.Type == provider.EventTurnTerminal
		case <-timeout:
			t.Fatal("timed out waiting for the turn to finish")
		}
	}

	var got struct {
		Started []map[string]any `json:"started"`
		Steered []map[string]any `json:"steered"`
		Reads   []string         `json:"reads"`
	}
	if err := json.Unmarshal([]byte(report), &got); err != nil {
		t.Fatalf("decode %q: %v", report, err)
	}
	if !slices.Equal(got.Reads, []string{"allow", "allow", "deny"}) || len(asked) != 1 {
		t.Fatalf("only the attached files should be readable without asking, got %v after asking %v", got.Reads, asked)
	}
	texts := func(blocks []map[string]any) (all string) {
		for _, block := range blocks {
			all += fmt.Sprint(block["text"]) + "\n"
		}
		return all
	}
	if !strings.Contains(texts(got.Started), provider.AttachmentNote(attached)) || !strings.Contains(texts(got.Steered), provider.AttachmentNote(steered)) {
		t.Fatalf("files should be named in the prompt, got %v then %v", got.Started, got.Steered)
	}
	var source map[string]any
	for _, block := range got.Steered {
		if block["type"] == "image" {
			source, _ = block["source"].(map[string]any)
		}
	}
	want := map[string]any{"type": "base64", "media_type": "image/png", "data": base64.StdEncoding.EncodeToString([]byte("png-bytes"))}
	if !maps.Equal(source, want) {
		t.Fatalf("a steered image should be sent inline, got %v", got.Steered)
	}
}

func TestAgentToolsReachClaudeWithoutExposingTheToken(t *testing.T) {
	ctx := context.Background()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	open := func(t *testing.T, mode string) (provider.SessionHandle, domain.ThreadID, *provider.ToolServer) {
		t.Helper()
		threadID := domain.NewThreadID()
		sess, err := newFakeClaudeAdapter(t, mode).OpenSession(ctx, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
		if err != nil {
			t.Fatalf("OpenSession: %v", err)
		}
		t.Cleanup(func() { _ = sess.Close(ctx) })
		return sess, threadID, &provider.ToolServer{URL: "http://127.0.0.1:4/mcp", Token: "tool-secret", ConfigDir: t.TempDir()}
	}
	source := domain.ProviderThread{
		ID:              domain.NewProviderThreadID(),
		Driver:          domain.DriverClaude,
		NativeThreadRef: &domain.ProviderRef{Driver: domain.DriverClaude, NativeID: "sess_source", Strength: domain.NativeRefStrong},
	}
	prepare := map[string]func(provider.SessionHandle, domain.ThreadID, *provider.ToolServer) (domain.ProviderThread, error){
		"new conversation": func(sess provider.SessionHandle, threadID domain.ThreadID, tools *provider.ToolServer) (domain.ProviderThread, error) {
			return sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy, Tools: tools})
		},
		"resumed conversation": func(sess provider.SessionHandle, threadID domain.ThreadID, tools *provider.ToolServer) (domain.ProviderThread, error) {
			return sess.ResumeThread(ctx, provider.ResumeThreadInput{ThreadID: threadID, ProviderThread: source, Tools: tools})
		},
		"forked conversation": func(sess provider.SessionHandle, threadID domain.ThreadID, tools *provider.ToolServer) (domain.ProviderThread, error) {
			return sess.ForkThread(ctx, provider.ForkThreadInput{SourceProviderThread: source, TargetThreadID: threadID, Tools: tools})
		},
	}
	for name, prepareThread := range prepare {
		t.Run(name, func(t *testing.T) {
			sess, threadID, tools := open(t, "echo_prompt")
			thread, err := prepareThread(sess, threadID, tools)
			if err != nil {
				t.Fatalf("prepare thread: %v", err)
			}
			if err := sess.StartTurn(ctx, makeTurnInput(threadID, thread, "delegate this", policy, "")); err != nil {
				t.Fatalf("StartTurn: %v", err)
			}
			sent, _ := finishTurn(t, sess, nil)
			_, launched, _ := strings.Cut(sent, " args=")
			args := strings.Fields(launched)
			flag := slices.Index(args, "--mcp-config")
			if flag < 0 || flag+1 >= len(args) || !strings.Contains(launched, "--allowedTools mcp__xocode__*") || strings.Contains(launched, tools.Token) {
				t.Fatalf("Claude should get the tools from a config file and may call them unasked, args: %s", launched)
			}
			path := args[flag+1]
			if matched, err := filepath.Match(filepath.Join(tools.ConfigDir, provider.ToolConfigPattern), path); err != nil || !matched {
				t.Fatalf("the config file should be one that startup cleanup removes, got %s", path)
			}
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != 0o600 {
				t.Fatalf("the config file holds a token and must be private: %v %v", info, err)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var written struct {
				Servers map[string]struct {
					Type    string            `json:"type"`
					URL     string            `json:"url"`
					Headers map[string]string `json:"headers"`
				} `json:"mcpServers"`
			}
			if err := json.Unmarshal(raw, &written); err != nil {
				t.Fatalf("decode %s: %v", raw, err)
			}
			server := written.Servers[provider.ToolServerName]
			if server.Type != "http" || server.URL != tools.URL || server.Headers["Authorization"] != tools.Authorization() {
				t.Fatalf("unexpected tool server config: %s", raw)
			}
			if err := sess.Close(ctx); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("closing the session should remove the token file: %v", err)
			}
		})
	}
	t.Run("process exit", func(t *testing.T) {
		sess, threadID, tools := open(t, "echo_args")
		thread, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy, Tools: tools})
		if err != nil {
			t.Fatalf("EnsureThread: %v", err)
		}
		if err := sess.StartTurn(ctx, makeTurnInput(threadID, thread, "delegate this", policy, "")); err != nil {
			t.Fatalf("StartTurn: %v", err)
		}
		finishTurn(t, sess, nil)
		deadline := time.Now().Add(5 * time.Second)
		for {
			left, err := os.ReadDir(tools.ConfigDir)
			if err != nil {
				t.Fatal(err)
			}
			if len(left) == 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("a Claude process that exited left its token file behind: %v", left)
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
}

func startBackgroundAgentTurn(t *testing.T, mode string, extraEnv ...string) (provider.SessionHandle, provider.StartTurnInput) {
	t.Helper()
	adapter := newFakeClaudeAdapter(t, mode, extraEnv...)
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: domain.InteractionModeDefault, Cwd: t.TempDir()}
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close(ctx) })
	thread, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}
	input := makeTurnInput(threadID, thread, "explore", policy, "")
	if err := sess.StartTurn(ctx, input); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	return sess, input
}

func nextEvent(t *testing.T, sess provider.SessionHandle) provider.ProviderEvent {
	t.Helper()
	select {
	case ev, ok := <-sess.Events():
		if !ok {
			t.Fatal("events closed early")
		}
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a provider event")
		return provider.ProviderEvent{}
	}
}

func TestBackgroundAgentsAreReportedAsSubagentsThatCanAskForApproval(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "asked")
	sess, input := startBackgroundAgentTurn(t, "background_agent", "XOCODE_FAKE_GATE="+gate)
	var started, finished domain.Subagent
	var asked []domain.RuntimeRequestID
	turnEnded, resolved := false, 0
	for finished.Result == "" || resolved < 2 {
		if turnEnded && len(asked) == 2 {
			for _, requestID := range asked {
				decision := domain.ApprovalAccept
				if err := sess.RespondToRuntimeRequest(context.Background(), provider.RespondToRequestInput{RequestID: requestID, Decision: &decision}); err != nil {
					t.Fatalf("answer the subagent after its parent turn ended: %v", err)
				}
			}
			asked = nil
		}
		ev := nextEvent(t, sess)
		switch {
		case ev.Type == provider.EventTurnTerminal:
			turnEnded = true
		case ev.Subagent != nil:
			if started.ID == "" {
				started = *ev.Subagent
			}
			if ev.Subagent.ID != started.ID {
				t.Fatalf("only the agent is a subagent, not its background shell: %+v", ev.Subagent)
			}
			if !ev.Subagent.IsRunning() {
				finished = *ev.Subagent
			}
		case ev.TurnItem != nil && ev.TurnItem.Type == domain.TurnItemCommandExecution:
			t.Fatalf("a subagent's tool calls must stay out of the parent transcript: %+v", ev.TurnItem)
		case ev.RuntimeRequest != nil && ev.RuntimeRequest.Status == domain.RuntimeRequestPending:
			if ev.RuntimeRequest.SubagentID == nil || *ev.RuntimeRequest.SubagentID != started.ID ||
				!strings.Contains(ev.RuntimeRequest.Prompt, "Explore") {
				t.Fatalf("the approval should name the subagent asking: %+v", ev.RuntimeRequest)
			}
			asked = append(asked, ev.RuntimeRequest.ID)
			if err := os.WriteFile(gate, nil, 0o600); err != nil {
				t.Fatalf("let the parent turn finish: %v", err)
			}
		case ev.RuntimeRequest != nil:
			if ev.RuntimeRequest.Status != domain.RuntimeRequestResolved {
				t.Fatalf("the subagent's approval should be resolved, got %s", ev.RuntimeRequest.Status)
			}
			resolved++
		}
	}
	if started.Title != "Explore" || started.Prompt != "look around" || started.ParentNodeID != input.RootNodeID ||
		started.RunID == nil || *started.RunID != input.RunID || started.Status != domain.SubagentStatusRunning {
		t.Fatalf("unexpected subagent: %+v", started)
	}
	if finished.Status != domain.SubagentStatusCompleted || finished.Result != "agent report: allow allow" {
		t.Fatalf("the subagent should finish with its report after being allowed: %+v", finished)
	}
}

func TestInterruptingAnIdleSessionStopsItsBackgroundAgents(t *testing.T) {
	sess, _ := startBackgroundAgentTurn(t, "background_interrupt")
	for nextEvent(t, sess).Type != provider.EventTurnTerminal {
	}
	if err := sess.InterruptTurn(context.Background(), provider.InterruptTurnInput{}); err != nil {
		t.Fatalf("InterruptTurn: %v", err)
	}
	for reports := 0; reports < 2; {
		ev := nextEvent(t, sess)
		if ev.Subagent == nil || ev.Subagent.IsRunning() {
			continue
		}
		if ev.Subagent.Status != domain.SubagentStatusCancelled || ev.Subagent.Result != "" {
			t.Fatalf("the interrupted agent should be cancelled without a report: %+v", ev.Subagent)
		}
		reports++
	}
}

type claudeTurn struct {
	status   domain.RunStatus
	text     string
	notices  []string
	asked    []domain.RuntimeRequestID
	subagent []domain.SubagentStatus
}

func followTurn(t *testing.T, sess provider.SessionHandle, runID domain.RunID, answer bool) claudeTurn {
	t.Helper()
	turn := claudeTurn{}
	texts := map[domain.TurnItemID]string{}
	var order []domain.TurnItemID
	for turn.status == "" {
		ev := nextEvent(t, sess)
		if ev.Type == provider.EventContinuationRequested {
			t.Fatalf("a continuation was requested while run %s was still being followed", runID)
		}
		if ev.Subagent != nil {
			turn.subagent = append(turn.subagent, ev.Subagent.Status)
		}
		if item := ev.TurnItem; item != nil && item.Type == domain.TurnItemAssistantMessage {
			if *ev.RunID != runID {
				t.Fatalf("output %q belongs to run %s, want %s", item.Text, *ev.RunID, runID)
			}
			if _, seen := texts[item.ID]; !seen {
				order = append(order, item.ID)
			}
			texts[item.ID] = item.Text
		}
		if item := ev.TurnItem; item != nil && item.Type == domain.TurnItemSystemNotice {
			turn.notices = append(turn.notices, item.Text)
		}
		if request := ev.RuntimeRequest; request != nil && request.Status == domain.RuntimeRequestPending {
			turn.asked = append(turn.asked, request.ID)
			if answer {
				decision := domain.ApprovalAccept
				if err := sess.RespondToRuntimeRequest(context.Background(), provider.RespondToRequestInput{RequestID: request.ID, Decision: &decision}); err != nil {
					t.Fatalf("answer %s: %v", request.ID, err)
				}
			}
		}
		if ev.Type == provider.EventTurnTerminal {
			if *ev.RunID != runID {
				t.Fatalf("run %s ended while following %s", *ev.RunID, runID)
			}
			turn.status = ev.TerminalStatus
		}
	}
	for _, id := range order {
		turn.text += "[" + texts[id] + "]"
	}
	return turn
}

func awaitContinuationRequest(t *testing.T, sess provider.SessionHandle) {
	t.Helper()
	for {
		ev := nextEvent(t, sess)
		if ev.Type == provider.EventContinuationRequested {
			return
		}
		if ev.Subagent != nil && !ev.Subagent.IsRunning() {
			t.Fatalf("a finished background agent must stay running until its wake-up is announced: %+v", ev.Subagent)
		}
		if ev.TurnItem != nil && ev.TurnItem.Type == domain.TurnItemAssistantMessage {
			t.Fatalf("wake-up output was delivered without a turn: %q", ev.TurnItem.Text)
		}
	}
}

func nextRun(input provider.StartTurnInput, text string, continuation bool) provider.StartTurnInput {
	next := input
	next.RunID = domain.NewRunID()
	next.AttemptID = domain.NewRunAttemptID()
	next.Message.MessageID = domain.NewMessageID()
	next.Message.Text = text
	next.Continuation = continuation
	return next
}

func TestEachBackgroundWakeUpIsReplayedIntoItsOwnTurn(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "written")
	sess, input := startBackgroundAgentTurn(t, "wake", "XOCODE_FAKE_GATE="+gate)
	prompted := followTurn(t, sess, input.RunID, false)
	if prompted.status != domain.RunStatusCompleted || prompted.text != "" || len(prompted.notices) != 1 {
		t.Fatalf("the prompted turn should end alone with one notice about its background command: %+v", prompted)
	}
	awaitContinuationRequest(t, sess)
	for range 1000 {
		if _, err := os.Stat(gate); err == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)

	first := nextRun(input, "", true)
	if err := sess.StartTurn(context.Background(), first); err != nil {
		t.Fatalf("start the first continuation: %v", err)
	}
	var woke claudeTurn
	var requestedAgain bool
	for woke.status == "" || !requestedAgain {
		ev := nextEvent(t, sess)
		switch {
		case ev.Type == provider.EventContinuationRequested:
			requestedAgain = true
		case ev.Type == provider.EventTurnTerminal && *ev.RunID == first.RunID:
			woke.status = ev.TerminalStatus
		case ev.TurnItem != nil && ev.TurnItem.Type == domain.TurnItemAssistantMessage:
			if *ev.RunID != first.RunID || ev.TurnItem.Text != "first wake" {
				t.Fatalf("the first continuation holds only its own wake-up, got %q for %s", ev.TurnItem.Text, *ev.RunID)
			}
		case ev.RuntimeRequest != nil:
			t.Fatalf("the second wake-up must wait for its own turn: %+v", ev.RuntimeRequest)
		}
	}

	second := nextRun(input, "", true)
	if err := sess.StartTurn(context.Background(), second); err != nil {
		t.Fatalf("start the second continuation: %v", err)
	}
	last := followTurn(t, sess, second.RunID, true)
	if last.status != domain.RunStatusCompleted || len(last.asked) != 1 ||
		last.text != "[second wake][answered: allow]" || len(last.notices) != 0 {
		t.Fatalf("the second continuation should ask for approval and finish: %+v", last)
	}
}

func TestAUserPromptTakesOverAWakeUpWithoutEndingOnItsResult(t *testing.T) {
	for _, mode := range []string{"wake_absorbed", "wake_absorbed_unreported"} {
		t.Run(mode, func(t *testing.T) {
			sess, input := startBackgroundAgentTurn(t, mode)
			followTurn(t, sess, input.RunID, false)
			awaitContinuationRequest(t, sess)

			prompted := nextRun(input, "and now?", false)
			if err := sess.StartTurn(context.Background(), prompted); err != nil {
				t.Fatalf("StartTurn: %v", err)
			}
			turn := followTurn(t, sess, prompted.RunID, false)
			if turn.status != domain.RunStatusCompleted || turn.text != "[first wake][user answer]" {
				t.Fatalf("the user turn should absorb the wake-up and end with its own answer: %+v", turn)
			}

			late := nextRun(input, "", true)
			if err := sess.StartTurn(context.Background(), late); err != nil {
				t.Fatalf("start the superseded continuation: %v", err)
			}
			if empty := followTurn(t, sess, late.RunID, false); empty.status != domain.RunStatusCompleted || empty.text != "" {
				t.Fatalf("a continuation with nothing left should just complete: %+v", empty)
			}
		})
	}
}

func TestASteerAnsweredAfterThePromptStaysInTheTurn(t *testing.T) {
	sess, input := startBackgroundAgentTurn(t, "late_steer")
	steer := provider.SteerTurnInput{ThreadID: input.ThreadID, RunID: input.RunID, Message: provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "also this"}}
	if err := sess.SteerTurn(context.Background(), steer); err != nil {
		t.Fatalf("SteerTurn: %v", err)
	}
	turn := followTurn(t, sess, input.RunID, false)
	if turn.status != domain.RunStatusCompleted || turn.text != "[first answer][steered answer]" {
		t.Fatalf("the steered answer was lost: %+v", turn)
	}
}

func TestClosingASessionLetsClaudeStopItsBackgroundCommands(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows has no polite termination signal")
	}
	stopped := filepath.Join(t.TempDir(), "stopped")
	sess, input := startBackgroundAgentTurn(t, "lingering", "XOCODE_FAKE_GATE="+stopped)
	followTurn(t, sess, input.RunID, false)

	if err := sess.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(stopped); err != nil {
		t.Fatalf("Claude was killed before it could stop its commands: %v", err)
	}
}

func TestClaudeIsToldToStopWhenXocodeIsKilled(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only linux can signal a child when its parent dies")
	}
	if dir := os.Getenv("XOCODE_FAKE_PARENT_DIR"); dir != "" {
		sess, input := startBackgroundAgentTurn(t, "lingering", "XOCODE_FAKE_GATE="+filepath.Join(dir, "stopped"))
		followTurn(t, sess, input.RunID, false)
		if err := os.WriteFile(filepath.Join(dir, "running"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(30 * time.Second)
		return
	}

	dir := t.TempDir()
	awaitFile := func(name string) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("Claude was never reported as %s", name)
			}
		}
	}
	xocode := exec.Command(os.Args[0], "-test.run=^TestClaudeIsToldToStopWhenXocodeIsKilled$")
	xocode.Env = append(os.Environ(), "XOCODE_FAKE_PARENT_DIR="+dir, "TMPDIR="+dir)
	if err := xocode.Start(); err != nil {
		t.Fatalf("start the parent process: %v", err)
	}
	t.Cleanup(func() {
		_ = xocode.Process.Kill()
		_ = xocode.Wait()
	})
	awaitFile("running")
	if err := xocode.Process.Kill(); err != nil {
		t.Fatalf("kill the parent process: %v", err)
	}
	awaitFile("stopped")
}

func TestInterruptingClaudeEndsTheTurnAsInterrupted(t *testing.T) {
	for _, mode := range []string{"interrupt_queued", "interrupt_streaming"} {
		t.Run(mode, func(t *testing.T) {
			sess, input := startBackgroundAgentTurn(t, mode)
			for nextEvent(t, sess).Type != provider.EventTurnStarted {
			}
			interrupted := make(chan error, 1)
			go func() {
				interrupted <- sess.InterruptTurn(context.Background(), provider.InterruptTurnInput{ProviderThread: input.ProviderThread})
			}()
			if turn := followTurn(t, sess, input.RunID, false); turn.status != domain.RunStatusInterrupted || turn.text != "" {
				t.Fatalf("an interrupted prompt must not still be answered: %+v", turn)
			}
			if err := <-interrupted; err != nil {
				t.Fatalf("InterruptTurn: %v", err)
			}
		})
	}
}

func claudeEnvMap(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok {
			out[k] = v
		}
	}
	return out
}

func TestClaudeEnvScrubbingEntrypointAndConfigDir(t *testing.T) {
	home := "/home/tester"
	host := []string{
		"PATH=/usr/bin",
		"HOME=" + home,
		"CLAUDE_CODE_ENTRYPOINT=cli",
		"CLAUDECODE=1",
		"CLAUDE_CODE_SESSION_ID=s1",
		"CLAUDE_CODE_HOST_SESSION_ID=hs1",
		"CLAUDE_CODE_CHILD_SESSION=1",
		"CLAUDE_CODE_SESSION_ATTENDED=1",
		"CLAUDE_CODE_MESSAGING_SOCKET=/tmp/sock",
		"CLAUDE_CODE_MESSAGING_TOKEN=tok",
		"CLAUDE_CODE_EXECPATH=/bin/claude",
		"CLAUDE_CODE_DESKTOP_APP_VERSION=1.0",
		"CLAUDE_EFFORT=max",
		"CLAUDE_PID=1234",
		"CLAUDE_AGENT_SDK_VERSION=0.2",
		"ELECTRON_RUN_AS_NODE=1",
	}

	got := claudeEnvMap(BuildClaudeEnv(host, nil, "~/.claude-alt", home))
	for _, scrubbed := range claudeHostSessionVars {
		if _, present := got[scrubbed]; present {
			t.Fatalf("host session var %q must be scrubbed", scrubbed)
		}
	}
	if got[ClaudeEntrypointEnvVar] != ClaudeEntrypointValue {
		t.Fatalf("%s = %q, want %q", ClaudeEntrypointEnvVar, got[ClaudeEntrypointEnvVar], ClaudeEntrypointValue)
	}
	if got["HOME"] != home {
		t.Fatalf("HOME must never be overwritten, got %q want %q", got["HOME"], home)
	}
	if got["CLAUDE_CONFIG_DIR"] != filepath.Join(home, ".claude-alt") {
		t.Fatalf("CLAUDE_CONFIG_DIR = %q, want %q", got["CLAUDE_CONFIG_DIR"], filepath.Join(home, ".claude-alt"))
	}

	overridden := claudeEnvMap(BuildClaudeEnv(host, []string{ClaudeEntrypointEnvVar + "=custom-entry"}, "", home))
	if overridden[ClaudeEntrypointEnvVar] != "custom-entry" {
		t.Fatalf("explicit user CLAUDE_CODE_ENTRYPOINT override must win, got %q", overridden[ClaudeEntrypointEnvVar])
	}

	// End-to-end spawn check verifying scrubbed env and CLAUDE_CONFIG_DIR on the child process.
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("ELECTRON_RUN_AS_NODE", "1")
	adapter := newFakeClaudeAdapter(t, "inspect_env")
	adapter.cfg.HomePath = filepath.Join(t.TempDir(), "custom-claude-home")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close(ctx)
	pt, _ := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy})
	if err := sess.StartTurn(ctx, makeTurnInput(threadID, pt, "env check", policy, "")); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	raw, _ := finishTurn(t, sess, nil)
	var report struct {
		Entrypoint      string   `json:"entrypoint"`
		ConfigDir       string   `json:"configDir"`
		Home            string   `json:"home"`
		ScrubbedPresent []string `json:"scrubbedPresent"`
	}
	if err := json.Unmarshal([]byte(raw), &report); err != nil {
		t.Fatalf("unmarshal env report %q: %v", raw, err)
	}
	if report.Entrypoint != ClaudeEntrypointValue {
		t.Fatalf("child entrypoint = %q, want %q", report.Entrypoint, ClaudeEntrypointValue)
	}
	if report.ConfigDir != adapter.cfg.HomePath {
		t.Fatalf("child CLAUDE_CONFIG_DIR = %q, want %q", report.ConfigDir, adapter.cfg.HomePath)
	}
	if report.Home == adapter.cfg.HomePath {
		t.Fatalf("HOME was overwritten to custom HomePath %q", report.Home)
	}
	if len(report.ScrubbedPresent) != 0 {
		t.Fatalf("expected all 13 host vars scrubbed from child, found %v", report.ScrubbedPresent)
	}
}

func TestClaudeSteerFrameUsesPriorityNext(t *testing.T) {
	body := OutgoingMessageBody{Role: "user", Text: "change direction"}
	steerFrame := NewSteerUserPromptFrame("sess_1", "cmd_1", body)
	rawSteer, err := json.Marshal(steerFrame)
	if err != nil {
		t.Fatalf("marshal steer frame: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(rawSteer, &decoded); err != nil {
		t.Fatalf("unmarshal steer frame: %v", err)
	}
	if decoded["priority"] != "next" {
		t.Fatalf("steer priority = %v, want \"next\" (never \"now\")", decoded["priority"])
	}

	startFrame := NewUserPromptFrame("sess_1", "cmd_2", body)
	rawStart, _ := json.Marshal(startFrame)
	var decodedStart map[string]any
	_ = json.Unmarshal(rawStart, &decodedStart)
	if _, hasPriority := decodedStart["priority"]; hasPriority {
		t.Fatalf("regular StartTurn frame should omit priority, got %v", decodedStart["priority"])
	}
}

func TestClaudeRollbackResumeSessionAtAndForkUpToMessageId(t *testing.T) {
	adapter := newFakeClaudeAdapter(t, "rollback_turns")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close(ctx)

	pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}

	runAndCaptureTurn := func(input provider.StartTurnInput) (string, domain.ProviderThread, domain.ProviderTurn) {
		if err := sess.StartTurn(ctx, input); err != nil {
			t.Fatalf("StartTurn: %v", err)
		}
		var text string
		var gotPT domain.ProviderThread
		var gotTurn domain.ProviderTurn
		timeout := time.After(5 * time.Second)
		for {
			select {
			case ev, ok := <-sess.Events():
				if !ok {
					t.Fatal("events closed unexpectedly")
				}
				if ev.Type == provider.EventThreadUpdated && ev.ProviderThread != nil {
					gotPT = *ev.ProviderThread
				}
				if ev.Type == provider.EventMessageUpdated && ev.Message != nil && !ev.Message.Streaming {
					text = ev.Message.Text
				}
				if ev.Type == provider.EventTurnTerminal {
					if ev.ProviderTurn != nil {
						gotTurn = *ev.ProviderTurn
					}
					return text, gotPT, gotTurn
				}
			case <-timeout:
				t.Fatal("timed out waiting for turn terminal")
			}
		}
	}

	_, updatedPT, turn1 := runAndCaptureTurn(makeTurnInput(threadID, pt, "turn 1", policy, ""))
	if updatedPT.NativeThreadRef != nil {
		pt = updatedPT
	}
	if turn1.NativeTurnRef == nil || turn1.NativeTurnRef.NativeID != "asst_uuid_1" || turn1.NativeTurnRef.Strength != domain.NativeRefWeak {
		t.Fatalf("expected weak assistant UUID cursor on turn 1, got %+v", turn1.NativeTurnRef)
	}

	in2 := makeTurnInput(threadID, pt, "turn 2", policy, "")
	in2.RunOrdinal = 2
	in2.ProviderTurnOrdinal = 2
	_, _, turn2 := runAndCaptureTurn(in2)
	if turn2.NativeTurnRef == nil || turn2.NativeTurnRef.NativeID != "asst_uuid_2" {
		t.Fatalf("expected asst_uuid_2 on turn 2, got %+v", turn2.NativeTurnRef)
	}

	// Roll back to turn 1 -> must store asst_uuid_1 in NativeConversationHeadRef and relaunch with --resume-session-at.
	snap, err := sess.RollbackThread(ctx, provider.RollbackThreadInput{
		ProviderThread:      pt,
		ProviderThreadTurns: []domain.ProviderTurn{turn1, turn2},
		Target: provider.RollbackTarget{
			Type:          "provider_turn",
			AppRunOrdinal: 1,
			ProviderTurn:  &turn1,
		},
	})
	if err != nil {
		t.Fatalf("RollbackThread: %v", err)
	}
	if snap.ProviderThread.NativeConversationHeadRef == nil ||
		snap.ProviderThread.NativeConversationHeadRef.NativeID != "asst_uuid_1" ||
		snap.ProviderThread.NativeConversationHeadRef.Strength != domain.NativeRefWeak {
		t.Fatalf("unexpected rollback headRef: %+v", snap.ProviderThread.NativeConversationHeadRef)
	}

	in3 := makeTurnInput(threadID, snap.ProviderThread, "turn 3 after rollback", policy, "")
	in3.RunOrdinal = 3
	in3.ProviderTurnOrdinal = 3
	launchedArgs, _, _ := runAndCaptureTurn(in3)
	if !strings.Contains(launchedArgs, "--resume sess_rb_1") || !strings.Contains(launchedArgs, "--resume-session-at asst_uuid_1") {
		t.Fatalf("expected --resume sess_rb_1 --resume-session-at asst_uuid_1 after rollback, got %q", launchedArgs)
	}

	// Fork from turn 1 -> must carry upToMessageId as --resume-session-at + --fork-session.
	forked, err := sess.ForkThread(ctx, provider.ForkThreadInput{
		SourceProviderThread: pt,
		SourceProviderTurns:  []domain.ProviderTurn{turn1, turn2},
		ProviderTurnID:       &turn1.ID,
		TargetThreadID:       domain.NewThreadID(),
	})
	if err != nil {
		t.Fatalf("ForkThread from turn: %v", err)
	}
	if forked.NativeConversationHeadRef == nil || forked.NativeConversationHeadRef.NativeID != "asst_uuid_1" {
		t.Fatalf("expected forked headRef asst_uuid_1, got %+v", forked.NativeConversationHeadRef)
	}
	forkArgs := BuildCLIArgs(LaunchOptions{
		ResumeSessionID: forked.NativeThreadRef.NativeID,
		ResumeSessionAt: forked.NativeConversationHeadRef.NativeID,
		ForkSession:     awaitsFork(forked, forked.NativeThreadRef.NativeID),
	})
	joinedFork := strings.Join(forkArgs, " ")
	if !strings.Contains(joinedFork, "--resume sess_rb_1 --resume-session-at asst_uuid_1 --fork-session") {
		t.Fatalf("unexpected fork CLI args: %q", joinedFork)
	}

	// Roll back to thread_start (without fork head) -> fresh session (no native thread ref).
	resetSnap, err := sess.RollbackThread(ctx, provider.RollbackThreadInput{
		ProviderThread: pt,
		Target:         provider.RollbackTarget{Type: "thread_start"},
	})
	if err != nil {
		t.Fatalf("RollbackThread thread_start: %v", err)
	}
	if resetSnap.ProviderThread.NativeThreadRef != nil || resetSnap.ProviderThread.NativeConversationHeadRef != nil {
		t.Fatalf("expected fresh thread refs on thread_start rollback, got %+v", resetSnap.ProviderThread)
	}
}

func TestClaudeVersionCompatibilityThresholds(t *testing.T) {
	if got := ClaudeVersionCompatibility("2.1.280"); got != VersionSupported {
		t.Fatalf("2.1.280 = %q, want supported", got)
	}
	if got := ClaudeVersionCompatibility("2.1.279"); got != VersionGraceful {
		t.Fatalf("2.1.279 = %q, want graceful", got)
	}
	if got := ClaudeVersionCompatibility("2.1.111"); got != VersionGraceful {
		t.Fatalf("2.1.111 = %q, want graceful", got)
	}
	if got := ClaudeVersionCompatibility("2.1.110"); got != VersionUnsupported {
		t.Fatalf("2.1.110 = %q, want unsupported", got)
	}

	oldAdapter := newFakeClaudeAdapter(t, "", "XOCODE_CLAUDE_FAKE_VERSION=2.1.110")
	probe := oldAdapter.Probe(context.Background())
	if !probe.Installed || probe.Available || probe.Error == "" {
		t.Fatalf("expected <2.1.111 to probe installed=true available=false, got %+v", probe)
	}
}

func TestClaudeDiscoveryArgsManagedMcpAndIsolatedEnv(t *testing.T) {
	withStrict := buildDiscoveryCLIArgs(nil, false)
	if !slices.Contains(withStrict, "--strict-mcp-config") {
		t.Fatalf("expected --strict-mcp-config when managed-mcp.json absent: %v", withStrict)
	}
	withoutStrict := buildDiscoveryCLIArgs(nil, true)
	if slices.Contains(withoutStrict, "--strict-mcp-config") {
		t.Fatalf("must omit --strict-mcp-config when managed-mcp.json present: %v", withoutStrict)
	}

	discEnv := claudeEnvMap(isolatedDiscoveryEnv([]string{
		"PATH=/usr/bin",
		"CLAUDECODE=1",
		"FORCE_CODE_TERMINAL=1",
	}))
	if _, has := discEnv["CLAUDECODE"]; has {
		t.Fatal("discovery env must scrub CLAUDECODE")
	}
	if _, has := discEnv["FORCE_CODE_TERMINAL"]; has {
		t.Fatal("discovery env must unset FORCE_CODE_TERMINAL")
	}
	if discEnv[ClaudeEntrypointEnvVar] != ClaudeEntrypointValue {
		t.Fatalf("discovery env entrypoint = %q, want %q", discEnv[ClaudeEntrypointEnvVar], ClaudeEntrypointValue)
	}
	if discEnv["ENABLE_CLAUDEAI_MCP_SERVERS"] != "false" || discEnv["CLAUDE_CODE_AUTO_CONNECT_IDE"] != "0" {
		t.Fatalf("unexpected discovery isolation flags: %+v", discEnv)
	}
}

func TestClaudeDangerousRemovalSafetyAndElicitationSessionGrant(t *testing.T) {
	adapter := newFakeClaudeAdapter(t, "safety_and_elicitation")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, Cwd: t.TempDir()}
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close(ctx)
	pt, _ := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy})
	if err := sess.StartTurn(ctx, makeTurnInput(threadID, pt, "check safety", policy, "")); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	decision := domain.ApprovalAcceptForSession
	askedCount := 0
	var raw string
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-sess.Events():
			if !ok {
				t.Fatal("events closed unexpectedly")
			}
			if ev.Type == provider.EventRuntimeRequestUpdate && ev.RuntimeRequest != nil && ev.RuntimeRequest.Status == domain.RuntimeRequestPending {
				askedCount++
				if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{
					RequestID: ev.RuntimeRequest.ID,
					Decision:  &decision,
				}); err != nil {
					t.Fatalf("RespondToRuntimeRequest: %v", err)
				}
			}
			if ev.Type == provider.EventMessageUpdated && ev.Message != nil && !ev.Message.Streaming {
				raw = ev.Message.Text
			}
			if ev.Type == provider.EventTurnTerminal {
				goto done
			}
		case <-timeout:
			t.Fatal("timed out waiting for safety_and_elicitation turn")
		}
	}
done:
	if askedCount != 1 {
		t.Fatalf("expected user asked once (confirm2 cached for session, rm auto-denied, url auto-cancelled), got %d", askedCount)
	}
	var report struct {
		RM       PermissionResult  `json:"rm"`
		URL      ElicitationResult `json:"url"`
		Confirm1 ElicitationResult `json:"confirm1"`
		Confirm2 ElicitationResult `json:"confirm2"`
	}
	if err := json.Unmarshal([]byte(raw), &report); err != nil {
		t.Fatalf("unmarshal safety/elicitation report %q: %v", raw, err)
	}
	if report.RM.Behavior != "deny" || !strings.Contains(report.RM.Message, "removal safety check denied") {
		t.Fatalf("expected dangerous rm auto-denied with safety warning, got %+v", report.RM)
	}
	if report.URL.Action != "cancel" {
		t.Fatalf("expected URL elicitation cancelled, got %+v", report.URL)
	}
	if report.Confirm1.Action != "accept" || report.Confirm2.Action != "accept" {
		t.Fatalf("expected confirm1 and cached confirm2 accepted, got %+v %+v", report.Confirm1, report.Confirm2)
	}
}

func TestClaudeSetMcpServersOverStdin(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := StartClient(ctx, LaunchOptions{
		Binary:    exe,
		ExtraArgs: []string{"-test.run=TestHelperProcess", "--"},
		Env:       append(os.Environ(), "GO_WANT_CLAUDE_HELPER=1", "XOCODE_CLAUDE_FAKE_MODE=mcp_set_servers"),
	}, ClientHooks{})
	if err != nil {
		t.Fatalf("StartClient: %v", err)
	}
	defer client.Close()

	resp, err := client.SetMcpServers(ctx, map[string]any{
		provider.ToolServerName: map[string]any{
			"type":    "http",
			"url":     "http://127.0.0.1:9999/mcp",
			"headers": map[string]string{"Authorization": "Bearer secret-stdin-token"},
		},
	})
	if err != nil {
		t.Fatalf("SetMcpServers: %v", err)
	}
	if !strings.Contains(string(resp.Response), "secret-stdin-token") {
		t.Fatalf("expected mcp_set_servers payload echoed via stdin, got %s", resp.Response)
	}
}
