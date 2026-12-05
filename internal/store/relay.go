package store

import (
	"context"
	"fmt"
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

func (s RelayStatus) settled() bool {
	return s == RelayApplied || s == RelayRejected || s == RelayExpired
}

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
	if _, err := s.exec.ExecContext(ctx, "UPDATE relay_requests SET payload_json = '' WHERE payload_json <> ''"); err != nil {
		return fmt.Errorf("relay store forget settled payloads: %w", err)
	}
	return nil
}

func (s *RelayStore) Submit(ctx context.Context, id domain.CommandID, commandType domain.CommandType, payload []byte) (bool, error) {
	now := formatTime(time.Now())
	return execAffectedOne(
		ctx, s.exec, fmt.Sprintf("relay store submit (%s)", id),
		`INSERT INTO relay_requests (request_id, owner_epoch, command_type, payload_json, status, created_at, updated_at)
		SELECT ?, epoch, ?, ?, ?, ?, ? FROM home_owner WHERE id = 1`,
		string(id), string(commandType), string(payload), RelayPending, now, now,
	)
}

func (s *RelayStore) Claim(ctx context.Context, epoch string) (RelayRequest, bool, error) {
	return queryOne(
		ctx, s.exec, "relay store claim", scanRelayRow,
		`UPDATE relay_requests
		SET status = ?, error = '', updated_at = ?
		WHERE request_id = (
			SELECT request_id FROM relay_requests
			WHERE status = ? AND owner_epoch = ?
			ORDER BY rowid LIMIT 1
		) AND status = ?
		RETURNING request_id, command_type, payload_json, status, error`,
		RelayClaimed, formatTime(time.Now()), RelayPending, epoch, RelayPending,
	)
}

func (s *RelayStore) Transition(
	ctx context.Context,
	id domain.CommandID,
	to RelayStatus,
	detail string,
	from ...RelayStatus,
) (bool, error) {
	if len(from) == 0 {
		return false, fmt.Errorf("relay store move %s to %s: at least one source status is required", id, to)
	}
	if !to.settled() {
		return false, fmt.Errorf("relay store move %s to %s: requests can only move to a settled status", id, to)
	}
	args := make([]any, 0, 4+len(from))
	args = append(args, to, detail, formatTime(time.Now()), string(id))
	for _, status := range from {
		args = append(args, status)
	}
	return execAffectedOne(
		ctx, s.exec, fmt.Sprintf("relay store move %s to %s", id, to),
		"UPDATE relay_requests SET status = ?, error = ?, payload_json = '', updated_at = ? WHERE request_id = ? AND status IN ("+placeholders(len(from))+")",
		args...,
	)
}

func (s *RelayStore) Get(ctx context.Context, id domain.CommandID) (RelayRequest, bool, error) {
	return queryOne(
		ctx, s.exec, fmt.Sprintf("relay store get (%s)", id), scanRelayRow,
		"SELECT request_id, command_type, payload_json, status, error FROM relay_requests WHERE request_id = ?",
		string(id),
	)
}

func scanRelayRow(r rowScanner) (RelayRequest, error) {
	var request RelayRequest
	var payload string
	if err := r.Scan(&request.ID, &request.CommandType, &payload, &request.Status, &request.Error); err != nil {
		return RelayRequest{}, err
	}
	request.Payload = []byte(payload)
	return request, nil
}
