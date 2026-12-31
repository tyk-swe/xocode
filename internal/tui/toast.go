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
	toastLifetime      = 5 * time.Second
	toastWidth         = 60
	toastRows          = 6
	toastCompactRows   = 3
	toastMargin        = 2
	toastChrome        = 6
	toastDismissCue    = "esc"
	maxErrorLogEntries = 50
)

type toastKind int

const (
	toastInfo toastKind = iota
	toastSuccess
	toastWarn
	toastError
)

type errorLogEntry struct {
	at      time.Time
	message string
}

type toastDismissMsg struct{ id int }

func (m *Model) recordError(text string) {
	trimmed := strings.TrimSpace(ui.SanitizeText(text))
	if trimmed == "" {
		return
	}
	at := time.Now()
	if m.now != nil {
		at = m.now()
	}
	m.errorLog = append(m.errorLog, errorLogEntry{at: at, message: trimmed})
	if len(m.errorLog) > maxErrorLogEntries {
		m.errorLog = append([]errorLogEntry(nil), m.errorLog[len(m.errorLog)-maxErrorLogEntries:]...)
	}
	m.bumpDomain(domainErrors)
}

func (m *Model) clearToast() {
	m.toastText = ""
	m.toastID++
}

func (m *Model) setToast(level toastKind, text string) tea.Cmd {
	if level == toastError {
		m.recordError(text)
	}
	m.toastLevel = level
	m.toastText = text
	m.toastID++
	return m.after(toastLifetime, toastDismissMsg{id: m.toastID})
}

func (m *Model) warnAndLog(text string) tea.Cmd {
	m.recordError(text)
	return m.setToast(toastWarn, text)
}

func (m Model) openErrorLog() Model {
	return m.openTextWithDomains("Recent errors", 88, domainErrors|domainTheme, func(m Model, width int) []string {
		if len(m.errorLog) == 0 {
			return []string{"No recent errors."}
		}
		var lines []string
		for i := len(m.errorLog) - 1; i >= 0; i-- {
			entry := m.errorLog[i]
			if len(lines) > 0 {
				lines = append(lines, "")
			}
			stamp := ui.Fg(m.palette.Muted).Render(entry.at.Local().Format("15:04:05"))
			lines = append(lines, stamp)
			for line := range strings.SplitSeq(ansi.Wrap(entry.message, max(width, 1), ""), "\n") {
				lines = append(lines, ui.Fg(m.palette.Text).Render(line))
			}
		}
		return lines
	})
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
	maxTotal := min(toastRows+2, max(m.height/2, 3))
	maxBody := max(maxTotal-2, 1)
	if m.height < compactHeight {
		maxBody = min(maxBody, toastCompactRows)
	}
	lines := strings.Split(ansi.Wrap(strings.TrimSpace(ui.SanitizeText(m.toastText)), limit, ""), "\n")
	if len(lines) > maxBody {
		lines = append(lines[:maxBody-1], ansi.Truncate(lines[maxBody-1], max(limit-1, 1), "")+"…")
	}
	cue := ansi.Truncate(toastDismissCue, limit, "")
	inner := ansi.StringWidth(cue)
	for _, line := range lines {
		inner = max(inner, ansi.StringWidth(line))
	}
	bar := lipgloss.NewStyle().Foreground(accent).Render("┃")
	body := lipgloss.NewStyle().Foreground(m.palette.Text).Background(m.palette.Panel).Width(inner+toastChrome-2).Padding(0, 2)
	footer := lipgloss.NewStyle().Foreground(m.palette.Muted).Background(m.palette.Panel).Width(inner+toastChrome-2).Padding(0, 2).Align(lipgloss.Right)
	rows := make([]string, 0, len(lines)+2)
	rows = append(rows, bar+body.Render("")+bar)
	for _, line := range lines {
		rows = append(rows, bar+body.Render(line)+bar)
	}
	rows = append(rows, bar+footer.Render(cue)+bar)
	width := inner + toastChrome
	return paneRect{x: max(m.width-width-toastMargin, 0), y: 1, w: width, h: len(rows)}, strings.Join(rows, "\n")
}
