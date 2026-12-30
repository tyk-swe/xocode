package diffview

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"charm.land/lipgloss/v2"

	"github.com/tyk-swe/xocode/internal/tui/ui"
)

type lineKey struct {
	file int
	hunk int
	line int
}

type searchMatch struct {
	file int
	hunk int
	line int
}

func (v View) Search(query string) View {
	v.searchQuery = query
	v.matches = v.findMatches(query)
	if len(v.matches) == 0 {
		v.matchIndex = -1
		return v
	}
	v.matchIndex = 0
	return v.revealMatch()
}

func (v View) NextMatch() View {
	if len(v.matches) == 0 {
		return v
	}
	v.matchIndex = (v.matchIndex + 1) % len(v.matches)
	return v.revealMatch()
}

func (v View) PrevMatch() View {
	if len(v.matches) == 0 {
		return v
	}
	v.matchIndex = (v.matchIndex - 1 + len(v.matches)) % len(v.matches)
	return v.revealMatch()
}

func (v View) ClearSearch() View {
	if v.searchQuery == "" && len(v.matches) == 0 {
		return v
	}
	v.searchQuery = ""
	v.matches = nil
	v.matchIndex = -1
	return v
}

func (v View) SearchStatus() (query string, current, total int) {
	if len(v.matches) == 0 || v.matchIndex < 0 {
		return v.searchQuery, 0, len(v.matches)
	}
	return v.searchQuery, v.matchIndex + 1, len(v.matches)
}

func (v View) activeMatchKey() (lineKey, bool) {
	if v.matchIndex < 0 || v.matchIndex >= len(v.matches) {
		return lineKey{}, false
	}
	m := v.matches[v.matchIndex]
	return lineKey{file: m.file, hunk: m.hunk, line: m.line}, true
}

func (v View) findMatches(query string) []searchMatch {
	if query == "" {
		return nil
	}
	var matches []searchMatch
	for fileIdx, file := range v.files {
		title := file.Path
		if file.PreviousPath != "" {
			title = file.PreviousPath + " -> " + file.Path
		}
		if len(findMatchRanges(ui.Sanitize(title), query)) > 0 {
			matches = append(matches, searchMatch{file: fileIdx, hunk: -1, line: -1})
		}
		for hunkIdx, hunk := range file.Hunks {
			for lineIdx, line := range hunk.Lines {
				if len(findMatchRanges(ui.Sanitize(line.Text), query)) > 0 {
					matches = append(matches, searchMatch{file: fileIdx, hunk: hunkIdx, line: lineIdx})
				}
			}
		}
	}
	return matches
}

func (v View) revealMatch() View {
	if v.matchIndex < 0 || v.matchIndex >= len(v.matches) {
		return v
	}
	match := v.matches[v.matchIndex]
	fileChanged := match.file != v.selected
	v.selected = match.file
	v.selecting = false
	v.leftSide = false
	if v.selected < v.listOffset {
		v.listOffset = v.selected
	} else if v.height > 0 && v.selected >= v.listOffset+v.height {
		v.listOffset = v.selected - v.height + 1
	}
	if v.single && fileChanged {
		v = v.layoutRows()
	}
	key := lineKey{file: match.file, hunk: match.hunk, line: match.line}
	if row, ok := v.lineRows[key]; ok {
		if v.height <= 0 || row < v.offset || row >= v.offset+v.height {
			v.offset = v.clampOffset(row - v.height/3)
		}
		if match.hunk >= 0 {
			if at, isCode := v.locations[row]; isCode {
				v.cursor = row
				v.leftSide = v.rows[row].kind == rowSplit && (at.lineIdx != match.line || at.line.Op == Removed)
			} else {
				v.cursor = -1
			}
		} else {
			v.cursor = -1
		}
	}
	return v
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

func searchMatchStyle(palette ui.Palette, active bool) lipgloss.Style {
	if active {
		return lipgloss.NewStyle().Background(palette.Warning).Foreground(palette.Screen).Bold(true)
	}
	return lipgloss.NewStyle().Background(palette.Selected).Foreground(palette.Text).Bold(true)
}

func highlightText(text string, base lipgloss.Style, palette ui.Palette, query string, active bool) string {
	ranges := findMatchRanges(text, query)
	if len(ranges) == 0 {
		return base.Render(text)
	}
	matchStyle := searchMatchStyle(palette, active)
	var out strings.Builder
	pos := 0
	for _, r := range ranges {
		if r[0] > pos {
			out.WriteString(base.Render(text[pos:r[0]]))
		}
		out.WriteString(matchStyle.Render(text[r[0]:r[1]]))
		pos = r[1]
	}
	if pos < len(text) {
		out.WriteString(base.Render(text[pos:]))
	}
	return out.String()
}

func renderSpansWithSearch(spans []ui.Span, base lipgloss.Style, palette ui.Palette, query string, active bool) string {
	if query == "" || len(spans) == 0 {
		return ui.Render(spans, base)
	}
	var plain strings.Builder
	for _, span := range spans {
		plain.WriteString(span.Text)
	}
	ranges := findMatchRanges(plain.String(), query)
	if len(ranges) == 0 {
		return ui.Render(spans, base)
	}
	matchStyle := searchMatchStyle(palette, active)
	var out strings.Builder
	offset := 0
	rIdx := 0
	for _, span := range spans {
		style := base
		if span.Color != nil {
			style = base.Foreground(span.Color)
		}
		spanEnd := offset + len(span.Text)
		pos := 0
		for pos < len(span.Text) {
			for rIdx < len(ranges) && ranges[rIdx][1] <= offset+pos {
				rIdx++
			}
			if rIdx >= len(ranges) || ranges[rIdx][0] >= spanEnd {
				out.WriteString(style.Render(span.Text[pos:]))
				break
			}
			if ranges[rIdx][0] > offset+pos {
				cut := ranges[rIdx][0] - offset
				out.WriteString(style.Render(span.Text[pos:cut]))
				pos = cut
				continue
			}
			cut := min(ranges[rIdx][1]-offset, len(span.Text))
			out.WriteString(matchStyle.Render(span.Text[pos:cut]))
			pos = cut
		}
		offset = spanEnd
	}
	return out.String()
}
