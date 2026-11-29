package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

// inspectorTab selects the active panel inside the right-hand Inspector drawer.
type inspectorTab int

const (
	inspectorTabCheckpoints inspectorTab = iota
	inspectorTabInfo
	inspectorTabSubagents
	inspectorTabWorkflows
)

var inspectorTabLabels = []string{
	"Checkpoints",
	"Info",
	"Subagents",
	"Workflows",
}

// inspectorAction signals an action triggered by the user from inside the Inspector.
type inspectorAction struct {
	loadCheckpointDiff *domain.CheckpointID
	loadThreadDiff     bool
	requestRollback    *domain.Checkpoint
	answerWorkflowAsk  *AnswerWorkflowAskInput
	resumeWorkflow     *domain.WorkflowRunID
}

// inspectorModel manages the right-hand drawer (Checkpoints & Diff, Info, Subagents, Workflows).
type inspectorModel struct {
	theme   Theme
	width   int
	height  int
	focused bool
	tab     inspectorTab

	projection *domain.ThreadProjection
	provider   *provider.ProbeResult
	workflows  []WorkflowOverview

	// Checkpoints & Diff state
	checkpointCursor int
	diffResult       *checkpoint.DiffResult
	diffLoading      bool
	diffErr          string
	diffViewport     viewport.Model

	// Workflows state
	workflowCursor int
	askChoiceIdx   int
}

func newInspectorModel(theme Theme) inspectorModel {
	vp := viewport.New(36, 12)
	vp.MouseWheelEnabled = true
	return inspectorModel{
		theme:        theme,
		tab:          inspectorTabCheckpoints,
		diffViewport: vp,
	}
}

func (in *inspectorModel) SetSize(width, height int) {
	in.width = max(width, 0)
	in.height = max(height, 0)
	in.resizeDiffViewport()
	in.refreshDiffContent()
}

func (in *inspectorModel) SetFocused(focused bool) {
	in.focused = focused
}

func (in *inspectorModel) SetTab(tab inspectorTab) {
	if tab < inspectorTabCheckpoints || tab > inspectorTabWorkflows {
		return
	}
	in.tab = tab
	in.resizeDiffViewport()
	in.refreshDiffContent()
}

func (in *inspectorModel) SetProjection(p *domain.ThreadProjection, prov *provider.ProbeResult) {
	prevThread := domain.ThreadID("")
	if in.projection != nil {
		prevThread = in.projection.Thread.ID
	}
	in.projection = p
	in.provider = prov
	if p == nil || p.Thread.ID != prevThread {
		in.checkpointCursor = 0
		in.diffResult = nil
		in.diffErr = ""
		in.diffLoading = false
	} else if len(p.Checkpoints) > 0 && in.checkpointCursor >= len(p.Checkpoints) {
		in.checkpointCursor = len(p.Checkpoints) - 1
	}
	in.resizeDiffViewport()
	in.refreshDiffContent()
}

func (in *inspectorModel) SetWorkflows(workflows []WorkflowOverview) {
	in.workflows = append([]WorkflowOverview(nil), workflows...)
	if in.workflowCursor >= len(in.workflows) {
		in.workflowCursor = max(len(in.workflows)-1, 0)
	}
	in.askChoiceIdx = 0
}

func (in *inspectorModel) SetDiffLoading(loading bool) {
	in.diffLoading = loading
	if loading {
		in.diffErr = ""
	}
	in.refreshDiffContent()
}

func (in *inspectorModel) SetDiffResult(diff *checkpoint.DiffResult, err error) {
	in.diffLoading = false
	if err != nil {
		in.diffErr = err.Error()
		in.diffResult = nil
	} else {
		in.diffErr = ""
		in.diffResult = diff
	}
	in.refreshDiffContent()
	in.diffViewport.GotoTop()
}

