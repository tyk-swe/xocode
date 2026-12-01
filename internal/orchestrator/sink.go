package orchestrator

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
)

const defaultSubscriberBuffer = 256

// LiveEvent is delivered to in-process PubSub subscribers strictly after a SQLite transaction commits.
type LiveEvent struct {
	Sequence   int64
	ThreadID   domain.ThreadID
	Event      domain.StoredEvent
	Projection *domain.ThreadProjection
}

// Subscription represents a live stream subscription for a single thread or all threads.
type Subscription struct {
	id        uint64
	threadID  domain.ThreadID // empty for global SubscribeAll
	ch        chan LiveEvent
	sink      *EventSink
	closeOnce sync.Once
}

// Events returns the read-only live event channel.
func (s *Subscription) Events() <-chan LiveEvent {
	return s.ch
}

// Close unsubscribes and closes the underlying channel cleanly (idempotent).
func (s *Subscription) Close() {
	s.closeOnce.Do(func() {
		s.sink.unsubscribe(s.id, s.threadID)
	})
}

// CommitInput bundles all state transitions committed atomically in a single SQLite TX.
type CommitInput struct {
	CommandID   *domain.CommandID
	Receipt     *domain.CommandReceipt
	Events      []domain.DomainEvent
	Projections []domain.ThreadProjection
	Effects     []domain.PendingOutboxEffect
}

// CommitResult returns the committed events and command receipt (or cached receipt if duplicate).
type CommitResult struct {
	StoredEvents     []domain.StoredEvent
	Receipt          *domain.CommandReceipt
	DuplicateReceipt bool
	LastSequence     int64
}

// EventSink enforces V2 Invariant #2: domain events, updated thread projections, command receipts,
// and outbox effects commit in ONE SQLite transaction, and subscribers + EffectWorker lanes are
// notified strictly after the transaction commits.
type EventSink struct {
	store *store.Store

	subMu     sync.RWMutex
	closed    bool
	nextSubID atomic.Uint64
	byThread  map[domain.ThreadID]map[uint64]chan LiveEvent
	global    map[uint64]chan LiveEvent

	wakeMu sync.RWMutex
	onWake func()
}

// NewEventSink creates an EventSink backed by st.
func NewEventSink(st *store.Store) *EventSink {
	return &EventSink{
		store:    st,
		byThread: make(map[domain.ThreadID]map[uint64]chan LiveEvent),
		global:   make(map[uint64]chan LiveEvent),
	}
}

// SetWakeCallback registers the function called after any transaction that enqueues outbox effects.
func (s *EventSink) SetWakeCallback(fn func()) {
	s.wakeMu.Lock()
	s.onWake = fn
	s.wakeMu.Unlock()
}

// Subscribe creates a live subscription filtered to threadID.
func (s *EventSink) Subscribe(threadID domain.ThreadID) *Subscription {
	id := s.nextSubID.Add(1)
	ch := make(chan LiveEvent, defaultSubscriberBuffer)

	s.subMu.Lock()
	if s.closed {
		close(ch)
	} else {
		m := s.byThread[threadID]
		if m == nil {
			m = make(map[uint64]chan LiveEvent)
			s.byThread[threadID] = m
		}
		m[id] = ch
	}
	s.subMu.Unlock()

	return &Subscription{
		id:       id,
		threadID: threadID,
		ch:       ch,
		sink:     s,
	}
}

// SubscribeAll creates a live subscription receiving events from all threads.
func (s *EventSink) SubscribeAll() *Subscription {
	id := s.nextSubID.Add(1)
	ch := make(chan LiveEvent, defaultSubscriberBuffer)

	s.subMu.Lock()
	if s.closed {
		close(ch)
	} else {
		s.global[id] = ch
	}
	s.subMu.Unlock()

	return &Subscription{
		id:   id,
		ch:   ch,
		sink: s,
	}
}

func (s *EventSink) unsubscribe(id uint64, threadID domain.ThreadID) {
	s.subMu.Lock()
	defer s.subMu.Unlock()

	if threadID == "" {
		if ch, ok := s.global[id]; ok {
			delete(s.global, id)
			close(ch)
		}
		return
	}
	if m, ok := s.byThread[threadID]; ok {
		if ch, exists := m[id]; exists {
			delete(m, id)
			close(ch)
		}
		if len(m) == 0 {
			delete(s.byThread, threadID)
		}
	}
}

