package claude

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
	"syscall"
	"time"

	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	// MaxIncomingLineBytes bounds a single NDJSON frame from Claude CLI stdout.
	MaxIncomingLineBytes = 16 * 1024 * 1024
	stderrTailLimit      = 2048
	probeDefaultTimeout  = 5 * time.Second
	closeGrace           = 1500 * time.Millisecond
)

// ClientHooks receives parsed frames and lifecycle notifications from a live Claude CLI process.
type ClientHooks struct {
	OnFrame          func(*Frame)
	OnControlRequest func(*ControlRequestMessage)
	OnExit           func(error)
}

// Client manages a single Claude CLI child process speaking bidirectional NDJSON over stdio.
type Client struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stdout    io.ReadCloser
	stderr    io.ReadCloser
	hooks     ClientHooks
	writeMu   sync.Mutex
	nextReqID atomic.Int64

	pendingMu sync.Mutex
	pending   map[string]chan ControlResponseBody

	stderrMu   sync.Mutex
	stderrTail []byte

	doneOnce sync.Once
	doneCh   chan struct{}
	exitErr  error
	closed   atomic.Bool
}

// StartClient spawns the Claude CLI subprocess and begins reading NDJSON frames.
func StartClient(ctx context.Context, opts LaunchOptions, hooks ClientHooks) (*Client, error) {
	binary := strings.TrimSpace(opts.Binary)
	if binary == "" {
		binary = "claude"
	}
	args := BuildCLIArgs(opts)
	cmd := exec.Command(binary, args...)
	if cwd := CanonicalizeCWD(opts.CWD); cwd != "" {
		cmd.Dir = cwd
	}
	cmd.Env = prepareClaudeEnv(opts.Env, opts.HomePath)
	provider.IsolateProcessGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("claude stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("claude stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("claude stderr pipe: %w", err)
	}

	wait, err := provider.StartTerminatedWithParent(cmd)
	if err != nil {
		return nil, fmt.Errorf("spawn claude (%s): %w", binary, err)
	}

	c := &Client{
		cmd:     cmd,
		stdin:   stdin,
		stdout:  stdout,
		stderr:  stderr,
		hooks:   hooks,
		pending: make(map[string]chan ControlResponseBody),
		doneCh:  make(chan struct{}),
	}

	// Ensure context cancellation tears down the child if StartClient's lifetime ctx ends.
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
		c.finish(wait())
	}()

	return c, nil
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

// StderrTail returns the last up to 2048 bytes captured from Claude CLI stderr.
func (c *Client) StderrTail() string {
	c.stderrMu.Lock()
	defer c.stderrMu.Unlock()
	return strings.TrimSpace(string(c.stderrTail))
}

