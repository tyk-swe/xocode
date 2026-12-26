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

	"github.com/tyk-swe/xocode/internal/config"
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

	t.Run("parses v2 capabilities when optional info is omitted", func(t *testing.T) {
		t.Parallel()
		pa := newPipeAgent(t, ClientOptions{}, func(a *pipeAgent) {
			for a.reader.Scan() {
				var msg RPCMessage
				if err := json.Unmarshal(a.reader.Bytes(), &msg); err != nil {
					continue
				}
				if msg.Method == MethodInitialize {
					a.sendResult(msg.ID, map[string]any{
						"protocolVersion": 2,
						"capabilities": map[string]any{
							"session": map[string]any{
								"fork":                  map[string]any{},
								"delete":                map[string]any{},
								"additionalDirectories": map[string]any{},
								"steer":                 map[string]any{},
								"prompt": map[string]any{
									"image":           map[string]any{},
									"audio":           map[string]any{},
									"embeddedContext": map[string]any{},
									"steer":           map[string]any{},
								},
								"mcp": map[string]any{
									"stdio": map[string]any{},
									"http":  map[string]any{},
									"acp":   map[string]any{},
								},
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
			t.Fatalf("Initialize: %v", err)
		}
		if resp.ProtocolGeneration != 2 {
			t.Fatalf("ProtocolGeneration = %d, want 2", resp.ProtocolGeneration)
		}
		if !pa.client.CanLoadSession() || !pa.client.CanForkSession() || !pa.client.CanListSessions() || !pa.client.CanSteerSession() {
			t.Fatalf("expected v2 session capabilities without info field: %+v", resp.AgentCapabilities)
		}
		caps := pa.client.AgentCapabilities()
		if caps.PromptCapabilities == nil || !caps.PromptCapabilities.Image || !caps.PromptCapabilities.Audio || !caps.PromptCapabilities.EmbeddedContext || !caps.PromptCapabilities.Steer {
			t.Fatalf("unexpected v2 prompt capabilities: %+v", caps.PromptCapabilities)
		}
		if caps.MCPCapabilities == nil || !caps.MCPCapabilities.Stdio || !caps.MCPCapabilities.HTTP || !caps.MCPCapabilities.ACP {
			t.Fatalf("unexpected v2 mcp capabilities: %+v", caps.MCPCapabilities)
		}
		if caps.SessionCapabilities == nil || caps.SessionCapabilities.Delete == nil || caps.SessionCapabilities.AdditionalDirectories == nil {
			t.Fatalf("unexpected v2 session capabilities: %+v", caps.SessionCapabilities)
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

	for _, drv := range []domain.ProviderDriverKind{
		domain.DriverOpenCode,
		domain.DriverKiro,
		domain.DriverCopilot,
		domain.DriverACP,
	} {
		adapter := NewAdapter(Config{
			InstanceID: domain.ProviderInstanceID(drv),
			Driver:     drv,
			Command:    "echo",
		})
		caps := adapter.Capabilities()
		if slices.Contains(caps.RuntimePolicy.SupportedInteractionModes, domain.InteractionModePlan) {
			t.Errorf("%s: baseline capabilities must not claim native Plan mode before discovery", drv)
		}
		if caps.Context.CanCompactContext {
			t.Errorf("%s: baseline capabilities must not claim CanCompactContext before discovery", drv)
		}
		if caps.Turns.SupportsActiveSteering {
			t.Errorf("%s: baseline capabilities must not claim SupportsActiveSteering before discovery", drv)
		}
	}

	t.Run("discovers plan mode, compact command, and active steering dynamically at runtime", func(t *testing.T) {
		t.Parallel()
		adapter := NewAdapter(Config{
			InstanceID: "opencode",
			Driver:     domain.DriverOpenCode,
			Command:    "echo",
		})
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
								"steer": map[string]any{},
							},
						},
					})
				case MethodSessionNew:
					a.sendResult(msg.ID, map[string]any{
						"sessionId": "sess-dyn",
						"modes": map[string]any{
							"currentModeId": "code",
							"availableModes": []map[string]any{
								{"id": "code", "name": "Code"},
								{"id": "plan", "name": "Plan"},
							},
						},
					})
				}
			}
		})

		sess := &Session{
			adapter:      adapter,
			driver:       domain.DriverOpenCode,
			profile:      profiles[domain.DriverOpenCode],
			client:       pa.client,
			emitter:      provider.NewEventEmitter(domain.DriverOpenCode, "sess-dyn", 16),
			turnsByID:    make(map[domain.ProviderTurnID]*turnState),
			pendingPerms: make(map[domain.RuntimeRequestID]*pendingPermission),
			session:      provider.NewProviderSession("sess-dyn", domain.DriverOpenCode, "opencode", domain.ProviderSessionReady, "", "", adapter.Capabilities(), time.Now().UTC()),
		}
		pa.client.opts.OnSessionUpdate = sess.handleSessionUpdate

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := pa.client.Initialize(ctx); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		adapter.cacheDiscoveredCapabilities(pa.client.AgentCapabilities())
		if !adapter.Capabilities().Turns.SupportsActiveSteering {
			t.Fatalf("expected SupportsActiveSteering=true after sessionCapabilities.steer advertisement")
		}
		if adapter.Capabilities().Context.CanCompactContext {
			t.Fatalf("expected CanCompactContext=false before available_commands_update")
		}

		if _, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: "thr-1"}); err != nil {
			t.Fatalf("EnsureThread: %v", err)
		}
		if !slices.Contains(adapter.Capabilities().RuntimePolicy.SupportedInteractionModes, domain.InteractionModePlan) {
			t.Fatalf("expected native Plan mode discovered from availableModes")
		}
		if adapter.Capabilities().Context.CanCompactContext {
			t.Fatalf("expected CanCompactContext=false before /compact command is advertised")
		}

		rawNotif, _ := json.Marshal(SessionNotification{
			SessionID: "sess-dyn",
			Update:    json.RawMessage(`{"sessionUpdate":"available_commands_update","availableCommands":[{"name":"help","description":"Show help"}]}`),
		})
		pa.client.handleIncomingNotification(MethodSessionUpdate, rawNotif)
		if adapter.Capabilities().Context.CanCompactContext {
			t.Fatalf("expected CanCompactContext=false when /compact is absent")
		}

		rawCompact, _ := json.Marshal(SessionNotification{
			SessionID: "sess-dyn",
			Update:    json.RawMessage(`{"sessionUpdate":"available_commands_update","availableCommands":[{"name":"/compact","description":"Compact context"}]}`),
		})
		pa.client.handleIncomingNotification(MethodSessionUpdate, rawCompact)
		if !adapter.Capabilities().Context.CanCompactContext {
			t.Fatalf("expected CanCompactContext=true after /compact command advertisement")
		}
		if !sess.ProviderSession().Capabilities.Context.CanCompactContext {
			t.Fatalf("expected session snapshot CanCompactContext=true after /compact command advertisement")
		}
	})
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

	workspace := t.TempDir()
	wsKiroDir := filepath.Join(workspace, ".kiro", "agents")
	if err := os.MkdirAll(wsKiroDir, 0o755); err != nil {
		t.Fatalf("mkdir workspace kiro agents: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsKiroDir, "local-helper.json"), []byte(`{"id":"local-helper","name":"Local Helper","description":"Workspace helper"}`), 0o644); err != nil {
		t.Fatalf("write workspace kiro agent: %v", err)
	}

	kiroAdapter := NewAdapterFromConfig("kiro", config.ProviderInstanceConfig{
		Driver:  domain.DriverKiro,
		Command: "echo",
	})
	if kiroAdapter.cfg.HomeDir != home {
		t.Fatalf("NewAdapterFromConfig HomeDir = %q, want %q", kiroAdapter.cfg.HomeDir, home)
	}

	kiroAgents := discoverCustomAgents(profiles[domain.DriverKiro].customAgents, home, workspace)
	if len(kiroAgents) != 3 {
		t.Fatalf("expected 3 kiro custom agents (home + workspace), got %+v", kiroAgents)
	}

	copilotDir := filepath.Join(workspace, ".github", "agents")
	if err := os.MkdirAll(copilotDir, 0o755); err != nil {
		t.Fatalf("mkdir copilot agents: %v", err)
	}
	if err := os.WriteFile(filepath.Join(copilotDir, "security-auditor.agent.md"), []byte("---\nname: Security Auditor\ndescription: Audits security\n---\nInstructions\n"), 0o644); err != nil {
		t.Fatalf("write copilot agent: %v", err)
	}

	if got := discoverCustomAgents(profiles[domain.DriverCopilot].customAgents, home, ""); len(got) != 0 {
		t.Fatalf("expected empty workdir not to fall back to process cwd for copilot, got %+v", got)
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

func TestSelectingDiscoveredCustomAgentAppliesConfigOption(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fake ACP agent requires unix sh")
	}
	t.Parallel()

	workspace := t.TempDir()
	copilotDir := filepath.Join(workspace, ".github", "agents")
	if err := os.MkdirAll(copilotDir, 0o755); err != nil {
		t.Fatalf("mkdir copilot agents: %v", err)
	}
	if err := os.WriteFile(filepath.Join(copilotDir, "security-auditor.agent.md"), []byte("---\nname: Security Auditor\ndescription: Audits security\n---\nInstructions\n"), 0o644); err != nil {
		t.Fatalf("write copilot agent: %v", err)
	}

	logFile := filepath.Join(t.TempDir(), "rpc.log")
	agentScript := filepath.Join(t.TempDir(), "fake-copilot.sh")
	script := `#!/bin/sh
while IFS= read -r line; do
  printf '%s\n' "$line" >> "` + logFile + `"
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":2,"agentInfo":{"name":"copilot","version":"1.0.0"}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-copilot-1","configOptions":[]}}\n' "$id"
      ;;
    *'"method":"session/set_config_option"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
  esac
done
`
	if err := os.WriteFile(agentScript, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake copilot script: %v", err)
	}

	adapter := NewAdapterFromConfig("github-copilot-cli", config.ProviderInstanceConfig{
		Driver:  domain.DriverCopilot,
		Command: agentScript,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	handle, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID: "thr-copilot",
		RuntimePolicy: provider.RuntimePolicy{
			RuntimeMode:     domain.RuntimeModeApprovalRequired,
			InteractionMode: domain.InteractionModeDefault,
			Cwd:             workspace,
		},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer func() { _ = handle.Close(context.Background()) }()

	if _, err := handle.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID: "thr-copilot",
		ModelSelection: domain.ModelSelection{
			InstanceID: "github-copilot-cli",
			Options:    map[string]any{"agent": "security-auditor"},
		},
		RuntimePolicy: provider.RuntimePolicy{
			RuntimeMode:     domain.RuntimeModeApprovalRequired,
			InteractionMode: domain.InteractionModeDefault,
			Cwd:             workspace,
		},
	}); err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}

	rawLog, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("read rpc log: %v", err)
	}
	logText := string(rawLog)
	if !strings.Contains(logText, `"method":"session/set_config_option"`) ||
		!strings.Contains(logText, `"configId":"agent"`) ||
		!strings.Contains(logText, `"value":"security-auditor"`) {
		t.Fatalf("expected selecting discovered custom agent to call session/set_config_option, log:\n%s", logText)
	}

	sess := handle.(*Session)
	applied, err := sess.Client().SetOption(ctx, "sess-copilot-1", "agent", DefaultModelSentinel)
	if err != nil || !applied {
		t.Fatalf("expected switching custom agent back to Default to apply, applied=%v err=%v", applied, err)
	}
	rawLog, err = os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("read rpc log after reset: %v", err)
	}
	logText = string(rawLog)
	if !strings.Contains(logText, `"configId":"agent","value":"Default"`) {
		t.Fatalf("expected switching custom agent back to Default to call session/set_config_option, log:\n%s", logText)
	}
}

