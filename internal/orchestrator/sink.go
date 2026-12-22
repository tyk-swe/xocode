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

type subscriptionMode uint8

const (
	everyEvent subscriptionMode = iota
	committedProjections
	wakeOnly
)

type LiveEvent struct {
	SingleEvent     bool
	ProjectsChanged bool
	Sequence        int64
	ThreadID        domain.ThreadID
	Event           domain.StoredEvent
	Projection      *domain.ThreadProjection
}

type Subscription struct {
	id        uint64
	threadID  domain.ThreadID
	mode      subscriptionMode
	commandID domain.CommandID
	ch        chan LiveEvent
	dropped   atomic.Uint64
	sink      *EventSink
	closeOnce sync.Once
}

func (s *Subscription) Events() <-chan LiveEvent { return s.ch }

func (s *Subscription) Dropped() uint64 { return s.dropped.Load() }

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

	commitMu   sync.Mutex
	subMu      sync.RWMutex
	closed     bool
	nextSubID  atomic.Uint64
	projectSeq atomic.Int64
	byThread   map[domain.ThreadID]map[uint64]*Subscription
	global     map[uint64]*Subscription

	wakeMu sync.RWMutex
	onWake func()
}

func NewEventSink(st *store.Store) *EventSink {
	return &EventSink{
		store:    st,
		byThread: make(map[domain.ThreadID]map[uint64]*Subscription),
		global:   make(map[uint64]*Subscription),
	}
}

func (s *EventSink) SetWakeCallback(fn func()) {
	s.wakeMu.Lock()
	s.onWake = fn
	s.wakeMu.Unlock()
}

func (s *EventSink) Subscribe(threadID domain.ThreadID) *Subscription {
	return s.subscribe(threadID, everyEvent)
}

func (s *EventSink) SubscribeAll() *Subscription { return s.Subscribe("") }

func (s *EventSink) subscribe(threadID domain.ThreadID, mode subscriptionMode) *Subscription {
	return s.register(threadID, mode, "")
}

func (s *EventSink) register(threadID domain.ThreadID, mode subscriptionMode, commandID domain.CommandID) *Subscription {
	id := s.nextSubID.Add(1)
	size := defaultSubscriberBuffer
	if mode == wakeOnly {
		size = 1
	}
	ch := make(chan LiveEvent, size)
	sub := &Subscription{id: id, threadID: threadID, mode: mode, commandID: commandID, ch: ch, sink: s}

	s.subMu.Lock()
	if s.closed {
		close(ch)
	} else if threadID == "" {
		s.global[id] = sub
	} else {
		m := s.byThread[threadID]
		if m == nil {
			m = make(map[uint64]*Subscription)
			s.byThread[threadID] = m
		}
		m[id] = sub
	}
	s.subMu.Unlock()

	return sub
}

func (s *EventSink) unsubscribe(id uint64, threadID domain.ThreadID) {
	s.subMu.Lock()
	defer s.subMu.Unlock()

	subs := s.global
	if threadID != "" {
		subs = s.byThread[threadID]
	}
	if sub, ok := subs[id]; ok {
		delete(subs, id)
		close(sub.ch)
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
	for _, sub := range s.global {
		close(sub.ch)
	}
	clear(s.global)
	for _, m := range s.byThread {
		for _, sub := range m {
			close(sub.ch)
		}
	}
	clear(s.byThread)
}

func (s *EventSink) Commit(ctx context.Context, input CommitInput) (CommitResult, error) {
	var res CommitResult
	deliveries, err := taskDeliveries(input)
	if err != nil {
		return res, err
	}
	effects := slices.Concat(input.Effects, deliveries)

	s.commitMu.Lock()
	err = s.store.WithTx(ctx, func(tx *store.Tx) error {
		if input.Receipt != nil && input.Receipt.CommandID != "" {
			existing, found, err := tx.Receipts().GetByCommandID(ctx, input.Receipt.CommandID)
			if err != nil {
				return err
			}
			if found {
				if err := validateReceiptMatch(existing, input.Receipt.CommandType, input.Receipt.AggregateID); err != nil {
					return err
				}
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
		s.commitMu.Unlock()
		return CommitResult{}, err
	}
	if res.DuplicateReceipt {
		s.commitMu.Unlock()
		return res, nil
	}

	if len(res.StoredEvents) > 0 && s.hasSubscribersFor(res.StoredEvents) {
		projByThread := make(map[domain.ThreadID]domain.ThreadProjection, len(input.Projections))
		for _, p := range input.Projections {
			projByThread[p.Thread.ID] = p
		}
		s.publish(res.StoredEvents, projByThread)
	}
	s.commitMu.Unlock()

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

	last := make(map[domain.ThreadID]int, len(projByThread))
	for i, se := range stored {
		last[se.Event.ThreadID] = i
	}
	for i, se := range stored {
		id := se.Event.ThreadID
		live := LiveEvent{
			SingleEvent: len(stored) == 1,
			Sequence:    se.Sequence,
			ThreadID:    id,
			Event:       se,
		}
		sendLive(s.byThread[id], live, last[id] == i, projByThread)
		sendLive(s.global, live, last[id] == i, projByThread)
	}
}

func sendLive(subs map[uint64]*Subscription, base LiveEvent, last bool, projections map[domain.ThreadID]domain.ThreadProjection) {
	for _, sub := range subs {
		if sub.commandID != "" || !last && sub.mode != everyEvent {
			continue
		}
		if sub.mode == wakeOnly {
			sub.wake()
			continue
		}
		live := base
		if proj, ok := projections[base.ThreadID]; ok {
			cloned := CloneProjection(proj)
			live.Projection = &cloned
		}
		select {
		case sub.ch <- live:
		default:
			sub.dropped.Add(1)
		}
	}
}

func (sub *Subscription) wake() {
	select {
	case sub.ch <- LiveEvent{}:
	default:
	}
}

func (s *EventSink) effectSettled(threadID domain.ThreadID, commandID domain.CommandID) {
	s.subMu.RLock()
	defer s.subMu.RUnlock()
	for _, subs := range []map[uint64]*Subscription{s.byThread[threadID], s.global} {
		for _, sub := range subs {
			if sub.mode == wakeOnly && (sub.commandID == "" || sub.commandID == commandID) {
				sub.wake()
			}
		}
	}
}

func (s *EventSink) ProjectVersion() int64 {
	return s.projectSeq.Load()
}

func (s *EventSink) projectsChanged() {
	s.projectSeq.Add(1)
	s.subMu.RLock()
	defer s.subMu.RUnlock()
	sendLive(s.global, LiveEvent{ProjectsChanged: true}, true, nil)
}
