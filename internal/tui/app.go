package tui

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

// FocusPane identifies which pane currently owns keyboard input.
type FocusPane int

const (
	FocusComposer FocusPane = iota
	FocusTimeline
	FocusSidebar
	FocusInspector
	FocusRuntimeRequest
)

// OverlayKind identifies which modal overlay (if any) is currently open.
type OverlayKind int

const (
	OverlayNone OverlayKind = iota
	OverlayPalette
	OverlayNewThread
	OverlayHelp
	OverlayRollbackConfirm
)

type toastKind int

const (
	toastInfo toastKind = iota
	toastSuccess
	toastError
)

// Internal tea.Msg types produced by async backend commands.
type (
	snapshotLoadedMsg struct {
		snapshot domain.ShellSnapshot
		err      error
	}
	providersLoadedMsg struct {
		providers []provider.ProbeResult
		err       error
	}
	threadLoadedMsg struct {
		projection domain.ThreadProjection
		err        error
	}
	threadCreatedMsg struct {
		projection domain.ThreadProjection
		err        error
	}
	threadForkedMsg struct {
		projection domain.ThreadProjection
		err        error
	}
	workflowsLoadedMsg struct {
		workflows []WorkflowOverview
		err       error
	}
	diffLoadedMsg struct {
		threadID domain.ThreadID
		diff     *checkpoint.DiffResult
		err      error
	}
	actionResultMsg struct {
		notice string
		err    error
		reload bool
	}
	subscribedMsg struct {
		ch    <-chan Event
		unsub func()
		err   error
	}
	backendEventMsg struct {
		event Event
		ok    bool
	}
)

// subState holds the live subscription channel behind a pointer so Bubble Tea value copies
// share a single cleanup handle cleanly.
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

// Model is the root Bubble Tea model for the xocode interactive TUI.
type Model struct {
	backend Backend
	ctx     context.Context
	theme   Theme
	sub     *subState

	initialProject domain.ProjectID
	initialThread  domain.ThreadID

	// Terminal dimensions & responsive pane toggles
	width               int
	height              int
	showSidebar         bool
	showInspector       bool
	userToggledSidebar  bool
	userToggledInspect  bool
	focus               FocusPane
	overlay             OverlayKind
	toastText           string
	toastLevel          toastKind
	loadingSnapshot     bool
	loadingThread       bool
	subscriptionStarted bool

	// Domain state
	projects        []domain.Project
	threads         []domain.ThreadShell
	archivedThreads []domain.ThreadShell
	providers       []provider.ProbeResult
	activeThreadID  domain.ThreadID
	activeProj      *domain.ThreadProjection
	workflows       []WorkflowOverview

	// Child pane & overlay models
	sidebar   sidebarModel
	timeline  timelineModel
	inspector inspectorModel
	composer  composerModel
	newModal  newThreadModal
	rollback  rollbackModal
	palette   paletteModel
}

// NewModel creates a new Bubble Tea Model wired to the given Backend.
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

	m := Model{
		backend:        backend,
		ctx:            cfg.ctx,
		theme:          theme,
		sub:            &subState{},
		initialProject: cfg.initialProject,
		initialThread:  cfg.initialThread,
		width:          120,
		height:         36,
		showSidebar:    true,
		showInspector:  true,
		focus:          FocusComposer,
		overlay:        OverlayNone,
		sidebar:        newSidebarModel(theme),
		timeline:       newTimelineModel(theme),
		inspector:      newInspectorModel(theme),
		composer:       newComposerModel(theme),
		newModal:       newNewThreadModal(theme),
		palette:        newPaletteModel(theme),
	}
	m.recalculateLayout()
	return m
}

// Run launches the interactive full-screen Bubble Tea program until exit or context cancellation.
func Run(ctx context.Context, backend Backend, opts ...Option) error {
	if ctx == nil {
		ctx = context.Background()
	}
	allOpts := append([]Option{WithContext(ctx)}, opts...)
	m := NewModel(backend, allOpts...)
	defer m.Close()

	prog := tea.NewProgram(
		m,
		tea.WithAltScreen(),
		tea.WithMouseCellMotion(),
		tea.WithContext(ctx),
	)
	_, err := prog.Run()
	return err
}

// Close releases any active backend event subscription.
func (m Model) Close() {
	if m.sub != nil {
		m.sub.close()
	}
}

// ActiveThreadID returns the currently selected thread ID, if any.
func (m Model) ActiveThreadID() domain.ThreadID {
	return m.activeThreadID
}

// ActiveProjection returns the currently loaded thread projection, if any.
func (m Model) ActiveProjection() *domain.ThreadProjection {
	return m.activeProj
}

// Focus returns the currently focused pane.
func (m Model) Focus() FocusPane {
	return m.focus
}

// Overlay returns the currently active overlay.
func (m Model) Overlay() OverlayKind {
	return m.overlay
}

// Init kicks off initial snapshot, provider probe, and live event subscription commands.
func (m Model) Init() tea.Cmd {
	if m.backend == nil {
		return nil
	}
	return tea.Batch(
		m.loadSnapshotCmd(),
		m.loadProvidersCmd(),
		m.subscribeCmd(),
	)
}

