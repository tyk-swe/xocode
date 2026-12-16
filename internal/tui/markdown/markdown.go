package markdown

import (
	"image/color"
	"strings"
	"unicode"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/tui/ui"
)

type tableAlign int

const (
	tableAlignLeft tableAlign = iota
	tableAlignCenter
	tableAlignRight
)

type Renderer struct {
	palette    ui.Palette
	muted      lipgloss.Style
	checked    lipgloss.Style
	heading    lipgloss.Style
	bold       lipgloss.Style
	italic     lipgloss.Style
	strike     lipgloss.Style
	inlineCode lipgloss.Style
	linkText   lipgloss.Style
	linkURL    lipgloss.Style
	blockquote lipgloss.Style
	codeBlock  lipgloss.Style
	codeLang   lipgloss.Style
	border     lipgloss.Style
}

func New(palette ui.Palette) Renderer {
	fg := func(c color.Color) lipgloss.Style { return lipgloss.NewStyle().Foreground(c) }
	return Renderer{
		palette:    palette,
		muted:      fg(palette.Muted),
		checked:    fg(palette.Success),
		heading:    fg(palette.Markdown.Heading).Bold(true),
		bold:       fg(palette.Markdown.Strong).Bold(true),
		italic:     fg(palette.Markdown.Emphasis).Italic(true),
		strike:     fg(palette.Muted).Strikethrough(true),
		inlineCode: fg(palette.Markdown.Code),
		linkText:   fg(palette.Markdown.LinkText).Underline(true),
		linkURL:    fg(palette.Markdown.Link),
		blockquote: fg(palette.Markdown.Emphasis).Italic(true),
		codeBlock:  fg(palette.Markdown.Text),
		codeLang:   fg(palette.Muted).Bold(true),
		border:     fg(palette.Border),
	}
}

func (r Renderer) headingStyle(level int) lipgloss.Style {
	switch level {
	case 1:
		return r.heading.Underline(true)
	case 2:
		return r.heading
	case 3:
		return lipgloss.NewStyle().Foreground(r.palette.Text).Bold(true)
	default:
		return lipgloss.NewStyle().Foreground(r.palette.Secondary).Bold(true)
	}
}

func (r Renderer) Render(text string, width int) string {
	return r.renderBlocks(text, width, nil)
}

func (r Renderer) renderBlocks(text string, maxWidth int, proseStyle *lipgloss.Style) string {
	if maxWidth <= 0 || strings.TrimSpace(text) == "" {
		return ""
	}
	rawLines := strings.Split(strings.TrimRight(strings.ReplaceAll(text, "\r\n", "\n"), "\n"), "\n")
	out := make([]string, 0, len(rawLines))

	for i := 0; i < len(rawLines); {
		line := rawLines[i]
		trimmed := strings.TrimSpace(line)

		if trimmed == "" {
			if len(out) > 0 && out[len(out)-1] != "" {
				out = append(out, "")
			}
			i++
			continue
		}

		if fenceChar, fenceLen, lang, ok := parseFenceOpen(line); ok {
			codeLines := make([]string, 0, 8)
			for i++; i < len(rawLines); i++ {
				if isFenceClose(rawLines[i], fenceChar, fenceLen) {
					i++
					break
				}
				codeLines = append(codeLines, rawLines[i])
			}
			out = append(out, r.renderFencedCodeBlock(lang, codeLines, maxWidth)...)
			continue
		}

		if isHorizontalRule(trimmed) {
			out = append(out, r.muted.Render(strings.Repeat("─", maxWidth)))
			i++
			continue
		}

		if level, headingText, ok := parseHeading(line); ok {
			style := r.headingStyle(level)
			out = append(out, wrapStyledLines(r.renderInline(headingText, &style), maxWidth)...)
			i++
			continue
		}

		if stripped, ok := stripBlockquotePrefix(line); ok {
			quoteLines := []string{stripped}
			for i++; i < len(rawLines); i++ {
				next, ok := stripBlockquotePrefix(rawLines[i])
				if !ok {
					break
				}
				quoteLines = append(quoteLines, next)
			}
			out = append(out, r.renderBlockquote(quoteLines, maxWidth)...)
			continue
		}

		if i+1 < len(rawLines) && strings.Contains(line, "|") {
			if aligns, ok := parseTableSeparator(rawLines[i+1]); ok {
				headerCells := splitTableRow(line)
				var bodyRows [][]string
				for i += 2; i < len(rawLines); i++ {
					rowTrim := strings.TrimSpace(rawLines[i])
					if rowTrim == "" || !strings.Contains(rowTrim, "|") {
						break
					}
					bodyRows = append(bodyRows, splitTableRow(rawLines[i]))
				}
				out = append(out, r.renderTable(headerCells, aligns, bodyRows, maxWidth)...)
				continue
			}
		}

		if item, ok := parseListItem(line); ok {
			out = append(out, r.renderListItem(item, maxWidth, proseStyle)...)
			i++
			continue
		}

		out = append(out, r.renderParagraphLine(line, maxWidth, proseStyle)...)
		i++
	}

	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return strings.Join(out, "\n")
}

