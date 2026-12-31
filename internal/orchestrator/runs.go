package orchestrator

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/store"
)

type Runs struct {
	*commandExecutor
	checkpointsService       *Checkpoints
	dispatch                 func(context.Context, domain.Command) (domain.CommandReceipt, error)
	runtimeService           *Runtime
	threadsService           *Threads
	transfersService         *Transfers
	workspacesService        *Workspaces
	interruptTimeout         time.Duration
	leases                   *workspaceLeases
	pacer                    *delegationPacer
	recordPersistenceFailure func(error)
	registry                 *provider.Registry
	sessions                 *SessionManager
	bgCompaction             *backgroundCompactionCoordinator
	setupTimeout             time.Duration
	worker                   *EffectWorker
}

type SendMessageResult struct {
	TaskID       *domain.NodeID
	Receipt      domain.CommandReceipt
	DispatchMode domain.DispatchMode
	RunID        *domain.RunID
	MessageID    domain.MessageID
	Duplicate    bool
}

func (e *Runs) WaitForRun(ctx context.Context, threadID domain.ThreadID, runID domain.RunID) (domain.Run, error) {
	var finished domain.Run
	_, err := e.threadsService.WaitForCondition(ctx, threadID, func(proj domain.ThreadProjection) bool {
		if r := findRun(&proj, runID); r != nil && domain.IsRunTerminal(r.Status) {
			finished = *r
			return true
		}
		return false
	})
	return finished, err
}

func (e *Runs) MessageResult(ctx context.Context, receipt domain.CommandReceipt) (SendMessageResult, error) {
	res := SendMessageResult{Receipt: receipt}
	events, err := e.store.Events().Read(ctx, store.EventQuery{CommandID: receipt.CommandID})
	if err != nil {
		return SendMessageResult{}, err
	}
	for _, se := range events {
		switch se.Event.Type {
		case domain.EventSubagentUpdated:
			if se.Event.ThreadID != domain.ThreadID(receipt.AggregateID) {
				res.TaskID = se.Event.NodeID
			}
		case domain.EventRunCreated:
			run, err := decodePayload[domain.Run](se.Event)
			if err != nil {
				return SendMessageResult{}, err
			}
			rid := run.ID
			res.RunID = &rid
			res.MessageID = run.UserMessageID
			switch {
			case run.Status == domain.RunStatusQueued && run.QueueHeld:
				res.DispatchMode = domain.DispatchMode{Type: domain.DispatchDeferStart}
			case run.Status == domain.RunStatusQueued:
				res.DispatchMode = domain.DispatchMode{Type: domain.DispatchQueueAfterActive}
			default:
				res.DispatchMode = domain.DispatchMode{Type: domain.DispatchStartImmediately}
			}
		case domain.EventMessageUpdated:
			payload, err := decodePayload[MessageUpdatedPayload](se.Event)
			if err != nil {
				return SendMessageResult{}, err
			}
			if payload.Message.ID != "" {
				res.MessageID = payload.Message.ID
				if res.RunID == nil && payload.Message.RunID != nil {
					rid := *payload.Message.RunID
					res.RunID = &rid
				}
			}
		case domain.EventRunAttemptCreated:
			att, err := decodePayload[domain.RunAttempt](se.Event)
			if err != nil {
				return SendMessageResult{}, err
			}
			if att.Reason == domain.RunAttemptSteeringRestart {
				rid := att.RunID
				res.RunID = &rid
				res.DispatchMode = domain.DispatchMode{Type: domain.DispatchRestartActive, TargetRunID: &rid}
			}
		case domain.EventTurnItemUpdated:
			payload, err := decodePayload[TurnItemUpdatedPayload](se.Event)
			if err != nil {
				return SendMessageResult{}, err
			}
			if payload.Item.InputIntent == domain.InputIntentSteer && res.DispatchMode.Type == "" {
				res.DispatchMode = domain.DispatchMode{Type: domain.DispatchSteerActive, TargetRunID: payload.Item.RunID}
			}
		}
	}
	if res.MessageID == "" || res.RunID == nil {
		return SendMessageResult{}, fmt.Errorf("no message recorded for command %s", receipt.CommandID)
	}
	return res, nil
}

