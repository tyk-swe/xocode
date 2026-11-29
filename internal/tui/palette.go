package tui

import (
	"fmt"
	"sort"
	"strings"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type paletteItemKind string

const (
	paletteKindThread     paletteItemKind = "thread"
	paletteKindAction     paletteItemKind = "action"
	paletteKindProvider   paletteItemKind = "provider"
	paletteKindModel      paletteItemKind = "model"
	paletteKindCheckpoint paletteItemKind = "checkpoint"
)

// paletteItem represents one selectable command or navigation jump in the Ctrl+K palette.
type paletteItem struct {
	Kind         paletteItemKind
	Title        string
	Subtitle     string
	ActionID     string
	ThreadID     domain.ThreadID
	ProviderID   domain.ProviderInstanceID
	ModelID      string
	CheckpointID domain.CheckpointID
}

// paletteModel provides fuzzy jump across threads, actions, providers/models, and checkpoints.
type paletteModel struct {
	theme    Theme
	input    textinput.Model
	all      []paletteItem
	filtered []paletteItem
	cursor   int
}

func newPaletteModel(theme Theme) paletteModel {
	ti := textinput.New()
	ti.Placeholder = "Jump to thread, action, provider, model, or checkpoint..."
	ti.Prompt = "⌘ "
	ti.CharLimit = 100
	return paletteModel{
		theme: theme,
		input: ti,
	}
}

func (p *paletteModel) Open(
	threads []domain.ThreadShell,
	providers []provider.ProbeResult,
	active *domain.ThreadProjection,
) tea.Cmd {
	items := make([]paletteItem, 0, len(threads)+24)

	// Built-in actions
	actions := []paletteItem{
		{Kind: paletteKindAction, Title: "New Thread", Subtitle: "Create a new thread (Ctrl+N)", ActionID: "new_thread"},
		{Kind: paletteKindAction, Title: "New Thread in Worktree", Subtitle: "Create thread with isolated git worktree", ActionID: "new_worktree_thread"},
		{Kind: paletteKindAction, Title: "Toggle Sidebar", Subtitle: "Show or hide threads sidebar (Ctrl+B)", ActionID: "toggle_sidebar"},
		{Kind: paletteKindAction, Title: "Toggle Inspector", Subtitle: "Show or hide inspector drawer (Ctrl+I)", ActionID: "toggle_inspector"},
		{Kind: paletteKindAction, Title: "View Thread Diff", Subtitle: "Open full thread git diff in inspector", ActionID: "diff_thread"},
		{Kind: paletteKindAction, Title: "Fork Active Thread", Subtitle: "Fork from latest stable point", ActionID: "fork_thread"},
		{Kind: paletteKindAction, Title: "Interrupt / Stop Active Run", Subtitle: "Stop currently running turn", ActionID: "stop_run"},
		{Kind: paletteKindAction, Title: "Toggle Tool Output Cards", Subtitle: "Expand or collapse tool cards (Ctrl+E)", ActionID: "toggle_tools"},
		{Kind: paletteKindAction, Title: "Switch Interaction Mode: Plan", Subtitle: "Switch active thread to plan mode", ActionID: "mode_plan"},
		{Kind: paletteKindAction, Title: "Switch Interaction Mode: Default", Subtitle: "Switch active thread to default mode", ActionID: "mode_default"},
		{Kind: paletteKindAction, Title: "Open Workflows Tab", Subtitle: "Inspect workflow runs & open asks", ActionID: "tab_workflows"},
		{Kind: paletteKindAction, Title: "Open Thread Info Tab", Subtitle: "Inspect capabilities & token usage", ActionID: "tab_info"},
		{Kind: paletteKindAction, Title: "Open Subagents Tab", Subtitle: "Inspect nested subagents", ActionID: "tab_subagents"},
		{Kind: paletteKindAction, Title: "Refresh State", Subtitle: "Reload projects, threads, and workflows", ActionID: "refresh"},
		{Kind: paletteKindAction, Title: "Help & Shortcuts", Subtitle: "Show keybindings and slash commands", ActionID: "help"},
		{Kind: paletteKindAction, Title: "Quit xocode", Subtitle: "Exit application", ActionID: "quit"},
	}
	items = append(items, actions...)

	// Threads
	for _, th := range threads {
		if !domain.IsListedThreadLineage(th.Lineage) {
			continue
		}
		title := th.Title
		if title == "" {
			title = string(th.ID)
		}
		sub := fmt.Sprintf("%s · %s", th.ProviderInstanceID, th.Status)
		if th.Branch != "" {
			sub += " · ⎇ " + th.Branch
		}
		items = append(items, paletteItem{
			Kind:     paletteKindThread,
			Title:    title,
			Subtitle: sub,
			ThreadID: th.ID,
		})
	}

	// Providers & models
	for _, prov := range providers {
		items = append(items, paletteItem{
			Kind:       paletteKindProvider,
			Title:      fmt.Sprintf("Switch Provider: %s", prov.InstanceID),
			Subtitle:   prov.DisplayName,
			ProviderID: prov.InstanceID,
			ModelID:    prov.DefaultModel,
		})
		for _, mod := range prov.Models {
			items = append(items, paletteItem{
				Kind:       paletteKindModel,
				Title:      fmt.Sprintf("Model: %s", mod.ID),
				Subtitle:   fmt.Sprintf("%s · %s", prov.InstanceID, mod.DisplayName),
				ProviderID: prov.InstanceID,
				ModelID:    mod.ID,
			})
		}
	}

	// Active thread checkpoints
	if active != nil {
		for _, cp := range active.Checkpoints {
			sha := cp.CommitSHA
			if len(sha) > 7 {
				sha = sha[:7]
			}
			items = append(items, paletteItem{
				Kind:         paletteKindCheckpoint,
				Title:        fmt.Sprintf("Checkpoint #%d (%s)", cp.OrdinalWithinScope, sha),
				Subtitle:     string(cp.Ref),
				CheckpointID: cp.ID,
			})
		}
	}

	p.all = items
	p.input.SetValue("")
	p.cursor = 0
	p.refilter()
	return p.input.Focus()
}

func (p *paletteModel) refilter() {
	query := strings.TrimSpace(p.input.Value())
	if query == "" {
		p.filtered = append([]paletteItem(nil), p.all...)
		p.cursor = 0
		return
	}

	type scored struct {
		item  paletteItem
		score int
		idx   int
	}
	var matches []scored
	for i, item := range p.all {
		target := string(item.Kind) + " " + item.Title + " " + item.Subtitle
		if s, ok := fuzzyScore(query, target); ok {
			matches = append(matches, scored{item: item, score: s, idx: i})
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		return matches[i].idx < matches[j].idx
	})
	p.filtered = make([]paletteItem, len(matches))
	for i, m := range matches {
		p.filtered[i] = m.item
	}
	if p.cursor >= len(p.filtered) {
		p.cursor = max(len(p.filtered)-1, 0)
	}
}

func (p *paletteModel) Update(msg tea.KeyMsg) (chosen *paletteItem, closed bool, cmd tea.Cmd) {
	switch msg.String() {
	case "esc":
		p.input.Blur()
		return nil, true, nil
	case "up", "ctrl+p":
		if p.cursor > 0 {
			p.cursor--
		}
		return nil, false, nil
	case "down", "ctrl+n":
		if p.cursor < len(p.filtered)-1 {
			p.cursor++
		}
		return nil, false, nil
	case "enter":
		if len(p.filtered) > 0 {
			item := p.filtered[clampInt(p.cursor, 0, len(p.filtered)-1)]
			p.input.Blur()
			return &item, true, nil
		}
		return nil, false, nil
	default:
		p.input, cmd = p.input.Update(msg)
		p.refilter()
		return nil, false, cmd
	}
}

func (p paletteModel) View(maxWidth, maxHeight int) string {
	boxW := min(max(maxWidth-6, 40), 74)
	innerW := max(boxW-6, 26)
	p.input.Width = innerW - 4

	maxRows := min(max(maxHeight-10, 4), 12)

	lines := []string{
		p.theme.ModalTitle.Render("COMMAND PALETTE"),
		p.input.View(),
		p.theme.Subtle.Render(strings.Repeat("─", innerW)),
	}

	if len(p.filtered) == 0 {
		lines = append(lines, p.theme.Muted.Render("No matching commands or threads."))
	} else {
		start := 0
		if p.cursor >= maxRows {
			start = p.cursor - maxRows + 1
		}
		end := min(start+maxRows, len(p.filtered))
		for i := start; i < end; i++ {
			item := p.filtered[i]
			tag := fmt.Sprintf("[%-6s]", shortPaletteKind(item.Kind))
			rowText := fmt.Sprintf("%s %s", tag, item.Title)
			if item.Subtitle != "" {
				rowText += "  " + item.Subtitle
			}
			rowText = truncateString(rowText, innerW)
			if i == p.cursor {
				lines = append(lines, p.theme.PaletteSelected.Width(innerW).Render(rowText))
			} else {
				lines = append(lines, p.theme.PaletteItem.Width(innerW).Render(rowText))
			}
		}
	}

	lines = append(lines, "", p.theme.Subtle.Render("↑/↓ select · Enter run · Esc close"))
	return p.theme.ModalBox.Width(boxW).Render(strings.Join(lines, "\n"))
}

func shortPaletteKind(k paletteItemKind) string {
	switch k {
	case paletteKindThread:
		return "thread"
	case paletteKindAction:
		return "action"
	case paletteKindProvider:
		return "prov"
	case paletteKindModel:
		return "model"
	case paletteKindCheckpoint:
		return "chkpt"
	default:
		return string(k)
	}
}

// fuzzyScore computes a deterministic subsequence match score (higher is better).
func fuzzyScore(query, target string) (int, bool) {
	q := []rune(strings.ToLower(query))
	t := []rune(strings.ToLower(target))
	if len(q) == 0 {
		return 0, true
	}
	if strings.Contains(string(t), string(q)) {
		// Exact contiguous substring gets a strong boost.
		idx := strings.Index(string(t), string(q))
		return 1000 - idx, true
	}
	qi := 0
	score := 0
	prevMatch := -2
	for ti, r := range t {
		if r == q[qi] {
			score += 10
			if ti == prevMatch+1 {
				score += 15 // consecutive bonus
			}
			if ti == 0 || t[ti-1] == ' ' || t[ti-1] == '/' || t[ti-1] == '-' || t[ti-1] == '_' {
				score += 8 // word boundary bonus
			}
			prevMatch = ti
			qi++
			if qi == len(q) {
				return score, true
			}
		}
	}
	return 0, false
}
