package orchestrator

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
)

const MaxRunningDelegatedTasks = 8

type SpawnSubagentResult struct {
	Receipt       domain.CommandReceipt
	SubagentID    domain.NodeID
	ChildThreadID domain.ThreadID
	ChildRunID    domain.RunID
	Duplicate     bool
}

type delegatedTaskIDs struct {
	thread  domain.ThreadID
	node    domain.NodeID
	item    domain.TurnItemID
	message domain.MessageID
}

func newDelegatedTaskIDs(cmdID domain.CommandID, parentID domain.ThreadID) delegatedTaskIDs {
	return delegatedTaskIDs{
		thread:  domain.ThreadID(deterministicPrefixedID("thr", cmdID, parentID, "task-thread")),
		node:    domain.NodeID(deterministicPrefixedID("nod", cmdID, parentID, "task-node")),
		item:    domain.TurnItemID(deterministicPrefixedID("itm", cmdID, parentID, "task-item")),
		message: domain.MessageID(deterministicPrefixedID("msg", cmdID, parentID, "task-prompt")),
	}
}

type taskSettings struct {
	driver      domain.ProviderDriverKind
	model       domain.ModelSelection
	runtime     domain.RuntimeMode
	interaction domain.InteractionMode
}

type delegation struct {
	command   domain.DelegatedTaskRequestCommand
	run       domain.Run
	childID   domain.ThreadID
	ids       delegatedTaskIDs
	settings  taskSettings
	workspace threadWorkspace
}

func (e *Engine) SpawnSubagent(ctx context.Context, cmd domain.DelegatedTaskRequestCommand) (SpawnSubagentResult, error) {
	cmd.CommandID = cmp.Or(cmd.CommandID, domain.NewCommandID())
	parentID := cmp.Or(cmd.ParentThreadID, cmd.ThreadID)
	ids := newDelegatedTaskIDs(cmd.CommandID, parentID)
	childID := cmp.Or(cmd.ChildThreadID, ids.thread)

	unlock := e.lockThreads(parentID, childID)
	defer unlock()

	existing, found, err := e.store.Receipts().GetByCommandID(ctx, cmd.CommandID)
	if err != nil {
		return SpawnSubagentResult{}, err
	}
	if found {
		return e.spawnedTask(ctx, existing, parentID, ids.node)
	}
	parent, ok, err := e.store.Projections().Get(ctx, parentID)
	if err != nil {
		return SpawnSubagentResult{}, err
	}
	if !ok {
		return SpawnSubagentResult{}, ErrThreadNotFound
	}
	run, err := e.delegatingRun(&parent, cmd)
	if err != nil {
		return SpawnSubagentResult{}, err
	}
	settings, err := e.taskSettings(parent.Thread, cmd)
	if err != nil {
		return SpawnSubagentResult{}, err
	}
	workspace, err := e.taskWorkspace(ctx, parent, childID, cmd.Workspace)
	if err != nil {
		return SpawnSubagentResult{}, err
	}
	result, err := e.commitDelegation(ctx, &parent, delegation{
		command:   cmd,
		run:       run,
		childID:   childID,
		ids:       ids,
		settings:  settings,
		workspace: workspace,
	})
	if err != nil {
		return SpawnSubagentResult{}, errors.Join(err, workspace.discard(ctx))
	}
	return result, nil
}

