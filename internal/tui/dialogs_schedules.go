package tui

import (
	"context"
	"fmt"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/scheduler"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
)

func (m Model) openSchedules() (Model, tea.Cmd) {
	return m.schedule(scheduler.Request{Action: "list", Target: m.target()})
}

func (m Model) schedule(req scheduler.Request) (Model, tea.Cmd) {
	var failureUI func(Model, scheduler.Result, error) (Model, tea.Cmd)
	var failureRecover func(Model, scheduler.Result, error) *recoveryItem
	if req.Action == "create" || req.Action == "edit" {
		when := formatScheduleInput(*req.Schedule)
		failureUI = func(m Model, _ scheduler.Result, err error) (Model, tea.Cmd) {
			return m.submissionFailed(err, func(m Model) (Model, tea.Cmd) { return m.editSchedule(req, when) })
		}
		failureRecover = func(_ Model, _ scheduler.Result, err error) *recoveryItem {
			errText := formatError(err)
			return &recoveryItem{
				kind:        recoveryKindOperation,
				title:       fmt.Sprintf("%s schedule", req.Action),
				target:      req.Title,
				errText:     errText,
				detail:      errText,
				actionLabel: "restore",
				restore:     func(m Model) (Model, tea.Cmd) { return m.editSchedule(req, when) },
				retry:       func(m Model) (Model, tea.Cmd) { return m.schedule(req) },
			}
		}
	}
	submitting := req.Action != "list" && req.Action != "deliveries"
	return startOperationWithSpec(m, operationSpec[scheduler.Result]{
		title:      "Schedules",
		submitting: submitting,
		run:        func(ctx context.Context, b Backend) (scheduler.Result, error) { return b.Schedule(ctx, req) },
		onSuccessUI: func(m Model, res scheduler.Result) (Model, tea.Cmd) {
			if req.Action == "deliveries" {
				title := "Webhook deliveries"
				if res.Task != nil && res.Task.Title != "" {
					title = res.Task.Title + " deliveries"
				}
				return m.details(title, formatWebhookDeliveries(res.Deliveries)), nil
			}
			if req.Action != "list" {
				if res.Task != nil {
					body := formatScheduleTask(*res.Task)
					if res.WebhookURL != "" {
						body = "Webhook URL (shown once): " + res.WebhookURL + "\n\n" + body
					}
					var toastCmd tea.Cmd
					if res.FallbackNotice != "" {
						body = "Warning: " + res.FallbackNotice + "\n\n" + body
						toastCmd = m.setToast(toastInfo, res.FallbackNotice)
					}
					return m.details(res.Task.Title, body), toastCmd
				}
				return m.closeDialogs(), m.setToast(toastSuccess, "Schedule deleted")
			}
			items := []dialog.Item[intent]{option("Create schedule", func(m Model) (Model, tea.Cmd) { return m.scheduleForm(domain.ScheduledTask{Enabled: true}) })}
			for _, task := range res.Tasks {
				item := option(task.Title, func(m Model) (Model, tea.Cmd) { return m.taskActions(task) })
				item.Key = string(task.ID)
				item.Hint = string(task.LastRunStatus)
				item.Description = "Disabled"
				if task.NextRunAt != nil {
					item.Description = "Next " + task.NextRunAt.Local().Format(time.RFC1123)
				} else if task.Schedule.Type == domain.ScheduleTypeWebhook && task.Enabled {
					item.Description = "Webhook (listening)"
				}
				items = append(items, item)
			}
			return m.menu("Schedules", m.projectTitle(req.Target.ProjectID), items)
		},
		onFailureUI:      failureUI,
		onFailureRecover: failureRecover,
	})
}

func (m Model) taskActions(task domain.ScheduledTask) (Model, tea.Cmd) {
	items := []dialog.Item[intent]{
		option("Inspect", func(m Model) (Model, tea.Cmd) { return m.details(task.Title, formatScheduleTask(task)), nil }),
		option("Edit", func(m Model) (Model, tea.Cmd) { return m.scheduleForm(task) }),
	}
	if task.Schedule.Type == domain.ScheduleTypeWebhook {
		items = append(items, option("Deliveries", func(m Model) (Model, tea.Cmd) {
			return m.schedule(scheduler.Request{Action: "deliveries", ID: task.ID, Limit: 20})
		}))
	}
	toggle := "enable"
	if task.Enabled {
		toggle = "disable"
	}
	for _, name := range []string{toggle, "run", "delete"} {
		items = append(items, option(name, func(m Model) (Model, tea.Cmd) {
			return m.confirm(name+" schedule", task.Title, func(m Model) (Model, tea.Cmd) { return m.schedule(scheduler.Request{Action: name, ID: task.ID}) })
		}))
	}
	return m.menu(task.Title, task.Prompt, items)
}

func (m Model) scheduleForm(task domain.ScheduledTask) (Model, tea.Cmd) {
	req := scheduler.Request{Action: "edit", ID: task.ID, Target: m.target(), Edit: scheduler.Edit{Title: task.Title, Prompt: task.Prompt, GateScript: new(task.GateScript), FreshSession: &task.FreshSession, Enabled: &task.Enabled}}
	if task.ID == "" {
		req.Action = "create"
		req.Bind = new(m.activeThreadID != "")
		return m.editSchedule(req, "1h")
	}
	return m.editSchedule(req, formatScheduleInput(task.Schedule))
}

func (m Model) editSchedule(req scheduler.Request, when string) (Model, tea.Cmd) {
	bind := "keep"
	if req.Bind != nil {
		bind = yesNo(*req.Bind)
	}
	gateScript := ""
	if req.GateScript != nil {
		gateScript = *req.GateScript
	}
	return m.form("Schedule", []dialog.Field{
		{Label: "Title", Value: req.Title},
		{Label: "Schedule", Value: when, Placeholder: "e.g. 1h, 30m, 2026-01-15T09:00:00Z, or webhook", Required: true},
		{Label: "Bind to active thread", Value: bind, Choices: []string{"yes", "no", "keep"}, Required: true},
		{Label: "Fresh session", Value: yesNo(*req.FreshSession), Choices: []string{"yes", "no"}, Required: true},
		{Label: "Enabled", Value: yesNo(*req.Enabled), Choices: []string{"yes", "no"}, Required: true},
		{Label: "Gate script", Value: gateScript, Placeholder: "optional shell command (exit 0 to run)"},
	}, func(v []string) intent {
		return func(m Model) (Model, tea.Cmd) {
			draft := req
			draft.Title, draft.FreshSession, draft.Enabled, draft.GateScript = v[0], new(v[3] == "yes"), new(v[4] == "yes"), new(v[5])
			draft.Bind = nil
			if v[2] != "keep" {
				draft.Bind = new(v[2] == "yes")
			}
			sched, err := scheduler.ParseSchedule(v[1])
			if err != nil {
				return m.submissionFailed(err, func(m Model) (Model, tea.Cmd) { return m.editSchedule(draft, v[1]) })
			}
			draft.Schedule = &sched
			return m.editText("Scheduled prompt", draft.Prompt, func(text string) intent {
				return func(m Model) (Model, tea.Cmd) {
					next := draft
					next.Prompt = text
					return m.confirm(fmt.Sprintf("%s schedule", next.Action), text, func(m Model) (Model, tea.Cmd) { return m.schedule(next) })
				}
			})
		}
	})
}
