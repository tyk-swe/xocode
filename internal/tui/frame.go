package tui

import (
	"image/color"
	"strings"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"charm.land/lipgloss/v2"

	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const (
	homeWidth      = 75
	compactHeight  = 16
	composerChrome = 4
	compactChrome  = 2
	statusRows     = 1
	composerInset  = 3
)

func (m *Model) handleResize(width, height int) {
	m.width, m.height = max(width, 20), max(height, 10)
	m.recalculateLayout()
}

func (m *Model) recalculateLayout() {
	w, h := m.width, m.height
	home := m.activeThreadID == ""
	m.sidebarRect = paneRect{}
	m.sideChatRect = paneRect{}
	columnW := w
	if m.sidebarVisible() {
		pw := min(w, sidebarWidth)
		m.sidebarRect = paneRect{x: w - pw, w: pw, h: h}
		if !m.sidebarOverlaid() {
			columnW -= pw
		}
	}
	if m.diff != nil {
		*m = m.withDiffView(m.diff.view.Resize(w, max(h-diffChromeRows, 1)))
	}

	margin := 2
	if w < 60 {
		margin = 1
	}
	cw := columnW - 2*margin
	if home {
		cw = min(cw, homeWidth)
	}
	chrome := composerChrome
	if h < compactHeight {
		chrome = compactChrome
	}
	queueH := min(len(m.queuedRuns()), 1)
	if home || (m.prompt != nil && m.prompt.Fullscreen()) {
		queueH = 0
	}
	maxRows := max(min(max(h/3, 6), h-chrome-statusRows-queueH-1), 1)
	m.composer = m.composer.SetPlaceholder(m.placeholder()).Resize(cw, maxRows)
	ch := m.composer.InputHeight() + chrome
	m.queueRect, m.popupRect, m.timelineRect, m.wordmarkRect, m.headerRect = paneRect{}, paneRect{}, paneRect{}, paneRect{}, paneRect{}
	if home {
		x := (w - cw) / 2
		bannerH := 0
		if m.draft.Title != "" || m.homeBanner(cw-composerInset) != "" {
			bannerH = 1
		}
		maxCy := max(h-ch-statusRows, 0)
		logoH := wordmarkRows(w, maxCy-bannerH-1)
		gap := min(logoH, 1)
		topH := bannerH + logoH + gap
		cy := max((h-ch+topH)/2, topH)
		cy = max(min(cy, maxCy), 0)
		popupH := m.composer.PopupHeight(cy)
		if logoH > 0 {
			m.wordmarkRect = paneRect{x: x, y: cy - bannerH - gap - logoH, w: cw, h: logoH}
		}
		m.composerRect = paneRect{x: x, y: cy, w: cw, h: ch}
		if popupH > 0 {
			m.popupRect = paneRect{x: x, y: cy - popupH, w: cw, h: popupH}
		}
		m.statusRect = paneRect{x: x, y: cy + ch, w: cw, h: statusRows}
		return
	}
	if m.prompt != nil {
		ch = min(len(m.prompt.View(m.promptSize(cw))), max(h-statusRows-queueH, 1))
	}
	cy := max(h-statusRows-ch, queueH)
	if cy+ch+statusRows > h {
		ch = max(h-statusRows-cy, 0)
	}
	spacing := 0
	if h >= compactHeight {
		spacing = 1
	}
	headerH := 0
	if !m.sidebarVisible() && h >= compactHeight && (m.prompt == nil || !m.prompt.Fullscreen()) && cy-queueH-spacing > 2 {
		headerH = 1
		m.headerRect = paneRect{x: margin, y: 0, w: cw, h: 1}
	}
	popupH := 0
	if m.prompt == nil {
		popupH = m.composer.PopupHeight(cy - queueH)
	}
	m.composerRect = paneRect{x: margin, y: cy, w: cw, h: ch}
	if queueH > 0 {
		m.queueRect = paneRect{x: margin, y: cy - queueH, w: cw, h: queueH}
	}
	if popupH > 0 {
		m.popupRect = paneRect{x: margin, y: cy - queueH - popupH, w: cw, h: popupH}
	}
	m.statusRect = paneRect{x: margin, y: cy + ch, w: cw, h: statusRows}
	m.timelineRect = paneRect{x: margin, y: headerH, w: cw, h: max(cy-queueH-spacing-headerH, 0)}
	m.timeline = m.timeline.SetSize(cw, m.timelineRect.h)
	m.layoutSideChat()
}

func (r paneRect) draw(canvas *lipgloss.Canvas, content string, bg color.Color) {
	if r.w <= 0 || r.h <= 0 || r.y < 0 {
		return
	}
	area := uv.Rect(r.x, r.y, r.w, r.h).Intersect(canvas.Bounds())
	uv.NewStyledString(content).Draw(canvas, area)
	if bg != nil {
		paintBackground(canvas, area, bg)
	}
}

func paintBackground(canvas *lipgloss.Canvas, area uv.Rectangle, bg color.Color) {
	for y := area.Min.Y; y < area.Max.Y; y++ {
		for x := area.Min.X; x < area.Max.X; x++ {
			if cell := canvas.CellAt(x, y); cell != nil && cell.Style.Bg == nil {
				cell.Style.Bg = bg
			}
		}
	}
}

func (m Model) View() tea.View {
	view := tea.NewView(m.render())
	view.AltScreen = true
	view.MouseMode = tea.MouseModeCellMotion
	view.ReportFocus = true
	return view
}

func (m Model) drawThread(buf *lipgloss.Canvas) {
	if m.activeThreadID == "" {
		m.wordmarkRect.draw(buf, m.wordmark(), nil)
		if m.draft.Title != "" && m.composerRect.y > 0 {
			title := paneRect{x: m.composerRect.x + composerInset, y: m.composerRect.y - 1, w: m.composerRect.w - composerInset, h: 1}
			title.draw(buf, m.draftTitle(title.w), nil)
		} else if banner := m.homeBanner(m.composerRect.w - composerInset); banner != "" && m.composerRect.y > 0 {
			bar := paneRect{x: m.composerRect.x + composerInset, y: m.composerRect.y - 1, w: m.composerRect.w - composerInset, h: 1}
			bar.draw(buf, banner, nil)
		}
		if recentY := m.statusRect.y + 2; recentY < m.height-1 {
			if recent := m.homeRecentThreads(m.composerRect.w - 1); recent != "" {
				paneRect{x: m.composerRect.x + 1, y: recentY, w: m.composerRect.w - 1, h: 1}.draw(buf, recent, nil)
			}
		}
		if m.homeFooterVisible() {
			footer := paneRect{y: m.height - 1, w: m.width - 2, h: 1}
			footer.draw(buf, m.homeFooter(footer.w), nil)
		}
	} else {
		if m.headerRect.h > 0 {
			m.headerRect.draw(buf, m.threadHeader(m.headerRect.w), nil)
		}
		var body string
		switch {
		case m.activeProj != nil:
			body = m.timeline.View(m.scanFrame / 2)
		case m.threadLoadErr != "":
			errTitle := ui.Fg(m.palette.Error).Bold(true).Render("Failed to load thread")
			errMsg := ui.Fg(m.palette.Muted).Width(max(m.timelineRect.w, 1)).Render(ui.SanitizeText(m.threadLoadErr))
			hint := keyHint(m.palette, "r", "retry") + "  " + keyHint(m.palette, "/retry", "reload")
			body = errTitle + "\n" + errMsg + "\n\n" + hint
		default:
			body = ui.Fg(m.palette.Build).Render(ui.SpinnerFrame(m.scanFrame/2)) + " " + ui.Fg(m.palette.Muted).Render("Loading thread…")
		}
		m.timelineRect.draw(buf, body, nil)
		if queued := m.queuedRuns(); len(queued) > 0 {
			m.queueRect.draw(buf, m.queuedRow(m.queueRect.w, queued), m.palette.Panel)
		}
	}
	if m.prompt != nil {
		lines, _ := m.promptLines(m.composerRect.w, m.composerRect.h)
		m.composerRect.draw(buf, strings.Join(lines, "\n"), m.palette.Panel)
	} else {
		box := m.composerBox(m.composerRect.w)
		edge := m.composerRect
		edge.y, edge.h = edge.y+len(box.Lines)-1, 1
		body := m.composerRect
		body.h = len(box.Lines) - 1
		body.draw(buf, strings.Join(box.Lines[:body.h], "\n"), m.palette.Element)
		edge.draw(buf, box.Lines[body.h], nil)
	}
	m.statusRect.draw(buf, m.statusLine(m.statusRect.w), nil)
	if m.popupRect.h > 0 {
		m.popupRect.draw(buf, strings.Join(m.composer.Popup(m.popupRect.w, m.popupRect.h), "\n"), m.palette.Panel)
	}
}

func (m Model) render() string {
	w, h := max(m.width, 0), max(m.height, 0)
	buf := m.canvas
	if buf == nil {
		buf = lipgloss.NewCanvas(w, h)
	} else {
		if buf.Width() != w || buf.Height() != h {
			buf.Resize(w, h)
		}
		buf.Clear()
	}
	if m.terminal != nil {
		m.drawTerminal(buf)
	} else if m.diff != nil {
		m.drawDiff(buf)
	} else {
		m.drawThread(buf)
	}
	paintBackground(buf, buf.Bounds(), m.palette.Screen)
	if m.sidebarVisible() && !m.sideChatVisible() {
		if m.sidebarOverlaid() {
			ui.Dim(buf, buf.Bounds(), m.palette)
		}
		m.sidebarRect.draw(buf, m.sidebarView(), m.palette.Panel)
	}
	if m.sideChatVisible() {
		ui.Dim(buf, buf.Bounds(), m.palette)
		m.sideChatRect.draw(buf, m.sideChatView(), m.palette.Panel)
	}
	if len(m.dialogs) > 0 {
		ui.Dim(buf, buf.Bounds(), m.palette)
	}
	if m.chord == chordLeader {
		lines := m.leaderLegend(w)
		paneRect{y: h - len(lines), w: w, h: len(lines)}.draw(buf, strings.Join(lines, "\n"), m.palette.Panel)
	}
	if len(m.dialogs) > 0 {
		panel := dialog.ApplyBreadcrumbs(m.dialogs[len(m.dialogs)-1].Panel(m.screenSize()), m.palette, m.dialogTrail())
		area := panel.Area
		content := strings.ReplaceAll(panel.Content, ui.SpinnerSlot, ui.SpinnerFrame(m.scanFrame/2))
		paneRect{x: area.Min.X, y: area.Min.Y, w: area.Dx(), h: area.Dy()}.draw(buf, content, m.palette.Panel)
	}
	if m.toastText != "" {
		area, content := m.toastPanel()
		area.draw(buf, content, m.palette.Panel)
	}
	return buf.Render()
}
