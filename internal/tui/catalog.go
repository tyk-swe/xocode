package tui

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type permissionModeSpec struct {
	mode        domain.RuntimeMode
	label       string
	description string
	dangerous   bool
}

var permissionModeSpecs = []permissionModeSpec{
	{
		mode:        domain.RuntimeModeApprovalRequired,
		label:       "Supervised",
		description: "Ask before commands and file changes",
	},
	{
		mode:        domain.RuntimeModeAutoAcceptEdits,
		label:       "Auto-accept edits",
		description: "Approve edits, ask for the rest",
	},
	{
		mode:        domain.RuntimeModeAuto,
		label:       "Auto",
		description: "Approve routine actions",
	},
	{
		mode:        domain.RuntimeModeFullAccess,
		label:       "Full access",
		description: "Never ask",
		dangerous:   true,
	},
}

func permissionSpecForMode(mode domain.RuntimeMode) permissionModeSpec {
	for _, spec := range permissionModeSpecs {
		if spec.mode == mode {
			return spec
		}
	}
	return permissionModeSpecs[0]
}

func providerName(instance provider.ProbeResult) string {
	return cmp.Or(strings.TrimSpace(instance.DisplayName), string(instance.InstanceID))
}

func catalogModels(instance provider.ProbeResult, current domain.ModelSelection) []provider.ModelInfo {
	models := make([]provider.ModelInfo, 0, len(instance.Models)+1)
	seen := make(map[string]bool, len(instance.Models))
	for _, model := range instance.Models {
		key := strings.ToLower(strings.TrimSpace(model.ID))
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		if strings.TrimSpace(model.DisplayName) == "" {
			model.DisplayName = model.ID
		}
		models = append(models, model)
	}
	if fallback := strings.TrimSpace(instance.DefaultModel); len(models) == 0 && fallback != "" {
		models = append(models, provider.ModelInfo{ID: fallback, DisplayName: fallback, IsDefault: true})
	}
	chosen := strings.TrimSpace(current.Model)
	if instance.InstanceID != current.InstanceID || chosen == "" {
		return models
	}
	if _, known := resolveCatalogModelMatch(models, chosen); known {
		return models
	}
	return append([]provider.ModelInfo{{ID: chosen, DisplayName: chosen, IsCustom: true}}, models...)
}

func resolveCatalogModelMatch(models []provider.ModelInfo, slug string) (provider.ModelInfo, bool) {
	trimmed := strings.TrimSpace(slug)
	if trimmed == "" {
		return provider.ModelInfo{}, false
	}
	for _, model := range models {
		if strings.EqualFold(strings.TrimSpace(model.ID), trimmed) {
			return model, true
		}
	}
	for _, model := range models {
		if slices.ContainsFunc(model.Aliases, func(alias string) bool { return strings.EqualFold(strings.TrimSpace(alias), trimmed) }) {
			return model, true
		}
	}
	return provider.ModelInfo{}, false
}

func modelMatchesExactly(model provider.ModelInfo, query string) bool {
	if strings.EqualFold(model.ID, query) || strings.EqualFold(model.DisplayName, query) {
		return true
	}
	return slices.ContainsFunc(model.Aliases, func(alias string) bool { return strings.EqualFold(strings.TrimSpace(alias), query) })
}

func formatContextWindow(tokens int) string {
	if tokens >= 1_000_000 && tokens%1_000_000 == 0 {
		return fmt.Sprintf("%dM", tokens/1_000_000)
	}
	if tokens >= 1_000 && tokens%1_000 == 0 {
		return fmt.Sprintf("%dk", tokens/1_000)
	}
	return formatCompactNumber(tokens)
}

func isSpeedOption(option provider.ModelOptionDescriptor) bool {
	return strings.EqualFold(strings.TrimSpace(option.Role), "speed") ||
		strings.EqualFold(option.ID, "fastMode") || strings.EqualFold(option.ID, "serviceTier")
}

func isReasoningOption(option provider.ModelOptionDescriptor) bool {
	return strings.EqualFold(strings.TrimSpace(option.Role), "reasoning") ||
		strings.EqualFold(option.ID, "effort") || strings.EqualFold(option.ID, "reasoningEffort")
}

func usableOption(option provider.ModelOptionDescriptor) bool {
	return option.Kind == provider.ModelOptionBoolean || len(option.Choices) > 0
}

func traitOptions(model provider.ModelInfo) []provider.ModelOptionDescriptor {
	var reasoning, other []provider.ModelOptionDescriptor
	for _, option := range model.Options {
		switch {
		case isSpeedOption(option) || !usableOption(option):
		case isReasoningOption(option):
			reasoning = append(reasoning, option)
		default:
			other = append(other, option)
		}
	}
	return append(reasoning, other...)
}

