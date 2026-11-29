package tui

import (
	"fmt"
	"image/color"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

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
	id   domain.RunID
	text string
}

func (m Model) placeholder() string {
	if m.activeThreadID != "" {
		return "Ask anything…"
	}
	return fmt.Sprintf("Ask anything… %q", placeholderExamples[m.drafts%len(placeholderExamples)])
}

func (m Model) composerMeta() composer.Meta {
	instance, selection, runtime, interaction := m.currentSelectionSnapshot()
	spec := permissionSpecForMode(runtime)
	meta := composer.Meta{
		Mode:       interactionLabel(interaction),
		Accent:     m.modeColor(interaction),
		Model:      selection.Model,
		Provider:   string(instance),
		Fast:       isFastModeEnabled(selection.Options),
		Permission: spec.label,
		Dangerous:  spec.dangerous,
	}
	if probe := m.findProvider(instance); probe != nil {
		meta.Provider = providerName(*probe)
	}
	if model, known := m.catalogModel(instance, selection.Model); known && model.DisplayName != "" {
		meta.Model = model.DisplayName
	}
	if meta.Model == "" {
		meta.Model = "default"
	}
	if effort := extractEffortFromOptions(selection.Options); effort != "default" {
		meta.Effort = effort
	}
	switch {
	case m.editingQueuedRunID != "":
		meta.Notice = "editing queued prompt"
	case m.timeline.requestWidget.IsPendingApproval():
		meta.Notice = "approval pending, tab to answer"
	case m.timeline.requestWidget.IsPendingQuestion():
		meta.Notice = "question pending, tab to answer"
	}
	return meta
}

func (m Model) composerBox(width int) composer.Box {
	return m.composer.Box(width, m.height < compactHeight, m.composerMeta())
}

func (m Model) updateComposer(msg tea.Msg) (Model, tea.Cmd) {
	next, cmd := m.composer.Update(msg)
	m.composer = next
	m.recalculateLayout()
	return m, cmd
}

func (m Model) withComposer(next composer.Model) Model {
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
		return m, m.setFocus(FocusComposer)
	}
}

func (m Model) clickStatus(x int) (Model, tea.Cmd) {
	if m.activeThreadID == "" && x-m.statusRect.x <= ansi.StringWidth(m.statusLocation()) {
		return m.toggleDraftWorktree()
	}
	return m, nil
}

func (m Model) clickPopup(y int) (Model, tea.Cmd) {
	next, command := m.composer.ClickPopup(y-m.popupRect.y, m.popupRect.h)
	m = m.withComposer(next)
	if sc, ok := ParseSlashCommand(command); ok {
		return m.executeSlashCommand(sc)
	}
	return m, nil
}

func (m Model) statusLine(width int) string {
	left, right := m.statusLeft(), m.statusRight()
	reserve := min(lipgloss.Width(left), statusReserve, width/2)
	for len(right) > 1 && lipgloss.Width(strings.Join(right, "  "))+reserve+3 > width {
		right = right[1:]
	}
	hints := strings.Join(right, "  ")
	room := max(width-lipgloss.Width(hints)-3, 0)
	if m.focus == FocusComposer && !m.activeRunInProgress() {
		left = lipgloss.NewStyle().Foreground(m.theme.Palette.Muted).Render(truncateStart(left, room))
	}
	return " " + alignLeftRight(ansi.Truncate(left, room, "…"), hints, max(width-1, 0))
}

func (m Model) statusLeft() string {
	palette := m.theme.Palette
	muted := lipgloss.NewStyle().Foreground(palette.Muted)
	switch {
	case m.focus == FocusRuntimeRequest:
		return muted.Render("1-9 pick · ↑↓ select · space toggle · f feedback · d deny · enter confirm · esc dismiss")
	case m.focus == FocusTimeline:
		return muted.Render("j/k select · enter open · 1-3 plan actions · g/G top and bottom · i composer · ? help")
	case m.activeRunInProgress():
		interrupt := keyHint(palette, "esc", "interrupt")
		if m.chord == chordInterrupt {
			interrupt = lipgloss.NewStyle().Foreground(palette.Warning).Render("esc again to interrupt")
		}
		return palette.Scanner(m.scanFrame, m.modeColor(m.interactionMode())) + " " + interrupt
	case m.sidebarVisible():
		return ""
	default:
		return m.statusLocation()
	}
}

func (m Model) statusLocation() string {
	if m.activeThreadID == "" && m.draft.UseWorktree {
		return strings.TrimPrefix(m.location()+" · new worktree", " · ")
	}
	return m.location()
}

func (m Model) statusRight() []string {
	if m.focus != FocusComposer {
		return nil
	}
	palette := m.theme.Palette
	muted := lipgloss.NewStyle().Foreground(palette.Muted)
	warning := lipgloss.NewStyle().Foreground(palette.Warning)
	var hints []string
	switch usage := m.usageLine(); {
	case m.timeline.requestWidget.IsPendingApproval() && !m.composer.Empty():
		hints = append(hints, warning.Render("↵ decline with feedback"))
	case m.activeRunInProgress() && !m.composer.Empty():
		hints = append(hints, m.followUpHint())
	case usage != "":
		hints = append(hints, muted.Render(usage))
	case m.activeThreadID == "":
		hints = append(hints, keyHint(palette, "shift+tab", "mode"))
	}
	if waiting := m.threadsAwaitingInput(); waiting > 0 {
		hints = append(hints, warning.Render(fmt.Sprintf("%d waiting %s l", waiting, keymap.LeaderKey)))
	}
	return append(hints, keyHint(palette, "ctrl+p", "commands"))
}

