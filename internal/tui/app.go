package tui

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/tyk-swe/xocode/internal/app/choices"
	"github.com/tyk-swe/xocode/internal/browser"
	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/clipboard"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/prompt"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/tui/composer"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/dock"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
	"github.com/tyk-swe/xocode/internal/tui/transcript"
	"github.com/tyk-swe/xocode/internal/tui/ui"
	"github.com/tyk-swe/xocode/internal/workflow"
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
	s.ch, s.unsub = ch, unsub
}

func (s *subState) close() { s.set(nil, nil) }

func (s *subState) channel() <-chan Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ch
}

type Model struct {
	suggestCancel              context.CancelFunc
	workflowLabels             workflow.Labels
	askKind                    string
	privateFeedback            []feedback
	reviews                    map[reviewKey][]feedback
	suggest                    prompt.Suggestions
	suggestRev                 uint64
	search                     searchState
	searchProject              bool
	jump                       domain.MessageID
	pendingFind                *pendingThreadFind
	backend                    Backend
	workspaceGit               WorkspaceGit
	clipboardWriter            func(context.Context, string) error
	browserOpener              func(string) error
	offlineTriage              OfflineTriageBuilder
	ctx                        context.Context
	palette                    ui.Palette
	themeMode                  string
	toolCallVisibility         string
	previousToolCallVisibility string
	terminalDark               *bool
	sub                        *subState
	clipboard                  *clipboardStore
	revisions                  *atomic.Uint64
	canvas                     *lipgloss.Canvas
	defaultConfig              config.Config
	initialProject             domain.ProjectID
	initialDraft               *DraftOverrides
	focused                    bool
	getenv                     func(string) string
	notifications              notificationState

	width             int
	height            int
	sidebar           sidebarState
	sidebarScroll     int
	sideChat          *sideChatPane
	sideChatThreads   map[domain.ThreadID]domain.ThreadID
	sideChatSeq       uint64
	prompt            dock.Prompt
	promptShownAt     time.Time
	hiddenPlans       map[string]bool
	toastText         string
	toastLevel        toastKind
	toastID           int
	errorLog          []errorLogEntry
	recoveryQueue     []recoveryItem
	recoverySeq       uint64
	backgroundOps     []backgroundOp
	discoveringModels bool
	scanning          bool
	scanFrame         int
	drafts            int

	draftMode            bool
	draft                draftState
	savedNewThreadDraft  *newThreadDraft
	freshContext         bool
	editingQueuedRunID   domain.RunID
	editingAttachmentIDs []string
	threadDrafts         map[domain.ThreadID]restore
	questionDrafts       map[domain.RuntimeRequestID]dock.Question
	savedQuestionDrafts  map[domain.RuntimeRequestID]dock.QuestionSnapshot
	lastDraftSaveErr     string
	undo                 *threadUndo
	unread               map[domain.ThreadID]bool
	showArchived         bool
	hiddenTags           []string
	hiddenTagsSaveSeq    uint64
	expandLegacyModels   bool
	expandWorkingThreads bool
	favoriteModels       []domain.ModelRef
	permissionRules      []domain.ResolvedPermissionRule
	groupThreads         bool
	collapsedGroups      map[string]bool
	history              threadHistory
	now                  func() time.Time

	wordmarkRect paneRect
	headerRect   paneRect
	popupRect    paneRect
	queueRect    paneRect
	timelineRect paneRect
	sidebarRect  paneRect
	sideChatRect paneRect
	composerRect paneRect
	statusRect   paneRect

	projects         []domain.Project
	projectHealth    map[domain.ProjectID]ProjectShowResult
	threads          []domain.ThreadShell
	archivedThreads  []domain.ThreadShell
	providers        []provider.ProbeResult
	providersLoaded  bool
	connect          connectState
	login            loginState
	doctor           doctorState
	mcp              mcpState
	peers            peerLinksState
	activeThreadID   domain.ThreadID
	openThreadPicker bool
	activeProj       *domain.ThreadProjection
	activeProjShell  *cachedThreadShell
	activeRevision   uint64
	lastEventSeq     int64
	threadLoading    bool
	threadLoadErr    string
	threadLoadRev    uint64
	connState        ConnectionState
	connMessage      string
	connAttempt      int
	connRetryID      int
	connRetrying     bool
	workflows        []WorkflowOverview
	workflowDefs     workflowDefinitions
	git              gitState
	vcsGen           uint64
	usage            usageState
	modified         modifiedFiles
	version          string
	homeDir          string

	timeline            transcript.Model
	composer            composer.Model
	keys                *keymap.Registry
	historyStore        *historyStore
	draftStore          *draftStore
	draftSaveSeq        uint64
	draftDirtySeq       uint64
	dirtyThreadDrafts   map[domain.ThreadID]uint64
	dirtyQuestionDrafts map[domain.RuntimeRequestID]uint64
	promptHistory       []historyEntry
	diff                *diffScreen
	commits             []checkpoint.GitCommitSummary
	dialogs             []dialog.Dialog[intent]
	chord               chord
	chordID             int
	after               func(time.Duration, tea.Msg) tea.Cmd

	execProcess func(*exec.Cmd, tea.ExecCallback) tea.Cmd
	filePicker  filePickerState
	execRun     execState
	terminal    *terminalScreen
	terminals   map[domain.ThreadID][]domain.TerminalSession

	lastCommandFingerprint commandFingerprint
	customCommands         customCommandCache
	providerCommands       providerCommandCache
	dialogVer              dialogVersions
}

func NewModel(backend Backend, opts ...Option) Model {
	cfg := modelConfig{ctx: context.Background(), workspaceGit: checkpointGit{}, clipboardWriter: clipboard.Write, browserOpener: browser.OpenURL, getenv: os.Getenv}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	defCfg := config.DefaultConfig("")
	if backend != nil {
		defCfg = backend.DefaultConfig()
	}
	themeMode := defCfg.Defaults.EffectiveTheme()
	toolCallVisibility := defCfg.TUI.EffectiveToolCallVisibility()
	palette := paletteForTheme(themeMode, nil)
	homeDir, _ := os.UserHomeDir()
	historyPath := cfg.historyPath
	if historyPath == "" && defCfg.HomeDir != "" {
		historyPath = config.HistoryPath(defCfg.HomeDir)
	}
	draftsPath := cfg.draftsPath
	if draftsPath == "" && defCfg.HomeDir != "" {
		draftsPath = config.DraftsPath(defCfg.HomeDir)
	}
	reg, keyWarnings := keymap.NewRegistry(keymapOptionsFromConfig(defCfg.TUI))
	m := Model{
		version:            cfg.version,
		homeDir:            homeDir,
		backend:            backend,
		workspaceGit:       cfg.workspaceGit,
		clipboardWriter:    cfg.clipboardWriter,
		browserOpener:      cfg.browserOpener,
		offlineTriage:      cfg.offlineTriage,
		ctx:                cfg.ctx,
		palette:            palette,
		themeMode:          themeMode,
		toolCallVisibility: toolCallVisibility,
		hiddenTags:         domain.SanitizeStoredThreadTags(defCfg.TUI.HiddenTags),
		sub:                &subState{},
		clipboard:          newClipboardStore(cfg.clipboardReader),
		revisions:          new(atomic.Uint64),
		canvas:             lipgloss.NewCanvas(120, 36),
		defaultConfig:      defCfg,
		initialProject:     cfg.initialProject,
		initialDraft:       cloneDraftOverrides(cfg.initialDraft),
		focused:            true,
		getenv:             cfg.getenv,
		activeThreadID:     cfg.initialThread,
		openThreadPicker:   cfg.openThreadPicker,
		threadLoading:      cfg.initialThread != "",
		connState:          ConnectionConnected,
		width:              120,
		height:             36,
		discoveringModels:  backend != nil,
		timeline:           transcript.New(palette),
		composer:           composer.New(palette),
		historyStore:       newHistoryStore(historyPath, promptHistoryLimit),
		sideChatThreads:    make(map[domain.ThreadID]domain.ThreadID),
		draftStore:         newDraftStore(draftsPath),
		keys:               reg,
		after:              afterDelay,
		history:            newThreadHistory(),
		now:                time.Now,
		execProcess:        tea.ExecProcess,
	}
	if len(keyWarnings) > 0 {
		m.toastLevel = toastWarn
		m.toastText = formatKeybindingWarnings(keyWarnings)
		m.toastID = 1
	}
	m.resetDraftState()
	m.recalculateLayout()
	return m.syncCommands()
}

func keymapOptionsFromConfig(tuiCfg config.TUIConfig) keymap.Options {
	rules := make([]keymap.Rule, len(tuiCfg.Keybindings))
	for i, r := range tuiCfg.Keybindings {
		rules[i] = keymap.Rule{
			Key:     r.Key,
			Command: keymap.ID(r.Command),
			When:    r.When,
			Unbind:  r.Unbind,
		}
	}
	return keymap.Options{
		LeaderKey:    tuiCfg.LeaderKey,
		SendShortcut: tuiCfg.EffectiveSendShortcut(),
		Rules:        rules,
	}
}

func formatKeybindingWarnings(warnings []string) string {
	if len(warnings) == 1 {
		return "Keybinding config warning: " + warnings[0]
	}
	return fmt.Sprintf("Keybinding config warnings (%d): %s", len(warnings), warnings[0])
}

func (m Model) registry() *keymap.Registry {
	if m.keys != nil {
		return m.keys
	}
	return keymap.DefaultRegistry()
}

func (m Model) sendShortcut() string {
	return m.defaultConfig.TUI.EffectiveSendShortcut()
}

func Run(ctx context.Context, backend Backend, opts ...Option) error {
	if ctx == nil {
		ctx = context.Background()
	}
	baseOpts := []Option{WithContext(ctx)}
	if backend == nil || backend.DefaultConfig().HomeDir == "" {
		if path := defaultHistoryPath(); path != "" {
			baseOpts = append(baseOpts, WithHistoryPath(path))
		}
		if path := defaultDraftsPath(); path != "" {
			baseOpts = append(baseOpts, WithDraftsPath(path))
		}
	}
	m := NewModel(backend, append(baseOpts, opts...)...)
	finalModel, err := tea.NewProgram(m, programOptions(ctx, os.Environ())...).Run()
	if fm, ok := finalModel.(Model); ok {
		fm.Close()
	} else {
		m.Close()
	}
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
	for _, d := range m.dialogs {
		if l, ok := d.(*loadingDialog); ok && !l.submitting && l.cancel != nil {
			l.cancel()
		}
	}
	if m.suggestCancel != nil {
		m.suggestCancel()
	}
	if m.customCommands.cancel != nil {
		m.customCommands.cancel()
	}
	if m.search.cancel != nil {
		m.search.cancel()
	}
	if m.sub != nil {
		m.sub.close()
	}
	m.collectPrivateFeedback().flushDraftsNow()
	if m.clipboard != nil {
		m.clipboard.close()
	}
	m.cancelExec()
}

