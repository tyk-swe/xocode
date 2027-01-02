package orchestrator

import (
	"context"
	"slices"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/handoff"
	"github.com/tyk-swe/xocode/internal/provider"
)

type forkTarget struct {
	thread  domain.AppThread
	adapter provider.ProviderAdapter
	model   domain.ModelSelection
	policy  provider.RuntimePolicy
}

type forkOutcome struct {
	providerThread *domain.ProviderThread
	handle         provider.SessionHandle
	newSession     bool
	fallback       *domain.ContextHandoff
}

func (e *Transfers) forkPendingContext(
	ctx context.Context,
	pending domain.ContextTransfer,
	target forkTarget,
) (forkOutcome, error) {
	source, found, err := e.threadsService.GetThreadProjection(ctx, pending.SourceThreadID)
	if err != nil || !found || source.Thread.DeletedAt != nil {
		return forkOutcome{}, err
	}
	return e.forkNativeThread(ctx, source, pending.SourcePoint.RunID, target)
}

func (e *Transfers) forkNativeThread(
	ctx context.Context,
	source domain.ThreadProjection,
	forkRunID *domain.RunID,
	target forkTarget,
) (forkOutcome, error) {
	capabilities := target.adapter.Capabilities()
	portable := forkOutcome{
		fallback: handoff.BuildHandoffAt(&source, forkRunID, e.effectiveHandoffBudget(capabilities), e.now()),
	}

	sourceThread := activeProviderThread(&source, target.adapter.InstanceID())
	if sourceThread == nil {
		return portable, nil
	}
	var fromTurn *domain.ProviderTurnID
	if forkRunID != nil && capabilities.Threads.CanForkFromTurn {
		fromTurn = nativeTurnOfRun(&source, *forkRunID, sourceThread.ID)
	}
	if fromTurn == nil && sourceMovedPast(&source, forkRunID, sourceThread.ID) {
		return portable, nil
	}

	handle, newSession, err := e.forkSession(ctx, source.Thread.ID, target)
	if err != nil {
		return forkOutcome{}, err
	}
	forked, err := handle.ForkThread(ctx, provider.ForkThreadInput{
		SourceProviderThread: *sourceThread,
		SourceProviderTurns:  providerTurnsForThread(&source, sourceThread.ID),
		ProviderTurnID:       fromTurn,
		TargetThreadID:       target.thread.ID,
		Tools:                e.sessions.ToolsFor(handle, target.thread),
		ModelSelection:       &target.model,
		RuntimePolicy:        &target.policy,
	})
	if err != nil {
		portable.handle, portable.newSession = handle, newSession
		return portable, nil
	}
	return forkOutcome{providerThread: &forked, handle: handle, newSession: newSession}, nil
}

func (e *Transfers) forkSession(
	ctx context.Context,
	sourceThreadID domain.ThreadID,
	target forkTarget,
) (provider.SessionHandle, bool, error) {
	if target.adapter.Capabilities().Sessions.SupportsMultipleProviderThreadsPerSession {
		if shared, ok := e.sessions.ShareSession(sourceThreadID, target.thread.ID, target.adapter, target.policy, target.model.Model); ok {
			return shared, false, nil
		}
	}
	thread := target.thread
	return e.sessions.EnsureSession(ctx, target.thread.ID, target.adapter, provider.OpenSessionInput{
		AppThread:      &thread,
		ThreadID:       target.thread.ID,
		ModelSelection: target.model,
		RuntimePolicy:  target.policy,
	})
}

func sourceMovedPast(source *domain.ThreadProjection, forkRunID *domain.RunID, providerThreadID domain.ProviderThreadID) bool {
	forkOrdinal := 0
	if forkRunID != nil {
		if run := findRun(source, *forkRunID); run != nil {
			forkOrdinal = run.Ordinal
		}
	}
	turns := providerTurnsForThread(source, providerThreadID)
	return slices.ContainsFunc(source.Runs, func(run domain.Run) bool {
		return run.Ordinal > forkOrdinal && slices.ContainsFunc(turns, func(turn domain.ProviderTurn) bool {
			return turn.RunAttemptID != nil && run.ActiveAttemptID != nil && *turn.RunAttemptID == *run.ActiveAttemptID
		})
	})
}
