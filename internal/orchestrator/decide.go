package orchestrator

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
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
	raw, err := json.Marshal(payload)
	if err != nil {
		return domain.DomainEvent{}, err
	}
	return domain.DomainEvent{
		ID:   domain.EventID(deterministicPrefixedID("evt", cmdID, threadID, slot)),
		Type: evType, ThreadID: threadID, Payload: raw, OccurredAt: now.UTC(),
	}, nil
}

type CommandDecision struct {
	Events      []domain.DomainEvent
	Projection  domain.ThreadProjection
	Effects     []domain.PendingOutboxEffect
	cancelStart *domain.RunID
}

type threadChange struct {
	cmdID                domain.CommandID
	driver               domain.ProviderDriverKind
	cancelStart          *domain.RunID
	secret               *domain.RuntimeRequestRespondCommand
	persistRule          *domain.PermissionRule
	approval             *domain.RuntimeRequestRespondCommand
	invalidateCompaction bool
	now                  time.Time
	proj                 *domain.ThreadProjection
	events               []domain.DomainEvent
	effects              []domain.PendingOutboxEffect
	usageRecords         []domain.UsageRecord
	providerQuotas       []domain.RateLimitSnapshot
	searchSync           store.SearchSyncPlan
	hasSearchSync        bool
}

func newThreadChange(proj domain.ThreadProjection, cmdID domain.CommandID, now time.Time) *threadChange {
	cloned := CloneProjection(proj)
	return &threadChange{cmdID: cmdID, now: now, proj: &cloned}
}

func (b *threadChange) emitAt(slot string, evType domain.EventType, payload any, runID *domain.RunID, nodeID *domain.NodeID) error {
	ev, err := newDeterministicEvent(b.cmdID, slot, evType, b.proj.Thread.ID, payload, b.now)
	if err != nil {
		return err
	}
	ev.Driver = b.driver
	ev.ProviderInstanceID = b.proj.Thread.ProviderInstanceID
	ev.RunID = runID
	ev.NodeID = nodeID
	if err := applyEvent(b.proj, ev, payload); err != nil {
		return err
	}
	b.recordSearchSync(ev, payload)
	b.events = append(b.events, ev)
	return nil
}

func (b *threadChange) recordSearchSync(ev domain.DomainEvent, payload any) {
	if !b.hasSearchSync {
		b.searchSync = initialSearchSyncPlan()
		b.hasSearchSync = true
	}
	b.searchSync = updateSearchSyncPlan(b.searchSync, ev, payload)
}

func (b *threadChange) absorb(sub *threadChange) {
	if sub == nil {
		return
	}
	b.events = append(b.events, sub.events...)
	b.effects = append(b.effects, sub.effects...)
	if sub.hasSearchSync {
		if !b.hasSearchSync {
			b.searchSync = sub.searchSync
			b.hasSearchSync = true
		} else {
			b.searchSync = mergeSearchSyncPlan(b.searchSync, sub.searchSync)
		}
	}
}

func (c *threadChange) id(prefix string) string {
	return deterministicPrefixedID(prefix, c.cmdID, c.proj.Thread.ID, fmt.Sprint(len(c.events)))
}

func (c *threadChange) emit(typ domain.EventType, payload any, run *domain.RunID, node *domain.NodeID) error {
	return c.emitAt(fmt.Sprint(len(c.events)), typ, payload, run, node)
}

func (b *threadChange) addEffect(cmdID domain.CommandID, req domain.OutboxEffectRequest) {
	slot := fmt.Sprintf("%s.%d", req.Type, len(b.effects))
	b.effects = append(b.effects, domain.PendingOutboxEffect{
		ID:        domain.EffectID(deterministicPrefixedID("eff", b.cmdID, b.proj.Thread.ID, slot)),
		CommandID: cmdID,
		ThreadID:  b.proj.Thread.ID,
		Request:   req,
	})
}

func (b *threadChange) result() CommandDecision {
	return CommandDecision{
		Events:      b.events,
		Projection:  *b.proj,
		Effects:     b.effects,
		cancelStart: b.cancelStart,
	}
}

