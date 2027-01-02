package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

func (e *Checkpoints) resolveThreadRepos(ctx context.Context, proj domain.ThreadProjection) ([]checkpoint.RepoTarget, bool, error) {
	if len(proj.Thread.RepoWorktrees) > 0 {
		targets := make([]checkpoint.RepoTarget, 0, len(proj.Thread.RepoWorktrees))
		for _, rw := range proj.Thread.RepoWorktrees {
			if rw.WorktreePath != "" {
				targets = append(targets, checkpoint.RepoTarget{Name: rw.Name, Dir: rw.WorktreePath})
			}
		}
		if len(targets) > 0 {
			return targets, true, nil
		}
	}
	if proj.Thread.WorktreePath != "" {
		return nil, false, nil
	}
	if proj.Thread.ProjectID == "" {
		return nil, false, nil
	}
	project, found, err := e.store.Projects().Get(ctx, proj.Thread.ProjectID, true)
	if err != nil || !found {
		return nil, false, err
	}
	repos, err := checkpoint.DiscoverRepositories(ctx, project.WorkspaceRoot, project.TrackedFolders, project.IgnoredRepos)
	if err != nil {
		return nil, false, err
	}
	if len(repos) == 0 {
		return nil, false, nil
	}
	if len(repos) == 1 && !repos[0].Tracked && canonicalDirPath(repos[0].Path) == canonicalDirPath(project.WorkspaceRoot) {
		return nil, false, nil
	}
	targets := make([]checkpoint.RepoTarget, 0, len(repos))
	for _, r := range repos {
		targets = append(targets, checkpoint.RepoTarget{Name: r.Name, Dir: r.Path})
	}
	return targets, true, nil
}

func (e *Checkpoints) ensureBaselineCheckpoint(ctx context.Context, proj domain.ThreadProjection, cwd string, scope domain.CheckpointScope) (domain.ThreadProjection, error) {
	if e.disableCheckpoints || e.checkpoints == nil || hasBaselineCheckpoint(&proj, scope.ID) {
		return proj, nil
	}
	hadStaleBaseline := slices.ContainsFunc(proj.Checkpoints, func(cp domain.Checkpoint) bool {
		return cp.OrdinalWithinScope == 0 && cp.Status == domain.CheckpointStatusStale
	})
	zero := 0
	cmdID := domain.CommandID(fmt.Sprintf("cmd_cp_baseline_%s_%s", proj.Thread.ID, scope.ID))

	if repos, multi, repoErr := e.resolveThreadRepos(ctx, proj); repoErr == nil && multi {
		captured, err := e.checkpoints.CaptureMulti(ctx, repos, string(proj.Thread.ID), 0, "", !hadStaleBaseline)
		if err != nil || len(captured) == 0 {
			if errors.Is(err, checkpoint.ErrNotGitRepo) {
				return proj, nil
			}
			return e.recordBaselineCaptureError(ctx, cmdID, proj, scope, zero)
		}
		ref, _ := checkpoint.RefName(string(proj.Thread.ID), 0)
		repoCommits, firstOID, capturedAt := collectRepoCommits(repos, captured, e.now())
		_, err = e.dispatch(ctx, domain.CheckpointCaptureCompleteCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: cmdID,
				ThreadID:  proj.Thread.ID,
				Type:      domain.CmdCheckpointCaptureComplete,
			},
			Checkpoint: domain.Checkpoint{
				ID:                 domain.NewCheckpointID(),
				ThreadID:           proj.Thread.ID,
				ScopeID:            scope.ID,
				NodeID:             scope.NodeID,
				OrdinalWithinScope: 0,
				AppRunOrdinal:      &zero,
				Ref:                domain.CheckpointRef(ref),
				CommitSHA:          firstOID,
				RepoCommits:        repoCommits,
				Status:             domain.CheckpointStatusReady,
				CapturedAt:         capturedAt,
			},
			Scope: &scope,
		})
		if err != nil {
			return domain.ThreadProjection{}, err
		}
		return e.requireThread(ctx, proj.Thread.ID)
	}

	baseCP, err := e.checkpoints.Capture(ctx, checkpoint.CaptureOptions{
		RepoDir:      cwd,
		ThreadID:     string(proj.Thread.ID),
		Ordinal:      0,
		SkipIfExists: !hadStaleBaseline,
	})
	if err != nil || baseCP == nil {
		if errors.Is(err, checkpoint.ErrNotGitRepo) {
			return proj, nil
		}
		return e.recordBaselineCaptureError(ctx, cmdID, proj, scope, zero)
	}
	_, err = e.dispatch(ctx, domain.CheckpointCaptureCompleteCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: cmdID,
			ThreadID:  proj.Thread.ID,
			Type:      domain.CmdCheckpointCaptureComplete,
		},
		Checkpoint: domain.Checkpoint{
			ID:                 domain.NewCheckpointID(),
			ThreadID:           proj.Thread.ID,
			ScopeID:            scope.ID,
			NodeID:             scope.NodeID,
			OrdinalWithinScope: 0,
			AppRunOrdinal:      &zero,
			Ref:                domain.CheckpointRef(baseCP.Ref),
			CommitSHA:          baseCP.CommitOID,
			Status:             domain.CheckpointStatusReady,
			CapturedAt:         baseCP.CapturedAt,
		},
		Scope: &scope,
	})
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	return e.requireThread(ctx, proj.Thread.ID)
}