func (m Model) ActiveThreadID() domain.ThreadID            { return m.activeThreadID }
func (m Model) ActiveProjection() *domain.ThreadProjection { return m.activeProj }
func (m Model) IsDraftMode() bool                          { return m.draftMode }

func (m Model) Init() tea.Cmd {
	var cmds []tea.Cmd
	if m.themeMode == config.ThemeAuto {
		cmds = append(cmds, tea.RequestBackgroundColor)
	}
	if cmd := m.loadPromptHistoryCmd(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if cmd := m.loadDraftsCmd(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if m.toastText != "" && m.toastID > 0 {
		cmds = append(cmds, m.after(toastLifetime, toastDismissMsg{id: m.toastID}))
	}
	if m.backend == nil {
		return tea.Batch(cmds...)
	}
	cmds = append(cmds,
		m.loadProvidersCmd(),
		m.discoverModelsCmd(),
		m.loadFavoritesCmd(),
		m.subscribeCmd(true),
	)
	return tea.Batch(cmds...)
}

func paletteForTheme(mode string, terminalDark *bool) ui.Palette {
	switch mode {
	case config.ThemeLight:
		return ui.Light()
	case config.ThemeDark:
		return ui.Dark()
	default:
		if terminalDark != nil && !*terminalDark {
			return ui.Light()
		}
		return ui.Dark()
	}
}

func (m Model) setPalette(palette ui.Palette) Model {
	m.palette = palette
	m.bumpDomain(domainTheme)
	m.timeline = m.timeline.SetPalette(palette)
	m.composer = m.composer.SetPalette(palette)
	if m.diff != nil {
		m = m.withDiffView(m.diff.view.SetPalette(palette))
	}
	if m.prompt != nil {
		m.prompt = m.prompt.SetPalette(palette)
	}
	if len(m.questionDrafts) > 0 {
		updated := make(map[domain.RuntimeRequestID]dock.Question, len(m.questionDrafts))
		for id, draft := range m.questionDrafts {
			updated[id] = draft.WithPalette(palette)
		}
		m.questionDrafts = updated
	}
	if len(m.dialogs) > 0 {
		dialogs := slices.Clone(m.dialogs)
		for i, d := range dialogs {
			dialogs[i] = d.SetPalette(palette)
		}
		m.dialogs = dialogs
	}
	return m
}

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg.(type) {
	case scanTickMsg:
		m.scanning = false
		m.scanFrame++
		return m.syncScanner()
	case tea.MouseMotionMsg, tea.MouseReleaseMsg:
		return m, nil
	}
	var prevDraft draftTrackingState
	trackDraft := m.draftStore != nil && !isDraftLifecycleMsg(msg)
	if trackDraft {
		prevDraft = m.captureDraftTracking()
	}
	next, cmd := m.dispatch(msg)
	updated, ok := next.(Model)
	if !ok {
		return next, cmd
	}
	if updated.editingQueuedRunID != "" {
		updated.composer = updated.composer.DismissCommands()
	}
	updated, prompt := updated.syncPrompt()
	var draftCmd tea.Cmd
	if updated.draftStore != nil && trackDraft {
		updated, draftCmd = updated.syncDraftPersistence(prevDraft)
	}
	updated, search := updated.syncSearch()
	updated, refs := updated.syncReferences()
	updated, customCmds := updated.syncCustomCommands()
	updated = updated.syncCommands()
	updated, scan := updated.refreshDialogs().syncScanner()
	return updated, tea.Batch(cmd, prompt, draftCmd, scan, search, refs, customCmds)
}

func (m Model) dispatch(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case operationResult:
		return m.finishOperation(msg)
	case clipboardCopiedMsg:
		return m.finishCopy(msg)
	case linkedPullRequestMsg:
		return msg.apply(m)
	case threadExportedMsg:
		return m.finishExport(msg)
	case threadExportOverwriteMsg:
		return m.openExportOverwriteConfirm(msg.path, msg.content)
	case threadImportedMsg:
		return m.finishImport(msg)
	case suggestionsMsg:
		if msg.revision != m.suggestRev {
			return m, nil
		}
		if msg.err != nil {
			return m, m.setToast(toastError, formatError(msg.err))
		}
		return m.withComposer(m.composer.WithChoices(msg.choices)), nil
	case customCommandsMsg:
		return m.applyCustomCommands(msg)
	case searchResult:
		return m.applySearch(msg)
	case composer.FilesMsg:
		return m.updateComposer(msg)
	case promptHistoryLoadedMsg:
		if msg.err != nil {
			return m, nil
		}
		return m.applyPromptHistoryLoaded(msg.entries), nil
	case promptHistorySavedMsg:
		return m, nil
	case draftsLoadedMsg:
		return m.applyDraftsLoaded(msg)
	case draftSaveTickMsg:
		if msg.seq != m.draftSaveSeq {
			return m, nil
		}
		return m.saveDraftsCmd()
	case draftsSavedMsg:
		if msg.err != nil {
			text := formatErrorWithContext("Could not save drafts", msg.err)
			if text == m.lastDraftSaveErr {
				return m, nil
			}
			m.lastDraftSaveErr = text
			return m, m.warnAndLog(text)
		}
		m.lastDraftSaveErr = ""
		m = m.clearSavedDirtyDrafts(msg)
		if msg.quarantined != "" {
			return m, m.warnAndLog(corruptDraftsNotice(msg.quarantined))
		}
		return m, nil
	case chordExpiredMsg:
		if msg.id == m.chordID {
			m.chord = chordNone
		}
		return m, nil
	case tea.WindowSizeMsg:
		m.handleResize(msg.Width, msg.Height)
		return m, m.resizeActiveTerminalCmd()
	case tea.FocusMsg:
		m.focused = true
		return m, nil
	case tea.BlurMsg:
		m.focused = false
		return m, nil
	case tea.BackgroundColorMsg:
		isDark := msg.IsDark()
		m.terminalDark = &isDark
		if m.themeMode == config.ThemeAuto {
			m = m.setPalette(paletteForTheme(m.themeMode, m.terminalDark))
		}
		return m, nil
	case themeSavedMsg:
		if msg.err != nil {
			return m, m.setToast(toastError, formatErrorWithContext("Failed to save theme", msg.err))
		}
		return m, nil
	case toolCallVisibilitySavedMsg:
		if msg.err != nil {
			return m, m.setToast(toastError, formatErrorWithContext("Failed to save tool visibility", msg.err))
		}
		return m, nil
	case hiddenTagsSavedMsg:
		if msg.err != nil {
			if msg.seq == m.hiddenTagsSaveSeq {
				restored := domain.SanitizeStoredThreadTags(msg.previous)
				m.hiddenTags = restored
				m.defaultConfig.TUI.HiddenTags = slices.Clone(restored)
				m.bumpDomain(domainThreads | domainSearch)
			}
			return m, m.setToast(toastError, formatErrorWithContext("Failed to save hidden tags", msg.err))
		}
		return m, nil
	case toastDismissMsg:
		if msg.id == m.toastID {
			m.toastText = ""
		}
		return m, nil

	case snapshotLoadedMsg:
		return m.applySnapshot(msg)

	case providersLoadedMsg:
		if msg.err != nil {
			return m, m.setToast(toastError, formatErrorWithContext("Provider probe failed", msg.err))
		}
		m.providersLoaded = true
		m.providers = msg.providers
		m.bumpDomain(domainProviders)
		m.syncDraftProviderDefaults()
		m.recalculateLayout()
		return m.rebuildTranscript(), nil

	case acpRegistryLoadedMsg:
		return m.applyACPRegistryLoaded(msg)

	case acpAgentInstalledMsg:
		return m.applyACPAgentInstalled(msg)

	case providerLoginPlanMsg:
		return m.applyProviderLoginPlan(msg)

	case providerLoginExecFinishedMsg:
		return m.applyProviderLoginExecFinished(msg)

	case providerAuthFinishedMsg:
		return m.applyProviderAuthFinished(msg)

	case providerSecretSavedMsg:
		return m.applyProviderSecretSaved(msg)

	case providerAuthBrowserOpenedMsg:
		return m.applyProviderAuthBrowserOpened(msg)

	case providerAuthStatusCheckedMsg:
		return m.applyProviderAuthStatusChecked(msg)

	case providerLogoutFinishedMsg:
		return m.applyProviderLogoutFinished(msg)

	case doctorLoadedMsg:
		return m.applyDoctorLoaded(msg)

	case processSignaledMsg:
		return m.applyProcessSignaled(msg)

	case triagePreparedMsg:
		return m.applyTriagePrepared(msg)

	case favoritesLoadedMsg:
		if msg.err != nil {
			return m, m.setToast(toastError, formatErrorWithContext("Favorite models", msg.err))
		}
		m.favoriteModels = msg.favorites
		m.bumpDomain(domainProviders)
		return m, nil

	case permissionRulesLoadedMsg:
		if msg.err != nil {
			return m, m.setToast(toastError, formatErrorWithContext("Permission rules", msg.err))
		}
		m.permissionRules = msg.rules
		m.bumpDomain(domainPermissions)
		m = m.refreshDialogs()
		if msg.notice != "" {
			return m, m.setToast(toastInfo, msg.notice)
		}
		return m, nil

	case modelsDiscoveredMsg:
		m.discoveringModels = false
		if len(msg.discovered) > 0 {
			m.providers = mergeDiscoveredProviders(m.providers, msg.discovered)
			m.syncDraftProviderDefaults()
			m.recalculateLayout()
		}
		m.bumpDomain(domainProviders)
		return m.rebuildTranscript(), nil

	case threadLoadedMsg:
		if msg.threadID != m.activeThreadID || m.activeThreadID == "" {
			return m, nil
		}
		if m.threadLoadRev > 0 && msg.revision < m.threadLoadRev {
			return m, nil
		}
		m.threadLoading = false
		if msg.err != nil {
			m.threadLoadErr = formatError(msg.err)
			m.bumpDomain(domainThreadProj)
			return m, m.setToast(toastError, formatErrorWithContext("Failed to load thread", msg.err))
		}
		m.threadLoadErr = ""
		return m.applyThreadProjection(msg.projection, msg.revision)

	case threadCreatedMsg:
		if msg.probe != nil {
			m.upsertProvider(*msg.probe)
			m.recalculateLayout()
			if msg.err == nil && msg.origin == m.origin() {
				m.clearToast()
			}
		}
		if msg.err != nil {
			lost := msg.lost
			if !lost.hasOrigin {
				lost.origin, lost.hasOrigin = msg.origin, true
			}
			var outcome recoveryOutcome
			m, outcome = m.recover(lost, msg.err)
			m.draftStore.Unpin(msg.lost.draft.Files())
			prefix := "Create thread failed"
			if label := oneLine(lost.label); label != "" {
				prefix += " (" + label + ")"
			}
			return m, m.setToast(toastError, formatErrorWithContext(prefix, msg.err)+recoverySuffix(outcome))
		}
		m.draftStore.Unpin(msg.lost.draft.Files())
		if msg.background || msg.origin != m.origin() {
			m.upsertThread(domain.BuildThreadShell(msg.projection), false)
			notice := "Created thread: " + msg.projection.Thread.Title
			if msg.background {
				notice = "Started in background: " + msg.projection.Thread.Title
			}
			return m, m.setToast(toastSuccess, notice)
		}
		return m.applyThreadProjection(msg.projection, msg.revision)

	case threadForkedMsg:
		if msg.err != nil {
			return m, m.setToast(toastError, formatErrorWithContext("Fork failed", msg.err))
		}
		toastCmd := m.setToast(toastSuccess, "Forked thread: "+msg.projection.Thread.Title)
		if msg.origin != m.origin() {
			m.upsertThread(domain.BuildThreadShell(msg.projection), false)
			return m, toastCmd
		}
		var closeSideCmd tea.Cmd
		if m.sideChat != nil {
			m, closeSideCmd = m.closeSideChat()
		}
		m = m.collectPrivateFeedback().leaveThread()
		m, projCmd := m.applyThreadProjection(msg.projection, msg.revision)
		if msg.prompt != "" {
			m = m.stashAndSetComposer(msg.prompt)
		}
		return m, tea.Batch(closeSideCmd, toastCmd, projCmd)

	case sideChatOpenedMsg:
		return m.handleSideChatOpened(msg)

	case sideChatLoadedMsg:
		return m.handleSideChatLoaded(msg)

	case sideChatSentMsg:
		return m.handleSideChatSent(msg)

	case sideChatClosedMsg:
		return m, nil

	case threadMergedMsg:
		if msg.err != nil {
			return m, m.setToast(toastError, formatErrorWithContext("Merge back failed", msg.err))
		}
		if msg.origin != m.origin() {
			return m, m.setToast(toastSuccess, "Merged back into "+msg.parent.Thread.Title)
		}
		toastCmd := m.setToast(toastSuccess, "Merged back. Your next message here carries the fork's work")
		m, openCmd := m.selectThread(msg.parent.Thread.ID)
		return m, tea.Batch(toastCmd, openCmd)

	case threadMutatedMsg:
		if msg.err != nil {
			m, outcome := m.recover(msg.lost, msg.err)
			m.draftStore.Unpin(msg.lost.draft.Files())
			toastText := formatError(msg.err)
			if outcome == recoveryQueued {
				toastText += recoverySuffix(outcome)
			}
			return m, m.setToast(toastError, toastText)
		}
		m.draftStore.Unpin(msg.lost.draft.Files())
		var cmds []tea.Cmd
		if msg.notice != "" {
			cmds = append(cmds, m.setToast(toastSuccess, msg.notice))
		}
		switch id := msg.projection.Thread.ID; {
		case id != "" && id == m.activeThreadID:
			var projCmd tea.Cmd
			m, projCmd = m.applyThreadProjection(msg.projection, msg.revision)
			cmds = append(cmds, projCmd)
		case id != "":
			m.upsertThread(domain.BuildThreadShell(msg.projection), false)
		}
		return m, tea.Batch(cmds...)

	case projectAddedMsg:
		if msg.err != nil {
			return m, m.setToast(toastError, formatErrorWithContext("Add project failed", msg.err))
		}
		m.upsertProject(msg.project)
		m.recordProjectHealth(ProjectShowResult{
			Project:         msg.project,
			WorkspaceHealth: WorkspaceHealthReachable,
		})
		m.initialProject = msg.project.ID
		m, draftCmd := m.startDraft(msg.project.ID)
		return m, tea.Batch(draftCmd, m.setToast(toastSuccess, "Added project "+cmp.Or(msg.project.Title, msg.project.WorkspaceRoot)))

	case projectHealthLoadedMsg:
		if msg.err != nil || msg.result.Project.ID == "" {
			return m, nil
		}
		m.recordProjectHealth(msg.result)
		m.bumpDomain(domainThreads | domainThreadProj)
		m.recalculateLayout()
		return m, nil

	case projectsHealthLoadedMsg:
		if len(msg.results) == 0 {
			return m, nil
		}
		for _, res := range msg.results {
			if res.Project.ID != "" {
				m.recordProjectHealth(res)
			}
		}
		m.bumpDomain(domainThreads | domainThreadProj)
		m.recalculateLayout()
		return m, nil

	case projectRelocatedMsg:
		if msg.err != nil {
			return m, m.setToast(toastError, formatErrorWithContext("Relocate project failed", msg.err))
		}
		m.upsertProject(msg.result.Project)
		m.recordProjectHealth(msg.result)
		m.bumpDomain(domainThreads | domainThreadProj)
		m.recalculateLayout()
		var cmds []tea.Cmd
		cmds = append(cmds, m.syncWorkspaceRoot())
		if msg.result.Project.ID == m.activeProjectID() {
			cmds = append(cmds, m.loadWorkflowsCmd(msg.result.Project.ID))
			if wd := m.activeWorkspaceDir(); wd != "" {
				cmds = append(cmds, m.loadGitStatusCmd(wd))
			}
		}
		name := cmp.Or(msg.result.Project.Title, string(msg.result.Project.ID))
		moved := msg.oldRoot != msg.result.Project.WorkspaceRoot
		repoTrustCleared := moved && msg.hadRepoTrust && msg.result.Project.TrustedRepoScripts == nil
		workflowTrustCleared := moved && msg.hadWorkflowTrust && len(msg.result.Project.TrustedWorkflowTriggers) == 0
		if repoTrustCleared || workflowTrustCleared {
			cmds = append(cmds, m.setToast(toastWarn, formatRelocateTrustClearedToast(name, msg.result.Project.ID, repoTrustCleared, workflowTrustCleared)))
		} else {
			cmds = append(cmds, m.setToast(toastSuccess, "Relocated project "+name+" to "+msg.result.Project.WorkspaceRoot))
		}
		return m, tea.Batch(cmds...)

	case workflowsLoadedMsg:
		if msg.err != nil {
			return m, m.setToast(toastError, formatErrorWithContext("Failed to load workflows", msg.err))
		}
		if msg.projectID == m.activeProjectID() {
			m.workflows = msg.workflows
			m.bumpDomain(domainWorkflows)
		}
		return m, nil

	case workflowDefsLoadedMsg:
		if msg.err != nil {
			return m, m.setToast(toastError, formatErrorWithContext("Failed to load workflow definitions", msg.err))
		}
		if msg.projectID == m.activeProjectID() {
			m.workflowDefs = workflowDefinitions{project: msg.projectID, defs: msg.defs}
			m.bumpDomain(domainWorkflows)
		}
		return m, nil

	case workflowStartedMsg:
		var cmds []tea.Cmd
		if msg.workflow.Run.ID != "" {
			m.upsertWorkflow(msg.workflow)
		}
		if msg.err != nil {
			cmds = append(cmds, m.setToast(toastError, formatErrorWithContext("Workflow failed", msg.err)))
		} else if msg.workflow.Run.ID != "" {
			cmds = append(cmds, m.setToast(toastSuccess, "Workflow "+cmp.Or(msg.workflow.Run.WorkflowName, string(msg.workflow.Run.ID))+": "+string(msg.workflow.Run.Status)))
		}
		if msg.projectID != "" {
			cmds = append(cmds, m.loadWorkflowsCmd(msg.projectID))
		}
		return m, tea.Batch(cmds...)

	case modifiedFilesMsg:
		if msg.threadID != m.activeThreadID || msg.revision != m.modified.revision {
			return m, nil
		}
		m.modified.files = msg.files
		if msg.err != nil {
			return m, m.setToast(toastError, formatErrorWithContext("Modified files failed", msg.err))
		}
		return m, nil

	case diffLoadedMsg:
		return m.applyDiff(msg)

	case diffFileContentsMsg:
		return m.applyDiffFileContents(msg)

	case commitsLoadedMsg:
		if msg.threadID == m.activeThreadID {
			m.commits = msg.commits
			m.bumpDomain(domainDiff)
		}
		if msg.err != nil {
			return m, m.setToast(toastError, formatErrorWithContext("Commits failed", msg.err))
		}
		return m, nil

	case gitStatusLoadedMsg:
		if msg.workdir == m.activeWorkspaceDir() || m.activeWorkspaceDir() == "" {
			prevSyncErr := m.git.syncErr
			m.git = newGitState(msg.status, msg.err)
			m.git.syncErr = prevSyncErr
			m.bumpDomain(domainStatus)
		}
		return m, nil

	case usageLoadedMsg:
		m.usage = newUsageState(msg.limits, msg.report24h, msg.report7d, msg.err)
		m.bumpDomain(domainUsage)
		return m, nil

	case mcpServersLoadedMsg:
		return m.applyMCPServersLoaded(msg)

	case peerLinksLoadedMsg:
		return m.applyPeerLinksLoaded(msg)

	case mcpServerToggledMsg:
		return m.applyMCPServerToggled(msg)

	case mcpServerTestedMsg:
		return m.applyMCPServerTested(msg)

	case mcpOAuthStartedMsg:
		return m.applyMCPOAuthStarted(msg)

	case mcpOAuthCompletedMsg:
		return m.applyMCPOAuthCompleted(msg)

	case mcpOAuthCanceledMsg:
		return m.applyMCPOAuthCanceled(msg)

	case mcpOAuthBrowserOpenedMsg:
		return m.applyMCPOAuthBrowserOpened(msg)

	case mcpOAuthLoggedOutMsg:
		return m.applyMCPOAuthLoggedOut(msg)

	case externalProcessFinishedMsg:
		return m.finishExternalProcess(msg)

	case composerEditorFinishedMsg:
		return m.finishComposerEditor(msg)

	case workspaceFilesLoadedMsg:
		return m.applyWorkspaceFiles(msg), nil

	case execFinishedMsg:
		return m.finishExecCommand(msg)

	case terminalsLoadedMsg:
		if msg.err == nil {
			m.setThreadTerminals(msg.threadID, msg.sessions)
		}
		return m, nil

	case terminalOpenedMsg:
		return m.applyTerminalOpened(msg)

	case projectScriptsLoadedMsg:
		return m.applyProjectScripts(msg)

	case terminalWriteErrMsg:
		return m, m.setToast(toastError, formatErrorWithContext("Terminal write failed", msg.err))

	case terminalClosedMsg:
		if msg.err != nil {
			return m, m.setToast(toastError, formatErrorWithContext("Failed to close terminal", msg.err))
		}
		return m, m.loadTerminalsCmd(msg.threadID)

	case threadDeletedMsg:
		if msg.err != nil {
			return m, m.setToast(toastError, formatError(msg.err))
		}
		m.removeThread(msg.threadID)
		var draft tea.Cmd
		if m.activeThreadID == msg.threadID {
			m, draft = m.startDraft(m.activeProjectID())
		}
		return m, tea.Batch(draft, m.setToast(toastSuccess, "Thread deleted"), m.loadSnapshotCmd())

	case bulkThreadActionMsg:
		return m.finishBulkThreadAction(msg)

	case actionResultMsg:
		var cmds []tea.Cmd
		if msg.err == nil && msg.undo != nil {
			m = m.withThreadUndo(msg.undo)
		}
		switch {
		case msg.err != nil:
			var outcome recoveryOutcome
			m, outcome = m.recover(msg.lost, msg.err)
			prefix := ""
			if msg.lost.origin.thread != "" {
				if title := oneLine(cmp.Or(m.threadTitle(msg.lost.origin.thread), msg.lost.label)); title != "" {
					prefix = "Send failed (" + title + ")"
				}
			} else if label := oneLine(msg.lost.label); label != "" {
				prefix = "Send failed (" + label + ")"
			}
			cmds = append(cmds, m.setToast(toastError, formatErrorWithContext(prefix, msg.err)+recoverySuffix(outcome)))
		case msg.notice != "":
			cmds = append(cmds, m.setToast(toastSuccess, msg.notice))
		}
		m.draftStore.Unpin(msg.lost.draft.Files())
		m.draftStore.Unpin(msg.pinnedFiles)
		if msg.reload {
			cmds = append(cmds, m.loadSnapshotCmd())
			if m.activeThreadID != "" {
				cmds = append(cmds, m.loadThreadCmd(m.activeThreadID))
			}
		}
		return m, tea.Batch(cmds...)

	case subscribedMsg:
		wasDegraded := m.connectionDegraded()
		var cmds []tea.Cmd
		if msg.err == nil {
			m.sub.set(msg.ch, msg.unsub)
			m.connState = ConnectionConnected
			m.connMessage = ""
			m.connAttempt = 0
			m.connRetrying = false
			m.bumpDomain(domainStatus)
			if msg.withSnapshot {
				var snapCmd tea.Cmd
				m, snapCmd = m.applySnapshot(msg.snapshot)
				cmds = append(cmds, snapCmd)
			}
			if wasDegraded {
				var recoverCmd tea.Cmd
				m, recoverCmd = m.recoverAfterReconnect()
				cmds = append(cmds, recoverCmd, m.setToast(toastSuccess, "Reconnected to xocode server"))
			}
			cmds = append(cmds, waitForEventCmd(msg.ch))
			return m, tea.Batch(cmds...)
		}
		if msg.withSnapshot && msg.snapshot.err == nil {
			var snapCmd tea.Cmd
			m, snapCmd = m.applySnapshot(msg.snapshot)
			cmds = append(cmds, snapCmd)
		}
		if errors.Is(msg.err, ErrIncompatibleProtocol) {
			formatted := formatError(msg.err)
			m.connState = ConnectionIncompatible
			m.connMessage = formatted
			m.connRetrying = false
			m.bumpDomain(domainStatus)
			cmds = append(cmds, m.setToast(toastError, formatted))
			return m, tea.Batch(cmds...)
		}
		m.connState = ConnectionReconnecting
		m.connMessage = formatError(msg.err)
		m.bumpDomain(domainStatus)
		var retryCmd tea.Cmd
		m, retryCmd = m.scheduleReconnect()
		cmds = append(cmds, retryCmd)
		if !wasDegraded {
			cmds = append(cmds, m.setToast(toastError, formatErrorWithContext("Event stream unavailable", msg.err)))
		}
		return m, tea.Batch(cmds...)

	case reconnectTickMsg:
		if msg.id != m.connRetryID || !m.connRetrying || m.connState == ConnectionIncompatible {
			return m, nil
		}
		m.connRetrying = false
		if m.backend == nil {
			return m, nil
		}
		return m, m.subscribeCmd(true)

	case backendEventMsg:
		if !msg.ok {
			m.sub.close()
			if m.connState == ConnectionIncompatible {
				return m, nil
			}
			wasDegraded := m.connectionDegraded()
			m.connState = ConnectionReconnecting
			if m.connMessage == "" {
				m.connMessage = "Server disconnected, reconnecting"
			}
			m.bumpDomain(domainStatus)
			m, retryCmd := m.scheduleReconnect()
			if !wasDegraded {
				return m, tea.Batch(retryCmd, m.setToast(toastInfo, m.connMessage))
			}
			return m, retryCmd
		}
		m, evCmd := m.handleBackendEvent(msg.event)
		return m, tea.Batch(waitForEventCmd(m.sub.channel()), evCmd)

	case tea.MouseMsg:
		return m.handleMouseMsg(msg)
	case tea.KeyPressMsg:
		return m.handleKeyMsg(msg)
	case tea.PasteMsg:
		return m.handlePaste(msg)
	case clipboardImageMsg:
		return m.applyClipboardImage(msg)
	case secretPasteRedactedMsg:
		return m.applyRedactedSecretPaste(msg)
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

func (m Model) applySnapshot(msg snapshotLoadedMsg) (Model, tea.Cmd) {
	if msg.err != nil {
		return m, m.setToast(toastError, formatErrorWithContext("Failed to load state", msg.err))
	}
	allThreads := slices.Concat(msg.snapshot.Threads, msg.snapshot.ArchivedThreads)
	m.unread = m.unreadAfterSnapshot(allThreads)
	m.projects, m.threads, m.archivedThreads = msg.snapshot.Projects, msg.snapshot.Threads, msg.snapshot.ArchivedThreads
	m.bumpDomain(domainThreads)
	if msg.snapshot.SnapshotSequence > m.lastEventSeq {
		m.lastEventSeq = msg.snapshot.SnapshotSequence
	}
	m.search.invalidated = m.search.input.Query != ""
	if m.search.invalidated {
		m.bumpDomain(domainSearch)
	}
	var cmds []tea.Cmd
	if !m.notifications.hydrated {
		m.notifications = m.notifications.seedShells(allThreads)
	} else {
		hidden := m.hiddenThreadIDs()
		for i := range msg.snapshot.Threads {
			var notifyCmd tea.Cmd
			m.notifications, notifyCmd = m.notifications.observeShell(msg.snapshot.Threads[i], hidden, m.defaultConfig.Notifications, m.focused, m.getenv)
			if notifyCmd != nil {
				cmds = append(cmds, notifyCmd)
			}
		}
	}
	if m.activeThreadID != "" {
		m.initialDraft = nil
		var loadCmd tea.Cmd
		m, loadCmd = m.startThreadLoad(m.activeThreadID)
		cmds = append(cmds, loadCmd, m.loadTerminalsCmd(m.activeThreadID))
	} else if !m.draftMode {
		m.draftMode = true
		m.resetDraftState()
		m = m.restoreSavedNewThreadDraft("")
		m.recalculateLayout()
	}
	if m.openThreadPicker {
		m.openThreadPicker = false
		if m.activeThreadID == "" {
			var pickerCmd tea.Cmd
			m, pickerCmd = m.openThreads()
			if pickerCmd != nil {
				cmds = append(cmds, pickerCmd)
			}
		}
	}
	if pid := m.activeProjectID(); pid != "" {
		cmds = append(cmds, m.loadWorkflowsCmd(pid))
	}
	if healthCmd := m.loadAllProjectsHealthCmd(m.projects); healthCmd != nil {
		cmds = append(cmds, healthCmd)
	}
	cmds = append(cmds, m.syncWorkspaceRoot())
	if wd := m.activeWorkspaceDir(); wd != "" {
		cmds = append(cmds, m.loadGitStatusCmd(wd))
	}
	return m, tea.Batch(cmds...)
}

func (m *Model) resetThreadViewState() {
	m.freshContext = false
	m.threadLoading = false
	m.threadLoadErr = ""
	m.threadLoadRev = 0
	m.sidebar, m.sidebarScroll = min(m.sidebar, sidebarHidden), 0
	m.git, m.modified = gitState{}, modifiedFiles{}
	m.bumpDomain(domainStatus)
}

func (m Model) stashAndSetComposer(text string) Model {
	return m.withComposer(m.composer.StashDraft().SetValue(text))
}

func (m Model) nextRevision() uint64 { return m.revisions.Add(1) }

func (m Model) applyThreadProjection(proj domain.ThreadProjection, revision uint64) (Model, tea.Cmd) {
	return m.applyThreadProjectionWithShell(proj, nil, revision, false, transcript.SyncHintFull)
}

func (m Model) applyThreadProjectionWithShell(proj domain.ThreadProjection, shell *domain.ThreadShell, revision uint64, metadataOnly bool, hint transcript.SyncHint) (Model, tea.Cmd) {
	threadChanged := m.activeProj == nil || m.activeProj.Thread.ID != proj.Thread.ID
	if !threadChanged && revision < m.activeRevision {
		return m, nil
	}
	m.activeRevision = revision
	prevProjectID := m.activeProjectID()
	pCopy := proj
	var failedRevert tea.Cmd
	if failure := proj.Thread.RollbackFailure; failure != nil && !threadChanged {
		if known := m.activeProj.Thread.RollbackFailure; known == nil || known.RequestID != failure.RequestID {
			failedRevert = m.setToast(toastError, "Revert failed: "+failure.Message)
		}
	}
	if m.activeThreadID != proj.Thread.ID {
		m.resetThreadViewState()
		m.editingQueuedRunID, m.editingAttachmentIDs = "", nil
		m.diff, m.commits = nil, nil
		m.bumpDomain(domainDiff)
	}
	m.activeProj, m.activeThreadID, m.draftMode = &pCopy, proj.Thread.ID, false
	m.threadLoading, m.threadLoadErr = false, ""
	if threadChanged && m.history.current() != proj.Thread.ID {
		m.history = m.history.record(proj.Thread.ID)
	}
	m.bumpDomain(domainThreadProj)

	var currentShell domain.ThreadShell
	if shell != nil && (shell.LatestVisibleMessage != nil || len(proj.Messages) == 0) {
		currentShell = *shell
	} else {
		currentShell = domain.BuildThreadShell(proj)
	}
	m.activeProjShell = &cachedThreadShell{proj: m.activeProj, shell: currentShell}
	m.upsertThread(currentShell, false)
	var notifyCmd tea.Cmd
	m.notifications, notifyCmd = m.notifications.observeShell(currentShell, m.hiddenThreadIDs(currentShell), m.defaultConfig.Notifications, m.focused, m.getenv)
	if !proj.Thread.ExplicitUnread {
		m.markSeen(proj.Thread.ID)
	}
	if !metadataOnly || threadChanged || !m.timeline.CanSkipMetadata(proj.Thread.ID, m.activeWorkspaceDir(), proj.Thread.ForkedFrom != nil) {
		m = m.syncTranscriptWithHint(hint)
	}
	var droppedDraftToast tea.Cmd
	var staleEditToast tea.Cmd
	if threadChanged {
		m = m.syncComposerHistory(extractUserPrompts(&pCopy))
		if saved, ok := m.threadDrafts[proj.Thread.ID]; ok {
			m = m.withoutThreadDraft(proj.Thread.ID)
			if m.composer.Empty() {
				cleanDraft, skipped := saved.draft.WithoutUnreadableFiles()
				if len(skipped) > 0 {
					droppedDraftToast = m.setToast(toastWarn, missingDraftAttachmentsNotice(skipped))
				}
				m.composer = m.composer.Restore(cleanDraft)
				m.recalculateLayout()
				m.freshContext = saved.freshContext
				staleEdit := saved.editingRun != "" && !hasQueuedRun(m.activeProj, saved.editingRun)
				if staleEdit {
					m.editingQueuedRunID = ""
					m.editingAttachmentIDs = nil
					staleEditToast = m.setToast(toastWarn, staleQueuedEditNotice)
				} else {
					m.editingQueuedRunID, m.editingAttachmentIDs = saved.editingRun, slices.Clone(saved.editingAttachmentIDs)
				}
				if len(skipped) > 0 || staleEdit {
					m = m.markThreadDraftDirty(proj.Thread.ID)
				}
			} else {
				m = m.keepDisplacedDraft(saved)
			}
		}
	}
	cmds := []tea.Cmd{m.syncWorkspaceRoot(), failedRevert, notifyCmd, droppedDraftToast, staleEditToast}
	m.recalculateLayout()

	if m.pendingFind != nil && m.pendingFind.threadID == proj.Thread.ID {
		m = m.applyPendingFind()
	} else if m.jump != "" {
		m.timeline = m.timeline.Jump(m.jump)
		m.jump = ""
	}
	m, diffCmd := m.refreshDiff(false)
	m, modifiedCmd := m.refreshModifiedFiles()
	cmds = append(cmds, diffCmd, modifiedCmd)
	if threadChanged {
		if wd := m.activeWorkspaceDir(); wd != "" {
			cmds = append(cmds, m.loadGitStatusCmd(wd))
		}
	}
	if proj.Thread.ProjectID != "" && (threadChanged || proj.Thread.ProjectID != prevProjectID) {
		cmds = append(cmds, m.loadWorkflowsCmd(proj.Thread.ProjectID))
	}
	return m, tea.Batch(cmds...)
}

func (m Model) reloadForDeltas(ev Event, unread bool) (Model, tea.Cmd) {
	m.lastEventSeq = max(m.lastEventSeq, ev.DurableSequence)
	var notify tea.Cmd
	if ev.Shell != nil {
		m.upsertThread(*ev.Shell, unread)
		m.notifications, notify = m.notifications.observeShell(*ev.Shell, m.hiddenThreadIDs(*ev.Shell), m.defaultConfig.Notifications, m.focused, m.getenv)
	}
	next, reload := m.startThreadLoad(m.activeThreadID)
	return next, tea.Batch(notify, reload)
}

func applyDomainEvents(proj *domain.ThreadProjection, events []domain.DomainEvent) (transcript.SyncHint, error) {
	initialLen := len(proj.TurnItems)
	var initialLastID domain.TurnItemID
	if initialLen > 0 {
		initialLastID = proj.TurnItems[initialLen-1].ID
	}
	canHint := initialLen > 0
	mutatedInitialTail := false
	appended := false

	for _, de := range events {
		switch de.Type {
		case domain.EventMessageUpdated:
			if err := orchestrator.ApplyEvent(proj, de); err != nil {
				return transcript.SyncHintFull, err
			}
		case domain.EventTurnItemUpdated:
			beforeLen := len(proj.TurnItems)
			var beforeLastID domain.TurnItemID
			if beforeLen > 0 {
				beforeLastID = proj.TurnItems[beforeLen-1].ID
			}
			var itemID domain.TurnItemID
			if canHint {
				itemID = turnItemEventID(de)
			}
			if err := orchestrator.ApplyEvent(proj, de); err != nil {
				return transcript.SyncHintFull, err
			}
			if !canHint {
				continue
			}
			afterLen := len(proj.TurnItems)
			if itemID == "" || afterLen == 0 {
				canHint = false
				continue
			}
			afterLastID := proj.TurnItems[afterLen-1].ID
			switch {
			case afterLen == beforeLen:
				if itemID != beforeLastID || afterLastID != beforeLastID {
					canHint = false
					continue
				}
				if !appended {
					mutatedInitialTail = true
				}
			case afterLen == beforeLen+1:
				if appended || mutatedInitialTail || afterLastID != itemID {
					canHint = false
					continue
				}
				appended = true
			default:
				canHint = false
			}
		default:
			canHint = false
			if err := orchestrator.ApplyEvent(proj, de); err != nil {
				return transcript.SyncHintFull, err
			}
		}
	}

	if !canHint {
		return transcript.SyncHintFull, nil
	}
	if appended {
		if len(proj.TurnItems) == initialLen+1 {
			return transcript.SyncHintTailAppend, nil
		}
		return transcript.SyncHintFull, nil
	}
	if len(proj.TurnItems) == initialLen && proj.TurnItems[len(proj.TurnItems)-1].ID == initialLastID {
		return transcript.SyncHintTailMutate, nil
	}
	return transcript.SyncHintFull, nil
}

func turnItemEventID(ev domain.DomainEvent) domain.TurnItemID {
	var payload struct {
		ID   domain.TurnItemID `json:"id"`
		Item struct {
			ID domain.TurnItemID `json:"id"`
		} `json:"item"`
	}
	if err := json.Unmarshal(ev.Payload, &payload); err != nil {
		return ""
	}
	if payload.Item.ID != "" {
		return payload.Item.ID
	}
	return payload.ID
}

func (m Model) handleBackendEvent(ev Event) (Model, tea.Cmd) {
	switch ev.Type {
	case EventThreadUpdated:
		threadID := ev.ThreadID
		if threadID == "" && ev.Projection != nil {
			threadID = ev.Projection.Thread.ID
		}
		if threadID == "" && ev.Shell != nil {
			threadID = ev.Shell.ID
		}
		if threadID == "" && ev.Metadata != nil {
			threadID = ev.Metadata.ID
		}
		if m.sideChat != nil && m.sideChat.threadID != "" && threadID == m.sideChat.threadID {
			if ev.DurableSequence > m.lastEventSeq {
				m.lastEventSeq = ev.DurableSequence
			}
			return m.applySideChatEvent(ev)
		}
		if threadID != m.activeThreadID || m.activeThreadID == "" {
			if ev.DurableSequence > m.lastEventSeq {
				m.lastEventSeq = ev.DurableSequence
			}
			var shell domain.ThreadShell
			switch {
			case ev.Shell != nil:
				shell = *ev.Shell
			case ev.Projection != nil:
				shell = domain.BuildThreadShell(*ev.Projection)
			default:
				return m, nil
			}
			m.upsertThread(shell, true)
			var notifyCmd tea.Cmd
			m.notifications, notifyCmd = m.notifications.observeShell(shell, m.hiddenThreadIDs(shell), m.defaultConfig.Notifications, m.focused, m.getenv)
			return m, notifyCmd
		}
		if ev.Projection != nil {
			if ev.DurableSequence > m.lastEventSeq {
				m.lastEventSeq = ev.DurableSequence
			}
			return m.applyThreadProjectionWithShell(*ev.Projection, ev.Shell, m.nextRevision(), false, transcript.SyncHintFull)
		}
		if ev.Metadata != nil && m.activeProj != nil && ev.Metadata.ID == m.activeThreadID && len(ev.DomainEvents) == 0 {
			if ev.DurableSequence > m.lastEventSeq {
				m.lastEventSeq = ev.DurableSequence
			}
			current := *m.activeProj
			current.Thread = *ev.Metadata
			current.UpdatedAt = ev.Metadata.UpdatedAt
			return m.applyThreadProjectionWithShell(current, ev.Shell, m.nextRevision(), true, transcript.SyncHintFull)
		}
		if len(ev.DomainEvents) > 0 {
			if m.activeProj == nil || m.activeProj.Thread.ID != threadID || m.activeRevision < m.threadLoadRev {
				return m.reloadForDeltas(ev, true)
			}
			if ev.DurableSequence > 0 {
				if m.lastEventSeq > 0 && ev.DurableSequence <= m.lastEventSeq {
					if ev.Shell != nil {
						m.upsertThread(*ev.Shell, false)
					}
					return m, nil
				}
				firstSeq := ev.DurableSequence - int64(len(ev.DomainEvents)) + 1
				if m.lastEventSeq > 0 && firstSeq != m.lastEventSeq+1 {
					return m.reloadForDeltas(ev, false)
				}
			}
			current := *m.activeProj
			hint, err := applyDomainEvents(&current, ev.DomainEvents)
			if err != nil {
				return m.reloadForDeltas(ev, false)
			}
			if ev.DurableSequence > m.lastEventSeq {
				m.lastEventSeq = ev.DurableSequence
			}
			return m.applyThreadProjectionWithShell(current, ev.Shell, m.nextRevision(), false, hint)
		}
		return m.reloadForDeltas(ev, true)
	case EventThreadDeleted:
		if ev.DurableSequence > m.lastEventSeq {
			m.lastEventSeq = ev.DurableSequence
		}
		m.setThreadTerminals(ev.ThreadID, nil)
		if m.terminal != nil && m.terminal.threadID == ev.ThreadID {
			m.terminal = nil
		}
		m.removeThread(ev.ThreadID)
		var discardCmd tea.Cmd
		m, discardCmd = m.discardThreadDraft(ev.ThreadID)
		if m.activeThreadID == ev.ThreadID {
			activePaths := m.composer.Draft().TempSecretPaths()
			m = m.withComposer(m.composer.Reset())
			enterCmd := m.enterDraftMode()
			return m, tea.Batch(discardCmd, m.deleteTempSecretsCmd(activePaths), enterCmd)
		}
		if discardCmd != nil {
			return m, discardCmd
		}
	case EventShellUpdated:
		if ev.DurableSequence > m.lastEventSeq {
			m.lastEventSeq = ev.DurableSequence
		}
		if ev.Shell != nil {
			m.upsertThread(*ev.Shell, true)
			var notifyCmd tea.Cmd
			m.notifications, notifyCmd = m.notifications.observeShell(*ev.Shell, m.hiddenThreadIDs(*ev.Shell), m.defaultConfig.Notifications, m.focused, m.getenv)
			return m, notifyCmd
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
	case EventVCSUpdated:
		if !sameWorkspaceDir(ev.Workdir, m.activeWorkspaceDir()) {
			return m, nil
		}
		if ev.GitStatus != nil {
			m.git = newGitState(*ev.GitStatus, nil)
			m.git.syncErr = ev.VCSSyncError
			m.vcsGen++
			m.bumpDomain(domainStatus)
			m, diffCmd := m.refreshDiff(false)
			return m, diffCmd
		}
		if m.git.syncErr != ev.VCSSyncError {
			m.git.syncErr = ev.VCSSyncError
			m.bumpDomain(domainStatus)
		}
		return m, nil
	case EventTerminalUpdated:
		return m.applyTerminalEvent(ev.Terminal)
	case EventNotice:
		if ev.Err != nil {
			return m, m.setToast(toastError, formatError(ev.Err))
		}
		if ev.Message != "" {
			return m, m.setToast(toastInfo, ev.Message)
		}
	case EventConnectionStatus:
		wasDegraded := m.connectionDegraded()
		prevState := m.connState
		m.connState = ev.ConnectionState
		if ev.ConnectionState == "" {
			m.connState = ConnectionConnected
		}
		m.connMessage = ev.Message
		m.bumpDomain(domainStatus)
		switch m.connState {
		case ConnectionConnected:
			m.connAttempt = 0
			m.connRetrying = false
			m.connMessage = ""
			if wasDegraded {
				var recoverCmd tea.Cmd
				m, recoverCmd = m.recoverAfterReconnect()
				return m, tea.Batch(recoverCmd, m.setToast(toastSuccess, "Reconnected to xocode server"))
			}
			return m, nil
		case ConnectionReconnecting:
			if prevState != ConnectionReconnecting {
				return m, m.setToast(toastInfo, cmp.Or(ev.Message, "Server disconnected, reconnecting"))
			}
			return m, nil
		case ConnectionDisconnected:
			if prevState != ConnectionDisconnected {
				return m, m.setToast(toastError, cmp.Or(ev.Message, "Disconnected from xocode server"))
			}
			return m, nil
		case ConnectionIncompatible:
			m.connRetrying = false
			return m, m.setToast(toastError, cmp.Or(ev.Message, "Incompatible xocode server protocol"))
		}
	case EventResync:
		m.lastEventSeq = ev.DurableSequence
		cmds := []tea.Cmd{m.loadSnapshotCmd()}
		if m.activeThreadID != "" {
			var loadCmd tea.Cmd
			m, loadCmd = m.startThreadLoad(m.activeThreadID)
			cmds = append(cmds, loadCmd, m.loadTerminalsCmd(m.activeThreadID))
		}
		if m.diff != nil && m.diff.failure != "" {
			var diffCmd tea.Cmd
			m, diffCmd = m.retryDiff()
			cmds = append(cmds, diffCmd)
		}
		if pid := m.activeProjectID(); pid != "" {
			cmds = append(cmds, m.loadWorkflowsCmd(pid))
		}
		return m, tea.Batch(cmds...)
	}
	return m, nil
}

func wheelStep(msg tea.MouseMsg, step int) (int, bool) {
	if _, ok := msg.(tea.MouseWheelMsg); !ok {
		return 0, false
	}
	switch msg.Mouse().Button {
	case tea.MouseWheelUp:
		return -step, true
	case tea.MouseWheelDown:
		return step, true
	default:
		return 0, false
	}
}

func isLeftClick(msg tea.MouseMsg) bool {
	_, click := msg.(tea.MouseClickMsg)
	return click && msg.Mouse().Button == tea.MouseLeft
}

func (m Model) handleMouseMsg(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if len(m.dialogs) > 0 {
		return m.updateDialog(msg)
	}
	if m.toastText != "" && isLeftClick(msg) {
		area, _ := m.toastPanel()
		if area.contains(msg.Mouse().X, msg.Mouse().Y) {
			m.clearToast()
			return m, nil
		}
	}
	if m.terminal != nil {
		return m.handleTerminalMouse(msg)
	}
	if m.diff != nil {
		return m.handleDiffMouse(msg)
	}
	if m.sideChatVisible() {
		return m.handleSideChatMouse(msg)
	}

	mouse := msg.Mouse()
	if m.sidebarVisible() {
		if m.sidebarRect.contains(mouse.X, mouse.Y) {
			if delta, ok := wheelStep(msg, sidebarWheelLines); ok {
				return m.scrollSidebar(delta), nil
			}
			return m, nil
		}
		if m.sidebarOverlaid() {
			if isLeftClick(msg) {
				return m.closeSidebarOverlay(), nil
			}
			return m, nil
		}
	}

	docked := m.prompt != nil && m.composerRect.contains(mouse.X, mouse.Y)
	if delta, ok := wheelStep(msg, 1); ok {
		switch {
		case docked:
			m.prompt = m.prompt.Scroll(delta, m.promptSize(m.composerRect.w))
		case m.timelineRect.contains(mouse.X, mouse.Y):
			timeline, cmd := m.timeline.Scroll(msg)
			m.timeline = timeline
			return m, cmd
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
		return m.clickTranscript(mouse.X-m.timelineRect.x, mouse.Y-m.timelineRect.y)
	}
	return m, nil
}

func (m Model) handleComposerKey(msg tea.KeyPressMsg) (Model, tea.Cmd) {
	key := msg.String()
	sendKey := m.sendShortcut()
	if m.composer.Completing() && (m.editingQueuedRunID == "" || key != sendKey && key != "esc") {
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
			if m.exactProviderCommand() {
				draft := m.composer.Draft()
				if m, cmd, blocked := m.blockUnresolvedRedaction(draft); blocked {
					return m, cmd
				}
				return m.withComposer(m.composer.Reset()).dispatchUserMessage(draft, "")
			}
			next, command := m.composer.Accept()
			m = m.withComposer(next)
			if sc, ok := ParseSlashCommand(command); ok {
				sc.draft = composer.Plain(command)
				return m.executeSlashCommand(sc)
			}
			return m, nil
		}
	}

	switch {
	case key == "up" || key == "down":
		delta := 1
		if key == "up" {
			delta = -1
		}
		if next, ok := m.composer.Recall(delta); ok {
			return m.withComposer(next), nil
		}
	case key == sendKey:
		return m.submitComposer()
	case key == "enter" && sendKey == config.SendShortcutCtrlEnter:
		return m.withComposer(m.composer.Newline()), nil
	case key == "esc":
		return m.handleComposerEscape()
	}

	return m.updateComposer(msg)
}

func (m Model) submitComposer() (Model, tea.Cmd) {
	draft := m.composer.Draft()
	text := strings.TrimSpace(draft.Text())
	if text == "" {
		return m, nil
	}
	if m, cmd, blocked := m.blockUnresolvedRedaction(draft); blocked {
		return m, cmd
	}
	m = m.withComposer(m.composer.Reset())
	if _, command := ParseSlashCommand(draft.Value()); command && m.editingQueuedRunID == "" {
		if sc, ok := ParseSlashCommand(text); ok && (len(draft.Files()) == 0 || sc.Name == "queue" || sc.Name == "steer" || sc.Name == "editor") {
			sc.draft = draft
			return m.executeSlashCommand(sc)
		}
	}
	if _, shell := ParseShellCommand(draft.Value()); shell && m.editingQueuedRunID == "" && len(draft.Files()) == 0 {
		command, _ := ParseShellCommand(text)
		if command == "" {
			return m, m.setToast(toastError, "Usage: !<command>")
		}
		m, persistCmd := m.recordPromptHistory(draft)
		m, execCmd := m.runExecCommand(command)
		return m, tea.Batch(persistCmd, execCmd)
	}
	if m.editingQueuedRunID != "" && m.activeThreadID != "" {
		origin := m.origin()
		order, paths := draft.QueueFiles()
		input := EditQueuedRunInput{
			AttachmentEdit:  &domain.QueueAttachmentEdit{OriginalIDs: m.editingAttachmentIDs, Order: order},
			ThreadID:        m.activeThreadID,
			RunID:           m.editingQueuedRunID,
			Text:            text,
			AttachmentPaths: paths,
		}
		m.editingQueuedRunID = ""
		m.draftStore.Pin(paths)
		revision := m.nextRevision()
		return m, m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
			proj, err := b.EditQueuedRun(ctx, input)
			return threadMutatedMsg{
				projection: proj,
				revision:   revision,
				notice:     "Updated queued message",
				err:        err,
				lost:       restore{draft: draft, origin: origin, hasOrigin: true, editingRun: input.RunID, editingAttachmentIDs: input.AttachmentEdit.OriginalIDs},
			}
		})
	}
	m, persistCmd := m.recordPromptHistory(draft)
	sendDraft := draft
	if unescaped, ok := draft.UnescapePrefix("!"); ok {
		sendDraft = unescaped
	}
	m, sendCmd := m.dispatchUserMessage(sendDraft, "")
	return m, tea.Batch(persistCmd, sendCmd)
}

func (m Model) handlePaste(msg tea.PasteMsg) (tea.Model, tea.Cmd) {
	switch {
	case len(m.dialogs) > 0:
		return m.updateDialog(msg)
	case m.terminal != nil:
		return m.handleTerminalPaste(msg)
	case m.diff != nil:
		return m.handleDiffPaste(msg)
	case m.sideChatVisible():
		return m.handleSideChatPaste(msg)
	case m.sidebarOverlaid():
		return m, nil
	case m.timeline.FindEditing():
		timeline, cmd, _ := m.timeline.HandleFindPaste(msg)
		m.timeline = timeline
		return m, cmd
	case m.prompt == nil:
		return m.pasteToComposer(msg)
	}
	m, cmd, handled := m.updatePrompt(msg)
	if handled || m.prompt != nil {
		return m, cmd
	}
	m, paste := m.pasteToComposer(msg)
	return m, tea.Batch(cmd, paste)
}

func (m Model) applyClipboardImage(msg clipboardImageMsg) (Model, tea.Cmd) {
	if msg.questionRequestID != "" {
		q, ok := m.prompt.(dock.Question)
		if !ok || domain.RuntimeRequestID(q.Key()) != msg.questionRequestID || !q.Editing() {
			return m, nil
		}
		if msg.err != nil {
			if msg.fallback != nil && (errors.Is(msg.err, ErrNoClipboardImage) || errors.Is(msg.err, ErrNoClipboardTool)) {
				next, cmd, _ := m.updatePrompt(*msg.fallback)
				return next, cmd
			}
			formatted := formatError(msg.err)
			m.prompt = q.WithWarning(formatted)
			m.recalculateLayout()
			return m, m.setToast(toastError, formatted)
		}
		next, err := q.AttachFile(msg.path)
		m.prompt = next
		m.recalculateLayout()
		if err != nil {
			return m, m.setToast(toastError, formatError(err))
		}
		return m, m.setToast(toastSuccess, "Attached clipboard image")
	}
	if msg.err != nil {
		if msg.fallback != nil && (errors.Is(msg.err, ErrNoClipboardImage) || errors.Is(msg.err, ErrNoClipboardTool)) {
			return m.updateComposer(*msg.fallback)
		}
		return m, m.setToast(toastError, formatError(msg.err))
	}
	next, err := m.composer.AttachFile(msg.path)
	if err != nil {
		return m, m.setToast(toastError, formatError(err))
	}
	m = m.withComposer(next)
	return m, m.setToast(toastSuccess, "Attached clipboard image")
}

func (m Model) selectThread(id domain.ThreadID) (Model, tea.Cmd) {
	return m.selectThreadWithHistory(id, true)
}

func (m Model) selectThreadWithHistory(id domain.ThreadID, recordHistory bool) (Model, tea.Cmd) {
	if m.diff != nil {
		m = m.closeDiff()
	}
	m.jump = ""
	m.pendingFind = nil
	var closeSideCmd tea.Cmd
	if id != m.activeThreadID {
		m.terminal = nil
		if m.sideChat != nil {
			m, closeSideCmd = m.closeSideChat()
		}
		m = m.leaveThread()
		m.activeProj, m.activeProjShell, m.diff, m.commits = nil, nil, nil, nil
		m.timeline = m.timeline.Clear()
		m.resetThreadViewState()
		m.bumpDomain(domainDiff)
	}
	m.draftMode, m.activeThreadID = false, id
	if recordHistory {
		m.history = m.history.record(id)
	}
	m.bumpDomain(domainThreadProj | domainThreads)
	m.recalculateLayout()
	m.markSeen(id)
	scan := m.syncWorkspaceRoot()
	var loadCmd tea.Cmd
	m, loadCmd = m.startThreadLoad(id)
	return m, tea.Batch(closeSideCmd, scan, loadCmd, m.loadTerminalsCmd(id), m.dispatchCmd("", domain.ThreadReadMarkCommand{
		BaseCommand: domain.NewBaseCommand(id, domain.CmdThreadReadMark),
	}))
}

const (
	tuiReconnectInitialBackoff = 250 * time.Millisecond
	tuiReconnectMaxBackoff     = 5 * time.Second
)

func (m Model) connectionDegraded() bool {
	return m.connState != "" && m.connState != ConnectionConnected
}

func (m Model) reconnectDelay() time.Duration {
	delay := tuiReconnectInitialBackoff
	for range m.connAttempt {
		delay *= 2
		if delay >= tuiReconnectMaxBackoff {
			return tuiReconnectMaxBackoff
		}
	}
	return delay
}

func (m Model) scheduleReconnect() (Model, tea.Cmd) {
	if m.connState == ConnectionIncompatible {
		return m, nil
	}
	delay := m.reconnectDelay()
	m.connAttempt++
	m.connRetryID++
	m.connRetrying = true
	return m, m.after(delay, reconnectTickMsg{id: m.connRetryID})
}

func (m Model) reconnectNow() (Model, tea.Cmd) {
	if m.backend == nil {
		return m, nil
	}
	m.sub.close()
	m.connAttempt = 0
	m.connRetryID++
	m.connRetrying = false
	m.connState = ConnectionReconnecting
	m.connMessage = "Reconnecting to xocode server"
	m.bumpDomain(domainStatus)
	return m, tea.Batch(m.subscribeCmd(true), m.setToast(toastInfo, "Reconnecting to xocode server…"))
}

func (m Model) recoverAfterReconnect() (Model, tea.Cmd) {
	var cmds []tea.Cmd
	if m.activeThreadID != "" && m.threadLoadErr != "" {
		var loadCmd tea.Cmd
		m, loadCmd = m.startThreadLoad(m.activeThreadID)
		cmds = append(cmds, loadCmd)
	}
	if m.diff != nil && m.diff.failure != "" {
		var diffCmd tea.Cmd
		m, diffCmd = m.retryDiff()
		cmds = append(cmds, diffCmd)
	}
	return m, tea.Batch(cmds...)
}

func (m Model) startThreadLoad(id domain.ThreadID) (Model, tea.Cmd) {
	revision := m.nextRevision()
	if m.activeProj == nil || m.activeProj.Thread.ID != id {
		m.threadLoading = true
		m.threadLoadErr = ""
	}
	m.threadLoadRev = revision
	return m, m.loadThreadRevisionCmd(id, revision)
}

func (m Model) retryActiveThread() (Model, tea.Cmd) {
	if m.activeThreadID == "" {
		return m, nil
	}
	return m.startThreadLoad(m.activeThreadID)
}

func (m Model) activeAdditionalDirs() []string {
	if m.draftMode {
		return m.draft.AdditionalDirs
	}
	if m.activeProj != nil {
		return m.activeProj.Thread.AdditionalDirs
	}
	if shell := m.activeShell(); shell != nil {
		return shell.AdditionalDirs
	}
	return nil
}

func (m *Model) syncWorkspaceRoot() tea.Cmd {
	next, scan := m.composer.SetRoots(m.activeWorkspaceDir(), m.activeAdditionalDirs())
	m.composer = next
	return scan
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

func (m Model) activeRunID() domain.RunID {
	if m.activeProj == nil || m.activeRevision < m.threadLoadRev {
		if i := slices.IndexFunc(m.threads, func(s domain.ThreadShell) bool { return s.ID == m.activeThreadID }); i >= 0 && m.threads[i].ActiveRunID != nil {
			return *m.threads[i].ActiveRunID
		}
	}
	if m.activeProj != nil {
		if shell := m.activeShell(); shell != nil && shell.ActiveRunID != nil {
			return *shell.ActiveRunID
		}
	}
	return ""
}

func (m Model) activeRunInProgress() bool {
	return !m.draftMode && m.activeRunID() != ""
}

func (m Model) stopUnresponsive() bool {
	if m.activeProj == nil {
		return false
	}
	request, found := m.activeProj.StopRequest(m.activeRunID())
	return found && request.UnresponsiveAt != nil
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
		m.bumpDomain(domainThreadProj)
		m.recalculateLayout()
		return m, nil
	}
	next := domain.InteractionModePlan
	if m.activeProj.Thread.InteractionMode == domain.InteractionModePlan {
		next = domain.InteractionModeDefault
	}
	return m.setInteraction(next)
}

func (m Model) defaultFollowUpMode() domain.DispatchModeType {
	return choices.FollowUp(m.defaultConfig.Defaults.FollowUpBehavior, m.activeCapabilities())
}

func (m Model) alternateFollowUpMode() domain.DispatchModeType {
	if m.defaultFollowUpMode() == domain.DispatchSteerActive {
		return domain.DispatchQueueAfterActive
	}
	if caps := m.activeCapabilities(); caps != nil && !caps.Turns.CanSteer() {
		return domain.DispatchQueueAfterActive
	}
	return domain.DispatchSteerActive
}

func (m Model) dispatchUserMessage(draft composer.Draft, explicitMode domain.DispatchModeType) (Model, tea.Cmd) {
	if m.draftMode || m.activeThreadID == "" {
		return m.submitDraftThread(draft, false)
	}
	return m.sendDraft(draft, strings.TrimSpace(draft.Text()), explicitMode)
}

func (m Model) submitBackgroundOrNext() (Model, tea.Cmd) {
	draft := m.composer.Draft()
	text := strings.TrimSpace(draft.Text())
	if text == "" {
		return m, nil
	}
	if m, cmd, blocked := m.blockUnresolvedRedaction(draft); blocked {
		return m, cmd
	}
	if _, ok := ParseSlashCommand(draft.Value()); ok {
		return m.submitComposer()
	}
	if _, ok := ParseShellCommand(draft.Value()); ok && len(draft.Files()) == 0 {
		return m.submitComposer()
	}
	m, persistCmd := m.recordPromptHistory(draft)
	m = m.withComposer(m.composer.Reset())
	sendDraft := draft
	if unescaped, ok := draft.UnescapePrefix("!"); ok {
		sendDraft = unescaped
		text = strings.TrimSpace(sendDraft.Text())
	}
	if m.draftMode || m.activeThreadID == "" {
		m, createCmd := m.submitDraftThread(sendDraft, true)
		return m, tea.Batch(persistCmd, createCmd)
	}
	currentID := m.activeThreadID
	m, sendCmd := m.sendDraft(sendDraft, text, "")
	if nextID, ok := m.nextActionableThread(currentID); ok {
		var switchCmd tea.Cmd
		m, switchCmd = m.selectThread(nextID)
		return m, tea.Batch(persistCmd, sendCmd, switchCmd)
	}
	return m, tea.Batch(persistCmd, sendCmd, m.setToast(toastInfo, "Sent · no other thread to switch to"))
}

func (m Model) sendDraft(draft composer.Draft, text string, explicitMode domain.DispatchModeType) (Model, tea.Cmd) {
	origin := m.origin()
	label := m.threadTitle(m.activeThreadID)
	fresh := m.freshContext
	m.freshContext = false
	input := SendMessageInput{
		FreshContext:    fresh,
		ThreadID:        m.activeThreadID,
		Text:            text,
		AttachmentPaths: draft.Files(),
		DispatchMode:    explicitMode,
	}
	m.draftStore.Pin(input.AttachmentPaths)
	return m, m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		return actionResultMsg{err: b.SendMessage(ctx, input), lost: restore{draft: draft, origin: origin, hasOrigin: true, label: label, freshContext: fresh}}
	})
}

