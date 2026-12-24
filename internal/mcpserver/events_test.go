package mcpserver

import (
	"fmt"
	"testing"
	"time"
)

func TestEventSubscriptionBufferCap(t *testing.T) {
	t.Parallel()
	sub := &eventSubscription{
		id:        "sub_test",
		expiresAt: time.Now().UTC().Add(time.Hour),
		notify:    make(chan struct{}, 1),
	}
	const total = maxEventBufferSize + 25
	for i := int64(1); i <= total; i++ {
		sub.push(MilestoneEvent{
			Sequence:   i,
			ID:         fmt.Sprintf("evt_%d", i),
			Type:       "run.completed",
			OccurredAt: time.Now().UTC(),
		})
	}
	events, nextCursor, dropped, _, active := sub.readAfter(0, maxEventBufferSize)
	if !active {
		t.Fatal("expected subscription to be active")
	}
	if len(events) != maxEventBufferSize {
		t.Fatalf("buffered events = %d, want %d", len(events), maxEventBufferSize)
	}
	if dropped != 25 {
		t.Fatalf("dropped = %d, want 25", dropped)
	}
	if events[0].Sequence != 26 || events[len(events)-1].Sequence != total || nextCursor != total {
		t.Fatalf("unexpected sequence range: first=%d last=%d nextCursor=%d", events[0].Sequence, events[len(events)-1].Sequence, nextCursor)
	}
}
