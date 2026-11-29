package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/tyk-swe/xocode/internal/domain"
)

const planImplementationPromptPrefix = "PLEASE IMPLEMENT THIS PLAN:\n"

type requestAction struct {
	submit  *RespondRuntimeRequestInput
	dismiss *domain.RuntimeRequestID
}

type timelinePlanActionKind int

const (
	planActionNone timelinePlanActionKind = iota
	planActionImplement
	planActionImplementWorktree
	planActionRefine
)

type timelineAction struct {
	openCheckpointDiff *domain.CheckpointID
	openThreadDiff     bool
	planAction         timelinePlanActionKind
	planMarkdown       string
}

type runtimeRequestWidget struct {
	theme     Theme
	requestID domain.RuntimeRequestID
	request   *domain.RuntimeRequest

	options         []domain.ApprovalOption
	optionIdx       int
	editingFeedback bool
	feedbackInput   textinput.Model

	questionIdx   int
	optionCursors map[string]int
	selectedMulti map[string]map[int]bool
	selectedOne   map[string]int
	customInputs  map[string]textinput.Model
	editingCustom bool
}

func newRuntimeRequestWidget(theme Theme) runtimeRequestWidget {
	fi := textinput.New()
	fi.Placeholder = "Optional feedback for the agent..."
	fi.Prompt = "Feedback: "
	fi.CharLimit = 500
	return runtimeRequestWidget{
		theme:         theme,
		feedbackInput: fi,
		optionCursors: make(map[string]int),
		selectedMulti: make(map[string]map[int]bool),
		selectedOne:   make(map[string]int),
		customInputs:  make(map[string]textinput.Model),
	}
}

func (w *runtimeRequestWidget) Sync(req *domain.RuntimeRequest) {
	if req == nil {
		w.request = nil
		w.requestID = ""
		w.editingFeedback = false
		w.editingCustom = false
		w.feedbackInput.Blur()
		return
	}
	if w.requestID == req.ID {
		w.request = req
		return
	}

	w.request = req
	w.requestID = req.ID
	w.optionIdx = 0
	w.editingFeedback = false
	w.feedbackInput.SetValue("")
	w.feedbackInput.Blur()

	if len(req.Options) > 0 {
		w.options = append([]domain.ApprovalOption(nil), req.Options...)
	} else {
		w.options = []domain.ApprovalOption{
			{Decision: domain.ApprovalAccept, Label: "Allow once"},
			{Decision: domain.ApprovalAcceptForSession, Label: "Allow session"},
			{Decision: domain.ApprovalDecline, Label: "Deny"},
			{Decision: domain.ApprovalCancel, Label: "Cancel"},
		}
	}

	w.questionIdx = 0
	w.optionCursors = make(map[string]int)
	w.selectedMulti = make(map[string]map[int]bool)
	w.selectedOne = make(map[string]int)
	w.customInputs = make(map[string]textinput.Model)
	w.editingCustom = false

	for _, q := range req.Questions {
		w.optionCursors[q.ID] = 0
		w.selectedOne[q.ID] = 0
		w.selectedMulti[q.ID] = make(map[int]bool)
		ci := textinput.New()
		ci.Placeholder = "Type custom answer..."
		ci.Prompt = "> "
		ci.CharLimit = 1000
		if q.InitialAnswer != "" {
			ci.SetValue(q.InitialAnswer)
		}
		w.customInputs[q.ID] = ci
	}
	if req.Kind == domain.RequestKindUserInput && len(req.Questions) > 0 && len(req.Questions[0].Options) == 0 {
		w.editingCustom = true
		ci := w.customInputs[req.Questions[0].ID]
		ci.Focus()
		w.customInputs[req.Questions[0].ID] = ci
	}
}

func (w *runtimeRequestWidget) HasPending() bool {
	return w.request != nil && w.request.Status == domain.RuntimeRequestPending
}

func (w *runtimeRequestWidget) IsPendingApproval() bool {
	return w.HasPending() && w.request.Kind != domain.RequestKindUserInput
}

func (w *runtimeRequestWidget) IsPendingQuestion() bool {
	return w.HasPending() && w.request.Kind == domain.RequestKindUserInput
}

func (w *runtimeRequestWidget) IsTyping() bool {
	return w.editingFeedback || w.editingCustom
}

func (w *runtimeRequestWidget) Update(msg tea.KeyMsg) (requestAction, tea.Cmd) {
	if !w.HasPending() {
		return requestAction{}, nil
	}
	if w.request.Kind == domain.RequestKindUserInput {
		return w.updateQuestion(msg)
	}
	return w.updateApproval(msg)
}

func (w *runtimeRequestWidget) updateApproval(msg tea.KeyMsg) (requestAction, tea.Cmd) {
	if w.editingFeedback {
		switch msg.String() {
		case "esc":
			w.editingFeedback = false
			w.feedbackInput.Blur()
			return requestAction{}, nil
		case "enter":
			w.editingFeedback = false
			w.feedbackInput.Blur()
			return w.buildApprovalSubmit(), nil
		default:
			var cmd tea.Cmd
			w.feedbackInput, cmd = w.feedbackInput.Update(msg)
			return requestAction{}, cmd
		}
	}

	switch msg.String() {
	case "left", "h", "up", "k":
		if w.optionIdx > 0 {
			w.optionIdx--
		}
	case "right", "l", "down", "j":
		if w.optionIdx < len(w.options)-1 {
			w.optionIdx++
		}
	case "1", "2", "3", "4", "5", "6", "7", "8", "9":
		idx := int(msg.String()[0] - '1')
		if idx >= 0 && idx < len(w.options) {
			w.optionIdx = idx
		}
	case "f":
		w.editingFeedback = true
		return requestAction{}, w.feedbackInput.Focus()
	case "d":
		dec := domain.ApprovalDecline
		return requestAction{
			submit: &RespondRuntimeRequestInput{
				ThreadID:  w.request.ThreadID,
				RequestID: w.request.ID,
				Decision:  &dec,
				Feedback:  strings.TrimSpace(w.feedbackInput.Value()),
			},
		}, nil
	case "enter":
		return w.buildApprovalSubmit(), nil
	case "esc":
		id := w.request.ID
		return requestAction{dismiss: &id}, nil
	}
	return requestAction{}, nil
}

func (w *runtimeRequestWidget) buildApprovalSubmit() requestAction {
	if w.request == nil || len(w.options) == 0 {
		return requestAction{}
	}
	idx := clampInt(w.optionIdx, 0, len(w.options)-1)
	dec := w.options[idx].Decision
	return requestAction{
		submit: &RespondRuntimeRequestInput{
			ThreadID:  w.request.ThreadID,
			RequestID: w.request.ID,
			Decision:  &dec,
			Feedback:  strings.TrimSpace(w.feedbackInput.Value()),
		},
	}
}

