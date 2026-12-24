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
	closed    bool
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

type publishBatch struct {
	stored      []domain.StoredEvent
	projections []domain.ThreadProjection
}

type liveDelivery struct {
	sub  *Subscription
	live LiveEvent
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

	publishMu     sync.Mutex
	publishCond   *sync.Cond
	publishQueue  []publishBatch
	publishHead   int
	publishClosed bool
	publishDone   chan struct{}
	closeOnce     sync.Once

	wakeMu sync.RWMutex
	onWake func()
}

func NewEventSink(st *store.Store) *EventSink {
	s := &EventSink{
		store:       st,
		byThread:    make(map[domain.ThreadID]map[uint64]*Subscription),
		global:      make(map[uint64]*Subscription),
		publishDone: make(chan struct{}),
	}
	s.publishCond = sync.NewCond(&s.publishMu)
	go s.publishLoop()
	return s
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
		sub.closed = true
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
		sub.closed = true
		close(sub.ch)
	}
	if threadID != "" && len(subs) == 0 {
		delete(s.byThread, threadID)
	}
}

func (s *EventSink) Close() {
	s.closeOnce.Do(func() {
		s.publishMu.Lock()
		s.publishClosed = true
		s.publishCond.Broadcast()
		s.publishMu.Unlock()

		<-s.publishDone

		s.subMu.Lock()
		s.closed = true
		for _, sub := range s.global {
			sub.closed = true
			close(sub.ch)
		}
		clear(s.global)
		for _, m := range s.byThread {
			for _, sub := range m {
				sub.closed = true
				close(sub.ch)
			}
		}
		clear(s.byThread)
		s.subMu.Unlock()
	})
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
		s.enqueuePublish(res.StoredEvents, input.Projections)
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
	if len(s.byThread) == 0 {
		return false
	}
	return slices.ContainsFunc(stored, func(se domain.StoredEvent) bool {
		return len(s.byThread[se.Event.ThreadID]) > 0
	})
}

func (s *EventSink) enqueuePublish(stored []domain.StoredEvent, projections []domain.ThreadProjection) {
	s.publishMu.Lock()
	if s.publishClosed {
		s.publishMu.Unlock()
		return
	}
	s.publishQueue = append(s.publishQueue, publishBatch{
		stored:      stored,
		projections: projections,
	})
	s.publishCond.Signal()
	s.publishMu.Unlock()
}

func (s *EventSink) publishLoop() {
	defer close(s.publishDone)
	for {
		batch, ok := s.nextPublishBatch()
		if !ok {
			return
		}
		var projByThread map[domain.ThreadID]domain.ThreadProjection
		if len(batch.projections) > 0 {
			projByThread = make(map[domain.ThreadID]domain.ThreadProjection, len(batch.projections))
			for _, p := range batch.projections {
				projByThread[p.Thread.ID] = p
			}
		}
		s.publish(batch.stored, projByThread)
	}
}

func (s *EventSink) nextPublishBatch() (publishBatch, bool) {
	s.publishMu.Lock()
	defer s.publishMu.Unlock()

	for s.publishHead == len(s.publishQueue) && !s.publishClosed {
		s.publishCond.Wait()
	}
	if s.publishHead == len(s.publishQueue) {
		return publishBatch{}, false
	}

	batch := s.publishQueue[s.publishHead]
	s.publishQueue[s.publishHead] = publishBatch{}
	s.publishHead++
	if s.publishHead == len(s.publishQueue) {
		s.publishQueue = s.publishQueue[:0]
		s.publishHead = 0
	} else if s.publishHead >= 64 && s.publishHead*2 >= len(s.publishQueue) {
		n := copy(s.publishQueue, s.publishQueue[s.publishHead:])
		clear(s.publishQueue[n:])
		s.publishQueue = s.publishQueue[:n]
		s.publishHead = 0
	}
	return batch, true
}

