package app

import (
	"context"
	"fmt"
	"slices"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
)

func deactivateAllowRules(rules []domain.ResolvedPermissionRule) []domain.ResolvedPermissionRule {
	out := make([]domain.ResolvedPermissionRule, len(rules))
	for i, rr := range rules {
		if rr.Rule.Normalized().Action == domain.PermissionRuleAllow {
			rr.Active = false
		}
		out[i] = rr
	}
	return out
}

func (a *App) ResolvePermissionRules(ctx context.Context, projectID domain.ProjectID) ([]domain.ResolvedPermissionRule, string, error) {
	globalCfg := a.Config()
	if projectID == "" {
		return config.MergePermissionRules(globalCfg.PermissionRules, nil, nil, true), "", nil
	}
	project, ok, err := a.engine.Projects.GetProject(ctx, projectID)
	if err != nil {
		return nil, "", err
	}
	if !ok {
		return deactivateAllowRules(config.MergePermissionRules(globalCfg.PermissionRules, nil, nil, false)), "", nil
	}
	repoCfg, repoHash, repoFound, err := config.LoadRepoConfig(project.WorkspaceRoot)
	if err != nil {
		merged := config.MergePermissionRules(globalCfg.PermissionRules, project.PermissionRules, nil, false)
		return deactivateAllowRules(merged), project.WorkspaceRoot, nil
	}
	settings := config.ResolveProjectSettings(globalCfg, project, repoCfg, repoHash, repoFound)
	return settings.PermissionRules, project.WorkspaceRoot, nil
}

func (a *App) SavePermissionRule(ctx context.Context, projectID domain.ProjectID, rule domain.PermissionRule) (domain.PermissionRuleTier, error) {
	norm := rule.Normalized()
	if err := norm.Validate(); err != nil {
		return "", err
	}
	if projectID != "" {
		if _, err := a.AddPermissionRule(ctx, projectID, domain.PermissionRuleTierProject, norm); err != nil {
			return "", err
		}
		return domain.PermissionRuleTierProject, nil
	}
	if _, err := a.AddPermissionRule(ctx, projectID, domain.PermissionRuleTierGlobal, norm); err != nil {
		return "", err
	}
	return domain.PermissionRuleTierGlobal, nil
}

func (a *App) ListPermissionRules(ctx context.Context, projectID domain.ProjectID) ([]domain.ResolvedPermissionRule, error) {
	rules, _, err := a.ResolvePermissionRules(ctx, projectID)
	return rules, err
}

func (a *App) AddPermissionRule(ctx context.Context, projectID domain.ProjectID, tier domain.PermissionRuleTier, rule domain.PermissionRule) ([]domain.ResolvedPermissionRule, error) {
	norm := rule.Normalized()
	if err := norm.Validate(); err != nil {
		return nil, err
	}
	switch tier {
	case domain.PermissionRuleTierProject:
		if projectID == "" {
			return nil, fmt.Errorf("a project is required to save a project-level permission rule")
		}
		if _, err := a.engine.Projects.MutateProject(ctx, projectID, func(p *domain.Project) error {
			if slices.ContainsFunc(p.PermissionRules, func(existing domain.PermissionRule) bool {
				return existing.SameTargetAndAction(norm)
			}) {
				return nil
			}
			p.PermissionRules = append(p.PermissionRules, norm)
			return nil
		}); err != nil {
			return nil, err
		}
	case domain.PermissionRuleTierGlobal:
		if _, err := a.UpdateConfig(func(cfg *config.Config) error {
			if slices.ContainsFunc(cfg.PermissionRules, func(existing domain.PermissionRule) bool {
				return existing.SameTargetAndAction(norm)
			}) {
				return nil
			}
			cfg.PermissionRules = append(cfg.PermissionRules, norm)
			return nil
		}); err != nil {
			return nil, err
		}
	case domain.PermissionRuleTierRepo:
		return nil, fmt.Errorf("repository permission rules must be edited in %s directly", config.RepoConfigFileName)
	default:
		return nil, fmt.Errorf("invalid permission rule tier %q (expected project or global)", tier)
	}
	return a.ListPermissionRules(ctx, projectID)
}

func (a *App) RemovePermissionRule(ctx context.Context, projectID domain.ProjectID, tier domain.PermissionRuleTier, rule domain.PermissionRule) ([]domain.ResolvedPermissionRule, error) {
	target := rule.Normalized()
	switch tier {
	case domain.PermissionRuleTierProject:
		if projectID == "" {
			return nil, fmt.Errorf("a project is required to remove a project-level permission rule")
		}
		if _, err := a.engine.Projects.MutateProject(ctx, projectID, func(p *domain.Project) error {
			idx := slices.IndexFunc(p.PermissionRules, func(existing domain.PermissionRule) bool {
				return existing.Equal(target)
			})
			if idx < 0 {
				idx = slices.IndexFunc(p.PermissionRules, func(existing domain.PermissionRule) bool {
					return existing.SameTargetAndAction(target)
				})
			}
			if idx < 0 {
				return fmt.Errorf("%w: permission rule %q not found in project", orchestrator.ErrCommandRejected, target.DisplayName())
			}
			p.PermissionRules = slices.Delete(p.PermissionRules, idx, idx+1)
			return nil
		}); err != nil {
			return nil, err
		}
	case domain.PermissionRuleTierGlobal:
		if _, err := a.UpdateConfig(func(cfg *config.Config) error {
			idx := slices.IndexFunc(cfg.PermissionRules, func(existing domain.PermissionRule) bool {
				return existing.Equal(target)
			})
			if idx < 0 {
				idx = slices.IndexFunc(cfg.PermissionRules, func(existing domain.PermissionRule) bool {
					return existing.SameTargetAndAction(target)
				})
			}
			if idx < 0 {
				return fmt.Errorf("permission rule %q not found in global config", target.DisplayName())
			}
			cfg.PermissionRules = slices.Delete(cfg.PermissionRules, idx, idx+1)
			return nil
		}); err != nil {
			return nil, err
		}
	case domain.PermissionRuleTierRepo:
		return nil, fmt.Errorf("repository permission rules are defined in %s and cannot be deleted from local overrides", config.RepoConfigFileName)
	default:
		return nil, fmt.Errorf("invalid permission rule tier %q (expected project or global)", tier)
	}
	return a.ListPermissionRules(ctx, projectID)
}
