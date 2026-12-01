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
	MaxIncomingMessageBytes  = 32 * 1024 * 1024
	maxConcurrentServerReqs  = 32
	stderrTailLimit          = 2048
	defaultInitializeTimeout = 30 * time.Second
	closeGrace               = 1500 * time.Millisecond
)

type ServerRequestHandler func(ctx context.Context, id RPCID, params json.RawMessage) (any, error)

type ServerNotificationHandler func(params json.RawMessage)

type pendingCall struct {
	method string
	ch     chan rpcCallResult
}

type rpcCallResult struct {
	result json.RawMessage
	err    error
}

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

	stderrTail *provider.StderrRing

	readErrMu sync.Mutex
	readErr   error

	doneOnce sync.Once
	doneCh   chan struct{}
	exitErr  error
	closed   atomic.Bool
}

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
	if cwd := provider.CanonicalizeCWD(opts.CWD); cwd != "" {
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

	wait, err := provider.StartTerminatedWithParent(cmd)
	if err != nil {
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
		stderrTail:          provider.NewStderrRing(stderrTailLimit),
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
		c.stderrTail.Drain(c.stderr)
	}()
	go func() {
		defer wg.Done()
		c.readLoop()
	}()
	go func() {
		wg.Wait()
		c.finish(wait())
	}()

	return c, nil
}

func (c *Client) HandleServerRequest(method string, h ServerRequestHandler) {
	c.handlersMu.Lock()
	c.requestHandlers[method] = h
	c.handlersMu.Unlock()
}

func (c *Client) HandleServerNotification(method string, h ServerNotificationHandler) {
	c.handlersMu.Lock()
	c.notificationHandler[method] = append(c.notificationHandler[method], h)
	c.handlersMu.Unlock()
}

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

func (c *Client) Notify(method string, params any) error {
	return c.writeJSON(OutgoingNotification{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	})
}

func (c *Client) Respond(id RPCID, result any) error {
	return c.writeJSON(OutgoingResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	})
}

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

func (c *Client) StderrTail() string {
	return c.stderrTail.String()
}

func (c *Client) readLoop() {
	reader := bufio.NewReaderSize(c.stdout, 64*1024)
	for {
		line, err := provider.ReadBoundedLine(reader, MaxIncomingMessageBytes)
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
			if !errors.Is(err, io.EOF) && !c.closed.Load() {
				c.readErrMu.Lock()
				c.readErr = err
				c.readErrMu.Unlock()
				go c.abortAfterReadError()
			}
			return
		}
	}
}

func (c *Client) abortAfterReadError() {
	c.writeMu.Lock()
	_ = c.stdin.Close()
	c.writeMu.Unlock()
	provider.TerminateProcessGroup(c.cmd, c.doneCh)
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
		c.readErrMu.Lock()
		readErr := c.readErr
		c.readErrMu.Unlock()

		var exitErr error
		if readErr != nil && !c.closed.Load() {
			exitErr = fmt.Errorf("codex stream read failed: %w", readErr)
		} else if waitErr != nil && !c.closed.Load() {
			tail := c.StderrTail()
			if tail != "" {
				exitErr = fmt.Errorf("codex app-server exited: %w (stderr: %s)", waitErr, tail)
			} else {
				exitErr = fmt.Errorf("codex app-server exited: %w", waitErr)
			}
		}
		c.exitErr = exitErr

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

		// Notify onExit before cancelling server-request contexts so pending requests expire cleanly.
		if c.onExit != nil {
			c.onExit(exitErr)
		}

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

func (c *Client) Done() <-chan struct{} {
	return c.doneCh
}

func (c *Client) ExitError() error {
	<-c.doneCh
	return c.exitErr
}

func (c *Client) Close() error {
	c.closed.Store(true)
	c.writeMu.Lock()
	_ = c.stdin.Close()
	c.writeMu.Unlock()

	if provider.WaitClosed(c.doneCh, closeGrace) {
		return nil
	}
	provider.TerminateProcessGroup(c.cmd, c.doneCh)
	<-c.doneCh
	return nil
}
