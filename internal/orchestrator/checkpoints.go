package orchestrator

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/handoff"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/store"
)

type Checkpoints struct {
	*commandExecutor
	dispatch           func(context.Context, domain.Command) (domain.CommandReceipt, error)
	runtimeService     *Runtime
	threadsService     *Threads
	transfersService   *Transfers
	workspacesService  *Workspaces
	checkpoints        *checkpoint.Store
	disableCheckpoints bool
	leases             *workspaceLeases
	maxHandoffChars    int
	handoffTokenCap    func() int
	registry           *provider.Registry
	sessions           *SessionManager
	setupTimeout       time.Duration
}

type RollbackOption func(*rollbackOptions)

type rollbackOptions struct {
	force           bool
	requireWorktree bool
}

func WithForceRollback(force bool) RollbackOption {
	return func(o *rollbackOptions) { o.force = force }
}

func WithRequireWorktree(req bool) RollbackOption {
	return func(o *rollbackOptions) { o.requireWorktree = req }
}

func (e *Checkpoints) DiffCheckpoint(ctx context.Context, threadID domain.ThreadID, checkpointID domain.CheckpointID, full bool, opts ...checkpoint.DiffOption) (*checkpoint.DiffResult, error) {
	if e.checkpoints == nil {
		return nil, fmt.Errorf("orchestrator: checkpoints disabled")
	}
	proj, err := e.requireThread(ctx, threadID)
	if err != nil {
		return nil, err
	}
	target := findCheckpoint(&proj, checkpointID)
	if target == nil || target.Ref == "" {
		return nil, fmt.Errorf("%w: %s", ErrCheckpointNotFound, checkpointID)
	}
	base := checkpointDiffBase(&proj, target, full)
	if base == nil {
		return nil, fmt.Errorf("%w: no diff base for %s", ErrCheckpointNotFound, checkpointID)
	}
	cwd, err := e.workspacesService.resolveThreadCwd(ctx, proj)
	if err != nil {
		return nil, err
	}
	diffOpts := opts
	if !full && target.AuthoredPathsFiltered {
		diffOpts = append(slices.Clone(opts), checkpoint.WithDiffAllowedPaths(target.AuthoredPaths...))
	}
	if repos, multi, repoErr := e.resolveThreadRepos(ctx, proj); repoErr == nil && multi {
		return e.checkpoints.DiffRefsMulti(ctx, repos, string(base.Ref), string(target.Ref), diffOpts...)
	}
	return e.checkpoints.DiffRefs(ctx, cwd, string(base.Ref), string(target.Ref), diffOpts...)
}

func checkpointDiffBase(proj *domain.ThreadProjection, target *domain.Checkpoint, full bool) *domain.Checkpoint {
	if target.OrdinalWithinScope == 0 {
		return target
	}
	if !full && target.ParentCheckpointID != nil {
		parent := findCheckpoint(proj, *target.ParentCheckpointID)
		if parent != nil && parent.ScopeID == target.ScopeID && parent.Ref != "" &&
			(parent.Status == domain.CheckpointStatusReady || target.Status == domain.CheckpointStatusStale) {
			return parent
		}
	}
	baseOrdinal := func(candidate domain.Checkpoint) int {
		if candidate.ScopeID != target.ScopeID || candidate.Status != domain.CheckpointStatusReady || candidate.Ref == "" ||
			candidate.OrdinalWithinScope >= target.OrdinalWithinScope || (full && candidate.OrdinalWithinScope != 0) {
			return -1
		}
		return candidate.OrdinalWithinScope
	}
	base := slices.MaxFunc(proj.Checkpoints, func(a, b domain.Checkpoint) int {
		return cmp.Compare(baseOrdinal(a), baseOrdinal(b))
	})
	if baseOrdinal(base) < 0 {
		return nil
	}
	return &base
}

