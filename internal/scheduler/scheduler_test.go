package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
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
	whRes, err := sched.SaveTaskWithResult(ctx, domain.ScheduledTask{
		ProjectID: "prj_1",
		Prompt:    "check",
		Enabled:   true,
		Schedule:  domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeWebhook},
	}, "")
	if err != nil {
		t.Fatalf("expected webhook schedule to be accepted: %v", err)
	}
	if whRes.Task.NextRunAt != nil || whRes.Task.Schedule.Webhook == nil || whRes.Task.Schedule.Webhook.HookID == "" || whRes.Task.Schedule.Webhook.TokenHash == "" {
		t.Fatalf("unexpected webhook task saved: %+v", whRes.Task)
	}
	if !strings.HasPrefix(whRes.WebhookPath, "/api/hooks/"+whRes.Task.Schedule.Webhook.HookID+"/") {
		t.Fatalf("unexpected webhook path %q", whRes.WebhookPath)
	}
	if _, err := sched.DeleteTask(ctx, whRes.Task.ID); err != nil {
		t.Fatalf("DeleteTask(webhook): %v", err)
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

	t.Run("unbound during dispatch", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		h := testkit.NewScenarioHarness(t, testkit.WithDisableCheckpoints(true))
		boundThread := h.CreateThread("Bound thread").Thread
		sched := New(h.Store, &h.Engine.Threads, &h.Engine.Runs)
		t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		sched.clock = func() time.Time { return t0 }
		task, err := sched.SaveTask(ctx, domain.ScheduledTask{
			ProjectID:       h.Project.ID,
			BoundThreadID:   &boundThread.ID,
			Title:           "Unbind during dispatch",
			Prompt:          "Check status",
			Enabled:         true,
			FreshSession:    true,
			Schedule:        domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeInterval, EveryMs: 60_000},
			ModelSelection:  boundThread.ModelSelection,
			RuntimeMode:     boundThread.RuntimeMode,
			InteractionMode: boundThread.InteractionMode,
		})
		if err != nil {
			t.Fatalf("SaveTask: %v", err)
		}
		if _, _, err := sched.claim(ctx, task.ID, isDue, true); err == nil {
			t.Fatal("claim before due time should fail")
		}
		sched.clock = func() time.Time { return t0.Add(time.Minute) }
		claimed, skipped, err := sched.claim(ctx, task.ID, isDue, true)
		if err != nil || skipped {
			t.Fatalf("claim due task: skipped=%v err=%v", skipped, err)
		}
		tid, rid, runErr := sched.dispatch(ctx, claimed)
		if runErr != nil || tid == nil || *tid != boundThread.ID {
			t.Fatalf("dispatch bound task: tid=%v rid=%v err=%v", tid, rid, runErr)
		}
		current, _, err := h.Store.ScheduledTasks().Get(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		current.BoundThreadID = nil
		current.ThreadID = nil
		if _, err := sched.SaveTask(ctx, current); err != nil {
			t.Fatalf("SaveTask unbind: %v", err)
		}
		settled, err := sched.settle(ctx, claimed, tid, rid, runErr)
		if err != nil {
			t.Fatalf("settle: %v", err)
		}
		if settled.ThreadID != nil {
			t.Fatalf("settling a task unbound during dispatch must not restore ThreadID %s", *settled.ThreadID)
		}
		h.WaitFor(boundThread.ID, "bound run completed", func(p domain.ThreadProjection) bool {
			return len(p.Runs) == 1 && domain.IsRunTerminal(p.Runs[0].Status)
		})
		sched.clock = func() time.Time { return t0.Add(2 * time.Minute) }
		sched.tick(ctx)
		if threads := liveThreads(t, h); len(threads) != 2 {
			t.Fatalf("unbound FreshSession task must create a new thread on next tick, got %d threads", len(threads))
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

func (s *Scheduler) tick(ctx context.Context) {
	s.tickAsync(ctx)
	s.workerWg.Wait()
}

func (s *Scheduler) waitWorkers() { s.workerWg.Wait() }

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
	if _, ok := idleCompactionDueWith(idle(), due, idleCompactionMinTokens, idleCompactionLead); !ok {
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
			if _, ok := idleCompactionDueWith(proj, tc.now, idleCompactionMinTokens, idleCompactionLead); ok {
				t.Fatal("compacted a session that must be left alone")
			}
		})
	}
}

func TestIdleCompactionHonorsModeThresholdAndOnReturn(t *testing.T) {
	t.Parallel()
	expiresAt := time.Now().UTC().Add(time.Hour)

	t.Run("never mode disables idle compaction", func(t *testing.T) {
		t.Parallel()
		h, threadID := idleThread(t, domain.TokenUsage{UsedTokens: 150_000, PromptCacheExpiresAt: &expiresAt})
		cfg := func() config.CompactionConfig {
			return config.CompactionConfig{IdleMode: config.IdleCompactionNever}
		}
		schedulerAt(h, expiresAt.Add(-time.Minute), WithIdleCompaction(compactable), WithIdleCompactionConfig(cfg)).tick(t.Context())
		if runs := runCount(t, h, threadID); runs != 1 {
			t.Fatalf("never mode dispatched compaction: %d runs", runs)
		}
	})

	t.Run("on_return skips fresh threads and compacts stale or expired threads once", func(t *testing.T) {
		t.Parallel()
		h, threadID := idleThread(t, domain.TokenUsage{UsedTokens: 150_000, PromptCacheExpiresAt: &expiresAt})
		cfg := func() config.CompactionConfig {
			return config.CompactionConfig{
				IdleMode:          config.IdleCompactionOnReturn,
				AutoCompactTokens: 120_000,
			}
		}
		fresh := schedulerAt(h, expiresAt.Add(-10*time.Minute), WithIdleCompaction(compactable), WithIdleCompactionConfig(cfg))
		if fresh.CompactOnReturn(t.Context(), threadID) {
			t.Fatal("CompactOnReturn compacted a thread whose prompt cache is still fresh")
		}
		if runs := runCount(t, h, threadID); runs != 1 {
			t.Fatalf("fresh return dispatched compaction: %d runs", runs)
		}

		noCompact := schedulerAt(h, expiresAt.Add(time.Minute), WithIdleCompaction(h.Registry.Capabilities), WithIdleCompactionConfig(cfg))
		if noCompact.CompactOnReturn(t.Context(), threadID) {
			t.Fatal("CompactOnReturn compacted a provider that does not support compaction")
		}

		s := schedulerAt(h, expiresAt.Add(time.Minute), WithIdleCompaction(compactable), WithIdleCompactionConfig(cfg))
		s.tick(t.Context())
		if runs := runCount(t, h, threadID); runs != 1 {
			t.Fatalf("on_return mode compacted during idle tick: %d runs", runs)
		}
		if !s.CompactOnReturn(t.Context(), threadID) {
			t.Fatal("CompactOnReturn did not dispatch compaction for expired thread")
		}
		h.WaitFor(threadID, "on_return compaction completed", func(p domain.ThreadProjection) bool {
			return len(p.Runs) == 2 && p.Runs[1].Status == domain.RunStatusCompleted
		})
		if s.CompactOnReturn(t.Context(), threadID) {
			t.Fatal("CompactOnReturn compacted an already-compacted thread")
		}
	})

	t.Run("on_return without cache expiry waits for idle lead before compacting", func(t *testing.T) {
		t.Parallel()
		h, threadID := idleThread(t, domain.TokenUsage{UsedTokens: 150_000})
		proj, _, err := h.Store.Projections().Get(t.Context(), threadID)
		if err != nil {
			t.Fatalf("read projection: %v", err)
		}
		completedAt := *proj.Runs[0].CompletedAt
		cfg := func() config.CompactionConfig {
			return config.CompactionConfig{
				IdleMode:          config.IdleCompactionOnReturn,
				AutoCompactTokens: 100_000,
				IdleLeadSeconds:   new(180),
			}
		}
		fresh := schedulerAt(h, completedAt.Add(time.Minute), WithIdleCompaction(compactable), WithIdleCompactionConfig(cfg))
		if fresh.CompactOnReturn(t.Context(), threadID) {
			t.Fatal("CompactOnReturn compacted a recently active thread without cache expiry")
		}
		stale := schedulerAt(h, completedAt.Add(4*time.Minute), WithIdleCompaction(compactable), WithIdleCompactionConfig(cfg))
		if !stale.CompactOnReturn(t.Context(), threadID) {
			t.Fatal("CompactOnReturn did not compact a stale thread without cache expiry")
		}
		h.WaitFor(threadID, "stale on_return compaction completed", func(p domain.ThreadProjection) bool {
			return len(p.Runs) == 2 && p.Runs[1].Status == domain.RunStatusCompleted
		})
	})

	t.Run("custom auto_compact_tokens and idle_lead_seconds", func(t *testing.T) {
		t.Parallel()
		h, threadID := idleThread(t, domain.TokenUsage{UsedTokens: 150_000, PromptCacheExpiresAt: &expiresAt})
		highThreshold := func() config.CompactionConfig {
			return config.CompactionConfig{
				IdleMode:          config.IdleCompactionBeforeCacheExpiry,
				AutoCompactTokens: 200_000,
				IdleLeadSeconds:   new(300),
			}
		}
		schedulerAt(h, expiresAt.Add(-4*time.Minute), WithIdleCompaction(compactable), WithIdleCompactionConfig(highThreshold)).tick(t.Context())
		if runs := runCount(t, h, threadID); runs != 1 {
			t.Fatalf("compacted below custom auto_compact_tokens: %d runs", runs)
		}

		wideLead := func() config.CompactionConfig {
			return config.CompactionConfig{
				IdleMode:          config.IdleCompactionBeforeCacheExpiry,
				AutoCompactTokens: 100_000,
				IdleLeadSeconds:   new(300),
			}
		}
		schedulerAt(h, expiresAt.Add(-4*time.Minute), WithIdleCompaction(compactable), WithIdleCompactionConfig(wideLead)).tick(t.Context())
		h.WaitFor(threadID, "wide lead compaction completed", func(p domain.ThreadProjection) bool {
			return len(p.Runs) == 2 && p.Runs[1].Status == domain.RunStatusCompleted
		})
	})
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

func TestUsageLimitRecoveryResumesWhenFollowUpMessageIsHeld(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	h := testkit.NewScenarioHarness(t, testkit.WithDisableCheckpoints(true))
	thread := h.CreateThread("Held queue usage limit").Thread
	resetAt := time.Now().UTC().Add(30 * time.Minute)
	h.Mock.EnqueueScript(mock.TurnScript{
		DelayPerStep: 80 * time.Millisecond,
		FailWith: &domain.ProviderFailure{
			Class:   domain.FailureClassUsageLimit,
			Message: "usage limit reached",
			ResetAt: &resetAt,
		},
	})
	firstRunID := *h.Send(thread.ID, "Implement feature").RunID
	h.Send(thread.ID, "Write tests next")
	h.WaitFor(thread.ID, "first run failed and follow-up held", func(p domain.ThreadProjection) bool {
		if len(p.Runs) < 2 {
			return false
		}
		return p.Runs[0].ID == firstRunID && p.Runs[0].Status == domain.RunStatusFailed &&
			p.Runs[1].Status == domain.RunStatusQueued && p.Runs[1].QueueHeld
	})

	h.Mock.EnqueueScript(mock.TurnScript{
		Approval:   &mock.ApprovalScript{Prompt: "Continue after usage limit?"},
		TextDeltas: []string{"finished feature"},
	})
	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"tests written"}})
	sched := New(h.Store, &h.Engine.Threads, &h.Engine.Runs, WithUsageLimitRetry(true))
	sched.clock = func() time.Time { return resetAt.Add(time.Minute) }
	sched.tick(ctx)

	asking := h.WaitFor(thread.ID, "continuation started ahead of held follow-up", func(p domain.ThreadProjection) bool {
		return len(p.RuntimeRequests) == 1 && len(p.Runs) == 3
	})
	if asking.Runs[1].Status != domain.RunStatusQueued {
		t.Fatalf("held follow-up must remain queued while continuation runs, got status=%s", asking.Runs[1].Status)
	}
	if calls := h.Mock.StartCalls(); len(calls) != 2 || calls[1].Message.Text != usageLimitContinuationPrompt {
		t.Fatalf("expected continuation to start before held follow-up, got start calls=%+v", calls)
	}

	accept := domain.ApprovalAccept
	if _, err := h.Engine.Dispatch(ctx, domain.RuntimeRequestRespondCommand{
		BaseCommand: domain.BaseCommand{ThreadID: thread.ID, Type: domain.CmdRuntimeRequestRespond},
		RequestID:   asking.RuntimeRequests[0].ID,
		Decision:    &accept,
	}); err != nil {
		t.Fatalf("RespondRuntimeRequest: %v", err)
	}

	proj := h.WaitFor(thread.ID, "continuation and follow-up completed", func(p domain.ThreadProjection) bool {
		return len(p.Runs) == 3 && p.Runs[1].Status == domain.RunStatusCompleted && p.Runs[2].Status == domain.RunStatusCompleted
	})
	calls := h.Mock.StartCalls()
	if len(calls) != 3 ||
		calls[0].Message.Text != "Implement feature" ||
		calls[1].Message.Text != usageLimitContinuationPrompt ||
		calls[2].Message.Text != "Write tests next" {
		t.Fatalf("unexpected execution order: starts=%+v runs=%+v", calls, proj.Runs)
	}
}

