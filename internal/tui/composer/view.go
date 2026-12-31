package composer

import (
	"image/color"
	"strconv"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/tui/ui"
	"github.com/tyk-swe/xocode/internal/usererr"
)

const (
	barWidth   = 1
	padding    = 2
	frameWidth = barWidth + 2*padding
	minModel   = 5
	nameGap    = 2
)

type Target uint8

const (
	TargetNone Target = iota
	TargetInput
	TargetMode
	TargetModel
	TargetEffort
	TargetSpeed
	TargetPermission
)

type Meta struct {
	Mode           string
	Accent         color.Color
	Model          string
	Provider       string
	Effort         string
	Fast           bool
	Permission     string
	Dangerous      bool
	AdditionalDirs int
	Notice         string
}

type span struct {
	from, to int
	target   Target
}

type Box struct {
	Lines []string
	meta  []span
}

func (b Box) At(x, y int) Target {
	if x < 0 || y < 0 || y >= len(b.Lines)-1 {
		return TargetNone
	}
	if y == len(b.Lines)-2 {
		for _, s := range b.meta {
			if x >= s.from && x < s.to {
				return s.target
			}
		}
	}
	return TargetInput
}

func (m Model) Box(width int, compact bool, meta Meta) Box {
	bar := lipgloss.NewStyle().Foreground(meta.Accent)
	row := func(content string) string {
		return bar.Render("┃") + strings.Repeat(" ", padding) + ansi.Truncate(content, max(width-frameWidth, 0), "…")
	}
	var lines []string
	if !compact {
		lines = append(lines, row(""))
	}
	for line := range strings.SplitSeq(m.input.View(), "\n") {
		lines = append(lines, row(line))
	}
	if !compact {
		lines = append(lines, row(""))
	}
	details, spans := m.details(max(width-frameWidth, 0), meta)
	edge := lipgloss.NewStyle().Background(m.palette.Screen)
	return Box{
		Lines: append(lines, row(details),
			edge.Foreground(meta.Accent).Render("╹")+
				edge.Foreground(m.palette.Element).Render(strings.Repeat("▀", max(width-barWidth, 0)))),
		meta: spans,
	}
}

type detail struct {
	text      string
	style     lipgloss.Style
	target    Target
	separator string
}

func additionalDirBadge(count int) string {
	switch {
	case count <= 0:
		return ""
	case count == 1:
		return "+1 dir"
	default:
		return "+" + strconv.Itoa(count) + " dirs"
	}
}

func (m Model) details(width int, meta Meta) (string, []span) {
	text := lipgloss.NewStyle().Foreground(m.palette.Text)
	muted := lipgloss.NewStyle().Foreground(m.palette.Muted)
	warning := lipgloss.NewStyle().Foreground(m.palette.Warning)
	permission := muted
	if meta.Dangerous {
		permission = warning
	}
	dirBadge := additionalDirBadge(meta.AdditionalDirs)
	build := func(model, provider string) []detail {
		parts := []detail{
			{text: meta.Mode, style: lipgloss.NewStyle().Foreground(meta.Accent), target: TargetMode},
			{text: model, style: text, target: TargetModel, separator: " · "},
			{text: provider, style: muted, target: TargetModel, separator: " "},
			{text: meta.Effort, style: warning.Bold(true), target: TargetEffort, separator: " · "},
			{style: warning, target: TargetSpeed, separator: " · "},
			{text: meta.Permission, style: permission, target: TargetPermission, separator: " · "},
			{text: dirBadge, style: muted, separator: " · "},
			{text: meta.Notice, style: warning, separator: " · "},
		}
		if meta.Fast {
			parts[4].text = "Fast"
		}
		return parts
	}
	measure := func(parts []detail) int {
		total := 0
		for _, part := range parts {
			if part.text != "" {
				total += ansi.StringWidth(part.separator) + ansi.StringWidth(part.text)
			}
		}
		return total
	}
	parts := build(meta.Model, meta.Provider)
	if measure(parts) > width {
		parts = build(meta.Model, "")
	}
	if overflow := measure(parts) - width; overflow > 0 {
		room := max(ansi.StringWidth(meta.Model)-overflow, minModel)
		parts = build(ansi.Truncate(meta.Model, room, "…"), "")
	}
	var line strings.Builder
	var spans []span
	column := barWidth + padding
	for _, part := range parts {
		if part.text == "" {
			continue
		}
		line.WriteString(muted.Render(part.separator) + part.style.Render(part.text))
		column += ansi.StringWidth(part.separator)
		next := column + ansi.StringWidth(part.text)
		spans = append(spans, span{from: column, to: next, target: part.target})
		column = next
	}
	return line.String(), spans
}

func (m Model) PopupHeight(limit int) int {
	return max(min(m.popup.size(), PopupRows, limit), 0)
}

func (m Model) popupStart(height int) int {
	return max(m.popup.cursor-height+1, 0)
}

func (m Model) Popup(width, height int) []string {
	if height <= 0 || m.popup.size() == 0 {
		return nil
	}
	names, notes := m.popup.files, make([]string, m.popup.size())
	if m.popup.kind == popupCommands {
		names = make([]string, len(m.popup.commands))
		for i, command := range m.popup.commands {
			names[i], notes[i] = command.Usage(), command.Title
		}
	}
	column := 0
	for _, name := range names {
		column = max(column, ansi.StringWidth(name)+nameGap)
	}
	inner := max(width-2*barWidth-1, 0)
	column = min(column, inner/2)
	start := m.popupStart(height)
	rows := make([]string, 0, height)
	for i := start; i < min(start+height, len(names)); i++ {
		base := lipgloss.NewStyle().Background(m.palette.Panel)
		marker := m.palette.Border
		if i == m.popup.cursor {
			base = base.Background(m.palette.Selected)
			marker = m.palette.Build
		}
		name := names[i]
		if i == m.popup.cursor && m.popup.err != nil {
			name = usererr.Format(usererr.TUI, m.popup.err)
			marker = m.palette.Warning
		}
		if notes[i] != "" {
			name += strings.Repeat(" ", max(column-ansi.StringWidth(name), 1))
		}
		name = ansi.Truncate(name, inner, "…")
		note := ansi.Truncate(notes[i], max(inner-ansi.StringWidth(name), 0), "…")
		gap := max(inner-ansi.StringWidth(name)-ansi.StringWidth(note), 0)
		rows = append(rows, base.Foreground(marker).Render("┃")+base.Render(" ")+
			base.Foreground(m.palette.Text).Render(name)+base.Foreground(m.palette.Muted).Render(note)+
			base.Render(strings.Repeat(" ", gap))+base.Foreground(m.palette.Border).Render("┃"))
	}
	return rows
}

func (m Model) ClickPopup(row, height int) (Model, string) {
	index := m.popupStart(height) + row
	if row < 0 || row >= height || index >= m.popup.size() {
		return m, ""
	}
	m.popup.cursor = index
	return m.Accept()
}

func QueuedRow(palette ui.Palette, width, count int, held bool, next string, accent color.Color) string {
	muted := lipgloss.NewStyle().Foreground(palette.Muted)
	label := strconv.Itoa(count) + " queued"
	if held {
		label += " (held, /resume)"
	}
	summary := lipgloss.NewStyle().Foreground(palette.Warning).Render(label)
	if next != "" {
		summary += muted.Render(" · " + next)
	}
	return lipgloss.NewStyle().Foreground(accent).Render("┃") + " " +
		ansi.Truncate(summary, max(width-barWidth-1, 0), "…")
}