func (e *Runs) SendMessage(ctx context.Context, cmd domain.MessageDispatchCommand) (SendMessageResult, error) {
	cmd.BaseCommand = normalizedBase(cmd.BaseCommand, domain.CmdMessageDispatch)
	scope := commandScope{BaseCommand: cmd.BaseCommand}
	if cmd.CreatedBy == domain.ActorAgent && cmd.SenderThreadID != nil && *cmd.SenderThreadID != cmd.ThreadID {
		scope.source = *cmd.SenderThreadID
	}
	res, err := execute(ctx, e.commandExecutor, scope, func(state *commandState) (SendMessageResult, error) {
		instanceID := state.target.proj.Thread.ProviderInstanceID
		if cmd.AllowProviderOverride && cmd.ModelSelection != nil && cmd.ModelSelection.InstanceID != "" {
			instanceID = cmd.ModelSelection.InstanceID
		}
		adapter, err := e.registry.MustGet(instanceID)
		if err != nil {
			return SendMessageResult{}, err
		}
		if scope.source != "" && state.target.proj.Thread.Lineage.IsDelegatedTask() {
			state.child = &threadChange{cmdID: cmd.CommandID, proj: &state.source, now: state.target.now}
			return e.policy.DecideChildFollowUp(state.child, state.target, cmd, adapter.Driver(), adapter.Capabilities())
		}
		return e.policy.DecideMessageDispatch(state.target, cmd, adapter.Capabilities())
	})
	if err != nil {
		return SendMessageResult{}, err
	}
	if res.duplicate {
		previous, err := e.MessageResult(ctx, res.receipt)
		if err != nil {
			return SendMessageResult{}, err
		}
		previous.Duplicate = true
		return previous, nil
	}
	result := res.value
	result.Receipt = res.receipt
	return result, nil
}

func effectiveRunRuntimeMode(threadMode domain.RuntimeMode, override *domain.RuntimeMode) domain.RuntimeMode {
	if override != nil && *override != "" {
		return *override
	}
	return threadMode
}

func effectiveRunInteractionMode(threadMode domain.InteractionMode, override *domain.InteractionMode) domain.InteractionMode {
	if override != nil && *override != "" {
		return *override
	}
	return threadMode
}

