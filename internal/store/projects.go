package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

// ProjectStore persists local workspace projects.
type ProjectStore struct {
	exec dbExecutor
}

// Upsert inserts or updates a Project row.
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
	return nil
}

// Get loads a project by ID.
func (s *ProjectStore) Get(
	ctx context.Context,
	id domain.ProjectID,
	includeDeleted bool,
) (domain.Project, bool, error) {
	query := "SELECT payload_json FROM projects WHERE project_id = ?"
	if !includeDeleted {
		query += " AND deleted_at IS NULL"
	}
	var raw string
	err := s.exec.QueryRowContext(ctx, query, string(id)).Scan(&raw)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.Project{}, false, nil
		}
		return domain.Project{}, false, fmt.Errorf("project store get (%s): %w", id, err)
	}
	var p domain.Project
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return domain.Project{}, false, fmt.Errorf("project store unmarshal (%s): %w", id, err)
	}
	return p, true, nil
}

// FindActiveByWorkspaceRoot finds a non-deleted project matching workspaceRoot exactly.
func (s *ProjectStore) FindActiveByWorkspaceRoot(
	ctx context.Context,
	workspaceRoot string,
) (domain.Project, bool, error) {
	var raw string
	err := s.exec.QueryRowContext(
		ctx,
		"SELECT payload_json FROM projects WHERE workspace_root = ? AND deleted_at IS NULL LIMIT 1",
		workspaceRoot,
	).Scan(&raw)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.Project{}, false, nil
		}
		return domain.Project{}, false, fmt.Errorf("project store find by root: %w", err)
	}
	var p domain.Project
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return domain.Project{}, false, fmt.Errorf("project store unmarshal: %w", err)
	}
	return p, true, nil
}

// List returns projects ordered by created_at ASC.
func (s *ProjectStore) List(ctx context.Context, includeDeleted bool) ([]domain.Project, error) {
	query := "SELECT payload_json FROM projects"
	if !includeDeleted {
		query += " WHERE deleted_at IS NULL"
	}
	query += " ORDER BY created_at ASC, project_id ASC"
	rows, err := s.exec.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("project store list: %w", err)
	}
	defer rows.Close()

	var out []domain.Project
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("project store scan: %w", err)
		}
		var p domain.Project
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return nil, fmt.Errorf("project store unmarshal: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("project store iterate: %w", err)
	}
	return out, nil
}

// SoftDelete marks a project as deleted.
func (s *ProjectStore) SoftDelete(ctx context.Context, id domain.ProjectID, deletedAt time.Time) error {
	p, ok, err := s.Get(ctx, id, true)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	ts := deletedAt.UTC()
	p.DeletedAt = &ts
	p.UpdatedAt = ts
	return s.Upsert(ctx, p)
}
