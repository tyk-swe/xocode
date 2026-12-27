package orchestrator

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
)

var ErrDuplicateImport = errors.New("session already imported")

type ImportPortableThreadInput struct {
	CommandID       domain.CommandID
	ProjectID       domain.ProjectID
	Title           string
	ModelSelection  domain.ModelSelection
	RuntimeMode     domain.RuntimeMode
	InteractionMode domain.InteractionMode
	Branch          string
	WorktreePath    string
	WorktreeOwned   bool
	SourceThreadID  domain.ThreadID
	Handoff         *domain.ContextHandoff
	RejectDuplicate bool
	CreatedBy       domain.Actor
	CreationSource  domain.CreationSource
}

func (e *Transfers) ImportPortableThread(ctx context.Context, in ImportPortableThreadInput) (domain.ThreadProjection, error) {
	cmdID := cmp.Or(in.CommandID, domain.NewCommandID())
	targetID := domain.NewThreadID()
	if in.CommandID != "" {
		targetID = domain.ThreadID(deterministicPrefixedID("thr", cmdID, "", "import_portable"))
	}
	scope := commandScope{
		BaseCommand: domain.BaseCommand{
			CommandID: cmdID,
			Type:      domain.CmdThreadCreate,
			ThreadID:  targetID,
		},
		create:    targetID,
		generated: in.CommandID == "",
	}

	res, err := execute(ctx, e.commandExecutor, scope, func(state *commandState) (domain.ThreadProjection, error) {
		now := state.target.now
		targetThread := domain.AppThread{
			ID:                 targetID,
			ProjectID:          in.ProjectID,
			Title:              cmp.Or(strings.TrimSpace(in.Title), "Imported Thread"),
			ProviderInstanceID: in.ModelSelection.InstanceID,
			ModelSelection:     in.ModelSelection,
			RuntimeMode:        cmp.Or(in.RuntimeMode, domain.RuntimeModeApprovalRequired),
			InteractionMode:    cmp.Or(in.InteractionMode, domain.DefaultInteractionMode),
			Branch:             in.Branch,
			WorktreePath:       in.WorktreePath,
			WorktreeOwned:      in.WorktreeOwned,
			Lineage:            domain.ThreadLineage{RootThreadID: targetID},
			CreatedBy:          cmp.Or(in.CreatedBy, domain.ActorUser),
			CreationSource:     cmp.Or(in.CreationSource, domain.CreationSourceCLI),
			CreatedAt:          now,
			UpdatedAt:          now,
		}
		state.target.proj.Thread.ProviderInstanceID = in.ModelSelection.InstanceID
		if err := state.target.emit(domain.EventThreadCreated, targetThread, nil, nil); err != nil {
			return domain.ThreadProjection{}, err
		}

		if in.Handoff != nil {
			h := *in.Handoff
			h.ID = domain.NewContextHandoffID()
			h.ThreadID = targetID
			h.Status = domain.ContextHandoffReady
			if h.Strategy == "" {
				h.Strategy = domain.HandoffFullThreadSummary
			}
			h.CreatedAt = now
			h.UpdatedAt = now

			tgtInst := in.ModelSelection.InstanceID
			srcID := cmp.Or(in.SourceThreadID, targetID)
			transfer := domain.ContextTransfer{
				ID:                       domain.ContextTransferID(state.target.id("xfr")),
				Type:                     domain.ContextTransferProviderHandoff,
				SourceThreadID:           srcID,
				TargetThreadID:           targetID,
				SourcePoint:              domain.ContextSourcePoint{ThreadID: srcID},
				TargetProviderInstanceID: &tgtInst,
				Status:                   domain.ContextTransferResolvedPortable,
				Resolution:               &domain.ContextTransferResolution{Strategy: "portable_context"},
				CreatedBy:                targetThread.CreatedBy,
				CreatedAt:                now,
				UpdatedAt:                now,
			}
			if _, _, err := appendTransfer(state.target, transfer, h, nil); err != nil {
				return domain.ThreadProjection{}, err
			}
		}

		return *state.target.proj, nil
	})
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	if res.duplicate {
		existingID := domain.ThreadID(res.receipt.AggregateID)
		if in.RejectDuplicate {
			return domain.ThreadProjection{}, fmt.Errorf("%w: already imported as thread %s (pass --force to import a new copy)", ErrDuplicateImport, existingID)
		}
		return e.requireThread(ctx, existingID)
	}
	return res.value, nil
}

