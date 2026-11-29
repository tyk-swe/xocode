package tui

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type FocusPane int

const (
	FocusComposer FocusPane = iota
	FocusTimeline
	FocusSidebar
	FocusInspector
	FocusRuntimeRequest
)

type OverlayKind int

const (
	OverlayNone OverlayKind = iota
	OverlayPalette
	OverlayNewThread
	OverlayHelp
	OverlayRollbackConfirm
	OverlayModelPicker
	OverlayRenameThread
	OverlayDeleteConfirm
)

type toastKind int

const (
	toastInfo toastKind = iota
	toastSuccess
	toastError
)

type subState struct {
	mu    sync.Mutex
	ch    <-chan Event
	unsub func()
}

func (s *subState) set(ch <-chan Event, unsub func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unsub != nil {
		s.unsub()
	}
	s.ch = ch
	s.unsub = unsub
}

func (s *subState) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unsub != nil {
		s.unsub()
		s.unsub = nil
	}
	s.ch = nil
}

func (s *subState) channel() <-chan Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ch
}

type Model struct {
	backend       Backend
	ctx           context.Context
	theme         Theme
	sub           *subState
	defaultConfig config.Config

	initialProject domain.ProjectID

	width               int
	height              int
	showSidebar         bool
	showInspector       bool
	diffMaximized       bool
	inboxReturnFocus    FocusPane
	focus               FocusPane
	overlay             OverlayKind
	toastText           string
	toastLevel          toastKind
	toastID             int
	loadingSnapshot     bool
	loadingThread       bool
	discoveringModels   bool
	subscriptionStarted bool
	spinnerActive       bool

	// Draft thread & queue editing state
	draftMode           bool
	draft               draftState
	lastPickedSelection *sessionModelSelection
	editingQueuedRunID  domain.RunID
	lastSidebarUndo     *sidebarUndoAction

	// Mouse hit-testing regions
	wordmarkRect     paneRect
	popupRect        paneRect
	queueRect        paneRect
	sidebarRect      paneRect
	timelineRect     paneRect
	inspectorRect    paneRect
	composerRect     paneRect
	modelPillRect    paneRect
	permPillRect     paneRect
	planPillRect     paneRect
	worktreePillRect paneRect

	// Domain state
	projects        []domain.Project
	threads         []domain.ThreadShell
	archivedThreads []domain.ThreadShell
	providers       []provider.ProbeResult
	activeThreadID  domain.ThreadID
	activeProj      *domain.ThreadProjection
	workflows       []WorkflowOverview

	// Child pane & overlay models
	sidebar     sidebarModel
	timeline    timelineModel
	inspector   inspectorModel
	composer    composerModel
	newModal    newThreadModal
	rollback    rollbackModal
	renameModal renameThreadModal
	deleteModal deleteConfirmModal
	helpModal   helpModal
	modelPicker modelPickerModel
	palette     paletteModel
}

func NewModel(backend Backend, opts ...Option) Model {
	cfg := modelConfig{
		ctx: context.Background(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	theme := DefaultTheme()
	if cfg.hasTheme {
		theme = cfg.theme
	}

	defCfg := config.DefaultConfig("")
	if backend != nil {
		defCfg = backend.DefaultConfig()
	}

	m := Model{
		backend:           backend,
		ctx:               cfg.ctx,
		theme:             theme,
		sub:               &subState{},
		defaultConfig:     defCfg,
		initialProject:    cfg.initialProject,
		activeThreadID:    cfg.initialThread,
		width:             120,
		height:            36,
		discoveringModels: backend != nil,
		focus:             FocusComposer,
		overlay:           OverlayNone,
		sidebar:           newSidebarModel(theme),
		timeline:          newTimelineModel(theme),
		inspector:         newInspectorModel(theme),
		composer:          newComposerModel(theme),
		newModal:          newNewThreadModal(theme),
		renameModal:       newRenameThreadModal(theme),
		helpModal:         newHelpModal(theme),
		modelPicker:       newModelPickerModel(theme),
		palette:           newPaletteModel(theme),
	}
	m.resetDraftState()
	m.recalculateLayout()
	return m
}

func Run(ctx context.Context, backend Backend, opts ...Option) error {
	if ctx == nil {
		ctx = context.Background()
	}
	allOpts := append([]Option{WithContext(ctx)}, opts...)
	m := NewModel(backend, allOpts...)
	defer m.Close()

	prog := tea.NewProgram(m, programOptions(ctx, os.Environ())...)
	_, err := prog.Run()
	return err
}

func programOptions(ctx context.Context, environ uv.Environ) []tea.ProgramOption {
	base := []tea.ProgramOption{tea.WithContext(ctx), tea.WithEnvironment(environ)}
	colorTerm := strings.ToLower(environ.Getenv("COLORTERM"))
	advertised := colorTerm == "truecolor" || colorTerm == "24bit"
	gnuScreen := strings.HasPrefix(environ.Getenv("TERM"), "screen") && environ.Getenv("TERM_PROGRAM") != "tmux"
	if !advertised || gnuScreen || environ.Getenv("NO_COLOR") != "" {
		return base
	}
	return append(base, tea.WithColorProfile(colorprofile.TrueColor))
}

func (m Model) Close() {
	if m.sub != nil {
		m.sub.close()
	}
}

func (m Model) ActiveThreadID() domain.ThreadID {
	return m.activeThreadID
}

func (m Model) ActiveProjection() *domain.ThreadProjection {
	return m.activeProj
}

func (m Model) Focus() FocusPane {
	return m.focus
}

func (m Model) Overlay() OverlayKind {
	return m.overlay
}

func (m Model) IsDraftMode() bool {
	return m.draftMode
}

func (m Model) Init() tea.Cmd {
	if m.backend == nil {
		return nil
	}
	return tea.Batch(
		m.loadSnapshotCmd(),
		m.loadProvidersCmd(),
		m.discoverModelsCmd(),
		m.subscribeCmd(),
	)
}

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.handleResize(msg.Width, msg.Height)
		return m, nil

	case toastDismissMsg:
		if msg.id == m.toastID {
			m.toastText = ""
			m.recalculateLayout()
		}
		return m, nil

	case spinner.TickMsg:
		if m.timeline.HasActiveRun() {
			cmd := m.timeline.UpdateSpinner(msg)
			return m, cmd
		}
		m.spinnerActive = false
		return m, nil

	case snapshotLoadedMsg:
		m.loadingSnapshot = false
		if msg.err != nil {
			return m, m.setToast(toastError, "Failed to load state: "+msg.err.Error())
		}
		m.projects = msg.snapshot.Projects
		m.threads = msg.snapshot.Threads
		m.archivedThreads = msg.snapshot.ArchivedThreads
		m.sidebar.SetData(m.projects, m.threads, m.archivedThreads)

		var cmds []tea.Cmd
		if m.activeThreadID != "" {
			m.sidebar.SetActiveThread(m.activeThreadID)
			m.loadingThread = true
			cmds = append(cmds, m.loadThreadCmd(m.activeThreadID))
		} else if !m.draftMode {
			m.draftMode = true
			m.resetDraftState()
			m.recalculateLayout()
			cmds = append(cmds, m.setFocus(m.focus))
		}
		if pid := m.activeProjectID(); pid != "" {
			cmds = append(cmds, m.loadWorkflowsCmd(pid))
		}
		if wd := m.activeWorkspaceDir(); wd != "" {
			m.composer.SetWorkspaceRoot(wd)
			cmds = append(cmds, m.loadGitStatusCmd(wd))
		}
		return m, tea.Batch(cmds...)

	case providersLoadedMsg:
		if msg.err != nil {
			return m, m.setToast(toastError, "Provider probe failed: "+msg.err.Error())
		}
		m.providers = msg.providers
		m.syncDraftProviderDefaults()
		m.inspector.SetProjection(m.activeProj, m.activeProvider())
		if m.overlay == OverlayModelPicker {
			m.modelPicker.UpdateProviders(m.providers, m.discoveringModels)
		}
		m.recalculateLayout()
		return m, nil

	case modelsDiscoveredMsg:
		m.discoveringModels = false
		if len(msg.discovered) > 0 {
			m.providers = mergeDiscoveredProviders(m.providers, msg.discovered)
			m.syncDraftProviderDefaults()
			m.inspector.SetProjection(m.activeProj, m.activeProvider())
			m.recalculateLayout()
		}
		if m.overlay == OverlayModelPicker {
			m.modelPicker.UpdateProviders(m.providers, false)
		}
		return m, nil

	case threadLoadedMsg:
		if msg.threadID != m.activeThreadID || m.activeThreadID == "" {
			return m, nil
		}
		m.loadingThread = false
		if msg.err != nil {
			return m, m.setToast(toastError, "Failed to load thread: "+msg.err.Error())
		}
		return m.applyThreadProjection(msg.projection, true)

	case threadCreatedMsg:
		if msg.err != nil {
			return m, m.setToast(toastError, "Create thread failed: "+msg.err.Error())
		}
		toastCmd := m.setToast(toastSuccess, "Created thread: "+msg.projection.Thread.Title)
		m.draftMode = false
		m.activeThreadID = msg.projection.Thread.ID
		shell := domain.BuildThreadShell(msg.projection)
		m.threads = upsertShell(m.threads, shell)
		m.sidebar.UpsertThread(shell, false)
		m.sidebar.SetActiveThread(shell.ID)
		m, projCmd := m.applyThreadProjection(msg.projection, false)
		focusCmd := m.setFocus(FocusComposer)
		return m, tea.Batch(toastCmd, projCmd, focusCmd)

	case threadForkedMsg:
		if msg.err != nil {
			return m, m.setToast(toastError, "Fork failed: "+msg.err.Error())
		}
		toastCmd := m.setToast(toastSuccess, "Forked thread: "+msg.projection.Thread.Title)
		m.draftMode = false
		m.activeThreadID = msg.projection.Thread.ID
		shell := domain.BuildThreadShell(msg.projection)
		m.threads = upsertShell(m.threads, shell)
		m.sidebar.UpsertThread(shell, false)
		m.sidebar.SetActiveThread(shell.ID)
		m, projCmd := m.applyThreadProjection(msg.projection, false)
		return m, tea.Batch(toastCmd, projCmd)

	case threadMutatedMsg:
		if msg.err != nil {
			return m, m.setToast(toastError, msg.err.Error())
		}
		var cmds []tea.Cmd
		if msg.notice != "" {
			cmds = append(cmds, m.setToast(toastSuccess, msg.notice))
		}
		if msg.projection.Thread.ID != "" {
			shell := domain.BuildThreadShell(msg.projection)
			m.threads = upsertShell(m.threads, shell)
			m.sidebar.UpsertThread(shell, false)
			if msg.projection.Thread.ID == m.activeThreadID {
				var projCmd tea.Cmd
				m, projCmd = m.applyThreadProjection(msg.projection, false)
				cmds = append(cmds, projCmd)
			}
		}
		return m, tea.Batch(cmds...)

	case workflowsLoadedMsg:
		if msg.err != nil {
			return m, m.setToast(toastError, "Failed to load workflows: "+msg.err.Error())
		}
		m.workflows = msg.workflows
		m.inspector.SetWorkflows(m.workflows)
		return m, nil

	case diffLoadedMsg:
		if msg.threadID == m.activeThreadID && msg.source == m.inspector.diffSource {
			m.inspector.SetDiffResult(msg.diff, msg.err)
		}
		if msg.err != nil {
			return m, m.setToast(toastError, "Diff failed: "+msg.err.Error())
		}
		return m, nil

	case commitsLoadedMsg:
		if msg.threadID == m.activeThreadID {
			m.inspector.SetRecentCommits(msg.commits, msg.err)
			if msg.err == nil && len(msg.commits) > 0 && m.inspector.diffSource == diffSourceCommits {
				m.inspector.SetDiffLoading(true)
				return m, m.loadCommitDiffCmd(msg.threadID, m.activeWorkspaceDir(), msg.commits[0].SHA)
			}
		}
		if msg.err != nil {
			return m, m.setToast(toastError, "Commits failed: "+msg.err.Error())
		}
		return m, nil

	case gitStatusLoadedMsg:
		if msg.workdir == m.activeWorkspaceDir() || m.activeWorkspaceDir() == "" {
			m.inspector.SetGitStatus(msg.status, msg.err)
		}
		return m, nil

	case actionResultMsg:
		if msg.err != nil {
			return m, m.setToast(toastError, msg.err.Error())
		}
		var cmds []tea.Cmd
		if msg.notice != "" {
			cmds = append(cmds, m.setToast(toastSuccess, msg.notice))
		}
		if msg.reload {
			cmds = append(cmds, m.loadSnapshotCmd())
			if m.activeThreadID != "" {
				cmds = append(cmds, m.loadThreadCmd(m.activeThreadID))
			}
		}
		return m, tea.Batch(cmds...)

	case subscribedMsg:
		if msg.err != nil {
			return m, m.setToast(toastError, "Event stream unavailable: "+msg.err.Error())
		}
		m.subscriptionStarted = true
		m.sub.set(msg.ch, msg.unsub)
		return m, waitForEventCmd(msg.ch)

	case backendEventMsg:
		if !msg.ok {
			return m, nil
		}
		nextWait := waitForEventCmd(m.sub.channel())
		m, evCmd := m.handleBackendEvent(msg.event)
		return m, tea.Batch(nextWait, evCmd)

	case tea.MouseMsg:
		return m.handleMouseMsg(msg)

	case tea.KeyPressMsg:
		return m.handleKeyMsg(msg)

	case tea.PasteMsg:
		return m.handlePaste(msg)
	}

	if m.overlay == OverlayNone && m.focus == FocusComposer {
		return m, m.composer.Update(msg)
	}
	return m, nil
}