// Close shuts down all active subscriptions cleanly.
func (s *EventSink) Close() {
	s.subMu.Lock()
	if s.closed {
		s.subMu.Unlock()
		return
	}
	s.closed = true
	for id, ch := range s.global {
		delete(s.global, id)
		close(ch)
	}
	for tid, m := range s.byThread {
		for id, ch := range m {
			delete(m, id)
			close(ch)
		}
		delete(s.byThread, tid)
	}
	s.subMu.Unlock()
}

// Commit atomically writes events, projections, command receipt, and outbox effects in one
// SQLite transaction, then publishes live updates and wakes EffectWorker lanes post-commit.
func (s *EventSink) Commit(ctx context.Context, input CommitInput) (CommitResult, error) {
	var res CommitResult
	effects := append(slices.Clone(input.Effects), taskDeliveries(input)...)

	err := s.store.WithTx(ctx, func(tx *store.Tx) error {
		// 1. Idempotency check inside the transaction so concurrent duplicate commands cannot double-commit.
		if input.Receipt != nil && input.Receipt.CommandID != "" {
			existing, found, err := tx.Receipts().GetByCommandID(ctx, input.Receipt.CommandID)
			if err != nil {
				return err
			}
			if found {
				cp := existing
				res.Receipt = &cp
				res.DuplicateReceipt = true
				res.LastSequence = existing.ResultSequence
				return nil
			}
		}

		// 2. Append immutable domain events.
		var stored []domain.StoredEvent
		if len(input.Events) > 0 {
			var err error
			stored, err = tx.Events().Append(ctx, input.CommandID, input.Events)
			if err != nil {
				return err
			}
			res.StoredEvents = stored
			res.LastSequence = stored[len(stored)-1].Sequence
		} else {
			latest, err := tx.Events().LatestSequence(ctx, "")
			if err != nil {
				return err
			}
			res.LastSequence = latest
		}

		// 3. Upsert materialized thread projections.
		for _, proj := range input.Projections {
			if err := tx.Projections().Upsert(ctx, proj, res.LastSequence); err != nil {
				return err
			}
		}

		// 4. Enqueue outbox effects.
		if len(effects) > 0 {
			if err := tx.Outbox().Enqueue(ctx, effects); err != nil {
				return err
			}
		}

		// 5. Persist command receipt.
		if input.Receipt != nil && input.Receipt.CommandID != "" {
			r := *input.Receipt
			r.ResultSequence = res.LastSequence
			inserted, err := tx.Receipts().InsertIfAbsent(ctx, r)
			if err != nil {
				return err
			}
			if !inserted {
				return fmt.Errorf("event sink: concurrent duplicate command receipt %s", r.CommandID)
			}
			res.Receipt = &r
		}

		return nil
	})
	if err != nil {
		return CommitResult{}, err
	}

	if res.DuplicateReceipt {
		return res, nil
	}

	if len(res.StoredEvents) > 0 && s.hasSubscribersFor(res.StoredEvents) {
		projByThread := make(map[domain.ThreadID]domain.ThreadProjection, len(input.Projections))
		for _, p := range input.Projections {
			projByThread[p.Thread.ID] = CloneProjection(p)
		}
		s.publish(res.StoredEvents, projByThread)
	}

	// Post-commit: wake EffectWorker lanes when new effects were enqueued.
	if len(effects) > 0 {
		s.wakeMu.RLock()
		wake := s.onWake
		s.wakeMu.RUnlock()
		if wake != nil {
			wake()
		}
	}

	return res, nil
}

func (s *EventSink) hasSubscribersFor(stored []domain.StoredEvent) bool {
	s.subMu.RLock()
	defer s.subMu.RUnlock()
	if s.closed {
		return false
	}
	if len(s.global) > 0 {
		return true
	}
	for _, se := range stored {
		if len(s.byThread[se.Event.ThreadID]) > 0 {
			return true
		}
	}
	return false
}

func (s *EventSink) publish(stored []domain.StoredEvent, projByThread map[domain.ThreadID]domain.ThreadProjection) {
	s.subMu.RLock()
	defer s.subMu.RUnlock()
	if s.closed {
		return
	}

	for _, se := range stored {
		var projPtr *domain.ThreadProjection
		if p, ok := projByThread[se.Event.ThreadID]; ok {
			cp := p
			projPtr = &cp
		}
		live := LiveEvent{
			Sequence:   se.Sequence,
			ThreadID:   se.Event.ThreadID,
			Event:      se,
			Projection: projPtr,
		}
		if subs := s.byThread[se.Event.ThreadID]; len(subs) > 0 {
			for _, ch := range subs {
				select {
				case ch <- live:
				default:
				}
			}
		}
		for _, ch := range s.global {
			select {
			case ch <- live:
			default:
			}
		}
	}
}
