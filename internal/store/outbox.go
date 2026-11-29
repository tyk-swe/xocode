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

// OutboxStore persists asynchronous side-effects with strict per-thread ordered lanes
// and honest process-loss reconciliation.
type OutboxStore struct {
	exec dbExecutor
}

// ProcessLossReconcileResult summarizes outbox cleanup performed on startup after process loss.
type ProcessLossReconcileResult struct {
	Cancelled    int
	Requeued     int
	CancelledIDs []domain.EffectID
	RequeuedIDs  []domain.EffectID
}

// Enqueue persists pending outbox effects inside the caller's transaction (idempotent on effect_id).
func (s *OutboxStore) Enqueue(ctx context.Context, effects []domain.PendingOutboxEffect) error {
	if len(effects) == 0 {
		return nil
	}
	now := time.Now().UTC()
	nowStr := formatTime(now)
	for _, eff := range effects {
		id := eff.ID
		if id == "" {
			id = domain.NewEffectID()
		}
		avail := nowStr
		if eff.AvailableAt != nil {
			avail = formatTime(*eff.AvailableAt)
		}
		payload, err := json.Marshal(eff.Request)
		if err != nil {
			return fmt.Errorf("outbox enqueue marshal (%s): %w", eff.Request.Type, err)
		}
		_, err = s.exec.ExecContext(
			ctx,
			`INSERT OR IGNORE INTO outbox_effects (
				effect_id, command_id, thread_id, effect_type,
				payload_json, status, attempt_count,
				available_at, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, 'pending', 0, ?, ?, ?)`,
			string(id), string(eff.CommandID), string(eff.ThreadID), string(eff.Request.Type),
			string(payload), avail, nowStr, nowStr,
		)
		if err != nil {
			return fmt.Errorf("outbox enqueue (%s): %w", eff.Request.Type, err)
		}
	}
	return nil
}

// Get fetches a single outbox effect by ID.
func (s *OutboxStore) Get(ctx context.Context, effectID domain.EffectID) (domain.OutboxEffect, bool, error) {
	row := s.exec.QueryRowContext(
		ctx,
		`SELECT effect_id, command_id, thread_id, payload_json, status,
			attempt_count, available_at, lease_owner, created_at, updated_at, completed_at, last_error
		FROM outbox_effects WHERE effect_id = ?`,
		string(effectID),
	)
	eff, err := scanOutboxRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.OutboxEffect{}, false, nil
		}
		return domain.OutboxEffect{}, false, fmt.Errorf("outbox get (%s): %w", effectID, err)
	}
	return eff, true, nil
}

// ListByCommandID returns all effects enqueued by commandID in lane order.
func (s *OutboxStore) ListByCommandID(ctx context.Context, commandID domain.CommandID) ([]domain.OutboxEffect, error) {
	rows, err := s.exec.QueryContext(
		ctx,
		`SELECT effect_id, command_id, thread_id, payload_json, status,
			attempt_count, available_at, lease_owner, created_at, updated_at, completed_at, last_error
		FROM outbox_effects
		WHERE command_id = ?
		ORDER BY seq ASC`,
		string(commandID),
	)
	if err != nil {
		return nil, fmt.Errorf("outbox list by command: %w", err)
	}
	defer rows.Close()
	return scanOutboxRows(rows)
}

// ListByThread returns effects for a thread in FIFO lane order.
func (s *OutboxStore) ListByThread(
	ctx context.Context,
	threadID domain.ThreadID,
	unsettledOnly bool,
) ([]domain.OutboxEffect, error) {
	query := `SELECT effect_id, command_id, thread_id, payload_json, status,
			attempt_count, available_at, lease_owner, created_at, updated_at, completed_at, last_error
		FROM outbox_effects
		WHERE thread_id = ?`
	if unsettledOnly {
		query += ` AND status IN ('pending', 'running')`
	}
	query += ` ORDER BY seq ASC`

	rows, err := s.exec.QueryContext(ctx, query, string(threadID))
	if err != nil {
		return nil, fmt.Errorf("outbox list by thread: %w", err)
	}
	defer rows.Close()
	return scanOutboxRows(rows)
}

