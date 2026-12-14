package store

import (
	"context"
	"encoding/json"
	"fmt"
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

func (s *WorkflowStore) GetRun(ctx context.Context, runID domain.WorkflowRunID) (domain.WorkflowRun, bool, error) {
	return queryOne(
		ctx, s.exec, fmt.Sprintf("workflow store get run (%s)", runID),
		scanJSON(domain.DecodeJSONWithNumbers[domain.WorkflowRun]),
		"SELECT payload_json FROM workflow_runs WHERE run_id = ?",
		string(runID),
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
			step_id, workflow_run_id, ordinal, name, kind, status, payload_json, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(step_id) DO UPDATE SET
			ordinal = excluded.ordinal,
			name = excluded.name,
			kind = excluded.kind,
			status = excluded.status,
			payload_json = excluded.payload_json,
			updated_at = excluded.updated_at`,
		string(step.ID), string(step.WorkflowRunID), step.Ordinal, step.Name,
		string(step.Kind), string(step.Status), string(raw), formatTime(step.UpdatedAt),
	)
	if err != nil {
		return fmt.Errorf("workflow store upsert step (%s): %w", step.ID, err)
	}
	return nil
}

func (s *WorkflowStore) ListSteps(ctx context.Context, runID domain.WorkflowRunID) ([]domain.WorkflowStep, error) {
	return queryRows(
		ctx, s.exec, "workflow store list steps", scanJSON(domain.DecodeJSONWithNumbers[domain.WorkflowStep]),
		"SELECT payload_json FROM workflow_steps WHERE workflow_run_id = ? ORDER BY ordinal ASC, step_id ASC",
		string(runID),
	)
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
