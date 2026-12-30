package diffview

import (
	"fmt"
	"strings"
)

type Selection struct {
	OldLine              int
	File, Previous, Side string
	Start, End           int
	Code                 string
}

func (s Selection) Label() string {
	file := s.File
	if s.Previous != "" {
		file = s.Previous + " -> " + file
	}
	return fmt.Sprintf("%s %s lines %d-%d", file, s.Side, s.Start, s.End)
}

func (s Selection) Feedback(source, comment string) string {
	return fmt.Sprintf("%s · %s\n```\n%s\n```\n%s", source, s.Label(), s.Code, comment)
}

func Capture(files []File, path, side string, start, end int) (Selection, error) {
	if end == 0 {
		end = start
	}
	if start <= 0 || end < start || side != "old" && side != "new" {
		return Selection{}, fmt.Errorf("specify side old or new and a positive line range")
	}
	for _, file := range files {
		if file.Path != path && (path == "" || file.PreviousPath != path || side != "old") {
			continue
		}
		if file.Binary {
			return Selection{}, fmt.Errorf("cannot comment on a binary file")
		}
		var code []string
		for _, h := range file.Hunks {
			for _, l := range h.Lines {
				n := l.Number
				if side == "old" {
					n = l.Old
				} else if l.Op == Removed {
					continue
				}
				if n == start+len(code) {
					code = append(code, l.Text)
				}
				if len(code) == end-start+1 {
					return Selection{File: file.Path, Previous: file.PreviousPath, Side: side, Start: start, End: end, OldLine: l.Old, Code: strings.Join(code, "\n")}, nil
				}
			}
		}
	}
	return Selection{}, fmt.Errorf("lines %d-%d on the %s side of %s are missing or truncated", start, end, side, path)
}

type location struct {
	file    int
	hunk    int
	lineIdx int
	line    Line
}

func (v View) ClearSelection() View { v.selecting = false; return v }
func (v View) Selecting() bool      { return v.selecting }

func (v View) Target() (string, int, bool) {
	if len(v.files) == 0 {
		return "", 0, false
	}
	if row := v.currentLine(); row >= 0 {
		if at, ok := v.locations[row]; ok && at.file >= 0 && at.file < len(v.files) {
			return v.files[at.file].Path, at.line.Number, v.files[at.file].Path != ""
		}
	}
	if v.selected < 0 || v.selected >= len(v.files) {
		return "", 0, false
	}
	path := v.files[v.selected].Path
	return path, 0, path != ""
}

func (v View) selectRow(row int) View {
	if _, ok := v.locations[row]; !ok {
		return v
	}
	if !v.selecting || !v.rangeIncludes(row) {
		v.anchor = row
		v.splitRange = v.rows[row].kind == rowSplit
		if v.splitRange && v.rows[row].right == nil {
			v.leftSide = true
		}
	}
	v.selecting, v.cursor, v.selected = true, row, v.locations[row].file
	if row < v.offset {
		v.offset = row
	}
	if row >= v.offset+v.height {
		v.offset = v.clampOffset(row - v.height + 1)
	}
	return v
}

func (v View) currentLine() int {
	if v.cursor >= 0 {
		return v.cursor
	}
	for i := v.offset; i < min(len(v.rows), v.offset+v.height); i++ {
		if at, ok := v.locations[i]; ok && at.file == v.selected {
			return i
		}
	}
	return -1
}

func (v View) rangeIncludes(i int) bool {
	if !v.splitRange {
		return true
	}
	r := v.rows[i]
	if r.kind == rowSplit {
		return r.hasCell(v.leftSide)
	}
	if r.kind != rowUnified {
		return false
	}
	if v.leftSide {
		return r.cell.op != Added
	}
	return r.cell.op != Removed
}

func (v View) moveCursor(step int) View {
	row := v.currentLine()
	if row < 0 {
		return v.Scroll(step)
	}
	for i := row + step; i >= 0 && i < len(v.rows); i += step {
		at, ok := v.locations[i]
		if !ok || v.selecting && at.file != v.locations[v.anchor].file {
			continue
		}
		if v.selecting && !v.rangeIncludes(i) {
			continue
		}
		if !v.selecting {
			v.leftSide = false
		}
		next := v.selectRow(i)
		next.selecting = v.selecting
		next.selected = at.file
		return next
	}
	return v
}

func (v View) Selection() (Selection, error) {
	if !v.selecting {
		if v.selected < len(v.files) {
			file := v.files[v.selected]
			if file.Binary || file.Truncated && len(file.Hunks) == 0 {
				return Selection{}, fmt.Errorf("cannot select code in %s: %s", file.Path, emptyNote(file))
			}
		}
		return Selection{}, fmt.Errorf("press v or click a code line first")
	}
	a, b := min(v.anchor, v.cursor), max(v.anchor, v.cursor)
	first, last := v.locations[a], v.locations[b]
	if first.file != last.file {
		return Selection{}, fmt.Errorf("select a range in one file")
	}
	if v.splitRange {
		if v.leftSide {
			return Capture(v.files, v.files[first.file].Path, "old", v.rows[a].oldNumber, v.rows[b].oldNumber)
		}
		return Capture(v.files, v.files[first.file].Path, "new", first.line.Number, last.line.Number)
	}
	old, newSide := false, false
	for i := a; i <= b; i++ {
		old = old || v.locations[i].line.Op == Removed
		newSide = newSide || v.locations[i].line.Op == Added
	}
	if old && newSide {
		return Selection{}, fmt.Errorf("select lines on one side of the change")
	}
	if old {
		return Capture(v.files, v.files[first.file].Path, "old", first.line.Old, last.line.Old)
	}
	return Capture(v.files, v.files[first.file].Path, "new", first.line.Number, last.line.Number)
}
