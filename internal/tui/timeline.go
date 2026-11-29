package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/tyk-swe/xocode/internal/domain"
)

// requestAction is returned by runtimeRequestWidget when the user submits or dismisses a request.
type requestAction struct {
	submit  *RespondRuntimeRequestInput
	dismiss *domain.RuntimeRequestID
}

// runtimeRequestWidget manages interactive state for an inline pending Approval or Agent Question card.
type runtimeRequestWidget struct {
	theme     Theme
	requestID domain.RuntimeRequestID
	request   *domain.RuntimeRequest

	// Approval state
	options         []domain.ApprovalOption
	optionIdx       int
	editingFeedback bool
	feedbackInput   textinput.Model

	// Structured question state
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
		return w.viewQuestion(innerW, focused)
	}
	return w.viewApproval(innerW, focused)
}

func (w runtimeRequestWidget) viewApproval(innerW int, focused bool) string {
	req := w.request
	title := fmt.Sprintf("APPROVAL REQUIRED (%s)", req.Kind)
	if focused {
		title += "  [ACTIVE]"
	}
	var lines []string
	lines = append(lines, w.theme.PillNeedsApproval.Render(title))
	if req.Prompt != "" {
		lines = append(lines, w.theme.Bold.Render(wrapText(req.Prompt, innerW)))
	}
	if req.Reason != "" {
		lines = append(lines, w.theme.Muted.Render(wrapText(req.Reason, innerW)))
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
	lines = append(lines, strings.Join(optStrs, " "))

	if w.editingFeedback || w.feedbackInput.Value() != "" {
		w.feedbackInput.Width = max(innerW-12, 10)
		lines = append(lines, w.feedbackInput.View())
	}

	hint := "←/→ select · Enter confirm · f feedback · d deny · Esc dismiss"
	if !focused {
		hint = "Press Ctrl+A or Tab to focus approval card"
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
		header += "  [ACTIVE]"
	}
	lines = append(lines, w.theme.PillRunning.Render(header))
	if req.Prompt != "" {
		lines = append(lines, w.theme.Muted.Render(wrapText(req.Prompt, innerW)))
	}

	if len(req.Questions) > 0 {
		q := req.Questions[clampInt(w.questionIdx, 0, len(req.Questions)-1)]
		if q.Header != "" {
			lines = append(lines, w.theme.SectionHeader.Render(q.Header))
		}
		lines = append(lines, w.theme.Bold.Render(wrapText(q.Question, innerW)))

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
			row := fmt.Sprintf("%s %d. %s", marker, i+1, opt.Label)
			if opt.Description != "" {
				row += " — " + opt.Description
			}
			row = truncateString(row, innerW)
			if i == cur && !w.editingCustom {
				lines = append(lines, w.theme.OptionActive.Render(row))
			} else {
				lines = append(lines, w.theme.OptionNormal.Render(row))
			}
		}

		if q.AllowCustomAnswer || len(q.Options) == 0 || w.editingCustom {
			ci := w.customInputs[q.ID]
			ci.Width = max(innerW-6, 10)
			lines = append(lines, ci.View())
		}
	}

	hint := "↑/↓ choose · Space toggle · c custom · Enter submit · Esc dismiss"
	if len(req.Questions) > 1 {
		hint = "↑/↓ choose · Tab next Q · c custom · Enter submit · Esc dismiss"
	}
	if !focused {
		hint = "Press Ctrl+A or Tab to answer question"
	}
	lines = append(lines, w.theme.Subtle.Render(truncateString(hint, innerW)))

	return w.theme.QuestionCard.Width(innerW + 2).Render(strings.Join(lines, "\n"))
}

// timelineModel renders the active thread's scrollable conversation, tool cards, plans,
// subagents, and inline pending RuntimeRequest prompt.
type timelineModel struct {
	theme          Theme
	width          int
	height         int
	focused        bool
	requestFocused bool

	viewport       viewport.Model
	projection     *domain.ThreadProjection
	expandAllTools bool
	expandedTools  map[domain.TurnItemID]bool
	requestWidget  runtimeRequestWidget
}