func Wrap(text string, width int) string {
	if width <= 0 || text == "" {
		return ""
	}
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		out = append(out, wrapLinePreserveIndent(line, width)...)
	}
	return strings.Join(out, "\n")
}

func clampIndent(indent string, width int) (string, int) {
	w := ansi.StringWidth(indent)
	if w < width {
		return indent, w
	}
	if width >= 8 {
		return strings.Repeat(" ", width/4), width / 4
	}
	return "", 0
}

func prefixWrapped(indent string, wrapped []string, maxWidth int) []string {
	out := make([]string, len(wrapped))
	for i, wline := range wrapped {
		out[i] = clipHardToWidth(indent+wline, maxWidth)
	}
	return out
}

func wrapLinePreserveIndent(line string, width int) []string {
	if width <= 0 {
		return []string{""}
	}
	indent, body := splitLeadingIndent(line, 2)
	if body == "" {
		return []string{""}
	}
	indent, indentW := clampIndent(indent, width)
	avail := width - indentW
	if ansi.StringWidth(body) <= avail {
		return []string{indent + body}
	}
	return prefixWrapped(indent, wrapStyledLines(body, avail), width)
}

func splitLeadingIndent(line string, tabWidth int) (string, string) {
	var b strings.Builder
	for idx := 0; idx < len(line); idx++ {
		switch line[idx] {
		case ' ':
			b.WriteByte(' ')
		case '\t':
			b.WriteString(strings.Repeat(" ", tabWidth))
		default:
			return b.String(), line[idx:]
		}
	}
	return b.String(), ""
}

func csiEnd(s string, start int) int {
	if s[start] != '\x1b' || start+1 >= len(s) || s[start+1] != '[' {
		return -1
	}
	j := start + 2
	for j < len(s) && !((s[j] >= 'A' && s[j] <= 'Z') || (s[j] >= 'a' && s[j] <= 'z')) {
		j++
	}
	if j >= len(s) {
		return -1
	}
	return j
}

