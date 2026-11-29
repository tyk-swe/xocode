package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/handoff"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/store"
)

const (
	defaultWorkerCount        = 4
	defaultWorkerPollInterval = 40 * time.Millisecond
	maxEffectRetryAttempts    = 3
)

// EffectOutcome represents structured feedback from an EffectWorker execution back into the Engine.
type EffectOutcome struct {
	EffectID      domain.EffectID
	ThreadID      domain.ThreadID
	Type          domain.OutboxEffectType
	Succeeded     bool
	RunID         *domain.RunID
	AttemptID     *domain.RunAttemptID
	MessageID     *domain.MessageID
	SteerDeclined bool
	Error         string
	Failure       *domain.ProviderFailure
}

// EffectWorker executes persisted SQLite outbox effects across per-thread ordered FIFO lanes.
type EffectWorker struct {
	engine       *Engine
	workerCount  int
	pollInterval time.Duration

	wakeCh chan struct{}

	mu      sync.Mutex
	started bool
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

func newEffectWorker(engine *Engine, workerCount int, pollInterval time.Duration) *EffectWorker {
	if workerCount <= 0 {
		workerCount = defaultWorkerCount
	}
	if pollInterval <= 0 {
		pollInterval = defaultWorkerPollInterval
	}
	return &EffectWorker{
		engine:       engine,
		workerCount:  workerCount,
		pollInterval: pollInterval,
		wakeCh:       make(chan struct{}, 1),
	}
}

// Wake signals worker loops to immediately claim pending outbox effects.
func (w *EffectWorker) Wake() {
	select {
	case w.wakeCh <- struct{}{}:
	default:
	}
}

// Start launches the background worker goroutines.
func (w *EffectWorker) Start(parentCtx context.Context) {
	w.mu.Lock()
	if w.started {
		w.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(parentCtx)
	w.cancel = cancel
	w.started = true
	w.mu.Unlock()

	for i := 0; i < w.workerCount; i++ {
		workerID := fmt.Sprintf("worker-%d", i+1)
		w.wg.Add(1)
		go w.loop(ctx, workerID)
	}
	w.Wake()
}

// Stop cancels all worker loops and waits for in-flight effects to exit cleanly.
func (w *EffectWorker) Stop() {
	w.mu.Lock()
	if !w.started {
		w.mu.Unlock()
		return
	}
	cancel := w.cancel
	w.started = false
	w.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	w.wg.Wait()
}

func (w *EffectWorker) loop(ctx context.Context, workerID string) {
	defer w.wg.Done()
	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()

	for {
		claimed, err := w.claimAndExecuteOnce(ctx, workerID)
		if err != nil && ctx.Err() != nil {
			return
		}
		if claimed {
			// Immediately try claiming next available effect on this or another thread lane.
			continue
		}

		select {
		case <-ctx.Done():
			return
		case <-w.wakeCh:
		case <-ticker.C:
		}
	}
}

func (w *EffectWorker) claimAndExecuteOnce(ctx context.Context, workerID string) (bool, error) {
	eff, ok, err := w.engine.store.Outbox().ClaimNext(ctx, workerID, w.engine.now())
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}

	execErr := w.executeEffect(ctx, eff)
	now := w.engine.now()
	if execErr == nil {
		_, _ = w.engine.store.Outbox().Succeed(ctx, eff.ID, workerID, now)
		// Completing an effect on a thread lane may unblock the next FIFO effect on that lane.
		w.Wake()
		return true, nil
	}

	// Determine whether the failure is retryable.
	if isRetryableEffectError(eff, execErr) && eff.AttemptCount < maxEffectRetryAttempts && ctx.Err() == nil {
		backoff := time.Duration(eff.AttemptCount) * 50 * time.Millisecond
		_, _ = w.engine.store.Outbox().Retry(ctx, eff.ID, workerID, execErr.Error(), backoff, now)
		return true, nil
	}

	_, _ = w.engine.store.Outbox().Fail(ctx, eff.ID, workerID, execErr.Error(), now)
	w.reportTerminalEffectFailure(ctx, eff, execErr)
	w.Wake()
	return true, nil
}

func isRetryableEffectError(eff domain.OutboxEffect, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, provider.ErrUnsupported) ||
		errors.Is(err, provider.ErrSteerUnsupported) ||
		errors.Is(err, provider.ErrSteerDeclined) ||
		errors.Is(err, provider.ErrRollbackUnsupported) ||
		errors.Is(err, provider.ErrForkUnsupported) ||
		errors.Is(err, ErrThreadNotFound) ||
		errors.Is(err, ErrThreadDeleted) ||
		errors.Is(err, ErrCapabilityUnsupported) ||
		errors.Is(err, checkpoint.ErrSharedWorkspace) {
		return false
	}
	var adapterErr *provider.AdapterError
	if errors.As(err, &adapterErr) {
		return adapterErr.Retryable
	}
	// Do not blindly retry provider-turn.start to avoid duplicating prompts on ambiguous failures.
	if eff.Request.Type == domain.EffectProviderTurnStart ||
		eff.Request.Type == domain.EffectProviderTurnSteer ||
		eff.Request.Type == domain.EffectProviderTurnInterrupt ||
		eff.Request.Type == domain.EffectRuntimeRequestRespond ||
		eff.Request.Type == domain.EffectProviderThreadRollback {
		return false
	}
	return true
}

