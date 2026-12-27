package store

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

type WorkflowStore struct {
	exec dbExecutor
}

type WorkflowRunFilter struct {
	ProjectID domain.ProjectID
	Status    domain.WorkflowRunStatus
	Limit     int
}

func (s *WorkflowStore) UpsertRun(ctx context.Context, run domain.WorkflowRun) error {
	if run.ID == "" {
		return fmt.Errorf("workflow store upsert run: empty run id")
	}
	now := time.Now().UTC()
	if run.StartedAt.IsZero() {
		run.StartedAt = now
	}
	if run.UpdatedAt.IsZero() {
		run.UpdatedAt = now
	}
	raw, err := json.Marshal(run)
	if err != nil {
		return fmt.Errorf("workflow store marshal run: %w", err)
	}
	_, err = s.exec.ExecContext(
		ctx,
		`INSERT INTO workflow_runs (
			run_id, project_id, workflow_name, idempotency_key, status, payload_json,
			started_at, updated_at, ended_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(run_id) DO UPDATE SET
			status = excluded.status,
			payload_json = excluded.payload_json,
			updated_at = excluded.updated_at,
			ended_at = excluded.ended_at`,
		string(run.ID), string(run.ProjectID), run.WorkflowName, nullString(run.IdempotencyKey),
		string(run.Status), string(raw),
		formatTime(run.StartedAt), formatTime(run.UpdatedAt), formatNullTime(run.EndedAt),
	)
	if err != nil {
		return fmt.Errorf("workflow store upsert run (%s): %w", run.ID, err)
	}
	return nil
}

const workflowRunByIdempotencyKeyQuery = `SELECT payload_json FROM workflow_runs
	WHERE project_id = ? AND workflow_name = ? AND idempotency_key = ?
	AND idempotency_key IS NOT NULL AND idempotency_key != ''`

func (s *WorkflowStore) GetRun(ctx context.Context, runID domain.WorkflowRunID) (domain.WorkflowRun, bool, error) {
	return queryOne(
		ctx, s.exec, fmt.Sprintf("workflow store get run (%s)", runID),
		scanJSON(domain.DecodeJSONWithNumbers[domain.WorkflowRun]),
		"SELECT payload_json FROM workflow_runs WHERE run_id = ?",
		string(runID),
	)
}

func (s *WorkflowStore) GetRunByIdempotencyKey(
	ctx context.Context,
	projectID domain.ProjectID,
	workflowName, idempotencyKey string,
) (domain.WorkflowRun, bool, error) {
	if idempotencyKey == "" {
		return domain.WorkflowRun{}, false, nil
	}
	return queryOne(
		ctx, s.exec, fmt.Sprintf("workflow store get run by idempotency key (%s/%s)", workflowName, idempotencyKey),
		scanJSON(domain.DecodeJSONWithNumbers[domain.WorkflowRun]),
		workflowRunByIdempotencyKeyQuery,
		string(projectID), workflowName, idempotencyKey,
	)
}

func (s *WorkflowStore) SignaledRun(ctx context.Context, projectID domain.ProjectID, signalID string) (domain.WorkflowRun, bool, error) {
	return queryOne(ctx, s.exec, "workflow signal lookup", scanJSON(domain.DecodeJSONWithNumbers[domain.WorkflowRun]),
		`SELECT r.payload_json FROM workflow_runs r JOIN workflow_steps s ON s.workflow_run_id = r.run_id
		WHERE r.project_id = ? AND s.kind = 'wait' AND json_extract(s.payload_json, '$.signalId') = ?`,
		string(projectID), signalID)
}