func (e *Engine) spawnedTask(
	ctx context.Context,
	receipt domain.CommandReceipt,
	parentID domain.ThreadID,
	node domain.NodeID,
) (SpawnSubagentResult, error) {
	reused := fmt.Errorf("%w: command %s was already used for another request", ErrCommandRejected, receipt.CommandID)
	if receipt.CommandType != domain.CmdDelegatedTaskRequest || receipt.AggregateID != string(parentID) {
		return SpawnSubagentResult{}, reused
	}
	parent, _, err := e.store.Projections().Get(ctx, parentID)
	if err != nil {
		return SpawnSubagentResult{}, err
	}
	i := slices.IndexFunc(parent.Subagents, func(sub domain.Subagent) bool { return sub.ID == node })
	if i < 0 || parent.Subagents[i].ChildThreadID == nil {
		return SpawnSubagentResult{}, reused
	}
	childID := *parent.Subagents[i].ChildThreadID
	child, _, err := e.store.Projections().Get(ctx, childID)
	if err != nil {
		return SpawnSubagentResult{}, err
	}
	result := SpawnSubagentResult{Receipt: receipt, SubagentID: node, ChildThreadID: childID, Duplicate: true}
	if len(child.Runs) > 0 {
		result.ChildRunID = child.Runs[0].ID
	}
	return result, nil
}

func (e *Engine) delegatingRun(parent *domain.ThreadProjection, cmd domain.DelegatedTaskRequestCommand) (domain.Run, error) {
	reject := func(detail string) (domain.Run, error) {
		return domain.Run{}, fmt.Errorf("%w: %s", ErrCommandRejected, detail)
	}
	switch {
	case parent.Thread.DeletedAt != nil:
		return domain.Run{}, ErrThreadDeleted
	case parent.Thread.ArchivedAt != nil:
		return domain.Run{}, ErrThreadArchived
	case strings.TrimSpace(cmd.Task) == "":
		return reject("a delegated task needs a description")
	case cmd.CompletionWake != "" && !cmd.CompletionWake.Valid():
		return reject(fmt.Sprintf("completion wake must be %s or %s", domain.CompletionWakeSettledOnly, domain.CompletionWakeAlways))
	case parent.Thread.Lineage.IsDelegatedTask():
		return reject("a delegated task cannot delegate further work")
	case len(parent.RunningTasks()) >= MaxRunningDelegatedTasks:
		return reject(fmt.Sprintf("thread %s already has %d delegated tasks running", parent.Thread.ID, MaxRunningDelegatedTasks))
	}
	active := e.policy.ActiveRun(parent)
	if active == nil || active.Status == domain.RunStatusWaiting || interruptRequested(parent, active.ID) {
		return reject("work can only be delegated from a running turn")
	}
	if cmd.ParentRunID != "" && cmd.ParentRunID != active.ID {
		return reject(fmt.Sprintf("run %s is not the running turn", cmd.ParentRunID))
	}
	return *active, nil
}

func taskModel(requested, parent domain.ModelSelection) domain.ModelSelection {
	instance := cmp.Or(requested.InstanceID, parent.InstanceID)
	if instance != parent.InstanceID || cmp.Or(requested.Model, parent.Model) != parent.Model {
		return domain.ModelSelection{InstanceID: instance, Model: requested.Model, Options: requested.Options}
	}
	if len(requested.Options) == 0 {
		return parent
	}
	options := maps.Clone(requested.Options)
	for name, value := range parent.Options {
		if _, overridden := options[name]; !overridden {
			options[name] = value
		}
	}
	return domain.ModelSelection{InstanceID: instance, Model: parent.Model, Options: options}
}

func (e *Engine) taskSettings(parent domain.AppThread, cmd domain.DelegatedTaskRequestCommand) (taskSettings, error) {
	model := taskModel(cmd.ModelSelection, parent.ModelSelection)
	adapter, err := e.registry.MustGet(model.InstanceID)
	if err != nil {
		return taskSettings{}, err
	}
	runtimeMode := cmp.Or(cmd.RuntimeMode, parent.RuntimeMode)
	interactionMode := cmp.Or(cmd.InteractionMode, parent.InteractionMode)
	if err := e.policy.validateModes(runtimeMode, interactionMode, model.InstanceID, adapter.Capabilities()); err != nil {
		return taskSettings{}, err
	}
	if domain.TightensPermissions(runtimeMode, parent.RuntimeMode, interactionMode, parent.InteractionMode) {
		return taskSettings{}, fmt.Errorf("%w: a delegated task cannot have more permissions than its parent", ErrCommandRejected)
	}
	return taskSettings{driver: adapter.Driver(), model: model, runtime: runtimeMode, interaction: interactionMode}, nil
}