func (w *EffectWorker) reportTerminalEffectFailure(ctx context.Context, eff domain.OutboxEffect, execErr error) {
	if ctx.Err() != nil {
		return
	}
	failure := classifyFailure(execErr)
	steerDeclined := eff.Request.Type == domain.EffectProviderTurnSteer &&
		(errors.Is(execErr, provider.ErrSteerDeclined) || errors.Is(execErr, provider.ErrSessionStopped))
	_ = w.engine.RecordEffectOutcome(ctx, EffectOutcome{
		EffectID:      eff.ID,
		ThreadID:      eff.ThreadID,
		Type:          eff.Request.Type,
		Succeeded:     false,
		RunID:         eff.Request.RunID,
		MessageID:     eff.Request.MessageID,
		SteerDeclined: steerDeclined,
		Error:         execErr.Error(),
		Failure:       &failure,
	})
}

func classifyFailure(err error) domain.ProviderFailure {
	var adapterErr *provider.AdapterError
	if errors.As(err, &adapterErr) {
		return adapterErr.ToProviderFailure()
	}
	retryable := false
	return domain.ProviderFailure{
		Class:     domain.FailureClassProviderError,
		Message:   err.Error(),
		Retryable: &retryable,
	}
}

func (w *EffectWorker) executeEffect(ctx context.Context, eff domain.OutboxEffect) error {
	switch eff.Request.Type {
	case domain.EffectProviderTurnStart:
		return w.handleProviderTurnStart(ctx, eff)
	case domain.EffectProviderTurnSteer:
		return w.handleProviderTurnSteer(ctx, eff)
	case domain.EffectProviderTurnInterrupt:
		return w.handleProviderTurnInterrupt(ctx, eff)
	case domain.EffectProviderSessionDetach:
		return w.handleProviderSessionDetach(ctx, eff)
	case domain.EffectProviderApplyModelSelection:
		return w.handleApplyModelSelection(ctx, eff)
	case domain.EffectProviderApplyThreadTitle:
		return nil
	case domain.EffectRuntimeRequestRespond:
		return w.handleRuntimeRequestRespond(ctx, eff)
	case domain.EffectCheckpointCapture:
		return w.handleCheckpointCapture(ctx, eff)
	case domain.EffectProviderThreadRollback:
		return w.handleProviderThreadRollback(ctx, eff)
	case domain.EffectDelegatedTasksStop:
		return w.handleDelegatedTasksStop(ctx, eff)
	case domain.EffectThreadContentPurge:
		return w.handleThreadContentPurge(ctx, eff)
	case domain.EffectWorktreeCleanup:
		return w.handleWorktreeCleanup(ctx, eff)
	default:
		return fmt.Errorf("effect worker: unsupported effect type %q", eff.Request.Type)
	}
}

func (w *EffectWorker) resolveThreadCwd(ctx context.Context, proj domain.ThreadProjection) (string, error) {
	if strings.TrimSpace(proj.Thread.WorktreePath) != "" {
		return proj.Thread.WorktreePath, nil
	}
	if proj.Thread.ProjectID != "" {
		p, ok, err := w.engine.store.Projects().Get(ctx, proj.Thread.ProjectID, true)
		if err != nil {
			return "", err
		}
		if ok && strings.TrimSpace(p.WorkspaceRoot) != "" {
			return p.WorkspaceRoot, nil
		}
	}
	return ".", nil
}

