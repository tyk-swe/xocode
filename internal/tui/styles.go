package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"github.com/tyk-swe/xocode/internal/domain"
)

// Theme defines the cohesive dark terminal color palette and reusable lipgloss styles.
type Theme struct {
	// Core palette colors
	Bg          lipgloss.Color
	Surface     lipgloss.Color
	SurfaceAlt  lipgloss.Color
	Border      lipgloss.Color
	BorderFocus lipgloss.Color
	Text        lipgloss.Color
	TextMuted   lipgloss.Color
	TextSubtle  lipgloss.Color
	Primary     lipgloss.Color
	Accent      lipgloss.Color
	Success     lipgloss.Color
	Warning     lipgloss.Color
	Danger      lipgloss.Color
	Info        lipgloss.Color
	Purple      lipgloss.Color

	// Pane chrome
	HeaderBar     lipgloss.Style
	FooterBar     lipgloss.Style
	Pane          lipgloss.Style
	PaneFocused   lipgloss.Style
	PaneTitle     lipgloss.Style
	PaneTitleDim  lipgloss.Style
	SectionHeader lipgloss.Style
	Muted         lipgloss.Style
	Subtle        lipgloss.Style
	Bold          lipgloss.Style

	// Sidebar items
	ProjectRow       lipgloss.Style
	ThreadRow        lipgloss.Style
	ThreadRowActive  lipgloss.Style
	ThreadRowFocused lipgloss.Style
	UnreadDot        lipgloss.Style

	// Status pills
	PillRunning       lipgloss.Style
	PillWaiting       lipgloss.Style
	PillNeedsApproval lipgloss.Style
	PillQueued        lipgloss.Style
	PillCompleted     lipgloss.Style
	PillError         lipgloss.Style
	PillIdle          lipgloss.Style
	PillWorktree      lipgloss.Style
	PillPlan          lipgloss.Style
	PillBadge         lipgloss.Style

	// Timeline cards
	UserCard      lipgloss.Style
	AssistantCard lipgloss.Style
	ReasoningCard lipgloss.Style
	ToolCard      lipgloss.Style
	ToolCardErr   lipgloss.Style
	PlanCard      lipgloss.Style
	SubagentCard  lipgloss.Style
	NoticeCard    lipgloss.Style
	ErrorCard     lipgloss.Style
	ApprovalCard  lipgloss.Style
	QuestionCard  lipgloss.Style

	// Tabs & interactive controls
	TabActive    lipgloss.Style
	TabInactive  lipgloss.Style
	OptionNormal lipgloss.Style
	OptionActive lipgloss.Style
	OptionDanger lipgloss.Style
	ToastInfo    lipgloss.Style
	ToastSuccess lipgloss.Style
	ToastError   lipgloss.Style

	// Modals & palette
	ModalBox        lipgloss.Style
	ModalTitle      lipgloss.Style
	PaletteItem     lipgloss.Style
	PaletteSelected lipgloss.Style
	PaletteCategory lipgloss.Style

	// Diff styles
	DiffAdd    lipgloss.Style
	DiffDel    lipgloss.Style
	DiffHunk   lipgloss.Style
	DiffHeader lipgloss.Style
	DiffCtx    lipgloss.Style
}