func (e *Engine) taskWorkspace(
	ctx context.Context,
	parent domain.ThreadProjection,
	childID domain.ThreadID,
	strategy *domain.WorkspaceStrategy,
) (threadWorkspace, error) {
	if strategy == nil || strategy.Type == "" {
		return threadWorkspace{branch: parent.Thread.Branch, worktreePath: parent.Thread.WorktreePath, owned: parent.Thread.WorktreeOwned}, nil
	}
	if strategy.Type != domain.WorkspaceStrategyWorktree {
		return threadWorkspace{}, fmt.Errorf("%w: a delegated task cannot use workspace %q", ErrCommandRejected, strategy.Type)
	}
	project, ok, err := e.store.Projects().Get(ctx, parent.Thread.ProjectID, false)
	if err != nil {
		return threadWorkspace{}, err
	}
	if !ok {
		return threadWorkspace{}, ErrProjectNotFound
	}
	cwd, err := e.worker.resolveThreadCwd(ctx, parent)
	if err != nil {
		return threadWorkspace{}, err
	}
	head, err := checkpoint.HeadCommit(ctx, cwd)
	if err != nil {
		return threadWorkspace{}, err
	}
	return provisionThreadWorkspace(ctx, project, childID, CreateThreadInput{
		CreateWorktree: true,
		Branch:         strategy.Branch,
		BaseBranch:     head,
	})
}

func taskParentNode(requested domain.NodeID, run domain.Run, task domain.NodeID) domain.NodeID {
	if requested != "" {
		return requested
	}
	if run.RootNodeID != nil {
		return *run.RootNodeID
	}
	return task
}

