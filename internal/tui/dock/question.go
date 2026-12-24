package dock

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const (
	customLabel  = "Type your own answer"
	submitTarget = -1
)

type answer struct {
	cursor int
	picked []int
	custom string
}

type Question struct {
	palette      ui.Palette
	request      domain.RuntimeRequest
	step         int
	reviewCursor int
	answers      []answer
	editing      bool
	warning      string
	input        textinput.Model
}

func NewQuestion(palette ui.Palette, request domain.RuntimeRequest) (Question, tea.Cmd) {
	input := ui.NewInput(palette, customLabel)
	input.CharLimit = 0
	answers := make([]answer, len(request.Questions))
	for i, q := range request.Questions {
		match := slices.IndexFunc(q.Options, func(o domain.UserInputQuestionOption) bool {
			return q.InitialAnswer != "" && (o.Value == q.InitialAnswer || o.Label == q.InitialAnswer)
		})
		if match >= 0 {
			answers[i] = answer{cursor: match, picked: []int{match}}
		} else {
			answers[i] = answer{custom: q.InitialAnswer}
		}
	}
	return Question{palette: palette, request: request, answers: answers, input: input}.enter(0)
}

func (q Question) Refresh(request domain.RuntimeRequest) Question {
	if len(request.Questions) == len(q.request.Questions) {
		q.request = request
	}
	return q
}

func (q Question) Key() string      { return string(q.request.ID) }
func (q Question) Editing() bool    { return q.editing }
func (q Question) Fullscreen() bool { return false }

func (q Question) WithPalette(palette ui.Palette) Question {
	q.palette = palette
	q.input = ui.StyleInput(q.input, palette)
	return q
}

func (q Question) SetPalette(palette ui.Palette) Prompt {
	return q.WithPalette(palette)
}

func (q Question) steps() int {
	count := len(q.request.Questions)
	if count > 1 || slices.ContainsFunc(q.request.Questions, func(question domain.UserInputQuestion) bool { return question.MultiSelect }) {
		return count + 1
	}
	return count
}

func (q Question) reviewing() bool                   { return q.step >= len(q.request.Questions) }
func (q Question) current() domain.UserInputQuestion { return q.request.Questions[q.step] }

func rowCount(question domain.UserInputQuestion) int {
	if question.AllowCustomAnswer || len(question.Options) == 0 {
		return len(question.Options) + 1
	}
	return len(question.Options)
}

func (q Question) with(change answer) Question {
	q.answers = slices.Clone(q.answers)
	q.answers[q.step] = change
	return q
}

func (q Question) enter(step int) (Question, tea.Cmd) {
	q.step, q.reviewCursor, q.editing, q.warning = step, 0, false, ""
	q.input.Blur()
	if step >= len(q.request.Questions) || len(q.current().Options) > 0 {
		return q, nil
	}
	return q.edit()
}

func (q Question) edit() (Question, tea.Cmd) {
	q.editing = true
	q.input.SetValue(q.answers[q.step].custom)
	q.input.CursorEnd()
	return q, q.input.Focus()
}

func (q Question) commit() Question {
	change := q.answers[q.step]
	change.custom = strings.TrimSpace(q.input.Value())
	if change.custom != "" && !q.current().MultiSelect {
		change.picked = nil
	}
	q = q.with(change)
	q.editing = false
	q.input.Blur()
	return q
}

func (q Question) Update(msg tea.Msg, _ Size, armed bool) (Prompt, Result) {
	key, isKey := msg.(tea.KeyPressMsg)
	if q.editing {
		return q.updateInput(msg, key.String(), armed)
	}
	if !isKey {
		return q, Result{}
	}
	name := key.String()
	if len(q.request.Questions) == 0 {
		switch name {
		case "enter":
			if !armed {
				return q, Result{Handled: true}
			}
			return q.submit()
		case "esc":
			if !armed {
				return q, Result{Handled: true}
			}
			return q.dismiss()
		}
		return q, Result{}
	}
	switch name {
	case "esc":
		if !armed {
			return q, Result{Handled: true}
		}
		return q.dismiss()
	case "left", "h", "shift+tab":
		return q.move(-1)
	case "right", "l", "tab":
		return q.move(1)
	case "enter":
		if !armed {
			return q, Result{Handled: true}
		}
		if q.reviewing() {
			return q.submit()
		}
		return q.choose(q.answers[q.step].cursor)
	}
	if q.reviewing() {
		switch name {
		case "up", "k":
			q.reviewCursor = max(q.reviewCursor-1, 0)
			return q, Result{Handled: true}
		case "down", "j":
			q.reviewCursor = min(q.reviewCursor+1, max(len(q.request.Questions)-1, 0))
			return q, Result{Handled: true}
		}
		return q, Result{}
	}
	change := q.answers[q.step]
	switch name {
	case "up", "k":
		change.cursor = cycle(change.cursor, -1, rowCount(q.current()))
		return q.with(change), Result{Handled: true}
	case "down", "j":
		change.cursor = cycle(change.cursor, 1, rowCount(q.current()))
		return q.with(change), Result{Handled: true}
	case "space":
		if !armed {
			return q, Result{Handled: true}
		}
		return q.choose(change.cursor)
	}
	number, err := strconv.Atoi(name)
	if err != nil || number < 1 || number > rowCount(q.current()) {
		return q, Result{}
	}
	if !armed {
		return q, Result{Handled: true}
	}
	return q.choose(number - 1)
}