// DefaultTheme returns the polished dark terminal theme for xocode.
func DefaultTheme() Theme {
	bg := lipgloss.Color("#0F111A")
	surface := lipgloss.Color("#161926")
	surfaceAlt := lipgloss.Color("#1E2235")
	border := lipgloss.Color("#2D334D")
	borderFocus := lipgloss.Color("#7AA2F7")
	text := lipgloss.Color("#E2E8F0")
	textMuted := lipgloss.Color("#94A3B8")
	textSubtle := lipgloss.Color("#64748B")
	primary := lipgloss.Color("#7AA2F7")
	accent := lipgloss.Color("#2AC3DE")
	success := lipgloss.Color("#4ADE80")
	warning := lipgloss.Color("#FBBF24")
	danger := lipgloss.Color("#F87171")
	info := lipgloss.Color("#60A5FA")
	purple := lipgloss.Color("#C084FC")

	pillBase := lipgloss.NewStyle().
		Padding(0, 1).
		Bold(true)

	cardBase := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		Padding(0, 1)

	return Theme{
		Bg:          bg,
		Surface:     surface,
		SurfaceAlt:  surfaceAlt,
		Border:      border,
		BorderFocus: borderFocus,
		Text:        text,
		TextMuted:   textMuted,
		TextSubtle:  textSubtle,
		Primary:     primary,
		Accent:      accent,
		Success:     success,
		Warning:     warning,
		Danger:      danger,
		Info:        info,
		Purple:      purple,

		HeaderBar: lipgloss.NewStyle().
			Background(surfaceAlt).
			Foreground(text).
			Padding(0, 1).
			Bold(true),
		FooterBar: lipgloss.NewStyle().
			Background(surface).
			Foreground(textMuted).
			Padding(0, 1),
		Pane: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(border),
		PaneFocused: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(borderFocus),
		PaneTitle: lipgloss.NewStyle().
			Foreground(primary).
			Bold(true),
		PaneTitleDim: lipgloss.NewStyle().
			Foreground(textMuted).
			Bold(true),
		SectionHeader: lipgloss.NewStyle().
			Foreground(accent).
			Bold(true),
		Muted:  lipgloss.NewStyle().Foreground(textMuted),
		Subtle: lipgloss.NewStyle().Foreground(textSubtle),
		Bold:   lipgloss.NewStyle().Foreground(text).Bold(true),

		ProjectRow: lipgloss.NewStyle().
			Foreground(accent).
			Bold(true),
		ThreadRow: lipgloss.NewStyle().
			Foreground(text).
			Padding(0, 1),
		ThreadRowActive: lipgloss.NewStyle().
			Foreground(text).
			Background(surfaceAlt).
			Bold(true).
			Padding(0, 1),
		ThreadRowFocused: lipgloss.NewStyle().
			Foreground(lipgloss.Color("#0B0D14")).
			Background(primary).
			Bold(true).
			Padding(0, 1),
		UnreadDot: lipgloss.NewStyle().
			Foreground(accent).
			Bold(true),

		PillRunning: pillBase.
			Background(lipgloss.Color("#1E3A8A")).
			Foreground(lipgloss.Color("#93C5FD")),
		PillWaiting: pillBase.
			Background(lipgloss.Color("#422006")).
			Foreground(warning),
		PillNeedsApproval: pillBase.
			Background(lipgloss.Color("#78350F")).
			Foreground(lipgloss.Color("#FDE68A")),
		PillQueued: pillBase.
			Background(lipgloss.Color("#3B0764")).
			Foreground(purple),
		PillCompleted: pillBase.
			Background(lipgloss.Color("#064E3B")).
			Foreground(success),
		PillError: pillBase.
			Background(lipgloss.Color("#7F1D1D")).
			Foreground(lipgloss.Color("#FCA5A5")),
		PillIdle: pillBase.
			Background(surfaceAlt).
			Foreground(textMuted),
		PillWorktree: pillBase.
			Background(lipgloss.Color("#164E63")).
			Foreground(lipgloss.Color("#67E8F9")),
		PillPlan: pillBase.
			Background(lipgloss.Color("#312E81")).
			Foreground(lipgloss.Color("#C7D2FE")),
		PillBadge: pillBase.
			Background(surfaceAlt).
			Foreground(text),

		UserCard: cardBase.
			BorderForeground(primary),
		AssistantCard: cardBase.
			BorderForeground(border),
		ReasoningCard: lipgloss.NewStyle().
			Border(lipgloss.NormalBorder(), false, false, false, true).
			BorderForeground(textSubtle).
			Foreground(textMuted).
			PaddingLeft(1),
		ToolCard: cardBase.
			BorderForeground(accent),
		ToolCardErr: cardBase.
			BorderForeground(danger),
		PlanCard: cardBase.
			BorderForeground(purple),
		SubagentCard: cardBase.
			BorderForeground(info),
		NoticeCard: lipgloss.NewStyle().
			Border(lipgloss.NormalBorder(), false, false, false, true).
			BorderForeground(border).
			Foreground(textMuted).
			PaddingLeft(1),
		ErrorCard: cardBase.
			BorderForeground(danger).
			Foreground(danger),
		ApprovalCard: cardBase.
			Border(lipgloss.DoubleBorder()).
			BorderForeground(warning),
		QuestionCard: cardBase.
			Border(lipgloss.DoubleBorder()).
			BorderForeground(accent),

		TabActive: lipgloss.NewStyle().
			Foreground(lipgloss.Color("#0B0D14")).
			Background(primary).
			Bold(true).
			Padding(0, 1),
		TabInactive: lipgloss.NewStyle().
			Foreground(textMuted).
			Background(surfaceAlt).
			Padding(0, 1),
		OptionNormal: lipgloss.NewStyle().
			Foreground(text).
			Background(surfaceAlt).
			Padding(0, 1),
		OptionActive: lipgloss.NewStyle().
			Foreground(lipgloss.Color("#0B0D14")).
			Background(primary).
			Bold(true).
			Padding(0, 1),
		OptionDanger: lipgloss.NewStyle().
			Foreground(lipgloss.Color("#0B0D14")).
			Background(danger).
			Bold(true).
			Padding(0, 1),
		ToastInfo: lipgloss.NewStyle().
			Background(lipgloss.Color("#1E3A8A")).
			Foreground(text).
			Padding(0, 1),
		ToastSuccess: lipgloss.NewStyle().
			Background(lipgloss.Color("#065F46")).
			Foreground(lipgloss.Color("#D1FAE5")).
			Padding(0, 1),
		ToastError: lipgloss.NewStyle().
			Background(lipgloss.Color("#7F1D1D")).
			Foreground(lipgloss.Color("#FEE2E2")).
			Padding(0, 1),

		ModalBox: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(primary).
			Background(surface).
			Padding(1, 2),
		ModalTitle: lipgloss.NewStyle().
			Foreground(primary).
			Bold(true),
		PaletteItem: lipgloss.NewStyle().
			Foreground(text).
			Padding(0, 1),
		PaletteSelected: lipgloss.NewStyle().
			Foreground(lipgloss.Color("#0B0D14")).
			Background(primary).
			Bold(true).
			Padding(0, 1),
		PaletteCategory: lipgloss.NewStyle().
			Foreground(textSubtle).
			Bold(true),

		DiffAdd:    lipgloss.NewStyle().Foreground(success),
		DiffDel:    lipgloss.NewStyle().Foreground(danger),
		DiffHunk:   lipgloss.NewStyle().Foreground(accent).Bold(true),
		DiffHeader: lipgloss.NewStyle().Foreground(primary).Bold(true),
		DiffCtx:    lipgloss.NewStyle().Foreground(textMuted),
	}
}

