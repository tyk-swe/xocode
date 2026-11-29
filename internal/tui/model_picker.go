package tui

import (
	"fmt"
	"maps"
	"sort"
	"strings"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type modelPickerFocus int

const (
	pickerFocusProviders modelPickerFocus = iota
	pickerFocusModels
	pickerFocusEffort
	pickerFocusSpeed
	pickerFocusPermissions
)

type modelPickerResult struct {
	ProviderID      domain.ProviderInstanceID
	Model           string
	Options         map[string]any
	RuntimeMode     domain.RuntimeMode
	ProviderChanged bool
}

type modelPickerAction struct {
	Result           *modelPickerResult
	Closed           bool
	RefreshRequested bool
}

type permissionModeSpec struct {
	mode        domain.RuntimeMode
	label       string
	shortLabel  string
	description string
	dangerous   bool
}

var permissionModeSpecs = []permissionModeSpec{
	{
		mode:        domain.RuntimeModeApprovalRequired,
		label:       "Supervised",
		shortLabel:  "Supervised",
		description: "Ask before commands and file changes.",
	},
	{
		mode:        domain.RuntimeModeAutoAcceptEdits,
		label:       "Auto-accept edits",
		shortLabel:  "Auto-edits",
		description: "Auto-approve edits, ask before other actions.",
	},
	{
		mode:        domain.RuntimeModeAuto,
		label:       "Auto",
		shortLabel:  "Auto",
		description: "Supported providers approve routine actions; others still ask.",
	},
	{
		mode:        domain.RuntimeModeFullAccess,
		label:       "Full access",
		shortLabel:  "Full",
		description: "Allow commands and edits without prompts.",
		dangerous:   true,
	},
}

type modelRowKind int

const (
	modelRowCatalog modelRowKind = iota
	modelRowLegacyToggle
	modelRowCustom
)

type modelListRow struct {
	kind        modelRowKind
	model       provider.ModelInfo
	label       string
	legacyCount int
}

type traitRowKind int

const (
	traitRowSelectChoice traitRowKind = iota
	traitRowBoolean
)

type traitListRow struct {
	kind          traitRowKind
	optionID      string
	optionLabel   string
	choiceID      string
	label         string
	description   string
	isDefault     bool
	isGroupHeader bool
}

type speedSegment struct {
	optionID  string
	isBool    bool
	boolVal   bool
	choiceID  string
	label     string
	isDefault bool
}

type pickerIndexedRect struct {
	idx  int
	rect paneRect
}

type pickerLayout struct {
	modalRect     paneRect
	refreshRect   paneRect
	providerRects []pickerIndexedRect
	modelListRect paneRect
	modelRects    []pickerIndexedRect
	traitListRect paneRect
	traitRects    []pickerIndexedRect
	speedRects    []pickerIndexedRect
	permRects     []pickerIndexedRect
	applyRect     paneRect
	cancelRect    paneRect
	lines         []string
	innerW        int
	outerW        int
	boxH          int
}

type modelPickerModel struct {
	theme Theme

	providers           []provider.ProbeResult
	initialProvider     domain.ProviderInstanceID
	initialSelection    domain.ModelSelection
	initialMode         domain.RuntimeMode
	activeRunInProgress bool
	discovering         bool

	focus        modelPickerFocus
	providerIdx  int
	modelCursor  int
	traitCursor  int
	permCursor   int
	searchQuery  string
	showLegacy   bool
	selectedMode domain.RuntimeMode
	statusNotice string

	optionValues      map[string]any
	userEditedOptions map[string]any
}

func newModelPickerModel(theme Theme) modelPickerModel {
	return modelPickerModel{
		theme:        theme,
		focus:        pickerFocusModels,
		selectedMode: domain.DefaultRuntimeMode,
	}
}

func cloneProbeResults(providers []provider.ProbeResult) []provider.ProbeResult {
	cloned := make([]provider.ProbeResult, len(providers))
	for i, p := range providers {
		cp := p
		if len(p.Models) > 0 {
			cp.Models = make([]provider.ModelInfo, len(p.Models))
			for j, mod := range p.Models {
				cp.Models[j] = provider.CloneModelInfo(mod)
			}
		}
		if len(p.Capabilities.RuntimePolicy.SupportedRuntimeModes) > 0 {
			cp.Capabilities.RuntimePolicy.SupportedRuntimeModes = append(
				[]domain.RuntimeMode(nil),
				p.Capabilities.RuntimePolicy.SupportedRuntimeModes...,
			)
		}
		if len(p.Capabilities.RuntimePolicy.SupportedInteractionModes) > 0 {
			cp.Capabilities.RuntimePolicy.SupportedInteractionModes = append(
				[]domain.InteractionMode(nil),
				p.Capabilities.RuntimePolicy.SupportedInteractionModes...,
			)
		}
		cloned[i] = cp
	}
	return cloned
}

func (m *modelPickerModel) Open(
	providers []provider.ProbeResult,
	activeProvider domain.ProviderInstanceID,
	activeSelection domain.ModelSelection,
	activeMode domain.RuntimeMode,
	initialFocus modelPickerFocus,
) {
	targetProvider := activeProvider
	if targetProvider == "" {
		targetProvider = activeSelection.InstanceID
	}

	m.providers = cloneProbeResults(providers)
	m.initialProvider = targetProvider
	m.initialSelection = domain.ModelSelection{
		InstanceID: targetProvider,
		Model:      strings.TrimSpace(activeSelection.Model),
		Options:    cloneOptionMap(activeSelection.Options),
	}
	if !domain.ValidRuntimeMode(activeMode) {
		activeMode = domain.DefaultRuntimeMode
	}
	m.initialMode = activeMode
	m.activeRunInProgress = false
	m.discovering = false
	m.searchQuery = ""
	m.showLegacy = false
	m.statusNotice = ""
	m.userEditedOptions = nil
	m.providerIdx = m.resolveInitialProviderIndex(targetProvider)

	if prov, ok := m.SelectedProvider(); ok {
		if m.initialSelection.Model != "" && prov.InstanceID == m.initialProvider {
			if canonical, found := resolveCatalogModelMatch(prov.Models, m.initialSelection.Model); found {
				m.initialSelection.Model = canonical.ID
				if canonical.IsLegacy {
					m.showLegacy = true
				}
			}
		}
	}

	m.selectInitialModelForProvider()
	m.syncOptionsForCurrentModel()
	m.reconcileRuntimeMode(activeMode)
	m.focus = m.resolveInitialFocus(initialFocus)
}

func (m *modelPickerModel) SetRuntimeState(activeRunInProgress, discovering bool) {
	m.activeRunInProgress = activeRunInProgress
	m.discovering = discovering
}

func (m *modelPickerModel) UpdateProviders(providers []provider.ProbeResult, discovering bool) {
	prevProvID := domain.ProviderInstanceID("")
	if prov, ok := m.SelectedProvider(); ok {
		prevProvID = prov.InstanceID
	}
	prevModelID := m.SelectedModel()
	prevFocus := m.focus

	m.providers = cloneProbeResults(providers)
	m.discovering = discovering
	if prevProvID != "" {
		m.providerIdx = m.resolveInitialProviderIndex(prevProvID)
	} else {
		m.providerIdx = m.resolveInitialProviderIndex(m.initialProvider)
	}

	if prov, ok := m.SelectedProvider(); ok && prevProvID == m.initialProvider && m.initialSelection.Model != "" {
		if canonical, found := resolveCatalogModelMatch(prov.Models, m.initialSelection.Model); found {
			m.initialSelection.Model = canonical.ID
		}
	}

	rows := m.visibleModelRows()
	matchedPrev := false
	if prevModelID != "" {
		for i, row := range rows {
			if (row.kind == modelRowCatalog || row.kind == modelRowCustom) && strings.EqualFold(row.model.ID, prevModelID) {
				m.modelCursor = i
				matchedPrev = true
				break
			}
		}
	}
	if !matchedPrev {
		if m.searchQuery != "" {
			m.modelCursor = clampInt(m.modelCursor, 0, max(len(rows)-1, 0))
		} else {
			m.selectInitialModelForProvider()
		}
	}

	m.syncOptionsForCurrentModel()
	m.reconcileRuntimeMode(m.selectedMode)
	m.focus = m.resolveInitialFocus(prevFocus)
}

func (m modelPickerModel) Focus() modelPickerFocus {
	return m.focus
}

func (m modelPickerModel) SelectedProvider() (provider.ProbeResult, bool) {
	if len(m.providers) == 0 {
		return provider.ProbeResult{}, false
	}
	idx := clampInt(m.providerIdx, 0, len(m.providers)-1)
	return m.providers[idx], true
}

func (m modelPickerModel) SelectedModel() string {
	rows := m.visibleModelRows()
	if len(rows) == 0 {
		return ""
	}
	row := rows[clampInt(m.modelCursor, 0, len(rows)-1)]
	switch row.kind {
	case modelRowCatalog, modelRowCustom:
		return row.model.ID
	default:
		if info, ok := m.fallbackModelInfo(); ok {
			return info.ID
		}
		return ""
	}
}

func (m modelPickerModel) SelectedRuntimeMode() domain.RuntimeMode {
	return m.selectedMode
}

func (m modelPickerModel) SelectedOptions() map[string]any {
	return cloneOptionMap(m.optionValues)
}

func (m modelPickerModel) activeRunBlocksSwitch() bool {
	if !m.activeRunInProgress {
		return false
	}
	prov, ok := m.SelectedProvider()
	if !ok {
		return false
	}
	return m.initialProvider != "" && prov.InstanceID != m.initialProvider
}

func (m modelPickerModel) Update(msg tea.KeyMsg) (modelPickerModel, modelPickerAction) {
	key := msg.String()
	m.statusNotice = ""

	switch key {
	case "ctrl+r":
		m.discovering = true
		return m, modelPickerAction{RefreshRequested: true}
	case "esc":
		if m.focus == pickerFocusModels && m.searchQuery != "" {
			m.searchQuery = ""
			m.onSearchChanged()
			return m, modelPickerAction{}
		}
		return m, modelPickerAction{Closed: true}
	case "tab":
		m = m.cycleFocus(1)
		return m, modelPickerAction{}
	case "shift+tab":
		m = m.cycleFocus(-1)
		return m, modelPickerAction{}
	}

	if key == "/" && m.focus != pickerFocusModels {
		m = m.commitFocusedTraitIfApplicable()
		m.focus = pickerFocusModels
		return m, modelPickerAction{}
	}

	switch m.focus {
	case pickerFocusProviders:
		return m.updateProviders(msg)
	case pickerFocusModels:
		return m.updateModels(msg)
	case pickerFocusEffort:
		return m.updateEffort(msg)
	case pickerFocusSpeed:
		return m.updateSpeed(msg)
	case pickerFocusPermissions:
		return m.updatePermissions(msg)
	default:
		return m, modelPickerAction{}
	}
}

func (m modelPickerModel) HandleMouse(msg tea.MouseMsg, screenW, screenH int) (modelPickerModel, modelPickerAction) {
	layout := m.computeLayout(screenW, screenH)

	if msg.Button == tea.MouseButtonWheelUp || msg.Button == tea.MouseButtonWheelDown {
		delta := 1
		if msg.Button == tea.MouseButtonWheelUp {
			delta = -1
		}
		if layout.modelListRect.contains(msg.X, msg.Y) {
			rows := m.visibleModelRows()
			if len(rows) > 0 {
				m.focus = pickerFocusModels
				m.modelCursor = clampInt(m.modelCursor+delta, 0, len(rows)-1)
				m.syncOptionsForCurrentModel()
			}
			return m, modelPickerAction{}
		}
		if layout.traitListRect.contains(msg.X, msg.Y) {
			rows := m.traitRows()
			if len(rows) > 0 {
				m.focus = pickerFocusEffort
				m.traitCursor = clampInt(m.traitCursor+delta, 0, len(rows)-1)
				if m.hasOnlySingleSelectTrait(rows) {
					m = m.applyTraitAtCursor(rows)
				}
			}
			return m, modelPickerAction{}
		}
		return m, modelPickerAction{}
	}

	if msg.Action != tea.MouseActionPress || msg.Button != tea.MouseButtonLeft {
		return m, modelPickerAction{}
	}

	m.statusNotice = ""

	if !layout.modalRect.contains(msg.X, msg.Y) {
		return m, modelPickerAction{Closed: true}
	}

	if layout.refreshRect.contains(msg.X, msg.Y) {
		m.discovering = true
		return m, modelPickerAction{RefreshRequested: true}
	}
	if layout.cancelRect.contains(msg.X, msg.Y) {
		return m, modelPickerAction{Closed: true}
	}
	if layout.applyRect.contains(msg.X, msg.Y) {
		m = m.commitFocusedTraitIfApplicable()
		return m.confirm()
	}

	for _, hit := range layout.providerRects {
		if hit.rect.contains(msg.X, msg.Y) {
			if hit.idx != m.providerIdx && hit.idx >= 0 && hit.idx < len(m.providers) {
				m.providerIdx = hit.idx
				m.onProviderSwitched()
			}
			m.focus = pickerFocusModels
			return m, modelPickerAction{}
		}
	}

	for _, hit := range layout.modelRects {
		if hit.rect.contains(msg.X, msg.Y) {
			rows := m.visibleModelRows()
			if hit.idx < 0 || hit.idx >= len(rows) {
				return m, modelPickerAction{}
			}
			row := rows[hit.idx]
			if row.kind == modelRowLegacyToggle {
				m.focus = pickerFocusModels
				m.modelCursor = hit.idx
				m.toggleLegacyRows()
				return m, modelPickerAction{}
			}
			if m.focus == pickerFocusModels && m.modelCursor == hit.idx {
				return m.confirm()
			}
			m.focus = pickerFocusModels
			m.modelCursor = hit.idx
			m.syncOptionsForCurrentModel()
			return m, modelPickerAction{}
		}
	}

	for _, hit := range layout.traitRects {
		if hit.rect.contains(msg.X, msg.Y) {
			rows := m.traitRows()
			if hit.idx < 0 || hit.idx >= len(rows) {
				return m, modelPickerAction{}
			}
			m.focus = pickerFocusEffort
			m.traitCursor = hit.idx
			m = m.applyTraitAtCursor(rows)
			return m, modelPickerAction{}
		}
	}

	for _, hit := range layout.speedRects {
		if hit.rect.contains(msg.X, msg.Y) {
			segs := m.speedSegments()
			if hit.idx < 0 || hit.idx >= len(segs) {
				return m, modelPickerAction{}
			}
			m.focus = pickerFocusSpeed
			m = m.applySpeedSegment(segs[hit.idx])
			return m, modelPickerAction{}
		}
	}

	for _, hit := range layout.permRects {
		if hit.rect.contains(msg.X, msg.Y) {
			if hit.idx < 0 || hit.idx >= len(permissionModeSpecs) {
				return m, modelPickerAction{}
			}
			m.focus = pickerFocusPermissions
			m.permCursor = hit.idx
			spec := permissionModeSpecs[hit.idx]
			if m.providerSupportsMode(spec.mode) {
				m.selectedMode = spec.mode
			} else {
				m.statusNotice = fmt.Sprintf("%s is not supported by %s", spec.label, m.selectedProviderName())
			}
			return m, modelPickerAction{}
		}
	}

	return m, modelPickerAction{}
}

func (m modelPickerModel) updateProviders(msg tea.KeyMsg) (modelPickerModel, modelPickerAction) {
	switch msg.String() {
	case "left", "h", "up", "k", "ctrl+p":
		if len(m.providers) > 1 && m.providerIdx > 0 {
			m.providerIdx--
			m.onProviderSwitched()
		}
	case "right", "l", "ctrl+n":
		if len(m.providers) > 1 && m.providerIdx < len(m.providers)-1 {
			m.providerIdx++
			m.onProviderSwitched()
		}
	case "down", "j", "enter":
		m.focus = pickerFocusModels
	}
	return m, modelPickerAction{}
}

func (m modelPickerModel) updateModels(msg tea.KeyMsg) (modelPickerModel, modelPickerAction) {
	rows := m.visibleModelRows()
	switch msg.String() {
	case "up", "ctrl+p":
		if len(rows) > 0 && m.modelCursor > 0 {
			m.modelCursor--
			m.syncOptionsForCurrentModel()
		}
		return m, modelPickerAction{}
	case "down", "ctrl+n":
		if len(rows) > 0 && m.modelCursor < len(rows)-1 {
			m.modelCursor++
			m.syncOptionsForCurrentModel()
		}
		return m, modelPickerAction{}
	case "left":
		if len(m.providers) > 1 {
			m.focus = pickerFocusProviders
		}
		return m, modelPickerAction{}
	case "right":
		if len(m.traitRows()) > 0 {
			m.focus = pickerFocusEffort
		} else if len(m.speedSegments()) > 0 {
			m.focus = pickerFocusSpeed
		} else {
			m.focus = pickerFocusPermissions
		}
		return m, modelPickerAction{}
	case "backspace":
		if m.searchQuery != "" {
			runes := []rune(m.searchQuery)
			m.searchQuery = string(runes[:len(runes)-1])
			m.onSearchChanged()
		}
		return m, modelPickerAction{}
	case "ctrl+u":
		if m.searchQuery != "" {
			m.searchQuery = ""
			m.onSearchChanged()
		}
		return m, modelPickerAction{}
	case "enter":
		if len(rows) > 0 {
			row := rows[clampInt(m.modelCursor, 0, len(rows)-1)]
			if row.kind == modelRowLegacyToggle {
				m.toggleLegacyRows()
				return m, modelPickerAction{}
			}
		}
		return m.confirm()
	case " ":
		if len(rows) > 0 {
			row := rows[clampInt(m.modelCursor, 0, len(rows)-1)]
			if row.kind == modelRowLegacyToggle {
				m.toggleLegacyRows()
				return m, modelPickerAction{}
			}
		}
		if m.searchQuery != "" {
			m.searchQuery += " "
			m.onSearchChanged()
		}
		return m, modelPickerAction{}
	}

	if msg.Type == tea.KeyRunes && !msg.Alt {
		text := filterPrintable(string(msg.Runes))
		if text == "" {
			return m, modelPickerAction{}
		}
		if text == "/" && m.searchQuery == "" {
			return m, modelPickerAction{}
		}
		m.searchQuery += text
		m.onSearchChanged()
	}
	return m, modelPickerAction{}
}

func (m modelPickerModel) updateEffort(msg tea.KeyMsg) (modelPickerModel, modelPickerAction) {
	rows := m.traitRows()
	if len(rows) == 0 {
		if msg.String() == "enter" {
			return m.confirm()
		}
		if msg.String() == "left" || msg.String() == "h" {
			m.focus = pickerFocusModels
		}
		return m, modelPickerAction{}
	}

	singleSelectOnly := m.hasOnlySingleSelectTrait(rows)

	switch msg.String() {
	case "up", "k", "ctrl+p":
		if m.traitCursor > 0 {
			m.traitCursor--
			if singleSelectOnly {
				m = m.applyTraitAtCursor(rows)
			}
		}
	case "down", "j", "ctrl+n":
		if m.traitCursor < len(rows)-1 {
			m.traitCursor++
			if singleSelectOnly {
				m = m.applyTraitAtCursor(rows)
			}
		}
	case " ":
		m = m.applyTraitAtCursor(rows)
	case "left", "h":
		m = m.commitFocusedTraitIfApplicable()
		m.focus = pickerFocusModels
	case "right", "l":
		m = m.commitFocusedTraitIfApplicable()
		if len(m.speedSegments()) > 0 {
			m.focus = pickerFocusSpeed
		} else {
			m.focus = pickerFocusPermissions
		}
	case "enter":
		m = m.commitFocusedTraitIfApplicable()
		return m.confirm()
	}
	return m, modelPickerAction{}
}

func (m modelPickerModel) updateSpeed(msg tea.KeyMsg) (modelPickerModel, modelPickerAction) {
	segs := m.speedSegments()
	if len(segs) == 0 {
		if msg.String() == "enter" {
			return m.confirm()
		}
		return m, modelPickerAction{}
	}

	curIdx := m.activeSpeedIndex(segs)
	switch msg.String() {
	case "left", "h":
		if curIdx > 0 {
			m = m.applySpeedSegment(segs[curIdx-1])
		}
	case "right", "l":
		if curIdx < len(segs)-1 {
			m = m.applySpeedSegment(segs[curIdx+1])
		}
	case " ":
		nextIdx := (curIdx + 1) % len(segs)
		m = m.applySpeedSegment(segs[nextIdx])
	case "up", "k":
		if len(m.traitRows()) > 0 {
			m.focus = pickerFocusEffort
		} else {
			m.focus = pickerFocusModels
		}
	case "down", "j":
		m.focus = pickerFocusPermissions
	case "enter":
		return m.confirm()
	}
	return m, modelPickerAction{}
}

func (m modelPickerModel) updatePermissions(msg tea.KeyMsg) (modelPickerModel, modelPickerAction) {
	switch msg.String() {
	case "left", "h":
		if m.permCursor > 0 {
			m.permCursor--
			m.applyFocusedPermissionIfSupported()
		}
	case "right", "l":
		if m.permCursor < len(permissionModeSpecs)-1 {
			m.permCursor++
			m.applyFocusedPermissionIfSupported()
		}
	case " ":
		m.permCursor = (m.permCursor + 1) % len(permissionModeSpecs)
		m.applyFocusedPermissionIfSupported()
	case "up", "k":
		m.snapPermCursorToSelected()
		if len(m.speedSegments()) > 0 {
			m.focus = pickerFocusSpeed
		} else if len(m.traitRows()) > 0 {
			m.focus = pickerFocusEffort
		} else {
			m.focus = pickerFocusModels
		}
	case "enter":
		spec := permissionModeSpecs[clampInt(m.permCursor, 0, len(permissionModeSpecs)-1)]
		if !m.providerSupportsMode(spec.mode) {
			provName := m.selectedProviderName()
			m.statusNotice = fmt.Sprintf("%s is not supported by %s", spec.label, provName)
			return m, modelPickerAction{}
		}
		m.selectedMode = spec.mode
		return m.confirm()
	}
	return m, modelPickerAction{}
}

func (m modelPickerModel) confirm() (modelPickerModel, modelPickerAction) {
	prov, ok := m.SelectedProvider()
	if !ok {
		m.statusNotice = "No provider available"
		return m, modelPickerAction{}
	}

	if m.activeRunBlocksSwitch() {
		m.statusNotice = "Cannot switch provider while a run is active (stop run first)"
		return m, modelPickerAction{}
	}

	modelID := strings.TrimSpace(m.SelectedModel())
	if modelID == "" {
		m.statusNotice = "Select a model or enter a custom model slug"
		return m, modelPickerAction{}
	}

	mode := m.selectedMode
	if m.focus == pickerFocusPermissions {
		spec := permissionModeSpecs[clampInt(m.permCursor, 0, len(permissionModeSpecs)-1)]
		mode = spec.mode
	}
	if !prov.Capabilities.SupportsRuntimeMode(mode) {
		spec := permissionSpecForMode(mode)
		m.statusNotice = fmt.Sprintf("%s is not supported by %s", spec.label, m.selectedProviderName())
		return m, modelPickerAction{}
	}

	res := &modelPickerResult{
		ProviderID:      prov.InstanceID,
		Model:           modelID,
		Options:         m.buildResultOptions(),
		RuntimeMode:     mode,
		ProviderChanged: prov.InstanceID != m.initialProvider,
	}
	return m, modelPickerAction{Result: res, Closed: true}
}

func (m *modelPickerModel) onProviderSwitched() {
	m.searchQuery = ""
	m.showLegacy = false
	m.userEditedOptions = nil
	m.selectInitialModelForProvider()
	m.syncOptionsForCurrentModel()
	m.reconcileRuntimeMode(m.selectedMode)
}

func (m *modelPickerModel) onSearchChanged() {
	m.modelCursor = 0
	m.syncOptionsForCurrentModel()
}

func (m *modelPickerModel) toggleLegacyRows() {
	if !m.showLegacy {
		firstLegacyIdx := m.currentModelCount()
		m.showLegacy = true
		rows := m.visibleModelRows()
		m.modelCursor = clampInt(firstLegacyIdx, 0, max(len(rows)-1, 0))
		m.syncOptionsForCurrentModel()
		return
	}
	m.showLegacy = false
	rows := m.visibleModelRows()
	m.modelCursor = clampInt(m.currentModelCount(), 0, max(len(rows)-1, 0))
	m.syncOptionsForCurrentModel()
}

func (m modelPickerModel) cycleFocus(delta int) modelPickerModel {
	if m.focus == pickerFocusEffort {
		m = m.commitFocusedTraitIfApplicable()
	}
	if m.focus == pickerFocusPermissions {
		m.snapPermCursorToSelected()
	}

	sections := m.activeSections()
	if len(sections) == 0 {
		m.focus = pickerFocusModels
		return m
	}

	curPos := 0
	for i, s := range sections {
		if s == m.focus {
			curPos = i
			break
		}
	}
	nextPos := (curPos + delta + len(sections)) % len(sections)
	m.focus = sections[nextPos]
	if m.focus == pickerFocusPermissions {
		m.snapPermCursorToSelected()
	}
	return m
}

func (m modelPickerModel) activeSections() []modelPickerFocus {
	sections := make([]modelPickerFocus, 0, 5)
	if len(m.providers) > 1 {
		sections = append(sections, pickerFocusProviders)
	}
	sections = append(sections, pickerFocusModels)
	if len(m.traitRows()) > 0 {
		sections = append(sections, pickerFocusEffort)
	}
	if len(m.speedSegments()) > 0 {
		sections = append(sections, pickerFocusSpeed)
	}
	sections = append(sections, pickerFocusPermissions)
	return sections
}

func (m modelPickerModel) resolveInitialFocus(requested modelPickerFocus) modelPickerFocus {
	if requested == pickerFocusProviders && len(m.providers) > 0 {
		return pickerFocusProviders
	}
	for _, s := range m.activeSections() {
		if s == requested {
			return requested
		}
	}
	return pickerFocusModels
}

func (m modelPickerModel) resolveInitialProviderIndex(target domain.ProviderInstanceID) int {
	if len(m.providers) == 0 {
		return 0
	}
	if target != "" {
		for i, p := range m.providers {
			if p.InstanceID == target {
				return i
			}
		}
	}
	for i, p := range m.providers {
		if p.Available {
			return i
		}
	}
	return 0
}

func (m modelPickerModel) catalogModelsForSelectedProvider() []provider.ModelInfo {
	prov, ok := m.SelectedProvider()
	if !ok {
		return nil
	}

	models := make([]provider.ModelInfo, 0, len(prov.Models)+2)
	seen := make(map[string]struct{}, len(prov.Models)+2)
	for _, mod := range prov.Models {
		id := strings.TrimSpace(mod.ID)
		if id == "" {
			continue
		}
		key := strings.ToLower(id)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		entry := mod
		if strings.TrimSpace(entry.DisplayName) == "" {
			entry.DisplayName = id
		}
		models = append(models, entry)
	}

	if len(models) == 0 {
		if def := strings.TrimSpace(prov.DefaultModel); def != "" {
			seen[strings.ToLower(def)] = struct{}{}
			models = append(models, provider.ModelInfo{
				ID:          def,
				DisplayName: def,
				IsDefault:   true,
			})
		}
	}

	if prov.InstanceID == m.initialProvider && m.initialSelection.Model != "" {
		initKey := strings.ToLower(m.initialSelection.Model)
		if _, exists := seen[initKey]; !exists {
			models = append([]provider.ModelInfo{{
				ID:          m.initialSelection.Model,
				DisplayName: m.initialSelection.Model,
				IsCustom:    true,
			}}, models...)
		}
	}

	return models
}

func (m modelPickerModel) currentModelCount() int {
	count := 0
	for _, mod := range m.catalogModelsForSelectedProvider() {
		if !mod.IsLegacy {
			count++
		}
	}
	return count
}

func (m modelPickerModel) visibleModelRows() []modelListRow {
	catalog := m.catalogModelsForSelectedProvider()
	query := strings.TrimSpace(m.searchQuery)

	if query == "" {
		current := make([]provider.ModelInfo, 0, len(catalog))
		legacy := make([]provider.ModelInfo, 0, len(catalog))
		for _, mod := range catalog {
			if mod.IsLegacy {
				legacy = append(legacy, mod)
			} else {
				current = append(current, mod)
			}
		}

		rows := make([]modelListRow, 0, len(catalog)+1)
		for _, mod := range current {
			rows = append(rows, modelListRow{kind: modelRowCatalog, model: mod})
		}
		if len(legacy) > 0 {
			if m.showLegacy {
				for _, mod := range legacy {
					rows = append(rows, modelListRow{kind: modelRowCatalog, model: mod})
				}
				rows = append(rows, modelListRow{
					kind:        modelRowLegacyToggle,
					label:       fmt.Sprintf("Hide legacy (%d)", len(legacy)),
					legacyCount: len(legacy),
				})
			} else {
				rows = append(rows, modelListRow{
					kind:        modelRowLegacyToggle,
					label:       fmt.Sprintf("Show more (%d legacy)", len(legacy)),
					legacyCount: len(legacy),
				})
			}
		}
		return rows
	}

	type scoredModel struct {
		model provider.ModelInfo
		score int
		idx   int
	}
	matches := make([]scoredModel, 0, len(catalog))
	exactMatch := false

	for i, mod := range catalog {
		if modelMatchesExactly(mod, query) {
			exactMatch = true
		}
		if score, ok := scoreModelMatch(mod, query); ok {
			matches = append(matches, scoredModel{model: mod, score: score, idx: i})
		}
	}

	sort.Slice(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		return matches[i].idx < matches[j].idx
	})

	rows := make([]modelListRow, 0, len(matches)+1)
	for _, match := range matches {
		rows = append(rows, modelListRow{kind: modelRowCatalog, model: match.model})
	}
	if !exactMatch {
		rows = append(rows, modelListRow{
			kind: modelRowCustom,
			model: provider.ModelInfo{
				ID:          query,
				DisplayName: query,
				IsCustom:    true,
			},
			label: fmt.Sprintf("Use custom model: %s", query),
		})
	}
	return rows
}

