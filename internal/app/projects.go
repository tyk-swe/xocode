package app

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
)

type ProjectShowResult struct {
	Project  domain.Project                 `json:"project"`
	Settings config.ResolvedProjectSettings `json:"settings"`
}

type ProjectSettingsUpdate struct {
	ProjectID            domain.ProjectID           `json:"projectId"`
	Title                *string                    `json:"title,omitempty"`
	Provider             *domain.ProviderInstanceID `json:"provider,omitempty"`
	Model                *string                    `json:"model,omitempty"`
	ClearModel           bool                       `json:"clearModel,omitempty"`
	UseWorktree          *bool                      `json:"useWorktree,omitempty"`
	ClearUseWorktree     bool                       `json:"clearUseWorktree,omitempty"`
	StartFromOrigin      *bool                      `json:"startFromOrigin,omitempty"`
	ClearStartFromOrigin bool                       `json:"clearStartFromOrigin,omitempty"`
	AutoPull             *bool                      `json:"autoPull,omitempty"`
	ClearAutoPull        bool                       `json:"clearAutoPull,omitempty"`
}

type ProjectTrustResult struct {
	Project     domain.Project `json:"project"`
	Trusted     bool           `json:"trusted"`
	ScriptsHash string         `json:"scriptsHash,omitempty"`
	ScriptCount int            `json:"scriptCount"`
	HookCount   int            `json:"hookCount"`
}

type ProjectScriptAddResult struct {
	Project domain.Project       `json:"project"`
	Script  domain.ProjectScript `json:"script"`
}

type ProjectScriptRemoveResult struct {
	Project domain.Project `json:"project"`
	Removed string         `json:"removed"`
}

func (a *App) ResolveProjectSettings(project domain.Project) (config.ResolvedProjectSettings, error) {
	repoCfg, repoHash, repoFound, err := config.LoadRepoConfig(project.WorkspaceRoot)
	if err != nil {
		return config.ResolvedProjectSettings{}, err
	}
	return config.ResolveProjectSettings(a.Config(), project, repoCfg, repoHash, repoFound), nil
}

func (a *App) ShowProject(ctx context.Context, projectID domain.ProjectID) (ProjectShowResult, error) {
	project, ok, err := a.engine.Projects.GetProject(ctx, projectID)
	if err != nil {
		return ProjectShowResult{}, err
	}
	if !ok {
		return ProjectShowResult{}, fmt.Errorf("%w: %s", orchestrator.ErrProjectNotFound, projectID)
	}
	settings, err := a.ResolveProjectSettings(project)
	if err != nil {
		return ProjectShowResult{}, err
	}
	return ProjectShowResult{Project: project, Settings: settings}, nil
}

func (a *App) UpdateProjectSettings(ctx context.Context, in ProjectSettingsUpdate) (ProjectShowResult, error) {
	if in.Title != nil && strings.TrimSpace(*in.Title) == "" {
		return ProjectShowResult{}, fmt.Errorf("project title cannot be blank")
	}
	if in.Provider != nil {
		id := domain.ProviderInstanceID(strings.TrimSpace(string(*in.Provider)))
		if id == "" {
			return ProjectShowResult{}, fmt.Errorf("provider cannot be blank")
		}
		if _, ok := a.registry.Get(id); !ok {
			return ProjectShowResult{}, fmt.Errorf("provider %q is not registered", id)
		}
	}
	updated, err := a.engine.Projects.MutateProject(ctx, in.ProjectID, func(p *domain.Project) error {
		if in.Title != nil {
			p.Title = strings.TrimSpace(*in.Title)
		}
		switch {
		case in.ClearModel:
			p.DefaultModelSelection = nil
		case in.Provider != nil || in.Model != nil:
			var next domain.ModelSelection
			if p.DefaultModelSelection != nil {
				next = *p.DefaultModelSelection
			}
			if in.Provider != nil {
				next.InstanceID = domain.ProviderInstanceID(strings.TrimSpace(string(*in.Provider)))
			}
			if in.Model != nil {
				next.Model = strings.TrimSpace(*in.Model)
			}
			p.DefaultModelSelection = &next
		}
		switch {
		case in.ClearUseWorktree:
			p.DefaultUseWorktreeOverride = nil
			p.DefaultUseWorktree = false
		case in.UseWorktree != nil:
			v := *in.UseWorktree
			p.DefaultUseWorktreeOverride = &v
			p.DefaultUseWorktree = v
		}
		switch {
		case in.ClearStartFromOrigin:
			p.DefaultStartFromOrigin = nil
		case in.StartFromOrigin != nil:
			v := *in.StartFromOrigin
			p.DefaultStartFromOrigin = &v
		}
		switch {
		case in.ClearAutoPull:
			p.DefaultAutoPull = nil
		case in.AutoPull != nil:
			v := *in.AutoPull
			p.DefaultAutoPull = &v
		}
		return nil
	})
	if err != nil {
		return ProjectShowResult{}, err
	}
	settings, err := a.ResolveProjectSettings(updated)
	if err != nil {
		return ProjectShowResult{}, err
	}
	return ProjectShowResult{Project: updated, Settings: settings}, nil
}

