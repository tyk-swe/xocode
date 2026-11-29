package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/domain"
)

type Theme struct {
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

	ProjectRow       lipgloss.Style
	ThreadRow        lipgloss.Style
	ThreadRowActive  lipgloss.Style
	ThreadRowFocused lipgloss.Style
	UnreadDot        lipgloss.Style

	InboxSectionHeader lipgloss.Style
	InboxCard          lipgloss.Style
	InboxCardActive    lipgloss.Style
	InboxCardSelected  lipgloss.Style
	InboxMonogram      lipgloss.Style
	InboxTimestamp     lipgloss.Style
	InboxMetaLine      lipgloss.Style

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

	PillApproval  lipgloss.Style
	PillInput     lipgloss.Style
	PillWorking   lipgloss.Style
	PillFailed    lipgloss.Style
	PillPlanReady lipgloss.Style
	PillDone      lipgloss.Style
	PillSnoozed   lipgloss.Style
	PillSettled   lipgloss.Style

	ComposerPill         lipgloss.Style
	ComposerPillActive   lipgloss.Style
	ComposerPillInactive lipgloss.Style
	ComposerPermWarnPill lipgloss.Style
	ComposerPlanPill     lipgloss.Style
	PermSegment          lipgloss.Style
	PermSegmentActive    lipgloss.Style
	PermSegmentDanger    lipgloss.Style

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

	WorkGroupRow        lipgloss.Style
	WorkGroupRowActive  lipgloss.Style
	TurnDiffCard        lipgloss.Style
	DiffToolbar         lipgloss.Style
	DiffSourceTab       lipgloss.Style
	DiffSourceTabActive lipgloss.Style
	ThreadDetailsCard   lipgloss.Style
	PlanActionPrimary   lipgloss.Style
	PlanActionSecondary lipgloss.Style
	PlanActionRefine    lipgloss.Style

	TabActive    lipgloss.Style
	TabInactive  lipgloss.Style
	OptionNormal lipgloss.Style
	OptionActive lipgloss.Style
	OptionDanger lipgloss.Style
	ToastInfo    lipgloss.Style
	ToastSuccess lipgloss.Style
	ToastError   lipgloss.Style

	ModalBox        lipgloss.Style
	ModalTitle      lipgloss.Style
	PaletteItem     lipgloss.Style
	PaletteSelected lipgloss.Style
	PaletteCategory lipgloss.Style

	DiffAdd    lipgloss.Style
	DiffDel    lipgloss.Style
	DiffHunk   lipgloss.Style
	DiffHeader lipgloss.Style
	DiffCtx    lipgloss.Style

	MdH1          lipgloss.Style
	MdH2          lipgloss.Style
	MdH3          lipgloss.Style
	MdBold        lipgloss.Style
	MdItalic      lipgloss.Style
	MdStrike      lipgloss.Style
	MdInlineCode  lipgloss.Style
	MdLinkText    lipgloss.Style
	MdLinkURL     lipgloss.Style
	MdFileChip    lipgloss.Style
	MdBlockquote  lipgloss.Style
	MdRule        lipgloss.Style
	MdCodeBlock   lipgloss.Style
	MdCodeLang    lipgloss.Style
	MdTableHeader lipgloss.Style
	MdTableBorder lipgloss.Style
	MdTableCell   lipgloss.Style
}

