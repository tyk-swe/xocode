package orchestrator

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
)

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

func (e *Engine) SetThreadPendingSettle(ctx context.Context, threadID domain.ThreadID, pending bool) (domain.CommandReceipt, error) {
	return e.amendThread(ctx, threadID, domain.NewCommandID(), domain.CmdThreadPendingSettleSet, func(change *threadChange) error {
		if change.proj.Thread.DeletedAt != nil {
			return ErrThreadDeleted
		}
		return change.emit(domain.EventThreadPendingSettleUpdated, ThreadPendingSettleUpdatedPayload{
			PendingSettle: pending,
		}, nil, nil)
	})
}

func (e *Engine) SnoozeThread(ctx context.Context, threadID domain.ThreadID, until *time.Time) (domain.CommandReceipt, error) {
	return e.amendThread(ctx, threadID, domain.NewCommandID(), domain.CmdThreadSnoozeSet, func(change *threadChange) error {
		if change.proj.Thread.DeletedAt != nil {
			return ErrThreadDeleted
		}
		return change.emit(domain.EventThreadSnoozedUpdated, ThreadSnoozedUpdatedPayload{
			SnoozedUntil: until,
		}, nil, nil)
	})
}

func (e *Engine) MarkThreadUnread(ctx context.Context, threadID domain.ThreadID) (domain.CommandReceipt, error) {
	return e.amendThread(ctx, threadID, domain.NewCommandID(), domain.CmdThreadMarkUnread, func(change *threadChange) error {
		if change.proj.Thread.DeletedAt != nil {
			return ErrThreadDeleted
		}
		return change.emit(domain.EventThreadUnreadMarked, struct{}{}, nil, nil)
	})
}

func (e *Engine) SyncThreadBranch(ctx context.Context, threadID domain.ThreadID, worktreePath, from, to string) error {
	_, err := e.amendThread(ctx, threadID, domain.NewCommandID(), domain.CmdThreadBranchSync, func(change *threadChange) error {
		thread := change.proj.Thread
		if thread.DeletedAt != nil || thread.WorktreePath != worktreePath || thread.Branch != from {
			return nil
		}
		return change.emit(domain.EventThreadBranchSynced, ThreadBranchSyncedPayload{Branch: to}, nil, nil)
	})
	return err
}

func (e *Engine) UpdateThreadTags(ctx context.Context, threadID domain.ThreadID, tags []string) (domain.CommandReceipt, error) {
	return e.amendThread(ctx, threadID, domain.NewCommandID(), domain.CmdThreadTagsUpdate, func(change *threadChange) error {
		if change.proj.Thread.DeletedAt != nil {
			return ErrThreadDeleted
		}
		return change.emit(domain.EventThreadTagsUpdated, ThreadTagsUpdatedPayload{Tags: tags}, nil, nil)
	})
}

func (e *Engine) SetBackgroundWait(ctx context.Context, threadID domain.ThreadID, taskIDs []string, waiting bool) (domain.CommandReceipt, error) {
	return e.amendThread(ctx, threadID, domain.NewCommandID(), domain.CmdThreadBackgroundWaitSet, func(change *threadChange) error {
		if change.proj.Thread.DeletedAt != nil {
			return ErrThreadDeleted
		}
		current := slices.Clone(change.proj.Thread.BackgroundWaits)
		if waiting {
			for _, id := range taskIDs {
				id = strings.TrimSpace(id)
				if id == "" {
					continue
				}
				idx := slices.IndexFunc(current, func(t domain.BackgroundWaitTask) bool { return t.TaskID == id })
				if idx >= 0 {
					current[idx].Awaited = true
				} else {
					current = append(current, domain.BackgroundWaitTask{
						TaskID:  id,
						Kind:    "background_task",
						Awaited: true,
					})
				}
			}
		} else {
			current = slices.DeleteFunc(current, func(t domain.BackgroundWaitTask) bool {
				return slices.Contains(taskIDs, t.TaskID)
			})
		}
		return change.emit(domain.EventThreadBackgroundWaitsUpdated, ThreadBackgroundWaitsUpdatedPayload{
			BackgroundWaits: current,
		}, nil, nil)
	})
}

