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
		return domain.BuildThreadShell(*m.activeProj), true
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
	m.threadHistory = m.threadHistory.remove(id)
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

const maxThreadHistory = 64

type threadHistory struct {
	entries []domain.ThreadID
	cursor  int
	mru     []domain.ThreadID
}

func (h threadHistory) record(id domain.ThreadID) threadHistory {
	if id == "" {
		return h
	}
	mru := prependBoundedID(h.mru, id, maxThreadHistory)
	if len(h.entries) > 0 && h.cursor >= 0 && h.cursor < len(h.entries) && h.entries[h.cursor] == id {
		return threadHistory{entries: h.entries, cursor: h.cursor, mru: mru}
	}
	var entries []domain.ThreadID
	if len(h.entries) > 0 && h.cursor >= 0 && h.cursor < len(h.entries) {
		entries = slices.Clone(h.entries[:h.cursor+1])
	}
	entries = append(entries, id)
	if len(entries) > maxThreadHistory {
		entries = slices.Clone(entries[len(entries)-maxThreadHistory:])
	}
	return threadHistory{entries: entries, cursor: len(entries) - 1, mru: mru}
}

func (h threadHistory) moveTo(index int) threadHistory {
	if index < 0 || index >= len(h.entries) {
		return h
	}
	return threadHistory{
		entries: h.entries,
		cursor:  index,
		mru:     prependBoundedID(h.mru, h.entries[index], maxThreadHistory),
	}
}

func (h threadHistory) remove(id domain.ThreadID) threadHistory {
	if id == "" {
		return h
	}
	entries := make([]domain.ThreadID, 0, len(h.entries))
	cursor := h.cursor
	for i, entry := range h.entries {
		if entry == id {
			if i <= h.cursor && cursor > 0 {
				cursor--
			}
			continue
		}
		entries = append(entries, entry)
	}
	if len(entries) == 0 {
		cursor = 0
	} else if cursor >= len(entries) {
		cursor = len(entries) - 1
	}
	mru := slices.DeleteFunc(slices.Clone(h.mru), func(entry domain.ThreadID) bool { return entry == id })
	return threadHistory{entries: entries, cursor: cursor, mru: mru}
}

func (h threadHistory) backTarget(active domain.ThreadID, valid func(domain.ThreadID) bool) (domain.ThreadID, int, bool) {
	if len(h.entries) == 0 {
		return "", -1, false
	}
	start := h.cursor - 1
	if active == "" {
		start = min(h.cursor, len(h.entries)-1)
	}
	for i := start; i >= 0; i-- {
		if id := h.entries[i]; id != active && valid(id) {
			return id, i, true
		}
	}
	return "", -1, false
}

func (h threadHistory) forwardTarget(active domain.ThreadID, valid func(domain.ThreadID) bool) (domain.ThreadID, int, bool) {
	if len(h.entries) == 0 {
		return "", -1, false
	}
	for i := h.cursor + 1; i < len(h.entries); i++ {
		if id := h.entries[i]; id != active && valid(id) {
			return id, i, true
		}
	}
	return "", -1, false
}

func (h threadHistory) recentTarget(active domain.ThreadID, valid func(domain.ThreadID) bool) domain.ThreadID {
	for _, id := range h.mru {
		if id != active && valid(id) {
			return id
		}
	}
	return ""
}

func prependBoundedID(list []domain.ThreadID, id domain.ThreadID, limit int) []domain.ThreadID {
	next := make([]domain.ThreadID, 0, min(len(list)+1, limit))
	next = append(next, id)
	for _, existing := range list {
		if existing == id {
			continue
		}
		if len(next) >= limit {
			break
		}
		next = append(next, existing)
	}
	return next
}

func (m Model) isNavigableThread(id domain.ThreadID) bool {
	if id == "" {
		return false
	}
	shell, ok := m.listedShell(id)
	return ok && shell.IsListed()
}

func (m Model) navigableThreads() []domain.ThreadShell {
	threads := m.listedThreads(false)
	arranged := slices.ContainsFunc(threads, func(t domain.ThreadShell) bool {
		return !t.Pinned && t.ManualOrder != 0
	})
	return m.sortThreadsForTriage(threads, arranged)
}

