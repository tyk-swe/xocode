package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/bubbles/textinput"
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
	ntFieldRuntimeMode
	ntFieldInteractionMode
	ntFieldWorktree
	ntFieldBranch
	ntFieldCount
)

// newThreadModal manages the Ctrl+N quick thread creation dialog.
type newThreadModal struct {
	theme Theme

	projects  []domain.Project
	providers []provider.ProbeResult

	focusIdx           newThreadField
	projectIdx         int
	providerIdx        int
	modelIdx           int
	runtimeModeIdx     int
	interactionModeIdx int
	useWorktree        bool

	titleInput  textinput.Model
	branchInput textinput.Model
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

	return newThreadModal{
		theme:       theme,
		titleInput:  ti,
		branchInput: bi,
	}
}

func (m *newThreadModal) Open(
	projects []domain.Project,
	providers []provider.ProbeResult,
	defaultProjectID domain.ProjectID,
	prefillTitle string,
	worktree bool,
	branch string,
) tea.Cmd {
	m.projects = append([]domain.Project(nil), projects...)
	m.providers = append([]provider.ProbeResult(nil), providers...)
	m.focusIdx = ntFieldTitle
	m.projectIdx = 0
	for i, p := range m.projects {
		if p.ID == defaultProjectID {
			m.projectIdx = i
			break
		}
	}
	m.providerIdx = 0
	for i, p := range m.providers {
		if p.Available {
			m.providerIdx = i
			break
		}
	}
	m.modelIdx = 0
	m.runtimeModeIdx = 0
	m.interactionModeIdx = 0
	m.useWorktree = worktree
	if !worktree && len(m.projects) > 0 && m.projects[m.projectIdx].DefaultUseWorktree {
		m.useWorktree = true
	}

	m.titleInput.SetValue(prefillTitle)
	m.branchInput.SetValue(branch)
	m.syncProviderDefaults()
	return m.focusField(m.focusIdx)
}

