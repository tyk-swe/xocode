package tui

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
)

const (
	customModelCategory = "Custom model"
	modelKeySeparator   = "\x00"
	blockedProviderHint = "stop the run first"
)

type selectionChange struct {
	instance domain.ProviderInstanceID
	model    string
	options  map[string]any
	notice   string
}

func (m Model) openModels() (Model, tea.Cmd) {
	return m.openList("Models", dialog.Medium, listSource{items: Model.modelItems, typed: Model.customModelItems},
		dialog.Action[intent]{Key: "ctrl+t", Label: "effort", Intent: func(selected string) intent {
			return func(m Model) (Model, tea.Cmd) { return m.openEffortForKey(selected) }
		}},
		dialog.Action[intent]{Key: "ctrl+l", Label: "legacy", Intent: func(string) intent {
			return func(m Model) (Model, tea.Cmd) {
				m.showLegacyModels = !m.showLegacyModels
				return m, nil
			}
		}},
		dialog.Action[intent]{Key: "ctrl+r", Label: "refresh", Intent: func(string) intent {
			return func(m Model) (Model, tea.Cmd) {
				m.discoveringModels = true
				return m, m.discoverModelsCmd()
			}
		}},
	)
}

func (m Model) modelItems() []dialog.Item[intent] {
	var items []dialog.Item[intent]
	if m.discoveringModels {
		items = append(items, dialog.Item[intent]{Title: "Discovering models…", Disabled: true})
	}
	if len(m.providers) == 0 {
		return append(items, dialog.Item[intent]{Title: "No provider available", Disabled: true})
	}
	currentInstance, selection, _, _ := m.currentSelectionSnapshot()
	var resolvedCurrentID string
	if resolved, ok := m.catalogModel(currentInstance, selection.Model); ok {
		resolvedCurrentID = resolved.ID
	}
	for _, instance := range m.providers {
		category := providerName(instance)
		if !instance.Available {
			category += " · unavailable"
		}
		if instance.Error != "" {
			items = append(items, dialog.Item[intent]{Category: category, Title: instance.Error, Disabled: true})
		}
		for _, model := range catalogModels(instance, selection) {
			current := instance.InstanceID == currentInstance && resolvedCurrentID != "" && strings.EqualFold(resolvedCurrentID, model.ID)
			item := m.modelItem(instance.InstanceID, model)
			item.Category = category
			item.Title = model.DisplayName
			item.Keywords = strings.Join(append([]string{model.ID, model.Description}, model.Aliases...), " ")
			item.Current = current
			item.SearchOnly = model.IsLegacy && !m.showLegacyModels && !current
			if model.ContextWindow > 0 {
				item.Description = formatContextWindow(model.ContextWindow)
			}
			switch {
			case item.Disabled:
			case model.IsCustom:
				item.Hint = "custom"
			case model.IsLegacy:
				item.Hint = "legacy"
			}
			items = append(items, item)
		}
	}
	return items
}

func (m Model) customModelItems(query string) []dialog.Item[intent] {
	current, selection, _, _ := m.currentSelectionSnapshot()
	instances := slices.Clone(m.providers)
	slices.SortStableFunc(instances, func(a, b provider.ProbeResult) int {
		rank := func(instance provider.ProbeResult) int {
			if instance.InstanceID == current {
				return 0
			}
			return 1
		}
		return cmp.Compare(rank(a), rank(b))
	})
	known := slices.ContainsFunc(instances, func(instance provider.ProbeResult) bool {
		return slices.ContainsFunc(catalogModels(instance, selection), func(model provider.ModelInfo) bool {
			return modelMatchesExactly(model, query)
		})
	})
	if known {
		return nil
	}
	items := make([]dialog.Item[intent], 0, len(instances))
	for _, instance := range instances {
		item := m.modelItem(instance.InstanceID, provider.ModelInfo{ID: query, DisplayName: query, IsCustom: true})
		item.Category = customModelCategory
		item.Title = "Use " + query
		item.Description = providerName(instance)
		items = append(items, item)
	}
	return items
}