func (w *runtimeRequestWidget) updateQuestion(msg tea.KeyMsg) (requestAction, tea.Cmd) {
	if len(w.request.Questions) == 0 {
		if msg.String() == "enter" {
			return requestAction{
				submit: &RespondRuntimeRequestInput{
					ThreadID:  w.request.ThreadID,
					RequestID: w.request.ID,
					Answers:   domain.UserInputAnswers{},
				},
			}, nil
		}
		if msg.String() == "esc" {
			id := w.request.ID
			return requestAction{dismiss: &id}, nil
		}
		return requestAction{}, nil
	}

	q := w.request.Questions[clampInt(w.questionIdx, 0, len(w.request.Questions)-1)]

	if w.editingCustom {
		switch msg.String() {
		case "esc":
			if len(q.Options) > 0 {
				w.editingCustom = false
				ci := w.customInputs[q.ID]
				ci.Blur()
				w.customInputs[q.ID] = ci
				return requestAction{}, nil
			}
			id := w.request.ID
			return requestAction{dismiss: &id}, nil
		case "enter":
			if w.questionIdx < len(w.request.Questions)-1 {
				w.advanceQuestion(1)
				return requestAction{}, nil
			}
			return w.buildQuestionSubmit(), nil
		case "tab":
			if len(w.request.Questions) > 1 {
				w.advanceQuestion(1)
				return requestAction{}, nil
			}
		default:
			ci := w.customInputs[q.ID]
			var cmd tea.Cmd
			ci, cmd = ci.Update(msg)
			w.customInputs[q.ID] = ci
			return requestAction{}, cmd
		}
	}

	switch msg.String() {
	case "up", "k", "left", "h":
		if cur := w.optionCursors[q.ID]; cur > 0 {
			w.optionCursors[q.ID] = cur - 1
			if !q.MultiSelect {
				w.selectedOne[q.ID] = cur - 1
			}
		}
	case "down", "j", "right", "l":
		if cur := w.optionCursors[q.ID]; cur < len(q.Options)-1 {
			w.optionCursors[q.ID] = cur + 1
			if !q.MultiSelect {
				w.selectedOne[q.ID] = cur + 1
			}
		}
	case "1", "2", "3", "4", "5", "6", "7", "8", "9":
		idx := int(msg.String()[0] - '1')
		if idx >= 0 && idx < len(q.Options) {
			w.optionCursors[q.ID] = idx
			if q.MultiSelect {
				w.selectedMulti[q.ID][idx] = !w.selectedMulti[q.ID][idx]
			} else {
				w.selectedOne[q.ID] = idx
				if w.questionIdx < len(w.request.Questions)-1 {
					w.advanceQuestion(1)
				}
			}
		}
	case " ":
		cur := w.optionCursors[q.ID]
		if q.MultiSelect {
			w.selectedMulti[q.ID][cur] = !w.selectedMulti[q.ID][cur]
		} else {
			w.selectedOne[q.ID] = cur
		}
	case "c":
		if q.AllowCustomAnswer || len(q.Options) == 0 {
			w.editingCustom = true
			ci := w.customInputs[q.ID]
			cmd := ci.Focus()
			w.customInputs[q.ID] = ci
			return requestAction{}, cmd
		}
	case "tab":
		if len(w.request.Questions) > 1 {
			w.advanceQuestion(1)
		}
	case "shift+tab":
		if len(w.request.Questions) > 1 {
			w.advanceQuestion(-1)
		}
	case "ctrl+enter":
		return w.buildQuestionSubmit(), nil
	case "enter":
		if w.questionIdx < len(w.request.Questions)-1 {
			w.advanceQuestion(1)
			return requestAction{}, nil
		}
		return w.buildQuestionSubmit(), nil
	case "esc":
		id := w.request.ID
		return requestAction{dismiss: &id}, nil
	}
	return requestAction{}, nil
}

func (w *runtimeRequestWidget) advanceQuestion(delta int) {
	if len(w.request.Questions) == 0 {
		return
	}
	prev := w.request.Questions[w.questionIdx]
	ci := w.customInputs[prev.ID]
	ci.Blur()
	w.customInputs[prev.ID] = ci
	w.editingCustom = false

	next := (w.questionIdx + delta + len(w.request.Questions)) % len(w.request.Questions)
	w.questionIdx = next
	q := w.request.Questions[next]
	if len(q.Options) == 0 {
		w.editingCustom = true
		nci := w.customInputs[q.ID]
		nci.Focus()
		w.customInputs[q.ID] = nci
	}
}

func (w *runtimeRequestWidget) buildQuestionSubmit() requestAction {
	answers := make(domain.UserInputAnswers, len(w.request.Questions))
	for _, q := range w.request.Questions {
		custom := strings.TrimSpace(w.customInputs[q.ID].Value())
		if custom != "" && (len(q.Options) == 0 || q.AllowCustomAnswer) {
			answers[q.ID] = custom
			continue
		}
		if q.MultiSelect {
			var vals []string
			for i, opt := range q.Options {
				if w.selectedMulti[q.ID][i] {
					val := opt.Value
					if val == "" {
						val = opt.Label
					}
					vals = append(vals, val)
				}
			}
			if len(vals) == 0 && len(q.Options) > 0 {
				idx := clampInt(w.optionCursors[q.ID], 0, len(q.Options)-1)
				val := q.Options[idx].Value
				if val == "" {
					val = q.Options[idx].Label
				}
				vals = append(vals, val)
			}
			answers[q.ID] = vals
		} else if len(q.Options) > 0 {
			idx := clampInt(w.selectedOne[q.ID], 0, len(q.Options)-1)
			val := q.Options[idx].Value
			if val == "" {
				val = q.Options[idx].Label
			}
			answers[q.ID] = val
		} else {
			answers[q.ID] = custom
		}
	}
	return requestAction{
		submit: &RespondRuntimeRequestInput{
			ThreadID:  w.request.ThreadID,
			RequestID: w.request.ID,
			Answers:   answers,
		},
	}
}

func (w runtimeRequestWidget) View(width int, focused bool) string {
	if !w.HasPending() || width <= 8 {
		return ""
	}
	innerW := max(width-6, 12)
	if w.request.Kind == domain.RequestKindUserInput {
		return clipLinesToWidth(w.viewQuestion(innerW, focused), width)
	}
	return clipLinesToWidth(w.viewApproval(innerW, focused), width)
}

func (w runtimeRequestWidget) viewApproval(innerW int, focused bool) string {
	req := w.request
	title := fmt.Sprintf("APPROVAL REQUIRED (%s)", req.Kind)
	if focused {
		title += " · ACTIVE"
	}
	var lines []string
	lines = append(lines, truncateString(w.theme.PillApproval.Render(title), innerW))
	if req.Prompt != "" {
		lines = append(lines, w.theme.Bold.Render(wrapTextPreserveIndent(req.Prompt, innerW)))
	}
	if req.Reason != "" {
		lines = append(lines, w.theme.Muted.Render(wrapTextPreserveIndent(req.Reason, innerW)))
	}

	optStrs := make([]string, 0, len(w.options))
	for i, opt := range w.options {
		label := fmt.Sprintf("[%d] %s", i+1, opt.Label)
		switch {
		case i == w.optionIdx && (opt.Decision == domain.ApprovalDecline || opt.Decision == domain.ApprovalCancel):
			optStrs = append(optStrs, w.theme.OptionDanger.Render(label))
		case i == w.optionIdx:
			optStrs = append(optStrs, w.theme.OptionActive.Render(label))
		default:
			optStrs = append(optStrs, w.theme.OptionNormal.Render(label))
		}
	}
	lines = append(lines, truncateString(strings.Join(optStrs, " "), innerW))

	if w.editingFeedback || w.feedbackInput.Value() != "" {
		w.feedbackInput.Width = max(innerW-12, 10)
		lines = append(lines, truncateString(w.feedbackInput.View(), innerW))
	}

	hint := "←/→/1-9 select · Enter confirm · f feedback · d deny · Esc dismiss"
	if !focused {
		hint = "Ctrl+A to focus approval · or type in composer to decline with feedback"
	}
	lines = append(lines, w.theme.Subtle.Render(truncateString(hint, innerW)))

	return w.theme.ApprovalCard.Width(innerW + 2).Render(strings.Join(lines, "\n"))
}