func (w *EffectWorker) handleProviderTurnStart(ctx context.Context, eff domain.OutboxEffect) error {
	proj, ok, err := w.engine.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil {
		return err
	}
	if !ok || proj.Thread.DeletedAt != nil {
		return nil
	}

	if eff.Request.RunID == nil {
		return fmt.Errorf("provider-turn.start missing runId")
	}
	run := findRun(&proj, *eff.Request.RunID)
	if run == nil {
		return nil
	}
	if domain.IsRunTerminal(run.Status) {
		return nil
	}

	userMsg := findMessage(&proj, run.UserMessageID)
	if userMsg == nil {
		return fmt.Errorf("provider-turn.start missing user message %s", run.UserMessageID)
	}

	cwd, err := w.resolveThreadCwd(ctx, proj)
	if err != nil {
		return err
	}

	// Capture baseline checkpoint (ordinal 0) before the first turn modifies workspace files.
	if !w.engine.disableCheckpoints && w.engine.checkpoints != nil && !hasBaselineCheckpoint(&proj) {
		if baseCP, capErr := w.engine.checkpoints.CaptureBaseline(ctx, cwd, string(proj.Thread.ID)); capErr == nil && baseCP != nil {
			scope := ensureDefaultScope(&proj, cwd, w.engine.now())
			zero := 0
			cp := domain.Checkpoint{
				ID:                 domain.NewCheckpointID(),
				ThreadID:           proj.Thread.ID,
				ScopeID:            scope.ID,
				NodeID:             scope.NodeID,
				OrdinalWithinScope: 0,
				AppRunOrdinal:      &zero,
				Ref:                domain.CheckpointRef(baseCP.Ref),
				CommitSHA:          baseCP.CommitOID,
				Status:             domain.CheckpointStatusReady,
				CapturedAt:         baseCP.CapturedAt,
			}
			_, _ = w.engine.Dispatch(ctx, domain.CheckpointCaptureCompleteCommand{
				BaseCommand: domain.BaseCommand{
					CommandID: domain.CommandID(fmt.Sprintf("cmd_cp_baseline_%s", proj.Thread.ID)),
					ThreadID:  proj.Thread.ID,
					Type:      domain.CmdCheckpointCaptureComplete,
				},
				Checkpoint: cp,
				Scope:      &scope,
			})
			// Reload projection with baseline captured.
			if refreshed, found, rerr := w.engine.GetThreadProjection(ctx, eff.ThreadID); rerr == nil && found {
				proj = refreshed
			}
		}
	}

	modelSel := run.ModelSelection
	if modelSel.InstanceID == "" {
		modelSel = proj.Thread.ModelSelection
	}
	adapter, err := w.engine.registry.MustGet(modelSel.InstanceID)
	if err != nil {
		return err
	}

	runtimePolicy := provider.RuntimePolicy{
		RuntimeMode:     proj.Thread.RuntimeMode,
		InteractionMode: proj.Thread.InteractionMode,
		Cwd:             cwd,
	}

	var (
		appContext    []provider.AppContextNote
		pt            domain.ProviderThread
		ptResolved    bool
		consumedXfrID *domain.ContextTransferID
		consumedHndID *domain.ContextHandoffID
		handle        provider.SessionHandle
		isNewSession  bool
	)

	// Check for unconsumed context transfer (from fork or mid-thread provider switch).
	pendingXfr := findUnconsumedTransfer(&proj)
	if pendingXfr != nil && pendingXfr.Resolution != nil {
		switch pendingXfr.Resolution.Strategy {
		case string(handoff.StrategyNativeFork):
			// Attempt native fork on the source adapter/session.
			srcProj, srcFound, srcErr := w.engine.GetThreadProjection(ctx, pendingXfr.SourceThreadID)
			if srcErr == nil && srcFound {
				var srcPT *domain.ProviderThread
				if srcProj.Thread.ActiveProviderThreadID != nil {
					srcPT = findProviderThread(&srcProj, *srcProj.Thread.ActiveProviderThreadID)
				}
				if srcPT != nil {
					// Reuse live source session when available so adapters with per-session state (e.g. MockAdapter)
					// see the source thread's messages immediately.
					var forkHandle provider.SessionHandle
					if sh, live := w.engine.sessions.GetByThread(srcProj.Thread.ID); live && sh.InstanceID() == adapter.InstanceID() {
						forkHandle = sh
					} else {
						forkHandle, isNewSession, err = w.engine.sessions.EnsureSession(ctx, proj.Thread.ID, adapter, provider.OpenSessionInput{
							ThreadID:       proj.Thread.ID,
							ModelSelection: modelSel,
							RuntimePolicy:  runtimePolicy,
						})
						if err != nil {
							return err
						}
					}

					forkInput := provider.ForkThreadInput{
						SourceProviderThread: *srcPT,
						SourceProviderTurns:  providerTurnsForThread(&srcProj, srcPT.ID),
						TargetThreadID:       proj.Thread.ID,
						ModelSelection:       &modelSel,
						RuntimePolicy:        &runtimePolicy,
					}
					if runID := pendingXfr.SourcePoint.RunID; runID != nil && adapter.Capabilities().Threads.CanForkFromTurn {
						forkInput.ProviderTurnID = nativeTurnOfRun(&srcProj, *runID, srcPT.ID)
					}
					if forkedPT, ferr := forkHandle.ForkThread(ctx, forkInput); ferr == nil {
						pt = forkedPT
						ptResolved = true
						id := pendingXfr.ID
						consumedXfrID = &id
						if adapter.Capabilities().Sessions.SupportsMultipleProviderThreadsPerSession {
							if bound, ok := w.engine.sessions.BindThreadToSession(proj.Thread.ID, forkHandle.SessionID()); ok {
								handle = bound
							}
						}
					} else {
						// Graceful fallback to portable handoff if native fork fails at runtime.
						fb := handoff.BuildHandoff(&srcProj, handoff.DefaultMaxHandoffChars)
						appContext = append(appContext, handoff.FormatAppContextNote(fb))
						id := pendingXfr.ID
						consumedXfrID = &id
					}
				}
			}

		case string(handoff.StrategyPortableContext):
			var h *domain.ContextHandoff
			if pendingXfr.Resolution.ContextHandoffID != nil {
				h = findContextHandoff(&proj, *pendingXfr.Resolution.ContextHandoffID)
			}
			if h == nil {
				h = findLatestReadyHandoff(&proj)
			}
			if h != nil && strings.TrimSpace(h.SummaryText) != "" {
				appContext = append(appContext, handoff.FormatAppContextNote(h))
				hid := h.ID
				consumedHndID = &hid
			}
			xid := pendingXfr.ID
			consumedXfrID = &xid
		}
	}

	// Ensure a live provider session for this thread.
	if handle == nil {
		var existingNative string
		if existingPT := activeProviderThread(&proj, modelSel.InstanceID); existingPT != nil && existingPT.NativeThreadRef != nil {
			existingNative = existingPT.NativeThreadRef.NativeID
		}
		handle, isNewSession, err = w.engine.sessions.EnsureSession(ctx, proj.Thread.ID, adapter, provider.OpenSessionInput{
			ThreadID:            proj.Thread.ID,
			ModelSelection:      modelSel,
			RuntimePolicy:       runtimePolicy,
			InitialNativeThread: existingNative,
		})
		if err != nil {
			return err
		}
	}

	if isNewSession {
		ps := handle.ProviderSession()
		_ = w.engine.recordProviderSessionAttached(ctx, proj.Thread.ID, ps)
	}

	// Ensure or resume provider-native thread inside the live session.
	if !ptResolved {
		existingPT := activeProviderThread(&proj, modelSel.InstanceID)
		if existingPT != nil && !run.FreshContext {
			pt, err = handle.ResumeThread(ctx, provider.ResumeThreadInput{
				ProviderThread: *existingPT,
				ThreadID:       proj.Thread.ID,
				ModelSelection: &modelSel,
				RuntimePolicy:  &runtimePolicy,
			})
			if err != nil {
				pt, err = handle.EnsureThread(ctx, provider.EnsureThreadInput{
					ThreadID:               proj.Thread.ID,
					Title:                  proj.Thread.Title,
					ModelSelection:         modelSel,
					RuntimePolicy:          runtimePolicy,
					ExistingProviderThread: existingPT,
				})
			}
		} else {
			pt, err = handle.EnsureThread(ctx, provider.EnsureThreadInput{
				ThreadID:             proj.Thread.ID,
				Title:                proj.Thread.Title,
				ModelSelection:       modelSel,
				RuntimePolicy:        runtimePolicy,
				ForceNewNativeThread: run.FreshContext,
			})
		}
		if err != nil {
			return err
		}
	}

	// Persist provider thread & bind to run/attempt + mark transfer/handoff consumed.
	attemptID := domain.NewRunAttemptID()
	if run.ActiveAttemptID != nil {
		attemptID = *run.ActiveAttemptID
	}
	rootNodeID := domain.NewNodeID()
	if run.RootNodeID != nil {
		rootNodeID = *run.RootNodeID
	}

	if err := w.engine.bindRunProviderThread(ctx, proj.Thread.ID, run.ID, attemptID, pt, consumedXfrID, consumedHndID); err != nil {
		return err
	}

	turnOrdinal := countProviderTurnsForThread(&proj, pt.ID) + 1
	startInput := provider.StartTurnInput{
		AppThread:           proj.Thread,
		ThreadID:            proj.Thread.ID,
		RunID:               run.ID,
		RunOrdinal:          run.Ordinal,
		ProviderTurnOrdinal: turnOrdinal,
		AttemptID:           attemptID,
		RootNodeID:          rootNodeID,
		ProviderThread:      pt,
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
		AppContext:     appContext,
	}

	if err := handle.StartTurn(ctx, startInput); err != nil {
		return err
	}
	return nil
}

