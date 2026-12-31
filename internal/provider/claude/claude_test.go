package claude

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"github.com/tyk-swe/xocode/internal/provider/providertest"
)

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

	if slices.Contains(args, "--version") {
		if os.Getenv("XOCODE_CLAUDE_PROBE_FAIL") == "1" {
			fmt.Fprintln(os.Stderr, "broken claude binary")
			os.Exit(1)
		}
		if v := os.Getenv("XOCODE_CLAUDE_FAKE_VERSION"); v != "" {
			fmt.Println(v)
			return
		}
		fmt.Println("2.1.305 (Claude Code)")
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
		stream := func(event map[string]any) {
			writeLine(map[string]any{"type": "stream_event", "session_id": "sess_claude_001", "event": event})
		}
		blockDelta := func(index int, delta map[string]any) {
			stream(map[string]any{"type": "content_block_delta", "index": index, "delta": delta})
		}
		stream(map[string]any{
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
		})
		stream(map[string]any{
			"type":          "content_block_start",
			"index":         0,
			"content_block": map[string]any{"type": "thinking", "thinking": ""},
		})
		blockDelta(0, map[string]any{"type": "thinking_delta", "thinking": "Let me inspect "})
		blockDelta(0, map[string]any{"type": "thinking_delta", "thinking": "the repo."})
		stream(map[string]any{"type": "content_block_stop", "index": 0})
		stream(map[string]any{
			"type":  "content_block_start",
			"index": 1,
			"content_block": map[string]any{
				"type": "tool_use",
				"id":   "toolu_bash_1",
				"name": "Bash",
			},
		})
		blockDelta(1, map[string]any{"type": "input_json_delta", "partial_json": `{"command":"echo hi"}`})
		stream(map[string]any{"type": "content_block_stop", "index": 1})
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
		stream(map[string]any{
			"type":          "content_block_start",
			"index":         2,
			"content_block": map[string]any{"type": "text", "text": ""},
		})
		blockDelta(2, map[string]any{"type": "text_delta", "text": "Hello "})
		blockDelta(2, map[string]any{"type": "text_delta", "text": "world!"})
		stream(map[string]any{"type": "content_block_stop", "index": 2})
		stream(map[string]any{
			"type":  "message_delta",
			"usage": map[string]any{"output_tokens": 25},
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

	case "prompt_cache":
		for {
			frame := readFrame()
			if frame == nil {
				return
			}
			if frame["type"] != "user" {
				continue
			}
			writeLine(map[string]any{"type": "system", "subtype": "init", "session_id": "sess_cache"})
			if message, _ := frame["message"].(map[string]any); message["content"] == "/compact" {
				writeLine(map[string]any{"type": "system", "subtype": "status", "status": "compacting", "session_id": "sess_cache"})
				writeLine(map[string]any{"type": "system", "subtype": "compact_boundary", "session_id": "sess_cache", "compact_metadata": map[string]any{"trigger": "manual", "pre_tokens": 150000}})
				writeLine(map[string]any{"type": "result", "subtype": "success", "session_id": "sess_cache", "total_cost_usd": 0.01, "usage": map[string]any{"input_tokens": 0, "output_tokens": 0}})
				continue
			}
			for i, creation := range []map[string]any{
				{"ephemeral_1h_input_tokens": 500},
				{"ephemeral_1h_input_tokens": 100, "ephemeral_5m_input_tokens": 400},
			} {
				writeLine(map[string]any{"type": "stream_event", "session_id": "sess_cache", "event": map[string]any{
					"type": "message_start",
					"message": map[string]any{"id": fmt.Sprintf("msg_cache_%d", i), "usage": map[string]any{
						"input_tokens": 10, "cache_read_input_tokens": 1000, "cache_creation_input_tokens": 500,
						"cache_creation": creation,
					}},
				}})
				writeLine(map[string]any{"type": "stream_event", "session_id": "sess_cache", "event": map[string]any{
					"type": "message_delta", "usage": map[string]any{"output_tokens": 5},
				}})
			}
			writeLine(map[string]any{"type": "result", "subtype": "success", "session_id": "sess_cache", "result": "done", "total_cost_usd": 0.02})
		}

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

	case "question_attachments":
		if readFrame() == nil {
			return
		}
		writeLine(map[string]any{"type": "system", "subtype": "init", "session_id": "sess_claude_qatt"})
		writeLine(map[string]any{
			"type":       "control_request",
			"request_id": "cli_req_qatt",
			"request": map[string]any{
				"subtype":     "can_use_tool",
				"tool_name":   "AskUserQuestion",
				"tool_use_id": "toolu_qatt",
				"input": map[string]any{
					"questions": []map[string]any{
						{"header": "Notes", "question": "Notes?"},
						{"header": "Image", "question": "Screenshot?"},
					},
				},
			},
		})
		respQ := readFrame()
		respQBody, _ := respQ["response"].(map[string]any)
		respQInner, _ := respQBody["response"].(map[string]any)
		updatedInput, _ := respQInner["updatedInput"].(map[string]any)
		answers, _ := updatedInput["answers"].(map[string]any)
		if respQInner["behavior"] != "allow" {
			fmt.Fprintf(os.Stderr, "expected allow for AskUserQuestion, got %#v\n", respQ)
			os.Exit(1)
		}
		readPath := os.Getenv("FAKE_CLAUDE_ATTACHED_PATH")
		writeLine(map[string]any{
			"type":       "control_request",
			"request_id": "cli_req_read_att",
			"request": map[string]any{
				"subtype":     "can_use_tool",
				"tool_name":   "Read",
				"tool_use_id": "toolu_read_att",
				"input":       map[string]any{"file_path": readPath},
			},
		})
		respRead := readFrame()
		respReadBody, _ := respRead["response"].(map[string]any)
		respReadInner, _ := respReadBody["response"].(map[string]any)
		if respReadInner["behavior"] != "allow" {
			fmt.Fprintf(os.Stderr, "expected Read on attached file to be auto-allowed, got %#v\n", respRead)
			os.Exit(1)
		}
		encoded, _ := json.Marshal(answers)
		writeLine(map[string]any{
			"type":       "result",
			"subtype":    "success",
			"is_error":   false,
			"session_id": "sess_claude_qatt",
			"result":     string(encoded),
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
		writeLine(map[string]any{
			"type":       "result",
			"subtype":    "success",
			"is_error":   false,
			"session_id": "sess_steer",
			"result":     "Steered: " + text,
		})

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

	case "subagent_limited_success", "subagent_limited_failure":
		if readFrame() == nil {
			return
		}
		writeLine(map[string]any{"type": "system", "subtype": "init", "session_id": "sess_sub_limit"})
		writeLine(map[string]any{
			"type":               "assistant",
			"session_id":         "sess_sub_limit",
			"parent_tool_use_id": "toolu_task",
			"error":              "rate_limit",
			"message":            map[string]any{"id": "msg_child", "role": "assistant", "content": []any{}},
		})
		result := map[string]any{
			"type": "result", "subtype": "success", "is_error": false, "session_id": "sess_sub_limit",
			"result": "Rate limits cap how many requests you can send. A quota exceeded error means you hit your limit.",
		}
		if mode == "subagent_limited_failure" {
			result = map[string]any{
				"type": "result", "subtype": "error_during_execution", "is_error": true, "session_id": "sess_sub_limit",
				"result": "The edit tool crashed.",
			}
		}
		writeLine(result)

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

	case "stalled_input":
		_, _ = os.Stdin.Read(make([]byte, 1))
		_ = os.WriteFile(os.Getenv("XOCODE_FAKE_GATE"), nil, 0o600)
		time.Sleep(time.Minute)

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

	case "watch_shell", "wake", "wake_absorbed", "wake_absorbed_unreported", "late_steer", "interrupt_queued", "interrupt_streaming", "interrupt_turn2_early", "close_mid_turn":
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
		case "watch_shell":
			system("init", nil)
			system("task_started", map[string]any{"task_id": "compile", "task_type": "local_bash"})
			result(nil)
			if readFrame() == nil {
				return
			}
			system("background_tasks_changed", map[string]any{"tasks": []any{}})
			result(nil)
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
		case "interrupt_turn2_early":
			lifecycle(prompt["uuid"], "started")
			system("init", nil)
			say("msg_turn1", "first done")
			result(nil)
			lifecycle(prompt["uuid"], "completed")
			prompt2 := readFrame()
			if prompt2 == nil {
				break
			}
			for {
				ctrl := readFrame()
				if ctrl == nil {
					break
				}
				req := acknowledge(ctrl)
				if req["subtype"] == "interrupt" {
					break
				}
			}
			result(aborted)
		case "close_mid_turn":
			lifecycle(prompt["uuid"], "started")
			system("init", nil)
			say("msg_partial", "working")
			for readFrame() != nil {
			}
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

	case "one_shot":
		tools := slices.Index(args, "--tools")
		if tools < 0 || tools+1 >= len(args) || args[tools+1] != "" || !slices.Contains(args, "--no-session-persistence") || !slices.Contains(args, "--strict-mcp-config") {
			writeLine(map[string]any{"type": "result", "subtype": "success", "is_error": true, "result": fmt.Sprintf("not isolated: %v", args)})
			return
		}
		prompt, _ := io.ReadAll(os.Stdin)
		model := args[slices.Index(args, "--model")+1]
		writeLine(map[string]any{"type": "result", "subtype": "success", "is_error": false, "result": fmt.Sprintf("%s via %s", prompt, model)})

	case "one_shot_refused":
		writeLine(map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true, "errors": []string{"usage limit reached"}})
		os.Exit(1)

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
	return providertest.TurnInput(threadID, pt, text, policy, domain.ModelSelection{InstanceID: domain.DefaultInstanceIDForDriver(domain.DriverClaude), Model: model})
}

func TestOneShotTextLeavesNoSessionBehind(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	reply, err := newFakeClaudeAdapter(t, "one_shot").GenerateText(ctx, provider.TextRequest{Prompt: "name this thread", Model: "haiku"})
	if err != nil || reply != "name this thread via haiku" {
		t.Fatalf("GenerateText = %q, %v", reply, err)
	}
	if _, err := newFakeClaudeAdapter(t, "one_shot_refused").GenerateText(ctx, provider.TextRequest{Prompt: "name this thread"}); err == nil || !strings.Contains(err.Error(), "usage limit reached") {
		t.Fatalf("a refused request was not reported with its reason: %v", err)
	}
}

func TestProbePassive(t *testing.T) {
	t.Parallel()
	adapter := newFakeClaudeAdapter(t, "")
	res := adapter.Probe(context.Background())
	if !res.Installed || !res.Available {
		t.Fatalf("expected installed+available probe, got %+v", res)
	}
	if res.Version != "2.1.305 (Claude Code)" {
		t.Fatalf("unexpected version: %q", res.Version)
	}
	if res.Capabilities.Threads.CanRollbackThread {
		t.Fatalf("expected honest CanRollbackThread=false for Claude")
	}

	missing := NewAdapter(Config{Binary: "xocode-nonexistent-claude-binary-xyz"})
	mres := missing.Probe(context.Background())
	if mres.Installed || mres.Available {
		t.Fatalf("expected unavailable probe for missing binary, got %+v", mres)
	}
}

func TestHonestCapabilitiesAndRollbackRejected(t *testing.T) {
	t.Parallel()
	adapter := newFakeClaudeAdapter(t, "")
	caps := adapter.Capabilities()
	if caps.Threads.CanRollbackThread || caps.Checkpointing.ProviderCanRollbackConversation {
		t.Fatalf("Claude adapter must honestly declare CanRollbackThread=false")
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

	err = sess.RollbackThread(context.Background(), provider.RollbackThreadInput{})
	if !errors.Is(err, provider.ErrRollbackUnsupported) {
		t.Fatalf("expected ErrRollbackUnsupported, got %v", err)
	}
}

func TestDefaultSentinelAndSymlinkCWD(t *testing.T) {
	t.Parallel()
	if got := provider.NormalizeModelSlug("Default"); got != "" {
		t.Fatalf("NormalizeModelSlug(Default) = %q, want empty", got)
	}
	if got := provider.NormalizeModelSlug("  default "); got != "" {
		t.Fatalf("NormalizeModelSlug(default) = %q, want empty", got)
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
	msgText := providertest.TurnReply(t, ctx, sess, makeTurnInput(threadID, pt, "check args", policy, "Default"))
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
	t.Parallel()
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
	providertest.StartTurn(t, ctx, sess, makeTurnInput(threadID, pt, "run bash", policy, "claude-sonnet-4-5"))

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
		ev := providertest.NextEventBefore(t, sess, timeout)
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

func TestUsageReportsWhenThePromptCacheExpiresAndCompactionsAreShown(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	adapter := newFakeClaudeAdapter(t, "prompt_cache")
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: domain.InteractionModeDefault, Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
	runTurn := func(input provider.StartTurnInput) ([]domain.TokenUsage, []domain.TurnItem) {
		t.Helper()
		providertest.StartTurn(t, ctx, sess, input)
		var usages []domain.TokenUsage
		var items []domain.TurnItem
		for {
			ev := providertest.NextEvent(t, sess)
			switch {
			case ev.TokenUsage != nil:
				usages = append(usages, *ev.TokenUsage)
			case ev.TurnItem != nil:
				items = append(items, *ev.TurnItem)
			case ev.Type == provider.EventTurnTerminal:
				return usages, items
			}
		}
	}
	expiresWithin := func(usage domain.TokenUsage, from, to time.Time) bool {
		return usage.PromptCacheExpiresAt != nil && !usage.PromptCacheExpiresAt.Before(from) && !usage.PromptCacheExpiresAt.After(to)
	}

	first := makeTurnInput(threadID, pt, "work", policy, "claude-sonnet-4-5")
	sent := time.Now().UTC()
	usages, _ := runTurn(first)
	done := time.Now().UTC()
	if len(usages) == 0 || !expiresWithin(usages[0], sent.Add(time.Hour), done.Add(time.Hour)) {
		t.Fatalf("a request that wrote one-hour cache entries must expire an hour after it started: %+v", usages)
	}
	if last := usages[len(usages)-1]; !expiresWithin(last, sent.Add(5*time.Minute), done.Add(5*time.Minute)) {
		t.Fatalf("the latest request also wrote five-minute cache entries, so part of the cache expires five minutes after it: %+v", last)
	}

	usages, items := runTurn(nextRun(first, domain.CompactCommand, false))
	if !slices.ContainsFunc(items, func(item domain.TurnItem) bool { return item.Type == domain.TurnItemCompaction }) {
		t.Fatalf("a compaction must show in the transcript, got %+v", items)
	}
	if slices.ContainsFunc(usages, func(usage domain.TokenUsage) bool { return usage.PromptCacheExpiresAt != nil }) {
		t.Fatalf("a compaction leaves nothing cached to expire: %+v", usages)
	}
}

func TestRepliesAroundAToolCallStaySeparate(t *testing.T) {
	t.Parallel()
	adapter := newFakeClaudeAdapter(t, "replies_around_tool")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
	providertest.StartTurn(t, ctx, sess, makeTurnInput(threadID, pt, "check", policy, ""))

	items := make(map[domain.TurnItemID]domain.TurnItem)
	timeout := time.After(5 * time.Second)
	for settled := false; !settled; {
		ev := providertest.NextEventBefore(t, sess, timeout)
		if ev.Type == provider.EventTurnItemUpdated && ev.TurnItem != nil {
			items[ev.TurnItem.ID] = *ev.TurnItem
		}
		settled = ev.Type == provider.EventTurnTerminal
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
	t.Parallel()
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
	providertest.StartTurn(t, ctx, sess, makeTurnInput(threadID, pt, "deploy", policy, ""))

	var gotApproval, gotQuestion bool
	var bashItemID domain.TurnItemID
	var termEv *provider.ProviderEvent
	timeout := time.After(5 * time.Second)
loop:
	for {
		ev := providertest.NextEventBefore(t, sess, timeout)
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
	}
	if !gotApproval || !gotQuestion {
		t.Fatalf("expected both approval and question, got approval=%v question=%v", gotApproval, gotQuestion)
	}
	if termEv == nil || termEv.TerminalStatus != domain.RunStatusCompleted {
		t.Fatalf("expected completed turn, got %+v", termEv)
	}
}

func TestAskUserQuestionAttachmentsAllowsReading(t *testing.T) {
	t.Parallel()
	attachedFile := filepath.Join(t.TempDir(), "notes.txt")
	if err := os.WriteFile(attachedFile, []byte("hello"), 0o600); err != nil {
		t.Fatalf("write attached file: %v", err)
	}
	imgFile := filepath.Join(t.TempDir(), "shot.png")
	if err := os.WriteFile(imgFile, []byte("pngdata"), 0o600); err != nil {
		t.Fatalf("write image file: %v", err)
	}
	adapter := newFakeClaudeAdapter(t, "question_attachments", "FAKE_CLAUDE_ATTACHED_PATH="+attachedFile)
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{
		RuntimeMode:     domain.RuntimeModeApprovalRequired,
		InteractionMode: domain.InteractionModeDefault,
		Cwd:             t.TempDir(),
	}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
	providertest.StartTurn(t, ctx, sess, makeTurnInput(threadID, pt, "ask with attachments", policy, ""))

	noteAtt := domain.ChatAttachment{ID: domain.NewAttachmentID(), Kind: domain.AttachmentKindFile, Name: "notes.txt", Path: attachedFile}
	imgAtt := domain.ChatAttachment{ID: domain.NewAttachmentID(), Kind: domain.AttachmentKindImage, Name: "shot.png", Path: imgFile}

	var gotText string
	timeout := time.After(5 * time.Second)
	for {
		ev := providertest.NextEventBefore(t, sess, timeout)
		if ev.Type == provider.EventRuntimeRequestUpdate && ev.RuntimeRequest != nil && ev.RuntimeRequest.Status == domain.RuntimeRequestPending {
			if ev.RuntimeRequest.Kind != domain.RequestKindUserInput {
				t.Fatalf("unexpected non-question runtime request (Read on attached file should auto-allow): %+v", ev.RuntimeRequest)
			}
			if err := sess.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{
				RequestID:         ev.RuntimeRequest.ID,
				Answers:           domain.UserInputAnswers{"Notes?": "see attached"},
				Attachments:       []domain.ChatAttachment{noteAtt, imgAtt},
				AnswerAttachments: map[string][]string{"Notes?": {noteAtt.ID}, "Screenshot?": {imgAtt.ID}},
			}); err != nil {
				t.Fatalf("RespondToRuntimeRequest: %v", err)
			}
		}
		if ev.Message != nil && !ev.Message.Streaming && ev.Message.Role == domain.MessageRoleAssistant {
			gotText = ev.Message.Text
		}
		if ev.Type == provider.EventTurnTerminal {
			if ev.TerminalStatus != domain.RunStatusCompleted {
				t.Fatalf("expected completed turn, got %v", ev.TerminalStatus)
			}
			var got map[string]string
			if err := json.Unmarshal([]byte(gotText), &got); err != nil {
				t.Fatalf("decode echoed answers %q: %v", gotText, err)
			}
			if want := "see attached\n" + provider.AttachmentNote(noteAtt); got["Notes?"] != want {
				t.Fatalf("Notes? = %q, want %q", got["Notes?"], want)
			}
			if want := provider.AttachmentNote(imgAtt); got["Screenshot?"] != want {
				t.Fatalf("Screenshot? = %q, want %q", got["Screenshot?"], want)
			}
			return
		}
	}
}

func TestPlanModeExitPlanModeCaptured(t *testing.T) {
	t.Parallel()
	adapter := newFakeClaudeAdapter(t, "plan_mode")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{
		RuntimeMode:     domain.RuntimeModeApprovalRequired,
		InteractionMode: domain.InteractionModePlan,
		Cwd:             t.TempDir(),
	}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
	providertest.StartTurn(t, ctx, sess, makeTurnInput(threadID, pt, "plan it", policy, ""))

	var planMD string
	var termEv *provider.ProviderEvent
	timeout := time.After(5 * time.Second)
loop:
	for {
		ev := providertest.NextEventBefore(t, sess, timeout)
		if ev.Type == provider.EventPlanUpdated && ev.Plan != nil && ev.Plan.Kind == domain.PlanKindProposedPlan {
			planMD = ev.Plan.Markdown
		}
		if ev.Type == provider.EventTurnTerminal {
			cp := ev
			termEv = &cp
			break loop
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
	t.Parallel()
	adapter := newFakeClaudeAdapter(t, "early_interrupt")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
	providertest.StartTurn(t, ctx, sess, makeTurnInput(threadID, pt, "long task", policy, ""))

	if err := sess.InterruptTurn(ctx, provider.InterruptTurnInput{ProviderThread: pt}); err != nil {
		t.Fatalf("InterruptTurn: %v", err)
	}

	var termEv *provider.ProviderEvent
	timeout := time.After(5 * time.Second)
loop:
	for {
		ev := providertest.NextEventBefore(t, sess, timeout)
		if ev.Type == provider.EventTurnTerminal {
			cp := ev
			termEv = &cp
			break loop
		}
	}
	if termEv == nil || termEv.TerminalStatus != domain.RunStatusInterrupted {
		t.Fatalf("expected interrupted terminal status, got %+v", termEv)
	}
}

func TestSteerTurn(t *testing.T) {
	t.Parallel()
	pidFile := filepath.Join(t.TempDir(), "pid")
	adapter := newFakeClaudeAdapter(t, "steer", "XOCODE_FAKE_PID_FILE="+pidFile)
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
	in := makeTurnInput(threadID, pt, "initial", policy, "")
	startCtx, startReturned := context.WithCancel(ctx)
	providertest.StartTurn(t, startCtx, sess, in)
	startReturned()

	var turnID domain.ProviderTurnID
	timeout := time.After(5 * time.Second)
	for {
		ev := providertest.NextEventBefore(t, sess, timeout)
		if ev.Type == provider.EventTurnStarted && ev.ProviderTurnID != nil {
			turnID = *ev.ProviderTurnID
		}
		if ev.Type == provider.EventSessionUpdated {
			goto doSteer
		}
	}
doSteer:
	providertest.AssertOwnProcessGroup(t, pidFile)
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
		ev := providertest.NextEventBefore(t, sess, timeout)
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
	}
	if gotText != "Steered: focus on tests" {
		t.Fatalf("steered turn replied %q", gotText)
	}
}

func TestProcessCrashSettlementAndEventsClosed(t *testing.T) {
	t.Parallel()
	adapter := newFakeClaudeAdapter(t, "crash_mid_turn")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, err := adapter.OpenSession(ctx, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}

	pt, _ := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy})
	providertest.StartTurn(t, ctx, sess, makeTurnInput(threadID, pt, "crash me", policy, ""))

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
	t.Parallel()
	adapter := newFakeClaudeAdapter(t, "usage_limit")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
	providertest.StartTurn(t, ctx, sess, makeTurnInput(threadID, pt, "hit limit", policy, ""))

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
				t.Fatal("expected non-nil ResetAt from rate_limit_event")
			}
			return
		}
	}
}

func TestQuotaSignalsOnlyClassifyRealFailures(t *testing.T) {
	t.Parallel()
	cases := []struct {
		mode        string
		wantStatus  domain.RunStatus
		wantFailure domain.ProviderFailureClass
	}{
		{"subagent_limited_success", domain.RunStatusCompleted, ""},
		{"subagent_limited_failure", domain.RunStatusFailed, domain.FailureClassProviderError},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			t.Parallel()
			adapter := newFakeClaudeAdapter(t, tc.mode)
			ctx := context.Background()
			threadID := domain.NewThreadID()
			policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
			sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
			providertest.StartTurn(t, ctx, sess, makeTurnInput(threadID, pt, "explain rate limits", policy, ""))
			timeout := time.After(5 * time.Second)
			for {
				ev := providertest.NextEventBefore(t, sess, timeout)
				if ev.Type != provider.EventTurnTerminal {
					continue
				}
				gotFailure := domain.ProviderFailureClass("")
				if ev.Failure != nil {
					gotFailure = ev.Failure.Class
				}
				if ev.TerminalStatus != tc.wantStatus || gotFailure != tc.wantFailure {
					t.Fatalf("terminal = %s/%q, want %s/%q (%+v)", ev.TerminalStatus, gotFailure, tc.wantStatus, tc.wantFailure, ev.Failure)
				}
				return
			}
		})
	}
}

