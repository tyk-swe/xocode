package orchestrator

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

func isQueued(run domain.Run) bool { return run.Status == domain.RunStatusQueued }

func isHeld(run domain.Run) bool { return isQueued(run) && run.QueueHeld }

func queueIsHeld(proj *domain.ThreadProjection) bool {
	if slices.ContainsFunc(proj.Runs, isHeld) {
		return true
	}
	if active := (CommandPolicy{}).ActiveRun(proj); active != nil &&
		(!active.IsContinuation() || interruptRequested(proj, active.ID)) {
		return interruptRequested(proj, active.ID)
	}
	for _, run := range slices.Backward(proj.Runs) {
		if run.IsContinuation() && run.Status != domain.RunStatusInterrupted {
			continue
		}
		switch run.Status {
		case domain.RunStatusQueued, domain.RunStatusCancelled, domain.RunStatusRolledBack:
			continue
		}
		return run.Status == domain.RunStatusInterrupted || run.Status == domain.RunStatusFailed
	}
	return false
}

func interruptRequested(proj *domain.ThreadProjection, runID domain.RunID) bool {
	return slices.ContainsFunc(proj.TurnItems, func(item domain.TurnItem) bool {
		return item.Type == domain.TurnItemRunInterruptRequest && item.RunID != nil && *item.RunID == runID
	})
}

func holdQueue(change *threadChange) error {
	return setQueueHeld(change, true)
}

func releaseQueue(change *threadChange) error {
	return setQueueHeld(change, false)
}

func setQueueHeld(change *threadChange, held bool) error {
	for _, run := range slices.Clone(change.proj.Runs) {
		if !isQueued(run) || run.QueueHeld == held || run.IsContinuation() {
			continue
		}
		run.QueueHeld = held
		if err := change.emit(domain.EventRunUpdated, run, &run.ID, nil); err != nil {
			return err
		}
	}
	return nil
}

func requestInterrupt(change *threadChange, run domain.Run, reason string) error {
	if err := holdQueue(change); err != nil {
		return err
	}
	if run.Status == domain.RunStatusWaiting || interruptRequested(change.proj, run.ID) {
		return nil
	}
	return change.emitItem(domain.TurnItem{
		ID:        domain.NewTurnItemID(),
		Type:      domain.TurnItemRunInterruptRequest,
		ThreadID:  change.proj.Thread.ID,
		RunID:     &run.ID,
		Status:    domain.TurnItemStatusPending,
		Reason:    reason,
		UpdatedAt: change.now,
	})
}

func busyReason(proj *domain.ThreadProjection) string {
	if active := (CommandPolicy{}).ActiveRun(proj); active != nil {
		return fmt.Sprintf("run %s is %s", active.ID, active.Status)
	}
	if proj.Thread.RollbackRequestID != nil {
		return "a rollback is in progress"
	}
	if slices.ContainsFunc(proj.Subagents, func(sub domain.Subagent) bool {
		return sub.Status == domain.SubagentStatusPending ||
			sub.Status == domain.SubagentStatusRunning ||
			sub.Status == domain.SubagentStatusWaiting
	}) {
		return "a delegated task is still running"
	}
	return ""
}

func (e *Engine) buildPromoteQueuedRunEvents(
	proj *domain.ThreadProjection,
	cmdID domain.CommandID,
	now time.Time,
) ([]domain.DomainEvent, []domain.PendingOutboxEffect, error) {
	if e.policy.ActiveRun(proj) != nil || e.policy.HasPendingCheckpoint(proj) {
		return nil, nil, nil
	}
	next := e.policy.NextQueuedRun(proj)
	if next == nil {
		return nil, nil, nil
	}
	decision, err := e.policy.decidePromoteQueuedRunToStart(CloneProjection(*proj), *next, cmdID, now)
	if err != nil {
		return nil, nil, err
	}
	*proj = decision.Projection
	return decision.Events, decision.Effects, nil
}

func (e *Engine) promoteQueue(change *threadChange) error {
	events, effects, err := e.buildPromoteQueuedRunEvents(change.proj, domain.NewCommandID(), change.now)
	if err != nil {
		return err
	}
	change.events = append(change.events, events...)
	change.effects = append(change.effects, effects...)
	return nil
}

