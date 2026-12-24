package tui

import (
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const (
	toastLifetime = 5 * time.Second
	toastWidth    = 60
	toastRows     = 6
	toastMargin   = 2
	toastChrome   = 6
)

type toastKind int

const (
	toastInfo toastKind = iota
	toastSuccess
	toastWarn
	toastError
)

type toastDismissMsg struct{ id int }

func (m *Model) setToast(level toastKind, text string) tea.Cmd {
	m.toastLevel = level
	m.toastText = text
	m.toastID++
	return m.after(toastLifetime, toastDismissMsg{id: m.toastID})
}

func (m Model) toastPanel() (paneRect, string) {
	accent := m.palette.Build
	switch m.toastLevel {
	case toastSuccess:
		accent = m.palette.Success
	case toastWarn:
		accent = m.palette.Warning
	case toastError:
		accent = m.palette.Error
	}
	limit := max(min(toastWidth-toastChrome, m.width-toastChrome-2*toastMargin), 1)
	lines := strings.Split(ansi.Wrap(strings.TrimSpace(ui.SanitizeText(m.toastText)), limit, ""), "\n")
	if len(lines) > toastRows {
		lines = append(lines[:toastRows-1], ansi.Truncate(lines[toastRows-1], limit-1, "")+"…")
	}
	inner := 0
	for _, line := range lines {
		inner = max(inner, ansi.StringWidth(line))
	}
	bar := lipgloss.NewStyle().Foreground(accent).Render("┃")
	body := lipgloss.NewStyle().Foreground(m.palette.Text).Background(m.palette.Panel).Width(inner+toastChrome-2).Padding(0, 2)
	rows := make([]string, 0, len(lines)+2)
	for _, line := range append(append([]string{""}, lines...), "") {
		rows = append(rows, bar+body.Render(line)+bar)
	}
	width := inner + toastChrome
	return paneRect{x: max(m.width-width-toastMargin, 0), y: 1, w: width, h: len(rows)}, strings.Join(rows, "\n")
}
