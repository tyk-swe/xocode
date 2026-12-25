package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

const (
	DefaultPruneToolPayloadMaxBytes = 2048

	pruneProjectionBatchSize = 8
	pruneEventBatchSize      = 24
)

type ToolPayloadPruneResult struct {
	PrunedThreads int
	PrunedItems   int
	PrunedEvents  int
	BytesSaved    int64
}

type pruneState struct {
	eventOccurredAt string
	eventSequence   int64
	maxBytes        int
}

type pruneProjectionCandidate struct {
	threadID     string
	lastSequence int64
	updatedAt    string
	body         string
}

type pruneProjectionUpdate struct {
	threadID     string
	lastSequence int64
	updatedAt    string
	body         string
	hasBody      bool
	markPruned   bool
	prunedItems  int
	bytesSaved   int64
}

type pruneEventCandidate struct {
	sequence   int64
	occurredAt string
	body       string
}

type pruneEventUpdate struct {
	sequence   int64
	body       string
	bytesSaved int64
}

type wrappedTurnItemPayload struct {
	Item              domain.TurnItem `json:"item"`
	AppendOutputDelta bool            `json:"appendOutputDelta,omitempty"`
	AppendTextDelta   bool            `json:"appendTextDelta,omitempty"`
}

func (s *Store) PruneOldToolPayloads(ctx context.Context, cutoff time.Time, maxBytes int) (ToolPayloadPruneResult, error) {
	return s.pruneOldToolPayloads(ctx, cutoff, maxBytes, nil)
}

func (s *Store) pruneOldToolPayloads(
	ctx context.Context,
	cutoff time.Time,
	maxBytes int,
	afterProjectionRead func(),
) (ToolPayloadPruneResult, error) {
	limitBytes := maxBytes
	if limitBytes <= 0 {
		limitBytes = DefaultPruneToolPayloadMaxBytes
	}
	cutoffUTC := cutoff.UTC()
	cutoffStr := formatTime(cutoffUTC)

	state, err := s.preparePruneState(ctx, limitBytes)
	if err != nil {
		return ToolPayloadPruneResult{}, err
	}

	var result ToolPayloadPruneResult
	if err := s.pruneProjectionBatches(ctx, cutoffUTC, cutoffStr, limitBytes, afterProjectionRead, &result); err != nil {
		return result, err
	}
	if err := s.pruneEventBatches(ctx, cutoffStr, limitBytes, state, &result); err != nil {
		return result, err
	}
	return result, nil
}

func (s *Store) preparePruneState(ctx context.Context, maxBytes int) (pruneState, error) {
	var state pruneState
	err := s.db.QueryRowContext(
		ctx,
		`SELECT event_occurred_at, event_sequence, max_bytes
		FROM tool_payload_prune_state
		WHERE id = 1`,
	).Scan(&state.eventOccurredAt, &state.eventSequence, &state.maxBytes)
	if errors.Is(err, sql.ErrNoRows) {
		if err := s.WithTx(ctx, func(tx *Tx) error {
			return upsertPruneState(ctx, tx.tx, "", 0, maxBytes)
		}); err != nil {
			return pruneState{}, err
		}
		return pruneState{maxBytes: maxBytes}, nil
	}
	if err != nil {
		return pruneState{}, fmt.Errorf("prune tool payloads load state: %w", err)
	}
	if state.maxBytes > 0 && maxBytes < state.maxBytes {
		if err := s.WithTx(ctx, func(tx *Tx) error {
			if _, err := tx.tx.ExecContext(
				ctx,
				`UPDATE thread_projections
				SET tool_payloads_pruned_at = NULL
				WHERE tool_payloads_pruned_at IS NOT NULL`,
			); err != nil {
				return fmt.Errorf("prune tool payloads reset projection markers: %w", err)
			}
			return upsertPruneState(ctx, tx.tx, "", 0, maxBytes)
		}); err != nil {
			return pruneState{}, err
		}
		return pruneState{maxBytes: maxBytes}, nil
	}
	if maxBytes > state.maxBytes {
		if err := s.WithTx(ctx, func(tx *Tx) error {
			return upsertPruneState(ctx, tx.tx, state.eventOccurredAt, state.eventSequence, maxBytes)
		}); err != nil {
			return pruneState{}, err
		}
		return pruneState{
			eventOccurredAt: state.eventOccurredAt,
			eventSequence:   state.eventSequence,
			maxBytes:        maxBytes,
		}, nil
	}
	return state, nil
}

