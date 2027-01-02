package orchestrator

import (
	"context"
	"errors"
	"fmt"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

func (e *Runs) RecordEffectOutcome(ctx context.Context, outcome EffectOutcome) error {
	if outcome.Succeeded {
		return nil
	}
	cmdID := domain.CommandID(fmt.Sprintf("cmd_eff_fail_%s", outcome.EffectID))
	failure := domain.ProviderFailure{
		Class:   domain.FailureClassProviderError,
		Message: outcome.Error,
	}
	if outcome.Failure != nil {
		failure = *outcome.Failure
	}

	switch outcome.Type {
	case domain.EffectProviderTurnStart, domain.EffectProviderTurnRestart:
		if outcome.RunID == nil {
			return nil
		}
		_, err := e.handleProviderTurnFailedCmd(ctx, domain.ProviderTurnFailedCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: cmdID,
				ThreadID:  outcome.ThreadID,
				Type:      domain.CmdProviderTurnFailed,
			},
			RunID:     *outcome.RunID,
			AttemptID: outcome.AttemptID,
			Failure:   failure,
		})
		return err

	case domain.EffectProviderTurnSteer:
		if outcome.MessageID == nil {
			return nil
		}
		if outcome.SteerDeclined {
			return e.requeueDeclinedSteer(ctx, outcome)
		}
		_, err := e.amendThread(ctx, outcome.ThreadID, cmdID, domain.CmdMessageDispatch, func(change *threadChange) error {
			return failUndeliveredSteer(change, *outcome.MessageID, failure)
		})
		return err

	case domain.EffectRuntimeRequestRespond:
		if outcome.RequestID == nil {
			return nil
		}
		_, err := e.amendThread(ctx, outcome.ThreadID, cmdID, domain.CmdRuntimeRequestRespond, func(change *threadChange) error {
			return e.policy.recordUnconfirmedAnswer(change, *outcome.RequestID, outcome.SessionGone, failure)
		})
		return err

	case domain.EffectWorkspacePrepare:
		if outcome.RunID == nil {
			return nil
		}
		return e.workspacesService.failPreparedRun(ctx, outcome.ThreadID, cmdID, *outcome.RunID, outcome.Error)

	case domain.EffectProviderTurnInterrupt:
		if outcome.RunID == nil {
			return nil
		}
		_, err := e.amendThread(ctx, outcome.ThreadID, cmdID, domain.CmdRunInterrupt, func(change *threadChange) error {
			if run := findRun(change.proj, *outcome.RunID); run == nil || run.Status == domain.RunStatusWaiting {
				return nil
			}
			return e.policy.concludeRun(change, *outcome.RunID, interruptFailureOutcome(outcome.SessionGone, failure))
		})
		return err

	case domain.EffectCheckpointCapture:
		if outcome.RunID == nil {
			return nil
		}
		proj, ok, err := e.threadsService.GetThreadProjection(ctx, outcome.ThreadID)
		if err != nil || !ok || proj.Thread.DeletedAt != nil {
			return err
		}
		scope := ensureDefaultScope(&proj, proj.Thread.WorktreePath, e.now())
		_, err = e.dispatch(ctx, domain.CheckpointCaptureCompleteCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: cmdID,
				ThreadID:  outcome.ThreadID,
				Type:      domain.CmdCheckpointCaptureComplete,
			},
			Checkpoint: uncapturedCheckpoint(&proj, scope, outcome.RunID, domain.CheckpointStatusError, e.now()),
			Scope:      &scope,
		})
		return err

	case domain.EffectProviderThreadRollback, domain.EffectCheckpointRollbackFinish, domain.EffectCheckpointRedo:
		_, err := e.amendThread(ctx, outcome.ThreadID, cmdID, domain.CmdCheckpointRollbackFail, func(change *threadChange) error {
			return e.checkpointsService.abandonRollback(change, failure.Message)
		})
		return err

	case domain.EffectLifecycleHookRun:
		if outcome.RunID == nil || outcome.HookEvent != domain.HookEventStop {
			return nil
		}
		_, err := e.amendThread(ctx, outcome.ThreadID, cmdID, domain.CmdLifecycleHookRecord, func(change *threadChange) error {
			if change.proj.Thread.DeletedAt != nil {
				return nil
			}
			run := findRun(change.proj, *outcome.RunID)
			if run == nil || run.Status != domain.RunStatusWaiting {
				return nil
			}
			if err := change.emitItem(domain.TurnItem{
				ID:          domain.TurnItemID(fmt.Sprintf("hook_stop_err_%s", outcome.EffectID)),
				Type:        domain.TurnItemSystemNotice,
				ThreadID:    outcome.ThreadID,
				RunID:       outcome.RunID,
				Status:      domain.TurnItemStatusCompleted,
				Text:        fmt.Sprintf("Stop hook failed to run: %s", failure.Message),
				NoticeLevel: "error",
				CreatedBy:   domain.ActorSystem,
				CompletedAt: &change.now,
				UpdatedAt:   change.now,
			}); err != nil {
				return err
			}
			if outcome.HookContinueCheckpoint {
				rid := *outcome.RunID
				change.addEffect(domain.CommandID(fmt.Sprintf("cmd_cp_after_%s", rid)), domain.OutboxEffectRequest{
					Type:  domain.EffectCheckpointCapture,
					RunID: &rid,
				})
				return nil
			}
			return e.policy.concludeRun(change, *outcome.RunID, runOutcome{
				status: domain.RunStatusCompleted,
				reason: outcome.Reason,
			})
		})
		return err

	default:
		return nil
	}
}

