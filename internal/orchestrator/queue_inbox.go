package orchestrator

import (
	"context"
	"fmt"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

func (e *Engine) setThreadPinned(ctx context.Context, cmd domain.ThreadPinSetCommand) (domain.CommandReceipt, error) {
	cmd.BaseCommand = normalizedBase(cmd.BaseCommand, domain.CmdThreadPinSet)
	return e.decideThread(ctx, cmd.BaseCommand, func(proj domain.ThreadProjection, now time.Time) (CommandDecision, error) {
		return e.policy.DecideThreadPinSet(proj, cmd, now)
	})
}

func (e *Engine) setThreadOrder(ctx context.Context, cmd domain.ThreadOrderSetCommand) (domain.CommandReceipt, error) {
	cmd.BaseCommand = normalizedBase(cmd.BaseCommand, domain.CmdThreadOrderSet)
	return e.decideThread(ctx, cmd.BaseCommand, func(proj domain.ThreadProjection, now time.Time) (CommandDecision, error) {
		return e.policy.DecideThreadOrderSet(proj, cmd, now)
	})
}

func (e *Engine) setThreadSettled(ctx context.Context, cmd domain.ThreadSettleSetCommand) (domain.CommandReceipt, error) {
	cmd.BaseCommand = normalizedBase(cmd.BaseCommand, domain.CmdThreadSettleSet)
	return e.decideThread(ctx, cmd.BaseCommand, func(proj domain.ThreadProjection, now time.Time) (CommandDecision, error) {
		return e.policy.DecideThreadSettleSet(proj, cmd, now)
	})
}

func (e *Engine) setThreadAutoSettleDisabled(ctx context.Context, cmd domain.ThreadAutoSettleSetCommand) (domain.CommandReceipt, error) {
	cmd.BaseCommand = normalizedBase(cmd.BaseCommand, domain.CmdThreadAutoSettleSet)
	return e.decideThread(ctx, cmd.BaseCommand, func(proj domain.ThreadProjection, now time.Time) (CommandDecision, error) {
		return e.policy.DecideThreadAutoSettleSet(proj, cmd, now)
	})
}

func (e *Engine) autoSettleThread(ctx context.Context, cmd domain.ThreadAutoSettleCommand) (domain.CommandReceipt, error) {
	cmd.BaseCommand = normalizedBase(cmd.BaseCommand, domain.CmdThreadAutoSettle)
	return e.decideThread(ctx, cmd.BaseCommand, func(proj domain.ThreadProjection, now time.Time) (CommandDecision, error) {
		return e.policy.DecideThreadAutoSettle(proj, cmd, now)
	})
}

func (e *Engine) markThreadRead(ctx context.Context, cmd domain.ThreadReadMarkCommand) (domain.CommandReceipt, error) {
	cmd.BaseCommand = normalizedBase(cmd.BaseCommand, domain.CmdThreadReadMark)
	return e.decideThread(ctx, cmd.BaseCommand, func(proj domain.ThreadProjection, now time.Time) (CommandDecision, error) {
		return e.policy.DecideThreadReadMark(proj, cmd, now)
	})
}

func (e *Engine) cancelQueuedRun(ctx context.Context, cmd domain.QueuedRunCancelCommand) (domain.CommandReceipt, error) {
	cmd.BaseCommand = normalizedBase(cmd.BaseCommand, domain.CmdQueuedRunCancel)
	return e.decideThread(ctx, cmd.BaseCommand, func(proj domain.ThreadProjection, now time.Time) (CommandDecision, error) {
		return e.policy.DecideQueuedRunCancel(proj, cmd, now)
	})
}

func (e *Engine) editQueuedRun(ctx context.Context, cmd domain.QueuedRunEditCommand) (domain.CommandReceipt, error) {
	cmd.BaseCommand = normalizedBase(cmd.BaseCommand, domain.CmdQueuedRunEdit)
	return e.decideThread(ctx, cmd.BaseCommand, func(proj domain.ThreadProjection, now time.Time) (CommandDecision, error) {
		if cmd.ModelSelection != nil {
			ms := *cmd.ModelSelection
			if ms.InstanceID != "" && ms.InstanceID != proj.Thread.ProviderInstanceID {
				return CommandDecision{}, policyErr(
					ErrCommandRejected, cmd.CommandID, cmd.ThreadID, ms.InstanceID, "",
					fmt.Sprintf("moving from provider %s to %s needs a provider switch", proj.Thread.ProviderInstanceID, ms.InstanceID),
				)
			}
			ms.InstanceID = proj.Thread.ProviderInstanceID
			adapter, err := e.registry.MustGet(ms.InstanceID)
			if err != nil {
				return CommandDecision{}, err
			}
			if err := e.policy.validateModes(proj.Thread.RuntimeMode, proj.Thread.InteractionMode, ms.InstanceID, adapter.Capabilities()); err != nil {
				return CommandDecision{}, err
			}
			cmd.ModelSelection = &ms
		}
		return e.policy.DecideQueuedRunEdit(proj, cmd, now)
	})
}

func (e *Engine) promoteQueuedRunToSteer(ctx context.Context, cmd domain.QueuedRunPromoteToSteerCommand) (domain.CommandReceipt, error) {
	cmd.BaseCommand = normalizedBase(cmd.BaseCommand, domain.CmdQueuedRunPromoteToSteer)
	return e.decideThread(ctx, cmd.BaseCommand, func(proj domain.ThreadProjection, now time.Time) (CommandDecision, error) {
		adapter, err := e.registry.MustGet(proj.Thread.ProviderInstanceID)
		if err != nil {
			return CommandDecision{}, err
		}
		return e.policy.DecideQueuedRunPromoteToSteer(proj, cmd, adapter.Capabilities(), now)
	})
}