func (s *EventSink) publish(stored []domain.StoredEvent, projByThread map[domain.ThreadID]domain.ThreadProjection) {
	if len(stored) == 0 {
		return
	}

	last := make(map[domain.ThreadID]int, len(projByThread))
	for i, se := range stored {
		last[se.Event.ThreadID] = i
	}

	globalSubs, threadSubs := s.snapshotSubscribers(last)
	if len(globalSubs) == 0 && len(threadSubs) == 0 {
		return
	}

	var deliveries []liveDelivery
	for i, se := range stored {
		id := se.Event.ThreadID
		isLast := last[id] == i
		base := LiveEvent{
			SingleEvent: len(stored) == 1,
			Sequence:    se.Sequence,
			ThreadID:    id,
			Event:       se,
		}
		proj, hasProj := projByThread[id]
		deliveries = deliveries[:0]
		deliveries = appendDeliveries(deliveries, threadSubs[id], base, isLast, proj, hasProj)
		deliveries = appendDeliveries(deliveries, globalSubs, base, isLast, proj, hasProj)
		if len(deliveries) == 0 {
			continue
		}
		if !s.deliverLive(deliveries) {
			return
		}
	}
}

func (s *EventSink) snapshotSubscribers(threads map[domain.ThreadID]int) ([]*Subscription, map[domain.ThreadID][]*Subscription) {
	s.subMu.RLock()
	defer s.subMu.RUnlock()
	if s.closed {
		return nil, nil
	}

	var globalSubs []*Subscription
	if len(s.global) > 0 {
		globalSubs = make([]*Subscription, 0, len(s.global))
		for _, sub := range s.global {
			if sub.commandID == "" {
				globalSubs = append(globalSubs, sub)
			}
		}
	}

	var threadSubs map[domain.ThreadID][]*Subscription
	if len(s.byThread) > 0 {
		for id := range threads {
			subs := s.byThread[id]
			if len(subs) == 0 {
				continue
			}
			snap := make([]*Subscription, 0, len(subs))
			for _, sub := range subs {
				if sub.commandID == "" {
					snap = append(snap, sub)
				}
			}
			if len(snap) > 0 {
				if threadSubs == nil {
					threadSubs = make(map[domain.ThreadID][]*Subscription, len(threads))
				}
				threadSubs[id] = snap
			}
		}
	}
	return globalSubs, threadSubs
}

func appendDeliveries(dst []liveDelivery, subs []*Subscription, base LiveEvent, last bool, proj domain.ThreadProjection, hasProj bool) []liveDelivery {
	for _, sub := range subs {
		if !last && sub.mode != everyEvent {
			continue
		}
		if sub.mode == wakeOnly {
			dst = append(dst, liveDelivery{sub: sub})
			continue
		}
		live := base
		if hasProj {
			cloned := CloneProjection(proj)
			live.Projection = &cloned
		}
		dst = append(dst, liveDelivery{sub: sub, live: live})
	}
	return dst
}

func (s *EventSink) deliverLive(deliveries []liveDelivery) bool {
	s.subMu.RLock()
	defer s.subMu.RUnlock()
	if s.closed {
		return false
	}
	for _, d := range deliveries {
		if d.sub.closed {
			continue
		}
		if d.sub.mode == wakeOnly {
			d.sub.wake()
			continue
		}
		select {
		case d.sub.ch <- d.live:
		default:
			d.sub.dropped.Add(1)
		}
	}
	return true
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
	if s.closed {
		return
	}
	for _, subs := range []map[uint64]*Subscription{s.byThread[threadID], s.global} {
		for _, sub := range subs {
			if !sub.closed && sub.mode == wakeOnly && (sub.commandID == "" || sub.commandID == commandID) {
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
	if s.closed {
		return
	}
	for _, sub := range s.global {
		if sub.commandID != "" || sub.closed {
			continue
		}
		if sub.mode == wakeOnly {
			sub.wake()
			continue
		}
		select {
		case sub.ch <- LiveEvent{ProjectsChanged: true}:
		default:
			sub.dropped.Add(1)
		}
	}
}