func (s *WorkflowStore) ListRuns(ctx context.Context, filter WorkflowRunFilter) ([]domain.WorkflowRun, error) {
	var where []string
	var args []any
	if filter.ProjectID != "" {
		where, args = append(where, "project_id = ?"), append(args, string(filter.ProjectID))
	}
	if filter.Status != "" {
		where, args = append(where, "status = ?"), append(args, string(filter.Status))
	}
	query, args := buildSelect("SELECT payload_json FROM workflow_runs", where, "started_at DESC, run_id ASC", filter.Limit, args)
	return queryRows(ctx, s.exec, "workflow store list runs", scanJSON(domain.DecodeJSONWithNumbers[domain.WorkflowRun]), query, args...)
}

const expiredWaitRunIDsQuery = `SELECT DISTINCT s.workflow_run_id
FROM workflow_steps s
CROSS JOIN workflow_runs r ON r.run_id = s.workflow_run_id
WHERE s.status = 'waiting'
	AND s.wait_deadline IS NOT NULL
	AND s.wait_deadline <= ?
	AND r.status IN ('waiting', 'paused')
ORDER BY s.workflow_run_id ASC`

func (s *WorkflowStore) UpsertStep(ctx context.Context, step domain.WorkflowStep) error {
	if step.ID == "" {
		return fmt.Errorf("workflow store upsert step: empty step id")
	}
	step.UpdatedAt = nowOrUTC(step.UpdatedAt)
	raw, err := json.Marshal(step)
	if err != nil {
		return fmt.Errorf("workflow store marshal step: %w", err)
	}
	_, err = s.exec.ExecContext(
		ctx,
		`INSERT INTO workflow_steps (
			step_id, workflow_run_id, ordinal, name, kind, status, wait_deadline, payload_json, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(step_id) DO UPDATE SET
			ordinal = excluded.ordinal,
			name = excluded.name,
			kind = excluded.kind,
			status = excluded.status,
			wait_deadline = excluded.wait_deadline,
			payload_json = excluded.payload_json,
			updated_at = excluded.updated_at`,
		string(step.ID), string(step.WorkflowRunID), step.Ordinal, step.Name,
		string(step.Kind), string(step.Status), formatNullTime(step.WaitDeadline), string(raw), formatTime(step.UpdatedAt),
	)
	if err != nil {
		return fmt.Errorf("workflow store upsert step (%s): %w", step.ID, err)
	}
	return nil
}

func (s *WorkflowStore) ListExpiredWaitRunIDs(ctx context.Context, now time.Time) ([]domain.WorkflowRunID, error) {
	return queryRows(
		ctx, s.exec, "workflow store list expired wait run ids",
		scanStringID[domain.WorkflowRunID],
		expiredWaitRunIDsQuery,
		formatTime(now),
	)
}

func (s *WorkflowStore) ListSteps(ctx context.Context, runID domain.WorkflowRunID) ([]domain.WorkflowStep, error) {
	return queryRows(
		ctx, s.exec, "workflow store list steps", scanJSON(domain.DecodeJSONWithNumbers[domain.WorkflowStep]),
		"SELECT payload_json FROM workflow_steps WHERE workflow_run_id = ? ORDER BY ordinal ASC, step_id ASC",
		string(runID),
	)
}

const workflowStepsBatchSize = 500

func listStepsByRunsQuery(count int) string {
	return "SELECT payload_json FROM workflow_steps WHERE workflow_run_id IN (" + placeholders(count) + ") ORDER BY workflow_run_id ASC, ordinal ASC, step_id ASC"
}

func (s *WorkflowStore) ListStepsByRuns(ctx context.Context, runIDs []domain.WorkflowRunID) ([]domain.WorkflowStep, error) {
	if len(runIDs) == 0 {
		return nil, nil
	}
	var out []domain.WorkflowStep
	for chunk := range slices.Chunk(runIDs, workflowStepsBatchSize) {
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = string(id)
		}
		steps, err := queryRows(
			ctx, s.exec, "workflow store list steps by runs",
			scanJSON(domain.DecodeJSONWithNumbers[domain.WorkflowStep]),
			listStepsByRunsQuery(len(chunk)),
			args...,
		)
		if err != nil {
			return nil, err
		}
		out = append(out, steps...)
	}
	return out, nil
}

