package orchestrator

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type Runtime struct {
	*commandExecutor
	dispatch           func(context.Context, domain.Command) (domain.CommandReceipt, error)
	runsService        *Runs
	threadsService     *Threads
	transfersService   *Transfers
	workspacesService  *Workspaces
	checkpoints        *checkpoint.Store
	disableCheckpoints bool
	globalHooks        func() []config.HookConfig
	repoHookCacheMu    sync.Mutex
	repoHookCache      map[domain.ProjectID]repoHookCacheEntry
	interruptTimeout   time.Duration
	registry           *provider.Registry
	secretMu           sync.Mutex
	secretWaiters      map[domain.RuntimeRequestID]chan SecretResponse
	approvalMu         sync.Mutex
	approvalWaiters    map[domain.RuntimeRequestID]chan ToolApprovalResponse
	sessions           *SessionManager
	pacer              *delegationPacer
	bgCompaction       *backgroundCompactionCoordinator
	setupTimeout       time.Duration
	permissionRules    PermissionRuleManager
}

type runtimePolicyUpdate struct {
	CommandID       domain.CommandID
	ThreadID        domain.ThreadID
	RuntimeMode     *domain.RuntimeMode
	InteractionMode *domain.InteractionMode
	ModelSelection  *domain.ModelSelection
}

func (e *Runtime) respondRuntimeRequest(ctx context.Context, cmd domain.RuntimeRequestRespondCommand) (domain.CommandReceipt, error) {
	var persistRule *domain.PermissionRule
	var persistReq *domain.RuntimeRequest
	var projectID domain.ProjectID
	receipt, err := e.amendLiveThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdRuntimeRequestRespond, func(change *threadChange) error {
		adapter, err := e.registry.MustGet(change.proj.Thread.ProviderInstanceID)
		if err != nil {
			return err
		}
		if err := e.policy.DecideRuntimeRequestRespond(change, cmd, adapter.Capabilities()); err != nil {
			return err
		}
		if change.persistRule != nil {
			rule := *change.persistRule
			persistRule = &rule
			projectID = change.proj.Thread.ProjectID
			if target := findByID(change.proj.RuntimeRequests, cmd.RequestID, func(r domain.RuntimeRequest) domain.RuntimeRequestID { return r.ID }); target != nil {
				reqCopy := *target
				persistReq = &reqCopy
			}
		}
		return nil
	})
	if err != nil {
		return receipt, err
	}
	if persistRule != nil && persistReq != nil {
		level, text := "warning", fmt.Sprintf("Could not save Always allow rule %q; approved for this session instead", persistRule.DisplayName())
		if e.permissionRules != nil {
			if tier, saveErr := e.permissionRules.SavePermissionRule(ctx, projectID, *persistRule); saveErr == nil {
				level = "info"
				text = fmt.Sprintf("Saved Always allow rule %q (%s)", persistRule.DisplayName(), tier)
			} else {
				text = fmt.Sprintf("Could not save Always allow rule %q (%v); approved for this session instead", persistRule.DisplayName(), saveErr)
			}
		}
		noticeCmdID := domain.CommandID("cmd_perm_rule_notice_" + string(receipt.CommandID))
		_, _ = e.amendThread(ctx, cmd.ThreadID, noticeCmdID, domain.CmdRuntimeRequestRespond, func(change *threadChange) error {
			return change.emitItem(permissionRuleNotice(change, *persistReq, level, text))
		})
	}
	return receipt, nil
}

