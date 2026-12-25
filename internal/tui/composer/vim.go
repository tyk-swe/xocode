package composer

import (
	"slices"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"
)

const vimUndoLimit = 100

type VimMode uint8

const (
	VimInsert VimMode = iota
	VimNormal
)

type vimSnapshot struct {
	value string
	row   int
	col   int
}

type vimState struct {
	enabled        bool
	mode           VimMode
	pending        string
	register       string
	registerLine   bool
	undo           []vimSnapshot
	insertSnapshot *vimSnapshot
}

func (m Model) SetVimMode(enabled bool) Model {
	m.vim.enabled = enabled
	m.vim.mode = VimInsert
	m.vim.pending = ""
	m.vim.insertSnapshot = nil
	if enabled {
		snap := m.vimSnapshotNow()
		m.vim.insertSnapshot = &snap
	}
	return m
}

func (m Model) ToggleVimMode() Model {
	return m.SetVimMode(!m.vim.enabled)
}

func (m Model) VimEnabled() bool {
	return m.vim.enabled
}

func (m Model) VimMode() VimMode {
	return m.vim.mode
}

func (m Model) VimBadge() string {
	if !m.vim.enabled {
		return ""
	}
	if m.vim.mode == VimNormal {
		return "NORMAL"
	}
	return "INSERT"
}

func (m Model) HandleEscape() (Model, bool) {
	if !m.vim.enabled {
		return m, false
	}
	if m.vim.mode == VimInsert {
		m.vim.mode = VimNormal
		m.vim.pending = ""
		m.vim.insertSnapshot = nil
		lines := m.lines()
		row := min(m.input.Line(), len(lines)-1)
		col := m.input.Column()
		if col > 0 {
			col--
		}
		col = clampNormalCol(lines[row], col)
		return m.moveCursor(row, col), true
	}
	if m.vim.pending != "" {
		m.vim.pending = ""
		return m, true
	}
	return m, false
}

func (m Model) enterVimInsert(row, col int) Model {
	m.vim.mode = VimInsert
	m.vim.pending = ""
	m = m.moveCursor(row, col)
	snap := m.vimSnapshotNow()
	m.vim.insertSnapshot = &snap
	return m
}

func (m Model) vimSnapshotNow() vimSnapshot {
	return vimSnapshot{
		value: m.input.Value(),
		row:   m.input.Line(),
		col:   m.input.Column(),
	}
}

func (m Model) pushVimUndo(snap vimSnapshot) Model {
	undo := append(slices.Clip(m.vim.undo), snap)
	if len(undo) > vimUndoLimit {
		undo = undo[len(undo)-vimUndoLimit:]
	}
	m.vim.undo = undo
	return m
}

func (m Model) lines() []string {
	return strings.Split(m.input.Value(), "\n")
}

func (m Model) runeLines() [][]rune {
	raw := m.lines()
	out := make([][]rune, len(raw))
	for i, line := range raw {
		out[i] = []rune(line)
	}
	return out
}

func clampNormalCol(line string, col int) int {
	n := len([]rune(line))
	if n == 0 {
		return 0
	}
	return min(max(col, 0), n-1)
}

func (m Model) moveCursor(row, col int) Model {
	maxRow := max(m.input.LineCount()-1, 0)
	targetRow := min(max(row, 0), maxRow)
	limit := m.input.LineCount() + 64
	for range limit {
		cur := m.input.Line()
		if cur == targetRow {
			break
		}
		if cur > targetRow {
			m.input.CursorUp()
		} else {
			m.input.CursorDown()
		}
	}
	m.input.SetCursorColumn(max(col, 0))
	return m.sync()
}

func (m Model) setLinesAndCursor(lines []string, row, col int) Model {
	if len(lines) == 0 {
		lines = []string{""}
	}
	m.input.SetValue(strings.Join(lines, "\n"))
	m.recall = -1
	return m.moveCursor(row, col)
}

