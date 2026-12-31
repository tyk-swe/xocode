package transcript

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/tui/ui"
)

type findMatch struct {
	entryIdx       int
	entryKey       string
	lineInSpan     int
	start          int
	end            int
	requiresExpand bool
}

type findState struct {
	open    bool
	editing bool
	query   string
	input   textinput.Model
	matches []findMatch
	active  int
}

type lineMatchRange struct {
	start  int
	end    int
	active bool
}

type findBarHitboxes struct {
	prev  [2]int
	next  [2]int
	close [2]int
}

func (m Model) FindOpen() bool {
	return m.find.open
}

func (m Model) FindEditing() bool {
	return m.find.open && m.find.editing
}

func (m Model) FindStatus() (query string, active, total int) {
	if !m.find.open || len(m.find.matches) == 0 || m.find.active < 0 {
		return m.find.query, 0, len(m.find.matches)
	}
	return m.find.query, m.find.active + 1, len(m.find.matches)
}

func (m Model) findBarHeight() int {
	if m.find.open && m.viewport.Height() > 0 {
		return 1
	}
	return 0
}

func (m Model) OpenFind(query string) Model {
	input := ui.NewInput(m.renderer.palette, "Find in thread…")
	q := query
	if q == "" && m.find.query != "" {
		q = m.find.query
	}
	input.SetValue(q)
	input.CursorEnd()
	input.Focus()
	m.find = findState{
		open:    true,
		editing: true,
		query:   q,
		input:   input,
		active:  -1,
	}
	m = m.recomputeFindMatches("", 0, true)
	return m.revealActiveMatch()
}

func (m Model) OpenFindAt(query, targetID string, occurrence int) Model {
	input := ui.NewInput(m.renderer.palette, "Find in thread…")
	input.SetValue(query)
	input.CursorEnd()
	input.Blur()
	m.find = findState{
		open:    true,
		editing: false,
		query:   query,
		input:   input,
		active:  -1,
	}
	m = m.recomputeFindMatches(targetID, occurrence, true)
	if len(m.find.matches) == 0 && targetID != "" {
		for _, s := range m.spans {
			if entryMatchesTarget(s.entry, targetID) {
				return m.scrollTo(s.start)
			}
		}
	}
	return m.revealActiveMatch()
}

func (m Model) FocusFindInput() Model {
	if !m.find.open {
		return m.OpenFind("")
	}
	m.find.editing = true
	m.find.input.Focus()
	m.find.input.CursorEnd()
	return m.scrollTo(m.offset)
}

func (m Model) SetFindQuery(query string) Model {
	if !m.find.open {
		return m.OpenFind(query)
	}
	m.find.query = query
	m.find.input.SetValue(query)
	m.find.input.CursorEnd()
	m = m.recomputeFindMatches("", 0, true)
	return m.revealActiveMatch()
}

func (m Model) CloseFind() Model {
	if !m.find.open {
		return m
	}
	m.find = findState{}
	return m.scrollTo(m.offset)
}

func (m Model) NextMatch() Model {
	if !m.find.open || len(m.find.matches) == 0 {
		return m
	}
	m.find.active = (m.find.active + 1) % len(m.find.matches)
	return m.revealActiveMatch()
}

func (m Model) PrevMatch() Model {
	if !m.find.open || len(m.find.matches) == 0 {
		return m
	}
	m.find.active = (m.find.active - 1 + len(m.find.matches)) % len(m.find.matches)
	return m.revealActiveMatch()
}

