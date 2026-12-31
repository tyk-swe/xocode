package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/handoff"
	"github.com/tyk-swe/xocode/internal/provider"
)

func (w *Runs) handleProviderTurnStart(ctx context.Context, eff domain.OutboxEffect) error {
	var startRunID domain.RunID
	if eff.Request.RunID != nil {
		startRunID = *eff.Request.RunID
	}
	startCtx, cancelStart := context.WithCancel(ctx)
	defer w.worker.registerStartCancel(eff.ThreadID, startRunID, cancelStart)()

	proj, ok, err := w.threadsService.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok || proj.Thread.DeletedAt != nil {
		if startRunID != "" {
			w.pacer.RemoveWaiter(startRunID)
		}
		return err
	}
	if eff.Request.RunID == nil {
		return fmt.Errorf("provider-turn.start missing runId")
	}
	run := findRun(&proj, *eff.Request.RunID)
	if run == nil || domain.IsRunTerminal(run.Status) {
		w.pacer.RemoveWaiter(*eff.Request.RunID)
		return nil
	}
	if interruptRequested(&proj, run.ID) {
		w.pacer.RemoveWaiter(run.ID)
		return w.settleCancelledStart(ctx, eff, run.ID)
	}
	cwd, err := w.workspacesService.resolveThreadCwd(ctx, proj)
	if err != nil {
		return err
	}
	targetKind := WorkspaceTargetProjectRoot
	if strings.TrimSpace(proj.Thread.WorktreePath) != "" {
		targetKind = WorkspaceTargetWorktree
	}
	if err := CheckWorkspaceReachableFor(cwd, proj.Thread.ProjectID, targetKind); err != nil {
		return err
	}
	releaseLease, acquired := w.leases.TryAcquireShared(cwd)
	if !acquired {
		return errWorkspaceLeaseBusy
	}
	defer releaseLease()
	if run.IsContinuation() {
		return w.continueRun(ctx, proj, *run)
	}

	restarted := eff.Request.Type == domain.EffectProviderTurnRestart
	promptID := run.UserMessageID
	if restarted {
		promptID = *eff.Request.MessageID
	}
	userMsg := findMessage(&proj, promptID)
	if userMsg == nil {
		return fmt.Errorf("%s missing user message %s", eff.Request.Type, promptID)
	}
	fresh := run.FreshContext && !restarted

	if baseline, err := w.checkpointsService.ensureBaselineCheckpoint(startCtx, proj, cwd, ensureDefaultScope(&proj, cwd, w.now())); err == nil {
		proj = baseline
	}
	if startCtx.Err() != nil && ctx.Err() == nil {
		return w.settleCancelledStart(ctx, eff, run.ID)
	}

	modelSel := run.ModelSelection
	if modelSel.InstanceID == "" {
		modelSel = proj.Thread.ModelSelection
	}
	adapter, err := w.registry.MustGet(modelSel.InstanceID)
	if err != nil {
		return err
	}
	isDelegated := proj.Thread.Lineage.IsDelegatedTask()
	var launchReq delegatedLaunchRequest
	if isDelegated {
		var parentID domain.ThreadID
		if proj.Thread.Lineage.ParentThreadID != nil {
			parentID = *proj.Thread.Lineage.ParentThreadID
		}
		launchReq = delegatedLaunchRequest{
			RunID:          run.ID,
			ThreadID:       proj.Thread.ID,
			ParentThreadID: parentID,
		}
		if err := w.pacer.TryAcquireDelegated(modelSel.InstanceID, launchReq, w.now()); err != nil {
			return err
		}
	} else {
		w.pacer.AcquireForeground(modelSel.InstanceID, run.ID, w.now())
	}
	slotHeld := true
	defer func() {
		if slotHeld {
			w.pacer.ReleaseRun(run.ID)
		}
	}()
	handleStartPressure := func(startErr error) error {
		sig, ok := classifyProviderError(startErr, w.now())
		if !ok {
			return startErr
		}
		if isDelegated {
			slotHeld = false
			return w.pacer.DeferAfterStartPressure(modelSel.InstanceID, launchReq, sig, startErr, w.now())
		}
		w.pacer.RecordPressure(modelSel.InstanceID, sig, w.now())
		return startErr
	}
	effectiveRuntime := effectiveRunRuntimeMode(proj.Thread.RuntimeMode, run.RuntimeMode)
	effectiveInteraction := effectiveRunInteractionMode(proj.Thread.InteractionMode, run.InteractionMode)
	if run.RuntimeMode == nil {
		if mode, downgraded, err := w.runtimeService.EnforceAllowedRuntimeMode(ctx, proj.Thread.ID, adapter, &run.ID); err != nil {
			return err
		} else if downgraded {
			proj.Thread.RuntimeMode = mode
			effectiveRuntime = mode
		}
	}
	if !restarted {
		checkThread := proj.Thread
		checkThread.RuntimeMode = effectiveRuntime
		checkThread.InteractionMode = effectiveInteraction
		if err := withinPermissionCeiling(checkThread, run.PermissionCeiling); err != nil {
			return err
		}
	}
	runtimePolicy := provider.RuntimePolicy{
		RuntimeMode:     effectiveRuntime,
		InteractionMode: effectiveInteraction,
		Cwd:             cwd,
		AdditionalDirs:  slices.Clone(proj.Thread.AdditionalDirs),
	}

	providerCtx, cancelProvider := context.WithTimeout(startCtx, w.setupTimeout)
	defer cancelProvider()

	handle, pt, deliveries, rolledOver, err := w.prepareTurnSession(ctx, providerCtx, &proj, *run, promptID, restarted, fresh, adapter, modelSel, runtimePolicy, *userMsg)
	if err != nil {
		if startCtx.Err() != nil && ctx.Err() == nil {
			settleErr := w.settleCancelledStart(ctx, eff, run.ID)
			_ = w.sessions.DetachThread(context.WithoutCancel(ctx), proj.Thread.ID)
			return settleErr
		}
		return handleStartPressure(err)
	}

	prepared, found, err := w.threadsService.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !found {
		return err
	}
	preparedRun := findRun(&prepared, run.ID)
	if prepared.Thread.DeletedAt != nil ||
		preparedRun == nil ||
		domain.IsRunTerminal(preparedRun.Status) ||
		interruptRequested(&prepared, run.ID) ||
		(startCtx.Err() != nil && ctx.Err() == nil) {
		settleErr := w.settleCancelledStart(ctx, eff, run.ID)
		_ = w.sessions.DetachThread(context.WithoutCancel(ctx), proj.Thread.ID)
		return settleErr
	}
	appContext, deliveries := collectTurnContext(&prepared, *run, deliveries, *userMsg)
	if note, ok := goalContextNote(&prepared, *run); ok {
		appContext = append(appContext, note)
	}
	if run.OutputSchema != nil && run.Output == nil {
		note, err := outputInstructions(*run)
		if err != nil {
			return err
		}
		appContext = append(appContext, note)
	}

	attemptID := domain.NewRunAttemptID()
	if run.ActiveAttemptID != nil {
		attemptID = *run.ActiveAttemptID
	}
	rootNodeID := domain.NewNodeID()
	if run.RootNodeID != nil {
		rootNodeID = *run.RootNodeID
	}
	if err := w.runtimeService.bindRunProviderThread(ctx, proj.Thread.ID, run.ID, attemptID, handle.SessionID(), pt); err != nil {
		return err
	}

	startInput := func(targetPT domain.ProviderThread, notes []provider.AppContextNote) provider.StartTurnInput {
		return provider.StartTurnInput{
			AppThread:           proj.Thread,
			ThreadID:            proj.Thread.ID,
			RunID:               run.ID,
			RunOrdinal:          run.Ordinal,
			ProviderTurnOrdinal: countProviderTurnsForThread(&proj, targetPT.ID) + 1,
			AttemptID:           attemptID,
			RootNodeID:          rootNodeID,
			ProviderThread:      targetPT,
			Message: provider.TurnMessage{
				MessageID:      userMsg.ID,
				Text:           userMsg.Text,
				Attachments:    userMsg.Attachments,
				CreatedBy:      userMsg.CreatedBy,
				CreationSource: userMsg.CreationSource,
				SenderThreadID: userMsg.SenderThreadID,
			},
			ModelSelection: modelSel,
			RuntimePolicy:  runtimePolicy,
			AppContext:     notes,
		}
	}

	if err := handle.StartTurn(providerCtx, startInput(pt, appContext)); err != nil {
		if startCtx.Err() != nil && ctx.Err() == nil {
			settleErr := w.settleCancelledStart(ctx, eff, run.ID)
			_ = w.sessions.DetachThread(context.WithoutCancel(ctx), proj.Thread.ID)
			return settleErr
		}
		if rolledOver || run.IsScheduledSession() || userMsg.IsSlashCommand() || !provider.IsContextOverflowError(err) {
			return handleStartPressure(err)
		}
		rolledOver = true
		nextAttemptID, nextNodeID, rbErr := w.rolloverConversationForRetry(ctx, proj.Thread.ID, run.ID, promptID, restarted, modelSel.InstanceID)
		if rbErr != nil {
			return rbErr
		}
		attemptID = nextAttemptID
		rootNodeID = nextNodeID
		_ = w.sessions.DetachThread(context.WithoutCancel(ctx), proj.Thread.ID)
		refreshed, ok, getErr := w.threadsService.GetThreadProjection(ctx, eff.ThreadID)
		if getErr != nil {
			return getErr
		}
		if !ok {
			return fmt.Errorf("%w: thread %s projection not found during overflow retry", ErrThreadNotFound, eff.ThreadID)
		}
		if refreshed.Thread.DeletedAt != nil {
			return ErrThreadDeleted
		}
		proj = refreshed
		if updatedRun := findRun(&proj, run.ID); updatedRun != nil {
			run = updatedRun
		}
		var prepErr error
		handle, pt, deliveries, _, prepErr = w.prepareTurnSession(ctx, providerCtx, &proj, *run, promptID, restarted, false, adapter, modelSel, runtimePolicy, *userMsg)
		if prepErr != nil {
			if startCtx.Err() != nil && ctx.Err() == nil {
				settleErr := w.settleCancelledStart(ctx, eff, run.ID)
				_ = w.sessions.DetachThread(context.WithoutCancel(ctx), proj.Thread.ID)
				return settleErr
			}
			return handleStartPressure(prepErr)
		}
		prepared, ok, getErr = w.threadsService.GetThreadProjection(ctx, eff.ThreadID)
		if getErr != nil {
			return getErr
		}
		if !ok {
			return fmt.Errorf("%w: thread %s projection not found during overflow retry", ErrThreadNotFound, eff.ThreadID)
		}
		retryRun := findRun(&prepared, run.ID)
		if prepared.Thread.DeletedAt != nil ||
			retryRun == nil ||
			domain.IsRunTerminal(retryRun.Status) ||
			interruptRequested(&prepared, run.ID) ||
			(startCtx.Err() != nil && ctx.Err() == nil) {
			settleErr := w.settleCancelledStart(ctx, eff, run.ID)
			_ = w.sessions.DetachThread(context.WithoutCancel(ctx), proj.Thread.ID)
			return settleErr
		}
		appContext, deliveries = collectTurnContext(&prepared, *run, deliveries, *userMsg)
		if note, ok := goalContextNote(&prepared, *run); ok {
			appContext = append(appContext, note)
		}
		if run.OutputSchema != nil && run.Output == nil {
			note, noteErr := outputInstructions(*run)
			if noteErr != nil {
				return noteErr
			}
			appContext = append(appContext, note)
		}
		if bindErr := w.runtimeService.bindRunProviderThread(ctx, proj.Thread.ID, run.ID, attemptID, handle.SessionID(), pt); bindErr != nil {
			return bindErr
		}
		if retryErr := handle.StartTurn(providerCtx, startInput(pt, appContext)); retryErr != nil {
			if startCtx.Err() != nil && ctx.Err() == nil {
				settleErr := w.settleCancelledStart(ctx, eff, run.ID)
				_ = w.sessions.DetachThread(context.WithoutCancel(ctx), proj.Thread.ID)
				return settleErr
			}
			return handleStartPressure(retryErr)
		}
	}
	slotHeld = false
	if len(deliveries) == 0 && !restarted {
		return nil
	}
	persistCtx := context.WithoutCancel(ctx)
	if err := w.updateThread(persistCtx, proj.Thread.ID, func(change *threadChange) error {
		if restarted {
			if err := markSteerDelivered(change, promptID); err != nil {
				return err
			}
		}
		for _, delivery := range deliveries {
			if err := delivery.record(change, run.ID, pt); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		w.recordPersistenceFailure(err)
	}
	return nil
}

func (w *Runs) prepareTurnSession(
	ctx context.Context,
	providerCtx context.Context,
	proj *domain.ThreadProjection,
	run domain.Run,
	promptID domain.MessageID,
	restarted bool,
	fresh bool,
	adapter provider.ProviderAdapter,
	modelSel domain.ModelSelection,
	runtimePolicy provider.RuntimePolicy,
	userMsg domain.ConversationMessage,
) (provider.SessionHandle, domain.ProviderThread, []contextDelivery, bool, error) {
	var (
		pt           domain.ProviderThread
		ptResolved   bool
		deliveries   []contextDelivery
		handle       provider.SessionHandle
		isNewSession bool
		err          error
	)

	existing := activeProviderThreadForAdapter(proj, adapter, w.registry)
	current := resolveEffectProviderThread(proj, nil)
	returning := current != nil && current.ScheduledSession && !run.IsScheduledSession()
	if restarted && run.IsScheduledSession() {
		existing = current
	} else if fresh || ((current == nil || returning) && pendingContext(proj) != nil) {
		existing = nil
	}
	if fresh || userMsg.IsCompactCommand() {
		w.bgCompaction.Invalidate(proj.Thread.ID)
	}
	rolledOver := countAttemptsForRun(proj, run.ID) > 1
	if existing != nil && !rolledOver && !restarted && !fresh && !run.IsScheduledSession() && !userMsg.IsSlashCommand() && pendingContext(proj) == nil && w.bgCompaction != nil {
		prevRunID := previousStartedNonScheduledRunID(proj, run.ID)
		expected := buildCompactionRevision(proj, *existing, prevRunID, run.ID)
		if prepared, ok := w.bgCompaction.TakeReady(proj.Thread.ID, expected); ok {
			if adoptedHandle, adoptedPT, adopted := w.adoptPreparedCompaction(ctx, providerCtx, proj, run, adapter, modelSel, runtimePolicy, *existing, prepared); adopted {
				return adoptedHandle, adoptedPT, nil, rolledOver, nil
			}
		}
	}
	if existing != nil && !rolledOver && !run.IsScheduledSession() && !userMsg.IsSlashCommand() &&
		exceedsRemainingContext(existing.ContextUsage, userMsg) {
		if err := w.rolloverConversation(ctx, proj.Thread.ID, run.ID, promptID, restarted, modelSel.InstanceID); err != nil {
			return nil, pt, nil, false, err
		}
		_ = w.sessions.DetachThread(providerCtx, proj.Thread.ID)
		existing = nil
		rolledOver = true
	}
	if fresh || returning || conversationRetired(proj, modelSel.InstanceID) {
		_ = w.sessions.DetachThread(providerCtx, proj.Thread.ID)
	}

	if pending := pendingContext(proj); pending != nil && resolvedNatively(*pending) && !fresh && !run.IsScheduledSession() {
		fork, err := w.transfersService.forkPendingContext(providerCtx, *pending, forkTarget{
			thread:  proj.Thread,
			adapter: adapter,
			model:   modelSel,
			policy:  runtimePolicy,
		})
		if err != nil {
			return nil, pt, nil, rolledOver, err
		}
		handle, isNewSession = fork.handle, fork.newSession
		if fork.providerThread != nil {
			pt, ptResolved = *fork.providerThread, true
			deliveries = []contextDelivery{{transfer: pending.ID, outcome: domain.ContextTransferConsumed}}
		} else if err := w.updateThread(ctx, proj.Thread.ID, func(change *threadChange) error {
			return fallBackToPortable(change, pending.ID, fork.fallback)
		}); err != nil {
			return nil, pt, nil, rolledOver, err
		}
	}

	if handle == nil {
		var existingNative string
		if existing != nil && existing.NativeThreadRef != nil {
			existingNative = existing.NativeThreadRef.NativeID
		}
		thread := proj.Thread
		handle, isNewSession, err = w.sessions.EnsureSession(providerCtx, proj.Thread.ID, adapter, provider.OpenSessionInput{
			AppThread:           &thread,
			ThreadID:            proj.Thread.ID,
			ModelSelection:      modelSel,
			RuntimePolicy:       runtimePolicy,
			InitialNativeThread: existingNative,
		})
		if err != nil {
			return nil, pt, nil, rolledOver, err
		}
	}
	if isNewSession {
		if err := w.runtimeService.recordProviderSessionAttached(ctx, proj.Thread.ID, handle.ProviderSession()); err != nil {
			return nil, pt, nil, rolledOver, err
		}
	}

	if !ptResolved {
		tools := w.sessions.ToolsFor(handle, proj.Thread)
		ensure := provider.EnsureThreadInput{
			Tools:          tools,
			ThreadID:       proj.Thread.ID,
			Title:          proj.Thread.Title,
			ModelSelection: modelSel,
			RuntimePolicy:  runtimePolicy,
		}
		if existing == nil {
			pt, err = handle.EnsureThread(providerCtx, ensure)
		} else {
			crossInstanceReattach := existing.ProviderInstanceID != modelSel.InstanceID
			pt, err = handle.ResumeThread(providerCtx, provider.ResumeThreadInput{
				ProviderThread: *existing,
				ThreadID:       proj.Thread.ID,
				ModelSelection: &modelSel,
				RuntimePolicy:  &runtimePolicy,
				Tools:          tools,
			})
			if shouldFallbackToPortableOnResumeError(err, crossInstanceReattach) || (!rolledOver && provider.IsContextOverflowError(err)) {
				resumeErr := err
				overflowResume := !crossInstanceReattach && provider.IsContextOverflowError(resumeErr)
				if err := w.updateThread(ctx, proj.Thread.ID, func(change *threadChange) error {
					history := historyWithout(*change.proj, run.ID)
					if restarted {
						history = historyWithoutMessage(*change.proj, promptID)
					}
					reason := ""
					if overflowResume {
						reason = domain.HandoffReasonContextOverflow
					}
					if err := w.transfersService.rebuildConversationWithReason(change, modelSel.InstanceID, history, reason); err != nil {
						return err
					}
					if crossInstanceReattach {
						return change.emit(domain.EventTurnItemUpdated, domain.TurnItem{
							ID:        domain.NewTurnItemID(),
							Type:      domain.TurnItemSystemNotice,
							ThreadID:  proj.Thread.ID,
							RunID:     &run.ID,
							Status:    domain.TurnItemStatusCompleted,
							Text:      fmt.Sprintf("Native resume on %s failed (%v); fell back to portable context handoff.", modelSel.InstanceID, resumeErr),
							UpdatedAt: change.now,
						}, &run.ID, nil)
					}
					if overflowResume {
						return change.emitItem(domain.TurnItem{
							ID:          domain.NewTurnItemID(),
							Type:        domain.TurnItemSystemNotice,
							ThreadID:    proj.Thread.ID,
							RunID:       &run.ID,
							Status:      domain.TurnItemStatusCompleted,
							Text:        "Context window overflowed while resuming the session; summarized earlier history and started a fresh session.",
							NoticeLevel: "warning",
							CreatedBy:   domain.ActorSystem,
							CompletedAt: &change.now,
							UpdatedAt:   change.now,
						})
					}
					return nil
				}); err != nil {
					return nil, pt, nil, rolledOver, err
				}
				rolledOver = true
				pt, err = handle.EnsureThread(providerCtx, ensure)
			}
		}
		if err != nil {
			return nil, pt, nil, rolledOver, err
		}
	}
	return handle, pt, deliveries, rolledOver, nil
}

func (w *Runs) adoptPreparedCompaction(
	ctx context.Context,
	providerCtx context.Context,
	proj *domain.ThreadProjection,
	run domain.Run,
	adapter provider.ProviderAdapter,
	modelSel domain.ModelSelection,
	runtimePolicy provider.RuntimePolicy,
	existing domain.ProviderThread,
	prepared provider.PreparedCompaction,
) (provider.SessionHandle, domain.ProviderThread, bool) {
	if prepared.ProviderThread.NativeThreadRef == nil {
		return nil, domain.ProviderThread{}, false
	}
	compactedNativeID := strings.TrimSpace(prepared.ProviderThread.NativeThreadRef.NativeID)
	existingNativeID := ""
	if existing.NativeThreadRef != nil {
		existingNativeID = strings.TrimSpace(existing.NativeThreadRef.NativeID)
	}
	if compactedNativeID == "" || compactedNativeID == existingNativeID {
		return nil, domain.ProviderThread{}, false
	}

	_ = w.sessions.DetachThread(providerCtx, proj.Thread.ID)
	thread := proj.Thread
	handle, isNewSession, err := w.sessions.EnsureSession(providerCtx, proj.Thread.ID, adapter, provider.OpenSessionInput{
		AppThread:           &thread,
		ThreadID:            proj.Thread.ID,
		ModelSelection:      modelSel,
		RuntimePolicy:       runtimePolicy,
		InitialNativeThread: compactedNativeID,
	})
	if err != nil {
		slog.WarnContext(ctx, "failed to open session for prepared background compaction; falling back to live session",
			"thread_id", proj.Thread.ID,
			"provider_thread_id", existing.ID,
			"error", err,
		)
		return nil, domain.ProviderThread{}, false
	}

	tools := w.sessions.ToolsFor(handle, proj.Thread)
	resumedPT, err := handle.ResumeThread(providerCtx, provider.ResumeThreadInput{
		ProviderThread: prepared.ProviderThread,
		ThreadID:       proj.Thread.ID,
		ModelSelection: &modelSel,
		RuntimePolicy:  &runtimePolicy,
		Tools:          tools,
	})
	if err != nil {
		slog.WarnContext(ctx, "failed to resume prepared background compaction; falling back to live session",
			"thread_id", proj.Thread.ID,
			"provider_thread_id", existing.ID,
			"compacted_provider_thread_id", prepared.ProviderThread.ID,
			"error", err,
		)
		_ = w.sessions.DetachThread(context.WithoutCancel(ctx), proj.Thread.ID)
		return nil, domain.ProviderThread{}, false
	}

	if isNewSession {
		if err := w.runtimeService.recordProviderSessionAttached(ctx, proj.Thread.ID, handle.ProviderSession()); err != nil {
			slog.WarnContext(ctx, "failed to record session for prepared background compaction; falling back to live session",
				"thread_id", proj.Thread.ID,
				"error", err,
			)
			_ = w.sessions.DetachThread(context.WithoutCancel(ctx), proj.Thread.ID)
			return nil, domain.ProviderThread{}, false
		}
	}

	if err := w.updateThread(ctx, proj.Thread.ID, func(change *threadChange) error {
		if prev := findProviderThread(change.proj, existing.ID); prev != nil && !isRetired(*prev) {
			archived := *prev
			archived.Status = domain.ProviderThreadArchived
			archived.UpdatedAt = change.now
			if err := change.emit(domain.EventProviderThreadUpdated, archived, &run.ID, nil); err != nil {
				return err
			}
		}
		if resumedPT.AppThreadID == nil {
			tid := proj.Thread.ID
			resumedPT.AppThreadID = &tid
		}
		if err := change.emit(domain.EventProviderThreadUpdated, resumedPT, &run.ID, nil); err != nil {
			return err
		}
		return change.emitItem(domain.TurnItem{
			ID:               domain.NewTurnItemID(),
			Type:             domain.TurnItemCompaction,
			ThreadID:         proj.Thread.ID,
			RunID:            &run.ID,
			ProviderThreadID: &resumedPT.ID,
			Status:           domain.TurnItemStatusCompleted,
			Text:             "Context compacted in background",
			CreatedBy:        domain.ActorSystem,
			CompletedAt:      &change.now,
			UpdatedAt:        change.now,
		})
	}); err != nil {
		slog.WarnContext(ctx, "failed to persist prepared background compaction handoff; falling back to live session",
			"thread_id", proj.Thread.ID,
			"error", err,
		)
		_ = w.sessions.DetachThread(context.WithoutCancel(ctx), proj.Thread.ID)
		return nil, domain.ProviderThread{}, false
	}

	return handle, resumedPT, true
}

func (w *Runs) rolloverConversation(
	ctx context.Context,
	threadID domain.ThreadID,
	runID domain.RunID,
	promptID domain.MessageID,
	restarted bool,
	instanceID domain.ProviderInstanceID,
) error {
	return w.updateThread(ctx, threadID, func(change *threadChange) error {
		history := historyWithout(*change.proj, runID)
		if restarted {
			history = historyWithoutMessage(*change.proj, promptID)
		}
		if err := w.transfersService.rebuildConversationWithReason(change, instanceID, history, domain.HandoffReasonContextOverflow); err != nil {
			return err
		}
		return change.emitItem(domain.TurnItem{
			ID:          domain.NewTurnItemID(),
			Type:        domain.TurnItemSystemNotice,
			ThreadID:    threadID,
			RunID:       &runID,
			Status:      domain.TurnItemStatusCompleted,
			Text:        "Context window capacity reached; summarized earlier history into a fresh session before sending the turn.",
			NoticeLevel: "warning",
			CreatedBy:   domain.ActorSystem,
			CompletedAt: &change.now,
			UpdatedAt:   change.now,
		})
	})
}

func (w *Runs) rolloverConversationForRetry(
	ctx context.Context,
	threadID domain.ThreadID,
	runID domain.RunID,
	promptID domain.MessageID,
	restarted bool,
	instanceID domain.ProviderInstanceID,
) (domain.RunAttemptID, domain.NodeID, error) {
	var (
		nextAttemptID domain.RunAttemptID
		nextNodeID    domain.NodeID
	)
	err := w.updateThread(ctx, threadID, func(change *threadChange) error {
		history := historyWithout(*change.proj, runID)
		if restarted {
			history = historyWithoutMessage(*change.proj, promptID)
		}
		if err := w.transfersService.rebuildConversationWithReason(change, instanceID, history, domain.HandoffReasonContextOverflow); err != nil {
			return err
		}
		if err := change.emitItem(domain.TurnItem{
			ID:          domain.NewTurnItemID(),
			Type:        domain.TurnItemSystemNotice,
			ThreadID:    threadID,
			RunID:       &runID,
			Status:      domain.TurnItemStatusCompleted,
			Text:        "Context window overflowed; summarized earlier conversation history and retrying the turn.",
			NoticeLevel: "warning",
			CreatedBy:   domain.ActorSystem,
			CompletedAt: &change.now,
			UpdatedAt:   change.now,
		}); err != nil {
			return err
		}
		currentRun := findRun(change.proj, runID)
		if currentRun == nil {
			return fmt.Errorf("run %s not found for overflow rollover", runID)
		}
		var err error
		nextAttemptID, nextNodeID, err = supersedeAttemptForRecovery(change, *currentRun)
		return err
	})
	return nextAttemptID, nextNodeID, err
}

func exceedsRemainingContext(usage *domain.TokenUsage, msg domain.ConversationMessage) bool {
	if usage == nil || usage.UsedTokens <= 0 || usage.MaxTokens == nil || *usage.MaxTokens <= 0 {
		return false
	}
	estimated := handoff.EstimateTurnTokens(msg.Text, msg.Attachments, nil)
	return usage.UsedTokens+estimated > *usage.MaxTokens
}

func countAttemptsForRun(proj *domain.ThreadProjection, runID domain.RunID) int {
	count := 0
	for _, attempt := range proj.Attempts {
		if attempt.RunID == runID {
			count++
		}
	}
	return count
}

func shouldFallbackToPortableOnResumeError(err error, crossInstanceReattach bool) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, provider.ErrNativeThreadUnavailable) {
		return true
	}
	if !crossInstanceReattach {
		return false
	}
	if errors.Is(err, provider.ErrSessionStopped) ||
		errors.Is(err, provider.ErrThreadInUse) ||
		errors.Is(err, provider.ErrRequiresSignIn) ||
		errors.Is(err, provider.ErrInterruptTimeout) {
		return false
	}
	var ae *provider.AdapterError
	if errors.As(err, &ae) {
		if ae.Retryable {
			return false
		}
		switch ae.Class {
		case domain.FailureClassTransportError,
			domain.FailureClassUsageLimit,
			domain.FailureClassPermissionError:
			return false
		}
	}
	if errors.Is(err, provider.ErrUnsupported) {
		return true
	}
	lower := strings.ToLower(err.Error())
	for _, marker := range []string{
		"not found",
		"no rollout found",
		"no such session",
		"no such thread",
		"unknown session",
		"unknown thread",
		"session unavailable",
		"thread unavailable",
		"incompatible account",
		"different account",
		"cannot resume",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func collectTurnContext(
	prepared *domain.ThreadProjection,
	run domain.Run,
	deliveries []contextDelivery,
	message domain.ConversationMessage,
) ([]provider.AppContextNote, []contextDelivery) {
	if run.IsScheduledSession() {
		return nil, nil
	}
	var appContext []provider.AppContextNote
	if pending := pendingContext(prepared); pending != nil && len(deliveries) == 0 {
		history := transferHandoff(prepared, *pending)
		switch {
		case run.FreshContext:
			deliveries = []contextDelivery{{transfer: pending.ID, outcome: domain.ContextTransferSuperseded}}
		case history != nil && !message.IsSlashCommand():
			appContext = []provider.AppContextNote{handoff.FormatAppContextNote(history)}
			deliveries = []contextDelivery{{transfer: pending.ID, handoff: &history.ID, outcome: domain.ContextTransferConsumed}}
		}
	}
	if run.FreshContext {
		for _, merged := range pendingMergeBacks(prepared) {
			deliveries = append(deliveries, contextDelivery{transfer: merged.ID, outcome: domain.ContextTransferSuperseded})
		}
		if len(prepared.Thread.CancelledBackgroundWork) > 0 {
			deliveries = append(deliveries, contextDelivery{clearCancelledBackgroundWork: true})
		}
	} else if !message.IsSlashCommand() {
		for _, merged := range pendingMergeBacks(prepared) {
			history := transferHandoff(prepared, merged)
			if history == nil {
				continue
			}
			appContext = append(appContext, handoff.FormatAppContextNote(history))
			deliveries = append(deliveries, contextDelivery{transfer: merged.ID, handoff: &history.ID, outcome: domain.ContextTransferConsumed})
		}
		if note, ok := formatCancelledBackgroundWorkNote(prepared.Thread.CancelledBackgroundWork); ok {
			appContext = append(appContext, note)
			deliveries = append(deliveries, contextDelivery{clearCancelledBackgroundWork: true})
		}
	}
	return appContext, deliveries
}

func resolveEffectProviderThread(proj *domain.ThreadProjection, run *domain.Run) *domain.ProviderThread {
	if run != nil && run.ProviderThreadID != nil {
		if pt := findProviderThread(proj, *run.ProviderThreadID); pt != nil {
			return pt
		}
	}
	if proj.Thread.ActiveProviderThreadID != nil {
		return findProviderThread(proj, *proj.Thread.ActiveProviderThreadID)
	}
	return nil
}

func (w *Runs) handleProviderTurnSteer(ctx context.Context, eff domain.OutboxEffect) error {
	proj, ok, err := w.threadsService.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok || proj.Thread.DeletedAt != nil {
		return err
	}
	handle, live := w.sessions.GetByThread(eff.ThreadID)
	if !live {
		return provider.ErrSessionStopped
	}
	if eff.Request.MessageID == nil {
		return fmt.Errorf("provider-turn.steer missing messageId")
	}
	msg := findMessage(&proj, *eff.Request.MessageID)
	if msg == nil {
		return fmt.Errorf("provider-turn.steer missing message %s", *eff.Request.MessageID)
	}
	run := w.resolveTargetRun(&proj, eff.Request.RunID)
	if run == nil || !domain.IsRunActive(run.Status) || interruptRequested(&proj, run.ID) {
		return provider.ErrSteerDeclined
	}
	pt := resolveEffectProviderThread(&proj, run)
	turnID := findActiveProviderTurnID(&proj, run)
	if pt == nil || turnID == "" {
		return provider.ErrSteerDeclined
	}

	steerCtx, cancelSteer := context.WithTimeout(ctx, w.setupTimeout)
	defer cancelSteer()
	return handle.SteerTurn(steerCtx, provider.SteerTurnInput{
		ThreadID:       eff.ThreadID,
		RunID:          run.ID,
		ProviderThread: *pt,
		ProviderTurnID: turnID,
		Message: provider.TurnMessage{
			MessageID:      msg.ID,
			Text:           msg.Text,
			Attachments:    msg.Attachments,
			CreatedBy:      msg.CreatedBy,
			CreationSource: msg.CreationSource,
		},
		ModelSelection: eff.Request.ModelSelection,
	})
}

func (w *Runs) handleProviderTurnInterrupt(ctx context.Context, eff domain.OutboxEffect) error {
	proj, ok, err := w.threadsService.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok {
		return err
	}
	run := w.resolveTargetRun(&proj, eff.Request.RunID)
	if run == nil {
		return nil
	}
	if domain.IsRunTerminal(run.Status) || run.Status == domain.RunStatusWaiting {
		return w.runtimeService.handleProviderSubagentsStop(ctx, eff)
	}
	if _, requested := proj.StopRequest(run.ID); !requested {
		return nil
	}
	handle, live := w.sessions.GetByThread(eff.ThreadID)
	if !live {
		return provider.ErrSessionStopped
	}

	var pt domain.ProviderThread
	if found := resolveEffectProviderThread(&proj, run); found != nil {
		pt = *found
	}
	turnID := findActiveProviderTurnID(&proj, run)
	if turnID == "" && eff.Request.ProviderTurnID != nil {
		turnID = *eff.Request.ProviderTurnID
	}

	stopCtx, cancelStop := context.WithTimeout(ctx, w.interruptTimeout)
	defer cancelStop()
	stopErr := w.awaitStop(stopCtx, eff.ThreadID, run.ID, handle.InterruptTurn(stopCtx, provider.InterruptTurnInput{
		ProviderThread: pt,
		ProviderTurnID: turnID,
	}))
	if ctx.Err() == nil && (errors.Is(stopErr, provider.ErrInterruptTimeout) || errors.Is(stopErr, context.DeadlineExceeded)) {
		return w.markStopUnresponsive(ctx, eff, run.ID)
	}
	return stopErr
}

func (w *Runs) awaitStop(stopCtx context.Context, threadID domain.ThreadID, runID domain.RunID, interruptErr error) error {
	if interruptErr != nil && !isNonRetryableInterruptError(interruptErr) {
		return interruptErr
	}
	_, err := w.threadsService.WaitForCondition(stopCtx, threadID, func(latest domain.ThreadProjection) bool {
		return !stopPending(findRun(&latest, runID))
	})
	return err
}

func isNonRetryableInterruptError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "not active") ||
		strings.Contains(lower, "already interrupted") ||
		strings.Contains(lower, "already stopped")
}

func (w *Runs) settleCancelledStart(ctx context.Context, eff domain.OutboxEffect, runID domain.RunID) error {
	persistCtx := context.WithoutCancel(ctx)
	cmdID := domain.CommandID(fmt.Sprintf("cmd_start_cancel_%s", eff.ID))
	_, err := w.amendThread(persistCtx, eff.ThreadID, cmdID, domain.CmdRunInterrupt, func(change *threadChange) error {
		if change.proj.Thread.DeletedAt != nil {
			return nil
		}
		run := findRun(change.proj, runID)
		if run == nil || domain.IsRunTerminal(run.Status) || !interruptRequested(change.proj, runID) {
			return nil
		}
		return w.policy.concludeRun(change, runID, runOutcome{
			status: domain.RunStatusInterrupted,
			reason: "Interrupted before provider turn started",
		})
	})
	return err
}
