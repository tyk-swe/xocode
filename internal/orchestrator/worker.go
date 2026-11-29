package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"slices"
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
	defaultWorkerCount          = 4
	defaultWorkerPollInterval   = 40 * time.Millisecond
	defaultProviderSetupTimeout = 2 * time.Minute
	maxEffectRetryAttempts      = 3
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
	RequestID     *domain.RuntimeRequestID
	SteerDeclined bool
	SessionGone   bool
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
		_, err := w.engine.store.Outbox().Succeed(ctx, eff.ID, workerID, now)
		w.notePersistence(ctx, eff, err)
		// Completing an effect on a thread lane may unblock the next FIFO effect on that lane.
		w.Wake()
		return true, nil
	}

	// Determine whether the failure is retryable.
	if isRetryableEffectError(eff, execErr) && eff.AttemptCount < maxEffectRetryAttempts && ctx.Err() == nil {
		backoff := time.Duration(eff.AttemptCount) * 50 * time.Millisecond
		_, err := w.engine.store.Outbox().Retry(ctx, eff.ID, workerID, execErr.Error(), backoff, now)
		w.notePersistence(ctx, eff, err)
		return true, nil
	}

	w.notePersistence(ctx, eff, w.reportTerminalEffectFailure(ctx, eff, execErr))
	_, err = w.engine.store.Outbox().Fail(ctx, eff.ID, workerID, execErr.Error(), now)
	w.notePersistence(ctx, eff, err)
	w.Wake()
	return true, nil
}

func (w *EffectWorker) notePersistence(ctx context.Context, eff domain.OutboxEffect, err error) {
	if err != nil && ctx.Err() == nil {
		w.engine.recordPersistenceFailure(fmt.Errorf("record %s effect %s: %w", eff.Request.Type, eff.ID, err))
	}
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
		eff.Request.Type == domain.EffectProviderTurnRestart ||
		eff.Request.Type == domain.EffectProviderTurnSteer ||
		eff.Request.Type == domain.EffectProviderTurnInterrupt ||
		eff.Request.Type == domain.EffectRuntimeRequestRespond ||
		eff.Request.Type == domain.EffectProviderThreadRollback {
		return false
	}
	return true
}

