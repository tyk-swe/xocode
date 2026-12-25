package dock

import (
	"image/color"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const (
	margin    = 3
	buttonGap = 1
)

type Size struct {
	Width  int
	Height int
}

type Outcome interface{ outcome() }

type Decided struct {
	ThreadID  domain.ThreadID
	RequestID domain.RuntimeRequestID
	Decision  domain.ApprovalDecision
	Feedback  string
}

type Answered struct {
	ThreadID              domain.ThreadID
	RequestID             domain.RuntimeRequestID
	Answers               domain.UserInputAnswers
	AnswerAttachmentPaths map[string][]string
}

type Dismissed struct {
	ThreadID  domain.ThreadID
	RequestID domain.RuntimeRequestID
}

type PlanChosen struct {
	Plan   string
	Action PlanAction
}

type PlanClosed struct {
	Plan string
}

func (Decided) outcome()    {}
func (Answered) outcome()   {}
func (Dismissed) outcome()  {}
func (PlanChosen) outcome() {}
func (PlanClosed) outcome() {}

type Result struct {
	Handled bool
	Outcome Outcome
	Cmd     tea.Cmd
}

type Prompt interface {
	Key() string
	Editing() bool
	Fullscreen() bool
	SetPalette(ui.Palette) Prompt
	Update(msg tea.Msg, size Size, armed bool) (Prompt, Result)
	Click(x, y int, size Size, armed bool) (Prompt, Result)
	Scroll(delta int, size Size) Prompt
	View(size Size) []string
}

type target struct {
	row, from, to, id int
}

type sheet struct {
	palette ui.Palette
	accent  color.Color
	width   int
	rows    []string
	targets []target
}

func newSheet(palette ui.Palette, accent color.Color, width int) sheet {
	return sheet{palette: palette, accent: accent, width: width}
}

func (s sheet) inner() int  { return max(s.width-margin-1, 1) }
func (s sheet) bar() string { return ui.Fg(s.accent).Render("┃") + "  " }

func (s sheet) add(rows ...string) sheet {
	added := make([]string, len(rows))
	for i, row := range rows {
		added[i] = s.bar() + ui.Truncate(row, s.inner())
	}
	s.rows = append(slices.Clip(s.rows), added...)
	return s
}

func (s sheet) text(content string, foreground color.Color) sheet {
	if content == "" {
		return s
	}
	return s.add(wrapped(content, s.inner(), ui.Fg(foreground))...)
}

func (s sheet) clickable(id int, rows ...string) sheet {
	for i := range rows {
		s.targets = append(slices.Clip(s.targets), target{row: len(s.rows) + i, from: 0, to: s.width, id: id})
	}
	return s.add(rows...)
}

func (s sheet) footer(rows ...string) sheet {
	style := lipgloss.NewStyle().Background(s.palette.Element)
	bar := ui.Fg(s.accent).Background(s.palette.Element).Render("┃")
	added := make([]string, len(rows))
	for i, row := range rows {
		line := "  " + ui.Truncate(row, s.inner())
		padding := strings.Repeat(" ", max(s.width-1-ansi.StringWidth(line), 0))
		added[i] = bar + keepBackground(line+padding, style)
	}
	s.rows = append(slices.Clip(s.rows), added...)
	return s
}

func (s sheet) buttons(labels []string, selected int, hint string) sheet {
	active := ui.Fg(s.palette.Screen).Background(s.accent).Bold(true)
	idle := ui.Fg(s.palette.Muted).Background(s.palette.Element)
	var rows []string
	row, column := "", 0
	for i, label := range labels {
		style := idle
		if i == selected {
			style = active
		}
		button := style.Render(" " + ui.Truncate(ui.Sanitize(label), max(s.inner()-2, 1)) + " ")
		width := ansi.StringWidth(button)
		if column > 0 && column+buttonGap+width > s.inner() {
			rows = append(rows, row)
			row, column = "", 0
		}
		if column > 0 {
			row, column = row+idle.Render(strings.Repeat(" ", buttonGap)), column+buttonGap
		}
		s.targets = append(slices.Clip(s.targets), target{row: len(s.rows) + len(rows), from: margin + column, to: margin + column + width, id: i})
		row, column = row+button, column+width
	}
	if hintWidth := ansi.StringWidth(hint); column+hintWidth+2 <= s.inner() {
		row += idle.Render(strings.Repeat(" ", s.inner()-column-hintWidth)) + hint
		return s.footer(append(rows, row)...)
	}
	return s.footer(append(rows, row, hint)...)
}

func (s sheet) targetAt(x, y int) (int, bool) {
	if i := slices.IndexFunc(s.targets, func(t target) bool { return t.row == y && x >= t.from && x < t.to }); i >= 0 {
		return s.targets[i].id, true
	}
	return 0, false
}

func keepBackground(line string, style lipgloss.Style) string {
	opening, _, _ := strings.Cut(style.Render("\x00"), "\x00")
	return opening + strings.ReplaceAll(line, ansi.ResetStyle, ansi.ResetStyle+opening) + ansi.ResetStyle
}

func wrapped(content string, width int, style lipgloss.Style) []string {
	if content == "" {
		return nil
	}
	var rows []string
	for line := range strings.SplitSeq(strings.TrimRight(content, "\n"), "\n") {
		for part := range strings.SplitSeq(ansi.Wrap(ui.Sanitize(line), width, ""), "\n") {
			rows = append(rows, style.Render(part))
		}
	}
	return rows
}

func hint(palette ui.Palette, pairs ...string) string {
	text := ui.Fg(palette.Text).Background(palette.Element)
	muted := ui.Fg(palette.Muted).Background(palette.Element)
	parts := make([]string, 0, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		parts = append(parts, text.Render(pairs[i])+muted.Render(" "+pairs[i+1]))
	}
	return strings.Join(parts, muted.Render("  "))
}

func cycle(index, delta, count int) int {
	if count == 0 {
		return 0
	}
	return ((index+delta)%count + count) % count
}

func handled(p Prompt, cmd tea.Cmd) (Prompt, Result) {
	return p, Result{Handled: true, Cmd: cmd}
}