func (e *Checkpoints) recordBaselineCaptureError(ctx context.Context, cmdID domain.CommandID, proj domain.ThreadProjection, scope domain.CheckpointScope, zero int) (domain.ThreadProjection, error) {
	_, _ = e.dispatch(context.WithoutCancel(ctx), domain.CheckpointCaptureCompleteCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: cmdID,
			ThreadID:  proj.Thread.ID,
			Type:      domain.CmdCheckpointCaptureComplete,
		},
		Checkpoint: domain.Checkpoint{
			ID:                 domain.NewCheckpointID(),
			ThreadID:           proj.Thread.ID,
			ScopeID:            scope.ID,
			NodeID:             scope.NodeID,
			OrdinalWithinScope: 0,
			AppRunOrdinal:      &zero,
			Status:             domain.CheckpointStatusError,
			CapturedAt:         e.now(),
		},
		Scope: &scope,
	})
	if updated, reqErr := e.requireThread(ctx, proj.Thread.ID); reqErr == nil {
		return updated, nil
	}
	return proj, nil
}

func collectRepoCommits(repos []checkpoint.RepoTarget, captured map[string]*checkpoint.Checkpoint, now time.Time) (map[string]string, string, time.Time) {
	repoCommits := make(map[string]string, len(captured))
	var firstOID string
	capturedAt := now
	for _, r := range repos {
		if cp := captured[r.Name]; cp != nil {
			repoCommits[r.Name] = cp.CommitOID
			if firstOID == "" {
				firstOID = cp.CommitOID
				capturedAt = cp.CapturedAt
			}
		}
	}
	return repoCommits, firstOID, capturedAt
}