func (w runtimeRequestWidget) viewQuestion(innerW int, focused bool) string {
	req := w.request
	var lines []string
	header := "AGENT QUESTION"
	if len(req.Questions) > 1 {
		header = fmt.Sprintf("AGENT QUESTION (%d/%d)", w.questionIdx+1, len(req.Questions))
	}
	if focused {
		header += " · ACTIVE"
	}
	lines = append(lines, truncateString(w.theme.PillInput.Render(header), innerW))
	if req.Prompt != "" {
		lines = append(lines, w.theme.Muted.Render(wrapTextPreserveIndent(req.Prompt, innerW)))
	}

	if len(req.Questions) > 0 {
		q := req.Questions[clampInt(w.questionIdx, 0, len(req.Questions)-1)]
		if q.Header != "" {
			lines = append(lines, w.theme.SectionHeader.Render(truncateString(q.Header, innerW)))
		}
		lines = append(lines, w.theme.Bold.Render(wrapTextPreserveIndent(q.Question, innerW)))

		cur := w.optionCursors[q.ID]
		for i, opt := range q.Options {
			marker := "○"
			if q.MultiSelect {
				if w.selectedMulti[q.ID][i] {
					marker = "[x]"
				} else {
					marker = "[ ]"
				}
			} else if w.selectedOne[q.ID] == i {
				marker = "●"
			}
			leftText := fmt.Sprintf("%s %s", marker, opt.Label)
			if opt.Description != "" {
				leftText += " · " + opt.Description
			}
			keycap := ""
			if i < 9 {
				keycap = fmt.Sprintf("[%d]", i+1)
			}
			row := alignLeftRight(leftText, keycap, max(innerW-2, 8))
			if i == cur && !w.editingCustom {
				lines = append(lines, w.theme.OptionActive.Render(row))
			} else {
				lines = append(lines, w.theme.OptionNormal.Render(row))
			}
		}

		if q.AllowCustomAnswer || len(q.Options) == 0 || w.editingCustom {
			ci := w.customInputs[q.ID]
			ci.Width = max(innerW-6, 10)
			lines = append(lines, truncateString(ci.View(), innerW))
		}
	}

	hint := "1-9 instant pick · ↑/↓ choose · Space toggle · c custom · Enter submit · Esc dismiss"
	if len(req.Questions) > 1 {
		hint = "1-9 pick & advance · ↑/↓ choose · Tab next Q · c custom · Enter submit"
	}
	if !focused {
		hint = "Press Ctrl+A or Tab to answer question"
	}
	lines = append(lines, w.theme.Subtle.Render(truncateString(hint, innerW)))

	return w.theme.QuestionCard.Width(innerW + 2).Render(strings.Join(lines, "\n"))
}

type timelineEntryKind int

const (
	timelineEntryWorkGroup timelineEntryKind = iota
	timelineEntryTurnDiff
	timelineEntryPlan
)

type timelineEntry struct {
	kind         timelineEntryKind
	itemID       domain.TurnItemID
	checkpointID domain.CheckpointID
	planKey      string
	planMarkdown string
	lineOffset   int
}

type timelineModel struct {
	theme          Theme
	width          int
	height         int
	focused        bool
	requestFocused bool

	draftMode     bool
	draftProject  string
	draftWorktree bool
	draftModel    string

	viewport         viewport.Model
	spinner          spinner.Model
	projection       *domain.ThreadProjection
	expandAllTools   bool
	expandedTools    map[domain.TurnItemID]bool
	expandedPlans    map[string]bool
	requestWidget    runtimeRequestWidget
	entries          []timelineEntry
	selectedEntryIdx int
	actionablePlanMD string
}

func newTimelineModel(theme Theme) timelineModel {
	vp := viewport.New(60, 20)
	vp.MouseWheelEnabled = true

	sp := spinner.New()
	sp.Spinner = spinner.MiniDot
	sp.Style = lipgloss.NewStyle().Foreground(theme.Accent)

	return timelineModel{
		theme:            theme,
		viewport:         vp,
		spinner:          sp,
		expandedTools:    make(map[domain.TurnItemID]bool),
		expandedPlans:    make(map[string]bool),
		requestWidget:    newRuntimeRequestWidget(theme),
		selectedEntryIdx: -1,
	}
}

func (t *timelineModel) SetSize(width, height int) {
	t.width = max(width, 10)
	t.height = max(height, 6)
	t.resizeViewport()
	t.refreshContent(false)
}

func (t *timelineModel) SetFocused(focused bool, requestFocused bool) {
	t.focused = focused
	t.requestFocused = requestFocused
	if focused && t.selectedEntryIdx < 0 && len(t.entries) > 0 {
		t.selectedEntryIdx = len(t.entries) - 1
	}
	t.refreshContent(false)
}

func (t *timelineModel) SetDraftContext(active bool, projectName string, useWorktree bool, modelSummary string) {
	changed := t.draftMode != active || t.draftProject != projectName || t.draftWorktree != useWorktree || t.draftModel != modelSummary
	t.draftMode = active
	t.draftProject = projectName
	t.draftWorktree = useWorktree
	t.draftModel = modelSummary
	if active {
		t.projection = nil
		t.requestWidget.Sync(nil)
		t.entries = nil
		t.selectedEntryIdx = -1
		t.actionablePlanMD = ""
	}
	if changed {
		t.resizeViewport()
		t.refreshContent(false)
	}
}

func (t *timelineModel) SetProjection(p *domain.ThreadProjection) {
	wasAtBottom := t.viewport.AtBottom() || t.projection == nil || (p != nil && t.projection.Thread.ID != p.Thread.ID)
	threadChanged := p != nil && (t.projection == nil || t.projection.Thread.ID != p.Thread.ID)
	t.projection = p
	if p != nil {
		t.draftMode = false
	}
	if threadChanged {
		t.selectedEntryIdx = -1
	}
	t.requestWidget.Sync(t.PendingRequest())
	t.resizeViewport()
	t.refreshContent(wasAtBottom)
}

func (t *timelineModel) HasActiveRun() bool {
	if t.projection == nil {
		return false
	}
	sh := domain.BuildThreadShell(*t.projection)
	return sh.ActiveRunID != nil || sh.Status == domain.ShellStatusRunning || sh.Status == domain.ShellStatusStarting || sh.Status == domain.ShellStatusPreparing
}

func (t *timelineModel) SpinnerTick() tea.Cmd {
	return t.spinner.Tick
}

func (t *timelineModel) UpdateSpinner(msg spinner.TickMsg) tea.Cmd {
	var cmd tea.Cmd
	t.spinner, cmd = t.spinner.Update(msg)
	if t.HasActiveRun() {
		wasBottom := t.viewport.AtBottom()
		t.refreshContent(wasBottom)
		return cmd
	}
	return nil
}

func (t *timelineModel) PendingRequest() *domain.RuntimeRequest {
	if t.projection == nil {
		return nil
	}
	for i := range t.projection.RuntimeRequests {
		if t.projection.RuntimeRequests[i].Status == domain.RuntimeRequestPending {
			return &t.projection.RuntimeRequests[i]
		}
	}
	return nil
}

func (t *timelineModel) ToggleExpandTools() bool {
	t.expandAllTools = !t.expandAllTools
	t.expandedTools = make(map[domain.TurnItemID]bool)
	t.refreshContent(false)
	return t.expandAllTools
}

func (t *timelineModel) ToggleToolItem(id domain.TurnItemID) {
	cur := t.isToolExpanded(id)
	t.expandedTools[id] = !cur
	t.refreshContent(false)
}

func (t *timelineModel) isToolExpanded(id domain.TurnItemID) bool {
	if v, ok := t.expandedTools[id]; ok {
		return v
	}
	return t.expandAllTools
}

