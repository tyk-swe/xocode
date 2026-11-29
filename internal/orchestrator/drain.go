package orchestrator

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
)

const (
	idlePollInterval    = 25 * time.Millisecond
	defaultStallTimeout = 2 * time.Second
)

type pendingWork struct {
	effects bool
	busy    []domain.ThreadShell
}

func (w pendingWork) none() bool { return !w.effects && len(w.busy) == 0 }

func (e *Engine) WaitIdle(ctx context.Context) error {
	return e.waitWhileWorking(ctx, nil)
}

func (e *Engine) WaitThreadSettled(ctx context.Context, threadID domain.ThreadID) error {
	return e.waitWhileWorking(ctx, &threadID)
}

func (e *Engine) StopBusyThreads(ctx context.Context, reason string) error {
	work, err := e.pendingWork(ctx, nil)
	if err != nil {
		return err
	}
	failures := make([]error, len(work.busy))
	for i, shell := range work.busy {
		_, failures[i] = e.StopThread(ctx, domain.ThreadStopCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: domain.NewCommandID(),
				ThreadID:  shell.ID,
				Type:      domain.CmdThreadStop,
			},
			Reason:             reason,
			StopDelegatedTasks: true,
		})
	}
	return errors.Join(failures...)
}

func (e *Engine) waitWhileWorking(ctx context.Context, threadID *domain.ThreadID) error {
	ticker := time.NewTicker(idlePollInterval)
	defer ticker.Stop()
	advancedAt := time.Now()
	for {
		work, err := e.pendingWork(ctx, threadID)
		if failure := context.Cause(e.health); failure != nil {
			return failure
		}
		if err != nil {
			return cmp.Or(ctx.Err(), err)
		}
		if work.none() {
			return nil
		}
		if e.canAdvance(work) {
			advancedAt = time.Now()
		} else if time.Since(advancedAt) >= e.stallTimeout {
			return fmt.Errorf("%w on %s", ErrStalled, describeThreads(work.busy))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-e.health.Done():
		case <-ticker.C:
		}
	}
}

func (e *Engine) pendingWork(ctx context.Context, threadID *domain.ThreadID) (pendingWork, error) {
	filter := store.ThreadListFilter{IncludeArchived: true, IncludeSubagents: true, Busy: true}
	if threadID != nil {
		filter.ThreadID = *threadID
	}
	var work pendingWork
	err := e.store.ReadTx(ctx, func(tx *store.Tx) error {
		effects, err := tx.Outbox().HasUnsettled(ctx, threadID)
		if err != nil {
			return err
		}
		busy, err := tx.Projections().ListShells(ctx, filter)
		work = pendingWork{effects: effects, busy: busy}
		return err
	})
	return work, err
}

func (e *Engine) canAdvance(work pendingWork) bool {
	return work.effects || slices.ContainsFunc(work.busy, func(shell domain.ThreadShell) bool {
		_, live := e.sessions.GetByThread(shell.ID)
		return live && shell.ActiveRunID != nil
	})
}

func describeThreads(shells []domain.ThreadShell) string {
	ids := make([]string, len(shells))
	for i, shell := range shells {
		ids[i] = "thread " + string(shell.ID)
	}
	return strings.Join(ids, ", ")
}
