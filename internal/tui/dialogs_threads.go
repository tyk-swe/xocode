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
	"github.com/tyk-swe/xocode/internal/tui/dock"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const (
	categoryPinned   = "Pinned"
	categoryActive   = "Active"
	categoryWorking  = "Working"
	categorySnoozed  = "Snoozed"
	categoryToday    = "Today"
	categorySettled  = "Settled"
	categoryArchived = "Archived"
	categoryThreads  = "Threads"
	categoryProjects = "Projects"

	threadsTab           = "threads"
	projectsTab          = "projects"
	switcherWidth        = 110
	workingThreadsKey    = "working-threads:"
	threadGroupKeyPrefix = "thread-group:"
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
	return m.openSwitcher(threadsTab, "")
}

func (m Model) openOpen() (Model, tea.Cmd) {
	preferred := threadsTab
	if len(m.listedThreads(m.showArchived)) == 0 {
		preferred = projectsTab
	}
	return m.openSwitcher(preferred, "")
}

func (m Model) openSwitcher(preferredTab, query string) (Model, tea.Cmd) {
	tabs := func(Model) ([]dialog.Tab, string) {
		return []dialog.Tab{
			{Key: threadsTab, Label: "Threads"},
			{Key: projectsTab, Label: "Projects"},
		}, preferredTab
	}
	next, cmd := m.openList("Switch", switcherWidth, listSource{
		search:          true,
		multiSelect:     true,
		multiSelectTabs: []string{threadsTab},
		domains:         domainThreads | domainThreadProj | domainSearch | domainTheme,
		key:             func(m Model) any { return m.canUndo() },
		items:           Model.switcherItems,
		typed:           Model.searchHits,
		note:            Model.searchNotice,
		empty:           "No threads or projects",
		tabs:            tabs,
		actions:         Model.threadActions,
	})
	top := len(next.dialogs) - 1
	l := next.dialogs[top].(listDialog)
	l.Select = l.WithQuery(query)
	next.dialogs[top] = l
	if healthCmd := next.loadAllProjectsHealthCmd(next.projects); healthCmd != nil {
		return next, tea.Batch(cmd, healthCmd)
	}
	return next, cmd
}

func (m Model) threadActions() []dialog.Action[intent] {
	tab := []string{threadsTab}
	onThread := func(key, label string, act func(Model, domain.ThreadID) (Model, tea.Cmd)) dialog.Action[intent] {
		action := keyAction(key, label, false, func(m Model, selected string) (Model, tea.Cmd) {
			id := domain.ThreadID(selected)
			if selected == "" {
				return m, nil
			}
			if _, ok := m.findThread(id); !ok {
				return m, nil
			}
			return act(m, id)
		})
		action.Tabs = tab
		return action
	}
	move := func(key, label string, direction domain.ThreadMoveDirection) dialog.Action[intent] {
		action := onThread(key, label, func(m Model, id domain.ThreadID) (Model, tea.Cmd) {
			return m, m.actionCmd("", true, func(ctx context.Context, b Backend) error {
				return b.MoveThread(ctx, id, direction)
			})
		})
		action.Unfiltered = true
		action.Hidden = m.groupThreads
		return action
	}
	matches := onThread(keymap.DialogMatches, "matches", Model.openMatches)
	matches.RequireQuery = true

	project := toggleAction(keymap.DialogFilterProject, "project", m.searchProject, func(m Model) (Model, tea.Cmd) {
		m.searchProject = !m.searchProject
		m.bumpDomain(domainSearch)
		return m, nil
	})
	project.Tabs = tab

	tagsLabel := "hide tags"
	if len(m.hiddenTags) > 0 {
		tagsLabel = fmt.Sprintf("hidden:%d", len(m.hiddenTags))
	}
	tags := modelAction(keymap.DialogFilterTags, tagsLabel, Model.openHiddenTagsFilter)
	tags.Tabs = tab

	archived := toggleAction(keymap.DialogToggleArchived, "archived", m.showArchived, func(m Model) (Model, tea.Cmd) {
		m.showArchived = !m.showArchived
		m.bumpDomain(domainThreads)
		return m, nil
	})
	archived.Tabs = tab

	group := toggleAction(keymap.DialogToggleGroup, "group", m.groupThreads, func(m Model) (Model, tea.Cmd) {
		m.groupThreads = !m.groupThreads
		m.bumpDomain(domainThreads)
		return m, nil
	})
	group.Tabs = tab

	undo := modelAction(keymap.DialogUndo, "undo", Model.undoThreadChange)
	undo.Hidden = !m.canUndo()
	undo.Tabs = tab

	relocate := keyAction(keymap.DialogRelocate, "relocate", false, func(m Model, selected string) (Model, tea.Cmd) {
		id := domain.ProjectID(strings.TrimPrefix(selected, "relocate:"))
		if m.findProject(id) == nil {
			return m, nil
		}
		return m.openRelocateProject(id)
	})
	relocate.Tabs = []string{projectsTab}

	actions := onThread(keymap.DialogActions, "actions", Model.openThreadActions)
	actions.MultiIntent = func(selected []string) intent {
		keys := slices.Clone(selected)
		return func(m Model) (Model, tea.Cmd) {
			return m.openSelectedThreadActions(keys)
		}
	}

	return []dialog.Action[intent]{
		actions,
		matches,
		move(keymap.DialogMoveUp, "move", domain.ThreadMoveUp),
		move(keymap.DialogMoveDown, "", domain.ThreadMoveDown),
		project,
		tags,
		archived,
		group,
		undo,
		relocate,
	}
}

type bulkThreadAction struct {
	key         string
	title       string
	description string
	verb        string
	threadIDs   []domain.ThreadID
	setValue    bool
	inboxAction domain.CommandType
	flag        threadFlag
	isInbox     bool
	isDelete    bool
}

