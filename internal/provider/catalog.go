package provider

import (
	"cmp"
	"slices"
	"strings"
)

func NormalizeModelSlug(model string) string {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" || strings.EqualFold(trimmed, "default") {
		return ""
	}
	return trimmed
}

func CloneOptionDescriptors(in []ModelOptionDescriptor) []ModelOptionDescriptor {
	if len(in) == 0 {
		return nil
	}
	out := make([]ModelOptionDescriptor, len(in))
	for i, opt := range in {
		optCopy := opt
		if len(opt.Choices) > 0 {
			optCopy.Choices = append([]ModelOptionChoice(nil), opt.Choices...)
		}
		out[i] = optCopy
	}
	return out
}

func CloneModelInfo(m ModelInfo) ModelInfo {
	out := m
	if len(m.Aliases) > 0 {
		out.Aliases = append([]string(nil), m.Aliases...)
	}
	out.Options = CloneOptionDescriptors(m.Options)
	return out
}

func MergeModelCatalog(primary, fallback []ModelInfo, configured []string) []ModelInfo {
	fallbackByID := make(map[string]ModelInfo, len(fallback))
	for _, m := range fallback {
		id := NormalizeModelSlug(m.ID)
		if id == "" {
			continue
		}
		if _, exists := fallbackByID[id]; !exists {
			fallbackByID[id] = m
		}
	}

	seen := make(map[string]struct{}, len(primary)+len(fallback)+len(configured))
	merged := make([]ModelInfo, 0, len(primary)+len(fallback)+len(configured))
	hasDefault := false

	appendModel := func(m ModelInfo, allowFallbackEnrich bool) {
		id := NormalizeModelSlug(m.ID)
		if id == "" {
			return
		}
		if _, exists := seen[id]; exists {
			return
		}
		seen[id] = struct{}{}

		entry := CloneModelInfo(m)
		entry.ID = id
		if allowFallbackEnrich {
			if fb, ok := fallbackByID[id]; ok {
				if entry.ContextWindow == 0 {
					entry.ContextWindow = fb.ContextWindow
				}
				if len(entry.Aliases) == 0 && len(fb.Aliases) > 0 {
					entry.Aliases = append([]string(nil), fb.Aliases...)
				}
				if entry.Description == "" {
					entry.Description = fb.Description
				}
				if !entry.IsLegacy && fb.IsLegacy {
					entry.IsLegacy = true
				}
			}
		}
		if strings.TrimSpace(entry.DisplayName) == "" {
			entry.DisplayName = id
		}
		if entry.IsDefault {
			if hasDefault {
				entry.IsDefault = false
			} else {
				hasDefault = true
			}
		}
		merged = append(merged, entry)
	}

	for _, m := range primary {
		appendModel(m, true)
	}
	for _, m := range fallback {
		appendModel(m, false)
	}
	for _, rawSlug := range configured {
		id := NormalizeModelSlug(rawSlug)
		if id == "" {
			continue
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		merged = append(merged, ModelInfo{
			ID:          id,
			DisplayName: id,
			IsCustom:    true,
		})
	}

	return merged
}

func ResolveDefaultModel(models []ModelInfo, configuredDefault string) string {
	if def := NormalizeModelSlug(configuredDefault); def != "" {
		return def
	}
	for _, m := range models {
		if m.IsDefault {
			return m.ID
		}
	}
	if len(models) > 0 {
		return models[0].ID
	}
	return ""
}

func FallbackCatalog(curated []ModelInfo, configured []string, configuredDefault string) ModelCatalog {
	models := MergeModelCatalog(nil, curated, configured)
	return ModelCatalog{
		Models:       models,
		DefaultModel: ResolveDefaultModel(models, configuredDefault),
		Source:       "fallback",
	}
}

func LiveCatalog(discovered []ModelInfo, configured []string, configuredDefault, liveDefault string) ModelCatalog {
	merged := MergeModelCatalog(discovered, nil, configured)
	defModel := NormalizeModelSlug(configuredDefault)
	if defModel == "" {
		defModel = ResolveDefaultModel(merged, liveDefault)
	}
	return ModelCatalog{
		Models:       merged,
		DefaultModel: defModel,
		Source:       "live",
	}
}

func IsModelHidden(model string, hiddenModels []string) bool {
	slug := NormalizeModelSlug(model)
	if slug == "" || len(hiddenModels) == 0 {
		return false
	}
	for _, raw := range hiddenModels {
		if NormalizeModelSlug(raw) == slug {
			return true
		}
	}
	return false
}

func FilterAndOrderModels(models []ModelInfo, hiddenModels, modelOrder []string) []ModelInfo {
	if len(models) == 0 {
		return nil
	}
	hidden := make(map[string]struct{}, len(hiddenModels))
	for _, raw := range hiddenModels {
		if slug := NormalizeModelSlug(raw); slug != "" {
			hidden[slug] = struct{}{}
		}
	}
	filtered := make([]ModelInfo, 0, len(models))
	for _, m := range models {
		id := NormalizeModelSlug(m.ID)
		if id == "" {
			continue
		}
		if _, isHidden := hidden[id]; isHidden {
			continue
		}
		filtered = append(filtered, CloneModelInfo(m))
	}
	if len(filtered) == 0 {
		return nil
	}
	if len(modelOrder) > 0 {
		orderRank := make(map[string]int, len(modelOrder))
		for _, raw := range modelOrder {
			if slug := NormalizeModelSlug(raw); slug != "" {
				if _, exists := orderRank[slug]; !exists {
					orderRank[slug] = len(orderRank)
				}
			}
		}
		if len(orderRank) > 0 {
			unranked := len(orderRank)
			rankOf := func(m ModelInfo) int {
				if r, ok := orderRank[NormalizeModelSlug(m.ID)]; ok {
					return r
				}
				return unranked
			}
			slices.SortStableFunc(filtered, func(a, b ModelInfo) int {
				return cmp.Compare(rankOf(a), rankOf(b))
			})
		}
	}
	return filtered
}

func FirstListedModel(models []ModelInfo) string {
	for _, m := range models {
		if !m.IsLegacy {
			if id := NormalizeModelSlug(m.ID); id != "" {
				return id
			}
		}
	}
	for _, m := range models {
		if id := NormalizeModelSlug(m.ID); id != "" {
			return id
		}
	}
	return ""
}

func ReplaceHiddenModel(model string, models []ModelInfo, hiddenModels []string) string {
	slug := NormalizeModelSlug(model)
	if slug == "" || !IsModelHidden(slug, hiddenModels) {
		return slug
	}
	return FirstListedModel(models)
}

func ApplyModelVisibility(models []ModelInfo, defaultModel string, hiddenModels, modelOrder []string) ([]ModelInfo, string) {
	visible := FilterAndOrderModels(models, hiddenModels, modelOrder)
	resolvedDefault := ReplaceHiddenModel(defaultModel, visible, hiddenModels)
	if resolvedDefault == "" {
		resolvedDefault = ResolveDefaultModel(visible, "")
	}
	if len(visible) == 0 {
		return nil, resolvedDefault
	}
	hasDefault := false
	for i := range visible {
		isDef := resolvedDefault != "" && NormalizeModelSlug(visible[i].ID) == resolvedDefault
		visible[i].IsDefault = isDef
		if isDef {
			hasDefault = true
		}
	}
	if !hasDefault && resolvedDefault == "" {
		first := FirstListedModel(visible)
		for i := range visible {
			if NormalizeModelSlug(visible[i].ID) == first {
				visible[i].IsDefault = true
				resolvedDefault = visible[i].ID
				break
			}
		}
	}
	return visible, resolvedDefault
}