func TestForkSessionPassesResumeAndForkFlags(t *testing.T) {
	t.Parallel()
	adapter := newFakeClaudeAdapter(t, "echo_args")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess := providertest.OpenSession(t, ctx, adapter, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})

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
	providertest.StartTurn(t, ctx, sess, makeTurnInput(threadID, forkedPT, "forked prompt", policy, ""))

	resultText, persisted := finishTurn(t, sess, nil)
	if !strings.Contains(resultText, "--resume sess_parent_99") || !strings.Contains(resultText, "--fork-session") {
		t.Fatalf("expected --resume sess_parent_99 --fork-session, got %q", resultText)
	}
	if persisted.NativeThreadRef == nil || persisted.NativeThreadRef.NativeID != "sess_args" {
		t.Fatalf("the fork's own native session was not recorded: %+v", persisted)
	}

	relaunched := providertest.OpenSession(t, ctx, adapter, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
	providertest.StartTurn(t, ctx, relaunched, makeTurnInput(threadID, persisted, "after a restart", policy, ""))
	resumed, _ := finishTurn(t, relaunched, nil)
	if !strings.Contains(resumed, "--resume sess_args") || strings.Contains(resumed, "--fork-session") {
		t.Fatalf("a restarted fork must resume its own session without forking again, got %q", resumed)
	}
}

