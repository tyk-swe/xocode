package tui

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"

	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

type SlashCommand struct {
	Name string
	Args []string
	Raw  string
}

type slashSpec struct {
	name      string
	usage     string
	desc      string
	needsArgs bool
}

var slashCatalog = []slashSpec{
	{name: "model", usage: "/model [model-id]", desc: "Open model picker or switch model"},
	{name: "plan", usage: "/plan", desc: "Toggle Plan mode (default <-> plan)"},
	{name: "effort", usage: "/effort [level]", desc: "Open effort picker or set reasoning effort"},
	{name: "fast", usage: "/fast [on|off]", desc: "Toggle fast mode"},
	{name: "mode", usage: "/mode [runtime|plan|default]", desc: "Open permissions picker or switch mode"},
	{name: "provider", usage: "/provider [instance] [model]", desc: "Open provider picker or switch provider"},
	{name: "fork", usage: "/fork [title]", desc: "Fork active thread from latest stable point"},
	{name: "rollback", usage: "/rollback [checkpoint]", desc: "Open Edit from here rollback modal"},
	{name: "diff", usage: "/diff [checkpoint]", desc: "Open right Diff panel"},
	{name: "worktree", usage: "/worktree [branch]", desc: "Toggle worktree (draft) or open worktree modal"},
	{name: "rename", usage: "/rename [title]", desc: "Rename active thread"},
	{name: "pin", usage: "/pin", desc: "Pin or unpin active thread"},
	{name: "settle", usage: "/settle", desc: "Settle or reactivate active thread"},
	{name: "stop", usage: "/stop [reason]", desc: "Interrupt active run or stop thread"},
	{name: "steer", usage: "/steer <instruction>", desc: "Steer the currently running turn", needsArgs: true},
	{name: "queue", usage: "/queue <message>", desc: "Queue a follow-up message after active run", needsArgs: true},
	{name: "workflow", usage: "/workflow [resume|list]", desc: "Open Workflows tab or resume workflow"},
	{name: "new", usage: "/new [title]", desc: "Start a new draft thread"},
	{name: "new-modal", usage: "/new-modal [title]", desc: "Open full New Thread configuration modal"},
	{name: "help", usage: "/help", desc: "Show scrollable shortcuts and slash commands"},
	{name: "quit", usage: "/quit", desc: "Exit xocode"},
}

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
	if !strings.HasPrefix(trimmed, "/") || strings.ContainsAny(trimmed, " \t\n") {
		return nil
	}
	prefix := strings.ToLower(strings.TrimPrefix(trimmed, "/"))
	exact := make([]slashSpec, 0, 1)
	rest := make([]slashSpec, 0, len(slashCatalog))
	for _, spec := range slashCatalog {
		if prefix == "" {
			rest = append(rest, spec)
			continue
		}
		if spec.name == prefix {
			exact = append(exact, spec)
		} else if strings.HasPrefix(spec.name, prefix) {
			rest = append(rest, spec)
		}
	}
	return append(exact, rest...)
}

type queuedRunSummary struct {
	RunID domain.RunID
	Text  string
}

type composerPopupKind int

const (
	composerPopupNone composerPopupKind = iota
	composerPopupSlash
	composerPopupMention
)

type composerRenderCtx struct {
	Shell              *domain.ThreadShell
	Caps               *domain.ProviderCapabilities
	DraftMode          bool
	ProviderLabel      string
	ModelLabel         string
	EffortLabel        string
	FastMode           bool
	RuntimeMode        domain.RuntimeMode
	DefaultRuntimeMode domain.RuntimeMode
	InteractionMode    domain.InteractionMode
	UseWorktree        bool
	DefaultFollowUp    string
	QueuedRuns         []queuedRunSummary
	EditingQueuedRunID domain.RunID
	PendingApproval    bool
	PendingInput       bool
}