func (m Model) applyThreadProjection(proj domain.ThreadProjection, autoLoadDiff bool) (Model, tea.Cmd) {
	hadPending := m.timeline.PendingRequest() != nil
	threadChanged := m.activeProj == nil || m.activeProj.Thread.ID != proj.Thread.ID
	pCopy := proj
	m.activeProj = &pCopy
	m.activeThreadID = proj.Thread.ID
	m.draftMode = false

	shell := domain.BuildThreadShell(proj)
	m.threads = upsertShell(m.threads, shell)
	m.sidebar.UpsertThread(shell, false)
	m.sidebar.SetActiveThread(proj.Thread.ID)

	m.timeline.SetProjection(m.activeProj)
	m.inspector.SetProjection(m.activeProj, m.activeProvider())
	if m.overlay == OverlayModelPicker {
		m.modelPicker.SetRuntimeState(m.activeRunInProgress(), m.discoveringModels)
	}
	if threadChanged {
		m.showInspector = m.width >= contextDockWidth
		m.diffMaximized = false
		m.inspector.SetMaximized(false)
		m.editingQueuedRunID = ""
		m.composer.SeedHistory(extractUserPrompts(&pCopy))
		if wd := m.activeWorkspaceDir(); wd != "" {
			m.composer.SetWorkspaceRoot(wd)
		}
	}
	m.recalculateLayout()

	var cmds []tea.Cmd
	if m.timeline.HasActiveRun() && !m.spinnerActive {
		m.spinnerActive = true
		cmds = append(cmds, m.timeline.SpinnerTick())
	} else if !m.timeline.HasActiveRun() {
		m.spinnerActive = false
	}

	hasPending := m.timeline.PendingRequest() != nil
	if hasPending && !hadPending && !m.showSidebar && strings.TrimSpace(m.composer.Value()) == "" && m.overlay == OverlayNone {
		cmds = append(cmds, m.setFocus(FocusRuntimeRequest))
	} else if !hasPending && m.focus == FocusRuntimeRequest {
		cmds = append(cmds, m.setFocus(FocusComposer))
	}

	if autoLoadDiff && m.showInspector && m.inspector.tab == inspectorTabDiff {
		cmds = append(cmds, m.loadCurrentDiffSourceCmd())
	}
	if threadChanged {
		if wd := m.activeWorkspaceDir(); wd != "" {
			cmds = append(cmds, m.loadGitStatusCmd(wd))
		}
	}
	if proj.Thread.ProjectID != "" {
		cmds = append(cmds, m.loadWorkflowsCmd(proj.Thread.ProjectID))
	}
	return m, tea.Batch(cmds...)
}

func (m Model) handleBackendEvent(ev Event) (Model, tea.Cmd) {
	switch ev.Type {
	case EventThreadUpdated:
		if ev.Projection != nil {
			shell := domain.BuildThreadShell(*ev.Projection)
			markUnread := ev.Projection.Thread.ID != m.activeThreadID
			m.threads = upsertShell(m.threads, shell)
			m.sidebar.UpsertThread(shell, markUnread)
			if ev.Projection.Thread.ID == m.activeThreadID {
				return m.applyThreadProjection(*ev.Projection, false)
			}
			return m, nil
		}
		if ev.Shell != nil {
			markUnread := ev.Shell.ID != m.activeThreadID
			m.threads = upsertShell(m.threads, *ev.Shell)
			m.sidebar.UpsertThread(*ev.Shell, markUnread)
		}
		if ev.ThreadID != "" && ev.ThreadID == m.activeThreadID {
			return m, m.loadThreadCmd(ev.ThreadID)
		}
		return m, nil

	case EventThreadDeleted:
		m.threads = removeShellByID(m.threads, ev.ThreadID)
		m.sidebar.RemoveThread(ev.ThreadID)
		if m.activeThreadID == ev.ThreadID {
			m.enterDraftMode()
			return m, m.setFocus(FocusComposer)
		}
		return m, nil

	case EventShellUpdated:
		if ev.Shell != nil {
			markUnread := ev.Shell.ID != m.activeThreadID
			m.threads = upsertShell(m.threads, *ev.Shell)
			m.sidebar.UpsertThread(*ev.Shell, markUnread)
			return m, nil
		}
		return m, m.loadSnapshotCmd()

	case EventWorkflowUpdated:
		if ev.Workflow != nil {
			updated := false
			for i := range m.workflows {
				if m.workflows[i].Run.ID == ev.Workflow.Run.ID {
					m.workflows[i] = *ev.Workflow
					updated = true
					break
				}
			}
			if !updated {
				m.workflows = append(m.workflows, *ev.Workflow)
			}
			m.inspector.SetWorkflows(m.workflows)
			return m, nil
		}
		if pid := m.activeProjectID(); pid != "" {
			return m, m.loadWorkflowsCmd(pid)
		}
		return m, nil

	case EventNotice:
		if ev.Err != nil {
			return m, m.setToast(toastError, ev.Err.Error())
		} else if ev.Message != "" {
			return m, m.setToast(toastInfo, ev.Message)
		}
		return m, nil
	}
	return m, nil
}

func isVerticalWheel(msg tea.MouseMsg) bool {
	button := msg.Mouse().Button
	_, wheel := msg.(tea.MouseWheelMsg)
	return wheel && (button == tea.MouseWheelUp || button == tea.MouseWheelDown)
}

func isLeftClick(msg tea.MouseMsg) bool {
	_, click := msg.(tea.MouseClickMsg)
	return click && msg.Mouse().Button == tea.MouseLeft
}

func (m Model) handleMouseMsg(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if m.overlay == OverlayHelp {
		if isVerticalWheel(msg) {
			var cmd tea.Cmd
			m.helpModal.viewport, cmd = m.helpModal.viewport.Update(msg)
			return m, cmd
		}
		return m, nil
	}
	if m.overlay == OverlayModelPicker {
		nextPicker, act := m.modelPicker.HandleMouse(msg, m.width, m.height)
		m.modelPicker = nextPicker
		return m.handleModelPickerAction(act)
	}
	if m.overlay != OverlayNone {
		return m, nil
	}

	if m.showSidebar && !m.sidebarRect.contains(msg.Mouse().X, msg.Mouse().Y) {
		if isLeftClick(msg) {
			return m.toggleInbox()
		}
		return m, nil
	}
	if m.contextOverlaid() && !m.showSidebar && !m.inspectorRect.contains(msg.Mouse().X, msg.Mouse().Y) {
		if isLeftClick(msg) {
			m.showInspector = false
			m.recalculateLayout()
			return m, m.setFocus(FocusComposer)
		}
		return m, nil
	}
	if isVerticalWheel(msg) {
		switch {
		case m.sidebarRect.contains(msg.Mouse().X, msg.Mouse().Y):
			if msg.Mouse().Button == tea.MouseWheelUp {
				m.sidebar.Scroll(-1)
			} else {
				m.sidebar.Scroll(1)
			}
			return m, nil
		case m.inspectorRect.contains(msg.Mouse().X, msg.Mouse().Y):
			return m, m.inspector.UpdateMouse(msg)
		case m.timelineRect.contains(msg.Mouse().X, msg.Mouse().Y):
			return m, m.timeline.UpdateViewport(msg)
		}
		return m, nil
	}

	if isLeftClick(msg) {
		switch {
		case m.sidebarRect.contains(msg.Mouse().X, msg.Mouse().Y):
			focusCmd := m.setFocus(FocusSidebar)
			relY := msg.Mouse().Y - m.sidebarRect.y
			if row, idx, ok := m.sidebar.RowAtRelativeY(relY); ok {
				m.sidebar.cursor = idx
				switch row.kind {
				case sidebarRowSettledShelf:
					m.sidebar.ToggleSettledShelf()
					return m, focusCmd
				case sidebarRowThread:
					nextM, selCmd := m.selectThread(row.thread.ID)
					return nextM, tea.Batch(focusCmd, selCmd)
				}
			}
			return m, focusCmd

		case m.inspectorRect.contains(msg.Mouse().X, msg.Mouse().Y):
			focusCmd := m.setFocus(FocusInspector)
			act := m.inspector.Click(msg.Mouse().Y - m.inspectorRect.y)
			return m.applyInspectorAction(act, focusCmd)

		case m.composerRect.contains(msg.Mouse().X, msg.Mouse().Y):
			switch {
			case m.modelPillRect.contains(msg.Mouse().X, msg.Mouse().Y):
				return m.openModelPicker(pickerFocusModels)
			case m.permPillRect.contains(msg.Mouse().X, msg.Mouse().Y):
				return m.openModelPicker(pickerFocusPermissions)
			case m.planPillRect.contains(msg.Mouse().X, msg.Mouse().Y):
				return m.togglePlanMode()
			case m.worktreePillRect.contains(msg.Mouse().X, msg.Mouse().Y) && m.draftMode:
				return m.toggleDraftWorktree()
			}
			return m, m.setFocus(FocusComposer)

		case m.timelineRect.contains(msg.Mouse().X, msg.Mouse().Y):
			if m.timeline.requestWidget.HasPending() {
				reqView := m.timeline.requestWidget.View(m.timelineRect.w, m.focus == FocusRuntimeRequest)
				reqH := lipgloss.Height(reqView)
				if msg.Mouse().Y >= m.timelineRect.y+m.timelineRect.h-reqH {
					return m, m.setFocus(FocusRuntimeRequest)
				}
			}
			return m, m.setFocus(FocusTimeline)
		}
	}

	return m, nil
}

