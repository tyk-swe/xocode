package orchestrator

import (
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/tyk-swe/xocode/internal/domain"
)

func deterministicPrefixedID(prefix string, cmdID domain.CommandID, threadID domain.ThreadID, slot string) string {
	seed := fmt.Sprintf("%s|%s|%s|%s", prefix, cmdID, threadID, slot)
	return prefix + "_" + strings.ReplaceAll(uuid.NewSHA1(uuid.NameSpaceOID, []byte(seed)).String(), "-", "")
}

func newDeterministicEvent(
	cmdID domain.CommandID,
	slot string,
	evType domain.EventType,
	threadID domain.ThreadID,
	payload any,
	now time.Time,
) (domain.DomainEvent, error) {
	ev, err := domain.NewDomainEvent(evType, threadID, payload, now)
	if err != nil {
		return domain.DomainEvent{}, err
	}
	ev.ID = domain.EventID(deterministicPrefixedID("evt", cmdID, threadID, slot))
	return ev, nil
}

type CommandDecision struct {
	Events     []domain.DomainEvent
	Projection domain.ThreadProjection
	Effects    []domain.PendingOutboxEffect
}

func (CommandPolicy) DecideQueuedRunCancel(
	proj domain.ThreadProjection,
	cmd domain.QueuedRunCancelCommand,
	now time.Time,
) (CommandDecision, error) {
	if proj.Thread.ID == "" {
		return CommandDecision{}, ErrThreadNotFound
	}
	if proj.Thread.DeletedAt != nil {
		return CommandDecision{}, ErrThreadDeleted
	}

	next := CloneProjection(proj)
	target := findRun(&next, cmd.RunID)
	if target == nil {
		return CommandDecision{}, fmt.Errorf("%w: %s", ErrRunNotFound, cmd.RunID)
	}
	if target.Status != domain.RunStatusQueued {
		return CommandDecision{}, &PolicyError{
			Err:       ErrCommandRejected,
			CommandID: cmd.CommandID,
			ThreadID:  proj.Thread.ID,
			Detail:    fmt.Sprintf("run %s has status %s and is not queued", cmd.RunID, target.Status),
		}
	}

	cancelled := *target
	cancelled.Status = domain.RunStatusCancelled
	cancelled.QueuePosition = nil
	cancelled.QueueHeld = false
	cancelled.CompletedAt = &now

	var events []domain.DomainEvent
	runID := cancelled.ID
	evRun, err := newDeterministicEvent(cmd.CommandID, "run.updated", domain.EventRunUpdated, proj.Thread.ID, cancelled, now)
	if err != nil {
		return CommandDecision{}, err
	}
	evRun.RunID = &runID
	if err := ApplyEvent(&next, evRun); err != nil {
		return CommandDecision{}, err
	}
	events = append(events, evRun)

	for _, it := range next.TurnItems {
		if it.RunID == nil || *it.RunID != cancelled.ID || it.Type != domain.TurnItemUserMessage {
			continue
		}
		updatedItem := it
		updatedItem.Status = domain.TurnItemStatusCancelled
		updatedItem.UpdatedAt = now
		evItem, err := newDeterministicEvent(cmd.CommandID, "item.updated", domain.EventTurnItemUpdated, proj.Thread.ID, TurnItemUpdatedPayload{Item: updatedItem}, now)
		if err != nil {
			return CommandDecision{}, err
		}
		evItem.RunID = &runID
		if err := ApplyEvent(&next, evItem); err != nil {
			return CommandDecision{}, err
		}
		events = append(events, evItem)
		break
	}

	return CommandDecision{
		Events:     events,
		Projection: next,
	}, nil
}

