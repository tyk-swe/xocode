package scheduler

import (
	"context"
	"errors"
	"math"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/testkit"
)

func TestComputeNextRun(t *testing.T) {
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	next, err := ComputeNextRun(domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeInterval, EveryMs: 60000}, now)
	if err != nil || !next.Equal(now.Add(time.Minute)) {
		t.Fatalf("interval next=%v err=%v", next, err)
	}

	onceAt := now.Add(2 * time.Hour)
	next, err = ComputeNextRun(domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeOnce, RunAt: &onceAt}, now)
	if err != nil || !next.Equal(onceAt) {
		t.Fatalf("once next=%v err=%v", next, err)
	}

	next, err = ComputeNextRun(domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeFixedTime, TimeOfDay: "11:30", TimeZone: "UTC"}, now)
	if err != nil || next.Hour() != 11 || next.Minute() != 30 {
		t.Fatalf("fixed_time next=%v err=%v", next, err)
	}
}

func TestInvalidSchedulesCannotSilentlyChangeWhenATaskRuns(t *testing.T) {
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	for _, sched := range []domain.ScheduledTaskSchedule{
		{Type: domain.ScheduleTypeInterval, EveryMs: math.MaxInt64},
		{Type: domain.ScheduleTypeFixedTime, TimeOfDay: "11:30", TimeZone: "Invalid/Zone"},
		{Type: domain.ScheduleTypeFixedTime, TimeOfDay: "11:30", Weekdays: []int{1, 7}},
	} {
		if next, err := ComputeNextRun(sched, now); err == nil {
			t.Errorf("invalid schedule %+v would run at %v", sched, next)
		}
	}
}

func TestSaveAndDeleteScheduledTask(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	sched := New(st, nil, nil)
	if _, err := sched.SaveTask(ctx, domain.ScheduledTask{
		ProjectID: "prj_1",
		Prompt:    "check",
		Enabled:   true,
		Schedule:  domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeWebhook},
	}); err == nil {
		t.Fatalf("expected webhook schedule to be rejected")
	}

	saved, err := sched.SaveTask(ctx, domain.ScheduledTask{
		ProjectID: "prj_1",
		Title:     "hourly",
		Prompt:    "run checks",
		Enabled:   true,
		Schedule:  domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeInterval, EveryMs: 3600000},
	})
	if err != nil || saved.ID == "" || saved.NextRunAt == nil {
		t.Fatalf("SaveTask: saved=%+v err=%v", saved, err)
	}
	listed, err := sched.ListTasks(ctx, "prj_1", "")
	if err != nil || len(listed) != 1 {
		t.Fatalf("ListTasks: len=%d err=%v", len(listed), err)
	}
	if tasks, err := sched.ListTasks(ctx, "prj_2", saved.ID); err != nil || len(tasks) != 0 {
		t.Fatalf("task from another project matched the filter: tasks=%v err=%v", tasks, err)
	}
	deleted, err := sched.DeleteTask(ctx, saved.ID)
	if err != nil || !deleted {
		t.Fatalf("DeleteTask: deleted=%v err=%v", deleted, err)
	}
}

func dueTaskHarness(t *testing.T, task domain.ScheduledTask) (*testkit.ScenarioHarness, *Scheduler, domain.ScheduledTask, time.Time) {
	t.Helper()
	h := testkit.NewScenarioHarness(t, testkit.WithDisableCheckpoints(true))
	sched := New(h.Store, &h.Engine.Threads, &h.Engine.Runs)
	savedAt := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	sched.clock = func() time.Time { return savedAt }
	task.ProjectID = h.Project.ID
	task.Enabled = true
	saved, err := sched.SaveTask(t.Context(), task)
	if err != nil {
		t.Fatalf("SaveTask: %v", err)
	}
	due := savedAt.Add(time.Hour)
	sched.clock = func() time.Time { return due }
	return h, sched, saved, due
}

func allowAny(domain.ScheduledTask) error { return nil }

