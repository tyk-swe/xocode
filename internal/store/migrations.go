package store

import (
	"context"
	"fmt"
	"time"
)

type migration struct {
	version int
	name    string
	sql     string
}

var migrations = []migration{
	{
		version: 1,
		name:    "initial_v2_schema",
		sql: `
CREATE TABLE IF NOT EXISTS projects (
	project_id TEXT PRIMARY KEY,
	title TEXT NOT NULL,
	workspace_root TEXT NOT NULL,
	payload_json TEXT NOT NULL,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	archived_at TEXT,
	deleted_at TEXT
);
CREATE INDEX IF NOT EXISTS idx_projects_workspace_root ON projects (workspace_root);
CREATE INDEX IF NOT EXISTS idx_projects_deleted_at ON projects (deleted_at);

CREATE TABLE IF NOT EXISTS events (
	sequence INTEGER PRIMARY KEY AUTOINCREMENT,
	event_id TEXT NOT NULL UNIQUE,
	command_id TEXT,
	thread_id TEXT NOT NULL,
	event_type TEXT NOT NULL,
	run_id TEXT,
	node_id TEXT,
	driver TEXT,
	provider_instance_id TEXT,
	payload_json TEXT NOT NULL,
	occurred_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_events_thread_seq ON events (thread_id, sequence);
CREATE INDEX IF NOT EXISTS idx_events_command_id ON events (command_id);
CREATE INDEX IF NOT EXISTS idx_events_occurred_at ON events (occurred_at);

CREATE TABLE IF NOT EXISTS thread_projections (
	thread_id TEXT PRIMARY KEY,
	project_id TEXT NOT NULL,
	root_thread_id TEXT NOT NULL,
	parent_thread_id TEXT,
	relationship_to_parent TEXT,
	workflow_step INTEGER NOT NULL DEFAULT 0,
	status TEXT NOT NULL,
	worktree_path TEXT,
	last_sequence INTEGER NOT NULL DEFAULT 0,
	shell_json TEXT NOT NULL,
	projection_json TEXT NOT NULL,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	archived_at TEXT,
	deleted_at TEXT
);
CREATE INDEX IF NOT EXISTS idx_projections_project ON thread_projections (project_id, deleted_at, archived_at);
CREATE INDEX IF NOT EXISTS idx_projections_parent ON thread_projections (parent_thread_id);
CREATE INDEX IF NOT EXISTS idx_projections_root ON thread_projections (root_thread_id);
CREATE INDEX IF NOT EXISTS idx_projections_worktree ON thread_projections (worktree_path);

CREATE TABLE IF NOT EXISTS command_receipts (
	command_id TEXT PRIMARY KEY,
	aggregate_kind TEXT NOT NULL,
	aggregate_id TEXT NOT NULL,
	command_type TEXT NOT NULL,
	accepted_at TEXT NOT NULL,
	result_sequence INTEGER NOT NULL DEFAULT 0,
	status TEXT NOT NULL,
	error TEXT
);
CREATE INDEX IF NOT EXISTS idx_receipts_aggregate ON command_receipts (aggregate_kind, aggregate_id);

CREATE TABLE IF NOT EXISTS outbox_effects (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	effect_id TEXT NOT NULL UNIQUE,
	command_id TEXT NOT NULL,
	thread_id TEXT NOT NULL,
	effect_type TEXT NOT NULL,
	payload_json TEXT NOT NULL,
	status TEXT NOT NULL,
	attempt_count INTEGER NOT NULL DEFAULT 0,
	available_at TEXT NOT NULL,
	lease_owner TEXT,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	completed_at TEXT,
	last_error TEXT
);
CREATE INDEX IF NOT EXISTS idx_outbox_lane ON outbox_effects (thread_id, status, seq);
CREATE INDEX IF NOT EXISTS idx_outbox_status_avail ON outbox_effects (status, available_at, seq);
CREATE INDEX IF NOT EXISTS idx_outbox_command ON outbox_effects (command_id);

CREATE TABLE IF NOT EXISTS workflow_runs (
	run_id TEXT PRIMARY KEY,
	project_id TEXT NOT NULL,
	workflow_name TEXT NOT NULL,
	status TEXT NOT NULL,
	payload_json TEXT NOT NULL,
	started_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	ended_at TEXT
);
CREATE INDEX IF NOT EXISTS idx_workflow_runs_project ON workflow_runs (project_id, started_at DESC);
CREATE INDEX IF NOT EXISTS idx_workflow_runs_status ON workflow_runs (status);

CREATE TABLE IF NOT EXISTS workflow_steps (
	step_id TEXT PRIMARY KEY,
	workflow_run_id TEXT NOT NULL,
	ordinal INTEGER NOT NULL,
	name TEXT NOT NULL,
	kind TEXT NOT NULL,
	status TEXT NOT NULL,
	payload_json TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	FOREIGN KEY (workflow_run_id) REFERENCES workflow_runs(run_id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_workflow_steps_run ON workflow_steps (workflow_run_id, ordinal);

CREATE TABLE IF NOT EXISTS workflow_asks (
	ask_id TEXT PRIMARY KEY,
	workflow_run_id TEXT NOT NULL,
	step_id TEXT NOT NULL,
	step_name TEXT NOT NULL,
	status TEXT NOT NULL,
	payload_json TEXT NOT NULL,
	asked_at TEXT NOT NULL,
	answered_at TEXT,
	FOREIGN KEY (workflow_run_id) REFERENCES workflow_runs(run_id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_workflow_asks_run_status ON workflow_asks (workflow_run_id, status);
`,
	},
}

func (s *Store) migrate(ctx context.Context) error {
	const createTable = `
CREATE TABLE IF NOT EXISTS schema_migrations (
	version INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	applied_at TEXT NOT NULL
);`
	if _, err := s.db.ExecContext(ctx, createTable); err != nil {
		return fmt.Errorf("store: ensure schema_migrations: %w", err)
	}

	applied := make(map[int]bool)
	rows, err := s.db.QueryContext(ctx, "SELECT version FROM schema_migrations")
	if err != nil {
		return fmt.Errorf("store: query schema_migrations: %w", err)
	}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			_ = rows.Close()
			return fmt.Errorf("store: scan schema_migrations: %w", err)
		}
		applied[v] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("store: iterate schema_migrations: %w", err)
	}
	_ = rows.Close()

	for _, m := range migrations {
		if applied[m.version] {
			continue
		}
		err := s.WithTx(ctx, func(tx *Tx) error {
			if _, err := tx.tx.ExecContext(ctx, m.sql); err != nil {
				return fmt.Errorf("apply migration %d (%s): %w", m.version, m.name, err)
			}
			if _, err := tx.tx.ExecContext(
				ctx,
				"INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)",
				m.version, m.name, formatTime(time.Now()),
			); err != nil {
				return fmt.Errorf("record migration %d (%s): %w", m.version, m.name, err)
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("store: %w", err)
		}
	}
	return nil
}