func (s *WorkflowStore) UpsertAsk(ctx context.Context, ask domain.WorkflowAsk) error {
	if ask.ID == "" {
		return fmt.Errorf("workflow store upsert ask: empty ask id")
	}
	ask.AskedAt = nowOrUTC(ask.AskedAt)
	raw, err := json.Marshal(ask)
	if err != nil {
		return fmt.Errorf("workflow store marshal ask: %w", err)
	}
	_, err = s.exec.ExecContext(
		ctx,
		`INSERT INTO workflow_asks (
			ask_id, workflow_run_id, step_id, step_name, status, payload_json, asked_at, answered_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(ask_id) DO UPDATE SET
			status = excluded.status,
			payload_json = excluded.payload_json,
			answered_at = excluded.answered_at`,
		string(ask.ID), string(ask.WorkflowRunID), string(ask.StepID), ask.StepName,
		string(ask.Status), string(raw), formatTime(ask.AskedAt), formatNullTime(ask.AnsweredAt),
	)
	if err != nil {
		return fmt.Errorf("workflow store upsert ask (%s): %w", ask.ID, err)
	}
	return nil
}

func (s *WorkflowStore) GetAsk(ctx context.Context, askID domain.WorkflowAskID) (domain.WorkflowAsk, bool, error) {
	return queryOne(
		ctx, s.exec, fmt.Sprintf("workflow store get ask (%s)", askID),
		scanJSON[domain.WorkflowAsk](nil),
		"SELECT payload_json FROM workflow_asks WHERE ask_id = ?",
		string(askID),
	)
}

func (s *WorkflowStore) ListAsks(ctx context.Context, runID domain.WorkflowRunID) ([]domain.WorkflowAsk, error) {
	return queryRows(
		ctx, s.exec, "workflow store list asks", scanJSON[domain.WorkflowAsk](nil),
		"SELECT payload_json FROM workflow_asks WHERE workflow_run_id = ? ORDER BY asked_at ASC, ask_id ASC",
		string(runID),
	)
}

func (s *WorkflowStore) ListPendingAsks(ctx context.Context, runID domain.WorkflowRunID) ([]domain.WorkflowAsk, error) {
	where := []string{"status = 'pending'"}
	var args []any
	if runID != "" {
		where, args = append(where, "workflow_run_id = ?"), append(args, string(runID))
	}
	query, args := buildSelect("SELECT payload_json FROM workflow_asks", where, "asked_at ASC", 0, args)
	return queryRows(ctx, s.exec, "workflow store list pending asks", scanJSON[domain.WorkflowAsk](nil), query, args...)
}

func (s *WorkflowStore) ListProjectPendingAsks(ctx context.Context, projectID domain.ProjectID) ([]domain.WorkflowAsk, error) {
	return queryRows(
		ctx, s.exec, "workflow store list project pending asks", scanJSON[domain.WorkflowAsk](nil),
		`SELECT a.payload_json FROM workflow_asks a
		JOIN workflow_runs r ON r.run_id = a.workflow_run_id
		WHERE a.status = 'pending' AND r.project_id = ?
		ORDER BY a.asked_at ASC`,
		string(projectID),
	)
}

func (s *WorkflowStore) AnswerAsk(
	ctx context.Context,
	askID domain.WorkflowAskID,
	choice, reason string,
	answeredAt time.Time,
) (bool, error) {
	ask, ok, err := s.GetAsk(ctx, askID)
	if err != nil || !ok || ask.Status != domain.WorkflowAskPending {
		return false, err
	}
	ts := nowOrUTC(answeredAt).UTC()
	ask.Status = domain.WorkflowAskAnswered
	ask.Choice = choice
	ask.Reason = reason
	ask.AnsweredAt = &ts
	raw, err := json.Marshal(ask)
	if err != nil {
		return false, fmt.Errorf("workflow store marshal ask: %w", err)
	}
	return execAffectedOne(
		ctx, s.exec, fmt.Sprintf("workflow store answer ask (%s)", askID),
		`UPDATE workflow_asks
		SET status = ?, payload_json = ?, answered_at = ?
		WHERE ask_id = ? AND status = 'pending'`,
		string(ask.Status), string(raw), formatNullTime(ask.AnsweredAt), string(askID),
	)
}

