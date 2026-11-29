package tui

import (
	"slices"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/tui/dialog"
)

func (m Model) screenSize() dialog.Size {
	return dialog.Size{Width: m.width, Height: m.height}
}

func (m Model) pushDialog(d dialog.Dialog[intent]) Model {
	m.dialogs = append(slices.Clip(m.dialogs), d)
	return m
}

type listDialog struct {
	dialog.Select[intent]
	items func(Model) []dialog.Item[intent]
}

func (l listDialog) Update(msg tea.Msg, screen dialog.Size) (dialog.Dialog[intent], tea.Cmd, dialog.Result[intent]) {
	next, cmd, result := l.Select.Update(msg, screen)
	if updated, ok := next.(dialog.Select[intent]); ok {
		l.Select = updated
	}
	return l, cmd, result
}

func (m Model) openList(
	title string, width int, items func(Model) []dialog.Item[intent], actions ...dialog.Action[intent],
) (Model, tea.Cmd) {
	list, cmd := dialog.NewSelect(m.theme.Palette, title, width, items(m), actions...)
	return m.pushDialog(listDialog{Select: list, items: items}), cmd
}

func (m Model) refreshDialogs() Model {
	dialogs := slices.Clone(m.dialogs)
	for i, d := range dialogs {
		if list, ok := d.(listDialog); ok {
			list.Select = list.WithItems(list.items(m))
			dialogs[i] = list
		}
	}
	m.dialogs = dialogs
	return m
}

func (m Model) spinnerNeeded() bool {
	listing := slices.ContainsFunc(m.dialogs, func(d dialog.Dialog[intent]) bool {
		_, ok := d.(listDialog)
		return ok
	})
	return m.timeline.HasActiveRun() || listing && slices.ContainsFunc(m.threads, isWorkingThread)
}

func (m Model) syncSpinner() (Model, tea.Cmd) {
	needed := m.spinnerNeeded()
	if needed == m.spinnerActive {
		return m, nil
	}
	m.spinnerActive = needed
	if !needed {
		return m, nil
	}
	return m, m.timeline.SpinnerTick()
}

func (m Model) updateDialog(msg tea.Msg) (Model, tea.Cmd) {
	top := len(m.dialogs) - 1
	next, cmd, result := m.dialogs[top].Update(msg, m.screenSize())
	m.dialogs = slices.Clip(m.dialogs[:top])
	if !result.Close {
		m = m.pushDialog(next)
	}
	if !result.Chosen {
		return m, cmd
	}
	m, chosen := result.Intent(m)
	return m, tea.Batch(cmd, chosen)
}
