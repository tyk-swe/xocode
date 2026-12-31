package orchestrator

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

var ErrImportThreadDiverged = errors.New("imported thread has diverged locally")

const (
	metaImportSource         = "importSource"
	metaImportFingerprint    = "importFingerprint"
	metaImportMessageCount   = "importMessageCount"
	metaImportTranscriptPath = "importTranscriptPath"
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
		adapter, err := e.registry.MustGet(in.ModelSelection.InstanceID)
		if err != nil {
			return domain.ThreadProjection{}, err
		}
		runtimeMode := cmp.Or(in.RuntimeMode, domain.RuntimeModeApprovalRequired)
		interactionMode := cmp.Or(in.InteractionMode, domain.DefaultInteractionMode)
		if err := e.policy.ValidateModes(runtimeMode, interactionMode, in.ModelSelection.InstanceID, adapter.Capabilities()); err != nil {
			return domain.ThreadProjection{}, err
		}
		now := state.target.now
		targetThread := domain.AppThread{
			ID:                 targetID,
			ProjectID:          in.ProjectID,
			Title:              cmp.Or(strings.TrimSpace(in.Title), "Imported Thread"),
			ProviderInstanceID: in.ModelSelection.InstanceID,
			ModelSelection:     in.ModelSelection,
			RuntimeMode:        runtimeMode,
			InteractionMode:    interactionMode,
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
	CommandID         domain.CommandID
	ProjectID         domain.ProjectID
	Title             string
	Driver            domain.ProviderDriverKind
	ModelSelection    domain.ModelSelection
	NativeSessionID   string
	RuntimeMode       domain.RuntimeMode
	InteractionMode   domain.InteractionMode
	Branch            string
	WorktreePath      string
	WorktreeOwned     bool
	CreatedBy         domain.Actor
	CreationSource    domain.CreationSource
	Messages          []provider.ImportedMessage
	ImportFingerprint string
	TranscriptPath    string
}

func (e *Transfers) ImportNativeThread(ctx context.Context, in ImportNativeThreadInput) (domain.ThreadProjection, error) {
	nativeID := strings.TrimSpace(in.NativeSessionID)
	if nativeID == "" {
		return domain.ThreadProjection{}, errors.New("native session id is required")
	}
	driver := cmp.Or(in.Driver, domain.DriverACP)
	messages := normalizeImportedMessages(in.Messages)
	in.Messages = messages

	if in.CommandID != "" {
		receipt, found, err := e.matchingReceipt(ctx, in.CommandID, domain.CmdThreadCreate, "")
		if err != nil {
			return domain.ThreadProjection{}, err
		}
		if found {
			if receipt.Status == domain.ReceiptRejected {
				return domain.ThreadProjection{}, rejectedReceiptError(receipt)
			}
			return e.requireThread(ctx, domain.ThreadID(receipt.AggregateID))
		}
	}

	if existing, found, err := e.store.Projections().FindByNativeSession(ctx, in.ModelSelection.InstanceID, driver, nativeID); err != nil {
		return domain.ThreadProjection{}, err
	} else if found {
		return e.reconcileNativeThreadImport(ctx, existing.Thread.ID, in, driver, nativeID)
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
			Title:              cmp.Or(strings.TrimSpace(in.Title), "Imported Native Session"),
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
		meta := buildImportMetadata(in.ImportFingerprint, len(in.Messages), in.TranscriptPath)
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
			Metadata:  meta,
			CreatedAt: now,
			UpdatedAt: now,
		}
		if err := state.target.emit(domain.EventProviderThreadUpdated, pt, nil, nil); err != nil {
			return domain.ThreadProjection{}, err
		}

		if err := emitImportedMessages(state.target, targetID, in.Messages, 0, cmp.Or(in.CreationSource, domain.CreationSourceCLI), now); err != nil {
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

func (e *Transfers) reconcileNativeThreadImport(
	ctx context.Context,
	threadID domain.ThreadID,
	in ImportNativeThreadInput,
	driver domain.ProviderDriverKind,
	nativeID string,
) (domain.ThreadProjection, error) {
	cmdID := cmp.Or(in.CommandID, domain.NewCommandID())
	scope := commandScope{
		BaseCommand: domain.BaseCommand{
			CommandID: cmdID,
			Type:      domain.CmdThreadCreate,
			ThreadID:  threadID,
		},
		generated: in.CommandID == "",
	}

	res, err := execute(ctx, e.commandExecutor, scope, func(state *commandState) (domain.ThreadProjection, error) {
		proj := state.target.proj
		ptIdx := -1
		for i := range proj.ProviderThreads {
			pt := proj.ProviderThreads[i]
			if pt.NativeThreadRef != nil && pt.NativeThreadRef.NativeID == nativeID &&
				pt.Driver == driver && pt.ProviderInstanceID == in.ModelSelection.InstanceID {
				ptIdx = i
				break
			}
		}
		if ptIdx < 0 {
			return *proj, nil
		}

		pt := proj.ProviderThreads[ptIdx]
		prevFingerprint := metadataString(pt.Metadata, metaImportFingerprint)
		prevCount := metadataInt(pt.Metadata, metaImportMessageCount)
		nextFingerprint := strings.TrimSpace(in.ImportFingerprint)

		if nextFingerprint != "" && prevFingerprint != "" && nextFingerprint == prevFingerprint {
			return *proj, nil
		}
		if len(in.Messages) == 0 && prevCount == 0 && nextFingerprint == prevFingerprint {
			return *proj, nil
		}

		if len(proj.Runs) > 0 {
			return domain.ThreadProjection{}, fmt.Errorf(
				"%w: thread %s has %d local xocode run(s); refusing to overwrite",
				ErrImportThreadDiverged, threadID, len(proj.Runs),
			)
		}
		if len(proj.Messages) != prevCount {
			return domain.ThreadProjection{}, fmt.Errorf(
				"%w: thread %s has %d messages but last import recorded %d",
				ErrImportThreadDiverged, threadID, len(proj.Messages), prevCount,
			)
		}
		if len(in.Messages) < prevCount {
			return domain.ThreadProjection{}, fmt.Errorf(
				"%w: transcript has %d messages, fewer than previously imported %d",
				ErrImportThreadDiverged, len(in.Messages), prevCount,
			)
		}
		for i := range prevCount {
			if proj.Messages[i].Role != in.Messages[i].Role || proj.Messages[i].Text != in.Messages[i].Text {
				return domain.ThreadProjection{}, fmt.Errorf(
					"%w: transcript diverged at message %d",
					ErrImportThreadDiverged, i,
				)
			}
		}

		now := state.target.now
		if len(in.Messages) > prevCount {
			if err := emitImportedMessages(state.target, threadID, in.Messages, prevCount, cmp.Or(in.CreationSource, domain.CreationSourceCLI), now); err != nil {
				return domain.ThreadProjection{}, err
			}
		}

		updatedPT := pt
		updatedPT.Metadata = maps.Clone(pt.Metadata)
		if updatedPT.Metadata == nil {
			updatedPT.Metadata = make(map[string]any)
		}
		for k, v := range buildImportMetadata(nextFingerprint, len(in.Messages), in.TranscriptPath) {
			updatedPT.Metadata[k] = v
		}
		updatedPT.UpdatedAt = now
		if err := state.target.emit(domain.EventProviderThreadUpdated, updatedPT, nil, nil); err != nil {
			return domain.ThreadProjection{}, err
		}
		return *state.target.proj, nil
	})
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	if res.duplicate {
		return e.requireThread(ctx, threadID)
	}
	return res.value, nil
}

func buildImportMetadata(fingerprint string, messageCount int, transcriptPath string) map[string]any {
	meta := map[string]any{
		metaImportSource:       "native_transcript",
		metaImportMessageCount: messageCount,
	}
	if fp := strings.TrimSpace(fingerprint); fp != "" {
		meta[metaImportFingerprint] = fp
	}
	if p := strings.TrimSpace(transcriptPath); p != "" {
		meta[metaImportTranscriptPath] = p
	}
	return meta
}

func metadataString(m map[string]any, key string) string {
	if len(m) == 0 {
		return ""
	}
	if v, ok := m[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func metadataInt(m map[string]any, key string) int {
	if len(m) == 0 {
		return 0
	}
	switch v := m[key].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	default:
		return 0
	}
}

func normalizeImportedMessages(in []provider.ImportedMessage) []provider.ImportedMessage {
	if len(in) == 0 {
		return nil
	}
	out := make([]provider.ImportedMessage, 0, len(in))
	for _, m := range in {
		text := strings.TrimSpace(m.Text)
		if text == "" {
			continue
		}
		m.Text = text
		m.Role = cmp.Or(m.Role, domain.MessageRoleUser)
		out = append(out, m)
	}
	return out
}

func emitImportedMessages(
	target *threadChange,
	threadID domain.ThreadID,
	messages []provider.ImportedMessage,
	startIndex int,
	source domain.CreationSource,
	fallbackTime time.Time,
) error {
	for i := startIndex; i < len(messages); i++ {
		m := messages[i]
		createdBy := domain.ActorUser
		switch m.Role {
		case domain.MessageRoleAssistant:
			createdBy = domain.ActorAgent
		case domain.MessageRoleSystem:
			createdBy = domain.ActorSystem
		}
		ts := m.Timestamp
		if ts.IsZero() {
			ts = fallbackTime
		}
		msgID := domain.MessageID(deterministicPrefixedID("msg", domain.CommandID(threadID), threadID, "import_"+strconv.Itoa(i)))
		msg := domain.ConversationMessage{
			ID:             msgID,
			ThreadID:       threadID,
			Role:           m.Role,
			Text:           m.Text,
			Streaming:      false,
			CreatedBy:      createdBy,
			CreationSource: source,
			CreatedAt:      ts.UTC(),
			UpdatedAt:      ts.UTC(),
		}
		if err := target.emit(domain.EventMessageUpdated, MessageUpdatedPayload{Message: msg}, nil, nil); err != nil {
			return err
		}
	}
	return nil
}