func (e *Checkpoints) handleCheckpointCapture(ctx context.Context, eff domain.OutboxEffect) error {
	proj, ok, err := e.threadsService.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok || proj.Thread.DeletedAt != nil {
		return err
	}
	cwd, err := e.workspacesService.resolveThreadCwd(ctx, proj)
	if err != nil {
		return err
	}

	scope := ensureDefaultScope(&proj, cwd, e.now())
	var run *domain.Run
	if eff.Request.RunID != nil {
		run = findRun(&proj, *eff.Request.RunID)
	}

	ordinal := nextCheckpointOrdinal(&proj, run)
	parentCPID := latestReadyCheckpointID(&proj)
	cmdID := domain.CommandID(fmt.Sprintf("cmd_cp_complete_%s", eff.ID))
	complete := func(cp domain.Checkpoint) error {
		_, err := e.dispatch(ctx, domain.CheckpointCaptureCompleteCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: cmdID,
				ThreadID:  proj.Thread.ID,
				Type:      domain.CmdCheckpointCaptureComplete,
			},
			Checkpoint: cp,
			Scope:      &scope,
		})
		return err
	}

	if e.disableCheckpoints || e.checkpoints == nil {
		return complete(uncapturedCheckpoint(&proj, scope, eff.Request.RunID, domain.CheckpointStatusMissing, e.now()))
	}

	nodeID := checkpointNodeID(scope, run)

	if repos, multi, repoErr := e.resolveThreadRepos(ctx, proj); repoErr == nil && multi {
		parentRef := ""
		if ordinal > 0 {
			if prev := latestReadyCheckpoint(&proj); prev != nil && prev.Ref != "" {
				parentRef = string(prev.Ref)
			} else if ref, refErr := checkpoint.RefName(string(proj.Thread.ID), ordinal-1); refErr == nil {
				parentRef = ref
			}
		}
		captured, capErr := e.checkpoints.CaptureMulti(ctx, repos, string(proj.Thread.ID), ordinal, parentRef, true)
		if capErr != nil {
			status := domain.CheckpointStatusError
			if errors.Is(capErr, checkpoint.ErrNotGitRepo) {
				status = domain.CheckpointStatusMissing
			}
			return complete(uncapturedCheckpoint(&proj, scope, eff.Request.RunID, status, e.now()))
		}
		ref, _ := checkpoint.RefName(string(proj.Thread.ID), ordinal)
		repoCommits, firstOID, capturedAt := collectRepoCommits(repos, captured, e.now())
		files, totals := e.captureMultiDiffSummary(ctx, &proj, repos, ordinal, ref)
		ord := ordinal
		return complete(domain.Checkpoint{
			ID:                 domain.NewCheckpointID(),
			ThreadID:           proj.Thread.ID,
			ScopeID:            scope.ID,
			RunID:              eff.Request.RunID,
			NodeID:             nodeID,
			ParentCheckpointID: parentCPID,
			OrdinalWithinScope: ordinal,
			AppRunOrdinal:      &ord,
			Ref:                domain.CheckpointRef(ref),
			CommitSHA:          firstOID,
			RepoCommits:        repoCommits,
			Status:             domain.CheckpointStatusReady,
			Files:              files,
			FilesTotal:         totals,
			CapturedAt:         capturedAt,
		})
	}

	var captured *checkpoint.Checkpoint
	if ordinal == 0 {
		captured, err = e.checkpoints.CaptureBaseline(ctx, cwd, string(proj.Thread.ID))
	} else {
		parentRef := ""
		if prev := latestReadyCheckpoint(&proj); prev != nil && prev.Ref != "" {
			parentRef = string(prev.Ref)
		} else if ref, refErr := checkpoint.RefName(string(proj.Thread.ID), ordinal-1); refErr == nil {
			parentRef = ref
		}
		captured, err = e.checkpoints.Capture(ctx, checkpoint.CaptureOptions{
			RepoDir:      cwd,
			ThreadID:     string(proj.Thread.ID),
			Ordinal:      ordinal,
			ParentRef:    parentRef,
			SkipIfExists: true,
		})
	}
	if err != nil {
		status := domain.CheckpointStatusError
		if errors.Is(err, checkpoint.ErrNotGitRepo) {
			status = domain.CheckpointStatusMissing
		}
		return complete(uncapturedCheckpoint(&proj, scope, eff.Request.RunID, status, e.now()))
	}

	files, totals, authoredPaths, authoredFiltered := e.captureDiffSummary(ctx, &proj, cwd, ordinal, captured.Ref)
	ord := ordinal
	return complete(domain.Checkpoint{
		ID:                    domain.NewCheckpointID(),
		ThreadID:              proj.Thread.ID,
		ScopeID:               scope.ID,
		RunID:                 eff.Request.RunID,
		NodeID:                nodeID,
		ParentCheckpointID:    parentCPID,
		OrdinalWithinScope:    ordinal,
		AppRunOrdinal:         &ord,
		Ref:                   domain.CheckpointRef(captured.Ref),
		CommitSHA:             captured.CommitOID,
		Status:                domain.CheckpointStatusReady,
		Files:                 files,
		FilesTotal:            totals,
		AuthoredPaths:         authoredPaths,
		AuthoredPathsFiltered: authoredFiltered,
		CapturedAt:            captured.CapturedAt,
	})
}

func (e *Checkpoints) captureDiffSummary(
	ctx context.Context,
	proj *domain.ThreadProjection,
	cwd string,
	ordinal int,
	toRef string,
) ([]domain.CheckpointFileSummary, *domain.CheckpointFileTotals, []string, bool) {
	fromRef := checkpointDiffFromRef(proj, ordinal)
	if fromRef == "" {
		return nil, nil, nil, false
	}
	var diffOpts []checkpoint.DiffOption
	diffOpts = append(diffOpts, checkpoint.WithStatOnly(true))
	var authoredPaths []string
	var authoredFiltered bool
	if authored, filtered, authErr := e.checkpoints.AuthoredPathsBetween(ctx, cwd, fromRef, toRef); authErr == nil && filtered {
		authoredPaths, authoredFiltered = authored, true
		if len(authored) == 0 {
			return []domain.CheckpointFileSummary{}, &domain.CheckpointFileTotals{}, nil, true
		}
		diffOpts = append(diffOpts, checkpoint.WithDiffFilePaths(authored...))
	}
	diffRes, err := e.checkpoints.DiffRefs(ctx, cwd, fromRef, toRef, diffOpts...)
	if err != nil || diffRes == nil {
		return nil, nil, authoredPaths, authoredFiltered
	}
	files, totals := checkpointFileSummary(diffRes)
	return files, totals, authoredPaths, authoredFiltered
}

