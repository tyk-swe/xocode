package dock

import (
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/diffview"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const (
	bodyRows           = 15
	feedbackCharLimit  = 500
	permissionRequired = "△ Permission required"
)

type Permission struct {
	palette  ui.Palette
	request  domain.RuntimeRequest
	item     *domain.TurnItem
	root     string
	selected int
	scroll   int
	full     bool
	editing  bool
	feedback textinput.Model
}

func NewPermission(palette ui.Palette, request domain.RuntimeRequest, item *domain.TurnItem, root string) Permission {
	feedback := ui.NewInput(palette, "Tell the agent what to do instead")
	feedback.CharLimit = feedbackCharLimit
	return Permission{palette: palette, request: request, item: item, root: root, feedback: feedback}
}

func (p Permission) Refresh(request domain.RuntimeRequest, item *domain.TurnItem) Permission {
	chosen := p.options()[p.selected].Decision
	p.request, p.item = request, item
	options := p.options()
	p.selected = max(slices.IndexFunc(options, func(o domain.ApprovalOption) bool { return o.Decision == chosen }), 0)
	return p
}

func (p Permission) Key() string      { return string(p.request.ID) }
func (p Permission) Editing() bool    { return p.editing }
func (p Permission) Fullscreen() bool { return p.full }

func (p Permission) options() []domain.ApprovalOption {
	if len(p.request.Options) > 0 {
		return p.request.Options
	}
	return []domain.ApprovalOption{
		{Decision: domain.ApprovalAccept, Label: "Allow once"},
		{Decision: domain.ApprovalAcceptForSession, Label: "Allow session"},
		{Decision: domain.ApprovalDecline, Label: "Deny"},
		{Decision: domain.ApprovalCancel, Label: "Cancel"},
	}
}

func (p Permission) Update(msg tea.Msg, size Size, armed bool) (Prompt, Result) {
	key, isKey := msg.(tea.KeyPressMsg)
	if p.editing {
		return p.updateFeedback(msg, key.String(), armed)
	}
	if !isKey {
		return p, Result{}
	}
	switch key.String() {
	case "left", "h", "shift+tab":
		p.selected = cycle(p.selected, -1, len(p.options()))
	case "right", "l", "tab":
		p.selected = cycle(p.selected, 1, len(p.options()))
	case "up", "k", "down", "j", "pgup", "pgdown":
		step := map[string]int{"up": -1, "k": -1, "down": 1, "j": 1, "pgup": -bodyRows, "pgdown": bodyRows}[key.String()]
		if p.overflow(size) == 0 {
			return p, Result{}
		}
		return p.Scroll(step, size), Result{Handled: true}
	case "ctrl+f":
		p.full, p.scroll = !p.full, 0
	case "enter":
		if !armed {
			break
		}
		return p.confirm()
	case "esc":
		return p, Result{Handled: true, Outcome: Dismissed{ThreadID: p.request.ThreadID, RequestID: p.request.ID}}
	default:
		return p, Result{}
	}
	return p, Result{Handled: true}
}

func (p Permission) updateFeedback(msg tea.Msg, key string, armed bool) (Prompt, Result) {
	switch key {
	case "esc":
		p.editing = false
		p.feedback.Blur()
		return p, Result{Handled: true}
	case "enter":
		if !armed {
			return p, Result{Handled: true}
		}
		return p, Result{Handled: true, Outcome: p.decided(domain.ApprovalDecline, strings.TrimSpace(p.feedback.Value()))}
	}
	var cmd tea.Cmd
	p.feedback, cmd = p.feedback.Update(msg)
	return p, Result{Handled: true, Cmd: cmd}
}

func (p Permission) confirm() (Prompt, Result) {
	decision := p.options()[p.selected].Decision
	if decision == domain.ApprovalDecline && p.request.ResponseCapability.SupportsFeedback {
		p.editing = true
		cmd := p.feedback.Focus()
		return p, Result{Handled: true, Cmd: cmd}
	}
	return p, Result{Handled: true, Outcome: p.decided(decision, "")}
}

func (p Permission) decided(decision domain.ApprovalDecision, feedback string) Decided {
	return Decided{ThreadID: p.request.ThreadID, RequestID: p.request.ID, Decision: decision, Feedback: feedback}
}

func (p Permission) Click(x, y int, size Size, armed bool) (Prompt, Result) {
	if p.editing {
		return p, Result{Handled: true}
	}
	id, ok := p.layout(size).targetAt(x, y)
	if !ok || !armed {
		return p, Result{Handled: true}
	}
	p.selected = id
	return p.confirm()
}

func (p Permission) Scroll(delta int, size Size) Prompt {
	p.scroll = min(max(p.scroll+delta, 0), p.overflow(size))
	return p
}

func (p Permission) View(size Size) []string { return p.layout(size).rows }

func (p Permission) overflow(size Size) int {
	body := p.body(newSheet(p.palette, p.palette.Warning, size.Width).inner())
	return max(len(body)-p.visibleRows(size), 0)
}

func (p Permission) visibleRows(size Size) int {
	frame := p.head(size.Width)
	frame = p.tail(frame)
	available := max(size.Height-len(frame.rows)-1, 0)
	if p.full {
		return available
	}
	return min(available, bodyRows)
}

