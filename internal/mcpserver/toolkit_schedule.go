package mcpserver

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/scheduler"
)

func (b *toolkitBuilder) registerScheduleTools() {
	addTool(b, "schedule_task", (*toolkitBuilder).handleScheduleTask, notSubagent, writeAnnotations(true),
		"Create with prompt and schedule. Reuse clientRequestId to retry a creation. Edit by scheduledTaskId. Runs while the server is running. By default a same-project task continues this thread.")
	addTool(b, "list_scheduled_tasks", (*toolkitBuilder).handleListScheduledTasks, notSubagent, readOnlyAnnotations(),
		"List scheduled tasks in a project, defaulting to this one. Pass scheduledTaskId to include the full prompt.")
	addTool(b, "delete_scheduled_task", (*toolkitBuilder).handleDeleteScheduledTask, notSubagent, writeAnnotations(true),
		"Remove a schedule by scheduledTaskId. Any already started work continues. Needs a caller with at least the task's permissions.")
	addTool(b, "run_scheduled_task_now", (*toolkitBuilder).handleRunScheduledTaskNow, notSubagent, openWorldAnnotations(false, true),
		"Run one scheduled task now. Needs a caller outside plan mode with at least the task's permissions.")
	addTool(b, "list_webhook_deliveries", (*toolkitBuilder).handleListWebhookDeliveries, notSubagent, readOnlyAnnotations(),
		"List recent webhook delivery logs for a webhook scheduled task by scheduledTaskId.")
}

type scheduleTaskInput struct {
	ScheduledTaskID     string                        `json:"scheduledTaskId,omitempty"`
	ProjectID           string                        `json:"projectId,omitempty"`
	Prompt              string                        `json:"prompt,omitempty"`
	GateScript          *string                       `json:"gateScript,omitempty" jsonschema:"Optional shell command run before each scheduled run; non-zero exit skips dispatch. Requires a full-access caller outside plan mode. Pass an empty string on edit to clear."`
	Schedule            *domain.ScheduledTaskSchedule `json:"schedule,omitempty" jsonschema:"Use everyMs for an interval, timeOfDay (HH:mm) and optional weekdays for fixed_time, runAt in RFC3339 for once, or type=webhook with optional webhook settings."`
	Title               string                        `json:"title,omitempty"`
	Enabled             *bool                         `json:"enabled,omitempty"`
	BindToCurrentThread *bool                         `json:"bindToCurrentThread,omitempty"`
	FreshSession        *bool                         `json:"freshSession,omitempty"`
	ClientRequestID     string                        `json:"clientRequestId,omitempty"`
}

type scheduleTaskResponse struct {
	domain.ScheduledTask
	WebhookURL string `json:"webhookUrl,omitempty"`
}

