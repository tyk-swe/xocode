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
	lines      []string
	expandable bool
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
		return r.edit(block, width, open)
	case Shell:
		return r.shell(block, width, open)
	case Todos:
		return drawing{lines: r.todos(block, width)}
	case Plan:
		return r.plan(block, width, open)
	case Subagent:
		icon := "│"
		if block.State == Done {
			icon = "✓"
		}
		return r.expandable([]string{r.expandableRow(block.State, icon, block.Title+" · "+block.Status, width, block.Body != "", open, focused)}, block.Body, width, open)
	case TurnEnd:
		return drawing{lines: []string{r.turnEnd(block, width)}}
	case Failure:
		return drawing{lines: r.wrapped("Error: "+block.Message, width, r.fg(r.palette.Error))}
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

func (r renderer) disclosure(open, focused bool) string {
	cue := "+"
	if open {
		cue = "-"
	}
	style := r.fg(r.palette.Muted)
	if focused {
		style = r.fg(r.palette.Build).Bold(true)
	}
	return style.Render(cue)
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
	if open && body != "" {
		lines = append(lines, r.details(body, width)...)
	}
	return drawing{lines: lines, expandable: body != ""}
}

func (r renderer) details(text string, width int) []string {
	lines := wrap(text, width-len(nested))
	hidden := max(len(lines)-maxOpenRows, 0)
	muted := r.fg(r.palette.Muted)
	out := make([]string, 0, len(lines)-hidden+1)
	if hidden > 0 {
		out = append(out, nested+muted.Render(fmt.Sprintf("(%d earlier lines)", hidden)))
	}
	for _, line := range lines[hidden:] {
		out = append(out, nested+muted.Render(line))
	}
	return out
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
	if focused && thought.State != Pending {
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
	if open {
		for _, call := range group.Calls {
			lines = append(lines, "  "+r.row(call.State, call.Icon, call.Label, width-2))
			if output := ui.SanitizeText(call.Output); output != "" {
				lines = append(lines, prefixed(r.details(output, width-2), "  ")...)
			}
		}
	}
	return drawing{lines: lines, expandable: true}
}

func (r renderer) edit(edit Edit, width int, open bool) drawing {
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
	content := []string{r.filled(prefix+edit.Verb+" "+subject, muted)}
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
	hidden := max(len(body)-editPreviewRows, 0)
	limit := maxOpenRows
	if !open {
		limit = editPreviewRows
	}
	if len(body) > limit {
		body = append(body[:limit], r.filled(fmt.Sprintf("(%d more lines)", len(body)-limit), muted))
	}
	if len(body) > 0 {
		content = append(append(content, ""), body...)
	}
	if edit.Problem != "" {
		content = append(content, "")
		content = r.appendFilled(content, wrap("Error: "+edit.Problem, width-panelChrome), r.fg(r.palette.Error))
	}
	return drawing{lines: r.card(content, width), expandable: hidden > 0}
}

func (r renderer) shell(shell Shell, width int, open bool) drawing {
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
	hidden := 0
	body := ui.SanitizeText(shell.Output)
	if body != "" {
		output := wrap(body, width-panelChrome)
		limit := shellPreviewRows
		if open {
			limit = maxOpenRows
		}
		hidden = max(len(output)-limit, 0)
		content = append(content, "")
		if hidden > 0 {
			content = append(content, r.filled(fmt.Sprintf("(%d earlier lines)", hidden), muted))
		}
		content = r.appendFilled(content, output[hidden:], muted)
	}
	if shell.ExitCode != 0 {
		content = append(content, "", r.filled(fmt.Sprintf("exit %d", shell.ExitCode), r.fg(r.palette.Error)))
	}
	return drawing{lines: r.card(content, width), expandable: clipped || strings.Count(body, "\n") >= shellPreviewRows || hidden > 0}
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

func (r renderer) plan(plan Plan, width int, open bool) drawing {
	bar := r.fg(r.palette.Plan).Render("┃") + "  "
	body := strings.Split(r.md.Render(plan.Markdown, max(width-3, 1)), "\n")
	hidden := max(len(body)-planPreviewRows, 0)
	if hidden > 0 && !open {
		body = append(body[:planPreviewRows], r.fg(r.palette.Muted).Render(fmt.Sprintf("(%d more lines)", hidden)))
	}
	title := r.fg(r.palette.Plan).Bold(true).Render(ansi.Truncate("# "+plan.Title, max(width-3, 1), "…"))
	return drawing{lines: prefixed(append([]string{title, ""}, body...), bar), expandable: hidden > 0}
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
