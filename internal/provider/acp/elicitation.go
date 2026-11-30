package acp

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
)

type elicitationFieldKind string

const (
	fieldKindText        elicitationFieldKind = "text"
	fieldKindNumber      elicitationFieldKind = "number"
	fieldKindBoolean     elicitationFieldKind = "boolean"
	fieldKindChoice      elicitationFieldKind = "choice"
	fieldKindMultiChoice elicitationFieldKind = "multiChoice"
)

type elicitationField struct {
	kind     elicitationFieldKind
	integer  bool
	values   map[string]struct{}
	minItems int
	maxItems int
	hasMax   bool
}

type ElicitationQuestionForm struct {
	Questions []domain.UserInputQuestion
	Respond   func(answers domain.UserInputAnswers) CreateElicitationResponse
}

type ElicitationForm struct {
	Questions []domain.UserInputQuestion
	Content   func(answers domain.UserInputAnswers) (map[string]any, bool)
}

func nonEmptyTrimmed(v any) (string, bool) {
	s, ok := v.(string)
	if !ok {
		return "", false
	}
	t := strings.TrimSpace(s)
	if t == "" {
		return "", false
	}
	return t, true
}

func asObject(v any) (map[string]any, bool) {
	m, ok := v.(map[string]any)
	return m, ok && m != nil
}

func optionValue(opt domain.UserInputQuestionOption) string {
	if opt.Value != "" {
		return opt.Value
	}
	return opt.Label
}

func enumOptions(entries any) ([]domain.UserInputQuestionOption, bool) {
	rawList, ok := entries.([]any)
	if !ok || len(rawList) == 0 {
		return nil, false
	}
	values := make([]string, 0, len(rawList))
	counts := make(map[string]int, len(rawList))
	for _, entry := range rawList {
		s, ok := entry.(string)
		if !ok {
			return nil, false
		}
		values = append(values, s)
		counts[strings.TrimSpace(s)]++
	}

	options := make([]domain.UserInputQuestionOption, 0, len(values))
	labels := make(map[string]struct{}, len(values))
	for _, v := range values {
		plain := strings.TrimSpace(v)
		label := plain
		if plain == "" || counts[plain] != 1 {
			quoted, _ := json.Marshal(v)
			label = string(quoted)
		}
		labels[label] = struct{}{}
		options = append(options, domain.UserInputQuestionOption{
			Label:       label,
			Description: label,
			Value:       v,
		})
	}
	if len(labels) != len(options) {
		for i := range options {
			quoted, _ := json.Marshal(options[i].Value)
			lbl := string(quoted)
			options[i].Label = lbl
			options[i].Description = lbl
		}
	}
	return options, true
}

func titledOption(entry any) (domain.UserInputQuestionOption, bool) {
	obj, ok := asObject(entry)
	if !ok {
		return domain.UserInputQuestionOption{}, false
	}
	constVal, ok := obj["const"].(string)
	if !ok {
		return domain.UserInputQuestionOption{}, false
	}
	label, hasTitle := nonEmptyTrimmed(obj["title"])
	if !hasTitle {
		label, hasTitle = nonEmptyTrimmed(constVal)
	}
	if !hasTitle {
		return domain.UserInputQuestionOption{}, false
	}
	desc, hasDesc := nonEmptyTrimmed(obj["description"])
	if !hasDesc {
		desc = label
	}
	return domain.UserInputQuestionOption{
		Label:       label,
		Description: desc,
		Value:       constVal,
	}, true
}

func titledChoiceOptions(entries any) ([]domain.UserInputQuestionOption, bool) {
	rawList, ok := entries.([]any)
	if !ok || len(rawList) == 0 {
		return nil, false
	}
	options := make([]domain.UserInputQuestionOption, 0, len(rawList))
	for _, entry := range rawList {
		opt, ok := titledOption(entry)
		if !ok {
			return nil, false
		}
		options = append(options, opt)
	}
	return options, true
}

func asIntValue(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if math.Trunc(n) == n && !math.IsInf(n, 0) && !math.IsNaN(n) {
			return int(n), true
		}
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i), true
		}
	}
	return 0, false
}

