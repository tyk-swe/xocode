package orchestrator

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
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

func (e *Delegation) SpawnSubagent(ctx context.Context, cmd domain.DelegatedTaskRequestCommand) (SpawnSubagentResult, error) {
	cmd.BaseCommand = normalizedBase(cmd.BaseCommand, domain.CmdDelegatedTaskRequest)
	parentID := cmp.Or(cmd.ParentThreadID, cmd.ThreadID)
	ids := newDelegatedTaskIDs(cmd.CommandID, parentID)
	childID := cmp.Or(cmd.ChildThreadID, ids.thread)

	if parentID == childID {
		return SpawnSubagentResult{}, ErrCommandRejected
	}
	scope := commandScope{BaseCommand: domain.BaseCommand{CommandID: cmd.CommandID, Type: cmd.Type, ThreadID: parentID}, create: childID}
	res, err := execute(ctx, e.commandExecutor, scope, func(state *commandState) (SpawnSubagentResult, error) {
		parent := *state.target.proj
		run, err := e.policy.delegatingRun(&parent, cmd)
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
		state.workspace = workspace
		return e.policy.DecideDelegatedTask(state.target, state.child, delegation{
			command:   cmd,
			run:       run,
			childID:   childID,
			ids:       ids,
			settings:  settings,
			workspace: workspace})
	})
	if err != nil {
		return SpawnSubagentResult{}, err
	}
	if res.duplicate {
		return e.spawnedTask(ctx, res.receipt, parentID, ids.node)
	}
	result := res.value
	result.Receipt = res.receipt
	return result, nil
}

func (e *Delegation) spawnedTask(
	ctx context.Context,
	receipt domain.CommandReceipt,
	parentID domain.ThreadID,
	node domain.NodeID,
) (SpawnSubagentResult, error) {
	reused := fmt.Errorf("%w: command %s was already used for another request", ErrCommandRejected, receipt.CommandID)
	if receipt.CommandType != domain.CmdDelegatedTaskRequest || receipt.AggregateID != string(parentID) {
		return SpawnSubagentResult{}, reused
	}
	parent, err := e.requireThread(ctx, parentID)
	if err != nil {
		return SpawnSubagentResult{}, err
	}
	i := slices.IndexFunc(parent.Subagents, func(sub domain.Subagent) bool { return sub.ID == node })
	if i < 0 || parent.Subagents[i].ChildThreadID == nil {
		return SpawnSubagentResult{}, reused
	}
	childID := *parent.Subagents[i].ChildThreadID
	child, err := e.requireThread(ctx, childID)
	if err != nil {
		return SpawnSubagentResult{}, err
	}
	result := SpawnSubagentResult{Receipt: receipt, SubagentID: node, ChildThreadID: childID, Duplicate: true}
	if len(child.Runs) > 0 {
		result.ChildRunID = child.Runs[0].ID
	}
	return result, nil
}

func (p CommandPolicy) delegatingRun(parent *domain.ThreadProjection, cmd domain.DelegatedTaskRequestCommand) (domain.Run, error) {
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
	active := p.ActiveRun(parent)
	if active == nil || active.Status == domain.RunStatusWaiting || interruptRequested(parent, active.ID) {
		return reject("work can only be delegated from a running turn")
	}
	if cmd.ParentRunID != "" && cmd.ParentRunID != active.ID {
		return reject(fmt.Sprintf("run %s is not the running turn", cmd.ParentRunID))
	}
	return *active, nil
}

func InheritModelSelection(requested, parent domain.ModelSelection) domain.ModelSelection {
	instance := cmp.Or(requested.InstanceID, parent.InstanceID)
	if instance != parent.InstanceID || cmp.Or(requested.Model, parent.Model) != parent.Model {
		return domain.ModelSelection{InstanceID: instance, Model: requested.Model, Options: requested.Options}
	}
	if requested.Options == nil {
		return parent
	}
	if len(requested.Options) == 0 {
		return domain.ModelSelection{InstanceID: instance, Model: parent.Model}
	}
	options := maps.Clone(requested.Options)
	for name, value := range parent.Options {
		if _, overridden := options[name]; !overridden {
			options[name] = value
		}
	}
	return domain.ModelSelection{InstanceID: instance, Model: parent.Model, Options: options}
}