func (m Model) handleVimNormal(msg tea.KeyPressMsg) Model {
	key := msg.String()
	if m.vim.pending != "" {
		pending := m.vim.pending
		m.vim.pending = ""
		return m.handleVimPending(pending, key)
	}

	lines := m.runeLines()
	row := min(m.input.Line(), len(lines)-1)
	col := min(max(m.input.Column(), 0), max(len(lines[row])-1, 0))

	switch key {
	case "h", "left":
		return m.moveCursor(row, max(col-1, 0))
	case "l", "right":
		return m.moveCursor(row, min(col+1, max(len(lines[row])-1, 0)))
	case "j", "down":
		nextRow := min(row+1, len(lines)-1)
		return m.moveCursor(nextRow, min(col, max(len(lines[nextRow])-1, 0)))
	case "k", "up":
		prevRow := max(row-1, 0)
		return m.moveCursor(prevRow, min(col, max(len(lines[prevRow])-1, 0)))
	case "0":
		return m.moveCursor(row, 0)
	case "$":
		return m.moveCursor(row, max(len(lines[row])-1, 0))
	case "G":
		lastRow := len(lines) - 1
		return m.moveCursor(lastRow, 0)
	case "w":
		nr, nc := nextWordPos(lines, row, col)
		return m.moveCursor(nr, nc)
	case "b":
		nr, nc := prevWordPos(lines, row, col)
		return m.moveCursor(nr, nc)
	case "e":
		nr, nc := endWordPos(lines, row, col)
		return m.moveCursor(nr, nc)
	case "g", "d", "y", "c":
		m.vim.pending = key
		return m
	case "x":
		if len(lines[row]) == 0 {
			return m
		}
		m = m.pushVimUndo(m.vimSnapshotNow())
		line := lines[row]
		m.vim.register = string(line[col])
		m.vim.registerLine = false
		updated := append(slices.Clone(line[:col]), line[col+1:]...)
		raw := m.lines()
		raw[row] = string(updated)
		nextCol := min(col, max(len(updated)-1, 0))
		return m.setLinesAndCursor(raw, row, nextCol)
	case "p":
		return m.vimPaste(lines, row, col)
	case "u":
		if len(m.vim.undo) == 0 {
			return m
		}
		last := m.vim.undo[len(m.vim.undo)-1]
		m.vim.undo = m.vim.undo[:len(m.vim.undo)-1]
		m.input.SetValue(last.value)
		m.recall = -1
		return m.moveCursor(last.row, last.col)
	case "i":
		return m.enterVimInsert(row, col)
	case "a":
		targetCol := col
		if len(lines[row]) > 0 {
			targetCol = min(col+1, len(lines[row]))
		}
		return m.enterVimInsert(row, targetCol)
	case "I":
		targetCol := firstNonSpaceCol(lines[row])
		return m.enterVimInsert(row, targetCol)
	case "A":
		return m.enterVimInsert(row, len(lines[row]))
	case "o":
		m = m.pushVimUndo(m.vimSnapshotNow())
		raw := m.lines()
		raw = slices.Insert(raw, row+1, "")
		m = m.setLinesAndCursor(raw, row+1, 0)
		m.vim.mode = VimInsert
		m.vim.insertSnapshot = nil
		return m
	case "O":
		m = m.pushVimUndo(m.vimSnapshotNow())
		raw := m.lines()
		raw = slices.Insert(raw, row, "")
		m = m.setLinesAndCursor(raw, row, 0)
		m.vim.mode = VimInsert
		m.vim.insertSnapshot = nil
		return m
	case "C":
		return m.vimChangeToEnd(lines, row, col)
	}
	return m
}

