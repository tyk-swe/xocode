package orchestrator

import (
	"context"
	"strings"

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

func (e *Engine) RenameThread(ctx context.Context, input RenameThreadInput) (domain.CommandReceipt, error) {
	trimmed := strings.TrimSpace(input.Title)
	if trimmed == "" {
		return domain.CommandReceipt{}, &PolicyError{
			Err:       ErrCommandRejected,
			CommandID: input.CommandID,
			ThreadID:  input.ThreadID,
			Detail:    "thread title must not be empty",
		}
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
	cmdID := input.CommandID
	if cmdID == "" {
		cmdID = domain.NewCommandID()
	}
	unlock := e.lockThread(input.ThreadID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmdID); err != nil {
		return domain.CommandReceipt{}, err
	} else if found {
		return existing, nil
	}

	proj, ok, err := e.store.Projections().Get(ctx, input.ThreadID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if !ok {
		return domain.CommandReceipt{}, ErrThreadNotFound
	}

	now := e.now()
	decision, err := e.policy.DecideThreadPinSet(proj, domain.ThreadPinSetCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: cmdID,
			ThreadID:  input.ThreadID,
			Type:      domain.CmdThreadPinSet,
		},
		Pinned: input.Pinned,
	}, now)
	if err != nil {
		return domain.CommandReceipt{}, err
	}

	receipt := domain.CommandReceipt{
		CommandID:     cmdID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(input.ThreadID),
		CommandType:   domain.CmdThreadPinSet,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmdID,
		Receipt:     &receipt,
		Events:      decision.Events,
		Projections: []domain.ThreadProjection{decision.Projection},
		Effects:     decision.Effects,
	})
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	return *res.Receipt, nil
}

func (e *Engine) SetThreadSettled(ctx context.Context, input SetThreadSettledInput) (domain.CommandReceipt, error) {
	cmdID := input.CommandID
	if cmdID == "" {
		cmdID = domain.NewCommandID()
	}
	unlock := e.lockThread(input.ThreadID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmdID); err != nil {
		return domain.CommandReceipt{}, err
	} else if found {
		return existing, nil
	}

	proj, ok, err := e.store.Projections().Get(ctx, input.ThreadID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if !ok {
		return domain.CommandReceipt{}, ErrThreadNotFound
	}

	now := e.now()
	decision, err := e.policy.DecideThreadSettleSet(proj, domain.ThreadSettleSetCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: cmdID,
			ThreadID:  input.ThreadID,
			Type:      domain.CmdThreadSettleSet,
		},
		Settled: input.Settled,
	}, now)
	if err != nil {
		return domain.CommandReceipt{}, err
	}

	receipt := domain.CommandReceipt{
		CommandID:     cmdID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(input.ThreadID),
		CommandType:   domain.CmdThreadSettleSet,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmdID,
		Receipt:     &receipt,
		Events:      decision.Events,
		Projections: []domain.ThreadProjection{decision.Projection},
		Effects:     decision.Effects,
	})
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	return *res.Receipt, nil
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
	cmdID := cmd.CommandID
	if cmdID == "" {
		cmdID = domain.NewCommandID()
	}
	unlock := e.lockThread(cmd.ThreadID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmdID); err != nil {
		return domain.CommandReceipt{}, err
	} else if found {
		return existing, nil
	}

	proj, ok, err := e.store.Projections().Get(ctx, cmd.ThreadID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if !ok {
		return domain.CommandReceipt{}, ErrThreadNotFound
	}

	now := e.now()
	decision, err := e.policy.DecideThreadReadMark(proj, domain.ThreadReadMarkCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: cmdID,
			ThreadID:  cmd.ThreadID,
			Type:      domain.CmdThreadReadMark,
		},
	}, now)
	if err != nil {
		return domain.CommandReceipt{}, err
	}

	receipt := domain.CommandReceipt{
		CommandID:     cmdID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(cmd.ThreadID),
		CommandType:   domain.CmdThreadReadMark,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmdID,
		Receipt:     &receipt,
		Events:      decision.Events,
		Projections: []domain.ThreadProjection{decision.Projection},
		Effects:     decision.Effects,
	})
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	return *res.Receipt, nil
}

