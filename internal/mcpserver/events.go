package mcpserver

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/workflow"
)

const (
	eventsExtensionName       = "io.modelcontextprotocol/events"
	eventsBasePath            = "/mcp/events"
	eventsSubscriptionsPath   = "/mcp/events/subscriptions"
	defaultEventLeaseDuration = time.Hour
	maxEventBufferSize        = 1000
	backfillPageSize          = 500
	defaultPollLimit          = 100
	maxPollWait               = 30 * time.Second
	eventLeaseSweepPeriod     = 30 * time.Second
)

type MilestoneEvent struct {
	Sequence      int64                `json:"sequence"`
	ID            string               `json:"id"`
	Type          string               `json:"type"`
	ThreadID      domain.ThreadID      `json:"threadId,omitempty"`
	ProjectID     domain.ProjectID     `json:"projectId,omitempty"`
	RunID         *domain.RunID        `json:"runId,omitempty"`
	WorkflowRunID domain.WorkflowRunID `json:"workflowRunId,omitempty"`
	AskID         domain.WorkflowAskID `json:"askId,omitempty"`
	OccurredAt    time.Time            `json:"occurredAt"`
	Payload       json.RawMessage      `json:"payload,omitempty"`
}

type webhookSpec struct {
	URL    string `json:"url"`
	Secret string `json:"secret,omitempty"`
}

type createSubscriptionRequest struct {
	ThreadID      domain.ThreadID  `json:"threadId,omitempty"`
	ProjectID     domain.ProjectID `json:"projectId,omitempty"`
	EventTypes    []string         `json:"eventTypes,omitempty"`
	AfterSequence *int64           `json:"afterSequence,omitempty"`
	Webhook       *webhookSpec     `json:"webhook,omitempty"`
}

type subscriptionWebhookResponse struct {
	URL           string `json:"url"`
	SigningSecret string `json:"signingSecret,omitempty"`
}

type subscriptionResponse struct {
	SubscriptionID string                       `json:"subscriptionId"`
	TokenID        domain.ExternalMCPTokenID    `json:"tokenId"`
	Cursor         int64                        `json:"cursor"`
	LeaseSeconds   int                          `json:"leaseSeconds"`
	ExpiresAt      time.Time                    `json:"expiresAt"`
	BufferSize     int                          `json:"bufferSize"`
	Webhook        *subscriptionWebhookResponse `json:"webhook,omitempty"`
}

type pollResponse struct {
	SubscriptionID string           `json:"subscriptionId"`
	Events         []MilestoneEvent `json:"events"`
	NextCursor     int64            `json:"nextCursor"`
	Dropped        uint64           `json:"dropped"`
	ExpiresAt      time.Time        `json:"expiresAt"`
}

type eventSubscription struct {
	id         string
	tokenID    domain.ExternalMCPTokenID
	threadID   domain.ThreadID
	projectID  domain.ProjectID
	eventTypes map[string]struct{}

	webhookURL    string
	webhookSecret string

	mu        sync.Mutex
	cursor    int64
	expiresAt time.Time
	buffer    []MilestoneEvent
	head      int
	count     int
	dropped   uint64
	closed    bool
	notify    chan struct{}
	done      chan struct{}
	cancel    context.CancelFunc
}

func (sub *eventSubscription) matches(ev MilestoneEvent) bool {
	if sub.threadID != "" && ev.ThreadID != sub.threadID {
		return false
	}
	if sub.projectID != "" && ev.ProjectID != sub.projectID {
		return false
	}
	if len(sub.eventTypes) > 0 {
		if _, ok := sub.eventTypes[ev.Type]; !ok {
			return false
		}
	}
	return true
}