func (m Model) HandleFindKey(msg tea.KeyPressMsg) (Model, tea.Cmd, bool) {
	if !m.find.open {
		return m, nil, false
	}
	key := msg.String()
	switch key {
	case "esc":
		return m.CloseFind(), nil, true
	case "enter":
		return m.NextMatch(), nil, true
	case "shift+enter":
		return m.PrevMatch(), nil, true
	case "ctrl+f":
		return m.FocusFindInput(), nil, true
	}

	if !m.find.editing {
		switch key {
		case "n", "down":
			return m.NextMatch(), nil, true
		case "N", "up":
			return m.PrevMatch(), nil, true
		case "/", "tab":
			return m.FocusFindInput(), nil, true
		default:
			return m, nil, false
		}
	}

	switch key {
	case "tab":
		m.find.editing = false
		m.find.input.Blur()
		return m.scrollTo(m.offset), nil, true
	case "down":
		return m.NextMatch(), nil, true
	case "up":
		return m.PrevMatch(), nil, true
	}

	prev := m.find.input.Value()
	var cmd tea.Cmd
	m.find.input, cmd = m.find.input.Update(msg)
	if value := m.find.input.Value(); value != prev {
		m.find.query = value
		m = m.recomputeFindMatches("", 0, true)
		m = m.revealActiveMatch()
	}
	return m, cmd, true
}

func (m Model) HandleFindPaste(msg tea.PasteMsg) (Model, tea.Cmd, bool) {
	if !m.find.open || !m.find.editing {
		return m, nil, false
	}
	prev := m.find.input.Value()
	var cmd tea.Cmd
	m.find.input, cmd = m.find.input.Update(msg)
	if value := m.find.input.Value(); value != prev {
		m.find.query = value
		m = m.recomputeFindMatches("", 0, true)
		m = m.revealActiveMatch()
	}
	return m, cmd, true
}

func (m Model) handleFindBarClick(col int) Model {
	_, boxes := m.renderFindBarWithBoxes()
	switch {
	case col >= boxes.prev[0] && col < boxes.prev[1]:
		return m.PrevMatch()
	case col >= boxes.next[0] && col < boxes.next[1]:
		return m.NextMatch()
	case col >= boxes.close[0] && col < boxes.close[1]:
		return m.CloseFind()
	default:
		return m.FocusFindInput()
	}
}

func entryMatchesTarget(entry Entry, targetID string) bool {
	if targetID == "" {
		return false
	}
	if entry.MessageID != nil && string(*entry.MessageID) == targetID {
		return true
	}
	if entry.Key == targetID {
		return true
	}
	return slices.Contains(entry.ItemIDs, targetID)
}

func (m Model) activeMatchAnchor() (entryKey string, occInEntry int, ok bool) {
	if m.find.active < 0 || m.find.active >= len(m.find.matches) {
		return "", 0, false
	}
	cur := m.find.matches[m.find.active]
	occ := 0
	for i := 0; i < m.find.active; i++ {
		if m.find.matches[i].entryKey == cur.entryKey {
			occ++
		}
	}
	return cur.entryKey, occ, true
}

func (m Model) recomputeFindMatches(targetID string, targetOccurrence int, resetActive bool) Model {
	if !m.find.open {
		return m
	}
	var anchorKey string
	var anchorOcc int
	var hasAnchor bool
	if !resetActive {
		anchorKey, anchorOcc, hasAnchor = m.activeMatchAnchor()
	}

	matches := m.scanFindMatches(m.find.query)
	m.find.matches = matches
	if len(matches) == 0 {
		m.find.active = -1
		return m
	}

	if targetID != "" {
		wantOcc := max(targetOccurrence, 0)
		seen := 0
		firstInTarget := -1
		for i, match := range matches {
			if match.entryIdx < len(m.spans) && entryMatchesTarget(m.spans[match.entryIdx].entry, targetID) {
				if firstInTarget < 0 {
					firstInTarget = i
				}
				if seen == wantOcc {
					m.find.active = i
					return m
				}
				seen++
			}
		}
		if firstInTarget >= 0 {
			m.find.active = firstInTarget
			return m
		}
	}

	if hasAnchor {
		seen := 0
		firstInAnchor := -1
		for i, match := range matches {
			if match.entryKey == anchorKey {
				if firstInAnchor < 0 {
					firstInAnchor = i
				}
				if seen == anchorOcc {
					m.find.active = i
					return m
				}
				seen++
			}
		}
		if firstInAnchor >= 0 {
			m.find.active = firstInAnchor
			return m
		}
		if m.find.active >= 0 && m.find.active < len(matches) {
			return m
		}
	}

	m.find.active = 0
	return m
}

