package mcpserver

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/store"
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

func TestEventSubscriptionRingBufferZeroAllocsAndOrdering(t *testing.T) {
	sub := &eventSubscription{
		id:        "sub_ring",
		expiresAt: time.Now().UTC().Add(time.Hour),
		notify:    make(chan struct{}, 1),
	}
	now := time.Now().UTC()
	for i := int64(1); i <= maxEventBufferSize; i++ {
		sub.push(MilestoneEvent{Sequence: i, ID: "evt", Type: "run.completed", OccurredAt: now})
	}

	seq := int64(maxEventBufferSize)
	allocs := testing.AllocsPerRun(500, func() {
		seq++
		sub.push(MilestoneEvent{Sequence: seq, ID: "evt", Type: "run.completed", OccurredAt: now})
	})
	if allocs != 0 {
		t.Fatalf("overflow push allocs = %v, want 0", allocs)
	}

	sub.push(MilestoneEvent{Sequence: seq, ID: "dup", Type: "run.completed", OccurredAt: now})
	sub.push(MilestoneEvent{Sequence: seq - 1, ID: "old", Type: "run.completed", OccurredAt: now})

	firstPage, cursor1, dropped, _, active := sub.readAfter(0, 10)
	if !active {
		t.Fatal("expected subscription to be active")
	}
	if len(firstPage) != 10 {
		t.Fatalf("firstPage len = %d, want 10", len(firstPage))
	}
	wantFirst := seq - maxEventBufferSize + 1
	if firstPage[0].Sequence != wantFirst || cursor1 != wantFirst+9 {
		t.Fatalf("firstPage range = [%d..%d], want [%d..%d]", firstPage[0].Sequence, cursor1, wantFirst, wantFirst+9)
	}
	if dropped != uint64(seq-maxEventBufferSize) {
		t.Fatalf("dropped = %d, want %d", dropped, seq-maxEventBufferSize)
	}

	secondPage, cursor2, _, _, active := sub.readAfter(-1, 5)
	if !active || len(secondPage) != 5 || secondPage[0].Sequence != cursor1+1 || cursor2 != cursor1+5 {
		t.Fatalf("unexpected secondPage: len=%d first=%d cursor2=%d", len(secondPage), secondPage[0].Sequence, cursor2)
	}
}

