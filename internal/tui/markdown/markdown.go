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
	palette     ui.Palette
	muted       lipgloss.Style
	checked     lipgloss.Style
	heading     lipgloss.Style
	bold        lipgloss.Style
	italic      lipgloss.Style
	strike      lipgloss.Style
	inlineCode  lipgloss.Style
	linkText    lipgloss.Style
	linkURL     lipgloss.Style
	fileChip    lipgloss.Style
	blockquote  lipgloss.Style
	codeBlock   lipgloss.Style
	codeLang    lipgloss.Style
	tableHeader lipgloss.Style
	border      lipgloss.Style
	tableCell   lipgloss.Style
}

func New(palette ui.Palette) Renderer {
	colored := func(c color.Color) lipgloss.Style { return lipgloss.NewStyle().Foreground(c) }
	return Renderer{
		palette:     palette,
		muted:       colored(palette.Muted),
		checked:     colored(palette.Success),
		heading:     colored(palette.Markdown.Heading).Bold(true),
		bold:        colored(palette.Markdown.Strong).Bold(true),
		italic:      colored(palette.Markdown.Emphasis).Italic(true),
		strike:      colored(palette.Muted).Strikethrough(true),
		inlineCode:  colored(palette.Markdown.Code),
		linkText:    colored(palette.Markdown.LinkText).Underline(true),
		linkURL:     colored(palette.Markdown.Link),
		fileChip:    colored(palette.Markdown.Code),
		blockquote:  colored(palette.Markdown.Emphasis).Italic(true),
		codeBlock:   colored(palette.Markdown.Text),
		codeLang:    colored(palette.Muted).Bold(true),
		tableHeader: colored(palette.Markdown.Heading).Bold(true),
		border:      colored(palette.Border),
		tableCell:   colored(palette.Markdown.Text),
	}
}

func (r Renderer) Render(text string, width int) string {
	return renderMarkdownBlocks(text, width, r, nil)
}

func renderMarkdownBlocks(text string, maxWidth int, md Renderer, proseStyle *lipgloss.Style) string {
	if maxWidth <= 0 || strings.TrimSpace(text) == "" {
		return ""
	}
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	rawLines := strings.Split(strings.TrimRight(normalized, "\n"), "\n")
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
			i++
			for i < len(rawLines) {
				if isFenceClose(rawLines[i], fenceChar, fenceLen) {
					i++
					break
				}
				codeLines = append(codeLines, rawLines[i])
				i++
			}
			out = append(out, renderFencedCodeBlock(lang, codeLines, maxWidth, md)...)
			continue
		}

		if isHorizontalRule(trimmed) {
			out = append(out, md.muted.Render(strings.Repeat("─", maxWidth)))
			i++
			continue
		}

		if _, headingText, ok := parseHeading(line); ok {
			out = append(out, renderHeading(headingText, maxWidth, md)...)
			i++
			continue
		}

		if isBlockquoteLine(line) {
			quoteLines := make([]string, 0, 4)
			for i < len(rawLines) && isBlockquoteLine(rawLines[i]) {
				quoteLines = append(quoteLines, stripBlockquotePrefix(rawLines[i]))
				i++
			}
			out = append(out, renderBlockquote(quoteLines, maxWidth, md)...)
			continue
		}

		if i+1 < len(rawLines) && strings.Contains(line, "|") {
			if aligns, ok := parseTableSeparator(rawLines[i+1]); ok {
				headerCells := splitTableRow(line)
				bodyRows := make([][]string, 0, 4)
				i += 2
				for i < len(rawLines) {
					rowTrim := strings.TrimSpace(rawLines[i])
					if rowTrim == "" || !strings.Contains(rowTrim, "|") {
						break
					}
					bodyRows = append(bodyRows, splitTableRow(rawLines[i]))
					i++
				}
				out = append(out, renderTable(headerCells, aligns, bodyRows, maxWidth, md)...)
				continue
			}
		}

		if item, ok := parseListItem(line); ok {
			out = append(out, renderListItem(item, maxWidth, md, proseStyle)...)
			i++
			continue
		}

		out = append(out, renderParagraphLine(line, maxWidth, md, proseStyle)...)
		i++
	}

	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return strings.Join(out, "\n")
}

