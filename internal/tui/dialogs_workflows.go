package tui

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

func (m Model) showWorkflows(args []string) (Model, tea.Cmd) {
	if len(args) == 0 || !strings.EqualFold(args[0], "resume") {
		return m.openWorkflows()
	}
	if len(args) > 1 {
		return m, m.resumeWorkflowCmd(domain.WorkflowRunID(args[1]))
	}
	i := slices.IndexFunc(m.workflows, func(w WorkflowOverview) bool { return domain.CanResumeWorkflowRun(w.Run.Status) })
	if i < 0 {
		return m, m.setToast(toastError, "No workflow run can be resumed")
	}
	return m, m.resumeWorkflowCmd(m.workflows[i].Run.ID)
}

func (m Model) openWorkflows() (Model, tea.Cmd) {
	resume := dialog.Action[intent]{Key: "ctrl+r", Label: "resume", Intent: func(selected string) intent {
		return func(m Model) (Model, tea.Cmd) {
			workflow, ok := m.findWorkflow(domain.WorkflowRunID(selected))
			if !ok || !domain.CanResumeWorkflowRun(workflow.Run.Status) {
				return m, m.setToast(toastError, "That workflow run cannot be resumed")
			}
			return m, m.resumeWorkflowCmd(workflow.Run.ID)
		}
	}}
	m, cmd := m.openList("Workflows", dialog.Large, listSource{items: Model.workflowItems}, resume)
	if project := m.activeProjectID(); project != "" {
		return m, tea.Batch(cmd, m.loadWorkflowsCmd(project))
	}
	return m, cmd
}

func (m Model) workflowItems() []dialog.Item[intent] {
	items := make([]dialog.Item[intent], len(m.workflows))
	for i, workflow := range m.workflows {
		id := workflow.Run.ID
		item := dialog.Item[intent]{
			Key:   string(id),
			Title: oneLine(workflowName(workflow)),
			Hint:  string(workflow.Run.Status),
			Intent: func(m Model) (Model, tea.Cmd) {
				return m.openWorkflow(id), nil
			},
		}
		if name := workflow.Run.WorkflowName; name != item.Title {
			item.Description = oneLine(name)
		}
		if pendingAsk(workflow) != nil {
			item.Marker, item.MarkerColor, item.Hint = "?", m.palette.Warning, "needs answer"
			item.Intent = func(m Model) (Model, tea.Cmd) {
				return m.openWorkflowAsk(id)
			}
		}
		items[i] = item
	}
	return items
}

func (m Model) openWorkflow(id domain.WorkflowRunID) Model {
	title := "Workflow"
	if workflow, ok := m.findWorkflow(id); ok {
		title = oneLine(workflowName(workflow))
	}
	return m.openText(title, dialog.Large, func(m Model, width int) []string {
		workflow, ok := m.findWorkflow(id)
		if !ok {
			return []string{"This workflow run is no longer listed"}
		}
		return append([]string{workflowPill(m.palette, workflow.Run.Status), ""}, stepLines(m.palette, workflow, width)...)
	})
}

func (m Model) openWorkflowAsk(id domain.WorkflowRunID) (Model, tea.Cmd) {
	title := "Workflow question"
	if workflow, ok := m.findWorkflow(id); ok {
		title = oneLine(workflowName(workflow))
	}
	return m.openList(title, dialog.Large, listSource{
		note: func(m Model) string {
			workflow, ok := m.findWorkflow(id)
			ask := pendingAsk(workflow)
			if !ok || ask == nil {
				return "This question has been answered"
			}
			steps := stepLines(m.palette, workflow, dialog.Large)
			return strings.Join(append(steps, "", ui.Sanitize(strings.TrimSpace(ask.Question))), "\n")
		},
		items: func(m Model) []dialog.Item[intent] {
			workflow, _ := m.findWorkflow(id)
			ask := pendingAsk(workflow)
			if ask == nil {
				return nil
			}
			return answerItems(id, *ask)
		},
	})
}

func answerItems(id domain.WorkflowRunID, ask domain.WorkflowAsk) []dialog.Item[intent] {
	choices := ask.Choices
	if len(choices) == 0 {
		choices = []domain.WorkflowAskOption{{Label: "Approve", Value: "approve"}}
	}
	items := make([]dialog.Item[intent], len(choices))
	for i, choice := range choices {
		input := AnswerWorkflowAskInput{RunID: id, AskID: ask.ID, Choice: cmp.Or(choice.Value, choice.Label)}
		title := oneLine(cmp.Or(choice.Label, choice.Value))
		item := dialog.Item[intent]{
			Key:         input.Choice,
			Title:       title,
			Description: oneLine(choice.Description),
			Intent: func(m Model) (Model, tea.Cmd) {
				if choice.RequireReason {
					return m.openWorkflowAskReason(input, title)
				}
				return m, m.answerWorkflowAskCmd(input)
			},
		}
		if choice.RequireReason {
			item.Hint = "requires reason"
		}
		items[i] = item
	}
	return items
}

