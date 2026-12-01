package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

// WorkflowStore persists durable workflow runs, step checkpoints, and human ask gates.
type WorkflowStore struct {
	exec dbExecutor
}

// WorkflowRunFilter filters workflow run listing queries.
type WorkflowRunFilter struct {
	ProjectID domain.ProjectID
	Status    domain.WorkflowRunStatus
	Limit     int
}

// UpsertRun persists or updates a WorkflowRun.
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
			run_id, project_id, workflow_name, status, payload_json,
			started_at, updated_at, ended_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(run_id) DO UPDATE SET
			status = excluded.status,
			payload_json = excluded.payload_json,
			updated_at = excluded.updated_at,
			ended_at = excluded.ended_at`,
		string(run.ID), string(run.ProjectID), run.WorkflowName, string(run.Status), string(raw),
		formatTime(run.StartedAt), formatTime(run.UpdatedAt), formatNullTime(run.EndedAt),
	)
	if err != nil {
		return fmt.Errorf("workflow store upsert run (%s): %w", run.ID, err)
	}
	return nil
}

// GetRun loads a WorkflowRun by ID.
func (s *WorkflowStore) GetRun(ctx context.Context, runID domain.WorkflowRunID) (domain.WorkflowRun, bool, error) {
	var raw string
	err := s.exec.QueryRowContext(
		ctx,
		"SELECT payload_json FROM workflow_runs WHERE run_id = ?",
		string(runID),
	).Scan(&raw)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.WorkflowRun{}, false, nil
		}
		return domain.WorkflowRun{}, false, fmt.Errorf("workflow store get run (%s): %w", runID, err)
	}
	run, err := decodeWorkflowRun(raw)
	if err != nil {
		return domain.WorkflowRun{}, false, fmt.Errorf("workflow store unmarshal run: %w", err)
	}
	return run, true, nil
}

// ListRuns returns workflow runs newest-first.
func (s *WorkflowStore) ListRuns(ctx context.Context, filter WorkflowRunFilter) ([]domain.WorkflowRun, error) {
	var where []string
	var args []any
	if filter.ProjectID != "" {
		where = append(where, "project_id = ?")
		args = append(args, string(filter.ProjectID))
	}
	if filter.Status != "" {
		where = append(where, "status = ?")
		args = append(args, string(filter.Status))
	}

	var b strings.Builder
	b.WriteString("SELECT payload_json FROM workflow_runs")
	if len(where) > 0 {
		b.WriteString(" WHERE ")
		b.WriteString(strings.Join(where, " AND "))
	}
	b.WriteString(" ORDER BY started_at DESC, run_id ASC")
	if filter.Limit > 0 {
		b.WriteString(" LIMIT ?")
		args = append(args, filter.Limit)
	}

	rows, err := s.exec.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("workflow store list runs: %w", err)
	}
	defer rows.Close()

	var out []domain.WorkflowRun
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("workflow store scan run: %w", err)
		}
		run, err := decodeWorkflowRun(raw)
		if err != nil {
			return nil, fmt.Errorf("workflow store unmarshal run: %w", err)
		}
		out = append(out, run)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func decodeWorkflowRun(raw string) (domain.WorkflowRun, error) {
	var run domain.WorkflowRun
	payload := struct {
		*domain.WorkflowRun
		Inputs json.RawMessage `json:"inputs"`
	}{WorkflowRun: &run}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return domain.WorkflowRun{}, err
	}
	if len(payload.Inputs) == 0 {
		return run, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(payload.Inputs))
	decoder.UseNumber()
	if err := decoder.Decode(&run.Inputs); err != nil {
		return domain.WorkflowRun{}, err
	}
	return run, nil
}

// UpsertStep persists or updates a WorkflowStep checkpoint.
func (s *WorkflowStore) UpsertStep(ctx context.Context, step domain.WorkflowStep) error {
	if step.ID == "" {
		return fmt.Errorf("workflow store upsert step: empty step id")
	}
	if step.UpdatedAt.IsZero() {
		step.UpdatedAt = time.Now().UTC()
	}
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

// ListSteps returns all steps for runID in ordinal order.
func (s *WorkflowStore) ListSteps(ctx context.Context, runID domain.WorkflowRunID) ([]domain.WorkflowStep, error) {
	rows, err := s.exec.QueryContext(
		ctx,
		"SELECT payload_json FROM workflow_steps WHERE workflow_run_id = ? ORDER BY ordinal ASC, step_id ASC",
		string(runID),
	)
	if err != nil {
		return nil, fmt.Errorf("workflow store list steps: %w", err)
	}
	defer rows.Close()

	var out []domain.WorkflowStep
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("workflow store scan step: %w", err)
		}
		var step domain.WorkflowStep
		if err := json.Unmarshal([]byte(raw), &step); err != nil {
			return nil, fmt.Errorf("workflow store unmarshal step: %w", err)
		}
		out = append(out, step)
	}
	return out, rows.Err()
}

// UpsertAsk persists or updates a WorkflowAsk human gate.
func (s *WorkflowStore) UpsertAsk(ctx context.Context, ask domain.WorkflowAsk) error {
	if ask.ID == "" {
		return fmt.Errorf("workflow store upsert ask: empty ask id")
	}
	if ask.AskedAt.IsZero() {
		ask.AskedAt = time.Now().UTC()
	}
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

// GetAsk loads a WorkflowAsk by ID.
func (s *WorkflowStore) GetAsk(ctx context.Context, askID domain.WorkflowAskID) (domain.WorkflowAsk, bool, error) {
	var raw string
	err := s.exec.QueryRowContext(
		ctx,
		"SELECT payload_json FROM workflow_asks WHERE ask_id = ?",
		string(askID),
	).Scan(&raw)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.WorkflowAsk{}, false, nil
		}
		return domain.WorkflowAsk{}, false, fmt.Errorf("workflow store get ask (%s): %w", askID, err)
	}
	var ask domain.WorkflowAsk
	if err := json.Unmarshal([]byte(raw), &ask); err != nil {
		return domain.WorkflowAsk{}, false, fmt.Errorf("workflow store unmarshal ask: %w", err)
	}
	return ask, true, nil
}

func (s *WorkflowStore) ListAsks(
	ctx context.Context,
	runID domain.WorkflowRunID,
) ([]domain.WorkflowAsk, error) {
	rows, err := s.exec.QueryContext(
		ctx,
		"SELECT payload_json FROM workflow_asks WHERE workflow_run_id = ? ORDER BY asked_at ASC, ask_id ASC",
		string(runID),
	)
	if err != nil {
		return nil, fmt.Errorf("workflow store list asks: %w", err)
	}
	defer rows.Close()
	return scanWorkflowAsks(rows)
}

func (s *WorkflowStore) ListPendingAsks(
	ctx context.Context,
	runID domain.WorkflowRunID,
) ([]domain.WorkflowAsk, error) {
	var rows *sql.Rows
	var err error
	if runID == "" {
		rows, err = s.exec.QueryContext(
			ctx,
			"SELECT payload_json FROM workflow_asks WHERE status = 'pending' ORDER BY asked_at ASC",
		)
	} else {
		rows, err = s.exec.QueryContext(
			ctx,
			"SELECT payload_json FROM workflow_asks WHERE workflow_run_id = ? AND status = 'pending' ORDER BY asked_at ASC",
			string(runID),
		)
	}
	if err != nil {
		return nil, fmt.Errorf("workflow store list pending asks: %w", err)
	}
	defer rows.Close()
	return scanWorkflowAsks(rows)
}

func scanWorkflowAsks(rows *sql.Rows) ([]domain.WorkflowAsk, error) {
	var out []domain.WorkflowAsk
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("workflow store scan ask: %w", err)
		}
		var ask domain.WorkflowAsk
		if err := json.Unmarshal([]byte(raw), &ask); err != nil {
			return nil, fmt.Errorf("workflow store unmarshal ask: %w", err)
		}
		out = append(out, ask)
	}
	return out, rows.Err()
}

// AnswerAsk marks a pending WorkflowAsk as answered and returns true if it transitioned.
func (s *WorkflowStore) AnswerAsk(
	ctx context.Context,
	askID domain.WorkflowAskID,
	choice, reason string,
	answeredAt time.Time,
) (bool, error) {
	ask, ok, err := s.GetAsk(ctx, askID)
	if err != nil || !ok {
		return false, err
	}
	if ask.Status != domain.WorkflowAskPending {
		return false, nil
	}
	if answeredAt.IsZero() {
		answeredAt = time.Now().UTC()
	}
	ts := answeredAt.UTC()
	ask.Status = domain.WorkflowAskAnswered
	ask.Choice = choice
	ask.Reason = reason
	ask.AnsweredAt = &ts
	if err := s.UpsertAsk(ctx, ask); err != nil {
		return false, err
	}
	return true, nil
}
