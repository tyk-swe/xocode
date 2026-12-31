package dock

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/composer"
	"github.com/tyk-swe/xocode/internal/tui/ui"
	"github.com/tyk-swe/xocode/internal/usererr"
)

const (
	customLabel  = "Type your own answer"
	submitTarget = -1
)

type answer struct {
	cursor      int
	picked      []int
	custom      string
	attachments []string
}

type Question struct {
	palette      ui.Palette
	request      domain.RuntimeRequest
	root         string
	step         int
	reviewCursor int
	answers      []answer
	editing      bool
	warning      string
	input        textinput.Model
	revision     uint64
}

func NewQuestion(palette ui.Palette, request domain.RuntimeRequest, root string) (Question, tea.Cmd) {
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
	return Question{palette: palette, request: request, root: root, answers: answers, input: input}.enter(0)
}

type QuestionAnswerSnapshot struct {
	Cursor      int      `json:"cursor,omitempty"`
	Picked      []int    `json:"picked,omitempty"`
	Custom      string   `json:"custom,omitempty"`
	Attachments []string `json:"attachments,omitempty"`
}

type QuestionSnapshot struct {
	ThreadID     domain.ThreadID          `json:"thread_id"`
	RequestID    domain.RuntimeRequestID  `json:"request_id"`
	Step         int                      `json:"step,omitempty"`
	ReviewCursor int                      `json:"review_cursor,omitempty"`
	Editing      bool                     `json:"editing,omitempty"`
	InputValue   string                   `json:"input_value,omitempty"`
	Answers      []QuestionAnswerSnapshot `json:"answers,omitempty"`
}

func (q Question) ThreadID() domain.ThreadID {
	return q.request.ThreadID
}

func (q Question) HasDraft() bool {
	if q.step > 0 || q.reviewCursor > 0 {
		return true
	}
	if q.editing && strings.TrimSpace(q.input.Value()) != "" {
		return true
	}
	for _, a := range q.answers {
		if a.custom != "" || len(a.picked) > 0 || len(a.attachments) > 0 {
			return true
		}
	}
	return false
}

func (q Question) Snapshot() QuestionSnapshot {
	answers := make([]QuestionAnswerSnapshot, len(q.answers))
	for i, a := range q.answers {
		answers[i] = QuestionAnswerSnapshot{
			Cursor:      a.cursor,
			Picked:      slices.Clone(a.picked),
			Custom:      a.custom,
			Attachments: slices.Clone(a.attachments),
		}
	}
	inputVal := ""
	if q.editing {
		inputVal = q.input.Value()
	}
	return QuestionSnapshot{
		ThreadID:     q.request.ThreadID,
		RequestID:    q.request.ID,
		Step:         q.step,
		ReviewCursor: q.reviewCursor,
		Editing:      q.editing,
		InputValue:   inputVal,
		Answers:      answers,
	}
}

func (s QuestionSnapshot) Equal(other QuestionSnapshot) bool {
	if s.ThreadID != other.ThreadID ||
		s.RequestID != other.RequestID ||
		s.Step != other.Step ||
		s.ReviewCursor != other.ReviewCursor ||
		s.Editing != other.Editing ||
		s.InputValue != other.InputValue ||
		len(s.Answers) != len(other.Answers) {
		return false
	}
	for i := range s.Answers {
		a, b := s.Answers[i], other.Answers[i]
		if a.Cursor != b.Cursor ||
			a.Custom != b.Custom ||
			!slices.Equal(a.Picked, b.Picked) ||
			!slices.Equal(a.Attachments, b.Attachments) {
			return false
		}
	}
	return true
}

func (s QuestionSnapshot) Validate() error {
	if strings.TrimSpace(string(s.RequestID)) == "" {
		return fmt.Errorf("missing question request_id")
	}
	if s.Step < 0 || s.ReviewCursor < 0 {
		return fmt.Errorf("negative question step or review cursor")
	}
	for i, a := range s.Answers {
		if a.Cursor < 0 {
			return fmt.Errorf("negative answer cursor at index %d", i)
		}
		for _, p := range a.Picked {
			if p < 0 {
				return fmt.Errorf("negative picked option at index %d", i)
			}
		}
	}
	return nil
}

