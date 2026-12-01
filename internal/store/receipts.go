package store

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/tyk-swe/xocode/internal/domain"
)

type CommandReceiptStore struct {
	exec dbExecutor
}

const receiptColumns = `command_id, aggregate_kind, aggregate_id, command_type, accepted_at, result_sequence, status, error`

func receiptArgs(r domain.CommandReceipt) []any {
	return []any{
		string(r.CommandID), string(r.AggregateKind), r.AggregateID, string(r.CommandType),
		formatTime(nowOrUTC(r.AcceptedAt)), r.ResultSequence, string(r.Status), nullString(r.Error),
	}
}

func (s *CommandReceiptStore) InsertIfAbsent(ctx context.Context, r domain.CommandReceipt) (bool, error) {
	return execAffectedOne(
		ctx, s.exec, fmt.Sprintf("receipt store insert (%s)", r.CommandID),
		"INSERT OR IGNORE INTO command_receipts ("+receiptColumns+") VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
		receiptArgs(r)...,
	)
}

func (s *CommandReceiptStore) Upsert(ctx context.Context, r domain.CommandReceipt) error {
	_, err := s.exec.ExecContext(
		ctx,
		`INSERT INTO command_receipts (`+receiptColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(command_id) DO UPDATE SET
			aggregate_kind = excluded.aggregate_kind,
			aggregate_id = excluded.aggregate_id,
			command_type = excluded.command_type,
			accepted_at = excluded.accepted_at,
			result_sequence = excluded.result_sequence,
			status = excluded.status,
			error = excluded.error`,
		receiptArgs(r)...,
	)
	if err != nil {
		return fmt.Errorf("receipt store upsert (%s): %w", r.CommandID, err)
	}
	return nil
}

func (s *CommandReceiptStore) GetByCommandID(
	ctx context.Context,
	commandID domain.CommandID,
) (domain.CommandReceipt, bool, error) {
	return queryOne(
		ctx, s.exec, fmt.Sprintf("receipt store get (%s)", commandID),
		scanReceiptRow,
		"SELECT "+receiptColumns+" FROM command_receipts WHERE command_id = ?",
		string(commandID),
	)
}

func scanReceiptRow(r rowScanner) (domain.CommandReceipt, error) {
	var (
		cid, aggKind, aggID, cmdType, acceptedStr, status string
		resultSeq                                         int64
		errVal                                            sql.NullString
	)
	if err := r.Scan(&cid, &aggKind, &aggID, &cmdType, &acceptedStr, &resultSeq, &status, &errVal); err != nil {
		return domain.CommandReceipt{}, err
	}
	acceptedAt, err := parseTime(acceptedStr)
	if err != nil {
		return domain.CommandReceipt{}, fmt.Errorf("parse accepted_at: %w", err)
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
	}, nil
}
