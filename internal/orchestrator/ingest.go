package orchestrator

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

func (e *Runtime) IngestProviderEvent(ctx context.Context, ev provider.ProviderEvent) error {
	return e.ingestProviderEvents(ctx, []provider.ProviderEvent{ev})
}

func (e *Runtime) ingestProviderEvents(ctx context.Context, events []provider.ProviderEvent) error {
	if len(events) == 0 {
		return nil
	}
	threadID := events[0].ThreadID
	if threadID == "" {
		var quotas []domain.RateLimitSnapshot
		for _, ev := range events {
			if ev.Type == provider.EventRateLimitsUpdated && ev.RateLimitSnapshot != nil && ev.RateLimitSnapshot.ProviderInstanceID != "" {
				snap := *ev.RateLimitSnapshot
				snap.Driver = cmp.Or(snap.Driver, ev.Driver)
				if snap.UpdatedAt.IsZero() {
					snap.UpdatedAt = cmp.Or(ev.Timestamp, e.now())
				}
				quotas = append(quotas, snap)
			}
		}
		if len(quotas) == 0 {
			return nil
		}
		_, err := e.sink.Commit(ctx, CommitInput{ProviderQuotas: quotas})
		return err
	}
	var (
		bgCandidate  *backgroundCompactionCandidate
		invalidateBG bool
	)
	defer func() {
		if invalidateBG && e.invalidateCompaction != nil {
			e.invalidateCompaction(threadID)
		}
		if bgCandidate != nil && e.bgCompaction != nil {
			e.bgCompaction.MaybeStart(*bgCandidate)
		}
	}()
	defer e.lockThread(threadID)()

	proj, ok := e.takeCachedProjection(threadID)
	if !ok {
		var err error
		proj, ok, err = e.getProjection(ctx, threadID)
		if err != nil || !ok {
			return err
		}
	}
	if proj.Thread.DeletedAt != nil {
		return nil
	}

	change := &threadChange{cmdID: domain.NewCommandID(), proj: &proj}
	terminalOrExit := false
	var (
		liveUsageTokens int
		liveUsagePTID   *domain.ProviderThreadID
		coalescer       deltaCoalescer
	)
	for _, ev := range events {
		if ev.Type == provider.EventTurnTerminal || ev.Type == provider.EventSessionExited {
			terminalOrExit = true
		}
		if tokens, ptID := liveEventTokenUsage(ev); tokens >= liveUsageTokens && tokens > 0 {
			liveUsageTokens = tokens
			liveUsagePTID = ptID
		}
		now := ev.Timestamp
		if now.IsZero() {
			now = e.now()
		}
		if coalescer.tryAdd(ev, now) {
			continue
		}
		if err := coalescer.flush(ctx, e, change); err != nil {
			return err
		}
		if coalescer.start(ev, now) {
			continue
		}
		change.now, change.driver = now, ev.Driver
		if err := e.applyProviderEvent(ctx, change, ev); err != nil {
			return err
		}
	}
	if err := coalescer.flush(ctx, e, change); err != nil {
		return err
	}
	if len(change.events) == 0 && len(change.effects) == 0 && len(change.usageRecords) == 0 && len(change.providerQuotas) == 0 {
		if !terminalOrExit && e.shouldCacheStreamingProjection(change.proj) {
			e.putCachedProjection(threadID, *change.proj)
		}
		return nil
	}
	var input CommitInput
	input.include(change)
	if _, err := e.sink.Commit(ctx, input); err != nil {
		return err
	}
	invalidateBG = change.invalidateCompaction
	if !terminalOrExit && !invalidateBG && liveUsageTokens > 0 && e.bgCompaction != nil {
		if cand, ok := e.bgCompaction.candidateForUsage(change.proj, liveUsageTokens, liveUsagePTID); ok {
			bgCandidate = &cand
		}
	}
	if !terminalOrExit && e.shouldCacheStreamingProjection(change.proj) {
		e.putCachedProjection(threadID, *change.proj)
	}
	return nil
}

func liveEventTokenUsage(ev provider.ProviderEvent) (int, *domain.ProviderThreadID) {
	switch ev.Type {
	case provider.EventTurnUpdated:
		if ev.ProviderTurn == nil || ev.ProviderTurn.TokenUsage == nil {
			return 0, nil
		}
		tokens := ev.ProviderTurn.TokenUsage.UsedTokens
		if tokens <= 0 {
			tokens = ev.ProviderTurn.TokenUsage.InputTokens + ev.ProviderTurn.TokenUsage.OutputTokens
		}
		ptID := ev.ProviderThreadID
		if ptID == nil && ev.ProviderTurn.ProviderThreadID != "" {
			id := ev.ProviderTurn.ProviderThreadID
			ptID = &id
		}
		return tokens, ptID
	case provider.EventTokenUsageUpdated:
		if ev.TokenUsage == nil {
			return 0, nil
		}
		tokens := ev.TokenUsage.UsedTokens
		if tokens <= 0 {
			tokens = ev.TokenUsage.InputTokens + ev.TokenUsage.OutputTokens
		}
		return tokens, ev.ProviderThreadID
	default:
		return 0, nil
	}
}

func (e *Runtime) shouldCacheStreamingProjection(proj *domain.ThreadProjection) bool {
	return proj.Thread.DeletedAt == nil && e.policy.ActiveRun(proj) != nil
}

