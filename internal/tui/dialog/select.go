package dialog

import (
	"image/color"
	"slices"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/sahilm/fuzzy"

	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const (
	suggestedCategory = "Suggested"
	searchLines       = 2
	pageStep          = 10
	actionGap         = 3
)

type Item[I any] struct {
	Key         string
	Category    string
	Title       string
	Description string
	Keywords    string
	Hint        string
	Marker      string
	MarkerColor color.Color
	Suggested   bool
	Current     bool
	Disabled    bool
	SearchOnly  bool
	Intent      I
}

type Action[I any] struct {
	Key     string
	Label   string
	Confirm bool
	Intent  func(selected string) I
}

type Select[I any] struct {
	palette ui.Palette
	title   string
	width   int
	note    string
	base    []Item[I]
	typed   func(query string) []Item[I]
	items   []Item[I]
	actions []Action[I]
	armed   confirmation
	input   textinput.Model
	rows    []row
	cursor  int
	offset  int
}

type confirmation struct{ action, item string }

type row struct {
	header   string
	item     int
	disabled bool
}

func (r row) selectable() bool { return r.item >= 0 && !r.disabled }

func NewSelect[I any](palette ui.Palette, title string, width int, items []Item[I], actions ...Action[I]) (Select[I], tea.Cmd) {
	input := ui.NewInput(palette, "Search")
	cmd := input.Focus()
	s := Select[I]{palette: palette, title: title, width: width, base: items, actions: actions, input: input}.rebuild()
	s.cursor = s.rowWhere(func(item Item[I]) bool { return item.Current })
	if s.cursor < 0 || slices.ContainsFunc(items, func(item Item[I]) bool { return item.Suggested }) {
		s.cursor = s.nextSelectable(-1, 1)
	}
	return s, cmd
}

func (s Select[I]) WithItems(items []Item[I]) Select[I] {
	selected, previous := s.selectedKey(), s.cursor
	s.base = items
	s = s.rebuild()
	if selected != "" {
		if s.cursor = s.rowWhere(func(item Item[I]) bool { return item.Key == selected }); s.cursor >= 0 {
			return s
		}
	}
	if s.cursor = s.nextSelectable(previous-1, 1); s.cursor < 0 {
		s.cursor = s.nextSelectable(len(s.rows), -1)
	}
	return s
}

func (s Select[I]) WithQueryItems(typed func(query string) []Item[I]) Select[I] {
	s.typed = typed
	return s
}

func (s Select[I]) WithNote(note string) Select[I] {
	s.note = note
	return s
}

func (s Select[I]) noteLines(screen Size) []string {
	if s.note == "" {
		return nil
	}
	width := max(place(screen, s.width, 1).Dx()-2*inset, 1)
	text := lipgloss.NewStyle().Foreground(s.palette.Text)
	var lines []string
	for line := range strings.SplitSeq(ansi.Wrap(s.note, width, ""), "\n") {
		lines = append(lines, strings.Repeat(" ", inset)+text.Render(line))
	}
	limit := max(screen.Height/3, 1)
	return append(lines[max(len(lines)-limit, 0):], "")
}

func (s Select[I]) rowWhere(match func(Item[I]) bool) int {
	return slices.IndexFunc(s.rows, func(r row) bool { return r.selectable() && match(s.items[r.item]) })
}

func (s Select[I]) selectedKey() string {
	if s.cursor < 0 || s.cursor >= len(s.rows) || !s.rows[s.cursor].selectable() {
		return ""
	}
	return s.items[s.rows[s.cursor].item].Key
}

func (s Select[I]) rebuild() Select[I] {
	query := strings.TrimSpace(s.input.Value())
	s.items = s.base
	if query == "" {
		s.rows = s.groupedRows()
		return s
	}
	rows := s.matchRows(query)
	if s.typed != nil {
		if extra := s.typed(query); len(extra) > 0 {
			s.items = append(slices.Clip(s.base), extra...)
			indexes := make([]int, len(extra))
			for i := range extra {
				indexes[i] = len(s.base) + i
			}
			rows = s.appendGroup(rows, extra[0].Category, indexes)
		}
	}
	s.rows = rows
	return s
}

func (s Select[I]) groupedRows() []row {
	listed := func(match func(Item[I]) bool) []int {
		return s.indexesWhere(func(item Item[I]) bool { return !item.SearchOnly && match(item) })
	}
	rows := s.appendGroup(nil, suggestedCategory, listed(func(item Item[I]) bool { return item.Suggested }))
	var seen []string
	for _, item := range s.items {
		if slices.Contains(seen, item.Category) {
			continue
		}
		seen = append(seen, item.Category)
		rows = s.appendGroup(rows, item.Category, listed(func(other Item[I]) bool { return other.Category == item.Category }))
	}
	return rows
}

func (s Select[I]) appendGroup(rows []row, title string, indexes []int) []row {
	if len(indexes) == 0 {
		return rows
	}
	if title != "" {
		if len(rows) > 0 {
			rows = append(rows, row{item: -1})
		}
		rows = append(rows, row{header: title, item: -1})
	}
	for _, i := range indexes {
		rows = append(rows, s.itemRow(i))
	}
	return rows
}

func (s Select[I]) itemRow(index int) row {
	return row{item: index, disabled: s.items[index].Disabled}
}

func (s Select[I]) indexesWhere(match func(Item[I]) bool) []int {
	var indexes []int
	for i, item := range s.items {
		if match(item) {
			indexes = append(indexes, i)
		}
	}
	return indexes
}

func (s Select[I]) matchRows(query string) []row {
	words := strings.Fields(strings.ToLower(query))
	titles := make([]string, len(s.items))
	var inTitle, elsewhere []int
	for i, item := range s.items {
		titles[i] = item.Title
		switch {
		case containsAll(item.Title, words):
			inTitle = append(inTitle, i)
		case containsAll(strings.Join([]string{item.Title, item.Description, item.Category, item.Keywords}, " "), words):
			elsewhere = append(elsewhere, i)
		}
	}
	ranked := append(inTitle, elsewhere...)
	for _, match := range fuzzy.Find(query, titles) {
		if !slices.Contains(ranked, match.Index) {
			ranked = append(ranked, match.Index)
		}
	}
	rows := make([]row, len(ranked))
	for position, i := range ranked {
		rows[position] = s.itemRow(i)
	}
	return rows
}

func containsAll(text string, words []string) bool {
	lower := strings.ToLower(text)
	return !slices.ContainsFunc(words, func(word string) bool { return !strings.Contains(lower, word) })
}

func (s Select[I]) nextSelectable(from, step int) int {
	for i := from + step; i >= 0 && i < len(s.rows); i += step {
		if s.rows[i].selectable() {
			return i
		}
	}
	return -1
}

func (s Select[I]) move(step int) Select[I] {
	if next := s.nextSelectable(s.cursor, step); next >= 0 {
		s.cursor = next
		return s
	}
	from := -1
	if step < 0 {
		from = len(s.rows)
	}
	s.cursor = s.nextSelectable(from, step)
	return s
}

func (s Select[I]) page(step int) Select[I] {
	for range pageStep {
		next := s.nextSelectable(s.cursor, step)
		if next < 0 {
			break
		}
		s.cursor = next
	}
	return s
}

func (s Select[I]) listHeight(screen Size) int {
	preferred := max(screen.Height/2-6, 3)
	available := screen.Height - headerLines - len(s.noteLines(screen)) - searchLines - s.footerHeight(screen) - 1
	return max(min(len(s.rows), preferred, available), 1)
}

type footerSlot struct{ line, from, to, action int }

func (s Select[I]) footerSlots(width int) []footerSlot {
	room := max(width-2*inset, 1)
	slots := make([]footerSlot, 0, len(s.actions))
	line, from := 0, 0
	for i, action := range s.actions {
		size := lipgloss.Width(action.Label + " " + action.Key)
		if from > 0 && from+size > room {
			line, from = line+1, 0
		}
		slots = append(slots, footerSlot{line: line, from: from, to: from + size, action: i})
		from += size + actionGap
	}
	return slots
}

func (s Select[I]) footerHeight(screen Size) int {
	slots := s.footerSlots(place(screen, s.width, 1).Dx())
	if len(slots) == 0 {
		return 0
	}
	return slots[len(slots)-1].line + 2
}

func (s Select[I]) footerLines(width int) []string {
	label := lipgloss.NewStyle().Foreground(s.palette.Text).Bold(true)
	key := lipgloss.NewStyle().Foreground(s.palette.Muted)
	var lines []string
	for _, slot := range s.footerSlots(width) {
		action := s.actions[slot.action]
		if slot.line == len(lines) {
			lines = append(lines, strings.Repeat(" ", inset))
		} else {
			lines[slot.line] += strings.Repeat(" ", actionGap)
		}
		lines[slot.line] += label.Render(action.Label) + " " + key.Render(action.Key)
	}
	return lines
}

func (s Select[I]) perform(action Action[I]) (Select[I], Result[I]) {
	selected := s.selectedKey()
	if action.Confirm {
		wanted := confirmation{action: action.Key, item: selected}
		if selected == "" {
			return s, Result[I]{}
		}
		if s.armed != wanted {
			s.armed = wanted
			return s, Result[I]{}
		}
	}
	s.armed = confirmation{}
	return s, Result[I]{Chosen: true, Intent: action.Intent(selected)}
}

func (s Select[I]) visibleFrom(height int) int {
	offset := min(s.offset, max(len(s.rows)-height, 0))
	if s.cursor < 0 {
		return offset
	}
	top := s.cursor
	for top > 0 && !s.rows[top-1].selectable() {
		top--
	}
	if top < offset {
		offset = top
	}
	return max(offset, s.cursor-height+1)
}

func (s Select[I]) Update(msg tea.Msg, screen Size) (Dialog[I], tea.Cmd, Result[I]) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		if i := slices.IndexFunc(s.actions, func(a Action[I]) bool { return a.Key == msg.String() }); i >= 0 {
			next, result := s.perform(s.actions[i])
			return next, nil, result
		}
		s.armed = confirmation{}
		switch msg.String() {
		case "esc", "ctrl+c":
			return s, nil, Result[I]{Close: true}
		case "up", "ctrl+p":
			return s.move(-1).scrolled(screen), nil, Result[I]{}
		case "down", "ctrl+n":
			return s.move(1).scrolled(screen), nil, Result[I]{}
		case "pgup":
			return s.page(-1).scrolled(screen), nil, Result[I]{}
		case "pgdown":
			return s.page(1).scrolled(screen), nil, Result[I]{}
		case "enter":
			return s, nil, s.choose(s.cursor)
		}
	case tea.MouseWheelMsg:
		if step := scrollStep(msg); step != 0 {
			return s.move(step).scrolled(screen), nil, Result[I]{}
		}
		return s, nil, Result[I]{}
	case tea.MouseClickMsg:
		area := s.Panel(screen).Area
		if clickedOutsideOrClose(msg, area) {
			return s, nil, Result[I]{Close: true}
		}
		height := s.listHeight(screen)
		line := msg.Y - area.Min.Y - headerLines - len(s.noteLines(screen)) - searchLines
		if msg.Button != tea.MouseLeft || line < 0 {
			return s, nil, Result[I]{}
		}
		if line < height {
			return s, nil, s.choose(s.visibleFrom(height) + line)
		}
		column := msg.X - area.Min.X - inset
		for _, slot := range s.footerSlots(area.Dx()) {
			if slot.line == line-height-1 && column >= slot.from && column < slot.to {
				next, result := s.perform(s.actions[slot.action])
				return next, nil, result
			}
		}
		return s, nil, Result[I]{}
	}
	before := s.input.Value()
	input, cmd := s.input.Update(msg)
	s.input = input
	if query := input.Value(); query != before {
		s = s.rebuild()
		s.cursor, s.offset = s.nextSelectable(-1, 1), 0
	}
	return s, cmd, Result[I]{}
}