func (p Permission) head(width int) sheet {
	s := newSheet(p.palette, p.palette.Warning, width).add("")
	marker := lipgloss.NewStyle().Foreground(p.palette.Warning)
	title := lipgloss.NewStyle().Foreground(p.palette.Text).Bold(true)
	sign, label, _ := strings.Cut(permissionRequired, " ")
	s = s.add(marker.Render(sign) + " " + title.Render(label))
	prompt := p.request.Prompt
	if prompt == "" && p.subject() == "" {
		prompt = describe(p.request.Kind)
	}
	return s.text(p.unshown(prompt), p.palette.Text).text(p.unshown(p.request.Reason), p.palette.Muted)
}

func (p Permission) unshown(text string) string {
	shown := strings.Fields(p.subject())
	missing := func(word string) bool {
		return !slices.Contains(shown, strings.TrimSuffix(word, ":")) && !slices.Contains(shown, word)
	}
	repeated := func(line string) bool {
		return line == "cwd "+strings.TrimSuffix(p.root, "/") || !slices.ContainsFunc(strings.Fields(line), missing)
	}
	lines := strings.Split(ui.RelativeText(p.root, text), "\n")
	return strings.Join(slices.DeleteFunc(lines, repeated), "\n")
}

func (p Permission) subject() string {
	if p.item == nil {
		return ""
	}
	item := *p.item
	if item.Command != "" {
		return "$ " + item.Command
	}
	var lines []string
	if files, err := diffview.ItemFiles(item); err == nil {
		for _, file := range files {
			lines = append(lines, "← "+changeVerb(item)+" "+ui.RelativePath(p.root, file.Path))
		}
	}
	if len(lines) == 0 {
		for _, change := range item.FileChanges {
			lines = append(lines, "← "+change.Operation+" "+ui.RelativePath(p.root, change.Path))
		}
	}
	switch {
	case len(lines) > 0:
		return strings.Join(lines, "\n")
	case item.Type == domain.TurnItemFileRead && item.FileName != "":
		return "→ Read " + ui.RelativePath(p.root, item.FileName)
	case item.ToolName != "":
		return strings.TrimSpace("⚙ " + item.ToolName + " " + compactInput(item.Input))
	default:
		return ""
	}
}

func (p Permission) tail(s sheet) sheet {
	options := p.options()
	if warning := options[p.selected].Warning; warning != "" {
		s = s.text(warning, p.palette.Warning)
	}
	s = s.add("")
	if p.editing {
		field := p.feedback
		field.SetWidth(max(s.inner()-1, 1))
		return s.footer(field.View(), hint(p.palette, "enter", "deny with this note", "esc", "back"))
	}
	labels := make([]string, len(options))
	for i, option := range options {
		labels[i] = option.Label
	}
	toggle := "fullscreen"
	if p.full {
		toggle = "minimize"
	}
	return s.buttons(labels, p.selected, hint(p.palette, "⇆", "select", "enter", "confirm", "ctrl+f", toggle, "esc", "dismiss"))
}

func (p Permission) layout(size Size) sheet {
	s := p.head(size.Width)
	body := p.body(s.inner())
	visible := p.visibleRows(size)
	if len(body) > 0 && visible > 0 {
		offset := min(p.scroll, max(len(body)-visible, 0))
		shown := body[offset:min(offset+visible, len(body))]
		s = s.add("").add(shown...)
		if hidden := len(body) - len(shown); hidden > 0 {
			s = s.text(fmt.Sprintf("↑↓ scroll · %d more lines", hidden), p.palette.Muted)
		}
	}
	if p.full {
		for len(s.rows) < size.Height-len(p.tail(newSheet(p.palette, s.accent, size.Width)).rows) {
			s = s.add("")
		}
	}
	return p.tail(s)
}

func (p Permission) body(width int) []string {
	subject := p.subject()
	if subject == "" {
		return nil
	}
	muted := lipgloss.NewStyle().Foreground(p.palette.Muted)
	text := lipgloss.NewStyle().Foreground(p.palette.Text)
	if p.item.Command == "" {
		if files, err := diffview.ItemFiles(*p.item); err == nil && len(files) > 0 {
			var rows []string
			for i, header := range strings.Split(subject, "\n") {
				rows = append(rows, wrapped(header, width, muted)...)
				lines, _ := diffview.Hunks(p.palette, files[i], width)
				rows = append(rows, lines...)
			}
			return rows
		}
		if strings.HasPrefix(subject, "← ") {
			return wrapped(subject, width, muted)
		}
	}
	return wrapped(subject, width, text)
}

func changeVerb(item domain.TurnItem) string {
	if path.Base(item.ToolName) == "Write" {
		return "Write"
	}
	return "Edit"
}

func compactInput(input any) string {
	if input == nil {
		return ""
	}
	encoded, err := json.Marshal(input)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func describe(kind domain.RequestKind) string {
	switch kind {
	case domain.RequestKindCommand:
		return "Run a command"
	case domain.RequestKindFileRead:
		return "Read files"
	case domain.RequestKindFileChange:
		return "Change files"
	case domain.RequestKindMCPElicitation:
		return "Respond to an MCP server"
	case domain.RequestKindDynamicToolCall:
		return "Use a tool"
	case domain.RequestKindAuthRefresh:
		return "Refresh sign-in"
	default:
		return "Continue"
	}
}