type cachedThreadShell struct {
	proj  *domain.ThreadProjection
	shell domain.ThreadShell
}

func (m Model) activeShell() *domain.ThreadShell {
	if m.activeProj != nil {
		if m.activeProjShell != nil && m.activeProjShell.proj == m.activeProj && m.activeProjShell.shell.ID == m.activeProj.Thread.ID {
			return &m.activeProjShell.shell
		}
		sh := domain.BuildThreadShell(*m.activeProj)
		return &sh
	}
	if i := slices.IndexFunc(m.threads, func(s domain.ThreadShell) bool { return s.ID == m.activeThreadID }); i >= 0 {
		sh := m.threads[i]
		return &sh
	}
	return nil
}

func (m Model) activeThreadPlace() (domain.ProjectID, string) {
	if m.activeProj != nil {
		return m.activeProj.Thread.ProjectID, m.activeProj.Thread.WorktreePath
	}
	if m.activeThreadID == "" {
		return "", ""
	}
	for _, shells := range [][]domain.ThreadShell{m.threads, m.archivedThreads} {
		if i := slices.IndexFunc(shells, func(s domain.ThreadShell) bool { return s.ID == m.activeThreadID }); i >= 0 {
			return shells[i].ProjectID, shells[i].WorktreePath
		}
	}
	return "", ""
}