type composerModel struct {
	theme   Theme
	width   int
	height  int
	focused bool
	input   textarea.Model

	// Interactive popup state (/ commands and @ file mentions)
	popupKind      composerPopupKind
	popupCursor    int
	slashMatches   []slashSpec
	mentionMatches []string
	mentionStart   int
	mentionDismiss string

	// Cached workspace file list for @ mentions
	workspaceRoot  string
	workspaceFiles []string

	// Prompt history recall & draft stash
	history    []string
	historyIdx int
	stashes    []string

	// Cached visual width of left Model+Effort pill for mouse hit-testing
	modelPillWidth int
}

func newComposerModel(theme Theme) composerModel {
	ta := textarea.New()
	ta.Placeholder = "Ask anything. @ files, / commands"
	ta.ShowLineNumbers = false
	ta.CharLimit = 16000
	ta.SetHeight(3)
	ta.SetPromptFunc(2, func(lineIdx int) string {
		if lineIdx == 0 {
			return "❯ "
		}
		return "  "
	})
	ta.FocusedStyle.Prompt = lipgloss.NewStyle().Foreground(theme.Primary).Bold(true)
	ta.BlurredStyle.Prompt = lipgloss.NewStyle().Foreground(theme.TextMuted)
	ta.FocusedStyle.CursorLine = lipgloss.NewStyle()
	ta.BlurredStyle.CursorLine = lipgloss.NewStyle()
	ta.Focus()

	return composerModel{
		theme:      theme,
		focused:    true,
		input:      ta,
		historyIdx: -1,
	}
}