type queuedMessage struct {
	message       domain.ConversationMessage
	model         domain.ModelSelection
	explicitQueue bool
	freshContext  bool
	hold          bool
}

func (e *Engine) enqueueMessage(change *threadChange, queued queuedMessage) (domain.RunID, error) {
	releases := queued.message.CreatedBy == domain.ActorUser
	held := !releases && queueIsHeld(change.proj)
	if releases {
		if err := releaseQueue(change); err != nil {
			return "", err
		}
	}
	runID, err := appendQueuedRun(change, queued, held)
	if err != nil {
		return "", err
	}
	return runID, e.promoteQueue(change)
}

func (e *Engine) buildFollowUp(change *threadChange, cmdID domain.CommandID, queued queuedMessage) error {
	proj := change.proj
	held := queued.hold || queueIsHeld(proj)
	idle := e.policy.ActiveRun(proj) == nil && !e.policy.HasPendingCheckpoint(proj)
	if idle && !held && !slices.ContainsFunc(proj.Runs, isQueued) {
		msg := queued.message
		events, effects, _, err := e.buildStartRunEvents(
			proj, cmdID, msg.ID, msg.Text, msg.Attachments, queued.model,
			msg.CreatedBy, msg.CreationSource, msg.SenderThreadID, queued.freshContext, change.now,
		)
		if err != nil {
			return err
		}
		change.events = append(change.events, events...)
		change.effects = append(change.effects, effects...)
		return nil
	}
	if _, err := appendQueuedRun(change, queued, held); err != nil {
		return err
	}
	return e.promoteQueue(change)
}

func appendQueuedRun(change *threadChange, queued queuedMessage, held bool) (domain.RunID, error) {
	proj, msg, now := change.proj, queued.message, change.now
	runID := domain.NewRunID()
	position := nextQueuePosition(proj)

	run := domain.Run{
		ID:                 runID,
		ThreadID:           proj.Thread.ID,
		Ordinal:            nextRunOrdinal(proj),
		ProviderInstanceID: queued.model.InstanceID,
		ModelSelection:     queued.model,
		UserMessageID:      msg.ID,
		Status:             domain.RunStatusQueued,
		QueuePosition:      &position,
		QueueHeld:          held,
		ExplicitQueue:      queued.explicitQueue,
		FreshContext:       queued.freshContext,
		RequestedAt:        now,
	}

	msg.ThreadID = proj.Thread.ID
	msg.RunID = &runID
	msg.Role = domain.MessageRoleUser
	msg.CreatedAt = now
	msg.UpdatedAt = now

	messageID := msg.ID
	itemID := findUserTurnItemIDForMessage(proj, messageID)
	if itemID == "" {
		itemID = domain.NewTurnItemID()
	}
	item := domain.TurnItem{
		ID:             itemID,
		Type:           domain.TurnItemUserMessage,
		ThreadID:       proj.Thread.ID,
		RunID:          &runID,
		Status:         domain.TurnItemStatusPending,
		MessageID:      &messageID,
		Text:           msg.Text,
		Attachments:    msg.Attachments,
		InputIntent:    domain.InputIntentQueuedTurn,
		CreatedBy:      msg.CreatedBy,
		CreationSource: msg.CreationSource,
		UpdatedAt:      now,
	}

	if err := change.emit(domain.EventRunCreated, run, &runID, nil); err != nil {
		return "", err
	}
	if err := change.emit(domain.EventMessageUpdated, MessageUpdatedPayload{Message: msg}, &runID, nil); err != nil {
		return "", err
	}
	if err := change.emit(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{Item: item}, &runID, nil); err != nil {
		return "", err
	}
	return runID, nil
}

func nextQueuePosition(proj *domain.ThreadProjection) int {
	maxPosition := 0
	for _, run := range proj.Runs {
		if isQueued(run) && run.QueuePosition != nil && *run.QueuePosition > maxPosition {
			maxPosition = *run.QueuePosition
		}
	}
	return maxPosition + 1
}

func startOrdinal(proj *domain.ThreadProjection, queued domain.Run) int {
	for _, run := range proj.Runs {
		if !isQueued(run) && run.Ordinal > queued.Ordinal {
			return nextRunOrdinal(proj)
		}
	}
	return queued.Ordinal
}

