package tui

import (
	"context"
	"encoding/json"
	"slices"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/workflow"
)

func (m Model) workflowTools() (Model, tea.Cmd) {
	return m.menu("Workflow tools", "", []dialog.Item[intent]{
		option("Shared workflow store", func(m Model) (Model, tea.Cmd) { return m.storeEntries("") }),
		option("Project hooks", func(m Model) (Model, tea.Cmd) { return m.hooks(workflow.HookRequest{ProjectID: m.activeProjectID()}) }),
		option("Filter runs and questions", Model.workflowFilters),
		option("Signal a wait or withdraw a question", Model.workflowWaits),
	})
}

func (m Model) workflowFilters() (Model, tea.Cmd) {
	return m.form("Filter workflows", []dialog.Field{{Label: "Tag", Value: m.workflowLabels.Tag}, {Label: "Subject", Value: m.workflowLabels.Subject}, {Label: "Question kind", Value: m.askKind}}, func(v []string) intent {
		return func(m Model) (Model, tea.Cmd) {
			m.workflowLabels = workflow.Labels{Tag: v[0], Subject: v[1]}
			m.askKind = v[2]
			m.bumpDomain(domainWorkflows)
			return m, nil
		}
	})
}

func (m Model) workflowWaits() (Model, tea.Cmd) {
	var items []dialog.Item[intent]
	for _, w := range m.projectWorkflows() {
		for _, step := range w.Steps {
			if step.Status != domain.WorkflowStepWaiting {
				continue
			}
			addr := workflow.SignalAddress{RunID: w.Run.ID, Wait: step.Name}
			label := w.Run.WorkflowName + " " + step.Name + " " + string(w.Run.ID)
			items = append(items, option("Signal "+label, func(m Model) (Model, tea.Cmd) {
				return m.editText("Signal JSON", "", func(value string) intent {
					return func(m Model) (Model, tea.Cmd) { return m.resumeWait(addr, value, false) }
				})
			}))
			if step.Kind == domain.WorkflowStepAsk {
				items = append(items, option("Withdraw "+label, func(m Model) (Model, tea.Cmd) {
					return m.form("Withdraw "+step.Name, []dialog.Field{{Label: "Reason"}}, func(v []string) intent {
						return func(m Model) (Model, tea.Cmd) { return m.resumeWait(addr, v[0], true) }
					})
				}))
			}
		}
	}
	return m.menuWithEmpty("Workflow waits", "", "No waiting workflow steps", items)
}

func (m Model) resumeWait(addr workflow.SignalAddress, value string, withdraw bool) (Model, tea.Cmd) {
	pid := m.activeProjectID()
	return mutateOperation(m, "Resume "+addr.Wait, func(ctx context.Context, b Backend) (domain.WorkflowRun, error) {
		wait, err := b.FindWorkflowWait(ctx, pid, addr)
		if err != nil {
			return domain.WorkflowRun{}, err
		}
		if withdraw {
			return b.WithdrawWorkflowAsk(ctx, wait, value)
		}
		return b.SignalWorkflow(ctx, wait, json.RawMessage(value))
	}, func(m Model, run domain.WorkflowRun) (Model, tea.Cmd) {
		return m.closeDialogs(), m.loadWorkflowsCmd(run.ProjectID)
	}, nil)
}

func (m Model) hooks(req workflow.HookRequest) (Model, tea.Cmd) {
	return operation(m, "Workflow hooks", func(ctx context.Context, b Backend) ([]workflow.Hook, error) { return b.WorkflowHooks(ctx, req) }, func(m Model, hooks []workflow.Hook) (Model, tea.Cmd) {
		var items []dialog.Item[intent]
		for _, hook := range hooks {
			if req.Reveal {
				return m.details(hook.Workflow+" "+hook.Name, hook.URL), nil
			}
			items = append(items, option(hook.Workflow+" "+hook.Name, func(m Model) (Model, tea.Cmd) {
				return m.confirm("reveal private URL", hook.Workflow+" "+hook.Name, func(m Model) (Model, tea.Cmd) {
					return m.hooks(workflow.HookRequest{ProjectID: req.ProjectID, Workflow: hook.Workflow, Name: hook.Name, Reveal: true})
				})
			}))
		}
		return m.menuWithEmpty("Project hooks", "Select a hook to reveal its URL", "No project hooks configured", items)
	}, nil)
}

func (m Model) storeEntries(prefix string) (Model, tea.Cmd) {
	return operation(m, "Shared workflow store", func(ctx context.Context, b Backend) ([]workflow.Entry, error) {
		return b.WorkflowStore(ctx, workflow.StoreRequest{Action: "list", Key: prefix})
	}, func(m Model, entries []workflow.Entry) (Model, tea.Cmd) {
		items := []dialog.Item[intent]{
			option("Filter by prefix", func(m Model) (Model, tea.Cmd) {
				return m.form("Filter", []dialog.Field{{Label: "Prefix", Value: prefix}}, func(v []string) intent { return func(m Model) (Model, tea.Cmd) { return m.storeEntries(v[0]) } })
			}),
			option("Set JSON value", func(m Model) (Model, tea.Cmd) {
				return m.form("Store", []dialog.Field{{Label: "Key", Required: true}}, func(v []string) intent {
					return func(m Model) (Model, tea.Cmd) { return m.editEntry(workflow.Entry{Key: v[0]}) }
				})
			}),
		}
		for _, entry := range entries {
			items = append(items, option(entry.Key, func(m Model) (Model, tea.Cmd) {
				return m.menu(entry.Key, "", []dialog.Item[intent]{
					option("Inspect", func(m Model) (Model, tea.Cmd) { return m.details(entry.Key, pretty(entry.Value)), nil }),
					option("Edit", func(m Model) (Model, tea.Cmd) { return m.editEntry(entry) }),
					option("Delete", func(m Model) (Model, tea.Cmd) {
						return m.confirm("delete entry", entry.Key, func(m Model) (Model, tea.Cmd) {
							return m.writeEntry(workflow.StoreRequest{Action: "delete", Key: entry.Key})
						})
					}),
				})
			}))
		}
		return m.menu("Shared workflow store", prefix, items)
	}, nil)
}

func (m Model) editEntry(e workflow.Entry) (Model, tea.Cmd) {
	editor, cmd := dialog.NewEditor(m.palette, "JSON value for "+e.Key, "save", string(e.Value), func(value string) intent {
		return func(m Model) (Model, tea.Cmd) {
			return m.writeEntry(workflow.StoreRequest{Action: "set", Key: e.Key, Value: json.RawMessage(value)})
		}
	})
	editor = editor.WithValidator(func(value string) string {
		if !json.Valid([]byte(value)) {
			return "Enter valid JSON"
		}
		return ""
	})
	return m.pushDialog(editor), cmd
}

func (m Model) writeEntry(req workflow.StoreRequest) (Model, tea.Cmd) {
	return mutateOperation(m, "Workflow store", func(ctx context.Context, b Backend) ([]workflow.Entry, error) { return b.WorkflowStore(ctx, req) }, func(m Model, _ []workflow.Entry) (Model, tea.Cmd) { return m.storeEntries("") }, nil)
}

func (m Model) matchesWorkflow(w WorkflowOverview) bool {
	return m.workflowLabels.Matches(w.Run) && (m.askKind == "" || slices.ContainsFunc(w.Asks, func(a domain.WorkflowAsk) bool { return a.Kind == m.askKind }))
}
