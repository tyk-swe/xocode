package scheduler

import (
	"cmp"
	"context"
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

type Scheduler struct {
	store  *store.Store
	engine *orchestrator.Engine
	clock  func() time.Time

	mu     sync.Mutex
	cancel context.CancelFunc
	wakeCh chan struct{}
	wg     sync.WaitGroup
}

func New(st *store.Store, engine *orchestrator.Engine) *Scheduler {
	return &Scheduler{
		store:  st,
		engine: engine,
		clock:  func() time.Time { return time.Now().UTC() },
		wakeCh: make(chan struct{}, 1),
	}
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
		_, _ = s.executeTask(ctx, task)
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

func (s *Scheduler) RunNow(ctx context.Context, id domain.ScheduledTaskID) (domain.ScheduledTask, error) {
	task, ok, err := s.store.ScheduledTasks().Get(ctx, id)
	if err != nil {
		return domain.ScheduledTask{}, err
	}
	if !ok {
		return domain.ScheduledTask{}, fmt.Errorf("scheduled task %s not found", id)
	}
	return s.executeTask(ctx, task)
}

func (s *Scheduler) executeTask(ctx context.Context, task domain.ScheduledTask) (domain.ScheduledTask, error) {
	now := s.clock()
	task.LastRunAt = &now
	task.LastRunStatus = domain.ScheduledTaskStatusRunning
	task.LastRunError = ""
	task.RunCount++
	if task.Schedule.Type == domain.ScheduleTypeOnce {
		task.Enabled = false
		task.NextRunAt = nil
	} else if task.Enabled {
		next, err := ComputeNextRun(task.Schedule, now)
		if err == nil {
			task.NextRunAt = next
		}
	}

	var runErr error
	targetThreadID := task.BoundThreadID
	if targetThreadID == nil && task.FreshSession && task.ThreadID != nil {
		targetThreadID = task.ThreadID
	}

	if targetThreadID != nil {
		_, runErr = s.engine.SendMessage(ctx, domain.MessageDispatchCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: domain.NewCommandID(),
				ThreadID:  *targetThreadID,
				Type:      domain.CmdMessageDispatch,
			},
			MessageID:      domain.NewMessageID(),
			Text:           task.Prompt,
			DispatchMode:   domain.DispatchMode{Type: domain.DispatchQueueAfterActive},
			FreshContext:   task.FreshSession,
			CreatedBy:      domain.ActorSystem,
			CreationSource: domain.CreationSourceSystem,
		})
		if runErr == nil {
			id := *targetThreadID
			task.ThreadID = &id
		}
	} else {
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
			runErr = err
		} else {
			id := proj.Thread.ID
			task.ThreadID = &id
		}
	}

	if runErr != nil {
		task.LastRunStatus = domain.ScheduledTaskStatusFailed
		task.LastRunError = runErr.Error()
	} else {
		task.LastRunStatus = domain.ScheduledTaskStatusSucceeded
	}
	task.UpdatedAt = s.clock()
	_ = s.store.ScheduledTasks().Upsert(ctx, task)
	return task, runErr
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
