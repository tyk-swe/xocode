package tui

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

type intent func(Model) (Model, tea.Cmd)

const helpKeyColumn = 24

func (m Model) enabled(id keymap.ID) bool {
	switch id {
	case keymap.ThreadRename, keymap.ThreadPin, keymap.ThreadSettle, keymap.ThreadFork,
		keymap.RunStop, keymap.DiffThread, keymap.DiffToggle, keymap.DiffMaximize:
		return m.activeThreadID != ""
	case keymap.Rollback:
		return m.activeProj != nil && len(m.activeProj.Checkpoints) > 0
	case keymap.QueuePromote, keymap.QueueEdit, keymap.QueueCancel:
		return len(m.queuedRuns()) > 0
	case keymap.RequestFocus:
		return m.timeline.PendingRequest() != nil
	case keymap.InputAlternate:
		return m.activeRunInProgress()
	case keymap.DraftWorktree:
		return m.draftMode
	case keymap.InboxUndo:
		return m.lastSidebarUndo != nil && time.Now().Before(m.lastSidebarUndo.expiresAt) &&
			(m.focus != FocusComposer || strings.TrimSpace(m.composer.Value()) == "")
	default:
		return true
	}
}

func (m Model) binding(scope keymap.Scope, key string) (keymap.ID, bool) {
	command, ok := keymap.ForKey(scope, key)
	movesCursor := (key == "home" || key == "end") && m.composer.Value() != ""
	if !ok || !m.enabled(command.ID) || movesCursor || key == "?" && !m.canOpenHelpWithQuestionMark() {
		return "", false
	}
	return command.ID, true
}

func (m Model) executeSlashCommand(sc SlashCommand) (Model, tea.Cmd) {
	if sc.Name == "" {
		return m.run(keymap.HelpOpen, sc)
	}
	command, ok := keymap.ForSlash(sc.Name)
	if !ok {
		return m, m.setToast(toastError, fmt.Sprintf("Unknown command /%s (type /help)", sc.Name))
	}
	return m.run(command.ID, sc)
}

func (m Model) openCommands() (Model, tea.Cmd) {
	var items []dialog.Item[intent]
	for _, command := range keymap.Commands() {
		if command.Hidden || !m.enabled(command.ID) {
			continue
		}
		hint := cmp.Or(command.Shortcut(), command.Usage())
		items = append(items, dialog.Item[intent]{
			Category:  command.Category,
			Title:     command.Title,
			Hint:      hint,
			Suggested: command.Suggested,
			Intent: func(m Model) (Model, tea.Cmd) {
				return m.run(command.ID, SlashCommand{})
			},
		})
	}
	items = append(items, m.threadItems()...)
	items = append(items, m.providerItems()...)
	items = append(items, m.checkpointItems()...)
	commands, cmd := dialog.NewSelect(m.theme.Palette, "Commands", dialog.Medium, items)
	return m.pushDialog(commands), cmd
}

func (m Model) threadItems() []dialog.Item[intent] {
	var items []dialog.Item[intent]
	for _, th := range m.threads {
		if !domain.IsListedThreadLineage(th.Lineage) {
			continue
		}
		title := th.Title
		if title == "" {
			title = string(th.ID)
		}
		description := fmt.Sprintf("%s · %s", th.ProviderInstanceID, th.Status)
		if th.Branch != "" {
			description += " · ⎇ " + th.Branch
		}
		items = append(items, dialog.Item[intent]{
			Category:    "Threads",
			Title:       title,
			Description: description,
			Current:     th.ID == m.activeThreadID,
			Intent: func(m Model) (Model, tea.Cmd) {
				return m.selectThread(th.ID)
			},
		})
	}
	return items
}