// Update processes Bubble Tea messages, keyboard/mouse input, and backend events.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.handleResize(msg.Width, msg.Height)
		return m, nil

	case snapshotLoadedMsg:
		m.loadingSnapshot = false
		if msg.err != nil {
			m.setToast(toastError, "Failed to load state: "+msg.err.Error())
			return m, nil
		}
		m.projects = msg.snapshot.Projects
		m.threads = msg.snapshot.Threads
		m.archivedThreads = msg.snapshot.ArchivedThreads
		m.sidebar.SetData(m.projects, m.threads, m.archivedThreads)

		var cmds []tea.Cmd
		// Choose initial or preserved active thread.
		targetThread := m.activeThreadID
		if targetThread == "" && m.initialThread != "" {
			targetThread = m.initialThread
		}
		if targetThread == "" {
			if first, ok := m.sidebar.FirstThread(); ok {
				targetThread = first.ID
			}
		}
		if targetThread != "" {
			m.activeThreadID = targetThread
			m.sidebar.SetActiveThread(targetThread)
			m.loadingThread = true
			cmds = append(cmds, m.loadThreadCmd(targetThread))
		}
		if pid := m.activeProjectID(); pid != "" {
			cmds = append(cmds, m.loadWorkflowsCmd(pid))
		}
		return m, tea.Batch(cmds...)

	case providersLoadedMsg:
		if msg.err != nil {
			m.setToast(toastError, "Provider probe failed: "+msg.err.Error())
			return m, nil
		}
		m.providers = msg.providers
		m.inspector.SetProjection(m.activeProj, m.activeProvider())
		return m, nil

	case threadLoadedMsg:
		m.loadingThread = false
		if msg.err != nil {
			m.setToast(toastError, "Failed to load thread: "+msg.err.Error())
			return m, nil
		}
		return m.applyThreadProjection(msg.projection, true)

	case threadCreatedMsg:
		if msg.err != nil {
			m.setToast(toastError, "Create thread failed: "+msg.err.Error())
			return m, nil
		}
		m.setToast(toastSuccess, "Created thread: "+msg.projection.Thread.Title)
		m.activeThreadID = msg.projection.Thread.ID
		shell := domain.BuildThreadShell(msg.projection)
		m.threads = upsertShell(m.threads, shell)
		m.sidebar.UpsertThread(shell, false)
		m.sidebar.SetActiveThread(shell.ID)
		m, cmd := m.applyThreadProjection(msg.projection, false)
		focusCmd := m.setFocus(FocusComposer)
		return m, tea.Batch(cmd, focusCmd)

	case threadForkedMsg:
		if msg.err != nil {
			m.setToast(toastError, "Fork failed: "+msg.err.Error())
			return m, nil
		}
		m.setToast(toastSuccess, "Forked thread: "+msg.projection.Thread.Title)
		m.activeThreadID = msg.projection.Thread.ID
		shell := domain.BuildThreadShell(msg.projection)
		m.threads = upsertShell(m.threads, shell)
		m.sidebar.UpsertThread(shell, false)
		m.sidebar.SetActiveThread(shell.ID)
		m, cmd := m.applyThreadProjection(msg.projection, false)
		return m, cmd

	case workflowsLoadedMsg:
		if msg.err != nil {
			m.setToast(toastError, "Failed to load workflows: "+msg.err.Error())
			return m, nil
		}
		m.workflows = msg.workflows
		m.inspector.SetWorkflows(m.workflows)
		return m, nil

	case diffLoadedMsg:
		if msg.threadID == m.activeThreadID {
			m.inspector.SetDiffResult(msg.diff, msg.err)
		}
		if msg.err != nil {
			m.setToast(toastError, "Diff failed: "+msg.err.Error())
		}
		return m, nil

	case actionResultMsg:
		if msg.err != nil {
			m.setToast(toastError, msg.err.Error())
			return m, nil
		}
		if msg.notice != "" {
			m.setToast(toastSuccess, msg.notice)
		}
		if msg.reload && m.activeThreadID != "" {
			return m, tea.Batch(m.loadSnapshotCmd(), m.loadThreadCmd(m.activeThreadID))
		}
		return m, nil

	case subscribedMsg:
		if msg.err != nil {
			m.setToast(toastError, "Event stream unavailable: "+msg.err.Error())
			return m, nil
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
		if m.overlay == OverlayNone {
			return m, m.timeline.UpdateViewport(msg)
		}
		return m, nil

	case tea.KeyMsg:
		return m.handleKeyMsg(msg)
	}

	// Pass non-key messages (e.g., cursor blink ticks) to active text inputs.
	if m.overlay == OverlayNone && m.focus == FocusComposer {
		return m, m.composer.Update(msg)
	}
	return m, nil
}

func (m Model) applyThreadProjection(proj domain.ThreadProjection, autoLoadDiff bool) (Model, tea.Cmd) {
	hadPending := m.timeline.PendingRequest() != nil
	pCopy := proj
	m.activeProj = &pCopy
	m.activeThreadID = proj.Thread.ID

	shell := domain.BuildThreadShell(proj)
	m.threads = upsertShell(m.threads, shell)
	m.sidebar.UpsertThread(shell, false)
	m.sidebar.SetActiveThread(proj.Thread.ID)

	m.timeline.SetProjection(m.activeProj)
	m.inspector.SetProjection(m.activeProj, m.activeProvider())
	m.recalculateLayout()

	var cmds []tea.Cmd
	hasPending := m.timeline.PendingRequest() != nil
	if hasPending && !hadPending && strings.TrimSpace(m.composer.Value()) == "" && m.overlay == OverlayNone {
		cmds = append(cmds, m.setFocus(FocusRuntimeRequest))
	} else if !hasPending && m.focus == FocusRuntimeRequest {
		cmds = append(cmds, m.setFocus(FocusComposer))
	}

	if autoLoadDiff && m.showInspector && m.inspector.tab == inspectorTabCheckpoints && len(proj.Checkpoints) > 0 {
		if cp, ok := m.inspector.SelectedCheckpoint(); ok {
			m.inspector.SetDiffLoading(true)
			cmds = append(cmds, m.loadCheckpointDiffCmd(proj.Thread.ID, cp.ID))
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
			m.activeThreadID = ""
			m.activeProj = nil
			m.timeline.SetProjection(nil)
			m.inspector.SetProjection(nil, nil)
			if first, ok := m.sidebar.FirstThread(); ok {
				m.activeThreadID = first.ID
				m.sidebar.SetActiveThread(first.ID)
				return m, m.loadThreadCmd(first.ID)
			}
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
			m.setToast(toastError, ev.Err.Error())
		} else if ev.Message != "" {
			m.setToast(toastInfo, ev.Message)
		}
		return m, nil
	}
	return m, nil
}