func (e *Checkpoints) DiffThread(ctx context.Context, threadID domain.ThreadID, opts ...checkpoint.DiffOption) (*checkpoint.DiffResult, error) {
	if e.checkpoints == nil {
		return nil, fmt.Errorf("orchestrator: checkpoints disabled")
	}
	proj, err := e.requireThread(ctx, threadID)
	if err != nil {
		return nil, err
	}
	cwd, err := e.workspacesService.resolveThreadCwd(ctx, proj)
	if err != nil {
		return nil, err
	}
	var ready []domain.Checkpoint
	for _, cp := range proj.Checkpoints {
		if cp.Status == domain.CheckpointStatusReady && cp.Ref != "" {
			ready = append(ready, cp)
		}
	}
	if len(ready) > 0 {
		latest := slices.MaxFunc(ready, func(a, b domain.Checkpoint) int {
			return cmp.Compare(a.OrdinalWithinScope, b.OrdinalWithinScope)
		})
		var earliest *domain.Checkpoint
		for i := range ready {
			cp := &ready[i]
			if cp.ScopeID != latest.ScopeID {
				continue
			}
			if earliest == nil || cp.OrdinalWithinScope < earliest.OrdinalWithinScope {
				earliest = cp
			}
		}
		if earliest != nil {
			if repos, multi, repoErr := e.resolveThreadRepos(ctx, proj); repoErr == nil && multi {
				return e.checkpoints.DiffRefsMulti(ctx, repos, string(earliest.Ref), string(latest.Ref), opts...)
			}
			return e.checkpoints.DiffRefs(ctx, cwd, string(earliest.Ref), string(latest.Ref), opts...)
		}
	}
	if len(proj.Checkpoints) > 0 {
		return nil, fmt.Errorf("%w: no current checkpoints for thread %s", ErrCheckpointNotFound, threadID)
	}
	if repos, multi, repoErr := e.resolveThreadRepos(ctx, proj); repoErr == nil && multi {
		diff, diffErr := checkpoint.UncommittedDiffMulti(ctx, repos, opts...)
		if diffErr != nil {
			return nil, diffErr
		}
		return &diff, nil
	}
	return e.checkpoints.DiffThread(ctx, cwd, string(threadID), opts...)
}

