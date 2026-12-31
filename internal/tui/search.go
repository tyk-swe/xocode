package tui

import (
	"context"
	"fmt"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
)

type searchState struct {
	invalidated bool
	input       orchestrator.SearchInput
	page        orchestrator.SearchPage
	cancel      context.CancelFunc
	revision    uint64
	loading     bool
	err         error
}

type searchResult struct {
	revision uint64
	page     orchestrator.SearchPage
	err      error
}

type pendingThreadFind struct {
	threadID   domain.ThreadID
	query      string
	targetID   string
	occurrence int
}

func (m Model) openSearch(query string) (Model, tea.Cmd) {
	return m.openSwitcher(threadsTab, query)
}

func (m Model) openFind(query string) (Model, tea.Cmd) {
	if m.activeThreadID == "" || m.activeProj == nil {
		return m.openSearch(query)
	}
	m.timeline = m.timeline.OpenFind(query)
	return m, nil
}

func (m Model) applyPendingFind() Model {
	if m.pendingFind == nil || m.activeProj == nil || m.activeProj.Thread.ID != m.pendingFind.threadID {
		return m
	}
	pf := *m.pendingFind
	m.pendingFind = nil
	m.timeline = m.timeline.OpenFindAt(pf.query, pf.targetID, pf.occurrence)
	return m
}

func (m Model) syncSearch() (Model, tea.Cmd) {
	var in orchestrator.SearchInput
	for _, d := range m.dialogs {
		if l, ok := d.(listDialog); ok && l.source.search {
			query := l.Query()
			if l.source.matches != "" {
				query = in.Query
			}
			in = orchestrator.SearchInput{Query: query, IncludeArchived: m.showArchived, ThreadID: l.source.matches, Limit: 50}
			if m.searchProject {
				in.ProjectID = m.activeProjectID()
			}
		}
	}
	if in == m.search.input && !m.search.invalidated {
		return m, nil
	}
	return m.fetchSearch(in, 0)
}

func (m Model) fetchSearch(in orchestrator.SearchInput, offset int) (Model, tea.Cmd) {
	if m.search.cancel != nil {
		m.search.cancel()
	}
	rev := m.search.revision + 1
	state := searchState{input: in, revision: rev}
	if in.Query == "" {
		m.search = state
		m.bumpDomain(domainSearch)
		return m, nil
	}
	ctx, cancel := context.WithCancel(m.ctx)
	state.cancel, state.loading = cancel, true
	if offset > 0 {
		state.page = m.search.page
	}
	m.search = state
	m.bumpDomain(domainSearch)
	b := m.backend
	return m, func() tea.Msg {
		defer cancel()
		if offset == 0 {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(160 * time.Millisecond):
			}
		}
		req := in
		req.Offset = offset
		page, err := b.Search(ctx, req)
		return searchResult{rev, page, err}
	}
}

func (m Model) applySearch(msg searchResult) (Model, tea.Cmd) {
	if msg.revision != m.search.revision {
		return m, nil
	}
	m.search.loading, m.search.err = false, msg.err
	if msg.err == nil {
		m.search.page = orchestrator.SearchPage{Matches: slices.Concat(m.search.page.Matches, msg.page.Matches), Next: msg.page.Next}
	}
	m.bumpDomain(domainSearch)
	return m, nil
}

func (m Model) searchNotice() string {
	if m.search.err != nil {
		return formatError(m.search.err)
	}
	if m.search.loading {
		return "Searching conversations…"
	}
	if m.search.input.Query == "" {
		if count := m.hiddenListedThreadCount(); count == 1 {
			return "1 thread hidden by tag"
		} else if count > 1 {
			return fmt.Sprintf("%d threads hidden by tag", count)
		}
		return ""
	}
	scope := "all projects"
	if m.searchProject {
		scope = m.projectTitle(m.activeProjectID())
	}
	var hidden map[domain.ThreadID]struct{}
	if m.search.input.ThreadID == "" {
		hidden = m.hiddenThreadIDs()
	}
	visibleCount, hiddenCount := 0, 0
	for _, hit := range m.search.page.Matches {
		if _, isHidden := hidden[hit.ThreadID]; isHidden {
			hiddenCount++
			continue
		}
		visibleCount++
	}
	matchLabel := fmt.Sprintf("%d matches", visibleCount)
	if visibleCount == 1 {
		matchLabel = "1 match"
	}
	if hiddenCount > 0 {
		return fmt.Sprintf("%s (%d hidden by tag) · %s", matchLabel, hiddenCount, scope)
	}
	return matchLabel + " · " + scope
}

func (m Model) searchThreads() []dialog.Item[intent] {
	items := m.threadItems()
	return slices.DeleteFunc(items, func(item dialog.Item[intent]) bool {
		id := domain.ThreadID(item.Key)
		return slices.ContainsFunc(m.search.page.Matches, func(h orchestrator.ThreadSearchMatch) bool { return h.ThreadID == id })
	})
}

func (m Model) searchHits(query string) []dialog.Item[intent] {
	if query != m.search.input.Query {
		return nil
	}
	var hidden map[domain.ThreadID]struct{}
	if m.search.input.ThreadID == "" {
		hidden = m.hiddenThreadIDs()
	}
	var items []dialog.Item[intent]
	for _, hit := range m.search.page.Matches {
		if _, isHidden := hidden[hit.ThreadID]; isHidden {
			continue
		}
		item := dialog.Item[intent]{Title: hit.Title, Key: string(hit.ThreadID), Category: "Matches", Description: oneLine(hit.Snippet), Hint: hit.Source}
		if m.search.input.ThreadID != "" {
			item.Key = string(hit.MessageID)
			item.Title = item.Description
			item.Description = hit.MessageCreatedAt.Local().Format("Jan 2 15:04")
		}
		item.Intent = func(m Model) (Model, tea.Cmd) {
			if m.search.input.ThreadID != "" {
				m = m.popDialog()
			}
			next, cmd := m.selectThread(hit.ThreadID)
			next.pendingFind = &pendingThreadFind{
				threadID:   hit.ThreadID,
				query:      query,
				targetID:   string(hit.MessageID),
				occurrence: 0,
			}
			if next.activeThreadID == hit.ThreadID && next.activeProj != nil {
				next = next.applyPendingFind()
			}
			return next, cmd
		}
		items = append(items, item)
	}
	if m.search.page.Next > 0 && !m.search.loading {
		items = append(items, dialog.Item[intent]{Title: "Load more matches", KeepOpen: true, Intent: func(m Model) (Model, tea.Cmd) { return m.fetchSearch(m.search.input, m.search.page.Next) }})
	}
	return items
}

func (m Model) openMatches(id domain.ThreadID) (Model, tea.Cmd) {
	if m.search.input.Query == "" {
		return m, m.setToast(toastError, "Enter a search query first")
	}
	return m.openList("Matching messages", dialog.Large, listSource{search: true, matches: id, domains: domainSearch | domainThreads, items: func(m Model) []dialog.Item[intent] { return m.searchHits(m.search.input.Query) }, note: Model.searchNotice})
}
