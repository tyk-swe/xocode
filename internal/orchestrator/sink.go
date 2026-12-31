package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
)

const defaultSubscriberBuffer = 256

type subscriptionMode uint8

const (
	everyEvent subscriptionMode = iota
	committedProjections
	committedDeltas
	wakeOnly
	wakeLifecycle
)

func (m subscriptionMode) isWake() bool {
	return m == wakeOnly || m == wakeLifecycle
}

func isLifecycleEvent(typ domain.EventType) bool {
	switch typ {
	case domain.EventRunCreated,
		domain.EventRunUpdated,
		domain.EventSubagentUpdated,
		domain.EventThreadBackgroundWaitsUpdated,
		domain.EventThreadDeleted:
		return true
	default:
		return false
	}
}

type LiveEvent struct {
	SingleEvent     bool
	ProjectsChanged bool
	Sequence        int64
	ThreadID        domain.ThreadID
	Event           domain.StoredEvent
	Events          []domain.StoredEvent
	Projection      *domain.ThreadProjection
	Shell           *domain.ThreadShell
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
	CommandID       *domain.CommandID
	Receipt         *domain.CommandReceipt
	Events          []domain.DomainEvent
	Projections     []domain.ThreadProjection
	SearchSyncPlans map[domain.ThreadID]store.SearchSyncPlan
	Effects         []domain.PendingOutboxEffect
	UsageRecords    []domain.UsageRecord
	ProviderQuotas  []domain.RateLimitSnapshot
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
	if mode.isWake() {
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
	searchSyncPlans := input.SearchSyncPlans
	if len(input.Projections) > 0 && !hasAllSearchSyncPlans(input.Projections, searchSyncPlans) {
		searchSyncPlans = classifySearchSync(input.Events)
	}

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
			plan, hasEvents := searchSyncPlans[proj.Thread.ID]
			if !hasEvents {
				plan = store.SearchSyncPlan{Mode: store.SearchSyncFull}
			}
			if err := tx.Projections().UpsertWithSearchSync(ctx, proj, res.LastSequence, plan); err != nil {
				return err
			}
		}
		if len(effects) > 0 {
			if err := tx.Outbox().Enqueue(ctx, effects); err != nil {
				return err
			}
		}
		for _, rec := range input.UsageRecords {
			if err := tx.Usage().UpsertUsageRecord(ctx, rec); err != nil {
				return err
			}
		}
		for _, quota := range input.ProviderQuotas {
			if err := tx.Usage().UpsertProviderQuota(ctx, quota); err != nil {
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

type searchSyncMetadataPayload struct {
	ProjectID     *domain.ProjectID `json:"projectId"`
	ClearWorktree bool              `json:"clearWorktree"`
	RepoWorktrees *json.RawMessage  `json:"repoWorktrees"`
}

type searchSyncRunPayload struct {
	Status    domain.RunStatus `json:"status"`
	StartedAt *time.Time       `json:"startedAt"`
}

type searchSyncMessagePayload struct {
	Message struct {
		ID          domain.MessageID  `json:"id"`
		Streaming   bool              `json:"streaming"`
		Attachments []json.RawMessage `json:"attachments"`
	} `json:"message"`
	AppendDelta bool              `json:"appendDelta"`
	ID          domain.MessageID  `json:"id"`
	Streaming   bool              `json:"streaming"`
	Attachments []json.RawMessage `json:"attachments"`
}

type searchSyncTurnItemPayload struct {
	Item struct {
		ID                domain.TurnItemID     `json:"id"`
		Type              domain.TurnItemType   `json:"type"`
		Status            domain.TurnItemStatus `json:"status"`
		Streaming         bool                  `json:"streaming"`
		Attachments       []json.RawMessage     `json:"attachments"`
		AnswerAttachments map[string][]string   `json:"answerAttachments"`
	} `json:"item"`
	AppendTextDelta   bool                  `json:"appendTextDelta"`
	AppendOutputDelta bool                  `json:"appendOutputDelta"`
	ID                domain.TurnItemID     `json:"id"`
	Type              domain.TurnItemType   `json:"type"`
	Status            domain.TurnItemStatus `json:"status"`
	Streaming         bool                  `json:"streaming"`
	Attachments       []json.RawMessage     `json:"attachments"`
	AnswerAttachments map[string][]string   `json:"answerAttachments"`
}

func isSearchableTurnItemType(kind domain.TurnItemType) bool {
	switch kind {
	case domain.TurnItemFileRead,
		domain.TurnItemFileSearch,
		domain.TurnItemWebSearch,
		domain.TurnItemDynamicTool,
		domain.TurnItemCommandExecution,
		domain.TurnItemProposedPlan,
		domain.TurnItemTodoList,
		domain.TurnItemSubagent:
		return true
	default:
		return false
	}
}

func initialSearchSyncPlan() store.SearchSyncPlan {
	return store.SearchSyncPlan{
		Mode:            store.SearchSyncSkip,
		SkipWorktrees:   true,
		SkipAttachments: true,
	}
}

func hasAllSearchSyncPlans(projections []domain.ThreadProjection, plans map[domain.ThreadID]store.SearchSyncPlan) bool {
	if len(plans) == 0 {
		return false
	}
	for _, proj := range projections {
		if _, ok := plans[proj.Thread.ID]; !ok {
			return false
		}
	}
	return true
}

func mergeSearchSyncPlan(a, b store.SearchSyncPlan) store.SearchSyncPlan {
	out := store.SearchSyncPlan{
		SkipWorktrees:   a.SkipWorktrees && b.SkipWorktrees,
		SkipAttachments: a.SkipAttachments && b.SkipAttachments,
	}
	switch {
	case a.Mode == store.SearchSyncFull || b.Mode == store.SearchSyncFull:
		out.Mode = store.SearchSyncFull
	case a.Mode == store.SearchSyncMessages || b.Mode == store.SearchSyncMessages:
		out.Mode = store.SearchSyncMessages
		out.MessageIDs = slices.Clone(a.MessageIDs)
		for _, id := range b.MessageIDs {
			if !slices.Contains(out.MessageIDs, id) {
				out.MessageIDs = append(out.MessageIDs, id)
			}
		}
		out.TurnItemIDs = slices.Clone(a.TurnItemIDs)
		for _, id := range b.TurnItemIDs {
			if !slices.Contains(out.TurnItemIDs, id) {
				out.TurnItemIDs = append(out.TurnItemIDs, id)
			}
		}
	default:
		out.Mode = store.SearchSyncSkip
	}
	return out
}

func updateSearchSyncPlan(plan store.SearchSyncPlan, ev domain.DomainEvent, payload any) store.SearchSyncPlan {
	if plan.Mode == store.SearchSyncFull && !plan.SkipWorktrees && !plan.SkipAttachments {
		return plan
	}

	switch ev.Type {
	case domain.EventThreadCreated:
		plan.SkipWorktrees = false

	case domain.EventThreadDeleted:
		plan.Mode = store.SearchSyncFull
		plan.MessageIDs = nil
		plan.TurnItemIDs = nil
		plan.SkipAttachments = false

	case domain.EventCheckpointRollbackCompleted:
		plan.Mode = store.SearchSyncFull
		plan.MessageIDs = nil
		plan.TurnItemIDs = nil

	case domain.EventContextHandoffUpdated, domain.EventRuntimeRequestUpdated:
		plan.SkipAttachments = false

	case domain.EventThreadMetadataUpdated:
		switch p := payload.(type) {
		case ThreadMetadataUpdatedPayload:
			if p.ProjectID != nil {
				plan.Mode = store.SearchSyncFull
				plan.MessageIDs = nil
				plan.TurnItemIDs = nil
			}
			if p.ClearWorktree || p.RepoWorktrees != nil {
				plan.SkipWorktrees = false
			}
		case *ThreadMetadataUpdatedPayload:
			if p != nil {
				if p.ProjectID != nil {
					plan.Mode = store.SearchSyncFull
					plan.MessageIDs = nil
					plan.TurnItemIDs = nil
				}
				if p.ClearWorktree || p.RepoWorktrees != nil {
					plan.SkipWorktrees = false
				}
			} else {
				plan = store.SearchSyncPlan{Mode: store.SearchSyncFull}
			}
		default:
			var raw searchSyncMetadataPayload
			if err := json.Unmarshal(ev.Payload, &raw); err != nil {
				plan = store.SearchSyncPlan{Mode: store.SearchSyncFull}
			} else {
				if raw.ProjectID != nil {
					plan.Mode = store.SearchSyncFull
					plan.MessageIDs = nil
					plan.TurnItemIDs = nil
				}
				if raw.ClearWorktree || raw.RepoWorktrees != nil {
					plan.SkipWorktrees = false
				}
			}
		}

	case domain.EventRunCreated, domain.EventRunUpdated:
		switch run := payload.(type) {
		case domain.Run:
			if run.Hidden() {
				plan.Mode = store.SearchSyncFull
				plan.MessageIDs = nil
				plan.TurnItemIDs = nil
			}
		case *domain.Run:
			if run == nil {
				plan = store.SearchSyncPlan{Mode: store.SearchSyncFull}
			} else if run.Hidden() {
				plan.Mode = store.SearchSyncFull
				plan.MessageIDs = nil
				plan.TurnItemIDs = nil
			}
		default:
			var p searchSyncRunPayload
			if err := json.Unmarshal(ev.Payload, &p); err != nil {
				plan = store.SearchSyncPlan{Mode: store.SearchSyncFull}
			} else if (domain.Run{Status: p.Status, StartedAt: p.StartedAt}).Hidden() {
				plan.Mode = store.SearchSyncFull
				plan.MessageIDs = nil
				plan.TurnItemIDs = nil
			}
		}

	case domain.EventMessageUpdated:
		var (
			msgID          domain.MessageID
			streaming      bool
			hasAttachments bool
			appendDelta    bool
			handled        bool
		)
		switch p := payload.(type) {
		case MessageUpdatedPayload:
			msgID = p.Message.ID
			streaming = p.Message.Streaming
			hasAttachments = len(p.Message.Attachments) > 0
			appendDelta = p.AppendDelta
			handled = true
		case *MessageUpdatedPayload:
			if p != nil {
				msgID = p.Message.ID
				streaming = p.Message.Streaming
				hasAttachments = len(p.Message.Attachments) > 0
				appendDelta = p.AppendDelta
				handled = true
			}
		case domain.ConversationMessage:
			msgID = p.ID
			streaming = p.Streaming
			hasAttachments = len(p.Attachments) > 0
			handled = true
		case *domain.ConversationMessage:
			if p != nil {
				msgID = p.ID
				streaming = p.Streaming
				hasAttachments = len(p.Attachments) > 0
				handled = true
			}
		}
		if !handled {
			var p searchSyncMessagePayload
			if err := json.Unmarshal(ev.Payload, &p); err != nil {
				return store.SearchSyncPlan{Mode: store.SearchSyncFull}
			}
			msgID = p.Message.ID
			streaming = p.Message.Streaming
			hasAttachments = len(p.Message.Attachments) > 0
			appendDelta = p.AppendDelta
			if msgID == "" {
				msgID = p.ID
				streaming = p.Streaming
				hasAttachments = len(p.Attachments) > 0
			}
		}
		if !appendDelta || hasAttachments || msgID == "" {
			plan.SkipAttachments = false
		}
		if msgID == "" {
			plan.Mode = store.SearchSyncFull
			plan.MessageIDs = nil
			plan.TurnItemIDs = nil
		} else if !streaming && plan.Mode != store.SearchSyncFull {
			plan.Mode = store.SearchSyncMessages
			if !slices.Contains(plan.MessageIDs, msgID) {
				plan.MessageIDs = append(plan.MessageIDs, msgID)
			}
		}

	case domain.EventTurnItemUpdated:
		var (
			item           *domain.TurnItem
			itemID         domain.TurnItemID
			itemType       domain.TurnItemType
			itemStatus     domain.TurnItemStatus
			streaming      bool
			isDelta        bool
			hasAttachments bool
		)
		switch p := payload.(type) {
		case TurnItemUpdatedPayload:
			item = &p.Item
			isDelta = p.AppendTextDelta || p.AppendOutputDelta
		case *TurnItemUpdatedPayload:
			if p != nil {
				item = &p.Item
				isDelta = p.AppendTextDelta || p.AppendOutputDelta
			}
		case domain.TurnItem:
			item = &p
		case *domain.TurnItem:
			item = p
		}
		if item != nil {
			itemID, itemType, itemStatus, streaming = item.ID, item.Type, item.Status, item.Streaming
			hasAttachments = len(item.Attachments) > 0 || len(item.AnswerAttachments) > 0
		} else {
			var p searchSyncTurnItemPayload
			if err := json.Unmarshal(ev.Payload, &p); err != nil {
				return store.SearchSyncPlan{Mode: store.SearchSyncFull}
			}
			itemID, itemType, itemStatus, streaming = p.Item.ID, p.Item.Type, p.Item.Status, p.Item.Streaming
			if itemID == "" {
				itemID, itemType, itemStatus, streaming = p.ID, p.Type, p.Status, p.Streaming
			}
			isDelta = p.AppendTextDelta || p.AppendOutputDelta
			hasAttachments = len(p.Item.Attachments) > 0 ||
				len(p.Item.AnswerAttachments) > 0 ||
				len(p.Attachments) > 0 ||
				len(p.AnswerAttachments) > 0
		}
		if !isDelta || hasAttachments || itemID == "" {
			plan.SkipAttachments = false
		}
		finalized := !isDelta && !streaming &&
			itemStatus != domain.TurnItemStatusPending &&
			itemStatus != domain.TurnItemStatusRunning &&
			itemStatus != domain.TurnItemStatusWaiting
		if itemID == "" {
			plan.Mode = store.SearchSyncFull
			plan.MessageIDs = nil
			plan.TurnItemIDs = nil
		} else if finalized && isSearchableTurnItemType(itemType) && plan.Mode != store.SearchSyncFull {
			plan.Mode = store.SearchSyncMessages
			if !slices.Contains(plan.TurnItemIDs, itemID) {
				plan.TurnItemIDs = append(plan.TurnItemIDs, itemID)
			}
		}
	}

	return plan
}

func classifySearchSync(events []domain.DomainEvent) map[domain.ThreadID]store.SearchSyncPlan {
	if len(events) == 0 {
		return nil
	}
	plans := make(map[domain.ThreadID]store.SearchSyncPlan, 1)
	for _, ev := range events {
		plan, exists := plans[ev.ThreadID]
		if !exists {
			plan = initialSearchSyncPlan()
		}
		plans[ev.ThreadID] = updateSearchSyncPlan(plan, ev, nil)
	}
	return plans
}

func (s *EventSink) hasSubscribersFor(stored []domain.StoredEvent) bool {
	s.subMu.RLock()
	defer s.subMu.RUnlock()
	if s.closed {
		return false
	}
	anyLifecycle := slices.ContainsFunc(stored, func(se domain.StoredEvent) bool {
		return isLifecycleEvent(se.Event.Type)
	})
	if hasInterestedSubscriber(s.global, anyLifecycle) {
		return true
	}
	return slices.ContainsFunc(stored, func(se domain.StoredEvent) bool {
		return hasInterestedSubscriber(s.byThread[se.Event.ThreadID], anyLifecycle)
	})
}

func hasInterestedSubscriber(subs map[uint64]*Subscription, lifecycle bool) bool {
	for _, sub := range subs {
		if sub.commandID != "" {
			continue
		}
		if sub.mode != wakeLifecycle || lifecycle {
			return true
		}
	}
	return false
}

type threadBatch struct {
	last      int
	lifecycle bool
}

func (s *EventSink) publish(stored []domain.StoredEvent, projByThread map[domain.ThreadID]domain.ThreadProjection) {
	s.subMu.RLock()
	defer s.subMu.RUnlock()
	if s.closed {
		return
	}

	batches := make(map[domain.ThreadID]threadBatch, len(projByThread))
	for i, se := range stored {
		id := se.Event.ThreadID
		b := batches[id]
		b.last = i
		b.lifecycle = b.lifecycle || isLifecycleEvent(se.Event.Type)
		batches[id] = b
	}

	hasDelta := hasDeltaSubscribers(s.global)
	if !hasDelta {
		for id := range batches {
			if hasDeltaSubscribers(s.byThread[id]) {
				hasDelta = true
				break
			}
		}
	}

	var eventsByThread map[domain.ThreadID][]domain.StoredEvent
	var shells map[domain.ThreadID]*domain.ThreadShell
	if hasDelta {
		eventsByThread = make(map[domain.ThreadID][]domain.StoredEvent, len(batches))
		for _, se := range stored {
			id := se.Event.ThreadID
			eventsByThread[id] = append(eventsByThread[id], se)
		}
		shells = make(map[domain.ThreadID]*domain.ThreadShell, len(projByThread))
		for id, proj := range projByThread {
			sh := domain.BuildThreadShell(proj)
			shells[id] = &sh
		}
	}

	for i, se := range stored {
		id := se.Event.ThreadID
		b := batches[id]
		live := LiveEvent{
			SingleEvent: len(stored) == 1,
			Sequence:    se.Sequence,
			ThreadID:    id,
			Event:       se,
		}
		isLast := b.last == i
		sendLive(s.byThread[id], live, isLast, b.lifecycle, projByThread, eventsByThread, shells)
		sendLive(s.global, live, isLast, b.lifecycle, projByThread, eventsByThread, shells)
	}
}

func hasDeltaSubscribers(subs map[uint64]*Subscription) bool {
	for _, sub := range subs {
		if sub.commandID == "" && sub.mode == committedDeltas {
			return true
		}
	}
	return false
}

func sendLive(
	subs map[uint64]*Subscription,
	base LiveEvent,
	last, lifecycle bool,
	projections map[domain.ThreadID]domain.ThreadProjection,
	eventsByThread map[domain.ThreadID][]domain.StoredEvent,
	shells map[domain.ThreadID]*domain.ThreadShell,
) {
	for _, sub := range subs {
		if sub.commandID != "" || !last && sub.mode != everyEvent {
			continue
		}
		switch sub.mode {
		case wakeOnly:
			sub.wake()
			continue
		case wakeLifecycle:
			if lifecycle {
				sub.wake()
			}
			continue
		}
		live := base
		if sub.mode == committedDeltas {
			live.Events = eventsByThread[base.ThreadID]
			live.Shell = shells[base.ThreadID]
		} else if proj, ok := projections[base.ThreadID]; ok {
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
			if sub.mode.isWake() && (sub.commandID == "" || sub.commandID == commandID) {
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
	sendLive(s.global, LiveEvent{ProjectsChanged: true}, true, false, nil, nil, nil)
}