func (e *Checkpoints) CheckRollbackIsolation(ctx context.Context, threadID domain.ThreadID, requireWorktree ...bool) (checkpoint.RestoreIsolationResult, error) {
	allShells, err := e.store.Projections().ListShells(ctx, store.ThreadListFilter{
		IncludeArchived:  true,
		IncludeSubagents: true,
	})
	if err != nil {
		return checkpoint.RestoreIsolationResult{}, err
	}

	targetShell := findByID(allShells, threadID, func(s domain.ThreadShell) domain.ThreadID { return s.ID })
	if targetShell == nil {
		if _, ok, err := e.threadsService.GetThreadProjection(ctx, threadID); err != nil {
			return checkpoint.RestoreIsolationResult{}, err
		} else if !ok {
			return checkpoint.RestoreIsolationResult{}, ErrThreadNotFound
		}
		return checkpoint.RestoreIsolationResult{}, ErrThreadDeleted
	}

	projectRoots := make(map[domain.ProjectID]string)
	resolveShellCwd := func(s domain.ThreadShell) (string, error) {
		if strings.TrimSpace(s.WorktreePath) != "" {
			return s.WorktreePath, nil
		}
		if s.ProjectID == "" {
			return ".", nil
		}
		root, cached := projectRoots[s.ProjectID]
		if !cached {
			p, ok, err := e.store.Projects().Get(ctx, s.ProjectID, true)
			if err != nil {
				return "", err
			}
			if ok {
				root = strings.TrimSpace(p.WorkspaceRoot)
			}
			projectRoots[s.ProjectID] = root
		}
		return cmp.Or(root, "."), nil
	}

	repoRoots := make(map[string]string)
	resolveRepoRoot := func(cwd string) (string, error) {
		if root, cached := repoRoots[cwd]; cached {
			return root, nil
		}
		root, err := gitWorktreeRoot(ctx, cwd)
		if err != nil {
			return "", err
		}
		repoRoots[cwd] = root
		return root, nil
	}

	toWorkspace := func(s domain.ThreadShell, repoRootOf func(string) (string, error)) (checkpoint.ThreadWorkspace, error) {
		cwd, err := resolveShellCwd(s)
		if err != nil {
			return checkpoint.ThreadWorkspace{}, err
		}
		repoRoot, err := repoRootOf(cwd)
		if err != nil {
			return checkpoint.ThreadWorkspace{}, err
		}
		active := s.ActiveRunID != nil
		var parentID string
		if s.Lineage.ParentThreadID != nil {
			parentID = string(*s.Lineage.ParentThreadID)
		}
		return checkpoint.ThreadWorkspace{
			ThreadID:       string(s.ID),
			WorkspaceDir:   cwd,
			WorktreePath:   s.WorktreePath,
			RepoRoot:       repoRoot,
			Deleted:        s.DeletedAt != nil,
			Active:         active,
			Completed:      !active && (domain.IsRunTerminal(domain.RunStatus(s.Status)) || s.Status == domain.ShellStatusIdle),
			IsSubagent:     s.Lineage.IsDelegatedTask(),
			ParentThreadID: parentID,
		}, nil
	}

	target, err := toWorkspace(*targetShell, resolveRepoRoot)
	if err != nil {
		return checkpoint.RestoreIsolationResult{}, err
	}
	if target.WorkspaceDir != "" {
		linked, linkErr := checkpoint.IsLinkedWorktree(ctx, target.WorkspaceDir)
		if linkErr != nil && !errors.Is(linkErr, checkpoint.ErrNotGitRepo) && !errors.Is(linkErr, os.ErrNotExist) {
			return checkpoint.RestoreIsolationResult{}, linkErr
		}
		if linkErr == nil {
			target.IsLinkedWorktree = &linked
		}
	}
	sharedRepoRoot := func(cwd string) (string, error) {
		canonical, err := checkpoint.CanonicalizePath(cwd)
		if target.RepoRoot == "" || err == nil && !checkpoint.PathContains(target.RepoRoot, canonical) {
			return "", nil
		}
		return resolveRepoRoot(cwd)
	}
	others := make([]checkpoint.ThreadWorkspace, 0, len(allShells))
	for _, s := range allShells {
		if s.ID == threadID {
			continue
		}
		other, err := toWorkspace(s, sharedRepoRoot)
		if err != nil {
			return checkpoint.RestoreIsolationResult{}, err
		}
		others = append(others, other)
	}

	return checkpoint.CheckRestoreIsolation(checkpoint.RestoreIsolationRequest{
		Target:          target,
		OtherThreads:    others,
		RequireWorktree: len(requireWorktree) > 0 && requireWorktree[0],
	})
}

func gitWorktreeRoot(ctx context.Context, dir string) (string, error) {
	root, err := checkpoint.RepoRoot(ctx, dir)
	if errors.Is(err, checkpoint.ErrNotGitRepo) || errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return root, err
}

func (e *Checkpoints) validateRollbackTarget(proj *domain.ThreadProjection, cmd domain.CheckpointRollbackCommand) (domain.Checkpoint, error) {
	if proj.Thread.ArchivedAt != nil {
		return domain.Checkpoint{}, ErrThreadArchived
	}
	adapter, err := e.registry.MustGet(proj.Thread.ProviderInstanceID)
	if err != nil {
		return domain.Checkpoint{}, err
	}
	return e.policy.ValidateRollbackEligibility(proj, cmd, adapter.Capabilities())
}

