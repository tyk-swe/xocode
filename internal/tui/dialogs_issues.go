package tui

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
)

type issueTrackerChoice struct {
	label   string
	tracker string
	scope   string
}

func (m Model) issueTrackerChoices(includeAll bool) []issueTrackerChoice {
	p := m.findProject(m.activeProjectID())
	if p == nil || !p.HasIssueTrackers() {
		return nil
	}
	bindings := p.EffectiveIssueTrackers()
	jiraCount := 0
	for _, b := range bindings {
		if b.Kind == domain.IssueTrackerJira {
			jiraCount++
		}
	}
	var choices []issueTrackerChoice
	if includeAll {
		choices = append(choices, issueTrackerChoice{label: "All trackers", tracker: "", scope: ""})
	}
	choices = append(choices, issueTrackerChoice{label: "Git host", tracker: "git", scope: ""})
	for _, b := range bindings {
		trackerID := string(b.Kind)
		if b.Kind == domain.IssueTrackerJira && jiraCount > 1 {
			if u, err := url.Parse(b.Site); err == nil && u.Host != "" {
				trackerID = strings.ToLower(u.Host)
			}
		}
		for _, scope := range b.Scopes() {
			choices = append(choices, issueTrackerChoice{
				label:   fmt.Sprintf("%s / %s", trackerID, scope),
				tracker: trackerID,
				scope:   scope,
			})
		}
	}
	return choices
}

func (m Model) selectIssueTracker(title string, includeAll bool, next func(tracker, scope string) intent) (Model, tea.Cmd) {
	choices := m.issueTrackerChoices(includeAll)
	if len(choices) == 0 {
		return next("", "")(m)
	}
	items := make([]dialog.Item[intent], 0, len(choices))
	for _, c := range choices {
		choice := c
		items = append(items, option(choice.label, next(choice.tracker, choice.scope)))
	}
	return m.menu(title+" — tracker", m.activeWorkspaceDir(), items)
}

func (m Model) openIssues() (Model, tea.Cmd) {
	target := m.target()
	items := []dialog.Item[intent]{
		option("Search issues", func(m Model) (Model, tea.Cmd) {
			return m.selectIssueTracker("Search issues", true, func(tracker, scope string) intent {
				return func(m Model) (Model, tea.Cmd) {
					return m.hostSearch(func(opts forge.ListOptions) intent {
						return func(m Model) (Model, tea.Cmd) {
							return m.readIssue(forge.IssueRequest{Target: target, Action: "search", Tracker: tracker, Scope: scope, ListOptions: opts})
						}
					})
				}
			})
		}),
		option("Open by key or URL", func(m Model) (Model, tea.Cmd) {
			return m.selectIssueTracker("Open issue", true, func(tracker, scope string) intent {
				return func(m Model) (Model, tea.Cmd) {
					return m.form("Open issue", []dialog.Field{{Label: "Key or URL", Required: true}}, func(v []string) intent {
						return func(m Model) (Model, tea.Cmd) {
							return m.readIssue(forge.IssueRequest{Target: target, Action: "show", Issue: v[0], Tracker: tracker, Scope: scope})
						}
					})
				}
			})
		}),
		option("Create issue", func(m Model) (Model, tea.Cmd) {
			return m.selectIssueTracker("Create issue", false, func(tracker, scope string) intent {
				return func(m Model) (Model, tea.Cmd) {
					return m.editIssue(forge.IssueRequest{Target: target, Action: "create", Tracker: tracker, Scope: scope}, nil)
				}
			})
		}),
	}
	if target.ThreadID != "" {
		items = append(items, option("Linked issues", func(m Model) (Model, tea.Cmd) {
			return m.readIssue(forge.IssueRequest{Target: target, Action: "linked"})
		}))
	}
	return m.menu("Issues", m.activeWorkspaceDir(), items)
}

func (m Model) readIssue(req forge.IssueRequest) (Model, tea.Cmd) {
	return operation(m, "Issues", func(ctx context.Context, b Backend) (forge.IssueResult, error) { return b.Issue(ctx, req) }, func(m Model, result forge.IssueResult) (Model, tea.Cmd) {
		var items []dialog.Item[intent]
		if issue := result.Issue; issue != nil {
			states := issue.States
			items = append(items, option("Details", func(m Model) (Model, tea.Cmd) { return m.details(issue.Title, formatIssueDetails(*issue)), nil }))
			for _, action := range []string{"edit", "comment", "internal note", "transition", "link", "unlink"} {
				next := req
				if issue.URL != "" {
					next.Issue = issue.URL
				}
				next.Action = action
				if action == "edit" {
					next.Title = issue.Title
					next.Body = issue.Body
					next.Labels = slices.Clone(issue.Labels)
					next.Assignees = slices.Clone(issue.Assignees)
				}
				if action == "internal note" {
					next.Action, next.Internal = "comment", true
				}
				items = append(items, option(action, func(m Model) (Model, tea.Cmd) { return m.editIssue(next, states) }))
			}
			var noteLines []string
			if issue.URL != "" {
				noteLines = append(noteLines, issue.URL)
			}
			if issue.State != "" {
				noteLines = append(noteLines, "Status: "+issue.State)
			}
			if len(issue.States) > 0 {
				noteLines = append(noteLines, "Available states: "+strings.Join(issue.States, ", "))
			}
			return m.menu(issue.Key+" "+issue.Title, strings.Join(noteLines, "\n"), items)
		}
		add := func(key, url, title string) {
			item := option(key+" "+title, func(m Model) (Model, tea.Cmd) {
				return m.readIssue(forge.IssueRequest{Action: "show", Target: req.Target, Issue: url, Tracker: req.Tracker, Scope: req.Scope})
			})
			item.Description = url
			items = append(items, item)
		}
		for _, issue := range result.Items {
			add(issue.Key, issue.URL, issue.Title)
		}
		for _, issue := range result.Linked {
			add(issue.Key, issue.URL, issue.Title)
		}
		if result.Next != nil {
			next := req
			next.Cursor = *result.Next
			items = append(items, option("Next page", func(m Model) (Model, tea.Cmd) { return m.readIssue(next) }))
		}
		title := "Search results"
		if req.Action == "linked" {
			title = "Linked issues"
		}
		return m.menuWithEmpty(title, "", "No issues found", items)
	}, nil)
}