func (s *OutboxStore) HasUnsettled(ctx context.Context, threadID *domain.ThreadID) (bool, error) {
	query := `SELECT 1 FROM outbox_effects WHERE status IN ('pending', 'running')`
	var args []any
	if threadID != nil {
		query += ` AND thread_id = ?`
		args = append(args, string(*threadID))
	}
	var unsettled bool
	if err := s.exec.QueryRowContext(ctx, "SELECT EXISTS("+query+")", args...).Scan(&unsettled); err != nil {
		return false, fmt.Errorf("outbox check unsettled: %w", err)
	}
	return unsettled, nil
}

// ClaimNext atomically leases the earliest claimable pending effect while enforcing strict
// per-thread FIFO lane ordering: no thread may have two effects running concurrently, nor
// may a later pending effect bypass an earlier pending effect (e.g. backoff retry or checkpoint).
func (s *OutboxStore) ClaimNext(
	ctx context.Context,
	workerID string,
	now time.Time,
) (domain.OutboxEffect, bool, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := formatTime(now)
	row := s.exec.QueryRowContext(
		ctx,
		`UPDATE outbox_effects
		SET
			status = 'running',
			attempt_count = attempt_count + 1,
			lease_owner = ?,
			updated_at = ?,
			last_error = NULL
		WHERE effect_id = (
			SELECT candidate.effect_id
			FROM outbox_effects AS candidate
			WHERE candidate.status = 'pending'
				AND candidate.available_at <= ?
				AND NOT EXISTS (
					SELECT 1
					FROM outbox_effects AS active
					WHERE active.thread_id = candidate.thread_id
						AND (
							active.status = 'running'
							OR (active.status = 'pending' AND active.seq < candidate.seq)
						)
				)
			ORDER BY candidate.available_at ASC, candidate.seq ASC
			LIMIT 1
		)
		RETURNING effect_id, command_id, thread_id, payload_json, status,
			attempt_count, available_at, lease_owner, created_at, updated_at, completed_at, last_error`,
		workerID, nowStr, nowStr,
	)
	eff, err := scanOutboxRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.OutboxEffect{}, false, nil
		}
		return domain.OutboxEffect{}, false, fmt.Errorf("outbox claim next: %w", err)
	}
	return eff, true, nil
}

// NextClaimableAt returns the earliest available_at among lane-head pending effects, if any.
func (s *OutboxStore) NextClaimableAt(ctx context.Context) (*time.Time, error) {
	var avail sql.NullString
	err := s.exec.QueryRowContext(
		ctx,
		`SELECT MIN(candidate.available_at)
		FROM outbox_effects AS candidate
		WHERE candidate.status = 'pending'
			AND NOT EXISTS (
				SELECT 1
				FROM outbox_effects AS active
				WHERE active.thread_id = candidate.thread_id
					AND (
						active.status = 'running'
						OR (active.status = 'pending' AND active.seq < candidate.seq)
					)
			)`,
	).Scan(&avail)
	if err != nil {
		return nil, fmt.Errorf("outbox next claimable at: %w", err)
	}
	return parseNullTime(avail)
}

