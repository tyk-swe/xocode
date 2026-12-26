package tui

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

type workflowDefinitions struct {
	project domain.ProjectID
	defs    []WorkflowDefinition
}

func (m Model) projectWorkflows() []WorkflowOverview {
	project := m.activeProjectID()
	return slices.DeleteFunc(slices.Clone(m.workflows), func(w WorkflowOverview) bool { return w.Run.ProjectID != project })
}

func (m Model) projectWorkflowDefs() []WorkflowDefinition {
	if m.workflowDefs.project != m.activeProjectID() {
		return nil
	}
	return m.workflowDefs.defs
}

func (m Model) showWorkflows(args []string) (Model, tea.Cmd) {
	if len(args) > 0 && args[0] == "tools" {
		return m.workflowTools()
	}
	if len(args) == 0 || !strings.EqualFold(args[0], "resume") {
		return m.openWorkflows()
	}
	if len(args) > 1 {
		return m, m.resumeWorkflowCmd(domain.WorkflowRunID(args[1]))
	}
	workflows := m.projectWorkflows()
	i := slices.IndexFunc(workflows, func(w WorkflowOverview) bool { return domain.CanResumeWorkflowRun(w.Run.Status) })
	if i < 0 {
		return m, m.setToast(toastError, "No workflow run can be resumed")
	}
	return m, m.resumeWorkflowCmd(workflows[i].Run.ID)
}

func (m Model) openWorkflows() (Model, tea.Cmd) {
	resume := keyAction(keymap.DialogResume, "resume", false, func(m Model, selected string) (Model, tea.Cmd) {
		workflow, ok := m.findWorkflow(domain.WorkflowRunID(selected))
		if !ok || !domain.CanResumeWorkflowRun(workflow.Run.Status) {
			return m, m.setToast(toastError, "That workflow run cannot be resumed")
		}
		return m, m.resumeWorkflowCmd(workflow.Run.ID)
	})
	cancel := keyAction(keymap.DialogCancel, "cancel", true, func(m Model, selected string) (Model, tea.Cmd) {
		workflow, ok := m.findWorkflow(domain.WorkflowRunID(selected))
		if !ok || domain.IsWorkflowRunTerminal(workflow.Run.Status) {
			return m, m.setToast(toastError, "That workflow run cannot be cancelled")
		}
		return m, m.cancelWorkflowCmd(workflow.Run.ID, "Cancelled from TUI")
	})
	m, cmd := m.openList("Workflows", dialog.Large, listSource{
		domains: domainWorkflows | domainThreadProj | domainTheme,
		items:   Model.workflowItems,
		note:    func(Model) string { return keymap.DialogTools + " · store, hooks, filters and signals" },
		empty:   "No workflow runs or definitions",
	}, resume, cancel, modelAction(keymap.DialogTools, "tools", Model.workflowTools))
	if project := m.activeProjectID(); project != "" {
		return m, tea.Batch(cmd, m.loadWorkflowsCmd(project), m.loadWorkflowDefsCmd(project))
	}
	return m, cmd
}

func (m Model) workflowItems() []dialog.Item[intent] {
	workflows, defs := m.projectWorkflows(), m.projectWorkflowDefs()
	items := make([]dialog.Item[intent], 0, len(workflows)+len(defs))
	for _, workflow := range workflows {
		if !m.matchesWorkflow(workflow) {
			continue
		}
		id := workflow.Run.ID
		item := dialog.Item[intent]{
			Key:      string(id),
			Keywords: strings.Join(workflow.Run.Tags, " ") + " " + workflow.Run.Subject,
			Category: "Runs",
			Title:    oneLine(workflowName(workflow)),
			Hint:     string(workflow.Run.Status),
			KeepOpen: true,
			Intent:   func(m Model) (Model, tea.Cmd) { return m.openWorkflow(id), nil },
		}
		if name := workflow.Run.WorkflowName; name != item.Title {
			item.Description = oneLine(name)
		}
		if pendingAsk(workflow) != nil {
			item.Marker, item.MarkerColor, item.Hint = "?", m.palette.Warning, "needs answer"
			item.Intent = func(m Model) (Model, tea.Cmd) { return m.openWorkflowAsk(id) }
		}
		items = append(items, item)
	}
	project := m.workflowDefs.project
	for _, def := range defs {
		items = append(items, dialog.Item[intent]{
			Key:         "def:" + def.Name,
			Category:    "Start workflow",
			Title:       oneLine(def.Name),
			Description: oneLine(def.Description),
			Hint:        pluralize(def.StepCount, "step") + " · run",
			KeepOpen:    len(def.Inputs) > 0,
			Intent: func(m Model) (Model, tea.Cmd) {
				return m.openStartWorkflow(project, def)
			},
		})
	}
	return items
}