func TestInvalidStoredScheduleDoesNotKeepDispatching(t *testing.T) {
	t.Parallel()
	h, sched, task, _ := dueTaskHarness(t, domain.ScheduledTask{
		Prompt:   "Check the build",
		Schedule: domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeInterval, EveryMs: 60_000},
	})
	task.Schedule.EveryMs = math.MaxInt64
	ctx := t.Context()
	if err := h.Store.ScheduledTasks().Upsert(ctx, task); err != nil {
		t.Fatal(err)
	}
	sched.tick(ctx)
	sched.tick(ctx)
	if threads := liveThreads(t, h); len(threads) != 0 {
		t.Fatalf("invalid schedule launched %d threads", len(threads))
	}
	stored, ok, err := h.Store.ScheduledTasks().Get(ctx, task.ID)
	if err != nil || !ok || stored.Enabled || stored.NextRunAt != nil || stored.LastRunStatus != domain.ScheduledTaskStatusFailed || stored.LastRunError == "" {
		t.Fatalf("expected a disabled task with an error, got %+v err=%v", stored, err)
	}
}

func liveThreads(t *testing.T, h *testkit.ScenarioHarness) []domain.ThreadID {
	t.Helper()
	ids, err := h.Store.Projections().ListLiveThreadIDs(t.Context())
	if err != nil {
		t.Fatalf("ListLiveThreadIDs: %v", err)
	}
	return ids
}

