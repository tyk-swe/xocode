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
	favoritesTab        = "\x00favorites"
	olderModelsKey      = "older-models:"
)

type selectionChange struct {
	instance domain.ProviderInstanceID
	model    string
	options  map[string]any
	notice   string
}

func (m Model) openModels() (Model, tea.Cmd) {
	m.expandLegacyModels = m.currentModelIsLegacy()
	actions := []dialog.Action[intent]{
		keyAction("ctrl+f", "favorite", false, Model.toggleFavoriteForKey),
		keyAction("ctrl+t", "effort", false, Model.openEffortForKey),
		modelAction("ctrl+r", "refresh", func(m Model) (Model, tea.Cmd) {
			m.discoveringModels = true
			return m, m.discoverModelsCmd()
		}),
	}
	if !m.hasAvailableProvider() {
		actions = append(actions,
			modelAction("ctrl+g", "connect", func(m Model) (Model, tea.Cmd) {
				return m.popDialog().openConnect()
			}),
			modelAction("ctrl+d", "doctor", func(m Model) (Model, tea.Cmd) {
				return m.popDialog().openDoctor()
			}),
		)
	}
	return m.openList("Models", dialog.Medium, listSource{items: Model.modelItems, typed: Model.customModelItems, tabs: Model.modelTabs}, actions...)
}

func (m Model) currentModelIsLegacy() bool {
	instance, selection, _, _ := m.currentSelectionSnapshot()
	model, ok := m.catalogModel(instance, selection.Model)
	return ok && model.IsLegacy
}

func (m Model) modelTabs() ([]dialog.Tab, string) {
	if len(m.providers) == 0 {
		return nil, ""
	}
	providerTabs := make([]dialog.Tab, len(m.providers))
	for i, instance := range m.providers {
		providerTabs[i] = dialog.Tab{Key: string(instance.InstanceID), Label: providerName(instance)}
	}
	tabs := append([]dialog.Tab{{Key: favoritesTab, Label: "★ Favorites"}}, providerTabs...)
	if m.hasListedFavorite() {
		return tabs, favoritesTab
	}
	current, _, _, _ := m.currentSelectionSnapshot()
	return tabs, string(current)
}

func (m Model) isFavorite(instance domain.ProviderInstanceID, modelID string) bool {
	return slices.ContainsFunc(m.favoriteModels, func(ref domain.ModelRef) bool {
		return ref.InstanceID == instance && strings.EqualFold(ref.Model, modelID)
	})
}

func (m Model) hasListedFavorite() bool {
	_, selection, _, _ := m.currentSelectionSnapshot()
	return slices.ContainsFunc(m.providers, func(instance provider.ProbeResult) bool {
		return slices.ContainsFunc(catalogModels(instance, selection), func(model provider.ModelInfo) bool {
			return m.isFavorite(instance.InstanceID, model.ID)
		})
	})
}

func (m Model) modelItems() []dialog.Item[intent] {
	var status []dialog.Item[intent]
	if m.discoveringModels {
		status = []dialog.Item[intent]{{Title: "Discovering models…", Disabled: true}}
	}
	if len(m.providers) == 0 {
		return append(status, dialog.Item[intent]{
			Title:       "No provider available",
			Description: "ctrl+g to connect · ctrl+d for doctor",
			Disabled:    true,
		})
	}
	var browse, favorites []dialog.Item[intent]
	for _, instance := range m.providers {
		listed, starred := m.providerModelItems(instance)
		browse = append(browse, listed...)
		favorites = append(favorites, starred...)
	}
	if len(favorites) == 0 {
		favorites = []dialog.Item[intent]{{
			Tabs: []string{favoritesTab}, Title: "No favorites yet", Description: "ctrl+f stars a model",
			Disabled: true, BrowseOnly: true,
		}}
	}
	return slices.Concat(status, browse, favorites)
}