func (m Model) openStartWorkflow(projectID domain.ProjectID, def WorkflowDefinition) (Model, tea.Cmd) {
	if len(def.Inputs) == 0 {
		return m, tea.Batch(m.setToast(toastInfo, "Starting workflow "+def.Name+"…"), m.startWorkflowCmd(projectID, def.Name, nil))
	}
	fields := make([]dialog.Field, len(def.Inputs))
	for i, spec := range def.Inputs {
		fields[i] = dialog.Field{
			Label:       spec.Name,
			Required:    spec.Required,
			Value:       spec.Default,
			Placeholder: cmp.Or(spec.Description, spec.Name),
		}
	}
	form, cmd := dialog.NewForm(m.palette, "Run "+def.Name, "start", fields, func(values []string) intent {
		return func(m Model) (Model, tea.Cmd) {
			inputs := make(map[string]any, len(def.Inputs))
			for i, spec := range def.Inputs {
				if values[i] != "" {
					inputs[spec.Name] = values[i]
				}
			}
			return m.closeDialogs(), tea.Batch(m.setToast(toastInfo, "Starting workflow "+def.Name+"…"), m.startWorkflowCmd(projectID, def.Name, inputs))
		}
	})
	return m.pushDialog(form), cmd
}

func (m Model) openWorkflow(id domain.WorkflowRunID) Model {
	title := "Workflow"
	if workflow, ok := m.findWorkflow(id); ok {
		title = oneLine(workflowName(workflow))
	}
	return m.openTextWithDomains(title, dialog.Large, domainWorkflows|domainTheme, func(m Model, width int) []string {
		workflow, ok := m.findWorkflow(id)
		if !ok {
			return []string{"This workflow run is no longer listed"}
		}
		return append([]string{workflowPill(m.palette, workflow.Run.Status), ""}, stepLines(m.palette, workflow, width)...)
	})
}

func (m Model) openWorkflowAsk(id domain.WorkflowRunID) (Model, tea.Cmd) {
	title := "Workflow question"
	workflow, ok := m.findWorkflow(id)
	if ok {
		title = oneLine(workflowName(workflow))
	}
	if ok {
		if ask := pendingAsk(workflow); ask != nil && len(ask.Choices) == 0 {
			return m.openWorkflowAskFreeText(workflow, *ask)
		}
	}
	return m.openList(title, dialog.Large, listSource{
		domains: domainWorkflows | domainTheme,
		key:     func(m Model) any { return m.width },
		note: func(m Model) string {
			workflow, ok := m.findWorkflow(id)
			ask := pendingAsk(workflow)
			if !ok || ask == nil {
				return "This question has been answered"
			}
			noteWidth := max(min(dialog.Large, m.width-2)-8, 1)
			steps := stepLines(m.palette, workflow, noteWidth)
			return strings.Join(append(steps, "", ui.Sanitize(strings.TrimSpace(ask.Question))), "\n")
		},
		items: func(m Model) []dialog.Item[intent] {
			workflow, _ := m.findWorkflow(id)
			if ask := pendingAsk(workflow); ask != nil {
				return answerItems(id, *ask)
			}
			return nil
		},
	})
}

func (m Model) openWorkflowAskFreeText(workflow WorkflowOverview, ask domain.WorkflowAsk) (Model, tea.Cmd) {
	noteWidth := max(min(dialog.Large, m.width-2)-8, 1)
	note := strings.Join(append(stepLines(m.palette, workflow, noteWidth), "", ui.Sanitize(strings.TrimSpace(ask.Question))), "\n")
	form, cmd := dialog.NewForm(m.palette, oneLine(workflowName(workflow)), "submit", []dialog.Field{
		{Label: "Answer", Placeholder: "Type your answer", Required: true},
	}, func(values []string) intent {
		return func(m Model) (Model, tea.Cmd) {
			return m.closeDialogs(), m.answerWorkflowAskCmd(AnswerWorkflowAskInput{
				RunID:  workflow.Run.ID,
				AskID:  ask.ID,
				Choice: values[0],
			})
		}
	})
	return m.pushDialog(form.WithWidth(dialog.Large).WithNote(note)), cmd
}

