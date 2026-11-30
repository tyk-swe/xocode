package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type pendingPermission struct {
	req             RequestPermissionRequest
	domainReq       domain.RuntimeRequest
	decisionToOptID map[domain.ApprovalDecision]string
	optIDs          map[string]PermissionOption
	ch              chan RequestPermissionResponse
}

type pendingCustomRequest struct {
	domainReq domain.RuntimeRequest
	ch        chan provider.RespondToRequestInput
}

func (s *Session) RespondToRuntimeRequest(_ context.Context, input provider.RespondToRequestInput) error {
	s.permMu.Lock()
	pending, ok := s.pendingPerms[input.RequestID]
	if ok {
		delete(s.pendingPerms, input.RequestID)
		s.permMu.Unlock()
		resp := mapApprovalInputToACPResponse(pending, input)
		select {
		case pending.ch <- resp:
		default:
		}
		return nil
	}
	custom, customOK := s.pendingCustom[input.RequestID]
	if customOK {
		delete(s.pendingCustom, input.RequestID)
		s.permMu.Unlock()
		select {
		case custom.ch <- input:
		default:
		}
		return nil
	}
	s.permMu.Unlock()

	return &provider.AdapterError{
		Driver:  s.Driver(),
		Class:   domain.FailureClassValidationError,
		Message: fmt.Sprintf("runtime request %s is not pending", input.RequestID),
	}
}

func (s *Session) RequestUserInput(ctx context.Context, req domain.RuntimeRequest) (domain.UserInputAnswers, domain.RuntimeRequestStatus, error) {
	if req.Kind == "" {
		req.Kind = domain.RequestKindUserInput
	}
	input, status, err := s.awaitCustomRuntimeRequest(ctx, req)
	if err != nil {
		return nil, status, err
	}
	return input.Answers, status, nil
}

func (s *Session) RequestApproval(ctx context.Context, req domain.RuntimeRequest) (*domain.ApprovalDecision, string, domain.RuntimeRequestStatus, error) {
	if req.Kind == "" {
		req.Kind = domain.RequestKindPermission
	}
	input, status, err := s.awaitCustomRuntimeRequest(ctx, req)
	if err != nil {
		return nil, "", status, err
	}
	return input.Decision, input.Feedback, status, nil
}

