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

type inspectorTab int

const (
	inspectorTabDiff inspectorTab = iota
	inspectorTabDetails
	inspectorTabSubagents
	inspectorTabWorkflows

	inspectorTabCheckpoints = inspectorTabDiff
	inspectorTabInfo        = inspectorTabDetails
)

var inspectorTabLabels = []string{
	"Diff",
	"Details",
	"Subagents",
	"Workflows",
}

type diffSourceMode int

const (
	diffSourceTurn diffSourceMode = iota
	diffSourceUncommitted
	diffSourceBranch
	diffSourceCommits
	diffSourceCount
)

var diffSourceLabels = []string{
	"Turn changes",
	"Uncommitted",
	"Branch vs base",
	"Commits",
}

var diffSourceShortLabels = []string{
	"Turn",
	"Uncomm",
	"Branch",
	"Commits",
}

type inspectorAction struct {
	loadCheckpointDiff *domain.CheckpointID
	loadThreadDiff     bool
	loadUncommitted    bool
	loadBranchDiff     bool
	loadRecentCommits  bool
	loadCommitDiff     string
	loadGitStatus      bool
	toggleMaximize     bool
	requestRollback    *domain.Checkpoint
	answerWorkflowAsk  *AnswerWorkflowAskInput
	resumeWorkflow     *domain.WorkflowRunID
}

type inspectorTabSpan struct {
	tab    inspectorTab
	startX int
	endX   int
}

type inspectorModel struct {
	theme     Theme
	width     int
	height    int
	focused   bool
	maximized bool
	tab       inspectorTab

	projection *domain.ThreadProjection
	provider   *provider.ProbeResult
	workflows  []WorkflowOverview
	gitStatus  *checkpoint.WorkspaceGitStatus
	gitErr     string

	// Diff tab state (4 modes)
	diffSource       diffSourceMode
	checkpointCursor int
	commits          []checkpoint.GitCommitSummary
	commitCursor     int
	diffResult       *checkpoint.DiffResult
	diffLoading      bool
	diffErr          string
	diffViewport     viewport.Model

	// Scrollable viewports for Details, Subagents, Workflows
	detailsViewport   viewport.Model
	subagentsViewport viewport.Model
	workflowsViewport viewport.Model

	// Workflows state
	workflowCursor int
	askChoiceIdx   int
}

func newInspectorModel(theme Theme) inspectorModel {
	newVP := func() viewport.Model {
		vp := viewport.New(36, 12)
		vp.MouseWheelEnabled = true
		return vp
	}
	return inspectorModel{
		theme:             theme,
		tab:               inspectorTabDiff,
		diffSource:        diffSourceTurn,
		diffViewport:      newVP(),
		detailsViewport:   newVP(),
		subagentsViewport: newVP(),
		workflowsViewport: newVP(),
	}
}

func (in *inspectorModel) SetSize(width, height int) {
	in.width = max(width, 0)
	in.height = max(height, 0)
	in.resizeViewports()
	in.refreshAllContents()
}

func (in *inspectorModel) SetFocused(focused bool) {
	in.focused = focused
}

func (in *inspectorModel) SetMaximized(maximized bool) {
	in.maximized = maximized
}

func (in *inspectorModel) SetTab(tab inspectorTab) {
	if tab < inspectorTabDiff || tab > inspectorTabWorkflows {
		return
	}
	in.tab = tab
	in.resizeViewports()
	in.refreshAllContents()
}

func (in *inspectorModel) SetDiffSource(src diffSourceMode) {
	if src < 0 || src >= diffSourceCount {
		return
	}
	in.diffSource = src
	in.resizeViewports()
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
		in.commitCursor = 0
		in.commits = nil
		in.diffResult = nil
		in.diffErr = ""
		in.diffLoading = false
		in.gitStatus = nil
		in.gitErr = ""
	} else if len(p.Checkpoints) > 0 && in.checkpointCursor >= len(p.Checkpoints) {
		in.checkpointCursor = len(p.Checkpoints) - 1
	}
	in.resizeViewports()
	in.refreshAllContents()
}

