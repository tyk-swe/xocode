package orchestrator

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/handoff"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/store"
)

type Transfers struct {
	*commandExecutor
	threadsService    *Threads
	workspacesService *Workspaces
	maxHandoffChars   int
	handoffTokenCap   func() int
	registry          *provider.Registry
	sessions          *SessionManager
}

func (e *Transfers) effectiveHandoffBudget(caps domain.ProviderCapabilities) int {
	tokenCap := 0
	if e.handoffTokenCap != nil {
		tokenCap = e.handoffTokenCap()
	}
	return handoff.EffectiveBudget(e.maxHandoffChars, caps, tokenCap)
}

type ForkThreadResult struct {
	Receipt        domain.CommandReceipt
	TargetThreadID domain.ThreadID
	Projection     domain.ThreadProjection
	Strategy       handoff.ResolutionStrategy
	Transfer       domain.ContextTransfer
	Handoff        *domain.ContextHandoff
	Duplicate      bool
}

type SwitchProviderResult struct {
	Receipt   domain.CommandReceipt
	Strategy  handoff.ResolutionStrategy
	Transfer  domain.ContextTransfer
	Handoff   *domain.ContextHandoff
	Duplicate bool
}

func (e *Transfers) ForkThread(ctx context.Context, cmd domain.ThreadForkCommand) (ForkThreadResult, error) {
	cmd.BaseCommand = normalizedBase(cmd.BaseCommand, domain.CmdThreadFork)
	sourceID := cmp.Or(cmd.SourceThreadID, cmd.ThreadID)
	targetID := cmp.Or(cmd.TargetThreadID, domain.ThreadID(deterministicPrefixedID("thr", cmd.CommandID, sourceID, "fork")))
	scope := commandScope{BaseCommand: domain.BaseCommand{CommandID: cmd.CommandID, Type: cmd.Type, ThreadID: targetID}, create: targetID, source: sourceID, generated: cmd.TargetThreadID == ""}

	res, err := execute(ctx, e.commandExecutor, scope, func(state *commandState) (ForkThreadResult, error) {
		srcProj := state.source
		targetModelSel := srcProj.Thread.ModelSelection
		if cmd.ModelSelection != nil && cmd.ModelSelection.InstanceID != "" {
			targetModelSel = *cmd.ModelSelection
		}
		targetAdapter, err := e.registry.MustGet(targetModelSel.InstanceID)
		if err != nil {
			return ForkThreadResult{}, err
		}
		sourceAdapter, err := e.registry.MustGet(srcProj.Thread.ProviderInstanceID)
		if err != nil {
			return ForkThreadResult{}, err
		}

		caps := targetAdapter.Capabilities()
		if err := e.policy.ValidateModes(srcProj.Thread.RuntimeMode, cmp.Or(srcProj.Thread.InteractionMode, domain.DefaultInteractionMode), targetModelSel.InstanceID, caps); err != nil {
			return ForkThreadResult{}, err
		}
		workspace, err := e.resolveForkWorkspace(ctx, srcProj, targetID, cmd.Workspace)
		if err != nil {
			return ForkThreadResult{}, err
		}

		state.workspace = workspace
		return e.policy.DecideThreadFork(state.target, state.sourceChange, srcProj, cmd, targetModelSel, workspace, sourceAdapter.Driver(), targetAdapter.Driver(), caps, e.effectiveHandoffBudget(caps))
	})
	if err != nil {
		return ForkThreadResult{}, err
	}
	if res.duplicate {
		target := domain.ThreadID(res.receipt.AggregateID)
		proj, err := e.requireThread(ctx, target)
		if err != nil {
			return ForkThreadResult{}, err
		}
		if forkParentID(proj.Thread) != sourceID {
			return ForkThreadResult{}, ErrCommandRejected
		}
		recorded, err := e.recordedTransfer(ctx, res.receipt)
		if err != nil {
			return ForkThreadResult{}, err
		}
		return ForkThreadResult{
			Receipt:        res.receipt,
			TargetThreadID: target,
			Projection:     proj,
			Strategy:       recorded.Strategy,
			Transfer:       recorded.Transfer,
			Handoff:        recorded.Handoff,
			Duplicate:      true,
		}, nil
	}
	result := res.value
	result.Receipt = res.receipt
	return result, nil
}

