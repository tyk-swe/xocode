package tui

import (
	"image/color"
	"strings"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"charm.land/lipgloss/v2"

	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const (
	homeWidth      = 75
	compactHeight  = 16
	composerChrome = 4
	compactChrome  = 2
	statusRows     = 1
	logoHeight     = 4
	logoWidth      = 39
)

func centeredRect(desiredWidth, desiredHeight, width, height int) paneRect {
	w, h := min(desiredWidth, width), min(desiredHeight, height)
	return paneRect{x: (width - w) / 2, y: (height - h) / 2, w: w, h: h}
}

func (m *Model) handleResize(width, height int) {
	m.width, m.height = max(width, 20), max(height, 10)
	m.recalculateLayout()
}

func (m *Model) recalculateLayout() {
	w, h := m.width, m.height
	home := m.activeThreadID == ""
	top := 0
	if m.toastText != "" {
		top = 1
	}
	m.sidebarRect = paneRect{}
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
	maxRows := max(min(max(h/3, 6), h-chrome-statusRows-1), 1)
	m.composer = m.composer.SetPlaceholder(m.placeholder()).Resize(cw, maxRows)
	ch := len(m.composerBox(cw).Lines)
	queueH := min(len(m.queuedRuns()), 1)
	m.queueRect, m.popupRect, m.timelineRect, m.wordmarkRect = paneRect{}, paneRect{}, paneRect{}, paneRect{}
	if home {
		logoH := logoHeight
		if h < 18 || w < logoWidth {
			logoH = 1
		}
		x := (w - cw) / 2
		cy := max(top+(h-top-ch+logoH+1)/2, top+logoH+1)
		cy = max(min(cy, h-ch-statusRows), top)
		popupH := m.composer.PopupHeight(cy - top)
		m.wordmarkRect = paneRect{x: x, y: cy - logoH - 1, w: cw, h: logoH}
		m.composerRect = paneRect{x: x, y: cy, w: cw, h: ch}
		m.popupRect = paneRect{x: x, y: cy - popupH, w: cw, h: popupH}
		m.statusRect = paneRect{x: x, y: cy + ch, w: cw, h: statusRows}
		return
	}
	cy := max(h-statusRows-ch, top)
	popupH := m.composer.PopupHeight(cy - top - queueH)
	m.composerRect = paneRect{x: margin, y: cy, w: cw, h: ch}
	m.queueRect = paneRect{x: margin, y: cy - queueH, w: cw, h: queueH}
	m.popupRect = paneRect{x: margin, y: cy - queueH - popupH, w: cw, h: popupH}
	m.statusRect = paneRect{x: margin, y: cy + ch, w: cw, h: statusRows}
	m.timelineRect = paneRect{x: margin, y: top, w: cw, h: m.queueRect.y - top}
	m.timeline.SetSize(cw, m.timelineRect.h)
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

func (m Model) wordmark() string {
	if m.wordmarkRect.h < 4 {
		return lipgloss.PlaceHorizontal(m.wordmarkRect.w, lipgloss.Center, m.theme.Bold.Render("xocode"))
	}
	xo := []string{"           ", "▄   ▄ ▄▄▄▄▄", " ▀▄▀  █   █", "▀   ▀ ▀▀▀▀▀"}
	code := []string{"                ▄      ", "▄▄▄▄ ▄▄▄▄▄ ▄▄▄▄ █ ▄▄▄▄▄", "█    █   █ █    █ █▄▄▄█", "▀▀▀▀ ▀▀▀▀▀ ▀▀▀▀▀▀ ▀▄▄▄▄"}
	var lines []string
	for i := range xo {
		lines = append(lines, m.theme.Muted.Render(xo[i])+" "+m.theme.Bold.Render(code[i]))
	}
	return lipgloss.PlaceHorizontal(m.wordmarkRect.w, lipgloss.Center, strings.Join(lines, "\n"))
}

func (m Model) View() tea.View {
	view := tea.NewView(m.render())
	view.AltScreen = true
	view.MouseMode = tea.MouseModeCellMotion
	return view
}

func (m Model) drawThread(buf *lipgloss.Canvas) {
	if m.activeThreadID == "" {
		m.wordmarkRect.draw(buf, m.wordmark(), nil)
	} else {
		transcript := m.theme.Muted.Render("Loading thread…")
		if m.activeProj != nil {
			transcript = m.timeline.View()
		}
		m.timelineRect.draw(buf, transcript, nil)
		if queued := m.queuedRuns(); len(queued) > 0 {
			m.queueRect.draw(buf, m.queuedRow(m.queueRect.w, queued), m.theme.Palette.Panel)
		}
	}
	box := m.composerBox(m.composerRect.w)
	edge := m.composerRect
	edge.y, edge.h = edge.y+len(box.Lines)-1, 1
	body := m.composerRect
	body.h = len(box.Lines) - 1
	body.draw(buf, strings.Join(box.Lines[:body.h], "\n"), m.theme.Palette.Element)
	edge.draw(buf, box.Lines[body.h], nil)
	m.statusRect.draw(buf, m.statusLine(m.statusRect.w), nil)
	if m.popupRect.h > 0 {
		m.popupRect.draw(buf, strings.Join(m.composer.Popup(m.popupRect.w, m.popupRect.h), "\n"), m.theme.Palette.Panel)
	}
}

func (m Model) render() string {
	w, h := m.width, m.height
	buf := lipgloss.NewCanvas(w, h)
	if m.diff != nil {
		m.drawDiff(buf)
	} else {
		m.drawThread(buf)
	}
	var overlay string
	switch m.overlay {
	case OverlayNewThread:
		overlay = m.newModal.View(w, h)
	case OverlayRollbackConfirm:
		overlay = m.rollback.View(w, h)
	}
	paintBackground(buf, buf.Bounds(), m.theme.Bg)
	if m.sidebarVisible() {
		if m.sidebarOverlaid() {
			ui.Dim(buf, buf.Bounds(), m.theme.Palette.Text)
		}
		m.sidebarRect.draw(buf, m.sidebarView(), m.theme.Palette.Panel)
	}
	if overlay != "" || len(m.dialogs) > 0 {
		ui.Dim(buf, buf.Bounds(), m.theme.Palette.Text)
	}
	if overlay != "" {
		centeredRect(lipgloss.Width(overlay), lipgloss.Height(overlay), w, h).draw(buf, overlay, m.theme.SurfaceAlt)
	}
	if m.chord == chordLeader {
		lines := m.leaderLegend(w)
		paneRect{y: h - len(lines), w: w, h: len(lines)}.draw(buf, strings.Join(lines, "\n"), m.theme.Palette.Panel)
	}
	if len(m.dialogs) > 0 {
		panel := m.dialogs[len(m.dialogs)-1].Panel(m.screenSize())
		area := panel.Area
		paneRect{x: area.Min.X, y: area.Min.Y, w: area.Dx(), h: area.Dy()}.draw(buf, panel.Content, m.theme.Palette.Panel)
	}
	if m.toastText != "" {
		toast := paneRect{w: w, h: 1}
		toast.draw(buf, m.renderToastBar(w), m.theme.Bg)
	}
	return buf.Render()
}
