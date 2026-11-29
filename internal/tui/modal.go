package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type newThreadField int

const (
	ntFieldProject newThreadField = iota
	ntFieldTitle
	ntFieldProvider
	ntFieldModel
	ntFieldEffort
	ntFieldFastMode
	ntFieldRuntimeMode
	ntFieldInteractionMode
	ntFieldWorktree
	ntFieldBranch
	ntFieldBaseRef
	ntFieldSubmit
	ntFieldCount
)

type newThreadDefaults struct {
	ProviderID      domain.ProviderInstanceID
	Model           string
	Options         map[string]any
	RuntimeMode     domain.RuntimeMode
	InteractionMode domain.InteractionMode
	Title           string
	UseWorktree     bool
	Branch          string
	BaseRef         string
}

type newThreadModal struct {
	theme Theme

	projects  []domain.Project
	providers []provider.ProbeResult

	initialProvider domain.ProviderInstanceID
	initialModel    string

	focusIdx           newThreadField
	projectIdx         int
	providerIdx        int
	modelIdx           int
	effortIdx          int
	speedIdx           int
	runtimeModeIdx     int
	interactionModeIdx int
	useWorktree        bool

	titleInput   textinput.Model
	branchInput  textinput.Model
	baseRefInput textinput.Model
}

func newNewThreadModal(theme Theme) newThreadModal {
	ti := textinput.New()
	ti.Placeholder = "Optional thread title..."
	ti.Prompt = ""
	ti.CharLimit = 120

	bi := textinput.New()
	bi.Placeholder = "Auto branch name (optional)..."
	bi.Prompt = ""
	bi.CharLimit = 80

	bri := textinput.New()
	bri.Placeholder = "Base ref (e.g. main, HEAD)..."
	bri.Prompt = ""
	bri.CharLimit = 80

	return newThreadModal{
		theme:        theme,
		titleInput:   ti,
		branchInput:  bi,
		baseRefInput: bri,
	}
}

func (m *newThreadModal) Open(
	projects []domain.Project,
	providers []provider.ProbeResult,
	defaultProjectID domain.ProjectID,
	defs newThreadDefaults,
) tea.Cmd {
	m.projects = append([]domain.Project(nil), projects...)
	m.providers = cloneProbeResults(providers)
	m.focusIdx = ntFieldTitle
	m.projectIdx = 0
	for i, p := range m.projects {
		if p.ID == defaultProjectID {
			m.projectIdx = i
			break
		}
	}

	m.initialProvider = defs.ProviderID
	m.initialModel = strings.TrimSpace(defs.Model)
	m.providerIdx = 0
	matchedProvider := false
	if defs.ProviderID != "" {
		for i, p := range m.providers {
			if p.InstanceID == defs.ProviderID {
				m.providerIdx = i
				matchedProvider = true
				break
			}
		}
	}
	if !matchedProvider {
		for i, p := range m.providers {
			if p.Available {
				m.providerIdx = i
				break
			}
		}
	}

	m.modelIdx = 0
	m.effortIdx = 0
	m.speedIdx = 0
	m.runtimeModeIdx = 0
	m.interactionModeIdx = 0
	m.useWorktree = defs.UseWorktree
	if !defs.UseWorktree && len(m.projects) > 0 && m.projects[m.projectIdx].DefaultUseWorktree {
		m.useWorktree = true
	}

	m.titleInput.SetValue(defs.Title)
	m.branchInput.SetValue(defs.Branch)
	m.baseRefInput.SetValue(defs.BaseRef)
	m.syncProviderDefaultsWithSelection(defs.Model, defs.Options, defs.RuntimeMode, defs.InteractionMode)
	return m.focusField(m.focusIdx)
}

func (m *newThreadModal) syncProviderDefaults() {
	m.syncProviderDefaultsWithSelection("", nil, "", "")
}

func (m *newThreadModal) syncProviderDefaultsWithSelection(
	preferredModel string,
	preferredOpts map[string]any,
	preferredRuntime domain.RuntimeMode,
	preferredInteraction domain.InteractionMode,
) {
	m.modelIdx = 0
	m.effortIdx = 0
	m.speedIdx = 0
	m.runtimeModeIdx = 0
	m.interactionModeIdx = 0

	models := m.availableModelInfos()
	if p, ok := m.selectedProvider(); ok {
		targetModel := strings.TrimSpace(preferredModel)
		if targetModel != "" {
			if canonical, found := resolveCatalogModelMatch(p.Models, targetModel); found {
				targetModel = canonical.ID
			}
		}
		if targetModel == "" {
			targetModel = strings.TrimSpace(p.DefaultModel)
		}
		matchedModel := false
		if targetModel != "" {
			for i, mod := range models {
				if strings.EqualFold(mod.ID, targetModel) {
					m.modelIdx = i
					matchedModel = true
					break
				}
			}
		}
		if !matchedModel {
			for i, mod := range models {
				if mod.IsDefault {
					m.modelIdx = i
					break
				}
			}
		}
	}

	m.syncModelOptionDefaults(preferredOpts)

	if domain.ValidRuntimeMode(preferredRuntime) {
		for i, mode := range m.availableRuntimeModes() {
			if mode == preferredRuntime {
				m.runtimeModeIdx = i
				break
			}
		}
	}
	if domain.ValidInteractionMode(preferredInteraction) {
		for i, mode := range m.availableInteractionModes() {
			if mode == preferredInteraction {
				m.interactionModeIdx = i
				break
			}
		}
	}
}