func TestACPSelectOptionCanSwitchBackToOfferedDefault(t *testing.T) {
	t.Parallel()

	var setCalls []SetSessionConfigOptionRequest
	pa := newPipeAgent(t, ClientOptions{}, func(a *pipeAgent) {
		for a.reader.Scan() {
			var msg RPCMessage
			if err := json.Unmarshal(a.reader.Bytes(), &msg); err != nil {
				continue
			}
			switch msg.Method {
			case MethodInitialize:
				a.sendResult(msg.ID, map[string]any{"protocolVersion": 2})
			case MethodSessionNew:
				a.sendResult(msg.ID, map[string]any{
					"sessionId": "sess-opt",
					"configOptions": []map[string]any{
						{
							"id":           "verbosity",
							"type":         "select",
							"name":         "Verbosity",
							"currentValue": "verbose",
							"options": []map[string]any{
								{"value": "default", "name": "Default"},
								{"value": "verbose", "name": "Verbose"},
							},
						},
						{
							"id":           "style",
							"type":         "select",
							"name":         "Style",
							"currentValue": "brief",
							"options": []map[string]any{
								{"value": "brief", "name": "Brief"},
								{"value": "detailed", "name": "Detailed"},
							},
						},
					},
				})
			case MethodSessionSetConfigOption:
				var req SetSessionConfigOptionRequest
				_ = json.Unmarshal(msg.Params, &req)
				setCalls = append(setCalls, req)
				a.sendResult(msg.ID, map[string]any{})
			}
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := pa.client.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if _, err := pa.client.NewSession(ctx, t.TempDir(), nil); err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	applied, err := pa.client.SetOption(ctx, "sess-opt", "verbosity", "default")
	if err != nil || !applied {
		t.Fatalf("expected switching offered default option to apply, applied=%v err=%v", applied, err)
	}
	applied, err = pa.client.SetOption(ctx, "sess-opt", "style", DefaultModelSentinel)
	if err != nil || applied {
		t.Fatalf("expected unoffered Default value to be ignored, applied=%v err=%v", applied, err)
	}
	if len(setCalls) != 1 || setCalls[0].ConfigID != "verbosity" || setCalls[0].Value != "default" {
		t.Fatalf("unexpected set_config_option calls: %+v", setCalls)
	}
}

func TestACPPlanModeSwitchesNativeModeAndRestoresPrevious(t *testing.T) {
	t.Parallel()

	t.Run("switches via session/set_mode and restores previous mode", func(t *testing.T) {
		t.Parallel()
		var modeCalls []string
		pa := newPipeAgent(t, ClientOptions{}, func(a *pipeAgent) {
			for a.reader.Scan() {
				var msg RPCMessage
				if err := json.Unmarshal(a.reader.Bytes(), &msg); err != nil {
					continue
				}
				switch msg.Method {
				case MethodInitialize:
					a.sendResult(msg.ID, map[string]any{"protocolVersion": 2})
				case MethodSessionNew:
					a.sendResult(msg.ID, map[string]any{
						"sessionId": "sess-plan-modes",
						"modes": map[string]any{
							"currentModeId": "code",
							"availableModes": []map[string]any{
								{"id": "code", "name": "Code"},
								{"id": "plan", "name": "Plan"},
							},
						},
					})
				case MethodSessionSetMode:
					var req SetSessionModeRequest
					_ = json.Unmarshal(msg.Params, &req)
					modeCalls = append(modeCalls, req.ModeID)
					a.sendResult(msg.ID, map[string]any{})
				case MethodSessionPrompt:
					a.sendResult(msg.ID, PromptResponse{StopReason: StopReasonEndTurn})
				}
			}
		})

		adapter := NewAdapter(Config{InstanceID: "opencode", Driver: domain.DriverOpenCode, Command: "echo"})
		sess := &Session{
			adapter:      adapter,
			driver:       domain.DriverOpenCode,
			profile:      profiles[domain.DriverOpenCode],
			client:       pa.client,
			emitter:      provider.NewEventEmitter(domain.DriverOpenCode, "sess-plan-modes", 32),
			turnsByID:    make(map[domain.ProviderTurnID]*turnState),
			pendingPerms: make(map[domain.RuntimeRequestID]*pendingPermission),
			session:      provider.NewProviderSession("sess-plan-modes", domain.DriverOpenCode, "opencode", domain.ProviderSessionReady, "", "", adapter.Capabilities(), time.Now().UTC()),
			coalescer:    provider.NewTextDeltaCoalescer(5*time.Millisecond, func(provider.TextDeltaUpdate) {}),
		}
		t.Cleanup(func() { sess.coalescer.Close() })

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := pa.client.Initialize(ctx); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: "thr-plan"})
		if err != nil {
			t.Fatalf("EnsureThread: %v", err)
		}
		runTurn := func(mode domain.InteractionMode) {
			t.Helper()
			if err := sess.StartTurn(ctx, provider.StartTurnInput{
				ThreadID:       "thr-plan",
				RunID:          domain.NewRunID(),
				ProviderThread: pt,
				Message:        provider.TurnMessage{Text: "hi"},
				RuntimePolicy:  provider.RuntimePolicy{InteractionMode: mode},
			}); err != nil {
				t.Fatalf("StartTurn(%s): %v", mode, err)
			}
			for ev := range sess.Events() {
				if ev.Type == provider.EventTurnTerminal {
					return
				}
			}
		}

		runTurn(domain.InteractionModePlan)
		runTurn(domain.InteractionModePlan)
		runTurn(domain.InteractionModeDefault)
		if !slices.Equal(modeCalls, []string{"plan", "code"}) {
			t.Fatalf("session/set_mode calls = %v, want [plan code]", modeCalls)
		}
	})

	t.Run("switches via mode config option and restores previous value", func(t *testing.T) {
		t.Parallel()
		var optCalls []any
		pa := newPipeAgent(t, ClientOptions{}, func(a *pipeAgent) {
			for a.reader.Scan() {
				var msg RPCMessage
				if err := json.Unmarshal(a.reader.Bytes(), &msg); err != nil {
					continue
				}
				switch msg.Method {
				case MethodInitialize:
					a.sendResult(msg.ID, map[string]any{"protocolVersion": 2})
				case MethodSessionNew:
					a.sendResult(msg.ID, map[string]any{
						"sessionId": "sess-plan-opt",
						"configOptions": []map[string]any{
							{
								"id":           "mode",
								"category":     "mode",
								"type":         "select",
								"name":         "Mode",
								"currentValue": "build",
								"options": []map[string]any{
									{"value": "build", "name": "Build"},
									{"value": "plan", "name": "Plan"},
								},
							},
						},
					})
				case MethodSessionSetConfigOption:
					var req SetSessionConfigOptionRequest
					_ = json.Unmarshal(msg.Params, &req)
					optCalls = append(optCalls, req.Value)
					a.sendResult(msg.ID, map[string]any{})
				case MethodSessionPrompt:
					a.sendResult(msg.ID, PromptResponse{StopReason: StopReasonEndTurn})
				}
			}
		})

		adapter := NewAdapter(Config{InstanceID: "opencode", Driver: domain.DriverOpenCode, Command: "echo"})
		sess := &Session{
			adapter:      adapter,
			driver:       domain.DriverOpenCode,
			profile:      profiles[domain.DriverOpenCode],
			client:       pa.client,
			emitter:      provider.NewEventEmitter(domain.DriverOpenCode, "sess-plan-opt", 32),
			turnsByID:    make(map[domain.ProviderTurnID]*turnState),
			pendingPerms: make(map[domain.RuntimeRequestID]*pendingPermission),
			session:      provider.NewProviderSession("sess-plan-opt", domain.DriverOpenCode, "opencode", domain.ProviderSessionReady, "", "", adapter.Capabilities(), time.Now().UTC()),
			coalescer:    provider.NewTextDeltaCoalescer(5*time.Millisecond, func(provider.TextDeltaUpdate) {}),
		}
		t.Cleanup(func() { sess.coalescer.Close() })

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := pa.client.Initialize(ctx); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: "thr-plan-opt"})
		if err != nil {
			t.Fatalf("EnsureThread: %v", err)
		}
		runTurn := func(mode domain.InteractionMode) {
			t.Helper()
			if err := sess.StartTurn(ctx, provider.StartTurnInput{
				ThreadID:       "thr-plan-opt",
				RunID:          domain.NewRunID(),
				ProviderThread: pt,
				Message:        provider.TurnMessage{Text: "hi"},
				RuntimePolicy:  provider.RuntimePolicy{InteractionMode: mode},
			}); err != nil {
				t.Fatalf("StartTurn(%s): %v", mode, err)
			}
			for ev := range sess.Events() {
				if ev.Type == provider.EventTurnTerminal {
					return
				}
			}
		}

		runTurn(domain.InteractionModePlan)
		runTurn(domain.InteractionModeDefault)
		if !slices.Equal(optCalls, []any{"plan", "build"}) {
			t.Fatalf("session/set_config_option mode calls = %v, want [plan build]", optCalls)
		}
	})

	t.Run("falls back to legacy set_mode when set_config_option returns method not found and fails if switch unsupported", func(t *testing.T) {
		t.Parallel()
		var legacyCalls []string
		pa := newPipeAgent(t, ClientOptions{}, func(a *pipeAgent) {
			for a.reader.Scan() {
				var msg RPCMessage
				if err := json.Unmarshal(a.reader.Bytes(), &msg); err != nil {
					continue
				}
				switch msg.Method {
				case MethodInitialize:
					a.sendResult(msg.ID, map[string]any{"protocolVersion": 2})
				case MethodSessionNew:
					a.sendResult(msg.ID, map[string]any{
						"sessionId": "sess-plan-fallback",
						"modes": map[string]any{
							"currentModeId": "code",
							"availableModes": []map[string]any{
								{"id": "code", "name": "Code"},
								{"id": "plan", "name": "Plan"},
							},
						},
						"configOptions": []map[string]any{
							{
								"id":           "mode",
								"category":     "mode",
								"type":         "select",
								"name":         "Mode",
								"currentValue": "code",
								"options": []map[string]any{
									{"value": "code", "name": "Code"},
									{"value": "plan", "name": "Plan"},
								},
							},
						},
					})
				case MethodSessionSetConfigOption:
					a.sendError(msg.ID, ErrCodeMethodNotFound, "method not found")
				case MethodSessionSetMode:
					var req SetSessionModeRequest
					_ = json.Unmarshal(msg.Params, &req)
					legacyCalls = append(legacyCalls, req.ModeID)
					a.sendResult(msg.ID, map[string]any{})
				case MethodSessionPrompt:
					a.sendResult(msg.ID, PromptResponse{StopReason: StopReasonEndTurn})
				}
			}
		})

		adapter := NewAdapter(Config{InstanceID: "opencode", Driver: domain.DriverOpenCode, Command: "echo"})
		sess := &Session{
			adapter:      adapter,
			driver:       domain.DriverOpenCode,
			profile:      profiles[domain.DriverOpenCode],
			client:       pa.client,
			emitter:      provider.NewEventEmitter(domain.DriverOpenCode, "sess-plan-fallback", 32),
			turnsByID:    make(map[domain.ProviderTurnID]*turnState),
			pendingPerms: make(map[domain.RuntimeRequestID]*pendingPermission),
			session:      provider.NewProviderSession("sess-plan-fallback", domain.DriverOpenCode, "opencode", domain.ProviderSessionReady, "", "", adapter.Capabilities(), time.Now().UTC()),
			coalescer:    provider.NewTextDeltaCoalescer(5*time.Millisecond, func(provider.TextDeltaUpdate) {}),
		}
		t.Cleanup(func() { sess.coalescer.Close() })

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := pa.client.Initialize(ctx); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		pt, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: "thr-plan-fallback"})
		if err != nil {
			t.Fatalf("EnsureThread: %v", err)
		}
		if err := sess.StartTurn(ctx, provider.StartTurnInput{
			ThreadID:       "thr-plan-fallback",
			RunID:          domain.NewRunID(),
			ProviderThread: pt,
			Message:        provider.TurnMessage{Text: "plan"},
			RuntimePolicy:  provider.RuntimePolicy{InteractionMode: domain.InteractionModePlan},
		}); err != nil {
			t.Fatalf("StartTurn(plan): %v", err)
		}
		for ev := range sess.Events() {
			if ev.Type == provider.EventTurnTerminal {
				break
			}
		}
		if err := sess.StartTurn(ctx, provider.StartTurnInput{
			ThreadID:       "thr-plan-fallback",
			RunID:          domain.NewRunID(),
			ProviderThread: pt,
			Message:        provider.TurnMessage{Text: "default"},
			RuntimePolicy:  provider.RuntimePolicy{InteractionMode: domain.InteractionModeDefault},
		}); err != nil {
			t.Fatalf("StartTurn(default): %v", err)
		}
		for ev := range sess.Events() {
			if ev.Type == provider.EventTurnTerminal {
				break
			}
		}
		if !slices.Equal(legacyCalls, []string{"plan", "code"}) {
			t.Fatalf("legacy set_mode calls = %v, want [plan code]", legacyCalls)
		}

		paFail := newPipeAgent(t, ClientOptions{}, func(a *pipeAgent) {
			for a.reader.Scan() {
				var msg RPCMessage
				if err := json.Unmarshal(a.reader.Bytes(), &msg); err != nil {
					continue
				}
				switch msg.Method {
				case MethodInitialize:
					a.sendResult(msg.ID, map[string]any{"protocolVersion": 2})
				case MethodSessionNew:
					a.sendResult(msg.ID, map[string]any{
						"sessionId": "sess-plan-fail",
						"configOptions": []map[string]any{
							{
								"id":           "mode",
								"category":     "mode",
								"type":         "select",
								"name":         "Mode",
								"currentValue": "code",
								"options": []map[string]any{
									{"value": "code", "name": "Code"},
									{"value": "plan", "name": "Plan"},
								},
							},
						},
					})
				case MethodSessionSetConfigOption:
					a.sendError(msg.ID, ErrCodeMethodNotFound, "method not found")
				}
			}
		})
		sessFail := &Session{
			adapter:      adapter,
			driver:       domain.DriverOpenCode,
			profile:      profiles[domain.DriverOpenCode],
			client:       paFail.client,
			emitter:      provider.NewEventEmitter(domain.DriverOpenCode, "sess-plan-fail", 32),
			turnsByID:    make(map[domain.ProviderTurnID]*turnState),
			pendingPerms: make(map[domain.RuntimeRequestID]*pendingPermission),
			session:      provider.NewProviderSession("sess-plan-fail", domain.DriverOpenCode, "opencode", domain.ProviderSessionReady, "", "", adapter.Capabilities(), time.Now().UTC()),
			coalescer:    provider.NewTextDeltaCoalescer(5*time.Millisecond, func(provider.TextDeltaUpdate) {}),
		}
		t.Cleanup(func() { sessFail.coalescer.Close() })
		if _, err := paFail.client.Initialize(ctx); err != nil {
			t.Fatalf("Initialize fail agent: %v", err)
		}
		ptFail, err := sessFail.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: "thr-plan-fail"})
		if err != nil {
			t.Fatalf("EnsureThread fail agent: %v", err)
		}
		if err := sessFail.StartTurn(ctx, provider.StartTurnInput{
			ThreadID:       "thr-plan-fail",
			RunID:          domain.NewRunID(),
			ProviderThread: ptFail,
			Message:        provider.TurnMessage{Text: "plan"},
			RuntimePolicy:  provider.RuntimePolicy{InteractionMode: domain.InteractionModePlan},
		}); err == nil {
			t.Fatalf("expected StartTurn to fail when mode switch method is unsupported")
		}
	})

	t.Run("restores previous non-plan mode across session replacement on same adapter", func(t *testing.T) {
		t.Parallel()
		var modeCalls []string
		currentMode := "architect"
		newAgent := func() *pipeAgent {
			return newPipeAgent(t, ClientOptions{}, func(a *pipeAgent) {
				for a.reader.Scan() {
					var msg RPCMessage
					if err := json.Unmarshal(a.reader.Bytes(), &msg); err != nil {
						continue
					}
					switch msg.Method {
					case MethodInitialize:
						a.sendResult(msg.ID, map[string]any{
							"protocolVersion": 2,
							"capabilities": map[string]any{
								"session": map[string]any{"resume": map[string]any{}},
							},
						})
					case MethodSessionNew, MethodSessionResume:
						a.sendResult(msg.ID, map[string]any{
							"sessionId": "sess-reattach",
							"modes": map[string]any{
								"currentModeId": currentMode,
								"availableModes": []map[string]any{
									{"id": "code", "name": "Code"},
									{"id": "architect", "name": "Architect"},
									{"id": "plan", "name": "Plan"},
								},
							},
						})
					case MethodSessionSetMode:
						var req SetSessionModeRequest
						_ = json.Unmarshal(msg.Params, &req)
						currentMode = req.ModeID
						modeCalls = append(modeCalls, req.ModeID)
						a.sendResult(msg.ID, map[string]any{})
					case MethodSessionPrompt:
						a.sendResult(msg.ID, PromptResponse{StopReason: StopReasonEndTurn})
					}
				}
			})
		}

		adapter := NewAdapter(Config{InstanceID: "opencode", Driver: domain.DriverOpenCode, Command: "echo"})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		pa1 := newAgent()
		sess1 := &Session{
			adapter:      adapter,
			driver:       domain.DriverOpenCode,
			profile:      profiles[domain.DriverOpenCode],
			client:       pa1.client,
			emitter:      provider.NewEventEmitter(domain.DriverOpenCode, "sess-1", 32),
			turnsByID:    make(map[domain.ProviderTurnID]*turnState),
			pendingPerms: make(map[domain.RuntimeRequestID]*pendingPermission),
			session:      provider.NewProviderSession("sess-1", domain.DriverOpenCode, "opencode", domain.ProviderSessionReady, "", "", adapter.Capabilities(), time.Now().UTC()),
			coalescer:    provider.NewTextDeltaCoalescer(5*time.Millisecond, func(provider.TextDeltaUpdate) {}),
		}
		t.Cleanup(func() { sess1.coalescer.Close() })
		if _, err := pa1.client.Initialize(ctx); err != nil {
			t.Fatalf("Initialize 1: %v", err)
		}
		pt, err := sess1.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: "thr-reattach"})
		if err != nil {
			t.Fatalf("EnsureThread: %v", err)
		}
		if err := sess1.StartTurn(ctx, provider.StartTurnInput{
			ThreadID:       "thr-reattach",
			RunID:          domain.NewRunID(),
			ProviderThread: pt,
			Message:        provider.TurnMessage{Text: "enter plan"},
			RuntimePolicy:  provider.RuntimePolicy{InteractionMode: domain.InteractionModePlan},
		}); err != nil {
			t.Fatalf("StartTurn(plan): %v", err)
		}
		for ev := range sess1.Events() {
			if ev.Type == provider.EventTurnTerminal {
				break
			}
		}

		pa2 := newAgent()
		sess2 := &Session{
			adapter:      adapter,
			driver:       domain.DriverOpenCode,
			profile:      profiles[domain.DriverOpenCode],
			client:       pa2.client,
			emitter:      provider.NewEventEmitter(domain.DriverOpenCode, "sess-2", 32),
			turnsByID:    make(map[domain.ProviderTurnID]*turnState),
			pendingPerms: make(map[domain.RuntimeRequestID]*pendingPermission),
			session:      provider.NewProviderSession("sess-2", domain.DriverOpenCode, "opencode", domain.ProviderSessionReady, "", "", adapter.Capabilities(), time.Now().UTC()),
			coalescer:    provider.NewTextDeltaCoalescer(5*time.Millisecond, func(provider.TextDeltaUpdate) {}),
		}
		t.Cleanup(func() { sess2.coalescer.Close() })
		if _, err := pa2.client.Initialize(ctx); err != nil {
			t.Fatalf("Initialize 2: %v", err)
		}
		resumed, err := sess2.ResumeThread(ctx, provider.ResumeThreadInput{
			ThreadID:       "thr-reattach",
			ProviderThread: pt,
			RuntimePolicy:  &provider.RuntimePolicy{InteractionMode: domain.InteractionModeDefault},
		})
		if err != nil {
			t.Fatalf("ResumeThread: %v", err)
		}
		if err := sess2.StartTurn(ctx, provider.StartTurnInput{
			ThreadID:       "thr-reattach",
			RunID:          domain.NewRunID(),
			ProviderThread: resumed,
			Message:        provider.TurnMessage{Text: "leave plan"},
			RuntimePolicy:  provider.RuntimePolicy{InteractionMode: domain.InteractionModeDefault},
		}); err != nil {
			t.Fatalf("StartTurn(default): %v", err)
		}
		for ev := range sess2.Events() {
			if ev.Type == provider.EventTurnTerminal {
				break
			}
		}
		if !slices.Equal(modeCalls, []string{"plan", "architect"}) {
			t.Fatalf("modeCalls across reattach = %v, want [plan architect]", modeCalls)
		}
	})
}

