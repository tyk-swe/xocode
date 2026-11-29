package tui

import (
	"cmp"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/composer"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
)

const draftTitleLimit = 120

type draftState struct {
	ProjectID       domain.ProjectID
	Title           string
	ProviderID      domain.ProviderInstanceID
	Model           string
	Options         map[string]any
	RuntimeMode     domain.RuntimeMode
	InteractionMode domain.InteractionMode
	UseWorktree     bool
	Branch          string
	BaseRef         string
}

type sessionModelSelection struct {
	ProviderID  domain.ProviderInstanceID
	Model       string
	Options     map[string]any
	RuntimeMode domain.RuntimeMode
}

func (m Model) startDraft(projectID domain.ProjectID) (Model, tea.Cmd) {
	scan := m.enterDraftMode()
	m.resetDraftStateForProject(projectID)
	m.recalculateLayout()
	cmds := []tea.Cmd{scan, m.syncWorkspaceRoot(), m.loadWorkflowsCmd(projectID)}
	if wd := m.activeWorkspaceDir(); wd != "" {
		cmds = append(cmds, m.loadGitStatusCmd(wd))
	}
	return m, tea.Batch(cmds...)
}

func (m Model) newThread(title string) (Model, tea.Cmd) {
	next, cmd := m.startDraft(m.activeProjectID())
	if runes := []rune(title); len(runes) > draftTitleLimit {
		title = string(runes[:draftTitleLimit])
	}
	next.draft.Title = title
	next.recalculateLayout()
	return next, cmd
}

func (m Model) openWorktree() (Model, tea.Cmd) {
	var branch, base string
	if m.draftMode {
		branch, base = m.draft.Branch, m.draft.BaseRef
	}
	form, cmd := dialog.NewForm(m.theme.Palette, "New worktree", "use worktree", []dialog.Field{
		{Label: "Branch", Value: branch, Placeholder: "auto"},
		{Label: "Base ref", Value: base, Placeholder: "current HEAD"},
	}, func(values []string) intent {
		return func(m Model) (Model, tea.Cmd) { return m.useWorktree(values[0], values[1]) }
	})
	return m.pushDialog(form), cmd
}

func (m Model) useWorktree(branch, base string) (Model, tea.Cmd) {
	var cmd tea.Cmd
	if !m.draftMode {
		m, cmd = m.startDraft(m.activeProjectID())
	}
	m.draft.UseWorktree, m.draft.Branch, m.draft.BaseRef = true, branch, base
	m.recalculateLayout()
	return m, cmd
}

func (m *Model) enterDraftMode() tea.Cmd {
	preservedProjectID := m.activeProjectID()
	m.sidebar, m.sidebarScroll = min(m.sidebar, sidebarHidden), 0
	m.git, m.modified = gitState{}, modifiedFiles{}
	m.loadingThread = false
	m.toastText = ""
	m.composer = m.composer.StashDraft()
	m.draftMode = true
	m.activeThreadID = ""
	m.activeProj = nil
	m.editingQueuedRunID = ""
	m.diff, m.commits = nil, nil
	m.timeline = m.timeline.Clear()
	m.composer = m.composer.SeedHistory(nil)
	m.drafts++
	m.resetDraftStateForProject(preservedProjectID)
	scan := m.syncWorkspaceRoot()
	m.recalculateLayout()
	return scan
}

func (m *Model) resetDraftState() {
	m.resetDraftStateForProject(m.activeProjectID())
}