func (m *modelPickerModel) selectInitialModelForProvider() {
	rows := m.visibleModelRows()
	m.modelCursor = 0
	if len(rows) == 0 {
		return
	}

	prov, ok := m.SelectedProvider()
	if !ok {
		return
	}

	if prov.InstanceID == m.initialProvider && m.initialSelection.Model != "" {
		for i, row := range rows {
			if row.kind == modelRowCatalog && strings.EqualFold(row.model.ID, m.initialSelection.Model) {
				m.modelCursor = i
				return
			}
		}
	}

	if def := strings.TrimSpace(prov.DefaultModel); def != "" {
		for i, row := range rows {
			if row.kind == modelRowCatalog && strings.EqualFold(row.model.ID, def) {
				m.modelCursor = i
				return
			}
		}
	}

	for i, row := range rows {
		if row.kind == modelRowCatalog && row.model.IsDefault {
			m.modelCursor = i
			return
		}
	}
}

func (m modelPickerModel) selectedModelInfo() (provider.ModelInfo, bool) {
	rows := m.visibleModelRows()
	if len(rows) == 0 {
		return provider.ModelInfo{}, false
	}
	row := rows[clampInt(m.modelCursor, 0, len(rows)-1)]
	if row.kind == modelRowCatalog || row.kind == modelRowCustom {
		return row.model, true
	}
	return m.fallbackModelInfo()
}

