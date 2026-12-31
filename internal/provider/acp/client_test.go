package acp

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/provider"
)

func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_ACP_HELPER") != "1" {
		return
	}
	scenario := os.Getenv("ACP_HELPER_SCENARIO")
	runFakeACPAgent(scenario)
	os.Exit(0)
}

func spawnFakeACPClient(t *testing.T, scenario string, opts ClientOptions) *Client {
	t.Helper()
	ctx := context.Background()
	tr, err := SpawnTransport(ctx, ProcessSpec{
		Command: os.Args[0],
		Args:    []string{"-test.run=^TestHelperProcess$"},
		Env: map[string]string{
			"GO_WANT_ACP_HELPER":  "1",
			"ACP_HELPER_SCENARIO": scenario,
		},
	})
	if err != nil {
		t.Fatalf("spawn fake ACP helper: %v", err)
	}
	client := NewClient(tr, opts)
	client.Start()
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func openClientSession(t *testing.T, ctx context.Context, client *Client, cwd string) *NewSessionResponse {
	t.Helper()
	if _, err := client.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	sess, err := client.NewSession(ctx, cwd, nil)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	return sess
}

func TestACPClientHandshakeAndCapabilities(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client := spawnFakeACPClient(t, "standard", ClientOptions{})
	resp, err := client.Initialize(ctx)
	if err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}
	if resp.ProtocolGeneration != 1 {
		t.Fatalf("expected protocol generation 1, got %d", resp.ProtocolGeneration)
	}
	if resp.AgentInfo == nil || resp.AgentInfo.Name != "fake-acp-agent" {
		t.Fatalf("unexpected agentInfo: %+v", resp.AgentInfo)
	}
	if !client.CanLoadSession() {
		t.Fatalf("expected CanLoadSession=true from advertised agentCapabilities")
	}
	if client.CanForkSession() {
		t.Fatalf("expected CanForkSession=false when fork not advertised")
	}
	if resp.AgentCapabilities.PromptCapabilities == nil || !resp.AgentCapabilities.PromptCapabilities.Image {
		t.Fatalf("expected promptCapabilities.image=true, got %+v", resp.AgentCapabilities.PromptCapabilities)
	}

	if _, err := client.ForkSession(ctx, "sess-1", t.TempDir(), nil); err == nil {
		t.Fatalf("expected ForkSession to fail when unadvertised")
	}
}

func TestACPClientV2InitializeAndNoLoadSession(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client := spawnFakeACPClient(t, "v2_minimal", ClientOptions{})
	resp, err := client.Initialize(ctx)
	if err != nil {
		t.Fatalf("Initialize v2 failed: %v", err)
	}
	if resp.ProtocolGeneration != 2 {
		t.Fatalf("expected protocol generation 2, got %d", resp.ProtocolGeneration)
	}
	if client.CanLoadSession() {
		t.Fatalf("expected CanLoadSession=false when session capabilities omitted")
	}
	if _, err := client.LoadSession(ctx, "sess-1", t.TempDir(), nil); err == nil {
		t.Fatalf("expected LoadSession to fail honestly when unadvertised")
	}
}

func TestACPClientLazyConfigModeAndModel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client := spawnFakeACPClient(t, "standard", ClientOptions{})
	sess := openClientSession(t, ctx, client, t.TempDir())

	// Unoffered mode must NOT fail (lazy config advertisement).
	applied, err := client.SetMode(ctx, sess.SessionID, "nonexistent-mode")
	if err != nil {
		t.Fatalf("SetMode on unoffered mode must not fail: %v", err)
	}
	if applied {
		t.Fatalf("expected applied=false for unoffered mode")
	}

	applied, err = client.SetMode(ctx, sess.SessionID, "plan")
	if err != nil {
		t.Fatalf("SetMode(plan): %v", err)
	}
	if !applied {
		t.Fatalf("expected applied=true for offered mode 'plan'")
	}

	applied, err = client.SetModel(ctx, sess.SessionID, DefaultModelSentinel)
	if err != nil || applied {
		t.Fatalf("SetModel(Default) must be skipped cleanly: applied=%v err=%v", applied, err)
	}

	applied, err = client.SetModel(ctx, sess.SessionID, "unknown-model-xyz")
	if err != nil || applied {
		t.Fatalf("SetModel(unknown) must be skipped cleanly: applied=%v err=%v", applied, err)
	}

	applied, err = client.SetModel(ctx, sess.SessionID, "model-fast")
	if err != nil || !applied {
		t.Fatalf("SetModel(model-fast) expected applied=true, got applied=%v err=%v", applied, err)
	}
}

func TestACPClientStreamingToolsPlanCommandsAndModes(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var (
		mu      sync.Mutex
		updates []*SessionUpdateEnvelope
		toolMap = make(map[string]*ToolCallState)
		textBuf strings.Builder
		thought strings.Builder
		gotPlan bool
		gotCmds bool
		gotMode string
	)

	client := spawnFakeACPClient(t, "standard", ClientOptions{
		OnSessionUpdate: func(_ SessionNotification, u *SessionUpdateEnvelope) {
			mu.Lock()
			defer mu.Unlock()
			updates = append(updates, u)
			switch u.SessionUpdate {
			case "agent_message_chunk":
				if u.Content != nil {
					textBuf.WriteString(u.Content.DisplayText())
				}
			case "agent_thought_chunk":
				if u.Content != nil {
					thought.WriteString(u.Content.DisplayText())
				}
			case "tool_call", "tool_call_update":
				toolMap[u.ToolCallID] = MergeToolCallUpdate(toolMap[u.ToolCallID], u)
			case "plan":
				gotPlan = len(u.Entries) == 2
			case "available_commands_update":
				gotCmds = len(u.AvailableCommands) > 0
			case "current_mode_update":
				gotMode = u.CurrentModeID
			}
		},
	})

	sess := openClientSession(t, ctx, client, t.TempDir())

	if _, err := client.LoadSession(ctx, sess.SessionID, t.TempDir(), nil); err != nil {
		t.Fatalf("LoadSession: %v", err)
	}

	resp, err := client.Prompt(ctx, sess.SessionID, []ContentBlock{{Type: "text", Text: "stream_all"}})
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if resp.StopReason != StopReasonEndTurn {
		t.Fatalf("expected stopReason end_turn, got %q", resp.StopReason)
	}

	mu.Lock()
	defer mu.Unlock()
	if textBuf.String() != "Hello from ACP!" {
		t.Fatalf("unexpected streamed text: %q", textBuf.String())
	}
	if thought.String() != "Thinking step 1. Step 2." {
		t.Fatalf("unexpected thought text: %q", thought.String())
	}
	tc := toolMap["tc-1"]
	if tc == nil || tc.Status != "completed" || !strings.Contains(tc.Output, "ok") {
		t.Fatalf("unexpected merged tool call state: %+v", tc)
	}
	if !gotPlan {
		t.Fatalf("expected plan notification")
	}
	if !gotCmds {
		t.Fatalf("expected available_commands_update notification")
	}
	if gotMode != "code" {
		t.Fatalf("expected current_mode_update 'code', got %q", gotMode)
	}
}

