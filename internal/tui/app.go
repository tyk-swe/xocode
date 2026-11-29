package tui

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/tui/composer"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/dock"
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
	theme         *Theme
	sub           *subState
	defaultConfig config.Config

	initialProject domain.ProjectID

	width               int
	height              int
	sidebar             sidebarState
	sidebarScroll       int
	prompt              dock.Prompt
	promptShownAt       time.Time
	hiddenPlans         map[string]bool
	toastText           string
	toastLevel          toastKind
	toastID             int
	loadingSnapshot     bool
	loadingThread       bool
	discoveringModels   bool
	subscriptionStarted bool
	spinnerActive       bool
	scanning            bool
	scanFrame           int
	drafts              int

	// Draft thread & queue editing state
	draftMode           bool
	draft               draftState
	lastPickedSelection *sessionModelSelection
	editingQueuedRunID  domain.RunID
	undo                *threadUndo
	unread              map[domain.ThreadID]bool
	showArchived        bool
	showLegacyModels    bool
	groupThreads        bool
	now                 func() time.Time

	wordmarkRect paneRect
	popupRect    paneRect
	queueRect    paneRect
	timelineRect paneRect
	sidebarRect  paneRect
	composerRect paneRect
	statusRect   paneRect

	// Domain state
	projects        []domain.Project
	threads         []domain.ThreadShell
	archivedThreads []domain.ThreadShell
	providers       []provider.ProbeResult
	activeThreadID  domain.ThreadID
	activeProj      *domain.ThreadProjection
	workflows       []WorkflowOverview
	git             gitState
	modified        modifiedFiles
	version         string
	homeDir         string

	// Child pane & overlay models
	timeline timelineModel
	composer composer.Model
	diff     *diffScreen
	commits  []checkpoint.GitCommitSummary
	dialogs  []dialog.Dialog[intent]
	chord    chord
	chordID  int
	after    func(time.Duration, tea.Msg) tea.Cmd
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

	defCfg := config.DefaultConfig("")
	if backend != nil {
		defCfg = backend.DefaultConfig()
	}

	homeDir, err := os.UserHomeDir()
	if err != nil {
		homeDir = ""
	}

	m := Model{
		version:           cfg.version,
		homeDir:           homeDir,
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
		timeline:          newTimelineModel(theme),
		composer:          composer.New(theme.Palette),
		after:             afterDelay,
		now:               time.Now,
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
	next, cmd := m.dispatch(msg)
	updated, ok := next.(Model)
	if !ok {
		return next, cmd
	}
	updated, prompt := updated.syncPrompt()
	updated, spin := updated.refreshDialogs().syncSpinner()
	updated, scan := updated.syncScanner()
	return updated, tea.Batch(cmd, prompt, spin, scan)
}

