package tui

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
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
	m.bumpDomain(domainProviders)
	actions := []dialog.Action[intent]{
		keyAction(keymap.DialogFavorite, "favorite", false, Model.toggleFavoriteForKey),
		keyAction(keymap.DialogEffort, "effort", false, Model.openEffortForKey),
		modelAction(keymap.DialogRefresh, "refresh", func(m Model) (Model, tea.Cmd) {
			m.discoveringModels = true
			m.bumpDomain(domainProviders)
			return m, m.discoverModelsCmd()
		}),
	}
	if !m.hasAvailableProvider() {
		actions = append(actions,
			modelAction(keymap.DialogConnect, "connect", func(m Model) (Model, tea.Cmd) {
				return m.popDialog().openConnect()
			}),
			modelAction(keymap.DialogDoctor, "doctor", func(m Model) (Model, tea.Cmd) {
				return m.popDialog().openDoctor()
			}),
		)
	}
	return m.openList("Models", dialog.Medium, listSource{
		domains: domainProviders | domainThreadProj,
		items:   Model.modelItems,
		typed:   Model.customModelItems,
		tabs:    Model.modelTabs,
	}, actions...)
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
			Description: keymap.DialogConnect + " to connect · " + keymap.DialogDoctor + " for doctor",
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
			Tabs: []string{favoritesTab}, Title: "No favorites yet", Description: keymap.DialogFavorite + " stars a model",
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
		if instance.Installed || instance.AuthRequired || len(instance.AuthMethods) > 0 {
			targetID := instance.InstanceID
			failures = append(failures, dialog.Item[intent]{
				Key:         "login:" + string(instance.InstanceID),
				Tabs:        tab,
				Title:       "Sign in to " + providerName(instance),
				Description: "Authenticate this provider",
				Hint:        "/login",
				BrowseOnly:  true,
				Intent:      func(m Model) (Model, tea.Cmd) { return m.startProviderLogin(targetID) },
			})
		}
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
	case item.Hint != "":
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
			m.bumpDomain(domainProviders)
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
	default:
		current, _, runtimeMode, interactionMode := m.currentSelectionSnapshot()
		if instance != current {
			if target := m.findProvider(instance); target != nil {
				if adjRuntime, adjInteraction, ok := requiredModeAdjustment(target.Capabilities, runtimeMode, interactionMode); ok && (adjRuntime != nil || adjInteraction != nil) {
					item.Hint = modeAdjustmentHint(adjRuntime, adjInteraction)
				}
			}
		}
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
		adjRuntime, adjInteraction, ok := requiredModeAdjustment(caps, mode, interaction)
		if !ok {
			if !caps.SupportsRuntimeMode(mode) {
				return m, m.setToast(toastError, fmt.Sprintf("Provider %s does not support %s permissions. Choose a supported permission mode first", providerName(*target), domain.RuntimeModeInfoFor(mode).Label))
			}
			return m, m.setToast(toastError, fmt.Sprintf("Provider %s does not support %s mode. Change interaction mode first", providerName(*target), interactionLabel(interaction)))
		}
		if adjRuntime != nil || adjInteraction != nil {
			return m.confirmModeAdjustedSwitch(*target, change, mode, interaction, adjRuntime, adjInteraction)
		}
	}
	selection := domain.ModelSelection{InstanceID: change.instance, Model: change.model, Options: cloneOptionMap(change.options)}

	if m.draftMode || m.activeThreadID == "" || m.activeProj == nil {
		m.draft.pendingProbe = false
		m.draft.ProviderID, m.draft.Model = change.instance, change.model
		m.draft.Options, m.draft.RuntimeMode = cloneOptionMap(change.options), mode
		m.bumpDomain(domainThreadProj)
		m.recalculateLayout()
		if change.notice == "" {
			return m, nil
		}
		return m, m.setToast(toastSuccess, change.notice)
	}

	thread := m.activeProj.Thread
	return m, m.applySelectionCmd(m.activeThreadID, selection, change.instance != thread.ProviderInstanceID, change.notice)
}

