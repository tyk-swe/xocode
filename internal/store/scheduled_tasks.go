package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

type ScheduledTaskStore struct {
	exec dbExecutor
}

func taskHookID(task domain.ScheduledTask) any {
	if task.Schedule.Webhook == nil || task.Schedule.Webhook.HookID == "" {
		return nil
	}
	return task.Schedule.Webhook.HookID
}

func (s *ScheduledTaskStore) Upsert(ctx context.Context, task domain.ScheduledTask) error {
	if task.ID == "" {
		return fmt.Errorf("scheduled task store upsert: empty task id")
	}
	now := time.Now().UTC()
	if task.CreatedAt.IsZero() {
		task.CreatedAt = now
	}
	if task.UpdatedAt.IsZero() {
		task.UpdatedAt = now
	}
	raw, err := json.Marshal(task)
	if err != nil {
		return fmt.Errorf("scheduled task store marshal: %w", err)
	}
	enabled := 0
	if task.Enabled {
		enabled = 1
	}
	_, err = s.exec.ExecContext(
		ctx,
		`INSERT INTO scheduled_tasks (
			task_id, project_id, bound_thread_id, enabled, next_run_at, hook_id, payload_json, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(task_id) DO UPDATE SET
			project_id = excluded.project_id,
			bound_thread_id = excluded.bound_thread_id,
			enabled = excluded.enabled,
			next_run_at = excluded.next_run_at,
			hook_id = excluded.hook_id,
			payload_json = excluded.payload_json,
			updated_at = excluded.updated_at`,
		string(task.ID), string(task.ProjectID), nullStringPtr(task.BoundThreadID),
		enabled, formatNullTime(task.NextRunAt), taskHookID(task), string(raw),
		formatTime(task.CreatedAt), formatTime(task.UpdatedAt),
	)
	if err != nil {
		return fmt.Errorf("scheduled task store upsert (%s): %w", task.ID, err)
	}
	return nil
}

func (s *ScheduledTaskStore) UpdateExisting(ctx context.Context, task domain.ScheduledTask) (bool, error) {
	if task.ID == "" {
		return false, fmt.Errorf("scheduled task store update: empty task id")
	}
	now := time.Now().UTC()
	if task.UpdatedAt.IsZero() {
		task.UpdatedAt = now
	}
	raw, err := json.Marshal(task)
	if err != nil {
		return false, fmt.Errorf("scheduled task store marshal: %w", err)
	}
	enabled := 0
	if task.Enabled {
		enabled = 1
	}
	return execAffectedOne(
		ctx, s.exec, fmt.Sprintf("scheduled task store update (%s)", task.ID),
		`UPDATE scheduled_tasks SET
			project_id = ?,
			bound_thread_id = ?,
			enabled = ?,
			next_run_at = ?,
			hook_id = ?,
			payload_json = ?,
			updated_at = ?
		WHERE task_id = ?`,
		string(task.ProjectID), nullStringPtr(task.BoundThreadID),
		enabled, formatNullTime(task.NextRunAt), taskHookID(task), string(raw),
		formatTime(task.UpdatedAt), string(task.ID),
	)
}

func (s *ScheduledTaskStore) Get(ctx context.Context, id domain.ScheduledTaskID) (domain.ScheduledTask, bool, error) {
	return queryOne(
		ctx, s.exec, fmt.Sprintf("scheduled task store get (%s)", id),
		scanJSON[domain.ScheduledTask](nil),
		"SELECT payload_json FROM scheduled_tasks WHERE task_id = ?",
		string(id),
	)
}

func (s *ScheduledTaskStore) GetByHookID(ctx context.Context, hookID string) (domain.ScheduledTask, bool, error) {
	if hookID == "" {
		return domain.ScheduledTask{}, false, nil
	}
	return queryOne(
		ctx, s.exec, fmt.Sprintf("scheduled task store get by hook (%s)", hookID),
		scanJSON[domain.ScheduledTask](nil),
		"SELECT payload_json FROM scheduled_tasks WHERE hook_id = ?",
		hookID,
	)
}

func (s *ScheduledTaskStore) List(ctx context.Context, projectID domain.ProjectID) ([]domain.ScheduledTask, error) {
	var where []string
	var args []any
	if projectID != "" {
		where, args = append(where, "project_id = ?"), append(args, string(projectID))
	}
	query, args := buildSelect("SELECT payload_json FROM scheduled_tasks", where, "created_at ASC, task_id ASC", 0, args)
	return queryRows(ctx, s.exec, "scheduled task store list", scanJSON[domain.ScheduledTask](nil), query, args...)
}

func (s *ScheduledTaskStore) ListDue(ctx context.Context, now time.Time) ([]domain.ScheduledTask, error) {
	return queryRows(
		ctx, s.exec, "scheduled task store list due",
		scanJSON[domain.ScheduledTask](nil),
		"SELECT payload_json FROM scheduled_tasks WHERE enabled = 1 AND next_run_at IS NOT NULL AND next_run_at <= ? ORDER BY next_run_at ASC",
		formatTime(now),
	)
}

func (s *ScheduledTaskStore) Delete(ctx context.Context, id domain.ScheduledTaskID) (bool, error) {
	return execAffectedOne(
		ctx, s.exec, fmt.Sprintf("scheduled task store delete (%s)", id),
		"DELETE FROM scheduled_tasks WHERE task_id = ?",
		string(id),
	)
}