func (e *Checkpoints) RollbackToCheckpoint(ctx context.Context, cmd domain.CheckpointRollbackCommand, opts ...RollbackOption) (domain.CommandReceipt, error) {
	cmd.CommandID = cmp.Or(cmd.CommandID, domain.NewCommandID())
	var cfg rollbackOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdCheckpointRollback, func(change *threadChange) error {
		targetCP, err := e.validateRollbackTarget(change.proj, cmd)
		if err != nil {
			return err
		}
		if cmd.RestoreFiles && !cfg.force {
			iso, err := e.CheckRollbackIsolation(ctx, cmd.ThreadID, cfg.requireWorktree)
			if err != nil {
				return err
			}
			if !iso.Isolated {
				return iso.Err()
			}
		}
		return e.policy.DecideCheckpointRollback(change, cmd, targetCP, cfg.force, cfg.requireWorktree)
	})
}

func (CommandPolicy) DecideCheckpointRollback(change *threadChange, cmd domain.CheckpointRollbackCommand, targetCP domain.Checkpoint, force bool, requireWorktree ...bool) error {
	scopeID := cmp.Or(cmd.ScopeID, targetCP.ScopeID)
	if err := change.emit(domain.EventCheckpointRollbackRequested, CheckpointRollbackRequestedPayload{
		RequestID:           change.cmdID,
		ScopeID:             scopeID,
		CheckpointID:        targetCP.ID,
		RestoreFiles:        cmd.RestoreFiles,
		RestoreConversation: clonePtr(cmd.RestoreConversation),
		RequestedAt:         change.now,
	}, nil, nil); err != nil {
		return err
	}
	if err := holdQueue(change); err != nil {
		return err
	}
	detail := ""
	switch {
	case force:
		detail = "force"
	case len(requireWorktree) > 0 && requireWorktree[0]:
		detail = "require_worktree"
	}
	cpID := targetCP.ID
	effectType := domain.EffectProviderThreadRollback
	if !cmd.ShouldRestoreConversation() {
		effectType = domain.EffectCheckpointRollbackFinish
	}
	change.invalidateCompaction = true
	change.addEffect(change.cmdID, domain.OutboxEffectRequest{
		Type:                effectType,
		CheckpointID:        &cpID,
		ScopeID:             &scopeID,
		RestoreFiles:        cmd.RestoreFiles,
		RestoreConversation: clonePtr(cmd.RestoreConversation),
		Detail:              detail,
	})
	return nil
}

func (e *Checkpoints) handleCheckpointCaptureComplete(ctx context.Context, cmd domain.CheckpointCaptureCompleteCommand) (domain.CommandReceipt, error) {
	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdCheckpointCaptureComplete, func(change *threadChange) error {
		return e.policy.DecideCheckpointCaptureComplete(change, cmd)
	})
}

func (p CommandPolicy) DecideCheckpointCaptureComplete(change *threadChange, cmd domain.CheckpointCaptureCompleteCommand) error {
	if cmd.Scope != nil && !slices.ContainsFunc(change.proj.CheckpointScopes, func(sc domain.CheckpointScope) bool {
		return sc.ID == cmd.Scope.ID
	}) {
		if err := change.emit(domain.EventCheckpointScopeCreated, *cmd.Scope, nil, nil); err != nil {
			return err
		}
	}
	if err := change.emit(domain.EventCheckpointCaptured, cmd.Checkpoint, cmd.Checkpoint.RunID, nil); err != nil {
		return err
	}
	if cmd.Checkpoint.Status == domain.CheckpointStatusReady && cmd.Checkpoint.OrdinalWithinScope > 0 {
		cpID, scID := cmd.Checkpoint.ID, cmd.Checkpoint.ScopeID
		if err := change.emitItem(domain.TurnItem{
			ID:           domain.TurnItemID("cpitem_" + string(cpID)),
			Type:         domain.TurnItemCheckpoint,
			ThreadID:     cmd.ThreadID,
			RunID:        cmd.Checkpoint.RunID,
			Status:       domain.TurnItemStatusCompleted,
			CheckpointID: &cpID,
			ScopeID:      &scID,
			Files:        cmd.Checkpoint.Files,
			FilesTotal:   cmd.Checkpoint.FilesTotal,
			CompletedAt:  &change.now,
			UpdatedAt:    change.now,
		}); err != nil {
			return err
		}
	}
	if cmd.Checkpoint.RunID != nil {
		if run := findRun(change.proj, *cmd.Checkpoint.RunID); run != nil && run.Status == domain.RunStatusWaiting {
			cpID := cmd.Checkpoint.ID
			run.Status = domain.RunStatusCompleted
			run.CompletedAt = &change.now
			run.CheckpointID = &cpID
			if err := change.emit(domain.EventRunUpdated, *run, &run.ID, nil); err != nil {
				return err
			}
			return p.afterRunCompleted(change)
		}
	}
	return nil
}