func (p CommandPolicy) DecideMessageDispatch(change *threadChange, cmd domain.MessageDispatchCommand, caps domain.ProviderCapabilities) (SendMessageResult, error) {
	proj, now := change.proj, change.now
	cmd.MessageID = cmp.Or(cmd.MessageID, domain.MessageID(change.id("msg")))
	cmd.CreatedBy = cmp.Or(cmd.CreatedBy, domain.ActorUser)
	cmd.CreationSource = cmp.Or(cmd.CreationSource, domain.CreationSourceCLI)

	if strings.TrimSpace(cmd.Text) == "" && len(cmd.Attachments) == 0 {
		return SendMessageResult{}, policyErr(ErrCommandRejected, change.cmdID, cmd.ThreadID, "", "", "message requires non-empty text or attachments")
	}
	if cmd.UsageLimitRetryOf != "" {
		latest, _, ok := proj.UsageLimitRetry()
		snoozed := proj.Thread.SnoozedUntil != nil && proj.Thread.SnoozedUntil.After(now)
		if !ok || latest.ID != cmd.UsageLimitRetryOf || proj.Thread.SettledAt != nil || snoozed {
			return SendMessageResult{}, fmt.Errorf("%w: usage limit retry is no longer pending", ErrCommandRejected)
		}
	}
	if err := domain.CheckAttachmentLimits(cmd.Attachments); err != nil {
		return SendMessageResult{}, policyErr(ErrCommandRejected, change.cmdID, cmd.ThreadID, "", "", err.Error())
	}

	if err := ValidateOutputRequest(cmd.Text, cmd.OutputSchema, caps); err != nil {
		return SendMessageResult{}, err
	}
	if err := queueableThread(*proj); err != nil {
		return SendMessageResult{}, err
	}
	if err := withinPermissionCeiling(proj.Thread, cmd.PermissionCeiling); err != nil {
		return SendMessageResult{}, err
	}

	modelSel := proj.Thread.ModelSelection
	if cmd.ModelSelection != nil {
		if cmd.ModelSelection.InstanceID != "" && cmd.ModelSelection.InstanceID != proj.Thread.ProviderInstanceID && !cmd.AllowProviderOverride {
			return SendMessageResult{}, policyErr(
				ErrCommandRejected, change.cmdID, cmd.ThreadID, cmd.ModelSelection.InstanceID, "",
				fmt.Sprintf("moving from provider %s to %s needs a provider switch", proj.Thread.ProviderInstanceID, cmd.ModelSelection.InstanceID),
			)
		}
		override := *cmd.ModelSelection
		if override.InstanceID == "" {
			override.InstanceID = proj.Thread.ProviderInstanceID
		}
		if override.Model == "" && override.InstanceID == proj.Thread.ProviderInstanceID {
			override.Model = modelSel.Model
		}
		if len(override.Options) == 0 && override.InstanceID == proj.Thread.ProviderInstanceID {
			override.Options = modelSel.Options
		}
		modelSel = override
		cmd.ModelSelection = &override
	}
	resolvedMode, err := p.ResolveMessageDispatch(proj, cmd, caps)
	if err != nil {
		return SendMessageResult{}, err
	}

	if proj.Thread.SnoozedUntil != nil && cmd.CreatedBy != domain.ActorSystem && cmd.CreationSource != domain.CreationSourceSystem && cmd.CreationSource != domain.CreationSourceWorkflow {
		if err := change.emit(domain.EventThreadSnoozedUpdated, ThreadSnoozedUpdatedPayload{}, nil, nil); err != nil {
			return SendMessageResult{}, err
		}
	}
	incoming := queuedMessage{
		notification: cmd.Notification,
		message: domain.ConversationMessage{
			ID:             cmd.MessageID,
			Text:           cmd.Text,
			Attachments:    cmd.Attachments,
			CreatedBy:      cmd.CreatedBy,
			CreationSource: cmd.CreationSource,
			SenderThreadID: cmd.SenderThreadID,
		},
		model:             modelSel,
		runtimeMode:       clonePtr(cmd.RuntimeMode),
		interactionMode:   clonePtr(cmd.InteractionMode),
		explicitQueue:     cmd.ExplicitQueue,
		freshContext:      cmd.FreshContext,
		outputSchema:      cmd.OutputSchema,
		ceiling:           cmd.PermissionCeiling,
		resumesUsageLimit: cmd.UsageLimitRetryOf != "",
		scheduledTaskID:   cmd.ScheduledTaskID,
	}
	if incoming.message.IsCompactCommand() || (incoming.freshContext && incoming.scheduledTaskID == "") {
		change.invalidateCompaction = true
	}

	var runID *domain.RunID
	switch resolvedMode.Type {
	case domain.DispatchStartImmediately:
		if incoming.resumesUsageLimit && !change.proj.AwaitsWorktree() {
			if err := releaseQueue(change); err != nil {
				return SendMessageResult{}, err
			}
		}
		createdRunID, err := p.startRun(change, change.cmdID, incoming)
		if err != nil {
			return SendMessageResult{}, err
		}
		runID = &createdRunID

	case domain.DispatchDeferStart:
		createdRunID, err := appendQueuedRun(change, incoming, true)
		if err != nil {
			return SendMessageResult{}, err
		}
		runID = &createdRunID

	case domain.DispatchQueueAfterActive:
		createdRunID, err := p.enqueueMessage(change, incoming)
		if err != nil {
			return SendMessageResult{}, err
		}
		runID = &createdRunID

	case domain.DispatchSteerActive, domain.DispatchRestartActive:
		targetRunID := resolvedMode.TargetRunID
		if targetRunID == nil {
			if active := p.ActiveRun(proj); active != nil {
				id := active.ID
				targetRunID = &id
			}
		}
		if targetRunID == nil {
			return SendMessageResult{}, fmt.Errorf("%w: no active run to steer", ErrCommandRejected)
		}
		msg := incoming.message
		msg.ThreadID = cmd.ThreadID
		msg.RunID = targetRunID
		msg.Role = domain.MessageRoleUser
		msg.CreatedAt = now
		msg.UpdatedAt = now
		if err := change.emitMessage(msg, false); err != nil {
			return SendMessageResult{}, err
		}
		mid := msg.ID
		if err := change.emitItem(domain.TurnItem{
			ID:             domain.TurnItemID(change.id("itm")),
			Type:           domain.TurnItemUserMessage,
			ThreadID:       cmd.ThreadID,
			RunID:          targetRunID,
			Status:         domain.TurnItemStatusPending,
			MessageID:      &mid,
			Text:           cmd.Text,
			Attachments:    cmd.Attachments,
			InputIntent:    domain.InputIntentSteer,
			CreatedBy:      cmd.CreatedBy,
			CreationSource: cmd.CreationSource,
			UpdatedAt:      now,
		}); err != nil {
			return SendMessageResult{}, err
		}
		if resolvedMode.Type == domain.DispatchRestartActive {
			sub, err := decideRestartAttempt(proj, change.cmdID, *targetRunID, mid, cmd.ModelSelection, now)
			if err != nil {
				return SendMessageResult{}, err
			}
			change.absorb(sub)
		} else {
			change.addEffect(change.cmdID, domain.OutboxEffectRequest{
				Type:           domain.EffectProviderTurnSteer,
				RunID:          targetRunID,
				MessageID:      &mid,
				ModelSelection: cmd.ModelSelection,
			})
		}
		runID = targetRunID

	default:
		return SendMessageResult{}, fmt.Errorf("%w: unsupported dispatch mode %q", ErrCommandRejected, resolvedMode.Type)
	}

	return SendMessageResult{
		DispatchMode: resolvedMode,
		RunID:        runID,
		MessageID:    cmd.MessageID,
	}, nil
}

