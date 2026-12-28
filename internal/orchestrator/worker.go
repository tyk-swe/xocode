package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/trace"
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
	EffectID               domain.EffectID
	ThreadID               domain.ThreadID
	Type                   domain.OutboxEffectType
	Succeeded              bool
	RunID                  *domain.RunID
	AttemptID              *domain.RunAttemptID
	MessageID              *domain.MessageID
	RequestID              *domain.RuntimeRequestID
	ModelSelection         *domain.ModelSelection
	HookEvent              domain.LifecycleHookEvent
	HookContinueCheckpoint bool
	Reason                 string
	SteerDeclined          bool
	SessionGone            bool
	Error                  string
	Failure                *domain.ProviderFailure
}

type inFlightStart struct {
	runID  domain.RunID
	cancel context.CancelFunc
}

type effectHandler func(context.Context, domain.OutboxEffect) error
type EffectWorker struct {
	store                       *store.Store
	now                         func() time.Time
	handlers                    map[domain.OutboxEffectType]effectHandler
	recordPersistenceFailure    func(error)
	effectSettled               func(domain.ThreadID, domain.CommandID)
	reportTerminalEffectFailure func(context.Context, domain.OutboxEffect, error) error
	traceRecorder               trace.Recorder
	pacer                       *delegationPacer
	workerCount                 int
	pollInterval                time.Duration

	wakeCh        chan struct{}
	controlWakeCh chan struct{}

	startMu      sync.Mutex
	startCancels map[domain.ThreadID]*inFlightStart

	mu      sync.Mutex
	started bool
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

func newEffectWorker(engine *Engine, workerCount int, pollInterval time.Duration, recorder trace.Recorder) *EffectWorker {
	if workerCount <= 0 {
		workerCount = defaultWorkerCount
	}
	if pollInterval <= 0 {
		pollInterval = defaultWorkerPollInterval
	}
	return &EffectWorker{
		store: engine.store, now: engine.now, recordPersistenceFailure: engine.recordPersistenceFailure,
		reportTerminalEffectFailure: engine.Runs.reportTerminalEffectFailure,
		effectSettled:               engine.sink.effectSettled,
		traceRecorder:               recorder,
		handlers: map[domain.OutboxEffectType]effectHandler{
			domain.EffectProviderTurnRestart:         engine.Runs.handleProviderTurnRestart,
			domain.EffectProviderTurnStart:           engine.Runs.handleProviderTurnStart,
			domain.EffectProviderTurnSteer:           engine.Runs.handleProviderTurnSteer,
			domain.EffectProviderTurnInterrupt:       engine.Runs.handleProviderTurnInterrupt,
			domain.EffectProviderSessionDetach:       engine.Runtime.handleProviderSessionDetach,
			domain.EffectProviderApplyModelSelection: engine.Runtime.handleApplyModelSelection,
			domain.EffectProviderApplyPermissionMode: engine.Runtime.handleApplyPermissionMode,
			domain.EffectRuntimeRequestRespond:       engine.Runtime.handleRuntimeRequestRespond,
			domain.EffectCheckpointCapture:           engine.Checkpoints.handleCheckpointCapture,
			domain.EffectProviderThreadRollback:      engine.Checkpoints.handleProviderThreadRollback,
			domain.EffectCheckpointRollbackFinish:    engine.Checkpoints.handleCheckpointRollbackFinish,
			domain.EffectCheckpointRedo:              engine.Checkpoints.handleCheckpointRedo,
			domain.EffectCheckpointRedoPrune:         engine.Checkpoints.handleCheckpointRedoPrune,
			domain.EffectDelegatedTasksStop:          engine.Delegation.handleDelegatedTasksStop,
			domain.EffectDelegatedTasksTighten:       engine.Delegation.handleTaskTightening,
			domain.EffectProviderSubagentsStop:       engine.Runtime.handleProviderSubagentsStop,
			domain.EffectSubagentDeliver:             engine.Delegation.handleTaskDelivery,
			domain.EffectAttachmentCleanup: func(ctx context.Context, effect domain.OutboxEffect) error {
				return engine.Workspaces.RemoveUnreferencedAttachments(ctx, effect.Request.AttachmentIDs...)
			},
			domain.EffectThreadContentPurge:   engine.Workspaces.handleThreadContentPurge,
			domain.EffectWorktreeCleanup:      engine.Workspaces.handleWorktreeCleanup,
			domain.EffectProjectSettleScripts: engine.Workspaces.handleProjectSettleScripts,
			domain.EffectWorkspacePrepare:     engine.Workspaces.handleWorkspacePrepare,
			domain.EffectThreadTitleGenerate:  engine.Threads.handleThreadTitleGenerate,
			domain.EffectLifecycleHookRun:     engine.Runtime.handleLifecycleHookRun,
		},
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

func (w *EffectWorker) ExpediteThread(threadID domain.ThreadID) {
	if w == nil || threadID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = w.store.Outbox().Expedite(ctx, threadID, w.now())
	w.Wake()
}

func (w *EffectWorker) CancelInFlightStart(threadID domain.ThreadID, runID domain.RunID) {
	w.startMu.Lock()
	entry := w.startCancels[threadID]
	w.startMu.Unlock()
	if entry != nil && entry.cancel != nil && (runID == "" || entry.runID == runID) {
		entry.cancel()
	}
	if w.pacer != nil {
		if runID != "" {
			w.pacer.RemoveWaiter(runID)
		} else {
			w.pacer.ReleaseThread(threadID)
		}
	}
	w.ExpediteThread(threadID)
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
	nextAt, err := w.store.Outbox().NextClaimableAtOfTypes(ctx, filterTypes)
	if err != nil || nextAt == nil {
		return w.pollInterval
	}
	delay := nextAt.Sub(w.now())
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
		eff, ok, err = w.store.Outbox().ClaimNextOfTypes(ctx, workerID, w.now(), filterTypes)
	} else {
		eff, ok, err = w.store.Outbox().ClaimNext(ctx, workerID, w.now())
	}
	if err != nil || !ok {
		return false, err
	}
	w.Wake()

	execStart := time.Now().UTC()
	execErr := w.executeEffect(ctx, eff)
	execDur := time.Since(execStart)
	now := w.now()
	if execErr == nil {
		w.recordEffectSpan(eff, workerID, execStart, execDur, trace.StatusOK, trace.LevelInfo, nil)
		persistCtx := context.WithoutCancel(ctx)
		_, err := w.store.Outbox().Succeed(persistCtx, eff.ID, workerID, now)
		w.notePersistence(ctx, eff, err)
		w.effectSettled(eff.ThreadID, eff.CommandID)
		w.Wake()
		return true, nil
	}

	if errors.Is(execErr, errWorkspaceLeaseBusy) && ctx.Err() == nil {
		w.recordEffectSpan(eff, workerID, execStart, execDur, trace.StatusError, trace.LevelWarn, execErr)
		_, err := w.store.Outbox().Retry(ctx, eff.ID, workerID, execErr.Error(), 25*time.Millisecond, now)
		w.notePersistence(ctx, eff, err)
		return true, nil
	}
	var pacerErr *pacerDeferError
	if errors.As(execErr, &pacerErr) && ctx.Err() == nil {
		w.recordEffectSpan(eff, workerID, execStart, execDur, trace.StatusError, trace.LevelWarn, execErr)
		_, err := w.store.Outbox().Retry(ctx, eff.ID, workerID, pacerErr.Error(), pacerErr.Delay, now)
		w.notePersistence(ctx, eff, err)
		return true, nil
	}
	if isRetryableEffectError(eff, execErr) && eff.AttemptCount < maxEffectRetryAttempts && ctx.Err() == nil {
		w.recordEffectSpan(eff, workerID, execStart, execDur, trace.StatusError, trace.LevelWarn, execErr)
		backoff := time.Duration(eff.AttemptCount) * 50 * time.Millisecond
		_, err := w.store.Outbox().Retry(ctx, eff.ID, workerID, execErr.Error(), backoff, now)
		w.notePersistence(ctx, eff, err)
		return true, nil
	}

	w.recordEffectSpan(eff, workerID, execStart, execDur, trace.StatusError, trace.LevelError, execErr)
	w.notePersistence(ctx, eff, w.reportTerminalEffectFailure(ctx, eff, execErr))
	_, err = w.store.Outbox().Fail(ctx, eff.ID, workerID, execErr.Error(), now)
	w.notePersistence(ctx, eff, err)
	w.effectSettled(eff.ThreadID, eff.CommandID)
	w.Wake()
	return true, nil
}

func (w *EffectWorker) recordEffectSpan(eff domain.OutboxEffect, workerID string, start time.Time, dur time.Duration, status trace.Status, level trace.Level, err error) {
	if w.traceRecorder == nil {
		return
	}
	cause := ""
	errCode := ""
	waitMs := 0.0
	attrs := map[string]string{
		"worker": workerID,
	}
	if err != nil {
		cause = err.Error()
		var pacerErr *pacerDeferError
		switch {
		case errors.As(err, &pacerErr):
			errCode = string(pacerErr.Reason)
			waitMs = float64(pacerErr.Delay) / float64(time.Millisecond)
			attrs["pacer_reason"] = string(pacerErr.Reason)
			attrs["pacer_state"] = string(pacerErr.State)
			attrs["pacer_account"] = pacerErr.AccountKey
			attrs["pacer_delay_ms"] = strconv.FormatInt(pacerErr.Delay.Milliseconds(), 10)
			attrs["pacer_limit"] = strconv.Itoa(pacerErr.DelegatedLimit)
		case errors.Is(err, errWorkspaceLeaseBusy):
			errCode = "workspace_lease_busy"
		case errors.Is(err, context.DeadlineExceeded):
			errCode = "deadline_exceeded"
		case errors.Is(err, context.Canceled):
			errCode = "canceled"
		}
	}
	w.traceRecorder.Record(trace.Record{
		Name:       "outbox." + string(eff.Request.Type),
		Kind:       "worker",
		StartTime:  start,
		DurationMs: float64(dur) / float64(time.Millisecond),
		WaitMs:     waitMs,
		Status:     status,
		Level:      level,
		ErrorCode:  errCode,
		Cause:      cause,
		Attributes: attrs,
	})
}

func (w *EffectWorker) notePersistence(ctx context.Context, eff domain.OutboxEffect, err error) {
	if err != nil && ctx.Err() == nil {
		w.recordPersistenceFailure(fmt.Errorf("record %s effect %s: %w", eff.Request.Type, eff.ID, err))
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
		ErrThreadNotFound, ErrThreadDeleted, ErrCapabilityUnsupported, ErrWorkspaceMissing, checkpoint.ErrSharedWorkspace,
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
		domain.EffectCheckpointRollbackFinish,
		domain.EffectCheckpointRedo,
		domain.EffectThreadTitleGenerate,
		domain.EffectLifecycleHookRun:
		return false
	default:
		return true
	}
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
	handler, ok := w.handlers[eff.Request.Type]
	if !ok {
		return fmt.Errorf("effect worker: unsupported effect type %q", eff.Request.Type)
	}
	return handler(ctx, eff)
}
