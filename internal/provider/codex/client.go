package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

var errRequestNotSent = errors.New("codex request not sent")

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
	proc      *provider.LineProcess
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
}

func buildAppServerArgs(baseArgs, extraArgs []string) []string {
	if len(baseArgs) > 0 {
		args := make([]string, 0, len(baseArgs)+len(extraArgs))
		args = append(args, baseArgs...)
		args = append(args, extraArgs...)
		return args
	}
	if len(extraArgs) > 0 && strings.HasPrefix(extraArgs[0], "-test.") {
		args := make([]string, 0, len(extraArgs)+1)
		args = append(args, extraArgs...)
		args = append(args, "app-server")
		return args
	}
	args := make([]string, 0, 1+len(extraArgs))
	args = append(args, "app-server")
	args = append(args, extraArgs...)
	return args
}

func StartClient(ctx context.Context, opts LaunchOptions, onExit func(error)) (*Client, error) {
	binary := strings.TrimSpace(opts.Binary)
	if binary == "" {
		binary = "codex"
	}
	args := buildAppServerArgs(opts.Args, opts.ExtraArgs)

	c := &Client{
		pending:             make(map[string]pendingCall),
		requestHandlers:     make(map[string]ServerRequestHandler),
		notificationHandler: make(map[string][]ServerNotificationHandler),
		activeReqCanc:       make(map[string]context.CancelFunc),
		activeReqSlots:      make(chan struct{}, maxConcurrentServerReqs),
		onExit:              onExit,
	}

	proc, err := provider.SpawnLineProcess(provider.LineProcessConfig{
		Name:           "codex",
		ExitLabel:      "codex app-server",
		WriteLabel:     "codex rpc",
		Binary:         binary,
		Args:           args,
		CWD:            opts.CWD,
		Env:            opts.Env,
		MaxLineBytes:   MaxIncomingMessageBytes,
		StderrLimit:    stderrTailLimit,
		CloseGrace:     closeGrace,
		OnLine:         c.handleLine,
		OnFinishBefore: c.onFinish,
	})
	if err != nil {
		return nil, err
	}
	c.proc = proc
	proc.Start(ctx)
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
	initCtx, cancel := provider.WithDefaultTimeout(ctx, defaultInitializeTimeout)
	defer cancel()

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
	if err := c.Notify(initCtx, "initialized", nil); err != nil {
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
	case <-c.proc.Done():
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

	if err := c.proc.WriteJSON(ctx, OutgoingRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	}); err != nil {
		cleanup()
		return fmt.Errorf("%w: %w", errRequestNotSent, err)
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
	case <-c.proc.Done():
		cleanup()
		if exitErr := c.proc.CurrentExitError(); exitErr != nil {
			return exitErr
		}
		return fmt.Errorf("codex app-server exited while awaiting %s", method)
	}
}

func (c *Client) Notify(ctx context.Context, method string, params any) error {
	return c.proc.WriteJSON(ctx, OutgoingNotification{JSONRPC: "2.0", Method: method, Params: params})
}

func (c *Client) Respond(id RPCID, result any) error {
	return c.proc.WriteJSON(context.Background(), OutgoingResponse{JSONRPC: "2.0", ID: id, Result: result})
}

func (c *Client) RespondError(id RPCID, code int, message string) error {
	return c.proc.WriteJSON(context.Background(), OutgoingResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &RPCError{Code: code, Message: message},
	})
}

func (c *Client) StderrTail() string    { return c.proc.StderrTail() }
func (c *Client) Done() <-chan struct{} { return c.proc.Done() }
func (c *Client) ExitError() error      { return c.proc.ExitError() }
func (c *Client) Close() error          { return c.proc.Close() }

func (c *Client) handleLine(trimmed []byte) {
	var msg RPCMessage
	if json.Unmarshal(trimmed, &msg) != nil {
		return
	}
	switch {
	case msg.IsResponse():
		c.handleResponse(&msg)
	case msg.IsRequest():
		c.handleRequest(&msg)
	case msg.IsNotification():
		c.handleNotification(&msg)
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

func (c *Client) onFinish(exitErr error) {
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
}