func checkpointDiffFromRef(proj *domain.ThreadProjection, ordinal int) string {
	if ordinal < 1 {
		return ""
	}
	if prev := latestReadyCheckpoint(proj); prev != nil && prev.Ref != "" {
		return string(prev.Ref)
	}
	if ref, err := checkpoint.RefName(string(proj.Thread.ID), ordinal-1); err == nil {
		return ref
	}
	return ""
}

func checkpointFileSummary(diffRes *checkpoint.DiffResult) ([]domain.CheckpointFileSummary, *domain.CheckpointFileTotals) {
	files := make([]domain.CheckpointFileSummary, len(diffRes.Files))
	for i, f := range diffRes.Files {
		files[i] = domain.CheckpointFileSummary{
			Path:      f.Path,
			Kind:      string(f.Status),
			Additions: f.Insertions,
			Deletions: f.Deletions,
		}
	}
	return files, &domain.CheckpointFileTotals{
		Count:     len(files),
		Additions: diffRes.TotalInsertions,
		Deletions: diffRes.TotalDeletions,
	}
}

func (e *Checkpoints) captureMultiDiffSummary(
	ctx context.Context,
	proj *domain.ThreadProjection,
	repos []checkpoint.RepoTarget,
	ordinal int,
	toRef string,
) ([]domain.CheckpointFileSummary, *domain.CheckpointFileTotals) {
	if ordinal < 1 {
		return nil, nil
	}
	fromRef := checkpointDiffFromRef(proj, ordinal)
	if fromRef == "" {
		return nil, nil
	}
	diffRes, err := e.checkpoints.DiffRefsMulti(ctx, repos, fromRef, toRef, checkpoint.WithStatOnly(true))
	if err != nil || diffRes == nil {
		return nil, nil
	}
	return checkpointFileSummary(diffRes)
}

func latestReadyCheckpointID(proj *domain.ThreadProjection) *domain.CheckpointID {
	prev := latestReadyCheckpoint(proj)
	if prev == nil {
		return nil
	}
	return &prev.ID
}

func checkpointNodeID(scope domain.CheckpointScope, run *domain.Run) domain.NodeID {
	if run != nil && run.RootNodeID != nil {
		return *run.RootNodeID
	}
	return scope.NodeID
}

func uncapturedCheckpoint(
	proj *domain.ThreadProjection,
	scope domain.CheckpointScope,
	runID *domain.RunID,
	status domain.CheckpointStatus,
	now time.Time,
) domain.Checkpoint {
	var run *domain.Run
	if runID != nil {
		run = findRun(proj, *runID)
	}
	ordinal := nextCheckpointOrdinal(proj, run)
	return domain.Checkpoint{
		ID:                 domain.NewCheckpointID(),
		ThreadID:           proj.Thread.ID,
		ScopeID:            scope.ID,
		RunID:              runID,
		NodeID:             checkpointNodeID(scope, run),
		ParentCheckpointID: latestReadyCheckpointID(proj),
		OrdinalWithinScope: ordinal,
		AppRunOrdinal:      &ordinal,
		Status:             status,
		CapturedAt:         now,
	}
}