type bulkThreadActions struct {
	selected []domain.ThreadID
	pin      *bulkThreadAction
	settle   *bulkThreadAction
	archive  *bulkThreadAction
	read     *bulkThreadAction
	delete   *bulkThreadAction
}

func (b bulkThreadActions) list() []bulkThreadAction {
	var out []bulkThreadAction
	for _, act := range []*bulkThreadAction{b.pin, b.settle, b.archive, b.read, b.delete} {
		if act != nil && len(act.threadIDs) > 0 {
			out = append(out, *act)
		}
	}
	return out
}

func threadCountLabel(n int) string {
	if n == 1 {
		return "1 thread"
	}
	return fmt.Sprintf("%d threads", n)
}

func resolveBulkThreadActions(threads []domain.ThreadShell, unread map[domain.ThreadID]bool) bulkThreadActions {
	if len(threads) == 0 {
		return bulkThreadActions{}
	}
	allIDs := make([]domain.ThreadID, 0, len(threads))
	var unpinnedIDs, pinnedIDs []domain.ThreadID
	var unsettledIDs, settledIDs []domain.ThreadID
	var unarchivedIDs, archivedIDs []domain.ThreadID
	var unreadIDs, readIDs []domain.ThreadID

	for _, t := range threads {
		allIDs = append(allIDs, t.ID)
		if t.Pinned {
			pinnedIDs = append(pinnedIDs, t.ID)
		} else {
			unpinnedIDs = append(unpinnedIDs, t.ID)
		}
		if t.Settled {
			settledIDs = append(settledIDs, t.ID)
		} else {
			unsettledIDs = append(unsettledIDs, t.ID)
		}
		if t.ArchivedAt != nil {
			archivedIDs = append(archivedIDs, t.ID)
		} else {
			unarchivedIDs = append(unarchivedIDs, t.ID)
		}
		if unread[t.ID] {
			unreadIDs = append(unreadIDs, t.ID)
		} else {
			readIDs = append(readIDs, t.ID)
		}
	}

	plan := bulkThreadActions{selected: allIDs}

	if len(unpinnedIDs) > 0 {
		plan.pin = &bulkThreadAction{
			key:         "pin",
			title:       fmt.Sprintf("Pin %s", threadCountLabel(len(unpinnedIDs))),
			description: "Keep selected threads at the top",
			verb:        "Pinned",
			threadIDs:   unpinnedIDs,
			flag:        flagPinned,
			setValue:    true,
		}
	} else if len(pinnedIDs) > 0 {
		plan.pin = &bulkThreadAction{
			key:         "pin",
			title:       fmt.Sprintf("Unpin %s", threadCountLabel(len(pinnedIDs))),
			description: "Remove selected threads from pinned",
			verb:        "Unpinned",
			threadIDs:   pinnedIDs,
			flag:        flagPinned,
			setValue:    false,
		}
	}

	if len(unsettledIDs) > 0 {
		plan.settle = &bulkThreadAction{
			key:         "settle",
			title:       fmt.Sprintf("Settle %s", threadCountLabel(len(unsettledIDs))),
			description: "Move selected threads to settled",
			verb:        "Settled",
			threadIDs:   unsettledIDs,
			flag:        flagSettled,
			setValue:    true,
		}
	} else if len(settledIDs) > 0 {
		plan.settle = &bulkThreadAction{
			key:         "settle",
			title:       fmt.Sprintf("Reactivate %s", threadCountLabel(len(settledIDs))),
			description: "Move selected threads back to active",
			verb:        "Reactivated",
			threadIDs:   settledIDs,
			flag:        flagSettled,
			setValue:    false,
		}
	}

	if len(unarchivedIDs) > 0 {
		plan.archive = &bulkThreadAction{
			key:         "archive",
			title:       fmt.Sprintf("Archive %s", threadCountLabel(len(unarchivedIDs))),
			description: "Hide selected threads from the main list",
			verb:        "Archived",
			threadIDs:   unarchivedIDs,
			flag:        flagArchived,
			setValue:    true,
		}
	} else if len(archivedIDs) > 0 {
		plan.archive = &bulkThreadAction{
			key:         "archive",
			title:       fmt.Sprintf("Unarchive %s", threadCountLabel(len(archivedIDs))),
			description: "Restore selected threads to the main list",
			verb:        "Unarchived",
			threadIDs:   archivedIDs,
			flag:        flagArchived,
			setValue:    false,
		}
	}

	if len(unreadIDs) > 0 {
		plan.read = &bulkThreadAction{
			key:         "read",
			title:       fmt.Sprintf("Mark %s read", threadCountLabel(len(unreadIDs))),
			description: "Clear inbox unread indicator",
			verb:        "Marked read",
			threadIDs:   unreadIDs,
			isInbox:     true,
			inboxAction: domain.CmdThreadReadMark,
		}
	} else if len(readIDs) > 0 {
		plan.read = &bulkThreadAction{
			key:         "read",
			title:       fmt.Sprintf("Mark %s unread", threadCountLabel(len(readIDs))),
			description: "Mark selected threads as unread",
			verb:        "Marked unread",
			threadIDs:   readIDs,
			isInbox:     true,
			inboxAction: domain.CmdThreadMarkUnread,
		}
	}

	plan.delete = &bulkThreadAction{
		key:         "delete",
		title:       fmt.Sprintf("Delete %s", threadCountLabel(len(allIDs))),
		description: "Remove threads, checkpoints and worktrees",
		verb:        "Deleted",
		threadIDs:   allIDs,
		isDelete:    true,
	}

	return plan
}