func (p CommandPolicy) startRun(change *threadChange, cmdID domain.CommandID, input queuedMessage) (domain.RunID, error) {
	proj, now := change.proj, change.now
	runID := domain.RunID(change.id("run"))
	attemptID := domain.RunAttemptID(change.id("att"))
	rootNodeID := domain.NodeID(change.id("nod"))

	var conversation *domain.ProviderThreadID
	if !input.freshContext {
		conversation = proj.Thread.ActiveProviderThreadID
	}
	var ptID domain.ProviderThreadID
	if conversation != nil {
		ptID = *conversation
	}

	msg := input.message
	msg.ThreadID = proj.Thread.ID
	msg.RunID = &runID
	msg.NodeID = &rootNodeID
	msg.Role = domain.MessageRoleUser
	msg.CreatedAt = now
	msg.UpdatedAt = now

	mid := msg.ID
	itemID := cmp.Or(findUserTurnItemIDForMessage(proj, mid), domain.TurnItemID(change.id("itm")))
	status, launch := runLaunch(input.preparation)

	if err := change.emit(domain.EventRunCreated, domain.Run{
		ID:                         runID,
		ThreadID:                   proj.Thread.ID,
		Ordinal:                    nextRunOrdinal(proj),
		ProviderInstanceID:         input.model.InstanceID,
		ModelSelection:             input.model,
		RuntimeMode:                clonePtr(input.runtimeMode),
		InteractionMode:            clonePtr(input.interactionMode),
		ProviderThreadID:           conversation,
		UserMessageID:              mid,
		RootNodeID:                 &rootNodeID,
		ActiveAttemptID:            &attemptID,
		Status:                     status,
		FreshContext:               input.freshContext,
		ScheduledTaskID:            input.scheduledTaskID,
		WorkspacePreparation:       input.preparation,
		OutputSchema:               input.outputSchema,
		DelegatedTaskID:            input.taskID,
		Notification:               input.notification,
		GoalContinuation:           input.goalContinuation,
		RestartContinuationOfRunID: clonePtr(input.restartContinuationOfRunID),
		PermissionCeiling:          input.ceiling,
		RequestedAt:                now,
		StartedAt:                  &now,
	}, &runID, &rootNodeID); err != nil {
		return "", err
	}
	if err := change.emit(domain.EventRunAttemptCreated, domain.RunAttempt{
		ID:                 attemptID,
		RunID:              runID,
		AttemptOrdinal:     1,
		RootNodeID:         rootNodeID,
		ProviderInstanceID: input.model.InstanceID,
		ProviderThreadID:   ptID,
		Reason:             domain.RunAttemptInitial,
		Status:             domain.RunAttemptStatusPending,
		StartedModes: &domain.StartedModes{
			RuntimeMode:     effectiveRunRuntimeMode(proj.Thread.RuntimeMode, input.runtimeMode),
			InteractionMode: effectiveRunInteractionMode(proj.Thread.InteractionMode, input.interactionMode),
		},
		StartedAt: &now,
	}, &runID, &rootNodeID); err != nil {
		return "", err
	}
	if err := change.emit(domain.EventNodeUpdated, domain.ExecutionNode{
		ID:           rootNodeID,
		ThreadID:     proj.Thread.ID,
		RunID:        &runID,
		RootNodeID:   rootNodeID,
		Kind:         domain.NodeKindRootTurn,
		Status:       domain.NodeStatusPending,
		CountsForRun: true,
		StartedAt:    &now,
	}, &runID, &rootNodeID); err != nil {
		return "", err
	}
	if err := change.emitMessage(msg, false); err != nil {
		return "", err
	}
	if err := change.emitItem(domain.TurnItem{
		ID:             itemID,
		Type:           domain.TurnItemUserMessage,
		ThreadID:       proj.Thread.ID,
		RunID:          &runID,
		NodeID:         &rootNodeID,
		Status:         domain.TurnItemStatusCompleted,
		MessageID:      &mid,
		Text:           msg.Text,
		Attachments:    msg.Attachments,
		InputIntent:    domain.InputIntentTurnStart,
		CreatedBy:      msg.CreatedBy,
		CreationSource: msg.CreationSource,
		StartedAt:      &now,
		CompletedAt:    &now,
		UpdatedAt:      now,
	}); err != nil {
		return "", err
	}
	if proj.Thread.RollbackRedo != nil {
		var keepOrdinal *int
		hasStale := false
		maxOrd := -1
		for _, cp := range proj.Checkpoints {
			if cp.Status == domain.CheckpointStatusStale {
				hasStale = true
				continue
			}
			maxOrd = max(maxOrd, cp.OrdinalWithinScope)
		}
		if hasStale && maxOrd >= 0 {
			keepOrdinal = &maxOrd
		}
		if err := change.emit(domain.EventCheckpointRedoCleared, CheckpointRedoClearedPayload{
			Reason: "new_run_started",
		}, &runID, nil); err != nil {
			return "", err
		}
		change.addEffect(cmdID, domain.OutboxEffectRequest{
			Type:        domain.EffectCheckpointRedoPrune,
			KeepOrdinal: keepOrdinal,
		})
	}
	change.addEffect(cmdID, domain.OutboxEffectRequest{
		Type:      launch,
		RunID:     &runID,
		MessageID: &mid,
	})
	return runID, nil
}

