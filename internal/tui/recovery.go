package tui

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const maxRecoveryEntries = 50

type recoveryOutcome uint8

const (
	recoveryNone recoveryOutcome = iota
	recoveryRestored
	recoveryStashed
	recoveryQueued
)

type recoveryKind uint8

const (
	recoveryKindOperation recoveryKind = iota
	recoveryKindDraft
	recoveryKindRollback
)

type recoveryItem struct {
	id          uint64
	at          time.Time
	kind        recoveryKind
	title       string
	target      string
	errText     string
	detail      string
	actionLabel string
	restore     intent
	retry       intent
}

func recoverySuffix(outcome recoveryOutcome) string {
	switch outcome {
	case recoveryRestored:
		return " · draft restored"
	case recoveryStashed:
		return " · draft stashed"
	case recoveryQueued:
		return " · saved to /recover"
	default:
		return ""
	}
}

func (m Model) threadTitle(id domain.ThreadID) string {
	if id == "" {
		return ""
	}
	if m.activeProj != nil && m.activeProj.Thread.ID == id {
		return cmp.Or(strings.TrimSpace(m.activeProj.Thread.Title), string(id))
	}
	if sh, ok := m.findThread(id); ok {
		return cmp.Or(strings.TrimSpace(sh.Title), string(id))
	}
	return string(id)
}

func (m Model) enqueueRecovery(item recoveryItem) Model {
	m.recoverySeq++
	item.id = m.recoverySeq
	if item.at.IsZero() {
		if m.now != nil {
			item.at = m.now()
		} else {
			item.at = time.Now()
		}
	}
	item.title = strings.TrimSpace(ui.Sanitize(item.title))
	item.target = strings.TrimSpace(ui.Sanitize(item.target))
	item.errText = strings.TrimSpace(ui.SanitizeText(item.errText))
	if item.detail == "" {
		item.detail = item.errText
	}
	next := append(slices.Clip(m.recoveryQueue), item)
	if len(next) > maxRecoveryEntries {
		next = append([]recoveryItem(nil), next[len(next)-maxRecoveryEntries:]...)
	}
	m.recoveryQueue = next
	m.bumpDomain(domainRecovery)
	return m
}

func (m Model) dismissRecovery(id uint64) Model {
	idx := slices.IndexFunc(m.recoveryQueue, func(item recoveryItem) bool { return item.id == id })
	if idx < 0 {
		return m
	}
	m.recoveryQueue = slices.Delete(slices.Clone(m.recoveryQueue), idx, idx+1)
	m.bumpDomain(domainRecovery)
	return m
}

func (m Model) recoveryItemByID(id uint64) (recoveryItem, bool) {
	idx := slices.IndexFunc(m.recoveryQueue, func(item recoveryItem) bool { return item.id == id })
	if idx < 0 {
		return recoveryItem{}, false
	}
	return m.recoveryQueue[idx], true
}

func (m Model) enqueueDraftRecovery(lost restore, err error) Model {
	title := "Unsent prompt"
	target := ""
	if lost.origin.thread != "" {
		target = cmp.Or(m.threadTitle(lost.origin.thread), lost.label)
	} else {
		title = "New thread draft"
		target = cmp.Or(lost.label, firstLinePreview(lost.draft.Text(), 48))
	}
	errText := formatError(err)
	var detailLines []string
	if target != "" {
		detailLines = append(detailLines, "Target: "+target)
	}
	if errText != "" {
		detailLines = append(detailLines, "Error: "+errText)
	}
	if text := strings.TrimSpace(lost.draft.Text()); text != "" {
		detailLines = append(detailLines, "", text)
	}
	if files := lost.draft.Files(); len(files) > 0 {
		detailLines = append(detailLines, "", "Attachments: "+strings.Join(files, ", "))
	}
	saved := lost
	return m.enqueueRecovery(recoveryItem{
		kind:        recoveryKindDraft,
		title:       title,
		target:      target,
		errText:     errText,
		detail:      strings.Join(detailLines, "\n"),
		actionLabel: "restore",
		restore: func(m Model) (Model, tea.Cmd) {
			return m.restoreRecoveredDraft(saved)
		},
	})
}

func (m Model) keepDisplacedDraft(saved restore) Model {
	if saved.draft.Empty() {
		return m
	}
	if saved.editingRun != "" || saved.freshContext {
		saved.origin, saved.hasOrigin = m.origin(), true
		return m.enqueueDraftRecovery(saved, nil)
	}
	m.composer = m.composer.WithStashed(saved.draft)
	return m
}