func (e *Engine) SendToUser(ctx context.Context, threadID domain.ThreadID, markdown string) (domain.TurnItemID, error) {
	text := strings.TrimSpace(markdown)
	if text == "" {
		return "", fmt.Errorf("%w: message must not be empty", ErrCommandRejected)
	}
	if len(text) > 4000 {
		return "", fmt.Errorf("%w: message exceeds 4000 characters", ErrCommandRejected)
	}
	itemID := domain.NewTurnItemID()
	_, err := e.amendThread(ctx, threadID, domain.NewCommandID(), domain.CmdThreadSendToUser, func(change *threadChange) error {
		if change.proj.Thread.DeletedAt != nil {
			return ErrThreadDeleted
		}
		var runID *domain.RunID
		if active := e.policy.ActiveRun(change.proj); active != nil {
			id := active.ID
			runID = &id
		}
		return change.emitItem(domain.TurnItem{
			ID:        itemID,
			Type:      domain.TurnItemSendToUser,
			ThreadID:  threadID,
			RunID:     runID,
			Status:    domain.TurnItemStatusCompleted,
			Text:      text,
			Markdown:  text,
			CreatedBy: domain.ActorAgent,
			UpdatedAt: change.now,
		})
	})
	if err != nil {
		return "", err
	}
	return itemID, nil
}

func (e *Engine) SubmitValidatedRunOutput(ctx context.Context, threadID domain.ThreadID, rawJSON string) (domain.RunID, error) {
	proj, ok, err := e.GetThreadProjection(ctx, threadID)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", ErrThreadNotFound
	}
	active := e.policy.ActiveRun(&proj)
	if active == nil {
		return "", fmt.Errorf("%w: no active run on thread %s", ErrCommandRejected, threadID)
	}
	var parsed any
	if err := json.Unmarshal([]byte(rawJSON), &parsed); err != nil {
		return "", fmt.Errorf("%w: invalid JSON: %v", ErrCommandRejected, err)
	}
	if len(active.OutputSchema) > 0 {
		schemaBytes, err := json.Marshal(active.OutputSchema)
		if err != nil {
			return "", fmt.Errorf("encode run output schema: %w", err)
		}
		var schema jsonschema.Schema
		if err := json.Unmarshal(schemaBytes, &schema); err != nil {
			return "", fmt.Errorf("decode run output schema: %w", err)
		}
		resolved, err := schema.Resolve(nil)
		if err != nil {
			return "", fmt.Errorf("resolve run output schema: %w", err)
		}
		if err := resolved.Validate(parsed); err != nil {
			return "", fmt.Errorf("%w: output does not match schema: %v", ErrCommandRejected, err)
		}
	}
	_, err = e.handleRunOutputSubmit(ctx, domain.RunOutputSubmitCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.NewCommandID(),
			ThreadID:  threadID,
			Type:      domain.CmdRunOutputSubmit,
		},
		RunID: active.ID,
		Value: parsed,
	})
	if err != nil {
		return "", err
	}
	return active.ID, nil
}

func ComputeSubagentWorkState(task domain.Subagent, child *domain.ThreadProjection) (domain.SubagentWorkState, bool) {
	if child == nil {
		if task.IsRunningTask() {
			return domain.SubagentWorkWorking, false
		}
		return domain.SubagentWorkResultAvailable, false
	}
	active := (CommandPolicy{}).ActiveRun(child)
	hasRunningSubagents := len(child.RunningSubagents()) > 0
	hasQueued := slices.ContainsFunc(child.Runs, func(r domain.Run) bool { return isQueued(r) && !isHeld(r) })
	if active != nil || hasQueued {
		return domain.SubagentWorkWorking, hasRunningSubagents
	}
	if hasRunningSubagents {
		return domain.SubagentWorkWaitingForChildren, true
	}
	if task.IsRunningTask() {
		return domain.SubagentWorkWorking, false
	}
	return domain.SubagentWorkResultAvailable, false
}

type ThreadWaitOptions struct {
	ThreadID                  domain.ThreadID
	RunID                     domain.RunID
	Timeout                   time.Duration
	UntilDelegatedWorkSettled bool
	UntilOutput               bool
}

type ThreadWaitResult struct {
	ThreadID  domain.ThreadID
	RunID     *domain.RunID
	Status    string
	TimedOut  bool
	ResultRun *domain.Run
	Output    any
}