func (m Model) openSelectedThreadActions(selectedKeys []string) (Model, tea.Cmd) {
	ids := make([]domain.ThreadID, 0, len(selectedKeys))
	seen := make(map[domain.ThreadID]struct{}, len(selectedKeys))
	for _, key := range selectedKeys {
		id := domain.ThreadID(key)
		if _, dup := seen[id]; dup {
			continue
		}
		if _, ok := m.findThread(id); !ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return m, nil
	}
	if len(ids) == 1 {
		return m.openThreadActions(ids[0])
	}
	return m.openBulkThreadActions(ids)
}

func (m Model) resolveSelectedThreads(ids []domain.ThreadID) []domain.ThreadShell {
	threads := make([]domain.ThreadShell, 0, len(ids))
	for _, id := range ids {
		if thread, ok := m.findThread(id); ok {
			threads = append(threads, thread)
		}
	}
	return threads
}

func (m Model) openBulkThreadActions(ids []domain.ThreadID) (Model, tea.Cmd) {
	targetIDs := slices.Clone(ids)
	if len(m.resolveSelectedThreads(targetIDs)) == 0 {
		return m, nil
	}
	return m.openList("Thread actions", dialog.Medium, listSource{
		domains: domainThreads | domainThreadProj,
		note: func(m Model) string {
			count := len(m.resolveSelectedThreads(targetIDs))
			return fmt.Sprintf("%s selected", threadCountLabel(count))
		},
		items: func(m Model) []dialog.Item[intent] {
			threads := m.resolveSelectedThreads(targetIDs)
			if len(threads) == 0 {
				return nil
			}
			plan := resolveBulkThreadActions(threads, m.unread)
			actions := plan.list()
			items := make([]dialog.Item[intent], 0, len(actions))
			for _, act := range actions {
				action := act
				item := dialog.Item[intent]{
					Key:         action.key,
					Title:       action.title,
					Description: action.description,
					Hint:        threadCountLabel(len(action.threadIDs)),
				}
				if action.isDelete {
					item.KeepOpen = true
					item.Intent = func(m Model) (Model, tea.Cmd) {
						return m.openBulkDeleteThreads(action.threadIDs)
					}
				} else {
					item.Intent = func(m Model) (Model, tea.Cmd) {
						return m.runBulkThreadAction(action)
					}
				}
				items = append(items, item)
			}
			return items
		},
	})
}

func (m Model) openBulkDeleteThreads(ids []domain.ThreadID) (Model, tea.Cmd) {
	targets := slices.Clone(ids)
	count := len(targets)
	if count == 0 {
		return m, nil
	}
	confirm := dialog.NewConfirm(
		m.palette,
		fmt.Sprintf("Delete %s?", threadCountLabel(count)),
		fmt.Sprintf("Permanently delete %d selected threads and remove their saved checkpoints and worktrees? This cannot be undone.", count),
		dialog.Medium,
		[]dialog.ConfirmOption[intent]{
			{Label: "Keep threads", Intent: func(m Model) (Model, tea.Cmd) { return m, nil }},
			{
				Label:       fmt.Sprintf("Delete %s", threadCountLabel(count)),
				Hint:        "cannot undo",
				Destructive: true,
				Intent: func(m Model) (Model, tea.Cmd) {
					if len(m.dialogs) > 0 && m.dialogs[len(m.dialogs)-1].Title() == "Thread actions" {
						m = m.popDialog()
					}
					return m.runBulkThreadAction(bulkThreadAction{
						verb:      "Deleted",
						threadIDs: targets,
						isDelete:  true,
					})
				},
			},
		},
	)
	return m.pushDialog(confirm), nil
}

func (m Model) clearSwitcherSelection() Model {
	if len(m.dialogs) == 0 {
		return m
	}
	var updated []dialog.Dialog[intent]
	for i, d := range m.dialogs {
		list, ok := d.(listDialog)
		if !ok || !list.source.multiSelect || list.SelectedCount() == 0 {
			continue
		}
		if updated == nil {
			updated = slices.Clone(m.dialogs)
		}
		list.Select = list.ClearSelection()
		updated[i] = list
	}
	if updated != nil {
		m.dialogs = updated
	}
	return m
}

func (m Model) runBulkThreadAction(action bulkThreadAction) (Model, tea.Cmd) {
	m = m.clearSwitcherSelection()
	targets := slices.Clone(action.threadIDs)
	if len(targets) == 0 {
		return m, nil
	}
	return m, m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		succeeded := make([]domain.ThreadID, 0, len(targets))
		var failed []bulkThreadFailure
		for _, id := range targets {
			var err error
			switch {
			case action.isDelete:
				_, err = b.Dispatch(ctx, choices.DeleteThread(id))
			case action.isInbox:
				_, err = b.ChangeInbox(ctx, domain.ThreadInboxInput{ThreadID: id, Action: action.inboxAction})
			case action.flag == flagPinned:
				_, err = b.Dispatch(ctx, domain.ThreadPinSetCommand{
					BaseCommand: domain.NewBaseCommand(id, domain.CmdThreadPinSet),
					Pinned:      action.setValue,
				})
			case action.flag == flagSettled:
				_, err = b.Dispatch(ctx, choices.SetSettled(id, action.setValue))
			case action.flag == flagArchived:
				_, err = b.Dispatch(ctx, choices.SetArchived(id, action.setValue))
			}
			if err != nil {
				failed = append(failed, bulkThreadFailure{threadID: id, err: err})
				continue
			}
			succeeded = append(succeeded, id)
		}
		return bulkThreadActionMsg{
			verb:      action.verb,
			deleted:   action.isDelete,
			succeeded: succeeded,
			failed:    failed,
		}
	})
}

