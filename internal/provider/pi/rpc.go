package pi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	defaultRequestTimeout = 30 * time.Second
	maxRPCRecordBytes     = 32 * 1024 * 1024
	terminationGrace      = time.Second
	terminationPoll       = 20 * time.Millisecond
	maxErrorDetailChars   = 200
)

type RPCRecord map[string]any

type RPCError struct {
	Operation string
	Detail    string
	Cause     error
}

func (e *RPCError) Error() string {
	if e.Detail != "" {
		return fmt.Sprintf("Pi RPC %s failed: %s.", e.Operation, e.Detail)
	}
	if e.Cause != nil {
		return fmt.Sprintf("Pi RPC %s failed: %v.", e.Operation, e.Cause)
	}
	return fmt.Sprintf("Pi RPC %s failed.", e.Operation)
}

func (e *RPCError) Unwrap() error { return e.Cause }

type RPCTimeoutError struct {
	Operation string
	Timeout   time.Duration
}

func (e *RPCTimeoutError) Error() string {
	return fmt.Sprintf("Pi RPC %s failed: timed out after %dms.", e.Operation, e.Timeout.Milliseconds())
}

type ReportedModel struct {
	Provider string
	ModelID  string
}

func ResolveModelSlug(slug string, reported []ReportedModel) (providerName, modelID string, ok bool) {
	for _, m := range reported {
		if m.Provider != "" && m.ModelID != "" && m.Provider+"/"+m.ModelID == slug {
			return m.Provider, m.ModelID, true
		}
	}
	sep := strings.IndexByte(slug, '/')
	if sep <= 0 || sep == len(slug)-1 {
		return "", "", false
	}
	return slug[:sep], slug[sep+1:], true
}

func FindReportedModel(slug string, reported []ReportedModel) (ReportedModel, bool) {
	for _, m := range reported {
		if m.Provider != "" && m.ModelID != "" && m.Provider+"/"+m.ModelID == slug {
			return m, true
		}
	}
	return ReportedModel{}, false
}

type RPCSpawnOptions struct {
	Command string
	Args    []string
	Cwd     string
	Env     []string
}

type pendingRPCRequest struct {
	ch chan rpcResponse
}

type rpcResponse struct {
	data any
	err  error
}

type RPCClient struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr io.ReadCloser
	waitFn func() error

	writeMu   sync.Mutex
	nextReqID atomic.Int64

	pendingMu sync.Mutex
	pending   map[string]pendingRPCRequest

	events chan RPCRecord

	doneOnce  sync.Once
	doneCh    chan struct{}
	exitCh    chan int
	exitCode  atomic.Int32
	hasExited atomic.Bool
	downMu    sync.Mutex
	downErr   error
	termOnce  sync.Once
}

func StartRPCClient(opts RPCSpawnOptions) (*RPCClient, error) {
	command := strings.TrimSpace(opts.Command)
	if command == "" {
		command = "pi"
	}
	cmd := exec.Command(command, opts.Args...)
	if strings.TrimSpace(opts.Cwd) != "" {
		cmd.Dir = opts.Cwd
	}
	if len(opts.Env) > 0 {
		cmd.Env = opts.Env
	}
	provider.IsolateProcessGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, &RPCError{Operation: "spawn", Cause: err}
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, &RPCError{Operation: "spawn", Cause: err}
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, &RPCError{Operation: "spawn", Cause: err}
	}

	waitFn, err := provider.StartTerminatedWithParent(cmd)
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		return nil, &RPCError{Operation: "spawn", Cause: err}
	}

	c := &RPCClient{
		cmd:     cmd,
		stdin:   stdin,
		stdout:  stdout,
		stderr:  stderr,
		waitFn:  waitFn,
		pending: make(map[string]pendingRPCRequest),
		events:  make(chan RPCRecord, 256),
		doneCh:  make(chan struct{}),
		exitCh:  make(chan int, 1),
	}
	c.exitCode.Store(-1)

	go c.watchExit()
	go c.drainStderr()
	go c.readStdout()
	return c, nil
}

func (c *RPCClient) Events() <-chan RPCRecord {
	return c.events
}