func (CommandPolicy) DecideQueuedRunEdit(
	proj domain.ThreadProjection,
	cmd domain.QueuedRunEditCommand,
	now time.Time,
) (CommandDecision, error) {
	if proj.Thread.ID == "" {
		return CommandDecision{}, ErrThreadNotFound
	}
	if proj.Thread.DeletedAt != nil {
		return CommandDecision{}, ErrThreadDeleted
	}
	if strings.TrimSpace(cmd.Text) == "" && len(cmd.Attachments) == 0 {
		return CommandDecision{}, &PolicyError{
			Err:       ErrCommandRejected,
			CommandID: cmd.CommandID,
			ThreadID:  proj.Thread.ID,
			Detail:    "queued run edit requires non-empty text or attachments",
		}
	}
	if err := domain.CheckAttachmentLimits(cmd.Attachments); err != nil {
		return CommandDecision{}, &PolicyError{
			Err:       ErrCommandRejected,
			CommandID: cmd.CommandID,
			ThreadID:  proj.Thread.ID,
			Detail:    err.Error(),
		}
	}

	next := CloneProjection(proj)
	target := findRun(&next, cmd.RunID)
	if target == nil {
		return CommandDecision{}, fmt.Errorf("%w: %s", ErrRunNotFound, cmd.RunID)
	}
	if target.Status != domain.RunStatusQueued {
		return CommandDecision{}, &PolicyError{
			Err:       ErrCommandRejected,
			CommandID: cmd.CommandID,
			ThreadID:  proj.Thread.ID,
			Detail:    fmt.Sprintf("run %s has status %s and is not queued", cmd.RunID, target.Status),
		}
	}

	msg := findMessage(&next, target.UserMessageID)
	if msg == nil {
		return CommandDecision{}, &PolicyError{
			Err:       ErrCommandRejected,
			CommandID: cmd.CommandID,
			ThreadID:  proj.Thread.ID,
			Detail:    fmt.Sprintf("queued run %s is missing user message %s", cmd.RunID, target.UserMessageID),
		}
	}

	var events []domain.DomainEvent
	runID := target.ID

	if cmd.ModelSelection != nil && cmd.ModelSelection.InstanceID != "" {
		updatedRun := *target
		updatedRun.ModelSelection = *cmd.ModelSelection
		updatedRun.ProviderInstanceID = cmd.ModelSelection.InstanceID
		evRun, err := newDeterministicEvent(cmd.CommandID, "run.updated", domain.EventRunUpdated, proj.Thread.ID, updatedRun, now)
		if err != nil {
			return CommandDecision{}, err
		}
		evRun.RunID = &runID
		if err := ApplyEvent(&next, evRun); err != nil {
			return CommandDecision{}, err
		}
		events = append(events, evRun)
	}

	updatedMsg := *msg
	updatedMsg.Text = cmd.Text
	if cmd.Attachments != nil {
		updatedMsg.Attachments = cmd.Attachments
	}
	updatedMsg.UpdatedAt = now

	evMsg, err := newDeterministicEvent(cmd.CommandID, "message.updated", domain.EventMessageUpdated, proj.Thread.ID, MessageUpdatedPayload{Message: updatedMsg}, now)
	if err != nil {
		return CommandDecision{}, err
	}
	evMsg.RunID = &runID
	if err := ApplyEvent(&next, evMsg); err != nil {
		return CommandDecision{}, err
	}
	events = append(events, evMsg)

	for _, it := range next.TurnItems {
		if it.RunID == nil || *it.RunID != target.ID || it.Type != domain.TurnItemUserMessage {
			continue
		}
		updatedItem := it
		updatedItem.Text = cmd.Text
		if cmd.Attachments != nil {
			updatedItem.Attachments = cmd.Attachments
		}
		updatedItem.UpdatedAt = now
		evItem, err := newDeterministicEvent(cmd.CommandID, "item.updated", domain.EventTurnItemUpdated, proj.Thread.ID, TurnItemUpdatedPayload{Item: updatedItem}, now)
		if err != nil {
			return CommandDecision{}, err
		}
		evItem.RunID = &runID
		if err := ApplyEvent(&next, evItem); err != nil {
			return CommandDecision{}, err
		}
		events = append(events, evItem)
		break
	}

	return CommandDecision{
		Events:     events,
		Projection: next,
	}, nil
}

