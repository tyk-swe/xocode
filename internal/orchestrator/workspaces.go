package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/proc"
)

type trackedScriptProcess struct {
	name         string
	command      string
	stopOnSettle bool
	proc         *proc.ManagedProcess
}

type Workspaces struct {
	*commandExecutor
	runsService    *Runs
	threadsService *Threads
	attachments    AttachmentRemover
	checkpoints    *checkpoint.Store
	handoffActive  map[domain.ThreadID]bool
	handoffMu      sync.Mutex
	bgMu           sync.Mutex
	bgProcesses    map[domain.ThreadID][]*trackedScriptProcess
	worker         *EffectWorker
}

func (w *Workspaces) TryAcquireCacheReclaimLease(dir string) (func(), bool) {
	if w == nil || w.runsService == nil || w.runsService.leases == nil {
		return func() {}, true
	}
	return w.runsService.leases.TryAcquireExclusive("", dir)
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
	if in.StartFromOrigin {
		commit, err := checkpoint.FetchWorktreeBase(ctx, project.WorkspaceRoot, baseRef)
		if err != nil {
			return WorktreeHandoffResult{}, err
		}
		baseRef = commit
	} else if baseRef == "" {
		head, err := checkpoint.HeadCommit(ctx, project.WorkspaceRoot)
		if err != nil {
			return WorktreeHandoffResult{}, err
		}
		baseRef = head
	}
	ws, err := provisionThreadWorkspace(ctx, e.worktreeCache, project, in.ThreadID, CreateThreadInput{
		CreateWorktree: true,
		Branch:         in.Branch,
		BaseBranch:     baseRef,
	})
	if err != nil {
		return WorktreeHandoffResult{}, err
	}
	setupStatus, setupDetail := e.runHandoffSetup(ctx, in, ws.worktreePath, project)
	res := WorktreeHandoffResult{
		WorktreePath:      ws.worktreePath,
		Branch:            ws.branch,
		BaseRef:           baseRef,
		StartedFromOrigin: in.StartFromOrigin,
		SetupScriptStatus: setupStatus,
		SetupScriptDetail: setupDetail,
		Continuation:      "skipped",
	}
	scope := commandScope{BaseCommand: domain.NewBaseCommand(in.ThreadID, domain.CmdThreadWorktreeAttach)}
	result, err := execute(ctx, e.commandExecutor, scope, func(state *commandState) (domain.DispatchModeType, error) {
		return e.policy.DecideWorktreeHandoff(state.target, ws, strings.TrimSpace(in.ContinuationPrompt))
	})
	if err != nil {
		return WorktreeHandoffResult{}, errors.Join(err, ws.discard(ctx))
	}
	if result.value != "" {
		res.Continuation = "scheduled"
		res.Delivery = string(result.value)
	}
	return res, nil
}