func (m modelPickerModel) fallbackModelInfo() (provider.ModelInfo, bool) {
	catalog := m.catalogModelsForSelectedProvider()
	if len(catalog) == 0 {
		return provider.ModelInfo{}, false
	}
	prov, ok := m.SelectedProvider()
	if ok && prov.DefaultModel != "" {
		for _, mod := range catalog {
			if strings.EqualFold(mod.ID, prov.DefaultModel) {
				return mod, true
			}
		}
	}
	return catalog[0], true
}

func (m modelPickerModel) traitDescriptors() []provider.ModelOptionDescriptor {
	mod, ok := m.selectedModelInfo()
	if !ok || len(mod.Options) == 0 {
		return nil
	}
	reasoning := make([]provider.ModelOptionDescriptor, 0, len(mod.Options))
	other := make([]provider.ModelOptionDescriptor, 0, len(mod.Options))
	for _, opt := range mod.Options {
		if isSpeedOption(opt) {
			continue
		}
		if opt.Kind == provider.ModelOptionSelect && len(opt.Choices) == 0 {
			continue
		}
		if isReasoningOption(opt) {
			reasoning = append(reasoning, opt)
		} else {
			other = append(other, opt)
		}
	}
	return append(reasoning, other...)
}

func (m modelPickerModel) traitRows() []traitListRow {
	descs := m.traitDescriptors()
	if len(descs) == 0 {
		return nil
	}
	rows := make([]traitListRow, 0, len(descs)*4)
	for _, opt := range descs {
		optLabel := strings.TrimSpace(opt.Label)
		if optLabel == "" {
			optLabel = opt.ID
		}
		switch opt.Kind {
		case provider.ModelOptionSelect:
			for i, ch := range opt.Choices {
				label := strings.TrimSpace(ch.Label)
				if label == "" {
					label = ch.ID
				}
				rows = append(rows, traitListRow{
					kind:          traitRowSelectChoice,
					optionID:      opt.ID,
					optionLabel:   optLabel,
					choiceID:      ch.ID,
					label:         label,
					description:   ch.Description,
					isDefault:     ch.IsDefault,
					isGroupHeader: i == 0,
				})
			}
		case provider.ModelOptionBoolean:
			rows = append(rows, traitListRow{
				kind:          traitRowBoolean,
				optionID:      opt.ID,
				optionLabel:   optLabel,
				label:         optLabel,
				isDefault:     opt.DefaultBool,
				isGroupHeader: true,
			})
		}
	}
	return rows
}

