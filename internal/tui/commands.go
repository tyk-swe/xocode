package tui

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/app/choices"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/tui/composer"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

type intent func(Model) (Model, tea.Cmd)

const helpKeyColumn = 24

type commandFingerprint struct {
	synced                 bool
	hasActiveThread        bool
	hasActiveProj          bool
	isFork                 bool
	hasCheckpoints         bool
	hasQueuedRuns          bool
	hasQueuedMessages      bool
	hasHeldQueuedRun       bool
	canRetry               bool
	activeRunInProgress    bool
	editingQueuedRun       bool
	scratchWorkspace       bool
	draftMode              bool
	draftScratch           bool
	hasDiff                bool
	sidebarVisible         bool
	hasSubagents           bool
	hasActiveProject       bool
	canUndo                bool
	hasPrompt              bool
	hasAvailableProvider   bool
	hasProviderNeedingAuth bool
	canCompactContext      bool
	customCommandsVer      uint64
	hasRecovery            bool
	providerCommandsVer    uint64
	registry               *keymap.Registry
}

func (m Model) queuedPromptFlags() (hasRuns, hasMessages, hasHeld bool) {
	if m.activeProj == nil {
		return false, false, false
	}
	for i := range m.activeProj.Runs {
		run := &m.activeProj.Runs[i]
		if run.Status != domain.RunStatusQueued || run.IsContinuation() {
			continue
		}
		hasRuns = true
		if !run.IsAutomatic() {
			hasMessages = true
		}
		if run.QueueHeld {
			hasHeld = true
		}
		if hasMessages && hasHeld {
			break
		}
	}
	return hasRuns, hasMessages, hasHeld
}

func (m Model) canRetryRun() bool {
	if m.activeThreadID != "" && m.activeProj == nil && m.threadLoadErr != "" {
		return true
	}
	if m.activeProj == nil {
		return false
	}
	_, retriable := m.activeProj.PreparationToRetry()
	return retriable
}

func (m Model) commandFingerprint() commandFingerprint {
	hasQueuedRuns, hasQueuedMessages, hasHeldQueuedRun := m.queuedPromptFlags()
	caps, hasCaps := m.activeCapabilitiesValue()
	return commandFingerprint{
		synced:                 true,
		hasActiveThread:        m.activeThreadID != "",
		hasActiveProj:          m.activeProj != nil,
		isFork:                 m.activeProj != nil && m.activeProj.Thread.Lineage.RelationshipToParent != nil && *m.activeProj.Thread.Lineage.RelationshipToParent == domain.ThreadRelationshipFork,
		hasCheckpoints:         m.activeProj != nil && len(m.activeProj.Checkpoints) > 0,
		hasQueuedRuns:          hasQueuedRuns,
		hasQueuedMessages:      hasQueuedMessages,
		hasHeldQueuedRun:       hasHeldQueuedRun,
		canRetry:               m.canRetryRun(),
		activeRunInProgress:    m.activeRunInProgress(),
		editingQueuedRun:       m.editingQueuedRunID != "",
		scratchWorkspace:       m.scratchWorkspace(),
		draftMode:              m.draftMode,
		draftScratch:           m.draft.Scratch,
		hasDiff:                m.diff != nil,
		sidebarVisible:         m.sidebarVisible(),
		hasSubagents:           m.hasVisibleSubagents(),
		hasActiveProject:       m.activeProjectID() != "",
		canUndo:                m.canUndo() && m.composer.Empty(),
		hasPrompt:              m.prompt != nil,
		hasAvailableProvider:   m.hasAvailableProvider(),
		hasProviderNeedingAuth: m.hasProviderNeedingAuth(),
		canCompactContext:      hasCaps && caps.Context.CanCompactContext,
		customCommandsVer:      m.customCommands.version,
		hasRecovery:            len(m.recoveryQueue) > 0,
		providerCommandsVer:    m.providerCommands.version,
		registry:               m.registry(),
	}
}

func (m Model) enabled(id keymap.ID) bool {
	switch id {
	case keymap.Snooze, keymap.Unsnooze, keymap.ThreadRename, keymap.ThreadRetitle, keymap.ThreadTags, keymap.ThreadPin, keymap.ThreadSettle, keymap.ThreadArchive, keymap.ThreadDelete,
		keymap.ThreadFork, keymap.ThreadAutoSettle, keymap.ThreadGoal, keymap.ThreadRestartSession, keymap.RunStop, keymap.RunCancelResume, keymap.DiffOpen:
		return m.activeThreadID != ""
	case keymap.ThreadAddDir, keymap.ThreadDirs:
		return m.activeThreadID != "" || m.draftMode
	case keymap.MessageCopy, keymap.TranscriptCopy, keymap.ThreadExport:
		return m.activeThreadID != "" && m.activeProj != nil
	case keymap.ThreadMergeBack:
		return m.activeProj != nil && m.activeProj.Thread.Lineage.RelationshipToParent != nil &&
			*m.activeProj.Thread.Lineage.RelationshipToParent == domain.ThreadRelationshipFork
	case keymap.Rollback, keymap.CheckpointsOpen:
		return m.activeProj != nil && len(m.activeProj.Checkpoints) > 0
	case keymap.Redo:
		return m.activeProj != nil
	case keymap.QueuePromote, keymap.QueueEdit:
		_, hasMessages, _ := m.queuedPromptFlags()
		return hasMessages
	case keymap.QueueCancel, keymap.QueueOpen:
		hasRuns, _, _ := m.queuedPromptFlags()
		return hasRuns
	case keymap.QueueResume:
		_, _, hasHeld := m.queuedPromptFlags()
		return hasHeld
	case keymap.RunRetry:
		return m.canRetryRun()
	case keymap.InputAlternate:
		return m.activeRunInProgress() && m.editingQueuedRunID == ""
	case keymap.InputBackground:
		return m.editingQueuedRunID == "" && m.prompt == nil
	case keymap.ThreadWorktree:
		return !m.scratchWorkspace()
	case keymap.DraftWorktree:
		return m.draftMode && !m.draft.Scratch
	case keymap.SidebarToggle, keymap.ThreadSideChat:
		return m.activeThreadID != "" && m.diff == nil
	case keymap.SidebarScrollUp, keymap.SidebarScrollDown:
		return m.sidebarVisible()
	case keymap.TranscriptToggleBlock, keymap.TranscriptInspectBlock, keymap.TranscriptPrevBlock, keymap.TranscriptNextBlock, keymap.TranscriptPrevTurn, keymap.TranscriptNextTurn, keymap.TranscriptFind:
		return m.activeThreadID != "" && m.activeProj != nil && m.diff == nil
	case keymap.SubagentsOpen:
		return m.hasVisibleSubagents()
	case keymap.WorkflowsOpen:
		return m.activeProjectID() != ""
	case keymap.ThreadUndo:
		return m.canUndo() && m.composer.Empty()
	case keymap.ComposerEditor, keymap.InputHistory:
		return m.diff == nil && m.prompt == nil
	default:
		return true
	}
}

func (m Model) keyContext() keymap.Context {
	composerEmpty := m.composer.Value() == ""
	if m.prompt != nil {
		composerEmpty = !m.prompt.Editing()
	}
	return keymap.Context{
		ComposerEmpty: composerEmpty,
		DiffOpen:      m.diff != nil,
		RunActive:     m.activeRunInProgress(),
	}
}