func (p CommandPolicy) DecideWorktreeHandoff(change *threadChange, ws threadWorkspace, prompt string) (domain.DispatchModeType, error) {
	if err := liveThread(*change.proj); err != nil {
		return "", err
	}
	if change.proj.Thread.IsIsolatedWorktree() {
		return "", fmt.Errorf("%w: thread is already in a worktree", ErrCommandRejected)
	}
	repoWTs := slices.Clone(ws.repoWorktrees)
	if err := change.emit(domain.EventThreadMetadataUpdated, ThreadMetadataUpdatedPayload{
		Branch:             &ws.branch,
		WorktreePath:       &ws.worktreePath,
		WorktreeOwned:      ws.owned,
		RepoWorktrees:      &repoWTs,
		StaleCheckpointIDs: checkpointIDs(change.proj.Checkpoints),
	}, nil, nil); err != nil {
		return "", err
	}
	change.addEffect(change.cmdID, domain.OutboxEffectRequest{Type: domain.EffectProviderSessionDetach, Reason: "worktree handoff"})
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
		if err := p.promoteQueue(change); err != nil {
			return "", err
		}
		return "", p.startGoalContinuation(change, true)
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

func (e *Workspaces) trackBackgroundProcess(threadID domain.ThreadID, tp *trackedScriptProcess) {
	e.bgMu.Lock()
	if e.bgProcesses == nil {
		e.bgProcesses = make(map[domain.ThreadID][]*trackedScriptProcess)
	}
	e.bgProcesses[threadID] = append(e.bgProcesses[threadID], tp)
	e.bgMu.Unlock()

	go func() {
		<-tp.proc.Done()
		e.bgMu.Lock()
		defer e.bgMu.Unlock()
		list := e.bgProcesses[threadID]
		filtered := slices.DeleteFunc(list, func(cand *trackedScriptProcess) bool { return cand == tp })
		if len(filtered) == 0 {
			delete(e.bgProcesses, threadID)
		} else {
			e.bgProcesses[threadID] = filtered
		}
	}()
}

func (e *Workspaces) stopBackgroundProcesses(threadID domain.ThreadID, onlyStopOnSettle bool) {
	e.bgMu.Lock()
	list := e.bgProcesses[threadID]
	var toStop []*trackedScriptProcess
	var kept []*trackedScriptProcess
	for _, tp := range list {
		if !onlyStopOnSettle || tp.stopOnSettle {
			toStop = append(toStop, tp)
		} else {
			kept = append(kept, tp)
		}
	}
	if len(kept) == 0 {
		delete(e.bgProcesses, threadID)
	} else {
		e.bgProcesses[threadID] = kept
	}
	e.bgMu.Unlock()

	for _, tp := range toStop {
		_ = tp.proc.Stop(2 * time.Second)
	}
}

func (e *Workspaces) stopAllBackgroundProcesses() {
	e.bgMu.Lock()
	var toStop []*trackedScriptProcess
	for _, list := range e.bgProcesses {
		toStop = append(toStop, list...)
	}
	e.bgProcesses = make(map[domain.ThreadID][]*trackedScriptProcess)
	e.bgMu.Unlock()

	for _, tp := range toStop {
		_ = tp.proc.Stop(2 * time.Second)
	}
}

func resolveEffectiveScripts(project domain.Project, match func(domain.ProjectScript) bool) ([]config.ResolvedProjectScript, error) {
	repoCfg, repoHash, repoFound, err := config.LoadRepoConfig(project.WorkspaceRoot)
	if err != nil {
		return nil, err
	}
	merged := config.MergeProjectScripts(repoCfg.ToProjectScripts(), project.Scripts)
	trusted := !repoFound || repoHash == "" || (project.TrustedRepoScripts != nil && project.TrustedRepoScripts.ScriptsHash == repoHash)
	for _, s := range merged {
		if s.Source == config.TierRepo && match(s.ProjectScript) && !trusted {
			return nil, fmt.Errorf("repository scripts in %s are not trusted for project %q; review %s and run `xocode project trust %s` to approve",
				config.RepoConfigFileName, project.Title, config.RepoConfigPath(project.WorkspaceRoot), project.ID)
		}
	}
	return merged, nil
}

func (e *Workspaces) runHandoffSetup(ctx context.Context, in WorktreeHandoffInput, cwd string, project domain.Project) (SetupScriptStatus, string) {
	if !in.RunSetupScript {
		return SetupScriptsSkipped, ""
	}
	scripts, err := resolveEffectiveScripts(project, isSetupScript)
	if err != nil {
		return SetupScriptsFailed, err.Error()
	}
	hasSetup := slices.ContainsFunc(scripts, func(s config.ResolvedProjectScript) bool {
		return isSetupScript(s.ProjectScript)
	})
	if !hasSetup {
		return SetupScriptsNone, ""
	}
	failure, err := e.runSetupScripts(ctx, in.ThreadID, nil, cwd, project, string(domain.NewCommandID()))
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
