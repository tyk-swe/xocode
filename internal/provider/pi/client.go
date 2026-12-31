package pi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	defaultMaxLineBytes = 16 * 1024 * 1024
	defaultStderrLimit  = 64 * 1024
	defaultCloseGrace   = 2 * time.Second
)

type clientSpec struct {
	Binary string
	Args   []string
	CWD    string
	Env    []string
}

type rpcClient struct {
	proc       *provider.LineProcess
	pending    provider.PendingCalls[rpcResponse]
	onEvent    func(rpcEnvelope)
	onExit     func(*rpcClient, error)
	superseded atomic.Bool
}

func spawnClient(ctx context.Context, spec clientSpec, onEvent func(rpcEnvelope), onExit func(*rpcClient, error)) (*rpcClient, error) {
	c := &rpcClient{
		onEvent: onEvent,
		onExit:  onExit,
	}
	proc, err := provider.SpawnLineProcess(provider.LineProcessConfig{
		Name:         "pi rpc",
		ExitLabel:    "pi",
		WriteLabel:   "pi rpc command",
		Binary:       spec.Binary,
		Args:         spec.Args,
		CWD:          spec.CWD,
		Env:          spec.Env,
		MaxLineBytes: defaultMaxLineBytes,
		StderrLimit:  defaultStderrLimit,
		CloseGrace:   defaultCloseGrace,
		OnLine:       c.handleLine,
		OnFinishBefore: func(exitErr error) {
			err := exitErr
			if err == nil {
				err = provider.ErrSessionStopped
			}
			c.pending.FailAll(func(key string) rpcResponse {
				return rpcResponse{ID: key, Err: err}
			})
		},
		OnFinishAfter: func(exitErr error) {
			if c.onExit != nil {
				c.onExit(c, exitErr)
			}
		},
	})
	if err != nil {
		return nil, err
	}
	c.proc = proc
	proc.Start(ctx)
	return c, nil
}

func (c *rpcClient) handleLine(trimmed []byte) {
	var env rpcEnvelope
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return
	}
	env.RawMessage = append([]byte(nil), trimmed...)
	if env.Type == "response" && env.ID != "" {
		c.pending.Resolve(env.ID, rpcResponse{
			ID:      env.ID,
			Command: env.Command,
			Success: env.Success,
			Data:    env.Data,
			Error:   env.Error,
		})
		return
	}
	if c.onEvent != nil {
		c.onEvent(env)
	}
}

func (c *rpcClient) Call(ctx context.Context, cmd rpcCommand, out any) error {
	if cmd.ID == "" {
		cmd.ID = "req_" + strconv.FormatInt(c.pending.NextID(), 10)
	}
	ch, ok := c.pending.Register(cmd.ID)
	if !ok {
		return provider.ErrSessionStopped
	}
	if err := c.proc.WriteJSON(ctx, cmd); err != nil {
		c.pending.Remove(cmd.ID)
		return err
	}
	select {
	case resp := <-ch:
		if resp.Err != nil {
			return resp.Err
		}
		if !resp.Success {
			msg := resp.Error
			if msg == "" {
				msg = fmt.Sprintf("pi rpc %s failed", cmd.Type)
			}
			return errors.New(msg)
		}
		if out != nil && len(resp.Data) > 0 && string(resp.Data) != "null" {
			if err := json.Unmarshal(resp.Data, out); err != nil {
				return fmt.Errorf("decode pi rpc %s response: %w", cmd.Type, err)
			}
		}
		return nil
	case <-ctx.Done():
		c.pending.Remove(cmd.ID)
		return ctx.Err()
	}
}

func (c *rpcClient) Send(ctx context.Context, v any) error {
	return c.proc.WriteJSON(ctx, v)
}

func (c *rpcClient) Done() <-chan struct{} {
	return c.proc.Done()
}

func (c *rpcClient) Close() error {
	return c.proc.Close()
}
