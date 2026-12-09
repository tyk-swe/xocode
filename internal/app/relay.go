package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/store"
)

var (
	ErrRelayRejected  = errors.New("the running xocode process rejected the command")
	ErrRelayUnclaimed = errors.New("the process using this home did not pick up the command, try again")
	ErrRelayOwnerGone = errors.New("the process using this home exited before the command finished")
)

const (
	relayPollInterval        = 100 * time.Millisecond
	relayProbeInterval       = time.Second
	defaultRelayClaimTimeout = 30 * time.Second
)

type relayServer struct {
	stop context.CancelFunc
	work sync.WaitGroup
}

func startRelayServer(
	ctx context.Context,
	st *store.Store,
	apply func(context.Context, domain.Command) error,
) (*relayServer, error) {
	epoch := uuid.NewString()
	if err := st.Relay().SetOwner(ctx, epoch); err != nil {
		return nil, err
	}
	serveCtx, stop := context.WithCancel(context.Background())
	server := &relayServer{stop: stop}
	server.work.Go(func() {
		ticker := time.NewTicker(relayPollInterval)
		defer ticker.Stop()
		for {
			if request, found, err := st.Relay().Claim(serveCtx, epoch); err == nil && found {
				server.work.Go(func() { answerRelayed(serveCtx, st, request, apply) })
				continue
			}
			select {
			case <-serveCtx.Done():
				return
			case <-ticker.C:
			}
		}
	})
	return server, nil
}

func (s *relayServer) close(ctx context.Context, st *store.Store) error {
	s.stop()
	s.work.Wait()
	return st.WithTx(ctx, func(tx *store.Tx) error {
		return tx.Relay().Reset(ctx, ErrRelayOwnerGone.Error())
	})
}

func answerRelayed(
	ctx context.Context,
	st *store.Store,
	request store.RelayRequest,
	apply func(context.Context, domain.Command) error,
) {
	command, err := decodeRelayed(request)
	if err == nil {
		err = apply(ctx, command)
	}
	if err != nil && ctx.Err() != nil {
		return
	}
	status, detail := store.RelayApplied, ""
	if err != nil {
		status, detail = store.RelayRejected, err.Error()
	}
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, _ = st.Relay().Transition(settleCtx, request.ID, status, detail, store.RelayClaimed)
}

var relayedDecoders = map[domain.CommandType]func([]byte) (domain.Command, error){
	domain.CmdMessageDispatch:          decodeCommand[domain.MessageDispatchCommand],
	domain.CmdRunInterrupt:             decodeCommand[domain.RunInterruptCommand],
	domain.CmdRunForceStop:             decodeCommand[domain.RunForceStopCommand],
	domain.CmdRuntimeRequestRespond:    decodeCommand[domain.RuntimeRequestRespondCommand],
	domain.CmdThreadModelSelectionSet:  decodeCommand[domain.ThreadModelSelectionSetCommand],
	domain.CmdThreadWorkspaceMove:      decodeCommand[domain.ThreadWorkspaceMoveCommand],
	domain.CmdThreadAutoSettleSet:      decodeCommand[domain.ThreadAutoSettleSetCommand],
	domain.CmdThreadRuntimeModeSet:     decodeCommand[domain.ThreadRuntimeModeSetCommand],
	domain.CmdThreadInteractionModeSet: decodeCommand[domain.ThreadInteractionModeSetCommand],
	domain.CmdProviderSwitch:           decodeCommand[domain.ProviderSwitchCommand],
	domain.CmdThreadStop:               decodeCommand[domain.ThreadStopCommand],
	domain.CmdWorkflowCancel:           decodeCommand[domain.WorkflowCancelCommand],
	domain.CmdQueueResume:              decodeCommand[domain.QueueResumeCommand],
	domain.CmdPreparedRunRetry:         decodeCommand[domain.PreparedRunRetryCommand],
	domain.CmdQueuedRunStart:           decodeCommand[domain.QueuedRunStartCommand],
	domain.CmdQueuedRunReorder:         decodeCommand[domain.QueuedRunReorderCommand],
	domain.CmdQueuedRunCancel:          decodeCommand[domain.QueuedRunCancelCommand],
	domain.CmdQueuedRunEdit:            decodeCommand[domain.QueuedRunEditCommand],
	domain.CmdQueuedRunPromoteToSteer:  decodeCommand[domain.QueuedRunPromoteToSteerCommand],
}