func TestACPClientPermissionApproveAndDecline(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var (
		receivedOptions []PermissionOption
		approvedMsg     strings.Builder
	)
	client := spawnFakeACPClient(t, "standard", ClientOptions{
		OnPermission: func(_ context.Context, req RequestPermissionRequest) (RequestPermissionResponse, *RPCError) {
			receivedOptions = req.Options
			return SelectedPermissionResponse("native_allow_once_42"), nil
		},
		OnSessionUpdate: func(_ SessionNotification, u *SessionUpdateEnvelope) {
			if u.SessionUpdate == "agent_message_chunk" && u.Content != nil {
				approvedMsg.WriteString(u.Content.Text)
			}
		},
	})
	sess := openClientSession(t, ctx, client, t.TempDir())

	resp, err := client.Prompt(ctx, sess.SessionID, []ContentBlock{{Type: "text", Text: "ask_permission"}})
	if err != nil {
		t.Fatalf("Prompt(ask_permission): %v", err)
	}
	if resp.StopReason != StopReasonEndTurn {
		t.Fatalf("expected end_turn, got %q", resp.StopReason)
	}
	if len(receivedOptions) != 2 || receivedOptions[0].OptionID != "native_allow_once_42" {
		t.Fatalf("expected native optionIds preserved, got %+v", receivedOptions)
	}
	if !strings.Contains(approvedMsg.String(), "approved:native_allow_once_42") {
		t.Fatalf("expected agent to echo native optionId, got %q", approvedMsg.String())
	}

	var declinedMsg strings.Builder
	client2 := spawnFakeACPClient(t, "standard", ClientOptions{
		OnPermission: func(context.Context, RequestPermissionRequest) (RequestPermissionResponse, *RPCError) {
			return CancelledPermissionResponse(), nil
		},
		OnSessionUpdate: func(_ SessionNotification, u *SessionUpdateEnvelope) {
			if u.SessionUpdate == "agent_message_chunk" && u.Content != nil {
				declinedMsg.WriteString(u.Content.Text)
			}
		},
	})
	if _, err := client2.Initialize(ctx); err != nil {
		t.Fatalf("Initialize 2: %v", err)
	}
	sess2, err := client2.NewSession(ctx, t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewSession 2: %v", err)
	}
	if _, err := client2.Prompt(ctx, sess2.SessionID, []ContentBlock{{Type: "text", Text: "ask_permission_no_reject"}}); err != nil {
		t.Fatalf("Prompt(decline): %v", err)
	}
	if !strings.Contains(declinedMsg.String(), "outcome:cancelled") {
		t.Fatalf("expected cancelled fallback on decline, got %q", declinedMsg.String())
	}
}

func TestACPClientCancelGatedOnPromptActive(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	promptStarted := make(chan struct{}, 1)
	client := spawnFakeACPClient(t, "standard", ClientOptions{
		OnSessionUpdate: func(_ SessionNotification, u *SessionUpdateEnvelope) {
			if u.SessionUpdate == "agent_message_chunk" {
				select {
				case promptStarted <- struct{}{}:
				default:
				}
			}
		},
	})
	sess := openClientSession(t, ctx, client, t.TempDir())

	sent, err := client.Cancel(ctx, sess.SessionID)
	if err != nil {
		t.Fatalf("idle Cancel returned error: %v", err)
	}
	if sent {
		t.Fatalf("expected Cancel to be gated (sent=false) when no prompt is active")
	}

	type promptOut struct {
		resp *PromptResponse
		err  error
	}
	done := make(chan promptOut, 1)
	go func() {
		r, e := client.Prompt(ctx, sess.SessionID, []ContentBlock{{Type: "text", Text: "slow_wait_cancel"}})
		done <- promptOut{r, e}
	}()

	select {
	case <-promptStarted:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for slow prompt to emit initial chunk")
	}

	sent, err = client.Cancel(ctx, sess.SessionID)
	if err != nil || !sent {
		t.Fatalf("active Cancel expected sent=true err=nil, got sent=%v err=%v", sent, err)
	}

	res := <-done
	if res.err != nil {
		t.Fatalf("cancelled Prompt returned unexpected error: %v", res.err)
	}
	if res.resp.StopReason != StopReasonCancelled {
		t.Fatalf("expected stopReason cancelled, got %q", res.resp.StopReason)
	}
}

