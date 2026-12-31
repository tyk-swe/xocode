package store_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
)

func TestWebhookDeliveryStoreRetentionAndHookLookup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	task := domain.ScheduledTask{
		ID:        domain.NewScheduledTaskID(),
		ProjectID: "prj_wh",
		Title:     "CI Hook",
		Prompt:    "triage failure",
		Enabled:   true,
		Schedule: domain.ScheduledTaskSchedule{
			Type: domain.ScheduleTypeWebhook,
			Webhook: &domain.WebhookScheduleConfig{
				HookID:    "whk_abc123",
				TokenHash: "deadbeef",
			},
		},
	}
	if err := st.ScheduledTasks().Upsert(ctx, task); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	got, found, err := st.ScheduledTasks().GetByHookID(ctx, "whk_abc123")
	if err != nil || !found || got.ID != task.ID {
		t.Fatalf("GetByHookID = (%+v, %v, %v), want %s", got, found, err, task.ID)
	}

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	for i := range 5 {
		d := domain.WebhookDelivery{
			ID:         domain.WebhookDeliveryID(fmt.Sprintf("whd_%02d", i)),
			TaskID:     task.ID,
			HookID:     "whk_abc123",
			Method:     "POST",
			Status:     domain.WebhookDeliverySucceeded,
			HTTPStatus: 202,
			ReceivedAt: base.Add(time.Duration(i) * time.Second),
		}
		if err := st.WebhookDeliveries().Record(ctx, d, 3); err != nil {
			t.Fatalf("Record(%d): %v", i, err)
		}
	}

	deliveries, err := st.WebhookDeliveries().ListByTask(ctx, task.ID, 10)
	if err != nil {
		t.Fatalf("ListByTask: %v", err)
	}
	if len(deliveries) != 3 {
		t.Fatalf("expected bounded retention of 3 deliveries, got %d", len(deliveries))
	}
	if deliveries[0].ID != "whd_04" || deliveries[1].ID != "whd_03" || deliveries[2].ID != "whd_02" {
		t.Fatalf("unexpected delivery order after pruning: %+v", deliveries)
	}

	if err := st.WebhookDeliveries().DeleteByTask(ctx, task.ID); err != nil {
		t.Fatalf("DeleteByTask: %v", err)
	}
	afterDelete, err := st.WebhookDeliveries().ListByHook(ctx, "whk_abc123", 10)
	if err != nil || len(afterDelete) != 0 {
		t.Fatalf("expected 0 deliveries after DeleteByTask, got len=%d err=%v", len(afterDelete), err)
	}
}
