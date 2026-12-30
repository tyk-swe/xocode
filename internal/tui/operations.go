package tui

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

type backgroundOp struct {
	panel *loadingDialog
	title string
}

type loadingDialog struct {
	dialog.Text[intent]
	title      string
	submitting bool
	cancel     context.CancelFunc
	detach     intent
}

func (l *loadingDialog) SetPalette(palette ui.Palette) dialog.Dialog[intent] {
	l.Text = l.Text.WithPalette(palette)
	return l
}

func (l *loadingDialog) Update(msg tea.Msg, screen dialog.Size) (dialog.Dialog[intent], tea.Cmd, dialog.Result[intent]) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch msg.String() {
		case "esc":
			if l.submitting {
				return l, nil, dialog.Result[intent]{Close: true, Transition: dialog.TransitionPop, Chosen: true, Intent: l.detach}
			}
			if l.cancel != nil {
				l.cancel()
			}
			return l, nil, dialog.Result[intent]{Close: true, Transition: dialog.TransitionPop}
		case "ctrl+c":
			if l.submitting {
				return l, nil, dialog.Result[intent]{Close: true, Transition: dialog.TransitionCloseAll, Chosen: true, Intent: l.detach}
			}
			if l.cancel != nil {
				l.cancel()
			}
			return l, nil, dialog.Result[intent]{Close: true, Transition: dialog.TransitionCloseAll}
		}
		if l.submitting {
			return l, nil, dialog.Result[intent]{}
		}
		_, cmd, result := l.Text.Update(msg, screen)
		if result.Close && l.cancel != nil {
			l.cancel()
		}
		return l, cmd, result
	case tea.MouseClickMsg:
		_, cmd, result := l.Text.Update(msg, screen)
		if result.Close {
			if l.submitting {
				return l, cmd, dialog.Result[intent]{Close: true, Transition: result.Effect(), Chosen: true, Intent: l.detach}
			}
			if l.cancel != nil {
				l.cancel()
			}
		}
		return l, cmd, result
	}
	return l, nil, dialog.Result[intent]{}
}

type operationResult struct {
	panel   *loadingDialog
	title   string
	err     error
	applyFG intent
	applyBG intent
}

type operationSpec[T any] struct {
	title            string
	submitting       bool
	run              func(context.Context, Backend) (T, error)
	onSuccessState   func(Model, T, bool) (Model, tea.Cmd)
	onSuccessUI      func(Model, T) (Model, tea.Cmd)
	onFailureState   func(Model, T, error) (Model, tea.Cmd)
	onFailureUI      func(Model, T, error) (Model, tea.Cmd)
	onFailureRecover func(Model, T, error) *recoveryItem
}

func operation[T any](m Model, title string, run func(context.Context, Backend) (T, error), success func(Model, T) (Model, tea.Cmd), failure func(Model, T, error) (Model, tea.Cmd)) (Model, tea.Cmd) {
	return startOperation(m, title, failure != nil, run, success, failure)
}

func mutateOperation[T any](m Model, title string, run func(context.Context, Backend) (T, error), success func(Model, T) (Model, tea.Cmd), failure func(Model, T, error) (Model, tea.Cmd)) (Model, tea.Cmd) {
	return startOperation(m, title, true, run, success, failure)
}

func startOperation[T any](m Model, title string, submitting bool, run func(context.Context, Backend) (T, error), success func(Model, T) (Model, tea.Cmd), failure func(Model, T, error) (Model, tea.Cmd)) (Model, tea.Cmd) {
	return startOperationWithSpec(m, operationSpec[T]{
		title:       title,
		submitting:  submitting,
		run:         run,
		onSuccessUI: success,
		onFailureUI: failure,
	})
}

