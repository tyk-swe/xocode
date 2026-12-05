package scheduler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/store"
)

const tickInterval = 5 * time.Second

var (
	errTaskNotFound   = errors.New("scheduled task not found")
	errTaskRunning    = errors.New("scheduled task is already running")
	errTaskNotDue     = errors.New("scheduled task is not due")
	errRunInterrupted = errors.New("xocode stopped before it saved whether this run started")
)

type Engine interface {
	CreateThread(ctx context.Context, input orchestrator.CreateThreadInput) (domain.ThreadProjection, error)
	SendMessage(ctx context.Context, cmd domain.MessageDispatchCommand) (orchestrator.SendMessageResult, error)
	GetThreadProjection(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, bool, error)
}

type Scheduler struct {
	store  *store.Store
	engine Engine
	clock  func() time.Time

	mu      sync.Mutex
	cancel  context.CancelFunc
	running map[domain.ScheduledTaskID]bool
	wakeCh  chan struct{}
	wg      sync.WaitGroup
}

func New(st *store.Store, engine Engine) *Scheduler {
	return &Scheduler{
		store:   st,
		engine:  engine,
		clock:   func() time.Time { return time.Now().UTC() },
		running: map[domain.ScheduledTaskID]bool{},
		wakeCh:  make(chan struct{}, 1),
	}
}

func SettleInterruptedRuns(ctx context.Context, tasks *store.ScheduledTaskStore, now time.Time) error {
	all, err := tasks.List(ctx, "")
	if err != nil {
		return err
	}
	for _, task := range all {
		if task.LastRunStatus != domain.ScheduledTaskStatusRunning {
			continue
		}
		if err := tasks.Upsert(ctx, finishRun(task, nil, errRunInterrupted, now)); err != nil {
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
	s.cancel = cancel
	s.wg.Add(1)
	go s.loop(runCtx)
}

func (s *Scheduler) Close() {
	s.mu.Lock()
	cancel := s.cancel
	s.cancel = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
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
		s.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.wakeCh:
		}
	}
}

func (s *Scheduler) tick(ctx context.Context) {
	due, err := s.store.ScheduledTasks().ListDue(ctx, s.clock())
	if err != nil {
		return
	}
	for _, task := range due {
		if ctx.Err() != nil {
			return
		}
		_, _ = s.execute(ctx, task.ID, isDue)
	}
}

func (s *Scheduler) SaveTask(ctx context.Context, task domain.ScheduledTask) (domain.ScheduledTask, error) {
	if task.Schedule.Type == domain.ScheduleTypeWebhook {
		return domain.ScheduledTask{}, fmt.Errorf("webhook schedules require an external relay and are not supported in local xocode")
	}
	now := s.clock()
	if task.ID == "" {
		task.ID = domain.NewScheduledTaskID()
		task.CreatedAt = now
		task.LastRunStatus = domain.ScheduledTaskStatusIdle
	}
	task.UpdatedAt = now
	if task.Enabled {
		next, err := ComputeNextRun(task.Schedule, now)
		if err != nil {
			return domain.ScheduledTask{}, err
		}
		task.NextRunAt = next
	} else {
		task.NextRunAt = nil
	}
	if err := s.store.ScheduledTasks().Upsert(ctx, task); err != nil {
		return domain.ScheduledTask{}, err
	}
	s.Wake()
	return task, nil
}

func (s *Scheduler) ListTasks(ctx context.Context, projectID domain.ProjectID, taskID domain.ScheduledTaskID) ([]domain.ScheduledTask, error) {
	if taskID != "" {
		task, ok, err := s.store.ScheduledTasks().Get(ctx, taskID)
		if err != nil {
			return nil, err
		}
		if !ok {
			return []domain.ScheduledTask{}, nil
		}
		return []domain.ScheduledTask{task}, nil
	}
	return s.store.ScheduledTasks().List(ctx, projectID)
}