func (sub *eventSubscription) push(ev MilestoneEvent) {
	sub.mu.Lock()
	if sub.closed {
		sub.mu.Unlock()
		return
	}
	if sub.count > 0 {
		lastIdx := (sub.head + sub.count - 1) % len(sub.buffer)
		if sub.buffer[lastIdx].Sequence >= ev.Sequence {
			sub.mu.Unlock()
			return
		}
	}
	if len(sub.buffer) == 0 {
		sub.buffer = make([]MilestoneEvent, maxEventBufferSize)
	}
	if sub.count == len(sub.buffer) {
		sub.buffer[sub.head] = ev
		sub.head = (sub.head + 1) % len(sub.buffer)
		sub.dropped++
	} else {
		writeIdx := (sub.head + sub.count) % len(sub.buffer)
		sub.buffer[writeIdx] = ev
		sub.count++
	}
	notify := sub.notify
	sub.mu.Unlock()

	select {
	case notify <- struct{}{}:
	default:
	}
}

func (sub *eventSubscription) readAfter(cursor int64, limit int) ([]MilestoneEvent, int64, uint64, time.Time, bool) {
	sub.mu.Lock()
	defer sub.mu.Unlock()
	if sub.closed {
		return nil, sub.cursor, sub.dropped, sub.expiresAt, false
	}
	effectiveCursor := cursor
	if effectiveCursor < 0 {
		effectiveCursor = sub.cursor
	}
	capOut := sub.count
	if limit > 0 && limit < capOut {
		capOut = limit
	}
	out := make([]MilestoneEvent, 0, capOut)
	nextCursor := effectiveCursor
	for i := 0; i < sub.count; i++ {
		ev := sub.buffer[(sub.head+i)%len(sub.buffer)]
		if ev.Sequence <= effectiveCursor {
			continue
		}
		out = append(out, ev)
		nextCursor = ev.Sequence
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	if nextCursor > sub.cursor {
		sub.cursor = nextCursor
	}
	return out, nextCursor, sub.dropped, sub.expiresAt, true
}

func (sub *eventSubscription) close() {
	sub.mu.Lock()
	if sub.closed {
		sub.mu.Unlock()
		return
	}
	sub.closed = true
	done := sub.done
	cancel := sub.cancel
	sub.mu.Unlock()
	if done != nil {
		close(done)
	}
	if cancel != nil {
		cancel()
	}
}

func (sub *eventSubscription) isExpiredOrClosed(now time.Time) bool {
	sub.mu.Lock()
	defer sub.mu.Unlock()
	return sub.closed || !sub.expiresAt.After(now)
}

type eventHub struct {
	backend       Backend
	leaseDuration time.Duration
	allowLocal    bool
	webhookClient *http.Client
	clock         func() time.Time

	mu      sync.Mutex
	subs    map[string]*eventSubscription
	lastSeq int64
	stop    chan struct{}
	stopped bool
	wg      sync.WaitGroup
}

func newEventHub(backend Backend, leaseDuration time.Duration, allowLocal bool, webhookClient *http.Client) *eventHub {
	if leaseDuration <= 0 {
		leaseDuration = defaultEventLeaseDuration
	}
	if webhookClient == nil {
		webhookClient = newWebhookHTTPClient(allowLocal)
	}
	return &eventHub{
		backend:       backend,
		leaseDuration: leaseDuration,
		allowLocal:    allowLocal,
		webhookClient: webhookClient,
		clock:         time.Now,
		subs:          make(map[string]*eventSubscription),
		stop:          make(chan struct{}),
	}
}

func (h *eventHub) now() time.Time {
	if h.clock != nil {
		return h.clock().UTC()
	}
	return time.Now().UTC()
}

func (h *eventHub) start() {
	if h.backend.Store != nil {
		if latest, err := h.backend.Store.Events().LatestSequence(context.Background(), ""); err == nil {
			h.mu.Lock()
			h.lastSeq = latest
			h.mu.Unlock()
		}
	}
	if h.backend.Engine != nil {
		orchSub := h.backend.Engine.SubscribeAll()
		h.wg.Add(1)
		go func() {
			defer h.wg.Done()
			defer orchSub.Close()
			for {
				select {
				case <-h.stop:
					return
				case live, ok := <-orchSub.Events():
					if !ok {
						return
					}
					h.handleOrchestratorEvent(live)
				}
			}
		}()
	}
	if h.backend.Workflows != nil {
		wfSub := h.backend.Workflows.SubscribeTracked(256)
		h.wg.Add(1)
		go func() {
			defer h.wg.Done()
			defer wfSub.Close()
			for {
				select {
				case <-h.stop:
					return
				case ev, ok := <-wfSub.Events():
					if !ok {
						return
					}
					h.handleWorkflowEvent(ev)
				}
			}
		}()
	}
	sweepPeriod := min(eventLeaseSweepPeriod, max(h.leaseDuration/2, 50*time.Millisecond))
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		ticker := time.NewTicker(sweepPeriod)
		defer ticker.Stop()
		for {
			select {
			case <-h.stop:
				return
			case <-ticker.C:
				h.pruneExpired()
			}
		}
	}()
}

