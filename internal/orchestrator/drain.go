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

func (e *Engine) WaitForSentMessage(ctx context.Context, threadID domain.ThreadID, messageID domain.MessageID) (domain.Run, domain.ThreadProjection, error) {
	sub := e.sink.subscribe(threadID, wakeLifecycle)
	defer sub.Close()
	ticker := time.NewTicker(idlePollInterval)
	defer ticker.Stop()
	for {
		if failure := context.Cause(e.health); failure != nil {
			return domain.Run{}, domain.ThreadProjection{}, failure
		}
		var (
			proj    domain.ThreadProjection
			effects []domain.OutboxEffect
		)
		err := e.store.ReadTx(ctx, func(tx *store.Tx) error {
			loaded, found, err := tx.Projections().Get(ctx, threadID)
			if err != nil {
				return err
			}
			if !found {
				return ErrThreadNotFound
			}
			outbox, err := tx.Outbox().ListByThread(ctx, threadID, true)
			if err != nil {
				return err
			}
			proj, effects = loaded, outbox
			return nil
		})
		if err != nil {
			return domain.Run{}, domain.ThreadProjection{}, err
		}
		steering := hasMessageEffect(effects, domain.EffectProviderTurnSteer, messageID)
		if run, found := runOfMessage(proj, messageID); found && !steering &&
			(domain.IsRunTerminal(run.Status) && !proj.AwaitsDelegatedWork(run) ||
				run.Status == domain.RunStatusQueued && run.QueueHeld) {
			if !slices.ContainsFunc(effects, func(e domain.OutboxEffect) bool {
				return e.Request.Type == domain.EffectThreadTitleGenerate || e.Request.RunID != nil && *e.Request.RunID == run.ID
			}) {
				return run, proj, nil
			}
		}
		if proj.Thread.DeletedAt != nil {
			return domain.Run{}, proj, fmt.Errorf("%w: %s", ErrThreadDeleted, threadID)
		}
		select {
		case <-e.health.Done():
		case <-ctx.Done():
			return domain.Run{}, proj, ctx.Err()
		case _, ok := <-sub.Events():
			if !ok {
				return domain.Run{}, proj, ErrEngineClosed
			}
		case <-ticker.C:
		}
	}
}

func hasMessageEffect(effects []domain.OutboxEffect, typ domain.OutboxEffectType, messageID domain.MessageID) bool {
	return slices.ContainsFunc(effects, func(effect domain.OutboxEffect) bool {
		return effect.Request.Type == typ && effect.Request.MessageID != nil && *effect.Request.MessageID == messageID
	})
}

func runOfMessage(proj domain.ThreadProjection, messageID domain.MessageID) (domain.Run, bool) {
	for _, message := range proj.Messages {
		if message.ID != messageID || message.RunID == nil {
			continue
		}
		for _, run := range proj.Runs {
			if run.ID == *message.RunID {
				return run, true
			}
		}
	}
	return domain.Run{}, false
}

func (e *Engine) WaitForCommandEffects(ctx context.Context, cmdID domain.CommandID) error {
	sub := e.sink.register("", wakeOnly, cmdID)
	defer sub.Close()
	ticker := time.NewTicker(idlePollInterval)
	defer ticker.Stop()
	for {
		if failure := context.Cause(e.health); failure != nil {
			return failure
		}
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
		case <-e.health.Done():
		case <-ctx.Done():
			return ctx.Err()
		case _, ok := <-sub.Events():
			if !ok {
				return ErrEngineClosed
			}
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

func (e *Engine) waitWhileWorking(ctx context.Context, threadID *domain.ThreadID) error {
	sub := e.sink.subscribe("", wakeOnly)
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
