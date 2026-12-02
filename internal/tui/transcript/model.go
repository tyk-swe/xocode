package transcript

import (
	"maps"
	"reflect"
	"slices"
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

type cached struct {
	block Block
	width int
	open  bool
	drawing
}

type span struct {
	start, end int
	entry      Entry
	expandable bool
}

type Model struct {
	renderer renderer
	viewport viewport.Model
	thread   domain.ThreadID
	entries  []Entry
	cache    map[string]cached
	toggled  map[string]bool
	openAll  bool
	spans    []span
	width    int
}

func New(palette ui.Palette) Model {
	view := viewport.New()
	view.MouseWheelEnabled = true
	return Model{renderer: renderer{palette: palette, md: markdown.New(palette)}, viewport: view}
}

func (m Model) SetSize(width, height int) Model {
	width, height = max(width, 1), max(height, 0)
	if width == m.width && height == m.viewport.Height() {
		return m
	}
	stick := m.viewport.AtBottom()
	resized := width != m.width
	m.width = width
	m.viewport.SetWidth(width)
	m.viewport.SetHeight(height)
	if resized {
		return m.layout(stick)
	}
	if stick {
		m.viewport.GotoBottom()
	}
	return m
}

func (m Model) Show(thread domain.ThreadID, entries []Entry) Model {
	switched := thread != m.thread
	stick := switched || m.viewport.AtBottom()
	if switched {
		m.cache, m.toggled = nil, nil
	}
	m.thread, m.entries = thread, entries
	return m.layout(stick)
}

func (m Model) Clear() Model { return m.Show("", nil) }

func (m Model) ToggleAll() Model {
	m.openAll, m.toggled = !m.openAll, nil
	return m.layout(m.viewport.AtBottom())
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
	cache := make(map[string]cached, len(m.entries))
	spans := make([]span, 0, len(m.entries))
	var lines []string
	previousCompact := false
	for i, entry := range m.entries {
		open := m.open(entry.Key)
		drawn, ok := m.cache[entry.Key]
		if !ok || drawn.width != m.width || drawn.open != open || !reflect.DeepEqual(drawn.block, entry.Block) {
			drawn = cached{block: entry.Block, width: m.width, open: open, drawing: m.renderer.draw(entry.Block, m.width, open)}
		}
		cache[entry.Key] = drawn
		isCompact := compact(entry.Block, drawn.lines)
		if i > 0 && !(previousCompact && isCompact) {
			lines = append(lines, "")
		}
		spans = append(spans, span{start: len(lines), end: len(lines) + len(drawn.lines), entry: entry, expandable: drawn.expandable})
		lines = append(lines, drawn.lines...)
		previousCompact = isCompact
	}
	offset := m.viewport.YOffset()
	m.cache, m.spans = cache, spans
	m.viewport.SetContentLines(lines)
	if stick {
		m.viewport.GotoBottom()
	} else {
		m.viewport.SetYOffset(offset)
	}
	return m
}

func (m Model) Click(row int) (Model, Action) {
	if row == m.viewport.Height()-1 && !m.viewport.AtBottom() {
		return m.Bottom(), nil
	}
	line := m.viewport.YOffset() + row
	i := slices.IndexFunc(m.spans, func(s span) bool { return line >= s.start && line < s.end })
	if i < 0 {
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
	toggled := maps.Clone(m.toggled)
	if toggled == nil {
		toggled = make(map[string]bool, 1)
	}
	toggled[target.entry.Key] = !m.open(target.entry.Key)
	m.toggled = toggled
	return m.layout(false), nil
}

func (m Model) Scroll(msg tea.Msg) (Model, tea.Cmd) {
	var cmd tea.Cmd
	m.viewport, cmd = m.viewport.Update(msg)
	return m, cmd
}

func (m Model) PageUp() Model {
	m.viewport.PageUp()
	return m
}

func (m Model) PageDown() Model {
	m.viewport.PageDown()
	return m
}

func (m Model) HalfPageUp() Model {
	m.viewport.HalfPageUp()
	return m
}

func (m Model) HalfPageDown() Model {
	m.viewport.HalfPageDown()
	return m
}

func (m Model) LineUp(n int) Model {
	m.viewport.ScrollUp(n)
	return m
}

func (m Model) LineDown(n int) Model {
	m.viewport.ScrollDown(n)
	return m
}

func (m Model) Top() Model {
	m.viewport.GotoTop()
	return m
}

func (m Model) Bottom() Model {
	m.viewport.GotoBottom()
	return m
}

func (m Model) View(frame int) string {
	if m.viewport.Height() == 0 {
		return ""
	}
	view := strings.ReplaceAll(m.viewport.View(), ui.SpinnerSlot, ui.SpinnerFrame(frame))
	if m.viewport.AtBottom() {
		return view
	}
	rows := strings.Split(view, "\n")
	label := lipgloss.NewStyle().Foreground(m.renderer.palette.Text).Background(m.renderer.palette.Element).Render(ansi.Truncate(jumpLabel, m.width, ""))
	rows[len(rows)-1] = strings.Repeat(" ", max(m.width-ansi.StringWidth(label), 0)/2) + label
	return strings.Join(rows, "\n")
}
