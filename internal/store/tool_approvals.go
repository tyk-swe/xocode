package store

import (
	"context"
	"fmt"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
)

type ToolApprovalStore struct {
	exec dbExecutor
}

func (s *ToolApprovalStore) Grant(ctx context.Context, approval domain.ProjectToolApproval) error {
	projectID := strings.TrimSpace(string(approval.ProjectID))
	providerInstanceID := strings.TrimSpace(string(approval.ProviderInstanceID))
	toolName := strings.TrimSpace(approval.ToolName)
	if projectID == "" {
		return fmt.Errorf("tool approval store grant: project_id is required")
	}
	if providerInstanceID == "" {
		return fmt.Errorf("tool approval store grant: provider_instance_id is required")
	}
	if toolName == "" {
		return fmt.Errorf("tool approval store grant: tool_name is required")
	}
	createdAt := nowOrUTC(approval.CreatedAt)
	_, err := s.exec.ExecContext(
		ctx,
		`INSERT INTO project_tool_approvals (
			project_id, provider_instance_id, tool_name, thread_id, created_at
		) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(project_id, provider_instance_id, tool_name) DO UPDATE SET
			thread_id = excluded.thread_id,
			created_at = excluded.created_at`,
		projectID,
		providerInstanceID,
		toolName,
		strings.TrimSpace(string(approval.ThreadID)),
		formatTime(createdAt),
	)
	if err != nil {
		return fmt.Errorf("tool approval store grant: %w", err)
	}
	return nil
}

func (s *ToolApprovalStore) Has(
	ctx context.Context,
	projectID domain.ProjectID,
	providerInstanceID domain.ProviderInstanceID,
	toolName string,
) (bool, error) {
	pid := strings.TrimSpace(string(projectID))
	prov := strings.TrimSpace(string(providerInstanceID))
	tool := strings.TrimSpace(toolName)
	if pid == "" || prov == "" || tool == "" {
		return false, nil
	}
	_, found, err := queryOne(
		ctx, s.exec, "tool approval store has",
		func(r rowScanner) (int, error) {
			var v int
			return v, r.Scan(&v)
		},
		`SELECT 1 FROM project_tool_approvals
			WHERE project_id = ? AND provider_instance_id = ? AND tool_name = ?`,
		pid, prov, tool,
	)
	return found, err
}

func (s *ToolApprovalStore) List(
	ctx context.Context,
	projectID domain.ProjectID,
	providerInstanceID domain.ProviderInstanceID,
) ([]domain.ProjectToolApproval, error) {
	var (
		where []string
		args  []any
	)
	if pid := strings.TrimSpace(string(projectID)); pid != "" {
		where = append(where, "project_id = ?")
		args = append(args, pid)
	}
	if prov := strings.TrimSpace(string(providerInstanceID)); prov != "" {
		where = append(where, "provider_instance_id = ?")
		args = append(args, prov)
	}
	query, queryArgs := buildSelect(
		`SELECT project_id, provider_instance_id, tool_name, thread_id, created_at
			FROM project_tool_approvals`,
		where, "created_at DESC, project_id ASC, provider_instance_id ASC, tool_name ASC", 0, args,
	)
	return queryRows(ctx, s.exec, "tool approval store list", scanProjectToolApproval, query, queryArgs...)
}

func (s *ToolApprovalStore) Revoke(
	ctx context.Context,
	projectID domain.ProjectID,
	providerInstanceID domain.ProviderInstanceID,
	toolName string,
) (bool, error) {
	pid := strings.TrimSpace(string(projectID))
	prov := strings.TrimSpace(string(providerInstanceID))
	tool := strings.TrimSpace(toolName)
	if pid == "" || prov == "" || tool == "" {
		return false, nil
	}
	return execAffectedOne(
		ctx, s.exec, "tool approval store revoke",
		`DELETE FROM project_tool_approvals
			WHERE project_id = ? AND provider_instance_id = ? AND tool_name = ?`,
		pid, prov, tool,
	)
}

func (s *ToolApprovalStore) ResetAll(
	ctx context.Context,
	projectID domain.ProjectID,
	providerInstanceID domain.ProviderInstanceID,
) (int64, error) {
	var (
		where []string
		args  []any
	)
	if pid := strings.TrimSpace(string(projectID)); pid != "" {
		where = append(where, "project_id = ?")
		args = append(args, pid)
	}
	if prov := strings.TrimSpace(string(providerInstanceID)); prov != "" {
		where = append(where, "provider_instance_id = ?")
		args = append(args, prov)
	}
	query := "DELETE FROM project_tool_approvals"
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	res, err := s.exec.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("tool approval store reset all: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("tool approval store reset all rows affected: %w", err)
	}
	return n, nil
}

func scanProjectToolApproval(r rowScanner) (domain.ProjectToolApproval, error) {
	var (
		projectID, providerInstanceID, toolName, threadID, createdAtStr string
	)
	if err := r.Scan(&projectID, &providerInstanceID, &toolName, &threadID, &createdAtStr); err != nil {
		return domain.ProjectToolApproval{}, err
	}
	createdAt, err := parseTime(createdAtStr)
	if err != nil {
		return domain.ProjectToolApproval{}, fmt.Errorf("parse created_at: %w", err)
	}
	return domain.ProjectToolApproval{
		ProjectID:          domain.ProjectID(projectID),
		ProviderInstanceID: domain.ProviderInstanceID(providerInstanceID),
		ToolName:           toolName,
		ThreadID:           domain.ThreadID(threadID),
		CreatedAt:          createdAt,
	}, nil
}