func (m Model) waitingThreads() []domain.ThreadShell {
	var waiting []domain.ThreadShell
	for _, thread := range m.navigableThreads() {
		if thread.PendingRuntimeRequest != nil {
			waiting = append(waiting, thread)
		}
	}
	return waiting
}

func (m Model) nextWaitingThreadID() domain.ThreadID {
	waiting := m.waitingThreads()
	if len(waiting) == 0 {
		return ""
	}
	if i := slices.IndexFunc(waiting, func(t domain.ThreadShell) bool { return t.ID == m.activeThreadID }); i >= 0 {
		if len(waiting) == 1 {
			return ""
		}
		return waiting[(i+1)%len(waiting)].ID
	}
	return waiting[0].ID
}

func (m Model) recentThreadTarget() domain.ThreadID {
	return m.threadHistory.recentTarget(m.activeThreadID, m.isNavigableThread)
}

func (m Model) canNavigateBack() bool {
	_, _, ok := m.threadHistory.backTarget(m.activeThreadID, m.isNavigableThread)
	return ok
}

func (m Model) canNavigateForward() bool {
	_, _, ok := m.threadHistory.forwardTarget(m.activeThreadID, m.isNavigableThread)
	return ok
}

func (m Model) cycleThread(delta int) (Model, tea.Cmd) {
	threads := m.navigableThreads()
	if len(threads) == 0 {
		return m, nil
	}
	var target domain.ThreadID
	if i := slices.IndexFunc(threads, func(t domain.ThreadShell) bool { return t.ID == m.activeThreadID }); i >= 0 {
		target = threads[(i+delta+len(threads))%len(threads)].ID
	} else if delta < 0 {
		target = threads[len(threads)-1].ID
	} else {
		target = threads[0].ID
	}
	if target == "" || target == m.activeThreadID {
		return m, nil
	}
	return m.selectThread(target)
}

func (m Model) switchRecentThread() (Model, tea.Cmd) {
	target := m.recentThreadTarget()
	if target == "" {
		return m, m.setToast(toastInfo, "No recent thread")
	}
	return m.selectThread(target)
}

func (m Model) navigateBack() (Model, tea.Cmd) {
	id, idx, ok := m.threadHistory.backTarget(m.activeThreadID, m.isNavigableThread)
	if !ok {
		return m, m.setToast(toastInfo, "No previous thread in history")
	}
	m.threadHistory = m.threadHistory.moveTo(idx)
	return m.openThread(id, false)
}

func (m Model) navigateForward() (Model, tea.Cmd) {
	id, idx, ok := m.threadHistory.forwardTarget(m.activeThreadID, m.isNavigableThread)
	if !ok {
		return m, m.setToast(toastInfo, "No next thread in history")
	}
	m.threadHistory = m.threadHistory.moveTo(idx)
	return m.openThread(id, false)
}

func (m Model) jumpToNextWaitingThread() (Model, tea.Cmd) {
	target := m.nextWaitingThreadID()
	if target == "" {
		return m, m.setToast(toastInfo, "No other threads waiting for input")
	}
	return m.selectThread(target)
}

func (m Model) nextActionableThreadID() domain.ThreadID {
	if waiting := m.nextWaitingThreadID(); waiting != "" {
		return waiting
	}
	threads := m.navigableThreads()
	if len(threads) == 0 {
		return ""
	}
	start := 0
	if i := slices.IndexFunc(threads, func(t domain.ThreadShell) bool { return t.ID == m.activeThreadID }); i >= 0 {
		start = (i + 1) % len(threads)
	}
	pick := func(match func(domain.ThreadShell) bool) domain.ThreadID {
		for offset := range len(threads) {
			thread := threads[(start+offset)%len(threads)]
			if thread.ID != m.activeThreadID && match(thread) {
				return thread.ID
			}
		}
		return ""
	}
	if id := pick(func(t domain.ThreadShell) bool { return !t.Settled && !isWorkingThread(t) && m.unread[t.ID] }); id != "" {
		return id
	}
	if id := pick(func(t domain.ThreadShell) bool { return !t.Settled && !isWorkingThread(t) }); id != "" {
		return id
	}
	return pick(func(domain.ThreadShell) bool { return true })
}
