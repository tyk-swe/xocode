package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/searchtext"
)

var ErrSchemaOutdated = errors.New("database schema is outdated")

type migration struct {
	version int
	name    string
	sql     string
	run     func(context.Context, *sql.Tx) error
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
	{
		version: 2,
		name:    "cross_process_relay",
		sql: `
CREATE TABLE home_owner (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	epoch TEXT NOT NULL
);

CREATE TABLE relay_requests (
	request_id TEXT PRIMARY KEY,
	owner_epoch TEXT NOT NULL,
	command_type TEXT NOT NULL,
	payload_json TEXT NOT NULL,
	status TEXT NOT NULL,
	error TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX idx_relay_requests_status ON relay_requests (status, owner_epoch);
`,
	},
	{
		version: 3,
		name:    "workflow_asks_status_index",
		sql: `
CREATE INDEX IF NOT EXISTS idx_workflow_asks_status_asked_at ON workflow_asks (status, asked_at);
`,
	},
	{
		version: 4,
		name:    "favorite_models",
		sql: `
CREATE TABLE favorite_models (
	instance_id TEXT NOT NULL,
	model_id TEXT NOT NULL COLLATE NOCASE,
	PRIMARY KEY (instance_id, model_id)
);
`,
	},
	{
		version: 5,
		name:    "scheduled_tasks",
		sql: `
CREATE TABLE scheduled_tasks (
	task_id TEXT PRIMARY KEY,
	project_id TEXT NOT NULL,
	bound_thread_id TEXT,
	enabled INTEGER NOT NULL DEFAULT 1,
	next_run_at TEXT,
	payload_json TEXT NOT NULL,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX idx_scheduled_tasks_due ON scheduled_tasks (enabled, next_run_at);
CREATE INDEX idx_scheduled_tasks_project ON scheduled_tasks (project_id, created_at);
`,
	},
	{
		version: 6,
		name:    "workflow_kv_and_idempotency",
		sql: `
CREATE TABLE workflow_kv (
	key TEXT PRIMARY KEY,
	value_json TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

ALTER TABLE workflow_runs ADD COLUMN idempotency_key TEXT;
CREATE UNIQUE INDEX idx_workflow_runs_idempotency
	ON workflow_runs (project_id, workflow_name, idempotency_key)
	WHERE idempotency_key IS NOT NULL AND idempotency_key != '';

CREATE TABLE workflow_signals (
	signal_id TEXT PRIMARY KEY,
	workflow_run_id TEXT NOT NULL,
	wait_name TEXT NOT NULL,
	payload_json TEXT NOT NULL,
	created_at TEXT NOT NULL
);
CREATE INDEX idx_workflow_signals_run ON workflow_signals (workflow_run_id, wait_name);
`,
	},
	{
		version: 7,
		name:    "thread_links_and_pr_guides",
		sql: `
CREATE TABLE thread_pull_requests (
	thread_id TEXT NOT NULL,
	host TEXT NOT NULL,
	repository TEXT NOT NULL,
	number INTEGER NOT NULL,
	url TEXT NOT NULL,
	source TEXT NOT NULL DEFAULT '',
	watching INTEGER NOT NULL DEFAULT 0,
	watch_until TEXT NOT NULL DEFAULT '',
	watch_started_at TEXT,
	state TEXT NOT NULL DEFAULT '',
	payload_json TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	PRIMARY KEY (thread_id, host, repository, number)
);
CREATE INDEX idx_thread_prs_watching ON thread_pull_requests (watching, state);

CREATE TABLE pr_review_guides (
	host TEXT NOT NULL,
	repository TEXT NOT NULL,
	number INTEGER NOT NULL,
	head_sha TEXT NOT NULL DEFAULT '',
	guide_json TEXT,
	run_json TEXT,
	updated_at TEXT NOT NULL,
	PRIMARY KEY (host, repository, number)
);

CREATE TABLE thread_issues (
	thread_id TEXT NOT NULL,
	host TEXT NOT NULL,
	scope TEXT NOT NULL,
	issue_key TEXT NOT NULL,
	url TEXT NOT NULL,
	source TEXT NOT NULL DEFAULT '',
	payload_json TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	PRIMARY KEY (thread_id, host, scope, issue_key)
);
CREATE INDEX idx_thread_issues_thread ON thread_issues (thread_id, updated_at);
`,
	},
	{
		version: 8,
		name:    "thread_search_index",
		sql: `
CREATE TABLE thread_search_docs (
	thread_id TEXT NOT NULL,
	item_id TEXT NOT NULL,
	project_id TEXT NOT NULL,
	source TEXT NOT NULL,
	text TEXT NOT NULL,
	created_at TEXT NOT NULL,
	PRIMARY KEY (thread_id, item_id)
);
CREATE INDEX idx_thread_search_project ON thread_search_docs (project_id, source, created_at DESC);
CREATE INDEX idx_thread_search_thread ON thread_search_docs (thread_id);
`,
	},
	{
		version: 9,
		name:    "retire_sqlite_relay",
		sql: `DROP TABLE relay_requests;
 DROP TABLE home_owner;`,
	},
	{
		version: 10,
		name:    "thread_search_fts5_trigram",
		run:     migrateThreadSearchFTS5Trigram,
	},
	{
		version: 11,
		name:    "multi_repo_workspaces_and_worktrees",
		sql: `
CREATE TABLE IF NOT EXISTS project_repositories (
	project_id TEXT NOT NULL,
	name TEXT NOT NULL,
	repo_path TEXT NOT NULL,
	tracked INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (project_id, repo_path)
);
CREATE INDEX IF NOT EXISTS idx_project_repositories_project ON project_repositories (project_id);

CREATE TABLE IF NOT EXISTS thread_worktrees (
	thread_id TEXT NOT NULL,
	repo_name TEXT NOT NULL,
	repo_path TEXT NOT NULL,
	worktree_path TEXT NOT NULL,
	branch TEXT NOT NULL DEFAULT '',
	owned INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (thread_id, repo_path)
);
CREATE INDEX IF NOT EXISTS idx_thread_worktrees_path ON thread_worktrees (worktree_path);
`,
	},
	{
		version: 12,
		name:    "usage_ledger_and_provider_quotas",
		sql: `
CREATE TABLE IF NOT EXISTS usage_ledger (
	id TEXT PRIMARY KEY,
	provider_instance_id TEXT NOT NULL,
	driver TEXT NOT NULL,
	model TEXT NOT NULL DEFAULT '',
	project_id TEXT NOT NULL DEFAULT '',
	thread_id TEXT NOT NULL DEFAULT '',
	run_id TEXT,
	provider_turn_id TEXT,
	input_tokens INTEGER NOT NULL DEFAULT 0,
	cached_input_tokens INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	reasoning_output_tokens INTEGER NOT NULL DEFAULT 0,
	total_tokens INTEGER NOT NULL DEFAULT 0,
	reported_cost_usd REAL,
	recorded_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_usage_ledger_recorded_at ON usage_ledger (recorded_at DESC);
CREATE INDEX IF NOT EXISTS idx_usage_ledger_project_recorded ON usage_ledger (project_id, recorded_at DESC);
CREATE INDEX IF NOT EXISTS idx_usage_ledger_provider_recorded ON usage_ledger (provider_instance_id, recorded_at DESC);

CREATE TABLE IF NOT EXISTS provider_quotas (
	provider_instance_id TEXT PRIMARY KEY,
	driver TEXT NOT NULL,
	limit_id TEXT NOT NULL DEFAULT '',
	plan_type TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT '',
	overage_status TEXT NOT NULL DEFAULT '',
	windows_json TEXT NOT NULL DEFAULT '[]',
	updated_at TEXT NOT NULL
);
`,
	},
	{
		version: 13,
		name:    "external_mcp_tokens",
		sql: `
CREATE TABLE IF NOT EXISTS external_mcp_tokens (
	token_id TEXT PRIMARY KEY,
	label TEXT NOT NULL DEFAULT '',
	scope TEXT NOT NULL,
	token_hash TEXT NOT NULL UNIQUE,
	created_at TEXT NOT NULL,
	expires_at TEXT NOT NULL,
	revoked_at TEXT,
	last_used_at TEXT
);
CREATE INDEX IF NOT EXISTS idx_external_mcp_tokens_hash ON external_mcp_tokens (token_hash);
CREATE INDEX IF NOT EXISTS idx_external_mcp_tokens_expires ON external_mcp_tokens (expires_at);
`,
	},
	{
		version: 14,
		name:    "workflow_durable_queues_signals_pools_hooks",
		sql: `
CREATE TABLE IF NOT EXISTS workflow_buffered_signals (
	buffer_id TEXT PRIMARY KEY,
	project_id TEXT NOT NULL,
	workflow_name TEXT NOT NULL,
	channel TEXT NOT NULL,
	signal_id TEXT,
	payload_json TEXT NOT NULL,
	created_at TEXT NOT NULL,
	expires_at TEXT NOT NULL,
	claimed_run_id TEXT,
	claimed_at TEXT
);
CREATE INDEX IF NOT EXISTS idx_workflow_buffered_signals_lookup
	ON workflow_buffered_signals (project_id, workflow_name, channel, claimed_at, created_at);
CREATE UNIQUE INDEX IF NOT EXISTS idx_workflow_buffered_signals_signal_id
	ON workflow_buffered_signals (project_id, signal_id)
	WHERE signal_id IS NOT NULL AND signal_id != '';
CREATE INDEX IF NOT EXISTS idx_workflow_buffered_signals_expires
	ON workflow_buffered_signals (expires_at);

CREATE TABLE IF NOT EXISTS workflow_pool_leases (
	lease_id TEXT PRIMARY KEY,
	pool_name TEXT NOT NULL,
	workflow_run_id TEXT NOT NULL,
	step_id TEXT NOT NULL,
	acquired_at TEXT NOT NULL,
	FOREIGN KEY (workflow_run_id) REFERENCES workflow_runs(run_id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_workflow_pool_leases_pool ON workflow_pool_leases (pool_name, acquired_at);
CREATE INDEX IF NOT EXISTS idx_workflow_pool_leases_run ON workflow_pool_leases (workflow_run_id);

CREATE TABLE IF NOT EXISTS workflow_hooks (
	token TEXT PRIMARY KEY,
	project_id TEXT NOT NULL,
	workflow_name TEXT NOT NULL,
	hook_name TEXT NOT NULL,
	created_at TEXT NOT NULL,
	UNIQUE (project_id, workflow_name, hook_name)
);
CREATE INDEX IF NOT EXISTS idx_workflow_hooks_target ON workflow_hooks (project_id, workflow_name, hook_name);
`,
	},
	{
		version: 15,
		name:    "workflow_step_wait_deadline",
		run:     migrateWorkflowStepWaitDeadline,
	},
	{
		version: 16,
		name:    "tool_payload_pruning_indexes_and_watermarks",
		run:     migrateToolPayloadPruning,
	},
	{
		version: 17,
		name:    "events_milestone_sequence_index",
		sql: `
CREATE INDEX IF NOT EXISTS idx_events_milestone_seq
	ON events (sequence)
	WHERE event_type IN (
		'thread.created',
		'thread.settled-updated',
		'thread.archived',
		'thread.unarchived',
		'thread.deleted',
		'run.created',
		'run.updated',
		'run.output-submitted',
		'runtime-request.updated'
	);
`,
	},
	{
		version: 18,
		name:    "project_tool_approvals",
		sql: `
CREATE TABLE IF NOT EXISTS project_tool_approvals (
	project_id TEXT NOT NULL,
	provider_instance_id TEXT NOT NULL,
	tool_name TEXT NOT NULL,
	thread_id TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	PRIMARY KEY (project_id, provider_instance_id, tool_name)
);
CREATE INDEX IF NOT EXISTS idx_project_tool_approvals_project
	ON project_tool_approvals (project_id, created_at DESC);
`,
	},
	{
		version: 19,
		name:    "peer_links",
		sql: `
CREATE TABLE IF NOT EXISTS peer_links (
	name TEXT PRIMARY KEY,
	environment_id TEXT NOT NULL DEFAULT '',
	label TEXT NOT NULL DEFAULT '',
	candidate_urls_json TEXT NOT NULL,
	active_url TEXT NOT NULL DEFAULT '',
	granted_scope TEXT NOT NULL,
	token_secret_ref TEXT NOT NULL,
	remote_token_id TEXT NOT NULL DEFAULT '',
	tls_fingerprint TEXT NOT NULL DEFAULT '',
	insecure_skip_verify INTEGER NOT NULL DEFAULT 0,
	status TEXT NOT NULL DEFAULT 'unverified',
	last_probed_at TEXT,
	last_error TEXT NOT NULL DEFAULT '',
	linked_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_peer_links_environment_id
	ON peer_links (environment_id)
	WHERE environment_id != '';
`,
	},
	{
		version: 20,
		name:    "thread_projections_needs_recovery_index",
		run:     migrateProjectionNeedsRecovery,
	},
	{
		version: 21,
		name:    "thread_attachments",
		sql: `
CREATE TABLE IF NOT EXISTS thread_attachments (
	attachment_id TEXT NOT NULL,
	thread_id TEXT NOT NULL,
	PRIMARY KEY (attachment_id, thread_id)
);
CREATE INDEX IF NOT EXISTS idx_thread_attachments_thread
	ON thread_attachments (thread_id);
`,
		run: backfillThreadAttachments,
	},
	{
		version: 22,
		name:    "peer_links_ssh_transport",
		run:     migratePeerLinksSSHTransport,
	},
	{
		version: 23,
		name:    "thread_projections_maintenance_indexes",
		run:     migrateProjectionMaintenanceIndexes,
	},
	{
		version: 24,
		name:    "thread_projections_trace_indexes",
		sql: `
CREATE INDEX IF NOT EXISTS idx_projections_trace_updated
	ON thread_projections (updated_at DESC, thread_id ASC)
	WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_projections_trace_project_updated
	ON thread_projections (project_id, updated_at DESC, thread_id ASC)
	WHERE deleted_at IS NULL;
`,
	},
	{
		version: 25,
		name:    "thread_search_docs_full_blocks",
		run:     backfillThreadSearchDocs,
	},
	{
		version: 26,
		name:    "webhook_schedules_and_deliveries",
		run:     migrateWebhookSchedulesAndDeliveries,
	},
	{
		version: 27,
		name:    "thread_search_normalized_and_cjk_bigrams",
		run:     migrateThreadSearchNormalizedAndCJKBigrams,
	},
	{
		version: 28,
		name:    "thread_projections_busy_index",
		run:     migrateProjectionBusyIndex,
	},
}