func (s Select[I]) scrolled(screen Size) Select[I] {
	s.offset = s.visibleFrom(s.listHeight(screen))
	return s
}

func (s Select[I]) choose(index int) Result[I] {
	if index < 0 || index >= len(s.rows) || !s.rows[index].selectable() {
		return Result[I]{}
	}
	return Result[I]{Close: true, Chosen: true, Intent: s.items[s.rows[index].item].Intent}
}

func (s Select[I]) Panel(screen Size) Panel {
	height := s.listHeight(screen)
	note := s.noteLines(screen)
	area := place(screen, s.width, headerLines+len(note)+searchLines+height+s.footerHeight(screen)+1)
	width := area.Dx()
	input := s.input
	input.SetWidth(max(width-2*inset-1, 1))

	lines := append(append(header(s.palette, s.title, width), note...), strings.Repeat(" ", inset)+input.View(), "")
	if len(s.rows) == 0 {
		empty := lipgloss.NewStyle().Foreground(s.palette.Muted).Render("No results found")
		lines = append(lines, strings.Repeat(" ", inset)+empty)
	}
	from := s.visibleFrom(height)
	for i := from; i < min(from+height, len(s.rows)); i++ {
		lines = append(lines, s.renderRow(s.rows[i], i == s.cursor, width))
	}
	if footer := s.footerLines(width); len(footer) > 0 {
		lines = append(append(lines, ""), footer...)
	}
	return Panel{Content: strings.Join(lines, "\n"), Area: area}
}

