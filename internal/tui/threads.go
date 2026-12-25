package tui

import (
	"maps"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/app/choices"
	"github.com/tyk-swe/xocode/internal/domain"
)

const undoWindow = 5 * time.Second

type threadFlag uint8

const (
	flagPinned threadFlag = iota
	flagSettled
	flagArchived
	flagAutoSettleDisabled
)

type threadUndo struct {
	flag      threadFlag
	threadID  domain.ThreadID
	value     bool
	expiresAt time.Time
}

func (f threadFlag) of(thread domain.ThreadShell) bool {
	switch f {
	case flagPinned:
		return thread.Pinned
	case flagSettled:
		return thread.Settled
	case flagAutoSettleDisabled:
		return thread.AutoSettleDisabled
	default:
		return thread.ArchivedAt != nil
	}
}

func (f threadFlag) notice(value bool) string {
	switch {
	case f == flagPinned && value:
		return "Pinned thread"
	case f == flagPinned:
		return "Unpinned thread"
	case f == flagSettled && value:
		return "Settled thread"
	case f == flagSettled:
		return "Reactivated thread"
	case f == flagAutoSettleDisabled && value:
		return "Auto-settle disabled"
	case f == flagAutoSettleDisabled:
		return "Auto-settle enabled"
	case value:
		return "Archived thread"
	default:
		return "Unarchived thread"
	}
}

func (m Model) setThreadFlagCmd(flag threadFlag, id domain.ThreadID, value bool, notice string) tea.Cmd {
	switch flag {
	case flagPinned:
		return m.dispatchCmd(notice, domain.ThreadPinSetCommand{
			BaseCommand: domain.NewBaseCommand(id, domain.CmdThreadPinSet),
			Pinned:      value,
		})
	case flagSettled:
		return m.dispatchCmd(notice, choices.SetSettled(id, value))
	case flagAutoSettleDisabled:
		return m.dispatchCmd(notice, choices.SetAutoSettleDisabled(id, value))
	default:
		return m.dispatchActionCmd(notice, true, choices.SetArchived(id, value))
	}
}

func (m Model) toggleThreadFlag(flag threadFlag, id domain.ThreadID) (Model, tea.Cmd) {
	thread, ok := m.findThread(id)
	if !ok {
		return m, m.setToast(toastError, "No active thread")
	}
	was := flag.of(thread)
	m.undo = &threadUndo{flag: flag, threadID: id, value: was, expiresAt: m.now().Add(undoWindow)}
	return m, m.setThreadFlagCmd(flag, id, !was, flag.notice(!was)+" · ctrl+z to undo")
}

func (m Model) canUndo() bool {
	return m.undo != nil && m.now().Before(m.undo.expiresAt)
}

func (m Model) undoThreadChange() (Model, tea.Cmd) {
	if !m.canUndo() {
		m.undo = nil
		return m, m.setToast(toastInfo, "Nothing to undo")
	}
	undo := *m.undo
	m.undo = nil
	return m, m.setThreadFlagCmd(undo.flag, undo.threadID, undo.value, "Undone")
}

func (m Model) findThread(id domain.ThreadID) (domain.ThreadShell, bool) {
	if m.activeProj != nil && m.activeProj.Thread.ID == id {
		if shell := m.activeShell(); shell != nil {
			return *shell, true
		}
	}
	return m.listedShell(id)
}

func (m Model) listedShell(id domain.ThreadID) (domain.ThreadShell, bool) {
	for _, list := range [][]domain.ThreadShell{m.threads, m.archivedThreads} {
		if i := slices.IndexFunc(list, func(s domain.ThreadShell) bool { return s.ID == id }); i >= 0 {
			return list[i], true
		}
	}
	return domain.ThreadShell{}, false
}