func Wrap(text string, width int) string {
	if width <= 0 {
		return ""
	}
	if text == "" {
		return ""
	}
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		out = append(out, wrapLinePreserveIndent(line, width)...)
	}
	return strings.Join(out, "\n")
}

func wrapLinePreserveIndent(line string, width int) []string {
	if width <= 0 {
		return []string{""}
	}
	indent, body := splitLeadingIndent(line, 2)
	if body == "" {
		return []string{""}
	}
	indentW := ansi.StringWidth(indent)
	if indentW >= width {
		if width >= 8 {
			indent = strings.Repeat(" ", width/4)
			indentW = width / 4
		} else {
			indent = ""
			indentW = 0
		}
	}
	avail := width - indentW
	if ansi.StringWidth(body) <= avail {
		return []string{indent + body}
	}
	wrapped := wrapStyledLines(body, avail)
	res := make([]string, 0, len(wrapped))
	for _, wline := range wrapped {
		full := indent + wline
		if ansi.StringWidth(full) > width {
			full = clipHardToWidth(full, width)
		}
		res = append(res, full)
	}
	return res
}

func splitLeadingIndent(line string, tabWidth int) (string, string) {
	var b strings.Builder
	idx := 0
	for idx < len(line) {
		switch line[idx] {
		case ' ':
			b.WriteByte(' ')
			idx++
		case '\t':
			b.WriteString(strings.Repeat(" ", tabWidth))
			idx++
		default:
			return b.String(), line[idx:]
		}
	}
	return b.String(), ""
}