func TestAScheduledRunIsNotRepeatedWhenItsResultCannotBeSaved(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	runAt := time.Date(2026, 12, 1, 12, 30, 0, 0, time.UTC)
	h, sched, task, _ := dueTaskHarness(t, domain.ScheduledTask{
		Prompt:   "Say hello once",
		Schedule: domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeOnce, RunAt: &runAt},
	})
	if _, err := h.Store.DB().ExecContext(ctx, `CREATE TRIGGER reject_run_results BEFORE UPDATE ON scheduled_tasks
		WHEN json_extract(NEW.payload_json, '$.lastRunStatus') <> 'running'
		BEGIN SELECT RAISE(ABORT, 'disk is full'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := sched.RunNow(ctx, task.ID, allowAny); err == nil {
		t.Error("RunNow reported success although the run result was never saved")
	}
	if _, err := h.Store.DB().ExecContext(ctx, `DROP TRIGGER reject_run_results`); err != nil {
		t.Fatal(err)
	}
	sched.tick(ctx)
	if threads := liveThreads(t, h); len(threads) != 1 {
		t.Fatalf("a one-time task started %d threads, want 1", len(threads))
	}
}

type afterThreadCreated struct {
	ThreadCreator
	hook func()
}

func (e afterThreadCreated) CreateThread(ctx context.Context, input orchestrator.CreateThreadInput) (domain.ThreadProjection, error) {
	proj, err := e.ThreadCreator.CreateThread(ctx, input)
	e.hook()
	return proj, err
}

func TestChangesMadeWhileAScheduledTaskDispatchesAreKept(t *testing.T) {
	t.Parallel()
	whileDispatching := func(t *testing.T, act func(*Scheduler, domain.ScheduledTask)) (*testkit.ScenarioHarness, domain.ScheduledTask) {
		t.Helper()
		h, sched, task, _ := dueTaskHarness(t, domain.ScheduledTask{
			Prompt:   "Check the build",
			Schedule: domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeInterval, EveryMs: 60_000},
		})
		var acted atomic.Bool
		sched.threads = afterThreadCreated{ThreadCreator: sched.threads, hook: func() {
			if acted.CompareAndSwap(false, true) {
				act(sched, task)
			}
		}}
		sched.tick(t.Context())
		if !acted.Load() {
			t.Fatal("the scheduler never dispatched the due task")
		}
		return h, task
	}

	t.Run("deleted", func(t *testing.T) {
		t.Parallel()
		h, task := whileDispatching(t, func(sched *Scheduler, task domain.ScheduledTask) {
			if deleted, err := sched.DeleteTask(t.Context(), task.ID); err != nil || !deleted {
				t.Fatalf("DeleteTask: deleted=%v err=%v", deleted, err)
			}
		})
		if stored, found, err := h.Store.ScheduledTasks().Get(t.Context(), task.ID); err != nil || found {
			t.Fatalf("a task deleted during its run came back: %+v err=%v", stored, err)
		}
	})

	t.Run("disabled", func(t *testing.T) {
		t.Parallel()
		h, task := whileDispatching(t, func(sched *Scheduler, task domain.ScheduledTask) {
			current, _, err := sched.store.ScheduledTasks().Get(t.Context(), task.ID)
			if err != nil {
				t.Fatal(err)
			}
			current.Enabled = false
			if _, err := sched.SaveTask(t.Context(), current); err != nil {
				t.Fatalf("SaveTask: %v", err)
			}
		})
		stored, _, err := h.Store.ScheduledTasks().Get(t.Context(), task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.Enabled || stored.NextRunAt != nil || stored.LastRunStatus != domain.ScheduledTaskStatusSucceeded {
			t.Fatalf("after disabling a running task: enabled=%v nextRunAt=%v lastRunStatus=%s", stored.Enabled, stored.NextRunAt, stored.LastRunStatus)
		}
	})

	t.Run("run again", func(t *testing.T) {
		t.Parallel()
		var runNowErr error
		h, _ := whileDispatching(t, func(sched *Scheduler, task domain.ScheduledTask) {
			_, runNowErr = sched.RunNow(t.Context(), task.ID, allowAny)
		})
		if threads := liveThreads(t, h); len(threads) != 1 || !errors.Is(runNowErr, errTaskRunning) {
			t.Fatalf("RunNow during a dispatch of the same task: threads=%d err=%v", len(threads), runNowErr)
		}
	})
}

func TestARunThatStartedIsSavedAfterTheCallerStopsWaiting(t *testing.T) {
	t.Parallel()
	runAt := time.Date(2026, 12, 1, 12, 30, 0, 0, time.UTC)
	h, sched, task, _ := dueTaskHarness(t, domain.ScheduledTask{
		Prompt:   "Say hello once",
		Schedule: domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeOnce, RunAt: &runAt},
	})
	ctx, stopWaiting := context.WithCancel(t.Context())
	sched.threads = afterThreadCreated{ThreadCreator: sched.threads, hook: stopWaiting}
	_, _ = sched.RunNow(ctx, task.ID, allowAny)

	stored, _, err := h.Store.ScheduledTasks().Get(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	threads := liveThreads(t, h)
	if stored.LastRunStatus != domain.ScheduledTaskStatusSucceeded || stored.ThreadID == nil || len(threads) != 1 || *stored.ThreadID != threads[0] {
		t.Fatalf("a run that started its thread was saved as %s in thread %v, with %d live threads", stored.LastRunStatus, stored.ThreadID, len(threads))
	}
}

func dueBoundTask(t *testing.T, h *testkit.ScenarioHarness, sched *Scheduler, thread domain.AppThread) domain.ScheduledTask {
	t.Helper()
	task, err := sched.SaveTask(t.Context(), domain.ScheduledTask{
		ProjectID:       h.Project.ID,
		BoundThreadID:   &thread.ID,
		Prompt:          "Run the nightly checks",
		Enabled:         true,
		Schedule:        domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeInterval, EveryMs: 60_000},
		ModelSelection:  thread.ModelSelection,
		RuntimeMode:     thread.RuntimeMode,
		InteractionMode: thread.InteractionMode,
	})
	if err != nil {
		t.Fatalf("SaveTask: %v", err)
	}
	sched.clock = func() time.Time { return task.NextRunAt.Add(time.Second) }
	return task
}

func grantFullAccess(t *testing.T, h *testkit.ScenarioHarness, threadID domain.ThreadID) {
	t.Helper()
	if _, err := h.Engine.Dispatch(t.Context(), domain.ThreadRuntimeModeSetCommand{
		BaseCommand: domain.NewBaseCommand(threadID, domain.CmdThreadRuntimeModeSet),
		RuntimeMode: domain.RuntimeModeFullAccess,
	}); err != nil {
		t.Fatalf("Dispatch(RuntimeMode): %v", err)
	}
}

func TestABoundTaskDoesNotRunWithPermissionsGrantedAfterItWasScheduled(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	h := testkit.NewScenarioHarness(t, testkit.WithDisableCheckpoints(true))
	thread := h.CreateThread("Nightly checks").Thread
	sched := New(h.Store, &h.Engine.Threads, &h.Engine.Runs)
	task := dueBoundTask(t, h, sched, thread)
	grantFullAccess(t, h, thread.ID)
	sched.tick(ctx)

	proj, _, err := h.Engine.Threads.GetThreadProjection(ctx, thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	stored, _, err := h.Store.ScheduledTasks().Get(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(proj.Runs) != 0 || stored.LastRunStatus != domain.ScheduledTaskStatusFailed || stored.LastRunError == "" {
		t.Fatalf("a task scheduled as %s ran in a thread now at full access: runs=%d lastRunStatus=%s lastRunError=%q",
			task.RuntimeMode, len(proj.Runs), stored.LastRunStatus, stored.LastRunError)
	}
}

func TestABoundTaskWaitingBehindATurnDoesNotStartWithPermissionsGrantedMeanwhile(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	h := testkit.NewScenarioHarness(t, testkit.WithDisableCheckpoints(true))
	thread := h.CreateThread("Nightly checks").Thread
	h.Mock.EnqueueScript(mock.TurnScript{Approval: &mock.ApprovalScript{Prompt: "Allow command?"}})
	busy := *h.Send(thread.ID, "Fix the build").RunID
	asking := h.WaitFor(thread.ID, "an approval prompt", func(p domain.ThreadProjection) bool { return len(p.RuntimeRequests) == 1 })

	sched := New(h.Store, &h.Engine.Threads, &h.Engine.Runs)
	task := dueBoundTask(t, h, sched, thread)
	sched.tick(ctx)
	waiting := h.WaitFor(thread.ID, "the scheduled prompt waits in the queue", func(p domain.ThreadProjection) bool {
		return slices.ContainsFunc(p.Runs, func(r domain.Run) bool { return r.Status == domain.RunStatusQueued })
	})
	grantFullAccess(t, h, thread.ID)
	queued := waiting.Runs[slices.IndexFunc(waiting.Runs, func(r domain.Run) bool { return r.Status == domain.RunStatusQueued })]
	if _, err := h.Engine.Dispatch(ctx, domain.QueuedRunPromoteToSteerCommand{
		BaseCommand: domain.BaseCommand{ThreadID: thread.ID, Type: domain.CmdQueuedRunPromoteToSteer},
		QueuedRunID: queued.ID,
		TargetRunID: busy,
	}); err == nil {
		t.Fatalf("a prompt scheduled as %s was moved into a turn running with full access", task.RuntimeMode)
	}
	accept := domain.ApprovalAccept
	if _, err := h.Engine.Dispatch(ctx, domain.RuntimeRequestRespondCommand{
		BaseCommand: domain.BaseCommand{ThreadID: thread.ID, Type: domain.CmdRuntimeRequestRespond},
		RequestID:   asking.RuntimeRequests[0].ID,
		Decision:    &accept,
	}); err != nil {
		t.Fatalf("RespondRuntimeRequest: %v", err)
	}
	h.WaitForRun(thread.ID, busy)
	h.WaitFor(thread.ID, "the scheduled prompt settles", func(p domain.ThreadProjection) bool {
		return len(p.Runs) == 2 && !slices.ContainsFunc(p.Runs, func(r domain.Run) bool { return !domain.IsRunTerminal(r.Status) })
	})

	for _, start := range h.Mock.StartCalls() {
		if start.Message.Text == task.Prompt && domain.IsRuntimeModeAbove(start.RuntimePolicy.RuntimeMode, task.RuntimeMode) {
			t.Fatalf("a prompt scheduled as %s started as %s", task.RuntimeMode, start.RuntimePolicy.RuntimeMode)
		}
	}
}

func TestAUserCanSteerAScheduledRunAfterGivingTheThreadMorePermissions(t *testing.T) {
	t.Parallel()
	caps := mock.DefaultCapabilities()
	caps.Turns.SupportsActiveSteering = false
	caps.Turns.SupportsSteeringByInterruptRestart = true
	adapter := mock.New(mock.WithInstanceID("restarting"), mock.WithCapabilities(caps), mock.WithScripts(
		mock.TurnScript{Approval: &mock.ApprovalScript{Prompt: "Run the checks?"}, WaitForInterrupt: true},
		mock.TurnScript{TextDeltas: []string{"Updated the changelog too"}},
	))
	h := testkit.NewScenarioHarness(t, testkit.WithAdapters(adapter), testkit.WithDisableCheckpoints(true))
	thread := h.CreateThread("Nightly checks", func(in *orchestrator.CreateThreadInput) {
		in.ModelSelection = domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "mock-model-1"}
	}).Thread
	sched := New(h.Store, &h.Engine.Threads, &h.Engine.Runs)
	dueBoundTask(t, h, sched, thread)
	sched.tick(t.Context())
	h.WaitFor(thread.ID, "the scheduled run asks for approval", func(p domain.ThreadProjection) bool { return len(p.RuntimeRequests) == 1 })
	grantFullAccess(t, h, thread.ID)

	const steer = "also update the changelog"
	run := *h.Send(thread.ID, steer, func(c *domain.MessageDispatchCommand) {
		c.DispatchMode = domain.DispatchMode{Type: domain.DispatchSteerActive}
	}).RunID
	if finished := h.WaitForRun(thread.ID, run); finished.Status != domain.RunStatusCompleted {
		t.Fatalf("the scheduled run the user steered ended %s", finished.Status)
	}
	if !slices.ContainsFunc(adapter.StartCalls(), func(start provider.StartTurnInput) bool { return start.Message.Text == steer }) {
		t.Fatalf("the user's message never reached the provider: %+v", adapter.StartCalls())
	}
}

func usageLimitedThread(t *testing.T, scripts ...mock.TurnScript) (*testkit.ScenarioHarness, domain.ThreadID) {
	t.Helper()
	h := testkit.NewScenarioHarness(t, testkit.WithDisableCheckpoints(true))
	threadID := h.CreateThread("Usage limited").Thread.ID
	h.Mock.EnqueueScript(scripts...)
	sent := h.Send(threadID, "work through the limit", func(cmd *domain.MessageDispatchCommand) {
		cmd.PermissionCeiling = &usageLimitedCeiling
		cmd.OutputSchema = usageLimitedSchema
	})
	if run := h.WaitForRun(threadID, *sent.RunID); run.Status != domain.RunStatusFailed {
		t.Fatalf("initial run status = %s, want failed", run.Status)
	}
	return h, threadID
}

var usageLimitedSchema = map[string]any{"type": "object", "required": []any{"summary"}}

var usageLimitedCeiling = domain.PermissionCeiling{RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: domain.InteractionModeDefault}

func usageLimitFailure(resetAt time.Time) *domain.ProviderFailure {
	return &domain.ProviderFailure{Class: domain.FailureClassUsageLimit, Message: "usage limit reached", ResetAt: &resetAt}
}

func runCount(t *testing.T, h *testkit.ScenarioHarness, threadID domain.ThreadID) int {
	t.Helper()
	proj, _, err := h.Store.Projections().Get(t.Context(), threadID)
	if err != nil {
		t.Fatalf("read projection: %v", err)
	}
	return len(proj.Runs)
}

func schedulerAt(h *testkit.ScenarioHarness, at time.Time, opts ...Option) *Scheduler {
	s := New(h.Store, &h.Engine.Threads, &h.Engine.Runs, opts...)
	s.clock = func() time.Time { return at }
	return s
}

func TestAUsageLimitedRunResumesAfterTheResetEvenAcrossARestart(t *testing.T) {
	t.Parallel()
	resetAt := time.Now().UTC().Add(time.Hour)
	h, threadID := usageLimitedThread(t, mock.TurnScript{FailWith: usageLimitFailure(resetAt)})

	schedulerAt(h, resetAt.Add(-time.Minute), WithUsageLimitRetry(true)).tick(t.Context())
	if runs := runCount(t, h, threadID); runs != 1 {
		t.Fatalf("retried before the reset: %d runs", runs)
	}

	h.Restart()
	after := schedulerAt(h, resetAt.Add(time.Second), WithUsageLimitRetry(true))
	after.tick(t.Context())
	proj := h.WaitFor(threadID, "usage-limit continuation completed", func(p domain.ThreadProjection) bool {
		return len(p.Runs) == 2 && p.Runs[1].Status == domain.RunStatusCompleted
	})
	if ceiling := proj.Runs[1].PermissionCeiling; ceiling == nil || *ceiling != usageLimitedCeiling {
		t.Fatalf("continuation permission ceiling = %+v, want the failed run's %+v", ceiling, usageLimitedCeiling)
	}
	if !reflect.DeepEqual(proj.Runs[1].OutputSchema, usageLimitedSchema) {
		t.Fatalf("continuation output schema = %v, want the failed run's %v", proj.Runs[1].OutputSchema, usageLimitedSchema)
	}
	after.tick(t.Context())

	starts := h.Mock.StartCalls()
	if len(starts) != 1 || starts[0].Message.Text != usageLimitContinuationPrompt {
		t.Fatalf("provider starts after restart = %+v", starts)
	}
	if runs := runCount(t, h, threadID); runs != 2 {
		t.Fatalf("a second tick dispatched again: %d runs", runs)
	}
}

func TestAUsageLimitRetryDoesNotLoopWhenTheResetHasAlreadyPassed(t *testing.T) {
	t.Parallel()
	resetAt := time.Now().UTC().Add(time.Hour)
	h, threadID := usageLimitedThread(t,
		mock.TurnScript{FailWith: usageLimitFailure(resetAt)},
		mock.TurnScript{FailWith: usageLimitFailure(time.Now().UTC().Add(-time.Minute))},
	)
	s := schedulerAt(h, resetAt.Add(time.Second), WithUsageLimitRetry(true))
	s.tick(t.Context())
	h.WaitFor(threadID, "second usage-limit failure", func(p domain.ThreadProjection) bool {
		return len(p.Runs) == 2 && p.Runs[1].Status == domain.RunStatusFailed
	})
	for range 3 {
		s.tick(t.Context())
	}
	if runs := runCount(t, h, threadID); runs != 2 {
		t.Fatalf("a reset time that already passed looped: %d runs", runs)
	}
}

func TestUsageLimitRetryCanBeTurnedOff(t *testing.T) {
	t.Parallel()
	resetAt := time.Now().UTC().Add(time.Hour)
	h, threadID := usageLimitedThread(t, mock.TurnScript{FailWith: usageLimitFailure(resetAt)})
	schedulerAt(h, resetAt.Add(time.Second), WithUsageLimitRetry(false)).tick(t.Context())
	if runs := runCount(t, h, threadID); runs != 1 {
		t.Fatalf("retried with usage-limit retry off: %d runs", runs)
	}
}

func TestAUsageLimitFailureMoreThanADayOverdueIsNotRevived(t *testing.T) {
	t.Parallel()
	resetAt := time.Now().UTC().Add(time.Hour)
	h, threadID := usageLimitedThread(t, mock.TurnScript{FailWith: usageLimitFailure(resetAt)})
	schedulerAt(h, resetAt.Add(25*time.Hour), WithUsageLimitRetry(true)).tick(t.Context())
	if runs := runCount(t, h, threadID); runs != 1 {
		t.Fatalf("revived a failure more than a day overdue: %d runs", runs)
	}
}

func compactable(domain.ProviderInstanceID) (domain.ProviderCapabilities, error) {
	return domain.ProviderCapabilities{Context: domain.ContextCapabilities{CanCompactContext: true}}, nil
}

func idleThread(t *testing.T, usage domain.TokenUsage) (*testkit.ScenarioHarness, domain.ThreadID) {
	t.Helper()
	h := testkit.NewScenarioHarness(t, testkit.WithDisableCheckpoints(true))
	threadID := h.CreateThread("Idle").Thread.ID
	h.Mock.EnqueueScript(mock.TurnScript{TokenUsage: &usage})
	if run := h.WaitForRun(threadID, *h.Send(threadID, "read the whole repo").RunID); run.Status != domain.RunStatusCompleted {
		t.Fatalf("initial run status = %s, want completed", run.Status)
	}
	return h, threadID
}

func TestAnIdleSessionIsCompactedOnceShortlyBeforeItsPromptCacheExpires(t *testing.T) {
	t.Parallel()
	expiresAt := time.Now().UTC().Add(time.Hour)
	h, threadID := idleThread(t, domain.TokenUsage{UsedTokens: 150_000, PromptCacheExpiresAt: &expiresAt})

	schedulerAt(h, expiresAt.Add(-3*time.Minute), WithIdleCompaction(compactable)).tick(t.Context())
	if runs := runCount(t, h, threadID); runs != 1 {
		t.Fatalf("compacted while the cache had long to live: %d runs", runs)
	}

	h.Restart()
	s := schedulerAt(h, expiresAt.Add(-time.Minute), WithIdleCompaction(compactable))
	s.tick(t.Context())
	proj := h.WaitFor(threadID, "compaction completed", func(p domain.ThreadProjection) bool {
		return len(p.Runs) == 2 && p.Runs[1].Status == domain.RunStatusCompleted
	})
	if !slices.ContainsFunc(proj.Messages, func(m domain.ConversationMessage) bool {
		return m.ID == proj.Runs[1].UserMessageID && m.Text == domain.CompactCommand && m.CreationSource == domain.CreationSourceSystem
	}) {
		t.Fatalf("the second run is not a system compaction: %+v", proj.Messages)
	}
	if starts := h.Mock.StartCalls(); len(starts) != 1 || starts[0].Message.Text != domain.CompactCommand {
		t.Fatalf("provider starts = %+v, want one compaction", starts)
	}
	s.tick(t.Context())
	if runs := runCount(t, h, threadID); runs != 2 {
		t.Fatalf("compacted the compaction again: %d runs", runs)
	}
}

func TestACompactionStoppedByAUsageLimitIsNotContinuedAfterTheReset(t *testing.T) {
	t.Parallel()
	expiresAt := time.Now().UTC().Add(time.Hour)
	resetAt := expiresAt.Add(time.Hour)
	h, threadID := idleThread(t, domain.TokenUsage{UsedTokens: 150_000, PromptCacheExpiresAt: &expiresAt})
	h.Mock.EnqueueScript(mock.TurnScript{FailWith: usageLimitFailure(resetAt)})
	schedulerAt(h, expiresAt.Add(-time.Minute), WithIdleCompaction(compactable)).tick(t.Context())
	h.WaitFor(threadID, "compaction stopped by the usage limit", func(p domain.ThreadProjection) bool {
		return len(p.Runs) == 2 && p.Runs[1].Status == domain.RunStatusFailed
	})
	schedulerAt(h, resetAt.Add(time.Minute), WithUsageLimitRetry(true)).tick(t.Context())
	if runs := runCount(t, h, threadID); runs != 2 {
		t.Fatalf("continued a compaction as if it were unfinished work: %d runs", runs)
	}
}

func TestAnIdleCompactionUsesTheModelSettingsItsCacheWasWrittenWith(t *testing.T) {
	t.Parallel()
	expiresAt := time.Now().UTC().Add(time.Hour)
	h, threadID := idleThread(t, domain.TokenUsage{UsedTokens: 150_000, PromptCacheExpiresAt: &expiresAt})
	next := domain.ModelSelection{InstanceID: h.Mock.InstanceID(), Model: "mock-model-2"}
	if _, err := h.Engine.Dispatch(t.Context(), domain.ThreadModelSelectionSetCommand{BaseCommand: domain.NewBaseCommand(threadID, domain.CmdThreadModelSelectionSet), ModelSelection: next}); err != nil {
		t.Fatalf("pick the next model: %v", err)
	}
	schedulerAt(h, expiresAt.Add(-time.Minute), WithIdleCompaction(compactable)).tick(t.Context())
	proj := h.WaitFor(threadID, "compaction completed", func(p domain.ThreadProjection) bool {
		return len(p.Runs) == 2 && p.Runs[1].Status == domain.RunStatusCompleted
	})
	starts := h.Mock.StartCalls()
	if len(starts) != 2 || starts[1].ModelSelection.Model != starts[0].ModelSelection.Model {
		t.Fatalf("the compaction must reuse the cached turn's model, provider starts = %+v", starts)
	}
	if proj.Thread.ModelSelection.Model != next.Model {
		t.Fatalf("the compaction replaced the model picked for the next message: %+v", proj.Thread.ModelSelection)
	}
}

func TestIdleCompactionOnlyGoesToProvidersThatCanCompact(t *testing.T) {
	t.Parallel()
	expiresAt := time.Now().UTC().Add(time.Hour)
	h, threadID := idleThread(t, domain.TokenUsage{UsedTokens: 150_000, PromptCacheExpiresAt: &expiresAt})
	schedulerAt(h, expiresAt.Add(-time.Minute), WithIdleCompaction(h.Registry.Capabilities)).tick(t.Context())
	if runs := runCount(t, h, threadID); runs != 1 {
		t.Fatalf("sent a compaction to a provider that cannot compact: %d runs", runs)
	}
}

func TestIdleCompactionWaitsForAQuietLargeSessionWithAWarmCache(t *testing.T) {
	t.Parallel()
	expiresAt := time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC)
	providerThreadID := domain.NewProviderThreadID()
	idle := func() domain.ThreadProjection {
		messageID := domain.NewMessageID()
		return domain.ThreadProjection{
			Thread: domain.AppThread{ID: "thr_idle", ProviderInstanceID: "claude", ActiveProviderThreadID: &providerThreadID},
			Runs: []domain.Run{{
				ID: "run_1", Ordinal: 1, Status: domain.RunStatusCompleted, ProviderInstanceID: "claude",
				ProviderThreadID: &providerThreadID, UserMessageID: messageID, StartedAt: &expiresAt, CompletedAt: &expiresAt,
			}},
			Messages: []domain.ConversationMessage{{ID: messageID, Role: domain.MessageRoleUser, Text: "read the whole repo", CreationSource: domain.CreationSourceTUI}},
			ProviderThreads: []domain.ProviderThread{{
				ID: providerThreadID, ContextUsage: &domain.TokenUsage{UsedTokens: idleCompactionMinTokens, PromptCacheExpiresAt: &expiresAt},
			}},
		}
	}
	due := expiresAt.Add(-time.Minute)
	if _, ok := idleCompactionDue(idle(), due); !ok {
		t.Fatal("a quiet large session with a warm cache was not due")
	}

	cases := []struct {
		name  string
		now   time.Time
		alter func(*domain.ThreadProjection)
	}{
		{"before the lead time", expiresAt.Add(-idleCompactionLead - time.Second), func(*domain.ThreadProjection) {}},
		{"once the cache expired", expiresAt, func(*domain.ThreadProjection) {}},
		{"below the context size", due, func(p *domain.ThreadProjection) { p.ProviderThreads[0].ContextUsage.UsedTokens-- }},
		{"without a reported cache lifetime", due, func(p *domain.ThreadProjection) { p.ProviderThreads[0].ContextUsage.PromptCacheExpiresAt = nil }},
		{"with an active run", due, func(p *domain.ThreadProjection) {
			p.Runs = append(p.Runs, domain.Run{ID: "run_2", Ordinal: 2, Status: domain.RunStatusRunning, StartedAt: &due})
		}},
		{"with a queued message", due, func(p *domain.ThreadProjection) {
			p.Runs = append(p.Runs, domain.Run{ID: "run_2", Ordinal: 2, Status: domain.RunStatusQueued})
		}},
		{"with a pending request", due, func(p *domain.ThreadProjection) {
			p.RuntimeRequests = []domain.RuntimeRequest{{ID: domain.NewRuntimeRequestID(), Status: domain.RuntimeRequestPending}}
		}},
		{"with a plan awaiting review", due, func(p *domain.ThreadProjection) {
			p.TurnItems = []domain.TurnItem{{ID: domain.NewTurnItemID(), Type: domain.TurnItemProposedPlan, RunID: &p.Runs[0].ID, Status: domain.TurnItemStatusCompleted}}
		}},
		{"right after a compaction", due, func(p *domain.ThreadProjection) { p.Messages[0].Text = domain.CompactCommand }},
		{"after switching provider", due, func(p *domain.ThreadProjection) { p.Thread.ProviderInstanceID = "codex" }},
		{"once settled", due, func(p *domain.ThreadProjection) { p.Thread.SettledAt = &due }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			proj := idle()
			tc.alter(&proj)
			if _, ok := idleCompactionDue(proj, tc.now); ok {
				t.Fatal("compacted a session that must be left alone")
			}
		})
	}
}

func TestSaveTaskDoesNotResurrectDeletedTask(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	h := testkit.NewScenarioHarness(t, testkit.WithDisableCheckpoints(true))
	sched := New(h.Store, &h.Engine.Threads, &h.Engine.Runs)

	saved, err := sched.SaveTask(ctx, domain.ScheduledTask{
		ProjectID:       h.Project.ID,
		Title:           "Cleanup",
		Prompt:          "Check logs",
		Enabled:         true,
		Schedule:        domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeInterval, EveryMs: 60_000},
		ModelSelection:  domain.ModelSelection{InstanceID: h.Mock.InstanceID()},
		RuntimeMode:     domain.RuntimeModeApprovalRequired,
		InteractionMode: domain.InteractionModeDefault,
	})
	if err != nil {
		t.Fatalf("SaveTask: %v", err)
	}
	if deleted, err := sched.DeleteTask(ctx, saved.ID); err != nil || !deleted {
		t.Fatalf("DeleteTask: deleted=%v err=%v", deleted, err)
	}
	saved.Prompt = "Updated after delete"
	if _, err := sched.SaveTask(ctx, saved); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("editing a deleted task must return ErrTaskNotFound, got %v", err)
	}
	if _, found, err := h.Store.ScheduledTasks().Get(ctx, saved.ID); err != nil || found {
		t.Fatalf("deleted task must stay deleted, got found=%v err=%v", found, err)
	}
}
