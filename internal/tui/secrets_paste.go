package tui

import (
	"context"
	"fmt"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/secrets"
	"github.com/tyk-swe/xocode/internal/tui/composer"
)

type secretPasteUndo struct {
	before    composer.Draft
	cursor    int
	raw       string
	tempPaths []string
}

type secretPasteRedactedMsg struct {
	raw       string
	segments  []composer.RedactedSegment
	tempPaths []string
	count     int
	err       error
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
	return m, m.redactPastedSecretsCmd(cleaned, matches)
}

func (m Model) redactPastedSecretsCmd(cleaned string, matches []secrets.Match) tea.Cmd {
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
				return secretPasteRedactedMsg{err: err}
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
			raw:       cleaned,
			segments:  segments,
			tempPaths: tempPaths,
			count:     len(matches),
		}
	}
}

func (m Model) applyRedactedSecretPaste(msg secretPasteRedactedMsg) (Model, tea.Cmd) {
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
	var deleteCmd tea.Cmd
	if m.backend != nil && len(undo.tempPaths) > 0 {
		backend := m.backend
		ctx := m.ctx
		paths := undo.tempPaths
		deleteCmd = func() tea.Msg {
			if ctx == nil {
				ctx = context.Background()
			}
			for _, path := range paths {
				_ = backend.DeleteTempSecret(ctx, path)
			}
			return nil
		}
	}
	return m, tea.Batch(editCmd, deleteCmd, m.setToast(toastInfo, "Restored raw paste"))
}