func runLaunch(preparation *domain.RunPreparation) (domain.RunStatus, domain.OutboxEffectType) {
	if preparation != nil {
		return domain.RunStatusPreparing, domain.EffectWorkspacePrepare
	}
	return domain.RunStatusStarting, domain.EffectProviderTurnStart
}

func (e *Runs) interruptTurn(ctx context.Context, cmd domain.RunInterruptCommand) (domain.CommandReceipt, error) {
	return e.amendLiveThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdRunInterrupt, func(change *threadChange) error {
		adapter, err := e.registry.MustGet(change.proj.Thread.ProviderInstanceID)
		if err != nil {
			return err
		}

		return e.policy.DecideRunInterrupt(change, cmd, adapter.Capabilities())
	})
}

func (p CommandPolicy) DecideRunInterrupt(change *threadChange, cmd domain.RunInterruptCommand, caps domain.ProviderCapabilities) error {
	if err := p.ValidateInterrupt(cmd, change.proj.Thread.ProviderInstanceID, caps); err != nil {
		return err
	}
	var targetRun *domain.Run
	if cmd.RunID != "" {
		targetRun = findRun(change.proj, cmd.RunID)
		if targetRun == nil {
			return fmt.Errorf("%w: %s", ErrRunNotFound, cmd.RunID)
		}
	} else {
		targetRun = p.ActiveRun(change.proj)
	}
	if targetRun == nil || domain.IsRunTerminal(targetRun.Status) {
		return nil
	}
	if err := dropBackgroundWaits(change); err != nil {
		return err
	}
	reason := cmp.Or(strings.TrimSpace(cmd.Reason), "Interrupted by user.")
	if err := p.pauseGoalOnDisruption(change, reason, fmt.Sprintf("Goal paused because the run was interrupted: %s", reason)); err != nil {
		return err
	}
	if err := holdQueue(change); err != nil {
		return err
	}
	if err := interruptProviderTurn(change, *targetRun, cmd.Reason, false); err != nil {
		return err
	}
	return requestTaskStops(change, change.cmdID, "", cmd.Reason)
}