func wrapStyledLines(s string, width int) []string {
	if width <= 0 || s == "" {
		return []string{""}
	}
	if !strings.Contains(s, "\n") && ansi.StringWidth(s) <= width {
		return []string{s}
	}

	var lines []string
	var line, space, word strings.Builder
	lineW, spaceW, wordW := 0, 0, 0

	clearSpace := func() {
		space.Reset()
		spaceW = 0
	}
	flushLine := func() {
		lines = append(lines, strings.TrimRight(line.String(), " "))
		line.Reset()
		lineW = 0
		clearSpace()
	}
	flushWord := func() {
		if word.Len() == 0 {
			return
		}
		if lineW > 0 && lineW+spaceW+wordW > width {
			flushLine()
		}
		if lineW == 0 && spaceW > 0 && spaceW+wordW > width {
			clearSpace()
		}
		if space.Len() > 0 {
			line.WriteString(space.String())
			lineW += spaceW
			clearSpace()
		}
		line.WriteString(word.String())
		lineW += wordW
		word.Reset()
		wordW = 0
	}

	for i := 0; i < len(s); {
		if end := csiEnd(s, i); end >= 0 {
			word.WriteString(s[i : end+1])
			i = end + 1
			continue
		}
		if s[i] == '\n' {
			flushWord()
			flushLine()
			i++
			continue
		}
		cluster, cw := ansi.FirstGraphemeCluster(s[i:], ansi.GraphemeWidth)
		if cluster == "" {
			break
		}
		i += len(cluster)

		if r, _ := utf8.DecodeRuneInString(cluster); r == ' ' || r == '\t' {
			flushWord()
			if r == '\t' {
				space.WriteString("  ")
				spaceW += 2
			} else {
				space.WriteString(cluster)
				spaceW += cw
			}
			continue
		}
		if cw > width {
			flushWord()
			if lineW > 0 {
				flushLine()
			}
			line.WriteString(clipHardToWidth(cluster, width))
			lineW = ansi.StringWidth(line.String())
			continue
		}
		if wordW+cw > width {
			if lineW > 0 {
				flushLine()
			} else {
				clearSpace()
			}
			if word.Len() > 0 {
				line.WriteString(word.String())
				lineW += wordW
				word.Reset()
				wordW = 0
				flushLine()
			}
		}
		word.WriteString(cluster)
		wordW += cw
		if (cluster == "/" || cluster == "-") && lineW+spaceW+wordW <= width {
			flushWord()
		}
	}

	flushWord()
	if line.Len() > 0 || len(lines) == 0 {
		lines = append(lines, strings.TrimRight(line.String(), " "))
	}

	balanced := rebalanceSGRLines(lines)
	for i, l := range balanced {
		balanced[i] = clipHardToWidth(l, width)
	}
	return balanced
}

func clipHardToWidth(s string, width int) string {
	if width <= 0 {
		return ""
	}
	if ansi.StringWidth(s) <= width {
		return s
	}
	return ansi.Truncate(s, width, "")
}

func rebalanceSGRLines(lines []string) []string {
	out := make([]string, len(lines))
	active := ""
	for i, line := range lines {
		cur := active + line
		active = updateActiveSGR(active, line)
		if active != "" {
			cur += "\x1b[0m"
		}
		out[i] = cur
	}
	return out
}

func updateActiveSGR(active, line string) string {
	state := active
	for i := 0; i < len(line); i++ {
		j := csiEnd(line, i)
		if j < 0 {
			continue
		}
		if line[j] == 'm' {
			seq := line[i : j+1]
			if seq == "\x1b[0m" || seq == "\x1b[m" {
				state = ""
			} else {
				state += seq
			}
		}
		i = j
	}
	return state
}

func trimMax3Spaces(line string) string {
	n := 0
	for n < len(line) && n < 3 && line[n] == ' ' {
		n++
	}
	return line[n:]
}

func countRun(s string, ch byte) int {
	n := 0
	for n < len(s) && s[n] == ch {
		n++
	}
	return n
}

func parseFenceOpen(line string) (byte, int, string, bool) {
	rest := trimMax3Spaces(line)
	if len(rest) < 3 || (rest[0] != '`' && rest[0] != '~') {
		return 0, 0, "", false
	}
	ch := rest[0]
	count := countRun(rest, ch)
	if count < 3 {
		return 0, 0, "", false
	}
	info := strings.TrimSpace(rest[count:])
	if ch == '`' && strings.ContainsRune(info, '`') {
		return 0, 0, "", false
	}
	lang := ""
	if fields := strings.Fields(info); len(fields) > 0 {
		lang = fields[0]
	}
	return ch, count, lang, true
}

func isFenceClose(line string, fenceChar byte, fenceLen int) bool {
	rest := trimMax3Spaces(line)
	count := countRun(rest, fenceChar)
	return count >= fenceLen && strings.TrimSpace(rest[count:]) == ""
}