func (m Model) finishBulkThreadAction(msg bulkThreadActionMsg) (Model, tea.Cmd) {
	var cmds []tea.Cmd
	if msg.deleted {
		activeDeleted := false
		for _, id := range msg.succeeded {
			m.removeThread(id)
			if m.activeThreadID == id {
				activeDeleted = true
			}
		}
		if activeDeleted {
			var draft tea.Cmd
			m, draft = m.startDraft(m.activeProjectID())
			if draft != nil {
				cmds = append(cmds, draft)
			}
		}
	}

	total := len(msg.succeeded) + len(msg.failed)
	if len(msg.failed) == 0 {
		cmds = append(cmds, m.setToast(toastSuccess, fmt.Sprintf("%s %s", msg.verb, threadCountLabel(len(msg.succeeded)))))
	} else {
		failedParts := make([]string, 0, len(msg.failed))
		for _, f := range msg.failed {
			failedParts = append(failedParts, fmt.Sprintf("%s (%s)", f.threadID, formatError(f.err)))
		}
		var text string
		if len(msg.succeeded) > 0 {
			succeededIDs := make([]string, len(msg.succeeded))
			for i, id := range msg.succeeded {
				succeededIDs[i] = string(id)
			}
			text = fmt.Sprintf("%s %d of %d threads (%s); failed: %s",
				msg.verb, len(msg.succeeded), total, strings.Join(succeededIDs, ", "), strings.Join(failedParts, ", "))
		} else {
			text = fmt.Sprintf("%s failed for %s: %s",
				msg.verb, threadCountLabel(len(msg.failed)), strings.Join(failedParts, ", "))
		}
		cmds = append(cmds, m.setToast(toastError, text))
	}

	cmds = append(cmds, m.loadSnapshotCmd())
	if m.activeThreadID != "" {
		cmds = append(cmds, m.loadThreadCmd(m.activeThreadID))
	}
	return m, tea.Batch(cmds...)
}

func (m Model) openThreadActions(id domain.ThreadID) (Model, tea.Cmd) {
	thread, ok := m.findThread(id)
	if !ok {
		return m, nil
	}
	title := oneLine(cmp.Or(thread.Title, string(id)))
	var prURL string
	next, cmd := m.openList("Thread actions", dialog.Medium, listSource{
		domains: domainThreads | domainThreadProj,
		note:    func(Model) string { return title },
		items: func(m Model) []dialog.Item[intent] {
			current, ok := m.findThread(id)
			if !ok {
				return nil
			}
			pinTitle := "Pin thread"
			if current.Pinned {
				pinTitle = "Unpin thread"
			}
			settleTitle := "Settle thread"
			if current.Settled {
				settleTitle = "Reactivate thread"
			}
			archiveTitle := "Archive thread"
			if current.ArchivedAt != nil {
				archiveTitle = "Unarchive thread"
			}
			readTitle, readCmd := "Mark unread", domain.CmdThreadMarkUnread
			if m.unread[id] {
				readTitle, readCmd = "Mark read", domain.CmdThreadReadMark
			}
			snooze := dialog.Item[intent]{Key: "snooze", Title: "Snooze thread", Intent: func(m Model) (Model, tea.Cmd) {
				return m.openSnooze(id)
			}}
			if current.IsSnoozed(m.now()) {
				snooze.Title = "Wake thread"
				snooze.Intent = func(m Model) (Model, tea.Cmd) { return m.changeInbox(id, domain.CmdThreadSnoozeSet, "") }
			}
			tagsDesc := "Add or remove thread tags"
			if len(current.Tags) > 0 {
				tagsDesc = formatThreadTags(current.Tags)
			}
			items := []dialog.Item[intent]{
				{Key: "rename", Title: "Rename thread", Description: "Edit the thread title", KeepOpen: true, Intent: func(m Model) (Model, tea.Cmd) { return m.openRename(id) }},
				{Key: "tags", Title: "Edit tags", Description: tagsDesc, KeepOpen: true, Intent: func(m Model) (Model, tea.Cmd) { return m.openEditTags(id) }},
				{Key: "pin", Title: pinTitle, Description: "Keep this thread at the top", Intent: func(m Model) (Model, tea.Cmd) { return m.toggleThreadFlag(flagPinned, id) }},
				{Key: "settle", Title: settleTitle, Description: "Move between active and settled", Intent: func(m Model) (Model, tea.Cmd) { return m.toggleThreadFlag(flagSettled, id) }},
				{Key: "archive", Title: archiveTitle, Description: "Hide or restore from the main list", Intent: func(m Model) (Model, tea.Cmd) { return m.toggleThreadFlag(flagArchived, id) }},
				{Key: "read", Title: readTitle, Description: "Update inbox unread indicator", Intent: func(m Model) (Model, tea.Cmd) { return m.changeInbox(id, readCmd, "") }},
				snooze,
				{Key: "copy-id", Title: "Copy thread ID", Description: string(id), Intent: func(m Model) (Model, tea.Cmd) { return m, m.copyToClipboard("thread ID", string(id)) }},
			}
			if url := prURL; url != "" {
				items = append(items, dialog.Item[intent]{Key: "copy-pr", Title: "Copy pull request link", Description: url, Intent: func(m Model) (Model, tea.Cmd) { return m, m.copyToClipboard("pull request link", url) }})
			}
			return append(items, dialog.Item[intent]{Key: "delete", Title: "Delete thread", Description: "Remove thread, checkpoints and worktree", KeepOpen: true, Intent: func(m Model) (Model, tea.Cmd) { return m.openDeleteThread(id) }})
		},
	})
	return next, tea.Batch(cmd, next.linkedPullRequestCmd(id, func(m Model, url string, _ error) (Model, tea.Cmd) {
		if url != "" {
			prURL = url
			m.bumpDomain(domainThreads)
		}
		return m, nil
	}))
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

func (m Model) openRelocateProject(projectID domain.ProjectID) (Model, tea.Cmd) {
	project := m.findProject(projectID)
	if project == nil {
		return m, m.setToast(toastError, "No active project to relocate")
	}
	initial := project.WorkspaceRoot
	if initial == "" {
		initial, _ = os.Getwd()
	}
	expectedMissing := ""
	if m.isProjectWorkspaceMissing(*project) {
		expectedMissing = project.WorkspaceRoot
	}
	hadRepoTrust := project.TrustedRepoScripts != nil
	hadWorkflowTrust := len(project.TrustedWorkflowTriggers) > 0
	oldRoot := project.WorkspaceRoot
	title := "Relocate project"
	if project.Title != "" {
		title = "Relocate " + oneLine(project.Title)
	}
	form, cmd := dialog.NewForm(m.palette, title, "relocate", []dialog.Field{
		{Label: "New directory", Value: initial, Placeholder: "/path/to/project"},
	}, func(values []string) intent {
		return func(m Model) (Model, tea.Cmd) {
			path := strings.TrimSpace(values[0])
			if path == "" {
				return m, nil
			}
			return m, m.relocateProjectCmd(project.ID, oldRoot, path, expectedMissing, hadRepoTrust, hadWorkflowTrust)
		}
	})
	return m.pushDialog(form), cmd
}

func (m Model) openDeleteThread(id domain.ThreadID) (Model, tea.Cmd) {
	title := string(id)
	if thread, ok := m.findThread(id); ok && thread.Title != "" {
		title = thread.Title
	}
	confirm := dialog.NewConfirm(m.palette, "Delete thread?", "Permanently delete \""+oneLine(title)+"\" and remove its saved checkpoints and worktree?", dialog.Medium, []dialog.ConfirmOption[intent]{
		{Label: "Keep thread", Intent: func(m Model) (Model, tea.Cmd) { return m, nil }},
		{Label: "Delete permanently", Hint: "cannot undo", Destructive: true, Intent: func(m Model) (Model, tea.Cmd) {
			if len(m.dialogs) > 0 && m.dialogs[len(m.dialogs)-1].Title() == "Thread actions" {
				m = m.popDialog()
			}
			return m, m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
				_, err := b.Dispatch(ctx, choices.DeleteThread(id))
				return threadDeletedMsg{threadID: id, err: err}
			})
		}},
	})
	return m.pushDialog(confirm), nil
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
			if len(m.dialogs) > 0 && m.dialogs[len(m.dialogs)-1].Title() == "Thread actions" {
				m = m.popDialog()
			}
			return m, m.renameThreadCmd(id, values[0])
		}
	})
	return m.pushDialog(form), cmd
}

