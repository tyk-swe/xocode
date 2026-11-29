package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/tyk-swe/xocode/internal/domain"
)

// SlashCommand describes a parsed user slash command entered in the composer.
type SlashCommand struct {
	Name string
	Args []string
	Raw  string
}

type slashSpec struct {
	name  string
	usage string
	desc  string
}

var slashCatalog = []slashSpec{
	{name: "new", usage: "/new [title]", desc: "Open new thread modal (or create with title)"},
	{name: "mode", usage: "/mode <runtime|interaction>", desc: "Switch runtime mode or plan/default mode"},
	{name: "model", usage: "/model <model-id>", desc: "Switch model on current thread"},
	{name: "provider", usage: "/provider <instance> [model]", desc: "Switch provider (native or handoff)"},
	{name: "fork", usage: "/fork [title]", desc: "Fork active thread from latest stable point"},
	{name: "rollback", usage: "/rollback [checkpoint-id|ordinal]", desc: "Rollback to checkpoint (coordinated)"},
	{name: "diff", usage: "/diff [checkpoint-id|ordinal]", desc: "Open inspector diff for thread or checkpoint"},
	{name: "worktree", usage: "/worktree [branch]", desc: "Open new thread modal with git worktree enabled"},
	{name: "stop", usage: "/stop [reason]", desc: "Interrupt active run or stop thread"},
	{name: "steer", usage: "/steer <instruction>", desc: "Steer the currently running turn"},
	{name: "queue", usage: "/queue <message>", desc: "Explicitly queue a follow-up message"},
	{name: "workflow", usage: "/workflow [resume|list]", desc: "Open Workflows tab or resume workflow"},
	{name: "help", usage: "/help", desc: "Show keyboard shortcuts and slash commands"},
	{name: "quit", usage: "/quit", desc: "Exit xocode"},
}

// ParseSlashCommand parses input starting with '/' into a SlashCommand.
func ParseSlashCommand(input string) (SlashCommand, bool) {
	trimmed := strings.TrimSpace(input)
	if !strings.HasPrefix(trimmed, "/") {
		return SlashCommand{}, false
	}
	body := strings.TrimPrefix(trimmed, "/")
	if body == "" {
		return SlashCommand{Name: "", Raw: trimmed}, true
	}
	fields := strings.Fields(body)
	if len(fields) == 0 {
		return SlashCommand{Name: "", Raw: trimmed}, true
	}
	name := strings.ToLower(fields[0])
	rawArgs := strings.TrimSpace(strings.TrimPrefix(body, fields[0]))
	return SlashCommand{
		Name: name,
		Args: fields[1:],
		Raw:  rawArgs,
	}, true
}

func matchingSlashSpecs(input string) []slashSpec {
	trimmed := strings.TrimSpace(input)
	if !strings.HasPrefix(trimmed, "/") {
		return nil
	}
	prefix := strings.ToLower(strings.TrimPrefix(trimmed, "/"))
	if idx := strings.IndexAny(prefix, " \t\n"); idx >= 0 {
		prefix = prefix[:idx]
	}
	var out []slashSpec
	for _, spec := range slashCatalog {
		if prefix == "" || strings.HasPrefix(spec.name, prefix) {
			out = append(out, spec)
		}
	}
	return out
}

// composerModel manages the multi-line bottom prompt input, slash hints, and active/queued badges.
type composerModel struct {
	theme   Theme
	width   int
	height  int
	focused bool
	input   textarea.Model
}

func newComposerModel(theme Theme) composerModel {
	ta := textarea.New()
	ta.Placeholder = "Message agent or type / for commands (Enter send, Alt+Enter newline)..."
	ta.Prompt = "❯ "
	ta.ShowLineNumbers = false
	ta.CharLimit = 16000
	ta.SetHeight(3)
	ta.FocusedStyle.Prompt = lipgloss.NewStyle().Foreground(theme.Primary).Bold(true)
	ta.BlurredStyle.Prompt = lipgloss.NewStyle().Foreground(theme.TextMuted)
	ta.FocusedStyle.CursorLine = lipgloss.NewStyle()
	ta.BlurredStyle.CursorLine = lipgloss.NewStyle()
	ta.Focus()

	return composerModel{
		theme:   theme,
		focused: true,
		input:   ta,
	}
}

func (c *composerModel) SetSize(width, height int) {
	c.width = max(width, 10)
	c.height = max(height, 4)
	innerW := max(c.width-4, 6)
	c.input.SetWidth(innerW)
	taHeight := max(c.height-3, 1)
	if taHeight > 6 {
		taHeight = 6
	}
	c.input.SetHeight(taHeight)
}

func (c *composerModel) SetFocused(focused bool) tea.Cmd {
	c.focused = focused
	if focused {
		return c.input.Focus()
	}
	c.input.Blur()
	return nil
}

func (c *composerModel) Value() string {
	return c.input.Value()
}

func (c *composerModel) SetValue(v string) {
	c.input.SetValue(v)
}

func (c *composerModel) Reset() {
	c.input.Reset()
}

func (c *composerModel) InsertNewline() {
	c.input.InsertRune('\n')
}

func (c *composerModel) Update(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	c.input, cmd = c.input.Update(msg)
	return cmd
}

// View renders the composer pane including status strip, slash hints, and textarea.
func (c composerModel) View(shell *domain.ThreadShell, caps *domain.ProviderCapabilities) string {
	if c.width <= 4 {
		return ""
	}
	innerW := max(c.width-2, 4)

	var topParts []string
	if shell != nil {
		topParts = append(topParts, c.theme.RenderStatusPill(*shell))
		if shell.QueuedRunCount > 0 {
			topParts = append(topParts, c.theme.PillQueued.Render(fmt.Sprintf("Queued: %d", shell.QueuedRunCount)))
		}
		if shell.RuntimeMode != "" {
			topParts = append(topParts, c.theme.PillBadge.Render(string(shell.RuntimeMode)))
		}
		if shell.InteractionMode == domain.InteractionModePlan {
			topParts = append(topParts, c.theme.PillPlan.Render("plan"))
		}
		if shell.ActiveRunID != nil {
			if caps != nil && caps.Turns.SupportsActiveSteering {
				topParts = append(topParts, c.theme.Subtle.Render("Active run · /steer <msg> or /stop"))
			} else {
				topParts = append(topParts, c.theme.Subtle.Render("Active run · messages queue · /stop to interrupt"))
			}
		}
		if shell.PendingRuntimeRequest != nil {
			topParts = append(topParts, c.theme.PillNeedsApproval.Render("Action required in timeline"))
		}
	} else {
		topParts = append(topParts, c.theme.Subtle.Render("No thread selected · /new or Ctrl+N to create"))
	}

	var rows []string
	rows = append(rows, truncateString(strings.Join(topParts, " "), innerW))

	if matches := matchingSlashSpecs(c.input.Value()); len(matches) > 0 {
		limit := min(len(matches), 4)
		hintParts := make([]string, 0, limit)
		for i := 0; i < limit; i++ {
			hintParts = append(hintParts, c.theme.Bold.Render(matches[i].usage)+" "+c.theme.Subtle.Render(matches[i].desc))
		}
		rows = append(rows, truncateString(strings.Join(hintParts, "  │  "), innerW))
	}

	rows = append(rows, c.input.View())

	borderStyle := c.theme.Pane
	if c.focused {
		borderStyle = c.theme.PaneFocused
	}
	return borderStyle.Width(innerW).Render(strings.Join(rows, "\n"))
}