func (c *Client) readLoop() {
	reader := bufio.NewReaderSize(c.stdout, 64*1024)
	for {
		line, err := readBoundedLine(reader, MaxIncomingLineBytes)
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				frame, parseErr := ParseFrame(trimmed)
				if parseErr == nil {
					c.dispatchFrame(frame)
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
				return nil, fmt.Errorf("incoming NDJSON line exceeded %d bytes", maxBytes)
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

func (c *Client) dispatchFrame(frame *Frame) {
	if frame.ControlResponse != nil {
		resp := frame.ControlResponse.Response
		c.pendingMu.Lock()
		ch, ok := c.pending[resp.RequestID]
		if ok {
			delete(c.pending, resp.RequestID)
		}
		c.pendingMu.Unlock()
		if ok {
			ch <- resp
			close(ch)
			return
		}
	}

	if frame.ControlRequest != nil && c.hooks.OnControlRequest != nil {
		req := frame.ControlRequest
		go c.hooks.OnControlRequest(req)
		return
	}

	if c.hooks.OnFrame != nil {
		c.hooks.OnFrame(frame)
	}
}

func (c *Client) finish(waitErr error) {
	c.doneOnce.Do(func() {
		var exitErr error
		if waitErr != nil && !c.closed.Load() {
			tail := c.StderrTail()
			if tail != "" {
				exitErr = fmt.Errorf("claude process exited: %w (stderr: %s)", waitErr, tail)
			} else {
				exitErr = fmt.Errorf("claude process exited: %w", waitErr)
			}
		}
		c.exitErr = exitErr

		// Fail any pending outbound control requests immediately.
		c.pendingMu.Lock()
		pending := c.pending
		c.pending = make(map[string]chan ControlResponseBody)
		c.pendingMu.Unlock()
		errMsg := "claude process exited"
		if exitErr != nil {
			errMsg = exitErr.Error()
		}
		for reqID, ch := range pending {
			ch <- ControlResponseBody{
				Subtype:   "error",
				RequestID: reqID,
				Error:     errMsg,
			}
			close(ch)
		}

		close(c.doneCh)
		if c.hooks.OnExit != nil {
			c.hooks.OnExit(exitErr)
		}
	})
}

// Done returns a channel closed when the Claude CLI process exits and all stdout/stderr is drained.
func (c *Client) Done() <-chan struct{} {
	return c.doneCh
}

// ExitError returns the process exit error after Done() closes.
func (c *Client) ExitError() error {
	<-c.doneCh
	return c.exitErr
}

// WriteFrame marshals v as a single NDJSON line and writes it to Claude CLI stdin.
func (c *Client) WriteFrame(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal claude frame: %w", err)
	}
	data = append(data, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed.Load() {
		return errors.New("claude client is closed")
	}
	if _, err := c.stdin.Write(data); err != nil {
		return fmt.Errorf("write claude stdin: %w", err)
	}
	return nil
}

func (c *Client) SendUserMessage(sessionID, commandID string, body OutgoingMessageBody) error {
	return c.WriteFrame(NewUserPromptFrame(sessionID, commandID, body))
}

func (c *Client) SendSteerUserMessage(sessionID, commandID string, body OutgoingMessageBody) error {
	return c.WriteFrame(NewSteerUserPromptFrame(sessionID, commandID, body))
}

func (c *Client) CancelQueuedMessage(ctx context.Context, commandID string) error {
	_, err := c.SendControlRequest(ctx, ControlRequestBody{Subtype: "cancel_async_message", MessageUUID: commandID})
	return err
}

// SendControlRequest sends a control_request and awaits its matching control_response.
func (c *Client) SendControlRequest(ctx context.Context, body ControlRequestBody) (ControlResponseBody, error) {
	reqID := fmt.Sprintf("req_%d", c.nextReqID.Add(1))
	ch := make(chan ControlResponseBody, 1)

	c.pendingMu.Lock()
	select {
	case <-c.doneCh:
		c.pendingMu.Unlock()
		return ControlResponseBody{}, errors.New("claude process already exited")
	default:
		c.pending[reqID] = ch
	}
	c.pendingMu.Unlock()

	cleanup := func() {
		c.pendingMu.Lock()
		delete(c.pending, reqID)
		c.pendingMu.Unlock()
	}

	if err := c.WriteFrame(NewControlRequestFrame(reqID, body)); err != nil {
		cleanup()
		return ControlResponseBody{}, err
	}

	select {
	case resp := <-ch:
		if resp.Subtype == "error" {
			return resp, fmt.Errorf("claude control_request %s failed: %s", body.Subtype, resp.Error)
		}
		return resp, nil
	case <-ctx.Done():
		cleanup()
		return ControlResponseBody{}, ctx.Err()
	case <-c.doneCh:
		cleanup()
		if c.exitErr != nil {
			return ControlResponseBody{}, c.exitErr
		}
		return ControlResponseBody{}, errors.New("claude process exited while awaiting control response")
	}
}

// Interrupt sends an interrupt control_request to the live Claude CLI process.
func (c *Client) Interrupt(ctx context.Context) error {
	_, err := c.SendControlRequest(ctx, ControlRequestBody{Subtype: "interrupt"})
	return err
}

// SetModel requests an in-session model switch. Passing "" or "Default" is a no-op
// because "Default" is a sentinel, never a literal model ID.
func (c *Client) SetModel(ctx context.Context, model string) error {
	normalized := NormalizeModel(model)
	if normalized == "" {
		return nil
	}
	_, err := c.SendControlRequest(ctx, ControlRequestBody{
		Subtype: "set_model",
		Model:   normalized,
	})
	return err
}

// SetPermissionMode sends a set_permission_mode control request.
func (c *Client) SetPermissionMode(ctx context.Context, mode string) error {
	if strings.TrimSpace(mode) == "" {
		return nil
	}
	_, err := c.SendControlRequest(ctx, ControlRequestBody{
		Subtype: "set_permission_mode",
		Mode:    mode,
	})
	return err
}

func (c *Client) ApplyFlagSettings(ctx context.Context, settings map[string]any) error {
	if len(settings) == 0 {
		return nil
	}
	_, err := c.SendControlRequest(ctx, ControlRequestBody{
		Subtype:  "apply_flag_settings",
		Settings: settings,
	})
	return err
}

func (c *Client) SetMcpServers(ctx context.Context, servers map[string]any) (ControlResponseBody, error) {
	return c.SendControlRequest(ctx, ControlRequestBody{
		Subtype: "mcp_set_servers",
		Servers: servers,
	})
}

// RespondControlSuccess writes a success control_response for a CLI-initiated control_request.
func (c *Client) RespondControlSuccess(requestID string, payload any) error {
	msg, err := NewControlSuccessResponse(requestID, payload)
	if err != nil {
		return err
	}
	return c.WriteFrame(msg)
}

// RespondControlError writes an error control_response for a CLI-initiated control_request.
func (c *Client) RespondControlError(requestID, errMsg string) error {
	return c.WriteFrame(NewControlErrorResponse(requestID, errMsg))
}

// Close gracefully closes stdin and terminates the child process if it does not exit promptly.
func (c *Client) Close() error {
	c.closed.Store(true)
	c.writeMu.Lock()
	_ = c.stdin.Close()
	c.writeMu.Unlock()

	if c.exitsWithin(closeGrace) {
		return nil
	}
	if c.cmd.Process.Signal(syscall.SIGTERM) == nil && c.exitsWithin(closeGrace) {
		return nil
	}
	_ = c.cmd.Process.Kill()
	<-c.doneCh
	return nil
}

func (c *Client) exitsWithin(grace time.Duration) bool {
	select {
	case <-c.doneCh:
		return true
	case <-time.After(grace):
		return false
	}
}

// ProbeVersion runs a passive `claude --version` check without opening a session,
// starting MCP servers, or triggering hooks.
func ProbeVersion(ctx context.Context, binary string, extraArgs []string, env []string) (string, error) {
	bin := strings.TrimSpace(binary)
	if bin == "" {
		bin = "claude"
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
	cmd.Env = prepareClaudeEnv(env, "")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("claude --version failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	version := strings.TrimSpace(string(out))
	if idx := strings.IndexByte(version, '\n'); idx >= 0 {
		version = strings.TrimSpace(version[:idx])
	}
	return version, nil
}
