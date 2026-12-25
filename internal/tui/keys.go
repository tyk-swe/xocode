package tui

import (
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/tyk-swe/xocode/internal/tui/keymap"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

type chord uint8

const (
	chordNone chord = iota
	chordLeader
	chordInterrupt
	chordQuit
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
		case "up", "k":
			return m.scrollSidebar(-1), nil
		case "down", "j":
			return m.scrollSidebar(1), nil
		case "pgup":
			return m.scrollSidebar(-max(m.sidebarRect.h/2, 1)), nil
		case "pgdown":
			return m.scrollSidebar(max(m.sidebarRect.h/2, 1)), nil
		case "home":
			return m.scrollSidebarTo(0), nil
		case "end":
			return m.scrollSidebarTo(m.sidebarMaxScroll()), nil
		}
		m = m.closeSidebarOverlay()
	}
	if key == "esc" && m.toastText != "" && !m.freshContext && m.editingQueuedRunID == "" {
		m.clearToast()
		return m, nil
	}
	if m.prompt != nil {
		return m.handlePromptKey(msg)
	}
	if id, ok := m.binding(keymap.Global, key); ok {
		return m.run(id, SlashCommand{})
	}
	if key == "r" && m.activeThreadID != "" && m.activeProj == nil && m.threadLoadErr != "" && m.composer.Empty() {
		return m.retryActiveThread()
	}
	return m.handleEditorKey(msg)
}

func (m Model) handleEditorKey(msg tea.KeyPressMsg) (Model, tea.Cmd) {
	if id, ok := m.binding(keymap.Composer, msg.String()); ok {
		if id == keymap.InputPasteImage && msg.String() == "ctrl+v" {
			fallback := msg
			return m, m.pasteClipboardImageCmd(&fallback)
		}
		return m.run(id, SlashCommand{})
	}
	return m.handleComposerKey(msg)
}

func (m Model) handleCtrlC(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	confirmQuit := m.chord == chordQuit
	m.chord = chordNone
	switch {
	case len(m.dialogs) > 0:
		return m.updateDialog(msg)
	case m.diff != nil:
		return m.closeDiff(), nil
	case m.sidebarOverlaid():
		return m.closeSidebarOverlay(), nil
	case m.prompt != nil && m.prompt.Editing():
		next, cmd, _ := m.updatePrompt(tea.KeyPressMsg{Code: tea.KeyEscape})
		return next, cmd
	case m.prompt == nil && m.composer.Value() != "":
		m.editingQueuedRunID = ""
		return m.withComposer(m.composer.StashDraft()), nil
	case m.activeRunInProgress():
		return m, m.interruptActiveRunCmd("Interrupted by user (Ctrl+C)")
	case m.hasBusyThreads() && !confirmQuit:
		next, armCmd := m.arm(chordQuit, interruptTimeout)
		return next, tea.Batch(armCmd, next.setToast(toastInfo, "Active threads running or waiting · press ctrl+c again to quit"))
	}
	m.Close()
	return m, tea.Quit
}

func (m Model) hasBusyThreads() bool {
	for _, thread := range m.threads {
		if isWorkingThread(thread) || thread.PendingRuntimeRequest != nil {
			return true
		}
	}
	return false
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
		m = m.withComposer(m.composer.Reset())
		return m, m.setToast(toastInfo, "Cancelled editing queued message")
	case m.freshContext:
		m.freshContext = false
		return m, m.setToast(toastInfo, "Keeping current session")
	case m.activeRunInProgress() && m.chord == chordInterrupt:
		m.chord = chordNone
		return m, m.interruptActiveRunCmd("Interrupted by user (Esc)")
	case m.activeRunInProgress():
		return m.arm(chordInterrupt, interruptTimeout)
	}
	return m, nil
}

func (m Model) canOpenHelpWithQuestionMark() bool {
	if m.prompt != nil {
		return !m.prompt.Editing()
	}
	return m.composer.Empty()
}

func (m Model) leaderLegend(width int) []string {
	lines := []string{" " + ui.Fg(m.palette.Text).Bold(true).Render(keymap.LeaderKey)}
	for _, command := range keymap.Commands() {
		if command.Leader == "" || !m.enabled(command.ID) {
			continue
		}
		hint := keyHint(m.palette, leaderLabel(command.Leader), command.Hint)
		if lipgloss.Width(lines[len(lines)-1])+lipgloss.Width(hint)+3 > width {
			lines = append(lines, " "+hint)
			continue
		}
		lines[len(lines)-1] += "   " + hint
	}
	return lines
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
