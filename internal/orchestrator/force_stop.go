package orchestrator

import (
	"cmp"
	"context"
	"fmt"

	"github.com/tyk-swe/xocode/internal/domain"
)

const forceStopReason = "Force stopped"

func stopPending(run *domain.Run) bool {
	return run != nil && domain.IsRunActive(run.Status) && run.Status != domain.RunStatusWaiting
}

func (e *Engine) markStopUnresponsive(ctx context.Context, eff domain.OutboxEffect, runID domain.RunID) error {
	cmdID := domain.CommandID(fmt.Sprintf("cmd_unresponsive_%s", eff.ID))
	_, err := e.amendThread(ctx, eff.ThreadID, cmdID, domain.CmdRunInterrupt, func(change *threadChange) error {
		request, found := change.proj.StopRequest(runID)
		if !found || request.UnresponsiveAt != nil || !stopPending(findRun(change.proj, runID)) {
			return nil
		}
		request.UnresponsiveAt = &change.now
		request.UpdatedAt = change.now
		return change.emitItem(request)
	})
	return err
}

func (e *Engine) forceStopRun(ctx context.Context, cmd domain.RunForceStopCommand) (domain.CommandReceipt, error) {
	cmd.CommandID = cmp.Or(cmd.CommandID, domain.NewCommandID())
	reason := cmp.Or(cmd.Reason, forceStopReason)
	var stopped domain.RunID
	receipt, err := e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdRunForceStop, func(change *threadChange) error {
		if change.proj.Thread.DeletedAt != nil {
			return ErrThreadDeleted
		}
		run := findRun(change.proj, cmd.RunID)
		if run == nil {
			return fmt.Errorf("%w: %s", ErrRunNotFound, cmd.RunID)
		}
		if !stopPending(run) {
			return nil
		}
		stopped = run.ID
		if err := requestStopOnce(change, *run, reason); err != nil {
			return err
		}
		change.addEffect(cmd.CommandID, domain.OutboxEffectRequest{Type: domain.EffectProviderSessionDetach, Reason: reason})
		if err := e.concludeRun(change, run.ID, runOutcome{status: domain.RunStatusInterrupted, reason: reason}); err != nil {
			return err
		}
		if err := dropBackgroundWaits(change); err != nil {
			return err
		}
		return requestTaskStops(change, cmd.CommandID, "", reason)
	})
	if err == nil && stopped != "" {
		e.worker.CancelInFlightStart(cmd.ThreadID, stopped)
	}
	return receipt, err
}

func requestStopOnce(change *threadChange, run domain.Run, reason string) error {
	if interruptRequested(change.proj, run.ID) {
		return nil
	}
	return requestInterrupt(change, run, reason)
}

func dropBackgroundWaits(change *threadChange) error {
	if len(change.proj.Thread.BackgroundWaits) == 0 {
		return nil
	}
	return change.emit(domain.EventThreadBackgroundWaitsUpdated, ThreadBackgroundWaitsUpdatedPayload{}, nil, nil)
}
