package tui

import (
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/transcript"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

func (m Model) transcriptSource(hint transcript.SyncHint) transcript.Source {
	return m.transcriptSourceFor(*m.activeProj, hint)
}

func (m Model) transcriptSourceFor(proj domain.ThreadProjection, hint transcript.SyncHint) transcript.Source {
	providers := m.providers
	_, selection, _, _ := m.currentSelectionSnapshot()
	return transcript.Source{
		Projection:         proj,
		Root:               m.activeWorkspaceDir(),
		Hint:               hint,
		ToolCallVisibility: m.toolCallVisibility,
		RetryDisabled:      !m.defaultConfig.Defaults.UsageLimitRetryEnabled(),
		Now:                m.now(),
		ProviderName: func(id domain.ProviderInstanceID) string {
			for i := range providers {
				if providers[i].InstanceID == id {
					return providerName(providers[i])
				}
			}
			return string(id)
		},
		ModelName: func(id domain.ProviderInstanceID, slug string) string {
			if slug == "" {
				return "default"
			}
			for i := range providers {
				if providers[i].InstanceID == id {
					if model, known := resolveCatalogModelMatch(catalogModels(providers[i], selection), slug); known && model.DisplayName != "" {
						return model.DisplayName
					}
					break
				}
			}
			return slug
		},
	}
}

func (m Model) syncTranscript() Model {
	return m.syncTranscriptWithHint(transcript.SyncHintFull)
}

func (m Model) syncTranscriptWithHint(hint transcript.SyncHint) Model {
	if m.activeProj == nil {
		m.timeline = m.timeline.Clear()
		return m
	}
	m.timeline = m.timeline.Sync(m.transcriptSource(hint))
	return m
}

func (m Model) rebuildTranscript() Model {
	if m.activeProj == nil {
		m.timeline = m.timeline.Clear()
		return m
	}
	m.timeline = m.timeline.Rebuild(m.transcriptSource(transcript.SyncHintFull))
	return m
}

func (m Model) clickTranscript(col, row int) (Model, tea.Cmd) {
	timeline, action := m.timeline.ClickAt(col, row)
	m.timeline = timeline
	switch action := action.(type) {
	case transcript.OpenDiff:
		return m.showDiff(diffSource{kind: diffTurn, checkpoint: action.Checkpoint})
	case transcript.OpenMessage:
		return m.openMessage(action)
	case transcript.OpenBlock:
		return m.openBlockModal(action.Entry)
	default:
		return m, nil
	}
}

func (m Model) inspectFocusedBlock() (Model, tea.Cmd) {
	entry, ok := m.timeline.FocusedEntry()
	if !ok {
		return m, m.setToast(toastInfo, "No transcript block to inspect")
	}
	return m.openBlockModal(entry)
}

func (m Model) openBlockModal(entry transcript.Entry) (Model, tea.Cmd) {
	title, label, text, ok := transcript.BlockText(entry.Block)
	if !ok || strings.TrimSpace(text) == "" {
		return m, m.setToast(toastInfo, "Focused block has no output to inspect")
	}
	sanitized := ui.SanitizeText(text)
	lowerLabel := strings.ToLower(label)
	return m.openText(ui.Sanitize(title), dialog.Large, func(_ Model, width int) []string {
		return strings.Split(ansi.Wrap(sanitized, max(width, 1), ""), "\n")
	}, modelAction("c", "copy", func(m Model) (Model, tea.Cmd) {
		return m, m.copyToClipboard(lowerLabel, sanitized)
	})), nil
}

func (m Model) openMessage(message transcript.OpenMessage) (Model, tea.Cmd) {
	if m.activeProj == nil {
		return m, nil
	}
	threadID := m.activeThreadID
	return m.openList("Message", dialog.Medium, listSource{
		domains: domainThreadProj,
		note:    func(Model) string { return firstLinePreview(message.Text, dialog.Medium) },
		items: func(m Model) []dialog.Item[intent] {
			if m.activeProj == nil {
				return nil
			}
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