func (t *timelineModel) HasActionablePlan() bool {
	return strings.TrimSpace(t.actionablePlanMD) != ""
}

func (t *timelineModel) HandleKey(msg tea.KeyMsg) (timelineAction, tea.Cmd) {
	key := msg.String()
	switch key {
	case "g":
		t.viewport.GotoTop()
		return timelineAction{}, nil
	case "G":
		t.viewport.GotoBottom()
		return timelineAction{}, nil
	case "n":
		if len(t.entries) > 0 {
			if t.selectedEntryIdx < 0 {
				t.selectedEntryIdx = 0
			} else {
				t.selectedEntryIdx = (t.selectedEntryIdx + 1) % len(t.entries)
			}
			t.refreshContent(false)
			t.scrollSelectedEntryIntoView()
		}
		return timelineAction{}, nil
	case "p":
		if len(t.entries) > 0 {
			if t.selectedEntryIdx < 0 {
				t.selectedEntryIdx = len(t.entries) - 1
			} else {
				t.selectedEntryIdx = (t.selectedEntryIdx + len(t.entries) - 1) % len(t.entries)
			}
			t.refreshContent(false)
			t.scrollSelectedEntryIntoView()
		}
		return timelineAction{}, nil
	case "j":
		if len(t.entries) > 0 {
			if t.selectedEntryIdx < 0 {
				t.selectedEntryIdx = 0
			} else if t.selectedEntryIdx < len(t.entries)-1 {
				t.selectedEntryIdx++
			}
			t.refreshContent(false)
		}
		t.viewport.LineDown(1)
		return timelineAction{}, nil
	case "k":
		if len(t.entries) > 0 {
			if t.selectedEntryIdx < 0 {
				t.selectedEntryIdx = len(t.entries) - 1
			} else if t.selectedEntryIdx > 0 {
				t.selectedEntryIdx--
			}
			t.refreshContent(false)
		}
		t.viewport.LineUp(1)
		return timelineAction{}, nil
	case "enter":
		if t.selectedEntryIdx >= 0 && t.selectedEntryIdx < len(t.entries) {
			entry := t.entries[t.selectedEntryIdx]
			switch entry.kind {
			case timelineEntryWorkGroup:
				t.ToggleToolItem(entry.itemID)
				return timelineAction{}, nil
			case timelineEntryTurnDiff:
				if entry.checkpointID != "" {
					cpID := entry.checkpointID
					return timelineAction{openCheckpointDiff: &cpID}, nil
				}
				return timelineAction{openThreadDiff: true}, nil
			case timelineEntryPlan:
				t.expandedPlans[entry.planKey] = !t.expandedPlans[entry.planKey]
				t.refreshContent(false)
				return timelineAction{}, nil
			}
		}
		return timelineAction{}, nil
	case "1":
		if t.HasActionablePlan() && !t.requestWidget.HasPending() {
			return timelineAction{planAction: planActionImplement, planMarkdown: t.actionablePlanMD}, nil
		}
	case "2":
		if t.HasActionablePlan() && !t.requestWidget.HasPending() {
			return timelineAction{planAction: planActionImplementWorktree, planMarkdown: t.actionablePlanMD}, nil
		}
	case "3":
		if t.HasActionablePlan() && !t.requestWidget.HasPending() {
			return timelineAction{planAction: planActionRefine, planMarkdown: t.actionablePlanMD}, nil
		}
	}
	return timelineAction{}, t.UpdateViewport(msg)
}

func (t *timelineModel) scrollSelectedEntryIntoView() {
	if t.selectedEntryIdx < 0 || t.selectedEntryIdx >= len(t.entries) {
		return
	}
	target := t.entries[t.selectedEntryIdx].lineOffset
	if target < t.viewport.YOffset {
		t.viewport.SetYOffset(max(target-1, 0))
	} else if target >= t.viewport.YOffset+t.viewport.Height {
		t.viewport.SetYOffset(max(target-t.viewport.Height+3, 0))
	}
}

func (t *timelineModel) UpdateViewport(msg tea.Msg) tea.Cmd {
	if km, ok := msg.(tea.KeyMsg); ok {
		switch km.String() {
		case "g":
			t.viewport.GotoTop()
			return nil
		case "G":
			t.viewport.GotoBottom()
			return nil
		}
	}
	var cmd tea.Cmd
	t.viewport, cmd = t.viewport.Update(msg)
	return cmd
}

func (t *timelineModel) resizeViewport() {
	innerW := max(t.width-4, 8)
	availH := max(t.height-3, 3)
	if t.requestWidget.HasPending() {
		reqView := t.requestWidget.View(t.width-2, t.requestFocused)
		reqH := lipgloss.Height(reqView)
		availH = max(availH-reqH-1, 3)
	}
	t.viewport.Width = innerW
	t.viewport.Height = availH
}

func (t *timelineModel) refreshContent(scrollToBottom bool) {
	contentW := max(t.viewport.Width-2, 12)
	content, entries, planMD := t.buildTimelineBody(contentW)
	t.entries = entries
	t.actionablePlanMD = planMD
	if t.selectedEntryIdx >= len(t.entries) {
		t.selectedEntryIdx = len(t.entries) - 1
	}
	t.viewport.SetContent(content)
	if scrollToBottom {
		t.viewport.GotoBottom()
	}
}

func isWorkGroupItem(typ domain.TurnItemType) bool {
	switch typ {
	case domain.TurnItemReasoning,
		domain.TurnItemCommandExecution,
		domain.TurnItemFileChange,
		domain.TurnItemFileSearch,
		domain.TurnItemWebSearch,
		domain.TurnItemDynamicTool:
		return true
	default:
		return false
	}
}

