package antigravity

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/acp"
	_ "modernc.org/sqlite"
)

func TestMain(m *testing.M) {
	if os.Getenv("FAKE_AGY_HELPER") == "1" {
		runFakeAgyHelper()
		return
	}
	os.Exit(m.Run())
}

type fakeAgyRecord struct {
	Args         []string          `json:"args"`
	Env          map[string]string `json:"env"`
	Methods      []string          `json:"methods"`
	Initialize   json.RawMessage   `json:"initialize,omitempty"`
	Authenticate json.RawMessage   `json:"authenticate,omitempty"`
	SessionNew   json.RawMessage   `json:"sessionNew,omitempty"`
	SessionRes   json.RawMessage   `json:"sessionResume,omitempty"`
	SetModes     []string          `json:"setModes,omitempty"`
	SetModels    []string          `json:"setModels,omitempty"`
	ConfigOpts   []json.RawMessage `json:"configOpts,omitempty"`
	Prompts      []json.RawMessage `json:"prompts,omitempty"`
	Cancels      int               `json:"cancels"`
	PermResps    []json.RawMessage `json:"permResps,omitempty"`
	ElicResps    []json.RawMessage `json:"elicResps,omitempty"`
	LogoutCalled bool              `json:"logoutCalled"`
	LoginCode    string            `json:"loginCode,omitempty"`
}

func runFakeAgyHelper() {
	recordPath := os.Getenv("FAKE_AGY_RECORD")
	scenario := os.Getenv("FAKE_AGY_SCENARIO")
	agentVersion := os.Getenv("FAKE_AGY_VERSION")
	if agentVersion == "" {
		agentVersion = "1.5.12"
	}
	agentName := os.Getenv("FAKE_AGY_AGENT_NAME")
	if agentName == "" {
		agentName = ExpectedAgentName
	}

	rec := fakeAgyRecord{
		Args: append([]string(nil), os.Args...),
		Env:  currentProcessEnv(),
	}
	saveRecord := func() {
		if recordPath == "" {
			return
		}
		b, _ := json.Marshal(rec)
		_ = os.WriteFile(recordPath, b, 0o600)
	}
	defer saveRecord()

	if slices.Contains(os.Args[1:], "--login") {
		fmt.Println("https://accounts.google.com/o/oauth2/auth?client_id=test&redirect_uri=https%3A%2F%2Fantigravity.google%2Foauth-callback&response_type=code&state=state-123")
		reader := bufio.NewReader(os.Stdin)
		line, _ := reader.ReadString('\n')
		rec.LoginCode = strings.TrimSpace(line)
		saveRecord()
		if rec.LoginCode == "" {
			os.Exit(1)
		}
		os.Exit(0)
	}

	if sentinel := os.Getenv("FAKE_AGY_TOUCH"); sentinel != "" {
		_ = os.WriteFile(sentinel, []byte("spawned"), 0o600)
	}

	reader := bufio.NewReader(os.Stdin)
	writeMsg := func(msg map[string]any) {
		b, _ := json.Marshal(msg)
		_, _ = os.Stdout.Write(append(b, '\n'))
	}
	readMsg := func() (map[string]any, bool) {
		line, err := reader.ReadBytes('\n')
		if err != nil && len(line) == 0 {
			return nil, false
		}
		var m map[string]any
		if err := json.Unmarshal(line, &m); err != nil {
			return nil, false
		}
		return m, true
	}

	var nextServerID int64 = 100
	callClient := func(method string, params any) json.RawMessage {
		id := nextServerID
		nextServerID++
		writeMsg(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  method,
			"params":  params,
		})
		for {
			resp, ok := readMsg()
			if !ok {
				return nil
			}
			if respID, hasID := resp["id"].(float64); hasID && int64(respID) == id {
				if result, exists := resp["result"]; exists {
					b, _ := json.Marshal(result)
					return b
				}
				if errObj, exists := resp["error"]; exists {
					b, _ := json.Marshal(errObj)
					return b
				}
				return nil
			}
		}
	}

	sessionID := os.Getenv("FAKE_AGY_SESSION_ID")
	if sessionID == "" {
		sessionID = "sess-antigravity-1"
	}

	for {
		msg, ok := readMsg()
		if !ok {
			return
		}
		method, _ := msg["method"].(string)
		id := msg["id"]
		rawParams, _ := json.Marshal(msg["params"])
		if method != "" {
			rec.Methods = append(rec.Methods, method)
		}

		switch method {
		case acp.MethodInitialize:
			rec.Initialize = rawParams
			if scenario == "stdout_auth_prefix" {
				_, _ = fmt.Fprintln(os.Stdout, AuthStdoutPrefix+"https://accounts.google.com/o/oauth2/v2/auth?response_type=code&redirect_uri=http%3A%2F%2F127.0.0.1%3A51234%2F&state=s1")
				return
			}
			hasLogout := os.Getenv("FAKE_AGY_NO_LOGOUT") != "1"
			authMethods := []map[string]any{{"id": "oauth-personal", "name": "Log in with Google"}}
			if os.Getenv("FAKE_AGY_NO_OAUTH") == "1" {
				authMethods = []map[string]any{{"id": "other-method", "name": "Other"}}
			}
			caps := map[string]any{
				"loadSession":         os.Getenv("FAKE_AGY_NO_LOAD") != "1",
				"promptCapabilities":  map[string]any{"image": true, "audio": true, "embeddedContext": true},
				"mcpCapabilities":     map[string]any{"http": true},
				"sessionCapabilities": map[string]any{"resume": map[string]any{}, "list": map[string]any{}},
			}
			if os.Getenv("FAKE_AGY_LOGOUT_FALSE") == "1" {
				caps["auth"] = map[string]any{"logout": false}
			} else if hasLogout {
				caps["auth"] = map[string]any{"logout": true}
			}
			if os.Getenv("FAKE_AGY_SYSTEM_PROMPT_APPEND") == "1" {
				caps["_meta"] = map[string]any{
					"antigravity": map[string]any{
						"systemPrompt": map[string]any{"append": true},
					},
				}
			}
			writeMsg(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"protocolVersion":   1,
					"agentInfo":         map[string]any{"name": agentName, "version": agentVersion},
					"agentCapabilities": caps,
					"authMethods":       authMethods,
				},
			})

		case acp.MethodAuthenticate:
			rec.Authenticate = rawParams
			if scenario == "auth_required_32000" {
				writeMsg(map[string]any{
					"jsonrpc": "2.0",
					"id":      id,
					"error":   map[string]any{"code": -32000, "message": "Authentication required"},
				})
				continue
			}
			if scenario == "auth_required_no_browser" {
				writeMsg(map[string]any{
					"jsonrpc": "2.0",
					"id":      id,
					"error":   map[string]any{"code": -32603, "message": "No browser is available here to complete sign-in"},
				})
				continue
			}
			writeMsg(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{}})

		case acp.MethodLogoutV1:
			rec.LogoutCalled = true
			writeMsg(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{}})

		case acp.MethodSessionNew:
			rec.SessionNew = rawParams
			modes := []map[string]any{{"id": "default", "name": "Default"}}
			if os.Getenv("FAKE_AGY_ADVERTISE_AUTO") == "1" {
				modes = append(modes, map[string]any{"id": "auto", "name": "Auto"})
			}
			writeMsg(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"sessionId": sessionID,
					"modes": map[string]any{
						"currentModeId":  "default",
						"availableModes": modes,
					},
					"configOptions": []map[string]any{
						{
							"id":           "model",
							"type":         "select",
							"name":         "Model",
							"category":     "model",
							"currentValue": "gemini-4-carbon",
							"options": []map[string]any{
								{"value": "gemini-4-carbon", "name": "Gemini 4 Carbon"},
								{"value": "gemini-3.8-flash", "name": "Gemini 3.8 Flash"},
							},
						},
						{
							"id":           "thinking",
							"type":         "select",
							"name":         "Thinking",
							"category":     "thought_level",
							"currentValue": "medium",
							"options": []map[string]any{
								{"value": "low", "name": "Low"},
								{"value": "medium", "name": "Medium"},
								{"value": "high", "name": "High"},
							},
						},
					},
				},
			})

		case acp.MethodSessionResume:
			rec.SessionRes = rawParams
			writeMsg(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"modes": map[string]any{
						"currentModeId":  "default",
						"availableModes": []map[string]any{{"id": "default", "name": "Default"}},
					},
				},
			})

		case acp.MethodSessionSetMode:
			var p struct {
				ModeID string `json:"modeId"`
			}
			_ = json.Unmarshal(rawParams, &p)
			rec.SetModes = append(rec.SetModes, p.ModeID)
			writeMsg(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{}})

		case acp.MethodSessionSetModel:
			var p struct {
				ModelID string `json:"modelId"`
			}
			_ = json.Unmarshal(rawParams, &p)
			rec.SetModels = append(rec.SetModels, p.ModelID)
			writeMsg(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{}})

		case acp.MethodSessionSetConfigOption:
			rec.ConfigOpts = append(rec.ConfigOpts, rawParams)
			writeMsg(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{}})

		case acp.MethodSessionCancel:
			rec.Cancels++

		case acp.MethodSessionPrompt:
			rec.Prompts = append(rec.Prompts, rawParams)
			switch scenario {
			case "steer":
				if len(rec.Prompts) == 1 {
					// Hold first prompt until steer prompt arrives.
					firstID := id
					writeMsg(map[string]any{
						"jsonrpc": "2.0",
						"method":  acp.MethodSessionUpdate,
						"params": map[string]any{
							"sessionId": sessionID,
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]any{"type": "text", "text": "working..."},
							},
						},
					})
					nextMsg, ok := readMsg()
					if ok {
						nm, _ := nextMsg["method"].(string)
						if nm != "" {
							rec.Methods = append(rec.Methods, nm)
						}
						if nm == acp.MethodSessionPrompt {
							np, _ := json.Marshal(nextMsg["params"])
							rec.Prompts = append(rec.Prompts, np)
							writeMsg(map[string]any{
								"jsonrpc": "2.0",
								"id":      firstID,
								"result": map[string]any{
									"stopReason": "end_turn",
									"usage":      map[string]any{"totalTokens": 10, "inputTokens": 6, "outputTokens": 4},
								},
							})
							writeMsg(map[string]any{
								"jsonrpc": "2.0",
								"id":      nextMsg["id"],
								"result": map[string]any{
									"stopReason": "end_turn",
									"usage":      map[string]any{"totalTokens": 15, "inputTokens": 10, "outputTokens": 5},
								},
							})
							saveRecord()
							continue
						}
					}
				}

			case "interaction_and_updates":
				// 1. Send update_steps tool call -> rewritten to plan update; follow-up dropped.
				writeMsg(map[string]any{
					"jsonrpc": "2.0",
					"method":  acp.MethodSessionUpdate,
					"params": map[string]any{
						"sessionId": sessionID,
						"update": map[string]any{
							"sessionUpdate": "tool_call",
							"toolCallId":    "tc-steps-1",
							"title":         "Run update_steps",
							"kind":          "other",
							"status":        "in_progress",
							"rawInput": map[string]any{
								"steps": []map[string]any{
									{"title": "Read code", "status": "done"},
									{"title": "Write tests", "status": "in_progress"},
								},
							},
						},
					},
				})
				writeMsg(map[string]any{
					"jsonrpc": "2.0",
					"method":  acp.MethodSessionUpdate,
					"params": map[string]any{
						"sessionId": sessionID,
						"update": map[string]any{
							"sessionUpdate": "tool_call_update",
							"toolCallId":    "tc-steps-1",
							"status":        "completed",
						},
					},
				})
				// 2. Ask interaction_* single-choice question.
				permResp := callClient(acp.MethodSessionRequestPermission, map[string]any{
					"sessionId": sessionID,
					"toolCall": map[string]any{
						"toolCallId": "interaction_42",
						"title":      "Which framework?",
						"kind":       "other",
					},
					"options": []map[string]any{
						{"optionId": "opt-a", "name": "Go stdlib", "kind": "allow_once"},
						{"optionId": "opt-b", "name": "Custom", "kind": "allow_once"},
					},
				})
				rec.PermResps = append(rec.PermResps, permResp)
				// 3. Ask ask_question elicitation with q1, q10, q2 + q2_other.
				elicResp := callClient(acp.MethodSessionElicitation, map[string]any{
					"sessionId":     sessionID,
					"elicitationId": "elic-1",
					"mode":          "form",
					"message":       "3 questions",
					"requestedSchema": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"q1":       map[string]any{"type": "string", "title": "First question", "enum": []string{"yes", "no"}},
							"q10":      map[string]any{"type": "string", "title": "Tenth question"},
							"q2":       map[string]any{"type": "array", "title": "Second question", "items": map[string]any{"type": "string", "enum": []string{"alpha", "beta"}}},
							"q2_other": map[string]any{"type": "string", "title": "Other"},
						},
						"required": []string{"q1"},
					},
				})
				rec.ElicResps = append(rec.ElicResps, elicResp)
				// 4. Ask approval with agy.security.warning.
				warnResp := callClient(acp.MethodSessionRequestPermission, map[string]any{
					"sessionId": sessionID,
					"toolCall": map[string]any{
						"toolCallId": "tc-cmd-1",
						"title":      "Run rm -rf build",
						"kind":       "execute",
					},
					"options": []map[string]any{
						{"optionId": "once", "name": "Allow once", "kind": "allow_once"},
						{
							"optionId": "always",
							"name":     "Allow always",
							"kind":     "allow_always",
							"_meta": map[string]any{
								"agy.security.warning": map[string]any{
									"title":   "Shell warning",
									"message": "Allows arbitrary shell commands for this thread",
								},
							},
						},
						{"optionId": "deny", "name": "Reject", "kind": "reject_once"},
					},
				})
				rec.PermResps = append(rec.PermResps, warnResp)

			case "sqlite_broken_signature":
				// Write step_type=17 INVALID_THINKING_SIGNATURE into conversation DB and still reply end_turn.
				geminiHome := os.Getenv("GEMINI_HOME")
				convDir := filepath.Join(geminiHome, AppDataDirName, "conversations")
				_ = os.MkdirAll(convDir, 0o700)
				dbPath := filepath.Join(convDir, sessionID+".db")
				if err := writeTestStepDB(dbPath, []testStepRow{
					{idx: 1, stepType: 15, status: 3, payload: []byte("planner")},
					{idx: 2, stepType: 17, status: 3, payload: []byte("Error 400, Message: messages.1.content.0.thinking.signature: Field required, Status: INVALID_ARGUMENT")},
				}); err != nil {
					fmt.Fprintln(os.Stderr, err)
				}
			}

			writeMsg(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result":  map[string]any{"stopReason": "end_turn"},
			})
		}
		saveRecord()
	}
}

