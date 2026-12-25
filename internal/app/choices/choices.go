package choices

import (
	"cmp"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

func DefaultModel(cfg config.Config, project *domain.Project, providers []domain.ProviderInstanceID) domain.ModelSelection {
	return Model(cfg, project, domain.ModelSelection{}, providers)
}

func DefaultModelWithAvailability(cfg config.Config, project *domain.Project, providers, available []domain.ProviderInstanceID) domain.ModelSelection {
	return ModelWithAvailability(cfg, project, domain.ModelSelection{}, providers, available)
}

func Model(cfg config.Config, project *domain.Project, explicit domain.ModelSelection, providers []domain.ProviderInstanceID) domain.ModelSelection {
	return ModelWithAvailability(cfg, project, explicit, providers, nil)
}

func ModelWithAvailability(cfg config.Config, project *domain.Project, explicit domain.ModelSelection, providers, available []domain.ProviderInstanceID) domain.ModelSelection {
	var preferred domain.ModelSelection
	if project != nil && project.DefaultModelSelection != nil {
		preferred = *project.DefaultModelSelection
	}
	id := explicit.InstanceID
	if len(providers) == 0 {
		id = cmp.Or(id, preferred.InstanceID, cfg.Defaults.Provider)
	} else if id == "" {
		id = selectDefaultProvider(cfg, preferred.InstanceID, providers, available)
	}
	defaults := cfg.Defaults
	options := map[string]any{}
	if defaults.Effort != "" {
		options["effort"] = defaults.Effort
	}
	if defaults.FastMode {
		options["fastMode"] = true
	}
	model := cfg.Providers[id].DefaultModel
	if defaults.Provider == id {
		model = cmp.Or(defaults.Model, model)
	}
	if preferred.InstanceID == "" || id == preferred.InstanceID {
		model = cmp.Or(preferred.Model, model)
		options = MergeOptions(options, preferred.Options)
	}
	return domain.ModelSelection{InstanceID: id, Model: cmp.Or(strings.TrimSpace(explicit.Model), model), Options: MergeOptions(options, explicit.Options)}
}

func selectDefaultProvider(
	cfg config.Config,
	projectDefault domain.ProviderInstanceID,
	providers, available []domain.ProviderInstanceID,
) domain.ProviderInstanceID {
	if projectDefault != "" && slices.Contains(providers, projectDefault) {
		return projectDefault
	}
	if (cfg.HasExplicitDefaultProvider() || cfg.HasExplicitDefaultModel()) && slices.Contains(providers, cfg.Defaults.Provider) {
		return cfg.Defaults.Provider
	}
	if len(available) > 0 {
		if cfg.Defaults.Provider != "" && slices.Contains(available, cfg.Defaults.Provider) && slices.Contains(providers, cfg.Defaults.Provider) {
			return cfg.Defaults.Provider
		}
		if fallback := pickDeterministicAvailable(providers, available); fallback != "" {
			return fallback
		}
	}
	if cfg.Defaults.Provider != "" && slices.Contains(providers, cfg.Defaults.Provider) {
		return cfg.Defaults.Provider
	}
	return providers[0]
}

func pickDeterministicAvailable(providers, available []domain.ProviderInstanceID) domain.ProviderInstanceID {
	for _, preferred := range []domain.ProviderInstanceID{
		domain.DefaultInstanceIDForDriver(domain.DriverClaude),
		domain.DefaultInstanceIDForDriver(domain.DriverCodex),
	} {
		if slices.Contains(available, preferred) && slices.Contains(providers, preferred) {
			return preferred
		}
	}
	candidates := make([]domain.ProviderInstanceID, 0, len(available))
	for _, id := range available {
		if slices.Contains(providers, id) {
			candidates = append(candidates, id)
		}
	}
	slices.Sort(candidates)
	if len(candidates) > 0 {
		return candidates[0]
	}
	return ""
}

func MergeOptions(base, override map[string]any) map[string]any {
	if len(base)+len(override) == 0 {
		return nil
	}
	out := make(map[string]any, len(base)+len(override))
	maps.Copy(out, base)
	maps.Copy(out, override)
	for _, pair := range [][2]string{{"effort", "reasoningEffort"}, {"fastMode", "serviceTier"}} {
		_, primary := override[pair[0]]
		_, alias := override[pair[1]]
		if alias && !primary {
			delete(out, pair[0])
		} else if _, ok := out[pair[0]]; ok {
			delete(out, pair[1])
		}
	}
	return out
}

func Worktree(configured, project bool, explicit *bool) bool {
	if explicit != nil {
		return *explicit
	}
	return configured || project
}

func Title(prompt string, paths []string) string {
	first, _, _ := strings.Cut(strings.TrimSpace(prompt), "\n")
	title := strings.TrimSpace(first)
	if title == "" && len(paths) > 0 {
		title = filepath.Base(paths[0])
	}
	if runes := []rune(title); len(runes) > 60 {
		return strings.TrimSpace(string(runes[:57])) + "..."
	}
	return cmp.Or(title, "New Thread")
}

func FollowUp(behavior string, caps *domain.ProviderCapabilities) domain.DispatchModeType {
	if behavior == config.FollowUpBehaviorQueue || caps != nil && !caps.Turns.SupportsActiveSteering {
		return domain.DispatchQueueAfterActive
	}
	return domain.DispatchSteerActive
}
