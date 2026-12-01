package tui

import (
	"context"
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
	held bool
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
	}
	return meta
}

func (m Model) composerBox(width int) composer.Box {
	return m.composer.Box(width, m.height < compactHeight, m.composerMeta())
}

func (m Model) updateComposer(msg tea.Msg) (Model, tea.Cmd) {
	prevValue := m.composer.Value()
	prevPopup := m.composer.PopupHeight(m.height)
	next, cmd := m.composer.Update(msg)
	m.composer = next
	if m.composer.Value() != prevValue || m.composer.PopupHeight(m.height) != prevPopup {
		m.recalculateLayout()
	}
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
		return m.executeSlashCommand(sc)
	}
	return m, nil
}

func (m Model) statusLine(width int) string {
	left, hints := m.statusParts(width)
	return " " + alignLeftRight(left, hints, max(width-1, 0))
}

func (m Model) statusParts(width int) (string, string) {
	right := m.statusRight()
	reserve := min(lipgloss.Width(m.statusLeft(width)), statusReserve, width/2)
	for len(right) > 1 && lipgloss.Width(strings.Join(right, "  "))+reserve+3 > width {
		right = right[1:]
	}
	hints := strings.Join(right, "  ")
	return m.statusLeft(max(width-lipgloss.Width(hints)-3, 0)), hints
}

func (m Model) statusLeft(room int) string {
	palette := m.palette
	muted := lipgloss.NewStyle().Foreground(palette.Muted)
	fit := func(line string) string { return ansi.Truncate(line, room, "…") }
	switch {
	case m.prompt == nil && m.activeRunInProgress():
		interrupt := keyHint(palette, "esc", "interrupt")
		if m.chord == chordInterrupt {
			interrupt = lipgloss.NewStyle().Foreground(palette.Warning).Render("esc again to interrupt")
		}
		return fit(palette.Scanner(m.scanFrame, m.modeColor(m.interactionMode())) + " " + interrupt)
	case m.sidebarVisible():
		return ""
	case m.activeThreadID == "":
		return muted.Render(m.draftLocation(room))
	default:
		return muted.Render(truncateStart(m.location(), room))
	}
}

func (m Model) statusRight() []string {
	palette := m.palette
	muted := lipgloss.NewStyle().Foreground(palette.Muted)
	warning := lipgloss.NewStyle().Foreground(palette.Warning)
	var hints []string
	switch usage := m.usageLine(); {
	case m.prompt == nil && m.activeRunInProgress() && !m.composer.Empty():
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
	steersLive, restarts := true, false
	if caps := m.activeCapabilities(); caps != nil {
		steersLive = caps.Turns.SupportsActiveSteering
		restarts = !steersLive && caps.Turns.SteersByRestart()
	}
	verb, other := "queue", "steer"
	if restarts {
		other = "interrupt and send"
	}
	if steersLive && m.defaultConfig.Defaults.FollowUpBehavior != config.FollowUpBehaviorQueue {
		verb, other = other, verb
	}
	hint := keyHint(m.palette, "↵", verb)
	if steersLive || restarts {
		hint += "  " + keyHint(m.palette, keymap.LeaderKey+" ↵", other)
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
	return m.activeRunInProgress() || listing && slices.ContainsFunc(m.threads, isWorkingThread)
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
	messages := make(map[domain.MessageID]string, len(m.activeProj.Messages))
	for _, message := range m.activeProj.Messages {
		messages[message.ID] = message.Text
	}
	runs := m.activeProj.QueuedPrompts()
	queued := make([]queuedRun, len(runs))
	for i, run := range runs {
		queued[i] = queuedRun{id: run.ID, text: messages[run.UserMessageID], held: run.QueueHeld}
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
	threadID := m.activeThreadID
	return m, m.mutateCmd("Resumed the queue", func(ctx context.Context, b Backend) (domain.ThreadProjection, error) {
		return b.ResumeQueue(ctx, threadID)
	})
}

func (m Model) moveQueuedRun(id domain.RunID, step int) (Model, tea.Cmd) {
	queued := m.queuedRuns()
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
	threadID := m.activeThreadID
	return m, m.mutateCmd("", func(ctx context.Context, b Backend) (domain.ThreadProjection, error) {
		return b.MoveQueuedRun(ctx, threadID, id, before)
	})
}

func (m Model) steerQueuedRun(id domain.RunID) (Model, tea.Cmd) {
	var target domain.RunID
	if shell := m.activeShell(); shell != nil && shell.ActiveRunID != nil {
		target = *shell.ActiveRunID
	}
	threadID := m.activeThreadID
	return m, m.mutateCmd("Promoted queued message to steer", func(ctx context.Context, b Backend) (domain.ThreadProjection, error) {
		return b.PromoteQueuedRunToSteer(ctx, threadID, id, target)
	})
}

func (m Model) editQueuedRun(id domain.RunID) (Model, tea.Cmd) {
	queued := m.queuedRuns()
	i := slices.IndexFunc(queued, func(run queuedRun) bool { return run.id == id })
	if i < 0 {
		return m, m.setToast(toastError, "That prompt is no longer queued")
	}
	m.editingQueuedRunID = id
	m = m.withComposer(m.composer.StashDraft().SetValue(queued[i].text))
	return m, m.setToast(toastInfo, "Editing queued prompt · enter saves, esc cancels")
}

func (m Model) cancelQueuedRun(id domain.RunID) (Model, tea.Cmd) {
	if m.editingQueuedRunID == id {
		m.editingQueuedRunID = ""
	}
	threadID := m.activeThreadID
	return m, m.mutateCmd("Cancelled queued message", func(ctx context.Context, b Backend) (domain.ThreadProjection, error) {
		return b.CancelQueuedRun(ctx, threadID, id)
	})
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
		dialog.Action[intent]{Key: "ctrl+g", Label: "start now", Intent: selected(func(m Model, id domain.RunID) (Model, tea.Cmd) {
			threadID := m.activeThreadID
			return m, m.mutateCmd("Started queued message", func(ctx context.Context, b Backend) (domain.ThreadProjection, error) {
				return b.StartQueuedRun(ctx, threadID, id)
			})
		})},
		dialog.Action[intent]{Key: "ctrl+r", Label: "resume", Intent: func(string) intent { return Model.resumeQueue }},
		dialog.Action[intent]{Key: "shift+up", Label: "move up", Intent: selected(func(m Model, id domain.RunID) (Model, tea.Cmd) { return m.moveQueuedRun(id, -1) })},
		dialog.Action[intent]{Key: "shift+down", Label: "move down", Intent: selected(func(m Model, id domain.RunID) (Model, tea.Cmd) { return m.moveQueuedRun(id, 1) })},
		dialog.Action[intent]{Key: "ctrl+d", Label: "cancel", Confirm: true, Intent: selected(Model.cancelQueuedRun)},
	)
}

func (m Model) queuedItems() []dialog.Item[intent] {
	queued := m.queuedRuns()
	items := make([]dialog.Item[intent], len(queued))
	for i, run := range queued {
		hint := "edit"
		if run.held {
			hint = "held · edit"
		}
		items[i] = dialog.Item[intent]{
			Key:   string(run.id),
			Title: oneLine(run.text),
			Hint:  hint,
			Intent: func(m Model) (Model, tea.Cmd) {
				return m.editQueuedRun(run.id)
			},
		}
	}
	return items
}