func (s *Session) awaitCustomRuntimeRequest(ctx context.Context, req domain.RuntimeRequest) (provider.RespondToRequestInput, domain.RuntimeRequestStatus, error) {
	now := time.Now().UTC()
	if req.ID == "" {
		req.ID = domain.NewRuntimeRequestID()
	}

	s.mu.Lock()
	ts := s.activeTurn
	s.session.Status = domain.ProviderSessionWaiting
	s.session.UpdatedAt = now
	sessSnap := s.session
	s.mu.Unlock()

	var (
		threadID = s.threadID
		runID    *domain.RunID
		ptID     *domain.ProviderThreadID
		turnID   *domain.ProviderTurnID
		nodeID   domain.NodeID
	)
	if ts != nil {
		r := ts.runID
		p := ts.providerThreadID
		t := ts.providerTurnID
		threadID = ts.threadID
		runID = &r
		ptID = &p
		turnID = &t
		nodeID = ts.rootNodeID
	}

	if req.ThreadID == "" {
		req.ThreadID = threadID
	}
	if req.RunID == nil {
		req.RunID = runID
	}
	if req.NodeID == "" {
		req.NodeID = nodeID
	}
	if req.ProviderTurnID == nil {
		req.ProviderTurnID = turnID
	}
	req.Status = domain.RuntimeRequestPending
	if req.ResponseCapability.Type == "" {
		req.ResponseCapability = domain.RuntimeRequestResponseCapability{
			Type:              "live",
			ProviderSessionID: &s.id,
		}
	}
	if req.CreatedAt.IsZero() {
		req.CreatedAt = now
	}

	pending := &pendingCustomRequest{
		domainReq: req,
		ch:        make(chan provider.RespondToRequestInput, 1),
	}
	s.permMu.Lock()
	s.pendingCustom[req.ID] = pending
	s.permMu.Unlock()

	if ts != nil {
		ts.mu.Lock()
		if !ts.settled {
			ts.openRequests[req.ID] = req
		}
		ts.mu.Unlock()
	}

	s.emit(provider.ProviderEvent{
		Type:              provider.EventSessionUpdated,
		Driver:            s.Driver(),
		ProviderSessionID: s.id,
		ThreadID:          req.ThreadID,
		RunID:             req.RunID,
		Timestamp:         now,
		ProviderSession:   &sessSnap,
	})
	reqCopy := req
	s.emit(provider.ProviderEvent{
		Type:              provider.EventRuntimeRequestUpdate,
		Driver:            s.Driver(),
		ProviderSessionID: s.id,
		ThreadID:          req.ThreadID,
		RunID:             req.RunID,
		ProviderThreadID:  ptID,
		ProviderTurnID:    turnID,
		Timestamp:         now,
		RuntimeRequest:    &reqCopy,
	})

	var resp provider.RespondToRequestInput
	var resolvedStatus domain.RuntimeRequestStatus
	select {
	case resp = <-pending.ch:
		if resp.Decision != nil && *resp.Decision == domain.ApprovalCancel {
			resolvedStatus = domain.RuntimeRequestCancelled
		} else {
			resolvedStatus = domain.RuntimeRequestResolved
		}
	case <-ctx.Done():
		resolvedStatus = domain.RuntimeRequestCancelled
	}

	s.permMu.Lock()
	delete(s.pendingCustom, req.ID)
	s.permMu.Unlock()

	resolvedAt := time.Now().UTC()
	req.Status = resolvedStatus
	req.ResolvedAt = &resolvedAt
	req.Decision = resp.Decision
	req.Feedback = resp.Feedback
	req.Answers = resp.Answers

	if ts != nil {
		ts.mu.Lock()
		delete(ts.openRequests, req.ID)
		settled := ts.settled
		ts.mu.Unlock()
		if !settled {
			reqDone := req
			s.emit(provider.ProviderEvent{
				Type:              provider.EventRuntimeRequestUpdate,
				Driver:            s.Driver(),
				ProviderSessionID: s.id,
				ThreadID:          req.ThreadID,
				RunID:             req.RunID,
				ProviderThreadID:  ptID,
				ProviderTurnID:    turnID,
				Timestamp:         resolvedAt,
				RuntimeRequest:    &reqDone,
			})
			s.restoreRunningStatusAfterWait(req.ThreadID, req.RunID, resolvedAt)
		}
	}

	if resolvedStatus == domain.RuntimeRequestCancelled && ctx.Err() != nil {
		return resp, resolvedStatus, ctx.Err()
	}
	return resp, resolvedStatus, nil
}

func (s *Session) restoreRunningStatusAfterWait(threadID domain.ThreadID, runID *domain.RunID, at time.Time) {
	s.mu.Lock()
	if s.session.Status == domain.ProviderSessionWaiting {
		s.session.Status = domain.ProviderSessionRunning
		s.session.UpdatedAt = at
		sn := s.session
		s.mu.Unlock()
		s.emit(provider.ProviderEvent{
			Type:              provider.EventSessionUpdated,
			Driver:            s.Driver(),
			ProviderSessionID: s.id,
			ThreadID:          threadID,
			RunID:             runID,
			Timestamp:         at,
			ProviderSession:   &sn,
		})
		return
	}
	s.mu.Unlock()
}

