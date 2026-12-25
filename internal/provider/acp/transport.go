package acp

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	maxLineBytes       = 32 * 1024 * 1024
	maxStderrTailBytes = 32 * 1024
	closeGrace         = 250 * time.Millisecond
)

type ProcessExitedError struct {
	ExitCode int
	Signal   string
	Stderr   string
	Cause    error
}

func (e *ProcessExitedError) Error() string {
	var base string
	switch {
	case e.Signal != "":
		base = fmt.Sprintf("acp process exited after signal %s", e.Signal)
	case e.ExitCode != 0:
		base = fmt.Sprintf("acp process exited with code %d", e.ExitCode)
	case e.Cause != nil:
		base = fmt.Sprintf("acp process exited: %v", e.Cause)
	default:
		base = "acp process exited"
	}
	if s := strings.TrimSpace(e.Stderr); s != "" {
		return base + "\n" + s
	}
	return base
}

func (e *ProcessExitedError) Unwrap() error { return e.Cause }

type ProtocolParseError struct {
	Line  string
	Cause error
}

func (e *ProtocolParseError) Error() string {
	return fmt.Sprintf("acp protocol parse error: %v", e.Cause)
}

func (e *ProtocolParseError) Unwrap() error { return e.Cause }

type RequestHandler func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError)
type NotificationHandler func(method string, params json.RawMessage)
type TerminationHandler func(err error)

type ProcessSpec struct {
	Command  string
	Args     []string
	Cwd      string
	Env      map[string]string
	ExactEnv bool
}

type Transport struct {
	proc    *provider.LineProcess
	pending provider.PendingCalls[rpcResult]

	handlerMu      sync.RWMutex
	onRequest      RequestHandler
	onNotification NotificationHandler
	onTermination  TerminationHandler

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

type rpcResult struct {
	result json.RawMessage
	err    error
}

func newTransport() *Transport {
	ctx, cancel := context.WithCancel(context.Background())
	return &Transport{ctx: ctx, cancel: cancel}
}

func (t *Transport) processConfig(spec ProcessSpec) provider.LineProcessConfig {
	env := make([]string, 0, len(spec.Env))
	for k, v := range spec.Env {
		env = append(env, k+"="+v)
	}
	return provider.LineProcessConfig{
		Name:           "acp",
		ExitLabel:      "acp process",
		WriteLabel:     "json-rpc message",
		Binary:         spec.Command,
		Args:           spec.Args,
		CWD:            spec.Cwd,
		Env:            env,
		ExactEnv:       spec.ExactEnv,
		MaxLineBytes:   maxLineBytes,
		StderrLimit:    maxStderrTailBytes,
		CloseGrace:     closeGrace,
		EOFGrace:       closeGrace,
		OnLine:         t.handleLine,
		FormatExit:     classifyACPExit,
		OnFinishBefore: t.onFinishBefore,
		OnFinishAfter:  t.onFinishAfter,
	}
}

func NewTransport(in io.ReadCloser, out io.WriteCloser) *Transport {
	t := newTransport()
	t.proc = provider.NewStreamLineProcess(in, out, t.processConfig(ProcessSpec{}))
	return t
}

func SpawnTransport(ctx context.Context, spec ProcessSpec) (*Transport, error) {
	if strings.TrimSpace(spec.Command) == "" {
		return nil, errors.New("acp command must not be empty")
	}
	t := newTransport()
	proc, err := provider.SpawnLineProcess(t.processConfig(spec))
	if err != nil {
		t.cancel()
		return nil, err
	}
	t.proc = proc
	if ctx != nil && ctx.Done() != nil {
		go func() {
			select {
			case <-ctx.Done():
				_ = t.Close()
			case <-t.Done():
			}
		}()
	}
	return t, nil
}

func (t *Transport) SetHandlers(onReq RequestHandler, onNotif NotificationHandler, onTerm TerminationHandler) {
	t.handlerMu.Lock()
	t.onRequest, t.onNotification, t.onTermination = onReq, onNotif, onTerm
	t.handlerMu.Unlock()
}

func (t *Transport) Start()                  { t.proc.Start(context.Background()) }
func (t *Transport) Done() <-chan struct{}   { return t.proc.Done() }
func (t *Transport) TerminationError() error { return t.proc.CurrentExitError() }

func marshalRPCParams(kind, method string, params any) (json.RawMessage, error) {
	if params == nil {
		return nil, nil
	}
	b, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("marshal %s for %s: %w", kind, method, err)
	}
	return b, nil
}

type PendingCall struct {
	transport *Transport
	method    string
	idKey     string
	resCh     <-chan rpcResult
}

func (t *Transport) StartCall(ctx context.Context, method string, params any) (*PendingCall, error) {
	if err := t.TerminationError(); err != nil {
		return nil, err
	}
	paramsRaw, err := marshalRPCParams("params", method, params)
	if err != nil {
		return nil, err
	}

	idRaw, _ := json.Marshal(t.pending.NextID())
	idKey := canonicalIDKey(idRaw)

	resCh, ok := t.pending.Register(idKey)
	if !ok {
		return nil, cmp.Or(t.TerminationError(), provider.ErrSessionStopped)
	}

	if err := t.writeMessage(ctx, RPCMessage{
		JSONRPC: JSONRPCVersion,
		ID:      idRaw,
		Method:  method,
		Params:  paramsRaw,
	}); err != nil {
		t.pending.Remove(idKey)
		return nil, err
	}

	return &PendingCall{
		transport: t,
		method:    method,
		idKey:     idKey,
		resCh:     resCh,
	}, nil
}