func TestBackfillSubscriptionFiltersPaginationAndCancellation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "backfill.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	now := time.Now().UTC()
	p1 := domain.NewProjectID()
	p2 := domain.NewProjectID()
	t1 := domain.NewThreadID()
	t2 := domain.NewThreadID()
	orphan := domain.NewThreadID()

	for _, pair := range []struct {
		tid domain.ThreadID
		pid domain.ProjectID
	}{{t1, p1}, {t2, p2}} {
		if err := s.Projections().Upsert(ctx, domain.ThreadProjection{
			Thread: domain.AppThread{
				ID:        pair.tid,
				ProjectID: pair.pid,
				Title:     "Thread",
				Lineage:   domain.ThreadLineage{RootThreadID: pair.tid},
				CreatedAt: now,
				UpdatedAt: now,
			},
			UpdatedAt: now,
		}, 1); err != nil {
			t.Fatalf("Upsert: %v", err)
		}
		if _, err := s.DB().ExecContext(ctx, "UPDATE thread_projections SET projection_json = 'invalid-json' WHERE thread_id = ?", string(pair.tid)); err != nil {
			t.Fatalf("corrupt projection_json: %v", err)
		}
	}

	const totalMilestones = maxEventBufferSize + 40
	err = s.WithTx(ctx, func(tx *store.Tx) error {
		batch := make([]domain.DomainEvent, 0, 256)
		flush := func() error {
			if len(batch) == 0 {
				return nil
			}
			_, err := tx.Events().Append(ctx, nil, batch)
			batch = batch[:0]
			return err
		}
		batch = append(batch,
			domain.DomainEvent{ID: domain.NewEventID(), Type: domain.EventRunCreated, ThreadID: t1, Payload: []byte(`{}`), OccurredAt: now},
			domain.DomainEvent{ID: domain.NewEventID(), Type: domain.EventRunUpdated, ThreadID: t1, Payload: []byte(`{"status":"running"}`), OccurredAt: now},
			domain.DomainEvent{ID: domain.NewEventID(), Type: domain.EventThreadCreated, ThreadID: orphan, Payload: []byte(`{}`), OccurredAt: now},
		)
		for i := 0; i < totalMilestones-3; i++ {
			tid := t1
			if i%2 == 1 {
				tid = t2
			}
			batch = append(batch,
				domain.DomainEvent{ID: domain.NewEventID(), Type: domain.EventMessageUpdated, ThreadID: tid, Payload: []byte(`{}`), OccurredAt: now},
				domain.DomainEvent{ID: domain.NewEventID(), Type: domain.EventRunUpdated, ThreadID: tid, Payload: []byte(`{"status":"completed"}`), OccurredAt: now},
			)
			if len(batch) >= 200 {
				if err := flush(); err != nil {
					return err
				}
			}
		}
		return flush()
	})
	if err != nil {
		t.Fatalf("seed events: %v", err)
	}

	hub := newEventHub(Backend{Store: s}, time.Hour, false, nil)

	allSub := &eventSubscription{id: "all", expiresAt: now.Add(time.Hour), notify: make(chan struct{}, 1)}
	hub.backfillSubscription(ctx, allSub, 0)
	gotAll, _, dropped, _, _ := allSub.readAfter(0, maxEventBufferSize)
	if len(gotAll) != maxEventBufferSize {
		t.Fatalf("allSub events = %d, want %d", len(gotAll), maxEventBufferSize)
	}
	if dropped != totalMilestones-maxEventBufferSize {
		t.Fatalf("allSub dropped = %d, want %d", dropped, totalMilestones-maxEventBufferSize)
	}
	for i := 1; i < len(gotAll); i++ {
		if gotAll[i].Sequence <= gotAll[i-1].Sequence {
			t.Fatalf("events not strictly ascending at %d: %d <= %d", i, gotAll[i].Sequence, gotAll[i-1].Sequence)
		}
	}

	startedSub := &eventSubscription{
		id:         "started",
		projectID:  p1,
		eventTypes: map[string]struct{}{"run.started": {}},
		expiresAt:  now.Add(time.Hour),
		notify:     make(chan struct{}, 1),
	}
	hub.backfillSubscription(ctx, startedSub, 0)
	gotStarted, _, _, _, _ := startedSub.readAfter(0, 10)
	if len(gotStarted) != 2 {
		t.Fatalf("startedSub events = %d, want 2 (%+v)", len(gotStarted), gotStarted)
	}
	for _, ev := range gotStarted {
		if ev.Type != "run.started" || ev.ProjectID != p1 {
			t.Fatalf("unexpected started event: %+v", ev)
		}
	}

	conn, err := s.DB().Conn(ctx)
	if err != nil {
		t.Fatalf("acquire conn: %v", err)
	}
	wfOnlySub := &eventSubscription{
		id:         "wf-only",
		eventTypes: map[string]struct{}{"workflow.completed": {}},
		expiresAt:  now.Add(time.Hour),
		notify:     make(chan struct{}, 1),
	}
	hub.backfillSubscription(ctx, wfOnlySub, 0)
	_ = conn.Close()
	if gotWf, _, _, _, _ := wfOnlySub.readAfter(0, 10); len(gotWf) != 0 {
		t.Fatalf("wfOnlySub events = %d, want 0", len(gotWf))
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	canceledSub := &eventSubscription{id: "canceled", expiresAt: now.Add(time.Hour), notify: make(chan struct{}, 1)}
	hub.backfillSubscription(canceledCtx, canceledSub, 0)
	if gotCanceled, _, _, _, _ := canceledSub.readAfter(0, 10); len(gotCanceled) != 0 {
		t.Fatalf("canceledSub events = %d, want 0", len(gotCanceled))
	}
}