func wrapStyledLines(s string, width int) []string {
	if width <= 0 {
		return []string{""}
	}
	if s == "" {
		return []string{""}
	}
	if !strings.Contains(s, "\n") && ansi.StringWidth(s) <= width {
		return []string{s}
	}

	var lines []string
	var line strings.Builder
	lineW := 0
	var space strings.Builder
	spaceW := 0
	var word strings.Builder
	wordW := 0

	flushLine := func() {
		lines = append(lines, trimTrailingPlainSpaces(line.String()))
		line.Reset()
		lineW = 0
		space.Reset()
		spaceW = 0
	}

	flushWord := func() {
		if word.Len() == 0 {
			return
		}
		if lineW > 0 && lineW+spaceW+wordW > width {
			flushLine()
		}
		if lineW == 0 && spaceW > 0 && spaceW+wordW > width {
			space.Reset()
			spaceW = 0
		}
		if space.Len() > 0 {
			line.WriteString(space.String())
			lineW += spaceW
			space.Reset()
			spaceW = 0
		}
		line.WriteString(word.String())
		lineW += wordW
		word.Reset()
		wordW = 0
	}

	for i := 0; i < len(s); {
		if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && !((s[j] >= 'A' && s[j] <= 'Z') || (s[j] >= 'a' && s[j] <= 'z')) {
				j++
			}
			if j < len(s) {
				word.WriteString(s[i : j+1])
				i = j + 1
				continue
			}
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

		r, _ := utf8.DecodeRuneInString(cluster)
		if r == ' ' || r == '\t' {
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
				space.Reset()
				spaceW = 0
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
		lines = append(lines, trimTrailingPlainSpaces(line.String()))
	}

	balanced := rebalanceSGRLines(lines)
	out := make([]string, 0, len(balanced))
	for _, l := range balanced {
		if ansi.StringWidth(l) > width {
			l = clipHardToWidth(l, width)
		}
		out = append(out, l)
	}
	return out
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

func trimTrailingPlainSpaces(s string) string {
	end := len(s)
	for end > 0 && s[end-1] == ' ' {
		end--
	}
	return s[:end]
}

func rebalanceSGRLines(lines []string) []string {
	out := make([]string, len(lines))
	active := ""
	for i, line := range lines {
		cur := line
		if active != "" {
			cur = active + cur
		}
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
		if line[i] != '\x1b' || i+1 >= len(line) || line[i+1] != '[' {
			continue
		}
		j := i + 2
		for j < len(line) && !((line[j] >= 'A' && line[j] <= 'Z') || (line[j] >= 'a' && line[j] <= 'z')) {
			j++
		}
		if j >= len(line) {
			break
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

func parseFenceOpen(line string) (byte, int, string, bool) {
	leading := 0
	for leading < len(line) && line[leading] == ' ' && leading < 3 {
		leading++
	}
	rest := line[leading:]
	if len(rest) < 3 {
		return 0, 0, "", false
	}
	ch := rest[0]
	if ch != '`' && ch != '~' {
		return 0, 0, "", false
	}
	count := 0
	for count < len(rest) && rest[count] == ch {
		count++
	}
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
	leading := 0
	for leading < len(line) && line[leading] == ' ' && leading < 3 {
		leading++
	}
	rest := line[leading:]
	count := 0
	for count < len(rest) && rest[count] == fenceChar {
		count++
	}
	if count < fenceLen {
		return false
	}
	return strings.TrimSpace(rest[count:]) == ""
}

func renderFencedCodeBlock(lang string, codeLines []string, maxWidth int, md Renderer) []string {
	out := make([]string, 0, len(codeLines)+2)
	if maxWidth < 4 {
		for _, cl := range codeLines {
			out = append(out, wrapStyledLines(md.codeBlock.Render(cl), maxWidth)...)
		}
		return out
	}

	barTarget := min(maxWidth, 40)
	if lang != "" {
		badge := md.codeLang.Render(" " + lang + " ")
		prefix := md.border.Render("╭─ ") + badge + " "
		prefixW := ansi.StringWidth(prefix)
		if prefixW >= maxWidth {
			out = append(out, truncate(prefix, maxWidth))
		} else {
			rem := max(barTarget-prefixW, 0)
			if prefixW+rem > maxWidth {
				rem = maxWidth - prefixW
			}
			out = append(out, prefix+md.border.Render(strings.Repeat("─", rem)))
		}
	} else {
		out = append(out, md.border.Render("╭"+strings.Repeat("─", max(barTarget-1, 0))))
	}

	gutter := md.border.Render("│ ")
	codeWidth := max(maxWidth-2, 1)
	tabSize := 4
	if codeWidth < 36 {
		tabSize = 2
	}

	source := strings.ReplaceAll(strings.Join(codeLines, "\n"), "\t", strings.Repeat(" ", tabSize))
	if len(codeLines) > 0 {
		for _, line := range md.palette.Highlight(source, lang) {
			for _, row := range ui.Wrap(line, codeWidth) {
				out = append(out, gutter+ui.Render(row, md.codeBlock))
			}
		}
	}

	out = append(out, md.border.Render("╰"+strings.Repeat("─", max(barTarget-1, 0))))
	return out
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
		if r != '-' && r != '*' && r != '_' {
			return false
		}
		if marker == 0 {
			marker = r
		} else if r != marker {
			return false
		}
		count++
	}
	return count >= 3
}

func parseHeading(line string) (int, string, bool) {
	leading := 0
	for leading < len(line) && line[leading] == ' ' && leading < 3 {
		leading++
	}
	rest := line[leading:]
	level := 0
	for level < len(rest) && rest[level] == '#' && level < 6 {
		level++
	}
	if level == 0 {
		return 0, "", false
	}
	if level < len(rest) && rest[level] != ' ' && rest[level] != '\t' {
		return 0, "", false
	}
	content := strings.TrimSpace(rest[level:])
	content = strings.TrimRight(content, " \t")
	if strings.HasSuffix(content, "#") {
		trimmedHashes := strings.TrimRight(content, "#")
		if trimmedHashes == "" || strings.HasSuffix(trimmedHashes, " ") || strings.HasSuffix(trimmedHashes, "\t") {
			content = strings.TrimSpace(trimmedHashes)
		}
	}
	return level, content, true
}

func renderHeading(content string, maxWidth int, md Renderer) []string {
	rendered := renderInlineMarkdown(content, md, &md.heading)
	return wrapStyledLines(rendered, maxWidth)
}

func isBlockquoteLine(line string) bool {
	leading := 0
	for leading < len(line) && line[leading] == ' ' && leading < 3 {
		leading++
	}
	return leading < len(line) && line[leading] == '>'
}

func stripBlockquotePrefix(line string) string {
	leading := 0
	for leading < len(line) && line[leading] == ' ' && leading < 3 {
		leading++
	}
	if leading >= len(line) || line[leading] != '>' {
		return line
	}
	rest := line[leading+1:]
	if strings.HasPrefix(rest, " ") {
		return rest[1:]
	}
	return rest
}

func renderBlockquote(quoteLines []string, maxWidth int, md Renderer) []string {
	if maxWidth <= 2 {
		return wrapStyledLines(md.blockquote.Render(strings.Join(quoteLines, " ")), maxWidth)
	}
	innerWidth := maxWidth - 2
	quoteStyle := md.blockquote
	inner := renderMarkdownBlocks(strings.Join(quoteLines, "\n"), innerWidth, md, &quoteStyle)
	bar := md.border.Render("│ ")
	if inner == "" {
		return []string{bar}
	}
	parts := strings.Split(inner, "\n")
	out := make([]string, len(parts))
	for i, p := range parts {
		out[i] = bar + p
	}
	return out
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
			task = 1
			body = body[4:]
		case strings.HasPrefix(body, "[x] "), strings.HasPrefix(body, "[X] "):
			task = 2
			body = body[4:]
		}
		return parsedListItem{
			indent:  indent,
			marker:  string(rest[0]),
			ordered: false,
			task:    task,
			body:    body,
		}, true
	}

	digits := 0
	for digits < len(rest) && rest[digits] >= '0' && rest[digits] <= '9' && digits < 9 {
		digits++
	}
	if digits > 0 && digits+1 < len(rest) && (rest[digits] == '.' || rest[digits] == ')') && (rest[digits+1] == ' ' || rest[digits+1] == '\t') {
		return parsedListItem{
			indent:  indent,
			marker:  rest[:digits+1],
			ordered: true,
			body:    strings.TrimLeft(rest[digits+2:], " \t"),
		}, true
	}

	return parsedListItem{}, false
}

func renderListItem(item parsedListItem, maxWidth int, md Renderer, proseStyle *lipgloss.Style) []string {
	indent := item.indent
	indentW := ansi.StringWidth(indent)

	var rawMarker string
	var styledMarker string
	switch {
	case item.ordered:
		rawMarker = item.marker + " "
		styledMarker = md.muted.Render(item.marker) + " "
	case item.task == 1:
		rawMarker = "☐ "
		styledMarker = md.muted.Render("☐") + " "
	case item.task == 2:
		rawMarker = "☑ "
		styledMarker = md.checked.Render("☑") + " "
	default:
		depth := indentW / 2
		bullet := "•"
		switch {
		case depth == 1:
			bullet = "◦"
		case depth >= 2:
			bullet = "▪"
		}
		rawMarker = bullet + " "
		if depth == 0 {
			styledMarker = md.muted.Render(bullet) + " "
		} else {
			styledMarker = md.muted.Render(bullet) + " "
		}
	}

	markerW := ansi.StringWidth(rawMarker)
	if indentW+markerW+1 >= maxWidth {
		maxIndent := max(maxWidth-markerW-2, 0)
		indent = strings.Repeat(" ", maxIndent)
		indentW = maxIndent
	}
	prefixW := indentW + markerW
	bodyWidth := max(maxWidth-prefixW, 1)

	renderedBody := renderInlineMarkdown(item.body, md, proseStyle)
	wrapped := wrapStyledLines(renderedBody, bodyWidth)
	hanging := strings.Repeat(" ", prefixW)

	out := make([]string, len(wrapped))
	for i, wline := range wrapped {
		var line string
		if i == 0 {
			line = indent + styledMarker + wline
		} else {
			line = hanging + wline
		}
		if ansi.StringWidth(line) > maxWidth {
			line = clipHardToWidth(line, maxWidth)
		}
		out[i] = line
	}
	return out
}

func renderParagraphLine(line string, maxWidth int, md Renderer, proseStyle *lipgloss.Style) []string {
	indent, body := splitLeadingIndent(line, 2)
	indentW := ansi.StringWidth(indent)
	if indentW >= maxWidth {
		if maxWidth >= 8 {
			indent = strings.Repeat(" ", maxWidth/4)
			indentW = maxWidth / 4
		} else {
			indent = ""
			indentW = 0
		}
	}
	avail := max(maxWidth-indentW, 1)
	rendered := renderInlineMarkdown(body, md, proseStyle)
	wrapped := wrapStyledLines(rendered, avail)
	out := make([]string, len(wrapped))
	for i, wline := range wrapped {
		full := indent + wline
		if ansi.StringWidth(full) > maxWidth {
			full = clipHardToWidth(full, maxWidth)
		}
		out[i] = full
	}
	return out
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
		if cell == "" {
			return nil, false
		}
		leftColon := strings.HasPrefix(cell, ":")
		rightColon := strings.HasSuffix(cell, ":")
		core := strings.Trim(cell, ":")
		if len(core) == 0 || strings.Trim(core, "-") != "" {
			return nil, false
		}
		switch {
		case leftColon && rightColon:
			aligns = append(aligns, tableAlignCenter)
		case rightColon:
			aligns = append(aligns, tableAlignRight)
		default:
			aligns = append(aligns, tableAlignLeft)
		}
	}
	return aligns, true
}

func splitTableRow(line string) []string {
	trimmed := strings.TrimSpace(line)
	trimmed = strings.TrimPrefix(trimmed, "|")
	if strings.HasSuffix(trimmed, "|") && !strings.HasSuffix(trimmed, `\|`) {
		trimmed = strings.TrimSuffix(trimmed, "|")
	}

	var cells []string
	var cur strings.Builder
	inCode := false
	for i := 0; i < len(trimmed); i++ {
		ch := trimmed[i]
		if ch == '\\' && i+1 < len(trimmed) && trimmed[i+1] == '|' {
			cur.WriteByte('|')
			i++
			continue
		}
		if ch == '`' {
			inCode = !inCode
			cur.WriteByte(ch)
			continue
		}
		if ch == '|' && !inCode {
			cells = append(cells, strings.TrimSpace(cur.String()))
			cur.Reset()
			continue
		}
		cur.WriteByte(ch)
	}
	cells = append(cells, strings.TrimSpace(cur.String()))
	return cells
}

func renderTable(header []string, aligns []tableAlign, rows [][]string, maxWidth int, md Renderer) []string {
	cols := max(len(header), len(aligns))
	for _, r := range rows {
		if len(r) > cols {
			cols = len(r)
		}
	}
	if cols == 0 {
		return nil
	}

	sepOverhead := (cols - 1) * 3
	avail := maxWidth - sepOverhead
	if avail < cols*3 {
		return renderCompactStackedTable(header, rows, maxWidth, md)
	}

	padRow := func(r []string) []string {
		padded := make([]string, cols)
		copy(padded, r)
		return padded
	}

	headerStyle := md.tableHeader
	cellStyle := md.tableCell

	styledHeader := make([]string, cols)
	for c, val := range padRow(header) {
		styledHeader[c] = renderInlineMarkdown(val, md, &headerStyle)
	}

	styledRows := make([][]string, len(rows))
	for ri, r := range rows {
		sr := make([]string, cols)
		for c, val := range padRow(r) {
			sr[c] = renderInlineMarkdown(val, md, &cellStyle)
		}
		styledRows[ri] = sr
	}

	colW := make([]int, cols)
	for c := range cols {
		w := max(ansi.StringWidth(styledHeader[c]), 1)
		for _, sr := range styledRows {
			if cw := ansi.StringWidth(sr[c]); cw > w {
				w = cw
			}
		}
		colW[c] = w
	}

	totalW := 0
	for _, w := range colW {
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

	colAlign := func(c int) tableAlign {
		if c < len(aligns) {
			return aligns[c]
		}
		return tableAlignLeft
	}

	sep := md.border.Render(" │ ")
	renderStyledRow := func(cells []string) []string {
		wrappedCols := make([][]string, cols)
		height := 1
		for c := range cols {
			wrappedCols[c] = wrapStyledLines(cells[c], colW[c])
			if len(wrappedCols[c]) > height {
				height = len(wrappedCols[c])
			}
		}
		lines := make([]string, height)
		for lineIdx := range height {
			parts := make([]string, cols)
			for c := range cols {
				seg := ""
				if lineIdx < len(wrappedCols[c]) {
					seg = wrappedCols[c][lineIdx]
				}
				parts[c] = alignTableCell(seg, colW[c], colAlign(c))
			}
			rowLine := strings.Join(parts, sep)
			if ansi.StringWidth(rowLine) > maxWidth {
				rowLine = clipHardToWidth(rowLine, maxWidth)
			}
			lines[lineIdx] = rowLine
		}
		return lines
	}

	out := make([]string, 0, len(rows)+2)
	out = append(out, renderStyledRow(styledHeader)...)

	dividerParts := make([]string, cols)
	for c := range cols {
		dividerParts[c] = strings.Repeat("─", colW[c])
	}
	out = append(out, md.border.Render(strings.Join(dividerParts, "─┼─")))

	for _, sr := range styledRows {
		out = append(out, renderStyledRow(sr)...)
	}
	return out
}

func renderCompactStackedTable(header []string, rows [][]string, maxWidth int, md Renderer) []string {
	out := make([]string, 0, len(rows)*max(len(header), 1))
	headerStyle := md.tableHeader
	for ri, row := range rows {
		if ri > 0 {
			out = append(out, md.muted.Render(strings.Repeat("─", min(maxWidth, 16))))
		}
		for ci, val := range row {
			label := ""
			if ci < len(header) {
				label = strings.TrimSpace(header[ci])
			}
			line := renderInlineMarkdown(val, md, nil)
			if label != "" {
				line = renderInlineMarkdown(label, md, &headerStyle) + md.muted.Render(": ") + line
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
		right := pad - left
		return strings.Repeat(" ", left) + s + strings.Repeat(" ", right)
	default:
		return s + strings.Repeat(" ", pad)
	}
}

func renderInlineMarkdown(s string, md Renderer, baseStyle *lipgloss.Style) string {
	if s == "" {
		return ""
	}
	var out strings.Builder
	var plain strings.Builder

	flushPlain := func() {
		if plain.Len() == 0 {
			return
		}
		text := styleBareFilePaths(plain.String(), md, baseStyle)
		out.WriteString(text)
		plain.Reset()
	}

	i := 0
	for i < len(s) {
		ch := s[i]

		if ch == '\\' && i+1 < len(s) && isEscapableMarkdownChar(s[i+1]) {
			plain.WriteByte(s[i+1])
			i += 2
			continue
		}

		if ch == '`' {
			ticks := 0
			for i+ticks < len(s) && s[i+ticks] == '`' {
				ticks++
			}
			delim := s[i : i+ticks]
			if closeIdx := strings.Index(s[i+ticks:], delim); closeIdx >= 0 {
				flushPlain()
				inner := s[i+ticks : i+ticks+closeIdx]
				if len(inner) >= 2 && strings.HasPrefix(inner, " ") && strings.HasSuffix(inner, " ") && strings.TrimSpace(inner) != "" {
					inner = inner[1 : len(inner)-1]
				}
				if looksLikeFilePath(inner) {
					out.WriteString(md.fileChip.Render(inner))
				} else {
					out.WriteString(md.inlineCode.Render(inner))
				}
				i += ticks + closeIdx + ticks
				continue
			}
		}

		if ch == '[' {
			if label, target, nextIdx, ok := parseInlineLink(s, i); ok {
				flushPlain()
				switch {
				case target == "" || target == label:
					out.WriteString(md.linkText.Render(label))
				case looksLikeFilePath(target):
					out.WriteString(md.fileChip.Render(label))
				default:
					out.WriteString(md.linkText.Render(label))
					out.WriteString(" ")
					out.WriteString(md.linkURL.Render("(" + target + ")"))
				}
				i = nextIdx
				continue
			}
		}

		if strings.HasPrefix(s[i:], "***") {
			if closeIdx := findClosingDelimiter(s, i+3, "***", false); closeIdx >= 0 {
				flushPlain()
				style := md.bold.Italic(true)
				out.WriteString(renderInlineMarkdown(s[i+3:closeIdx], md, &style))
				i = closeIdx + 3
				continue
			}
		}

		if strings.HasPrefix(s[i:], "**") {
			if closeIdx := findClosingDelimiter(s, i+2, "**", false); closeIdx >= 0 {
				flushPlain()
				style := md.bold
				out.WriteString(renderInlineMarkdown(s[i+2:closeIdx], md, &style))
				i = closeIdx + 2
				continue
			}
		}

		if strings.HasPrefix(s[i:], "__") && isWordBoundaryBefore(s, i) {
			if closeIdx := findClosingDelimiter(s, i+2, "__", true); closeIdx >= 0 {
				flushPlain()
				style := md.bold
				out.WriteString(renderInlineMarkdown(s[i+2:closeIdx], md, &style))
				i = closeIdx + 2
				continue
			}
		}

		if strings.HasPrefix(s[i:], "~~") {
			if closeIdx := findClosingDelimiter(s, i+2, "~~", false); closeIdx >= 0 {
				flushPlain()
				style := md.strike
				out.WriteString(renderInlineMarkdown(s[i+2:closeIdx], md, &style))
				i = closeIdx + 2
				continue
			}
		}

		if ch == '*' && i+1 < len(s) && s[i+1] != ' ' && s[i+1] != '\t' && s[i+1] != '*' {
			if closeIdx := findClosingSingle(s, i+1, '*', false); closeIdx >= 0 {
				flushPlain()
				style := md.italic
				out.WriteString(renderInlineMarkdown(s[i+1:closeIdx], md, &style))
				i = closeIdx + 1
				continue
			}
		}

		if ch == '_' && isWordBoundaryBefore(s, i) && i+1 < len(s) && s[i+1] != ' ' && s[i+1] != '\t' && s[i+1] != '_' {
			if closeIdx := findClosingSingle(s, i+1, '_', true); closeIdx >= 0 {
				flushPlain()
				style := md.italic
				out.WriteString(renderInlineMarkdown(s[i+1:closeIdx], md, &style))
				i = closeIdx + 1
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

func isEscapableMarkdownChar(b byte) bool {
	switch b {
	case '\\', '`', '*', '_', '{', '}', '[', ']', '(', ')', '#', '+', '-', '.', '!', '~', '|':
		return true
	default:
		return false
	}
}

func parseInlineLink(s string, start int) (string, string, int, bool) {
	depth := 0
	closeBracket := -1
	for i := start; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if s[i] == '[' {
			depth++
		} else if s[i] == ']' {
			depth--
			if depth == 0 {
				closeBracket = i
				break
			}
		}
	}
	if closeBracket < 0 || closeBracket+1 >= len(s) || s[closeBracket+1] != '(' {
		return "", "", 0, false
	}
	parenDepth := 0
	closeParen := -1
	for i := closeBracket + 1; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if s[i] == '(' {
			parenDepth++
		} else if s[i] == ')' {
			parenDepth--
			if parenDepth == 0 {
				closeParen = i
				break
			}
		}
	}
	if closeParen < 0 {
		return "", "", 0, false
	}
	label := s[start+1 : closeBracket]
	target := strings.TrimSpace(s[closeBracket+2 : closeParen])
	return label, target, closeParen + 1, true
}

func findClosingDelimiter(s string, start int, delim string, requireWordBoundary bool) int {
	if start >= len(s) || s[start] == ' ' || s[start] == '\t' {
		return -1
	}
	searchFrom := start
	for searchFrom < len(s) {
		rel := strings.Index(s[searchFrom:], delim)
		if rel < 0 {
			return -1
		}
		idx := searchFrom + rel
		if idx > start && s[idx-1] != ' ' && s[idx-1] != '\t' && s[idx-1] != '\\' {
			if !requireWordBoundary || isWordBoundaryAfter(s, idx+len(delim)) {
				return idx
			}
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
		if s[i] != delim {
			continue
		}
		if i > start && s[i-1] != ' ' && s[i-1] != '\t' && (i+1 >= len(s) || s[i+1] != delim) {
			if !requireWordBoundary || isWordBoundaryAfter(s, i+1) {
				return i
			}
		}
	}
	return -1
}

func isWordBoundaryBefore(s string, idx int) bool {
	if idx <= 0 {
		return true
	}
	r, _ := utf8.DecodeLastRuneInString(s[:idx])
	return !unicode.IsLetter(r) && !unicode.IsDigit(r)
}

func isWordBoundaryAfter(s string, idx int) bool {
	if idx >= len(s) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(s[idx:])
	return !unicode.IsLetter(r) && !unicode.IsDigit(r)
}

func styleBareFilePaths(text string, md Renderer, baseStyle *lipgloss.Style) string {
	renderPlain := func(seg string) string {
		if seg == "" {
			return ""
		}
		if baseStyle != nil {
			return baseStyle.Render(seg)
		}
		return seg
	}

	var out strings.Builder
	i := 0
	for i < len(text) {
		if text[i] == ' ' || text[i] == '\t' {
			start := i
			for i < len(text) && (text[i] == ' ' || text[i] == '\t') {
				i++
			}
			out.WriteString(renderPlain(text[start:i]))
			continue
		}
		start := i
		for i < len(text) && text[i] != ' ' && text[i] != '\t' {
			i++
		}
		tok := text[start:i]
		lead, core, trail := trimTokenPunctuation(tok)
		if strings.Contains(core, "/") && looksLikeFilePath(core) {
			out.WriteString(renderPlain(lead))
			out.WriteString(md.fileChip.Render(core))
			out.WriteString(renderPlain(trail))
			continue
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
	if s == "" || strings.ContainsAny(s, " \t\n\r") {
		return false
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "mailto://") || strings.HasPrefix(lower, "mailto:") || strings.Contains(s, "://") {
		return false
	}

	pathPart := s
	if colon := strings.IndexByte(pathPart, ':'); colon > 0 {
		suffix := pathPart[colon+1:]
		if isLineRangeSuffix(suffix) {
			pathPart = pathPart[:colon]
		}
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
	ext := strings.ToLower(base[dot+1:])
	if len(ext) < 1 || len(ext) > 6 {
		return false
	}
	for _, r := range ext {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return false
		}
	}
	switch ext {
	case "go", "ts", "tsx", "js", "jsx", "mjs", "cjs", "py", "rs", "rb", "java", "kt", "c", "h", "cc", "cpp", "hpp",
		"md", "txt", "json", "yaml", "yml", "toml", "xml", "html", "css", "scss", "sql", "sh", "bash", "zsh",
		"mod", "sum", "lock", "env", "ini", "cfg", "conf", "proto", "graphql", "vue", "svelte":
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

func truncate(text string, width int) string {
	if width <= 0 {
		return ""
	}
	return ansi.Truncate(text, width, "…")
}
