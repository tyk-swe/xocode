package mcpserver

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
)

func (b *toolkitBuilder) registerThreadTools() {
	addTool(b, "xo_thread_organize", (*toolkitBuilder).handleThreadOrganize, alwaysEnabled, writeAnnotations(true),
		"Pin, snooze, settle, archive, or mark a thread unread. Omit threadId for this thread. snooze needs snoozedUntil. Settling this thread applies at turn end.")
	addTool(b, "xo_queue", (*toolkitBuilder).handleQueue, alwaysEnabled, writeAnnotations(true),
		"List queued messages in delivery order with 1,000-character previews. Read up to 16,000 characters by queuedRunId. Edit keeps attachments. Reorder before another message or omit beforeRunId to move to the end. Automatic notices can only be read or cancelled.")
	addTool(b, "xo_pending_request", (*toolkitBuilder).handlePendingRequest, alwaysEnabled, writeAnnotations(true),
		"Pending user questions in a thread. list: their ids (approvals are not listed). read: one by requestId. respond: answer one with answers; cannot approve permission requests.")
	addTool(b, "xo_thread_configure", (*toolkitBuilder).handleThreadConfigure, alwaysEnabled, writeAnnotations(true),
		"Read a thread's provider, model, and modes, or set its provider, model, and options with modelSelection. Permission modes stay.")
	addTool(b, "xo_thread_transfer", (*toolkitBuilder).handleThreadTransfer, alwaysEnabled, writeAnnotations(true),
		"Fork from a stable point, merge a fork’s findings back into its original parent, or read transfer status. For merge_back, targetThreadId checks the intended parent.")
	addTool(b, "xo_thread_search", (*toolkitBuilder).handleThreadSearch, notSubagent, readOnlyAnnotations(),
		"Search active non-subagent threads by title, branch, PR, project, then messages. projectId default: yours; all outside a thread. limit: 1-50. Not exhaustive.")
	addThreadTool(b, "xo_submit_output", (*toolkitBuilder).handleSubmitOutput, alwaysEnabled, readOnlyAnnotations(),
		"Return JSON text matching this turn's outputSchema. Correct a rejected value and retry. Once accepted, the result cannot be replaced.")
	addThreadTool(b, "xo_goal", (*toolkitBuilder).handleGoal, alwaysEnabled, writeAnnotations(true),
		"Read this thread's active goal (action: read), mark it complete with a verification summary (action: complete), or mark it blocked when user input is needed (action: blocked).")
}

type threadOrganizeInput struct {
	ThreadID     string `json:"threadId,omitempty"`
	Action       string `json:"action"`
	SnoozedUntil string `json:"snoozedUntil,omitempty"`
}

type threadOrganizeOutput struct {
	Sequence            int64 `json:"sequence,omitempty"`
	SettlesWhenTurnEnds bool  `json:"settlesWhenTurnEnds,omitempty"`
}

