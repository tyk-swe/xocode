package app

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
)

type ListNativeSessionsInput struct {
	ProviderInstanceID domain.ProviderInstanceID `json:"providerInstanceId"`
	Project            string                    `json:"project,omitempty"`
	Cwd                string                    `json:"cwd,omitempty"`
}

type ImportNativeSessionInput struct {
	ProviderInstanceID domain.ProviderInstanceID `json:"providerInstanceId"`
	NativeSessionID    string                    `json:"nativeSessionId"`
	Project            string                    `json:"project,omitempty"`
	Title              string                    `json:"title,omitempty"`
	Model              string                    `json:"model,omitempty"`
	RuntimeMode        domain.RuntimeMode        `json:"runtimeMode,omitempty"`
	InteractionMode    domain.InteractionMode    `json:"interactionMode,omitempty"`
}

func (a *App) ListNativeSessions(ctx context.Context, in ListNativeSessionsInput) ([]provider.NativeSessionInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	id := domain.ProviderInstanceID(strings.TrimSpace(string(in.ProviderInstanceID)))
	if id == "" {
		return nil, fmt.Errorf("provider instance id is required")
	}
	adapter, err := a.registry.MustGet(id)
	if err != nil {
		return nil, err
	}
	lister, ok := adapter.(provider.NativeSessionLister)
	if !ok {
		return nil, fmt.Errorf("provider %q (%s) does not support listing native sessions", id, adapter.Driver())
	}
	cwd := strings.TrimSpace(in.Cwd)
	if cwd == "" && strings.TrimSpace(in.Project) != "" {
		project, err := a.ResolveProject(ctx, in.Project)
		if err != nil {
			return nil, err
		}
		cwd = project.WorkspaceRoot
	}
	return lister.ListNativeSessions(ctx, cwd)
}

func (a *App) ImportNativeSession(ctx context.Context, in ImportNativeSessionInput) (domain.ThreadProjection, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	nativeID := strings.TrimSpace(in.NativeSessionID)
	if nativeID == "" {
		return domain.ThreadProjection{}, fmt.Errorf("native session id is required")
	}
	id := domain.ProviderInstanceID(strings.TrimSpace(string(in.ProviderInstanceID)))
	if id == "" {
		return domain.ThreadProjection{}, fmt.Errorf("provider instance id is required")
	}
	adapter, err := a.registry.MustGet(id)
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	project, err := a.ResolveProject(ctx, in.Project)
	if err != nil {
		return domain.ThreadProjection{}, err
	}

	cfg := a.Config()
	model := strings.TrimSpace(in.Model)
	if model == "" {
		if pcfg, ok := cfg.Providers[id]; ok {
			model = strings.TrimSpace(pcfg.DefaultModel)
		}
	}
	runtimeMode := cmp.Or(in.RuntimeMode, cfg.Defaults.RuntimeMode, domain.RuntimeModeApprovalRequired)
	interactionMode := cmp.Or(in.InteractionMode, cfg.Defaults.InteractionMode, domain.DefaultInteractionMode)
	if !adapter.Capabilities().SupportsInteractionMode(interactionMode) {
		interactionMode = domain.DefaultInteractionMode
	}

	return a.engine.Transfers.ImportNativeThread(ctx, orchestrator.ImportNativeThreadInput{
		ProjectID: project.ID,
		Title:     cmp.Or(strings.TrimSpace(in.Title), fmt.Sprintf("Imported %s (%s)", adapter.DisplayName(), nativeID)),
		Driver:    adapter.Driver(),
		ModelSelection: domain.ModelSelection{
			InstanceID: id,
			Model:      model,
		},
		NativeSessionID: nativeID,
		RuntimeMode:     runtimeMode,
		InteractionMode: interactionMode,
		CreatedBy:       domain.ActorUser,
		CreationSource:  domain.CreationSourceCLI,
	})
}