func (p CommandPolicy) DecideQueuedRunPromoteToSteer(
	proj domain.ThreadProjection,
	cmd domain.QueuedRunPromoteToSteerCommand,
	caps domain.ProviderCapabilities,
	now time.Time,
) (CommandDecision, error) {
	if proj.Thread.ID == "" {
		return CommandDecision{}, ErrThreadNotFound
	}
	if proj.Thread.DeletedAt != nil {
		return CommandDecision{}, ErrThreadDeleted
	}

	next := CloneProjection(proj)
	queued := findRun(&next, cmd.QueuedRunID)
	if queued == nil {
		return CommandDecision{}, fmt.Errorf("%w: %s", ErrRunNotFound, cmd.QueuedRunID)
	}
	if queued.Status != domain.RunStatusQueued {
		return CommandDecision{}, &PolicyError{
			Err:       ErrCommandRejected,
			CommandID: cmd.CommandID,
			ThreadID:  proj.Thread.ID,
			Detail:    fmt.Sprintf("run %s has status %s and is not queued", cmd.QueuedRunID, queued.Status),
		}
	}

	msg := findMessage(&next, queued.UserMessageID)
	if msg == nil {
		return CommandDecision{}, &PolicyError{
			Err:       ErrCommandRejected,
			CommandID: cmd.CommandID,
			ThreadID:  proj.Thread.ID,
			Detail:    fmt.Sprintf("queued run %s is missing user message %s", cmd.QueuedRunID, queued.UserMessageID),
		}
	}

	var target *domain.Run
	if cmd.TargetRunID != "" {
		target = findRun(&next, cmd.TargetRunID)
		if target == nil {
			return CommandDecision{}, fmt.Errorf("%w: %s", ErrRunNotFound, cmd.TargetRunID)
		}
		if !domain.IsRunActive(target.Status) {
			return CommandDecision{}, &PolicyError{
				Err:       ErrCommandRejected,
				CommandID: cmd.CommandID,
				ThreadID:  proj.Thread.ID,
				Detail:    fmt.Sprintf("target run %s is %s and cannot be steered", target.ID, target.Status),
			}
		}
	} else {
		target = p.ActiveRun(&next)
	}

	if target == nil {
		return p.decidePromoteQueuedRunToStart(next, *queued, cmd.CommandID, now)
	}

	if target.Status == domain.RunStatusWaiting {
		return CommandDecision{}, &PolicyError{
			Err:        ErrCommandRejected,
			CommandID:  cmd.CommandID,
			ThreadID:   proj.Thread.ID,
			InstanceID: proj.Thread.ProviderInstanceID,
			Detail:     fmt.Sprintf("target run %s is waiting on checkpoint capture and cannot be steered", target.ID),
		}
	}
	if isSlashMaintenanceText(msg.Text) && len(msg.Attachments) == 0 {
		return CommandDecision{}, &PolicyError{
			Err:        ErrCommandRejected,
			CommandID:  cmd.CommandID,
			ThreadID:   proj.Thread.ID,
			InstanceID: proj.Thread.ProviderInstanceID,
			Detail:     "slash maintenance command cannot steer an active turn",
		}
	}
	restart := !caps.Turns.SupportsActiveSteering
	if restart && !caps.Turns.SteersByRestart() {
		return CommandDecision{}, &PolicyError{
			Err:        ErrCapabilityUnsupported,
			CommandID:  cmd.CommandID,
			ThreadID:   proj.Thread.ID,
			InstanceID: proj.Thread.ProviderInstanceID,
			Capability: "active_steering",
			Detail:     fmt.Sprintf("provider %s cannot steer an active run", proj.Thread.ProviderInstanceID),
		}
	}
	if restart && !p.HasRunningProviderTurn(&next, target) {
		return CommandDecision{}, &PolicyError{
			Err:        ErrCommandRejected,
			CommandID:  cmd.CommandID,
			ThreadID:   proj.Thread.ID,
			InstanceID: proj.Thread.ProviderInstanceID,
			Detail:     fmt.Sprintf("target run %s has no running turn to interrupt yet", target.ID),
		}
	}

	var events []domain.DomainEvent
	queuedID := queued.ID
	targetID := target.ID

	retired := *queued
	retired.Status = domain.RunStatusCancelled
	retired.QueuePosition = nil
	retired.QueueHeld = false
	retired.CompletedAt = &now
	evRun, err := newDeterministicEvent(cmd.CommandID, "run.retired", domain.EventRunUpdated, proj.Thread.ID, retired, now)
	if err != nil {
		return CommandDecision{}, err
	}
	evRun.RunID = &queuedID
	if err := ApplyEvent(&next, evRun); err != nil {
		return CommandDecision{}, err
	}
	events = append(events, evRun)

	updatedMsg := *msg
	updatedMsg.RunID = &targetID
	updatedMsg.UpdatedAt = now
	evMsg, err := newDeterministicEvent(cmd.CommandID, "message.updated", domain.EventMessageUpdated, proj.Thread.ID, MessageUpdatedPayload{Message: updatedMsg}, now)
	if err != nil {
		return CommandDecision{}, err
	}
	evMsg.RunID = &targetID
	if err := ApplyEvent(&next, evMsg); err != nil {
		return CommandDecision{}, err
	}
	events = append(events, evMsg)

	var steerItem domain.TurnItem
	var foundItem bool
	for _, it := range next.TurnItems {
		if it.RunID != nil && *it.RunID == queuedID && it.Type == domain.TurnItemUserMessage {
			steerItem = it
			steerItem.RunID = &targetID
			steerItem.Status = domain.TurnItemStatusPending
			steerItem.InputIntent = domain.InputIntentSteer
			steerItem.UpdatedAt = now
			foundItem = true
			break
		}
	}
	if !foundItem {
		mid := updatedMsg.ID
		steerItem = domain.TurnItem{
			ID:             domain.TurnItemID(deterministicPrefixedID("itm", cmd.CommandID, proj.Thread.ID, "steer.item")),
			Type:           domain.TurnItemUserMessage,
			ThreadID:       proj.Thread.ID,
			RunID:          &targetID,
			Status:         domain.TurnItemStatusPending,
			MessageID:      &mid,
			Text:           updatedMsg.Text,
			Attachments:    updatedMsg.Attachments,
			InputIntent:    domain.InputIntentSteer,
			CreatedBy:      updatedMsg.CreatedBy,
			CreationSource: updatedMsg.CreationSource,
			UpdatedAt:      now,
		}
	}
	evItem, err := newDeterministicEvent(cmd.CommandID, "item.steer", domain.EventTurnItemUpdated, proj.Thread.ID, TurnItemUpdatedPayload{Item: steerItem}, now)
	if err != nil {
		return CommandDecision{}, err
	}
	evItem.RunID = &targetID
	if err := ApplyEvent(&next, evItem); err != nil {
		return CommandDecision{}, err
	}
	events = append(events, evItem)

	mid := updatedMsg.ID
	var modelSel *domain.ModelSelection
	if queued.ModelSelection.InstanceID != "" {
		ms := queued.ModelSelection
		modelSel = &ms
	}
	if restart {
		restartEvents, effect, err := decideRestartAttempt(&next, cmd.CommandID, targetID, mid, modelSel, now)
		if err != nil {
			return CommandDecision{}, err
		}
		return CommandDecision{
			Events:     append(events, restartEvents...),
			Projection: next,
			Effects:    []domain.PendingOutboxEffect{effect},
		}, nil
	}
	effects := []domain.PendingOutboxEffect{
		{
			ID:        domain.EffectID(deterministicPrefixedID("eff", cmd.CommandID, proj.Thread.ID, "steer")),
			CommandID: cmd.CommandID,
			ThreadID:  proj.Thread.ID,
			Request: domain.OutboxEffectRequest{
				Type:           domain.EffectProviderTurnSteer,
				RunID:          &targetID,
				SourceRunID:    &queuedID,
				MessageID:      &mid,
				ModelSelection: modelSel,
			},
		},
	}

	return CommandDecision{
		Events:     events,
		Projection: next,
		Effects:    effects,
	}, nil
}