func parseTagInput(raw string) ([]string, error) {
	if strings.ContainsAny(raw, "\r\n") {
		return nil, fmt.Errorf("thread tag must be a single line")
	}
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	candidates := make([]string, 0, len(parts))
	for _, part := range parts {
		if strings.TrimSpace(part) == "" {
			continue
		}
		candidates = append(candidates, part)
	}
	return domain.NormalizeThreadTags(candidates)
}

func formatThreadTags(tags []string) string {
	clean := domain.SanitizeStoredThreadTags(tags)
	if len(clean) == 0 {
		return ""
	}
	badges := make([]string, len(clean))
	for i, tag := range clean {
		badges[i] = "#" + tag
	}
	return strings.Join(badges, " ")
}

func (m Model) hiddenThreadIDs(extra ...domain.ThreadShell) map[domain.ThreadID]struct{} {
	if len(m.hiddenTags) == 0 {
		return nil
	}
	shells := make([]domain.ThreadShell, 0, len(m.threads)+len(m.archivedThreads)+len(extra))
	shells = append(shells, m.threads...)
	shells = append(shells, m.archivedThreads...)
	shells = append(shells, extra...)
	return domain.HiddenThreadIDs(shells, m.hiddenTags)
}

func (m Model) hiddenListedThreadCount() int {
	if len(m.hiddenTags) == 0 {
		return 0
	}
	hidden := m.hiddenThreadIDs()
	if len(hidden) == 0 {
		return 0
	}
	threads := m.triageOrderedThreads(m.showArchived)
	if m.searchProject {
		activeProject := m.activeProjectID()
		threads = slices.DeleteFunc(threads, func(t domain.ThreadShell) bool {
			return t.ProjectID != activeProject
		})
	}
	count := 0
	for _, t := range threads {
		if _, ok := hidden[t.ID]; ok {
			count++
		}
	}
	return count
}

func (m Model) allKnownTags() []string {
	seen := make(map[string]struct{})
	var tags []string
	addAll := func(raw []string) {
		for _, tag := range domain.SanitizeStoredThreadTags(raw) {
			if _, ok := seen[tag]; ok {
				continue
			}
			seen[tag] = struct{}{}
			tags = append(tags, tag)
		}
	}
	for i := range m.threads {
		addAll(m.threads[i].Tags)
	}
	for i := range m.archivedThreads {
		addAll(m.archivedThreads[i].Tags)
	}
	addAll(m.hiddenTags)
	slices.Sort(tags)
	return tags
}

func (m Model) setHiddenTags(tags []string) (Model, tea.Cmd) {
	previous := slices.Clone(m.hiddenTags)
	clean := domain.SanitizeStoredThreadTags(tags)
	m.hiddenTags = clean
	m.defaultConfig.TUI.HiddenTags = slices.Clone(clean)
	m.bumpDomain(domainThreads | domainSearch)
	if m.backend == nil {
		return m, nil
	}
	m.hiddenTagsSaveSeq++
	return m, m.saveHiddenTagsCmd(m.hiddenTagsSaveSeq, clean, previous)
}