func TestACPClientFSContainmentAndUnadvertisedRejection(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	root := t.TempDir()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	insideFile := filepath.Join(root, "hello.txt")
	if err := os.WriteFile(insideFile, []byte("line1\nline2\nline3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	symlinkPath := filepath.Join(root, "escape_link.txt")
	if err := os.Symlink(outsideFile, symlinkPath); err != nil {
		t.Fatal(err)
	}

	cfs := &ClientFS{RootDir: root}
	line2 := 2
	limit1 := 1
	readResp, rpcErr := cfs.ReadTextFile(ReadTextFileRequest{Path: "hello.txt", Line: &line2, Limit: &limit1})
	if rpcErr != nil || readResp.Content != "line2" {
		t.Fatalf("ReadTextFile inside workspace failed: resp=%+v err=%v", readResp, rpcErr)
	}
	if _, rpcErr := cfs.ReadTextFile(ReadTextFileRequest{Path: "../secret.txt"}); rpcErr == nil {
		t.Fatalf("expected traversal path to be rejected")
	}
	if _, rpcErr := cfs.ReadTextFile(ReadTextFileRequest{Path: "escape_link.txt"}); rpcErr == nil {
		t.Fatalf("expected symlink escape to be rejected")
	}

	danglingTarget := filepath.Join(outsideDir, "created-via-dangling.txt")
	if err := os.Symlink(danglingTarget, filepath.Join(root, "dangling_file.txt")); err != nil {
		t.Fatal(err)
	}
	if _, rpcErr := cfs.WriteTextFile(WriteTextFileRequest{Path: "dangling_file.txt", Content: "escaped"}); rpcErr == nil {
		t.Fatalf("expected WriteTextFile via dangling symlink to be rejected")
	}
	if _, err := os.Stat(danglingTarget); !os.IsNotExist(err) {
		t.Fatalf("dangling symlink target should not exist outside workspace, stat err=%v", err)
	}

	danglingDirTarget := filepath.Join(outsideDir, "missing-dir")
	if err := os.Symlink(danglingDirTarget, filepath.Join(root, "dangling_dir")); err != nil {
		t.Fatal(err)
	}
	if _, rpcErr := cfs.WriteTextFile(WriteTextFileRequest{Path: "dangling_dir/nested.txt", Content: "escaped"}); rpcErr == nil {
		t.Fatalf("expected WriteTextFile through dangling directory symlink to be rejected")
	}
	if _, err := os.Stat(filepath.Join(danglingDirTarget, "nested.txt")); !os.IsNotExist(err) {
		t.Fatalf("dangling directory symlink target should not exist outside workspace, stat err=%v", err)
	}

	var reply strings.Builder
	client := spawnFakeACPClient(t, "standard", ClientOptions{
		OnSessionUpdate: func(_ SessionNotification, u *SessionUpdateEnvelope) {
			if u.SessionUpdate == "agent_message_chunk" && u.Content != nil {
				reply.WriteString(u.Content.Text)
			}
		},
	})
	sess := openClientSession(t, ctx, client, root)
	if _, err := client.Prompt(ctx, sess.SessionID, []ContentBlock{{Type: "text", Text: "probe_client_methods"}}); err != nil {
		t.Fatalf("Prompt(probe_client_methods): %v", err)
	}
	got := reply.String()
	if !strings.Contains(got, "fs:-32601") || !strings.Contains(got, "terminal:-32601") {
		t.Fatalf("expected -32601 for unadvertised fs & terminal methods, got %q", got)
	}
}

func TestACPClientProcessCrashTermination(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	termCh := make(chan error, 1)
	client := spawnFakeACPClient(t, "standard", ClientOptions{
		OnTermination: func(err error) {
			select {
			case termCh <- err:
			default:
			}
		},
	})
	sess := openClientSession(t, ctx, client, t.TempDir())

	_, err := client.Prompt(ctx, sess.SessionID, []ContentBlock{{Type: "text", Text: "crash_now"}})
	if err == nil {
		t.Fatalf("expected Prompt to fail on agent process crash")
	}
	var exitErr *ProcessExitedError
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected ProcessExitedError, got %T: %v", err, err)
	}
	if exitErr.ExitCode != 42 {
		t.Fatalf("expected exit code 42, got %d", exitErr.ExitCode)
	}
	if !strings.Contains(exitErr.Stderr, "boom-stderr") {
		t.Fatalf("expected stderr excerpt 'boom-stderr', got %q", exitErr.Stderr)
	}

	select {
	case terr := <-termCh:
		if terr == nil {
			t.Fatalf("expected non-nil termination error")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("expected OnTermination callback to fire on crash")
	}
}

func TestACPClientChildClosingStdoutWithoutExitingTerminatesTransport(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client := spawnFakeACPClient(t, "standard", ClientOptions{})
	sess := openClientSession(t, ctx, client, t.TempDir())

	_, err := client.Prompt(ctx, sess.SessionID, []ContentBlock{{Type: "text", Text: "close_stdout_wait_stdin"}})
	if err == nil {
		t.Fatalf("expected Prompt to fail when child closes stdout")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Prompt hung until context deadline instead of terminating transport: %v", err)
	}

	select {
	case <-client.transport.Done():
	case <-time.After(2 * time.Second):
		t.Fatalf("expected Transport.Done() to close promptly after stdout EOF")
	}
}

func TestProbeBinaryPassive(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	res := ProbeBinary(ctx, "definitely-not-a-real-acp-binary-xyz-999")
	if res.Available {
		t.Fatalf("expected nonexistent binary to report Available=false")
	}

	res = ProbeBinary(ctx, os.Args[0])
	if !res.Available || res.ResolvedPath == "" {
		t.Fatalf("expected executable path to report Available=true, got %+v", res)
	}

	tmp := filepath.Join(t.TempDir(), "not-exec")
	if err := os.WriteFile(tmp, []byte("#!/bin/sh\nexit 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res = ProbeBinary(ctx, tmp)
	if res.Available {
		t.Fatalf("expected non-executable file to report Available=false")
	}
}

func TestACPClientUsesSessionResumeWhenLoadSessionFalse(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client := spawnFakeACPClient(t, "resume_only", ClientOptions{})
	if _, err := client.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if _, err := client.LoadSession(ctx, "sess-resumable", t.TempDir(), nil); err != nil {
		t.Fatalf("LoadSession should fall back to session/resume when loadSession=false and resume capability is advertised: %v", err)
	}
}

func TestACPTransportCloseBoundedAndRaceFree(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix shell required")
	}
	tr, err := SpawnTransport(context.Background(), ProcessSpec{
		Command: "/bin/sh",
		Args: []string{
			"-c",
			`(setsid sleep 30 </dev/null &) ; printf '{"jsonrpc":"2.0","method":"ready"}\n' ; exec sleep 30`,
		},
	})
	if err != nil {
		t.Fatalf("SpawnTransport: %v", err)
	}
	ready := make(chan struct{}, 1)
	tr.SetHandlers(nil, func(method string, _ json.RawMessage) {
		if method == "ready" {
			select {
			case ready <- struct{}{}:
			default:
			}
		}
	}, nil)
	tr.Start()
	select {
	case <-ready:
	case <-time.After(3 * time.Second):
		_ = tr.Close()
		t.Fatal("timed out waiting for ready notification from ACP transport")
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 20 {
			_ = tr.Notify(context.Background(), "ping", nil)
		}
	}()
	start := time.Now()
	_ = tr.Close()
	wg.Wait()
	if elapsed := time.Since(start); elapsed > 6*time.Second {
		t.Fatalf("Transport.Close hung for %v when detached grandchild held stdio", elapsed)
	}
}

var fakeAgentModes = map[string][]string{
	"cursor_modes":      {"agent", "ask", "plan"},
	"fx_modes":          {"auto", "ask", "full-access"},
	"fx_modes_no_flag":  {"auto", "ask", "full-access"},
	"antigravity_modes": {"default", "accept-edits", "plan"},
	"kiro_modes":        {"on", "off"},
}

func fakeModeOptionID(scenario string) string {
	if scenario == "kiro_modes" {
		return "autopilot"
	}
	return "mode"
}

func fakeModelOption(models ...string) map[string]any {
	choices := make([]map[string]string, len(models))
	for i, model := range models {
		choices[i] = map[string]string{"value": "acp-model-" + strings.ToLower(model), "name": "ACP Model " + model}
	}
	return map[string]any{
		"id": "model", "name": "Model", "category": "model", "type": "select",
		"currentValue": "acp-model-a", "options": choices,
	}
}

func fakeEffortOption(current string) map[string]any {
	return map[string]any{
		"id": "effort", "name": "Effort", "category": "thought_level", "type": "select",
		"currentValue": current,
		"options": []map[string]string{
			{"value": "low", "name": "Low"},
			{"value": "medium", "name": "Medium"},
			{"value": "high", "name": "High"},
		},
	}
}

func fakeModeOptions(scenario, mode string) []map[string]any {
	modes := fakeAgentModes[scenario]
	choices := make([]map[string]any, len(modes))
	for i, m := range modes {
		choices[i] = map[string]any{"value": m, "name": m}
	}
	return []map[string]any{
		fakeModelOption("A"),
		{"id": fakeModeOptionID(scenario), "name": "Mode", "category": "mode", "type": "select", "currentValue": mode, "options": choices},
	}
}

func fakeStartMode(scenario string) string {
	if scenario == "cursor_modes" {
		if slices.Contains(os.Args, "--force") {
			return "agent"
		}
		if i := slices.Index(os.Args, "--mode"); i >= 0 && i+1 < len(os.Args) {
			return os.Args[i+1]
		}
		return fakeAgentModes[scenario][0]
	}
	if !strings.HasPrefix(scenario, "fx_modes") && scenario != "kiro_modes" {
		return fakeAgentModes[scenario][0]
	}
	if i := slices.Index(os.Args, "--permission-mode"); scenario == "fx_modes" && i >= 0 && i+1 < len(os.Args) {
		return os.Args[i+1]
	}
	if saved, err := os.ReadFile(os.Getenv("ACP_HELPER_SAVED_MODE")); err == nil {
		return string(saved)
	}
	return fakeAgentModes[scenario][0]
}

func runFakeACPAgent(scenario string) {
	reader := bufio.NewScanner(os.Stdin)
	reader.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	var writeMu sync.Mutex
	send := func(v any) {
		b, _ := json.Marshal(v)
		writeMu.Lock()
		_, _ = os.Stdout.Write(append(b, '\n'))
		writeMu.Unlock()
	}

	sendResult := func(id json.RawMessage, value any) {
		result, _ := json.Marshal(value)
		send(RPCMessage{JSONRPC: JSONRPCVersion, ID: id, Result: result})
	}

	var respMu sync.Mutex
	pendingClientReqs := make(map[string]chan RPCMessage)
	var nextAgentReqID int64 = 100

	callClient := func(method string, params any) RPCMessage {
		respMu.Lock()
		nextAgentReqID++
		id := nextAgentReqID
		idRaw, _ := json.Marshal(id)
		key := canonicalIDKey(idRaw)
		ch := make(chan RPCMessage, 1)
		pendingClientReqs[key] = ch
		respMu.Unlock()

		paramsRaw, _ := json.Marshal(params)
		send(RPCMessage{
			JSONRPC: JSONRPCVersion,
			ID:      idRaw,
			Method:  method,
			Params:  paramsRaw,
		})
		return <-ch
	}

	sendUpdate := func(sessionID string, update any) {
		updRaw, _ := json.Marshal(update)
		paramsRaw, _ := json.Marshal(SessionNotification{
			SessionID: sessionID,
			Update:    updRaw,
		})
		send(RPCMessage{
			JSONRPC: JSONRPCVersion,
			Method:  MethodSessionUpdate,
			Params:  paramsRaw,
		})
	}

	var cancelMu sync.Mutex
	var cancelCh chan struct{}
	var offeredServers json.RawMessage
	authenticated := false
	modes := fakeAgentModes[scenario]
	agentMode := ""

	for reader.Scan() {
		line := strings.TrimSpace(reader.Text())
		if line == "" {
			continue
		}
		var msg RPCMessage
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}

		if msg.Method == "" && len(msg.ID) > 0 {
			key := canonicalIDKey(msg.ID)
			respMu.Lock()
			ch := pendingClientReqs[key]
			delete(pendingClientReqs, key)
			respMu.Unlock()
			if ch != nil {
				ch <- msg
			}
			continue
		}

		if msg.Method == MethodSessionCancel {
			cancelMu.Lock()
			if cancelCh != nil {
				select {
				case <-cancelCh:
				default:
					close(cancelCh)
				}
			}
			cancelMu.Unlock()
			continue
		}

		if msg.Method == MethodSessionNew || msg.Method == MethodSessionLoad || msg.Method == MethodSessionFork {
			var params struct {
				MCPServers json.RawMessage `json:"mcpServers"`
			}
			_ = json.Unmarshal(msg.Params, &params)
			offeredServers = params.MCPServers
		}

		switch msg.Method {
		case MethodInitialize:
			var result any
			if scenario == "v2_minimal" {
				result = map[string]any{
					"protocolVersion": 2,
					"info":            map[string]any{"name": "fake-v2", "version": "2.0.0"},
					"capabilities":    map[string]any{},
				}
			} else if scenario == "echo_http" || scenario == "echo_context" {
				result = map[string]any{
					"protocolVersion": 1,
					"agentCapabilities": map[string]any{
						"loadSession":         true,
						"mcpCapabilities":     map[string]bool{"http": true},
						"sessionCapabilities": map[string]any{"fork": map[string]any{}},
					},
				}
			} else if scenario == "auth_required" {
				result = map[string]any{
					"protocolVersion":   1,
					"agentInfo":         map[string]any{"name": "fake-auth", "version": "1.0.0"},
					"agentCapabilities": map[string]any{},
					"authMethods": []map[string]any{
						{"id": "agent-login", "name": "Agent login"},
						{"id": "api-key", "name": "API key"},
					},
				}
			} else if scenario == "resume_only" {
				result = map[string]any{
					"protocolVersion": 1,
					"agentInfo":       map[string]any{"name": "fake-resume-only", "version": "1.0.0"},
					"agentCapabilities": map[string]any{
						"loadSession": false,
						"sessionCapabilities": map[string]any{
							"resume": map[string]any{},
						},
					},
				}
			} else {
				result = map[string]any{
					"protocolVersion": 1,
					"agentInfo":       map[string]any{"name": "fake-acp-agent", "version": "1.0.0"},
					"agentCapabilities": map[string]any{
						"loadSession": true,
						"promptCapabilities": map[string]any{
							"image":           true,
							"audio":           scenario == "echo_audio_prompt",
							"embeddedContext": true,
						},
						"mcpCapabilities": map[string]any{
							"stdio": true,
						},
					},
				}
			}
			sendResult(msg.ID, result)

		case MethodAuthenticate:
			var req AuthenticateRequest
			_ = json.Unmarshal(msg.Params, &req)
			authenticated = req.MethodID == "agent-login"
			sendResult(msg.ID, map[string]any{})

		case MethodSessionNew:
			if scenario == "auth_required" && !authenticated {
				send(RPCMessage{JSONRPC: JSONRPCVersion, ID: msg.ID, Error: &RPCError{Code: ErrCodeAuthRequired, Message: "Authentication required"}})
				continue
			}
			if len(modes) > 0 {
				agentMode = fakeStartMode(scenario)
				payload := map[string]any{"sessionId": "sess-modes-1", "configOptions": fakeModeOptions(scenario, agentMode)}
				if scenario == "cursor_modes" {
					payload["modes"] = map[string]any{
						"currentModeId": agentMode,
						"availableModes": []map[string]any{
							{"id": "agent", "name": "Agent"},
							{"id": "plan", "name": "Plan"},
							{"id": "ask", "name": "Ask"},
						},
					}
				}
				sendResult(msg.ID, payload)
				continue
			}
			var res map[string]any
			if scenario == "config_options" {
				res = map[string]any{
					"sessionId": "sess-cfg-1",
					"configOptions": []map[string]any{
						fakeModelOption("A", "B"),
						fakeEffortOption("medium"),
						{
							"id":           "mode",
							"name":         "Mode",
							"category":     "mode",
							"type":         "select",
							"currentValue": "build",
							"options": []map[string]any{
								{"value": "build", "name": "Build"},
								{"value": "plan", "name": "Plan"},
							},
						},
						{
							"id":           "fast",
							"name":         "Fast",
							"type":         "boolean",
							"currentValue": false,
						},
					},
				}
			} else if scenario == "model_switch_noop" {
				res = map[string]any{
					"sessionId": "sess-noop-1",
					"configOptions": []map[string]any{
						fakeModelOption("A", "B"),
					},
				}
			} else if scenario == "config_options_bool_thinking" {
				res = map[string]any{
					"sessionId": "sess-bool-1",
					"configOptions": []map[string]any{
						fakeModelOption("A"),
						{
							"id":           "thinking",
							"name":         "Extended Thinking",
							"category":     "thinking",
							"type":         "boolean",
							"currentValue": false,
						},
					},
				}
			} else {
				res = map[string]any{
					"sessionId": "sess-1",
					"modes": map[string]any{
						"currentModeId": "code",
						"availableModes": []map[string]any{
							{"id": "code", "name": "Code"},
							{"id": "plan", "name": "Plan"},
						},
					},
					"models": map[string]any{
						"currentModelId": "model-default",
						"availableModels": []map[string]any{
							{"modelId": "model-default", "name": "Default Model"},
							{"modelId": "model-fast", "name": "Fast Model"},
						},
					},
				}
			}
			sendResult(msg.ID, res)

		case MethodSessionSetConfigOption:
			var req SetSessionConfigOptionRequest
			_ = json.Unmarshal(msg.Params, &req)
			if len(modes) > 0 {
				value, _ := req.Value.(string)
				if req.ConfigID != fakeModeOptionID(scenario) || !slices.Contains(modes, value) {
					send(RPCMessage{JSONRPC: JSONRPCVersion, ID: msg.ID, Error: &RPCError{Code: -32602, Message: "unknown mode " + value}})
					continue
				}
				agentMode = value
				if saved := os.Getenv("ACP_HELPER_SAVED_MODE"); strings.HasPrefix(scenario, "fx_modes") && saved != "" {
					_ = os.WriteFile(saved, []byte(value), 0o600)
				}
				sendResult(msg.ID, map[string]any{"configOptions": fakeModeOptions(scenario, agentMode)})
				continue
			}
			if scenario == "model_switch_noop" {
				sendResult(msg.ID, map[string]any{"configOptions": []map[string]any{fakeModelOption("A", "B")}})
				continue
			}
			valRaw, _ := json.Marshal(req.Value)
			var res map[string]any
			if scenario == "config_options_bool_thinking" {
				res = map[string]any{
					"configOptions": []map[string]any{
						fakeModelOption("A"),
						{
							"id":           "thinking",
							"name":         "Extended Thinking",
							"category":     "thinking",
							"type":         "boolean",
							"currentValue": json.RawMessage(valRaw),
						},
					},
				}
			} else {
				res = map[string]any{
					"configOptions": []map[string]any{
						fakeModelOption("A", "B"),
						fakeEffortOption("high"),
						{
							"id":           req.ConfigID,
							"name":         req.ConfigID,
							"type":         req.Type,
							"currentValue": json.RawMessage(valRaw),
						},
					},
				}
			}
			sendResult(msg.ID, res)

		case MethodSessionLoad:
			if scenario == "resume_only" {
				send(RPCMessage{JSONRPC: JSONRPCVersion, ID: msg.ID, Error: NewRPCError(ErrCodeMethodNotFound, "session/load not supported")})
				continue
			}
			if scenario == "load_errors" {
				var req LoadSessionRequest
				_ = json.Unmarshal(msg.Params, &req)
				rejection := &RPCError{Code: ErrCodeAuthRequired, Message: "sign in first"}
				if req.SessionID == "sess-gone" {
					rejection = &RPCError{Code: -32602, Message: "unknown session"}
				}
				send(RPCMessage{JSONRPC: JSONRPCVersion, ID: msg.ID, Error: rejection})
				continue
			}
			sendResult(msg.ID, map[string]any{})

		case MethodSessionFork:
			sendResult(msg.ID, map[string]string{"sessionId": "forked"})
		case MethodSessionResume:
			sendResult(msg.ID, map[string]any{})

		case MethodSessionSetMode, MethodSessionSetModel:
			if scenario == "reject_model" && msg.Method == MethodSessionSetModel {
				send(RPCMessage{JSONRPC: JSONRPCVersion, ID: msg.ID, Error: &RPCError{Code: -32603, Message: "model is not available"}})
				continue
			}
			if scenario == "model_switch_unsupported" && msg.Method == MethodSessionSetModel {
				send(RPCMessage{JSONRPC: JSONRPCVersion, ID: msg.ID, Error: NewRPCError(ErrCodeMethodNotFound, "session/set_model not supported")})
				continue
			}
			sendResult(msg.ID, map[string]any{})

		case MethodSessionPrompt:
			offered := slices.Clone(offeredServers)
			mode := agentMode
			// Handle prompt asynchronously so we keep reading client responses and session/cancel!
			idCopy := append(json.RawMessage(nil), msg.ID...)
			paramsCopy := append(json.RawMessage(nil), msg.Params...)
			go func() {
				var req PromptRequest
				_ = json.Unmarshal(paramsCopy, &req)
				text := ""
				if len(req.Prompt) > 0 {
					text = req.Prompt[0].Text
				}

				sendText := func(text string) {
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]any{"type": "text", "text": text},
					})
				}

				if scenario == "echo_mcp" || scenario == "echo_http" {
					sendText(string(offered))
					sendResult(idCopy, PromptResponse{StopReason: StopReasonEndTurn})
					return
				}
				if scenario == "echo_env" {
					encoded, _ := json.Marshal(map[string]string{
						provider.ToolServerURLEnv:   os.Getenv(provider.ToolServerURLEnv),
						provider.ToolServerTokenEnv: os.Getenv(provider.ToolServerTokenEnv),
						provider.ToolExposureEnv:    os.Getenv(provider.ToolExposureEnv),
						provider.ACPMCPBinEnv:       os.Getenv(provider.ACPMCPBinEnv),
						"GH_TOKEN":                  os.Getenv("GH_TOKEN"),
						"GITHUB_TOKEN":              os.Getenv("GITHUB_TOKEN"),
						"GH_ENTERPRISE_TOKEN":       os.Getenv("GH_ENTERPRISE_TOKEN"),
						"GITHUB_ENTERPRISE_TOKEN":   os.Getenv("GITHUB_ENTERPRISE_TOKEN"),
						"GH_HOST":                   os.Getenv("GH_HOST"),
					})
					sendText(string(encoded))
					sendResult(idCopy, PromptResponse{StopReason: StopReasonEndTurn})
					return
				}

				if rawSpec, ok := strings.CutPrefix(text, "ask_permission_json:"); ok {
					var spec struct {
						Updates  []map[string]any `json:"updates"`
						Request  map[string]any   `json:"request"`
						Requests []map[string]any `json:"requests"`
					}
					_ = json.Unmarshal([]byte(rawSpec), &spec)
					for _, upd := range spec.Updates {
						sendUpdate(req.SessionID, upd)
					}
					reqs := spec.Requests
					if len(reqs) == 0 && spec.Request != nil {
						reqs = []map[string]any{spec.Request}
					}
					for _, permReq := range reqs {
						if _, hasSession := permReq["sessionId"]; !hasSession {
							permReq["sessionId"] = req.SessionID
						}
						reply := callClient(MethodSessionRequestPermission, permReq)
						sendText(string(reply.Result))
					}
					sendResult(idCopy, PromptResponse{StopReason: StopReasonEndTurn})
					return
				}

				if len(modes) > 0 {
					if strings.Contains(text, "switch to auto") {
						sendUpdate(req.SessionID, map[string]any{"sessionUpdate": "config_option_update", "configOptions": fakeModeOptions(scenario, "auto")})
					}
					if scenario == "antigravity_modes" && slices.Contains(os.Args, "--dangerously-skip-permissions") {
						sendText("skip ")
					}
					if scenario == "cursor_modes" && slices.Contains(os.Args, "--force") {
						sendText("force ")
					}
					sendText("mode=" + mode)
					sendResult(idCopy, PromptResponse{StopReason: StopReasonEndTurn})
					return
				}

				if scenario == "echo_context" && text == "/compact" {
					sendUpdate(req.SessionID, map[string]any{"sessionUpdate": "compaction_update", "status": "completed"})
				}
				if scenario == "full_updates_and_limits" {
					sendUpdate("sess-foreign", map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"messageId":     "m-foreign",
						"content":       map[string]any{"type": "text", "text": "LEAKED"},
					})
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"messageId":     "m1",
						"content":       map[string]any{"type": "text", "text": "draft"},
					})
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "agent_message",
						"messageId":     "m1",
						"content": []map[string]any{
							{"type": "text", "text": "final line 1"},
							{"type": "text", "text": "final line 2"},
						},
					})
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"messageId":     "m1",
						"content":       map[string]any{"type": "text", "text": " + suffix"},
					})
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "agent_thought",
						"messageId":     "th1",
						"content":       []map[string]any{{"type": "text", "text": "thought one draft"}},
					})
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "agent_thought",
						"messageId":     "th2",
						"content":       []map[string]any{{"type": "text", "text": "thought two"}},
					})
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "agent_thought",
						"messageId":     "th1",
						"content":       []map[string]any{{"type": "text", "text": "thought one final"}},
					})
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "user_message",
						"messageId":     "u1",
						"content":       []map[string]any{{"type": "text", "text": "normalized prompt"}},
					})
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "tool_call",
						"toolCallId":    "tc-open",
						"title":         "still running",
						"kind":          "execute",
						"status":        "in_progress",
					})
					stop := StopReasonMaxTokens
					if strings.Contains(text, "max_turn_requests") {
						stop = StopReasonMaxTurnRequests
					}
					sendResult(idCopy, PromptResponse{StopReason: stop})
					return
				}
				if scenario == "interleaved_chunks" {
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"messageId":     "msg-a",
						"content":       map[string]any{"type": "text", "text": "first"},
					})
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"messageId":     "msg-b",
						"content":       map[string]any{"type": "text", "text": "second"},
					})
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"messageId":     "msg-a",
						"content":       map[string]any{"type": "text", "text": "third"},
					})
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "agent_thought_chunk",
						"messageId":     "th-a",
						"content":       map[string]any{"type": "text", "text": "think1"},
					})
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "agent_thought_chunk",
						"messageId":     "th-b",
						"content":       map[string]any{"type": "text", "text": "think2"},
					})
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "agent_thought_chunk",
						"messageId":     "th-a",
						"content":       map[string]any{"type": "text", "text": "think3"},
					})
					sendResult(idCopy, PromptResponse{StopReason: StopReasonEndTurn})
					return
				}
				if scenario == "mcp_backfill" {
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "tool_call",
						"toolCallId":    "tc-direct",
						"name":          "mcp__xo-code__task_status",
						"status":        "completed",
						"rawInput":      map[string]any{"taskId": "t1"},
						"rawOutput":     "direct-t1-output",
					})
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "tool_call",
						"toolCallId":    "tc-backfill",
						"name":          "mcp__xo-code__task_status",
						"status":        "completed",
						"rawInput":      map[string]any{"taskId": "t2"},
					})
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "tool_call",
						"toolCallId":    "tc-mismatch",
						"name":          "mcp__xo-code__task_status",
						"status":        "completed",
						"rawInput":      map[string]any{"taskId": "t-other"},
					})
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "tool_call",
						"toolCallId":    "tc-bigint",
						"name":          "mcp__xo-code__task_status",
						"status":        "completed",
						"rawInput":      json.RawMessage(`{"id":9007199254740993}`),
					})
					sendResult(idCopy, PromptResponse{StopReason: StopReasonEndTurn})
					return
				}
				if scenario == "echo_prompt" || scenario == "echo_audio_prompt" || scenario == "echo_context" {
					blocks, _ := json.Marshal(req.Prompt)
					sendText(string(blocks))
					sendResult(idCopy, PromptResponse{StopReason: StopReasonEndTurn})
					return
				}

				switch text {
				case "stream_all":
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "available_commands_update",
						"availableCommands": []map[string]any{
							{"name": "review", "description": "Review code"},
						},
					})
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "current_mode_update",
						"currentModeId": "code",
					})
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "agent_thought_chunk",
						"content":       map[string]any{"type": "text", "text": "Thinking step 1."},
					})
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "plan",
						"entries": []map[string]any{
							{"content": "Inspect files", "priority": "high", "status": "completed"},
							{"content": "Apply fix", "priority": "medium", "status": "in_progress"},
						},
					})
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "tool_call",
						"toolCallId":    "tc-1",
						"title":         "Run `go test`",
						"kind":          "execute",
						"status":        "in_progress",
						"rawInput":      map[string]any{"command": "go test ./..."},
					})
					for _, update := range []string{"tool_call", "tool_call_update"} {
						sendUpdate(req.SessionID, map[string]any{
							"sessionUpdate": update,
							"toolCallId":    "tc-edit",
							"title":         "edit",
							"kind":          "edit",
							"status":        "completed",
							"content": []map[string]any{
								{"type": "diff", "path": "/repo/main.go", "oldText": "beta", "newText": "BETA"},
							},
						})
					}
					for id, kind := range map[string]string{"tc-read": "read", "tc-search": "search", "tc-fetch": "fetch"} {
						sendUpdate(req.SessionID, map[string]any{
							"sessionUpdate": "tool_call",
							"toolCallId":    id,
							"title":         kind,
							"kind":          kind,
							"status":        "completed",
						})
					}
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "tool_call_update",
						"toolCallId":    "tc-1",
						"status":        "completed",
						"content": []map[string]any{
							{"type": "content", "content": map[string]any{"type": "text", "text": "ok all passed"}},
						},
					})
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "agent_thought_chunk",
						"content":       map[string]any{"type": "text", "text": " Step 2."},
					})
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "plan",
						"entries": []map[string]any{
							{"content": "Inspect files", "priority": "high", "status": "completed"},
							{"content": "Apply fix", "priority": "medium", "status": "completed"},
						},
					})
					sendText("Hello ")
					sendText("from ACP!")
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "usage_update",
						"used":          1200,
						"size":          200000,
						"cost":          map[string]any{"amount": 0.5, "currency": "USD"},
					})
					sendResult(idCopy, PromptResponse{
						StopReason: StopReasonEndTurn,
						Usage:      &Usage{TotalTokens: 5000, InputTokens: 4000, OutputTokens: 1000},
					})

				case "ask_permission":
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "tool_call",
						"toolCallId":    "tc-perm",
						"title":         "Run `rm -rf build`",
						"kind":          "execute",
						"status":        "pending",
						"rawInput":      map[string]any{"command": "rm -rf build"},
					})
					reply := callClient(MethodSessionRequestPermission, map[string]any{
						"sessionId": req.SessionID,
						"toolCall": map[string]any{
							"toolCallId": "tc-perm",
							"title":      "Run `rm -rf build`",
							"kind":       "execute",
						},
						"options": []map[string]any{
							{"optionId": "native_allow_once_42", "name": "Allow once", "kind": "allow_once"},
							{"optionId": "native_reject_once_99", "name": "Deny", "kind": "reject_once"},
						},
					})
					var permResp RequestPermissionResponse
					_ = json.Unmarshal(reply.Result, &permResp)
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "tool_call_update",
						"toolCallId":    "tc-perm",
						"status":        "completed",
					})
					msgText := fmt.Sprintf("approved:%s", permResp.Outcome.OptionID)
					if permResp.Outcome.Outcome != "selected" {
						msgText = fmt.Sprintf("outcome:%s", permResp.Outcome.Outcome)
					}
					sendText(msgText)
					sendResult(idCopy, PromptResponse{StopReason: StopReasonEndTurn})

				case "ask_permission_no_reject":
					reply := callClient(MethodSessionRequestPermission, map[string]any{
						"sessionId": req.SessionID,
						"toolCall": map[string]any{
							"toolCallId": "tc-perm-2",
							"title":      "Write file",
							"kind":       "edit",
						},
						"options": []map[string]any{
							{"optionId": "allow_only_opt", "name": "Allow", "kind": "allow_once"},
						},
					})
					var permResp RequestPermissionResponse
					_ = json.Unmarshal(reply.Result, &permResp)
					sendText(fmt.Sprintf("outcome:%s", permResp.Outcome.Outcome))
					sendResult(idCopy, PromptResponse{StopReason: StopReasonEndTurn})

				case "ask_permission_allow_always":
					reply := callClient(MethodSessionRequestPermission, map[string]any{
						"sessionId": req.SessionID,
						"toolCall":  map[string]any{"toolCallId": "tc-perm-3", "title": "Write file", "kind": "edit"},
						"options": []map[string]any{
							{"optionId": "persist_opt", "name": "Always allow", "kind": "allow_always"},
							{"optionId": "once_opt", "name": "Allow once", "kind": "allow_once"},
						},
					})
					var permResp RequestPermissionResponse
					_ = json.Unmarshal(reply.Result, &permResp)
					sendText("approved:" + permResp.Outcome.OptionID)
					sendResult(idCopy, PromptResponse{StopReason: StopReasonEndTurn})

				case "ask_permission_colliding_ids":
					outcomes := make([]string, 0, 3)
					for i, options := range [][]map[string]any{
						{
							{"optionId": "decline", "name": "Allow", "kind": "allow_once"},
							{"optionId": "deny_opt", "name": "Deny", "kind": "reject_once"},
						},
						{
							{"optionId": "ok_opt", "name": "Allow", "kind": "allow_once"},
							{"optionId": "decline", "name": "Allow for project", "kind": "allow_for_project"},
						},
						{
							{"optionId": "never_opt", "name": "Always reject", "kind": "reject_always"},
							{"optionId": "reject_once_opt", "name": "Reject once", "kind": "reject_once"},
						},
					} {
						reply := callClient(MethodSessionRequestPermission, map[string]any{
							"sessionId": req.SessionID,
							"toolCall":  map[string]any{"toolCallId": fmt.Sprintf("tc-collide-%d", i), "title": "Write file", "kind": "edit"},
							"options":   options,
						})
						var permResp RequestPermissionResponse
						_ = json.Unmarshal(reply.Result, &permResp)
						outcomes = append(outcomes, cmp.Or(permResp.Outcome.OptionID, permResp.Outcome.Outcome))
					}
					sendText(strings.Join(outcomes, ","))
					sendResult(idCopy, PromptResponse{StopReason: StopReasonEndTurn})

				case "slow_wait_cancel":
					ch := make(chan struct{})
					cancelMu.Lock()
					cancelCh = ch
					cancelMu.Unlock()

					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "tool_call",
						"toolCallId":    "tc-slow",
						"title":         "Long running command",
						"kind":          "execute",
						"status":        "in_progress",
					})
					sendText("starting...")
					select {
					case <-ch:
						sendResult(idCopy, PromptResponse{StopReason: StopReasonCancelled})
					case <-time.After(5 * time.Second):
						sendResult(idCopy, PromptResponse{StopReason: StopReasonEndTurn})
					}

				case "probe_client_methods":
					fsReply := callClient(MethodFSReadTextFile, map[string]any{
						"sessionId": req.SessionID,
						"path":      "hello.txt",
					})
					termReply := callClient(MethodTerminalCreate, map[string]any{
						"sessionId": req.SessionID,
						"command":   "echo hi",
					})
					fsCode, termCode := 0, 0
					if fsReply.Error != nil {
						fsCode = fsReply.Error.Code
					}
					if termReply.Error != nil {
						termCode = termReply.Error.Code
					}
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content": map[string]any{
							"type": "text",
							"text": fmt.Sprintf("fs:%d terminal:%d", fsCode, termCode),
						},
					})
					sendResult(idCopy, PromptResponse{StopReason: StopReasonEndTurn})

				case "crash_now":
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "tool_call",
						"toolCallId":    "tc-crash",
						"title":         "Crashing tool",
						"kind":          "execute",
						"status":        "in_progress",
					})
					_, _ = fmt.Fprintln(os.Stderr, "fatal boom-stderr")
					os.Exit(42)

				case "malformed_stdout":
					writeMu.Lock()
					_, _ = os.Stdout.WriteString("not-valid-json-frame\n")
					writeMu.Unlock()
					time.Sleep(2 * time.Second)

				case "close_stdout_wait_stdin":
					_ = os.Stdout.Close()

				case "split_message_ids":
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"messageId":     "m1",
						"content":       map[string]any{"type": "text", "text": "First part."},
					})
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"messageId":     "m2",
						"content":       map[string]any{"type": "text", "text": "Second part."},
					})
					sendResult(idCopy, PromptResponse{StopReason: StopReasonEndTurn})

				case "text_before_tool":
					sendText("Checking tests first.")
					sendUpdate(req.SessionID, map[string]any{
						"sessionUpdate": "tool_call",
						"toolCallId":    "tc-order",
						"title":         "Run go test",
						"kind":          "execute",
						"status":        "completed",
						"rawInput":      map[string]any{"command": "go test ./..."},
					})
					sendText(" All green.")
					sendResult(idCopy, PromptResponse{StopReason: StopReasonEndTurn})

				case "fs_roundtrip":
					writeReply := callClient(MethodFSWriteTextFile, map[string]any{
						"sessionId": req.SessionID,
						"path":      "sub/out.txt",
						"content":   "hello-fs",
					})
					readReply := callClient(MethodFSReadTextFile, map[string]any{
						"sessionId": req.SessionID,
						"path":      "sub/out.txt",
					})
					var rd ReadTextFileResponse
					_ = json.Unmarshal(readReply.Result, &rd)
					status := "ok"
					if writeReply.Error != nil {
						status = fmt.Sprintf("write_err:%d", writeReply.Error.Code)
					} else if readReply.Error != nil {
						status = fmt.Sprintf("read_err:%d", readReply.Error.Code)
					}
					sendText(status + ":" + rd.Content)
					sendResult(idCopy, PromptResponse{StopReason: StopReasonEndTurn})

				default:
					sendResult(idCopy, PromptResponse{StopReason: StopReasonEndTurn})
				}
			}()

		default:
			send(RPCMessage{
				JSONRPC: JSONRPCVersion,
				ID:      msg.ID,
				Error:   NewRPCError(ErrCodeMethodNotFound, "unknown method: "+msg.Method),
			})
		}
	}
}