func answerItems(id domain.WorkflowRunID, ask domain.WorkflowAsk) []dialog.Item[intent] {
	choices := ask.Choices
	items := make([]dialog.Item[intent], len(choices))
	for i, choice := range choices {
		input := AnswerWorkflowAskInput{RunID: id, AskID: ask.ID, Choice: cmp.Or(choice.Value, choice.Label)}
		title := oneLine(cmp.Or(choice.Label, choice.Value))
		item := dialog.Item[intent]{
			Key:         input.Choice,
			Title:       title,
			Description: oneLine(choice.Description),
			KeepOpen:    choice.RequireReason,
			Intent: func(m Model) (Model, tea.Cmd) {
				if choice.RequireReason {
					return m.openWorkflowAskReason(input, title)
				}
				return m, m.answerWorkflowAskCmd(input)
			},
		}
		if choice.RequireReason {
			item.Hint = "requires reason"
		} else {
			item.Transition = dialog.TransitionCloseAll
		}
		items[i] = item
	}
	return items
}

func (m Model) openWorkflowAskReason(input AnswerWorkflowAskInput, choiceLabel string) (Model, tea.Cmd) {
	form, cmd := dialog.NewForm(m.palette, "Reason for "+choiceLabel, "submit", []dialog.Field{
		{Label: "Reason", Placeholder: "Required", Required: true},
	}, func(values []string) intent {
		return func(m Model) (Model, tea.Cmd) {
			answer := input
			answer.Reason = values[0]
			return m.closeDialogs(), m.answerWorkflowAskCmd(answer)
		}
	})
	return m.pushDialog(form), cmd
}

func stepLines(palette ui.Palette, workflow WorkflowOverview, width int) []string {
	lines := make([]string, len(workflow.Steps))
	for i, step := range workflow.Steps {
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
		name := ui.Truncate(oneLine(fmt.Sprintf("%s (%s)", step.Name, step.Kind)), max(width-2, 1))
		lines[i] = ui.Fg(color).Render(icon) + " " + name
	}
	return lines
}

func (m Model) findWorkflow(id domain.WorkflowRunID) (WorkflowOverview, bool) {
	if i := slices.IndexFunc(m.workflows, func(w WorkflowOverview) bool { return w.Run.ID == id }); i >= 0 {
		return m.workflows[i], true
	}
	return WorkflowOverview{}, false
}

func workflowName(workflow WorkflowOverview) string {
	return cmp.Or(workflow.Run.Title, workflow.Run.WorkflowName)
}

func pendingAsk(workflow WorkflowOverview) *domain.WorkflowAsk {
	if i := slices.IndexFunc(workflow.Asks, func(a domain.WorkflowAsk) bool { return a.Status == domain.WorkflowAskPending }); i >= 0 {
		return &workflow.Asks[i]
	}
	return nil
}

func (m Model) openSubagents() (Model, tea.Cmd) {
	return m.openList("Subagents", dialog.Large, listSource{domains: domainThreadProj, items: Model.subagentItems, empty: "No subagents"})
}

func (m Model) hasVisibleSubagents() bool {
	if m.activeProj == nil || len(m.activeProj.Subagents) == 0 {
		return false
	}
	if !slices.ContainsFunc(m.activeProj.Runs, func(r domain.Run) bool { return r.Hidden() }) {
		return true
	}
	if slices.ContainsFunc(m.activeProj.Subagents, func(agent domain.Subagent) bool { return agent.RunID == nil }) {
		return true
	}
	hidden := domain.HiddenRuns(m.activeProj.Runs)
	return slices.ContainsFunc(m.activeProj.Subagents, func(agent domain.Subagent) bool { return !hidden(agent.RunID) })
}

func (m Model) visibleSubagents() []domain.Subagent {
	if m.activeProj == nil || len(m.activeProj.Subagents) == 0 {
		return nil
	}
	hidden := domain.HiddenRuns(m.activeProj.Runs)
	return slices.DeleteFunc(slices.Clone(m.activeProj.Subagents), func(agent domain.Subagent) bool { return hidden(agent.RunID) })
}

func (m Model) subagentItems() []dialog.Item[intent] {
	agents := m.visibleSubagents()
	items := make([]dialog.Item[intent], len(agents))
	for i, agent := range agents {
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
			KeepOpen:    child == "",
			Intent: func(m Model) (Model, tea.Cmd) {
				if child != "" {
					return m.selectThread(child)
				}
				return m.openTextWithDomains(name, dialog.Large, domainThreadProj|domainTheme, func(m Model, width int) []string {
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
	heading := ui.Fg(m.palette.Muted).Bold(true)
	lines := []string{subagentPill(m.palette, agent.Status)}
	for _, section := range []struct{ title, text string }{
		{"Prompt", agent.Prompt}, {"Progress", agent.Progress}, {"Result", agent.Result},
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