func (c *RPCClient) Done() <-chan struct{} {
	return c.doneCh
}

func (c *RPCClient) DownErr() error {
	c.downMu.Lock()
	defer c.downMu.Unlock()
	return c.downErr
}

func (c *RPCClient) ExitCode() (int, bool) {
	if !c.hasExited.Load() {
		return 0, false
	}
	return int(c.exitCode.Load()), true
}

func (c *RPCClient) watchExit() {
	err := c.waitFn()
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		} else {
			code = 1
		}
	}
	c.exitCode.Store(int32(code))
	c.hasExited.Store(true)
	select {
	case c.exitCh <- code:
	default:
	}
}

func (c *RPCClient) drainStderr() {
	_, _ = io.Copy(io.Discard, c.stderr)
}

func (c *RPCClient) readStdout() {
	defer close(c.events)
	reader := bufio.NewReaderSize(c.stdout, 64*1024)
	var lineBuf []byte
	dropping := false

	for {
		chunk, err := reader.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			if !dropping {
				if len(lineBuf)+len(chunk) > maxRPCRecordBytes {
					dropping = true
					lineBuf = lineBuf[:0]
				} else {
					lineBuf = append(lineBuf, chunk...)
				}
			}
			continue
		}

		if len(chunk) > 0 && !dropping {
			trimmed := chunk
			if trimmed[len(trimmed)-1] == '\n' {
				trimmed = trimmed[:len(trimmed)-1]
			}
			if len(lineBuf)+len(trimmed) <= maxRPCRecordBytes {
				lineBuf = append(lineBuf, trimmed...)
				if len(lineBuf) > 0 && lineBuf[len(lineBuf)-1] == '\r' {
					lineBuf = lineBuf[:len(lineBuf)-1]
				}
				if len(lineBuf) > 0 {
					c.handleLine(lineBuf)
				}
			}
		}
		lineBuf = lineBuf[:0]
		dropping = false

		if err != nil {
			if errors.Is(err, io.EOF) {
				detail := c.diagnoseStdoutClosure()
				c.failTransport(&RPCError{Operation: "read", Detail: detail})
			} else {
				c.failTransport(&RPCError{Operation: "read", Cause: err})
			}
			return
		}
	}
}

func (c *RPCClient) diagnoseStdoutClosure() string {
	if code, ok := c.ExitCode(); ok {
		return fmt.Sprintf("pi process exited with code %d", code)
	}
	timer := time.NewTimer(250 * time.Millisecond)
	defer timer.Stop()
	select {
	case code := <-c.exitCh:
		return fmt.Sprintf("pi process exited with code %d", code)
	case <-timer.C:
		if code, ok := c.ExitCode(); ok {
			return fmt.Sprintf("pi process exited with code %d", code)
		}
		return "pi process closed stdout"
	}
}

func (c *RPCClient) handleLine(line []byte) {
	var rec RPCRecord
	if err := json.Unmarshal(line, &rec); err != nil || rec == nil {
		return
	}
	if recordString(rec, "type") == "response" {
		if id, ok := rec["id"].(string); ok {
			c.pendingMu.Lock()
			pending, found := c.pending[id]
			if found {
				delete(c.pending, id)
			}
			c.pendingMu.Unlock()
			if found {
				if rec["success"] == true {
					pending.ch <- rpcResponse{data: rec["data"]}
				} else {
					op := recordString(rec, "command")
					if op == "" {
						op = "request"
					}
					pending.ch <- rpcResponse{
						err: &RPCError{
							Operation: op,
							Detail:    summarizeRPCError(rec["error"]),
						},
					}
				}
				return
			}
		}
	}
	select {
	case c.events <- rec:
	case <-c.doneCh:
	}
}

func (c *RPCClient) failTransport(err error) {
	c.doneOnce.Do(func() {
		c.downMu.Lock()
		c.downErr = err
		c.downMu.Unlock()

		c.pendingMu.Lock()
		for id, pending := range c.pending {
			delete(c.pending, id)
			pending.ch <- rpcResponse{err: err}
		}
		c.pendingMu.Unlock()

		close(c.doneCh)
	})
}

