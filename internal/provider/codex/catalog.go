package codex

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	discoverDefaultTimeout = 8 * time.Second
	maxModelListPages      = 50
)

var codexEffortLabels = map[string]string{
	"none":    "None",
	"minimal": "Minimal",
	"low":     "Low",
	"medium":  "Medium",
	"high":    "High",
	"xhigh":   "Extra High",
	"max":     "Max",
	"ultra":   "Ultra",
}

func codexEffortLabel(id string) string {
	key := strings.ToLower(strings.TrimSpace(id))
	if label, ok := codexEffortLabels[key]; ok {
		return label
	}
	return provider.CapitalizeID(key)
}

func codexServiceTierLabel(id, name string) string {
	if trimmed := strings.TrimSpace(name); trimmed != "" {
		return trimmed
	}
	switch strings.ToLower(strings.TrimSpace(id)) {
	case "default":
		return "Standard"
	case "priority", "fast":
		return "Fast"
	case "ultrafast":
		return "Ultrafast"
	default:
		return provider.CapitalizeID(id)
	}
}

func buildCodexEffortOption(efforts []ModelReasoningEffortOption, defaultEffort string) provider.ModelOptionDescriptor {
	defLower := strings.ToLower(strings.TrimSpace(defaultEffort))
	choices := make([]provider.ModelOptionChoice, 0, len(efforts))
	hasDefault := false
	for _, e := range efforts {
		id := strings.TrimSpace(e.ReasoningEffort)
		if id == "" {
			continue
		}
		isDef := strings.EqualFold(id, defLower)
		hasDefault = hasDefault || isDef
		choices = append(choices, provider.ModelOptionChoice{
			ID:          id,
			Label:       codexEffortLabel(id),
			Description: strings.TrimSpace(e.Description),
			IsDefault:   isDef,
		})
	}
	if !hasDefault && len(choices) > 0 {
		choices[0].IsDefault = true
	}
	return provider.ModelOptionDescriptor{
		ID:      "effort",
		Label:   "Reasoning Effort",
		Kind:    provider.ModelOptionSelect,
		Role:    "reasoning",
		Choices: choices,
	}
}

func buildCodexEffortOptionFromIDs(ids []string, defaultEffort string) provider.ModelOptionDescriptor {
	opts := make([]ModelReasoningEffortOption, len(ids))
	for i, id := range ids {
		opts[i] = ModelReasoningEffortOption{ReasoningEffort: id}
	}
	return buildCodexEffortOption(opts, defaultEffort)
}