func interruptProviderTurn(change *threadChange, run domain.Run, reason string, goalOnly bool) error {
	if err := requestInterrupt(change, run, reason, goalOnly); err != nil {
		return err
	}
	change.cancelStart = &run.ID
	change.addEffect(change.cmdID, domain.OutboxEffectRequest{
		Type:   domain.EffectProviderTurnInterrupt,
		RunID:  &run.ID,
		Reason: reason,
	})
	return nil
}

func (e *Runs) stopThread(ctx context.Context, cmd domain.ThreadStopCommand) (domain.CommandReceipt, error) {
	return e.amendLiveThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdThreadStop, func(change *threadChange) error {

		return e.policy.DecideThreadStop(change, cmd)
	})
}

func (e *Runs) cancelResume(ctx context.Context, cmd domain.ThreadResumeCancelCommand) (domain.CommandReceipt, error) {
	return e.amendLiveThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdThreadResumeCancel, e.policy.DecideThreadResumeCancel)
}

func (CommandPolicy) DecideThreadResumeCancel(change *threadChange) error {
	if _, _, ok := change.proj.AutoResume(change.now); !ok {
		return fmt.Errorf("%w: no usage limit auto-resume is pending", ErrCommandRejected)
	}
	return cancelUsageLimitRetry(change)
}

func cancelUsageLimitRetry(change *threadChange) error {
	latest, _, ok := change.proj.UsageLimitRetry()
	if !ok {
		return nil
	}
	latest.UsageLimitRetryCancelled = true
	return change.emit(domain.EventRunUpdated, latest, &latest.ID, latest.RootNodeID)
}