func (w *EffectWorker) handleProviderTurnSteer(ctx context.Context, eff domain.OutboxEffect) error {
	proj, ok, err := w.engine.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil {
		return err
	}
	if !ok || proj.Thread.DeletedAt != nil {
		return nil
	}

	handle, live := w.engine.sessions.GetByThread(eff.ThreadID)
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

	var run *domain.Run
	if eff.Request.RunID != nil {
		run = findRun(&proj, *eff.Request.RunID)
	}
	if run == nil {
		run = CommandPolicy{}.ActiveRun(&proj)
	}
	if run == nil || !domain.IsRunActive(run.Status) {
		return provider.ErrSteerDeclined
	}

	var pt *domain.ProviderThread
	if run.ProviderThreadID != nil {
		pt = findProviderThread(&proj, *run.ProviderThreadID)
	}
	if pt == nil && proj.Thread.ActiveProviderThreadID != nil {
		pt = findProviderThread(&proj, *proj.Thread.ActiveProviderThreadID)
	}
	if pt == nil {
		return provider.ErrSteerDeclined
	}

	turnID := findActiveProviderTurnID(&proj, run)
	if turnID == "" {
		return provider.ErrSteerDeclined
	}

	return handle.SteerTurn(ctx, provider.SteerTurnInput{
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

func (w *EffectWorker) handleProviderTurnInterrupt(ctx context.Context, eff domain.OutboxEffect) error {
	proj, ok, err := w.engine.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	handle, live := w.engine.sessions.GetByThread(eff.ThreadID)
	if !live {
		// Session is already gone; treat interrupt as satisfied.
		return nil
	}

	var run *domain.Run
	if eff.Request.RunID != nil {
		run = findRun(&proj, *eff.Request.RunID)
	}
	if run == nil {
		run = CommandPolicy{}.ActiveRun(&proj)
	}
	if run == nil || domain.IsRunTerminal(run.Status) {
		return nil
	}

	var pt domain.ProviderThread
	if run.ProviderThreadID != nil {
		if found := findProviderThread(&proj, *run.ProviderThreadID); found != nil {
			pt = *found
		}
	} else if proj.Thread.ActiveProviderThreadID != nil {
		if found := findProviderThread(&proj, *proj.Thread.ActiveProviderThreadID); found != nil {
			pt = *found
		}
	}

	turnID := findActiveProviderTurnID(&proj, run)
	if turnID == "" && eff.Request.ProviderTurnID != nil {
		turnID = *eff.Request.ProviderTurnID
	}

	err = handle.InterruptTurn(ctx, provider.InterruptTurnInput{
		ProviderThread: pt,
		ProviderTurnID: turnID,
	})
	if err != nil && isNonRetryableInterruptError(err) {
		return nil
	}
	return err
}

func isNonRetryableInterruptError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "not active") ||
		strings.Contains(lower, "already interrupted") ||
		strings.Contains(lower, "already stopped") ||
		errors.Is(err, provider.ErrSessionStopped)
}

func (w *EffectWorker) handleProviderSessionDetach(ctx context.Context, eff domain.OutboxEffect) error {
	if eff.Request.ProviderSessionID != nil && *eff.Request.ProviderSessionID != "" {
		_ = w.engine.sessions.DetachSession(ctx, *eff.Request.ProviderSessionID)
		_, _ = w.engine.Dispatch(ctx, domain.ProviderSessionDetachCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: domain.CommandID(fmt.Sprintf("cmd_detach_%s", eff.ID)),
				ThreadID:  eff.ThreadID,
				Type:      domain.CmdProviderSessionDetach,
			},
			ProviderSessionID: *eff.Request.ProviderSessionID,
			Reason:            eff.Request.Reason,
		})
		return nil
	}
	_ = w.engine.sessions.DetachThread(ctx, eff.ThreadID)
	return nil
}

func (w *EffectWorker) handleApplyModelSelection(ctx context.Context, eff domain.OutboxEffect) error {
	proj, ok, err := w.engine.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok {
		return err
	}
	adapter, err := w.engine.registry.MustGet(proj.Thread.ProviderInstanceID)
	if err != nil {
		return nil
	}
	// If provider does not support switching models inside a live session, detach so the next turn opens cleanly.
	if !adapter.Capabilities().Sessions.SupportsModelSwitchInSession {
		_ = w.engine.sessions.DetachThread(ctx, eff.ThreadID)
	}
	return nil
}

