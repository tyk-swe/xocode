package scheduler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/proc"
	"github.com/tyk-swe/xocode/internal/store"
)

const (
	tickInterval       = 5 * time.Second
	fixedScheduleGrace = 10 * time.Minute
	maxConcurrentTasks = 4
	maxConcurrentGates = 8
	maxConcurrentHooks = 4
	defaultGateTimeout = 60 * time.Second
	gateOutputLimit    = 4 * 1024
	gateReasonMaxLen   = 200
)

var (
	ErrTaskNotFound   = errors.New("scheduled task not found")
	errTaskRunning    = errors.New("scheduled task is already running")
	errTaskNotDue     = errors.New("scheduled task is not due")
	errRunInterrupted = errors.New("xocode stopped before it saved whether this run started")
)

type Option func(*Scheduler)

type TickHook func(ctx context.Context, now time.Time)

func WithTickHook(fn TickHook) Option {
	return func(s *Scheduler) {
		if fn != nil {
			s.tickHooks = append(s.tickHooks, fn)
		}
	}
}

type ModelResolver func(ctx context.Context, projectID domain.ProjectID, requested domain.ModelSelection) (domain.ModelSelection, string, error)

type UsageLimitFailover func(ctx context.Context, projectID domain.ProjectID, primary domain.ModelSelection, now time.Time) (domain.ModelSelection, string, bool)

func WithModelResolver(fn ModelResolver) Option {
	return func(s *Scheduler) { s.modelResolver = fn }
}

func WithUsageLimitFailover(fn UsageLimitFailover) Option {
	return func(s *Scheduler) { s.usageLimitFailover = fn }
}

type systemNoticeRecorder interface {
	RecordSystemNotice(ctx context.Context, threadID domain.ThreadID, runID *domain.RunID, severity, text string) error
}

type ThreadCreator interface {
	CreateThread(context.Context, orchestrator.CreateThreadInput) (domain.ThreadProjection, error)
}
type Scheduler struct {
	store              *store.Store
	threads            ThreadCreator
	runs               *orchestrator.Runs
	clock              func() time.Time
	gateTimeout        time.Duration
	usageLimitRetry    bool
	modelResolver      ModelResolver
	usageLimitFailover UsageLimitFailover
	capabilities       CapabilityLookup
	compactionConfig   func() config.CompactionConfig
	secrets            SecretStore
	tickHooks          []TickHook

	mu                  sync.Mutex
	runCtx              context.Context
	cancel              context.CancelFunc
	running             map[domain.ScheduledTaskID]bool
	runningHooks        map[int]bool
	failedCompactions   map[domain.RunID]struct{}
	idleCompactionSkips map[domain.ThreadID]idleCompactionSkipEntry
	usageLimitWaits     map[domain.ThreadID]usageLimitWaitEntry
	webhookBaseURL      string
	webhookRates        map[string][]time.Time
	webhookDedupe       map[string]map[string]time.Time
	failoverEpoch       atomic.Uint64
	taskSem             chan struct{}
	gateSem             chan struct{}
	hookSem             chan struct{}
	deferredTasks       atomic.Bool
	deferredGates       atomic.Bool
	wakeCh              chan struct{}
	wg                  sync.WaitGroup
	workerWg            sync.WaitGroup
}