func (m Model) openWorkflowAskReason(input AnswerWorkflowAskInput, choiceLabel string) (Model, tea.Cmd) {
	form, cmd := dialog.NewForm(m.palette, "Reason for "+choiceLabel, "submit", []dialog.Field{
		{Label: "Reason", Placeholder: "Required"},
	}, func(values []string) intent {
		return func(m Model) (Model, tea.Cmd) {
			reason := strings.TrimSpace(values[0])
			if reason == "" {
				next, focusCmd := m.openWorkflowAskReason(input, choiceLabel)
				return next, tea.Batch(focusCmd, next.setToast(toastError, "Reason is required"))
			}
			input.Reason = reason
			return m, m.answerWorkflowAskCmd(input)
		}
	})
	return m.pushDialog(form), cmd
}

func stepLines(palette ui.Palette, workflow WorkflowOverview, width int) []string {
	lines := make([]string, 0, len(workflow.Steps))
	for _, step := range workflow.Steps {
		icon, color := "○", palette.Muted
		switch step.Status {
		case domain.WorkflowStepCompleted:
			icon, color = "✓", palette.Success
		case domain.WorkflowStepRunning:
			icon, color = "◐", palette.Build
		case domain.WorkflowStepWaiting:
			icon, color = "?", palette.Warning
		case domain.WorkflowStepFailed:
			icon, color = "✖", palette.Error
		}
		name := ansi.Truncate(oneLine(fmt.Sprintf("%s (%s)", step.Name, step.Kind)), max(width-2, 1), "…")
		lines = append(lines, lipgloss.NewStyle().Foreground(color).Render(icon)+" "+name)
	}
	return lines
}

func (m Model) findWorkflow(id domain.WorkflowRunID) (WorkflowOverview, bool) {
	i := slices.IndexFunc(m.workflows, func(w WorkflowOverview) bool { return w.Run.ID == id })
	if i < 0 {
		return WorkflowOverview{}, false
	}
	return m.workflows[i], true
}

func workflowName(workflow WorkflowOverview) string {
	return cmp.Or(workflow.Run.Title, workflow.Run.WorkflowName)
}

func pendingAsk(workflow WorkflowOverview) *domain.WorkflowAsk {
	i := slices.IndexFunc(workflow.Asks, func(a domain.WorkflowAsk) bool { return a.Status == domain.WorkflowAskPending })
	if i < 0 {
		return nil
	}
	return &workflow.Asks[i]
}

func (m Model) openSubagents() (Model, tea.Cmd) {
	return m.openList("Subagents", dialog.Large, listSource{items: Model.subagentItems})
}

func (m Model) subagentItems() []dialog.Item[intent] {
	if m.activeProj == nil {
		return nil
	}
	items := make([]dialog.Item[intent], len(m.activeProj.Subagents))
	for i, agent := range m.activeProj.Subagents {
		id, name := agent.ID, oneLine(subagentName(agent))
		var child domain.ThreadID
		if agent.Origin == domain.SubagentOriginAppOwned && agent.ChildThreadID != nil {
			child = *agent.ChildThreadID
		}
		items[i] = dialog.Item[intent]{
			Key:         string(id),
			Title:       name,
			Description: oneLine(strings.TrimSpace(string(agent.ProviderInstanceID) + " " + agent.Model)),
			Hint:        string(agent.Status),
			Intent: func(m Model) (Model, tea.Cmd) {
				if child != "" {
					return m.selectThread(child)
				}
				return m.openText(name, dialog.Large, func(m Model, width int) []string {
					return m.subagentBody(id, width)
				}), nil
			},
		}
	}
	return items
}

func (m Model) subagentBody(id domain.NodeID, width int) []string {
	if m.activeProj == nil {
		return nil
	}
	i := slices.IndexFunc(m.activeProj.Subagents, func(a domain.Subagent) bool { return a.ID == id })
	if i < 0 {
		return []string{"This subagent is no longer listed"}
	}
	agent := m.activeProj.Subagents[i]
	heading := lipgloss.NewStyle().Foreground(m.palette.Muted).Bold(true)
	lines := []string{subagentPill(m.palette, agent.Status)}
	for _, section := range []struct{ title, text string }{
		{title: "Prompt", text: agent.Prompt},
		{title: "Progress", text: agent.Progress},
		{title: "Result", text: agent.Result},
	} {
		if strings.TrimSpace(section.text) == "" {
			continue
		}
		lines = append(lines, "", heading.Render(section.title))
		for line := range strings.SplitSeq(strings.TrimSpace(section.text), "\n") {
			lines = append(lines, strings.Split(ansi.Wrap(ui.Sanitize(line), max(width, 1), ""), "\n")...)
		}
	}
	return lines
}

func subagentName(agent domain.Subagent) string {
	return cmp.Or(agent.Title, agent.Prompt, string(agent.ID))
}