func (m Model) scanFindMatches(query string) []findMatch {
	if query == "" || len(m.spans) == 0 {
		return nil
	}
	lowerQuery := strings.ToLower(query)
	var matches []findMatch
	for i := range m.spans {
		s := &m.spans[i]
		if !s.expandable || s.open {
			for lineIdx, line := range s.lines {
				ranges := findMatchRanges(ansi.Strip(line), query)
				for _, r := range ranges {
					matches = append(matches, findMatch{
						entryIdx:   i,
						entryKey:   s.entry.Key,
						lineInSpan: lineIdx,
						start:      r[0],
						end:        r[1],
					})
				}
			}
			continue
		}

		if !collapsedSpanMayMatch(s, lowerQuery) {
			continue
		}

		expanded, _ := m.drawBlock(s.entry.Block, true, s.focused, s, false)
		for lineIdx, line := range expanded.lines {
			plain := ansi.Strip(line)
			ranges := findMatchRanges(plain, query)
			if len(ranges) == 0 {
				continue
			}
			visibleCollapsed := lineIdx < len(s.lines) && ansi.Strip(s.lines[lineIdx]) == plain
			for _, r := range ranges {
				matches = append(matches, findMatch{
					entryIdx:       i,
					entryKey:       s.entry.Key,
					lineInSpan:     lineIdx,
					start:          r[0],
					end:            r[1],
					requiresExpand: !visibleCollapsed,
				})
			}
		}
	}
	return matches
}

func collapsedSpanMayMatch(s *span, lowerQuery string) bool {
	if strings.Contains(strings.ToLower(blockSearchText(s.entry.Block)), lowerQuery) {
		return true
	}
	for _, line := range s.lines {
		if strings.Contains(strings.ToLower(ansi.Strip(line)), lowerQuery) {
			return true
		}
	}
	return false
}

func blockSearchText(block Block) string {
	switch b := block.(type) {
	case User:
		if len(b.Attachments) == 0 {
			return b.Text
		}
		return b.Text + "\n" + strings.Join(b.Attachments, " ")
	case Reply:
		return b.Text
	case Thought:
		return b.Title + "\n" + b.Text
	case Tool:
		return b.Call.Label + "\n" + b.Call.Output
	case Explored:
		return exploredBlockText(b)
	case Edit:
		return strings.Join(b.Paths, "\n") + "\n" + editBlockText(b)
	case Shell:
		return b.Command + "\n" + b.Output
	case Todos:
		parts := make([]string, 0, len(b.Steps))
		for _, st := range b.Steps {
			parts = append(parts, st.Text)
		}
		return strings.Join(parts, "\n")
	case Plan:
		return b.Title + "\n" + b.Markdown
	case Subagent:
		return b.Title + "\n" + b.Status + "\n" + b.Body
	case Failure:
		return b.Message + "\n" + b.ResetLine()
	case Notice:
		return b.Text + "\n" + b.Body
	case TurnEnd:
		return b.Model
	default:
		return ""
	}
}

func (m Model) revealActiveMatch() Model {
	if !m.find.open || len(m.find.matches) == 0 || m.find.active < 0 || m.find.active >= len(m.find.matches) {
		return m.scrollTo(m.offset)
	}
	match := m.find.matches[m.find.active]
	if match.requiresExpand && !m.open(match.entryKey) {
		anchorKey, anchorOcc, _ := m.activeMatchAnchor()
		toggled := maps.Clone(m.toggled)
		if toggled == nil {
			toggled = make(map[string]bool, 1)
		}
		toggled[match.entryKey] = true
		m.toggled = toggled
		m = m.layoutSpans(false)
		m = m.recomputeFindMatches(anchorKey, anchorOcc, true)
		if len(m.find.matches) == 0 || m.find.active < 0 || m.find.active >= len(m.find.matches) {
			return m.scrollTo(m.offset)
		}
		match = m.find.matches[m.find.active]
	}
	if match.entryIdx < 0 || match.entryIdx >= len(m.spans) {
		return m.scrollTo(m.offset)
	}
	row := m.spans[match.entryIdx].start + match.lineInSpan
	visible := m.contentHeight()
	if visible <= 0 {
		return m.scrollTo(row)
	}
	if row < m.offset || row >= m.offset+visible {
		return m.scrollTo(row - visible/3)
	}
	return m.scrollTo(m.offset)
}