func startOperationWithSpec[T any](m Model, spec operationSpec[T]) (Model, tea.Cmd) {
	opCtx, cancel := context.WithCancel(m.ctx)
	hint := "Press esc to cancel."
	if spec.submitting {
		hint = "Press esc to continue in the background."
	}
	panel := &loadingDialog{
		title:      spec.title,
		submitting: spec.submitting,
		cancel:     cancel,
		Text: dialog.NewText[intent](m.palette, spec.title, dialog.Large, func(int) []string {
			return []string{ui.SpinnerSlot + " Working…", "", hint}
		}),
	}
	panel.detach = func(m Model) (Model, tea.Cmd) {
		if !slices.ContainsFunc(m.backgroundOps, func(op backgroundOp) bool { return op.panel == panel }) {
			m.backgroundOps = append(slices.Clip(m.backgroundOps), backgroundOp{panel: panel, title: spec.title})
		}
		return m, m.setToast(toastInfo, spec.title+" continuing in background")
	}
	backend := m.backend
	return m.pushDialog(panel), func() tea.Msg {
		defer cancel()
		result, err := spec.run(opCtx, backend)
		return operationResult{
			panel: panel,
			title: spec.title,
			err:   err,
			applyFG: func(m Model) (Model, tea.Cmd) {
				if err != nil {
					var stateCmd tea.Cmd
					if spec.onFailureState != nil {
						m, stateCmd = spec.onFailureState(m, result, err)
					}
					if spec.onFailureUI != nil {
						var uiCmd tea.Cmd
						m, uiCmd = spec.onFailureUI(m, result, err)
						return m, tea.Batch(stateCmd, uiCmd)
					}
					formatted := formatError(err)
					m.recordError(formatted)
					return m.details("Operation failed", formatted), stateCmd
				}
				var stateCmd, uiCmd tea.Cmd
				if spec.onSuccessState != nil {
					m, stateCmd = spec.onSuccessState(m, result, false)
				}
				if spec.onSuccessUI != nil {
					m, uiCmd = spec.onSuccessUI(m, result)
				}
				return m, tea.Batch(stateCmd, uiCmd)
			},
			applyBG: func(m Model) (Model, tea.Cmd) {
				if err != nil {
					var stateCmd tea.Cmd
					if spec.onFailureState != nil {
						m, stateCmd = spec.onFailureState(m, result, err)
					}
					if spec.onFailureRecover != nil {
						if item := spec.onFailureRecover(m, result, err); item != nil {
							m = m.enqueueRecovery(*item)
							return m, tea.Batch(stateCmd, m.setToast(toastError, formatErrorWithContext(spec.title+" failed", err)+" · open /recover"))
						}
					}
					return m, tea.Batch(stateCmd, m.setToast(toastError, formatErrorWithContext(spec.title+" failed", err)))
				}
				var stateCmd tea.Cmd
				if spec.onSuccessState != nil {
					m, stateCmd = spec.onSuccessState(m, result, true)
				}
				return m, tea.Batch(stateCmd, m.setToast(toastSuccess, spec.title+" completed"))
			},
		}
	}
}

func (m Model) finishOperation(msg operationResult) (Model, tea.Cmd) {
	if len(m.dialogs) > 0 && m.dialogs[len(m.dialogs)-1] == msg.panel {
		return msg.applyFG(m.popDialog())
	}
	if idx := slices.IndexFunc(m.backgroundOps, func(op backgroundOp) bool { return op.panel == msg.panel }); idx >= 0 {
		m.backgroundOps = slices.Delete(slices.Clone(m.backgroundOps), idx, idx+1)
		if msg.applyBG != nil {
			return msg.applyBG(m)
		}
		if msg.err != nil {
			return m, m.setToast(toastError, formatErrorWithContext(msg.title+" failed", msg.err))
		}
		return m, m.setToast(toastSuccess, msg.title+" completed")
	}
	return m, nil
}

func option(label string, fn intent) dialog.Item[intent] {
	return dialog.Item[intent]{Key: label, Title: label, KeepOpen: true, Intent: fn}
}

func (m Model) menu(title, note string, items []dialog.Item[intent]) (Model, tea.Cmd) {
	return m.menuWithEmpty(title, note, "", items)
}

func (m Model) menuWithEmpty(title, note, empty string, items []dialog.Item[intent]) (Model, tea.Cmd) {
	list, cmd := dialog.NewSelect(m.palette, ui.Sanitize(title), dialog.Large, items)
	return m.pushDialog(list.WithNote(ui.SanitizeText(note)).WithEmpty(empty)), cmd
}

func (m Model) confirm(title, target string, submit intent) (Model, tea.Cmd) {
	c := dialog.NewConfirm(m.palette, ui.Sanitize(title), ui.SanitizeText(target), dialog.Large, []dialog.ConfirmOption[intent]{
		{Label: "Cancel", Intent: func(m Model) (Model, tea.Cmd) { return m, nil }},
		{Label: "Confirm " + ui.Sanitize(title), Intent: submit},
	})
	return m.pushDialog(c), nil
}

func (m Model) confirmDestructive(title, message, action string, submit intent) (Model, tea.Cmd) {
	c := dialog.NewConfirm(m.palette, ui.Sanitize(title), ui.SanitizeText(message), dialog.Medium, []dialog.ConfirmOption[intent]{
		{Label: "Cancel", Intent: func(m Model) (Model, tea.Cmd) { return m, nil }},
		{Label: action, Destructive: true, Intent: submit},
	})
	return m.pushDialog(c), nil
}

func (m Model) details(title, body string) Model {
	return m.openTextWithDomains(ui.Sanitize(title), dialog.Large, domainTheme, func(_ Model, width int) []string {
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
	formatted := formatError(err)
	m.recordError(formatted)
	c := dialog.NewConfirm(m.palette, "Submission failed", ui.SanitizeText(formatted), dialog.Large, []dialog.ConfirmOption[intent]{
		{Label: "Return to draft", Intent: retry},
	})
	return m.pushDialog(c), nil
}
