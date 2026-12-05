package mcpserver

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
)

func (b *toolkitBuilder) registerThreadTools() {
	addTypedTool(b, &mcp.Tool{
		Name:        "xo_thread_organize",
		Description: "Pin, snooze, settle, archive, or mark a thread unread. Omit threadId for this thread. snooze needs snoozedUntil. Settling this thread applies at turn end.",
		Annotations: writeAnnotations(true),
	}, true, b.handleThreadOrganize)

	addTypedTool(b, &mcp.Tool{
		Name:        "xo_queue",
		Description: "Manage a thread's queued messages. Actions: list, read, edit, cancel, reorder, promote_to_steer.",
		Annotations: writeAnnotations(true),
	}, true, b.handleQueue)

	addTypedTool(b, &mcp.Tool{
		Name:        "xo_pending_request",
		Description: "Pending user questions in a thread. list: their ids (approvals are not listed). read: one by requestId. respond: answer one with answers; cannot approve permission requests.",
		Annotations: writeAnnotations(true),
	}, true, b.handlePendingRequest)

	addTypedTool(b, &mcp.Tool{
		Name:        "xo_thread_configure",
		Description: "Read a thread's provider, model, and modes, or set its provider, model, and options with modelSelection. Permission modes stay.",
		Annotations: writeAnnotations(true),
	}, true, b.handleThreadConfigure)

	addTypedTool(b, &mcp.Tool{
		Name:        "xo_thread_transfer",
		Description: "Move context between threads. Actions: fork, merge_back, status.",
		Annotations: writeAnnotations(true),
	}, true, b.handleThreadTransfer)

	addTypedTool(b, &mcp.Tool{
		Name:        "xo_thread_search",
		Description: "Search active threads by title, branch, PR, project, then message text. Skips subagent threads.",
		Annotations: readOnlyAnnotations(),
	}, !b.scope.IsSubagent, b.handleThreadSearch)

	addTypedTool(b, &mcp.Tool{
		Name:        "xo_submit_output",
		Description: "Return this turn's result as JSON data matching the run's outputSchema.",
		Annotations: readOnlyAnnotations(),
	}, b.scope.ThreadID != "", b.handleSubmitOutput)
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
	switch input.Action {
	case "pin", "unpin":
		rec, err := b.backend.Engine.SetThreadPinned(ctx, orchestrator.SetThreadPinnedInput{
			CommandID: domain.NewCommandID(),
			ThreadID:  tid,
			Pinned:    input.Action == "pin",
		})
		return threadOrganizeOutput{Sequence: rec.ResultSequence}, mapOrchestratorError(err)
	case "snooze":
		ts, err := time.Parse(time.RFC3339, strings.TrimSpace(input.SnoozedUntil))
		if err != nil {
			return threadOrganizeOutput{}, fail(ErrCodeInvalidRequest, "snooze requires RFC3339 snoozedUntil")
		}
		rec, err := b.backend.Engine.SnoozeThread(ctx, tid, &ts)
		return threadOrganizeOutput{Sequence: rec.ResultSequence}, mapOrchestratorError(err)
	case "unsnooze":
		rec, err := b.backend.Engine.SnoozeThread(ctx, tid, nil)
		return threadOrganizeOutput{Sequence: rec.ResultSequence}, mapOrchestratorError(err)
	case "settle":
		if err := b.assertMayRunSettleScripts(ctx, tid); err != nil {
			return threadOrganizeOutput{}, err
		}
		if tid == b.scope.ThreadID {
			if _, err := b.backend.Engine.SetThreadPendingSettle(ctx, tid, true); err != nil {
				return threadOrganizeOutput{}, mapOrchestratorError(err)
			}
			return threadOrganizeOutput{SettlesWhenTurnEnds: true}, nil
		}
		rec, err := b.backend.Engine.SetThreadSettled(ctx, orchestrator.SetThreadSettledInput{
			CommandID: domain.NewCommandID(),
			ThreadID:  tid,
			Settled:   true,
		})
		return threadOrganizeOutput{Sequence: rec.ResultSequence}, mapOrchestratorError(err)
	case "unsettle":
		rec, err := b.backend.Engine.SetThreadSettled(ctx, orchestrator.SetThreadSettledInput{
			CommandID: domain.NewCommandID(),
			ThreadID:  tid,
			Settled:   false,
		})
		return threadOrganizeOutput{Sequence: rec.ResultSequence}, mapOrchestratorError(err)
	case "archive":
		rec, err := b.backend.Engine.ArchiveThread(ctx, domain.ThreadArchiveCommand{
			BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: tid, Type: domain.CmdThreadArchive},
		})
		return threadOrganizeOutput{Sequence: rec.ResultSequence}, mapOrchestratorError(err)
	case "unarchive":
		rec, err := b.backend.Engine.UnarchiveThread(ctx, domain.ThreadUnarchiveCommand{
			BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: tid, Type: domain.CmdThreadUnarchive},
		})
		return threadOrganizeOutput{Sequence: rec.ResultSequence}, mapOrchestratorError(err)
	case "mark_unread":
		rec, err := b.backend.Engine.MarkThreadUnread(ctx, tid)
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
	QueuedRunID domain.RunID `json:"queuedRunId"`
	Text        string       `json:"text"`
	Truncated   bool         `json:"truncated"`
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
		items := []queueEntry{}
		for _, r := range proj.Runs {
			if r.Status != domain.RunStatusQueued {
				continue
			}
			text := ""
			for _, m := range proj.Messages {
				if m.ID == r.UserMessageID {
					text = m.Text
					break
				}
			}
			truncated := false
			if len(text) > 16000 {
				text = text[:16000]
				truncated = true
			}
			items = append(items, queueEntry{QueuedRunID: r.ID, Text: text, Truncated: truncated})
		}
		limit := clampPositiveInt(input.Limit, 50, 100)
		start := min(max(input.Cursor, 0), len(items))
		end := min(start+limit, len(items))
		var next *int
		if end < len(items) {
			next = &end
		}
		return map[string]any{"items": items[start:end], "nextCursor": next}, nil
	case "read":
		proj, err := b.projection(ctx, tid)
		if err != nil {
			return nil, err
		}
		for _, r := range proj.Runs {
			if string(r.ID) != input.QueuedRunID || r.Status != domain.RunStatusQueued {
				continue
			}
			text := ""
			for _, m := range proj.Messages {
				if m.ID == r.UserMessageID {
					text = m.Text
					break
				}
			}
			truncated := false
			if len(text) > 16000 {
				text = text[:16000]
				truncated = true
			}
			return queueEntry{QueuedRunID: r.ID, Text: text, Truncated: truncated}, nil
		}
		return nil, failf(ErrCodeRunNotFound, "queued run %q not found", input.QueuedRunID)
	case "edit":
		if _, err := b.callerCeiling(ctx, tid); err != nil {
			return nil, err
		}
		rec, err := b.backend.Engine.EditQueuedRun(ctx, domain.QueuedRunEditCommand{
			BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: tid, Type: domain.CmdQueuedRunEdit},
			RunID:       domain.RunID(input.QueuedRunID),
			Text:        input.Text,
		})
		return map[string]any{"sequence": rec.ResultSequence}, mapOrchestratorError(err)
	case "cancel":
		rec, err := b.backend.Engine.CancelQueuedRun(ctx, domain.QueuedRunCancelCommand{
			BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: tid, Type: domain.CmdQueuedRunCancel},
			RunID:       domain.RunID(input.QueuedRunID),
		})
		return map[string]any{"sequence": rec.ResultSequence}, mapOrchestratorError(err)
	case "reorder":
		var before *domain.RunID
		if input.BeforeRunID != nil && *input.BeforeRunID != "" {
			id := domain.RunID(*input.BeforeRunID)
			before = &id
		}
		rec, err := b.backend.Engine.ReorderQueuedRun(ctx, domain.QueuedRunReorderCommand{
			BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: tid, Type: domain.CmdQueuedRunReorder},
			RunID:       domain.RunID(input.QueuedRunID),
			BeforeRunID: before,
		})
		return map[string]any{"sequence": rec.ResultSequence}, mapOrchestratorError(err)
	case "promote_to_steer":
		if _, err := b.callerCeiling(ctx, tid); err != nil {
			return nil, err
		}
		rec, err := b.backend.Engine.PromoteQueuedRunToSteer(ctx, domain.QueuedRunPromoteToSteerCommand{
			BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: tid, Type: domain.CmdQueuedRunPromoteToSteer},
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
	Answers   domain.UserInputAnswers `json:"answers,omitempty"`
}