func (s QuestionSnapshot) RemapAttachments(fn func(string) string) QuestionSnapshot {
	if fn == nil || len(s.Answers) == 0 {
		return s
	}
	answers := make([]QuestionAnswerSnapshot, len(s.Answers))
	for i, a := range s.Answers {
		copied := a
		if len(a.Attachments) > 0 {
			files := make([]string, len(a.Attachments))
			for j, path := range a.Attachments {
				files[j] = fn(path)
			}
			copied.Attachments = files
		}
		answers[i] = copied
	}
	s.Answers = answers
	return s
}

func (s QuestionSnapshot) Attachments() []string {
	var files []string
	for _, a := range s.Answers {
		files = append(files, a.Attachments...)
	}
	return files
}

func (s QuestionSnapshot) WithoutUnreadableFiles() (QuestionSnapshot, []string) {
	if len(s.Answers) == 0 {
		return s, nil
	}
	var skipped []string
	answers := make([]QuestionAnswerSnapshot, len(s.Answers))
	for i, a := range s.Answers {
		copied := a
		if len(a.Attachments) > 0 {
			kept := make([]string, 0, len(a.Attachments))
			for _, path := range a.Attachments {
				if isReadableRegularFile(path) {
					kept = append(kept, path)
				} else {
					skipped = append(skipped, path)
				}
			}
			copied.Attachments = kept
		}
		answers[i] = copied
	}
	if len(skipped) == 0 {
		return s, nil
	}
	s.Answers = answers
	return s, skipped
}

func isReadableRegularFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	return err == nil && info.Mode().IsRegular()
}

func RestoreQuestion(palette ui.Palette, request domain.RuntimeRequest, root string, snap QuestionSnapshot) (Question, tea.Cmd) {
	q, cmd := NewQuestion(palette, request, root)
	if len(request.Questions) == 0 {
		return q, cmd
	}
	answers := make([]answer, len(request.Questions))
	for i, question := range request.Questions {
		if i >= len(snap.Answers) {
			answers[i] = q.answers[i]
			continue
		}
		src := snap.Answers[i]
		maxRow := rowCount(question) - 1
		cursor := min(max(src.Cursor, 0), max(maxRow, 0))
		var picked []int
		for _, p := range src.Picked {
			if p >= 0 && p < len(question.Options) && !slices.Contains(picked, p) {
				picked = append(picked, p)
			}
		}
		slices.Sort(picked)
		answers[i] = answer{
			cursor:      cursor,
			picked:      picked,
			custom:      src.Custom,
			attachments: slices.Clone(src.Attachments),
		}
	}
	q.answers = answers
	maxStep := max(q.steps()-1, 0)
	step := min(max(snap.Step, 0), maxStep)
	q, cmd = q.enter(step)
	q.reviewCursor = min(max(snap.ReviewCursor, 0), max(len(request.Questions)-1, 0))
	if snap.Editing && !q.reviewing() && (q.current().AllowCustomAnswer || len(q.current().Options) == 0) {
		q.editing = true
		q.input.SetValue(snap.InputValue)
		q.input.CursorEnd()
		cmd = q.input.Focus()
	}
	q.revision++
	return q, cmd
}

func (q Question) Refresh(request domain.RuntimeRequest) Question {
	if len(request.Questions) == len(q.request.Questions) {
		q.request = request
	}
	return q
}

func (q Question) Key() string      { return string(q.request.ID) }
func (q Question) Revision() uint64 { return q.revision }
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
	prev := q.answers[q.step]
	if prev.cursor == change.cursor &&
		prev.custom == change.custom &&
		slices.Equal(prev.picked, change.picked) &&
		slices.Equal(prev.attachments, change.attachments) {
		return q
	}
	q.answers = slices.Clone(q.answers)
	q.answers[q.step] = change
	q.revision++
	return q
}

func (q Question) enter(step int) (Question, tea.Cmd) {
	if q.step != step || q.reviewCursor != 0 || q.editing {
		q.revision++
	}
	q.step, q.reviewCursor, q.editing, q.warning = step, 0, false, ""
	q.input.Blur()
	if step >= len(q.request.Questions) || len(q.current().Options) > 0 {
		return q, nil
	}
	return q.edit()
}