func (p CommandPolicy) DecideThreadStop(change *threadChange, cmd domain.ThreadStopCommand) error {
	if err := cancelUsageLimitRetry(change); err != nil {
		return err
	}
	if err := dropBackgroundWaits(change); err != nil {
		return err
	}
	reason := cmp.Or(strings.TrimSpace(cmd.Reason), "Stopped by user.")
	if err := p.pauseGoalOnDisruption(change, reason, fmt.Sprintf("Goal paused because the thread was stopped: %s", reason)); err != nil {
		return err
	}
	if err := holdQueue(change); err != nil {
		return err
	}
	if active := p.ActiveRun(change.proj); active != nil {
		if err := interruptProviderTurn(change, *active, cmd.Reason, false); err != nil {
			return err
		}
	}
	if err := cancelQueuedRuns(change, change.cmdID, domain.Run.IsContinuation); err != nil {
		return err
	}
	change.effects = append(change.effects, p.subagentStopEffects(cmd, change.proj)...)
	if cmd.StopDelegatedTasks {
		return requestTaskStops(change, change.cmdID, "", cmd.Reason)
	}
	return nil
}

func (e *Runs) resolveTargetRun(proj *domain.ThreadProjection, runID *domain.RunID) *domain.Run {
	if runID != nil {
		if run := findRun(proj, *runID); run != nil {
			return run
		}
	}
	return e.policy.ActiveRun(proj)
}

func findUserTurnItemIDForMessage(proj *domain.ThreadProjection, msgID domain.MessageID) domain.TurnItemID {
	for _, it := range proj.TurnItems {
		if it.Type == domain.TurnItemUserMessage && it.MessageID != nil && *it.MessageID == msgID {
			return it.ID
		}
	}
	return ""
}

func (e *Runs) requeueDeclinedSteer(ctx context.Context, outcome EffectOutcome) error {
	cmdID := domain.CommandID(fmt.Sprintf("cmd_steer_requeue_%s", outcome.EffectID))
	_, err := e.amendThread(ctx, outcome.ThreadID, cmdID, domain.CmdMessageDispatch, func(change *threadChange) error {
		proj := change.proj
		if proj.Thread.DeletedAt != nil {
			return nil
		}
		msg := findMessage(proj, *outcome.MessageID)
		if msg == nil {
			return nil
		}

		if msg.RunID != nil {
			if run := findRun(proj, *msg.RunID); run != nil && run.IsScheduledSession() {
				return failUndeliveredSteer(change, msg.ID, domain.ProviderFailure{Class: domain.FailureClassProviderError, Message: "The scheduled session ended before it received the message."})
			}
		}
		modelSel := proj.Thread.ModelSelection
		if outcome.ModelSelection != nil {
			modelSel = *outcome.ModelSelection
		}
		modelSel.InstanceID = cmp.Or(modelSel.InstanceID, proj.Thread.ProviderInstanceID)
		return e.policy.buildFollowUp(change, cmdID, queuedMessage{message: *msg, model: modelSel})
	})
	return err
}

func nextRunOrdinal(proj *domain.ThreadProjection) int {
	maxOrd := 0
	for _, r := range proj.Runs {
		maxOrd = max(maxOrd, r.Ordinal)
	}
	return maxOrd + 1
}

func (e *Runs) SetBackgroundWait(ctx context.Context, threadID domain.ThreadID, taskIDs []string, waiting bool) (domain.CommandReceipt, error) {
	return e.SetProviderBackgroundWait(ctx, threadID, "", taskIDs, waiting)
}

func (e *Runs) SetProviderBackgroundWait(ctx context.Context, threadID domain.ThreadID, sessionID domain.ProviderSessionID, taskIDs []string, waiting bool) (domain.CommandReceipt, error) {
	return e.amendLiveThread(ctx, threadID, domain.NewCommandID(), domain.CmdThreadBackgroundWaitSet, func(change *threadChange) error {
		if !waiting {
			return endBackgroundWaits(change, sessionID, taskIDs)
		}
		if sessionID != "" {
			handle, ok := e.sessions.GetByThread(threadID)
			if !ok || handle.SessionID() != sessionID {
				return provider.ErrSessionStopped
			}
			source, ok := handle.(provider.BackgroundTaskSource)
			if !ok {
				return ErrCapabilityUnsupported
			}
			live := source.BackgroundTaskIDs()
			for _, id := range taskIDs {
				if !slices.Contains(live, id) {
					return fmt.Errorf("%w: %q is not running", ErrBackgroundTaskNotFound, id)
				}
			}
		}
		return e.policy.DecideBackgroundWait(change, sessionID, taskIDs)
	})
}

