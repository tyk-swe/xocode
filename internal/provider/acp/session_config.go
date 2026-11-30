package acp

import (
	"strings"

	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	SessionModeOptionID = "_t3/session-mode"
	EmptyOptionValue    = "_t3/empty"

	maxOptionDescriptors = 16
	maxOptionChoices     = 64
	maxOptionTextLength  = 256
	maxOptionDescLength  = 1024
)

func boundedText(value string, maxLen int) string {
	trimmed := strings.TrimSpace(value)
	if len(trimmed) <= maxLen {
		return trimmed
	}
	return trimmed[:maxLen]
}

func boundedOpaqueValue(value string, maxLen int) (string, bool) {
	if len(value) == 0 || value != strings.TrimSpace(value) || len(value) > maxLen {
		return "", false
	}
	return value, true
}

func optionChoiceID(value string) (string, bool) {
	if value == "" {
		return EmptyOptionValue, true
	}
	return boundedOpaqueValue(value, maxOptionTextLength)
}

func DecodeOptionValue(value string) string {
	if value == EmptyOptionValue {
		return ""
	}
	return value
}

func IsThoughtLevelOption(opt SessionConfigOption) bool {
	cat := strings.TrimSpace(opt.Category)
	return cat == "thought_level" || (cat == "thinking" && opt.Type == "select")
}

func mapSelectChoices(candidates []SessionConfigSelectOption, currentValue string) ([]provider.ModelOptionChoice, string) {
	seen := make(map[string]struct{}, len(candidates))
	choices := make([]provider.ModelOptionChoice, 0, len(candidates))
	curID, hasCur := optionChoiceID(currentValue)
	matchedCur := ""

	for _, cand := range candidates {
		id, ok := optionChoiceID(cand.Value)
		if !ok {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		label := boundedText(cand.Name, maxOptionTextLength)
		if label == "" {
			label = id
		}
		desc := boundedText(derefString(cand.Description), maxOptionDescLength)
		isDefault := hasCur && id == curID
		if isDefault {
			matchedCur = curID
		}
		choices = append(choices, provider.ModelOptionChoice{
			ID:          id,
			Label:       label,
			Description: desc,
			IsDefault:   isDefault,
		})
		if len(choices) == maxOptionChoices {
			break
		}
	}
	return choices, matchedCur
}

func ProviderOptionDescriptors(configOptions []SessionConfigOption, modeState *SessionModeState) []provider.ModelOptionDescriptor {
	descriptors := make([]provider.ModelOptionDescriptor, 0, len(configOptions)+1)
	seen := make(map[string]struct{}, len(configOptions)+1)
	var mirroredChoiceSets []map[string]struct{}
	hasModeCategory := false

	for _, opt := range configOptions {
		cat := strings.TrimSpace(opt.Category)
		if cat == "model" || cat == "collaboration_mode" {
			continue
		}
		id, ok := boundedOpaqueValue(opt.EffectiveID(), maxOptionTextLength)
		if !ok {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		label := boundedText(opt.Name, maxOptionTextLength)
		if label == "" {
			label = id
		}
		desc := boundedText(derefString(opt.Description), maxOptionDescLength)

		switch opt.Type {
		case "boolean":
			role := ""
			if cat == "mode" {
				hasModeCategory = true
				role = "mode"
			}
			defBool, _ := opt.CurrentBoolValue()
			descriptors = append(descriptors, provider.ModelOptionDescriptor{
				ID:          id,
				Label:       label,
				Description: desc,
				Kind:        provider.ModelOptionBoolean,
				Role:        role,
				DefaultBool: defBool,
			})
			if len(descriptors) == maxOptionDescriptors {
				return descriptors
			}

		case "select":
			choices, matchedCur := mapSelectChoices(opt.SelectChoices(), opt.CurrentStringValue())
			if len(choices) == 0 {
				delete(seen, id)
				continue
			}
			if cat == "mode" {
				hasModeCategory = true
			}
			isThought := IsThoughtLevelOption(opt)
			if isThought {
				choiceSet := make(map[string]struct{}, len(choices))
				for _, ch := range choices {
					choiceSet[ch.ID] = struct{}{}
				}
				mirroredChoiceSets = append(mirroredChoiceSets, choiceSet)
			}
			role := ""
			if isThought {
				role = "reasoning"
			} else if cat == "mode" {
				role = "mode"
			}
			descriptors = append(descriptors, provider.ModelOptionDescriptor{
				ID:           id,
				Label:        label,
				Description:  desc,
				Kind:         provider.ModelOptionSelect,
				Role:         role,
				Choices:      choices,
				CurrentValue: matchedCur,
			})
			if len(descriptors) == maxOptionDescriptors {
				return descriptors
			}
		default:
			delete(seen, id)
		}
	}

	if modeState != nil && !hasModeCategory {
		candidates := make([]SessionConfigSelectOption, 0, len(modeState.AvailableModes))
		for _, m := range modeState.AvailableModes {
			candidates = append(candidates, SessionConfigSelectOption{
				Value:       m.ID,
				Name:        m.Name,
				Description: m.Description,
			})
		}
		choices, matchedCur := mapSelectChoices(candidates, modeState.CurrentModeID)
		duplicatesKnown := false
		for _, known := range mirroredChoiceSets {
			if len(known) != len(choices) {
				continue
			}
			allMatch := true
			for _, ch := range choices {
				if _, ok := known[ch.ID]; !ok {
					allMatch = false
					break
				}
			}
			if allMatch {
				duplicatesKnown = true
				break
			}
		}
		if len(choices) > 1 && !duplicatesKnown {
			if _, exists := seen[SessionModeOptionID]; !exists && len(descriptors) < maxOptionDescriptors {
				descriptors = append(descriptors, provider.ModelOptionDescriptor{
					ID:           SessionModeOptionID,
					Label:        "Mode",
					Description:  "Session mode advertised by the ACP agent.",
					Kind:         provider.ModelOptionSelect,
					Role:         "mode",
					Choices:      choices,
					CurrentValue: matchedCur,
				})
			}
		}
	}

	if len(descriptors) > maxOptionDescriptors {
		return descriptors[:maxOptionDescriptors]
	}
	return descriptors
}