func (m Model) lineMatchesFor(entryIdx, lineInSpan int) []lineMatchRange {
	if !m.find.open || len(m.find.matches) == 0 {
		return nil
	}
	var out []lineMatchRange
	for i, match := range m.find.matches {
		if match.entryIdx < entryIdx {
			continue
		}
		if match.entryIdx > entryIdx {
			break
		}
		if match.requiresExpand || match.lineInSpan != lineInSpan {
			continue
		}
		out = append(out, lineMatchRange{
			start:  match.start,
			end:    match.end,
			active: i == m.find.active,
		})
	}
	return out
}

func (m Model) renderFindBar() string {
	line, _ := m.renderFindBarWithBoxes()
	return line
}

func (m Model) renderFindBarWithBoxes() (string, findBarHitboxes) {
	w := max(m.width, 1)
	p := m.renderer.palette
	bg := lipgloss.NewStyle().Background(p.Element)
	muted := lipgloss.NewStyle().Foreground(p.Muted).Background(p.Element)
	accent := lipgloss.NewStyle().Foreground(p.Build).Background(p.Element).Bold(true)
	text := lipgloss.NewStyle().Foreground(p.Text).Background(p.Element)

	var status string
	switch {
	case m.find.query == "":
	case len(m.find.matches) == 0:
		status = lipgloss.NewStyle().Foreground(p.Error).Background(p.Element).Render("0/0")
	default:
		status = lipgloss.NewStyle().Foreground(p.Secondary).Background(p.Element).Render(fmt.Sprintf("%d/%d", m.find.active+1, len(m.find.matches)))
	}

	prevLabel := text.Render("↑") + muted.Render(" prev")
	nextLabel := text.Render("↓") + muted.Render(" next")
	closeLabel := text.Render("×") + muted.Render(" esc")
	sep := bg.Render("  ")

	rightParts := make([]string, 0, 4)
	if status != "" {
		rightParts = append(rightParts, status)
	}
	rightParts = append(rightParts, prevLabel, nextLabel, closeLabel)
	right := strings.Join(rightParts, sep)
	rightW := ansi.StringWidth(right)

	prefix := bg.Render(" ") + accent.Render("/") + bg.Render(" ")
	prefixW := ansi.StringWidth(prefix)
	availInput := max(w-prefixW-rightW-3, 4)

	var left string
	if m.find.editing {
		input := m.find.input
		input.SetWidth(availInput)
		left = prefix + input.View()
	} else {
		display := m.find.query
		if display == "" {
			display = muted.Render("Find in thread…")
		} else {
			display = text.Render(ansi.Truncate(display, availInput, "…"))
		}
		left = prefix + display
	}

	leftW := ansi.StringWidth(left)
	gap := max(w-leftW-rightW-1, 1)
	bar := left + bg.Render(strings.Repeat(" ", gap)) + right + bg.Render(" ")
	if bw := ansi.StringWidth(bar); bw > w {
		bar = ansi.Truncate(bar, w, "")
	} else if bw < w {
		bar += bg.Render(strings.Repeat(" ", w-bw))
	}

	closeEnd := w - 1
	closeStart := max(closeEnd-ansi.StringWidth(closeLabel), 0)
	nextEnd := max(closeStart-2, 0)
	nextStart := max(nextEnd-ansi.StringWidth(nextLabel), 0)
	prevEnd := max(nextStart-2, 0)
	prevStart := max(prevEnd-ansi.StringWidth(prevLabel), 0)

	return bar, findBarHitboxes{
		prev:  [2]int{prevStart, prevEnd},
		next:  [2]int{nextStart, nextEnd},
		close: [2]int{closeStart, closeEnd},
	}
}