func (a *App) TrustProjectRepoScripts(ctx context.Context, projectID domain.ProjectID, revoke bool) (ProjectTrustResult, error) {
	project, ok, err := a.engine.Projects.GetProject(ctx, projectID)
	if err != nil {
		return ProjectTrustResult{}, err
	}
	if !ok {
		return ProjectTrustResult{}, fmt.Errorf("%w: %s", orchestrator.ErrProjectNotFound, projectID)
	}
	repoCfg, repoHash, repoFound, err := config.LoadRepoConfig(project.WorkspaceRoot)
	if err != nil {
		return ProjectTrustResult{}, err
	}
	if !revoke && !repoFound {
		return ProjectTrustResult{}, fmt.Errorf("no %s found in %s", config.RepoConfigFileName, project.WorkspaceRoot)
	}
	updated, err := a.engine.Projects.MutateProject(ctx, project.ID, func(p *domain.Project) error {
		if revoke {
			p.TrustedRepoScripts = nil
			return nil
		}
		if repoHash == "" {
			p.TrustedRepoScripts = nil
			return nil
		}
		p.TrustedRepoScripts = &domain.RepoScriptTrust{
			ScriptsHash: repoHash,
			TrustedAt:   time.Now().UTC(),
		}
		return nil
	})
	if err != nil {
		return ProjectTrustResult{}, err
	}
	return ProjectTrustResult{
		Project:     updated,
		Trusted:     !revoke,
		ScriptsHash: repoHash,
		ScriptCount: len(repoCfg.Scripts),
		HookCount:   len(repoCfg.Hooks),
	}, nil
}

func (a *App) AddProjectScript(ctx context.Context, projectID domain.ProjectID, script domain.ProjectScript, replace bool) (ProjectScriptAddResult, error) {
	cleaned := domain.ProjectScript{
		Name:         strings.TrimSpace(script.Name),
		Command:      strings.TrimSpace(script.Command),
		Setup:        script.Setup,
		Settle:       script.Settle,
		Async:        script.Async,
		StopOnSettle: script.StopOnSettle,
	}
	if cleaned.Name == "" || cleaned.Command == "" {
		return ProjectScriptAddResult{}, fmt.Errorf("script name and command are required")
	}
	updated, err := a.engine.Projects.MutateProject(ctx, projectID, func(p *domain.Project) error {
		idx := slices.IndexFunc(p.Scripts, func(s domain.ProjectScript) bool {
			return strings.TrimSpace(s.Name) == cleaned.Name
		})
		if idx >= 0 {
			if !replace {
				return fmt.Errorf("project script %q already exists (pass --replace to overwrite)", cleaned.Name)
			}
			p.Scripts[idx] = cleaned
			return nil
		}
		p.Scripts = append(p.Scripts, cleaned)
		return nil
	})
	if err != nil {
		return ProjectScriptAddResult{}, err
	}
	return ProjectScriptAddResult{Project: updated, Script: cleaned}, nil
}

func (a *App) RemoveProjectScript(ctx context.Context, projectID domain.ProjectID, name string) (ProjectScriptRemoveResult, error) {
	target := strings.TrimSpace(name)
	if target == "" {
		return ProjectScriptRemoveResult{}, fmt.Errorf("script name is required")
	}
	updated, err := a.engine.Projects.MutateProject(ctx, projectID, func(p *domain.Project) error {
		idx := slices.IndexFunc(p.Scripts, func(s domain.ProjectScript) bool {
			return strings.TrimSpace(s.Name) == target
		})
		if idx < 0 {
			if repoCfg, _, found, loadErr := config.LoadRepoConfig(p.WorkspaceRoot); loadErr == nil && found {
				if slices.ContainsFunc(repoCfg.Scripts, func(s config.RepoScriptConfig) bool {
					return strings.TrimSpace(s.Name) == target
				}) {
					return fmt.Errorf("script %q is defined in %s and cannot be removed from local overrides; edit %s directly",
						target, config.RepoConfigFileName, config.RepoConfigPath(p.WorkspaceRoot))
				}
			}
			return fmt.Errorf("project script %q not found", target)
		}
		p.Scripts = slices.Delete(p.Scripts, idx, idx+1)
		return nil
	})
	if err != nil {
		return ProjectScriptRemoveResult{}, err
	}
	return ProjectScriptRemoveResult{Project: updated, Removed: target}, nil
}
