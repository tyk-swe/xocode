package tui

import (
	"context"
	"fmt"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/prompt"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/transcript"
)

type suggestionsMsg struct {
	revision uint64
	choices  []prompt.Choice
	err      error
}

func (m Model) target() domain.WorkspaceTarget {
	return domain.WorkspaceTarget{ThreadID: m.activeThreadID, ProjectID: m.activeProjectID()}
}

func (m Model) syncReferences() (Model, tea.Cmd) {
	in := prompt.Suggestions{Target: m.target(), Token: m.composer.Token()}
	if in == m.suggest {
		return m, nil
	}
	if m.suggestCancel != nil {
		m.suggestCancel()
	}
	m.suggest = in
	m.suggestRev++
	rev := m.suggestRev
	m = m.withComposer(m.composer.WithChoices(nil))
	if in.Token == "" {
		return m, nil
	}
	ctx, cancel := context.WithCancel(m.ctx)
	m.suggestCancel = cancel
	b := m.backend
	return m, func() tea.Msg {
		defer cancel()
		if in.Token[0] == '#' {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(180 * time.Millisecond):
			}
		}
		choices, err := b.Suggest(ctx, in)
		return suggestionsMsg{rev, choices, err}
	}
}

func (m Model) openQuotes() (Model, tea.Cmd) {
	if m.activeProj == nil {
		return m, m.setToast(toastError, "Open a thread with a reply or plan")
	}
	return m.openList("Quote reply or plan", dialog.Large, listSource{domains: domainThreadProj | domainProviders, items: func(m Model) []dialog.Item[intent] {
		if m.activeProj == nil {
			return nil
		}
		var items []dialog.Item[intent]
		for _, entry := range slices.Backward(transcript.Build(transcript.Source{Projection: *m.activeProj, Root: m.activeWorkspaceDir(), ProviderName: m.providerDisplayName, ModelName: m.modelDisplayName})) {
			var label, text string
			switch block := entry.Block.(type) {
			case transcript.Reply:
				label, text = "Reply", block.Text
			case transcript.Plan:
				label, text = "Plan", block.Markdown
			default:
				continue
			}
			items = append(items, dialog.Item[intent]{Key: entry.Key, Title: firstLinePreview(text, 70), Hint: label, Intent: func(m Model) (Model, tea.Cmd) {
				editor, cmd := dialog.NewEditor(m.palette, fmt.Sprintf("Select %s excerpt by editing", label), "quote", text, func(excerpt string) intent {
					return func(m Model) (Model, tea.Cmd) {
						return m.withComposer(m.composer.Reference("Quote "+label, prompt.Quote(excerpt))), nil
					}
				})
				return m.pushDialog(editor), cmd
			}})
		}
		return items
	}})
}