func (e *Runs) handleProviderTurnFailedCmd(ctx context.Context, cmd domain.ProviderTurnFailedCommand) (domain.CommandReceipt, error) {
	var instanceID domain.ProviderInstanceID
	receipt, err := e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdProviderTurnFailed, func(change *threadChange) error {
		if run := findRun(change.proj, cmd.RunID); run != nil {
			instanceID = run.ModelSelection.InstanceID
			if instanceID == "" {
				instanceID = run.ProviderInstanceID
			}
		}
		if instanceID == "" {
			instanceID = change.proj.Thread.ProviderInstanceID
		}
		return e.policy.DecideProviderTurnFailed(change, cmd)
	})
	if err == nil && e.pacer != nil {
		now := e.now()
		if sig, ok := classifyProviderFailure(&cmd.Failure, now); ok {
			e.pacer.RecordPressure(instanceID, sig, now)
		}
		e.pacer.RecordRunCompleted(instanceID, cmd.RunID, false, now)
	}
	return receipt, err
}

func (p CommandPolicy) DecideProviderTurnFailed(change *threadChange, cmd domain.ProviderTurnFailedCommand) error {
	return p.concludeRun(change, cmd.RunID, runOutcome{
		status:  domain.RunStatusFailed,
		reason:  cmd.Failure.Message,
		failure: &cmd.Failure,
	})
}

func interruptFailureOutcome(sessionGone bool, failure domain.ProviderFailure) runOutcome {
	if sessionGone {
		return runOutcome{status: domain.RunStatusInterrupted, reason: "The provider session was no longer running"}
	}
	failure.Message = "Interrupt failed, so the provider session was stopped. " + failure.Message
	return runOutcome{status: domain.RunStatusInterrupted, reason: failure.Message, failure: &failure}
}

func (p CommandPolicy) recordUnconfirmedAnswer(
	change *threadChange,
	requestID domain.RuntimeRequestID,
	sessionGone bool,
	failure domain.ProviderFailure,
) error {
	req := findByID(change.proj.RuntimeRequests, requestID, func(r domain.RuntimeRequest) domain.RuntimeRequestID { return r.ID })
	if req == nil || req.RunID == nil {
		return nil
	}
	run := findRun(change.proj, *req.RunID)
	if run == nil {
		return nil
	}
	failure.Message = "Answer delivery not confirmed. " + failure.Message
	updatedReq := *req
	updatedReq.Reason = failure.Message
	if err := change.emit(domain.EventRuntimeRequestUpdated, updatedReq, updatedReq.RunID, &updatedReq.NodeID); err != nil {
		return err
	}
	for _, item := range change.proj.TurnItems {
		if item.RequestID == nil || *item.RequestID != requestID {
			continue
		}
		item.Status = domain.TurnItemStatusFailed
		item.Reason = failure.Message
		item.UpdatedAt = change.now
		if err := change.emitItem(item); err != nil {
			return err
		}
		break
	}
	if err := change.emitItem(errorItem(change, *run, failure)); err != nil {
		return err
	}
	if !sessionGone || run.Status == domain.RunStatusWaiting {
		return nil
	}
	return p.concludeRun(change, run.ID, runOutcome{status: domain.RunStatusFailed, reason: failure.Message})
}

func failUndeliveredSteer(change *threadChange, messageID domain.MessageID, failure domain.ProviderFailure) error {
	for _, item := range change.proj.TurnItems {
		if item.Type != domain.TurnItemUserMessage || item.MessageID == nil || *item.MessageID != messageID || item.RunID == nil {
			continue
		}
		item.Status = domain.TurnItemStatusFailed
		item.CompletedAt = &change.now
		item.UpdatedAt = change.now
		if err := change.emitItem(item); err != nil {
			return err
		}
		if run := findRun(change.proj, *item.RunID); run != nil {
			failure.Message = "Message was not delivered. " + failure.Message
			return change.emitItem(errorItem(change, *run, failure))
		}
		return nil
	}
	return nil
}

func (e *Runs) reportTerminalEffectFailure(ctx context.Context, eff domain.OutboxEffect, execErr error) error {
	if ctx.Err() != nil {
		return nil
	}
	failure := classifyFailure(execErr)
	sessionGone := errors.Is(execErr, provider.ErrSessionStopped)
	steerDeclined := eff.Request.Type == domain.EffectProviderTurnSteer &&
		(errors.Is(execErr, provider.ErrSteerDeclined) || sessionGone)
	err := e.RecordEffectOutcome(ctx, EffectOutcome{
		EffectID:               eff.ID,
		ThreadID:               eff.ThreadID,
		Type:                   eff.Request.Type,
		Succeeded:              false,
		RunID:                  eff.Request.RunID,
		MessageID:              eff.Request.MessageID,
		RequestID:              eff.Request.RequestID,
		ModelSelection:         eff.Request.ModelSelection,
		HookEvent:              eff.Request.HookEvent,
		HookContinueCheckpoint: eff.Request.HookContinueCheckpoint,
		Reason:                 eff.Request.Reason,
		SteerDeclined:          steerDeclined,
		SessionGone:            sessionGone,
		Error:                  execErr.Error(),
		Failure:                &failure,
	})
	if eff.Request.Type == domain.EffectProviderTurnInterrupt {
		if handle, live := e.sessions.GetByThread(eff.ThreadID); live {
			_ = e.sessions.DetachSession(ctx, handle.SessionID())
		}
	}
	return err
}
