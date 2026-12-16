package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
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
	var failure func(Model, scheduler.Result, error) (Model, tea.Cmd)
	if req.Action == "create" || req.Action == "edit" {
		failure = func(m Model, _ scheduler.Result, err error) (Model, tea.Cmd) {
			return m.submissionFailed(err, func(m Model) (Model, tea.Cmd) { return m.editSchedule(req, prettySchedule(*req.Schedule)) })
		}
	}
	return operation(m, "Schedules", func(ctx context.Context, b Backend) (scheduler.Result, error) { return b.Schedule(ctx, req) }, func(m Model, res scheduler.Result) (Model, tea.Cmd) {
		if req.Action != "list" {
			if res.Task != nil {
				return m.details(res.Task.Title, pretty(res.Task)), nil
			}
			return m, m.setToast(toastSuccess, "Schedule deleted")
		}
		items := []dialog.Item[intent]{option("Create schedule", func(m Model) (Model, tea.Cmd) { return m.scheduleForm(domain.ScheduledTask{Enabled: true}) })}
		for _, task := range res.Tasks {
			item := option(task.Title, func(m Model) (Model, tea.Cmd) { return m.taskActions(task) })
			item.Key = string(task.ID)
			item.Hint = string(task.LastRunStatus)
			item.Description = "Disabled"
			if task.NextRunAt != nil {
				item.Description = "Next " + task.NextRunAt.Local().Format(time.RFC1123)
			}
			items = append(items, item)
		}
		return m.menu("Schedules", m.projectTitle(req.Target.ProjectID), items)
	}, failure)
}

func (m Model) taskActions(task domain.ScheduledTask) (Model, tea.Cmd) {
	items := []dialog.Item[intent]{
		option("Inspect", func(m Model) (Model, tea.Cmd) { return m.details(task.Title, pretty(task)), nil }),
		option("Edit", func(m Model) (Model, tea.Cmd) { return m.scheduleForm(task) }),
	}
	toggle := "enable"
	if task.Enabled {
		toggle = "disable"
	}
	for _, name := range []string{toggle, "run", "delete"} {
		items = append(items, option(name, func(m Model) (Model, tea.Cmd) {
			return m.confirm(name+" schedule", task.Title+" "+string(task.ID), func(m Model) (Model, tea.Cmd) { return m.schedule(scheduler.Request{Action: name, ID: task.ID}) })
		}))
	}
	return m.menu(task.Title, task.Prompt, items)
}

func prettySchedule(schedule domain.ScheduledTaskSchedule) string {
	data, _ := json.Marshal(schedule)
	return string(data)
}

func (m Model) scheduleForm(task domain.ScheduledTask) (Model, tea.Cmd) {
	req := scheduler.Request{Action: "edit", ID: task.ID, Target: m.target(), Edit: scheduler.Edit{Title: task.Title, Prompt: task.Prompt, FreshSession: &task.FreshSession, Enabled: &task.Enabled}}
	if task.ID == "" {
		req.Action = "create"
		req.Bind = new(m.activeThreadID != "")
		return m.editSchedule(req, "1h")
	}
	return m.editSchedule(req, prettySchedule(task.Schedule))
}

func (m Model) editSchedule(req scheduler.Request, when string) (Model, tea.Cmd) {
	bind := "keep"
	if req.Bind != nil {
		bind = strconv.FormatBool(*req.Bind)
	}
	return m.form("Schedule", []dialog.Field{
		{Label: "Title", Value: req.Title},
		{Label: "Interval, RFC3339 or fixed_time JSON", Value: when, Required: true},
		{Label: "Bind to active thread", Value: bind, Choices: []string{"true", "false", "keep"}, Required: true},
		{Label: "Fresh session", Value: strconv.FormatBool(*req.FreshSession), Choices: []string{"true", "false"}, Required: true},
		{Label: "Enabled", Value: strconv.FormatBool(*req.Enabled), Choices: []string{"true", "false"}, Required: true},
	}, func(v []string) intent {
		return func(m Model) (Model, tea.Cmd) {
			draft := req
			draft.Title, draft.FreshSession, draft.Enabled = v[0], new(v[3] == "true"), new(v[4] == "true")
			draft.Bind = nil
			if v[2] != "keep" {
				draft.Bind = new(v[2] == "true")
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