func (m Model) confirmModeAdjustedSwitch(
	target provider.ProbeResult,
	change selectionChange,
	currentRuntime domain.RuntimeMode,
	currentInteraction domain.InteractionMode,
	adjRuntime *domain.RuntimeMode,
	adjInteraction *domain.InteractionMode,
) (Model, tea.Cmd) {
	name := providerName(target)
	note := fmt.Sprintf("%s does not support %s. Switch to %s with %s?",
		name,
		unsupportedModesDescription(currentRuntime, currentInteraction, adjRuntime != nil, adjInteraction != nil),
		name,
		adjustedModesDescription(adjRuntime, adjInteraction),
	)
	selection := domain.ModelSelection{InstanceID: change.instance, Model: change.model, Options: cloneOptionMap(change.options)}
	notice := cmp.Or(change.notice, fmt.Sprintf("Switched to %s (%s)", name, adjustedModesDescription(adjRuntime, adjInteraction)))
	return m.confirm("switch provider", note, func(m Model) (Model, tea.Cmd) {
		if m.draftMode || m.activeThreadID == "" || m.activeProj == nil {
			m.draft.pendingProbe = false
			m.draft.ProviderID, m.draft.Model = selection.InstanceID, selection.Model
			m.draft.Options = cloneOptionMap(selection.Options)
			if adjRuntime != nil {
				m.draft.RuntimeMode = *adjRuntime
			}
			if adjInteraction != nil {
				m.draft.InteractionMode = *adjInteraction
			}
			m.bumpDomain(domainThreadProj)
			m.recalculateLayout()
			return m, m.setToast(toastSuccess, notice)
		}
		return m, m.switchProviderWithModesCmd(m.activeThreadID, selection, adjRuntime, adjInteraction, notice)
	})
}

func requiredModeAdjustment(
	caps domain.ProviderCapabilities,
	currentRuntime domain.RuntimeMode,
	currentInteraction domain.InteractionMode,
) (*domain.RuntimeMode, *domain.InteractionMode, bool) {
	var adjRuntime *domain.RuntimeMode
	if !caps.SupportsRuntimeMode(currentRuntime) {
		chosen, ok := fallbackRuntimeMode(caps, currentRuntime)
		if !ok {
			return nil, nil, false
		}
		adjRuntime = &chosen
	}
	var adjInteraction *domain.InteractionMode
	if !caps.SupportsInteractionMode(currentInteraction) {
		chosen, ok := fallbackInteractionMode(caps, currentInteraction)
		if !ok {
			return nil, nil, false
		}
		adjInteraction = &chosen
	}
	return adjRuntime, adjInteraction, true
}

func fallbackRuntimeMode(caps domain.ProviderCapabilities, current domain.RuntimeMode) (domain.RuntimeMode, bool) {
	var strictest domain.RuntimeMode
	var strictestFound bool
	var closestStricter domain.RuntimeMode
	var closestFound bool
	for _, spec := range domain.RuntimeModes() {
		if !caps.SupportsRuntimeMode(spec.Mode) {
			continue
		}
		if !strictestFound {
			strictest, strictestFound = spec.Mode, true
		}
		if domain.IsRuntimeModeAbove(current, spec.Mode) {
			closestStricter, closestFound = spec.Mode, true
		}
	}
	if closestFound {
		return closestStricter, true
	}
	return strictest, strictestFound
}

func fallbackInteractionMode(caps domain.ProviderCapabilities, current domain.InteractionMode) (domain.InteractionMode, bool) {
	for _, candidate := range []domain.InteractionMode{domain.InteractionModeDefault, domain.InteractionModePlan} {
		if candidate != current && caps.SupportsInteractionMode(candidate) {
			return candidate, true
		}
	}
	return "", false
}