type WorkflowKVEntry struct {
	Key   string `json:"key"`
	Value any    `json:"value"`
}

func (s *WorkflowStore) ListKV(ctx context.Context, prefix string) ([]WorkflowKVEntry, error) {
	var (
		query string
		args  []any
	)
	if prefix == "" {
		query = "SELECT key, value_json FROM workflow_kv ORDER BY key ASC"
	} else {
		query = "SELECT key, value_json FROM workflow_kv WHERE instr(key, ?) = 1 ORDER BY key ASC"
		args = []any{prefix}
	}
	return queryRows(ctx, s.exec, "workflow store list kv", func(r rowScanner) (WorkflowKVEntry, error) {
		var key, raw string
		if err := r.Scan(&key, &raw); err != nil {
			return WorkflowKVEntry{}, err
		}
		val, err := domain.DecodeJSONWithNumbers[any]([]byte(raw))
		if err != nil {
			return WorkflowKVEntry{}, err
		}
		return WorkflowKVEntry{Key: key, Value: val}, nil
	}, query, args...)
}

func (s *WorkflowStore) SetKV(ctx context.Context, key string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("workflow store marshal kv: %w", err)
	}
	_, err = s.exec.ExecContext(
		ctx,
		`INSERT INTO workflow_kv (key, value_json, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`,
		key, string(raw), formatTime(time.Now().UTC()),
	)
	if err != nil {
		return fmt.Errorf("workflow store set kv (%s): %w", key, err)
	}
	return nil
}

func (s *WorkflowStore) DeleteKV(ctx context.Context, key string) (bool, error) {
	return execAffectedOne(ctx, s.exec, fmt.Sprintf("workflow store delete kv (%s)", key),
		"DELETE FROM workflow_kv WHERE key = ?", key)
}

func (s *WorkflowStore) ListPendingRuns(ctx context.Context, workflowName string) ([]domain.WorkflowRun, error) {
	where := []string{"status = ?"}
	args := []any{string(domain.WorkflowRunPending)}
	if workflowName != "" {
		where = append(where, "workflow_name = ?")
		args = append(args, workflowName)
	}
	query, args := buildSelect("SELECT payload_json FROM workflow_runs", where, "updated_at ASC, rowid ASC", 0, args)
	return queryRows(ctx, s.exec, "workflow store list pending runs", scanJSON(domain.DecodeJSONWithNumbers[domain.WorkflowRun]), query, args...)
}

type BufferedSignal struct {
	BufferID     string
	ProjectID    domain.ProjectID
	WorkflowName string
	Channel      string
	SignalID     string
	Value        any
	CreatedAt    time.Time
	ExpiresAt    time.Time
}

func (s *WorkflowStore) HasBufferedSignal(ctx context.Context, projectID domain.ProjectID, signalID string) (bool, error) {
	if signalID == "" {
		return false, nil
	}
	var count int
	if err := s.exec.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM workflow_buffered_signals WHERE project_id = ? AND signal_id = ?",
		string(projectID), signalID,
	).Scan(&count); err != nil {
		return false, fmt.Errorf("workflow store check buffered signal: %w", err)
	}
	return count > 0, nil
}