func (e *Delegation) taskSettings(parent domain.AppThread, cmd domain.DelegatedTaskRequestCommand) (taskSettings, error) {
	model := InheritModelSelection(cmd.ModelSelection, parent.ModelSelection)
	adapter, err := e.registry.MustGet(model.InstanceID)
	if err != nil {
		return taskSettings{}, err
	}
	return e.policy.DecideTaskSettings(parent, cmd, model, adapter.Driver(), adapter.Capabilities())
}

func (p CommandPolicy) DecideTaskSettings(parent domain.AppThread, cmd domain.DelegatedTaskRequestCommand, model domain.ModelSelection, driver domain.ProviderDriverKind, caps domain.ProviderCapabilities) (taskSettings, error) {
	runtimeMode := cmp.Or(cmd.RuntimeMode, parent.RuntimeMode)
	interactionMode := cmp.Or(cmd.InteractionMode, parent.InteractionMode)
	if err := p.ValidateModes(runtimeMode, interactionMode, model.InstanceID, caps); err != nil {
		return taskSettings{}, err
	}
	if domain.TightensPermissions(runtimeMode, parent.RuntimeMode, interactionMode, parent.InteractionMode) {
		return taskSettings{}, fmt.Errorf("%w: a delegated task cannot have more permissions than its parent", ErrCommandRejected)
	}
	return taskSettings{driver: driver, model: model, runtime: runtimeMode, interaction: interactionMode}, nil
}