func migratePeerLinksSSHTransport(ctx context.Context, tx *sql.Tx) error {
	cols, err := queryRows(
		ctx, tx, "inspect peer_links columns",
		func(r rowScanner) (string, error) {
			var cid int
			var name, colType string
			var notNull, pk int
			var dflt sql.NullString
			err := r.Scan(&cid, &name, &colType, &notNull, &dflt, &pk)
			return name, err
		},
		"PRAGMA table_info(peer_links)",
	)
	if err != nil {
		return err
	}
	hasCol := make(map[string]bool, len(cols))
	for _, col := range cols {
		hasCol[col] = true
	}
	additions := []struct {
		name string
		ddl  string
	}{
		{"transport", "ALTER TABLE peer_links ADD COLUMN transport TEXT NOT NULL DEFAULT 'http'"},
		{"ssh_target", "ALTER TABLE peer_links ADD COLUMN ssh_target TEXT NOT NULL DEFAULT ''"},
		{"remote_home", "ALTER TABLE peer_links ADD COLUMN remote_home TEXT NOT NULL DEFAULT ''"},
		{"binary_url", "ALTER TABLE peer_links ADD COLUMN binary_url TEXT NOT NULL DEFAULT ''"},
	}
	for _, add := range additions {
		if hasCol[add.name] {
			continue
		}
		if _, err := tx.ExecContext(ctx, add.ddl); err != nil {
			return fmt.Errorf("add %s column: %w", add.name, err)
		}
	}
	return nil
}

