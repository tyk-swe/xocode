package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	// maxLineBytes caps a single NDJSON line from the ACP agent at 32 MiB.
	maxLineBytes = 32 * 1024 * 1024
	// maxStderrTailBytes retains the last 32 KiB of stderr for crash diagnostics.
	maxStderrTailBytes = 32 * 1024
)

// ProcessExitedError indicates the ACP agent subprocess terminated.
type ProcessExitedError struct {
	ExitCode int
	Signal   string
	Stderr   string
	Cause    error
}

func (e *ProcessExitedError) Error() string {
	var base string
	if e.Signal != "" {
		base = fmt.Sprintf("acp process exited after signal %s", e.Signal)
	} else if e.ExitCode != 0 {
		base = fmt.Sprintf("acp process exited with code %d", e.ExitCode)
	} else if e.Cause != nil {
		base = fmt.Sprintf("acp process exited: %v", e.Cause)
	} else {
		base = "acp process exited"
	}
	if s := strings.TrimSpace(e.Stderr); s != "" {
		return base + "\n" + s
	}
	return base
}

func (e *ProcessExitedError) Unwrap() error { return e.Cause }

// ProtocolParseError indicates a malformed non-JSON line on stdout.
type ProtocolParseError struct {
	Line  string
	Cause error
}

func (e *ProtocolParseError) Error() string {
	return fmt.Sprintf("acp protocol parse error: %v", e.Cause)
}

func (e *ProtocolParseError) Unwrap() error { return e.Cause }

// RequestHandler handles an incoming agent -> client JSON-RPC request.
type RequestHandler func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError)

// NotificationHandler handles an incoming agent -> client JSON-RPC notification.
type NotificationHandler func(method string, params json.RawMessage)

// TerminationHandler is invoked once when the transport terminates (EOF, parse error, process exit).
type TerminationHandler func(err error)

type requestIDContextKey struct{}

func RequestIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(requestIDContextKey{}).(string)
	return v
}

// ProcessSpec configures how an ACP subprocess is launched.
type ProcessSpec struct {
	Command      string
	Args         []string
	Cwd          string
	Env          map[string]string
	ExtendEnv    *bool
	OnStderr     func(string)
	OnStdoutLine func(line []byte) (handled bool, err error)
}

