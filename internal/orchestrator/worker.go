package orchestrator

import (
	"context"
	"errors"
	"fmt"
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
	defaultWorkerErrorBackoff   = 100 * time.Millisecond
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

type workerSlot struct {
	id   string
	jobs chan domain.OutboxEffect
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
	workerCount                 int
	pollInterval                time.Duration

	wakeCh chan struct{}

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
		workerCount:  workerCount,
		pollInterval: pollInterval,
		wakeCh:       make(chan struct{}, 1),
		startCancels: make(map[domain.ThreadID]*inFlightStart),
	}
}

func (w *EffectWorker) Wake() {
	select {
	case w.wakeCh <- struct{}{}:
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

	generalDoneCh := make(chan int, w.workerCount)
	generalWorkers := make([]workerSlot, w.workerCount)
	for i := range w.workerCount {
		slot := workerSlot{
			id:   fmt.Sprintf("worker-%d", i+1),
			jobs: make(chan domain.OutboxEffect, 1),
		}
		generalWorkers[i] = slot
		idx := i
		w.wg.Add(1)
		go w.runWorker(ctx, slot.id, slot.jobs, func() {
			generalDoneCh <- idx
		})
	}

	controlDoneCh := make(chan struct{}, 1)
	controlWorker := workerSlot{
		id:   "worker-control",
		jobs: make(chan domain.OutboxEffect, 1),
	}
	w.wg.Add(1)
	go w.runWorker(ctx, controlWorker.id, controlWorker.jobs, func() {
		controlDoneCh <- struct{}{}
	})

	w.wg.Add(1)
	go w.coordinate(ctx, generalWorkers, controlWorker, generalDoneCh, controlDoneCh)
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

func (w *EffectWorker) runWorker(
	ctx context.Context,
	workerID string,
	jobs <-chan domain.OutboxEffect,
	onDone func(),
) {
	defer w.wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case eff := <-jobs:
			w.executeAndSettle(ctx, workerID, eff)
			onDone()
		}
	}
}

func (w *EffectWorker) coordinate(
	ctx context.Context,
	generalWorkers []workerSlot,
	controlWorker workerSlot,
	generalDoneCh <-chan int,
	controlDoneCh <-chan struct{},
) {
	defer w.wg.Done()

	freeGeneral := make([]int, len(generalWorkers))
	for i := range generalWorkers {
		freeGeneral[i] = i
	}
	controlFree := true

	drainCompletions := func() bool {
		drained := false
		for {
			select {
			case idx := <-generalDoneCh:
				freeGeneral = append(freeGeneral, idx)
				drained = true
			case <-controlDoneCh:
				controlFree = true
				drained = true
			default:
				return drained
			}
		}
	}

	for {
		drainCompletions()
		if ctx.Err() != nil {
			return
		}

		if len(freeGeneral) == 0 && !controlFree {
			select {
			case <-ctx.Done():
				return
			case idx := <-generalDoneCh:
				freeGeneral = append(freeGeneral, idx)
			case <-controlDoneCh:
				controlFree = true
			}
			continue
		}

		select {
		case <-w.wakeCh:
		default:
		}

		var claimErr error
		if controlFree {
			eff, ok, err := w.store.Outbox().ClaimNextOfTypes(ctx, controlWorker.id, w.now(), controlEffectTypes)
			if err != nil {
				claimErr = err
			} else if ok {
				controlFree = false
				controlWorker.jobs <- eff
			}
		}

		if claimErr == nil {
			for len(freeGeneral) > 0 {
				idx := freeGeneral[len(freeGeneral)-1]
				eff, ok, err := w.store.Outbox().ClaimNext(ctx, generalWorkers[idx].id, w.now())
				if err != nil {
					claimErr = err
					break
				}
				if !ok {
					break
				}
				freeGeneral = freeGeneral[:len(freeGeneral)-1]
				generalWorkers[idx].jobs <- eff
			}
		}

		if claimErr != nil && ctx.Err() != nil {
			return
		}
		if drainCompletions() {
			continue
		}
		if len(freeGeneral) == 0 && !controlFree {
			continue
		}

		var (
			waitDur     time.Duration
			waitForever bool
		)
		if claimErr != nil {
			waitDur = w.errorBackoff()
		} else {
			var filterTypes []domain.OutboxEffectType
			if len(freeGeneral) == 0 {
				filterTypes = controlEffectTypes
			}
			waitDur, waitForever = w.nextWait(ctx, filterTypes)
			if ctx.Err() != nil {
				return
			}
		}

		if !waitForever && waitDur <= 0 {
			continue
		}

		if waitForever {
			select {
			case <-ctx.Done():
				return
			case <-w.wakeCh:
			case idx := <-generalDoneCh:
				freeGeneral = append(freeGeneral, idx)
			case <-controlDoneCh:
				controlFree = true
			}
			continue
		}

		timer := time.NewTimer(waitDur)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-w.wakeCh:
			timer.Stop()
		case idx := <-generalDoneCh:
			timer.Stop()
			freeGeneral = append(freeGeneral, idx)
		case <-controlDoneCh:
			timer.Stop()
			controlFree = true
		case <-timer.C:
		}
	}
}