func decodeRelayed(request store.RelayRequest) (domain.Command, error) {
	decode, ok := relayedDecoders[request.CommandType]
	if !ok {
		return nil, fmt.Errorf("%q commands cannot be relayed", request.CommandType)
	}
	command, err := decode(request.Payload)
	if err != nil {
		return nil, fmt.Errorf("decode relayed %s: %w", request.CommandType, err)
	}
	if command.GetCommandID() != request.ID || command.GetType() != request.CommandType {
		return nil, fmt.Errorf("relayed command does not match request %s", request.ID)
	}
	return command, nil
}

func decodeCommand[T domain.Command](payload []byte) (domain.Command, error) {
	var command T
	err := json.Unmarshal(payload, &command)
	return command, err
}

func (a *App) applyRelayed(ctx context.Context, command domain.Command) error {
	if cancel, ok := command.(domain.WorkflowCancelCommand); ok {
		_, err := a.workflows.Cancel(ctx, cancel.RunID, cancel.Reason)
		return err
	}
	unsealed, err := a.unsealAnswers(command)
	if err != nil {
		return err
	}
	_, err = a.engine.Dispatch(ctx, unsealed)
	if err == nil {
		return nil
	}
	return errors.Join(err, a.discardUnappliedAttachments(ctx, command))
}

func (a *App) sealAnswers(command domain.Command) (domain.Command, func(), error) {
	respond, ok := command.(domain.RuntimeRequestRespondCommand)
	if !ok || len(respond.Answers) == 0 {
		return command, func() {}, nil
	}
	encoded, err := json.Marshal(respond.Answers)
	if err != nil {
		return nil, nil, fmt.Errorf("encode answers: %w", err)
	}
	ref, err := a.secrets.PutTemp(string(encoded))
	if err != nil {
		return nil, nil, err
	}
	sealed := domain.RuntimeRequestRespondCommand{
		BaseCommand: respond.BaseCommand,
		RequestID:   respond.RequestID,
		Decision:    respond.Decision,
		Feedback:    respond.Feedback,
		AnswersRef:  ref,
	}
	return sealed, func() { _ = a.secrets.DeleteTemp(ref) }, nil
}

func (a *App) discardUnlessClaimed(id domain.CommandID, discard func()) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	request, found, err := a.store.Relay().Get(ctx, id)
	if err == nil && found && request.Status == store.RelayClaimed {
		return
	}
	discard()
}

func (a *App) unsealAnswers(command domain.Command) (domain.Command, error) {
	respond, ok := command.(domain.RuntimeRequestRespondCommand)
	if !ok || respond.AnswersRef == "" {
		return command, nil
	}
	encoded, found, err := a.secrets.TakeTemp(respond.AnswersRef)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("the relayed answers are no longer available")
	}
	var answers domain.UserInputAnswers
	if err := json.Unmarshal([]byte(encoded), &answers); err != nil {
		return nil, fmt.Errorf("decode relayed answers: %w", err)
	}
	return domain.RuntimeRequestRespondCommand{
		BaseCommand: respond.BaseCommand,
		RequestID:   respond.RequestID,
		Decision:    respond.Decision,
		Feedback:    respond.Feedback,
		Answers:     answers,
	}, nil
}

func (a *App) IsReader() bool { return a.home.role != homeOwned }

func (a *App) Submit(ctx context.Context, command domain.Command) (domain.CommandReceipt, error) {
	if !a.IsReader() {
		return a.engine.Dispatch(ctx, command)
	}
	sealed, discard, err := a.sealAnswers(command)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	defer a.discardUnlessClaimed(command.GetCommandID(), discard)
	applied := func(ctx context.Context) (bool, error) {
		_, found, err := a.store.Receipts().GetByCommandID(ctx, command.GetCommandID())
		return found, err
	}
	if err := a.relay(ctx, sealed, applied); err != nil {
		return domain.CommandReceipt{}, err
	}
	receipt, _, err := a.store.Receipts().GetByCommandID(ctx, command.GetCommandID())
	return receipt, err
}