func TestSnoozedThreadExcludedFromIdleCompactionAndUsageLimitRetry(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	snoozedUntil := now.Add(time.Hour)
	resetAt := now.Add(-time.Minute)
	completedAt := now.Add(-10 * time.Minute)
	expiresAt := now.Add(time.Minute)
	ptID := domain.NewProviderThreadID()
	runID := domain.RunID("run_snooze")

	usageProj := domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:           domain.NewThreadID(),
			SnoozedUntil: &snoozedUntil,
		},
		Runs: []domain.Run{{
			ID:          runID,
			Ordinal:     1,
			Status:      domain.RunStatusFailed,
			StartedAt:   &completedAt,
			CompletedAt: &completedAt,
		}},
		TurnItems: []domain.TurnItem{{
			ID:      domain.NewTurnItemID(),
			Type:    domain.TurnItemError,
			RunID:   &runID,
			Failure: &domain.ProviderFailure{Class: domain.FailureClassUsageLimit, ResetAt: &resetAt},
		}},
	}
	usageLimitDue := func(p domain.ThreadProjection, at time.Time) (domain.Run, bool) {
		run, resetAt, ok := usageLimitPending(p, at)
		return run, ok && !resetAt.After(at)
	}
	if _, ok := usageLimitDue(usageProj, now); ok {
		t.Fatal("snoozed thread must not trigger usage-limit continuation")
	}
	usageProj.Thread.SnoozedUntil = nil
	if _, ok := usageLimitDue(usageProj, now); !ok {
		t.Fatal("unsnoozed thread should trigger usage-limit continuation")
	}

	compactProj := domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                     domain.NewThreadID(),
			ProviderInstanceID:     "mock",
			ActiveProviderThreadID: &ptID,
			SnoozedUntil:           &snoozedUntil,
		},
		ProviderThreads: []domain.ProviderThread{{
			ID: ptID,
			ContextUsage: &domain.TokenUsage{
				UsedTokens:           idleCompactionMinTokens,
				PromptCacheExpiresAt: &expiresAt,
			},
		}},
		Runs: []domain.Run{{
			ID:                 runID,
			Ordinal:            1,
			Status:             domain.RunStatusCompleted,
			ProviderInstanceID: "mock",
			ProviderThreadID:   &ptID,
			StartedAt:          &completedAt,
			CompletedAt:        &completedAt,
		}},
	}
	if _, ok := idleCompactionDueWith(compactProj, now, idleCompactionMinTokens, idleCompactionLead); ok {
		t.Fatal("snoozed thread must not trigger idle compaction")
	}
	compactProj.Thread.SnoozedUntil = nil
	if _, ok := idleCompactionDueWith(compactProj, now, idleCompactionMinTokens, idleCompactionLead); !ok {
		t.Fatal("unsnoozed thread should trigger idle compaction")
	}
}

