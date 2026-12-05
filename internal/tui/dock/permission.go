package dock

import (
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/diffview"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const (
	bodyRows           = 15
	leadRows           = 5
	feedbackCharLimit  = 500
	permissionRequired = "△ Permission required"
)

var permissionScrollSteps = map[string]int{
	"up": -1, "k": -1, "down": 1, "j": 1, "pgup": -bodyRows, "pgdown": bodyRows,
}

var defaultApprovalOptions = []domain.ApprovalOption{
	{Decision: domain.ApprovalAccept, Label: "Allow once"},
	{Decision: domain.ApprovalAcceptForSession, Label: "Allow session"},
	{Decision: domain.ApprovalDecline, Label: "Deny"},
	{Decision: domain.ApprovalCancel, Label: "Cancel"},
}

var requestKindDescriptions = map[domain.RequestKind]string{
	domain.RequestKindCommand:         "Run a command",
	domain.RequestKindFileRead:        "Read files",
	domain.RequestKindFileChange:      "Change files",
	domain.RequestKindMCPElicitation:  "Respond to an MCP server",
	domain.RequestKindDynamicToolCall: "Use a tool",
	domain.RequestKindAuthRefresh:     "Refresh sign-in",
}

type permBodyCache struct {
	mu    sync.Mutex
	width int
	rows  []string
}

type Permission struct {
	palette    ui.Palette
	request    domain.RuntimeRequest
	item       *domain.TurnItem
	root       string
	files      []diffview.File
	subject    string
	promptText string
	reasonText string
	bodyCache  *permBodyCache
	selected   int
	scroll     int
	full       bool
	editing    bool
	feedback   textinput.Model
}

func NewPermission(palette ui.Palette, request domain.RuntimeRequest, item *domain.TurnItem, root string) Permission {
	feedback := ui.NewInput(palette, "Tell the agent what to do instead")
	feedback.CharLimit = feedbackCharLimit
	return Permission{palette: palette, request: request, item: item, root: root, feedback: feedback}.prepare()
}

func (p Permission) Refresh(request domain.RuntimeRequest, item *domain.TurnItem) Permission {
	chosen := p.options()[p.selected].Decision
	p.request, p.item = request, item
	p.selected = max(slices.IndexFunc(p.options(), func(o domain.ApprovalOption) bool { return o.Decision == chosen }), 0)
	return p.prepare()
}

func (p Permission) prepare() Permission {
	p.files = nil
	if p.item != nil && p.item.Command == "" {
		if files, err := diffview.ItemFiles(*p.item); err == nil && len(files) > 0 {
			p.files = files
		}
	}
	p.subject = computeSubject(p.item, p.files, p.root)
	prompt := p.request.Prompt
	if prompt == "" && p.subject == "" {
		prompt = describe(p.request.Kind)
	}
	p.promptText = unshownText(p.root, p.subject, prompt)
	p.reasonText = unshownText(p.root, p.subject, p.request.Reason)
	p.bodyCache = &permBodyCache{}
	return p
}

func (p Permission) Key() string      { return string(p.request.ID) }
func (p Permission) Editing() bool    { return p.editing }
func (p Permission) Fullscreen() bool { return p.full }

func (p Permission) options() []domain.ApprovalOption {
	if len(p.request.Options) > 0 {
		return p.request.Options
	}
	return defaultApprovalOptions
}