func (h *eventHub) close() {
	h.mu.Lock()
	if h.stopped {
		h.mu.Unlock()
		return
	}
	h.stopped = true
	close(h.stop)
	subs := make([]*eventSubscription, 0, len(h.subs))
	for _, sub := range h.subs {
		subs = append(subs, sub)
	}
	clear(h.subs)
	h.mu.Unlock()

	for _, sub := range subs {
		sub.close()
	}
	h.wg.Wait()
}

func (h *eventHub) pruneExpired() {
	now := h.now()
	h.mu.Lock()
	var expired []*eventSubscription
	for id, sub := range h.subs {
		if sub.isExpiredOrClosed(now) {
			expired = append(expired, sub)
			delete(h.subs, id)
		}
	}
	h.mu.Unlock()
	for _, sub := range expired {
		sub.close()
	}
}

func (h *eventHub) revokeToken(tokenID domain.ExternalMCPTokenID) {
	if tokenID == "" {
		return
	}
	h.mu.Lock()
	var revoked []*eventSubscription
	for id, sub := range h.subs {
		if sub.tokenID == tokenID {
			revoked = append(revoked, sub)
			delete(h.subs, id)
		}
	}
	h.mu.Unlock()
	for _, sub := range revoked {
		sub.close()
	}
}

func (h *eventHub) nextSeq(hint int64) int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	if hint > h.lastSeq {
		h.lastSeq = hint
		return hint
	}
	h.lastSeq++
	return h.lastSeq
}

func (h *eventHub) hasSubscribers() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs) > 0
}

func (h *eventHub) handleOrchestratorEvent(live orchestrator.LiveEvent) {
	if live.Event.Event.Type == "" {
		return
	}
	milestone, ok := milestoneFromStoredEvent(live.Event, "")
	if !ok {
		return
	}
	milestone.Sequence = h.nextSeq(live.Event.Sequence)
	if !h.hasSubscribers() {
		return
	}
	if live.Projection != nil {
		milestone.ProjectID = live.Projection.Thread.ProjectID
	} else if live.ThreadID != "" && h.backend.Store != nil {
		if pid, ok, err := h.backend.Store.Projections().ProjectID(context.Background(), live.ThreadID); err == nil && ok {
			milestone.ProjectID = pid
		}
	}
	h.dispatch(milestone)
}

func (h *eventHub) handleWorkflowEvent(ev workflow.Event) {
	milestone, ok := milestoneFromWorkflowEvent(ev)
	if !ok {
		return
	}
	milestone.Sequence = h.nextSeq(0)
	h.dispatch(milestone)
}

func (h *eventHub) dispatch(ev MilestoneEvent) {
	now := h.now()
	h.mu.Lock()
	subs := make([]*eventSubscription, 0, len(h.subs))
	for _, sub := range h.subs {
		if !sub.isExpiredOrClosed(now) {
			subs = append(subs, sub)
		}
	}
	h.mu.Unlock()
	for _, sub := range subs {
		if sub.matches(ev) {
			sub.push(ev)
		}
	}
}