func findRunUserTurnItem(proj *domain.ThreadProjection, runID domain.RunID) *domain.TurnItem {
	i := slices.IndexFunc(proj.TurnItems, func(it domain.TurnItem) bool {
		return it.RunID != nil && *it.RunID == runID && it.Type == domain.TurnItemUserMessage
	})
	if i < 0 {
		return nil
	}
	found := proj.TurnItems[i]
	return &found
}

func cancelQueuedRun(b *threadChange, cmdID domain.CommandID, runID domain.RunID) error {
	target, err := queuedTarget(b.proj, cmdID, runID)
	if err != nil {
		return err
	}

	target.Status = domain.RunStatusCancelled
	target.QueuePosition = nil
	target.QueueHeld = false
	target.CompletedAt = &b.now

	if err := b.emitAt("run.updated", domain.EventRunUpdated, target, &runID, nil); err != nil {
		return err
	}
	if item := findRunUserTurnItem(b.proj, runID); item != nil {
		item.Status = domain.TurnItemStatusCancelled
		item.UpdatedAt = b.now
		if err := b.emitAt("item.updated", domain.EventTurnItemUpdated, TurnItemUpdatedPayload{Item: *item}, &runID, nil); err != nil {
			return err
		}
	}
	return nil
}

func (p CommandPolicy) DecideQueuedRunCancel(
	proj domain.ThreadProjection,
	cmd domain.QueuedRunCancelCommand,
	now time.Time,
) (CommandDecision, error) {
	if err := queueableThread(proj); err != nil {
		return CommandDecision{}, err
	}
	b := newThreadChange(proj, cmd.CommandID, now)
	if err := cancelQueuedRun(b, cmd.CommandID, cmd.RunID); err != nil {
		return CommandDecision{}, err
	}
	if err := p.maybeStartGoalContinuation(b); err != nil {
		return CommandDecision{}, err
	}
	return b.result(), nil
}

func editAttachments(original []domain.ChatAttachment, cmd domain.QueuedRunEditCommand) ([]domain.ChatAttachment, []string, error) {
	edit := cmd.AttachmentEdit
	if edit == nil {
		return slices.Concat(original, cmd.Attachments), nil, nil
	}
	ids := domain.AttachmentIDsOf(original)
	if !slices.Equal(ids, edit.OriginalIDs) {
		return nil, nil, fmt.Errorf("queued attachments changed, reopen the message")
	}
	files := make([]domain.ChatAttachment, 0, len(edit.Order))
	added := cmd.Attachments
	for _, id := range edit.Order {
		if id == domain.NewAttachmentSlot && len(added) > 0 {
			files = append(files, added[0])
			added = added[1:]
			continue
		}
		i := slices.Index(ids, id)
		if id == domain.NewAttachmentSlot || i < 0 {
			return nil, nil, fmt.Errorf("invalid queued attachment")
		}
		files = append(files, original[i])
		ids[i] = ""
	}
	if len(added) > 0 {
		return nil, nil, fmt.Errorf("missing queued attachment position")
	}
	return files, slices.DeleteFunc(ids, func(id string) bool { return id == "" }), nil
}