func DefaultTheme() Theme {
	bg := lipgloss.Color("#0B0D12")
	surface := lipgloss.Color("#11141C")
	surfaceAlt := lipgloss.Color("#181C27")
	border := lipgloss.Color("#242938")
	borderFocus := lipgloss.Color("#60A5FA")
	text := lipgloss.Color("#E5E7EB")
	textMuted := lipgloss.Color("#94A3B8")
	textSubtle := lipgloss.Color("#64748B")
	primary := lipgloss.Color("#60A5FA")
	accent := lipgloss.Color("#38BDF8")
	success := lipgloss.Color("#34D399")
	warning := lipgloss.Color("#F59E0B")
	danger := lipgloss.Color("#F87171")
	info := lipgloss.Color("#818CF8")
	purple := lipgloss.Color("#A78BFA")
	darkInk := lipgloss.Color("#090B10")

	pillBase := lipgloss.NewStyle().
		Padding(0, 1).
		Bold(true)

	cardBase := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(border).
		Padding(0, 1)

	pillApproval := pillBase.
		Background(lipgloss.Color("#3B1E08")).
		Foreground(warning)
	pillInput := pillBase.
		Background(lipgloss.Color("#1E1B4B")).
		Foreground(info)
	pillWorking := pillBase.
		Background(lipgloss.Color("#0C2A44")).
		Foreground(accent)
	pillFailed := pillBase.
		Background(lipgloss.Color("#3B1115")).
		Foreground(danger)
	pillPlanReady := pillBase.
		Background(lipgloss.Color("#2E1065")).
		Foreground(purple)
	pillDone := pillBase.
		Background(lipgloss.Color("#052E24")).
		Foreground(success)
	pillWaiting := pillBase.
		Background(surfaceAlt).
		Foreground(textMuted)
	pillSnoozed := pillBase.
		Background(surface).
		Foreground(textSubtle)
	pillSettled := pillBase.
		Background(surface).
		Foreground(textSubtle)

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
			Background(surface).
			Foreground(text).
			Padding(0, 1).
			Bold(true),
		FooterBar: lipgloss.NewStyle().
			Background(bg).
			Foreground(textSubtle).
			Padding(0, 1),
		Pane: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(border),
		PaneFocused: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(borderFocus),
		PaneTitle: lipgloss.NewStyle().
			Foreground(text).
			Bold(true),
		PaneTitleDim: lipgloss.NewStyle().
			Foreground(textMuted).
			Bold(true),
		SectionHeader: lipgloss.NewStyle().
			Foreground(textMuted).
			Bold(true),
		Muted:  lipgloss.NewStyle().Foreground(textMuted),
		Subtle: lipgloss.NewStyle().Foreground(textSubtle),
		Bold:   lipgloss.NewStyle().Foreground(text).Bold(true),

		ProjectRow: lipgloss.NewStyle().
			Foreground(textMuted).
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
			Foreground(darkInk).
			Background(primary).
			Bold(true).
			Padding(0, 1),
		UnreadDot: lipgloss.NewStyle().
			Foreground(accent).
			Bold(true),

		InboxSectionHeader: lipgloss.NewStyle().
			Foreground(textSubtle).
			Bold(true),
		InboxCard: lipgloss.NewStyle().
			Foreground(text).
			Padding(0, 1),
		InboxCardActive: lipgloss.NewStyle().
			Foreground(text).
			Background(surfaceAlt).
			Border(lipgloss.NormalBorder(), false, false, false, true).
			BorderForeground(borderFocus).
			Padding(0, 1),
		InboxCardSelected: lipgloss.NewStyle().
			Foreground(text).
			Background(lipgloss.Color("#1E2638")).
			Border(lipgloss.NormalBorder(), false, false, false, true).
			BorderForeground(primary).
			Padding(0, 1),
		InboxMonogram: lipgloss.NewStyle().
			Background(surfaceAlt).
			Foreground(primary).
			Bold(true).
			Padding(0, 1),
		InboxTimestamp: lipgloss.NewStyle().
			Foreground(textSubtle),
		InboxMetaLine: lipgloss.NewStyle().
			Foreground(textSubtle),

		PillRunning:       pillWorking,
		PillWaiting:       pillWaiting,
		PillNeedsApproval: pillApproval,
		PillQueued:        pillPlanReady,
		PillCompleted:     pillDone,
		PillError:         pillFailed,
		PillIdle: pillBase.
			Background(surface).
			Foreground(textSubtle),
		PillWorktree: pillBase.
			Background(lipgloss.Color("#0F2937")).
			Foreground(accent),
		PillPlan: pillPlanReady,
		PillBadge: pillBase.
			Background(surfaceAlt).
			Foreground(textMuted),

		PillApproval:  pillApproval,
		PillInput:     pillInput,
		PillWorking:   pillWorking,
		PillFailed:    pillFailed,
		PillPlanReady: pillPlanReady,
		PillDone:      pillDone,
		PillSnoozed:   pillSnoozed,
		PillSettled:   pillSettled,

		ComposerPill: lipgloss.NewStyle().
			Background(surfaceAlt).
			Foreground(text).
			Padding(0, 1),
		ComposerPillActive: lipgloss.NewStyle().
			Background(lipgloss.Color("#1D2D4A")).
			Foreground(primary).
			Bold(true).
			Padding(0, 1),
		ComposerPillInactive: lipgloss.NewStyle().
			Background(surface).
			Foreground(textSubtle).
			Padding(0, 1),
		ComposerPermWarnPill: pillApproval,
		ComposerPlanPill:     pillPlanReady,
		PermSegment: lipgloss.NewStyle().
			Background(surface).
			Foreground(textMuted).
			Padding(0, 1),
		PermSegmentActive: lipgloss.NewStyle().
			Background(primary).
			Foreground(darkInk).
			Bold(true).
			Padding(0, 1),
		PermSegmentDanger: lipgloss.NewStyle().
			Background(lipgloss.Color("#3B1E08")).
			Foreground(warning).
			Bold(true).
			Padding(0, 1),

		UserCard: cardBase.
			Background(surface).
			BorderForeground(border),
		AssistantCard: lipgloss.NewStyle().
			Foreground(text).
			Padding(0, 1),
		ReasoningCard: lipgloss.NewStyle().
			Border(lipgloss.NormalBorder(), false, false, false, true).
			BorderForeground(border).
			Foreground(textMuted).
			Italic(true).
			PaddingLeft(1),
		ToolCard: cardBase.
			BorderForeground(border),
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
			BorderForeground(info),

		WorkGroupRow: lipgloss.NewStyle().
			Foreground(textSubtle),
		WorkGroupRowActive: lipgloss.NewStyle().
			Foreground(accent).
			Bold(true),
		TurnDiffCard: cardBase.
			Background(surface).
			BorderForeground(border),
		DiffToolbar: lipgloss.NewStyle().
			Background(surface).
			Foreground(textMuted).
			Padding(0, 1),
		DiffSourceTab: lipgloss.NewStyle().
			Background(surface).
			Foreground(textMuted).
			Padding(0, 1),
		DiffSourceTabActive: lipgloss.NewStyle().
			Background(surfaceAlt).
			Foreground(text).
			Bold(true).
			Padding(0, 1),
		ThreadDetailsCard: cardBase.
			Background(surface).
			BorderForeground(border),
		PlanActionPrimary: lipgloss.NewStyle().
			Background(primary).
			Foreground(darkInk).
			Bold(true).
			Padding(0, 1),
		PlanActionSecondary: lipgloss.NewStyle().
			Background(surfaceAlt).
			Foreground(text).
			Bold(true).
			Padding(0, 1),
		PlanActionRefine: lipgloss.NewStyle().
			Background(surface).
			Foreground(textMuted).
			Padding(0, 1),

		TabActive: lipgloss.NewStyle().
			Foreground(darkInk).
			Background(primary).
			Bold(true).
			Padding(0, 1),
		TabInactive: lipgloss.NewStyle().
			Foreground(textMuted).
			Background(surface).
			Padding(0, 1),
		OptionNormal: lipgloss.NewStyle().
			Foreground(text).
			Background(surfaceAlt).
			Padding(0, 1),
		OptionActive: lipgloss.NewStyle().
			Foreground(darkInk).
			Background(primary).
			Bold(true).
			Padding(0, 1),
		OptionDanger: lipgloss.NewStyle().
			Foreground(darkInk).
			Background(danger).
			Bold(true).
			Padding(0, 1),
		ToastInfo: lipgloss.NewStyle().
			Background(lipgloss.Color("#172554")).
			Foreground(text).
			Padding(0, 1),
		ToastSuccess: lipgloss.NewStyle().
			Background(lipgloss.Color("#052E24")).
			Foreground(success).
			Padding(0, 1),
		ToastError: lipgloss.NewStyle().
			Background(lipgloss.Color("#3B1115")).
			Foreground(danger).
			Padding(0, 1),

		ModalBox: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(borderFocus).
			Background(surface).
			Padding(1, 2),
		ModalTitle: lipgloss.NewStyle().
			Foreground(text).
			Bold(true),
		PaletteItem: lipgloss.NewStyle().
			Foreground(text).
			Padding(0, 1),
		PaletteSelected: lipgloss.NewStyle().
			Foreground(darkInk).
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

		MdH1: lipgloss.NewStyle().
			Foreground(text).
			Bold(true),
		MdH2: lipgloss.NewStyle().
			Foreground(primary).
			Bold(true),
		MdH3: lipgloss.NewStyle().
			Foreground(accent).
			Bold(true),
		MdBold: lipgloss.NewStyle().
			Foreground(text).
			Bold(true),
		MdItalic: lipgloss.NewStyle().
			Foreground(text).
			Italic(true),
		MdStrike: lipgloss.NewStyle().
			Foreground(textSubtle).
			Strikethrough(true),
		MdInlineCode: lipgloss.NewStyle().
			Background(surfaceAlt).
			Foreground(accent),
		MdLinkText: lipgloss.NewStyle().
			Foreground(primary).
			Underline(true),
		MdLinkURL: lipgloss.NewStyle().
			Foreground(textSubtle),
		MdFileChip: lipgloss.NewStyle().
			Background(surfaceAlt).
			Foreground(lipgloss.Color("#C7D2FE")),
		MdBlockquote: lipgloss.NewStyle().
			Foreground(textMuted).
			Italic(true),
		MdRule: lipgloss.NewStyle().
			Foreground(border),
		MdCodeBlock: lipgloss.NewStyle().
			Foreground(textMuted),
		MdCodeLang: lipgloss.NewStyle().
			Background(surfaceAlt).
			Foreground(textMuted).
			Bold(true),
		MdTableHeader: lipgloss.NewStyle().
			Foreground(text).
			Bold(true),
		MdTableBorder: lipgloss.NewStyle().
			Foreground(border),
		MdTableCell: lipgloss.NewStyle().
			Foreground(text),
	}
}

