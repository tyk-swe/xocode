package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type pipeAgent struct {
	reader *bufio.Scanner
	enc    *json.Encoder
	wmu    sync.Mutex
	inW    *io.PipeWriter
	outR   *io.PipeReader
	client *Client
}

func newPipeAgent(t *testing.T, opts ClientOptions, handler func(a *pipeAgent)) *pipeAgent {
	t.Helper()
	agentToClientR, agentToClientW := io.Pipe()
	clientToAgentR, clientToAgentW := io.Pipe()

	tr := NewTransport(agentToClientR, clientToAgentW)
	client := NewClient(tr, opts)
	client.Start()

	sc := bufio.NewScanner(clientToAgentR)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	pa := &pipeAgent{
		reader: sc,
		enc:    json.NewEncoder(agentToClientW),
		inW:    agentToClientW,
		outR:   clientToAgentR,
		client: client,
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = agentToClientW.Close() }()
		handler(pa)
	}()

	t.Cleanup(func() {
		_ = client.Close()
		_ = clientToAgentR.Close()
		_ = agentToClientW.Close()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	})
	return pa
}

func (a *pipeAgent) send(msg RPCMessage) {
	a.wmu.Lock()
	defer a.wmu.Unlock()
	_ = a.enc.Encode(msg)
}

func (a *pipeAgent) sendResult(id json.RawMessage, res any) {
	raw, _ := json.Marshal(res)
	a.send(RPCMessage{JSONRPC: JSONRPCVersion, ID: id, Result: raw})
}

func (a *pipeAgent) sendError(id json.RawMessage, code int, message string) {
	a.send(RPCMessage{JSONRPC: JSONRPCVersion, ID: id, Error: NewRPCError(code, message)})
}

func (a *pipeAgent) callClient(id int64, method string, params any) RPCMessage {
	raw, _ := json.Marshal(params)
	idRaw := json.RawMessage(strconv.FormatInt(id, 10))
	a.send(RPCMessage{JSONRPC: JSONRPCVersion, ID: idRaw, Method: method, Params: raw})
	for a.reader.Scan() {
		var msg RPCMessage
		if err := json.Unmarshal(a.reader.Bytes(), &msg); err != nil {
			continue
		}
		if string(msg.ID) == string(idRaw) && msg.Method == "" {
			return msg
		}
	}
	return RPCMessage{}
}