func (s *Scheduler) DeleteTask(ctx context.Context, id domain.ScheduledTaskID) (bool, error) {
	deleted, err := s.store.ScheduledTasks().Delete(ctx, id)
	if err == nil && deleted {
		s.Wake()
	}
	return deleted, err
}

func (s *Scheduler) RunNow(ctx context.Context, id domain.ScheduledTaskID, authorize func(domain.ScheduledTask) error) (domain.ScheduledTask, error) {
	return s.execute(ctx, id, func(task domain.ScheduledTask, _ time.Time) error { return authorize(task) })
}

func isDue(task domain.ScheduledTask, now time.Time) error {
	if !task.Enabled || task.NextRunAt == nil || task.NextRunAt.After(now) {
		return errTaskNotDue
	}
	return nil
}

func (s *Scheduler) execute(ctx context.Context, id domain.ScheduledTaskID, admit func(domain.ScheduledTask, time.Time) error) (domain.ScheduledTask, error) {
	if !s.markRunning(id) {
		return domain.ScheduledTask{}, fmt.Errorf("%w: %s", errTaskRunning, id)
	}
	defer s.clearRunning(id)
	claimed, err := s.claim(ctx, id, admit)
	if err != nil {
		return domain.ScheduledTask{}, err
	}
	threadID, runErr := s.dispatch(ctx, claimed)
	settled, err := s.settle(ctx, claimed, threadID, runErr)
	return settled, errors.Join(runErr, err)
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

func (s *Scheduler) claim(ctx context.Context, id domain.ScheduledTaskID, admit func(domain.ScheduledTask, time.Time) error) (domain.ScheduledTask, error) {
	now := s.clock()
	claimed, found, err := s.update(ctx, id, func(task domain.ScheduledTask) (domain.ScheduledTask, error) {
		if err := admit(task, now); err != nil {
			return domain.ScheduledTask{}, err
		}
		return startRun(task, now), nil
	})
	if err != nil {
		return domain.ScheduledTask{}, err
	}
	if !found {
		return domain.ScheduledTask{}, fmt.Errorf("%w: %s", errTaskNotFound, id)
	}
	return claimed, nil
}

func startRun(task domain.ScheduledTask, now time.Time) domain.ScheduledTask {
	started := task
	started.LastRunAt = &now
	started.LastRunStatus = domain.ScheduledTaskStatusRunning
	started.LastRunError = ""
	started.RunCount = task.RunCount + 1
	started.UpdatedAt = now
	switch {
	case task.Schedule.Type == domain.ScheduleTypeOnce:
		started.Enabled = false
		started.NextRunAt = nil
	case task.Enabled:
		if next, err := ComputeNextRun(task.Schedule, now); err == nil {
			started.NextRunAt = next
		}
	}
	return started
}

func dispatchTarget(task domain.ScheduledTask) *domain.ThreadID {
	if task.BoundThreadID == nil && task.FreshSession {
		return task.ThreadID
	}
	return task.BoundThreadID
}

func (s *Scheduler) dispatch(ctx context.Context, task domain.ScheduledTask) (*domain.ThreadID, error) {
	target := dispatchTarget(task)
	if target == nil {
		proj, err := s.engine.CreateThread(ctx, orchestrator.CreateThreadInput{
			CommandID:       domain.NewCommandID(),
			ProjectID:       task.ProjectID,
			Title:           cmp.Or(task.Title, "Scheduled task"),
			ModelSelection:  task.ModelSelection,
			RuntimeMode:     task.RuntimeMode,
			InteractionMode: task.InteractionMode,
			CreatedBy:       domain.ActorSystem,
			CreationSource:  domain.CreationSourceSystem,
			InitialMessage: &domain.InitialMessageInput{
				MessageID: domain.NewMessageID(),
				Text:      task.Prompt,
			},
		})
		if err != nil {
			return nil, err
		}
		return &proj.Thread.ID, nil
	}
	if err := s.assertWithinTaskModes(ctx, task, *target); err != nil {
		return nil, err
	}
	if _, err := s.engine.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.NewCommandID(),
			ThreadID:  *target,
			Type:      domain.CmdMessageDispatch,
		},
		MessageID:      domain.NewMessageID(),
		Text:           task.Prompt,
		DispatchMode:   domain.DispatchMode{Type: domain.DispatchQueueAfterActive},
		FreshContext:   task.FreshSession,
		CreatedBy:      domain.ActorSystem,
		CreationSource: domain.CreationSourceSystem,
	}); err != nil {
		return nil, err
	}
	return target, nil
}