func (m Model) providerItems() []dialog.Item[intent] {
	currentProvider, selection, _, _ := m.currentSelectionSnapshot()
	var items []dialog.Item[intent]
	for _, prov := range m.providers {
		description := prov.DisplayName
		if !prov.Available {
			description = strings.TrimSpace(description + " (off)")
		}
		items = append(items, dialog.Item[intent]{
			Category:    "Providers",
			Title:       fmt.Sprintf("Switch Provider: %s", prov.InstanceID),
			Description: description,
			Current:     prov.InstanceID == currentProvider,
			Intent: func(m Model) (Model, tea.Cmd) {
				return m.applyProviderAndModelSelection(prov.InstanceID, prov.DefaultModel, false)
			},
		})
		for _, model := range prov.Models {
			if model.IsLegacy {
				continue
			}
			label := model.DisplayName
			if label == "" {
				label = model.ID
			}
			items = append(items, dialog.Item[intent]{
				Category:    "Models",
				Title:       fmt.Sprintf("Model: %s", model.ID),
				Description: fmt.Sprintf("%s · %s", prov.InstanceID, label),
				Current:     prov.InstanceID == currentProvider && model.ID == selection.Model,
				Intent: func(m Model) (Model, tea.Cmd) {
					return m.applyProviderAndModelSelection(prov.InstanceID, model.ID, true)
				},
			})
		}
	}
	return items
}

func (m Model) checkpointItems() []dialog.Item[intent] {
	if m.activeProj == nil {
		return nil
	}
	items := make([]dialog.Item[intent], 0, len(m.activeProj.Checkpoints))
	for _, cp := range m.activeProj.Checkpoints {
		items = append(items, dialog.Item[intent]{
			Category:    "Checkpoints",
			Title:       fmt.Sprintf("Checkpoint #%d (%s)", cp.OrdinalWithinScope, cp.CommitSHA[:min(len(cp.CommitSHA), 7)]),
			Description: string(cp.Ref),
			Intent: func(m Model) (Model, tea.Cmd) {
				return m.showCheckpointDiff(cp.ID)
			},
		})
	}
	return items
}

func (m Model) showCheckpointDiff(id domain.CheckpointID) (Model, tea.Cmd) {
	if m.activeThreadID == "" {
		return m, nil
	}
	m.openContext(inspectorTabDiff)
	m.inspector.SetDiffSource(diffSourceTurn)
	m.inspector.SelectCheckpointByID(id)
	m.inspector.SetDiffLoading(true)
	m.recalculateLayout()
	return m, m.loadCheckpointDiffCmd(m.activeThreadID, id)
}

func (m Model) openHelp() (Model, tea.Cmd) {
	return m.pushDialog(dialog.NewText[intent](m.theme.Palette, "Help", dialog.Large, helpBody(m.theme.Palette))), nil
}

func helpBody(palette ui.Palette) func(width int) []string {
	heading := lipgloss.NewStyle().Foreground(palette.Muted).Bold(true)
	keys := lipgloss.NewStyle().Foreground(palette.Text)
	description := lipgloss.NewStyle().Foreground(palette.Muted)
	return func(width int) []string {
		row := func(left, right string) string {
			left = fmt.Sprintf("%-*s ", helpKeyColumn, left)
			return keys.Render(ansi.Truncate(left, width, "…")) +
				description.Render(ansi.Truncate(right, max(width-lipgloss.Width(left), 0), "…"))
		}
		lines := []string{description.Render(ansi.Truncate("Press ctrl+p to search every command", width, "…"))}
		commands := keymap.Commands()
		for _, category := range []string{keymap.CategoryThread, keymap.CategoryPrompt, keymap.CategoryModel, keymap.CategoryView, keymap.CategoryApp} {
			lines = append(lines, "", heading.Render(category))
			for _, command := range commands {
				if command.Category != category {
					continue
				}
				keys := command.Keys[:min(len(command.Keys), 2)]
				if command.Leader != "" {
					keys = []string{keymap.LeaderKey + " " + command.Leader}
				}
				left, right := strings.Join(keys, ", "), command.Title
				switch {
				case left == "":
					left = command.Usage()
				case command.Slash != "":
					right += "  " + command.Usage()
				}
				if left != "" {
					lines = append(lines, row(left, right))
				}
			}
		}
		for _, section := range paneHelp {
			lines = append(lines, "", heading.Render(section.title))
			for _, binding := range section.rows {
				lines = append(lines, row(binding[0], binding[1]))
			}
		}
		return lines
	}
}

