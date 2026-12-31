package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

type OutboxStore struct {
	exec       dbExecutor
	mu         sync.Mutex
	statements map[string]*sql.Stmt
}

func (s *OutboxStore) poll(ctx context.Context, query string, args ...any) (*sql.Row, error) {
	db, ok := s.exec.(*sql.DB)
	if !ok {
		return s.exec.QueryRowContext(ctx, query, args...), nil
	}
	stmt, err := s.preparePoll(ctx, db, query)
	if err != nil {
		return nil, err
	}
	return stmt.QueryRowContext(ctx, args...), nil
}

func (s *OutboxStore) preparePoll(ctx context.Context, db *sql.DB, query string) (*sql.Stmt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if stmt := s.statements[query]; stmt != nil {
		return stmt, nil
	}
	stmt, err := db.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	s.statements[query] = stmt
	return stmt, nil
}

func (s *OutboxStore) closeStatements() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, stmt := range s.statements {
		_ = stmt.Close()
	}
	clear(s.statements)
}

type ProcessLossReconcileResult struct {
	Cancelled       int
	Requeued        int
	CancelledIDs    []domain.EffectID
	RequeuedIDs     []domain.EffectID
	RetiredRequests map[domain.ThreadID][]domain.RuntimeRequestID
}

const (
	outboxColumns = `effect_id, command_id, thread_id, payload_json, status,
		attempt_count, available_at, lease_owner, created_at, updated_at, completed_at, last_error`
	outboxTitleEffectSQL     = `'` + string(domain.EffectThreadTitleGenerate) + `'`
	outboxInterruptEffectSQL = `'` + string(domain.EffectProviderTurnInterrupt) + `'`
	outboxSteerEffectSQL     = `'` + string(domain.EffectProviderTurnSteer) + `'`
	outboxAheadSQL           = `(active.status = 'running' OR (active.status = 'pending' AND active.seq < candidate.seq))`
	outboxLaneUnblockedSQL   = `NOT EXISTS (
		SELECT 1
		FROM outbox_effects AS active
		WHERE ` + outboxAheadSQL + `
			AND CASE WHEN candidate.effect_type = ` + outboxTitleEffectSQL + `
				THEN active.effect_type = ` + outboxTitleEffectSQL + `
				ELSE active.thread_id = candidate.thread_id
					AND active.effect_type != ` + outboxTitleEffectSQL + `
					AND NOT (candidate.effect_type = ` + outboxInterruptEffectSQL + ` AND active.effect_type = ` + outboxSteerEffectSQL + `)
			END
	)`
)

