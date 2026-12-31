package transcript

import (
	"fmt"
	"image/color"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/diffview"
	"github.com/tyk-swe/xocode/internal/tui/markdown"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const (
	indent           = "   "
	nested           = "     "
	panelChrome      = 5
	shellCommandRows = 2
	shellPreviewRows = 10
	editPreviewRows  = 24
	planPreviewRows  = 14
	maxOpenRows      = 400
)

type renderer struct {
	palette ui.Palette
	md      markdown.Renderer
}

type drawing struct {
	lines         []string
	expandable    bool
	truncatedRows []int
}

func (r renderer) draw(block Block, width int, open, focused bool) drawing {
	switch block := block.(type) {
	case User:
		return drawing{lines: r.user(block, width)}
	case Reply:
		return drawing{lines: prefixed(strings.Split(r.md.Render(block.Text, max(width-len(indent), 1)), "\n"), indent)}
	case Thought:
		return r.thought(block, width, open, focused)
	case Tool:
		output := ui.SanitizeText(block.Call.Output)
		return r.expandable([]string{r.expandableRow(block.Call.State, block.Call.Icon, block.Call.Label, width, output != "", open, focused)}, output, width, open)
	case Explored:
		return r.explored(block, width, open, focused)
	case Edit:
		return r.edit(block, width, open, focused)
	case Shell:
		return r.shell(block, width, open, focused)
	case Todos:
		return drawing{lines: r.todos(block, width)}
	case Plan:
		return r.plan(block, width, open, focused)
	case Subagent:
		icon := "│"
		if block.State == Done {
			icon = "✓"
		}
		return r.expandable([]string{r.expandableRow(block.State, icon, block.Title+" · "+block.Status, width, block.Body != "", open, focused)}, block.Body, width, open)
	case TurnEnd:
		return drawing{lines: []string{r.turnEnd(block, width)}}
	case Failure:
		lines := r.wrapped("Error: "+block.Message, width, r.fg(r.palette.Error))
		if reset := block.ResetLine(); reset != "" {
			lines = append(lines, r.wrapped(reset, width, r.fg(r.palette.Muted))...)
		}
		return drawing{lines: lines}
	case Notice:
		if block.Body != "" {
			return r.expandable(r.wrappedWithPrefix(r.disclosure(open, focused)+" ", block.Text, width, r.fg(r.palette.Muted)), block.Body, width, open)
		}
		return r.expandable(r.wrapped(block.Text, width, r.fg(r.palette.Muted)), block.Body, width, open)
	default:
		return drawing{}
	}
}

func (r renderer) fg(c color.Color) lipgloss.Style { return lipgloss.NewStyle().Foreground(c) }

func (r renderer) modeColor(mode domain.InteractionMode) color.Color {
	if mode == domain.InteractionModePlan {
		return r.palette.Plan
	}
	return r.palette.Build
}

func prefixed(lines []string, prefix string) []string {
	out := make([]string, len(lines))
	for i, line := range lines {
		out[i] = prefix + line
	}
	return out
}

func wrap(text string, width int) []string {
	return strings.Split(markdown.Wrap(text, max(width, 1)), "\n")
}

func (r renderer) wrapped(text string, width int, style lipgloss.Style) []string {
	lines := wrap(text, width-len(indent))
	for i, line := range lines {
		lines[i] = indent + style.Render(line)
	}
	return lines
}

func (r renderer) wrappedWithPrefix(prefix, text string, width int, style lipgloss.Style) []string {
	prefixW := ansi.StringWidth(prefix)
	lines := wrap(text, width-len(indent)-prefixW)
	cont := strings.Repeat(" ", prefixW)
	for i, line := range lines {
		lead := cont
		if i == 0 {
			lead = prefix
		}
		lines[i] = indent + lead + style.Render(line)
	}
	return lines
}

func (r renderer) panel(bar color.Color, content []string, width int) []string {
	return r.panelWithFooter(bar, content, "", width)
}

func (r renderer) panelWithFooter(bar color.Color, content []string, footer string, width int) []string {
	background := lipgloss.NewStyle().Background(r.palette.Panel)
	lead := r.fg(bar).Render("┃") + background.Render("  ")
	inner := max(width-3, 1)
	bottom := ""
	if footer != "" {
		trimmed := ansi.Truncate(footer, inner, "")
		pad := max(inner-ansi.StringWidth(trimmed), 0)
		bottom = background.Render(strings.Repeat(" ", pad)) + trimmed
	}
	rows := append(append([]string{""}, content...), bottom)
	for i, row := range rows {
		row = ansi.Truncate(row, inner, "…")
		rows[i] = lead + row + background.Render(strings.Repeat(" ", max(inner-ansi.StringWidth(row), 0)))
	}
	return rows
}

func (r renderer) filled(text string, style lipgloss.Style) string {
	return style.Background(r.palette.Panel).Render(text)
}

func (r renderer) appendFilled(dst []string, lines []string, style lipgloss.Style) []string {
	for _, line := range lines {
		dst = append(dst, r.filled(line, style))
	}
	return dst
}

func (r renderer) user(user User, width int) []string {
	muted := r.fg(r.palette.Muted)
	content := r.appendFilled(nil, wrap(user.Text, width-panelChrome), r.fg(r.palette.Text))
	if len(user.Attachments) > 0 {
		content = r.appendFilled(content, wrap("attached "+strings.Join(user.Attachments, ", "), width-panelChrome), muted)
	}
	if user.Tag != "" {
		content = append(content, r.filled(user.Tag, muted))
	}
	footer := ""
	if user.Turn > 0 {
		footer = r.filled("actions", muted)
	}
	return r.panelWithFooter(r.modeColor(user.Mode), content, footer, width)
}

func (r renderer) card(content []string, width int) []string {
	return r.panel(r.palette.Screen, content, width)
}

func (r renderer) icon(state State, icon string) (string, lipgloss.Style) {
	switch state {
	case Pending:
		return r.fg(r.palette.Build).Render(ui.SpinnerSlot), r.fg(r.palette.Text)
	case Failed:
		style := r.fg(r.palette.Error)
		return style.Render(icon), style
	case Stopped:
		muted := r.fg(r.palette.Muted)
		return muted.Render(icon), muted.Strikethrough(true)
	default:
		style := r.fg(r.palette.Muted)
		return style.Render(icon), style
	}
}

func disclosureCue(open bool) string {
	if open {
		return "-"
	}
	return "+"
}

func (r renderer) disclosureStyle(focused bool) lipgloss.Style {
	if focused {
		return r.fg(r.palette.Build).Bold(true)
	}
	return r.fg(r.palette.Muted)
}

func (r renderer) disclosure(open, focused bool) string {
	return r.disclosureStyle(focused).Render(disclosureCue(open))
}

func (r renderer) row(state State, icon, label string, width int) string {
	mark, style := r.icon(state, icon)
	label = strings.ReplaceAll(label, "\n", " ")
	return indent + mark + " " + style.Render(ansi.Truncate(label, max(width-len(indent)-2, 1), "…"))
}

func (r renderer) expandableRow(state State, icon, label string, width int, expandable, open, focused bool) string {
	if !expandable {
		return r.row(state, icon, label, width)
	}
	mark, style := r.icon(state, icon)
	label = strings.ReplaceAll(label, "\n", " ")
	return indent + r.disclosure(open, focused) + " " + mark + " " + style.Render(ansi.Truncate(label, max(width-len(indent)-4, 1), "…"))
}

func (r renderer) expandable(lines []string, body string, width int, open bool) drawing {
	var truncatedRows []int
	if open && body != "" {
		detailLines, truncated := r.details(body, width)
		if truncated {
			truncatedRows = []int{len(lines)}
		}
		lines = append(lines, detailLines...)
	}
	return drawing{lines: lines, expandable: body != "", truncatedRows: truncatedRows}
}

func (r renderer) details(text string, width int) ([]string, bool) {
	lines := wrap(text, width-len(nested))
	hidden := max(len(lines)-maxOpenRows, 0)
	muted := r.fg(r.palette.Muted)
	out := make([]string, 0, len(lines)-hidden+1)
	if hidden > 0 {
		out = append(out, nested+muted.Render(fmt.Sprintf("(%d earlier lines · click or alt+i to view)", hidden)))
	}
	for _, line := range lines[hidden:] {
		out = append(out, nested+muted.Render(line))
	}
	return out, hidden > 0
}

func (r renderer) thought(thought Thought, width int, open, focused bool) drawing {
	warning, muted := r.fg(r.palette.Warning), r.fg(r.palette.Muted)
	mark, label := "+", "Thought: "
	if open {
		mark = "-"
	}
	if thought.State == Pending {
		mark, label = ui.SpinnerSlot, "Thinking: "
	}
	suffix := ""
	if thought.Elapsed > 0 {
		suffix = " · " + formatElapsed(thought.Elapsed)
	}
	head := mark + " " + label
	title := ansi.Truncate(thought.Title, max(width-len(indent)-ansi.StringWidth(head+suffix), 1), "…")
	styledHead := warning.Render(head)
	if focused && thought.Text != "" {
		styledHead = r.fg(r.palette.Build).Bold(true).Render(mark) + warning.Render(" "+label)
	}
	lines := []string{indent + styledHead + muted.Render(title+suffix)}
	if open && thought.Text != "" {
		lines = append(lines, "")
		for _, line := range strings.Split(r.md.Render(thought.Text, max(width-len(nested), 1)), "\n") {
			lines = append(lines, nested+muted.Render(ansi.Strip(line)))
		}
	}
	return drawing{lines: lines, expandable: thought.Text != ""}
}

func (r renderer) explored(group Explored, width int, open, focused bool) drawing {
	var reads, searches int
	state := Done
	for _, call := range group.Calls {
		if call.Icon == "→" {
			reads++
		} else {
			searches++
		}
		if call.State == Pending {
			state = Pending
		}
	}
	var counts []string
	if reads > 0 {
		counts = append(counts, plural(reads, "read", "reads"))
	}
	if searches > 0 {
		counts = append(counts, plural(searches, "search", "searches"))
	}
	verb := "Explored: "
	if state == Pending {
		verb = "Exploring: "
	}
	lines := []string{r.expandableRow(state, "→", verb+strings.Join(counts, ", "), width, true, open, focused)}
	var truncatedRows []int
	if open {
		for _, call := range group.Calls {
			lines = append(lines, "  "+r.row(call.State, call.Icon, call.Label, width-2))
			if output := ui.SanitizeText(call.Output); output != "" {
				detailLines, truncated := r.details(output, width-2)
				if truncated {
					truncatedRows = append(truncatedRows, len(lines))
				}
				lines = append(lines, prefixed(detailLines, "  ")...)
			}
		}
	}
	return drawing{lines: lines, expandable: true, truncatedRows: truncatedRows}
}

func (r renderer) edit(edit Edit, width int, open, focused bool) drawing {
	muted := r.fg(r.palette.Muted)
	subject := "files"
	switch {
	case len(edit.Paths) == 1:
		subject = edit.Paths[0]
	case len(edit.Paths) > 1:
		subject = fmt.Sprintf("%d files", len(edit.Paths))
	}
	prefix := "← "
	if edit.State == Pending {
		prefix = ui.SpinnerSlot + " "
	}
	files, err := diffview.ItemFiles(domain.TurnItem{DiffStr: edit.Patch, Edits: edit.Edits})
	var body []string
	for _, file := range files {
		if len(files) > 1 {
			body = append(body, r.filled(ui.Sanitize(file.Path), muted))
		}
		rows, _ := diffview.Hunks(r.palette, file, max(width-panelChrome, 1))
		body = append(body, rows...)
	}
	switch {
	case err != nil:
		body = r.appendFilled(body, wrap(ui.SanitizeText(strings.TrimRight(edit.Patch, "\n")), width-panelChrome), muted)
	case len(files) == 0 && len(edit.Paths) > 1:
		body = r.appendFilled(body, edit.Paths, muted)
	}
	expandable := len(body) > editPreviewRows
	header := r.filled(prefix+edit.Verb+" "+subject, muted)
	if expandable {
		header = r.filled(disclosureCue(open), r.disclosureStyle(focused)) + r.filled(" "+prefix+edit.Verb+" "+subject, muted)
	}
	content := []string{header}
	limit := maxOpenRows
	if !open {
		limit = editPreviewRows
	}
	var truncatedRows []int
	if len(body) > limit {
		label := fmt.Sprintf("(%d more lines)", len(body)-limit)
		if open {
			label = fmt.Sprintf("(%d more lines · click or alt+i to view)", len(body)-limit)
			truncatedRows = []int{1 + len(content) + 1 + limit}
		}
		body = append(body[:limit], r.filled(label, muted))
	}
	if len(body) > 0 {
		content = append(append(content, ""), body...)
	}
	if edit.Problem != "" {
		content = append(content, "")
		content = r.appendFilled(content, wrap("Error: "+edit.Problem, width-panelChrome), r.fg(r.palette.Error))
	}
	bar := r.palette.Screen
	if expandable && focused {
		bar = r.palette.Build
	}
	return drawing{lines: r.panel(bar, content, width), expandable: expandable, truncatedRows: truncatedRows}
}

type shellWrapCache struct {
	width           int
	rawLen          int
	lastLineStart   int
	lastLineWrapped int
	totalLines      int
	tail            []string
}

func wrapShellOutputLines(text string, wrapWidth int) []string {
	return wrap(ui.SanitizeText(text), wrapWidth)
}

func boundedTail(lines []string, limit int) []string {
	if len(lines) == 0 || limit <= 0 {
		return nil
	}
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	out := make([]string, len(lines))
	copy(out, lines)
	return out
}

func appendBoundedTail(base, extra []string, limit int) []string {
	if len(base)+len(extra) == 0 || limit <= 0 {
		return nil
	}
	if len(extra) >= limit {
		out := make([]string, limit)
		copy(out, extra[len(extra)-limit:])
		return out
	}
	keepBase := min(len(base), limit-len(extra))
	out := make([]string, keepBase+len(extra))
	copy(out, base[len(base)-keepBase:])
	copy(out[keepBase:], extra)
	return out
}

func buildShellWrapCache(output string, width int) shellWrapCache {
	cache := shellWrapCache{
		width:  width,
		rawLen: len(output),
	}
	if output == "" {
		return cache
	}
	wrapWidth := width - panelChrome
	lastNL := strings.LastIndexByte(output, '\n')
	if lastNL < 0 {
		body := ui.SanitizeText(output)
		if body == "" {
			return cache
		}
		wrapped := wrap(body, wrapWidth)
		cache.lastLineWrapped = len(wrapped)
		cache.totalLines = len(wrapped)
		cache.tail = boundedTail(wrapped, maxOpenRows)
		return cache
	}
	prefixWrapped := wrapShellOutputLines(output[:lastNL], wrapWidth)
	trailingWrapped := wrapShellOutputLines(output[lastNL+1:], wrapWidth)
	cache.lastLineStart = lastNL + 1
	cache.lastLineWrapped = len(trailingWrapped)
	cache.totalLines = len(prefixWrapped) + len(trailingWrapped)
	cache.tail = appendBoundedTail(prefixWrapped, trailingWrapped, maxOpenRows)
	return cache
}

func updateShellWrapCache(prev *shellWrapCache, prevOutput, nextOutput string, width int) shellWrapCache {
	if prev == nil || prev.width != width || prev.rawLen != len(prevOutput) || !strings.HasPrefix(nextOutput, prevOutput) {
		return buildShellWrapCache(nextOutput, width)
	}
	if len(nextOutput) == len(prevOutput) {
		return *prev
	}
	start := prev.lastLineStart
	if start < 0 || start > len(nextOutput) {
		return buildShellWrapCache(nextOutput, width)
	}
	prefixTotal := prev.totalLines - prev.lastLineWrapped
	if prefixTotal < 0 {
		return buildShellWrapCache(nextOutput, width)
	}
	var remaining []string
	if prev.lastLineWrapped < len(prev.tail) {
		remaining = prev.tail[:len(prev.tail)-prev.lastLineWrapped]
	}

	delta := nextOutput[start:]
	wrapWidth := width - panelChrome
	lastNL := strings.LastIndexByte(delta, '\n')

	var deltaWrapped []string
	var newLastLineStart int
	var newLastLineWrapped int
	if lastNL < 0 {
		body := ui.SanitizeText(delta)
		if body == "" && start == 0 {
			return shellWrapCache{width: width, rawLen: len(nextOutput)}
		}
		deltaWrapped = wrap(body, wrapWidth)
		newLastLineStart = start
		newLastLineWrapped = len(deltaWrapped)
	} else {
		prefixWrapped := wrapShellOutputLines(delta[:lastNL], wrapWidth)
		trailingWrapped := wrapShellOutputLines(delta[lastNL+1:], wrapWidth)
		newLastLineStart = start + lastNL + 1
		newLastLineWrapped = len(trailingWrapped)
		deltaWrapped = append(prefixWrapped, trailingWrapped...)
	}

	newTotal := prefixTotal + len(deltaWrapped)
	if len(remaining)+len(deltaWrapped) < min(newTotal, maxOpenRows) {
		return buildShellWrapCache(nextOutput, width)
	}
	return shellWrapCache{
		width:           width,
		rawLen:          len(nextOutput),
		lastLineStart:   newLastLineStart,
		lastLineWrapped: newLastLineWrapped,
		totalLines:      newTotal,
		tail:            appendBoundedTail(remaining, deltaWrapped, maxOpenRows),
	}
}

func (r renderer) shell(shell Shell, width int, open, focused bool) drawing {
	cache := buildShellWrapCache(shell.Output, width)
	return r.shellWithCache(shell, width, open, focused, &cache)
}

func (r renderer) shellWithCache(shell Shell, width int, open, focused bool, cache *shellWrapCache) drawing {
	text, muted := r.fg(r.palette.Text), r.fg(r.palette.Muted)
	command := wrap("$ "+shell.Command, width-panelChrome-2)
	clipped := len(command) > shellCommandRows
	if clipped && !open {
		command = append(command[:shellCommandRows-1], command[shellCommandRows-1]+" …")
	}
	if shell.State == Pending && len(command) > 0 {
		command[0] += " " + ui.SpinnerSlot
	}
	content := r.appendFilled(nil, command, text)
	overflowed := false
	var truncatedRows []int
	if cache != nil && cache.totalLines > 0 {
		overflowed = cache.totalLines > shellPreviewRows
		limit := shellPreviewRows
		if open {
			limit = maxOpenRows
		}
		hidden := max(cache.totalLines-limit, 0)
		content = append(content, "")
		if hidden > 0 {
			label := fmt.Sprintf("(%d earlier lines)", hidden)
			if open {
				label = fmt.Sprintf("(%d earlier lines · click or alt+i to view)", hidden)
				truncatedRows = []int{1 + len(content)}
			}
			content = append(content, r.filled(label, muted))
		}
		visible := cache.tail
		if len(visible) > limit {
			visible = visible[len(visible)-limit:]
		}
		content = r.appendFilled(content, visible, muted)
	}
	if shell.ExitCode != 0 {
		content = append(content, "", r.filled(fmt.Sprintf("exit %d", shell.ExitCode), r.fg(r.palette.Error)))
	}
	expandable := clipped || overflowed
	if expandable && len(content) > 0 {
		content[0] = r.filled(disclosureCue(open), r.disclosureStyle(focused)) + r.filled(" ", text) + content[0]
	}
	bar := r.palette.Screen
	if expandable && focused {
		bar = r.palette.Build
	}
	return drawing{lines: r.panel(bar, content, width), expandable: expandable, truncatedRows: truncatedRows}
}

func (r renderer) todos(todos Todos, width int) []string {
	muted := r.fg(r.palette.Muted)
	content := []string{r.filled("# Todos", muted), ""}
	for _, step := range todos.Steps {
		box, style := "[ ]", muted
		switch step.Status {
		case "completed":
			box = "[✓]"
		case "running", "in_progress", "inProgress":
			box, style = "[•]", r.fg(r.palette.Warning)
		case "cancelled", "failed", "skipped":
			box, style = "[-]", muted.Strikethrough(true)
		}
		for i, line := range wrap(step.Text, width-panelChrome-4) {
			prefix := box + " "
			if i > 0 {
				prefix = "    "
			}
			content = append(content, r.filled(prefix, style)+r.filled(line, style))
		}
	}
	return r.card(content, width)
}

func (r renderer) plan(plan Plan, width int, open, focused bool) drawing {
	body := strings.Split(r.md.Render(plan.Markdown, max(width-3, 1)), "\n")
	hidden := max(len(body)-planPreviewRows, 0)
	expandable := hidden > 0
	if expandable && !open {
		body = append(body[:planPreviewRows], r.fg(r.palette.Muted).Render(fmt.Sprintf("(%d more lines)", hidden)))
	}
	barColor := r.palette.Plan
	if expandable && focused {
		barColor = r.palette.Build
	}
	bar := r.fg(barColor).Render("┃") + "  "
	titleStyle := r.fg(r.palette.Plan).Bold(true)
	title := titleStyle.Render(ansi.Truncate("# "+plan.Title, max(width-3, 1), "…"))
	if expandable {
		title = r.disclosure(open, focused) + " " + titleStyle.Render(ansi.Truncate("# "+plan.Title, max(width-5, 1), "…"))
	}
	return drawing{lines: prefixed(append([]string{title, ""}, body...), bar), expandable: expandable}
}

func (r renderer) turnEnd(turn TurnEnd, width int) string {
	muted := r.fg(r.palette.Muted)
	mode := "Build"
	if turn.Mode == domain.InteractionModePlan {
		mode = "Plan"
	}
	line := indent + r.fg(r.modeColor(turn.Mode)).Render("▣ ") + r.fg(r.palette.Text).Render(mode)
	var details []string
	if turn.Model != "" {
		details = append(details, turn.Model)
	}
	if turn.Elapsed > 0 {
		details = append(details, formatElapsed(turn.Elapsed))
	}
	switch turn.Status {
	case domain.RunStatusInterrupted, domain.RunStatusCancelled:
		details = append(details, "interrupted")
	case domain.RunStatusFailed:
		details = append(details, "failed")
	}
	if turn.HiddenTools > 0 {
		details = append(details, plural(turn.HiddenTools, "tool", "tools")+" hidden")
	}
	for _, detail := range details {
		line += muted.Render(" · " + detail)
	}
	if turn.Checkpoint != "" {
		line += muted.Render(" · "+plural(turn.Totals.Count, "file", "files")+" ") +
			r.fg(r.palette.Diff.Added).Render(fmt.Sprintf("+%d", turn.Totals.Additions)) + " " +
			r.fg(r.palette.Diff.Removed).Render(fmt.Sprintf("-%d", turn.Totals.Deletions)) +
			muted.Render(" · diff")
	}
	return ansi.Truncate(line, width, "…")
}

func plural(count int, one, many string) string {
	if count == 1 {
		return fmt.Sprintf("%d %s", count, one)
	}
	return fmt.Sprintf("%d %s", count, many)
}

func formatElapsed(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	return fmt.Sprintf("%dm %ds", int(d.Minutes()), int(d.Seconds())%60)
}