func (in *inspectorModel) SelectedCheckpoint() (domain.Checkpoint, bool) {
	if in.projection == nil || len(in.projection.Checkpoints) == 0 {
		return domain.Checkpoint{}, false
	}
	idx := clampInt(in.checkpointCursor, 0, len(in.projection.Checkpoints)-1)
	return in.projection.Checkpoints[idx], true
}

func (in *inspectorModel) SelectCheckpointByID(id domain.CheckpointID) bool {
	if in.projection == nil {
		return false
	}
	for i, cp := range in.projection.Checkpoints {
		if cp.ID == id {
			in.checkpointCursor = i
			return true
		}
	}
	return false
}

func (in *inspectorModel) Update(msg tea.KeyMsg) (inspectorAction, tea.Cmd) {
	switch msg.String() {
	case "1":
		in.SetTab(inspectorTabCheckpoints)
		return inspectorAction{}, nil
	case "2":
		in.SetTab(inspectorTabInfo)
		return inspectorAction{}, nil
	case "3":
		in.SetTab(inspectorTabSubagents)
		return inspectorAction{}, nil
	case "4":
		in.SetTab(inspectorTabWorkflows)
		return inspectorAction{}, nil
	case "[":
		in.SetTab((in.tab + inspectorTab(len(inspectorTabLabels)) - 1) % inspectorTab(len(inspectorTabLabels)))
		return inspectorAction{}, nil
	case "]":
		in.SetTab((in.tab + 1) % inspectorTab(len(inspectorTabLabels)))
		return inspectorAction{}, nil
	}

	switch in.tab {
	case inspectorTabCheckpoints:
		return in.updateCheckpoints(msg)
	case inspectorTabWorkflows:
		return in.updateWorkflows(msg)
	default:
		return inspectorAction{}, nil
	}
}

func (in *inspectorModel) updateCheckpoints(msg tea.KeyMsg) (inspectorAction, tea.Cmd) {
	switch msg.String() {
	case "up", "k":
		if in.projection != nil && in.checkpointCursor > 0 {
			in.checkpointCursor--
			id := in.projection.Checkpoints[in.checkpointCursor].ID
			return inspectorAction{loadCheckpointDiff: &id}, nil
		}
	case "down", "j":
		if in.projection != nil && in.checkpointCursor < len(in.projection.Checkpoints)-1 {
			in.checkpointCursor++
			id := in.projection.Checkpoints[in.checkpointCursor].ID
			return inspectorAction{loadCheckpointDiff: &id}, nil
		}
	case "enter":
		if cp, ok := in.SelectedCheckpoint(); ok {
			id := cp.ID
			return inspectorAction{loadCheckpointDiff: &id}, nil
		}
	case "t":
		return inspectorAction{loadThreadDiff: true}, nil
	case "r":
		if cp, ok := in.SelectedCheckpoint(); ok {
			return inspectorAction{requestRollback: &cp}, nil
		}
	case "pgdown", "d", "ctrl+d":
		in.diffViewport.HalfPageDown()
	case "pgup", "u", "ctrl+u":
		in.diffViewport.HalfPageUp()
	default:
		var cmd tea.Cmd
		in.diffViewport, cmd = in.diffViewport.Update(msg)
		return inspectorAction{}, cmd
	}
	return inspectorAction{}, nil
}