func TestRecurringScheduleDoesNotDuplicateQueuedPromptOnBusyThread(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	h := testkit.NewScenarioHarness(t, testkit.WithDisableCheckpoints(true))
	thread := h.CreateThread("Busy thread").Thread
	h.Mock.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
	h.Send(thread.ID, "long active turn")
	h.WaitFor(thread.ID, "active turn running", func(p domain.ThreadProjection) bool {
		return len(p.Runs) == 1 && domain.IsRunActive(p.Runs[0].Status)
	})

	sched := New(h.Store, &h.Engine.Threads, &h.Engine.Runs)
	t0 := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	sched.clock = func() time.Time { return t0 }
	task, err := sched.SaveTask(ctx, domain.ScheduledTask{
		ProjectID:       h.Project.ID,
		BoundThreadID:   &thread.ID,
		Prompt:          "Check status",
		Enabled:         true,
		Schedule:        domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeInterval, EveryMs: 60_000},
		ModelSelection:  thread.ModelSelection,
		RuntimeMode:     thread.RuntimeMode,
		InteractionMode: thread.InteractionMode,
	})
	if err != nil {
		t.Fatalf("SaveTask: %v", err)
	}

	sched.clock = func() time.Time { return t0.Add(time.Minute) }
	sched.tick(ctx)
	sched.clock = func() time.Time { return t0.Add(2 * time.Minute) }
	sched.tick(ctx)
	sched.clock = func() time.Time { return t0.Add(3 * time.Minute) }
	sched.tick(ctx)

	proj, _, err := h.Engine.Threads.GetThreadProjection(ctx, thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(proj.Runs) != 2 {
		t.Fatalf("expected 1 active run + 1 queued scheduled run (no duplicates), got %d runs", len(proj.Runs))
	}
	stored, _, err := h.Store.ScheduledTasks().Get(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.RunCount != 1 {
		t.Fatalf("skipped overlapping ticks must not increment RunCount, got %d", stored.RunCount)
	}

	failSettleThread := h.CreateThread("Busy thread settle failure").Thread
	h.Mock.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
	h.Send(failSettleThread.ID, "long active turn 2")
	h.WaitFor(failSettleThread.ID, "second active turn running", func(p domain.ThreadProjection) bool {
		return len(p.Runs) == 1 && domain.IsRunActive(p.Runs[0].Status)
	})
	sched.clock = func() time.Time { return t0 }
	failSettleTask, err := sched.SaveTask(ctx, domain.ScheduledTask{
		ProjectID:       h.Project.ID,
		BoundThreadID:   &failSettleThread.ID,
		Prompt:          "Check status after settle failure",
		Enabled:         true,
		Schedule:        domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeInterval, EveryMs: 60_000},
		ModelSelection:  failSettleThread.ModelSelection,
		RuntimeMode:     failSettleThread.RuntimeMode,
		InteractionMode: failSettleThread.InteractionMode,
	})
	if err != nil {
		t.Fatalf("SaveTask failSettleTask: %v", err)
	}
	if _, err := h.Store.DB().ExecContext(ctx, `CREATE TRIGGER reject_recurring_settle BEFORE UPDATE ON scheduled_tasks
		WHEN NEW.task_id = '`+string(failSettleTask.ID)+`' AND json_extract(NEW.payload_json, '$.lastRunStatus') <> 'running'
		BEGIN SELECT RAISE(ABORT, 'disk is full'); END`); err != nil {
		t.Fatal(err)
	}
	sched.clock = func() time.Time { return t0.Add(time.Minute) }
	sched.tick(ctx)
	if _, err := h.Store.DB().ExecContext(ctx, `DROP TRIGGER reject_recurring_settle`); err != nil {
		t.Fatal(err)
	}
	sched.clock = func() time.Time { return t0.Add(2 * time.Minute) }
	sched.tick(ctx)
	proj2, _, err := h.Engine.Threads.GetThreadProjection(ctx, failSettleThread.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(proj2.Runs) != 2 {
		t.Fatalf("recurring task after failed settlement must not duplicate queued run on next tick, got %d runs", len(proj2.Runs))
	}
}

func TestSettleInterruptedRunsRestoresOneTimeTaskWhenDispatchNeverAccepted(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	h := testkit.NewScenarioHarness(t, testkit.WithDisableCheckpoints(true))
	dueAt := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	now := dueAt.Add(time.Minute)

	unaccepted := domain.ScheduledTask{
		ID:               domain.NewScheduledTaskID(),
		ProjectID:        h.Project.ID,
		Title:            "One-shot unaccepted",
		Prompt:           "Send digest",
		Enabled:          false,
		Schedule:         domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeOnce, RunAt: &dueAt},
		LastRunStatus:    domain.ScheduledTaskStatusRunning,
		PendingCommandID: domain.NewCommandID(),
		PriorNextRunAt:   &dueAt,
		PriorEnabled:     true,
		RunCount:         1,
		CreatedAt:        dueAt,
		UpdatedAt:        dueAt,
	}
	if err := h.Store.ScheduledTasks().Upsert(ctx, unaccepted); err != nil {
		t.Fatal(err)
	}

	acceptedCmd := domain.NewCommandID()
	acceptedThread := h.CreateThread("Accepted one-shot").Thread.ID
	if err := h.Store.WithTx(ctx, func(tx *store.Tx) error {
		_, err := tx.Receipts().InsertIfAbsent(ctx, domain.CommandReceipt{
			CommandID:     acceptedCmd,
			AggregateKind: domain.AggregateThread,
			AggregateID:   string(acceptedThread),
			CommandType:   domain.CmdMessageDispatch,
			AcceptedAt:    dueAt,
			Status:        domain.ReceiptAccepted,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	accepted := unaccepted
	accepted.ID = domain.NewScheduledTaskID()
	accepted.Title = "One-shot accepted"
	accepted.PendingCommandID = acceptedCmd
	if err := h.Store.ScheduledTasks().Upsert(ctx, accepted); err != nil {
		t.Fatal(err)
	}

	disabledManual := unaccepted
	disabledManual.ID = domain.NewScheduledTaskID()
	disabledManual.Title = "Disabled one-shot RunNow"
	disabledManual.PendingCommandID = domain.NewCommandID()
	disabledManual.PriorEnabled = false
	disabledManual.PriorNextRunAt = nil
	if err := h.Store.ScheduledTasks().Upsert(ctx, disabledManual); err != nil {
		t.Fatal(err)
	}

	busyThread := h.CreateThread("Recurring busy").Thread
	h.Mock.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})
	h.Send(busyThread.ID, "keep busy")
	h.WaitFor(busyThread.ID, "active turn", func(p domain.ThreadProjection) bool {
		return len(p.Runs) == 1 && domain.IsRunActive(p.Runs[0].Status)
	})
	recurringCmd := domain.NewCommandID()
	recurringMsg := domain.NewMessageID()
	sentRecurring, err := h.Engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand:  domain.BaseCommand{CommandID: recurringCmd, ThreadID: busyThread.ID, Type: domain.CmdMessageDispatch},
		MessageID:    recurringMsg,
		Text:         "recurring check",
		DispatchMode: domain.DispatchMode{Type: domain.DispatchQueueAfterActive},
	})
	if err != nil || sentRecurring.RunID == nil {
		t.Fatalf("seed recurring queued run: res=%+v err=%v", sentRecurring, err)
	}
	recurringInterrupted := domain.ScheduledTask{
		ID:               domain.NewScheduledTaskID(),
		ProjectID:        h.Project.ID,
		BoundThreadID:    &busyThread.ID,
		Title:            "Recurring accepted before crash",
		Prompt:           "recurring check",
		Enabled:          true,
		Schedule:         domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeInterval, EveryMs: 60_000},
		ModelSelection:   busyThread.ModelSelection,
		RuntimeMode:      busyThread.RuntimeMode,
		InteractionMode:  busyThread.InteractionMode,
		LastRunStatus:    domain.ScheduledTaskStatusRunning,
		PendingCommandID: recurringCmd,
		PendingMessageID: recurringMsg,
		NextRunAt:        &dueAt,
		RunCount:         1,
		CreatedAt:        dueAt,
		UpdatedAt:        dueAt,
	}
	if err := h.Store.ScheduledTasks().Upsert(ctx, recurringInterrupted); err != nil {
		t.Fatal(err)
	}

	if err := h.Store.WithTx(ctx, func(tx *store.Tx) error {
		return SettleInterruptedRuns(ctx, tx.ScheduledTasks(), tx.Receipts(), tx.Projections(), now)
	}); err != nil {
		t.Fatalf("SettleInterruptedRuns: %v", err)
	}

	gotUnaccepted, _, err := h.Store.ScheduledTasks().Get(ctx, unaccepted.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !gotUnaccepted.Enabled || gotUnaccepted.NextRunAt == nil || !gotUnaccepted.NextRunAt.Equal(dueAt) ||
		gotUnaccepted.LastRunStatus != domain.ScheduledTaskStatusIdle || gotUnaccepted.RunCount != 0 {
		t.Fatalf("unaccepted one-time task should be restored, got %+v", gotUnaccepted)
	}

	gotDisabled, _, err := h.Store.ScheduledTasks().Get(ctx, disabledManual.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotDisabled.Enabled || gotDisabled.NextRunAt != nil || gotDisabled.LastRunStatus != domain.ScheduledTaskStatusIdle {
		t.Fatalf("disabled one-time task RunNow must stay disabled with nil NextRunAt, got %+v", gotDisabled)
	}

	gotAccepted, _, err := h.Store.ScheduledTasks().Get(ctx, accepted.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotAccepted.Enabled || gotAccepted.LastRunStatus != domain.ScheduledTaskStatusSucceeded ||
		gotAccepted.ThreadID == nil || *gotAccepted.ThreadID != acceptedThread {
		t.Fatalf("accepted one-time task should settle succeeded on %s, got %+v", acceptedThread, gotAccepted)
	}

	gotRecurring, _, err := h.Store.ScheduledTasks().Get(ctx, recurringInterrupted.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotRecurring.ActiveThreadID == nil || *gotRecurring.ActiveThreadID != busyThread.ID ||
		gotRecurring.ActiveRunID == nil || *gotRecurring.ActiveRunID != *sentRecurring.RunID {
		t.Fatalf("accepted recurring task must recover ActiveThreadID and ActiveRunID, got %+v", gotRecurring)
	}
	sched := New(h.Store, &h.Engine.Threads, &h.Engine.Runs)
	sched.clock = func() time.Time { return now }
	sched.tick(ctx)
	proj, _, err := h.Engine.Threads.GetThreadProjection(ctx, busyThread.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(proj.Runs) != 2 {
		t.Fatalf("recovered recurring task must not duplicate queued run on next tick, got %d runs", len(proj.Runs))
	}

	corruptThread := h.CreateThread("Corrupt projection").Thread.ID
	corruptCmd := domain.NewCommandID()
	if err := h.Store.WithTx(ctx, func(tx *store.Tx) error {
		_, err := tx.Receipts().InsertIfAbsent(ctx, domain.CommandReceipt{
			CommandID:     corruptCmd,
			AggregateKind: domain.AggregateThread,
			AggregateID:   string(corruptThread),
			CommandType:   domain.CmdMessageDispatch,
			AcceptedAt:    dueAt,
			Status:        domain.ReceiptAccepted,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Store.DB().ExecContext(ctx, "UPDATE thread_projections SET projection_json = ? WHERE thread_id = ?", "{broken", string(corruptThread)); err != nil {
		t.Fatal(err)
	}
	corruptTask := recurringInterrupted
	corruptTask.ID = domain.NewScheduledTaskID()
	corruptTask.PendingCommandID = corruptCmd
	corruptTask.PendingMessageID = domain.NewMessageID()
	if err := h.Store.ScheduledTasks().Upsert(ctx, corruptTask); err != nil {
		t.Fatal(err)
	}
	if err := h.Store.WithTx(ctx, func(tx *store.Tx) error {
		return SettleInterruptedRuns(ctx, tx.ScheduledTasks(), tx.Receipts(), tx.Projections(), now)
	}); err == nil {
		t.Fatal("SettleInterruptedRuns must return an error when projection lookup fails")
	}
	gotCorrupt, _, err := h.Store.ScheduledTasks().Get(ctx, corruptTask.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotCorrupt.PendingCommandID != corruptCmd || gotCorrupt.PendingMessageID != corruptTask.PendingMessageID {
		t.Fatalf("failed recovery must retain pending identifiers, got %+v", gotCorrupt)
	}

	rescheduledPending := unaccepted
	rescheduledPending.ID = domain.NewScheduledTaskID()
	rescheduledPending.Title = "Rescheduled while pending"
	rescheduledPending.PendingCommandID = domain.NewCommandID()
	if err := h.Store.ScheduledTasks().Upsert(ctx, rescheduledPending); err != nil {
		t.Fatal(err)
	}
	futureAt := now.Add(2 * time.Hour)
	reschedSched := New(h.Store, &h.Engine.Threads, &h.Engine.Runs)
	reschedSched.clock = func() time.Time { return now }
	rescheduledPending.Schedule = domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeOnce, RunAt: &futureAt}
	rescheduledPending.Enabled = true
	if _, err := reschedSched.SaveTask(ctx, rescheduledPending); err != nil {
		t.Fatalf("SaveTask rescheduledPending: %v", err)
	}
	if _, err := h.Store.ScheduledTasks().Delete(ctx, corruptTask.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.Store.WithTx(ctx, func(tx *store.Tx) error {
		return SettleInterruptedRuns(ctx, tx.ScheduledTasks(), tx.Receipts(), tx.Projections(), now)
	}); err != nil {
		t.Fatalf("SettleInterruptedRuns rescheduled: %v", err)
	}
	gotRescheduled, _, err := h.Store.ScheduledTasks().Get(ctx, rescheduledPending.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !gotRescheduled.Enabled || gotRescheduled.NextRunAt == nil || !gotRescheduled.NextRunAt.Equal(futureAt) {
		t.Fatalf("recovery must keep rescheduled future RunAt %v, got %+v", futureAt, gotRescheduled)
	}

	titleEditedPending := unaccepted
	titleEditedPending.ID = domain.NewScheduledTaskID()
	titleEditedPending.Title = "Original title"
	titleEditedPending.PendingCommandID = domain.NewCommandID()
	if err := h.Store.ScheduledTasks().Upsert(ctx, titleEditedPending); err != nil {
		t.Fatal(err)
	}
	titleEditedPending.Title = "Renamed during dispatch"
	if _, err := reschedSched.SaveTask(ctx, titleEditedPending); err != nil {
		t.Fatalf("SaveTask titleEditedPending: %v", err)
	}

	twoStepPending := unaccepted
	twoStepPending.ID = domain.NewScheduledTaskID()
	twoStepPending.Title = "Two-step rescheduled during dispatch"
	twoStepPending.PendingCommandID = domain.NewCommandID()
	if err := h.Store.ScheduledTasks().Upsert(ctx, twoStepPending); err != nil {
		t.Fatal(err)
	}
	futureAt2 := now.Add(3 * time.Hour)
	twoStepPending.Schedule = domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeOnce, RunAt: &futureAt2}
	twoStepPending.Enabled = false
	twoStepDisabled, err := reschedSched.SaveTask(ctx, twoStepPending)
	if err != nil {
		t.Fatalf("SaveTask twoStep step1: %v", err)
	}
	twoStepDisabled.Enabled = true
	if _, err := reschedSched.SaveTask(ctx, twoStepDisabled); err != nil {
		t.Fatalf("SaveTask twoStep step2: %v", err)
	}

	if err := h.Store.WithTx(ctx, func(tx *store.Tx) error {
		return SettleInterruptedRuns(ctx, tx.ScheduledTasks(), tx.Receipts(), tx.Projections(), now)
	}); err != nil {
		t.Fatalf("SettleInterruptedRuns metadata and two-step: %v", err)
	}
	gotTitleEdited, _, err := h.Store.ScheduledTasks().Get(ctx, titleEditedPending.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotTitleEdited.Title != "Renamed during dispatch" || !gotTitleEdited.Enabled || gotTitleEdited.NextRunAt == nil || !gotTitleEdited.NextRunAt.Equal(dueAt) {
		t.Fatalf("metadata-only edit during pending dispatch must preserve recovery state, got %+v", gotTitleEdited)
	}
	gotTwoStep, _, err := h.Store.ScheduledTasks().Get(ctx, twoStepPending.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !gotTwoStep.Enabled || gotTwoStep.NextRunAt == nil || !gotTwoStep.NextRunAt.Equal(futureAt2) {
		t.Fatalf("two-step reschedule+enable during pending dispatch must recover enabled at %v, got %+v", futureAt2, gotTwoStep)
	}

	unboundAcceptedCmd := domain.NewCommandID()
	unboundOldThread := h.CreateThread("Old bound thread").Thread.ID
	if err := h.Store.WithTx(ctx, func(tx *store.Tx) error {
		_, err := tx.Receipts().InsertIfAbsent(ctx, domain.CommandReceipt{
			CommandID:     unboundAcceptedCmd,
			AggregateKind: domain.AggregateThread,
			AggregateID:   string(unboundOldThread),
			CommandType:   domain.CmdMessageDispatch,
			AcceptedAt:    dueAt,
			Status:        domain.ReceiptAccepted,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	unboundPending := domain.ScheduledTask{
		ID:               domain.NewScheduledTaskID(),
		ProjectID:        h.Project.ID,
		BoundThreadID:    &unboundOldThread,
		ThreadID:         &unboundOldThread,
		Title:            "Unbound during accepted dispatch",
		Prompt:           "Run unbound",
		Enabled:          true,
		FreshSession:     true,
		Schedule:         domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeInterval, EveryMs: 60_000},
		LastRunStatus:    domain.ScheduledTaskStatusRunning,
		PendingCommandID: unboundAcceptedCmd,
		NextRunAt:        &futureAt,
		RunCount:         1,
		CreatedAt:        dueAt,
		UpdatedAt:        dueAt,
	}
	if err := h.Store.ScheduledTasks().Upsert(ctx, unboundPending); err != nil {
		t.Fatal(err)
	}
	unboundPending.BoundThreadID = nil
	unboundPending.ThreadID = nil
	if _, err := reschedSched.SaveTask(ctx, unboundPending); err != nil {
		t.Fatalf("SaveTask unbind during accepted dispatch: %v", err)
	}
	if err := h.Store.WithTx(ctx, func(tx *store.Tx) error {
		return SettleInterruptedRuns(ctx, tx.ScheduledTasks(), tx.Receipts(), tx.Projections(), now)
	}); err != nil {
		t.Fatalf("SettleInterruptedRuns unbound accepted: %v", err)
	}
	gotUnboundAccepted, _, err := h.Store.ScheduledTasks().Get(ctx, unboundPending.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotUnboundAccepted.ThreadID != nil {
		t.Fatalf("accepted-receipt recovery must not restore unbound ThreadID, got %v", *gotUnboundAccepted.ThreadID)
	}
}

func TestFixedTimeScheduleGraceWindowMissesStaleOccurrence(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	h := testkit.NewScenarioHarness(t, testkit.WithDisableCheckpoints(true))
	sched := New(h.Store, &h.Engine.Threads, &h.Engine.Runs)
	t0 := time.Date(2026, 5, 1, 8, 0, 0, 0, time.UTC)
	sched.clock = func() time.Time { return t0 }

	task, err := sched.SaveTask(ctx, domain.ScheduledTask{
		ProjectID:       h.Project.ID,
		Title:           "Morning standup",
		Prompt:          "Post standup",
		Enabled:         true,
		Schedule:        domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeFixedTime, TimeOfDay: "09:00", TimeZone: "UTC"},
		ModelSelection:  domain.ModelSelection{InstanceID: h.Mock.InstanceID()},
		RuntimeMode:     domain.RuntimeModeApprovalRequired,
		InteractionMode: domain.InteractionModeDefault,
	})
	if err != nil {
		t.Fatalf("SaveTask: %v", err)
	}

	sched.clock = func() time.Time { return time.Date(2026, 5, 1, 16, 0, 0, 0, time.UTC) }
	sched.tick(ctx)

	stored, _, err := h.Store.ScheduledTasks().Get(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantNext := time.Date(2026, 5, 2, 9, 0, 0, 0, time.UTC)
	if stored.LastRunStatus != domain.ScheduledTaskStatusMissed || stored.RunCount != 0 || stored.NextRunAt == nil || !stored.NextRunAt.Equal(wantNext) {
		t.Fatalf("stale fixed-time occurrence must be marked missed without running, got %+v", stored)
	}
	if threads := liveThreads(t, h); len(threads) != 0 {
		t.Fatalf("missed fixed-time task must not create threads, got %d", len(threads))
	}

	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"standup posted"}})
	sched.clock = func() time.Time { return time.Date(2026, 5, 2, 9, 5, 0, 0, time.UTC) }
	sched.tick(ctx)
	stored2, _, err := h.Store.ScheduledTasks().Get(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored2.LastRunStatus != domain.ScheduledTaskStatusSucceeded || stored2.RunCount != 1 {
		t.Fatalf("within-grace fixed-time occurrence should run normally, got %+v", stored2)
	}
}

func TestIntervalScheduleAnchorsToPreviousSlotAndMetadataEditPreservesCadence(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	h := testkit.NewScenarioHarness(t, testkit.WithDisableCheckpoints(true))
	sched := New(h.Store, &h.Engine.Threads, &h.Engine.Runs)
	t0 := time.Date(2026, 5, 1, 9, 50, 0, 0, time.UTC)
	sched.clock = func() time.Time { return t0 }

	task, err := sched.SaveTask(ctx, domain.ScheduledTask{
		ProjectID:       h.Project.ID,
		Title:           "Periodic check",
		Prompt:          "Check metrics",
		Enabled:         true,
		Schedule:        domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeInterval, EveryMs: int64(10 * time.Minute / time.Millisecond)},
		ModelSelection:  domain.ModelSelection{InstanceID: h.Mock.InstanceID()},
		RuntimeMode:     domain.RuntimeModeApprovalRequired,
		InteractionMode: domain.InteractionModeDefault,
	})
	if err != nil {
		t.Fatalf("SaveTask: %v", err)
	}
	wantFirstDue := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	if task.NextRunAt == nil || !task.NextRunAt.Equal(wantFirstDue) {
		t.Fatalf("initial NextRunAt = %v, want %v", task.NextRunAt, wantFirstDue)
	}

	sched.clock = func() time.Time { return time.Date(2026, 5, 1, 9, 57, 0, 0, time.UTC) }
	task.Title = "Renamed periodic check"
	edited, err := sched.SaveTask(ctx, task)
	if err != nil {
		t.Fatalf("metadata edit SaveTask: %v", err)
	}
	if edited.NextRunAt == nil || !edited.NextRunAt.Equal(wantFirstDue) {
		t.Fatalf("metadata-only edit reset NextRunAt to %v, want preserved %v", edited.NextRunAt, wantFirstDue)
	}

	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"metrics ok"}})
	sched.clock = func() time.Time { return time.Date(2026, 5, 1, 10, 3, 0, 0, time.UTC) }
	sched.tick(ctx)
	afterTick, _, err := h.Store.ScheduledTasks().Get(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantAnchored := time.Date(2026, 5, 1, 10, 10, 0, 0, time.UTC)
	if afterTick.NextRunAt == nil || !afterTick.NextRunAt.Equal(wantAnchored) {
		t.Fatalf("interval drifted to %v, want anchored slot %v", afterTick.NextRunAt, wantAnchored)
	}

	staleSnapshot := edited
	staleSnapshot.Title = "Edited from stale snapshot"
	savedAfterRun, err := sched.SaveTask(ctx, staleSnapshot)
	if err != nil {
		t.Fatalf("SaveTask with stale snapshot: %v", err)
	}
	if savedAfterRun.RunCount != afterTick.RunCount ||
		savedAfterRun.LastRunStatus != afterTick.LastRunStatus ||
		savedAfterRun.ActiveThreadID == nil || afterTick.ActiveThreadID == nil || *savedAfterRun.ActiveThreadID != *afterTick.ActiveThreadID ||
		savedAfterRun.ActiveRunID == nil || afterTick.ActiveRunID == nil || *savedAfterRun.ActiveRunID != *afterTick.ActiveRunID {
		t.Fatalf("stale metadata edit clobbered runtime fields: got %+v, want runtime fields from %+v", savedAfterRun, afterTick)
	}

	runAt := time.Date(2026, 5, 1, 10, 20, 0, 0, time.UTC)
	sched.clock = func() time.Time { return time.Date(2026, 5, 1, 10, 15, 0, 0, time.UTC) }
	oneShot, err := sched.SaveTask(ctx, domain.ScheduledTask{
		ProjectID:       h.Project.ID,
		Title:           "One-time release",
		Prompt:          "Publish once",
		Enabled:         true,
		Schedule:        domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeOnce, RunAt: &runAt},
		ModelSelection:  domain.ModelSelection{InstanceID: h.Mock.InstanceID()},
		RuntimeMode:     domain.RuntimeModeApprovalRequired,
		InteractionMode: domain.InteractionModeDefault,
	})
	if err != nil {
		t.Fatalf("SaveTask oneShot: %v", err)
	}
	staleOneShot := oneShot
	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"published"}})
	sched.clock = func() time.Time { return runAt.Add(time.Second) }
	sched.tick(ctx)

	staleOneShot.Title = "One-time release (renamed)"
	editedOneShot, err := sched.SaveTask(ctx, staleOneShot)
	if err != nil {
		t.Fatalf("SaveTask stale oneShot: %v", err)
	}
	if editedOneShot.Enabled || editedOneShot.NextRunAt != nil || editedOneShot.RunCount != 1 {
		t.Fatalf("stale metadata edit re-enabled completed one-time task: %+v", editedOneShot)
	}
	threadsBefore := len(liveThreads(t, h))
	sched.tick(ctx)
	if threadsAfter := len(liveThreads(t, h)); threadsAfter != threadsBefore {
		t.Fatalf("re-enabled completed one-time task dispatched again: threads %d -> %d", threadsBefore, threadsAfter)
	}

	futureRunAt := runAt.Add(2 * time.Hour)
	rescheduledDisabled := editedOneShot
	rescheduledDisabled.Schedule = domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeOnce, RunAt: &futureRunAt}
	rescheduledDisabled.Enabled = false
	step1, err := sched.SaveTask(ctx, rescheduledDisabled)
	if err != nil {
		t.Fatalf("SaveTask step1 reschedule disabled: %v", err)
	}
	if step1.Enabled || step1.NextRunAt != nil {
		t.Fatalf("step1 disabled reschedule should remain disabled, got %+v", step1)
	}
	step1.Enabled = true
	step2, err := sched.SaveTask(ctx, step1)
	if err != nil {
		t.Fatalf("SaveTask step2 explicit enable: %v", err)
	}
	if !step2.Enabled || step2.NextRunAt == nil || !step2.NextRunAt.Equal(futureRunAt) {
		t.Fatalf("explicitly enabling a rescheduled one-time task must succeed with NextRunAt=%v, got %+v", futureRunAt, step2)
	}
}

func TestStopCancelsUsageLimitRetryAcrossRestart(t *testing.T) {
	t.Parallel()
	reset := time.Now().UTC().Add(time.Hour)
	h, id := usageLimitedThread(t, mock.TurnScript{FailWith: usageLimitFailure(reset)})
	if _, err := h.Engine.Dispatch(t.Context(), domain.ThreadStopCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdThreadStop)}); err != nil {
		t.Fatal(err)
	}
	h.Restart()
	schedulerAt(h, reset.Add(time.Second), WithUsageLimitRetry(true)).tick(t.Context())
	if runs := runCount(t, h, id); runs != 1 {
		t.Fatalf("Stop left a retry armed, got %d runs", runs)
	}
}

func TestUsageLimitRetryDoesNotInheritBroaderPermissions(t *testing.T) {
	t.Parallel()
	reset := time.Now().UTC().Add(time.Hour)
	h := testkit.NewScenarioHarness(t, testkit.WithDisableCheckpoints(true))
	id := h.CreateThread("Review").Thread.ID
	h.Mock.EnqueueScript(mock.TurnScript{FailWith: usageLimitFailure(reset)})
	h.WaitForRun(id, *h.Send(id, "review").RunID)
	grantFullAccess(t, h, id)
	schedulerAt(h, reset.Add(time.Second), WithUsageLimitRetry(true)).tick(t.Context())
	if runs := runCount(t, h, id); runs != 1 {
		t.Fatalf("retry with elevated permissions, got %d runs", runs)
	}
}

func TestFreshSchedulePreservesManualConversation(t *testing.T) {
	t.Parallel()
	h := testkit.NewScenarioHarness(t, testkit.WithDisableCheckpoints(true))
	thread := h.CreateThread("Review").Thread
	h.WaitForRun(thread.ID, *h.Send(thread.ID, "manual").RunID)
	s := New(h.Store, &h.Engine.Threads, &h.Engine.Runs)
	task := dueBoundTask(t, h, s, thread)
	task.FreshSession = true
	if err := h.Store.ScheduledTasks().Upsert(t.Context(), task); err != nil {
		t.Fatal(err)
	}
	s.tick(t.Context())
	h.WaitFor(thread.ID, "finished report", func(p domain.ThreadProjection) bool {
		return len(p.Runs) == 2 && p.Runs[1].Status == domain.RunStatusCompleted
	})
	h.WaitForRun(thread.ID, *h.Send(thread.ID, "resume").RunID)
	calls := h.Mock.StartCalls()
	if len(calls) != 3 || calls[0].ProviderThread.ID == calls[1].ProviderThread.ID || calls[0].ProviderThread.ID != calls[2].ProviderThread.ID || len(calls[1].AppContext) > 0 {
		t.Fatalf("expected isolated report between manual turns, got %+v", calls)
	}
	h.Restart()
	h.WaitForRun(thread.ID, *h.Send(thread.ID, "resume after restart").RunID)
	if h.Mock.StartCalls()[0].ProviderThread.ID != calls[0].ProviderThread.ID {
		t.Fatal("lost original conversation on restart")
	}
}

type blockingThreadCreator struct {
	ThreadCreator
	blockTitle string
	entered    chan struct{}
	release    chan struct{}
	once       sync.Once
	calls      atomic.Int64
	blockedCnt atomic.Int64
}

func (b *blockingThreadCreator) CreateThread(ctx context.Context, input orchestrator.CreateThreadInput) (domain.ThreadProjection, error) {
	b.calls.Add(1)
	if input.Title == b.blockTitle {
		b.blockedCnt.Add(1)
		b.once.Do(func() { close(b.entered) })
		select {
		case <-b.release:
		case <-ctx.Done():
			return domain.ThreadProjection{}, ctx.Err()
		}
	}
	return b.ThreadCreator.CreateThread(ctx, input)
}

func TestBlockedDispatchDoesNotStallOtherTasksRetriesCompactionsOrHooks(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	h := testkit.NewScenarioHarness(t, testkit.WithDisableCheckpoints(true))

	now := time.Now().UTC()
	resetAt := now.Add(time.Hour)
	expiresAt := resetAt.Add(time.Minute)
	tickTime := resetAt.Add(10 * time.Second)

	retryThreadID := h.CreateThread("Usage limited").Thread.ID
	h.Mock.EnqueueScript(mock.TurnScript{FailWith: usageLimitFailure(resetAt)})
	if run := h.WaitForRun(retryThreadID, *h.Send(retryThreadID, "finish work").RunID); run.Status != domain.RunStatusFailed {
		t.Fatalf("usage-limited run status = %s, want failed", run.Status)
	}

	compactThreadID := h.CreateThread("Idle compact").Thread.ID
	h.Mock.EnqueueScript(mock.TurnScript{TokenUsage: &domain.TokenUsage{UsedTokens: 150_000, PromptCacheExpiresAt: &expiresAt}})
	if run := h.WaitForRun(compactThreadID, *h.Send(compactThreadID, "read repo").RunID); run.Status != domain.RunStatusCompleted {
		t.Fatalf("idle run status = %s, want completed", run.Status)
	}

	blocker := &blockingThreadCreator{
		ThreadCreator: &h.Engine.Threads,
		blockTitle:    "Blocked task",
		entered:       make(chan struct{}),
		release:       make(chan struct{}),
	}
	hookRan := make(chan struct{}, 2)
	sched := New(h.Store, blocker, &h.Engine.Runs,
		WithUsageLimitRetry(true),
		WithIdleCompaction(compactable),
		WithTickHook(func(context.Context, time.Time) {
			select {
			case hookRan <- struct{}{}:
			default:
			}
		}),
	)

	savedAt := tickTime.Add(-time.Hour)
	sched.clock = func() time.Time { return savedAt }
	for _, title := range []string{"Blocked task", "Fast task"} {
		if _, err := sched.SaveTask(ctx, domain.ScheduledTask{
			ProjectID: h.Project.ID,
			Title:     title,
			Prompt:    "run " + title,
			Enabled:   true,
			Schedule:  domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeInterval, EveryMs: 60_000},
		}); err != nil {
			t.Fatalf("SaveTask %s: %v", title, err)
		}
	}

	sched.clock = func() time.Time { return tickTime }
	sched.tickAsync(ctx)

	select {
	case <-blocker.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("blocked task did not enter CreateThread")
	}

	sched.tickAsync(ctx)

	select {
	case <-hookRan:
	case <-time.After(3 * time.Second):
		t.Fatal("tick hook was stalled by blocked task dispatch")
	}

	h.WaitFor(retryThreadID, "usage-limit retry ran while task 1 was blocked", func(p domain.ThreadProjection) bool {
		return len(p.Runs) == 2
	})
	h.WaitFor(compactThreadID, "idle compaction ran while task 1 was blocked", func(p domain.ThreadProjection) bool {
		return len(p.Runs) == 2
	})

	deadline := time.Now().Add(3 * time.Second)
	for {
		shells, err := h.Store.Projections().ListShells(ctx, store.ThreadListFilter{})
		if err != nil {
			t.Fatalf("ListShells: %v", err)
		}
		if slices.ContainsFunc(shells, func(s domain.ThreadShell) bool { return s.Title == "Fast task" }) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("second due task was stalled by blocked task dispatch")
		}
		time.Sleep(15 * time.Millisecond)
	}

	if got := blocker.blockedCnt.Load(); got != 1 {
		t.Fatalf("blocked task dispatched %d times across overlapping ticks, want 1", got)
	}

	close(blocker.release)
	sched.waitWorkers()

	shells, err := h.Store.Projections().ListShells(ctx, store.ThreadListFilter{})
	if err != nil {
		t.Fatalf("ListShells after release: %v", err)
	}
	if !slices.ContainsFunc(shells, func(s domain.ThreadShell) bool { return s.Title == "Blocked task" }) {
		t.Fatal("blocked task did not complete after release")
	}
}

type boundedConcurrencyCreator struct {
	ThreadCreator
	inFlight    atomic.Int64
	maxInFlight atomic.Int64
	started     chan struct{}
	release     chan struct{}
}

func (c *boundedConcurrencyCreator) CreateThread(ctx context.Context, input orchestrator.CreateThreadInput) (domain.ThreadProjection, error) {
	cur := c.inFlight.Add(1)
	for {
		prev := c.maxInFlight.Load()
		if cur <= prev || c.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	select {
	case c.started <- struct{}{}:
	default:
	}
	defer c.inFlight.Add(-1)
	select {
	case <-c.release:
	case <-ctx.Done():
		return domain.ThreadProjection{}, ctx.Err()
	}
	return c.ThreadCreator.CreateThread(ctx, input)
}

func TestSchedulerBoundsConcurrentWorkersAndWaitsOnClose(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	h := testkit.NewScenarioHarness(t, testkit.WithDisableCheckpoints(true))

	creator := &boundedConcurrencyCreator{
		ThreadCreator: &h.Engine.Threads,
		started:       make(chan struct{}, maxConcurrentTasks+4),
		release:       make(chan struct{}),
	}
	sched := New(h.Store, creator, &h.Engine.Runs)
	savedAt := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	sched.clock = func() time.Time { return savedAt }

	totalTasks := maxConcurrentTasks + 2
	for i := range totalTasks {
		if _, err := sched.SaveTask(ctx, domain.ScheduledTask{
			ProjectID: h.Project.ID,
			Title:     fmt.Sprintf("Task %d", i),
			Prompt:    "run",
			Enabled:   true,
			Schedule:  domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeInterval, EveryMs: 60_000},
		}); err != nil {
			t.Fatalf("SaveTask %d: %v", i, err)
		}
	}

	sched.clock = func() time.Time { return savedAt.Add(time.Hour) }
	sched.Start(ctx)

	for range maxConcurrentTasks {
		select {
		case <-creator.started:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for worker slots to fill")
		}
	}
	if maxSeen := creator.maxInFlight.Load(); maxSeen != maxConcurrentTasks {
		t.Fatalf("max concurrent dispatches = %d, want %d", maxSeen, maxConcurrentTasks)
	}

	closed := make(chan struct{})
	go func() {
		sched.Close()
		close(closed)
	}()

	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		close(creator.release)
		t.Fatal("Close did not cancel and wait for in-flight workers")
	}
	if cur := creator.inFlight.Load(); cur != 0 {
		t.Fatalf("in-flight workers after Close = %d, want 0", cur)
	}
}