func (p CommandPolicy) DecideRuntimeRequestRespond(change *threadChange, cmd domain.RuntimeRequestRespondCommand, caps domain.ProviderCapabilities) error {
	target := findByID(change.proj.RuntimeRequests, cmd.RequestID, func(r domain.RuntimeRequest) domain.RuntimeRequestID { return r.ID })
	if target == nil {
		return fmt.Errorf("%w: %s", ErrRuntimeRequestNotFound, cmd.RequestID)
	}
	if target.Status != domain.RuntimeRequestPending {
		return fmt.Errorf("%w: runtime request %s is %s", ErrCommandRejected, cmd.RequestID, target.Status)
	}
	if (len(cmd.Attachments) > 0 || len(cmd.AnswerAttachments) > 0) && target.Kind != domain.RequestKindUserInput {
		return fmt.Errorf("%w: attachments are only supported for user input requests", ErrCommandRejected)
	}
	if err := domain.CheckAttachmentLimits(cmd.Attachments); err != nil {
		return fmt.Errorf("%w: %s", ErrCommandRejected, err.Error())
	}

	isSecret := target.Kind == domain.RequestKindSecret
	isLocalApproval := target.IsLocalApproval()
	updated := *target
	updated.Status = domain.RuntimeRequestResolved
	if target.AnswerByMessage() && cmd.Decision != nil && (*cmd.Decision == domain.ApprovalCancel || *cmd.Decision == domain.ApprovalDecline) {
		updated.Status = domain.RuntimeRequestCancelled
	}
	if isLocalApproval && cmd.Decision != nil && *cmd.Decision == domain.ApprovalCancel {
		updated.Status = domain.RuntimeRequestCancelled
	}
	updated.Decision = cmd.Decision
	updated.Feedback = cmd.Feedback
	if !isSecret {
		updated.Answers = cmd.Answers
		updated.Attachments = cmd.Attachments
		updated.AnswerAttachments = cmd.AnswerAttachments
	}
	updated.ResolvedAt = &change.now
	if err := change.emit(domain.EventRuntimeRequestUpdated, updated, updated.RunID, nil); err != nil {
		return err
	}

	if i := slices.IndexFunc(change.proj.TurnItems, func(it domain.TurnItem) bool {
		return it.RequestID != nil && *it.RequestID == cmd.RequestID
	}); i >= 0 {
		updItem := change.proj.TurnItems[i]
		updItem.Status = domain.TurnItemStatusCompleted
		if updated.Status == domain.RuntimeRequestCancelled {
			updItem.Status = domain.TurnItemStatusCancelled
		}
		if !isSecret {
			updItem.Answers = cmd.Answers
			updItem.Attachments = cmd.Attachments
			updItem.AnswerAttachments = cmd.AnswerAttachments
		}
		updItem.CompletedAt = &change.now
		updItem.UpdatedAt = change.now
		if err := change.emit(domain.EventTurnItemUpdated, TurnItemUpdatedPayload{Item: updItem}, nil, nil); err != nil {
			return err
		}
	}

	if isSecret {
		change.secret = &cmd
		return p.maybeStartGoalContinuation(change)
	}
	if isLocalApproval {
		change.approval = &cmd
		return p.maybeStartGoalContinuation(change)
	}

	if updated.AnswerByMessage() {
		if updated.Status == domain.RuntimeRequestCancelled {
			return p.maybeStartGoalContinuation(change)
		}
		if err := p.sendQuestionAnswers(change, cmd, updated, caps); err != nil {
			return err
		}
		return p.maybeStartGoalContinuation(change)
	}

	effectDecision := cmd.Decision
	if cmd.Decision != nil && *cmd.Decision == domain.ApprovalAcceptAlways {
		sessionDecision := domain.ApprovalAcceptForSession
		effectDecision = &sessionDecision
		toolItem := findRequestToolItem(change.proj, *target)
		if rule, ok := domain.DeriveAllowRuleForRequest(*target, toolItem); ok {
			change.persistRule = &rule
		} else {
			if err := change.emitItem(permissionRuleNotice(change, *target, "warning", "Could not save Always allow rule for this request; approved for this session instead")); err != nil {
				return err
			}
		}
	}

	reqID := cmd.RequestID
	change.addEffect(change.cmdID, domain.OutboxEffectRequest{
		Type:              domain.EffectRuntimeRequestRespond,
		RequestID:         &reqID,
		Decision:          effectDecision,
		Feedback:          cmd.Feedback,
		Answers:           cmd.Answers,
		Attachments:       cmd.Attachments,
		AnswerAttachments: cmd.AnswerAttachments,
	})
	return p.maybeStartGoalContinuation(change)
}