func (m Model) handleKeyMsg(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// Always allow hard quit.
	if msg.String() == "ctrl+q" {
		m.Close()
		return m, tea.Quit
	}

	// Route to active modal overlay first.
	if m.overlay != OverlayNone {
		return m.handleOverlayKey(msg)
	}

	// Global shortcuts
	switch msg.String() {
	case "ctrl+c":
		if shell := m.activeShell(); shell != nil && shell.ActiveRunID != nil {
			return m, m.interruptActiveRunCmd("Interrupted by user (Ctrl+C)")
		}
		m.Close()
		return m, tea.Quit

	case "ctrl+k", "ctrl+p":
		m.overlay = OverlayPalette
		cmd := m.palette.Open(m.threads, m.providers, m.activeProj)
		return m, cmd

	case "ctrl+n":
		return m.openNewThreadModal("", false, "")

	case "ctrl+b":
		m.showSidebar = !m.showSidebar
		m.userToggledSidebar = true
		if m.showSidebar && m.width < 120 {
			m.showInspector = false
		}
		if !m.showSidebar && m.focus == FocusSidebar {
			m.setFocus(FocusComposer)
		}
		m.recalculateLayout()
		return m, nil

	case "ctrl+i":
		m.showInspector = !m.showInspector
		m.userToggledInspect = true
		if m.showInspector && m.width < 120 {
			m.showSidebar = false
		}
		if !m.showInspector && m.focus == FocusInspector {
			m.setFocus(FocusComposer)
		}
		m.recalculateLayout()
		if m.showInspector && m.inspector.tab == inspectorTabCheckpoints && m.activeProj != nil && len(m.activeProj.Checkpoints) > 0 && m.inspector.diffResult == nil {
			if cp, ok := m.inspector.SelectedCheckpoint(); ok {
				m.inspector.SetDiffLoading(true)
				return m, m.loadCheckpointDiffCmd(m.activeThreadID, cp.ID)
			}
		}
		return m, nil

	case "ctrl+e":
		expanded := m.timeline.ToggleExpandTools()
		if expanded {
			m.setToast(toastInfo, "Expanded tool-call outputs")
		} else {
			m.setToast(toastInfo, "Collapsed tool-call outputs")
		}
		return m, nil

	case "ctrl+a":
		if m.timeline.PendingRequest() != nil {
			if m.focus == FocusRuntimeRequest {
				return m, m.setFocus(FocusComposer)
			}
			return m, m.setFocus(FocusRuntimeRequest)
		}
		return m, nil
	}

	// Tab cycles focus across panes unless a multi-question runtime request is consuming Tab.
	if msg.String() == "tab" || msg.String() == "shift+tab" {
		if m.focus == FocusRuntimeRequest && m.timeline.requestWidget.HasPending() {
			req := m.timeline.requestWidget.request
			if req != nil && req.Kind == domain.RequestKindUserInput && len(req.Questions) > 1 {
				act, cmd := m.timeline.requestWidget.Update(msg)
				return m.applyRequestAction(act, cmd)
			}
		}
		delta := 1
		if msg.String() == "shift+tab" {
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

func (m Model) handleOverlayKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch m.overlay {
	case OverlayHelp:
		if msg.String() == "esc" || msg.String() == "?" || msg.String() == "enter" || msg.String() == "q" {
			m.overlay = OverlayNone
		}
		return m, nil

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

	case OverlayRollbackConfirm:
		switch msg.String() {
		case "esc", "n", "q":
			m.overlay = OverlayNone
			return m, nil
		case "enter", "y":
			if !m.rollback.canRollback {
				m.overlay = OverlayNone
				m.setToast(toastError, "Rollback rejected: provider does not support conversation rollback")
				return m, nil
			}
			input := RollbackCheckpointInput{
				ThreadID:     m.rollback.threadID,
				ScopeID:      m.rollback.checkpoint.ScopeID,
				CheckpointID: m.rollback.checkpoint.ID,
				RestoreFiles: true,
			}
			m.overlay = OverlayNone
			return m, m.rollbackCheckpointCmd(input)
		}
		return m, nil
	}
	return m, nil
}

func (m Model) handleComposerKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "alt+enter", "ctrl+j":
		m.composer.InsertNewline()
		return m, nil
	case "enter":
		text := strings.TrimSpace(m.composer.Value())
		if text == "" {
			return m, nil
		}
		m.composer.Reset()
		if sc, ok := ParseSlashCommand(text); ok {
			return m.executeSlashCommand(sc)
		}
		return m.dispatchUserMessage(text, "")
	case "esc":
		if strings.TrimSpace(m.composer.Value()) != "" {
			m.composer.Reset()
			return m, nil
		}
		return m, m.setFocus(FocusTimeline)
	default:
		return m, m.composer.Update(msg)
	}
}

