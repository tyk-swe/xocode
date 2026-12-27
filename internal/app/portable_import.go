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
	CommandID       domain.CommandID           `json:"commandId,omitempty"`
	Project         string                     `json:"project,omitempty"`
	Provider        domain.ProviderInstanceID  `json:"provider,omitempty"`
	Model           string                     `json:"model,omitempty"`
	Title           string                     `json:"title,omitempty"`
	RuntimeMode     domain.RuntimeMode         `json:"runtimeMode,omitempty"`
	InteractionMode domain.InteractionMode     `json:"interactionMode,omitempty"`
	Branch          string                     `json:"branch,omitempty"`
	SourceFormat    string                     `json:"sourceFormat,omitempty"`
	SourceSessionID string                     `json:"sourceSessionId,omitempty"`
	Messages        []domain.HistoricalMessage `json:"messages,omitempty"`
	Payload         []byte                     `json:"payload,omitempty"`
	Force           bool                       `json:"force,omitempty"`
	CreationSource  domain.CreationSource      `json:"creationSource,omitempty"`
}

func (a *App) ImportPortableSession(ctx context.Context, in ImportPortableSessionInput) (domain.ThreadProjection, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	sourceFormat := export.SourceFormat(strings.ToLower(strings.TrimSpace(in.SourceFormat)))
	sourceSessionID := strings.TrimSpace(in.SourceSessionID)
	title := strings.TrimSpace(in.Title)
	branch := strings.TrimSpace(in.Branch)
	messages := in.Messages

	if len(in.Payload) > 0 {
		if int64(len(in.Payload)) > export.MaxImportBytes {
			return domain.ThreadProjection{}, fmt.Errorf("import payload exceeds %d byte limit", export.MaxImportBytes)
		}
		parsed, err := export.ParseSession(in.Payload, sourceFormat)
		if err != nil {
			return domain.ThreadProjection{}, err
		}
		sourceFormat = parsed.SourceFormat
		sourceSessionID = cmp.Or(sourceSessionID, parsed.SourceSessionID)
		title = cmp.Or(title, parsed.Title)
		branch = cmp.Or(branch, parsed.Branch)
		messages = parsed.Messages
	}

	if len(messages) == 0 {
		return domain.ThreadProjection{}, errors.New("imported session contains no conversation messages")
	}

	projectQuery := strings.TrimSpace(in.Project)
	project, err := a.resolveOrEnsureImportProject(ctx, projectQuery)
	if err != nil {
		return domain.ThreadProjection{}, err
	}

	selection, err := a.resolveSelection(ctx, &project, domain.ModelSelection{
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
	importedHandoff := handoff.BuildImportedHandoff(title, string(sourceFormat), messages, budget, time.Now().UTC())

	var cmdID domain.CommandID
	rejectDuplicate := false
	if !in.Force {
		cmdID = in.CommandID
		if cmdID == "" {
			cmdID = deterministicPortableImportCommandID(project.ID, sourceFormat, sourceSessionID, messages)
		}
		rejectDuplicate = true
	}

	var sourceThreadID domain.ThreadID
	if sourceFormat == export.SourceXocode && sourceSessionID != "" {
		sourceThreadID = domain.ThreadID(sourceSessionID)
	}

	return a.engine.Transfers.ImportPortableThread(ctx, orchestrator.ImportPortableThreadInput{
		CommandID:       cmdID,
		ProjectID:       project.ID,
		Title:           cmp.Or(title, "Imported Session"),
		ModelSelection:  selection,
		RuntimeMode:     runtimeMode,
		InteractionMode: interactionMode,
		Branch:          branch,
		SourceThreadID:  sourceThreadID,
		Handoff:         importedHandoff,
		RejectDuplicate: rejectDuplicate,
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

func deterministicPortableImportCommandID(projectID domain.ProjectID, format export.SourceFormat, sourceSessionID string, messages []domain.HistoricalMessage) domain.CommandID {
	h := sha256.New()
	_, _ = h.Write([]byte("portable-import\x00"))
	_, _ = h.Write([]byte(projectID))
	_, _ = h.Write([]byte("\x00"))
	_, _ = h.Write([]byte(cmp.Or(string(format), "auto")))
	_, _ = h.Write([]byte("\x00"))
	if trimmed := strings.TrimSpace(sourceSessionID); trimmed != "" {
		_, _ = h.Write([]byte("id:"))
		_, _ = h.Write([]byte(trimmed))
	} else {
		_, _ = h.Write([]byte("msgs:"))
		for _, m := range messages {
			_, _ = h.Write([]byte(m.Role))
			_, _ = h.Write([]byte("\x1f"))
			_, _ = h.Write([]byte(m.Text))
			_, _ = h.Write([]byte("\x1e"))
		}
	}
	sum := hex.EncodeToString(h.Sum(nil))
	return domain.CommandID("cmd_imp_" + sum[:24])
}