func (CommandPolicy) DecideQueuedRunEdit(
	proj domain.ThreadProjection,
	cmd domain.QueuedRunEditCommand,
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
	if target.OutputSchema != nil && !acceptsContext(cmd.Text) {
		return CommandDecision{}, fmt.Errorf("%w: an output request cannot be a slash command", ErrCommandRejected)
	}
	msg := findMessage(b.proj, target.UserMessageID)
	if msg == nil {
		return CommandDecision{}, policyErr(ErrCommandRejected, cmd.CommandID, proj.Thread.ID, "", "", fmt.Sprintf("queued run %s is missing user message %s", cmd.RunID, target.UserMessageID))
	}

	attachments, removed, err := editAttachments(msg.Attachments, cmd)
	if err != nil {
		return CommandDecision{}, policyErr(ErrCommandRejected, cmd.CommandID, proj.Thread.ID, "", "", err.Error())
	}
	if strings.TrimSpace(cmd.Text) == "" && len(attachments) == 0 {
		return CommandDecision{}, policyErr(ErrCommandRejected, cmd.CommandID, proj.Thread.ID, "", "", "queued run edit requires non-empty text or attachments")
	}
	if err := domain.CheckAttachmentLimits(attachments); err != nil {
		return CommandDecision{}, policyErr(ErrCommandRejected, cmd.CommandID, proj.Thread.ID, "", "", err.Error())
	}
	if len(removed) > 0 {
		b.addEffect(cmd.CommandID, domain.OutboxEffectRequest{Type: domain.EffectAttachmentCleanup, AttachmentIDs: removed})
	}
	runID := target.ID
	if cmd.ModelSelection != nil && cmd.ModelSelection.InstanceID != "" {
		target.ModelSelection = *cmd.ModelSelection
		target.ProviderInstanceID = cmd.ModelSelection.InstanceID
		if err := b.emitAt("run.updated", domain.EventRunUpdated, target, &runID, nil); err != nil {
			return CommandDecision{}, err
		}
	}

	msg.Text = cmd.Text
	msg.Attachments = attachments
	msg.UpdatedAt = now
	if err := b.emitAt("message.updated", domain.EventMessageUpdated, MessageUpdatedPayload{Message: *msg}, &runID, nil); err != nil {
		return CommandDecision{}, err
	}

	if item := findRunUserTurnItem(b.proj, runID); item != nil {
		item.Text = cmd.Text
		item.Attachments = attachments
		item.UpdatedAt = now
		if err := b.emitAt("item.updated", domain.EventTurnItemUpdated, TurnItemUpdatedPayload{Item: *item}, &runID, nil); err != nil {
			return CommandDecision{}, err
		}
	}
	return b.result(), nil
}

