package orchestrator

import (
	"context"
	"fmt"
	"slices"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/handoff"
)

type MergeBackResult struct {
	Receipt        domain.CommandReceipt
	TargetThreadID domain.ThreadID
	Projection     domain.ThreadProjection
}

func (e *Engine) MergeBackThread(ctx context.Context, cmd domain.ThreadMergeBackCommand) (MergeBackResult, error) {
	if cmd.CommandID == "" {
		cmd.CommandID = domain.NewCommandID()
	}
	fork, ok, err := e.store.Projections().Get(ctx, cmd.ThreadID)
	if err != nil {
		return MergeBackResult{}, err
	}
	if !ok {
		return MergeBackResult{}, ErrThreadNotFound
	}
	parentID := forkParentID(fork.Thread)
	if parentID == "" {
		return MergeBackResult{}, fmt.Errorf("%w: thread %s is not a fork", ErrCommandRejected, cmd.ThreadID)
	}

	unlock := e.lockThreads(cmd.ThreadID, parentID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmd.CommandID); err != nil {
		return MergeBackResult{}, err
	} else if found {
		targetID := domain.ThreadID(existing.AggregateID)
		proj, _, err := e.store.Projections().Get(ctx, targetID)
		return MergeBackResult{Receipt: existing, TargetThreadID: targetID, Projection: proj}, err
	}

	fork, _, err = e.store.Projections().Get(ctx, cmd.ThreadID)
	if err != nil {
		return MergeBackResult{}, err
	}
	if err := queueableThread(fork); err != nil {
		return MergeBackResult{}, err
	}
	target, _, err := e.store.Projections().Get(ctx, parentID)
	if err != nil {
		return MergeBackResult{}, err
	}
	if err := queueableThread(target); err != nil {
		return MergeBackResult{}, err
	}
	if reason := busyReason(&target); reason != "" {
		return MergeBackResult{}, fmt.Errorf("%w: cannot merge into thread %s while %s", ErrActiveRunInProgress, parentID, reason)
	}
	if slices.ContainsFunc(target.Runs, isQueued) {
		return MergeBackResult{}, fmt.Errorf("%w: thread %s has queued messages, run or cancel them before merging back", ErrCommandRejected, parentID)
	}
	pending := pendingMergeBacks(&target)
	if slices.ContainsFunc(pending, func(transfer domain.ContextTransfer) bool { return transfer.SourceThreadID != cmd.ThreadID }) {
		return MergeBackResult{}, fmt.Errorf("%w: thread %s is still waiting to receive another fork, send it a message first", ErrCommandRejected, parentID)
	}
	source, err := mergeSource(&fork, cmd.SourceRunID)
	if err != nil {
		return MergeBackResult{}, err
	}
	adapter, err := e.registry.MustGet(target.Thread.ProviderInstanceID)
	if err != nil {
		return MergeBackResult{}, err
	}
	history := handoff.BuildMergeBack(&fork, source.ID, handoff.EffectiveBudget(e.maxHandoffChars, adapter.Capabilities()))

	now := e.now()
	change := &threadChange{proj: &target, now: now}
	for _, transfer := range pending {
		if err := supersedeTransfer(change, transfer); err != nil {
			return MergeBackResult{}, err
		}
	}
	sourceInstance, targetInstance := source.ProviderInstanceID, target.Thread.ProviderInstanceID
	if _, _, err := appendTransfer(change, domain.ContextTransfer{
		ID:                       domain.NewContextTransferID(),
		Type:                     domain.ContextTransferMergeBack,
		SourceThreadID:           cmd.ThreadID,
		TargetThreadID:           parentID,
		SourcePoint:              domain.ContextSourcePoint{ThreadID: cmd.ThreadID, RunID: &source.ID},
		SourceProviderInstanceID: &sourceInstance,
		TargetProviderInstanceID: &targetInstance,
		Status:                   domain.ContextTransferResolvedPortable,
		Resolution:               &domain.ContextTransferResolution{Strategy: string(handoff.StrategyPortableContext)},
		CreatedBy:                domain.ActorUser,
		CreatedAt:                now,
		UpdatedAt:                now,
	}, *history, &domain.ThreadForkOrigin{Type: "run", ThreadID: cmd.ThreadID, RunID: source.ID}); err != nil {
		return MergeBackResult{}, err
	}

	receipt := domain.CommandReceipt{
		CommandID:     cmd.CommandID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(parentID),
		CommandType:   domain.CmdThreadMergeBack,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmd.CommandID,
		Receipt:     &receipt,
		Events:      change.events,
		Projections: []domain.ThreadProjection{target},
	})
	if err != nil {
		return MergeBackResult{}, err
	}
	return MergeBackResult{Receipt: *res.Receipt, TargetThreadID: parentID, Projection: target}, nil
}

func forkParentID(thread domain.AppThread) domain.ThreadID {
	lineage := thread.Lineage
	if lineage.ParentThreadID == nil || lineage.RelationshipToParent == nil || *lineage.RelationshipToParent != domain.ThreadRelationshipFork {
		return ""
	}
	return *lineage.ParentThreadID
}

func mergeSource(fork *domain.ThreadProjection, runID *domain.RunID) (domain.Run, error) {
	finished := func(run domain.Run) bool {
		return run.Status == domain.RunStatusCompleted || run.Status == domain.RunStatusWaiting
	}
	if runID != nil {
		run := findRun(fork, *runID)
		if run == nil {
			return domain.Run{}, fmt.Errorf("%w: %s", ErrRunNotFound, *runID)
		}
		if !finished(*run) {
			return domain.Run{}, fmt.Errorf("%w: run %s is %s, only a completed run can be merged back", ErrCommandRejected, run.ID, run.Status)
		}
		return *run, nil
	}
	for _, run := range slices.Backward(fork.Runs) {
		if finished(run) {
			return run, nil
		}
	}
	return domain.Run{}, fmt.Errorf("%w: thread %s has no completed run to merge back", ErrCommandRejected, fork.Thread.ID)
}

func pendingMergeBacks(proj *domain.ThreadProjection) []domain.ContextTransfer {
	return slices.DeleteFunc(slices.Clone(proj.ContextTransfers), func(transfer domain.ContextTransfer) bool {
		return transfer.Type != domain.ContextTransferMergeBack ||
			transfer.TargetThreadID != proj.Thread.ID ||
			!awaitsDelivery(transfer)
	})
}

func restoreMergeBacks(change *threadChange, lostRunIDs []domain.RunID) error {
	for _, transfer := range slices.Backward(slices.Clone(change.proj.ContextTransfers)) {
		if transfer.Type != domain.ContextTransferMergeBack || transfer.Status != domain.ContextTransferConsumed ||
			transfer.TargetRunID == nil || !slices.Contains(lostRunIDs, *transfer.TargetRunID) {
			continue
		}
		replaced := slices.ContainsFunc(pendingMergeBacks(change.proj), func(newer domain.ContextTransfer) bool {
			return newer.SourceThreadID == transfer.SourceThreadID
		})
		transfer.Status = domain.ContextTransferResolvedPortable
		if replaced {
			transfer.Status = domain.ContextTransferSuperseded
		}
		transfer.TargetRunID = nil
		transfer.ConsumedAt = nil
		transfer.UpdatedAt = change.now
		if err := change.emit(domain.EventContextTransferUpdated, transfer, nil, nil); err != nil {
			return err
		}
	}
	return nil
}
