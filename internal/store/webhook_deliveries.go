package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

const (
	DefaultWebhookDeliveryRetention = 100
	defaultWebhookDeliveryListLimit = 50
)

type WebhookDeliveryStore struct {
	exec dbExecutor
}

func (s *WebhookDeliveryStore) Record(ctx context.Context, delivery domain.WebhookDelivery, maxPerHook int) error {
	if delivery.ID == "" {
		delivery.ID = domain.NewWebhookDeliveryID()
	}
	if delivery.ReceivedAt.IsZero() {
		delivery.ReceivedAt = time.Now().UTC()
	} else {
		delivery.ReceivedAt = delivery.ReceivedAt.UTC()
	}
	if maxPerHook <= 0 {
		maxPerHook = DefaultWebhookDeliveryRetention
	}
	raw, err := json.Marshal(delivery)
	if err != nil {
		return fmt.Errorf("webhook delivery store marshal: %w", err)
	}
	_, err = s.exec.ExecContext(
		ctx,
		`INSERT INTO webhook_deliveries (
			delivery_id, task_id, hook_id, method, status, http_status, payload_json, received_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		string(delivery.ID), string(delivery.TaskID), delivery.HookID,
		delivery.Method, string(delivery.Status), delivery.HTTPStatus,
		string(raw), formatTime(delivery.ReceivedAt),
	)
	if err != nil {
		return fmt.Errorf("webhook delivery store insert (%s): %w", delivery.ID, err)
	}
	_, err = s.exec.ExecContext(
		ctx,
		`DELETE FROM webhook_deliveries
		WHERE hook_id = ?
			AND delivery_id NOT IN (
				SELECT delivery_id FROM webhook_deliveries
				WHERE hook_id = ?
				ORDER BY received_at DESC, delivery_id DESC
				LIMIT ?
			)`,
		delivery.HookID, delivery.HookID, maxPerHook,
	)
	if err != nil {
		return fmt.Errorf("webhook delivery store prune (%s): %w", delivery.HookID, err)
	}
	return nil
}

func (s *WebhookDeliveryStore) ListByTask(ctx context.Context, taskID domain.ScheduledTaskID, limit int) ([]domain.WebhookDelivery, error) {
	if taskID == "" {
		return []domain.WebhookDelivery{}, nil
	}
	if limit <= 0 {
		limit = defaultWebhookDeliveryListLimit
	}
	return queryRows(
		ctx, s.exec, fmt.Sprintf("webhook delivery store list by task (%s)", taskID),
		scanJSON[domain.WebhookDelivery](nil),
		"SELECT payload_json FROM webhook_deliveries WHERE task_id = ? ORDER BY received_at DESC, delivery_id DESC LIMIT ?",
		string(taskID), limit,
	)
}

func (s *WebhookDeliveryStore) ListByHook(ctx context.Context, hookID string, limit int) ([]domain.WebhookDelivery, error) {
	if hookID == "" {
		return []domain.WebhookDelivery{}, nil
	}
	if limit <= 0 {
		limit = defaultWebhookDeliveryListLimit
	}
	return queryRows(
		ctx, s.exec, fmt.Sprintf("webhook delivery store list by hook (%s)", hookID),
		scanJSON[domain.WebhookDelivery](nil),
		"SELECT payload_json FROM webhook_deliveries WHERE hook_id = ? ORDER BY received_at DESC, delivery_id DESC LIMIT ?",
		hookID, limit,
	)
}

func (s *WebhookDeliveryStore) DeleteByTask(ctx context.Context, taskID domain.ScheduledTaskID) error {
	if taskID == "" {
		return nil
	}
	_, err := s.exec.ExecContext(ctx, "DELETE FROM webhook_deliveries WHERE task_id = ?", string(taskID))
	if err != nil {
		return fmt.Errorf("webhook delivery store delete (%s): %w", taskID, err)
	}
	return nil
}
