package app

import (
	"context"
	"sync"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/terminal"
)

func (a *App) ListTerminals(_ context.Context, threadID domain.ThreadID) ([]domain.TerminalSession, error) {
	if a == nil || a.terminals == nil {
		return nil, nil
	}
	return a.terminals.List(threadID), nil
}

func (a *App) OpenTerminal(ctx context.Context, in domain.TerminalOpenInput) (domain.TerminalSnapshot, error) {
	if a == nil || a.terminals == nil {
		return domain.TerminalSnapshot{}, terminal.ErrManagerClosed
	}
	return a.terminals.OpenOrAttach(ctx, in)
}

func (a *App) WriteTerminal(_ context.Context, in domain.TerminalWriteInput) error {
	if a == nil || a.terminals == nil {
		return terminal.ErrManagerClosed
	}
	return a.terminals.Write(in)
}

func (a *App) ResizeTerminal(_ context.Context, in domain.TerminalResizeInput) error {
	if a == nil || a.terminals == nil {
		return terminal.ErrManagerClosed
	}
	return a.terminals.Resize(in)
}

func (a *App) CloseTerminal(_ context.Context, in domain.TerminalCloseInput) error {
	if a == nil || a.terminals == nil {
		return terminal.ErrManagerClosed
	}
	return a.terminals.CloseSession(in.ThreadID, in.TerminalID)
}

func (a *App) SubscribeTerminals() (<-chan domain.TerminalEvent, func()) {
	if a == nil || a.terminals == nil {
		ch := make(chan domain.TerminalEvent)
		close(ch)
		return ch, func() {}
	}
	return a.terminals.Subscribe()
}

func startTerminalThreadCleanup(engine *orchestrator.Engine, mgr *terminal.Manager) func() {
	if engine == nil || mgr == nil {
		return func() {}
	}
	sub := engine.SubscribeDeltas()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for live := range sub.Events() {
			if live.Event.Event.Type == domain.EventThreadDeleted && live.ThreadID != "" {
				_ = mgr.CloseThread(live.ThreadID)
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			sub.Close()
			<-done
		})
	}
}