func speedOptions(model provider.ModelInfo) []provider.ModelOptionDescriptor {
	at := slices.IndexFunc(model.Options, func(option provider.ModelOptionDescriptor) bool {
		return isSpeedOption(option) && usableOption(option)
	})
	if at < 0 {
		return nil
	}
	return []provider.ModelOptionDescriptor{model.Options[at]}
}

type optionChoice struct {
	value       any
	label       string
	description string
	isDefault   bool
}

func optionChoices(option provider.ModelOptionDescriptor) []optionChoice {
	if option.Kind == provider.ModelOptionBoolean {
		off, on := "Off", "On"
		if isSpeedOption(option) {
			off, on = "Standard", "Fast"
		}
		return []optionChoice{
			{value: false, label: off, isDefault: !option.DefaultBool},
			{value: true, label: on, isDefault: option.DefaultBool},
		}
	}
	choices := make([]optionChoice, 0, len(option.Choices))
	for _, choice := range option.Choices {
		label := cmp.Or(strings.TrimSpace(choice.Label), choice.ID)
		if isSpeedOption(option) {
			label = formatSpeedChoiceLabel(choice)
		}
		choices = append(choices, optionChoice{value: choice.ID, label: label, description: choice.Description, isDefault: choice.IsDefault})
	}
	return choices
}

func formatSpeedChoiceLabel(choice provider.ModelOptionChoice) string {
	return cmp.Or(strings.TrimSpace(choice.Label), choice.ID)
}

func modelOptions(model provider.ModelInfo, preferred map[string]any) map[string]any {
	options := make(map[string]any, len(model.Options))
	for _, option := range model.Options {
		switch {
		case option.Kind == provider.ModelOptionSelect && len(option.Choices) > 0:
			options[option.ID] = defaultChoiceID(option.Choices)
			if wanted, ok := lookupOptionString(preferred, option); ok && hasChoice(option.Choices, wanted) {
				options[option.ID] = canonicalChoiceID(option.Choices, wanted)
			}
		case option.Kind == provider.ModelOptionBoolean:
			options[option.ID] = option.DefaultBool
			if wanted, ok := preferred[option.ID].(bool); ok {
				options[option.ID] = wanted
			}
		}
	}
	if len(options) == 0 {
		return nil
	}
	return options
}

func withOption(options map[string]any, option provider.ModelOptionDescriptor, value any) map[string]any {
	next := make(map[string]any, len(options)+1)
	maps.Copy(next, options)
	if isReasoningOption(option) {
		delete(next, "effort")
		delete(next, "reasoningEffort")
	}
	if isSpeedOption(option) {
		delete(next, "fastMode")
		delete(next, "serviceTier")
	}
	next[option.ID] = value
	return next
}

func defaultChoiceID(choices []provider.ModelOptionChoice) string {
	for _, choice := range choices {
		if choice.IsDefault {
			return choice.ID
		}
	}
	if len(choices) > 0 {
		return choices[0].ID
	}
	return ""
}

func hasChoice(choices []provider.ModelOptionChoice, id string) bool {
	return slices.ContainsFunc(choices, func(choice provider.ModelOptionChoice) bool { return strings.EqualFold(choice.ID, id) })
}

func canonicalChoiceID(choices []provider.ModelOptionChoice, id string) string {
	for _, choice := range choices {
		if strings.EqualFold(choice.ID, id) {
			return choice.ID
		}
	}
	return id
}

func lookupOptionString(options map[string]any, option provider.ModelOptionDescriptor) (string, bool) {
	text := func(key string) (string, bool) {
		value, ok := options[key].(string)
		value = strings.TrimSpace(value)
		return value, ok && value != ""
	}
	if value, ok := text(option.ID); ok {
		return value, true
	}
	if isReasoningOption(option) {
		for _, key := range []string{"effort", "reasoningEffort"} {
			if value, ok := text(key); ok {
				return value, true
			}
		}
	}
	if !isSpeedOption(option) {
		return "", false
	}
	fast, ok := options["fastMode"].(bool)
	switch {
	case !ok:
		return "", false
	case !fast:
		return "default", hasChoice(option.Choices, "default")
	}
	for _, candidate := range []string{"priority", "fast"} {
		if hasChoice(option.Choices, candidate) {
			return candidate, true
		}
	}
	return "", false
}

func cloneOptionMap(options map[string]any) map[string]any {
	if len(options) == 0 {
		return nil
	}
	return maps.Clone(options)
}

func extractEffortFromOptions(opts map[string]any) string {
	if len(opts) == 0 {
		return ""
	}
	for _, k := range []string{"effort", "reasoningEffort"} {
		if v, ok := opts[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func isFastModeEnabled(opts map[string]any) bool {
	if len(opts) == 0 {
		return false
	}
	if b, ok := opts["fastMode"].(bool); ok && b {
		return true
	}
	if s, ok := opts["serviceTier"].(string); ok {
		low := strings.ToLower(strings.TrimSpace(s))
		return low == "fast" || low == "priority" || low == "ultrafast"
	}
	return false
}