func (p CommandPolicy) DecideThreadFork(change *threadChange, sourceChange *threadChange, srcProj domain.ThreadProjection, cmd domain.ThreadForkCommand, targetModelSel domain.ModelSelection, workspace threadWorkspace, sourceDriver, targetDriver domain.ProviderDriverKind, caps domain.ProviderCapabilities, maxChars int) (ForkThreadResult, error) {
	targetID, now := change.proj.Thread.ID, change.now
	if srcProj.Thread.DeletedAt != nil {
		return ForkThreadResult{}, ErrThreadDeleted
	}
	if cmd.SideChat {
		if srcProj.Thread.Lineage.SideChat {
			return ForkThreadResult{}, fmt.Errorf("%w: cannot open a side chat from another side chat", ErrCommandRejected)
		}
		if srcProj.Thread.Lineage.IsDelegatedTask() {
			return ForkThreadResult{}, fmt.Errorf("%w: cannot open a side chat from a subagent thread", ErrCommandRejected)
		}
	}

	if err := withinPermissionCeiling(srcProj.Thread, cmd.PermissionCeiling); err != nil {
		return ForkThreadResult{}, err
	}
	sourceRun, fromSpecificTurn, baselineCheckpoint, err := resolveForkSourcePoint(&srcProj, cmd.SourcePoint)
	if err != nil {
		return ForkThreadResult{}, err
	}

	runtimeMode := srcProj.Thread.RuntimeMode
	interactionMode := cmp.Or(srcProj.Thread.InteractionMode, domain.DefaultInteractionMode)
	srcPT := activeProviderThread(&srcProj, srcProj.Thread.ProviderInstanceID)
	hasNativeTurnBoundary := sourceRun != nil && srcPT != nil && nativeTurnOfRun(&srcProj, sourceRun.ID, srcPT.ID) != nil
	handoffSource, strategyPT := &srcProj, srcPT
	if baselineCheckpoint {
		emptyHistory := domain.ThreadProjection{Thread: srcProj.Thread}
		handoffSource, strategyPT, hasNativeTurnBoundary = &emptyHistory, nil, false
	}

	resolution := handoff.ResolveForkStrategy(handoff.ForkStrategyInput{
		SourceProjection:      handoffSource,
		SourceDriver:          sourceDriver,
		SourceInstanceID:      srcProj.Thread.ProviderInstanceID,
		TargetDriver:          targetDriver,
		TargetInstanceID:      targetModelSel.InstanceID,
		TargetCapabilities:    caps,
		SourceRun:             sourceRun,
		SourceProviderThread:  strategyPT,
		FromSpecificTurn:      fromSpecificTurn,
		HasNativeTurnBoundary: hasNativeTurnBoundary,
		SourceBusy:            p.ActiveRun(&srcProj) != nil,
		MaxChars:              maxChars,
		Now:                   now,
	})

	rel := domain.ThreadRelationshipFork
	srcID := srcProj.Thread.ID
	createdBy := cmp.Or(cmd.CreatedBy, domain.ActorUser)
	creationSource := cmp.Or(cmd.CreationSource, domain.CreationSourceCLI)

	forkOrigin := &domain.ThreadForkOrigin{Type: "run", ThreadID: srcID}
	if sourceRun != nil {
		forkOrigin.RunID = sourceRun.ID
	}
	if cmd.SourcePoint.Type == "checkpoint" {
		forkOrigin.Type = "checkpoint"
		forkOrigin.CheckpointID = cmd.SourcePoint.CheckpointID
	}

	defaultTitle := srcProj.Thread.Title + " (fork)"
	if cmd.SideChat {
		defaultTitle = srcProj.Thread.Title + " (side chat)"
	}

	lineage := domain.ThreadLineage{
		ParentThreadID:       &srcID,
		RelationshipToParent: &rel,
		RootThreadID:         cmp.Or(srcProj.Thread.Lineage.RootThreadID, srcID),
	}
	var targetGroup *domain.ThreadGroup
	if cmd.SideChat {
		contextID := srcID
		lineage.SideChat = true
		lineage.SideChatContextThreadID = &contextID
	} else if cmd.Group != nil && strings.TrimSpace(cmd.Group.ID) != "" {
		targetGroup = &domain.ThreadGroup{
			ID:    strings.TrimSpace(cmd.Group.ID),
			Title: domain.NormalizeThreadGroupTitle(cmd.Group.Title),
		}
	} else if domain.CanShareThreadGroup(srcProj.Thread) {
		if srcProj.Thread.Group != nil {
			g := *srcProj.Thread.Group
			targetGroup = &g
		} else {
			g := domain.ThreadGroup{
				ID:    uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("grp|%s|%s", change.cmdID, srcID))).String(),
				Title: domain.NormalizeThreadGroupTitle(srcProj.Thread.Title),
			}
			targetGroup = &g
			if sourceChange != nil {
				groupCopy := g
				if err := sourceChange.emit(domain.EventThreadGroupUpdated, ThreadGroupUpdatedPayload{Group: &groupCopy}, nil, nil); err != nil {
					return ForkThreadResult{}, err
				}
			}
		}
	}

	targetThread := domain.AppThread{
		ID:                 targetID,
		ProjectID:          srcProj.Thread.ProjectID,
		Title:              cmp.Or(strings.TrimSpace(cmd.Title), defaultTitle),
		ProviderInstanceID: targetModelSel.InstanceID,
		ModelSelection:     targetModelSel,
		RuntimeMode:        runtimeMode,
		InteractionMode:    interactionMode,
		Branch:             workspace.branch,
		WorktreePath:       workspace.worktreePath,
		WorktreeOwned:      workspace.owned,
		RepoWorktrees:      slices.Clone(workspace.repoWorktrees),
		Lineage:            lineage,
		Group:              targetGroup,
		ForkedFrom:         forkOrigin,
		CreatedBy:          createdBy,
		CreationSource:     creationSource,
		CreatedAt:          now,
		UpdatedAt:          now,
	}

	srcPoint := domain.ContextSourcePoint{ThreadID: srcID}
	if sourceRun != nil {
		rid := sourceRun.ID
		srcPoint.RunID = &rid
	}
	if srcPT != nil && srcPT.NativeThreadRef != nil {
		srcPoint.ProviderThreadRef = cloneProviderRef(srcPT.NativeThreadRef)
	}

	srcInst, tgtInst := srcProj.Thread.ProviderInstanceID, targetModelSel.InstanceID
	transfer := domain.ContextTransfer{
		ID:                       domain.ContextTransferID(change.id("xfr")),
		Type:                     domain.ContextTransferFork,
		SourceThreadID:           srcID,
		TargetThreadID:           targetID,
		SourcePoint:              srcPoint,
		SourceProviderInstanceID: &srcInst,
		TargetProviderInstanceID: &tgtInst,
		Status:                   domain.ContextTransferResolvedPortable,
		Resolution:               &domain.ContextTransferResolution{Strategy: string(resolution.Strategy)},
		CreatedBy:                createdBy,
		CreatedAt:                now,
		UpdatedAt:                now,
	}

	change.proj.Thread.ProviderInstanceID = tgtInst
	if err := change.emit(domain.EventThreadCreated, targetThread, nil, nil); err != nil {
		return ForkThreadResult{}, err
	}

	history := resolution.Handoff
	if resolution.Strategy == handoff.StrategyNativeFork {
		transfer.Status = domain.ContextTransferResolvedNative
		transfer.Resolution.ProviderThreadRef = srcPoint.ProviderThreadRef
		history = handoff.BuildHandoffAt(&srcProj, srcPoint.RunID, handoff.EffectiveBudget(maxChars, caps), now)
	}
	appended, stored, err := appendTransfer(change, transfer, *history, forkOrigin)
	if err != nil {
		return ForkThreadResult{}, err
	}
	if resolution.Handoff != nil {
		resolution.Handoff = &stored
	}

	return ForkThreadResult{
		TargetThreadID: targetID,
		Projection:     *change.proj,
		Strategy:       resolution.Strategy,
		Transfer:       appended,
		Handoff:        resolution.Handoff,
	}, nil
}