func (e *Checkpoints) handleProviderThreadRollback(ctx context.Context, eff domain.OutboxEffect) error {
	proj, ok, err := e.threadsService.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok || proj.Thread.DeletedAt != nil {
		return err
	}

	reqID := eff.CommandID
	if proj.Thread.RollbackRequestID != nil {
		reqID = *proj.Thread.RollbackRequestID
	}
	failID := domain.CommandID(fmt.Sprintf("cmd_rb_fail_%s", eff.ID))
	failRollback := func(msg string) error {
		_, err := e.dispatch(ctx, domain.CheckpointRollbackFailCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: failID,
				ThreadID:  eff.ThreadID,
				Type:      domain.CmdCheckpointRollbackFail,
			},
			RequestID: reqID,
			Message:   msg,
		})
		return err
	}

	if eff.Request.CheckpointID == nil {
		return failRollback("rollback effect missing checkpointId")
	}
	targetCP := findCheckpoint(&proj, *eff.Request.CheckpointID)
	if targetCP == nil {
		return failRollback(fmt.Sprintf("checkpoint %s not found", *eff.Request.CheckpointID))
	}
	adapter, err := e.registry.MustGet(proj.Thread.ProviderInstanceID)
	if err != nil {
		return failRollback(err.Error())
	}
	if eff.Request.ShouldRestoreConversation() && !adapter.Capabilities().CanRollbackWithConversation() {
		return failRollback(fmt.Sprintf("provider %s cannot roll back conversation", proj.Thread.ProviderInstanceID))
	}
	cwd, err := e.workspacesService.resolveThreadCwd(ctx, proj)
	if err != nil {
		return failRollback(err.Error())
	}
	leaseKey := string(reqID)
	keepLease := false
	if eff.Request.RestoreFiles {
		if _, ok := e.leases.TryAcquireExclusive(leaseKey, cwd); !ok {
			return errWorkspaceLeaseBusy
		}
		defer func() {
			if !keepLease {
				e.leases.Release(leaseKey)
			}
		}()
		if err := e.checkRollbackIsolation(ctx, proj.Thread.ID, eff.Request.Detail, failRollback); err != nil {
			return err
		}
	}

	if !eff.Request.ShouldRestoreConversation() {
		if err := e.queueRollbackFinish(ctx, eff, reqID, targetCP.ID, nil); err != nil {
			return err
		}
		keepLease = true
		return nil
	}

	targetOrd := targetCP.OrdinalWithinScope
	if targetCP.AppRunOrdinal != nil {
		targetOrd = *targetCP.AppRunOrdinal
	}
	targetType := "provider_turn"
	if targetOrd == 0 {
		targetType = "thread_start"
	}

	var targetPTurn *domain.ProviderTurn
	if targetCP.RunID != nil {
		if run := findRun(&proj, *targetCP.RunID); run != nil && run.ActiveAttemptID != nil {
			for _, turn := range slices.Backward(proj.ProviderTurns) {
				if turn.RunAttemptID != nil && *turn.RunAttemptID == *run.ActiveAttemptID {
					targetPTurn = &turn
					break
				}
			}
		}
	}
	if targetOrd > 0 && targetPTurn == nil {
		return failRollback("the provider recorded no turn for the target run")
	}

	// Coordinate provider conversation rollback BEFORE touching workspace files.
	pt := activeProviderThread(&proj, proj.Thread.ProviderInstanceID)
	if pt == nil ||
		(targetOrd == 0 && proj.Thread.ForkedFrom != nil) ||
		(targetOrd > 0 && targetPTurn.ProviderThreadID != pt.ID) {
		if err := e.queueRollbackFinish(ctx, eff, reqID, targetCP.ID, nil); err != nil {
			return err
		}
		keepLease = true
		return nil
	}
	providerCtx, cancelProvider := context.WithTimeout(ctx, e.setupTimeout)
	defer cancelProvider()
	var existingNative string
	if pt.NativeThreadRef != nil {
		existingNative = pt.NativeThreadRef.NativeID
	}
	if mode, downgraded, err := e.runtimeService.EnforceAllowedRuntimeMode(ctx, proj.Thread.ID, adapter, nil); err != nil {
		return failRollback(fmt.Sprintf("failed to validate runtime mode for rollback: %v", err))
	} else if downgraded {
		proj.Thread.RuntimeMode = mode
	}
	handle, isNewSession, err := e.sessions.EnsureSession(providerCtx, proj.Thread.ID, adapter, provider.OpenSessionInput{
		ThreadID:            proj.Thread.ID,
		ModelSelection:      proj.Thread.ModelSelection,
		InitialNativeThread: existingNative,
		RuntimePolicy: provider.RuntimePolicy{
			RuntimeMode:     proj.Thread.RuntimeMode,
			InteractionMode: proj.Thread.InteractionMode,
			Cwd:             cwd,
		},
	})
	if err != nil {
		return failRollback(fmt.Sprintf("failed to open provider session for rollback: %v", err))
	}
	if isNewSession {
		if err := e.runtimeService.recordProviderSessionAttached(context.WithoutCancel(ctx), proj.Thread.ID, handle.ProviderSession()); err != nil {
			return err
		}
	}
	if rewindErr := handle.RollbackThread(providerCtx, provider.RollbackThreadInput{
		ProviderThread: *pt,
		Target: provider.RollbackTarget{
			Type:          targetType,
			CheckpointID:  targetCP.ID,
			AppRunOrdinal: targetOrd,
			ProviderTurn:  targetPTurn,
		},
		ProviderThreadTurns: heldTurns(&proj, pt.ID),
		Tools:               e.sessions.ToolsFor(handle, proj.Thread),
	}); rewindErr != nil {
		_, err := e.amendThread(context.WithoutCancel(ctx), eff.ThreadID, failID, domain.CmdCheckpointRollbackFail, func(change *threadChange) error {
			return e.abandonRollback(change, fmt.Sprintf("provider conversation rollback failed: %v", rewindErr))
		})
		return err
	}
	if err := e.queueRollbackFinish(ctx, eff, reqID, targetCP.ID, &pt.ID); err != nil {
		return err
	}
	keepLease = true
	return nil
}