func queueableThread(proj domain.ThreadProjection) error {
	switch {
	case proj.Thread.ID == "":
		return ErrThreadNotFound
	case proj.Thread.DeletedAt != nil:
		return ErrThreadDeleted
	case proj.Thread.ArchivedAt != nil:
		return ErrThreadArchived
	default:
		return nil
	}
}

func queuedTarget(proj *domain.ThreadProjection, cmdID domain.CommandID, runID domain.RunID) (domain.Run, error) {
	run := findRun(proj, runID)
	if run == nil {
		return domain.Run{}, fmt.Errorf("%w: %s", ErrRunNotFound, runID)
	}
	if !isQueued(*run) {
		return domain.Run{}, &PolicyError{
			Err:       ErrCommandRejected,
			CommandID: cmdID,
			ThreadID:  proj.Thread.ID,
			Detail:    fmt.Sprintf("run %s has status %s and is not queued", runID, run.Status),
		}
	}
	return *run, nil
}

func updateQueuedRun(decision *CommandDecision, cmdID domain.CommandID, slot string, run domain.Run, now time.Time) error {
	event, err := newDeterministicEvent(cmdID, slot+"."+string(run.ID), domain.EventRunUpdated, decision.Projection.Thread.ID, run, now)
	if err != nil {
		return err
	}
	event.RunID = &run.ID
	if err := ApplyEvent(&decision.Projection, event); err != nil {
		return err
	}
	decision.Events = append(decision.Events, event)
	return nil
}

func (p CommandPolicy) DecideQueueResume(
	proj domain.ThreadProjection,
	cmd domain.QueueResumeCommand,
	now time.Time,
) (CommandDecision, error) {
	if err := queueableThread(proj); err != nil {
		return CommandDecision{}, err
	}
	if !slices.ContainsFunc(proj.Runs, isQueued) {
		return CommandDecision{}, &PolicyError{
			Err:       ErrCommandRejected,
			CommandID: cmd.CommandID,
			ThreadID:  proj.Thread.ID,
			Detail:    "there are no queued runs to resume",
		}
	}

	decision := CommandDecision{Projection: CloneProjection(proj)}
	for _, run := range proj.Runs {
		if !isHeld(run) {
			continue
		}
		run.QueueHeld = false
		if err := updateQueuedRun(&decision, cmd.CommandID, "run.released", run, now); err != nil {
			return CommandDecision{}, err
		}
	}

	next := p.NextQueuedRun(&decision.Projection)
	if next == nil || p.ActiveRun(&decision.Projection) != nil || p.HasPendingCheckpoint(&decision.Projection) {
		return decision, nil
	}
	started, err := p.decidePromoteQueuedRunToStart(decision.Projection, *next, cmd.CommandID, now)
	if err != nil {
		return CommandDecision{}, err
	}
	return CommandDecision{
		Events:     append(decision.Events, started.Events...),
		Projection: started.Projection,
		Effects:    started.Effects,
	}, nil
}

func (p CommandPolicy) DecideQueuedRunStart(
	proj domain.ThreadProjection,
	cmd domain.QueuedRunStartCommand,
	now time.Time,
) (CommandDecision, error) {
	if err := queueableThread(proj); err != nil {
		return CommandDecision{}, err
	}
	next := CloneProjection(proj)
	target, err := queuedTarget(&next, cmd.CommandID, cmd.RunID)
	if err != nil {
		return CommandDecision{}, err
	}
	if active := p.ActiveRun(&next); active != nil {
		return CommandDecision{}, &PolicyError{
			Err:       ErrActiveRunInProgress,
			CommandID: cmd.CommandID,
			ThreadID:  proj.Thread.ID,
			Detail:    fmt.Sprintf("cannot start a queued run while run %s is %s", active.ID, active.Status),
		}
	}
	return p.decidePromoteQueuedRunToStart(next, target, cmd.CommandID, now)
}