func (p *PendingCall) Wait(ctx context.Context, out any) error {
	select {
	case res, ok := <-p.resCh:
		if !ok {
			return cmp.Or(p.transport.TerminationError(), io.EOF)
		}
		if res.err != nil {
			return res.err
		}
		if out != nil && len(res.result) > 0 && string(res.result) != "null" {
			if err := json.Unmarshal(res.result, out); err != nil {
				return fmt.Errorf("unmarshal result for %s: %w", p.method, err)
			}
		}
		return nil
	case <-ctx.Done():
		p.transport.pending.Remove(p.idKey)
		return ctx.Err()
	case <-p.transport.Done():
		p.transport.pending.Remove(p.idKey)
		return cmp.Or(p.transport.TerminationError(), io.EOF)
	}
}

func (t *Transport) Call(ctx context.Context, method string, params any, out any) error {
	call, err := t.StartCall(ctx, method, params)
	if err != nil {
		return err
	}
	return call.Wait(ctx, out)
}

func (t *Transport) Notify(ctx context.Context, method string, params any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := t.TerminationError(); err != nil {
		return err
	}
	paramsRaw, err := marshalRPCParams("notification params", method, params)
	if err != nil {
		return err
	}
	return t.writeMessage(ctx, RPCMessage{JSONRPC: JSONRPCVersion, Method: method, Params: paramsRaw})
}

func (t *Transport) writeMessage(ctx context.Context, msg RPCMessage) error {
	if err := t.TerminationError(); err != nil {
		return err
	}
	err := t.proc.WriteJSON(ctx, msg)
	if errors.Is(err, provider.ErrWriterClosed) {
		return provider.ErrSessionStopped
	}
	return err
}

func (t *Transport) writeResponse(id json.RawMessage, result any, rpcErr *RPCError) error {
	msg := RPCMessage{JSONRPC: JSONRPCVersion, ID: id}
	switch {
	case rpcErr != nil:
		msg.Error = rpcErr
	case result == nil:
		msg.Result = json.RawMessage("{}")
	default:
		b, err := json.Marshal(result)
		if err != nil {
			msg.Error = NewRPCError(ErrCodeInternalError, fmt.Sprintf("encode response: %v", err))
		} else {
			msg.Result = b
		}
	}
	return t.writeMessage(context.Background(), msg)
}

func (t *Transport) handleLine(line []byte) {
	var msg RPCMessage
	if err := json.Unmarshal(line, &msg); err != nil {
		t.proc.Abort(&ProtocolParseError{Line: truncateString(string(line), 256), Cause: err})
		return
	}

	hasID := len(msg.ID) > 0 && string(msg.ID) != "null"
	switch {
	case msg.Method == "" && hasID:
		key := canonicalIDKey(msg.ID)
		if msg.Error != nil {
			t.pending.Resolve(key, rpcResult{err: msg.Error})
		} else {
			t.pending.Resolve(key, rpcResult{result: msg.Result})
		}

	case msg.Method != "" && !hasID:
		t.handlerMu.RLock()
		fn := t.onNotification
		t.handlerMu.RUnlock()
		if fn != nil {
			fn(msg.Method, msg.Params)
		}

	case msg.Method != "" && hasID:
		idCopy := append(json.RawMessage(nil), msg.ID...)
		paramsCopy := append(json.RawMessage(nil), msg.Params...)
		method := msg.Method

		t.wg.Add(1)
		go func() {
			defer t.wg.Done()
			t.handlerMu.RLock()
			fn := t.onRequest
			t.handlerMu.RUnlock()
			if fn == nil {
				_ = t.writeResponse(idCopy, nil, NewRPCError(ErrCodeMethodNotFound, fmt.Sprintf("method not found: %s", method)))
				return
			}
			result, rpcErr := fn(t.ctx, method, paramsCopy)
			_ = t.writeResponse(idCopy, result, rpcErr)
		}()

	default:
		t.proc.Abort(&ProtocolParseError{
			Line:  truncateString(string(line), 256),
			Cause: errors.New("json-rpc message has neither method nor response id"),
		})
	}
}

func (t *Transport) onFinishBefore(err error) {
	termErr := cmp.Or(err, io.EOF)
	t.cancel()
	t.pending.FailAll(func(string) rpcResult { return rpcResult{err: termErr} })
}

func (t *Transport) onFinishAfter(err error) {
	t.handlerMu.RLock()
	onTerm := t.onTermination
	t.handlerMu.RUnlock()
	if onTerm != nil {
		onTerm(cmp.Or(err, io.EOF))
	}
}

func classifyACPExit(info provider.LineProcessExit) error {
	if info.Closed {
		return provider.ErrSessionStopped
	}
	if info.ReadErr != nil {
		return info.ReadErr
	}
	if info.Stream {
		return &ProcessExitedError{Cause: io.EOF}
	}
	if info.WaitErr == nil {
		return &ProcessExitedError{ExitCode: 0, Stderr: info.Stderr}
	}
	var exitErr *exec.ExitError
	if errors.As(info.WaitErr, &exitErr) {
		return &ProcessExitedError{
			ExitCode: exitErr.ExitCode(),
			Signal:   provider.ExitSignal(exitErr),
			Stderr:   info.Stderr,
			Cause:    info.WaitErr,
		}
	}
	return &ProcessExitedError{Stderr: info.Stderr, Cause: info.WaitErr}
}

func (t *Transport) Close() error {
	t.cancel()
	_ = t.proc.Close()
	t.wg.Wait()
	return nil
}

func canonicalIDKey(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return "s:" + s
	}
	var n json.Number
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if dec.Decode(&n) == nil {
		return "n:" + n.String()
	}
	return "r:" + string(trimmed)
}

func truncateString(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