func (e *Delegation) taskWorkspace(
	ctx context.Context,
	parent domain.ThreadProjection,
	childID domain.ThreadID,
	strategy *domain.WorkspaceStrategy,
) (threadWorkspace, error) {
	if strategy == nil || strategy.Type == "" {
		return threadWorkspace{
			branch:        parent.Thread.Branch,
			worktreePath:  parent.Thread.WorktreePath,
			owned:         parent.Thread.WorktreeOwned,
			repoWorktrees: slices.Clone(parent.Thread.RepoWorktrees),
		}, nil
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
	cwd, err := e.workspacesService.resolveThreadCwd(ctx, parent)
	if err != nil {
		return threadWorkspace{}, err
	}
	return provisionDerivedWorkspace(ctx, e.worktreeCache, project, parent, cwd, childID, CreateThreadInput{
		CreateWorktree: true,
		Branch:         strategy.Branch,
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

func (p CommandPolicy) DecideDelegatedTask(change, childChange *threadChange, d delegation) (SpawnSubagentResult, error) {
	now, parent := change.now, change.proj
	cmd := d.command
	parentID := parent.Thread.ID
	childID := d.childID
	title := cmp.Or(strings.TrimSpace(cmd.Title), "Subagent Task")
	createdBy := cmp.Or(cmd.CreatedBy, domain.ActorAgent)
	source := cmp.Or(cmd.CreationSource, domain.CreationSourceSystem)
	relationship := domain.ThreadRelationshipSubagent

	childChange.proj.Thread.ProviderInstanceID = d.settings.model.InstanceID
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
		RepoWorktrees:      slices.Clone(d.workspace.repoWorktrees),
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
	childRunID, err := p.startRun(childChange, cmd.CommandID, queuedMessage{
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

	return recordDelegation(change, d, childRunID)
}

func (p CommandPolicy) DecideChildFollowUp(parent, child *threadChange, cmd domain.MessageDispatchCommand, driver domain.ProviderDriverKind, caps domain.ProviderCapabilities) (SendMessageResult, error) {
	target := child.proj.Thread
	caller := parent.proj.Thread
	if target.Lineage.ParentThreadID == nil || *target.Lineage.ParentThreadID != caller.ID {
		return SendMessageResult{}, fmt.Errorf("%w: only the parent can send a follow-up to a delegated task", ErrCommandRejected)
	}
	if domain.TightensPermissions(target.RuntimeMode, caller.RuntimeMode, target.InteractionMode, caller.InteractionMode) {
		return SendMessageResult{}, fmt.Errorf("%w: a delegated task cannot have more permissions than its parent", ErrCommandRejected)
	}
	for _, task := range parent.proj.RunningTasks() {
		if task.ChildThreadID == nil || *task.ChildThreadID != target.ID {
			continue
		}
		if task.StopRequested {
			return SendMessageResult{}, fmt.Errorf("%w: the task is stopping", ErrCommandRejected)
		}
		return p.DecideMessageDispatch(child, cmd, caps)
	}
	if !taskFinished(*child.proj) || queueIsHeld(child.proj) {
		return SendMessageResult{}, fmt.Errorf("%w: finish or release the child's pending work first", ErrCommandRejected)
	}
	brief := cmd.Text
	if strings.TrimSpace(brief) == "" && len(cmd.Attachments) > 0 {
		brief = cmd.Attachments[0].Name
	}
	task := domain.DelegatedTaskRequestCommand{Task: brief, Title: target.Title, CreatedBy: cmd.CreatedBy, CompletionWake: domain.CompletionWakeAlways}
	run, err := p.delegatingRun(parent.proj, task)
	if err != nil {
		return SendMessageResult{}, err
	}
	sent, err := p.DecideMessageDispatch(child, cmd, caps)
	if err != nil {
		return SendMessageResult{}, err
	}
	created, err := recordDelegation(parent, delegation{
		command: task, run: run, childID: target.ID,
		ids:      newDelegatedTaskIDs(cmd.CommandID, caller.ID),
		settings: taskSettings{driver: driver, model: target.ModelSelection},
	}, *sent.RunID)
	if err != nil {
		return SendMessageResult{}, err
	}
	sent.TaskID = &created.SubagentID
	return sent, nil
}

func recordDelegation(change *threadChange, d delegation, childRunID domain.RunID) (SpawnSubagentResult, error) {
	now, parentID := change.now, change.proj.Thread.ID
	cmd := d.command
	childID, nodeID, runID := d.childID, d.ids.node, d.run.ID
	title := cmp.Or(strings.TrimSpace(cmd.Title), "Subagent Task")
	createdBy := cmp.Or(cmd.CreatedBy, domain.ActorAgent)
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
		ChildRunID:         childRunID,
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

	return SpawnSubagentResult{
		SubagentID:    nodeID,
		ChildThreadID: childID,
		ChildRunID:    childRunID,
	}, nil
}

func runningTaskChild(parent domain.ThreadProjection, id domain.NodeID) domain.ThreadID {
	for _, sub := range parent.Subagents {
		if sub.ID == id && sub.IsRunningTask() && sub.ChildThreadID != nil {
			return *sub.ChildThreadID
		}
	}
	return ""
}

func (e *Delegation) stopSubagent(ctx context.Context, cmd domain.SubagentStopCommand) (domain.CommandReceipt, error) {
	parent, err := e.requireThread(ctx, cmd.ThreadID)
	if err != nil {
		return domain.CommandReceipt{}, err
	}
	scope := commandScope{
		BaseCommand: normalizedBase(cmd.BaseCommand, domain.CmdSubagentStop),
		source:      runningTaskChild(parent, cmd.SubagentID),
	}
	result, err := execute(ctx, e.commandExecutor, scope, func(state *commandState) (struct{}, error) {
		if err := e.policy.DecideSubagentStop(state.target, cmd); err != nil {
			return struct{}{}, err
		}
		if scope.source == "" || state.source.Thread.DeletedAt != nil || runningTaskChild(*state.target.proj, cmd.SubagentID) != scope.source {
			return struct{}{}, nil
		}
		state.child = &threadChange{cmdID: scope.CommandID, proj: &state.source, now: state.target.now}
		return struct{}{}, cancelQueuedRuns(state.child, scope.CommandID, func(run domain.Run) bool {
			msg, ok := state.source.RunPrompt(run)
			return ok && msg.SenderThreadID != nil && *msg.SenderThreadID == cmd.ThreadID
		})
	})
	return result.receipt, err
}

func (p CommandPolicy) DecideSubagentStop(change *threadChange, cmd domain.SubagentStopCommand) error {
	sub, err := delegatedTask(change, cmd.SubagentID)
	if err != nil {
		return err
	}
	if !sub.IsRunningTask() {
		return p.DecideDelegatedTaskDispose(change, domain.DelegatedTaskDisposeCommand{BaseCommand: cmd.BaseCommand, SubagentID: sub.ID})
	}
	return requestTaskStops(change, change.cmdID, cmd.SubagentID, cmp.Or(cmd.Reason, "Delegated task stopped by its parent"))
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
		ID:        domain.EffectID(deterministicPrefixedID("eff", cmdID, proj.Thread.ID, "delegation")),
		CommandID: cmdID,
		ThreadID:  proj.Thread.ID,
		Request:   domain.OutboxEffectRequest{Type: domain.EffectDelegatedTasksTighten},
	}}
}

func taskDeliveries(input CommitInput) ([]domain.PendingOutboxEffect, error) {
	var effects []domain.PendingOutboxEffect
	for _, proj := range input.Projections {
		if !proj.Thread.Lineage.IsDelegatedTask() {
			continue
		}
		for _, event := range input.Events {
			if event.ThreadID != proj.Thread.ID || event.Type != domain.EventRuntimeRequestUpdated {
				continue
			}
			request, err := decodePayload[domain.RuntimeRequest](event)
			if err != nil {
				return nil, err
			}
			if request.Kind != domain.RequestKindUserInput {
				continue
			}
			cmdID := domain.CommandID(event.ID)
			effects = append(effects, domain.PendingOutboxEffect{
				ID:        domain.EffectID(deterministicPrefixedID("eff", cmdID, proj.Thread.ID, "question")),
				CommandID: cmdID, ThreadID: *proj.Thread.Lineage.ParentThreadID,
				Request: domain.OutboxEffectRequest{Type: domain.EffectSubagentDeliver, ChildThreadID: &proj.Thread.ID, RequestID: &request.ID},
			})
		}
		if !changesTaskWork(input.Events, proj.Thread.ID) || !taskFinished(proj) {
			continue
		}
		childID := proj.Thread.ID
		var cmdID domain.CommandID
		if input.CommandID != nil {
			cmdID = *input.CommandID
		} else {
			cmdID = domain.NewCommandID()
		}
		effects = append(effects, domain.PendingOutboxEffect{
			ID:        domain.EffectID(deterministicPrefixedID("eff", cmdID, childID, "delivery")),
			CommandID: cmdID,
			ThreadID:  *proj.Thread.Lineage.ParentThreadID,
			Request:   domain.OutboxEffectRequest{Type: domain.EffectSubagentDeliver, ChildThreadID: &childID},
		})
	}
	return effects, nil
}

func changesTaskWork(events []domain.DomainEvent, threadID domain.ThreadID) bool {
	return slices.ContainsFunc(events, func(ev domain.DomainEvent) bool {
		return ev.ThreadID == threadID && (ev.Type == domain.EventRunCreated || ev.Type == domain.EventRunUpdated ||
			ev.Type == domain.EventSubagentUpdated || ev.Type == domain.EventThreadBackgroundWaitsUpdated || ev.Type == domain.EventThreadDeleted)
	})
}

func taskFinished(child domain.ThreadProjection) bool {
	if child.Thread.DeletedAt != nil {
		return true
	}
	return (CommandPolicy{}).ActiveRun(&child) == nil &&
		child.Thread.RollbackRequestID == nil &&
		len(child.RunningSubagents()) == 0 && len(child.Thread.BackgroundWaits) == 0 &&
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

func (e *Delegation) completeDelegatedTask(
	ctx context.Context,
	cmd domain.DelegatedTaskCompleteCommand,
) (domain.CommandReceipt, error) {

	parentID := cmp.Or(cmd.ParentThreadID, cmd.ThreadID)
	return e.amendThread(ctx, parentID, cmd.CommandID, domain.CmdDelegatedTaskComplete, func(change *threadChange) error {
		sub := findByID(change.proj.Subagents, cmd.SubagentID, func(s domain.Subagent) domain.NodeID { return s.ID })
		var child domain.ThreadProjection
		if sub != nil && sub.IsRunningTask() && sub.ChildThreadID != nil {
			proj, err := e.requireThread(ctx, *sub.ChildThreadID)
			if err != nil {
				return err
			}
			child = proj
		}
		return e.policy.DecideDelegatedTaskComplete(change, cmd, child, e.recoveredAtTime())
	})
}

func (p CommandPolicy) DecideDelegatedTaskComplete(change *threadChange, cmd domain.DelegatedTaskCompleteCommand, child domain.ThreadProjection, recoveredAt time.Time) error {
	sub := findByID(change.proj.Subagents, cmd.SubagentID, func(s domain.Subagent) domain.NodeID { return s.ID })
	if sub == nil {
		return fmt.Errorf("%w: thread %s has no delegated task %s", ErrCommandRejected, change.proj.Thread.ID, cmd.SubagentID)
	}
	if change.proj.Thread.DeletedAt != nil || !sub.IsRunningTask() || !taskFinished(child) {
		return nil
	}
	if latest, ok := child.LatestStartedRun(); ok {
		sub.ChildRunID = latest.ID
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
		if err := p.maybeStartGoalContinuation(change); err != nil {
			return err
		}
		return settleWhenIdle(change)
	}
	return p.wakeParent(change, change.cmdID, *sub, child, recoveredAt)
}

func taskWakeMessageID(parentID domain.ThreadID, taskID domain.NodeID) domain.MessageID {
	return domain.MessageID(deterministicPrefixedID("msg", "", parentID, "task-result:"+string(taskID)))
}

func (p CommandPolicy) wakeParent(change *threadChange, cmdID domain.CommandID, sub domain.Subagent, child domain.ThreadProjection, recoveredAt time.Time) error {
	last, started := child.LatestStartedRun()
	interrupted := started && last.CompletedAt != nil && !last.CompletedAt.After(recoveredAt)
	held := interrupted || queueIsHeld(change.proj)
	for _, run := range change.proj.Runs {
		ids := queuedWakeTasks(run)
		if len(ids) == 0 || run.QueueHeld != held {
			continue
		}
		first, err := delegatedTask(change, ids[0])
		if err == nil && first.RunID != nil && sub.RunID != nil && *first.RunID == *sub.RunID {
			return updateQueuedWake(change, run, slices.Concat(ids, []domain.NodeID{sub.ID}))
		}
	}
	return p.buildFollowUp(change, cmdID, queuedMessage{
		message: domain.ConversationMessage{
			ID:             taskWakeMessageID(change.proj.Thread.ID, sub.ID),
			Text:           taskWakeText([]domain.NodeID{sub.ID}),
			CreatedBy:      domain.ActorAgent,
			CreationSource: domain.CreationSourceSystem,
			SenderThreadID: sub.ChildThreadID,
		},
		model:  change.proj.Thread.ModelSelection,
		taskID: &sub.ID,
		hold:   interrupted,
	})
}

func queuedWakeTasks(run domain.Run) []domain.NodeID {
	if !isQueued(run) || run.Notification || run.DelegatedTaskID == nil {
		return nil
	}
	if len(run.CompletionTaskIDs) > 0 {
		return run.CompletionTaskIDs
	}
	if run.UserMessageID == taskWakeMessageID(run.ThreadID, *run.DelegatedTaskID) {
		return []domain.NodeID{*run.DelegatedTaskID}
	}
	return nil
}

func taskWakeText(ids []domain.NodeID) string {
	if len(ids) == 1 {
		return fmt.Sprintf("Delegated task %s reached a terminal state. Use task_status with taskId %s to read the result.", ids[0], ids[0])
	}
	return fmt.Sprintf("Delegated tasks %s reached a terminal state. Use task_status for each taskId to read the results.", ids)
}

func updateQueuedWake(change *threadChange, run domain.Run, ids []domain.NodeID) error {
	first, err := delegatedTask(change, ids[0])
	if err != nil {
		return err
	}
	updated := run
	updated.DelegatedTaskID = &first.ID
	updated.CompletionTaskIDs = ids
	if err := change.emit(domain.EventRunUpdated, updated, &run.ID, nil); err != nil {
		return err
	}
	msg, ok := change.proj.RunPrompt(run)
	if !ok {
		return fmt.Errorf("missing queued task notification %s", run.UserMessageID)
	}
	msg.Text, msg.SenderThreadID, msg.UpdatedAt = taskWakeText(ids), first.ChildThreadID, change.now
	if err := change.emitMessage(msg, false); err != nil {
		return err
	}
	item := findRunUserTurnItem(change.proj, run.ID)
	if item == nil {
		return nil
	}
	item.Text, item.UpdatedAt = msg.Text, change.now
	return change.emitItem(*item)
}

func (e *Delegation) setTaskCompletionWake(ctx context.Context, cmd domain.DelegatedTaskWakePolicyCommand) (domain.CommandReceipt, error) {
	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdDelegatedTaskWakePolicy, func(change *threadChange) error {

		return e.policy.DecideDelegatedTaskWakePolicy(change, cmd)
	})
}

func (p CommandPolicy) DecideDelegatedTaskWakePolicy(change *threadChange, cmd domain.DelegatedTaskWakePolicyCommand) error {
	if !cmd.CompletionWake.Valid() {
		return fmt.Errorf("%w: completion wake must be %s or %s",
			ErrCommandRejected, domain.CompletionWakeSettledOnly, domain.CompletionWakeAlways)
	}

	sub, err := delegatedTask(change, cmd.SubagentID)
	if err != nil || sub.CompletionWake == cmd.CompletionWake {
		return err
	}
	sub.CompletionWake = cmd.CompletionWake
	return recordTaskDelivery(change, change.cmdID, sub)
}

func (e *Delegation) acknowledgeTaskCompletion(ctx context.Context, cmd domain.DelegatedTaskAcknowledgeCommand) (domain.CommandReceipt, error) {
	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdDelegatedTaskAcknowledge, func(change *threadChange) error {

		return e.policy.DecideDelegatedTaskAcknowledge(change, cmd)
	})
}

func (p CommandPolicy) DecideDelegatedTaskAcknowledge(change *threadChange, cmd domain.DelegatedTaskAcknowledgeCommand) error {
	sub, err := delegatedTask(change, cmd.SubagentID)
	if err != nil || sub.IsRunningTask() || sub.DeliveryState != "" {
		return err
	}
	sub.DeliveryState = domain.SubagentDeliveryAcknowledged
	if active := p.ActiveRun(change.proj); active != nil {
		sub.ObservedByRunID = &active.ID
	}
	return recordTaskDelivery(change, change.cmdID, sub)
}

func (e *Delegation) disposeTaskCompletion(ctx context.Context, cmd domain.DelegatedTaskDisposeCommand) (domain.CommandReceipt, error) {
	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdDelegatedTaskDispose, func(change *threadChange) error {

		return e.policy.DecideDelegatedTaskDispose(change, cmd)
	})
}

func (p CommandPolicy) DecideDelegatedTaskDispose(change *threadChange, cmd domain.DelegatedTaskDisposeCommand) error {
	sub, err := delegatedTask(change, cmd.SubagentID)
	if err != nil || sub.DeliveryState == domain.SubagentDeliveryDisposed {
		return err
	}
	sub.DeliveryState = domain.SubagentDeliveryDisposed
	return recordTaskDelivery(change, change.cmdID, sub)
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
	for _, run := range change.proj.Runs {
		ids := queuedWakeTasks(run)
		i := slices.Index(ids, sub.ID)
		if i < 0 {
			continue
		}
		if len(ids) > 1 {
			return updateQueuedWake(change, run, slices.Delete(slices.Clone(ids), i, i+1))
		}
		if err := cancelQueuedRuns(change, cmdID, func(r domain.Run) bool { return r.ID == run.ID }); err != nil {
			return err
		}
		if err := (CommandPolicy{}).maybeStartGoalContinuation(change); err != nil {
			return err
		}
		return settleWhenIdle(change)
	}
	return nil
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

type Delegation struct {
	*commandExecutor
	runsService       *Runs
	runtimeService    *Runtime
	threadsService    *Threads
	workspacesService *Workspaces
	recoveredAtTime   func() time.Time
	registry          *provider.Registry
	sessions          *SessionManager
}

func ComputeSubagentWorkState(task domain.Subagent, child *domain.ThreadProjection) (domain.SubagentWorkState, bool) {
	if !task.IsRunningTask() {
		return domain.SubagentWorkResultAvailable, false
	}
	if child == nil {
		return domain.SubagentWorkWorking, false
	}
	active := (CommandPolicy{}).ActiveRun(child)
	hasRunningSubagents := len(child.RunningSubagents()) > 0 || len(child.Thread.BackgroundWaits) > 0
	hasQueued := slices.ContainsFunc(child.Runs, func(r domain.Run) bool { return isQueued(r) && !isHeld(r) })
	if active != nil || hasQueued {
		return domain.SubagentWorkWorking, hasRunningSubagents
	}
	if hasRunningSubagents {
		return domain.SubagentWorkWaitingForChildren, true
	}
	return domain.SubagentWorkWorking, false
}

func (e *Delegation) WaitForDelegatedTask(ctx context.Context, parentID domain.ThreadID, taskID domain.NodeID, timeout time.Duration) (bool, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if timeout > 45*time.Second {
		timeout = 45 * time.Second
	}
	parent, ok, err := e.threadsService.GetThreadProjection(ctx, parentID)
	if err != nil || !ok {
		return false, cmp.Or(err, ErrThreadNotFound)
	}
	idx := slices.IndexFunc(parent.Subagents, func(s domain.Subagent) bool { return s.ID == taskID })
	if idx < 0 || parent.Subagents[idx].ChildThreadID == nil {
		return false, fmt.Errorf("%w: delegated task %s not found", ErrCommandRejected, taskID)
	}
	childID := *parent.Subagents[idx].ChildThreadID
	parentSub := e.sink.subscribe(parentID, wakeOnly)
	defer parentSub.Close()
	childSub := e.sink.subscribe(childID, wakeOnly)
	defer childSub.Close()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	isReady := func() (bool, error) {
		p, ok, err := e.threadsService.GetThreadProjection(ctx, parentID)
		if err != nil || !ok {
			return true, err
		}
		i := slices.IndexFunc(p.Subagents, func(s domain.Subagent) bool { return s.ID == taskID })
		if i < 0 || !p.Subagents[i].IsRunningTask() {
			return true, nil
		}
		c, ok, err := e.threadsService.GetThreadProjection(ctx, childID)
		if err != nil || !ok {
			return true, err
		}
		for _, req := range c.RuntimeRequests {
			if req.Status == domain.RuntimeRequestPending {
				return true, nil
			}
		}
		return false, nil
	}

	for {
		done, err := isReady()
		if err != nil {
			return false, err
		}
		if done {
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-timer.C:
			return true, nil
		case _, ok := <-parentSub.Events():
			if !ok {
				return false, ErrEngineClosed
			}
		case _, ok := <-childSub.Events():
			if !ok {
				return false, ErrEngineClosed
			}
		}
	}
}