type signalingPipeWriter struct {
	w       *io.PipeWriter
	started chan struct{}
	once    sync.Once
}

func (s *signalingPipeWriter) Write(p []byte) (int, error) {
	s.once.Do(func() { close(s.started) })
	return s.w.Write(p)
}

func (s *signalingPipeWriter) Close() error {
	return s.w.Close()
}

func TestACPTransportCloseUnblocksBlockedWriter(t *testing.T) {
	t.Parallel()
	inR, inW := io.Pipe()
	defer func() { _ = inW.Close() }()
	outR, outW := io.Pipe()
	defer func() { _ = outR.Close() }()

	writing := make(chan struct{})
	writer := &signalingPipeWriter{w: outW, started: writing}
	tr := NewTransport(inR, writer)

	writeDone := make(chan error, 1)
	go func() {
		writeDone <- tr.Notify(context.Background(), "blocked", map[string]string{"payload": "fill"})
	}()

	select {
	case <-writing:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for write to block")
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- tr.Close()
	}()

	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close deadlocked waiting for blocked writer mutex")
	}

	select {
	case err := <-writeDone:
		if err == nil {
			t.Fatal("expected blocked write to fail after Close")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked write did not unblock after Close")
	}
}

func TestACPTransportDeadlinesApplyWhileTheAgentStopsReading(t *testing.T) {
	t.Parallel()
	inR, inW := io.Pipe()
	defer func() { _ = inW.Close() }()
	outR, outW := io.Pipe()
	defer func() { _ = outR.Close() }()

	writing := make(chan struct{})
	tr := NewTransport(inR, &signalingPipeWriter{w: outW, started: writing})
	defer func() { _ = tr.Close() }()

	promptCtx, cancelPrompt := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancelPrompt()
	promptDone := make(chan error, 1)
	go func() {
		promptDone <- tr.Call(promptCtx, MethodSessionPrompt, map[string]string{"sessionId": "s1"}, nil)
	}()
	select {
	case <-writing:
	case <-time.After(2 * time.Second):
		t.Fatal("prompt never reached the agent's input")
	}

	cancelCtx, cancelCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancelCancel()
	cancelDone := make(chan error, 1)
	go func() { cancelDone <- tr.Notify(cancelCtx, MethodSessionCancel, map[string]string{"sessionId": "s1"}) }()

	for _, op := range []struct {
		name string
		ctx  context.Context
		done <-chan error
	}{
		{"session/cancel queued behind the prompt", cancelCtx, cancelDone},
		{"session/prompt the agent never read", promptCtx, promptDone},
	} {
		<-op.ctx.Done()
		select {
		case err := <-op.done:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%s returned %v, want its deadline", op.name, err)
			}
		case <-time.After(time.Second):
			t.Errorf("%s was still blocked a second after its deadline", op.name)
		}
	}
}