func (r Renderer) renderFencedCodeBlock(lang string, codeLines []string, maxWidth int) []string {
	out := make([]string, 0, len(codeLines)+2)
	if maxWidth < 4 {
		for _, cl := range codeLines {
			out = append(out, wrapStyledLines(r.codeBlock.Render(cl), maxWidth)...)
		}
		return out
	}

	barTarget := min(maxWidth, 40)
	rule := strings.Repeat("─", max(barTarget-1, 0))
	if lang != "" {
		prefix := r.border.Render("╭─ ") + r.codeLang.Render(" "+lang+" ") + " "
		if prefixW := ansi.StringWidth(prefix); prefixW >= maxWidth {
			out = append(out, ui.Truncate(prefix, maxWidth))
		} else {
			rem := min(max(barTarget-prefixW, 0), maxWidth-prefixW)
			out = append(out, prefix+r.border.Render(strings.Repeat("─", rem)))
		}
	} else {
		out = append(out, r.border.Render("╭"+rule))
	}

	gutter := r.border.Render("│ ")
	codeWidth := max(maxWidth-2, 1)
	tabSize := 4
	if codeWidth < 36 {
		tabSize = 2
	}

	if len(codeLines) > 0 {
		source := strings.ReplaceAll(strings.Join(codeLines, "\n"), "\t", strings.Repeat(" ", tabSize))
		for _, line := range r.palette.Highlight(source, lang) {
			for _, row := range ui.Wrap(line, codeWidth) {
				out = append(out, gutter+ui.Render(row, r.codeBlock))
			}
		}
	}

	return append(out, r.border.Render("╰"+rule))
}

func isHorizontalRule(trimmed string) bool {
	if len(trimmed) < 3 {
		return false
	}
	var marker rune
	count := 0
	for _, r := range trimmed {
		if r == ' ' || r == '\t' {
			continue
		}
		if (r != '-' && r != '*' && r != '_') || (marker != 0 && r != marker) {
			return false
		}
		marker = r
		count++
	}
	return count >= 3
}

func parseHeading(line string) (int, string, bool) {
	rest := trimMax3Spaces(line)
	level := min(countRun(rest, '#'), 6)
	if level == 0 || (level < len(rest) && rest[level] != ' ' && rest[level] != '\t') {
		return 0, "", false
	}
	content := strings.TrimSpace(rest[level:])
	if strings.HasSuffix(content, "#") {
		trimmedHashes := strings.TrimRight(content, "#")
		if trimmedHashes == "" || strings.HasSuffix(trimmedHashes, " ") || strings.HasSuffix(trimmedHashes, "\t") {
			content = strings.TrimSpace(trimmedHashes)
		}
	}
	return level, content, true
}

func stripBlockquotePrefix(line string) (string, bool) {
	rest := trimMax3Spaces(line)
	if !strings.HasPrefix(rest, ">") {
		return "", false
	}
	return strings.TrimPrefix(rest[1:], " "), true
}

func (r Renderer) renderBlockquote(quoteLines []string, maxWidth int) []string {
	if maxWidth <= 2 {
		return wrapStyledLines(r.blockquote.Render(strings.Join(quoteLines, " ")), maxWidth)
	}
	quoteStyle := r.blockquote
	inner := r.renderBlocks(strings.Join(quoteLines, "\n"), maxWidth-2, &quoteStyle)
	bar := r.border.Render("│ ")
	if inner == "" {
		return []string{bar}
	}
	parts := strings.Split(inner, "\n")
	for i, p := range parts {
		parts[i] = bar + p
	}
	return parts
}

type parsedListItem struct {
	indent  string
	marker  string
	ordered bool
	task    int
	body    string
}

func parseListItem(line string) (parsedListItem, bool) {
	indent, rest := splitLeadingIndent(line, 2)
	if len(rest) < 2 {
		return parsedListItem{}, false
	}
	if (rest[0] == '-' || rest[0] == '*' || rest[0] == '+') && (rest[1] == ' ' || rest[1] == '\t') {
		body := strings.TrimLeft(rest[2:], " \t")
		task := 0
		switch {
		case strings.HasPrefix(body, "[ ] "):
			task, body = 1, body[4:]
		case strings.HasPrefix(body, "[x] "), strings.HasPrefix(body, "[X] "):
			task, body = 2, body[4:]
		}
		return parsedListItem{indent: indent, marker: string(rest[0]), task: task, body: body}, true
	}

	digits := 0
	for digits < len(rest) && digits < 9 && rest[digits] >= '0' && rest[digits] <= '9' {
		digits++
	}
	if digits > 0 && digits+1 < len(rest) && (rest[digits] == '.' || rest[digits] == ')') && (rest[digits+1] == ' ' || rest[digits+1] == '\t') {
		return parsedListItem{indent: indent, marker: rest[:digits+1], ordered: true, body: strings.TrimLeft(rest[digits+2:], " \t")}, true
	}
	return parsedListItem{}, false
}