func (s *Session) handlePermissionRequest(ctx context.Context, req RequestPermissionRequest) (RequestPermissionResponse, *RPCError) {
	if s.adapter != nil && s.adapter.flavor != nil {
		fl := s.adapter.flavor
		if fl.OnPermission != nil {
			resp, handled, rpcErr := fl.OnPermission(ctx, s, req)
			if handled || rpcErr != nil {
				return resp, rpcErr
			}
		}
		if fl.AnswerablePermissionOptions != nil {
			req.Options = fl.AnswerablePermissionOptions(req)
		}
		if fl.UseClientPolicy || fl.PermissionDisposition != nil {
			policy := PolicyContextFromRuntime(s.RuntimePolicy(), nil, nil)
			var disp PermissionDisposition
			if fl.PermissionDisposition != nil {
				disp = fl.PermissionDisposition(policy, req)
			} else {
				tracked := s.trackedChangedPaths(req.ToolCall.ToolCallID)
				disp = EvaluateClientPermissionDispositionWithPaths(policy, req, tracked)
			}
			switch disp {
			case DispositionAllow:
				if optID := selectAutoApproveOption(req.Options); optID != "" {
					return SelectedPermissionResponse(optID), nil
				}
			case DispositionDeny:
				return ResolvePermissionDecision(req, "", true), nil
			}
		}
	}

	now := time.Now().UTC()
	reqID := domain.NewRuntimeRequestID()

	s.mu.Lock()
	ts := s.activeTurn
	s.session.Status = domain.ProviderSessionWaiting
	s.session.UpdatedAt = now
	sessSnap := s.session
	s.mu.Unlock()

	var (
		threadID   = s.threadID
		runID      *domain.RunID
		ptID       *domain.ProviderThreadID
		turnID     *domain.ProviderTurnID
		nodeID     domain.NodeID
		toolItemID *domain.TurnItemID
	)
	if ts != nil {
		toolItemID = ts.toolItemID(req.ToolCall.ToolCallID)
		r := ts.runID
		p := ts.providerThreadID
		t := ts.providerTurnID
		threadID = ts.threadID
		runID = &r
		ptID = &p
		turnID = &t
		nodeID = ts.rootNodeID
	}

	options, decToOpt, optByID := buildApprovalOptions(req.Options)
	kind := mapToolKindToRequestKind(req.ToolCall.Kind)
	prompt := FormatPermissionSummary(req)
	reason := ""
	if req.Description != nil {
		reason = *req.Description
	}

	domainReq := domain.RuntimeRequest{
		ID:             reqID,
		ThreadID:       threadID,
		RunID:          runID,
		NodeID:         nodeID,
		ProviderTurnID: turnID,
		NativeRequestRef: &domain.ProviderRef{
			Driver:   s.Driver(),
			NativeID: req.ToolCall.ToolCallID,
			Strength: domain.NativeRefStrong,
		},
		ToolItemID: toolItemID,
		Kind:       kind,
		Status:     domain.RuntimeRequestPending,
		Prompt:     prompt,
		Reason:     reason,
		Options:    options,
		ResponseCapability: domain.RuntimeRequestResponseCapability{
			Type:              "live",
			ProviderSessionID: &s.id,
			SupportsFeedback:  false,
		},
		CreatedAt: now,
	}

	pending := &pendingPermission{
		req:             req,
		domainReq:       domainReq,
		decisionToOptID: decToOpt,
		optIDs:          optByID,
		ch:              make(chan RequestPermissionResponse, 1),
	}

	s.permMu.Lock()
	s.pendingPerms[reqID] = pending
	s.permMu.Unlock()

	if ts != nil {
		ts.mu.Lock()
		if !ts.settled {
			ts.openRequests[reqID] = domainReq
		}
		ts.mu.Unlock()
	}

	s.emit(provider.ProviderEvent{
		Type:              provider.EventSessionUpdated,
		Driver:            s.Driver(),
		ProviderSessionID: s.id,
		ThreadID:          threadID,
		RunID:             runID,
		Timestamp:         now,
		ProviderSession:   &sessSnap,
	})
	reqCopy := domainReq
	s.emit(provider.ProviderEvent{
		Type:              provider.EventRuntimeRequestUpdate,
		Driver:            s.Driver(),
		ProviderSessionID: s.id,
		ThreadID:          threadID,
		RunID:             runID,
		ProviderThreadID:  ptID,
		ProviderTurnID:    turnID,
		Timestamp:         now,
		RuntimeRequest:    &reqCopy,
	})

	var acpResp RequestPermissionResponse
	var resolvedStatus domain.RuntimeRequestStatus
	select {
	case acpResp = <-pending.ch:
		if acpResp.Outcome.Outcome == "cancelled" {
			resolvedStatus = domain.RuntimeRequestCancelled
		} else {
			resolvedStatus = domain.RuntimeRequestResolved
		}
	case <-ctx.Done():
		acpResp = CancelledPermissionResponse()
		resolvedStatus = domain.RuntimeRequestCancelled
	}

	s.permMu.Lock()
	delete(s.pendingPerms, reqID)
	s.permMu.Unlock()

	resolvedAt := time.Now().UTC()
	domainReq.Status = resolvedStatus
	domainReq.ResolvedAt = &resolvedAt
	if acpResp.Outcome.Outcome == "selected" {
		dec := optionDecision(pending.optIDs[acpResp.Outcome.OptionID])
		domainReq.Decision = &dec
	} else {
		dec := domain.ApprovalCancel
		domainReq.Decision = &dec
	}

	if ts != nil {
		ts.mu.Lock()
		delete(ts.openRequests, reqID)
		settled := ts.settled
		ts.mu.Unlock()
		if !settled {
			reqDone := domainReq
			s.emit(provider.ProviderEvent{
				Type:              provider.EventRuntimeRequestUpdate,
				Driver:            s.Driver(),
				ProviderSessionID: s.id,
				ThreadID:          threadID,
				RunID:             runID,
				ProviderThreadID:  ptID,
				ProviderTurnID:    turnID,
				Timestamp:         resolvedAt,
				RuntimeRequest:    &reqDone,
			})
			s.restoreRunningStatusAfterWait(threadID, runID, resolvedAt)
		}
	}

	return acpResp, nil
}

