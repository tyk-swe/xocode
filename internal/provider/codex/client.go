package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	// MaxIncomingMessageBytes bounds a single JSON-RPC line from codex app-server.
	MaxIncomingMessageBytes  = 32 * 1024 * 1024
	maxConcurrentServerReqs  = 32
	stderrTailLimit          = 2048
	probeDefaultTimeout      = 5 * time.Second
	defaultInitializeTimeout = 30 * time.Second
)

// ServerRequestHandler handles a server-initiated JSON-RPC request.
// Returning an *RPCError sends a JSON-RPC error response; any other error is wrapped as -32603.
type ServerRequestHandler func(ctx context.Context, id RPCID, params json.RawMessage) (any, error)

// ServerNotificationHandler handles a server-initiated JSON-RPC notification.
type ServerNotificationHandler func(params json.RawMessage)

type pendingCall struct {
	method string
	ch     chan rpcCallResult
}

type rpcCallResult struct {
	result json.RawMessage
	err    error
}

// Client is a native Go JSON-RPC 2.0 stdio client for `codex app-server`.
type Client struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr io.ReadCloser

	writeMu   sync.Mutex
	nextReqID atomic.Int64

	pendingMu sync.Mutex
	pending   map[string]pendingCall

	handlersMu          sync.RWMutex
	requestHandlers     map[string]ServerRequestHandler
	notificationHandler map[string][]ServerNotificationHandler
	onExit              func(error)

	reqCancelMu    sync.Mutex
	activeReqCanc  map[string]context.CancelFunc
	activeReqSlots chan struct{}

	stderrMu   sync.Mutex
	stderrTail []byte

	doneOnce sync.Once
	doneCh   chan struct{}
	exitErr  error
	closed   atomic.Bool
}

// StartClient spawns `codex app-server` and begins reading JSON-RPC 2.0 lines over stdio.
func StartClient(ctx context.Context, opts LaunchOptions, onExit func(error)) (*Client, error) {
	binary := strings.TrimSpace(opts.Binary)
	if binary == "" {
		binary = "codex"
	}
	baseArgs := opts.Args
	if len(baseArgs) == 0 {
		baseArgs = []string{"app-server"}
	}
	args := make([]string, 0, len(baseArgs)+len(opts.ExtraArgs))
	args = append(args, baseArgs...)
	args = append(args, opts.ExtraArgs...)

	cmd := exec.Command(binary, args...)
	if cwd := CanonicalizeCWD(opts.CWD); cwd != "" {
		cmd.Dir = cwd
	}
	if len(opts.Env) > 0 {
		cmd.Env = opts.Env
	}
	provider.IsolateProcessGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("codex stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("codex stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("codex stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("spawn codex (%s): %w", binary, err)
	}

	c := &Client{
		cmd:                 cmd,
		stdin:               stdin,
		stdout:              stdout,
		stderr:              stderr,
		pending:             make(map[string]pendingCall),
		requestHandlers:     make(map[string]ServerRequestHandler),
		notificationHandler: make(map[string][]ServerNotificationHandler),
		activeReqCanc:       make(map[string]context.CancelFunc),
		activeReqSlots:      make(chan struct{}, maxConcurrentServerReqs),
		onExit:              onExit,
		doneCh:              make(chan struct{}),
	}

	go func() {
		select {
		case <-ctx.Done():
			_ = c.Close()
		case <-c.doneCh:
		}
	}()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		c.drainStderr()
	}()
	go func() {
		defer wg.Done()
		c.readLoop()
	}()
	go func() {
		wg.Wait()
		waitErr := c.cmd.Wait()
		c.finish(waitErr)
	}()

	return c, nil
}

// HandleServerRequest registers a handler for a server-initiated JSON-RPC request method.
func (c *Client) HandleServerRequest(method string, h ServerRequestHandler) {
	c.handlersMu.Lock()
	c.requestHandlers[method] = h
	c.handlersMu.Unlock()
}

// HandleServerNotification registers a handler for a server-initiated JSON-RPC notification method.
func (c *Client) HandleServerNotification(method string, h ServerNotificationHandler) {
	c.handlersMu.Lock()
	c.notificationHandler[method] = append(c.notificationHandler[method], h)
	c.handlersMu.Unlock()
}

// Initialize performs the Codex app-server `initialize` request followed by the `initialized` notification.
func (c *Client) Initialize(ctx context.Context) (*InitializeResult, error) {
	initCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		initCtx, cancel = context.WithTimeout(ctx, defaultInitializeTimeout)
		defer cancel()
	}

	params := InitializeParams{
		ClientInfo: ClientInfo{
			Name:    "xocode",
			Title:   "xocode",
			Version: "0.1.0",
		},
		Capabilities: &InitializeCapabilities{
			ExperimentalAPI:           true,
			OptOutNotificationMethods: []string{"turn/diff/updated"},
		},
	}
	var res InitializeResult
	if err := c.Request(initCtx, "initialize", params, &res); err != nil {
		return nil, err
	}
	if err := c.Notify("initialized", nil); err != nil {
		return nil, err
	}
	return &res, nil
}

