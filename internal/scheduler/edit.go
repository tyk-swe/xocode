package scheduler

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
)

type Request struct {
	Target domain.WorkspaceTarget
	Action string
	ID     domain.ScheduledTaskID
	Limit  int
	Edit
}

type Edit struct {
	Title, Prompt               string
	GateScript                  *string
	Schedule                    *domain.ScheduledTaskSchedule
	Bind, Enabled, FreshSession *bool
}

type Result struct {
	Tasks          []domain.ScheduledTask   `json:"tasks,omitempty"`
	Task           *domain.ScheduledTask    `json:"task,omitempty"`
	WebhookURL     string                   `json:"webhookUrl,omitempty"`
	Deliveries     []domain.WebhookDelivery `json:"deliveries,omitempty"`
	Deleted        bool                     `json:"deleted,omitempty"`
	FallbackNotice string                   `json:"fallbackNotice,omitempty"`
}

func ParseSchedule(raw string) (domain.ScheduledTaskSchedule, error) {
	trimmed := strings.TrimSpace(raw)
	if strings.EqualFold(trimmed, "webhook") {
		return domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeWebhook}, nil
	}
	if d, err := time.ParseDuration(trimmed); err == nil {
		return domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeInterval, EveryMs: d.Milliseconds()}, nil
	}
	if at, err := time.Parse(time.RFC3339, trimmed); err == nil {
		return domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeOnce, RunAt: &at}, nil
	}
	var sched domain.ScheduledTaskSchedule
	if err := json.Unmarshal([]byte(trimmed), &sched); err != nil {
		return sched, fmt.Errorf("use an interval like 1h, RFC3339 time, webhook, or schedule JSON")
	}
	return sched, nil
}

func Prepare(ctx context.Context, project domain.Project, thread domain.AppThread, existing domain.ScheduledTask, edit Edit) (domain.ScheduledTask, error) {
	task := existing
	if task.ID == "" || edit.Bind != nil {
		bind := thread.ID != "" && thread.ProjectID == task.ProjectID
		if edit.Bind != nil {
			bind = *edit.Bind
		}
		if bind && (thread.ID == "" || thread.ProjectID != task.ProjectID) {
			return domain.ScheduledTask{}, fmt.Errorf("binding requires a thread in the scheduled project")
		}
		if bind {
			task.BoundThreadID = &thread.ID
			task.UseWorktree, task.StartFromOrigin, task.BaseBranch = false, false, ""
		} else if task.BoundThreadID != nil {
			task.BoundThreadID, task.ThreadID = nil, nil
		}
	}
	if task.BoundThreadID == nil && (task.ID == "" || edit.Bind != nil || !task.UseWorktree && task.BaseBranch == "") {
		base, remote, git, err := checkpoint.ResolveScheduledBaseBranch(ctx, project.WorkspaceRoot)
		if err != nil {
			return domain.ScheduledTask{}, err
		}
		if git && !task.UseWorktree {
			task.ThreadID = nil
		}
		task.UseWorktree, task.StartFromOrigin, task.BaseBranch = git, git && remote, base
	}
	task.Prompt = cmp.Or(strings.TrimSpace(edit.Prompt), task.Prompt)
	if task.Prompt == "" {
		return domain.ScheduledTask{}, fmt.Errorf("prompt is required")
	}
	first, _, _ := strings.Cut(task.Prompt, "\n")
	task.Title = cmp.Or(strings.TrimSpace(edit.Title), task.Title, fmt.Sprintf("%.80s", first))
	if edit.GateScript != nil {
		task.GateScript = strings.TrimSpace(*edit.GateScript)
	}
	if edit.Enabled != nil {
		task.Enabled = *edit.Enabled
	}
	if edit.FreshSession != nil {
		task.FreshSession = *edit.FreshSession
	}
	if edit.Schedule != nil {
		task.Schedule = *edit.Schedule
	}
	return task, nil
}