func BenchmarkSchedulerIdleTick(b *testing.B) {
	for _, threadCount := range []int{200, 2000} {
		b.Run(fmt.Sprintf("%d_threads", threadCount), func(b *testing.B) {
			ctx := b.Context()
			st, err := store.Open(ctx, ":memory:")
			if err != nil {
				b.Fatalf("Open: %v", err)
			}
			defer st.Close()

			now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
			pid := domain.NewProjectID()
			completedAt := now.Add(-time.Hour)
			expiredAt := now.Add(-30 * time.Minute)
			for i := range threadCount {
				ptID := domain.ProviderThreadID(fmt.Sprintf("pt_bench_%04d", i))
				proj := domain.ThreadProjection{
					Thread: domain.AppThread{
						ID:                     domain.ThreadID(fmt.Sprintf("thr_bench_%04d", i)),
						ProjectID:              pid,
						Title:                  fmt.Sprintf("Historical thread %d", i),
						ActiveProviderThreadID: &ptID,
						CreatedAt:              now.Add(-2 * time.Hour),
					},
					Runs: []domain.Run{{
						ID:          domain.RunID(fmt.Sprintf("run_bench_%04d", i)),
						Ordinal:     1,
						Status:      domain.RunStatusCompleted,
						CompletedAt: &completedAt,
					}},
					ProviderThreads: []domain.ProviderThread{{
						ID: ptID,
						ContextUsage: &domain.TokenUsage{
							UsedTokens:           120_000,
							PromptCacheExpiresAt: &expiredAt,
							UpdatedAt:            completedAt,
						},
					}},
					UpdatedAt: completedAt,
				}
				if err := st.Projections().Upsert(ctx, proj, 1); err != nil {
					b.Fatalf("Upsert %d: %v", i, err)
				}
			}

			sched := New(st, nil, nil, WithUsageLimitRetry(true), WithIdleCompaction(compactable))
			sched.clock = func() time.Time { return now }

			after := now.Add(-time.Second).UTC()
			before := now.Add(idleCompactionLead + time.Second).UTC()
			candidates, err := st.Projections().ListShells(ctx, store.ThreadListFilter{
				UsageLimitRetryCandidates: true,
				PromptCacheCandidates:     true,
				PromptCacheAfter:          &after,
				PromptCacheBefore:         &before,
			})
			if err != nil {
				b.Fatalf("ListShells filtered: %v", err)
			}

			b.ResetTimer()
			for b.Loop() {
				sched.tick(ctx)
			}
			b.ReportMetric(float64(len(candidates)), "candidate-rows/tick")
		})
	}
}