func (m Model) handleKeyMsg(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	if key == "ctrl+q" {
		m.Close()
		return m, tea.Quit
	}

	if m.overlay != OverlayNone {
		return m.handleOverlayKey(msg)
	}

	if m.showSidebar && key != "ctrl+b" && key != "ctrl+n" && key != "ctrl+c" && key != "?" {
		return m.handleSidebarKey(msg)
	}
	switch key {
	case "ctrl+c":
		if shell := m.activeShell(); shell != nil && shell.ActiveRunID != nil {
			return m, m.interruptActiveRunCmd("Interrupted by user (Ctrl+C)")
		}
		m.Close()
		return m, tea.Quit

	case "ctrl+k", "ctrl+p":
		m.overlay = OverlayPalette
		return m, m.palette.Open(m.threads, m.providers, m.activeProj)

	case "ctrl+n":
		m.enterDraftMode()
		focusCmd := m.setFocus(FocusComposer)
		return m, focusCmd

	case "ctrl+shift+n":
		return m.openNewThreadModal("", false, "", "")

	case "ctrl+b":
		return m.toggleInbox()

	case "ctrl+d":
		return m.toggleDiffPanel()

	case "ctrl+e":
		expanded := m.timeline.ToggleExpandTools()
		if expanded {
			return m, m.setToast(toastInfo, "Expanded work groups and tool outputs")
		}
		return m, m.setToast(toastInfo, "Collapsed work groups and tool outputs")

	case "ctrl+a":
		if m.timeline.PendingRequest() != nil {
			if m.focus == FocusRuntimeRequest {
				return m, m.setFocus(FocusComposer)
			}
			return m, m.setFocus(FocusRuntimeRequest)
		}
		return m, nil

	case "ctrl+o", "alt+m", "ctrl+shift+m":
		return m.openModelPicker(pickerFocusModels)

	case "alt+e":
		return m.openModelPicker(pickerFocusEffort)

	case "alt+a":
		return m.openModelPicker(pickerFocusPermissions)

	case "alt+w":
		if m.draftMode {
			return m.toggleDraftWorktree()
		}
		return m, nil

	case "f6":
		return m, m.cycleFocus(1)

	case "shift+f6":
		return m, m.cycleFocus(-1)

	case "ctrl+z":
		if m.focus != FocusComposer || strings.TrimSpace(m.composer.Value()) == "" {
			if cmd, ok := m.tryUndoSidebarAction(); ok {
				return m, cmd
			}
		}
	}

	if key == "?" && m.canOpenHelpWithQuestionMark() {
		m.helpModal.Open(m.width, m.height)
		m.overlay = OverlayHelp
		return m, nil
	}

	if key == "shift+tab" && m.focus == FocusComposer {
		return m.togglePlanMode()
	}

	if key == "tab" || key == "shift+tab" {
		if key == "tab" && m.focus == FocusComposer && m.composer.HasPopup() {
			m.composer.CompletePopup(false)
			m.recalculateLayout()
			return m, nil
		}
		if m.focus == FocusRuntimeRequest && m.timeline.requestWidget.HasPending() {
			req := m.timeline.requestWidget.request
			if req != nil && req.Kind == domain.RequestKindUserInput && len(req.Questions) > 1 {
				act, cmd := m.timeline.requestWidget.Update(msg)
				return m.applyRequestAction(act, cmd)
			}
		}
		delta := 1
		if key == "shift+tab" {
			delta = -1
		}
		return m, m.cycleFocus(delta)
	}

	switch m.focus {
	case FocusComposer:
		return m.handleComposerKey(msg)
	case FocusRuntimeRequest:
		act, cmd := m.timeline.requestWidget.Update(msg)
		return m.applyRequestAction(act, cmd)
	case FocusSidebar:
		return m.handleSidebarKey(msg)
	case FocusTimeline:
		return m.handleTimelineKey(msg)
	case FocusInspector:
		return m.handleInspectorKey(msg)
	}
	return m, nil
}

func (m Model) canOpenHelpWithQuestionMark() bool {
	switch m.focus {
	case FocusTimeline, FocusInspector:
		return true
	case FocusSidebar:
		return !m.sidebar.filtering
	case FocusComposer:
		return strings.TrimSpace(m.composer.Value()) == ""
	default:
		return false
	}
}

func (m Model) handleOverlayKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch m.overlay {
	case OverlayHelp:
		closed, cmd := m.helpModal.Update(msg)
		if closed {
			m.overlay = OverlayNone
		}
		return m, cmd

	case OverlayPalette:
		chosen, closed, cmd := m.palette.Update(msg)
		if closed {
			m.overlay = OverlayNone
		}
		if chosen != nil {
			nextM, actCmd := m.executePaletteItem(*chosen)
			return nextM, tea.Batch(cmd, actCmd)
		}
		return m, cmd

	case OverlayNewThread:
		submit, cancel, cmd := m.newModal.Update(msg)
		if cancel {
			m.overlay = OverlayNone
			return m, m.setFocus(FocusComposer)
		}
		if submit != nil {
			m.overlay = OverlayNone
			return m, tea.Batch(cmd, m.createThreadCmd(*submit))
		}
		return m, cmd

	case OverlayModelPicker:
		nextPicker, act := m.modelPicker.Update(msg)
		m.modelPicker = nextPicker
		return m.handleModelPickerAction(act)

	case OverlayRollbackConfirm:
		res, closed := m.rollback.Update(msg)
		if closed {
			m.overlay = OverlayNone
		}
		if res != nil {
			if !m.rollback.canRollback {
				return m, m.setToast(toastError, "Rollback rejected: provider does not support conversation rollback")
			}
			input := RollbackCheckpointInput{
				ThreadID:     m.rollback.threadID,
				ScopeID:      m.rollback.checkpoint.ScopeID,
				CheckpointID: m.rollback.checkpoint.ID,
				RestoreFiles: res.RestoreFiles,
			}
			var cmds []tea.Cmd
			cmds = append(cmds, m.rollbackCheckpointCmd(input))
			if !res.RestoreFiles && strings.TrimSpace(res.RestorePrompt) != "" {
				m.composer.SetValue(res.RestorePrompt)
				cmds = append(cmds, m.setFocus(FocusComposer))
				m.recalculateLayout()
			}
			return m, tea.Batch(cmds...)
		}
		return m, nil

	case OverlayRenameThread:
		title, submitted, closed, cmd := m.renameModal.Update(msg)
		if closed {
			m.overlay = OverlayNone
		}
		if submitted {
			return m, tea.Batch(cmd, m.renameThreadCmd(m.renameModal.threadID, title))
		}
		return m, cmd

	case OverlayDeleteConfirm:
		confirmed, closed := m.deleteModal.Update(msg)
		if closed {
			m.overlay = OverlayNone
		}
		if confirmed {
			return m, m.deleteThreadCmd(m.deleteModal.threadID)
		}
		return m, nil
	}
	return m, nil
}

func (m Model) handleComposerKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.String()

	if m.composer.HasPopup() {
		switch key {
		case "up":
			m.composer.MovePopup(-1)
			return m, nil
		case "down":
			m.composer.MovePopup(1)
			return m, nil
		case "esc":
			m.composer.DismissPopup()
			m.recalculateLayout()
			return m, nil
		case "enter":
			completed, exec := m.composer.CompletePopup(true)
			m.recalculateLayout()
			if exec && completed != "" {
				if sc, ok := ParseSlashCommand(completed); ok {
					return m.executeSlashCommand(sc)
				}
			}
			return m, nil
		}
	}

	switch key {
	case "up":
		if m.composer.CanRecallHistory() {
			m.composer.RecallHistory(-1)
			m.recalculateLayout()
			return m, nil
		}
	case "down":
		if m.composer.CanRecallHistory() {
			m.composer.RecallHistory(1)
			m.recalculateLayout()
			return m, nil
		}

	case "ctrl+s":
		notice, _ := m.composer.StashOrRestore()
		m.recalculateLayout()
		return m, m.setToast(toastInfo, notice)

	case "alt+s", "ctrl+shift+enter":
		return m.promoteOldestQueuedRun()

	case "alt+up":
		return m.startEditLatestQueuedRun()

	case "alt+x":
		return m.cancelLatestQueuedRun()

	case "ctrl+j":
		m.composer.InsertNewline()
		m.recalculateLayout()
		return m, nil

	case "alt+enter", "ctrl+enter":
		text := strings.TrimSpace(m.composer.Value())
		if shell := m.activeShell(); shell != nil && shell.ActiveRunID != nil && text != "" {
			altMode := m.alternateFollowUpMode()
			m.composer.RecordPrompt(text)
			m.composer.Reset()
			m.recalculateLayout()
			return m.dispatchUserMessage(text, altMode)
		}
		m.composer.InsertNewline()
		m.recalculateLayout()
		return m, nil

	case "enter":
		text := strings.TrimSpace(m.composer.Value())
		if text == "" {
			return m, nil
		}
		m.composer.Reset()
		m.recalculateLayout()

		if sc, ok := ParseSlashCommand(text); ok {
			return m.executeSlashCommand(sc)
		}

		// Typing in composer + Enter while an Approval is pending declines with feedback cleanly.
		if m.timeline.requestWidget.IsPendingApproval() {
			req := m.timeline.requestWidget.request
			dec := domain.ApprovalDecline
			return m, m.respondRuntimeRequestCmd(RespondRuntimeRequestInput{
				ThreadID:  req.ThreadID,
				RequestID: req.ID,
				Decision:  &dec,
				Feedback:  text,
			})
		}

		// Submitting an edited queued run updates that queued run in place.
		if m.editingQueuedRunID != "" && m.activeThreadID != "" {
			runID := m.editingQueuedRunID
			m.editingQueuedRunID = ""
			return m, m.editQueuedRunCmd(EditQueuedRunInput{
				ThreadID: m.activeThreadID,
				RunID:    runID,
				Text:     text,
			})
		}

		m.composer.RecordPrompt(text)
		if m.draftMode || m.activeThreadID == "" {
			return m.submitDraftThread(text)
		}
		return m.dispatchUserMessage(text, "")

	case "esc":
		if m.editingQueuedRunID != "" {
			m.editingQueuedRunID = ""
			m.composer.Reset()
			m.recalculateLayout()
			return m, m.setToast(toastInfo, "Cancelled editing queued message")
		}
		if strings.TrimSpace(m.composer.Value()) != "" {
			m.composer.Reset()
			m.recalculateLayout()
			return m, nil
		}
		if m.activeThreadID != "" {
			return m, m.setFocus(FocusTimeline)
		}
		return m, nil
	}

	return m.updateComposer(msg)
}