func (e *Transfers) resolveForkWorkspace(
	ctx context.Context,
	srcProj domain.ThreadProjection,
	targetThreadID domain.ThreadID,
	strategy *domain.WorkspaceStrategy,
) (threadWorkspace, error) {
	if strategy == nil || strategy.Type == "" || strategy.Type == "existing_worktree" {
		wtPath := srcProj.Thread.WorktreePath
		branch := srcProj.Thread.Branch
		if strategy != nil {
			wtPath = cmp.Or(strings.TrimSpace(strategy.WorktreePath), wtPath)
			branch = cmp.Or(strings.TrimSpace(strategy.Branch), branch)
		}
		sameWT := wtPath == srcProj.Thread.WorktreePath
		var repoWTs []domain.ThreadRepoWorktree
		if sameWT {
			repoWTs = slices.Clone(srcProj.Thread.RepoWorktrees)
		}
		return threadWorkspace{
			branch:        branch,
			worktreePath:  wtPath,
			owned:         srcProj.Thread.WorktreeOwned && sameWT,
			repoWorktrees: repoWTs,
		}, nil
	}
	switch strategy.Type {
	case "root":
		return threadWorkspace{}, nil
	case domain.WorkspaceStrategyWorktree:
		project, ok, err := e.store.Projects().Get(ctx, srcProj.Thread.ProjectID, false)
		if err != nil {
			return threadWorkspace{}, err
		}
		if !ok {
			return threadWorkspace{}, ErrProjectNotFound
		}
		cwd, err := e.workspacesService.resolveThreadCwd(ctx, srcProj)
		if err != nil {
			return threadWorkspace{}, err
		}
		return provisionDerivedWorkspace(ctx, e.worktreeCache, project, srcProj, cwd, targetThreadID, CreateThreadInput{
			CreateWorktree: true,
			Branch:         strategy.Branch,
			BaseBranch:     strategy.BaseRef,
			WorktreePath:   strategy.WorktreePath,
		})
	default:
		return threadWorkspace{}, fmt.Errorf("%w: unsupported fork workspace strategy %q", ErrCommandRejected, strategy.Type)
	}
}

