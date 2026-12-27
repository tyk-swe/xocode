package tui

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/secrets"
	"github.com/tyk-swe/xocode/internal/tui/composer"
)

var secretRedactionSeq atomic.Uint64

func nextSecretRedactionID() string {
	return fmt.Sprintf("r%016x", secretRedactionSeq.Add(1))
}

type pendingSecretWrite struct {
	redactionID string
	name        string
	value       string
}

type resolvedSecretWrite struct {
	redactionID string
	name        string
	label       string
	tempPath    string
}

type secretPasteRedactedMsg struct {
	threadID domain.ThreadID
	resolved []resolvedSecretWrite
	err      error
}

func (m Model) pasteToComposer(msg tea.PasteMsg) (Model, tea.Cmd) {
	if m.backend == nil || m.composer.IsAttachablePaste(msg.Content) {
		return m.updateComposer(msg)
	}
	cleaned := composer.CleanPaste(msg.Content)
	matches := secrets.Detect(cleaned)
	if len(matches) == 0 {
		return m.updateComposer(msg)
	}
	segments := make([]composer.RedactedSegment, 0, len(matches)*2+1)
	writes := make([]pendingSecretWrite, 0, len(matches))
	cursor := 0
	for _, match := range matches {
		if match.Start > cursor {
			segments = append(segments, composer.RedactedSegment{Text: cleaned[cursor:match.Start]})
		}
		id := nextSecretRedactionID()
		segments = append(segments, composer.RedactedSegment{
			Text:        secrets.PendingPillLabel(match.Name),
			Raw:         cleaned[match.Start:match.End],
			Redacted:    true,
			RedactionID: id,
			Pending:     true,
		})
		writes = append(writes, pendingSecretWrite{
			redactionID: id,
			name:        match.Name,
			value:       match.Value,
		})
		cursor = match.End
	}
	if cursor < len(cleaned) {
		segments = append(segments, composer.RedactedSegment{Text: cleaned[cursor:]})
	}
	m = m.withComposer(m.composer.InsertRedacted(segments))
	return m, m.redactPastedSecretsCmd(m.activeThreadID, writes)
}

func (m Model) redactPastedSecretsCmd(threadID domain.ThreadID, writes []pendingSecretWrite) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	items := slices.Clone(writes)
	return func() tea.Msg {
		if ctx == nil {
			ctx = context.Background()
		}
		resolved := make([]resolvedSecretWrite, 0, len(items))
		tempPaths := make([]string, 0, len(items))
		for _, item := range items {
			path, err := backend.WriteTempSecret(ctx, item.value)
			if err != nil {
				for _, created := range tempPaths {
					_ = backend.DeleteTempSecret(ctx, created)
				}
				failed := make([]resolvedSecretWrite, len(items))
				for i, w := range items {
					failed[i] = resolvedSecretWrite{
						redactionID: w.redactionID,
						name:        w.name,
						label:       secrets.FailedPillLabel(w.name),
					}
				}
				return secretPasteRedactedMsg{
					threadID: threadID,
					resolved: failed,
					err:      err,
				}
			}
			tempPaths = append(tempPaths, path)
			resolved = append(resolved, resolvedSecretWrite{
				redactionID: item.redactionID,
				name:        item.name,
				label:       secrets.PillLabel(item.name, path),
				tempPath:    path,
			})
		}
		return secretPasteRedactedMsg{
			threadID: threadID,
			resolved: resolved,
		}
	}
}