func (e *Engine) WaitForThread(ctx context.Context, opts ThreadWaitOptions) (ThreadWaitResult, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if timeout > 45*time.Second {
		timeout = 45 * time.Second
	}
	sub := e.Subscribe(opts.ThreadID)
	defer sub.Close()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	check := func() (ThreadWaitResult, bool, error) {
		proj, ok, err := e.GetThreadProjection(ctx, opts.ThreadID)
		if err != nil {
			return ThreadWaitResult{}, false, err
		}
		if !ok || proj.Thread.DeletedAt != nil {
			return ThreadWaitResult{}, false, ErrThreadNotFound
		}
		var target *domain.Run
		if opts.RunID != "" {
			target = findRun(&proj, opts.RunID)
			if target == nil {
				return ThreadWaitResult{}, false, fmt.Errorf("%w: run %s not found", ErrCommandRejected, opts.RunID)
			}
		} else if len(proj.Runs) > 0 {
			r := proj.Runs[len(proj.Runs)-1]
			target = &r
		}
		if target == nil {
			return ThreadWaitResult{ThreadID: opts.ThreadID, Status: "idle"}, true, nil
		}
		id := target.ID
		res := ThreadWaitResult{ThreadID: opts.ThreadID, RunID: &id, Status: string(target.Status)}
		if target.Output != nil {
			res.Output = target.Output.Value
		}
		if !domain.IsRunTerminal(target.Status) {
			return res, false, nil
		}
		if opts.UntilOutput && target.Output == nil {
			return res, false, nil
		}
		if opts.UntilDelegatedWorkSettled {
			if len(proj.RunningSubagents()) > 0 || len(proj.Thread.BackgroundWaits) > 0 {
				return res, false, nil
			}
			if e.policy.ActiveRun(&proj) != nil {
				return res, false, nil
			}
			if latest, ok := proj.LatestStartedRun(); ok {
				res.ResultRun = &latest
			}
		}
		return res, true, nil
	}

	for {
		res, done, err := check()
		if err != nil {
			return ThreadWaitResult{}, err
		}
		if done {
			return res, nil
		}
		select {
		case <-ctx.Done():
			return ThreadWaitResult{}, ctx.Err()
		case <-timer.C:
			res.TimedOut = true
			return res, nil
		case _, ok := <-sub.Events():
			if !ok {
				res.TimedOut = true
				return res, nil
			}
		}
	}
}

func (e *Engine) WaitForDelegatedTask(ctx context.Context, parentID domain.ThreadID, taskID domain.NodeID, timeout time.Duration) (bool, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if timeout > 45*time.Second {
		timeout = 45 * time.Second
	}
	parent, ok, err := e.GetThreadProjection(ctx, parentID)
	if err != nil || !ok {
		return false, cmp.Or(err, ErrThreadNotFound)
	}
	idx := slices.IndexFunc(parent.Subagents, func(s domain.Subagent) bool { return s.ID == taskID })
	if idx < 0 || parent.Subagents[idx].ChildThreadID == nil {
		return false, fmt.Errorf("%w: delegated task %s not found", ErrCommandRejected, taskID)
	}
	childID := *parent.Subagents[idx].ChildThreadID
	parentSub := e.Subscribe(parentID)
	defer parentSub.Close()
	childSub := e.Subscribe(childID)
	defer childSub.Close()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	isReady := func() (bool, error) {
		p, ok, err := e.GetThreadProjection(ctx, parentID)
		if err != nil || !ok {
			return true, err
		}
		i := slices.IndexFunc(p.Subagents, func(s domain.Subagent) bool { return s.ID == taskID })
		if i < 0 || !p.Subagents[i].IsRunningTask() {
			return true, nil
		}
		c, ok, err := e.GetThreadProjection(ctx, childID)
		if err != nil || !ok {
			return true, err
		}
		for _, req := range c.RuntimeRequests {
			if req.Status == domain.RuntimeRequestPending {
				return true, nil
			}
		}
		return false, nil
	}

	for {
		done, err := isReady()
		if err != nil {
			return false, err
		}
		if done {
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-timer.C:
			return true, nil
		case <-parentSub.Events():
		case <-childSub.Events():
		}
	}
}

type WorktreeHandoffInput struct {
	ThreadID           domain.ThreadID
	Branch             string
	BaseRef            string
	StartFromOrigin    bool
	RunSetupScript     bool
	ContinuationPrompt string
}

type SetupScriptStatus string

const (
	SetupScriptsNone      SetupScriptStatus = "no-script"
	SetupScriptsSkipped   SetupScriptStatus = "skipped"
	SetupScriptsSucceeded SetupScriptStatus = "succeeded"
	SetupScriptsFailed    SetupScriptStatus = "failed"
)

type WorktreeHandoffResult struct {
	WorktreePath      string
	Branch            string
	BaseRef           string
	StartedFromOrigin bool
	SetupScriptStatus SetupScriptStatus
	SetupScriptDetail string
	Continuation      string // "scheduled" | "skipped" | "failed"
	Delivery          string
}

