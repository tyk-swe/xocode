package mcpserver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/domain"
)

func (b *toolkitBuilder) registerScheduleTools() {
	addTypedTool(b, &mcp.Tool{
		Name:        "schedule_task",
		Description: "Create or update scheduled work that runs while xocode is running, from prompt and schedule ({type:'interval',everyMs}, {type:'fixed_time',timeOfDay,weekdays?}, or {type:'once',runAt}).",
		Annotations: writeAnnotations(true),
	}, !b.scope.IsSubagent, b.handleScheduleTask)

	addTypedTool(b, &mcp.Tool{
		Name:        "list_scheduled_tasks",
		Description: "List scheduled tasks. Omit projectId for this thread's project.",
		Annotations: readOnlyAnnotations(),
	}, !b.scope.IsSubagent, b.handleListScheduledTasks)

	addTypedTool(b, &mcp.Tool{
		Name:        "delete_scheduled_task",
		Description: "Delete one scheduled task by scheduledTaskId. It stops at once. Needs a caller with at least the task's permissions.",
		Annotations: writeAnnotations(true),
	}, !b.scope.IsSubagent, b.handleDeleteScheduledTask)

	addTypedTool(b, &mcp.Tool{
		Name:        "run_scheduled_task_now",
		Description: "Run one scheduled task now. Needs a caller outside plan mode with at least the task's permissions.",
		Annotations: openWorldAnnotations(false, true),
	}, !b.scope.IsSubagent, b.handleRunScheduledTaskNow)
}

type scheduleTaskInput struct {
	ScheduledTaskID     string `json:"scheduledTaskId,omitempty"`
	ProjectID           string `json:"projectId,omitempty"`
	Prompt              string `json:"prompt,omitempty"`
	Schedule            any    `json:"schedule,omitempty"`
	Title               string `json:"title,omitempty"`
	Enabled             *bool  `json:"enabled,omitempty"`
	BindToCurrentThread *bool  `json:"bindToCurrentThread,omitempty"`
	FreshSession        *bool  `json:"freshSession,omitempty"`
	ClientRequestID     string `json:"clientRequestId,omitempty"`
}

func parseSchedule(rawAny any) (domain.ScheduledTaskSchedule, error) {
	var raw []byte
	if s, ok := rawAny.(string); ok {
		raw = []byte(s)
	} else {
		var err error
		raw, err = json.Marshal(rawAny)
		if err != nil {
			return domain.ScheduledTaskSchedule{}, failf(ErrCodeInvalidRequest, "invalid schedule: %v", err)
		}
	}
	var sched domain.ScheduledTaskSchedule
	if err := json.Unmarshal(raw, &sched); err != nil {
		return domain.ScheduledTaskSchedule{}, failf(ErrCodeInvalidRequest, "invalid schedule: %v", err)
	}
	return sched, nil
}

func (b *toolkitBuilder) handleScheduleTask(ctx context.Context, input scheduleTaskInput) (domain.ScheduledTask, error) {
	if b.backend.Scheduler == nil {
		return domain.ScheduledTask{}, fail(ErrCodeCapabilityDenied, "scheduler is unavailable")
	}
	caller, err := b.projection(ctx, b.scope.ThreadID)
	if err != nil {
		return domain.ScheduledTask{}, err
	}
	var task domain.ScheduledTask
	if input.ScheduledTaskID != "" {
		existing, ok, err := b.backend.Engine.Store().ScheduledTasks().Get(ctx, domain.ScheduledTaskID(input.ScheduledTaskID))
		if err != nil {
			return domain.ScheduledTask{}, mapOrchestratorError(err)
		}
		if !ok {
			return domain.ScheduledTask{}, failf(ErrCodeTaskNotFound, "scheduled task %q not found", input.ScheduledTaskID)
		}
		if err := b.assertCanManageTask(ctx, caller.Thread, existing); err != nil {
			return domain.ScheduledTask{}, err
		}
		task = existing
	} else {
		pid := cmp.Or(domain.ProjectID(input.ProjectID), caller.Thread.ProjectID)
		task = domain.ScheduledTask{
			ProjectID:       pid,
			Enabled:         true,
			ModelSelection:  caller.Thread.ModelSelection,
			RuntimeMode:     caller.Thread.RuntimeMode,
			InteractionMode: caller.Thread.InteractionMode,
		}
		bind := pid == caller.Thread.ProjectID
		if input.BindToCurrentThread != nil {
			bind = *input.BindToCurrentThread
		}
		if bind {
			tid := caller.Thread.ID
			task.BoundThreadID = &tid
		}
	}
	if p := strings.TrimSpace(input.Prompt); p != "" {
		task.Prompt = p
	}
	if t := strings.TrimSpace(input.Title); t != "" {
		task.Title = t
	}
	if input.Enabled != nil {
		task.Enabled = *input.Enabled
	}
	if input.FreshSession != nil {
		task.FreshSession = *input.FreshSession
	}
	if input.Schedule != nil {
		sched, err := parseSchedule(input.Schedule)
		if err != nil {
			return domain.ScheduledTask{}, err
		}
		task.Schedule = sched
	}
	if task.Prompt == "" {
		return domain.ScheduledTask{}, fail(ErrCodeInvalidRequest, "prompt is required")
	}
	saved, err := b.backend.Scheduler.SaveTask(ctx, task)
	if err != nil {
		if task.Schedule.Type == domain.ScheduleTypeWebhook {
			return domain.ScheduledTask{}, fail(ErrCodeCapabilityDenied, err.Error())
		}
		return domain.ScheduledTask{}, fail(ErrCodeInvalidRequest, err.Error())
	}
	return saved, nil
}