func (t timelineModel) buildTimelineBody(contentW int) (string, []timelineEntry, string) {
	if t.projection == nil {
		return t.renderDraftCanvas(contentW), nil, ""
	}

	p := t.projection
	shell := domain.BuildThreadShell(*p)
	items := make([]domain.TurnItem, 0, len(p.VisibleTurnItems)+len(p.TurnItems))
	if len(p.VisibleTurnItems) > 0 {
		for _, v := range p.VisibleTurnItems {
			items = append(items, v.Item)
		}
	} else {
		items = append(items, p.TurnItems...)
	}

	runsByID := make(map[domain.RunID]domain.Run, len(p.Runs))
	for _, r := range p.Runs {
		runsByID[r.ID] = r
	}
	cpByID := make(map[domain.CheckpointID]domain.Checkpoint, len(p.Checkpoints))
	for _, cp := range p.Checkpoints {
		cpByID[cp.ID] = cp
	}

	var blocks []string
	var entries []timelineEntry
	lineCursor := 0
	appendBlock := func(block string, entry *timelineEntry) {
		if block == "" {
			return
		}
		if len(blocks) > 0 {
			lineCursor += 2
		}
		if entry != nil {
			entry.lineOffset = lineCursor
			entries = append(entries, *entry)
		}
		blocks = append(blocks, block)
		lineCursor += strings.Count(block, "\n")
	}

	renderedSubagents := make(map[domain.NodeID]bool)
	renderedCheckpoints := make(map[domain.CheckpointID]bool)
	actionablePlanMD := ""
	lastRunProv := domain.ProviderInstanceID("")
	lastRunModel := ""
	lastSeenRunID := domain.RunID("")

	if len(items) == 0 && len(p.Messages) > 0 {
		for _, m := range p.Messages {
			appendBlock(t.renderFallbackMessage(m, contentW), nil)
		}
	} else {
		for i := 0; i < len(items); {
			item := items[i]
			if item.RunID != nil && *item.RunID != lastSeenRunID {
				if run, ok := runsByID[*item.RunID]; ok {
					curProv := run.ProviderInstanceID
					curModel := run.ModelSelection.Model
					if lastRunProv != "" && (curProv != lastRunProv || (curModel != "" && lastRunModel != "" && curModel != lastRunModel)) {
						label := string(curProv)
						if curModel != "" {
							label += " · " + curModel
						}
						appendBlock(t.renderLifecycleDivider("Switched to "+label, contentW), nil)
					}
					if curProv != "" {
						lastRunProv = curProv
					}
					if curModel != "" {
						lastRunModel = curModel
					}
				}
				lastSeenRunID = *item.RunID
			}

			if isWorkGroupItem(item.Type) {
				start := i
				for i < len(items) && isWorkGroupItem(items[i].Type) {
					i++
				}
				group := items[start:i]
				groupID := group[0].ID
				entryIdx := len(entries)
				isSelected := t.focused && t.selectedEntryIdx == entryIdx
				rendered := t.renderWorkGroup(group, contentW, isSelected)
				appendBlock(rendered, &timelineEntry{
					kind:   timelineEntryWorkGroup,
					itemID: groupID,
				})
				continue
			}

			i++
			if item.SubagentID != nil {
				renderedSubagents[*item.SubagentID] = true
			}
			if item.Type == domain.TurnItemCheckpoint {
				var cpID domain.CheckpointID
				var totals *domain.CheckpointFileTotals
				if item.CheckpointID != nil {
					cpID = *item.CheckpointID
					renderedCheckpoints[cpID] = true
					if cp, ok := cpByID[cpID]; ok && cp.FilesTotal != nil {
						totals = cp.FilesTotal
					}
				}
				if item.FilesTotal != nil {
					totals = item.FilesTotal
				}
				entryIdx := len(entries)
				isSelected := t.focused && t.selectedEntryIdx == entryIdx
				appendBlock(t.renderTurnDiffCard(cpID, totals, contentW, isSelected), &timelineEntry{
					kind:         timelineEntryTurnDiff,
					checkpointID: cpID,
				})
				continue
			}

			if item.Type == domain.TurnItemProposedPlan {
				planKey := string(item.ID)
				md := extractPlanMarkdown(item.Markdown, item.Steps, item.Explanation)
				isActionable := shell.ActiveRunID == nil && (shell.HasActionablePlan || item.Status != domain.TurnItemStatusCancelled)
				if isActionable && md != "" {
					actionablePlanMD = md
				}
				entryIdx := len(entries)
				isSelected := t.focused && t.selectedEntryIdx == entryIdx
				title := item.Title
				if title == "" {
					title = "Proposed Plan"
				}
				appendBlock(t.renderProposedPlanCard(planKey, title, string(item.Status), item.Markdown, item.Steps, item.Explanation, isActionable, contentW, isSelected), &timelineEntry{
					kind:         timelineEntryPlan,
					planKey:      planKey,
					planMarkdown: md,
				})
				continue
			}

			rendered := t.renderTurnItem(item, contentW)
			appendBlock(rendered, nil)
		}
	}

	// Render persisted actionable plans not already rendered as a TurnItem.
	if actionablePlanMD == "" && len(p.Plans) > 0 {
		for _, plan := range p.Plans {
			planKey := string(plan.ID)
			md := extractPlanMarkdown(plan.Markdown, plan.Steps, plan.Explanation)
			isActionable := plan.Kind == domain.PlanKindProposedPlan && (plan.Status == domain.PlanStatusDraft || plan.Status == domain.PlanStatusActive) && shell.ActiveRunID == nil
			if isActionable && md != "" {
				actionablePlanMD = md
			}
			entryIdx := len(entries)
			isSelected := t.focused && t.selectedEntryIdx == entryIdx
			if plan.Kind == domain.PlanKindProposedPlan {
				appendBlock(t.renderProposedPlanCard(planKey, "Proposed Plan", string(plan.Status), plan.Markdown, plan.Steps, plan.Explanation, isActionable, contentW, isSelected), &timelineEntry{
					kind:         timelineEntryPlan,
					planKey:      planKey,
					planMarkdown: md,
				})
			} else {
				appendBlock(t.renderTodoCard("TODO LIST", string(plan.Status), plan.Steps, plan.Explanation, contentW), nil)
			}
		}
	}

	// Inline Turn Diff Summary Card for the latest checkpoint if not already emitted inline.
	if len(p.Checkpoints) > 0 {
		latestCP := p.Checkpoints[len(p.Checkpoints)-1]
		if !renderedCheckpoints[latestCP.ID] && latestCP.FilesTotal != nil && latestCP.FilesTotal.Count > 0 {
			entryIdx := len(entries)
			isSelected := t.focused && t.selectedEntryIdx == entryIdx
			appendBlock(t.renderTurnDiffCard(latestCP.ID, latestCP.FilesTotal, contentW, isSelected), &timelineEntry{
				kind:         timelineEntryTurnDiff,
				checkpointID: latestCP.ID,
			})
		}
	}

	for _, sub := range p.Subagents {
		if renderedSubagents[sub.ID] {
			continue
		}
		appendBlock(t.renderSubagentStruct(sub, contentW), nil)
	}

	if liveRow := t.renderLiveActivityRow(p, items, contentW); liveRow != "" {
		appendBlock(liveRow, nil)
	}

	if len(blocks) == 0 {
		return t.renderCenteredHint("Send a message to start the conversation.", "Thread ready · Ctrl+O model · Shift+Tab plan · Ctrl+D diff", contentW), entries, actionablePlanMD
	}
	return strings.Join(blocks, "\n\n"), entries, actionablePlanMD
}

func (t timelineModel) renderDraftCanvas(contentW int) string {
	ws := "Local checkout"
	if t.draftWorktree {
		ws = "New isolated worktree"
	}
	metaParts := []string{ws}
	if t.draftProject != "" {
		metaParts = append(metaParts, t.draftProject)
	}
	if t.draftModel != "" {
		metaParts = append(metaParts, t.draftModel)
	}
	sub := strings.Join(metaParts, " · ") + "\nCtrl+O / Alt+M model & permissions · Alt+W worktree · Shift+Tab plan · Ctrl+K palette"
	return t.renderCenteredHint("Send a message to start the conversation.", sub, contentW)
}

func (t timelineModel) renderCenteredHint(headline, subtitle string, contentW int) string {
	vpH := max(t.viewport.Height, 6)
	wrapW := max(contentW-2, 1)
	headlineLines := strings.Split(wrapTextPreserveIndent(headline, wrapW), "\n")
	var subLines []string
	if subtitle != "" {
		subLines = strings.Split(wrapTextPreserveIndent(subtitle, wrapW), "\n")
	}

	totalLines := len(headlineLines) + 1 + len(subLines)
	padTop := max((vpH-totalLines)/2, 1)
	lines := make([]string, 0, padTop+totalLines)
	for range padTop {
		lines = append(lines, "")
	}
	center := func(s string) string {
		w := visualWidth(s)
		if w >= contentW {
			return truncateString(s, contentW)
		}
		return strings.Repeat(" ", (contentW-w)/2) + s
	}
	for _, hl := range headlineLines {
		lines = append(lines, center(t.theme.ModalTitle.Render(hl)))
	}
	lines = append(lines, "")
	for _, sl := range subLines {
		lines = append(lines, center(t.theme.Subtle.Render(sl)))
	}
	return strings.Join(lines, "\n")
}