func milestoneFromStoredEvent(se domain.StoredEvent, projectID domain.ProjectID) (MilestoneEvent, bool) {
	ev := se.Event
	var milestoneType string
	switch ev.Type {
	case domain.EventThreadCreated:
		milestoneType = "thread.created"
	case domain.EventThreadSettledUpdated:
		var p struct {
			Settled bool `json:"settled"`
		}
		_ = json.Unmarshal(ev.Payload, &p)
		if p.Settled {
			milestoneType = "thread.settled"
		} else {
			milestoneType = "thread.unsettled"
		}
	case domain.EventThreadArchived:
		milestoneType = "thread.archived"
	case domain.EventThreadUnarchived:
		milestoneType = "thread.unarchived"
	case domain.EventThreadDeleted:
		milestoneType = "thread.deleted"
	case domain.EventRunCreated:
		milestoneType = "run.started"
	case domain.EventRunUpdated:
		var p struct {
			Status domain.RunStatus `json:"status"`
		}
		_ = json.Unmarshal(ev.Payload, &p)
		switch p.Status {
		case domain.RunStatusCompleted:
			milestoneType = "run.completed"
		case domain.RunStatusFailed:
			milestoneType = "run.failed"
		case domain.RunStatusCancelled, domain.RunStatusInterrupted:
			milestoneType = "run.cancelled"
		case domain.RunStatusRunning:
			milestoneType = "run.started"
		default:
			return MilestoneEvent{}, false
		}
	case domain.EventRunOutputSubmitted:
		milestoneType = "run.output_submitted"
	case domain.EventRuntimeRequestUpdated:
		var p struct {
			Status domain.RuntimeRequestStatus `json:"status"`
		}
		_ = json.Unmarshal(ev.Payload, &p)
		switch p.Status {
		case domain.RuntimeRequestPending:
			milestoneType = "ask.created"
		case domain.RuntimeRequestResolved, domain.RuntimeRequestExpired, domain.RuntimeRequestCancelled:
			milestoneType = "ask.resolved"
		default:
			return MilestoneEvent{}, false
		}
	default:
		return MilestoneEvent{}, false
	}
	return MilestoneEvent{
		Sequence:   se.Sequence,
		ID:         string(ev.ID),
		Type:       milestoneType,
		ThreadID:   ev.ThreadID,
		ProjectID:  projectID,
		RunID:      ev.RunID,
		OccurredAt: ev.OccurredAt,
		Payload:    ev.Payload,
	}, true
}

func milestoneFromWorkflowEvent(ev workflow.Event) (MilestoneEvent, bool) {
	var milestoneType string
	switch ev.Type {
	case workflow.EventRunStarted:
		milestoneType = "workflow.started"
	case workflow.EventRunPaused:
		milestoneType = "workflow.paused"
	case workflow.EventRunResumed:
		milestoneType = "workflow.resumed"
	case workflow.EventRunCompleted:
		milestoneType = "workflow.completed"
	case workflow.EventRunCancelled, workflow.EventRunStopped:
		milestoneType = "workflow.cancelled"
	case workflow.EventAskCreated:
		milestoneType = "ask.created"
	case workflow.EventAskAnswered, workflow.EventAskWithdrawn, workflow.EventAskCancelled:
		milestoneType = "ask.resolved"
	default:
		return MilestoneEvent{}, false
	}
	payload, _ := json.Marshal(ev)
	var askID domain.WorkflowAskID
	if ev.Ask != nil {
		askID = ev.Ask.ID
	}
	return MilestoneEvent{
		ID:            "wfe_" + rand.Text()[:12],
		Type:          milestoneType,
		ProjectID:     ev.Run.ProjectID,
		WorkflowRunID: ev.Run.ID,
		AskID:         askID,
		OccurredAt:    ev.Timestamp.UTC(),
		Payload:       payload,
	}, true
}