func (m Model) modelItem(instance domain.ProviderInstanceID, model provider.ModelInfo) dialog.Item[intent] {
	item := dialog.Item[intent]{
		Key: string(instance) + modelKeySeparator + model.ID,
		Intent: func(m Model) (Model, tea.Cmd) {
			return m.applySelection(selectionChange{instance: instance, model: model.ID, options: m.optionsFor(instance, model)})
		},
	}
	if m.switchBlocked(instance) {
		item.Disabled, item.Hint = true, blockedProviderHint
	}
	return item
}

func (m Model) catalogModel(instance domain.ProviderInstanceID, modelID string) (provider.ModelInfo, bool) {
	found := m.findProvider(instance)
	if found == nil {
		return provider.ModelInfo{}, false
	}
	_, selection, _, _ := m.currentSelectionSnapshot()
	return resolveCatalogModelMatch(catalogModels(*found, selection), modelID)
}

func (m Model) isCurrentModel(instance domain.ProviderInstanceID, model provider.ModelInfo) bool {
	current, selection, _, _ := m.currentSelectionSnapshot()
	if instance != current {
		return false
	}
	resolved, ok := m.catalogModel(instance, selection.Model)
	return ok && strings.EqualFold(resolved.ID, model.ID)
}

func (m Model) optionsFor(instance domain.ProviderInstanceID, model provider.ModelInfo) map[string]any {
	current, selection, _, _ := m.currentSelectionSnapshot()
	switch {
	case instance != current:
		return modelOptions(model, nil)
	case len(model.Options) > 0:
		return modelOptions(model, selection.Options)
	case m.isCurrentModel(instance, model):
		return cloneOptionMap(selection.Options)
	default:
		return nil
	}
}

func (m Model) switchBlocked(instance domain.ProviderInstanceID) bool {
	current, _, _, _ := m.currentSelectionSnapshot()
	return instance != current && m.activeRunInProgress()
}

func (m Model) applySelection(change selectionChange) (Model, tea.Cmd) {
	if m.switchBlocked(change.instance) {
		return m, m.setToast(toastError, "Stop the run before switching provider")
	}
	_, _, currentMode, _ := m.currentSelectionSnapshot()
	mode := m.reconcileModeForProvider(change.instance, currentMode)
	selection := domain.ModelSelection{InstanceID: change.instance, Model: change.model, Options: cloneOptionMap(change.options)}
	m.rememberSessionSelection(change.instance, change.model, change.options, mode)

	if m.draftMode || m.activeThreadID == "" || m.activeProj == nil {
		m.draft.ProviderID = change.instance
		m.draft.Model = change.model
		m.draft.Options = cloneOptionMap(change.options)
		m.draft.RuntimeMode = mode
		m.recalculateLayout()
		if change.notice == "" {
			return m, nil
		}
		return m, m.setToast(toastSuccess, change.notice)
	}

	thread := m.activeProj.Thread
	changed := mode
	if mode == thread.RuntimeMode {
		changed = ""
	}
	apply := m.applySelectionCmd(m.activeThreadID, selection, change.instance != thread.ProviderInstanceID, changed)
	return m, withNotice(apply, change.notice)
}

func (m Model) openEffort() (Model, tea.Cmd) {
	instance, selection, _, _ := m.currentSelectionSnapshot()
	return m.openOptions("Effort", "reasoning effort", instance, selection.Model, traitOptions)
}

func (m Model) openSpeed() (Model, tea.Cmd) {
	instance, selection, _, _ := m.currentSelectionSnapshot()
	return m.openOptions("Speed", "speed", instance, selection.Model, speedOptions)
}

func (m Model) openEffortForKey(key string) (Model, tea.Cmd) {
	instance, modelID, ok := strings.Cut(key, modelKeySeparator)
	if !ok {
		return m, nil
	}
	model, found := m.catalogModel(domain.ProviderInstanceID(instance), modelID)
	if !found || len(traitOptions(model)) == 0 {
		return m, m.setToast(toastInfo, modelID+" has no reasoning effort setting")
	}
	return m.popDialog().openOptions("Effort", "reasoning effort", domain.ProviderInstanceID(instance), model.ID, traitOptions)
}