func (m Model) handleSidebarKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.sidebar.filtering {
		switch msg.String() {
		case "esc":
			m.sidebar.ClearFilter()
			return m, nil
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
	case "enter":
		if th, ok := m.sidebar.SelectedThread(); ok {
			return m.selectThread(th.ID)
		}
		return m, nil
	case "n":
		return m.openNewThreadModal("", false, "")
	case "a":
		if th, ok := m.sidebar.SelectedThread(); ok {
			return m, m.archiveThreadCmd(th.ID, th.ArchivedAt == nil)
		}
		return m, nil
	case "A":
		m.sidebar.showArchived = !m.sidebar.showArchived
		m.sidebar.rebuildRows()
		return m, nil
	case "d":
		if th, ok := m.sidebar.SelectedThread(); ok {
			return m, m.deleteThreadCmd(th.ID)
		}
		return m, nil
	case "esc":
		return m, m.setFocus(FocusComposer)
	}
	return m, nil
}

func (m Model) handleTimelineKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "i":
		return m, m.setFocus(FocusComposer)
	case "e":
		m.timeline.ToggleExpandTools()
		return m, nil
	case "?":
		m.overlay = OverlayHelp
		return m, nil
	default:
		return m, m.timeline.UpdateViewport(msg)
	}
}

func (m Model) handleInspectorKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if msg.String() == "esc" {
		return m, m.setFocus(FocusComposer)
	}
	act, cmd := m.inspector.Update(msg)
	var cmds []tea.Cmd
	if cmd != nil {
		cmds = append(cmds, cmd)
	}
	if act.loadCheckpointDiff != nil && m.activeThreadID != "" {
		m.inspector.SetDiffLoading(true)
		cmds = append(cmds, m.loadCheckpointDiffCmd(m.activeThreadID, *act.loadCheckpointDiff))
	}
	if act.loadThreadDiff && m.activeThreadID != "" {
		m.inspector.SetDiffLoading(true)
		cmds = append(cmds, m.loadThreadDiffCmd(m.activeThreadID))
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
	m.activeThreadID = id
	m.sidebar.SetActiveThread(id)
	m.loadingThread = true
	focusCmd := m.setFocus(FocusComposer)
	return m, tea.Batch(m.loadThreadCmd(id), focusCmd)
}

func (m Model) openNewThreadModal(title string, worktree bool, branch string) (Model, tea.Cmd) {
	m.overlay = OverlayNewThread
	cmd := m.newModal.Open(m.projects, m.providers, m.activeProjectID(), title, worktree, branch)
	return m, cmd
}

func (m *Model) openRollbackModal(cp domain.Checkpoint) {
	canRollback := false
	if caps := m.activeCapabilities(); caps != nil {
		canRollback = caps.CanRollbackWithConversation()
	}
	m.rollback = rollbackModal{
		theme:       m.theme,
		threadID:    m.activeThreadID,
		checkpoint:  cp,
		canRollback: canRollback,
	}
	m.overlay = OverlayRollbackConfirm
}

