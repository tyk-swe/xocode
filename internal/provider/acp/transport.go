package acp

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
	maxLineBytes       = 32 * 1024 * 1024
	maxStderrTailBytes = 32 * 1024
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
	Command string
	Args    []string
	Cwd     string
	Env     map[string]string
}

type Transport struct {
	in     io.ReadCloser
	out    *provider.FrameWriter
	nextID atomic.Int64

	pendingMu sync.Mutex
	pending   map[string]chan rpcResult

	handlerMu      sync.RWMutex
	onRequest      RequestHandler
	onNotification NotificationHandler
	onTermination  TerminationHandler

	cmd        *exec.Cmd
	waitFn     func() error
	waitOnce   sync.Once
	stderr     io.ReadCloser
	stderrTail *provider.StderrRing
	stderrDone chan struct{}
	waitDone   chan struct{}
	waitErr    error
	readDone   chan struct{}
	started    atomic.Bool
	closed     atomic.Bool

	ctx    context.Context
	cancel context.CancelFunc

	termOnce sync.Once
	termMu   sync.RWMutex
	termErr  error
	done     chan struct{}
	wg       sync.WaitGroup
}

type rpcResult struct {
	result json.RawMessage
	err    error
}

func NewTransport(in io.ReadCloser, out io.WriteCloser) *Transport {
	ctx, cancel := context.WithCancel(context.Background())
	return &Transport{
		in:       in,
		out:      provider.NewFrameWriter(out, nil),
		pending:  make(map[string]chan rpcResult),
		readDone: make(chan struct{}),
		ctx:      ctx,
		cancel:   cancel,
		done:     make(chan struct{}),
	}
}