func (r Renderer) renderListItem(item parsedListItem, maxWidth int, proseStyle *lipgloss.Style) []string {
	indent := item.indent
	indentW := ansi.StringWidth(indent)

	markerText, markerStyle := "•", r.muted
	switch {
	case item.ordered:
		markerText = item.marker
	case item.task == 1:
		markerText = "☐"
	case item.task == 2:
		markerText, markerStyle = "☑", r.checked
	case indentW/2 == 1:
		markerText = "◦"
	case indentW/2 >= 2:
		markerText = "▪"
	}
	styledMarker := markerStyle.Render(markerText) + " "
	markerW := ansi.StringWidth(markerText) + 1

	if indentW+markerW+1 >= maxWidth {
		indentW = max(maxWidth-markerW-2, 0)
		indent = strings.Repeat(" ", indentW)
	}
	prefixW := indentW + markerW
	wrapped := wrapStyledLines(r.renderInline(item.body, proseStyle), max(maxWidth-prefixW, 1))
	hanging := strings.Repeat(" ", prefixW)

	out := make([]string, len(wrapped))
	for i, wline := range wrapped {
		prefix := hanging
		if i == 0 {
			prefix = indent + styledMarker
		}
		out[i] = clipHardToWidth(prefix+wline, maxWidth)
	}
	return out
}

func (r Renderer) renderParagraphLine(line string, maxWidth int, proseStyle *lipgloss.Style) []string {
	indent, body := splitLeadingIndent(line, 2)
	indent, indentW := clampIndent(indent, maxWidth)
	return prefixWrapped(indent, wrapStyledLines(r.renderInline(body, proseStyle), max(maxWidth-indentW, 1)), maxWidth)
}

func parseTableSeparator(line string) ([]tableAlign, bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.Contains(trimmed, "-") || !strings.Contains(trimmed, "|") {
		return nil, false
	}
	cells := splitTableRow(trimmed)
	if len(cells) == 0 {
		return nil, false
	}
	aligns := make([]tableAlign, 0, len(cells))
	for _, c := range cells {
		cell := strings.TrimSpace(c)
		core := strings.Trim(cell, ":")
		if cell == "" || core == "" || strings.Trim(core, "-") != "" {
			return nil, false
		}
		left, right := strings.HasPrefix(cell, ":"), strings.HasSuffix(cell, ":")
		switch {
		case left && right:
			aligns = append(aligns, tableAlignCenter)
		case right:
			aligns = append(aligns, tableAlignRight)
		default:
			aligns = append(aligns, tableAlignLeft)
		}
	}
	return aligns, true
}

func splitTableRow(line string) []string {
	trimmed := strings.TrimPrefix(strings.TrimSpace(line), "|")
	if strings.HasSuffix(trimmed, "|") && !strings.HasSuffix(trimmed, `\|`) {
		trimmed = strings.TrimSuffix(trimmed, "|")
	}

	var cells []string
	var cur strings.Builder
	inCode := false
	for i := 0; i < len(trimmed); i++ {
		switch ch := trimmed[i]; {
		case ch == '\\' && i+1 < len(trimmed) && trimmed[i+1] == '|':
			cur.WriteByte('|')
			i++
		case ch == '`':
			inCode = !inCode
			cur.WriteByte(ch)
		case ch == '|' && !inCode:
			cells = append(cells, strings.TrimSpace(cur.String()))
			cur.Reset()
		default:
			cur.WriteByte(ch)
		}
	}
	return append(cells, strings.TrimSpace(cur.String()))
}