func (m Model) activeProjectID() domain.ProjectID {
	if m.draftMode && m.draft.Scratch {
		return ""
	}
	if projectID, _ := m.activeThreadPlace(); projectID != "" {
		return projectID
	}
	if m.draftMode && m.draft.ProjectID != "" {
		return m.draft.ProjectID
	}
	if m.initialProject != "" {
		return m.initialProject
	}
	for _, p := range m.projects {
		if !p.Scratch {
			return p.ID
		}
	}
	return ""
}

func (m Model) findProject(id domain.ProjectID) *domain.Project {
	if i := slices.IndexFunc(m.projects, func(p domain.Project) bool { return p.ID == id }); i >= 0 {
		p := m.projects[i]
		return &p
	}
	return nil
}

func (m Model) activeWorkspaceDir() string {
	if _, worktree := m.activeThreadPlace(); strings.TrimSpace(worktree) != "" {
		return worktree
	}
	if p := m.findProject(m.activeProjectID()); p != nil {
		return p.WorkspaceRoot
	}
	return ""
}

func sameWorkspaceDir(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	ca, errA := checkpoint.CanonicalizePath(a)
	if errA != nil {
		ca = filepath.Clean(a)
	}
	cb, errB := checkpoint.CanonicalizePath(b)
	if errB != nil {
		cb = filepath.Clean(b)
	}
	return ca == cb
}