func TestHandoffContextTravelsWithThePrompt(t *testing.T) {
	t.Parallel()
	adapter := newFakeClaudeAdapter(t, "echo_prompt")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, thread := providertest.OpenThread(t, ctx, adapter, threadID, policy)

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
	t.Parallel()
	adapter := newFakeClaudeAdapter(t, "missing_conversation")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess := providertest.OpenSession(t, ctx, adapter, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
	thread := domain.ProviderThread{
		ID:              domain.NewProviderThreadID(),
		Driver:          domain.DriverClaude,
		NativeThreadRef: &domain.ProviderRef{Driver: domain.DriverClaude, NativeID: "sess_gone", Strength: domain.NativeRefStrong},
	}
	providertest.StartTurn(t, ctx, sess, makeTurnInput(threadID, thread, "continue", policy, ""))
	timeout := time.After(5 * time.Second)
	for {
		ev := providertest.NextEventBefore(t, sess, timeout)
		if ev.Type != provider.EventTurnTerminal {
			continue
		}
		if ev.Failure == nil || ev.Failure.Code != provider.FailureNativeThreadUnavailable {
			t.Fatalf("a missing conversation was reported as %+v", ev.Failure)
		}
		return
	}
}

func finishTurn(t *testing.T, sess provider.SessionHandle, decide *domain.ApprovalDecision) (string, domain.ProviderThread) {
	t.Helper()
	var text string
	var thread domain.ProviderThread
	timeout := time.After(5 * time.Second)
	for {
		ev := providertest.NextEventBefore(t, sess, timeout)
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
	}
}

func TestApprovalGrantsStayWithinTheirScope(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		mode     domain.InteractionMode
		decision domain.ApprovalDecision
		want     []string
		refused  []string
	}{
		{"for session", domain.InteractionModeDefault, domain.ApprovalAcceptForSession,
			[]string{`"toolName":"Write"`}, []string{"projectSettings", "setMode"}},
		{"for session while planning", domain.InteractionModePlan, domain.ApprovalAcceptForSession,
			[]string{`"toolName":"Write"`}, []string{"projectSettings", "setMode"}},
		{"once", domain.InteractionModeDefault, domain.ApprovalAccept,
			[]string{"null"}, []string{"toolName", "setMode"}},
		{"always", domain.InteractionModeDefault, domain.ApprovalAcceptAlways,
			[]string{"projectSettings"}, []string{"setMode"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			adapter := newFakeClaudeAdapter(t, "permission_grant")
			ctx := context.Background()
			threadID := domain.NewThreadID()
			policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: tc.mode, Cwd: t.TempDir()}
			sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
			providertest.StartTurn(t, ctx, sess, makeTurnInput(threadID, pt, "write notes", policy, ""))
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
	t.Parallel()
	adapter := newFakeClaudeAdapter(t, "permission_switch")
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
	providertest.StartTurn(t, ctx, sess, makeTurnInput(threadID, pt, "keep working", policy, ""))
	policy.RuntimeMode = domain.RuntimeModeApprovalRequired
	applyCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := sess.ApplyRuntimePolicy(applyCtx, policy); err != nil {
		t.Fatalf("ApplyRuntimePolicy: %v", err)
	}
	if sent, _ := finishTurn(t, sess, nil); sent != "set_permission_mode default" {
		t.Fatalf("Claude was told %q", sent)
	}
}

func TestWireFrameReplayAndGatewayRateLimit(t *testing.T) {
	t.Parallel()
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
	for len(sess.Events()) > 0 {
		ev := <-sess.Events()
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
	t.Parallel()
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
	t.Parallel()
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

	errAdapter := newFakeClaudeAdapter(t, "discover_error")
	fb, err := errAdapter.DiscoverModels(context.Background())
	if err != nil {
		t.Fatalf("DiscoverModels error fallback: %v", err)
	}
	if fb.Source != "fallback" || len(fb.Models) == 0 || fb.DefaultModel == "" {
		t.Fatalf("expected clean fallback catalog on error, got %+v", fb)
	}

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
	t.Parallel()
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
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)

	in1 := makeTurnInput(threadID, pt, "fix parser", policy, "synth-model")
	in1.ModelSelection.Options = map[string]any{"effort": "ultrathink", "fastMode": true, "thinking": true}
	turn1Out := providertest.TurnReply(t, ctx, sess, in1)
	if strings.Contains(turn1Out, "--effort") {
		t.Fatalf("ultrathink must not pass --effort CLI flag: %q", turn1Out)
	}
	if !strings.Contains(turn1Out, "--settings") || !strings.Contains(turn1Out, `"fastMode":true`) || !strings.Contains(turn1Out, `"alwaysThinkingEnabled":true`) {
		t.Fatalf("expected --settings with fastMode:true and alwaysThinkingEnabled:true: %q", turn1Out)
	}
	if !strings.Contains(turn1Out, "|prompt=Ultrathink:\nfix parser") {
		t.Fatalf("expected Ultrathink prefix on prompt: %q", turn1Out)
	}

	in2 := makeTurnInput(threadID, pt, "follow up", policy, "synth-model")
	in2.RunOrdinal = 2
	in2.ProviderTurnOrdinal = 2
	in2.ModelSelection.Options = map[string]any{"effort": "high", "fastMode": false, "ultracode": true, "thinking": false}
	turn2Out := providertest.TurnReply(t, ctx, sess, in2)
	if !strings.Contains(turn2Out, `"effortLevel":"high"`) || !strings.Contains(turn2Out, `"fastMode":null`) || !strings.Contains(turn2Out, `"ultracode":true`) || !strings.Contains(turn2Out, `"alwaysThinkingEnabled":false`) {
		t.Fatalf("expected apply_flag_settings update including alwaysThinkingEnabled:false, got %q", turn2Out)
	}
	if !strings.Contains(turn2Out, "|prompt=follow up") {
		t.Fatalf("turn 2 prompt should not have Ultrathink prefix: %q", turn2Out)
	}

	in3 := makeTurnInput(threadID, pt, "default effort turn", policy, "synth-model")
	in3.RunOrdinal = 3
	in3.ProviderTurnOrdinal = 3
	in3.ModelSelection.Options = nil
	turn3Out := providertest.TurnReply(t, ctx, sess, in3)
	if !strings.Contains(turn3Out, `"effortLevel":null`) {
		t.Fatalf("expected effortLevel:null when resetting effort to default, got %q", turn3Out)
	}
	if !strings.Contains(turn3Out, "|prompt=default effort turn") {
		t.Fatalf("turn 3 prompt should not have Ultrathink prefix: %q", turn3Out)
	}

	in4 := makeTurnInput(threadID, pt, "deep thought", policy, "synth-model")
	in4.RunOrdinal = 4
	in4.ProviderTurnOrdinal = 4
	in4.ModelSelection.Options = map[string]any{"effort": "ultrathink"}
	turn4Out := providertest.TurnReply(t, ctx, sess, in4)
	if !strings.Contains(turn4Out, "|prompt=Ultrathink:\ndeep thought") {
		t.Fatalf("turn 4 prompt should include Ultrathink prefix: %q", turn4Out)
	}

	in5 := makeTurnInput(threadID, pt, "plain turn", policy, "synth-model")
	in5.RunOrdinal = 5
	in5.ProviderTurnOrdinal = 5
	in5.ModelSelection.Options = nil
	turn5Out := providertest.TurnReply(t, ctx, sess, in5)
	if strings.Contains(turn5Out, "Ultrathink:") || !strings.Contains(turn5Out, "|prompt=plain turn") {
		t.Fatalf("turn 5 after resetting ultrathink to default must not prefix Ultrathink: %q", turn5Out)
	}
}

func TestParseInitializeModelsLegacyClassification(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	adapter := newFakeClaudeAdapter(t, "option_changes")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)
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
	t.Parallel()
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
	sess, thread := providertest.OpenThread(t, ctx, adapter, threadID, policy)

	unreadable := makeTurnInput(threadID, thread, "look", policy, "")
	unreadable.Message.Attachments = []domain.ChatAttachment{{ID: domain.NewAttachmentID(), Kind: domain.AttachmentKindImage, Name: "gone.png", Path: filepath.Join(dir, "gone.png"), MimeType: "image/png"}}
	var refused *provider.AdapterError
	if err := sess.StartTurn(ctx, unreadable); !errors.As(err, &refused) || !refused.RefusedBeforePrompt {
		t.Fatalf("an unreadable image should refuse the prompt, got %v", err)
	}

	input := makeTurnInput(threadID, thread, "look", policy, "")
	input.Message.Attachments = []domain.ChatAttachment{attached}
	providertest.StartTurn(t, ctx, sess, input)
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
		ev := providertest.NextEventBefore(t, sess, timeout)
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
	t.Parallel()
	ctx := context.Background()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	open := func(t *testing.T, mode string) (provider.SessionHandle, domain.ThreadID, *provider.ToolServer) {
		t.Helper()
		threadID := domain.NewThreadID()
		sess := providertest.OpenSession(t, ctx, newFakeClaudeAdapter(t, mode), provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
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
			providertest.StartTurn(t, ctx, sess, makeTurnInput(threadID, thread, "delegate this", policy, ""))
			sent, _ := finishTurn(t, sess, nil)
			_, launched, _ := strings.Cut(sent, " args=")
			args := strings.Fields(launched)
			flag := slices.Index(args, "--mcp-config")
			if flag < 0 || flag+1 >= len(args) || !strings.Contains(launched, "--allowedTools mcp__"+provider.ToolServerName+"__*") || strings.Contains(launched, tools.Token) {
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
		providertest.StartTurn(t, ctx, sess, makeTurnInput(threadID, thread, "delegate this", policy, ""))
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
	sess, thread := providertest.OpenThread(t, ctx, adapter, threadID, policy)
	input := makeTurnInput(threadID, thread, "explore", policy, "")
	providertest.StartTurn(t, ctx, sess, input)
	return sess, input
}

func TestBackgroundAgentsAreReportedAsSubagentsThatCanAskForApproval(t *testing.T) {
	t.Parallel()
	gate := filepath.Join(t.TempDir(), "asked")
	sess, input := startBackgroundAgentTurn(t, "background_agent", "XOCODE_FAKE_GATE="+gate)
	started := providertest.CheckSubagentApprovals(t, sess, input, gate, "Explore", "agent report: allow allow")
	if started.Prompt != "look around" {
		t.Fatalf("unexpected subagent prompt: %+v", started)
	}
}

func TestInterruptingAnIdleSessionStopsItsBackgroundAgents(t *testing.T) {
	t.Parallel()
	sess, _ := startBackgroundAgentTurn(t, "background_interrupt")
	for providertest.NextEvent(t, sess).Type != provider.EventTurnTerminal {
	}
	if err := sess.InterruptTurn(context.Background(), provider.InterruptTurnInput{}); err != nil {
		t.Fatalf("InterruptTurn: %v", err)
	}
	for reports := 0; reports < 2; {
		ev := providertest.NextEvent(t, sess)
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
		ev := providertest.NextEvent(t, sess)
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
		ev := providertest.NextEvent(t, sess)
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
	t.Parallel()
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
		ev := providertest.NextEvent(t, sess)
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
	t.Parallel()
	for _, mode := range []string{"wake_absorbed", "wake_absorbed_unreported"} {
		t.Run(mode, func(t *testing.T) {
			sess, input := startBackgroundAgentTurn(t, mode)
			followTurn(t, sess, input.RunID, false)
			awaitContinuationRequest(t, sess)

			prompted := nextRun(input, "and now?", false)
			providertest.StartTurn(t, context.Background(), sess, prompted)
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
	t.Parallel()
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
	t.Parallel()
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

func TestClosingASessionDoesNotWaitForClaudeToReadAPrompt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	reading, pidFile := filepath.Join(dir, "reading"), filepath.Join(dir, "pid")
	adapter := newFakeClaudeAdapter(t, "stalled_input", "XOCODE_FAKE_GATE="+reading, "XOCODE_FAKE_PID_FILE="+pidFile)
	ctx := context.Background()
	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	sess, pt := providertest.OpenThread(t, ctx, adapter, threadID, policy)

	started := make(chan error, 1)
	go func() {
		started <- sess.StartTurn(ctx, makeTurnInput(threadID, pt, strings.Repeat("x", 4<<20), policy, ""))
	}()
	claude := providertest.AwaitStalledProcess(t, reading, pidFile)
	closed := make(chan error, 1)
	go func() { closed <- sess.Close(ctx) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		_ = claude.Kill()
		t.Fatal("Close waited for Claude to read a prompt it had stopped reading")
	}
	select {
	case err := <-started:
		if err == nil {
			t.Fatal("StartTurn reported a prompt Claude never read as sent")
		}
	case <-time.After(5 * time.Second):
		_ = claude.Kill()
		t.Fatal("StartTurn stayed blocked after the session closed")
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
	t.Parallel()
	for _, mode := range []string{"interrupt_queued", "interrupt_streaming"} {
		t.Run(mode, func(t *testing.T) {
			sess, input := startBackgroundAgentTurn(t, mode)
			for providertest.NextEvent(t, sess).Type != provider.EventTurnStarted {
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

func TestClassifyAuthErrorAndCapabilitiesAlignment(t *testing.T) {
	t.Parallel()
	status401 := 401
	classified := ClassifyResultFailure(&ResultMessage{
		Subtype:        "error_during_execution",
		IsError:        true,
		Result:         "Invalid API key",
		APIErrorStatus: &status401,
	}, time.Now(), nil, false)
	if classified == nil {
		t.Fatal("expected auth failure classification")
	}
	if classified.Class != string(domain.FailureClassPermissionError) || classified.Retryable {
		t.Fatalf("expected non-retryable permission_error for 401, got %+v", classified)
	}
	if !strings.Contains(classified.Message, "claude login") {
		t.Fatalf("expected actionable login hint in auth error message, got %q", classified.Message)
	}

	caps := NewAdapter(Config{}).Capabilities()
	if !caps.Subagents.SupportsSubagents || !caps.Subagents.EmitsSubagentLifecycle || !caps.Approvals.ApprovalsCanOriginateFromSubagent {
		t.Fatalf("Claude capabilities must reflect implemented subagent support: %+v", caps)
	}
}

func TestBuildCLIArgsIncludesPrintFlag(t *testing.T) {
	t.Parallel()
	args := BuildCLIArgs(LaunchOptions{})
	if !slices.Contains(args, "--print") {
		t.Fatalf("BuildCLIArgs must include --print for stream-json CLI contract, got %v", args)
	}
}

func TestParseInitializeModelsBracketedSuffixPreservesCuratedMetadata(t *testing.T) {
	t.Parallel()
	payload, err := json.Marshal(map[string]any{
		"models": []map[string]any{
			{
				"value":         "claude-fable-5-2[1m]",
				"resolvedModel": "claude-fable-5-2",
				"displayName":   "Fable 5.2 (1M)",
			},
			{
				"value":       "claude-opus-5-5[1m]",
				"displayName": "Opus 5.5 (1M)",
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	models, _, err := parseInitializeModels(payload)
	if err != nil {
		t.Fatalf("parseInitializeModels: %v", err)
	}
	byID := make(map[string]provider.ModelInfo, len(models))
	for _, m := range models {
		byID[m.ID] = m
	}
	fable, ok := byID["claude-fable-5-2[1m]"]
	if !ok {
		t.Fatalf("missing claude-fable-5-2[1m] in %+v", models)
	}
	if fable.IsLegacy {
		t.Fatalf("frontier bracketed model must not be flagged legacy: %+v", fable)
	}
	if fable.ContextWindow != 1_000_000 {
		t.Fatalf("expected curated 1M context window preserved, got %d", fable.ContextWindow)
	}
	hasUltracode := false
	for _, opt := range fable.Options {
		if opt.ID == "ultracode" {
			hasUltracode = true
		}
	}
	if !hasUltracode {
		t.Fatalf("expected curated ultracode option preserved for bracketed fable model, got %+v", fable.Options)
	}
	opus, ok := byID["claude-opus-5-5[1m]"]
	if !ok || opus.IsLegacy {
		t.Fatalf("claude-opus-5-5[1m] should not be legacy: %+v", opus)
	}
}

func TestStreamedBlocksAndAssistantSnapshotDoNotDuplicateDeltasAndParseModelUsage(t *testing.T) {
	t.Parallel()
	rawFrames := []string{
		`{"type":"system","subtype":"init","session_id":"sess_dedup","model":"claude-fable-5-2","permissionMode":"default"}`,
		`{"type":"stream_event","session_id":"sess_dedup","event":{"type":"message_start","message":{"id":"msg_d1","model":"claude-fable-5-2"}}}`,
		`{"type":"stream_event","session_id":"sess_dedup","event":{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}}`,
		`{"type":"stream_event","session_id":"sess_dedup","event":{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"plan "}}}`,
		`{"type":"stream_event","session_id":"sess_dedup","event":{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"done"}}}`,
		`{"type":"stream_event","session_id":"sess_dedup","event":{"type":"content_block_stop","index":0}}`,
		`{"type":"stream_event","session_id":"sess_dedup","event":{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}}`,
		`{"type":"stream_event","session_id":"sess_dedup","event":{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Hello "}}}`,
		`{"type":"stream_event","session_id":"sess_dedup","event":{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"world!"}}}`,
		`{"type":"stream_event","session_id":"sess_dedup","event":{"type":"content_block_stop","index":1}}`,
		`{"type":"assistant","session_id":"sess_dedup","message":{"id":"msg_d1","role":"assistant","content":[{"type":"thinking","thinking":"plan done"},{"type":"text","text":"Hello world!"}]}}`,
		`{"type":"result","subtype":"success","is_error":false,"session_id":"sess_dedup","result":"Hello world!","usage":{"input_tokens":120,"output_tokens":30},"modelUsage":{"claude-fable-5-2":{"inputTokens":120,"outputTokens":30,"contextWindow":1000000}}}`,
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
		input:          makeTurnInput(sess.threadID, domain.ProviderThread{ID: domain.NewProviderThreadID()}, "hi", provider.RuntimePolicy{}, "claude-fable-5-2"),
		providerTurnID: turnID,
		startedAt:      time.Now(),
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

	var textDeltas, reasoningDeltas strings.Builder
	var lastUsage *domain.TokenUsage
	for len(sess.Events()) > 0 {
		ev := <-sess.Events()
		switch ev.Type {
		case provider.EventTextDelta:
			textDeltas.WriteString(ev.Delta)
		case provider.EventReasoningDelta:
			reasoningDeltas.WriteString(ev.Delta)
		case provider.EventTokenUsageUpdated:
			lastUsage = ev.TokenUsage
		}
	}
	if textDeltas.String() != "Hello world!" {
		t.Fatalf("text deltas duplicated or lost: got %q, want %q", textDeltas.String(), "Hello world!")
	}
	if reasoningDeltas.String() != "plan done" {
		t.Fatalf("reasoning deltas duplicated or lost: got %q, want %q", reasoningDeltas.String(), "plan done")
	}
	if lastUsage == nil || lastUsage.MaxTokens == nil || *lastUsage.MaxTokens != 1_000_000 {
		t.Fatalf("expected MaxTokens=1000000 from ResultMessage.modelUsage, got %+v", lastUsage)
	}
}

func TestCloseDuringActiveTurnSettlesAsInterrupted(t *testing.T) {
	t.Parallel()
	sess, _ := startBackgroundAgentTurn(t, "close_mid_turn")
	for {
		ev := providertest.NextEvent(t, sess)
		if ev.Type == provider.EventMessageUpdated && ev.Message != nil && ev.Message.Text == "working" {
			break
		}
	}
	if err := sess.Close(context.Background()); err != nil {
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

func TestEarlyInterruptOnTurn2DoesNotTimeout(t *testing.T) {
	t.Parallel()
	sess, input := startBackgroundAgentTurn(t, "interrupt_turn2_early")
	turn1 := followTurn(t, sess, input.RunID, false)
	if turn1.status != domain.RunStatusCompleted || turn1.text != "[first done]" {
		t.Fatalf("unexpected turn 1: %+v", turn1)
	}

	turn2 := nextRun(input, "second turn", false)
	providertest.StartTurn(t, context.Background(), sess, turn2)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := sess.InterruptTurn(ctx, provider.InterruptTurnInput{ProviderThread: turn2.ProviderThread}); err != nil {
		t.Fatalf("early InterruptTurn on Turn 2 failed: %v", err)
	}
	res2 := followTurn(t, sess, turn2.RunID, false)
	if res2.status != domain.RunStatusInterrupted {
		t.Fatalf("expected Turn 2 settled as interrupted, got %+v", res2)
	}
}

func TestACommandLeavesTheWaitListWhenItsProviderStopsReportingIt(t *testing.T) {
	t.Parallel()
	sess, input := startBackgroundAgentTurn(t, "watch_shell")
	followTurn(t, sess, input.RunID, false)
	tasks := sess.(provider.BackgroundTaskSource)
	if !slices.Contains(tasks.BackgroundTaskIDs(), "compile") {
		t.Fatal("the running shell cannot be awaited")
	}
	providertest.StartTurn(t, t.Context(), sess, nextRun(input, "continue", false))
	for {
		ev := providertest.NextEvent(t, sess)
		if ev.Type == provider.EventTurnTerminal {
			t.Fatal("missed the end of the command")
		}
		if ev.Type == provider.EventBackgroundTasksEnded && slices.Contains(ev.EndedTaskIDs, "compile") {
			if slices.Contains(tasks.BackgroundTaskIDs(), "compile") {
				t.Fatal("still offering a finished command")
			}
			break
		}
	}
}

func TestFailedSteerWriteSettlesDeferredResult(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	adapter := newFakeClaudeAdapter(t, "stream_text")
	sessHandle, err := adapter.OpenSession(context.Background(), provider.OpenSessionInput{
		ThreadID:      domain.NewThreadID(),
		RuntimePolicy: provider.RuntimePolicy{Cwd: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	sess := sessHandle.(*Session)
	defer sess.Close(context.Background())

	client, err := StartClient(context.Background(), LaunchOptions{
		Binary:    adapter.cfg.Binary,
		ExtraArgs: adapter.cfg.ExtraArgs,
		CWD:       t.TempDir(),
		Env:       adapter.cfg.Env,
	}, ClientHooks{})
	if err != nil {
		t.Fatalf("StartClient: %v", err)
	}
	defer client.Close()

	turnID := domain.NewProviderTurnID()
	pt := domain.ProviderThread{
		ID:              domain.NewProviderThreadID(),
		Driver:          domain.DriverClaude,
		NativeThreadRef: &domain.ProviderRef{Driver: domain.DriverClaude, NativeID: "sess_defer", Strength: domain.NativeRefStrong},
	}
	input := makeTurnInput(sess.threadID, pt, "initial", provider.RuntimePolicy{}, "")
	turn := &activeTurnState{
		input:          input,
		scope:          provider.NewTurnScope(domain.DriverClaude, input, turnID, now),
		providerTurnID: turnID,
		startedAt:      now,
		turnStartedCh:  make(chan struct{}),
		commands:       map[string]bool{"cmd_initial": true},
		streamBlocks:   make(map[int]*activeStreamBlock),
		openTools:      make(map[string]*activeToolState),
		deferredResult: &ResultMessage{Subtype: "success", Result: "done"},
	}

	sess.mu.Lock()
	sess.client = client
	sess.nativeSessID = "sess_defer"
	sess.reportsCommand = true
	sess.activeTurn = turn
	sess.turnsByID[turnID] = turn
	sess.mu.Unlock()

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	steerErr := sess.SteerTurn(cancelledCtx, provider.SteerTurnInput{
		ThreadID:       sess.threadID,
		RunID:          input.RunID,
		ProviderThread: pt,
		ProviderTurnID: turnID,
		Message:        provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "steer"},
	})
	if steerErr == nil {
		t.Fatal("expected SteerTurn error with cancelled context")
	}

	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-sess.Events():
			if ev.Type == provider.EventTurnTerminal {
				if ev.TerminalStatus != domain.RunStatusCompleted {
					t.Fatalf("expected deferred result settled as completed, got %s", ev.TerminalStatus)
				}
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for deferred result to settle after failed SteerTurn write")
		}
	}
}

func TestSessionApprovalSynthesizesRuleWithoutSuggestionsAndExcludesPlanMode(t *testing.T) {
	t.Parallel()

	raw := grantedPermissions("Bash", nil, domain.ApprovalAcceptForSession)
	var updates []struct {
		Type        string `json:"type"`
		Behavior    string `json:"behavior"`
		Destination string `json:"destination"`
		Rules       []struct {
			ToolName string `json:"toolName"`
		} `json:"rules"`
	}
	if err := json.Unmarshal(raw, &updates); err != nil {
		t.Fatalf("unmarshal synthesized permissions %q: %v", string(raw), err)
	}
	if len(updates) != 1 || updates[0].Type != "addRules" || updates[0].Behavior != "allow" || updates[0].Destination != "session" || len(updates[0].Rules) != 1 || updates[0].Rules[0].ToolName != "Bash" {
		t.Fatalf("unexpected synthesized session rule: %+v", updates)
	}

	onlySetMode := json.RawMessage(`[{"type":"setMode","mode":"bypassPermissions","destination":"userSettings"}]`)
	fromSetMode := grantedPermissions("Edit", onlySetMode, domain.ApprovalAcceptForSession)
	if !strings.Contains(string(fromSetMode), `"toolName":"Edit"`) || strings.Contains(string(fromSetMode), "setMode") {
		t.Fatalf("expected setMode stripped and Edit session rule synthesized, got %s", string(fromSetMode))
	}

	for _, blocked := range []string{"ExitPlanMode", "EnterPlanMode"} {
		if got := grantedPermissions(blocked, nil, domain.ApprovalAcceptForSession); got != nil {
			t.Fatalf("expected nil session rule for %s, got %s", blocked, string(got))
		}
	}
	if got := grantedPermissions("Bash", nil, domain.ApprovalAcceptAlways); got != nil {
		t.Fatalf("expected nil persistent rule without suggestions, got %s", string(got))
	}
}

func TestClaudeRateLimitEventEmitsProactiveTelemetryWithoutFalseFailures(t *testing.T) {
	t.Parallel()
	adapter := NewAdapter(Config{InstanceID: "claude-test", FlushInterval: 5 * time.Millisecond})
	sessHandle, err := adapter.OpenSession(context.Background(), provider.OpenSessionInput{
		ThreadID: domain.NewThreadID(),
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	sess := sessHandle.(*Session)
	defer sess.Close(context.Background())

	turn := &activeTurnState{
		providerTurnID: domain.NewProviderTurnID(),
		turnStartedCh:  make(chan struct{}),
		streamBlocks:   make(map[int]*activeStreamBlock),
		openTools:      make(map[string]*activeToolState),
	}
	sess.mu.Lock()
	sess.activeTurn = turn
	sess.mu.Unlock()

	resetEpoch := float64(time.Date(2026, 12, 24, 16, 0, 0, 0, time.UTC).Unix())
	util5h := 0.42
	sess.handleRateLimitEvent(&RateLimitEventMessage{
		Type: "rate_limit_event",
		RateLimitInfo: RateLimitInfo{
			Status:        "allowed",
			RateLimitType: "five_hour",
			Utilization:   &util5h,
			ResetsAt:      &resetEpoch,
		},
	})

	sess.mu.Lock()
	if turn.usageLimited {
		sess.mu.Unlock()
		t.Fatal("non-rejected rate_limit_event must not mark active turn as usageLimited")
	}
	sess.mu.Unlock()

	select {
	case ev := <-sess.Events():
		if ev.Type != provider.EventRateLimitsUpdated || ev.RateLimitSnapshot == nil {
			t.Fatalf("expected EventRateLimitsUpdated, got %+v", ev)
		}
		if len(ev.RateLimitSnapshot.Windows) != 1 || ev.RateLimitSnapshot.Windows[0].Name != "five_hour" || ev.RateLimitSnapshot.Windows[0].UsedPercent != 42 {
			t.Fatalf("unexpected proactive quota window: %+v", ev.RateLimitSnapshot.Windows)
		}
	default:
		t.Fatal("expected EventRateLimitsUpdated to be emitted for allowed status")
	}

	util7d := 1.0
	sess.handleRateLimitEvent(&RateLimitEventMessage{
		Type: "rate_limit_event",
		RateLimitInfo: RateLimitInfo{
			Status:        "rejected",
			RateLimitType: "seven_day",
			Utilization:   &util7d,
			ResetsAt:      &resetEpoch,
		},
	})

	sess.mu.Lock()
	limited := turn.usageLimited
	resetAt := turn.rateLimitResetAt
	sess.mu.Unlock()
	if !limited || resetAt == nil || resetAt.Unix() != int64(resetEpoch) {
		t.Fatalf("rejected rate_limit_event must preserve usageLimited=true and rateLimitResetAt, got limited=%v resetAt=%v", limited, resetAt)
	}

	select {
	case ev := <-sess.Events():
		if ev.Type != provider.EventRateLimitsUpdated || ev.RateLimitSnapshot == nil || len(ev.RateLimitSnapshot.Windows) != 2 {
			t.Fatalf("expected merged 2-window snapshot on second rate_limit_event, got %+v", ev)
		}
	default:
		t.Fatal("expected EventRateLimitsUpdated for rejected status")
	}
}

func TestStartTurnResolvesEnvWithoutHoldingSessionLockAndHonorsCancel(t *testing.T) {
	t.Parallel()

	t.Run("interrupt and context cancel do not stall", func(t *testing.T) {
		t.Parallel()
		entered := make(chan struct{})
		adapter := NewAdapter(Config{
			InstanceID:    "claude-test",
			Binary:        "/nonexistent-claude-binary",
			Env:           []string{"API_KEY=op://Dev/Item/key"},
			FlushInterval: 5 * time.Millisecond,
			RevealSecret: func(ctx context.Context, _ string) (string, error) {
				close(entered)
				<-ctx.Done()
				return "", ctx.Err()
			},
		})
		sessHandle, err := adapter.OpenSession(context.Background(), provider.OpenSessionInput{
			ThreadID: domain.NewThreadID(),
		})
		if err != nil {
			t.Fatalf("OpenSession: %v", err)
		}
		defer sessHandle.Close(context.Background())

		turnCtx, cancelTurn := context.WithCancel(context.Background())
		defer cancelTurn()

		startErrCh := make(chan error, 1)
		go func() {
			startErrCh <- sessHandle.StartTurn(turnCtx, provider.StartTurnInput{
				ThreadID: domain.NewThreadID(),
				Message:  provider.TurnMessage{Text: "hello"},
			})
		}()

		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for RevealSecret")
		}

		interruptDone := make(chan error, 1)
		go func() {
			interruptDone <- sessHandle.InterruptTurn(context.Background(), provider.InterruptTurnInput{})
		}()
		select {
		case err := <-interruptDone:
			if err != nil {
				t.Fatalf("InterruptTurn: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("InterruptTurn stalled while StartTurn was resolving env")
		}

		cancelTurn()
		select {
		case err := <-startErrCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled from StartTurn, got %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("StartTurn did not honor caller context cancellation during env resolution")
		}
	})

	t.Run("close does not stall and prevents launch after reveal unblocks", func(t *testing.T) {
		t.Parallel()
		entered := make(chan struct{})
		release := make(chan struct{})
		adapter := NewAdapter(Config{
			InstanceID:    "claude-test",
			Binary:        "/nonexistent-claude-binary",
			Env:           []string{"API_KEY=op://Dev/Item/key"},
			FlushInterval: 5 * time.Millisecond,
			RevealSecret: func(ctx context.Context, _ string) (string, error) {
				close(entered)
				select {
				case <-release:
					return "resolved-key", nil
				case <-ctx.Done():
					return "", ctx.Err()
				}
			},
		})
		sessHandle, err := adapter.OpenSession(context.Background(), provider.OpenSessionInput{
			ThreadID: domain.NewThreadID(),
		})
		if err != nil {
			t.Fatalf("OpenSession: %v", err)
		}

		startErrCh := make(chan error, 1)
		go func() {
			startErrCh <- sessHandle.StartTurn(context.Background(), provider.StartTurnInput{
				ThreadID: domain.NewThreadID(),
				Message:  provider.TurnMessage{Text: "hello"},
			})
		}()

		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for RevealSecret")
		}

		closeDone := make(chan error, 1)
		go func() {
			closeDone <- sessHandle.Close(context.Background())
		}()
		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("Close: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("Close stalled while StartTurn was resolving env")
		}

		close(release)
		select {
		case err := <-startErrCh:
			if !errors.Is(err, provider.ErrSessionStopped) {
				t.Fatalf("expected ErrSessionStopped after Close, got %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("StartTurn did not return after RevealSecret unblocked")
		}
	})
}

func TestPrepareCompactionForksAndCompactsOffTurn(t *testing.T) {
	t.Parallel()
	adapter := newFakeClaudeAdapter(t, "echo_args")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	threadID := domain.NewThreadID()
	policy := provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: t.TempDir()}
	srcPT := domain.ProviderThread{
		ID:                 domain.NewProviderThreadID(),
		Driver:             domain.DriverClaude,
		ProviderInstanceID: adapter.InstanceID(),
		NativeThreadRef: &domain.ProviderRef{
			Driver:   domain.DriverClaude,
			NativeID: "sess_live_source",
			Strength: domain.NativeRefStrong,
		},
	}

	prepared, err := adapter.PrepareCompaction(ctx, provider.PrepareCompactionInput{
		ThreadID:             threadID,
		SourceProviderThread: srcPT,
		ModelSelection:       domain.ModelSelection{InstanceID: adapter.InstanceID()},
		RuntimePolicy:        policy,
	})
	if err != nil {
		t.Fatalf("PrepareCompaction: %v", err)
	}
	if !strings.Contains(prepared.Summary, "--resume sess_live_source") || !strings.Contains(prepared.Summary, "--fork-session") {
		t.Fatalf("expected --resume sess_live_source --fork-session, got %q", prepared.Summary)
	}
	if prepared.ProviderThread.NativeThreadRef == nil || prepared.ProviderThread.NativeThreadRef.NativeID != "sess_args" {
		t.Fatalf("expected distinct forked native session ID sess_args, got %+v", prepared.ProviderThread.NativeThreadRef)
	}
	if prepared.ProviderThread.ForkedFrom == nil || prepared.ProviderThread.ForkedFrom.ProviderThreadID != srcPT.ID {
		t.Fatalf("expected ForkedFrom=%s, got %+v", srcPT.ID, prepared.ProviderThread.ForkedFrom)
	}

	sameIDSource := srcPT
	sameIDSource.NativeThreadRef = &domain.ProviderRef{
		Driver:   domain.DriverClaude,
		NativeID: "sess_args",
		Strength: domain.NativeRefStrong,
	}
	if _, err := adapter.PrepareCompaction(ctx, provider.PrepareCompactionInput{
		ThreadID:             threadID,
		SourceProviderThread: sameIDSource,
		ModelSelection:       domain.ModelSelection{InstanceID: adapter.InstanceID()},
		RuntimePolicy:        policy,
	}); err == nil {
		t.Fatal("expected PrepareCompaction to fail when forked session ID matches source session ID")
	}
}

func TestClaudeOpenSessionGatesIncompatibleCLIVersions(t *testing.T) {
	t.Parallel()

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	for _, tc := range []struct {
		name    string
		version string
		wantErr bool
	}{
		{name: "unsupported version fails fast", version: "0.5.0 (Claude Code)", wantErr: true},
		{name: "broken version fails fast", version: "2.0.0 (Claude Code)", wantErr: true},
		{name: "graceful version allowed", version: "1.5.0 (Claude Code)", wantErr: false},
		{name: "supported version allowed", version: "2.1.305 (Claude Code)", wantErr: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			adapter := NewAdapter(Config{
				Binary:    exe,
				ExtraArgs: []string{"-test.run=TestHelperProcess", "--"},
				Env:       append(os.Environ(), "GO_WANT_CLAUDE_HELPER=1", "XOCODE_CLAUDE_FAKE_VERSION="+tc.version),
			})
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
				if !strings.Contains(openErr.Error(), "xocode provider upgrade claude") {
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