func (m Model) openOptions(
	title, setting string,
	instance domain.ProviderInstanceID,
	modelID string,
	descriptors func(provider.ModelInfo) []provider.ModelOptionDescriptor,
) (Model, tea.Cmd) {
	items := func(m Model) []dialog.Item[intent] {
		return m.optionItems(instance, modelID, descriptors)
	}
	if len(items(m)) == 0 {
		return m, m.setToast(toastInfo, cmp.Or(modelID, "This model")+" has no "+setting+" setting")
	}
	return m.openList(title, dialog.Medium, listSource{items: items})
}

func (m Model) optionItems(
	instance domain.ProviderInstanceID,
	modelID string,
	descriptors func(provider.ModelInfo) []provider.ModelOptionDescriptor,
) []dialog.Item[intent] {
	model, ok := m.catalogModel(instance, modelID)
	if !ok {
		return nil
	}
	values := m.optionsFor(instance, model)
	var items []dialog.Item[intent]
	for _, option := range descriptors(model) {
		name := cmp.Or(strings.TrimSpace(option.Label), option.ID)
		for _, choice := range optionChoices(option) {
			item := dialog.Item[intent]{
				Key:         fmt.Sprintf("%s=%v", option.ID, choice.value),
				Category:    name,
				Title:       choice.label,
				Description: choice.description,
				Current:     values[option.ID] == choice.value,
				Intent: func(m Model) (Model, tea.Cmd) {
					return m.applySelection(selectionChange{
						instance: instance,
						model:    model.ID,
						options:  withOption(m.optionsFor(instance, model), option, choice.value),
						notice:   name + ": " + choice.label,
					})
				},
			}
			if choice.isDefault {
				item.Hint = "default"
			}
			items = append(items, item)
		}
	}
	return items
}

func (m Model) openPermissions() (Model, tea.Cmd) {
	return m.openList("Permissions", dialog.Medium, listSource{items: Model.permissionItems})
}

func (m Model) permissionItems() []dialog.Item[intent] {
	_, _, current, _ := m.currentSelectionSnapshot()
	capabilities := m.activeCapabilities()
	items := make([]dialog.Item[intent], 0, len(permissionModeSpecs))
	for _, spec := range permissionModeSpecs {
		item := dialog.Item[intent]{
			Key:         string(spec.mode),
			Title:       spec.label,
			Description: spec.description,
			Current:     spec.mode == current,
			Intent:      func(m Model) (Model, tea.Cmd) { return m.setPermissions(spec.mode) },
		}
		supported := spec.mode == domain.RuntimeModeApprovalRequired
		if capabilities != nil {
			supported = capabilities.SupportsRuntimeMode(spec.mode)
		}
		if !supported {
			item.Disabled, item.Hint = true, "unsupported"
		}
		items = append(items, item)
	}
	return items
}

func (m Model) openMode() (Model, tea.Cmd) {
	return m.openList("Mode", dialog.Medium, listSource{items: Model.modeItems})
}

func (m Model) modeItems() []dialog.Item[intent] {
	_, _, _, current := m.currentSelectionSnapshot()
	capabilities := m.activeCapabilities()
	modes := []struct {
		mode               domain.InteractionMode
		title, description string
	}{
		{domain.InteractionModeDefault, "Build", "Make changes and run commands"},
		{domain.InteractionModePlan, "Plan", "Propose a plan before changing anything"},
	}
	items := make([]dialog.Item[intent], 0, len(modes))
	for _, entry := range modes {
		item := dialog.Item[intent]{
			Key:         string(entry.mode),
			Title:       entry.title,
			Description: entry.description,
			Current:     entry.mode == current,
			Intent:      func(m Model) (Model, tea.Cmd) { return m.setInteraction(entry.mode) },
		}
		if capabilities != nil && !capabilities.SupportsInteractionMode(entry.mode) {
			item.Disabled, item.Hint = true, "unsupported"
		}
		items = append(items, item)
	}
	return items
}