// RenderStatusPill formats a ThreadShell's effective status as a styled pill.
func (t Theme) RenderStatusPill(shell domain.ThreadShell) string {
	if shell.PendingRuntimeRequest != nil {
		if shell.PendingRuntimeRequest.Kind == domain.RequestKindUserInput {
			return t.PillNeedsApproval.Render("question")
		}
		return t.PillNeedsApproval.Render("needs-approval")
	}
	return t.RenderShellStatus(shell.Status)
}

// RenderShellStatus formats a ShellThreadStatus as a styled pill.
func (t Theme) RenderShellStatus(status domain.ShellThreadStatus) string {
	switch status {
	case domain.ShellStatusRunning, domain.ShellStatusStarting, domain.ShellStatusPreparing:
		return t.PillRunning.Render(string(status))
	case domain.ShellStatusWaiting:
		return t.PillWaiting.Render("waiting")
	case domain.ShellStatusQueued:
		return t.PillQueued.Render("queued")
	case domain.ShellStatusCompleted:
		return t.PillCompleted.Render("done")
	case domain.ShellStatusFailed:
		return t.PillError.Render("error")
	case domain.ShellStatusInterrupted, domain.ShellStatusCancelled:
		return t.PillWaiting.Render(string(status))
	case domain.ShellStatusRolledBack:
		return t.PillBadge.Render("rolled-back")
	default:
		return t.PillIdle.Render("idle")
	}
}