func BenchmarkCompactIdleShellsIneligible(b *testing.B) {
	for _, threadCount := range []int{10, 50} {
		b.Run(fmt.Sprintf("%d_ineligible_threads", threadCount), func(b *testing.B) {
			ctx := b.Context()
			st, err := store.Open(ctx, ":memory:")
			if err != nil {
				b.Fatalf("Open: %v", err)
			}
			defer st.Close()

			now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
			pid := domain.NewProjectID()
			completedAt := now.Add(-10 * time.Minute)
			expiresAt := now.Add(time.Minute)
			payload := strings.Repeat("context transcript payload ", 200)
			for i := range threadCount {
				ptID := domain.ProviderThreadID(fmt.Sprintf("pt_idle_%04d", i))
				msgID := domain.MessageID(fmt.Sprintf("msg_idle_%04d", i))
				runID := domain.RunID(fmt.Sprintf("run_idle_%04d", i))
				proj := domain.ThreadProjection{
					Thread: domain.AppThread{
						ID:                     domain.ThreadID(fmt.Sprintf("thr_idle_%04d", i)),
						ProjectID:              pid,
						Title:                  fmt.Sprintf("Ineligible idle thread %d", i),
						ProviderInstanceID:     "mock",
						ActiveProviderThreadID: &ptID,
						CreatedAt:              now.Add(-time.Hour),
					},
					Runs: []domain.Run{{
						ID:                 runID,
						Ordinal:            1,
						Status:             domain.RunStatusCompleted,
						ProviderInstanceID: "mock",
						ProviderThreadID:   &ptID,
						UserMessageID:      msgID,
						StartedAt:          &completedAt,
						CompletedAt:        &completedAt,
					}},
					Messages: []domain.ConversationMessage{{
						ID:             msgID,
						Role:           domain.MessageRoleUser,
						Text:           payload,
						CreationSource: domain.CreationSourceTUI,
					}},
					ProviderThreads: []domain.ProviderThread{{
						ID: ptID,
						ContextUsage: &domain.TokenUsage{
							UsedTokens:           10_000,
							PromptCacheExpiresAt: &expiresAt,
							UpdatedAt:            completedAt,
						},
					}},
					UpdatedAt: completedAt,
				}
				if err := st.Projections().Upsert(ctx, proj, 1); err != nil {
					b.Fatalf("Upsert %d: %v", i, err)
				}
			}

			sched := New(st, nil, nil, WithIdleCompaction(compactable))
			sched.clock = func() time.Time { return now }

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				sched.tick(ctx)
			}
		})
	}
}

func TestScheduledTaskGateScript(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell gate script tests require POSIX sh")
	}

	t.Run("exit 0 dispatches in project root", func(t *testing.T) {
		t.Parallel()
		marker := filepath.Join(t.TempDir(), "gate-cwd.txt")
		h, sched, task, _ := dueTaskHarness(t, domain.ScheduledTask{
			Prompt:      "Run when ready",
			GateScript:  fmt.Sprintf(`pwd > %q && exit 0`, marker),
			RuntimeMode: domain.RuntimeModeFullAccess,
			Schedule:    domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeInterval, EveryMs: 60_000},
		})
		sched.tick(t.Context())
		if threads := liveThreads(t, h); len(threads) != 1 {
			t.Fatalf("expected 1 thread after passing gate, got %d", len(threads))
		}
		stored, ok, err := h.Store.ScheduledTasks().Get(t.Context(), task.ID)
		if err != nil || !ok {
			t.Fatalf("Get: ok=%v err=%v", ok, err)
		}
		if stored.LastRunStatus != domain.ScheduledTaskStatusSucceeded || stored.PendingCommandID != "" {
			t.Fatalf("expected succeeded with cleared pending command, got status=%s pending=%q err=%q", stored.LastRunStatus, stored.PendingCommandID, stored.LastRunError)
		}
		rawCwd, err := os.ReadFile(marker)
		if err != nil {
			t.Fatalf("read gate cwd marker: %v", err)
		}
		gotDir, _ := filepath.EvalSymlinks(strings.TrimSpace(string(rawCwd)))
		wantDir, _ := filepath.EvalSymlinks(h.Project.WorkspaceRoot)
		if gotDir != wantDir {
			t.Fatalf("gate cwd = %q, want project workspace %q", gotDir, wantDir)
		}
	})

	t.Run("bound thread worktree is preferred working directory", func(t *testing.T) {
		t.Parallel()
		worktreeDir := t.TempDir()
		marker := filepath.Join(t.TempDir(), "wt-cwd.txt")
		h := testkit.NewScenarioHarness(t, testkit.WithDisableCheckpoints(true))
		bound := h.CreateThread("Bound worktree")
		proj, found, err := h.Store.Projections().Get(t.Context(), bound.Thread.ID)
		if err != nil || !found {
			t.Fatalf("Get projection: found=%v err=%v", found, err)
		}
		proj.Thread.WorktreePath = worktreeDir
		if err := h.Store.Projections().Upsert(t.Context(), proj, 1); err != nil {
			t.Fatalf("Upsert projection: %v", err)
		}
		sched := New(h.Store, &h.Engine.Threads, &h.Engine.Runs)
		savedAt := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		sched.clock = func() time.Time { return savedAt }
		task, err := sched.SaveTask(t.Context(), domain.ScheduledTask{
			ProjectID:     h.Project.ID,
			BoundThreadID: &bound.Thread.ID,
			Prompt:        "Check worktree",
			GateScript:    fmt.Sprintf(`pwd > %q && exit 0`, marker),
			RuntimeMode:   domain.RuntimeModeFullAccess,
			Enabled:       true,
			Schedule:      domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeInterval, EveryMs: 60_000},
		})
		if err != nil {
			t.Fatalf("SaveTask: %v", err)
		}
		sched.clock = func() time.Time { return savedAt.Add(time.Hour) }
		sched.tick(t.Context())
		stored, _, err := h.Store.ScheduledTasks().Get(t.Context(), task.ID)
		if err != nil || stored.LastRunStatus != domain.ScheduledTaskStatusSucceeded {
			t.Fatalf("expected succeeded bound run, got %+v err=%v", stored, err)
		}
		rawCwd, err := os.ReadFile(marker)
		if err != nil {
			t.Fatalf("read worktree cwd marker: %v", err)
		}
		gotDir, _ := filepath.EvalSymlinks(strings.TrimSpace(string(rawCwd)))
		wantDir, _ := filepath.EvalSymlinks(worktreeDir)
		if gotDir != wantDir {
			t.Fatalf("gate cwd = %q, want bound thread worktree %q", gotDir, wantDir)
		}
	})

	t.Run("non-zero exit skips recurring task and advances next run", func(t *testing.T) {
		t.Parallel()
		h, sched, task, due := dueTaskHarness(t, domain.ScheduledTask{
			Prompt:      "Should not dispatch",
			GateScript:  `echo "nothing new" >&2; exit 3`,
			RuntimeMode: domain.RuntimeModeFullAccess,
			Schedule:    domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeInterval, EveryMs: 60_000},
		})
		sched.tick(t.Context())
		if threads := liveThreads(t, h); len(threads) != 0 {
			t.Fatalf("expected 0 threads when gate fails, got %d", len(threads))
		}
		stored, ok, err := h.Store.ScheduledTasks().Get(t.Context(), task.ID)
		if err != nil || !ok {
			t.Fatalf("Get: ok=%v err=%v", ok, err)
		}
		if stored.LastRunStatus != domain.ScheduledTaskStatusSkipped {
			t.Fatalf("lastRunStatus = %q, want %q", stored.LastRunStatus, domain.ScheduledTaskStatusSkipped)
		}
		if !strings.Contains(stored.LastRunError, "code 3") || !strings.Contains(stored.LastRunError, "nothing new") {
			t.Fatalf("lastRunError = %q, want exit code 3 and stderr snippet", stored.LastRunError)
		}
		if stored.PendingCommandID != "" || stored.PendingMessageID != "" || stored.ActiveCommandID != "" {
			t.Fatalf("expected pending fields cleared, got pending=%q msg=%q active=%q", stored.PendingCommandID, stored.PendingMessageID, stored.ActiveCommandID)
		}
		if !stored.Enabled || stored.NextRunAt == nil || !stored.NextRunAt.After(due) {
			t.Fatalf("expected recurring task enabled with NextRunAt after %v, got enabled=%v next=%v", due, stored.Enabled, stored.NextRunAt)
		}
	})

	t.Run("non-zero exit disables one-shot task without creating thread", func(t *testing.T) {
		t.Parallel()
		runAt := time.Date(2026, 12, 1, 12, 30, 0, 0, time.UTC)
		h, sched, task, _ := dueTaskHarness(t, domain.ScheduledTask{
			Prompt:      "One-shot gated",
			GateScript:  "exit 1",
			RuntimeMode: domain.RuntimeModeFullAccess,
			Schedule:    domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeOnce, RunAt: &runAt},
		})
		sched.tick(t.Context())
		if threads := liveThreads(t, h); len(threads) != 0 {
			t.Fatalf("expected 0 threads for skipped one-shot task, got %d", len(threads))
		}
		stored, _, err := h.Store.ScheduledTasks().Get(t.Context(), task.ID)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if stored.Enabled || stored.NextRunAt != nil || stored.LastRunStatus != domain.ScheduledTaskStatusSkipped || stored.PendingCommandID != "" {
			t.Fatalf("expected disabled skipped one-shot task, got %+v", stored)
		}
	})

	t.Run("timeout skips dispatch and kills process group", func(t *testing.T) {
		t.Parallel()
		pidFile := filepath.Join(t.TempDir(), "child.pid")
		h, sched, task, _ := dueTaskHarness(t, domain.ScheduledTask{
			Prompt:      "Should time out in gate",
			GateScript:  fmt.Sprintf(`sleep 30 & echo $! > %q; wait`, pidFile),
			RuntimeMode: domain.RuntimeModeFullAccess,
			Schedule:    domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeInterval, EveryMs: 60_000},
		})
		sched.gateTimeout = 150 * time.Millisecond
		sched.tick(t.Context())
		if threads := liveThreads(t, h); len(threads) != 0 {
			t.Fatalf("expected 0 threads after gate timeout, got %d", len(threads))
		}
		stored, _, err := h.Store.ScheduledTasks().Get(t.Context(), task.ID)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if stored.LastRunStatus != domain.ScheduledTaskStatusSkipped || !strings.Contains(stored.LastRunError, "timed out") || stored.PendingCommandID != "" {
			t.Fatalf("expected skipped timeout result, got status=%s err=%q pending=%q", stored.LastRunStatus, stored.LastRunError, stored.PendingCommandID)
		}
		if rawPID, err := os.ReadFile(pidFile); err == nil {
			pid := strings.TrimSpace(string(rawPID))
			if pid != "" {
				deadline := time.Now().Add(2 * time.Second)
				for time.Now().Before(deadline) {
					if exec.Command("kill", "-0", pid).Run() != nil {
						return
					}
					time.Sleep(25 * time.Millisecond)
				}
				t.Fatalf("gate child process %s survived timeout cleanup", pid)
			}
		}
	})

	t.Run("empty or whitespace gate bypasses check and dispatches", func(t *testing.T) {
		t.Parallel()
		h, sched, task, _ := dueTaskHarness(t, domain.ScheduledTask{
			Prompt:     "Ungated task",
			GateScript: "   \t  ",
			Schedule:   domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeInterval, EveryMs: 60_000},
		})
		sched.tick(t.Context())
		if threads := liveThreads(t, h); len(threads) != 1 {
			t.Fatalf("expected 1 thread when gate is whitespace-only, got %d", len(threads))
		}
		stored, _, err := h.Store.ScheduledTasks().Get(t.Context(), task.ID)
		if err != nil || stored.LastRunStatus != domain.ScheduledTaskStatusSucceeded {
			t.Fatalf("expected succeeded run, got %+v err=%v", stored, err)
		}
	})

	t.Run("refuses non-full-access and plan-mode tasks without running shell", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name        string
			runtime     domain.RuntimeMode
			interaction domain.InteractionMode
		}{
			{name: "empty runtime mode", runtime: "", interaction: domain.InteractionModeDefault},
			{name: "approval-required", runtime: domain.RuntimeModeApprovalRequired, interaction: domain.InteractionModeDefault},
			{name: "auto", runtime: domain.RuntimeModeAuto, interaction: domain.InteractionModeDefault},
			{name: "auto-accept-edits", runtime: domain.RuntimeModeAutoAcceptEdits, interaction: domain.InteractionModeDefault},
			{name: "full-access plan mode", runtime: domain.RuntimeModeFullAccess, interaction: domain.InteractionModePlan},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				canary := filepath.Join(t.TempDir(), "canary.txt")
				h, sched, task, _ := dueTaskHarness(t, domain.ScheduledTask{
					Prompt:          "Should never run gate",
					GateScript:      fmt.Sprintf(`printf executed > %q && exit 0`, canary),
					RuntimeMode:     tc.runtime,
					InteractionMode: tc.interaction,
					Schedule:        domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeInterval, EveryMs: 60_000},
				})
				sched.tick(t.Context())
				if _, err := os.Stat(canary); !os.IsNotExist(err) {
					t.Fatalf("expected canary %q not to exist after tick, stat err=%v", canary, err)
				}
				if threads := liveThreads(t, h); len(threads) != 0 {
					t.Fatalf("expected 0 threads after refused gate, got %d", len(threads))
				}
				stored, ok, err := h.Store.ScheduledTasks().Get(t.Context(), task.ID)
				if err != nil || !ok {
					t.Fatalf("Get: ok=%v err=%v", ok, err)
				}
				if stored.LastRunStatus != domain.ScheduledTaskStatusSkipped || !strings.Contains(stored.LastRunError, "full-access") {
					t.Fatalf("expected skipped full-access refusal, got status=%s err=%q", stored.LastRunStatus, stored.LastRunError)
				}

				ran, err := sched.RunNow(t.Context(), task.ID, allowAny)
				if err != nil {
					t.Fatalf("RunNow: %v", err)
				}
				if _, err := os.Stat(canary); !os.IsNotExist(err) {
					t.Fatalf("expected canary %q not to exist after RunNow, stat err=%v", canary, err)
				}
				if ran.LastRunStatus != domain.ScheduledTaskStatusSkipped || !strings.Contains(ran.LastRunError, "full-access") {
					t.Fatalf("expected RunNow skipped full-access refusal, got status=%s err=%q", ran.LastRunStatus, ran.LastRunError)
				}
			})
		}
	})
}

