package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
)

type toolApprovalsSnapshot struct {
	session []domain.SessionToolApproval
	project []domain.ProjectToolApproval
}

func (m Model) openToolApprovals() (Model, tea.Cmd) {
	projectID := m.activeProjectID()
	return operation(m, "Tool approvals", func(ctx context.Context, b Backend) (toolApprovalsSnapshot, error) {
		sessionApprovals, err := b.ListSessionToolApprovals(ctx, projectID, "")
		if err != nil {
			return toolApprovalsSnapshot{}, err
		}
		projectApprovals, err := b.ListProjectToolApprovals(ctx, projectID, "")
		if err != nil {
			return toolApprovalsSnapshot{}, err
		}
		return toolApprovalsSnapshot{
			session: sessionApprovals,
			project: projectApprovals,
		}, nil
	}, func(m Model, snap toolApprovalsSnapshot) (Model, tea.Cmd) {
		scope := "All projects"
		if projectID != "" {
			scope = m.projectTitle(projectID)
		}
		total := len(snap.session) + len(snap.project)
		if total == 0 {
			return m.details("Tool approvals", fmt.Sprintf("No active session or persisted project built-in tool approvals for %s.", scope)), nil
		}
		items := make([]dialog.Item[intent], 0, total+1)
		sessionCount := len(snap.session)
		projectCount := len(snap.project)
		items = append(items, option("Reset all approvals", func(m Model) (Model, tea.Cmd) {
			return m.confirm(
				"Reset all tool approvals",
				fmt.Sprintf("Clear all %d tool approval(s) (%d session, %d project) for %s?", total, sessionCount, projectCount, scope),
				func(m Model) (Model, tea.Cmd) {
					return mutateOperation(m, "Reset tool approvals", func(ctx context.Context, b Backend) (int64, error) {
						return b.ResetProjectToolApprovals(ctx, projectID, "")
					}, func(m Model, count int64) (Model, tea.Cmd) {
						var msg string
						switch {
						case sessionCount > 0 && count > 0:
							msg = fmt.Sprintf("Reset %d session and %d persisted tool approval(s)", sessionCount, count)
						case sessionCount > 0:
							msg = fmt.Sprintf("Reset %d session tool approval(s)", sessionCount)
						default:
							msg = fmt.Sprintf("Reset %d persisted tool approval(s)", count)
						}
						return m, m.setToast(toastSuccess, msg)
					}, nil)
				},
			)
		}))
		for _, s := range snap.session {
			approval := s
			item := option(approval.ToolName, func(m Model) (Model, tea.Cmd) {
				detail := fmt.Sprintf("Revoke session approval for %s (%s) in %s?", approval.ToolName, approval.ProviderInstanceID, m.projectTitle(approval.ProjectID))
				return m.confirm("Revoke tool approval", detail, func(m Model) (Model, tea.Cmd) {
					return mutateOperation(m, "Revoke tool approval", func(ctx context.Context, b Backend) (bool, error) {
						return b.RevokeSessionToolApproval(ctx, approval.SessionID, approval.ToolName)
					}, func(m Model, revoked bool) (Model, tea.Cmd) {
						if !revoked {
							return m, m.setToast(toastInfo, fmt.Sprintf("Session approval for %s was already removed", approval.ToolName))
						}
						next, cmd := m.openToolApprovals()
						return next, tea.Batch(cmd, next.setToast(toastSuccess, fmt.Sprintf("Revoked session approval %s (%s)", approval.ToolName, approval.ProviderInstanceID)))
					}, nil)
				})
			})
			item.Key = strings.Join([]string{"session", string(approval.SessionID), approval.ToolName}, "\x00")
			if approval.ProviderInstanceID != "" {
				item.Hint = fmt.Sprintf("session · %s", approval.ProviderInstanceID)
			} else {
				item.Hint = "session"
			}
			if !approval.CreatedAt.IsZero() {
				item.Description = fmt.Sprintf("%s · session · granted %s", m.projectTitle(approval.ProjectID), approval.CreatedAt.Local().Format(time.RFC1123))
			} else {
				item.Description = fmt.Sprintf("%s · session", m.projectTitle(approval.ProjectID))
			}
			items = append(items, item)
		}
		for _, a := range snap.project {
			approval := a
			item := option(approval.ToolName, func(m Model) (Model, tea.Cmd) {
				detail := fmt.Sprintf("Revoke persisted approval for %s (%s) in %s?", approval.ToolName, approval.ProviderInstanceID, m.projectTitle(approval.ProjectID))
				return m.confirm("Revoke tool approval", detail, func(m Model) (Model, tea.Cmd) {
					return mutateOperation(m, "Revoke tool approval", func(ctx context.Context, b Backend) (bool, error) {
						return b.RevokeProjectToolApproval(ctx, approval.ProjectID, approval.ProviderInstanceID, approval.ToolName)
					}, func(m Model, revoked bool) (Model, tea.Cmd) {
						if !revoked {
							return m, m.setToast(toastInfo, fmt.Sprintf("Approval for %s was already removed", approval.ToolName))
						}
						next, cmd := m.openToolApprovals()
						return next, tea.Batch(cmd, next.setToast(toastSuccess, fmt.Sprintf("Revoked %s (%s)", approval.ToolName, approval.ProviderInstanceID)))
					}, nil)
				})
			})
			item.Key = strings.Join([]string{"project", string(approval.ProjectID), string(approval.ProviderInstanceID), approval.ToolName}, "\x00")
			if approval.ProviderInstanceID != "" {
				item.Hint = fmt.Sprintf("project · %s", approval.ProviderInstanceID)
			} else {
				item.Hint = "project"
			}
			item.Description = fmt.Sprintf("%s · project · granted %s", m.projectTitle(approval.ProjectID), approval.CreatedAt.Local().Format(time.RFC1123))
			items = append(items, item)
		}
		return m.menu("Tool approvals", scope+" · select an approval to revoke", items)
	}, nil)
}