func (e *Engine) HandoffThreadToWorktree(ctx context.Context, in WorktreeHandoffInput) (WorktreeHandoffResult, error) {
	e.handoffMu.Lock()
	if e.handoffActive[in.ThreadID] {
		e.handoffMu.Unlock()
		return WorktreeHandoffResult{}, fmt.Errorf("%w: worktree handoff already in progress", ErrCommandRejected)
	}
	e.handoffActive[in.ThreadID] = true
	e.handoffMu.Unlock()
	defer func() {
		e.handoffMu.Lock()
		delete(e.handoffActive, in.ThreadID)
		e.handoffMu.Unlock()
	}()

	proj, ok, err := e.GetThreadProjection(ctx, in.ThreadID)
	if err != nil {
		return WorktreeHandoffResult{}, err
	}
	if !ok || proj.Thread.DeletedAt != nil {
		return WorktreeHandoffResult{}, ErrThreadNotFound
	}
	if proj.Thread.IsIsolatedWorktree() {
		return WorktreeHandoffResult{}, fmt.Errorf("%w: thread is already in a worktree", ErrCommandRejected)
	}
	project, ok, err := e.store.Projects().Get(ctx, proj.Thread.ProjectID, false)
	if err != nil {
		return WorktreeHandoffResult{}, err
	}
	if !ok {
		return WorktreeHandoffResult{}, ErrProjectNotFound
	}
	baseRef := strings.TrimSpace(in.BaseRef)
	startedFromOrigin := false
	if baseRef == "" && in.StartFromOrigin {
		if originBase, err := checkpoint.ResolveOriginBaseBranch(ctx, project.WorkspaceRoot); err == nil && originBase != "" {
			baseRef = originBase
			startedFromOrigin = true
		}
	}
	if baseRef == "" {
		if head, err := checkpoint.HeadCommit(ctx, project.WorkspaceRoot); err == nil {
			baseRef = head
		}
	}
	ws, err := provisionThreadWorkspace(ctx, project, in.ThreadID, CreateThreadInput{
		CreateWorktree: true,
		Branch:         in.Branch,
		BaseBranch:     baseRef,
	})
	if err != nil {
		return WorktreeHandoffResult{}, err
	}
	if _, err := e.amendThread(ctx, in.ThreadID, domain.NewCommandID(), domain.CmdThreadWorktreeAttach, func(change *threadChange) error {
		b := ws.branch
		w := ws.worktreePath
		return change.emit(domain.EventThreadMetadataUpdated, ThreadMetadataUpdatedPayload{
			Branch:        &b,
			WorktreePath:  &w,
			WorktreeOwned: ws.owned,
		}, nil, nil)
	}); err != nil {
		_ = ws.discard(ctx)
		return WorktreeHandoffResult{}, err
	}
	_ = e.sessions.DetachThread(ctx, in.ThreadID)

	setupStatus, setupDetail := e.runHandoffSetup(ctx, in, ws.worktreePath, project)
	res := WorktreeHandoffResult{
		WorktreePath:      ws.worktreePath,
		Branch:            ws.branch,
		BaseRef:           baseRef,
		StartedFromOrigin: startedFromOrigin,
		SetupScriptStatus: setupStatus,
		SetupScriptDetail: setupDetail,
		Continuation:      "skipped",
	}
	if _, err := e.amendThread(ctx, in.ThreadID, domain.NewCommandID(), domain.CmdThreadWorktreeAttach, func(change *threadChange) error {
		if active := e.policy.ActiveRun(change.proj); active != nil {
			if err := settleRun(change, active.ID, runOutcome{
				status: domain.RunStatusInterrupted,
				reason: "worktree handoff",
			}); err != nil {
				return err
			}
		}
		return releaseQueue(change)
	}); err != nil {
		res.Continuation = "failed"
		return res, nil
	}
	prompt := strings.TrimSpace(in.ContinuationPrompt)
	_, contErr := e.amendThread(ctx, in.ThreadID, domain.NewCommandID(), domain.CmdThreadWorktreeAttach, func(change *threadChange) error {
		if prompt == "" {
			return e.promoteQueue(change)
		}
		qm := queuedMessage{
			message: domain.ConversationMessage{
				ID:             domain.NewMessageID(),
				Text:           prompt,
				CreatedBy:      domain.ActorAgent,
				CreationSource: domain.CreationSourceSystem,
			},
			model:        change.proj.Thread.ModelSelection,
			freshContext: true,
		}
		if e.policy.ActiveRun(change.proj) == nil && !e.policy.HasPendingCheckpoint(change.proj) {
			if _, err := e.startRun(change, domain.NewCommandID(), qm); err != nil {
				return err
			}
			res.Continuation = "scheduled"
			res.Delivery = string(domain.DispatchStartImmediately)
			return nil
		}
		if _, err := appendQueuedRun(change, qm, false); err != nil {
			return err
		}
		if err := e.promoteQueue(change); err != nil {
			return err
		}
		res.Continuation = "scheduled"
		res.Delivery = string(domain.DispatchQueueAfterActive)
		return nil
	})
	if contErr != nil {
		res.Continuation = "failed"
	}
	return res, nil
}

