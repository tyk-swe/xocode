package tui

import (
	"context"
	"encoding/json"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

type loadingDialog struct {
	dialog.Text[intent]
	submitting bool
}

func (l *loadingDialog) Update(msg tea.Msg, screen dialog.Size) (dialog.Dialog[intent], tea.Cmd, dialog.Result[intent]) {
	if l.submitting {
		return l, nil, dialog.Result[intent]{}
	}
	_, cmd, result := l.Text.Update(msg, screen)
	return l, cmd, result
}

type operationResult struct {
	panel *loadingDialog
	apply intent
}

func operation[T any](m Model, title string, run func(context.Context, Backend) (T, error), success func(Model, T) (Model, tea.Cmd), failure func(Model, T, error) (Model, tea.Cmd)) (Model, tea.Cmd) {
	panel := loadingDialog{submitting: failure != nil, Text: dialog.NewText[intent](m.palette, title, dialog.Large, func(int) []string { return []string{ui.SpinnerSlot + " Working…"} })}
	return m.pushDialog(&panel), m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		result, err := run(ctx, b)
		return operationResult{&panel, func(m Model) (Model, tea.Cmd) {
			if err != nil {
				if failure != nil {
					return failure(m, result, err)
				}
				return m.details("Operation failed", err.Error()), nil
			}
			return success(m, result)
		}}
	})
}

func (m Model) finishOperation(msg operationResult) (Model, tea.Cmd) {
	if len(m.dialogs) == 0 || m.dialogs[len(m.dialogs)-1] != msg.panel {
		return m, nil
	}
	return msg.apply(m.popDialog())
}

func option(label string, fn intent) dialog.Item[intent] {
	return dialog.Item[intent]{Key: label, Title: label, Intent: fn}
}

func (m Model) menu(title, note string, items []dialog.Item[intent]) (Model, tea.Cmd) {
	list, cmd := dialog.NewSelect(m.palette, ui.Sanitize(title), dialog.Large, items)
	return m.pushDialog(list.WithNote(ui.SanitizeText(note))), cmd
}

func (m Model) confirm(title, target string, submit intent) (Model, tea.Cmd) {
	return m.menu(title, target, []dialog.Item[intent]{option("Cancel", func(m Model) (Model, tea.Cmd) { return m, nil }), option("Confirm "+title, submit)})
}

func (m Model) details(title, body string) Model {
	return m.openText(ui.Sanitize(title), dialog.Large, func(_ Model, width int) []string {
		return strings.Split(ansi.Wrap(ui.SanitizeText(body), width, ""), "\n")
	})
}

func pretty[T any](value T) string {
	data, _ := json.MarshalIndent(value, "", "  ")
	return string(data)
}

func (m Model) editText(title, value string, next func(string) intent) (Model, tea.Cmd) {
	editor, cmd := dialog.NewEditor(m.palette, title, "continue", value, next)
	return m.pushDialog(editor), cmd
}

func (m Model) form(title string, fields []dialog.Field, next func([]string) intent) (Model, tea.Cmd) {
	form, cmd := dialog.NewForm(m.palette, title, "continue", fields, next)
	return m.pushDialog(form.WithWidth(dialog.Large)), cmd
}

func (m Model) editBody(title, value string, next func(string) intent) (Model, tea.Cmd) {
	editor, cmd := dialog.NewEditor(m.palette, title, "continue", value, next)
	return m.pushDialog(editor.AllowEmpty()), cmd
}

func (m Model) submissionFailed(err error, retry intent) (Model, tea.Cmd) {
	return m.menu("Submission failed", err.Error(), []dialog.Item[intent]{option("Return to draft", retry)})
}