func (q Question) edit() (Question, tea.Cmd) {
	target := q.answers[q.step].custom
	if !q.editing || q.input.Value() != target {
		q.revision++
	}
	q.editing = true
	q.input.SetValue(target)
	q.input.CursorEnd()
	return q, q.input.Focus()
}

func (q Question) commit() Question {
	change := q.answers[q.step]
	change.custom = strings.TrimSpace(q.input.Value())
	if (change.custom != "" || len(change.attachments) > 0) && !q.current().MultiSelect {
		change.picked = nil
	}
	wasEditing := q.editing
	q = q.with(change)
	q.editing = false
	if wasEditing {
		q.revision++
	}
	q.input.Blur()
	return q
}

func (q Question) totalAttachments() int {
	total := 0
	for _, a := range q.answers {
		total += len(a.attachments)
	}
	return total
}

func (q Question) WithWarning(warning string) Question {
	q.warning = warning
	return q
}

func (q Question) AttachFile(path string) (Question, error) {
	if q.reviewing() || q.step < 0 || q.step >= len(q.answers) {
		return q, fmt.Errorf("select a question before attaching files")
	}
	if q.totalAttachments() >= domain.MaxAttachmentsPerMessage {
		err := fmt.Errorf("a response takes at most %d attachments", domain.MaxAttachmentsPerMessage)
		q.warning = usererr.Format(usererr.TUI, err)
		return q, err
	}
	if err := composer.ValidateAttachmentFile(path); err != nil {
		q.warning = usererr.Format(usererr.TUI, err)
		return q, err
	}
	change := q.answers[q.step]
	change.attachments = append(slices.Clone(change.attachments), path)
	if !q.current().MultiSelect {
		change.picked = nil
	}
	q = q.with(change)
	q.warning = ""
	return q, nil
}