func (m Model) binding(scope keymap.Scope, key string) (keymap.ID, bool) {
	command, ok := m.registry().ForKey(scope, key, m.keyContext())
	if !ok || !m.enabled(command.ID) {
		return "", false
	}
	return command.ID, true
}

func (m Model) diffBinding(key string) (keymap.ID, bool) {
	command, ok := m.registry().ForDiffKey(key, m.keyContext())
	if !ok || !m.enabled(command.ID) {
		return "", false
	}
	return command.ID, true
}

func (m Model) rejectCommand(sc SlashCommand, message string) (Model, tea.Cmd) {
	if sc.draft.Empty() && sc.Raw != "" {
		if cmd, ok := m.registry().ForSlash(sc.Name); ok && cmd.NeedsArgs {
			return m.commandArgument(cmd, sc.Raw, message)
		}
	}
	if !sc.draft.Empty() && m.composer.Empty() {
		m = m.withComposer(m.composer.Restore(sc.draft))
	}
	return m, m.setToast(toastError, message)
}

func (m Model) executeSlashCommand(sc SlashCommand) (Model, tea.Cmd) {
	if sc.Name == "" {
		return m.run(keymap.HelpOpen, sc)
	}
	command, ok := m.registry().ForSlash(sc.Name)
	if !ok {
		if sc.Name == "clear" && sc.Raw == "" && m.activeThreadID != "" {
			m.freshContext = true
			return m, m.setToast(toastInfo, "Next prompt starts a new session · esc cancels")
		}
		if sc.Name == "compact" && !m.supportsCustomCommand(sc.Name) && !m.supportsCommand(sc.Name) {
			instance, _, _, _ := m.currentSelectionSnapshot()
			providerName := cmp.Or(m.providerDisplayName(instance), "The current provider")
			return m, m.setToast(toastInfo, fmt.Sprintf("%s does not support native /compact. Use /clear for a fresh session or start a new thread.", providerName))
		}
		if sc.Name != "clear" && (m.supportsCustomCommand(sc.Name) || m.supportsCommand(sc.Name)) {
			draft := sc.draft
			if draft.Empty() {
				draft = composer.Plain("/" + sc.Name)
			}
			return m.dispatchUserMessage(draft, "")
		}
		return m.rejectCommand(sc, fmt.Sprintf("Unknown or unavailable command /%s (type /help)", sc.Name))
	}
	return m.run(command.ID, sc)
}

func (m Model) availableCommands() []keymap.Command {
	var resolved []keymap.Command
	hasSlash := func(name string) bool {
		return slices.ContainsFunc(resolved, func(c keymap.Command) bool {
			return strings.EqualFold(c.Slash, name) || slices.ContainsFunc(c.Aliases, func(a string) bool {
				return strings.EqualFold(a, name)
			})
		})
	}
	for command := range m.registry().All() {
		if command.Hidden || !m.enabled(command.ID) {
			continue
		}
		if command.ID == keymap.ConnectOpen && !m.hasAvailableProvider() {
			command.Suggested = true
			command.SearchOnly = false
		}
		if command.ID == keymap.LoginOpen && m.hasProviderNeedingAuth() {
			command.Suggested = true
			command.SearchOnly = false
		}
		if command.ID == keymap.RecoverOpen && len(m.recoveryQueue) > 0 {
			command.Suggested = true
			command.SearchOnly = false
		}
		resolved = append(resolved, command)
	}
	if m.activeThreadID != "" && !hasSlash("clear") {
		resolved = append(resolved, keymap.Command{
			Category:   keymap.CategoryThread,
			Title:      "Start a fresh session on the next prompt",
			Slash:      "clear",
			SearchOnly: true,
		})
	}
	if !hasSlash("compact") {
		title := "Compact conversation context"
		if caps := m.activeCapabilities(); caps == nil || !caps.Context.CanCompactContext {
			title = "Compact conversation context (unavailable on current provider)"
		}
		resolved = append(resolved, keymap.Command{
			Category:   keymap.CategoryPrompt,
			Title:      title,
			Slash:      "compact",
			SearchOnly: true,
		})
	}
	for _, command := range m.activeCustomCommands() {
		if !hasSlash(command.Slash) {
			resolved = append(resolved, command)
		}
	}
	for _, command := range m.activeProviderCommands() {
		if !hasSlash(command.Slash) {
			resolved = append(resolved, command)
		}
	}
	return resolved
}

func (m Model) syncCommands() Model {
	m = m.syncProviderCommands()
	fp := m.commandFingerprint()
	if fp == m.lastCommandFingerprint {
		return m
	}
	m.lastCommandFingerprint = fp
	prevPopup := m.composer.PopupHeight(m.height)
	m.composer = m.composer.WithCommands(m.availableCommands())
	if m.composer.PopupHeight(m.height) != prevPopup {
		m.recalculateLayout()
	}
	return m
}

const (
	commandsTabCore     = "core"
	commandsTabThread   = "thread"
	commandsTabModel    = "model"
	commandsTabView     = "view"
	commandsTabApp      = "app"
	commandsTabCustom   = "custom"
	commandsTabProvider = "provider"
)

func commandTabKey(category string) string {
	switch category {
	case keymap.CategoryThread, keymap.CategoryPrompt:
		return commandsTabThread
	case keymap.CategoryModel:
		return commandsTabModel
	case keymap.CategoryView:
		return commandsTabView
	case keymap.CategoryApp:
		return commandsTabApp
	case categoryCustom:
		return commandsTabCustom
	case categoryProvider:
		return commandsTabProvider
	default:
		return commandsTabApp
	}
}

func (m Model) commandArgument(cmd keymap.Command, value, problem string) (Model, tea.Cmd) {
	form, focus := dialog.NewForm(m.palette, cmd.Title, cmd.Slash, []dialog.Field{
		{Label: cmd.Usage(), Value: value, Required: true},
	}, func(values []string) intent {
		return func(m Model) (Model, tea.Cmd) {
			return m.run(cmd.ID, SlashCommand{Name: cmd.Slash, Raw: values[0], Args: strings.Fields(values[0])})
		}
	})
	return m.pushDialog(form.WithNote(problem)), focus
}

