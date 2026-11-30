package muse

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
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	defaultStartupTimeout = 20 * time.Second
	defaultRequestTimeout = 30 * time.Second
	shutdownGrace         = 2 * time.Second
	shutdownPoll          = 20 * time.Millisecond
	maxIncomingLineBytes  = 32 * 1024 * 1024
	stderrTailLimit       = 4096
)

func MakeEnvironment(baseEnv []string, overrides []string) []string {
	src := baseEnv
	if len(src) == 0 {
		src = os.Environ()
	}
	out := make([]string, 0, len(src)+len(overrides)+1)
	for _, entry := range src {
		eq := strings.IndexByte(entry, '=')
		if eq <= 0 {
			continue
		}
		if strings.EqualFold(entry[:eq], "META_API_KEY") {
			continue
		}
		out = append(out, entry)
	}
	out = setEnvVar(out, "MUSE_NO_AUTO_UPDATE", "1")
	for _, entry := range overrides {
		eq := strings.IndexByte(entry, '=')
		if eq <= 0 {
			continue
		}
		out = setEnvVar(out, entry[:eq], entry[eq+1:])
	}
	return out
}

func setEnvVar(env []string, key, value string) []string {
	prefix := key + "="
	for i, entry := range env {
		eq := strings.IndexByte(entry, '=')
		if eq > 0 && strings.EqualFold(entry[:eq], key) {
			env[i] = prefix + value
			return env
		}
	}
	return append(env, prefix+value)
}

func ApprovalMode(mode domain.RuntimeMode) string {
	if mode == domain.RuntimeModeFullAccess {
		return "allowAll"
	}
	return "promptUnmatched"
}

func PermissionProfile(mode domain.RuntimeMode) string {
	if mode == domain.RuntimeModeFullAccess {
		return ":unrestricted"
	}
	return ":ask-me"
}

type ServeOptions struct {
	ReadOnly       bool
	SessionLogging bool
	RuntimeMode    domain.RuntimeMode
}

func ServeArgs(opts ServeOptions) []string {
	args := []string{"serve"}
	if opts.ReadOnly {
		args = append(args, "--disable-shell", "--disable-write")
		if !opts.SessionLogging {
			args = append(args, "--no-session-log")
		}
		return args
	}
	args = append(args, "--trust-workspace")
	if opts.RuntimeMode == domain.RuntimeModeFullAccess {
		args = append(args, "--disable-sandbox")
	}
	return args
}

func InitializeParams(readOnly bool) map[string]any {
	requested := []string{"sessionMcp"}
	if readOnly {
		requested = []string{}
	}
	return map[string]any{
		"clientInfo": map[string]any{
			"name":    "t3_code",
			"title":   "T3 Code",
			"version": "1",
		},
		"capabilities": map[string]any{
			"requestedCapabilities": requested,
		},
	}
}

type MSPError struct {
	Code    int
	Message string
	Kind    string
	Data    json.RawMessage
}

func (e *MSPError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("MSP error %d", e.Code)
}

type InitializeResult struct {
	GrantedCapabilities []string `json:"grantedCapabilities"`
	MuseHome            string   `json:"museHome,omitempty"`
	Schema              *struct {
		Version     *int   `json:"version,omitempty"`
		Fingerprint string `json:"fingerprint,omitempty"`
	} `json:"schema,omitempty"`
}

func (r InitializeResult) HasCapability(capName string) bool {
	for _, c := range r.GrantedCapabilities {
		if c == capName {
			return true
		}
	}
	return false
}

type Notification struct {
	Method string
	Params json.RawMessage
}

type ServerRequestHandler func(method string, params json.RawMessage) (any, error)

type rpcEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcErrorWire   `json:"error,omitempty"`
}

type rpcErrorWire struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

type rpcResult struct {
	raw json.RawMessage
	err error
}