func (e *Checkpoints) checkRollbackIsolation(ctx context.Context, threadID domain.ThreadID, detail string, fail func(string) error) error {
	if detail == "force" {
		return nil
	}
	isoRes, isoErr := e.CheckRollbackIsolation(ctx, threadID, detail == "require_worktree")
	if isoErr != nil {
		return fail(isoErr.Error())
	}
	if !isoRes.Isolated {
		return fail(isoRes.Err().Error())
	}
	return nil
}

func (e *Checkpoints) queueRollbackFinish(ctx context.Context, eff domain.OutboxEffect, requestID domain.CommandID, checkpointID domain.CheckpointID, rewound *domain.ProviderThreadID) error {
	_, err := e.amendThread(context.WithoutCancel(ctx), eff.ThreadID, domain.CommandID(fmt.Sprintf("cmd_rb_finish_%s", eff.ID)), domain.CmdCheckpointRollback, func(change *threadChange) error {
		change.addEffect(requestID, domain.OutboxEffectRequest{
			Type:                domain.EffectCheckpointRollbackFinish,
			CheckpointID:        &checkpointID,
			ScopeID:             eff.Request.ScopeID,
			RestoreFiles:        eff.Request.RestoreFiles,
			RestoreConversation: clonePtr(eff.Request.RestoreConversation),
			ProviderThreadID:    rewound,
			Detail:              eff.Request.Detail,
		})
		return nil
	})
	return err
}