func findMatchRanges(text, query string) [][2]int {
	if query == "" || text == "" {
		return nil
	}
	qRunes := []rune(strings.ToLower(query))
	if len(qRunes) == 0 {
		return nil
	}
	type runePos struct {
		lower rune
		start int
		end   int
	}
	positions := make([]runePos, 0, len(text))
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		positions = append(positions, runePos{lower: unicode.ToLower(r), start: i, end: i + size})
		i += size
	}
	if len(positions) < len(qRunes) {
		return nil
	}
	var ranges [][2]int
	for i := 0; i <= len(positions)-len(qRunes); {
		matched := true
		for j, qr := range qRunes {
			if positions[i+j].lower != qr {
				matched = false
				break
			}
		}
		if matched {
			ranges = append(ranges, [2]int{positions[i].start, positions[i+len(qRunes)-1].end})
			i += len(qRunes)
			continue
		}
		i++
	}
	return ranges
}

func styleOpenClose(style lipgloss.Style) (string, string) {
	const sentinel = "\x00"
	rendered := style.Render(sentinel)
	idx := strings.Index(rendered, sentinel)
	if idx < 0 {
		return "", ""
	}
	return rendered[:idx], rendered[idx+len(sentinel):]
}

func highlightANSILine(styled string, ranges []lineMatchRange, palette ui.Palette) string {
	if len(ranges) == 0 || styled == "" {
		return styled
	}
	activeOpen, activeClose := styleOpenClose(lipgloss.NewStyle().Background(palette.Warning).Foreground(palette.Screen).Bold(true))
	matchOpen, matchClose := styleOpenClose(lipgloss.NewStyle().Background(palette.Selected).Foreground(palette.Text).Bold(true))

	var out strings.Builder
	out.Grow(len(styled) + len(ranges)*24)

	var activeSGR strings.Builder
	plainPos := 0
	rIdx := 0
	inMatch := false
	curClose := ""

	for i := 0; i < len(styled); {
		if styled[i] == '\x1b' {
			seqEnd := scanANSISequence(styled, i)
			seq := styled[i:seqEnd]
			if seqEnd > i+2 && styled[i+1] == '[' && styled[seqEnd-1] == 'm' {
				if seq == "\x1b[0m" || seq == "\x1b[m" {
					activeSGR.Reset()
				} else {
					activeSGR.WriteString(seq)
				}
			}
			if !inMatch {
				out.WriteString(seq)
			}
			i = seqEnd
			continue
		}

		_, size := utf8.DecodeRuneInString(styled[i:])
		for rIdx < len(ranges) && ranges[rIdx].end <= plainPos {
			rIdx++
		}
		if !inMatch && rIdx < len(ranges) && plainPos >= ranges[rIdx].start && plainPos < ranges[rIdx].end {
			inMatch = true
			if ranges[rIdx].active {
				out.WriteString(activeOpen)
				curClose = activeClose
			} else {
				out.WriteString(matchOpen)
				curClose = matchClose
			}
		}

		out.WriteString(styled[i : i+size])
		plainPos += size
		i += size

		if inMatch && rIdx < len(ranges) && plainPos >= ranges[rIdx].end {
			out.WriteString(curClose)
			if activeSGR.Len() > 0 {
				out.WriteString(activeSGR.String())
			}
			inMatch = false
			curClose = ""
			rIdx++
		}
	}

	if inMatch {
		out.WriteString(curClose)
		if activeSGR.Len() > 0 {
			out.WriteString(activeSGR.String())
		}
	}
	return out.String()
}

func scanANSISequence(s string, start int) int {
	if start+1 >= len(s) {
		return start + 1
	}
	switch s[start+1] {
	case '[':
		for i := start + 2; i < len(s); i++ {
			if s[i] >= 0x40 && s[i] <= 0x7e {
				return i + 1
			}
		}
		return len(s)
	case ']':
		for i := start + 2; i < len(s); i++ {
			if s[i] == '\x07' {
				return i + 1
			}
			if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '\\' {
				return i + 2
			}
		}
		return len(s)
	default:
		return start + 2
	}
}