func (w *EffectWorker) errorBackoff() time.Duration {
	if w.pollInterval > 0 {
		return w.pollInterval
	}
	return defaultWorkerErrorBackoff
}

func (w *EffectWorker) nextWait(ctx context.Context, filterTypes []domain.OutboxEffectType) (time.Duration, bool) {
	nextAt, err := w.store.Outbox().NextClaimableAtOfTypes(ctx, filterTypes)
	if err != nil {
		return w.errorBackoff(), false
	}
	if nextAt == nil {
		if w.pollInterval > 0 {
			return w.pollInterval, false
		}
		return 0, true
	}
	delay := nextAt.Sub(w.now())
	if delay <= 0 {
		return 0, false
	}
	if w.pollInterval > 0 && w.pollInterval < delay {
		return w.pollInterval, false
	}
	return delay, false
}

func (w *EffectWorker) executeAndSettle(ctx context.Context, workerID string, eff domain.OutboxEffect) {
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
		return
	}

	if errors.Is(execErr, errWorkspaceLeaseBusy) && ctx.Err() == nil {
		w.recordEffectSpan(eff, workerID, execStart, execDur, trace.StatusError, trace.LevelWarn, execErr)
		_, err := w.store.Outbox().Retry(ctx, eff.ID, workerID, execErr.Error(), 25*time.Millisecond, now)
		w.notePersistence(ctx, eff, err)
		return
	}
	if isRetryableEffectError(eff, execErr) && eff.AttemptCount < maxEffectRetryAttempts && ctx.Err() == nil {
		w.recordEffectSpan(eff, workerID, execStart, execDur, trace.StatusError, trace.LevelWarn, execErr)
		backoff := time.Duration(eff.AttemptCount) * 50 * time.Millisecond
		_, err := w.store.Outbox().Retry(ctx, eff.ID, workerID, execErr.Error(), backoff, now)
		w.notePersistence(ctx, eff, err)
		return
	}

	w.recordEffectSpan(eff, workerID, execStart, execDur, trace.StatusError, trace.LevelError, execErr)
	w.notePersistence(ctx, eff, w.reportTerminalEffectFailure(ctx, eff, execErr))
	_, err := w.store.Outbox().Fail(ctx, eff.ID, workerID, execErr.Error(), now)
	w.notePersistence(ctx, eff, err)
	w.effectSettled(eff.ThreadID, eff.CommandID)
}

func (w *EffectWorker) recordEffectSpan(eff domain.OutboxEffect, workerID string, start time.Time, dur time.Duration, status trace.Status, level trace.Level, err error) {
	if w.traceRecorder == nil {
		return
	}
	cause := ""
	errCode := ""
	if err != nil {
		cause = err.Error()
		if errors.Is(err, errWorkspaceLeaseBusy) {
			errCode = "workspace_lease_busy"
		} else if errors.Is(err, context.DeadlineExceeded) {
			errCode = "deadline_exceeded"
		} else if errors.Is(err, context.Canceled) {
			errCode = "canceled"
		}
	}
	w.traceRecorder.Record(trace.Record{
		Name:       "outbox." + string(eff.Request.Type),
		Kind:       "worker",
		StartTime:  start,
		DurationMs: float64(dur) / float64(time.Millisecond),
		Status:     status,
		Level:      level,
		ErrorCode:  errCode,
		Cause:      cause,
		Attributes: map[string]string{
			"worker": workerID,
		},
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