func (w *EffectWorker) handleRuntimeRequestRespond(ctx context.Context, eff domain.OutboxEffect) error {
	if eff.Request.RequestID == nil {
		return fmt.Errorf("runtime-request.respond missing requestId")
	}
	handle, live := w.engine.sessions.GetByThread(eff.ThreadID)
	if !live {
		return provider.ErrSessionStopped
	}
	return handle.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{
		RequestID: *eff.Request.RequestID,
		Decision:  eff.Request.Decision,
		Feedback:  eff.Request.Feedback,
		Answers:   eff.Request.Answers,
	})
}

func (w *EffectWorker) handleCheckpointCapture(ctx context.Context, eff domain.OutboxEffect) error {
	proj, ok, err := w.engine.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil {
		return err
	}
	if !ok || proj.Thread.DeletedAt != nil {
		return nil
	}

	cwd, err := w.resolveThreadCwd(ctx, proj)
	if err != nil {
		return err
	}

	scope := ensureDefaultScope(&proj, cwd, w.engine.now())
	var run *domain.Run
	if eff.Request.RunID != nil {
		run = findRun(&proj, *eff.Request.RunID)
	}

	ordinal := nextCheckpointOrdinal(&proj, run)
	var parentCPID *domain.CheckpointID
	if prev := latestReadyCheckpoint(&proj); prev != nil {
		id := prev.ID
		parentCPID = &id
	}

	cmdID := domain.CommandID(fmt.Sprintf("cmd_cp_complete_%s", eff.ID))
	complete := func(cp domain.Checkpoint) error {
		_, err := w.engine.Dispatch(ctx, domain.CheckpointCaptureCompleteCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: cmdID,
				ThreadID:  proj.Thread.ID,
				Type:      domain.CmdCheckpointCaptureComplete,
			},
			Checkpoint: cp,
			Scope:      &scope,
		})
		return err
	}

	nodeID := scope.NodeID
	if run != nil && run.RootNodeID != nil {
		nodeID = *run.RootNodeID
	}

	if w.engine.disableCheckpoints || w.engine.checkpoints == nil {
		ord := ordinal
		return complete(domain.Checkpoint{
			ID:                 domain.NewCheckpointID(),
			ThreadID:           proj.Thread.ID,
			ScopeID:            scope.ID,
			RunID:              eff.Request.RunID,
			NodeID:             nodeID,
			ParentCheckpointID: parentCPID,
			OrdinalWithinScope: ordinal,
			AppRunOrdinal:      &ord,
			Status:             domain.CheckpointStatusMissing,
			CapturedAt:         w.engine.now(),
		})
	}

	var captured *checkpoint.Checkpoint
	if ordinal == 0 {
		captured, err = w.engine.checkpoints.CaptureBaseline(ctx, cwd, string(proj.Thread.ID))
	} else {
		// Ensure baseline exists before turn capture so diffs work.
		if !hasBaselineCheckpoint(&proj) {
			if baseCP, berr := w.engine.checkpoints.CaptureBaseline(ctx, cwd, string(proj.Thread.ID)); berr == nil && baseCP != nil {
				zero := 0
				_, _ = w.engine.Dispatch(ctx, domain.CheckpointCaptureCompleteCommand{
					BaseCommand: domain.BaseCommand{
						CommandID: domain.CommandID(fmt.Sprintf("cmd_cp_baseline_%s", proj.Thread.ID)),
						ThreadID:  proj.Thread.ID,
						Type:      domain.CmdCheckpointCaptureComplete,
					},
					Checkpoint: domain.Checkpoint{
						ID:                 domain.NewCheckpointID(),
						ThreadID:           proj.Thread.ID,
						ScopeID:            scope.ID,
						NodeID:             scope.NodeID,
						OrdinalWithinScope: 0,
						AppRunOrdinal:      &zero,
						Ref:                domain.CheckpointRef(baseCP.Ref),
						CommitSHA:          baseCP.CommitOID,
						Status:             domain.CheckpointStatusReady,
						CapturedAt:         baseCP.CapturedAt,
					},
					Scope: &scope,
				})
			}
		}
		captured, err = w.engine.checkpoints.CaptureTurn(ctx, cwd, string(proj.Thread.ID), ordinal)
	}

	if err != nil {
		status := domain.CheckpointStatusError
		if errors.Is(err, checkpoint.ErrNotGitRepo) {
			status = domain.CheckpointStatusMissing
		}
		ord := ordinal
		return complete(domain.Checkpoint{
			ID:                 domain.NewCheckpointID(),
			ThreadID:           proj.Thread.ID,
			ScopeID:            scope.ID,
			RunID:              eff.Request.RunID,
			NodeID:             nodeID,
			ParentCheckpointID: parentCPID,
			OrdinalWithinScope: ordinal,
			AppRunOrdinal:      &ord,
			Status:             status,
			CapturedAt:         w.engine.now(),
		})
	}

	var files []domain.CheckpointFileSummary
	var totals *domain.CheckpointFileTotals
	if ordinal >= 1 {
		var fromRef string
		if prev := latestReadyCheckpoint(&proj); prev != nil && prev.Ref != "" {
			fromRef = string(prev.Ref)
		} else if ref, rerr := checkpoint.RefName(string(proj.Thread.ID), ordinal-1); rerr == nil {
			fromRef = ref
		}
		if fromRef != "" {
			if diffRes, derr := w.engine.checkpoints.DiffRefs(ctx, cwd, fromRef, captured.Ref, checkpoint.WithStatOnly(true)); derr == nil && diffRes != nil {
				files = make([]domain.CheckpointFileSummary, 0, len(diffRes.Files))
				for _, f := range diffRes.Files {
					files = append(files, domain.CheckpointFileSummary{
						Path:      f.Path,
						Kind:      string(f.Status),
						Additions: f.Insertions,
						Deletions: f.Deletions,
					})
				}
				totals = &domain.CheckpointFileTotals{
					Count:     len(files),
					Additions: diffRes.TotalInsertions,
					Deletions: diffRes.TotalDeletions,
				}
			}
		}
	}

	ord := ordinal
	return complete(domain.Checkpoint{
		ID:                 domain.NewCheckpointID(),
		ThreadID:           proj.Thread.ID,
		ScopeID:            scope.ID,
		RunID:              eff.Request.RunID,
		NodeID:             nodeID,
		ParentCheckpointID: parentCPID,
		OrdinalWithinScope: ordinal,
		AppRunOrdinal:      &ord,
		Ref:                domain.CheckpointRef(captured.Ref),
		CommitSHA:          captured.CommitOID,
		Status:             domain.CheckpointStatusReady,
		Files:              files,
		FilesTotal:         totals,
		CapturedAt:         captured.CapturedAt,
	})
}