// RenderWorkflowStatus formats a WorkflowRunStatus as a styled pill.
func (t Theme) RenderWorkflowStatus(status domain.WorkflowRunStatus) string {
	switch status {
	case domain.WorkflowRunRunning:
		return t.PillRunning.Render("running")
	case domain.WorkflowRunWaiting:
		return t.PillNeedsApproval.Render("waiting")
	case domain.WorkflowRunPaused:
		return t.PillWaiting.Render("paused")
	case domain.WorkflowRunCompleted:
		return t.PillCompleted.Render("completed")
	case domain.WorkflowRunFailed:
		return t.PillError.Render("failed")
	case domain.WorkflowRunCancelled, domain.WorkflowRunStopped:
		return t.PillIdle.Render(string(status))
	default:
		return t.PillIdle.Render(string(status))
	}
}

// RenderSubagentStatus formats a SubagentStatus as a styled pill.
func (t Theme) RenderSubagentStatus(status domain.SubagentStatus) string {
	switch status {
	case domain.SubagentStatusRunning, domain.SubagentStatusPending:
		return t.PillRunning.Render(string(status))
	case domain.SubagentStatusWaiting:
		return t.PillWaiting.Render("waiting")
	case domain.SubagentStatusCompleted:
		return t.PillCompleted.Render("done")
	case domain.SubagentStatusFailed:
		return t.PillError.Render("failed")
	case domain.SubagentStatusCancelled, domain.SubagentStatusInterrupted:
		return t.PillWaiting.Render(string(status))
	default:
		return t.PillIdle.Render(string(status))
	}
}

// RenderUnifiedDiff colors a unified git diff patch for terminal readability.
func (t Theme) RenderUnifiedDiff(patch string, maxWidth int) string {
	if strings.TrimSpace(patch) == "" {
		return t.Muted.Render("(no diff content)")
	}
	lines := strings.Split(strings.TrimRight(patch, "\n"), "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		display := line
		if maxWidth > 4 && len(display) > maxWidth {
			display = truncateString(display, maxWidth)
		}
		switch {
		case strings.HasPrefix(line, "diff --git"),
			strings.HasPrefix(line, "--- "),
			strings.HasPrefix(line, "+++ "),
			strings.HasPrefix(line, "index "),
			strings.HasPrefix(line, "new file "),
			strings.HasPrefix(line, "deleted file "),
			strings.HasPrefix(line, "rename "):
			out = append(out, t.DiffHeader.Render(display))
		case strings.HasPrefix(line, "@@"):
			out = append(out, t.DiffHunk.Render(display))
		case strings.HasPrefix(line, "+"):
			out = append(out, t.DiffAdd.Render(display))
		case strings.HasPrefix(line, "-"):
			out = append(out, t.DiffDel.Render(display))
		default:
			out = append(out, t.DiffCtx.Render(display))
		}
	}
	return strings.Join(out, "\n")
}

func truncateString(s string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	if maxLen <= 1 {
		return "…"
	}
	return string(runes[:maxLen-1]) + "…"
}

func formatCompactNumber(n int) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}