func (c *RPCClient) Send(record RPCRecord) error {
	if err := c.DownErr(); err != nil {
		return err
	}
	encoded, err := json.Marshal(record)
	if err != nil {
		return &RPCError{Operation: "write", Cause: err}
	}
	encoded = append(encoded, '\n')

	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.DownErr(); err != nil {
		return err
	}
	if _, err := c.stdin.Write(encoded); err != nil {
		writeErr := &RPCError{Operation: "write", Cause: err}
		c.failTransport(writeErr)
		return writeErr
	}
	return nil
}

func (c *RPCClient) Request(ctx context.Context, record RPCRecord, timeout time.Duration) (any, error) {
	if timeout <= 0 {
		timeout = defaultRequestTimeout
	}
	id := fmt.Sprintf("t3-%d", c.nextReqID.Add(1)-1)
	payload := make(RPCRecord, len(record)+1)
	for k, v := range record {
		payload[k] = v
	}
	payload["id"] = id

	ch := make(chan rpcResponse, 1)
	c.pendingMu.Lock()
	if err := c.DownErr(); err != nil {
		c.pendingMu.Unlock()
		return nil, err
	}
	c.pending[id] = pendingRPCRequest{ch: ch}
	c.pendingMu.Unlock()

	if err := c.Send(payload); err != nil {
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return nil, err
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	select {
	case resp := <-ch:
		return resp.data, resp.err
	case <-c.doneCh:
		select {
		case resp := <-ch:
			return resp.data, resp.err
		default:
		}
		return nil, c.DownErr()
	case <-reqCtx.Done():
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		op := recordString(record, "type")
		if op == "" {
			op = "request"
		}
		return nil, &RPCTimeoutError{Operation: op, Timeout: timeout}
	}
}

func (c *RPCClient) Terminate() {
	c.termOnce.Do(func() {
		c.failTransport(&RPCError{Operation: "terminate", Detail: "pi process was stopped"})
		c.terminateProcessGroup()
		c.writeMu.Lock()
		_ = c.stdin.Close()
		c.writeMu.Unlock()
	})
}

func (c *RPCClient) terminateProcessGroup() {
	if c.cmd == nil || c.cmd.Process == nil {
		return
	}
	pid := c.cmd.Process.Pid
	if pid <= 0 || c.hasExited.Load() {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	deadline := time.Now().Add(terminationGrace)
	for time.Now().Before(deadline) {
		if c.hasExited.Load() || processGroupGone(pid) {
			return
		}
		time.Sleep(terminationPoll)
	}
	if !c.hasExited.Load() && !processGroupGone(pid) {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
}

func processGroupGone(pid int) bool {
	err := syscall.Kill(-pid, 0)
	return errors.Is(err, syscall.ESRCH)
}

func summarizeRPCError(raw any) string {
	if raw == nil {
		return "unknown error"
	}
	var text string
	if s, ok := raw.(string); ok {
		text = s
	} else if encoded, err := json.Marshal(raw); err == nil {
		text = string(encoded)
	} else {
		text = fmt.Sprint(raw)
	}
	if len(text) > maxErrorDetailChars {
		return text[:maxErrorDetailChars] + "…"
	}
	return text
}

func recordField(input any, key string) any {
	m, ok := input.(map[string]any)
	if !ok || m == nil {
		if rec, ok := input.(RPCRecord); ok && rec != nil {
			return rec[key]
		}
		return nil
	}
	return m[key]
}

func recordString(input any, key string) string {
	v, _ := recordField(input, key).(string)
	return v
}

func recordTrimmedString(input any, key string) string {
	return strings.TrimSpace(recordString(input, key))
}

func recordNumber(input any, key string) (float64, bool) {
	switch v := recordField(input, key).(type) {
	case float64:
		return v, true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case json.Number:
		f, err := v.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func recordInt(input any, key string) (int, bool) {
	n, ok := recordNumber(input, key)
	if !ok {
		return 0, false
	}
	return int(n), true
}

func recordBool(input any, key string) bool {
	b, _ := recordField(input, key).(bool)
	return b
}