func TestOpenSessionClientTerminalsReceiveSessionAndToolEnvAndStripAmbientGitHub(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fake ACP agent requires unix sh")
	}

	t.Setenv("GH_TOKEN", "gho_ambient_gh")
	t.Setenv("GITHUB_TOKEN", "gho_ambient_github")
	t.Setenv("GH_HOST", "ghe.ambient.local")

	workspace := t.TempDir()
	outFile := filepath.Join(t.TempDir(), "term-env.txt")
	agentScript := filepath.Join(t.TempDir(), "fake-term-env.sh")
	script := `#!/bin/sh
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":2}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-env"}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      printf '%s\n' '{"jsonrpc":"2.0","id":901,"method":"terminal/create","params":{"sessionId":"sess-env","command":"/bin/sh","args":["-c","printf '\''GH=%s|GITHUB=%s|HOST=%s|SESS=%s|BIN=%s|URL=%s|TOK=%s|EXP=%s'\'' \"$GH_TOKEN\" \"$GITHUB_TOKEN\" \"$GH_HOST\" \"$SESSION_ONLY_VAR\" \"$XOCODE_ACP_MCP_BIN\" \"$XOCODE_MCP_URL\" \"$XOCODE_MCP_TOKEN\" \"$XO_TOOL_EXPOSURE\""]}}'
      IFS= read -r cresp
      tid=$(printf '%s\n' "$cresp" | sed -n 's/.*"terminalId":"\([^"]*\)".*/\1/p')
      printf '{"jsonrpc":"2.0","id":902,"method":"terminal/wait_for_exit","params":{"sessionId":"sess-env","terminalId":"%s"}}\n' "$tid"
      IFS= read -r wresp
      printf '{"jsonrpc":"2.0","id":903,"method":"terminal/output","params":{"sessionId":"sess-env","terminalId":"%s"}}\n' "$tid"
      IFS= read -r oresp
      printf '%s\n' "$oresp" > "` + outFile + `"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
      ;;
  esac
done
`
	if err := os.WriteFile(agentScript, []byte(script), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}

	tools := &provider.ToolServer{
		URL:          "http://127.0.0.1:45555/mcp",
		Token:        "tok-term-mcp",
		Bridge:       []string{"/opt/xocode/bin/xocode", "mcp-bridge"},
		ExposureMode: "deferred-proxy",
	}
	policy := provider.RuntimePolicy{
		RuntimeMode:     domain.RuntimeModeFullAccess,
		InteractionMode: domain.InteractionModeDefault,
		Cwd:             workspace,
	}
	adapter := NewAdapter(Config{
		InstanceID: "acp-term-env",
		Driver:     domain.DriverACP,
		Command:    agentScript,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	handle, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:      "thr-term-env",
		Tools:         tools,
		Env:           map[string]string{"GH_TOKEN": "gho_session_tok", "SESSION_ONLY_VAR": "from-session"},
		RuntimePolicy: policy,
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer func() { _ = handle.Close(context.Background()) }()

	pt, err := handle.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID:      "thr-term-env",
		Tools:         tools,
		RuntimePolicy: policy,
	})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range handle.Events() {
			if ev.Type == provider.EventTurnTerminal {
				return
			}
		}
	}()

	if err := handle.StartTurn(ctx, provider.StartTurnInput{
		ThreadID:       "thr-term-env",
		RunID:          "run-term-env",
		ProviderThread: pt,
		Message:        provider.TurnMessage{Text: "check terminal env"},
		RuntimePolicy:  policy,
	}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("timed out waiting for turn terminal event")
	}

	raw, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("read terminal output file: %v", err)
	}
	var msg RPCMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		t.Fatalf("unmarshal terminal/output response: %v (%s)", err, string(raw))
	}
	var outResp TerminalOutputResponse
	if err := json.Unmarshal(msg.Result, &outResp); err != nil {
		t.Fatalf("unmarshal TerminalOutputResponse: %v", err)
	}
	want := "GH=gho_session_tok|GITHUB=|HOST=|SESS=from-session|BIN=/opt/xocode/bin/xocode|URL=http://127.0.0.1:45555/mcp|TOK=tok-term-mcp|EXP=deferred-proxy"
	if outResp.Output != want {
		t.Fatalf("terminal env output = %q, want %q", outResp.Output, want)
	}
}