func backfillThreadAttachments(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM thread_attachments"); err != nil {
		return fmt.Errorf("clear thread_attachments: %w", err)
	}
	type projectionRow struct {
		threadID string
		raw      string
	}
	rows, err := queryRows(
		ctx, tx, "list projections for attachment backfill",
		func(r rowScanner) (projectionRow, error) {
			var row projectionRow
			return row, r.Scan(&row.threadID, &row.raw)
		},
		"SELECT thread_id, projection_json FROM thread_projections WHERE deleted_at IS NULL",
	)
	if err != nil {
		return err
	}
	for _, row := range rows {
		var proj domain.ThreadProjection
		if err := json.Unmarshal([]byte(row.raw), &proj); err != nil {
			return fmt.Errorf("decode projection for attachment backfill (%s): %w", row.threadID, err)
		}
		threadID := string(proj.Thread.ID)
		if threadID == "" {
			threadID = row.threadID
		}
		for _, attachmentID := range domain.ProjectionAttachmentIDs(proj) {
			if _, err := tx.ExecContext(
				ctx,
				"INSERT OR IGNORE INTO thread_attachments (attachment_id, thread_id) VALUES (?, ?)",
				attachmentID, threadID,
			); err != nil {
				return fmt.Errorf("backfill thread_attachments (%s, %s): %w", threadID, attachmentID, err)
			}
		}
	}
	return nil
}