func (p CommandPolicy) sendQuestionAnswers(change *threadChange, cmd domain.RuntimeRequestRespondCommand, request domain.RuntimeRequest, caps domain.ProviderCapabilities) error {
	attachmentsByID := make(map[string]domain.ChatAttachment, len(cmd.Attachments))
	for _, att := range cmd.Attachments {
		attachmentsByID[att.ID] = att
	}
	var text strings.Builder
	for _, question := range request.Questions {
		var nonEmpty []string
		for _, a := range provider.AnswerStrings(cmd.Answers[question.ID]) {
			if trimmed := strings.TrimSpace(a); trimmed != "" {
				nonEmpty = append(nonEmpty, trimmed)
			}
		}
		var names []string
		if ids := cmd.AnswerAttachments[question.ID]; len(ids) > 0 {
			for _, id := range ids {
				if att, ok := attachmentsByID[id]; ok {
					names = append(names, att.Name)
				}
			}
		} else if len(cmd.AnswerAttachments) == 0 && len(request.Questions) == 1 && len(cmd.Attachments) > 0 {
			for _, att := range cmd.Attachments {
				names = append(names, att.Name)
			}
		}
		if len(nonEmpty) == 0 && len(names) == 0 {
			return fmt.Errorf("%w: provide an answer for question %s", ErrCommandRejected, question.ID)
		}
		if len(nonEmpty) > 1 && !question.MultiSelect {
			return fmt.Errorf("%w: provide an answer for question %s", ErrCommandRejected, question.ID)
		}
		answerText := strings.Join(nonEmpty, ", ")
		if answerText == "" {
			answerText = fmt.Sprintf("(attached: %s)", strings.Join(names, ", "))
		} else if len(names) > 0 {
			answerText = fmt.Sprintf("%s (attached: %s)", answerText, strings.Join(names, ", "))
		}
		fmt.Fprintf(&text, "Question: %q\nAnswer: %s\n", question.Question, answerText)
	}
	message := domain.MessageDispatchCommand{
		BaseCommand:       domain.BaseCommand{ThreadID: cmd.ThreadID, CommandID: change.cmdID, Type: domain.CmdMessageDispatch},
		Text:              strings.TrimSpace(text.String()),
		Attachments:       cmd.Attachments,
		SenderThreadID:    cmd.SenderThreadID,
		PermissionCeiling: cmd.PermissionCeiling,
	}
	if cmd.SenderThreadID != nil {
		message.CreatedBy = domain.ActorAgent
	}
	if active := p.ActiveRun(change.proj); active != nil && request.RunID != nil && active.ID == *request.RunID && caps.Turns.SupportsActiveSteering {
		message.DispatchMode.Type = domain.DispatchSteerActive
	}
	result, err := p.DecideMessageDispatch(change, message, caps)
	if err != nil {
		return err
	}
	if request.RunID != nil && result.DispatchMode.Type != domain.DispatchSteerActive {
		if run := findRun(change.proj, *request.RunID); run != nil && run.IsScheduledSession() {
			return fmt.Errorf("%w: the scheduled session can no longer receive this answer", ErrCommandRejected)
		}
	}
	return nil
}