func newTimelineModel(theme Theme) timelineModel {
	vp := viewport.New(60, 20)
	vp.MouseWheelEnabled = true
	return timelineModel{
		theme:         theme,
		viewport:      vp,
		expandedTools: make(map[domain.TurnItemID]bool),
		requestWidget: newRuntimeRequestWidget(theme),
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
}

func (t *timelineModel) SetProjection(p *domain.ThreadProjection) {
	wasAtBottom := t.viewport.AtBottom() || t.projection == nil || (p != nil && t.projection.Thread.ID != p.Thread.ID)
	t.projection = p
	t.requestWidget.Sync(t.PendingRequest())
	t.resizeViewport()
	t.refreshContent(wasAtBottom)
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
	// Account for border (2) + header bar (1) + optional inline request widget.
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
	content := t.renderTimelineBody(contentW)
	t.viewport.SetContent(content)
	if scrollToBottom {
		t.viewport.GotoBottom()
	}
}

func (t timelineModel) renderTimelineBody(contentW int) string {
	if t.projection == nil {
		welcome := []string{
			t.theme.ModalTitle.Render("Welcome to xocode"),
			"",
			t.theme.Muted.Render("Durable multi-thread coding-agent orchestration for the terminal."),
			"",
			t.theme.Subtle.Render("• Press Ctrl+N or type /new to start a new thread"),
			t.theme.Subtle.Render("• Press Ctrl+K for the command palette"),
			t.theme.Subtle.Render("• Press Ctrl+B to toggle sidebar · Ctrl+I to toggle inspector"),
		}
		return strings.Join(welcome, "\n")
	}

	p := t.projection
	items := make([]domain.TurnItem, 0, len(p.VisibleTurnItems)+len(p.TurnItems))
	if len(p.VisibleTurnItems) > 0 {
		for _, v := range p.VisibleTurnItems {
			items = append(items, v.Item)
		}
	} else {
		items = append(items, p.TurnItems...)
	}

	var blocks []string
	renderedSubagents := make(map[domain.NodeID]bool)

	if len(items) == 0 && len(p.Messages) > 0 {
		for _, m := range p.Messages {
			blocks = append(blocks, t.renderFallbackMessage(m, contentW))
		}
	} else {
		for _, item := range items {
			if item.SubagentID != nil {
				renderedSubagents[*item.SubagentID] = true
			}
			rendered := t.renderTurnItem(item, contentW)
			if rendered != "" {
				blocks = append(blocks, rendered)
			}
		}
	}

	// Render any active/persisted plans not represented as TurnItems.
	if len(items) == 0 && len(p.Plans) > 0 {
		for _, plan := range p.Plans {
			blocks = append(blocks, t.renderPlanCard(string(plan.Kind), string(plan.Status), plan.Markdown, plan.Steps, plan.Explanation, contentW))
		}
	}

	// Render any subagents not already represented by a TurnItemSubagent.
	for _, sub := range p.Subagents {
		if renderedSubagents[sub.ID] {
			continue
		}
		blocks = append(blocks, t.renderSubagentStruct(sub, contentW))
	}

	if len(blocks) == 0 {
		return t.theme.Muted.Render("Thread ready. Send a message below to start a turn.")
	}
	return strings.Join(blocks, "\n\n")
}

func (t timelineModel) renderFallbackMessage(m domain.ConversationMessage, width int) string {
	bodyW := max(width-4, 10)
	text := wrapText(m.Text, bodyW)
	switch m.Role {
	case domain.MessageRoleUser:
		header := t.theme.PaneTitle.Render("YOU")
		return t.theme.UserCard.Width(width).Render(header + "\n" + text)
	case domain.MessageRoleAssistant:
		header := t.theme.SectionHeader.Render("ASSISTANT")
		if m.Streaming {
			header += " " + t.theme.PillRunning.Render("streaming")
		}
		return t.theme.AssistantCard.Width(width).Render(header + "\n" + formatMarkdownLite(m.Text, bodyW, t.theme))
	default:
		return t.theme.NoticeCard.Width(width).Render(text)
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
		return t.theme.UserCard.Width(width).Render(header + "\n" + wrapText(item.Text, bodyW))

	case domain.TurnItemAssistantMessage:
		header := t.theme.SectionHeader.Render("ASSISTANT")
		if item.Streaming || item.Status == domain.TurnItemStatusRunning {
			header += " " + t.theme.PillRunning.Render("streaming")
		}
		body := formatMarkdownLite(item.Text, bodyW, t.theme)
		if item.Streaming {
			body += t.theme.PaneTitle.Render(" ▍")
		}
		return t.theme.AssistantCard.Width(width).Render(header + "\n" + body)

	case domain.TurnItemReasoning:
		expanded := t.isToolExpanded(item.ID)
		if !expanded {
			summary := firstLinePreview(item.Text, max(bodyW-20, 12))
			return t.theme.ReasoningCard.Width(width).Render("▸ Reasoning: " + summary + " " + t.theme.Subtle.Render("[Ctrl+E]"))
		}
		return t.theme.ReasoningCard.Width(width).Render("▾ Reasoning\n" + wrapText(item.Text, bodyW))

	case domain.TurnItemCommandExecution,
		domain.TurnItemFileChange,
		domain.TurnItemFileSearch,
		domain.TurnItemWebSearch,
		domain.TurnItemDynamicTool:
		return t.renderToolCard(item, width)

	case domain.TurnItemProposedPlan, domain.TurnItemTodoList:
		title := item.Title
		if title == "" {
			if item.Type == domain.TurnItemTodoList {
				title = "TODO LIST"
			} else {
				title = "PROPOSED PLAN"
			}
		}
		return t.renderPlanCard(title, string(item.Status), item.Markdown, item.Steps, item.Explanation, width)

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
		return t.theme.NoticeCard.Width(width).Render(
			fmt.Sprintf("%s [%s]: %s", t.theme.Bold.Render(label), status, wrapText(text, max(bodyW-12, 10))),
		)

	case domain.TurnItemCheckpoint:
		info := "Checkpoint captured"
		if item.CheckpointID != nil {
			info = fmt.Sprintf("Checkpoint %s", truncateString(string(*item.CheckpointID), 18))
		}
		if item.FilesTotal != nil {
			info += fmt.Sprintf(" (%d files, +%d -%d)", item.FilesTotal.Count, item.FilesTotal.Additions, item.FilesTotal.Deletions)
		}
		return t.theme.NoticeCard.Width(width).Render("◈ " + info)

	case domain.TurnItemFork, domain.TurnItemHandoff, domain.TurnItemCompaction,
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
		return t.theme.NoticeCard.Width(width).Render("• " + wrapText(msg, bodyW))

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
		return t.theme.ErrorCard.Width(width).Render("✖ ERROR\n" + wrapText(msg, bodyW))

	default:
		if item.Text != "" {
			return t.theme.NoticeCard.Width(width).Render(wrapText(item.Text, bodyW))
		}
		return ""
	}
}

func (t timelineModel) renderToolCard(item domain.TurnItem, width int) string {
	bodyW := max(width-4, 10)
	expanded := t.isToolExpanded(item.ID)
	caret := "▸"
	if expanded {
		caret = "▾"
	}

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
		statusBadge = t.theme.PillRunning.Render("running")
	} else if item.Status == domain.TurnItemStatusFailed || (item.ExitCode != nil && *item.ExitCode != 0) {
		statusBadge = t.theme.PillError.Render("failed")
	} else if item.Status == domain.TurnItemStatusCompleted {
		statusBadge = t.theme.PillCompleted.Render("ok")
	}

	header := fmt.Sprintf("%s %s %s", caret, t.theme.Bold.Render(label), statusBadge)
	if summary != "" {
		header += " " + t.theme.Muted.Render(truncateString(summary, max(bodyW-24, 10)))
	}
	if item.ExitCode != nil {
		header += " " + t.theme.Subtle.Render(fmt.Sprintf("(exit %d)", *item.ExitCode))
	}

	lines := []string{header}
	if !expanded {
		lines = append(lines, t.theme.Subtle.Render("  [collapsed · Ctrl+E to expand tool output]"))
	} else {
		if item.Command != "" {
			lines = append(lines, t.theme.Muted.Render("$ "+item.Command))
		}
		if len(item.FileChanges) > 0 {
			for _, fc := range item.FileChanges {
				lines = append(lines, t.theme.Muted.Render(fmt.Sprintf("  %s %s", fc.Operation, fc.Path)))
			}
		}
		if item.DiffStr != "" {
			lines = append(lines, t.theme.RenderUnifiedDiff(item.DiffStr, bodyW))
		}
		if item.Output != "" {
			lines = append(lines, wrapText(strings.TrimRight(item.Output, "\n"), bodyW))
		}
		if len(item.FileResults) > 0 {
			limit := min(len(item.FileResults), 8)
			for i := 0; i < limit; i++ {
				fr := item.FileResults[i]
				lines = append(lines, t.theme.Muted.Render(fmt.Sprintf("  %s:%d %s", fr.FileName, fr.Line, truncateString(fr.Preview, max(bodyW-20, 10)))))
			}
		}
		if len(item.WebResults) > 0 {
			limit := min(len(item.WebResults), 5)
			for i := 0; i < limit; i++ {
				wr := item.WebResults[i]
				lines = append(lines, t.theme.Muted.Render(fmt.Sprintf("  • %s (%s)", wr.Title, wr.URL)))
			}
		}
	}

	cardStyle := t.theme.ToolCard
	if item.Status == domain.TurnItemStatusFailed || (item.ExitCode != nil && *item.ExitCode != 0) {
		cardStyle = t.theme.ToolCardErr
	}
	return cardStyle.Width(width).Render(strings.Join(lines, "\n"))
}