func (m Model) dispatchUserMessage(text string, explicitMode domain.DispatchModeType) (Model, tea.Cmd) {
	if m.activeThreadID == "" {
		m.setToast(toastError, "No active thread. Press Ctrl+N or type /new to create one.")
		return m, nil
	}
	mode := explicitMode
	if mode == "" {
		if shell := m.activeShell(); shell != nil && shell.ActiveRunID != nil {
			mode = domain.DispatchQueueAfterActive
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

func (m Model) executeSlashCommand(sc SlashCommand) (Model, tea.Cmd) {
	switch sc.Name {
	case "new":
		return m.openNewThreadModal(sc.Raw, false, "")

	case "worktree":
		return m.openNewThreadModal("", true, sc.Raw)

	case "help", "":
		m.overlay = OverlayHelp
		return m, nil

	case "quit", "exit":
		m.Close()
		return m, tea.Quit

	case "mode":
		if m.activeThreadID == "" {
			m.setToast(toastError, "No active thread selected")
			return m, nil
		}
		if len(sc.Args) == 0 {
			if m.activeProj != nil {
				m.setToast(toastInfo, fmt.Sprintf("Runtime: %s · Interaction: %s", m.activeProj.Thread.RuntimeMode, m.activeProj.Thread.InteractionMode))
			}
			return m, nil
		}
		arg := strings.ToLower(sc.Args[0])
		if arg == string(domain.InteractionModeDefault) || arg == string(domain.InteractionModePlan) {
			im := domain.InteractionMode(arg)
			if caps := m.activeCapabilities(); caps != nil && !caps.SupportsInteractionMode(im) {
				m.setToast(toastError, fmt.Sprintf("Provider does not support interaction mode %q", im))
				return m, nil
			}
			return m, m.setInteractionModeCmd(m.activeThreadID, im)
		}
		rm := normalizeRuntimeModeArg(arg)
		if !domain.ValidRuntimeMode(rm) {
			m.setToast(toastError, fmt.Sprintf("Unknown mode %q (use approval-required, auto-accept-edits, auto, full-access, plan, default)", arg))
			return m, nil
		}
		if caps := m.activeCapabilities(); caps != nil && !caps.SupportsRuntimeMode(rm) {
			m.setToast(toastError, fmt.Sprintf("Provider does not support runtime mode %q", rm))
			return m, nil
		}
		return m, m.setRuntimeModeCmd(m.activeThreadID, rm)

	case "model":
		if m.activeThreadID == "" || m.activeProj == nil {
			m.setToast(toastError, "No active thread selected")
			return m, nil
		}
		if len(sc.Args) == 0 {
			m.setToast(toastInfo, "Current model: "+m.activeProj.Thread.ModelSelection.Model)
			return m, nil
		}
		sel := m.activeProj.Thread.ModelSelection
		sel.Model = sc.Args[0]
		return m, m.setModelSelectionCmd(m.activeThreadID, sel)

	case "provider":
		if m.activeThreadID == "" {
			m.setToast(toastError, "No active thread selected")
			return m, nil
		}
		if len(sc.Args) == 0 {
			if m.activeProj != nil {
				m.setToast(toastInfo, "Current provider: "+string(m.activeProj.Thread.ProviderInstanceID))
			}
			return m, nil
		}
		instID := domain.ProviderInstanceID(sc.Args[0])
		modelID := ""
		if len(sc.Args) > 1 {
			modelID = sc.Args[1]
		} else if p := m.findProvider(instID); p != nil {
			modelID = p.DefaultModel
		}
		return m, m.switchProviderCmd(m.activeThreadID, domain.ModelSelection{
			InstanceID: instID,
			Model:      modelID,
		})

	case "fork":
		if m.activeThreadID == "" {
			m.setToast(toastError, "No active thread to fork")
			return m, nil
		}
		return m, m.forkThreadCmd(ForkThreadInput{
			SourceThreadID: m.activeThreadID,
			SourcePoint:    domain.ThreadForkSourcePoint{Type: "latest_stable"},
			Title:          sc.Raw,
		})

	case "diff":
		if m.activeThreadID == "" {
			m.setToast(toastError, "No active thread for diff")
			return m, nil
		}
		m.showInspector = true
		m.userToggledInspect = true
		if m.width < 120 {
			m.showSidebar = false
		}
		m.inspector.SetTab(inspectorTabCheckpoints)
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
			m.setToast(toastError, "No checkpoints available to roll back")
			return m, nil
		}
		target := m.activeProj.Checkpoints[len(m.activeProj.Checkpoints)-1]
		if len(sc.Args) > 0 {
			cp, ok := m.resolveCheckpointArg(sc.Args[0])
			if !ok {
				m.setToast(toastError, fmt.Sprintf("Checkpoint %q not found", sc.Args[0]))
				return m, nil
			}
			target = cp
		}
		m.openRollbackModal(target)
		return m, nil

	case "stop":
		if m.activeThreadID == "" {
			m.setToast(toastError, "No active thread")
			return m, nil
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
			m.setToast(toastError, "No active thread")
			return m, nil
		}
		if sc.Raw == "" {
			m.setToast(toastError, "Usage: /steer <instruction>")
			return m, nil
		}
		if caps := m.activeCapabilities(); caps != nil && !caps.Turns.SupportsActiveSteering && !caps.Turns.SupportsSteeringByInterruptRestart {
			m.setToast(toastError, "Active provider does not support steering")
			return m, nil
		}
		return m.dispatchUserMessage(sc.Raw, domain.DispatchSteerActive)

	case "queue":
		if m.activeThreadID == "" {
			m.setToast(toastError, "No active thread")
			return m, nil
		}
		if sc.Raw == "" {
			m.setToast(toastError, "Usage: /queue <message>")
			return m, nil
		}
		return m.dispatchUserMessage(sc.Raw, domain.DispatchQueueAfterActive)

	case "workflow":
		m.showInspector = true
		m.userToggledInspect = true
		if m.width < 120 {
			m.showSidebar = false
		}
		m.inspector.SetTab(inspectorTabWorkflows)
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
		m.setToast(toastError, fmt.Sprintf("Unknown command /%s (type /help)", sc.Name))
		return m, nil
	}
}

func (m Model) executePaletteItem(item paletteItem) (Model, tea.Cmd) {
	switch item.Kind {
	case paletteKindThread:
		return m.selectThread(item.ThreadID)

	case paletteKindProvider:
		if m.activeThreadID == "" {
			m.setToast(toastError, "Select a thread before switching provider")
			return m, nil
		}
		return m, m.switchProviderCmd(m.activeThreadID, domain.ModelSelection{
			InstanceID: item.ProviderID,
			Model:      item.ModelID,
		})

	case paletteKindModel:
		if m.activeThreadID == "" {
			m.setToast(toastError, "Select a thread before switching model")
			return m, nil
		}
		return m, m.setModelSelectionCmd(m.activeThreadID, domain.ModelSelection{
			InstanceID: item.ProviderID,
			Model:      item.ModelID,
		})

	case paletteKindCheckpoint:
		if m.activeThreadID == "" {
			return m, nil
		}
		m.showInspector = true
		m.userToggledInspect = true
		if m.width < 120 {
			m.showSidebar = false
		}
		m.inspector.SetTab(inspectorTabCheckpoints)
		m.inspector.SelectCheckpointByID(item.CheckpointID)
		m.inspector.SetDiffLoading(true)
		m.recalculateLayout()
		return m, m.loadCheckpointDiffCmd(m.activeThreadID, item.CheckpointID)

	case paletteKindAction:
		switch item.ActionID {
		case "new_thread":
			return m.openNewThreadModal("", false, "")
		case "new_worktree_thread":
			return m.openNewThreadModal("", true, "")
		case "toggle_sidebar":
			m.showSidebar = !m.showSidebar
			m.userToggledSidebar = true
			if m.showSidebar && m.width < 120 {
				m.showInspector = false
			}
			m.recalculateLayout()
			return m, nil
		case "toggle_inspector":
			m.showInspector = !m.showInspector
			m.userToggledInspect = true
			if m.showInspector && m.width < 120 {
				m.showSidebar = false
			}
			m.recalculateLayout()
			return m, nil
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
			m.showInspector = true
			m.inspector.SetTab(inspectorTabWorkflows)
			m.recalculateLayout()
			return m, m.setFocus(FocusInspector)
		case "tab_info":
			m.showInspector = true
			m.inspector.SetTab(inspectorTabInfo)
			m.recalculateLayout()
			return m, m.setFocus(FocusInspector)
		case "tab_subagents":
			m.showInspector = true
			m.inspector.SetTab(inspectorTabSubagents)
			m.recalculateLayout()
			return m, m.setFocus(FocusInspector)
		case "refresh":
			return m, tea.Batch(m.loadSnapshotCmd(), m.loadProvidersCmd())
		case "help":
			m.overlay = OverlayHelp
			return m, nil
		case "quit":
			m.Close()
			return m, tea.Quit
		}
	}
	return m, nil
}

func (m *Model) handleResize(width, height int) {
	m.width = max(width, 20)
	m.height = max(height, 10)

	// Responsive auto-collapse when terminal shrinks, while respecting explicit wide defaults.
	if m.width < 90 {
		if !m.userToggledSidebar {
			m.showSidebar = false
		}
		if !m.userToggledInspect {
			m.showInspector = false
		}
		// Never allow both sidebars open simultaneously on narrow screens.
		if m.showSidebar && m.showInspector {
			m.showInspector = false
		}
	} else if m.width < 120 {
		if !m.userToggledInspect {
			m.showInspector = false
		}
		if !m.userToggledSidebar {
			m.showSidebar = true
		}
		if m.showSidebar && m.showInspector {
			m.showInspector = false
		}
	} else {
		if !m.userToggledSidebar {
			m.showSidebar = true
		}
		if !m.userToggledInspect {
			m.showInspector = true
		}
	}

	m.recalculateLayout()
}

func (m *Model) recalculateLayout() {
	w := max(m.width, 20)
	h := max(m.height, 10)

	headerH := 1
	footerH := 1
	toastH := 0
	if m.toastText != "" {
		toastH = 1
	}

	composerH := 6
	if h < 26 {
		composerH = 4
	} else if h < 32 {
		composerH = 5
	}

	bodyH := max(h-headerH-footerH-toastH-composerH, 6)

	sidebarW := 0
	inspectorW := 0

	if m.showSidebar {
		switch {
		case w >= 140:
			sidebarW = 30
		case w >= 110:
			sidebarW = 26
		case w >= 70:
			sidebarW = 22
		default:
			sidebarW = max(w/3, 16)
		}
	}

	if m.showInspector {
		switch {
		case w >= 140:
			inspectorW = 46
		case w >= 110:
			inspectorW = 38
		case w >= 70:
			inspectorW = 30
		default:
			inspectorW = max(w/2, 20)
		}
	}

	// Ensure timeline always gets at least 24 columns if possible.
	minTimelineW := 24
	if w-sidebarW-inspectorW < minTimelineW {
		if inspectorW > 0 && w-sidebarW >= minTimelineW {
			inspectorW = max(w-sidebarW-minTimelineW, 0)
			if inspectorW < 20 {
				inspectorW = 0
			}
		}
		if w-sidebarW-inspectorW < minTimelineW && sidebarW > 0 {
			sidebarW = max(w-inspectorW-minTimelineW, 0)
			if sidebarW < 16 {
				sidebarW = 0
			}
		}
	}

	timelineW := max(w-sidebarW-inspectorW, 12)

	m.sidebar.SetSize(sidebarW, bodyH)
	m.timeline.SetSize(timelineW, bodyH)
	m.inspector.SetSize(inspectorW, bodyH)
	m.composer.SetSize(w, composerH)
}

func (m *Model) setFocus(pane FocusPane) tea.Cmd {
	m.focus = pane
	m.sidebar.SetFocused(pane == FocusSidebar)
	m.timeline.SetFocused(pane == FocusTimeline, pane == FocusRuntimeRequest)
	m.inspector.SetFocused(pane == FocusInspector)
	return m.composer.SetFocused(pane == FocusComposer)
}

func (m *Model) cycleFocus(delta int) tea.Cmd {
	ring := []FocusPane{FocusComposer}
	if m.timeline.PendingRequest() != nil {
		ring = append(ring, FocusRuntimeRequest)
	}
	ring = append(ring, FocusTimeline)
	if m.showSidebar && m.sidebar.width > 4 {
		ring = append(ring, FocusSidebar)
	}
	if m.showInspector && m.inspector.width > 6 {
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

func (m *Model) setToast(level toastKind, text string) {
	m.toastLevel = level
	m.toastText = text
	m.recalculateLayout()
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
	if m.initialProject != "" {
		return m.initialProject
	}
	if len(m.projects) > 0 {
		return m.projects[0].ID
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

// View renders the responsive 3-pane layout, composer, status bars, and any active modal overlay.
func (m Model) View() string {
	w := max(m.width, 20)
	h := max(m.height, 10)

	header := m.renderHeaderBar(w)
	footer := m.renderFooterBar(w)

	var panes []string
	if m.showSidebar && m.sidebar.width > 4 {
		panes = append(panes, m.sidebar.View())
	}
	panes = append(panes, m.timeline.View())
	if m.showInspector && m.inspector.width > 6 {
		panes = append(panes, m.inspector.View())
	}
	middle := lipgloss.JoinHorizontal(lipgloss.Top, panes...)

	shell := m.activeShell()
	caps := m.activeCapabilities()
	composerView := m.composer.View(shell, caps)

	sections := []string{header}
	if m.toastText != "" {
		sections = append(sections, m.renderToastBar(w))
	}
	sections = append(sections, middle, composerView, footer)
	base := lipgloss.JoinVertical(lipgloss.Left, sections...)

	switch m.overlay {
	case OverlayPalette:
		return renderCenteredOverlay(base, m.palette.View(w, h), w, h)
	case OverlayNewThread:
		return renderCenteredOverlay(base, m.newModal.View(w), w, h)
	case OverlayHelp:
		return renderCenteredOverlay(base, renderHelpModal(m.theme, w), w, h)
	case OverlayRollbackConfirm:
		return renderCenteredOverlay(base, m.rollback.View(w), w, h)
	default:
		return base
	}
}

func (m Model) renderHeaderBar(width int) string {
	leftParts := []string{"XOCODE"}
	if pid := m.activeProjectID(); pid != "" {
		for _, proj := range m.projects {
			if proj.ID == pid {
				leftParts = append(leftParts, proj.Title)
				break
			}
		}
	}
	if m.activeProj != nil {
		th := m.activeProj.Thread
		if th.Title != "" {
			leftParts = append(leftParts, truncateString(th.Title, max(width/3, 12)))
		}
	}
	left := strings.Join(leftParts, " · ")

	var rightParts []string
	if m.activeProj != nil {
		th := m.activeProj.Thread
		if th.ProviderInstanceID != "" {
			provStr := string(th.ProviderInstanceID)
			if th.ModelSelection.Model != "" {
				provStr += "/" + th.ModelSelection.Model
			}
			rightParts = append(rightParts, provStr)
		}
		if th.Branch != "" {
			rightParts = append(rightParts, "⎇ "+th.Branch)
		}
	}
	right := strings.Join(rightParts, "  ")

	space := max(width-len([]rune(left))-len([]rune(right))-4, 1)
	line := left + strings.Repeat(" ", space) + right
	return m.theme.HeaderBar.Width(width).Render(truncateString(line, max(width-2, 8)))
}

func (m Model) renderToastBar(width int) string {
	style := m.theme.ToastInfo
	switch m.toastLevel {
	case toastSuccess:
		style = m.theme.ToastSuccess
	case toastError:
		style = m.theme.ToastError
	}
	return style.Width(width).Render(truncateString(m.toastText, max(width-2, 8)))
}

func (m Model) renderFooterBar(width int) string {
	var legend string
	switch m.focus {
	case FocusSidebar:
		legend = "↑/↓ nav · Enter open · / filter · n new · a archive · d delete · Tab focus · Ctrl+K palette"
	case FocusInspector:
		legend = "1-4 tabs · ↑/↓ select · Enter diff/answer · t thread diff · r rollback · R resume · Tab focus"
	case FocusRuntimeRequest:
		legend = "←/→/↑/↓ select · Space toggle · f feedback · d deny · Enter confirm · Esc dismiss"
	case FocusTimeline:
		legend = "↑/↓/PgUp/PgDn scroll · g/G top/bottom · e toggle tools · i composer · Tab focus · ? help"
	default:
		legend = "Enter send · Alt+Enter newline · Ctrl+K palette · Ctrl+N new · Ctrl+B sidebar · Ctrl+I inspector · Ctrl+E tools · Tab focus · /help"
	}
	return m.theme.FooterBar.Width(width).Render(truncateString(legend, max(width-2, 8)))
}

// --- Backend async tea.Cmd helpers ---

func (m Model) loadSnapshotCmd() tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		snap, err := backend.LoadSnapshot(ctx)
		return snapshotLoadedMsg{snapshot: snap, err: err}
	}
}

func (m Model) loadProvidersCmd() tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		provs, err := backend.ListProviders(ctx)
		return providersLoadedMsg{providers: provs, err: err}
	}
}

func (m Model) loadThreadCmd(threadID domain.ThreadID) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		proj, err := backend.GetThread(ctx, threadID)
		return threadLoadedMsg{projection: proj, err: err}
	}
}