func (e *Engine) commitDelegation(
	ctx context.Context,
	parent *domain.ThreadProjection,
	d delegation,
) (SpawnSubagentResult, error) {
	now := e.now()
	cmd := d.command
	parentID := parent.Thread.ID
	childID, nodeID, runID := d.childID, d.ids.node, d.run.ID
	title := cmp.Or(strings.TrimSpace(cmd.Title), "Subagent Task")
	createdBy := cmp.Or(cmd.CreatedBy, domain.ActorAgent)
	source := cmp.Or(cmd.CreationSource, domain.CreationSourceSystem)
	relationship := domain.ThreadRelationshipSubagent

	child := domain.ThreadProjection{Thread: domain.AppThread{ID: childID, ProviderInstanceID: d.settings.model.InstanceID}}
	childChange := &threadChange{proj: &child, now: now}
	if err := childChange.emit(domain.EventThreadCreated, domain.AppThread{
		ID:                 childID,
		ProjectID:          parent.Thread.ProjectID,
		Title:              title,
		ProviderInstanceID: d.settings.model.InstanceID,
		ModelSelection:     d.settings.model,
		RuntimeMode:        d.settings.runtime,
		InteractionMode:    d.settings.interaction,
		Branch:             d.workspace.branch,
		WorktreePath:       d.workspace.worktreePath,
		WorktreeOwned:      d.workspace.owned,
		Lineage: domain.ThreadLineage{
			ParentThreadID:       &parentID,
			RelationshipToParent: &relationship,
			RootThreadID:         cmp.Or(parent.Thread.Lineage.RootThreadID, parentID),
		},
		CreatedBy:      createdBy,
		CreationSource: source,
		CreatedAt:      now,
		UpdatedAt:      now,
	}, nil, nil); err != nil {
		return SpawnSubagentResult{}, err
	}
	childRunID, err := e.startRun(childChange, cmd.CommandID, queuedMessage{
		message: domain.ConversationMessage{
			ID:             d.ids.message,
			Text:           cmd.Task,
			CreatedBy:      createdBy,
			CreationSource: source,
			SenderThreadID: &parentID,
		},
		model: d.settings.model,
	})
	if err != nil {
		return SpawnSubagentResult{}, err
	}

	change := &threadChange{proj: parent, now: now}
	parentNode := taskParentNode(cmd.ParentNodeID, d.run, nodeID)
	if err := change.emit(domain.EventNodeUpdated, domain.ExecutionNode{
		ID:           nodeID,
		ThreadID:     parentID,
		RunID:        &runID,
		ParentNodeID: &parentNode,
		RootNodeID:   parentNode,
		Kind:         domain.NodeKindSubagent,
		Status:       domain.NodeStatusRunning,
		StartedAt:    &now,
	}, &runID, &nodeID); err != nil {
		return SpawnSubagentResult{}, err
	}
	if err := change.emit(domain.EventSubagentUpdated, domain.Subagent{
		ID:                 nodeID,
		ThreadID:           parentID,
		RunID:              &runID,
		ParentNodeID:       parentNode,
		Origin:             domain.SubagentOriginAppOwned,
		CreatedBy:          createdBy,
		Driver:             d.settings.driver,
		ProviderInstanceID: d.settings.model.InstanceID,
		ChildThreadID:      &childID,
		Prompt:             cmd.Task,
		Title:              title,
		Model:              d.settings.model.Model,
		ModelSelection:     &d.settings.model,
		Status:             domain.SubagentStatusRunning,
		CompletionWake:     cmp.Or(cmd.CompletionWake, domain.CompletionWakeSettledOnly),
		StartedAt:          &now,
		UpdatedAt:          now,
	}, &runID, &nodeID); err != nil {
		return SpawnSubagentResult{}, err
	}
	if err := change.emitItem(domain.TurnItem{
		ID:                 d.ids.item,
		Type:               domain.TurnItemSubagent,
		ThreadID:           parentID,
		RunID:              &runID,
		NodeID:             &nodeID,
		Status:             domain.TurnItemStatusRunning,
		Title:              title,
		Prompt:             cmd.Task,
		SubagentID:         &nodeID,
		SubagentOrigin:     domain.SubagentOriginAppOwned,
		Driver:             d.settings.driver,
		ProviderInstanceID: d.settings.model.InstanceID,
		ChildThreadID:      &childID,
		StartedAt:          &now,
		UpdatedAt:          now,
	}); err != nil {
		return SpawnSubagentResult{}, err
	}

	receipt := newThreadReceipt(cmd.CommandID, parentID, domain.CmdDelegatedTaskRequest, now)
	res, err := e.sink.Commit(ctx, CommitInput{
		CommandID:   &cmd.CommandID,
		Receipt:     &receipt,
		Events:      slices.Concat(childChange.events, change.events),
		Projections: []domain.ThreadProjection{*parent, child},
		Effects:     childChange.effects,
	})
	if err != nil {
		return SpawnSubagentResult{}, err
	}
	return SpawnSubagentResult{
		Receipt:       *res.Receipt,
		SubagentID:    nodeID,
		ChildThreadID: childID,
		ChildRunID:    childRunID,
	}, nil
}

func (e *Engine) stopSubagent(ctx context.Context, cmd domain.SubagentStopCommand) (domain.CommandReceipt, error) {
	cmd.CommandID = cmp.Or(cmd.CommandID, domain.NewCommandID())
	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdSubagentStop, func(change *threadChange) error {
		if change.proj.Thread.DeletedAt != nil {
			return ErrThreadDeleted
		}
		known := slices.ContainsFunc(change.proj.Subagents, func(sub domain.Subagent) bool {
			return sub.ID == cmd.SubagentID && sub.Origin == domain.SubagentOriginAppOwned
		})
		if !known {
			return fmt.Errorf("%w: thread %s has no delegated task %s", ErrCommandRejected, cmd.ThreadID, cmd.SubagentID)
		}
		return requestTaskStops(change, cmd.CommandID, cmd.SubagentID, "Delegated task stopped by its parent")
	})
}