func (m Model) providerModelItems(instance provider.ProbeResult) (listed, starred []dialog.Item[intent]) {
	currentInstance, selection, _, _ := m.currentSelectionSnapshot()
	resolvedCurrentID := ""
	if resolved, ok := m.catalogModel(currentInstance, selection.Model); ok {
		resolvedCurrentID = resolved.ID
	}
	tab := []string{string(instance.InstanceID)}
	var failures, favorite, regular, older, search []dialog.Item[intent]
	if instance.Error != "" {
		failures = append(failures, dialog.Item[intent]{
			Tabs:     tab,
			Title:    instance.Error,
			Disabled: true,
		})
	}
	if !instance.Available {
		failures = append(failures,
			dialog.Item[intent]{
				Key:         "connect:" + string(instance.InstanceID),
				Tabs:        tab,
				Title:       "Connect a provider",
				Description: "Install an ACP agent",
				Hint:        "/connect",
				BrowseOnly:  true,
				Intent:      func(m Model) (Model, tea.Cmd) { return m.openConnect() },
			},
			dialog.Item[intent]{
				Key:         "doctor:" + string(instance.InstanceID),
				Tabs:        tab,
				Title:       "Run doctor",
				Description: "Inspect provider diagnostics",
				Hint:        "/doctor",
				BrowseOnly:  true,
				Intent:      func(m Model) (Model, tea.Cmd) { return m.openDoctor() },
			},
		)
	}
	models := catalogModels(instance, selection)
	if instance.Available && instance.Driver.SpeaksACP() && len(instance.Models) == 0 && instance.DefaultModel == "" {
		models = append(models, provider.ModelInfo{DisplayName: "Use provider default"})
	}
	for _, model := range models {
		current := instance.InstanceID == currentInstance && strings.EqualFold(resolvedCurrentID, model.ID)
		item := m.catalogItem(instance, model, current)
		item.Tabs, item.BrowseOnly = tab, true
		found := item
		found.Tabs, found.BrowseOnly, found.SearchOnly = nil, false, true
		found.Description = strings.Join(slices.DeleteFunc([]string{providerName(instance), item.Description}, func(part string) bool { return part == "" }), " · ")
		search = append(search, found)
		switch {
		case item.Starred:
			favorite = append(favorite, item)
			starredItem := item
			starredItem.Tabs, starredItem.Description = []string{favoritesTab}, providerName(instance)
			starred = append(starred, starredItem)
		case model.IsLegacy && !current:
			older = append(older, item)
		default:
			regular = append(regular, item)
		}
	}
	if len(older) == 0 {
		return slices.Concat(failures, favorite, regular, search), starred
	}
	toggle := []dialog.Item[intent]{m.olderModelsItem(instance.InstanceID, len(older))}
	if !m.expandLegacyModels {
		return slices.Concat(failures, favorite, regular, toggle, search), starred
	}
	return slices.Concat(failures, favorite, regular, older, toggle, search), starred
}

func (m Model) catalogItem(instance provider.ProbeResult, model provider.ModelInfo, current bool) dialog.Item[intent] {
	item := m.modelItem(instance.InstanceID, model)
	item.Title, item.Current, item.Starred = model.DisplayName, current, m.isFavorite(instance.InstanceID, model.ID)
	item.Keywords = strings.Join(append([]string{model.ID, model.Description, providerName(instance)}, model.Aliases...), " ")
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
	return item
}

func (m Model) olderModelsItem(instance domain.ProviderInstanceID, count int) dialog.Item[intent] {
	hint := "▸"
	if m.expandLegacyModels {
		hint = "▾"
	}
	return dialog.Item[intent]{
		Key:        olderModelsKey + string(instance),
		Tabs:       []string{string(instance)},
		Title:      fmt.Sprintf("Older models (%d)", count),
		Hint:       hint,
		BrowseOnly: true,
		KeepOpen:   true,
		Intent: func(m Model) (Model, tea.Cmd) {
			m.expandLegacyModels = !m.expandLegacyModels
			return m, nil
		},
	}
}

func (m Model) toggleFavoriteForKey(key string) (Model, tea.Cmd) {
	instance, modelID, ok := strings.Cut(key, modelKeySeparator)
	if !ok {
		return m, nil
	}
	model, listed := m.catalogModel(domain.ProviderInstanceID(instance), modelID)
	if !listed || model.IsCustom {
		return m, m.setToast(toastInfo, "Only listed models can be favorites")
	}
	ref := domain.ModelRef{InstanceID: domain.ProviderInstanceID(instance), Model: model.ID}
	return m, m.setFavoriteCmd(ref, !m.isFavorite(ref.InstanceID, ref.Model))
}

