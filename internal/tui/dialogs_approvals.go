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

func (m Model) openToolApprovals() (Model, tea.Cmd) {
	projectID := m.activeProjectID()
	return operation(m, "Tool approvals", func(ctx context.Context, b Backend) ([]domain.ProjectToolApproval, error) {
		return b.ListProjectToolApprovals(ctx, projectID, "")
	}, func(m Model, approvals []domain.ProjectToolApproval) (Model, tea.Cmd) {
		scope := "All projects"
		if projectID != "" {
			scope = m.projectTitle(projectID)
		}
		if len(approvals) == 0 {
			return m.details("Tool approvals", fmt.Sprintf("No persisted built-in tool approvals for %s.", scope)), nil
		}
		items := make([]dialog.Item[intent], 0, len(approvals)+1)
		items = append(items, option("Reset all approvals", func(m Model) (Model, tea.Cmd) {
			return m.confirm("Reset all tool approvals", fmt.Sprintf("Clear all %d persisted tool approval(s) for %s?", len(approvals), scope), func(m Model) (Model, tea.Cmd) {
				return mutateOperation(m, "Reset tool approvals", func(ctx context.Context, b Backend) (int64, error) {
					return b.ResetProjectToolApprovals(ctx, projectID, "")
				}, func(m Model, count int64) (Model, tea.Cmd) {
					return m, m.setToast(toastSuccess, fmt.Sprintf("Reset %d persisted tool approval(s)", count))
				}, nil)
			})
		}))
		for _, a := range approvals {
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
			item.Key = strings.Join([]string{string(approval.ProjectID), string(approval.ProviderInstanceID), approval.ToolName}, "\x00")
			item.Hint = string(approval.ProviderInstanceID)
			item.Description = fmt.Sprintf("%s · granted %s", m.projectTitle(approval.ProjectID), approval.CreatedAt.Local().Format(time.RFC1123))
			items = append(items, item)
		}
		return m.menu("Tool approvals", scope+" · select an approval to revoke", items)
	}, nil)
}