func (m Model) createThreadCmd(input CreateThreadInput) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		proj, err := backend.CreateThread(ctx, input)
		return threadCreatedMsg{projection: proj, err: err}
	}
}

func (m Model) forkThreadCmd(input ForkThreadInput) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		proj, err := backend.ForkThread(ctx, input)
		return threadForkedMsg{projection: proj, err: err}
	}
}

func (m Model) archiveThreadCmd(threadID domain.ThreadID, archive bool) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		var err error
		notice := "Thread archived"
		if archive {
			err = backend.ArchiveThread(ctx, threadID)
		} else {
			err = backend.UnarchiveThread(ctx, threadID)
			notice = "Thread unarchived"
		}
		return actionResultMsg{notice: notice, err: err, reload: true}
	}
}

func (m Model) deleteThreadCmd(threadID domain.ThreadID) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		err := backend.DeleteThread(ctx, threadID)
		return actionResultMsg{notice: "Thread deleted", err: err, reload: true}
	}
}

func (m Model) sendMessageCmd(input SendMessageInput) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		err := backend.SendMessage(ctx, input)
		notice := ""
		if err == nil {
			switch input.DispatchMode {
			case domain.DispatchQueueAfterActive:
				notice = "Message queued"
			case domain.DispatchSteerActive:
				notice = "Steer sent to active run"
			}
		}
		return actionResultMsg{notice: notice, err: err, reload: false}
	}
}