func resolveForkSourcePoint(srcProj *domain.ThreadProjection, sp domain.ThreadForkSourcePoint) (*domain.Run, bool, bool, error) {
	switch sp.Type {
	case "run":
		run := findRun(srcProj, sp.RunID)
		if run == nil {
			return nil, false, false, fmt.Errorf("%w: %s", ErrRunNotFound, sp.RunID)
		}
		return run, true, false, nil
	case "checkpoint":
		cp := findCheckpoint(srcProj, sp.CheckpointID)
		if cp == nil {
			return nil, false, false, fmt.Errorf("%w: %s", ErrCheckpointNotFound, sp.CheckpointID)
		}
		if cp.RunID != nil {
			return findRun(srcProj, *cp.RunID), true, false, nil
		}
		return nil, true, cp.OrdinalWithinScope == 0, nil
	default:
		for _, r := range slices.Backward(srcProj.Runs) {
			if r.Status == domain.RunStatusCompleted || r.Status == domain.RunStatusWaiting ||
				r.Status == domain.RunStatusInterrupted || r.Status == domain.RunStatusFailed {
				return &r, false, false, nil
			}
		}
		return nil, false, false, nil
	}
}

func (e *Transfers) SwitchProvider(ctx context.Context, cmd domain.ProviderSwitchCommand) (SwitchProviderResult, error) {
	cmd.BaseCommand = normalizedBase(cmd.BaseCommand, domain.CmdProviderSwitch)
	scope := commandScope{BaseCommand: cmd.BaseCommand}
	res, err := execute(ctx, e.commandExecutor, scope, func(state *commandState) (SwitchProviderResult, error) {
		targetAdapter, err := e.registry.MustGet(cmd.ModelSelection.InstanceID)
		if err != nil {
			return SwitchProviderResult{}, err
		}
		sourceAdapter, err := e.registry.MustGet(state.target.proj.Thread.ProviderInstanceID)
		if err != nil {
			return SwitchProviderResult{}, err
		}
		caps := targetAdapter.Capabilities()
		var activeStoreKey string
		if state.target.proj.Thread.ActiveProviderThreadID != nil {
			if pt := findProviderThread(state.target.proj, *state.target.proj.Thread.ActiveProviderThreadID); pt != nil && !pt.ScheduledSession && !isRetired(*pt) {
				if activeAdapter, ok := e.registry.Get(pt.ProviderInstanceID); ok {
					activeStoreKey = provider.SessionStoreKey(activeAdapter)
				}
			}
		}
		return e.policy.DecideProviderSwitchWithEndpoints(state.target, cmd, ProviderSwitchEndpoints{
			SourceDriver:                sourceAdapter.Driver(),
			SourceInstanceID:            sourceAdapter.InstanceID(),
			SourceSessionStoreKey:       provider.SessionStoreKey(sourceAdapter),
			ActiveThreadSessionStoreKey: activeStoreKey,
			TargetDriver:                targetAdapter.Driver(),
			TargetSessionStoreKey:       provider.SessionStoreKey(targetAdapter),
			TargetCapabilities:          caps,
		}, e.effectiveHandoffBudget(caps))
	})
	if err != nil {
		return SwitchProviderResult{}, err
	}
	if res.duplicate {
		return e.recordedTransfer(ctx, res.receipt)
	}
	result := res.value
	result.Receipt = res.receipt
	return result, nil
}

