package diffview

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const (
	listMinWidth       = 100
	listWidth          = 36
	listGap            = 1
	DefaultExpandLines = 20
)

type ExpandDirection uint8

const (
	ExpandAround ExpandDirection = iota
	ExpandUp
	ExpandDown
	ExpandAll
)

type ExpandTarget struct {
	FileIndex  int
	FilePath   string
	RepoDir    string
	RepoPath   string
	ContentRef string
	HunkIndex  int
	Direction  ExpandDirection
	CanExpand  bool
	HasLines   bool
}

type hunkRef struct {
	file int
	hunk int
}

type SplitToggleResult uint8

const (
	SplitToggled SplitToggleResult = iota
	SplitAutoHidList
	SplitTooNarrow
)

type View struct {
	locations      map[int]location
	rowHunks       map[int]hunkRef
	anchor, cursor int
	selecting      bool
	leftSide       bool
	splitRange     bool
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
		return v.reflow(), SplitToggled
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
	return v.reflow(), result
}

func (v View) SetPalette(palette ui.Palette) View {
	v.palette = palette
	return v.reflow()
}

func (v View) WithFiles(files []File) View {
	selectedPath := v.selectedPath()
	cursorLoc, hasCursor := v.locations[v.cursor]
	cursorFilePath := ""
	if hasCursor && cursorLoc.file >= 0 && cursorLoc.file < len(v.files) {
		cursorFilePath = v.files[cursorLoc.file].Path
	}
	oldCursor := v.cursor
	oldOffset := v.offset

	prevByPath := make(map[string]File, len(v.files))
	for _, old := range v.files {
		prevByPath[old.Path] = old
	}

	reconciled := make([]File, len(files))
	for i, incoming := range files {
		incoming.patchHash = hashHunks(incoming.Hunks)
		if prev, ok := prevByPath[incoming.Path]; ok {
			sameContent := prev.ContentRef == incoming.ContentRef &&
				prev.RepoDir == incoming.RepoDir &&
				prev.RepoPath == incoming.RepoPath &&
				prev.patchHash == incoming.patchHash
			if sameContent {
				if len(incoming.FullLines) == 0 && len(prev.FullLines) > 0 {
					incoming.FullLines = prev.FullLines
				}
				incoming.ExpandDisabled = incoming.ExpandDisabled || prev.ExpandDisabled
				incoming.expandAll = prev.expandAll
				incoming.expandedRanges = slices.Clone(prev.expandedRanges)
				if fileCanExpand(incoming) && len(incoming.FullLines) > 0 && (incoming.expandAll || len(incoming.expandedRanges) > 0) {
					if nextHunks, changed := reapplyExpandedRanges(incoming.Hunks, incoming.FullLines, incoming.expandAll, incoming.expandedRanges); changed {
						incoming.Hunks = nextHunks
					}
				}
			} else if fileCanExpand(incoming) && (prev.expandAll || len(prev.expandedRanges) > 0) {
				incoming.expandAll = prev.expandAll
				incoming.expandedRanges = slices.Clone(prev.expandedRanges)
				incoming.needsReload = true
			}
		}
		reconciled[i] = incoming
	}

	v.files = reconciled
	v.selected = max(slices.IndexFunc(v.files, func(file File) bool { return file.Path == selectedPath }), 0)
	if v.searchQuery != "" {
		v.matches = v.findMatches(v.searchQuery)
		if len(v.matches) == 0 {
			v.matchIndex = -1
		} else if v.matchIndex < 0 || v.matchIndex >= len(v.matches) {
			v.matchIndex = 0
		}
	}
	v = v.layout()

	newCursor := -1
	if hasCursor && oldCursor >= 0 && cursorFilePath != "" {
		if newFileIdx := slices.IndexFunc(v.files, func(file File) bool { return file.Path == cursorFilePath }); newFileIdx >= 0 {
			targetLoc := cursorLoc
			targetLoc.file = newFileIdx
			newCursor = findMatchingLocationRow(v.locations, targetLoc)
		}
	}
	if newCursor >= 0 {
		v.cursor = newCursor
		v.offset = v.clampOffset(oldOffset + (newCursor - oldCursor))
	} else {
		v.offset = v.clampOffset(oldOffset)
	}
	return v
}