func (p CommandPolicy) DecideQueuedRunPromoteToSteer(
	proj domain.ThreadProjection,
	cmd domain.QueuedRunPromoteToSteerCommand,
	caps domain.ProviderCapabilities,
	now time.Time,
) (CommandDecision, error) {
	if err := queueableThread(proj); err != nil {
		return CommandDecision{}, err
	}

	b := newThreadChange(proj, cmd.CommandID, now)
	queued, err := queuedUserTarget(b.proj, cmd.CommandID, cmd.QueuedRunID)
	if err != nil {
		return CommandDecision{}, err
	}
	msg := findMessage(b.proj, queued.UserMessageID)
	if msg == nil {
		return CommandDecision{}, policyErr(ErrCommandRejected, cmd.CommandID, proj.Thread.ID, "", "", fmt.Sprintf("queued run %s is missing user message %s", cmd.QueuedRunID, queued.UserMessageID))
	}

	var target *domain.Run
	if cmd.TargetRunID != "" {
		target = findRun(b.proj, cmd.TargetRunID)
		if target == nil {
			return CommandDecision{}, fmt.Errorf("%w: %s", ErrRunNotFound, cmd.TargetRunID)
		}
		if !domain.IsRunActive(target.Status) {
			return CommandDecision{}, policyErr(ErrCommandRejected, cmd.CommandID, proj.Thread.ID, "", "", fmt.Sprintf("target run %s is %s and cannot be steered", target.ID, target.Status))
		}
	} else {
		target = p.ActiveRun(b.proj)
	}

	if err := withinPermissionCeiling(proj.Thread, queued.PermissionCeiling); err != nil {
		return CommandDecision{}, err
	}
	if target == nil {
		return p.DecideQueuedRunStart(proj, domain.QueuedRunStartCommand{BaseCommand: cmd.BaseCommand, RunID: queued.ID}, now)
	}

	if msg.IsSlashCommand() || proj.CompactsContext(*target) {
		prompts := slices.DeleteFunc(proj.QueuedPrompts(), domain.Run.IsAutomatic)
		if len(prompts) == 0 || prompts[0].ID == queued.ID {
			return b.result(), nil
		}
		return p.DecideQueuedRunReorder(proj, domain.QueuedRunReorderCommand{
			BaseCommand: cmd.BaseCommand, RunID: queued.ID, BeforeRunID: &prompts[0].ID,
		}, now)
	}
	if queued.OutputSchema != nil || queued.FreshContext {
		return CommandDecision{}, fmt.Errorf("%w: a message with outputSchema or freshContext needs a separate turn", ErrCommandRejected)
	}
	inst := proj.Thread.ProviderInstanceID
	if target.Status == domain.RunStatusWaiting {
		return CommandDecision{}, policyErr(ErrCommandRejected, cmd.CommandID, proj.Thread.ID, inst, "", fmt.Sprintf("target run %s is waiting on checkpoint capture and cannot be steered", target.ID))
	}
	if target.Status == domain.RunStatusPreparing {
		return CommandDecision{}, policyErr(ErrCommandRejected, cmd.CommandID, proj.Thread.ID, inst, "", fmt.Sprintf("target run %s is preparing its workspace and cannot be steered", target.ID))
	}
	if interruptRequested(b.proj, target.ID) {
		return CommandDecision{}, policyErr(ErrCommandRejected, cmd.CommandID, proj.Thread.ID, inst, "", fmt.Sprintf("target run %s is stopping and cannot be steered", target.ID))
	}
	restart := !caps.Turns.SupportsActiveSteering
	if restart && !caps.Turns.SteersByRestart() {
		return CommandDecision{}, policyErr(ErrCapabilityUnsupported, cmd.CommandID, proj.Thread.ID, inst, "active_steering", fmt.Sprintf("provider %s cannot steer an active run", inst))
	}
	if restart && !p.HasRunningProviderTurn(b.proj, target) {
		return CommandDecision{}, policyErr(ErrCommandRejected, cmd.CommandID, proj.Thread.ID, inst, "", fmt.Sprintf("target run %s has no running turn to interrupt yet", target.ID))
	}

	queuedID, targetID := queued.ID, target.ID
	queued.Status = domain.RunStatusCancelled
	queued.QueuePosition = nil
	queued.QueueHeld = false
	queued.CompletedAt = &now
	if err := b.emitAt("run.retired", domain.EventRunUpdated, queued, &queuedID, nil); err != nil {
		return CommandDecision{}, err
	}

	msg.RunID = &targetID
	msg.UpdatedAt = now
	if err := b.emitAt("message.updated", domain.EventMessageUpdated, MessageUpdatedPayload{Message: *msg}, &targetID, nil); err != nil {
		return CommandDecision{}, err
	}

	mid := msg.ID
	var steerItem domain.TurnItem
	if existing := findRunUserTurnItem(b.proj, queuedID); existing != nil {
		steerItem = *existing
		steerItem.RunID = &targetID
		steerItem.Status = domain.TurnItemStatusPending
		steerItem.InputIntent = domain.InputIntentSteer
		steerItem.UpdatedAt = now
	} else {
		steerItem = domain.TurnItem{
			ID:             domain.TurnItemID(deterministicPrefixedID("itm", cmd.CommandID, proj.Thread.ID, "steer.item")),
			Type:           domain.TurnItemUserMessage,
			ThreadID:       proj.Thread.ID,
			RunID:          &targetID,
			Status:         domain.TurnItemStatusPending,
			MessageID:      &mid,
			Text:           msg.Text,
			Attachments:    msg.Attachments,
			InputIntent:    domain.InputIntentSteer,
			CreatedBy:      msg.CreatedBy,
			CreationSource: msg.CreationSource,
			UpdatedAt:      now,
		}
	}
	if err := b.emitAt("item.steer", domain.EventTurnItemUpdated, TurnItemUpdatedPayload{Item: steerItem}, &targetID, nil); err != nil {
		return CommandDecision{}, err
	}

	var modelSel *domain.ModelSelection
	if queued.ModelSelection.InstanceID != "" {
		ms := queued.ModelSelection
		modelSel = &ms
	}
	if restart {
		sub, err := decideRestartAttempt(b.proj, cmd.CommandID, targetID, mid, modelSel, now)
		if err != nil {
			return CommandDecision{}, err
		}
		b.absorb(sub)
		return b.result(), nil
	}
	b.addEffect(b.cmdID, domain.OutboxEffectRequest{
		Type:           domain.EffectProviderTurnSteer,
		RunID:          &targetID,
		SourceRunID:    &queuedID,
		MessageID:      &mid,
		ModelSelection: modelSel,
	})
	return b.result(), nil
}