func (b *toolkitBuilder) handleThreadOrganize(ctx context.Context, input threadOrganizeInput) (threadOrganizeOutput, error) {
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return threadOrganizeOutput{}, err
	}
	if _, err := b.callerCeiling(ctx, tid); err != nil {
		return threadOrganizeOutput{}, err
	}
	switch input.Action {
	case "pin", "unpin":
		rec, err := b.backend.Engine.Dispatch(ctx, domain.ThreadPinSetCommand{
			BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadPinSet),
			Pinned:      input.Action == "pin",
		})
		return threadOrganizeOutput{Sequence: rec.ResultSequence}, mapOrchestratorError(err)
	case "snooze":
		ts, err := time.Parse(time.RFC3339, strings.TrimSpace(input.SnoozedUntil))
		if err != nil {
			return threadOrganizeOutput{}, fail(ErrCodeInvalidRequest, "snooze requires RFC3339 snoozedUntil")
		}
		rec, err := b.backend.Engine.Threads.SnoozeThread(ctx, tid, &ts)
		return threadOrganizeOutput{Sequence: rec.ResultSequence}, mapOrchestratorError(err)
	case "unsnooze":
		rec, err := b.backend.Engine.Threads.SnoozeThread(ctx, tid, nil)
		return threadOrganizeOutput{Sequence: rec.ResultSequence}, mapOrchestratorError(err)
	case "settle":
		if err := b.assertMayRunSettleScripts(ctx, tid); err != nil {
			return threadOrganizeOutput{}, err
		}
		if tid == b.scope.ThreadID {
			if _, err := b.backend.Engine.Threads.SetThreadPendingSettle(ctx, tid, true); err != nil {
				return threadOrganizeOutput{}, mapOrchestratorError(err)
			}
			return threadOrganizeOutput{SettlesWhenTurnEnds: true}, nil
		}
		rec, err := b.backend.Engine.Dispatch(ctx, domain.ThreadSettleSetCommand{
			BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadSettleSet),
			Settled:     true,
		})
		return threadOrganizeOutput{Sequence: rec.ResultSequence}, mapOrchestratorError(err)
	case "unsettle":
		rec, err := b.backend.Engine.Dispatch(ctx, domain.ThreadSettleSetCommand{
			BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadSettleSet),
			Settled:     false,
		})
		return threadOrganizeOutput{Sequence: rec.ResultSequence}, mapOrchestratorError(err)
	case "archive":
		rec, err := b.backend.Engine.Dispatch(ctx, domain.ThreadArchiveCommand{
			BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadArchive),
		})
		return threadOrganizeOutput{Sequence: rec.ResultSequence}, mapOrchestratorError(err)
	case "unarchive":
		rec, err := b.backend.Engine.Dispatch(ctx, domain.ThreadUnarchiveCommand{
			BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadUnarchive),
		})
		return threadOrganizeOutput{Sequence: rec.ResultSequence}, mapOrchestratorError(err)
	case "mark_unread":
		rec, err := b.backend.Engine.Threads.MarkThreadUnread(ctx, tid)
		return threadOrganizeOutput{Sequence: rec.ResultSequence}, mapOrchestratorError(err)
	default:
		return threadOrganizeOutput{}, failf(ErrCodeInvalidRequest, "unknown organize action %q", input.Action)
	}
}

type queueInput struct {
	Action      string  `json:"action"`
	ThreadID    string  `json:"threadId,omitempty"`
	QueuedRunID string  `json:"queuedRunId,omitempty"`
	Text        string  `json:"text,omitempty"`
	BeforeRunID *string `json:"beforeRunId,omitempty"`
	TargetRunID string  `json:"targetRunId,omitempty"`
	Cursor      int     `json:"cursor,omitempty"`
	Limit       int     `json:"limit,omitempty"`
}

type queueEntry struct {
	Automatic       bool         `json:"automatic,omitempty"`
	QueuedRunID     domain.RunID `json:"queuedRunId"`
	Text            string       `json:"text"`
	Truncated       bool         `json:"truncated"`
	Held            bool         `json:"held"`
	FreshContext    bool         `json:"freshContext,omitempty"`
	RequiresOutput  bool         `json:"requiresOutput,omitempty"`
	AttachmentCount int          `json:"attachmentCount,omitempty"`
}

func queuedRunEntry(run domain.Run, message domain.ConversationMessage, limit int) queueEntry {
	text, next := textWindow(message.Text, 0, limit)
	return queueEntry{
		QueuedRunID: run.ID, Text: text, Truncated: next != nil, Held: run.QueueHeld,
		Automatic: run.IsAutomatic(), FreshContext: run.FreshContext,
		RequiresOutput: run.OutputSchema != nil, AttachmentCount: len(message.Attachments),
	}
}