func (in *inspectorModel) SetGitStatus(status checkpoint.WorkspaceGitStatus, err error) {
	if err != nil {
		in.gitStatus = nil
		in.gitErr = err.Error()
	} else {
		cp := status
		in.gitStatus = &cp
		in.gitErr = ""
	}
	in.refreshDetailsContent()
}

func (in *inspectorModel) SetRecentCommits(commits []checkpoint.GitCommitSummary, err error) {
	if err != nil {
		in.commits = nil
		in.diffErr = err.Error()
		in.diffLoading = false
	} else {
		in.commits = append([]checkpoint.GitCommitSummary(nil), commits...)
		if in.commitCursor >= len(in.commits) {
			in.commitCursor = max(len(in.commits)-1, 0)
		}
	}
	in.resizeViewports()
	in.refreshDiffContent()
}

func (in *inspectorModel) SetWorkflows(workflows []WorkflowOverview) {
	in.workflows = append([]WorkflowOverview(nil), workflows...)
	if in.workflowCursor >= len(in.workflows) {
		in.workflowCursor = max(len(in.workflows)-1, 0)
	}
	in.askChoiceIdx = 0
	in.refreshWorkflowsContent()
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

func (in *inspectorModel) SelectedCommit() (checkpoint.GitCommitSummary, bool) {
	if len(in.commits) == 0 {
		return checkpoint.GitCommitSummary{}, false
	}
	return in.commits[clampInt(in.commitCursor, 0, len(in.commits)-1)], true
}

func (in *inspectorModel) UpdateMouse(msg tea.MouseMsg) tea.Cmd {
	var cmd tea.Cmd
	switch in.tab {
	case inspectorTabDiff:
		in.diffViewport, cmd = in.diffViewport.Update(msg)
	case inspectorTabDetails:
		in.detailsViewport, cmd = in.detailsViewport.Update(msg)
	case inspectorTabSubagents:
		in.subagentsViewport, cmd = in.subagentsViewport.Update(msg)
	case inspectorTabWorkflows:
		in.workflowsViewport, cmd = in.workflowsViewport.Update(msg)
	}
	return cmd
}

func (in *inspectorModel) TabAtRelativeX(relX int) (inspectorTab, bool) {
	_, spans := in.renderTabBar(max(in.width-2, 6))
	contentX := relX - 1
	for _, sp := range spans {
		if contentX >= sp.startX && contentX < sp.endX {
			return sp.tab, true
		}
	}
	return inspectorTabDiff, false
}

func (in *inspectorModel) Update(msg tea.KeyMsg) (inspectorAction, tea.Cmd) {
	switch msg.String() {
	case "1":
		in.SetTab(inspectorTabDiff)
		return in.actionForCurrentDiffSource(), nil
	case "2":
		in.SetTab(inspectorTabDetails)
		return inspectorAction{loadGitStatus: true}, nil
	case "3":
		in.SetTab(inspectorTabSubagents)
		return inspectorAction{}, nil
	case "4":
		in.SetTab(inspectorTabWorkflows)
		return inspectorAction{}, nil
	case "z":
		if in.tab == inspectorTabDiff {
			return inspectorAction{toggleMaximize: true}, nil
		}
	}

	if in.tab != inspectorTabDiff {
		switch msg.String() {
		case "[":
			in.SetTab((in.tab + inspectorTab(len(inspectorTabLabels)) - 1) % inspectorTab(len(inspectorTabLabels)))
			return inspectorAction{}, nil
		case "]":
			in.SetTab((in.tab + 1) % inspectorTab(len(inspectorTabLabels)))
			return inspectorAction{}, nil
		}
	}

	switch in.tab {
	case inspectorTabDiff:
		return in.updateDiffTab(msg)
	case inspectorTabDetails:
		return in.updateScrollViewport(&in.detailsViewport, msg)
	case inspectorTabSubagents:
		return in.updateScrollViewport(&in.subagentsViewport, msg)
	case inspectorTabWorkflows:
		return in.updateWorkflows(msg)
	default:
		return inspectorAction{}, nil
	}
}

func (in *inspectorModel) actionForCurrentDiffSource() inspectorAction {
	switch in.diffSource {
	case diffSourceTurn:
		if cp, ok := in.SelectedCheckpoint(); ok {
			id := cp.ID
			return inspectorAction{loadCheckpointDiff: &id}
		}
		return inspectorAction{loadThreadDiff: true}
	case diffSourceUncommitted:
		return inspectorAction{loadUncommitted: true}
	case diffSourceBranch:
		return inspectorAction{loadBranchDiff: true}
	case diffSourceCommits:
		if len(in.commits) == 0 {
			return inspectorAction{loadRecentCommits: true}
		}
		if c, ok := in.SelectedCommit(); ok {
			return inspectorAction{loadCommitDiff: c.SHA}
		}
		return inspectorAction{loadRecentCommits: true}
	}
	return inspectorAction{}
}

func (in *inspectorModel) updateDiffTab(msg tea.KeyMsg) (inspectorAction, tea.Cmd) {
	switch msg.String() {
	case "s", "]":
		in.SetDiffSource((in.diffSource + 1) % diffSourceCount)
		return in.actionForCurrentDiffSource(), nil
	case "[":
		in.SetDiffSource((in.diffSource + diffSourceCount - 1) % diffSourceCount)
		return in.actionForCurrentDiffSource(), nil
	case "pgdown", "d":
		in.diffViewport.HalfPageDown()
		return inspectorAction{}, nil
	case "pgup", "u", "ctrl+u":
		in.diffViewport.HalfPageUp()
		return inspectorAction{}, nil
	case "g":
		in.diffViewport.GotoTop()
		return inspectorAction{}, nil
	case "G":
		in.diffViewport.GotoBottom()
		return inspectorAction{}, nil
	}

	switch in.diffSource {
	case diffSourceTurn:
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
			return inspectorAction{loadThreadDiff: true}, nil
		case "t":
			return inspectorAction{loadThreadDiff: true}, nil
		case "r":
			if cp, ok := in.SelectedCheckpoint(); ok {
				return inspectorAction{requestRollback: &cp}, nil
			}
		}

	case diffSourceCommits:
		switch msg.String() {
		case "up", "k":
			if in.commitCursor > 0 {
				in.commitCursor--
				return inspectorAction{loadCommitDiff: in.commits[in.commitCursor].SHA}, nil
			}
		case "down", "j":
			if in.commitCursor < len(in.commits)-1 {
				in.commitCursor++
				return inspectorAction{loadCommitDiff: in.commits[in.commitCursor].SHA}, nil
			}
		case "enter":
			if c, ok := in.SelectedCommit(); ok {
				return inspectorAction{loadCommitDiff: c.SHA}, nil
			}
			return inspectorAction{loadRecentCommits: true}, nil
		}

	case diffSourceUncommitted, diffSourceBranch:
		switch msg.String() {
		case "enter":
			return in.actionForCurrentDiffSource(), nil
		}
	}

	var cmd tea.Cmd
	in.diffViewport, cmd = in.diffViewport.Update(msg)
	return inspectorAction{}, cmd
}