func (p CommandPolicy) DecideBackgroundWait(change *threadChange, sessionID domain.ProviderSessionID, ids []string) error {
	current := slices.Clone(change.proj.Thread.BackgroundWaits)
	var runID domain.RunID
	if run := p.ActiveRun(change.proj); run != nil {
		runID = run.ID
	}
	for _, id := range ids {
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("%w: taskIds cannot be blank", ErrCommandRejected)
		}
		if slices.ContainsFunc(current, func(t domain.BackgroundWaitTask) bool { return t.TaskID == id && t.SessionID == sessionID }) {
			continue
		}
		current = append(current, domain.BackgroundWaitTask{SessionID: sessionID, RunID: runID, TaskID: id, Kind: "command", Awaited: true})
	}
	return storeBackgroundWaits(change, current)
}

func endBackgroundWaits(change *threadChange, sessionID domain.ProviderSessionID, ids []string) error {
	return (CommandPolicy{}).clearBackgroundWaits(change, sessionID, ids, true)
}

func (p CommandPolicy) clearBackgroundWaits(change *threadChange, sessionID domain.ProviderSessionID, ids []string, resumeGoal bool) error {
	current := slices.DeleteFunc(slices.Clone(change.proj.Thread.BackgroundWaits), func(t domain.BackgroundWaitTask) bool {
		return t.SessionID == sessionID && (ids == nil || slices.Contains(ids, t.TaskID))
	})
	if err := storeBackgroundWaits(change, current); err != nil {
		return err
	}
	if resumeGoal {
		if err := p.maybeStartGoalContinuation(change); err != nil {
			return err
		}
	}
	return settleWhenIdle(change)
}

func storeBackgroundWaits(change *threadChange, current []domain.BackgroundWaitTask) error {
	if slices.Equal(current, change.proj.Thread.BackgroundWaits) {
		return nil
	}
	return change.emit(domain.EventThreadBackgroundWaitsUpdated, ThreadBackgroundWaitsUpdatedPayload{BackgroundWaits: current}, nil, nil)
}

func (e *Runs) SendToUser(ctx context.Context, threadID domain.ThreadID, markdown string) (domain.TurnItemID, error) {
	scope := commandScope{BaseCommand: domain.NewBaseCommand(threadID, domain.CmdThreadSendToUser)}
	result, err := execute(ctx, e.commandExecutor, scope, func(state *commandState) (domain.TurnItemID, error) {
		return e.policy.DecideSendToUser(state.target, markdown)
	})
	return result.value, err
}

func (p CommandPolicy) DecideSendToUser(change *threadChange, markdown string) (domain.TurnItemID, error) {
	if change.proj.Thread.DeletedAt != nil {
		return "", ErrThreadDeleted
	}
	threadID := change.proj.Thread.ID
	if strings.TrimSpace(markdown) == "" {
		return "", fmt.Errorf("%w: message must not be empty", ErrCommandRejected)
	}
	if utf8.RuneCountInString(markdown) > 4000 {
		return "", fmt.Errorf("%w: message exceeds 4000 characters", ErrCommandRejected)
	}
	itemID := domain.TurnItemID(change.id("itm"))
	var runID *domain.RunID
	if active := p.ActiveRun(change.proj); active != nil {
		id := active.ID
		runID = &id
	}
	return itemID, change.emitItem(domain.TurnItem{
		ID:        itemID,
		Type:      domain.TurnItemSendToUser,
		ThreadID:  threadID,
		RunID:     runID,
		Status:    domain.TurnItemStatusCompleted,
		Text:      markdown,
		Markdown:  markdown,
		CreatedBy: domain.ActorAgent,
		UpdatedAt: change.now,
	})
}