func (m Model) updateComposer(msg tea.Msg) (tea.Model, tea.Cmd) {
	prevPopupH := m.composer.PopupHeight()
	prevHasText := strings.TrimSpace(m.composer.Value()) != ""
	cmd := m.composer.Update(msg)
	if m.composer.PopupHeight() != prevPopupH || (strings.TrimSpace(m.composer.Value()) != "") != prevHasText {
		m.recalculateLayout()
	}
	return m, cmd
}

func (m Model) handlePaste(msg tea.PasteMsg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	switch {
	case m.overlay == OverlayPalette:
		m.palette.input, cmd = m.palette.input.Update(msg)
		m.palette.refilter()
	case m.overlay == OverlayNewThread:
		cmd = m.newModal.updateTextField(msg)
	case m.overlay == OverlayRenameThread:
		m.renameModal.input, cmd = m.renameModal.input.Update(msg)
	case m.overlay == OverlayModelPicker:
		m.modelPicker.paste(msg.Content)
	case m.overlay != OverlayNone:
	case m.showSidebar:
		if m.sidebar.filtering {
			cmd = m.sidebar.UpdateFilter(msg)
		}
	case m.focus == FocusRuntimeRequest:
		cmd = m.timeline.requestWidget.paste(msg)
	case m.focus == FocusComposer:
		return m.updateComposer(msg)
	}
	return m, cmd
}

func (m Model) handleSidebarKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m.sidebar.filtering {
		switch msg.String() {
		case "esc":
			return m.toggleInbox()
		case "enter":
			m.sidebar.filtering = false
			m.sidebar.filterInput.Blur()
			if th, ok := m.sidebar.SelectedThread(); ok {
				return m.selectThread(th.ID)
			}
			return m, nil
		default:
			return m, m.sidebar.UpdateFilter(msg)
		}
	}

	switch msg.String() {
	case "/":
		return m, m.sidebar.StartFilter()
	case "up", "k":
		m.sidebar.Move(-1)
		return m, nil
	case "down", "j":
		m.sidebar.Move(1)
		return m, nil
	case "enter", "space":
		if row, ok := m.sidebar.SelectedRow(); ok {
			if row.kind == sidebarRowSettledShelf {
				m.sidebar.ToggleSettledShelf()
				return m, nil
			}
			if row.kind == sidebarRowThread && msg.String() == "enter" {
				return m.selectThread(row.thread.ID)
			}
		}
		return m, nil
	case "n":
		m.enterDraftMode()
		focusCmd := m.setFocus(FocusComposer)
		return m, focusCmd
	case "N":
		return m.openNewThreadModal("", false, "", "")
	case "p":
		if th, ok := m.sidebar.SelectedThread(); ok {
			nextPinned := !th.Pinned
			m.lastSidebarUndo = &sidebarUndoAction{
				kind:      "pin",
				threadID:  th.ID,
				prevValue: th.Pinned,
				expiresAt: time.Now().Add(5 * time.Second),
			}
			notice := "Pinned thread · u or Ctrl+Z to undo"
			if !nextPinned {
				notice = "Unpinned thread · u or Ctrl+Z to undo"
			}
			return m, m.setThreadPinnedCmd(th.ID, nextPinned, notice)
		}
		return m, nil
	case "s":
		if th, ok := m.sidebar.SelectedThread(); ok {
			nextSettled := !th.Settled
			m.lastSidebarUndo = &sidebarUndoAction{
				kind:      "settle",
				threadID:  th.ID,
				prevValue: th.Settled,
				expiresAt: time.Now().Add(5 * time.Second),
			}
			notice := "Settled thread · u or Ctrl+Z to undo"
			if !nextSettled {
				notice = "Reactivated thread · u or Ctrl+Z to undo"
			}
			return m, m.setThreadSettledCmd(th.ID, nextSettled, notice)
		}
		return m, nil
	case "u", "ctrl+z":
		if cmd, ok := m.tryUndoSidebarAction(); ok {
			return m, cmd
		}
		return m, m.setToast(toastInfo, "Nothing to undo")
	case "r":
		if th, ok := m.sidebar.SelectedThread(); ok {
			m.overlay = OverlayRenameThread
			return m, m.renameModal.Open(th.ID, th.Title)
		}
		return m, nil
	case "a":
		if th, ok := m.sidebar.SelectedThread(); ok {
			arch := th.ArchivedAt == nil
			m.lastSidebarUndo = &sidebarUndoAction{
				kind:      "archive",
				threadID:  th.ID,
				prevValue: !arch,
				expiresAt: time.Now().Add(5 * time.Second),
			}
			notice := "Archived thread · u or Ctrl+Z to undo"
			if !arch {
				notice = "Unarchived thread · u or Ctrl+Z to undo"
			}
			return m, m.archiveThreadCmd(th.ID, arch, notice)
		}
		return m, nil
	case "A":
		m.sidebar.showArchived = !m.sidebar.showArchived
		m.sidebar.rebuildRows()
		return m, nil
	case "g":
		grouped := m.sidebar.ToggleGrouping()
		if grouped {
			return m, m.setToast(toastInfo, "Sidebar: Project tree view")
		}
		return m, m.setToast(toastInfo, "Sidebar: Inbox view")
	case "d":
		if th, ok := m.sidebar.SelectedThread(); ok {
			m.deleteModal = deleteConfirmModal{
				theme:       m.theme,
				threadID:    th.ID,
				threadTitle: th.Title,
			}
			m.overlay = OverlayDeleteConfirm
		}
		return m, nil
	case "esc":
		return m.toggleInbox()
	}
	return m, nil
}

func (m Model) handleTimelineKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "i":
		return m, m.setFocus(FocusComposer)
	case "e":
		m.timeline.ToggleExpandTools()
		return m, nil
	}

	act, cmd := m.timeline.HandleKey(msg)
	var cmds []tea.Cmd
	if cmd != nil {
		cmds = append(cmds, cmd)
	}
	if act.openCheckpointDiff != nil && m.activeThreadID != "" {
		m.openContext(inspectorTabDiff)
		m.inspector.SetDiffSource(diffSourceTurn)
		m.inspector.SelectCheckpointByID(*act.openCheckpointDiff)
		m.inspector.SetDiffLoading(true)
		m.recalculateLayout()
		cmds = append(cmds, m.loadCheckpointDiffCmd(m.activeThreadID, *act.openCheckpointDiff))
	} else if act.openThreadDiff && m.activeThreadID != "" {
		m.openContext(inspectorTabDiff)
		m.inspector.SetDiffSource(diffSourceTurn)
		m.inspector.SetDiffLoading(true)
		m.recalculateLayout()
		cmds = append(cmds, m.loadThreadDiffCmd(m.activeThreadID))
	}
	if act.planAction != planActionNone {
		nextM, planCmd := m.executePlanAction(act.planAction, act.planMarkdown)
		return nextM, tea.Batch(append(cmds, planCmd)...)
	}
	return m, tea.Batch(cmds...)
}

func (m Model) handleInspectorKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if msg.String() == "esc" {
		if m.diffMaximized {
			m.diffMaximized = false
			m.inspector.SetMaximized(false)
			m.recalculateLayout()
			return m, nil
		}
		if m.width < contextDockWidth || m.draftMode {
			m.showInspector = false
			m.recalculateLayout()
		}
		return m, m.setFocus(FocusComposer)
	}
	act, cmd := m.inspector.Update(msg)
	return m.applyInspectorAction(act, cmd)
}

func (m Model) applyInspectorAction(act inspectorAction, cmd tea.Cmd) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd
	if cmd != nil {
		cmds = append(cmds, cmd)
	}
	if act.toggleMaximize {
		m.diffMaximized = !m.diffMaximized
		m.inspector.SetMaximized(m.diffMaximized)
		m.recalculateLayout()
	}
	if act.loadCheckpointDiff != nil && m.activeThreadID != "" {
		m.inspector.SetDiffLoading(true)
		cmds = append(cmds, m.loadCheckpointDiffCmd(m.activeThreadID, *act.loadCheckpointDiff))
	}
	if act.loadThreadDiff && m.activeThreadID != "" {
		m.inspector.SetDiffLoading(true)
		cmds = append(cmds, m.loadThreadDiffCmd(m.activeThreadID))
	}
	if act.loadUncommitted {
		if wd := m.activeWorkspaceDir(); wd != "" {
			m.inspector.SetDiffLoading(true)
			cmds = append(cmds, m.loadUncommittedDiffCmd(m.activeThreadID, wd))
		}
	}
	if act.loadBranchDiff {
		if wd := m.activeWorkspaceDir(); wd != "" {
			baseRef := ""
			if m.inspector.gitStatus != nil {
				baseRef = m.inspector.gitStatus.BaseBranch
			}
			m.inspector.SetDiffLoading(true)
			cmds = append(cmds, m.loadBranchDiffCmd(m.activeThreadID, wd, baseRef))
		}
	}
	if act.loadRecentCommits {
		if wd := m.activeWorkspaceDir(); wd != "" {
			m.inspector.SetDiffLoading(true)
			cmds = append(cmds, m.loadRecentCommitsCmd(m.activeThreadID, wd))
		}
	}
	if act.loadCommitDiff != "" {
		if wd := m.activeWorkspaceDir(); wd != "" {
			m.inspector.SetDiffLoading(true)
			cmds = append(cmds, m.loadCommitDiffCmd(m.activeThreadID, wd, act.loadCommitDiff))
		}
	}
	if act.loadGitStatus {
		if wd := m.activeWorkspaceDir(); wd != "" {
			cmds = append(cmds, m.loadGitStatusCmd(wd))
		}
	}
	if act.requestRollback != nil && m.activeThreadID != "" {
		m.openRollbackModal(*act.requestRollback)
	}
	if act.answerWorkflowAsk != nil {
		cmds = append(cmds, m.answerWorkflowAskCmd(*act.answerWorkflowAsk))
	}
	if act.resumeWorkflow != nil {
		cmds = append(cmds, m.resumeWorkflowCmd(*act.resumeWorkflow))
	}
	return m, tea.Batch(cmds...)
}

func (m Model) applyRequestAction(act requestAction, cmd tea.Cmd) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd
	if cmd != nil {
		cmds = append(cmds, cmd)
	}
	if act.submit != nil {
		cmds = append(cmds, m.respondRuntimeRequestCmd(*act.submit))
		cmds = append(cmds, m.setFocus(FocusComposer))
	} else if act.dismiss != nil && m.activeThreadID != "" {
		cmds = append(cmds, m.dismissRuntimeRequestCmd(m.activeThreadID, *act.dismiss))
		cmds = append(cmds, m.setFocus(FocusComposer))
	}
	return m, tea.Batch(cmds...)
}

