package app

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/export"
	"github.com/tyk-swe/xocode/internal/handoff"
	"github.com/tyk-swe/xocode/internal/orchestrator"
)

type ImportPortableSessionInput struct {
	Project         string                    `json:"project"`
	Provider        domain.ProviderInstanceID `json:"provider,omitempty"`
	Model           string                    `json:"model,omitempty"`
	Title           string                    `json:"title,omitempty"`
	RuntimeMode     domain.RuntimeMode        `json:"runtimeMode,omitempty"`
	InteractionMode domain.InteractionMode    `json:"interactionMode,omitempty"`
	SourceFormat    export.SourceFormat       `json:"sourceFormat,omitempty"`
	Payload         []byte                    `json:"payload"`
	Force           bool                      `json:"force,omitempty"`
	CreationSource  domain.CreationSource     `json:"creationSource,omitempty"`
}

func (a *App) ImportPortableSession(ctx context.Context, in ImportPortableSessionInput) (domain.ThreadProjection, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	if int64(len(in.Payload)) > export.MaxImportBytes {
		return domain.ThreadProjection{}, fmt.Errorf("import payload exceeds %d byte limit", export.MaxImportBytes)
	}
	parsed, err := export.ParseSession(ctx, in.Payload, in.SourceFormat)
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	title := cmp.Or(strings.TrimSpace(in.Title), parsed.Title)

	project, err := a.resolveOrEnsureImportProject(ctx, strings.TrimSpace(in.Project))
	if err != nil {
		return domain.ThreadProjection{}, err
	}

	selection, _, err := a.resolveSelectionWithFallback(ctx, &project, domain.ModelSelection{
		InstanceID: domain.ProviderInstanceID(strings.TrimSpace(string(in.Provider))),
		Model:      strings.TrimSpace(in.Model),
	})
	if err != nil {
		return domain.ThreadProjection{}, err
	}

	var caps domain.ProviderCapabilities
	if adapter, err := a.registry.MustGet(selection.InstanceID); err == nil {
		caps = adapter.Capabilities()
	}

	cfg := a.Config()
	runtimeMode := cmp.Or(in.RuntimeMode, cfg.Defaults.RuntimeMode, domain.RuntimeModeApprovalRequired)
	interactionMode := cmp.Or(in.InteractionMode, cfg.Defaults.InteractionMode, domain.DefaultInteractionMode)
	if !caps.SupportsInteractionMode(interactionMode) {
		interactionMode = domain.DefaultInteractionMode
	}

	budget := handoff.EffectiveBudget(0, caps, cfg.Compaction.HandoffTokenCap)
	importedHandoff := handoff.BuildImportedHandoff(title, string(parsed.SourceFormat), parsed.Messages, budget, time.Now().UTC())

	var cmdID domain.CommandID
	if !in.Force {
		cmdID = deterministicPortableImportCommandID(project.ID, parsed)
	}

	var sourceThreadID domain.ThreadID
	if parsed.SourceFormat == export.SourceXocode {
		sourceThreadID = domain.ThreadID(parsed.SourceSessionID)
	}

	return a.engine.Transfers.ImportPortableThread(ctx, orchestrator.ImportPortableThreadInput{
		CommandID:       cmdID,
		ProjectID:       project.ID,
		Title:           cmp.Or(title, "Imported Session"),
		ModelSelection:  selection,
		RuntimeMode:     runtimeMode,
		InteractionMode: interactionMode,
		SourceThreadID:  sourceThreadID,
		Handoff:         importedHandoff,
		RejectDuplicate: !in.Force,
		CreatedBy:       domain.ActorUser,
		CreationSource:  cmp.Or(in.CreationSource, domain.CreationSourceCLI),
	})
}

func (a *App) resolveOrEnsureImportProject(ctx context.Context, query string) (domain.Project, error) {
	if query == "" {
		return domain.Project{}, errors.New("target project is required")
	}
	project, err := a.ResolveProject(ctx, query)
	if err == nil {
		return project, nil
	}
	if !errors.Is(err, orchestrator.ErrProjectNotFound) || !isExplicitWorkspacePath(query) {
		return domain.Project{}, err
	}
	info, statErr := os.Stat(query)
	if statErr != nil || !info.IsDir() {
		return domain.Project{}, err
	}
	ensured, _, ensureErr := a.EnsureProject(ctx, query)
	return ensured, ensureErr
}

func deterministicPortableImportCommandID(projectID domain.ProjectID, parsed export.ParsedSession) domain.CommandID {
	h := sha256.New()
	_, _ = h.Write([]byte("portable-import\x00"))
	_, _ = h.Write([]byte(projectID))
	_, _ = h.Write([]byte("\x00"))
	_, _ = h.Write([]byte(parsed.SourceFormat))
	_, _ = h.Write([]byte("\x00"))
	if parsed.SourceSessionID != "" {
		_, _ = h.Write([]byte("id:"))
		_, _ = h.Write([]byte(parsed.SourceSessionID))
	} else {
		_, _ = h.Write([]byte("msgs:"))
		for _, m := range parsed.Messages {
			_, _ = h.Write([]byte(m.Role))
			_, _ = h.Write([]byte("\x1f"))
			_, _ = h.Write([]byte(m.Text))
			_, _ = h.Write([]byte("\x1e"))
		}
	}
	sum := hex.EncodeToString(h.Sum(nil))
	return domain.CommandID("cmd_imp_" + sum[:24])
}
