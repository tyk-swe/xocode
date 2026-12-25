package orchestrator

import (
	"cmp"
	"context"
	"slices"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

const subagentEndedReason = "The subagent that asked is no longer running"

func recordNativeSubagent(change *threadChange, update domain.Subagent) error {
	next := update
	next.Origin = domain.SubagentOriginProviderNative
	next.ThreadID = change.proj.Thread.ID
	next.UpdatedAt = change.now
	if i := slices.IndexFunc(change.proj.Subagents, func(sub domain.Subagent) bool { return sub.ID == update.ID }); i >= 0 {
		known := change.proj.Subagents[i]
		if known.Origin != domain.SubagentOriginProviderNative {
			return nil
		}
		next = mergeNativeSubagent(known, next)
	}
	if next.ID == "" || next.RunID == nil || findRun(change.proj, *next.RunID) == nil {
		return nil
	}
	if !next.IsRunning() {
		next.CompletedAt = cmp.Or(next.CompletedAt, &change.now)
	}
	if err := emitNativeSubagent(change, next); err != nil {
		return err
	}
	if !next.IsRunning() {
		return (CommandPolicy{}).maybeStartGoalContinuation(change)
	}
	return nil
}

func mergeNativeSubagent(known, update domain.Subagent) domain.Subagent {
	merged := update
	merged.ParentNodeID = known.ParentNodeID
	merged.Title = cmp.Or(update.Title, known.Title)
	merged.Prompt = cmp.Or(update.Prompt, known.Prompt)
	merged.Model = cmp.Or(update.Model, known.Model)
	merged.Driver = cmp.Or(update.Driver, known.Driver)
	merged.ProviderInstanceID = cmp.Or(update.ProviderInstanceID, known.ProviderInstanceID)
	merged.ProviderThreadID = cmp.Or(update.ProviderThreadID, known.ProviderThreadID)
	merged.NativeTaskRef = cmp.Or(update.NativeTaskRef, known.NativeTaskRef)
	restarted := known.CompletedAt != nil && update.StartedAt != nil && update.StartedAt.After(*known.CompletedAt)
	if restarted {
		return merged
	}
	merged.RunID = known.RunID
	merged.StartedAt = known.StartedAt
	merged.CompletedAt = cmp.Or(known.CompletedAt, update.CompletedAt)
	merged.Progress = cmp.Or(update.Progress, known.Progress)
	merged.Result = cmp.Or(update.Result, known.Result)
	if !known.IsRunning() {
		merged.Status = known.Status
	}
	return merged
}

func emitNativeSubagent(change *threadChange, sub domain.Subagent) error {
	nodeID, runID := sub.ID, sub.RunID
	if err := change.emit(domain.EventSubagentUpdated, sub, runID, &nodeID); err != nil {
		return err
	}
	if err := change.emit(domain.EventNodeUpdated, domain.ExecutionNode{
		ID:               nodeID,
		ThreadID:         sub.ThreadID,
		RunID:            runID,
		ParentNodeID:     &sub.ParentNodeID,
		RootNodeID:       sub.ParentNodeID,
		Kind:             domain.NodeKindSubagent,
		Status:           mapSubagentToNodeStatus(sub.Status),
		ProviderThreadID: sub.ProviderThreadID,
		NativeItemRef:    sub.NativeTaskRef,
		StartedAt:        sub.StartedAt,
		CompletedAt:      sub.CompletedAt,
	}, runID, &nodeID); err != nil {
		return err
	}
	if err := change.emitItem(domain.TurnItem{
		ID:                 domain.TurnItemID("item_" + string(nodeID)),
		Type:               domain.TurnItemSubagent,
		ThreadID:           sub.ThreadID,
		RunID:              runID,
		NodeID:             &nodeID,
		ProviderThreadID:   sub.ProviderThreadID,
		Status:             mapSubagentToTurnItemStatus(sub.Status),
		Title:              sub.Title,
		Prompt:             sub.Prompt,
		Result:             sub.Result,
		SubagentID:         &nodeID,
		SubagentOrigin:     domain.SubagentOriginProviderNative,
		Driver:             sub.Driver,
		ProviderInstanceID: sub.ProviderInstanceID,
		StartedAt:          sub.StartedAt,
		CompletedAt:        sub.CompletedAt,
		UpdatedAt:          change.now,
	}); err != nil {
		return err
	}
	if sub.IsRunning() {
		return nil
	}
	if err := cancelSubagentRequests(change, nodeID); err != nil {
		return err
	}
	return settleWhenIdle(change)
}

func cancelSubagentRequests(change *threadChange, subagentID domain.NodeID) error {
	for _, req := range slices.Clone(change.proj.RuntimeRequests) {
		if req.Status != domain.RuntimeRequestPending || req.SubagentID == nil || *req.SubagentID != subagentID {
			continue
		}
		if err := cancelRequest(change, req, subagentEndedReason); err != nil {
			return err
		}
		for _, item := range slices.Clone(change.proj.TurnItems) {
			if item.RequestID == nil || *item.RequestID != req.ID {
				continue
			}
			item.Status = domain.TurnItemStatusCancelled
			item.CompletedAt = &change.now
			item.UpdatedAt = change.now
			if err := change.emitItem(item); err != nil {
				return err
			}
		}
	}
	return nil
}

func runningNativeSubagents(proj *domain.ThreadProjection) []domain.Subagent {
	return slices.DeleteFunc(proj.RunningSubagents(), func(sub domain.Subagent) bool {
		return sub.Origin != domain.SubagentOriginProviderNative
	})
}

func endNativeSubagents(change *threadChange, covers func(domain.Subagent) bool, status domain.SubagentStatus) error {
	for _, sub := range runningNativeSubagents(change.proj) {
		if !covers(sub) {
			continue
		}
		sub.Status = status
		sub.CompletedAt = &change.now
		sub.UpdatedAt = change.now
		if err := emitNativeSubagent(change, sub); err != nil {
			return err
		}
	}
	return nil
}

func (p CommandPolicy) subagentStopEffects(cmd domain.ThreadStopCommand, proj *domain.ThreadProjection) []domain.PendingOutboxEffect {
	active := p.ActiveRun(proj)
	interrupting := active != nil && active.Status != domain.RunStatusWaiting
	if interrupting || len(runningNativeSubagents(proj)) == 0 {
		return nil
	}
	return []domain.PendingOutboxEffect{{
		ID:        domain.EffectID(deterministicPrefixedID("eff", cmd.CommandID, proj.Thread.ID, "native")),
		CommandID: cmd.CommandID,
		ThreadID:  cmd.ThreadID,
		Request:   domain.OutboxEffectRequest{Type: domain.EffectProviderSubagentsStop, Reason: cmd.Reason},
	}}
}

func (w *Runtime) handleProviderSubagentsStop(ctx context.Context, eff domain.OutboxEffect) error {
	proj, ok, err := w.store.Projections().Get(ctx, eff.ThreadID)
	if err != nil || !ok || proj.Thread.DeletedAt != nil || len(runningNativeSubagents(&proj)) == 0 {
		return err
	}
	if handle, live := w.sessions.GetByThread(eff.ThreadID); live {
		input := provider.InterruptTurnInput{}
		if providerThread := activeProviderThread(&proj, handle.InstanceID()); providerThread != nil {
			input.ProviderThread = *providerThread
		}
		stopCtx, cancel := context.WithTimeout(ctx, w.interruptTimeout)
		defer cancel()
		if err := handle.InterruptTurn(stopCtx, input); err != nil {
			if err := w.sessions.DetachSession(ctx, handle.SessionID()); err != nil {
				return err
			}
		}
	}
	cmdID := domain.CommandID("cmd_stop_subagents_" + string(eff.ID))
	_, err = w.amendThread(ctx, eff.ThreadID, cmdID, domain.CmdThreadStop, func(change *threadChange) error {
		every := func(domain.Subagent) bool { return true }
		return endNativeSubagents(change, every, domain.SubagentStatusCancelled)
	})
	return err
}
