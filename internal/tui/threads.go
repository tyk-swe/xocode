package tui

import (
	"cmp"
	"maps"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/app/choices"
	"github.com/tyk-swe/xocode/internal/domain"
)

const (
	undoWindow       = 5 * time.Second
	maxThreadHistory = 64
)

type threadHistory struct {
	stack []domain.ThreadID
	index int
	mru   []domain.ThreadID
}

func newThreadHistory() threadHistory {
	return threadHistory{index: -1}
}

func (h threadHistory) current() domain.ThreadID {
	if h.index < 0 || h.index >= len(h.stack) {
		return ""
	}
	return h.stack[h.index]
}

func (h threadHistory) record(id domain.ThreadID) threadHistory {
	if id == "" {
		return h
	}
	next := h.touchMRU(id)
	if next.current() == id {
		return next
	}
	var stack []domain.ThreadID
	if next.index >= 0 && next.index < len(next.stack) {
		stack = slices.Clone(next.stack[:next.index+1])
	}
	stack = append(stack, id)
	if len(stack) > maxThreadHistory {
		stack = slices.Clone(stack[len(stack)-maxThreadHistory:])
	}
	next.stack = stack
	next.index = len(stack) - 1
	return next
}

func (h threadHistory) touchMRU(id domain.ThreadID) threadHistory {
	if id == "" {
		return h
	}
	mru := make([]domain.ThreadID, 0, min(len(h.mru)+1, maxThreadHistory))
	mru = append(mru, id)
	for _, existing := range h.mru {
		if existing == id {
			continue
		}
		if len(mru) >= maxThreadHistory {
			break
		}
		mru = append(mru, existing)
	}
	h.mru = mru
	return h
}

func (h threadHistory) moveTo(index int) threadHistory {
	if index < 0 || index >= len(h.stack) {
		return h
	}
	return threadHistory{stack: h.stack, index: index, mru: h.mru}
}

func (h threadHistory) remove(id domain.ThreadID) threadHistory {
	if id == "" {
		return h
	}
	mru := slices.DeleteFunc(slices.Clone(h.mru), func(existing domain.ThreadID) bool {
		return existing == id
	})
	stack := make([]domain.ThreadID, 0, len(h.stack))
	index := -1
	for i, existing := range h.stack {
		if existing == id {
			continue
		}
		if len(stack) > 0 && stack[len(stack)-1] == existing {
			if i <= h.index {
				index = len(stack) - 1
			}
			continue
		}
		stack = append(stack, existing)
		if i <= h.index {
			index = len(stack) - 1
		}
	}
	if len(stack) > 0 && index < 0 {
		index = 0
	}
	return threadHistory{stack: stack, index: index, mru: mru}
}

type threadFlag uint8

const (
	flagPinned threadFlag = iota
	flagSettled
	flagArchived
	flagAutoSettleDisabled
)

type threadUndo struct {
	revert    func(Model) tea.Cmd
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
	cancelsQueue := flag == flagArchived && !was && thread.QueuedRunCount > 0
	apply := func(m Model) (Model, tea.Cmd) {
		m = m.withThreadUndo(func(m Model) tea.Cmd {
			return m.setThreadFlagCmd(flag, id, was, "Undone")
		})
		hint := " · ctrl+z to undo"
		if cancelsQueue {
			hint = " · ctrl+z to unarchive only"
		}
		return m, m.setThreadFlagCmd(flag, id, !was, flag.notice(!was)+hint)
	}
	if cancelsQueue {
		message := "Archiving \"" + oneLine(m.threadTitle(id)) + "\" cancels its queued work. Unarchiving won't restore the queue."
		return m.confirmDestructive("Archive thread?", message, "Archive and cancel queue", apply)
	}
	return apply(m)
}