func (m Model) dispatch(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case scanTickMsg:
		m.scanning = false
		m.scanFrame++
		return m, nil

	case composer.FilesMsg:
		return m.updateComposer(msg)

	case chordExpiredMsg:
		if msg.id == m.chordID {
			m.chord = chordNone
		}
		return m, nil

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
		if m.spinnerNeeded() {
			cmd := m.timeline.UpdateSpinner(msg)
			return m, cmd
		}
		return m, nil

	case snapshotLoadedMsg:
		m.loadingSnapshot = false
		if msg.err != nil {
			return m, m.setToast(toastError, "Failed to load state: "+msg.err.Error())
		}
		m.projects = msg.snapshot.Projects
		m.threads = msg.snapshot.Threads
		m.archivedThreads = msg.snapshot.ArchivedThreads

		var cmds []tea.Cmd
		if m.activeThreadID != "" {
			m.markSeen(m.activeThreadID)
			m.loadingThread = true
			cmds = append(cmds, m.loadThreadCmd(m.activeThreadID))
		} else if !m.draftMode {
			m.draftMode = true
			m.resetDraftState()
			m.recalculateLayout()
		}
		if pid := m.activeProjectID(); pid != "" {
			cmds = append(cmds, m.loadWorkflowsCmd(pid))
		}
		if wd := m.activeWorkspaceDir(); wd != "" {
			cmds = append(cmds, m.syncWorkspaceRoot(), m.loadGitStatusCmd(wd))
		}
		return m, tea.Batch(cmds...)

	case providersLoadedMsg:
		if msg.err != nil {
			return m, m.setToast(toastError, "Provider probe failed: "+msg.err.Error())
		}
		m.providers = msg.providers
		m.syncDraftProviderDefaults()
		m.recalculateLayout()
		return m, nil

	case modelsDiscoveredMsg:
		m.discoveringModels = false
		if len(msg.discovered) > 0 {
			m.providers = mergeDiscoveredProviders(m.providers, msg.discovered)
			m.syncDraftProviderDefaults()
			m.recalculateLayout()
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
		return m.applyThreadProjection(msg.projection)

	case threadCreatedMsg:
		if msg.err != nil {
			m = m.recover(msg.lost)
			return m, m.setToast(toastError, "Create thread failed: "+msg.err.Error())
		}
		toastCmd := m.setToast(toastSuccess, "Created thread: "+msg.projection.Thread.Title)
		m.draftMode = false
		m.activeThreadID = msg.projection.Thread.ID
		m, projCmd := m.applyThreadProjection(msg.projection)
		return m, tea.Batch(toastCmd, projCmd)

	case threadForkedMsg:
		if msg.err != nil {
			return m, m.setToast(toastError, "Fork failed: "+msg.err.Error())
		}
		toastCmd := m.setToast(toastSuccess, "Forked thread: "+msg.projection.Thread.Title)
		m.draftMode = false
		m.activeThreadID = msg.projection.Thread.ID
		m, projCmd := m.applyThreadProjection(msg.projection)
		return m, tea.Batch(toastCmd, projCmd)

	case threadMutatedMsg:
		if msg.err != nil {
			m = m.recover(msg.lost)
			return m, m.setToast(toastError, msg.err.Error())
		}
		var cmds []tea.Cmd
		if msg.notice != "" {
			cmds = append(cmds, m.setToast(toastSuccess, msg.notice))
		}
		if msg.projection.Thread.ID != "" {
			m.upsertThread(domain.BuildThreadShell(msg.projection), false)
			if msg.projection.Thread.ID == m.activeThreadID {
				var projCmd tea.Cmd
				m, projCmd = m.applyThreadProjection(msg.projection)
				cmds = append(cmds, projCmd)
			}
		}
		return m, tea.Batch(cmds...)

	case workflowsLoadedMsg:
		if msg.err != nil {
			return m, m.setToast(toastError, "Failed to load workflows: "+msg.err.Error())
		}
		if msg.projectID == m.activeProjectID() {
			m.workflows = msg.workflows
		}
		return m, nil

	case modifiedFilesMsg:
		if msg.threadID != m.activeThreadID || msg.revision != m.modified.revision {
			return m, nil
		}
		m.modified.files = msg.files
		if msg.err != nil {
			return m, m.setToast(toastError, "Modified files failed: "+msg.err.Error())
		}
		return m, nil

	case diffLoadedMsg:
		return m.applyDiff(msg), nil

	case commitsLoadedMsg:
		if msg.threadID == m.activeThreadID {
			m.commits = msg.commits
		}
		if msg.err != nil {
			return m, m.setToast(toastError, "Commits failed: "+msg.err.Error())
		}
		return m, nil

	case gitStatusLoadedMsg:
		if msg.workdir == m.activeWorkspaceDir() || m.activeWorkspaceDir() == "" {
			m.git = newGitState(msg.status, msg.err)
		}
		return m, nil

	case threadDeletedMsg:
		if msg.err != nil {
			return m, m.setToast(toastError, msg.err.Error())
		}
		m.removeThread(msg.threadID)
		var draft tea.Cmd
		if m.activeThreadID == msg.threadID {
			m, draft = m.startDraft(m.activeProjectID())
		}
		return m, tea.Batch(draft, m.setToast(toastSuccess, "Thread deleted"), m.loadSnapshotCmd())

	case actionResultMsg:
		var cmds []tea.Cmd
		switch {
		case msg.err != nil:
			m = m.recover(msg.lost)
			cmds = append(cmds, m.setToast(toastError, msg.err.Error()))
		case msg.notice != "":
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

	if m.prompt == nil {
		return m.updateComposer(msg)
	}
	if m.prompt.Editing() {
		next, cmd, _ := m.updatePrompt(msg)
		return next, cmd
	}
	return m, nil
}

func (m Model) applyThreadProjection(proj domain.ThreadProjection) (Model, tea.Cmd) {
	threadChanged := m.activeProj == nil || m.activeProj.Thread.ID != proj.Thread.ID
	pCopy := proj
	if m.activeThreadID != proj.Thread.ID {
		m.diff, m.commits = nil, nil
	}
	m.activeProj = &pCopy
	m.activeThreadID = proj.Thread.ID
	m.draftMode = false

	m.upsertThread(domain.BuildThreadShell(proj), false)
	m.markSeen(proj.Thread.ID)

	m.timeline.SetProjection(m.activeProj)
	if threadChanged {
		m.sidebar, m.sidebarScroll = min(m.sidebar, sidebarHidden), 0
		m.git, m.modified = gitState{}, modifiedFiles{}
		m.editingQueuedRunID = ""
		m.composer = m.composer.SeedHistory(extractUserPrompts(&pCopy))
	}
	cmds := []tea.Cmd{m.syncWorkspaceRoot()}
	m.recalculateLayout()

	m, diffCmd := m.refreshDiff()
	m, modifiedCmd := m.refreshModifiedFiles()
	cmds = append(cmds, diffCmd, modifiedCmd)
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
			m.upsertThread(domain.BuildThreadShell(*ev.Projection), true)
			if ev.Projection.Thread.ID == m.activeThreadID {
				return m.applyThreadProjection(*ev.Projection)
			}
			return m, nil
		}
		if ev.Shell != nil {
			m.upsertThread(*ev.Shell, true)
		}
		if ev.ThreadID != "" && ev.ThreadID == m.activeThreadID {
			return m, m.loadThreadCmd(ev.ThreadID)
		}
		return m, nil

	case EventThreadDeleted:
		m.removeThread(ev.ThreadID)
		if m.activeThreadID == ev.ThreadID {
			scan := m.enterDraftMode()
			return m, scan
		}
		return m, nil

	case EventShellUpdated:
		if ev.Shell != nil {
			m.upsertThread(*ev.Shell, true)
			return m, nil
		}
		return m, m.loadSnapshotCmd()

	case EventWorkflowUpdated:
		if ev.Workflow != nil {
			m.upsertWorkflow(*ev.Workflow)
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
	if len(m.dialogs) > 0 {
		return m.updateDialog(msg)
	}
	if m.diff != nil {
		return m.handleDiffMouse(msg)
	}

	if m.sidebarVisible() {
		mouse := msg.Mouse()
		inside := m.sidebarRect.contains(mouse.X, mouse.Y)
		switch {
		case inside && isVerticalWheel(msg):
			if mouse.Button == tea.MouseWheelUp {
				return m.scrollSidebar(-sidebarWheelLines), nil
			}
			return m.scrollSidebar(sidebarWheelLines), nil
		case inside:
			return m, nil
		case m.sidebarOverlaid():
			if isLeftClick(msg) {
				return m.closeSidebarOverlay(), nil
			}
			return m, nil
		}
	}
	mouse := msg.Mouse()
	docked := m.prompt != nil && m.composerRect.contains(mouse.X, mouse.Y)
	if isVerticalWheel(msg) {
		switch {
		case docked:
			delta := 1
			if mouse.Button == tea.MouseWheelUp {
				delta = -1
			}
			m.prompt = m.prompt.Scroll(delta, m.promptSize(m.composerRect.w))
		case m.timelineRect.contains(mouse.X, mouse.Y):
			return m, m.timeline.UpdateViewport(msg)
		}
		return m, nil
	}

	if !isLeftClick(msg) {
		return m, nil
	}
	switch {
	case docked:
		return m.clickPrompt(mouse.X, mouse.Y)
	case m.popupRect.contains(mouse.X, mouse.Y):
		return m.clickPopup(mouse.Y)
	case m.queueRect.contains(mouse.X, mouse.Y):
		return m.openQueued()
	case m.composerRect.contains(mouse.X, mouse.Y):
		return m.clickComposer(mouse.X, mouse.Y)
	case m.statusRect.contains(mouse.X, mouse.Y):
		return m.clickStatus(mouse.X)
	case m.timelineRect.contains(mouse.X, mouse.Y):
		if source, open := m.timeline.Click(mouse.Y - m.timelineRect.y); open {
			return m.showDiff(source)
		}
	}
	return m, nil
}

func (m Model) handleComposerKey(msg tea.KeyPressMsg) (Model, tea.Cmd) {
	key := msg.String()

	if m.composer.Completing() {
		switch key {
		case "tab":
			return m.withComposer(m.composer.Complete()), nil
		case "up":
			return m.withComposer(m.composer.Move(-1)), nil
		case "down":
			return m.withComposer(m.composer.Move(1)), nil
		case "esc":
			return m.withComposer(m.composer.Dismiss()), nil
		case "enter":
			next, command := m.composer.Accept()
			m = m.withComposer(next)
			if sc, ok := ParseSlashCommand(command); ok {
				return m.executeSlashCommand(sc)
			}
			return m, nil
		}
	}

	switch key {
	case "up", "down":
		delta := 1
		if key == "up" {
			delta = -1
		}
		if next, ok := m.composer.Recall(delta); ok {
			return m.withComposer(next), nil
		}

	case "enter":
		draft := m.composer.Draft()
		text := strings.TrimSpace(draft.Text())
		if text == "" {
			return m, nil
		}
		m = m.withComposer(m.composer.Reset())

		if _, command := ParseSlashCommand(strings.TrimSpace(draft.Value())); command {
			if sc, ok := ParseSlashCommand(text); ok {
				return m.executeSlashCommand(sc)
			}
		}

		if m.editingQueuedRunID != "" && m.activeThreadID != "" {
			runID := m.editingQueuedRunID
			m.editingQueuedRunID = ""
			return m, m.editQueuedRunCmd(EditQueuedRunInput{
				ThreadID: m.activeThreadID,
				RunID:    runID,
				Text:     text,
			}, restore{draft: draft})
		}

		m.composer = m.composer.Record(draft)
		return m.dispatchUserMessage(draft, "")

	case "esc":
		return m.handleComposerEscape()
	}

	return m.updateComposer(msg)
}

func (m Model) handlePaste(msg tea.PasteMsg) (tea.Model, tea.Cmd) {
	switch {
	case len(m.dialogs) > 0:
		return m.updateDialog(msg)
	case m.diff != nil:
		return m, nil
	case m.prompt == nil:
		return m.updateComposer(msg)
	}
	m, cmd, handled := m.updatePrompt(msg)
	if handled || m.prompt != nil {
		return m, cmd
	}
	m, paste := m.updateComposer(msg)
	return m, tea.Batch(cmd, paste)
}

func (m Model) selectThread(id domain.ThreadID) (Model, tea.Cmd) {
	if id != m.activeThreadID {
		m.activeProj = nil
		m.diff, m.commits = nil, nil
		m.timeline.SetProjection(nil)
		m.git, m.modified = gitState{}, modifiedFiles{}
		m.sidebar, m.sidebarScroll = min(m.sidebar, sidebarHidden), 0
		m.composer = m.composer.StashDraft()
	}
	m.draftMode = false
	m.activeThreadID = id
	m.recalculateLayout()
	m.markSeen(id)
	m.loadingThread = true
	return m, tea.Batch(m.loadThreadCmd(id), m.markThreadReadCmd(id))
}

func (m *Model) syncWorkspaceRoot() tea.Cmd {
	dir := m.activeWorkspaceDir()
	if dir == "" {
		return nil
	}
	next, scan := m.composer.SetRoot(dir)
	m.composer = next
	return scan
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

func (m Model) activeRunInProgress() bool {
	return !m.draftMode && m.activeShell() != nil && m.activeShell().ActiveRunID != nil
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

func (m Model) selectProviderModel(instance domain.ProviderInstanceID, modelID string) (Model, tea.Cmd) {
	current, _, _, _ := m.currentSelectionSnapshot()
	instance = cmp.Or(instance, current)
	modelID = strings.TrimSpace(modelID)
	target := m.findProvider(instance)
	if target == nil {
		return m.applySelection(selectionChange{instance: instance, model: modelID})
	}
	modelID = cmp.Or(modelID, strings.TrimSpace(target.DefaultModel))
	model, known := m.catalogModel(instance, modelID)
	if !known {
		model = provider.ModelInfo{ID: modelID}
	}
	return m.applySelection(selectionChange{instance: instance, model: model.ID, options: m.optionsFor(instance, model)})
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

func (m Model) dispatchUserMessage(draft composer.Draft, explicitMode domain.DispatchModeType) (Model, tea.Cmd) {
	if m.draftMode || m.activeThreadID == "" {
		return m.submitDraftThread(draft)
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
		Text:         strings.TrimSpace(draft.Text()),
		DispatchMode: mode,
	}, restore{draft: draft})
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

func (m *Model) upsertWorkflow(workflow WorkflowOverview) {
	if workflow.Run.ProjectID != m.activeProjectID() {
		return
	}
	i := slices.IndexFunc(m.workflows, func(w WorkflowOverview) bool { return w.Run.ID == workflow.Run.ID })
	if i < 0 {
		m.workflows = append([]WorkflowOverview{workflow}, m.workflows...)
		return
	}
	updated := slices.Clone(m.workflows)
	updated[i] = workflow
	m.workflows = updated
}