func TestOpenSessionClientTerminalsPolicyGating(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fake ACP agent requires unix sh")
	}
	t.Parallel()

	workspace := t.TempDir()
	agentScript := filepath.Join(t.TempDir(), "fake-term-probe.sh")
	script := `#!/bin/sh
result_file="$TERM_RESULT_FILE"
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf 'INIT:%s\n' "$line" >> "$result_file"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":2}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-term"}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      printf '{"jsonrpc":"2.0","id":900,"method":"terminal/create","params":{"sessionId":"sess-term","command":"/bin/sh","args":["-c","echo ok"]}}\n'
      IFS= read -r term_resp
      printf 'TERM:%s\n' "$term_resp" >> "$result_file"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
      ;;
  esac
done
`
	if err := os.WriteFile(agentScript, []byte(script), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}

	cases := []struct {
		name           string
		policy         provider.RuntimePolicy
		wantAdvertised bool
		wantAllowed    bool
	}{
		{
			name: "approval-required disables client terminals",
			policy: provider.RuntimePolicy{
				RuntimeMode:     domain.RuntimeModeApprovalRequired,
				InteractionMode: domain.InteractionModeDefault,
				Cwd:             workspace,
			},
			wantAdvertised: false,
			wantAllowed:    false,
		},
		{
			name: "plan mode disables client terminals even with full-access",
			policy: provider.RuntimePolicy{
				RuntimeMode:     domain.RuntimeModeFullAccess,
				InteractionMode: domain.InteractionModePlan,
				Cwd:             workspace,
			},
			wantAdvertised: false,
			wantAllowed:    false,
		},
		{
			name: "read-only sandbox disables client terminals even with full-access",
			policy: provider.RuntimePolicy{
				RuntimeMode:     domain.RuntimeModeFullAccess,
				InteractionMode: domain.InteractionModeDefault,
				SandboxPolicy:   domain.SandboxModeReadOnly,
				Cwd:             workspace,
			},
			wantAdvertised: false,
			wantAllowed:    false,
		},
		{
			name: "full-access default enables client terminals",
			policy: provider.RuntimePolicy{
				RuntimeMode:     domain.RuntimeModeFullAccess,
				InteractionMode: domain.InteractionModeDefault,
				Cwd:             workspace,
			},
			wantAdvertised: true,
			wantAllowed:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resultFile := filepath.Join(t.TempDir(), "out.log")
			adapter := NewAdapter(Config{
				InstanceID: "acp-policy",
				Driver:     domain.DriverACP,
				Command:    agentScript,
				Env:        map[string]string{"TERM_RESULT_FILE": resultFile},
			})

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			handle, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
				ThreadID:      "thr-pol",
				RuntimePolicy: tc.policy,
			})
			if err != nil {
				t.Fatalf("OpenSession: %v", err)
			}
			defer func() { _ = handle.Close(context.Background()) }()

			pt, err := handle.EnsureThread(ctx, provider.EnsureThreadInput{
				ThreadID:      "thr-pol",
				RuntimePolicy: tc.policy,
			})
			if err != nil {
				t.Fatalf("EnsureThread: %v", err)
			}

			done := make(chan struct{})
			go func() {
				defer close(done)
				for ev := range handle.Events() {
					if ev.Type == provider.EventTurnTerminal {
						return
					}
				}
			}()

			if err := handle.StartTurn(ctx, provider.StartTurnInput{
				ThreadID:       "thr-pol",
				RunID:          "run-pol",
				ProviderThread: pt,
				Message:        provider.TurnMessage{Text: "check"},
				RuntimePolicy:  tc.policy,
			}); err != nil {
				t.Fatalf("StartTurn: %v", err)
			}

			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("timed out waiting for turn terminal event")
			}

			data, err := os.ReadFile(resultFile)
			if err != nil {
				t.Fatalf("read result file: %v", err)
			}
			content := string(data)
			gotAdvertised := strings.Contains(content, `"terminal":true`)
			if gotAdvertised != tc.wantAdvertised {
				t.Fatalf("clientCapabilities.terminal advertised = %v, want %v\nlog:\n%s", gotAdvertised, tc.wantAdvertised, content)
			}
			gotTerminalID := strings.Contains(content, `"terminalId":"term_`)
			if gotTerminalID != tc.wantAllowed {
				t.Fatalf("terminal/create allowed = %v, want %v\nlog:\n%s", gotTerminalID, tc.wantAllowed, content)
			}
		})
	}
}