func secretResponseFromCommand(cmd domain.RuntimeRequestRespondCommand) SecretResponse {
	if cmd.Decision != nil {
		switch strings.ToLower(strings.TrimSpace(string(*cmd.Decision))) {
		case "decline", "declined", "deny", "denied":
			return SecretResponse{Status: SecretStatusDeclined}
		case "cancel", "cancelled", "canceled":
			return SecretResponse{Status: SecretStatusCancelled}
		}
	}
	values := maps.Collect(func(yield func(string, string) bool) {
		for name, raw := range cmd.Answers {
			text, ok := raw.(string)
			if v := strings.TrimSpace(text); ok && v != "" && !yield(name, v) {
				return
			}
		}
	})
	if len(values) == 0 {
		return SecretResponse{Status: SecretStatusCancelled}
	}
	if value, ok := values["value"]; ok && len(values) == 1 {
		return SecretResponse{Status: SecretStatusSaved, Value: value}
	}
	return SecretResponse{Status: SecretStatusSaved, Values: values}
}

func (e *Runtime) updateRuntimePolicy(ctx context.Context, input runtimePolicyUpdate) (domain.CommandReceipt, error) {
	cmdType := domain.CmdThreadRuntimeModeSet
	switch {
	case input.RuntimeMode != nil && input.InteractionMode != nil:
		cmdType = domain.CmdThreadModesSet
	case input.InteractionMode != nil:
		cmdType = domain.CmdThreadInteractionModeSet
	case input.ModelSelection != nil:
		cmdType = domain.CmdThreadModelSelectionSet
	}

	return e.amendLiveThread(ctx, input.ThreadID, input.CommandID, cmdType, func(change *threadChange) error {
		adapter, err := e.registry.MustGet(change.proj.Thread.ProviderInstanceID)
		if err != nil {
			return err
		}
		return e.policy.DecideRuntimePolicyUpdate(change, input, adapter.Capabilities())
	})
}

func (p CommandPolicy) DecideRuntimePolicyUpdate(change *threadChange, input runtimePolicyUpdate, caps domain.ProviderCapabilities) error {
	targetInstanceID := change.proj.Thread.ProviderInstanceID
	if sel := input.ModelSelection; sel != nil && sel.InstanceID != "" && sel.InstanceID != targetInstanceID {
		return fmt.Errorf("%w: moving from provider %s to %s needs a provider switch", ErrCommandRejected, targetInstanceID, sel.InstanceID)
	}

	cmdID := change.cmdID
	before := change.proj.Thread

	if input.RuntimeMode != nil {
		if err := p.ValidateRuntimeMode(*input.RuntimeMode, targetInstanceID, caps); err != nil {
			return err
		}
		if err := change.emit(domain.EventThreadRuntimeModeUpdated, ThreadRuntimeModeUpdatedPayload{RuntimeMode: *input.RuntimeMode}, nil, nil); err != nil {
			return err
		}
	}
	if input.InteractionMode != nil {
		if err := p.ValidateInteractionMode(*input.InteractionMode, targetInstanceID, caps); err != nil {
			return err
		}
		if err := change.emit(domain.EventThreadInteractionModeUpdated, ThreadInteractionModeUpdatedPayload{InteractionMode: *input.InteractionMode}, nil, nil); err != nil {
			return err
		}
	}
	if input.ModelSelection != nil {
		ms := *input.ModelSelection
		ms.InstanceID = cmp.Or(ms.InstanceID, change.proj.Thread.ProviderInstanceID)
		if err := change.emit(domain.EventThreadModelSelectionUpdated, ThreadModelSelectionUpdatedPayload{ModelSelection: ms}, nil, nil); err != nil {
			return err
		}
		change.addEffect(cmdID, domain.OutboxEffectRequest{
			Type:           domain.EffectProviderApplyModelSelection,
			ModelSelection: &ms,
		})
	}

	if run := p.workingRun(change.proj); run != nil && domain.LoosensPermissions(
		before.RuntimeMode, change.proj.Thread.RuntimeMode,
		before.InteractionMode, change.proj.Thread.InteractionMode,
	) {
		if err := change.emitItem(looseningNotice(change, *run)); err != nil {
			return err
		}
	}

	change.effects = append(change.effects, p.tighteningEffects(cmdID, before, change.proj)...)
	change.effects = append(change.effects, taskTighteningEffects(cmdID, before, change.proj)...)
	return nil
}

