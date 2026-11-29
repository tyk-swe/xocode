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
