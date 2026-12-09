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
	idlePollInterval    = 250 * time.Millisecond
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

func (e *Engine) WaitForCommandEffects(ctx context.Context, cmdID domain.CommandID) error {
	ticker := time.NewTicker(idlePollInterval)
	defer ticker.Stop()
	for {
		effects, err := e.store.Outbox().ListByCommandID(ctx, cmdID)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(effects, effectUnsettled) {
			if i := slices.IndexFunc(effects, effectFailed); i >= 0 {
				return errors.New(effects[i].LastError)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func effectUnsettled(effect domain.OutboxEffect) bool {
	return effect.Status == domain.OutboxStatusPending || effect.Status == domain.OutboxStatusRunning
}

func effectFailed(effect domain.OutboxEffect) bool {
	return effect.Status == domain.OutboxStatusFailed
}

func (e *Engine) StopBusyThreads(ctx context.Context, reason string) error {
	work, err := e.pendingWork(ctx, nil)
	if err != nil {
		return err
	}
	parentsFirst := slices.SortedStableFunc(slices.Values(work.busy), func(a, b domain.ThreadShell) int {
		return cmp.Compare(delegationRank(a), delegationRank(b))
	})
	failures := make([]error, len(parentsFirst))
	for i, shell := range parentsFirst {
		_, failures[i] = e.stopThread(ctx, domain.ThreadStopCommand{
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
	sub := e.SubscribeAll()
	defer sub.Close()

	poll := idlePollInterval
	if e.stallTimeout > 0 {
		poll = min(poll, max(e.stallTimeout/4, 10*time.Millisecond))
	}
	ticker := time.NewTicker(poll)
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
		case _, ok := <-sub.Events():
			if !ok {
				return ErrEngineClosed
			}
		drain:
			for {
				select {
				case _, more := <-sub.Events():
					if !more {
						return ErrEngineClosed
					}
				default:
					break drain
				}
			}
		case <-ticker.C:
		}
	}
}

func (e *Engine) pendingWork(ctx context.Context, root *domain.ThreadID) (pendingWork, error) {
	var work pendingWork
	err := e.store.ReadTx(ctx, func(tx *store.Tx) error {
		scopes, err := workScopes(ctx, tx, root)
		if err != nil {
			return err
		}
		for _, scope := range scopes {
			effects, err := tx.Outbox().HasUnsettled(ctx, scope)
			if err != nil {
				return err
			}
			filter := store.ThreadListFilter{IncludeArchived: true, IncludeSubagents: true, Busy: true}
			if scope != nil {
				filter.ThreadID = *scope
			}
			busy, err := tx.Projections().ListShells(ctx, filter)
			if err != nil {
				return err
			}
			work = pendingWork{effects: work.effects || effects, busy: append(work.busy, busy...)}
		}
		return nil
	})
	return work, err
}

func workScopes(ctx context.Context, tx *store.Tx, root *domain.ThreadID) ([]*domain.ThreadID, error) {
	if root == nil {
		return []*domain.ThreadID{nil}, nil
	}
	children, err := tx.Projections().ListShells(ctx, store.ThreadListFilter{
		ParentThreadID:   *root,
		IncludeArchived:  true,
		IncludeSubagents: true,
	})
	if err != nil {
		return nil, err
	}
	scopes := []*domain.ThreadID{root}
	for _, child := range children {
		if child.Lineage.IsDelegatedTask() {
			scopes = append(scopes, &child.ID)
		}
	}
	return scopes, nil
}

func delegationRank(shell domain.ThreadShell) int {
	if shell.Lineage.IsDelegatedTask() {
		return 1
	}
	return 0
}

func (e *Engine) canAdvance(work pendingWork) bool {
	return work.effects || slices.ContainsFunc(work.busy, func(shell domain.ThreadShell) bool {
		_, live := e.sessions.GetByThread(shell.ID)
		return live && (shell.ActiveRunID != nil || shell.RunningNativeCount > 0)
	})
}

func describeThreads(shells []domain.ThreadShell) string {
	ids := make([]string, len(shells))
	for i, shell := range shells {
		ids[i] = "thread " + string(shell.ID)
	}
	return strings.Join(ids, ", ")
}