func (c *composerModel) SetSize(width, height int) {
	c.width = max(width, 10)
	c.height = max(height, 4)
	innerW := max(c.width-4, 6)
	c.input.SetWidth(innerW)
	// Outer border (2) + bottom controls strip (1) -> remaining height is textarea.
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

func (c *composerModel) SetWorkspaceRoot(root string) {
	clean := strings.TrimSpace(root)
	if clean == c.workspaceRoot {
		return
	}
	c.workspaceRoot = clean
	c.workspaceFiles = scanWorkspaceFiles(clean, 800)
	c.syncPopup()
}

func (c *composerModel) Value() string {
	return c.input.Value()
}

func (c *composerModel) SetValue(v string) {
	c.input.SetValue(v)
	c.input.CursorEnd()
	c.historyIdx = -1
	c.mentionDismiss = ""
	c.syncPopup()
}

func (c *composerModel) Reset() {
	c.input.Reset()
	c.historyIdx = -1
	c.mentionDismiss = ""
	c.syncPopup()
}

func (c *composerModel) InsertNewline() {
	c.input.InsertRune('\n')
	c.historyIdx = -1
	c.syncPopup()
}

func (c *composerModel) Update(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	prev := c.input.Value()
	c.input, cmd = c.input.Update(msg)
	if c.input.Value() != prev {
		c.historyIdx = -1
		if c.mentionDismiss != "" && !strings.HasSuffix(c.input.Value(), c.mentionDismiss) {
			c.mentionDismiss = ""
		}
		c.syncPopup()
	}
	return cmd
}

func (c *composerModel) RecordPrompt(text string) {
	clean := strings.TrimSpace(text)
	if clean == "" || strings.HasPrefix(clean, "/") {
		return
	}
	if len(c.history) > 0 && c.history[len(c.history)-1] == clean {
		c.historyIdx = -1
		return
	}
	c.history = append(c.history, clean)
	if len(c.history) > 100 {
		c.history = c.history[len(c.history)-100:]
	}
	c.historyIdx = -1
}

func (c *composerModel) SeedHistory(prompts []string) {
	c.history = nil
	for _, p := range prompts {
		c.RecordPrompt(p)
	}
	c.historyIdx = -1
}

func (c *composerModel) CanRecallHistory() bool {
	if len(c.history) == 0 || c.HasPopup() {
		return false
	}
	return strings.TrimSpace(c.input.Value()) == "" || c.historyIdx >= 0
}

func (c *composerModel) RecallHistory(delta int) bool {
	if !c.CanRecallHistory() {
		return false
	}
	if c.historyIdx < 0 {
		if delta >= 0 {
			return false
		}
		c.historyIdx = len(c.history) - 1
		c.input.SetValue(c.history[c.historyIdx])
		c.input.CursorEnd()
		c.syncPopup()
		return true
	}
	next := c.historyIdx + delta
	if next < 0 {
		c.historyIdx = 0
		c.input.SetValue(c.history[0])
		c.input.CursorEnd()
		c.syncPopup()
		return true
	}
	if next >= len(c.history) {
		c.historyIdx = -1
		c.input.Reset()
		c.syncPopup()
		return true
	}
	c.historyIdx = next
	c.input.SetValue(c.history[next])
	c.input.CursorEnd()
	c.syncPopup()
	return true
}

func (c *composerModel) StashOrRestore() (string, bool) {
	cur := strings.TrimSpace(c.input.Value())
	if cur != "" {
		c.stashes = append(c.stashes, c.input.Value())
		if len(c.stashes) > 50 {
			c.stashes = c.stashes[len(c.stashes)-50:]
		}
		c.Reset()
		return "Draft stashed (Ctrl+S to restore)", true
	}
	if len(c.stashes) == 0 {
		return "No stashed drafts", false
	}
	last := c.stashes[len(c.stashes)-1]
	c.stashes = c.stashes[:len(c.stashes)-1]
	c.SetValue(last)
	return "Draft restored", true
}

func (c *composerModel) StashIfNonEmpty() {
	if strings.TrimSpace(c.input.Value()) == "" {
		return
	}
	c.stashes = append(c.stashes, c.input.Value())
	if len(c.stashes) > 50 {
		c.stashes = c.stashes[len(c.stashes)-50:]
	}
	c.Reset()
}

func (c *composerModel) HasPopup() bool {
	return c.popupKind != composerPopupNone
}

func (c *composerModel) DismissPopup() {
	if c.popupKind == composerPopupMention {
		val := c.input.Value()
		if c.mentionStart >= 0 && c.mentionStart < len(val) {
			c.mentionDismiss = val[c.mentionStart:]
		}
	}
	c.popupKind = composerPopupNone
	c.slashMatches = nil
	c.mentionMatches = nil
	c.popupCursor = 0
}

func (c *composerModel) MovePopup(delta int) {
	count := c.popupItemCount()
	if count == 0 {
		return
	}
	c.popupCursor = (c.popupCursor + delta + count) % count
}

func (c *composerModel) popupItemCount() int {
	switch c.popupKind {
	case composerPopupSlash:
		return len(c.slashMatches)
	case composerPopupMention:
		return len(c.mentionMatches)
	default:
		return 0
	}
}

func (c *composerModel) CompletePopup(executeIfReady bool) (completedText string, shouldExecute bool) {
	switch c.popupKind {
	case composerPopupSlash:
		if len(c.slashMatches) == 0 {
			return "", false
		}
		spec := c.slashMatches[clampInt(c.popupCursor, 0, len(c.slashMatches)-1)]
		if executeIfReady && !spec.needsArgs {
			cmdText := "/" + spec.name
			c.Reset()
			return cmdText, true
		}
		next := "/" + spec.name
		if spec.needsArgs {
			next += " "
		}
		c.SetValue(next)
		return next, false

	case composerPopupMention:
		if len(c.mentionMatches) == 0 {
			return "", false
		}
		file := c.mentionMatches[clampInt(c.popupCursor, 0, len(c.mentionMatches)-1)]
		val := c.input.Value()
		start := clampInt(c.mentionStart, 0, len(val))
		next := val[:start] + "@" + file + " "
		c.SetValue(next)
		return next, false
	}
	return "", false
}

func (c *composerModel) syncPopup() {
	val := c.input.Value()
	if specs := matchingSlashSpecs(val); len(specs) > 0 {
		c.popupKind = composerPopupSlash
		c.slashMatches = specs
		c.mentionMatches = nil
		if c.popupCursor >= len(specs) {
			c.popupCursor = 0
		}
		return
	}

	if start, query, ok := extractActiveMention(val); ok {
		token := val[start:]
		if token != c.mentionDismiss {
			matches := matchWorkspaceFiles(c.workspaceFiles, query, 12)
			if len(matches) > 0 {
				c.popupKind = composerPopupMention
				c.mentionStart = start
				c.mentionMatches = matches
				c.slashMatches = nil
				if c.popupCursor >= len(matches) {
					c.popupCursor = 0
				}
				return
			}
		}
	}

	c.popupKind = composerPopupNone
	c.slashMatches = nil
	c.mentionMatches = nil
	c.popupCursor = 0
}

func (c composerModel) PopupHeight() int {
	count := c.popupItemCount()
	if count == 0 {
		return 0
	}
	visible := min(count, 6)
	// Outer border (2) + header (1) + visible rows.
	return visible + 3
}

func (c composerModel) QueuedBarHeight(queued []queuedRunSummary) int {
	if len(queued) == 0 {
		return 0
	}
	return 1
}

func (c composerModel) PopupView(width int) string {
	h := c.PopupHeight()
	if h == 0 || width <= 8 {
		return ""
	}
	innerW := max(width-4, 8)
	var rows []string
	maxVisible := min(c.popupItemCount(), 6)

	switch c.popupKind {
	case composerPopupSlash:
		rows = append(rows, alignLeftRight(
			c.theme.SectionHeader.Render("COMMANDS"),
			c.theme.Subtle.Render("↑↓ select · Tab complete · Enter run"),
			innerW,
		))
		start := scrollWindowStart(c.popupCursor, len(c.slashMatches), maxVisible)
		end := min(start+maxVisible, len(c.slashMatches))
		for i := start; i < end; i++ {
			spec := c.slashMatches[i]
			left := spec.usage
			right := spec.desc
			line := alignLeftRight(left, right, innerW)
			if i == c.popupCursor {
				rows = append(rows, c.theme.PaletteSelected.Padding(0, 0).Render(padRightVisual(truncateString(line, innerW), innerW)))
			} else {
				styled := alignLeftRight(c.theme.Bold.Render(left), c.theme.Muted.Render(right), innerW)
				rows = append(rows, truncateString(styled, innerW))
			}
		}

	case composerPopupMention:
		rows = append(rows, alignLeftRight(
			c.theme.SectionHeader.Render("WORKSPACE FILES"),
			c.theme.Subtle.Render("↑↓ select · Tab/Enter insert"),
			innerW,
		))
		start := scrollWindowStart(c.popupCursor, len(c.mentionMatches), maxVisible)
		end := min(start+maxVisible, len(c.mentionMatches))
		for i := start; i < end; i++ {
			path := "@" + c.mentionMatches[i]
			if i == c.popupCursor {
				rows = append(rows, c.theme.PaletteSelected.Padding(0, 0).Render(padRightVisual(truncateString(path, innerW), innerW)))
			} else {
				rows = append(rows, c.theme.MdFileChip.Render(truncateString(path, innerW)))
			}
		}
	}

	rendered := c.theme.Pane.Padding(0, 1).Width(max(width-2, 6)).Render(strings.Join(rows, "\n"))
	return clampRenderedBox(rendered, width, h)
}

func (c composerModel) QueuedBarView(width int, queued []queuedRunSummary) string {
	if len(queued) == 0 || width <= 8 {
		return ""
	}
	oldest := firstLinePreview(queued[0].Text, max(width/2, 12))
	left := c.theme.PillQueued.Render(fmt.Sprintf("Queued: %d", len(queued)))
	if oldest != "" {
		left += " " + c.theme.Muted.Render(fmt.Sprintf("%q", oldest))
	}
	right := c.theme.Subtle.Render("Alt+S steer · Alt+↑ edit · Alt+X cancel")
	line := alignLeftRight(left, right, max(width-2, 6))
	return c.theme.DiffToolbar.Width(width).Render(truncateString(line, max(width-2, 6)))
}

func (c *composerModel) View(ctx composerRenderCtx) string {
	if c.width <= 4 {
		return ""
	}
	innerW := max(c.width-2, 4)
	contentW := max(innerW-2, 4)

	controlsLine := c.renderControlsStrip(ctx, contentW)

	body := strings.Join([]string{
		c.input.View(),
		controlsLine,
	}, "\n")

	borderStyle := c.theme.Pane
	if c.focused {
		borderStyle = c.theme.PaneFocused
	}
	rendered := borderStyle.Padding(0, 1).Width(innerW).Height(max(c.height-2, 2)).Render(body)
	return clampRenderedBox(rendered, c.width, c.height)
}

type composerPillSpans struct {
	model    paneRect
	perm     paneRect
	plan     paneRect
	worktree paneRect
}

func (c composerModel) buildLeftPills(ctx composerRenderCtx) ([]string, composerPillSpans) {
	var leftParts []string
	var spans composerPillSpans
	curX := 0

	appendPart := func(rendered string) paneRect {
		if len(leftParts) > 0 {
			curX++
		}
		w := visualWidth(rendered)
		rect := paneRect{x: curX, y: 0, w: w, h: 1}
		leftParts = append(leftParts, rendered)
		curX += w
		return rect
	}

	prov := strings.TrimSpace(ctx.ProviderLabel)
	if prov == "" {
		prov = "provider"
	}
	mod := strings.TrimSpace(ctx.ModelLabel)
	if mod == "" {
		mod = "default"
	}
	pillText := fmt.Sprintf("[%s] %s", prov, mod)
	if eff := strings.TrimSpace(ctx.EffortLabel); eff != "" && eff != "default" {
		pillText += " · " + eff
	}
	if ctx.FastMode {
		pillText += " ⚡"
	}
	pillText += " ▾"
	spans.model = appendPart(c.theme.ComposerPill.Render(pillText))

	if ctx.RuntimeMode != "" && ctx.RuntimeMode != ctx.DefaultRuntimeMode {
		spec := permissionSpecForMode(ctx.RuntimeMode)
		if spec.dangerous {
			spans.perm = appendPart(c.theme.ComposerPermWarnPill.Render(spec.label))
		} else {
			spans.perm = appendPart(c.theme.ComposerPillActive.Render(spec.label))
		}
	}

	if ctx.InteractionMode == domain.InteractionModePlan {
		spans.plan = appendPart(c.theme.ComposerPlanPill.Render("Plan"))
	}

	if ctx.DraftMode {
		if ctx.UseWorktree {
			spans.worktree = appendPart(c.theme.PillWorktree.Render("⎇ New worktree"))
		} else {
			spans.worktree = appendPart(c.theme.ComposerPillInactive.Render("Local"))
		}
	}

	if ctx.EditingQueuedRunID != "" {
		appendPart(c.theme.PillQueued.Render("Editing queued"))
	}

	if ctx.PendingApproval {
		appendPart(c.theme.PillApproval.Render("Approval · Ctrl+A"))
	} else if ctx.PendingInput {
		appendPart(c.theme.PillInput.Render("Input · Ctrl+A"))
	}

	return leftParts, spans
}

func (c composerModel) PillSpans(ctx composerRenderCtx) composerPillSpans {
	leftParts, spans := c.buildLeftPills(ctx)
	contentW := max(max(c.width-2, 4)-2, 4)
	leftW := visualWidth(strings.Join(leftParts, " "))
	rightW := visualWidth(c.renderRightAction(ctx))
	budget := composerLeftBudget(contentW, leftW, rightW)

	clipSpan := func(r paneRect) paneRect {
		if r.w <= 0 || r.x >= budget {
			return paneRect{}
		}
		if r.x+r.w > budget {
			r.w = budget - r.x
		}
		return r
	}
	return composerPillSpans{
		model:    clipSpan(spans.model),
		perm:     clipSpan(spans.perm),
		plan:     clipSpan(spans.plan),
		worktree: clipSpan(spans.worktree),
	}
}

func composerLeftBudget(width, leftW, rightW int) int {
	if width <= 0 {
		return 0
	}
	if rightW == 0 {
		return width
	}
	if leftW+1+rightW <= width {
		return min(leftW, width)
	}
	if width < 3 {
		return width
	}
	if rightW <= width-2 {
		return width - rightW - 1
	}
	rightBudget := max(width/2, 1)
	return max(width-min(rightW, rightBudget)-1, 0)
}

func (c composerModel) ModelPillWidth(ctx composerRenderCtx) int {
	return c.PillSpans(ctx).model.w
}

func (c composerModel) renderRightAction(ctx composerRenderCtx) string {
	hasText := strings.TrimSpace(c.input.Value()) != ""
	isRunning := ctx.Shell != nil && ctx.Shell.ActiveRunID != nil

	switch {
	case ctx.PendingApproval && hasText:
		return c.theme.PillApproval.Render("↵ Decline w/ feedback")
	case isRunning && !hasText:
		return c.theme.PillFailed.Render("■ Stop")
	case isRunning && hasText:
		canSteer := ctx.Caps == nil || ctx.Caps.Turns.SupportsActiveSteering
		defaultSteer := ctx.DefaultFollowUp != config.FollowUpBehaviorQueue && canSteer
		if defaultSteer {
			return c.theme.ComposerPillActive.Render("↵ Steer") + " " + c.theme.Subtle.Render("Alt+↵ Queue")
		}
		if canSteer {
			return c.theme.ComposerPillActive.Render("↵ Queue") + " " + c.theme.Subtle.Render("Alt+↵ Steer")
		}
		return c.theme.ComposerPillActive.Render("↵ Queue")
	case hasText:
		return c.theme.OptionActive.Render("↵ Send")
	default:
		return c.theme.Subtle.Render("↵ Send")
	}
}

func (c *composerModel) renderControlsStrip(ctx composerRenderCtx, width int) string {
	leftParts, spans := c.buildLeftPills(ctx)
	c.modelPillWidth = spans.model.w
	left := strings.Join(leftParts, " ")
	return alignLeftRight(left, c.renderRightAction(ctx), width)
}

func extractActiveMention(input string) (int, string, bool) {
	if input == "" {
		return 0, "", false
	}
	idx := len(input) - 1
	for idx >= 0 {
		ch := input[idx]
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
			break
		}
		if ch == '@' {
			if idx == 0 || input[idx-1] == ' ' || input[idx-1] == '\t' || input[idx-1] == '\n' || input[idx-1] == '\r' {
				return idx, input[idx+1:], true
			}
			return 0, "", false
		}
		idx--
	}
	return 0, "", false
}

func scanWorkspaceFiles(root string, limit int) []string {
	if strings.TrimSpace(root) == "" {
		return nil
	}
	var files []string
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if path != root && (name == ".git" || name == "node_modules" || name == "vendor" || name == ".xocode" || name == "dist" || name == "build") {
				return filepath.SkipDir
			}
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return nil
		}
		files = append(files, filepath.ToSlash(rel))
		if len(files) >= limit {
			return fs.SkipAll
		}
		return nil
	})
	sort.Strings(files)
	return files
}

func matchWorkspaceFiles(files []string, query string, limit int) []string {
	if len(files) == 0 {
		return nil
	}
	q := strings.TrimSpace(query)
	if q == "" {
		if len(files) > limit {
			return append([]string(nil), files[:limit]...)
		}
		return append([]string(nil), files...)
	}
	type scored struct {
		path  string
		score int
	}
	var matches []scored
	for _, f := range files {
		if s, ok := fuzzyScore(q, f); ok {
			matches = append(matches, scored{path: f, score: s})
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		return matches[i].path < matches[j].path
	})
	n := min(len(matches), limit)
	out := make([]string, n)
	for i := 0; i < n; i++ {
		out[i] = matches[i].path
	}
	return out
}