func TestHandleOrchestratorEventSkipsUnnecessarySQLiteQueries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "live.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	now := time.Now().UTC()
	pid := domain.NewProjectID()
	tid := domain.NewThreadID()
	if err := s.Projections().Upsert(ctx, domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:        tid,
			ProjectID: pid,
			Title:     "Live Thread",
			Lineage:   domain.ThreadLineage{RootThreadID: tid},
			CreatedAt: now,
			UpdatedAt: now,
		},
		UpdatedAt: now,
	}, 1); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if _, err := s.DB().ExecContext(ctx, "UPDATE thread_projections SET projection_json = 'invalid-json' WHERE thread_id = ?", string(tid)); err != nil {
		t.Fatalf("corrupt projection_json: %v", err)
	}

	hub := newEventHub(Backend{Store: s}, time.Hour, false, nil)

	conn, err := s.DB().Conn(ctx)
	if err != nil {
		t.Fatalf("acquire conn: %v", err)
	}

	hub.handleOrchestratorEvent(orchestrator.LiveEvent{
		ThreadID: tid,
		Event: domain.StoredEvent{
			Sequence: 10,
			Event: domain.DomainEvent{
				ID:         domain.NewEventID(),
				Type:       domain.EventThreadCreated,
				ThreadID:   tid,
				OccurredAt: now,
			},
		},
	})

	sub := &eventSubscription{
		id:        "sub_live",
		projectID: pid,
		expiresAt: now.Add(time.Hour),
		notify:    make(chan struct{}, 1),
	}
	hub.mu.Lock()
	hub.subs[sub.id] = sub
	hub.mu.Unlock()

	hub.handleOrchestratorEvent(orchestrator.LiveEvent{
		ThreadID: tid,
		Event: domain.StoredEvent{
			Sequence: 11,
			Event: domain.DomainEvent{
				ID:         domain.NewEventID(),
				Type:       domain.EventMessageUpdated,
				ThreadID:   tid,
				OccurredAt: now,
			},
		},
	})

	if err := conn.Close(); err != nil {
		t.Fatalf("release conn: %v", err)
	}

	hub.handleOrchestratorEvent(orchestrator.LiveEvent{
		ThreadID: tid,
		Event: domain.StoredEvent{
			Sequence: 12,
			Event: domain.DomainEvent{
				ID:         domain.NewEventID(),
				Type:       domain.EventThreadArchived,
				ThreadID:   tid,
				OccurredAt: now,
			},
		},
	})

	events, _, _, _, active := sub.readAfter(0, 10)
	if !active || len(events) != 1 {
		t.Fatalf("expected 1 milestone event, active=%v len=%d", active, len(events))
	}
	if events[0].Type != "thread.archived" || events[0].ProjectID != pid || events[0].Sequence != 12 {
		t.Fatalf("unexpected live milestone event: %+v", events[0])
	}
}

