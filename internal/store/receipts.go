package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

// CommandReceiptStore provides idempotent command deduplication.
type CommandReceiptStore struct {
	exec dbExecutor
}

// InsertIfAbsent inserts receipt if command_id does not yet exist.
// Returns true when inserted, false when a receipt for command_id already existed.
func (s *CommandReceiptStore) InsertIfAbsent(ctx context.Context, r domain.CommandReceipt) (bool, error) {
	if r.AcceptedAt.IsZero() {
		r.AcceptedAt = time.Now().UTC()
	}
	var errVal sql.NullString
	if r.Error != "" {
		errVal = sql.NullString{String: r.Error, Valid: true}
	}
	res, err := s.exec.ExecContext(
		ctx,
		`INSERT OR IGNORE INTO command_receipts (
			command_id, aggregate_kind, aggregate_id, command_type,
			accepted_at, result_sequence, status, error
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		string(r.CommandID), string(r.AggregateKind), r.AggregateID, string(r.CommandType),
		formatTime(r.AcceptedAt), r.ResultSequence, string(r.Status), errVal,
	)
	if err != nil {
		return false, fmt.Errorf("receipt store insert (%s): %w", r.CommandID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("receipt store rows affected: %w", err)
	}
	return n == 1, nil
}

// Upsert inserts or updates a command receipt.
func (s *CommandReceiptStore) Upsert(ctx context.Context, r domain.CommandReceipt) error {
	if r.AcceptedAt.IsZero() {
		r.AcceptedAt = time.Now().UTC()
	}
	var errVal sql.NullString
	if r.Error != "" {
		errVal = sql.NullString{String: r.Error, Valid: true}
	}
	_, err := s.exec.ExecContext(
		ctx,
		`INSERT INTO command_receipts (
			command_id, aggregate_kind, aggregate_id, command_type,
			accepted_at, result_sequence, status, error
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(command_id) DO UPDATE SET
			aggregate_kind = excluded.aggregate_kind,
			aggregate_id = excluded.aggregate_id,
			command_type = excluded.command_type,
			accepted_at = excluded.accepted_at,
			result_sequence = excluded.result_sequence,
			status = excluded.status,
			error = excluded.error`,
		string(r.CommandID), string(r.AggregateKind), r.AggregateID, string(r.CommandType),
		formatTime(r.AcceptedAt), r.ResultSequence, string(r.Status), errVal,
	)
	if err != nil {
		return fmt.Errorf("receipt store upsert (%s): %w", r.CommandID, err)
	}
	return nil
}

// GetByCommandID looks up an existing receipt by command ID.
func (s *CommandReceiptStore) GetByCommandID(
	ctx context.Context,
	commandID domain.CommandID,
) (domain.CommandReceipt, bool, error) {
	var (
		cid, aggKind, aggID, cmdType, acceptedStr, status string
		resultSeq                                         int64
		errVal                                            sql.NullString
	)
	err := s.exec.QueryRowContext(
		ctx,
		`SELECT command_id, aggregate_kind, aggregate_id, command_type,
			accepted_at, result_sequence, status, error
		FROM command_receipts
		WHERE command_id = ?`,
		string(commandID),
	).Scan(&cid, &aggKind, &aggID, &cmdType, &acceptedStr, &resultSeq, &status, &errVal)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.CommandReceipt{}, false, nil
		}
		return domain.CommandReceipt{}, false, fmt.Errorf("receipt store get (%s): %w", commandID, err)
	}
	acceptedAt, err := parseTime(acceptedStr)
	if err != nil {
		return domain.CommandReceipt{}, false, fmt.Errorf("receipt store parse accepted_at: %w", err)
	}
	return domain.CommandReceipt{
		CommandID:      domain.CommandID(cid),
		AggregateKind:  domain.AggregateKind(aggKind),
		AggregateID:    aggID,
		CommandType:    domain.CommandType(cmdType),
		AcceptedAt:     acceptedAt,
		ResultSequence: resultSeq,
		Status:         domain.CommandReceiptStatus(status),
		Error:          errVal.String,
	}, true, nil
}