func (b *toolkitBuilder) handleScheduleTask(ctx context.Context, input scheduleTaskInput) (scheduleTaskResponse, error) {
	if b.backend.Scheduler == nil {
		return scheduleTaskResponse{}, fail(ErrCodeCapabilityDenied, "scheduler is unavailable")
	}
	caller, err := b.projection(ctx, b.scope.ThreadID)
	if err != nil {
		return scheduleTaskResponse{}, err
	}
	var task domain.ScheduledTask
	var creationID domain.ScheduledTaskID
	if input.ScheduledTaskID != "" {
		existing, ok, err := b.backend.Store.ScheduledTasks().Get(ctx, domain.ScheduledTaskID(input.ScheduledTaskID))
		if err != nil {
			return scheduleTaskResponse{}, mapOrchestratorError(err)
		}
		if !ok {
			return scheduleTaskResponse{}, failf(ErrCodeTaskNotFound, "scheduled task %q not found", input.ScheduledTaskID)
		}
		if err := b.assertCanManageTask(ctx, caller.Thread, existing); err != nil {
			return scheduleTaskResponse{}, err
		}
		if input.ProjectID != "" && domain.ProjectID(input.ProjectID) != existing.ProjectID {
			return scheduleTaskResponse{}, fail(ErrCodeInvalidRequest, "an existing task cannot move to another project")
		}
		task = existing
	} else {
		pid := cmp.Or(domain.ProjectID(input.ProjectID), caller.Thread.ProjectID)
		if _, err := b.project(ctx, string(pid)); err != nil {
			return scheduleTaskResponse{}, err
		}
		if key := strings.TrimSpace(input.ClientRequestID); key != "" {
			digest := sha256.Sum256([]byte(string(b.scope.ThreadID) + "\x00" + key))
			creationID = domain.ScheduledTaskID("stsk_" + hex.EncodeToString(digest[:16]))
		}
		task = domain.ScheduledTask{
			ProjectID:       pid,
			Enabled:         true,
			ModelSelection:  caller.Thread.ModelSelection,
			RuntimeMode:     caller.Thread.RuntimeMode,
			InteractionMode: caller.Thread.InteractionMode,
		}
	}
	effectiveGateScript := strings.TrimSpace(task.GateScript)
	if input.GateScript != nil {
		effectiveGateScript = strings.TrimSpace(*input.GateScript)
	}
	if effectiveGateScript != "" {
		if err := requireHostAccessCaller(ctx, b.backend, b.scope, "schedule_task with gateScript"); err != nil {
			return scheduleTaskResponse{}, err
		}
	}
	project, err := b.project(ctx, string(task.ProjectID))
	if err != nil {
		return scheduleTaskResponse{}, err
	}
	prepared, err := scheduler.Prepare(ctx, project, caller.Thread, task, scheduler.Edit{Title: input.Title, Prompt: input.Prompt, GateScript: input.GateScript, Schedule: input.Schedule, Enabled: input.Enabled, FreshSession: input.FreshSession, Bind: input.BindToCurrentThread})
	if err != nil {
		return scheduleTaskResponse{}, fail(ErrCodeInvalidRequest, err.Error())
	}
	saved, err := b.backend.Scheduler.SaveTaskWithResult(ctx, prepared, creationID)
	if err != nil {
		if errors.Is(err, scheduler.ErrTaskNotFound) {
			return scheduleTaskResponse{}, failf(ErrCodeTaskNotFound, "scheduled task %q not found", input.ScheduledTaskID)
		}
		return scheduleTaskResponse{}, fail(ErrCodeInvalidRequest, err.Error())
	}
	if creationID != "" {
		if err := b.assertCanManageTask(ctx, caller.Thread, saved.Task); err != nil {
			return scheduleTaskResponse{}, err
		}
	}
	return scheduleTaskResponse{
		ScheduledTask: saved.Task,
		WebhookURL:    scheduler.WebhookURLForPath(b.backend.Scheduler.WebhookBaseURL(), saved.WebhookPath),
	}, nil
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
	caller, err := b.projection(ctx, b.scope.ThreadID)
	if err != nil {
		return nil, err
	}
	visible := make([]domain.ScheduledTask, 0, len(tasks))
	for _, task := range tasks {
		if err := b.assertCanManageTask(ctx, caller.Thread, task); err != nil {
			var denied Failure
			if errors.As(err, &denied) && (denied.Code == ErrCodeRuntimeModeEscalation || denied.Code == ErrCodeInteractionModeEscalation) {
				continue
			}
			return nil, err
		}
		if input.ScheduledTaskID == "" {
			task.Prompt = ""
		}
		visible = append(visible, task)
	}
	return map[string]any{"tasks": visible}, nil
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
	task, found, err := b.backend.Store.ScheduledTasks().Get(ctx, id)
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	if found {
		if err := b.assertCanManageTask(ctx, caller.Thread, task); err != nil {
			return nil, err
		}
	}
	deleted, err := b.backend.Scheduler.DeleteTask(ctx, id)
	return map[string]any{"scheduledTaskId": input.ScheduledTaskID, "deleted": deleted}, err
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
		if err := assertModeCeiling(caller.Thread, task.RuntimeMode, task.InteractionMode); err != nil {
			return err
		}
		if strings.TrimSpace(task.GateScript) != "" {
			return assertHostAccess(caller.Thread, "run_scheduled_task_now with gateScript")
		}
		return nil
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

type listWebhookDeliveriesInput struct {
	ScheduledTaskID string `json:"scheduledTaskId"`
	Limit           int    `json:"limit,omitempty"`
}

func (b *toolkitBuilder) handleListWebhookDeliveries(ctx context.Context, input listWebhookDeliveriesInput) (any, error) {
	if b.backend.Scheduler == nil {
		return nil, fail(ErrCodeCapabilityDenied, "scheduler is unavailable")
	}
	id := domain.ScheduledTaskID(strings.TrimSpace(input.ScheduledTaskID))
	if id == "" {
		return nil, fail(ErrCodeInvalidRequest, "scheduledTaskId is required")
	}
	task, ok, err := b.backend.Store.ScheduledTasks().Get(ctx, id)
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	if !ok {
		return nil, failf(ErrCodeTaskNotFound, "scheduled task %q not found", input.ScheduledTaskID)
	}
	caller, err := b.projection(ctx, b.scope.ThreadID)
	if err != nil {
		return nil, err
	}
	if err := b.assertCanManageTask(ctx, caller.Thread, task); err != nil {
		return nil, err
	}
	deliveries, err := b.backend.Scheduler.ListWebhookDeliveries(ctx, id, input.Limit)
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	return map[string]any{
		"scheduledTaskId": id,
		"deliveries":      deliveries,
	}, nil
}
