package app

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
)

func (a *App) Submit(ctx context.Context, command domain.Command) (domain.CommandReceipt, error) {
	return a.engine.Dispatch(ctx, command)
}

func (a *App) SendMessage(ctx context.Context, command domain.MessageDispatchCommand) (orchestrator.SendMessageResult, error) {
	return a.engine.Runs.SendMessage(ctx, command)
}

func (a *App) CancelWorkflow(ctx context.Context, id domain.WorkflowRunID, reason string) (domain.WorkflowRun, error) {
	return a.workflows.Cancel(ctx, id, reason)
}

func (a *App) WaitForSentMessage(ctx context.Context, threadID domain.ThreadID, messageID domain.MessageID) (domain.Run, domain.ThreadProjection, error) {
	sub := a.engine.Subscribe(threadID)
	defer sub.Close()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		proj, err := a.loadThreadProjection(ctx, threadID)
		if err != nil {
			return domain.Run{}, domain.ThreadProjection{}, err
		}
		effects, err := a.store.Outbox().ListByThread(ctx, threadID, true)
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
			return domain.Run{}, proj, fmt.Errorf("%w: %s", orchestrator.ErrThreadDeleted, threadID)
		}
		select {
		case <-ctx.Done():
			return domain.Run{}, proj, ctx.Err()
		case _, ok := <-sub.Events():
			if !ok {
				return domain.Run{}, proj, orchestrator.ErrEngineClosed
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

func (a *App) WaitThread(ctx context.Context, id domain.ThreadID) error {
	return a.engine.WaitThreadSettled(ctx, id)
}

func (a *App) WaitEffects(ctx context.Context, id domain.CommandID) error {
	return a.engine.WaitForCommandEffects(ctx, id)
}

func (a *App) Drain(ctx context.Context) error { return a.engine.WaitIdle(ctx) }
