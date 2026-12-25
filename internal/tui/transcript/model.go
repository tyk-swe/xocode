package transcript

import (
	"maps"
	"sort"
	"strings"

	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/markdown"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const jumpLabel = " Jump to latest ↓ "

type Action interface{ action() }

type OpenDiff struct{ Checkpoint domain.CheckpointID }

type OpenMessage struct {
	Turn int
	Text string
}

func (OpenDiff) action()    {}
func (OpenMessage) action() {}

type span struct {
	start, end int
	entry      Entry
	open       bool
	focused    bool
	drawing
}

type Model struct {
	renderer renderer
	viewport viewport.Model
	thread   domain.ThreadID
	entries  []Entry
	cache    map[string]int
	toggled  map[string]bool
	focused  string
	openAll  bool
	spans    []span
	rows     int
	offset   int
	width    int
	sync     syncState
}

func New(palette ui.Palette) Model {
	view := viewport.New()
	view.MouseWheelEnabled = true
	return Model{renderer: renderer{palette: palette, md: markdown.New(palette)}, viewport: view}
}

func (m Model) SetPalette(palette ui.Palette) Model {
	m.renderer = renderer{palette: palette, md: markdown.New(palette)}
	m.cache = nil
	if len(m.entries) == 0 {
		return m
	}
	return m.layout(m.atBottom())
}

func (m Model) SetSize(width, height int) Model {
	width, height = max(width, 1), max(height, 0)
	if width == m.width && height == m.viewport.Height() {
		return m
	}
	stick := m.atBottom()
	resized := width != m.width
	m.width = width
	m.viewport.SetWidth(width)
	m.viewport.SetHeight(height)
	if resized {
		m.cache = nil
		return m.layout(stick)
	}
	if stick {
		return m.Bottom()
	}
	return m.scrollTo(m.offset)
}

func (m Model) Show(thread domain.ThreadID, entries []Entry) Model {
	switched := thread != m.thread
	stick := switched || m.atBottom()
	if switched {
		m.cache, m.toggled, m.focused = nil, nil, ""
	}
	m.thread, m.entries = thread, entries
	m.sync = syncState{}
	return m.layout(stick)
}

func (m Model) UpdateTail(thread domain.ThreadID, replaceLast bool, entry *Entry) (Model, bool) {
	if thread == "" || thread != m.thread || m.cache == nil || len(m.spans) != len(m.entries) {
		return m, false
	}
	if len(m.entries) == 1 && m.entries[0].Key == "empty" {
		return m, false
	}
	if replaceLast && len(m.entries) == 0 {
		return m, false
	}
	if replaceLast && entry == nil {
		if len(m.entries) <= 1 {
			return m, false
		}
		stick := m.atBottom()
		last := len(m.entries) - 1
		oldKey := m.entries[last].Key
		if idx, ok := m.cache[oldKey]; ok && idx == last {
			delete(m.cache, oldKey)
		}
		m.entries = m.entries[:last]
		m.spans = m.spans[:last]
		m.rows = m.spans[last-1].end
		if stick {
			return m.Bottom(), true
		}
		return m.scrollTo(m.offset), true
	}
	if !replaceLast && entry == nil {
		return m, true
	}
	if !replaceLast {
		if _, exists := m.cache[entry.Key]; exists {
			return m, false
		}
		stick := m.atBottom()
		open := m.open(entry.Key)
		focused := m.focused != "" && m.focused == entry.Key
		drawn := m.renderer.draw(entry.Block, m.width, open, focused)
		idx := len(m.entries)
		start := 0
		if idx > 0 {
			before := m.spans[idx-1]
			start = before.end
			if !(compact(before.entry.Block, before.drawing.lines) && compact(entry.Block, drawn.lines)) {
				start++
			}
		}
		m.entries = append(m.entries, *entry)
		m.spans = append(m.spans, span{start: start, end: start + len(drawn.lines), entry: *entry, open: open, focused: focused, drawing: drawn})
		m.cache[entry.Key] = idx
		m.rows = m.spans[idx].end
		if stick {
			return m.Bottom(), true
		}
		return m.scrollTo(m.offset), true
	}

	last := len(m.entries) - 1
	prev := m.spans[last]
	if entry.Key != prev.entry.Key {
		if _, exists := m.cache[entry.Key]; exists {
			return m, false
		}
	}
	open := m.open(entry.Key)
	focused := m.focused != "" && m.focused == entry.Key
	if prev.entry.Key == entry.Key && prev.open == open && prev.focused == focused && blocksEqual(prev.entry.Block, entry.Block) {
		m.entries[last].MessageID = entry.MessageID
		m.spans[last].entry.MessageID = entry.MessageID
		return m, true
	}
	stick := m.atBottom()
	drawn := m.renderer.draw(entry.Block, m.width, open, focused)
	start := 0
	if last > 0 {
		before := m.spans[last-1]
		start = before.end
		if !(compact(before.entry.Block, before.drawing.lines) && compact(entry.Block, drawn.lines)) {
			start++
		}
	}
	if prev.entry.Key != entry.Key {
		if idx, ok := m.cache[prev.entry.Key]; ok && idx == last {
			delete(m.cache, prev.entry.Key)
		}
		m.cache[entry.Key] = last
	}
	m.entries[last] = *entry
	m.spans[last] = span{start: start, end: start + len(drawn.lines), entry: *entry, open: open, focused: focused, drawing: drawn}
	m.rows = m.spans[last].end
	if stick {
		return m.Bottom(), true
	}
	return m.scrollTo(m.offset), true
}

func (m Model) Clear() Model { return m.Show("", nil) }

func (m Model) ToggleAll() Model {
	m.openAll, m.toggled = !m.openAll, nil
	return m.layout(m.atBottom())
}

func (m Model) visibleExpandableKeys() []string {
	ch := m.contentHeight()
	if ch <= 0 || len(m.spans) == 0 {
		return nil
	}
	end := m.offset + ch
	var keys []string
	for _, s := range m.spans[m.firstSpan(m.offset):] {
		if s.start >= end {
			break
		}
		if s.expandable {
			keys = append(keys, s.entry.Key)
		}
	}
	return keys
}

func (m Model) FocusExpandable(delta int) Model {
	keys := m.visibleExpandableKeys()
	if len(keys) == 0 {
		if m.focused == "" {
			return m
		}
		m.focused = ""
		return m.layout(m.atBottom())
	}
	idx := -1
	for i, key := range keys {
		if key == m.focused {
			idx = i
			break
		}
	}
	switch {
	case idx >= 0:
		next := (idx + delta) % len(keys)
		if next < 0 {
			next += len(keys)
		}
		m.focused = keys[next]
	case delta < 0:
		m.focused = keys[len(keys)-1]
	default:
		m.focused = keys[0]
	}
	return m.layout(m.atBottom())
}

func (m Model) ToggleFocused() Model {
	keys := m.visibleExpandableKeys()
	if len(keys) == 0 {
		return m
	}
	target := keys[len(keys)-1]
	for _, key := range keys {
		if key == m.focused {
			target = key
			break
		}
	}
	m.focused = target
	return m.toggleKey(target)
}

func (m Model) toggleKey(key string) Model {
	toggled := maps.Clone(m.toggled)
	if toggled == nil {
		toggled = make(map[string]bool, 1)
	}
	toggled[key] = !m.open(key)
	m.toggled = toggled
	return m.layout(false)
}

func (m Model) open(key string) bool {
	if open, ok := m.toggled[key]; ok {
		return open
	}
	return m.openAll
}

func compact(block Block, lines []string) bool {
	switch block.(type) {
	case Thought, Tool, Explored, Subagent:
		return len(lines) == 1
	default:
		return false
	}
}

func (m Model) layout(stick bool) Model {
	cache := make(map[string]int, len(m.entries))
	spans := make([]span, len(m.entries))
	rows := 0
	previousCompact := false
	for i, entry := range m.entries {
		open := m.open(entry.Key)
		focused := m.focused != "" && m.focused == entry.Key
		var drawn drawing
		if prev, ok := m.cache[entry.Key]; ok && m.spans[prev].open == open && m.spans[prev].focused == focused && blocksEqual(m.spans[prev].entry.Block, entry.Block) {
			drawn = m.spans[prev].drawing
		} else {
			drawn = m.renderer.draw(entry.Block, m.width, open, focused)
		}
		cache[entry.Key] = i
		isCompact := compact(entry.Block, drawn.lines)
		if i > 0 && !(previousCompact && isCompact) {
			rows++
		}
		spans[i] = span{start: rows, end: rows + len(drawn.lines), entry: entry, open: open, focused: focused, drawing: drawn}
		rows += len(drawn.lines)
		previousCompact = isCompact
	}
	m.cache, m.spans, m.rows = cache, spans, rows
	if stick {
		return m.Bottom()
	}
	return m.scrollTo(m.offset)
}

func (m Model) firstSpan(line int) int {
	return sort.Search(len(m.spans), func(i int) bool { return m.spans[i].end > line })
}

func (m Model) Click(row int) (Model, Action) {
	if row == m.viewport.Height()-1 && !m.atBottom() {
		return m.Bottom(), nil
	}
	line := m.offset + row
	i := m.firstSpan(line)
	if i == len(m.spans) || line < m.spans[i].start {
		return m, nil
	}
	target := m.spans[i]
	switch block := target.entry.Block.(type) {
	case User:
		if block.Turn == 0 {
			return m, nil
		}
		return m, OpenMessage{Turn: block.Turn, Text: block.Text}
	case TurnEnd:
		if block.Checkpoint == "" {
			return m, nil
		}
		return m, OpenDiff{Checkpoint: block.Checkpoint}
	}
	if !target.expandable {
		return m, nil
	}
	return m.toggleKey(target.entry.Key), nil
}

func (m Model) Scroll(msg tea.Msg) (Model, tea.Cmd) {
	if wheel, ok := msg.(tea.MouseWheelMsg); ok && !wheel.Mod.Contains(tea.ModShift) {
		switch wheel.Button {
		case tea.MouseWheelDown:
			return m.LineDown(m.viewport.MouseWheelDelta), nil
		case tea.MouseWheelUp:
			return m.LineUp(m.viewport.MouseWheelDelta), nil
		}
	}
	var cmd tea.Cmd
	m.viewport, cmd = m.viewport.Update(msg)
	return m, cmd
}

func (m Model) contentHeight() int {
	height := m.viewport.Height()
	if !m.atBottom() {
		return max(height-1, 0)
	}
	return height
}

func (m Model) scrollTo(offset int) Model {
	height := m.viewport.Height()
	m.offset = max(0, min(offset, m.rows-height))
	visible := m.contentHeight()
	lines := make([]string, min(max(m.rows-m.offset, 0), visible))
	for _, block := range m.spans[m.firstSpan(m.offset):] {
		if block.start >= m.offset+visible {
			break
		}
		start := max(block.start, m.offset)
		copy(lines[start-m.offset:], block.lines[start-block.start:])
	}
	m.viewport.SetContentLines(lines)
	return m
}

func (m Model) atBottom() bool       { return m.offset+m.viewport.Height() >= m.rows }
func (m Model) PageUp() Model        { return m.LineUp(max(m.viewport.Height()-1, 1)) }
func (m Model) PageDown() Model      { return m.LineDown(max(m.viewport.Height()-1, 1)) }
func (m Model) HalfPageUp() Model    { return m.LineUp(m.viewport.Height() / 2) }
func (m Model) HalfPageDown() Model  { return m.LineDown(m.viewport.Height() / 2) }
func (m Model) LineUp(n int) Model   { return m.scrollTo(m.offset - n) }
func (m Model) LineDown(n int) Model { return m.scrollTo(m.offset + n) }
func (m Model) Top() Model           { return m.scrollTo(0) }
func (m Model) Bottom() Model        { return m.scrollTo(m.rows) }

func (m Model) View(frame int) string {
	if m.viewport.Height() == 0 {
		return ""
	}
	view := strings.ReplaceAll(m.viewport.View(), ui.SpinnerSlot, ui.SpinnerFrame(frame))
	if m.atBottom() {
		return view
	}
	rows := strings.Split(view, "\n")
	label := lipgloss.NewStyle().Foreground(m.renderer.palette.Text).Background(m.renderer.palette.Element).Render(ansi.Truncate(jumpLabel, m.width, ""))
	rows[len(rows)-1] = strings.Repeat(" ", max(m.width-ansi.StringWidth(label), 0)/2) + label
	return strings.Join(rows, "\n")
}

func (m Model) Jump(id domain.MessageID) Model {
	for _, s := range m.spans {
		if s.entry.MessageID != nil && *s.entry.MessageID == id {
			return m.scrollTo(s.start)
		}
	}
	return m
}
