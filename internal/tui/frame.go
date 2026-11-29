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
	contextDockWidth = 108
	contextWidth     = 42
)

func centeredRect(desiredWidth, desiredHeight, width, height int) paneRect {
	w, h := min(desiredWidth, width), min(desiredHeight, height)
	return paneRect{x: (width - w) / 2, y: (height - h) / 2, w: w, h: h}
}

func (m *Model) handleResize(width, height int) {
	w := max(width, 20)
	if (w >= contextDockWidth) != (m.width >= contextDockWidth) {
		m.showInspector = m.activeThreadID != "" && w >= contextDockWidth
		m.diffMaximized = false
		m.inspector.SetMaximized(false)
		if !m.showInspector && m.focus == FocusInspector {
			m.setFocus(FocusComposer)
		}
	}
	m.width, m.height = w, max(height, 10)
	m.recalculateLayout()
}

func (m Model) contextOverlaid() bool {
	return m.inspectorRect.w > 0 && (m.width < contextDockWidth || m.diffMaximized || m.activeThreadID == "")
}

func (m *Model) recalculateLayout() {
	w, h := m.width, m.height
	home := m.activeThreadID == ""
	dock := m.showInspector && !home && !m.diffMaximized && w >= contextDockWidth
	top := 0
	if m.toastText != "" {
		top = 1
	}
	bottom := h - 1
	m.inspectorRect = paneRect{}
	columnW := w
	if m.showInspector {
		pw := min(w, contextWidth)
		if m.diffMaximized {
			pw = w
		}
		m.inspectorRect = paneRect{x: w - pw, y: top, w: pw, h: bottom - top}
		if dock {
			columnW -= pw
		}
	}
	m.inspector.SetSize(m.inspectorRect.w, m.inspectorRect.h)

	m.sidebarRect = paneRect{}
	if m.showSidebar {
		m.sidebarRect = centeredRect(min(w-2, 72), min(h-2, 28), w, h)
		m.sidebar.SetSize(m.sidebarRect.w, m.sidebarRect.h)
	}

	margin := 2
	if w < 60 {
		margin = 1
	}
	cw := columnW - 2*margin
	ch := 5
	if h < 26 {
		ch = 4
	}
	queued := m.queuedRuns()
	queueH := m.composer.QueuedBarHeight(queued)
	popupH := m.composer.PopupHeight()
	m.queueRect, m.timelineRect, m.wordmarkRect = paneRect{}, paneRect{}, paneRect{}
	if home {
		cw = min(cw, 75)
		logoH := 4
		if h < 18 || w < 39 {
			logoH = 1
		}
		x := (w - cw) / 2
		cy := top + (bottom-top-ch+logoH+1)/2
		popupH = min(popupH, max(bottom-top-ch, 0))
		cy = min(cy, bottom-ch-popupH)
		m.wordmarkRect = paneRect{x: x, y: cy - logoH - 1, w: cw, h: logoH}
		m.composerRect = paneRect{x: x, y: cy, w: cw, h: ch}
		m.popupRect = paneRect{x: x, y: cy + ch, w: cw, h: popupH}
	} else {
		if !dock {
			top++
		}
		cy := bottom - ch - 1
		popupH = min(popupH, max(cy-top-queueH-1, 1))
		m.composerRect = paneRect{x: margin, y: cy, w: cw, h: ch}
		m.queueRect = paneRect{x: margin, y: cy - queueH, w: cw, h: queueH}
		m.popupRect = paneRect{x: margin, y: cy - queueH - popupH, w: cw, h: popupH}
		m.timelineRect = paneRect{x: margin, y: top, w: cw, h: m.popupRect.y - top}
		m.timeline.SetSize(cw, m.timelineRect.h)
	}
	m.composer.SetSize(cw, ch)
	m.updateComposerPillRects(m.composerRect.y, ch, queued)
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

func (m Model) render() string {
	w, h := m.width, m.height
	buf := lipgloss.NewCanvas(w, h)
	queued := m.queuedRuns()
	if m.activeThreadID == "" {
		m.wordmarkRect.draw(buf, m.wordmark(), nil)
	} else {
		if m.timelineRect.y > 0 && (m.inspectorRect.w == 0 || m.contextOverlaid()) {
			title := "Loading thread…"
			if shell := m.activeShell(); shell != nil {
				title = shell.Title
			}
			paneRect{x: m.timelineRect.x, y: m.timelineRect.y - 1, w: m.timelineRect.w, h: 1}.draw(buf, m.theme.PaneTitle.Render(title), nil)
		}
		m.timelineRect.draw(buf, m.timeline.View(), nil)
		if m.queueRect.h > 0 {
			m.queueRect.draw(buf, m.composer.QueuedBarView(m.queueRect.w, queued), m.theme.Surface)
		}
	}
	if m.popupRect.h > 0 {
		m.popupRect.draw(buf, m.composer.PopupView(m.popupRect.w, m.popupRect.h), m.theme.Surface)
	}
	m.composerRect.draw(buf, m.composer.View(m.buildComposerRenderCtx(queued)), m.theme.SurfaceAlt)
	if m.inspectorRect.w > 0 {
		m.inspectorRect.draw(buf, m.inspector.View(), m.theme.Surface)
	}
	paneRect{y: h - 1, w: w, h: 1}.draw(buf, m.renderFooterBar(w), nil)
	if m.showSidebar {
		m.sidebarRect.draw(buf, m.sidebar.View(), m.theme.SurfaceAlt)
	}
	var overlay string
	switch m.overlay {
	case OverlayNewThread:
		overlay = m.newModal.View(w, h)
	case OverlayModelPicker:
		overlay = m.modelPicker.View(w, h)
	case OverlayRollbackConfirm:
		overlay = m.rollback.View(w, h)
	case OverlayRenameThread:
		overlay = m.renameModal.View(w, h)
	case OverlayDeleteConfirm:
		overlay = m.deleteModal.View(w, h)
	}
	paintBackground(buf, buf.Bounds(), m.theme.Bg)
	if overlay != "" || len(m.dialogs) > 0 {
		ui.Dim(buf, buf.Bounds(), m.theme.Palette.Text)
	}
	if overlay != "" {
		centeredRect(lipgloss.Width(overlay), lipgloss.Height(overlay), w, h).draw(buf, overlay, m.theme.SurfaceAlt)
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