// Request sends a JSON-RPC 2.0 request and decodes the response into out (if non-nil).
func (c *Client) Request(ctx context.Context, method string, params any, out any) error {
	id := IntRPCID(c.nextReqID.Add(1))
	key := id.Key()
	ch := make(chan rpcCallResult, 1)

	c.pendingMu.Lock()
	select {
	case <-c.doneCh:
		c.pendingMu.Unlock()
		return errors.New("codex app-server process already exited")
	default:
		c.pending[key] = pendingCall{method: method, ch: ch}
	}
	c.pendingMu.Unlock()

	cleanup := func() {
		c.pendingMu.Lock()
		delete(c.pending, key)
		c.pendingMu.Unlock()
	}

	if err := c.writeJSON(OutgoingRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	}); err != nil {
		cleanup()
		return err
	}

	select {
	case res := <-ch:
		if res.err != nil {
			return res.err
		}
		if out != nil && len(res.result) > 0 && !bytes.Equal(bytes.TrimSpace(res.result), []byte("null")) {
			if err := json.Unmarshal(res.result, out); err != nil {
				return fmt.Errorf("decode codex %s response: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		cleanup()
		return ctx.Err()
	case <-c.doneCh:
		cleanup()
		if c.exitErr != nil {
			return c.exitErr
		}
		return fmt.Errorf("codex app-server exited while awaiting %s", method)
	}
}

// Notify sends a JSON-RPC 2.0 notification (no response expected).
func (c *Client) Notify(method string, params any) error {
	return c.writeJSON(OutgoingNotification{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	})
}

// Respond writes a JSON-RPC 2.0 success response for a server-initiated request.
func (c *Client) Respond(id RPCID, result any) error {
	return c.writeJSON(OutgoingResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	})
}

// RespondError writes a JSON-RPC 2.0 error response for a server-initiated request.
func (c *Client) RespondError(id RPCID, code int, message string) error {
	return c.writeJSON(OutgoingResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error: &RPCError{
			Code:    code,
			Message: message,
		},
	})
}

func (c *Client) writeJSON(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal codex rpc: %w", err)
	}
	data = append(data, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed.Load() {
		return errors.New("codex client is closed")
	}
	if _, err := c.stdin.Write(data); err != nil {
		return fmt.Errorf("write codex stdin: %w", err)
	}
	return nil
}