func (h *eventHub) handleCreateSubscription(w http.ResponseWriter, r *http.Request) {
	scope, ok := r.Context().Value(callerKey{}).(InvocationScope)
	if !ok || !scope.isExternal() {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var req createSubscriptionRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil && err != io.EOF {
		writeJSONError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}

	var webhookURL, webhookSecret string
	if req.Webhook != nil && strings.TrimSpace(req.Webhook.URL) != "" {
		validated, err := ValidateWebhookURL(r.Context(), req.Webhook.URL, h.allowLocal)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		webhookURL = validated.String()
		webhookSecret = cmp.Or(strings.TrimSpace(req.Webhook.Secret), "whsec_"+rand.Text())
	}

	now := h.now()
	var startCursor int64
	if req.AfterSequence != nil {
		startCursor = *req.AfterSequence
	} else if h.backend.Store != nil {
		if latest, err := h.backend.Store.Events().LatestSequence(r.Context(), req.ThreadID); err == nil {
			startCursor = latest
		}
	}

	eventTypes := make(map[string]struct{}, len(req.EventTypes))
	for _, t := range req.EventTypes {
		if trimmed := strings.TrimSpace(t); trimmed != "" {
			eventTypes[trimmed] = struct{}{}
		}
	}

	subCtx, cancel := context.WithCancel(context.Background())
	sub := &eventSubscription{
		id:            "sub_" + rand.Text()[:16],
		tokenID:       scope.ExternalTokenID,
		threadID:      req.ThreadID,
		projectID:     req.ProjectID,
		eventTypes:    eventTypes,
		webhookURL:    webhookURL,
		webhookSecret: webhookSecret,
		cursor:        startCursor,
		expiresAt:     now.Add(h.leaseDuration),
		notify:        make(chan struct{}, 1),
		done:          make(chan struct{}),
		cancel:        cancel,
	}

	if req.AfterSequence != nil && h.backend.Store != nil {
		h.backfillSubscription(r.Context(), sub, *req.AfterSequence)
	}

	h.mu.Lock()
	if h.stopped {
		h.mu.Unlock()
		cancel()
		writeJSONError(w, http.StatusServiceUnavailable, "server shutting down")
		return
	}
	h.subs[sub.id] = sub
	h.mu.Unlock()

	if webhookURL != "" {
		h.wg.Add(1)
		go h.runWebhookDispatcher(subCtx, sub)
	}

	resp := subscriptionResponse{
		SubscriptionID: sub.id,
		TokenID:        sub.tokenID,
		Cursor:         startCursor,
		LeaseSeconds:   int(h.leaseDuration.Seconds()),
		ExpiresAt:      sub.expiresAt,
		BufferSize:     maxEventBufferSize,
	}
	if webhookURL != "" {
		resp.Webhook = &subscriptionWebhookResponse{
			URL:           webhookURL,
			SigningSecret: webhookSecret,
		}
	}
	writeJSONResponse(w, http.StatusCreated, resp)
}

var allMilestoneStoredEventTypes = []domain.EventType{
	domain.EventThreadCreated,
	domain.EventThreadSettledUpdated,
	domain.EventThreadArchived,
	domain.EventThreadUnarchived,
	domain.EventThreadDeleted,
	domain.EventRunCreated,
	domain.EventRunUpdated,
	domain.EventRunOutputSubmitted,
	domain.EventRuntimeRequestUpdated,
}

func storedEventTypesForFilter(filter map[string]struct{}) []domain.EventType {
	if len(filter) == 0 {
		return allMilestoneStoredEventTypes
	}
	seen := make(map[domain.EventType]struct{}, len(filter))
	add := func(eventTypes ...domain.EventType) {
		for _, et := range eventTypes {
			seen[et] = struct{}{}
		}
	}
	for milestoneType := range filter {
		switch milestoneType {
		case "thread.created":
			add(domain.EventThreadCreated)
		case "thread.settled", "thread.unsettled":
			add(domain.EventThreadSettledUpdated)
		case "thread.archived":
			add(domain.EventThreadArchived)
		case "thread.unarchived":
			add(domain.EventThreadUnarchived)
		case "thread.deleted":
			add(domain.EventThreadDeleted)
		case "run.started":
			add(domain.EventRunCreated, domain.EventRunUpdated)
		case "run.completed", "run.failed", "run.cancelled":
			add(domain.EventRunUpdated)
		case "run.output_submitted":
			add(domain.EventRunOutputSubmitted)
		case "ask.created", "ask.resolved":
			add(domain.EventRuntimeRequestUpdated)
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]domain.EventType, 0, len(seen))
	for _, et := range allMilestoneStoredEventTypes {
		if _, ok := seen[et]; ok {
			out = append(out, et)
		}
	}
	return out
}

func (h *eventHub) backfillSubscription(ctx context.Context, sub *eventSubscription, afterSeq int64) {
	storedTypes := storedEventTypesForFilter(sub.eventTypes)
	if len(storedTypes) == 0 {
		return
	}
	cursor := afterSeq
	for {
		if ctx.Err() != nil {
			return
		}
		rows, err := h.backend.Store.Events().ReadWithProject(ctx, store.EventQuery{
			AfterSequence: cursor,
			ThreadID:      sub.threadID,
			ProjectID:     sub.projectID,
			EventTypes:    storedTypes,
			Limit:         backfillPageSize,
		})
		if err != nil || len(rows) == 0 {
			return
		}
		for _, row := range rows {
			cursor = row.StoredEvent.Sequence
			if m, ok := milestoneFromStoredEvent(row.StoredEvent, row.ProjectID); ok && sub.matches(m) {
				sub.push(m)
			}
		}
		if len(rows) < backfillPageSize {
			return
		}
	}
}

func (h *eventHub) lookupOwnedSubscription(r *http.Request) (*eventSubscription, int, string) {
	scope, ok := r.Context().Value(callerKey{}).(InvocationScope)
	if !ok || !scope.isExternal() {
		return nil, http.StatusUnauthorized, "unauthorized"
	}
	id := r.PathValue("id")
	h.mu.Lock()
	sub, exists := h.subs[id]
	h.mu.Unlock()
	if !exists || sub.tokenID != scope.ExternalTokenID {
		return nil, http.StatusNotFound, "subscription not found"
	}
	if sub.isExpiredOrClosed(h.now()) {
		h.mu.Lock()
		delete(h.subs, id)
		h.mu.Unlock()
		sub.close()
		return nil, http.StatusGone, "subscription lease expired"
	}
	return sub, http.StatusOK, ""
}

func (h *eventHub) handleRenewSubscription(w http.ResponseWriter, r *http.Request) {
	sub, status, msg := h.lookupOwnedSubscription(r)
	if sub == nil {
		writeJSONError(w, status, msg)
		return
	}
	now := h.now()
	sub.mu.Lock()
	if sub.closed {
		sub.mu.Unlock()
		writeJSONError(w, http.StatusGone, "subscription closed")
		return
	}
	sub.expiresAt = now.Add(h.leaseDuration)
	resp := subscriptionResponse{
		SubscriptionID: sub.id,
		TokenID:        sub.tokenID,
		Cursor:         sub.cursor,
		LeaseSeconds:   int(h.leaseDuration.Seconds()),
		ExpiresAt:      sub.expiresAt,
		BufferSize:     maxEventBufferSize,
	}
	if sub.webhookURL != "" {
		resp.Webhook = &subscriptionWebhookResponse{URL: sub.webhookURL}
	}
	sub.mu.Unlock()
	writeJSONResponse(w, http.StatusOK, resp)
}

func (h *eventHub) handleDeleteSubscription(w http.ResponseWriter, r *http.Request) {
	sub, status, msg := h.lookupOwnedSubscription(r)
	if sub == nil {
		writeJSONError(w, status, msg)
		return
	}
	h.mu.Lock()
	delete(h.subs, sub.id)
	h.mu.Unlock()
	sub.close()
	w.WriteHeader(http.StatusNoContent)
}

func (h *eventHub) handlePollSubscription(w http.ResponseWriter, r *http.Request) {
	sub, status, msg := h.lookupOwnedSubscription(r)
	if sub == nil {
		writeJSONError(w, status, msg)
		return
	}
	cursor := int64(-1)
	if raw := strings.TrimSpace(r.URL.Query().Get("cursor")); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 0 {
			writeJSONError(w, http.StatusBadRequest, "invalid cursor")
			return
		}
		cursor = parsed
	}
	limit := defaultPollLimit
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 {
			writeJSONError(w, http.StatusBadRequest, "invalid limit")
			return
		}
		limit = min(parsed, maxEventBufferSize)
	}
	var waitDur time.Duration
	if raw := strings.TrimSpace(r.URL.Query().Get("waitMs")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			writeJSONError(w, http.StatusBadRequest, "invalid waitMs")
			return
		}
		waitDur = min(time.Duration(parsed)*time.Millisecond, maxPollWait)
	}

	events, nextCursor, dropped, expiresAt, active := sub.readAfter(cursor, limit)
	if !active {
		writeJSONError(w, http.StatusGone, "subscription closed")
		return
	}
	if len(events) == 0 && waitDur > 0 {
		timer := time.NewTimer(waitDur)
		defer timer.Stop()
		select {
		case <-r.Context().Done():
			return
		case <-h.stop:
			writeJSONError(w, http.StatusGone, "subscription closed")
			return
		case <-sub.done:
			writeJSONError(w, http.StatusGone, "subscription closed")
			return
		case <-timer.C:
		case <-sub.notify:
		}
		events, nextCursor, dropped, expiresAt, active = sub.readAfter(cursor, limit)
		if !active {
			writeJSONError(w, http.StatusGone, "subscription closed")
			return
		}
	}
	writeJSONResponse(w, http.StatusOK, pollResponse{
		SubscriptionID: sub.id,
		Events:         events,
		NextCursor:     nextCursor,
		Dropped:        dropped,
		ExpiresAt:      expiresAt,
	})
}