func (e *Engine) CancelQueuedRun(ctx context.Context, cmd domain.QueuedRunCancelCommand) (domain.CommandReceipt, error) {
	cmdID := cmd.CommandID
	if cmdID == "" {
		cmdID = domain.NewCommandID()
	}
	unlock := e.lockThread(cmd.ThreadID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmdID); err != nil {
		return domain.CommandReceipt{}, err
	} else if found {
		return existing, nil
	}

	proj, ok, err := e.store.Projections().Get(ctx, cmd.ThreadID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if !ok {
		return domain.CommandReceipt{}, ErrThreadNotFound
	}

	now := e.now()
	normalizedCmd := domain.QueuedRunCancelCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: cmdID,
			ThreadID:  cmd.ThreadID,
			Type:      domain.CmdQueuedRunCancel,
		},
		RunID: cmd.RunID,
	}
	decision, err := e.policy.DecideQueuedRunCancel(proj, normalizedCmd, now)
	if err != nil {
		return domain.CommandReceipt{}, err
	}

	receipt := domain.CommandReceipt{
		CommandID:     cmdID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(cmd.ThreadID),
		CommandType:   domain.CmdQueuedRunCancel,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmdID,
		Receipt:     &receipt,
		Events:      decision.Events,
		Projections: []domain.ThreadProjection{decision.Projection},
		Effects:     decision.Effects,
	})
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	return *res.Receipt, nil
}

func (e *Engine) EditQueuedRun(ctx context.Context, cmd domain.QueuedRunEditCommand) (domain.CommandReceipt, error) {
	cmdID := cmd.CommandID
	if cmdID == "" {
		cmdID = domain.NewCommandID()
	}
	if cmd.ModelSelection != nil && cmd.ModelSelection.InstanceID != "" {
		if _, err := e.registry.MustGet(cmd.ModelSelection.InstanceID); err != nil {
			return domain.CommandReceipt{}, err
		}
	}

	unlock := e.lockThread(cmd.ThreadID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmdID); err != nil {
		return domain.CommandReceipt{}, err
	} else if found {
		return existing, nil
	}

	proj, ok, err := e.store.Projections().Get(ctx, cmd.ThreadID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if !ok {
		return domain.CommandReceipt{}, ErrThreadNotFound
	}

	now := e.now()
	normalizedCmd := domain.QueuedRunEditCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: cmdID,
			ThreadID:  cmd.ThreadID,
			Type:      domain.CmdQueuedRunEdit,
		},
		RunID:          cmd.RunID,
		Text:           cmd.Text,
		ModelSelection: cmd.ModelSelection,
		Attachments:    cmd.Attachments,
	}
	decision, err := e.policy.DecideQueuedRunEdit(proj, normalizedCmd, now)
	if err != nil {
		return domain.CommandReceipt{}, err
	}

	receipt := domain.CommandReceipt{
		CommandID:     cmdID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(cmd.ThreadID),
		CommandType:   domain.CmdQueuedRunEdit,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmdID,
		Receipt:     &receipt,
		Events:      decision.Events,
		Projections: []domain.ThreadProjection{decision.Projection},
		Effects:     decision.Effects,
	})
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	return *res.Receipt, nil
}

func (e *Engine) PromoteQueuedRunToSteer(ctx context.Context, cmd domain.QueuedRunPromoteToSteerCommand) (domain.CommandReceipt, error) {
	cmdID := cmd.CommandID
	if cmdID == "" {
		cmdID = domain.NewCommandID()
	}
	unlock := e.lockThread(cmd.ThreadID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmdID); err != nil {
		return domain.CommandReceipt{}, err
	} else if found {
		return existing, nil
	}

	proj, ok, err := e.store.Projections().Get(ctx, cmd.ThreadID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if !ok {
		return domain.CommandReceipt{}, ErrThreadNotFound
	}

	adapter, err := e.registry.MustGet(proj.Thread.ProviderInstanceID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}

	now := e.now()
	normalizedCmd := domain.QueuedRunPromoteToSteerCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: cmdID,
			ThreadID:  cmd.ThreadID,
			Type:      domain.CmdQueuedRunPromoteToSteer,
		},
		QueuedRunID: cmd.QueuedRunID,
		TargetRunID: cmd.TargetRunID,
	}
	decision, err := e.policy.DecideQueuedRunPromoteToSteer(proj, normalizedCmd, adapter.Capabilities(), now)
	if err != nil {
		return domain.CommandReceipt{}, err
	}

	receipt := domain.CommandReceipt{
		CommandID:     cmdID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(cmd.ThreadID),
		CommandType:   domain.CmdQueuedRunPromoteToSteer,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmdID,
		Receipt:     &receipt,
		Events:      decision.Events,
		Projections: []domain.ThreadProjection{decision.Projection},
		Effects:     decision.Effects,
	})
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	return *res.Receipt, nil
}
