package tui

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/app/choices"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const (
	categoryPinned   = "Pinned"
	categoryActive   = "Active"
	categoryToday    = "Today"
	categorySettled  = "Settled"
	categoryArchived = "Archived"
	categoryThreads  = "Threads"
	categoryProjects = "Projects"
)

var statusPillLabels = map[domain.ThreadStatusPill]string{
	domain.StatusPillApproval:  "Approval",
	domain.StatusPillInput:     "Input",
	domain.StatusPillWorking:   "Working",
	domain.StatusPillFailed:    "Failed",
	domain.StatusPillPlanReady: "Plan ready",
	domain.StatusPillDone:      "Done",
}

func (m Model) openThreads() (Model, tea.Cmd) {
	return m.openSearch("")
}

func (m Model) openOpen() (Model, tea.Cmd) {
	return m.openList("Open", dialog.Large, listSource{items: Model.openItems})
}

func (m Model) threadActions() []dialog.Action[intent] {
	onThread := func(key, label string, confirm bool, act func(Model, domain.ThreadID) (Model, tea.Cmd)) dialog.Action[intent] {
		return keyAction(key, label, confirm, func(m Model, selected string) (Model, tea.Cmd) {
			if selected == "" {
				return m, nil
			}
			return act(m, domain.ThreadID(selected))
		})
	}
	toggle := func(key, label string, flag threadFlag) dialog.Action[intent] {
		return onThread(key, label, false, func(m Model, id domain.ThreadID) (Model, tea.Cmd) {
			return m.toggleThreadFlag(flag, id)
		})
	}
	move := func(key, label string, direction domain.ThreadMoveDirection) dialog.Action[intent] {
		action := onThread(key, label, false, func(m Model, id domain.ThreadID) (Model, tea.Cmd) {
			if m.groupThreads {
				return m, m.setToast(toastError, "Ungroup threads to reorder them")
			}
			return m, m.actionCmd("", true, func(ctx context.Context, b Backend) error {
				return b.MoveThread(ctx, id, direction)
			})
		})
		action.Unfiltered = true
		return action
	}
	return []dialog.Action[intent]{
		onThread("alt+u", "unread", false, func(m Model, id domain.ThreadID) (Model, tea.Cmd) {
			return m.changeInbox(id, domain.CmdThreadMarkUnread, "")
		}),
		onThread("alt+r", "read", false, func(m Model, id domain.ThreadID) (Model, tea.Cmd) {
			return m.changeInbox(id, domain.CmdThreadReadMark, "")
		}),
		onThread("ctrl+f", "matches", false, Model.openMatches),
		toggle("alt+p", "pin", flagPinned),
		move("shift+up", "move up", domain.ThreadMoveUp),
		move("shift+down", "move down", domain.ThreadMoveDown),
		onThread("ctrl+r", "rename", false, Model.openRename),
		onThread("ctrl+d", "delete", true, func(m Model, id domain.ThreadID) (Model, tea.Cmd) {
			return m, m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
				_, err := b.Dispatch(ctx, choices.DeleteThread(id))
				return threadDeletedMsg{threadID: id, err: err}
			})
		}),
		toggle("ctrl+s", "settle", flagSettled),
		toggle("alt+a", "archive", flagArchived),
		modelAction("alt+o", "project", func(m Model) (Model, tea.Cmd) { m.searchProject = !m.searchProject; return m, nil }),
		modelAction("ctrl+l", "archived", func(m Model) (Model, tea.Cmd) { m.showArchived = !m.showArchived; return m, nil }),
		modelAction("ctrl+g", "group", func(m Model) (Model, tea.Cmd) { m.groupThreads = !m.groupThreads; return m, nil }),
		modelAction("ctrl+z", "undo", Model.undoThreadChange),
	}
}

func (m Model) openAddProject() (Model, tea.Cmd) {
	cwd, _ := os.Getwd()
	form, cmd := dialog.NewForm(m.palette, "Add project", "add", []dialog.Field{
		{Label: "Directory", Value: cwd, Placeholder: "/path/to/project"},
	}, func(values []string) intent {
		return func(m Model) (Model, tea.Cmd) {
			path := strings.TrimSpace(values[0])
			if path == "" {
				return m, nil
			}
			return m, m.addProjectCmd(path)
		}
	})
	return m.pushDialog(form), cmd
}

func (m Model) openDeleteThread(id domain.ThreadID) (Model, tea.Cmd) {
	title := string(id)
	if thread, ok := m.findThread(id); ok && thread.Title != "" {
		title = thread.Title
	}
	return m.openList("Delete thread?", dialog.Medium, listSource{
		note: func(Model) string {
			return "Permanently delete \"" + oneLine(title) + "\" and clean up its hidden checkpoint refs and worktree?"
		},
		items: func(Model) []dialog.Item[intent] {
			return []dialog.Item[intent]{
				{Key: "cancel", Title: "Keep thread", Intent: func(m Model) (Model, tea.Cmd) { return m, nil }},
				{Key: "delete", Title: "Delete permanently", Hint: "cannot undo", Intent: func(m Model) (Model, tea.Cmd) {
					return m, m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
						_, err := b.Dispatch(ctx, choices.DeleteThread(id))
						return threadDeletedMsg{threadID: id, err: err}
					})
				}},
			}
		},
	})
}

