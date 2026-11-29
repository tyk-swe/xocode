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
	items := make([]paletteItem, 0, len(threads)+32)

	actions := []paletteItem{
		{Kind: paletteKindAction, Title: "New Draft Thread", Subtitle: "Start typing immediately (Ctrl+N)", ActionID: "new_draft_thread"},
		{Kind: paletteKindAction, Title: "New Thread Modal", Subtitle: "Configure project, branch, base ref (Ctrl+Shift+N)", ActionID: "new_thread"},
		{Kind: paletteKindAction, Title: "New Thread in Worktree", Subtitle: "Create thread with isolated git worktree", ActionID: "new_worktree_thread"},
		{Kind: paletteKindAction, Title: "Model & Provider Picker", Subtitle: "Switch provider, model, reasoning, speed, permissions (Ctrl+O / Alt+M)", ActionID: "open_model_picker"},
		{Kind: paletteKindAction, Title: "Toggle Plan Mode", Subtitle: "Switch between Default and Plan mode (Shift+Tab)", ActionID: "toggle_plan_mode"},
		{Kind: paletteKindAction, Title: "Toggle Diff Panel", Subtitle: "Show or hide right Diff/Inspector panel (Ctrl+D)", ActionID: "toggle_inspector"},
		{Kind: paletteKindAction, Title: "Maximize / Restore Diff Panel", Subtitle: "Toggle full-width Diff view (z)", ActionID: "toggle_diff_maximize"},
		{Kind: paletteKindAction, Title: "Toggle Sidebar", Subtitle: "Show or hide left sidebar (Ctrl+B)", ActionID: "toggle_sidebar"},
		{Kind: paletteKindAction, Title: "Toggle Sidebar Grouping (Inbox / Projects)", Subtitle: "Switch between Inbox sections and Project tree (g)", ActionID: "toggle_sidebar_grouping"},
		{Kind: paletteKindAction, Title: "Pin / Unpin Active Thread", Subtitle: "Pin or unpin thread in sidebar", ActionID: "toggle_pin_thread"},
		{Kind: paletteKindAction, Title: "Settle / Reactivate Active Thread", Subtitle: "Move thread to or from Settled shelf", ActionID: "toggle_settle_thread"},
		{Kind: paletteKindAction, Title: "Rename Active Thread", Subtitle: "Edit thread title", ActionID: "rename_thread"},
		{Kind: paletteKindAction, Title: "View Thread Diff", Subtitle: "Open full thread git diff in Diff panel", ActionID: "diff_thread"},
		{Kind: paletteKindAction, Title: "Fork Active Thread", Subtitle: "Fork from latest stable point", ActionID: "fork_thread"},
		{Kind: paletteKindAction, Title: "Interrupt / Stop Active Run", Subtitle: "Stop currently running turn", ActionID: "stop_run"},
		{Kind: paletteKindAction, Title: "Toggle Work Groups & Tool Output", Subtitle: "Expand or collapse work groups (Ctrl+E)", ActionID: "toggle_tools"},
		{Kind: paletteKindAction, Title: "Switch Interaction Mode: Plan", Subtitle: "Switch active thread to plan mode", ActionID: "mode_plan"},
		{Kind: paletteKindAction, Title: "Switch Interaction Mode: Default", Subtitle: "Switch active thread to default mode", ActionID: "mode_default"},
		{Kind: paletteKindAction, Title: "Open Thread Details Tab", Subtitle: "Inspect git status, usage, and capabilities", ActionID: "tab_info"},
		{Kind: paletteKindAction, Title: "Open Subagents Tab", Subtitle: "Inspect nested subagents", ActionID: "tab_subagents"},
		{Kind: paletteKindAction, Title: "Open Workflows Tab", Subtitle: "Inspect workflow runs & open asks", ActionID: "tab_workflows"},
		{Kind: paletteKindAction, Title: "Refresh Live Provider Models", Subtitle: "Re-discover live models from installed CLIs", ActionID: "refresh_models"},
		{Kind: paletteKindAction, Title: "Refresh State", Subtitle: "Reload projects, threads, and workflows", ActionID: "refresh"},
		{Kind: paletteKindAction, Title: "Help & Shortcuts", Subtitle: "Show keybindings and slash commands (?)", ActionID: "help"},
		{Kind: paletteKindAction, Title: "Quit xocode", Subtitle: "Exit application (Ctrl+Q)", ActionID: "quit"},
	}
	items = append(items, actions...)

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

	for _, prov := range providers {
		sub := prov.DisplayName
		if !prov.Available {
			if sub != "" {
				sub += " (off)"
			} else {
				sub = "(off)"
			}
		}
		items = append(items, paletteItem{
			Kind:       paletteKindProvider,
			Title:      fmt.Sprintf("Switch Provider: %s", prov.InstanceID),
			Subtitle:   sub,
			ProviderID: prov.InstanceID,
			ModelID:    prov.DefaultModel,
		})
		for _, mod := range prov.Models {
			if mod.IsLegacy {
				continue
			}
			label := mod.DisplayName
			if label == "" {
				label = mod.ID
			}
			items = append(items, paletteItem{
				Kind:       paletteKindModel,
				Title:      fmt.Sprintf("Model: %s", mod.ID),
				Subtitle:   fmt.Sprintf("%s · %s", prov.InstanceID, label),
				ProviderID: prov.InstanceID,
				ModelID:    mod.ID,
			})
		}
	}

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
	boxW := min(max(maxWidth-4, 36), 76)
	if boxW > maxWidth {
		boxW = max(maxWidth, 20)
	}
	innerW := max(boxW-6, 20)
	p.input.Width = max(innerW-4, 10)

	maxRows := min(max(maxHeight-10, 3), 12)
	textBudget := max(innerW-2, 8)

	lines := []string{
		p.theme.ModalTitle.Render(truncateString("COMMAND PALETTE", innerW)),
		truncateString(p.input.View(), innerW),
		p.theme.Subtle.Render(strings.Repeat("─", innerW)),
	}

	if len(p.filtered) == 0 {
		lines = append(lines, p.theme.Muted.Render(truncateString("No matching commands or threads.", innerW)))
	} else {
		start := scrollWindowStart(p.cursor, len(p.filtered), maxRows)
		end := min(start+maxRows, len(p.filtered))
		for i := start; i < end; i++ {
			item := p.filtered[i]
			tag := fmt.Sprintf("[%-6s]", shortPaletteKind(item.Kind))
			rowText := fmt.Sprintf("%s %s", tag, item.Title)
			if item.Subtitle != "" {
				rowText += "  " + item.Subtitle
			}
			rowText = padRightVisual(truncateString(rowText, textBudget), textBudget)
			if i == p.cursor {
				lines = append(lines, p.theme.PaletteSelected.Render(rowText))
			} else {
				lines = append(lines, p.theme.PaletteItem.Render(rowText))
			}
		}
	}

	lines = append(lines, "", p.theme.Subtle.Render(truncateString("↑/↓ select · Enter run · Esc close", innerW)))
	rendered := p.theme.ModalBox.Width(max(boxW-2, 16)).Render(strings.Join(lines, "\n"))
	return clipLinesToWidth(rendered, maxWidth)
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

func fuzzyScore(query, target string) (int, bool) {
	q := []rune(strings.ToLower(query))
	t := []rune(strings.ToLower(target))
	if len(q) == 0 {
		return 0, true
	}
	if strings.Contains(string(t), string(q)) {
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
				score += 15
			}
			if ti == 0 || t[ti-1] == ' ' || t[ti-1] == '/' || t[ti-1] == '-' || t[ti-1] == '_' {
				score += 8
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