// Transport is a strict full-duplex NDJSON JSON-RPC 2.0 client/server transport.
type Transport struct {
	in  io.ReadCloser
	out io.WriteCloser

	writeMu sync.Mutex

	nextID atomic.Int64

	pendingMu sync.Mutex
	pending   map[string]chan rpcResult

	handlerMu      sync.RWMutex
	onRequest      RequestHandler
	onNotification NotificationHandler
	onTermination  TerminationHandler
	onStdoutLine   func(line []byte) (handled bool, err error)

	// Optional subprocess handle when created via SpawnTransport.
	cmd        *exec.Cmd
	stderrTail *stderrRing
	waitDone   chan struct{}
	waitErr    error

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

// NewTransport constructs a Transport over raw reader/writer streams (useful for tests or custom pipes).
func NewTransport(in io.ReadCloser, out io.WriteCloser) *Transport {
	ctx, cancel := context.WithCancel(context.Background())
	t := &Transport{
		in:      in,
		out:     out,
		pending: make(map[string]chan rpcResult),
		ctx:     ctx,
		cancel:  cancel,
		done:    make(chan struct{}),
	}
	return t
}

// SpawnTransport starts an ACP agent subprocess over stdio and returns a started Transport.
func SpawnTransport(ctx context.Context, spec ProcessSpec) (*Transport, error) {
	if strings.TrimSpace(spec.Command) == "" {
		return nil, errors.New("acp command must not be empty")
	}
	cmd := exec.Command(spec.Command, spec.Args...)
	if spec.Cwd != "" {
		cmd.Dir = spec.Cwd
	}
	cmd.Env = buildProcessEnvWithOptions(spec.Env, spec.ExtendEnv)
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
	stderrRing := newStderrRing(maxStderrTailBytes, spec.OnStderr)
	cmd.Stderr = stderrRing

	waitFn, err := provider.StartTerminatedWithParent(cmd)
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("spawn acp process %q: %w", spec.Command, err)
	}

	t := NewTransport(stdout, stdin)
	t.cmd = cmd
	t.stderrTail = stderrRing
	t.onStdoutLine = spec.OnStdoutLine
	t.waitDone = make(chan struct{})

	go func() {
		t.waitErr = waitFn()
		close(t.waitDone)
	}()

	// If caller context cancels before Start/Close, tear down cleanly.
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

func buildProcessEnv(overrides map[string]string) []string {
	return buildProcessEnvWithOptions(overrides, nil)
}

func buildProcessEnvWithOptions(overrides map[string]string, extendEnv *bool) []string {
	if extendEnv != nil && !*extendEnv {
		out := make([]string, 0, len(overrides))
		for k, v := range overrides {
			out = append(out, k+"="+v)
		}
		return out
	}
	base := os.Environ()
	if len(overrides) == 0 {
		return base
	}
	merged := make(map[string]string, len(base)+len(overrides))
	for _, entry := range base {
		if k, v, ok := strings.Cut(entry, "="); ok {
			merged[k] = v
		}
	}
	for k, v := range overrides {
		merged[k] = v
	}
	out := make([]string, 0, len(merged))
	for k, v := range merged {
		out = append(out, k+"="+v)
	}
	return out
}

// SetHandlers registers incoming request, notification, and termination handlers.
// Must be called before Start().
func (t *Transport) SetHandlers(onReq RequestHandler, onNotif NotificationHandler, onTerm TerminationHandler) {
	t.handlerMu.Lock()
	t.onRequest = onReq
	t.onNotification = onNotif
	t.onTermination = onTerm
	t.handlerMu.Unlock()
}

// Start begins reading NDJSON JSON-RPC frames from the input stream.
func (t *Transport) Start() {
	t.wg.Add(1)
	go t.readLoop()
}

// Done returns a channel closed when the transport has terminated.
func (t *Transport) Done() <-chan struct{} {
	return t.done
}

// TerminationError returns the error that terminated the transport, if any.
func (t *Transport) TerminationError() error {
	t.termMu.RLock()
	defer t.termMu.RUnlock()
	return t.termErr
}

// Call sends a JSON-RPC 2.0 request and waits for its response.
func (t *Transport) Call(ctx context.Context, method string, params any, out any) error {
	if err := t.TerminationError(); err != nil {
		return err
	}

	id := t.nextID.Add(1)
	idRaw, _ := json.Marshal(id)
	idKey := canonicalIDKey(idRaw)

	var paramsRaw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return fmt.Errorf("marshal params for %s: %w", method, err)
		}
		paramsRaw = b
	}

	resCh := make(chan rpcResult, 1)
	t.pendingMu.Lock()
	if err := t.TerminationError(); err != nil {
		t.pendingMu.Unlock()
		return err
	}
	t.pending[idKey] = resCh
	t.pendingMu.Unlock()

	msg := RPCMessage{
		JSONRPC: JSONRPCVersion,
		ID:      idRaw,
		Method:  method,
		Params:  paramsRaw,
	}
	if err := t.writeMessage(msg); err != nil {
		t.removePending(idKey)
		return err
	}

	select {
	case res := <-resCh:
		if res.err != nil {
			return res.err
		}
		if out != nil && len(res.result) > 0 && string(res.result) != "null" {
			if err := json.Unmarshal(res.result, out); err != nil {
				return fmt.Errorf("unmarshal result for %s: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		t.removePending(idKey)
		return ctx.Err()
	case <-t.done:
		t.removePending(idKey)
		if err := t.TerminationError(); err != nil {
			return err
		}
		return io.EOF
	}
}

// Notify sends a JSON-RPC 2.0 notification (no id, no response expected).
func (t *Transport) Notify(ctx context.Context, method string, params any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := t.TerminationError(); err != nil {
		return err
	}
	var paramsRaw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return fmt.Errorf("marshal notification params for %s: %w", method, err)
		}
		paramsRaw = b
	}
	return t.writeMessage(RPCMessage{
		JSONRPC: JSONRPCVersion,
		Method:  method,
		Params:  paramsRaw,
	})
}

func (t *Transport) writeMessage(msg RPCMessage) error {
	payload, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("marshal json-rpc message: %w", err)
	}
	payload = append(payload, '\n')

	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	if err := t.TerminationError(); err != nil {
		return err
	}
	if _, err := t.out.Write(payload); err != nil {
		return fmt.Errorf("write json-rpc message: %w", err)
	}
	return nil
}

func (t *Transport) writeResponse(id json.RawMessage, result any, rpcErr *RPCError) error {
	msg := RPCMessage{
		JSONRPC: JSONRPCVersion,
		ID:      id,
	}
	if rpcErr != nil {
		msg.Error = rpcErr
	} else {
		if result == nil {
			msg.Result = json.RawMessage("{}")
		} else {
			b, err := json.Marshal(result)
			if err != nil {
				msg.Error = NewRPCError(ErrCodeInternalError, fmt.Sprintf("encode response: %v", err))
			} else {
				msg.Result = b
			}
		}
	}
	return t.writeMessage(msg)
}

func (t *Transport) removePending(key string) {
	t.pendingMu.Lock()
	delete(t.pending, key)
	t.pendingMu.Unlock()
}