func (t timelineModel) renderLiveActivityRow(p *domain.ThreadProjection, items []domain.TurnItem, width int) string {
	if p == nil {
		return ""
	}
	var activeRun *domain.Run
	for i := range p.Runs {
		if domain.IsRunActive(p.Runs[i].Status) {
			r := p.Runs[i]
			activeRun = &r
			break
		}
	}
	if activeRun == nil {
		return ""
	}
	started := activeRun.RequestedAt
	if activeRun.StartedAt != nil && !activeRun.StartedAt.IsZero() {
		started = *activeRun.StartedAt
	}
	elapsedStr := formatElapsedShort(time.Since(started))
	header := fmt.Sprintf("%s %s", t.spinner.View(), t.theme.WorkGroupRowActive.Render("Working "+elapsedStr))

	preview := ""
	for i := len(items) - 1; i >= 0; i-- {
		it := items[i]
		if it.Status == domain.TurnItemStatusRunning || it.Streaming {
			if it.Type == domain.TurnItemReasoning && strings.TrimSpace(it.Text) != "" {
				preview = firstLinePreview(it.Text, max(width-6, 12))
				break
			}
			if it.Command != "" {
				preview = "$ " + firstLinePreview(it.Command, max(width-8, 12))
				break
			}
			if it.ToolName != "" {
				preview = it.ToolName
				break
			}
		}
	}
	if preview == "" {
		return truncateString(header, width)
	}
	return truncateString(header, width) + "\n" + t.theme.Subtle.Render("  "+truncateString(preview, max(width-2, 8)))
}

func (t timelineModel) renderWorkGroup(group []domain.TurnItem, width int, isSelected bool) string {
	groupID := group[0].ID
	expanded := t.isToolExpanded(groupID)
	caret := "▸"
	if expanded {
		caret = "▾"
	}

	hasError := false
	isRunning := false
	var earliest time.Time
	var latest time.Time
	for _, it := range group {
		if it.Status == domain.TurnItemStatusFailed || (it.ExitCode != nil && *it.ExitCode != 0) {
			hasError = true
		}
		if it.Status == domain.TurnItemStatusRunning {
			isRunning = true
		}
		if it.StartedAt != nil && !it.StartedAt.IsZero() {
			if earliest.IsZero() || it.StartedAt.Before(earliest) {
				earliest = *it.StartedAt
			}
		}
		if it.CompletedAt != nil && !it.CompletedAt.IsZero() {
			if latest.IsZero() || it.CompletedAt.After(latest) {
				latest = *it.CompletedAt
			}
		} else if !it.UpdatedAt.IsZero() {
			if latest.IsZero() || it.UpdatedAt.After(latest) {
				latest = it.UpdatedAt
			}
		}
	}

	stepWord := "steps"
	if len(group) == 1 {
		stepWord = "step"
	}
	var label string
	if isRunning {
		label = fmt.Sprintf("%s Working (%d %s)", caret, len(group), stepWord)
	} else if !earliest.IsZero() && !latest.IsZero() && latest.After(earliest) {
		label = fmt.Sprintf("%s Worked for %s (%d %s)", caret, formatElapsedShort(latest.Sub(earliest)), len(group), stepWord)
	} else {
		label = fmt.Sprintf("%s Worked (%d %s)", caret, len(group), stepWord)
	}

	rowStyle := t.theme.WorkGroupRow
	if isRunning {
		rowStyle = t.theme.WorkGroupRowActive
	}
	if hasError {
		label += " · failed"
		rowStyle = t.theme.DiffDel.Bold(true)
	}

	hint := "Ctrl+E"
	if isSelected {
		hint = "Enter to toggle"
		rowStyle = t.theme.OptionActive
	}
	header := alignLeftRight(rowStyle.Render(label), t.theme.Subtle.Render(hint), width)
	if !expanded {
		return truncateString(header, width)
	}

	lines := []string{truncateString(header, width)}
	innerW := max(width-2, 10)
	for _, it := range group {
		if it.Type == domain.TurnItemReasoning {
			lines = append(lines, t.theme.ReasoningCard.Width(innerW).Render(renderMarkdownWithTheme(it.Text, max(innerW-4, 8), t.theme)))
		} else {
			lines = append(lines, t.renderExpandedToolItem(it, innerW))
		}
	}
	return strings.Join(lines, "\n")
}

func (t timelineModel) renderExpandedToolItem(item domain.TurnItem, width int) string {
	bodyW := max(width-4, 10)
	label := item.ToolName
	if label == "" {
		label = item.Title
	}
	if label == "" {
		switch item.Type {
		case domain.TurnItemCommandExecution:
			label = "shell"
		case domain.TurnItemFileChange:
			label = "file_change"
		case domain.TurnItemFileSearch:
			label = "file_search"
		case domain.TurnItemWebSearch:
			label = "web_search"
		default:
			label = "tool"
		}
	}

	summary := ""
	switch item.Type {
	case domain.TurnItemCommandExecution:
		summary = item.Command
	case domain.TurnItemFileChange:
		if item.FileName != "" {
			summary = fmt.Sprintf("%s (+%d -%d)", item.FileName, item.Additions, item.Deletions)
		} else if len(item.FileChanges) > 0 {
			summary = fmt.Sprintf("%d file(s) changed", len(item.FileChanges))
		}
	case domain.TurnItemFileSearch, domain.TurnItemWebSearch:
		summary = item.Pattern
	}

	statusBadge := t.theme.Subtle.Render(string(item.Status))
	if item.Status == domain.TurnItemStatusRunning {
		statusBadge = t.theme.PillWorking.Render("running")
	} else if item.Status == domain.TurnItemStatusFailed || (item.ExitCode != nil && *item.ExitCode != 0) {
		statusBadge = t.theme.PillFailed.Render("failed")
	} else if item.Status == domain.TurnItemStatusCompleted {
		statusBadge = t.theme.PillDone.Render("ok")
	}

	header := fmt.Sprintf("▾ %s %s", t.theme.Bold.Render(label), statusBadge)
	if summary != "" {
		header += " " + t.theme.Muted.Render(truncateString(summary, max(bodyW-22, 10)))
	}
	if item.ExitCode != nil {
		header += " " + t.theme.Subtle.Render(fmt.Sprintf("(exit %d)", *item.ExitCode))
	}

	lines := []string{truncateString(header, bodyW)}
	if item.Command != "" {
		lines = append(lines, t.theme.Muted.Render(truncateString("$ "+item.Command, bodyW)))
	}
	if len(item.FileChanges) > 0 {
		for _, fc := range item.FileChanges {
			lines = append(lines, t.theme.Muted.Render(truncateString(fmt.Sprintf("  %s %s", fc.Operation, fc.Path), bodyW)))
		}
	}
	if item.DiffStr != "" {
		lines = append(lines, t.theme.RenderUnifiedDiff(item.DiffStr, bodyW))
	}
	if item.Output != "" {
		lines = append(lines, wrapTextPreserveIndent(strings.TrimRight(item.Output, "\n"), bodyW))
	}
	if len(item.FileResults) > 0 {
		limit := min(len(item.FileResults), 8)
		for i := 0; i < limit; i++ {
			fr := item.FileResults[i]
			lines = append(lines, t.theme.Muted.Render(truncateString(fmt.Sprintf("  %s:%d %s", fr.FileName, fr.Line, fr.Preview), bodyW)))
		}
	}
	if len(item.WebResults) > 0 {
		limit := min(len(item.WebResults), 5)
		for i := 0; i < limit; i++ {
			wr := item.WebResults[i]
			lines = append(lines, t.theme.Muted.Render(truncateString(fmt.Sprintf("  • %s (%s)", wr.Title, wr.URL), bodyW)))
		}
	}

	cardStyle := t.theme.ToolCard
	if item.Status == domain.TurnItemStatusFailed || (item.ExitCode != nil && *item.ExitCode != 0) {
		cardStyle = t.theme.ToolCardErr
	}
	return clipLinesToWidth(cardStyle.Width(width).Render(strings.Join(lines, "\n")), width)
}