type deltaCoalescer struct {
	count int
	base  provider.ProviderEvent
	now   time.Time
	buf   strings.Builder
}

func canCoalesceDelta(ev provider.ProviderEvent) bool {
	switch ev.Type {
	case provider.EventTextDelta:
		return ev.MessageID != nil && *ev.MessageID != ""
	case provider.EventReasoningDelta, provider.EventCommandOutputDelta:
		return ev.ItemID != nil && *ev.ItemID != ""
	default:
		return false
	}
}

func sameOptID[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func (c *deltaCoalescer) matches(ev provider.ProviderEvent) bool {
	return c.base.Type == ev.Type &&
		c.base.ThreadID == ev.ThreadID &&
		c.base.Driver == ev.Driver &&
		sameOptID(c.base.RunID, ev.RunID) &&
		sameOptID(c.base.ProviderThreadID, ev.ProviderThreadID) &&
		sameOptID(c.base.ProviderTurnID, ev.ProviderTurnID) &&
		sameOptID(c.base.MessageID, ev.MessageID) &&
		sameOptID(c.base.ItemID, ev.ItemID)
}

func (c *deltaCoalescer) start(ev provider.ProviderEvent, now time.Time) bool {
	if !canCoalesceDelta(ev) {
		return false
	}
	c.count = 1
	c.base = ev
	c.now = now
	return true
}

func (c *deltaCoalescer) tryAdd(ev provider.ProviderEvent, now time.Time) bool {
	if c.count == 0 || !canCoalesceDelta(ev) || !c.matches(ev) {
		return false
	}
	if c.count == 1 {
		c.buf.Reset()
		c.buf.WriteString(c.base.Delta)
	}
	c.buf.WriteString(ev.Delta)
	c.now = now
	c.count++
	return true
}

func (c *deltaCoalescer) flush(ctx context.Context, e *Runtime, change *threadChange) error {
	if c.count == 0 {
		return nil
	}
	ev := c.base
	if c.count > 1 {
		ev.Delta = c.buf.String()
		c.buf.Reset()
	}
	now := c.now
	c.count = 0
	change.now, change.driver = now, ev.Driver
	return e.applyProviderEvent(ctx, change, ev)
}

func (e *Runtime) applyProviderEvent(ctx context.Context, change *threadChange, ev provider.ProviderEvent) error {
	switch ev.Type {
	case provider.EventSessionUpdated:
		if ev.ProviderSession == nil {
			return nil
		}
		return change.emit(domain.EventProviderSessionUpdated, *ev.ProviderSession, ev.RunID, nil)

	case provider.EventThreadUpdated:
		if ev.ProviderThread == nil {
			return nil
		}
		return change.emit(domain.EventProviderThreadUpdated, *ev.ProviderThread, ev.RunID, nil)

	case provider.EventTurnStarted:
		return ingestTurnStarted(change, ev)

	case provider.EventTurnUpdated:
		if ev.ProviderTurn == nil {
			return nil
		}
		return change.emit(domain.EventProviderTurnUpdated, *ev.ProviderTurn, ev.RunID, &ev.ProviderTurn.NodeID)

	case provider.EventTextDelta:
		return ingestTextDelta(change, ev)

	case provider.EventReasoningDelta:
		itemID := domain.NewTurnItemID()
		if ev.ItemID != nil && *ev.ItemID != "" {
			itemID = *ev.ItemID
		}
		return change.emit(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{
			Item: domain.TurnItem{
				ID:               itemID,
				Type:             domain.TurnItemReasoning,
				ThreadID:         ev.ThreadID,
				RunID:            ev.RunID,
				ProviderThreadID: ev.ProviderThreadID,
				ProviderTurnID:   ev.ProviderTurnID,
				Status:           domain.TurnItemStatusRunning,
				Text:             ev.Delta,
				Streaming:        true,
				UpdatedAt:        change.now,
			},
			AppendTextDelta: true,
		}, ev.RunID, nil)

	case provider.EventCommandOutputDelta:
		if ev.ItemID == nil || *ev.ItemID == "" {
			return nil
		}
		return change.emit(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{
			Item: domain.TurnItem{
				ID:               *ev.ItemID,
				Type:             domain.TurnItemCommandExecution,
				ThreadID:         ev.ThreadID,
				RunID:            ev.RunID,
				ProviderThreadID: ev.ProviderThreadID,
				ProviderTurnID:   ev.ProviderTurnID,
				Status:           domain.TurnItemStatusRunning,
				Output:           ev.Delta,
				UpdatedAt:        change.now,
			},
			AppendOutputDelta: true,
		}, ev.RunID, nil)

	case provider.EventMessageUpdated:
		return ingestMessageUpdated(change, ev)

	case provider.EventTurnItemUpdated:
		if ev.TurnItem == nil {
			return nil
		}
		item := *ev.TurnItem
		item.ThreadID = cmp.Or(item.ThreadID, ev.ThreadID)
		prev := findByID(change.proj.TurnItems, item.ID, func(it domain.TurnItem) domain.TurnItemID { return it.ID })
		if err := change.emit(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{Item: item}, ev.RunID, item.NodeID); err != nil {
			return err
		}
		if isToolTurnItem(item.Type) {
			itemID := item.ID
			if prev == nil && !isTerminalTurnItemStatus(item.Status) && e.hasHooksForEvent(ctx, change.proj, domain.HookEventPreToolUse) {
				change.addEffect(domain.CommandID(fmt.Sprintf("cmd_hook_pre_%s", itemID)), domain.OutboxEffectRequest{
					Type:       domain.EffectLifecycleHookRun,
					HookEvent:  domain.HookEventPreToolUse,
					RunID:      cmp.Or(item.RunID, ev.RunID),
					TurnItemID: &itemID,
				})
			}
			if isTerminalTurnItemStatus(item.Status) && (prev == nil || !isTerminalTurnItemStatus(prev.Status)) && e.hasHooksForEvent(ctx, change.proj, domain.HookEventPostToolUse) {
				change.addEffect(domain.CommandID(fmt.Sprintf("cmd_hook_post_%s", itemID)), domain.OutboxEffectRequest{
					Type:       domain.EffectLifecycleHookRun,
					HookEvent:  domain.HookEventPostToolUse,
					RunID:      cmp.Or(item.RunID, ev.RunID),
					TurnItemID: &itemID,
				})
			}
		}
		return nil

	case provider.EventRuntimeRequestUpdate:
		return e.ingestRuntimeRequestUpdate(ctx, change, ev)

	case provider.EventPlanUpdated:
		return ingestPlanUpdated(change, ev)

	case provider.EventContinuationRequested:
		return e.policy.requestContinuation(change, ev.ProviderSessionID)

	case provider.EventSubagentUpdated:
		if ev.Subagent == nil {
			return nil
		}
		return recordNativeSubagent(change, *ev.Subagent)

	case provider.EventNodeUpdated:
		if ev.Node == nil {
			return nil
		}
		node := *ev.Node
		node.ThreadID = cmp.Or(node.ThreadID, ev.ThreadID)
		return change.emit(domain.EventNodeUpdated, node, node.RunID, &node.ID)

	case provider.EventSteerUpdated:
		return ingestSteerUpdated(change, ev)

	case provider.EventTokenUsageUpdated:
		return ingestTokenUsageUpdated(change, ev)

	case provider.EventRateLimitsUpdated:
		return ingestRateLimitsUpdated(change, ev)

	case provider.EventTurnTerminal:
		return e.ingestTurnTerminal(ctx, change, ev)

	case provider.EventBackgroundTasksEnded:
		return endBackgroundWaits(change, ev.ProviderSessionID, ev.EndedTaskIDs)

	case provider.EventSessionExited:
		return e.ingestSessionExited(change, ev)

	default:
		return nil
	}
}

func ingestTurnStarted(change *threadChange, ev provider.ProviderEvent) error {
	if ev.ProviderTurn != nil {
		if err := change.emit(domain.EventProviderTurnUpdated, *ev.ProviderTurn, ev.RunID, &ev.ProviderTurn.NodeID); err != nil {
			return err
		}
	}
	if ev.RunID != nil {
		if run := findRun(change.proj, *ev.RunID); run != nil && !domain.IsRunTerminal(run.Status) {
			run.Status = domain.RunStatusRunning
			run.StartedAt = cmp.Or(run.StartedAt, &change.now)
			if ev.ProviderThreadID != nil {
				run.ProviderThreadID = ev.ProviderThreadID
			}
			if err := change.emit(domain.EventRunUpdated, *run, &run.ID, run.RootNodeID); err != nil {
				return err
			}
			if run.ActiveAttemptID != nil {
				if att := findByID(change.proj.Attempts, *run.ActiveAttemptID, func(a domain.RunAttempt) domain.RunAttemptID { return a.ID }); att != nil {
					att.Status = domain.RunAttemptStatusRunning
					if ev.ProviderTurnID != nil {
						att.ProviderTurnID = ev.ProviderTurnID
					}
					if err := change.emit(domain.EventRunAttemptUpdated, *att, &run.ID, &att.RootNodeID); err != nil {
						return err
					}
				}
			}
			if run.RootNodeID != nil {
				if node := findByID(change.proj.Nodes, *run.RootNodeID, func(n domain.ExecutionNode) domain.NodeID { return n.ID }); node != nil {
					node.Status = domain.NodeStatusRunning
					node.ProviderTurnID = ev.ProviderTurnID
					if err := change.emit(domain.EventNodeUpdated, *node, &run.ID, &node.ID); err != nil {
						return err
					}
				}
			}
		}
	}
	if ev.ProviderThreadID != nil {
		if pt := findProviderThread(change.proj, *ev.ProviderThreadID); pt != nil {
			pt.Status = domain.ProviderThreadActive
			pt.UpdatedAt = change.now
			if err := change.emit(domain.EventProviderThreadUpdated, *pt, ev.RunID, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

func ingestTextDelta(change *threadChange, ev provider.ProviderEvent) error {
	msgID := domain.NewMessageID()
	if ev.MessageID != nil && *ev.MessageID != "" {
		msgID = *ev.MessageID
	}
	msg := domain.ConversationMessage{
		ID:             msgID,
		ThreadID:       ev.ThreadID,
		RunID:          ev.RunID,
		Role:           domain.MessageRoleAssistant,
		Text:           ev.Delta,
		Streaming:      true,
		CreatedBy:      domain.ActorAgent,
		CreationSource: domain.CreationSourceProvider,
		CreatedAt:      change.now,
		UpdatedAt:      change.now,
	}
	if err := change.emitMessage(msg, true); err != nil {
		return err
	}
	itemID := domain.AssistantMessageItemID(msgID)
	if ev.ItemID != nil && *ev.ItemID != "" {
		itemID = *ev.ItemID
	}
	item := assistantMessageItem(itemID, msg, ev, change.now)
	return change.emit(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{Item: item, AppendTextDelta: true}, ev.RunID, nil)
}

func ingestMessageUpdated(change *threadChange, ev provider.ProviderEvent) error {
	if ev.Message == nil {
		return nil
	}
	msg := *ev.Message
	msg.ThreadID = cmp.Or(msg.ThreadID, ev.ThreadID)
	if err := change.emit(domain.EventMessageUpdated, MessageUpdatedPayload{Message: msg}, ev.RunID, msg.NodeID); err != nil {
		return err
	}
	if msg.Role != domain.MessageRoleAssistant {
		return nil
	}
	item := assistantMessageItem(domain.AssistantMessageItemID(msg.ID), msg, ev, change.now)
	return change.emit(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{Item: item}, ev.RunID, msg.NodeID)
}

func assistantMessageItem(id domain.TurnItemID, msg domain.ConversationMessage, ev provider.ProviderEvent, now time.Time) domain.TurnItem {
	mid := msg.ID
	status := domain.TurnItemStatusCompleted
	var completedAt *time.Time
	if msg.Streaming {
		status = domain.TurnItemStatusRunning
	} else {
		completedAt = &now
	}
	return domain.TurnItem{
		ID:               id,
		Type:             domain.TurnItemAssistantMessage,
		ThreadID:         ev.ThreadID,
		RunID:            ev.RunID,
		ProviderThreadID: ev.ProviderThreadID,
		ProviderTurnID:   ev.ProviderTurnID,
		Status:           status,
		MessageID:        &mid,
		Text:             msg.Text,
		Streaming:        msg.Streaming,
		CreatedBy:        msg.CreatedBy,
		CreationSource:   msg.CreationSource,
		CompletedAt:      completedAt,
		UpdatedAt:        now,
	}
}

func (e *Runtime) ingestRuntimeRequestUpdate(ctx context.Context, change *threadChange, ev provider.ProviderEvent) error {
	if ev.RuntimeRequest == nil {
		return nil
	}
	req := *ev.RuntimeRequest
	req.ThreadID = cmp.Or(req.ThreadID, ev.ThreadID)
	prev := findByID(change.proj.RuntimeRequests, req.ID, func(r domain.RuntimeRequest) domain.RuntimeRequestID { return r.ID })
	if prev != nil {
		if len(req.Attachments) == 0 && len(prev.Attachments) > 0 {
			req.Attachments = prev.Attachments
		}
		if len(req.AnswerAttachments) == 0 && len(prev.AnswerAttachments) > 0 {
			req.AnswerAttachments = prev.AnswerAttachments
		}
	}

	var notice *domain.TurnItem
	alreadyResolved := prev != nil && prev.Status != domain.RuntimeRequestPending
	if req.Status == domain.RuntimeRequestPending && !alreadyResolved && e.permissionRules != nil {
		if rules, workspaceRoot, err := e.permissionRules.ResolvePermissionRules(ctx, change.proj.Thread.ProjectID); err == nil && len(rules) > 0 {
			if evalRes, matched := evaluateRuntimeRequestRules(change, req, rules, workspaceRoot); matched {
				switch evalRes.Action {
				case domain.PermissionRuleAllow:
					if !isPermissionRequestKind(req.Kind) || !e.hasHooksForEvent(ctx, change.proj, domain.HookEventPermissionRequest) {
						decision := domain.ApprovalAccept
						req.Status = domain.RuntimeRequestResolved
						req.Decision = &decision
						req.ResolvedAt = &change.now
						rid := req.ID
						change.addEffect(change.cmdID, domain.OutboxEffectRequest{
							Type:      domain.EffectRuntimeRequestRespond,
							RequestID: &rid,
							Decision:  &decision,
						})
						n := permissionRuleNotice(change, req, "info", fmt.Sprintf("Auto-allowed by permission rule %q (%s)", evalRes.Rule.Rule.DisplayName(), evalRes.Rule.Tier))
						notice = &n
					}
				case domain.PermissionRuleDeny:
					decision := domain.ApprovalDecline
					reason := fmt.Sprintf("Blocked by permission rule %q (%s)", evalRes.Rule.Rule.DisplayName(), evalRes.Rule.Tier)
					req.Status = domain.RuntimeRequestResolved
					req.Decision = &decision
					req.Feedback = reason
					req.ResolvedAt = &change.now
					rid := req.ID
					change.addEffect(change.cmdID, domain.OutboxEffectRequest{
						Type:      domain.EffectRuntimeRequestRespond,
						RequestID: &rid,
						Decision:  &decision,
						Feedback:  reason,
					})
					n := permissionRuleNotice(change, req, "warning", reason)
					notice = &n
				}
			}
		}
	}
	if err := change.emit(domain.EventRuntimeRequestUpdated, req, req.RunID, &req.NodeID); err != nil {
		return err
	}
	itemType := domain.TurnItemApprovalRequest
	if req.Kind == domain.RequestKindUserInput {
		itemType = domain.TurnItemUserInputRequest
	}
	status := domain.TurnItemStatusWaiting
	switch req.Status {
	case domain.RuntimeRequestResolved:
		status = domain.TurnItemStatusCompleted
	case domain.RuntimeRequestCancelled, domain.RuntimeRequestExpired:
		status = domain.TurnItemStatusCancelled
	}
	rid := req.ID
	if err := change.emitItem(domain.TurnItem{
		ID:                domain.TurnItemID("reqitem_" + string(req.ID)),
		Type:              itemType,
		ThreadID:          ev.ThreadID,
		RunID:             req.RunID,
		NodeID:            &req.NodeID,
		ProviderThreadID:  ev.ProviderThreadID,
		ProviderTurnID:    req.ProviderTurnID,
		Status:            status,
		RequestID:         &rid,
		RequestKind:       req.Kind,
		Prompt:            req.Prompt,
		Reason:            req.Reason,
		Options:           req.Options,
		Questions:         req.Questions,
		Answers:           req.Answers,
		Attachments:       req.Attachments,
		AnswerAttachments: req.AnswerAttachments,
		CompletedAt:       req.ResolvedAt,
		UpdatedAt:         change.now,
	}); err != nil {
		return err
	}
	if notice != nil {
		if err := change.emitItem(*notice); err != nil {
			return err
		}
	}
	if req.Status == domain.RuntimeRequestPending && isPermissionRequestKind(req.Kind) &&
		(prev == nil || prev.Status != domain.RuntimeRequestPending) &&
		e.hasHooksForEvent(ctx, change.proj, domain.HookEventPermissionRequest) {
		change.addEffect(domain.CommandID(fmt.Sprintf("cmd_hook_perm_%s", rid)), domain.OutboxEffectRequest{
			Type:      domain.EffectLifecycleHookRun,
			HookEvent: domain.HookEventPermissionRequest,
			RunID:     req.RunID,
			RequestID: &rid,
		})
	}
	if req.Status != domain.RuntimeRequestPending {
		return e.policy.maybeStartGoalContinuation(change)
	}
	return nil
}

func ingestPlanUpdated(change *threadChange, ev provider.ProviderEvent) error {
	if ev.Plan == nil {
		return nil
	}
	plan := *ev.Plan
	plan.ThreadID = cmp.Or(plan.ThreadID, ev.ThreadID)
	if err := change.emit(domain.EventPlanUpdated, plan, plan.RunID, &plan.NodeID); err != nil {
		return err
	}
	itemType := domain.TurnItemProposedPlan
	if plan.Kind == domain.PlanKindTodoList {
		itemType = domain.TurnItemTodoList
	}
	pid := plan.ID
	return change.emitItem(domain.TurnItem{
		ID:               domain.TurnItemID("planitem_" + string(plan.ID)),
		Type:             itemType,
		ThreadID:         ev.ThreadID,
		RunID:            plan.RunID,
		NodeID:           &plan.NodeID,
		ProviderThreadID: ev.ProviderThreadID,
		ProviderTurnID:   ev.ProviderTurnID,
		Status:           domain.TurnItemStatusCompleted,
		PlanID:           &pid,
		Markdown:         plan.Markdown,
		Steps:            plan.Steps,
		Explanation:      plan.Explanation,
		UpdatedAt:        change.now,
	})
}

func ingestSteerUpdated(change *threadChange, ev provider.ProviderEvent) error {
	if ev.MessageID == nil {
		return nil
	}
	i := slices.IndexFunc(change.proj.TurnItems, func(it domain.TurnItem) bool {
		return it.MessageID != nil && *it.MessageID == *ev.MessageID
	})
	if i < 0 {
		return nil
	}
	upd := change.proj.TurnItems[i]
	switch ev.SteerStatus {
	case "completed":
		upd.Status = domain.TurnItemStatusCompleted
		upd.CompletedAt = &change.now
	case "cancelled":
		upd.Status = domain.TurnItemStatusCancelled
		upd.CompletedAt = &change.now
	default:
		upd.Status = domain.TurnItemStatusPending
	}
	upd.UpdatedAt = change.now
	return change.emitItem(upd)
}

func ingestTokenUsageUpdated(change *threadChange, ev provider.ProviderEvent) error {
	if ev.TokenUsage == nil {
		return nil
	}
	u := *ev.TokenUsage
	model := change.proj.Thread.ModelSelection.Model
	if ev.ProviderTurnID != nil {
		if turn := findByID(change.proj.ProviderTurns, *ev.ProviderTurnID, func(t domain.ProviderTurn) domain.ProviderTurnID { return t.ID }); turn != nil {
			turn.TokenUsage = &u
			model = cmp.Or(turn.Model, model)
			if err := change.emit(domain.EventProviderTurnUpdated, *turn, ev.RunID, &turn.NodeID); err != nil {
				return err
			}
		}
	}
	if ev.ProviderThreadID != nil {
		if pth := findProviderThread(change.proj, *ev.ProviderThreadID); pth != nil {
			pth.ContextUsage = &u
			pth.UpdatedAt = change.now
			if err := change.emit(domain.EventProviderThreadUpdated, *pth, ev.RunID, nil); err != nil {
				return err
			}
		}
	}
	recordID := change.id("usg")
	if ev.ProviderTurnID != nil && *ev.ProviderTurnID != "" {
		recordID = "turn_" + string(*ev.ProviderTurnID)
	}
	totalTokens := u.UsedTokens
	if totalTokens <= 0 {
		totalTokens = u.InputTokens + u.OutputTokens
	}
	recordedAt := cmp.Or(u.UpdatedAt, change.now).UTC()
	change.usageRecords = append(change.usageRecords, domain.UsageRecord{
		ID:                    recordID,
		ProviderInstanceID:    change.proj.Thread.ProviderInstanceID,
		Driver:                cmp.Or(ev.Driver, change.driver),
		Model:                 model,
		ProjectID:             change.proj.Thread.ProjectID,
		ThreadID:              change.proj.Thread.ID,
		RunID:                 ev.RunID,
		ProviderTurnID:        ev.ProviderTurnID,
		InputTokens:           u.InputTokens,
		CachedInputTokens:     u.CachedInputTokens,
		OutputTokens:          u.OutputTokens,
		ReasoningOutputTokens: u.ReasoningOutputTokens,
		TotalTokens:           totalTokens,
		ReportedCostUSD:       u.TotalCostUSD,
		RecordedAt:            recordedAt,
	})
	return nil
}

func ingestRateLimitsUpdated(change *threadChange, ev provider.ProviderEvent) error {
	if ev.RateLimitSnapshot == nil {
		return nil
	}
	snap := *ev.RateLimitSnapshot
	snap.ProviderInstanceID = cmp.Or(snap.ProviderInstanceID, change.proj.Thread.ProviderInstanceID)
	snap.Driver = cmp.Or(snap.Driver, ev.Driver, change.driver)
	if snap.ProviderInstanceID == "" {
		return nil
	}
	if snap.UpdatedAt.IsZero() {
		snap.UpdatedAt = change.now
	}
	change.providerQuotas = append(change.providerQuotas, snap)
	return nil
}

func (e *Runtime) ingestTurnTerminal(ctx context.Context, change *threadChange, ev provider.ProviderEvent) error {
	targetRun := e.runsService.resolveTargetRun(change.proj, ev.RunID)
	if ev.ProviderTurn != nil {
		if err := change.emit(domain.EventProviderTurnUpdated, *ev.ProviderTurn, ev.RunID, &ev.ProviderTurn.NodeID); err != nil {
			return err
		}
		if targetRun != nil && isSupersededTurn(*targetRun, *ev.ProviderTurn) {
			return nil
		}
	}
	if ev.ProviderThreadID != nil {
		if pth := findProviderThread(change.proj, *ev.ProviderThreadID); pth != nil {
			switch {
			case lostConversation(ev.Failure):
				pth.Status = domain.ProviderThreadClosed
			case ev.ThreadDisposition == provider.ThreadDispositionBroken:
				pth.Status = domain.ProviderThreadError
			default:
				pth.Status = domain.ProviderThreadIdle
			}
			pth.UpdatedAt = change.now
			if err := change.emit(domain.EventProviderThreadUpdated, *pth, ev.RunID, nil); err != nil {
				return err
			}
		}
	}
	if targetRun == nil || domain.IsRunTerminal(targetRun.Status) || targetRun.Status == domain.RunStatusWaiting {
		return nil
	}

	termStatus := cmp.Or(ev.TerminalStatus, domain.RunStatusCompleted)
	rid := targetRun.ID
	instanceID := cmp.Or(targetRun.ModelSelection.InstanceID, targetRun.ProviderInstanceID, change.proj.Thread.ProviderInstanceID)
	recordPacerTerminal := func() {
		if e.pacer == nil {
			return
		}
		if termStatus == domain.RunStatusCompleted {
			e.pacer.RecordRunCompleted(instanceID, rid, true, change.now)
			return
		}
		if sig, ok := classifyProviderFailure(ev.Failure, change.now); ok {
			e.pacer.RecordPressure(instanceID, sig, change.now)
		}
		e.pacer.RecordRunCompleted(instanceID, rid, false, change.now)
	}
	if termStatus == domain.RunStatusCompleted && e.hasHooksForEvent(ctx, change.proj, domain.HookEventStop) {
		if _, err := settleWork(change, workSettlement{status: termStatus, reason: ev.Reason, covers: onlyRun(rid)}); err != nil {
			return err
		}
		updRun := *findRun(change.proj, rid)
		updRun.Status = domain.RunStatusWaiting
		if err := change.emit(domain.EventRunUpdated, updRun, &updRun.ID, updRun.RootNodeID); err != nil {
			return err
		}
		change.addEffect(domain.CommandID(fmt.Sprintf("cmd_hook_stop_%s", rid)), domain.OutboxEffectRequest{
			Type:                   domain.EffectLifecycleHookRun,
			HookEvent:              domain.HookEventStop,
			RunID:                  &rid,
			Reason:                 ev.Reason,
			HookContinueCheckpoint: !e.disableCheckpoints && e.checkpoints != nil,
		})
		recordPacerTerminal()
		return nil
	}
	if termStatus == domain.RunStatusCompleted && !e.disableCheckpoints && e.checkpoints != nil {
		if _, err := settleWork(change, workSettlement{status: termStatus, reason: ev.Reason, covers: onlyRun(rid)}); err != nil {
			return err
		}
		updRun := *findRun(change.proj, rid)
		updRun.Status = domain.RunStatusWaiting
		if err := change.emit(domain.EventRunUpdated, updRun, &updRun.ID, updRun.RootNodeID); err != nil {
			return err
		}
		change.addEffect(domain.CommandID(fmt.Sprintf("cmd_cp_after_%s", rid)), domain.OutboxEffectRequest{
			Type:  domain.EffectCheckpointCapture,
			RunID: &rid,
		})
		recordPacerTerminal()
		return nil
	}

	if termStatus == domain.RunStatusFailed &&
		provider.IsContextOverflowFailure(ev.Failure) &&
		!targetRun.IsScheduledSession() &&
		!change.proj.CompactsContext(*targetRun) &&
		countAttemptsForRun(change.proj, rid) <= 1 &&
		!runConsumedRollover(change.proj, rid) {
		if err := restoreMergeBacks(change, []domain.RunID{rid}); err != nil {
			return err
		}
		if err := e.transfersService.rebuildConversation(change, targetRun.ProviderInstanceID, historyWithout(*change.proj, rid)); err != nil {
			return err
		}
		e.pacer.ReleaseRun(rid)
		return scheduleOverflowRetry(change, *targetRun)
	}

	reason := ev.Reason
	if providerStoppedTurn(change.proj, rid, ev) {
		reason = domain.RunStoppedByProviderReason
		if err := change.emitItem(domain.TurnItem{
			ID:          domain.TurnItemID(change.id("itm")),
			Type:        domain.TurnItemSystemNotice,
			ThreadID:    change.proj.Thread.ID,
			RunID:       &rid,
			NodeID:      targetRun.RootNodeID,
			Status:      domain.TurnItemStatusCompleted,
			Text:        reason,
			NoticeLevel: "warning",
			CreatedBy:   domain.ActorSystem,
			CompletedAt: &change.now,
			UpdatedAt:   change.now,
		}); err != nil {
			return err
		}
	}
	if err := e.policy.concludeRun(change, rid, runOutcome{status: termStatus, reason: reason, failure: ev.Failure}); err != nil {
		return err
	}
	recordPacerTerminal()
	if lostConversation(ev.Failure) {
		if err := restoreMergeBacks(change, []domain.RunID{rid}); err != nil {
			return err
		}
		return e.transfersService.rebuildConversation(change, change.proj.Thread.ProviderInstanceID, historyWithout(*change.proj, rid))
	}
	return nil
}

func providerStoppedTurn(proj *domain.ThreadProjection, runID domain.RunID, ev provider.ProviderEvent) bool {
	if ev.TerminalStatus != domain.RunStatusCancelled || ev.ThreadDisposition == provider.ThreadDispositionBroken || interruptRequested(proj, runID) {
		return false
	}
	return !slices.ContainsFunc(proj.RuntimeRequests, func(req domain.RuntimeRequest) bool {
		sameTurn := ev.ProviderTurnID == nil || req.ProviderTurnID == nil || *req.ProviderTurnID == *ev.ProviderTurnID
		refused := req.Decision == nil || *req.Decision == domain.ApprovalDecline || *req.Decision == domain.ApprovalCancel
		return req.RunID != nil && *req.RunID == runID && sameTurn && req.Answers == nil && refused
	})
}

func runConsumedRollover(proj *domain.ThreadProjection, runID domain.RunID) bool {
	return slices.ContainsFunc(proj.ContextTransfers, func(transfer domain.ContextTransfer) bool {
		return transfer.Type == domain.ContextTransferProviderHandoff &&
			transfer.TargetRunID != nil && *transfer.TargetRunID == runID &&
			transfer.CreatedBy == domain.ActorSystem
	})
}

func scheduleOverflowRetry(change *threadChange, run domain.Run) error {
	if _, _, err := supersedeAttemptForRecovery(change, run); err != nil {
		return err
	}
	rid := run.ID
	change.addEffect(domain.CommandID(fmt.Sprintf("cmd_overflow_retry_%s", rid)), domain.OutboxEffectRequest{
		Type:  domain.EffectProviderTurnStart,
		RunID: &rid,
	})
	return nil
}

func supersedeAttemptForRecovery(change *threadChange, run domain.Run) (domain.RunAttemptID, domain.NodeID, error) {
	rid := run.ID
	var prevOrdinal int
	if run.ActiveAttemptID != nil {
		if prev := findByID(change.proj.Attempts, *run.ActiveAttemptID, func(a domain.RunAttempt) domain.RunAttemptID { return a.ID }); prev != nil {
			prevOrdinal = prev.AttemptOrdinal
			superseded := *prev
			superseded.Status = domain.RunAttemptStatusSuperseded
			superseded.CompletedAt = &change.now
			if err := change.emit(domain.EventRunAttemptUpdated, superseded, &rid, nil); err != nil {
				return "", "", err
			}
		}
	}
	nextAttemptID := domain.RunAttemptID(change.id("att"))
	nextNodeID := domain.NodeID(change.id("node"))
	if err := change.emit(domain.EventRunAttemptCreated, domain.RunAttempt{
		ID:                 nextAttemptID,
		RunID:              rid,
		AttemptOrdinal:     prevOrdinal + 1,
		RootNodeID:         nextNodeID,
		ProviderInstanceID: run.ProviderInstanceID,
		Reason:             domain.RunAttemptProviderRecovery,
		Status:             domain.RunAttemptStatusPending,
		StartedModes: &domain.StartedModes{
			RuntimeMode:     change.proj.Thread.RuntimeMode,
			InteractionMode: change.proj.Thread.InteractionMode,
		},
		StartedAt: &change.now,
	}, &rid, nil); err != nil {
		return "", "", err
	}
	if err := change.emit(domain.EventNodeUpdated, domain.ExecutionNode{
		ID:           nextNodeID,
		ThreadID:     change.proj.Thread.ID,
		RunID:        &rid,
		RootNodeID:   nextNodeID,
		Kind:         domain.NodeKindRootTurn,
		Status:       domain.NodeStatusPending,
		CountsForRun: true,
		StartedAt:    &change.now,
	}, &rid, nil); err != nil {
		return "", "", err
	}
	updRun := *findRun(change.proj, rid)
	updRun.Status = domain.RunStatusStarting
	updRun.ActiveAttemptID = &nextAttemptID
	updRun.RootNodeID = &nextNodeID
	updRun.ProviderThreadID = nil
	if err := change.emit(domain.EventRunUpdated, updRun, &rid, &nextNodeID); err != nil {
		return "", "", err
	}
	return nextAttemptID, nextNodeID, nil
}

func (e *Runtime) ingestSessionExited(change *threadChange, ev provider.ProviderEvent) error {
	onSession := func(sub domain.Subagent) bool {
		return sub.RunID != nil && slices.ContainsFunc(change.proj.Runs, func(run domain.Run) bool {
			return run.ID == *sub.RunID && runsOnSession(change.proj, run, ev.ProviderSessionID)
		})
	}
	cancelledWork := collectCancelledBackgroundWaits(change.proj.Thread.BackgroundWaits, func(t domain.BackgroundWaitTask) bool {
		return t.SessionID == ev.ProviderSessionID
	}, change.now)
	cancelledWork = append(cancelledWork, collectCancelledNativeSubagents(change.proj, onSession, change.now)...)

	if err := e.policy.clearBackgroundWaits(change, ev.ProviderSessionID, nil, false); err != nil {
		return err
	}
	if err := mergeCancelledBackgroundWork(change, cancelledWork); err != nil {
		return err
	}
	det := domain.ProviderSessionDetached{
		ProviderSessionID: ev.ProviderSessionID,
		DetachedAt:        change.now,
		Reason:            ev.Reason,
	}
	if err := change.emit(domain.EventProviderSessionDetached, det, ev.RunID, nil); err != nil {
		return err
	}
	if err := idleProviderThreads(change, func(pt domain.ProviderThread) bool {
		return pt.ProviderSessionID != nil && *pt.ProviderSessionID == ev.ProviderSessionID
	}); err != nil {
		return err
	}
	continuesSession := func(run domain.Run) bool {
		return run.ContinuesSessionID != nil && *run.ContinuesSessionID == ev.ProviderSessionID
	}
	if err := cancelQueuedRuns(change, domain.NewCommandID(), continuesSession); err != nil {
		return err
	}
	var crashedRun *domain.Run
	var hadPendingRequest bool
	if active := e.policy.ActiveRun(change.proj); active != nil && active.Status != domain.RunStatusWaiting &&
		(runsOnSession(change.proj, *active, ev.ProviderSessionID) || continuesSession(*active)) {
		e.pacer.ReleaseRun(active.ID)
		if e.sessions.isShuttingDown() {
			reason := cmp.Or(ev.Reason, recoveryReason)
			if err := settleRun(change, active.ID, runOutcome{
				status:       domain.RunStatusInterrupted,
				reason:       reason,
				recoveryNote: reason,
			}); err != nil {
				return err
			}
			if err := e.policy.pauseGoalOnDisruption(change, reason, fmt.Sprintf("Goal paused: %s", reason)); err != nil {
				return err
			}
			if err := holdQueue(change); err != nil {
				return err
			}
		} else {
			r := *active
			crashedRun = &r
			hadPendingRequest = hasPendingPermissionOrRuntimeRequest(change.proj, &r.ID)
			failure := sessionExitFailure(ev)
			if err := e.policy.concludeRun(change, active.ID, runOutcome{
				status:       domain.RunStatusFailed,
				reason:       failure.Message,
				recoveryNote: failure.Message,
				failure:      &failure,
			}); err != nil {
				return err
			}
		}
	}
	if err := endNativeSubagents(change, onSession, domain.SubagentStatusInterrupted); err != nil {
		return err
	}
	if !e.sessions.isShuttingDown() {
		if crashedRun != nil {
			continued, err := e.policy.maybeScheduleRestartContinuation(change, *crashedRun, hadPendingRequest)
			if err != nil || continued {
				return err
			}
		}
		return e.policy.maybeStartGoalContinuation(change)
	}
	return nil
}

func isSupersededTurn(run domain.Run, turn domain.ProviderTurn) bool {
	return turn.RunAttemptID != nil && run.ActiveAttemptID != nil && *turn.RunAttemptID != *run.ActiveAttemptID
}

func sessionExitFailure(ev provider.ProviderEvent) domain.ProviderFailure {
	if ev.Failure != nil {
		return *ev.Failure
	}
	retryable := false
	return domain.ProviderFailure{
		Class:     domain.FailureClassTransportError,
		Message:   cmp.Or(ev.Reason, "Provider session ended before the run finished"),
		Retryable: &retryable,
	}
}