func (t Theme) ThreadStatusBadge(shell domain.ThreadShell) (string, lipgloss.Style, bool) {
	if shell.PendingRuntimeRequest != nil {
		if shell.PendingRuntimeRequest.Kind == domain.RequestKindUserInput {
			return "Input", t.PillInput, true
		}
		return "Approval", t.PillApproval, true
	}
	switch shell.Status {
	case domain.ShellStatusRunning, domain.ShellStatusStarting, domain.ShellStatusPreparing:
		return "Working", t.PillWorking, true
	case domain.ShellStatusFailed:
		return "Failed", t.PillFailed, true
	}
	if shell.HasActionablePlan && shell.ActiveRunID == nil {
		return "Plan Ready", t.PillPlanReady, true
	}
	switch shell.Status {
	case domain.ShellStatusCompleted:
		return "Done", t.PillDone, true
	case domain.ShellStatusWaiting, domain.ShellStatusQueued, domain.ShellStatusInterrupted, domain.ShellStatusCancelled:
		return "Waiting", t.PillWaiting, true
	}
	if shell.ArchivedAt != nil {
		return "Settled", t.PillSettled, false
	}
	return "", t.PillIdle, false
}

func (t Theme) RenderInboxStatusPill(shell domain.ThreadShell) string {
	label, style, ok := t.ThreadStatusBadge(shell)
	if !ok && label == "" {
		return ""
	}
	return style.Render(label)
}

