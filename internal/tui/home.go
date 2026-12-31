package tui

import (
	"cmp"
	"fmt"
	"image/color"
	"strings"

	"charm.land/lipgloss/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const (
	footerMinHeight  = 14
	footerMinWidth   = 44
	shadowStrength   = 0.25
	minLocationWidth = 12
)

var (
	wordmarkMuted = []string{"         ", "▀▄▄▀ █▀▀█", "▄▀▀▄ █__█", "▀  ▀ ▀▀▀▀"}
	wordmarkBold  = []string{"             ▄     ", "█▀▀▀ █▀▀█ █▀▀█ █▀▀█", "█___ █__█ █__█ █^^^", "▀▀▀▀ ▀▀▀▀ ▀▀▀▀ ▀▀▀▀"}
	wordmarkWidth = lipgloss.Width(wordmarkMuted[1]) + 1 + lipgloss.Width(wordmarkBold[1])
)

func wordmarkRows(width, available int) int {
	switch {
	case available <= 0:
		return 0
	case available < len(wordmarkBold) || width < wordmarkWidth+2:
		return 1
	default:
		return len(wordmarkBold)
	}
}

func (m Model) wordmark() string {
	muted, bold := ui.Fg(m.palette.Muted), ui.Fg(m.palette.Text).Bold(true)
	if m.wordmarkRect.h < len(wordmarkBold) {
		return lipgloss.PlaceHorizontal(m.wordmarkRect.w, lipgloss.Center, muted.Render("xo")+bold.Render("code"))
	}
	lines := make([]string, len(wordmarkBold))
	for i := range lines {
		lines[i] = shaded(wordmarkMuted[i], muted, m.palette) + " " + shaded(wordmarkBold[i], bold, m.palette)
	}
	return lipgloss.PlaceHorizontal(m.wordmarkRect.w, lipgloss.Center, strings.Join(lines, "\n"))
}

func shaded(art string, letter lipgloss.Style, palette ui.Palette) string {
	var shadow color.Color = ui.Blend(letter.GetForeground(), palette.Screen, shadowStrength)
	var out strings.Builder
	for _, cell := range art {
		switch cell {
		case '_':
			out.WriteString(lipgloss.NewStyle().Background(shadow).Render(" "))
		case '^':
			out.WriteString(letter.Background(shadow).Render("▀"))
		default:
			out.WriteString(letter.Render(string(cell)))
		}
	}
	return out.String()
}

func (m Model) homeFooterVisible() bool {
	return m.activeThreadID == "" && m.height >= footerMinHeight && m.width >= footerMinWidth &&
		m.statusRect.y < m.height-1
}

func (m Model) homeFooter(width int) string {
	version := strings.TrimSpace("xocode " + m.version)
	return lipgloss.PlaceHorizontal(width, lipgloss.Right, ui.Fg(m.palette.Muted).Render(version))
}

func (m Model) draftTitle(width int) string {
	line := ui.Fg(m.palette.Muted).Render("New thread ") + ui.Fg(m.palette.Text).Bold(true).Render(oneLine(m.draft.Title))
	return ui.Truncate(line, width)
}

func (m Model) needsProject() bool {
	return !m.draft.Scratch && m.activeProjectID() == ""
}

func (m Model) homeBanner(width int) string {
	if width <= 0 {
		return ""
	}
	warning := ui.Fg(m.palette.Warning)
	if m.needsProject() {
		openKey := cmp.Or(m.registry().ShortcutFor(keymap.OpenProject), "/open")
		return ui.Truncate(warning.Render("△ No project registered · /project add or "+openKey), width)
	}
	if project, missing := m.activeMissingProject(); missing {
		return ui.Truncate(warning.Render("△ Workspace missing · /project relocate ("+oneLine(project.WorkspaceRoot)+")"), width)
	}
	status, action := m.providerGuidance()
	if status == "" {
		return ""
	}
	if active := m.activeProvider(); active != nil {
		status = oneLine(providerName(*active)) + " " + status
	}
	room := width - lipgloss.Width("△  · "+action)
	if room < 7 {
		return warning.Render(ui.Truncate("△ "+action, width))
	}
	return warning.Render("△ " + ui.Truncate(status, room) + " · " + action)
}

func (m Model) providerGuidance() (status, action string) {
	active := m.activeProvider()
	switch {
	case m.providersLoaded && len(m.providers) == 0:
		return "No provider available", "/connect or /doctor"
	case active == nil || active.Available:
		return "", ""
	case active.AuthRequired || len(active.AuthMethods) > 0:
		return "needs sign-in", "/login"
	case m.hasAvailableProvider():
		return "unavailable", cmp.Or(m.registry().ShortcutFor(keymap.ModelsOpen), "/models") + " to switch"
	default:
		return "unavailable", "/connect or /doctor"
	}
}

