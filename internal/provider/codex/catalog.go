package codex

import (
	"context"
	"slices"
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
	if key == "" {
		return ""
	}
	return strings.ToUpper(key[:1]) + key[1:]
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
		trimmed := strings.TrimSpace(id)
		if trimmed == "" {
			return ""
		}
		return strings.ToUpper(trimmed[:1]) + trimmed[1:]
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
		if isDef {
			hasDefault = true
		}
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
	opts := make([]ModelReasoningEffortOption, 0, len(ids))
	for _, id := range ids {
		opts = append(opts, ModelReasoningEffortOption{ReasoningEffort: id})
	}
	return buildCodexEffortOption(opts, defaultEffort)
}

func buildCodexServiceTierOption(tiers []ModelServiceTierOption, additional []string, defaultTier string) *provider.ModelOptionDescriptor {
	resolved := make([]ModelServiceTierOption, 0, len(tiers)+len(additional))
	seen := make(map[string]struct{}, len(tiers)+len(additional)+1)

	for _, t := range tiers {
		id := strings.TrimSpace(t.ID)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		resolved = append(resolved, ModelServiceTierOption{
			ID:          id,
			Name:        strings.TrimSpace(t.Name),
			Description: strings.TrimSpace(t.Description),
		})
	}
	if len(resolved) == 0 {
		for _, raw := range additional {
			id := strings.TrimSpace(raw)
			if id == "" {
				continue
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			resolved = append(resolved, ModelServiceTierOption{ID: id})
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
		if isDef {
			hasDefaultMarked = true
		}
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

// CuratedModels returns the static Codex fallback catalog.
// Source: codex-cli 0.172.0 live app-server model/list and OpenAI docs, verified 2026-11-29.
func CuratedModels() []provider.ModelInfo {
	ultraEfforts := []string{"low", "medium", "high", "xhigh", "max", "ultra"}
	lunaEfforts := []string{"low", "medium", "high", "xhigh", "max"}

	return []provider.ModelInfo{
		{
			ID:                "gpt-6.2-sol",
			DisplayName:       "GPT-6.2 Sol",
			Description:       "Latest flagship coding model",
			IsDefault:         true,
			SupportsReasoning: true,
			SupportsPlanMode:  true,
			Options: []provider.ModelOptionDescriptor{
				buildCodexEffortOptionFromIDs(ultraEfforts, "low"),
				defaultCodexServiceTierOption(),
			},
		},
		{
			ID:                "gpt-6.2-astra",
			DisplayName:       "GPT-6.2 Astra",
			Description:       "Latest frontier reasoning model",
			SupportsReasoning: true,
			SupportsPlanMode:  true,
			Options: []provider.ModelOptionDescriptor{
				buildCodexEffortOptionFromIDs(ultraEfforts, "low"),
				defaultCodexServiceTierOption(),
			},
		},
		{
			ID:                "gpt-6.1-terra",
			DisplayName:       "GPT-6.1 Terra",
			Description:       "High-capacity engineering model",
			SupportsReasoning: true,
			SupportsPlanMode:  true,
			Options: []provider.ModelOptionDescriptor{
				buildCodexEffortOptionFromIDs(ultraEfforts, "low"),
				defaultCodexServiceTierOption(),
			},
		},
		{
			ID:                "gpt-6.1-sol",
			DisplayName:       "GPT-6.1 Sol",
			Description:       "Previous flagship coding model",
			SupportsReasoning: true,
			SupportsPlanMode:  true,
			Options: []provider.ModelOptionDescriptor{
				buildCodexEffortOptionFromIDs(ultraEfforts, "low"),
				defaultCodexServiceTierOption(),
			},
		},
		{
			ID:                "gpt-6-astra",
			DisplayName:       "GPT-6 Astra",
			Description:       "General-purpose reasoning model",
			SupportsReasoning: true,
			SupportsPlanMode:  true,
			Options: []provider.ModelOptionDescriptor{
				buildCodexEffortOptionFromIDs(ultraEfforts, "medium"),
				defaultCodexServiceTierOption(),
			},
		},
		{
			ID:                "gpt-6-luna",
			DisplayName:       "GPT-6 Luna",
			Description:       "Fast and efficient coding model",
			SupportsReasoning: true,
			SupportsPlanMode:  true,
			Options: []provider.ModelOptionDescriptor{
				buildCodexEffortOptionFromIDs(lunaEfforts, "medium"),
				defaultCodexServiceTierOption(),
			},
		},
		{
			ID:                "gpt-6-sol",
			DisplayName:       "GPT-6 Sol",
			Description:       "Legacy GPT-6 coding model",
			IsLegacy:          true,
			SupportsReasoning: true,
			SupportsPlanMode:  true,
			Options: []provider.ModelOptionDescriptor{
				buildCodexEffortOptionFromIDs(ultraEfforts, "medium"),
				defaultCodexServiceTierOption(),
			},
		},
		{
			ID:                "gpt-5.6-sol",
			DisplayName:       "GPT-5.6 Sol",
			Description:       "Legacy GPT-5.6 coding model",
			IsLegacy:          true,
			SupportsReasoning: true,
			SupportsPlanMode:  true,
			Options: []provider.ModelOptionDescriptor{
				buildCodexEffortOptionFromIDs(ultraEfforts, "low"),
				defaultCodexServiceTierOption(),
			},
		},
		{
			ID:                "gpt-5.6-luna",
			DisplayName:       "GPT-5.6 Luna",
			Description:       "Legacy fast GPT-5.6 model",
			IsLegacy:          true,
			SupportsReasoning: true,
			SupportsPlanMode:  true,
			Options: []provider.ModelOptionDescriptor{
				buildCodexEffortOptionFromIDs(lunaEfforts, "medium"),
				defaultCodexServiceTierOption(),
			},
		},
	}
}

func isLegacyCodexSlug(slug string) bool {
	s := strings.ToLower(strings.TrimSpace(slug))
	if !strings.HasPrefix(s, "gpt-") {
		return false
	}
	rest := strings.TrimPrefix(s, "gpt-")
	verSeg, variant, _ := strings.Cut(rest, "-")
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
	if majorDigits == "" {
		return false
	}
	major, err := strconv.Atoi(majorDigits)
	if err != nil {
		return false
	}
	if major < 6 {
		return true
	}
	if major > 6 {
		return false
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
	models := provider.MergeModelCatalog(nil, CuratedModels(), a.cfg.Models)
	return provider.ModelCatalog{
		Models:       models,
		DefaultModel: provider.ResolveDefaultModel(models, a.cfg.DefaultModel),
		Source:       "fallback",
	}
}

func (a *Adapter) DiscoverModels(ctx context.Context) (provider.ModelCatalog, error) {
	discoverCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		discoverCtx, cancel = context.WithTimeout(ctx, discoverDefaultTimeout)
		defer cancel()
	}

	strictVersion := ""
	if slices.Contains(a.cfg.ExtraArgs, "--strict-config") {
		if ver, verErr := ProbeVersion(discoverCtx, a.cfg.Binary, nil, prepareCodexEnv(a.cfg.Env, a.cfg.HomePath)); verErr == nil {
			strictVersion = ParseCodexVersion(ver)
		}
	}

	client, err := StartClient(discoverCtx, LaunchOptions{
		Binary:              a.cfg.Binary,
		Args:                a.cfg.Args,
		ExtraArgs:           a.cfg.ExtraArgs,
		Env:                 a.cfg.Env,
		HomePath:            a.cfg.HomePath,
		StrictConfigVersion: strictVersion,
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

	merged := provider.MergeModelCatalog(discovered, nil, a.cfg.Models)
	defModel := NormalizeModel(a.cfg.DefaultModel)
	if defModel == "" {
		defModel = provider.ResolveDefaultModel(merged, defaultSlug)
	}
	return provider.ModelCatalog{
		Models:       merged,
		DefaultModel: defModel,
		Source:       "live",
	}, nil
}