func (in *inspectorModel) updateScrollViewport(vp *viewport.Model, msg tea.KeyMsg) (inspectorAction, tea.Cmd) {
	switch msg.String() {
	case "g":
		vp.GotoTop()
		return inspectorAction{}, nil
	case "G":
		vp.GotoBottom()
		return inspectorAction{}, nil
	case "pgdown", "d":
		vp.HalfPageDown()
		return inspectorAction{}, nil
	case "pgup", "u", "ctrl+u":
		vp.HalfPageUp()
		return inspectorAction{}, nil
	}
	var cmd tea.Cmd
	*vp, cmd = vp.Update(msg)
	return inspectorAction{}, cmd
}

func (in *inspectorModel) updateWorkflows(msg tea.KeyMsg) (inspectorAction, tea.Cmd) {
	if len(in.workflows) == 0 {
		return in.updateScrollViewport(&in.workflowsViewport, msg)
	}
	wf := in.workflows[clampInt(in.workflowCursor, 0, len(in.workflows)-1)]
	pendingAsk := firstPendingWorkflowAsk(wf.Asks)

	switch msg.String() {
	case "up", "k":
		if in.workflowCursor > 0 {
			in.workflowCursor--
			in.askChoiceIdx = 0
			in.refreshWorkflowsContent()
		}
	case "down", "j":
		if in.workflowCursor < len(in.workflows)-1 {
			in.workflowCursor++
			in.askChoiceIdx = 0
			in.refreshWorkflowsContent()
		}
	case "left", "h":
		if pendingAsk != nil && in.askChoiceIdx > 0 {
			in.askChoiceIdx--
			in.refreshWorkflowsContent()
		}
	case "right", "l":
		if pendingAsk != nil && in.askChoiceIdx < len(pendingAsk.Choices)-1 {
			in.askChoiceIdx++
			in.refreshWorkflowsContent()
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
	default:
		return in.updateScrollViewport(&in.workflowsViewport, msg)
	}
	return inspectorAction{}, nil
}

func (in *inspectorModel) resizeViewports() {
	innerW := max(in.width-4, 8)
	innerH := max(in.height-2, 4)

	// Diff tab overhead: tab bar (1) + source bar (1) + list header/items + hint line (1).
	listRows := 1
	switch in.diffSource {
	case diffSourceTurn:
		if in.projection != nil && len(in.projection.Checkpoints) > 0 {
			listRows = min(len(in.projection.Checkpoints), 4) + 2
		} else {
			listRows = 2
		}
	case diffSourceCommits:
		if len(in.commits) > 0 {
			listRows = min(len(in.commits), 4) + 2
		} else {
			listRows = 2
		}
	default:
		listRows = 1
	}
	diffVPH := max(innerH-listRows-3, 3)
	in.diffViewport.Width = innerW
	in.diffViewport.Height = diffVPH

	tabVPH := max(innerH-2, 3)
	in.detailsViewport.Width = innerW
	in.detailsViewport.Height = tabVPH
	in.subagentsViewport.Width = innerW
	in.subagentsViewport.Height = tabVPH
	in.workflowsViewport.Width = innerW
	in.workflowsViewport.Height = tabVPH
}

func (in *inspectorModel) refreshAllContents() {
	in.refreshDiffContent()
	in.refreshDetailsContent()
	in.refreshSubagentsContent()
	in.refreshWorkflowsContent()
}

func (in *inspectorModel) refreshDiffContent() {
	w := max(in.diffViewport.Width-1, 8)
	switch {
	case in.diffLoading:
		in.diffViewport.SetContent(in.theme.Muted.Render("Loading diff..."))
	case in.diffErr != "":
		in.diffViewport.SetContent(in.theme.ErrorCard.Width(w).Render(wrapTextPreserveIndent(in.diffErr, max(w-4, 8))))
	case in.diffResult == nil:
		in.diffViewport.SetContent(in.theme.Subtle.Render("Press Enter to load diff · s to switch source · z to maximize."))
	default:
		var lines []string
		d := in.diffResult
		if len(d.Files) == 0 && strings.TrimSpace(d.Patch) == "" {
			in.diffViewport.SetContent(in.theme.Muted.Render("No changes in this view."))
			return
		}
		statHeader := fmt.Sprintf("%d file(s)  %s %s",
			len(d.Files),
			in.theme.DiffAdd.Render(fmt.Sprintf("+%d", d.TotalInsertions)),
			in.theme.DiffDel.Render(fmt.Sprintf("-%d", d.TotalDeletions)),
		)
		lines = append(lines, truncateString(statHeader, w))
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

func (in *inspectorModel) refreshDetailsContent() {
	w := max(in.detailsViewport.Width-1, 8)
	in.detailsViewport.SetContent(in.buildDetailsBody(w))
}

func (in *inspectorModel) refreshSubagentsContent() {
	w := max(in.subagentsViewport.Width-1, 8)
	in.subagentsViewport.SetContent(in.buildSubagentsBody(w))
}

func (in *inspectorModel) refreshWorkflowsContent() {
	w := max(in.workflowsViewport.Width-1, 8)
	in.workflowsViewport.SetContent(in.buildWorkflowsBody(w))
}

func (in inspectorModel) renderTabBar(innerW int) (string, []inspectorTabSpan) {
	tabs := make([]string, 0, len(inspectorTabLabels))
	spans := make([]inspectorTabSpan, 0, len(inspectorTabLabels))
	cursorX := 0
	for i, lbl := range inspectorTabLabels {
		short := lbl
		if innerW < 34 && len(short) > 4 {
			short = short[:4]
		}
		var rendered string
		if inspectorTab(i) == in.tab {
			rendered = in.theme.TabActive.Render(short)
		} else {
			rendered = in.theme.TabInactive.Render(short)
		}
		w := visualWidth(rendered)
		spans = append(spans, inspectorTabSpan{
			tab:    inspectorTab(i),
			startX: cursorX,
			endX:   cursorX + w,
		})
		cursorX += w + 1
		tabs = append(tabs, rendered)
	}
	left := strings.Join(tabs, " ")
	right := ""
	if in.tab == inspectorTabDiff {
		if in.maximized {
			right = in.theme.ComposerPillActive.Render("z restore")
		} else if innerW >= 38 {
			right = in.theme.Subtle.Render("z max")
		}
	}
	return alignLeftRight(left, right, innerW), spans
}

func (in inspectorModel) View() string {
	if in.width <= 6 || in.height <= 4 {
		return ""
	}
	innerW := max(in.width-2, 6)
	innerH := max(in.height-2, 2)

	tabLine, _ := in.renderTabBar(innerW)

	var body string
	switch in.tab {
	case inspectorTabDiff:
		body = in.viewDiffTab(innerW)
	case inspectorTabDetails:
		body = clipLinesToWidth(in.detailsViewport.View(), innerW)
	case inspectorTabSubagents:
		body = clipLinesToWidth(in.subagentsViewport.View(), innerW)
	case inspectorTabWorkflows:
		body = clipLinesToWidth(in.workflowsViewport.View(), innerW)
	}

	full := truncateString(tabLine, innerW) + "\n" + body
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
	rendered := borderStyle.Width(innerW).Height(innerH).Render(strings.Join(lines, "\n"))
	return clampRenderedBox(rendered, in.width, in.height)
}

func (in inspectorModel) renderDiffSourceBar(innerW int) string {
	useShort := innerW < 54
	parts := make([]string, 0, diffSourceCount)
	for i := diffSourceMode(0); i < diffSourceCount; i++ {
		lbl := diffSourceLabels[i]
		if useShort {
			lbl = diffSourceShortLabels[i]
		}
		if i == in.diffSource {
			parts = append(parts, in.theme.DiffSourceTabActive.Render(lbl))
		} else {
			parts = append(parts, in.theme.DiffSourceTab.Render(lbl))
		}
	}
	return truncateString(strings.Join(parts, " "), innerW)
}

func (in inspectorModel) viewDiffTab(innerW int) string {
	var lines []string
	lines = append(lines, in.renderDiffSourceBar(innerW))

	switch in.diffSource {
	case diffSourceTurn:
		if in.projection == nil {
			lines = append(lines, in.theme.Muted.Render("No active thread."))
		} else {
			cps := in.projection.Checkpoints
			if len(cps) == 0 {
				lines = append(lines, in.theme.Muted.Render("No checkpoints yet · s source · t thread diff"))
			} else {
				lines = append(lines, in.theme.SectionHeader.Render(fmt.Sprintf("CHECKPOINTS (%d)", len(cps))))
				maxList := 4
				start := scrollWindowStart(in.checkpointCursor, len(cps), maxList)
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
					label = truncateString(label, max(innerW-4, 6))
					if i == in.checkpointCursor {
						lines = append(lines, in.theme.OptionActive.Width(innerW).Render("▸ "+label))
					} else {
						lines = append(lines, in.theme.Muted.Render("  "+label))
					}
				}
				lines = append(lines, in.theme.Subtle.Render(truncateString("s/[/] source · r Edit from here · t full · z max", innerW)))
			}
		}

	case diffSourceCommits:
		if len(in.commits) == 0 {
			lines = append(lines, in.theme.Muted.Render("No recent commits loaded · Enter refresh"))
		} else {
			lines = append(lines, in.theme.SectionHeader.Render(fmt.Sprintf("COMMITS (%d)", len(in.commits))))
			maxList := 4
			start := scrollWindowStart(in.commitCursor, len(in.commits), maxList)
			end := min(start+maxList, len(in.commits))
			for i := start; i < end; i++ {
				c := in.commits[i]
				label := truncateString(fmt.Sprintf("%s %s", c.ShortSHA, c.Subject), max(innerW-4, 6))
				if i == in.commitCursor {
					lines = append(lines, in.theme.OptionActive.Width(innerW).Render("▸ "+label))
				} else {
					lines = append(lines, in.theme.Muted.Render("  "+label))
				}
			}
			lines = append(lines, in.theme.Subtle.Render(truncateString("↑/↓ commit · s/[/] source · z max", innerW)))
		}

	case diffSourceUncommitted:
		lines = append(lines, in.theme.Subtle.Render(truncateString("Working tree changes · Enter refresh · s/[/] source · z max", innerW)))

	case diffSourceBranch:
		base := "base"
		if in.gitStatus != nil && in.gitStatus.BaseBranch != "" {
			base = in.gitStatus.BaseBranch
		}
		lines = append(lines, in.theme.Subtle.Render(truncateString(fmt.Sprintf("Branch vs %s · Enter refresh · s/[/] source · z max", base), innerW)))
	}

	lines = append(lines, clipLinesToWidth(in.diffViewport.View(), innerW))
	return strings.Join(lines, "\n")
}

func (in inspectorModel) buildDetailsBody(innerW int) string {
	var lines []string

	lines = append(lines, in.theme.SectionHeader.Render("GIT WORKSPACE"))
	if in.gitStatus != nil {
		gs := in.gitStatus
		branch := gs.Branch
		if gs.DetachedHEAD {
			short := gs.HeadCommit
			if len(short) > 7 {
				short = short[:7]
			}
			branch = "detached@" + short
		}
		if branch == "" {
			branch = "(none)"
		}
		lines = append(lines, in.kv("Branch", branch, innerW))
		if gs.BaseBranch != "" {
			lines = append(lines, in.kv("Base", gs.BaseBranch, innerW))
		}
		if gs.Upstream != "" {
			up := fmt.Sprintf("%s (↑%d ↓%d)", gs.Upstream, gs.Ahead, gs.Behind)
			lines = append(lines, in.kv("Upstream", up, innerW))
		}
		dirty := "Clean"
		if gs.UncommittedFiles > 0 {
			dirty = fmt.Sprintf("%d file(s) +%d -%d", gs.UncommittedFiles, gs.Additions, gs.Deletions)
		}
		lines = append(lines, in.kv("Status", dirty, innerW))
		wsKind := "Local checkout"
		if gs.IsWorktree {
			wsKind = "Isolated worktree"
		}
		lines = append(lines, in.kv("Checkout", wsKind, innerW))
	} else if in.gitErr != "" {
		lines = append(lines, in.theme.Subtle.Render(truncateString("Git: "+in.gitErr, innerW)))
	} else {
		lines = append(lines, in.theme.Subtle.Render("Not a git workspace or loading..."))
	}

	if in.projection == nil {
		lines = append(lines, "", in.theme.Muted.Render("No active thread (draft mode)."))
		return strings.Join(lines, "\n")
	}

	th := in.projection.Thread
	lines = append(lines, "", in.theme.SectionHeader.Render("THREAD DETAILS"))
	lines = append(lines, in.kv("ID", string(th.ID), innerW))
	lines = append(lines, in.kv("Provider", string(th.ProviderInstanceID), innerW))
	lines = append(lines, in.kv("Model", th.ModelSelection.Model, innerW))
	if eff := extractEffortFromOptions(th.ModelSelection.Options); eff != "" {
		lines = append(lines, in.kv("Effort", eff, innerW))
	}
	if isFastModeEnabled(th.ModelSelection.Options) {
		lines = append(lines, in.kv("Speed", "⚡ Fast", innerW))
	}
	lines = append(lines, in.kv("Permissions", permissionSpecForMode(th.RuntimeMode).label, innerW))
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
		lines = append(lines, "", in.theme.SectionHeader.Render("TOKEN USAGE"))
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
		lines = append(lines, "", in.theme.SectionHeader.Render("CAPABILITIES"))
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

func (in inspectorModel) buildSubagentsBody(innerW int) string {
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
		lines = append(lines, alignLeftRight(
			in.theme.Bold.Render(truncateString(title, max(innerW-14, 8))),
			in.theme.RenderSubagentStatus(sub.Status),
			innerW,
		))
		if sub.Model != "" {
			lines = append(lines, in.theme.Subtle.Render(truncateString("  "+string(sub.ProviderInstanceID)+"/"+sub.Model, innerW)))
		}
		if sub.Progress != "" {
			lines = append(lines, in.theme.Muted.Render(truncateString("  "+sub.Progress, innerW)))
		} else if sub.Prompt != "" {
			lines = append(lines, in.theme.Muted.Render(truncateString("  "+sub.Prompt, innerW)))
		}
		if sub.Result != "" {
			lines = append(lines, in.theme.DiffAdd.Render(truncateString("  ↳ "+sub.Result, innerW)))
		}
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n")
}

func (in inspectorModel) buildWorkflowsBody(innerW int) string {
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
		left := prefix + truncateString(title, max(innerW-14, 8))
		if i == in.workflowCursor {
			left = in.theme.Bold.Render(left)
		}
		lines = append(lines, alignLeftRight(left, in.theme.RenderWorkflowStatus(wf.Run.Status), innerW))
	}

	wf := in.workflows[clampInt(in.workflowCursor, 0, len(in.workflows)-1)]
	lines = append(lines, "", in.theme.SectionHeader.Render("STEPS"))
	for _, st := range wf.Steps {
		icon := "○"
		switch st.Status {
		case domain.WorkflowStepCompleted:
			icon = in.theme.DiffAdd.Render("✓")
		case domain.WorkflowStepRunning:
			icon = in.theme.DiffHunk.Render("◐")
		case domain.WorkflowStepWaiting:
			icon = in.theme.PillApproval.Render("?")
		case domain.WorkflowStepFailed:
			icon = in.theme.DiffDel.Render("✖")
		}
		lines = append(lines, truncateString(fmt.Sprintf(" %s %s (%s)", icon, st.Name, st.Kind), innerW))
	}

	if ask := firstPendingWorkflowAsk(wf.Asks); ask != nil {
		lines = append(lines, "", in.theme.PillApproval.Render("OPEN ASK: "+ask.StepName))
		lines = append(lines, wrapTextPreserveIndent(ask.Question, innerW))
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
			lines = append(lines, truncateString(strings.Join(choices, " "), innerW))
		}
		lines = append(lines, in.theme.Subtle.Render(truncateString("←/→ pick · Enter answer · R resume", innerW)))
	} else {
		lines = append(lines, "", in.theme.Subtle.Render(truncateString("↑/↓ select · R resume workflow", innerW)))
	}

	return strings.Join(lines, "\n")
}

func (in inspectorModel) kv(label, value string, width int) string {
	valW := max(width-len(label)-3, 6)
	return truncateString(in.theme.Subtle.Render(label+": ")+in.theme.Bold.Render(truncateString(value, valW)), width)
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

func extractEffortFromOptions(opts map[string]any) string {
	if len(opts) == 0 {
		return ""
	}
	for _, k := range []string{"reasoningEffort", "effort"} {
		if v, ok := opts[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func isFastModeEnabled(opts map[string]any) bool {
	if len(opts) == 0 {
		return false
	}
	if b, ok := opts["fastMode"].(bool); ok && b {
		return true
	}
	if s, ok := opts["serviceTier"].(string); ok {
		low := strings.ToLower(strings.TrimSpace(s))
		return low == "fast" || low == "priority" || low == "ultrafast"
	}
	return false
}