func (b *toolkitBuilder) handleQueue(ctx context.Context, input queueInput) (any, error) {
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return nil, err
	}
	switch input.Action {
	case "list":
		proj, err := b.projection(ctx, tid)
		if err != nil {
			return nil, err
		}
		queued := proj.QueuedPrompts()
		start, end, next := pageBounds(len(queued), input.Cursor, input.Limit)
		messages := make(map[domain.MessageID]domain.ConversationMessage, len(proj.Messages))
		for _, m := range proj.Messages {
			messages[m.ID] = m
		}
		items := make([]queueEntry, 0, end-start)
		for _, r := range queued[start:end] {
			items = append(items, queuedRunEntry(r, messages[r.UserMessageID], 1000))
		}
		return map[string]any{"items": items, "nextCursor": next}, nil
	case "read":
		proj, err := b.projection(ctx, tid)
		if err != nil {
			return nil, err
		}
		for _, r := range proj.QueuedPrompts() {
			if string(r.ID) == input.QueuedRunID {
				for _, message := range proj.Messages {
					if message.ID == r.UserMessageID {
						return queuedRunEntry(r, message, 16000), nil
					}
				}
			}
		}
		return nil, failf(ErrCodeRunNotFound, "queued run %q not found", input.QueuedRunID)
	case "edit":
		if _, err := b.callerCeiling(ctx, tid); err != nil {
			return nil, err
		}
		rec, err := b.backend.Engine.Dispatch(ctx, domain.QueuedRunEditCommand{
			BaseCommand: domain.NewBaseCommand(tid, domain.CmdQueuedRunEdit),
			RunID:       domain.RunID(input.QueuedRunID),
			Text:        input.Text,
		})
		return map[string]any{"sequence": rec.ResultSequence}, mapOrchestratorError(err)
	case "cancel":
		if _, err := b.callerCeiling(ctx, tid); err != nil {
			return nil, err
		}
		rec, err := b.backend.Engine.Dispatch(ctx, domain.QueuedRunCancelCommand{
			BaseCommand: domain.NewBaseCommand(tid, domain.CmdQueuedRunCancel),
			RunID:       domain.RunID(input.QueuedRunID),
		})
		return map[string]any{"sequence": rec.ResultSequence}, mapOrchestratorError(err)
	case "reorder":
		if _, err := b.callerCeiling(ctx, tid); err != nil {
			return nil, err
		}
		var before *domain.RunID
		if input.BeforeRunID != nil && *input.BeforeRunID != "" {
			id := domain.RunID(*input.BeforeRunID)
			before = &id
		}
		rec, err := b.backend.Engine.Dispatch(ctx, domain.QueuedRunReorderCommand{
			BaseCommand: domain.NewBaseCommand(tid, domain.CmdQueuedRunReorder),
			RunID:       domain.RunID(input.QueuedRunID),
			BeforeRunID: before,
		})
		return map[string]any{"sequence": rec.ResultSequence}, mapOrchestratorError(err)
	case "promote_to_steer":
		if _, err := b.callerCeiling(ctx, tid); err != nil {
			return nil, err
		}
		rec, err := b.backend.Engine.Dispatch(ctx, domain.QueuedRunPromoteToSteerCommand{
			BaseCommand: domain.NewBaseCommand(tid, domain.CmdQueuedRunPromoteToSteer),
			QueuedRunID: domain.RunID(input.QueuedRunID),
			TargetRunID: domain.RunID(input.TargetRunID),
		})
		return map[string]any{"sequence": rec.ResultSequence}, mapOrchestratorError(err)
	default:
		return nil, failf(ErrCodeInvalidRequest, "unknown queue action %q", input.Action)
	}
}

type pendingRequestInput struct {
	Action    string                  `json:"action"`
	ThreadID  string                  `json:"threadId,omitempty"`
	RequestID string                  `json:"requestId,omitempty"`
	Answers   domain.UserInputAnswers `json:"answers,omitempty" jsonschema:"Question IDs from read mapped to a string or a list of selections for a multi-select question."`
}

func (b *toolkitBuilder) handlePendingRequest(ctx context.Context, input pendingRequestInput) (any, error) {
	proj, err := b.targetProjection(ctx, input.ThreadID)
	if err != nil {
		return nil, err
	}
	tid := proj.Thread.ID
	switch input.Action {
	case "list":
		ids := []domain.RuntimeRequestID{}
		for _, req := range proj.RuntimeRequests {
			if req.Status == domain.RuntimeRequestPending && req.Kind == domain.RequestKindUserInput {
				ids = append(ids, req.ID)
			}
		}
		return map[string]any{"requestIds": ids}, nil
	case "read":
		for _, req := range proj.RuntimeRequests {
			if string(req.ID) == input.RequestID && req.Kind == domain.RequestKindUserInput {
				return map[string]any{"requestId": req.ID, "status": req.Status, "questions": req.Questions}, nil
			}
		}
		return nil, failf(ErrCodeInvalidRequest, "pending question %q not found", input.RequestID)
	case "respond":
		var target *domain.RuntimeRequest
		for i := range proj.RuntimeRequests {
			if string(proj.RuntimeRequests[i].ID) == input.RequestID {
				target = &proj.RuntimeRequests[i]
				break
			}
		}
		if target == nil || target.Kind != domain.RequestKindUserInput || target.Status != domain.RuntimeRequestPending {
			return nil, fail(ErrCodeCapabilityDenied, "only pending user questions can be answered via xo_pending_request")
		}
		ceiling, err := b.callerCeiling(ctx, tid)
		if err != nil {
			return nil, err
		}
		if err := checkAnswers(target.Questions, input.Answers); err != nil {
			return nil, err
		}
		rec, err := b.backend.Engine.Dispatch(ctx, domain.RuntimeRequestRespondCommand{
			BaseCommand:       domain.NewBaseCommand(tid, domain.CmdRuntimeRequestRespond),
			RequestID:         target.ID,
			SenderThreadID:    &b.scope.ThreadID,
			PermissionCeiling: ceiling,
			Answers:           input.Answers,
		})
		return map[string]any{"sequence": rec.ResultSequence}, mapOrchestratorError(err)
	default:
		return nil, failf(ErrCodeInvalidRequest, "unknown pending_request action %q", input.Action)
	}
}

