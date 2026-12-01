package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

type RelayStatus string

const (
	RelayPending  RelayStatus = "pending"
	RelayClaimed  RelayStatus = "claimed"
	RelayApplied  RelayStatus = "applied"
	RelayRejected RelayStatus = "rejected"
	RelayExpired  RelayStatus = "expired"
)

type RelayRequest struct {
	ID          domain.CommandID
	CommandType domain.CommandType
	Payload     []byte
	Status      RelayStatus
	Error       string
}

type RelayStore struct{ exec dbExecutor }

func (s *RelayStore) SetOwner(ctx context.Context, epoch string) error {
	if _, err := s.exec.ExecContext(
		ctx, "INSERT INTO home_owner (id, epoch) VALUES (1, ?) ON CONFLICT (id) DO UPDATE SET epoch = excluded.epoch", epoch,
	); err != nil {
		return fmt.Errorf("relay store set owner: %w", err)
	}
	return nil
}

func (s *RelayStore) Reset(ctx context.Context, reason string) error {
	if _, err := s.exec.ExecContext(ctx, "DELETE FROM home_owner"); err != nil {
		return fmt.Errorf("relay store clear owner: %w", err)
	}
	if _, err := s.exec.ExecContext(
		ctx, "UPDATE relay_requests SET status = ?, error = ?, updated_at = ? WHERE status IN (?, ?)",
		RelayExpired, reason, formatTime(time.Now()), RelayPending, RelayClaimed,
	); err != nil {
		return fmt.Errorf("relay store expire open requests: %w", err)
	}
	return nil
}

func (s *RelayStore) Submit(ctx context.Context, id domain.CommandID, commandType domain.CommandType, payload []byte) (bool, error) {
	now := formatTime(time.Now())
	res, err := s.exec.ExecContext(
		ctx,
		`INSERT INTO relay_requests (request_id, owner_epoch, command_type, payload_json, status, created_at, updated_at)
		SELECT ?, epoch, ?, ?, ?, ?, ? FROM home_owner WHERE id = 1`,
		string(id), string(commandType), string(payload), RelayPending, now, now,
	)
	if err != nil {
		return false, fmt.Errorf("relay store submit (%s): %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("relay store rows affected: %w", err)
	}
	return n == 1, nil
}

func (s *RelayStore) Claim(ctx context.Context, epoch string) (RelayRequest, bool, error) {
	var request RelayRequest
	var payload string
	err := s.exec.QueryRowContext(
		ctx,
		`UPDATE relay_requests
		SET status = ?, error = '', updated_at = ?
		WHERE request_id = (
			SELECT request_id FROM relay_requests
			WHERE status = ? AND owner_epoch = ?
			ORDER BY rowid LIMIT 1
		) AND status = ?
		RETURNING request_id, command_type, payload_json, status, error`,
		RelayClaimed, formatTime(time.Now()), RelayPending, epoch, RelayPending,
	).Scan(&request.ID, &request.CommandType, &payload, &request.Status, &request.Error)
	if errors.Is(err, sql.ErrNoRows) {
		return RelayRequest{}, false, nil
	}
	if err != nil {
		return RelayRequest{}, false, fmt.Errorf("relay store claim: %w", err)
	}
	request.Payload = []byte(payload)
	return request, true, nil
}

func (s *RelayStore) Transition(
	ctx context.Context,
	id domain.CommandID,
	to RelayStatus,
	detail string,
	from ...RelayStatus,
) (bool, error) {
	args := []any{to, detail, formatTime(time.Now()), string(id)}
	for _, status := range from {
		args = append(args, status)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?, ", len(from)), ", ")
	res, err := s.exec.ExecContext(
		ctx,
		"UPDATE relay_requests SET status = ?, error = ?, updated_at = ? WHERE request_id = ? AND status IN ("+placeholders+")",
		args...,
	)
	if err != nil {
		return false, fmt.Errorf("relay store move %s to %s: %w", id, to, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("relay store rows affected: %w", err)
	}
	return n == 1, nil
}

func (s *RelayStore) Get(ctx context.Context, id domain.CommandID) (RelayRequest, bool, error) {
	var request RelayRequest
	var payload string
	err := s.exec.QueryRowContext(
		ctx, "SELECT request_id, command_type, payload_json, status, error FROM relay_requests WHERE request_id = ?", string(id),
	).Scan(&request.ID, &request.CommandType, &payload, &request.Status, &request.Error)
	if errors.Is(err, sql.ErrNoRows) {
		return RelayRequest{}, false, nil
	}
	if err != nil {
		return RelayRequest{}, false, fmt.Errorf("relay store get (%s): %w", id, err)
	}
	request.Payload = []byte(payload)
	return request, true, nil
}