func (m *newThreadModal) syncProviderDefaults() {
	m.modelIdx = 0
	m.runtimeModeIdx = 0
	m.interactionModeIdx = 0
	if p, ok := m.selectedProvider(); ok && p.DefaultModel != "" {
		for i, mod := range p.Models {
			if mod.ID == p.DefaultModel {
				m.modelIdx = i
				break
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

func (m *newThreadModal) availableModels() []string {
	p, ok := m.selectedProvider()
	if !ok {
		return []string{"default"}
	}
	out := make([]string, 0, len(p.Models)+1)
	for _, mod := range p.Models {
		if mod.ID != "" {
			out = append(out, mod.ID)
		}
	}
	if len(out) == 0 {
		if p.DefaultModel != "" {
			out = append(out, p.DefaultModel)
		} else {
			out = append(out, "default")
		}
	}
	return out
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

func (m *newThreadModal) focusField(f newThreadField) tea.Cmd {
	m.focusIdx = f
	m.titleInput.Blur()
	m.branchInput.Blur()
	switch f {
	case ntFieldTitle:
		return m.titleInput.Focus()
	case ntFieldBranch:
		return m.branchInput.Focus()
	default:
		return nil
	}
}

func (m *newThreadModal) Update(msg tea.KeyMsg) (submit *CreateThreadInput, cancel bool, cmd tea.Cmd) {
	switch msg.String() {
	case "esc":
		return nil, true, nil
	case "tab", "down":
		next := (m.focusIdx + 1) % ntFieldCount
		if next == ntFieldBranch && !m.useWorktree {
			next = (next + 1) % ntFieldCount
		}
		return nil, false, m.focusField(next)
	case "shift+tab", "up":
		prev := (m.focusIdx + ntFieldCount - 1) % ntFieldCount
		if prev == ntFieldBranch && !m.useWorktree {
			prev = (prev + ntFieldCount - 1) % ntFieldCount
		}
		return nil, false, m.focusField(prev)
	case "enter":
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
		models := m.availableModels()
		if len(models) > 0 {
			switch msg.String() {
			case "left", "h":
				m.modelIdx = (m.modelIdx + len(models) - 1) % len(models)
			case "right", "l", " ":
				m.modelIdx = (m.modelIdx + 1) % len(models)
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
	models := m.availableModels()
	modelID := models[clampInt(m.modelIdx, 0, len(models)-1)]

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
		},
		RuntimeMode:     rMode,
		InteractionMode: iMode,
		UseWorktree:     m.useWorktree,
		Branch:          strings.TrimSpace(m.branchInput.Value()),
	}
}

func (m newThreadModal) View(maxWidth int) string {
	boxW := min(max(maxWidth-6, 36), 66)
	innerW := max(boxW-6, 24)
	m.titleInput.Width = max(innerW-16, 12)
	m.branchInput.Width = max(innerW-16, 12)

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
			provLabel += " [unavailable]"
		}
	}

	models := m.availableModels()
	modelLabel := models[clampInt(m.modelIdx, 0, len(models)-1)]
	rModes := m.availableRuntimeModes()
	rModeLabel := string(rModes[clampInt(m.runtimeModeIdx, 0, len(rModes)-1)])
	iModes := m.availableInteractionModes()
	iModeLabel := string(iModes[clampInt(m.interactionModeIdx, 0, len(iModes)-1)])

	wtLabel := "[ ] off"
	if m.useWorktree {
		wtLabel = "[x] enabled (--worktree)"
	}

	rows := []string{
		m.theme.ModalTitle.Render("NEW THREAD"),
		"",
		m.renderRow(ntFieldProject, "Project", "◀ "+projLabel+" ▶", innerW),
		m.renderRow(ntFieldTitle, "Title", m.titleInput.View(), innerW),
		m.renderRow(ntFieldProvider, "Provider", "◀ "+provLabel+" ▶", innerW),
		m.renderRow(ntFieldModel, "Model", "◀ "+modelLabel+" ▶", innerW),
		m.renderRow(ntFieldRuntimeMode, "Runtime", "◀ "+rModeLabel+" ▶", innerW),
		m.renderRow(ntFieldInteractionMode, "Interact", "◀ "+iModeLabel+" ▶", innerW),
		m.renderRow(ntFieldWorktree, "Worktree", wtLabel, innerW),
	}
	if m.useWorktree {
		rows = append(rows, m.renderRow(ntFieldBranch, "Branch", m.branchInput.View(), innerW))
	}
	rows = append(rows, "", m.theme.Subtle.Render("Tab/↑/↓ move · ←/→/Space change · Enter create · Esc cancel"))

	return m.theme.ModalBox.Width(boxW).Render(strings.Join(rows, "\n"))
}

func (m newThreadModal) renderRow(field newThreadField, label, val string, width int) string {
	lbl := fmt.Sprintf("%-10s", label+":")
	if m.focusIdx == field {
		return m.theme.OptionActive.Render("▸ "+lbl) + " " + val
	}
	return m.theme.Muted.Render("  "+lbl) + " " + truncateString(val, max(width-14, 10))
}

// rollbackModal confirms a coordinated checkpoint rollback and enforces capability honesty.
type rollbackModal struct {
	theme       Theme
	threadID    domain.ThreadID
	checkpoint  domain.Checkpoint
	canRollback bool
}

func (r rollbackModal) View(maxWidth int) string {
	boxW := min(max(maxWidth-6, 36), 64)
	innerW := max(boxW-6, 24)
	sha := r.checkpoint.CommitSHA
	if len(sha) > 10 {
		sha = sha[:10]
	}

	lines := []string{
		r.theme.ModalTitle.Render("COORDINATED ROLLBACK"),
		"",
		r.theme.Bold.Render(fmt.Sprintf("Target checkpoint: #%d (%s)", r.checkpoint.OrdinalWithinScope, sha)),
		r.theme.Muted.Render("Ref: " + truncateString(string(r.checkpoint.Ref), innerW-5)),
	}
	if r.checkpoint.FilesTotal != nil {
		lines = append(lines, r.theme.Muted.Render(fmt.Sprintf("Snapshot files: %d (+%d / -%d)",
			r.checkpoint.FilesTotal.Count, r.checkpoint.FilesTotal.Additions, r.checkpoint.FilesTotal.Deletions)))
	}
	lines = append(lines, "")

	if !r.canRollback {
		lines = append(lines,
			r.theme.ErrorCard.Width(innerW).Render("Provider does not support conversation rollback. Coordinated rollback is blocked before modifying workspace files."),
			"",
			r.theme.Subtle.Render("Press Esc to close"),
		)
	} else {
		lines = append(lines,
			r.theme.Muted.Render("This will rewind both the provider conversation and workspace files to this checkpoint."),
			"",
			r.theme.OptionDanger.Render("[Enter / y] Confirm Rollback")+"  "+r.theme.OptionNormal.Render("[Esc / n] Cancel"),
		)
	}
	return r.theme.ModalBox.Width(boxW).Render(strings.Join(lines, "\n"))
}

func renderHelpModal(theme Theme, maxWidth int) string {
	boxW := min(max(maxWidth-6, 42), 76)
	lines := []string{
		theme.ModalTitle.Render("XOCODE SHORTCUTS & SLASH COMMANDS"),
		"",
		theme.SectionHeader.Render("Navigation & Layout"),
		"  Ctrl+K / Ctrl+P   Open command palette",
		"  Ctrl+N            New thread modal",
		"  Ctrl+B            Toggle left sidebar",
		"  Ctrl+I            Toggle right inspector drawer",
		"  Ctrl+E            Expand/collapse tool-call outputs",
		"  Ctrl+A            Focus pending approval/question card",
		"  Tab / Shift+Tab   Cycle focus (Composer / Timeline / Sidebar / Inspector)",
		"  Ctrl+C / Ctrl+Q   Interrupt active run / Quit",
		"",
		theme.SectionHeader.Render("Slash Commands"),
	}
	for _, spec := range slashCatalog {
		lines = append(lines, fmt.Sprintf("  %-28s %s", spec.usage, theme.Muted.Render(spec.desc)))
	}
	lines = append(lines, "", theme.Subtle.Render("Press Esc or ? to close"))
	return theme.ModalBox.Width(boxW).Render(strings.Join(lines, "\n"))
}

func renderCenteredOverlay(base string, overlay string, width, height int) string {
	if width <= 0 || height <= 0 {
		return overlay
	}
	_ = base
	return lipgloss.Place(
		width,
		height,
		lipgloss.Center,
		lipgloss.Center,
		overlay,
		lipgloss.WithWhitespaceChars(" "),
	)
}
