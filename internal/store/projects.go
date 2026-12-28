package store

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

type ProjectStore struct {
	exec           dbExecutor
	projectVersion *atomic.Uint64
}

func (s *ProjectStore) Upsert(ctx context.Context, p domain.Project) error {
	if p.ID == "" {
		return fmt.Errorf("project store upsert: empty project id")
	}
	now := time.Now().UTC()
	if p.CreatedAt.IsZero() {
		p.CreatedAt = now
	}
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = now
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("project store marshal: %w", err)
	}
	_, err = s.exec.ExecContext(
		ctx,
		`INSERT INTO projects (
			project_id, title, workspace_root, payload_json,
			created_at, updated_at, archived_at, deleted_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(project_id) DO UPDATE SET
			title = excluded.title,
			workspace_root = excluded.workspace_root,
			payload_json = excluded.payload_json,
			updated_at = excluded.updated_at,
			archived_at = excluded.archived_at,
			deleted_at = excluded.deleted_at`,
		string(p.ID), p.Title, p.WorkspaceRoot, string(raw),
		formatTime(p.CreatedAt), formatTime(p.UpdatedAt),
		formatNullTime(p.ArchivedAt), formatNullTime(p.DeletedAt),
	)
	if err != nil {
		return fmt.Errorf("project store upsert (%s): %w", p.ID, err)
	}
	if err := s.syncRepositories(ctx, p.ID, p.Repositories); err != nil {
		return err
	}
	if s.projectVersion != nil {
		s.projectVersion.Add(1)
	}
	return nil
}

func (s *ProjectStore) UpdateActive(ctx context.Context, p domain.Project) (bool, error) {
	if p.ID == "" {
		return false, fmt.Errorf("project store update active: empty project id")
	}
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = time.Now().UTC()
	}
	p.DeletedAt = nil
	raw, err := json.Marshal(p)
	if err != nil {
		return false, fmt.Errorf("project store marshal: %w", err)
	}
	updated, err := execAffectedOne(
		ctx, s.exec, fmt.Sprintf("project store update active (%s)", p.ID),
		`UPDATE projects
		SET title = ?, workspace_root = ?, payload_json = ?, updated_at = ?, archived_at = ?
		WHERE project_id = ? AND deleted_at IS NULL`,
		p.Title, p.WorkspaceRoot, string(raw),
		formatTime(p.UpdatedAt), formatNullTime(p.ArchivedAt), string(p.ID),
	)
	if err != nil || !updated {
		return updated, err
	}
	if err := s.syncRepositories(ctx, p.ID, p.Repositories); err != nil {
		return true, err
	}
	if s.projectVersion != nil {
		s.projectVersion.Add(1)
	}
	return true, nil
}

func (s *ProjectStore) syncRepositories(ctx context.Context, projectID domain.ProjectID, repos []domain.ProjectRepository) error {
	if _, err := s.exec.ExecContext(ctx, "DELETE FROM project_repositories WHERE project_id = ?", string(projectID)); err != nil {
		return fmt.Errorf("project store clear repositories (%s): %w", projectID, err)
	}
	for _, repo := range repos {
		if repo.Path == "" {
			continue
		}
		tracked := 0
		if repo.Tracked {
			tracked = 1
		}
		if _, err := s.exec.ExecContext(
			ctx,
			`INSERT INTO project_repositories (project_id, name, repo_path, tracked)
			VALUES (?, ?, ?, ?)
			ON CONFLICT(project_id, repo_path) DO UPDATE SET name = excluded.name, tracked = excluded.tracked`,
			string(projectID), repo.Name, repo.Path, tracked,
		); err != nil {
			return fmt.Errorf("project store upsert repository (%s, %s): %w", projectID, repo.Path, err)
		}
	}
	return nil
}

func (s *ProjectStore) Get(
	ctx context.Context,
	id domain.ProjectID,
	includeDeleted bool,
) (domain.Project, bool, error) {
	query := "SELECT payload_json FROM projects WHERE project_id = ?"
	if !includeDeleted {
		query += " AND deleted_at IS NULL"
	}
	return queryOne(ctx, s.exec, fmt.Sprintf("project store get (%s)", id), scanJSON[domain.Project](nil), query, string(id))
}

func (s *ProjectStore) FindActiveByWorkspaceRoot(
	ctx context.Context,
	workspaceRoot string,
) (domain.Project, bool, error) {
	return queryOne(
		ctx, s.exec, "project store find by root", scanJSON[domain.Project](nil),
		"SELECT payload_json FROM projects WHERE workspace_root = ? AND deleted_at IS NULL LIMIT 1",
		workspaceRoot,
	)
}

func (s *ProjectStore) List(ctx context.Context, includeDeleted bool) ([]domain.Project, error) {
	var where []string
	if !includeDeleted {
		where = append(where, "deleted_at IS NULL")
	}
	query, args := buildSelect("SELECT payload_json FROM projects", where, "created_at ASC, project_id ASC", 0, nil)
	return queryRows(ctx, s.exec, "project store list", scanJSON[domain.Project](nil), query, args...)
}

func (s *ProjectStore) SoftDelete(ctx context.Context, id domain.ProjectID, deletedAt time.Time) error {
	p, ok, err := s.Get(ctx, id, false)
	if err != nil || !ok {
		return err
	}
	ts := deletedAt.UTC()
	p.DeletedAt = &ts
	p.UpdatedAt = ts
	raw, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("project store marshal: %w", err)
	}
	_, err = s.exec.ExecContext(
		ctx,
		`UPDATE projects SET payload_json = ?, updated_at = ?, deleted_at = ? WHERE project_id = ? AND deleted_at IS NULL`,
		string(raw), formatTime(ts), formatTime(ts), string(id),
	)
	if err != nil {
		return fmt.Errorf("project store soft delete (%s): %w", id, err)
	}
	if _, err := s.exec.ExecContext(ctx, `DELETE FROM project_tool_approvals WHERE project_id = ?`, string(id)); err != nil {
		return fmt.Errorf("project store clear tool approvals (%s): %w", id, err)
	}
	return nil
}