type ProviderSwitchEndpoints struct {
	SourceDriver                domain.ProviderDriverKind
	SourceInstanceID            domain.ProviderInstanceID
	SourceSessionStoreKey       string
	ActiveThreadSessionStoreKey string
	TargetDriver                domain.ProviderDriverKind
	TargetSessionStoreKey       string
	TargetCapabilities          domain.ProviderCapabilities
}

func (p CommandPolicy) DecideProviderSwitch(change *threadChange, cmd domain.ProviderSwitchCommand, srcInst domain.ProviderInstanceID, caps domain.ProviderCapabilities, maxChars int) (SwitchProviderResult, error) {
	return p.DecideProviderSwitchWithEndpoints(change, cmd, ProviderSwitchEndpoints{
		SourceInstanceID:   srcInst,
		TargetCapabilities: caps,
	}, maxChars)
}

func (p CommandPolicy) DecideProviderSwitchWithEndpoints(change *threadChange, cmd domain.ProviderSwitchCommand, endpoints ProviderSwitchEndpoints, maxChars int) (SwitchProviderResult, error) {
	proj, now := change.proj, change.now
	srcInst := endpoints.SourceInstanceID
	caps := endpoints.TargetCapabilities
	tgtInst := cmd.ModelSelection.InstanceID
	if proj.Thread.DeletedAt != nil {
		return SwitchProviderResult{}, ErrThreadDeleted
	}
	if active := p.ActiveRun(proj); active != nil {
		return SwitchProviderResult{}, fmt.Errorf("%w: cannot switch provider while run %s is %s", ErrActiveRunInProgress, active.ID, active.Status)
	}

	targetRuntime := proj.Thread.RuntimeMode
	if cmd.RuntimeMode != nil {
		targetRuntime = *cmd.RuntimeMode
	}
	targetInteraction := proj.Thread.InteractionMode
	if cmd.InteractionMode != nil {
		targetInteraction = *cmd.InteractionMode
	}

	if err := p.ValidateModes(targetRuntime, targetInteraction, tgtInst, caps); err != nil {
		return SwitchProviderResult{}, err
	}

	if cmd.RuntimeMode != nil && *cmd.RuntimeMode != proj.Thread.RuntimeMode {
		if err := change.emit(domain.EventThreadRuntimeModeUpdated, ThreadRuntimeModeUpdatedPayload{
			RuntimeMode: *cmd.RuntimeMode,
		}, nil, nil); err != nil {
			return SwitchProviderResult{}, err
		}
	}
	if cmd.InteractionMode != nil && *cmd.InteractionMode != proj.Thread.InteractionMode {
		if err := change.emit(domain.EventThreadInteractionModeUpdated, ThreadInteractionModeUpdatedPayload{
			InteractionMode: *cmd.InteractionMode,
		}, nil, nil); err != nil {
			return SwitchProviderResult{}, err
		}
	}

	srcPT := activeProviderThreadForSwitch(proj, srcInst, endpoints.SourceDriver, endpoints.SourceSessionStoreKey, endpoints.ActiveThreadSessionStoreKey)
	resolution := handoff.ResolveProviderSwitchStrategy(handoff.ProviderSwitchStrategyInput{
		SourceProjection:      proj,
		SourceDriver:          endpoints.SourceDriver,
		SourceInstanceID:      srcInst,
		SourceSessionStoreKey: endpoints.SourceSessionStoreKey,
		SourceProviderThread:  srcPT,
		TargetDriver:          endpoints.TargetDriver,
		TargetInstanceID:      tgtInst,
		TargetSessionStoreKey: endpoints.TargetSessionStoreKey,
		TargetCapabilities:    caps,
		MaxChars:              maxChars,
		Now:                   now,
	})

	if err := change.emit(domain.EventThreadProviderSwitched, ThreadProviderSwitchedPayload{
		ProviderInstanceID: tgtInst,
		ModelSelection:     cmd.ModelSelection,
		ClearActiveThread:  resolution.Strategy == handoff.StrategyPortableContext,
	}, nil, nil); err != nil {
		return SwitchProviderResult{}, err
	}

	transfer := domain.ContextTransfer{
		ID:                       domain.ContextTransferID(change.id("xfr")),
		Type:                     domain.ContextTransferProviderHandoff,
		SourceThreadID:           cmd.ThreadID,
		TargetThreadID:           cmd.ThreadID,
		SourcePoint:              domain.ContextSourcePoint{ThreadID: cmd.ThreadID},
		SourceProviderInstanceID: &srcInst,
		TargetProviderInstanceID: &tgtInst,
		Resolution:               &domain.ContextTransferResolution{Strategy: string(resolution.Strategy)},
		CreatedBy:                domain.ActorUser,
		CreatedAt:                now,
		UpdatedAt:                now,
	}
	if resolution.Handoff == nil {
		transfer.Status = domain.ContextTransferConsumed
		transfer.ConsumedAt = &now
		if err := change.emit(domain.EventContextTransferCreated, transfer, nil, nil); err != nil {
			return SwitchProviderResult{}, err
		}
		if resolution.Strategy == handoff.StrategyNativeReattach {
			if err := retargetQueued(change, cmd.ModelSelection); err != nil {
				return SwitchProviderResult{}, err
			}
			change.addEffect(cmd.CommandID, domain.OutboxEffectRequest{
				Type:   domain.EffectProviderSessionDetach,
				Reason: fmt.Sprintf("Switched provider from %s to %s", srcInst, tgtInst),
			})
		}
	} else {
		transfer.Status = domain.ContextTransferResolvedPortable
		if err := supersedeContext(change); err != nil {
			return SwitchProviderResult{}, err
		}
		appended, history, err := appendTransfer(change, transfer, *resolution.Handoff, nil)
		if err != nil {
			return SwitchProviderResult{}, err
		}
		transfer, resolution.Handoff = appended, &history
		if err := retargetQueued(change, cmd.ModelSelection); err != nil {
			return SwitchProviderResult{}, err
		}
		change.addEffect(cmd.CommandID, domain.OutboxEffectRequest{
			Type:   domain.EffectProviderSessionDetach,
			Reason: fmt.Sprintf("Switched provider from %s to %s", srcInst, tgtInst),
		})
	}

	change.invalidateCompaction = true
	return SwitchProviderResult{
		Strategy: resolution.Strategy,
		Transfer: transfer,
		Handoff:  resolution.Handoff,
	}, nil
}