func (m Model) openCommands() (Model, tea.Cmd) {
	commands := m.availableCommands()
	items := make([]dialog.Item[intent], 0, len(commands))
	reg := m.registry()
	hasCustomCommands := false
	hasProviderCommands := false
	for _, command := range commands {
		cmd := command
		bindings := reg.DisplayBindings(cmd)
		hint := cmp.Or(strings.Join(bindings, ", "), cmd.Usage())
		catTab := commandTabKey(cmd.Category)
		if cmd.Category == categoryCustom {
			hasCustomCommands = true
		}
		if cmd.Category == categoryProvider {
			hasProviderCommands = true
		}
		tabs := []string{catTab}
		if !cmd.SearchOnly && cmd.Category != categoryCustom && cmd.Category != categoryProvider {
			tabs = []string{commandsTabCore, catTab}
		}
		keywords := make([]string, 0, len(cmd.Aliases)+len(bindings)+2)
		if cmd.Slash != "" {
			keywords = append(keywords, cmd.Slash, "/"+cmd.Slash)
		}
		for _, alias := range cmd.Aliases {
			keywords = append(keywords, alias, "/"+alias)
		}
		keywords = append(keywords, bindings...)
		items = append(items, dialog.Item[intent]{
			Category:   cmd.Category,
			Title:      cmd.Title,
			Keywords:   strings.Join(keywords, " "),
			Hint:       hint,
			Tabs:       tabs,
			Suggested:  cmd.Suggested,
			SearchOnly: cmd.SearchOnly,
			Intent: func(m Model) (Model, tea.Cmd) {
				if cmd.NeedsArgs && cmd.ID != "" {
					return m.commandArgument(cmd, "", "")
				}
				if cmd.ID != "" {
					return m.run(cmd.ID, SlashCommand{})
				}
				if cmd.NeedsArgs {
					return m.replacePrompt(composer.Plain("/" + cmd.Slash + " "))
				}
				return m.executeSlashCommand(SlashCommand{Name: cmd.Slash, draft: composer.Plain("/" + cmd.Slash)})
			},
		})
	}
	tabs := []dialog.Tab{
		{Key: commandsTabCore, Label: "Core"},
		{Key: commandsTabThread, Label: "Thread"},
		{Key: commandsTabModel, Label: "Model"},
		{Key: commandsTabView, Label: "View"},
		{Key: commandsTabApp, Label: "App"},
	}
	if hasCustomCommands {
		tabs = append(tabs, dialog.Tab{Key: commandsTabCustom, Label: "Custom"})
	}
	if hasProviderCommands {
		tabs = append(tabs, dialog.Tab{Key: commandsTabProvider, Label: "Provider"})
	}
	list, cmd := dialog.NewSelect(m.palette, "Commands", dialog.Medium, items)
	list = list.WithTabs(tabs, commandsTabCore)
	return m.pushDialog(list), cmd
}

func (m Model) openHelp() (Model, tea.Cmd) {
	return m.openTextWithKey("Help", dialog.Large, domainTheme, func(m Model) any { return m.lastCommandFingerprint }, Model.helpBody), nil
}

func (m Model) helpBody(width int) []string {
	reg := m.registry()
	heading := ui.Fg(m.palette.Muted).Bold(true)
	row := shortcutRows(m.palette, width, helpKeyColumn)
	intro := "Type / to find commands"
	if cmdKey := reg.ShortcutFor(keymap.CommandsOpen); cmdKey != "" {
		intro = fmt.Sprintf("Press %s to search every command", cmdKey)
	}
	lines := styledLines(ui.Fg(m.palette.Muted), wrapPlain(intro, width))
	lines = append(lines, "", heading.Render("Composer"))
	lines = append(lines, row(m.sendShortcut(), "Send prompt")...)
	newline, _ := reg.Command(keymap.InputNewline)
	if m.sendShortcut() == config.SendShortcutCtrlEnter {
		lines = append(lines, row("enter", "Insert a newline")...)
	} else if len(newline.Keys) > 0 {
		lines = append(lines, row(strings.Join(newline.Keys, ", "), newline.Title)...)
	}
	lines = append(lines, row("up, down", "Recall prompts by prefix")...)
	lines = append(lines, row("esc esc", "Interrupt the active run")...)
	lines = append(lines, row(cmp.Or(reg.ShortcutFor(keymap.AppInterrupt), "ctrl+c"), "Stash the draft, interrupt, or quit")...)
	commands := m.availableCommands()
	categories := []string{keymap.CategoryThread, keymap.CategoryPrompt, keymap.CategoryModel, keymap.CategoryView, keymap.CategoryApp, categoryCustom, categoryProvider}
	for _, category := range categories {
		var rows []string
		for _, command := range commands {
			if command.Category != category {
				continue
			}
			bindings := reg.DisplayBindings(command)
			left, right := strings.Join(bindings, ", "), command.Title
			switch {
			case left == "":
				left = command.Usage()
			case command.Slash != "":
				right += "  " + command.Usage()
			}
			if left != "" {
				rows = append(rows, row(left, right)...)
			}
		}
		if len(rows) > 0 {
			lines = append(lines, "", heading.Render(category))
			lines = append(lines, rows...)
		}
	}
	for _, section := range paneHelp {
		lines = append(lines, "", heading.Render(section.title))
		for _, entry := range section.rows {
			lines = append(lines, row(entry.key, entry.description)...)
		}
	}
	return lines
}

type paneHelpRow struct {
	key         string
	description string
}

var paneHelp = []struct {
	title string
	rows  []paneHelpRow
}{
	{title: "Composer and files", rows: []paneHelpRow{
		{key: "@", description: "Reference a file, thread, project or model"},
		{key: "#, $, :", description: "PR, skill reference or editable skill instructions"},
		{key: "ctrl+s in editor", description: "Save a multiline comment, quote or prompt"},
		{key: keymap.DialogMatches + " in threads", description: "Browse matching messages"},
		{key: keymap.DialogActions + " in threads", description: "Open thread actions (rename, pin, settle, archive, delete)"},
		{key: keymap.DialogTools + " in workflows", description: "Store, webhooks, signals and filters"},
		{key: "!<command>", description: "Run a workspace shell command (escape literal ! with \\!)"},
	}},
	{title: "Transcript and context", rows: []paneHelpRow{
		{key: "click", description: "Expand a row, open a turn diff, or revert and fork from a prompt"},
		{key: "alt+[/]", description: "Target previous or next visible transcript block"},
		{key: "ctrl+u/d, ctrl+↑↓", description: "Scroll transcript half a page or line by line"},
		{key: "alt+j/k, alt+pgup/dn", description: "Scroll the docked sidebar"},
		{key: "←→, 1-4, enter", description: "Choose an answer or approval option and confirm it"},
		{key: "n, p and ], [ in diff", description: "Move between files and hunks"},
		{key: "v, j/k, c in diff", description: "Select lines and add feedback"},
		{key: "e, P in diff", description: "Edit comments or publish a public PR review"},
		{key: "o in diff", description: "Open the selected diff file at the cursor line in $EDITOR"},
		{key: "d, r in diff", description: "Choose the source, roll back a turn"},
	}},
}