func upsertPruneState(ctx context.Context, exec dbExecutor, occurredAt string, sequence int64, maxBytes int) error {
	_, err := exec.ExecContext(
		ctx,
		`INSERT INTO tool_payload_prune_state (id, event_occurred_at, event_sequence, max_bytes, updated_at)
		VALUES (1, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			event_occurred_at = excluded.event_occurred_at,
			event_sequence = excluded.event_sequence,
			max_bytes = excluded.max_bytes,
			updated_at = excluded.updated_at`,
		occurredAt, sequence, maxBytes, formatTime(time.Now().UTC()),
	)
	if err != nil {
		return fmt.Errorf("prune tool payloads save state: %w", err)
	}
	return nil
}

func (s *Store) pruneProjectionBatches(
	ctx context.Context,
	cutoff time.Time,
	cutoffStr string,
	maxBytes int,
	afterRead func(),
	result *ToolPayloadPruneResult,
) error {
	var cursorUpdatedAt, cursorThreadID string
	hasCursor := false

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		candidates, err := s.readProjectionPruneBatch(ctx, cutoffStr, hasCursor, cursorUpdatedAt, cursorThreadID, pruneProjectionBatchSize)
		if err != nil {
			return err
		}
		if len(candidates) == 0 {
			return nil
		}
		last := candidates[len(candidates)-1]
		cursorUpdatedAt = last.updatedAt
		cursorThreadID = last.threadID
		hasCursor = true

		if afterRead != nil {
			afterRead()
		}

		updates, err := buildProjectionPruneUpdates(candidates, cutoff, maxBytes)
		if err != nil {
			return err
		}
		if len(updates) > 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := s.applyProjectionPruneUpdates(ctx, cutoffStr, updates, result); err != nil {
				return err
			}
		}
		if len(candidates) < pruneProjectionBatchSize {
			return nil
		}
	}
}

func (s *Store) readProjectionPruneBatch(
	ctx context.Context,
	cutoffStr string,
	hasCursor bool,
	cursorUpdatedAt string,
	cursorThreadID string,
	limit int,
) ([]pruneProjectionCandidate, error) {
	query := `SELECT thread_id, last_sequence, updated_at, projection_json
		FROM thread_projections
		WHERE deleted_at IS NULL
			AND tool_payloads_pruned_at IS NULL
			AND updated_at < ?`
	args := []any{cutoffStr}
	if hasCursor {
		query += ` AND (updated_at, thread_id) > (?, ?)`
		args = append(args, cursorUpdatedAt, cursorThreadID)
	}
	query += ` ORDER BY updated_at ASC, thread_id ASC LIMIT ?`
	args = append(args, limit)

	return queryRows(
		ctx, s.db, "prune tool payloads query projections",
		func(r rowScanner) (pruneProjectionCandidate, error) {
			var c pruneProjectionCandidate
			err := r.Scan(&c.threadID, &c.lastSequence, &c.updatedAt, &c.body)
			return c, err
		},
		query, args...,
	)
}

func buildProjectionPruneUpdates(
	candidates []pruneProjectionCandidate,
	cutoff time.Time,
	maxBytes int,
) ([]pruneProjectionUpdate, error) {
	updates := make([]pruneProjectionUpdate, 0, len(candidates))
	for _, c := range candidates {
		var proj domain.ThreadProjection
		if err := json.Unmarshal([]byte(c.body), &proj); err != nil {
			continue
		}
		if hasActiveRun(proj) {
			continue
		}
		trimmedItems, saved := trimProjectionToolPayloads(&proj, cutoff, maxBytes)
		deferred := hasDeferredToolItem(proj, cutoff, maxBytes)
		if trimmedItems > 0 {
			updatedBytes, err := json.Marshal(proj)
			if err != nil {
				return nil, err
			}
			updates = append(updates, pruneProjectionUpdate{
				threadID:     c.threadID,
				lastSequence: c.lastSequence,
				updatedAt:    c.updatedAt,
				body:         string(updatedBytes),
				hasBody:      true,
				markPruned:   !deferred,
				prunedItems:  trimmedItems,
				bytesSaved:   saved,
			})
			continue
		}
		if deferred {
			continue
		}
		updates = append(updates, pruneProjectionUpdate{
			threadID:     c.threadID,
			lastSequence: c.lastSequence,
			updatedAt:    c.updatedAt,
			markPruned:   true,
		})
	}
	return updates, nil
}