func (in *inspectorModel) updateWorkflows(msg tea.KeyMsg) (inspectorAction, tea.Cmd) {
	if len(in.workflows) == 0 {
		return inspectorAction{}, nil
	}
	wf := in.workflows[clampInt(in.workflowCursor, 0, len(in.workflows)-1)]
	pendingAsk := firstPendingWorkflowAsk(wf.Asks)

	switch msg.String() {
	case "up", "k":
		if in.workflowCursor > 0 {
			in.workflowCursor--
			in.askChoiceIdx = 0
		}
	case "down", "j":
		if in.workflowCursor < len(in.workflows)-1 {
			in.workflowCursor++
			in.askChoiceIdx = 0
		}
	case "left", "h":
		if pendingAsk != nil && in.askChoiceIdx > 0 {
			in.askChoiceIdx--
		}
	case "right", "l":
		if pendingAsk != nil && in.askChoiceIdx < len(pendingAsk.Choices)-1 {
			in.askChoiceIdx++
		}
	case "enter":
		if pendingAsk != nil {
			choice := "approve"
			if len(pendingAsk.Choices) > 0 {
				idx := clampInt(in.askChoiceIdx, 0, len(pendingAsk.Choices)-1)
				choice = pendingAsk.Choices[idx].Value
				if choice == "" {
					choice = pendingAsk.Choices[idx].Label
				}
			}
			return inspectorAction{
				answerWorkflowAsk: &AnswerWorkflowAskInput{
					RunID:  wf.Run.ID,
					AskID:  pendingAsk.ID,
					Choice: choice,
				},
			}, nil
		}
	case "R":
		id := wf.Run.ID
		return inspectorAction{resumeWorkflow: &id}, nil
	}
	return inspectorAction{}, nil
}

func (in *inspectorModel) resizeDiffViewport() {
	innerW := max(in.width-4, 8)
	innerH := max(in.height-2, 4)
	cpRows := 4
	if in.projection != nil && len(in.projection.Checkpoints) > 0 {
		cpRows = min(len(in.projection.Checkpoints), 5) + 2
	}
	vpH := max(innerH-cpRows-5, 3)
	in.diffViewport.Width = innerW
	in.diffViewport.Height = vpH
}

func (in *inspectorModel) refreshDiffContent() {
	w := max(in.diffViewport.Width-1, 8)
	switch {
	case in.diffLoading:
		in.diffViewport.SetContent(in.theme.Muted.Render("Loading diff..."))
	case in.diffErr != "":
		in.diffViewport.SetContent(in.theme.ErrorCard.Width(w).Render(in.diffErr))
	case in.diffResult == nil:
		in.diffViewport.SetContent(in.theme.Subtle.Render("Select a checkpoint (Enter) or press t for thread diff."))
	default:
		var lines []string
		d := in.diffResult
		lines = append(lines, in.theme.Bold.Render(
			fmt.Sprintf("%d file(s)  +%d  -%d", len(d.Files), d.TotalInsertions, d.TotalDeletions),
		))
		for _, f := range d.Files {
			stat := fmt.Sprintf(" %s %s (+%d -%d)", shortFileStatus(f.Status), f.Path, f.Insertions, f.Deletions)
			lines = append(lines, in.theme.Muted.Render(truncateString(stat, w)))
		}
		if d.Patch != "" {
			lines = append(lines, "")
			lines = append(lines, in.theme.RenderUnifiedDiff(d.Patch, w))
		}
		if d.Truncated {
			lines = append(lines, in.theme.PillWaiting.Render("diff truncated"))
		}
		in.diffViewport.SetContent(strings.Join(lines, "\n"))
	}
}

func (in inspectorModel) View() string {
	if in.width <= 6 || in.height <= 4 {
		return ""
	}
	innerW := max(in.width-2, 6)
	innerH := max(in.height-2, 2)

	// Tab bar
	tabs := make([]string, 0, len(inspectorTabLabels))
	for i, lbl := range inspectorTabLabels {
		short := lbl
		if innerW < 38 && len(short) > 4 {
			short = short[:4]
		}
		if inspectorTab(i) == in.tab {
			tabs = append(tabs, in.theme.TabActive.Render(short))
		} else {
			tabs = append(tabs, in.theme.TabInactive.Render(short))
		}
	}
	tabLine := truncateString(strings.Join(tabs, " "), innerW)

	var body string
	switch in.tab {
	case inspectorTabCheckpoints:
		body = in.viewCheckpoints(innerW, innerH-2)
	case inspectorTabInfo:
		body = in.viewInfo(innerW)
	case inspectorTabSubagents:
		body = in.viewSubagents(innerW)
	case inspectorTabWorkflows:
		body = in.viewWorkflows(innerW)
	}

	full := tabLine + "\n" + body
	lines := strings.Split(full, "\n")
	for len(lines) < innerH {
		lines = append(lines, "")
	}
	if len(lines) > innerH {
		lines = lines[:innerH]
	}

	borderStyle := in.theme.Pane
	if in.focused {
		borderStyle = in.theme.PaneFocused
	}
	return borderStyle.Width(innerW).Height(innerH).Render(strings.Join(lines, "\n"))
}