func New(st *store.Store, threads ThreadCreator, runs *orchestrator.Runs, opts ...Option) *Scheduler {
	s := &Scheduler{
		store:               st,
		threads:             threads,
		runs:                runs,
		clock:               func() time.Time { return time.Now().UTC() },
		gateTimeout:         defaultGateTimeout,
		running:             map[domain.ScheduledTaskID]bool{},
		runningHooks:        map[int]bool{},
		failedCompactions:   map[domain.RunID]struct{}{},
		idleCompactionSkips: map[domain.ThreadID]idleCompactionSkipEntry{},
		usageLimitWaits:     map[domain.ThreadID]usageLimitWaitEntry{},
		webhookRates:        map[string][]time.Time{},
		webhookDedupe:       map[string]map[string]time.Time{},
		taskSem:             make(chan struct{}, maxConcurrentTasks),
		gateSem:             make(chan struct{}, maxConcurrentGates),
		hookSem:             make(chan struct{}, maxConcurrentHooks),
		wakeCh:              make(chan struct{}, 1),
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

func lookupPendingReceiptRun(
	ctx context.Context,
	receipts *store.CommandReceiptStore,
	projections *store.ProjectionStore,
	task domain.ScheduledTask,
) (bool, *domain.ThreadID, *domain.RunID, bool, error) {
	if task.PendingCommandID == "" || receipts == nil {
		return false, nil, nil, false, nil
	}
	receipt, found, err := receipts.GetByCommandID(ctx, task.PendingCommandID)
	if err != nil {
		return false, nil, nil, false, err
	}
	if !found || receipt.Status != domain.ReceiptAccepted {
		return false, nil, nil, false, nil
	}
	var threadID *domain.ThreadID
	var runID *domain.RunID
	unfinished := false
	if receipt.AggregateKind == domain.AggregateThread && receipt.AggregateID != "" {
		tid := domain.ThreadID(receipt.AggregateID)
		threadID = &tid
		if projections != nil && task.PendingMessageID != "" {
			proj, ok, projErr := projections.Get(ctx, tid)
			if projErr != nil {
				return false, nil, nil, false, projErr
			}
			if ok && proj.Thread.DeletedAt == nil {
				for i := len(proj.Runs) - 1; i >= 0; i-- {
					if proj.Runs[i].UserMessageID == task.PendingMessageID {
						id := proj.Runs[i].ID
						runID = &id
						unfinished = !domain.IsRunTerminal(proj.Runs[i].Status)
						break
					}
				}
			}
		}
	}
	return true, threadID, runID, unfinished, nil
}

func SettleInterruptedRuns(
	ctx context.Context,
	tasks *store.ScheduledTaskStore,
	receipts *store.CommandReceiptStore,
	projections *store.ProjectionStore,
	now time.Time,
) error {
	all, err := tasks.List(ctx, "")
	if err != nil {
		return err
	}
	for _, task := range all {
		if task.LastRunStatus != domain.ScheduledTaskStatusRunning {
			continue
		}
		if task.PendingCommandID != "" && receipts != nil {
			accepted, threadID, runID, _, err := lookupPendingReceiptRun(ctx, receipts, projections, task)
			if err != nil {
				return err
			}
			if accepted {
				if err := tasks.Upsert(ctx, finishRun(task, threadID, runID, nil, now)); err != nil {
					return err
				}
				continue
			}
			if task.Schedule.Type == domain.ScheduleTypeOnce {
				restored := task
				restored.Enabled = task.PriorEnabled
				if restored.Enabled {
					restored.NextRunAt = cmp.Or(task.PriorNextRunAt, task.Schedule.RunAt)
				} else {
					restored.NextRunAt = nil
				}
				restored.LastRunStatus = domain.ScheduledTaskStatusIdle
				restored.LastRunError = ""
				if restored.RunCount > 0 {
					restored.RunCount--
				}
				restored.PendingCommandID = ""
				restored.PendingMessageID = ""
				restored.PendingThreadCleared = false
				restored.PriorNextRunAt = nil
				restored.PriorEnabled = false
				restored.ActiveCommandID = ""
				restored.UpdatedAt = now
				if err := tasks.Upsert(ctx, restored); err != nil {
					return err
				}
				continue
			}
		}
		if err := tasks.Upsert(ctx, finishRun(task, nil, nil, errRunInterrupted, now)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Scheduler) Start(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	s.runCtx = runCtx
	s.cancel = cancel
	s.wg.Add(1)
	go s.loop(runCtx)
}

func (s *Scheduler) Close() {
	s.mu.Lock()
	cancel := s.cancel
	s.cancel = nil
	s.runCtx = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
	s.workerWg.Wait()
}

func (s *Scheduler) Wake() {
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

func (s *Scheduler) loop(ctx context.Context) {
	defer s.wg.Done()
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()
	for {
		s.tickAsync(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.wakeCh:
		}
	}
}

func (s *Scheduler) tick(ctx context.Context) {
	s.tickAsync(ctx)
	s.waitWorkers()
}

func (s *Scheduler) waitWorkers() {
	s.workerWg.Wait()
}

func (s *Scheduler) tickAsync(ctx context.Context) {
	now := s.clock()
	s.pollThreadMaintenance(ctx, now)
	due, err := s.store.ScheduledTasks().ListDue(ctx, now)
	if err == nil {
		for _, task := range due {
			if ctx.Err() != nil {
				return
			}
			s.dispatchTaskAsync(ctx, task)
		}
	}
	for idx, hook := range s.tickHooks {
		if ctx.Err() != nil {
			return
		}
		s.dispatchHookAsync(ctx, idx, hook, now)
	}
}

func (s *Scheduler) pollThreadMaintenance(ctx context.Context, now time.Time) {
	cfg := s.effectiveCompactionConfig()
	idleCompaction := s.capabilities != nil && cfg.EffectiveIdleMode() == config.IdleCompactionBeforeCacheExpiry
	if !s.usageLimitRetry && !idleCompaction {
		return
	}
	filter := store.ThreadListFilter{
		UsageLimitRetryCandidates: s.usageLimitRetry,
		PromptCacheCandidates:     idleCompaction,
	}
	if idleCompaction {
		lead := cfg.EffectiveIdleLead()
		after := now.Add(-time.Second).UTC()
		before := now.Add(lead + time.Second).UTC()
		filter.PromptCacheAfter = &after
		filter.PromptCacheBefore = &before
	}
	shells, err := s.store.Projections().ListShells(ctx, filter)
	if err != nil {
		return
	}
	if s.usageLimitRetry {
		s.resumeUsageLimitedShells(ctx, shells, now)
	}
	if idleCompaction {
		s.compactIdleShells(ctx, shells, now, cfg)
	}
}

func (s *Scheduler) dispatchTaskAsync(ctx context.Context, task domain.ScheduledTask) {
	if strings.TrimSpace(task.GateScript) != "" {
		s.dispatchGatedTaskAsync(ctx, task.ID)
		return
	}
	s.dispatchUngatedTaskAsync(ctx, task.ID)
}

func (s *Scheduler) dispatchUngatedTaskAsync(ctx context.Context, id domain.ScheduledTaskID) {
	if !s.markRunning(id) {
		return
	}
	select {
	case s.taskSem <- struct{}{}:
	default:
		s.deferredTasks.Store(true)
		if len(s.taskSem) < cap(s.taskSem) {
			s.Wake()
		}
		s.clearRunning(id)
		return
	}
	s.workerWg.Add(1)
	go func() {
		defer s.workerWg.Done()
		defer s.clearRunning(id)
		s.runUngatedWithTaskSlot(ctx, id)
	}()
}

func (s *Scheduler) dispatchGatedTaskAsync(ctx context.Context, id domain.ScheduledTaskID) {
	if !s.markRunning(id) {
		return
	}
	select {
	case s.gateSem <- struct{}{}:
	default:
		s.deferredGates.Store(true)
		if len(s.gateSem) < cap(s.gateSem) {
			s.Wake()
		}
		s.clearRunning(id)
		return
	}
	s.workerWg.Add(1)
	go func() {
		defer s.workerWg.Done()
		defer s.clearRunning(id)
		claimed, ready := s.claimAndEvaluateWithGateSlot(ctx, id)
		if !ready {
			return
		}
		s.acquireAndDispatchClaimed(ctx, claimed)
	}()
}

func (s *Scheduler) runUngatedWithTaskSlot(ctx context.Context, id domain.ScheduledTaskID) {
	claimed, gate, handOff := s.claimWithTaskSlotOrHandOff(ctx, id)
	if !handOff {
		return
	}
	if !s.evaluateClaimedWithGateSlot(ctx, claimed, gate) {
		return
	}
	s.acquireAndDispatchClaimed(ctx, claimed)
}

func (s *Scheduler) claimWithTaskSlotOrHandOff(ctx context.Context, id domain.ScheduledTaskID) (domain.ScheduledTask, string, bool) {
	defer s.releaseTaskSlot()
	claimed, skipped, err := s.claim(ctx, id, isDue, true)
	if err != nil || skipped || claimed.LastRunStatus == domain.ScheduledTaskStatusFailed {
		return domain.ScheduledTask{}, "", false
	}
	if gate := strings.TrimSpace(claimed.GateScript); gate != "" {
		return claimed, gate, true
	}
	_, _ = s.dispatchAndSettle(ctx, claimed)
	return domain.ScheduledTask{}, "", false
}

func (s *Scheduler) evaluateClaimedWithGateSlot(ctx context.Context, claimed domain.ScheduledTask, gate string) bool {
	if !s.acquireGateSlot(ctx) {
		_, _ = s.settle(context.WithoutCancel(ctx), claimed, nil, nil, ctx.Err())
		return false
	}
	defer s.releaseGateSlot()
	if reason, ok := s.evaluateGate(ctx, claimed, gate); !ok {
		_, _ = s.settleSkipped(context.WithoutCancel(ctx), claimed, reason)
		return false
	}
	return true
}

func (s *Scheduler) claimAndEvaluateWithGateSlot(ctx context.Context, id domain.ScheduledTaskID) (domain.ScheduledTask, bool) {
	defer s.releaseGateSlot()
	claimed, skipped, err := s.claim(ctx, id, isDue, true)
	if err != nil || skipped || claimed.LastRunStatus == domain.ScheduledTaskStatusFailed {
		return domain.ScheduledTask{}, false
	}
	if gate := strings.TrimSpace(claimed.GateScript); gate != "" {
		if reason, ok := s.evaluateGate(ctx, claimed, gate); !ok {
			_, _ = s.settleSkipped(context.WithoutCancel(ctx), claimed, reason)
			return domain.ScheduledTask{}, false
		}
	}
	return claimed, true
}

func (s *Scheduler) acquireAndDispatchClaimed(ctx context.Context, claimed domain.ScheduledTask) {
	if !s.acquireTaskSlot(ctx) {
		_, _ = s.settle(context.WithoutCancel(ctx), claimed, nil, nil, ctx.Err())
		return
	}
	defer s.releaseTaskSlot()
	_, _ = s.dispatchAndSettle(ctx, claimed)
}

func (s *Scheduler) dispatchAndSettle(ctx context.Context, claimed domain.ScheduledTask) (domain.ScheduledTask, error) {
	threadID, runID, runErr := s.dispatch(ctx, claimed)
	settled, err := s.settle(context.WithoutCancel(ctx), claimed, threadID, runID, runErr)
	return settled, errors.Join(runErr, err)
}

func (s *Scheduler) acquireTaskSlot(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	select {
	case s.taskSem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (s *Scheduler) acquireGateSlot(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	select {
	case s.gateSem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (s *Scheduler) releaseTaskSlot() {
	<-s.taskSem
	if s.deferredTasks.Swap(false) {
		s.Wake()
	}
}

func (s *Scheduler) releaseGateSlot() {
	<-s.gateSem
	if s.deferredGates.Swap(false) {
		s.Wake()
	}
}

func (s *Scheduler) dispatchHookAsync(ctx context.Context, idx int, hook TickHook, now time.Time) {
	if !s.markHookRunning(idx) {
		return
	}
	select {
	case s.hookSem <- struct{}{}:
	default:
		s.clearHookRunning(idx)
		return
	}
	s.workerWg.Add(1)
	go func() {
		defer s.workerWg.Done()
		defer func() { <-s.hookSem }()
		defer s.clearHookRunning(idx)
		hook(ctx, now)
	}()
}

func (s *Scheduler) SaveTask(ctx context.Context, task domain.ScheduledTask) (domain.ScheduledTask, error) {
	return s.SaveTaskForRequest(ctx, task, "")
}

func (s *Scheduler) SaveTaskForRequest(ctx context.Context, task domain.ScheduledTask, creationID domain.ScheduledTaskID) (domain.ScheduledTask, error) {
	res, err := s.SaveTaskWithResult(ctx, task, creationID)
	return res.Task, err
}

func (s *Scheduler) SaveTaskWithResult(ctx context.Context, task domain.ScheduledTask, creationID domain.ScheduledTaskID) (SaveTaskResult, error) {
	now := s.clock()
	next, err := ComputeNextRun(task.Schedule, now)
	if err != nil {
		return SaveTaskResult{}, err
	}
	saved := task
	if task.ID == "" {
		saved.ID = cmp.Or(creationID, domain.NewScheduledTaskID())
		saved.CreatedAt = now
		saved.LastRunStatus = domain.ScheduledTaskStatusIdle
	}
	saved.UpdatedAt = now
	saved.NextRunAt = nil
	if saved.Enabled {
		saved.NextRunAt = next
	}

	var existingWebhook *domain.WebhookScheduleConfig
	if task.ID != "" {
		if existing, found, getErr := s.store.ScheduledTasks().Get(ctx, task.ID); getErr == nil && found {
			existingWebhook = existing.Schedule.Webhook
		}
	} else if creationID != "" {
		if existing, found, getErr := s.store.ScheduledTasks().Get(ctx, creationID); getErr == nil && found {
			return SaveTaskResult{Task: existing}, nil
		}
	}

	var webhookPath string
	if saved.Schedule.Type == domain.ScheduleTypeWebhook {
		cfg, path, prepErr := s.prepareWebhookConfigForSave(ctx, existingWebhook, saved.Schedule.Webhook)
		if prepErr != nil {
			return SaveTaskResult{}, prepErr
		}
		saved.Schedule.Webhook = cfg
		webhookPath = path
	} else {
		saved.Schedule.Webhook = nil
	}

	var replacedSecretRef domain.SecretRef
	if existingWebhook != nil && existingWebhook.HMAC != nil && existingWebhook.HMAC.SecretRef != "" {
		newRef := domain.SecretRef("")
		if saved.Schedule.Webhook != nil && saved.Schedule.Webhook.HMAC != nil {
			newRef = saved.Schedule.Webhook.HMAC.SecretRef
		}
		if newRef != existingWebhook.HMAC.SecretRef {
			replacedSecretRef = existingWebhook.HMAC.SecretRef
		}
	}

	createdNew := false
	err = s.store.WithTx(ctx, func(tx *store.Tx) error {
		if task.ID != "" {
			existing, found, err := tx.ScheduledTasks().Get(ctx, task.ID)
			if err != nil {
				return err
			}
			if !found {
				return fmt.Errorf("%w: %s", ErrTaskNotFound, saved.ID)
			}
			scheduleUnchanged := schedulesEqual(existing.Schedule, saved.Schedule)
			staleCompletedOnce := !task.UpdatedAt.IsZero() && task.RunCount < existing.RunCount &&
				existing.Schedule.Type == domain.ScheduleTypeOnce && !existing.Enabled && saved.Enabled && scheduleUnchanged
			if staleCompletedOnce {
				saved.Enabled = false
				saved.NextRunAt = nil
			} else if saved.Enabled && existing.Enabled && scheduleUnchanged && existing.NextRunAt != nil {
				saved.NextRunAt = existing.NextRunAt
			}
			saved.CreatedAt = existing.CreatedAt
			saved.LastRunAt = existing.LastRunAt
			saved.LastRunStatus = existing.LastRunStatus
			saved.LastRunError = existing.LastRunError
			saved.RunCount = existing.RunCount
			saved.ActiveThreadID = existing.ActiveThreadID
			saved.ActiveRunID = existing.ActiveRunID
			saved.ActiveCommandID = existing.ActiveCommandID
			saved.PendingCommandID = existing.PendingCommandID
			saved.PendingMessageID = existing.PendingMessageID
			saved.PendingThreadCleared = existing.PendingThreadCleared
			saved.PriorNextRunAt = existing.PriorNextRunAt
			saved.PriorEnabled = existing.PriorEnabled
			if !scheduleUnchanged || saved.Enabled != existing.Enabled {
				saved.PriorNextRunAt = saved.NextRunAt
				saved.PriorEnabled = saved.Enabled
			}
			clearingThread := saved.ThreadID == nil && ((saved.BoundThreadID == nil && existing.BoundThreadID != nil) || (saved.UseWorktree && !existing.UseWorktree))
			if clearingThread {
				if existing.PendingCommandID != "" {
					saved.PendingThreadCleared = true
				}
			} else {
				saved.ThreadID = existing.ThreadID
			}
			updated, err := tx.ScheduledTasks().UpdateExisting(ctx, saved)
			if err != nil {
				return err
			}
			if !updated {
				return fmt.Errorf("%w: %s", ErrTaskNotFound, saved.ID)
			}
			return nil
		}
		if creationID != "" {
			existing, found, err := tx.ScheduledTasks().Get(ctx, creationID)
			if err != nil {
				return err
			}
			if found {
				saved = existing
				return nil
			}
		}
		createdNew = true
		return tx.ScheduledTasks().Upsert(ctx, saved)
	})
	if err != nil {
		return SaveTaskResult{}, err
	}
	if replacedSecretRef != "" && s.secrets != nil {
		_ = s.secrets.Delete(replacedSecretRef)
	}
	if !createdNew && task.ID == "" {
		webhookPath = ""
	}
	s.Wake()
	return SaveTaskResult{Task: saved, WebhookPath: webhookPath}, nil
}

func (s *Scheduler) ListTasks(ctx context.Context, projectID domain.ProjectID, taskID domain.ScheduledTaskID) ([]domain.ScheduledTask, error) {
	if taskID != "" {
		task, ok, err := s.store.ScheduledTasks().Get(ctx, taskID)
		if err != nil {
			return nil, err
		}
		if !ok || projectID != "" && task.ProjectID != projectID {
			return []domain.ScheduledTask{}, nil
		}
		return []domain.ScheduledTask{task}, nil
	}
	return s.store.ScheduledTasks().List(ctx, projectID)
}

func (s *Scheduler) DeleteTask(ctx context.Context, id domain.ScheduledTaskID) (bool, error) {
	existing, found, _ := s.store.ScheduledTasks().Get(ctx, id)
	deleted, err := s.store.ScheduledTasks().Delete(ctx, id)
	if err == nil && deleted {
		if found && existing.Schedule.Webhook != nil {
			s.clearWebhookState(existing.Schedule.Webhook.HookID)
			if existing.Schedule.Webhook.HMAC != nil && existing.Schedule.Webhook.HMAC.SecretRef != "" && s.secrets != nil {
				_ = s.secrets.Delete(existing.Schedule.Webhook.HMAC.SecretRef)
			}
		}
		_ = s.store.WebhookDeliveries().DeleteByTask(ctx, id)
		s.Wake()
	}
	return deleted, err
}

func (s *Scheduler) RunNow(ctx context.Context, id domain.ScheduledTaskID, authorize func(domain.ScheduledTask) error) (domain.ScheduledTask, error) {
	return s.execute(ctx, id, func(task domain.ScheduledTask, _ time.Time) error { return authorize(task) }, false)
}

func isDue(task domain.ScheduledTask, now time.Time) error {
	if !task.Enabled || task.NextRunAt == nil || task.NextRunAt.After(now) {
		return errTaskNotDue
	}
	return nil
}

func (s *Scheduler) execute(ctx context.Context, id domain.ScheduledTaskID, admit func(domain.ScheduledTask, time.Time) error, scheduled bool) (domain.ScheduledTask, error) {
	return s.executeWithPrompt(ctx, id, "", admit, scheduled)
}

func (s *Scheduler) executeWithPrompt(ctx context.Context, id domain.ScheduledTaskID, promptOverride string, admit func(domain.ScheduledTask, time.Time) error, scheduled bool) (domain.ScheduledTask, error) {
	if !s.markRunning(id) {
		return domain.ScheduledTask{}, fmt.Errorf("%w: %s", errTaskRunning, id)
	}
	defer s.clearRunning(id)
	return s.executeMarkedWithPrompt(ctx, id, promptOverride, admit, scheduled)
}

func (s *Scheduler) executeMarkedWithPrompt(ctx context.Context, id domain.ScheduledTaskID, promptOverride string, admit func(domain.ScheduledTask, time.Time) error, scheduled bool) (domain.ScheduledTask, error) {
	claimed, skipped, err := s.claim(ctx, id, admit, scheduled)
	if err != nil {
		return domain.ScheduledTask{}, err
	}
	if skipped {
		return claimed, nil
	}
	if claimed.LastRunStatus == domain.ScheduledTaskStatusFailed {
		return claimed, errors.New(claimed.LastRunError)
	}
	if gate := strings.TrimSpace(claimed.GateScript); gate != "" {
		if reason, ok := s.evaluateGate(ctx, claimed, gate); !ok {
			return s.settleSkipped(context.WithoutCancel(ctx), claimed, reason)
		}
	}
	if promptOverride != "" {
		claimed.Prompt = promptOverride
	}
	return s.dispatchAndSettle(ctx, claimed)
}

func (s *Scheduler) markRunning(id domain.ScheduledTaskID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running[id] {
		return false
	}
	s.running[id] = true
	return true
}

func (s *Scheduler) clearRunning(id domain.ScheduledTaskID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.running, id)
}

func (s *Scheduler) markHookRunning(idx int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runningHooks[idx] {
		return false
	}
	s.runningHooks[idx] = true
	return true
}

func (s *Scheduler) clearHookRunning(idx int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.runningHooks, idx)
}

func (s *Scheduler) claim(ctx context.Context, id domain.ScheduledTaskID, admit func(domain.ScheduledTask, time.Time) error, scheduled bool) (domain.ScheduledTask, bool, error) {
	now := s.clock()
	var claimed domain.ScheduledTask
	found := false
	skipped := false
	err := s.store.WithTx(ctx, func(tx *store.Tx) error {
		task, ok, err := tx.ScheduledTasks().Get(ctx, id)
		if err != nil || !ok {
			return err
		}
		if err := admit(task, now); err != nil {
			return err
		}
		if scheduled && task.Schedule.Type == domain.ScheduleTypeFixedTime && task.NextRunAt != nil && now.Sub(*task.NextRunAt) > fixedScheduleGrace {
			latest, latestErr := latestFixedTimeOccurrence(task.Schedule, *task.NextRunAt, now)
			if latestErr != nil || latest == nil || now.Sub(*latest) > fixedScheduleGrace {
				missed := task
				missed.UpdatedAt = now
				missed.LastRunStatus = domain.ScheduledTaskStatusMissed
				missedAt := task.NextRunAt
				if latest != nil {
					missedAt = latest
				}
				missed.LastRunError = fmt.Sprintf("missed scheduled time %s", missedAt.UTC().Format(time.RFC3339))
				next, nextErr := ComputeNextRun(task.Schedule, now)
				if nextErr != nil {
					missed.Enabled = false
					missed.NextRunAt = nil
					missed.LastRunStatus = domain.ScheduledTaskStatusFailed
					missed.LastRunError = nextErr.Error()
				} else {
					missed.NextRunAt = next
				}
				claimed, found, skipped = missed, true, true
				return tx.ScheduledTasks().Upsert(ctx, missed)
			}
		}
		if scheduled && task.Schedule.Type != domain.ScheduleTypeOnce {
			unfinished, err := taskHasUnfinishedOccurrence(ctx, tx, task)
			if err != nil {
				return err
			}
			if unfinished {
				deferred := task
				deferred.UpdatedAt = now
				next, nextErr := ComputeNextRunFrom(task.Schedule, task.NextRunAt, now)
				if nextErr != nil {
					deferred.Enabled = false
					deferred.NextRunAt = nil
				} else {
					deferred.NextRunAt = next
				}
				claimed, found, skipped = deferred, true, true
				return tx.ScheduledTasks().Upsert(ctx, deferred)
			}
		}
		started := startRun(task, now)
		claimed, found = started, true
		return tx.ScheduledTasks().Upsert(ctx, started)
	})
	if err != nil {
		return domain.ScheduledTask{}, false, err
	}
	if !found {
		return domain.ScheduledTask{}, false, fmt.Errorf("%w: %s", ErrTaskNotFound, id)
	}
	return claimed, skipped, nil
}

func taskHasUnfinishedOccurrence(ctx context.Context, tx *store.Tx, task domain.ScheduledTask) (bool, error) {
	if task.PendingCommandID != "" {
		accepted, _, _, unfinished, err := lookupPendingReceiptRun(ctx, tx.Receipts(), tx.Projections(), task)
		if err != nil {
			return false, err
		}
		if accepted && unfinished {
			return true, nil
		}
	}
	if task.ActiveThreadID == nil || task.ActiveRunID == nil {
		return false, nil
	}
	proj, found, err := tx.Projections().Get(ctx, *task.ActiveThreadID)
	if err != nil || !found || proj.Thread.DeletedAt != nil {
		return false, err
	}
	for _, run := range proj.Runs {
		if run.ID == *task.ActiveRunID {
			return !domain.IsRunTerminal(run.Status), nil
		}
	}
	return false, nil
}

func startRun(task domain.ScheduledTask, now time.Time) domain.ScheduledTask {
	started := task
	cmdID := domain.NewCommandID()
	msgID := domain.NewMessageID()
	started.LastRunAt = &now
	started.LastRunStatus = domain.ScheduledTaskStatusRunning
	started.LastRunError = ""
	started.PendingCommandID = cmdID
	started.PendingMessageID = msgID
	started.PendingThreadCleared = false
	started.ActiveCommandID = cmdID
	started.PriorNextRunAt = task.NextRunAt
	started.PriorEnabled = task.Enabled
	started.RunCount = task.RunCount + 1
	started.UpdatedAt = now
	started.Enabled = task.Enabled && task.Schedule.Type != domain.ScheduleTypeOnce
	started.NextRunAt = nil
	if !started.Enabled {
		return started
	}
	next, err := ComputeNextRunFrom(task.Schedule, task.NextRunAt, now)
	if err != nil {
		started.Enabled = false
		return finishRun(started, nil, nil, err, now)
	}
	started.NextRunAt = next
	return started
}

func dispatchTarget(task domain.ScheduledTask) *domain.ThreadID {
	if task.BoundThreadID == nil && task.FreshSession {
		return task.ThreadID
	}
	return task.BoundThreadID
}

func (s *Scheduler) dispatch(ctx context.Context, task domain.ScheduledTask) (*domain.ThreadID, *domain.RunID, error) {
	cmdID := cmp.Or(task.PendingCommandID, domain.NewCommandID())
	msgID := cmp.Or(task.PendingMessageID, domain.NewMessageID())
	target := dispatchTarget(task)
	useWorktree := task.UseWorktree
	baseBranch := task.BaseBranch
	startFromOrigin := task.StartFromOrigin
	if task.BoundThreadID == nil && !useWorktree && baseBranch == "" {
		project, found, err := s.store.Projects().Get(ctx, task.ProjectID, false)
		if err != nil {
			return nil, nil, err
		}
		if found {
			resolvedBase, hasRemote, isGit, err := checkpoint.ResolveScheduledBaseBranch(ctx, project.WorkspaceRoot)
			if err != nil {
				return nil, nil, err
			}
			useWorktree = isGit
			baseBranch = resolvedBase
			startFromOrigin = isGit && hasRemote
		}
	}
	if task.BoundThreadID == nil && useWorktree && target != nil {
		proj, found, err := s.store.Projections().Get(ctx, *target)
		if err != nil {
			return nil, nil, err
		}
		if !found || proj.Thread.DeletedAt != nil || !proj.Thread.IsIsolatedWorktree() {
			target = nil
		}
	}
	if target == nil {
		selection := task.ModelSelection
		var fallbackNotice string
		if s.modelResolver != nil {
			resolved, notice, err := s.modelResolver(ctx, task.ProjectID, selection)
			if err != nil {
				return nil, nil, err
			}
			selection = resolved
			fallbackNotice = notice
		}
		proj, err := s.threads.CreateThread(ctx, orchestrator.CreateThreadInput{
			CommandID:       cmdID,
			ProjectID:       task.ProjectID,
			Title:           cmp.Or(task.Title, "Scheduled task"),
			ModelSelection:  selection,
			RuntimeMode:     task.RuntimeMode,
			InteractionMode: task.InteractionMode,
			CreateWorktree:  useWorktree,
			BaseBranch:      baseBranch,
			StartFromOrigin: startFromOrigin,
			CreatedBy:       domain.ActorSystem,
			CreationSource:  domain.CreationSourceSystem,
			InitialMessage: &domain.InitialMessageInput{
				MessageID: msgID,
				Text:      task.Prompt,
			},
		})
		if err != nil {
			return nil, nil, err
		}
		if fallbackNotice != "" {
			s.recordSystemNotice(ctx, proj.Thread.ID, nil, "warning", fallbackNotice)
		}
		var runID *domain.RunID
		if len(proj.Runs) > 0 {
			id := proj.Runs[0].ID
			runID = &id
		}
		return &proj.Thread.ID, runID, nil
	}
	var overrideSelection *domain.ModelSelection
	var allowProviderOverride bool
	var fallbackNotice string
	if s.modelResolver != nil {
		requested := task.ModelSelection
		var threadProvider domain.ProviderInstanceID
		if proj, found, err := s.store.Projections().Get(ctx, *target); err == nil && found {
			threadProvider = proj.Thread.ProviderInstanceID
			if requested.InstanceID == "" {
				requested = proj.Thread.ModelSelection
			}
		}
		if resolved, notice, err := s.modelResolver(ctx, task.ProjectID, requested); err == nil {
			if resolved.InstanceID != requested.InstanceID || resolved.Model != requested.Model {
				sel := resolved
				overrideSelection = &sel
				allowProviderOverride = threadProvider != "" && sel.InstanceID != threadProvider
				fallbackNotice = notice
			}
		}
	}
	res, err := s.runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: cmdID,
			ThreadID:  *target,
			Type:      domain.CmdMessageDispatch,
		},
		MessageID:             msgID,
		Text:                  task.Prompt,
		ModelSelection:        overrideSelection,
		AllowProviderOverride: allowProviderOverride,
		DispatchMode:          domain.DispatchMode{Type: domain.DispatchQueueAfterActive},
		FreshContext:          task.FreshSession,
		ScheduledTaskID:       task.ID,
		CreatedBy:             domain.ActorSystem,
		CreationSource:        domain.CreationSourceSystem,
		PermissionCeiling: &domain.PermissionCeiling{
			RuntimeMode:     task.RuntimeMode,
			InteractionMode: task.InteractionMode,
		},
	})
	if err != nil {
		return nil, nil, err
	}
	if fallbackNotice != "" && !res.Duplicate {
		s.recordSystemNotice(ctx, *target, nil, "warning", fallbackNotice)
	}
	return target, res.RunID, nil
}

func canRunGateScript(task domain.ScheduledTask) bool {
	return task.RuntimeMode == domain.RuntimeModeFullAccess && task.InteractionMode != domain.InteractionModePlan
}

func (s *Scheduler) evaluateGate(ctx context.Context, task domain.ScheduledTask, script string) (string, bool) {
	if !canRunGateScript(task) {
		return "gate script requires a full-access scheduled task outside plan mode", false
	}
	dir, err := s.resolveGateDir(ctx, task)
	if err != nil {
		return fmt.Sprintf("gate script directory lookup failed: %v", err), false
	}
	timeout := s.gateTimeout
	if timeout <= 0 {
		timeout = defaultGateTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	shell, flag := "sh", "-c"
	if runtime.GOOS == "windows" {
		shell, flag = "cmd", "/C"
	}
	cmd := exec.CommandContext(runCtx, shell, flag, script)
	if dir != "" {
		cmd.Dir = dir
	}
	stdoutBuf := &proc.CappedBuffer{Limit: gateOutputLimit}
	stderrBuf := &proc.CappedBuffer{Limit: gateOutputLimit}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	runErr := proc.RunTiedToOwner(cmd)
	if runErr == nil {
		return "", true
	}
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return fmt.Sprintf("gate script timed out after %s", timeout), false
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return "gate script canceled", false
	}
	detail := gateFailureSnippet(stderrBuf.String(), stdoutBuf.String())
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		if detail != "" {
			return fmt.Sprintf("gate script exited with code %d: %s", exitErr.ExitCode(), detail), false
		}
		return fmt.Sprintf("gate script exited with code %d", exitErr.ExitCode()), false
	}
	if detail != "" {
		return fmt.Sprintf("gate script failed: %s", detail), false
	}
	return fmt.Sprintf("gate script failed: %v", runErr), false
}

func (s *Scheduler) resolveGateDir(ctx context.Context, task domain.ScheduledTask) (string, error) {
	if task.BoundThreadID != nil && *task.BoundThreadID != "" {
		proj, found, err := s.store.Projections().Get(ctx, *task.BoundThreadID)
		if err != nil {
			return "", err
		}
		if found && proj.Thread.DeletedAt == nil {
			if dir := strings.TrimSpace(proj.Thread.WorktreePath); dir != "" {
				return dir, nil
			}
		}
	}
	project, found, err := s.store.Projects().Get(ctx, task.ProjectID, false)
	if err != nil {
		return "", err
	}
	if found {
		return strings.TrimSpace(project.WorkspaceRoot), nil
	}
	return "", nil
}

func gateFailureSnippet(stderr, stdout string) string {
	raw := strings.TrimSpace(stderr)
	if raw == "" {
		raw = strings.TrimSpace(stdout)
	}
	if raw == "" {
		return ""
	}
	first, _, _ := strings.Cut(raw, "\n")
	line := strings.TrimSpace(strings.TrimSuffix(first, "\r"))
	if len(line) > gateReasonMaxLen {
		return line[:gateReasonMaxLen] + "..."
	}
	return line
}

func (s *Scheduler) settleSkipped(ctx context.Context, claimed domain.ScheduledTask, reason string) (domain.ScheduledTask, error) {
	finishedAt := s.clock()
	settled, found, err := s.update(ctx, claimed.ID, func(current domain.ScheduledTask) (domain.ScheduledTask, error) {
		return finishSkippedRun(current, reason, finishedAt), nil
	})
	if err != nil {
		return finishSkippedRun(claimed, reason, finishedAt), fmt.Errorf("save the skipped result of scheduled task %s: %w", claimed.ID, err)
	}
	if !found {
		return finishSkippedRun(claimed, reason, finishedAt), nil
	}
	return settled, nil
}

func finishSkippedRun(task domain.ScheduledTask, reason string, at time.Time) domain.ScheduledTask {
	finished := task
	finished.UpdatedAt = at
	finished.PendingCommandID = ""
	finished.PendingMessageID = ""
	finished.PendingThreadCleared = false
	finished.PriorNextRunAt = nil
	finished.PriorEnabled = false
	finished.ActiveCommandID = ""
	finished.LastRunStatus = domain.ScheduledTaskStatusSkipped
	finished.LastRunError = reason
	return finished
}

func (s *Scheduler) settle(ctx context.Context, claimed domain.ScheduledTask, threadID *domain.ThreadID, runID *domain.RunID, runErr error) (domain.ScheduledTask, error) {
	finishedAt := s.clock()
	settled, found, err := s.update(ctx, claimed.ID, func(current domain.ScheduledTask) (domain.ScheduledTask, error) {
		return finishRun(current, threadID, runID, runErr, finishedAt), nil
	})
	if err != nil {
		return finishRun(claimed, threadID, runID, runErr, finishedAt), fmt.Errorf("save the result of scheduled task %s: %w", claimed.ID, err)
	}
	if !found {
		return finishRun(claimed, threadID, runID, runErr, finishedAt), nil
	}
	return settled, nil
}

func finishRun(task domain.ScheduledTask, threadID *domain.ThreadID, runID *domain.RunID, runErr error, at time.Time) domain.ScheduledTask {
	finished := task
	finished.UpdatedAt = at
	finished.PendingCommandID = ""
	finished.PendingMessageID = ""
	finished.PriorNextRunAt = nil
	finished.PriorEnabled = false
	if threadID != nil && !task.PendingThreadCleared {
		finished.ThreadID = threadID
	}
	finished.PendingThreadCleared = false
	if runErr != nil {
		finished.LastRunStatus = domain.ScheduledTaskStatusFailed
		finished.LastRunError = runErr.Error()
		finished.ActiveCommandID = ""
		return finished
	}
	if threadID != nil {
		finished.ActiveThreadID = threadID
		finished.ActiveRunID = runID
	}
	finished.LastRunStatus = domain.ScheduledTaskStatusSucceeded
	finished.LastRunError = ""
	return finished
}

func (s *Scheduler) update(ctx context.Context, id domain.ScheduledTaskID, change func(domain.ScheduledTask) (domain.ScheduledTask, error)) (domain.ScheduledTask, bool, error) {
	var updated domain.ScheduledTask
	found := false
	err := s.store.WithTx(ctx, func(tx *store.Tx) error {
		current, ok, err := tx.ScheduledTasks().Get(ctx, id)
		if err != nil || !ok {
			return err
		}
		next, err := change(current)
		if err != nil {
			return err
		}
		updated, found = next, true
		return tx.ScheduledTasks().Upsert(ctx, next)
	})
	return updated, found, err
}

func ComputeNextRun(sched domain.ScheduledTaskSchedule, now time.Time) (*time.Time, error) {
	return ComputeNextRunFrom(sched, nil, now)
}

func ComputeNextRunFrom(sched domain.ScheduledTaskSchedule, prevDue *time.Time, now time.Time) (*time.Time, error) {
	switch sched.Type {
	case domain.ScheduleTypeInterval:
		if sched.EveryMs < 1000 {
			return nil, fmt.Errorf("interval everyMs must be at least 1000")
		}
		if sched.EveryMs > math.MaxInt64/int64(time.Millisecond) {
			return nil, fmt.Errorf("interval everyMs is too large")
		}
		interval := time.Duration(sched.EveryMs) * time.Millisecond
		if prevDue != nil && !prevDue.After(now) {
			elapsed := now.Sub(*prevDue)
			steps := elapsed/interval + 1
			if steps > 0 && int64(steps) <= math.MaxInt64/int64(interval) {
				next := prevDue.Add(steps * interval).UTC()
				return &next, nil
			}
		}
		next := now.Add(interval).UTC()
		return &next, nil
	case domain.ScheduleTypeOnce:
		if sched.RunAt == nil {
			return nil, fmt.Errorf("once schedule requires runAt")
		}
		t := sched.RunAt.UTC()
		return &t, nil
	case domain.ScheduleTypeFixedTime:
		at, err := time.Parse("15:04", strings.TrimSpace(sched.TimeOfDay))
		if err != nil {
			return nil, fmt.Errorf("fixed_time timeOfDay must be HH:MM: %w", err)
		}
		loc, err := time.LoadLocation(cmp.Or(sched.TimeZone, "Local"))
		if err != nil {
			return nil, fmt.Errorf("invalid fixed_time timeZone %q: %w", sched.TimeZone, err)
		}
		for _, day := range sched.Weekdays {
			if day < int(time.Sunday) || day > int(time.Saturday) {
				return nil, fmt.Errorf("invalid fixed_time weekday %d (expected 0 to 6)", day)
			}
		}
		localNow := now.In(loc)
		for dayOffset := range 8 {
			candidate := time.Date(localNow.Year(), localNow.Month(), localNow.Day()+dayOffset, at.Hour(), at.Minute(), 0, 0, loc)
			if !candidate.After(localNow) {
				continue
			}
			if len(sched.Weekdays) > 0 && !slices.Contains(sched.Weekdays, int(candidate.Weekday())) {
				continue
			}
			utc := candidate.UTC()
			return &utc, nil
		}
		return nil, fmt.Errorf("could not compute next fixed_time run")
	case domain.ScheduleTypeWebhook:
		if _, err := normalizeAndValidateWebhookConfig(sched.Webhook); err != nil {
			return nil, err
		}
		return nil, nil
	default:
		return nil, fmt.Errorf("unsupported schedule type %q", sched.Type)
	}
}

func latestFixedTimeOccurrence(sched domain.ScheduledTaskSchedule, notBefore, now time.Time) (*time.Time, error) {
	at, err := time.Parse("15:04", strings.TrimSpace(sched.TimeOfDay))
	if err != nil {
		return nil, err
	}
	loc, err := time.LoadLocation(cmp.Or(sched.TimeZone, "Local"))
	if err != nil {
		return nil, err
	}
	localNow := now.In(loc)
	localNotBefore := notBefore.In(loc)
	for dayOffset := range 8 {
		candidate := time.Date(localNow.Year(), localNow.Month(), localNow.Day()-dayOffset, at.Hour(), at.Minute(), 0, 0, loc)
		if candidate.After(localNow) {
			continue
		}
		if candidate.Before(localNotBefore) {
			break
		}
		if len(sched.Weekdays) > 0 && !slices.Contains(sched.Weekdays, int(candidate.Weekday())) {
			continue
		}
		utc := candidate.UTC()
		return &utc, nil
	}
	return nil, nil
}

func schedulesEqual(a, b domain.ScheduledTaskSchedule) bool {
	if a.Type != b.Type || a.EveryMs != b.EveryMs ||
		strings.TrimSpace(a.TimeOfDay) != strings.TrimSpace(b.TimeOfDay) ||
		strings.TrimSpace(a.TimeZone) != strings.TrimSpace(b.TimeZone) {
		return false
	}
	if !slices.Equal(a.Weekdays, b.Weekdays) {
		return false
	}
	if (a.RunAt == nil) != (b.RunAt == nil) {
		return false
	}
	if a.RunAt != nil && !a.RunAt.Equal(*b.RunAt) {
		return false
	}
	if (a.Webhook == nil) != (b.Webhook == nil) {
		return false
	}
	if a.Webhook != nil {
		aw, bw := a.Webhook, b.Webhook
		if aw.HookID != bw.HookID || aw.TokenHash != bw.TokenHash ||
			aw.DedupeWindowSec != bw.DedupeWindowSec || aw.DedupeKeyPath != bw.DedupeKeyPath ||
			aw.PromptTemplate != bw.PromptTemplate ||
			!slices.Equal(aw.AllowedMethods, bw.AllowedMethods) ||
			!slices.Equal(aw.Filters, bw.Filters) {
			return false
		}
		if (aw.RateLimit == nil) != (bw.RateLimit == nil) || (aw.RateLimit != nil && *aw.RateLimit != *bw.RateLimit) {
			return false
		}
		if (aw.HMAC == nil) != (bw.HMAC == nil) || (aw.HMAC != nil && *aw.HMAC != *bw.HMAC) {
			return false
		}
	}
	return true
}
