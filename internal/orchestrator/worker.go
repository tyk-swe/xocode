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
)

const (
	defaultWorkerCount          = 4
	defaultWorkerPollInterval   = time.Second
	defaultProviderSetupTimeout = 2 * time.Minute
	maxEffectRetryAttempts      = 3
)

var controlEffectTypes = []domain.OutboxEffectType{
	domain.EffectProviderTurnInterrupt,
	domain.EffectRuntimeRequestRespond,
	domain.EffectProviderSessionDetach,
	domain.EffectProviderSubagentsStop,
}

type EffectOutcome struct {
	EffectID       domain.EffectID
	ThreadID       domain.ThreadID
	Type           domain.OutboxEffectType
	Succeeded      bool
	RunID          *domain.RunID
	AttemptID      *domain.RunAttemptID
	MessageID      *domain.MessageID
	RequestID      *domain.RuntimeRequestID
	ModelSelection *domain.ModelSelection
	SteerDeclined  bool
	SessionGone    bool
	Error          string
	Failure        *domain.ProviderFailure
}

type inFlightStart struct {
	runID  domain.RunID
	cancel context.CancelFunc
}

type EffectWorker struct {
	engine       *Engine
	workerCount  int
	pollInterval time.Duration

	wakeCh        chan struct{}
	controlWakeCh chan struct{}

	startMu      sync.Mutex
	startCancels map[domain.ThreadID]*inFlightStart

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
		engine:        engine,
		workerCount:   workerCount,
		pollInterval:  pollInterval,
		wakeCh:        make(chan struct{}, workerCount),
		controlWakeCh: make(chan struct{}, 1),
		startCancels:  make(map[domain.ThreadID]*inFlightStart),
	}
}

func (w *EffectWorker) Wake() {
	select {
	case w.wakeCh <- struct{}{}:
	default:
	}
	select {
	case w.controlWakeCh <- struct{}{}:
	default:
	}
}

func (w *EffectWorker) registerStartCancel(threadID domain.ThreadID, runID domain.RunID, cancel context.CancelFunc) func() {
	entry := &inFlightStart{runID: runID, cancel: cancel}
	w.startMu.Lock()
	w.startCancels[threadID] = entry
	w.startMu.Unlock()
	return func() {
		w.startMu.Lock()
		if w.startCancels[threadID] == entry {
			delete(w.startCancels, threadID)
		}
		w.startMu.Unlock()
		cancel()
	}
}

func (w *EffectWorker) CancelInFlightStart(threadID domain.ThreadID, runID domain.RunID) {
	w.startMu.Lock()
	entry := w.startCancels[threadID]
	w.startMu.Unlock()
	if entry == nil || entry.cancel == nil {
		return
	}
	if runID != "" && entry.runID != runID {
		return
	}
	entry.cancel()
}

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

	for i := range w.workerCount {
		workerID := fmt.Sprintf("worker-%d", i+1)
		w.wg.Add(1)
		go w.loop(ctx, workerID, nil, w.wakeCh)
	}
	w.wg.Add(1)
	go w.loop(ctx, "worker-control", controlEffectTypes, w.controlWakeCh)
	w.Wake()
}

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

