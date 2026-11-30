package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

// ProjectionStore stores materialized ThreadProjections and lightweight ThreadShells.
type ProjectionStore struct {
	exec dbExecutor
}

// ThreadListFilter filters thread shell queries.
type ThreadListFilter struct {
	ProjectID        domain.ProjectID
	ThreadID         domain.ThreadID
	Busy             bool
	ParentThreadID   domain.ThreadID
	RootThreadID     domain.ThreadID
	WorktreePath     string
	IncludeArchived  bool
	IncludeDeleted   bool
	IncludeSubagents bool
	Limit            int
}

// Upsert writes or updates a ThreadProjection and its derived ThreadShell.
func (s *ProjectionStore) Upsert(
	ctx context.Context,
	proj domain.ThreadProjection,
	lastSequence int64,
) error {
	if proj.Thread.ID == "" {
		return fmt.Errorf("projection store upsert: empty thread id")
	}
	if proj.UpdatedAt.IsZero() {
		proj.UpdatedAt = time.Now().UTC()
	}
	if proj.Thread.Lineage.RootThreadID == "" {
		proj.Thread.Lineage.RootThreadID = proj.Thread.ID
	}

	shell := domain.BuildThreadShell(proj)
	shellBytes, err := json.Marshal(shell)
	if err != nil {
		return fmt.Errorf("projection store marshal shell: %w", err)
	}
	projBytes, err := json.Marshal(proj)
	if err != nil {
		return fmt.Errorf("projection store marshal projection: %w", err)
	}

	var parentID, rel, wt sql.NullString
	if proj.Thread.Lineage.ParentThreadID != nil && *proj.Thread.Lineage.ParentThreadID != "" {
		parentID = sql.NullString{String: string(*proj.Thread.Lineage.ParentThreadID), Valid: true}
	}
	if proj.Thread.Lineage.RelationshipToParent != nil && *proj.Thread.Lineage.RelationshipToParent != "" {
		rel = sql.NullString{String: string(*proj.Thread.Lineage.RelationshipToParent), Valid: true}
	}
	if proj.Thread.WorktreePath != "" {
		wt = sql.NullString{String: proj.Thread.WorktreePath, Valid: true}
	}
	wfStep := 0
	if proj.Thread.Lineage.WorkflowStep {
		wfStep = 1
	}

	_, err = s.exec.ExecContext(
		ctx,
		`INSERT INTO thread_projections (
			thread_id, project_id, root_thread_id, parent_thread_id,
			relationship_to_parent, workflow_step, status, worktree_path,
			last_sequence, shell_json, projection_json,
			created_at, updated_at, archived_at, deleted_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(thread_id) DO UPDATE SET
			project_id = excluded.project_id,
			root_thread_id = excluded.root_thread_id,
			parent_thread_id = excluded.parent_thread_id,
			relationship_to_parent = excluded.relationship_to_parent,
			workflow_step = excluded.workflow_step,
			status = excluded.status,
			worktree_path = excluded.worktree_path,
			last_sequence = MAX(thread_projections.last_sequence, excluded.last_sequence),
			shell_json = excluded.shell_json,
			projection_json = excluded.projection_json,
			updated_at = excluded.updated_at,
			archived_at = excluded.archived_at,
			deleted_at = excluded.deleted_at`,
		string(proj.Thread.ID),
		string(proj.Thread.ProjectID),
		string(proj.Thread.Lineage.RootThreadID),
		parentID,
		rel,
		wfStep,
		string(shell.Status),
		wt,
		lastSequence,
		string(shellBytes),
		string(projBytes),
		formatTime(proj.Thread.CreatedAt),
		formatTime(proj.UpdatedAt),
		formatNullTime(proj.Thread.ArchivedAt),
		formatNullTime(proj.Thread.DeletedAt),
	)
	if err != nil {
		return fmt.Errorf("projection store upsert (%s): %w", proj.Thread.ID, err)
	}
	return nil
}

func (s *ProjectionStore) ReferencedByLiveThread(ctx context.Context, token string) (bool, error) {
	var referenced bool
	err := s.exec.QueryRowContext(ctx,
		"SELECT EXISTS (SELECT 1 FROM thread_projections WHERE deleted_at IS NULL AND instr(projection_json, ?) > 0)",
		token,
	).Scan(&referenced)
	if err != nil {
		return false, fmt.Errorf("store: look up references to %s: %w", token, err)
	}
	return referenced, nil
}

// Get loads the full ThreadProjection for threadID.
func (s *ProjectionStore) Get(
	ctx context.Context,
	threadID domain.ThreadID,
) (domain.ThreadProjection, bool, error) {
	var raw string
	err := s.exec.QueryRowContext(
		ctx,
		"SELECT projection_json FROM thread_projections WHERE thread_id = ?",
		string(threadID),
	).Scan(&raw)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.ThreadProjection{}, false, nil
		}
		return domain.ThreadProjection{}, false, fmt.Errorf("projection store get (%s): %w", threadID, err)
	}
	var proj domain.ThreadProjection
	if err := json.Unmarshal([]byte(raw), &proj); err != nil {
		return domain.ThreadProjection{}, false, fmt.Errorf("projection store unmarshal (%s): %w", threadID, err)
	}
	return proj, true, nil
}