func (m Model) findProvider(id domain.ProviderInstanceID) *provider.ProbeResult {
	if i := slices.IndexFunc(m.providers, func(p provider.ProbeResult) bool { return p.InstanceID == id }); i >= 0 {
		p := m.providers[i]
		return &p
	}
	return nil
}

func (m Model) providerDisplayName(id domain.ProviderInstanceID) string {
	if probe := m.findProvider(id); probe != nil {
		return providerName(*probe)
	}
	return string(id)
}

func (m Model) modelDisplayName(id domain.ProviderInstanceID, slug string) string {
	if slug == "" {
		return "default"
	}
	if model, known := m.catalogModel(id, slug); known && model.DisplayName != "" {
		return model.DisplayName
	}
	return slug
}

func (m Model) activeProvider() *provider.ProbeResult {
	if m.activeProj != nil {
		return m.findProvider(m.activeProj.Thread.ProviderInstanceID)
	}
	if m.draftMode {
		return m.findProvider(m.draft.ProviderID)
	}
	return nil
}

func (m Model) activeCapabilitiesValue() (domain.ProviderCapabilities, bool) {
	var id domain.ProviderInstanceID
	switch {
	case m.activeProj != nil:
		id = m.activeProj.Thread.ProviderInstanceID
	case m.draftMode:
		id = m.draft.ProviderID
	}
	if id != "" {
		if i := slices.IndexFunc(m.providers, func(p provider.ProbeResult) bool { return p.InstanceID == id }); i >= 0 {
			return m.providers[i].Capabilities, true
		}
	}
	if m.activeProj != nil && len(m.activeProj.ProviderSessions) > 0 {
		return m.activeProj.ProviderSessions[len(m.activeProj.ProviderSessions)-1].Capabilities, true
	}
	return domain.ProviderCapabilities{}, false
}