func (w *EffectWorker) loop(ctx context.Context, workerID string, filterTypes []domain.OutboxEffectType, wakeCh <-chan struct{}) {
	defer w.wg.Done()

	for {
		claimed, err := w.claimAndExecuteOnce(ctx, workerID, filterTypes)
		if err != nil && ctx.Err() != nil {
			return
		}
		if claimed {
			continue
		}

		waitDur := w.pollInterval
		if err == nil {
			waitDur = w.nextWaitDuration(ctx, filterTypes)
		}
		if waitDur <= 0 {
			continue
		}
		timer := time.NewTimer(waitDur)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-wakeCh:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (w *EffectWorker) nextWaitDuration(ctx context.Context, filterTypes []domain.OutboxEffectType) time.Duration {
	nextAt, err := w.engine.store.Outbox().NextClaimableAtOfTypes(ctx, filterTypes)
	if err != nil || nextAt == nil {
		return w.pollInterval
	}
	delay := nextAt.Sub(w.engine.now())
	if delay <= 0 {
		return 0
	}
	return min(delay, w.pollInterval)
}

func (w *EffectWorker) claimAndExecuteOnce(ctx context.Context, workerID string, filterTypes []domain.OutboxEffectType) (bool, error) {
	var (
		eff domain.OutboxEffect
		ok  bool
		err error
	)
	if len(filterTypes) > 0 {
		eff, ok, err = w.engine.store.Outbox().ClaimNextOfTypes(ctx, workerID, w.engine.now(), filterTypes)
	} else {
		eff, ok, err = w.engine.store.Outbox().ClaimNext(ctx, workerID, w.engine.now())
	}
	if err != nil || !ok {
		return false, err
	}
	w.Wake()

	execErr := w.executeEffect(ctx, eff)
	now := w.engine.now()
	if execErr == nil {
		persistCtx := context.WithoutCancel(ctx)
		_, err := w.engine.store.Outbox().Succeed(persistCtx, eff.ID, workerID, now)
		w.notePersistence(ctx, eff, err)
		w.Wake()
		return true, nil
	}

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
	nonRetryable := []error{
		context.Canceled, context.DeadlineExceeded,
		provider.ErrUnsupported, provider.ErrSteerUnsupported, provider.ErrSteerDeclined,
		provider.ErrRollbackUnsupported, provider.ErrForkUnsupported,
		ErrThreadNotFound, ErrThreadDeleted, ErrCapabilityUnsupported, checkpoint.ErrSharedWorkspace,
	}
	for _, target := range nonRetryable {
		if errors.Is(err, target) {
			return false
		}
	}
	var adapterErr *provider.AdapterError
	if errors.As(err, &adapterErr) {
		return adapterErr.Retryable
	}
	switch eff.Request.Type {
	case domain.EffectProviderTurnStart,
		domain.EffectProviderTurnRestart,
		domain.EffectProviderTurnSteer,
		domain.EffectProviderTurnInterrupt,
		domain.EffectRuntimeRequestRespond,
		domain.EffectProviderThreadRollback,
		domain.EffectThreadTitleGenerate:
		return false
	default:
		return true
	}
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
		EffectID:       eff.ID,
		ThreadID:       eff.ThreadID,
		Type:           eff.Request.Type,
		Succeeded:      false,
		RunID:          eff.Request.RunID,
		MessageID:      eff.Request.MessageID,
		RequestID:      eff.Request.RequestID,
		ModelSelection: eff.Request.ModelSelection,
		SteerDeclined:  steerDeclined,
		SessionGone:    sessionGone,
		Error:          execErr.Error(),
		Failure:        &failure,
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
	case domain.EffectCheckpointRollbackFinish:
		return w.handleCheckpointRollbackFinish(ctx, eff)
	case domain.EffectDelegatedTasksStop:
		return w.handleDelegatedTasksStop(ctx, eff)
	case domain.EffectDelegatedTasksTighten:
		return w.handleTaskTightening(ctx, eff)
	case domain.EffectProviderSubagentsStop:
		return w.handleProviderSubagentsStop(ctx, eff)
	case domain.EffectSubagentDeliver:
		return w.handleTaskDelivery(ctx, eff)
	case domain.EffectThreadContentPurge:
		return w.handleThreadContentPurge(ctx, eff)
	case domain.EffectWorktreeCleanup:
		return w.handleWorktreeCleanup(ctx, eff)
	case domain.EffectProjectSettleScripts:
		return w.handleProjectSettleScripts(ctx, eff)
	case domain.EffectWorkspacePrepare:
		return w.handleWorkspacePrepare(ctx, eff)
	case domain.EffectThreadTitleGenerate:
		return w.handleThreadTitleGenerate(ctx, eff)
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

func (w *EffectWorker) ensureBaselineCheckpoint(ctx context.Context, proj *domain.ThreadProjection, cwd string, scope domain.CheckpointScope) bool {
	if w.engine.disableCheckpoints || w.engine.checkpoints == nil || hasBaselineCheckpoint(proj) {
		return false
	}
	baseCP, err := w.engine.checkpoints.CaptureBaseline(ctx, cwd, string(proj.Thread.ID))
	if err != nil || baseCP == nil {
		return false
	}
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
	return true
}

func (w *EffectWorker) handleProviderTurnStart(ctx context.Context, eff domain.OutboxEffect) error {
	var startRunID domain.RunID
	if eff.Request.RunID != nil {
		startRunID = *eff.Request.RunID
	}
	startCtx, cancelStart := context.WithCancel(ctx)
	defer w.registerStartCancel(eff.ThreadID, startRunID, cancelStart)()

	proj, ok, err := w.engine.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok || proj.Thread.DeletedAt != nil {
		return err
	}
	if eff.Request.RunID == nil {
		return fmt.Errorf("provider-turn.start missing runId")
	}
	run := findRun(&proj, *eff.Request.RunID)
	if run == nil || domain.IsRunTerminal(run.Status) {
		return nil
	}
	if interruptRequested(&proj, run.ID) {
		w.settleCancelledStart(ctx, eff, run.ID)
		return nil
	}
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

	cwd, err := w.resolveThreadCwd(ctx, proj)
	if err != nil {
		return err
	}
	if w.ensureBaselineCheckpoint(startCtx, &proj, cwd, ensureDefaultScope(&proj, cwd, w.engine.now())) {
		if refreshed, found, rerr := w.engine.GetThreadProjection(ctx, eff.ThreadID); rerr == nil && found {
			proj = refreshed
		}
	}
	if startCtx.Err() != nil && ctx.Err() == nil {
		w.settleCancelledStart(ctx, eff, run.ID)
		return nil
	}

	modelSel := run.ModelSelection
	if modelSel.InstanceID == "" {
		modelSel = proj.Thread.ModelSelection
	}
	adapter, err := w.engine.registry.MustGet(modelSel.InstanceID)
	if err != nil {
		return err
	}
	if !restarted {
		if err := withinPermissionCeiling(proj.Thread, run.PermissionCeiling); err != nil {
			return err
		}
	}
	runtimePolicy := provider.RuntimePolicy{
		RuntimeMode:     proj.Thread.RuntimeMode,
		InteractionMode: proj.Thread.InteractionMode,
		Cwd:             cwd,
	}

	providerCtx, cancelProvider := context.WithTimeout(startCtx, w.engine.setupTimeout)
	defer cancelProvider()

	handle, pt, deliveries, err := w.prepareTurnSession(ctx, providerCtx, &proj, *run, promptID, restarted, fresh, adapter, modelSel, runtimePolicy)
	if err != nil {
		if startCtx.Err() != nil && ctx.Err() == nil {
			w.settleCancelledStart(ctx, eff, run.ID)
			_ = w.engine.sessions.DetachThread(context.WithoutCancel(ctx), proj.Thread.ID)
			return nil
		}
		return err
	}

	prepared, found, err := w.engine.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !found {
		return err
	}
	preparedRun := findRun(&prepared, run.ID)
	if prepared.Thread.DeletedAt != nil ||
		preparedRun == nil ||
		domain.IsRunTerminal(preparedRun.Status) ||
		interruptRequested(&prepared, run.ID) ||
		(startCtx.Err() != nil && ctx.Err() == nil) {
		w.settleCancelledStart(ctx, eff, run.ID)
		_ = w.engine.sessions.DetachThread(context.WithoutCancel(ctx), proj.Thread.ID)
		return nil
	}
	appContext, deliveries := collectTurnContext(&prepared, fresh, deliveries, userMsg.Text)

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

	if err := handle.StartTurn(providerCtx, provider.StartTurnInput{
		AppThread:           proj.Thread,
		ThreadID:            proj.Thread.ID,
		RunID:               run.ID,
		RunOrdinal:          run.Ordinal,
		ProviderTurnOrdinal: countProviderTurnsForThread(&proj, pt.ID) + 1,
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
	}); err != nil {
		if startCtx.Err() != nil && ctx.Err() == nil {
			w.settleCancelledStart(ctx, eff, run.ID)
			_ = w.engine.sessions.DetachThread(context.WithoutCancel(ctx), proj.Thread.ID)
			return nil
		}
		return err
	}
	if len(deliveries) == 0 && !restarted {
		return nil
	}
	persistCtx := context.WithoutCancel(ctx)
	if err := w.engine.updateThread(persistCtx, proj.Thread.ID, func(change *threadChange) error {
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

func (w *EffectWorker) prepareTurnSession(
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
) (provider.SessionHandle, domain.ProviderThread, []contextDelivery, error) {
	var (
		pt           domain.ProviderThread
		ptResolved   bool
		deliveries   []contextDelivery
		handle       provider.SessionHandle
		isNewSession bool
		err          error
	)

	existing := activeProviderThread(proj, modelSel.InstanceID)
	if fresh {
		existing = nil
	}
	if fresh || conversationRetired(proj, modelSel.InstanceID) {
		_ = w.engine.sessions.DetachThread(providerCtx, proj.Thread.ID)
	}

	if pending := pendingContext(proj); pending != nil && resolvedNatively(*pending) && !fresh {
		fork, err := w.forkPendingContext(providerCtx, *pending, forkTarget{
			thread:  proj.Thread,
			adapter: adapter,
			model:   modelSel,
			policy:  runtimePolicy,
		})
		if err != nil {
			return nil, pt, nil, err
		}
		handle, isNewSession = fork.handle, fork.newSession
		if fork.providerThread != nil {
			pt, ptResolved = *fork.providerThread, true
			deliveries = []contextDelivery{{transfer: pending.ID, outcome: domain.ContextTransferConsumed}}
		} else if err := w.engine.updateThread(ctx, proj.Thread.ID, func(change *threadChange) error {
			return fallBackToPortable(change, pending.ID, fork.fallback)
		}); err != nil {
			return nil, pt, nil, err
		}
	}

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
			return nil, pt, nil, err
		}
	}
	if isNewSession {
		_ = w.engine.recordProviderSessionAttached(ctx, proj.Thread.ID, handle.ProviderSession())
	}

	if !ptResolved {
		tools := w.engine.sessions.ToolsFor(handle, proj.Thread)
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
			pt, err = handle.ResumeThread(providerCtx, provider.ResumeThreadInput{
				ProviderThread: *existing,
				ThreadID:       proj.Thread.ID,
				ModelSelection: &modelSel,
				RuntimePolicy:  &runtimePolicy,
				Tools:          tools,
			})
			if errors.Is(err, provider.ErrNativeThreadUnavailable) {
				if err := w.engine.updateThread(ctx, proj.Thread.ID, func(change *threadChange) error {
					history := historyWithout(*change.proj, run.ID)
					if restarted {
						history = historyWithoutMessage(*change.proj, promptID)
					}
					return w.engine.rebuildConversation(change, modelSel.InstanceID, history)
				}); err != nil {
					return nil, pt, nil, err
				}
				pt, err = handle.EnsureThread(providerCtx, ensure)
			}
		}
		if err != nil {
			return nil, pt, nil, err
		}
	}
	return handle, pt, deliveries, nil
}

func collectTurnContext(
	prepared *domain.ThreadProjection,
	fresh bool,
	deliveries []contextDelivery,
	promptText string,
) ([]provider.AppContextNote, []contextDelivery) {
	var appContext []provider.AppContextNote
	if pending := pendingContext(prepared); pending != nil && len(deliveries) == 0 {
		history := transferHandoff(prepared, *pending)
		switch {
		case fresh:
			deliveries = []contextDelivery{{transfer: pending.ID, outcome: domain.ContextTransferSuperseded}}
		case history != nil && acceptsContext(promptText):
			appContext = []provider.AppContextNote{handoff.FormatAppContextNote(history)}
			deliveries = []contextDelivery{{transfer: pending.ID, handoff: &history.ID, outcome: domain.ContextTransferConsumed}}
		}
	}
	if acceptsContext(promptText) {
		for _, merged := range pendingMergeBacks(prepared) {
			history := transferHandoff(prepared, merged)
			if history == nil {
				continue
			}
			appContext = append(appContext, handoff.FormatAppContextNote(history))
			deliveries = append(deliveries, contextDelivery{transfer: merged.ID, handoff: &history.ID, outcome: domain.ContextTransferConsumed})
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

func (w *EffectWorker) handleProviderTurnSteer(ctx context.Context, eff domain.OutboxEffect) error {
	proj, ok, err := w.engine.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok || proj.Thread.DeletedAt != nil {
		return err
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
	run := w.engine.resolveTargetRun(&proj, eff.Request.RunID)
	if run == nil || !domain.IsRunActive(run.Status) {
		return provider.ErrSteerDeclined
	}
	pt := resolveEffectProviderThread(&proj, run)
	turnID := findActiveProviderTurnID(&proj, run)
	if pt == nil || turnID == "" {
		return provider.ErrSteerDeclined
	}

	steerCtx, cancelSteer := context.WithTimeout(ctx, w.engine.setupTimeout)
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

func (w *EffectWorker) handleProviderTurnInterrupt(ctx context.Context, eff domain.OutboxEffect) error {
	proj, ok, err := w.engine.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok {
		return err
	}
	run := w.engine.resolveTargetRun(&proj, eff.Request.RunID)
	if run == nil {
		return nil
	}
	if domain.IsRunTerminal(run.Status) || run.Status == domain.RunStatusWaiting {
		return w.handleProviderSubagentsStop(ctx, eff)
	}
	if _, requested := proj.StopRequest(run.ID); !requested {
		return nil
	}
	handle, live := w.engine.sessions.GetByThread(eff.ThreadID)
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

	stopCtx, cancelStop := context.WithTimeout(ctx, w.engine.interruptTimeout)
	defer cancelStop()
	stopErr := w.awaitStop(stopCtx, eff.ThreadID, run.ID, handle.InterruptTurn(stopCtx, provider.InterruptTurnInput{
		ProviderThread: pt,
		ProviderTurnID: turnID,
	}))
	if ctx.Err() == nil && (errors.Is(stopErr, provider.ErrInterruptTimeout) || errors.Is(stopErr, context.DeadlineExceeded)) {
		return w.engine.markStopUnresponsive(ctx, eff, run.ID)
	}
	return stopErr
}

func (w *EffectWorker) awaitStop(stopCtx context.Context, threadID domain.ThreadID, runID domain.RunID, interruptErr error) error {
	if interruptErr != nil && !isNonRetryableInterruptError(interruptErr) {
		return interruptErr
	}
	_, err := w.engine.WaitForCondition(stopCtx, threadID, func(latest domain.ThreadProjection) bool {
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
	if w.engine.policy.ActiveRun(&proj) != nil || len(runningNativeSubagents(&proj)) > 0 {
		return nil
	}
	adapter, err := w.engine.registry.MustGet(proj.Thread.ProviderInstanceID)
	if err != nil {
		return nil
	}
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
	respCtx, cancelResp := context.WithTimeout(ctx, w.engine.setupTimeout)
	defer cancelResp()
	return handle.RespondToRuntimeRequest(respCtx, provider.RespondToRequestInput{
		RequestID: *eff.Request.RequestID,
		Decision:  eff.Request.Decision,
		Feedback:  eff.Request.Feedback,
		Answers:   eff.Request.Answers,
	})
}

func (w *EffectWorker) handleCheckpointCapture(ctx context.Context, eff domain.OutboxEffect) error {
	proj, ok, err := w.engine.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok || proj.Thread.DeletedAt != nil {
		return err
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

	if w.engine.disableCheckpoints || w.engine.checkpoints == nil {
		return complete(uncapturedCheckpoint(&proj, scope, eff.Request.RunID, domain.CheckpointStatusMissing, w.engine.now()))
	}

	var captured *checkpoint.Checkpoint
	if ordinal == 0 {
		captured, err = w.engine.checkpoints.CaptureBaseline(ctx, cwd, string(proj.Thread.ID))
	} else {
		if w.ensureBaselineCheckpoint(ctx, &proj, cwd, scope) {
			if refreshed, found, rerr := w.engine.GetThreadProjection(ctx, eff.ThreadID); rerr == nil && found {
				proj = refreshed
			}
		}
		parentRef := ""
		if prev := latestReadyCheckpoint(&proj); prev != nil && prev.Ref != "" {
			parentRef = string(prev.Ref)
		} else if ref, refErr := checkpoint.RefName(string(proj.Thread.ID), ordinal-1); refErr == nil {
			parentRef = ref
		}
		captured, err = w.engine.checkpoints.Capture(ctx, checkpoint.CaptureOptions{
			RepoDir:      cwd,
			ThreadID:     string(proj.Thread.ID),
			Ordinal:      ordinal,
			ParentRef:    parentRef,
			SkipIfExists: true,
		})
	}
	if err != nil {
		status := domain.CheckpointStatusError
		if errors.Is(err, checkpoint.ErrNotGitRepo) {
			status = domain.CheckpointStatusMissing
		}
		return complete(uncapturedCheckpoint(&proj, scope, eff.Request.RunID, status, w.engine.now()))
	}

	nodeID := scope.NodeID
	if run != nil && run.RootNodeID != nil {
		nodeID = *run.RootNodeID
	}
	files, totals := w.captureDiffSummary(ctx, &proj, cwd, ordinal, captured.Ref)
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

func (w *EffectWorker) captureDiffSummary(
	ctx context.Context,
	proj *domain.ThreadProjection,
	cwd string,
	ordinal int,
	toRef string,
) ([]domain.CheckpointFileSummary, *domain.CheckpointFileTotals) {
	if ordinal < 1 {
		return nil, nil
	}
	var fromRef string
	if prev := latestReadyCheckpoint(proj); prev != nil && prev.Ref != "" {
		fromRef = string(prev.Ref)
	} else if ref, err := checkpoint.RefName(string(proj.Thread.ID), ordinal-1); err == nil {
		fromRef = ref
	}
	if fromRef == "" {
		return nil, nil
	}
	diffRes, err := w.engine.checkpoints.DiffRefs(ctx, cwd, fromRef, toRef, checkpoint.WithStatOnly(true))
	if err != nil || diffRes == nil {
		return nil, nil
	}
	files := make([]domain.CheckpointFileSummary, len(diffRes.Files))
	for i, f := range diffRes.Files {
		files[i] = domain.CheckpointFileSummary{
			Path:      f.Path,
			Kind:      string(f.Status),
			Additions: f.Insertions,
			Deletions: f.Deletions,
		}
	}
	return files, &domain.CheckpointFileTotals{
		Count:     len(files),
		Additions: diffRes.TotalInsertions,
		Deletions: diffRes.TotalDeletions,
	}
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
	if err != nil || !ok || proj.Thread.DeletedAt != nil {
		return err
	}

	reqID := eff.CommandID
	if proj.Thread.RollbackRequestID != nil {
		reqID = *proj.Thread.RollbackRequestID
	}
	failID := domain.CommandID(fmt.Sprintf("cmd_rb_fail_%s", eff.ID))
	failRollback := func(msg string) error {
		_, err := w.engine.Dispatch(ctx, domain.CheckpointRollbackFailCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: failID,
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
	if !adapter.Capabilities().CanRollbackWithConversation() {
		return failRollback(fmt.Sprintf("provider %s cannot roll back conversation", proj.Thread.ProviderInstanceID))
	}
	cwd, err := w.resolveThreadCwd(ctx, proj)
	if err != nil {
		return failRollback(err.Error())
	}
	if eff.Request.RestoreFiles && eff.Request.Detail != "force" {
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

	// Coordinate provider conversation rollback BEFORE touching workspace files.
	pt := activeProviderThread(&proj, proj.Thread.ProviderInstanceID)
	if pt == nil ||
		(targetOrd == 0 && proj.Thread.ForkedFrom != nil) ||
		(targetOrd > 0 && targetPTurn.ProviderThreadID != pt.ID) {
		return w.queueRollbackFinish(ctx, eff, reqID, targetCP.ID, nil)
	}
	providerCtx, cancelProvider := context.WithTimeout(ctx, w.engine.setupTimeout)
	defer cancelProvider()
	var existingNative string
	if pt.NativeThreadRef != nil {
		existingNative = pt.NativeThreadRef.NativeID
	}
	handle, isNewSession, err := w.engine.sessions.EnsureSession(providerCtx, proj.Thread.ID, adapter, provider.OpenSessionInput{
		ThreadID:            proj.Thread.ID,
		ModelSelection:      proj.Thread.ModelSelection,
		InitialNativeThread: existingNative,
		RuntimePolicy: provider.RuntimePolicy{
			RuntimeMode:     proj.Thread.RuntimeMode,
			InteractionMode: proj.Thread.InteractionMode,
			Cwd:             cwd,
		},
	})
	if err != nil {
		return failRollback(fmt.Sprintf("failed to open provider session for rollback: %v", err))
	}
	if isNewSession {
		_ = w.engine.recordProviderSessionAttached(context.WithoutCancel(ctx), proj.Thread.ID, handle.ProviderSession())
	}
	if rewindErr := handle.RollbackThread(providerCtx, provider.RollbackThreadInput{
		ProviderThread: *pt,
		Target: provider.RollbackTarget{
			Type:          targetType,
			CheckpointID:  targetCP.ID,
			AppRunOrdinal: targetOrd,
			ProviderTurn:  targetPTurn,
		},
		ProviderThreadTurns: heldTurns(&proj, pt.ID),
		Tools:               w.engine.sessions.ToolsFor(handle, proj.Thread),
	}); rewindErr != nil {
		_, err := w.engine.amendThread(context.WithoutCancel(ctx), eff.ThreadID, failID, domain.CmdCheckpointRollbackFail, func(change *threadChange) error {
			return w.engine.abandonRollback(change, fmt.Sprintf("provider conversation rollback failed: %v", rewindErr))
		})
		return err
	}
	return w.queueRollbackFinish(ctx, eff, reqID, targetCP.ID, &pt.ID)
}

func (w *EffectWorker) queueRollbackFinish(ctx context.Context, eff domain.OutboxEffect, requestID domain.CommandID, checkpointID domain.CheckpointID, rewound *domain.ProviderThreadID) error {
	_, err := w.engine.amendThread(context.WithoutCancel(ctx), eff.ThreadID, domain.CommandID(fmt.Sprintf("cmd_rb_finish_%s", eff.ID)), domain.CmdCheckpointRollback, func(change *threadChange) error {
		change.addEffect(requestID, domain.OutboxEffectRequest{
			Type:             domain.EffectCheckpointRollbackFinish,
			CheckpointID:     &checkpointID,
			ScopeID:          eff.Request.ScopeID,
			RestoreFiles:     eff.Request.RestoreFiles,
			ProviderThreadID: rewound,
		})
		return nil
	})
	return err
}

func (w *EffectWorker) handleCheckpointRollbackFinish(ctx context.Context, eff domain.OutboxEffect) error {
	proj, ok, err := w.engine.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok || proj.Thread.DeletedAt != nil || eff.Request.CheckpointID == nil {
		return err
	}
	targetCP := findCheckpoint(&proj, *eff.Request.CheckpointID)
	if targetCP == nil {
		return fmt.Errorf("checkpoint %s not found", *eff.Request.CheckpointID)
	}
	cwd, err := w.resolveThreadCwd(ctx, proj)
	if err != nil {
		return err
	}
	snapshot := w.engine.checkpoints != nil && targetCP.Ref != ""
	completeID := domain.CommandID(fmt.Sprintf("cmd_rb_done_%s", eff.ID))
	_, completed, err := w.engine.store.Receipts().GetByCommandID(ctx, completeID)
	if err != nil {
		return err
	}
	if !completed {
		if proj.Thread.RollbackRequestID == nil {
			return nil
		}
		if snapshot && eff.Request.RestoreFiles {
			if err := w.engine.checkpoints.RestoreRef(ctx, cwd, string(targetCP.Ref)); err != nil {
				return fmt.Errorf("workspace restore failed after provider rollback: %w", err)
			}
		}
		scopeID := targetCP.ScopeID
		if eff.Request.ScopeID != nil && *eff.Request.ScopeID != "" {
			scopeID = *eff.Request.ScopeID
		}
		var restoredRef domain.CheckpointRef
		if eff.Request.RestoreFiles {
			restoredRef = targetCP.Ref
		}
		if _, err := w.engine.Dispatch(context.WithoutCancel(ctx), domain.CheckpointRollbackCompleteCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: completeID,
				ThreadID:  eff.ThreadID,
				Type:      domain.CmdCheckpointRollbackComplete,
			},
			RequestID:               *proj.Thread.RollbackRequestID,
			ScopeID:                 scopeID,
			CheckpointID:            targetCP.ID,
			RestoredRef:             restoredRef,
			RewoundProviderThreadID: eff.Request.ProviderThreadID,
		}); err != nil {
			return err
		}
	}
	if snapshot {
		_, _ = w.engine.checkpoints.DeleteRefsAfter(ctx, cwd, string(proj.Thread.ID), targetCP.OrdinalWithinScope)
	}
	return nil
}

func (w *EffectWorker) settleCancelledStart(ctx context.Context, eff domain.OutboxEffect, runID domain.RunID) {
	persistCtx := context.WithoutCancel(ctx)
	cmdID := domain.CommandID(fmt.Sprintf("cmd_start_cancel_%s", eff.ID))
	_, _ = w.engine.amendThread(persistCtx, eff.ThreadID, cmdID, domain.CmdRunInterrupt, func(change *threadChange) error {
		if change.proj.Thread.DeletedAt != nil {
			return nil
		}
		run := findRun(change.proj, runID)
		if run == nil || domain.IsRunTerminal(run.Status) || !interruptRequested(change.proj, runID) {
			return nil
		}
		return w.engine.concludeRun(change, runID, runOutcome{
			status: domain.RunStatusInterrupted,
			reason: "Interrupted before provider turn started",
		})
	})
}

func findRun(proj *domain.ThreadProjection, runID domain.RunID) *domain.Run {
	return findByID(proj.Runs, runID, func(r domain.Run) domain.RunID { return r.ID })
}

func findMessage(proj *domain.ThreadProjection, msgID domain.MessageID) *domain.ConversationMessage {
	return findByID(proj.Messages, msgID, func(m domain.ConversationMessage) domain.MessageID { return m.ID })
}

func findProviderThread(proj *domain.ThreadProjection, ptID domain.ProviderThreadID) *domain.ProviderThread {
	return findByID(proj.ProviderThreads, ptID, func(pt domain.ProviderThread) domain.ProviderThreadID { return pt.ID })
}

func findCheckpoint(proj *domain.ThreadProjection, cpID domain.CheckpointID) *domain.Checkpoint {
	return findByID(proj.Checkpoints, cpID, func(cp domain.Checkpoint) domain.CheckpointID { return cp.ID })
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
	if run.ActiveAttemptID != nil {
		for _, t := range slices.Backward(proj.ProviderTurns) {
			if t.RunAttemptID != nil && *t.RunAttemptID == *run.ActiveAttemptID {
				return t.ID
			}
		}
	}
	for _, t := range slices.Backward(proj.ProviderTurns) {
		if t.Status == domain.ProviderTurnRunning {
			return t.ID
		}
	}
	return ""
}

func hasBaselineCheckpoint(proj *domain.ThreadProjection) bool {
	return slices.ContainsFunc(proj.Checkpoints, func(cp domain.Checkpoint) bool {
		return cp.OrdinalWithinScope == 0 && cp.Status != domain.CheckpointStatusStale
	})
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
		if cp.Status != domain.CheckpointStatusStale {
			maxOrd = max(maxOrd, cp.OrdinalWithinScope)
		}
	}
	return maxOrd + 1
}

func ensureDefaultScope(proj *domain.ThreadProjection, cwd string, now time.Time) domain.CheckpointScope {
	if i := slices.IndexFunc(proj.CheckpointScopes, func(sc domain.CheckpointScope) bool {
		return sc.Kind == domain.CheckpointScopeRootRun
	}); i >= 0 {
		return proj.CheckpointScopes[i]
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