func (m Model) run(id keymap.ID, sc SlashCommand) (Model, tea.Cmd) {
	switch id {
	case keymap.AppQuit:
		m.Close()
		return m, tea.Quit
	case keymap.CommandsOpen:
		return m.openCommands()
	case keymap.HelpOpen:
		return m.openHelp()
	case keymap.Search:
		return m.openSearch(sc.Raw)
	case keymap.TranscriptFind:
		return m.openFind(sc.Raw)
	case keymap.Scratch:
		return m.scratchDraft(sc.Raw)
	case keymap.Snooze:
		switch sc.Raw {
		case "":
			return m.openSnooze(m.activeThreadID)
		case "reset":
			return m.snoozeUntilReset()
		}
		return m.changeInbox(m.activeThreadID, domain.CmdThreadSnoozeSet, sc.Raw)
	case keymap.Unsnooze:
		return m.changeInbox(m.activeThreadID, domain.CmdThreadSnoozeSet, "")
	case keymap.Quote:
		return m.openQuotes()
	case keymap.MessageCopy:
		return m.copyCommand(sc)
	case keymap.TranscriptCopy:
		return m.copyTranscript()
	case keymap.ThreadExport:
		return m.exportCommand(sc)
	case keymap.ThreadImport:
		return m.importCommand(sc)
	case keymap.PRsOpen:
		return m.openPRs()
	case keymap.IssuesOpen:
		return m.openIssues()
	case keymap.SchedulesOpen:
		return m.openSchedules()
	case keymap.ToolApprovalsOpen:
		return m.openToolApprovals()
	case keymap.ThreadNew:
		return m.newThread(sc.Raw)
	case keymap.ThreadWorktree:
		switch args := strings.Fields(sc.Raw); len(args) {
		case 0:
			return m.openWorktree()
		case 1:
			return m.useWorktree(args[0], "")
		case 2:
			return m.useWorktree(args[0], args[1])
		default:
			return m, m.setToast(toastError, "Usage: /worktree [branch] [base]")
		}
	case keymap.DraftWorktree:
		return m.toggleDraftWorktree()
	case keymap.ThreadsOpen:
		switch {
		case sc.Name == "search":
			return m.openSearch(sc.Raw)
		case sc.Raw != "":
			return m.openSwitcher(threadsTab, sc.Raw)
		default:
			return m.openOpen()
		}
	case keymap.ThreadNext:
		return m.cycleThread(1)
	case keymap.ThreadPrev:
		return m.cycleThread(-1)
	case keymap.ThreadRecent:
		return m.selectRecentThread()
	case keymap.NavBack:
		return m.navigateHistory(-1)
	case keymap.NavForward:
		return m.navigateHistory(1)
	case keymap.ThreadWaiting:
		return m.selectNextWaitingThread()
	case keymap.OpenProject:
		return m.openOpen()
	case keymap.ProjectAdd:
		return m.handleProjectCommand(sc)
	case keymap.ProjectInit:
		return m.handleInitCommand(sc)
	case keymap.ThreadUndo:
		return m.undoThreadChange()
	case keymap.ModeToggle:
		if sc.Name == "plan" {
			if key, _, ok := m.readyPlan(); ok && m.hiddenPlans[key] {
				return m.hidePlan(key, false), nil
			}
		}
		return m.togglePlanMode()
	case keymap.EffortOpen:
		return m.setEffort(sc.Args)
	case keymap.EffortCycle:
		return m.cycleEffort()
	case keymap.ScrollPageUp:
		m.timeline = m.timeline.PageUp()
		return m, nil
	case keymap.ScrollPageDown:
		m.timeline = m.timeline.PageDown()
		return m, nil
	case keymap.ScrollHalfUp:
		m.timeline = m.timeline.HalfPageUp()
		return m, nil
	case keymap.ScrollHalfDown:
		m.timeline = m.timeline.HalfPageDown()
		return m, nil
	case keymap.ScrollLineUp:
		m.timeline = m.timeline.LineUp(1)
		return m, nil
	case keymap.ScrollLineDown:
		m.timeline = m.timeline.LineDown(1)
		return m, nil
	case keymap.ScrollTop:
		m.timeline = m.timeline.Top()
		return m, nil
	case keymap.ScrollBottom:
		m.timeline = m.timeline.Bottom()
		return m, nil
	case keymap.SpeedSet:
		return m.setFastMode(sc.Args)
	case keymap.PermissionsOpen:
		return m.setPermissionMode(sc.Args)
	case keymap.ModeSet:
		return m.setMode(sc.Args)
	case keymap.ModelsOpen:
		if len(sc.Args) == 0 {
			return m.openModels()
		}
		return m.selectProviderModel("", sc.Args[0])
	case keymap.ProvidersOpen:
		return m.setProvider(sc.Args)
	case keymap.ConnectOpen:
		return m.openConnect()
	case keymap.MCPOpen:
		return m.openMCP()
	case keymap.LoginOpen:
		return m.openLogin(sc.Raw)
	case keymap.DoctorOpen:
		return m.openDoctor()
	case keymap.TriageOpen:
		return m.startTriage()
	case keymap.ModelsRefresh:
		m.discoveringModels = true
		m.bumpDomain(domainProviders)
		return m, tea.Batch(m.loadProvidersCmd(), m.discoverModelsCmd(), m.setToast(toastInfo, "Refreshing live provider models..."))
	case keymap.StateRefresh:
		m.discoveringModels = true
		m.bumpDomain(domainProviders)
		var customCmd tea.Cmd
		m, customCmd = m.refreshCustomCommands()
		cmds := []tea.Cmd{m.loadSnapshotCmd(), m.loadProvidersCmd(), m.loadFavoritesCmd(), m.discoverModelsCmd(), customCmd}
		if m.connectionDegraded() && m.connState != ConnectionIncompatible {
			var reconnectCmd tea.Cmd
			m, reconnectCmd = m.reconnectNow()
			cmds = append(cmds, reconnectCmd)
		}
		return m, tea.Batch(cmds...)
	case keymap.Reconnect:
		return m.reconnectNow()
	case keymap.ThreadRename:
		if m.activeThreadID == "" || m.activeProj == nil {
			return m, m.setToast(toastError, "No active thread to rename")
		}
		if sc.Raw != "" {
			return m, m.renameThreadCmd(m.activeThreadID, sc.Raw)
		}
		return m.openRename(m.activeThreadID)
	case keymap.ThreadRetitle:
		if m.activeThreadID == "" {
			return m, m.setToast(toastError, "No active thread to retitle")
		}
		threadID := m.activeThreadID
		return m, tea.Batch(m.setToast(toastInfo, "Generating a title..."), m.mutateCmd("Generated a new title", func(ctx context.Context, b Backend) (domain.ThreadProjection, error) {
			return b.RegenerateThreadTitle(ctx, threadID)
		}))
	case keymap.ThreadTags:
		if m.activeThreadID == "" {
			return m, m.setToast(toastError, "No active thread to tag")
		}
		if sc.Raw != "" {
			tags, err := parseTagInput(sc.Raw)
			if err != nil {
				return m, m.setToast(toastError, formatError(err))
			}
			return m, m.updateThreadTagsCmd(m.activeThreadID, tags)
		}
		return m.openEditTags(m.activeThreadID)
	case keymap.ThreadPin:
		return m.toggleThreadFlag(flagPinned, m.activeThreadID)
	case keymap.ThreadSettle:
		return m.toggleThreadFlag(flagSettled, m.activeThreadID)
	case keymap.ThreadAutoSettle:
		return m.toggleThreadFlag(flagAutoSettleDisabled, m.activeThreadID)
	case keymap.ThreadRestartSession:
		if m.activeThreadID == "" {
			return m, m.setToast(toastError, "No active thread to restart")
		}
		return m, m.dispatchCmd("Restarted the agent session", choices.RestartSession(m.activeThreadID))
	case keymap.ThreadGoal:
		return m.handleGoalCommand(sc)
	case keymap.ThreadAddDir:
		return m.handleAddDirCommand(sc)
	case keymap.ThreadDirs:
		return m.handleDirsCommand(sc.Raw)
	case keymap.ThreadArchive:
		return m.toggleThreadFlag(flagArchived, m.activeThreadID)
	case keymap.ThreadDelete:
		if m.activeThreadID == "" {
			return m, m.setToast(toastError, "No active thread to delete")
		}
		return m.openDeleteThread(m.activeThreadID)
	case keymap.ThreadFork:
		if m.activeThreadID == "" {
			return m, m.setToast(toastError, "No active thread to fork")
		}
		return m, m.forkThreadCmd(ForkThreadInput{
			SourceThreadID: m.activeThreadID,
			SourcePoint:    domain.ThreadForkSourcePoint{Type: "latest_stable"},
			Title:          sc.Raw,
		}, "")
	case keymap.ThreadSideChat:
		return m.openSideChat(sc)
	case keymap.ThreadMergeBack:
		if m.activeThreadID == "" {
			return m, m.setToast(toastError, "No active thread to merge back")
		}
		forkID, origin := m.activeThreadID, m.origin()
		return m, m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
			parent, err := b.MergeBackThread(ctx, forkID)
			return threadMergedMsg{parent: parent, origin: origin, err: err}
		})
	case keymap.DiffOpen:
		if m.activeThreadID == "" {
			return m, m.setToast(toastError, "No active thread for diff")
		}
		if len(sc.Args) > 0 {
			cp, err := m.resolveCheckpointArg(sc.Args[0])
			if err != nil {
				return m, m.setToast(toastError, formatError(err))
			}
			return m.showDiff(diffSource{kind: diffTurn, checkpoint: cp.ID})
		}
		if m.diff != nil {
			return m.closeDiff(), nil
		}
		return m.showDiff(m.defaultDiffSource())
	case keymap.CheckpointsOpen:
		return m.openCheckpoints()
	case keymap.Rollback:
		if m.activeThreadID == "" || m.activeProj == nil || len(m.activeProj.Checkpoints) == 0 {
			return m, m.setToast(toastError, "No checkpoints available to roll back")
		}
		if len(sc.Args) > 0 {
			cp, err := m.resolveCheckpointArg(sc.Args[0])
			if err != nil {
				return m, m.setToast(toastError, formatError(err))
			}
			return m.openRollback(cp)
		}
		turns := keptRuns(m.activeProj)
		if len(turns) == 0 {
			return m, m.setToast(toastError, "No turns to revert")
		}
		return m.revertTurn(turns[len(turns)-1].Ordinal)
	case keymap.Redo:
		return m.openRedo()
	case keymap.TranscriptExpand:
		m.timeline = m.timeline.ToggleAll()
		return m, nil
	case keymap.TranscriptVisibility:
		return m.setToolCallVisibility(sc)
	case keymap.TranscriptToggleBlock:
		m.timeline = m.timeline.ToggleFocused()
		return m, nil
	case keymap.TranscriptInspectBlock:
		return m.inspectFocusedBlock()
	case keymap.TranscriptPrevBlock:
		m.timeline = m.timeline.FocusExpandable(-1)
		return m, nil
	case keymap.TranscriptNextBlock:
		m.timeline = m.timeline.FocusExpandable(1)
		return m, nil
	case keymap.TranscriptPrevTurn:
		m.timeline = m.timeline.StepTurn(-1)
		return m, nil
	case keymap.TranscriptNextTurn:
		m.timeline = m.timeline.StepTurn(1)
		return m, nil
	case keymap.SidebarToggle:
		m = m.toggleSidebar()
		if dir := m.activeWorkspaceDir(); m.sidebarVisible() && dir != "" {
			return m, m.loadGitStatusCmd(dir)
		}
		return m, nil
	case keymap.SidebarScrollUp:
		return m.scrollSidebar(-sidebarWheelLines), nil
	case keymap.SidebarScrollDown:
		return m.scrollSidebar(sidebarWheelLines), nil
	case keymap.ThemeSet:
		return m.setTheme(sc.Args)
	case keymap.SubagentsOpen:
		return m.openSubagents()
	case keymap.StatusOpen:
		return m.openStatus()
	case keymap.RulesOpen:
		return m.openRules()
	case keymap.UsageOpen:
		return m.openUsage()
	case keymap.ErrorsOpen:
		return m.openErrorLog(), nil
	case keymap.RecoverOpen:
		return m.openRecoveryQueue()
	case keymap.WorkflowsOpen:
		return m.showWorkflows(sc.Args)
	case keymap.ShellOpen:
		return m.handleShellCommand(sc.Args)
	case keymap.ScriptRun:
		return m.handleRunCommand(sc.Raw)
	case keymap.EditorOpen:
		return m.openEditor(sc.Raw)
	case keymap.ComposerEditor:
		var deleteCmd tea.Cmd
		if sc.Name != "" {
			prevPaths := m.composer.TempSecretPaths()
			m = m.withComposer(m.composer.Restore(sc.draft.WithEditedText(sc.Raw)))
			deleteCmd = m.deleteTempSecretsCmd(removedTempSecretPaths(prevPaths, m.composer.TempSecretPaths()))
		}
		m, openCmd := m.openComposerEditor()
		return m, tea.Batch(deleteCmd, openCmd)
	case keymap.ExecCommand:
		return m.runExecCommand(sc.Raw)
	case keymap.RunStop:
		if m.activeThreadID == "" {
			return m, m.setToast(toastError, "No active thread")
		}
		reason := cmp.Or(sc.Raw, "Stopped by user")
		return m, m.interruptActiveRunCmd(reason)
	case keymap.RunCancelResume:
		if m.activeThreadID == "" {
			return m, m.setToast(toastError, "No active thread")
		}
		return m, m.dispatchActionCmd("Auto-resume cancelled", false, choices.CancelResume(m.activeThreadID))
	case keymap.RunSteer, keymap.RunQueue:
		if m.activeThreadID == "" {
			return m.rejectCommand(sc, "No active thread · open one with /threads")
		}
		if id == keymap.RunQueue {
			if sc.Raw == "" {
				return m.rejectCommand(sc, "Usage: /queue <message>")
			}
			return m.sendDraft(sc.draft, sc.Raw, domain.DispatchQueueAfterActive)
		}
		if sc.Raw == "" {
			return m.rejectCommand(sc, "Usage: /steer <instruction>")
		}
		if caps := m.activeCapabilities(); caps != nil && !caps.Turns.CanSteer() {
			return m.rejectCommand(sc, "Active provider does not support steering")
		}
		return m.sendDraft(sc.draft, sc.Raw, domain.DispatchSteerActive)
	case keymap.QueuePromote:
		return m.promoteOldestQueuedRun()
	case keymap.QueueEdit:
		return m.startEditLatestQueuedRun()
	case keymap.QueueCancel:
		return m.cancelLatestQueuedRun()
	case keymap.QueueResume:
		return m.resumeQueue()
	case keymap.QueueOpen:
		if len(m.queuedRuns()) == 0 {
			return m, m.setToast(toastInfo, "No queued prompts")
		}
		return m.openQueued()
	case keymap.RunRetry:
		if m.activeThreadID == "" {
			return m, m.setToast(toastError, "No active thread")
		}
		if m.activeProj == nil && m.threadLoadErr != "" {
			return m.retryActiveThread()
		}
		return m, m.dispatchCmd("Retrying the workspace preparation", domain.PreparedRunRetryCommand{
			BaseCommand: domain.NewBaseCommand(m.activeThreadID, domain.CmdPreparedRunRetry),
		})
	case keymap.InputStash:
		return m.toggleStash()
	case keymap.InputHistory:
		return m.openHistory(sc.Raw)
	case keymap.InputAttach:
		if strings.TrimSpace(sc.Raw) == "" {
			return m, m.setToast(toastError, "Usage: /attach <path>")
		}
		next, err := m.composer.AttachFile(sc.Raw)
		if err != nil {
			return m.rejectCommand(sc, formatError(err))
		}
		m = m.withComposer(next)
		toastCmd := m.setToast(toastSuccess, "Attached file")
		return m, toastCmd
	case keymap.InputPasteImage:
		return m, m.pasteClipboardImageCmd(nil, "")
	case keymap.InputPasteRaw:
		return m.undoRedactedSecretPaste()
	case keymap.InputNewline:
		return m.withComposer(m.composer.Newline()), nil
	case keymap.InputAlternate:
		draft := m.composer.Draft()
		if draft.Empty() || !m.activeRunInProgress() {
			return m, nil
		}
		if m, cmd, blocked := m.blockUnresolvedRedaction(draft); blocked {
			return m, cmd
		}
		if _, ok := ParseSlashCommand(draft.Value()); ok {
			return m.submitComposer()
		}
		mode := m.alternateFollowUpMode()
		m, persistCmd := m.recordPromptHistory(draft)
		m = m.withComposer(m.composer.Reset())
		m, sendCmd := m.dispatchUserMessage(draft, mode)
		return m, tea.Batch(persistCmd, sendCmd)
	case keymap.InputBackground:
		return m.submitBackgroundOrNext()
	}
	return m, nil
}

