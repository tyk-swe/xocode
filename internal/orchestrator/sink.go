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

type LiveEvent struct {
	Sequence   int64
	ThreadID   domain.ThreadID
	Event      domain.StoredEvent
	Projection *domain.ThreadProjection
}

type Subscription struct {
	id        uint64
	threadID  domain.ThreadID
	ch        chan LiveEvent
	sink      *EventSink
	closeOnce sync.Once
}

func (s *Subscription) Events() <-chan LiveEvent { return s.ch }

func (s *Subscription) Close() {
	s.closeOnce.Do(func() { s.sink.unsubscribe(s.id, s.threadID) })
}

type CommitInput struct {
	CommandID   *domain.CommandID
	Receipt     *domain.CommandReceipt
	Events      []domain.DomainEvent
	Projections []domain.ThreadProjection
	Effects     []domain.PendingOutboxEffect
}

type CommitResult struct {
	StoredEvents     []domain.StoredEvent
	Receipt          *domain.CommandReceipt
	DuplicateReceipt bool
	LastSequence     int64
}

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

func NewEventSink(st *store.Store) *EventSink {
	return &EventSink{
		store:    st,
		byThread: make(map[domain.ThreadID]map[uint64]chan LiveEvent),
		global:   make(map[uint64]chan LiveEvent),
	}
}

func (s *EventSink) SetWakeCallback(fn func()) {
	s.wakeMu.Lock()
	s.onWake = fn
	s.wakeMu.Unlock()
}

func (s *EventSink) Subscribe(threadID domain.ThreadID) *Subscription { return s.subscribe(threadID) }

func (s *EventSink) SubscribeAll() *Subscription { return s.subscribe("") }

func (s *EventSink) subscribe(threadID domain.ThreadID) *Subscription {
	id := s.nextSubID.Add(1)
	ch := make(chan LiveEvent, defaultSubscriberBuffer)

	s.subMu.Lock()
	if s.closed {
		close(ch)
	} else if threadID == "" {
		s.global[id] = ch
	} else {
		m := s.byThread[threadID]
		if m == nil {
			m = make(map[uint64]chan LiveEvent)
			s.byThread[threadID] = m
		}
		m[id] = ch
	}
	s.subMu.Unlock()

	return &Subscription{id: id, threadID: threadID, ch: ch, sink: s}
}

func (s *EventSink) unsubscribe(id uint64, threadID domain.ThreadID) {
	s.subMu.Lock()
	defer s.subMu.Unlock()

	subs := s.global
	if threadID != "" {
		subs = s.byThread[threadID]
	}
	if ch, ok := subs[id]; ok {
		delete(subs, id)
		close(ch)
	}
	if threadID != "" && len(subs) == 0 {
		delete(s.byThread, threadID)
	}
}

func (s *EventSink) Close() {
	s.subMu.Lock()
	defer s.subMu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	for _, ch := range s.global {
		close(ch)
	}
	clear(s.global)
	for _, m := range s.byThread {
		for _, ch := range m {
			close(ch)
		}
	}
	clear(s.byThread)
}

func (s *EventSink) Commit(ctx context.Context, input CommitInput) (CommitResult, error) {
	var res CommitResult
	effects := append(slices.Clone(input.Effects), taskDeliveries(input)...)

	err := s.store.WithTx(ctx, func(tx *store.Tx) error {
		if input.Receipt != nil && input.Receipt.CommandID != "" {
			existing, found, err := tx.Receipts().GetByCommandID(ctx, input.Receipt.CommandID)
			if err != nil {
				return err
			}
			if found {
				res.Receipt = &existing
				res.DuplicateReceipt = true
				res.LastSequence = existing.ResultSequence
				return nil
			}
		}

		if len(input.Events) > 0 {
			stored, err := tx.Events().Append(ctx, input.CommandID, input.Events)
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

		for _, proj := range input.Projections {
			if err := tx.Projections().Upsert(ctx, proj, res.LastSequence); err != nil {
				return err
			}
		}
		if len(effects) > 0 {
			if err := tx.Outbox().Enqueue(ctx, effects); err != nil {
				return err
			}
		}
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
	return slices.ContainsFunc(stored, func(se domain.StoredEvent) bool {
		return len(s.byThread[se.Event.ThreadID]) > 0
	})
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
			projPtr = &p
		}
		live := LiveEvent{
			Sequence:   se.Sequence,
			ThreadID:   se.Event.ThreadID,
			Event:      se,
			Projection: projPtr,
		}
		sendLive(s.byThread[se.Event.ThreadID], live)
		sendLive(s.global, live)
	}
}

func sendLive(subs map[uint64]chan LiveEvent, live LiveEvent) {
	for _, ch := range subs {
		select {
		case ch <- live:
		default:
		}
	}
}