func seedBackfillBenchStore(tb testing.TB, nonMilestoneCount, milestoneCount int) (*store.Store, domain.ProjectID) {
	tb.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(tb.TempDir(), "bench.db"))
	if err != nil {
		tb.Fatalf("Open: %v", err)
	}
	tb.Cleanup(func() { _ = s.Close() })

	now := time.Now().UTC()
	p1 := domain.NewProjectID()
	p2 := domain.NewProjectID()
	threads := make([]domain.ThreadID, 10)
	for i := range threads {
		tid := domain.NewThreadID()
		threads[i] = tid
		pid := p1
		if i%2 == 1 {
			pid = p2
		}
		msgs := make([]domain.ConversationMessage, 20)
		for m := range msgs {
			msgs[m] = domain.ConversationMessage{
				ID:        domain.NewMessageID(),
				Role:      domain.MessageRoleAssistant,
				Text:      fmt.Sprintf("assistant response %d with representative payload content for thread %d", m, i),
				CreatedAt: now,
			}
		}
		proj := domain.ThreadProjection{
			Thread: domain.AppThread{
				ID:        tid,
				ProjectID: pid,
				Title:     fmt.Sprintf("Thread %d", i),
				Lineage:   domain.ThreadLineage{RootThreadID: tid},
				CreatedAt: now,
				UpdatedAt: now,
			},
			Messages:  msgs,
			UpdatedAt: now,
		}
		if err := s.Projections().Upsert(ctx, proj, 1); err != nil {
			tb.Fatalf("upsert projection: %v", err)
		}
	}

	err = s.WithTx(ctx, func(tx *store.Tx) error {
		const batchSize = 500
		batch := make([]domain.DomainEvent, 0, batchSize)
		flush := func() error {
			if len(batch) == 0 {
				return nil
			}
			_, err := tx.Events().Append(ctx, nil, batch)
			batch = batch[:0]
			return err
		}
		total := nonMilestoneCount + milestoneCount
		milestoneEvery := total / max(milestoneCount, 1)
		milestonesInserted := 0
		nonMilestonesInserted := 0
		for i := 0; i < total; i++ {
			tid := threads[i%len(threads)]
			var evType domain.EventType
			var payload []byte
			if milestonesInserted < milestoneCount && (nonMilestonesInserted >= nonMilestoneCount || i%milestoneEvery == 0) {
				evType = domain.EventRunUpdated
				payload = []byte(`{"status":"completed"}`)
				milestonesInserted++
			} else {
				if i%2 == 0 {
					evType = domain.EventMessageUpdated
				} else {
					evType = domain.EventTurnItemUpdated
				}
				payload = []byte(`{"delta":"streaming token chunk"}`)
				nonMilestonesInserted++
			}
			batch = append(batch, domain.DomainEvent{
				ID:         domain.NewEventID(),
				Type:       evType,
				ThreadID:   tid,
				Payload:    payload,
				OccurredAt: now,
			})
			if len(batch) >= batchSize {
				if err := flush(); err != nil {
					return err
				}
			}
		}
		return flush()
	})
	if err != nil {
		tb.Fatalf("seed events: %v", err)
	}
	return s, p1
}

func BenchmarkEventSubscriptionPushOverflow(b *testing.B) {
	sub := &eventSubscription{
		id:        "sub_bench",
		expiresAt: time.Now().UTC().Add(time.Hour),
		notify:    make(chan struct{}, 1),
	}
	now := time.Now().UTC()
	for i := int64(1); i <= maxEventBufferSize; i++ {
		sub.push(MilestoneEvent{
			Sequence:   i,
			ID:         "evt",
			Type:       "run.completed",
			OccurredAt: now,
		})
	}
	seq := int64(maxEventBufferSize)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		seq++
		sub.push(MilestoneEvent{
			Sequence:   seq,
			ID:         "evt",
			Type:       "run.completed",
			OccurredAt: now,
		})
	}
}

func BenchmarkBackfillSubscription(b *testing.B) {
	s, projectID := seedBackfillBenchStore(b, 50_000, 2_500)
	hub := newEventHub(Backend{Store: s}, time.Hour, false, nil)
	ctx := context.Background()

	b.Run("AllMilestones", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			sub := &eventSubscription{
				id:        "sub_bench",
				expiresAt: time.Now().UTC().Add(time.Hour),
				notify:    make(chan struct{}, 1),
			}
			hub.backfillSubscription(ctx, sub, 0)
		}
	})

	b.Run("ProjectFiltered", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			sub := &eventSubscription{
				id:        "sub_bench",
				projectID: projectID,
				eventTypes: map[string]struct{}{
					"run.completed": {},
				},
				expiresAt: time.Now().UTC().Add(time.Hour),
				notify:    make(chan struct{}, 1),
			}
			hub.backfillSubscription(ctx, sub, 0)
		}
	})
}