func (m *Model) resetDraftStateForProject(projectID domain.ProjectID) {
	def := m.defaultConfig.Defaults
	opts := make(map[string]any)
	if def.Effort != "" {
		opts["effort"] = def.Effort
	}
	if def.FastMode {
		opts["fastMode"] = true
	}
	if len(opts) == 0 {
		opts = nil
	}
	rtMode := def.RuntimeMode
	if !domain.ValidRuntimeMode(rtMode) {
		rtMode = domain.DefaultRuntimeMode
	}
	intMode := def.InteractionMode
	if !domain.ValidInteractionMode(intMode) {
		intMode = domain.DefaultInteractionMode
	}
	m.draft = draftState{
		ProjectID:       projectID,
		ProviderID:      def.Provider,
		Model:           def.Model,
		Options:         opts,
		RuntimeMode:     rtMode,
		InteractionMode: intMode,
		UseWorktree:     def.UseWorktree,
	}
	if proj := m.findProject(m.draft.ProjectID); proj != nil {
		if proj.DefaultModelSelection != nil {
			if proj.DefaultModelSelection.InstanceID != "" {
				m.draft.ProviderID = proj.DefaultModelSelection.InstanceID
			}
			if proj.DefaultModelSelection.Model != "" {
				m.draft.Model = proj.DefaultModelSelection.Model
			}
			if len(proj.DefaultModelSelection.Options) > 0 {
				m.draft.Options = cloneOptionMap(proj.DefaultModelSelection.Options)
			}
		}
		if proj.DefaultRuntimeMode != "" {
			m.draft.RuntimeMode = proj.DefaultRuntimeMode
		}
		if proj.DefaultUseWorktree {
			m.draft.UseWorktree = true
		}
	}
	if m.lastPickedSelection != nil {
		if m.lastPickedSelection.ProviderID != "" {
			m.draft.ProviderID = m.lastPickedSelection.ProviderID
		}
		if m.lastPickedSelection.Model != "" {
			m.draft.Model = m.lastPickedSelection.Model
		}
		m.draft.Options = cloneOptionMap(m.lastPickedSelection.Options)
		if domain.ValidRuntimeMode(m.lastPickedSelection.RuntimeMode) {
			m.draft.RuntimeMode = m.lastPickedSelection.RuntimeMode
		}
	}
	m.syncDraftProviderDefaults()
}

func (m *Model) syncDraftProviderDefaults() {
	if len(m.providers) == 0 {
		return
	}
	prov := m.findProvider(m.draft.ProviderID)
	if prov == nil {
		for i := range m.providers {
			if m.providers[i].Available {
				prov = &m.providers[i]
				break
			}
		}
	}
	if prov == nil {
		prov = &m.providers[0]
	}
	if m.draft.ProviderID == "" || m.findProvider(m.draft.ProviderID) == nil {
		m.draft.ProviderID = prov.InstanceID
	}
	if m.draft.Model == "" {
		if prov.DefaultModel != "" {
			m.draft.Model = prov.DefaultModel
		} else if len(prov.Models) > 0 {
			m.draft.Model = prov.Models[0].ID
		}
	}
	if !prov.Capabilities.SupportsRuntimeMode(m.draft.RuntimeMode) && len(prov.Capabilities.RuntimePolicy.SupportedRuntimeModes) > 0 {
		m.draft.RuntimeMode = prov.Capabilities.RuntimePolicy.SupportedRuntimeModes[0]
	}
}

func (m Model) toggleDraftWorktree() (Model, tea.Cmd) {
	m.draft.UseWorktree = !m.draft.UseWorktree
	m.recalculateLayout()
	label := "Local checkout"
	if m.draft.UseWorktree {
		label = "New isolated worktree"
	}
	return m, m.setToast(toastInfo, "Workspace mode: "+label)
}

func (m *Model) rememberSessionSelection(
	provID domain.ProviderInstanceID,
	model string,
	opts map[string]any,
	rtMode domain.RuntimeMode,
) {
	if provID == "" && strings.TrimSpace(model) == "" {
		return
	}
	if !domain.ValidRuntimeMode(rtMode) {
		if m.lastPickedSelection != nil && domain.ValidRuntimeMode(m.lastPickedSelection.RuntimeMode) {
			rtMode = m.lastPickedSelection.RuntimeMode
		} else {
			rtMode = m.draft.RuntimeMode
		}
	}
	m.lastPickedSelection = &sessionModelSelection{
		ProviderID:  provID,
		Model:       strings.TrimSpace(model),
		Options:     cloneOptionMap(opts),
		RuntimeMode: rtMode,
	}
}

func (m Model) submitDraftThread(draft composer.Draft) (Model, tea.Cmd) {
	text := strings.TrimSpace(draft.Text())
	input := CreateThreadInput{
		ProjectID: m.draft.ProjectID,
		Title:     cmp.Or(m.draft.Title, deriveTitleFromPrompt(text)),
		ModelSelection: domain.ModelSelection{
			InstanceID: m.draft.ProviderID,
			Model:      m.draft.Model,
			Options:    cloneOptionMap(m.draft.Options),
		},
		RuntimeMode:     m.draft.RuntimeMode,
		InteractionMode: m.draft.InteractionMode,
		UseWorktree:     m.draft.UseWorktree,
		InitialMessage:  text,
	}
	if input.UseWorktree {
		input.Branch, input.BaseRef = m.draft.Branch, m.draft.BaseRef
	}
	if input.ProjectID == "" {
		input.ProjectID = m.activeProjectID()
	}
	return m, m.createThreadCmd(input, restore{draft: draft})
}