func (q Question) RemoveLastAttachment() Question {
	if q.reviewing() || q.step < 0 || q.step >= len(q.answers) {
		return q
	}
	change := q.answers[q.step]
	if len(change.attachments) == 0 {
		return q
	}
	change.attachments = slices.Clone(change.attachments[:len(change.attachments)-1])
	q = q.with(change)
	q.warning = ""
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
			if next := max(q.reviewCursor-1, 0); next != q.reviewCursor {
				q.reviewCursor = next
				q.revision++
			}
			return q, Result{Handled: true}
		case "down", "j":
			if next := min(q.reviewCursor+1, max(len(q.request.Questions)-1, 0)); next != q.reviewCursor {
				q.reviewCursor = next
				q.revision++
			}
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
	case "backspace", "delete":
		if change.cursor >= len(q.current().Options) && len(change.attachments) > 0 {
			return q.RemoveLastAttachment(), Result{Handled: true}
		}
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

func cutSlashCommand(val, name string) (string, bool) {
	rest, ok := strings.CutPrefix(val, name)
	if !ok {
		return "", false
	}
	if rest == "" {
		return "", true
	}
	if rest[0] != ' ' && rest[0] != '\t' {
		return "", false
	}
	return strings.TrimSpace(rest), true
}

func (q Question) updateInput(msg tea.Msg, key string, armed bool) (Prompt, Result) {
	if paste, isPaste := msg.(tea.PasteMsg); isPaste {
		content := strings.ReplaceAll(strings.ReplaceAll(paste.Content, "\r\n", "\n"), "\r", "\n")
		if file, ok := composer.AttachableFile(content, q.root); ok {
			next, _ := q.AttachFile(file)
			return next, Result{Handled: true}
		}
	}
	switch key {
	case "esc":
		if len(q.current().Options) == 0 {
			return q.commit(), Result{Handled: true}
		}
		if q.editing {
			q.editing = false
			q.revision++
		}
		q.input.Blur()
		return q, Result{Handled: true}
	case "backspace":
		if q.input.Value() == "" && len(q.answers[q.step].attachments) > 0 {
			return q.RemoveLastAttachment(), Result{Handled: true}
		}
	case "enter":
		if !armed {
			return q, Result{Handled: true}
		}
		val := strings.TrimSpace(q.input.Value())
		if rest, ok := cutSlashCommand(val, "/attach"); ok {
			if rest == "" {
				q.warning = "Usage: /attach <path>"
				return q, Result{Handled: true}
			}
			resolved, err := composer.ResolveAttachPath(rest, q.root)
			if err != nil {
				q.warning = usererr.Format(usererr.TUI, err)
				return q, Result{Handled: true}
			}
			next, err := q.AttachFile(resolved)
			if err != nil {
				return next, Result{Handled: true}
			}
			next.input.SetValue("")
			return next, Result{Handled: true}
		}
		if rest, ok := cutSlashCommand(val, "/detach"); ok {
			change := q.answers[q.step]
			if len(change.attachments) == 0 {
				q.warning = "No attachments to remove"
				return q, Result{Handled: true}
			}
			if strings.EqualFold(rest, "all") {
				change.attachments = nil
				q = q.with(change)
				q.warning = ""
			} else {
				q = q.RemoveLastAttachment()
			}
			q.input.SetValue("")
			return q, Result{Handled: true}
		}
		q = q.commit()
		switch {
		case q.current().MultiSelect:
			return q, Result{Handled: true}
		case q.answers[q.step].custom == "" && len(q.answers[q.step].attachments) == 0 && q.current().Required:
			return handled(q.edit())
		default:
			return q.advance()
		}
	case "tab":
		return q.commit().move(1)
	case "shift+tab":
		return q.commit().move(-1)
	}
	before := q.input.Value()
	var cmd tea.Cmd
	q.input, cmd = q.input.Update(msg)
	if q.input.Value() != before {
		q.revision++
	}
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
	change.picked, change.custom, change.attachments = []int{row}, "", nil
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
	var attachments map[string][]string
	for i, question := range q.request.Questions {
		values := q.values(i)
		files := slices.Clone(q.answers[i].attachments)
		switch {
		case len(values) == 0 && len(files) == 0 && question.Required:
			next, cmd := q.enter(i)
			next.warning = "An answer is required"
			return handled(next, cmd)
		case len(values) == 0:
		case question.MultiSelect:
			answers[question.ID] = values
		default:
			answers[question.ID] = values[0]
		}
		if len(files) > 0 {
			if attachments == nil {
				attachments = make(map[string][]string)
			}
			attachments[question.ID] = files
		}
	}
	return q, Result{Handled: true, Outcome: Answered{
		ThreadID:              q.request.ThreadID,
		RequestID:             q.request.ID,
		Answers:               answers,
		AnswerAttachmentPaths: attachments,
	}}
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
		if next := min(max(q.reviewCursor+delta, 0), len(q.request.Questions)-1); next != q.reviewCursor {
			q.reviewCursor = next
			q.revision++
		}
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
			given := formatReviewAnswer(q.values(i), q.answers[i].attachments)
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
			keys = []string{"enter", "save", "ctrl+v", "paste image"}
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
		label, description, chosen := customLabel, "", given.custom != "" || len(given.attachments) > 0
		if i < len(question.Options) {
			option := question.Options[i]
			label, description, chosen = ui.Sanitize(option.Label), option.Description, slices.Contains(given.picked, i)
		} else if given.custom != "" {
			label = ui.Sanitize(given.custom)
		} else if len(given.attachments) > 0 {
			label = ui.Sanitize("Attached: " + attachmentSummary(given.attachments))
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
		if i >= len(question.Options) && len(given.attachments) > 0 && (q.editing || given.custom != "") {
			for _, row := range wrapped("Attached: "+attachmentSummary(given.attachments), max(s.inner()-3, 1), muted) {
				blocks[i] = append(blocks[i], "   "+row)
			}
		}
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

func attachmentSummary(paths []string) string {
	names := make([]string, len(paths))
	for i, path := range paths {
		names[i] = filepath.Base(path)
	}
	return strings.Join(names, ", ")
}

func formatReviewAnswer(values, attachments []string) string {
	text := strings.Join(values, ", ")
	switch {
	case text != "" && len(attachments) > 0:
		return text + " [Attached: " + attachmentSummary(attachments) + "]"
	case len(attachments) > 0:
		return "[Attached: " + attachmentSummary(attachments) + "]"
	case text != "":
		return text
	default:
		return "(no answer)"
	}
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