func (w *EffectWorker) handleProviderThreadRollback(ctx context.Context, eff domain.OutboxEffect) error {
	proj, ok, err := w.engine.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil {
		return err
	}
	if !ok || proj.Thread.DeletedAt != nil {
		return nil
	}

	reqID := eff.CommandID
	if proj.Thread.RollbackRequestID != nil {
		reqID = *proj.Thread.RollbackRequestID
	}

	failRollback := func(msg string) error {
		_, _ = w.engine.Dispatch(ctx, domain.CheckpointRollbackFailCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: domain.CommandID(fmt.Sprintf("cmd_rb_fail_%s", eff.ID)),
				ThreadID:  eff.ThreadID,
				Type:      domain.CmdCheckpointRollbackFail,
			},
			RequestID: reqID,
			Message:   msg,
		})
		return nil
	}

	if eff.Request.CheckpointID == nil {
		return failRollback("rollback effect missing checkpointId")
	}

	targetCP := findCheckpoint(&proj, *eff.Request.CheckpointID)
	if targetCP == nil {
		return failRollback(fmt.Sprintf("checkpoint %s not found", *eff.Request.CheckpointID))
	}

	adapter, err := w.engine.registry.MustGet(proj.Thread.ProviderInstanceID)
	if err != nil {
		return failRollback(err.Error())
	}

	// Defense-in-depth V2 Invariant #6: reject BEFORE touching workspace files if provider cannot roll back.
	if !adapter.Capabilities().CanRollbackWithConversation() {
		return failRollback(fmt.Sprintf("provider %s cannot roll back conversation", proj.Thread.ProviderInstanceID))
	}

	cwd, err := w.resolveThreadCwd(ctx, proj)
	if err != nil {
		return failRollback(err.Error())
	}

	// Defense-in-depth isolation check before touching provider or files (unless explicitly forced).
	force := eff.Request.Detail == "force"
	if eff.Request.RestoreFiles && !force {
		isoRes, isoErr := w.engine.CheckRollbackIsolation(ctx, proj.Thread.ID)
		if isoErr != nil {
			return failRollback(isoErr.Error())
		}
		if !isoRes.Isolated {
			return failRollback(isoRes.Err().Error())
		}
	}

	// Step A: Coordinate provider conversation rollback FIRST before touching workspace files!
	pt := activeProviderThread(&proj, proj.Thread.ProviderInstanceID)
	if pt == nil {
		return failRollback("no active provider thread to roll back")
	}

	runtimePolicy := provider.RuntimePolicy{
		RuntimeMode:     proj.Thread.RuntimeMode,
		InteractionMode: proj.Thread.InteractionMode,
		Cwd:             cwd,
	}
	handle, _, err := w.engine.sessions.EnsureSession(ctx, proj.Thread.ID, adapter, provider.OpenSessionInput{
		ThreadID:       proj.Thread.ID,
		ModelSelection: proj.Thread.ModelSelection,
		RuntimePolicy:  runtimePolicy,
	})
	if err != nil {
		return failRollback(fmt.Sprintf("failed to open provider session for rollback: %v", err))
	}

	targetOrd := targetCP.OrdinalWithinScope
	if targetCP.AppRunOrdinal != nil {
		targetOrd = *targetCP.AppRunOrdinal
	}
	targetType := "provider_turn"
	if targetOrd == 0 {
		targetType = "thread_start"
	}

	var targetPTurn *domain.ProviderTurn
	if targetCP.RunID != nil {
		if run := findRun(&proj, *targetCP.RunID); run != nil && run.ActiveAttemptID != nil {
			for i := len(proj.ProviderTurns) - 1; i >= 0; i-- {
				if proj.ProviderTurns[i].RunAttemptID != nil && *proj.ProviderTurns[i].RunAttemptID == *run.ActiveAttemptID {
					t := proj.ProviderTurns[i]
					targetPTurn = &t
					break
				}
			}
		}
	}

	_, rbErr := handle.RollbackThread(ctx, provider.RollbackThreadInput{
		ProviderThread: *pt,
		Target: provider.RollbackTarget{
			Type:          targetType,
			CheckpointID:  targetCP.ID,
			AppRunOrdinal: targetOrd,
			ProviderTurn:  targetPTurn,
		},
		ProviderThreadTurns: providerTurnsForThread(&proj, pt.ID),
	})
	if rbErr != nil {
		// Provider rollback failed -> DO NOT touch workspace files!
		return failRollback(fmt.Sprintf("provider conversation rollback failed: %v", rbErr))
	}

	// Step B: ONLY AFTER provider conversation rollback succeeded, restore workspace files & prune newer refs.
	if eff.Request.RestoreFiles && w.engine.checkpoints != nil && targetCP.Ref != "" {
		if err := w.engine.checkpoints.RestoreRef(ctx, cwd, string(targetCP.Ref)); err != nil {
			return failRollback(fmt.Sprintf("workspace restore failed after provider rollback: %v", err))
		}
		_, _ = w.engine.checkpoints.DeleteRefsAfter(ctx, cwd, string(proj.Thread.ID), targetCP.OrdinalWithinScope)
	}

	// Step C: Commit rollback completion event.
	scopeID := targetCP.ScopeID
	if eff.Request.ScopeID != nil && *eff.Request.ScopeID != "" {
		scopeID = *eff.Request.ScopeID
	}
	restoredRef := domain.CheckpointRef("")
	if eff.Request.RestoreFiles {
		restoredRef = targetCP.Ref
	}
	_, err = w.engine.Dispatch(ctx, domain.CheckpointRollbackCompleteCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.CommandID(fmt.Sprintf("cmd_rb_done_%s", eff.ID)),
			ThreadID:  eff.ThreadID,
			Type:      domain.CmdCheckpointRollbackComplete,
		},
		RequestID:    reqID,
		ScopeID:      scopeID,
		CheckpointID: targetCP.ID,
		RestoredRef:  restoredRef,
	})
	return err
}