func (s *OutboxStore) Enqueue(ctx context.Context, effects []domain.PendingOutboxEffect) error {
	if len(effects) == 0 {
		return nil
	}
	nowStr := formatTime(time.Now().UTC())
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

func (s *OutboxStore) Get(ctx context.Context, effectID domain.EffectID) (domain.OutboxEffect, bool, error) {
	return queryOne(
		ctx, s.exec, fmt.Sprintf("outbox get (%s)", effectID), scanOutboxRow,
		"SELECT "+outboxColumns+" FROM outbox_effects WHERE effect_id = ?",
		string(effectID),
	)
}

func (s *OutboxStore) ListByCommandID(ctx context.Context, commandID domain.CommandID) ([]domain.OutboxEffect, error) {
	return queryRows(
		ctx, s.exec, "outbox list by command", scanOutboxRow,
		"SELECT "+outboxColumns+" FROM outbox_effects WHERE command_id = ? ORDER BY seq ASC",
		string(commandID),
	)
}

func (s *OutboxStore) ListByThread(
	ctx context.Context,
	threadID domain.ThreadID,
	unsettledOnly bool,
) ([]domain.OutboxEffect, error) {
	where := []string{"thread_id = ?"}
	if unsettledOnly {
		where = append(where, "status IN ('pending', 'running')")
	}
	query, args := buildSelect("SELECT "+outboxColumns+" FROM outbox_effects", where, "seq ASC", 0, []any{string(threadID)})
	return queryRows(ctx, s.exec, "outbox list by thread", scanOutboxRow, query, args...)
}

func (s *OutboxStore) ListUnsettledByTypes(
	ctx context.Context,
	types []domain.OutboxEffectType,
) (map[domain.ThreadID][]domain.OutboxEffect, error) {
	if len(types) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(types))
	for _, t := range types {
		args = append(args, string(t))
	}
	rows, err := queryRows(
		ctx, s.exec, "outbox list unsettled by types", scanOutboxRow,
		"SELECT "+outboxColumns+` FROM outbox_effects
		WHERE status IN ('pending', 'running') AND effect_type IN (`+placeholders(len(types))+`)
		ORDER BY seq ASC`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	grouped := make(map[domain.ThreadID][]domain.OutboxEffect)
	for _, eff := range rows {
		grouped[eff.ThreadID] = append(grouped[eff.ThreadID], eff)
	}
	return grouped, nil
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

func (s *OutboxStore) ClaimNext(
	ctx context.Context,
	workerID string,
	now time.Time,
) (domain.OutboxEffect, bool, error) {
	return s.claimNextFiltered(ctx, workerID, now, nil)
}

func (s *OutboxStore) ClaimNextOfTypes(
	ctx context.Context,
	workerID string,
	now time.Time,
	types []domain.OutboxEffectType,
) (domain.OutboxEffect, bool, error) {
	if len(types) == 0 {
		return domain.OutboxEffect{}, false, nil
	}
	return s.claimNextFiltered(ctx, workerID, now, types)
}

func (s *OutboxStore) claimNextFiltered(
	ctx context.Context,
	workerID string,
	now time.Time,
	types []domain.OutboxEffectType,
) (domain.OutboxEffect, bool, error) {
	nowStr := formatTime(nowOrUTC(now))
	typeFilter := ""
	var typeArgs []any
	if len(types) > 0 {
		typeFilter = " AND candidate.effect_type IN (" + placeholders(len(types)) + ")"
		typeArgs = make([]any, 0, len(types))
		for _, t := range types {
			typeArgs = append(typeArgs, string(t))
		}
	}

	checkArgs := make([]any, 0, 1+len(typeArgs))
	checkArgs = append(checkArgs, nowStr)
	checkArgs = append(checkArgs, typeArgs...)
	checkRow, err := s.poll(ctx, `SELECT 1
		FROM outbox_effects AS candidate
		WHERE candidate.status = 'pending'
			AND candidate.available_at <= ?`+typeFilter+`
			AND `+outboxLaneUnblockedSQL+`
		LIMIT 1`, checkArgs...)
	if err != nil {
		return domain.OutboxEffect{}, false, fmt.Errorf("outbox claim next: %w", err)
	}
	var due int
	if err := checkRow.Scan(&due); err != nil {
		if err == sql.ErrNoRows {
			return domain.OutboxEffect{}, false, nil
		}
		return domain.OutboxEffect{}, false, fmt.Errorf("outbox claim next: %w", err)
	}

	args := make([]any, 0, 3+len(typeArgs))
	args = append(args, workerID, nowStr, nowStr)
	args = append(args, typeArgs...)
	row, err := s.poll(ctx, `UPDATE outbox_effects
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
				AND candidate.available_at <= ?`+typeFilter+`
				AND `+outboxLaneUnblockedSQL+`
			ORDER BY candidate.available_at ASC, candidate.seq ASC
			LIMIT 1
		)
		RETURNING `+outboxColumns, args...)
	if err != nil {
		return domain.OutboxEffect{}, false, fmt.Errorf("outbox claim next: %w", err)
	}
	return scanOne(row, "outbox claim next", scanOutboxRow)
}

func (s *OutboxStore) NextClaimableAtOfTypes(ctx context.Context, types []domain.OutboxEffectType) (*time.Time, error) {
	var args []any
	typeFilter := ""
	if len(types) > 0 {
		typeFilter = " AND candidate.effect_type IN (" + placeholders(len(types)) + ")"
		args = make([]any, 0, len(types))
		for _, t := range types {
			args = append(args, string(t))
		}
	}
	var avail sql.NullString
	row, err := s.poll(ctx, `SELECT MIN(candidate.available_at)
		FROM outbox_effects AS candidate
		WHERE candidate.status = 'pending'`+typeFilter+` AND `+outboxLaneUnblockedSQL,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("outbox next claimable at: %w", err)
	}
	if err := row.Scan(&avail); err != nil {
		return nil, fmt.Errorf("outbox next claimable at: %w", err)
	}
	return parseNullTime(avail)
}

func (s *OutboxStore) Succeed(
	ctx context.Context,
	effectID domain.EffectID,
	workerID string,
	now time.Time,
) (bool, error) {
	nowStr := formatTime(nowOrUTC(now))
	return execAffectedOne(
		ctx, s.exec, fmt.Sprintf("outbox succeed (%s)", effectID),
		`UPDATE outbox_effects
		SET status = 'succeeded', lease_owner = NULL, completed_at = ?, updated_at = ?, last_error = NULL
		WHERE effect_id = ? AND status = 'running' AND lease_owner = ?`,
		nowStr, nowStr, string(effectID), workerID,
	)
}

func (s *OutboxStore) Retry(
	ctx context.Context,
	effectID domain.EffectID,
	workerID string,
	errMsg string,
	delay time.Duration,
	now time.Time,
) (bool, error) {
	ts := nowOrUTC(now)
	return execAffectedOne(
		ctx, s.exec, fmt.Sprintf("outbox retry (%s)", effectID),
		`UPDATE outbox_effects
		SET status = 'pending', available_at = ?, lease_owner = NULL, updated_at = ?, last_error = ?
		WHERE effect_id = ? AND status = 'running' AND lease_owner = ?`,
		formatTime(ts.Add(max(0, delay))), formatTime(ts), errMsg, string(effectID), workerID,
	)
}

func (s *OutboxStore) Expedite(
	ctx context.Context,
	threadID domain.ThreadID,
	now time.Time,
) error {
	nowStr := formatTime(nowOrUTC(now))
	if _, err := s.exec.ExecContext(
		ctx,
		`UPDATE outbox_effects
		SET available_at = ?, updated_at = ?
		WHERE thread_id = ? AND status = 'pending' AND available_at > ?`,
		nowStr, nowStr, string(threadID), nowStr,
	); err != nil {
		return fmt.Errorf("outbox expedite (%s): %w", threadID, err)
	}
	return nil
}

func (s *OutboxStore) Fail(
	ctx context.Context,
	effectID domain.EffectID,
	workerID string,
	errMsg string,
	now time.Time,
) (bool, error) {
	nowStr := formatTime(nowOrUTC(now))
	return execAffectedOne(
		ctx, s.exec, fmt.Sprintf("outbox fail (%s)", effectID),
		`UPDATE outbox_effects
		SET status = 'failed', lease_owner = NULL, completed_at = ?, updated_at = ?, last_error = ?
		WHERE effect_id = ? AND status = 'running' AND lease_owner = ?`,
		nowStr, nowStr, errMsg, string(effectID), workerID,
	)
}

func (s *OutboxStore) ReconcileAfterProcessLoss(
	ctx context.Context,
	now time.Time,
) (ProcessLossReconcileResult, error) {
	if db, ok := s.exec.(*sql.DB); ok {
		var result ProcessLossReconcileResult
		sqlTx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return result, fmt.Errorf("outbox reconcile begin tx: %w", err)
		}
		committed := false
		defer func() {
			if !committed {
				_ = sqlTx.Rollback()
			}
		}()
		result, err = (&OutboxStore{exec: sqlTx}).reconcileAfterProcessLoss(ctx, now)
		if err != nil {
			return ProcessLossReconcileResult{}, err
		}
		if err := sqlTx.Commit(); err != nil {
			return ProcessLossReconcileResult{}, fmt.Errorf("outbox reconcile commit tx: %w", err)
		}
		committed = true
		return result, nil
	}
	return s.reconcileAfterProcessLoss(ctx, now)
}

func (s *OutboxStore) reconcileAfterProcessLoss(
	ctx context.Context,
	now time.Time,
) (ProcessLossReconcileResult, error) {
	nowStr := formatTime(nowOrUTC(now))
	var result ProcessLossReconcileResult

	retiredReqs, err := s.listPendingRuntimeResponseRequests(ctx)
	if err != nil {
		return result, err
	}
	result.RetiredRequests = retiredReqs

	cancelled, err := s.reconcileEffectTypes(
		ctx,
		"outbox reconcile cancel process-bound",
		`UPDATE outbox_effects
		SET status = 'cancelled', lease_owner = NULL, completed_at = ?, updated_at = ?, last_error = ?
		WHERE status IN ('pending', 'running') AND effect_type IN (%s)
		RETURNING effect_id`,
		[]any{nowStr, nowStr, "Cancelled because the xocode process ended before the effect completed."},
		domain.ProcessBoundEffectTypes,
	)
	if err != nil {
		return result, err
	}

	requeued, err := s.reconcileEffectTypes(
		ctx,
		"outbox reconcile requeue replay-safe",
		`UPDATE outbox_effects
		SET status = 'pending', lease_owner = NULL, available_at = ?, updated_at = ?, last_error = ?
		WHERE status = 'running' AND effect_type IN (%s)
		RETURNING effect_id`,
		[]any{nowStr, nowStr, "Requeued after the previous xocode process ended."},
		domain.ReplaySafeEffectTypes,
	)
	if err != nil {
		return result, err
	}

	unknownRunning, err := queryRows(
		ctx, s.exec, "outbox reconcile cancel unknown running", scanStringID[domain.EffectID],
		`UPDATE outbox_effects
		SET status = 'cancelled', lease_owner = NULL, completed_at = ?, updated_at = ?, last_error = ?
		WHERE status = 'running'
		RETURNING effect_id`,
		nowStr, nowStr, "Cancelled unrecognized running effect after the previous xocode process ended.",
	)
	if err != nil {
		return result, err
	}

	result.CancelledIDs = append(cancelled, unknownRunning...)
	result.Cancelled = len(result.CancelledIDs)
	result.RequeuedIDs = requeued
	result.Requeued = len(requeued)
	return result, nil
}

func (s *OutboxStore) listPendingRuntimeResponseRequests(
	ctx context.Context,
) (map[domain.ThreadID][]domain.RuntimeRequestID, error) {
	type pair struct {
		threadID  domain.ThreadID
		requestID domain.RuntimeRequestID
	}
	rows, err := queryRows(
		ctx, s.exec, "outbox reconcile list runtime responses",
		func(r rowScanner) (pair, error) {
			var tid, raw string
			if err := r.Scan(&tid, &raw); err != nil {
				return pair{}, err
			}
			var req domain.OutboxEffectRequest
			if err := json.Unmarshal([]byte(raw), &req); err != nil {
				return pair{}, err
			}
			if req.RequestID == nil {
				return pair{}, nil
			}
			return pair{threadID: domain.ThreadID(tid), requestID: *req.RequestID}, nil
		},
		`SELECT thread_id, payload_json FROM outbox_effects
		WHERE status IN ('pending', 'running') AND effect_type = ?`,
		string(domain.EffectRuntimeRequestRespond),
	)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	out := make(map[domain.ThreadID][]domain.RuntimeRequestID)
	for _, item := range rows {
		if item.requestID == "" {
			continue
		}
		out[item.threadID] = append(out[item.threadID], item.requestID)
	}
	return out, nil
}

func (s *OutboxStore) reconcileEffectTypes(
	ctx context.Context,
	op, queryFmt string,
	prefixArgs []any,
	types []domain.OutboxEffectType,
) ([]domain.EffectID, error) {
	if len(types) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(prefixArgs)+len(types))
	args = append(args, prefixArgs...)
	for _, t := range types {
		args = append(args, string(t))
	}
	return queryRows(ctx, s.exec, op, scanStringID[domain.EffectID], fmt.Sprintf(queryFmt, placeholders(len(types))), args...)
}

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

func (s *OutboxStore) DeleteSettledForThread(ctx context.Context, threadID domain.ThreadID) error {
	if _, err := s.exec.ExecContext(
		ctx, "DELETE FROM outbox_effects WHERE thread_id = ? AND status NOT IN ('pending', 'running')", string(threadID),
	); err != nil {
		return fmt.Errorf("outbox delete settled (%s): %w", threadID, err)
	}
	return nil
}

func scanOutboxRow(scanner rowScanner) (domain.OutboxEffect, error) {
	var (
		effID, cmdID, threadID, payloadStr, status string
		attemptCount                               int
		availStr, createdStr, updatedStr           string
		leaseOwner, completedStr, lastErr          sql.NullString
	)
	if err := scanner.Scan(
		&effID, &cmdID, &threadID, &payloadStr, &status,
		&attemptCount, &availStr, &leaseOwner, &createdStr, &updatedStr, &completedStr, &lastErr,
	); err != nil {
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