func (m Model) restoreRecoveredDraft(lost restore) (Model, tea.Cmd) {
	if lost.draft.Empty() {
		return m, nil
	}
	if lost.origin.thread != "" {
		var switchCmd tea.Cmd
		if m.activeThreadID != lost.origin.thread {
			m, switchCmd = m.selectThread(lost.origin.thread)
		}
		if parked, ok := m.threadDrafts[lost.origin.thread]; ok {
			m = m.withoutThreadDraft(lost.origin.thread).keepDisplacedDraft(parked)
		}
		m = m.keepDisplacedDraft(m.currentDraft())
		m.freshContext = lost.freshContext
		m.editingQueuedRunID, m.editingAttachmentIDs = lost.editingRun, lost.editingAttachmentIDs
		m = m.withComposer(m.composer.Restore(lost.draft))
		label := cmp.Or(m.threadTitle(lost.origin.thread), lost.label)
		notice := "Restored draft"
		if label != "" {
			notice = "Restored draft for " + oneLine(label)
		}
		return m, tea.Batch(switchCmd, m.setToast(toastInfo, notice))
	}
	var draftCmd tea.Cmd
	if !m.draftMode {
		m, draftCmd = m.startDraft(m.activeProjectID())
		m = m.withComposer(m.composer.Restore(lost.draft))
	} else {
		m = m.withComposer(m.composer.StashDraft().Restore(lost.draft))
	}
	return m, tea.Batch(draftCmd, m.setToast(toastInfo, "Restored draft into composer"))
}

func parseRecoveryID(key string) (uint64, bool) {
	id, err := strconv.ParseUint(key, 10, 64)
	return id, err == nil
}

func (m Model) openRecoveryQueue() (Model, tea.Cmd) {
	if len(m.recoveryQueue) == 0 {
		return m, m.setToast(toastInfo, "No recovery items")
	}
	onItem := func(key, label string, act func(Model, recoveryItem) (Model, tea.Cmd)) dialog.Action[intent] {
		return keyAction(key, label, false, func(m Model, selected string) (Model, tea.Cmd) {
			id, ok := parseRecoveryID(selected)
			if !ok {
				return m, nil
			}
			item, ok := m.recoveryItemByID(id)
			if !ok {
				return m, nil
			}
			return act(m, item)
		})
	}
	return m.openList("Recovery queue", dialog.Large, listSource{
		domains: domainRecovery,
		items:   Model.recoveryItems,
		note: func(m Model) string {
			return fmt.Sprintf("%s queued · enter restores, %s retries, %s inspects, %s dismisses", pluralize(len(m.recoveryQueue), "item"), keymap.DialogRetry, keymap.DialogInspect, keymap.DialogCancel)
		},
	},
		onItem(keymap.DialogRetry, "retry", func(m Model, item recoveryItem) (Model, tea.Cmd) {
			action := item.retry
			if action == nil {
				action = item.restore
			}
			if action == nil {
				return m.details(item.title, item.detail), nil
			}
			m = m.popDialog().dismissRecovery(item.id)
			return action(m)
		}),
		onItem(keymap.DialogInspect, "inspect", func(m Model, item recoveryItem) (Model, tea.Cmd) {
			return m.details(item.title, item.detail), nil
		}),
		onItem(keymap.DialogCancel, "dismiss", func(m Model, item recoveryItem) (Model, tea.Cmd) {
			m = m.dismissRecovery(item.id)
			if len(m.recoveryQueue) == 0 {
				m = m.popDialog()
			}
			return m, m.setToast(toastInfo, "Dismissed "+item.title)
		}),
	)
}

func (m Model) recoveryItems() []dialog.Item[intent] {
	items := make([]dialog.Item[intent], 0, len(m.recoveryQueue))
	for _, entry := range slices.Backward(m.recoveryQueue) {
		item := entry
		actionLabel := cmp.Or(item.actionLabel, "inspect")
		hint := actionLabel + " · " + item.at.Local().Format("15:04:05")
		descParts := make([]string, 0, 2)
		if item.target != "" {
			descParts = append(descParts, oneLine(item.target))
		}
		if item.errText != "" {
			descParts = append(descParts, oneLine(item.errText))
		}
		items = append(items, dialog.Item[intent]{
			Key:         strconv.FormatUint(item.id, 10),
			Title:       item.title,
			Description: strings.Join(descParts, " · "),
			Keywords:    strings.Join([]string{item.title, item.target, item.errText}, " "),
			Hint:        hint,
			Intent: func(m Model) (Model, tea.Cmd) {
				action := item.restore
				if action == nil {
					action = item.retry
				}
				if action == nil {
					return m.details(item.title, item.detail), nil
				}
				m = m.dismissRecovery(item.id)
				return action(m)
			},
		})
	}
	return items
}