func (m *newThreadModal) syncModelOptionDefaults(preferredOpts map[string]any) {
	m.effortIdx = 0
	if opt := m.effortDescriptor(); opt != nil {
		chosen := defaultChoiceID(opt.Choices)
		if v, ok := lookupOptionString(preferredOpts, *opt); ok && hasChoice(opt.Choices, v) {
			chosen = canonicalChoiceID(opt.Choices, v)
		}
		for i, ch := range opt.Choices {
			if strings.EqualFold(ch.ID, chosen) {
				m.effortIdx = i
				break
			}
		}
	}

	m.speedIdx = 0
	segs := m.availableSpeedSegments()
	if len(segs) > 0 {
		opt := m.speedDescriptor()
		matched := false
		if opt != nil && len(preferredOpts) > 0 {
			if opt.Kind == provider.ModelOptionBoolean {
				if b, ok := preferredOpts[opt.ID].(bool); ok {
					for i, seg := range segs {
						if seg.isBool && seg.boolVal == b {
							m.speedIdx = i
							matched = true
							break
						}
					}
				}
			} else if v, ok := lookupOptionString(preferredOpts, *opt); ok {
				for i, seg := range segs {
					if !seg.isBool && strings.EqualFold(seg.choiceID, v) {
						m.speedIdx = i
						matched = true
						break
					}
				}
			}
		}
		if !matched {
			for i, seg := range segs {
				if seg.isDefault {
					m.speedIdx = i
					break
				}
			}
		}
	}
}

func (m *newThreadModal) selectedProvider() (provider.ProbeResult, bool) {
	if len(m.providers) == 0 {
		return provider.ProbeResult{}, false
	}
	return m.providers[clampInt(m.providerIdx, 0, len(m.providers)-1)], true
}

