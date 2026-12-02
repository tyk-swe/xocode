package orchestrator

import (
	"cmp"
	"context"
	"fmt"

	"github.com/tyk-swe/xocode/internal/domain"
)

type threadAmendment func(*threadChange) error

func validateReceiptMatch(existing domain.CommandReceipt, cmdType domain.CommandType, aggID string) error {
	if existing.CommandType != cmdType || (aggID != "" && existing.AggregateID != aggID) {
		return fmt.Errorf("%w: command %s was already used for another request", ErrCommandRejected, existing.CommandID)
	}
	return nil
}

func (e *Engine) amendThread(
	ctx context.Context,
	threadID domain.ThreadID,
	cmdID domain.CommandID,
	cmdType domain.CommandType,
	amend threadAmendment,
) (domain.CommandReceipt, error) {
	cmdID = cmp.Or(cmdID, domain.NewCommandID())
	unlock := e.lockThread(threadID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmdID); err != nil {
		return domain.CommandReceipt{}, err
	} else if found {
		if err := validateReceiptMatch(existing, cmdType, string(threadID)); err != nil {
			return domain.CommandReceipt{}, err
		}
		return existing, nil
	}
	proj, ok, err := e.store.Projections().Get(ctx, threadID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if !ok {
		return domain.CommandReceipt{}, ErrThreadNotFound
	}

	change := &threadChange{proj: &proj, now: e.now()}
	if err := amend(change); err != nil {
		return domain.CommandReceipt{}, err
	}
	receipt := newThreadReceipt(cmdID, threadID, cmdType, change.now)
	var projections []domain.ThreadProjection
	if len(change.events) > 0 {
		projections = []domain.ThreadProjection{proj}
	}
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmdID,
		Receipt:     &receipt,
		Events:      change.events,
		Projections: projections,
		Effects:     change.effects,
	})
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	return *res.Receipt, nil
}

func (e *Engine) RecordEffectOutcome(ctx context.Context, outcome EffectOutcome) error {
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
			return e.recordUnconfirmedAnswer(change, *outcome.RequestID, outcome.SessionGone, failure)
		})
		return err

	case domain.EffectProviderTurnInterrupt:
		if outcome.RunID == nil {
			return nil
		}
		_, err := e.amendThread(ctx, outcome.ThreadID, cmdID, domain.CmdRunInterrupt, func(change *threadChange) error {
			if run := findRun(change.proj, *outcome.RunID); run == nil || run.Status == domain.RunStatusWaiting {
				return nil
			}
			return e.concludeRun(change, *outcome.RunID, interruptFailureOutcome(outcome.SessionGone, failure))
		})
		return err

	case domain.EffectCheckpointCapture:
		if outcome.RunID == nil {
			return nil
		}
		proj, ok, err := e.GetThreadProjection(ctx, outcome.ThreadID)
		if err != nil || !ok || proj.Thread.DeletedAt != nil {
			return err
		}
		scope := ensureDefaultScope(&proj, proj.Thread.WorktreePath, e.now())
		_, err = e.Dispatch(ctx, domain.CheckpointCaptureCompleteCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: cmdID,
				ThreadID:  outcome.ThreadID,
				Type:      domain.CmdCheckpointCaptureComplete,
			},
			Checkpoint: uncapturedCheckpoint(&proj, scope, outcome.RunID, domain.CheckpointStatusError, e.now()),
			Scope:      &scope,
		})
		return err

	case domain.EffectProviderThreadRollback:
		proj, ok, err := e.GetThreadProjection(ctx, outcome.ThreadID)
		if err != nil || !ok || proj.Thread.RollbackRequestID == nil {
			return err
		}
		_, err = e.Dispatch(ctx, domain.CheckpointRollbackFailCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: cmdID,
				ThreadID:  outcome.ThreadID,
				Type:      domain.CmdCheckpointRollbackFail,
			},
			RequestID: *proj.Thread.RollbackRequestID,
			Message:   failure.Message,
		})
		return err

	default:
		return nil
	}
}

func (e *Engine) handleProviderTurnFailedCmd(ctx context.Context, cmd domain.ProviderTurnFailedCommand) (domain.CommandReceipt, error) {
	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdProviderTurnFailed, func(change *threadChange) error {
		return e.concludeRun(change, cmd.RunID, runOutcome{
			status:  domain.RunStatusFailed,
			reason:  cmd.Failure.Message,
			failure: &cmd.Failure,
		})
	})
}

func interruptFailureOutcome(sessionGone bool, failure domain.ProviderFailure) runOutcome {
	if sessionGone {
		return runOutcome{status: domain.RunStatusInterrupted, reason: "The provider session was no longer running"}
	}
	failure.Message = "Interrupt failed, so the provider session was stopped. " + failure.Message
	return runOutcome{status: domain.RunStatusInterrupted, reason: failure.Message, failure: &failure}
}

func (e *Engine) recordUnconfirmedAnswer(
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
	return e.concludeRun(change, run.ID, runOutcome{status: domain.RunStatusFailed, reason: failure.Message})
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