func (q Question) updateInput(msg tea.Msg, key string, armed bool) (Prompt, Result) {
	switch key {
	case "esc":
		if len(q.current().Options) == 0 {
			return q.commit(), Result{Handled: true}
		}
		q.editing = false
		q.input.Blur()
		return q, Result{Handled: true}
	case "enter":
		if !armed {
			return q, Result{Handled: true}
		}
		q = q.commit()
		switch {
		case q.current().MultiSelect:
			return q, Result{Handled: true}
		case q.answers[q.step].custom == "" && q.current().Required:
			return handled(q.edit())
		default:
			return q.advance()
		}
	case "tab":
		return q.commit().move(1)
	case "shift+tab":
		return q.commit().move(-1)
	}
	var cmd tea.Cmd
	q.input, cmd = q.input.Update(msg)
	return handled(q, cmd)
}

func (q Question) move(delta int) (Prompt, Result) {
	return handled(q.enter(cycle(q.step, delta, q.steps())))
}

func (q Question) advance() (Prompt, Result) {
	if q.step+1 >= q.steps() {
		return q.submit()
	}
	return handled(q.enter(q.step + 1))
}

func (q Question) choose(row int) (Prompt, Result) {
	question, change := q.current(), q.answers[q.step]
	change.cursor = row
	if row >= len(question.Options) {
		return handled(q.with(change).edit())
	}
	if question.MultiSelect {
		if at := slices.Index(change.picked, row); at >= 0 {
			change.picked = slices.Delete(slices.Clone(change.picked), at, at+1)
		} else {
			change.picked = slices.Sorted(slices.Values(append(slices.Clone(change.picked), row)))
		}
		return q.with(change), Result{Handled: true}
	}
	change.picked, change.custom = []int{row}, ""
	return q.with(change).advance()
}

func (q Question) values(i int) []string {
	question, given := q.request.Questions[i], q.answers[i]
	var values []string
	for _, row := range given.picked {
		option := question.Options[row]
		values = append(values, cmp.Or(option.Value, option.Label))
	}
	if given.custom != "" {
		values = append(values, given.custom)
	}
	return values
}

func (q Question) submit() (Prompt, Result) {
	answers := make(domain.UserInputAnswers, len(q.request.Questions))
	for i, question := range q.request.Questions {
		values := q.values(i)
		switch {
		case len(values) == 0 && question.Required:
			next, cmd := q.enter(i)
			next.warning = "An answer is required"
			return handled(next, cmd)
		case len(values) == 0:
		case question.MultiSelect:
			answers[question.ID] = values
		default:
			answers[question.ID] = values[0]
		}
	}
	return q, Result{Handled: true, Outcome: Answered{ThreadID: q.request.ThreadID, RequestID: q.request.ID, Answers: answers}}
}

func (q Question) dismiss() (Prompt, Result) {
	return q, Result{Handled: true, Outcome: Dismissed{ThreadID: q.request.ThreadID, RequestID: q.request.ID}}
}

func (q Question) Click(x, y int, size Size, armed bool) (Prompt, Result) {
	id, ok := q.layout(size).targetAt(x, y)
	if !ok || !armed {
		return q, Result{Handled: true}
	}
	switch {
	case id == submitTarget:
		return q.submit()
	case q.reviewing():
		return handled(q.enter(id))
	case q.editing:
		q = q.commit()
	}
	return q.choose(id)
}

func (q Question) Scroll(delta int, _ Size) Prompt {
	if q.editing || len(q.request.Questions) == 0 {
		return q
	}
	if q.reviewing() {
		q.reviewCursor = min(max(q.reviewCursor+delta, 0), len(q.request.Questions)-1)
		return q
	}
	change := q.answers[q.step]
	change.cursor = min(max(change.cursor+delta, 0), rowCount(q.current())-1)
	return q.with(change)
}

func (q Question) View(size Size) []string { return q.layout(size).rows }