func TestClientTerminalsBaseEnvAndDangerousOverrideStripping(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell test commands require unix sh")
	}
	t.Parallel()

	workspace := t.TempDir()
	terminals := NewClientTerminals(workspace)
	terminals.BaseEnv = map[string]string{
		"CONFIGURED_TOKEN": "from-provider-cfg",
	}

	created, rpcErr := terminals.Create(TerminalCreateRequest{
		SessionID: "s-env",
		Command:   "/bin/sh",
		Args:      []string{"-c", `printf 'CFG=%s|SAFE=%s|PRELOAD=%s|LDLIB=%s|DYLD=%s|DYLDLIB=%s|BASHENV=%s|ENV=%s|ZDOT=%s|PATH=%s' "$CONFIGURED_TOKEN" "$SAFE_VAR" "$LD_PRELOAD" "$LD_LIBRARY_PATH" "$DYLD_INSERT_LIBRARIES" "$DYLD_LIBRARY_PATH" "$BASH_ENV" "$ENV" "$ZDOTDIR" "$PATH"`},
		Env: []EnvVariable{
			{Name: "SAFE_VAR", Value: "allowed"},
			{Name: "LD_PRELOAD", Value: "/tmp/evil.so"},
			{Name: "LD_LIBRARY_PATH", Value: "/tmp/evil"},
			{Name: "DYLD_INSERT_LIBRARIES", Value: "/tmp/evil.dylib"},
			{Name: "DYLD_LIBRARY_PATH", Value: "/tmp/evil"},
			{Name: "PATH", Value: "/tmp/hijack"},
			{Name: "path", Value: "/tmp/hijack-lower"},
			{Name: "BASH_ENV", Value: "/tmp/evil.sh"},
			{Name: "ENV", Value: "/tmp/evil.sh"},
			{Name: "ZDOTDIR", Value: "/tmp/evil"},
			{Name: "IFS", Value: "x"},
		},
	})
	if rpcErr != nil {
		t.Fatalf("Create: %v", rpcErr)
	}
	defer func() { _, _ = terminals.Release(TerminalReleaseRequest{TerminalID: created.TerminalID}) }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, rpcErr := terminals.WaitForExit(ctx, TerminalWaitForExitRequest{TerminalID: created.TerminalID}); rpcErr != nil {
		t.Fatalf("WaitForExit: %v", rpcErr)
	}
	out, rpcErr := terminals.Output(TerminalOutputRequest{TerminalID: created.TerminalID})
	if rpcErr != nil {
		t.Fatalf("Output: %v", rpcErr)
	}
	if !strings.Contains(out.Output, "CFG=from-provider-cfg|SAFE=allowed|PRELOAD=|LDLIB=|DYLD=|DYLDLIB=|BASHENV=|ENV=|ZDOT=|") {
		t.Fatalf("unexpected env output: %q", out.Output)
	}
	if strings.Contains(out.Output, "/tmp/hijack") {
		t.Fatalf("agent-supplied PATH override was not stripped: %q", out.Output)
	}
}