var paneHelp = []struct {
	title string
	rows  [][2]string
}{
	{title: "Inbox", rows: [][2]string{
		{"p, s, u", "Pin, settle, undo within 5s"},
		{"r, d, a, A", "Rename, delete, archive, show archived"},
		{"g, n, N, /", "Group by project, new, new with options, filter"},
	}},
	{title: "Transcript and context", rows: [][2]string{
		{"n, p, j, k, enter", "Select and toggle a work group or open a turn diff"},
		{"1, 2, 3 on a plan", "Implement, implement in a worktree, refine"},
		{"1 to 4 in context", "Changes, context, subagents, workflows"},
		{"s, [, ] in diff", "Switch the diff source"},
		{"z, r in diff", "Maximize, roll back from here"},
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

	case keymap.ThreadNew:
		if sc.Raw != "" {
			return m.openNewThreadModal(sc.Raw, false, "", "")
		}
		m.enterDraftMode()
		focus := m.setFocus(FocusComposer)
		if sc.Name == "" {
			return m, focus
		}
		return m, tea.Batch(focus, m.setToast(toastInfo, "New draft thread ready"))

	case keymap.ThreadNewModal:
		return m.openNewThreadModal(sc.Raw, false, "", "")

	case keymap.ThreadWorktree:
		if m.draftMode && sc.Name != "" && sc.Raw == "" {
			m.draft.UseWorktree = !m.draft.UseWorktree
			return m, m.setToast(toastInfo, fmt.Sprintf("Worktree: %s", yesNo(m.draft.UseWorktree)))
		}
		return m.openNewThreadModal("", true, sc.Raw, "")

	case keymap.DraftWorktree:
		return m.toggleDraftWorktree()

	case keymap.InboxToggle:
		return m.toggleInbox()

	case keymap.InboxGroup:
		if m.sidebar.ToggleGrouping() {
			return m, m.setToast(toastInfo, "Sidebar: Project tree view")
		}
		return m, m.setToast(toastInfo, "Sidebar: Inbox view")

	case keymap.InboxUndo:
		cmd, _ := m.tryUndoSidebarAction()
		return m, cmd

	case keymap.ModeToggle:
		return m.togglePlanMode()

	case keymap.EffortOpen:
		return m.setEffort(sc.Args)

	case keymap.EffortCycle:
		return m.cycleEffort()

	case keymap.ScrollPageUp:
		m.timeline.PageUp()
		return m, nil

	case keymap.ScrollPageDown:
		m.timeline.PageDown()
		return m, nil

	case keymap.ScrollTop:
		m.timeline.ScrollToTop()
		return m, nil

	case keymap.ScrollBottom:
		m.timeline.ScrollToBottom()
		return m, nil

	case keymap.SpeedSet:
		return m.setFastMode(sc.Args)

	case keymap.PermissionsOpen:
		return m.openModelPicker(pickerFocusPermissions)

	case keymap.ModeSet:
		return m.setMode(sc.Args)

	case keymap.ModelsOpen:
		if len(sc.Args) == 0 {
			return m.openModelPicker(pickerFocusModels)
		}
		return m.applyProviderAndModelSelection("", sc.Args[0], true)

	case keymap.ProvidersOpen:
		return m.setProvider(sc.Args)

	case keymap.ModelsRefresh:
		m.discoveringModels = true
		return m, tea.Batch(m.loadProvidersCmd(), m.discoverModelsCmd(), m.setToast(toastInfo, "Refreshing live provider models..."))

	case keymap.StateRefresh:
		m.discoveringModels = true
		return m, tea.Batch(m.loadSnapshotCmd(), m.loadProvidersCmd(), m.discoverModelsCmd())

	case keymap.ThreadRename:
		if m.activeThreadID == "" || m.activeProj == nil {
			return m, m.setToast(toastError, "No active thread to rename")
		}
		if sc.Raw != "" {
			return m, m.renameThreadCmd(m.activeThreadID, sc.Raw)
		}
		m.overlay = OverlayRenameThread
		return m, m.renameModal.Open(m.activeThreadID, m.activeProj.Thread.Title)

	case keymap.ThreadPin:
		shell := m.activeShell()
		if shell == nil {
			return m, m.setToast(toastError, "No active thread")
		}
		notice := "Pinned thread"
		if shell.Pinned {
			notice = "Unpinned thread"
		}
		return m, m.setThreadPinnedCmd(shell.ID, !shell.Pinned, notice)

	case keymap.ThreadSettle:
		shell := m.activeShell()
		if shell == nil {
			return m, m.setToast(toastError, "No active thread")
		}
		notice := "Settled thread"
		if shell.Settled {
			notice = "Reactivated thread"
		}
		return m, m.setThreadSettledCmd(shell.ID, !shell.Settled, notice)

	case keymap.ThreadFork:
		if m.activeThreadID == "" {
			return m, m.setToast(toastError, "No active thread to fork")
		}
		return m, m.forkThreadCmd(ForkThreadInput{
			SourceThreadID: m.activeThreadID,
			SourcePoint:    domain.ThreadForkSourcePoint{Type: "latest_stable"},
			Title:          sc.Raw,
		})

	case keymap.DiffToggle:
		return m.toggleDiffPanel()

	case keymap.DiffThread:
		if m.activeThreadID == "" {
			return m, m.setToast(toastError, "No active thread for diff")
		}
		if len(sc.Args) > 0 {
			if cp, ok := m.resolveCheckpointArg(sc.Args[0]); ok {
				return m.showCheckpointDiff(cp.ID)
			}
		}
		m.openContext(inspectorTabDiff)
		m.inspector.SetDiffSource(diffSourceTurn)
		m.recalculateLayout()
		m.inspector.SetDiffLoading(true)
		return m, m.loadThreadDiffCmd(m.activeThreadID)

	case keymap.DiffMaximize:
		m.openContext(inspectorTabDiff)
		m.diffMaximized = !m.diffMaximized
		m.inspector.SetMaximized(m.diffMaximized)
		m.recalculateLayout()
		return m, m.setFocus(FocusInspector)

	case keymap.Rollback:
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

	case keymap.TranscriptExpand:
		if m.timeline.ToggleExpandTools() {
			return m, m.setToast(toastInfo, "Expanded work groups and tool outputs")
		}
		return m, m.setToast(toastInfo, "Collapsed work groups and tool outputs")

	case keymap.ContextOpen:
		focus := m.openContext(inspectorTabDetails)
		if wd := m.activeWorkspaceDir(); wd != "" {
			return m, tea.Batch(focus, m.loadGitStatusCmd(wd))
		}
		return m, focus

	case keymap.SubagentsOpen:
		return m, m.openContext(inspectorTabSubagents)

	case keymap.WorkflowsOpen:
		return m.showWorkflows(sc.Args)

	case keymap.RunStop:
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

	case keymap.RunSteer:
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

	case keymap.RunQueue:
		if m.activeThreadID == "" {
			return m, m.setToast(toastError, "No active thread")
		}
		if sc.Raw == "" {
			return m, m.setToast(toastError, "Usage: /queue <message>")
		}
		return m.dispatchUserMessage(sc.Raw, domain.DispatchQueueAfterActive)

	case keymap.QueuePromote:
		return m.promoteOldestQueuedRun()

	case keymap.QueueEdit:
		return m.startEditLatestQueuedRun()

	case keymap.QueueCancel:
		return m.cancelLatestQueuedRun()

	case keymap.RequestFocus:
		if m.focus == FocusRuntimeRequest {
			return m, m.setFocus(FocusComposer)
		}
		return m, m.setFocus(FocusRuntimeRequest)

	case keymap.FocusNext:
		return m, m.cycleFocus(1)

	case keymap.FocusPrevious:
		return m, m.cycleFocus(-1)

	case keymap.InputStash:
		notice, _ := m.composer.StashOrRestore()
		m.recalculateLayout()
		return m, m.setToast(toastInfo, notice)

	case keymap.InputNewline:
		m.composer.InsertNewline()
		m.recalculateLayout()
		return m, nil

	case keymap.InputAlternate:
		text := strings.TrimSpace(m.composer.Value())
		if text == "" || !m.activeRunInProgress() {
			return m, nil
		}
		mode := m.alternateFollowUpMode()
		m.composer.RecordPrompt(text)
		m.composer.Reset()
		m.recalculateLayout()
		return m.dispatchUserMessage(text, mode)
	}
	return m, nil
}

func (m Model) setEffort(args []string) (Model, tea.Cmd) {
	if len(args) == 0 {
		return m.openModelPicker(pickerFocusEffort)
	}
	effort := strings.ToLower(strings.TrimSpace(args[0]))
	return m.updateModelOptions("Reasoning effort: "+effort, func(options map[string]any) {
		applyEffortSlashOption(options, effort)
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
	instance := m.findProvider(providerID)
	if instance == nil {
		return provider.ModelOptionDescriptor{}, false
	}
	for _, model := range instance.Models {
		if !modelMatchesExactly(model, modelID) {
			continue
		}
		for _, option := range model.Options {
			if isReasoningOption(option) && option.Kind == provider.ModelOptionSelect && len(option.Choices) > 0 {
				return option, true
			}
		}
	}
	return provider.ModelOptionDescriptor{}, false
}

func (m Model) setFastMode(args []string) (Model, tea.Cmd) {
	_, selection, _, _ := m.currentSelectionSnapshot()
	fast := !isFastModeEnabled(selection.Options)
	if len(args) > 0 {
		arg := strings.ToLower(args[0])
		fast = arg == "on" || arg == "true" || arg == "1" || arg == "fast"
	}
	return m.updateModelOptions("Fast mode: "+yesNo(fast), func(options map[string]any) {
		applyFastSlashOption(options, fast)
	})
}

func (m Model) updateModelOptions(notice string, change func(map[string]any)) (Model, tea.Cmd) {
	_, selection, _, _ := m.currentSelectionSnapshot()
	options := make(map[string]any, len(selection.Options)+1)
	maps.Copy(options, selection.Options)
	change(options)
	selection.Options = options
	if m.draftMode || m.activeProj == nil {
		m.draft.Options = options
		m.rememberSessionSelection(m.draft.ProviderID, m.draft.Model, options, m.draft.RuntimeMode)
		m.recalculateLayout()
		return m, m.setToast(toastSuccess, notice)
	}
	thread := m.activeProj.Thread
	m.rememberSessionSelection(thread.ProviderInstanceID, selection.Model, options, thread.RuntimeMode)
	return m, m.setModelSelectionCmd(m.activeThreadID, selection, notice)
}

func (m Model) setMode(args []string) (Model, tea.Cmd) {
	if len(args) == 0 {
		return m.openModelPicker(pickerFocusPermissions)
	}
	arg := strings.ToLower(args[0])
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
}

func (m Model) setProvider(args []string) (Model, tea.Cmd) {
	if len(args) == 0 {
		return m.openModelPicker(pickerFocusProviders)
	}
	instID := domain.ProviderInstanceID(args[0])
	if len(m.providers) > 0 && m.findProvider(instID) == nil {
		avail := make([]string, 0, len(m.providers))
		for _, p := range m.providers {
			avail = append(avail, string(p.InstanceID))
		}
		return m, m.setToast(toastError, fmt.Sprintf("Unknown provider %q (available: %s)", instID, strings.Join(avail, ", ")))
	}
	modelID := ""
	if len(args) > 1 {
		modelID = args[1]
	}
	return m.applyProviderAndModelSelection(instID, modelID, false)
}

func (m Model) showWorkflows(args []string) (Model, tea.Cmd) {
	m.openContext(inspectorTabWorkflows)
	m.recalculateLayout()
	if len(args) > 0 && strings.EqualFold(args[0], "resume") {
		var runID domain.WorkflowRunID
		if len(args) > 1 {
			runID = domain.WorkflowRunID(args[1])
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
}
