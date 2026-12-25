package provider

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

type RequestAgent struct {
	NativeID string
	ID       domain.NodeID
	Title    string
}

type RequestSpec struct {
	NativeID         string
	ToolItemID       *domain.TurnItemID
	ToolName         string
	Kind             domain.RequestKind
	Prompt           string
	Reason           string
	Options          []domain.ApprovalOption
	Questions        []domain.UserInputQuestion
	SupportsFeedback bool
}

type RuntimeRequests struct {
	sessionMu *sync.Mutex
	emitter   *EventEmitter
	pending   map[domain.RuntimeRequestID]*PendingRequest
}

type PendingRequest struct {
	owner    *RuntimeRequests
	scope    TurnScope
	agentID  string
	request  domain.RuntimeRequest
	item     domain.TurnItem
	response chan RespondToRequestInput
}

func NewRuntimeRequests(sessionMu *sync.Mutex, emitter *EventEmitter) *RuntimeRequests {
	return &RuntimeRequests{sessionMu: sessionMu, emitter: emitter, pending: make(map[domain.RuntimeRequestID]*PendingRequest)}
}

func (r *RuntimeRequests) Open(scope TurnScope, ordinal int, agent *RequestAgent, spec RequestSpec, allowedLocked func(string) bool) *PendingRequest {
	req, item := scope.newRuntimeRequestPair(r.emitter.sessionID, ordinal, agent, spec)
	p := &PendingRequest{
		owner:    r,
		scope:    scope,
		request:  req,
		item:     item,
		response: make(chan RespondToRequestInput, 1),
	}
	if agent != nil {
		p.agentID = agent.NativeID
	}
	r.sessionMu.Lock()
	if !allowedLocked(p.agentID) {
		r.sessionMu.Unlock()
		return nil
	}
	r.pending[req.ID] = p
	r.sessionMu.Unlock()
	scope.emitRequestPair(r.emitter, req, item)
	return p
}

func (r *RuntimeRequests) take(id domain.RuntimeRequestID) *PendingRequest {
	r.sessionMu.Lock()
	defer r.sessionMu.Unlock()
	p := r.pending[id]
	delete(r.pending, id)
	return p
}

func (r *RuntimeRequests) Respond(input RespondToRequestInput, name string) error {
	p := r.take(input.RequestID)
	if p == nil {
		return &AdapterError{
			Driver:  r.emitter.driver,
			Class:   domain.FailureClassValidationError,
			Message: fmt.Sprintf("no pending %s runtime request %s", name, input.RequestID),
		}
	}
	p.response <- input
	return nil
}

func (r *RuntimeRequests) Cancel(status domain.RuntimeRequestStatus, matchLocked func(domain.ProviderTurnID, string) bool) {
	r.sessionMu.Lock()
	var cancelled []*PendingRequest
	for id, p := range r.pending {
		if matchLocked == nil || matchLocked(p.scope.ProviderTurnID, p.agentID) {
			delete(r.pending, id)
			cancelled = append(cancelled, p)
		}
	}
	r.sessionMu.Unlock()
	now := time.Now().UTC()
	for _, p := range cancelled {
		close(p.response)
		emitCancelledRequest(r.emitter, p.request, p.item, status, now)
	}
}

func (p *PendingRequest) Wait(ctx context.Context) (domain.RuntimeRequest, error) {
	var input RespondToRequestInput
	var ok bool
	select {
	case input, ok = <-p.response:
	case <-ctx.Done():
		if p.owner.take(p.request.ID) != nil {
			emitCancelledRequest(p.owner.emitter, p.request, p.item, domain.RuntimeRequestCancelled, time.Now().UTC())
			return domain.RuntimeRequest{}, ctx.Err()
		}
		input, ok = <-p.response
	}
	if !ok {
		return domain.RuntimeRequest{}, ErrSessionStopped
	}
	return p.resolve(input), nil
}