func (r Renderer) renderTable(header []string, aligns []tableAlign, rows [][]string, maxWidth int) []string {
	cols := max(len(header), len(aligns))
	for _, row := range rows {
		cols = max(cols, len(row))
	}
	if cols == 0 {
		return nil
	}
	avail := maxWidth - (cols-1)*3
	if avail < cols*3 {
		return r.renderCompactStackedTable(header, rows, maxWidth)
	}

	styleRow := func(cells []string, style *lipgloss.Style) []string {
		styled := make([]string, cols)
		for c := range cols {
			if c < len(cells) {
				styled[c] = r.renderInline(cells[c], style)
			}
		}
		return styled
	}

	styledHeader := styleRow(header, &r.heading)
	styledRows := make([][]string, len(rows))
	for ri, row := range rows {
		styledRows[ri] = styleRow(row, &r.codeBlock)
	}

	colW := make([]int, cols)
	totalW := 0
	for c := range cols {
		w := max(ansi.StringWidth(styledHeader[c]), 1)
		for _, sr := range styledRows {
			w = max(w, ansi.StringWidth(sr[c]))
		}
		colW[c] = w
		totalW += w
	}
	for totalW > avail {
		widest := 0
		for c := 1; c < cols; c++ {
			if colW[c] > colW[widest] {
				widest = c
			}
		}
		if colW[widest] <= 1 {
			break
		}
		colW[widest]--
		totalW--
	}

	sep := r.border.Render(" │ ")
	renderStyledRow := func(cells []string) []string {
		wrappedCols := make([][]string, cols)
		height := 1
		for c := range cols {
			wrappedCols[c] = wrapStyledLines(cells[c], colW[c])
			height = max(height, len(wrappedCols[c]))
		}
		lines := make([]string, height)
		parts := make([]string, cols)
		for lineIdx := range height {
			for c := range cols {
				seg := ""
				if lineIdx < len(wrappedCols[c]) {
					seg = wrappedCols[c][lineIdx]
				}
				align := tableAlignLeft
				if c < len(aligns) {
					align = aligns[c]
				}
				parts[c] = alignTableCell(seg, colW[c], align)
			}
			lines[lineIdx] = clipHardToWidth(strings.Join(parts, sep), maxWidth)
		}
		return lines
	}

	out := make([]string, 0, len(rows)+2)
	out = append(out, renderStyledRow(styledHeader)...)
	dividerParts := make([]string, cols)
	for c := range cols {
		dividerParts[c] = strings.Repeat("─", colW[c])
	}
	out = append(out, r.border.Render(strings.Join(dividerParts, "─┼─")))
	for _, sr := range styledRows {
		out = append(out, renderStyledRow(sr)...)
	}
	return out
}

func (r Renderer) renderCompactStackedTable(header []string, rows [][]string, maxWidth int) []string {
	out := make([]string, 0, len(rows)*max(len(header), 1))
	for ri, row := range rows {
		if ri > 0 {
			out = append(out, r.muted.Render(strings.Repeat("─", min(maxWidth, 16))))
		}
		for ci, val := range row {
			line := r.renderInline(val, nil)
			if ci < len(header) {
				if label := strings.TrimSpace(header[ci]); label != "" {
					line = r.renderInline(label, &r.heading) + r.muted.Render(": ") + line
				}
			}
			out = append(out, wrapStyledLines(line, maxWidth)...)
		}
	}
	return out
}

func alignTableCell(s string, width int, align tableAlign) string {
	w := ansi.StringWidth(s)
	if w >= width {
		return clipHardToWidth(s, width)
	}
	pad := width - w
	switch align {
	case tableAlignRight:
		return strings.Repeat(" ", pad) + s
	case tableAlignCenter:
		left := pad / 2
		return strings.Repeat(" ", left) + s + strings.Repeat(" ", pad-left)
	default:
		return s + strings.Repeat(" ", pad)
	}
}

