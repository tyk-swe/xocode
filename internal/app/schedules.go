package app

import (
	"context"
	"fmt"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/scheduler"
)

func (a *App) SetWebhookBaseURL(baseURL string) {
	if a.scheduler != nil {
		a.scheduler.SetWebhookBaseURL(baseURL)
	}
}

func (a *App) HandleWebhook(ctx context.Context, in scheduler.WebhookInput) scheduler.WebhookOutcome {
	if a.scheduler == nil {
		return scheduler.WebhookOutcome{
			HTTPStatus: 503,
			Status:     domain.WebhookDeliveryFailed,
			Error:      "scheduler is unavailable",
		}
	}
	return a.scheduler.HandleWebhook(ctx, in)
}

func (a *App) Schedule(ctx context.Context, in scheduler.Request) (scheduler.Result, error) {
	var task domain.ScheduledTask
	target := in.Target
	if in.Action != "list" && in.Action != "create" {
		existing, found, err := a.store.ScheduledTasks().Get(ctx, in.ID)
		if err != nil {
			return scheduler.Result{}, err
		}
		if !found || target.ProjectID != "" && target.ProjectID != existing.ProjectID {
			return scheduler.Result{}, fmt.Errorf("schedule %q not found", in.ID)
		}
		target.ProjectID = existing.ProjectID
		task = existing
	}
	w, err := a.workspace(ctx, target)
	if err != nil {
		return scheduler.Result{}, err
	}
	var fallbackNotice string
	edit := in.Edit
	switch in.Action {
	case "list":
		tasks, err := a.scheduler.ListTasks(ctx, w.project.ID, "")
		return scheduler.Result{Tasks: tasks}, err
	case "show":
		return scheduler.Result{Task: &task}, nil
	case "deliveries":
		deliveries, err := a.scheduler.ListWebhookDeliveries(ctx, in.ID, in.Limit)
		return scheduler.Result{Task: &task, Deliveries: deliveries}, err
	case "delete":
		deleted, err := a.scheduler.DeleteTask(ctx, in.ID)
		return scheduler.Result{Deleted: deleted}, err
	case "run":
		ran, err := a.scheduler.RunNow(ctx, in.ID, func(domain.ScheduledTask) error { return nil })
		return scheduler.Result{Task: &ran}, err
	case "enable", "disable":
		edit.Enabled = new(in.Action == "enable")
	case "create":
		defaults := a.Config().Defaults
		task = domain.ScheduledTask{ProjectID: w.project.ID, Enabled: true, RuntimeMode: defaults.RuntimeMode, InteractionMode: defaults.InteractionMode}
		if w.thread.ID != "" {
			task.ModelSelection, task.RuntimeMode, task.InteractionMode = w.thread.ModelSelection, w.thread.RuntimeMode, w.thread.InteractionMode
		} else {
			sel, fallback, selErr := a.resolveSelectionWithFallback(ctx, &w.project, domain.ModelSelection{})
			if selErr != nil {
				return scheduler.Result{}, selErr
			}
			task.ModelSelection = sel
			fallbackNotice = fallback.Notice()
		}
	case "edit":
	default:
		return scheduler.Result{}, fmt.Errorf("unknown schedule action %q", in.Action)
	}
	prepared, err := scheduler.Prepare(ctx, w.project, w.thread, task, edit)
	if err != nil {
		return scheduler.Result{}, err
	}
	saved, err := a.scheduler.SaveTaskWithResult(ctx, prepared, "")
	if err != nil {
		return scheduler.Result{}, err
	}
	return scheduler.Result{
		Task:           &saved.Task,
		WebhookURL:     scheduler.WebhookURLForPath(a.scheduler.WebhookBaseURL(), saved.WebhookPath),
		FallbackNotice: fallbackNotice,
	}, nil
}
