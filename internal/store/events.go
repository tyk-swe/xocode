package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/tyk-swe/xocode/internal/domain"
)

type EventStore struct {
	exec dbExecutor
}

type EventQuery struct {
	AfterSequence   int64
	ThroughSequence *int64
	ThreadID        domain.ThreadID
	EventType       domain.EventType
	CommandID       domain.CommandID
	Limit           int
}

func (s *EventStore) Append(
	ctx context.Context,
	commandID *domain.CommandID,
	events []domain.DomainEvent,
) ([]domain.StoredEvent, error) {
	if len(events) == 0 {
		return nil, nil
	}
	cmdID := nullStringPtr(commandID)
	stored := make([]domain.StoredEvent, 0, len(events))
	for _, ev := range events {
		if ev.ID == "" {
			ev.ID = domain.NewEventID()
		}
		ev.OccurredAt = nowOrUTC(ev.OccurredAt)
		payload := string(ev.Payload)
		if payload == "" {
			payload = "{}"
		}
		res, err := s.exec.ExecContext(
			ctx,
			`INSERT INTO events (
				event_id, command_id, thread_id, event_type,
				run_id, node_id, driver, provider_instance_id,
				payload_json, occurred_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			string(ev.ID), cmdID, string(ev.ThreadID), string(ev.Type),
			nullStringPtr(ev.RunID), nullStringPtr(ev.NodeID),
			nullString(string(ev.Driver)), nullString(string(ev.ProviderInstanceID)),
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

func (s *EventStore) Read(ctx context.Context, q EventQuery) ([]domain.StoredEvent, error) {
	var where []string
	var args []any
	if q.AfterSequence > 0 {
		where, args = append(where, "sequence > ?"), append(args, q.AfterSequence)
	}
	if q.ThroughSequence != nil {
		where, args = append(where, "sequence <= ?"), append(args, *q.ThroughSequence)
	}
	if q.ThreadID != "" {
		where, args = append(where, "thread_id = ?"), append(args, string(q.ThreadID))
	}
	if q.EventType != "" {
		where, args = append(where, "event_type = ?"), append(args, string(q.EventType))
	}
	if q.CommandID != "" {
		where, args = append(where, "command_id = ?"), append(args, string(q.CommandID))
	}
	query, args := buildSelect(
		`SELECT sequence, event_id, command_id, thread_id, event_type,
			run_id, node_id, driver, provider_instance_id, payload_json, occurred_at
			FROM events`,
		where, "sequence ASC", q.Limit, args,
	)
	return queryRows(ctx, s.exec, "event store read", scanStoredEvent, query, args...)
}

func scanStoredEvent(r rowScanner) (domain.StoredEvent, error) {
	var (
		seq                       int64
		evID, threadID, evType    string
		cmdID, runID, nodeID      sql.NullString
		driver, instID            sql.NullString
		payloadStr, occurredAtStr string
	)
	if err := r.Scan(
		&seq, &evID, &cmdID, &threadID, &evType,
		&runID, &nodeID, &driver, &instID, &payloadStr, &occurredAtStr,
	); err != nil {
		return domain.StoredEvent{}, err
	}
	occurredAt, err := parseTime(occurredAtStr)
	if err != nil {
		return domain.StoredEvent{}, fmt.Errorf("parse occurred_at: %w", err)
	}
	return domain.StoredEvent{
		Sequence:  seq,
		CommandID: optStringPtr[domain.CommandID](cmdID),
		Event: domain.DomainEvent{
			ID:                 domain.EventID(evID),
			Type:               domain.EventType(evType),
			ThreadID:           domain.ThreadID(threadID),
			RunID:              optStringPtr[domain.RunID](runID),
			NodeID:             optStringPtr[domain.NodeID](nodeID),
			Driver:             domain.ProviderDriverKind(driver.String),
			ProviderInstanceID: domain.ProviderInstanceID(instID.String),
			Payload:            json.RawMessage(payloadStr),
			OccurredAt:         occurredAt,
		},
	}, nil
}

func (s *EventStore) LatestSequence(ctx context.Context, threadID domain.ThreadID) (int64, error) {
	query := "SELECT MAX(sequence) FROM events"
	var args []any
	if threadID != "" {
		query += " WHERE thread_id = ?"
		args = append(args, string(threadID))
	}
	var seq sql.NullInt64
	if err := s.exec.QueryRowContext(ctx, query, args...).Scan(&seq); err != nil {
		return 0, fmt.Errorf("event store latest sequence: %w", err)
	}
	return seq.Int64, nil
}

func (s *EventStore) DeleteThreadEventsExcept(ctx context.Context, threadID domain.ThreadID, keep ...domain.EventType) error {
	args := make([]any, 0, 1+len(keep))
	args = append(args, string(threadID))
	for _, eventType := range keep {
		args = append(args, string(eventType))
	}
	query := "DELETE FROM events WHERE thread_id = ? AND event_type NOT IN (" + placeholders(len(keep)) + ")"
	if _, err := s.exec.ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("event store delete thread events (%s): %w", threadID, err)
	}
	return nil
}

func (s *EventStore) ReplaceThreadEventPayloads(ctx context.Context, threadID domain.ThreadID, eventType domain.EventType, payload []byte) error {
	if _, err := s.exec.ExecContext(
		ctx, "UPDATE events SET payload_json = ? WHERE thread_id = ? AND event_type = ?",
		string(payload), string(threadID), string(eventType),
	); err != nil {
		return fmt.Errorf("event store replace %s payloads (%s): %w", eventType, threadID, err)
	}
	return nil
}
