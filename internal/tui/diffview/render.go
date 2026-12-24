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

const (
	minNumberWidth = 2
	splitMinWidth  = 80
)

type rowColors struct {
	sign   string
	mark   color.Color
	gutter color.Color
	body   color.Color
}

type renderOptions struct {
	split      bool
	query      string
	activeHunk int
	activeLine int
	hasActive  bool
}

type rowRecorder struct {
	markLocation func(row int, line Line)
	markLine     func(hunkIdx, lineIdx, row int)
}

func Hunks(palette ui.Palette, file File, width int) (lines []string, starts []int) {
	return renderHunks(palette, file, width, renderOptions{}, rowRecorder{})
}

func renderHunks(palette ui.Palette, file File, width int, opts renderOptions, rec rowRecorder) (lines []string, starts []int) {
	if len(file.Hunks) == 0 {
		return []string{ui.Fg(palette.Muted).Render(ui.Truncate(emptyNote(file), width))}, nil
	}
	numberWidth := 0
	if !file.Snippet {
		numberWidth = minNumberWidth
		for _, hunk := range file.Hunks {
			for _, line := range hunk.Lines {
				numberWidth = max(numberWidth, len(strconv.Itoa(line.Number)), len(strconv.Itoa(line.Old)))
			}
		}
	}
	useSplit := opts.split && width >= splitMinWidth
	band := ui.Fg(palette.Diff.Hunk).Background(palette.Panel).Width(width)
	for hunkIdx, hunk := range file.Hunks {
		starts = append(starts, len(lines))
		if !file.Snippet {
			lines = append(lines, band.Render(ui.Truncate(" "+strings.TrimSpace(hunk.Header), width)))
		}
		baseRow := len(lines)
		activeLine := -1
		if opts.hasActive && opts.activeHunk == hunkIdx {
			activeLine = opts.activeLine
		}
		markLoc := func(i int, line Line) {
			if rec.markLocation != nil {
				rec.markLocation(baseRow+i, line)
			}
		}
		markLine := func(lineIdx, i int) {
			if rec.markLine != nil {
				rec.markLine(hunkIdx, lineIdx, baseRow+i)
			}
		}
		if useSplit {
			lines = append(lines, splitHunkRows(palette, path.Base(file.Path), hunk, numberWidth, width, opts.query, activeLine, markLoc, markLine)...)
		} else {
			lines = append(lines, hunkRows(palette, path.Base(file.Path), hunk, numberWidth, width, opts.query, activeLine, markLoc, markLine)...)
		}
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

func colorsForOp(palette ui.Palette, op Op) rowColors {
	switch op {
	case Added:
		return rowColors{sign: "+", mark: palette.Diff.Added, gutter: palette.Diff.AddedGutter, body: palette.Diff.AddedBg}
	case Removed:
		return rowColors{sign: "-", mark: palette.Diff.Removed, gutter: palette.Diff.RemovedGutter, body: palette.Diff.RemovedBg}
	default:
		return rowColors{sign: " ", mark: palette.Muted, gutter: palette.Panel, body: palette.Panel}
	}
}

func hunkRows(palette ui.Palette, language string, hunk Hunk, numberWidth, width int, query string, activeLine int, mark func(int, Line), markLine func(int, int)) []string {
	before := highlightSide(palette, language, hunk, Added)
	after := highlightSide(palette, language, hunk, Removed)
	gutterWidth := 0
	if numberWidth > 0 {
		gutterWidth = numberWidth + 2
	}
	contentWidth := max(width-gutterWidth-3-1, 1)
	var rows []string
	for i, line := range hunk.Lines {
		spans := after[i]
		if line.Op == Removed {
			spans = before[i]
		}
		colors := colorsForOp(palette, line.Op)
		gutter := lipgloss.NewStyle().Foreground(palette.Diff.LineNumber).Background(colors.gutter)
		body := lipgloss.NewStyle().Foreground(palette.Text).Background(colors.body)
		number, sign := strconv.Itoa(line.Number), colors.sign
		active := i == activeLine
		for wrapIdx, wrapped := range ui.Wrap(spans, contentWidth) {
			text := renderSpansWithSearch(wrapped, body, palette, query, active)
			padding := strings.Repeat(" ", max(contentWidth-ansi.StringWidth(text), 0)+1)
			margin := ""
			if gutterWidth > 0 {
				margin = gutter.Render(fmt.Sprintf(" %*s ", numberWidth, number))
			}
			if wrapIdx == 0 && markLine != nil {
				markLine(i, len(rows))
			}
			mark(len(rows), line)
			rows = append(rows, margin+body.Foreground(colors.mark).Render(" "+sign+" ")+text+body.Render(padding))
			number, sign = "", " "
		}
	}
	return rows
}

func splitHunkRows(palette ui.Palette, language string, hunk Hunk, numberWidth, width int, query string, activeLine int, mark func(int, Line), markLine func(int, int)) []string {
	before := highlightSide(palette, language, hunk, Added)
	after := highlightSide(palette, language, hunk, Removed)
	leftWidth := (width - 1) / 2
	rightWidth := width - 1 - leftWidth
	gutterWidth := 0
	if numberWidth > 0 {
		gutterWidth = numberWidth + 2
	}
	leftContent := max(leftWidth-gutterWidth-3-1, 1)
	rightContent := max(rightWidth-gutterWidth-3-1, 1)
	divider := lipgloss.NewStyle().Foreground(palette.Border).Background(palette.Panel).Render("│")
	blankLeft := lipgloss.NewStyle().Background(palette.Panel).Render(strings.Repeat(" ", leftWidth))
	blankRight := lipgloss.NewStyle().Background(palette.Panel).Render(strings.Repeat(" ", rightWidth))

	var rows []string
	emitPair := func(leftIdx, rightIdx int) {
		var leftWrapped, rightWrapped [][]ui.Span
		if leftIdx >= 0 {
			leftWrapped = ui.Wrap(before[leftIdx], leftContent)
		}
		if rightIdx >= 0 {
			rightWrapped = ui.Wrap(after[rightIdx], rightContent)
		}
		count := max(len(leftWrapped), len(rightWrapped), 1)
		for wrapIdx := range count {
			rowIdx := len(rows)
			if wrapIdx == 0 && markLine != nil {
				if leftIdx >= 0 {
					markLine(leftIdx, rowIdx)
				}
				if rightIdx >= 0 && rightIdx != leftIdx {
					markLine(rightIdx, rowIdx)
				}
			}
			leftCell := blankLeft
			if leftIdx >= 0 && wrapIdx < len(leftWrapped) {
				line := hunk.Lines[leftIdx]
				num := ""
				if wrapIdx == 0 {
					num = strconv.Itoa(line.Old)
				}
				leftCell = renderSplitCell(palette, leftWrapped[wrapIdx], numberWidth, gutterWidth, leftContent, colorsForOp(palette, line.Op), num, wrapIdx == 0, query, leftIdx == activeLine)
			}
			rightCell := blankRight
			if rightIdx >= 0 && wrapIdx < len(rightWrapped) {
				line := hunk.Lines[rightIdx]
				num := ""
				if wrapIdx == 0 {
					num = strconv.Itoa(line.Number)
				}
				rightCell = renderSplitCell(palette, rightWrapped[wrapIdx], numberWidth, gutterWidth, rightContent, colorsForOp(palette, line.Op), num, wrapIdx == 0, query, rightIdx == activeLine)
			}
			if rightIdx >= 0 {
				mark(rowIdx, hunk.Lines[rightIdx])
			} else if leftIdx >= 0 {
				mark(rowIdx, hunk.Lines[leftIdx])
			}
			rows = append(rows, leftCell+divider+rightCell)
		}
	}

	for i := 0; i < len(hunk.Lines); {
		if hunk.Lines[i].Op == Context {
			emitPair(i, i)
			i++
			continue
		}
		remStart := i
		for i < len(hunk.Lines) && hunk.Lines[i].Op == Removed {
			i++
		}
		remEnd := i
		addStart := i
		for i < len(hunk.Lines) && hunk.Lines[i].Op == Added {
			i++
		}
		addEnd := i
		remCount := remEnd - remStart
		addCount := addEnd - addStart
		for k := range max(remCount, addCount) {
			leftIdx, rightIdx := -1, -1
			if k < remCount {
				leftIdx = remStart + k
			}
			if k < addCount {
				rightIdx = addStart + k
			}
			emitPair(leftIdx, rightIdx)
		}
	}
	return rows
}

func renderSplitCell(palette ui.Palette, spans []ui.Span, numberWidth, gutterWidth, contentWidth int, colors rowColors, number string, firstWrap bool, query string, active bool) string {
	gutter := lipgloss.NewStyle().Foreground(palette.Diff.LineNumber).Background(colors.gutter)
	body := lipgloss.NewStyle().Foreground(palette.Text).Background(colors.body)
	sign := " "
	if firstWrap {
		sign = colors.sign
	}
	text := renderSpansWithSearch(spans, body, palette, query, active)
	padding := strings.Repeat(" ", max(contentWidth-ansi.StringWidth(text), 0)+1)
	margin := ""
	if gutterWidth > 0 {
		margin = gutter.Render(fmt.Sprintf(" %*s ", numberWidth, number))
	}
	return margin + body.Foreground(colors.mark).Render(" "+sign+" ") + text + body.Render(padding)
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
