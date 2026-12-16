package mcpserver

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/scheduler"
)

func (b *toolkitBuilder) registerScheduleTools() {
	addTool(b, "schedule_task", b.handleScheduleTask, !b.scope.IsSubagent, writeAnnotations(true),
		"Create with prompt and schedule. Reuse clientRequestId to retry a creation. Edit by scheduledTaskId. Runs while the server is running. By default a same-project task continues this thread.")
	addTool(b, "list_scheduled_tasks", b.handleListScheduledTasks, !b.scope.IsSubagent, readOnlyAnnotations(),
		"List scheduled tasks in a project, defaulting to this one. Pass scheduledTaskId to include the full prompt.")
	addTool(b, "delete_scheduled_task", b.handleDeleteScheduledTask, !b.scope.IsSubagent, writeAnnotations(true),
		"Remove a schedule by scheduledTaskId. Any already started work continues. Needs a caller with at least the task's permissions.")
	addTool(b, "run_scheduled_task_now", b.handleRunScheduledTaskNow, !b.scope.IsSubagent, openWorldAnnotations(false, true),
		"Run one scheduled task now. Needs a caller outside plan mode with at least the task's permissions.")
}

type scheduleTaskInput struct {
	ScheduledTaskID     string                        `json:"scheduledTaskId,omitempty"`
	ProjectID           string                        `json:"projectId,omitempty"`
	Prompt              string                        `json:"prompt,omitempty"`
	Schedule            *domain.ScheduledTaskSchedule `json:"schedule,omitempty" jsonschema:"Use everyMs for an interval, timeOfDay (HH:mm) and optional weekdays for fixed_time, or runAt in RFC3339 for once."`
	Title               string                        `json:"title,omitempty"`
	Enabled             *bool                         `json:"enabled,omitempty"`
	BindToCurrentThread *bool                         `json:"bindToCurrentThread,omitempty"`
	FreshSession        *bool                         `json:"freshSession,omitempty"`
	ClientRequestID     string                        `json:"clientRequestId,omitempty"`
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
	var creationID domain.ScheduledTaskID
	if input.ScheduledTaskID != "" {
		existing, ok, err := b.backend.Store.ScheduledTasks().Get(ctx, domain.ScheduledTaskID(input.ScheduledTaskID))
		if err != nil {
			return domain.ScheduledTask{}, mapOrchestratorError(err)
		}
		if !ok {
			return domain.ScheduledTask{}, failf(ErrCodeTaskNotFound, "scheduled task %q not found", input.ScheduledTaskID)
		}
		if err := b.assertCanManageTask(ctx, caller.Thread, existing); err != nil {
			return domain.ScheduledTask{}, err
		}
		if input.ProjectID != "" && domain.ProjectID(input.ProjectID) != existing.ProjectID {
			return domain.ScheduledTask{}, fail(ErrCodeInvalidRequest, "an existing task cannot move to another project")
		}
		task = existing
	} else {
		pid := cmp.Or(domain.ProjectID(input.ProjectID), caller.Thread.ProjectID)
		if _, err := b.project(ctx, string(pid)); err != nil {
			return domain.ScheduledTask{}, err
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
	if task.ID == "" || input.BindToCurrentThread != nil {
		bind := caller.Thread.ProjectID == task.ProjectID
		if input.BindToCurrentThread != nil {
			bind = *input.BindToCurrentThread
		}
		if bind && caller.Thread.ProjectID != task.ProjectID {
			return domain.ScheduledTask{}, fail(ErrCodeInvalidRequest, "cannot bind a task from another project to this thread")
		}
		if bind {
			task.BoundThreadID = &caller.Thread.ID
			task.UseWorktree = false
			task.StartFromOrigin = false
			task.BaseBranch = ""
		} else if task.BoundThreadID != nil {
			task.BoundThreadID = nil
			task.ThreadID = nil
		}
	}
	if task.BoundThreadID == nil && (task.ID == "" || input.BindToCurrentThread != nil || (!task.UseWorktree && task.BaseBranch == "")) {
		proj, err := b.project(ctx, string(task.ProjectID))
		if err != nil {
			return domain.ScheduledTask{}, err
		}
		baseRef, hasRemote, isGit, err := checkpoint.ResolveScheduledBaseBranch(ctx, proj.WorkspaceRoot)
		if err != nil {
			return domain.ScheduledTask{}, mapOrchestratorError(err)
		}
		upgradingWorktree := isGit && !task.UseWorktree
		task.UseWorktree = isGit
		task.StartFromOrigin = isGit && hasRemote
		task.BaseBranch = baseRef
		if upgradingWorktree {
			task.ThreadID = nil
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
		task.Schedule = *input.Schedule
	}
	if task.Prompt == "" {
		return domain.ScheduledTask{}, fail(ErrCodeInvalidRequest, "prompt is required")
	}
	if task.Title == "" {
		first, _, _ := strings.Cut(task.Prompt, "\n")
		task.Title = fmt.Sprintf("%.80s", first)
	}
	saved, err := b.backend.Scheduler.SaveTaskForRequest(ctx, task, creationID)
	if err != nil {
		if errors.Is(err, scheduler.ErrTaskNotFound) {
			return domain.ScheduledTask{}, failf(ErrCodeTaskNotFound, "scheduled task %q not found", input.ScheduledTaskID)
		}
		if task.Schedule.Type == domain.ScheduleTypeWebhook {
			return domain.ScheduledTask{}, fail(ErrCodeCapabilityDenied, err.Error())
		}
		return domain.ScheduledTask{}, fail(ErrCodeInvalidRequest, err.Error())
	}
	if creationID != "" {
		if err := b.assertCanManageTask(ctx, caller.Thread, saved); err != nil {
			return domain.ScheduledTask{}, err
		}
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
