package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

// EventStore persists immutable domain events with monotonic global sequence numbers.
type EventStore struct {
	exec dbExecutor
}

// EventQuery specifies filters and bounds for replaying events.
type EventQuery struct {
	AfterSequence   int64
	ThroughSequence *int64
	ThreadID        domain.ThreadID
	EventType       domain.EventType
	CommandID       domain.CommandID
	Limit           int
}

// Append writes events in order and returns each StoredEvent with its assigned sequence.
func (s *EventStore) Append(
	ctx context.Context,
	commandID *domain.CommandID,
	events []domain.DomainEvent,
) ([]domain.StoredEvent, error) {
	if len(events) == 0 {
		return nil, nil
	}
	var cmdID sql.NullString
	if commandID != nil && *commandID != "" {
		cmdID = sql.NullString{String: string(*commandID), Valid: true}
	}

	stored := make([]domain.StoredEvent, 0, len(events))
	for _, ev := range events {
		if ev.ID == "" {
			ev.ID = domain.NewEventID()
		}
		if ev.OccurredAt.IsZero() {
			ev.OccurredAt = time.Now().UTC()
		}
		payload := string(ev.Payload)
		if payload == "" {
			payload = "{}"
		}
		var runID, nodeID sql.NullString
		if ev.RunID != nil && *ev.RunID != "" {
			runID = sql.NullString{String: string(*ev.RunID), Valid: true}
		}
		if ev.NodeID != nil && *ev.NodeID != "" {
			nodeID = sql.NullString{String: string(*ev.NodeID), Valid: true}
		}
		var driver, instID sql.NullString
		if ev.Driver != "" {
			driver = sql.NullString{String: string(ev.Driver), Valid: true}
		}
		if ev.ProviderInstanceID != "" {
			instID = sql.NullString{String: string(ev.ProviderInstanceID), Valid: true}
		}

		res, err := s.exec.ExecContext(
			ctx,
			`INSERT INTO events (
				event_id, command_id, thread_id, event_type,
				run_id, node_id, driver, provider_instance_id,
				payload_json, occurred_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			string(ev.ID), cmdID, string(ev.ThreadID), string(ev.Type),
			runID, nodeID, driver, instID,
			payload, formatTime(ev.OccurredAt),
		)
		if err != nil {
			return nil, fmt.Errorf("event store append (%s): %w", ev.Type, err)
		}
		seq, err := res.LastInsertId()
		if err != nil {
			return nil, fmt.Errorf("event store last insert id: %w", err)
		}
		var copiedCmd *domain.CommandID
		if commandID != nil && *commandID != "" {
			c := *commandID
			copiedCmd = &c
		}
		stored = append(stored, domain.StoredEvent{
			Sequence:  seq,
			CommandID: copiedCmd,
			Event:     ev,
		})
	}
	return stored, nil
}

// Read returns stored events matching q in ascending sequence order (bounded replay).
func (s *EventStore) Read(ctx context.Context, q EventQuery) ([]domain.StoredEvent, error) {
	var where []string
	var args []any

	if q.AfterSequence > 0 {
		where = append(where, "sequence > ?")
		args = append(args, q.AfterSequence)
	}
	if q.ThroughSequence != nil {
		where = append(where, "sequence <= ?")
		args = append(args, *q.ThroughSequence)
	}
	if q.ThreadID != "" {
		where = append(where, "thread_id = ?")
		args = append(args, string(q.ThreadID))
	}
	if q.EventType != "" {
		where = append(where, "event_type = ?")
		args = append(args, string(q.EventType))
	}
	if q.CommandID != "" {
		where = append(where, "command_id = ?")
		args = append(args, string(q.CommandID))
	}

	var b strings.Builder
	b.WriteString(`SELECT sequence, event_id, command_id, thread_id, event_type,
		run_id, node_id, driver, provider_instance_id, payload_json, occurred_at
		FROM events`)
	if len(where) > 0 {
		b.WriteString(" WHERE ")
		b.WriteString(strings.Join(where, " AND "))
	}
	b.WriteString(" ORDER BY sequence ASC")
	if q.Limit > 0 {
		b.WriteString(" LIMIT ?")
		args = append(args, q.Limit)
	}

	rows, err := s.exec.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("event store read: %w", err)
	}
	defer rows.Close()

	var out []domain.StoredEvent
	for rows.Next() {
		var (
			seq                       int64
			evID, threadID, evType    string
			cmdID, runID, nodeID      sql.NullString
			driver, instID            sql.NullString
			payloadStr, occurredAtStr string
		)
		if err := rows.Scan(
			&seq, &evID, &cmdID, &threadID, &evType,
			&runID, &nodeID, &driver, &instID, &payloadStr, &occurredAtStr,
		); err != nil {
			return nil, fmt.Errorf("event store scan: %w", err)
		}
		occurredAt, err := parseTime(occurredAtStr)
		if err != nil {
			return nil, fmt.Errorf("event store parse occurred_at: %w", err)
		}
		ev := domain.DomainEvent{
			ID:         domain.EventID(evID),
			Type:       domain.EventType(evType),
			ThreadID:   domain.ThreadID(threadID),
			Payload:    json.RawMessage(payloadStr),
			OccurredAt: occurredAt,
		}
		if runID.Valid && runID.String != "" {
			r := domain.RunID(runID.String)
			ev.RunID = &r
		}
		if nodeID.Valid && nodeID.String != "" {
			n := domain.NodeID(nodeID.String)
			ev.NodeID = &n
		}
		if driver.Valid {
			ev.Driver = domain.ProviderDriverKind(driver.String)
		}
		if instID.Valid {
			ev.ProviderInstanceID = domain.ProviderInstanceID(instID.String)
		}
		var cid *domain.CommandID
		if cmdID.Valid && cmdID.String != "" {
			c := domain.CommandID(cmdID.String)
			cid = &c
		}
		out = append(out, domain.StoredEvent{
			Sequence:  seq,
			CommandID: cid,
			Event:     ev,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("event store iterate: %w", err)
	}
	return out, nil
}

// LatestSequence returns the highest event sequence globally or for a specific thread.
func (s *EventStore) LatestSequence(ctx context.Context, threadID domain.ThreadID) (int64, error) {
	var seq sql.NullInt64
	var err error
	if threadID == "" {
		err = s.exec.QueryRowContext(ctx, "SELECT MAX(sequence) FROM events").Scan(&seq)
	} else {
		err = s.exec.QueryRowContext(
			ctx,
			"SELECT MAX(sequence) FROM events WHERE thread_id = ?",
			string(threadID),
		).Scan(&seq)
	}
	if err != nil {
		return 0, fmt.Errorf("event store latest sequence: %w", err)
	}
	if !seq.Valid {
		return 0, nil
	}
	return seq.Int64, nil
}

// PruneBefore removes events older than cutoff and returns the number of deleted rows.
func (s *EventStore) PruneBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	res, err := s.exec.ExecContext(
		ctx,
		"DELETE FROM events WHERE occurred_at < ?",
		formatTime(cutoff),
	)
	if err != nil {
		return 0, fmt.Errorf("event store prune: %w", err)
	}
	return res.RowsAffected()
}