func (e *Checkpoints) handleCheckpointRollbackFinish(ctx context.Context, eff domain.OutboxEffect) error {
	leaseKey := string(eff.CommandID)
	defer e.leases.Release(leaseKey)

	proj, ok, err := e.threadsService.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok || proj.Thread.DeletedAt != nil || eff.Request.CheckpointID == nil {
		return err
	}
	reqID := eff.CommandID
	if proj.Thread.RollbackRequestID != nil {
		reqID = *proj.Thread.RollbackRequestID
	}
	failID := domain.CommandID(fmt.Sprintf("cmd_rb_fail_%s", eff.ID))
	failRollback := func(msg string) error {
		if eff.Request.ShouldRestoreConversation() {
			_, err := e.amendThread(context.WithoutCancel(ctx), eff.ThreadID, failID, domain.CmdCheckpointRollbackFail, func(change *threadChange) error {
				return e.abandonRollback(change, msg)
			})
			return err
		}
		_, err := e.dispatch(context.WithoutCancel(ctx), domain.CheckpointRollbackFailCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: failID,
				ThreadID:  eff.ThreadID,
				Type:      domain.CmdCheckpointRollbackFail,
			},
			RequestID: reqID,
			Message:   msg,
		})
		return err
	}
	failOrCancel := func(prefix string, err error) error {
		if ctx.Err() != nil {
			return err
		}
		return failRollback(fmt.Sprintf("%s: %v", prefix, err))
	}

	targetCP := findCheckpoint(&proj, *eff.Request.CheckpointID)
	if targetCP == nil {
		return fmt.Errorf("checkpoint %s not found", *eff.Request.CheckpointID)
	}
	cwd, err := e.workspacesService.resolveThreadCwd(ctx, proj)
	if err != nil {
		return err
	}
	if eff.Request.RestoreFiles {
		if _, ok := e.leases.TryAcquireExclusive(leaseKey, cwd); !ok {
			return errWorkspaceLeaseBusy
		}
	}
	if !eff.Request.ShouldRestoreConversation() && eff.Request.RestoreFiles {
		if err := e.checkRollbackIsolation(ctx, proj.Thread.ID, eff.Request.Detail, failRollback); err != nil {
			return err
		}
	}
	snapshot := e.checkpoints != nil && targetCP.Ref != ""
	completeID := domain.CommandID(fmt.Sprintf("cmd_rb_done_%s", eff.ID))
	_, completed, err := e.store.Receipts().GetByCommandID(ctx, completeID)
	if err != nil {
		return err
	}
	if !completed {
		if proj.Thread.RollbackRequestID == nil {
			return nil
		}
		var redoRef domain.CheckpointRef
		if snapshot && eff.Request.RestoreFiles {
			if repos, multi, repoErr := e.resolveThreadRepos(ctx, proj); repoErr == nil && multi {
				if _, err := e.checkpoints.CaptureRedoMulti(ctx, repos, string(proj.Thread.ID)); err != nil {
					return failOrCancel("pre-rollback redo snapshot failed", err)
				}
				if ref, refErr := checkpoint.RedoRefName(string(proj.Thread.ID)); refErr == nil {
					redoRef = domain.CheckpointRef(ref)
				}
				if err := e.checkpoints.RestoreRefMulti(ctx, repos, string(targetCP.Ref), checkpoint.WithRestoreCurrentRef(string(redoRef))); err != nil {
					return failOrCancel("workspace restore failed", err)
				}
			} else {
				captured, err := e.checkpoints.CaptureRedo(ctx, cwd, string(proj.Thread.ID))
				if err != nil {
					return failOrCancel("pre-rollback redo snapshot failed", err)
				}
				redoRef = domain.CheckpointRef(captured.Ref)
				if err := e.checkpoints.RestoreRef(ctx, cwd, string(targetCP.Ref), checkpoint.WithRestoreCurrentRef(captured.Ref)); err != nil {
					return failOrCancel("workspace restore failed", err)
				}
			}
		}
		scopeID := targetCP.ScopeID
		if eff.Request.ScopeID != nil && *eff.Request.ScopeID != "" {
			scopeID = *eff.Request.ScopeID
		}
		var restoredRef domain.CheckpointRef
		if eff.Request.RestoreFiles {
			restoredRef = targetCP.Ref
		}
		if _, err := e.dispatch(context.WithoutCancel(ctx), domain.CheckpointRollbackCompleteCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: completeID,
				ThreadID:  eff.ThreadID,
				Type:      domain.CmdCheckpointRollbackComplete,
			},
			RequestID:               *proj.Thread.RollbackRequestID,
			ScopeID:                 scopeID,
			CheckpointID:            targetCP.ID,
			RestoredRef:             restoredRef,
			RedoRef:                 redoRef,
			RestoreFiles:            eff.Request.RestoreFiles,
			RestoreConversation:     clonePtr(eff.Request.RestoreConversation),
			RewoundProviderThreadID: eff.Request.ProviderThreadID,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (e *Checkpoints) handleCheckpointRedo(ctx context.Context, eff domain.OutboxEffect) error {
	leaseKey := string(eff.CommandID)
	defer e.leases.Release(leaseKey)

	proj, ok, err := e.threadsService.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok || proj.Thread.DeletedAt != nil {
		return err
	}
	reqID := eff.CommandID
	if proj.Thread.RollbackRequestID != nil {
		reqID = *proj.Thread.RollbackRequestID
	}
	failID := domain.CommandID(fmt.Sprintf("cmd_redo_fail_%s", eff.ID))
	failRedo := func(msg string) error {
		_, err := e.dispatch(context.WithoutCancel(ctx), domain.CheckpointRedoFailCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: failID,
				ThreadID:  eff.ThreadID,
				Type:      domain.CmdCheckpointRedoFail,
			},
			RequestID: reqID,
			Message:   msg,
		})
		return err
	}

	cwd, err := e.workspacesService.resolveThreadCwd(ctx, proj)
	if err != nil {
		return failRedo(err.Error())
	}
	if eff.Request.RestoreFiles {
		if _, ok := e.leases.TryAcquireExclusive(leaseKey, cwd); !ok {
			return errWorkspaceLeaseBusy
		}
		if err := e.checkRollbackIsolation(ctx, proj.Thread.ID, eff.Request.Detail, failRedo); err != nil {
			return err
		}
	}

	completeID := domain.CommandID(fmt.Sprintf("cmd_redo_done_%s", eff.ID))
	_, completed, err := e.store.Receipts().GetByCommandID(ctx, completeID)
	if err != nil {
		return err
	}
	if !completed {
		if proj.Thread.RollbackRequestID == nil {
			return nil
		}
		redo := proj.Thread.RollbackRedo
		if redo == nil {
			return failRedo("no rollback available to redo")
		}
		if e.checkpoints != nil && redo.RestoredFiles && redo.RedoRef != "" {
			if repos, multi, repoErr := e.resolveThreadRepos(ctx, proj); repoErr == nil && multi {
				if err := e.checkpoints.RestoreRefMulti(ctx, repos, string(redo.RedoRef)); err != nil {
					return failRedo(fmt.Sprintf("redo workspace restore failed: %v", err))
				}
			} else if err := e.checkpoints.RestoreRef(ctx, cwd, string(redo.RedoRef)); err != nil {
				return failRedo(fmt.Sprintf("redo workspace restore failed: %v", err))
			}
		}
		if _, err := e.dispatch(context.WithoutCancel(ctx), domain.CheckpointRedoCompleteCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: completeID,
				ThreadID:  eff.ThreadID,
				Type:      domain.CmdCheckpointRedoComplete,
			},
			RequestID: *proj.Thread.RollbackRequestID,
		}); err != nil {
			return err
		}
	}
	if e.checkpoints != nil {
		if repos, multi, repoErr := e.resolveThreadRepos(ctx, proj); repoErr == nil && multi {
			_ = e.checkpoints.DeleteRedoRefMulti(ctx, repos, string(proj.Thread.ID))
		} else {
			_ = e.checkpoints.DeleteRedoRef(ctx, cwd, string(proj.Thread.ID))
		}
	}
	return nil
}