func (t timelineModel) renderPlanCard(title, status, markdown string, steps []domain.PlanStep, explanation string, width int) string {
	bodyW := max(width-4, 10)
	lines := []string{
		t.theme.PillPlan.Render(strings.ToUpper(title)) + " " + t.theme.Subtle.Render(status),
	}
	if explanation != "" {
		lines = append(lines, t.theme.Muted.Render(wrapText(explanation, bodyW)))
	}
	if markdown != "" {
		lines = append(lines, formatMarkdownLite(markdown, bodyW, t.theme))
	}
	for _, st := range steps {
		icon := "[ ]"
		switch st.Status {
		case "completed":
			icon = t.theme.DiffAdd.Render("[✓]")
		case "running":
			icon = t.theme.PillRunning.Render("[·]")
		}
		lines = append(lines, fmt.Sprintf("%s %s", icon, wrapText(st.Text, max(bodyW-5, 10))))
	}
	return t.theme.PlanCard.Width(width).Render(strings.Join(lines, "\n"))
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
	lines := []string{header}
	if item.Prompt != "" {
		lines = append(lines, t.theme.Muted.Render(wrapText(item.Prompt, bodyW)))
	}
	if item.Progress != "" {
		lines = append(lines, t.theme.Subtle.Render("Progress: "+wrapText(item.Progress, bodyW)))
	}
	if item.Result != "" {
		lines = append(lines, wrapText(item.Result, bodyW))
	}
	return t.theme.SubagentCard.Width(width).Render(strings.Join(lines, "\n"))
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
	lines := []string{header}
	if sub.Prompt != "" {
		lines = append(lines, t.theme.Muted.Render(wrapText(sub.Prompt, bodyW)))
	}
	if sub.Progress != "" {
		lines = append(lines, t.theme.Subtle.Render("Progress: "+wrapText(sub.Progress, bodyW)))
	}
	if sub.Result != "" {
		lines = append(lines, wrapText(sub.Result, bodyW))
	}
	return t.theme.SubagentCard.Width(width).Render(strings.Join(lines, "\n"))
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
	header := titleStyle.Render("TIMELINE")
	if t.projection != nil {
		th := t.projection.Thread
		shell := domain.BuildThreadShell(*t.projection)
		parts := []string{
			titleStyle.Render(truncateString(th.Title, max(innerW/2, 10))),
			t.theme.RenderStatusPill(shell),
		}
		if th.ModelSelection.Model != "" {
			parts = append(parts, t.theme.Subtle.Render(string(th.ProviderInstanceID)+"/"+th.ModelSelection.Model))
		}
		if th.Branch != "" {
			parts = append(parts, t.theme.PillWorktree.Render("⎇ "+truncateString(th.Branch, 16)))
		}
		if t.expandAllTools {
			parts = append(parts, t.theme.Subtle.Render("[tools:open]"))
		}
		header = strings.Join(parts, " ")
	}

	var sections []string
	sections = append(sections, truncateString(header, innerW))
	sections = append(sections, t.viewport.View())

	if t.requestWidget.HasPending() {
		sections = append(sections, t.requestWidget.View(innerW, t.requestFocused))
	}

	body := strings.Join(sections, "\n")
	borderStyle := t.theme.Pane
	if t.focused || t.requestFocused {
		borderStyle = t.theme.PaneFocused
	}
	return borderStyle.Width(innerW).Height(innerH).Render(body)
}

func formatMarkdownLite(text string, width int, theme Theme) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	out := make([]string, 0, len(lines))
	inCode := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inCode = !inCode
			out = append(out, theme.Subtle.Render(truncateString(line, width)))
			continue
		}
		if inCode {
			out = append(out, theme.DiffCtx.Render("  "+truncateString(line, max(width-2, 4))))
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			out = append(out, theme.Bold.Render(wrapText(strings.TrimLeft(trimmed, "# "), width)))
			continue
		}
		out = append(out, wrapText(line, width))
	}
	return strings.Join(out, "\n")
}

func wrapText(text string, width int) string {
	if width <= 4 || text == "" {
		return text
	}
	paragraphs := strings.Split(text, "\n")
	var out []string
	for _, para := range paragraphs {
		if len([]rune(para)) <= width {
			out = append(out, para)
			continue
		}
		words := strings.Fields(para)
		if len(words) == 0 {
			out = append(out, "")
			continue
		}
		line := words[0]
		for _, w := range words[1:] {
			if len([]rune(line))+1+len([]rune(w)) <= width {
				line += " " + w
			} else {
				out = append(out, line)
				line = w
			}
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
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