func hasDeferredToolItem(proj domain.ThreadProjection, cutoff time.Time, maxBytes int) bool {
	for i := range proj.TurnItems {
		item := &proj.TurnItems[i]
		if item.UpdatedAt.IsZero() || item.UpdatedAt.Before(cutoff) {
			continue
		}
		if !isToolTurnItem(item.Type) {
			continue
		}
		if len(item.Output) > maxBytes || len(item.DiffStr) > maxBytes {
			return true
		}
	}
	return false
}

func (s *Store) applyProjectionPruneUpdates(
	ctx context.Context,
	cutoffStr string,
	updates []pruneProjectionUpdate,
	result *ToolPayloadPruneResult,
) error {
	var prunedThreads, prunedItems int
	var bytesSaved int64

	err := s.WithTx(ctx, func(tx *Tx) error {
		prunedThreads, prunedItems, bytesSaved = 0, 0, 0
		for _, u := range updates {
			if u.hasBody {
				prunedAt := sql.NullString{String: cutoffStr, Valid: u.markPruned}
				updated, err := execAffectedOne(
					ctx, tx.tx,
					fmt.Sprintf("prune tool payloads update projection %s", u.threadID),
					`UPDATE thread_projections
					SET projection_json = ?, tool_payloads_pruned_at = ?
					WHERE thread_id = ? AND last_sequence = ? AND updated_at = ?`,
					u.body, prunedAt, u.threadID, u.lastSequence, u.updatedAt,
				)
				if err != nil {
					return err
				}
				if updated {
					prunedThreads++
					prunedItems += u.prunedItems
					bytesSaved += u.bytesSaved
				}
				continue
			}
			if _, err := tx.tx.ExecContext(
				ctx,
				`UPDATE thread_projections
				SET tool_payloads_pruned_at = ?
				WHERE thread_id = ? AND last_sequence = ? AND updated_at = ?`,
				cutoffStr, u.threadID, u.lastSequence, u.updatedAt,
			); err != nil {
				return fmt.Errorf("prune tool payloads mark projection %s: %w", u.threadID, err)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	result.PrunedThreads += prunedThreads
	result.PrunedItems += prunedItems
	result.BytesSaved += bytesSaved
	return nil
}

func (s *Store) pruneEventBatches(
	ctx context.Context,
	cutoffStr string,
	maxBytes int,
	state pruneState,
	result *ToolPayloadPruneResult,
) error {
	cursorOccurredAt := state.eventOccurredAt
	cursorSequence := state.eventSequence
	persistedOccurredAt := state.eventOccurredAt
	persistedSequence := state.eventSequence
	recordedMaxBytes := max(state.maxBytes, maxBytes)

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		candidates, err := s.readEventPruneBatch(ctx, cutoffStr, maxBytes, cursorOccurredAt, cursorSequence, pruneEventBatchSize)
		if err != nil {
			return err
		}
		if len(candidates) == 0 {
			break
		}
		last := candidates[len(candidates)-1]
		cursorOccurredAt = last.occurredAt
		cursorSequence = last.sequence

		updates, err := buildEventPruneUpdates(candidates, maxBytes)
		if err != nil {
			return err
		}
		if len(updates) > 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := s.applyEventPruneUpdates(ctx, updates, cursorOccurredAt, cursorSequence, recordedMaxBytes, result); err != nil {
				return err
			}
			persistedOccurredAt = cursorOccurredAt
			persistedSequence = cursorSequence
		}
		if len(candidates) < pruneEventBatchSize {
			break
		}
	}

	if cursorOccurredAt != persistedOccurredAt || cursorSequence != persistedSequence || recordedMaxBytes != state.maxBytes || state.maxBytes == 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.WithTx(ctx, func(tx *Tx) error {
			return upsertPruneState(ctx, tx.tx, cursorOccurredAt, cursorSequence, recordedMaxBytes)
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) readEventPruneBatch(
	ctx context.Context,
	cutoffStr string,
	maxBytes int,
	cursorOccurredAt string,
	cursorSequence int64,
	limit int,
) ([]pruneEventCandidate, error) {
	query := `SELECT sequence, occurred_at,
			CASE WHEN length(payload_json) > ? THEN payload_json ELSE '' END
		FROM events
		WHERE event_type = ?
			AND occurred_at < ?`
	args := []any{maxBytes, string(domain.EventTurnItemUpdated), cutoffStr}
	if cursorOccurredAt != "" || cursorSequence > 0 {
		query += ` AND (occurred_at, sequence) > (?, ?)`
		args = append(args, cursorOccurredAt, cursorSequence)
	}
	query += ` ORDER BY occurred_at ASC, sequence ASC LIMIT ?`
	args = append(args, limit)

	return queryRows(
		ctx, s.db, "prune tool payloads query events",
		func(r rowScanner) (pruneEventCandidate, error) {
			var c pruneEventCandidate
			err := r.Scan(&c.sequence, &c.occurredAt, &c.body)
			return c, err
		},
		query, args...,
	)
}

func buildEventPruneUpdates(candidates []pruneEventCandidate, maxBytes int) ([]pruneEventUpdate, error) {
	var updates []pruneEventUpdate
	for _, ev := range candidates {
		if ev.body == "" {
			continue
		}
		updatedBytes, saved, err := trimEventPayload(ev.body, maxBytes)
		if err != nil {
			return nil, err
		}
		if saved == 0 {
			continue
		}
		updates = append(updates, pruneEventUpdate{
			sequence:   ev.sequence,
			body:       string(updatedBytes),
			bytesSaved: saved,
		})
	}
	return updates, nil
}

func trimEventPayload(body string, maxBytes int) ([]byte, int64, error) {
	var wrapped wrappedTurnItemPayload
	if err := json.Unmarshal([]byte(body), &wrapped); err == nil && wrapped.Item.ID != "" {
		saved := trimTurnItemPayload(&wrapped.Item, maxBytes)
		if saved == 0 {
			return nil, 0, nil
		}
		updatedBytes, err := json.Marshal(wrapped)
		if err != nil {
			return nil, 0, err
		}
		return updatedBytes, saved, nil
	}
	var item domain.TurnItem
	if err := json.Unmarshal([]byte(body), &item); err != nil {
		return nil, 0, nil
	}
	saved := trimTurnItemPayload(&item, maxBytes)
	if saved == 0 {
		return nil, 0, nil
	}
	updatedBytes, err := json.Marshal(item)
	if err != nil {
		return nil, 0, err
	}
	return updatedBytes, saved, nil
}

func (s *Store) applyEventPruneUpdates(
	ctx context.Context,
	updates []pruneEventUpdate,
	watermarkOccurredAt string,
	watermarkSequence int64,
	maxBytes int,
	result *ToolPayloadPruneResult,
) error {
	var prunedEvents int
	var bytesSaved int64

	err := s.WithTx(ctx, func(tx *Tx) error {
		prunedEvents, bytesSaved = 0, 0
		for _, u := range updates {
			if _, err := tx.tx.ExecContext(
				ctx,
				`UPDATE events SET payload_json = ? WHERE sequence = ?`,
				u.body, u.sequence,
			); err != nil {
				return fmt.Errorf("prune tool payloads update event %d: %w", u.sequence, err)
			}
			prunedEvents++
			bytesSaved += u.bytesSaved
		}
		return upsertPruneState(ctx, tx.tx, watermarkOccurredAt, watermarkSequence, maxBytes)
	})
	if err != nil {
		return err
	}
	result.PrunedEvents += prunedEvents
	result.BytesSaved += bytesSaved
	return nil
}

func hasActiveRun(proj domain.ThreadProjection) bool {
	for _, r := range proj.Runs {
		if domain.IsRunActive(r.Status) {
			return true
		}
	}
	return false
}

func isToolTurnItem(kind domain.TurnItemType) bool {
	switch kind {
	case domain.TurnItemCommandExecution,
		domain.TurnItemFileRead,
		domain.TurnItemFileSearch,
		domain.TurnItemWebSearch,
		domain.TurnItemDynamicTool,
		domain.TurnItemFileChange:
		return true
	default:
		return false
	}
}

func trimProjectionToolPayloads(proj *domain.ThreadProjection, cutoff time.Time, maxBytes int) (int, int64) {
	pruned := 0
	var saved int64
	for i := range proj.TurnItems {
		item := &proj.TurnItems[i]
		if !item.UpdatedAt.IsZero() && !item.UpdatedAt.Before(cutoff) {
			continue
		}
		if s := trimTurnItemPayload(item, maxBytes); s > 0 {
			pruned++
			saved += s
		}
	}
	return pruned, saved
}

func trimTurnItemPayload(item *domain.TurnItem, maxBytes int) int64 {
	if !isToolTurnItem(item.Type) {
		return 0
	}
	var saved int64
	if len(item.Output) > maxBytes {
		original := len(item.Output)
		item.Output = fmt.Sprintf("[pruned tool output: %d bytes]", original)
		saved += int64(original - len(item.Output))
	}
	if len(item.DiffStr) > maxBytes {
		original := len(item.DiffStr)
		item.DiffStr = fmt.Sprintf("[pruned tool diff: %d bytes]", original)
		saved += int64(original - len(item.DiffStr))
	}
	return saved
}
