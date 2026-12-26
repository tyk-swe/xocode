package tui

import (
	"fmt"
	"maps"
	"slices"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/diffview"
)

type reviewKey struct{ url, sha string }

type feedback struct {
	selection    diffview.Selection
	source, text string
}

func (m Model) feedback() []feedback {
	if m.diff != nil && m.diff.source.public {
		return m.reviews[reviewKey{m.diff.source.pr, m.diff.source.sha}]
	}
	return m.privateFeedback
}

func (m Model) withFeedback(items []feedback) Model {
	if m.diff != nil && m.diff.source.public {
		drafts := maps.Clone(m.reviews)
		if drafts == nil {
			drafts = map[reviewKey][]feedback{}
		}
		drafts[reviewKey{m.diff.source.pr, m.diff.source.sha}] = items
		m.reviews = drafts
	} else {
		m.privateFeedback = items
	}
	return m
}

func (m Model) clearReviewFeedback(pr, sha string) Model {
	key := reviewKey{pr, sha}
	if _, ok := m.reviews[key]; !ok {
		return m
	}
	drafts := maps.Clone(m.reviews)
	delete(drafts, key)
	m.reviews = drafts
	return m
}

func (m Model) trimReviewFeedback(pr, sha string, published int) Model {
	if published <= 0 {
		return m
	}
	key := reviewKey{pr, sha}
	existing := m.reviews[key]
	if len(existing) == 0 {
		return m
	}
	drafts := maps.Clone(m.reviews)
	if published >= len(existing) {
		delete(drafts, key)
	} else {
		drafts[key] = slices.Clone(existing[published:])
	}
	m.reviews = drafts
	return m
}

func (m Model) commentSelection() (Model, tea.Cmd) {
	selection, err := m.diff.view.Selection()
	if err != nil {
		return m, m.setToast(toastError, formatError(err))
	}
	source := m.diff.source
	name := m.diffTitle(source)
	switch source.kind {
	case diffTurn:
		name += " " + string(source.checkpoint)
	case diffCommit:
		name = "Commit " + source.commit
	}
	return m.editComment(-1, feedback{selection: selection, source: name})
}

func (m Model) editComment(index int, f feedback) (Model, tea.Cmd) {
	title := "Private feedback"
	if m.diff.source.public {
		title = "Public review draft"
	}
	return m.editText(title+" · "+f.selection.Label(), f.text, func(text string) intent {
		return func(m Model) (Model, tea.Cmd) {
			items := slices.Clone(m.feedback())
			updated := feedback{f.selection, f.source, text}
			if index < 0 {
				items = append(items, updated)
			} else {
				items[index] = updated
				m = m.closeDialogs()
			}
			return m.withFeedback(items).withDiffView(m.diff.view.ClearSelection()), nil
		}
	})
}

func (m Model) editFeedback() (Model, tea.Cmd) {
	var items []dialog.Item[intent]
	for i, f := range m.feedback() {
		item := option(f.selection.Label(), func(m Model) (Model, tea.Cmd) {
			remove := option("Remove", func(m Model) (Model, tea.Cmd) {
				return m.withFeedback(slices.Delete(slices.Clone(m.feedback()), i, i+1)), nil
			})
			remove.Transition = dialog.TransitionCloseAll
			return m.menu(f.selection.Label(), f.text, []dialog.Item[intent]{
				option("Edit", func(m Model) (Model, tea.Cmd) { return m.editComment(i, f) }),
				remove,
				option("View captured code", func(m Model) (Model, tea.Cmd) {
					return m.details(f.source, f.selection.Feedback(f.source, f.text)), nil
				}),
			})
		})
		item.Key = fmt.Sprint(i)
		item.Description = oneLine(f.text)
		items = append(items, item)
	}
	return m.menuWithEmpty("Pending feedback", "", "No pending feedback", items)
}

func (m Model) finishFeedback() Model {
	if !m.diff.source.public {
		for _, f := range m.privateFeedback {
			m = m.withComposer(m.composer.Reference("Diff "+f.selection.Label(), f.selection.Feedback(f.source, f.text)))
		}
		m.privateFeedback = nil
	}
	return m.closeDiff()
}

func (m Model) publishReview() (Model, tea.Cmd) {
	source := m.diff.source
	if !source.public || len(m.feedback()) == 0 {
		return m, m.setToast(toastError, "Open a public PR diff and add comments first")
	}
	req := forge.PRRequest{Target: m.target(), Action: "review", PR: source.pr, ExpectedHeadSHA: source.sha, Verdict: "comment"}
	for _, f := range m.feedback() {
		s := f.selection
		line := forge.ReviewLineComment{Path: s.File, OldPath: s.Previous, Side: "RIGHT", Line: s.End, OldLine: s.OldLine, Body: f.text}
		if s.Side == "old" {
			line.Side = "LEFT"
		}
		if s.End > s.Start {
			line.StartLine = s.Start
		}
		req.Comments = append(req.Comments, line)
	}
	return m.confirmPR(req)
}