func selectAutoApproveOption(options []PermissionOption) string {
	for _, opt := range options {
		if opt.Kind == PermissionAllowOnce {
			return opt.OptionID
		}
	}
	for _, opt := range options {
		if opt.Kind == PermissionAllowAlways {
			return opt.OptionID
		}
	}
	return ""
}

func (s *Session) handleElicitationRequest(ctx context.Context, req CreateElicitationRequest) (CreateElicitationResponse, *RPCError) {
	fl := (*Flavor)(nil)
	if s.adapter != nil {
		fl = s.adapter.flavor
	}
	if fl != nil && fl.OnElicitation != nil {
		resp, handled, rpcErr := fl.OnElicitation(ctx, s, req)
		if handled || rpcErr != nil {
			return resp, rpcErr
		}
	}

	if fl != nil && fl.UseClientPolicy {
		policy := PolicyContextFromRuntime(s.RuntimePolicy(), nil, nil)
		if disp, matched := EvaluateMCPToolApprovalElicitationDisposition(policy, req, req.ElicitationID); matched && disp == DispositionAllow {
			return CreateElicitationResponse{Action: "accept", Content: map[string]any{}}, nil
		}
	}

	if req.Mode != "" && req.Mode != "form" {
		return CreateElicitationResponse{Action: "decline"}, nil
	}

	var questionForm *ElicitationQuestionForm
	if fl != nil && fl.ExtractElicitationForm != nil {
		if extracted := fl.ExtractElicitationForm(req); extracted != nil {
			questionForm = WithOptionalChoices(extracted, req.RequestedSchema)
		}
	}
	if questionForm == nil {
		allowOther := fl != nil && fl.AllowElicitationOther
		parsed, ok := ParseElicitationForm(req.RequestedSchema, req.Message, allowOther)
		if !ok {
			return CreateElicitationResponse{Action: "decline"}, nil
		}
		questionForm = &ElicitationQuestionForm{
			Questions: parsed.Questions,
			Respond: func(answers domain.UserInputAnswers) CreateElicitationResponse {
				content, valid := parsed.Content(answers)
				if !valid {
					return CreateElicitationResponse{Action: "cancel"}
				}
				return CreateElicitationResponse{Action: "accept", Content: content}
			},
		}
	}

	answers, status, err := s.RequestUserInput(ctx, domain.RuntimeRequest{
		Kind:      domain.RequestKindMCPElicitation,
		Prompt:    req.Message,
		Questions: questionForm.Questions,
		NativeRequestRef: &domain.ProviderRef{
			Driver:   s.Driver(),
			NativeID: req.ElicitationID,
			Strength: domain.NativeRefStrong,
		},
	})
	if err != nil || status != domain.RuntimeRequestResolved {
		return CreateElicitationResponse{Action: "cancel"}, nil
	}
	return questionForm.Respond(answers), nil
}

func (s *Session) handleExtRequest(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
	if s.adapter != nil && s.adapter.flavor != nil && s.adapter.flavor.OnExtRequest != nil {
		res, handled, rpcErr := s.adapter.flavor.OnExtRequest(ctx, s, method, params)
		if handled || rpcErr != nil {
			return res, rpcErr
		}
	}
	return nil, NewRPCError(ErrCodeMethodNotFound, fmt.Sprintf("method not found: %s", method))
}

func (s *Session) handleExtNotification(method string, params json.RawMessage) {
	if s.adapter != nil && s.adapter.flavor != nil && s.adapter.flavor.OnExtNotification != nil {
		_ = s.adapter.flavor.OnExtNotification(s, method, params)
	}
}