func (w *EffectWorker) handleDelegatedTasksStop(ctx context.Context, eff domain.OutboxEffect) error {
	proj, ok, err := w.engine.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok {
		return err
	}

	seenChildren := make(map[domain.ThreadID]struct{})
	var targets []domain.ThreadID

	for _, sub := range proj.Subagents {
		if eff.Request.SubagentID != nil && sub.ID != *eff.Request.SubagentID {
			continue
		}
		if sub.ChildThreadID == nil || *sub.ChildThreadID == "" {
			continue
		}
		if sub.Status == domain.SubagentStatusCompleted ||
			sub.Status == domain.SubagentStatusFailed ||
			sub.Status == domain.SubagentStatusCancelled ||
			sub.Status == domain.SubagentStatusInterrupted {
			continue
		}
		if _, dup := seenChildren[*sub.ChildThreadID]; !dup {
			seenChildren[*sub.ChildThreadID] = struct{}{}
			targets = append(targets, *sub.ChildThreadID)
		}
	}

	// Also discover any child threads via projection store lineage if no specific subagentID filter.
	if eff.Request.SubagentID == nil {
		children, err := w.engine.store.Projections().ListShells(ctx, store.ThreadListFilter{
			ParentThreadID:   eff.ThreadID,
			IncludeSubagents: true,
			IncludeArchived:  true,
		})
		if err == nil {
			for _, ch := range children {
				if ch.Lineage.RelationshipToParent != nil && *ch.Lineage.RelationshipToParent == domain.ThreadRelationshipSubagent {
					if _, dup := seenChildren[ch.ID]; !dup {
						seenChildren[ch.ID] = struct{}{}
						targets = append(targets, ch.ID)
					}
				}
			}
		}
	}

	reason := eff.Request.Reason
	if reason == "" {
		reason = "Stopped because parent thread stopped"
	}

	for _, childID := range targets {
		_, _ = w.engine.StopThread(ctx, domain.ThreadStopCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: domain.CommandID(fmt.Sprintf("cmd_stop_child_%s_%s", eff.ID, childID)),
				ThreadID:  childID,
				Type:      domain.CmdThreadStop,
			},
			Reason:             reason,
			StopDelegatedTasks: true,
		})
	}
	return nil
}

func (w *EffectWorker) handleThreadContentPurge(ctx context.Context, eff domain.OutboxEffect) error {
	if w.engine.checkpoints == nil {
		return nil
	}
	proj, ok, err := w.engine.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok {
		return nil
	}
	cwd, err := w.resolveThreadCwd(ctx, proj)
	if err != nil {
		return nil
	}
	_, _ = w.engine.checkpoints.DeleteThreadRefs(ctx, cwd, string(eff.ThreadID))
	return nil
}

func (w *EffectWorker) handleWorktreeCleanup(ctx context.Context, eff domain.OutboxEffect) error {
	wtPath := strings.TrimSpace(eff.Request.WorktreePath)
	if wtPath == "" {
		return nil
	}
	proj, ok, err := w.engine.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok {
		return nil
	}
	project, found, err := w.engine.store.Projects().Get(ctx, proj.Thread.ProjectID, true)
	if err != nil || !found || strings.TrimSpace(project.WorkspaceRoot) == "" {
		return nil
	}
	// Never remove the project's main workspace root!
	if canonRoot, err1 := checkpoint.CanonicalizePath(project.WorkspaceRoot); err1 == nil {
		if canonWT, err2 := checkpoint.CanonicalizePath(wtPath); err2 == nil && canonRoot == canonWT {
			return nil
		}
	}
	_ = checkpoint.RemoveWorktree(ctx, project.WorkspaceRoot, wtPath, true)
	return nil
}

// Helper lookups over ThreadProjection.

func findRun(proj *domain.ThreadProjection, runID domain.RunID) *domain.Run {
	for i := range proj.Runs {
		if proj.Runs[i].ID == runID {
			r := proj.Runs[i]
			return &r
		}
	}
	return nil
}

func findMessage(proj *domain.ThreadProjection, msgID domain.MessageID) *domain.ConversationMessage {
	for i := range proj.Messages {
		if proj.Messages[i].ID == msgID {
			m := proj.Messages[i]
			return &m
		}
	}
	return nil
}

func findProviderThread(proj *domain.ThreadProjection, ptID domain.ProviderThreadID) *domain.ProviderThread {
	for i := range proj.ProviderThreads {
		if proj.ProviderThreads[i].ID == ptID {
			pt := proj.ProviderThreads[i]
			return &pt
		}
	}
	return nil
}

