package dialog

import (
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/tui/ui"
)

type ConfirmOption[I any] struct {
	Label       string
	Hint        string
	Destructive bool
	Intent      I
}

type Confirm[I any] struct {
	palette ui.Palette
	title   string
	message string
	width   int
	options []ConfirmOption[I]
	cursor  int
	offset  int
}

func NewConfirm[I any](palette ui.Palette, title, message string, width int, options []ConfirmOption[I]) Confirm[I] {
	if width <= 0 {
		width = Medium
	}
	cursor := max(slices.IndexFunc(options, func(opt ConfirmOption[I]) bool {
		return !opt.Destructive
	}), 0)
	return Confirm[I]{
		palette: palette,
		title:   title,
		message: message,
		width:   width,
		options: options,
		cursor:  cursor,
	}
}

func (c Confirm[I]) SetPalette(palette ui.Palette) Dialog[I] {
	c.palette = palette
	return c
}

func (c Confirm[I]) Title() string {
	return c.title
}

func (c Confirm[I]) messageWindow(screen Size) (lines []string, from, height int) {
	if strings.TrimSpace(c.message) == "" {
		return nil, 0, 0
	}
	width := max(place(screen, c.width, 1).Dx()-2*inset, 1)
	lines = strings.Split(ansi.Wrap(c.message, width, ""), "\n")
	height = min(len(lines), max(screen.Height-headerLines-len(c.options)-2, 1))
	return lines, min(c.offset, len(lines)-height), height
}

func (c Confirm[I]) scroll(screen Size, step int, page bool) Confirm[I] {
	lines, from, height := c.messageWindow(screen)
	delta := step
	if page {
		delta *= height
	}
	c.offset = max(0, min(from+delta, len(lines)-height))
	return c
}

func (c Confirm[I]) move(step int) Confirm[I] {
	if len(c.options) == 0 {
		return c
	}
	c.cursor = (c.cursor + step + len(c.options)) % len(c.options)
	return c
}

func (c Confirm[I]) choose(index int) Result[I] {
	if index < 0 || index >= len(c.options) {
		return Result[I]{}
	}
	return Result[I]{Close: true, Transition: TransitionReplace, Chosen: true, Intent: c.options[index].Intent}
}

func (c Confirm[I]) Update(msg tea.Msg, screen Size) (Dialog[I], tea.Cmd, Result[I]) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch msg.String() {
		case "esc":
			return c, nil, Result[I]{Close: true, Transition: TransitionPop}
		case "ctrl+c":
			return c, nil, Result[I]{Close: true, Transition: TransitionCloseAll}
		case "up", "k", "left", "shift+tab", "ctrl+p":
			return c.move(-1), nil, Result[I]{}
		case "down", "j", "right", "tab", "ctrl+n":
			return c.move(1), nil, Result[I]{}
		case "pgup":
			return c.scroll(screen, -1, true), nil, Result[I]{}
		case "pgdown":
			return c.scroll(screen, 1, true), nil, Result[I]{}
		case "enter":
			return c, nil, c.choose(c.cursor)
		}
	case tea.MouseWheelMsg:
		return c.scroll(screen, scrollStep(msg), false), nil, Result[I]{}
	case tea.MouseClickMsg:
		area := c.Panel(screen).Area
		if transition, ok := mouseDismiss(msg, area); ok {
			return c, nil, Result[I]{Close: true, Transition: transition}
		}
		if msg.Button != tea.MouseLeft {
			return c, nil, Result[I]{}
		}
		line := msg.Y - (area.Max.Y - len(c.options) - 1)
		if line >= 0 && line < len(c.options) {
			return c, nil, c.choose(line)
		}
	}
	return c, nil, Result[I]{}
}

func (c Confirm[I]) Panel(screen Size) Panel {
	message, from, height := c.messageWindow(screen)
	area := place(screen, c.width, headerLines+height+min(height, 1)+max(len(c.options), 1)+1)
	width := area.Dx()
	lines := header(c.palette, c.title, width)
	if height > 0 {
		lines[headerLines-1] = scrollHint(c.palette, width, from, height, len(message))
		for _, line := range message[from : from+height] {
			lines = append(lines, strings.Repeat(" ", inset)+ui.Fg(c.palette.Text).Render(line))
		}
		lines = append(lines, "")
	}
	for i, opt := range c.options {
		lines = append(lines, c.renderOption(opt, i == c.cursor, width))
	}
	lines = append(lines, "")
	return Panel{Content: strings.Join(lines, "\n"), Area: area}
}

func (c Confirm[I]) renderOption(opt ConfirmOption[I], selected bool, width int) string {
	text, muted := ui.Fg(c.palette.Text), ui.Fg(c.palette.Muted)
	if opt.Destructive {
		text = ui.Fg(c.palette.Error)
	}
	bar := " "
	if selected {
		text = text.Background(c.palette.Selected).Bold(true)
		muted = ui.Fg(c.palette.Secondary).Background(c.palette.Selected)
		accent := c.palette.Build
		if opt.Destructive {
			accent = c.palette.Error
		}
		bar = text.Foreground(accent).Render("┃")
	}
	room := max(width-2*inset, 0)
	hint := ui.Truncate(opt.Hint, room/2)
	tail := lipgloss.Width(hint)
	if tail > 0 {
		room = max(room-tail-2, 0)
	}
	label := ui.Truncate(opt.Label, room)
	gap := max(width-2*inset-lipgloss.Width(label)-tail, 0)
	body := text.Render("  "+label) + muted.Render(strings.Repeat(" ", gap)+hint) + text.Render(strings.Repeat(" ", inset-1))
	return " " + bar + body
}