func (m Model) withThreadUndo(revert func(Model) tea.Cmd) Model {
	m.undo = &threadUndo{revert: revert, expiresAt: m.now().Add(undoWindow)}
	m.bumpDomain(domainThreads)
	return m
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
	m.bumpDomain(domainThreads)
	return m, undo.revert(m)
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
	if shell.Lineage.SideChat {
		return
	}
	newActivity := markUnread && m.hasNewActivity(shell)
	if m.search.input.Query != "" {
		previous, found := m.listedShell(shell.ID)
		if !found || (previous.ArchivedAt != nil) != (shell.ArchivedAt != nil) || previous.ProjectID != shell.ProjectID {
			m.search.invalidated = true
		}
	}
	if shell.DeletedAt != nil {
		m.removeThread(shell.ID)
		return
	}
	m.bumpDomain(domainThreads)
	if shell.ArchivedAt != nil {
		m.threads = removeShellByID(m.threads, shell.ID)
		m.archivedThreads = upsertShell(m.archivedThreads, shell)
	} else {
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
	m.history = m.history.remove(id)
	m.markSeen(id)
	m.bumpDomain(domainThreads)
}

func (m *Model) markSeen(id domain.ThreadID) {
	if !m.unread[id] {
		return
	}
	unread := maps.Clone(m.unread)
	delete(unread, id)
	m.unread = unread
	m.bumpDomain(domainThreads)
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

func (m Model) triageRank(thread domain.ThreadShell) int {
	rank, _ := threadStateRank(thread)
	return rank
}

func (m Model) activePriority(thread domain.ThreadShell) int {
	switch {
	case thread.PendingRuntimeRequest != nil:
		return 0
	case m.unread[thread.ID]:
		return 1
	default:
		return 2
	}
}

func (m Model) triageOrderedThreads(includeArchived bool) []domain.ThreadShell {
	sorted := domain.SortThreadShells(m.listedThreads(includeArchived))
	slices.SortStableFunc(sorted, func(a, b domain.ThreadShell) int {
		rankA, rankB := m.triageRank(a), m.triageRank(b)
		if c := cmp.Compare(rankA, rankB); c != 0 {
			return c
		}
		if rankA == 1 {
			return cmp.Compare(m.activePriority(a), m.activePriority(b))
		}
		return 0
	})
	return sorted
}

func (m Model) waitingThreads() []domain.ThreadShell {
	var waiting []domain.ThreadShell
	for _, thread := range domain.SortThreadShells(m.listedThreads(false)) {
		if thread.PendingRuntimeRequest != nil {
			waiting = append(waiting, thread)
		}
	}
	return waiting
}

type threadListEntry struct {
	group   *domain.ThreadGroup
	threads []domain.ThreadShell
}

func (m Model) isThreadGroupCollapsed(groupID string) bool {
	return m.collapsedGroups[groupID]
}

func (m *Model) toggleThreadGroup(groupID string) {
	if groupID == "" {
		return
	}
	next := maps.Clone(m.collapsedGroups)
	if next == nil {
		next = map[string]bool{}
	}
	if next[groupID] {
		delete(next, groupID)
	} else {
		next[groupID] = true
	}
	m.collapsedGroups = next
	m.bumpDomain(domainThreads)
}

func groupTriageEntries(threads []domain.ThreadShell) []threadListEntry {
	counts := make(map[string]int, len(threads))
	for _, thread := range threads {
		if thread.Group != nil && thread.Group.ID != "" {
			counts[thread.Group.ID]++
		}
	}
	entries := make([]threadListEntry, 0, len(threads))
	groupIndex := make(map[string]int, len(counts))
	for _, thread := range threads {
		if thread.Group != nil && thread.Group.ID != "" && counts[thread.Group.ID] > 1 {
			if idx, ok := groupIndex[thread.Group.ID]; ok {
				entries[idx].threads = append(entries[idx].threads, thread)
				continue
			}
			g := *thread.Group
			groupIndex[g.ID] = len(entries)
			entries = append(entries, threadListEntry{
				group:   &g,
				threads: []domain.ThreadShell{thread},
			})
			continue
		}
		entries = append(entries, threadListEntry{threads: []domain.ThreadShell{thread}})
	}
	return entries
}

func deferredThread(t domain.ThreadShell, now time.Time) bool {
	return t.ArchivedAt == nil && t.PendingRuntimeRequest == nil && t.IsSnoozed(now)
}

func (m Model) navigationThreads() []domain.ThreadShell {
	now := m.now()
	return slices.DeleteFunc(m.triageOrderedThreads(false), func(t domain.ThreadShell) bool {
		return deferredThread(t, now)
	})
}

func (m Model) cycleThread(step int) (Model, tea.Cmd) {
	entries := groupTriageEntries(m.navigationThreads())
	threads := make([]domain.ThreadShell, 0, len(entries))
	for _, entry := range entries {
		threads = append(threads, entry.threads...)
	}
	if len(threads) == 0 {
		return m, m.setToast(toastInfo, "No threads to switch to")
	}
	idx := slices.IndexFunc(threads, func(t domain.ThreadShell) bool { return t.ID == m.activeThreadID })
	if idx < 0 {
		target := threads[0]
		if step < 0 {
			target = threads[len(threads)-1]
		}
		return m.selectThread(target.ID)
	}
	if len(threads) == 1 {
		return m, m.setToast(toastInfo, "No other thread to switch to")
	}
	nextIdx := (idx + step%len(threads) + len(threads)) % len(threads)
	return m.selectThread(threads[nextIdx].ID)
}

func (m Model) selectRecentThread() (Model, tea.Cmd) {
	for _, id := range m.history.mru {
		if id == m.activeThreadID {
			continue
		}
		if thread, ok := m.findThread(id); ok && thread.DeletedAt == nil {
			return m.selectThread(id)
		}
	}
	for _, thread := range m.listedThreads(false) {
		if thread.ID != m.activeThreadID {
			return m.selectThread(thread.ID)
		}
	}
	return m, m.setToast(toastInfo, "No recent thread to switch to")
}

func (m Model) navigateHistory(step int) (Model, tea.Cmd) {
	if step == 0 || len(m.history.stack) == 0 {
		return m, m.setToast(toastInfo, "No thread navigation history")
	}
	if step < 0 && m.activeThreadID == "" {
		if cur := m.history.current(); cur != "" {
			if thread, ok := m.findThread(cur); ok && thread.DeletedAt == nil {
				m.history = m.history.touchMRU(cur)
				return m.selectThreadWithHistory(cur, false)
			}
		}
	}
	for idx := m.history.index + step; idx >= 0 && idx < len(m.history.stack); idx += step {
		id := m.history.stack[idx]
		if id != m.activeThreadID {
			if thread, ok := m.findThread(id); ok && thread.DeletedAt == nil {
				m.history = m.history.moveTo(idx).touchMRU(id)
				return m.selectThreadWithHistory(id, false)
			}
		}
	}
	if step < 0 {
		return m, m.setToast(toastInfo, "No previous thread in history")
	}
	return m, m.setToast(toastInfo, "No forward thread in history")
}

func (m Model) selectNextWaitingThread() (Model, tea.Cmd) {
	waiting := m.waitingThreads()
	if len(waiting) == 0 {
		return m, m.setToast(toastInfo, "No threads waiting for input")
	}
	if idx := slices.IndexFunc(waiting, func(t domain.ThreadShell) bool { return t.ID == m.activeThreadID }); idx >= 0 {
		if len(waiting) == 1 {
			return m, m.setToast(toastInfo, "Already on the only waiting thread")
		}
		return m.selectThread(waiting[(idx+1)%len(waiting)].ID)
	}
	return m.selectThread(waiting[0].ID)
}

func nextStartIndex(threads []domain.ThreadShell, current domain.ThreadID) int {
	if idx := slices.IndexFunc(threads, func(t domain.ThreadShell) bool { return t.ID == current }); idx >= 0 {
		return (idx + 1) % len(threads)
	}
	return 0
}

func (m Model) nextActionableThread(exclude domain.ThreadID) (domain.ThreadID, bool) {
	if waiting := m.waitingThreads(); len(waiting) > 0 {
		start := nextStartIndex(waiting, exclude)
		for i := range len(waiting) {
			if thread := waiting[(start+i)%len(waiting)]; thread.ID != exclude {
				return thread.ID, true
			}
		}
	}
	ordered := m.navigationThreads()
	if len(ordered) == 0 {
		return "", false
	}
	start := nextStartIndex(ordered, exclude)
	for _, match := range []func(domain.ThreadShell) bool{
		func(t domain.ThreadShell) bool { return !t.Settled && !isWorkingThread(t) && m.unread[t.ID] },
		func(t domain.ThreadShell) bool { return !t.Settled && !isWorkingThread(t) },
		func(t domain.ThreadShell) bool { return true },
	} {
		for i := range len(ordered) {
			if thread := ordered[(start+i)%len(ordered)]; thread.ID != exclude && match(thread) {
				return thread.ID, true
			}
		}
	}
	return "", false
}