func activeProviderThread(proj *domain.ThreadProjection, instanceID domain.ProviderInstanceID) *domain.ProviderThread {
	if proj.Thread.ActiveProviderThreadID != nil {
		if pt := findProviderThread(proj, *proj.Thread.ActiveProviderThreadID); pt != nil && pt.ProviderInstanceID == instanceID {
			return pt
		}
	}
	for i := len(proj.ProviderThreads) - 1; i >= 0; i-- {
		pt := &proj.ProviderThreads[i]
		if pt.ProviderInstanceID == instanceID && pt.Status != domain.ProviderThreadClosed && pt.Status != domain.ProviderThreadArchived {
			cp := *pt
			return &cp
		}
	}
	return nil
}

func providerTurnsForThread(proj *domain.ThreadProjection, ptID domain.ProviderThreadID) []domain.ProviderTurn {
	var out []domain.ProviderTurn
	for _, t := range proj.ProviderTurns {
		if t.ProviderThreadID == ptID {
			out = append(out, t)
		}
	}
	return out
}

func nativeTurnOfRun(proj *domain.ThreadProjection, runID domain.RunID, ptID domain.ProviderThreadID) *domain.ProviderTurnID {
	run := findRun(proj, runID)
	if run == nil || run.ActiveAttemptID == nil {
		return nil
	}
	for _, turn := range providerTurnsForThread(proj, ptID) {
		if turn.RunAttemptID != nil && *turn.RunAttemptID == *run.ActiveAttemptID &&
			turn.NativeTurnRef != nil && turn.NativeTurnRef.NativeID != "" {
			return &turn.ID
		}
	}
	return nil
}

func countProviderTurnsForThread(proj *domain.ThreadProjection, ptID domain.ProviderThreadID) int {
	n := 0
	for _, t := range proj.ProviderTurns {
		if t.ProviderThreadID == ptID {
			n++
		}
	}
	return n
}

func findActiveProviderTurnID(proj *domain.ThreadProjection, run *domain.Run) domain.ProviderTurnID {
	if run == nil {
		return ""
	}
	for i := len(proj.ProviderTurns) - 1; i >= 0; i-- {
		t := proj.ProviderTurns[i]
		if run.ActiveAttemptID != nil && t.RunAttemptID != nil && *t.RunAttemptID == *run.ActiveAttemptID {
			return t.ID
		}
	}
	for i := len(proj.ProviderTurns) - 1; i >= 0; i-- {
		if proj.ProviderTurns[i].Status == domain.ProviderTurnRunning {
			return proj.ProviderTurns[i].ID
		}
	}
	return ""
}

func findCheckpoint(proj *domain.ThreadProjection, cpID domain.CheckpointID) *domain.Checkpoint {
	for i := range proj.Checkpoints {
		if proj.Checkpoints[i].ID == cpID {
			cp := proj.Checkpoints[i]
			return &cp
		}
	}
	return nil
}

func hasBaselineCheckpoint(proj *domain.ThreadProjection) bool {
	for _, cp := range proj.Checkpoints {
		if cp.OrdinalWithinScope == 0 && cp.Status != domain.CheckpointStatusStale {
			return true
		}
	}
	return false
}

func latestReadyCheckpoint(proj *domain.ThreadProjection) *domain.Checkpoint {
	var best *domain.Checkpoint
	for i := range proj.Checkpoints {
		cp := &proj.Checkpoints[i]
		if cp.Status != domain.CheckpointStatusReady {
			continue
		}
		if best == nil || cp.OrdinalWithinScope > best.OrdinalWithinScope {
			c := *cp
			best = &c
		}
	}
	return best
}

func nextCheckpointOrdinal(proj *domain.ThreadProjection, run *domain.Run) int {
	if run != nil && run.Ordinal > 0 {
		return run.Ordinal
	}
	maxOrd := -1
	for _, cp := range proj.Checkpoints {
		if cp.Status != domain.CheckpointStatusStale && cp.OrdinalWithinScope > maxOrd {
			maxOrd = cp.OrdinalWithinScope
		}
	}
	return maxOrd + 1
}

func ensureDefaultScope(proj *domain.ThreadProjection, cwd string, now time.Time) domain.CheckpointScope {
	for _, sc := range proj.CheckpointScopes {
		if sc.Kind == domain.CheckpointScopeRootRun {
			return sc
		}
	}
	return domain.CheckpointScope{
		ID:                  domain.NewCheckpointScopeID(),
		ThreadID:            proj.Thread.ID,
		NodeID:              domain.NewNodeID(),
		Kind:                domain.CheckpointScopeRootRun,
		AdvancesAppRunCount: true,
		Cwd:                 cwd,
		Label:               "workspace",
		CreatedAt:           now,
	}
}

func findUnconsumedTransfer(proj *domain.ThreadProjection) *domain.ContextTransfer {
	for i := len(proj.ContextTransfers) - 1; i >= 0; i-- {
		xfr := &proj.ContextTransfers[i]
		if xfr.TargetThreadID == proj.Thread.ID &&
			(xfr.Status == domain.ContextTransferResolvedNative || xfr.Status == domain.ContextTransferResolvedPortable) &&
			xfr.ConsumedAt == nil {
			cp := *xfr
			return &cp
		}
	}
	return nil
}

func findContextHandoff(proj *domain.ThreadProjection, id domain.ContextHandoffID) *domain.ContextHandoff {
	for i := range proj.ContextHandoffs {
		if proj.ContextHandoffs[i].ID == id {
			h := proj.ContextHandoffs[i]
			return &h
		}
	}
	return nil
}

func findLatestReadyHandoff(proj *domain.ThreadProjection) *domain.ContextHandoff {
	for i := len(proj.ContextHandoffs) - 1; i >= 0; i-- {
		if proj.ContextHandoffs[i].Status == domain.ContextHandoffReady {
			h := proj.ContextHandoffs[i]
			return &h
		}
	}
	return nil
}