func requestTaskStops(change *threadChange, cmdID domain.CommandID, only domain.NodeID, reason string) error {
	stopping := false
	for _, sub := range change.proj.RunningTasks() {
		if only != "" && sub.ID != only {
			continue
		}
		stopping = true
		if sub.StopRequested {
			continue
		}
		sub.StopRequested = true
		sub.UpdatedAt = change.now
		if err := change.emit(domain.EventSubagentUpdated, sub, sub.RunID, &sub.ID); err != nil {
			return err
		}
	}
	if stopping {
		change.addEffect(cmdID, domain.OutboxEffectRequest{Type: domain.EffectDelegatedTasksStop, Reason: reason})
	}
	return nil
}

func taskTighteningEffects(
	cmdID domain.CommandID,
	before domain.AppThread,
	proj *domain.ThreadProjection,
) []domain.PendingOutboxEffect {
	if len(proj.RunningTasks()) == 0 || !domain.TightensPermissions(
		before.RuntimeMode, proj.Thread.RuntimeMode,
		before.InteractionMode, proj.Thread.InteractionMode,
	) {
		return nil
	}
	return []domain.PendingOutboxEffect{{
		ID:        domain.NewEffectID(),
		CommandID: cmdID,
		ThreadID:  proj.Thread.ID,
		Request:   domain.OutboxEffectRequest{Type: domain.EffectDelegatedTasksTighten},
	}}
}

func taskDeliveries(input CommitInput) []domain.PendingOutboxEffect {
	var effects []domain.PendingOutboxEffect
	for _, proj := range input.Projections {
		if !proj.Thread.Lineage.IsDelegatedTask() || !changesTaskWork(input.Events, proj.Thread.ID) || !taskFinished(proj) {
			continue
		}
		childID := proj.Thread.ID
		cmdID := domain.NewCommandID()
		if input.CommandID != nil {
			cmdID = *input.CommandID
		}
		effects = append(effects, domain.PendingOutboxEffect{
			ID:        domain.NewEffectID(),
			CommandID: cmdID,
			ThreadID:  *proj.Thread.Lineage.ParentThreadID,
			Request:   domain.OutboxEffectRequest{Type: domain.EffectSubagentDeliver, ChildThreadID: &childID},
		})
	}
	return effects
}

func changesTaskWork(events []domain.DomainEvent, threadID domain.ThreadID) bool {
	return slices.ContainsFunc(events, func(ev domain.DomainEvent) bool {
		return ev.ThreadID == threadID && (ev.Type == domain.EventRunCreated || ev.Type == domain.EventRunUpdated ||
			ev.Type == domain.EventSubagentUpdated || ev.Type == domain.EventThreadDeleted)
	})
}

func taskFinished(child domain.ThreadProjection) bool {
	if child.Thread.DeletedAt != nil {
		return true
	}
	return (CommandPolicy{}).ActiveRun(&child) == nil &&
		child.Thread.RollbackRequestID == nil &&
		len(child.RunningSubagents()) == 0 &&
		!slices.ContainsFunc(child.Runs, func(run domain.Run) bool { return isQueued(run) && !isHeld(run) })
}

func taskResult(child domain.ThreadProjection) (domain.SubagentStatus, string) {
	run, ok := child.LatestStartedRun()
	if !ok {
		return domain.SubagentStatusCancelled, ""
	}
	status := mapRunToSubagentStatus(run.Status)
	for _, msg := range slices.Backward(child.Messages) {
		if msg.Role == domain.MessageRoleAssistant && msg.RunID != nil && *msg.RunID == run.ID && strings.TrimSpace(msg.Text) != "" {
			return status, msg.Text
		}
	}
	for _, item := range slices.Backward(child.TurnItems) {
		if item.Type == domain.TurnItemError && item.Failure != nil && item.RunID != nil && *item.RunID == run.ID {
			return status, item.Failure.Message
		}
	}
	return status, ""
}