func (m modelPickerModel) hasOnlySingleSelectTrait(rows []traitListRow) bool {
	if len(rows) == 0 {
		return false
	}
	firstID := rows[0].optionID
	for _, r := range rows {
		if r.kind != traitRowSelectChoice || r.optionID != firstID {
			return false
		}
	}
	return true
}

func (m modelPickerModel) speedOption() *provider.ModelOptionDescriptor {
	mod, ok := m.selectedModelInfo()
	if !ok {
		return nil
	}
	for i := range mod.Options {
		if isSpeedOption(mod.Options[i]) {
			cp := mod.Options[i]
			return &cp
		}
	}
	return nil
}

func (m modelPickerModel) speedSegments() []speedSegment {
	opt := m.speedOption()
	if opt == nil {
		return nil
	}
	if opt.Kind == provider.ModelOptionBoolean {
		return []speedSegment{
			{
				optionID:  opt.ID,
				isBool:    true,
				boolVal:   false,
				label:     "Standard",
				isDefault: !opt.DefaultBool,
			},
			{
				optionID:  opt.ID,
				isBool:    true,
				boolVal:   true,
				label:     "⚡ Fast",
				isDefault: opt.DefaultBool,
			},
		}
	}
	if opt.Kind == provider.ModelOptionSelect && len(opt.Choices) > 0 {
		segs := make([]speedSegment, 0, len(opt.Choices))
		for _, ch := range opt.Choices {
			segs = append(segs, speedSegment{
				optionID:  opt.ID,
				isBool:    false,
				choiceID:  ch.ID,
				label:     formatSpeedChoiceLabel(ch),
				isDefault: ch.IsDefault,
			})
		}
		return segs
	}
	return nil
}

func (m modelPickerModel) activeSpeedIndex(segs []speedSegment) int {
	if len(segs) == 0 {
		return 0
	}
	val, hasVal := m.optionValues[segs[0].optionID]
	if hasVal {
		for i, seg := range segs {
			if seg.isBool {
				if b, ok := val.(bool); ok && b == seg.boolVal {
					return i
				}
			} else {
				if s, ok := val.(string); ok && strings.EqualFold(s, seg.choiceID) {
					return i
				}
			}
		}
	}
	for i, seg := range segs {
		if seg.isDefault {
			return i
		}
	}
	return 0
}