func (m Model) editIssue(req forge.IssueRequest, states []string) (Model, tea.Cmd) {
	body := func(next forge.IssueRequest) (Model, tea.Cmd) {
		return m.editBody("Issue "+next.Action, next.Body, func(text string) intent {
			return func(m Model) (Model, tea.Cmd) {
				in := next
				in.Body = text
				if in.Action == "edit" {
					title := in.Title
					desc := in.Body
					labels := slices.Clone(in.Labels)
					if labels == nil {
						labels = []string{}
					}
					assignees := slices.Clone(in.Assignees)
					if assignees == nil {
						assignees = []string{}
					}
					in.Update = &forge.UpdateIssueInput{
						Title:     &title,
						Body:      &desc,
						Labels:    &labels,
						Assignees: &assignees,
					}
				}
				return m.confirmIssue(in, states)
			}
		})
	}
	switch req.Action {
	case "comment":
		return body(req)
	case "create":
		return m.form("Create issue", []dialog.Field{{Label: "Title", Value: req.Title, Required: true}, {Label: "Labels", Value: strings.Join(req.Labels, ",")}, {Label: "Assignees", Value: strings.Join(req.Assignees, ",")}}, func(v []string) intent {
			return func(m Model) (Model, tea.Cmd) {
				next := req
				next.Title, next.Labels, next.Assignees = v[0], csv(v[1]), csv(v[2])
				return body(next)
			}
		})
	case "edit":
		return m.form("Edit issue", []dialog.Field{{Label: "Title", Value: req.Title, Required: true}, {Label: "Labels", Value: strings.Join(req.Labels, ",")}, {Label: "Assignees", Value: strings.Join(req.Assignees, ",")}}, func(v []string) intent {
			return func(m Model) (Model, tea.Cmd) {
				next := req
				next.Title, next.Labels, next.Assignees = v[0], csv(v[1]), csv(v[2])
				return body(next)
			}
		})
	case "transition":
		return m.form("Transition issue", []dialog.Field{{Label: "Target state", Required: true, Value: req.State, Choices: states}}, func(v []string) intent {
			return func(m Model) (Model, tea.Cmd) {
				next := req
				next.State = v[0]
				return m.confirmIssue(next, states)
			}
		})
	}
	return m.confirmIssue(req, states)
}

func (m Model) confirmIssue(req forge.IssueRequest, states []string) (Model, tea.Cmd) {
	title := req.Action + " issue"
	if req.Internal {
		title = "post internal note"
	}
	var targetLines []string
	if req.Tracker != "" || req.Scope != "" {
		targetLines = append(targetLines, "Tracker: "+strings.TrimSpace(req.Tracker+" "+req.Scope))
	}
	if req.Issue != "" {
		targetLines = append(targetLines, "Issue: "+req.Issue)
	} else if dir := m.activeWorkspaceDir(); dir != "" {
		targetLines = append(targetLines, "Workspace: "+dir)
	}
	if req.Title != "" {
		targetLines = append(targetLines, "Title: "+req.Title)
	}
	if len(req.Labels) > 0 {
		targetLines = append(targetLines, "Labels: "+strings.Join(req.Labels, ", "))
	}
	if len(req.Assignees) > 0 {
		targetLines = append(targetLines, "Assignees: "+strings.Join(req.Assignees, ", "))
	}
	if req.State != "" {
		targetLines = append(targetLines, "Target state: "+req.State)
	}
	return m.confirm(title, strings.Join(targetLines, "\n"), func(m Model) (Model, tea.Cmd) {
		return startOperationWithSpec(m, operationSpec[forge.IssueResult]{
			title:      title,
			submitting: true,
			run:        func(ctx context.Context, b Backend) (forge.IssueResult, error) { return b.Issue(ctx, req) },
			onSuccessUI: func(m Model, r forge.IssueResult) (Model, tea.Cmd) {
				return m.details(title, formatIssueResult(req, r)), nil
			},
			onFailureUI: func(m Model, _ forge.IssueResult, err error) (Model, tea.Cmd) {
				return m.submissionFailed(err, func(m Model) (Model, tea.Cmd) { return m.editIssue(req, states) })
			},
			onFailureRecover: func(_ Model, _ forge.IssueResult, err error) *recoveryItem {
				errText := formatError(err)
				detailLines := []string{errText}
				if req.Title != "" {
					detailLines = append(detailLines, "", "Title: "+req.Title)
				}
				if strings.TrimSpace(req.Body) != "" {
					detailLines = append(detailLines, "", strings.TrimSpace(req.Body))
				}
				return &recoveryItem{
					kind:        recoveryKindOperation,
					title:       title,
					target:      cmp.Or(req.Issue, req.Title),
					errText:     errText,
					detail:      strings.Join(detailLines, "\n"),
					actionLabel: "restore",
					restore:     func(m Model) (Model, tea.Cmd) { return m.editIssue(req, states) },
					retry:       func(m Model) (Model, tea.Cmd) { return m.confirmIssue(req, states) },
				}
			},
		})
	})
}
