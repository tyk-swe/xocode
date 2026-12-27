package tui

import (
	"cmp"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/app/choices"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/composer"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
)

const draftTitleLimit = 120

type draftState struct {
	Scratch         bool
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
	AdditionalDirs  []string
}

func (m Model) startDraft(projectID domain.ProjectID) (Model, tea.Cmd) {
	var closeSideCmd tea.Cmd
	if m.sideChat != nil {
		m, closeSideCmd = m.closeSideChat()
	}
	if p := m.findProject(projectID); p != nil && p.Scratch {
		next, cmd := m.scratchDraft("")
		return next, tea.Batch(closeSideCmd, cmd)
	}
	scan := m.enterDraftMode()
	m.resetDraftStateForProject(projectID)
	m.recalculateLayout()
	cmds := []tea.Cmd{closeSideCmd, scan, m.syncWorkspaceRoot(), m.loadWorkflowsCmd(projectID)}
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

func (m Model) scratchWorkspace() bool {
	if m.draftMode {
		return m.draft.Scratch
	}
	id := m.activeProjectID()
	i := slices.IndexFunc(m.projects, func(p domain.Project) bool { return p.ID == id })
	return i >= 0 && m.projects[i].Scratch
}

func (m Model) openWorktree() (Model, tea.Cmd) {
	if m.scratchWorkspace() {
		return m, m.setToast(toastError, "Scratch drafts cannot use worktrees")
	}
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
	if m.scratchWorkspace() {
		return m, m.setToast(toastError, "Scratch drafts cannot use worktrees")
	}
	var cmd tea.Cmd
	if !m.draftMode {
		m, cmd = m.startDraft(m.activeProjectID())
	}
	m.draft.UseWorktree, m.draft.Branch, m.draft.BaseRef = true, branch, base
	m.recalculateLayout()
	return m, cmd
}

func (m *Model) enterDraftMode() tea.Cmd {
	if m.diff != nil {
		*m = m.finishFeedback()
	}
	preservedProjectID := m.activeProjectID()
	*m = m.leaveThread()
	m.resetThreadViewState()
	m.toastText, m.editingQueuedRunID = "", ""
	m.draftMode, m.activeThreadID, m.activeProj, m.activeProjShell = true, "", nil, nil
	m.diff, m.commits = nil, nil
	m.bumpDomain(domainThreadProj | domainThreads | domainDiff)
	m.timeline = m.timeline.Clear()
	*m = m.syncComposerHistory(nil)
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
	project := m.findProject(projectID)
	selection := m.draftDefaults(project)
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
		ProviderID:      selection.InstanceID,
		Model:           selection.Model,
		Options:         selection.Options,
		RuntimeMode:     rtMode,
		InteractionMode: intMode,
		UseWorktree:     choices.Worktree(def.UseWorktree, project != nil && project.DefaultUseWorktree, nil),
	}
	m.syncDraftProviderDefaults()
	m.bumpDomain(domainThreadProj)
}

func (m Model) draftDefaults(project *domain.Project) domain.ModelSelection {
	ids := make([]domain.ProviderInstanceID, len(m.providers))
	available := make([]domain.ProviderInstanceID, 0, len(m.providers))
	for i, p := range m.providers {
		ids[i] = p.InstanceID
		if p.Available {
			available = append(available, p.InstanceID)
		}
	}
	return choices.DefaultModelWithAvailability(m.defaultConfig, project, ids, available)
}

func (m *Model) syncDraftProviderDefaults() {
	if len(m.providers) == 0 {
		return
	}
	if m.findProvider(m.draft.ProviderID) != nil {
		return
	}
	selection := m.draftDefaults(m.findProject(m.draft.ProjectID))
	m.draft.ProviderID, m.draft.Model, m.draft.Options = selection.InstanceID, selection.Model, selection.Options
	m.bumpDomain(domainThreadProj)
}

func (m Model) toggleDraftWorktree() (Model, tea.Cmd) {
	if m.scratchWorkspace() {
		return m, m.setToast(toastError, "Scratch drafts cannot use worktrees")
	}
	m.draft.UseWorktree = !m.draft.UseWorktree
	m.bumpDomain(domainThreadProj)
	m.recalculateLayout()
	return m, nil
}

func (m Model) submitDraftThread(draft composer.Draft, background bool) (Model, tea.Cmd) {
	projectID := cmp.Or(m.draft.ProjectID, m.activeProjectID())
	if projectID == "" && !m.draft.Scratch {
		m, _ = m.recover(restore{draft: draft}, nil)
		openKey := cmp.Or(m.registry().ShortcutFor(keymap.OpenProject), "/open")
		return m, m.setToast(toastError, "No project registered · run /project add [path] or "+openKey)
	}
	text := strings.TrimSpace(draft.Text())
	input := CreateThreadInput{
		Scratch:       m.draft.Scratch,
		ProjectID:     projectID,
		Title:         cmp.Or(m.draft.Title, choices.Title(text, draft.Files())),
		GenerateTitle: m.draft.Title == "",
		ModelSelection: domain.ModelSelection{
			InstanceID: m.draft.ProviderID,
			Model:      m.draft.Model,
			Options:    cloneOptionMap(m.draft.Options),
		},
		RuntimeMode:     m.draft.RuntimeMode,
		InteractionMode: m.draft.InteractionMode,
		UseWorktree:     m.draft.UseWorktree,
		WorktreeSet:     true,
		AdditionalDirs:  slices.Clone(m.draft.AdditionalDirs),
		InitialMessage:  text,
		AttachmentPaths: draft.Files(),
	}
	if input.UseWorktree {
		input.Branch, input.BaseRef = m.draft.Branch, m.draft.BaseRef
	}
	if background {
		m.draftMode = true
		m.drafts++
		m.draft.Title = ""
		m.draft.Branch = ""
		m.draft.AdditionalDirs = nil
		m.recalculateLayout()
	}
	origin := m.origin()
	return m, m.createThreadCmd(input, restore{draft: draft, origin: origin, hasOrigin: true, label: input.Title}, background)
}

func (m Model) scratchDraft(title string) (Model, tea.Cmd) {
	m.enterDraftMode()
	m.resetDraftStateForProject("")
	m.draft.Scratch, m.draft.UseWorktree, m.draft.Title = true, false, title
	m.bumpDomain(domainThreadProj)
	m.recalculateLayout()
	return m, m.syncWorkspaceRoot()
}