func (m Model) activeCapabilities() *domain.ProviderCapabilities {
	if caps, ok := m.activeCapabilitiesValue(); ok {
		return &caps
	}
	return nil
}

func (m Model) resolveCheckpointArg(arg string) (domain.Checkpoint, error) {
	trimmed := strings.TrimSpace(arg)
	if m.activeProj == nil || trimmed == "" {
		return domain.Checkpoint{}, fmt.Errorf("Checkpoint %q not found", arg)
	}
	if ord, err := strconv.Atoi(strings.TrimPrefix(trimmed, "#")); err == nil {
		if i := slices.IndexFunc(m.activeProj.Checkpoints, func(cp domain.Checkpoint) bool { return cp.OrdinalWithinScope == ord }); i >= 0 {
			return m.activeProj.Checkpoints[i], nil
		}
	}
	for _, cp := range m.activeProj.Checkpoints {
		if string(cp.ID) == trimmed || cp.CommitSHA == trimmed {
			return cp, nil
		}
	}
	var matches []domain.Checkpoint
	for _, cp := range m.activeProj.Checkpoints {
		if strings.HasPrefix(string(cp.ID), trimmed) || strings.HasPrefix(cp.CommitSHA, trimmed) {
			matches = append(matches, cp)
		}
	}
	switch len(matches) {
	case 0:
		return domain.Checkpoint{}, fmt.Errorf("Checkpoint %q not found", arg)
	case 1:
		return matches[0], nil
	default:
		labels := make([]string, 0, len(matches))
		for _, cp := range matches {
			sha := cp.CommitSHA
			if len(sha) > 8 {
				sha = sha[:8]
			}
			labels = append(labels, fmt.Sprintf("#%d (%s)", cp.OrdinalWithinScope, cmp.Or(sha, string(cp.ID))))
		}
		return domain.Checkpoint{}, fmt.Errorf("Ambiguous checkpoint prefix %q matches %d checkpoints: %s", arg, len(matches), strings.Join(labels, ", "))
	}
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

func (m *Model) upsertProject(project domain.Project) {
	m.bumpDomain(domainThreads)
	if i := slices.IndexFunc(m.projects, func(p domain.Project) bool { return p.ID == project.ID }); i >= 0 {
		updated := slices.Clone(m.projects)
		updated[i] = project
		m.projects = updated
		return
	}
	m.projects = append(slices.Clip(m.projects), project)
}

func (m *Model) recordProjectHealth(res ProjectShowResult) {
	if res.Project.ID == "" {
		return
	}
	next := make(map[domain.ProjectID]ProjectShowResult, len(m.projectHealth)+1)
	for k, v := range m.projectHealth {
		next[k] = v
	}
	next[res.Project.ID] = res
	m.projectHealth = next
}

func (m Model) isProjectWorkspaceMissing(project domain.Project) bool {
	if project.Scratch || project.ID == "" {
		return false
	}
	res, ok := m.projectHealth[project.ID]
	if !ok || res.WorkspaceHealth != WorkspaceHealthMissing {
		return false
	}
	if res.Project.WorkspaceRoot != "" && project.WorkspaceRoot != "" && res.Project.WorkspaceRoot != project.WorkspaceRoot {
		return false
	}
	return true
}

func (m Model) activeMissingProject() (domain.Project, bool) {
	id := m.activeProjectID()
	if id == "" {
		return domain.Project{}, false
	}
	project := m.findProject(id)
	if project == nil || !m.isProjectWorkspaceMissing(*project) {
		return domain.Project{}, false
	}
	return *project, true
}

func (m Model) ensureProjectHealthCmd(projectID domain.ProjectID) tea.Cmd {
	if projectID == "" {
		return nil
	}
	project := m.findProject(projectID)
	if project == nil || project.Scratch {
		return nil
	}
	if cached, ok := m.projectHealth[projectID]; ok && cached.Project.WorkspaceRoot == project.WorkspaceRoot && cached.WorkspaceHealth != WorkspaceHealthUnknown {
		return nil
	}
	return m.loadProjectHealthCmd(projectID)
}

func formatRelocateTrustClearedToast(name string, projectID domain.ProjectID, repoCleared, workflowCleared bool) string {
	switch {
	case repoCleared && workflowCleared:
		return fmt.Sprintf("Relocated %s; repo script and workflow trigger trust cleared (run `xocode project trust %s`)", name, projectID)
	case repoCleared:
		return fmt.Sprintf("Relocated %s; repo script trust cleared (run `xocode project trust %s`)", name, projectID)
	default:
		return fmt.Sprintf("Relocated %s; workflow trigger trust cleared (run `xocode project trust %s`)", name, projectID)
	}
}

func (m *Model) upsertWorkflow(workflow WorkflowOverview) {
	if workflow.Run.ProjectID != m.activeProjectID() {
		return
	}
	m.bumpDomain(domainWorkflows)
	if i := slices.IndexFunc(m.workflows, func(w WorkflowOverview) bool { return w.Run.ID == workflow.Run.ID }); i >= 0 {
		updated := slices.Clone(m.workflows)
		updated[i] = workflow
		m.workflows = updated
		return
	}
	m.workflows = append([]WorkflowOverview{workflow}, m.workflows...)
}
