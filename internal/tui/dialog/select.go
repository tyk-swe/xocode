package dialog

import (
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
)

type Item[I any] struct {
	Category    string
	Title       string
	Description string
	Hint        string
	Suggested   bool
	Current     bool
	Intent      I
}

type Select[I any] struct {
	palette ui.Palette
	title   string
	width   int
	items   []Item[I]
	input   textinput.Model
	rows    []row
	cursor  int
	offset  int
}

type row struct {
	header string
	item   int
}

func (r row) selectable() bool { return r.item >= 0 }

func NewSelect[I any](palette ui.Palette, title string, width int, items []Item[I]) (Select[I], tea.Cmd) {
	input := textinput.New()
	input.Placeholder = "Search"
	input.Prompt = ""
	input.CharLimit = 200
	text := lipgloss.NewStyle().Foreground(palette.Text)
	muted := lipgloss.NewStyle().Foreground(palette.Muted)
	state := textinput.StyleState{Text: text, Placeholder: muted, Prompt: text, Suggestion: muted}
	styles := input.Styles()
	styles.Focused, styles.Blurred = state, state
	styles.Cursor.Color = palette.Text
	input.SetStyles(styles)
	cmd := input.Focus()
	s := Select[I]{palette: palette, title: title, width: width, items: items, input: input}
	s.rows = s.buildRows("")
	s.cursor = s.nextSelectable(-1, 1)
	return s, cmd
}

func (s Select[I]) buildRows(query string) []row {
	if query != "" {
		return s.matchRows(query)
	}
	var rows []row
	group := func(title string, indexes []int) {
		if len(indexes) == 0 {
			return
		}
		if title != "" {
			if len(rows) > 0 {
				rows = append(rows, row{item: -1})
			}
			rows = append(rows, row{header: title, item: -1})
		}
		for _, i := range indexes {
			rows = append(rows, row{item: i})
		}
	}
	group(suggestedCategory, s.indexesWhere(func(item Item[I]) bool { return item.Suggested }))
	var seen []string
	for _, item := range s.items {
		if slices.Contains(seen, item.Category) {
			continue
		}
		seen = append(seen, item.Category)
		group(item.Category, s.indexesWhere(func(other Item[I]) bool { return other.Category == item.Category }))
	}
	return rows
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
	titles := make([]string, len(s.items))
	everything := make([]string, len(s.items))
	for i, item := range s.items {
		titles[i] = item.Title
		everything[i] = strings.Join([]string{item.Title, item.Description, item.Category}, " ")
	}
	var rows []row
	matched := make(map[int]bool, len(s.items))
	for _, matches := range []fuzzy.Matches{fuzzy.Find(query, titles), fuzzy.Find(query, everything)} {
		for _, match := range matches {
			if !matched[match.Index] {
				matched[match.Index] = true
				rows = append(rows, row{item: match.Index})
			}
		}
	}
	return rows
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
	available := screen.Height - headerLines - searchLines - 1
	return max(min(len(s.rows), preferred, available), 1)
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
		if line := msg.Y - area.Min.Y - headerLines - searchLines; msg.Button == tea.MouseLeft && line >= 0 && line < height {
			return s, nil, s.choose(s.visibleFrom(height) + line)
		}
		return s, nil, Result[I]{}
	}
	before := s.input.Value()
	input, cmd := s.input.Update(msg)
	s.input = input
	if query := input.Value(); query != before {
		s.rows = s.buildRows(strings.TrimSpace(query))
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
	area := place(screen, s.width, headerLines+searchLines+height+1)
	width := area.Dx()
	input := s.input
	input.SetWidth(max(width-2*inset-1, 1))

	lines := append(header(s.palette, s.title, width), strings.Repeat(" ", inset)+input.View(), "")
	if len(s.rows) == 0 {
		empty := lipgloss.NewStyle().Foreground(s.palette.Muted).Render("No results found")
		lines = append(lines, strings.Repeat(" ", inset)+empty)
	}
	from := s.visibleFrom(height)
	for i := from; i < min(from+height, len(s.rows)); i++ {
		lines = append(lines, s.renderRow(s.rows[i], i == s.cursor, width))
	}
	return Panel{Content: strings.Join(lines, "\n"), Area: area}
}

func (s Select[I]) renderRow(r row, selected bool, width int) string {
	if !r.selectable() {
		title := ansi.Truncate(r.header, max(width-2*inset, 0), "…")
		return strings.Repeat(" ", inset) + lipgloss.NewStyle().Foreground(s.palette.Muted).Bold(true).Render(title)
	}
	item := s.items[r.item]
	text := lipgloss.NewStyle().Foreground(s.palette.Text)
	muted := lipgloss.NewStyle().Foreground(s.palette.Muted)
	bar := " "
	if selected {
		text = text.Background(s.palette.Selected)
		muted = lipgloss.NewStyle().Foreground(s.palette.Secondary).Background(s.palette.Selected)
		bar = text.Foreground(s.palette.Build).Render("┃")
	}
	marker := " "
	if item.Current {
		marker = "▪"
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
	body := text.Render(marker+" "+title) + muted.Render(description+strings.Repeat(" ", gap)+hint) +
		text.Render(strings.Repeat(" ", inset-1))
	return " " + bar + body
}