func (t timelineModel) renderTurnDiffCard(cpID domain.CheckpointID, totals *domain.CheckpointFileTotals, width int, isSelected bool) string {
	bodyW := max(width-4, 10)
	left := "◈ Turn changes"
	if totals != nil {
		fileWord := "files"
		if totals.Count == 1 {
			fileWord = "file"
		}
		left = fmt.Sprintf("◈ %d changed %s  %s %s",
			totals.Count,
			fileWord,
			t.theme.DiffAdd.Render(fmt.Sprintf("+%d", totals.Additions)),
			t.theme.DiffDel.Render(fmt.Sprintf("-%d", totals.Deletions)),
		)
	} else if cpID != "" {
		left = fmt.Sprintf("◈ Checkpoint %s", truncateString(string(cpID), 16))
	}
	right := t.theme.Subtle.Render("[Enter: Open diff]")
	if isSelected {
		right = t.theme.OptionActive.Render("Enter: Open diff")
	}
	cardStyle := t.theme.TurnDiffCard
	if isSelected {
		cardStyle = cardStyle.BorderForeground(t.theme.Primary)
	}
	return clipLinesToWidth(cardStyle.Width(width).Render(alignLeftRight(left, right, bodyW)), width)
}

func (t timelineModel) renderProposedPlanCard(planKey, title, status, markdown string, steps []domain.PlanStep, explanation string, actionable bool, width int, isSelected bool) string {
	bodyW := max(width-4, 10)
	badge := t.theme.PillPlan.Render("PLAN")
	if actionable {
		badge = t.theme.PillPlanReady.Render("Plan Ready")
	}
	headerLeft := badge + " " + t.theme.Bold.Render(truncateString(title, max(bodyW-22, 10)))
	headerRight := t.theme.Subtle.Render(status)
	lines := []string{alignLeftRight(headerLeft, headerRight, bodyW)}

	if explanation != "" {
		lines = append(lines, t.theme.Muted.Render(wrapTextPreserveIndent(explanation, bodyW)))
	}
	if markdown != "" {
		renderedMD := renderMarkdownWithTheme(markdown, bodyW, t.theme)
		mdLines := strings.Split(renderedMD, "\n")
		const previewLimit = 14
		if len(mdLines) > previewLimit && !t.expandedPlans[planKey] {
			lines = append(lines, strings.Join(mdLines[:previewLimit], "\n"))
			lines = append(lines, t.theme.Subtle.Render(fmt.Sprintf("▸ %d more lines (select + Enter to expand)", len(mdLines)-previewLimit)))
		} else {
			lines = append(lines, renderedMD)
		}
	}
	for _, st := range steps {
		icon := "[ ]"
		switch st.Status {
		case "completed":
			icon = t.theme.DiffAdd.Render("[✓]")
		case "running":
			icon = t.theme.PillWorking.Render("[·]")
		}
		lines = append(lines, fmt.Sprintf("%s %s", icon, wrapTextPreserveIndent(st.Text, max(bodyW-5, 10))))
	}
	if actionable {
		actions := strings.Join([]string{
			t.theme.PlanActionPrimary.Render("[1] Implement Plan"),
			t.theme.PlanActionSecondary.Render("[2] Implement in Worktree"),
			t.theme.PlanActionRefine.Render("[3] Refine Plan"),
		}, " ")
		lines = append(lines, "", truncateString(actions, bodyW))
	}

	cardStyle := t.theme.PlanCard
	if isSelected {
		cardStyle = cardStyle.BorderForeground(t.theme.Primary)
	}
	return clipLinesToWidth(cardStyle.Width(width).Render(strings.Join(lines, "\n")), width)
}

func (t timelineModel) renderTodoCard(title, status string, steps []domain.PlanStep, explanation string, width int) string {
	bodyW := max(width-4, 10)
	lines := []string{
		t.theme.PillPlan.Render(strings.ToUpper(title)) + " " + t.theme.Subtle.Render(status),
	}
	if explanation != "" {
		lines = append(lines, t.theme.Muted.Render(wrapTextPreserveIndent(explanation, bodyW)))
	}
	for _, st := range steps {
		icon := "[ ]"
		switch st.Status {
		case "completed":
			icon = t.theme.DiffAdd.Render("[✓]")
		case "running":
			icon = t.theme.PillWorking.Render("[·]")
		}
		lines = append(lines, fmt.Sprintf("%s %s", icon, wrapTextPreserveIndent(st.Text, max(bodyW-5, 10))))
	}
	return clipLinesToWidth(t.theme.PlanCard.Width(width).Render(strings.Join(lines, "\n")), width)
}

func (t timelineModel) renderLifecycleDivider(label string, width int) string {
	text := " " + label + " "
	tw := visualWidth(text)
	if tw+4 >= width {
		return t.theme.Subtle.Render(truncateString(label, width))
	}
	side := (width - tw) / 2
	rightSide := width - tw - side
	return t.theme.Subtle.Render(strings.Repeat("─", side) + text + strings.Repeat("─", rightSide))
}

func (t timelineModel) renderFallbackMessage(m domain.ConversationMessage, width int) string {
	bodyW := max(width-4, 10)
	switch m.Role {
	case domain.MessageRoleUser:
		header := t.theme.PaneTitle.Render("YOU")
		return clipLinesToWidth(t.theme.UserCard.Width(width).Render(header+"\n"+wrapTextPreserveIndent(m.Text, bodyW)), width)
	case domain.MessageRoleAssistant:
		var lines []string
		if m.Streaming {
			lines = append(lines, t.theme.PillWorking.Render("streaming"))
		}
		md := renderMarkdownWithTheme(m.Text, max(width-2, 10), t.theme)
		if m.Streaming {
			md += t.theme.PaneTitle.Render(" ▍")
		}
		lines = append(lines, md)
		return clipLinesToWidth(t.theme.AssistantCard.Width(width).Render(strings.Join(lines, "\n")), width)
	default:
		return clipLinesToWidth(t.theme.NoticeCard.Width(width).Render(wrapTextPreserveIndent(m.Text, bodyW)), width)
	}
}