func (m Model) interruptActiveRunCmd(reason string) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	threadID := m.activeThreadID
	var runID domain.RunID
	if shell := m.activeShell(); shell != nil && shell.ActiveRunID != nil {
		runID = *shell.ActiveRunID
	}
	return func() tea.Msg {
		if runID == "" {
			err := backend.StopThread(ctx, threadID, reason)
			return actionResultMsg{notice: "Thread stopped", err: err}
		}
		err := backend.InterruptRun(ctx, threadID, runID, reason)
		return actionResultMsg{notice: "Interrupt requested", err: err}
	}
}

func (m Model) stopThreadCmd(threadID domain.ThreadID, reason string) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		err := backend.StopThread(ctx, threadID, reason)
		return actionResultMsg{notice: "Thread stopped", err: err}
	}
}

func (m Model) setRuntimeModeCmd(threadID domain.ThreadID, mode domain.RuntimeMode) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		err := backend.SetRuntimeMode(ctx, threadID, mode)
		return actionResultMsg{notice: fmt.Sprintf("Runtime mode set to %s", mode), err: err, reload: true}
	}
}

func (m Model) setInteractionModeCmd(threadID domain.ThreadID, mode domain.InteractionMode) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		err := backend.SetInteractionMode(ctx, threadID, mode)
		return actionResultMsg{notice: fmt.Sprintf("Interaction mode set to %s", mode), err: err, reload: true}
	}
}

