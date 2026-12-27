package choices

import (
	"cmp"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

type ProviderFallback struct {
	Requested      domain.ProviderInstanceID `json:"requested"`
	RequestedModel string                    `json:"requestedModel,omitempty"`
	Selected       domain.ProviderInstanceID `json:"selected"`
	SelectedModel  string                    `json:"selectedModel,omitempty"`
	Reason         string                    `json:"reason,omitempty"`
}

func (f *ProviderFallback) Notice() string {
	if f == nil || f.Requested == "" || f.Selected == "" {
		return ""
	}
	sameProvider := f.Requested == f.Selected
	sameModel := f.RequestedModel == "" || f.SelectedModel == "" || f.RequestedModel == f.SelectedModel
	if sameProvider && sameModel {
		return ""
	}
	reason := cmp.Or(strings.TrimSpace(f.Reason), "unavailable")
	if f.RequestedModel != "" || f.SelectedModel != "" {
		return fmt.Sprintf("Model %s is %s; fell back to %s.", formatProviderModel(f.Requested, f.RequestedModel), reason, formatProviderModel(f.Selected, f.SelectedModel))
	}
	return fmt.Sprintf("Default provider %s is %s; fell back to %s.", f.Requested, reason, f.Selected)
}

func formatProviderModel(id domain.ProviderInstanceID, model string) string {
	if m := strings.TrimSpace(model); m != "" {
		return fmt.Sprintf("%s/%s", id, m)
	}
	return string(id)
}

func DefaultModel(cfg config.Config, project *domain.Project, providers []domain.ProviderInstanceID) domain.ModelSelection {
	return Model(cfg, project, domain.ModelSelection{}, providers)
}

func DefaultModelWithAvailability(cfg config.Config, project *domain.Project, providers, available []domain.ProviderInstanceID) domain.ModelSelection {
	selection, _ := DefaultModelWithAvailabilityResult(cfg, project, providers, available)
	return selection
}

func DefaultModelWithAvailabilityResult(cfg config.Config, project *domain.Project, providers, available []domain.ProviderInstanceID) (domain.ModelSelection, *ProviderFallback) {
	return ModelWithAvailabilityResult(cfg, project, domain.ModelSelection{}, providers, available)
}

func Model(cfg config.Config, project *domain.Project, explicit domain.ModelSelection, providers []domain.ProviderInstanceID) domain.ModelSelection {
	return ModelWithAvailability(cfg, project, explicit, providers, nil)
}

func ModelWithAvailability(cfg config.Config, project *domain.Project, explicit domain.ModelSelection, providers, available []domain.ProviderInstanceID) domain.ModelSelection {
	selection, _ := ModelWithAvailabilityResult(cfg, project, explicit, providers, available)
	return selection
}

func ModelWithAvailabilityResult(cfg config.Config, project *domain.Project, explicit domain.ModelSelection, providers, available []domain.ProviderInstanceID) (domain.ModelSelection, *ProviderFallback) {
	var preferred domain.ModelSelection
	if project != nil && project.DefaultModelSelection != nil {
		preferred = *project.DefaultModelSelection
	}
	id := explicit.InstanceID
	var fallback *ProviderFallback
	if len(providers) == 0 {
		id = cmp.Or(id, preferred.InstanceID, cfg.Defaults.Provider)
	} else if id == "" {
		id, fallback = selectDefaultProvider(cfg, preferred.InstanceID, providers, available)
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
	return domain.ModelSelection{InstanceID: id, Model: cmp.Or(strings.TrimSpace(explicit.Model), model), Options: MergeOptions(options, explicit.Options)}, fallback
}

func selectDefaultProvider(
	cfg config.Config,
	projectDefault domain.ProviderInstanceID,
	providers, available []domain.ProviderInstanceID,
) (domain.ProviderInstanceID, *ProviderFallback) {
	if projectDefault != "" && slices.Contains(providers, projectDefault) {
		return projectDefault, nil
	}
	if (cfg.HasExplicitDefaultProvider() || cfg.HasExplicitDefaultModel()) && slices.Contains(providers, cfg.Defaults.Provider) {
		return cfg.Defaults.Provider, nil
	}
	if len(available) > 0 {
		if cfg.Defaults.Provider != "" && slices.Contains(available, cfg.Defaults.Provider) && slices.Contains(providers, cfg.Defaults.Provider) {
			return cfg.Defaults.Provider, nil
		}
		if fallback := pickDeterministicAvailable(providers, available); fallback != "" {
			if requested := cmp.Or(projectDefault, cfg.Defaults.Provider); requested != "" && requested != fallback {
				return fallback, &ProviderFallback{
					Requested: requested,
					Selected:  fallback,
					Reason:    "unavailable",
				}
			}
			return fallback, nil
		}
	}
	if cfg.Defaults.Provider != "" && slices.Contains(providers, cfg.Defaults.Provider) {
		if projectDefault != "" && projectDefault != cfg.Defaults.Provider {
			return cfg.Defaults.Provider, &ProviderFallback{
				Requested: projectDefault,
				Selected:  cfg.Defaults.Provider,
				Reason:    "not registered",
			}
		}
		return cfg.Defaults.Provider, nil
	}
	selected := providers[0]
	if requested := cmp.Or(projectDefault, cfg.Defaults.Provider); requested != "" && requested != selected {
		return selected, &ProviderFallback{
			Requested: requested,
			Selected:  selected,
			Reason:    "not registered",
		}
	}
	return selected, nil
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