func (p CommandPolicy) startQueuedRun(b *threadChange, queued domain.Run) error {
	next, cmdID, now := b.proj, b.cmdID, b.now
	if p.HasPendingCheckpoint(next) {
		return policyErr(ErrCommandRejected, cmdID, next.Thread.ID, "", "", "cannot start queued run while checkpoint capture or rollback is pending")
	}
	if next.AwaitsWorktree() {
		return policyErr(ErrCommandRejected, cmdID, next.Thread.ID, "", "", "cannot start queued run before the thread's worktree exists, retry its workspace preparation first")
	}

	attemptID := domain.RunAttemptID(deterministicPrefixedID("att", cmdID, next.Thread.ID, "attempt"))
	rootNodeID := domain.NodeID(deterministicPrefixedID("nod", cmdID, next.Thread.ID, "node"))

	started := queued
	started.Ordinal = startOrdinal(next, queued)
	started.Status = domain.RunStatusStarting
	started.QueuePosition = nil
	started.QueueHeld = false
	started.RootNodeID = &rootNodeID
	started.ActiveAttemptID = &attemptID
	started.StartedAt = &now
	var ptID domain.ProviderThreadID
	if !started.FreshContext && !started.IsContinuation() {
		started.ProviderThreadID = next.Thread.ActiveProviderThreadID
	}
	if started.ProviderThreadID != nil {
		ptID = *started.ProviderThreadID
	}
	runID := started.ID
	if err := b.emitAt("run.started", domain.EventRunUpdated, started, &runID, &rootNodeID); err != nil {
		return err
	}
	if err := b.emitAt("attempt.created", domain.EventRunAttemptCreated, domain.RunAttempt{
		ID:                 attemptID,
		RunID:              runID,
		AttemptOrdinal:     1,
		RootNodeID:         rootNodeID,
		ProviderInstanceID: started.ProviderInstanceID,
		ProviderThreadID:   ptID,
		Reason:             domain.RunAttemptInitial,
		Status:             domain.RunAttemptStatusPending,
		StartedModes: &domain.StartedModes{
			RuntimeMode:     effectiveRunRuntimeMode(next.Thread.RuntimeMode, started.RuntimeMode),
			InteractionMode: effectiveRunInteractionMode(next.Thread.InteractionMode, started.InteractionMode),
		},
		StartedAt: &now,
	}, &runID, &rootNodeID); err != nil {
		return err
	}
	if err := b.emitAt("node.created", domain.EventNodeUpdated, domain.ExecutionNode{
		ID:           rootNodeID,
		ThreadID:     next.Thread.ID,
		RunID:        &runID,
		RootNodeID:   rootNodeID,
		Kind:         domain.NodeKindRootTurn,
		Status:       domain.NodeStatusPending,
		CountsForRun: true,
		StartedAt:    &now,
	}, &runID, &rootNodeID); err != nil {
		return err
	}
	if item := findRunUserTurnItem(b.proj, runID); item != nil {
		item.Status = domain.TurnItemStatusCompleted
		item.UpdatedAt = now
		if err := b.emitAt("item.started", domain.EventTurnItemUpdated, TurnItemUpdatedPayload{Item: *item}, &runID, &rootNodeID); err != nil {
			return err
		}
	}

	mid := started.UserMessageID
	b.addEffect(b.cmdID, domain.OutboxEffectRequest{
		Type:      domain.EffectProviderTurnStart,
		RunID:     &runID,
		MessageID: &mid,
	})
	return nil
}

func (CommandPolicy) DecideThreadPinSet(
	proj domain.ThreadProjection,
	cmd domain.ThreadPinSetCommand,
	now time.Time,
) (CommandDecision, error) {
	if err := liveThread(proj); err != nil {
		return CommandDecision{}, err
	}
	b := newThreadChange(proj, cmd.CommandID, now)
	payload := ThreadPinnedUpdatedPayload{Pinned: cmd.Pinned, PinnedAt: optionalEventTime(cmd.Pinned, nil, now)}
	return b.threadEvent("thread.pinned", domain.EventThreadPinnedUpdated, payload)
}

