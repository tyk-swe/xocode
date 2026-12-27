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
	minNumberWidth       = 2
	SplitMinWidth        = 80
	splitMinWidth        = SplitMinWidth
	selectionBodyAlpha   = 0.6
	selectionGutterAlpha = 0.45
)

type rowColors struct {
	sign   string
	mark   color.Color
	gutter color.Color
	body   color.Color
}

type rowState uint8

const (
	rowNormal rowState = iota
	rowCursor
	rowSelected
	rowSelectedCursor
)

type bodyRowKind uint8

const (
	rowRaw bodyRowKind = iota
	rowFileHeader
	rowUnified
	rowSplit
)

type rowCell struct {
	spans        []ui.Span
	op           Op
	number       string
	sign         string
	numberWidth  int
	gutterWidth  int
	contentWidth int
	key          lineKey
}

type bodyRow struct {
	kind       bodyRowKind
	raw        string
	fileIndex  int
	cell       rowCell
	left       *rowCell
	right      *rowCell
	leftWidth  int
	rightWidth int
}

type renderOptions struct {
	split     bool
	fileIndex int
}

type rowRecorder struct {
	markLocation func(row, hunkIdx, lineIdx int, line Line)
	markLine     func(hunkIdx, lineIdx, row int)
	markHunk     func(hunkIdx, row int)
}

func Hunks(palette ui.Palette, file File, width int) (lines []string, starts []int) {
	rows, starts := buildHunkRows(palette, file, width, renderOptions{}, rowRecorder{})
	lines = make([]string, len(rows))
	for i, row := range rows {
		lines[i] = renderBodyRow(palette, row, "", lineKey{}, false, rowNormal)
	}
	return lines, starts
}

