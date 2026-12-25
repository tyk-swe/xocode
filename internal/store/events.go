package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/tyk-swe/xocode/internal/domain"
)

const eventInsertSQL = `INSERT INTO events (
	event_id, command_id, thread_id, event_type,
	run_id, node_id, driver, provider_instance_id,
	payload_json, occurred_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

type EventStore struct {
	exec       dbExecutor
	insertStmt *sql.Stmt
}

type EventQuery struct {
	AfterSequence   int64
	ThroughSequence *int64
	ThreadID        domain.ThreadID
	ProjectID       domain.ProjectID
	EventType       domain.EventType
	EventTypes      []domain.EventType
	CommandID       domain.CommandID
	Limit           int
}

type StoredEventWithProject struct {
	StoredEvent domain.StoredEvent
	ProjectID   domain.ProjectID
}

const milestoneEventTypesPredicate = `e.event_type IN ('thread.created', 'thread.settled-updated', 'thread.archived', 'thread.unarchived', 'thread.deleted', 'run.created', 'run.updated', 'run.output-submitted', 'runtime-request.updated')`

var milestoneEventTypeSet = map[domain.EventType]struct{}{
	domain.EventThreadCreated:         {},
	domain.EventThreadSettledUpdated:  {},
	domain.EventThreadArchived:        {},
	domain.EventThreadUnarchived:      {},
	domain.EventThreadDeleted:         {},
	domain.EventRunCreated:            {},
	domain.EventRunUpdated:            {},
	domain.EventRunOutputSubmitted:    {},
	domain.EventRuntimeRequestUpdated: {},
}

func (s *EventStore) Append(
	ctx context.Context,
	commandID *domain.CommandID,
	events []domain.DomainEvent,
) ([]domain.StoredEvent, error) {
	if len(events) == 0 {
		return nil, nil
	}
	stmt, closeStmt := s.resolveInsertStmt(ctx)
	if closeStmt {
		defer stmt.Close()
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
		res, err := s.execInsert(
			ctx,
			stmt,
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

func (s *EventStore) resolveInsertStmt(ctx context.Context) (*sql.Stmt, bool) {
	if s.insertStmt == nil {
		return nil, false
	}
	if tx, ok := s.exec.(*sql.Tx); ok {
		return tx.StmtContext(ctx, s.insertStmt), true
	}
	return s.insertStmt, false
}

func (s *EventStore) execInsert(ctx context.Context, stmt *sql.Stmt, args ...any) (sql.Result, error) {
	if stmt != nil {
		return stmt.ExecContext(ctx, args...)
	}
	return s.exec.ExecContext(ctx, eventInsertSQL, args...)
}

func (s *EventStore) Read(ctx context.Context, q EventQuery) ([]domain.StoredEvent, error) {
	where, args, useMilestoneIndex := eventWhereClauses(q)
	base := `SELECT e.sequence, e.event_id, e.command_id, e.thread_id, e.event_type,
			e.run_id, e.node_id, e.driver, e.provider_instance_id, e.payload_json, e.occurred_at
			FROM events e`
	if useMilestoneIndex {
		base += ` INDEXED BY idx_events_milestone_seq`
	}
	if q.ProjectID != "" {
		base += ` CROSS JOIN thread_projections p ON p.thread_id = e.thread_id`
	}
	query, args := buildSelect(base, where, "e.sequence ASC", q.Limit, args)
	return queryRows(ctx, s.exec, "event store read", scanStoredEvent, query, args...)
}

func (s *EventStore) ReadWithProject(ctx context.Context, q EventQuery) ([]StoredEventWithProject, error) {
	if q.Limit <= 0 {
		return nil, fmt.Errorf("event store read with project: limit must be positive")
	}
	query, args := buildReadWithProjectQuery(q)
	return queryRows(ctx, s.exec, "event store read with project", scanStoredEventWithProject, query, args...)
}

func buildReadWithProjectQuery(q EventQuery) (string, []any) {
	where, args, useMilestoneIndex := eventWhereClauses(q)
	fromEvents := "FROM events e"
	if useMilestoneIndex {
		fromEvents = "FROM events e INDEXED BY idx_events_milestone_seq"
	}
	base := `SELECT e.sequence, e.event_id, e.command_id, e.thread_id, e.event_type,
			e.run_id, e.node_id, e.driver, e.provider_instance_id, e.payload_json, e.occurred_at,
			COALESCE(p.project_id, '')
			` + fromEvents + `
			LEFT JOIN thread_projections p ON p.thread_id = e.thread_id`
	if q.ProjectID != "" {
		base = `SELECT e.sequence, e.event_id, e.command_id, e.thread_id, e.event_type,
			e.run_id, e.node_id, e.driver, e.provider_instance_id, e.payload_json, e.occurred_at,
			p.project_id
			` + fromEvents + `
			CROSS JOIN thread_projections p ON p.thread_id = e.thread_id`
	}
	return buildSelect(base, where, "e.sequence ASC", q.Limit, args)
}

func eventWhereClauses(q EventQuery) ([]string, []any, bool) {
	var where []string
	var args []any
	useMilestoneIndex := false
	if q.AfterSequence > 0 {
		where, args = append(where, "e.sequence > ?"), append(args, q.AfterSequence)
	}
	if q.ThroughSequence != nil {
		where, args = append(where, "e.sequence <= ?"), append(args, *q.ThroughSequence)
	}
	if q.ThreadID != "" {
		where, args = append(where, "e.thread_id = ?"), append(args, string(q.ThreadID))
	}
	if q.ProjectID != "" {
		where, args = append(where, "p.project_id = ?"), append(args, string(q.ProjectID))
	}
	eventTypes := collectEventTypes(q.EventType, q.EventTypes)
	if len(eventTypes) > 0 {
		allMilestone := true
		for _, et := range eventTypes {
			if _, ok := milestoneEventTypeSet[et]; !ok {
				allMilestone = false
				break
			}
		}
		if allMilestone {
			where = append(where, milestoneEventTypesPredicate)
			if len(eventTypes) < len(milestoneEventTypeSet) {
				where = append(where, "e.event_type IN ("+placeholders(len(eventTypes))+")")
				for _, et := range eventTypes {
					args = append(args, string(et))
				}
			}
			useMilestoneIndex = q.ThreadID == "" && q.CommandID == ""
		} else if len(eventTypes) == 1 {
			where, args = append(where, "e.event_type = ?"), append(args, string(eventTypes[0]))
		} else {
			where = append(where, "e.event_type IN ("+placeholders(len(eventTypes))+")")
			for _, et := range eventTypes {
				args = append(args, string(et))
			}
		}
	}
	if q.CommandID != "" {
		where, args = append(where, "e.command_id = ?"), append(args, string(q.CommandID))
	}
	return where, args, useMilestoneIndex
}

func collectEventTypes(single domain.EventType, list []domain.EventType) []domain.EventType {
	if single == "" && len(list) == 0 {
		return nil
	}
	seen := make(map[domain.EventType]struct{}, len(list)+1)
	out := make([]domain.EventType, 0, len(list)+1)
	add := func(et domain.EventType) {
		if et == "" {
			return
		}
		if _, ok := seen[et]; ok {
			return
		}
		seen[et] = struct{}{}
		out = append(out, et)
	}
	add(single)
	for _, et := range list {
		add(et)
	}
	return out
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
	return buildStoredEvent(seq, evID, cmdID, threadID, evType, runID, nodeID, driver, instID, payloadStr, occurredAtStr)
}

func scanStoredEventWithProject(r rowScanner) (StoredEventWithProject, error) {
	var (
		seq                       int64
		evID, threadID, evType    string
		cmdID, runID, nodeID      sql.NullString
		driver, instID            sql.NullString
		payloadStr, occurredAtStr string
		projectID                 string
	)
	if err := r.Scan(
		&seq, &evID, &cmdID, &threadID, &evType,
		&runID, &nodeID, &driver, &instID, &payloadStr, &occurredAtStr,
		&projectID,
	); err != nil {
		return StoredEventWithProject{}, err
	}
	stored, err := buildStoredEvent(seq, evID, cmdID, threadID, evType, runID, nodeID, driver, instID, payloadStr, occurredAtStr)
	if err != nil {
		return StoredEventWithProject{}, err
	}
	return StoredEventWithProject{
		StoredEvent: stored,
		ProjectID:   domain.ProjectID(projectID),
	}, nil
}

func buildStoredEvent(
	seq int64,
	evID string,
	cmdID sql.NullString,
	threadID string,
	evType string,
	runID sql.NullString,
	nodeID sql.NullString,
	driver sql.NullString,
	instID sql.NullString,
	payloadStr string,
	occurredAtStr string,
) (domain.StoredEvent, error) {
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