func (CommandPolicy) DecideThreadOrderSet(
	proj domain.ThreadProjection,
	cmd domain.ThreadOrderSetCommand,
	now time.Time,
) (CommandDecision, error) {
	if err := queueableThread(proj); err != nil {
		return CommandDecision{}, err
	}
	if proj.Thread.SettledAt != nil {
		return CommandDecision{}, policyErr(ErrCommandRejected, cmd.CommandID, proj.Thread.ID, "", "", "settled threads cannot be reordered")
	}
	b := newThreadChange(proj, cmd.CommandID, now)
	return b.threadEvent("thread.order", domain.EventThreadOrderUpdated, ThreadOrderUpdatedPayload{Order: cmd.Order})
}

func (CommandPolicy) DecideThreadSettleSet(
	proj domain.ThreadProjection,
	cmd domain.ThreadSettleSetCommand,
	now time.Time,
) (CommandDecision, error) {
	if err := liveThread(proj); err != nil {
		return CommandDecision{}, err
	}
	if cmd.Settled {
		if blocker := settleBlocker(&proj); blocker != "" {
			return CommandDecision{}, policyErr(ErrActiveRunInProgress, cmd.CommandID, proj.Thread.ID, "", "", "cannot settle the thread while "+blocker)
		}
	}
	b := newThreadChange(proj, cmd.CommandID, now)
	if !cmd.Settled && proj.Thread.PendingSettle {
		if err := b.emit(domain.EventThreadPendingSettleUpdated, ThreadPendingSettleUpdatedPayload{PendingSettle: false}, nil, nil); err != nil {
			return CommandDecision{}, err
		}
	}
	wasSettled := proj.Thread.SettledAt != nil
	payload := ThreadSettledUpdatedPayload{Settled: cmd.Settled, SettledAt: optionalEventTime(cmd.Settled, proj.Thread.SettledAt, now)}
	if err := b.emitAt("thread.settled", domain.EventThreadSettledUpdated, payload, nil, nil); err != nil {
		return CommandDecision{}, err
	}
	if cmd.Settled && !wasSettled {
		settledAt := now
		b.addEffect(b.cmdID, domain.OutboxEffectRequest{Type: domain.EffectProviderSessionDetach, Reason: "Thread settled"})
		b.addEffect(b.cmdID, domain.OutboxEffectRequest{Type: domain.EffectProjectSettleScripts, SettledAt: &settledAt})
	}
	return b.result(), nil
}

func settleBlocker(proj *domain.ThreadProjection) string {
	if busy := busyReason(proj); busy != "" {
		return busy
	}
	if proj.Thread.Goal.IsActive() {
		return "a goal is active"
	}
	if slices.ContainsFunc(proj.Runs, isQueued) {
		return "queued messages are waiting"
	}
	if slices.ContainsFunc(proj.RuntimeRequests, func(req domain.RuntimeRequest) bool { return req.Status == domain.RuntimeRequestPending }) {
		return "a request is waiting for a response"
	}
	if slices.ContainsFunc(proj.Thread.BackgroundWaits, func(wait domain.BackgroundWaitTask) bool { return wait.Awaited }) {
		return "background work is awaited"
	}
	return ""
}

func (CommandPolicy) DecideThreadReadMark(
	proj domain.ThreadProjection,
	cmd domain.ThreadReadMarkCommand,
	now time.Time,
) (CommandDecision, error) {
	if err := liveThread(proj); err != nil {
		return CommandDecision{}, err
	}
	b := newThreadChange(proj, cmd.CommandID, now)
	return b.threadEvent("thread.read", domain.EventThreadReadMarked, ThreadReadMarkedPayload{ReadAt: now})
}

func (b *threadChange) threadEvent(slot string, typ domain.EventType, payload any) (CommandDecision, error) {
	if err := b.emitAt(slot, typ, payload, nil, nil); err != nil {
		return CommandDecision{}, err
	}
	return b.result(), nil
}

func (c *threadChange) emitItem(item domain.TurnItem) error {
	return c.emit(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{Item: item}, item.RunID, item.NodeID)
}

func (c *threadChange) emitMessage(msg domain.ConversationMessage, appendDelta bool) error {
	return c.emit(domain.EventMessageUpdated, MessageUpdatedPayload{Message: msg, AppendDelta: appendDelta}, msg.RunID, msg.NodeID)
}