func (t Theme) RenderStatusPill(shell domain.ThreadShell) string {
	if shell.PendingRuntimeRequest != nil {
		if shell.PendingRuntimeRequest.Kind == domain.RequestKindUserInput {
			return t.PillInput.Render("Input")
		}
		return t.PillApproval.Render("Approval")
	}
	if shell.HasActionablePlan && shell.ActiveRunID == nil && shell.Status != domain.ShellStatusFailed {
		return t.PillPlanReady.Render("Plan Ready")
	}
	return t.RenderShellStatus(shell.Status)
}

func (t Theme) RenderShellStatus(status domain.ShellThreadStatus) string {
	switch status {
	case domain.ShellStatusRunning, domain.ShellStatusStarting, domain.ShellStatusPreparing:
		return t.PillWorking.Render(string(status))
	case domain.ShellStatusWaiting:
		return t.PillWaiting.Render("waiting")
	case domain.ShellStatusQueued:
		return t.PillQueued.Render("queued")
	case domain.ShellStatusCompleted:
		return t.PillDone.Render("done")
	case domain.ShellStatusFailed:
		return t.PillFailed.Render("failed")
	case domain.ShellStatusInterrupted, domain.ShellStatusCancelled:
		return t.PillWaiting.Render(string(status))
	case domain.ShellStatusRolledBack:
		return t.PillBadge.Render("rolled-back")
	default:
		return t.PillIdle.Render("idle")
	}
}