func (q Question) layout(size Size) sheet {
	s := newSheet(q.palette, q.palette.Build, size.Width).add("")
	text, muted := ui.Fg(q.palette.Text), ui.Fg(q.palette.Muted)
	if len(q.request.Questions) == 0 {
		return s.text(q.request.Prompt, q.palette.Text).add("").
			footer(hint(q.palette, "enter", "continue", "esc", "dismiss"))
	}
	title := "Question"
	if q.reviewing() {
		title = "Review your answers"
	} else if header := q.current().Header; header != "" {
		title = ui.Sanitize(header)
	}
	if q.steps() > 1 && !q.reviewing() {
		title += muted.Render(fmt.Sprintf("  Field %d of %d", q.step+1, len(q.request.Questions)))
	}
	s = s.add(text.Bold(true).Render(title))
	keys := []string{"↑↓", "select", "enter", "choose"}
	if q.reviewing() {
		blocks := make([][]string, len(q.request.Questions))
		for i, question := range q.request.Questions {
			label := cmp.Or(question.Header, question.Question)
			given := cmp.Or(strings.Join(q.values(i), ", "), "(no answer)")
			rowStyle := text
			if i == q.reviewCursor && len(q.request.Questions) > 1 {
				rowStyle = ui.Fg(q.palette.Secondary).Background(q.palette.Element)
			}
			blocks[i] = []string{muted.Render(ui.Sanitize(label)+": ") + rowStyle.Render(ui.Sanitize(given))}
		}
		room := max(size.Height-len(s.rows)-3, 1)
		cursor := min(max(q.reviewCursor, 0), len(blocks)-1)
		first := windowStart(blocks, cursor, room)
		used := 0
		for i := first; i < len(blocks); i++ {
			if used > 0 && used+len(blocks[i]) > room {
				break
			}
			s, used = s.clickable(i, blocks[i]...), used+len(blocks[i])
		}
		if len(blocks) > room {
			keys = []string{"↑↓", "scroll", "enter", "submit"}
		} else {
			keys = []string{"enter", "submit"}
		}
	} else {
		s = s.text(q.current().Question, q.palette.Text).add("")
		s = q.options(s, size.Height-len(s.rows)-3)
		switch {
		case q.editing:
			keys = []string{"enter", "save"}
		case q.current().MultiSelect:
			keys = []string{"↑↓", "select", "space", "toggle"}
		}
	}
	if q.steps() > 1 {
		keys = append(keys, "⇆", "field")
	}
	escape := "dismiss"
	if q.editing {
		escape = "back"
	}
	s = s.text(q.warning, q.palette.Error).add("")
	if q.reviewing() {
		s.targets = append(slices.Clip(s.targets), target{row: len(s.rows), from: 0, to: s.width, id: submitTarget})
	}
	return s.footer(hint(q.palette, append(keys, "esc", escape)...))
}

func (q Question) options(s sheet, room int) sheet {
	question, given := q.current(), q.answers[q.step]
	text, muted := ui.Fg(q.palette.Text), ui.Fg(q.palette.Muted)
	blocks := make([][]string, rowCount(question))
	for i := range blocks {
		label, description, chosen := customLabel, "", given.custom != ""
		if i < len(question.Options) {
			option := question.Options[i]
			label, description, chosen = ui.Sanitize(option.Label), option.Description, slices.Contains(given.picked, i)
		} else if given.custom != "" {
			label = ui.Sanitize(given.custom)
		}
		style := text
		if i == given.cursor {
			style = ui.Fg(q.palette.Secondary).Background(q.palette.Element)
		}
		mark := ""
		if question.MultiSelect {
			mark = "[ ] "
			if chosen {
				mark = "[✓] "
			}
		}
		line := style.Render(fmt.Sprintf("%d. %s%s", i+1, mark, label))
		if chosen && !question.MultiSelect {
			line += ui.Fg(q.palette.Success).Render(" ✓")
		}
		if i >= len(question.Options) && q.editing {
			field := q.input
			field.SetWidth(max(s.inner()-4, 1))
			line = muted.Render(fmt.Sprintf("%d. ", i+1)) + field.View()
		}
		blocks[i] = []string{line}
		if description != "" {
			for _, row := range wrapped(description, max(s.inner()-3, 1), muted) {
				blocks[i] = append(blocks[i], "   "+row)
			}
		}
	}
	first := windowStart(blocks, given.cursor, room)
	used := 0
	for i := first; i < len(blocks); i++ {
		if used > 0 && used+len(blocks[i]) > room {
			break
		}
		s, used = s.clickable(i, blocks[i]...), used+len(blocks[i])
	}
	return s
}

func windowStart(blocks [][]string, cursor, room int) int {
	first, used := cursor, 0
	for i := cursor; i >= 0; i-- {
		if used += len(blocks[i]); used > room {
			break
		}
		first = i
	}
	return first
}