func (m Model) setModelSelectionCmd(threadID domain.ThreadID, sel domain.ModelSelection) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		err := backend.SetModelSelection(ctx, threadID, sel)
		return actionResultMsg{notice: fmt.Sprintf("Model set to %s", sel.Model), err: err, reload: true}
	}
}

func (m Model) switchProviderCmd(threadID domain.ThreadID, sel domain.ModelSelection) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		err := backend.SwitchProvider(ctx, threadID, sel)
		return actionResultMsg{notice: fmt.Sprintf("Switched provider to %s", sel.InstanceID), err: err, reload: true}
	}
}

func (m Model) respondRuntimeRequestCmd(input RespondRuntimeRequestInput) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		err := backend.RespondRuntimeRequest(ctx, input)
		return actionResultMsg{notice: "Response submitted", err: err, reload: true}
	}
}

func (m Model) dismissRuntimeRequestCmd(threadID domain.ThreadID, reqID domain.RuntimeRequestID) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		err := backend.DismissRuntimeRequest(ctx, threadID, reqID)
		return actionResultMsg{notice: "Request dismissed", err: err, reload: true}
	}
}

func (m Model) loadCheckpointDiffCmd(threadID domain.ThreadID, cpID domain.CheckpointID) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		diff, err := backend.DiffCheckpoint(ctx, threadID, cpID)
		return diffLoadedMsg{threadID: threadID, diff: diff, err: err}
	}
}

func (m Model) loadThreadDiffCmd(threadID domain.ThreadID) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		diff, err := backend.DiffThread(ctx, threadID)
		return diffLoadedMsg{threadID: threadID, diff: diff, err: err}
	}
}

func (m Model) rollbackCheckpointCmd(input RollbackCheckpointInput) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		err := backend.RollbackCheckpoint(ctx, input)
		return actionResultMsg{notice: "Coordinated rollback requested", err: err, reload: true}
	}
}

func (m Model) loadWorkflowsCmd(projectID domain.ProjectID) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		wfs, err := backend.ListWorkflows(ctx, projectID)
		return workflowsLoadedMsg{workflows: wfs, err: err}
	}
}

func (m Model) answerWorkflowAskCmd(input AnswerWorkflowAskInput) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		err := backend.AnswerWorkflowAsk(ctx, input)
		return actionResultMsg{notice: fmt.Sprintf("Answered workflow ask: %s", input.Choice), err: err, reload: true}
	}
}

func (m Model) resumeWorkflowCmd(runID domain.WorkflowRunID) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		err := backend.ResumeWorkflow(ctx, runID)
		return actionResultMsg{notice: "Workflow resumed", err: err, reload: true}
	}
}

func (m Model) subscribeCmd() tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		ch, unsub, err := backend.Subscribe(ctx)
		return subscribedMsg{ch: ch, unsub: unsub, err: err}
	}
}

func waitForEventCmd(ch <-chan Event) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		ev, ok := <-ch
		return backendEventMsg{event: ev, ok: ok}
	}
}

func normalizeRuntimeModeArg(arg string) domain.RuntimeMode {
	switch strings.ToLower(strings.TrimSpace(arg)) {
	case "supervised", "approval", "approval-required":
		return domain.RuntimeModeApprovalRequired
	case "auto-edit", "auto-accept-edits":
		return domain.RuntimeModeAutoAcceptEdits
	case "auto":
		return domain.RuntimeModeAuto
	case "full", "full-access":
		return domain.RuntimeModeFullAccess
	default:
		return domain.RuntimeMode(arg)
	}
}
