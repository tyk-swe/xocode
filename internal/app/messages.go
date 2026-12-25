package app

import (
	"context"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
)

func (a *App) Submit(ctx context.Context, command domain.Command) (domain.CommandReceipt, error) {
	receipt, err := a.engine.Dispatch(ctx, command)
	if err != nil {
		return receipt, err
	}
	if _, returned := command.(domain.ThreadReadMarkCommand); returned && a.scheduler != nil {
		a.scheduler.TriggerReturnCompaction(command.GetThreadID())
	}
	return receipt, nil
}

func (a *App) SendMessage(ctx context.Context, command domain.MessageDispatchCommand) (orchestrator.SendMessageResult, error) {
	return a.engine.Runs.SendMessage(ctx, command)
}

func (a *App) CancelWorkflow(ctx context.Context, id domain.WorkflowRunID, reason string) (domain.WorkflowRun, error) {
	return a.workflows.Cancel(ctx, id, reason)
}

func (a *App) WaitForSentMessage(ctx context.Context, threadID domain.ThreadID, messageID domain.MessageID) (domain.Run, domain.ThreadProjection, error) {
	return a.engine.WaitForSentMessage(ctx, threadID, messageID)
}

func (a *App) WaitThread(ctx context.Context, id domain.ThreadID) error {
	return a.engine.WaitThreadSettled(ctx, id)
}

func (a *App) WaitEffects(ctx context.Context, id domain.CommandID) error {
	return a.engine.WaitForCommandEffects(ctx, id)
}

func (a *App) Drain(ctx context.Context) error { return a.engine.WaitIdle(ctx) }
