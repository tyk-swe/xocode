package tui

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const (
	categoryPinned   = "Pinned"
	categoryToday    = "Today"
	categorySettled  = "Settled"
	categoryArchived = "Archived"
	categoryThreads  = "Threads"
	categoryProjects = "Projects"
)

func (m Model) openThreads() (Model, tea.Cmd) {
	return m.openList("Threads", dialog.Large, listSource{items: Model.threadItems}, m.threadActions()...)
}

func (m Model) openOpen() (Model, tea.Cmd) {
	return m.openList("Open", dialog.Large, listSource{items: Model.openItems})
}

func (m Model) threadActions() []dialog.Action[intent] {
	onThread := func(act func(Model, domain.ThreadID) (Model, tea.Cmd)) func(string) intent {
		return func(selected string) intent {
			return func(m Model) (Model, tea.Cmd) {
				if selected == "" {
					return m, nil
				}
				return act(m, domain.ThreadID(selected))
			}
		}
	}
	toggle := func(flag threadFlag) func(string) intent {
		return onThread(func(m Model, id domain.ThreadID) (Model, tea.Cmd) { return m.toggleThreadFlag(flag, id) })
	}
	view := func(change func(*Model)) func(string) intent {
		return func(string) intent {
			return func(m Model) (Model, tea.Cmd) {
				change(&m)
				return m, nil
			}
		}
	}
	return []dialog.Action[intent]{
		{Key: "ctrl+f", Label: "pin", Intent: toggle(flagPinned)},
		{Key: "ctrl+r", Label: "rename", Intent: onThread(Model.openRename)},
		{Key: "ctrl+d", Label: "delete", Confirm: true, Intent: onThread(func(m Model, id domain.ThreadID) (Model, tea.Cmd) {
			return m, m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
				return threadDeletedMsg{threadID: id, err: b.DeleteThread(ctx, id)}
			})
		})},
		{Key: "ctrl+s", Label: "settle", Intent: toggle(flagSettled)},
		{Key: "ctrl+a", Label: "archive", Intent: toggle(flagArchived)},
		{Key: "ctrl+l", Label: "archived", Intent: view(func(m *Model) { m.showArchived = !m.showArchived })},
		{Key: "ctrl+g", Label: "group", Intent: view(func(m *Model) { m.groupThreads = !m.groupThreads })},
		{Key: "ctrl+z", Label: "undo", Intent: func(string) intent { return Model.undoThreadChange }},
	}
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
	all = slices.DeleteFunc(all, func(t domain.ThreadShell) bool {
		hidden := !domain.IsListedThreadLineage(t.Lineage) && t.PendingRuntimeRequest == nil
		return hidden || t.DeletedAt != nil
	})
	slices.SortStableFunc(all, func(a, b domain.ThreadShell) int { return b.UpdatedAt.Compare(a.UpdatedAt) })
	return all
}

func (m Model) threadItems() []dialog.Item[intent] {
	threads := m.listedThreads(m.showArchived)
	if m.groupThreads {
		return m.groupedThreadItems(threads)
	}
	rank := func(t domain.ThreadShell) int {
		switch {
		case t.ArchivedAt != nil:
			return 3
		case t.Settled:
			return 2
		case t.Pinned:
			return 0
		default:
			return 1
		}
	}
	pinnedAt := func(t domain.ThreadShell) time.Time {
		if !t.Pinned || t.PinnedAt == nil {
			return time.Time{}
		}
		return *t.PinnedAt
	}
	slices.SortStableFunc(threads, func(a, b domain.ThreadShell) int {
		return cmp.Or(cmp.Compare(rank(a), rank(b)), pinnedAt(b).Compare(pinnedAt(a)))
	})
	items := make([]dialog.Item[intent], len(threads))
	for i, thread := range threads {
		var category string
		switch rank(thread) {
		case 0:
			category = categoryPinned
		case 2:
			category = categorySettled
		case 3:
			category = categoryArchived
		default:
			category = m.dayLabel(thread.UpdatedAt)
		}
		items[i] = m.threadItem(thread, category, m.projectTitle(thread.ProjectID))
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
	unpinned := func(t domain.ThreadShell) int {
		if t.Pinned {
			return 0
		}
		return 1
	}
	slices.SortStableFunc(threads, func(a, b domain.ThreadShell) int {
		return cmp.Or(
			cmp.Compare(position(a.ProjectID), position(b.ProjectID)),
			cmp.Compare(a.ProjectID, b.ProjectID),
			cmp.Compare(unpinned(a), unpinned(b)),
		)
	})
	items := make([]dialog.Item[intent], len(threads))
	for i, thread := range threads {
		var state string
		switch {
		case thread.ArchivedAt != nil:
			state = strings.ToLower(categoryArchived)
		case thread.Settled:
			state = strings.ToLower(categorySettled)
		case thread.Pinned:
			state = strings.ToLower(categoryPinned)
		}
		items[i] = m.threadItem(thread, m.projectTitle(thread.ProjectID), state)
	}
	return items
}

func (m Model) threadItem(thread domain.ThreadShell, category, detail string) dialog.Item[intent] {
	parts := make([]string, 0, 2)
	if detail != "" {
		parts = append(parts, detail)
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
		Intent: func(m Model) (Model, tea.Cmd) {
			return m.selectThread(thread.ID)
		},
	}
	palette := m.palette
	switch {
	case thread.PendingRuntimeRequest != nil && thread.PendingRuntimeRequest.Kind == domain.RequestKindUserInput:
		item.Marker, item.MarkerColor = "?", palette.Warning
	case thread.PendingRuntimeRequest != nil:
		item.Marker, item.MarkerColor = "!", palette.Warning
	case isWorkingThread(thread):
		item.Marker, item.MarkerColor = ui.SpinnerSlot, palette.Build
	case m.unread[thread.ID] && thread.HasUnseenFailure:
		item.Marker, item.MarkerColor = "●", palette.Error
	case m.unread[thread.ID]:
		item.Marker, item.MarkerColor = "●", palette.Success
	}
	return item
}

func (m Model) threadHint(thread domain.ThreadShell) string {
	switch thread.StatusPill() {
	case domain.StatusPillApproval:
		return "Approval"
	case domain.StatusPillInput:
		return "Input"
	case domain.StatusPillWorking:
		return "Working"
	case domain.StatusPillFailed:
		return "Failed"
	case domain.StatusPillPlanReady:
		return "Plan ready"
	case domain.StatusPillDone:
		return "Done"
	default:
		return relativeTime(m.now(), thread.UpdatedAt)
	}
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
			Intent: func(m Model) (Model, tea.Cmd) {
				return m.startDraft(project.ID)
			},
		})
	}
	return items
}