func (r Renderer) renderInline(s string, baseStyle *lipgloss.Style) string {
	if s == "" {
		return ""
	}
	var out, plain strings.Builder

	flushPlain := func() {
		if plain.Len() == 0 {
			return
		}
		out.WriteString(r.styleBareFilePaths(plain.String(), baseStyle))
		plain.Reset()
	}

	for i := 0; i < len(s); {
		ch := s[i]

		if ch == '\\' && i+1 < len(s) && isEscapableMarkdownChar(s[i+1]) {
			plain.WriteByte(s[i+1])
			i += 2
			continue
		}

		if ch == '`' {
			ticks := countRun(s[i:], '`')
			delim := s[i : i+ticks]
			if closeIdx := strings.Index(s[i+ticks:], delim); closeIdx >= 0 {
				flushPlain()
				inner := s[i+ticks : i+ticks+closeIdx]
				if len(inner) >= 2 && strings.HasPrefix(inner, " ") && strings.HasSuffix(inner, " ") && strings.TrimSpace(inner) != "" {
					inner = inner[1 : len(inner)-1]
				}
				out.WriteString(r.inlineCode.Render(inner))
				i += ticks + closeIdx + ticks
				continue
			}
		}

		if ch == '[' {
			if label, target, nextIdx, ok := parseInlineLink(s, i); ok {
				flushPlain()
				switch {
				case target == "" || target == label:
					out.WriteString(r.linkText.Render(label))
				case looksLikeFilePath(target):
					out.WriteString(r.inlineCode.Render(label))
				default:
					out.WriteString(r.linkText.Render(label) + " " + r.linkURL.Render("("+target+")"))
				}
				i = nextIdx
				continue
			}
		}

		if ch == '*' || ch == '_' || ch == '~' {
			if inner, nextIdx, style, ok := r.matchInlineDelim(s, i); ok {
				flushPlain()
				out.WriteString(r.renderInline(inner, &style))
				i = nextIdx
				continue
			}
		}

		_, size := utf8.DecodeRuneInString(s[i:])
		plain.WriteString(s[i : i+size])
		i += size
	}

	flushPlain()
	return out.String()
}

func (r Renderer) matchInlineDelim(s string, i int) (string, int, lipgloss.Style, bool) {
	type multiSpec struct {
		delim        string
		wordBoundary bool
		style        lipgloss.Style
	}
	for _, spec := range []multiSpec{
		{"***", false, r.bold.Italic(true)},
		{"**", false, r.bold},
		{"__", true, r.bold},
		{"~~", false, r.strike},
	} {
		if strings.HasPrefix(s[i:], spec.delim) && (!spec.wordBoundary || isWordBoundaryBefore(s, i)) {
			start := i + len(spec.delim)
			if closeIdx := findClosingDelimiter(s, start, spec.delim, spec.wordBoundary); closeIdx >= 0 {
				return s[start:closeIdx], closeIdx + len(spec.delim), spec.style, true
			}
		}
	}
	ch := s[i]
	if (ch == '*' || ch == '_') && i+1 < len(s) && s[i+1] != ' ' && s[i+1] != '\t' && s[i+1] != ch {
		wordBoundary := ch == '_'
		if !wordBoundary || isWordBoundaryBefore(s, i) {
			if closeIdx := findClosingSingle(s, i+1, ch, wordBoundary); closeIdx >= 0 {
				return s[i+1 : closeIdx], closeIdx + 1, r.italic, true
			}
		}
	}
	return "", 0, lipgloss.Style{}, false
}

func isEscapableMarkdownChar(b byte) bool {
	return strings.IndexByte("\\`*_[](){}#+-!.~|", b) >= 0
}

