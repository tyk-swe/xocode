package diffview

import (
	"fmt"
	"slices"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const (
	listMinWidth = 100
	listWidth    = 36
	listGap      = 1
)

type SplitToggleResult uint8

const (
	SplitToggled SplitToggleResult = iota
	SplitAutoHidList
	SplitTooNarrow
)

type View struct {
	locations      map[int]location
	anchor, cursor int
	selecting      bool
	palette        ui.Palette
	files          []File
	width          int
	height         int
	selected       int
	listOffset     int
	offset         int
	single         bool
	split          bool
	listHidden     bool
	listAutoHidden bool
	searchQuery    string
	matches        []searchMatch
	matchIndex     int
	lineRows       map[lineKey]int
	rows           []bodyRow
	fileStarts     []int
	hunkStarts     []int
}

func New(palette ui.Palette) View {
	return View{palette: palette, cursor: -1, matchIndex: -1}
}

func (v View) Split() bool {
	return v.split
}

func (v View) CanSplit() bool {
	return v.width >= splitMinWidth
}

func (v View) EffectiveSplit() bool {
	return v.split && v.bodyWidth() >= splitMinWidth
}

func (v View) HasSearch() bool {
	return v.searchQuery != ""
}

func (v View) ToggleSplit() (View, SplitToggleResult) {
	if v.EffectiveSplit() {
		v.split = false
		if v.listAutoHidden {
			v.listHidden = false
			v.listAutoHidden = false
		}
		return v.layout(), SplitToggled
	}
	if !v.CanSplit() {
		v.split = false
		return v, SplitTooNarrow
	}
	v.split = true
	result := SplitToggled
	if v.bodyWidth() < splitMinWidth && !v.listHidden {
		v.listHidden = true
		v.listAutoHidden = true
		result = SplitAutoHidList
	}
	return v.layout(), result
}

func (v View) SetPalette(palette ui.Palette) View {
	v.palette = palette
	return v.layout()
}

func (v View) WithFiles(files []File) View {
	path := v.selectedPath()
	v.files = files
	v.selected = max(slices.IndexFunc(files, func(file File) bool { return file.Path == path }), 0)
	if v.searchQuery != "" {
		v.matches = v.findMatches(v.searchQuery)
		if len(v.matches) == 0 {
			v.matchIndex = -1
		} else if v.matchIndex < 0 || v.matchIndex >= len(v.matches) {
			v.matchIndex = 0
		}
	}
	return v.layout()
}

func (v View) Resize(width, height int) View {
	if width == v.width && height == v.height {
		return v
	}
	v.width, v.height = width, height
	return v.layout()
}

func (v View) Totals() (files, added, removed int) {
	for _, file := range v.files {
		added += file.Added
		removed += file.Removed
	}
	return len(v.files), added, removed
}

func (v View) Key(key string) (View, bool) {
	switch key {
	case "v":
		if v.selecting {
			return v.ClearSelection(), true
		}
		return v.selectRow(v.currentLine()), true
	case "j", "down":
		return v.moveCursor(1), true
	case "k", "up":
		return v.moveCursor(-1), true
	case "pgdown":
		return v.Scroll(v.height), true
	case "pgup":
		return v.Scroll(-v.height), true
	case "ctrl+d":
		return v.Scroll(v.height / 2), true
	case "ctrl+u":
		return v.Scroll(-v.height / 2), true
	case "g", "home":
		return v.Scroll(-len(v.rows)), true
	case "G", "end":
		return v.Scroll(len(v.rows)), true
	case "n":
		return v.selectFile(v.selected + 1), true
	case "p":
		return v.selectFile(v.selected - 1), true
	case "]":
		return v.nextHunk(), true
	case "[":
		return v.previousHunk(), true
	case "s":
		v.single = !v.single
		return v.layout(), true
	case "S":
		next, _ := v.ToggleSplit()
		return next, true
	case "b":
		v.listHidden = !v.listHidden
		v.listAutoHidden = false
		return v.layout(), true
	default:
		return v, false
	}
}

func (v View) Scroll(delta int) View {
	if !v.selecting {
		v.cursor = -1
	}
	v.offset = v.clampOffset(v.offset + delta)
	if !v.single {
		for i, start := range v.fileStarts {
			if start <= v.offset {
				v.selected = i
			}
		}
	}
	return v
}

func (v View) CanShowList() bool {
	return v.width >= listMinWidth
}

func (v View) Files() []File {
	return slices.Clone(v.files)
}

func (v View) SelectedFile() int {
	return v.selected
}

func (v View) SelectFile(index int) View {
	return v.selectFile(index)
}

func (v View) ListColumns() int {
	return v.listColumns()
}

func (v View) ScrollList(delta int) View {
	limit := max(len(v.files)-v.height, 0)
	v.listOffset = min(max(v.listOffset+delta, 0), limit)
	return v
}

func (v View) Click(x, y int) View {
	if x >= v.listColumns() && y >= 0 && y < v.height {
		return v.selectRow(v.offset + y)
	}
	if x >= v.listColumns() || y < 0 || y >= v.height {
		return v
	}
	if i := v.listStart() + y; i < len(v.files) {
		return v.selectFile(i)
	}
	return v
}

func (v View) selectedPath() string {
	if v.selected >= len(v.files) {
		return ""
	}
	return v.files[v.selected].Path
}

func (v View) selectFile(i int) View {
	v.cursor = -1
	v.selecting = false
	if len(v.files) == 0 {
		return v
	}
	v.selected = min(max(i, 0), len(v.files)-1)
	if v.selected < v.listOffset {
		v.listOffset = v.selected
	} else if v.height > 0 && v.selected >= v.listOffset+v.height {
		v.listOffset = v.selected - v.height + 1
	}
	if v.single {
		v.offset = 0
		return v.layout()
	}
	v.offset = v.clampOffset(v.fileStarts[v.selected])
	return v
}

func (v View) nextHunk() View {
	for _, start := range v.hunkStarts {
		if start > v.offset && v.clampOffset(start) > v.offset {
			return v.Scroll(start - v.offset)
		}
	}
	return v
}

func (v View) previousHunk() View {
	for _, start := range slices.Backward(v.hunkStarts) {
		if start < v.offset {
			return v.Scroll(start - v.offset)
		}
	}
	return v
}

func (v View) clampOffset(offset int) int {
	return min(max(offset, 0), max(len(v.rows)-v.height, 0))
}

func (v View) listColumns() int {
	if v.width < listMinWidth || v.listHidden {
		return 0
	}
	return listWidth
}

func (v View) bodyWidth() int {
	if columns := v.listColumns(); columns > 0 {
		return max(v.width-columns-listGap, 1)
	}
	return max(v.width, 1)
}

func (v View) layout() View {
	v.cursor = -1
	v.selecting = false
	return v.layoutRows()
}

func (v View) layoutRows() View {
	v.locations = make(map[int]location)
	v.lineRows = make(map[lineKey]int)
	var rows []bodyRow
	var fileStarts, hunkStarts []int
	width := v.bodyWidth()
	activeKey, hasActive := v.activeMatchKey()
	for i, file := range v.files {
		if v.single && i != v.selected {
			fileStarts = append(fileStarts, 0)
			continue
		}
		if len(rows) > 0 {
			rows = append(rows, bodyRow{kind: rowRaw})
		}
		start := len(rows)
		fileStarts = append(fileStarts, start)
		v.lineRows[lineKey{file: i, hunk: -1, line: -1}] = start
		activeHeader := hasActive && activeKey.file == i && activeKey.hunk == -1
		rows = append(rows, bodyRow{kind: rowRaw, raw: v.fileHeader(file, width, activeHeader)})
		opts := renderOptions{
			split:      v.split,
			activeHunk: activeKey.hunk,
			activeLine: activeKey.line,
			hasActive:  hasActive && activeKey.file == i && activeKey.hunk >= 0,
		}
		rec := rowRecorder{
			markLocation: func(row int, line Line) {
				v.locations[start+1+row] = location{i, line}
			},
			markLine: func(hunkIdx, lineIdx, row int) {
				v.lineRows[lineKey{file: i, hunk: hunkIdx, line: lineIdx}] = start + 1 + row
			},
		}
		hunkRows, hunks := buildHunkRows(v.palette, file, width, opts, rec)
		for _, hunk := range hunks {
			hunkStarts = append(hunkStarts, start+1+hunk)
		}
		rows = append(rows, hunkRows...)
	}
	v.rows, v.fileStarts, v.hunkStarts = rows, fileStarts, hunkStarts
	v.offset = v.clampOffset(v.offset)
	if v.cursor >= 0 {
		if _, ok := v.locations[v.cursor]; !ok {
			v.cursor = -1
		}
	}
	return v
}

func (v View) fileHeader(file File, width int, activeMatch bool) string {
	title := file.Path
	if file.PreviousPath != "" {
		title = file.PreviousPath + " -> " + file.Path
	}
	titleStyle := lipgloss.NewStyle().Foreground(v.palette.Text).Bold(true)
	renderedTitle := highlightText(ui.Sanitize(title), titleStyle, v.palette, v.searchQuery, activeMatch)
	header := " " + v.statusMark(file.Status, lipgloss.NewStyle()) + " " +
		renderedTitle +
		"  " + v.counts(file, lipgloss.NewStyle())
	return ansi.Truncate(header, width, "…")
}

func (v View) statusMark(status checkpoint.FileChangeStatus, base lipgloss.Style) string {
	letter, color := "M", v.palette.Warning
	switch status {
	case checkpoint.FileAdded:
		letter, color = "A", v.palette.Success
	case checkpoint.FileDeleted:
		letter, color = "D", v.palette.Error
	case checkpoint.FileRenamed:
		letter = "R"
	case checkpoint.FileCopied:
		letter = "C"
	}
	return base.Foreground(color).Render(letter)
}

func (v View) counts(file File, base lipgloss.Style) string {
	var parts []string
	if file.Added > 0 {
		parts = append(parts, base.Foreground(v.palette.Diff.Added).Render(fmt.Sprintf("+%d", file.Added)))
	}
	if file.Removed > 0 {
		parts = append(parts, base.Foreground(v.palette.Diff.Removed).Render(fmt.Sprintf("-%d", file.Removed)))
	}
	return strings.Join(parts, base.Render(" "))
}

func (v View) listStart() int {
	limit := max(len(v.files)-v.height, 0)
	return min(max(v.listOffset, 0), limit)
}

func (v View) listRow(i int) string {
	base := lipgloss.NewStyle().Background(v.palette.Panel)
	if i == v.selected {
		base = base.Background(v.palette.Selected)
	}
	if i >= len(v.files) {
		return lipgloss.NewStyle().Background(v.palette.Panel).Render(strings.Repeat(" ", listWidth))
	}
	file := v.files[i]
	counts := v.counts(file, base)
	room := max(listWidth-ansi.StringWidth(counts)-5, 1)
	name := ui.Sanitize(file.Path)
	if overflow := ansi.StringWidth(name) - room; overflow > 0 {
		name = ansi.TruncateLeft(name, overflow+1, "…")
	}
	gap := strings.Repeat(" ", max(room-ansi.StringWidth(name), 0)+1)
	return base.Render(" ") + v.statusMark(file.Status, base) + base.Render(" ") +
		base.Foreground(v.palette.Text).Render(name) + base.Render(gap) + counts + base.Render(" ")
}

func (v View) rowStateAt(i int) rowState {
	if v.selecting && i >= min(v.anchor, v.cursor) && i <= max(v.anchor, v.cursor) {
		if i == v.cursor {
			return rowSelectedCursor
		}
		return rowSelected
	}
	if !v.selecting && i == v.cursor {
		return rowCursor
	}
	return rowNormal
}

func (v View) Render() string {
	rows := make([]string, max(v.height, 0))
	width := v.bodyWidth()
	for y := range rows {
		line := ""
		if i := v.offset + y; i < len(v.rows) {
			line = renderBodyRow(v.palette, v.rows[i], v.searchQuery, v.rowStateAt(i))
		}
		if v.listColumns() > 0 {
			line = v.listRow(v.listStart()+y) + strings.Repeat(" ", listGap) + ansi.Truncate(line, width, "")
		}
		rows[y] = line
	}
	return strings.Join(rows, "\n")
}
