package tui

import (
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
)

type chord uint8

const (
	chordNone chord = iota
	chordLeader
	chordInterrupt
)

const (
	leaderTimeout    = 2 * time.Second
	interruptTimeout = 5 * time.Second
)

type chordExpiredMsg struct{ id int }

func afterDelay(delay time.Duration, msg tea.Msg) tea.Cmd {
	return tea.Tick(delay, func(time.Time) tea.Msg { return msg })
}

func (m Model) arm(pending chord, timeout time.Duration) (Model, tea.Cmd) {
	m.chord, m.chordID = pending, m.chordID+1
	return m, m.after(timeout, chordExpiredMsg{id: m.chordID})
}

func (m Model) handleKeyMsg(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	switch {
	case key == "ctrl+c":
		return m.handleCtrlC(msg)
	case len(m.dialogs) > 0:
		return m.updateDialog(msg)
	case m.overlay != OverlayNone:
		return m.handleOverlayKey(msg)
	case m.chord == chordLeader:
		return m.handleLeaderKey(key)
	case key == keymap.LeaderKey:
		return m.arm(chordLeader, leaderTimeout)
	case m.diff != nil:
		return m.handleDiffKey(msg)
	}
	if m.sidebarOverlaid() {
		switch key {
		case "esc":
			return m.closeSidebarOverlay(), nil
		case "pgup":
			return m.scrollSidebar(-m.sidebarRect.h / 2), nil
		case "pgdown":
			return m.scrollSidebar(m.sidebarRect.h / 2), nil
		}
		m = m.closeSidebarOverlay()
	}
	if id, ok := m.binding(keymap.Global, key); ok {
		return m.run(id, SlashCommand{})
	}
	if m.focus == FocusComposer {
		if id, ok := m.binding(keymap.Composer, key); ok {
			return m.run(id, SlashCommand{})
		}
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
	case FocusTimeline:
		return m.handleTimelineKey(msg)
	}
	return m, nil
}

func (m Model) handleCtrlC(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	m.chord = chordNone
	switch {
	case len(m.dialogs) > 0:
		return m.updateDialog(msg)
	case m.overlay != OverlayNone:
		return m.handleOverlayKey(tea.KeyPressMsg{Code: tea.KeyEscape})
	case m.diff != nil:
		return m.closeDiff(), nil
	case m.sidebarOverlaid():
		return m.closeSidebarOverlay(), nil
	case m.composer.Value() != "":
		m.editingQueuedRunID = ""
		m.composer.Reset()
		m.recalculateLayout()
		return m, nil
	case m.activeRunInProgress():
		return m, m.interruptActiveRunCmd("Interrupted by user (Ctrl+C)")
	}
	m.Close()
	return m, tea.Quit
}

func (m Model) handleLeaderKey(key string) (Model, tea.Cmd) {
	m.chord = chordNone
	command, ok := keymap.ForLeader(key)
	if !ok || !m.enabled(command.ID) {
		return m, nil
	}
	return m.run(command.ID, SlashCommand{})
}

func (m Model) handleComposerEscape() (Model, tea.Cmd) {
	switch {
	case m.editingQueuedRunID != "":
		m.editingQueuedRunID = ""
		m.composer.Reset()
		m.recalculateLayout()
		return m, m.setToast(toastInfo, "Cancelled editing queued message")
	case m.activeRunInProgress() && m.chord == chordInterrupt:
		m.chord = chordNone
		return m, m.interruptActiveRunCmd("Interrupted by user (Esc)")
	case m.activeRunInProgress():
		return m.arm(chordInterrupt, interruptTimeout)
	case strings.TrimSpace(m.composer.Value()) == "" && m.activeThreadID != "":
		return m, m.setFocus(FocusTimeline)
	}
	return m, nil
}

func (m Model) canOpenHelpWithQuestionMark() bool {
	switch m.focus {
	case FocusTimeline:
		return true
	case FocusComposer:
		return strings.TrimSpace(m.composer.Value()) == ""
	default:
		return false
	}
}

func (m Model) keyLegend() string {
	if m.chord == chordLeader {
		var hints []string
		for _, command := range keymap.Commands() {
			if command.Leader != "" && m.enabled(command.ID) {
				hints = append(hints, leaderLabel(command.Leader)+" "+command.Hint)
			}
		}
		return keymap.LeaderKey + "  " + strings.Join(hints, " · ")
	}
	var parts []string
	switch {
	case !m.activeRunInProgress():
	case m.chord == chordInterrupt:
		parts = append(parts, "esc again to interrupt")
	default:
		parts = append(parts, "esc interrupt")
	}
	threads := keymap.LeaderKey + " l threads"
	if waiting := m.threadsAwaitingInput(); waiting > 0 {
		threads += " (" + formatCompactNumber(waiting) + ")"
	}
	return strings.Join(append(parts, threads, "ctrl+p commands", keymap.LeaderKey+" m model", "? help"), "   ")
}

func (m Model) threadsAwaitingInput() int {
	count := 0
	for _, thread := range m.threads {
		if thread.ID != m.activeThreadID && thread.PendingRuntimeRequest != nil {
			count++
		}
	}
	return count
}

func leaderLabel(key string) string {
	if key == "enter" {
		return "↵"
	}
	return key
}