func (a *App) SendMessage(
	ctx context.Context,
	command domain.MessageDispatchCommand,
) (orchestrator.SendMessageResult, error) {
	if !a.IsReader() {
		return a.engine.SendMessage(ctx, command)
	}
	command.CommandID = cmp.Or(command.CommandID, domain.NewCommandID())
	command.MessageID = cmp.Or(command.MessageID, domain.NewMessageID())
	command.Type = domain.CmdMessageDispatch
	receipt, err := a.Submit(ctx, command)
	if err != nil {
		return orchestrator.SendMessageResult{}, err
	}
	proj, err := a.loadThreadProjection(ctx, command.ThreadID)
	if err != nil {
		return orchestrator.SendMessageResult{}, err
	}
	result := orchestrator.SendMessageResult{Receipt: receipt, MessageID: command.MessageID}
	run, found := runOfMessage(proj, command.MessageID)
	if !found {
		return result, nil
	}
	result.RunID = &run.ID
	switch {
	case run.UserMessageID != command.MessageID:
		effects, err := a.Store().Outbox().ListByCommandID(ctx, command.CommandID)
		if err != nil {
			return orchestrator.SendMessageResult{}, err
		}
		result.DispatchMode.Type = domain.DispatchSteerActive
		if hasMessageEffect(effects, domain.EffectProviderTurnRestart, command.MessageID) {
			result.DispatchMode.Type = domain.DispatchRestartActive
		}
	case run.Status == domain.RunStatusQueued:
		result.DispatchMode.Type = domain.DispatchQueueAfterActive
	default:
		result.DispatchMode.Type = domain.DispatchStartImmediately
	}
	return result, nil
}

func (a *App) CancelWorkflow(
	ctx context.Context,
	runID domain.WorkflowRunID,
	reason string,
) (domain.WorkflowRun, error) {
	if !a.IsReader() {
		return a.workflows.Cancel(ctx, runID, reason)
	}
	command := domain.WorkflowCancelCommand{
		BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), Type: domain.CmdWorkflowCancel},
		RunID:       runID,
		Reason:      reason,
	}
	applied := func(ctx context.Context) (bool, error) {
		detail, found, err := a.workflows.GetRun(ctx, runID)
		return found && detail.Run.Status == domain.WorkflowRunCancelled, err
	}
	if err := a.relay(ctx, command, applied); err != nil {
		return domain.WorkflowRun{}, err
	}
	detail, _, err := a.workflows.GetRun(ctx, runID)
	return detail.Run, err
}

func (a *App) relay(
	ctx context.Context,
	command domain.Command,
	applied func(context.Context) (bool, error),
) error {
	payload, err := json.Marshal(command)
	if err != nil {
		return fmt.Errorf("encode %s: %w", command.GetType(), err)
	}
	requests, id := a.store.Relay(), command.GetCommandID()
	ticker := time.NewTicker(relayPollInterval)
	defer ticker.Stop()
	deadline := time.Now().Add(a.relayClaimTimeout)
	nextProbe := time.Now().Add(relayProbeInterval)
	submitted := false
	for {
		if !submitted {
			if submitted, err = requests.Submit(ctx, id, command.GetType(), payload); err != nil {
				return err
			}
		}
		if submitted {
			request, _, err := requests.Get(ctx, id)
			if err != nil {
				return err
			}
			switch request.Status {
			case store.RelayApplied:
				return nil
			case store.RelayRejected:
				return fmt.Errorf("%w: %s", ErrRelayRejected, request.Error)
			case store.RelayExpired:
				return a.abandonRelayed(ctx, id, applied)
			}
		}
		if time.Now().After(nextProbe) {
			if ownerGone(a.store.Path()) {
				return a.abandonRelayed(ctx, id, applied)
			}
			nextProbe = time.Now().Add(relayProbeInterval)
		}
		if time.Now().After(deadline) {
			if !submitted {
				return ErrRelayUnclaimed
			}
			expired, err := requests.Transition(ctx, id, store.RelayExpired, ErrRelayUnclaimed.Error(), store.RelayPending)
			if err != nil {
				return err
			}
			if expired {
				return ErrRelayUnclaimed
			}
		}
		select {
		case <-ctx.Done():
			withdrawCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_, err := requests.Transition(withdrawCtx, id, store.RelayExpired, "withdrawn", store.RelayPending)
			return errors.Join(ctx.Err(), err)
		case <-ticker.C:
		}
	}
}