func keyHint(palette ui.Palette, key, label string) string {
	return lipgloss.NewStyle().Foreground(palette.Text).Render(key) + " " +
		lipgloss.NewStyle().Foreground(palette.Muted).Render(label)
}

func (m Model) followUpHint() string {
	canSteer := true
	if caps := m.activeCapabilities(); caps != nil {
		canSteer = caps.Turns.SupportsActiveSteering
	}
	verb, other := "queue", "steer"
	if canSteer && m.defaultConfig.Defaults.FollowUpBehavior != config.FollowUpBehaviorQueue {
		verb, other = other, verb
	}
	hint := keyHint(m.theme.Palette, "↵", verb)
	if canSteer {
		hint += "  " + keyHint(m.theme.Palette, keymap.LeaderKey+" ↵", other)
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
		return m.theme.Palette.Plan
	}
	return m.theme.Palette.Build
}

func (m Model) syncScanner() (Model, tea.Cmd) {
	if m.scanning || !m.activeRunInProgress() {
		return m, nil
	}
	m.scanning = true
	return m, m.after(ui.ScannerInterval, scanTickMsg{})
}

func (m Model) queuedRuns() []queuedRun {
	if m.activeProj == nil {
		return nil
	}
	messages := make(map[domain.MessageID]string, len(m.activeProj.Messages))
	for _, message := range m.activeProj.Messages {
		messages[message.ID] = message.Text
	}
	var fallbacks []string
	for _, item := range m.activeProj.TurnItems {
		if item.Type == domain.TurnItemUserMessage && item.InputIntent == domain.InputIntentQueuedTurn {
			fallbacks = append(fallbacks, item.Text)
		}
	}
	var queued []queuedRun
	for _, run := range m.activeProj.Runs {
		if run.Status != domain.RunStatusQueued {
			continue
		}
		text := messages[run.UserMessageID]
		if text == "" && len(queued) < len(fallbacks) {
			text = fallbacks[len(queued)]
		}
		queued = append(queued, queuedRun{id: run.ID, text: text})
	}
	return queued
}

func (m Model) queuedRow(width int, queued []queuedRun) string {
	return composer.QueuedRow(m.theme.Palette, width, len(queued), oneLine(queued[0].text), m.modeColor(m.interactionMode()))
}

func (m Model) steerQueuedRun(id domain.RunID) (Model, tea.Cmd) {
	var target domain.RunID
	if shell := m.activeShell(); shell != nil && shell.ActiveRunID != nil {
		target = *shell.ActiveRunID
	}
	return m, m.promoteQueuedRunCmd(m.activeThreadID, id, target)
}

func (m Model) editQueuedRun(id domain.RunID) (Model, tea.Cmd) {
	queued := m.queuedRuns()
	i := slices.IndexFunc(queued, func(run queuedRun) bool { return run.id == id })
	if i < 0 {
		return m, m.setToast(toastError, "That prompt is no longer queued")
	}
	m.editingQueuedRunID = id
	m = m.withComposer(m.composer.StashDraft().SetValue(queued[i].text))
	return m, tea.Batch(m.setFocus(FocusComposer), m.setToast(toastInfo, "Editing queued prompt · enter saves, esc cancels"))
}

func (m Model) cancelQueuedRun(id domain.RunID) (Model, tea.Cmd) {
	if m.editingQueuedRunID == id {
		m.editingQueuedRunID = ""
	}
	return m, m.cancelQueuedRunCmd(m.activeThreadID, id)
}

func (m Model) promoteOldestQueuedRun() (Model, tea.Cmd) {
	queued := m.queuedRuns()
	if len(queued) == 0 {
		return m, m.setToast(toastInfo, "No queued runs to steer")
	}
	return m.steerQueuedRun(queued[0].id)
}

func (m Model) startEditLatestQueuedRun() (Model, tea.Cmd) {
	queued := m.queuedRuns()
	if len(queued) == 0 {
		return m, m.setToast(toastInfo, "No queued runs to edit")
	}
	return m.editQueuedRun(queued[len(queued)-1].id)
}

func (m Model) cancelLatestQueuedRun() (Model, tea.Cmd) {
	queued := m.queuedRuns()
	if len(queued) == 0 {
		return m, m.setToast(toastInfo, "No queued runs to cancel")
	}
	return m.cancelQueuedRun(queued[len(queued)-1].id)
}

func (m Model) openQueued() (Model, tea.Cmd) {
	selected := func(act func(Model, domain.RunID) (Model, tea.Cmd)) func(string) intent {
		return func(key string) intent {
			return func(m Model) (Model, tea.Cmd) { return act(m, domain.RunID(key)) }
		}
	}
	return m.openList("Queued prompts", dialog.Large, listSource{items: Model.queuedItems},
		dialog.Action[intent]{Key: "ctrl+s", Label: "steer now", Intent: selected(Model.steerQueuedRun)},
		dialog.Action[intent]{Key: "ctrl+d", Label: "cancel", Confirm: true, Intent: selected(Model.cancelQueuedRun)},
	)
}

func (m Model) queuedItems() []dialog.Item[intent] {
	queued := m.queuedRuns()
	items := make([]dialog.Item[intent], len(queued))
	for i, run := range queued {
		items[i] = dialog.Item[intent]{
			Key:   string(run.id),
			Title: oneLine(run.text),
			Hint:  "edit",
			Intent: func(m Model) (Model, tea.Cmd) {
				return m.editQueuedRun(run.id)
			},
		}
	}
	return items
}