func SpawnTransport(ctx context.Context, spec ProcessSpec) (*Transport, error) {
	if strings.TrimSpace(spec.Command) == "" {
		return nil, errors.New("acp command must not be empty")
	}
	command, err := provider.ResolveExecutable(spec.Command)
	if err != nil {
		return nil, fmt.Errorf("spawn acp process: %w", err)
	}
	cmd := exec.Command(command, spec.Args...)
	if spec.Cwd != "" {
		cmd.Dir = spec.Cwd
	}
	cmd.Env = provider.MergeEnv(nil, spec.Env)
	provider.IsolateProcessGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("acp stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("acp stdout pipe: %w", err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("acp stderr pipe: %w", err)
	}
	stderrRing := provider.NewStderrRing(maxStderrTailBytes)

	waitFn, err := provider.StartTerminatedWithParent(cmd)
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderrPipe.Close()
		return nil, fmt.Errorf("spawn acp process %q: %w", command, err)
	}

	t := NewTransport(stdout, stdin)
	t.cmd = cmd
	t.waitFn = waitFn
	t.stderr = stderrPipe
	t.stderrTail = stderrRing
	t.stderrDone = make(chan struct{})
	t.waitDone = make(chan struct{})
	go func() {
		defer close(t.stderrDone)
		stderrRing.Drain(stderrPipe)
	}()

	if ctx != nil && ctx.Done() != nil {
		go func() {
			select {
			case <-ctx.Done():
				_ = t.Close()
			case <-t.done:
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

func (t *Transport) Start() {
	t.started.Store(true)
	t.wg.Add(1)
	go t.readLoop()
}

func (t *Transport) Done() <-chan struct{} { return t.done }

func (t *Transport) TerminationError() error {
	t.termMu.RLock()
	defer t.termMu.RUnlock()
	return t.termErr
}

func (t *Transport) waitProcess() {
	if t.waitFn == nil {
		return
	}
	t.waitOnce.Do(func() {
		if t.stderrDone != nil {
			provider.WaitClosed(t.stderrDone, 250*time.Millisecond)
		}
		t.waitErr = t.waitFn()
		close(t.waitDone)
	})
}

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
	resCh     chan rpcResult
}

func (t *Transport) StartCall(ctx context.Context, method string, params any) (*PendingCall, error) {
	if err := t.TerminationError(); err != nil {
		return nil, err
	}
	paramsRaw, err := marshalRPCParams("params", method, params)
	if err != nil {
		return nil, err
	}

	id := t.nextID.Add(1)
	idRaw, _ := json.Marshal(id)
	idKey := canonicalIDKey(idRaw)

	resCh := make(chan rpcResult, 1)
	t.pendingMu.Lock()
	if err := t.TerminationError(); err != nil {
		t.pendingMu.Unlock()
		return nil, err
	}
	t.pending[idKey] = resCh
	t.pendingMu.Unlock()

	if err := t.writeMessage(ctx, RPCMessage{
		JSONRPC: JSONRPCVersion,
		ID:      idRaw,
		Method:  method,
		Params:  paramsRaw,
	}); err != nil {
		t.removePending(idKey)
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
	case res := <-p.resCh:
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
		p.transport.removePending(p.idKey)
		return ctx.Err()
	case <-p.transport.done:
		p.transport.removePending(p.idKey)
		if err := p.transport.TerminationError(); err != nil {
			return err
		}
		return io.EOF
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
	payload, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("marshal json-rpc message: %w", err)
	}
	if err := t.TerminationError(); err != nil {
		return err
	}
	writeErr := t.out.Write(ctx, append(payload, '\n'))
	switch {
	case writeErr == nil:
		return nil
	case errors.Is(writeErr, provider.ErrWriterClosed):
		return provider.ErrSessionStopped
	default:
		return fmt.Errorf("write json-rpc message: %w", writeErr)
	}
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

func (t *Transport) removePending(key string) {
	t.pendingMu.Lock()
	delete(t.pending, key)
	t.pendingMu.Unlock()
}

func (t *Transport) readLoop() {
	defer t.wg.Done()
	defer close(t.readDone)
	reader := bufio.NewReaderSize(t.in, 64*1024)

	for {
		line, err := provider.ReadBoundedLine(reader, maxLineBytes)
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			if handleErr := t.handleLine(trimmed); handleErr != nil {
				t.terminate(handleErr)
				return
			}
		}
		if err != nil {
			if t.closed.Load() {
				go t.waitProcess()
				t.terminate(provider.ErrSessionStopped)
				return
			}
			if !errors.Is(err, io.EOF) {
				t.terminate(err)
				if t.cmd != nil {
					t.out.Close()
					go t.waitProcess()
					if !provider.WaitClosed(t.waitDone, 200*time.Millisecond) {
						provider.TerminateProcessGroup(t.cmd, t.waitDone)
					}
				}
				return
			}
			if t.cmd != nil {
				go t.waitProcess()
				if !provider.WaitClosed(t.waitDone, 250*time.Millisecond) {
					t.out.Close()
					if !provider.WaitClosed(t.waitDone, 250*time.Millisecond) {
						provider.TerminateProcessGroup(t.cmd, t.waitDone)
					}
				}
			}
			t.terminate(t.classifyProcessExit(nil))
			return
		}
	}
}

func (t *Transport) handleLine(line []byte) error {
	var msg RPCMessage
	if err := json.Unmarshal(line, &msg); err != nil {
		return &ProtocolParseError{Line: truncateString(string(line), 256), Cause: err}
	}

	hasID := len(msg.ID) > 0 && string(msg.ID) != "null"
	switch {
	case msg.Method == "" && hasID:
		key := canonicalIDKey(msg.ID)
		t.pendingMu.Lock()
		ch, ok := t.pending[key]
		if ok {
			delete(t.pending, key)
		}
		t.pendingMu.Unlock()
		if ok {
			if msg.Error != nil {
				ch <- rpcResult{err: msg.Error}
			} else {
				ch <- rpcResult{result: msg.Result}
			}
		}
		return nil

	case msg.Method != "" && !hasID:
		t.handlerMu.RLock()
		fn := t.onNotification
		t.handlerMu.RUnlock()
		if fn != nil {
			fn(msg.Method, msg.Params)
		}
		return nil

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
		return nil

	default:
		return &ProtocolParseError{
			Line:  truncateString(string(line), 256),
			Cause: errors.New("json-rpc message has neither method nor response id"),
		}
	}
}

func (t *Transport) classifyProcessExit(readErr error) error {
	if t.cmd == nil {
		if readErr != nil {
			return readErr
		}
		return &ProcessExitedError{Cause: io.EOF}
	}

	provider.WaitClosed(t.waitDone, 250*time.Millisecond)
	stderr := ""
	if t.stderrTail != nil {
		stderr = t.stderrTail.String()
	}

	select {
	case <-t.waitDone:
		if t.waitErr == nil {
			return &ProcessExitedError{ExitCode: 0, Stderr: stderr, Cause: readErr}
		}
		var exitErr *exec.ExitError
		if errors.As(t.waitErr, &exitErr) {
			return &ProcessExitedError{
				ExitCode: exitErr.ExitCode(),
				Signal:   provider.ExitSignal(exitErr),
				Stderr:   stderr,
				Cause:    t.waitErr,
			}
		}
		return &ProcessExitedError{Stderr: stderr, Cause: t.waitErr}
	default:
		return &ProcessExitedError{Stderr: stderr, Cause: readErr}
	}
}

func (t *Transport) terminate(err error) {
	if err == nil {
		err = io.EOF
	}
	t.termOnce.Do(func() {
		t.termMu.Lock()
		t.termErr = err
		t.termMu.Unlock()

		t.cancel()

		t.pendingMu.Lock()
		pending := t.pending
		t.pending = make(map[string]chan rpcResult)
		t.pendingMu.Unlock()
		for _, ch := range pending {
			ch <- rpcResult{err: err}
		}

		close(t.done)

		t.handlerMu.RLock()
		onTerm := t.onTermination
		t.handlerMu.RUnlock()
		if onTerm != nil {
			onTerm(err)
		}
	})
}

func (t *Transport) Close() error {
	t.closed.Store(true)
	t.cancel()
	t.out.Close()

	if t.cmd != nil && t.cmd.Process != nil {
		if !t.started.Load() {
			go t.waitProcess()
		} else {
			select {
			case <-t.readDone:
				go t.waitProcess()
			default:
			}
		}
		if !provider.WaitClosed(t.waitDone, 250*time.Millisecond) {
			provider.TerminateProcessGroup(t.cmd, t.waitDone)
			if !provider.WaitClosed(t.waitDone, 0) {
				if t.in != nil {
					_ = t.in.Close()
				}
				if t.stderr != nil {
					_ = t.stderr.Close()
				}
				provider.WaitClosed(t.readDone, 500*time.Millisecond)
				go t.waitProcess()
				provider.WaitClosed(t.waitDone, 2*time.Second)
			}
		}
	} else {
		_ = t.in.Close()
	}

	t.terminate(provider.ErrSessionStopped)
	if t.cmd != nil {
		if t.in != nil {
			_ = t.in.Close()
		}
		if t.stderr != nil {
			_ = t.stderr.Close()
		}
	}
	t.wg.Wait()
	if t.waitFn != nil {
		go t.waitProcess()
		provider.WaitClosed(t.waitDone, 2*time.Second)
	}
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