func (b *toolkitBuilder) assertCanManageTask(ctx context.Context, caller domain.AppThread, task domain.ScheduledTask) error {
	if err := assertModeCeiling(caller, task.RuntimeMode, task.InteractionMode); err != nil {
		return err
	}
	if task.BoundThreadID == nil {
		return nil
	}
	bound, err := b.projection(ctx, *task.BoundThreadID)
	var failure Failure
	if errors.As(err, &failure) && failure.Code == ErrCodeThreadNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	return assertModeCeiling(caller, bound.Thread.RuntimeMode, bound.Thread.InteractionMode)
}

type listScheduledTasksInput struct {
	ProjectID       string `json:"projectId,omitempty"`
	ScheduledTaskID string `json:"scheduledTaskId,omitempty"`
}

func (b *toolkitBuilder) handleListScheduledTasks(ctx context.Context, input listScheduledTasksInput) (any, error) {
	if b.backend.Scheduler == nil {
		return nil, fail(ErrCodeCapabilityDenied, "scheduler is unavailable")
	}
	pid := domain.ProjectID(input.ProjectID)
	if pid == "" {
		pid = b.scope.ProjectID
	}
	tasks, err := b.backend.Scheduler.ListTasks(ctx, pid, domain.ScheduledTaskID(input.ScheduledTaskID))
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	return map[string]any{"tasks": tasks}, nil
}

type deleteScheduledTaskInput struct {
	ScheduledTaskID string `json:"scheduledTaskId"`
}

func (b *toolkitBuilder) handleDeleteScheduledTask(ctx context.Context, input deleteScheduledTaskInput) (any, error) {
	if b.backend.Scheduler == nil {
		return nil, fail(ErrCodeCapabilityDenied, "scheduler is unavailable")
	}
	caller, err := b.projection(ctx, b.scope.ThreadID)
	if err != nil {
		return nil, err
	}
	id := domain.ScheduledTaskID(input.ScheduledTaskID)
	task, found, err := b.backend.Engine.Store().ScheduledTasks().Get(ctx, id)
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	if found {
		if err := b.assertCanManageTask(ctx, caller.Thread, task); err != nil {
			return nil, err
		}
	}
	deleted, err := b.backend.Scheduler.DeleteTask(ctx, id)
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	return map[string]any{"scheduledTaskId": input.ScheduledTaskID, "deleted": deleted}, nil
}

type runScheduledTaskNowInput struct {
	TaskID string `json:"taskId"`
}

func (b *toolkitBuilder) handleRunScheduledTaskNow(ctx context.Context, input runScheduledTaskNowInput) (any, error) {
	caller, err := requireFullOrDefaultCaller(ctx, b.backend, b.scope, "run_scheduled_task_now")
	if err != nil {
		return nil, err
	}
	if b.backend.Scheduler == nil {
		return nil, fail(ErrCodeCapabilityDenied, "scheduler is unavailable")
	}
	task, err := b.backend.Scheduler.RunNow(ctx, domain.ScheduledTaskID(input.TaskID), func(task domain.ScheduledTask) error {
		return assertModeCeiling(caller.Thread, task.RuntimeMode, task.InteractionMode)
	})
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	var link string
	if task.ThreadID != nil {
		link = formatThreadLink(*task.ThreadID)
	}
	return map[string]any{
		"taskId":        task.ID,
		"threadId":      task.ThreadID,
		"link":          link,
		"lastRunStatus": task.LastRunStatus,
		"lastRunError":  task.LastRunError,
		"runCount":      task.RunCount,
		"nextRunAt":     task.NextRunAt,
	}, nil
}