func TestSteerTurnRequiresAdvertisedCapabilityAndActivePrompt(t *testing.T) {
	t.Parallel()

	t.Run("rejects steer when agent does not advertise steer capability", func(t *testing.T) {
		t.Parallel()
		pa := newPipeAgent(t, ClientOptions{}, func(a *pipeAgent) {
			for a.reader.Scan() {
				var msg RPCMessage
				if err := json.Unmarshal(a.reader.Bytes(), &msg); err != nil {
					continue
				}
				if msg.Method == MethodInitialize {
					a.sendResult(msg.ID, map[string]any{"protocolVersion": 2})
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
		if err := sess.SteerTurn(ctx, provider.SteerTurnInput{Message: provider.TurnMessage{Text: "focus on tests"}}); !errors.Is(err, provider.ErrSteerUnsupported) {
			t.Fatalf("expected ErrSteerUnsupported without advertised steer capability, got %v", err)
		}
	})

	t.Run("allows steer when capability advertised and prompt is active, declines when idle", func(t *testing.T) {
		t.Parallel()
		promptStarted := make(chan struct{})
		releasePrompt := make(chan struct{})
		steeredTexts := make(chan string, 1)

		pa := newPipeAgent(t, ClientOptions{}, func(a *pipeAgent) {
			promptCount := 0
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
							"sessionCapabilities": map[string]any{"steer": map[string]any{}},
						},
					})
				case MethodSessionPrompt:
					var req PromptRequest
					_ = json.Unmarshal(msg.Params, &req)
					promptCount++
					if promptCount == 1 {
						close(promptStarted)
						id := msg.ID
						go func() {
							<-releasePrompt
							a.sendResult(id, PromptResponse{StopReason: StopReasonEndTurn})
						}()
					} else {
						if len(req.Prompt) > 0 {
							steeredTexts <- req.Prompt[0].Text
						}
						a.sendResult(msg.ID, PromptResponse{StopReason: StopReasonEndTurn})
					}
				}
			}
		})

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := pa.client.Initialize(ctx); err != nil {
			t.Fatalf("Initialize: %v", err)
		}

		if err := pa.client.SteerPrompt(ctx, "sess-live", []ContentBlock{{Type: "text", Text: "idle"}}); !errors.Is(err, provider.ErrSteerDeclined) {
			t.Fatalf("expected ErrSteerDeclined when no prompt is active, got %v", err)
		}

		promptDone := make(chan error, 1)
		go func() {
			_, err := pa.client.Prompt(ctx, "sess-live", []ContentBlock{{Type: "text", Text: "initial"}})
			promptDone <- err
		}()
		<-promptStarted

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
		close(releasePrompt)
		if err := <-promptDone; err != nil {
			t.Fatalf("initial Prompt: %v", err)
		}
	})
}

var _ = exec.Command