func (in inspectorModel) viewCheckpoints(innerW, _ int) string {
	if in.projection == nil {
		return in.theme.Muted.Render("No active thread.")
	}
	cps := in.projection.Checkpoints
	var lines []string
	if len(cps) == 0 {
		lines = append(lines, in.theme.Muted.Render("No checkpoints captured yet."))
		lines = append(lines, in.theme.Subtle.Render("Press t to inspect thread diff."))
	} else {
		lines = append(lines, in.theme.SectionHeader.Render(fmt.Sprintf("CHECKPOINTS (%d)", len(cps))))
		start := 0
		maxList := 5
		if in.checkpointCursor >= maxList {
			start = in.checkpointCursor - maxList + 1
		}
		end := min(start+maxList, len(cps))
		for i := start; i < end; i++ {
			cp := cps[i]
			sha := cp.CommitSHA
			if len(sha) > 7 {
				sha = sha[:7]
			}
			label := fmt.Sprintf("#%d %s", cp.OrdinalWithinScope, sha)
			if cp.FilesTotal != nil {
				label += fmt.Sprintf(" (%df +%d/-%d)", cp.FilesTotal.Count, cp.FilesTotal.Additions, cp.FilesTotal.Deletions)
			}
			label = truncateString(label, innerW-2)
			if i == in.checkpointCursor {
				lines = append(lines, in.theme.OptionActive.Width(innerW).Render("▸ "+label))
			} else {
				lines = append(lines, in.theme.Muted.Render("  "+label))
			}
		}
		lines = append(lines, in.theme.Subtle.Render(truncateString("Enter diff · t thread · r rollback · u/d scroll", innerW)))
	}
	lines = append(lines, in.diffViewport.View())
	return strings.Join(lines, "\n")
}

