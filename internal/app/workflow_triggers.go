package app

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/workflow"
)

const defaultForgeTriggerLimit = 20

func trustedTriggerWorkflows(homeDir string, project domain.Project) []workflow.Definition {
	if len(project.TrustedWorkflowTriggers) == 0 {
		return nil
	}
	defs, err := workflow.Discover(homeDir, project.WorkspaceRoot)
	if err != nil {
		return nil
	}
	return slices.DeleteFunc(defs, func(def workflow.Definition) bool {
		return len(def.Triggers) == 0 || !slices.Contains(project.TrustedWorkflowTriggers, config.HashBytes([]byte(def.RawYAML)))
	})
}

func (a *App) PollWorkflowScheduleTriggers(ctx context.Context, now time.Time) {
	projects, err := a.store.Projects().List(ctx, false)
	if err != nil {
		return
	}
	homeDir := a.Config().HomeDir
	for _, project := range projects {
		if ctx.Err() != nil {
			return
		}
		for _, def := range trustedTriggerWorkflows(homeDir, project) {
			for idx, trigger := range def.Triggers {
				if trigger.Type != workflow.TriggerTypeSchedule {
					continue
				}
				slot, due := scheduleTriggerSlot(trigger, now)
				if !due {
					continue
				}
				dedupeKey := fmt.Sprintf("trigger:schedule:%s:%d:%s", def.Name, idx, slot.UTC().Format(time.RFC3339))
				inputs := mergeTriggerInputs(trigger.Inputs, map[string]any{
					"type":        string(workflow.TriggerTypeSchedule),
					"scheduledAt": slot.UTC().Format(time.RFC3339),
				})
				_, _ = a.workflows.StartInBackground(ctx, def, project.ID, project.WorkspaceRoot, inputs, dedupeKey)
			}
		}
	}
}

func scheduleTriggerSlot(t workflow.TriggerSpec, now time.Time) (time.Time, bool) {
	utcNow := now.UTC()
	if every := strings.TrimSpace(t.Every); every != "" {
		dur, err := time.ParseDuration(every)
		if err != nil || dur < time.Second {
			return time.Time{}, false
		}
		return utcNow.Truncate(dur), true
	}
	if tod := strings.TrimSpace(t.TimeOfDay); tod != "" {
		at, err := time.Parse("15:04", tod)
		if err != nil {
			return time.Time{}, false
		}
		loc, err := time.LoadLocation(cmp.Or(strings.TrimSpace(t.TimeZone), "UTC"))
		if err != nil {
			return time.Time{}, false
		}
		localNow := utcNow.In(loc)
		candidate := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), at.Hour(), at.Minute(), 0, 0, loc)
		if candidate.After(localNow) {
			return time.Time{}, false
		}
		if len(t.Weekdays) > 0 && !slices.Contains(t.Weekdays, int(candidate.Weekday())) {
			return time.Time{}, false
		}
		return candidate.UTC(), true
	}
	return time.Time{}, false
}

func (a *App) PollWorkflowForgeTriggers(ctx context.Context) {
	projects, err := a.store.Projects().List(ctx, false)
	if err != nil {
		return
	}
	a.pollWorkflowForgeTriggers(ctx, projects)
}

func (a *App) pollWorkflowForgeTriggers(ctx context.Context, projects []domain.Project) {
	if a.forgeClient == nil {
		return
	}
	homeDir := a.Config().HomeDir
	for _, project := range projects {
		if ctx.Err() != nil {
			return
		}
		for _, def := range trustedTriggerWorkflows(homeDir, project) {
			for idx, trigger := range def.Triggers {
				switch trigger.Type {
				case workflow.TriggerTypeIssue:
					a.fireIssueTrigger(ctx, project, def, idx, trigger)
				case workflow.TriggerTypePullRequest:
					a.firePullRequestTrigger(ctx, project, def, idx, trigger)
				}
			}
		}
	}
}

func (a *App) fireIssueTrigger(ctx context.Context, project domain.Project, def workflow.Definition, idx int, trigger workflow.TriggerSpec) {
	var tracker forge.IssueTracker = a.forgeClient
	if project.IssueTracker != nil {
		if opened, err := a.openTracker(ctx, *project.IssueTracker); err == nil {
			tracker = opened
		}
	}
	state := cmp.Or(strings.TrimSpace(trigger.State), "open")
	limit := cmp.Or(trigger.Limit, defaultForgeTriggerLimit)
	issues, err := tracker.ListIssues(ctx, project.WorkspaceRoot, state, trigger.Query, limit)
	if err != nil {
		return
	}
	for _, issue := range issues {
		if !issueHasLabels(issue.Labels, trigger.Labels) {
			continue
		}
		dedupeKey := fmt.Sprintf("trigger:issue:%s:%d:%s", def.Name, idx, issue.Key)
		inputs := mergeTriggerInputs(trigger.Inputs, map[string]any{
			"type":   string(workflow.TriggerTypeIssue),
			"key":    issue.Key,
			"title":  issue.Title,
			"url":    issue.URL,
			"state":  issue.State,
			"body":   issue.Body,
			"labels": slices.Clone(issue.Labels),
		})
		_, _ = a.workflows.StartInBackground(ctx, def, project.ID, project.WorkspaceRoot, inputs, dedupeKey)
	}
}

func (a *App) firePullRequestTrigger(ctx context.Context, project domain.Project, def workflow.Definition, idx int, trigger workflow.TriggerSpec) {
	state := cmp.Or(strings.TrimSpace(trigger.State), "open")
	limit := cmp.Or(trigger.Limit, defaultForgeTriggerLimit)
	prs, err := a.forgeClient.ListPRs(ctx, project.WorkspaceRoot, state, trigger.Query, limit)
	if err != nil {
		return
	}
	for _, pr := range prs {
		if trigger.Draft != nil && pr.IsDraft != *trigger.Draft {
			continue
		}
		dedupeKey := fmt.Sprintf("trigger:pull_request:%s:%d:%d", def.Name, idx, pr.Number)
		inputs := mergeTriggerInputs(trigger.Inputs, map[string]any{
			"type":       string(workflow.TriggerTypePullRequest),
			"number":     pr.Number,
			"title":      pr.Title,
			"url":        pr.URL,
			"state":      string(pr.State),
			"author":     pr.Author,
			"headBranch": pr.HeadBranch,
			"baseBranch": pr.BaseBranch,
			"isDraft":    pr.IsDraft,
		})
		_, _ = a.workflows.StartInBackground(ctx, def, project.ID, project.WorkspaceRoot, inputs, dedupeKey)
	}
}

func issueHasLabels(actual, required []string) bool {
	for _, req := range required {
		if !slices.ContainsFunc(actual, func(label string) bool {
			return strings.EqualFold(strings.TrimSpace(label), strings.TrimSpace(req))
		}) {
			return false
		}
	}
	return true
}

func mergeTriggerInputs(static map[string]any, payload map[string]any) map[string]any {
	out := make(map[string]any, len(static)+1)
	maps.Copy(out, static)
	out["trigger"] = payload
	return out
}