func (e *Engine) completeDelegatedTask(
	ctx context.Context,
	cmd domain.DelegatedTaskCompleteCommand,
) (domain.CommandReceipt, error) {
	cmd.CommandID = cmp.Or(cmd.CommandID, domain.NewCommandID())
	parentID := cmp.Or(cmd.ParentThreadID, cmd.ThreadID)
	return e.amendThread(ctx, parentID, cmd.CommandID, domain.CmdDelegatedTaskComplete, func(change *threadChange) error {
		return e.finishTask(ctx, change, cmd)
	})
}

func (e *Engine) finishTask(ctx context.Context, change *threadChange, cmd domain.DelegatedTaskCompleteCommand) error {
	sub := findByID(change.proj.Subagents, cmd.SubagentID, func(s domain.Subagent) domain.NodeID { return s.ID })
	if sub == nil {
		return fmt.Errorf("%w: thread %s has no delegated task %s", ErrCommandRejected, change.proj.Thread.ID, cmd.SubagentID)
	}
	if change.proj.Thread.DeletedAt != nil || !sub.IsRunningTask() {
		return nil
	}
	sub.Status = cmd.Status
	sub.Result = cmd.Result
	sub.CompletedAt = &change.now
	sub.UpdatedAt = change.now
	if sub.StopRequested || change.proj.Thread.ArchivedAt != nil || sub.ChildThreadID == nil {
		sub.DeliveryState = domain.SubagentDeliveryDisposed
	}
	if err := change.emit(domain.EventSubagentUpdated, *sub, sub.RunID, &sub.ID); err != nil {
		return err
	}
	if node := findByID(change.proj.Nodes, sub.ID, func(n domain.ExecutionNode) domain.NodeID { return n.ID }); node != nil {
		node.Status = mapSubagentToNodeStatus(cmd.Status)
		node.CompletedAt = &change.now
		if err := change.emit(domain.EventNodeUpdated, *node, node.RunID, &node.ID); err != nil {
			return err
		}
	}
	for _, item := range change.proj.TurnItems {
		if item.Type != domain.TurnItemSubagent || item.SubagentID == nil || *item.SubagentID != sub.ID {
			continue
		}
		item.Status = mapSubagentToTurnItemStatus(cmd.Status)
		item.Result = cmd.Result
		item.CompletedAt = &change.now
		item.UpdatedAt = change.now
		if err := change.emitItem(item); err != nil {
			return err
		}
	}
	if sub.DeliveryState == domain.SubagentDeliveryDisposed {
		return nil
	}
	return e.wakeParent(ctx, change, cmd.CommandID, *sub)
}

func taskWakeMessageID(parentID domain.ThreadID, taskID domain.NodeID) domain.MessageID {
	return domain.MessageID(deterministicPrefixedID("msg", "", parentID, "task-result:"+string(taskID)))
}

func (e *Engine) wakeParent(ctx context.Context, change *threadChange, cmdID domain.CommandID, sub domain.Subagent) error {
	child, _, err := e.store.Projections().Get(ctx, *sub.ChildThreadID)
	if err != nil {
		return err
	}
	last, started := child.LatestStartedRun()
	recoveredAt := e.recoveredAtTime()
	interrupted := started && last.CompletedAt != nil && !last.CompletedAt.After(recoveredAt)
	return e.buildFollowUp(change, cmdID, queuedMessage{
		message: domain.ConversationMessage{
			ID: taskWakeMessageID(change.proj.Thread.ID, sub.ID),
			Text: fmt.Sprintf(
				"Delegated task %s reached a terminal state. Use task_status with taskId %s to read the result.",
				sub.ID, sub.ID,
			),
			CreatedBy:      domain.ActorAgent,
			CreationSource: domain.CreationSourceSystem,
			SenderThreadID: sub.ChildThreadID,
		},
		model: change.proj.Thread.ModelSelection,
		hold:  interrupted,
	})
}