func (m Model) homeRecentThreads(width int) string {
	if width <= 0 {
		return ""
	}
	reg := m.registry()
	threadsKey := cmp.Or(reg.ShortcutFor(keymap.ThreadsOpen), "/threads")
	openKey := cmp.Or(reg.ShortcutFor(keymap.OpenProject), "/open")
	helpKey := cmp.Or(reg.ShortcutFor(keymap.HelpOpen), "/help")
	muted := ui.Fg(m.palette.Muted)
	text := ui.Fg(m.palette.Text)
	typing := !m.composer.Empty()
	var first, second *domain.ThreadShell
	for i := range m.threads {
		thread := &m.threads[i]
		if !thread.IsListed() {
			continue
		}
		if typing {
			return ui.Truncate(keyHint(m.palette, threadsKey, "threads"), width)
		}
		switch {
		case first == nil || thread.UpdatedAt.After(first.UpdatedAt):
			first, second = thread, first
		case second == nil || thread.UpdatedAt.After(second.UpdatedAt):
			second = thread
		}
	}
	if first == nil {
		if typing {
			return ui.Truncate(keyHint(m.palette, openKey, "open"), width)
		}
		return ui.Truncate(keyHint(m.palette, openKey, "open")+"  "+keyHint(m.palette, helpKey, "help"), width)
	}
	hints := keyHint(m.palette, threadsKey, "threads") + "  " + keyHint(m.palette, helpKey, "help")
	const prefix, minTitle = "Recent: ", 12
	room := width - lipgloss.Width(hints) - len(prefix) - 2
	if room < minTitle {
		return ui.Truncate(hints, width)
	}
	name := func(th *domain.ThreadShell, limit int) string {
		return ui.Truncate(oneLine(cmp.Or(th.Title, string(th.ID))), limit)
	}
	names := name(first, room)
	if second != nil && room >= 2*minTitle+3 {
		left := name(first, (room-3)/2)
		names = left + " · " + name(second, room-3-lipgloss.Width(left))
	}
	return alignLeftRight(muted.Render(prefix)+text.Render(names), hints, width)
}

func additionalDirBadge(count int) string {
	switch {
	case count <= 0:
		return ""
	case count == 1:
		return "+1 dir"
	default:
		return fmt.Sprintf("+%d dirs", count)
	}
}

func (m Model) threadHeader(width int) string {
	title := ui.SpinnerFrame(m.scanFrame/2) + " Loading thread…"
	var branch string
	var tags []string
	var archived, worktree bool
	if m.activeProj != nil {
		title = cmp.Or(m.activeProj.Thread.Title, string(m.activeProj.Thread.ID))
		branch = m.activeProj.Thread.Branch
		tags = m.activeProj.Thread.Tags
		archived = m.activeProj.Thread.ArchivedAt != nil
		worktree = strings.TrimSpace(m.activeProj.Thread.WorktreePath) != ""
	} else if shell, ok := m.findThread(m.activeThreadID); ok {
		title = cmp.Or(shell.Title, string(shell.ID))
		branch = shell.Branch
		tags = shell.Tags
		archived = shell.ArchivedAt != nil
		worktree = shell.IsIsolatedWorktree()
	} else if m.threadLoadErr != "" {
		title = "Failed to load thread"
	}
	if m.git.status != nil && m.git.status.Branch != "" {
		branch = m.git.status.Branch
	}
	left := ui.Fg(m.palette.Text).Bold(true).Render(oneLine(title))
	if m.activeProj == nil && m.threadLoadErr != "" {
		left += " " + ui.Fg(m.palette.Error).Render("[load failed · r retry]")
	}
	if archived {
		left += " " + ui.Fg(m.palette.Warning).Render("[archived]")
	}
	if _, missing := m.activeMissingProject(); missing {
		left += " " + ui.Fg(m.palette.Warning).Render("[workspace missing · /project relocate]")
	}
	if badge := goalPill(m.palette, m.activeGoal()); badge != "" {
		left += " " + badge
	}
	if tagBadges := formatThreadTags(tags); tagBadges != "" {
		left += " " + ui.Fg(m.palette.Muted).Render(tagBadges)
	}
	if badge := terminalPill(m.palette, m.threadTerminals(m.activeThreadID)); badge != "" {
		left += " " + badge
	}
	var rightParts []string
	if branch != "" {
		tag := "⎇ " + oneLine(branch)
		if worktree {
			tag += " (wt)"
		}
		rightParts = append(rightParts, tag)
	} else if worktree {
		rightParts = append(rightParts, "worktree")
	}
	if badge := additionalDirBadge(len(m.activeAdditionalDirs())); badge != "" {
		rightParts = append(rightParts, badge)
	}
	right := ""
	if len(rightParts) > 0 {
		right = ui.Fg(m.palette.Muted).Render(strings.Join(rightParts, " · "))
	}
	return alignLeftRight(left, right, width)
}

func (m Model) draftLocation(width int) string {
	badge := additionalDirBadge(len(m.activeAdditionalDirs()))
	if m.draft.Scratch {
		if badge != "" {
			return ui.Truncate("Private scratch directory · "+badge, width)
		}
		return ui.Truncate("Private scratch directory", width)
	}
	var suffixParts []string
	if m.draft.UseWorktree {
		worktree := "new worktree"
		if m.draft.Branch != "" {
			worktree += " " + oneLine(m.draft.Branch)
		}
		if m.draft.BaseRef != "" {
			worktree += " from " + oneLine(m.draft.BaseRef)
		}
		suffixParts = append(suffixParts, worktree)
	}
	if badge != "" {
		suffixParts = append(suffixParts, badge)
	}
	if len(suffixParts) == 0 {
		return truncateStart(m.location(), width)
	}
	suffix := strings.Join(suffixParts, " · ")
	if location := m.location(); location != "" {
		room := max(width-lipgloss.Width(suffix)-lipgloss.Width(" · "), minLocationWidth)
		return ui.Truncate(truncateStart(location, room)+" · "+suffix, width)
	}
	return ui.Truncate(suffix, width)
}
