package tui

import (
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/tyk-swe/xocode/internal/config"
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
	reg := m.registry()
	switch {
	case reg.IsInterruptKey(key):
		return m.handleCtrlC(msg)
	case len(m.dialogs) > 0:
		return m.updateDialog(msg)
	case m.terminal != nil:
		return m.handleTerminalKey(msg)
	case m.chord == chordLeader:
		return m.handleLeaderKey(key)
	case key == reg.LeaderKey():
		return m.arm(chordLeader, leaderTimeout)
	case m.diff != nil:
		if !m.diff.searching {
			if id, ok := m.diffBinding(key); ok {
				return m.run(id, SlashCommand{})
			}
		}
		return m.handleDiffKey(msg)
	case m.sideChatVisible():
		return m.handleSideChatKey(msg)
	}
	if m.sidebarOverlaid() {
		switch key {
		case "esc", "q":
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
		return m, nil
	}
	if m.prompt != nil {
		return m.handlePromptKey(msg)
	}
	if m.timeline.FindOpen() {
		timeline, cmd, handled := m.timeline.HandleFindKey(msg)
		if handled {
			m.timeline = timeline
			return m, cmd
		}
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
	key := msg.String()
	if m.sendShortcut() == config.SendShortcutCtrlEnter && key == config.SendShortcutCtrlEnter {
		return m.handleComposerKey(msg)
	}
	if id, ok := m.binding(keymap.Composer, key); ok {
		if id == keymap.InputPasteImage && key == "ctrl+v" {
			fallback := msg
			return m, m.pasteClipboardImageCmd(&fallback, "")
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
	case m.terminal != nil:
		return m.handleTerminalCtrlC()
	case m.diff != nil:
		return m.closeDiff(), nil
	case m.sideChatVisible():
		if m.sideChat.composer.Value() != "" {
			sc := *m.sideChat
			sc.composer = sc.composer.Reset()
			m.sideChat = &sc
			m.recalculateLayout()
			return m, nil
		}
		if m.sideChatRunInProgress() {
			return m, m.interruptSideChatRunCmd("Interrupted by user (Ctrl+C)")
		}
		return m.closeSideChat()
	case m.sidebarOverlaid():
		return m.closeSidebarOverlay(), nil
	case m.timeline.FindOpen():
		m.timeline = m.timeline.CloseFind()
		return m, nil
	case m.prompt != nil && m.prompt.Editing():
		next, cmd, _ := m.updatePrompt(tea.KeyPressMsg{Code: tea.KeyEscape})
		return next, cmd
	case m.prompt == nil && m.editingQueuedRunID != "":
		if m.composer.Empty() {
			return m.handleComposerEscape()
		}
		m = m.keepDisplacedDraft(m.currentDraft())
		m.editingQueuedRunID, m.editingAttachmentIDs = "", nil
		m = m.withComposer(m.composer.Reset())
		return m, m.setToast(toastInfo, "Queued edit saved to /recover")
	case m.prompt == nil && m.composer.Value() != "":
		if m.composer.Empty() {
			return m.withComposer(m.composer.Reset()), nil
		}
		return m.toggleStash()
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
	command, ok := m.registry().ForLeader(key, m.keyContext())
	if !ok || !m.enabled(command.ID) {
		return m, nil
	}
	if m.sidebarOverlaid() && command.ID != keymap.SidebarToggle {
		return m, nil
	}
	return m.run(command.ID, SlashCommand{})
}

func (m Model) handleComposerEscape() (Model, tea.Cmd) {
	switch {
	case m.editingQueuedRunID != "":
		m.editingQueuedRunID, m.editingAttachmentIDs = "", nil
		removed := m.composer.Draft().TempSecretPaths()
		m = m.withComposer(m.composer.Reset())
		return m, tea.Batch(m.deleteTempSecretsCmd(removed), m.setToast(toastInfo, "Cancelled editing queued message"))
	case m.freshContext:
		m.freshContext = false
		return m, m.setToast(toastInfo, "Keeping current session")
	case m.activeRunInProgress() && m.chord == chordInterrupt:
		m.chord = chordNone
		return m, m.interruptActiveRunCmd("Interrupted by user (Esc)")
	case m.toastText != "":
		m.clearToast()
		return m, nil
	case m.activeRunInProgress():
		return m.arm(chordInterrupt, interruptTimeout)
	}
	return m, nil
}

func (m Model) leaderLegend(width int) []string {
	reg := m.registry()
	lines := []string{" " + ui.Fg(m.palette.Text).Bold(true).Render(reg.LeaderKey())}
	for command := range reg.All() {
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
	for _, thread := range m.waitingThreads() {
		if thread.ID != m.activeThreadID {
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