func (m Model) handleGoalCommand(sc SlashCommand) (Model, tea.Cmd) {
	if m.activeThreadID == "" {
		return m.rejectCommand(sc, "No active thread for /goal · open one with /threads")
	}
	trimmed := strings.TrimSpace(sc.Raw)
	if trimmed == "" {
		goal := m.activeGoal()
		if goal == nil {
			return m, m.setToast(toastInfo, "No goal set for this thread. Use /goal <criteria> to start one")
		}
		return m.openTextWithDomains("Thread Goal", dialog.Medium, domainThreadProj|domainThreads|domainTheme, Model.goalBody), nil
	}
	switch strings.ToLower(trimmed) {
	case "pause":
		return m, m.dispatchCmd("Goal paused", domain.ThreadGoalUpdateCommand{
			BaseCommand: domain.NewBaseCommand(m.activeThreadID, domain.CmdThreadGoalUpdate),
			Action:      domain.ThreadGoalActionPause,
		})
	case "resume":
		return m, m.dispatchCmd("Goal resumed", domain.ThreadGoalUpdateCommand{
			BaseCommand: domain.NewBaseCommand(m.activeThreadID, domain.CmdThreadGoalUpdate),
			Action:      domain.ThreadGoalActionResume,
		})
	case "clear":
		return m, m.dispatchCmd("Goal cleared", domain.ThreadGoalUpdateCommand{
			BaseCommand: domain.NewBaseCommand(m.activeThreadID, domain.CmdThreadGoalUpdate),
			Action:      domain.ThreadGoalActionClear,
		})
	default:
		return m, m.dispatchCmd("Goal started", domain.ThreadGoalUpdateCommand{
			BaseCommand: domain.NewBaseCommand(m.activeThreadID, domain.CmdThreadGoalUpdate),
			Action:      domain.ThreadGoalActionSet,
			Criteria:    trimmed,
		})
	}
}