func (m Model) unreadAfterSnapshot(threads []domain.ThreadShell) map[domain.ThreadID]bool {
	previous := make(map[domain.ThreadID]time.Time, len(m.threads)+len(m.archivedThreads))
	for _, list := range [][]domain.ThreadShell{m.threads, m.archivedThreads} {
		for i := range list {
			previous[list[i].ID] = list[i].UpdatedAt
		}
	}
	unread := make(map[domain.ThreadID]bool, len(m.unread))
	maps.Copy(unread, m.unread)
	for i := range threads {
		shell := &threads[i]
		if shell.LastReadAt != nil && !shell.LastReadAt.Before(shell.UpdatedAt) {
			delete(unread, shell.ID)
			continue
		}
		if last, known := previous[shell.ID]; shell.ExplicitUnread || shell.ID != m.activeThreadID && (known && shell.UpdatedAt.After(last) || shell.HasUnseenFailure || shell.HasUnseenCompletion) {
			unread[shell.ID] = true
		}
	}
	return unread
}

func (m Model) hasNewActivity(shell domain.ThreadShell) bool {
	if shell.ID == m.activeThreadID || m.unread[shell.ID] {
		return false
	}
	previous, known := m.findThread(shell.ID)
	return !known || shell.UpdatedAt.After(previous.UpdatedAt)
}

func (m *Model) upsertThread(shell domain.ThreadShell, markUnread bool) {
	newActivity := markUnread && m.hasNewActivity(shell)
	if m.search.input.Query != "" {
		previous, found := m.listedShell(shell.ID)
		if !found || (previous.ArchivedAt != nil) != (shell.ArchivedAt != nil) || previous.ProjectID != shell.ProjectID {
			m.search.invalidated = true
		}
	}
	switch {
	case shell.DeletedAt != nil:
		m.removeThread(shell.ID)
		return
	case shell.ArchivedAt != nil:
		m.threads = removeShellByID(m.threads, shell.ID)
		m.archivedThreads = upsertShell(m.archivedThreads, shell)
	default:
		m.archivedThreads = removeShellByID(m.archivedThreads, shell.ID)
		m.threads = upsertShell(m.threads, shell)
	}
	if shell.LastReadAt != nil && !shell.LastReadAt.Before(shell.UpdatedAt) {
		m.markSeen(shell.ID)
		return
	}
	if newActivity || shell.ExplicitUnread {
		unread := maps.Clone(m.unread)
		if unread == nil {
			unread = map[domain.ThreadID]bool{}
		}
		unread[shell.ID] = true
		m.unread = unread
	}
}

func (m *Model) removeThread(id domain.ThreadID) {
	m.search.invalidated = m.search.input.Query != ""
	m.threads = removeShellByID(m.threads, id)
	m.archivedThreads = removeShellByID(m.archivedThreads, id)
	m.markSeen(id)
}

func (m *Model) markSeen(id domain.ThreadID) {
	if !m.unread[id] {
		return
	}
	unread := maps.Clone(m.unread)
	delete(unread, id)
	m.unread = unread
}

func upsertShell(list []domain.ThreadShell, shell domain.ThreadShell) []domain.ThreadShell {
	if i := slices.IndexFunc(list, func(s domain.ThreadShell) bool { return s.ID == shell.ID }); i >= 0 {
		next := slices.Clone(list)
		next[i] = shell
		return next
	}
	return append(slices.Clip(list), shell)
}

func removeShellByID(list []domain.ThreadShell, id domain.ThreadID) []domain.ThreadShell {
	return slices.DeleteFunc(slices.Clone(list), func(s domain.ThreadShell) bool { return s.ID == id })
}

func isWorkingThread(thread domain.ThreadShell) bool {
	if thread.PendingRuntimeRequest != nil {
		return false
	}
	if thread.ActiveRunID != nil {
		return true
	}
	switch thread.Status {
	case domain.ShellStatusRunning, domain.ShellStatusStarting, domain.ShellStatusPreparing, domain.ShellStatusWaiting:
		return true
	default:
		return false
	}
}
