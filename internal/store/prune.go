package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

const DefaultPruneToolPayloadMaxBytes = 2048

type ToolPayloadPruneResult struct {
	PrunedThreads int
	PrunedItems   int
	PrunedEvents  int
	BytesSaved    int64
}

func (s *Store) PruneOldToolPayloads(ctx context.Context, cutoff time.Time, maxBytes int) (ToolPayloadPruneResult, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultPruneToolPayloadMaxBytes
	}
	cutoffStr := formatTime(cutoff.UTC())
	var result ToolPayloadPruneResult

	err := s.WithTx(ctx, func(tx *Tx) error {
		rows, err := tx.tx.QueryContext(
			ctx,
			`SELECT thread_id, projection_json FROM thread_projections
			WHERE deleted_at IS NULL AND updated_at < ?`,
			cutoffStr,
		)
		if err != nil {
			return fmt.Errorf("prune tool payloads query projections: %w", err)
		}
		type rawProj struct {
			id   string
			body string
		}
		var candidates []rawProj
		for rows.Next() {
			var id, body string
			if scanErr := rows.Scan(&id, &body); scanErr != nil {
				_ = rows.Close()
				return scanErr
			}
			candidates = append(candidates, rawProj{id: id, body: body})
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		for _, c := range candidates {
			var proj domain.ThreadProjection
			if err := json.Unmarshal([]byte(c.body), &proj); err != nil {
				continue
			}
			if hasActiveRun(proj) {
				continue
			}
			trimmedItems, saved := trimProjectionToolPayloads(&proj, cutoff, maxBytes)
			if trimmedItems == 0 {
				continue
			}
			updatedBytes, err := json.Marshal(proj)
			if err != nil {
				return err
			}
			if _, err := tx.tx.ExecContext(
				ctx,
				`UPDATE thread_projections SET projection_json = ? WHERE thread_id = ?`,
				string(updatedBytes), c.id,
			); err != nil {
				return fmt.Errorf("prune tool payloads update projection %s: %w", c.id, err)
			}
			result.PrunedThreads++
			result.PrunedItems += trimmedItems
			result.BytesSaved += saved
		}

		evRows, err := tx.tx.QueryContext(
			ctx,
			`SELECT sequence, payload_json FROM events
			WHERE occurred_at < ? AND length(payload_json) > ? AND event_type = ?`,
			cutoffStr, maxBytes, string(domain.EventTurnItemUpdated),
		)
		if err != nil {
			return fmt.Errorf("prune tool payloads query events: %w", err)
		}
		type rawEvent struct {
			seq  int64
			body string
		}
		var evCandidates []rawEvent
		for evRows.Next() {
			var seq int64
			var body string
			if scanErr := evRows.Scan(&seq, &body); scanErr != nil {
				_ = evRows.Close()
				return scanErr
			}
			evCandidates = append(evCandidates, rawEvent{seq: seq, body: body})
		}
		_ = evRows.Close()
		if err := evRows.Err(); err != nil {
			return err
		}

		type wrappedTurnItemPayload struct {
			Item              domain.TurnItem `json:"item"`
			AppendOutputDelta bool            `json:"appendOutputDelta,omitempty"`
			AppendTextDelta   bool            `json:"appendTextDelta,omitempty"`
		}
		for _, ev := range evCandidates {
			var updatedBytes []byte
			var saved int64
			var wrapped wrappedTurnItemPayload
			if err := json.Unmarshal([]byte(ev.body), &wrapped); err == nil && wrapped.Item.ID != "" {
				saved = trimTurnItemPayload(&wrapped.Item, maxBytes)
				if saved > 0 {
					updatedBytes, err = json.Marshal(wrapped)
					if err != nil {
						return err
					}
				}
			} else {
				var item domain.TurnItem
				if err := json.Unmarshal([]byte(ev.body), &item); err != nil {
					continue
				}
				saved = trimTurnItemPayload(&item, maxBytes)
				if saved > 0 {
					updatedBytes, err = json.Marshal(item)
					if err != nil {
						return err
					}
				}
			}
			if saved == 0 {
				continue
			}
			if _, err := tx.tx.ExecContext(
				ctx,
				`UPDATE events SET payload_json = ? WHERE sequence = ?`,
				string(updatedBytes), ev.seq,
			); err != nil {
				return fmt.Errorf("prune tool payloads update event %d: %w", ev.seq, err)
			}
			result.PrunedEvents++
			result.BytesSaved += saved
		}
		return nil
	})
	return result, err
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