func (m Model) toggleHiddenTag(tag string) (Model, tea.Cmd) {
	if idx := slices.Index(m.hiddenTags, tag); idx >= 0 {
		next := slices.Delete(slices.Clone(m.hiddenTags), idx, idx+1)
		return m.setHiddenTags(next)
	}
	next := append(slices.Clone(m.hiddenTags), tag)
	return m.setHiddenTags(next)
}

func (m Model) openEditTags(id domain.ThreadID) (Model, tea.Cmd) {
	thread, ok := m.findThread(id)
	if !ok {
		return m, m.setToast(toastError, "No active thread to tag")
	}
	form, cmd := dialog.NewForm(m.palette, "Edit tags", "save", []dialog.Field{
		{Label: "Tags", Value: strings.Join(domain.SanitizeStoredThreadTags(thread.Tags), ", "), Placeholder: "Comma-separated tags (e.g. auto, ci)"},
	}, func(values []string) intent {
		return func(m Model) (Model, tea.Cmd) {
			tags, err := parseTagInput(values[0])
			if err != nil {
				return m, m.setToast(toastError, formatError(err))
			}
			if len(m.dialogs) > 0 && m.dialogs[len(m.dialogs)-1].Title() == "Thread actions" {
				m = m.popDialog()
			}
			return m, m.updateThreadTagsCmd(id, tags)
		}
	})
	return m.pushDialog(form), cmd
}

func (m Model) openHiddenTagsFilter() (Model, tea.Cmd) {
	return m.openList("Hidden tags", dialog.Medium, listSource{
		domains: domainThreads | domainTheme,
		note: func(m Model) string {
			if len(m.hiddenTags) == 0 {
				return "Select a tag to hide matching threads and alerts"
			}
			return fmt.Sprintf("Hiding %s", formatThreadTags(m.hiddenTags))
		},
		empty: "No tags yet (edit a thread to add tags)",
		items: func(m Model) []dialog.Item[intent] {
			known := m.allKnownTags()
			items := make([]dialog.Item[intent], 0, len(known)+1)
			if len(m.hiddenTags) > 0 {
				items = append(items, dialog.Item[intent]{
					Key:         "action:show-all-tags",
					Title:       "Show all hidden tags",
					Description: "Clear all hidden-tag filters",
					Hint:        fmt.Sprintf("%d hidden", len(m.hiddenTags)),
					Intent:      func(m Model) (Model, tea.Cmd) { return m.setHiddenTags(nil) },
				})
			}
			allShells := make([]domain.ThreadShell, 0, len(m.threads)+len(m.archivedThreads))
			allShells = append(allShells, m.threads...)
			allShells = append(allShells, m.archivedThreads...)
			for _, tag := range known {
				tagName := tag
				hidden := slices.Contains(m.hiddenTags, tagName)
				affected := len(domain.HiddenThreadIDs(allShells, []string{tagName}))
				countDesc := fmt.Sprintf("%d threads", affected)
				if affected == 1 {
					countDesc = "1 thread"
				}
				item := dialog.Item[intent]{
					Key:         "tag:" + tagName,
					Title:       "#" + tagName,
					Description: countDesc,
					Hint:        "visible",
					KeepOpen:    true,
					Intent:      func(m Model) (Model, tea.Cmd) { return m.toggleHiddenTag(tagName) },
				}
				if hidden {
					item.Hint = "hidden"
					item.Marker = "●"
					item.MarkerColor = m.palette.Warning
				}
				items = append(items, item)
			}
			return items
		},
	})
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
		return 4, categoryArchived
	case t.Settled:
		return 3, categorySettled
	case t.Pinned:
		return 0, categoryPinned
	case isWorkingThread(t):
		return 2, categoryWorking
	default:
		return 1, ""
	}
}

func (m Model) workingThreadsToggleItem(count int) dialog.Item[intent] {
	hint := "▸"
	if m.expandWorkingThreads {
		hint = "▾"
	}
	return dialog.Item[intent]{
		Key:           workingThreadsKey,
		Category:      categoryWorking,
		Title:         fmt.Sprintf("Working (%d)", count),
		Hint:          hint,
		BrowseOnly:    true,
		KeepOpen:      true,
		NoMultiSelect: true,
		Intent: func(m Model) (Model, tea.Cmd) {
			m.expandWorkingThreads = !m.expandWorkingThreads
			m.bumpDomain(domainThreads)
			return m, nil
		},
	}
}

func (m Model) threadGroupToggleItem(group domain.ThreadGroup, category string, count int) dialog.Item[intent] {
	collapsed := m.isThreadGroupCollapsed(group.ID)
	hint := "▾"
	if collapsed {
		hint = "▸"
	}
	groupID := group.ID
	return dialog.Item[intent]{
		Key:           threadGroupKeyPrefix + groupID,
		Category:      category,
		Title:         fmt.Sprintf("%s (%d)", oneLine(domain.NormalizeThreadGroupTitle(group.Title)), count),
		Hint:          hint,
		BrowseOnly:    true,
		KeepOpen:      true,
		NoMultiSelect: true,
		Intent: func(m Model) (Model, tea.Cmd) {
			m.toggleThreadGroup(groupID)
			return m, nil
		},
	}
}

func (m Model) appendThreadEntries(items []dialog.Item[intent], entries []threadListEntry, categoryFor func(domain.ThreadShell) string, detailFor func(domain.ThreadShell) string, forceSearchOnly bool) []dialog.Item[intent] {
	for _, entry := range entries {
		if entry.group == nil {
			thread := entry.threads[0]
			item := m.threadItem(thread, categoryFor(thread), detailFor(thread))
			if forceSearchOnly {
				item.SearchOnly = true
			}
			items = append(items, item)
			continue
		}
		cat := categoryFor(entry.threads[0])
		if !forceSearchOnly {
			items = append(items, m.threadGroupToggleItem(*entry.group, cat, len(entry.threads)))
		}
		collapsed := forceSearchOnly || m.isThreadGroupCollapsed(entry.group.ID)
		for _, thread := range entry.threads {
			item := m.threadItem(thread, cat, detailFor(thread))
			item.Title = "  " + item.Title
			if collapsed {
				item.SearchOnly = true
			}
			items = append(items, item)
		}
	}
	return items
}

