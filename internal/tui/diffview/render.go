package diffview

import (
	"fmt"
	"image/color"
	"path"
	"strconv"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const minNumberWidth = 2

type rowColors struct {
	sign   string
	mark   color.Color
	gutter color.Color
	body   color.Color
}

func Hunks(palette ui.Palette, file File, width int) (lines []string, starts []int) {
	return renderHunks(palette, file, width, nil)
}

func renderHunks(palette ui.Palette, file File, width int, mark func(int, Line)) (lines []string, starts []int) {
	if len(file.Hunks) == 0 {
		return []string{ui.Fg(palette.Muted).Render(ui.Truncate(emptyNote(file), width))}, nil
	}
	numberWidth := 0
	if !file.Snippet {
		numberWidth = minNumberWidth
		for _, hunk := range file.Hunks {
			for _, line := range hunk.Lines {
				numberWidth = max(numberWidth, len(strconv.Itoa(line.Number)))
			}
		}
	}
	band := ui.Fg(palette.Diff.Hunk).Background(palette.Panel).Width(width)
	for _, hunk := range file.Hunks {
		starts = append(starts, len(lines))
		if !file.Snippet {
			lines = append(lines, band.Render(ui.Truncate(" "+strings.TrimSpace(hunk.Header), width)))
		}
		lines = append(lines, hunkRows(palette, path.Base(file.Path), hunk, numberWidth, width, func(i int, line Line) {
			if mark != nil {
				mark(len(lines)+i, line)
			}
		})...)
	}
	if file.Truncated {
		lines = append(lines, ui.Fg(palette.Muted).Render(ui.Truncate("Diff truncated", width)))
	}
	return lines, starts
}

func emptyNote(file File) string {
	switch {
	case file.Binary:
		return "Binary file"
	case file.Truncated:
		return "Not shown because the diff was truncated"
	default:
		return "No content changes"
	}
}

func hunkRows(palette ui.Palette, language string, hunk Hunk, numberWidth, width int, mark func(int, Line)) []string {
	before := highlightSide(palette, language, hunk, Added)
	after := highlightSide(palette, language, hunk, Removed)
	gutterWidth := 0
	if numberWidth > 0 {
		gutterWidth = numberWidth + 2
	}
	contentWidth := max(width-gutterWidth-3-1, 1)
	var rows []string
	for i, line := range hunk.Lines {
		spans, colors := after[i], rowColors{sign: " ", mark: palette.Muted, gutter: palette.Panel, body: palette.Panel}
		switch line.Op {
		case Added:
			colors = rowColors{sign: "+", mark: palette.Diff.Added, gutter: palette.Diff.AddedGutter, body: palette.Diff.AddedBg}
		case Removed:
			spans, colors = before[i], rowColors{sign: "-", mark: palette.Diff.Removed, gutter: palette.Diff.RemovedGutter, body: palette.Diff.RemovedBg}
		}
		gutter := lipgloss.NewStyle().Foreground(palette.Diff.LineNumber).Background(colors.gutter)
		body := lipgloss.NewStyle().Foreground(palette.Text).Background(colors.body)
		number, sign := strconv.Itoa(line.Number), colors.sign
		for _, wrapped := range ui.Wrap(spans, contentWidth) {
			text := ui.Render(wrapped, body)
			padding := strings.Repeat(" ", max(contentWidth-ansi.StringWidth(text), 0)+1)
			margin := ""
			if gutterWidth > 0 {
				margin = gutter.Render(fmt.Sprintf(" %*s ", numberWidth, number))
			}
			mark(len(rows), line)
			rows = append(rows, margin+body.Foreground(colors.mark).Render(" "+sign+" ")+text+body.Render(padding))
			number, sign = "", " "
		}
	}
	return rows
}

func highlightSide(palette ui.Palette, language string, hunk Hunk, skipped Op) map[int][]ui.Span {
	var indexes []int
	var source []string
	for i, line := range hunk.Lines {
		if line.Op != skipped {
			indexes = append(indexes, i)
			source = append(source, ui.Sanitize(line.Text))
		}
	}
	highlighted := palette.Highlight(strings.Join(source, "\n"), language)
	spans := make(map[int][]ui.Span, len(indexes))
	for position, i := range indexes {
		spans[i] = highlighted[position]
	}
	return spans
}