func (CommandPolicy) DecideQueuedRunReorder(
	proj domain.ThreadProjection,
	cmd domain.QueuedRunReorderCommand,
	now time.Time,
) (CommandDecision, error) {
	if err := queueableThread(proj); err != nil {
		return CommandDecision{}, err
	}
	decision := CommandDecision{Projection: CloneProjection(proj)}
	target, err := queuedTarget(&decision.Projection, cmd.CommandID, cmd.RunID)
	if err != nil {
		return CommandDecision{}, err
	}

	others := slices.DeleteFunc(slices.Clone(decision.Projection.Runs), func(run domain.Run) bool {
		return !isQueued(run) || run.ID == target.ID
	})
	slices.SortFunc(others, domain.CompareQueueOrder)
	insertAt := len(others)
	if cmd.BeforeRunID != nil {
		insertAt = slices.IndexFunc(others, func(run domain.Run) bool { return run.ID == *cmd.BeforeRunID })
		if insertAt < 0 {
			return CommandDecision{}, &PolicyError{
				Err:       ErrCommandRejected,
				CommandID: cmd.CommandID,
				ThreadID:  proj.Thread.ID,
				Detail:    fmt.Sprintf("run %s cannot be moved before %s, which is not another queued run", cmd.RunID, *cmd.BeforeRunID),
			}
		}
	}

	for i, run := range slices.Insert(others, insertAt, target) {
		position := i + 1
		if run.QueuePosition != nil && *run.QueuePosition == position {
			continue
		}
		run.QueuePosition = &position
		if err := updateQueuedRun(&decision, cmd.CommandID, "run.reordered", run, now); err != nil {
			return CommandDecision{}, err
		}
	}
	return decision, nil
}

func (e *Engine) ResumeQueue(ctx context.Context, cmd domain.QueueResumeCommand) (domain.CommandReceipt, error) {
	cmd.BaseCommand = normalizedBase(cmd.BaseCommand, domain.CmdQueueResume)
	return e.decideThread(ctx, cmd.BaseCommand, func(proj domain.ThreadProjection, now time.Time) (CommandDecision, error) {
		return e.policy.DecideQueueResume(proj, cmd, now)
	})
}

func (e *Engine) StartQueuedRun(ctx context.Context, cmd domain.QueuedRunStartCommand) (domain.CommandReceipt, error) {
	cmd.BaseCommand = normalizedBase(cmd.BaseCommand, domain.CmdQueuedRunStart)
	return e.decideThread(ctx, cmd.BaseCommand, func(proj domain.ThreadProjection, now time.Time) (CommandDecision, error) {
		return e.policy.DecideQueuedRunStart(proj, cmd, now)
	})
}

func (e *Engine) ReorderQueuedRun(ctx context.Context, cmd domain.QueuedRunReorderCommand) (domain.CommandReceipt, error) {
	cmd.BaseCommand = normalizedBase(cmd.BaseCommand, domain.CmdQueuedRunReorder)
	return e.decideThread(ctx, cmd.BaseCommand, func(proj domain.ThreadProjection, now time.Time) (CommandDecision, error) {
		return e.policy.DecideQueuedRunReorder(proj, cmd, now)
	})
}

func normalizedBase(base domain.BaseCommand, commandType domain.CommandType) domain.BaseCommand {
	if base.CommandID == "" {
		base.CommandID = domain.NewCommandID()
	}
	base.Type = commandType
	return base
}

func (e *Engine) decideThread(
	ctx context.Context,
	base domain.BaseCommand,
	decide func(domain.ThreadProjection, time.Time) (CommandDecision, error),
) (domain.CommandReceipt, error) {
	unlock := e.lockThread(base.ThreadID)
	defer unlock()

	if existing, found, err := e.store.Receipts().GetByCommandID(ctx, base.CommandID); err != nil {
		return domain.CommandReceipt{}, err
	} else if found {
		return existing, nil
	}
	proj, ok, err := e.store.Projections().Get(ctx, base.ThreadID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	if !ok {
		return domain.CommandReceipt{}, ErrThreadNotFound
	}

	now := e.now()
	decision, err := decide(proj, now)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	receipt := domain.CommandReceipt{
		CommandID:     base.CommandID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(base.ThreadID),
		CommandType:   base.Type,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &base.CommandID,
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

func retargetQueued(change *threadChange, selection domain.ModelSelection) error {
	for _, run := range slices.Clone(change.proj.Runs) {
		if !isQueued(run) || run.ProviderInstanceID == selection.InstanceID {
			continue
		}
		run.ProviderInstanceID = selection.InstanceID
		run.ModelSelection = selection
		if err := change.emit(domain.EventRunUpdated, run, &run.ID, nil); err != nil {
			return err
		}
	}
	return nil
}