func (e *Runtime) recordProviderSessionAttached(ctx context.Context, threadID domain.ThreadID, ps domain.ProviderSession) error {
	return e.updateThread(ctx, threadID, func(change *threadChange) error {
		return change.emit(domain.EventProviderSessionAttached, ps, nil, nil)
	})
}

func (e *Runtime) bindRunProviderThread(
	ctx context.Context,
	threadID domain.ThreadID,
	runID domain.RunID,
	attemptID domain.RunAttemptID,
	sessionID domain.ProviderSessionID,
	pt domain.ProviderThread,
) error {
	if pt.AppThreadID == nil {
		pt.AppThreadID = &threadID
	}
	return e.updateThread(ctx, threadID, func(change *threadChange) error {
		if err := change.emit(domain.EventProviderThreadUpdated, pt, &runID, nil); err != nil {
			return err
		}
		if run := findRun(change.proj, runID); run != nil {
			run.ProviderThreadID = &pt.ID
			if err := change.emit(domain.EventRunUpdated, *run, &runID, nil); err != nil {
				return err
			}
		}
		if attempt := findByID(change.proj.Attempts, attemptID, func(a domain.RunAttempt) domain.RunAttemptID { return a.ID }); attempt != nil {
			attempt.ProviderThreadID = pt.ID
			attempt.ProviderSessionID = &sessionID
			if pt.NativeThreadRef != nil {
				attempt.NativeThreadID = pt.NativeThreadRef.NativeID
			}
			return change.emit(domain.EventRunAttemptUpdated, *attempt, &runID, nil)
		}
		return nil
	})
}

func (e *Runtime) handleProviderSessionDetachCmd(ctx context.Context, cmd domain.ProviderSessionDetachCommand) (domain.CommandReceipt, error) {
	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdProviderSessionDetach, func(change *threadChange) error {

		return e.policy.DecideProviderSessionDetach(change, cmd)
	})
}

func (p CommandPolicy) DecideProviderSessionDetach(change *threadChange, cmd domain.ProviderSessionDetachCommand) error {
	return change.emit(domain.EventProviderSessionDetached, domain.ProviderSessionDetached{
		ProviderSessionID: cmd.ProviderSessionID,
		DetachedAt:        change.now,
		Reason:            cmd.Reason,
	}, nil, nil)
}

type SecretResponseStatus string

const (
	SecretStatusSaved     SecretResponseStatus = "saved"
	SecretStatusDeclined  SecretResponseStatus = "declined"
	SecretStatusCancelled SecretResponseStatus = "cancelled"
	SecretStatusTimedOut  SecretResponseStatus = "timed_out"
)

type SecretResponse struct {
	Status SecretResponseStatus
	Value  string
	Values map[string]string
	Note   string
}

