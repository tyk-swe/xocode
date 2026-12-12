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

func (w *Checkpoints) ensureBaselineCheckpoint(ctx context.Context, proj domain.ThreadProjection, cwd string, scope domain.CheckpointScope) (domain.ThreadProjection, error) {
	if w.disableCheckpoints || w.checkpoints == nil || hasBaselineCheckpoint(&proj) {
		return proj, nil
	}
	baseCP, err := w.checkpoints.CaptureBaseline(ctx, cwd, string(proj.Thread.ID))
	if err != nil || baseCP == nil {
		return proj, nil
	}
	zero := 0
	_, err = w.dispatch(ctx, domain.CheckpointCaptureCompleteCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.CommandID(fmt.Sprintf("cmd_cp_baseline_%s", proj.Thread.ID)),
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
	return w.requireThread(ctx, proj.Thread.ID)
}

func (w *Checkpoints) handleCheckpointCapture(ctx context.Context, eff domain.OutboxEffect) error {
	proj, ok, err := w.threadsService.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok || proj.Thread.DeletedAt != nil {
		return err
	}
	cwd, err := w.workspacesService.resolveThreadCwd(ctx, proj)
	if err != nil {
		return err
	}

	scope := ensureDefaultScope(&proj, cwd, w.now())
	var run *domain.Run
	if eff.Request.RunID != nil {
		run = findRun(&proj, *eff.Request.RunID)
	}

	ordinal := nextCheckpointOrdinal(&proj, run)
	parentCPID := latestReadyCheckpointID(&proj)
	cmdID := domain.CommandID(fmt.Sprintf("cmd_cp_complete_%s", eff.ID))
	complete := func(cp domain.Checkpoint) error {
		_, err := w.dispatch(ctx, domain.CheckpointCaptureCompleteCommand{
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

	if w.disableCheckpoints || w.checkpoints == nil {
		return complete(uncapturedCheckpoint(&proj, scope, eff.Request.RunID, domain.CheckpointStatusMissing, w.now()))
	}

	var captured *checkpoint.Checkpoint
	if ordinal == 0 {
		captured, err = w.checkpoints.CaptureBaseline(ctx, cwd, string(proj.Thread.ID))
	} else {
		proj, err = w.ensureBaselineCheckpoint(ctx, proj, cwd, scope)
		if err != nil {
			return err
		}
		parentRef := ""
		if prev := latestReadyCheckpoint(&proj); prev != nil && prev.Ref != "" {
			parentRef = string(prev.Ref)
		} else if ref, refErr := checkpoint.RefName(string(proj.Thread.ID), ordinal-1); refErr == nil {
			parentRef = ref
		}
		captured, err = w.checkpoints.Capture(ctx, checkpoint.CaptureOptions{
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
		return complete(uncapturedCheckpoint(&proj, scope, eff.Request.RunID, status, w.now()))
	}

	nodeID := scope.NodeID
	if run != nil && run.RootNodeID != nil {
		nodeID = *run.RootNodeID
	}
	files, totals := w.captureDiffSummary(ctx, &proj, cwd, ordinal, captured.Ref)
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
		Ref:                domain.CheckpointRef(captured.Ref),
		CommitSHA:          captured.CommitOID,
		Status:             domain.CheckpointStatusReady,
		Files:              files,
		FilesTotal:         totals,
		CapturedAt:         captured.CapturedAt,
	})
}

func (w *Checkpoints) captureDiffSummary(
	ctx context.Context,
	proj *domain.ThreadProjection,
	cwd string,
	ordinal int,
	toRef string,
) ([]domain.CheckpointFileSummary, *domain.CheckpointFileTotals) {
	if ordinal < 1 {
		return nil, nil
	}
	var fromRef string
	if prev := latestReadyCheckpoint(proj); prev != nil && prev.Ref != "" {
		fromRef = string(prev.Ref)
	} else if ref, err := checkpoint.RefName(string(proj.Thread.ID), ordinal-1); err == nil {
		fromRef = ref
	}
	if fromRef == "" {
		return nil, nil
	}
	diffRes, err := w.checkpoints.DiffRefs(ctx, cwd, fromRef, toRef, checkpoint.WithStatOnly(true))
	if err != nil || diffRes == nil {
		return nil, nil
	}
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

func latestReadyCheckpointID(proj *domain.ThreadProjection) *domain.CheckpointID {
	prev := latestReadyCheckpoint(proj)
	if prev == nil {
		return nil
	}
	return &prev.ID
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
	nodeID := scope.NodeID
	if run != nil && run.RootNodeID != nil {
		nodeID = *run.RootNodeID
	}
	ordinal := nextCheckpointOrdinal(proj, run)
	return domain.Checkpoint{
		ID:                 domain.NewCheckpointID(),
		ThreadID:           proj.Thread.ID,
		ScopeID:            scope.ID,
		RunID:              runID,
		NodeID:             nodeID,
		ParentCheckpointID: latestReadyCheckpointID(proj),
		OrdinalWithinScope: ordinal,
		AppRunOrdinal:      &ordinal,
		Status:             status,
		CapturedAt:         now,
	}
}

func (w *Checkpoints) handleProviderThreadRollback(ctx context.Context, eff domain.OutboxEffect) error {
	proj, ok, err := w.threadsService.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok || proj.Thread.DeletedAt != nil {
		return err
	}

	reqID := eff.CommandID
	if proj.Thread.RollbackRequestID != nil {
		reqID = *proj.Thread.RollbackRequestID
	}
	failID := domain.CommandID(fmt.Sprintf("cmd_rb_fail_%s", eff.ID))
	failRollback := func(msg string) error {
		_, err := w.dispatch(ctx, domain.CheckpointRollbackFailCommand{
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
	adapter, err := w.registry.MustGet(proj.Thread.ProviderInstanceID)
	if err != nil {
		return failRollback(err.Error())
	}
	if !adapter.Capabilities().CanRollbackWithConversation() {
		return failRollback(fmt.Sprintf("provider %s cannot roll back conversation", proj.Thread.ProviderInstanceID))
	}
	cwd, err := w.workspacesService.resolveThreadCwd(ctx, proj)
	if err != nil {
		return failRollback(err.Error())
	}
	if eff.Request.RestoreFiles && eff.Request.Detail != "force" {
		isoRes, isoErr := w.CheckRollbackIsolation(ctx, proj.Thread.ID)
		if isoErr != nil {
			return failRollback(isoErr.Error())
		}
		if !isoRes.Isolated {
			return failRollback(isoRes.Err().Error())
		}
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
		return w.queueRollbackFinish(ctx, eff, reqID, targetCP.ID, nil)
	}
	providerCtx, cancelProvider := context.WithTimeout(ctx, w.setupTimeout)
	defer cancelProvider()
	var existingNative string
	if pt.NativeThreadRef != nil {
		existingNative = pt.NativeThreadRef.NativeID
	}
	handle, isNewSession, err := w.sessions.EnsureSession(providerCtx, proj.Thread.ID, adapter, provider.OpenSessionInput{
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
		if err := w.runtimeService.recordProviderSessionAttached(context.WithoutCancel(ctx), proj.Thread.ID, handle.ProviderSession()); err != nil {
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
		Tools:               w.sessions.ToolsFor(handle, proj.Thread),
	}); rewindErr != nil {
		_, err := w.amendThread(context.WithoutCancel(ctx), eff.ThreadID, failID, domain.CmdCheckpointRollbackFail, func(change *threadChange) error {
			return w.abandonRollback(change, fmt.Sprintf("provider conversation rollback failed: %v", rewindErr))
		})
		return err
	}
	return w.queueRollbackFinish(ctx, eff, reqID, targetCP.ID, &pt.ID)
}

func (w *Checkpoints) queueRollbackFinish(ctx context.Context, eff domain.OutboxEffect, requestID domain.CommandID, checkpointID domain.CheckpointID, rewound *domain.ProviderThreadID) error {
	_, err := w.amendThread(context.WithoutCancel(ctx), eff.ThreadID, domain.CommandID(fmt.Sprintf("cmd_rb_finish_%s", eff.ID)), domain.CmdCheckpointRollback, func(change *threadChange) error {
		change.addEffect(requestID, domain.OutboxEffectRequest{
			Type:             domain.EffectCheckpointRollbackFinish,
			CheckpointID:     &checkpointID,
			ScopeID:          eff.Request.ScopeID,
			RestoreFiles:     eff.Request.RestoreFiles,
			ProviderThreadID: rewound,
		})
		return nil
	})
	return err
}

func (w *Checkpoints) handleCheckpointRollbackFinish(ctx context.Context, eff domain.OutboxEffect) error {
	proj, ok, err := w.threadsService.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok || proj.Thread.DeletedAt != nil || eff.Request.CheckpointID == nil {
		return err
	}
	targetCP := findCheckpoint(&proj, *eff.Request.CheckpointID)
	if targetCP == nil {
		return fmt.Errorf("checkpoint %s not found", *eff.Request.CheckpointID)
	}
	cwd, err := w.workspacesService.resolveThreadCwd(ctx, proj)
	if err != nil {
		return err
	}
	snapshot := w.checkpoints != nil && targetCP.Ref != ""
	completeID := domain.CommandID(fmt.Sprintf("cmd_rb_done_%s", eff.ID))
	_, completed, err := w.store.Receipts().GetByCommandID(ctx, completeID)
	if err != nil {
		return err
	}
	if !completed {
		if proj.Thread.RollbackRequestID == nil {
			return nil
		}
		if snapshot && eff.Request.RestoreFiles {
			if err := w.checkpoints.RestoreRef(ctx, cwd, string(targetCP.Ref)); err != nil {
				return fmt.Errorf("workspace restore failed after provider rollback: %w", err)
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
		if _, err := w.dispatch(context.WithoutCancel(ctx), domain.CheckpointRollbackCompleteCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: completeID,
				ThreadID:  eff.ThreadID,
				Type:      domain.CmdCheckpointRollbackComplete,
			},
			RequestID:               *proj.Thread.RollbackRequestID,
			ScopeID:                 scopeID,
			CheckpointID:            targetCP.ID,
			RestoredRef:             restoredRef,
			RewoundProviderThreadID: eff.Request.ProviderThreadID,
		}); err != nil {
			return err
		}
	}
	if snapshot {
		_, _ = w.checkpoints.DeleteRefsAfter(ctx, cwd, string(proj.Thread.ID), targetCP.OrdinalWithinScope)
	}
	return nil
}

func hasBaselineCheckpoint(proj *domain.ThreadProjection) bool {
	return slices.ContainsFunc(proj.Checkpoints, func(cp domain.Checkpoint) bool {
		return cp.OrdinalWithinScope == 0 && cp.Status != domain.CheckpointStatusStale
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
	if i := slices.IndexFunc(proj.CheckpointScopes, func(sc domain.CheckpointScope) bool {
		return sc.Kind == domain.CheckpointScopeRootRun
	}); i >= 0 {
		return proj.CheckpointScopes[i]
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
