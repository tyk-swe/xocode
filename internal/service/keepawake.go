package service

import (
	"context"
	"os/exec"
	"runtime"
	"sync"

	"github.com/tyk-swe/xocode/internal/proc"
)

type InhibitorFactory func(ctx context.Context) (*exec.Cmd, bool)

type KeepAwake struct {
	enabled bool
	factory InhibitorFactory

	mu     sync.Mutex
	active bool
	cancel context.CancelFunc
	done   chan struct{}
}

func NewKeepAwake(enabled bool, factory InhibitorFactory) *KeepAwake {
	if factory == nil {
		factory = defaultInhibitorFactory
	}
	return &KeepAwake{enabled: enabled, factory: factory}
}

func (k *KeepAwake) Active() bool {
	if k == nil {
		return false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.active
}

func (k *KeepAwake) SetActive(want bool) {
	if k == nil || !k.enabled {
		return
	}
	k.mu.Lock()
	if want == k.active {
		k.mu.Unlock()
		return
	}
	if !want {
		cancel := k.cancel
		done := k.done
		k.active = false
		k.cancel = nil
		k.done = nil
		k.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		if done != nil {
			<-done
		}
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	cmd, ok := k.factory(ctx)
	if !ok || cmd == nil {
		cancel()
		k.mu.Unlock()
		return
	}
	if err := cmd.Start(); err != nil {
		cancel()
		k.mu.Unlock()
		return
	}
	done := make(chan struct{})
	k.active = true
	k.cancel = cancel
	k.done = done
	k.mu.Unlock()

	go func() {
		defer close(done)
		_ = cmd.Wait()
		k.mu.Lock()
		if k.done == done {
			k.active = false
			k.cancel = nil
			k.done = nil
		}
		k.mu.Unlock()
		cancel()
	}()
}

func (k *KeepAwake) Close() {
	k.SetActive(false)
}

func defaultInhibitorFactory(ctx context.Context) (*exec.Cmd, bool) {
	switch runtime.GOOS {
	case "darwin":
		path, err := exec.LookPath("caffeinate")
		if err != nil {
			return nil, false
		}
		cmd := exec.CommandContext(ctx, path, "-i")
		proc.KillGroupOnCancel(cmd)
		return cmd, true
	case "linux":
		path, err := exec.LookPath("systemd-inhibit")
		if err != nil {
			return nil, false
		}
		cmd := exec.CommandContext(ctx, path, "--what=idle:sleep", "--who=xocode", "--why=active coding agent run or PR watch", "sleep", "infinity")
		proc.KillGroupOnCancel(cmd)
		return cmd, true
	default:
		return nil, false
	}
}