func (t *Transport) readLoop() {
	defer t.wg.Done()
	reader := bufio.NewReaderSize(t.in, 64*1024)

	for {
		line, err := readBoundedLine(reader, maxLineBytes)
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				if t.onStdoutLine != nil {
					handled, filterErr := t.onStdoutLine(trimmed)
					if filterErr != nil {
						t.terminate(filterErr)
						return
					}
					if handled {
						continue
					}
				}
				if handleErr := t.handleLine(trimmed); handleErr != nil {
					t.terminate(handleErr)
					return
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				t.terminate(t.classifyProcessExit(nil))
				return
			}
			t.terminate(t.classifyProcessExit(err))
			return
		}
	}
}

func readBoundedLine(r *bufio.Reader, limit int) ([]byte, error) {
	var buf []byte
	for {
		frag, err := r.ReadSlice('\n')
		buf = append(buf, frag...)
		if len(buf) > limit {
			return nil, fmt.Errorf("acp frame exceeded maximum line size (%d bytes)", limit)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		return buf, err
	}
}

func (t *Transport) handleLine(line []byte) error {
	var msg RPCMessage
	if err := json.Unmarshal(line, &msg); err != nil {
		return &ProtocolParseError{Line: truncateString(string(line), 256), Cause: err}
	}

	// Response to one of our outgoing requests.
	if msg.Method == "" && len(msg.ID) > 0 && string(msg.ID) != "null" {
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
	}

	// Incoming notification (method present, no id).
	if msg.Method != "" && (len(msg.ID) == 0 || string(msg.ID) == "null") {
		t.handlerMu.RLock()
		fn := t.onNotification
		t.handlerMu.RUnlock()
		if fn != nil {
			fn(msg.Method, msg.Params)
		}
		return nil
	}

	// Incoming server-to-client request (method present + id present).
	if msg.Method != "" && len(msg.ID) > 0 {
		idCopy := append(json.RawMessage(nil), msg.ID...)
		paramsCopy := append(json.RawMessage(nil), msg.Params...)
		method := msg.Method

		// Handle in a separate goroutine so interactive requests (like permission prompts)
		// never deadlock the read loop or block session/update / session/cancel.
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
			reqCtx := context.WithValue(t.ctx, requestIDContextKey{}, canonicalIDKey(idCopy))
			result, rpcErr := fn(reqCtx, method, paramsCopy)
			_ = t.writeResponse(idCopy, result, rpcErr)
		}()
		return nil
	}

	return &ProtocolParseError{
		Line:  truncateString(string(line), 256),
		Cause: errors.New("json-rpc message has neither method nor response id"),
	}
}

func (t *Transport) classifyProcessExit(readErr error) error {
	if t.cmd == nil {
		if readErr != nil {
			return readErr
		}
		return &ProcessExitedError{Cause: io.EOF}
	}

	// Give cmd.Wait a short moment to observe the exit status if stdout closed first.
	select {
	case <-t.waitDone:
	case <-time.After(2 * time.Second):
	}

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
			pe := &ProcessExitedError{
				ExitCode: exitErr.ExitCode(),
				Signal:   exitSignal(exitErr),
				Stderr:   stderr,
				Cause:    t.waitErr,
			}
			return pe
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

// Close closes the transport and terminates any spawned subprocess cleanly.
func (t *Transport) Close() error {
	t.cancel()
	_ = t.out.Close()

	if t.cmd != nil && t.cmd.Process != nil {
		select {
		case <-t.waitDone:
		case <-time.After(250 * time.Millisecond):
			terminateProcessGroup(t.cmd, t.waitDone)
		}
	}

	_ = t.in.Close()
	t.terminate(t.classifyProcessExit(nil))
	t.wg.Wait()
	return nil
}

func canonicalIDKey(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		return "s:" + s
	}
	var n json.Number
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&n); err == nil {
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

// stderrRing retains the trailing N bytes of stderr output thread-safely.
type stderrRing struct {
	mu       sync.Mutex
	max      int
	buf      []byte
	onStderr func(string)
}

func newStderrRing(max int, onStderr func(string)) *stderrRing {
	return &stderrRing{max: max, onStderr: onStderr}
}

func (r *stderrRing) Write(p []byte) (int, error) {
	r.mu.Lock()
	r.buf = append(r.buf, p...)
	if len(r.buf) > r.max {
		r.buf = append([]byte(nil), r.buf[len(r.buf)-r.max:]...)
	}
	cb := r.onStderr
	r.mu.Unlock()
	if cb != nil && len(p) > 0 {
		cb(string(p))
	}
	return len(p), nil
}

func (r *stderrRing) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return string(r.buf)
}