type MSPClientOptions struct {
	Binary         string
	ExtraArgs      []string
	Cwd            string
	Env            []string
	ReadOnly       bool
	SessionLogging bool
	RuntimeMode    domain.RuntimeMode
	StartupTimeout time.Duration
	OnServerReq    ServerRequestHandler
}

type MSPClient struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr io.ReadCloser
	waitFn func() error

	initResult InitializeResult

	writeMu   sync.Mutex
	nextReqID atomic.Int64

	pendingMu sync.Mutex
	pending   map[string]chan rpcResult

	onServerReq ServerRequestHandler
	notifs      chan Notification

	stderrMu   sync.Mutex
	stderrTail []byte

	doneOnce  sync.Once
	doneCh    chan struct{}
	hasExited atomic.Bool
	exitCode  atomic.Int32
	downMu    sync.Mutex
	downErr   error
	closeOnce sync.Once
}

func StartMSPClient(ctx context.Context, opts MSPClientOptions) (*MSPClient, error) {
	binary := strings.TrimSpace(opts.Binary)
	if binary == "" {
		binary = "muse"
	}
	serveArgs := ServeArgs(ServeOptions{
		ReadOnly:       opts.ReadOnly,
		SessionLogging: opts.SessionLogging,
		RuntimeMode:    opts.RuntimeMode,
	})
	args := make([]string, 0, len(opts.ExtraArgs)+len(serveArgs))
	args = append(args, opts.ExtraArgs...)
	args = append(args, serveArgs...)

	cmd := exec.Command(binary, args...)
	if strings.TrimSpace(opts.Cwd) != "" {
		cmd.Dir = opts.Cwd
	}
	if len(opts.Env) > 0 {
		cmd.Env = opts.Env
	}
	provider.IsolateProcessGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("muse stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("muse stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("muse stderr pipe: %w", err)
	}

	waitFn, err := provider.StartTerminatedWithParent(cmd)
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		return nil, fmt.Errorf("spawn muse (%s): %w", binary, err)
	}

	c := &MSPClient{
		cmd:         cmd,
		stdin:       stdin,
		stdout:      stdout,
		stderr:      stderr,
		waitFn:      waitFn,
		pending:     make(map[string]chan rpcResult),
		onServerReq: opts.OnServerReq,
		notifs:      make(chan Notification, 256),
		doneCh:      make(chan struct{}),
	}
	c.exitCode.Store(-1)

	go c.watchExit()
	go c.readStderr()
	go c.readStdout()

	startupTimeout := opts.StartupTimeout
	if startupTimeout <= 0 {
		startupTimeout = defaultStartupTimeout
	}
	initCtx, cancel := context.WithTimeout(ctx, startupTimeout)
	defer cancel()

	rawInit, err := c.Request(initCtx, "initialize", InitializeParams(opts.ReadOnly))
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("muse initialize: %w", err)
	}
	var initRes InitializeResult
	if err := json.Unmarshal(rawInit, &initRes); err != nil {
		c.Close()
		return nil, fmt.Errorf("decode muse initialize result: %w", err)
	}
	if initRes.Schema == nil || initRes.Schema.Version == nil || *initRes.Schema.Version != 1 {
		c.Close()
		return nil, errors.New("Muse SDK returned an unsupported protocol envelope version.")
	}
	c.initResult = initRes
	return c, nil
}

func (c *MSPClient) InitializeResult() InitializeResult {
	return c.initResult
}

func (c *MSPClient) Notifications() <-chan Notification {
	return c.notifs
}

func (c *MSPClient) Done() <-chan struct{} {
	return c.doneCh
}

func (c *MSPClient) DownErr() error {
	c.downMu.Lock()
	defer c.downMu.Unlock()
	return c.downErr
}

func (c *MSPClient) ExitCode() (int, bool) {
	if !c.hasExited.Load() {
		return 0, false
	}
	return int(c.exitCode.Load()), true
}