func (m Model) selectThread(id domain.ThreadID) (Model, tea.Cmd) {
	m.showSidebar = false
	m.sidebar.ClearFilter()
	if id != m.activeThreadID {
		m.activeProj = nil
		m.timeline.SetProjection(nil)
		m.inspector.SetProjection(nil, nil)
		m.composer.StashIfNonEmpty()
	}
	m.draftMode = false
	m.activeThreadID = id
	m.recalculateLayout()
	m.sidebar.SetActiveThread(id)
	m.loadingThread = true
	focusCmd := m.setFocus(FocusComposer)
	return m, tea.Batch(m.loadThreadCmd(id), m.markThreadReadCmd(id), focusCmd)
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

func (m *Model) enterDraftMode() {
	preservedProjectID := m.activeProjectID()
	m.showSidebar = false
	m.sidebar.ClearFilter()
	m.sidebar.SetActiveThread("")
	m.showInspector = false
	m.loadingThread = false
	m.toastText = ""
	m.composer.StashIfNonEmpty()
	m.draftMode = true
	m.activeThreadID = ""
	m.activeProj = nil
	m.editingQueuedRunID = ""
	m.diffMaximized = false
	m.inspector.SetMaximized(false)
	m.inspector.SetProjection(nil, nil)
	m.inspector.SetTab(inspectorTabDetails)
	m.timeline.SetProjection(nil)
	m.composer.SeedHistory(nil)
	m.resetDraftStateForProject(preservedProjectID)
	if m.overlay == OverlayModelPicker {
		m.modelPicker.SetRuntimeState(false, m.discoveringModels)
	}
	if wd := m.activeWorkspaceDir(); wd != "" {
		m.composer.SetWorkspaceRoot(wd)
	}
	m.recalculateLayout()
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

func (m Model) formatProviderModelLabel(provID domain.ProviderInstanceID, modelID string) string {
	provLabel := string(provID)
	modelLabel := strings.TrimSpace(modelID)
	if p := m.findProvider(provID); p != nil {
		if strings.TrimSpace(p.DisplayName) != "" {
			provLabel = p.DisplayName
		}
		if modelLabel != "" {
			if matched, ok := resolveCatalogModelMatch(p.Models, modelLabel); ok && strings.TrimSpace(matched.DisplayName) != "" {
				modelLabel = matched.DisplayName
			}
		}
	}
	if provLabel == "" {
		return modelLabel
	}
	if modelLabel == "" {
		return provLabel
	}
	return provLabel + " · " + modelLabel
}

func (m Model) currentSelectionSnapshot() (domain.ProviderInstanceID, domain.ModelSelection, domain.RuntimeMode, domain.InteractionMode) {
	if m.draftMode || m.activeProj == nil {
		return m.draft.ProviderID, domain.ModelSelection{
			InstanceID: m.draft.ProviderID,
			Model:      m.draft.Model,
			Options:    cloneOptionMap(m.draft.Options),
		}, m.draft.RuntimeMode, m.draft.InteractionMode
	}
	th := m.activeProj.Thread
	return th.ProviderInstanceID, th.ModelSelection, th.RuntimeMode, th.InteractionMode
}

func (m Model) submitDraftThread(text string) (Model, tea.Cmd) {
	input := CreateThreadInput{
		ProjectID: m.draft.ProjectID,
		Title:     deriveTitleFromPrompt(text),
		ModelSelection: domain.ModelSelection{
			InstanceID: m.draft.ProviderID,
			Model:      m.draft.Model,
			Options:    cloneOptionMap(m.draft.Options),
		},
		RuntimeMode:     m.draft.RuntimeMode,
		InteractionMode: m.draft.InteractionMode,
		UseWorktree:     m.draft.UseWorktree,
		Branch:          m.draft.Branch,
		BaseRef:         m.draft.BaseRef,
		InitialMessage:  text,
	}
	if input.ProjectID == "" {
		input.ProjectID = m.activeProjectID()
	}
	return m, m.createThreadCmd(input)
}

func (m Model) activeRunInProgress() bool {
	return !m.draftMode && m.activeShell() != nil && m.activeShell().ActiveRunID != nil
}

func (m Model) openModelPicker(initialFocus modelPickerFocus) (Model, tea.Cmd) {
	provID, sel, rtMode, _ := m.currentSelectionSnapshot()

	m.modelPicker.Open(m.providers, provID, sel, rtMode, initialFocus)
	m.modelPicker.SetRuntimeState(m.activeRunInProgress(), m.discoveringModels)
	m.overlay = OverlayModelPicker
	return m, nil
}

func (m Model) handleModelPickerAction(act modelPickerAction) (tea.Model, tea.Cmd) {
	if act.Closed {
		m.overlay = OverlayNone
	}
	if act.RefreshRequested {
		m.discoveringModels = true
		return m, m.discoverModelsCmd()
	}
	if act.Result != nil {
		return m.applyModelPickerResult(*act.Result)
	}
	return m, nil
}

func (m Model) applyModelPickerResult(res modelPickerResult) (Model, tea.Cmd) {
	sel := domain.ModelSelection{
		InstanceID: res.ProviderID,
		Model:      res.Model,
		Options:    cloneOptionMap(res.Options),
	}
	m.rememberSessionSelection(res.ProviderID, res.Model, res.Options, res.RuntimeMode)

	if m.draftMode || m.activeThreadID == "" || m.activeProj == nil {
		m.draft.ProviderID = res.ProviderID
		m.draft.Model = res.Model
		m.draft.Options = cloneOptionMap(res.Options)
		m.draft.RuntimeMode = res.RuntimeMode
		m.recalculateLayout()
		return m, m.setToast(toastSuccess, "Draft set to "+m.formatProviderModelLabel(res.ProviderID, res.Model))
	}

	switchProvider := res.ProviderChanged || res.ProviderID != m.activeProj.Thread.ProviderInstanceID
	changeRuntimeMode := res.RuntimeMode != "" && res.RuntimeMode != m.activeProj.Thread.RuntimeMode
	runtimeModeBeforeSwitch := false
	if switchProvider && changeRuntimeMode {
		if target := m.findProvider(res.ProviderID); target != nil && !target.Capabilities.SupportsRuntimeMode(m.activeProj.Thread.RuntimeMode) {
			runtimeModeBeforeSwitch = true
		}
	}
	return m, m.applyModelPickerCmd(m.activeThreadID, sel, switchProvider, changeRuntimeMode, res.RuntimeMode, runtimeModeBeforeSwitch)
}

func (m Model) reconcileModeForProvider(provID domain.ProviderInstanceID, preferred domain.RuntimeMode) domain.RuntimeMode {
	if !domain.ValidRuntimeMode(preferred) {
		preferred = domain.DefaultRuntimeMode
	}
	target := m.findProvider(provID)
	if target == nil || target.Capabilities.SupportsRuntimeMode(preferred) {
		return preferred
	}
	if target.Capabilities.SupportsRuntimeMode(domain.RuntimeModeApprovalRequired) {
		return domain.RuntimeModeApprovalRequired
	}
	for _, spec := range permissionModeSpecs {
		if target.Capabilities.SupportsRuntimeMode(spec.mode) {
			return spec.mode
		}
	}
	return domain.DefaultRuntimeMode
}

func (m Model) applyProviderAndModelSelection(
	provID domain.ProviderInstanceID,
	modelID string,
	preserveOptions bool,
) (Model, tea.Cmd) {
	curProvID, curSel, curMode, _ := m.currentSelectionSnapshot()
	if provID == "" {
		provID = curProvID
	}
	resolvedModel := strings.TrimSpace(modelID)
	if target := m.findProvider(provID); target != nil {
		if resolvedModel == "" {
			resolvedModel = strings.TrimSpace(target.DefaultModel)
		} else if matched, ok := resolveCatalogModelMatch(target.Models, resolvedModel); ok {
			resolvedModel = matched.ID
		}
	}
	var opts map[string]any
	if preserveOptions && provID == curProvID {
		opts = cloneOptionMap(curSel.Options)
	}
	nextMode := m.reconcileModeForProvider(provID, curMode)
	return m.applyModelPickerResult(modelPickerResult{
		ProviderID:      provID,
		Model:           resolvedModel,
		Options:         opts,
		RuntimeMode:     nextMode,
		ProviderChanged: provID != curProvID,
	})
}

func (m Model) togglePlanMode() (Model, tea.Cmd) {
	if m.draftMode || m.activeProj == nil {
		if m.draft.InteractionMode == domain.InteractionModePlan {
			m.draft.InteractionMode = domain.InteractionModeDefault
		} else {
			if p := m.findProvider(m.draft.ProviderID); p != nil && !p.Capabilities.SupportsInteractionMode(domain.InteractionModePlan) {
				return m, m.setToast(toastError, "Selected provider does not support Plan mode")
			}
			m.draft.InteractionMode = domain.InteractionModePlan
		}
		m.recalculateLayout()
		return m, m.setToast(toastInfo, "Mode: "+string(m.draft.InteractionMode))
	}

	next := domain.InteractionModePlan
	if m.activeProj.Thread.InteractionMode == domain.InteractionModePlan {
		next = domain.InteractionModeDefault
	}
	if caps := m.activeCapabilities(); caps != nil && !caps.SupportsInteractionMode(next) {
		return m, m.setToast(toastError, fmt.Sprintf("Provider does not support interaction mode %q", next))
	}
	return m, m.setInteractionModeCmd(m.activeThreadID, next)
}

func (m Model) toggleInbox() (Model, tea.Cmd) {
	if m.showSidebar {
		m.showSidebar = false
		m.sidebar.ClearFilter()
		m.recalculateLayout()
		if m.inboxReturnFocus == FocusInspector && !m.showInspector ||
			m.inboxReturnFocus == FocusRuntimeRequest && m.timeline.PendingRequest() == nil {
			return m, m.setFocus(FocusComposer)
		}
		return m, m.setFocus(m.inboxReturnFocus)
	}
	m.showSidebar = true
	m.inboxReturnFocus = m.focus
	m.recalculateLayout()
	return m, m.setFocus(FocusSidebar)
}

func (m *Model) openContext(view inspectorTab) tea.Cmd {
	m.showInspector = true
	m.inspector.SetTab(view)
	cmd := m.setFocus(FocusInspector)
	m.recalculateLayout()
	return cmd
}

func (m Model) toggleDiffPanel() (Model, tea.Cmd) {
	if m.activeThreadID == "" {
		return m, nil
	}
	if m.showInspector && m.inspector.tab == inspectorTabDiff {
		m.showInspector = m.width >= contextDockWidth
		m.inspector.SetTab(inspectorTabDetails)
		m.diffMaximized = false
		m.inspector.SetMaximized(false)
		m.recalculateLayout()
		return m, m.setFocus(FocusComposer)
	}
	return m, tea.Batch(m.openContext(inspectorTabDiff), m.loadCurrentDiffSourceCmd())
}

func (m Model) loadCurrentDiffSourceCmd() tea.Cmd {
	switch m.inspector.diffSource {
	case diffSourceTurn:
		if m.activeThreadID == "" {
			return nil
		}
		if cp, ok := m.inspector.SelectedCheckpoint(); ok {
			m.inspector.SetDiffLoading(true)
			return m.loadCheckpointDiffCmd(m.activeThreadID, cp.ID)
		}
		m.inspector.SetDiffLoading(true)
		return m.loadThreadDiffCmd(m.activeThreadID)
	case diffSourceUncommitted:
		if wd := m.activeWorkspaceDir(); wd != "" {
			m.inspector.SetDiffLoading(true)
			return m.loadUncommittedDiffCmd(m.activeThreadID, wd)
		}
	case diffSourceBranch:
		if wd := m.activeWorkspaceDir(); wd != "" {
			baseRef := ""
			if m.inspector.gitStatus != nil {
				baseRef = m.inspector.gitStatus.BaseBranch
			}
			m.inspector.SetDiffLoading(true)
			return m.loadBranchDiffCmd(m.activeThreadID, wd, baseRef)
		}
	case diffSourceCommits:
		if wd := m.activeWorkspaceDir(); wd != "" {
			m.inspector.SetDiffLoading(true)
			return m.loadRecentCommitsCmd(m.activeThreadID, wd)
		}
	}
	return nil
}

func (m Model) openNewThreadModal(title string, worktree bool, branch string, baseRef string) (Model, tea.Cmd) {
	provID, sel, rtMode, intMode := m.currentSelectionSnapshot()
	m.overlay = OverlayNewThread
	cmd := m.newModal.Open(m.projects, m.providers, m.activeProjectID(), newThreadDefaults{
		ProviderID:      provID,
		Model:           sel.Model,
		Options:         cloneOptionMap(sel.Options),
		RuntimeMode:     rtMode,
		InteractionMode: intMode,
		Title:           title,
		UseWorktree:     worktree,
		Branch:          branch,
		BaseRef:         baseRef,
	})
	return m, cmd
}

func (m *Model) openRollbackModal(cp domain.Checkpoint) {
	canRollback := false
	if caps := m.activeCapabilities(); caps != nil {
		canRollback = caps.CanRollbackWithConversation()
	}
	isIsolated := false
	if shell := m.activeShell(); shell != nil {
		isIsolated = shell.IsIsolatedWorktree()
	}
	m.rollback = rollbackModal{
		theme:              m.theme,
		threadID:           m.activeThreadID,
		checkpoint:         cp,
		canRollback:        canRollback,
		isIsolatedWorktree: isIsolated,
		restorePrompt:      findPromptForCheckpoint(m.activeProj, cp),
		choice:             rollbackChoiceKeepFiles,
	}
	m.overlay = OverlayRollbackConfirm
}

func (m Model) executePlanAction(kind timelinePlanActionKind, planMD string) (Model, tea.Cmd) {
	if strings.TrimSpace(planMD) == "" {
		return m, nil
	}
	implPrompt := planImplementationPromptPrefix + planMD
	switch kind {
	case planActionImplement:
		if m.activeThreadID == "" {
			return m, nil
		}
		leavePlanMode := m.activeProj != nil && m.activeProj.Thread.InteractionMode != domain.InteractionModeDefault
		return m, tea.Batch(
			m.implementPlanCmd(m.activeThreadID, leavePlanMode, implPrompt),
			m.setFocus(FocusComposer),
		)

	case planActionImplementWorktree:
		var sel domain.ModelSelection
		rtMode := m.defaultConfig.Defaults.RuntimeMode
		if m.activeProj != nil {
			sel = m.activeProj.Thread.ModelSelection
			rtMode = m.activeProj.Thread.RuntimeMode
		}
		return m, m.createThreadCmd(CreateThreadInput{
			ProjectID:       m.activeProjectID(),
			Title:           deriveTitleFromPrompt("Implement plan: " + firstLinePreview(planMD, 40)),
			ModelSelection:  sel,
			RuntimeMode:     rtMode,
			InteractionMode: domain.InteractionModeDefault,
			UseWorktree:     true,
			InitialMessage:  implPrompt,
		})

	case planActionRefine:
		m.composer.SetValue("Refine plan: ")
		m.recalculateLayout()
		return m, m.setFocus(FocusComposer)
	}
	return m, nil
}

func (m *Model) tryUndoSidebarAction() (tea.Cmd, bool) {
	if m.lastSidebarUndo == nil || time.Now().After(m.lastSidebarUndo.expiresAt) {
		m.lastSidebarUndo = nil
		return nil, false
	}
	undo := *m.lastSidebarUndo
	m.lastSidebarUndo = nil
	switch undo.kind {
	case "pin":
		return m.setThreadPinnedCmd(undo.threadID, undo.prevValue, "Undid pin change"), true
	case "settle":
		return m.setThreadSettledCmd(undo.threadID, undo.prevValue, "Undid settle change"), true
	case "archive":
		return m.archiveThreadCmd(undo.threadID, undo.prevValue, "Undid archive change"), true
	}
	return nil, false
}

func (m Model) defaultFollowUpMode() domain.DispatchModeType {
	caps := m.activeCapabilities()
	canSteer := caps == nil || caps.Turns.SupportsActiveSteering
	if m.defaultConfig.Defaults.FollowUpBehavior == config.FollowUpBehaviorQueue || !canSteer {
		return domain.DispatchQueueAfterActive
	}
	return domain.DispatchSteerActive
}

func (m Model) alternateFollowUpMode() domain.DispatchModeType {
	if m.defaultFollowUpMode() == domain.DispatchSteerActive {
		return domain.DispatchQueueAfterActive
	}
	caps := m.activeCapabilities()
	if caps != nil && !caps.Turns.SupportsActiveSteering {
		return domain.DispatchQueueAfterActive
	}
	return domain.DispatchSteerActive
}

func (m Model) dispatchUserMessage(text string, explicitMode domain.DispatchModeType) (Model, tea.Cmd) {
	if m.activeThreadID == "" {
		return m.submitDraftThread(text)
	}
	mode := explicitMode
	if mode == "" {
		if shell := m.activeShell(); shell != nil && shell.ActiveRunID != nil {
			mode = m.defaultFollowUpMode()
		} else {
			mode = domain.DispatchStartImmediately
		}
	}
	return m, m.sendMessageCmd(SendMessageInput{
		ThreadID:     m.activeThreadID,
		Text:         text,
		DispatchMode: mode,
	})
}

func (m Model) promoteOldestQueuedRun() (Model, tea.Cmd) {
	queued := m.queuedRuns()
	if len(queued) == 0 || m.activeThreadID == "" {
		return m, m.setToast(toastInfo, "No queued runs to steer")
	}
	var targetRunID domain.RunID
	if shell := m.activeShell(); shell != nil && shell.ActiveRunID != nil {
		targetRunID = *shell.ActiveRunID
	}
	return m, m.promoteQueuedRunCmd(m.activeThreadID, queued[0].RunID, targetRunID)
}

func (m Model) startEditLatestQueuedRun() (Model, tea.Cmd) {
	queued := m.queuedRuns()
	if len(queued) == 0 || m.activeThreadID == "" {
		return m, m.setToast(toastInfo, "No queued runs to edit")
	}
	latest := queued[len(queued)-1]
	m.composer.StashIfNonEmpty()
	m.editingQueuedRunID = latest.RunID
	m.composer.SetValue(latest.Text)
	m.recalculateLayout()
	return m, m.setToast(toastInfo, "Editing latest queued message · Enter save · Esc cancel")
}

func (m Model) cancelLatestQueuedRun() (Model, tea.Cmd) {
	queued := m.queuedRuns()
	if len(queued) == 0 || m.activeThreadID == "" {
		return m, m.setToast(toastInfo, "No queued runs to cancel")
	}
	latest := queued[len(queued)-1]
	if m.editingQueuedRunID == latest.RunID {
		m.editingQueuedRunID = ""
	}
	return m, m.cancelQueuedRunCmd(m.activeThreadID, latest.RunID)
}

func (m Model) executeSlashCommand(sc SlashCommand) (Model, tea.Cmd) {
	switch sc.Name {
	case "new":
		if sc.Raw != "" {
			return m.openNewThreadModal(sc.Raw, false, "", "")
		}
		m.enterDraftMode()
		return m, tea.Batch(m.setFocus(FocusComposer), m.setToast(toastInfo, "New draft thread ready"))

	case "new-modal":
		return m.openNewThreadModal(sc.Raw, false, "", "")

	case "worktree":
		if m.draftMode && sc.Raw == "" {
			m.draft.UseWorktree = !m.draft.UseWorktree
			return m, m.setToast(toastInfo, fmt.Sprintf("Worktree: %s", yesNo(m.draft.UseWorktree)))
		}
		return m.openNewThreadModal("", true, sc.Raw, "")

	case "help", "":
		m.helpModal.Open(m.width, m.height)
		m.overlay = OverlayHelp
		return m, nil

	case "quit", "exit":
		m.Close()
		return m, tea.Quit

	case "plan":
		return m.togglePlanMode()

	case "effort":
		if len(sc.Args) == 0 {
			return m.openModelPicker(pickerFocusEffort)
		}
		eff := strings.ToLower(strings.TrimSpace(sc.Args[0]))
		if m.draftMode || m.activeProj == nil {
			if m.draft.Options == nil {
				m.draft.Options = make(map[string]any)
			}
			applyEffortSlashOption(m.draft.Options, eff)
			m.rememberSessionSelection(m.draft.ProviderID, m.draft.Model, m.draft.Options, m.draft.RuntimeMode)
			m.recalculateLayout()
			return m, m.setToast(toastSuccess, "Draft reasoning effort: "+eff)
		}
		sel := m.activeProj.Thread.ModelSelection
		sel.Options = cloneOptionMap(sel.Options)
		if sel.Options == nil {
			sel.Options = make(map[string]any)
		}
		applyEffortSlashOption(sel.Options, eff)
		m.rememberSessionSelection(m.activeProj.Thread.ProviderInstanceID, sel.Model, sel.Options, m.activeProj.Thread.RuntimeMode)
		return m, m.setModelSelectionCmd(m.activeThreadID, sel)

	case "fast":
		nextFast := true
		if len(sc.Args) > 0 {
			arg := strings.ToLower(sc.Args[0])
			nextFast = arg == "on" || arg == "true" || arg == "1" || arg == "fast"
		} else if m.draftMode || m.activeProj == nil {
			nextFast = !isFastModeEnabled(m.draft.Options)
		} else {
			nextFast = !isFastModeEnabled(m.activeProj.Thread.ModelSelection.Options)
		}
		if m.draftMode || m.activeProj == nil {
			if m.draft.Options == nil {
				m.draft.Options = make(map[string]any)
			}
			applyFastSlashOption(m.draft.Options, nextFast)
			m.rememberSessionSelection(m.draft.ProviderID, m.draft.Model, m.draft.Options, m.draft.RuntimeMode)
			m.recalculateLayout()
			return m, m.setToast(toastSuccess, "Draft fast mode: "+yesNo(nextFast))
		}
		sel := m.activeProj.Thread.ModelSelection
		sel.Options = cloneOptionMap(sel.Options)
		if sel.Options == nil {
			sel.Options = make(map[string]any)
		}
		applyFastSlashOption(sel.Options, nextFast)
		m.rememberSessionSelection(m.activeProj.Thread.ProviderInstanceID, sel.Model, sel.Options, m.activeProj.Thread.RuntimeMode)
		return m, m.setModelSelectionCmd(m.activeThreadID, sel)

	case "mode":
		if len(sc.Args) == 0 {
			return m.openModelPicker(pickerFocusPermissions)
		}
		arg := strings.ToLower(sc.Args[0])
		if arg == string(domain.InteractionModeDefault) || arg == string(domain.InteractionModePlan) {
			im := domain.InteractionMode(arg)
			if m.draftMode || m.activeThreadID == "" {
				m.draft.InteractionMode = im
				m.recalculateLayout()
				return m, m.setToast(toastInfo, "Mode set to "+string(im))
			}
			if caps := m.activeCapabilities(); caps != nil && !caps.SupportsInteractionMode(im) {
				return m, m.setToast(toastError, fmt.Sprintf("Provider does not support interaction mode %q", im))
			}
			return m, m.setInteractionModeCmd(m.activeThreadID, im)
		}
		rm := normalizeRuntimeModeArg(arg)
		if !domain.ValidRuntimeMode(rm) {
			return m, m.setToast(toastError, fmt.Sprintf("Unknown mode %q (use supervised, auto-edits, auto, full, plan, default)", arg))
		}
		if m.draftMode || m.activeThreadID == "" {
			if p := m.findProvider(m.draft.ProviderID); p != nil && !p.Capabilities.SupportsRuntimeMode(rm) {
				return m, m.setToast(toastError, fmt.Sprintf("Provider does not support runtime mode %q", rm))
			}
			m.draft.RuntimeMode = rm
			m.rememberSessionSelection(m.draft.ProviderID, m.draft.Model, m.draft.Options, rm)
			m.recalculateLayout()
			return m, m.setToast(toastInfo, "Permissions set to "+permissionSpecForMode(rm).label)
		}
		if caps := m.activeCapabilities(); caps != nil && !caps.SupportsRuntimeMode(rm) {
			return m, m.setToast(toastError, fmt.Sprintf("Provider does not support runtime mode %q", rm))
		}
		m.rememberSessionSelection(m.activeProj.Thread.ProviderInstanceID, m.activeProj.Thread.ModelSelection.Model, m.activeProj.Thread.ModelSelection.Options, rm)
		return m, m.setRuntimeModeCmd(m.activeThreadID, rm)

	case "model":
		if len(sc.Args) == 0 {
			return m.openModelPicker(pickerFocusModels)
		}
		return m.applyProviderAndModelSelection("", sc.Args[0], true)

	case "provider":
		if len(sc.Args) == 0 {
			return m.openModelPicker(pickerFocusProviders)
		}
		instID := domain.ProviderInstanceID(sc.Args[0])
		if len(m.providers) > 0 && m.findProvider(instID) == nil {
			avail := make([]string, 0, len(m.providers))
			for _, p := range m.providers {
				avail = append(avail, string(p.InstanceID))
			}
			return m, m.setToast(toastError, fmt.Sprintf("Unknown provider %q (available: %s)", instID, strings.Join(avail, ", ")))
		}
		modelID := ""
		if len(sc.Args) > 1 {
			modelID = sc.Args[1]
		}
		return m.applyProviderAndModelSelection(instID, modelID, false)

	case "rename":
		if m.activeThreadID == "" || m.activeProj == nil {
			return m, m.setToast(toastError, "No active thread to rename")
		}
		if sc.Raw != "" {
			return m, m.renameThreadCmd(m.activeThreadID, sc.Raw)
		}
		m.overlay = OverlayRenameThread
		return m, m.renameModal.Open(m.activeThreadID, m.activeProj.Thread.Title)

	case "pin":
		if shell := m.activeShell(); shell != nil {
			nextPinned := !shell.Pinned
			notice := "Pinned thread"
			if !nextPinned {
				notice = "Unpinned thread"
			}
			return m, m.setThreadPinnedCmd(shell.ID, nextPinned, notice)
		}
		return m, m.setToast(toastError, "No active thread")

	case "settle":
		if shell := m.activeShell(); shell != nil {
			nextSettled := !shell.Settled
			notice := "Settled thread"
			if !nextSettled {
				notice = "Reactivated thread"
			}
			return m, m.setThreadSettledCmd(shell.ID, nextSettled, notice)
		}
		return m, m.setToast(toastError, "No active thread")

	case "fork":
		if m.activeThreadID == "" {
			return m, m.setToast(toastError, "No active thread to fork")
		}
		return m, m.forkThreadCmd(ForkThreadInput{
			SourceThreadID: m.activeThreadID,
			SourcePoint:    domain.ThreadForkSourcePoint{Type: "latest_stable"},
			Title:          sc.Raw,
		})

	case "diff":
		if m.activeThreadID == "" {
			return m, m.setToast(toastError, "No active thread for diff")
		}
		m.openContext(inspectorTabDiff)
		m.inspector.SetDiffSource(diffSourceTurn)
		m.recalculateLayout()
		m.inspector.SetDiffLoading(true)
		if len(sc.Args) > 0 {
			if cp, ok := m.resolveCheckpointArg(sc.Args[0]); ok {
				m.inspector.SelectCheckpointByID(cp.ID)
				return m, m.loadCheckpointDiffCmd(m.activeThreadID, cp.ID)
			}
		}
		return m, m.loadThreadDiffCmd(m.activeThreadID)

	case "rollback":
		if m.activeThreadID == "" || m.activeProj == nil || len(m.activeProj.Checkpoints) == 0 {
			return m, m.setToast(toastError, "No checkpoints available to roll back")
		}
		target := m.activeProj.Checkpoints[len(m.activeProj.Checkpoints)-1]
		if len(sc.Args) > 0 {
			cp, ok := m.resolveCheckpointArg(sc.Args[0])
			if !ok {
				return m, m.setToast(toastError, fmt.Sprintf("Checkpoint %q not found", sc.Args[0]))
			}
			target = cp
		}
		m.openRollbackModal(target)
		return m, nil

	case "stop":
		if m.activeThreadID == "" {
			return m, m.setToast(toastError, "No active thread")
		}
		reason := sc.Raw
		if reason == "" {
			reason = "Stopped by user"
		}
		if shell := m.activeShell(); shell != nil && shell.ActiveRunID != nil {
			return m, m.interruptActiveRunCmd(reason)
		}
		return m, m.stopThreadCmd(m.activeThreadID, reason)

	case "steer":
		if m.activeThreadID == "" {
			return m, m.setToast(toastError, "No active thread")
		}
		if sc.Raw == "" {
			return m, m.setToast(toastError, "Usage: /steer <instruction>")
		}
		if caps := m.activeCapabilities(); caps != nil && !caps.Turns.SupportsActiveSteering {
			return m, m.setToast(toastError, "Active provider does not support steering")
		}
		return m.dispatchUserMessage(sc.Raw, domain.DispatchSteerActive)

	case "queue":
		if m.activeThreadID == "" {
			return m, m.setToast(toastError, "No active thread")
		}
		if sc.Raw == "" {
			return m, m.setToast(toastError, "Usage: /queue <message>")
		}
		return m.dispatchUserMessage(sc.Raw, domain.DispatchQueueAfterActive)

	case "workflow":
		m.openContext(inspectorTabWorkflows)
		m.recalculateLayout()
		if len(sc.Args) > 0 && strings.EqualFold(sc.Args[0], "resume") {
			var runID domain.WorkflowRunID
			if len(sc.Args) > 1 {
				runID = domain.WorkflowRunID(sc.Args[1])
			} else if len(m.workflows) > 0 {
				runID = m.workflows[clampInt(m.inspector.workflowCursor, 0, len(m.workflows)-1)].Run.ID
			}
			if runID != "" {
				return m, m.resumeWorkflowCmd(runID)
			}
		}
		if pid := m.activeProjectID(); pid != "" {
			return m, m.loadWorkflowsCmd(pid)
		}
		return m, nil

	default:
		return m, m.setToast(toastError, fmt.Sprintf("Unknown command /%s (type /help)", sc.Name))
	}
}

func (m Model) executePaletteItem(item paletteItem) (Model, tea.Cmd) {
	switch item.Kind {
	case paletteKindThread:
		return m.selectThread(item.ThreadID)

	case paletteKindProvider:
		return m.applyProviderAndModelSelection(item.ProviderID, item.ModelID, false)

	case paletteKindModel:
		return m.applyProviderAndModelSelection(item.ProviderID, item.ModelID, true)

	case paletteKindCheckpoint:
		if m.activeThreadID == "" {
			return m, nil
		}
		m.openContext(inspectorTabDiff)
		m.inspector.SetDiffSource(diffSourceTurn)
		m.inspector.SelectCheckpointByID(item.CheckpointID)
		m.inspector.SetDiffLoading(true)
		m.recalculateLayout()
		return m, m.loadCheckpointDiffCmd(m.activeThreadID, item.CheckpointID)

	case paletteKindAction:
		switch item.ActionID {
		case "new_draft_thread":
			m.enterDraftMode()
			return m, m.setFocus(FocusComposer)
		case "new_thread":
			return m.openNewThreadModal("", false, "", "")
		case "new_worktree_thread":
			return m.openNewThreadModal("", true, "", "")
		case "open_model_picker":
			return m.openModelPicker(pickerFocusModels)
		case "toggle_plan_mode":
			return m.togglePlanMode()
		case "toggle_sidebar":
			return m.toggleInbox()
		case "toggle_inspector":
			return m.toggleDiffPanel()
		case "toggle_diff_maximize":
			m.openContext(inspectorTabDiff)
			m.diffMaximized = !m.diffMaximized
			m.inspector.SetMaximized(m.diffMaximized)
			m.recalculateLayout()
			return m, m.setFocus(FocusInspector)
		case "toggle_sidebar_grouping":
			grouped := m.sidebar.ToggleGrouping()
			if grouped {
				return m, m.setToast(toastInfo, "Sidebar: Project tree view")
			}
			return m, m.setToast(toastInfo, "Sidebar: Inbox view")
		case "toggle_pin_thread":
			return m.executeSlashCommand(SlashCommand{Name: "pin"})
		case "toggle_settle_thread":
			return m.executeSlashCommand(SlashCommand{Name: "settle"})
		case "rename_thread":
			return m.executeSlashCommand(SlashCommand{Name: "rename"})
		case "diff_thread":
			return m.executeSlashCommand(SlashCommand{Name: "diff"})
		case "fork_thread":
			return m.executeSlashCommand(SlashCommand{Name: "fork"})
		case "stop_run":
			return m.executeSlashCommand(SlashCommand{Name: "stop"})
		case "toggle_tools":
			m.timeline.ToggleExpandTools()
			return m, nil
		case "mode_plan":
			return m.executeSlashCommand(SlashCommand{Name: "mode", Args: []string{"plan"}})
		case "mode_default":
			return m.executeSlashCommand(SlashCommand{Name: "mode", Args: []string{"default"}})
		case "tab_workflows":
			return m, m.openContext(inspectorTabWorkflows)
		case "tab_info":
			focusCmd := m.openContext(inspectorTabDetails)
			if wd := m.activeWorkspaceDir(); wd != "" {
				return m, tea.Batch(focusCmd, m.loadGitStatusCmd(wd))
			}
			return m, focusCmd
		case "tab_subagents":
			return m, m.openContext(inspectorTabSubagents)
		case "refresh_models":
			m.discoveringModels = true
			return m, tea.Batch(m.loadProvidersCmd(), m.discoverModelsCmd(), m.setToast(toastInfo, "Refreshing live provider models..."))
		case "refresh":
			m.discoveringModels = true
			return m, tea.Batch(m.loadSnapshotCmd(), m.loadProvidersCmd(), m.discoverModelsCmd())
		case "help":
			m.helpModal.Open(m.width, m.height)
			m.overlay = OverlayHelp
			return m, nil
		case "quit":
			m.Close()
			return m, tea.Quit
		}
	}
	return m, nil
}

func (m *Model) updateComposerPillRects(composerY, composerH int, queued []queuedRunSummary) {
	pillY := composerY + composerH - 2
	baseX := m.composerRect.x + 2
	spans := m.composer.PillSpans(m.buildComposerRenderCtx(queued))
	offset := func(r paneRect) paneRect {
		if r.w <= 0 || r.h <= 0 {
			return paneRect{}
		}
		return paneRect{x: baseX + r.x, y: pillY, w: r.w, h: 1}
	}
	m.modelPillRect = offset(spans.model)
	m.permPillRect = offset(spans.perm)
	m.planPillRect = offset(spans.plan)
	m.worktreePillRect = offset(spans.worktree)
}

func (m *Model) setFocus(pane FocusPane) tea.Cmd {
	if pane != FocusInspector && pane != FocusSidebar && m.contextOverlaid() {
		m.showInspector = m.activeThreadID != "" && m.width >= contextDockWidth
		m.diffMaximized = false
		m.inspector.SetMaximized(false)
		m.recalculateLayout()
	}
	m.focus = pane
	m.sidebar.SetFocused(pane == FocusSidebar)
	m.timeline.SetFocused(pane == FocusTimeline, pane == FocusRuntimeRequest)
	m.inspector.SetFocused(pane == FocusInspector)
	return m.composer.SetFocused(pane == FocusComposer)
}

func (m *Model) cycleFocus(delta int) tea.Cmd {
	ring := []FocusPane{FocusComposer}
	if m.timeline.PendingRequest() != nil && !m.diffMaximized {
		ring = append(ring, FocusRuntimeRequest)
	}
	if m.timelineRect.h > 0 && !m.diffMaximized {
		ring = append(ring, FocusTimeline)
	}
	if m.showSidebar && m.sidebar.width > 4 && !m.diffMaximized {
		ring = append(ring, FocusSidebar)
	}
	if m.inspectorRect.w > 0 {
		ring = append(ring, FocusInspector)
	}

	curIdx := 0
	for i, p := range ring {
		if p == m.focus {
			curIdx = i
			break
		}
	}
	next := ring[(curIdx+delta+len(ring))%len(ring)]
	return m.setFocus(next)
}

func (m *Model) setToast(level toastKind, text string) tea.Cmd {
	m.toastLevel = level
	m.toastText = text
	m.toastID++
	id := m.toastID
	m.recalculateLayout()
	if level == toastInfo || level == toastSuccess {
		return tea.Tick(4*time.Second, func(time.Time) tea.Msg {
			return toastDismissMsg{id: id}
		})
	}
	return nil
}

func (m Model) activeShell() *domain.ThreadShell {
	if m.activeProj != nil {
		sh := domain.BuildThreadShell(*m.activeProj)
		return &sh
	}
	for i := range m.threads {
		if m.threads[i].ID == m.activeThreadID {
			sh := m.threads[i]
			return &sh
		}
	}
	return nil
}

func (m Model) activeProjectID() domain.ProjectID {
	if m.activeProj != nil && m.activeProj.Thread.ProjectID != "" {
		return m.activeProj.Thread.ProjectID
	}
	if m.draftMode && m.draft.ProjectID != "" {
		return m.draft.ProjectID
	}
	if m.initialProject != "" {
		return m.initialProject
	}
	if len(m.projects) > 0 {
		return m.projects[0].ID
	}
	return ""
}

func (m Model) findProject(id domain.ProjectID) *domain.Project {
	for i := range m.projects {
		if m.projects[i].ID == id {
			p := m.projects[i]
			return &p
		}
	}
	return nil
}

func (m Model) activeWorkspaceDir() string {
	if m.activeProj != nil && strings.TrimSpace(m.activeProj.Thread.WorktreePath) != "" {
		return m.activeProj.Thread.WorktreePath
	}
	if p := m.findProject(m.activeProjectID()); p != nil {
		return p.WorkspaceRoot
	}
	return ""
}

func (m Model) findProvider(id domain.ProviderInstanceID) *provider.ProbeResult {
	for i := range m.providers {
		if m.providers[i].InstanceID == id {
			p := m.providers[i]
			return &p
		}
	}
	return nil
}

func (m Model) activeProvider() *provider.ProbeResult {
	if m.activeProj == nil {
		if m.draftMode {
			return m.findProvider(m.draft.ProviderID)
		}
		return nil
	}
	return m.findProvider(m.activeProj.Thread.ProviderInstanceID)
}

func (m Model) activeCapabilities() *domain.ProviderCapabilities {
	if p := m.activeProvider(); p != nil {
		caps := p.Capabilities
		return &caps
	}
	if m.activeProj != nil && len(m.activeProj.ProviderSessions) > 0 {
		caps := m.activeProj.ProviderSessions[len(m.activeProj.ProviderSessions)-1].Capabilities
		return &caps
	}
	return nil
}

func (m Model) queuedRuns() []queuedRunSummary {
	if m.activeProj == nil {
		return nil
	}
	msgByID := make(map[domain.MessageID]string, len(m.activeProj.Messages))
	for _, msg := range m.activeProj.Messages {
		msgByID[msg.ID] = msg.Text
	}
	queuedItemTexts := make([]string, 0)
	for _, it := range m.activeProj.TurnItems {
		if it.Type == domain.TurnItemUserMessage && it.InputIntent == domain.InputIntentQueuedTurn {
			queuedItemTexts = append(queuedItemTexts, it.Text)
		}
	}

	var out []queuedRunSummary
	qIdx := 0
	for _, r := range m.activeProj.Runs {
		if r.Status != domain.RunStatusQueued {
			continue
		}
		text := msgByID[r.UserMessageID]
		if text == "" && qIdx < len(queuedItemTexts) {
			text = queuedItemTexts[qIdx]
		}
		qIdx++
		out = append(out, queuedRunSummary{
			RunID: r.ID,
			Text:  text,
		})
	}
	return out
}

func (m Model) resolveCheckpointArg(arg string) (domain.Checkpoint, bool) {
	if m.activeProj == nil {
		return domain.Checkpoint{}, false
	}
	clean := strings.TrimPrefix(strings.TrimSpace(arg), "#")
	if ord, err := strconv.Atoi(clean); err == nil {
		for _, cp := range m.activeProj.Checkpoints {
			if cp.OrdinalWithinScope == ord {
				return cp, true
			}
		}
	}
	for _, cp := range m.activeProj.Checkpoints {
		if string(cp.ID) == arg || strings.HasPrefix(string(cp.ID), arg) || strings.HasPrefix(cp.CommitSHA, arg) {
			return cp, true
		}
	}
	return domain.Checkpoint{}, false
}

func (m Model) buildComposerRenderCtx(queued []queuedRunSummary) composerRenderCtx {
	ctx := composerRenderCtx{
		Shell:              m.activeShell(),
		Caps:               m.activeCapabilities(),
		DraftMode:          m.draftMode || m.activeProj == nil,
		DefaultFollowUp:    m.defaultConfig.Defaults.FollowUpBehavior,
		QueuedRuns:         queued,
		EditingQueuedRunID: m.editingQueuedRunID,
		PendingApproval:    m.timeline.requestWidget.IsPendingApproval(),
		PendingInput:       m.timeline.requestWidget.IsPendingQuestion(),
	}

	var provID domain.ProviderInstanceID
	var sel domain.ModelSelection
	if ctx.DraftMode {
		provID = m.draft.ProviderID
		sel = domain.ModelSelection{
			InstanceID: m.draft.ProviderID,
			Model:      m.draft.Model,
			Options:    m.draft.Options,
		}
		ctx.RuntimeMode = m.draft.RuntimeMode
		ctx.InteractionMode = m.draft.InteractionMode
		ctx.UseWorktree = m.draft.UseWorktree
	} else {
		th := m.activeProj.Thread
		provID = th.ProviderInstanceID
		sel = th.ModelSelection
		ctx.RuntimeMode = th.RuntimeMode
		ctx.InteractionMode = th.InteractionMode
	}

	ctx.ProviderLabel = string(provID)
	if p := m.findProvider(provID); p != nil {
		if strings.TrimSpace(p.DisplayName) != "" {
			ctx.ProviderLabel = p.DisplayName
		}
		for _, mod := range p.Models {
			if strings.EqualFold(mod.ID, sel.Model) && strings.TrimSpace(mod.DisplayName) != "" {
				ctx.ModelLabel = mod.DisplayName
				break
			}
		}
	}
	if ctx.ModelLabel == "" {
		ctx.ModelLabel = sel.Model
	}
	ctx.EffortLabel = extractEffortFromOptions(sel.Options)
	ctx.FastMode = isFastModeEnabled(sel.Options)
	return ctx
}

func (m Model) renderToastBar(width int) string {
	style := m.theme.ToastInfo
	switch m.toastLevel {
	case toastSuccess:
		style = m.theme.ToastSuccess
	case toastError:
		style = m.theme.ToastError
	}
	return clipLinesToWidth(style.Width(width).Render(truncateString(m.toastText, max(width-2, 8))), width)
}

func (m Model) renderFooterBar(width int) string {
	var legend string
	switch m.focus {
	case FocusSidebar:
		legend = "↑/↓ nav · Enter open · p pin · s settle · u undo · r rename · d delete · n draft · N modal · g view · / filter · ? help"
	case FocusInspector:
		legend = "1–4 views   [ ] diff source   z maximize   Esc back   ? help"
	case FocusRuntimeRequest:
		legend = "1-9 instant pick · ←/→/↑/↓ select · Space toggle · f feedback · d deny · Enter confirm · Esc dismiss"
	case FocusTimeline:
		legend = "j/k/n/p select · Enter toggle/diff · 1-3 plan actions · g/G top/bottom · e tools · i composer · ? help"
	default:
		inbox := "Ctrl+B inbox"
		count := 0
		for _, thread := range m.threads {
			if thread.ID != m.activeThreadID && thread.PendingRuntimeRequest != nil {
				count++
			}
		}
		if count > 0 {
			inbox += fmt.Sprintf(" (%d)", count)
		}
		legend = inbox + "   Ctrl+K commands   Ctrl+O model   ? help"
	}
	right := ""
	if project := m.findProject(m.activeProjectID()); project != nil && width >= visualWidth(legend)+visualWidth(project.Title)+5 {
		right = project.Title
	}
	return m.theme.FooterBar.Width(width).Render(alignLeftRight(legend, right, width-2))
}

func extractUserPrompts(p *domain.ThreadProjection) []string {
	if p == nil {
		return nil
	}
	var prompts []string
	for _, it := range p.TurnItems {
		if it.Type == domain.TurnItemUserMessage && strings.TrimSpace(it.Text) != "" {
			prompts = append(prompts, it.Text)
		}
	}
	if len(prompts) == 0 {
		for _, m := range p.Messages {
			if m.Role == domain.MessageRoleUser && strings.TrimSpace(m.Text) != "" {
				prompts = append(prompts, m.Text)
			}
		}
	}
	return prompts
}

func findPromptForCheckpoint(p *domain.ThreadProjection, cp domain.Checkpoint) string {
	if p == nil {
		return ""
	}
	if cp.RunID != nil {
		for _, it := range p.TurnItems {
			if it.Type == domain.TurnItemUserMessage && it.RunID != nil && *it.RunID == *cp.RunID && strings.TrimSpace(it.Text) != "" {
				return it.Text
			}
		}
		for _, r := range p.Runs {
			if r.ID == *cp.RunID {
				for _, m := range p.Messages {
					if m.ID == r.UserMessageID && strings.TrimSpace(m.Text) != "" {
						return m.Text
					}
				}
			}
		}
	}
	for i := len(p.TurnItems) - 1; i >= 0; i-- {
		if p.TurnItems[i].Type == domain.TurnItemUserMessage && strings.TrimSpace(p.TurnItems[i].Text) != "" {
			return p.TurnItems[i].Text
		}
	}
	return ""
}
