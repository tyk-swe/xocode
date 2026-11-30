package app

import (
	"context"
	"errors"
	"time"
)

var ErrInterrupted = errors.New("interrupted")

const interruptTimeout = 10 * time.Second

func (a *App) Drain(ctx context.Context) error {
	if a.IsReader() {
		return nil
	}
	err := a.engine.WaitIdle(ctx)
	if ctx.Err() == nil {
		return err
	}
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), interruptTimeout)
	defer cancel()
	return errors.Join(
		ErrInterrupted,
		a.engine.StopBusyThreads(stopCtx, "Interrupted by the user"),
		a.engine.WaitIdle(stopCtx),
	)
}
