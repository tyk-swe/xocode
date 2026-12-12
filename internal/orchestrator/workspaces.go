package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
)

type Workspaces struct {
	*commandExecutor
	runsService    *Runs
	threadsService *Threads
	attachments    AttachmentRemover
	checkpoints    *checkpoint.Store
	handoffActive  map[domain.ThreadID]bool
	handoffMu      sync.Mutex
	sessions       *SessionManager
	worker         *EffectWorker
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

func (e *Workspaces) HandoffThreadToWorktree(ctx context.Context, in WorktreeHandoffInput) (WorktreeHandoffResult, error) {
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

	proj, ok, err := e.threadsService.GetThreadProjection(ctx, in.ThreadID)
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
		return WorktreeHandoffResult{}, errors.Join(err, ws.discard(ctx))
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
	scope := commandScope{BaseCommand: domain.NewBaseCommand(in.ThreadID, domain.CmdThreadWorktreeAttach)}
	result, err := execute(ctx, e.commandExecutor, scope, func(state *commandState) (domain.DispatchModeType, error) {
		return e.policy.DecideWorktreeContinuation(state.target, strings.TrimSpace(in.ContinuationPrompt))
	})
	if err != nil {
		res.Continuation = "failed"
		return res, err
	}
	if result.value != "" {
		res.Continuation = "scheduled"
		res.Delivery = string(result.value)
	}
	return res, nil
}

func (p CommandPolicy) DecideWorktreeContinuation(change *threadChange, prompt string) (domain.DispatchModeType, error) {
	if active := p.ActiveRun(change.proj); active != nil {
		if err := settleRun(change, active.ID, runOutcome{
			status: domain.RunStatusInterrupted,
			reason: "worktree handoff",
		}); err != nil {
			return "", err
		}
	}
	if err := releaseQueue(change); err != nil {
		return "", err
	}
	if prompt == "" {
		return "", p.promoteQueue(change)
	}
	qm := queuedMessage{
		message: domain.ConversationMessage{
			ID:             domain.MessageID(change.id("msg")),
			Text:           prompt,
			CreatedBy:      domain.ActorAgent,
			CreationSource: domain.CreationSourceSystem,
		},
		model:        change.proj.Thread.ModelSelection,
		freshContext: true,
	}
	if p.ActiveRun(change.proj) == nil && !p.HasPendingCheckpoint(change.proj) {
		_, err := p.startRun(change, change.cmdID, qm)
		return domain.DispatchStartImmediately, err
	}
	if _, err := appendQueuedRun(change, qm, false); err != nil {
		return "", err
	}
	return domain.DispatchQueueAfterActive, p.promoteQueue(change)
}

func (e *Workspaces) runHandoffSetup(ctx context.Context, in WorktreeHandoffInput, cwd string, project domain.Project) (SetupScriptStatus, string) {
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

func (w *Workspaces) resolveThreadCwd(ctx context.Context, proj domain.ThreadProjection) (string, error) {
	if strings.TrimSpace(proj.Thread.WorktreePath) != "" {
		return proj.Thread.WorktreePath, nil
	}
	if proj.Thread.ProjectID != "" {
		p, ok, err := w.store.Projects().Get(ctx, proj.Thread.ProjectID, true)
		if err != nil {
			return "", err
		}
		if ok && strings.TrimSpace(p.WorkspaceRoot) != "" {
			return p.WorkspaceRoot, nil
		}
	}
	return ".", nil
}
