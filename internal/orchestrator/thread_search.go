package orchestrator

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
)

type ThreadSearchMatch struct {
	MessageID        domain.MessageID `json:"messageId,omitempty"`
	ThreadID         domain.ThreadID  `json:"threadId"`
	ProjectID        domain.ProjectID `json:"projectId"`
	Title            string           `json:"title"`
	Source           string           `json:"source"`
	Snippet          string           `json:"snippet,omitempty"`
	MessageCreatedAt *time.Time       `json:"messageCreatedAt,omitempty"`
}

func (e *Threads) SearchThreads(ctx context.Context, query string, projectID domain.ProjectID, requestedLimit int) ([]ThreadSearchMatch, error) {
	if strings.TrimSpace(query) == "" {
		return nil, nil
	}
	page, err := e.Search(ctx, SearchInput{Query: query, ProjectID: projectID, Limit: requestedLimit})
	return page.Matches, err
}

type SearchInput struct {
	Query           string
	ProjectID       domain.ProjectID
	ThreadID        domain.ThreadID
	IncludeArchived bool
	Offset, Limit   int
}

type SearchPage struct {
	Matches []ThreadSearchMatch `json:"matches"`
	Next    int                 `json:"next,omitempty"`
}

func (e *Threads) Search(ctx context.Context, in SearchInput) (SearchPage, error) {
	needle := strings.ToLower(strings.TrimSpace(in.Query))
	if len(needle) >= 2 && needle[0] == '"' && needle[len(needle)-1] == '"' {
		needle = needle[1 : len(needle)-1]
	}
	if needle == "" || in.Offset < 0 {
		return SearchPage{}, fmt.Errorf("enter a search query and a nonnegative offset")
	}
	limit := in.Limit
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	search := e.store.ThreadSearch()
	filter := store.ThreadListFilter{ProjectID: in.ProjectID, ThreadID: in.ThreadID, IncludeArchived: in.IncludeArchived}
	page := SearchPage{Matches: make([]ThreadSearchMatch, 0, limit)}
	size := utf8.RuneCountInString(needle)

	appendMessages := func(exclude []domain.ThreadID, remainingLimit, remainingOffset int) error {
		rows, err := search.SearchMessages(ctx, store.MessageSearchFilter{
			ThreadListFilter: filter,
			Needle:           needle,
			ExcludeThreadIDs: exclude,
			Limit:            remainingLimit + 1,
			Offset:           remainingOffset,
		})
		if err != nil {
			return err
		}
		if len(rows) > remainingLimit {
			page.Next = in.Offset + limit
			rows = rows[:remainingLimit]
		}
		for _, row := range rows {
			pos := strings.Index(row.TextLower, needle)
			if pos < 0 {
				continue
			}
			at := row.CreatedAt
			page.Matches = append(page.Matches, ThreadSearchMatch{
				ThreadID:         row.ThreadID,
				ProjectID:        row.ProjectID,
				Title:            row.ThreadTitle,
				Source:           row.Source,
				MessageID:        row.MessageID,
				MessageCreatedAt: &at,
				Snippet:          searchSnippet(row.Text, utf8.RuneCountInString(row.TextLower[:pos]), size),
			})
		}
		return nil
	}

	if in.ThreadID != "" {
		if err := appendMessages(nil, limit, in.Offset); err != nil {
			return SearchPage{}, err
		}
		return page, nil
	}

	threads, err := search.List(ctx, filter)
	if err != nil {
		return SearchPage{}, err
	}
	seen := make(map[domain.ThreadID]bool)
	var exclude []domain.ThreadID
	skipped := 0
	matchMetadata := func(sh store.SearchableThread, source, text string) bool {
		if seen[sh.ID] {
			return false
		}
		lower := strings.ToLower(text)
		pos := strings.Index(lower, needle)
		if pos < 0 {
			return false
		}
		seen[sh.ID] = true
		exclude = append(exclude, sh.ID)
		if skipped < in.Offset {
			skipped++
			return false
		}
		if len(page.Matches) == limit {
			page.Next = in.Offset + limit
			return true
		}
		page.Matches = append(page.Matches, ThreadSearchMatch{
			ThreadID:  sh.ID,
			ProjectID: sh.ProjectID,
			Title:     sh.Title,
			Source:    source,
			Snippet:   searchSnippet(text, utf8.RuneCountInString(lower[:pos]), size),
		})
		return false
	}

	for _, sh := range threads {
		if matchMetadata(sh, "title", sh.Title) {
			return page, nil
		}
	}
	for _, sh := range threads {
		if matchMetadata(sh, "branch", sh.Branch) {
			return page, nil
		}
	}
	for _, sh := range threads {
		for _, pr := range sh.PullRequests {
			text := fmt.Sprintf("%s#%d %s %s", pr.Repository, pr.Number, pr.Title, pr.URL)
			if matchMetadata(sh, "pr", strings.TrimSpace(text)) {
				return page, nil
			}
		}
	}
	for _, sh := range threads {
		if matchMetadata(sh, "project", sh.ProjectTitle) {
			return page, nil
		}
	}

	if err := appendMessages(exclude, limit-len(page.Matches), in.Offset-skipped); err != nil {
		return SearchPage{}, err
	}
	return page, nil
}

func searchSnippet(text string, pos, size int) string {
	const width = 240
	if len(text) <= width {
		return text
	}
	runes := []rune(text)
	if len(runes) <= width {
		return text
	}
	padding := max(0, width-size) / 2
	start := min(max(0, pos-padding), len(runes)-width)
	return string(runes[start : start+width])
}
