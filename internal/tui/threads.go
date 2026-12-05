package tui

import (
	"context"
	"maps"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"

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
		return m.mutateCmd(notice, func(ctx context.Context, b Backend) (domain.ThreadProjection, error) {
			return b.SetThreadPinned(ctx, id, value)
		})
	case flagSettled:
		return m.mutateCmd(notice, func(ctx context.Context, b Backend) (domain.ThreadProjection, error) {
			return b.SetThreadSettled(ctx, id, value)
		})
	case flagAutoSettleDisabled:
		return m.mutateCmd(notice, func(ctx context.Context, b Backend) (domain.ThreadProjection, error) {
			return b.SetThreadAutoSettleDisabled(ctx, id, value)
		})
	default:
		return m.actionCmd(notice, true, func(ctx context.Context, b Backend) error {
			if value {
				return b.ArchiveThread(ctx, id)
			}
			return b.UnarchiveThread(ctx, id)
		})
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
	for _, list := range [][]domain.ThreadShell{m.threads, m.archivedThreads} {
		if i := slices.IndexFunc(list, func(s domain.ThreadShell) bool { return s.ID == id }); i >= 0 {
			return list[i], true
		}
	}
	return domain.ThreadShell{}, false
}

func (m *Model) upsertThread(shell domain.ThreadShell, markUnread bool) {
	previous, known := m.findThread(shell.ID)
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
	if markUnread && shell.ID != m.activeThreadID && (!known || shell.UpdatedAt.After(previous.UpdatedAt)) {
		unread := maps.Clone(m.unread)
		if unread == nil {
			unread = map[domain.ThreadID]bool{}
		}
		unread[shell.ID] = true
		m.unread = unread
	}
}

func (m *Model) removeThread(id domain.ThreadID) {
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