func parseElicitationField(prop map[string]any) (elicitationField, []domain.UserInputQuestionOption, bool) {
	typ, _ := prop["type"].(string)
	switch typ {
	case "string":
		enumVal := prop["enum"]
		oneOfVal := prop["oneOf"]
		if enumVal == nil && oneOfVal == nil {
			return elicitationField{kind: fieldKindText}, nil, true
		}
		var options []domain.UserInputQuestionOption
		var ok bool
		if _, isSlice := oneOfVal.([]any); isSlice {
			options, ok = titledChoiceOptions(oneOfVal)
		} else {
			options, ok = enumOptions(enumVal)
		}
		if !ok {
			return elicitationField{}, nil, false
		}
		vals := make(map[string]struct{}, len(options))
		for _, opt := range options {
			vals[optionValue(opt)] = struct{}{}
		}
		return elicitationField{kind: fieldKindChoice, values: vals}, options, true

	case "array":
		items, ok := asObject(prop["items"])
		if !ok {
			return elicitationField{}, nil, false
		}
		var options []domain.UserInputQuestionOption
		itemType, _ := items["type"].(string)
		switch {
		case itemType == "string":
			options, ok = enumOptions(items["enum"])
		case itemType == "":
			options, ok = titledChoiceOptions(items["anyOf"])
		default:
			ok = false
		}
		if !ok {
			return elicitationField{}, nil, false
		}
		vals := make(map[string]struct{}, len(options))
		for _, opt := range options {
			vals[optionValue(opt)] = struct{}{}
		}
		minItems := 0
		if v, has := asIntValue(prop["minItems"]); has {
			minItems = v
		}
		maxItems, hasMax := asIntValue(prop["maxItems"])
		if (hasMax && (maxItems == 0 || minItems > maxItems)) || minItems > len(vals) {
			return elicitationField{}, nil, false
		}
		return elicitationField{
			kind:     fieldKindMultiChoice,
			values:   vals,
			minItems: minItems,
			maxItems: maxItems,
			hasMax:   hasMax,
		}, options, true

	case "boolean":
		return elicitationField{kind: fieldKindBoolean}, []domain.UserInputQuestionOption{
			{Label: "true", Description: "Yes", Value: "true"},
			{Label: "false", Description: "No", Value: "false"},
		}, true

	case "number", "integer":
		return elicitationField{kind: fieldKindNumber, integer: typ == "integer"}, nil, true

	default:
		return elicitationField{}, nil, false
	}
}

func typedElicitationAnswer(field elicitationField, answer any) (any, bool) {
	switch field.kind {
	case fieldKindText:
		s, ok := answer.(string)
		return s, ok

	case fieldKindBoolean:
		if b, ok := answer.(bool); ok {
			return b, true
		}
		if s, ok := answer.(string); ok {
			if s == "true" {
				return true, true
			}
			if s == "false" {
				return false, true
			}
		}
		return nil, false

	case fieldKindNumber:
		var parsed float64
		switch v := answer.(type) {
		case float64:
			parsed = v
		case int:
			parsed = float64(v)
		case int64:
			parsed = float64(v)
		case string:
			trimmed := strings.TrimSpace(v)
			if trimmed == "" {
				return nil, false
			}
			f, err := strconv.ParseFloat(trimmed, 64)
			if err != nil {
				return nil, false
			}
			parsed = f
		default:
			return nil, false
		}
		if math.IsNaN(parsed) || math.IsInf(parsed, 0) {
			return nil, false
		}
		if field.integer {
			if math.Trunc(parsed) != parsed {
				return nil, false
			}
			return int64(parsed), true
		}
		return parsed, true

	case fieldKindChoice:
		s, ok := answer.(string)
		if !ok {
			return nil, false
		}
		_, allowed := field.values[s]
		return s, allowed

	case fieldKindMultiChoice:
		var rawItems []string
		switch list := answer.(type) {
		case []string:
			rawItems = list
		case []any:
			rawItems = make([]string, 0, len(list))
			for _, item := range list {
				if s, ok := item.(string); ok {
					rawItems = append(rawItems, s)
				}
			}
		default:
			return nil, false
		}
		seen := make(map[string]struct{}, len(rawItems))
		selected := make([]string, 0, len(rawItems))
		for _, item := range rawItems {
			if _, ok := field.values[item]; !ok {
				continue
			}
			if _, dup := seen[item]; dup {
				continue
			}
			seen[item] = struct{}{}
			selected = append(selected, item)
		}
		if len(selected) == 0 && len(rawItems) > 0 {
			return nil, false
		}
		if len(selected) < field.minItems {
			return nil, false
		}
		if field.hasMax && len(selected) > field.maxItems {
			return nil, false
		}
		return selected, true

	default:
		return nil, false
	}
}

func extractRequiredIDs(schema map[string]any) map[string]struct{} {
	required := make(map[string]struct{})
	rawList, ok := schema["required"].([]any)
	if !ok {
		return required
	}
	for _, entry := range rawList {
		if s, ok := entry.(string); ok {
			required[s] = struct{}{}
		}
	}
	return required
}