func (m Model) openRename(id domain.ThreadID) (Model, tea.Cmd) {
	thread, ok := m.findThread(id)
	if !ok {
		return m, m.setToast(toastError, "No active thread to rename")
	}
	form, cmd := dialog.NewForm(m.palette, "Rename thread", "rename", []dialog.Field{
		{Value: thread.Title, Placeholder: "Thread title"},
	}, func(values []string) intent {
		return func(m Model) (Model, tea.Cmd) {
			if values[0] == "" {
				return m, nil
			}
			return m, m.renameThreadCmd(id, values[0])
		}
	})
	return m.pushDialog(form), cmd
}

func (m Model) listedThreads(includeArchived bool) []domain.ThreadShell {
	all := slices.Clone(m.threads)
	if includeArchived {
		all = append(all, m.archivedThreads...)
	}
	all = slices.DeleteFunc(all, func(t domain.ThreadShell) bool { return !t.IsListed() })
	slices.SortStableFunc(all, func(a, b domain.ThreadShell) int { return b.UpdatedAt.Compare(a.UpdatedAt) })
	return all
}

func threadStateRank(t domain.ThreadShell) (int, string) {
	switch {
	case t.ArchivedAt != nil:
		return 3, categoryArchived
	case t.Settled:
		return 2, categorySettled
	case t.Pinned:
		return 0, categoryPinned
	default:
		return 1, ""
	}
}

func (m Model) threadItems() []dialog.Item[intent] {
	threads := m.listedThreads(m.showArchived)
	if m.groupThreads {
		return m.groupedThreadItems(threads)
	}
	arranged := slices.ContainsFunc(threads, func(t domain.ThreadShell) bool {
		return !t.Pinned && t.ManualOrder != 0
	})
	category := func(t domain.ThreadShell) string {
		if _, state := threadStateRank(t); state != "" {
			return state
		}
		if arranged {
			return categoryActive
		}
		return m.dayLabel(t.UpdatedAt)
	}
	items := make([]dialog.Item[intent], len(threads))
	for i, thread := range domain.SortThreadShells(threads) {
		items[i] = m.threadItem(thread, category(thread), m.projectTitle(thread.ProjectID))
	}
	return items
}

func (m Model) groupedThreadItems(threads []domain.ThreadShell) []dialog.Item[intent] {
	position := func(id domain.ProjectID) int {
		if i := slices.IndexFunc(m.projects, func(p domain.Project) bool { return p.ID == id }); i >= 0 {
			return i
		}
		return len(m.projects)
	}
	slices.SortStableFunc(threads, func(a, b domain.ThreadShell) int {
		unpinned := func(t domain.ThreadShell) int {
			if t.Pinned {
				return 0
			}
			return 1
		}
		return cmp.Or(
			cmp.Compare(position(a.ProjectID), position(b.ProjectID)),
			cmp.Compare(a.ProjectID, b.ProjectID),
			cmp.Compare(unpinned(a), unpinned(b)),
		)
	})
	items := make([]dialog.Item[intent], len(threads))
	for i, thread := range threads {
		_, state := threadStateRank(thread)
		items[i] = m.threadItem(thread, m.projectTitle(thread.ProjectID), strings.ToLower(state))
	}
	return items
}

func (m Model) threadItem(thread domain.ThreadShell, category, detail string) dialog.Item[intent] {
	parts := make([]string, 0, 3)
	if thread.IsSnoozed(m.now()) {
		parts = append(parts, "snoozed until "+thread.SnoozedUntil.Local().Format("Jan 2 15:04"))
	}
	if detail != "" {
		parts = append(parts, detail)
	}
	if thread.Branch != "" {
		branch := "⎇ " + oneLine(thread.Branch)
		if thread.IsIsolatedWorktree() {
			branch += " (wt)"
		}
		parts = append(parts, branch)
	} else if thread.IsIsolatedWorktree() {
		parts = append(parts, "worktree")
	}
	if thread.QueuedRunCount > 0 {
		parts = append(parts, fmt.Sprintf("%d queued", thread.QueuedRunCount))
	}
	item := dialog.Item[intent]{
		Key:         string(thread.ID),
		Category:    category,
		Title:       cmp.Or(thread.Title, string(thread.ID)),
		Description: strings.Join(parts, " · "),
		Keywords: strings.Join([]string{
			string(thread.ID), m.projectTitle(thread.ProjectID), thread.Branch,
			string(thread.ProviderInstanceID), thread.ModelSelection.Model,
		}, " "),
		Hint:    m.threadHint(thread),
		Current: thread.ID == m.activeThreadID,
		Intent:  func(m Model) (Model, tea.Cmd) { return m.selectThread(thread.ID) },
	}
	switch {
	case thread.PendingRuntimeRequest != nil && thread.PendingRuntimeRequest.Kind == domain.RequestKindUserInput:
		item.Marker, item.MarkerColor = "?", m.palette.Warning
	case thread.PendingRuntimeRequest != nil:
		item.Marker, item.MarkerColor = "!", m.palette.Warning
	case isWorkingThread(thread):
		item.Marker, item.MarkerColor = ui.SpinnerSlot, m.palette.Build
	case m.unread[thread.ID] && thread.HasUnseenFailure:
		item.Marker, item.MarkerColor = "●", m.palette.Error
	case m.unread[thread.ID]:
		item.Marker, item.MarkerColor = "●", m.palette.Success
	}
	return item
}