func (m Model) applyRedactedSecretPaste(msg secretPasteRedactedMsg) (Model, tea.Cmd) {
	if msg.err != nil {
		m = m.failRedactedPills(msg.threadID, msg.resolved)
		return m, m.setToast(toastError, formatErrorWithContext("Failed to redact pasted secret · alt+u to paste raw", msg.err))
	}

	var orphaned []string
	activeResolved := 0
	for _, item := range msg.resolved {
		var ok bool
		if m.activeThreadID == msg.threadID {
			var next composer.Model
			next, ok = m.composer.ResolveRedaction(item.redactionID, item.label, item.tempPath)
			if ok {
				m = m.withComposer(next)
				activeResolved++
				continue
			}
		}
		if msg.threadID != "" {
			if saved, exists := m.threadDrafts[msg.threadID]; exists {
				if updated, resolved := saved.draft.ResolveRedaction(item.redactionID, item.label, item.tempPath); resolved {
					saved.draft = updated
					m = m.withThreadDraft(msg.threadID, saved)
					ok = true
				}
			}
		} else {
			if next, resolved := m.composer.ResolveStashedRedaction(item.redactionID, item.label, item.tempPath); resolved {
				m.composer = next
				ok = true
			}
		}
		if !ok && item.tempPath != "" {
			orphaned = append(orphaned, item.tempPath)
		}
	}

	var cmds []tea.Cmd
	if len(orphaned) > 0 {
		cmds = append(cmds, m.deleteTempSecretsCmd(orphaned))
	}
	if activeResolved > 0 {
		noun := "secret"
		fileNoun := "temp file"
		if activeResolved > 1 {
			noun = "secrets"
			fileNoun = "temp files"
		}
		cmds = append(cmds, m.setToast(toastInfo, fmt.Sprintf("Redacted %d %s to %s · alt+u to paste raw", activeResolved, noun, fileNoun)))
	}
	return m, tea.Batch(cmds...)
}

func (m Model) failRedactedPills(threadID domain.ThreadID, items []resolvedSecretWrite) Model {
	for _, item := range items {
		if m.activeThreadID == threadID {
			if next, ok := m.composer.FailRedaction(item.redactionID, item.label); ok {
				m = m.withComposer(next)
				continue
			}
		}
		if threadID != "" {
			if saved, exists := m.threadDrafts[threadID]; exists {
				if updated, ok := saved.draft.FailRedaction(item.redactionID, item.label); ok {
					saved.draft = updated
					m = m.withThreadDraft(threadID, saved)
				}
			}
		} else {
			if next, ok := m.composer.FailStashedRedaction(item.redactionID, item.label); ok {
				m.composer = next
			}
		}
	}
	return m
}

func (m Model) blockUnresolvedRedaction(draft composer.Draft) (Model, tea.Cmd, bool) {
	if draft.HasPendingRedaction() {
		return m, m.setToast(toastInfo, "Waiting for secret redaction to finish…"), true
	}
	if draft.HasFailedRedaction() {
		return m, m.setToast(toastError, "Secret redaction failed · press alt+u to paste raw or delete the pill"), true
	}
	return m, nil, false
}

func (m Model) undoRedactedSecretPaste() (Model, tea.Cmd) {
	next, tempPath, ok := m.composer.UndoLatestRedacted()
	if !ok {
		return m, m.setToast(toastInfo, "No redacted secret to restore")
	}
	m = m.withComposer(next)
	var deleteCmd tea.Cmd
	if tempPath != "" {
		deleteCmd = m.deleteTempSecretsCmd([]string{tempPath})
	}
	return m, tea.Batch(deleteCmd, m.setToast(toastInfo, "Restored raw paste"))
}

func removedTempSecretPaths(before, after []string) []string {
	if len(before) == 0 {
		return nil
	}
	kept := make(map[string]int, len(after))
	for _, p := range after {
		kept[p]++
	}
	var removed []string
	for _, p := range before {
		if kept[p] > 0 {
			kept[p]--
			continue
		}
		removed = append(removed, p)
	}
	return removed
}

func (m Model) deleteTempSecretsCmd(paths []string) tea.Cmd {
	if m.backend == nil || len(paths) == 0 {
		return nil
	}
	backend := m.backend
	ctx := m.ctx
	targets := slices.Clone(paths)
	return func() tea.Msg {
		if ctx == nil {
			ctx = context.Background()
		}
		for _, path := range targets {
			_ = backend.DeleteTempSecret(ctx, path)
		}
		return nil
	}
}