func findBalanced(s string, start int, open, close byte) int {
	depth := 0
	for i := start; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			continue
		}
		switch s[i] {
		case open:
			depth++
		case close:
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func parseInlineLink(s string, start int) (string, string, int, bool) {
	closeBracket := findBalanced(s, start, '[', ']')
	if closeBracket < 0 || closeBracket+1 >= len(s) || s[closeBracket+1] != '(' {
		return "", "", 0, false
	}
	closeParen := findBalanced(s, closeBracket+1, '(', ')')
	if closeParen < 0 {
		return "", "", 0, false
	}
	return s[start+1 : closeBracket], strings.TrimSpace(s[closeBracket+2 : closeParen]), closeParen + 1, true
}

func findClosingDelimiter(s string, start int, delim string, requireWordBoundary bool) int {
	if start >= len(s) || s[start] == ' ' || s[start] == '\t' {
		return -1
	}
	for searchFrom := start; searchFrom < len(s); {
		rel := strings.Index(s[searchFrom:], delim)
		if rel < 0 {
			return -1
		}
		idx := searchFrom + rel
		if idx > start && s[idx-1] != ' ' && s[idx-1] != '\t' && s[idx-1] != '\\' &&
			(!requireWordBoundary || isWordBoundaryAfter(s, idx+len(delim))) {
			return idx
		}
		searchFrom = idx + 1
	}
	return -1
}

func findClosingSingle(s string, start int, delim byte, requireWordBoundary bool) int {
	for i := start; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if s[i] == delim && i > start && s[i-1] != ' ' && s[i-1] != '\t' &&
			(i+1 >= len(s) || s[i+1] != delim) &&
			(!requireWordBoundary || isWordBoundaryAfter(s, i+1)) {
			return i
		}
	}
	return -1
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

func isWordBoundaryBefore(s string, idx int) bool {
	if idx <= 0 {
		return true
	}
	r, _ := utf8.DecodeLastRuneInString(s[:idx])
	return !isWordRune(r)
}

func isWordBoundaryAfter(s string, idx int) bool {
	if idx >= len(s) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(s[idx:])
	return !isWordRune(r)
}

func (r Renderer) styleBareFilePaths(text string, baseStyle *lipgloss.Style) string {
	renderPlain := func(seg string) string {
		if seg == "" || baseStyle == nil {
			return seg
		}
		return baseStyle.Render(seg)
	}

	var out strings.Builder
	isSpace := func(b byte) bool { return b == ' ' || b == '\t' }
	for i := 0; i < len(text); {
		start, wantSpace := i, isSpace(text[i])
		for i < len(text) && isSpace(text[i]) == wantSpace {
			i++
		}
		tok := text[start:i]
		if !wantSpace {
			lead, core, trail := trimTokenPunctuation(tok)
			if strings.Contains(core, "/") && looksLikeFilePath(core) {
				out.WriteString(renderPlain(lead) + r.inlineCode.Render(core) + renderPlain(trail))
				continue
			}
		}
		out.WriteString(renderPlain(tok))
	}
	return out.String()
}

func trimTokenPunctuation(tok string) (string, string, string) {
	leadIdx := 0
	for leadIdx < len(tok) && strings.ContainsRune("([{\"'", rune(tok[leadIdx])) {
		leadIdx++
	}
	trailIdx := len(tok)
	for trailIdx > leadIdx && strings.ContainsRune(")]}\"',.;!?:`", rune(tok[trailIdx-1])) {
		trailIdx--
	}
	return tok[:leadIdx], tok[leadIdx:trailIdx], tok[trailIdx:]
}

func looksLikeFilePath(s string) bool {
	if s == "" || strings.ContainsAny(s, " \t\n\r") || strings.Contains(s, "://") || strings.HasPrefix(strings.ToLower(s), "mailto:") {
		return false
	}
	pathPart := s
	if before, after, ok := strings.Cut(pathPart, ":"); ok && before != "" && isLineRangeSuffix(after) {
		pathPart = before
	}
	base := pathPart
	if slash := strings.LastIndexByte(pathPart, '/'); slash >= 0 {
		if slash == len(pathPart)-1 {
			return false
		}
		base = pathPart[slash+1:]
	}
	dot := strings.LastIndexByte(base, '.')
	if dot <= 0 || dot >= len(base)-1 {
		return false
	}
	switch strings.ToLower(base[dot+1:]) {
	case "go", "ts", "tsx", "js", "jsx", "mjs", "cjs", "py", "rs", "rb", "java", "kt", "c", "h", "cc", "cpp", "hpp",
		"md", "txt", "json", "yaml", "yml", "toml", "xml", "html", "css", "scss", "sql", "sh", "bash", "zsh",
		"mod", "sum", "lock", "env", "ini", "cfg", "conf", "proto", "vue", "svelte":
		return true
	default:
		return false
	}
}

func isLineRangeSuffix(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) && r != '-' && r != ':' && r != 'L' {
			return false
		}
	}
	return true
}