func (s Select[I]) renderRow(r row, selected bool, width int) string {
	if r.item < 0 {
		title := ansi.Truncate(r.header, max(width-2*inset, 0), "…")
		return strings.Repeat(" ", inset) + lipgloss.NewStyle().Foreground(s.palette.Muted).Bold(true).Render(title)
	}
	item := s.items[r.item]
	text := lipgloss.NewStyle().Foreground(s.palette.Text)
	muted := lipgloss.NewStyle().Foreground(s.palette.Muted)
	if item.Disabled {
		text = muted
	}
	bar := " "
	if selected {
		text = text.Background(s.palette.Selected)
		muted = lipgloss.NewStyle().Foreground(s.palette.Secondary).Background(s.palette.Selected)
		bar = text.Foreground(s.palette.Build).Render("┃")
	}
	marker, markerStyle := " ", text
	switch {
	case item.Marker != "":
		marker, markerStyle = item.Marker, text.Foreground(item.MarkerColor)
	case item.Current:
		marker = "▪"
	}
	if selected && s.armed.item == item.Key && s.armed.action != "" {
		item.Title, item.Description, item.Hint = "Press "+s.armed.action+" again to confirm", "", ""
		text = text.Foreground(s.palette.Error)
	}

	room := max(width-2*inset, 0)
	hint := ansi.Truncate(item.Hint, room/2, "…")
	if hint != "" {
		room = max(room-lipgloss.Width(hint)-2, 0)
	}
	title := ansi.Truncate(item.Title, room, "…")
	description := ""
	if left := room - lipgloss.Width(title) - 1; item.Description != "" && left > 1 {
		description = " " + ansi.Truncate(item.Description, left, "…")
	}
	gap := max(width-2*inset-lipgloss.Width(title)-lipgloss.Width(description)-lipgloss.Width(hint), 0)
	body := markerStyle.Render(marker) + text.Render(" "+title) + muted.Render(description+strings.Repeat(" ", gap)+hint) +
		text.Render(strings.Repeat(" ", inset-1))
	return " " + bar + body
}