func migrateThreadSearchFTS5Trigram(ctx context.Context, tx *sql.Tx) error {
	cols, err := queryRows(
		ctx, tx, "inspect thread_search_docs columns",
		func(r rowScanner) (string, error) {
			var cid int
			var name, colType string
			var notNull, pk int
			var dflt sql.NullString
			err := r.Scan(&cid, &name, &colType, &notNull, &dflt, &pk)
			return name, err
		},
		"PRAGMA table_info(thread_search_docs)",
	)
	if err != nil {
		return err
	}
	hasCol := make(map[string]bool, len(cols))
	for _, col := range cols {
		hasCol[col] = true
	}
	if !hasCol["msg_ordinal"] {
		if _, err := tx.ExecContext(ctx, "ALTER TABLE thread_search_docs ADD COLUMN msg_ordinal INTEGER NOT NULL DEFAULT 0"); err != nil {
			return fmt.Errorf("add msg_ordinal column: %w", err)
		}
	}
	if !hasCol["text_lower"] {
		if _, err := tx.ExecContext(ctx, "ALTER TABLE thread_search_docs ADD COLUMN text_lower TEXT NOT NULL DEFAULT ''"); err != nil {
			return fmt.Errorf("add text_lower column: %w", err)
		}
	}

	const ddl = `
CREATE INDEX IF NOT EXISTS idx_thread_search_thread_ordinal ON thread_search_docs (thread_id, msg_ordinal DESC);

CREATE VIRTUAL TABLE IF NOT EXISTS thread_search_fts USING fts5(
	text_lower,
	content='thread_search_docs',
	content_rowid='rowid',
	tokenize='trigram'
);

CREATE TRIGGER IF NOT EXISTS thread_search_docs_ai AFTER INSERT ON thread_search_docs BEGIN
	INSERT INTO thread_search_fts(rowid, text_lower) VALUES (new.rowid, new.text_lower);
END;

CREATE TRIGGER IF NOT EXISTS thread_search_docs_ad AFTER DELETE ON thread_search_docs BEGIN
	INSERT INTO thread_search_fts(thread_search_fts, rowid, text_lower) VALUES ('delete', old.rowid, old.text_lower);
END;

CREATE TRIGGER IF NOT EXISTS thread_search_docs_au AFTER UPDATE OF text_lower ON thread_search_docs BEGIN
	INSERT INTO thread_search_fts(thread_search_fts, rowid, text_lower) VALUES ('delete', old.rowid, old.text_lower);
	INSERT INTO thread_search_fts(rowid, text_lower) VALUES (new.rowid, new.text_lower);
END;
`
	if _, err := tx.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("create thread_search_fts objects: %w", err)
	}
	return backfillThreadSearchDocs(ctx, tx)
}