func (in inspectorModel) viewInfo(innerW int) string {
	if in.projection == nil {
		return in.theme.Muted.Render("No active thread.")
	}
	th := in.projection.Thread
	var lines []string
	lines = append(lines, in.theme.SectionHeader.Render("THREAD INFO"))
	lines = append(lines, in.kv("ID", string(th.ID), innerW))
	lines = append(lines, in.kv("Provider", string(th.ProviderInstanceID), innerW))
	lines = append(lines, in.kv("Model", th.ModelSelection.Model, innerW))
	lines = append(lines, in.kv("Runtime", string(th.RuntimeMode), innerW))
	lines = append(lines, in.kv("Interact", string(th.InteractionMode), innerW))
	if th.Branch != "" {
		lines = append(lines, in.kv("Branch", th.Branch, innerW))
	}
	if th.WorktreePath != "" {
		lines = append(lines, in.kv("Worktree", th.WorktreePath, innerW))
	}
	if th.ForkedFrom != nil {
		lines = append(lines, in.kv("Forked", string(th.ForkedFrom.ThreadID), innerW))
	}

	if usage := latestTokenUsage(in.projection); usage != nil {
		lines = append(lines, "")
		lines = append(lines, in.theme.SectionHeader.Render("TOKEN USAGE"))
		usedStr := formatCompactNumber(usage.UsedTokens)
		if usage.MaxTokens != nil && *usage.MaxTokens > 0 {
			usedStr += " / " + formatCompactNumber(*usage.MaxTokens)
		}
		lines = append(lines, in.kv("Context", usedStr, innerW))
		if usage.InputTokens > 0 || usage.OutputTokens > 0 {
			lines = append(lines, in.kv("In / Out", fmt.Sprintf("%s / %s", formatCompactNumber(usage.InputTokens), formatCompactNumber(usage.OutputTokens)), innerW))
		}
		if usage.CachedInputTokens > 0 {
			lines = append(lines, in.kv("Cached", formatCompactNumber(usage.CachedInputTokens), innerW))
		}
		if usage.TotalCostUSD != nil {
			lines = append(lines, in.kv("Cost", fmt.Sprintf("$%.4f", *usage.TotalCostUSD), innerW))
		}
	}

	if caps := in.effectiveCapabilities(); caps != nil {
		lines = append(lines, "")
		lines = append(lines, in.theme.SectionHeader.Render("CAPABILITIES"))
		lines = append(lines, in.kv("Steer", yesNo(caps.Turns.SupportsActiveSteering), innerW))
		lines = append(lines, in.kv("Interrupt", yesNo(caps.Turns.SupportsInterrupt), innerW))
		lines = append(lines, in.kv("Native Fork", yesNo(caps.Threads.CanForkThread), innerW))
		lines = append(lines, in.kv("Rollback", yesNo(caps.CanRollbackWithConversation()), innerW))
		lines = append(lines, in.kv("Plan Mode", yesNo(caps.SupportsInteractionMode(domain.InteractionModePlan)), innerW))
		lines = append(lines, in.kv("Subagents", yesNo(caps.Subagents.SupportsSubagents), innerW))
		if len(caps.RuntimePolicy.SupportedRuntimeModes) > 0 {
			modes := make([]string, 0, len(caps.RuntimePolicy.SupportedRuntimeModes))
			for _, m := range caps.RuntimePolicy.SupportedRuntimeModes {
				modes = append(modes, string(m))
			}
			lines = append(lines, in.kv("Modes", strings.Join(modes, ", "), innerW))
		}
	}

	return strings.Join(lines, "\n")
}