func (w *EffectWorker) reportTerminalEffectFailure(ctx context.Context, eff domain.OutboxEffect, execErr error) error {
	if ctx.Err() != nil {
		return nil
	}
	failure := classifyFailure(execErr)
	sessionGone := errors.Is(execErr, provider.ErrSessionStopped)
	steerDeclined := eff.Request.Type == domain.EffectProviderTurnSteer &&
		(errors.Is(execErr, provider.ErrSteerDeclined) || sessionGone)
	err := w.engine.RecordEffectOutcome(ctx, EffectOutcome{
		EffectID:      eff.ID,
		ThreadID:      eff.ThreadID,
		Type:          eff.Request.Type,
		Succeeded:     false,
		RunID:         eff.Request.RunID,
		MessageID:     eff.Request.MessageID,
		RequestID:     eff.Request.RequestID,
		SteerDeclined: steerDeclined,
		SessionGone:   sessionGone,
		Error:         execErr.Error(),
		Failure:       &failure,
	})
	if eff.Request.Type == domain.EffectProviderTurnInterrupt {
		if handle, live := w.engine.sessions.GetByThread(eff.ThreadID); live {
			_ = w.engine.sessions.DetachSession(ctx, handle.SessionID())
		}
	}
	return err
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
	case domain.EffectProviderTurnRestart:
		return w.handleProviderTurnRestart(ctx, eff)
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
	case domain.EffectProviderApplyPermissionMode:
		return w.handleApplyPermissionMode(ctx, eff)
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

	providerCtx, cancelProvider := context.WithTimeout(ctx, w.engine.setupTimeout)
	defer cancelProvider()

	var (
		pt           domain.ProviderThread
		ptResolved   bool
		deliveries   []contextDelivery
		handle       provider.SessionHandle
		isNewSession bool
	)

	existing := activeProviderThread(&proj, modelSel.InstanceID)
	if fresh {
		existing = nil
	}
	if fresh || conversationRetired(&proj, modelSel.InstanceID) {
		_ = w.engine.sessions.DetachThread(providerCtx, proj.Thread.ID)
	}

	if pending := pendingContext(&proj); pending != nil && resolvedNatively(*pending) && !fresh {
		fork, err := w.forkPendingContext(providerCtx, *pending, forkTarget{
			threadID: proj.Thread.ID,
			adapter:  adapter,
			model:    modelSel,
			policy:   runtimePolicy,
		})
		if err != nil {
			return err
		}
		handle, isNewSession = fork.handle, fork.newSession
		if fork.providerThread != nil {
			pt, ptResolved = *fork.providerThread, true
			deliveries = []contextDelivery{{transfer: pending.ID, outcome: domain.ContextTransferConsumed}}
		} else if err := w.engine.updateThread(ctx, proj.Thread.ID, func(change *threadChange) error {
			return fallBackToPortable(change, pending.ID, fork.fallback)
		}); err != nil {
			return err
		}
	}

	// Ensure a live provider session for this thread.
	if handle == nil {
		var existingNative string
		if existing != nil && existing.NativeThreadRef != nil {
			existingNative = existing.NativeThreadRef.NativeID
		}
		handle, isNewSession, err = w.engine.sessions.EnsureSession(providerCtx, proj.Thread.ID, adapter, provider.OpenSessionInput{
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
		ensure := provider.EnsureThreadInput{
			ThreadID:       proj.Thread.ID,
			Title:          proj.Thread.Title,
			ModelSelection: modelSel,
			RuntimePolicy:  runtimePolicy,
		}
		if existing == nil {
			pt, err = handle.EnsureThread(providerCtx, ensure)
		} else {
			pt, err = handle.ResumeThread(providerCtx, provider.ResumeThreadInput{
				ProviderThread: *existing,
				ThreadID:       proj.Thread.ID,
				ModelSelection: &modelSel,
				RuntimePolicy:  &runtimePolicy,
			})
			if errors.Is(err, provider.ErrNativeThreadUnavailable) {
				if err := w.engine.updateThread(ctx, proj.Thread.ID, func(change *threadChange) error {
					history := historyWithout(*change.proj, run.ID)
					if restarted {
						history = historyWithoutMessage(*change.proj, promptID)
					}
					return w.engine.rebuildConversation(change, modelSel.InstanceID, history)
				}); err != nil {
					return err
				}
				pt, err = handle.EnsureThread(providerCtx, ensure)
			}
		}
		if err != nil {
			return err
		}
	}

	prepared, found, err := w.engine.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !found {
		return err
	}
	var appContext []provider.AppContextNote
	if pending := pendingContext(&prepared); pending != nil && len(deliveries) == 0 {
		history := transferHandoff(&prepared, *pending)
		switch {
		case fresh:
			deliveries = []contextDelivery{{transfer: pending.ID, outcome: domain.ContextTransferSuperseded}}
		case history != nil && acceptsContext(userMsg.Text):
			appContext = []provider.AppContextNote{handoff.FormatAppContextNote(history)}
			deliveries = []contextDelivery{{transfer: pending.ID, handoff: &history.ID, outcome: domain.ContextTransferConsumed}}
		}
	}
	if acceptsContext(userMsg.Text) {
		for _, merged := range pendingMergeBacks(&prepared) {
			history := transferHandoff(&prepared, merged)
			if history == nil {
				continue
			}
			appContext = append(appContext, handoff.FormatAppContextNote(history))
			deliveries = append(deliveries, contextDelivery{transfer: merged.ID, handoff: &history.ID, outcome: domain.ContextTransferConsumed})
		}
	}

	attemptID := domain.NewRunAttemptID()
	if run.ActiveAttemptID != nil {
		attemptID = *run.ActiveAttemptID
	}
	rootNodeID := domain.NewNodeID()
	if run.RootNodeID != nil {
		rootNodeID = *run.RootNodeID
	}

	if err := w.engine.bindRunProviderThread(ctx, proj.Thread.ID, run.ID, attemptID, handle.SessionID(), pt); err != nil {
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

	if err := handle.StartTurn(providerCtx, startInput); err != nil {
		return err
	}
	if len(deliveries) == 0 && !restarted {
		return nil
	}
	if err := w.engine.updateThread(ctx, proj.Thread.ID, func(change *threadChange) error {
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
		w.engine.recordPersistenceFailure(err)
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
	var run *domain.Run
	if eff.Request.RunID != nil {
		run = findRun(&proj, *eff.Request.RunID)
	}
	if run == nil {
		run = CommandPolicy{}.ActiveRun(&proj)
	}
	if run == nil || domain.IsRunTerminal(run.Status) || run.Status == domain.RunStatusWaiting {
		return nil
	}
	handle, live := w.engine.sessions.GetByThread(eff.ThreadID)
	if !live {
		return provider.ErrSessionStopped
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
		strings.Contains(lower, "already stopped")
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
	parentCPID := latestReadyCheckpointID(&proj)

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
		return complete(uncapturedCheckpoint(&proj, scope, eff.Request.RunID, domain.CheckpointStatusMissing, w.engine.now()))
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
		return complete(uncapturedCheckpoint(&proj, scope, eff.Request.RunID, status, w.engine.now()))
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

func latestReadyCheckpointID(proj *domain.ThreadProjection) *domain.CheckpointID {
	prev := latestReadyCheckpoint(proj)
	if prev == nil {
		return nil
	}
	return &prev.ID
}

func uncapturedCheckpoint(
	proj *domain.ThreadProjection,
	scope domain.CheckpointScope,
	runID *domain.RunID,
	status domain.CheckpointStatus,
	now time.Time,
) domain.Checkpoint {
	var run *domain.Run
	if runID != nil {
		run = findRun(proj, *runID)
	}
	nodeID := scope.NodeID
	if run != nil && run.RootNodeID != nil {
		nodeID = *run.RootNodeID
	}
	ordinal := nextCheckpointOrdinal(proj, run)
	return domain.Checkpoint{
		ID:                 domain.NewCheckpointID(),
		ThreadID:           proj.Thread.ID,
		ScopeID:            scope.ID,
		RunID:              runID,
		NodeID:             nodeID,
		ParentCheckpointID: latestReadyCheckpointID(proj),
		OrdinalWithinScope: ordinal,
		AppRunOrdinal:      &ordinal,
		Status:             status,
		CapturedAt:         now,
	}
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
		_, err := w.engine.Dispatch(ctx, domain.CheckpointRollbackFailCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: domain.CommandID(fmt.Sprintf("cmd_rb_fail_%s", eff.ID)),
				ThreadID:  eff.ThreadID,
				Type:      domain.CmdCheckpointRollbackFail,
			},
			RequestID: reqID,
			Message:   msg,
		})
		return err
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
			for _, turn := range slices.Backward(proj.ProviderTurns) {
				if turn.RunAttemptID != nil && *turn.RunAttemptID == *run.ActiveAttemptID {
					targetPTurn = &turn
					break
				}
			}
		}
	}
	if targetOrd > 0 && targetPTurn == nil {
		return failRollback("the provider recorded no turn for the target run")
	}

	// Step A: Coordinate provider conversation rollback FIRST before touching workspace files!
	pt := activeProviderThread(&proj, proj.Thread.ProviderInstanceID)
	resetConversation := pt == nil ||
		(targetOrd == 0 && proj.Thread.ForkedFrom != nil) ||
		(targetOrd > 0 && targetPTurn.ProviderThreadID != pt.ID)
	if !resetConversation {
		runtimePolicy := provider.RuntimePolicy{
			RuntimeMode:     proj.Thread.RuntimeMode,
			InteractionMode: proj.Thread.InteractionMode,
			Cwd:             cwd,
		}
		providerCtx, cancelProvider := context.WithTimeout(ctx, w.engine.setupTimeout)
		defer cancelProvider()
		handle, _, err := w.engine.sessions.EnsureSession(providerCtx, proj.Thread.ID, adapter, provider.OpenSessionInput{
			ThreadID:       proj.Thread.ID,
			ModelSelection: proj.Thread.ModelSelection,
			RuntimePolicy:  runtimePolicy,
		})
		if err != nil {
			return failRollback(fmt.Sprintf("failed to open provider session for rollback: %v", err))
		}
		if _, err := handle.RollbackThread(ctx, provider.RollbackThreadInput{
			ProviderThread: *pt,
			Target: provider.RollbackTarget{
				Type:          targetType,
				CheckpointID:  targetCP.ID,
				AppRunOrdinal: targetOrd,
				ProviderTurn:  targetPTurn,
			},
			ProviderThreadTurns: heldTurns(&proj, pt.ID),
		}); err != nil {
			// Provider rollback failed -> DO NOT touch workspace files!
			return failRollback(fmt.Sprintf("provider conversation rollback failed: %v", err))
		}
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
		RequestID:         reqID,
		ScopeID:           scopeID,
		CheckpointID:      targetCP.ID,
		RestoredRef:       restoredRef,
		ResetConversation: resetConversation,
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
		if pt := findProviderThread(proj, *proj.Thread.ActiveProviderThreadID); pt != nil && pt.ProviderInstanceID == instanceID && !isRetired(*pt) {
			return pt
		}
	}
	for _, pt := range slices.Backward(proj.ProviderThreads) {
		if pt.ProviderInstanceID != instanceID {
			continue
		}
		if isRetired(pt) {
			return nil
		}
		return &pt
	}
	return nil
}

func isRetired(thread domain.ProviderThread) bool {
	return thread.Status == domain.ProviderThreadClosed || thread.Status == domain.ProviderThreadArchived
}

func heldTurns(proj *domain.ThreadProjection, ptID domain.ProviderThreadID) []domain.ProviderTurn {
	return slices.DeleteFunc(providerTurnsForThread(proj, ptID), func(turn domain.ProviderTurn) bool {
		return slices.ContainsFunc(proj.Attempts, func(attempt domain.RunAttempt) bool {
			run := findRun(proj, attempt.RunID)
			return turn.RunAttemptID != nil && *turn.RunAttemptID == attempt.ID && run != nil && run.Status == domain.RunStatusRolledBack
		})
	})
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
