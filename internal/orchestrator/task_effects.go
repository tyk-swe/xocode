package orchestrator

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
)

func (e *Delegation) handleTaskDelivery(ctx context.Context, eff domain.OutboxEffect) error {
	if eff.Request.ChildThreadID == nil {
		return fmt.Errorf("effect worker: %s effect %s names no task thread", eff.Request.Type, eff.ID)
	}
	kind := domain.CmdDelegatedTaskComplete
	if eff.Request.RequestID != nil {
		kind = domain.CmdDelegatedTaskQuestion
	}
	scope := commandScope{BaseCommand: domain.BaseCommand{
		CommandID: domain.CommandID(eff.ID), ThreadID: eff.ThreadID, Type: kind,
	}, source: *eff.Request.ChildThreadID}
	_, err := execute(ctx, e.commandExecutor, scope, func(s *commandState) (struct{}, error) {
		if id := eff.Request.RequestID; id != nil {
			return struct{}{}, e.policy.DecideDelegatedQuestion(s.target, s.source, *id)
		}
		for _, sub := range s.target.proj.RunningTasks() {
			if sub.ChildThreadID == nil || *sub.ChildThreadID != s.source.Thread.ID {
				continue
			}
			status, result := taskResult(s.source)
			cmd := domain.DelegatedTaskCompleteCommand{BaseCommand: scope.BaseCommand, ParentThreadID: eff.ThreadID, SubagentID: sub.ID, Status: status, Result: result}
			return struct{}{}, e.policy.DecideDelegatedTaskComplete(s.target, cmd, s.source, e.recoveredAtTime())
		}
		return struct{}{}, nil
	})
	return err
}

func (p CommandPolicy) DecideDelegatedQuestion(change *threadChange, child domain.ThreadProjection, id domain.RuntimeRequestID) error {
	parent := change.proj
	if parent.Thread.DeletedAt != nil || parent.Thread.ArchivedAt != nil {
		return nil
	}
	messageID := domain.MessageID(deterministicPrefixedID("msg", domain.CommandID(id), child.Thread.ID, "task-question"))
	request := findByID(child.RuntimeRequests, id, func(r domain.RuntimeRequest) domain.RuntimeRequestID { return r.ID })
	index := slices.IndexFunc(parent.Subagents, func(s domain.Subagent) bool {
		return s.IsRunningTask() && !s.StopRequested && s.ChildThreadID != nil && *s.ChildThreadID == child.Thread.ID
	})
	if request == nil || request.Status != domain.RuntimeRequestPending || request.Kind != domain.RequestKindUserInput || index < 0 {
		return cancelQueuedRuns(change, change.cmdID, func(run domain.Run) bool { return run.UserMessageID == messageID })
	}
	if findMessage(parent, messageID) != nil {
		return nil
	}
	return p.buildFollowUp(change, change.cmdID, queuedMessage{
		notification: true,
		message: domain.ConversationMessage{
			ID: messageID, CreatedBy: domain.ActorAgent, CreationSource: domain.CreationSourceSystem, SenderThreadID: &child.Thread.ID,
			Text: fmt.Sprintf("Delegated task %s needs an answer. Use xo_pending_request with action read, threadId %s and requestId %s. Respond only if the user's instructions settle it. Otherwise ask the user. Ignore a question that has already been answered.", parent.Subagents[index].ID, child.Thread.ID, id),
		}, model: parent.Thread.ModelSelection, taskID: &parent.Subagents[index].ID,
	})
}

func (e *Delegation) handleDelegatedTasksStop(ctx context.Context, eff domain.OutboxEffect) error {
	parent, ok, err := e.threadsService.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok {
		return err
	}
	if parent.Thread.DeletedAt != nil {
		return e.deleteDelegatedThreads(ctx, eff)
	}
	reason := cmp.Or(eff.Request.Reason, "Stopped because parent thread stopped")
	var failures []error
	for _, sub := range parent.RunningTasks() {
		if sub.StopRequested && sub.ChildThreadID != nil {
			failures = append(failures, e.stopTaskThread(ctx, eff, *sub.ChildThreadID, reason))
		}
	}
	return errors.Join(failures...)
}

func (e *Delegation) stopTaskThread(ctx context.Context, eff domain.OutboxEffect, childID domain.ThreadID, reason string) error {
	_, err := e.runsService.stopThread(ctx, domain.ThreadStopCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.CommandID(fmt.Sprintf("cmd_stop_child_%s_%s", eff.ID, childID)),
			ThreadID:  childID,
			Type:      domain.CmdThreadStop,
		},
		Reason:             reason,
		StopDelegatedTasks: true,
	})
	return err
}

func (e *Delegation) deleteDelegatedThreads(ctx context.Context, eff domain.OutboxEffect) error {
	children, err := e.store.Projections().ListShells(ctx, store.ThreadListFilter{
		ParentThreadID:   eff.ThreadID,
		IncludeSubagents: true,
		IncludeArchived:  true,
	})
	if err != nil {
		return err
	}
	var failures []error
	for _, child := range children {
		if !child.Lineage.IsDelegatedTask() {
			continue
		}
		_, err := e.threadsService.deleteThread(ctx, domain.ThreadDeleteCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: domain.CommandID(fmt.Sprintf("cmd_delete_child_%s_%s", eff.ID, child.ID)),
				ThreadID:  child.ID,
				Type:      domain.CmdThreadDelete,
			},
		})
		if err == nil {
			err = e.sessions.DetachThread(ctx, child.ID)
		}
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}

func (e *Delegation) handleTaskTightening(ctx context.Context, eff domain.OutboxEffect) error {
	parent, ok, err := e.threadsService.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok {
		return err
	}
	var failures []error
	for _, sub := range parent.RunningTasks() {
		if sub.ChildThreadID != nil {
			failures = append(failures, e.tightenTask(ctx, eff, parent.Thread, *sub.ChildThreadID))
		}
	}
	return errors.Join(failures...)
}

func (e *Delegation) tightenTask(
	ctx context.Context,
	eff domain.OutboxEffect,
	parent domain.AppThread,
	childID domain.ThreadID,
) error {
	child, ok, err := e.threadsService.GetThreadProjection(ctx, childID)
	if err != nil || !ok || child.Thread.DeletedAt != nil {
		return err
	}
	runtimeMode := domain.StricterRuntimeMode(child.Thread.RuntimeMode, parent.RuntimeMode)
	interactionMode := child.Thread.InteractionMode
	if parent.InteractionMode == domain.InteractionModePlan {
		interactionMode = parent.InteractionMode
	}
	if runtimeMode == child.Thread.RuntimeMode && interactionMode == child.Thread.InteractionMode {
		return nil
	}
	_, err = e.runtimeService.updateRuntimePolicy(ctx, runtimePolicyUpdate{
		CommandID:       domain.CommandID(fmt.Sprintf("cmd_tighten_child_%s_%s", eff.ID, childID)),
		ThreadID:        childID,
		RuntimeMode:     &runtimeMode,
		InteractionMode: &interactionMode,
	})
	if errors.Is(err, ErrCapabilityUnsupported) {
		return e.stopTaskThread(ctx, eff, childID,
			"Stopped because its provider cannot follow the parent's tighter permissions")
	}
	return err
}