func (e *Engine) runHandoffSetup(ctx context.Context, in WorktreeHandoffInput, cwd string, project domain.Project) (SetupScriptStatus, string) {
	switch {
	case !in.RunSetupScript:
		return SetupScriptsSkipped, ""
	case !slices.ContainsFunc(project.Scripts, isSetupScript):
		return SetupScriptsNone, ""
	}
	failure, err := e.runSetupScripts(ctx, in.ThreadID, nil, cwd, project.Scripts, string(domain.NewCommandID()))
	switch {
	case err != nil:
		return SetupScriptsFailed, err.Error()
	case failure != "":
		return SetupScriptsFailed, failure
	default:
		return SetupScriptsSucceeded, ""
	}
}

type ThreadSearchMatch struct {
	ThreadID         domain.ThreadID  `json:"threadId"`
	ProjectID        domain.ProjectID `json:"projectId"`
	Title            string           `json:"title"`
	Source           string           `json:"source"`
	Snippet          string           `json:"snippet,omitempty"`
	MessageCreatedAt *time.Time       `json:"messageCreatedAt,omitempty"`
}

func (e *Engine) SearchThreads(ctx context.Context, query string, projectID domain.ProjectID, limit int) ([]ThreadSearchMatch, error) {
	needle := strings.ToLower(strings.TrimSpace(query))
	if needle == "" {
		return nil, nil
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	shells, err := e.store.Projections().ListShells(ctx, store.ThreadListFilter{
		ProjectID:        projectID,
		IncludeSubagents: false,
		IncludeArchived:  false,
	})
	if err != nil {
		return nil, err
	}
	matches := make([]ThreadSearchMatch, 0, min(len(shells), limit))
	seen := make(map[domain.ThreadID]struct{}, limit)
	for _, sh := range shells {
		if len(matches) >= limit {
			break
		}
		if strings.Contains(strings.ToLower(sh.Title), needle) || strings.Contains(strings.ToLower(sh.Branch), needle) {
			seen[sh.ID] = struct{}{}
			matches = append(matches, ThreadSearchMatch{
				ThreadID:  sh.ID,
				ProjectID: sh.ProjectID,
				Title:     sh.Title,
				Source:    "title",
				Snippet:   sh.Title,
			})
		}
	}
	if len(matches) < limit {
		for _, sh := range shells {
			if len(matches) >= limit {
				break
			}
			if _, ok := seen[sh.ID]; ok {
				continue
			}
			proj, found, err := e.GetThreadProjection(ctx, sh.ID)
			if err != nil || !found {
				continue
			}
			for _, msg := range slices.Backward(proj.Messages) {
				if !strings.Contains(strings.ToLower(msg.Text), needle) {
					continue
				}
				src := "user"
				if msg.Role == domain.MessageRoleAssistant {
					src = "assistant"
				}
				ts := msg.CreatedAt
				snippet := msg.Text
				if len(snippet) > 240 {
					snippet = snippet[:240]
				}
				seen[sh.ID] = struct{}{}
				matches = append(matches, ThreadSearchMatch{
					ThreadID:         sh.ID,
					ProjectID:        sh.ProjectID,
					Title:            sh.Title,
					Source:           src,
					Snippet:          snippet,
					MessageCreatedAt: &ts,
				})
				break
			}
		}
	}
	return matches, nil
}

func (e *Engine) RequestSecret(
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

	_, err := e.amendThread(ctx, threadID, domain.NewCommandID(), domain.CmdRuntimeRequestRespond, func(change *threadChange) error {
		if change.proj.Thread.DeletedAt != nil {
			return ErrThreadDeleted
		}
		var runID *domain.RunID
		nodeID := domain.NewNodeID()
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
	_, _ = e.amendThread(resolveCtx, threadID, domain.NewCommandID(), domain.CmdRuntimeRequestRespond, func(change *threadChange) error {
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
		return change.emit(domain.EventRuntimeRequestUpdated, *req, req.RunID, &req.NodeID)
	})
	return reqID, resp, nil
}

func (e *Engine) RespondSecretRequest(reqID domain.RuntimeRequestID, resp SecretResponse) bool {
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

func (e *Engine) UpdateProject(ctx context.Context, project domain.Project) error {
	if project.ID == "" {
		return errors.New("project id is required")
	}
	project.UpdatedAt = e.now()
	return e.store.Projects().Upsert(ctx, project)
}