func TestFailedIdleCompactionRecordsSingleWarningNotice(t *testing.T) {
	t.Parallel()
	expiresAt := time.Now().UTC().Add(time.Hour)
	h, threadID := idleThread(t, domain.TokenUsage{UsedTokens: 150_000, PromptCacheExpiresAt: &expiresAt})

	proj, ok, err := h.Engine.Threads.GetThreadProjection(t.Context(), threadID)
	if err != nil || !ok {
		t.Fatalf("GetThreadProjection failed: ok=%v err=%v", ok, err)
	}
	run := proj.Runs[0]
	run.ModelSelection = domain.ModelSelection{InstanceID: "unregistered-provider"}

	s := schedulerAt(h, expiresAt.Add(-time.Minute), WithIdleCompaction(compactable))
	if s.dispatchCompaction(t.Context(), threadID, run) {
		t.Fatal("expected dispatchCompaction to fail for unregistered provider")
	}
	if s.dispatchCompaction(t.Context(), threadID, run) {
		t.Fatal("expected second dispatchCompaction to fail for unregistered provider")
	}

	after, ok, err := h.Engine.Threads.GetThreadProjection(t.Context(), threadID)
	if err != nil || !ok {
		t.Fatalf("GetThreadProjection after failed compaction: ok=%v err=%v", ok, err)
	}
	notices := 0
	for _, item := range after.TurnItems {
		if item.Type == domain.TurnItemSystemNotice &&
			item.NoticeLevel == "warning" &&
			strings.Contains(item.Text, "Automatic idle compaction failed") {
			notices++
		}
	}
	if notices != 1 {
		t.Fatalf("expected 1 deduplicated idle compaction failure notice, got %d (items=%+v)", notices, after.TurnItems)
	}
}

func TestUsageLimitedRunFailsOverImmediatelyWhenFallbackVerified(t *testing.T) {
	t.Parallel()
	primaryMock := mock.New(mock.WithInstanceID("mock"))
	fallbackMock := mock.New(mock.WithInstanceID("fallback"))
	fallbackMock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"resumed on fallback"}})

	h := testkit.NewScenarioHarness(t,
		testkit.WithDisableCheckpoints(true),
		testkit.WithAdapters(primaryMock, fallbackMock),
	)
	resetAt := time.Now().UTC().Add(time.Hour)
	primaryMock.EnqueueScript(mock.TurnScript{FailWith: usageLimitFailure(resetAt)})

	proj, err := h.Engine.Threads.CreateThread(t.Context(), orchestrator.CreateThreadInput{
		CommandID:       domain.NewCommandID(),
		ProjectID:       h.Project.ID,
		Title:           "Failover usage-limited thread",
		ModelSelection:  domain.ModelSelection{InstanceID: primaryMock.InstanceID(), Model: "mock-model-1"},
		RuntimeMode:     usageLimitedCeiling.RuntimeMode,
		InteractionMode: usageLimitedCeiling.InteractionMode,
		InitialMessage:  &domain.InitialMessageInput{Text: "start", OutputSchema: usageLimitedSchema},
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	threadID := proj.Thread.ID
	h.WaitFor(threadID, "initial usage-limit failure", func(p domain.ThreadProjection) bool {
		return len(p.Runs) == 1 && p.Runs[0].Status == domain.RunStatusFailed
	})

	unavailable := schedulerAt(h, resetAt.Add(-30*time.Minute),
		WithUsageLimitRetry(true),
		WithUsageLimitFailover(func(context.Context, domain.ProjectID, domain.ModelSelection, time.Time) (domain.ModelSelection, string, bool) {
			return domain.ModelSelection{}, "", false
		}),
	)
	unavailable.tick(t.Context())
	if runs := runCount(t, h, threadID); runs != 1 {
		t.Fatalf("dispatched before reset when fallback was unavailable: %d runs", runs)
	}

	failoverNotice := "Model mock/mock-model-1 is usage limit reached; fell back to fallback/mock-model-2."
	withFallback := schedulerAt(h, resetAt.Add(-29*time.Minute),
		WithUsageLimitRetry(true),
		WithUsageLimitFailover(func(_ context.Context, _ domain.ProjectID, primary domain.ModelSelection, _ time.Time) (domain.ModelSelection, string, bool) {
			if primary.InstanceID != primaryMock.InstanceID() {
				return domain.ModelSelection{}, "", false
			}
			return domain.ModelSelection{InstanceID: "fallback", Model: "mock-model-2"}, failoverNotice, true
		}),
	)
	withFallback.tick(t.Context())

	after := h.WaitFor(threadID, "fallback continuation completed", func(p domain.ThreadProjection) bool {
		return len(p.Runs) == 2 && p.Runs[1].Status == domain.RunStatusCompleted
	})
	if after.Runs[1].ModelSelection.InstanceID != "fallback" || after.Runs[1].ModelSelection.Model != "mock-model-2" {
		t.Fatalf("continuation ran on %+v, want fallback/mock-model-2", after.Runs[1].ModelSelection)
	}
	if len(fallbackMock.StartCalls()) != 1 {
		t.Fatalf("expected 1 start call on fallback adapter, got %d", len(fallbackMock.StartCalls()))
	}
	hasNotice := slices.ContainsFunc(after.TurnItems, func(item domain.TurnItem) bool {
		return item.Type == domain.TurnItemSystemNotice && item.NoticeLevel == "warning" && item.Text == failoverNotice
	})
	if !hasNotice {
		t.Fatalf("expected warning failover notice on thread, got items: %+v", after.TurnItems)
	}
}

func TestScheduledTaskDispatchRoutesThroughModelResolverAndRecordsNotice(t *testing.T) {
	t.Parallel()
	primaryMock := mock.New(mock.WithInstanceID("mock"))
	fallbackMock := mock.New(mock.WithInstanceID("fallback"))
	h := testkit.NewScenarioHarness(t,
		testkit.WithDisableCheckpoints(true),
		testkit.WithAdapters(primaryMock, fallbackMock),
	)
	now := time.Now().UTC()
	noticeText := "Model mock/mock-model-1 is usage limit reached; fell back to fallback/mock-model-2."
	s := schedulerAt(h, now,
		WithModelResolver(func(_ context.Context, _ domain.ProjectID, _ domain.ModelSelection) (domain.ModelSelection, string, error) {
			return domain.ModelSelection{InstanceID: "fallback", Model: "mock-model-2"}, noticeText, nil
		}),
	)
	task := domain.ScheduledTask{
		ID:              domain.NewScheduledTaskID(),
		ProjectID:       h.Project.ID,
		Title:           "Scheduled failover task",
		Prompt:          "check status",
		ModelSelection:  domain.ModelSelection{InstanceID: primaryMock.InstanceID(), Model: "mock-model-1"},
		RuntimeMode:     domain.RuntimeModeFullAccess,
		InteractionMode: domain.InteractionModeDefault,
		Schedule:        domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeInterval, EveryMs: 3600000},
		Enabled:         true,
	}
	threadID, _, err := s.dispatch(t.Context(), task)
	if err != nil || threadID == nil {
		t.Fatalf("dispatch: threadID=%v err=%v", threadID, err)
	}
	proj := h.WaitFor(*threadID, "scheduled fallback run completed", func(p domain.ThreadProjection) bool {
		return len(p.Runs) == 1 && p.Runs[0].Status == domain.RunStatusCompleted
	})
	if proj.Thread.ModelSelection.InstanceID != "fallback" || proj.Thread.ModelSelection.Model != "mock-model-2" {
		t.Fatalf("scheduled task thread model = %+v, want fallback/mock-model-2", proj.Thread.ModelSelection)
	}
	hasNotice := slices.ContainsFunc(proj.TurnItems, func(item domain.TurnItem) bool {
		return item.Type == domain.TurnItemSystemNotice && item.NoticeLevel == "warning" && item.Text == noticeText
	})
	if !hasNotice {
		t.Fatalf("expected warning failover notice on scheduled task thread, got %+v", proj.TurnItems)
	}
}

type stubThreadCreator struct {
	inFlight    atomic.Int64
	maxInFlight atomic.Int64
	onCreate    func(ctx context.Context, input orchestrator.CreateThreadInput) (domain.ThreadProjection, error)
}

func (c *stubThreadCreator) CreateThread(ctx context.Context, input orchestrator.CreateThreadInput) (domain.ThreadProjection, error) {
	cur := c.inFlight.Add(1)
	for {
		prev := c.maxInFlight.Load()
		if cur <= prev || c.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer c.inFlight.Add(-1)
	if c.onCreate != nil {
		return c.onCreate(ctx, input)
	}
	return domain.ThreadProjection{
		Thread: domain.AppThread{ID: domain.NewThreadID(), ProjectID: input.ProjectID, Title: input.Title},
	}, nil
}

func waitForMatchingFiles(t testing.TB, dir, pattern string, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		matches, err := filepath.Glob(filepath.Join(dir, pattern))
		if err != nil {
			t.Fatalf("Glob(%q): %v", pattern, err)
		}
		if len(matches) >= want {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	matches, _ := filepath.Glob(filepath.Join(dir, pattern))
	t.Fatalf("timed out waiting for %d files matching %q in %s (got %d)", want, pattern, dir, len(matches))
}

func TestSlowGateScriptsDoNotStarveUngatedTasks(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell gate script tests require POSIX sh")
	}

	ctx := t.Context()
	h := testkit.NewScenarioHarness(t, testkit.WithDisableCheckpoints(true))
	gateDir := t.TempDir()
	releaseFile := filepath.Join(gateDir, "release")

	ungatedDispatched := make(chan struct{}, 1)
	creator := &stubThreadCreator{
		onCreate: func(ctx context.Context, input orchestrator.CreateThreadInput) (domain.ThreadProjection, error) {
			if input.Title == "Ungated fast task" {
				select {
				case ungatedDispatched <- struct{}{}:
				default:
				}
			}
			return h.Engine.Threads.CreateThread(ctx, input)
		},
	}

	sched := New(h.Store, creator, &h.Engine.Runs)
	baseTime := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	gateDue := baseTime.Add(time.Minute)
	ungatedDue := baseTime.Add(2 * time.Minute)
	sched.clock = func() time.Time { return baseTime }

	for i := range maxConcurrentTasks {
		startedFile := filepath.Join(gateDir, fmt.Sprintf("started-%d", i))
		if _, err := sched.SaveTask(ctx, domain.ScheduledTask{
			ProjectID:   h.Project.ID,
			Title:       fmt.Sprintf("Slow gated %d", i),
			Prompt:      "gated",
			GateScript:  fmt.Sprintf("touch %q && while [ ! -f %q ]; do sleep 0.02; done && exit 1", startedFile, releaseFile),
			RuntimeMode: domain.RuntimeModeFullAccess,
			Enabled:     true,
			Schedule:    domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeOnce, RunAt: &gateDue},
		}); err != nil {
			t.Fatalf("SaveTask gated %d: %v", i, err)
		}
	}
	if _, err := sched.SaveTask(ctx, domain.ScheduledTask{
		ProjectID: h.Project.ID,
		Title:     "Ungated fast task",
		Prompt:    "run immediately",
		Enabled:   true,
		Schedule:  domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeOnce, RunAt: &ungatedDue},
	}); err != nil {
		t.Fatalf("SaveTask ungated: %v", err)
	}

	sched.clock = func() time.Time { return ungatedDue.Add(time.Second) }
	sched.Start(ctx)
	defer func() {
		_ = os.WriteFile(releaseFile, []byte("go"), 0o600)
		sched.Close()
	}()

	waitForMatchingFiles(t, gateDir, "started-*", maxConcurrentTasks, 3*time.Second)

	select {
	case <-ungatedDispatched:
	case <-time.After(2 * time.Second):
		t.Fatal("ungated task was starved while slow gate scripts were running")
	}

	if _, err := os.Stat(releaseFile); !os.IsNotExist(err) {
		t.Fatalf("expected gate scripts to still be blocked when ungated task dispatched")
	}
}