func (a *App) abandonRelayed(
	ctx context.Context,
	id domain.CommandID,
	applied func(context.Context) (bool, error),
) error {
	done, err := applied(ctx)
	if err != nil || done {
		return err
	}
	if _, err := a.store.Relay().Transition(
		ctx, id, store.RelayExpired, ErrRelayOwnerGone.Error(), store.RelayPending, store.RelayClaimed,
	); err != nil {
		return err
	}
	return ErrRelayOwnerGone
}

func (a *App) WaitForSentMessage(
	ctx context.Context,
	threadID domain.ThreadID,
	messageID domain.MessageID,
) (domain.Run, domain.ThreadProjection, error) {
	if a.IsReader() {
		return a.waitForRelayedMessage(ctx, threadID, messageID)
	}
	drainErr := a.Drain(ctx)
	proj, err := a.loadThreadProjection(context.WithoutCancel(ctx), threadID)
	if err != nil {
		return domain.Run{}, domain.ThreadProjection{}, errors.Join(drainErr, err)
	}
	run, found := runOfMessage(proj, messageID)
	if !found && drainErr == nil {
		drainErr = fmt.Errorf("message %s was not attached to a run", messageID)
	}
	return run, proj, drainErr
}

func (a *App) waitForRelayedMessage(
	ctx context.Context,
	threadID domain.ThreadID,
	messageID domain.MessageID,
) (domain.Run, domain.ThreadProjection, error) {
	ticker := time.NewTicker(relayPollInterval)
	defer ticker.Stop()
	nextProbe := time.Now().Add(relayProbeInterval)
	ownerExited := false
	for {
		effects, err := a.store.Outbox().ListByThread(ctx, threadID, true)
		if err != nil {
			return domain.Run{}, domain.ThreadProjection{}, err
		}
		proj, err := a.loadThreadProjection(ctx, threadID)
		if err != nil {
			return domain.Run{}, domain.ThreadProjection{}, err
		}
		steering := hasMessageEffect(effects, domain.EffectProviderTurnSteer, messageID)
		if run, found := runOfMessage(proj, messageID); found && !steering &&
			(domain.IsRunTerminal(run.Status) && !proj.AwaitsDelegatedWork() ||
				run.Status == domain.RunStatusQueued && run.QueueHeld) {
			return run, proj, nil
		}
		if proj.Thread.DeletedAt != nil {
			return domain.Run{}, proj, fmt.Errorf("%w: %s", orchestrator.ErrThreadDeleted, threadID)
		}
		if ownerExited {
			return domain.Run{}, proj, ErrRelayOwnerGone
		}
		if time.Now().After(nextProbe) {
			ownerExited = ownerGone(a.store.Path())
			nextProbe = time.Now().Add(relayProbeInterval)
		}
		select {
		case <-ctx.Done():
			return domain.Run{}, proj, fmt.Errorf(
				"stopped waiting while the process using this home keeps working: %w", ctx.Err(),
			)
		case <-ticker.C:
		}
	}
}

func hasMessageEffect(effects []domain.OutboxEffect, typ domain.OutboxEffectType, messageID domain.MessageID) bool {
	return slices.ContainsFunc(effects, func(effect domain.OutboxEffect) bool {
		return effect.Request.Type == typ && effect.Request.MessageID != nil && *effect.Request.MessageID == messageID
	})
}

func runOfMessage(proj domain.ThreadProjection, messageID domain.MessageID) (domain.Run, bool) {
	for _, message := range proj.Messages {
		if message.ID != messageID || message.RunID == nil {
			continue
		}
		for _, run := range proj.Runs {
			if run.ID == *message.RunID {
				return run, true
			}
		}
	}
	return domain.Run{}, false
}

func ownerGone(dbPath string) bool {
	release, unowned, err := borrowDatabase(dbPath)
	return err == nil && unowned && release() == nil
}