func (e *Transfers) recordedTransfer(ctx context.Context, receipt domain.CommandReceipt) (SwitchProviderResult, error) {
	res := SwitchProviderResult{Receipt: receipt, Duplicate: true}
	events, err := e.store.Events().Read(ctx, store.EventQuery{CommandID: receipt.CommandID})
	if err != nil {
		return SwitchProviderResult{}, err
	}
	for _, se := range events {
		switch se.Event.Type {
		case domain.EventContextTransferCreated:
			transfer, err := decodePayload[domain.ContextTransfer](se.Event)
			if err != nil {
				return SwitchProviderResult{}, err
			}
			res.Transfer = transfer
			if transfer.Resolution != nil {
				res.Strategy = handoff.ResolutionStrategy(transfer.Resolution.Strategy)
			}
		case domain.EventContextHandoffUpdated:
			h, err := decodePayload[domain.ContextHandoff](se.Event)
			if err != nil {
				return SwitchProviderResult{}, err
			}
			res.Handoff = &h
		}
	}
	if res.Transfer.ID == "" {
		return SwitchProviderResult{}, fmt.Errorf("no transfer recorded for command %s", receipt.CommandID)
	}
	if res.Strategy == handoff.StrategyNativeFork || res.Strategy == handoff.StrategyNativeReattach {
		res.Handoff = nil
	}
	return res, nil
}