func TestGatedTaskBurstBoundsConcurrencyAndWakesDeferred(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell gate script tests require POSIX sh")
	}

	ctx := t.Context()
	h := testkit.NewScenarioHarness(t, testkit.WithDisableCheckpoints(true))
	gateDir := t.TempDir()
	releaseFile := filepath.Join(gateDir, "release")

	totalTasks := maxConcurrentGates + 4
	dispatched := make(chan struct{}, totalTasks)
	creator := &stubThreadCreator{
		onCreate: func(ctx context.Context, input orchestrator.CreateThreadInput) (domain.ThreadProjection, error) {
			time.Sleep(15 * time.Millisecond)
			proj, err := h.Engine.Threads.CreateThread(ctx, input)
			if err == nil {
				dispatched <- struct{}{}
			}
			return proj, err
		},
	}

	sched := New(h.Store, creator, &h.Engine.Runs)
	baseTime := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	dueAt := baseTime.Add(time.Minute)
	sched.clock = func() time.Time { return baseTime }

	for i := range totalTasks {
		startedFile := filepath.Join(gateDir, fmt.Sprintf("started-%02d", i))
		if _, err := sched.SaveTask(ctx, domain.ScheduledTask{
			ProjectID:   h.Project.ID,
			Title:       fmt.Sprintf("Burst gated %d", i),
			Prompt:      "run",
			GateScript:  fmt.Sprintf("touch %q && while [ ! -f %q ]; do sleep 0.02; done && exit 0", startedFile, releaseFile),
			RuntimeMode: domain.RuntimeModeFullAccess,
			Enabled:     true,
			Schedule:    domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeOnce, RunAt: &dueAt},
		}); err != nil {
			t.Fatalf("SaveTask %d: %v", i, err)
		}
	}

	sched.clock = func() time.Time { return dueAt.Add(time.Second) }
	sched.Start(ctx)
	defer func() {
		_ = os.WriteFile(releaseFile, []byte("go"), 0o600)
		sched.Close()
	}()

	waitForMatchingFiles(t, gateDir, "started-*", maxConcurrentGates, 3*time.Second)
	time.Sleep(150 * time.Millisecond)

	matches, err := filepath.Glob(filepath.Join(gateDir, "started-*"))
	if err != nil {
		t.Fatalf("Glob: %v", err)
	}
	if len(matches) != maxConcurrentGates {
		t.Fatalf("concurrent gate subprocesses = %d, want %d", len(matches), maxConcurrentGates)
	}

	releaseAt := time.Now()
	if err := os.WriteFile(releaseFile, []byte("go"), 0o600); err != nil {
		t.Fatalf("write release file: %v", err)
	}

	for i := range totalTasks {
		select {
		case <-dispatched:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for deferred gated task %d/%d to dispatch", i+1, totalTasks)
		}
	}
	if elapsed := time.Since(releaseAt); elapsed >= tickInterval {
		t.Fatalf("deferred gated tasks took %s (expected wake before %s tick interval)", elapsed, tickInterval)
	}
	if maxSeen := creator.maxInFlight.Load(); maxSeen > maxConcurrentTasks {
		t.Fatalf("max concurrent dispatches = %d, want <= %d", maxSeen, maxConcurrentTasks)
	}
}

func TestCloseCancelsGatePassedTaskWaitingForTaskSem(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell gate script tests require POSIX sh")
	}

	ctx := t.Context()
	h := testkit.NewScenarioHarness(t, testkit.WithDisableCheckpoints(true))
	creator := &boundedConcurrencyCreator{
		ThreadCreator: &h.Engine.Threads,
		started:       make(chan struct{}, maxConcurrentTasks+4),
		release:       make(chan struct{}),
	}

	sched := New(h.Store, creator, &h.Engine.Runs)
	baseTime := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	dueAt := baseTime.Add(time.Minute)
	sched.clock = func() time.Time { return baseTime }

	for i := range maxConcurrentTasks {
		if _, err := sched.SaveTask(ctx, domain.ScheduledTask{
			ProjectID: h.Project.ID,
			Title:     fmt.Sprintf("Blocker %d", i),
			Prompt:    "block taskSem",
			Enabled:   true,
			Schedule:  domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeOnce, RunAt: &dueAt},
		}); err != nil {
			t.Fatalf("SaveTask blocker %d: %v", i, err)
		}
	}

	sched.clock = func() time.Time { return dueAt.Add(time.Second) }
	sched.Start(ctx)

	for range maxConcurrentTasks {
		select {
		case <-creator.started:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for taskSem slots to fill")
		}
	}

	gateDoneFile := filepath.Join(t.TempDir(), "gate-done")
	gatedTask, err := sched.SaveTask(ctx, domain.ScheduledTask{
		ProjectID:   h.Project.ID,
		Title:       "Waiting after gate",
		Prompt:      "wait for taskSem",
		GateScript:  fmt.Sprintf("touch %q && exit 0", gateDoneFile),
		RuntimeMode: domain.RuntimeModeFullAccess,
		Enabled:     true,
		Schedule:    domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeOnce, RunAt: &dueAt},
	})
	if err != nil {
		t.Fatalf("SaveTask gated: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(gateDoneFile); err == nil {
			stored, ok, getErr := h.Store.ScheduledTasks().Get(ctx, gatedTask.ID)
			if getErr == nil && ok && stored.LastRunStatus == domain.ScheduledTaskStatusRunning {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := os.Stat(gateDoneFile); err != nil {
		t.Fatalf("gate script did not complete before Close: %v", err)
	}
	time.Sleep(30 * time.Millisecond)

	closed := make(chan struct{})
	go func() {
		sched.Close()
		close(closed)
	}()

	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		close(creator.release)
		t.Fatal("Close deadlocked while gate-passed task waited for taskSem")
	}

	stored, ok, err := h.Store.ScheduledTasks().Get(ctx, gatedTask.ID)
	if err != nil || !ok {
		t.Fatalf("Get gated task: ok=%v err=%v", ok, err)
	}
	if stored.LastRunStatus != domain.ScheduledTaskStatusFailed {
		t.Fatalf("gated task status after Close = %q, want %q (err=%q)", stored.LastRunStatus, domain.ScheduledTaskStatusFailed, stored.LastRunError)
	}
	if stored.PendingCommandID != "" || stored.ActiveCommandID != "" {
		t.Fatalf("expected pending/active command IDs cleared, got pending=%q active=%q", stored.PendingCommandID, stored.ActiveCommandID)
	}
	if !strings.Contains(stored.LastRunError, context.Canceled.Error()) {
		t.Fatalf("gated task error = %q, want cancellation error", stored.LastRunError)
	}
}

func TestUngatedTaskGainingGateReleasesTaskSemBeforeEvaluation(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell gate script tests require POSIX sh")
	}

	ctx := t.Context()
	h := testkit.NewScenarioHarness(t, testkit.WithDisableCheckpoints(true))
	gateDir := t.TempDir()
	releaseFile := filepath.Join(gateDir, "release")

	ungatedDispatched := make(chan struct{}, 1)
	creator := &stubThreadCreator{
		onCreate: func(ctx context.Context, input orchestrator.CreateThreadInput) (domain.ThreadProjection, error) {
			if input.Title == "Still ungated" {
				select {
				case ungatedDispatched <- struct{}{}:
				default:
				}
			}
			return h.Engine.Threads.CreateThread(ctx, input)
		},
	}

	sched := New(h.Store, creator, &h.Engine.Runs)
	baseTime := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	dueAt := baseTime.Add(time.Minute)
	sched.clock = func() time.Time { return baseTime }

	gatedIDs := make([]domain.ScheduledTaskID, 0, maxConcurrentTasks)
	for i := range maxConcurrentTasks {
		startedFile := filepath.Join(gateDir, fmt.Sprintf("started-%d", i))
		task, err := sched.SaveTask(ctx, domain.ScheduledTask{
			ProjectID:   h.Project.ID,
			Title:       fmt.Sprintf("Gained gate %d", i),
			Prompt:      "gated",
			GateScript:  fmt.Sprintf("touch %q && while [ ! -f %q ]; do sleep 0.02; done && exit 1", startedFile, releaseFile),
			RuntimeMode: domain.RuntimeModeFullAccess,
			Enabled:     true,
			Schedule:    domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeOnce, RunAt: &dueAt},
		})
		if err != nil {
			t.Fatalf("SaveTask %d: %v", i, err)
		}
		gatedIDs = append(gatedIDs, task.ID)
	}
	ungatedTask, err := sched.SaveTask(ctx, domain.ScheduledTask{
		ProjectID: h.Project.ID,
		Title:     "Still ungated",
		Prompt:    "run",
		Enabled:   true,
		Schedule:  domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeOnce, RunAt: &dueAt},
	})
	if err != nil {
		t.Fatalf("SaveTask ungated: %v", err)
	}

	sched.clock = func() time.Time { return dueAt.Add(time.Second) }
	defer func() {
		_ = os.WriteFile(releaseFile, []byte("go"), 0o600)
		sched.waitWorkers()
	}()

	for _, id := range gatedIDs {
		sched.dispatchTaskAsync(ctx, domain.ScheduledTask{ID: id})
	}
	waitForMatchingFiles(t, gateDir, "started-*", maxConcurrentTasks, 3*time.Second)

	sched.dispatchTaskAsync(ctx, domain.ScheduledTask{ID: ungatedTask.ID})
	select {
	case <-ungatedDispatched:
	case <-time.After(2 * time.Second):
		t.Fatal("ungated task blocked because tasks that gained a gate kept holding taskSem")
	}
}

func BenchmarkUngatedDispatchDuringSlowGates(b *testing.B) {
	if runtime.GOOS == "windows" {
		b.Skip("shell gate script benchmarks require POSIX sh")
	}

	baseTime := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	gateDue := baseTime.Add(time.Minute)
	ungatedDue := baseTime.Add(2 * time.Minute)
	pid := domain.NewProjectID()

	var totalLatency time.Duration
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		iterCtx, iterCancel := context.WithCancel(b.Context())
		st, err := store.Open(iterCtx, ":memory:")
		if err != nil {
			iterCancel()
			b.Fatalf("Open: %v", err)
		}

		ungatedDispatched := make(chan struct{}, 1)
		creator := &stubThreadCreator{
			onCreate: func(_ context.Context, input orchestrator.CreateThreadInput) (domain.ThreadProjection, error) {
				if input.Title == "Ungated benchmark task" {
					select {
					case ungatedDispatched <- struct{}{}:
					default:
					}
				}
				return domain.ThreadProjection{
					Thread: domain.AppThread{ID: domain.NewThreadID(), ProjectID: input.ProjectID, Title: input.Title},
				}, nil
			},
		}

		sched := New(st, creator, nil)
		sched.clock = func() time.Time { return baseTime }

		for g := range maxConcurrentTasks {
			if _, err := sched.SaveTask(iterCtx, domain.ScheduledTask{
				ProjectID:   pid,
				Title:       fmt.Sprintf("Slow gate %d", g),
				Prompt:      "gated",
				GateScript:  "sleep 0.25; exit 1",
				RuntimeMode: domain.RuntimeModeFullAccess,
				Enabled:     true,
				Schedule:    domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeOnce, RunAt: &gateDue},
			}); err != nil {
				iterCancel()
				_ = st.Close()
				b.Fatalf("SaveTask gate %d: %v", g, err)
			}
		}
		if _, err := sched.SaveTask(iterCtx, domain.ScheduledTask{
			ProjectID: pid,
			Title:     "Ungated benchmark task",
			Prompt:    "run",
			Enabled:   true,
			Schedule:  domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeOnce, RunAt: &ungatedDue},
		}); err != nil {
			iterCancel()
			_ = st.Close()
			b.Fatalf("SaveTask ungated: %v", err)
		}

		sched.clock = func() time.Time { return ungatedDue.Add(time.Second) }

		start := time.Now()
		b.StartTimer()
		sched.Start(iterCtx)
		select {
		case <-ungatedDispatched:
		case <-time.After(5 * time.Second):
			b.StopTimer()
			iterCancel()
			sched.Close()
			_ = st.Close()
			b.Fatal("timed out waiting for ungated benchmark task to dispatch")
		}
		elapsed := time.Since(start)
		b.StopTimer()
		totalLatency += elapsed

		iterCancel()
		sched.Close()
		_ = st.Close()
	}

	b.ReportMetric(float64(totalLatency)/float64(time.Millisecond)/float64(max(b.N, 1)), "dispatch-ms/op")
}

