package tui

import (
	"context"
	"fmt"
	"slices"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/secrets"
	"github.com/tyk-swe/xocode/internal/tui/composer"
)

type secretPasteUndo struct {
	before    composer.Draft
	cursor    int
	raw       string
	tempPaths []string
}

type secretPasteTarget struct {
	threadID     domain.ThreadID
	draftMode    bool
	drafts       int
	editingRunID domain.RunID
	composerRev  uint64
}

type secretPasteRedactedMsg struct {
	target    secretPasteTarget
	raw       string
	segments  []composer.RedactedSegment
	tempPaths []string
	count     int
	err       error
}

func (m Model) secretPasteTarget() secretPasteTarget {
	return secretPasteTarget{
		threadID:     m.activeThreadID,
		draftMode:    m.draftMode,
		drafts:       m.drafts,
		editingRunID: m.editingQueuedRunID,
		composerRev:  m.composerRev,
	}
}

func (m Model) canApplySecretPaste(target secretPasteTarget) bool {
	if len(m.dialogs) > 0 || m.diff != nil || m.prompt != nil {
		return false
	}
	return m.secretPasteTarget() == target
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
	return m, m.redactPastedSecretsCmd(m.secretPasteTarget(), cleaned, matches)
}

func (m Model) redactPastedSecretsCmd(target secretPasteTarget, cleaned string, matches []secrets.Match) tea.Cmd {
	backend := m.backend
	ctx := m.ctx
	return func() tea.Msg {
		if ctx == nil {
			ctx = context.Background()
		}
		segments := make([]composer.RedactedSegment, 0, len(matches)*2+1)
		tempPaths := make([]string, 0, len(matches))
		cursor := 0
		for _, match := range matches {
			if match.Start > cursor {
				segments = append(segments, composer.RedactedSegment{Text: cleaned[cursor:match.Start]})
			}
			path, err := backend.WriteTempSecret(ctx, match.Value)
			if err != nil {
				for _, created := range tempPaths {
					_ = backend.DeleteTempSecret(ctx, created)
				}
				return secretPasteRedactedMsg{target: target, err: err}
			}
			tempPaths = append(tempPaths, path)
			segments = append(segments, composer.RedactedSegment{
				Text:     secrets.PillLabel(match.Name, path),
				Redacted: true,
			})
			cursor = match.End
		}
		if cursor < len(cleaned) {
			segments = append(segments, composer.RedactedSegment{Text: cleaned[cursor:]})
		}
		return secretPasteRedactedMsg{
			target:    target,
			raw:       cleaned,
			segments:  segments,
			tempPaths: tempPaths,
			count:     len(matches),
		}
	}
}

func (m Model) applyRedactedSecretPaste(msg secretPasteRedactedMsg) (Model, tea.Cmd) {
	if !m.canApplySecretPaste(msg.target) {
		return m, m.deleteTempSecretsCmd(msg.tempPaths)
	}
	if msg.err != nil {
		return m, m.setToast(toastError, formatErrorWithContext("Failed to redact pasted secret", msg.err))
	}
	before := m.composer.Draft()
	cursor := m.composer.CursorOffset()
	m = m.withComposer(m.composer.InsertRedacted(msg.segments))
	m.secretUndo = &secretPasteUndo{
		before:    before,
		cursor:    cursor,
		raw:       msg.raw,
		tempPaths: msg.tempPaths,
	}
	noun := "secret"
	fileNoun := "temp file"
	if msg.count > 1 {
		noun = "secrets"
		fileNoun = "temp files"
	}
	return m, m.setToast(toastInfo, fmt.Sprintf("Redacted %d %s to %s · alt+u to paste raw", msg.count, noun, fileNoun))
}

func (m Model) undoRedactedSecretPaste() (Model, tea.Cmd) {
	if m.secretUndo == nil {
		return m, nil
	}
	undo := m.secretUndo
	m.secretUndo = nil
	next, editCmd := m.composer.UndoRedactedPaste(undo.before, undo.cursor, undo.raw)
	m = m.withComposer(next)
	return m, tea.Batch(editCmd, m.deleteTempSecretsCmd(undo.tempPaths), m.setToast(toastInfo, "Restored raw paste"))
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