func checkAnswers(questions []domain.UserInputQuestion, answers domain.UserInputAnswers) error {
	if len(answers) == 0 {
		return fail(ErrCodeInvalidRequest, "provide answers keyed by question ID")
	}
	for id, value := range answers {
		i := slices.IndexFunc(questions, func(q domain.UserInputQuestion) bool { return q.ID == id })
		if i < 0 {
			return failf(ErrCodeInvalidRequest, "unknown question ID %q", id)
		}
		q := questions[i]
		values := provider.AnswerStrings(value)
		if len(values) > 1 && !q.MultiSelect {
			return failf(ErrCodeInvalidRequest, "question %q accepts one answer", id)
		}
		for _, answer := range values {
			if strings.TrimSpace(answer) == "" {
				return failf(ErrCodeInvalidRequest, "empty answer for %q", id)
			}
			if len(q.Options) > 0 && !q.AllowCustomAnswer && !slices.ContainsFunc(q.Options, func(opt domain.UserInputQuestionOption) bool { return opt.Label == answer || opt.Value == answer }) {
				return failf(ErrCodeInvalidRequest, "choose a listed option for %q", id)
			}
		}
	}
	for _, q := range questions {
		if q.Required && answers[q.ID] == nil {
			return failf(ErrCodeInvalidRequest, "missing answer for %q", q.ID)
		}
	}
	return nil
}

type threadConfigureInput struct {
	ThreadID       string                 `json:"threadId,omitempty"`
	ModelSelection *domain.ModelSelection `json:"modelSelection,omitempty"`
}

func (b *toolkitBuilder) handleThreadConfigure(ctx context.Context, input threadConfigureInput) (any, error) {
	proj, err := b.targetProjection(ctx, input.ThreadID)
	if err != nil {
		return nil, err
	}
	tid := proj.Thread.ID
	if input.ModelSelection == nil {
		return map[string]any{
			"threadId":           proj.Thread.ID,
			"providerInstanceId": proj.Thread.ProviderInstanceID,
			"modelSelection":     proj.Thread.ModelSelection,
			"runtimeMode":        proj.Thread.RuntimeMode,
			"interactionMode":    proj.Thread.InteractionMode,
		}, nil
	}
	selection := orchestrator.InheritModelSelection(*input.ModelSelection, proj.Thread.ModelSelection)
	caller, err := b.resolveCallerThread(ctx)
	if err != nil {
		return nil, err
	}
	if err := assertModeCeiling(caller, proj.Thread.RuntimeMode, proj.Thread.InteractionMode); err != nil {
		return nil, err
	}
	if err := b.checkModelOptions(ctx, caller, selection, input.ModelSelection.Options); err != nil {
		return nil, err
	}
	if selection.InstanceID != proj.Thread.ProviderInstanceID {
		sw, err := b.backend.Engine.Transfers.SwitchProvider(ctx, domain.ProviderSwitchCommand{
			BaseCommand:    domain.NewBaseCommand(tid, domain.CmdProviderSwitch),
			ModelSelection: selection,
		})
		return map[string]any{"sequence": sw.Receipt.ResultSequence}, err
	}
	rec, err := b.backend.Engine.Dispatch(ctx, domain.ThreadModelSelectionSetCommand{
		BaseCommand:    domain.NewBaseCommand(tid, domain.CmdThreadModelSelectionSet),
		ModelSelection: selection,
	})
	return map[string]any{"sequence": rec.ResultSequence}, mapOrchestratorError(err)
}

type threadTransferInput struct {
	Action         string                        `json:"action"`
	ThreadID       string                        `json:"threadId,omitempty"`
	SourcePoint    *domain.ThreadForkSourcePoint `json:"sourcePoint,omitempty"`
	TargetThreadID string                        `json:"targetThreadId,omitempty"`
	Title          string                        `json:"title,omitempty"`
}