func (m Model) handleVimPending(pending, key string) Model {
	lines := m.runeLines()
	row := min(m.input.Line(), len(lines)-1)
	col := min(max(m.input.Column(), 0), max(len(lines[row])-1, 0))

	switch pending {
	case "g":
		if key == "g" {
			return m.moveCursor(0, 0)
		}
	case "d":
		switch key {
		case "d":
			m = m.pushVimUndo(m.vimSnapshotNow())
			raw := m.lines()
			m.vim.register = raw[row]
			m.vim.registerLine = true
			if len(raw) == 1 {
				raw[0] = ""
				return m.setLinesAndCursor(raw, 0, 0)
			}
			raw = slices.Delete(raw, row, row+1)
			nextRow := min(row, len(raw)-1)
			return m.setLinesAndCursor(raw, nextRow, 0)
		case "w":
			line := lines[row]
			if len(line) == 0 {
				return m
			}
			end := deleteWordEndOnLine(line, col)
			if end <= col {
				return m
			}
			m = m.pushVimUndo(m.vimSnapshotNow())
			m.vim.register = string(line[col:end])
			m.vim.registerLine = false
			updated := append(slices.Clone(line[:col]), line[end:]...)
			raw := m.lines()
			raw[row] = string(updated)
			nextCol := min(col, max(len(updated)-1, 0))
			return m.setLinesAndCursor(raw, row, nextCol)
		}
	case "y":
		if key == "y" {
			raw := m.lines()
			m.vim.register = raw[row]
			m.vim.registerLine = true
		}
	case "c":
		switch key {
		case "c":
			m = m.pushVimUndo(m.vimSnapshotNow())
			raw := m.lines()
			m.vim.register = raw[row]
			m.vim.registerLine = true
			raw[row] = ""
			m = m.setLinesAndCursor(raw, row, 0)
			m.vim.mode = VimInsert
			m.vim.insertSnapshot = nil
			return m
		case "w":
			line := lines[row]
			if len(line) == 0 {
				return m.enterVimInsert(row, 0)
			}
			end := changeWordEndOnLine(line, col)
			m = m.pushVimUndo(m.vimSnapshotNow())
			m.vim.register = string(line[col:end])
			m.vim.registerLine = false
			updated := append(slices.Clone(line[:col]), line[end:]...)
			raw := m.lines()
			raw[row] = string(updated)
			m = m.setLinesAndCursor(raw, row, col)
			m.vim.mode = VimInsert
			m.vim.insertSnapshot = nil
			return m
		case "$":
			return m.vimChangeToEnd(lines, row, col)
		case "0":
			line := lines[row]
			if col == 0 {
				return m.enterVimInsert(row, 0)
			}
			m = m.pushVimUndo(m.vimSnapshotNow())
			m.vim.register = string(line[:col])
			m.vim.registerLine = false
			raw := m.lines()
			raw[row] = string(line[col:])
			m = m.setLinesAndCursor(raw, row, 0)
			m.vim.mode = VimInsert
			m.vim.insertSnapshot = nil
			return m
		}
	}
	return m
}

func (m Model) vimChangeToEnd(lines [][]rune, row, col int) Model {
	line := lines[row]
	m = m.pushVimUndo(m.vimSnapshotNow())
	if col < len(line) {
		m.vim.register = string(line[col:])
		m.vim.registerLine = false
		raw := m.lines()
		raw[row] = string(line[:col])
		m = m.setLinesAndCursor(raw, row, col)
	} else {
		m = m.moveCursor(row, col)
	}
	m.vim.mode = VimInsert
	m.vim.insertSnapshot = nil
	return m
}