func TestACPClientV2NegotiationAndV1Fallback(t *testing.T) {
	t.Parallel()

	t.Run("negotiates v2 on first initialize", func(t *testing.T) {
		t.Parallel()
		var seenVersions []int
		var seenTerminalCap bool
		pa := newPipeAgent(t, ClientOptions{
			ClientTerminals: NewClientTerminals(t.TempDir()),
		}, func(a *pipeAgent) {
			for a.reader.Scan() {
				var msg RPCMessage
				if err := json.Unmarshal(a.reader.Bytes(), &msg); err != nil {
					continue
				}
				if msg.Method == MethodInitialize {
					var req InitializeRequest
					_ = json.Unmarshal(msg.Params, &req)
					seenVersions = append(seenVersions, req.ProtocolVersion)
					seenTerminalCap = req.ClientCapabilities.Terminal
					a.sendResult(msg.ID, map[string]any{
						"protocolVersion": 2,
						"agentInfo":       map[string]any{"name": "v2-agent", "version": "2.0.0"},
						"agentCapabilities": map[string]any{
							"sessionCapabilities": map[string]any{
								"resume": map[string]any{},
								"list":   map[string]any{},
							},
						},
					})
				}
			}
		})

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		resp, err := pa.client.Initialize(ctx)
		if err != nil {
			t.Fatalf("Initialize failed: %v", err)
		}
		if !slices.Equal(seenVersions, []int{ProtocolVersionV2}) {
			t.Fatalf("expected single v2 initialize request, got %v", seenVersions)
		}
		if !seenTerminalCap {
			t.Fatalf("expected clientCapabilities.terminal=true when ClientTerminals configured")
		}
		if resp.ProtocolGeneration != 2 || resp.ProtocolVersion != ProtocolVersionV2 {
			t.Fatalf("expected v2 response, got gen=%d ver=%d", resp.ProtocolGeneration, resp.ProtocolVersion)
		}
		if !pa.client.CanLoadSession() || !pa.client.CanListSessions() {
			t.Fatalf("expected resume/load and list capabilities from v2 initialize")
		}
	})

	t.Run("falls back to v1 on unsupported version RPC error", func(t *testing.T) {
		t.Parallel()
		var seenVersions []int
		pa := newPipeAgent(t, ClientOptions{}, func(a *pipeAgent) {
			for a.reader.Scan() {
				var msg RPCMessage
				if err := json.Unmarshal(a.reader.Bytes(), &msg); err != nil {
					continue
				}
				if msg.Method != MethodInitialize {
					continue
				}
				var req InitializeRequest
				_ = json.Unmarshal(msg.Params, &req)
				seenVersions = append(seenVersions, req.ProtocolVersion)
				if req.ProtocolVersion == ProtocolVersionV2 {
					a.sendError(msg.ID, ErrCodeInvalidParams, "unsupported protocol version: 2")
					continue
				}
				a.sendResult(msg.ID, map[string]any{
					"protocolVersion":   1,
					"agentInfo":         map[string]any{"name": "v1-agent", "version": "1.0.0"},
					"agentCapabilities": map[string]any{"loadSession": true},
				})
			}
		})

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		resp, err := pa.client.Initialize(ctx)
		if err != nil {
			t.Fatalf("Initialize fallback failed: %v", err)
		}
		if !slices.Equal(seenVersions, []int{ProtocolVersionV2, ProtocolVersionV1}) {
			t.Fatalf("expected v2 then v1 initialize requests, got %v", seenVersions)
		}
		if resp.ProtocolGeneration != 1 || resp.ProtocolVersion != ProtocolVersionV1 {
			t.Fatalf("expected v1 response after fallback, got gen=%d ver=%d", resp.ProtocolGeneration, resp.ProtocolVersion)
		}
		if !pa.client.CanLoadSession() {
			t.Fatalf("expected loadSession=true")
		}
	})

	t.Run("accepts v1 payload returned for v2 initialize request", func(t *testing.T) {
		t.Parallel()
		var seenVersions []int
		pa := newPipeAgent(t, ClientOptions{}, func(a *pipeAgent) {
			for a.reader.Scan() {
				var msg RPCMessage
				if err := json.Unmarshal(a.reader.Bytes(), &msg); err != nil {
					continue
				}
				if msg.Method == MethodInitialize {
					var req InitializeRequest
					_ = json.Unmarshal(msg.Params, &req)
					seenVersions = append(seenVersions, req.ProtocolVersion)
					a.sendResult(msg.ID, map[string]any{
						"protocolVersion":   1,
						"agentCapabilities": map[string]any{"loadSession": true},
					})
				}
			}
		})

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		resp, err := pa.client.Initialize(ctx)
		if err != nil {
			t.Fatalf("Initialize failed: %v", err)
		}
		if !slices.Equal(seenVersions, []int{ProtocolVersionV2}) {
			t.Fatalf("expected single v2 initialize request, got %v", seenVersions)
		}
		if resp.ProtocolGeneration != 1 || resp.ProtocolVersion != ProtocolVersionV1 {
			t.Fatalf("expected v1 generation from v1 payload, got gen=%d ver=%d", resp.ProtocolGeneration, resp.ProtocolVersion)
		}
	})
}