func (b *toolkitBuilder) handleThreadTransfer(ctx context.Context, input threadTransferInput) (any, error) {
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return nil, err
	}
	switch input.Action {
	case "fork":
		if input.TargetThreadID != "" {
			return nil, fail(ErrCodeInvalidRequest, "fork creates a new thread. targetThreadId only checks a merge_back destination")
		}
		if err := forbidSubagent(b.scope, "xo_thread_transfer fork"); err != nil {
			return nil, err
		}
		ceiling, err := b.callerCeiling(ctx, tid)
		if err != nil {
			return nil, err
		}
		sp := domain.ThreadForkSourcePoint{Type: "latest_stable"}
		if input.SourcePoint != nil {
			sp = *input.SourcePoint
		}
		res, err := b.backend.Engine.Transfers.ForkThread(ctx, domain.ThreadForkCommand{
			BaseCommand:       domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: tid, Type: domain.CmdThreadFork},
			SourceThreadID:    tid,
			PermissionCeiling: ceiling,
			SourcePoint:       sp,
			Title:             input.Title,
			CreatedBy:         domain.ActorAgent,
			CreationSource:    domain.CreationSourceProvider,
		})
		return map[string]any{"sequence": res.Receipt.ResultSequence, "targetThreadId": res.TargetThreadID}, err
	case "merge_back":
		fork, err := b.projection(ctx, tid)
		if err != nil {
			return nil, err
		}
		parent := fork.Thread.Lineage.ParentThreadID
		if parent == nil || input.TargetThreadID != "" && *parent != domain.ThreadID(input.TargetThreadID) {
			return nil, fail(ErrCodeInvalidRequest, "merge_back can only send a fork to its original parent")
		}
		if _, err := b.callerCeiling(ctx, *parent); err != nil {
			return nil, err
		}
		if input.SourcePoint != nil && (input.SourcePoint.Type == "checkpoint" || input.SourcePoint.Type == "run" && input.SourcePoint.RunID == "") {
			return nil, fail(ErrCodeInvalidRequest, "merge_back needs latest_stable or a run with runId")
		}
		var runID *domain.RunID
		if input.SourcePoint != nil && input.SourcePoint.RunID != "" {
			r := input.SourcePoint.RunID
			runID = &r
		}
		res, err := b.backend.Engine.Transfers.MergeBackThread(ctx, domain.ThreadMergeBackCommand{
			BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: tid, Type: domain.CmdThreadMergeBack},
			SourceRunID: runID,
		})
		return map[string]any{"sequence": res.Receipt.ResultSequence, "targetThreadId": res.TargetThreadID}, err
	case "status":
		proj, err := b.projection(ctx, tid)
		if err != nil {
			return nil, err
		}
		transfers := make([]map[string]any, 0, len(proj.ContextTransfers))
		for _, tr := range proj.ContextTransfers {
			transfers = append(transfers, map[string]any{
				"id":             tr.ID,
				"sourceThreadId": tr.SourceThreadID,
				"targetThreadId": tr.TargetThreadID,
				"status":         tr.Status,
			})
		}
		return map[string]any{"transfers": transfers}, nil
	default:
		return nil, failf(ErrCodeInvalidRequest, "unknown transfer action %q", input.Action)
	}
}

const maxThreadSearchResults = 50

type threadSearchInput struct {
	Query     string `json:"query"`
	ProjectID string `json:"projectId,omitempty"`
	Limit     int    `json:"limit,omitempty"`
}

func (b *toolkitBuilder) handleThreadSearch(ctx context.Context, input threadSearchInput) (any, error) {
	pid := domain.ProjectID(input.ProjectID)
	if pid == "" {
		pid = b.scope.ProjectID
	}
	matches, err := b.backend.Engine.Threads.SearchThreads(ctx, input.Query, pid, clampPositiveInt(input.Limit, 20, maxThreadSearchResults))
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	out := make([]map[string]any, 0, len(matches))
	for _, m := range matches {
		item := map[string]any{
			"threadId":  m.ThreadID,
			"projectId": m.ProjectID,
			"title":     m.Title,
			"link":      formatThreadLink(m.ThreadID),
			"source":    m.Source,
			"snippet":   m.Snippet,
		}
		if m.MessageCreatedAt != nil {
			item["messageCreatedAt"] = m.MessageCreatedAt
		}
		out = append(out, item)
	}
	return map[string]any{"currentThreadId": optionalString(b.scope.ThreadID), "matches": out}, nil
}

type submitOutputInput struct {
	JSON string `json:"json"`
}

type submitOutputResult struct {
	RunID domain.RunID `json:"runId"`
}