func modeAdjustmentHint(adjRuntime *domain.RuntimeMode, adjInteraction *domain.InteractionMode) string {
	return "uses " + adjustedModesDescription(adjRuntime, adjInteraction)
}

func adjustedModesDescription(adjRuntime *domain.RuntimeMode, adjInteraction *domain.InteractionMode) string {
	var parts []string
	if adjRuntime != nil {
		parts = append(parts, domain.RuntimeModeInfoFor(*adjRuntime).Label)
	}
	if adjInteraction != nil {
		parts = append(parts, interactionLabel(*adjInteraction)+" mode")
	}
	return strings.Join(parts, ", ")
}

func unsupportedModesDescription(
	currentRuntime domain.RuntimeMode,
	currentInteraction domain.InteractionMode,
	runtimeUnsupported bool,
	interactionUnsupported bool,
) string {
	var parts []string
	if runtimeUnsupported {
		parts = append(parts, domain.RuntimeModeInfoFor(currentRuntime).Label+" permissions")
	}
	if interactionUnsupported {
		parts = append(parts, interactionLabel(currentInteraction)+" mode")
	}
	return strings.Join(parts, " or ")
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
	initial := items(m)
	if len(initial) == 0 {
		return m, m.setToast(toastInfo, cmp.Or(modelID, "This model")+" has no "+setting+" setting")
	}
	return m.openListWithItems(title, dialog.Medium, listSource{domains: domainProviders | domainThreadProj, items: items}, initial)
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

const (
	permissionRuleKeyPrefix = "rule:"
	addPermissionRuleKey    = "action:add-permission-rule"
)

func (m Model) openPermissions() (Model, tea.Cmd) {
	m, dialogCmd := m.openList(
		"Permissions",
		dialog.Large,
		listSource{
			domains: domainProviders | domainThreadProj | domainPermissions | domainTheme,
			items:   Model.permissionItems,
			note:    Model.permissionDialogNote,
		},
		modelAction(keymap.DialogAdd, "add rule", Model.openAddPermissionRule),
		keyAction(keymap.DialogCancel, "delete rule", true, Model.deletePermissionRuleByKey),
	)
	return m, tea.Batch(dialogCmd, m.loadPermissionRulesCmd(m.activeProjectID()))
}

func (m Model) permissionDialogNote() string {
	instance, _, _, _ := m.currentSelectionSnapshot()
	var activeProbe *provider.ProbeResult
	for i := range m.providers {
		if m.providers[i].InstanceID == instance {
			activeProbe = &m.providers[i]
			break
		}
	}
	if activeProbe != nil {
		if activeProbe.Driver == domain.DriverPi && !activeProbe.Capabilities.Approvals.SupportsCommandApproval {
			return "Note: Pi runs tools without approval prompts; xocode permission rules only apply to intercepted prompts."
		}
		name := strings.ToLower(string(activeProbe.InstanceID) + " " + activeProbe.DisplayName)
		if strings.Contains(name, "kiro") || activeProbe.Capabilities.RuntimePolicy.Enforcement == domain.RuntimePolicyClientBoundary {
			return "Note: this provider may enforce its own permissions; xocode rules only apply to intercepted prompts."
		}
	}
	return keymap.DialogAdd + " add rule · " + keymap.DialogCancel + " delete rule"
}

func (m Model) permissionItems() []dialog.Item[intent] {
	_, _, current, _ := m.currentSelectionSnapshot()
	capabilities := m.activeCapabilities()
	specs := domain.RuntimeModes()
	items := make([]dialog.Item[intent], 0, len(specs)+len(m.permissionRules)+1)
	for _, spec := range specs {
		item := dialog.Item[intent]{
			Key:         string(spec.Mode),
			Category:    "Runtime mode",
			Title:       spec.Label,
			Description: spec.Description,
			Current:     spec.Mode == current,
			Intent:      func(m Model) (Model, tea.Cmd) { return m.setPermissions(spec.Mode) },
		}
		supported := spec.Mode == domain.RuntimeModeApprovalRequired
		if capabilities != nil {
			supported = capabilities.SupportsRuntimeMode(spec.Mode)
		}
		if !m.defaultConfig.ManagedPolicy.AllowsRuntimeMode(spec.Mode) {
			item.Disabled, item.Hint = true, "locked by policy"
		} else if !supported {
			item.Disabled, item.Hint = true, "unsupported"
		}
		items = append(items, item)
	}

	tierOrder := []struct {
		tier     domain.PermissionRuleTier
		category string
	}{
		{domain.PermissionRuleTierProject, "Project rules"},
		{domain.PermissionRuleTierGlobal, "Global rules"},
		{domain.PermissionRuleTierRepo, "Repo rules"},
	}
	for _, group := range tierOrder {
		for i, resolved := range m.permissionRules {
			if resolved.Tier != group.tier {
				continue
			}
			hint := string(resolved.Tier)
			markerColor := m.palette.Muted
			switch resolved.Rule.Action {
			case domain.PermissionRuleAllow:
				markerColor = m.palette.Success
			case domain.PermissionRuleAsk:
				markerColor = m.palette.Warning
			case domain.PermissionRuleDeny:
				markerColor = m.palette.Error
			}
			if resolved.Untrusted {
				hint = "repo · untrusted"
				markerColor = m.palette.Muted
			}
			resolvedRule := resolved
			ruleSummary := describePermissionRuleTargets(resolved.Rule)
			items = append(items, dialog.Item[intent]{
				Key:         fmt.Sprintf("%s%d", permissionRuleKeyPrefix, i),
				Category:    group.category,
				Title:       fmt.Sprintf("[%s] %s", resolved.Rule.Action, resolved.Rule.DisplayName()),
				Description: ruleSummary,
				Keywords:    string(resolved.Rule.Action) + " " + string(resolved.Tier) + " " + ruleSummary,
				Hint:        hint,
				Marker:      "●",
				MarkerColor: markerColor,
				KeepOpen:    true,
				Intent: func(m Model) (Model, tea.Cmd) {
					return m.openPermissionRuleDetails(resolvedRule), nil
				},
			})
		}
	}

	items = append(items, dialog.Item[intent]{
		Key:         addPermissionRuleKey,
		Category:    "Rule actions",
		Title:       "+ Add permission rule",
		Description: "Create a project or global allow, ask, or deny rule",
		KeepOpen:    true,
		Intent:      Model.openAddPermissionRule,
	})
	return items
}

func (m Model) openPermissionRuleDetails(resolved domain.ResolvedPermissionRule) Model {
	norm := resolved.Rule.Normalized()
	tier := string(resolved.Tier)
	if resolved.Untrusted {
		tier += " (untrusted)"
	}
	status := "inactive"
	if resolved.Active {
		status = "active"
	}
	lines := []string{
		"Tier: " + tier,
		"Action: " + string(norm.Action),
		"Status: " + status,
	}
	if norm.Kind != "" {
		lines = append(lines, "Kind: "+string(norm.Kind))
	}
	if norm.CommandPrefix != "" {
		lines = append(lines, "Command prefix: "+norm.CommandPrefix)
	}
	if norm.Tool != "" {
		lines = append(lines, "Tool: "+norm.Tool)
	}
	if norm.Path != "" {
		lines = append(lines, "Path glob: "+norm.Path)
	}
	if resolved.Tier == domain.PermissionRuleTierRepo {
		lines = append(lines, "", "Repository rules are defined in xocode.toml and cannot be deleted here.")
	} else {
		lines = append(lines, "", "Press esc to return, or "+keymap.DialogCancel+" in the permissions list to delete this rule.")
	}
	return m.details("Permission rule: "+resolved.Rule.DisplayName(), strings.Join(lines, "\n"))
}

func describePermissionRuleTargets(rule domain.PermissionRule) string {
	norm := rule.Normalized()
	var parts []string
	if norm.Kind != "" {
		parts = append(parts, "kind="+string(norm.Kind))
	}
	if norm.CommandPrefix != "" {
		parts = append(parts, "cmd="+norm.CommandPrefix)
	}
	if norm.Tool != "" {
		parts = append(parts, "tool="+norm.Tool)
	}
	if norm.Path != "" {
		parts = append(parts, "path="+norm.Path)
	}
	return strings.Join(parts, " · ")
}

func (m Model) openAddPermissionRule() (Model, tea.Cmd) {
	defaultTier := string(domain.PermissionRuleTierGlobal)
	tiers := []string{string(domain.PermissionRuleTierGlobal)}
	if m.activeProjectID() != "" {
		defaultTier = string(domain.PermissionRuleTierProject)
		tiers = []string{string(domain.PermissionRuleTierProject), string(domain.PermissionRuleTierGlobal)}
	}
	kindChoices := make([]string, len(domain.PermissionRuleKinds()))
	for i, k := range domain.PermissionRuleKinds() {
		kindChoices[i] = string(k)
	}
	fields := []dialog.Field{
		{Label: "Tier", Value: defaultTier, Choices: tiers, Required: true},
		{Label: "Action", Value: string(domain.PermissionRuleAllow), Choices: []string{"allow", "ask", "deny"}, Required: true},
		{Label: "Kind", Choices: kindChoices, Placeholder: "optional (command, file-read, file-change, ...)"},
		{Label: "Command prefix", Placeholder: "e.g. go test or git status"},
		{Label: "Tool", Placeholder: "e.g. Bash or mcp__*"},
		{Label: "Path glob", Placeholder: "e.g. src/**/*.go or **/.env*"},
		{Label: "Name", Placeholder: "optional label"},
	}
	form, cmd := dialog.NewForm(m.palette, "Add permission rule", "save", fields, func(values []string) intent {
		return func(m Model) (Model, tea.Cmd) {
			tier := domain.PermissionRuleTier(strings.TrimSpace(values[0]))
			action, err := domain.ParsePermissionRuleAction(values[1])
			if err != nil {
				return m, m.setToast(toastError, formatError(err))
			}
			rule := domain.PermissionRule{
				Action:        action,
				Kind:          domain.RequestKind(strings.TrimSpace(values[2])),
				CommandPrefix: strings.TrimSpace(values[3]),
				Tool:          strings.TrimSpace(values[4]),
				Path:          strings.TrimSpace(values[5]),
				Name:          strings.TrimSpace(values[6]),
			}.Normalized()
			if err := rule.Validate(); err != nil {
				return m, m.setToast(toastError, formatError(err))
			}
			return m, m.addPermissionRuleCmd(m.activeProjectID(), tier, rule)
		}
	})
	return m.pushDialog(form.WithWidth(dialog.Large)), cmd
}

func (m Model) deletePermissionRuleByKey(selected string) (Model, tea.Cmd) {
	rawIndex, ok := strings.CutPrefix(selected, permissionRuleKeyPrefix)
	if !ok {
		return m, m.setToast(toastInfo, "Select a project or global rule to delete")
	}
	idx, err := strconv.Atoi(rawIndex)
	if err != nil || idx < 0 || idx >= len(m.permissionRules) {
		return m, m.setToast(toastInfo, "Select a project or global rule to delete")
	}
	resolved := m.permissionRules[idx]
	if resolved.Tier == domain.PermissionRuleTierRepo {
		return m, m.setToast(toastInfo, "Repository rules are defined in xocode.toml and cannot be deleted here")
	}
	return m, m.removePermissionRuleCmd(m.activeProjectID(), resolved.Tier, resolved.Rule)
}

func (m Model) openMode() (Model, tea.Cmd) {
	return m.openList("Interaction mode", dialog.Medium, listSource{domains: domainProviders | domainThreadProj, items: Model.modeItems})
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