func TestACPClientSessionResumeVsLoadRouting(t *testing.T) {
	t.Parallel()

	t.Run("routes to session/resume when resume capability is advertised", func(t *testing.T) {
		t.Parallel()
		var calledMethod string
		pa := newPipeAgent(t, ClientOptions{}, func(a *pipeAgent) {
			for a.reader.Scan() {
				var msg RPCMessage
				if err := json.Unmarshal(a.reader.Bytes(), &msg); err != nil {
					continue
				}
				switch msg.Method {
				case MethodInitialize:
					a.sendResult(msg.ID, map[string]any{
						"protocolVersion": 2,
						"agentCapabilities": map[string]any{
							"sessionCapabilities": map[string]any{"resume": map[string]any{}},
						},
					})
				case MethodSessionResume, MethodSessionLoad:
					calledMethod = msg.Method
					a.sendResult(msg.ID, map[string]any{"sessionId": "native-123"})
				}
			}
		})

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := pa.client.Initialize(ctx); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		if _, err := pa.client.LoadSession(ctx, "native-123", t.TempDir(), nil); err != nil {
			t.Fatalf("LoadSession (resume): %v", err)
		}
		if calledMethod != MethodSessionResume {
			t.Fatalf("expected %s, got %s", MethodSessionResume, calledMethod)
		}
	})

	t.Run("routes to session/load when only loadSession is advertised", func(t *testing.T) {
		t.Parallel()
		var calledMethod string
		pa := newPipeAgent(t, ClientOptions{}, func(a *pipeAgent) {
			for a.reader.Scan() {
				var msg RPCMessage
				if err := json.Unmarshal(a.reader.Bytes(), &msg); err != nil {
					continue
				}
				switch msg.Method {
				case MethodInitialize:
					a.sendResult(msg.ID, map[string]any{
						"protocolVersion":   1,
						"agentCapabilities": map[string]any{"loadSession": true},
					})
				case MethodSessionLoad, MethodSessionResume:
					calledMethod = msg.Method
					a.sendResult(msg.ID, map[string]any{"sessionId": "native-456"})
				}
			}
		})

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := pa.client.Initialize(ctx); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		if !pa.client.CanLoadSession() {
			t.Fatalf("expected CanLoadSession=true")
		}
		if _, err := pa.client.LoadSession(ctx, "native-456", t.TempDir(), nil); err != nil {
			t.Fatalf("LoadSession: %v", err)
		}
		if calledMethod != MethodSessionLoad {
			t.Fatalf("expected %s, got %s", MethodSessionLoad, calledMethod)
		}
	})
}

func TestACPClientTerminalRPCsEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell test commands require unix sh")
	}
	t.Parallel()

	workspace := t.TempDir()
	outside := t.TempDir()
	symlinkEscape := filepath.Join(workspace, "escape-link")
	if err := os.Symlink(outside, symlinkEscape); err != nil {
		t.Fatalf("create symlink: %v", err)
	}

	terminals := NewClientTerminals(workspace)
	terminals.MaxConcurrent = 2

	type rpcResults struct {
		createOut      string
		exitCode       int
		truncated      bool
		truncatedOut   string
		escapeErrCode  int
		symlinkErrCode int
		limitErrCode   int
		killSignaled   bool
		releaseErr     *RPCError
		afterRelErr    *RPCError
	}
	resultsCh := make(chan rpcResults, 1)

	pa := newPipeAgent(t, ClientOptions{ClientTerminals: terminals}, func(a *pipeAgent) {
		var res rpcResults
		for a.reader.Scan() {
			var msg RPCMessage
			if err := json.Unmarshal(a.reader.Bytes(), &msg); err != nil {
				continue
			}
			if msg.Method == MethodInitialize {
				a.sendResult(msg.ID, map[string]any{"protocolVersion": 2})
				continue
			}
			if msg.Method != MethodSessionPrompt {
				continue
			}

			// 1. Create + wait_for_exit + output + release
			c1 := a.callClient(101, MethodTerminalCreate, map[string]any{
				"sessionId": "s1",
				"command":   "/bin/sh",
				"args":      []string{"-c", "printf 'hello-terminal'"},
			})
			var c1Resp TerminalCreateResponse
			_ = json.Unmarshal(c1.Result, &c1Resp)

			w1 := a.callClient(102, MethodTerminalWaitForExit, map[string]any{
				"sessionId":  "s1",
				"terminalId": c1Resp.TerminalID,
			})
			var w1Resp TerminalWaitForExitResponse
			_ = json.Unmarshal(w1.Result, &w1Resp)
			if w1Resp.ExitCode != nil {
				res.exitCode = *w1Resp.ExitCode
			}

			o1 := a.callClient(103, MethodTerminalOutput, map[string]any{
				"sessionId":  "s1",
				"terminalId": c1Resp.TerminalID,
			})
			var o1Resp TerminalOutputResponse
			_ = json.Unmarshal(o1.Result, &o1Resp)
			res.createOut = o1Resp.Output

			rel1 := a.callClient(104, MethodTerminalRelease, map[string]any{
				"sessionId":  "s1",
				"terminalId": c1Resp.TerminalID,
			})
			res.releaseErr = rel1.Error

			afterRel := a.callClient(105, MethodTerminalOutput, map[string]any{
				"sessionId":  "s1",
				"terminalId": c1Resp.TerminalID,
			})
			res.afterRelErr = afterRel.Error

			// 2. Output byte limit truncation
			c2 := a.callClient(106, MethodTerminalCreate, map[string]any{
				"sessionId":       "s1",
				"command":         "/bin/sh",
				"args":            []string{"-c", "printf '0123456789abcdefghij'"},
				"outputByteLimit": 8,
			})
			var c2Resp TerminalCreateResponse
			_ = json.Unmarshal(c2.Result, &c2Resp)
			_ = a.callClient(107, MethodTerminalWaitForExit, map[string]any{
				"sessionId":  "s1",
				"terminalId": c2Resp.TerminalID,
			})
			o2 := a.callClient(108, MethodTerminalOutput, map[string]any{
				"sessionId":  "s1",
				"terminalId": c2Resp.TerminalID,
			})
			var o2Resp TerminalOutputResponse
			_ = json.Unmarshal(o2.Result, &o2Resp)
			res.truncated = o2Resp.Truncated
			res.truncatedOut = o2Resp.Output
			_ = a.callClient(109, MethodTerminalRelease, map[string]any{
				"sessionId":  "s1",
				"terminalId": c2Resp.TerminalID,
			})

			// 3. Workspace escape rejection (.. and symlink)
			esc := a.callClient(110, MethodTerminalCreate, map[string]any{
				"sessionId": "s1",
				"command":   "/bin/sh",
				"args":      []string{"-c", "pwd"},
				"cwd":       "../outside",
			})
			if esc.Error != nil {
				res.escapeErrCode = esc.Error.Code
			}
			sym := a.callClient(111, MethodTerminalCreate, map[string]any{
				"sessionId": "s1",
				"command":   "/bin/sh",
				"args":      []string{"-c", "pwd"},
				"cwd":       "escape-link",
			})
			if sym.Error != nil {
				res.symlinkErrCode = sym.Error.Code
			}

			// 4. Concurrency limit and kill
			k1 := a.callClient(112, MethodTerminalCreate, map[string]any{
				"sessionId": "s1",
				"command":   "/bin/sh",
				"args":      []string{"-c", "sleep 30"},
			})
			var k1Resp TerminalCreateResponse
			_ = json.Unmarshal(k1.Result, &k1Resp)

			k2 := a.callClient(113, MethodTerminalCreate, map[string]any{
				"sessionId": "s1",
				"command":   "/bin/sh",
				"args":      []string{"-c", "sleep 30"},
			})
			var k2Resp TerminalCreateResponse
			_ = json.Unmarshal(k2.Result, &k2Resp)

			k3 := a.callClient(114, MethodTerminalCreate, map[string]any{
				"sessionId": "s1",
				"command":   "/bin/sh",
				"args":      []string{"-c", "sleep 30"},
			})
			if k3.Error != nil {
				res.limitErrCode = k3.Error.Code
			}

			_ = a.callClient(115, MethodTerminalKill, map[string]any{
				"sessionId":  "s1",
				"terminalId": k1Resp.TerminalID,
			})
			wk1 := a.callClient(116, MethodTerminalWaitForExit, map[string]any{
				"sessionId":  "s1",
				"terminalId": k1Resp.TerminalID,
			})
			var wk1Resp TerminalWaitForExitResponse
			_ = json.Unmarshal(wk1.Result, &wk1Resp)
			res.killSignaled = (wk1Resp.Signal != nil && *wk1Resp.Signal != "") || (wk1Resp.ExitCode != nil && *wk1Resp.ExitCode != 0)

			_ = a.callClient(117, MethodTerminalRelease, map[string]any{
				"sessionId":  "s1",
				"terminalId": k1Resp.TerminalID,
			})
			_ = a.callClient(118, MethodTerminalRelease, map[string]any{
				"sessionId":  "s1",
				"terminalId": k2Resp.TerminalID,
			})

			resultsCh <- res
			a.sendResult(msg.ID, PromptResponse{StopReason: StopReasonEndTurn})
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := pa.client.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if _, err := pa.client.Prompt(ctx, "s1", []ContentBlock{{Type: "text", Text: "run"}}); err != nil {
		t.Fatalf("Prompt: %v", err)
	}

	res := <-resultsCh
	if res.createOut != "hello-terminal" || res.exitCode != 0 {
		t.Fatalf("unexpected terminal output/exit: out=%q exit=%d", res.createOut, res.exitCode)
	}
	if res.releaseErr != nil {
		t.Fatalf("unexpected release error: %+v", res.releaseErr)
	}
	if res.afterRelErr == nil {
		t.Fatalf("expected error querying released terminal")
	}
	if !res.truncated || res.truncatedOut != "cdefghij" {
		t.Fatalf("expected truncated tail 'cdefghij', got truncated=%v out=%q", res.truncated, res.truncatedOut)
	}
	if res.escapeErrCode == 0 || res.symlinkErrCode == 0 {
		t.Fatalf("expected workspace escape errors, got escape=%d symlink=%d", res.escapeErrCode, res.symlinkErrCode)
	}
	if res.limitErrCode == 0 {
		t.Fatalf("expected concurrency limit error on 3rd terminal")
	}
	if !res.killSignaled {
		t.Fatalf("expected killed terminal to exit with signal or non-zero status")
	}
	if terminals.ActiveCount() != 0 {
		t.Fatalf("expected 0 active terminals after release, got %d", terminals.ActiveCount())
	}
}

func TestACPClientTerminalCleanupOnCloseAndWaitTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix process signaling test")
	}
	t.Parallel()

	workspace := t.TempDir()
	pidFile := filepath.Join(workspace, "child.pid")
	terminals := NewClientTerminals(workspace)

	created, err := terminals.Create(TerminalCreateRequest{
		SessionID: "s1",
		Command:   "/bin/sh",
		Args:      []string{"-c", fmt.Sprintf("sleep 60 & echo $! > %q; wait", pidFile)},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Verify WaitForExit respects context timeout without killing the process prematurely.
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer waitCancel()
	if _, err := terminals.WaitForExit(waitCtx, TerminalWaitForExitRequest{
		SessionID:  "s1",
		TerminalID: created.TerminalID,
	}); err == nil || !strings.Contains(err.Error(), context.DeadlineExceeded.Error()) {
		t.Fatalf("expected deadline exceeded error from WaitForExit, got %v", err)
	}

	var childPID int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(pidFile)
		if err == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && n > 0 {
				childPID = n
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if childPID == 0 {
		t.Fatalf("grandchild pid was never written")
	}

	terminals.CloseAll()
	if terminals.ActiveCount() != 0 {
		t.Fatalf("expected 0 active terminals after CloseAll, got %d", terminals.ActiveCount())
	}

	// Verify grandchild process in the process group was terminated.
	killDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(killDeadline) {
		err := syscall.Kill(childPID, 0)
		if err != nil {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	_ = syscall.Kill(childPID, syscall.SIGKILL)
	t.Fatalf("grandchild process %d survived CloseAll", childPID)
}

func TestACPClientListSessionsPagination(t *testing.T) {
	t.Parallel()

	pa := newPipeAgent(t, ClientOptions{}, func(a *pipeAgent) {
		for a.reader.Scan() {
			var msg RPCMessage
			if err := json.Unmarshal(a.reader.Bytes(), &msg); err != nil {
				continue
			}
			switch msg.Method {
			case MethodInitialize:
				a.sendResult(msg.ID, map[string]any{
					"protocolVersion": 2,
					"agentCapabilities": map[string]any{
						"sessionCapabilities": map[string]any{
							"list": map[string]any{},
						},
					},
				})
			case MethodSessionList:
				var req ListSessionsRequest
				_ = json.Unmarshal(msg.Params, &req)
				if req.Cursor == "" {
					a.sendResult(msg.ID, ListSessionsResponse{
						Sessions:   []SessionInfo{{SessionID: "sess-1", Title: "First", Cwd: req.Cwd}},
						NextCursor: "page-2",
					})
				} else {
					a.sendResult(msg.ID, ListSessionsResponse{
						Sessions: []SessionInfo{{SessionID: "sess-2", Title: "Second", Cwd: req.Cwd}},
					})
				}
			}
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := pa.client.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	page1, err := pa.client.ListSessions(ctx, "/repo", "")
	if err != nil {
		t.Fatalf("ListSessions page 1: %v", err)
	}
	if len(page1.Sessions) != 1 || page1.Sessions[0].SessionID != "sess-1" || page1.NextCursor != "page-2" {
		t.Fatalf("unexpected page 1: %+v", page1)
	}
	page2, err := pa.client.ListSessions(ctx, "/repo", page1.NextCursor)
	if err != nil {
		t.Fatalf("ListSessions page 2: %v", err)
	}
	if len(page2.Sessions) != 1 || page2.Sessions[0].SessionID != "sess-2" || page2.NextCursor != "" {
		t.Fatalf("unexpected page 2: %+v", page2)
	}
}

func TestDedicatedACPProfileCapabilitiesAndCustomAgents(t *testing.T) {
	t.Parallel()

	cases := []struct {
		driver       domain.ProviderDriverKind
		wantPlan     bool
		wantCompact  bool
		wantSteering bool
	}{
		{domain.DriverOpenCode, true, true, true},
		{domain.DriverKiro, true, true, true},
		{domain.DriverCopilot, true, true, false},
		{domain.DriverACP, false, false, false},
	}
	for _, tc := range cases {
		adapter := NewAdapter(Config{
			InstanceID: domain.ProviderInstanceID(tc.driver),
			Driver:     tc.driver,
			Command:    "echo",
		})
		caps := adapter.Capabilities()
		hasPlan := slices.Contains(caps.RuntimePolicy.SupportedInteractionModes, domain.InteractionModePlan)
		if hasPlan != tc.wantPlan {
			t.Errorf("%s: Plan mode = %v, want %v", tc.driver, hasPlan, tc.wantPlan)
		}
		if caps.Context.CanCompactContext != tc.wantCompact {
			t.Errorf("%s: CanCompactContext = %v, want %v", tc.driver, caps.Context.CanCompactContext, tc.wantCompact)
		}
		if caps.Turns.SupportsActiveSteering != tc.wantSteering {
			t.Errorf("%s: SupportsActiveSteering = %v, want %v", tc.driver, caps.Turns.SupportsActiveSteering, tc.wantSteering)
		}
	}
}

func TestCustomAgentDiscoveryKiroAndCopilot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	kiroDir := filepath.Join(home, ".kiro", "agents")
	if err := os.MkdirAll(kiroDir, 0o755); err != nil {
		t.Fatalf("mkdir kiro agents: %v", err)
	}
	if err := os.WriteFile(filepath.Join(kiroDir, "reviewer.json"), []byte(`{"name":"Code Reviewer","description":"Reviews PRs"}`), 0o644); err != nil {
		t.Fatalf("write kiro json agent: %v", err)
	}
	if err := os.WriteFile(filepath.Join(kiroDir, "architect.md"), []byte("---\nname: Architect\ndescription: Designs systems\n---\nPrompt body\n"), 0o644); err != nil {
		t.Fatalf("write kiro md agent: %v", err)
	}

	kiroAgents := discoverCustomAgents(profiles[domain.DriverKiro].customAgents, home, "")
	if len(kiroAgents) != 2 {
		t.Fatalf("expected 2 kiro custom agents, got %+v", kiroAgents)
	}
	if kiroAgents[0].ID != "Code Reviewer" || kiroAgents[0].Name != "Code Reviewer" {
		t.Fatalf("unexpected first kiro agent: %+v", kiroAgents[0])
	}
	if kiroAgents[1].ID != "architect" || kiroAgents[1].Name != "Architect" {
		t.Fatalf("unexpected second kiro agent: %+v", kiroAgents[1])
	}

	workspace := t.TempDir()
	copilotDir := filepath.Join(workspace, ".github", "agents")
	if err := os.MkdirAll(copilotDir, 0o755); err != nil {
		t.Fatalf("mkdir copilot agents: %v", err)
	}
	if err := os.WriteFile(filepath.Join(copilotDir, "security-auditor.agent.md"), []byte("---\nname: Security Auditor\ndescription: Audits security\n---\nInstructions\n"), 0o644); err != nil {
		t.Fatalf("write copilot agent: %v", err)
	}

	copilotAgents := discoverCustomAgents(profiles[domain.DriverCopilot].customAgents, home, workspace)
	if len(copilotAgents) != 1 || copilotAgents[0].ID != "security-auditor" || copilotAgents[0].Name != "Security Auditor" {
		t.Fatalf("unexpected copilot custom agents: %+v", copilotAgents)
	}

	merged := mergeCustomAgentConfigOption(nil, copilotAgents)
	if len(merged) != 1 || merged[0].ID != "agent" || merged[0].Category != "agent" || len(merged[0].SelectChoices()) != 2 {
		t.Fatalf("unexpected merged config options: %+v", merged)
	}
}

func TestSteerTurnForActiveSteeringProfile(t *testing.T) {
	t.Parallel()

	steeredTexts := make(chan string, 1)
	pa := newPipeAgent(t, ClientOptions{}, func(a *pipeAgent) {
		for a.reader.Scan() {
			var msg RPCMessage
			if err := json.Unmarshal(a.reader.Bytes(), &msg); err != nil {
				continue
			}
			switch msg.Method {
			case MethodInitialize:
				a.sendResult(msg.ID, map[string]any{"protocolVersion": 2})
			case MethodSessionPrompt:
				var req PromptRequest
				_ = json.Unmarshal(msg.Params, &req)
				if len(req.Prompt) > 0 {
					steeredTexts <- req.Prompt[0].Text
				}
				a.sendResult(msg.ID, PromptResponse{StopReason: StopReasonEndTurn})
			}
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := pa.client.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	sess := &Session{
		driver:          domain.DriverOpenCode,
		profile:         profiles[domain.DriverOpenCode],
		client:          pa.client,
		emitter:         provider.NewEventEmitter(domain.DriverOpenCode, "sess-1", 8),
		nativeSessionID: "sess-live",
		activeTurn:      &turnState{},
	}
	if err := sess.SteerTurn(ctx, provider.SteerTurnInput{Message: provider.TurnMessage{Text: "focus on tests"}}); err != nil {
		t.Fatalf("SteerTurn: %v", err)
	}
	select {
	case got := <-steeredTexts:
		if got != "focus on tests" {
			t.Fatalf("expected steered text 'focus on tests', got %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for steered prompt")
	}

	genericSess := &Session{
		driver:          domain.DriverACP,
		profile:         profiles[domain.DriverACP],
		client:          pa.client,
		nativeSessionID: "sess-live",
		activeTurn:      &turnState{},
	}
	if err := genericSess.SteerTurn(ctx, provider.SteerTurnInput{Message: provider.TurnMessage{Text: "nope"}}); !errors.Is(err, provider.ErrSteerUnsupported) {
		t.Fatalf("expected ErrSteerUnsupported for generic ACP profile, got %v", err)
	}
}

var _ = exec.Command