type ImportNativeThreadInput struct {
	CommandID       domain.CommandID
	ProjectID       domain.ProjectID
	Title           string
	Driver          domain.ProviderDriverKind
	ModelSelection  domain.ModelSelection
	NativeSessionID string
	RuntimeMode     domain.RuntimeMode
	InteractionMode domain.InteractionMode
	Branch          string
	WorktreePath    string
	WorktreeOwned   bool
	CreatedBy       domain.Actor
	CreationSource  domain.CreationSource
}

func (e *Transfers) ImportNativeThread(ctx context.Context, in ImportNativeThreadInput) (domain.ThreadProjection, error) {
	nativeID := strings.TrimSpace(in.NativeSessionID)
	if nativeID == "" {
		return domain.ThreadProjection{}, errors.New("native session id is required")
	}
	cmdID := cmp.Or(in.CommandID, domain.NewCommandID())
	targetID := domain.ThreadID(deterministicPrefixedID("thr", cmdID, "", "import_native"))
	scope := commandScope{
		BaseCommand: domain.BaseCommand{
			CommandID: cmdID,
			Type:      domain.CmdThreadCreate,
			ThreadID:  targetID,
		},
		create:    targetID,
		generated: in.CommandID == "",
	}

	res, err := execute(ctx, e.commandExecutor, scope, func(state *commandState) (domain.ThreadProjection, error) {
		now := state.target.now
		targetThread := domain.AppThread{
			ID:                 targetID,
			ProjectID:          in.ProjectID,
			Title:              cmp.Or(strings.TrimSpace(in.Title), "Imported ACP Session"),
			ProviderInstanceID: in.ModelSelection.InstanceID,
			ModelSelection:     in.ModelSelection,
			RuntimeMode:        cmp.Or(in.RuntimeMode, domain.RuntimeModeApprovalRequired),
			InteractionMode:    cmp.Or(in.InteractionMode, domain.DefaultInteractionMode),
			Branch:             in.Branch,
			WorktreePath:       in.WorktreePath,
			WorktreeOwned:      in.WorktreeOwned,
			Lineage:            domain.ThreadLineage{RootThreadID: targetID},
			CreatedBy:          cmp.Or(in.CreatedBy, domain.ActorUser),
			CreationSource:     cmp.Or(in.CreationSource, domain.CreationSourceCLI),
			CreatedAt:          now,
			UpdatedAt:          now,
		}
		state.target.proj.Thread.ProviderInstanceID = in.ModelSelection.InstanceID
		if err := state.target.emit(domain.EventThreadCreated, targetThread, nil, nil); err != nil {
			return domain.ThreadProjection{}, err
		}

		ptID := domain.ProviderThreadID(deterministicPrefixedID("pthr", cmdID, targetID, "import_native"))
		appThreadID := targetID
		driver := cmp.Or(in.Driver, domain.DriverACP)
		pt := domain.ProviderThread{
			ID:                 ptID,
			Driver:             driver,
			ProviderInstanceID: in.ModelSelection.InstanceID,
			AppThreadID:        &appThreadID,
			NativeThreadRef: &domain.ProviderRef{
				Driver:   driver,
				NativeID: nativeID,
				Strength: domain.NativeRefStrong,
			},
			Status:    domain.ProviderThreadIdle,
			CreatedAt: now,
			UpdatedAt: now,
		}
		if err := state.target.emit(domain.EventProviderThreadUpdated, pt, nil, nil); err != nil {
			return domain.ThreadProjection{}, err
		}

		return *state.target.proj, nil
	})
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	if res.duplicate {
		return e.requireThread(ctx, domain.ThreadID(res.receipt.AggregateID))
	}
	return res.value, nil
}
