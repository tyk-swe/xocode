package tui

import (
	"slices"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

func (m Model) screenSize() dialog.Size {
	return dialog.Size{Width: m.width, Height: m.height}
}

func (m Model) pushDialog(d dialog.Dialog[intent]) Model {
	m.dialogs = append(slices.Clip(m.dialogs), d)
	m.composerRev++
	return m
}

func (m Model) popDialog() Model {
	if len(m.dialogs) > 0 {
		m.dialogs = slices.Clip(m.dialogs[:len(m.dialogs)-1])
	}
	return m
}

func keyAction(key, label string, confirm bool, act func(Model, string) (Model, tea.Cmd)) dialog.Action[intent] {
	return dialog.Action[intent]{
		Key: key, Label: label, Confirm: confirm,
		Intent: func(selected string) intent {
			return func(m Model) (Model, tea.Cmd) { return act(m, selected) }
		},
	}
}

func modelAction(key, label string, act func(Model) (Model, tea.Cmd)) dialog.Action[intent] {
	return keyAction(key, label, false, func(m Model, _ string) (Model, tea.Cmd) { return act(m) })
}

func toggleAction(key, label string, active bool, act func(Model) (Model, tea.Cmd)) dialog.Action[intent] {
	action := modelAction(key, label, act)
	action.Toggle, action.Active = true, active
	return action
}

type listSource struct {
	search  bool
	connect bool
	login   bool
	matches domain.ThreadID
	items   func(Model) []dialog.Item[intent]
	typed   func(Model, string) []dialog.Item[intent]
	note    func(Model) string
	tabs    func(Model) ([]dialog.Tab, string)
	actions func(Model) []dialog.Action[intent]
}

type listDialog struct {
	dialog.Select[intent]
	source listSource
}

func (l listDialog) sync(m Model) listDialog {
	m.dialogs = nil
	if typed := l.source.typed; typed != nil {
		l.Select = l.WithQueryItems(func(query string) []dialog.Item[intent] { return typed(m, query) })
	}
	if note := l.source.note; note != nil {
		l.Select = l.WithNote(note(m))
	}
	if tabs := l.source.tabs; tabs != nil {
		l.Select = l.WithTabs(tabs(m))
	}
	l.Select = l.WithItems(l.source.items(m))
	if actions := l.source.actions; actions != nil {
		l.Select = l.WithActions(actions(m))
	}
	return l
}

func (l listDialog) SetPalette(palette ui.Palette) dialog.Dialog[intent] {
	l.Select = l.WithPalette(palette)
	return l
}

func (l listDialog) Update(msg tea.Msg, screen dialog.Size) (dialog.Dialog[intent], tea.Cmd, dialog.Result[intent]) {
	next, cmd, result := l.Select.Update(msg, screen)
	if updated, ok := next.(dialog.Select[intent]); ok {
		l.Select = updated
	}
	return l, cmd, result
}

func (m Model) openList(title string, width int, source listSource, actions ...dialog.Action[intent]) (Model, tea.Cmd) {
	list, cmd := dialog.NewSelect(m.palette, title, width, source.items(m), actions...)
	return m.pushDialog(listDialog{Select: list, source: source}.sync(m)), cmd
}

type textDialog struct {
	dialog.Text[intent]
	body    func(Model, int) []string
	onClose func(Model) Model
}

func (t textDialog) sync(m Model) textDialog {
	m.dialogs = nil
	body := t.body
	t.Text = t.WithBody(func(width int) []string { return body(m, width) })
	return t
}

func (t textDialog) SetPalette(palette ui.Palette) dialog.Dialog[intent] {
	t.Text = t.WithPalette(palette)
	return t
}

func (t textDialog) Update(msg tea.Msg, screen dialog.Size) (dialog.Dialog[intent], tea.Cmd, dialog.Result[intent]) {
	next, cmd, result := t.Text.Update(msg, screen)
	if updated, ok := next.(dialog.Text[intent]); ok {
		t.Text = updated
	}
	return t, cmd, result
}

func (m Model) openText(title string, width int, body func(Model, int) []string, actions ...dialog.Action[intent]) Model {
	return m.openTextWithClose(title, width, body, nil, actions...)
}

func (m Model) openTextWithClose(title string, width int, body func(Model, int) []string, onClose func(Model) Model, actions ...dialog.Action[intent]) Model {
	text := dialog.NewText[intent](m.palette, title, width, nil, actions...)
	return m.pushDialog(textDialog{Text: text, body: body, onClose: onClose}.sync(m))
}

func (m Model) refreshDialogs() Model {
	dialogs := slices.Clone(m.dialogs)
	for i, d := range dialogs {
		switch d := d.(type) {
		case listDialog:
			dialogs[i] = d.sync(m)
		case textDialog:
			dialogs[i] = d.sync(m)
		}
	}
	m.dialogs = dialogs
	return m
}

func (m Model) updateDialog(msg tea.Msg) (Model, tea.Cmd) {
	top := len(m.dialogs) - 1
	next, cmd, result := m.dialogs[top].Update(msg, m.screenSize())
	m.dialogs = slices.Clip(m.dialogs[:top])
	if !result.Close {
		m = m.pushDialog(next)
	} else if td, ok := next.(textDialog); ok && td.onClose != nil {
		m = td.onClose(m)
	}
	if !result.Chosen {
		return m, cmd
	}
	m, chosen := result.Intent(m)
	return m, tea.Batch(cmd, chosen)
}