func (e *Engine) setTaskCompletionWake(ctx context.Context, cmd domain.DelegatedTaskWakePolicyCommand) (domain.CommandReceipt, error) {
	if !cmd.CompletionWake.Valid() {
		return domain.CommandReceipt{}, fmt.Errorf("%w: completion wake must be %s or %s",
			ErrCommandRejected, domain.CompletionWakeSettledOnly, domain.CompletionWakeAlways)
	}
	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdDelegatedTaskWakePolicy, func(change *threadChange) error {
		sub, err := delegatedTask(change, cmd.SubagentID)
		if err != nil || sub.CompletionWake == cmd.CompletionWake {
			return err
		}
		sub.CompletionWake = cmd.CompletionWake
		return recordTaskDelivery(change, cmd.CommandID, sub)
	})
}

func (e *Engine) acknowledgeTaskCompletion(ctx context.Context, cmd domain.DelegatedTaskAcknowledgeCommand) (domain.CommandReceipt, error) {
	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdDelegatedTaskAcknowledge, func(change *threadChange) error {
		sub, err := delegatedTask(change, cmd.SubagentID)
		if err != nil || sub.IsRunningTask() || sub.DeliveryState != "" {
			return err
		}
		sub.DeliveryState = domain.SubagentDeliveryAcknowledged
		if active := e.policy.ActiveRun(change.proj); active != nil {
			sub.ObservedByRunID = &active.ID
		}
		return recordTaskDelivery(change, cmd.CommandID, sub)
	})
}

func (e *Engine) disposeTaskCompletion(ctx context.Context, cmd domain.DelegatedTaskDisposeCommand) (domain.CommandReceipt, error) {
	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdDelegatedTaskDispose, func(change *threadChange) error {
		sub, err := delegatedTask(change, cmd.SubagentID)
		if err != nil || sub.DeliveryState == domain.SubagentDeliveryDisposed {
			return err
		}
		sub.DeliveryState = domain.SubagentDeliveryDisposed
		return recordTaskDelivery(change, cmd.CommandID, sub)
	})
}

func delegatedTask(change *threadChange, id domain.NodeID) (*domain.Subagent, error) {
	if change.proj.Thread.DeletedAt != nil {
		return nil, ErrThreadDeleted
	}
	sub := findByID(change.proj.Subagents, id, func(s domain.Subagent) domain.NodeID { return s.ID })
	if sub == nil || sub.Origin != domain.SubagentOriginAppOwned {
		return nil, fmt.Errorf("%w: thread %s has no delegated task %s", ErrCommandRejected, change.proj.Thread.ID, id)
	}
	return sub, nil
}

func recordTaskDelivery(change *threadChange, cmdID domain.CommandID, sub *domain.Subagent) error {
	sub.UpdatedAt = change.now
	if err := change.emit(domain.EventSubagentUpdated, *sub, sub.RunID, &sub.ID); err != nil {
		return err
	}
	if !dropsWake(*sub) {
		return nil
	}
	wake := taskWakeMessageID(change.proj.Thread.ID, sub.ID)
	return cancelQueuedRuns(change, cmdID, func(run domain.Run) bool { return run.UserMessageID == wake })
}

func dropsWake(sub domain.Subagent) bool {
	switch sub.DeliveryState {
	case domain.SubagentDeliveryDisposed:
		return true
	case domain.SubagentDeliveryAcknowledged:
		return sub.CompletionWake != domain.CompletionWakeAlways
	default:
		return false
	}
}