func (e *Checkpoints) handleCheckpointRollbackComplete(ctx context.Context, cmd domain.CheckpointRollbackCompleteCommand) (domain.CommandReceipt, error) {
	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdCheckpointRollbackComplete, func(change *threadChange) error {
		budget, err := e.handoffBudget(change.proj.Thread.ProviderInstanceID)
		if err != nil {
			return err
		}
		return e.policy.DecideCheckpointRollbackComplete(change, cmd, budget)
	})
}

func (p CommandPolicy) DecideCheckpointRollbackComplete(change *threadChange, cmd domain.CheckpointRollbackCompleteCommand, budget int) error {
	targetCP := findCheckpoint(change.proj, cmd.CheckpointID)
	targetOrd := 0
	if targetCP != nil {
		targetOrd = targetCP.OrdinalWithinScope
		if targetCP.AppRunOrdinal != nil {
			targetOrd = *targetCP.AppRunOrdinal
		}
	}

	restoreConv := cmd.ShouldRestoreConversation()
	var (
		rolledBackRuns []domain.RunID
		staleCPs       []domain.CheckpointID
		redoRuns       []domain.RedoRunState
		redoPlans      []domain.RedoPlanState
		redoCPs        []domain.RedoCheckpointState
	)
	if restoreConv {
		rolledBackSet := make(map[domain.RunID]struct{})
		for _, r := range change.proj.Runs {
			if r.Ordinal > targetOrd && r.Status != domain.RunStatusRolledBack && !isQueued(r) {
				rolledBackRuns = append(rolledBackRuns, r.ID)
				rolledBackSet[r.ID] = struct{}{}
				redoRuns = append(redoRuns, domain.RedoRunState{
					RunID:          r.ID,
					PreviousStatus: r.Status,
				})
			}
		}
		for _, pl := range change.proj.Plans {
			if pl.RunID != nil {
				if _, ok := rolledBackSet[*pl.RunID]; ok && pl.Status != domain.PlanStatusSuperseded {
					redoPlans = append(redoPlans, domain.RedoPlanState{
						PlanID:         pl.ID,
						PreviousStatus: pl.Status,
					})
				}
			}
		}
		for _, cp := range change.proj.Checkpoints {
			if targetCP != nil && cp.OrdinalWithinScope > targetCP.OrdinalWithinScope && cp.Status != domain.CheckpointStatusStale {
				staleCPs = append(staleCPs, cp.ID)
				redoCPs = append(redoCPs, domain.RedoCheckpointState{
					CheckpointID:   cp.ID,
					PreviousStatus: cp.Status,
				})
			}
		}
	}

	redoSnapshot := &domain.RollbackRedoSnapshot{
		RedoRef:              cmd.RedoRef,
		ScopeID:              cmd.ScopeID,
		TargetCheckpointID:   cmd.CheckpointID,
		TargetOrdinal:        targetOrd,
		RestoredFiles:        cmd.RestoreFiles || cmd.RestoredRef != "",
		RestoredConversation: restoreConv,
		RolledBackRuns:       redoRuns,
		SupersededPlans:      redoPlans,
		StaleCheckpoints:     redoCPs,
		CreatedAt:            change.now,
	}

	if err := change.emit(domain.EventCheckpointRollbackCompleted, CheckpointRollbackCompletedPayload{
		RequestID:          cmd.RequestID,
		ScopeID:            cmd.ScopeID,
		CheckpointID:       cmd.CheckpointID,
		RestoredRef:        cmd.RestoredRef,
		RolledBackRunIDs:   rolledBackRuns,
		StaleCheckpointIDs: staleCPs,
		RedoSnapshot:       redoSnapshot,
	}, nil, nil); err != nil {
		return err
	}
	if restoreConv {
		if err := restoreMergeBacks(change, rolledBackRuns); err != nil {
			return err
		}
		if err := retireConversationsHolding(change, rolledBackRuns, cmd.RewoundProviderThreadID); err != nil {
			return err
		}
		instanceID := change.proj.Thread.ProviderInstanceID
		switch {
		case cmd.RewoundProviderThreadID == nil:
			if err := p.rebuildConversation(change, instanceID, *change.proj, budget); err != nil {
				return err
			}
		case pendingContext(change.proj) != nil:
			if err := p.rebuildPendingContext(change, instanceID, *change.proj, budget); err != nil {
				return err
			}
		}
	}
	if err := p.promoteQueue(change); err != nil {
		return err
	}
	return p.maybeStartGoalContinuation(change)
}