func buildHunkRows(palette ui.Palette, file File, width int, opts renderOptions, rec rowRecorder) (rows []bodyRow, starts []int) {
	if len(file.Hunks) == 0 {
		return []bodyRow{{kind: rowRaw, raw: ui.Fg(palette.Muted).Render(ui.Truncate(emptyNote(file), width))}}, nil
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
		hunkRow := len(rows)
		starts = append(starts, hunkRow)
		if rec.markHunk != nil {
			rec.markHunk(hunkIdx, hunkRow)
		}
		if !file.Snippet {
			rows = append(rows, bodyRow{kind: rowRaw, raw: band.Render(ui.Truncate(" "+strings.TrimSpace(hunk.Header), width))})
		}
		baseRow := len(rows)
		markLoc := func(i, lineIdx int, line Line) {
			if rec.markLocation != nil {
				rec.markLocation(baseRow+i, hunkIdx, lineIdx, line)
			}
		}
		markLine := func(lineIdx, i int) {
			if rec.markLine != nil {
				rec.markLine(hunkIdx, lineIdx, baseRow+i)
			}
		}
		if useSplit {
			rows = append(rows, splitHunkRows(palette, path.Base(file.Path), hunk, numberWidth, width, opts.fileIndex, hunkIdx, markLoc, markLine)...)
		} else {
			rows = append(rows, hunkRows(palette, path.Base(file.Path), hunk, numberWidth, width, opts.fileIndex, hunkIdx, markLoc, markLine)...)
		}
	}
	if file.Truncated {
		rows = append(rows, bodyRow{kind: rowRaw, raw: ui.Fg(palette.Muted).Render(ui.Truncate("Diff truncated", width))})
	}
	return rows, starts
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

func hunkRows(palette ui.Palette, language string, hunk Hunk, numberWidth, width int, fileIdx, hunkIdx int, mark func(int, int, Line), markLine func(int, int)) []bodyRow {
	before := highlightSide(palette, language, hunk, Added)
	after := highlightSide(palette, language, hunk, Removed)
	gutterWidth := 0
	if numberWidth > 0 {
		gutterWidth = numberWidth + 2
	}
	contentWidth := max(width-gutterWidth-3-1, 1)
	var rows []bodyRow
	for i, line := range hunk.Lines {
		spans := after[i]
		if line.Op == Removed {
			spans = before[i]
		}
		colors := colorsForOp(palette, line.Op)
		number, sign := strconv.Itoa(line.Number), colors.sign
		key := lineKey{file: fileIdx, hunk: hunkIdx, line: i}
		for wrapIdx, wrapped := range ui.Wrap(spans, contentWidth) {
			if wrapIdx == 0 && markLine != nil {
				markLine(i, len(rows))
			}
			mark(len(rows), i, line)
			rows = append(rows, bodyRow{
				kind: rowUnified,
				cell: rowCell{
					spans:        wrapped,
					op:           line.Op,
					number:       number,
					sign:         sign,
					numberWidth:  numberWidth,
					gutterWidth:  gutterWidth,
					contentWidth: contentWidth,
					key:          key,
				},
			})
			number, sign = "", " "
		}
	}
	return rows
}

func splitHunkRows(palette ui.Palette, language string, hunk Hunk, numberWidth, width int, fileIdx, hunkIdx int, mark func(int, int, Line), markLine func(int, int)) []bodyRow {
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

	var rows []bodyRow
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
			var leftCell *rowCell
			if leftIdx >= 0 && wrapIdx < len(leftWrapped) {
				line := hunk.Lines[leftIdx]
				num, sign := "", " "
				if wrapIdx == 0 {
					num = strconv.Itoa(line.Old)
					sign = colorsForOp(palette, line.Op).sign
				}
				cell := rowCell{
					spans:        leftWrapped[wrapIdx],
					op:           line.Op,
					number:       num,
					sign:         sign,
					numberWidth:  numberWidth,
					gutterWidth:  gutterWidth,
					contentWidth: leftContent,
					key:          lineKey{file: fileIdx, hunk: hunkIdx, line: leftIdx},
				}
				leftCell = &cell
			}
			var rightCell *rowCell
			if rightIdx >= 0 && wrapIdx < len(rightWrapped) {
				line := hunk.Lines[rightIdx]
				num, sign := "", " "
				if wrapIdx == 0 {
					num = strconv.Itoa(line.Number)
					sign = colorsForOp(palette, line.Op).sign
				}
				cell := rowCell{
					spans:        rightWrapped[wrapIdx],
					op:           line.Op,
					number:       num,
					sign:         sign,
					numberWidth:  numberWidth,
					gutterWidth:  gutterWidth,
					contentWidth: rightContent,
					key:          lineKey{file: fileIdx, hunk: hunkIdx, line: rightIdx},
				}
				rightCell = &cell
			}
			if rightIdx >= 0 {
				mark(rowIdx, rightIdx, hunk.Lines[rightIdx])
			} else if leftIdx >= 0 {
				mark(rowIdx, leftIdx, hunk.Lines[leftIdx])
			}
			rows = append(rows, bodyRow{
				kind:       rowSplit,
				left:       leftCell,
				right:      rightCell,
				leftWidth:  leftWidth,
				rightWidth: rightWidth,
			})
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

func renderBodyRow(palette ui.Palette, row bodyRow, query string, activeKey lineKey, hasActive bool, state rowState) string {
	switch row.kind {
	case rowUnified:
		return renderRowCell(palette, row.cell, query, activeKey, hasActive, state)
	case rowSplit:
		left := renderBlankSplitCell(palette, row.leftWidth, state)
		if row.left != nil {
			left = renderRowCell(palette, *row.left, query, activeKey, hasActive, state)
		}
		right := renderBlankSplitCell(palette, row.rightWidth, state)
		if row.right != nil {
			right = renderRowCell(palette, *row.right, query, activeKey, hasActive, state)
		}
		dividerBg := palette.Panel
		if state == rowSelected || state == rowSelectedCursor {
			dividerBg = ui.Blend(palette.Selected, palette.Panel, selectionBodyAlpha)
		}
		dividerStyle := lipgloss.NewStyle().Foreground(palette.Border).Background(dividerBg)
		if state == rowCursor || state == rowSelectedCursor {
			dividerStyle = dividerStyle.Underline(true)
		}
		return left + dividerStyle.Render("│") + right
	default:
		return row.raw
	}
}

func renderBlankSplitCell(palette ui.Palette, width int, state rowState) string {
	bg := palette.Panel
	if state == rowSelected || state == rowSelectedCursor {
		bg = ui.Blend(palette.Selected, palette.Panel, selectionBodyAlpha)
	}
	style := lipgloss.NewStyle().Background(bg)
	if state == rowCursor || state == rowSelectedCursor {
		style = style.Underline(true)
	}
	return style.Render(strings.Repeat(" ", width))
}

func renderRowCell(palette ui.Palette, cell rowCell, query string, activeKey lineKey, hasActive bool, state rowState) string {
	colors := colorsForOp(palette, cell.op)
	gutterBg := colors.gutter
	bodyBg := colors.body
	if state == rowSelected || state == rowSelectedCursor {
		gutterBg = ui.Blend(palette.Selected, colors.gutter, selectionGutterAlpha)
		bodyBg = ui.Blend(palette.Selected, colors.body, selectionBodyAlpha)
	}
	gutter := lipgloss.NewStyle().Foreground(palette.Diff.LineNumber).Background(gutterBg)
	body := lipgloss.NewStyle().Foreground(palette.Text).Background(bodyBg)
	if state == rowCursor || state == rowSelectedCursor {
		gutter = gutter.Bold(true).Underline(true)
		body = body.Underline(true)
	}
	text := renderSpansWithSearch(cell.spans, body, palette, query, hasActive && cell.key == activeKey)
	padding := strings.Repeat(" ", max(cell.contentWidth-ansi.StringWidth(text), 0)+1)
	margin := ""
	if cell.gutterWidth > 0 {
		margin = gutter.Render(fmt.Sprintf(" %*s ", cell.numberWidth, cell.number))
	}
	return margin + body.Foreground(colors.mark).Render(" "+cell.sign+" ") + text + body.Render(padding)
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