// Succeed marks a leased running effect as succeeded.
func (s *OutboxStore) Succeed(
	ctx context.Context,
	effectID domain.EffectID,
	workerID string,
	now time.Time,
) (bool, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := formatTime(now)
	res, err := s.exec.ExecContext(
		ctx,
		`UPDATE outbox_effects
		SET status = 'succeeded', lease_owner = NULL, completed_at = ?, updated_at = ?, last_error = NULL
		WHERE effect_id = ? AND status = 'running' AND lease_owner = ?`,
		nowStr, nowStr, string(effectID), workerID,
	)
	if err != nil {
		return false, fmt.Errorf("outbox succeed (%s): %w", effectID, err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// Retry releases a running effect back to pending with a backoff delay.
// Because it stays ahead in seq order on its thread lane, later effects on the same thread wait.
func (s *OutboxStore) Retry(
	ctx context.Context,
	effectID domain.EffectID,
	workerID string,
	errMsg string,
	delay time.Duration,
	now time.Time,
) (bool, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if delay < 0 {
		delay = 0
	}
	nowStr := formatTime(now)
	availStr := formatTime(now.Add(delay))
	res, err := s.exec.ExecContext(
		ctx,
		`UPDATE outbox_effects
		SET status = 'pending', available_at = ?, lease_owner = NULL, updated_at = ?, last_error = ?
		WHERE effect_id = ? AND status = 'running' AND lease_owner = ?`,
		availStr, nowStr, errMsg, string(effectID), workerID,
	)
	if err != nil {
		return false, fmt.Errorf("outbox retry (%s): %w", effectID, err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// Fail marks a running effect as terminally failed, unblocking subsequent lane effects.
func (s *OutboxStore) Fail(
	ctx context.Context,
	effectID domain.EffectID,
	workerID string,
	errMsg string,
	now time.Time,
) (bool, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := formatTime(now)
	res, err := s.exec.ExecContext(
		ctx,
		`UPDATE outbox_effects
		SET status = 'failed', lease_owner = NULL, completed_at = ?, updated_at = ?, last_error = ?
		WHERE effect_id = ? AND status = 'running' AND lease_owner = ?`,
		nowStr, nowStr, errMsg, string(effectID), workerID,
	)
	if err != nil {
		return false, fmt.Errorf("outbox fail (%s): %w", effectID, err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// CancelUnsettled cancels pending or running effects on threadID matching effectTypes.
func (s *OutboxStore) CancelUnsettled(
	ctx context.Context,
	threadID domain.ThreadID,
	effectTypes []domain.OutboxEffectType,
	reason string,
	now time.Time,
) ([]domain.EffectID, error) {
	if len(effectTypes) == 0 {
		return nil, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := formatTime(now)
	placeholders, typeArgs := makeEffectTypePlaceholders(effectTypes)

	args := make([]any, 0, 4+len(typeArgs))
	args = append(args, nowStr, nowStr, reason, string(threadID))
	args = append(args, typeArgs...)

	query := fmt.Sprintf(
		`UPDATE outbox_effects
		SET status = 'cancelled', lease_owner = NULL, completed_at = ?, updated_at = ?, last_error = ?
		WHERE thread_id = ? AND status IN ('pending', 'running') AND effect_type IN (%s)
		RETURNING effect_id`,
		placeholders,
	)
	rows, err := s.exec.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("outbox cancel unsettled: %w", err)
	}
	defer rows.Close()
	return scanEffectIDs(rows)
}

// ReconcileAfterProcessLoss enforces V2 invariant #4 (Honest Crash & Exit Recovery):
//   - Retires (cancels) all unsettled process-bound effects (never blindly re-sending a prompt).
//   - Requeues running replay-safe effects back to pending so checkpoint/cleanup work finishes.
func (s *OutboxStore) ReconcileAfterProcessLoss(
	ctx context.Context,
	now time.Time,
) (ProcessLossReconcileResult, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := formatTime(now)

	var result ProcessLossReconcileResult

	// 1. Cancel process-bound pending/running effects.
	if len(domain.ProcessBoundEffectTypes) > 0 {
		ph, typeArgs := makeEffectTypePlaceholders(domain.ProcessBoundEffectTypes)
		args := make([]any, 0, 3+len(typeArgs))
		args = append(args, nowStr, nowStr, "Cancelled because the xocode process ended before the effect completed.")
		args = append(args, typeArgs...)

		q := fmt.Sprintf(
			`UPDATE outbox_effects
			SET status = 'cancelled', lease_owner = NULL, completed_at = ?, updated_at = ?, last_error = ?
			WHERE status IN ('pending', 'running') AND effect_type IN (%s)
			RETURNING effect_id`,
			ph,
		)
		rows, err := s.exec.QueryContext(ctx, q, args...)
		if err != nil {
			return result, fmt.Errorf("outbox reconcile cancel process-bound: %w", err)
		}
		ids, err := scanEffectIDs(rows)
		_ = rows.Close()
		if err != nil {
			return result, err
		}
		result.CancelledIDs = ids
		result.Cancelled = len(ids)
	}

	// 2. Requeue running replay-safe effects.
	if len(domain.ReplaySafeEffectTypes) > 0 {
		ph, typeArgs := makeEffectTypePlaceholders(domain.ReplaySafeEffectTypes)
		args := make([]any, 0, 3+len(typeArgs))
		args = append(args, nowStr, nowStr, "Requeued after the previous xocode process ended.")
		args = append(args, typeArgs...)

		q := fmt.Sprintf(
			`UPDATE outbox_effects
			SET status = 'pending', lease_owner = NULL, available_at = ?, updated_at = ?, last_error = ?
			WHERE status = 'running' AND effect_type IN (%s)
			RETURNING effect_id`,
			ph,
		)
		rows, err := s.exec.QueryContext(ctx, q, args...)
		if err != nil {
			return result, fmt.Errorf("outbox reconcile requeue replay-safe: %w", err)
		}
		ids, err := scanEffectIDs(rows)
		_ = rows.Close()
		if err != nil {
			return result, err
		}
		result.RequeuedIDs = ids
		result.Requeued = len(ids)
	}

	return result, nil
}

// PruneSettled deletes succeeded/cancelled outbox rows completed before cutoff.
func (s *OutboxStore) PruneSettled(ctx context.Context, cutoff time.Time) (int64, error) {
	res, err := s.exec.ExecContext(
		ctx,
		`DELETE FROM outbox_effects
		WHERE status IN ('succeeded', 'cancelled') AND completed_at IS NOT NULL AND completed_at < ?`,
		formatTime(cutoff),
	)
	if err != nil {
		return 0, fmt.Errorf("outbox prune settled: %w", err)
	}
	return res.RowsAffected()
}

func makeEffectTypePlaceholders(types []domain.OutboxEffectType) (string, []any) {
	ph := make([]string, len(types))
	args := make([]any, len(types))
	for i, t := range types {
		ph[i] = "?"
		args[i] = string(t)
	}
	return strings.Join(ph, ", "), args
}

func scanEffectIDs(rows *sql.Rows) ([]domain.EffectID, error) {
	var ids []domain.EffectID
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("outbox scan effect id: %w", err)
		}
		ids = append(ids, domain.EffectID(id))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("outbox iterate effect ids: %w", err)
	}
	return ids, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanOutboxRow(scanner rowScanner) (domain.OutboxEffect, error) {
	var (
		effID, cmdID, threadID, payloadStr, status string
		attemptCount                               int
		availStr, createdStr, updatedStr           string
		leaseOwner, completedStr, lastErr          sql.NullString
	)
	err := scanner.Scan(
		&effID, &cmdID, &threadID, &payloadStr, &status,
		&attemptCount, &availStr, &leaseOwner, &createdStr, &updatedStr, &completedStr, &lastErr,
	)
	if err != nil {
		return domain.OutboxEffect{}, err
	}
	var req domain.OutboxEffectRequest
	if err := json.Unmarshal([]byte(payloadStr), &req); err != nil {
		return domain.OutboxEffect{}, fmt.Errorf("unmarshal outbox request %s: %w", effID, err)
	}
	availAt, err := parseTime(availStr)
	if err != nil {
		return domain.OutboxEffect{}, err
	}
	createdAt, err := parseTime(createdStr)
	if err != nil {
		return domain.OutboxEffect{}, err
	}
	updatedAt, err := parseTime(updatedStr)
	if err != nil {
		return domain.OutboxEffect{}, err
	}
	completedAt, err := parseNullTime(completedStr)
	if err != nil {
		return domain.OutboxEffect{}, err
	}
	return domain.OutboxEffect{
		ID:           domain.EffectID(effID),
		CommandID:    domain.CommandID(cmdID),
		ThreadID:     domain.ThreadID(threadID),
		Request:      req,
		Status:       domain.OutboxEffectStatus(status),
		AttemptCount: attemptCount,
		AvailableAt:  availAt,
		LeaseOwner:   leaseOwner.String,
		CreatedAt:    createdAt,
		UpdatedAt:    updatedAt,
		CompletedAt:  completedAt,
		LastError:    lastErr.String,
	}, nil
}

func scanOutboxRows(rows *sql.Rows) ([]domain.OutboxEffect, error) {
	var out []domain.OutboxEffect
	for rows.Next() {
		eff, err := scanOutboxRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, eff)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