func (w *EffectWorker) handleTaskDelivery(ctx context.Context, eff domain.OutboxEffect) error {
	if eff.Request.ChildThreadID == nil {
		return fmt.Errorf("effect worker: %s effect %s names no task thread", eff.Request.Type, eff.ID)
	}
	child, ok, err := w.engine.GetThreadProjection(ctx, *eff.Request.ChildThreadID)
	if err != nil || !ok || !taskFinished(child) {
		return err
	}
	parent, ok, err := w.engine.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok {
		return err
	}
	for _, sub := range parent.RunningTasks() {
		if sub.ChildThreadID == nil || *sub.ChildThreadID != child.Thread.ID {
			continue
		}
		status, result := taskResult(child)
		_, err := w.engine.completeDelegatedTask(ctx, domain.DelegatedTaskCompleteCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: domain.CommandID(fmt.Sprintf("cmd_sub_done_%s", child.Thread.ID)),
				ThreadID:  eff.ThreadID,
				Type:      domain.CmdDelegatedTaskComplete,
			},
			ParentThreadID: eff.ThreadID,
			SubagentID:     sub.ID,
			Status:         status,
			Result:         result,
		})
		return err
	}
	return nil
}

func (w *EffectWorker) handleDelegatedTasksStop(ctx context.Context, eff domain.OutboxEffect) error {
	parent, ok, err := w.engine.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok {
		return err
	}
	if parent.Thread.DeletedAt != nil {
		return w.deleteDelegatedThreads(ctx, eff)
	}
	var failures []error
	for _, sub := range parent.RunningTasks() {
		if !sub.StopRequested || sub.ChildThreadID == nil {
			continue
		}
		failures = append(failures, w.stopTaskThread(ctx, eff, *sub.ChildThreadID,
			cmp.Or(eff.Request.Reason, "Stopped because parent thread stopped")))
	}
	return errors.Join(failures...)
}

func (w *EffectWorker) stopTaskThread(ctx context.Context, eff domain.OutboxEffect, childID domain.ThreadID, reason string) error {
	_, err := w.engine.stopThread(ctx, domain.ThreadStopCommand{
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

func (w *EffectWorker) deleteDelegatedThreads(ctx context.Context, eff domain.OutboxEffect) error {
	children, err := w.engine.store.Projections().ListShells(ctx, store.ThreadListFilter{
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
		_, err := w.engine.deleteThread(ctx, domain.ThreadDeleteCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: domain.CommandID(fmt.Sprintf("cmd_delete_child_%s_%s", eff.ID, child.ID)),
				ThreadID:  child.ID,
				Type:      domain.CmdThreadDelete,
			},
		})
		if err == nil {
			err = w.engine.sessions.DetachThread(ctx, child.ID)
		}
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}

func (w *EffectWorker) handleTaskTightening(ctx context.Context, eff domain.OutboxEffect) error {
	parent, ok, err := w.engine.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok {
		return err
	}
	var failures []error
	for _, sub := range parent.RunningTasks() {
		if sub.ChildThreadID != nil {
			failures = append(failures, w.tightenTask(ctx, eff, parent.Thread, *sub.ChildThreadID))
		}
	}
	return errors.Join(failures...)
}

func (w *EffectWorker) tightenTask(
	ctx context.Context,
	eff domain.OutboxEffect,
	parent domain.AppThread,
	childID domain.ThreadID,
) error {
	child, ok, err := w.engine.GetThreadProjection(ctx, childID)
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
	_, err = w.engine.updateRuntimePolicy(ctx, runtimePolicyUpdate{
		CommandID:       domain.CommandID(fmt.Sprintf("cmd_tighten_child_%s_%s", eff.ID, childID)),
		ThreadID:        childID,
		RuntimeMode:     &runtimeMode,
		InteractionMode: &interactionMode,
	})
	if errors.Is(err, ErrCapabilityUnsupported) {
		return w.stopTaskThread(ctx, eff, childID,
			"Stopped because its provider cannot follow the parent's tighter permissions")
	}
	return err
}