func (m Model) activeGoal() *domain.ThreadGoal {
	if m.activeProj != nil {
		return m.activeProj.Thread.Goal
	}
	if shell, ok := m.findThread(m.activeThreadID); ok {
		return shell.Goal
	}
	return nil
}

func trimMatchingQuotes(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

func (m Model) handleAddDirCommand(sc SlashCommand) (Model, tea.Cmd) {
	if m.activeThreadID == "" && !m.draftMode {
		return m.rejectCommand(sc, "No active thread for /add-dir")
	}
	path := trimMatchingQuotes(sc.Raw)
	if path == "" {
		return m.rejectCommand(sc, "Usage: /add-dir <path>")
	}
	canon, err := orchestrator.NormalizeAdditionalDir(path, m.activeWorkspaceDir())
	if err != nil {
		return m.rejectCommand(sc, formatError(err))
	}
	current := m.activeAdditionalDirs()
	if slices.Contains(current, canon) {
		return m, m.setToast(toastInfo, "Directory already attached: "+canon)
	}
	updated := append(slices.Clone(current), canon)
	if m.draftMode {
		m.draft.AdditionalDirs = updated
		scan := m.syncWorkspaceRoot()
		m.bumpDomain(domainThreadProj)
		return m, tea.Batch(scan, m.setToast(toastSuccess, "Added directory: "+canon))
	}
	return m, m.dispatchCmd("Added directory: "+canon, domain.ThreadAdditionalDirsSetCommand{
		BaseCommand:    domain.NewBaseCommand(m.activeThreadID, domain.CmdThreadAdditionalDirsSet),
		AdditionalDirs: updated,
	})
}

func (m Model) handleDirsCommand(raw string) (Model, tea.Cmd) {
	if m.activeThreadID == "" && !m.draftMode {
		return m, m.setToast(toastError, "No active thread for /dirs")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		dirs := m.activeAdditionalDirs()
		if len(dirs) == 0 {
			return m, m.setToast(toastInfo, "No additional directories attached. Use /add-dir <path> to add one")
		}
		return m.openTextWithDomains("Attached Directories", dialog.Medium, domainThreadProj|domainThreads|domainTheme, Model.dirsBody), nil
	}
	fields := strings.Fields(trimmed)
	if !strings.EqualFold(fields[0], "remove") {
		return m, m.setToast(toastError, "Usage: /dirs [remove <path>]")
	}
	targetRaw := trimMatchingQuotes(strings.TrimSpace(trimmed[len(fields[0]):]))
	if targetRaw == "" {
		return m, m.setToast(toastError, "Usage: /dirs remove <path>")
	}
	current := m.activeAdditionalDirs()
	if len(current) == 0 {
		return m, m.setToast(toastInfo, "No additional directories attached")
	}
	targetCanon, err := orchestrator.NormalizeAdditionalDir(targetRaw, m.activeWorkspaceDir())
	if err != nil {
		base := m.activeWorkspaceDir()
		candidate := targetRaw
		if !filepath.IsAbs(candidate) && base != "" {
			candidate = filepath.Join(base, candidate)
		}
		targetCanon = filepath.Clean(candidate)
	}
	idx := slices.IndexFunc(current, func(dir string) bool {
		return dir == targetRaw || dir == targetCanon
	})
	if idx < 0 {
		return m, m.setToast(toastError, "Directory is not attached: "+targetRaw)
	}
	removed := current[idx]
	updated := slices.Delete(slices.Clone(current), idx, idx+1)
	if m.draftMode {
		m.draft.AdditionalDirs = updated
		scan := m.syncWorkspaceRoot()
		m.bumpDomain(domainThreadProj)
		return m, tea.Batch(scan, m.setToast(toastSuccess, "Removed directory: "+removed))
	}
	return m, m.dispatchCmd("Removed directory: "+removed, domain.ThreadAdditionalDirsSetCommand{
		BaseCommand:    domain.NewBaseCommand(m.activeThreadID, domain.CmdThreadAdditionalDirsSet),
		AdditionalDirs: updated,
	})
}

func (m Model) dirsBody(width int) []string {
	var lines []string
	if wd := m.activeWorkspaceDir(); wd != "" {
		lines = append(lines, "Primary workspace:", "  "+wd, "")
	}
	dirs := m.activeAdditionalDirs()
	if len(dirs) == 0 {
		lines = append(lines, "No additional directories attached.")
		return lines
	}
	lines = append(lines, "Additional directories:")
	for _, dir := range dirs {
		lines = append(lines, "  "+dir)
	}
	lines = append(lines, "", "Use /dirs remove <path> to revoke access.")
	return lines
}

func (m Model) goalBody(width int) []string {
	goal := m.activeGoal()
	if goal == nil {
		return []string{ui.Fg(m.palette.Muted).Render("No goal set for this thread.")}
	}
	heading := ui.Fg(m.palette.Muted).Bold(true)
	text := ui.Fg(m.palette.Text)
	muted := ui.Fg(m.palette.Muted)
	lines := []string{
		goalStatusPill(m.palette, goal.Status) + "  " + muted.Render(fmt.Sprintf("%d/%d turns", goal.CompletedTurns, goal.EffectiveMaxTurns())),
		"",
		heading.Render("Criteria"),
	}
	lines = append(lines, styledLines(text, wrapPlain(goal.Criteria, width))...)
	if strings.TrimSpace(goal.Summary) != "" {
		lines = append(lines, "", heading.Render("Status"))
		lines = append(lines, styledLines(muted, wrapPlain(goal.Summary, width))...)
	}
	lines = append(lines, "", muted.Render("/goal pause · /goal resume · /goal clear"))
	return lines
}

func (m Model) setEffort(args []string) (Model, tea.Cmd) {
	if len(args) == 0 {
		return m.openEffort()
	}
	effort := "default"
	if raw := strings.ToLower(strings.TrimSpace(args[0])); raw != "" && raw != "default" {
		normalized, err := domain.NormalizeEffort(raw)
		if err != nil {
			return m, m.setToast(toastError, formatError(err))
		}
		effort = normalized
	}
	return m.updateModelOptions("Reasoning effort: "+effort, func(options map[string]any) {
		delete(options, "reasoningEffort")
		if effort == "default" {
			delete(options, "effort")
			return
		}
		options["effort"] = effort
	})
}

func (m Model) cycleEffort() (Model, tea.Cmd) {
	providerID, selection, _, _ := m.currentSelectionSnapshot()
	option, ok := m.reasoningOption(providerID, selection.Model)
	if !ok {
		return m, m.setToast(toastInfo, cmp.Or(selection.Model, "This model")+" has no reasoning effort setting")
	}
	current, ok := lookupOptionString(selection.Options, option)
	if !ok {
		current = defaultChoiceID(option.Choices)
	}
	at := slices.IndexFunc(option.Choices, func(choice provider.ModelOptionChoice) bool {
		return strings.EqualFold(choice.ID, current)
	})
	next := option.Choices[(at+1)%len(option.Choices)].ID
	return m.updateModelOptions("Reasoning effort: "+next, func(options map[string]any) {
		delete(options, "effort")
		delete(options, "reasoningEffort")
		options[option.ID] = next
	})
}

func (m Model) reasoningOption(providerID domain.ProviderInstanceID, modelID string) (provider.ModelOptionDescriptor, bool) {
	model, ok := m.catalogModel(providerID, modelID)
	if !ok {
		return provider.ModelOptionDescriptor{}, false
	}
	if i := slices.IndexFunc(model.Options, func(o provider.ModelOptionDescriptor) bool {
		return isReasoningOption(o) && o.Kind == provider.ModelOptionSelect && len(o.Choices) > 0
	}); i >= 0 {
		return model.Options[i], true
	}
	return provider.ModelOptionDescriptor{}, false
}

func (m Model) setFastMode(args []string) (Model, tea.Cmd) {
	if len(args) == 0 {
		return m.openSpeed()
	}
	var fast bool
	switch arg := strings.ToLower(args[0]); arg {
	case "on", "true", "1", "fast":
		fast = true
	case "off", "false", "0", "standard":
		fast = false
	default:
		return m, m.setToast(toastError, fmt.Sprintf("Unknown speed %q (use on or off)", arg))
	}
	return m.updateModelOptions("Fast mode: "+yesNo(fast), func(options map[string]any) {
		delete(options, "serviceTier")
		options["fastMode"] = fast
	})
}

func (m Model) updateModelOptions(notice string, change func(map[string]any)) (Model, tea.Cmd) {
	_, selection, _, _ := m.currentSelectionSnapshot()
	options := make(map[string]any, len(selection.Options)+1)
	maps.Copy(options, selection.Options)
	change(options)
	selection.Options = options
	if m.draftMode || m.activeProj == nil {
		m.draft.pendingProbe = false
		m.draft.Options = options
		m.bumpDomain(domainThreadProj)

		m.recalculateLayout()
		return m, m.setToast(toastSuccess, notice)
	}

	return m, m.dispatchActionCmd(notice, true, choices.SelectModel(m.activeThreadID, selection))
}

func (m Model) setPermissionMode(args []string) (Model, tea.Cmd) {
	if len(args) == 0 {
		return m.openPermissions()
	}
	arg := strings.TrimSpace(args[0])
	mode, err := domain.ParseRuntimeMode(arg)
	if err != nil {
		return m, m.setToast(toastError, fmt.Sprintf("Unknown permission mode %q (use %s)", arg, domain.ValidRuntimeModesDescription()))
	}
	return m.setPermissions(mode)
}

func (m Model) setMode(args []string) (Model, tea.Cmd) {
	if len(args) == 0 {
		return m.openMode()
	}
	arg := strings.TrimSpace(args[0])
	if interaction, err := domain.ParseInteractionMode(arg); err == nil {
		return m.setInteraction(interaction)
	}
	mode, err := domain.ParseRuntimeMode(arg)
	if err != nil {
		return m, m.setToast(toastError, fmt.Sprintf("Unknown mode %q (use %s, %s)", arg, domain.ValidRuntimeModesDescription(), domain.ValidInteractionModesDescription()))
	}
	return m.setPermissions(mode)
}

func (m Model) setInteraction(mode domain.InteractionMode) (Model, tea.Cmd) {
	if caps := m.activeCapabilities(); caps != nil && !caps.SupportsInteractionMode(mode) {
		return m, m.setToast(toastError, fmt.Sprintf("Provider does not support interaction mode %q", mode))
	}
	if m.draftMode || m.activeThreadID == "" {
		m.draft.InteractionMode = mode
		m.bumpDomain(domainThreadProj)
		m.recalculateLayout()
		return m, nil
	}
	return m, m.dispatchActionCmd("", true, choices.InteractionMode(m.activeThreadID, mode))
}

func (m Model) handleProjectCommand(sc SlashCommand) (Model, tea.Cmd) {
	if len(sc.Args) == 0 {
		return m.openAddProject()
	}
	if strings.EqualFold(sc.Args[0], "relocate") {
		projectID := m.activeProjectID()
		if projectID == "" {
			return m, m.setToast(toastError, "No active project to relocate")
		}
		target := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(sc.Raw), sc.Args[0]))
		if target == "" {
			return m.openRelocateProject(projectID)
		}
		return m, m.relocateProjectToPathCmd(projectID, target)
	}
	target := strings.TrimSpace(sc.Raw)
	if strings.EqualFold(sc.Args[0], "add") {
		target = strings.TrimSpace(strings.TrimPrefix(target, sc.Args[0]))
		if target == "" {
			cwd, err := os.Getwd()
			if err != nil {
				return m, m.setToast(toastError, formatErrorWithContext("Could not determine current directory", err))
			}
			target = cwd
		}
	}
	return m, m.addProjectCmd(target)
}

