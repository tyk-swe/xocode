package dialog

import (
	"cmp"
	"fmt"
	"image/color"
	"maps"
	"slices"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/sahilm/fuzzy"

	"github.com/tyk-swe/xocode/internal/tui/keymap"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const (
	suggestedCategory = "Suggested"
	searchLines       = 2
	pageStep          = 10
	actionGap         = 2
)

type Item[I any] struct {
	Key           string
	Category      string
	Title         string
	Description   string
	Keywords      string
	Hint          string
	Marker        string
	MarkerColor   color.Color
	Tabs          []string
	Suggested     bool
	Starred       bool
	Current       bool
	Disabled      bool
	SearchOnly    bool
	BrowseOnly    bool
	KeepOpen      bool
	NoMultiSelect bool
	Transition    Transition
	Intent        I
}

type Action[I any] struct {
	Key          string
	Label        string
	Confirm      bool
	Unfiltered   bool
	RequireQuery bool
	Hidden       bool
	Toggle       bool
	Active       bool
	Tabs         []string
	Intent       func(selected string) I
	MultiIntent  func(selected []string) I
}

type Select[I any] struct {
	prioritizeQuery bool
	palette         ui.Palette
	title           string
	width           int
	note            string
	empty           string
	base            []Item[I]
	search          []searchEntry
	typed           func(query string) []Item[I]
	items           []Item[I]
	actions         []Action[I]
	tabs            []Tab
	tab             string
	armed           confirmation
	input           textinput.Model
	rows            []row
	cursor          int
	offset          int
	multiSelect     bool
	multiSelectTabs []string
	selected        map[string]struct{}
	anchor          string
}

type confirmation struct{ action, item string }

type row struct {
	header   string
	item     int
	disabled bool
}

type searchEntry struct {
	index       int
	title       string
	lowerTitle  string
	titlePhrase string
	lowerText   string
}

func (r row) selectable() bool { return r.item >= 0 && !r.disabled }

type SelectConfig[I any] struct {
	Palette         ui.Palette
	Title           string
	Width           int
	Items           []Item[I]
	Tabs            []Tab
	Tab             string
	Note            string
	Empty           string
	Query           func(string) []Item[I]
	Actions         []Action[I]
	MultiSelect     bool
	MultiSelectTabs []string
}

func NewSelect[I any](palette ui.Palette, title string, width int, items []Item[I], actions ...Action[I]) (Select[I], tea.Cmd) {
	return NewSelectWithConfig(SelectConfig[I]{
		Palette: palette,
		Title:   title,
		Width:   width,
		Items:   items,
		Actions: actions,
	})
}

func NewSelectWithConfig[I any](cfg SelectConfig[I]) (Select[I], tea.Cmd) {
	input := ui.NewInput(cfg.Palette, "Search")
	cmd := input.Focus()
	s := Select[I]{
		palette:         cfg.Palette,
		title:           cfg.Title,
		width:           cfg.Width,
		base:            cfg.Items,
		search:          buildSearchIndex(cfg.Items),
		tabs:            cfg.Tabs,
		note:            cfg.Note,
		empty:           cfg.Empty,
		typed:           cfg.Query,
		actions:         cfg.Actions,
		input:           input,
		multiSelect:     cfg.MultiSelect,
		multiSelectTabs: slices.Clone(cfg.MultiSelectTabs),
	}
	s.tab = s.resolveTab(cfg.Tab)
	s = s.rebuild()
	s.cursor = s.rowWhere(func(item Item[I]) bool { return item.Current })
	if s.cursor < 0 || s.rowWhere(func(item Item[I]) bool { return item.Suggested }) >= 0 {
		s.cursor = s.nextSelectable(-1, 1)
	}
	return s, cmd
}

func (s Select[I]) WithPalette(palette ui.Palette) Select[I] {
	s.palette = palette
	s.input = ui.StyleInput(s.input, palette)
	return s
}

func (s Select[I]) SetPalette(palette ui.Palette) Dialog[I] {
	return s.WithPalette(palette)
}

func (s Select[I]) Title() string {
	return s.title
}

func (s Select[I]) WithEmpty(message string) Select[I] {
	s.empty = message
	return s
}

func (s Select[I]) WithItems(items []Item[I]) Select[I] {
	selected, previous := s.selectedKey(), s.cursor
	s.base = items
	s.search = buildSearchIndex(items)
	s = s.pruneSelected()
	s.tab = s.resolveTab("")
	s = s.rebuild()
	if selected != "" {
		if s.cursor = s.rowWhere(func(item Item[I]) bool { return item.Key == selected }); s.cursor >= 0 {
			return s
		}
	}
	if s.cursor = s.nextSelectable(max(previous, 0)-1, 1); s.cursor < 0 {
		s.cursor = s.nextSelectable(len(s.rows), -1)
	}
	return s
}

func (s Select[I]) SelectedCount() int {
	return len(s.selected)
}

func (s Select[I]) SelectedKeys() []string {
	if len(s.selected) == 0 {
		return nil
	}
	keys := make([]string, 0, len(s.selected))
	seen := make(map[string]struct{}, len(s.selected))
	for _, r := range s.rows {
		if !s.rowMultiSelectable(r) {
			continue
		}
		key := s.items[r.item].Key
		if _, ok := s.selected[key]; !ok {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	for _, item := range s.base {
		if !s.itemMultiSelectable(item) {
			continue
		}
		if _, ok := s.selected[item.Key]; !ok {
			continue
		}
		if _, dup := seen[item.Key]; dup {
			continue
		}
		seen[item.Key] = struct{}{}
		keys = append(keys, item.Key)
	}
	return keys
}

func (s Select[I]) ClearSelection() Select[I] {
	s.selected = nil
	s.anchor = ""
	return s
}

func (s Select[I]) multiSelectActive() bool {
	if !s.multiSelect {
		return false
	}
	if len(s.multiSelectTabs) > 0 && s.browsingTabs() && !slices.Contains(s.multiSelectTabs, s.tab) {
		return false
	}
	return true
}

func (s Select[I]) itemMultiSelectable(item Item[I]) bool {
	if !s.multiSelect || item.Disabled || item.NoMultiSelect || item.Key == "" {
		return false
	}
	if len(s.multiSelectTabs) > 0 && len(item.Tabs) > 0 {
		matched := false
		for _, tab := range item.Tabs {
			if slices.Contains(s.multiSelectTabs, tab) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func (s Select[I]) rowMultiSelectable(r row) bool {
	if !r.selectable() || r.item >= len(s.items) {
		return false
	}
	return s.itemMultiSelectable(s.items[r.item])
}

func (s Select[I]) isSelected(key string) bool {
	if key == "" || len(s.selected) == 0 {
		return false
	}
	_, ok := s.selected[key]
	return ok
}

func (s Select[I]) pruneSelected() Select[I] {
	if len(s.selected) == 0 && s.anchor == "" {
		return s
	}
	valid := make(map[string]struct{}, len(s.base))
	for _, item := range s.base {
		if s.itemMultiSelectable(item) {
			valid[item.Key] = struct{}{}
		}
	}
	if len(s.selected) > 0 {
		next := make(map[string]struct{}, len(s.selected))
		for key := range s.selected {
			if _, ok := valid[key]; ok {
				next[key] = struct{}{}
			}
		}
		if len(next) == 0 {
			s.selected = nil
		} else {
			s.selected = next
		}
	}
	if s.anchor != "" {
		if _, ok := valid[s.anchor]; !ok {
			s.anchor = ""
		}
	}
	return s
}

func (s Select[I]) toggleCurrentSelection() Select[I] {
	if !s.multiSelectActive() || s.cursor < 0 || s.cursor >= len(s.rows) || !s.rowMultiSelectable(s.rows[s.cursor]) {
		return s
	}
	key := s.items[s.rows[s.cursor].item].Key
	next := maps.Clone(s.selected)
	if next == nil {
		next = make(map[string]struct{}, 1)
	}
	if _, exists := next[key]; exists {
		delete(next, key)
	} else {
		next[key] = struct{}{}
	}
	if len(next) == 0 {
		s.selected = nil
	} else {
		s.selected = next
	}
	s.anchor = key
	return s
}

func (s Select[I]) selectRangeToCursor() Select[I] {
	if !s.multiSelectActive() || s.cursor < 0 || s.cursor >= len(s.rows) || !s.rowMultiSelectable(s.rows[s.cursor]) {
		return s
	}
	targetKey := s.items[s.rows[s.cursor].item].Key
	anchorRow := -1
	if s.anchor != "" {
		anchorRow = slices.IndexFunc(s.rows, func(r row) bool {
			return s.rowMultiSelectable(r) && s.items[r.item].Key == s.anchor
		})
	}
	if anchorRow < 0 {
		anchorRow = s.cursor
	}
	from, to := min(anchorRow, s.cursor), max(anchorRow, s.cursor)
	next := maps.Clone(s.selected)
	if next == nil {
		next = make(map[string]struct{}, to-from+1)
	}
	for i := from; i <= to; i++ {
		if !s.rowMultiSelectable(s.rows[i]) {
			continue
		}
		next[s.items[s.rows[i].item].Key] = struct{}{}
	}
	s.selected = next
	s.anchor = targetKey
	return s
}

func (s Select[I]) toggleSelectAllVisible() Select[I] {
	if !s.multiSelectActive() {
		return s
	}
	var visible []string
	seen := make(map[string]struct{})
	for _, r := range s.rows {
		if !s.rowMultiSelectable(r) {
			continue
		}
		key := s.items[r.item].Key
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		visible = append(visible, key)
	}
	if len(visible) == 0 {
		return s
	}
	allSelected := true
	for _, key := range visible {
		if !s.isSelected(key) {
			allSelected = false
			break
		}
	}
	next := maps.Clone(s.selected)
	if next == nil {
		next = make(map[string]struct{}, len(visible))
	}
	if allSelected {
		for _, key := range visible {
			delete(next, key)
		}
	} else {
		for _, key := range visible {
			next[key] = struct{}{}
		}
	}
	if len(next) == 0 {
		s.selected = nil
	} else {
		s.selected = next
	}
	return s
}

func (s Select[I]) handleMultiSelectKey(key string) (Select[I], bool) {
	if !s.multiSelectActive() {
		return s, false
	}
	switch key {
	case keymap.DialogSelect:
		return s.toggleCurrentSelection(), true
	case keymap.DialogSelectRange:
		return s.selectRangeToCursor(), true
	case keymap.DialogSelectAll:
		return s.toggleSelectAllVisible(), true
	case keymap.DialogSelectClear:
		if len(s.selected) == 0 {
			return s, true
		}
		return s.ClearSelection(), true
	default:
		return s, false
	}
}

func (s Select[I]) reseat(selected string) Select[I] {
	for _, match := range []func(Item[I]) bool{
		func(item Item[I]) bool { return selected != "" && item.Key == selected },
		func(item Item[I]) bool { return item.Current },
	} {
		if s.cursor = s.rowWhere(match); s.cursor >= 0 {
			return s
		}
	}
	s.cursor = s.nextSelectable(-1, 1)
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

func (s Select[I]) Actions() []Action[I] {
	return slices.Clone(s.actions)
}

func (s Select[I]) WithActions(actions []Action[I]) Select[I] {
	s.actions = actions
	if s.armed.action != "" && !slices.ContainsFunc(actions, func(a Action[I]) bool {
		return a.Key == s.armed.action && s.actionAvailable(a)
	}) {
		s.armed = confirmation{}
	}
	return s
}

func (s Select[I]) noteLines(screen Size) []string {
	if s.note == "" {
		return nil
	}
	width := max(place(screen, s.width, 1).Dx()-2*inset, 1)
	text := ui.Fg(s.palette.Text)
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
			if s.prioritizeQuery {
				rows = append(s.appendGroup(nil, extra[0].Category, indexes), rows...)
			} else {
				rows = s.appendGroup(rows, extra[0].Category, indexes)
			}
		}
	}
	s.rows = rows
	return s
}

func (s Select[I]) groupedRows() []row {
	var suggested []int
	var categories []string
	byCategory := make(map[string][]int)
	for i, item := range s.items {
		if !slices.Contains(categories, item.Category) {
			categories = append(categories, item.Category)
		}
		if item.SearchOnly || !s.inActiveTab(item) {
			continue
		}
		if item.Suggested {
			suggested = append(suggested, i)
			continue
		}
		byCategory[item.Category] = append(byCategory[item.Category], i)
	}
	rows := s.appendGroup(nil, suggestedCategory, suggested)
	for _, cat := range categories {
		rows = s.appendGroup(rows, cat, byCategory[cat])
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
		rows = append(rows, row{item: i, disabled: s.items[i].Disabled})
	}
	return rows
}

func buildSearchIndex[I any](items []Item[I]) []searchEntry {
	index := make([]searchEntry, 0, len(items))
	for i, item := range items {
		if item.BrowseOnly {
			continue
		}
		lowerTitle := strings.ToLower(item.Title)
		index = append(index, searchEntry{
			index:       i,
			title:       item.Title,
			lowerTitle:  lowerTitle,
			titlePhrase: strings.Join(strings.Fields(lowerTitle), " "),
			lowerText:   strings.ToLower(strings.Join([]string{item.Title, item.Description, item.Category, item.Keywords}, " ")),
		})
	}
	return index
}

func (s Select[I]) matchRows(query string) []row {
	words := strings.Fields(strings.ToLower(query))
	phrase := strings.Join(words, " ")
	var exact, inTitle, elsewhere, unmatched []int
	var unmatchedTitles []string
	for _, entry := range s.search {
		switch {
		case entry.titlePhrase == phrase:
			exact = append(exact, entry.index)
		case containsAllLower(entry.lowerTitle, words):
			inTitle = append(inTitle, entry.index)
		case containsAllLower(entry.lowerText, words):
			elsewhere = append(elsewhere, entry.index)
		default:
			unmatched = append(unmatched, entry.index)
			unmatchedTitles = append(unmatchedTitles, entry.title)
		}
	}
	var fuzzyOnly []int
	if len(unmatchedTitles) > 0 {
		matches := fuzzy.Find(query, unmatchedTitles)
		if len(matches) > 0 {
			fuzzyOnly = make([]int, len(matches))
			for j, match := range matches {
				fuzzyOnly[j] = unmatched[match.Index]
			}
		}
	}
	rows := make([]row, 0, len(exact)+len(inTitle)+len(elsewhere)+len(fuzzyOnly))
	rows = s.appendStarredFirst(rows, exact)
	rows = s.appendStarredFirst(rows, inTitle)
	rows = s.appendStarredFirst(rows, elsewhere)
	rows = s.appendStarredFirst(rows, fuzzyOnly)
	return rows
}

func (s Select[I]) appendStarredFirst(rows []row, indexes []int) []row {
	for _, i := range indexes {
		if s.items[i].Starred {
			rows = append(rows, row{item: i, disabled: s.items[i].Disabled})
		}
	}
	for _, i := range indexes {
		if !s.items[i].Starred {
			rows = append(rows, row{item: i, disabled: s.items[i].Disabled})
		}
	}
	return rows
}

func containsAllLower(lower string, words []string) bool {
	for _, word := range words {
		if !strings.Contains(lower, word) {
			return false
		}
	}
	return true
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
	available := screen.Height - headerLines - len(s.noteLines(screen)) - s.tabLines() - searchLines - s.footerHeight(screen) - 1
	return max(min(len(s.rows), preferred, available), 1)
}

func (s Select[I]) actionAvailable(action Action[I]) bool {
	if action.Hidden {
		return false
	}
	if action.Unfiltered && s.input.Value() != "" {
		return false
	}
	if action.RequireQuery && s.Query() == "" {
		return false
	}
	if len(action.Tabs) > 0 && s.browsingTabs() && !slices.Contains(action.Tabs, s.tab) {
		return false
	}
	return true
}

func displayActionKey(key string) string {
	switch key {
	case "shift+up":
		return "⇧↑"
	case "shift+down":
		return "⇧↓"
	default:
		return key
	}
}

func actionWidth[I any](action Action[I]) int {
	key := displayActionKey(action.Key)
	if action.Toggle {
		state := "OFF"
		if action.Active {
			state = "ON"
		}
		return lipgloss.Width(action.Label + ":" + state + " " + key)
	}
	if action.Label == "" {
		return lipgloss.Width(key)
	}
	return lipgloss.Width(action.Label + " " + key)
}

func (s Select[I]) footerActions() []Action[I] {
	if !s.multiSelectActive() {
		return s.actions
	}
	out := make([]Action[I], 0, len(s.actions)+4)
	out = append(out, s.actions...)
	out = append(out,
		Action[I]{Key: keymap.DialogSelect, Label: "select"},
		Action[I]{Key: keymap.DialogSelectRange, Label: "range"},
		Action[I]{Key: keymap.DialogSelectAll, Label: "all"},
	)
	if len(s.selected) > 0 {
		out = append(out, Action[I]{Key: keymap.DialogSelectClear, Label: "clear"})
	}
	return out
}

func (s Select[I]) footerSlots(width int) []footerSlot {
	return actionFooterSlots(s.footerActions(), width, s.actionAvailable)
}

func (s Select[I]) footerHeight(screen Size) int {
	return actionFooterHeight(s.footerActions(), place(screen, s.width, 1).Dx(), s.actionAvailable)
}

func (s Select[I]) footerLines(width int) []string {
	return actionFooterLines(s.palette, s.footerActions(), width, s.actionAvailable)
}

func (s Select[I]) perform(action Action[I]) (Select[I], Result[I]) {
	if !s.actionAvailable(action) {
		return s, Result[I]{}
	}
	if action.MultiIntent != nil && s.multiSelectActive() && len(s.selected) > 0 {
		s.armed = confirmation{}
		return s, Result[I]{Chosen: true, Intent: action.MultiIntent(s.SelectedKeys())}
	}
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
	return max(min(offset, top), s.cursor-height+1)
}

func (s Select[I]) Update(msg tea.Msg, screen Size) (Dialog[I], tea.Cmd, Result[I]) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		if keymap.IsReservedReadlineKey(msg.String()) {
			s.armed = confirmation{}
			break
		}
		if i := slices.IndexFunc(s.actions, func(a Action[I]) bool { return a.Key == msg.String() && s.actionAvailable(a) }); i >= 0 {
			next, result := s.perform(s.actions[i])
			return next, nil, result
		}
		if next, handled := s.handleMultiSelectKey(msg.String()); handled {
			next.armed = confirmation{}
			return next, nil, Result[I]{}
		}
		s.armed = confirmation{}
		switch msg.String() {
		case "esc":
			if s.multiSelectActive() && len(s.selected) > 0 {
				return s.ClearSelection(), nil, Result[I]{}
			}
			return s, nil, Result[I]{Close: true, Transition: TransitionPop}
		case "ctrl+c":
			return s, nil, Result[I]{Close: true, Transition: TransitionCloseAll}
		case "up", "ctrl+p":
			return s.move(-1).scrolled(screen), nil, Result[I]{}
		case "down", "ctrl+n":
			return s.move(1).scrolled(screen), nil, Result[I]{}
		case "pgup":
			return s.page(-1).scrolled(screen), nil, Result[I]{}
		case "pgdown":
			return s.page(1).scrolled(screen), nil, Result[I]{}
		case "tab":
			if s.browsingTabs() {
				return s.cycleTab(1).scrolled(screen), nil, Result[I]{}
			}
		case "shift+tab":
			if s.browsingTabs() {
				return s.cycleTab(-1).scrolled(screen), nil, Result[I]{}
			}
		case "enter":
			return s, nil, s.choose(s.cursor)
		}
	case tea.MouseWheelMsg:
		s.armed = confirmation{}
		if step := scrollStep(msg); step != 0 {
			return s.move(step).scrolled(screen), nil, Result[I]{}
		}
		return s, nil, Result[I]{}
	case tea.MouseClickMsg:
		area := s.Panel(screen).Area
		if transition, ok := mouseDismiss(msg, area); ok {
			return s, nil, Result[I]{Close: true, Transition: transition}
		}
		height := s.listHeight(screen)
		tabLine := msg.Y - area.Min.Y - headerLines - len(s.noteLines(screen))
		if key, ok := s.tabAt(msg.X-area.Min.X-inset, area.Dx()); msg.Button == tea.MouseLeft && s.browsingTabs() && tabLine == 0 && ok {
			return s.selectTab(key).scrolled(screen), nil, Result[I]{}
		}
		line := tabLine - s.tabLines() - searchLines
		if msg.Button != tea.MouseLeft || line < 0 {
			return s, nil, Result[I]{}
		}
		if line < height {
			return s, nil, s.choose(s.visibleFrom(height) + line)
		}
		column := msg.X - area.Min.X - inset
		actions := s.footerActions()
		for _, slot := range s.footerSlots(area.Dx()) {
			if slot.line == line-height-1 && column >= slot.from && column < slot.to {
				if slot.action < len(s.actions) {
					next, result := s.perform(s.actions[slot.action])
					return next, nil, result
				}
				if next, handled := s.handleMultiSelectKey(actions[slot.action].Key); handled {
					return next, nil, Result[I]{}
				}
			}
		}
		return s, nil, Result[I]{}
	}
	before := s.input.Value()
	input, cmd := s.input.Update(msg)
	s.input = input
	if input.Value() != before {
		s.armed = confirmation{}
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
	item := s.items[s.rows[index].item]
	transition := item.Transition
	if transition == TransitionKeep && !item.KeepOpen {
		transition = TransitionPop
	}
	return Result[I]{Close: transition != TransitionKeep, Transition: transition, Chosen: true, Intent: item.Intent}
}

func (s Select[I]) Panel(screen Size) Panel {
	height := s.listHeight(screen)
	note := s.noteLines(screen)
	area := place(screen, s.width, headerLines+len(note)+s.tabLines()+searchLines+height+s.footerHeight(screen)+1)
	width := area.Dx()
	input := s.input
	input.SetWidth(max(width-2*inset-1, 1))

	title := s.title
	if s.multiSelectActive() && len(s.selected) > 0 {
		title = fmt.Sprintf("%s (%d selected)", s.title, len(s.selected))
	}
	lines := append(header(s.palette, title, width), note...)
	if s.browsingTabs() {
		lines = append(lines, s.tabRow(width))
	}
	lines = append(lines, strings.Repeat(" ", inset)+input.View(), "")
	if len(s.rows) == 0 {
		message := "No results found"
		if s.Query() == "" {
			message = cmp.Or(s.empty, "Nothing to show")
		}
		lines = append(lines, strings.Repeat(" ", inset)+ui.Fg(s.palette.Muted).Render(message))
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
		return strings.Repeat(" ", inset) + ui.Fg(s.palette.Muted).Bold(true).Render(ui.Truncate(r.header, width-2*inset))
	}
	item := s.items[r.item]
	text, muted := ui.Fg(s.palette.Text), ui.Fg(s.palette.Muted)
	if item.Disabled {
		text = muted
	}
	bar := " "
	if selected {
		text = text.Background(s.palette.Selected)
		muted = ui.Fg(s.palette.Secondary).Background(s.palette.Selected)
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
		item.Title, item.Description, item.Hint = s.armed.action+" again · "+item.Title, "", ""
		text = text.Foreground(s.palette.Error)
	}

	selectPrefix := ""
	selectPrefixWidth := 0
	if s.multiSelectActive() && len(s.selected) > 0 {
		selectPrefixWidth = 4
		switch {
		case !s.rowMultiSelectable(r):
			selectPrefix = text.Render("    ")
		case s.isSelected(item.Key):
			selectPrefix = text.Foreground(s.palette.Build).Bold(true).Render("[✓] ")
		default:
			selectPrefix = muted.Render("[ ] ")
		}
	}

	room := max(width-2*inset-selectPrefixWidth, 0)
	hint := ui.Truncate(item.Hint, room/2)
	star := ""
	if item.Starred {
		star = "★"
		if hint != "" {
			hint = " " + hint
		}
	}
	tail := lipgloss.Width(star + hint)
	if tail > 0 {
		room = max(room-tail-2, 0)
	}
	title := ui.Truncate(item.Title, room)
	description := ""
	if left := room - lipgloss.Width(title) - 1; item.Description != "" && left > 1 {
		description = " " + ui.Truncate(item.Description, left)
	}
	gap := max(width-2*inset-selectPrefixWidth-lipgloss.Width(title)-lipgloss.Width(description)-tail, 0)
	body := markerStyle.Render(marker) + text.Render(" ") + selectPrefix + text.Render(title) + muted.Render(description+strings.Repeat(" ", gap)) +
		muted.Foreground(s.palette.Warning).Render(star) + muted.Render(hint) + text.Render(strings.Repeat(" ", inset-1))
	return " " + bar + body
}

func (s Select[I]) Query() string { return strings.TrimSpace(s.input.Value()) }
func (s Select[I]) WithQuery(q string) Select[I] {
	s.prioritizeQuery = true
	s.input.SetValue(q)
	s.input.CursorEnd()
	return s.rebuild().reseat("")
}