func (m Model) threadItems() []dialog.Item[intent] {
	threads := m.triageOrderedThreads(m.showArchived)
	if hidden := m.hiddenThreadIDs(); len(hidden) > 0 {
		threads = slices.DeleteFunc(threads, func(t domain.ThreadShell) bool {
			_, ok := hidden[t.ID]
			return ok
		})
	}
	if m.searchProject {
		activeProject := m.activeProjectID()
		threads = slices.DeleteFunc(threads, func(t domain.ThreadShell) bool {
			return t.ProjectID != activeProject
		})
	}
	var snoozed []dialog.Item[intent]
	now := m.now()
	for _, thread := range threads {
		if deferredThread(thread, now) {
			snoozed = append(snoozed, m.threadItem(thread, categorySnoozed, m.projectTitle(thread.ProjectID)))
		}
	}
	if len(snoozed) > 0 {
		threads = slices.DeleteFunc(threads, func(t domain.ThreadShell) bool {
			return deferredThread(t, now)
		})
	}
	return append(m.visibleThreadItems(threads), snoozed...)
}

func (m Model) visibleThreadItems(threads []domain.ThreadShell) []dialog.Item[intent] {
	if m.groupThreads {
		return m.groupedThreadItems(threads)
	}
	arranged := slices.ContainsFunc(threads, func(t domain.ThreadShell) bool {
		return !t.Pinned && t.ManualOrder != 0
	})
	hasWorking := slices.ContainsFunc(threads, func(t domain.ThreadShell) bool {
		rank, _ := threadStateRank(t)
		return rank == 2
	})
	hasAttention := slices.ContainsFunc(threads, func(t domain.ThreadShell) bool {
		rank, _ := threadStateRank(t)
		return rank == 1 && (t.PendingRuntimeRequest != nil || m.unread[t.ID])
	})
	category := func(t domain.ThreadShell) string {
		if _, state := threadStateRank(t); state != "" {
			return state
		}
		if arranged || hasWorking || hasAttention {
			return categoryActive
		}
		return m.dayLabel(t.UpdatedAt)
	}
	var workingCount int
	for _, thread := range threads {
		if rank, _ := threadStateRank(thread); rank == 2 {
			workingCount++
		}
	}
	entries := groupTriageEntries(threads)
	items := make([]dialog.Item[intent], 0, len(threads)+len(entries)+1)
	workingToggleInserted := false
	detail := func(t domain.ThreadShell) string { return m.projectTitle(t.ProjectID) }
	for _, entry := range entries {
		rank, _ := threadStateRank(entry.threads[0])
		if rank == 2 {
			if !workingToggleInserted {
				items = append(items, m.workingThreadsToggleItem(workingCount))
				workingToggleInserted = true
			}
			items = m.appendThreadEntries(items, []threadListEntry{entry}, func(domain.ThreadShell) string { return categoryWorking }, detail, !m.expandWorkingThreads)
			continue
		}
		items = m.appendThreadEntries(items, []threadListEntry{entry}, category, detail, false)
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
	entries := groupTriageEntries(threads)
	items := make([]dialog.Item[intent], 0, len(threads)+len(entries))
	return m.appendThreadEntries(
		items,
		entries,
		func(t domain.ThreadShell) string { return m.projectTitle(t.ProjectID) },
		func(t domain.ThreadShell) string {
			_, state := threadStateRank(t)
			return strings.ToLower(state)
		},
		false,
	)
}

func (m Model) threadHasDraft(thread domain.ThreadShell) bool {
	if thread.ID == m.activeThreadID {
		if !m.composer.Empty() || m.freshContext || m.editingQueuedRunID != "" {
			return true
		}
		if q, ok := m.prompt.(dock.Question); ok && q.HasDraft() {
			return true
		}
	}
	if saved, ok := m.threadDrafts[thread.ID]; ok && (!saved.draft.Empty() || saved.freshContext || saved.editingRun != "") {
		return true
	}
	if thread.PendingRuntimeRequest != nil {
		if q, ok := m.questionDrafts[thread.PendingRuntimeRequest.ID]; ok && q.HasDraft() {
			return true
		}
		if _, ok := m.savedQuestionDrafts[thread.PendingRuntimeRequest.ID]; ok {
			return true
		}
	}
	for _, q := range m.questionDrafts {
		if q.ThreadID() == thread.ID && q.HasDraft() {
			return true
		}
	}
	for _, snap := range m.savedQuestionDrafts {
		if snap.ThreadID == thread.ID {
			return true
		}
	}
	return false
}

func (m Model) threadItem(thread domain.ThreadShell, category, detail string) dialog.Item[intent] {
	parts := make([]string, 0, 4)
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
	if tagBadges := formatThreadTags(thread.Tags); tagBadges != "" {
		parts = append(parts, tagBadges)
	}
	hasDraft := m.threadHasDraft(thread)
	if hasDraft {
		parts = append(parts, "draft")
	}
	keywords := []string{
		string(thread.ID), m.projectTitle(thread.ProjectID), thread.Branch,
		string(thread.ProviderInstanceID), thread.ModelSelection.Model,
		strings.Join(domain.SanitizeStoredThreadTags(thread.Tags), " "),
	}
	if hasDraft {
		keywords = append(keywords, "draft")
	}
	item := dialog.Item[intent]{
		Key:         string(thread.ID),
		Category:    category,
		Title:       cmp.Or(thread.Title, string(thread.ID)),
		Description: strings.Join(parts, " · "),
		Keywords:    strings.Join(keywords, " "),
		Hint:        m.threadHint(thread),
		Current:     thread.ID == m.activeThreadID,
		Intent:      func(m Model) (Model, tea.Cmd) { return m.selectThread(thread.ID) },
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

func (m Model) switcherItems() []dialog.Item[intent] {
	threads := m.searchThreads()
	for i := range threads {
		threads[i].Tabs = []string{threadsTab}
	}
	return append(threads, m.projectItems()...)
}

func (m Model) projectItems() []dialog.Item[intent] {
	tab := []string{projectsTab}
	var items []dialog.Item[intent]
	for _, project := range m.projects {
		if project.Scratch {
			continue
		}
		if project.ArchivedAt != nil || project.DeletedAt != nil {
			continue
		}
		missing := m.isProjectWorkspaceMissing(project)
		item := dialog.Item[intent]{
			Key:         string(project.ID),
			Tabs:        tab,
			Title:       cmp.Or(project.Title, string(project.ID)),
			Description: project.WorkspaceRoot,
			Keywords:    "project " + project.WorkspaceRoot,
			Hint:        "new thread",
			Current:     m.draftMode && project.ID == m.activeProjectID(),
			Intent:      func(m Model) (Model, tea.Cmd) { return m.startDraft(project.ID) },
		}
		if missing {
			item.Marker = "△"
			item.MarkerColor = m.palette.Warning
			item.Description = "missing · " + project.WorkspaceRoot
			item.Keywords = "project missing unreachable relocate " + project.WorkspaceRoot
			item.Hint = "missing · " + keymap.DialogRelocate + " relocate"
		}
		items = append(items, item)
		if missing {
			projectID := project.ID
			projectName := cmp.Or(project.Title, string(project.ID))
			items = append(items, dialog.Item[intent]{
				Key:         "relocate:" + string(projectID),
				Tabs:        tab,
				Title:       "Relocate " + projectName + "…",
				Description: "Update moved directory for " + project.WorkspaceRoot,
				Keywords:    "project relocate missing " + projectName + " " + project.WorkspaceRoot,
				Hint:        "/project relocate",
				Marker:      "↳",
				MarkerColor: m.palette.Warning,
				KeepOpen:    true,
				Intent:      func(m Model) (Model, tea.Cmd) { return m.openRelocateProject(projectID) },
			})
		}
	}
	if cwd, err := os.Getwd(); err == nil && cwd != "" {
		cleanCwd := filepath.Clean(cwd)
		registered := slices.ContainsFunc(m.projects, func(p domain.Project) bool {
			return p.ArchivedAt == nil && p.DeletedAt == nil && filepath.Clean(p.WorkspaceRoot) == cleanCwd
		})
		if !registered {
			items = append(items, dialog.Item[intent]{
				Key:         "action:register-cwd",
				Tabs:        tab,
				Title:       "Register current directory",
				Description: cleanCwd,
				Keywords:    "project register add",
				Hint:        "add project",
				Intent:      func(m Model) (Model, tea.Cmd) { return m, m.addProjectCmd(cleanCwd) },
			})
		}
	}
	items = append(items, dialog.Item[intent]{
		Key:      "action:add-project",
		Tabs:     tab,
		Title:    "Add project directory…",
		Keywords: "project add",
		Hint:     "/project add",
		KeepOpen: true,
		Intent:   func(m Model) (Model, tea.Cmd) { return m.openAddProject() },
	})
	return items
}

func (m Model) changeInbox(id domain.ThreadID, action domain.CommandType, until string) (Model, tea.Cmd) {
	input := domain.ThreadInboxInput{ThreadID: id, Action: action, Until: until}
	var undo func(Model) tea.Cmd
	notice := "Thread updated"
	if action == domain.CmdThreadSnoozeSet {
		thread, ok := m.findThread(id)
		if !ok {
			return m, m.setToast(toastError, "No active thread")
		}
		notice = "Thread snoozed"
		if until == "" {
			notice = "Thread awake"
		}
		notice += " · ctrl+z to undo"
		undo = func(m Model) tea.Cmd {
			previous := domain.ThreadInboxInput{ThreadID: id, Action: action}
			if thread.IsSnoozed(m.now()) {
				previous.Until = thread.SnoozedUntil.Format(time.RFC3339Nano)
			}
			return m.actionCmd("Undone", true, func(ctx context.Context, b Backend) error {
				_, err := b.ChangeInbox(ctx, previous)
				return err
			})
		}
	}
	return m, m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		_, err := b.ChangeInbox(ctx, input)
		return actionResultMsg{notice: notice, err: err, reload: true, undo: undo}
	})
}

func (m Model) snoozeUntilReset() (Model, tea.Cmd) {
	if m.activeProj != nil && m.activeProj.Thread.ID == m.activeThreadID {
		if _, resetAt, ok := m.activeProj.UsageLimitReset(); ok && resetAt.After(m.now()) {
			return m.changeInbox(m.activeThreadID, domain.CmdThreadSnoozeSet, resetAt.Format(time.RFC3339Nano))
		}
	}
	return m, m.setToast(toastError, "No upcoming usage limit reset for this thread")
}

func (m Model) openSnooze(id domain.ThreadID) (Model, tea.Cmd) {
	f, cmd := dialog.NewForm(m.palette, "Snooze thread", "snooze", []dialog.Field{{Label: "Until", Placeholder: "e.g. 30m, 2h, or 2026-01-15T09:00:00Z", Required: true}}, func(v []string) intent {
		return func(m Model) (Model, tea.Cmd) { return m.changeInbox(id, domain.CmdThreadSnoozeSet, v[0]) }
	})
	return m.pushDialog(f), cmd
}