func (b *toolkitBuilder) handlePendingRequest(ctx context.Context, input pendingRequestInput) (any, error) {
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return nil, err
	}
	proj, err := b.projection(ctx, tid)
	if err != nil {
		return nil, err
	}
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
		if target == nil || target.Kind != domain.RequestKindUserInput {
			return nil, fail(ErrCodeCapabilityDenied, "only pending user questions can be answered via xo_pending_request")
		}
		if _, err := b.callerCeiling(ctx, tid); err != nil {
			return nil, err
		}
		rec, err := b.backend.Engine.RespondRuntimeRequest(ctx, domain.RuntimeRequestRespondCommand{
			BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: tid, Type: domain.CmdRuntimeRequestRespond},
			RequestID:   target.ID,
			Answers:     input.Answers,
		})
		return map[string]any{"sequence": rec.ResultSequence}, mapOrchestratorError(err)
	default:
		return nil, failf(ErrCodeInvalidRequest, "unknown pending_request action %q", input.Action)
	}
}

type threadConfigureInput struct {
	ThreadID       string                 `json:"threadId,omitempty"`
	ModelSelection *domain.ModelSelection `json:"modelSelection,omitempty"`
}

func (b *toolkitBuilder) handleThreadConfigure(ctx context.Context, input threadConfigureInput) (any, error) {
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return nil, err
	}
	proj, err := b.projection(ctx, tid)
	if err != nil {
		return nil, err
	}
	if input.ModelSelection == nil {
		return map[string]any{
			"threadId":           proj.Thread.ID,
			"providerInstanceId": proj.Thread.ProviderInstanceID,
			"modelSelection":     proj.Thread.ModelSelection,
			"runtimeMode":        proj.Thread.RuntimeMode,
			"interactionMode":    proj.Thread.InteractionMode,
		}, nil
	}
	if b.scope.ThreadID != "" {
		caller, err := b.projection(ctx, b.scope.ThreadID)
		if err != nil {
			return nil, err
		}
		instance := cmp.Or(input.ModelSelection.InstanceID, proj.Thread.ProviderInstanceID)
		if err := b.assertNoModeOptions(ctx, caller.Thread, instance, input.ModelSelection.Options); err != nil {
			return nil, err
		}
	}
	if input.ModelSelection.InstanceID != "" && input.ModelSelection.InstanceID != proj.Thread.ProviderInstanceID {
		sw, err := b.backend.Engine.SwitchProvider(ctx, domain.ProviderSwitchCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: domain.NewCommandID(),
				ThreadID:  tid,
				Type:      domain.CmdProviderSwitch,
			},
			ModelSelection: *input.ModelSelection,
		})
		if err != nil {
			return nil, mapOrchestratorError(err)
		}
		return map[string]any{"sequence": sw.Receipt.ResultSequence}, nil
	}
	rec, err := b.backend.Engine.UpdateRuntimePolicy(ctx, orchestrator.UpdateRuntimePolicyInput{
		CommandID:      domain.NewCommandID(),
		ThreadID:       tid,
		ModelSelection: input.ModelSelection,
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
		if err := forbidSubagent(b.scope, "xo_thread_transfer fork"); err != nil {
			return nil, err
		}
		sp := domain.ThreadForkSourcePoint{Type: "latest_stable"}
		if input.SourcePoint != nil {
			sp = *input.SourcePoint
		}
		res, err := b.backend.Engine.ForkThread(ctx, domain.ThreadForkCommand{
			BaseCommand:    domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: tid, Type: domain.CmdThreadFork},
			SourceThreadID: tid,
			SourcePoint:    sp,
			Title:          input.Title,
			CreatedBy:      domain.ActorAgent,
			CreationSource: domain.CreationSourceProvider,
		})
		if err != nil {
			return nil, mapOrchestratorError(err)
		}
		return map[string]any{"sequence": res.Receipt.ResultSequence, "targetThreadId": res.TargetThreadID}, nil
	case "merge_back":
		var runID *domain.RunID
		if input.SourcePoint != nil && input.SourcePoint.RunID != "" {
			r := input.SourcePoint.RunID
			runID = &r
		}
		res, err := b.backend.Engine.MergeBackThread(ctx, domain.ThreadMergeBackCommand{
			BaseCommand: domain.BaseCommand{CommandID: domain.NewCommandID(), ThreadID: tid, Type: domain.CmdThreadMergeBack},
			SourceRunID: runID,
		})
		if err != nil {
			return nil, mapOrchestratorError(err)
		}
		return map[string]any{"sequence": res.Receipt.ResultSequence, "targetThreadId": res.TargetThreadID}, nil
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
	matches, err := b.backend.Engine.SearchThreads(ctx, input.Query, pid, clampPositiveInt(input.Limit, 20, 100))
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
	var cur *domain.ThreadID
	if b.scope.ThreadID != "" {
		t := b.scope.ThreadID
		cur = &t
	}
	return map[string]any{"currentThreadId": cur, "matches": out}, nil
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
	runID, err := b.backend.Engine.SubmitValidatedRunOutput(ctx, b.scope.ThreadID, input.JSON)
	if err != nil {
		return submitOutputResult{}, mapOrchestratorError(err)
	}
	return submitOutputResult{RunID: runID}, nil
}

func (b *toolkitBuilder) assertMayRunSettleScripts(ctx context.Context, tid domain.ThreadID) error {
	proj, err := b.projection(ctx, tid)
	if err != nil {
		return err
	}
	project, _, err := b.backend.Engine.Store().Projects().Get(ctx, proj.Thread.ProjectID, true)
	if err != nil {
		return mapOrchestratorError(err)
	}
	if !slices.ContainsFunc(project.Scripts, func(script domain.ProjectScript) bool { return script.Settle }) {
		return nil
	}
	return requireHostAccessCaller(ctx, b.backend, b.scope, "xo_thread_organize settle with project settle scripts")
}
