package orchestrator

import (
	"cmp"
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
	if active := (CommandPolicy{}).ActiveRun(proj); active != nil {
		stop, requested := proj.StopRequest(active.ID)
		if !active.IsContinuation() || requested {
			return requested && !stop.GoalOnly
		}
	}
	for _, run := range slices.Backward(proj.Runs) {
		if run.IsContinuation() && run.Status != domain.RunStatusInterrupted {
			continue
		}
		switch run.Status {
		case domain.RunStatusQueued, domain.RunStatusCancelled, domain.RunStatusRolledBack:
			continue
		case domain.RunStatusInterrupted:
			stop, _ := proj.StopRequest(run.ID)
			return !stop.GoalOnly
		}
		return run.Status == domain.RunStatusFailed
	}
	return false
}

func interruptRequested(proj *domain.ThreadProjection, runID domain.RunID) bool {
	_, found := proj.StopRequest(runID)
	return found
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

func requestInterrupt(change *threadChange, run domain.Run, reason string, goalOnly bool) error {
	if run.Status == domain.RunStatusWaiting {
		return nil
	}
	if stop, found := change.proj.StopRequest(run.ID); found {
		if stop.GoalOnly && !goalOnly {
			stop.GoalOnly, stop.Reason, stop.UpdatedAt = false, reason, change.now
			return change.emitItem(stop)
		}
		return nil
	}
	return change.emitItem(domain.TurnItem{
		ID:        domain.TurnItemID(change.id("itm")),
		Type:      domain.TurnItemRunInterruptRequest,
		ThreadID:  change.proj.Thread.ID,
		RunID:     &run.ID,
		Status:    domain.TurnItemStatusPending,
		Reason:    reason,
		GoalOnly:  goalOnly,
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
	if slices.ContainsFunc(proj.Subagents, domain.Subagent.IsRunning) {
		return "a delegated task is still running"
	}
	return ""
}

func (p CommandPolicy) promoteQueue(change *threadChange) error {
	proj := change.proj
	if p.ActiveRun(proj) != nil || p.HasPendingCheckpoint(proj) || proj.AwaitsWorktree() {
		return nil
	}
	next := p.NextQueuedRun(proj)
	if next == nil {
		return nil
	}
	return p.startQueuedRun(change, *next)
}

type queuedMessage struct {
	notification               bool
	goalContinuation           bool
	restartContinuationOfRunID *domain.RunID
	taskID                     *domain.NodeID
	message                    domain.ConversationMessage
	model                      domain.ModelSelection
	runtimeMode                *domain.RuntimeMode
	interactionMode            *domain.InteractionMode
	explicitQueue              bool
	freshContext               bool
	scheduledTaskID            domain.ScheduledTaskID
	hold                       bool
	outputSchema               map[string]any
	ceiling                    *domain.PermissionCeiling
	resumesUsageLimit          bool
	preparation                *domain.RunPreparation
}

func (p CommandPolicy) enqueueMessage(change *threadChange, queued queuedMessage) (domain.RunID, error) {
	releases := (queued.message.CreatedBy == domain.ActorUser || queued.resumesUsageLimit) && !change.proj.AwaitsWorktree()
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
	return runID, p.promoteQueue(change)
}

func (p CommandPolicy) buildFollowUp(change *threadChange, cmdID domain.CommandID, queued queuedMessage) error {
	proj := change.proj
	held := queued.hold || queueIsHeld(proj)
	idle := p.ActiveRun(proj) == nil && !p.HasPendingCheckpoint(proj)
	if idle && !held && !slices.ContainsFunc(proj.Runs, isQueued) {
		_, err := p.startRun(change, cmdID, queued)
		return err
	}
	if _, err := appendQueuedRun(change, queued, held); err != nil {
		return err
	}
	return p.promoteQueue(change)
}

func appendQueuedRun(change *threadChange, queued queuedMessage, held bool) (domain.RunID, error) {
	proj, msg, now := change.proj, queued.message, change.now
	runID := domain.RunID(change.id("run"))
	position := nextQueuePosition(proj)

	run := domain.Run{
		ID:                 runID,
		ThreadID:           proj.Thread.ID,
		Ordinal:            nextRunOrdinal(proj),
		ProviderInstanceID: queued.model.InstanceID,
		ModelSelection:     queued.model,
		RuntimeMode:        clonePtr(queued.runtimeMode),
		InteractionMode:    clonePtr(queued.interactionMode),
		UserMessageID:      msg.ID,
		Status:             domain.RunStatusQueued,
		QueuePosition:      &position,
		QueueHeld:          held,
		ExplicitQueue:      queued.explicitQueue,
		FreshContext:       queued.freshContext,
		ScheduledTaskID:    queued.scheduledTaskID,
		OutputSchema:       queued.outputSchema,
		DelegatedTaskID:    queued.taskID,
		Notification:       queued.notification,
		GoalContinuation:   queued.goalContinuation,
		PermissionCeiling:  queued.ceiling,
		RequestedAt:        now,
	}

	msg.ThreadID = proj.Thread.ID
	msg.RunID = &runID
	msg.Role = domain.MessageRoleUser
	msg.CreatedAt = now
	msg.UpdatedAt = now

	messageID := msg.ID
	itemID := cmp.Or(findUserTurnItemIDForMessage(proj, messageID), domain.TurnItemID(change.id("itm")))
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
	if err := change.emitItem(item); err != nil {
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
	if slices.ContainsFunc(proj.Runs, func(run domain.Run) bool { return !isQueued(run) && run.Ordinal > queued.Ordinal }) {
		return nextRunOrdinal(proj)
	}
	return queued.Ordinal
}

func liveThread(proj domain.ThreadProjection) error {
	switch {
	case proj.Thread.ID == "":
		return ErrThreadNotFound
	case proj.Thread.DeletedAt != nil:
		return ErrThreadDeleted
	default:
		return nil
	}
}

func queueableThread(proj domain.ThreadProjection) error {
	if err := liveThread(proj); err != nil {
		return err
	}
	if proj.Thread.ArchivedAt != nil {
		return ErrThreadArchived
	}
	return nil
}

func queuedTarget(proj *domain.ThreadProjection, cmdID domain.CommandID, runID domain.RunID) (domain.Run, error) {
	run := findRun(proj, runID)
	if run == nil {
		return domain.Run{}, fmt.Errorf("%w: %s", ErrRunNotFound, runID)
	}
	if !isQueued(*run) {
		return domain.Run{}, policyErr(ErrCommandRejected, cmdID, proj.Thread.ID, "", "", fmt.Sprintf("run %s has status %s and is not queued", runID, run.Status))
	}
	return *run, nil
}

func queuedUserTarget(proj *domain.ThreadProjection, cmdID domain.CommandID, id domain.RunID) (domain.Run, error) {
	run, err := queuedTarget(proj, cmdID, id)
	if err == nil && run.IsAutomatic() {
		return domain.Run{}, policyErr(ErrCommandRejected, cmdID, proj.Thread.ID, "", "", "automatic notices can only be cancelled or resumed with the queue")
	}
	return run, err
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
		return CommandDecision{}, policyErr(ErrCommandRejected, cmd.CommandID, proj.Thread.ID, "", "", "there are no queued runs to resume")
	}
	b := newThreadChange(proj, cmd.CommandID, now)
	if err := releaseQueue(b); err != nil {
		return CommandDecision{}, err
	}
	next := p.NextQueuedRun(b.proj)
	if next == nil || p.ActiveRun(b.proj) != nil || p.HasPendingCheckpoint(b.proj) {
		return b.result(), nil
	}
	if err := p.startQueuedRun(b, *next); err != nil {
		return CommandDecision{}, err
	}
	return b.result(), nil
}

func (p CommandPolicy) DecideQueuedRunStart(
	proj domain.ThreadProjection,
	cmd domain.QueuedRunStartCommand,
	now time.Time,
) (CommandDecision, error) {
	if err := queueableThread(proj); err != nil {
		return CommandDecision{}, err
	}
	b := newThreadChange(proj, cmd.CommandID, now)
	target, err := queuedUserTarget(b.proj, cmd.CommandID, cmd.RunID)
	if err != nil {
		return CommandDecision{}, err
	}
	if active := p.ActiveRun(b.proj); active != nil {
		return CommandDecision{}, policyErr(ErrActiveRunInProgress, cmd.CommandID, proj.Thread.ID, "", "", fmt.Sprintf("cannot start a queued run while run %s is %s", active.ID, active.Status))
	}
	if err := releaseQueue(b); err != nil {
		return CommandDecision{}, err
	}
	if err := p.startQueuedRun(b, target); err != nil {
		return CommandDecision{}, err
	}
	return b.result(), nil
}

func (CommandPolicy) DecideQueuedRunReorder(
	proj domain.ThreadProjection,
	cmd domain.QueuedRunReorderCommand,
	now time.Time,
) (CommandDecision, error) {
	if err := queueableThread(proj); err != nil {
		return CommandDecision{}, err
	}
	b := newThreadChange(proj, cmd.CommandID, now)
	target, err := queuedUserTarget(b.proj, cmd.CommandID, cmd.RunID)
	if err != nil {
		return CommandDecision{}, err
	}

	others := slices.DeleteFunc(slices.Clone(b.proj.Runs), func(run domain.Run) bool {
		return !isQueued(run) || run.IsAutomatic() || run.ID == target.ID
	})
	slices.SortFunc(others, domain.CompareQueueOrder)
	insertAt := len(others)
	if cmd.BeforeRunID != nil {
		insertAt = slices.IndexFunc(others, func(run domain.Run) bool { return run.ID == *cmd.BeforeRunID })
		if insertAt < 0 {
			return CommandDecision{}, policyErr(ErrCommandRejected, cmd.CommandID, proj.Thread.ID, "", "", fmt.Sprintf("run %s cannot be moved before %s, which is not another queued run", cmd.RunID, *cmd.BeforeRunID))
		}
	}

	for i, run := range slices.Insert(others, insertAt, target) {
		position := i + 1
		if run.QueuePosition != nil && *run.QueuePosition == position {
			continue
		}
		run.QueuePosition = &position
		if err := b.emitAt("run.reordered."+string(run.ID), domain.EventRunUpdated, run, &run.ID, nil); err != nil {
			return CommandDecision{}, err
		}
	}
	return b.result(), nil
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