func (p Permission) Update(msg tea.Msg, size Size, armed bool) (Prompt, Result) {
	key, isKey := msg.(tea.KeyPressMsg)
	if p.editing {
		return p.updateFeedback(msg, key.String(), armed)
	}
	if !isKey {
		return p, Result{}
	}
	switch name := key.String(); name {
	case "left", "h", "shift+tab":
		p.selected = cycle(p.selected, -1, len(p.options()))
	case "right", "l", "tab":
		p.selected = cycle(p.selected, 1, len(p.options()))
	case "up", "k", "down", "j", "pgup", "pgdown":
		if p.overflow(size) == 0 {
			return p, Result{}
		}
		return p.Scroll(permissionScrollSteps[name], size), Result{Handled: true}
	case "ctrl+f":
		p.full, p.scroll = !p.full, 0
	case "enter":
		if armed {
			return p.confirm()
		}
	case "esc":
		if !armed {
			return p, Result{Handled: true}
		}
		return p, Result{Handled: true, Outcome: Dismissed{ThreadID: p.request.ThreadID, RequestID: p.request.ID}}
	default:
		number, err := strconv.Atoi(name)
		if err != nil || number < 1 || number > len(p.options()) {
			return p, Result{}
		}
		p.selected = number - 1
		return p, Result{Handled: true}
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
	return handled(p, cmd)
}

func (p Permission) confirm() (Prompt, Result) {
	decision := p.options()[p.selected].Decision
	if decision == domain.ApprovalDecline && p.request.ResponseCapability.SupportsFeedback {
		p.editing = true
		return handled(p, p.feedback.Focus())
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

func (p Permission) newSheet(width int) sheet {
	return newSheet(p.palette, p.palette.Warning, width)
}

func (p Permission) overflow(size Size) int {
	head := p.head(size.Width)
	details := len(p.details(head.inner()))
	return details - p.visibleRowsFor(size, len(head.rows), len(p.tail(p.newSheet(size.Width)).rows), details)
}

func (p Permission) visibleRowsFor(size Size, headRows, tailRows, detailRows int) int {
	available := size.Height - headRows - tailRows
	if !p.full {
		available = min(available, bodyRows)
	}
	if detailRows <= available {
		return detailRows
	}
	return min(max(available-1, 1), detailRows)
}

func (p Permission) head(width int) sheet {
	s := p.newSheet(width).add("")
	sign, label, _ := strings.Cut(permissionRequired, " ")
	return s.add(ui.Fg(p.palette.Warning).Render(sign) + " " + ui.Fg(p.palette.Text).Bold(true).Render(label))
}

func unshownText(root, subject, text string) string {
	lines := strings.Split(ui.RelativeText(root, text), "\n")
	start, end := shownBlock(root, subject, lines)
	unshown := slices.DeleteFunc(slices.Concat(lines[:start], lines[end:]), func(line string) bool {
		return strings.TrimSpace(line) == "" || line == "cwd "+strings.TrimSuffix(root, "/")
	})
	return strings.Join(unshown, "\n")
}

func shownBlock(root, subject string, lines []string) (int, int) {
	shown := strings.Split(strings.TrimSpace(ui.RelativeText(root, subject)), "\n")
	repeats := func(shownLine, line string) bool {
		return phrase(line) == phrase(shownLine) || phrase(line) == phrase(unmarked(shownLine))
	}
	for start := range len(lines) - len(shown) + 1 {
		if slices.EqualFunc(shown, lines[start:start+len(shown)], repeats) {
			return start, start + len(shown)
		}
	}
	return 0, 0
}

const (
	commandMarker = "$ "
	editMarker    = "← "
	readMarker    = "→ "
	toolMarker    = "⚙ "
)

func unmarked(line string) string {
	for _, marker := range []string{commandMarker, editMarker, readMarker, toolMarker} {
		if rest, ok := strings.CutPrefix(line, marker); ok {
			return rest
		}
	}
	return line
}

func phrase(line string) string {
	words := strings.Fields(line)
	for i, word := range words {
		words[i] = strings.TrimSuffix(word, ":")
	}
	return strings.Join(words, " ")
}

func computeSubject(item *domain.TurnItem, files []diffview.File, root string) string {
	if item == nil {
		return ""
	}
	if item.Command != "" {
		return commandMarker + item.Command
	}
	lines := changeLines(*item, files, root)
	switch {
	case len(lines) > 0:
		return strings.Join(lines, "\n")
	case item.Type == domain.TurnItemFileRead && item.FileName != "":
		return readMarker + "Read " + ui.RelativePath(root, item.FileName)
	case item.ToolName != "":
		return strings.TrimSpace(toolMarker + item.ToolName + " " + compactInput(item.Input))
	default:
		return ""
	}
}

func changeLines(item domain.TurnItem, files []diffview.File, root string) []string {
	if len(files) == 0 {
		lines := make([]string, len(item.FileChanges))
		for i, change := range item.FileChanges {
			lines[i] = changeLine(change, root)
		}
		return lines
	}
	lines := make([]string, len(files))
	for i, file := range files {
		lines[i] = fileLine(item, file, root)
	}
	return lines
}

func fileLine(item domain.TurnItem, file diffview.File, root string) string {
	if i := slices.IndexFunc(item.FileChanges, func(change domain.FileChangeDetail) bool {
		return equalIgnoringLeadingSlash(change.Path, file.Path)
	}); i >= 0 {
		return changeLine(item.FileChanges[i], root)
	}
	if path.Base(item.ToolName) == "Write" {
		return editMarker + "Write " + ui.RelativePath(root, file.Path)
	}
	return editMarker + "Edit " + ui.RelativePath(root, file.Path)
}

func changeLine(change domain.FileChangeDetail, root string) string {
	operation := editMarker + ui.Sanitize(change.Operation) + " "
	if change.OldPath == "" {
		return operation + ui.RelativePath(root, change.Path)
	}
	return operation + ui.RelativePath(root, change.OldPath) + " -> " + ui.RelativePath(root, change.Path)
}

func equalIgnoringLeadingSlash(a, b string) bool {
	return strings.TrimLeft(a, "/") == strings.TrimLeft(b, "/")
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
		labels[i] = fmt.Sprintf("%d. %s", i+1, option.Label)
	}
	toggle := "fullscreen"
	if p.full {
		toggle = "minimize"
	}
	return s.buttons(labels, p.selected, hint(p.palette, "⇆", "select", "enter", "confirm", "ctrl+f", toggle, "esc", "dismiss"))
}

func (p Permission) layout(size Size) sheet {
	s := p.head(size.Width)
	tailRows := len(p.tail(p.newSheet(size.Width)).rows)
	details := p.details(s.inner())
	visible := p.visibleRowsFor(size, len(s.rows), tailRows, len(details))
	offset := min(p.scroll, len(details)-visible)
	s = s.add(details[offset : offset+visible]...)
	if hidden := len(details) - visible; hidden > 0 {
		s = s.add(ui.Fg(p.palette.Muted).Render(fmt.Sprintf("↑↓ scroll · %d more lines", hidden)))
	}
	if p.full {
		for len(s.rows) < size.Height-tailRows {
			s = s.add("")
		}
	}
	return p.tail(s)
}

func (p Permission) details(width int) []string {
	if p.bodyCache != nil {
		p.bodyCache.mu.Lock()
		cachedWidth, cachedRows := p.bodyCache.width, p.bodyCache.rows
		p.bodyCache.mu.Unlock()
		if cachedWidth == width {
			return cachedRows
		}
	}
	rows := p.renderDetails(width)
	if p.bodyCache != nil {
		p.bodyCache.mu.Lock()
		p.bodyCache.width, p.bodyCache.rows = width, rows
		p.bodyCache.mu.Unlock()
	}
	return rows
}

func (p Permission) renderDetails(width int) []string {
	prompt := wrapped(p.promptText, width, ui.Fg(p.palette.Text))
	reason := wrapped(p.reasonText, width, ui.Fg(p.palette.Muted))
	if p.subject == "" {
		return slices.Concat(prompt, reason)
	}
	lead, rest := p.splitLead(prompt)
	return slices.Concat(lead, spacer(lead), p.renderBody(width), spacer(rest), rest, spacer(reason), reason)
}

func (p Permission) splitLead(rows []string) ([]string, []string) {
	if len(rows) <= leadRows {
		return rows, nil
	}
	more := ui.Fg(p.palette.Muted).Render(fmt.Sprintf("… %d more lines below", len(rows)-leadRows+1))
	return slices.Concat(rows[:leadRows-1], []string{more}), rows[leadRows-1:]
}

func spacer(rows []string) []string {
	if len(rows) == 0 {
		return nil
	}
	return []string{""}
}

func (p Permission) renderBody(width int) []string {
	muted, text := ui.Fg(p.palette.Muted), ui.Fg(p.palette.Text)
	if p.item != nil && p.item.Command == "" {
		if len(p.files) > 0 {
			var rows []string
			for i, header := range strings.Split(p.subject, "\n") {
				rows = append(rows, wrapped(header, width, muted)...)
				lines, _ := diffview.Hunks(p.palette, p.files[i], width)
				rows = append(rows, lines...)
			}
			return rows
		}
		if strings.HasPrefix(p.subject, editMarker) {
			return wrapped(p.subject, width, muted)
		}
	}
	return wrapped(p.subject, width, text)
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
	if text, ok := requestKindDescriptions[kind]; ok {
		return text
	}
	return "Continue"
}