func (p *PendingRequest) resolve(input RespondToRequestInput) domain.RuntimeRequest {
	req, item := p.request, p.item
	now := time.Now().UTC()
	req.ResolvedAt = &now
	req.Status = domain.RuntimeRequestResolved
	item.CompletedAt, item.UpdatedAt = &now, now
	item.Status = domain.TurnItemStatusCompleted
	if req.Kind == domain.RequestKindUserInput {
		if input.Decision != nil && (*input.Decision == domain.ApprovalDecline || *input.Decision == domain.ApprovalCancel) {
			req.Status, req.Decision = domain.RuntimeRequestCancelled, input.Decision
			item.Status = domain.TurnItemStatusCancelled
		} else {
			req.Answers, item.Answers = input.Answers, input.Answers
			req.Attachments, item.Attachments = input.Attachments, input.Attachments
			req.AnswerAttachments, item.AnswerAttachments = input.AnswerAttachments, input.AnswerAttachments
		}
	} else {
		decision := domain.ApprovalDecline
		if input.Decision != nil {
			decision = *input.Decision
		}
		req.Decision = &decision
		if req.ResponseCapability.SupportsFeedback {
			req.Feedback = input.Feedback
		}
		if !IsAcceptedDecision(decision) {
			item.Status = domain.TurnItemStatusCancelled
		}
	}
	p.scope.emitRequestPair(p.owner.emitter, req, item)
	return req
}

func (s TurnScope) newRuntimeRequestPair(
	sessionID domain.ProviderSessionID,
	ordinal int,
	agent *RequestAgent,
	spec RequestSpec,
) (domain.RuntimeRequest, domain.TurnItem) {
	now := time.Now().UTC()
	reqID := domain.NewRuntimeRequestID()
	nodeID := domain.NewNodeID()
	runID := s.RunID
	turnID := s.ProviderTurnID

	rtReq := domain.RuntimeRequest{
		ID:               reqID,
		ThreadID:         s.ThreadID,
		RunID:            &runID,
		NodeID:           nodeID,
		ProviderTurnID:   &turnID,
		NativeRequestRef: s.StrongRef(spec.NativeID),
		ToolItemID:       spec.ToolItemID,
		Kind:             spec.Kind,
		Prompt:           spec.Prompt,
		Reason:           spec.Reason,
		Options:          spec.Options,
		Questions:        spec.Questions,
		Status:           domain.RuntimeRequestPending,
		ResponseCapability: domain.RuntimeRequestResponseCapability{
			Type:              "live",
			ProviderSessionID: &sessionID,
			SupportsFeedback:  spec.SupportsFeedback,
		},
		CreatedAt: now,
	}
	if agent != nil {
		rtReq.SubagentID = &agent.ID
		rtReq.ToolItemID = nil
		if rtReq.Prompt != "" {
			rtReq.Prompt = fmt.Sprintf("Subagent %q: %s", agent.Title, rtReq.Prompt)
		}
	}
	itemType := domain.TurnItemApprovalRequest
	if spec.Kind == domain.RequestKindUserInput {
		itemType = domain.TurnItemUserInputRequest
	}
	turnItem := s.TurnItem(domain.TurnItemID("reqitem_"+string(reqID)), itemType, &nodeID, ordinal, domain.TurnItemStatusWaiting, now)
	turnItem.RequestID = &reqID
	turnItem.RequestKind = rtReq.Kind
	turnItem.ToolName = spec.ToolName
	turnItem.SubagentID = rtReq.SubagentID
	turnItem.Prompt, turnItem.Reason = rtReq.Prompt, rtReq.Reason
	turnItem.Options, turnItem.Questions = rtReq.Options, rtReq.Questions
	turnItem.StartedAt = &now
	return rtReq, turnItem
}

func (s TurnScope) emitRequestPair(emitter *EventEmitter, req domain.RuntimeRequest, item domain.TurnItem) {
	evReq := s.Event(EventRuntimeRequestUpdate)
	evReq.RuntimeRequest = &req
	emitter.Emit(evReq)

	evItem := s.Event(EventTurnItemUpdated)
	evItem.TurnItem = &item
	emitter.Emit(evItem)
}

func emitCancelledRequest(
	emitter *EventEmitter,
	req domain.RuntimeRequest,
	item domain.TurnItem,
	status domain.RuntimeRequestStatus,
	now time.Time,
) {
	req.Status = status
	req.ResolvedAt = &now
	item.Status = domain.TurnItemStatusCancelled
	item.CompletedAt = &now
	item.UpdatedAt = now
	emitter.Emit(ProviderEvent{
		Type:           EventRuntimeRequestUpdate,
		ThreadID:       req.ThreadID,
		RunID:          req.RunID,
		ProviderTurnID: req.ProviderTurnID,
		RuntimeRequest: &req,
	})
	emitter.Emit(ProviderEvent{
		Type:           EventTurnItemUpdated,
		ThreadID:       item.ThreadID,
		RunID:          item.RunID,
		ProviderTurnID: item.ProviderTurnID,
		TurnItem:       &item,
	})
}