func (in inspectorModel) viewSubagents(innerW int) string {
	if in.projection == nil {
		return in.theme.Muted.Render("No active thread.")
	}
	subs := in.projection.Subagents
	if len(subs) == 0 {
		return in.theme.Muted.Render("No subagents spawned in this thread.")
	}
	var lines []string
	lines = append(lines, in.theme.SectionHeader.Render(fmt.Sprintf("SUBAGENTS (%d)", len(subs))))
	for _, sub := range subs {
		title := sub.Title
		if title == "" {
			title = string(sub.ID)
		}
		lines = append(lines, fmt.Sprintf("%s %s", in.theme.Bold.Render(truncateString(title, max(innerW-14, 8))), in.theme.RenderSubagentStatus(sub.Status)))
		if sub.Model != "" {
			lines = append(lines, in.theme.Subtle.Render("  "+string(sub.ProviderInstanceID)+"/"+sub.Model))
		}
		if sub.Progress != "" {
			lines = append(lines, in.theme.Muted.Render("  "+truncateString(sub.Progress, max(innerW-2, 8))))
		} else if sub.Prompt != "" {
			lines = append(lines, in.theme.Muted.Render("  "+truncateString(sub.Prompt, max(innerW-2, 8))))
		}
		if sub.Result != "" {
			lines = append(lines, in.theme.DiffAdd.Render("  ↳ "+truncateString(sub.Result, max(innerW-4, 8))))
		}
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n")
}

func (in inspectorModel) viewWorkflows(innerW int) string {
	if len(in.workflows) == 0 {
		return in.theme.Muted.Render("No workflows for this project.")
	}
	var lines []string
	lines = append(lines, in.theme.SectionHeader.Render(fmt.Sprintf("WORKFLOWS (%d)", len(in.workflows))))
	for i, wf := range in.workflows {
		prefix := "  "
		if i == in.workflowCursor {
			prefix = "▸ "
		}
		title := wf.Run.Title
		if title == "" {
			title = wf.Run.WorkflowName
		}
		row := prefix + truncateString(title, max(innerW-16, 8)) + " " + in.theme.RenderWorkflowStatus(wf.Run.Status)
		if i == in.workflowCursor {
			lines = append(lines, in.theme.Bold.Render(row))
		} else {
			lines = append(lines, row)
		}
	}

	wf := in.workflows[clampInt(in.workflowCursor, 0, len(in.workflows)-1)]
	lines = append(lines, "")
	lines = append(lines, in.theme.SectionHeader.Render("STEPS"))
	for _, st := range wf.Steps {
		icon := "○"
		switch st.Status {
		case domain.WorkflowStepCompleted:
			icon = in.theme.DiffAdd.Render("✓")
		case domain.WorkflowStepRunning:
			icon = in.theme.DiffHunk.Render("◐")
		case domain.WorkflowStepWaiting:
			icon = in.theme.PillNeedsApproval.Render("?")
		case domain.WorkflowStepFailed:
			icon = in.theme.DiffDel.Render("✖")
		}
		lines = append(lines, truncateString(fmt.Sprintf(" %s %s (%s)", icon, st.Name, st.Kind), innerW))
	}

	if ask := firstPendingWorkflowAsk(wf.Asks); ask != nil {
		lines = append(lines, "")
		lines = append(lines, in.theme.PillNeedsApproval.Render("OPEN ASK: "+ask.StepName))
		lines = append(lines, wrapText(ask.Question, innerW))
		if len(ask.Choices) > 0 {
			choices := make([]string, 0, len(ask.Choices))
			for i, ch := range ask.Choices {
				lbl := ch.Label
				if lbl == "" {
					lbl = ch.Value
				}
				if i == in.askChoiceIdx {
					choices = append(choices, in.theme.OptionActive.Render(lbl))
				} else {
					choices = append(choices, in.theme.OptionNormal.Render(lbl))
				}
			}
			lines = append(lines, strings.Join(choices, " "))
		}
		lines = append(lines, in.theme.Subtle.Render(truncateString("←/→ pick · Enter answer · R resume", innerW)))
	} else {
		lines = append(lines, "")
		lines = append(lines, in.theme.Subtle.Render(truncateString("↑/↓ select · R resume workflow", innerW)))
	}

	return strings.Join(lines, "\n")
}

func (in inspectorModel) kv(label, value string, width int) string {
	valW := max(width-len(label)-3, 6)
	return in.theme.Subtle.Render(label+": ") + in.theme.Bold.Render(truncateString(value, valW))
}

func (in inspectorModel) effectiveCapabilities() *domain.ProviderCapabilities {
	if in.provider != nil {
		caps := in.provider.Capabilities
		return &caps
	}
	if in.projection != nil && len(in.projection.ProviderSessions) > 0 {
		caps := in.projection.ProviderSessions[len(in.projection.ProviderSessions)-1].Capabilities
		return &caps
	}
	return nil
}

func latestTokenUsage(p *domain.ThreadProjection) *domain.TokenUsage {
	if p == nil {
		return nil
	}
	for i := len(p.ProviderTurns) - 1; i >= 0; i-- {
		if p.ProviderTurns[i].TokenUsage != nil {
			return p.ProviderTurns[i].TokenUsage
		}
	}
	for i := len(p.ProviderThreads) - 1; i >= 0; i-- {
		if p.ProviderThreads[i].ContextUsage != nil {
			return p.ProviderThreads[i].ContextUsage
		}
	}
	return nil
}

func firstPendingWorkflowAsk(asks []domain.WorkflowAsk) *domain.WorkflowAsk {
	for i := range asks {
		if asks[i].Status == domain.WorkflowAskPending {
			return &asks[i]
		}
	}
	return nil
}

func shortFileStatus(st checkpoint.FileChangeStatus) string {
	switch st {
	case checkpoint.FileAdded:
		return "A"
	case checkpoint.FileDeleted:
		return "D"
	case checkpoint.FileRenamed:
		return "R"
	case checkpoint.FileCopied:
		return "C"
	default:
		return "M"
	}
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}
