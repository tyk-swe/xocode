package dock

import (
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/tyk-swe/xocode/internal/tui/ui"
)

type PlanAction int

const (
	PlanImplement PlanAction = iota
	PlanImplementInWorktree
	PlanRefine
)

var planLabels = []string{"Implement", "Implement in worktree", "Refine"}

type Plan struct {
	palette  ui.Palette
	key      string
	selected int
}

func NewPlan(palette ui.Palette, key string) Plan {
	return Plan{palette: palette, key: key}
}

func (p Plan) Key() string      { return p.key }
func (p Plan) Editing() bool    { return false }
func (p Plan) Fullscreen() bool { return false }

func (p Plan) Update(msg tea.Msg, _ Size, armed bool) (Prompt, Result) {
	if _, pasted := msg.(tea.PasteMsg); pasted {
		return p, Result{Outcome: PlanClosed{Plan: p.key, Typed: true}}
	}
	key, isKey := msg.(tea.KeyPressMsg)
	if !isKey {
		return p, Result{}
	}
	switch key.String() {
	case "left":
		p.selected = cycle(p.selected, -1, len(planLabels))
	case "right", "tab":
		p.selected = cycle(p.selected, 1, len(planLabels))
	case "enter":
		if armed {
			return p.confirm()
		}
	case "esc":
		return p, Result{Handled: true, Outcome: PlanClosed{Plan: p.key}}
	default:
		if key.Text == "" || key.Text == "?" {
			return p, Result{}
		}
		return p, Result{Outcome: PlanClosed{Plan: p.key, Typed: true}}
	}
	return p, Result{Handled: true}
}

func (p Plan) confirm() (Prompt, Result) {
	return p, Result{Handled: true, Outcome: PlanChosen{Plan: p.key, Action: PlanAction(p.selected)}}
}

func (p Plan) Click(x, y int, size Size, armed bool) (Prompt, Result) {
	id, ok := p.layout(size).targetAt(x, y)
	if !ok || !armed {
		return p, Result{Handled: true}
	}
	p.selected = id
	return p.confirm()
}

func (p Plan) Scroll(int, Size) Prompt { return p }

func (p Plan) View(size Size) []string { return p.layout(size).rows }

func (p Plan) layout(size Size) sheet {
	s := newSheet(p.palette, p.palette.Plan, size.Width).add("")
	title := lipgloss.NewStyle().Foreground(p.palette.Text).Bold(true)
	s = s.add(title.Render("Plan ready")).
		text("Implement it now, or type to ask for changes", p.palette.Muted).
		add("")
	return s.buttons(planLabels, p.selected, hint(p.palette, "←→", "select", "enter", "confirm", "esc", "hide"))
}