func (e *Checkpoints) handleCheckpointRedoPrune(ctx context.Context, eff domain.OutboxEffect) error {
	if e.checkpoints == nil {
		return nil
	}
	proj, ok, err := e.threadsService.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok || proj.Thread.DeletedAt != nil {
		return err
	}
	cwd, err := e.workspacesService.resolveThreadCwd(ctx, proj)
	if err != nil {
		return nil
	}
	if repos, multi, repoErr := e.resolveThreadRepos(ctx, proj); repoErr == nil && multi {
		if eff.Request.KeepOrdinal != nil {
			_, _ = e.checkpoints.DeleteRefsAfterMulti(ctx, repos, string(proj.Thread.ID), *eff.Request.KeepOrdinal)
		}
		_ = e.checkpoints.DeleteRedoRefMulti(ctx, repos, string(proj.Thread.ID))
		return nil
	}
	if eff.Request.KeepOrdinal != nil {
		_, _ = e.checkpoints.DeleteRefsAfter(ctx, cwd, string(proj.Thread.ID), *eff.Request.KeepOrdinal)
	}
	_ = e.checkpoints.DeleteRedoRef(ctx, cwd, string(proj.Thread.ID))
	return nil
}

func hasBaselineCheckpoint(proj *domain.ThreadProjection, scopeID domain.CheckpointScopeID) bool {
	return slices.ContainsFunc(proj.Checkpoints, func(cp domain.Checkpoint) bool {
		return cp.ScopeID == scopeID && cp.OrdinalWithinScope == 0 && cp.Status != domain.CheckpointStatusStale
	})
}

func latestReadyCheckpoint(proj *domain.ThreadProjection) *domain.Checkpoint {
	var best *domain.Checkpoint
	for i := range proj.Checkpoints {
		cp := &proj.Checkpoints[i]
		if cp.Status != domain.CheckpointStatusReady {
			continue
		}
		if best == nil || cp.OrdinalWithinScope > best.OrdinalWithinScope {
			c := *cp
			best = &c
		}
	}
	return best
}

func nextCheckpointOrdinal(proj *domain.ThreadProjection, run *domain.Run) int {
	if run != nil && run.Ordinal > 0 {
		return run.Ordinal
	}
	maxOrd := -1
	for _, cp := range proj.Checkpoints {
		if cp.Status != domain.CheckpointStatusStale {
			maxOrd = max(maxOrd, cp.OrdinalWithinScope)
		}
	}
	return maxOrd + 1
}

func ensureDefaultScope(proj *domain.ThreadProjection, cwd string, now time.Time) domain.CheckpointScope {
	want := canonicalDirPath(cwd)
	for _, sc := range slices.Backward(proj.CheckpointScopes) {
		if sc.Kind != domain.CheckpointScopeRootRun {
			continue
		}
		var hasAny, hasNonStale bool
		for _, cp := range proj.Checkpoints {
			if cp.ScopeID != sc.ID {
				continue
			}
			hasAny = true
			if cp.Status != domain.CheckpointStatusStale {
				hasNonStale = true
				break
			}
		}
		scopeInvalidated := hasAny && !hasNonStale
		if !scopeInvalidated && canonicalDirPath(sc.Cwd) == want {
			return sc
		}
		break
	}
	return domain.CheckpointScope{
		ID:                  domain.NewCheckpointScopeID(),
		ThreadID:            proj.Thread.ID,
		NodeID:              domain.NewNodeID(),
		Kind:                domain.CheckpointScopeRootRun,
		AdvancesAppRunCount: true,
		Cwd:                 cwd,
		Label:               "workspace",
		CreatedAt:           now,
	}
}