func (m Model) setPermissions(mode domain.RuntimeMode) (Model, tea.Cmd) {
	if caps := m.activeCapabilities(); caps != nil && !caps.SupportsRuntimeMode(mode) {
		return m, m.setToast(toastError, fmt.Sprintf("Provider does not support runtime mode %q", mode))
	}
	if m.draftMode || m.activeThreadID == "" || m.activeProj == nil {
		m.draft.RuntimeMode = mode
		m.bumpDomain(domainThreadProj)

		m.recalculateLayout()
		return m, nil
	}
	thread := m.activeProj.Thread

	if mode == thread.RuntimeMode {
		return m, nil
	}
	return m, m.dispatchActionCmd("", true, choices.RuntimeMode(m.activeThreadID, mode))
}

func (m Model) setProvider(args []string) (Model, tea.Cmd) {
	if len(args) == 0 {
		return m.openModels()
	}
	instance := domain.ProviderInstanceID(args[0])
	if len(m.providers) > 0 && m.findProvider(instance) == nil {
		available := make([]string, len(m.providers))
		for i, p := range m.providers {
			available[i] = string(p.InstanceID)
		}
		return m, m.setToast(toastError, fmt.Sprintf("Unknown provider %q (available: %s)", instance, strings.Join(available, ", ")))
	}
	modelID := ""
	if len(args) > 1 {
		modelID = args[1]
	}
	return m.selectProviderModel(instance, modelID)
}