func (c *Client) drainStderr() {
	buf := make([]byte, 1024)
	for {
		n, err := c.stderr.Read(buf)
		if n > 0 {
			c.stderrMu.Lock()
			c.stderrTail = append(c.stderrTail, buf[:n]...)
			if len(c.stderrTail) > stderrTailLimit {
				c.stderrTail = append([]byte(nil), c.stderrTail[len(c.stderrTail)-stderrTailLimit:]...)
			}
			c.stderrMu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

// StderrTail returns the last up to 2048 bytes captured from codex app-server stderr.
func (c *Client) StderrTail() string {
	c.stderrMu.Lock()
	defer c.stderrMu.Unlock()
	return strings.TrimSpace(string(c.stderrTail))
}

func (c *Client) readLoop() {
	reader := bufio.NewReaderSize(c.stdout, 64*1024)
	for {
		line, err := readBoundedLine(reader, MaxIncomingMessageBytes)
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				var msg RPCMessage
				if parseErr := json.Unmarshal(trimmed, &msg); parseErr == nil {
					c.routeMessage(&msg)
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func readBoundedLine(r *bufio.Reader, maxBytes int) ([]byte, error) {
	var out []byte
	for {
		frag, isPrefix, err := r.ReadLine()
		if len(frag) > 0 {
			if len(out)+len(frag) > maxBytes {
				return nil, fmt.Errorf("incoming JSON-RPC line exceeded %d bytes", maxBytes)
			}
			out = append(out, frag...)
		}
		if err != nil {
			return out, err
		}
		if !isPrefix {
			return out, nil
		}
	}
}

func (c *Client) routeMessage(msg *RPCMessage) {
	switch {
	case msg.IsResponse():
		c.handleResponse(msg)
	case msg.IsRequest():
		c.handleRequest(msg)
	case msg.IsNotification():
		c.handleNotification(msg)
	}
}

func (c *Client) handleResponse(msg *RPCMessage) {
	key := msg.ID.Key()
	c.pendingMu.Lock()
	call, ok := c.pending[key]
	if ok {
		delete(c.pending, key)
	}
	c.pendingMu.Unlock()
	if !ok {
		return
	}
	if msg.Error != nil {
		call.ch <- rpcCallResult{err: msg.Error}
	} else {
		call.ch <- rpcCallResult{result: msg.Result}
	}
	close(call.ch)
}

func (c *Client) handleRequest(msg *RPCMessage) {
	id := *msg.ID
	key := id.Key()

	select {
	case c.activeReqSlots <- struct{}{}:
	default:
		_ = c.RespondError(id, -32001, "Too many Codex requests are already active.")
		return
	}

	c.handlersMu.RLock()
	handler := c.requestHandlers[msg.Method]
	c.handlersMu.RUnlock()

	if handler == nil {
		<-c.activeReqSlots
		_ = c.RespondError(id, -32601, fmt.Sprintf("Method not found: %s", msg.Method))
		return
	}

	reqCtx, cancel := context.WithCancel(context.Background())
	c.reqCancelMu.Lock()
	c.activeReqCanc[key] = cancel
	c.reqCancelMu.Unlock()

	go func() {
		defer func() {
			cancel()
			c.reqCancelMu.Lock()
			delete(c.activeReqCanc, key)
			c.reqCancelMu.Unlock()
			<-c.activeReqSlots
		}()

		result, err := handler(reqCtx, id, msg.Params)
		if reqCtx.Err() != nil {
			// Cancelled by serverRequest/resolved or process exit; do not send a stale reply.
			return
		}
		if err != nil {
			var rpcErr *RPCError
			if errors.As(err, &rpcErr) {
				_ = c.RespondError(id, rpcErr.Code, rpcErr.Message)
			} else {
				_ = c.RespondError(id, -32603, err.Error())
			}
			return
		}
		_ = c.Respond(id, result)
	}()
}

func (c *Client) handleNotification(msg *RPCMessage) {
	if msg.Method == "serverRequest/resolved" {
		var resolved ServerRequestResolvedNotification
		if err := json.Unmarshal(msg.Params, &resolved); err == nil && resolved.RequestID.IsValid() {
			c.cancelActiveServerRequest(resolved.RequestID.Key())
		}
	}

	c.handlersMu.RLock()
	handlers := append([]ServerNotificationHandler(nil), c.notificationHandler[msg.Method]...)
	c.handlersMu.RUnlock()

	for _, h := range handlers {
		h(msg.Params)
	}
}

func (c *Client) cancelActiveServerRequest(key string) {
	c.reqCancelMu.Lock()
	cancel, ok := c.activeReqCanc[key]
	if ok {
		delete(c.activeReqCanc, key)
	}
	c.reqCancelMu.Unlock()
	if ok {
		cancel()
	}
}

func (c *Client) finish(waitErr error) {
	c.doneOnce.Do(func() {
		var exitErr error
		if waitErr != nil && !c.closed.Load() {
			tail := c.StderrTail()
			if tail != "" {
				exitErr = fmt.Errorf("codex app-server exited: %w (stderr: %s)", waitErr, tail)
			} else {
				exitErr = fmt.Errorf("codex app-server exited: %w", waitErr)
			}
		}
		c.exitErr = exitErr

		// Fail all pending client->server RPC requests immediately.
		c.pendingMu.Lock()
		pending := c.pending
		c.pending = make(map[string]pendingCall)
		c.pendingMu.Unlock()
		failErr := exitErr
		if failErr == nil {
			failErr = errors.New("codex app-server exited")
		}
		for _, call := range pending {
			call.ch <- rpcCallResult{err: failErr}
			close(call.ch)
		}

		// Notify onExit BEFORE cancelling active server-request contexts so
		// Session.settleAllOnExit can settle every pending RuntimeRequest as
		// RuntimeRequestExpired instead of racing with <-ctx.Done().
		if c.onExit != nil {
			c.onExit(exitErr)
		}

		// Cancel any remaining in-flight server request handlers so they release immediately.
		c.reqCancelMu.Lock()
		cancels := c.activeReqCanc
		c.activeReqCanc = make(map[string]context.CancelFunc)
		c.reqCancelMu.Unlock()
		for _, cancel := range cancels {
			cancel()
		}

		close(c.doneCh)
	})
}

// Done returns a channel closed once codex app-server exits and stdout/stderr drain.
func (c *Client) Done() <-chan struct{} {
	return c.doneCh
}

// ExitError returns the exit error after Done() closes.
func (c *Client) ExitError() error {
	<-c.doneCh
	return c.exitErr
}

// Close closes stdin and terminates the child process if it does not exit promptly.
func (c *Client) Close() error {
	c.closed.Store(true)
	c.writeMu.Lock()
	_ = c.stdin.Close()
	c.writeMu.Unlock()

	select {
	case <-c.doneCh:
		return nil
	case <-time.After(1500 * time.Millisecond):
		if c.cmd != nil && c.cmd.Process != nil {
			_ = c.cmd.Process.Kill()
		}
		<-c.doneCh
		return nil
	}
}

// ProbeVersion runs a passive `codex --version` check without opening a session,
// starting MCP servers, or triggering hooks.
func ProbeVersion(ctx context.Context, binary string, extraArgs []string, env []string) (string, error) {
	bin := strings.TrimSpace(binary)
	if bin == "" {
		bin = "codex"
	}
	probeCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		probeCtx, cancel = context.WithTimeout(ctx, probeDefaultTimeout)
		defer cancel()
	}

	args := make([]string, 0, len(extraArgs)+1)
	args = append(args, extraArgs...)
	args = append(args, "--version")

	cmd := exec.CommandContext(probeCtx, bin, args...)
	if len(env) > 0 {
		cmd.Env = env
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("codex --version failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	version := strings.TrimSpace(string(out))
	if idx := strings.IndexByte(version, '\n'); idx >= 0 {
		version = strings.TrimSpace(version[:idx])
	}
	return version, nil
}