func backfillThreadSearchDocs(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM thread_search_docs"); err != nil {
		return fmt.Errorf("clear thread_search_docs: %w", err)
	}
	raws, err := queryRows(
		ctx, tx, "list projections for search backfill",
		func(r rowScanner) (string, error) {
			var raw string
			return raw, r.Scan(&raw)
		},
		"SELECT projection_json FROM thread_projections WHERE deleted_at IS NULL",
	)
	if err != nil {
		return err
	}
	for _, raw := range raws {
		var proj domain.ThreadProjection
		if err := json.Unmarshal([]byte(raw), &proj); err != nil {
			return fmt.Errorf("decode projection for search backfill: %w", err)
		}
		threadID := string(proj.Thread.ID)
		for _, doc := range visibleSearchDocs(proj) {
			if _, err := tx.ExecContext(
				ctx,
				`INSERT INTO thread_search_docs (
					thread_id, item_id, project_id, source, msg_ordinal, text, text_lower, created_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				threadID, doc.itemID, doc.projectID, doc.source, doc.msgOrdinal, doc.text, doc.textLower, doc.createdAt,
			); err != nil {
				return err
			}
		}
	}
	return nil
}

func migrateThreadSearchNormalizedAndCJKBigrams(ctx context.Context, tx *sql.Tx) error {
	cols, err := queryRows(
		ctx, tx, "inspect thread_search_docs columns for cjk",
		func(r rowScanner) (string, error) {
			var cid int
			var name, colType string
			var notNull, pk int
			var dflt sql.NullString
			err := r.Scan(&cid, &name, &colType, &notNull, &dflt, &pk)
			return name, err
		},
		"PRAGMA table_info(thread_search_docs)",
	)
	if err != nil {
		return err
	}
	hasCJK := false
	for _, col := range cols {
		if col == "cjk_bigrams" {
			hasCJK = true
			break
		}
	}
	if !hasCJK {
		if _, err := tx.ExecContext(ctx, "ALTER TABLE thread_search_docs ADD COLUMN cjk_bigrams TEXT NOT NULL DEFAULT ''"); err != nil {
			return fmt.Errorf("add cjk_bigrams column: %w", err)
		}
	}

	const dropCJKTriggers = `
DROP TRIGGER IF EXISTS thread_search_docs_cjk_ai;
DROP TRIGGER IF EXISTS thread_search_docs_cjk_ad;
DROP TRIGGER IF EXISTS thread_search_docs_cjk_au;
`
	if _, err := tx.ExecContext(ctx, dropCJKTriggers); err != nil {
		return fmt.Errorf("drop thread_search_cjk_fts triggers: %w", err)
	}

	type docRow struct {
		rowID      int64
		text       string
		textLower  string
		cjkBigrams string
	}
	rows, err := queryRows(
		ctx, tx, "list search docs for normalization backfill",
		func(r rowScanner) (docRow, error) {
			var row docRow
			err := r.Scan(&row.rowID, &row.text, &row.textLower, &row.cjkBigrams)
			return row, err
		},
		"SELECT rowid, text, text_lower, cjk_bigrams FROM thread_search_docs",
	)
	if err != nil {
		return err
	}
	for _, row := range rows {
		normalized := searchtext.NormalizeMarkdown(row.text)
		bigrams := searchtext.CJKBigrams(normalized)
		if row.textLower == normalized && row.cjkBigrams == bigrams {
			continue
		}
		if _, err := tx.ExecContext(
			ctx,
			"UPDATE thread_search_docs SET text_lower = ?, cjk_bigrams = ? WHERE rowid = ?",
			normalized, bigrams, row.rowID,
		); err != nil {
			return fmt.Errorf("backfill normalized search doc (%d): %w", row.rowID, err)
		}
	}

	const ddl = `
CREATE VIRTUAL TABLE IF NOT EXISTS thread_search_cjk_fts USING fts5(
	cjk_bigrams,
	content='thread_search_docs',
	content_rowid='rowid',
	tokenize='unicode61'
);

CREATE TRIGGER IF NOT EXISTS thread_search_docs_cjk_ai AFTER INSERT ON thread_search_docs BEGIN
	INSERT INTO thread_search_cjk_fts(rowid, cjk_bigrams) VALUES (new.rowid, new.cjk_bigrams);
END;

CREATE TRIGGER IF NOT EXISTS thread_search_docs_cjk_ad AFTER DELETE ON thread_search_docs BEGIN
	INSERT INTO thread_search_cjk_fts(thread_search_cjk_fts, rowid, cjk_bigrams) VALUES ('delete', old.rowid, old.cjk_bigrams);
END;

CREATE TRIGGER IF NOT EXISTS thread_search_docs_cjk_au AFTER UPDATE OF cjk_bigrams ON thread_search_docs BEGIN
	INSERT INTO thread_search_cjk_fts(thread_search_cjk_fts, rowid, cjk_bigrams) VALUES ('delete', old.rowid, old.cjk_bigrams);
	INSERT INTO thread_search_cjk_fts(rowid, cjk_bigrams) VALUES (new.rowid, new.cjk_bigrams);
END;
`
	if _, err := tx.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("create thread_search_cjk_fts objects: %w", err)
	}

	if _, err := tx.ExecContext(ctx, "INSERT INTO thread_search_fts(thread_search_fts) VALUES('rebuild')"); err != nil {
		return fmt.Errorf("rebuild thread_search_fts: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO thread_search_cjk_fts(thread_search_cjk_fts) VALUES('rebuild')"); err != nil {
		return fmt.Errorf("rebuild thread_search_cjk_fts: %w", err)
	}
	return nil
}

func migrateWorkflowStepWaitDeadline(ctx context.Context, tx *sql.Tx) error {
	cols, err := queryRows(
		ctx, tx, "inspect workflow_steps columns",
		func(r rowScanner) (string, error) {
			var cid int
			var name, colType string
			var notNull, pk int
			var dflt sql.NullString
			err := r.Scan(&cid, &name, &colType, &notNull, &dflt, &pk)
			return name, err
		},
		"PRAGMA table_info(workflow_steps)",
	)
	if err != nil {
		return err
	}
	hasWaitDeadline := false
	for _, col := range cols {
		if col == "wait_deadline" {
			hasWaitDeadline = true
			break
		}
	}
	if !hasWaitDeadline {
		if _, err := tx.ExecContext(ctx, "ALTER TABLE workflow_steps ADD COLUMN wait_deadline TEXT"); err != nil {
			return fmt.Errorf("add wait_deadline column: %w", err)
		}
	}
	const ddl = `
CREATE INDEX IF NOT EXISTS idx_workflow_steps_wait_deadline
	ON workflow_steps (wait_deadline, workflow_run_id)
	WHERE status = 'waiting' AND wait_deadline IS NOT NULL;
`
	if _, err := tx.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("create workflow_steps wait_deadline index: %w", err)
	}
	return backfillWorkflowStepWaitDeadlines(ctx, tx)
}

func backfillWorkflowStepWaitDeadlines(ctx context.Context, tx *sql.Tx) error {
	type waitingStepRow struct {
		stepID  string
		payload string
	}
	rows, err := queryRows(
		ctx, tx, "list waiting workflow steps for wait_deadline backfill",
		func(r rowScanner) (waitingStepRow, error) {
			var row waitingStepRow
			return row, r.Scan(&row.stepID, &row.payload)
		},
		"SELECT step_id, payload_json FROM workflow_steps WHERE status = 'waiting'",
	)
	if err != nil {
		return err
	}
	for _, row := range rows {
		var parsed struct {
			WaitDeadline *time.Time `json:"waitDeadline"`
		}
		if err := json.Unmarshal([]byte(row.payload), &parsed); err != nil {
			return fmt.Errorf("decode workflow step %s for wait_deadline backfill: %w", row.stepID, err)
		}
		if parsed.WaitDeadline == nil {
			continue
		}
		if _, err := tx.ExecContext(
			ctx,
			"UPDATE workflow_steps SET wait_deadline = ? WHERE step_id = ?",
			formatNullTime(parsed.WaitDeadline), row.stepID,
		); err != nil {
			return fmt.Errorf("update workflow step %s wait_deadline: %w", row.stepID, err)
		}
	}
	return nil
}

func migrateToolPayloadPruning(ctx context.Context, tx *sql.Tx) error {
	cols, err := queryRows(
		ctx, tx, "inspect thread_projections columns",
		func(r rowScanner) (string, error) {
			var cid int
			var name, colType string
			var notNull, pk int
			var dflt sql.NullString
			err := r.Scan(&cid, &name, &colType, &notNull, &dflt, &pk)
			return name, err
		},
		"PRAGMA table_info(thread_projections)",
	)
	if err != nil {
		return err
	}
	hasPrunedAt := false
	for _, col := range cols {
		if col == "tool_payloads_pruned_at" {
			hasPrunedAt = true
			break
		}
	}
	if !hasPrunedAt {
		if _, err := tx.ExecContext(ctx, "ALTER TABLE thread_projections ADD COLUMN tool_payloads_pruned_at TEXT"); err != nil {
			return fmt.Errorf("add tool_payloads_pruned_at column: %w", err)
		}
	}

	const ddl = `
CREATE INDEX IF NOT EXISTS idx_projections_prune
	ON thread_projections (updated_at, thread_id)
	WHERE deleted_at IS NULL AND tool_payloads_pruned_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_events_type_occurred_seq
	ON events (event_type, occurred_at, sequence);

CREATE TABLE IF NOT EXISTS tool_payload_prune_state (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	event_occurred_at TEXT NOT NULL DEFAULT '',
	event_sequence INTEGER NOT NULL DEFAULT 0,
	max_bytes INTEGER NOT NULL DEFAULT 0,
	updated_at TEXT NOT NULL DEFAULT ''
);
`
	if _, err := tx.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("create tool payload pruning objects: %w", err)
	}
	return nil
}

func migrateProjectionNeedsRecovery(ctx context.Context, tx *sql.Tx) error {
	cols, err := queryRows(
		ctx, tx, "inspect thread_projections columns",
		func(r rowScanner) (string, error) {
			var cid int
			var name, colType string
			var notNull, pk int
			var dflt sql.NullString
			err := r.Scan(&cid, &name, &colType, &notNull, &dflt, &pk)
			return name, err
		},
		"PRAGMA table_info(thread_projections)",
	)
	if err != nil {
		return err
	}
	hasNeedsRecovery := false
	for _, col := range cols {
		if col == "needs_recovery" {
			hasNeedsRecovery = true
			break
		}
	}
	if !hasNeedsRecovery {
		if _, err := tx.ExecContext(ctx, "ALTER TABLE thread_projections ADD COLUMN needs_recovery INTEGER NOT NULL DEFAULT 0"); err != nil {
			return fmt.Errorf("add needs_recovery column: %w", err)
		}
	}

	const ddl = `
CREATE INDEX IF NOT EXISTS idx_projections_needs_recovery
	ON thread_projections (updated_at DESC, thread_id ASC)
	WHERE deleted_at IS NULL AND needs_recovery = 1;
`
	if _, err := tx.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("create idx_projections_needs_recovery: %w", err)
	}

	type projectionRow struct {
		threadID      string
		needsRecovery int
		raw           string
	}
	rows, err := queryRows(
		ctx, tx, "list live projections for needs_recovery backfill",
		func(r rowScanner) (projectionRow, error) {
			var row projectionRow
			return row, r.Scan(&row.threadID, &row.needsRecovery, &row.raw)
		},
		"SELECT thread_id, needs_recovery, projection_json FROM thread_projections WHERE deleted_at IS NULL",
	)
	if err != nil {
		return err
	}
	for _, row := range rows {
		var proj domain.ThreadProjection
		if err := json.Unmarshal([]byte(row.raw), &proj); err != nil {
			return fmt.Errorf("decode projection %s for needs_recovery backfill: %w", row.threadID, err)
		}
		desired := 0
		if domain.ProjectionNeedsRecovery(proj) {
			desired = 1
		}
		if row.needsRecovery == desired {
			continue
		}
		if _, err := tx.ExecContext(
			ctx,
			"UPDATE thread_projections SET needs_recovery = ? WHERE thread_id = ?",
			desired, row.threadID,
		); err != nil {
			return fmt.Errorf("update thread %s needs_recovery: %w", row.threadID, err)
		}
	}
	return nil
}

func migrateProjectionMaintenanceIndexes(ctx context.Context, tx *sql.Tx) error {
	cols, err := queryRows(
		ctx, tx, "inspect thread_projections columns",
		func(r rowScanner) (string, error) {
			var cid int
			var name, colType string
			var notNull, pk int
			var dflt sql.NullString
			err := r.Scan(&cid, &name, &colType, &notNull, &dflt, &pk)
			return name, err
		},
		"PRAGMA table_info(thread_projections)",
	)
	if err != nil {
		return err
	}
	hasCol := make(map[string]bool, len(cols))
	for _, col := range cols {
		hasCol[col] = true
	}
	additions := []struct {
		name string
		ddl  string
	}{
		{"side_chat", "ALTER TABLE thread_projections ADD COLUMN side_chat INTEGER NOT NULL DEFAULT 0"},
		{"usage_limit_retry_candidate", "ALTER TABLE thread_projections ADD COLUMN usage_limit_retry_candidate INTEGER NOT NULL DEFAULT 0"},
		{"prompt_cache_expires_at", "ALTER TABLE thread_projections ADD COLUMN prompt_cache_expires_at TEXT"},
	}
	for _, add := range additions {
		if hasCol[add.name] {
			continue
		}
		if _, err := tx.ExecContext(ctx, add.ddl); err != nil {
			return fmt.Errorf("add %s column: %w", add.name, err)
		}
	}

	const ddl = `
CREATE INDEX IF NOT EXISTS idx_projections_usage_limit_retry
	ON thread_projections (usage_limit_retry_candidate, updated_at DESC, thread_id ASC)
	WHERE deleted_at IS NULL
		AND archived_at IS NULL
		AND relationship_to_parent IS NOT 'subagent'
		AND workflow_step = 0
		AND side_chat = 0
		AND usage_limit_retry_candidate = 1;

CREATE INDEX IF NOT EXISTS idx_projections_prompt_cache_expires
	ON thread_projections (prompt_cache_expires_at, updated_at DESC, thread_id ASC)
	WHERE deleted_at IS NULL
		AND archived_at IS NULL
		AND relationship_to_parent IS NOT 'subagent'
		AND workflow_step = 0
		AND side_chat = 0
		AND prompt_cache_expires_at IS NOT NULL;
`
	if _, err := tx.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("create projection maintenance indexes: %w", err)
	}

	type maintenanceRow struct {
		threadID             string
		sideChat             int
		usageLimitCandidate  int
		promptCacheExpiresAt sql.NullString
		shellJSON            string
	}
	rows, err := queryRows(
		ctx, tx, "list projections for maintenance column backfill",
		func(r rowScanner) (maintenanceRow, error) {
			var row maintenanceRow
			return row, r.Scan(&row.threadID, &row.sideChat, &row.usageLimitCandidate, &row.promptCacheExpiresAt, &row.shellJSON)
		},
		"SELECT thread_id, side_chat, usage_limit_retry_candidate, prompt_cache_expires_at, shell_json FROM thread_projections",
	)
	if err != nil {
		return err
	}
	for _, row := range rows {
		var shell domain.ThreadShell
		if err := json.Unmarshal([]byte(row.shellJSON), &shell); err != nil {
			return fmt.Errorf("decode shell %s for maintenance backfill: %w", row.threadID, err)
		}
		sideChat, usageLimitCandidate, promptCacheExpiresAt, _ := shellMaintenanceColumns(shell)
		if row.sideChat == sideChat &&
			row.usageLimitCandidate == usageLimitCandidate &&
			row.promptCacheExpiresAt == promptCacheExpiresAt {
			continue
		}
		if _, err := tx.ExecContext(
			ctx,
			"UPDATE thread_projections SET side_chat = ?, usage_limit_retry_candidate = ?, prompt_cache_expires_at = ? WHERE thread_id = ?",
			sideChat, usageLimitCandidate, promptCacheExpiresAt, row.threadID,
		); err != nil {
			return fmt.Errorf("update thread %s maintenance columns: %w", row.threadID, err)
		}
	}
	return nil
}

func migrateWebhookSchedulesAndDeliveries(ctx context.Context, tx *sql.Tx) error {
	cols, err := queryRows(
		ctx, tx, "inspect scheduled_tasks columns",
		func(r rowScanner) (string, error) {
			var cid int
			var name, colType string
			var notNull, pk int
			var dflt sql.NullString
			err := r.Scan(&cid, &name, &colType, &notNull, &dflt, &pk)
			return name, err
		},
		"PRAGMA table_info(scheduled_tasks)",
	)
	if err != nil {
		return err
	}
	hasHookID := false
	for _, col := range cols {
		if col == "hook_id" {
			hasHookID = true
			break
		}
	}
	if !hasHookID {
		if _, err := tx.ExecContext(ctx, "ALTER TABLE scheduled_tasks ADD COLUMN hook_id TEXT"); err != nil {
			return fmt.Errorf("add scheduled_tasks.hook_id column: %w", err)
		}
	}

	const ddl = `
CREATE UNIQUE INDEX IF NOT EXISTS idx_scheduled_tasks_hook_id
	ON scheduled_tasks (hook_id)
	WHERE hook_id IS NOT NULL AND hook_id != '';

CREATE TABLE IF NOT EXISTS webhook_deliveries (
	delivery_id TEXT PRIMARY KEY,
	task_id TEXT NOT NULL,
	hook_id TEXT NOT NULL,
	method TEXT NOT NULL,
	status TEXT NOT NULL,
	http_status INTEGER NOT NULL,
	payload_json TEXT NOT NULL,
	received_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_webhook_deliveries_task_received
	ON webhook_deliveries (task_id, received_at DESC, delivery_id DESC);
CREATE INDEX IF NOT EXISTS idx_webhook_deliveries_hook_received
	ON webhook_deliveries (hook_id, received_at DESC, delivery_id DESC);
`
	if _, err := tx.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("create webhook delivery tables and indexes: %w", err)
	}
	return nil
}

func migrateProjectionBusyIndex(ctx context.Context, tx *sql.Tx) error {
	cols, err := queryRows(
		ctx, tx, "inspect thread_projections columns",
		func(r rowScanner) (string, error) {
			var cid int
			var name, colType string
			var notNull, pk int
			var dflt sql.NullString
			err := r.Scan(&cid, &name, &colType, &notNull, &dflt, &pk)
			return name, err
		},
		"PRAGMA table_info(thread_projections)",
	)
	if err != nil {
		return err
	}
	hasIsBusy := false
	for _, col := range cols {
		if col == "is_busy" {
			hasIsBusy = true
			break
		}
	}
	if !hasIsBusy {
		if _, err := tx.ExecContext(ctx, "ALTER TABLE thread_projections ADD COLUMN is_busy INTEGER NOT NULL DEFAULT 0"); err != nil {
			return fmt.Errorf("add is_busy column: %w", err)
		}
	}

	const ddl = `
CREATE INDEX IF NOT EXISTS idx_projections_busy
	ON thread_projections (updated_at DESC, thread_id ASC)
	WHERE deleted_at IS NULL AND is_busy = 1;
`
	if _, err := tx.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("create idx_projections_busy: %w", err)
	}

	type busyRow struct {
		threadID  string
		isBusy    int
		shellJSON string
	}
	rows, err := queryRows(
		ctx, tx, "list projections for is_busy backfill",
		func(r rowScanner) (busyRow, error) {
			var row busyRow
			return row, r.Scan(&row.threadID, &row.isBusy, &row.shellJSON)
		},
		"SELECT thread_id, is_busy, shell_json FROM thread_projections",
	)
	if err != nil {
		return err
	}
	for _, row := range rows {
		var shell domain.ThreadShell
		if err := json.Unmarshal([]byte(row.shellJSON), &shell); err != nil {
			return fmt.Errorf("decode shell %s for is_busy backfill: %w", row.threadID, err)
		}
		desired := shellIsBusy(shell)
		if row.isBusy == desired {
			continue
		}
		if _, err := tx.ExecContext(
			ctx,
			"UPDATE thread_projections SET is_busy = ? WHERE thread_id = ?",
			desired, row.threadID,
		); err != nil {
			return fmt.Errorf("update thread %s is_busy: %w", row.threadID, err)
		}
	}
	return nil
}

func (s *Store) migrate(ctx context.Context) error {
	pending, err := pendingMigrations(ctx, s.db)
	if err != nil || len(pending) == 0 {
		return err
	}
	return s.WithTx(ctx, func(tx *Tx) error {
		const createTable = `
CREATE TABLE IF NOT EXISTS schema_migrations (
	version INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	applied_at TEXT NOT NULL
);`
		if _, err := tx.tx.ExecContext(ctx, createTable); err != nil {
			return fmt.Errorf("store: ensure schema_migrations: %w", err)
		}
		pending, err := pendingMigrations(ctx, tx.tx)
		if err != nil {
			return err
		}
		for _, m := range pending {
			if m.sql != "" {
				if _, err := tx.tx.ExecContext(ctx, m.sql); err != nil {
					return fmt.Errorf("store: apply migration %d (%s): %w", m.version, m.name, err)
				}
			}
			if m.run != nil {
				if err := m.run(ctx, tx.tx); err != nil {
					return fmt.Errorf("store: run migration %d (%s): %w", m.version, m.name, err)
				}
			}
			if _, err := tx.tx.ExecContext(
				ctx,
				"INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)",
				m.version, m.name, formatTime(time.Now()),
			); err != nil {
				return fmt.Errorf("store: record migration %d (%s): %w", m.version, m.name, err)
			}
		}
		return nil
	})
}

func (s *Store) requireCurrentSchema(ctx context.Context) error {
	pending, err := pendingMigrations(ctx, s.db)
	if err != nil || len(pending) == 0 {
		return err
	}
	return fmt.Errorf(
		"store: %w: version %d is older than supported version %d, close the xocode process using this home so it can be upgraded",
		ErrSchemaOutdated, pending[0].version-1, len(migrations),
	)
}

func pendingMigrations(ctx context.Context, exec dbExecutor) ([]migration, error) {
	var tables int
	if err := exec.QueryRowContext(
		ctx, "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'schema_migrations'",
	).Scan(&tables); err != nil {
		return nil, fmt.Errorf("store: find schema_migrations: %w", err)
	}
	if tables == 0 {
		return migrations, nil
	}
	var current int
	if err := exec.QueryRowContext(ctx, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&current); err != nil {
		return nil, fmt.Errorf("store: query schema_migrations: %w", err)
	}
	if current > len(migrations) {
		return nil, fmt.Errorf("store: database schema version %d is newer than supported version %d", current, len(migrations))
	}
	return migrations[current:], nil
}