func (m *newThreadModal) availableModelInfos() []provider.ModelInfo {
	p, ok := m.selectedProvider()
	if !ok {
		return []provider.ModelInfo{{ID: "default", DisplayName: "default"}}
	}
	keepLegacyID := ""
	if p.InstanceID == m.initialProvider && m.initialModel != "" {
		if canonical, found := resolveCatalogModelMatch(p.Models, m.initialModel); found {
			keepLegacyID = canonical.ID
		} else {
			keepLegacyID = m.initialModel
		}
	}

	out := make([]provider.ModelInfo, 0, len(p.Models)+1)
	seen := make(map[string]struct{}, len(p.Models)+1)
	for _, mod := range p.Models {
		id := strings.TrimSpace(mod.ID)
		if id == "" {
			continue
		}
		if mod.IsLegacy && !strings.EqualFold(id, keepLegacyID) {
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
		out = append(out, entry)
	}
	if keepLegacyID != "" {
		if _, exists := seen[strings.ToLower(keepLegacyID)]; !exists {
			out = append([]provider.ModelInfo{{ID: keepLegacyID, DisplayName: keepLegacyID, IsCustom: true}}, out...)
		}
	}
	if len(out) == 0 {
		if def := strings.TrimSpace(p.DefaultModel); def != "" {
			out = append(out, provider.ModelInfo{ID: def, DisplayName: def, IsDefault: true})
		} else {
			out = append(out, provider.ModelInfo{ID: "default", DisplayName: "default"})
		}
	}
	return out
}

func (m *newThreadModal) selectedModelInfo() (provider.ModelInfo, bool) {
	models := m.availableModelInfos()
	if len(models) == 0 {
		return provider.ModelInfo{}, false
	}
	return models[clampInt(m.modelIdx, 0, len(models)-1)], true
}

func (m *newThreadModal) effortDescriptor() *provider.ModelOptionDescriptor {
	mod, ok := m.selectedModelInfo()
	if !ok {
		return nil
	}
	for i := range mod.Options {
		opt := mod.Options[i]
		if isReasoningOption(opt) && opt.Kind == provider.ModelOptionSelect && len(opt.Choices) > 0 {
			cp := opt
			return &cp
		}
	}
	return nil
}

func (m *newThreadModal) speedDescriptor() *provider.ModelOptionDescriptor {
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

func (m *newThreadModal) availableSpeedSegments() []speedSegment {
	opt := m.speedDescriptor()
	if opt == nil {
		return nil
	}
	if opt.Kind == provider.ModelOptionBoolean {
		return []speedSegment{
			{optionID: opt.ID, isBool: true, boolVal: false, label: "Standard", isDefault: !opt.DefaultBool},
			{optionID: opt.ID, isBool: true, boolVal: true, label: "⚡ Fast", isDefault: opt.DefaultBool},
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

func (m *newThreadModal) availableRuntimeModes() []domain.RuntimeMode {
	p, ok := m.selectedProvider()
	if ok && len(p.Capabilities.RuntimePolicy.SupportedRuntimeModes) > 0 {
		return p.Capabilities.RuntimePolicy.SupportedRuntimeModes
	}
	return []domain.RuntimeMode{domain.RuntimeModeApprovalRequired}
}

func (m *newThreadModal) availableInteractionModes() []domain.InteractionMode {
	p, ok := m.selectedProvider()
	if ok && len(p.Capabilities.RuntimePolicy.SupportedInteractionModes) > 0 {
		return p.Capabilities.RuntimePolicy.SupportedInteractionModes
	}
	return []domain.InteractionMode{domain.InteractionModeDefault}
}

func (m *newThreadModal) isFieldVisible(f newThreadField) bool {
	if (f == ntFieldBranch || f == ntFieldBaseRef) && !m.useWorktree {
		return false
	}
	if f == ntFieldEffort && m.effortDescriptor() == nil {
		return false
	}
	if f == ntFieldFastMode && len(m.availableSpeedSegments()) == 0 {
		return false
	}
	return true
}

func (m *newThreadModal) stepField(delta int) newThreadField {
	cur := m.focusIdx
	for range ntFieldCount {
		cur = (cur + newThreadField(delta) + ntFieldCount) % ntFieldCount
		if m.isFieldVisible(cur) {
			return cur
		}
	}
	return ntFieldTitle
}

func (m *newThreadModal) focusField(f newThreadField) tea.Cmd {
	m.focusIdx = f
	m.titleInput.Blur()
	m.branchInput.Blur()
	m.baseRefInput.Blur()
	switch f {
	case ntFieldTitle:
		return m.titleInput.Focus()
	case ntFieldBranch:
		return m.branchInput.Focus()
	case ntFieldBaseRef:
		return m.baseRefInput.Focus()
	default:
		return nil
	}
}

func (m *newThreadModal) isTextField(f newThreadField) bool {
	return f == ntFieldTitle || f == ntFieldBranch || f == ntFieldBaseRef
}

func (m *newThreadModal) Update(msg tea.KeyMsg) (submit *CreateThreadInput, cancel bool, cmd tea.Cmd) {
	switch msg.String() {
	case "esc":
		return nil, true, nil
	case "tab", "down":
		return nil, false, m.focusField(m.stepField(1))
	case "shift+tab", "up":
		return nil, false, m.focusField(m.stepField(-1))
	case "ctrl+enter":
		in := m.buildInput()
		return &in, false, nil
	case "enter":
		if m.isTextField(m.focusIdx) {
			return nil, false, m.focusField(m.stepField(1))
		}
		in := m.buildInput()
		return &in, false, nil
	}

	switch m.focusIdx {
	case ntFieldTitle:
		m.titleInput, cmd = m.titleInput.Update(msg)
		return nil, false, cmd
	case ntFieldBranch:
		m.branchInput, cmd = m.branchInput.Update(msg)
		return nil, false, cmd
	case ntFieldBaseRef:
		m.baseRefInput, cmd = m.baseRefInput.Update(msg)
		return nil, false, cmd
	case ntFieldProject:
		if len(m.projects) > 0 {
			switch msg.String() {
			case "left", "h":
				m.projectIdx = (m.projectIdx + len(m.projects) - 1) % len(m.projects)
			case "right", "l", " ":
				m.projectIdx = (m.projectIdx + 1) % len(m.projects)
			}
		}
	case ntFieldProvider:
		if len(m.providers) > 0 {
			switch msg.String() {
			case "left", "h":
				m.providerIdx = (m.providerIdx + len(m.providers) - 1) % len(m.providers)
				m.syncProviderDefaults()
			case "right", "l", " ":
				m.providerIdx = (m.providerIdx + 1) % len(m.providers)
				m.syncProviderDefaults()
			}
		}
	case ntFieldModel:
		models := m.availableModelInfos()
		if len(models) > 0 {
			switch msg.String() {
			case "left", "h":
				m.modelIdx = (m.modelIdx + len(models) - 1) % len(models)
				m.syncModelOptionDefaults(nil)
			case "right", "l", " ":
				m.modelIdx = (m.modelIdx + 1) % len(models)
				m.syncModelOptionDefaults(nil)
			}
		}
	case ntFieldEffort:
		if opt := m.effortDescriptor(); opt != nil && len(opt.Choices) > 0 {
			switch msg.String() {
			case "left", "h":
				m.effortIdx = (m.effortIdx + len(opt.Choices) - 1) % len(opt.Choices)
			case "right", "l", " ":
				m.effortIdx = (m.effortIdx + 1) % len(opt.Choices)
			}
		}
	case ntFieldFastMode:
		segs := m.availableSpeedSegments()
		if len(segs) > 0 {
			switch msg.String() {
			case "left", "h":
				m.speedIdx = (m.speedIdx + len(segs) - 1) % len(segs)
			case "right", "l", " ":
				m.speedIdx = (m.speedIdx + 1) % len(segs)
			}
		}
	case ntFieldRuntimeMode:
		modes := m.availableRuntimeModes()
		if len(modes) > 0 {
			switch msg.String() {
			case "left", "h":
				m.runtimeModeIdx = (m.runtimeModeIdx + len(modes) - 1) % len(modes)
			case "right", "l", " ":
				m.runtimeModeIdx = (m.runtimeModeIdx + 1) % len(modes)
			}
		}
	case ntFieldInteractionMode:
		modes := m.availableInteractionModes()
		if len(modes) > 0 {
			switch msg.String() {
			case "left", "h":
				m.interactionModeIdx = (m.interactionModeIdx + len(modes) - 1) % len(modes)
			case "right", "l", " ":
				m.interactionModeIdx = (m.interactionModeIdx + 1) % len(modes)
			}
		}
	case ntFieldWorktree:
		switch msg.String() {
		case "left", "right", "h", "l", " ", "w":
			m.useWorktree = !m.useWorktree
		}
	case ntFieldSubmit:
		if msg.String() == " " {
			in := m.buildInput()
			return &in, false, nil
		}
	}
	return nil, false, nil
}

func (m *newThreadModal) buildInput() CreateThreadInput {
	var projID domain.ProjectID
	if len(m.projects) > 0 {
		projID = m.projects[clampInt(m.projectIdx, 0, len(m.projects)-1)].ID
	}

	var instID domain.ProviderInstanceID
	if p, ok := m.selectedProvider(); ok {
		instID = p.InstanceID
	}
	modelID := "default"
	if mod, ok := m.selectedModelInfo(); ok {
		modelID = mod.ID
	}

	opts := make(map[string]any)
	if opt := m.effortDescriptor(); opt != nil && len(opt.Choices) > 0 {
		ch := opt.Choices[clampInt(m.effortIdx, 0, len(opt.Choices)-1)]
		if ch.ID != "" {
			opts[opt.ID] = ch.ID
		}
	}
	if segs := m.availableSpeedSegments(); len(segs) > 0 {
		seg := segs[clampInt(m.speedIdx, 0, len(segs)-1)]
		if seg.isBool {
			opts[seg.optionID] = seg.boolVal
		} else {
			opts[seg.optionID] = seg.choiceID
		}
	}
	if len(opts) == 0 {
		opts = nil
	}

	rModes := m.availableRuntimeModes()
	rMode := rModes[clampInt(m.runtimeModeIdx, 0, len(rModes)-1)]

	iModes := m.availableInteractionModes()
	iMode := iModes[clampInt(m.interactionModeIdx, 0, len(iModes)-1)]

	title := strings.TrimSpace(m.titleInput.Value())
	if title == "" {
		title = "New Thread"
	}

	return CreateThreadInput{
		ProjectID: projID,
		Title:     title,
		ModelSelection: domain.ModelSelection{
			InstanceID: instID,
			Model:      modelID,
			Options:    opts,
		},
		RuntimeMode:     rMode,
		InteractionMode: iMode,
		UseWorktree:     m.useWorktree,
		Branch:          strings.TrimSpace(m.branchInput.Value()),
		BaseRef:         strings.TrimSpace(m.baseRefInput.Value()),
	}
}

func (m newThreadModal) View(maxWidth, maxHeight int) string {
	boxW := min(max(maxWidth-4, 36), 68)
	if boxW > maxWidth {
		boxW = max(maxWidth, 20)
	}
	innerW := max(boxW-6, 20)
	inputW := max(innerW-16, 10)
	m.titleInput.Width = inputW
	m.branchInput.Width = inputW
	m.baseRefInput.Width = inputW

	projLabel := "(none)"
	if len(m.projects) > 0 {
		p := m.projects[clampInt(m.projectIdx, 0, len(m.projects)-1)]
		projLabel = p.Title
		if projLabel == "" {
			projLabel = string(p.ID)
		}
	}

	provLabel := "(default)"
	if p, ok := m.selectedProvider(); ok {
		provLabel = string(p.InstanceID)
		if p.DisplayName != "" {
			provLabel = fmt.Sprintf("%s (%s)", p.DisplayName, p.InstanceID)
		}
		if !p.Available {
			provLabel += " [off]"
		}
	}

	modelLabel := "default"
	if mod, ok := m.selectedModelInfo(); ok {
		modelLabel = mod.DisplayName
		if modelLabel == "" {
			modelLabel = mod.ID
		}
		if mod.ContextWindow > 0 {
			modelLabel += " (" + formatContextWindow(mod.ContextWindow) + ")"
		}
	}
	effortLabel := ""
	if opt := m.effortDescriptor(); opt != nil && len(opt.Choices) > 0 {
		ch := opt.Choices[clampInt(m.effortIdx, 0, len(opt.Choices)-1)]
		effortLabel = ch.Label
		if effortLabel == "" {
			effortLabel = ch.ID
		}
	}
	speedLabel := ""
	if segs := m.availableSpeedSegments(); len(segs) > 0 {
		speedLabel = segs[clampInt(m.speedIdx, 0, len(segs)-1)].label
	}
	rModes := m.availableRuntimeModes()
	rModeLabel := permissionSpecForMode(rModes[clampInt(m.runtimeModeIdx, 0, len(rModes)-1)]).label
	iModes := m.availableInteractionModes()
	iModeLabel := string(iModes[clampInt(m.interactionModeIdx, 0, len(iModes)-1)])

	wtLabel := "[ ] Local checkout"
	if m.useWorktree {
		wtLabel = "[x] New isolated worktree"
	}

	submitBtn := m.theme.OptionNormal.Render("Create Thread")
	if m.focusIdx == ntFieldSubmit {
		submitBtn = m.theme.OptionActive.Render("▸ Create Thread")
	}

	rows := []string{
		m.theme.ModalTitle.Render("NEW THREAD"),
		"",
		m.renderRow(ntFieldProject, "Project", "◀ "+projLabel+" ▶", innerW),
		m.renderRow(ntFieldTitle, "Title", m.titleInput.View(), innerW),
		m.renderRow(ntFieldProvider, "Provider", "◀ "+provLabel+" ▶", innerW),
		m.renderRow(ntFieldModel, "Model", "◀ "+modelLabel+" ▶", innerW),
	}
	if effortLabel != "" {
		rows = append(rows, m.renderRow(ntFieldEffort, "Effort", "◀ "+effortLabel+" ▶", innerW))
	}
	if speedLabel != "" {
		rows = append(rows, m.renderRow(ntFieldFastMode, "Speed", "◀ "+speedLabel+" ▶", innerW))
	}
	rows = append(rows,
		m.renderRow(ntFieldRuntimeMode, "Permissions", "◀ "+rModeLabel+" ▶", innerW),
		m.renderRow(ntFieldInteractionMode, "Mode", "◀ "+iModeLabel+" ▶", innerW),
		m.renderRow(ntFieldWorktree, "Workspace", wtLabel, innerW),
	)
	if m.useWorktree {
		rows = append(rows,
			m.renderRow(ntFieldBranch, "Branch", m.branchInput.View(), innerW),
			m.renderRow(ntFieldBaseRef, "Base Ref", m.baseRefInput.View(), innerW),
		)
	}
	rows = append(rows,
		"",
		submitBtn,
		m.theme.Subtle.Render(truncateString("Tab/↑/↓ move · ←/→/Space change · Enter next/create · Ctrl+Enter create · Esc cancel", innerW)),
	)

	rendered := m.theme.ModalBox.Padding(0, 1).Width(max(boxW-2, 16)).Render(strings.Join(rows, "\n"))
	return clampRenderedBox(rendered, maxWidth, maxHeight)
}

func (m newThreadModal) renderRow(field newThreadField, label, val string, width int) string {
	lbl := fmt.Sprintf("%-12s", label+":")
	valW := max(width-16, 8)
	if m.focusIdx == field {
		return truncateString(m.theme.OptionActive.Padding(0, 0).Render("▸ "+lbl)+" "+val, width)
	}
	return truncateString(m.theme.Muted.Render("  "+lbl)+" "+truncateString(val, valW), width)
}

type rollbackChoice int

const (
	rollbackChoiceKeepFiles rollbackChoice = iota
	rollbackChoiceRevertFiles
	rollbackChoiceCancel
)

type rollbackModalResult struct {
	RestoreFiles  bool
	RestorePrompt string
}

type rollbackModal struct {
	theme              Theme
	threadID           domain.ThreadID
	checkpoint         domain.Checkpoint
	canRollback        bool
	isIsolatedWorktree bool
	restorePrompt      string
	choice             rollbackChoice
}

func (r *rollbackModal) Update(msg tea.KeyMsg) (*rollbackModalResult, bool) {
	if !r.canRollback {
		switch msg.String() {
		case "esc", "q", "enter", "n":
			return nil, true
		}
		return nil, false
	}

	switch msg.String() {
	case "esc", "q", "n":
		return nil, true
	case "left", "h", "up", "k", "shift+tab":
		r.moveChoice(-1)
	case "right", "l", "down", "j", "tab":
		r.moveChoice(1)
	case "1":
		r.choice = rollbackChoiceKeepFiles
	case "2":
		if r.isIsolatedWorktree {
			r.choice = rollbackChoiceRevertFiles
		}
	case "3":
		r.choice = rollbackChoiceCancel
	case "enter", "y":
		if r.choice == rollbackChoiceCancel {
			return nil, true
		}
		if r.choice == rollbackChoiceRevertFiles && !r.isIsolatedWorktree {
			return nil, false
		}
		return &rollbackModalResult{
			RestoreFiles:  r.choice == rollbackChoiceRevertFiles,
			RestorePrompt: r.restorePrompt,
		}, true
	}
	return nil, false
}

func (r *rollbackModal) moveChoice(delta int) {
	order := []rollbackChoice{rollbackChoiceKeepFiles}
	if r.isIsolatedWorktree {
		order = append(order, rollbackChoiceRevertFiles)
	}
	order = append(order, rollbackChoiceCancel)

	idx := 0
	for i, c := range order {
		if c == r.choice {
			idx = i
			break
		}
	}
	r.choice = order[(idx+delta+len(order))%len(order)]
}

func (r rollbackModal) View(maxWidth, maxHeight int) string {
	boxW := min(max(maxWidth-4, 36), 68)
	if boxW > maxWidth {
		boxW = max(maxWidth, 20)
	}
	innerW := max(boxW-6, 20)
	sha := r.checkpoint.CommitSHA
	if len(sha) > 10 {
		sha = sha[:10]
	}

	lines := []string{
		r.theme.ModalTitle.Render("Edit from here?"),
		r.theme.Subtle.Render(truncateString(fmt.Sprintf("Coordinated Rollback · Checkpoint #%d (%s)", r.checkpoint.OrdinalWithinScope, sha), innerW)),
		"",
		r.theme.Muted.Render(truncateString("Ref: "+string(r.checkpoint.Ref), innerW)),
	}
	if r.checkpoint.FilesTotal != nil {
		lines = append(lines, r.theme.Muted.Render(fmt.Sprintf("Snapshot files: %d (+%d / -%d)",
			r.checkpoint.FilesTotal.Count, r.checkpoint.FilesTotal.Additions, r.checkpoint.FilesTotal.Deletions)))
	}
	if strings.TrimSpace(r.restorePrompt) != "" {
		lines = append(lines, r.theme.Subtle.Render(truncateString("Prompt: "+firstLinePreview(r.restorePrompt, max(innerW-10, 12)), innerW)))
	}
	lines = append(lines, "")

	if !r.canRollback {
		lines = append(lines,
			r.theme.ErrorCard.Width(innerW).Render(wrapTextPreserveIndent("Provider does not support conversation rollback. Coordinated rollback is blocked before modifying workspace files.", max(innerW-4, 12))),
			"",
			r.theme.Subtle.Render("Press Esc or Enter to close"),
		)
	} else {
		lines = append(lines,
			r.theme.Muted.Render(wrapTextPreserveIndent("Rewind conversation history to this checkpoint and restore the prompt into the composer.", innerW)),
		)
		if !r.isIsolatedWorktree {
			lines = append(lines, r.theme.Subtle.Render(truncateString("Note: Revert files too is disabled outside isolated worktrees.", innerW)))
		}
		lines = append(lines, "")

		keepBtn := r.theme.OptionNormal.Render("Revert and keep changes")
		if r.choice == rollbackChoiceKeepFiles {
			keepBtn = r.theme.OptionActive.Render("▸ Revert and keep changes")
		}

		var filesBtn string
		if !r.isIsolatedWorktree {
			filesBtn = r.theme.ComposerPillInactive.Render("× Revert files too (worktree only)")
		} else if r.choice == rollbackChoiceRevertFiles {
			filesBtn = r.theme.OptionDanger.Render("▸ Revert files too")
		} else {
			filesBtn = r.theme.OptionNormal.Render("Revert files too")
		}

		cancelBtn := r.theme.OptionNormal.Render("Cancel")
		if r.choice == rollbackChoiceCancel {
			cancelBtn = r.theme.OptionActive.Render("▸ Cancel")
		}

		lines = append(lines,
			truncateString(keepBtn, innerW),
			truncateString(filesBtn, innerW),
			truncateString(cancelBtn, innerW),
			"",
			r.theme.Subtle.Render(truncateString("↑/↓/Tab select · Enter confirm · Esc cancel", innerW)),
		)
	}
	rendered := r.theme.ModalBox.Padding(0, 1).Width(max(boxW-2, 16)).Render(strings.Join(lines, "\n"))
	return clampRenderedBox(rendered, maxWidth, maxHeight)
}

type renameThreadModal struct {
	theme    Theme
	threadID domain.ThreadID
	input    textinput.Model
}

func newRenameThreadModal(theme Theme) renameThreadModal {
	ti := textinput.New()
	ti.Placeholder = "Thread title..."
	ti.Prompt = ""
	ti.CharLimit = 120
	return renameThreadModal{
		theme: theme,
		input: ti,
	}
}

func (m *renameThreadModal) Open(threadID domain.ThreadID, currentTitle string) tea.Cmd {
	m.threadID = threadID
	m.input.SetValue(currentTitle)
	m.input.CursorEnd()
	return m.input.Focus()
}

func (m *renameThreadModal) Update(msg tea.KeyMsg) (newTitle string, submitted bool, closed bool, cmd tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.input.Blur()
		return "", false, true, nil
	case "enter":
		title := strings.TrimSpace(m.input.Value())
		m.input.Blur()
		if title == "" {
			return "", false, true, nil
		}
		return title, true, true, nil
	default:
		m.input, cmd = m.input.Update(msg)
		return "", false, false, cmd
	}
}

func (m renameThreadModal) View(maxWidth, maxHeight int) string {
	boxW := min(max(maxWidth-4, 34), 60)
	if boxW > maxWidth {
		boxW = max(maxWidth, 20)
	}
	innerW := max(boxW-6, 18)
	m.input.Width = max(innerW-2, 10)

	lines := []string{
		m.theme.ModalTitle.Render("RENAME THREAD"),
		"",
		truncateString(m.input.View(), innerW),
		"",
		m.theme.Subtle.Render(truncateString("Enter save · Esc cancel", innerW)),
	}
	rendered := m.theme.ModalBox.Padding(0, 1).Width(max(boxW-2, 16)).Render(strings.Join(lines, "\n"))
	return clampRenderedBox(rendered, maxWidth, maxHeight)
}

type deleteConfirmModal struct {
	theme       Theme
	threadID    domain.ThreadID
	threadTitle string
}

func (d deleteConfirmModal) Update(msg tea.KeyMsg) (confirmed bool, closed bool) {
	switch msg.String() {
	case "esc", "n", "q":
		return false, true
	case "enter", "y":
		return true, true
	}
	return false, false
}

func (d deleteConfirmModal) View(maxWidth, maxHeight int) string {
	boxW := min(max(maxWidth-4, 34), 60)
	if boxW > maxWidth {
		boxW = max(maxWidth, 20)
	}
	innerW := max(boxW-6, 18)

	title := d.threadTitle
	if strings.TrimSpace(title) == "" {
		title = string(d.threadID)
	}
	lines := []string{
		d.theme.ModalTitle.Render("DELETE THREAD"),
		"",
		d.theme.Bold.Render(truncateString(title, innerW)),
		d.theme.Muted.Render(wrapTextPreserveIndent("This permanently removes the thread and its local history from xocode.", innerW)),
		"",
		truncateString(d.theme.OptionDanger.Render("[Enter / y] Delete")+"  "+d.theme.OptionNormal.Render("[Esc / n] Cancel"), innerW),
	}
	rendered := d.theme.ModalBox.Padding(0, 1).Width(max(boxW-2, 16)).Render(strings.Join(lines, "\n"))
	return clampRenderedBox(rendered, maxWidth, maxHeight)
}

type helpModal struct {
	theme    Theme
	viewport viewport.Model
	width    int
	height   int
}

func newHelpModal(theme Theme) helpModal {
	vp := viewport.New(60, 16)
	vp.MouseWheelEnabled = true
	return helpModal{
		theme:    theme,
		viewport: vp,
	}
}

func (h *helpModal) Open(maxWidth, maxHeight int) {
	h.Resize(maxWidth, maxHeight)
	h.viewport.GotoTop()
}

func (h *helpModal) Resize(maxWidth, maxHeight int) {
	boxW := min(max(maxWidth-4, 36), 78)
	if boxW > maxWidth {
		boxW = max(maxWidth, 20)
	}
	boxH := min(max(maxHeight-2, 8), 32)
	if boxH > maxHeight {
		boxH = max(maxHeight, 6)
	}
	h.width = boxW
	h.height = boxH

	innerW := max(boxW-6, 18)
	vpH := max(boxH-6, 3)
	h.viewport.Width = innerW
	h.viewport.Height = vpH
	h.viewport.SetContent(h.buildContent(innerW))
}

func (h *helpModal) Update(msg tea.KeyMsg) (closed bool, cmd tea.Cmd) {
	switch msg.String() {
	case "esc", "?", "q", "enter":
		return true, nil
	case "g":
		h.viewport.GotoTop()
		return false, nil
	case "G":
		h.viewport.GotoBottom()
		return false, nil
	}
	h.viewport, cmd = h.viewport.Update(msg)
	return false, cmd
}

func (h helpModal) buildContent(innerW int) string {
	row := func(keys, desc string) string {
		left := fmt.Sprintf("  %-20s ", keys)
		rem := max(innerW-visualWidth(left), 8)
		return h.theme.Bold.Render(left) + h.theme.Muted.Render(truncateString(desc, rem))
	}

	lines := []string{
		h.theme.SectionHeader.Render("Navigation & Layout"),
		row("Ctrl+K / Ctrl+P", "Command palette (fuzzy jump)"),
		row("Ctrl+N", "Instant new draft thread"),
		row("Ctrl+Shift+N", "Full New Thread modal (branch, base ref)"),
		row("Ctrl+B", "Toggle left Inbox sidebar"),
		row("Ctrl+D", "Toggle right Diff / Inspector panel"),
		row("Tab / Shift+Tab", "Cycle pane focus (outside composer)"),
		row("F6 / Shift+F6", "Cycle pane focus from anywhere"),
		row("Ctrl+E", "Expand / collapse work groups & tools"),
		row("Ctrl+A", "Focus pending approval / question"),
		row("?", "Toggle this scrollable help overlay"),
		row("Ctrl+C / Ctrl+Q", "Interrupt active run / Quit"),
		"",
		h.theme.SectionHeader.Render("Composer & Runtime"),
		row("Shift+Tab", "Toggle Plan mode (default <-> plan)"),
		row("Ctrl+O / Alt+M", "Open unified Model / Provider / Permissions picker"),
		row("Alt+E / Alt+A", "Open picker straight to Effort / Permissions"),
		row("Alt+W", "Toggle Local vs New Worktree (draft mode)"),
		row("Alt+Enter / Ctrl+Enter", "Send alternate follow-up (Steer <-> Queue)"),
		row("Ctrl+J", "Insert newline"),
		row("Up / Down (empty)", "Recall previous sent prompts"),
		row("Ctrl+S", "Stash or restore composer draft"),
		row("Alt+S / Ctrl+Shift+Enter", "Promote oldest queued run to steer"),
		row("Alt+Up / Alt+X", "Edit or cancel latest queued run"),
		"",
		h.theme.SectionHeader.Render("Sidebar (Inbox)"),
		row("p / s / u (Ctrl+Z)", "Pin / Settle / Undo (5s)"),
		row("r / d / a / A", "Rename / Delete (confirm) / Archive / Show archived"),
		row("g / n / N / /", "Inbox vs Projects / Draft / Modal / Filter"),
		"",
		h.theme.SectionHeader.Render("Timeline & Diff Panel"),
		row("n / p / j / k + Enter", "Select and toggle work group or open turn diff"),
		row("1 / 2 / 3 (plan)", "Implement Plan / Worktree / Refine Plan"),
		row("s / [ / ] (Diff)", "Switch Diff source (Turn / Uncommitted / Branch / Commits)"),
		row("z / r (Diff)", "Maximize Diff / Edit from here rollback modal"),
		"",
		h.theme.SectionHeader.Render("Slash Commands"),
	}
	for _, spec := range slashCatalog {
		lines = append(lines, row(spec.usage, spec.desc))
	}
	return strings.Join(lines, "\n")
}

func (h helpModal) View(maxWidth, maxHeight int) string {
	h.Resize(maxWidth, maxHeight)
	innerW := max(h.width-6, 18)

	scrollPct := fmt.Sprintf("%d%%", int(h.viewport.ScrollPercent()*100))
	header := alignLeftRight(
		h.theme.ModalTitle.Render("XOCODE SHORTCUTS & SLASH COMMANDS"),
		h.theme.Subtle.Render(scrollPct),
		innerW,
	)
	footer := h.theme.Subtle.Render(truncateString("↑/↓/PgUp/PgDn scroll · Esc or ? close", innerW))
	body := strings.Join([]string{header, "", h.viewport.View(), "", footer}, "\n")
	rendered := h.theme.ModalBox.Padding(0, 1).Width(max(h.width-2, 16)).Render(body)
	return clampRenderedBox(rendered, maxWidth, maxHeight)
}

func clampRenderedBox(rendered string, maxWidth, maxHeight int) string {
	clipped := clipLinesToWidth(rendered, maxWidth)
	lines := strings.Split(clipped, "\n")
	if maxHeight > 0 && len(lines) > maxHeight {
		lines = lines[:maxHeight]
	}
	return strings.Join(lines, "\n")
}

func renderCenteredOverlay(base string, overlay string, width, height int) string {
	if width <= 0 || height <= 0 {
		return overlay
	}
	_ = base
	clamped := clampRenderedBox(overlay, width, height)
	placed := lipgloss.Place(
		width,
		height,
		lipgloss.Center,
		lipgloss.Center,
		clamped,
		lipgloss.WithWhitespaceChars(" "),
	)
	return clampRenderedBox(placed, width, height)
}