func buildCodexServiceTierOption(tiers []ModelServiceTierOption, additional []string, defaultTier string) *provider.ModelOptionDescriptor {
	resolved := make([]ModelServiceTierOption, 0, len(tiers)+len(additional))
	seen := make(map[string]struct{}, len(tiers)+len(additional)+1)
	addTier := func(t ModelServiceTierOption) {
		id := strings.TrimSpace(t.ID)
		if id == "" {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		resolved = append(resolved, ModelServiceTierOption{
			ID:          id,
			Name:        strings.TrimSpace(t.Name),
			Description: strings.TrimSpace(t.Description),
		})
	}
	for _, t := range tiers {
		addTier(t)
	}
	if len(resolved) == 0 {
		for _, raw := range additional {
			addTier(ModelServiceTierOption{ID: raw})
		}
	}
	if len(resolved) == 0 {
		return nil
	}

	defTier := strings.TrimSpace(defaultTier)
	if defTier == "" {
		defTier = "default"
	}

	choices := make([]provider.ModelOptionChoice, 0, len(resolved)+1)
	if _, hasDefaultChoice := seen["default"]; !hasDefaultChoice {
		choices = append(choices, provider.ModelOptionChoice{
			ID:        "default",
			Label:     "Standard",
			IsDefault: strings.EqualFold(defTier, "default"),
		})
	}
	hasDefaultMarked := len(choices) > 0 && choices[0].IsDefault
	for _, t := range resolved {
		isDef := strings.EqualFold(t.ID, defTier)
		hasDefaultMarked = hasDefaultMarked || isDef
		choices = append(choices, provider.ModelOptionChoice{
			ID:          t.ID,
			Label:       codexServiceTierLabel(t.ID, t.Name),
			Description: t.Description,
			IsDefault:   isDef,
		})
	}
	if !hasDefaultMarked && len(choices) > 0 {
		choices[0].IsDefault = true
	}

	return &provider.ModelOptionDescriptor{
		ID:      "serviceTier",
		Label:   "Service Tier",
		Kind:    provider.ModelOptionSelect,
		Role:    "speed",
		Choices: choices,
	}
}

func defaultCodexServiceTierOption() provider.ModelOptionDescriptor {
	return provider.ModelOptionDescriptor{
		ID:    "serviceTier",
		Label: "Service Tier",
		Kind:  provider.ModelOptionSelect,
		Role:  "speed",
		Choices: []provider.ModelOptionChoice{
			{ID: "default", Label: "Standard", IsDefault: true},
			{ID: "priority", Label: "Fast"},
		},
	}
}

// Source: codex-cli 0.172.0 live app-server model/list and OpenAI docs, verified 2026-11-29.
func CuratedModels() []provider.ModelInfo {
	ultraEfforts := []string{"low", "medium", "high", "xhigh", "max", "ultra"}
	lunaEfforts := []string{"low", "medium", "high", "xhigh", "max"}
	entry := func(id, name, desc string, efforts []string, defEffort string, isDef, isLegacy bool) provider.ModelInfo {
		return provider.ModelInfo{
			ID:                id,
			DisplayName:       name,
			Description:       desc,
			IsDefault:         isDef,
			IsLegacy:          isLegacy,
			SupportsReasoning: true,
			SupportsPlanMode:  true,
			Options: []provider.ModelOptionDescriptor{
				buildCodexEffortOptionFromIDs(efforts, defEffort),
				defaultCodexServiceTierOption(),
			},
		}
	}

	return []provider.ModelInfo{
		entry("gpt-6.2-sol", "GPT-6.2 Sol", "Latest flagship coding model", ultraEfforts, "low", true, false),
		entry("gpt-6.2-astra", "GPT-6.2 Astra", "Latest frontier reasoning model", ultraEfforts, "low", false, false),
		entry("gpt-6.1-terra", "GPT-6.1 Terra", "High-capacity engineering model", ultraEfforts, "low", false, false),
		entry("gpt-6.1-sol", "GPT-6.1 Sol", "Previous flagship coding model", ultraEfforts, "low", false, false),
		entry("gpt-6-astra", "GPT-6 Astra", "General-purpose reasoning model", ultraEfforts, "medium", false, false),
		entry("gpt-6-luna", "GPT-6 Luna", "Fast and efficient coding model", lunaEfforts, "medium", false, false),
		entry("gpt-6-sol", "GPT-6 Sol", "Legacy GPT-6 coding model", ultraEfforts, "medium", false, true),
		entry("gpt-5.6-sol", "GPT-5.6 Sol", "Legacy GPT-5.6 coding model", ultraEfforts, "low", false, true),
		entry("gpt-5.6-luna", "GPT-5.6 Luna", "Legacy fast GPT-5.6 model", lunaEfforts, "medium", false, true),
	}
}

func isLegacyCodexSlug(slug string) bool {
	s := strings.ToLower(strings.TrimSpace(slug))
	if !strings.HasPrefix(s, "gpt-") {
		return false
	}
	verSeg, variant, _ := strings.Cut(strings.TrimPrefix(s, "gpt-"), "-")
	if verSeg == "" {
		return false
	}

	majorStr, minorStr, hasMinor := strings.Cut(verSeg, ".")
	majorDigits := majorStr
	for i := 0; i < len(majorStr); i++ {
		if majorStr[i] < '0' || majorStr[i] > '9' {
			majorDigits = majorStr[:i]
			break
		}
	}
	major, err := strconv.Atoi(majorDigits)
	if err != nil {
		return false
	}
	if major != 6 {
		return major < 6
	}

	minor := 0
	if hasMinor && minorStr != "" {
		parsedMinor, err := strconv.Atoi(minorStr)
		if err != nil {
			return false
		}
		minor = parsedMinor
	}
	if minor >= 1 {
		return false
	}
	return variant == "sol" || strings.HasPrefix(variant, "sol-")
}

func mapCodexModelListItems(items []ModelListItem) ([]provider.ModelInfo, string) {
	curated := CuratedModels()
	curatedByID := make(map[string]provider.ModelInfo, len(curated))
	for _, m := range curated {
		curatedByID[m.ID] = m
	}

	var defaultSlug string
	out := make([]provider.ModelInfo, 0, len(items))
	for _, item := range items {
		if item.Hidden {
			continue
		}
		slug := strings.TrimSpace(item.Model)
		if slug == "" {
			slug = strings.TrimSpace(item.ID)
		}
		if slug == "" || strings.EqualFold(slug, "default") {
			continue
		}
		displayName := strings.TrimSpace(item.DisplayName)
		if displayName == "" {
			displayName = slug
		}

		var options []provider.ModelOptionDescriptor
		if len(item.SupportedReasoningEfforts) > 0 {
			options = append(options, buildCodexEffortOption(item.SupportedReasoningEfforts, item.DefaultReasoningEffort))
		}
		if st := buildCodexServiceTierOption(item.ServiceTiers, item.AdditionalSpeedTiers, item.DefaultServiceTier); st != nil {
			options = append(options, *st)
		}

		if item.IsDefault && defaultSlug == "" {
			defaultSlug = slug
		}

		info := provider.ModelInfo{
			ID:                slug,
			DisplayName:       displayName,
			Description:       strings.TrimSpace(item.Description),
			IsDefault:         item.IsDefault,
			SupportsReasoning: len(item.SupportedReasoningEfforts) > 0,
			SupportsPlanMode:  true,
			Options:           options,
		}
		if cm, ok := curatedByID[slug]; ok {
			info.IsLegacy = cm.IsLegacy
			if info.Description == "" {
				info.Description = cm.Description
			}
		} else {
			info.IsLegacy = isLegacyCodexSlug(slug)
		}
		if info.IsDefault {
			info.IsLegacy = false
		}
		out = append(out, info)
	}
	return out, defaultSlug
}

func (a *Adapter) fallbackCatalog() provider.ModelCatalog {
	return provider.FallbackCatalog(CuratedModels(), a.cfg.Models, a.cfg.DefaultModel)
}

func (a *Adapter) DiscoverModels(ctx context.Context) (provider.ModelCatalog, error) {
	discoverCtx, cancel := provider.WithDefaultTimeout(ctx, discoverDefaultTimeout)
	defer cancel()

	args := a.cfg.Args
	if len(args) == 0 {
		args = []string{"app-server", "--stdio"}
	}

	resolvedEnv, err := provider.ResolveEnvSlice(discoverCtx, a.cfg.Env, a.cfg.RevealSecret)
	if err != nil {
		return a.fallbackCatalog(), nil
	}

	client, err := StartClient(discoverCtx, LaunchOptions{
		Binary:    a.cfg.Binary,
		Args:      args,
		ExtraArgs: a.cfg.ExtraArgs,
		Env:       resolvedEnv,
	}, nil)
	if err != nil {
		return a.fallbackCatalog(), nil
	}
	defer func() { _ = client.Close() }()

	if _, err := client.Initialize(discoverCtx); err != nil {
		return a.fallbackCatalog(), nil
	}

	var allItems []ModelListItem
	var cursor *string
	for page := 0; page < maxModelListPages; page++ {
		var res ModelListResult
		if err := client.Request(discoverCtx, "model/list", ModelListParams{
			IncludeHidden: false,
			Cursor:        cursor,
		}, &res); err != nil {
			return a.fallbackCatalog(), nil
		}
		allItems = append(allItems, res.Data...)
		if res.NextCursor == nil || strings.TrimSpace(*res.NextCursor) == "" {
			break
		}
		next := *res.NextCursor
		cursor = &next
	}

	discovered, defaultSlug := mapCodexModelListItems(allItems)
	if len(discovered) == 0 {
		return a.fallbackCatalog(), nil
	}

	return provider.LiveCatalog(discovered, a.cfg.Models, a.cfg.DefaultModel, defaultSlug), nil
}