// GetShell loads the lightweight ThreadShell for threadID.
func (s *ProjectionStore) GetShell(
	ctx context.Context,
	threadID domain.ThreadID,
) (domain.ThreadShell, bool, error) {
	var raw string
	err := s.exec.QueryRowContext(
		ctx,
		"SELECT shell_json FROM thread_projections WHERE thread_id = ?",
		string(threadID),
	).Scan(&raw)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.ThreadShell{}, false, nil
		}
		return domain.ThreadShell{}, false, fmt.Errorf("projection store get shell (%s): %w", threadID, err)
	}
	var shell domain.ThreadShell
	if err := json.Unmarshal([]byte(raw), &shell); err != nil {
		return domain.ThreadShell{}, false, fmt.Errorf("projection store unmarshal shell (%s): %w", threadID, err)
	}
	return shell, true, nil
}

// ListShells returns thread shells ordered by updated_at DESC.
func (s *ProjectionStore) ListShells(
	ctx context.Context,
	filter ThreadListFilter,
) ([]domain.ThreadShell, error) {
	var where []string
	var args []any

	if !filter.IncludeDeleted {
		where = append(where, "deleted_at IS NULL")
	}
	if !filter.IncludeArchived {
		where = append(where, "archived_at IS NULL")
	}
	if !filter.IncludeSubagents {
		where = append(where, "(relationship_to_parent IS NULL OR relationship_to_parent != 'subagent')")
		where = append(where, "workflow_step = 0")
	}
	if filter.ProjectID != "" {
		where = append(where, "project_id = ?")
		args = append(args, string(filter.ProjectID))
	}
	if filter.ParentThreadID != "" {
		where = append(where, "parent_thread_id = ?")
		args = append(args, string(filter.ParentThreadID))
	}
	if filter.RootThreadID != "" {
		where = append(where, "root_thread_id = ?")
		args = append(args, string(filter.RootThreadID))
	}
	if filter.ThreadID != "" {
		where = append(where, "thread_id = ?")
		args = append(args, string(filter.ThreadID))
	}
	if filter.Busy {
		where = append(where, "(json_extract(shell_json, '$.activeRunId') IS NOT NULL OR "+
			"json_extract(shell_json, '$.queuedRunCount') > COALESCE(json_extract(shell_json, '$.heldQueuedRunCount'), 0) OR "+
			"COALESCE(json_extract(shell_json, '$.runningTaskCount'), 0) > 0 OR "+
			"COALESCE(json_extract(shell_json, '$.runningNativeCount'), 0) > 0)")
	}
	if filter.WorktreePath != "" {
		where = append(where, "worktree_path = ?")
		args = append(args, filter.WorktreePath)
	}

	var b strings.Builder
	b.WriteString("SELECT shell_json FROM thread_projections")
	if len(where) > 0 {
		b.WriteString(" WHERE ")
		b.WriteString(strings.Join(where, " AND "))
	}
	b.WriteString(" ORDER BY updated_at DESC, thread_id ASC")
	if filter.Limit > 0 {
		b.WriteString(" LIMIT ?")
		args = append(args, filter.Limit)
	}

	rows, err := s.exec.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("projection store list shells: %w", err)
	}
	defer rows.Close()

	var out []domain.ThreadShell
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("projection store scan shell: %w", err)
		}
		var shell domain.ThreadShell
		if err := json.Unmarshal([]byte(raw), &shell); err != nil {
			return nil, fmt.Errorf("projection store unmarshal shell: %w", err)
		}
		out = append(out, shell)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("projection store iterate shells: %w", err)
	}
	return out, nil
}

// ListAllProjections returns all non-deleted ThreadProjections (including subagents),
// used by startup crash recovery to settle interrupted sessions, runs, and pending requests.
func (s *ProjectionStore) ListAllProjections(ctx context.Context) ([]domain.ThreadProjection, error) {
	rows, err := s.exec.QueryContext(
		ctx,
		"SELECT projection_json FROM thread_projections WHERE deleted_at IS NULL ORDER BY updated_at DESC",
	)
	if err != nil {
		return nil, fmt.Errorf("projection store list all: %w", err)
	}
	defer rows.Close()

	var out []domain.ThreadProjection
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("projection store scan: %w", err)
		}
		var proj domain.ThreadProjection
		if err := json.Unmarshal([]byte(raw), &proj); err != nil {
			return nil, fmt.Errorf("projection store unmarshal: %w", err)
		}
		out = append(out, proj)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("projection store iterate: %w", err)
	}
	return out, nil
}

// Delete hard-deletes a thread projection row.
func (s *ProjectionStore) Delete(ctx context.Context, threadID domain.ThreadID) error {
	_, err := s.exec.ExecContext(
		ctx,
		"DELETE FROM thread_projections WHERE thread_id = ?",
		string(threadID),
	)
	if err != nil {
		return fmt.Errorf("projection store delete (%s): %w", threadID, err)
	}
	return nil
}
