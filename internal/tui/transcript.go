package tui

import (
	"slices"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/transcript"
)

func (m Model) syncTranscript() Model {
	if m.activeProj == nil {
		m.timeline = m.timeline.Clear()
		return m
	}
	m.timeline = m.timeline.Show(m.activeProj.Thread.ID, transcript.Build(transcript.Source{
		Projection: *m.activeProj,
		Root:       m.activeWorkspaceDir(),
		ProviderName: func(instance domain.ProviderInstanceID) string {
			if probe := m.findProvider(instance); probe != nil {
				return providerName(*probe)
			}
			return string(instance)
		},
		ModelName: func(instance domain.ProviderInstanceID, slug string) string {
			if model, known := m.catalogModel(instance, slug); known && model.DisplayName != "" {
				return model.DisplayName
			}
			return slug
		},
	}))
	return m
}

func (m Model) clickTranscript(row int) (Model, tea.Cmd) {
	timeline, action := m.timeline.Click(row)
	m.timeline = timeline
	switch action := action.(type) {
	case transcript.OpenDiff:
		return m.showDiff(diffSource{kind: diffTurn, checkpoint: action.Checkpoint})
	case transcript.OpenMessage:
		return m.openMessage(action)
	default:
		return m, nil
	}
}

func (m Model) openMessage(message transcript.OpenMessage) (Model, tea.Cmd) {
	if m.activeProj == nil {
		return m, nil
	}
	threadID := m.activeThreadID
	return m.openList("Message", dialog.Medium, listSource{
		note: func(Model) string { return firstLinePreview(message.Text, dialog.Medium) },
		items: func(m Model) []dialog.Item[intent] {
			fork := dialog.Item[intent]{Key: "fork", Title: "Fork from here"}
			earlier := slices.DeleteFunc(keptRuns(m.activeProj), func(run domain.Run) bool { return run.Ordinal >= message.Turn })
			if len(earlier) == 0 {
				fork.Disabled, fork.Hint = true, "first message"
			} else {
				fork.Intent = func(m Model) (Model, tea.Cmd) {
					return m, m.forkThreadCmd(ForkThreadInput{
						SourceThreadID: threadID,
						SourcePoint:    domain.ThreadForkSourcePoint{Type: "run", RunID: earlier[len(earlier)-1].ID},
					}, message.Text)
				}
			}
			return []dialog.Item[intent]{
				{Key: "revert", Title: "Revert to here", Intent: func(m Model) (Model, tea.Cmd) { return m.revertTurn(message.Turn) }},
				fork,
			}
		},
	})
}