func (m Model) threadHint(thread domain.ThreadShell) string {
	if label, ok := statusPillLabels[thread.StatusPill()]; ok {
		return label
	}
	return relativeTime(m.now(), thread.UpdatedAt)
}

func (m Model) dayLabel(at time.Time) string {
	day := at.Local().Format("Mon Jan 2 2006")
	if day == m.now().Local().Format("Mon Jan 2 2006") {
		return categoryToday
	}
	return day
}

func relativeTime(now, at time.Time) string {
	if at.IsZero() {
		return ""
	}
	switch age := max(now.Sub(at), 0); {
	case age < time.Minute:
		return "now"
	case age < time.Hour:
		return fmt.Sprintf("%dm", int(age.Minutes()))
	case age < 24*time.Hour:
		return fmt.Sprintf("%dh", int(age.Hours()))
	default:
		return fmt.Sprintf("%dd", int(age.Hours()/24))
	}
}

func (m Model) projectTitle(id domain.ProjectID) string {
	if project := m.findProject(id); project != nil && project.Title != "" {
		return project.Title
	}
	return string(id)
}

func (m Model) openItems() []dialog.Item[intent] {
	var items []dialog.Item[intent]
	for _, thread := range m.listedThreads(false) {
		items = append(items, m.threadItem(thread, categoryThreads, m.projectTitle(thread.ProjectID)))
	}
	for _, project := range m.projects {
		if project.Scratch {
			continue
		}
		if project.ArchivedAt != nil || project.DeletedAt != nil {
			continue
		}
		items = append(items, dialog.Item[intent]{
			Key:         string(project.ID),
			Category:    categoryProjects,
			Title:       cmp.Or(project.Title, string(project.ID)),
			Description: project.WorkspaceRoot,
			Hint:        "new thread",
			Current:     m.draftMode && project.ID == m.activeProjectID(),
			Intent:      func(m Model) (Model, tea.Cmd) { return m.startDraft(project.ID) },
		})
	}
	if cwd, err := os.Getwd(); err == nil && cwd != "" {
		cleanCwd := filepath.Clean(cwd)
		registered := slices.ContainsFunc(m.projects, func(p domain.Project) bool {
			return p.ArchivedAt == nil && p.DeletedAt == nil && filepath.Clean(p.WorkspaceRoot) == cleanCwd
		})
		if !registered {
			items = append(items, dialog.Item[intent]{
				Key:         "action:register-cwd",
				Category:    categoryProjects,
				Title:       "Register current directory",
				Description: cleanCwd,
				Hint:        "add project",
				Intent:      func(m Model) (Model, tea.Cmd) { return m, m.addProjectCmd(cleanCwd) },
			})
		}
	}
	items = append(items, dialog.Item[intent]{
		Key:      "action:add-project",
		Category: categoryProjects,
		Title:    "Add project directory…",
		Hint:     "/project add",
		Intent:   func(m Model) (Model, tea.Cmd) { return m.openAddProject() },
	})
	return items
}

func (m Model) changeInbox(id domain.ThreadID, action domain.CommandType, until string) (Model, tea.Cmd) {
	return m, m.actionCmd("Thread updated", true, func(ctx context.Context, b Backend) error {
		_, err := b.ChangeInbox(ctx, domain.ThreadInboxInput{ThreadID: id, Action: action, Until: until})
		return err
	})
}

func (m Model) openSnooze() (Model, tea.Cmd) {
	id := m.activeThreadID
	f, cmd := dialog.NewForm(m.palette, "Snooze thread", "snooze", []dialog.Field{{Label: "Until", Placeholder: "30m or RFC3339 timestamp", Required: true}}, func(v []string) intent {
		return func(m Model) (Model, tea.Cmd) { return m.changeInbox(id, domain.CmdThreadSnoozeSet, v[0]) }
	})
	return m.pushDialog(f), cmd
}
