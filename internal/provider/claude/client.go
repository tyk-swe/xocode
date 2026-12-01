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
	"time"

	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	MaxIncomingLineBytes = 16 * 1024 * 1024
	stderrTailLimit      = 2048
	closeGrace           = 1500 * time.Millisecond
)

type ClientHooks struct {
	OnFrame          func(*Frame)
	OnControlRequest func(*ControlRequestMessage)
	OnExit           func(error)
}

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

	stderrTail *provider.StderrRing

	readErrMu sync.Mutex
	readErr   error

	doneOnce sync.Once
	doneCh   chan struct{}
	exitErr  error
	closed   atomic.Bool
}

func StartClient(ctx context.Context, opts LaunchOptions, hooks ClientHooks) (*Client, error) {
	binary := strings.TrimSpace(opts.Binary)
	if binary == "" {
		binary = "claude"
	}
	args := BuildCLIArgs(opts)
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
		cmd:        cmd,
		stdin:      stdin,
		stdout:     stdout,
		stderr:     stderr,
		hooks:      hooks,
		pending:    make(map[string]chan ControlResponseBody),
		stderrTail: provider.NewStderrRing(stderrTailLimit),
		doneCh:     make(chan struct{}),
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

func (c *Client) StderrTail() string {
	return c.stderrTail.String()
}

func (c *Client) readLoop() {
	reader := bufio.NewReaderSize(c.stdout, 64*1024)
	for {
		line, err := provider.ReadBoundedLine(reader, MaxIncomingLineBytes)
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
		c.readErrMu.Lock()
		readErr := c.readErr
		c.readErrMu.Unlock()

		var exitErr error
		if readErr != nil && !c.closed.Load() {
			exitErr = fmt.Errorf("claude stream read failed: %w", readErr)
		} else if waitErr != nil && !c.closed.Load() {
			tail := c.StderrTail()
			if tail != "" {
				exitErr = fmt.Errorf("claude process exited: %w (stderr: %s)", waitErr, tail)
			} else {
				exitErr = fmt.Errorf("claude process exited: %w", waitErr)
			}
		}
		c.exitErr = exitErr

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

func (c *Client) Done() <-chan struct{} {
	return c.doneCh
}

func (c *Client) ExitError() error {
	<-c.doneCh
	return c.exitErr
}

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

func (c *Client) CancelQueuedMessage(ctx context.Context, commandID string) error {
	_, err := c.SendControlRequest(ctx, ControlRequestBody{Subtype: "cancel_async_message", MessageUUID: commandID})
	return err
}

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

func (c *Client) Interrupt(ctx context.Context) error {
	_, err := c.SendControlRequest(ctx, ControlRequestBody{Subtype: "interrupt"})
	return err
}

func (c *Client) SetModel(ctx context.Context, model string) error {
	normalized := provider.NormalizeModelSlug(model)
	if normalized == "" {
		return nil
	}
	_, err := c.SendControlRequest(ctx, ControlRequestBody{
		Subtype: "set_model",
		Model:   normalized,
	})
	return err
}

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

func (c *Client) RespondControlSuccess(requestID string, payload any) error {
	msg, err := NewControlSuccessResponse(requestID, payload)
	if err != nil {
		return err
	}
	return c.WriteFrame(msg)
}

func (c *Client) RespondControlError(requestID, errMsg string) error {
	return c.WriteFrame(NewControlErrorResponse(requestID, errMsg))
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