func (m *modelPickerModel) syncOptionsForCurrentModel() {
	mod, ok := m.selectedModelInfo()
	if !ok {
		m.optionValues = nil
		m.traitCursor = 0
		return
	}

	prov, hasProv := m.SelectedProvider()
	isInitialModel := hasProv &&
		prov.InstanceID == m.initialProvider &&
		strings.EqualFold(mod.ID, m.initialSelection.Model)

	next := make(map[string]any, len(mod.Options))
	for _, opt := range mod.Options {
		switch opt.Kind {
		case provider.ModelOptionSelect:
			if len(opt.Choices) == 0 {
				continue
			}
			chosen := defaultChoiceID(opt.Choices)
			if isInitialModel {
				if v, ok := lookupOptionString(m.initialSelection.Options, opt); ok && hasChoice(opt.Choices, v) {
					chosen = canonicalChoiceID(opt.Choices, v)
				}
			}
			if v, ok := lookupOptionString(m.userEditedOptions, opt); ok && hasChoice(opt.Choices, v) {
				chosen = canonicalChoiceID(opt.Choices, v)
			}
			next[opt.ID] = chosen
		case provider.ModelOptionBoolean:
			chosen := opt.DefaultBool
			if isInitialModel {
				if v, ok := m.initialSelection.Options[opt.ID].(bool); ok {
					chosen = v
				}
			}
			if v, ok := m.userEditedOptions[opt.ID].(bool); ok {
				chosen = v
			}
			next[opt.ID] = chosen
		}
	}
	m.optionValues = next

	rows := m.traitRows()
	if len(rows) == 0 {
		m.traitCursor = 0
		return
	}
	m.traitCursor = 0
	for i, row := range rows {
		if row.kind == traitRowSelectChoice {
			if cur, ok := m.optionValues[row.optionID].(string); ok && strings.EqualFold(cur, row.choiceID) {
				m.traitCursor = i
				return
			}
		}
	}
}

func (m modelPickerModel) applyTraitAtCursor(rows []traitListRow) modelPickerModel {
	if len(rows) == 0 {
		return m
	}
	row := rows[clampInt(m.traitCursor, 0, len(rows)-1)]
	nextOpts := cloneOptionMap(m.optionValues)
	if nextOpts == nil {
		nextOpts = make(map[string]any, 2)
	}
	nextEdited := cloneOptionMap(m.userEditedOptions)
	if nextEdited == nil {
		nextEdited = make(map[string]any, 2)
	}

	switch row.kind {
	case traitRowSelectChoice:
		nextOpts[row.optionID] = row.choiceID
		nextEdited[row.optionID] = row.choiceID
	case traitRowBoolean:
		cur, _ := nextOpts[row.optionID].(bool)
		nextOpts[row.optionID] = !cur
		nextEdited[row.optionID] = !cur
	}
	m.optionValues = nextOpts
	m.userEditedOptions = nextEdited
	return m
}

func (m modelPickerModel) commitFocusedTraitIfApplicable() modelPickerModel {
	if m.focus != pickerFocusEffort {
		return m
	}
	rows := m.traitRows()
	if len(rows) == 0 {
		return m
	}
	row := rows[clampInt(m.traitCursor, 0, len(rows)-1)]
	if row.kind != traitRowSelectChoice {
		return m
	}
	return m.applyTraitAtCursor(rows)
}

func (m modelPickerModel) applySpeedSegment(seg speedSegment) modelPickerModel {
	nextOpts := cloneOptionMap(m.optionValues)
	if nextOpts == nil {
		nextOpts = make(map[string]any, 2)
	}
	nextEdited := cloneOptionMap(m.userEditedOptions)
	if nextEdited == nil {
		nextEdited = make(map[string]any, 2)
	}

	if seg.isBool {
		nextOpts[seg.optionID] = seg.boolVal
		nextEdited[seg.optionID] = seg.boolVal
	} else {
		nextOpts[seg.optionID] = seg.choiceID
		nextEdited[seg.optionID] = seg.choiceID
	}
	m.optionValues = nextOpts
	m.userEditedOptions = nextEdited
	return m
}

func resolveCatalogModelMatch(models []provider.ModelInfo, slug string) (provider.ModelInfo, bool) {
	trimmed := strings.TrimSpace(slug)
	if trimmed == "" {
		return provider.ModelInfo{}, false
	}
	for _, mod := range models {
		if strings.EqualFold(strings.TrimSpace(mod.ID), trimmed) {
			return mod, true
		}
	}
	for _, mod := range models {
		for _, alias := range mod.Aliases {
			if strings.EqualFold(strings.TrimSpace(alias), trimmed) {
				return mod, true
			}
		}
	}
	return provider.ModelInfo{}, false
}

