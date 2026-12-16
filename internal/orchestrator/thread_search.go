package orchestrator

import (
	"context"
	"fmt"
	"slices"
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
	threads, err := search.List(ctx, store.ThreadListFilter{ProjectID: in.ProjectID, ThreadID: in.ThreadID, IncludeArchived: in.IncludeArchived})
	if err != nil {
		return SearchPage{}, err
	}
	page := SearchPage{Matches: make([]ThreadSearchMatch, 0, limit)}
	seen := make(map[domain.ThreadID]bool)
	skipped := 0
	size := utf8.RuneCountInString(needle)
	match := func(sh store.SearchableThread, source, text string, id domain.MessageID, at *time.Time) bool {
		if seen[sh.ID] {
			return false
		}
		lower := strings.ToLower(text)
		pos := strings.Index(lower, needle)
		if pos < 0 {
			return false
		}
		if in.ThreadID == "" {
			seen[sh.ID] = true
		}
		if skipped < in.Offset {
			skipped++
			return false
		}
		if len(page.Matches) == limit {
			page.Next = in.Offset + limit
			return true
		}
		page.Matches = append(page.Matches, ThreadSearchMatch{ThreadID: sh.ID, ProjectID: sh.ProjectID, Title: sh.Title, Source: source, MessageID: id, MessageCreatedAt: at, Snippet: searchSnippet(text, utf8.RuneCountInString(lower[:pos]), size)})
		return false
	}
	if in.ThreadID == "" {
		for _, sh := range threads {
			if match(sh, "title", sh.Title, "", nil) {
				return page, nil
			}
		}
		for _, sh := range threads {
			if match(sh, "branch", sh.Branch, "", nil) {
				return page, nil
			}
		}
		for _, sh := range threads {
			for _, pr := range sh.PullRequests {
				text := fmt.Sprintf("%s#%d %s %s", pr.Repository, pr.Number, pr.Title, pr.URL)
				if match(sh, "pr", strings.TrimSpace(text), "", nil) {
					return page, nil
				}
			}
		}
		for _, sh := range threads {
			if match(sh, "project", sh.ProjectTitle, "", nil) {
				return page, nil
			}
		}
	}
	for _, sh := range threads {
		if seen[sh.ID] {
			continue
		}
		proj, found, err := search.Conversation(ctx, sh.ID)
		if err != nil {
			return SearchPage{}, err
		}
		if !found {
			continue
		}
		hidden := domain.HiddenRuns(proj.Runs)
		for _, msg := range slices.Backward(proj.Messages) {
			if hidden(msg.RunID) {
				continue
			}
			if match(sh, string(msg.Role), msg.Text, msg.ID, &msg.CreatedAt) {
				return page, nil
			}
			if seen[sh.ID] {
				break
			}
		}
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