func (t Theme) RenderWorkflowStatus(status domain.WorkflowRunStatus) string {
	switch status {
	case domain.WorkflowRunRunning:
		return t.PillWorking.Render("running")
	case domain.WorkflowRunWaiting:
		return t.PillApproval.Render("waiting")
	case domain.WorkflowRunPaused:
		return t.PillWaiting.Render("paused")
	case domain.WorkflowRunCompleted:
		return t.PillDone.Render("completed")
	case domain.WorkflowRunFailed:
		return t.PillFailed.Render("failed")
	case domain.WorkflowRunCancelled, domain.WorkflowRunStopped:
		return t.PillIdle.Render(string(status))
	default:
		return t.PillIdle.Render(string(status))
	}
}

func (t Theme) RenderSubagentStatus(status domain.SubagentStatus) string {
	switch status {
	case domain.SubagentStatusRunning, domain.SubagentStatusPending:
		return t.PillWorking.Render(string(status))
	case domain.SubagentStatusWaiting:
		return t.PillWaiting.Render("waiting")
	case domain.SubagentStatusCompleted:
		return t.PillDone.Render("done")
	case domain.SubagentStatusFailed:
		return t.PillFailed.Render("failed")
	case domain.SubagentStatusCancelled, domain.SubagentStatusInterrupted:
		return t.PillWaiting.Render(string(status))
	default:
		return t.PillIdle.Render(string(status))
	}
}

func (t Theme) RenderUnifiedDiff(patch string, maxWidth int) string {
	if strings.TrimSpace(patch) == "" {
		return t.Muted.Render("(no diff content)")
	}
	lines := strings.Split(strings.TrimRight(patch, "\n"), "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		display := line
		if maxWidth > 4 && visualWidth(display) > maxWidth {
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

func visualWidth(s string) int {
	return ansi.StringWidth(s)
}

func truncateString(s string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	if ansi.StringWidth(s) <= maxLen {
		return s
	}
	return ansi.Truncate(s, maxLen, "…")
}

func padRightVisual(s string, width int) string {
	if width <= 0 {
		return ""
	}
	w := visualWidth(s)
	if w >= width {
		return s
	}
	return s + strings.Repeat(" ", width-w)
}

func alignLeftRight(left, right string, width int) string {
	if width <= 0 {
		return ""
	}
	if right == "" {
		return truncateString(left, width)
	}
	if left == "" {
		r := truncateString(right, width)
		pad := width - visualWidth(r)
		if pad <= 0 {
			return r
		}
		return strings.Repeat(" ", pad) + r
	}
	lw := visualWidth(left)
	rw := visualWidth(right)
	if lw+1+rw <= width {
		return left + strings.Repeat(" ", width-lw-rw) + right
	}
	if width < 3 {
		return truncateString(left, width)
	}
	if rw <= width-2 {
		tLeft := truncateString(left, width-rw-1)
		gap := max(width-visualWidth(tLeft)-rw, 1)
		return tLeft + strings.Repeat(" ", gap) + right
	}
	rightBudget := max(width/2, 1)
	tRight := truncateString(right, rightBudget)
	trw := visualWidth(tRight)
	leftBudget := width - trw - 1
	if leftBudget <= 0 {
		return truncateString(left, width)
	}
	tLeft := truncateString(left, leftBudget)
	gap := max(width-visualWidth(tLeft)-trw, 1)
	return tLeft + strings.Repeat(" ", gap) + tRight
}

func clipLinesToWidth(s string, width int) string {
	if width <= 0 {
		return ""
	}
	lines := strings.Split(s, "\n")
	out := make([]string, len(lines))
	for i, line := range lines {
		if visualWidth(line) > width {
			out[i] = truncateString(line, width)
			continue
		}
		out[i] = line
	}
	return strings.Join(out, "\n")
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