func (e *Checkpoints) RedoRollback(ctx context.Context, cmd domain.CheckpointRedoCommand, opts ...RollbackOption) (domain.CommandReceipt, error) {
	cmd.CommandID = cmp.Or(cmd.CommandID, domain.NewCommandID())
	var cfg rollbackOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdCheckpointRedo, func(change *threadChange) error {
		if change.proj.Thread.ArchivedAt != nil {
			return ErrThreadArchived
		}
		redo, err := e.policy.ValidateRedoEligibility(change.proj, cmd)
		if err != nil {
			return err
		}
		if redo.RestoredFiles && !cfg.force {
			iso, err := e.CheckRollbackIsolation(ctx, cmd.ThreadID, cfg.requireWorktree)
			if err != nil {
				return err
			}
			if !iso.Isolated {
				return iso.Err()
			}
		}
		return e.policy.DecideCheckpointRedo(change, redo, cfg.force, cfg.requireWorktree)
	})
}

func (CommandPolicy) DecideCheckpointRedo(change *threadChange, redo domain.RollbackRedoSnapshot, force bool, requireWorktree ...bool) error {
	if err := change.emit(domain.EventCheckpointRedoRequested, CheckpointRedoRequestedPayload{
		RequestID:   change.cmdID,
		RequestedAt: change.now,
	}, nil, nil); err != nil {
		return err
	}
	if err := holdQueue(change); err != nil {
		return err
	}
	detail := ""
	switch {
	case force:
		detail = "force"
	case len(requireWorktree) > 0 && requireWorktree[0]:
		detail = "require_worktree"
	}
	restoreConv := redo.RestoredConversation
	change.addEffect(change.cmdID, domain.OutboxEffectRequest{
		Type:                domain.EffectCheckpointRedo,
		RestoreFiles:        redo.RestoredFiles,
		RestoreConversation: &restoreConv,
		Detail:              detail,
	})
	return nil
}

func (e *Checkpoints) handleCheckpointRedoComplete(ctx context.Context, cmd domain.CheckpointRedoCompleteCommand) (domain.CommandReceipt, error) {
	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdCheckpointRedoComplete, func(change *threadChange) error {
		budget, err := e.handoffBudget(change.proj.Thread.ProviderInstanceID)
		if err != nil {
			return err
		}
		return e.policy.DecideCheckpointRedoComplete(change, cmd, budget)
	})
}

