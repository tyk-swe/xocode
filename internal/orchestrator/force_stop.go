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

func (e *Runs) markStopUnresponsive(ctx context.Context, eff domain.OutboxEffect, runID domain.RunID) error {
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

func (e *Runs) forceStopRun(ctx context.Context, cmd domain.RunForceStopCommand) (domain.CommandReceipt, error) {
	receipt, err := e.amendLiveThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdRunForceStop, func(change *threadChange) error {
		return e.policy.DecideRunForceStop(change, cmd)
	})
	if err == nil {
		e.pacer.ReleaseRun(cmd.RunID)
	}
	return receipt, err
}

func (p CommandPolicy) DecideRunForceStop(change *threadChange, cmd domain.RunForceStopCommand) error {
	reason := cmp.Or(cmd.Reason, forceStopReason)

	run := findRun(change.proj, cmd.RunID)
	if run == nil {
		return fmt.Errorf("%w: %s", ErrRunNotFound, cmd.RunID)
	}
	if !stopPending(run) {
		return nil
	}
	change.cancelStart = &run.ID
	if err := requestStopOnce(change, *run, reason); err != nil {
		return err
	}
	rid := run.ID
	detachReq := domain.OutboxEffectRequest{
		Type:   domain.EffectProviderSessionDetach,
		RunID:  &rid,
		Reason: reason,
	}
	if pt := resolveEffectProviderThread(change.proj, run); pt != nil {
		ptid := pt.ID
		detachReq.ProviderThreadID = &ptid
	}
	if turnID := findActiveProviderTurnID(change.proj, run); turnID != "" {
		tid := turnID
		detachReq.ProviderTurnID = &tid
	}
	change.addEffect(change.cmdID, detachReq)
	if err := p.concludeRun(change, run.ID, runOutcome{status: domain.RunStatusInterrupted, reason: reason}); err != nil {
		return err
	}
	if err := dropBackgroundWaits(change); err != nil {
		return err
	}
	return requestTaskStops(change, change.cmdID, "", reason)
}

func requestStopOnce(change *threadChange, run domain.Run, reason string) error {
	if stop, found := change.proj.StopRequest(run.ID); found && !stop.GoalOnly {
		return nil
	}
	if err := holdQueue(change); err != nil {
		return err
	}
	return requestInterrupt(change, run, reason, false)
}

func dropBackgroundWaits(change *threadChange) error {
	if len(change.proj.Thread.BackgroundWaits) == 0 {
		return nil
	}
	return change.emit(domain.EventThreadBackgroundWaitsUpdated, ThreadBackgroundWaitsUpdatedPayload{}, nil, nil)
}