func (h *eventHub) handleStreamSubscription(w http.ResponseWriter, r *http.Request) {
	sub, status, msg := h.lookupOwnedSubscription(r)
	if sub == nil {
		writeJSONError(w, status, msg)
		return
	}
	cursor := int64(-1)
	if raw := cmp.Or(strings.TrimSpace(r.URL.Query().Get("cursor")), strings.TrimSpace(r.Header.Get("Last-Event-ID"))); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 0 {
			writeJSONError(w, http.StatusBadRequest, "invalid cursor")
			return
		}
		cursor = parsed
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	controller := http.NewResponseController(w)
	_ = controller.Flush()

	writeBatch := func() bool {
		events, nextCursor, _, _, active := sub.readAfter(cursor, maxEventBufferSize)
		if !active {
			return false
		}
		cursor = nextCursor
		for _, ev := range events {
			raw, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.Sequence, ev.Type, raw); err != nil {
				return false
			}
		}
		if len(events) > 0 {
			_ = controller.Flush()
		}
		return true
	}

	if !writeBatch() {
		return
	}

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-h.stop:
			return
		case <-sub.done:
			return
		case <-sub.notify:
			if sub.isExpiredOrClosed(h.now()) || !writeBatch() {
				return
			}
		case <-ticker.C:
			if sub.isExpiredOrClosed(h.now()) {
				return
			}
		}
	}
}

func (h *eventHub) runWebhookDispatcher(ctx context.Context, sub *eventSubscription) {
	defer h.wg.Done()
	cursor := int64(-1)
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	flush := func() bool {
		events, nextCursor, _, _, active := sub.readAfter(cursor, maxEventBufferSize)
		if !active {
			return false
		}
		for _, ev := range events {
			if ctx.Err() != nil || sub.isExpiredOrClosed(h.now()) {
				return false
			}
			_ = deliverWebhookEvent(ctx, h.webhookClient, sub.webhookURL, sub.webhookSecret, sub.id, ev)
		}
		cursor = nextCursor
		return true
	}

	if !flush() {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-h.stop:
			return
		case <-sub.notify:
			if sub.isExpiredOrClosed(h.now()) || !flush() {
				return
			}
		case <-ticker.C:
			if sub.isExpiredOrClosed(h.now()) {
				sub.close()
				return
			}
		}
	}
}

func writeJSONResponse(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	writeJSONResponse(w, status, map[string]string{"error": message})
}