func (p CommandPolicy) decidePromoteQueuedRunToStart(
	next domain.ThreadProjection,
	queued domain.Run,
	cmdID domain.CommandID,
	now time.Time,
) (CommandDecision, error) {
	if p.HasPendingCheckpoint(&next) {
		return CommandDecision{}, &PolicyError{
			Err:       ErrCommandRejected,
			CommandID: cmdID,
			ThreadID:  next.Thread.ID,
			Detail:    "cannot start queued run while checkpoint capture or rollback is pending",
		}
	}

	attemptID := domain.RunAttemptID(deterministicPrefixedID("att", cmdID, next.Thread.ID, "attempt"))
	rootNodeID := domain.NodeID(deterministicPrefixedID("nod", cmdID, next.Thread.ID, "node"))

	started := queued
	started.Ordinal = startOrdinal(&next, queued)
	started.Status = domain.RunStatusStarting
	started.QueuePosition = nil
	started.QueueHeld = false
	started.RootNodeID = &rootNodeID
	started.ActiveAttemptID = &attemptID
	started.StartedAt = &now
	started.ProviderThreadID = next.Thread.ActiveProviderThreadID

	var ptID domain.ProviderThreadID
	if next.Thread.ActiveProviderThreadID != nil {
		ptID = *next.Thread.ActiveProviderThreadID
	}
	attempt := domain.RunAttempt{
		ID:                 attemptID,
		RunID:              started.ID,
		AttemptOrdinal:     1,
		RootNodeID:         rootNodeID,
		ProviderInstanceID: started.ProviderInstanceID,
		ProviderThreadID:   ptID,
		Reason:             domain.RunAttemptInitial,
		Status:             domain.RunAttemptStatusPending,
		StartedModes: &domain.StartedModes{
			RuntimeMode:     next.Thread.RuntimeMode,
			InteractionMode: next.Thread.InteractionMode,
		},
		StartedAt: &now,
	}
	node := domain.ExecutionNode{
		ID:           rootNodeID,
		ThreadID:     next.Thread.ID,
		RunID:        &started.ID,
		RootNodeID:   rootNodeID,
		Kind:         domain.NodeKindRootTurn,
		Status:       domain.NodeStatusPending,
		CountsForRun: true,
		StartedAt:    &now,
	}

	var events []domain.DomainEvent
	runID := started.ID
	add := func(slot string, t domain.EventType, payload any) error {
		ev, err := newDeterministicEvent(cmdID, slot, t, next.Thread.ID, payload, now)
		if err != nil {
			return err
		}
		ev.RunID = &runID
		ev.NodeID = &rootNodeID
		if err := ApplyEvent(&next, ev); err != nil {
			return err
		}
		events = append(events, ev)
		return nil
	}

	if err := add("run.started", domain.EventRunUpdated, started); err != nil {
		return CommandDecision{}, err
	}
	if err := add("attempt.created", domain.EventRunAttemptCreated, attempt); err != nil {
		return CommandDecision{}, err
	}
	if err := add("node.created", domain.EventNodeUpdated, node); err != nil {
		return CommandDecision{}, err
	}

	for _, it := range next.TurnItems {
		if it.RunID == nil || *it.RunID != started.ID || it.Type != domain.TurnItemUserMessage {
			continue
		}
		updatedItem := it
		updatedItem.Status = domain.TurnItemStatusCompleted
		updatedItem.UpdatedAt = now
		if err := add("item.started", domain.EventTurnItemUpdated, TurnItemUpdatedPayload{Item: updatedItem}); err != nil {
			return CommandDecision{}, err
		}
		break
	}

	mid := started.UserMessageID
	effects := []domain.PendingOutboxEffect{
		{
			ID:        domain.EffectID(deterministicPrefixedID("eff", cmdID, next.Thread.ID, "start")),
			CommandID: cmdID,
			ThreadID:  next.Thread.ID,
			Request: domain.OutboxEffectRequest{
				Type:      domain.EffectProviderTurnStart,
				RunID:     &runID,
				MessageID: &mid,
			},
		},
	}

	return CommandDecision{
		Events:     events,
		Projection: next,
		Effects:    effects,
	}, nil
}

