package tui

import (
	"context"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
)

func (m Model) openIssues() (Model, tea.Cmd) {
	target := m.target()
	items := []dialog.Item[intent]{
		option("Search issues", func(m Model) (Model, tea.Cmd) {
			return m.hostSearch(func(opts forge.ListOptions) intent {
				return func(m Model) (Model, tea.Cmd) {
					return m.readIssue(forge.IssueRequest{Target: target, Action: "search", ListOptions: opts})
				}
			})
		}),
		option("Open by key or URL", func(m Model) (Model, tea.Cmd) {
			return m.form("Open issue", []dialog.Field{{Label: "Key or URL", Required: true}}, func(v []string) intent {
				return func(m Model) (Model, tea.Cmd) {
					return m.readIssue(forge.IssueRequest{Target: target, Action: "show", Issue: v[0]})
				}
			})
		}),
		option("Create issue", func(m Model) (Model, tea.Cmd) {
			return m.editIssue(forge.IssueRequest{Target: target, Action: "create"}, nil)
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
			for _, action := range []string{"comment", "internal note", "transition", "link", "unlink"} {
				next := req
				if issue.URL != "" {
					next.Issue = issue.URL
				}
				next.Action = action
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
				return m.readIssue(forge.IssueRequest{Action: "show", Target: req.Target, Issue: url})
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
	if req.Issue != "" {
		targetLines = append(targetLines, "Issue: "+req.Issue)
	} else if dir := m.activeWorkspaceDir(); dir != "" {
		targetLines = append(targetLines, "Workspace: "+dir)
	}
	if req.Title != "" {
		targetLines = append(targetLines, "Title: "+req.Title)
	}
	if req.State != "" {
		targetLines = append(targetLines, "Target state: "+req.State)
	}
	return m.confirm(title, strings.Join(targetLines, "\n"), func(m Model) (Model, tea.Cmd) {
		return operation(m, title, func(ctx context.Context, b Backend) (forge.IssueResult, error) { return b.Issue(ctx, req) }, func(m Model, r forge.IssueResult) (Model, tea.Cmd) {
			return m.details(title, formatIssueResult(req, r)), nil
		}, func(m Model, _ forge.IssueResult, err error) (Model, tea.Cmd) {
			return m.submissionFailed(err, func(m Model) (Model, tea.Cmd) { return m.editIssue(req, states) })
		})
	})
}