func WithOptionalChoices(form *ElicitationQuestionForm, requestedSchema any) *ElicitationQuestionForm {
	if form == nil {
		return nil
	}
	schema, _ := asObject(requestedSchema)
	properties, _ := asObject(schema["properties"])
	required := extractRequiredIDs(schema)

	questions := make([]domain.UserInputQuestion, len(form.Questions))
	for i, q := range form.Questions {
		cp := q
		if !q.MultiSelect && len(q.Options) > 0 {
			if _, inProps := properties[q.ID]; inProps {
				if _, isReq := required[q.ID]; !isReq {
					cp.Required = false
				}
			}
		}
		questions[i] = cp
	}
	origRespond := form.Respond
	return &ElicitationQuestionForm{
		Questions: questions,
		Respond: func(answers domain.UserInputAnswers) CreateElicitationResponse {
			for _, q := range form.Questions {
				if _, isReq := required[q.ID]; isReq {
					if _, provided := answers[q.ID]; !provided {
						return CreateElicitationResponse{Action: "cancel"}
					}
				}
			}
			return origRespond(answers)
		},
	}
}

func ParseElicitationForm(requestedSchema any, message string, allowOther bool) (*ElicitationForm, bool) {
	schema, _ := asObject(requestedSchema)
	properties, _ := asObject(schema["properties"])
	required := extractRequiredIDs(schema)

	type parsedProp struct {
		id      string
		prop    map[string]any
		options []domain.UserInputQuestionOption
	}

	keys := make([]string, 0, len(properties))
	for k := range properties {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	fields := make(map[string]elicitationField, len(keys))
	parsedList := make([]parsedProp, 0, len(keys))
	for _, id := range keys {
		trimmed, ok := nonEmptyTrimmed(id)
		if !ok || trimmed != id {
			return nil, false
		}
		prop, ok := asObject(properties[id])
		if !ok {
			return nil, false
		}
		field, opts, ok := parseElicitationField(prop)
		if !ok {
			return nil, false
		}
		fields[id] = field
		parsedList = append(parsedList, parsedProp{id: id, prop: prop, options: opts})
	}

	companions := make(map[string]string)
	folded := make(map[string]struct{})
	for _, item := range parsedList {
		field := fields[item.id]
		if field.kind != fieldKindChoice {
			continue
		}
		if _, isReq := required[item.id]; isReq {
			continue
		}
		for _, candidate := range []string{item.id + "__other", item.id + "_other"} {
			if cField, ok := fields[candidate]; ok && cField.kind == fieldKindText {
				if _, cReq := required[candidate]; !cReq {
					companions[item.id] = candidate
					folded[candidate] = struct{}{}
					break
				}
			}
		}
	}

	questions := make([]domain.UserInputQuestion, 0, len(parsedList)-len(folded))
	for _, item := range parsedList {
		if _, isFolded := folded[item.id]; isFolded {
			continue
		}
		field := fields[item.id]
		header, ok := nonEmptyTrimmed(item.prop["title"])
		if !ok {
			header = fmt.Sprintf("Question %d", len(questions)+1)
		}
		promptText, ok := nonEmptyTrimmed(item.prop["description"])
		if !ok {
			promptText = message
		}
		_, hasCompanion := companions[item.id]
		_, isReq := required[item.id]

		allowCustom := field.kind == fieldKindText ||
			field.kind == fieldKindNumber ||
			hasCompanion ||
			(allowOther && field.kind == fieldKindChoice)

		q := domain.UserInputQuestion{
			ID:                item.id,
			Header:            header,
			Question:          promptText,
			Options:           item.options,
			MultiSelect:       field.kind == fieldKindMultiChoice,
			AllowCustomAnswer: allowCustom,
			Required:          isReq && (field.kind != fieldKindMultiChoice || field.minItems > 0),
		}
		questions = append(questions, q)
	}

	return &ElicitationForm{
		Questions: questions,
		Content: func(answers domain.UserInputAnswers) (map[string]any, bool) {
			content := make(map[string]any, len(questions))
			for _, item := range parsedList {
				if _, isFolded := folded[item.id]; isFolded {
					continue
				}
				field := fields[item.id]
				answer, provided := answers[item.id]
				if provided {
					if typed, ok := typedElicitationAnswer(field, answer); ok {
						content[item.id] = typed
						continue
					}
					if allowOther && field.kind == fieldKindChoice {
						if s, ok := answer.(string); ok && strings.TrimSpace(s) != "" {
							content[item.id] = s
							continue
						}
					}
					if companionID, ok := companions[item.id]; ok {
						if s, ok := answer.(string); ok {
							content[companionID] = s
							continue
						}
					}
				}
				if _, isReq := required[item.id]; isReq {
					return nil, false
				}
			}
			return content, true
		},
	}, true
}