func (t timelineModel) renderTurnItem(item domain.TurnItem, width int) string {
	bodyW := max(width-4, 10)
	switch item.Type {
	case domain.TurnItemUserMessage:
		header := t.theme.PaneTitle.Render("YOU")
		switch item.InputIntent {
		case domain.InputIntentSteer, domain.InputIntentPromotedQueuedToSteer:
			header += " " + t.theme.PillWaiting.Render("steer")
		case domain.InputIntentQueuedTurn:
			header += " " + t.theme.PillQueued.Render("queued")
		}
		return clipLinesToWidth(t.theme.UserCard.Width(width).Render(header+"\n"+wrapTextPreserveIndent(item.Text, bodyW)), width)

	case domain.TurnItemAssistantMessage:
		var lines []string
		if item.Streaming || item.Status == domain.TurnItemStatusRunning {
			lines = append(lines, t.theme.PillWorking.Render("streaming"))
		}
		body := renderMarkdownWithTheme(item.Text, max(width-2, 10), t.theme)
		if item.Streaming {
			body += t.theme.PaneTitle.Render(" ▍")
		}
		if body != "" {
			lines = append(lines, body)
		}
		return clipLinesToWidth(t.theme.AssistantCard.Width(width).Render(strings.Join(lines, "\n")), width)

	case domain.TurnItemTodoList:
		title := item.Title
		if title == "" {
			title = "TODO LIST"
		}
		return t.renderTodoCard(title, string(item.Status), item.Steps, item.Explanation, width)

	case domain.TurnItemSubagent:
		return t.renderSubagentItem(item, width)

	case domain.TurnItemApprovalRequest, domain.TurnItemUserInputRequest:
		label := "APPROVAL"
		if item.Type == domain.TurnItemUserInputRequest {
			label = "QUESTION"
		}
		status := string(item.Status)
		text := item.Prompt
		if text == "" {
			text = item.Title
		}
		return clipLinesToWidth(t.theme.NoticeCard.Width(width).Render(
			fmt.Sprintf("%s [%s]: %s", t.theme.Bold.Render(label), status, wrapTextPreserveIndent(text, max(bodyW-12, 10))),
		), width)

	case domain.TurnItemHandoff:
		msg := item.Summary
		if msg == "" {
			msg = item.Text
		}
		if msg == "" {
			msg = "Context handoff"
		}
		return t.renderLifecycleDivider(msg, width)

	case domain.TurnItemFork, domain.TurnItemCompaction,
		domain.TurnItemSystemNotice, domain.TurnItemRunInterruptRequest, domain.TurnItemRunInterruptResult:
		msg := item.Text
		if msg == "" {
			msg = item.Summary
		}
		if msg == "" {
			msg = item.Title
		}
		if msg == "" {
			msg = string(item.Type)
		}
		return clipLinesToWidth(t.theme.NoticeCard.Width(width).Render("• "+wrapTextPreserveIndent(msg, bodyW)), width)

	case domain.TurnItemError:
		msg := item.Text
		if item.Failure != nil && item.Failure.Message != "" {
			msg = item.Failure.Message
			if item.Failure.Class != "" {
				msg = fmt.Sprintf("[%s] %s", item.Failure.Class, msg)
			}
		}
		if msg == "" {
			msg = "Unknown provider error"
		}
		return clipLinesToWidth(t.theme.ErrorCard.Width(width).Render("✖ ERROR\n"+wrapTextPreserveIndent(msg, bodyW)), width)

	default:
		if item.Text != "" {
			return clipLinesToWidth(t.theme.NoticeCard.Width(width).Render(wrapTextPreserveIndent(item.Text, bodyW)), width)
		}
		return ""
	}
}

func (t timelineModel) renderSubagentItem(item domain.TurnItem, width int) string {
	bodyW := max(width-4, 10)
	title := item.Title
	if title == "" {
		title = "Subagent"
	}
	header := fmt.Sprintf("↳ SUBAGENT %s %s", t.theme.Bold.Render(title), t.theme.RenderSubagentStatus(domain.SubagentStatus(item.Status)))
	if item.ProviderInstanceID != "" {
		header += " " + t.theme.Subtle.Render("("+string(item.ProviderInstanceID)+")")
	}
	lines := []string{truncateString(header, bodyW)}
	if item.Prompt != "" {
		lines = append(lines, t.theme.Muted.Render(wrapTextPreserveIndent(item.Prompt, bodyW)))
	}
	if item.Progress != "" {
		lines = append(lines, t.theme.Subtle.Render("Progress: "+wrapTextPreserveIndent(item.Progress, max(bodyW-10, 10))))
	}
	if item.Result != "" {
		lines = append(lines, wrapTextPreserveIndent(item.Result, bodyW))
	}
	return clipLinesToWidth(t.theme.SubagentCard.Width(width).Render(strings.Join(lines, "\n")), width)
}

func (t timelineModel) renderSubagentStruct(sub domain.Subagent, width int) string {
	bodyW := max(width-4, 10)
	title := sub.Title
	if title == "" {
		title = string(sub.ID)
	}
	header := fmt.Sprintf("↳ SUBAGENT %s %s", t.theme.Bold.Render(title), t.theme.RenderSubagentStatus(sub.Status))
	if sub.Model != "" {
		header += " " + t.theme.Subtle.Render("["+sub.Model+"]")
	}
	lines := []string{truncateString(header, bodyW)}
	if sub.Prompt != "" {
		lines = append(lines, t.theme.Muted.Render(wrapTextPreserveIndent(sub.Prompt, bodyW)))
	}
	if sub.Progress != "" {
		lines = append(lines, t.theme.Subtle.Render("Progress: "+wrapTextPreserveIndent(sub.Progress, max(bodyW-10, 10))))
	}
	if sub.Result != "" {
		lines = append(lines, wrapTextPreserveIndent(sub.Result, bodyW))
	}
	return clipLinesToWidth(t.theme.SubagentCard.Width(width).Render(strings.Join(lines, "\n")), width)
}

func (t timelineModel) View() string {
	if t.width <= 4 || t.height <= 4 {
		return ""
	}
	innerW := max(t.width-2, 4)
	innerH := max(t.height-2, 2)

	titleStyle := t.theme.PaneTitleDim
	if t.focused || t.requestFocused {
		titleStyle = t.theme.PaneTitle
	}
	var header string
	if t.projection != nil {
		th := t.projection.Thread
		shell := domain.BuildThreadShell(*t.projection)
		leftParts := []string{
			titleStyle.Render(truncateString(th.Title, max(innerW/2, 10))),
			t.theme.RenderStatusPill(shell),
		}
		var rightParts []string
		if th.Branch != "" {
			rightParts = append(rightParts, t.theme.PillWorktree.Render("⎇ "+truncateString(th.Branch, 18)))
		}
		if t.expandAllTools {
			rightParts = append(rightParts, t.theme.Subtle.Render("tools:open"))
		}
		header = alignLeftRight(strings.Join(leftParts, " "), strings.Join(rightParts, " "), innerW)
	} else {
		left := titleStyle.Render("NEW THREAD")
		right := t.theme.Subtle.Render("Draft")
		if t.draftWorktree {
			right = t.theme.PillWorktree.Render("⎇ New worktree")
		}
		header = alignLeftRight(left, right, innerW)
	}

	var sections []string
	sections = append(sections, truncateString(header, innerW))
	sections = append(sections, clipLinesToWidth(t.viewport.View(), innerW))

	if t.requestWidget.HasPending() {
		sections = append(sections, t.requestWidget.View(innerW, t.requestFocused))
	}

	body := strings.Join(sections, "\n")
	lines := strings.Split(body, "\n")
	for len(lines) < innerH {
		lines = append(lines, "")
	}
	if len(lines) > innerH {
		lines = lines[:innerH]
	}

	borderStyle := t.theme.Pane
	if t.focused || t.requestFocused {
		borderStyle = t.theme.PaneFocused
	}
	rendered := borderStyle.Width(innerW).Height(innerH).Render(strings.Join(lines, "\n"))
	return clampRenderedBox(rendered, t.width, t.height)
}

func extractPlanMarkdown(markdown string, steps []domain.PlanStep, explanation string) string {
	if strings.TrimSpace(markdown) != "" {
		return strings.TrimSpace(markdown)
	}
	var parts []string
	if strings.TrimSpace(explanation) != "" {
		parts = append(parts, strings.TrimSpace(explanation))
	}
	for i, st := range steps {
		parts = append(parts, fmt.Sprintf("%d. %s", i+1, st.Text))
	}
	return strings.Join(parts, "\n")
}

func formatElapsedShort(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	secs := int(d.Seconds())
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	mins := secs / 60
	rem := secs % 60
	return fmt.Sprintf("%dm %ds", mins, rem)
}

func wrapText(text string, width int) string {
	return wrapTextPreserveIndent(text, width)
}

func firstLinePreview(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = s[:idx]
	}
	return truncateString(s, maxLen)
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