func TestUsageLimitFailoverThrottlingDeduplicationAndResetDispatch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	primaryMock := mock.New(mock.WithInstanceID("mock"))
	h := testkit.NewScenarioHarness(t,
		testkit.WithDisableCheckpoints(true),
		testkit.WithAdapters(primaryMock),
	)

	resetAt := time.Now().UTC().Add(time.Hour)
	createWaitingThread := func(title string) domain.ThreadID {
		t.Helper()
		primaryMock.EnqueueScript(mock.TurnScript{FailWith: usageLimitFailure(resetAt)})
		proj, err := h.Engine.Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
			CommandID:       domain.NewCommandID(),
			ProjectID:       h.Project.ID,
			Title:           title,
			ModelSelection:  domain.ModelSelection{InstanceID: primaryMock.InstanceID(), Model: "mock-model-1"},
			RuntimeMode:     usageLimitedCeiling.RuntimeMode,
			InteractionMode: usageLimitedCeiling.InteractionMode,
			InitialMessage:  &domain.InitialMessageInput{Text: "start"},
		})
		if err != nil {
			t.Fatalf("CreateThread (%s): %v", title, err)
		}
		h.WaitFor(proj.Thread.ID, "usage-limit failure", func(p domain.ThreadProjection) bool {
			return len(p.Runs) == 1 && p.Runs[0].Status == domain.RunStatusFailed
		})
		return proj.Thread.ID
	}

	threadA := createWaitingThread("Waiting thread A")
	threadB := createWaitingThread("Waiting thread B")

	var failoverCalls atomic.Int32
	now := resetAt.Add(-30 * time.Minute)
	sched := New(h.Store, &h.Engine.Threads, &h.Engine.Runs,
		WithUsageLimitRetry(true),
		WithUsageLimitFailover(func(context.Context, domain.ProjectID, domain.ModelSelection, time.Time) (domain.ModelSelection, string, bool) {
			failoverCalls.Add(1)
			return domain.ModelSelection{}, "", false
		}),
	)
	sched.clock = func() time.Time { return now }

	sched.tick(ctx)
	if got := failoverCalls.Load(); got != 1 {
		t.Fatalf("initial tick deduplicated usageLimitFailover calls = %d, want 1", got)
	}

	for step := 1; step <= 5; step++ {
		now = now.Add(5 * time.Second)
		sched.tick(ctx)
	}
	if got := failoverCalls.Load(); got != 1 {
		t.Fatalf("during cooldown usageLimitFailover calls = %d, want 1", got)
	}

	now = now.Add(usageLimitFailoverCooldown)
	sched.tick(ctx)
	if got := failoverCalls.Load(); got != 2 {
		t.Fatalf("after cooldown usageLimitFailover calls = %d, want 2", got)
	}

	sched.InvalidateUsageLimitFailoverCache()
	now = now.Add(5 * time.Second)
	sched.tick(ctx)
	if got := failoverCalls.Load(); got != 3 {
		t.Fatalf("after explicit invalidation failover calls = %d, want 3", got)
	}

	if err := h.Store.Usage().UpsertProviderQuota(ctx, domain.RateLimitSnapshot{
		ProviderInstanceID: primaryMock.InstanceID(),
		Driver:             domain.DriverMock,
		Status:             "allowed",
		UpdatedAt:          now,
	}); err != nil {
		t.Fatalf("UpsertProviderQuota: %v", err)
	}
	now = now.Add(5 * time.Second)
	sched.tick(ctx)
	if got := failoverCalls.Load(); got != 4 {
		t.Fatalf("after quota update failover calls = %d, want 4", got)
	}

	updatedProj := h.Project
	updatedProj.UpdatedAt = now
	if err := h.Store.Projects().Upsert(ctx, updatedProj); err != nil {
		t.Fatalf("Projects().Upsert: %v", err)
	}
	now = now.Add(5 * time.Second)
	sched.tick(ctx)
	if got := failoverCalls.Load(); got != 5 {
		t.Fatalf("after project update failover calls = %d, want 5", got)
	}

	now = resetAt
	sched.tick(ctx)
	for _, tid := range []domain.ThreadID{threadA, threadB} {
		h.WaitFor(tid, "immediate retry at resetAt", func(p domain.ThreadProjection) bool {
			return len(p.Runs) == 2 && p.Runs[1].Status == domain.RunStatusCompleted
		})
	}
	if got := failoverCalls.Load(); got != 5 {
		t.Fatalf("reaching resetAt should not call usageLimitFailover again, got %d calls", got)
	}
}

func TestIdleCompactionSkipsUnchangedIneligibleThreadsAcrossTicks(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	expiresAt := time.Now().UTC().Add(time.Hour)
	h, threadID := idleThread(t, domain.TokenUsage{UsedTokens: 10_000, PromptCacheExpiresAt: &expiresAt})

	now := expiresAt.Add(-time.Minute)
	sched := New(h.Store, &h.Engine.Threads, &h.Engine.Runs, WithIdleCompaction(compactable))
	sched.clock = func() time.Time { return now }

	sched.tick(ctx)
	if runs := runCount(t, h, threadID); runs != 1 {
		t.Fatalf("ineligible thread compacted on initial tick: %d runs", runs)
	}

	proj, found, err := h.Store.Projections().Get(ctx, threadID)
	if err != nil || !found {
		t.Fatalf("Get projection: found=%v err=%v", found, err)
	}
	proj.ProviderThreads[0].ContextUsage.UsedTokens = 200_000
	raw, err := json.Marshal(proj)
	if err != nil {
		t.Fatalf("marshal projection: %v", err)
	}
	if _, err := h.Store.DB().ExecContext(ctx, "UPDATE thread_projections SET projection_json = ? WHERE thread_id = ?", string(raw), string(threadID)); err != nil {
		t.Fatalf("update projection_json: %v", err)
	}

	for range 5 {
		now = now.Add(tickInterval)
		sched.tick(ctx)
	}
	if runs := runCount(t, h, threadID); runs != 1 {
		t.Fatalf("unchanged ineligible thread was reloaded from SQLite and compacted: %d runs", runs)
	}

	t.Run("non-canceled dispatch failure caches skip until updatedAt changes", func(t *testing.T) {
		t.Parallel()
		failExpiresAt := time.Now().UTC().Add(time.Hour)
		fh, failThreadID := idleThread(t, domain.TokenUsage{UsedTokens: 150_000, PromptCacheExpiresAt: &failExpiresAt})
		fproj, found, err := fh.Store.Projections().Get(ctx, failThreadID)
		if err != nil || !found {
			t.Fatalf("Get projection: found=%v err=%v", found, err)
		}
		validModel := fproj.Runs[0].ModelSelection
		fproj.Runs[0].ModelSelection = domain.ModelSelection{InstanceID: "unregistered-provider"}
		if err := fh.Store.Projections().Upsert(ctx, fproj, 1); err != nil {
			t.Fatalf("Upsert invalid model projection: %v", err)
		}

		fnow := failExpiresAt.Add(-time.Minute)
		fsched := New(fh.Store, &fh.Engine.Threads, &fh.Engine.Runs, WithIdleCompaction(compactable))
		fsched.clock = func() time.Time { return fnow }
		fsched.tick(ctx)
		fnow = fnow.Add(tickInterval)
		fsched.tick(ctx)

		afterFail, found, err := fh.Store.Projections().Get(ctx, failThreadID)
		if err != nil || !found {
			t.Fatalf("Get projection after failure: found=%v err=%v", found, err)
		}
		afterFail.Runs[0].ModelSelection = validModel
		fraw, err := json.Marshal(afterFail)
		if err != nil {
			t.Fatalf("marshal projection: %v", err)
		}
		if _, err := fh.Store.DB().ExecContext(ctx, "UPDATE thread_projections SET projection_json = ? WHERE thread_id = ?", string(fraw), string(failThreadID)); err != nil {
			t.Fatalf("update projection_json: %v", err)
		}

		for range 3 {
			fnow = fnow.Add(tickInterval)
			fsched.tick(ctx)
		}
		if runs := runCount(t, fh, failThreadID); runs != 1 {
			t.Fatalf("failed compaction spun and reloaded unchanged thread: %d runs", runs)
		}
	})
}

func TestIdleCompactionInvalidatesSkipOnThreadUpdateOrLoweredThreshold(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("thread update invalidates skip", func(t *testing.T) {
		t.Parallel()
		expiresAt := time.Now().UTC().Add(time.Hour)
		h, threadID := idleThread(t, domain.TokenUsage{UsedTokens: 10_000, PromptCacheExpiresAt: &expiresAt})

		now := expiresAt.Add(-time.Minute)
		sched := New(h.Store, &h.Engine.Threads, &h.Engine.Runs, WithIdleCompaction(compactable))
		sched.clock = func() time.Time { return now }

		sched.tick(ctx)
		if runs := runCount(t, h, threadID); runs != 1 {
			t.Fatalf("ineligible thread compacted: %d runs", runs)
		}

		h.Mock.EnqueueScript(mock.TurnScript{TokenUsage: &domain.TokenUsage{UsedTokens: 150_000, PromptCacheExpiresAt: &expiresAt}})
		if run := h.WaitForRun(threadID, *h.Send(threadID, "load more files").RunID); run.Status != domain.RunStatusCompleted {
			t.Fatalf("second run status = %s, want completed", run.Status)
		}

		now = now.Add(tickInterval)
		sched.tick(ctx)
		h.WaitFor(threadID, "compaction dispatched after thread update", func(p domain.ThreadProjection) bool {
			return len(p.Runs) == 3 && p.Runs[2].Status == domain.RunStatusCompleted
		})
	})

	t.Run("lowering AutoCompactTokens invalidates skip", func(t *testing.T) {
		t.Parallel()
		expiresAt := time.Now().UTC().Add(time.Hour)
		h, threadID := idleThread(t, domain.TokenUsage{UsedTokens: 150_000, PromptCacheExpiresAt: &expiresAt})

		var threshold atomic.Int64
		threshold.Store(200_000)
		cfg := func() config.CompactionConfig {
			return config.CompactionConfig{
				IdleMode:          config.IdleCompactionBeforeCacheExpiry,
				AutoCompactTokens: int(threshold.Load()),
				IdleLeadSeconds:   new(config.DefaultIdleLeadSeconds),
			}
		}

		now := expiresAt.Add(-time.Minute)
		sched := New(h.Store, &h.Engine.Threads, &h.Engine.Runs, WithIdleCompaction(compactable), WithIdleCompactionConfig(cfg))
		sched.clock = func() time.Time { return now }

		sched.tick(ctx)
		if runs := runCount(t, h, threadID); runs != 1 {
			t.Fatalf("compacted below threshold 200k: %d runs", runs)
		}

		threshold.Store(250_000)
		now = now.Add(tickInterval)
		sched.tick(ctx)
		if runs := runCount(t, h, threadID); runs != 1 {
			t.Fatalf("compacted after raising threshold to 250k: %d runs", runs)
		}

		threshold.Store(100_000)
		now = now.Add(tickInterval)
		sched.tick(ctx)
		h.WaitFor(threadID, "compaction dispatched after lowering AutoCompactTokens", func(p domain.ThreadProjection) bool {
			return len(p.Runs) == 2 && p.Runs[1].Status == domain.RunStatusCompleted
		})
	})
}

func TestIdleCompactionPreFiltersDisqualifiedShellsAndPrunesSkipCache(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("settled and busy shells do not call Projections().Get", func(t *testing.T) {
		t.Parallel()
		now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		expiresAt := now.Add(time.Minute)
		base := func(id domain.ThreadID) domain.ThreadShell {
			return domain.ThreadShell{
				ID:                   id,
				ProviderInstanceID:   "mock",
				PromptCacheExpiresAt: &expiresAt,
				UpdatedAt:            now.Add(-time.Minute),
			}
		}
		activeRunID := domain.RunID("run_active")
		shells := []domain.ThreadShell{
			func() domain.ThreadShell { s := base("thr_settled"); s.SettledAt = &now; return s }(),
			func() domain.ThreadShell { s := base("thr_archived"); s.ArchivedAt = &now; return s }(),
			func() domain.ThreadShell { s := base("thr_deleted"); s.DeletedAt = &now; return s }(),
			func() domain.ThreadShell { s := base("thr_active"); s.ActiveRunID = &activeRunID; return s }(),
			func() domain.ThreadShell { s := base("thr_queued"); s.QueuedRunCount = 1; return s }(),
			func() domain.ThreadShell {
				s := base("thr_pending_req")
				s.PendingRuntimeRequest = &domain.PendingRuntimeRequestSummary{ID: "req_1"}
				return s
			}(),
			func() domain.ThreadShell { s := base("thr_bg_wait"); s.ActiveBackgroundWaitCount = 1; return s }(),
			func() domain.ThreadShell { s := base("thr_running_task"); s.RunningTaskCount = 1; return s }(),
			func() domain.ThreadShell { s := base("thr_running_native"); s.RunningNativeCount = 1; return s }(),
		}

		sched := New(nil, nil, nil, WithIdleCompaction(compactable))
		sched.compactIdleShells(ctx, shells, now, sched.effectiveCompactionConfig())

		sched.mu.Lock()
		cached := len(sched.idleCompactionSkips)
		sched.mu.Unlock()
		if cached != 0 {
			t.Fatalf("disqualified shells cached %d skip entries, want 0", cached)
		}
	})

	t.Run("prunes skip entries once threads leave the compaction window", func(t *testing.T) {
		t.Parallel()
		expiresAt := time.Now().UTC().Add(time.Hour)
		h, threadID := idleThread(t, domain.TokenUsage{UsedTokens: 10_000, PromptCacheExpiresAt: &expiresAt})

		now := expiresAt.Add(-time.Minute)
		sched := New(h.Store, &h.Engine.Threads, &h.Engine.Runs, WithIdleCompaction(compactable))
		sched.clock = func() time.Time { return now }

		sched.tick(ctx)
		sched.mu.Lock()
		_, present := sched.idleCompactionSkips[threadID]
		sched.mu.Unlock()
		if !present {
			t.Fatal("expected ineligible thread to be recorded in idleCompactionSkips")
		}

		now = expiresAt.Add(time.Second)
		sched.tick(ctx)
		sched.mu.Lock()
		remaining := len(sched.idleCompactionSkips)
		sched.mu.Unlock()
		if remaining != 0 {
			t.Fatalf("expected idleCompactionSkips to be pruned after leaving window, got %d entries", remaining)
		}
	})
}
