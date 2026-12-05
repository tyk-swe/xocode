package orchestrator

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

type RenameThreadInput struct {
	CommandID domain.CommandID
	ThreadID  domain.ThreadID
	Title     string
}

type SetThreadPinnedInput struct {
	CommandID domain.CommandID
	ThreadID  domain.ThreadID
	Pinned    bool
}

type SetThreadSettledInput struct {
	CommandID domain.CommandID
	ThreadID  domain.ThreadID
	Settled   bool
}

type SetThreadAutoSettleDisabledInput struct {
	CommandID domain.CommandID
	ThreadID  domain.ThreadID
	Disabled  bool
}

func (e *Engine) RenameThread(ctx context.Context, input RenameThreadInput) (domain.CommandReceipt, error) {
	trimmed := strings.TrimSpace(input.Title)
	if trimmed == "" {
		return domain.CommandReceipt{}, policyErr(ErrCommandRejected, input.CommandID, input.ThreadID, "", "", "thread title must not be empty")
	}
	return e.UpdateThread(ctx, domain.ThreadMetadataUpdateCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: input.CommandID,
			ThreadID:  input.ThreadID,
			Type:      domain.CmdThreadMetadataUpdate,
		},
		Title: &trimmed,
	})
}

func (e *Engine) SetThreadPinned(ctx context.Context, input SetThreadPinnedInput) (domain.CommandReceipt, error) {
	base := normalizedBase(domain.BaseCommand{CommandID: input.CommandID, ThreadID: input.ThreadID}, domain.CmdThreadPinSet)
	return e.decideThread(ctx, base, func(proj domain.ThreadProjection, now time.Time) (CommandDecision, error) {
		return e.policy.DecideThreadPinSet(proj, domain.ThreadPinSetCommand{
			BaseCommand: base,
			Pinned:      input.Pinned,
		}, now)
	})
}

func (e *Engine) SetThreadOrder(ctx context.Context, cmd domain.ThreadOrderSetCommand) (domain.CommandReceipt, error) {
	base := normalizedBase(cmd.BaseCommand, domain.CmdThreadOrderSet)
	return e.decideThread(ctx, base, func(proj domain.ThreadProjection, now time.Time) (CommandDecision, error) {
		return e.policy.DecideThreadOrderSet(proj, domain.ThreadOrderSetCommand{BaseCommand: base, Order: cmd.Order}, now)
	})
}

func (e *Engine) SetThreadSettled(ctx context.Context, input SetThreadSettledInput) (domain.CommandReceipt, error) {
	base := normalizedBase(domain.BaseCommand{CommandID: input.CommandID, ThreadID: input.ThreadID}, domain.CmdThreadSettleSet)
	return e.decideThread(ctx, base, func(proj domain.ThreadProjection, now time.Time) (CommandDecision, error) {
		return e.policy.DecideThreadSettleSet(proj, domain.ThreadSettleSetCommand{
			BaseCommand: base,
			Settled:     input.Settled,
		}, now)
	})
}

func (e *Engine) SetThreadAutoSettleDisabled(ctx context.Context, input SetThreadAutoSettleDisabledInput) (domain.CommandReceipt, error) {
	base := normalizedBase(domain.BaseCommand{CommandID: input.CommandID, ThreadID: input.ThreadID}, domain.CmdThreadAutoSettleSet)
	return e.decideThread(ctx, base, func(proj domain.ThreadProjection, now time.Time) (CommandDecision, error) {
		return e.policy.DecideThreadAutoSettleSet(proj, domain.ThreadAutoSettleSetCommand{
			BaseCommand: base,
			Disabled:    input.Disabled,
		}, now)
	})
}

func (e *Engine) AutoSettleThread(ctx context.Context, cmd domain.ThreadAutoSettleCommand) (domain.CommandReceipt, error) {
	cmd.BaseCommand = normalizedBase(cmd.BaseCommand, domain.CmdThreadAutoSettle)
	return e.decideThread(ctx, cmd.BaseCommand, func(proj domain.ThreadProjection, now time.Time) (CommandDecision, error) {
		return e.policy.DecideThreadAutoSettle(proj, cmd, now)
	})
}

func (e *Engine) MarkThreadRead(ctx context.Context, threadID domain.ThreadID) (domain.CommandReceipt, error) {
	return e.markThreadReadCmd(ctx, domain.ThreadReadMarkCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.NewCommandID(),
			ThreadID:  threadID,
			Type:      domain.CmdThreadReadMark,
		},
	})
}

func (e *Engine) markThreadReadCmd(ctx context.Context, cmd domain.ThreadReadMarkCommand) (domain.CommandReceipt, error) {
	cmd.BaseCommand = normalizedBase(cmd.BaseCommand, domain.CmdThreadReadMark)
	return e.decideThread(ctx, cmd.BaseCommand, func(proj domain.ThreadProjection, now time.Time) (CommandDecision, error) {
		return e.policy.DecideThreadReadMark(proj, cmd, now)
	})
}

func (e *Engine) CancelQueuedRun(ctx context.Context, cmd domain.QueuedRunCancelCommand) (domain.CommandReceipt, error) {
	cmd.BaseCommand = normalizedBase(cmd.BaseCommand, domain.CmdQueuedRunCancel)
	return e.decideThread(ctx, cmd.BaseCommand, func(proj domain.ThreadProjection, now time.Time) (CommandDecision, error) {
		return e.policy.DecideQueuedRunCancel(proj, cmd, now)
	})
}

func (e *Engine) EditQueuedRun(ctx context.Context, cmd domain.QueuedRunEditCommand) (domain.CommandReceipt, error) {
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

func (e *Engine) PromoteQueuedRunToSteer(ctx context.Context, cmd domain.QueuedRunPromoteToSteerCommand) (domain.CommandReceipt, error) {
	cmd.BaseCommand = normalizedBase(cmd.BaseCommand, domain.CmdQueuedRunPromoteToSteer)
	return e.decideThread(ctx, cmd.BaseCommand, func(proj domain.ThreadProjection, now time.Time) (CommandDecision, error) {
		adapter, err := e.registry.MustGet(proj.Thread.ProviderInstanceID)
		if err != nil {
			return CommandDecision{}, err
		}
		return e.policy.DecideQueuedRunPromoteToSteer(proj, cmd, adapter.Capabilities(), now)
	})
}