func (m Model) customModelItems(query string) []dialog.Item[intent] {
	current, selection, _, _ := m.currentSelectionSnapshot()
	instances := slices.Clone(m.providers)
	slices.SortStableFunc(instances, func(a, b provider.ProbeResult) int {
		if a.InstanceID == current && b.InstanceID != current {
			return -1
		}
		if b.InstanceID == current && a.InstanceID != current {
			return 1
		}
		return 0
	})
	known := slices.ContainsFunc(instances, func(instance provider.ProbeResult) bool {
		return slices.ContainsFunc(catalogModels(instance, selection), func(model provider.ModelInfo) bool {
			return modelMatchesExactly(model, query)
		})
	})
	if known {
		return nil
	}
	items := make([]dialog.Item[intent], len(instances))
	for i, instance := range instances {
		item := m.modelItem(instance.InstanceID, provider.ModelInfo{ID: query, DisplayName: query, IsCustom: true})
		item.Category, item.Title, item.Description = customModelCategory, "Use "+query, providerName(instance)
		items[i] = item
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
	switch {
	case m.switchBlocked(instance):
		item.Disabled, item.Hint = true, blockedProviderHint
	case m.providerUnavailable(instance):
		item.Disabled, item.Hint = true, "unavailable"
	}
	return item
}

func (m Model) providerUnavailable(instance domain.ProviderInstanceID) bool {
	p := m.findProvider(instance)
	return p != nil && !p.Available
}

func (m Model) catalogModel(instance domain.ProviderInstanceID, modelID string) (provider.ModelInfo, bool) {
	found := m.findProvider(instance)
	if found == nil {
		return provider.ModelInfo{}, false
	}
	_, selection, _, _ := m.currentSelectionSnapshot()
	if modelID == "" && m.draftMode {
		return resolveCatalogModelMatch(found.Models, found.DefaultModel)
	}
	return resolveCatalogModelMatch(catalogModels(*found, selection), modelID)
}

func (m Model) optionsFor(instance domain.ProviderInstanceID, model provider.ModelInfo) map[string]any {
	current, selection, _, _ := m.currentSelectionSnapshot()
	switch {
	case instance != current:
		return modelOptions(model, nil)
	case len(model.Options) > 0:
		return modelOptions(model, selection.Options)
	default:
		if resolved, ok := m.catalogModel(instance, selection.Model); ok && strings.EqualFold(resolved.ID, model.ID) {
			return cloneOptionMap(selection.Options)
		}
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
	_, _, mode, interaction := m.currentSelectionSnapshot()
	if target := m.findProvider(change.instance); target != nil {
		caps := target.Capabilities
		if !caps.SupportsRuntimeMode(mode) {
			return m, m.setToast(toastError, fmt.Sprintf("Provider %s does not support %s. Choose a supported permission mode first", change.instance, mode))
		}
		if !caps.SupportsInteractionMode(interaction) {
			return m, m.setToast(toastError, fmt.Sprintf("Provider %s does not support %s. Change interaction mode first", change.instance, interaction))
		}
	}
	selection := domain.ModelSelection{InstanceID: change.instance, Model: change.model, Options: cloneOptionMap(change.options)}

	if m.draftMode || m.activeThreadID == "" || m.activeProj == nil {
		m.draft.ProviderID, m.draft.Model = change.instance, change.model
		m.draft.Options, m.draft.RuntimeMode = cloneOptionMap(change.options), mode
		m.recalculateLayout()
		if change.notice == "" {
			return m, nil
		}
		return m, m.setToast(toastSuccess, change.notice)
	}

	thread := m.activeProj.Thread
	return m, m.applySelectionCmd(m.activeThreadID, selection, change.instance != thread.ProviderInstanceID, change.notice)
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
	items := func(m Model) []dialog.Item[intent] { return m.optionItems(instance, modelID, descriptors) }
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
						model:    modelID,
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
	specs := domain.RuntimeModes()
	items := make([]dialog.Item[intent], len(specs))
	for i, spec := range specs {
		item := dialog.Item[intent]{
			Key:         string(spec.Mode),
			Title:       spec.Label,
			Description: spec.Description,
			Current:     spec.Mode == current,
			Intent:      func(m Model) (Model, tea.Cmd) { return m.setPermissions(spec.Mode) },
		}
		supported := spec.Mode == domain.RuntimeModeApprovalRequired
		if capabilities != nil {
			supported = capabilities.SupportsRuntimeMode(spec.Mode)
		}
		if !supported {
			item.Disabled, item.Hint = true, "unsupported"
		}
		items[i] = item
	}
	return items
}

func (m Model) openMode() (Model, tea.Cmd) {
	return m.openList("Mode", dialog.Medium, listSource{items: Model.modeItems})
}

func (m Model) modeItems() []dialog.Item[intent] {
	_, _, _, current := m.currentSelectionSnapshot()
	capabilities := m.activeCapabilities()
	modes := domain.InteractionModes()
	items := make([]dialog.Item[intent], len(modes))
	for i, entry := range modes {
		item := dialog.Item[intent]{
			Key:         string(entry.Mode),
			Title:       entry.Label,
			Description: entry.Description,
			Current:     entry.Mode == current,
			Intent:      func(m Model) (Model, tea.Cmd) { return m.setInteraction(entry.Mode) },
		}
		if capabilities != nil && !capabilities.SupportsInteractionMode(entry.Mode) {
			item.Disabled, item.Hint = true, "unsupported"
		}
		items[i] = item
	}
	return items
}
