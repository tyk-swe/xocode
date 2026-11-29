package tui

import (
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/cellbuf"
	"github.com/muesli/termenv"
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
	if m.overlay == OverlayHelp {
		m.helpModal.Resize(m.width, m.height)
	}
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

func (r paneRect) draw(buf *cellbuf.Buffer, content string, bg lipgloss.Color) {
	if r.w <= 0 || r.h <= 0 || r.y < 0 {
		return
	}
	rect := cellbuf.Rect(r.x, r.y, r.w, r.h).Intersect(buf.Bounds())
	cellbuf.SetContentRect(buf, content, rect)
	if bg != "" {
		paintBackground(buf, rect, bg)
	}
}

func paintBackground(buf *cellbuf.Buffer, rect cellbuf.Rectangle, bg lipgloss.Color) {
	var paint ansi.Color
	switch c := lipgloss.ColorProfile().Color(string(bg)).(type) {
	case termenv.RGBColor:
		paint = bg
	case termenv.ANSI256Color:
		paint = ansi.IndexedColor(c)
	case termenv.ANSIColor:
		paint = ansi.BasicColor(c)
	default:
		return
	}
	blank := cellbuf.BlankCell
	blank.Style.Bg = paint
	for _, row := range buf.Lines[rect.Min.Y:rect.Max.Y] {
		for x := rect.Min.X; x < rect.Max.X; x++ {
			if row[x] == nil {
				row[x] = &blank
			} else if row[x].Width > 0 && row[x].Style.Bg == nil {
				row[x].Style.Bg = paint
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

func (m Model) View() string {
	w, h := m.width, m.height
	buf := cellbuf.NewBuffer(w, h)
	queued := m.queuedRuns()
	if m.activeThreadID == "" {
		m.wordmarkRect.draw(buf, m.wordmark(), "")
	} else {
		if m.timelineRect.y > 0 && (m.inspectorRect.w == 0 || m.contextOverlaid()) {
			title := "Loading thread…"
			if shell := m.activeShell(); shell != nil {
				title = shell.Title
			}
			paneRect{x: m.timelineRect.x, y: m.timelineRect.y - 1, w: m.timelineRect.w, h: 1}.draw(buf, m.theme.PaneTitle.Render(title), "")
		}
		m.timelineRect.draw(buf, m.timeline.View(), "")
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
	paneRect{y: h - 1, w: w, h: 1}.draw(buf, m.renderFooterBar(w), "")
	if m.toastText != "" {
		paneRect{w: w, h: 1}.draw(buf, m.renderToastBar(w), "")
	}
	if m.showSidebar {
		m.sidebarRect.draw(buf, m.sidebar.View(), m.theme.SurfaceAlt)
	}
	var dialog string
	switch m.overlay {
	case OverlayPalette:
		dialog = m.palette.View(w, h)
	case OverlayNewThread:
		dialog = m.newModal.View(w, h)
	case OverlayModelPicker:
		dialog = m.modelPicker.View(w, h)
	case OverlayHelp:
		dialog = m.helpModal.View(w, h)
	case OverlayRollbackConfirm:
		dialog = m.rollback.View(w, h)
	case OverlayRenameThread:
		dialog = m.renameModal.View(w, h)
	case OverlayDeleteConfirm:
		dialog = m.deleteModal.View(w, h)
	}
	if dialog != "" {
		centeredRect(lipgloss.Width(dialog), lipgloss.Height(dialog), w, h).draw(buf, dialog, m.theme.SurfaceAlt)
	}
	paintBackground(buf, buf.Bounds(), m.theme.Bg)
	return strings.ReplaceAll(cellbuf.Render(buf), "\r\n", "\n")
}