func (m Model) setTheme(args []string) (Model, tea.Cmd) {
	if len(args) == 0 {
		return m.openTheme()
	}
	if len(args) > 1 {
		return m, m.setToast(toastError, "Usage: /theme [auto|dark|light]")
	}
	mode := strings.ToLower(strings.TrimSpace(args[0]))
	if !config.ValidTheme(mode) {
		return m, m.setToast(toastError, fmt.Sprintf("Unknown theme %q (use auto, dark, or light)", args[0]))
	}
	return m.applyThemeMode(mode)
}

func (m Model) applyThemeMode(mode string) (Model, tea.Cmd) {
	m.themeMode = mode
	m.defaultConfig.Defaults.Theme = mode
	m = m.setPalette(paletteForTheme(mode, m.terminalDark))
	m.bumpDomain(domainTheme)
	cmds := []tea.Cmd{m.setToast(toastSuccess, "Theme: "+mode)}
	if mode == config.ThemeAuto {
		cmds = append(cmds, tea.RequestBackgroundColor)
	}
	if m.backend != nil {
		cmds = append(cmds, m.saveThemeCmd(mode))
	}
	return m, tea.Batch(cmds...)
}

func (m Model) openTheme() (Model, tea.Cmd) {
	return m.openList("Theme", dialog.Medium, listSource{domains: domainTheme, items: Model.themeItems})
}

func (m Model) themeItems() []dialog.Item[intent] {
	themes := []struct {
		mode, title, description string
	}{
		{config.ThemeAuto, "auto", "Match terminal background"},
		{config.ThemeDark, "dark", "Dark canvas"},
		{config.ThemeLight, "light", "Light canvas"},
	}
	items := make([]dialog.Item[intent], len(themes))
	for i, entry := range themes {
		items[i] = dialog.Item[intent]{
			Key:         entry.mode,
			Title:       entry.title,
			Description: entry.description,
			Current:     m.themeMode == entry.mode,
			Intent:      func(m Model) (Model, tea.Cmd) { return m.applyThemeMode(entry.mode) },
		}
	}
	return items
}

var toolCallVisibilityOrder = []string{
	config.ToolCallVisibilityShowAll,
	config.ToolCallVisibilityHideSuccessful,
	config.ToolCallVisibilityHideAll,
	config.ToolCallVisibilityZen,
}

func nextToolCallVisibility(current string) string {
	for i, mode := range toolCallVisibilityOrder {
		if mode == current {
			return toolCallVisibilityOrder[(i+1)%len(toolCallVisibilityOrder)]
		}
	}
	return config.ToolCallVisibilityHideSuccessful
}

func (m Model) setToolCallVisibility(sc SlashCommand) (Model, tea.Cmd) {
	if len(sc.Args) > 1 {
		return m, m.setToast(toastError, "Usage: /visibility [show_all|hide_successful|hide_all|zen]")
	}
	if len(sc.Args) == 1 {
		mode := strings.ToLower(strings.TrimSpace(sc.Args[0]))
		if !config.ValidToolCallVisibility(mode) {
			return m, m.setToast(toastError, fmt.Sprintf("Unknown visibility %q (use show_all, hide_successful, hide_all, or zen)", sc.Args[0]))
		}
		return m.applyToolCallVisibility(mode)
	}
	if sc.Name == "zen" {
		if m.toolCallVisibility == config.ToolCallVisibilityZen {
			target := config.ToolCallVisibilityShowAll
			if config.ValidToolCallVisibility(m.previousToolCallVisibility) && m.previousToolCallVisibility != config.ToolCallVisibilityZen {
				target = m.previousToolCallVisibility
			}
			return m.applyToolCallVisibility(target)
		}
		return m.applyToolCallVisibility(config.ToolCallVisibilityZen)
	}
	return m.applyToolCallVisibility(nextToolCallVisibility(m.toolCallVisibility))
}

func (m Model) applyToolCallVisibility(mode string) (Model, tea.Cmd) {
	if mode == config.ToolCallVisibilityZen && m.toolCallVisibility != config.ToolCallVisibilityZen && config.ValidToolCallVisibility(m.toolCallVisibility) {
		m.previousToolCallVisibility = m.toolCallVisibility
	}
	m.toolCallVisibility = mode
	m.defaultConfig.TUI.ToolCallVisibility = mode
	m = m.syncTranscript()
	cmds := []tea.Cmd{m.setToast(toastSuccess, "Tool visibility: "+toolCallVisibilityLabel(mode))}
	if m.backend != nil {
		cmds = append(cmds, m.saveToolCallVisibilityCmd(mode))
	}
	return m, tea.Batch(cmds...)
}
