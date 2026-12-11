package store

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/tyk-swe/xocode/internal/domain"
)

type ProjectionStore struct {
	exec dbExecutor
}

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

func (s *ProjectionStore) Upsert(
	ctx context.Context,
	proj domain.ThreadProjection,
	lastSequence int64,
) error {
	if proj.Thread.ID == "" {
		return fmt.Errorf("projection store upsert: empty thread id")
	}
	proj.UpdatedAt = nowOrUTC(proj.UpdatedAt)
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
		nullStringPtr(proj.Thread.Lineage.ParentThreadID),
		nullStringPtr(proj.Thread.Lineage.RelationshipToParent),
		wfStep,
		string(shell.Status),
		nullString(proj.Thread.WorktreePath),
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

func (s *ProjectionStore) Get(
	ctx context.Context,
	threadID domain.ThreadID,
) (domain.ThreadProjection, bool, error) {
	return queryOne(
		ctx, s.exec, fmt.Sprintf("projection store get (%s)", threadID),
		scanJSON[domain.ThreadProjection](nil),
		"SELECT projection_json FROM thread_projections WHERE thread_id = ?",
		string(threadID),
	)
}

func (s *ProjectionStore) ListLiveThreadIDs(ctx context.Context) ([]domain.ThreadID, error) {
	return queryRows(
		ctx, s.exec, "projection store list live thread ids",
		scanStringID[domain.ThreadID],
		"SELECT thread_id FROM thread_projections WHERE deleted_at IS NULL ORDER BY updated_at DESC, thread_id ASC",
	)
}

func (s *ProjectionStore) ListDeletedThreadIDsWithEventsBesides(ctx context.Context, keep ...domain.EventType) ([]domain.ThreadID, error) {
	args := make([]any, len(keep))
	for i, eventType := range keep {
		args[i] = string(eventType)
	}
	return queryRows(
		ctx, s.exec, "projection store list deleted thread ids with history",
		scanStringID[domain.ThreadID],
		`SELECT p.thread_id FROM thread_projections p
		WHERE p.deleted_at IS NOT NULL AND EXISTS (
			SELECT 1 FROM events e WHERE e.thread_id = p.thread_id AND e.event_type NOT IN (`+placeholders(len(keep))+`)
		)
		ORDER BY p.thread_id`,
		args...,
	)
}

func (s *ProjectionStore) ListShells(
	ctx context.Context,
	filter ThreadListFilter,
) ([]domain.ThreadShell, error) {
	query, args := filter.selectThreads("shell_json")
	return queryRows(ctx, s.exec, "projection store list shells", scanJSON[domain.ThreadShell](nil), query, args...)
}

func (filter ThreadListFilter) selectThreads(columns string) (string, []any) {
	var where []string
	var args []any

	if !filter.IncludeDeleted {
		where = append(where, "deleted_at IS NULL")
	}
	if !filter.IncludeArchived {
		where = append(where, "archived_at IS NULL")
	}
	if !filter.IncludeSubagents {
		where = append(where, "(relationship_to_parent IS NULL OR relationship_to_parent != 'subagent')", "workflow_step = 0")
	}
	if filter.ProjectID != "" {
		where, args = append(where, "project_id = ?"), append(args, string(filter.ProjectID))
	}
	if filter.ParentThreadID != "" {
		where, args = append(where, "parent_thread_id = ?"), append(args, string(filter.ParentThreadID))
	}
	if filter.RootThreadID != "" {
		where, args = append(where, "root_thread_id = ?"), append(args, string(filter.RootThreadID))
	}
	if filter.ThreadID != "" {
		where, args = append(where, "thread_id = ?"), append(args, string(filter.ThreadID))
	}
	if filter.Busy {
		where = append(where, "(json_extract(shell_json, '$.activeRunId') IS NOT NULL OR "+
			"json_extract(shell_json, '$.queuedRunCount') > COALESCE(json_extract(shell_json, '$.heldQueuedRunCount'), 0) OR "+
			"COALESCE(json_extract(shell_json, '$.runningTaskCount'), 0) > 0 OR "+
			"COALESCE(json_extract(shell_json, '$.runningNativeCount'), 0) > 0)")
	}
	if filter.WorktreePath != "" {
		where, args = append(where, "worktree_path = ?"), append(args, filter.WorktreePath)
	}

	return buildSelect("SELECT "+columns+" FROM thread_projections", where, "updated_at DESC, thread_id ASC", filter.Limit, args)
}

func (s *ProjectionStore) ListAllProjections(ctx context.Context) ([]domain.ThreadProjection, error) {
	return queryRows(
		ctx, s.exec, "projection store list all",
		scanJSON[domain.ThreadProjection](nil),
		"SELECT projection_json FROM thread_projections WHERE deleted_at IS NULL ORDER BY updated_at DESC",
	)
}

func (s *ProjectionStore) Delete(ctx context.Context, threadID domain.ThreadID) error {
	if _, err := s.exec.ExecContext(ctx, "DELETE FROM thread_projections WHERE thread_id = ?", string(threadID)); err != nil {
		return fmt.Errorf("projection store delete (%s): %w", threadID, err)
	}
	return nil
}