func (c *MSPClient) LastStderrLine() string {
	c.stderrMu.Lock()
	defer c.stderrMu.Unlock()
	lines := strings.Split(string(c.stderrTail), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if trimmed := strings.TrimSpace(lines[i]); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func (c *MSPClient) MintCommandID() string {
	return uuid.NewString()
}

func (c *MSPClient) Request(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	return c.call(ctx, method, params)
}

func (c *MSPClient) Command(ctx context.Context, method string, params map[string]any, commandID string) (json.RawMessage, error) {
	if commandID == "" {
		commandID = c.MintCommandID()
	}
	payload := make(map[string]any, len(params)+1)
	for k, v := range params {
		payload[k] = v
	}
	payload["commandId"] = commandID
	return c.call(ctx, method, payload)
}

func (c *MSPClient) call(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	if err := c.DownErr(); err != nil {
		return nil, err
	}
	id := c.nextReqID.Add(1)
	idKey := fmt.Sprintf("%d", id)
	if params == nil {
		params = map[string]any{}
	}
	frame := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}
	encoded, err := json.Marshal(frame)
	if err != nil {
		return nil, err
	}
	encoded = append(encoded, '\n')

	ch := make(chan rpcResult, 1)
	c.pendingMu.Lock()
	if err := c.DownErr(); err != nil {
		c.pendingMu.Unlock()
		return nil, err
	}
	c.pending[idKey] = ch
	c.pendingMu.Unlock()

	if err := c.writeRaw(encoded); err != nil {
		c.pendingMu.Lock()
		delete(c.pending, idKey)
		c.pendingMu.Unlock()
		return nil, err
	}

	select {
	case res := <-ch:
		return res.raw, res.err
	case <-c.doneCh:
		select {
		case res := <-ch:
			return res.raw, res.err
		default:
		}
		return nil, c.DownErr()
	case <-ctx.Done():
		c.pendingMu.Lock()
		delete(c.pending, idKey)
		c.pendingMu.Unlock()
		return nil, ctx.Err()
	}
}

func (c *MSPClient) writeRaw(line []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.DownErr(); err != nil {
		return err
	}
	if _, err := c.stdin.Write(line); err != nil {
		c.failTransport(fmt.Errorf("muse write failed: %w", err))
		return err
	}
	return nil
}

func (c *MSPClient) watchExit() {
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
	if code != 0 {
		reason := c.LastStderrLine()
		msg := fmt.Sprintf("Muse exited unexpectedly (%d)", code)
		if reason != "" {
			msg += ": " + reason
		}
		c.failTransport(errors.New(msg))
	}
}

func (c *MSPClient) readStderr() {
	buf := make([]byte, 4096)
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

func (c *MSPClient) readStdout() {
	reader := bufio.NewReaderSize(c.stdout, 64*1024)
	var lineBuf []byte
	dropping := false

	for {
		chunk, err := reader.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			if !dropping {
				if len(lineBuf)+len(chunk) > maxIncomingLineBytes {
					dropping = true
					lineBuf = lineBuf[:0]
				} else {
					lineBuf = append(lineBuf, chunk...)
				}
			}
			continue
		}

		if len(chunk) > 0 && !dropping {
			trimmed := bytes.TrimRight(chunk, "\r\n")
			if len(lineBuf)+len(trimmed) <= maxIncomingLineBytes {
				lineBuf = append(lineBuf, trimmed...)
				if len(lineBuf) > 0 {
					c.handleLine(lineBuf)
				}
			}
		}
		lineBuf = lineBuf[:0]
		dropping = false

		if err != nil {
			if errors.Is(err, io.EOF) {
				msg := "Muse connection closed unexpectedly"
				if reason := c.LastStderrLine(); reason != "" {
					msg += ": " + reason
				}
				c.failTransport(errors.New(msg))
			} else {
				c.failTransport(fmt.Errorf("muse read failed: %w", err))
			}
			return
		}
	}
}

func (c *MSPClient) handleLine(line []byte) {
	var env rpcEnvelope
	if err := json.Unmarshal(line, &env); err != nil {
		return
	}
	hasID := len(env.ID) > 0 && string(env.ID) != "null"

	// Incoming server request
	if hasID && env.Method != "" {
		go c.handleServerRequest(env.ID, env.Method, env.Params)
		return
	}

	// Incoming response to our request
	if hasID && env.Method == "" {
		key := normalizeIDKey(env.ID)
		c.pendingMu.Lock()
		ch, ok := c.pending[key]
		if ok {
			delete(c.pending, key)
		}
		c.pendingMu.Unlock()
		if !ok {
			return
		}
		if env.Error != nil {
			mspErr := &MSPError{
				Code:    env.Error.Code,
				Message: env.Error.Message,
				Data:    env.Error.Data,
			}
			var dataObj struct {
				Kind string `json:"kind"`
			}
			if len(env.Error.Data) > 0 && json.Unmarshal(env.Error.Data, &dataObj) == nil {
				mspErr.Kind = dataObj.Kind
			}
			ch <- rpcResult{err: mspErr}
			return
		}
		ch <- rpcResult{raw: env.Result}
		return
	}

	// Incoming notification
	if env.Method != "" {
		select {
		case c.notifs <- Notification{Method: env.Method, Params: env.Params}:
		case <-c.doneCh:
		}
	}
}

func (c *MSPClient) handleServerRequest(rawID json.RawMessage, method string, params json.RawMessage) {
	var result any
	var err error
	if c.onServerReq != nil {
		result, err = c.onServerReq(method, params)
	} else if method == "approval/request" || method == "userInput/request" {
		result = map[string]any{}
	} else {
		err = fmt.Errorf("Unsupported Muse server request: %s", method)
	}

	var resp map[string]any
	if err != nil {
		resp = map[string]any{
			"jsonrpc": "2.0",
			"id":      json.RawMessage(rawID),
			"error": map[string]any{
				"code":    -32601,
				"message": err.Error(),
			},
		}
	} else {
		if result == nil {
			result = map[string]any{}
		}
		resp = map[string]any{
			"jsonrpc": "2.0",
			"id":      json.RawMessage(rawID),
			"result":  result,
		}
	}
	encoded, mErr := json.Marshal(resp)
	if mErr != nil {
		return
	}
	encoded = append(encoded, '\n')
	_ = c.writeRaw(encoded)
}

func (c *MSPClient) failTransport(err error) {
	c.doneOnce.Do(func() {
		c.downMu.Lock()
		c.downErr = err
		c.downMu.Unlock()

		c.pendingMu.Lock()
		for k, ch := range c.pending {
			delete(c.pending, k)
			ch <- rpcResult{err: err}
		}
		c.pendingMu.Unlock()

		close(c.doneCh)
		close(c.notifs)
	})
}

func (c *MSPClient) Close() {
	c.closeOnce.Do(func() {
		c.failTransport(errors.New("Muse host closed"))
		c.writeMu.Lock()
		_ = c.stdin.Close()
		c.writeMu.Unlock()
		c.terminateProcessGroup()
	})
}

func (c *MSPClient) terminateProcessGroup() {
	if c.cmd == nil || c.cmd.Process == nil {
		return
	}
	pid := c.cmd.Process.Pid
	if pid <= 0 || c.hasExited.Load() {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	deadline := time.Now().Add(shutdownGrace)
	for time.Now().Before(deadline) {
		if c.hasExited.Load() || errors.Is(syscall.Kill(-pid, 0), syscall.ESRCH) {
			return
		}
		time.Sleep(shutdownPoll)
	}
	if !c.hasExited.Load() && !errors.Is(syscall.Kill(-pid, 0), syscall.ESRCH) {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
}

func normalizeIDKey(raw json.RawMessage) string {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	return strings.TrimSpace(string(raw))
}