func (m modelPickerModel) buildResultOptions() map[string]any {
	mod, ok := m.selectedModelInfo()
	if !ok {
		return nil
	}
	if len(mod.Options) == 0 {
		if prov, hasProv := m.SelectedProvider(); hasProv &&
			prov.InstanceID == m.initialProvider &&
			strings.EqualFold(mod.ID, m.initialSelection.Model) {
			return cloneOptionMap(m.initialSelection.Options)
		}
		return nil
	}
	out := make(map[string]any, len(mod.Options))
	for _, opt := range mod.Options {
		val, exists := m.optionValues[opt.ID]
		if !exists {
			continue
		}
		out[opt.ID] = val
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (m modelPickerModel) providerSupportsMode(mode domain.RuntimeMode) bool {
	prov, ok := m.SelectedProvider()
	if !ok {
		return mode == domain.RuntimeModeApprovalRequired
	}
	return prov.Capabilities.SupportsRuntimeMode(mode)
}

func (m *modelPickerModel) reconcileRuntimeMode(preferred domain.RuntimeMode) {
	if domain.ValidRuntimeMode(preferred) && m.providerSupportsMode(preferred) {
		m.selectedMode = preferred
		m.snapPermCursorToSelected()
		return
	}
	if m.providerSupportsMode(domain.RuntimeModeApprovalRequired) {
		m.selectedMode = domain.RuntimeModeApprovalRequired
		m.snapPermCursorToSelected()
		return
	}
	for _, spec := range permissionModeSpecs {
		if m.providerSupportsMode(spec.mode) {
			m.selectedMode = spec.mode
			m.snapPermCursorToSelected()
			return
		}
	}
	m.selectedMode = domain.DefaultRuntimeMode
	m.snapPermCursorToSelected()
}

func (m *modelPickerModel) applyFocusedPermissionIfSupported() {
	spec := permissionModeSpecs[clampInt(m.permCursor, 0, len(permissionModeSpecs)-1)]
	if m.providerSupportsMode(spec.mode) {
		m.selectedMode = spec.mode
	}
}

func (m *modelPickerModel) snapPermCursorToSelected() {
	for i, spec := range permissionModeSpecs {
		if spec.mode == m.selectedMode {
			m.permCursor = i
			return
		}
	}
	m.permCursor = 0
}

func (m modelPickerModel) selectedProviderName() string {
	prov, ok := m.SelectedProvider()
	if !ok {
		return "provider"
	}
	if strings.TrimSpace(prov.DisplayName) != "" {
		return prov.DisplayName
	}
	return string(prov.InstanceID)
}

func (m modelPickerModel) View(maxWidth, maxHeight int) string {
	layout := m.computeLayout(maxWidth, maxHeight)
	normalized := make([]string, len(layout.lines))
	for i, line := range layout.lines {
		normalized[i] = padRightVisual(truncateString(line, layout.innerW), layout.innerW)
	}

	boxStyle := m.theme.ModalBox.Padding(0, 1)
	rendered := boxStyle.Render(strings.Join(normalized, "\n"))
	rendered = clipLinesToWidth(rendered, maxWidth)

	lines := strings.Split(rendered, "\n")
	if maxHeight > 0 && len(lines) > maxHeight {
		lines = lines[:maxHeight]
		rendered = strings.Join(lines, "\n")
	}
	return rendered
}

func (m modelPickerModel) computeLayout(maxWidth, maxHeight int) pickerLayout {
	if maxWidth <= 0 {
		maxWidth = 100
	}
	if maxHeight <= 0 {
		maxHeight = 28
	}

	outerW := min(maxWidth, 104)
	if maxWidth >= 90 {
		outerW = min(maxWidth-2, 104)
	}
	innerW := max(outerW-4, 16)
	outerW = innerW + 4

	maxBoxH := min(maxHeight, 30)
	innerH := max(maxBoxH-2, 6)

	divider := m.theme.Subtle.Render(strings.Repeat("─", innerW))
	headerLine, refreshSpan := m.renderHeader(innerW)
	provLine, provSpans := m.renderProviderTabs(innerW)
	speedLine, speedSpans, hasSpeed := m.renderSpeedBar(innerW)
	compactPerms := innerW < 78
	permLine, permSpans := m.renderPermissionsBar(innerW, compactPerms)
	previewLine := m.renderStatusPreview(innerW)
	footerLine, applySpan, cancelSpan := m.renderActionFooter(innerW)

	overhead := 8
	if hasSpeed {
		overhead++
	}
	bodyH := min(max(innerH-overhead, 4), 12)

	hasTraits := len(m.traitRows()) > 0
	twoCol := hasTraits && innerW >= 56
	showTraitsOnly := !twoCol && hasTraits && m.focus == pickerFocusEffort

	var (
		bodyLines      []string
		modelRowIdxMap []int
		traitRowIdxMap []int
		modelColX      int
		modelColW      int
		traitColX      int
		traitColW      int
	)

	switch {
	case twoCol:
		traitColW = clampInt(innerW*38/100, 22, 34)
		modelColW = max(innerW-traitColW-3, 24)
		modelColX = 0
		traitColX = modelColW + 3

		modelLines, mMap := m.renderModelsColumn(modelColW, bodyH)
		traitLines, tMap := m.renderTraitsColumn(traitColW, bodyH)
		modelRowIdxMap = mMap
		traitRowIdxMap = tMap

		sep := m.theme.Subtle.Render(" │ ")
		bodyLines = make([]string, bodyH)
		for i := 0; i < bodyH; i++ {
			left := padRightVisual(truncateString(modelLines[i], modelColW), modelColW)
			right := padRightVisual(truncateString(traitLines[i], traitColW), traitColW)
			bodyLines[i] = left + sep + right
		}

	case showTraitsOnly:
		traitColX = 0
		traitColW = innerW
		bodyLines, traitRowIdxMap = m.renderTraitsColumn(innerW, bodyH)

	default:
		modelColX = 0
		modelColW = innerW
		bodyLines, modelRowIdxMap = m.renderModelsColumn(innerW, bodyH)
	}

	contentLines := make([]string, 0, innerH)
	contentLines = append(contentLines, headerLine, provLine, divider)
	bodyStartRow := len(contentLines)
	contentLines = append(contentLines, bodyLines...)
	contentLines = append(contentLines, divider)
	speedRow := -1
	if hasSpeed {
		speedRow = len(contentLines)
		contentLines = append(contentLines, speedLine)
	}
	permRow := len(contentLines)
	contentLines = append(contentLines, permLine, previewLine, divider)
	footerRow := len(contentLines)
	contentLines = append(contentLines, footerLine)

	if len(contentLines) > innerH {
		contentLines = contentLines[:innerH]
	}

	boxH := min(len(contentLines)+2, maxHeight)
	modalX := max((maxWidth-outerW)/2, 0)
	modalY := max((maxHeight-boxH)/2, 0)
	contentX := modalX + 2
	contentY := modalY + 1

	layout := pickerLayout{
		modalRect: paneRect{x: modalX, y: modalY, w: outerW, h: boxH},
		lines:     contentLines,
		innerW:    innerW,
		outerW:    outerW,
		boxH:      boxH,
	}

	if refreshSpan.w > 0 && 0 < len(contentLines) {
		layout.refreshRect = paneRect{x: contentX + refreshSpan.x, y: contentY, w: refreshSpan.w, h: 1}
	}

	if 1 < len(contentLines) {
		for _, sp := range provSpans {
			layout.providerRects = append(layout.providerRects, pickerIndexedRect{
				idx:  sp.idx,
				rect: paneRect{x: contentX + sp.rect.x, y: contentY + 1, w: sp.rect.w, h: 1},
			})
		}
	}

	listH := max(bodyH-1, 0)
	if modelColW > 0 && listH > 0 {
		layout.modelListRect = paneRect{x: contentX + modelColX, y: contentY + bodyStartRow + 1, w: modelColW, h: listH}
		for relY, rowIdx := range modelRowIdxMap {
			if rowIdx >= 0 && bodyStartRow+relY < len(contentLines) {
				layout.modelRects = append(layout.modelRects, pickerIndexedRect{
					idx:  rowIdx,
					rect: paneRect{x: contentX + modelColX, y: contentY + bodyStartRow + relY, w: modelColW, h: 1},
				})
			}
		}
	}
	if traitColW > 0 && listH > 0 {
		layout.traitListRect = paneRect{x: contentX + traitColX, y: contentY + bodyStartRow + 1, w: traitColW, h: listH}
		for relY, rowIdx := range traitRowIdxMap {
			if rowIdx >= 0 && bodyStartRow+relY < len(contentLines) {
				layout.traitRects = append(layout.traitRects, pickerIndexedRect{
					idx:  rowIdx,
					rect: paneRect{x: contentX + traitColX, y: contentY + bodyStartRow + relY, w: traitColW, h: 1},
				})
			}
		}
	}

	if speedRow >= 0 && speedRow < len(contentLines) {
		for _, sp := range speedSpans {
			layout.speedRects = append(layout.speedRects, pickerIndexedRect{
				idx:  sp.idx,
				rect: paneRect{x: contentX + sp.rect.x, y: contentY + speedRow, w: sp.rect.w, h: 1},
			})
		}
	}

	if permRow < len(contentLines) {
		for _, sp := range permSpans {
			layout.permRects = append(layout.permRects, pickerIndexedRect{
				idx:  sp.idx,
				rect: paneRect{x: contentX + sp.rect.x, y: contentY + permRow, w: sp.rect.w, h: 1},
			})
		}
	}

	if footerRow < len(contentLines) {
		if applySpan.w > 0 {
			layout.applyRect = paneRect{x: contentX + applySpan.x, y: contentY + footerRow, w: applySpan.w, h: 1}
		}
		if cancelSpan.w > 0 {
			layout.cancelRect = paneRect{x: contentX + cancelSpan.x, y: contentY + footerRow, w: cancelSpan.w, h: 1}
		}
	}

	return layout
}

func (m modelPickerModel) renderHeader(width int) (string, paneRect) {
	title := m.theme.ModalTitle.Render("MODEL & PROVIDER")
	rightText := "Ctrl+R refresh"
	if m.discovering {
		rightText = "Discovering…"
	}
	right := m.theme.Subtle.Render(rightText)
	rw := visualWidth(right)
	if visualWidth(title)+2+rw > width {
		return truncateString(title, width), paneRect{}
	}
	return alignLeftRight(title, right, width), paneRect{x: width - rw, y: 0, w: rw, h: 1}
}

func (m modelPickerModel) renderProviderTabs(width int) (string, []pickerIndexedRect) {
	label := m.renderSectionLabel("Providers", m.focus == pickerFocusProviders)
	if len(m.providers) == 0 {
		return truncateString(label+" "+m.theme.Muted.Render("(none)"), width), nil
	}

	activeIdx := clampInt(m.providerIdx, 0, len(m.providers)-1)
	renderedChips := make([]string, len(m.providers))
	chipWidths := make([]int, len(m.providers))
	for i, p := range m.providers {
		name := strings.TrimSpace(p.DisplayName)
		if name == "" {
			name = string(p.InstanceID)
		}
		dot := "●"
		if !p.Available {
			dot = "○"
		}
		text := fmt.Sprintf("%s %s", dot, name)
		if !p.Available {
			text += " (off)"
		}
		switch {
		case i == activeIdx && m.focus == pickerFocusProviders:
			renderedChips[i] = m.theme.OptionActive.Render(text)
		case i == activeIdx:
			renderedChips[i] = m.theme.ComposerPillActive.Render(text)
		case !p.Available:
			renderedChips[i] = m.theme.ComposerPillInactive.Render(text)
		default:
			renderedChips[i] = m.theme.ComposerPill.Render(text)
		}
		chipWidths[i] = visualWidth(renderedChips[i])
	}

	prefix := label + " "
	prefixW := visualWidth(prefix)
	availW := max(width-prefixW, 4)

	startIdx := 0
	endIdx := len(m.providers)
	totalW := 0
	for i, w := range chipWidths {
		if i > 0 {
			totalW++
		}
		totalW += w
	}

	if totalW > availW {
		budget := max(availW-4, 4)
		startIdx = activeIdx
		endIdx = activeIdx + 1
		used := chipWidths[activeIdx]
		for {
			expanded := false
			if startIdx > 0 && used+1+chipWidths[startIdx-1] <= budget {
				startIdx--
				used += 1 + chipWidths[startIdx]
				expanded = true
			}
			if endIdx < len(m.providers) && used+1+chipWidths[endIdx] <= budget {
				used += 1 + chipWidths[endIdx]
				endIdx++
				expanded = true
			}
			if !expanded {
				break
			}
		}
	}

	var b strings.Builder
	b.WriteString(prefix)
	curX := prefixW
	if startIdx > 0 {
		ind := m.theme.Subtle.Render("‹ ")
		b.WriteString(ind)
		curX += visualWidth(ind)
	}

	spans := make([]pickerIndexedRect, 0, endIdx-startIdx)
	for i := startIdx; i < endIdx; i++ {
		if i > startIdx {
			b.WriteByte(' ')
			curX++
		}
		w := chipWidths[i]
		b.WriteString(renderedChips[i])
		if curX < width {
			spans = append(spans, pickerIndexedRect{
				idx:  i,
				rect: paneRect{x: curX, y: 0, w: min(w, width-curX), h: 1},
			})
		}
		curX += w
	}
	if endIdx < len(m.providers) {
		b.WriteString(m.theme.Subtle.Render(" ›"))
	}

	return truncateString(b.String(), width), spans
}

func (m modelPickerModel) renderModelsColumn(width, height int) ([]string, []int) {
	lines := make([]string, height)
	rowMap := make([]int, height)
	for i := range rowMap {
		rowMap[i] = -1
	}
	lines[0] = m.renderSearchLine(width)

	listH := max(height-1, 0)
	rows := m.visibleModelRows()
	if len(rows) == 0 {
		if listH > 0 {
			lines[1] = m.theme.Muted.Render(truncateString("No models available", width))
		}
		return lines, rowMap
	}

	activeProv, hasProv := m.SelectedProvider()
	cursor := clampInt(m.modelCursor, 0, len(rows)-1)
	start := scrollWindowStart(cursor, len(rows), listH)

	for i := 0; i < listH; i++ {
		idx := start + i
		if idx >= len(rows) {
			break
		}
		row := rows[idx]
		focused := idx == cursor
		lines[i+1] = m.renderModelRow(row, width, focused, hasProv && activeProv.InstanceID == m.initialProvider)
		rowMap[i+1] = idx
	}
	return lines, rowMap
}

func (m modelPickerModel) renderSearchLine(width int) string {
	focused := m.focus == pickerFocusModels
	if m.searchQuery == "" {
		if focused {
			return truncateString(m.theme.Bold.Foreground(m.theme.Primary).Render("Filter: ")+m.theme.Subtle.Render("type to search models…"), width)
		}
		return truncateString(m.theme.Subtle.Render("Filter: type to search models…"), width)
	}
	cursorMark := ""
	if focused {
		cursorMark = "▏"
	}
	body := m.theme.Bold.Render("Filter: "+m.searchQuery) + m.theme.Subtle.Render(cursorMark)
	return truncateString(body, width)
}

func (m modelPickerModel) renderModelRow(row modelListRow, width int, isCursor bool, onInitialProvider bool) string {
	switch row.kind {
	case modelRowLegacyToggle:
		prefix := "  "
		if isCursor {
			prefix = "▸ "
		}
		text := padRightVisual(truncateString(prefix+row.label, width), width)
		if isCursor && m.focus == pickerFocusModels {
			return m.theme.PaletteSelected.Padding(0, 0).Render(text)
		}
		if isCursor {
			return m.theme.ComposerPillActive.Padding(0, 0).Render(text)
		}
		return m.theme.Subtle.Render(text)

	case modelRowCustom:
		prefix := "+ "
		if isCursor {
			prefix = "▸ "
		}
		text := padRightVisual(truncateString(prefix+row.label, width), width)
		if isCursor && m.focus == pickerFocusModels {
			return m.theme.PaletteSelected.Padding(0, 0).Render(text)
		}
		if isCursor {
			return m.theme.ComposerPillActive.Padding(0, 0).Render(text)
		}
		return m.theme.Bold.Render(text)

	default:
		isActive := onInitialProvider && strings.EqualFold(row.model.ID, m.initialSelection.Model)
		mark := " "
		if isActive {
			mark = "✓"
		}
		prefix := " "
		if isCursor {
			prefix = "▸"
		}
		name := strings.TrimSpace(row.model.DisplayName)
		if name == "" {
			name = row.model.ID
		}
		leftText := fmt.Sprintf("%s%s %s", prefix, mark, name)

		var metaParts []string
		if row.model.ContextWindow > 0 {
			metaParts = append(metaParts, formatContextWindow(row.model.ContextWindow))
		}
		if row.model.IsLegacy {
			metaParts = append(metaParts, "legacy")
		} else if row.model.IsCustom {
			metaParts = append(metaParts, "custom")
		} else if row.model.IsDefault && !isActive {
			metaParts = append(metaParts, "default")
		}
		rightText := strings.Join(metaParts, " · ")

		if isCursor && m.focus == pickerFocusModels {
			line := alignLeftRight(leftText, rightText, width)
			return m.theme.PaletteSelected.Padding(0, 0).Render(padRightVisual(line, width))
		}
		if isCursor {
			line := alignLeftRight(leftText, rightText, width)
			return m.theme.ComposerPillActive.Padding(0, 0).Render(padRightVisual(line, width))
		}
		styledLeft := m.theme.PaletteItem.Padding(0, 0).Render(leftText)
		if row.model.IsLegacy {
			styledLeft = m.theme.Muted.Render(leftText)
		}
		styledRight := ""
		if rightText != "" {
			styledRight = m.theme.Subtle.Render(rightText)
		}
		return alignLeftRight(styledLeft, styledRight, width)
	}
}

func (m modelPickerModel) renderTraitsColumn(width, height int) ([]string, []int) {
	lines := make([]string, height)
	rowMap := make([]int, height)
	for i := range rowMap {
		rowMap[i] = -1
	}
	descs := m.traitDescriptors()
	title := "OPTIONS"
	if len(descs) == 1 {
		title = strings.ToUpper(strings.TrimSpace(descs[0].Label))
	} else if len(descs) > 1 && isReasoningOption(descs[0]) {
		title = "REASONING & OPTIONS"
	}
	lines[0] = truncateString(m.renderSectionLabel(title, m.focus == pickerFocusEffort), width)

	listH := max(height-1, 0)
	rows := m.traitRows()
	if len(rows) == 0 {
		return lines, rowMap
	}

	type visualTraitLine struct {
		isHeader bool
		text     string
		rowIdx   int
	}
	showGroupHeaders := len(descs) > 1
	visual := make([]visualTraitLine, 0, len(rows)+len(descs))
	for i, r := range rows {
		if showGroupHeaders && r.isGroupHeader && r.kind == traitRowSelectChoice {
			visual = append(visual, visualTraitLine{
				isHeader: true,
				text:     r.optionLabel,
				rowIdx:   -1,
			})
		}
		visual = append(visual, visualTraitLine{
			isHeader: false,
			rowIdx:   i,
		})
	}

	cursor := clampInt(m.traitCursor, 0, len(rows)-1)
	cursorVisualIdx := 0
	for vi, vl := range visual {
		if vl.rowIdx == cursor {
			cursorVisualIdx = vi
			break
		}
	}

	start := scrollWindowStart(cursorVisualIdx, len(visual), listH)
	for i := 0; i < listH; i++ {
		vi := start + i
		if vi >= len(visual) {
			break
		}
		vl := visual[vi]
		if vl.isHeader {
			lines[i+1] = m.theme.Subtle.Render(truncateString(vl.text, width))
			continue
		}
		lines[i+1] = m.renderTraitRow(rows[vl.rowIdx], width, vl.rowIdx == cursor)
		rowMap[i+1] = vl.rowIdx
	}
	return lines, rowMap
}

func (m modelPickerModel) renderTraitRow(row traitListRow, width int, isCursor bool) string {
	switch row.kind {
	case traitRowSelectChoice:
		active := false
		if cur, ok := m.optionValues[row.optionID].(string); ok && strings.EqualFold(cur, row.choiceID) {
			active = true
		}
		bullet := "○"
		if active {
			bullet = "●"
		}
		prefix := " "
		if isCursor && m.focus == pickerFocusEffort {
			prefix = "▸"
		}
		left := fmt.Sprintf("%s%s %s", prefix, bullet, row.label)
		right := ""
		if row.isDefault {
			right = "Default"
		}
		if isCursor && m.focus == pickerFocusEffort {
			line := alignLeftRight(left, right, width)
			return m.theme.PaletteSelected.Padding(0, 0).Render(padRightVisual(line, width))
		}
		if active {
			styledLeft := m.theme.Bold.Render(left)
			styledRight := ""
			if right != "" {
				styledRight = m.theme.Subtle.Render(right)
			}
			return alignLeftRight(styledLeft, styledRight, width)
		}
		styledLeft := m.theme.Muted.Render(left)
		styledRight := ""
		if right != "" {
			styledRight = m.theme.Subtle.Render(right)
		}
		return alignLeftRight(styledLeft, styledRight, width)

	default:
		checked, _ := m.optionValues[row.optionID].(bool)
		box := "[ ]"
		if checked {
			box = "[x]"
		}
		prefix := " "
		if isCursor && m.focus == pickerFocusEffort {
			prefix = "▸"
		}
		text := fmt.Sprintf("%s%s %s", prefix, box, row.label)
		if isCursor && m.focus == pickerFocusEffort {
			return m.theme.PaletteSelected.Padding(0, 0).Render(padRightVisual(truncateString(text, width), width))
		}
		if checked {
			return m.theme.Bold.Render(truncateString(text, width))
		}
		return m.theme.Muted.Render(truncateString(text, width))
	}
}

func (m modelPickerModel) renderSpeedBar(width int) (string, []pickerIndexedRect, bool) {
	segs := m.speedSegments()
	if len(segs) == 0 {
		return "", nil, false
	}
	label := m.renderSectionLabel("Speed", m.focus == pickerFocusSpeed)
	prefix := label + " "
	var b strings.Builder
	b.WriteString(prefix)
	curX := visualWidth(prefix)

	activeIdx := m.activeSpeedIndex(segs)
	spans := make([]pickerIndexedRect, 0, len(segs))
	for i, seg := range segs {
		if i > 0 {
			b.WriteByte(' ')
			curX++
		}
		var chip string
		switch {
		case i == activeIdx && m.focus == pickerFocusSpeed:
			chip = m.theme.PermSegmentActive.Render(seg.label)
		case i == activeIdx:
			chip = m.theme.ComposerPillActive.Render(seg.label)
		default:
			chip = m.theme.PermSegment.Render(seg.label)
		}
		w := visualWidth(chip)
		b.WriteString(chip)
		if curX < width {
			spans = append(spans, pickerIndexedRect{
				idx:  i,
				rect: paneRect{x: curX, y: 0, w: min(w, width-curX), h: 1},
			})
		}
		curX += w
	}
	return truncateString(b.String(), width), spans, true
}

func (m modelPickerModel) renderPermissionsBar(width int, compact bool) (string, []pickerIndexedRect) {
	labelText := "Permissions"
	if compact {
		labelText = "Perm"
	}
	label := m.renderSectionLabel(labelText, m.focus == pickerFocusPermissions)
	prefix := label + " "
	var b strings.Builder
	b.WriteString(prefix)
	curX := visualWidth(prefix)

	cursor := clampInt(m.permCursor, 0, len(permissionModeSpecs)-1)
	spans := make([]pickerIndexedRect, 0, len(permissionModeSpecs))

	for i, spec := range permissionModeSpecs {
		if i > 0 {
			b.WriteByte(' ')
			curX++
		}
		supported := m.providerSupportsMode(spec.mode)
		segLabel := spec.label
		if compact {
			segLabel = spec.shortLabel
		}
		if !supported {
			segLabel = "× " + segLabel
		}

		isFocused := m.focus == pickerFocusPermissions && i == cursor
		isSelected := spec.mode == m.selectedMode

		var chip string
		switch {
		case isFocused && !supported:
			chip = m.theme.PillFailed.Render(segLabel)
		case isFocused && spec.dangerous:
			chip = m.theme.PermSegmentDanger.Render(segLabel)
		case isFocused:
			chip = m.theme.PermSegmentActive.Render(segLabel)
		case isSelected && spec.dangerous:
			chip = m.theme.PermSegmentDanger.Render(segLabel)
		case isSelected:
			chip = m.theme.ComposerPillActive.Render(segLabel)
		case !supported:
			chip = m.theme.ComposerPillInactive.Render(segLabel)
		default:
			chip = m.theme.PermSegment.Render(segLabel)
		}
		w := visualWidth(chip)
		b.WriteString(chip)
		if curX < width {
			spans = append(spans, pickerIndexedRect{
				idx:  i,
				rect: paneRect{x: curX, y: 0, w: min(w, width-curX), h: 1},
			})
		}
		curX += w
	}
	return truncateString(b.String(), width), spans
}

func (m modelPickerModel) renderStatusPreview(width int) string {
	if m.statusNotice != "" {
		return m.theme.PillFailed.Padding(0, 0).Render(truncateString("⚠ "+m.statusNotice, width))
	}

	if m.activeRunBlocksSwitch() {
		msg := "⚠ Cannot switch provider while a run is active (stop run first)"
		return m.theme.Muted.Foreground(m.theme.Warning).Render(truncateString(msg, width))
	}

	if prov, ok := m.SelectedProvider(); ok && !prov.Available {
		detail := strings.TrimSpace(prov.Error)
		if detail == "" {
			detail = strings.TrimSpace(prov.Detail)
		}
		if detail == "" {
			detail = "provider CLI unavailable"
		}
		msg := fmt.Sprintf("⚠ %s unavailable: %s", m.selectedProviderName(), detail)
		return m.theme.Muted.Foreground(m.theme.Warning).Render(truncateString(msg, width))
	}

	idx := clampInt(m.permCursor, 0, len(permissionModeSpecs)-1)
	if m.focus != pickerFocusPermissions {
		for i, s := range permissionModeSpecs {
			if s.mode == m.selectedMode {
				idx = i
				break
			}
		}
	}
	spec := permissionModeSpecs[idx]
	if !m.providerSupportsMode(spec.mode) {
		msg := fmt.Sprintf("⚠ %s unavailable on %s · %s", spec.label, m.selectedProviderName(), spec.description)
		return m.theme.Muted.Render(truncateString(msg, width))
	}
	if spec.dangerous {
		msg := fmt.Sprintf("%s: %s", spec.label, spec.description)
		return m.theme.Muted.Foreground(m.theme.Warning).Render(truncateString(msg, width))
	}
	msg := fmt.Sprintf("%s: %s", spec.label, spec.description)
	return m.theme.Muted.Render(truncateString(msg, width))
}

func (m modelPickerModel) renderActionFooter(width int) (string, paneRect, paneRect) {
	applyBtn := m.theme.OptionActive.Render("Apply")
	cancelBtn := m.theme.OptionNormal.Render("Cancel")
	applyW := visualWidth(applyBtn)
	cancelW := visualWidth(cancelBtn)

	hints := "Tab section · ↑↓/←→ move · Enter apply · Esc cancel"
	compactHints := "Tab · Enter apply · Esc cancel"
	if m.focus == pickerFocusProviders {
		hints = "←→ provider · Enter models · Tab section · Esc cancel"
		compactHints = "←→ provider · Enter models · Esc cancel"
	} else if m.focus == pickerFocusModels && m.searchQuery != "" {
		hints = "↑↓ pick · Enter apply · Esc clear filter"
		compactHints = "Enter apply · Esc clear"
	}

	buttons := applyBtn + " " + cancelBtn
	buttonsW := applyW + 1 + cancelW

	if width >= buttonsW+14 {
		leftBudget := width - buttonsW - 2
		chosenHints := hints
		if visualWidth(chosenHints) > leftBudget && visualWidth(compactHints) <= leftBudget {
			chosenHints = compactHints
		} else if visualWidth(chosenHints) > leftBudget {
			chosenHints = "Enter apply · Esc cancel"
		}
		styledHints := m.theme.Subtle.Render(truncateString(chosenHints, leftBudget))
		line := alignLeftRight(styledHints, buttons, width)
		applyRect := paneRect{x: width - buttonsW, y: 0, w: applyW, h: 1}
		cancelRect := paneRect{x: width - cancelW, y: 0, w: cancelW, h: 1}
		return line, applyRect, cancelRect
	}

	shortHints := "Tab · Enter apply · Esc cancel"
	return m.theme.Subtle.Render(truncateString(shortHints, width)), paneRect{}, paneRect{}
}

func (m modelPickerModel) renderSectionLabel(text string, focused bool) string {
	if focused {
		return m.theme.Bold.Foreground(m.theme.Primary).Render(text)
	}
	return m.theme.SectionHeader.Render(text)
}

func isSpeedOption(opt provider.ModelOptionDescriptor) bool {
	if strings.EqualFold(strings.TrimSpace(opt.Role), "speed") {
		return true
	}
	return strings.EqualFold(opt.ID, "fastMode") || strings.EqualFold(opt.ID, "serviceTier")
}

func isReasoningOption(opt provider.ModelOptionDescriptor) bool {
	if strings.EqualFold(strings.TrimSpace(opt.Role), "reasoning") {
		return true
	}
	return strings.EqualFold(opt.ID, "effort") || strings.EqualFold(opt.ID, "reasoningEffort")
}

func formatSpeedChoiceLabel(ch provider.ModelOptionChoice) string {
	label := strings.TrimSpace(ch.Label)
	if label == "" {
		label = ch.ID
	}
	idLower := strings.ToLower(strings.TrimSpace(ch.ID))
	if (idLower == "priority" || idLower == "fast" || idLower == "ultrafast") && !strings.HasPrefix(label, "⚡") {
		return "⚡ " + label
	}
	return label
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

func modelMatchesExactly(mod provider.ModelInfo, query string) bool {
	if strings.EqualFold(mod.ID, query) || strings.EqualFold(mod.DisplayName, query) {
		return true
	}
	for _, alias := range mod.Aliases {
		if strings.EqualFold(strings.TrimSpace(alias), query) {
			return true
		}
	}
	return false
}

func scoreModelMatch(mod provider.ModelInfo, query string) (int, bool) {
	best := 0
	matched := false

	check := func(target string, bonus int) {
		if strings.TrimSpace(target) == "" {
			return
		}
		if s, ok := fuzzyScore(query, target); ok {
			total := s + bonus
			if !matched || total > best {
				best = total
				matched = true
			}
		}
	}

	check(mod.ID, 300)
	check(mod.DisplayName, 250)
	for _, alias := range mod.Aliases {
		check(alias, 200)
	}
	check(mod.Description, 0)
	return best, matched
}

func defaultChoiceID(choices []provider.ModelOptionChoice) string {
	for _, ch := range choices {
		if ch.IsDefault {
			return ch.ID
		}
	}
	if len(choices) > 0 {
		return choices[0].ID
	}
	return ""
}

func hasChoice(choices []provider.ModelOptionChoice, id string) bool {
	for _, ch := range choices {
		if strings.EqualFold(ch.ID, id) {
			return true
		}
	}
	return false
}

func canonicalChoiceID(choices []provider.ModelOptionChoice, id string) string {
	for _, ch := range choices {
		if strings.EqualFold(ch.ID, id) {
			return ch.ID
		}
	}
	return id
}

func lookupOptionString(opts map[string]any, desc provider.ModelOptionDescriptor) (string, bool) {
	if len(opts) == 0 {
		return "", false
	}
	if v, ok := opts[desc.ID].(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v), true
	}
	if isReasoningOption(desc) {
		if v, ok := opts["effort"].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v), true
		}
		if v, ok := opts["reasoningEffort"].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v), true
		}
	}
	if isSpeedOption(desc) {
		if fast, ok := opts["fastMode"].(bool); ok {
			if fast {
				for _, candidate := range []string{"priority", "fast"} {
					if hasChoice(desc.Choices, candidate) {
						return candidate, true
					}
				}
			} else if hasChoice(desc.Choices, "default") {
				return "default", true
			}
		}
	}
	return "", false
}

func cloneOptionMap(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	maps.Copy(out, in)
	return out
}

func permissionSpecForMode(mode domain.RuntimeMode) permissionModeSpec {
	for _, spec := range permissionModeSpecs {
		if spec.mode == mode {
			return spec
		}
	}
	return permissionModeSpecs[0]
}

func scrollWindowStart(cursor, total, visible int) int {
	if visible <= 0 || total <= visible {
		return 0
	}
	if cursor < visible {
		return 0
	}
	start := cursor - visible + 1
	maxStart := total - visible
	if start > maxStart {
		return maxStart
	}
	return start
}

func filterPrintable(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsPrint(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}