func (s *WorkflowStore) BufferSignal(ctx context.Context, sig BufferedSignal) (bool, error) {
	raw, err := json.Marshal(sig.Value)
	if err != nil {
		return false, fmt.Errorf("workflow store marshal buffered signal: %w", err)
	}
	res, err := s.exec.ExecContext(
		ctx,
		`INSERT OR IGNORE INTO workflow_buffered_signals (
			buffer_id, project_id, workflow_name, channel, signal_id, payload_json, created_at, expires_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		sig.BufferID, string(sig.ProjectID), sig.WorkflowName, sig.Channel,
		nullString(sig.SignalID), string(raw), formatTime(sig.CreatedAt), formatTime(sig.ExpiresAt),
	)
	if err != nil {
		return false, fmt.Errorf("workflow store buffer signal: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("workflow store buffer signal rows affected: %w", err)
	}
	return affected > 0, nil
}

func (s *WorkflowStore) ClaimBufferedSignal(
	ctx context.Context,
	projectID domain.ProjectID,
	workflowName, channel string,
	runID domain.WorkflowRunID,
	now time.Time,
) (BufferedSignal, bool, error) {
	nowStr := formatTime(now)
	row, ok, err := queryOne(
		ctx, s.exec, "workflow store find buffered signal",
		func(r rowScanner) (BufferedSignal, error) {
			var (
				sig       BufferedSignal
				proj      string
				signalID  *string
				raw       string
				createdAt string
				expiresAt string
			)
			if err := r.Scan(&sig.BufferID, &proj, &sig.WorkflowName, &sig.Channel, &signalID, &raw, &createdAt, &expiresAt); err != nil {
				return BufferedSignal{}, err
			}
			sig.ProjectID = domain.ProjectID(proj)
			if signalID != nil {
				sig.SignalID = *signalID
			}
			val, err := domain.DecodeJSONWithNumbers[any]([]byte(raw))
			if err != nil {
				return BufferedSignal{}, err
			}
			sig.Value = val
			sig.CreatedAt, _ = parseTime(createdAt)
			sig.ExpiresAt, _ = parseTime(expiresAt)
			return sig, nil
		},
		`SELECT buffer_id, project_id, workflow_name, channel, signal_id, payload_json, created_at, expires_at
		FROM workflow_buffered_signals
		WHERE (project_id = ? OR project_id = '') AND workflow_name = ? AND channel = ?
			AND claimed_at IS NULL AND expires_at > ?
		ORDER BY CASE WHEN project_id = ? THEN 0 ELSE 1 END, created_at ASC, rowid ASC
		LIMIT 1`,
		string(projectID), workflowName, channel, nowStr, string(projectID),
	)
	if err != nil || !ok {
		return BufferedSignal{}, false, err
	}
	claimed, err := execAffectedOne(
		ctx, s.exec, "workflow store claim buffered signal",
		`UPDATE workflow_buffered_signals
		SET claimed_run_id = ?, claimed_at = ?
		WHERE buffer_id = ? AND claimed_at IS NULL`,
		string(runID), nowStr, row.BufferID,
	)
	if err != nil || !claimed {
		return BufferedSignal{}, false, err
	}
	return row, true, nil
}

func (s *WorkflowStore) PurgeExpiredBufferedSignals(ctx context.Context, now time.Time) (int64, error) {
	res, err := s.exec.ExecContext(
		ctx,
		"DELETE FROM workflow_buffered_signals WHERE expires_at <= ?",
		formatTime(now),
	)
	if err != nil {
		return 0, fmt.Errorf("workflow store purge expired buffered signals: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("workflow store purge expired buffered signals rows affected: %w", err)
	}
	return n, nil
}

func (s *WorkflowStore) CountPoolLeases(ctx context.Context, poolName string) (int, error) {
	var count int
	if err := s.exec.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM workflow_pool_leases WHERE pool_name = ?",
		poolName,
	).Scan(&count); err != nil {
		return 0, fmt.Errorf("workflow store count pool leases (%s): %w", poolName, err)
	}
	return count, nil
}

func (s *WorkflowStore) AcquirePoolLease(
	ctx context.Context,
	leaseID, poolName string,
	limit int,
	runID domain.WorkflowRunID,
	stepID domain.WorkflowStepID,
	now time.Time,
) (bool, error) {
	count, err := s.CountPoolLeases(ctx, poolName)
	if err != nil {
		return false, err
	}
	if count >= limit {
		return false, nil
	}
	_, err = s.exec.ExecContext(
		ctx,
		`INSERT INTO workflow_pool_leases (lease_id, pool_name, workflow_run_id, step_id, acquired_at)
		VALUES (?, ?, ?, ?, ?)`,
		leaseID, poolName, string(runID), string(stepID), formatTime(now),
	)
	if err != nil {
		return false, fmt.Errorf("workflow store acquire pool lease (%s): %w", poolName, err)
	}
	return true, nil
}

func (s *WorkflowStore) ReleasePoolLease(ctx context.Context, leaseID string) error {
	_, err := s.exec.ExecContext(ctx, "DELETE FROM workflow_pool_leases WHERE lease_id = ?", leaseID)
	if err != nil {
		return fmt.Errorf("workflow store release pool lease (%s): %w", leaseID, err)
	}
	return nil
}

func (s *WorkflowStore) ReleaseRunPoolLeases(ctx context.Context, runID domain.WorkflowRunID) error {
	_, err := s.exec.ExecContext(ctx, "DELETE FROM workflow_pool_leases WHERE workflow_run_id = ?", string(runID))
	if err != nil {
		return fmt.Errorf("workflow store release run pool leases (%s): %w", runID, err)
	}
	return nil
}

func (s *WorkflowStore) ReleaseAllPoolLeases(ctx context.Context) error {
	_, err := s.exec.ExecContext(ctx, "DELETE FROM workflow_pool_leases")
	if err != nil {
		return fmt.Errorf("workflow store release all pool leases: %w", err)
	}
	return nil
}

type WorkflowHookRecord struct {
	Token        string
	ProjectID    domain.ProjectID
	WorkflowName string
	HookName     string
	CreatedAt    time.Time
}

func (s *WorkflowStore) GetOrCreateHookToken(
	ctx context.Context,
	projectID domain.ProjectID,
	workflowName, hookName, candidateToken string,
	now time.Time,
) (string, error) {
	if _, err := s.exec.ExecContext(
		ctx,
		`INSERT OR IGNORE INTO workflow_hooks (token, project_id, workflow_name, hook_name, created_at)
		VALUES (?, ?, ?, ?, ?)`,
		candidateToken, string(projectID), workflowName, hookName, formatTime(now),
	); err != nil {
		return "", fmt.Errorf("workflow store create hook token: %w", err)
	}
	var token string
	if err := s.exec.QueryRowContext(
		ctx,
		"SELECT token FROM workflow_hooks WHERE project_id = ? AND workflow_name = ? AND hook_name = ?",
		string(projectID), workflowName, hookName,
	).Scan(&token); err != nil {
		return "", fmt.Errorf("workflow store read hook token: %w", err)
	}
	return token, nil
}

func (s *WorkflowStore) LookupHookByToken(ctx context.Context, token string) (WorkflowHookRecord, bool, error) {
	return queryOne(
		ctx, s.exec, "workflow store lookup hook token",
		func(r rowScanner) (WorkflowHookRecord, error) {
			var (
				rec       WorkflowHookRecord
				proj      string
				createdAt string
			)
			if err := r.Scan(&rec.Token, &proj, &rec.WorkflowName, &rec.HookName, &createdAt); err != nil {
				return WorkflowHookRecord{}, err
			}
			rec.ProjectID = domain.ProjectID(proj)
			rec.CreatedAt, _ = parseTime(createdAt)
			return rec, nil
		},
		"SELECT token, project_id, workflow_name, hook_name, created_at FROM workflow_hooks WHERE token = ?",
		token,
	)
}
