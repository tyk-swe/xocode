package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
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

func TestSaveAndDeleteScheduledTask(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	sched := New(st, nil)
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
	deleted, err := sched.DeleteTask(ctx, saved.ID)
	if err != nil || !deleted {
		t.Fatalf("DeleteTask: deleted=%v err=%v", deleted, err)
	}
}