func (e *Checkpoints) handoffBudget(instanceID domain.ProviderInstanceID) (int, error) {
	adapter, err := e.registry.MustGet(instanceID)
	if err != nil {
		return 0, err
	}
	tokenCap := 0
	if e.handoffTokenCap != nil {
		tokenCap = e.handoffTokenCap()
	}
	return handoff.EffectiveBudget(e.maxHandoffChars, adapter.Capabilities(), tokenCap), nil
}

func (p CommandPolicy) DecideCheckpointRedoComplete(change *threadChange, cmd domain.CheckpointRedoCompleteCommand, budget int) error {
	redo := change.proj.Thread.RollbackRedo
	var (
		restoredRuns        []domain.RedoRunState
		restoredPlans       []domain.RedoPlanState
		restoredCheckpoints []domain.RedoCheckpointState
		restoreConv         bool
	)
	if redo != nil {
		restoredRuns = slices.Clone(redo.RolledBackRuns)
		restoredPlans = slices.Clone(redo.SupersededPlans)
		restoredCheckpoints = slices.Clone(redo.StaleCheckpoints)
		restoreConv = redo.RestoredConversation
	}

	if err := change.emit(domain.EventCheckpointRedoCompleted, CheckpointRedoCompletedPayload{
		RequestID:           cmd.RequestID,
		RestoredRuns:        restoredRuns,
		RestoredPlans:       restoredPlans,
		RestoredCheckpoints: restoredCheckpoints,
	}, nil, nil); err != nil {
		return err
	}
	if restoreConv {
		instanceID := change.proj.Thread.ProviderInstanceID
		if err := p.rebuildConversation(change, instanceID, *change.proj, budget); err != nil {
			return err
		}
	}
	if err := p.promoteQueue(change); err != nil {
		return err
	}
	return p.maybeStartGoalContinuation(change)
}

func (e *Checkpoints) handleCheckpointRedoFail(ctx context.Context, cmd domain.CheckpointRedoFailCommand) (domain.CommandReceipt, error) {
	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdCheckpointRedoFail, func(change *threadChange) error {
		return e.policy.DecideCheckpointRedoFail(change, cmd)
	})
}

func (p CommandPolicy) DecideCheckpointRedoFail(change *threadChange, cmd domain.CheckpointRedoFailCommand) error {
	if err := change.emit(domain.EventCheckpointRedoFailed, CheckpointRedoFailedPayload{
		RequestID: cmd.RequestID,
		Message:   cmd.Message,
	}, nil, nil); err != nil {
		return err
	}
	return holdQueue(change)
}

func (e *Checkpoints) handleCheckpointRollbackFail(ctx context.Context, cmd domain.CheckpointRollbackFailCommand) (domain.CommandReceipt, error) {
	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdCheckpointRollbackFail, func(change *threadChange) error {
		return e.policy.DecideCheckpointRollbackFail(change, cmd)
	})
}

func (p CommandPolicy) DecideCheckpointRollbackFail(change *threadChange, cmd domain.CheckpointRollbackFailCommand) error {
	if err := change.emit(domain.EventCheckpointRollbackFailed, CheckpointRollbackFailedPayload{
		RequestID: cmd.RequestID,
		Message:   cmd.Message,
	}, nil, nil); err != nil {
		return err
	}
	return holdQueue(change)
}

func (e *Checkpoints) abandonRollback(change *threadChange, message string) error {
	requestID := change.proj.Thread.RollbackRequestID
	if requestID == nil {
		return nil
	}
	if err := change.emit(domain.EventCheckpointRollbackFailed, CheckpointRollbackFailedPayload{
		RequestID: *requestID,
		Message:   message,
	}, nil, nil); err != nil {
		return err
	}
	if err := holdQueue(change); err != nil {
		return err
	}
	instanceID := change.proj.Thread.ProviderInstanceID
	if _, err := e.registry.MustGet(instanceID); err != nil {
		return retireConversation(change, instanceID)
	}
	return e.transfersService.rebuildConversation(change, instanceID, *change.proj)
}