func (v View) Resize(width, height int) View {
	if width == v.width && height == v.height {
		return v
	}
	v.width, v.height = width, height
	return v.reflow()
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
		return v.reflow(), true
	case "S":
		next, _ := v.ToggleSplit()
		return next, true
	case "b":
		v.listHidden = !v.listHidden
		v.listAutoHidden = false
		return v.reflow(), true
	case "x":
		target := v.ExpandTarget()
		if !target.CanExpand || !target.HasLines {
			return v, false
		}
		next, _ := v.ExpandContext(target.FileIndex, target.HunkIndex, target.Direction, DefaultExpandLines)
		return next, true
	case "X":
		target := v.ExpandTarget()
		if !target.CanExpand || !target.HasLines {
			return v, false
		}
		next, _ := v.ExpandContext(target.FileIndex, target.HunkIndex, ExpandAll, 0)
		return next, true
	default:
		return v, false
	}
}

func (v View) Scroll(delta int) View {
	if !v.selecting {
		v.cursor = -1
		v.leftSide = false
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
		index := v.offset + y
		if index < len(v.rows) && v.rows[index].kind == rowSplit {
			row := v.rows[index]
			col := x - (v.width - v.bodyWidth())
			left := col < row.leftWidth
			if col < 0 || col == row.leftWidth || !row.hasCell(left) {
				return v
			}
			if left != v.leftSide {
				v.selecting = false
			}
			v.leftSide = left
		}
		return v.selectRow(index)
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
	v.leftSide = false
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

func (v View) reflow() View {
	next := v.layout()
	if v.cursor < 0 {
		return next
	}
	key := func(row int) lineKey {
		if left := v.rows[row].left; v.leftSide && left != nil {
			return left.key
		}
		at := v.locations[row]
		return lineKey{file: at.file, hunk: at.hunk, line: at.lineIdx}
	}
	cursor, ok := next.lineRows[key(v.cursor)]
	if !ok {
		return next
	}
	next.cursor = cursor
	next.offset = next.clampOffset(cursor - min(v.cursor-v.offset, max(next.height-1, 0)))
	next.leftSide = v.leftSide || v.locations[v.cursor].line.Op == Removed
	if v.selecting {
		next.anchor, next.selecting = next.lineRows[key(v.anchor)]
		if next.rows[cursor].kind == rowSplit && !v.splitRange {
			selection, err := v.Selection()
			if err != nil {
				return next.ClearSelection()
			}
			next.leftSide = selection.Side == "old"
			next.splitRange = true
		}
	}
	return next
}

func (v View) layout() View {
	v.cursor = -1
	v.selecting = false
	v.leftSide = false
	return v.layoutRows()
}

func (v View) layoutRows() View {
	v.locations = make(map[int]location)
	v.rowHunks = make(map[int]hunkRef)
	v.lineRows = make(map[lineKey]int)
	var rows []bodyRow
	var fileStarts, hunkStarts []int
	width := v.bodyWidth()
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
		rows = append(rows, bodyRow{kind: rowFileHeader, fileIndex: i})
		opts := renderOptions{
			split:     v.split,
			fileIndex: i,
		}
		rec := rowRecorder{
			markLocation: func(row, hunkIdx, lineIdx int, line Line) {
				v.locations[start+1+row] = location{file: i, hunk: hunkIdx, lineIdx: lineIdx, line: line}
			},
			markLine: func(hunkIdx, lineIdx, row int) {
				v.lineRows[lineKey{file: i, hunk: hunkIdx, line: lineIdx}] = start + 1 + row
			},
			markHunk: func(hunkIdx, row int) {
				v.rowHunks[start+1+row] = hunkRef{file: i, hunk: hunkIdx}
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

func fileCanExpand(file File) bool {
	if file.Binary || file.Truncated || file.Snippet || file.ExpandDisabled || file.Status == checkpoint.FileDeleted {
		return false
	}
	return len(file.Hunks) > 0
}

func (v View) ExpandTarget() ExpandTarget {
	if len(v.files) == 0 {
		return ExpandTarget{}
	}
	fileIdx := v.selected
	hunkIdx := 0
	dir := ExpandAround
	if v.cursor >= 0 {
		if at, ok := v.locations[v.cursor]; ok && at.file >= 0 && at.file < len(v.files) {
			fileIdx = at.file
			hunkIdx = at.hunk
			file := v.files[fileIdx]
			if hunkIdx >= 0 && hunkIdx < len(file.Hunks) {
				hunk := file.Hunks[hunkIdx]
				switch {
				case len(hunk.Lines) > 1 && at.lineIdx == 0:
					dir = ExpandUp
				case len(hunk.Lines) > 1 && at.lineIdx == len(hunk.Lines)-1:
					dir = ExpandDown
				}
			}
		}
	} else {
		found := false
		for i := v.offset; i < min(len(v.rows), v.offset+max(v.height, 1)); i++ {
			if ref, ok := v.rowHunks[i]; ok && ref.file == fileIdx {
				hunkIdx = ref.hunk
				found = true
				break
			}
			if at, ok := v.locations[i]; ok && at.file == fileIdx {
				hunkIdx = at.hunk
				found = true
				break
			}
		}
		if !found && fileIdx >= 0 && fileIdx < len(v.files) {
			hunkIdx = 0
		}
	}
	if fileIdx < 0 || fileIdx >= len(v.files) {
		return ExpandTarget{}
	}
	file := v.files[fileIdx]
	canExpand := fileCanExpand(file)
	return ExpandTarget{
		FileIndex:  fileIdx,
		FilePath:   file.Path,
		RepoDir:    file.RepoDir,
		RepoPath:   file.RepoPath,
		ContentRef: file.ContentRef,
		HunkIndex:  min(max(hunkIdx, 0), max(len(file.Hunks)-1, 0)),
		Direction:  dir,
		CanExpand:  canExpand,
		HasLines:   canExpand && len(file.FullLines) > 0,
	}
}

func (v View) FindFile(path, contentRef string) int {
	return slices.IndexFunc(v.files, func(file File) bool {
		return file.Path == path && file.ContentRef == contentRef
	})
}

func (v View) FilesNeedingReload() []ExpandTarget {
	var out []ExpandTarget
	for i, file := range v.files {
		if !file.needsReload || !fileCanExpand(file) {
			continue
		}
		out = append(out, ExpandTarget{
			FileIndex:  i,
			FilePath:   file.Path,
			RepoDir:    file.RepoDir,
			RepoPath:   file.RepoPath,
			ContentRef: file.ContentRef,
			CanExpand:  true,
		})
	}
	return out
}

func (v View) WithFileLines(fileIdx int, lines []string) View {
	if fileIdx < 0 || fileIdx >= len(v.files) {
		return v
	}
	nextFiles := slices.Clone(v.files)
	file := nextFiles[fileIdx]
	file.FullLines = slices.Clone(lines)
	file.needsReload = false
	nextFiles[fileIdx] = file
	v.files = nextFiles
	return v
}

func (v View) WithReloadedFileLines(fileIdx int, lines []string) View {
	v = v.WithFileLines(fileIdx, lines)
	if fileIdx < 0 || fileIdx >= len(v.files) {
		return v
	}
	file := v.files[fileIdx]
	if !fileCanExpand(file) || len(file.FullLines) == 0 || (!file.expandAll && len(file.expandedRanges) == 0) {
		return v
	}
	nextHunks, changed := reapplyExpandedRanges(file.Hunks, file.FullLines, file.expandAll, file.expandedRanges)
	if !changed {
		return v
	}
	return v.applyExpandedFileHunks(fileIdx, file, nextHunks)
}

func (v View) DisableFileExpand(fileIdx int) View {
	if fileIdx < 0 || fileIdx >= len(v.files) {
		return v
	}
	nextFiles := slices.Clone(v.files)
	file := nextFiles[fileIdx]
	file.ExpandDisabled = true
	nextFiles[fileIdx] = file
	v.files = nextFiles
	return v
}

func (v View) ExpandContext(fileIdx, hunkIdx int, dir ExpandDirection, count int) (View, bool) {
	if fileIdx < 0 || fileIdx >= len(v.files) {
		return v, false
	}
	file := v.files[fileIdx]
	if !fileCanExpand(file) || len(file.FullLines) == 0 || hunkIdx < 0 || hunkIdx >= len(file.Hunks) {
		return v, false
	}

	nextHunks, addedRanges, changed := expandFileHunks(file.Hunks, file.FullLines, hunkIdx, dir, count)
	if !changed {
		return v, false
	}

	if dir == ExpandAll {
		file.expandAll = true
		file.expandedRanges = nil
	} else {
		file.expandedRanges = mergeExpandedRanges(file.expandedRanges, addedRanges)
	}
	return v.applyExpandedFileHunks(fileIdx, file, nextHunks), true
}

func (v View) applyExpandedFileHunks(fileIdx int, file File, nextHunks []Hunk) View {
	cursorLoc, hasCursor := v.locations[v.cursor]
	anchorLoc, hasAnchor := v.locations[v.anchor]
	wasSelecting := v.selecting
	wasLeft := v.leftSide
	oldCursor := v.cursor
	oldOffset := v.offset

	nextFiles := slices.Clone(v.files)
	file.Hunks = nextHunks
	nextFiles[fileIdx] = file
	v.files = nextFiles

	if v.searchQuery != "" {
		v.matches = v.findMatches(v.searchQuery)
		if len(v.matches) == 0 {
			v.matchIndex = -1
		} else if v.matchIndex < 0 || v.matchIndex >= len(v.matches) {
			v.matchIndex = 0
		}
	}

	v = v.layout()

	newCursor := -1
	if hasCursor && oldCursor >= 0 {
		newCursor = findMatchingLocationRow(v.locations, cursorLoc)
	}
	newAnchor := -1
	if wasSelecting && hasAnchor {
		newAnchor = findMatchingLocationRow(v.locations, anchorLoc)
	}
	if wasSelecting && newAnchor >= 0 && newCursor >= 0 {
		v.selecting = true
		v.anchor = newAnchor
		v.cursor = newCursor
	} else if newCursor >= 0 {
		v.cursor = newCursor
	}
	if newCursor >= 0 && oldCursor >= 0 {
		v.leftSide = wasLeft
		v.offset = v.clampOffset(oldOffset + (newCursor - oldCursor))
	} else {
		v.offset = v.clampOffset(oldOffset)
	}
	return v
}

func findMatchingLocationRow(locations map[int]location, target location) int {
	best := -1
	for row, loc := range locations {
		if loc.file != target.file || loc.line.Op != target.line.Op {
			continue
		}
		if loc.line.Old == target.line.Old && loc.line.Number == target.line.Number {
			if best < 0 || row < best {
				best = row
			}
		}
	}
	return best
}

func hunkOldBefore(h Hunk) int {
	if h.OldCount == 0 {
		return h.OldStart
	}
	return h.OldStart - 1
}

func hunkOldEnd(h Hunk) int {
	if h.OldCount == 0 {
		return h.OldStart
	}
	return h.OldStart + h.OldCount - 1
}

func hunkNewBefore(h Hunk) int {
	if h.NewCount == 0 {
		return h.NewStart
	}
	return h.NewStart - 1
}

func hunkNewEnd(h Hunk) int {
	if h.NewCount == 0 {
		return h.NewStart
	}
	return h.NewStart + h.NewCount - 1
}

func formatExpandedHunkHeader(h Hunk) string {
	suffix := ""
	if idx := strings.Index(h.Header, "@@"); idx >= 0 {
		rest := h.Header[idx+2:]
		if end := strings.Index(rest, "@@"); end >= 0 {
			suffix = rest[end+2:]
		}
	}
	return fmt.Sprintf("@@ -%d,%d +%d,%d @@%s", h.OldStart, h.OldCount, h.NewStart, h.NewCount, suffix)
}

func buildContextLines(fullLines []string, startNew, endNew, startOld int) []Line {
	if endNew < startNew || startNew < 1 || endNew > len(fullLines) {
		return nil
	}
	out := make([]Line, 0, endNew-startNew+1)
	for n := startNew; n <= endNew; n++ {
		out = append(out, Line{
			Old:    startOld + (n - startNew),
			Op:     Context,
			Number: n,
			Text:   fullLines[n-1],
		})
	}
	return out
}

func prependContextToHunk(h Hunk, fullLines []string, startNew, endNew int) Hunk {
	count := endNew - startNew + 1
	if count <= 0 {
		return h
	}
	oldBefore := hunkOldBefore(h)
	startOld := oldBefore - count + 1
	if startOld < 1 {
		shift := 1 - startOld
		startOld = 1
		startNew += shift
		count = endNew - startNew + 1
		if count <= 0 {
			return h
		}
	}
	added := buildContextLines(fullLines, startNew, endNew, startOld)
	if len(added) == 0 {
		return h
	}
	h.Lines = slices.Concat(added, h.Lines)
	if h.OldCount == 0 {
		h.OldStart = startOld
	} else {
		h.OldStart -= len(added)
	}
	h.OldCount += len(added)
	if h.NewCount == 0 {
		h.NewStart = startNew
	} else {
		h.NewStart -= len(added)
	}
	h.NewCount += len(added)
	h.Header = formatExpandedHunkHeader(h)
	return h
}

func appendContextToHunk(h Hunk, fullLines []string, startNew, endNew int) Hunk {
	count := endNew - startNew + 1
	if count <= 0 {
		return h
	}
	startOld := hunkOldEnd(h) + 1
	added := buildContextLines(fullLines, startNew, endNew, startOld)
	if len(added) == 0 {
		return h
	}
	h.Lines = slices.Concat(h.Lines, added)
	if h.OldCount == 0 {
		h.OldStart = startOld
	}
	h.OldCount += len(added)
	if h.NewCount == 0 {
		h.NewStart = startNew
	}
	h.NewCount += len(added)
	h.Header = formatExpandedHunkHeader(h)
	return h
}

func mergeAdjacentHunks(hunks []Hunk) []Hunk {
	if len(hunks) < 2 {
		return hunks
	}
	out := make([]Hunk, 0, len(hunks))
	out = append(out, hunks[0])
	for i := 1; i < len(hunks); i++ {
		prev := out[len(out)-1]
		curr := hunks[i]
		if hunkNewEnd(prev) >= hunkNewBefore(curr) {
			prev.Lines = slices.Concat(prev.Lines, curr.Lines)
			prev.OldCount += curr.OldCount
			prev.NewCount += curr.NewCount
			prev.Header = formatExpandedHunkHeader(prev)
			out[len(out)-1] = prev
			continue
		}
		out = append(out, curr)
	}
	return out
}

func hashHunks(hunks []Hunk) [32]byte {
	h := sha256.New()
	for _, hunk := range hunks {
		h.Write([]byte(hunk.Header))
		h.Write([]byte{0})
		h.Write([]byte(strconv.Itoa(hunk.OldStart)))
		h.Write([]byte{','})
		h.Write([]byte(strconv.Itoa(hunk.OldCount)))
		h.Write([]byte{'/'})
		h.Write([]byte(strconv.Itoa(hunk.NewStart)))
		h.Write([]byte{','})
		h.Write([]byte(strconv.Itoa(hunk.NewCount)))
		h.Write([]byte{0})
		for _, line := range hunk.Lines {
			h.Write([]byte(strconv.Itoa(int(line.Op))))
			h.Write([]byte{':'})
			h.Write([]byte(strconv.Itoa(line.Old)))
			h.Write([]byte{':'})
			h.Write([]byte(strconv.Itoa(line.Number)))
			h.Write([]byte{':'})
			h.Write([]byte(line.Text))
			h.Write([]byte{0})
		}
		h.Write([]byte{1})
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func mergeExpandedRanges(existing, added []expandedRange) []expandedRange {
	combined := make([]expandedRange, 0, len(existing)+len(added))
	for _, r := range existing {
		if r.startNew > 0 && r.startNew <= r.endNew {
			combined = append(combined, r)
		}
	}
	for _, r := range added {
		if r.startNew > 0 && r.startNew <= r.endNew {
			combined = append(combined, r)
		}
	}
	if len(combined) == 0 {
		return nil
	}
	slices.SortFunc(combined, func(a, b expandedRange) int {
		if c := cmp.Compare(a.startNew, b.startNew); c != 0 {
			return c
		}
		return cmp.Compare(a.endNew, b.endNew)
	})
	merged := combined[:1]
	for _, r := range combined[1:] {
		last := &merged[len(merged)-1]
		if r.startNew <= last.endNew+1 {
			last.endNew = max(last.endNew, r.endNew)
		} else {
			merged = append(merged, r)
		}
	}
	return merged
}

func findRangeCovering(ranges []expandedRange, line int) (expandedRange, bool) {
	for _, r := range ranges {
		if r.startNew <= line && line <= r.endNew {
			return r, true
		}
	}
	return expandedRange{}, false
}

func reapplyExpandedRanges(hunks []Hunk, fullLines []string, expandAll bool, ranges []expandedRange) ([]Hunk, bool) {
	if len(hunks) == 0 || len(fullLines) == 0 {
		return hunks, false
	}
	if expandAll {
		next, _, changed := expandFileHunks(hunks, fullLines, 0, ExpandAll, 0)
		return next, changed
	}
	if len(ranges) == 0 {
		return hunks, false
	}
	next := slices.Clone(hunks)
	totalLines := len(fullLines)
	changed := false

	if gapEnd := min(hunkNewBefore(next[0]), totalLines); gapEnd >= 1 {
		if r, ok := findRangeCovering(ranges, gapEnd); ok {
			before := len(next[0].Lines)
			next[0] = prependContextToHunk(next[0], fullLines, max(1, r.startNew), gapEnd)
			if len(next[0].Lines) > before {
				changed = true
			}
		}
	}

	for i := 0; i < len(next)-1; i++ {
		gapStart := hunkNewEnd(next[i]) + 1
		gapEnd := min(hunkNewBefore(next[i+1]), totalLines)
		if gapStart > gapEnd {
			continue
		}
		if r, ok := findRangeCovering(ranges, gapStart); ok {
			end := min(r.endNew, gapEnd)
			before := len(next[i].Lines)
			next[i] = appendContextToHunk(next[i], fullLines, gapStart, end)
			if len(next[i].Lines) > before {
				changed = true
			}
			gapStart = end + 1
		}
		if gapStart <= gapEnd {
			if r, ok := findRangeCovering(ranges, gapEnd); ok {
				start := max(r.startNew, gapStart)
				before := len(next[i+1].Lines)
				next[i+1] = prependContextToHunk(next[i+1], fullLines, start, gapEnd)
				if len(next[i+1].Lines) > before {
					changed = true
				}
			}
		}
	}

	last := len(next) - 1
	if gapStart := hunkNewEnd(next[last]) + 1; gapStart <= totalLines {
		if r, ok := findRangeCovering(ranges, gapStart); ok {
			before := len(next[last].Lines)
			next[last] = appendContextToHunk(next[last], fullLines, gapStart, min(r.endNew, totalLines))
			if len(next[last].Lines) > before {
				changed = true
			}
		}
	}

	if !changed {
		return hunks, false
	}
	return mergeAdjacentHunks(next), true
}

func expandFileHunks(hunks []Hunk, fullLines []string, hunkIdx int, dir ExpandDirection, count int) ([]Hunk, []expandedRange, bool) {
	if len(hunks) == 0 || len(fullLines) == 0 {
		return hunks, nil, false
	}
	next := slices.Clone(hunks)
	totalLines := len(fullLines)

	if dir == ExpandAll {
		changed := false
		if startBefore := hunkNewBefore(next[0]); startBefore >= 1 {
			next[0] = prependContextToHunk(next[0], fullLines, 1, startBefore)
			changed = true
		}
		for i := 0; i < len(next)-1; i++ {
			gapStart := hunkNewEnd(next[i]) + 1
			gapEnd := hunkNewBefore(next[i+1])
			if gapStart <= gapEnd && gapEnd <= totalLines {
				next[i] = appendContextToHunk(next[i], fullLines, gapStart, gapEnd)
				changed = true
			}
		}
		last := len(next) - 1
		if afterStart := hunkNewEnd(next[last]) + 1; afterStart <= totalLines {
			next[last] = appendContextToHunk(next[last], fullLines, afterStart, totalLines)
			changed = true
		}
		if !changed {
			return hunks, nil, false
		}
		return mergeAdjacentHunks(next), nil, true
	}

	if count <= 0 {
		count = DefaultExpandLines
	}
	var added []expandedRange
	expandAbove := func(idx int) bool {
		minNew := 1
		if idx > 0 {
			minNew = hunkNewEnd(next[idx-1]) + 1
		}
		endNew := min(hunkNewBefore(next[idx]), totalLines)
		if endNew < minNew {
			return false
		}
		startNew := max(minNew, endNew-count+1)
		before := len(next[idx].Lines)
		next[idx] = prependContextToHunk(next[idx], fullLines, startNew, endNew)
		addedCount := len(next[idx].Lines) - before
		if addedCount <= 0 {
			return false
		}
		added = append(added, expandedRange{startNew: endNew - addedCount + 1, endNew: endNew})
		return true
	}
	expandBelow := func(idx int) bool {
		maxNew := totalLines
		if idx+1 < len(next) {
			maxNew = min(hunkNewBefore(next[idx+1]), totalLines)
		}
		startNew := hunkNewEnd(next[idx]) + 1
		if startNew > maxNew {
			return false
		}
		endNew := min(maxNew, startNew+count-1)
		before := len(next[idx].Lines)
		next[idx] = appendContextToHunk(next[idx], fullLines, startNew, endNew)
		addedCount := len(next[idx].Lines) - before
		if addedCount <= 0 {
			return false
		}
		added = append(added, expandedRange{startNew: startNew, endNew: startNew + addedCount - 1})
		return true
	}

	changed := false
	switch dir {
	case ExpandUp:
		changed = expandAbove(hunkIdx)
		if !changed {
			changed = expandBelow(hunkIdx)
		}
	case ExpandDown:
		changed = expandBelow(hunkIdx)
		if !changed {
			changed = expandAbove(hunkIdx)
		}
	default:
		up := expandAbove(hunkIdx)
		down := expandBelow(hunkIdx)
		changed = up || down
	}
	if !changed {
		return hunks, nil, false
	}
	return mergeAdjacentHunks(next), added, true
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
		if !v.rangeIncludes(i) {
			return rowNormal
		}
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
	activeKey, hasActive := v.activeMatchKey()
	for y := range rows {
		line := ""
		if i := v.offset + y; i < len(v.rows) {
			row := v.rows[i]
			if row.kind == rowFileHeader && row.fileIndex >= 0 && row.fileIndex < len(v.files) {
				activeHeader := hasActive && activeKey.file == row.fileIndex && activeKey.hunk == -1
				line = v.fileHeader(v.files[row.fileIndex], width, activeHeader)
			} else {
				line = renderBodyRow(v.palette, row, v.searchQuery, activeKey, hasActive, v.rowStateAt(i), v.leftSide)
			}
		}
		if v.listColumns() > 0 {
			line = v.listRow(v.listStart()+y) + strings.Repeat(" ", listGap) + ansi.Truncate(line, width, "")
		}
		rows[y] = line
	}
	return strings.Join(rows, "\n")
}