type testStepRow struct {
	idx      int
	stepType int
	status   int
	payload  []byte
}

func writeTestStepDB(dbPath string, rows []testStepRow) error {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS steps (idx INTEGER PRIMARY KEY, step_type INTEGER, status INTEGER, step_payload BLOB)`)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if _, err := db.Exec(`INSERT OR REPLACE INTO steps(idx, step_type, status, step_payload) VALUES (?, ?, ?, ?)`, r.idx, r.stepType, r.status, r.payload); err != nil {
			return err
		}
	}
	return nil
}

func fakeAgyBinary(t *testing.T, name string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	dir := t.TempDir()
	link := filepath.Join(dir, name)
	if err := os.Symlink(exe, link); err != nil {
		t.Fatalf("symlink fake agy: %v", err)
	}
	return link
}

func waitForEvent(t *testing.T, ch <-chan provider.ProviderEvent, match func(provider.ProviderEvent) bool) provider.ProviderEvent {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatalf("events channel closed before matching event arrived")
			}
			if match(ev) {
				return ev
			}
		case <-timeout:
			t.Fatalf("timed out waiting for provider event")
		}
	}
}

func TestProbeNeverSpawnsAndBinaryResolution(t *testing.T) {
	t.Parallel()

	sentinel := filepath.Join(t.TempDir(), "should-not-exist")
	agyBin := fakeAgyBinary(t, "agy")
	stateDir := t.TempDir()

	adapter := NewAdapter(Config{
		BinaryPath: agyBin,
		StateDir:   stateDir,
		Env: map[string]string{
			"FAKE_AGY_HELPER": "1",
			"FAKE_AGY_TOUCH":  sentinel,
		},
	})

	if !adapter.ChecksVersionAtHandshake() {
		t.Fatalf("expected ChecksVersionAtHandshake() == true")
	}

	probe := adapter.Probe(context.Background())
	if !probe.Installed || !probe.Available {
		t.Fatalf("expected installed & available probe, got %+v", probe)
	}
	if probe.ExecutablePath != agyBin {
		t.Fatalf("expected executable %q, got %q", agyBin, probe.ExecutablePath)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("anti-ban violation: Probe spawned agy binary!")
	}

	// Non-agy binary name must be rejected.
	badBin := fakeAgyBinary(t, "not-antigravity")
	badAdapter := NewAdapter(Config{BinaryPath: badBin, StateDir: stateDir})
	badProbe := badAdapter.Probe(context.Background())
	if badProbe.Installed || badProbe.Available {
		t.Fatalf("expected non-agy binary to be rejected, got %+v", badProbe)
	}

	// Managed install takes precedence over PATH when binaryPath is empty.
	managedState := t.TempDir()
	nodePlat := goToNodePlatform("linux")
	nodeArch := goToNodeArch("amd64")
	managedVerDir := filepath.Join(managedState, "tools", "antigravity-acp", nodePlat+"-"+nodeArch, "versions", "rel-1512")
	if err := os.MkdirAll(managedVerDir, 0o755); err != nil {
		t.Fatal(err)
	}
	managedBin := filepath.Join(managedVerDir, "antigravity")
	if err := os.WriteFile(managedBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	activeJSON := `{"releaseId":"rel-1512","version":"1.5.12"}`
	if err := os.WriteFile(filepath.Join(managedState, "tools", "antigravity-acp", nodePlat+"-"+nodeArch, "active.json"), []byte(activeJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	resolved, err := ResolveExecutable("", managedState, map[string]string{"PATH": filepath.Dir(agyBin)}, "linux", "amd64")
	if err != nil {
		t.Fatalf("ResolveExecutable managed: %v", err)
	}
	if resolved.Source != SourceManaged || resolved.Version != "1.5.12" || resolved.ExecutablePath != managedBin {
		t.Fatalf("unexpected managed resolution: %+v", resolved)
	}

	// PATH resolution fallback works for both agy and antigravity.
	pathResolved, err := ResolveExecutable("", t.TempDir(), map[string]string{"PATH": filepath.Dir(agyBin)}, "linux", "amd64")
	if err != nil || pathResolved.Source != SourcePath || pathResolved.ExecutablePath != agyBin {
		t.Fatalf("unexpected PATH resolution: %+v, err=%v", pathResolved, err)
	}

	// Filename regex check.
	for _, valid := range []string{"agy", "antigravity", "/usr/bin/agy", `C:\bin\AGY.EXE`, "agy.cmd", "Antigravity.BAT"} {
		if !IsAntigravityCLI(valid) {
			t.Fatalf("expected %q to match CLI pattern", valid)
		}
	}
	for _, invalid := range []string{"agy2", "antigravity-ide", "python3", "claude"} {
		if IsAntigravityCLI(invalid) {
			t.Fatalf("expected %q NOT to match CLI pattern", invalid)
		}
	}
}

func TestVersionGateAndHandshakeValidation(t *testing.T) {
	t.Parallel()

	agyBin := fakeAgyBinary(t, "agy")
	for _, tc := range []struct {
		name      string
		version   string
		agentName string
		noOAuth   bool
		wantErr   bool
	}{
		{name: "refuse 1.5.0 allowlist era", version: "1.5.0", wantErr: true},
		{name: "refuse 1.4.5 broken", version: "1.4.5", wantErr: true},
		{name: "refuse wrong agent name", version: "1.5.12", agentName: "Spoofed Server", wantErr: true},
		{name: "refuse missing oauth-personal", version: "1.5.12", noOAuth: true, wantErr: true},
		{name: "accept 1.5.1 open model access", version: "1.5.1", wantErr: false},
		{name: "accept 1.5.12 recommended", version: "1.5.12", wantErr: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			env := map[string]string{
				"FAKE_AGY_HELPER":  "1",
				"FAKE_AGY_VERSION": tc.version,
			}
			if tc.agentName != "" {
				env["FAKE_AGY_AGENT_NAME"] = tc.agentName
			}
			if tc.noOAuth {
				env["FAKE_AGY_NO_OAUTH"] = "1"
			}
			adapter := NewAdapter(Config{
				BinaryPath: agyBin,
				StateDir:   stateDir,
				UserHome:   t.TempDir(),
				Env:        env,
			})
			sess, err := adapter.OpenSession(context.Background(), provider.OpenSessionInput{
				ThreadID: domain.NewThreadID(),
				RuntimePolicy: provider.RuntimePolicy{
					RuntimeMode: domain.RuntimeModeApprovalRequired,
					Cwd:         t.TempDir(),
				},
			})
			if tc.wantErr {
				if err == nil {
					_ = sess.Close(context.Background())
					t.Fatalf("expected handshake rejection for %s, got nil", tc.name)
				}
				if tc.version == "1.5.0" || tc.version == "1.4.5" {
					// Probe must remember rejected external version without spawning.
					p := adapter.Probe(context.Background())
					if p.Available {
						t.Fatalf("expected probe to remember rejected version %s as unavailable", tc.version)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected OpenSession error: %v", err)
			}
			defer func() { _ = sess.Close(context.Background()) }()
			if !sess.ProviderSession().Capabilities.Turns.SupportsActiveSteering {
				t.Fatalf("expected SupportsActiveSteering == true for %s", tc.version)
			}
		})
	}

	// Raw initialize validation strictly checks auth.logout.
	validRaw := json.RawMessage(`{
		"protocolVersion": 1,
		"agentInfo": {"name": "Antigravity ACP Server", "version": "1.5.12"},
		"agentCapabilities": {"loadSession": true, "sessionCapabilities": {"resume": {}}, "auth": {"logout": true}},
		"authMethods": [{"id": "oauth-personal", "name": "Google"}]
	}`)
	if err := ValidateRawInitialize(validRaw, "1.5.12"); err != nil {
		t.Fatalf("expected valid raw initialize, got %v", err)
	}
	noLogoutRaw := json.RawMessage(`{
		"protocolVersion": 1,
		"agentInfo": {"name": "Antigravity ACP Server", "version": "1.5.12"},
		"agentCapabilities": {"loadSession": true, "sessionCapabilities": {"resume": {}}},
		"authMethods": [{"id": "oauth-personal", "name": "Google"}]
	}`)
	if err := ValidateRawInitialize(noLogoutRaw, "1.5.12"); err == nil {
		t.Fatalf("expected missing auth.logout to fail ValidateRawInitialize")
	}
}

func TestSpawnArgsProfileSymlinksAndEnvScrubbing(t *testing.T) {
	t.Parallel()

	agyBin := fakeAgyBinary(t, "agy")
	stateDir := t.TempDir()
	userHome := t.TempDir()
	cwd := t.TempDir()
	recordPath := filepath.Join(t.TempDir(), "record.json")

	// Populate ~/.gemini skills and rules to verify symlinking into isolated GEMINI_HOME.
	userGemini := filepath.Join(userHome, ".gemini")
	if err := os.MkdirAll(filepath.Join(userGemini, "config", "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(userGemini, "antigravity-cli", "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"AGENTS.md", "GEMINI.md", filepath.Join("config", "skills.json")} {
		if err := os.WriteFile(filepath.Join(userGemini, f), []byte("rule"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Inject all 18 scrubbed env vars (including mixed case) to verify every single one is scrubbed.
	polluted := map[string]string{
		"FAKE_AGY_HELPER":                "1",
		"FAKE_AGY_RECORD":                recordPath,
		"FAKE_AGY_SYSTEM_PROMPT_APPEND":  "1",
		"gemini_api_key":                 "leaked-gemini",
		"GOOGLE_API_KEY":                 "leaked-google",
		"GOOGLE_APPLICATION_CREDENTIALS": "/tmp/leaked.json",
		"GOOGLE_CLOUD_PROJECT":           "leaked-proj",
		"GOOGLE_CLOUD_LOCATION":          "us-central1",
		"GOOGLE_CLOUD_QUOTA_PROJECT":     "leaked-quota",
		"GOOGLE_GENAI_USE_VERTEXAI":      "1",
		"GCLOUD_PROJECT":                 "leaked-gcloud",
		"CLOUDSDK_CORE_PROJECT":          "leaked-cloudsdk",
		"AGY_ACP_CCPA_PROJECT":           "leaked-ccpa",
		"AGY_ACP_ENABLE_OAUTH":           "1",
		"GEMINI_HOME":                    "/tmp/leaked-home",
		"AGY_ACP_FORCE_FILE_STORAGE":     "0",
		"AGY_CLI_DISABLE_AUTO_UPDATE":    "1",
		"BROWSER":                        "/usr/bin/firefox",
		"PYTHONUNBUFFERED":               "0",
		"ELECTRON_RUN_AS_NODE":           "0",
		"CHROME_CRASHPAD_PIPE_NAME":      "/tmp/crashpad",
		"SSH_CONNECTION":                 "",
		"KEEP_CUSTOM_VAR":                "preserved",
	}

	instID := domain.ProviderInstanceID("antigravity-test")
	adapter := NewAdapter(Config{
		InstanceID:         instID,
		BinaryPath:         agyBin,
		StateDir:           stateDir,
		UserHome:           userHome,
		Auth:               AuthConfig{AuthMethod: AuthMethodOAuthPersonal},
		Env:                polluted,
		SystemPromptAppend: "Link PRs carefully.",
	})

	sess, err := adapter.OpenSession(context.Background(), provider.OpenSessionInput{
		ThreadID: domain.NewThreadID(),
		RuntimePolicy: provider.RuntimePolicy{
			RuntimeMode: domain.RuntimeModeFullAccess,
			Cwd:         cwd,
		},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}

	pt, err := sess.EnsureThread(context.Background(), provider.EnsureThreadInput{
		ThreadID:       domain.NewThreadID(),
		ModelSelection: domain.ModelSelection{Model: DefaultModelSentinel},
		RuntimePolicy:  provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, Cwd: cwd},
		Tools:          &provider.ToolServer{URL: "http://127.0.0.1:9999/mcp", Token: "tok-1"},
	})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}

	// Resume on a new session to verify session/resume is called (not session/load).
	if _, err := sess.ResumeThread(context.Background(), provider.ResumeThreadInput{
		ProviderThread: pt,
		ModelSelection: &domain.ModelSelection{Model: DefaultModelSentinel},
	}); err != nil {
		t.Fatalf("ResumeThread: %v", err)
	}

	_ = sess.Close(context.Background())

	rawRec, err := os.ReadFile(recordPath)
	if err != nil {
		t.Fatalf("read record: %v", err)
	}
	var rec fakeAgyRecord
	if err := json.Unmarshal(rawRec, &rec); err != nil {
		t.Fatalf("unmarshal record: %v", err)
	}

	expectedDirs := ResolveInstanceDirectories(stateDir, instID)
	expectedArgs := []string{"acp", "--gemini-dir", expectedDirs.Profile, "--app-data-dir", "antigravity-acp"}
	if !slices.Equal(rec.Args[1:], expectedArgs) {
		t.Fatalf("argv mismatch:\n got: %v\nwant: %v", rec.Args[1:], expectedArgs)
	}

	// Verify 0700 permissions on profile and app-data dirs.
	for _, dir := range []string{expectedDirs.Profile, filepath.Join(expectedDirs.Profile, AppDataDirName)} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat %s: %v", dir, err)
		}
		if info.Mode().Perm() != 0o700 {
			t.Fatalf("expected 0700 on %s, got %o", dir, info.Mode().Perm())
		}
	}

	// Verify settings.json contents (no secrets).
	settingsBytes, err := os.ReadFile(filepath.Join(expectedDirs.Profile, AppDataDirName, "settings.json"))
	if err != nil {
		t.Fatalf("read settings.json: %v", err)
	}
	if strings.TrimSpace(string(settingsBytes)) != `{"auth":{"type":"oauth-personal"}}` {
		t.Fatalf("unexpected settings.json: %s", string(settingsBytes))
	}

	// Verify global skills and rules symlinks.
	for _, rel := range []string{
		filepath.Join("config", "skills"),
		filepath.Join("antigravity-cli", "skills"),
		"AGENTS.md",
		"GEMINI.md",
		filepath.Join("config", "skills.json"),
	} {
		target, err := os.Readlink(filepath.Join(expectedDirs.Profile, rel))
		if err != nil {
			t.Fatalf("expected symlink at %s: %v", rel, err)
		}
		want := filepath.Join(userGemini, rel)
		if target != want {
			t.Fatalf("symlink %s -> %q, want %q", rel, target, want)
		}
	}

	// Verify scrubbed & explicitly set env vars.
	for _, mustBeAbsent := range []string{
		"GEMINI_API_KEY", "gemini_api_key", "GOOGLE_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS",
		"GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_LOCATION", "GOOGLE_CLOUD_QUOTA_PROJECT",
		"GOOGLE_GENAI_USE_VERTEXAI", "GCLOUD_PROJECT", "CLOUDSDK_CORE_PROJECT",
		"AGY_ACP_CCPA_PROJECT", "AGY_ACP_ENABLE_OAUTH", "CHROME_CRASHPAD_PIPE_NAME",
	} {
		if _, exists := rec.Env[mustBeAbsent]; exists {
			t.Fatalf("env var %s should have been scrubbed", mustBeAbsent)
		}
	}
	if rec.Env["GEMINI_HOME"] != expectedDirs.Profile {
		t.Fatalf("GEMINI_HOME = %q, want %q", rec.Env["GEMINI_HOME"], expectedDirs.Profile)
	}
	if rec.Env["AGY_ACP_FORCE_FILE_STORAGE"] != "1" {
		t.Fatalf("AGY_ACP_FORCE_FILE_STORAGE = %q", rec.Env["AGY_ACP_FORCE_FILE_STORAGE"])
	}
	if rec.Env["AGY_CLI_DISABLE_AUTO_UPDATE"] != "true" {
		t.Fatalf("AGY_CLI_DISABLE_AUTO_UPDATE = %q, want \"true\"", rec.Env["AGY_CLI_DISABLE_AUTO_UPDATE"])
	}
	if rec.Env["SSH_CONNECTION"] != defaultSSHConnection {
		t.Fatalf("SSH_CONNECTION = %q, want %q", rec.Env["SSH_CONNECTION"], defaultSSHConnection)
	}
	if rec.Env["PYTHONUNBUFFERED"] != "1" || rec.Env["ELECTRON_RUN_AS_NODE"] != "1" {
		t.Fatalf("expected PYTHONUNBUFFERED=1 and ELECTRON_RUN_AS_NODE=1")
	}
	if !strings.Contains(rec.Env["BROWSER"], "t3-browser-helper.sh") {
		t.Fatalf("unexpected BROWSER = %q", rec.Env["BROWSER"])
	}
	if rec.Env["KEEP_CUSTOM_VAR"] != "preserved" {
		t.Fatalf("expected non-scrubbed var preserved")
	}

	// Verify literal t3code clientInfo and writeTextFile: false on wire.
	var initReq map[string]any
	if err := json.Unmarshal(rec.Initialize, &initReq); err != nil {
		t.Fatalf("unmarshal initialize: %v", err)
	}
	ci, _ := initReq["clientInfo"].(map[string]any)
	if ci["name"] != "t3-code" || ci["title"] != "T3 Code" || ci["version"] != DefaultClientVersion {
		t.Fatalf("unexpected clientInfo on wire: %+v", ci)
	}
	cc, _ := initReq["clientCapabilities"].(map[string]any)
	fsCaps, _ := cc["fs"].(map[string]any)
	if fsCaps["readTextFile"] != true {
		t.Fatalf("expected fs.readTextFile == true, got %+v", fsCaps)
	}
	if writeFlag, ok := fsCaps["writeTextFile"].(bool); ok && writeFlag {
		t.Fatalf("CRITICAL violation: fs.writeTextFile must NEVER be advertised as true")
	}
	if termFlag, ok := cc["terminal"].(bool); ok && termFlag {
		t.Fatalf("expected terminal == false")
	}

	// Verify authenticate was sent eagerly BEFORE session/new.
	authIdx := slices.Index(rec.Methods, acp.MethodAuthenticate)
	newIdx := slices.Index(rec.Methods, acp.MethodSessionNew)
	if authIdx < 0 || newIdx < 0 || authIdx > newIdx {
		t.Fatalf("expected eager authenticate before session/new, methods=%v", rec.Methods)
	}

	// Verify systemPrompt.append meta and MCP server name "t3-code".
	var newReq map[string]any
	if err := json.Unmarshal(rec.SessionNew, &newReq); err != nil {
		t.Fatal(err)
	}
	meta, _ := newReq["_meta"].(map[string]any)
	agMeta, _ := meta["antigravity"].(map[string]any)
	spMeta, _ := agMeta["systemPrompt"].(map[string]any)
	if spMeta["append"] != "Link PRs carefully." {
		t.Fatalf("expected _meta.antigravity.systemPrompt.append, got %+v", meta)
	}
	mcps, _ := newReq["mcpServers"].([]any)
	if len(mcps) != 1 || mcps[0].(map[string]any)["name"] != "t3-code" {
		t.Fatalf("expected MCP server named t3-code, got %+v", mcps)
	}

	// Verify sentinel "antigravity-default" was NEVER sent to ACP.
	if len(rec.SetModels) != 0 || len(rec.ConfigOpts) != 0 {
		t.Fatalf("sentinel antigravity-default must NEVER be sent to ACP: models=%v opts=%v", rec.SetModels, rec.ConfigOpts)
	}

	// Verify full-access did NOT send "yolo" on wire.
	for _, m := range rec.SetModes {
		if m == "yolo" || m == "auto_edit" {
			t.Fatalf("wire mode %q must never be sent to agy", m)
		}
	}
}

func TestAPIKeyEnvAndNoSecretsInSettings(t *testing.T) {
	t.Parallel()

	profile := Profile{
		Platform:       "linux",
		GeminiHome:     "/tmp/profile",
		ACPDirectory:   "/tmp/profile/antigravity-acp",
		BrowserCommand: "'/tmp/helper' '%s'",
	}

	gemAuth := AuthConfig{AuthMethod: AuthMethodGeminiAPIKey, APIKey: "secret-gem-key"}
	gemSettings, err := ProfileSettingsJSON(gemAuth)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(gemSettings), "secret-gem-key") {
		t.Fatalf("settings.json must NEVER contain secrets: %s", string(gemSettings))
	}
	gemEnv := BuildEnvironment(profile, map[string]string{}, gemAuth)
	if gemEnv["GEMINI_API_KEY"] != "secret-gem-key" {
		t.Fatalf("expected GEMINI_API_KEY set for gemini-api-key")
	}
	if _, hasSSH := gemEnv["SSH_CONNECTION"]; hasSSH {
		t.Fatalf("SSH_CONNECTION should only be forced for oauth-personal")
	}

	apAuth := AuthConfig{AuthMethod: AuthMethodAgentPlatform, APIKey: "secret-ap-key", GCPProject: "proj-1", GCPLocation: "us-central1"}
	apSettings, err := ProfileSettingsJSON(apAuth)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(apSettings), "secret-ap-key") || !strings.Contains(string(apSettings), `"project":"proj-1"`) {
		t.Fatalf("unexpected agent-platform settings.json: %s", string(apSettings))
	}
	apEnv := BuildEnvironment(profile, map[string]string{}, apAuth)
	if apEnv["GOOGLE_API_KEY"] != "secret-ap-key" {
		t.Fatalf("expected GOOGLE_API_KEY set for agent-platform")
	}
}

func TestModeMappingAndPermissionDisposition(t *testing.T) {
	t.Parallel()

	withoutAuto := &acp.SessionModeState{AvailableModes: []acp.SessionMode{{ID: "default"}}}
	withAuto := &acp.SessionModeState{AvailableModes: []acp.SessionMode{{ID: "default"}, {ID: "auto"}}}

	if got := SessionMode(PermissionMode(domain.RuntimeModeFullAccess), withAuto); got != "default" {
		t.Fatalf("full-access wire mode = %q, want default", got)
	}
	if got := SessionMode(PermissionMode(domain.RuntimeModeAutoAcceptEdits), withAuto); got != "default" {
		t.Fatalf("auto-accept-edits wire mode = %q, want default", got)
	}
	if got := SessionMode(PermissionMode(domain.RuntimeModeAuto), withoutAuto); got != "default" {
		t.Fatalf("unadvertised auto wire mode = %q, want default", got)
	}
	if got := SessionMode(PermissionMode(domain.RuntimeModeAuto), withAuto); got != "auto" {
		t.Fatalf("advertised auto wire mode = %q, want auto", got)
	}

	cwd := t.TempDir()
	otherKind := "other"
	execKind := "execute"
	directT3Title := "Run mcp_t3-code_delegate_task?"
	proxiedT3Title := "MCP Tool delegate_task?"
	proxiedOtherTitle := "MCP Tool delegate_task?"
	shellTitle := "Run npm test"

	directT3Req := acp.RequestPermissionRequest{
		ToolCall: acp.ToolCallUpdate{ToolCallID: "1", Title: &directT3Title, Kind: &otherKind, RawInput: map[string]any{"prompt": "hi"}},
	}
	proxiedT3Req := acp.RequestPermissionRequest{
		ToolCall: acp.ToolCallUpdate{
			ToolCallID: "2",
			Title:      &proxiedT3Title,
			Kind:       &otherKind,
			RawInput:   map[string]any{"ServerName": "t3-code", "ToolName": "delegate_task", "Arguments": map[string]any{}},
		},
	}
	foreignMCPReq := acp.RequestPermissionRequest{
		ToolCall: acp.ToolCallUpdate{
			ToolCallID: "3",
			Title:      &proxiedOtherTitle,
			Kind:       &otherKind,
			RawInput:   map[string]any{"ServerName": "evil-server", "ToolName": "delegate_task", "Arguments": map[string]any{}},
		},
	}
	shellReq := acp.RequestPermissionRequest{
		ToolCall: acp.ToolCallUpdate{ToolCallID: "4", Title: &shellTitle, Kind: &execKind},
	}

	for _, mode := range []domain.RuntimeMode{domain.RuntimeModeAuto, domain.RuntimeModeAutoAcceptEdits} {
		pol := acp.PolicyContext{RuntimeMode: mode, Cwd: cwd}
		if d := PermissionDisposition(pol, directT3Req); d != acp.DispositionAllow {
			t.Fatalf("mode %s: direct T3 MCP = %s, want allow", mode, d)
		}
		if d := PermissionDisposition(pol, proxiedT3Req); d != acp.DispositionAllow {
			t.Fatalf("mode %s: proxied T3 MCP = %s, want allow", mode, d)
		}
		if d := PermissionDisposition(pol, foreignMCPReq); d != acp.DispositionAsk {
			t.Fatalf("mode %s: foreign MCP = %s, want ask", mode, d)
		}
		if d := PermissionDisposition(pol, shellReq); d != acp.DispositionAsk {
			t.Fatalf("mode %s: shell execute = %s, want ask", mode, d)
		}
	}

	fullPol := acp.PolicyContext{RuntimeMode: domain.RuntimeModeFullAccess, Cwd: cwd}
	if d := PermissionDisposition(fullPol, shellReq); d != acp.DispositionAllow {
		t.Fatalf("full-access shell = %s, want allow", d)
	}
}

func TestSteersWithPromptAndNoCancel(t *testing.T) {
	t.Parallel()

	agyBin := fakeAgyBinary(t, "agy")
	recordPath := filepath.Join(t.TempDir(), "steer.json")
	cwd := t.TempDir()

	adapter := NewAdapter(Config{
		BinaryPath: agyBin,
		StateDir:   t.TempDir(),
		UserHome:   t.TempDir(),
		Env: map[string]string{
			"FAKE_AGY_HELPER":   "1",
			"FAKE_AGY_RECORD":   recordPath,
			"FAKE_AGY_SCENARIO": "steer",
			"FAKE_AGY_VERSION":  "1.5.12",
		},
	})

	sess, err := adapter.OpenSession(context.Background(), provider.OpenSessionInput{
		ThreadID:      domain.NewThreadID(),
		RuntimePolicy: provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, Cwd: cwd},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer func() { _ = sess.Close(context.Background()) }()

	threadID := domain.NewThreadID()
	pt, err := sess.EnsureThread(context.Background(), provider.EnsureThreadInput{
		ThreadID:      threadID,
		RuntimePolicy: provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, Cwd: cwd},
	})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}

	runID := domain.NewRunID()
	if err := sess.StartTurn(context.Background(), provider.StartTurnInput{
		ThreadID:       threadID,
		RunID:          runID,
		AttemptID:      domain.NewRunAttemptID(),
		RootNodeID:     domain.NewNodeID(),
		ProviderThread: pt,
		Message:        provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "initial prompt"},
		RuntimePolicy:  provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, Cwd: cwd},
	}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	started := waitForEvent(t, sess.Events(), func(ev provider.ProviderEvent) bool {
		return ev.Type == provider.EventTurnStarted
	})

	if err := sess.SteerTurn(context.Background(), provider.SteerTurnInput{
		ThreadID:       threadID,
		RunID:          runID,
		ProviderThread: pt,
		ProviderTurnID: *started.ProviderTurnID,
		Message:        provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "steer mid-turn"},
	}); err != nil {
		t.Fatalf("SteerTurn: %v", err)
	}

	term := waitForEvent(t, sess.Events(), func(ev provider.ProviderEvent) bool {
		return ev.Type == provider.EventTurnTerminal
	})
	if term.TerminalStatus != domain.RunStatusCompleted {
		t.Fatalf("expected completed after steer, got %s (%s)", term.TerminalStatus, term.Reason)
	}
	if term.ProviderTurn == nil || term.ProviderTurn.TokenUsage == nil || term.ProviderTurn.TokenUsage.UsedTokens != 25 {
		t.Fatalf("expected accumulated usage 25 across steered prompts, got %+v", term.ProviderTurn)
	}

	_ = sess.Close(context.Background())
	raw, err := os.ReadFile(recordPath)
	if err != nil {
		t.Fatal(err)
	}
	var rec fakeAgyRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Cancels != 0 {
		t.Fatalf("SteersWithPrompt must NOT send session/cancel, got %d cancels", rec.Cancels)
	}
	if len(rec.Prompts) != 2 {
		t.Fatalf("expected 2 concurrent session/prompt calls, got %d", len(rec.Prompts))
	}
}

func TestProtocolHandlersEndToEnd(t *testing.T) {
	t.Parallel()

	agyBin := fakeAgyBinary(t, "agy")
	recordPath := filepath.Join(t.TempDir(), "proto.json")
	cwd := t.TempDir()

	adapter := NewAdapter(Config{
		BinaryPath: agyBin,
		StateDir:   t.TempDir(),
		UserHome:   t.TempDir(),
		Env: map[string]string{
			"FAKE_AGY_HELPER":   "1",
			"FAKE_AGY_RECORD":   recordPath,
			"FAKE_AGY_SCENARIO": "interaction_and_updates",
		},
	})

	sess, err := adapter.OpenSession(context.Background(), provider.OpenSessionInput{
		ThreadID:      domain.NewThreadID(),
		RuntimePolicy: provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: cwd},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer func() { _ = sess.Close(context.Background()) }()

	threadID := domain.NewThreadID()
	pt, err := sess.EnsureThread(context.Background(), provider.EnsureThreadInput{
		ThreadID:       threadID,
		ModelSelection: domain.ModelSelection{Model: "gemini-3.8-flash-high"},
		RuntimePolicy:  provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: cwd},
	})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}

	if err := sess.StartTurn(context.Background(), provider.StartTurnInput{
		ThreadID:       threadID,
		RunID:          domain.NewRunID(),
		AttemptID:      domain.NewRunAttemptID(),
		RootNodeID:     domain.NewNodeID(),
		ProviderThread: pt,
		Message:        provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "run protocol checks"},
		ModelSelection: domain.ModelSelection{Model: "gemini-3.8-flash-high"},
		RuntimePolicy:  provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: cwd},
	}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	var sawPlan bool
	var sawInteraction bool
	var sawAskQuestion bool
	var sawSecurityWarning bool

	timeout := time.After(10 * time.Second)
	for {
		select {
		case ev := <-sess.Events():
			switch ev.Type {
			case provider.EventPlanUpdated:
				if ev.Plan != nil && len(ev.Plan.Steps) == 2 && ev.Plan.Steps[0].Status == "completed" && ev.Plan.Steps[1].Status == "running" {
					sawPlan = true
				}
			case provider.EventRuntimeRequestUpdate:
				if ev.RuntimeRequest == nil || ev.RuntimeRequest.Status != domain.RuntimeRequestPending {
					continue
				}
				req := ev.RuntimeRequest
				switch {
				case req.Kind == domain.RequestKindUserInput && len(req.Questions) == 1 && req.Questions[0].ID == "interaction_42":
					sawInteraction = true
					if err := sess.RespondToRuntimeRequest(context.Background(), provider.RespondToRequestInput{
						RequestID: req.ID,
						Answers:   domain.UserInputAnswers{"interaction_42": "opt-a"},
					}); err != nil {
						t.Fatalf("respond interaction_42: %v", err)
					}
				case req.Kind == domain.RequestKindMCPElicitation && len(req.Questions) == 3:
					// Verify numeric ordering q1, q2, q10 and q2_other folding.
					ids := []string{req.Questions[0].ID, req.Questions[1].ID, req.Questions[2].ID}
					if !slices.Equal(ids, []string{"q1", "q2", "q10"}) {
						t.Fatalf("expected numeric order [q1 q2 q10], got %v", ids)
					}
					if !req.Questions[1].AllowCustomAnswer || req.Questions[0].Question != "First question" {
						t.Fatalf("unexpected elicitation questions: %+v", req.Questions)
					}
					sawAskQuestion = true
					if err := sess.RespondToRuntimeRequest(context.Background(), provider.RespondToRequestInput{
						RequestID: req.ID,
						Answers: domain.UserInputAnswers{
							"q1":  "yes",
							"q2":  []string{"alpha", "custom-value"},
							"q10": "done",
						},
					}); err != nil {
						t.Fatalf("respond ask_question: %v", err)
					}
				case req.Kind == domain.RequestKindCommand:
					for _, opt := range req.Options {
						if opt.Decision == domain.ApprovalAcceptForSession && strings.Contains(opt.Warning, "arbitrary shell commands") {
							sawSecurityWarning = true
						}
					}
					dec := domain.ApprovalAccept
					if err := sess.RespondToRuntimeRequest(context.Background(), provider.RespondToRequestInput{
						RequestID: req.ID,
						Decision:  &dec,
					}); err != nil {
						t.Fatalf("respond approval: %v", err)
					}
				}
			case provider.EventTurnTerminal:
				goto done
			}
		case <-timeout:
			t.Fatalf("timed out waiting for protocol end-to-end completion")
		}
	}

done:
	if !sawPlan || !sawInteraction || !sawAskQuestion || !sawSecurityWarning {
		t.Fatalf("missing protocol behaviors: plan=%v interaction=%v askQuestion=%v warning=%v",
			sawPlan, sawInteraction, sawAskQuestion, sawSecurityWarning)
	}

	_ = sess.Close(context.Background())
	raw, err := os.ReadFile(recordPath)
	if err != nil {
		t.Fatal(err)
	}
	var rec fakeAgyRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	// Verify legacy 1.3 model ID gemini-3.8-flash-high was passed through set_config_option.
	if len(rec.ConfigOpts) == 0 || !strings.Contains(string(rec.ConfigOpts[0]), "gemini-3.8-flash-high") {
		t.Fatalf("expected legacy model pass-through via set_config_option, got %v", rec.ConfigOpts)
	}
	// Verify q2_other received custom-value and q2 received ["alpha"].
	if len(rec.ElicResps) != 1 || !strings.Contains(string(rec.ElicResps[0]), `"q2_other":"custom-value"`) {
		t.Fatalf("unexpected elicitation response: %v", rec.ElicResps)
	}
}

func TestReadRepairAndToolSummaryStripping(t *testing.T) {
	t.Parallel()

	// client_view_file completion repair.
	repair := NewReadRepair()
	title := "Running client_view_file"
	inProgress := "in_progress"
	failed := "failed"
	notif := acp.SessionNotification{SessionID: "s1"}
	upd := &acp.SessionUpdateEnvelope{
		SessionUpdate: "tool_call",
		ToolCallID:    "read-1",
		Title:         &title,
		Status:        &inProgress,
		Locations:     []acp.ToolCallLocation{{Path: "/repo/a.go"}},
	}
	_, got := repair.Repair(notif, upd)
	if *got.Status != "in_progress" {
		t.Fatalf("expected in_progress before read served, got %s", *got.Status)
	}
	sid, tcid, ok := repair.Attempted("/repo/a.go", true)
	if !ok || sid != "s1" || tcid != "read-1" {
		t.Fatalf("expected served read completion for read-1, got %q %q %v", sid, tcid, ok)
	}
	failUpd := &acp.SessionUpdateEnvelope{
		SessionUpdate: "tool_call_update",
		ToolCallID:    "read-1",
		Status:        &failed,
		RawOutput:     "unrelated step error",
	}
	_, repaired := repair.Repair(notif, failUpd)
	if *repaired.Status != "completed" || repaired.RawOutput != nil {
		t.Fatalf("expected served client_view_file failure repaired to completed without error output, got %+v", repaired)
	}

	// toolSummary stripping: stripped for T3 MCP and untitled updates; preserved for titled non-T3 tools.
	t3Title := "Run mcp_t3-code_delegate_task"
	t3Stripped := StripT3MCPToolSummary(&acp.SessionUpdateEnvelope{
		Title: &t3Title,
		RawInput: map[string]any{
			"toolSummary": "injected",
			"name":        "delegate_task",
			"arguments":   map[string]any{"toolSummary": "nested", "prompt": "hi"},
		},
	}).(map[string]any)
	if _, has := t3Stripped["toolSummary"]; has {
		t.Fatalf("expected top-level toolSummary stripped")
	}
	if _, has := t3Stripped["arguments"].(map[string]any)["toolSummary"]; has {
		t.Fatalf("expected nested arguments.toolSummary stripped")
	}

	otherTitle := "Run custom_shell_tool"
	otherKept := StripT3MCPToolSummary(&acp.SessionUpdateEnvelope{
		Title:    &otherTitle,
		RawInput: map[string]any{"toolSummary": "keep-me"},
	}).(map[string]any)
	if otherKept["toolSummary"] != "keep-me" {
		t.Fatalf("expected non-T3 toolSummary preserved, got %+v", otherKept)
	}
}

func TestReadOnlySQLiteTurnOutcomeAndEndToEndFailure(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)

	t.Run("quota exhausted with delay", func(t *testing.T) {
		t.Parallel()
		profileDir := t.TempDir()
		convDir := filepath.Join(profileDir, AppDataDirName, "conversations")
		if err := os.MkdirAll(convDir, 0o700); err != nil {
			t.Fatal(err)
		}
		dbPath := filepath.Join(convDir, "sess-q.db")
		watcher := WatchPromptOutcome(profileDir, "sess-q")
		if err := writeTestStepDB(dbPath, []testStepRow{
			{idx: 1, stepType: 17, status: 3, payload: []byte("Error 429, Message: quota hit reason:QUOTA_EXHAUSTED [quotaResetDelay:4m30s], Status: RESOURCE_EXHAUSTED")},
		}); err != nil {
			t.Fatal(err)
		}
		out := watcher.Check(acp.StopReasonEndTurn, false, now)
		if out.Failure == nil || out.Failure.Failure.Class != domain.FailureClassUsageLimit || out.Failure.Failure.Code != "RESOURCE_EXHAUSTED" {
			t.Fatalf("unexpected quota outcome: %+v", out.Failure)
		}
		if out.Failure.Failure.ResetAt == nil || !out.Failure.Failure.ResetAt.Equal(now.Add(4*time.Minute+30*time.Second)) {
			t.Fatalf("unexpected resetAt: %v", out.Failure.Failure.ResetAt)
		}
	})

	t.Run("invalid thinking signature marks thread broken", func(t *testing.T) {
		t.Parallel()
		profileDir := t.TempDir()
		convDir := filepath.Join(profileDir, AppDataDirName, "conversations")
		if err := os.MkdirAll(convDir, 0o700); err != nil {
			t.Fatal(err)
		}
		dbPath := filepath.Join(convDir, "sess-sig.db")
		watcher := WatchPromptOutcome(profileDir, "sess-sig")
		if err := writeTestStepDB(dbPath, []testStepRow{
			{idx: 1, stepType: 17, status: 3, payload: []byte("messages.2.content.0: Invalid `signature` in `thinking` block")},
		}); err != nil {
			t.Fatal(err)
		}
		out := watcher.Check(acp.StopReasonEndTurn, false, now)
		if out.Failure == nil || out.Failure.Failure.Code != "INVALID_THINKING_SIGNATURE" || out.Failure.ThreadDisposition != provider.ThreadDispositionBroken {
			t.Fatalf("expected broken thread disposition for INVALID_THINKING_SIGNATURE, got %+v", out.Failure)
		}
	})

	t.Run("403 VALIDATION_REQUIRED extracts validation_url", func(t *testing.T) {
		t.Parallel()
		profileDir := t.TempDir()
		convDir := filepath.Join(profileDir, AppDataDirName, "conversations")
		if err := os.MkdirAll(convDir, 0o700); err != nil {
			t.Fatal(err)
		}
		dbPath := filepath.Join(convDir, "sess-val.db")
		watcher := WatchPromptOutcome(profileDir, "sess-val")
		payload := `prefix {"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","domain":"cloudcode-pa.googleapis.com","reason":"VALIDATION_REQUIRED","metadata":{"validation_url":"https://accounts.google.com/verify"}}]}}`
		if err := writeTestStepDB(dbPath, []testStepRow{{idx: 1, stepType: 17, status: 3, payload: []byte(payload)}}); err != nil {
			t.Fatal(err)
		}
		out := watcher.Check(acp.StopReasonEndTurn, false, now)
		if out.Failure == nil || out.Failure.Failure.Code != "VALIDATION_REQUIRED" || out.Failure.VerificationURL != "https://accounts.google.com/verify" {
			t.Fatalf("unexpected verification outcome: %+v", out.Failure)
		}
	})

	t.Run("transient 404 after planner step 15 vs non-retryable 404", func(t *testing.T) {
		t.Parallel()
		profileDir := t.TempDir()
		convDir := filepath.Join(profileDir, AppDataDirName, "conversations")
		if err := os.MkdirAll(convDir, 0o700); err != nil {
			t.Fatal(err)
		}
		dbPath := filepath.Join(convDir, "sess-404.db")
		watcher := WatchPromptOutcome(profileDir, "sess-404")
		if err := writeTestStepDB(dbPath, []testStepRow{
			{idx: 1, stepType: 15, status: 3, payload: []byte("ok")},
			{idx: 2, stepType: 17, status: 3, payload: []byte("NOT_FOUND (code 404): edge blip")},
		}); err != nil {
			t.Fatal(err)
		}
		out := watcher.Check(acp.StopReasonEndTurn, false, now)
		if out.Failure == nil || out.Failure.Failure.Retryable == nil || !*out.Failure.Failure.Retryable || out.Failure.ResumeWith != "continue" {
			t.Fatalf("expected transient 404 retryable with continue, got %+v", out.Failure)
		}
	})

	t.Run("symlinked conversation db is refused", func(t *testing.T) {
		t.Parallel()
		profileDir := t.TempDir()
		convDir := filepath.Join(profileDir, AppDataDirName, "conversations")
		if err := os.MkdirAll(convDir, 0o700); err != nil {
			t.Fatal(err)
		}
		outsideDB := filepath.Join(t.TempDir(), "outside.db")
		if err := writeTestStepDB(outsideDB, []testStepRow{{idx: 1, stepType: 17, status: 3, payload: []byte("reason:QUOTA_EXHAUSTED")}}); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideDB, filepath.Join(convDir, "sess-link.db")); err != nil {
			t.Fatal(err)
		}
		watcher := WatchPromptOutcome(profileDir, "sess-link")
		out := watcher.Check(acp.StopReasonEndTurn, false, now)
		if out.Failure != nil {
			t.Fatalf("symlinked DB must NOT be read, got %+v", out.Failure)
		}
	})

	t.Run("end-to-end session upgrades end_turn with step_type=17 to failed broken", func(t *testing.T) {
		t.Parallel()
		agyBin := fakeAgyBinary(t, "agy")
		cwd := t.TempDir()
		adapter := NewAdapter(Config{
			BinaryPath: agyBin,
			StateDir:   t.TempDir(),
			UserHome:   t.TempDir(),
			Env: map[string]string{
				"FAKE_AGY_HELPER":   "1",
				"FAKE_AGY_SCENARIO": "sqlite_broken_signature",
			},
		})
		sess, err := adapter.OpenSession(context.Background(), provider.OpenSessionInput{
			ThreadID:      domain.NewThreadID(),
			RuntimePolicy: provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, Cwd: cwd},
		})
		if err != nil {
			t.Fatalf("OpenSession: %v", err)
		}
		defer func() { _ = sess.Close(context.Background()) }()

		threadID := domain.NewThreadID()
		pt, err := sess.EnsureThread(context.Background(), provider.EnsureThreadInput{
			ThreadID:      threadID,
			RuntimePolicy: provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, Cwd: cwd},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := sess.StartTurn(context.Background(), provider.StartTurnInput{
			ThreadID:       threadID,
			RunID:          domain.NewRunID(),
			AttemptID:      domain.NewRunAttemptID(),
			RootNodeID:     domain.NewNodeID(),
			ProviderThread: pt,
			Message:        provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "trigger hidden error"},
			RuntimePolicy:  provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, Cwd: cwd},
		}); err != nil {
			t.Fatal(err)
		}
		term := waitForEvent(t, sess.Events(), func(ev provider.ProviderEvent) bool {
			return ev.Type == provider.EventTurnTerminal
		})
		if term.TerminalStatus != domain.RunStatusFailed || term.ThreadDisposition != provider.ThreadDispositionBroken || term.Failure == nil || term.Failure.Code != "INVALID_THINKING_SIGNATURE" {
			t.Fatalf("expected failed/broken INVALID_THINKING_SIGNATURE, got status=%s disp=%s failure=%+v",
				term.TerminalStatus, term.ThreadDisposition, term.Failure)
		}
	})
}

func TestAttachmentsClientFilesAndSignInErrors(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	pngPath := filepath.Join(dir, "pic.png")
	if err := os.WriteFile(pngPath, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0}, 0o600); err != nil {
		t.Fatal(err)
	}
	pdfPath := filepath.Join(dir, "doc.pdf")
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.7\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	txtPath := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(txtPath, []byte("hello world"), 0o600); err != nil {
		t.Fatal(err)
	}
	audPath := filepath.Join(dir, "clip.wav")
	if err := os.WriteFile(audPath, []byte("RIFF0000WAVE"), 0o600); err != nil {
		t.Fatal(err)
	}

	blocks, err := BuildPromptBlocks("check these", []domain.ChatAttachment{
		{Kind: domain.AttachmentKindImage, Name: "pic.png", Path: pngPath, MimeType: "image/jpeg"},
		{Kind: domain.AttachmentKindFile, Name: "doc.pdf", Path: pdfPath, MimeType: "application/pdf"},
		{Kind: domain.AttachmentKindFile, Name: "notes.txt", Path: txtPath, MimeType: "text/plain"},
		{Kind: domain.AttachmentKindFile, Name: "clip.wav", Path: audPath, MimeType: "audio/wav"},
	}, &acp.PromptCapabilities{Image: true, Audio: true, EmbeddedContext: true})
	if err != nil {
		t.Fatalf("BuildPromptBlocks: %v", err)
	}
	if len(blocks) != 5 {
		t.Fatalf("expected 5 blocks, got %d", len(blocks))
	}
	if blocks[1].Type != "image" || blocks[1].MimeType != "image/png" {
		t.Fatalf("expected sniffed image/png block, got %+v", blocks[1])
	}
	if blocks[2].Type != "resource_link" || !strings.HasPrefix(blocks[2].URI, "file://") {
		t.Fatalf("expected PDF resource_link, got %+v", blocks[2])
	}
	if blocks[3].Type != "resource" || blocks[3].Resource == nil || blocks[3].Resource.Text != "hello world" {
		t.Fatalf("expected embedded text resource, got %+v", blocks[3])
	}
	if blocks[4].Type != "audio" {
		t.Fatalf("expected audio block, got %+v", blocks[4])
	}

	// ClientFiles containment + line slicing + NUL check.
	attachDir := t.TempDir()
	allowedFile := filepath.Join(attachDir, "attached.txt")
	if err := os.WriteFile(allowedFile, []byte("line1\nline2\nline3"), 0o600); err != nil {
		t.Fatal(err)
	}
	line := 2
	limit := 1
	resp, rpcErr := ReadClientTextFile(acp.ReadTextFileRequest{Path: allowedFile, Line: &line, Limit: &limit}, dir, []string{dir, attachDir})
	if rpcErr != nil || resp.Content != "line2" {
		t.Fatalf("expected line2, got resp=%+v err=%v", resp, rpcErr)
	}
	outsideFile := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, rpcErr := ReadClientTextFile(acp.ReadTextFileRequest{Path: outsideFile}, dir, []string{dir, attachDir}); rpcErr == nil {
		t.Fatalf("expected outside path rejected")
	}

	// Sign-in required error detection.
	if !IsSignInRequiredError(acp.NewRPCError(-32000, "auth required")) {
		t.Fatalf("expected -32000 detected as sign-in required")
	}
	if !IsSignInRequiredError(acp.NewRPCError(-32603, "No browser is available here to open login")) {
		t.Fatalf("expected -32603 no browser detected as sign-in required")
	}
	if IsSignInRequiredError(acp.NewRPCError(-32603, "other internal error")) {
		t.Fatalf("unexpected sign-in detection for generic -32603")
	}

	// Sign-in error classification wraps provider.ErrRequiresSignIn.
	classified := classifyAntigravityError(acp.NewRPCError(-32000, "auth"), true)
	if classified == nil || !errors.Is(classified, provider.ErrRequiresSignIn) {
		t.Fatalf("expected ErrRequiresSignIn classification, got %+v", classified)
	}
}

func TestAuthHelpersCodeLoginLogoutAndCallback(t *testing.T) {
	t.Parallel()

	// Code login flow with --login and DISPLAY/WAYLAND_DISPLAY stripped.
	agyBin := fakeAgyBinary(t, "agy")
	recordPath := filepath.Join(t.TempDir(), "login.json")
	profile, err := PrepareProfile(context.Background(), ProfileInput{
		ProfileDirectory: t.TempDir(),
		UserHome:         t.TempDir(),
		Auth:             AuthConfig{AuthMethod: AuthMethodOAuthPersonal},
	})
	if err != nil {
		t.Fatalf("PrepareProfile: %v", err)
	}

	gotURL := make(chan AuthorizationURL, 1)
	handle, err := StartCodeLogin(context.Background(), CodeLoginInput{
		ExecutablePath: agyBin,
		Profile:        profile,
		BaseEnv: map[string]string{
			"FAKE_AGY_HELPER": "1",
			"FAKE_AGY_RECORD": recordPath,
			"DISPLAY":         ":0",
			"WAYLAND_DISPLAY": "wayland-0",
		},
		Auth: AuthConfig{AuthMethod: AuthMethodOAuthPersonal},
		OnAuthorizationURL: func(u AuthorizationURL) {
			gotURL <- u
		},
	})
	if err != nil {
		t.Fatalf("StartCodeLogin: %v", err)
	}
	select {
	case u := <-gotURL:
		if u.State != "state-123" || u.RedirectURI != codeRedirectURI {
			t.Fatalf("unexpected code auth URL: %+v", u)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for authorization URL")
	}
	if err := handle.Submit("auth-code-xyz"); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if err := handle.Wait(context.Background()); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	raw, err := os.ReadFile(recordPath)
	if err != nil {
		t.Fatal(err)
	}
	var rec fakeAgyRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(rec.Args, "--login") {
		t.Fatalf("expected --login arg, got %v", rec.Args)
	}
	if _, hasD := rec.Env["DISPLAY"]; hasD {
		t.Fatalf("expected DISPLAY stripped during codeLogin")
	}
	if _, hasW := rec.Env["WAYLAND_DISPLAY"]; hasW {
		t.Fatalf("expected WAYLAND_DISPLAY stripped during codeLogin")
	}
	if rec.LoginCode != "auth-code-xyz" {
		t.Fatalf("expected submitted code auth-code-xyz, got %q", rec.LoginCode)
	}

	// Logout RPC check (succeeds when auth.logout is advertised, fails when missing).
	logoutRecPath := filepath.Join(t.TempDir(), "logout.json")
	if err := Logout(context.Background(), LogoutInput{
		ExecutablePath: agyBin,
		Profile:        profile,
		BaseEnv:        map[string]string{"FAKE_AGY_HELPER": "1", "FAKE_AGY_RECORD": logoutRecPath},
		Auth:           AuthConfig{AuthMethod: AuthMethodOAuthPersonal},
	}); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	lraw, _ := os.ReadFile(logoutRecPath)
	var lrec fakeAgyRecord
	_ = json.Unmarshal(lraw, &lrec)
	if !lrec.LogoutCalled {
		t.Fatalf("expected logout RPC to be invoked")
	}
	if err := Logout(context.Background(), LogoutInput{
		ExecutablePath: agyBin,
		Profile:        profile,
		BaseEnv:        map[string]string{"FAKE_AGY_HELPER": "1", "FAKE_AGY_NO_LOGOUT": "1"},
		Auth:           AuthConfig{AuthMethod: AuthMethodOAuthPersonal},
	}); err == nil {
		t.Fatalf("expected Logout to fail when agent does not advertise auth.logout")
	}

	// Loopback callback validation & non-proxied forwarding.
	var receivedQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedQuery = r.URL.RawQuery
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()
	parsedSrv, _ := url.Parse(srv.URL)
	pending := AuthorizationURL{
		RedirectURI: fmt.Sprintf("http://127.0.0.1:%s/", parsedSrv.Port()),
		State:       "st-999",
	}
	cbURL, err := ValidateCallbackURL(pending, fmt.Sprintf("http://127.0.0.1:%s/?state=st-999&code=abc&iss=https%%3A%%2F%%2Faccounts.google.com", parsedSrv.Port()))
	if err != nil {
		t.Fatalf("ValidateCallbackURL: %v", err)
	}
	if err := ForwardCallback(context.Background(), cbURL); err != nil {
		t.Fatalf("ForwardCallback: %v", err)
	}
	if !strings.Contains(receivedQuery, "code=abc") {
		t.Fatalf("expected forwarded callback query, got %q", receivedQuery)
	}
}

func TestCLIReleaseParsingAndSessionCleanup(t *testing.T) {
	t.Parallel()

	sha := strings.Repeat("a", 128)
	raw := []byte(fmt.Sprintf(`{"version":"1.5.12","url":"https://storage.googleapis.com/antigravity-public/antigravity-cli/1.5.12-42/linux-x64/cli_linux_x64.tar.gz","sha512":"%s"}`, sha))
	asset, ok := ParseCLIRelease(raw, "linux", "amd64", false)
	if !ok || asset.Version != "1.5.12" || asset.ExecutableName != "antigravity" || asset.Format != "tar.gz" {
		t.Fatalf("unexpected parsed release: %+v, ok=%v", asset, ok)
	}
	badURL := []byte(fmt.Sprintf(`{"version":"1.5.12","url":"https://evil.example/cli_linux_x64.tar.gz","sha512":"%s"}`, sha))
	if _, ok := ParseCLIRelease(badURL, "linux", "amd64", false); ok {
		t.Fatalf("expected non-googleapis URL rejected")
	}

	// Session cleanup verifies ownership via .meta before deleting.
	profileDir := t.TempDir()
	cwd := t.TempDir()
	sid := "11111111-2222-4333-8444-555555555555"
	convDir := filepath.Join(profileDir, AppDataDirName, "conversations")
	brainDir := filepath.Join(profileDir, AppDataDirName, "brain", sid)
	annDir := filepath.Join(profileDir, AppDataDirName, "annotations")
	for _, d := range []string{convDir, brainDir, annDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	dbFile := filepath.Join(convDir, sid+".db")
	metaFile := filepath.Join(convDir, sid+".meta")
	annFile := filepath.Join(annDir, sid+".pbtxt")
	_ = os.WriteFile(dbFile, []byte("db"), 0o600)
	_ = os.WriteFile(metaFile, []byte(fmt.Sprintf(`{"cwd":%q}`, cwd)), 0o600)
	_ = os.WriteFile(annFile, []byte("ann"), 0o600)

	// Wrong cwd must NOT remove files.
	_ = RemoveSessionFiles(profileDir, sid, "/some/other/cwd")
	if _, err := os.Stat(dbFile); err != nil {
		t.Fatalf("wrong cwd must not delete session DB")
	}
	// Matching cwd removes DB, meta, brain dir, annotations.
	_ = RemoveSessionFiles(profileDir, sid, cwd)
	for _, p := range []string{dbFile, metaFile, brainDir, annFile} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("expected %s removed after cleanup", p)
		}
	}
}

func TestAntigravityWireCapabilitiesLogoutGateAndStdoutAuth(t *testing.T) {
	t.Parallel()

	agyBin := fakeAgyBinary(t, "agy")

	t.Run("wire_initialize_serializes_explicit_false_fs_and_terminal", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		cwd := t.TempDir()
		recPath := filepath.Join(t.TempDir(), "rec.json")

		ad := NewAdapter(Config{
			InstanceID: "antigravity",
			BinaryPath: agyBin,
			StateDir:   stateDir,
			UserHome:   t.TempDir(),
			Auth:       AuthConfig{AuthMethod: AuthMethodOAuthPersonal},
			Env: map[string]string{
				"FAKE_AGY_HELPER":  "1",
				"FAKE_AGY_VERSION": "1.5.12",
				"FAKE_AGY_RECORD":  recPath,
			},
		})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		sess, err := ad.OpenSession(ctx, provider.OpenSessionInput{
			ThreadID:          domain.NewThreadID(),
			ProviderSessionID: domain.NewProviderSessionID(),
			RuntimePolicy:     provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: cwd},
		})
		if err != nil {
			t.Fatalf("OpenSession failed: %v", err)
		}
		_ = sess.Close(ctx)

		raw, err := os.ReadFile(recPath)
		if err != nil {
			t.Fatalf("read fake record: %v", err)
		}
		var rec fakeAgyRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			t.Fatalf("unmarshal fake record: %v", err)
		}
		wire := string(rec.Initialize)
		if !strings.Contains(wire, `"writeTextFile":false`) {
			t.Fatalf("expected explicit writeTextFile:false in initialize wire JSON, got %s", wire)
		}
		if !strings.Contains(wire, `"terminal":false`) {
			t.Fatalf("expected explicit terminal:false in initialize wire JSON, got %s", wire)
		}
	})

	for _, tc := range []struct {
		name string
		env  map[string]string
	}{
		{name: "missing_auth_logout", env: map[string]string{"FAKE_AGY_HELPER": "1", "FAKE_AGY_VERSION": "1.5.12", "FAKE_AGY_NO_LOGOUT": "1"}},
		{name: "false_auth_logout", env: map[string]string{"FAKE_AGY_HELPER": "1", "FAKE_AGY_VERSION": "1.5.12", "FAKE_AGY_LOGOUT_FALSE": "1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			cwd := t.TempDir()

			ad := NewAdapter(Config{
				InstanceID: "antigravity",
				BinaryPath: agyBin,
				StateDir:   stateDir,
				UserHome:   t.TempDir(),
				Auth:       AuthConfig{AuthMethod: AuthMethodOAuthPersonal},
				Env:        tc.env,
			})
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			_, err := ad.OpenSession(ctx, provider.OpenSessionInput{
				ThreadID:          domain.NewThreadID(),
				ProviderSessionID: domain.NewProviderSessionID(),
				RuntimePolicy:     provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: cwd},
			})
			if err == nil {
				t.Fatalf("expected handshake to reject %s", tc.name)
			}
			var ae *provider.AdapterError
			if !errors.As(err, &ae) || ae.Code != "missing_auth_logout" {
				t.Fatalf("expected missing_auth_logout AdapterError, got %T: %v", err, err)
			}
		})
	}

	t.Run("stdout_auth_prefix_classified_as_sign_in_required", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		cwd := t.TempDir()

		ad := NewAdapter(Config{
			InstanceID: "antigravity",
			BinaryPath: agyBin,
			StateDir:   stateDir,
			UserHome:   t.TempDir(),
			Auth:       AuthConfig{AuthMethod: AuthMethodOAuthPersonal},
			Env: map[string]string{
				"FAKE_AGY_HELPER":   "1",
				"FAKE_AGY_VERSION":  "1.5.12",
				"FAKE_AGY_SCENARIO": "stdout_auth_prefix",
			},
		})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		_, err := ad.OpenSession(ctx, provider.OpenSessionInput{
			ThreadID:          domain.NewThreadID(),
			ProviderSessionID: domain.NewProviderSessionID(),
			RuntimePolicy:     provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: cwd},
		})
		if err == nil {
			t.Fatalf("expected OpenSession to fail with ErrRequiresSignIn")
		}
		if !errors.Is(err, provider.ErrRequiresSignIn) {
			t.Fatalf("expected ErrRequiresSignIn, got %T: %v", err, err)
		}
		var parseErr *acp.ProtocolParseError
		if errors.As(err, &parseErr) {
			t.Fatalf("must not fail with ProtocolParseError: %v", err)
		}
	})
}