func (m Model) vimPaste(lines [][]rune, row, col int) Model {
	if !m.vim.registerLine && m.vim.register == "" {
		return m
	}
	m = m.pushVimUndo(m.vimSnapshotNow())
	if m.vim.registerLine {
		raw := m.lines()
		raw = slices.Insert(raw, row+1, m.vim.register)
		return m.setLinesAndCursor(raw, row+1, 0)
	}
	line := lines[row]
	insertAt := 0
	if len(line) > 0 {
		insertAt = min(col+1, len(line))
	}
	pasted := []rune(m.vim.register)
	updated := make([]rune, 0, len(line)+len(pasted))
	updated = append(updated, line[:insertAt]...)
	updated = append(updated, pasted...)
	updated = append(updated, line[insertAt:]...)
	raw := m.lines()
	raw[row] = string(updated)
	return m.setLinesAndCursor(raw, row, insertAt+len(pasted)-1)
}

func firstNonSpaceCol(line []rune) int {
	for i, r := range line {
		if !unicode.IsSpace(r) {
			return i
		}
	}
	return 0
}

func vimCharClass(r rune) int {
	switch {
	case unicode.IsSpace(r):
		return 0
	case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_':
		return 1
	default:
		return 2
	}
}

func nextWordPos(lines [][]rune, row, col int) (int, int) {
	line := lines[row]
	if col < len(line) {
		cls := vimCharClass(line[col])
		if cls != 0 {
			for col < len(line) && vimCharClass(line[col]) == cls {
				col++
			}
		}
		for col < len(line) && vimCharClass(line[col]) == 0 {
			col++
		}
		if col < len(line) {
			return row, col
		}
	}
	for nextRow := row + 1; nextRow < len(lines); nextRow++ {
		nextLine := lines[nextRow]
		if len(nextLine) == 0 {
			return nextRow, 0
		}
		c := 0
		for c < len(nextLine) && vimCharClass(nextLine[c]) == 0 {
			c++
		}
		if c < len(nextLine) {
			return nextRow, c
		}
	}
	lastRow := len(lines) - 1
	return lastRow, max(len(lines[lastRow])-1, 0)
}

func prevWordPos(lines [][]rune, row, col int) (int, int) {
	r, c := row, col
	stepBack := func() bool {
		if c > 0 {
			c--
			return true
		}
		for r > 0 {
			r--
			if len(lines[r]) > 0 {
				c = len(lines[r]) - 1
				return true
			}
		}
		return false
	}
	if !stepBack() {
		return 0, 0
	}
	for len(lines[r]) == 0 || vimCharClass(lines[r][c]) == 0 {
		if !stepBack() {
			return 0, 0
		}
	}
	cls := vimCharClass(lines[r][c])
	for c > 0 && vimCharClass(lines[r][c-1]) == cls {
		c--
	}
	return r, c
}

func endWordPos(lines [][]rune, row, col int) (int, int) {
	r, c := row, col
	stepForward := func() bool {
		if c+1 < len(lines[r]) {
			c++
			return true
		}
		for r+1 < len(lines) {
			r++
			if len(lines[r]) > 0 {
				c = 0
				return true
			}
		}
		return false
	}
	if !stepForward() {
		return r, max(len(lines[r])-1, 0)
	}
	for len(lines[r]) == 0 || vimCharClass(lines[r][c]) == 0 {
		if !stepForward() {
			lastRow := len(lines) - 1
			return lastRow, max(len(lines[lastRow])-1, 0)
		}
	}
	cls := vimCharClass(lines[r][c])
	for c+1 < len(lines[r]) && vimCharClass(lines[r][c+1]) == cls {
		c++
	}
	return r, c
}

func deleteWordEndOnLine(line []rune, col int) int {
	if col >= len(line) {
		return len(line)
	}
	cls := vimCharClass(line[col])
	end := col
	for end < len(line) && vimCharClass(line[end]) == cls {
		end++
	}
	if cls != 0 {
		for end < len(line) && vimCharClass(line[end]) == 0 {
			end++
		}
	}
	return end
}

func changeWordEndOnLine(line []rune, col int) int {
	if col >= len(line) {
		return len(line)
	}
	cls := vimCharClass(line[col])
	end := col
	for end < len(line) && vimCharClass(line[end]) == cls {
		end++
	}
	return end
}