func (CommandPolicy) DecideThreadPinSet(
	proj domain.ThreadProjection,
	cmd domain.ThreadPinSetCommand,
	now time.Time,
) (CommandDecision, error) {
	if proj.Thread.ID == "" {
		return CommandDecision{}, ErrThreadNotFound
	}
	if proj.Thread.DeletedAt != nil {
		return CommandDecision{}, ErrThreadDeleted
	}

	next := CloneProjection(proj)
	payload := ThreadPinnedUpdatedPayload{Pinned: cmd.Pinned}
	if cmd.Pinned {
		ts := now
		payload.PinnedAt = &ts
	}
	ev, err := newDeterministicEvent(cmd.CommandID, "thread.pinned", domain.EventThreadPinnedUpdated, proj.Thread.ID, payload, now)
	if err != nil {
		return CommandDecision{}, err
	}
	if err := ApplyEvent(&next, ev); err != nil {
		return CommandDecision{}, err
	}
	return CommandDecision{
		Events:     []domain.DomainEvent{ev},
		Projection: next,
	}, nil
}

func (CommandPolicy) DecideThreadSettleSet(
	proj domain.ThreadProjection,
	cmd domain.ThreadSettleSetCommand,
	now time.Time,
) (CommandDecision, error) {
	if proj.Thread.ID == "" {
		return CommandDecision{}, ErrThreadNotFound
	}
	if proj.Thread.DeletedAt != nil {
		return CommandDecision{}, ErrThreadDeleted
	}

	if busy := busyReason(&proj); cmd.Settled && busy != "" {
		return CommandDecision{}, &PolicyError{
			Err:       ErrActiveRunInProgress,
			CommandID: cmd.CommandID,
			ThreadID:  proj.Thread.ID,
			Detail:    "cannot settle the thread while " + busy,
		}
	}

	next := CloneProjection(proj)
	payload := ThreadSettledUpdatedPayload{Settled: cmd.Settled}
	if cmd.Settled {
		ts := now
		payload.SettledAt = &ts
	}
	ev, err := newDeterministicEvent(cmd.CommandID, "thread.settled", domain.EventThreadSettledUpdated, proj.Thread.ID, payload, now)
	if err != nil {
		return CommandDecision{}, err
	}
	if err := ApplyEvent(&next, ev); err != nil {
		return CommandDecision{}, err
	}
	return CommandDecision{
		Events:     []domain.DomainEvent{ev},
		Projection: next,
	}, nil
}

func (CommandPolicy) DecideThreadReadMark(
	proj domain.ThreadProjection,
	cmd domain.ThreadReadMarkCommand,
	now time.Time,
) (CommandDecision, error) {
	if proj.Thread.ID == "" {
		return CommandDecision{}, ErrThreadNotFound
	}
	if proj.Thread.DeletedAt != nil {
		return CommandDecision{}, ErrThreadDeleted
	}

	next := CloneProjection(proj)
	ev, err := newDeterministicEvent(cmd.CommandID, "thread.read", domain.EventThreadReadMarked, proj.Thread.ID, ThreadReadMarkedPayload{ReadAt: now}, now)
	if err != nil {
		return CommandDecision{}, err
	}
	if err := ApplyEvent(&next, ev); err != nil {
		return CommandDecision{}, err
	}
	return CommandDecision{
		Events:     []domain.DomainEvent{ev},
		Projection: next,
	}, nil
}
