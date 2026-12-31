package tui

import (
	"cmp"
	"fmt"
	"image/color"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/tyk-swe/xocode/internal/app/choices"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/composer"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const statusReserve = 28

var placeholderExamples = []string{
	"Fix a TODO in the codebase",
	"What is the tech stack of this project?",
	"Fix broken tests",
}

type scanTickMsg struct{}

type queuedRun struct {
	id          domain.RunID
	text        string
	attachments []domain.ChatAttachment
	held        bool
	automatic   bool
}

func (m Model) placeholder() string {
	if m.activeThreadID != "" {
		return "Ask anything…"
	}
	return fmt.Sprintf("Ask anything… %q", placeholderExamples[m.drafts%len(placeholderExamples)])
}

func (m Model) composerMeta() composer.Meta {
	instance, selection, runtime, interaction := m.currentSelectionSnapshot()
	spec := domain.RuntimeModeInfoFor(runtime)
	meta := composer.Meta{
		Mode:           interactionLabel(interaction),
		Accent:         m.modeColor(interaction),
		Model:          cmp.Or(m.modelDisplayName(instance, selection.Model), "default"),
		Provider:       m.providerDisplayName(instance),
		Fast:           isFastModeEnabled(selection.Options),
		Permission:     spec.Label,
		Dangerous:      spec.Dangerous,
		AdditionalDirs: len(m.activeAdditionalDirs()),
	}
	if effort := extractEffortFromOptions(selection.Options); effort != "default" {
		meta.Effort = effort
	}
	if m.editingQueuedRunID != "" {
		meta.Notice = "editing queued prompt"
	} else if m.freshContext {
		meta.Notice = "New session · esc cancels"
	} else if m.composer.HasPendingRedaction() {
		meta.Notice = "redacting secret…"
	} else if m.composer.HasFailedRedaction() {
		meta.Notice = "secret redaction failed · alt+u paste raw"
	} else if m.composer.HasRedactedPills() {
		meta.Notice = "secret redacted · alt+u paste raw"
	} else if m.looserModePendingNextTurn() {
		meta.Notice = "looser mode next turn"
	} else if m.activeThreadID != "" || m.draft.Title != "" || m.needsProject() {
		if status, action := m.providerGuidance(); status != "" {
			meta.Notice = status + " · " + action
		}
	}
	return meta
}

func (m Model) looserModePendingNextTurn() bool {
	if m.draftMode || m.activeProj == nil {
		return false
	}
	activeID := m.activeRunID()
	if activeID == "" {
		return false
	}
	runIdx := slices.IndexFunc(m.activeProj.Runs, func(run domain.Run) bool {
		return run.ID == activeID
	})
	if runIdx < 0 {
		return false
	}
	run := m.activeProj.Runs[runIdx]
	if run.Status == domain.RunStatusWaiting {
		return false
	}
	var started *domain.StartedModes
	if run.ActiveAttemptID != nil {
		if attIdx := slices.IndexFunc(m.activeProj.Attempts, func(a domain.RunAttempt) bool {
			return a.ID == *run.ActiveAttemptID
		}); attIdx >= 0 {
			started = m.activeProj.Attempts[attIdx].StartedModes
		}
	}
	if started == nil {
		for _, a := range slices.Backward(m.activeProj.Attempts) {
			if a.RunID == run.ID && a.StartedModes != nil {
				started = a.StartedModes
				break
			}
		}
	}
	if started == nil {
		return false
	}
	return domain.LoosensPermissions(
		started.RuntimeMode, m.activeProj.Thread.RuntimeMode,
		started.InteractionMode, m.activeProj.Thread.InteractionMode,
	)
}

func (m Model) composerBox(width int) composer.Box {
	return m.composer.Box(width, m.height < compactHeight, m.composerMeta())
}

func (m Model) updateComposer(msg tea.Msg) (Model, tea.Cmd) {
	prevValue, prevPopup := m.composer.Value(), m.composer.PopupHeight(m.height)
	prevTempPaths := m.composer.TempSecretPaths()
	next, cmd := m.composer.Update(msg)
	m.composer = next
	if m.composer.Value() != prevValue || m.composer.PopupHeight(m.height) != prevPopup {
		m.recalculateLayout()
	}
	removed := removedTempSecretPaths(prevTempPaths, m.composer.TempSecretPaths())
	if len(removed) > 0 {
		return m, tea.Batch(cmd, m.deleteTempSecretsCmd(removed))
	}
	return m, cmd
}

func (m Model) withComposer(next composer.Model) Model {
	if next.Revision() != m.composer.Revision() && m.activeThreadID != "" {
		m = m.markThreadDraftDirty(m.activeThreadID)
	}
	m.composer = next
	m.recalculateLayout()
	return m
}

func (m Model) clickComposer(x, y int) (Model, tea.Cmd) {
	switch m.composerBox(m.composerRect.w).At(x-m.composerRect.x, y-m.composerRect.y) {
	case composer.TargetMode:
		return m.togglePlanMode()
	case composer.TargetModel:
		return m.openModels()
	case composer.TargetEffort:
		return m.openEffort()
	case composer.TargetSpeed:
		return m.openSpeed()
	case composer.TargetPermission:
		return m.openPermissions()
	default:
		return m, nil
	}
}

func (m Model) clickStatus(x int) (Model, tea.Cmd) {
	if left, _ := m.statusParts(m.statusRect.w); m.activeThreadID == "" && x-m.statusRect.x <= lipgloss.Width(left) {
		return m.toggleDraftWorktree()
	}
	return m, nil
}

func (m Model) clickPopup(y int) (Model, tea.Cmd) {
	next, command := m.composer.ClickPopup(y-m.popupRect.y, m.popupRect.h)
	m = m.withComposer(next)
	if sc, ok := ParseSlashCommand(command); ok {
		sc.draft = composer.Plain(command)
		return m.executeSlashCommand(sc)
	}
	return m, nil
}

func (m Model) statusLine(width int) string {
	left, hints := m.statusParts(width)
	return " " + alignLeftRight(left, hints, max(width-1, 0))
}

func (m Model) statusParts(width int) (string, string) {
	right := m.statusRight(true)
	left := m.statusLeft(width - 1)
	reserve := lipgloss.Width(left)
	keepAction := m.connectionDegraded() || m.prompt == nil && m.activeRunInProgress()
	if !keepAction {
		reserve = min(reserve, statusReserve, width/2)
	}
	if lipgloss.Width(strings.Join(right, "  "))+reserve+3 > width {
		right = m.statusRight(false)
	}
	for len(right) > 1 && lipgloss.Width(strings.Join(right, "  "))+reserve+3 > width {
		right = right[1:]
	}
	hints := strings.Join(right, "  ")
	if keepAction {
		if lipgloss.Width(hints)+reserve+3 > width {
			return left, ""
		}
		return left, hints
	}
	return m.statusLeft(max(width-lipgloss.Width(hints)-3, 0)), hints
}

func (m Model) statusLeft(room int) string {
	palette := m.palette
	muted := ui.Fg(palette.Muted)
	if badge := m.connectionBadge(); badge != "" {
		return ui.Truncate(badge, room)
	}
	switch {
	case m.prompt == nil && m.activeRunInProgress():
		scanner := palette.Scanner(m.scanFrame, m.modeColor(m.interactionMode())) + " "
		hint := m.stopHint(room - lipgloss.Width(scanner))
		if phase := m.preparationPhase(); phase != "" {
			hint = muted.Render(phase) + "  " + hint
		}
		return ui.Truncate(scanner+hint, room)
	case m.sidebarVisible():
		return ""
	case m.activeThreadID == "":
		return muted.Render(m.draftLocation(room))
	default:
		return muted.Render(truncateStart(m.location(), room))
	}
}

func (m Model) connectionBadge() string {
	palette := m.palette
	switch m.connState {
	case ConnectionReconnecting:
		return ui.Fg(palette.Warning).Render(ui.SpinnerFrame(m.scanFrame/2)+" Reconnecting…") + "  " + keyHint(palette, "/reconnect", "retry")
	case ConnectionDisconnected:
		return ui.Fg(palette.Error).Render("• Disconnected") + "  " + keyHint(palette, "/reconnect", "retry")
	case ConnectionIncompatible:
		return ui.Fg(palette.Error).Render("× Incompatible server protocol") + "  " + ui.Fg(palette.Muted).Render("restart matching server")
	default:
		return ""
	}
}

func (m Model) stopHint(room int) string {
	warning := ui.Fg(m.palette.Warning)
	switch unresponsive := m.stopUnresponsive(); {
	case unresponsive && m.chord == chordInterrupt:
		return warning.Render("esc again to force stop")
	case unresponsive:
		action := keyHint(m.palette, "esc", "force stop")
		full := action + "  " + warning.Render("provider not responding")
		if lipgloss.Width(full) > room {
			return action
		}
		return full
	case m.chord == chordInterrupt:
		return warning.Render("esc again to interrupt")
	default:
		return keyHint(m.palette, "esc", "interrupt")
	}
}

func (m Model) preparationPhase() string {
	if m.activeProj == nil {
		return ""
	}
	activeID := m.activeRunID()
	at := slices.IndexFunc(m.activeProj.Runs, func(run domain.Run) bool {
		return run.ID == activeID && run.Status == domain.RunStatusPreparing && run.WorkspacePreparation != nil
	})
	switch {
	case at < 0:
		return ""
	case m.activeProj.Runs[at].WorkspacePreparation.Phase == domain.PreparationPhaseWorktree:
		return "creating worktree"
	default:
		return "running setup scripts"
	}
}

func (m Model) statusRight(includeVisibilityShortcut bool) []string {
	palette := m.palette
	reg := m.registry()
	var hints []string
	switch usage := m.usageLine(); {
	case m.prompt == nil && m.activeRunInProgress() && !m.composer.Empty():
		hints = append(hints, m.followUpHint())
	case usage != "":
		hints = append(hints, ui.Fg(palette.Muted).Render(usage))
	case m.activeThreadID == "":
		if modeKey := reg.ShortcutFor(keymap.ModeToggle); modeKey != "" {
			hints = append(hints, keyHint(palette, modeKey, "mode"))
		}
	}
	if goal := m.activeGoal(); goal != nil && (goal.Status == domain.ThreadGoalActive || goal.Status == domain.ThreadGoalPaused) {
		hints = append(hints, goalPill(palette, goal))
	}
	if len(m.backgroundOps) > 0 {
		label := m.backgroundOps[len(m.backgroundOps)-1].title
		if len(m.backgroundOps) > 1 {
			label = fmt.Sprintf("%d operations running", len(m.backgroundOps))
		}
		hints = append(hints, ui.Fg(palette.Build).Render(ui.SpinnerFrame(m.scanFrame/2)+" "+oneLine(label)))
	}
	if len(m.recoveryQueue) > 0 {
		hints = append(hints, ui.Fg(palette.Error).Render(fmt.Sprintf("%d to recover /recover", len(m.recoveryQueue))))
	}
	if waiting := m.threadsAwaitingInput(); waiting > 0 {
		label := fmt.Sprintf("%d waiting", waiting)
		if waitingKey := cmp.Or(reg.ShortcutFor(keymap.ThreadWaiting), reg.ShortcutFor(keymap.ThreadsOpen)); waitingKey != "" {
			label += " " + waitingKey
		}
		hints = append(hints, ui.Fg(palette.Warning).Render(label))
	}
	shortcut := ""
	if includeVisibilityShortcut {
		shortcut = reg.ShortcutFor(keymap.TranscriptVisibility)
	}
	if badge := visibilityBadge(palette, m.toolCallVisibility, shortcut); badge != "" {
		hints = append(hints, badge)
	}
	if cmdKey := reg.ShortcutFor(keymap.CommandsOpen); cmdKey != "" {
		hints = append(hints, keyHint(palette, cmdKey, "commands"))
	}
	return hints
}

func keyHint(palette ui.Palette, key, label string) string {
	return ui.Fg(palette.Text).Render(key) + " " + ui.Fg(palette.Muted).Render(label)
}

func formatShortcutLabel(shortcut string) string {
	if shortcut == "enter" {
		return "↵"
	}
	if strings.HasSuffix(shortcut, " enter") {
		return strings.TrimSuffix(shortcut, "enter") + "↵"
	}
	return shortcut
}

func (m Model) followUpHint() string {
	steersLive, restarts := true, false
	if caps := m.activeCapabilities(); caps != nil {
		steersLive = caps.Turns.SupportsActiveSteering
		restarts = !steersLive && caps.Turns.SteersByRestart()
	}
	verb, other := "queue", "steer"
	if restarts {
		other = "interrupt and send"
	}
	if m.defaultFollowUpMode() == domain.DispatchSteerActive {
		verb, other = other, verb
	}
	sendLabel := "↵"
	if m.sendShortcut() == config.SendShortcutCtrlEnter {
		sendLabel = "ctrl+↵"
	}
	hint := keyHint(m.palette, sendLabel, verb)
	if alt := m.registry().ShortcutFor(keymap.InputAlternate); alt != "" && (steersLive || restarts) {
		hint += "  " + keyHint(m.palette, formatShortcutLabel(alt), other)
	}
	return hint
}

func (m Model) usageLine() string {
	summary := m.usageSummary()
	var parts []string
	if summary.tokens > 0 {
		tokens := strings.ToUpper(formatCompactNumber(summary.tokens))
		if summary.percent != nil {
			tokens += fmt.Sprintf(" (%d%%)", *summary.percent)
		}
		parts = append(parts, tokens)
	}
	if summary.cost != nil {
		parts = append(parts, fmt.Sprintf("$%.2f", *summary.cost))
	}
	return strings.Join(parts, " · ")
}

func (m Model) interactionMode() domain.InteractionMode {
	_, _, _, interaction := m.currentSelectionSnapshot()
	return interaction
}

func (m Model) modeColor(mode domain.InteractionMode) color.Color {
	if mode == domain.InteractionModePlan {
		return m.palette.Plan
	}
	return m.palette.Build
}

func (m Model) animating() bool {
	listing := slices.ContainsFunc(m.dialogs, func(d dialog.Dialog[intent]) bool {
		_, ok := d.(listDialog)
		return ok
	})
	loadingModal := slices.ContainsFunc(m.dialogs, func(d dialog.Dialog[intent]) bool {
		_, ok := d.(*loadingDialog)
		return ok
	})
	loadingThread := m.threadLoading || (m.activeThreadID != "" && m.activeProj == nil && m.threadLoadErr == "")
	loadingDiff := m.diff != nil && (!m.diff.loaded || len(m.diff.pendingExpands) > 0)
	sideChatActive := m.sideChatVisible() && (m.sideChat.loading || m.sideChatRunInProgress())
	reconnecting := m.connState == ConnectionReconnecting
	return m.activeRunInProgress() || len(m.backgroundOps) > 0 ||
		(listing && slices.ContainsFunc(m.threads, isWorkingThread)) ||
		loadingModal || loadingThread || loadingDiff || sideChatActive || reconnecting
}

func (m Model) syncScanner() (Model, tea.Cmd) {
	if m.scanning || !m.animating() {
		return m, nil
	}
	m.scanning = true
	return m, m.after(ui.ScannerInterval, scanTickMsg{})
}

func (m Model) queuedRuns() []queuedRun {
	if m.activeProj == nil {
		return nil
	}
	runs := m.activeProj.QueuedPrompts()
	if len(runs) == 0 {
		return nil
	}
	messages := make(map[domain.MessageID]int, len(m.activeProj.Messages))
	for i, message := range m.activeProj.Messages {
		messages[message.ID] = i
	}
	queued := make([]queuedRun, len(runs))
	for i, run := range runs {
		queued[i] = queuedRun{id: run.ID, held: run.QueueHeld, automatic: run.IsAutomatic()}
		if j, ok := messages[run.UserMessageID]; ok {
			message := &m.activeProj.Messages[j]
			queued[i].text, queued[i].attachments = message.Text, message.Attachments
			if message.Text == "" && len(message.Attachments) > 0 {
				queued[i].text = "[Attached " + message.Attachments[0].Name + "]"
			}
		}
	}
	return queued
}

func (m Model) queuedRow(width int, queued []queuedRun) string {
	stalled := !slices.ContainsFunc(queued, func(run queuedRun) bool { return !run.held })
	return composer.QueuedRow(m.palette, width, len(queued), stalled, oneLine(queued[0].text), m.modeColor(m.interactionMode()))
}

func (m Model) resumeQueue() (Model, tea.Cmd) {
	if m.activeThreadID == "" {
		return m, m.setToast(toastError, "No active thread")
	}
	return m, m.dispatchCmd("Resumed the queue", choices.ResumeQueue(m.activeThreadID))
}

func (m Model) queuedMessages() []queuedRun {
	return slices.DeleteFunc(m.queuedRuns(), func(run queuedRun) bool { return run.automatic })
}

func (m Model) moveQueuedRun(id domain.RunID, step int) (Model, tea.Cmd) {
	queued := m.queuedMessages()
	from := slices.IndexFunc(queued, func(run queuedRun) bool { return run.id == id })
	to := from + step
	if from < 0 || to < 0 || to >= len(queued) {
		return m, nil
	}
	after := to
	if step > 0 {
		after = to + 1
	}
	var before *domain.RunID
	if after < len(queued) {
		before = &queued[after].id
	}
	return m, m.dispatchCmd("", choices.MoveQueuedRun(m.activeThreadID, id, before))
}

func (m Model) steerQueuedRun(id domain.RunID) (Model, tea.Cmd) {
	return m, m.dispatchCmd("Promoted queued message", domain.QueuedRunPromoteToSteerCommand{
		BaseCommand: domain.NewBaseCommand(m.activeThreadID, domain.CmdQueuedRunPromoteToSteer),
		QueuedRunID: id,
		TargetRunID: m.activeRunID(),
	})
}

func (m Model) editQueuedRun(id domain.RunID) (Model, tea.Cmd) {
	if m.editingQueuedRunID == id {
		return m.queuedEditNotice()
	}
	if m.editingQueuedRunID != "" {
		return m, m.setToast(toastInfo, "Save or cancel the current edit to edit another queued prompt")
	}
	queued := m.queuedRuns()
	i := slices.IndexFunc(queued, func(run queuedRun) bool { return run.id == id })
	if i < 0 {
		return m, m.setToast(toastError, "That prompt is no longer queued")
	}
	if queued[i].automatic {
		return m, m.setToast(toastInfo, "Automatic notices cannot be edited")
	}
	m.editingQueuedRunID = id
	m.editingAttachmentIDs = domain.AttachmentIDsOf(queued[i].attachments)
	draft := composer.FromMessage(queued[i].text, queued[i].attachments)
	m = m.withComposer(m.composer.StashDraft().Restore(draft).Dismiss())
	return m.queuedEditNotice()
}

func (m Model) queuedEditNotice() (Model, tea.Cmd) {
	return m, m.setToast(toastInfo, fmt.Sprintf("Editing queued prompt · %s saves, esc cancels", m.sendShortcut()))
}

func (m Model) cancelQueuedRun(id domain.RunID) (Model, tea.Cmd) {
	notice := "Cancelled queued message"
	if m.editingQueuedRunID == id {
		m.editingQueuedRunID, m.editingAttachmentIDs = "", nil
		if !m.composer.Empty() {
			m = m.withComposer(m.composer.StashDraft())
			notice += " · edit stashed"
		}
	}
	return m, m.dispatchCmd(notice, choices.CancelQueuedRun(m.activeThreadID, id))
}

func (m Model) withQueuedRun(queued []queuedRun, first bool, emptyMsg string, act func(Model, domain.RunID) (Model, tea.Cmd)) (Model, tea.Cmd) {
	if len(queued) == 0 {
		return m, m.setToast(toastInfo, emptyMsg)
	}
	idx := len(queued) - 1
	if first {
		idx = 0
	}
	return act(m, queued[idx].id)
}

func (m Model) promoteOldestQueuedRun() (Model, tea.Cmd) {
	return m.withQueuedRun(m.queuedMessages(), true, "No queued runs to steer", Model.steerQueuedRun)
}

func (m Model) startEditLatestQueuedRun() (Model, tea.Cmd) {
	return m.withQueuedRun(m.queuedMessages(), false, "No queued runs to edit", Model.editQueuedRun)
}

func (m Model) cancelLatestQueuedRun() (Model, tea.Cmd) {
	return m.withQueuedRun(m.queuedRuns(), false, "No queued runs to cancel", Model.cancelQueuedRun)
}

func (m Model) openQueued() (Model, tea.Cmd) {
	onRun := func(key, label string, confirm bool, act func(Model, domain.RunID) (Model, tea.Cmd)) dialog.Action[intent] {
		return keyAction(key, label, confirm, func(m Model, k string) (Model, tea.Cmd) { return act(m, domain.RunID(k)) })
	}
	return m.openList("Queued prompts", dialog.Large, listSource{domains: domainThreadProj, items: Model.queuedItems},
		onRun(keymap.DialogSteer, "steer now", false, Model.steerQueuedRun),
		onRun(keymap.DialogStart, "start now", false, func(m Model, id domain.RunID) (Model, tea.Cmd) {
			return m, m.dispatchCmd("Started queued message", choices.StartQueuedRun(m.activeThreadID, id))
		}),
		modelAction(keymap.DialogResume, "resume", Model.resumeQueue),
		onRun(keymap.DialogMoveUp, "move up", false, func(m Model, id domain.RunID) (Model, tea.Cmd) { return m.moveQueuedRun(id, -1) }),
		onRun(keymap.DialogMoveDown, "move down", false, func(m Model, id domain.RunID) (Model, tea.Cmd) { return m.moveQueuedRun(id, 1) }),
		onRun(keymap.DialogCancel, "cancel", true, Model.cancelQueuedRun),
	)
}

func (m Model) queuedItems() []dialog.Item[intent] {
	queued := m.queuedRuns()
	items := make([]dialog.Item[intent], len(queued))
	for i, run := range queued {
		hint := "edit"
		if run.automatic {
			hint = "automatic notice"
		}
		if run.held {
			hint = "held · " + hint
		}
		items[i] = dialog.Item[intent]{
			Key:    string(run.id),
			Title:  oneLine(run.text),
			Hint:   hint,
			Intent: func(m Model) (Model, tea.Cmd) { return m.editQueuedRun(run.id) },
		}
	}
	return items
}