func (s *Scheduler) assertWithinTaskModes(ctx context.Context, task domain.ScheduledTask, threadID domain.ThreadID) error {
	proj, found, err := s.engine.GetThreadProjection(ctx, threadID)
	if err != nil || !found {
		return err
	}
	thread := proj.Thread
	if domain.TightensPermissions(thread.RuntimeMode, task.RuntimeMode, thread.InteractionMode, task.InteractionMode) {
		return fmt.Errorf("thread %s now runs as %s in %s mode, above the %s in %s mode this task was scheduled with",
			threadID, thread.RuntimeMode, thread.InteractionMode, task.RuntimeMode, task.InteractionMode)
	}
	return nil
}

func (s *Scheduler) settle(ctx context.Context, claimed domain.ScheduledTask, threadID *domain.ThreadID, runErr error) (domain.ScheduledTask, error) {
	finishedAt := s.clock()
	settled, found, err := s.update(ctx, claimed.ID, func(current domain.ScheduledTask) (domain.ScheduledTask, error) {
		return finishRun(current, threadID, runErr, finishedAt), nil
	})
	if err != nil {
		return finishRun(claimed, threadID, runErr, finishedAt), fmt.Errorf("save the result of scheduled task %s: %w", claimed.ID, err)
	}
	if !found {
		return finishRun(claimed, threadID, runErr, finishedAt), nil
	}
	return settled, nil
}

func finishRun(task domain.ScheduledTask, threadID *domain.ThreadID, runErr error, at time.Time) domain.ScheduledTask {
	finished := task
	finished.UpdatedAt = at
	if threadID != nil {
		finished.ThreadID = threadID
	}
	if runErr != nil {
		finished.LastRunStatus = domain.ScheduledTaskStatusFailed
		finished.LastRunError = runErr.Error()
		return finished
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
	switch sched.Type {
	case domain.ScheduleTypeInterval:
		if sched.EveryMs < 1000 {
			return nil, fmt.Errorf("interval everyMs must be at least 1000")
		}
		next := now.Add(time.Duration(sched.EveryMs) * time.Millisecond).UTC()
		return &next, nil
	case domain.ScheduleTypeOnce:
		if sched.RunAt == nil {
			return nil, fmt.Errorf("once schedule requires runAt")
		}
		t := sched.RunAt.UTC()
		return &t, nil
	case domain.ScheduleTypeFixedTime:
		parts := strings.Split(strings.TrimSpace(sched.TimeOfDay), ":")
		if len(parts) != 2 {
			return nil, fmt.Errorf("fixed_time timeOfDay must be HH:MM")
		}
		hour, err1 := strconv.Atoi(parts[0])
		minute, err2 := strconv.Atoi(parts[1])
		if err1 != nil || err2 != nil || hour < 0 || hour > 23 || minute < 0 || minute > 59 {
			return nil, fmt.Errorf("invalid fixed_time timeOfDay %q", sched.TimeOfDay)
		}
		loc := time.Local
		if sched.TimeZone != "" {
			if loaded, err := time.LoadLocation(sched.TimeZone); err == nil {
				loc = loaded
			}
		}
		localNow := now.In(loc)
		for dayOffset := range 8 {
			candidate := time.Date(localNow.Year(), localNow.Month(), localNow.Day()+dayOffset, hour, minute, 0, 0, loc)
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
	default:
		return nil, fmt.Errorf("unsupported schedule type %q", sched.Type)
	}
}
