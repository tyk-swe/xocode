package claude

import (
	"context"
	"errors"
	"fmt"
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
	proc      *provider.LineProcess
	hooks     ClientHooks
	nextReqID atomic.Int64

	pendingMu sync.Mutex
	pending   map[string]chan ControlResponseBody
}

func StartClient(ctx context.Context, opts LaunchOptions, hooks ClientHooks) (*Client, error) {
	binary := strings.TrimSpace(opts.Binary)
	if binary == "" {
		binary = "claude"
	}

	c := &Client{
		hooks:   hooks,
		pending: make(map[string]chan ControlResponseBody),
	}

	proc, err := provider.SpawnLineProcess(provider.LineProcessConfig{
		Name:           "claude",
		ExitLabel:      "claude process",
		WriteLabel:     "claude frame",
		Binary:         binary,
		Args:           BuildCLIArgs(opts),
		CWD:            opts.CWD,
		Env:            opts.Env,
		MaxLineBytes:   MaxIncomingLineBytes,
		StderrLimit:    stderrTailLimit,
		CloseGrace:     closeGrace,
		OnLine:         c.handleLine,
		OnFinishBefore: c.failPending,
		OnFinishAfter:  hooks.OnExit,
	})
	if err != nil {
		return nil, err
	}
	c.proc = proc
	proc.Start(ctx)
	return c, nil
}

func (c *Client) StderrTail() string    { return c.proc.StderrTail() }
func (c *Client) Done() <-chan struct{} { return c.proc.Done() }
func (c *Client) ExitError() error      { return c.proc.ExitError() }
func (c *Client) Close() error          { return c.proc.Close() }

func (c *Client) handleLine(trimmed []byte) {
	frame, err := ParseFrame(trimmed)
	if err != nil {
		return
	}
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
		go c.hooks.OnControlRequest(frame.ControlRequest)
		return
	}
	if c.hooks.OnFrame != nil {
		c.hooks.OnFrame(frame)
	}
}

func (c *Client) failPending(exitErr error) {
	c.pendingMu.Lock()
	pending := c.pending
	c.pending = make(map[string]chan ControlResponseBody)
	c.pendingMu.Unlock()

	errMsg := "claude process exited"
	if exitErr != nil {
		errMsg = exitErr.Error()
	}
	for reqID, ch := range pending {
		ch <- ControlResponseBody{Subtype: "error", RequestID: reqID, Error: errMsg}
		close(ch)
	}
}

func (c *Client) WriteFrame(ctx context.Context, v any) error {
	return c.proc.WriteJSON(ctx, v)
}

func (c *Client) SendUserMessage(ctx context.Context, sessionID, commandID string, body OutgoingMessageBody) error {
	return c.WriteFrame(ctx, NewUserPromptFrame(sessionID, commandID, body))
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
	case <-c.proc.Done():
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

	if err := c.WriteFrame(ctx, NewControlRequestFrame(reqID, body)); err != nil {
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
	case <-c.proc.Done():
		cleanup()
		if exitErr := c.proc.CurrentExitError(); exitErr != nil {
			return ControlResponseBody{}, exitErr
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
	_, err := c.SendControlRequest(ctx, ControlRequestBody{Subtype: "set_model", Model: normalized})
	return err
}

func (c *Client) SetPermissionMode(ctx context.Context, mode string) error {
	if strings.TrimSpace(mode) == "" {
		return nil
	}
	_, err := c.SendControlRequest(ctx, ControlRequestBody{Subtype: "set_permission_mode", Mode: mode})
	return err
}

func (c *Client) ApplyFlagSettings(ctx context.Context, settings map[string]any) error {
	if len(settings) == 0 {
		return nil
	}
	_, err := c.SendControlRequest(ctx, ControlRequestBody{Subtype: "apply_flag_settings", Settings: settings})
	return err
}

func (c *Client) RespondControlSuccess(requestID string, payload any) error {
	msg, err := NewControlSuccessResponse(requestID, payload)
	if err != nil {
		return err
	}
	return c.WriteFrame(context.Background(), msg)
}

func (c *Client) RespondControlError(requestID, errMsg string) error {
	return c.WriteFrame(context.Background(), NewControlErrorResponse(requestID, errMsg))
}
