package tui

import (
	"cmp"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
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
	form, cmd := dialog.NewForm(m.palette, "New worktree", "use worktree", []dialog.Field{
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
	m.resetThreadViewState()
	m.toastText, m.editingQueuedRunID = "", ""
	m.draftMode, m.activeThreadID, m.activeProj = true, "", nil
	m.diff, m.commits = nil, nil
	m.timeline = m.timeline.Clear()
	m.composer = m.composer.StashDraft().SeedHistory(nil)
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
	var opts map[string]any
	if def.Effort != "" || def.FastMode {
		opts = make(map[string]any, 2)
		if def.Effort != "" {
			opts["effort"] = def.Effort
		}
		if def.FastMode {
			opts["fastMode"] = true
		}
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
	if proj := m.findProject(projectID); proj != nil {
		if sel := proj.DefaultModelSelection; sel != nil {
			m.draft.ProviderID = cmp.Or(sel.InstanceID, m.draft.ProviderID)
			m.draft.Model = cmp.Or(sel.Model, m.draft.Model)
			if len(sel.Options) > 0 {
				m.draft.Options = cloneOptionMap(sel.Options)
			}
		}
		if proj.DefaultUseWorktree {
			m.draft.UseWorktree = true
		}
	}
	if last := m.lastPickedSelection; last != nil {
		m.draft.ProviderID = cmp.Or(last.ProviderID, m.draft.ProviderID)
		m.draft.Model = cmp.Or(last.Model, m.draft.Model)
		m.draft.Options = cloneOptionMap(last.Options)
		if domain.ValidRuntimeMode(last.RuntimeMode) {
			m.draft.RuntimeMode = last.RuntimeMode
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
		if i := slices.IndexFunc(m.providers, func(p provider.ProbeResult) bool { return p.Available }); i >= 0 {
			prov = &m.providers[i]
		} else {
			prov = &m.providers[0]
		}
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
	return m, nil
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
	projectID := cmp.Or(m.draft.ProjectID, m.activeProjectID())
	if projectID == "" {
		m = m.recover(restore{draft: draft})
		return m, m.setToast(toastError, "No project registered · run /project add [path] or press ctrl+o")
	}
	text := strings.TrimSpace(draft.Text())
	input := CreateThreadInput{
		ProjectID:     projectID,
		Title:         cmp.Or(m.draft.Title, deriveTitleFromPrompt(text)),
		GenerateTitle: m.draft.Title == "",
		ModelSelection: domain.ModelSelection{
			InstanceID: m.draft.ProviderID,
			Model:      m.draft.Model,
			Options:    cloneOptionMap(m.draft.Options),
		},
		RuntimeMode:     m.draft.RuntimeMode,
		InteractionMode: m.draft.InteractionMode,
		UseWorktree:     m.draft.UseWorktree,
		InitialMessage:  text,
		AttachmentPaths: draft.Files(),
	}
	if input.UseWorktree {
		input.Branch, input.BaseRef = m.draft.Branch, m.draft.BaseRef
	}
	return m, m.createThreadCmd(input, restore{draft: draft})
}