func (e *Runtime) RequestSecret(
	ctx context.Context,
	threadID domain.ThreadID,
	spec domain.SecretRequestSpec,
	timeout time.Duration,
) (domain.RuntimeRequestID, SecretResponse, error) {
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	if timeout > time.Hour {
		timeout = time.Hour
	}
	reqID := domain.NewRuntimeRequestID()
	waitCh := make(chan SecretResponse, 1)

	e.secretMu.Lock()
	e.secretWaiters[reqID] = waitCh
	e.secretMu.Unlock()
	defer func() {
		e.secretMu.Lock()
		delete(e.secretWaiters, reqID)
		e.secretMu.Unlock()
	}()

	_, err := e.amendLiveThread(ctx, threadID, domain.NewCommandID(), domain.CmdRuntimeRequestRespond, func(change *threadChange) error {
		var runID *domain.RunID
		nodeID := domain.NodeID(change.id("nod"))
		if active := e.policy.ActiveRun(change.proj); active != nil {
			id := active.ID
			runID = &id
			if active.RootNodeID != nil {
				nodeID = *active.RootNodeID
			}
		}
		req := domain.RuntimeRequest{
			ID:            reqID,
			ThreadID:      threadID,
			RunID:         runID,
			NodeID:        nodeID,
			Kind:          domain.RequestKindSecret,
			Status:        domain.RuntimeRequestPending,
			Prompt:        spec.Label,
			Reason:        spec.Reason,
			SecretRequest: &spec,
			ResponseCapability: domain.RuntimeRequestResponseCapability{
				Type: "live",
			},
			CreatedAt: change.now,
		}
		return change.emit(domain.EventRuntimeRequestUpdated, req, runID, &nodeID)
	})
	if err != nil {
		return "", SecretResponse{}, err
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	var resp SecretResponse
	select {
	case <-ctx.Done():
		resp = SecretResponse{Status: SecretStatusCancelled}
	case <-timer.C:
		resp = SecretResponse{Status: SecretStatusTimedOut}
	case resp = <-waitCh:
	}

	resolveCtx := context.WithoutCancel(ctx)
	_, resolveErr := e.amendThread(resolveCtx, threadID, domain.NewCommandID(), domain.CmdRuntimeRequestRespond, func(change *threadChange) error {
		req := findByID(change.proj.RuntimeRequests, reqID, func(r domain.RuntimeRequest) domain.RuntimeRequestID { return r.ID })
		if req == nil || req.Status != domain.RuntimeRequestPending {
			return nil
		}
		now := change.now
		switch resp.Status {
		case SecretStatusSaved:
			req.Status = domain.RuntimeRequestResolved
		case SecretStatusTimedOut:
			req.Status = domain.RuntimeRequestExpired
		default:
			req.Status = domain.RuntimeRequestCancelled
		}
		req.ResolvedAt = &now
		if err := change.emit(domain.EventRuntimeRequestUpdated, *req, req.RunID, &req.NodeID); err != nil {
			return err
		}
		return e.policy.maybeStartGoalContinuation(change)
	})
	return reqID, resp, resolveErr
}

func (e *Runtime) RespondSecretRequest(reqID domain.RuntimeRequestID, resp SecretResponse) bool {
	e.secretMu.Lock()
	ch, ok := e.secretWaiters[reqID]
	e.secretMu.Unlock()
	if !ok {
		return false
	}
	select {
	case ch <- resp:
		return true
	default:
		return false
	}
}

type ToolApprovalSpec struct {
	Prompt           string
	Reason           string
	Options          []domain.ApprovalOption
	Kind             domain.RequestKind
	SupportsFeedback bool
}

type ToolApprovalResponse struct {
	Decision domain.ApprovalDecision
	Feedback string
	TimedOut bool
}

func toolApprovalResponseFromCommand(cmd domain.RuntimeRequestRespondCommand) ToolApprovalResponse {
	if cmd.Decision == nil {
		return ToolApprovalResponse{Decision: domain.ApprovalCancel, Feedback: cmd.Feedback}
	}
	switch *cmd.Decision {
	case domain.ApprovalAccept, domain.ApprovalAcceptForSession, domain.ApprovalAcceptAlways, domain.ApprovalDecline, domain.ApprovalCancel:
		return ToolApprovalResponse{Decision: *cmd.Decision, Feedback: cmd.Feedback}
	default:
		return ToolApprovalResponse{Decision: domain.ApprovalDecline, Feedback: cmd.Feedback}
	}
}

func (e *Runtime) RequestToolApproval(
	ctx context.Context,
	threadID domain.ThreadID,
	spec ToolApprovalSpec,
	timeout time.Duration,
) (domain.RuntimeRequestID, ToolApprovalResponse, error) {
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	if timeout > time.Hour {
		timeout = time.Hour
	}
	kind := cmp.Or(spec.Kind, domain.RequestKindPermission)
	options := slices.Clone(spec.Options)
	if len(options) == 0 {
		options = []domain.ApprovalOption{
			{Decision: domain.ApprovalAccept, Label: "Allow once"},
			{Decision: domain.ApprovalAcceptForSession, Label: "Allow for session"},
			{Decision: domain.ApprovalAcceptAlways, Label: "Always allow in this project"},
			{Decision: domain.ApprovalDecline, Label: "Decline"},
		}
	}

	reqID := domain.NewRuntimeRequestID()
	waitCh := make(chan ToolApprovalResponse, 1)

	e.approvalMu.Lock()
	if e.approvalWaiters == nil {
		e.approvalWaiters = make(map[domain.RuntimeRequestID]chan ToolApprovalResponse)
	}
	e.approvalWaiters[reqID] = waitCh
	e.approvalMu.Unlock()
	defer func() {
		e.approvalMu.Lock()
		delete(e.approvalWaiters, reqID)
		e.approvalMu.Unlock()
	}()

	_, err := e.amendLiveThread(ctx, threadID, domain.NewCommandID(), domain.CmdRuntimeRequestRespond, func(change *threadChange) error {
		var runID *domain.RunID
		nodeID := domain.NodeID(change.id("nod"))
		if active := e.policy.ActiveRun(change.proj); active != nil {
			id := active.ID
			runID = &id
			if active.RootNodeID != nil {
				nodeID = *active.RootNodeID
			}
		}
		req := domain.RuntimeRequest{
			ID:       reqID,
			ThreadID: threadID,
			RunID:    runID,
			NodeID:   nodeID,
			Kind:     kind,
			Status:   domain.RuntimeRequestPending,
			Prompt:   spec.Prompt,
			Reason:   spec.Reason,
			Options:  options,
			ResponseCapability: domain.RuntimeRequestResponseCapability{
				Type:             domain.RequestResponseTypeLocalApproval,
				SupportsFeedback: spec.SupportsFeedback,
			},
			CreatedAt: change.now,
		}
		return change.emit(domain.EventRuntimeRequestUpdated, req, runID, &nodeID)
	})
	if err != nil {
		return "", ToolApprovalResponse{}, err
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	var resp ToolApprovalResponse
	select {
	case <-ctx.Done():
		resp = ToolApprovalResponse{Decision: domain.ApprovalCancel}
	case <-timer.C:
		resp = ToolApprovalResponse{Decision: domain.ApprovalCancel, TimedOut: true}
	case resp = <-waitCh:
	}

	resolveCtx := context.WithoutCancel(ctx)
	_, resolveErr := e.amendThread(resolveCtx, threadID, domain.NewCommandID(), domain.CmdRuntimeRequestRespond, func(change *threadChange) error {
		req := findByID(change.proj.RuntimeRequests, reqID, func(r domain.RuntimeRequest) domain.RuntimeRequestID { return r.ID })
		if req == nil || req.Status != domain.RuntimeRequestPending {
			return nil
		}
		now := change.now
		switch {
		case resp.TimedOut:
			req.Status = domain.RuntimeRequestExpired
		case resp.Decision == domain.ApprovalCancel:
			req.Status = domain.RuntimeRequestCancelled
		default:
			req.Status = domain.RuntimeRequestResolved
		}
		decision := resp.Decision
		req.Decision = &decision
		req.Feedback = resp.Feedback
		req.ResolvedAt = &now
		if err := change.emit(domain.EventRuntimeRequestUpdated, *req, req.RunID, &req.NodeID); err != nil {
			return err
		}
		return e.policy.maybeStartGoalContinuation(change)
	})
	return reqID, resp, resolveErr
}

func (e *Runtime) RespondToolApproval(reqID domain.RuntimeRequestID, resp ToolApprovalResponse) bool {
	e.approvalMu.Lock()
	ch, ok := e.approvalWaiters[reqID]
	e.approvalMu.Unlock()
	if !ok {
		return false
	}
	select {
	case ch <- resp:
		return true
	default:
		return false
	}
}

func (w *Runtime) handleProviderSessionDetach(ctx context.Context, eff domain.OutboxEffect) error {
	if eff.Request.ProviderSessionID != nil && *eff.Request.ProviderSessionID != "" {
		_ = w.sessions.DetachSession(ctx, *eff.Request.ProviderSessionID)
		_, err := w.dispatch(ctx, domain.ProviderSessionDetachCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: domain.CommandID(fmt.Sprintf("cmd_detach_%s", eff.ID)),
				ThreadID:  eff.ThreadID,
				Type:      domain.CmdProviderSessionDetach,
			},
			ProviderSessionID: *eff.Request.ProviderSessionID,
			Reason:            eff.Request.Reason,
		})
		return err
	}
	if eff.Request.RunID != nil && w.sessions.IsShared(eff.ThreadID) {
		if handle, live := w.sessions.GetByThread(eff.ThreadID); live {
			var pt domain.ProviderThread
			if proj, ok, err := w.threadsService.GetThreadProjection(ctx, eff.ThreadID); err == nil && ok {
				if eff.Request.ProviderThreadID != nil {
					if found := findByID(proj.ProviderThreads, *eff.Request.ProviderThreadID, func(p domain.ProviderThread) domain.ProviderThreadID { return p.ID }); found != nil {
						pt = *found
					}
				} else if run := findRun(&proj, *eff.Request.RunID); run != nil {
					if found := resolveEffectProviderThread(&proj, run); found != nil {
						pt = *found
					}
				}
			}
			var turnID domain.ProviderTurnID
			if eff.Request.ProviderTurnID != nil {
				turnID = *eff.Request.ProviderTurnID
			}
			timeout := w.interruptTimeout
			if timeout <= 0 {
				timeout = 5 * time.Second
			}
			stopCtx, cancelStop := context.WithTimeout(ctx, timeout)
			_ = handle.InterruptTurn(stopCtx, provider.InterruptTurnInput{
				ProviderThread: pt,
				ProviderTurnID: turnID,
			})
			cancelStop()
		}
	}
	_ = w.sessions.DetachThread(ctx, eff.ThreadID)
	return nil
}