func (b *toolkitBuilder) handleSubmitOutput(ctx context.Context, input submitOutputInput) (submitOutputResult, error) {
	if err := requireThreadScope(b.scope, "xo_submit_output"); err != nil {
		return submitOutputResult{}, err
	}
	runID, err := b.backend.Engine.Runs.SubmitValidatedRunOutput(ctx, b.scope.ThreadID, input.JSON)
	return submitOutputResult{RunID: runID}, err
}

type goalInput struct {
	Action  string `json:"action,omitempty"`
	Summary string `json:"summary,omitempty"`
}

type goalOutput struct {
	HasGoal        bool                    `json:"hasGoal"`
	Criteria       string                  `json:"criteria,omitempty"`
	Status         domain.ThreadGoalStatus `json:"status,omitempty"`
	CompletedTurns int                     `json:"completedTurns,omitempty"`
	MaxTurns       int                     `json:"maxTurns,omitempty"`
	Summary        string                  `json:"summary,omitempty"`
	UpdatedAt      *time.Time              `json:"updatedAt,omitempty"`
	Sequence       int64                   `json:"sequence,omitempty"`
}

func goalOutputFrom(goal *domain.ThreadGoal, seq int64) goalOutput {
	if goal == nil {
		return goalOutput{HasGoal: false, Sequence: seq}
	}
	updatedAt := goal.UpdatedAt
	return goalOutput{
		HasGoal:        true,
		Criteria:       goal.Criteria,
		Status:         goal.Status,
		CompletedTurns: goal.CompletedTurns,
		MaxTurns:       goal.EffectiveMaxTurns(),
		Summary:        goal.Summary,
		UpdatedAt:      &updatedAt,
		Sequence:       seq,
	}
}

func (b *toolkitBuilder) handleGoal(ctx context.Context, input goalInput) (goalOutput, error) {
	if err := requireThreadScope(b.scope, "xo_goal"); err != nil {
		return goalOutput{}, err
	}
	tid := b.scope.ThreadID
	action := strings.ToLower(strings.TrimSpace(input.Action))
	if action == "" {
		action = "read"
	}
	switch action {
	case "read":
		proj, err := b.projection(ctx, tid)
		if err != nil {
			return goalOutput{}, err
		}
		return goalOutputFrom(proj.Thread.Goal, 0), nil
	case "complete", "blocked":
		summary := strings.TrimSpace(input.Summary)
		if summary == "" {
			return goalOutput{}, failf(ErrCodeInvalidRequest, "xo_goal %s requires a non-empty summary", action)
		}
		cmdAction := domain.ThreadGoalActionComplete
		if action == "blocked" {
			cmdAction = domain.ThreadGoalActionBlock
		}
		rec, err := b.backend.Engine.Dispatch(ctx, domain.ThreadGoalUpdateCommand{
			BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadGoalUpdate),
			Action:      cmdAction,
			Summary:     summary,
		})
		if err != nil {
			return goalOutput{}, mapOrchestratorError(err)
		}
		proj, err := b.projection(ctx, tid)
		if err != nil {
			return goalOutput{}, err
		}
		return goalOutputFrom(proj.Thread.Goal, rec.ResultSequence), nil
	default:
		return goalOutput{}, failf(ErrCodeInvalidRequest, "unknown xo_goal action %q (use read, complete, or blocked)", input.Action)
	}
}

func (b *toolkitBuilder) assertMayRunSettleScripts(ctx context.Context, tid domain.ThreadID) error {
	proj, err := b.projection(ctx, tid)
	if err != nil {
		return err
	}
	project, _, err := b.backend.Store.Projects().Get(ctx, proj.Thread.ProjectID, true)
	if err != nil {
		return mapOrchestratorError(err)
	}
	repoCfg, repoHash, repoFound, err := config.LoadRepoConfig(project.WorkspaceRoot)
	if err != nil {
		return requireHostAccessCaller(ctx, b.backend, b.scope, "xo_thread_organize settle with project settle scripts")
	}
	merged := config.MergeProjectScripts(repoCfg.ToProjectScripts(), project.Scripts)
	trusted := !repoFound || repoHash == "" || (project.TrustedRepoScripts != nil && project.TrustedRepoScripts.ScriptsHash == repoHash)
	hasEffectiveSettle := slices.ContainsFunc(merged, func(script config.ResolvedProjectScript) bool {
		return script.Settle && (script.Source != config.TierRepo || trusted)
	})
	if !hasEffectiveSettle {
		return nil
	}
	return requireHostAccessCaller(ctx, b.backend, b.scope, "xo_thread_organize settle with project settle scripts")
}