func (s *Session) trackedChangedPaths(toolCallID string) ChangedPaths {
	if strings.TrimSpace(toolCallID) == "" {
		return ChangedPaths{}
	}
	s.mu.Lock()
	ts := s.activeTurn
	s.mu.Unlock()
	if ts == nil {
		return ChangedPaths{}
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	tracked, ok := ts.tools[toolCallID]
	if !ok {
		return ChangedPaths{}
	}
	return tracked.changedPaths
}

func (s *Session) cancelAllPendingPermissions() {
	s.permMu.Lock()
	perms := make([]*pendingPermission, 0, len(s.pendingPerms))
	for id, p := range s.pendingPerms {
		perms = append(perms, p)
		delete(s.pendingPerms, id)
	}
	customs := make([]*pendingCustomRequest, 0, len(s.pendingCustom))
	for id, c := range s.pendingCustom {
		customs = append(customs, c)
		delete(s.pendingCustom, id)
	}
	s.permMu.Unlock()

	for _, p := range perms {
		select {
		case p.ch <- CancelledPermissionResponse():
		default:
		}
	}
	cancelDec := domain.ApprovalCancel
	for _, c := range customs {
		select {
		case c.ch <- provider.RespondToRequestInput{RequestID: c.domainReq.ID, Decision: &cancelDec}:
		default:
		}
	}
}

func buildApprovalOptions(native []PermissionOption) ([]domain.ApprovalOption, map[domain.ApprovalDecision]string, map[string]PermissionOption) {
	decToOpt := make(map[domain.ApprovalDecision]string, len(native))
	optByID := make(map[string]PermissionOption, len(native))
	opts := make([]domain.ApprovalOption, 0, len(native)+1)
	hasDecline := false

	for _, o := range native {
		optByID[o.OptionID] = o
		dec := optionDecision(o)
		hasDecline = hasDecline || o.Kind == PermissionRejectOnce || o.Kind == PermissionRejectAlways
		if _, exists := decToOpt[dec]; !exists {
			decToOpt[dec] = o.OptionID
		}
		label := strings.TrimSpace(o.Name)
		if label == "" {
			label = o.OptionID
		}
		opts = append(opts, domain.ApprovalOption{
			Decision: dec,
			Label:    label,
		})
	}

	if !hasDecline {
		opts = append(opts, domain.ApprovalOption{
			Decision: domain.ApprovalDecline,
			Label:    "Decline",
		})
	}
	return opts, decToOpt, optByID
}

func optionDecision(option PermissionOption) domain.ApprovalDecision {
	switch option.Kind {
	case PermissionAllowOnce:
		return domain.ApprovalAccept
	case PermissionAllowAlways:
		return domain.ApprovalAcceptAlways
	case PermissionRejectOnce, PermissionRejectAlways:
		return domain.ApprovalDecline
	default:
		return domain.ApprovalDecision(option.OptionID)
	}
}

func mapApprovalInputToACPResponse(pending *pendingPermission, input provider.RespondToRequestInput) RequestPermissionResponse {
	if input.Decision == nil {
		return CancelledPermissionResponse()
	}
	dec := *input.Decision

	if opt, ok := pending.optIDs[string(dec)]; ok {
		return SelectedPermissionResponse(opt.OptionID)
	}

	if dec == domain.ApprovalCancel {
		return CancelledPermissionResponse()
	}

	if dec == domain.ApprovalDecline {
		return ResolvePermissionDecision(pending.req, "", true)
	}

	if nativeID, ok := pending.decisionToOptID[dec]; ok {
		return SelectedPermissionResponse(nativeID)
	}
	if dec == domain.ApprovalAcceptForSession {
		if nativeID, ok := pending.decisionToOptID[domain.ApprovalAccept]; ok {
			return SelectedPermissionResponse(nativeID)
		}
	}

	return CancelledPermissionResponse()
}

func mapToolKindToRequestKind(kind *string) domain.RequestKind {
	if kind == nil {
		return domain.RequestKindPermission
	}
	switch strings.ToLower(strings.TrimSpace(*kind)) {
	case "execute":
		return domain.RequestKindCommand
	case "read":
		return domain.RequestKindFileRead
	case "edit", "delete", "move":
		return domain.RequestKindFileChange
	default:
		return domain.RequestKindPermission
	}
}