func (w *Runtime) handleApplyModelSelection(ctx context.Context, eff domain.OutboxEffect) error {
	proj, ok, err := w.threadsService.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok {
		return err
	}
	if w.policy.ActiveRun(&proj) != nil || len(runningNativeSubagents(&proj)) > 0 {
		return nil
	}
	adapter, err := w.registry.MustGet(proj.Thread.ProviderInstanceID)
	if err != nil {
		return nil
	}
	if !adapter.Capabilities().Sessions.SupportsModelSwitchInSession {
		_ = w.sessions.DetachThread(ctx, eff.ThreadID)
	}
	return nil
}

func (w *Runtime) handleRuntimeRequestRespond(ctx context.Context, eff domain.OutboxEffect) error {
	if eff.Request.RequestID == nil {
		return fmt.Errorf("runtime-request.respond missing requestId")
	}
	handle, live := w.sessions.GetByThread(eff.ThreadID)
	if !live {
		return provider.ErrSessionStopped
	}
	respCtx, cancelResp := context.WithTimeout(ctx, w.setupTimeout)
	defer cancelResp()
	return handle.RespondToRuntimeRequest(respCtx, provider.RespondToRequestInput{
		RequestID:         *eff.Request.RequestID,
		Decision:          eff.Request.Decision,
		Feedback:          eff.Request.Feedback,
		Answers:           eff.Request.Answers,
		Attachments:       eff.Request.Attachments,
		AnswerAttachments: eff.Request.AnswerAttachments,
	})
}
