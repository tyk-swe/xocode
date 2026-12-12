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
	ThreadID         domain.ThreadID  `json:"threadId"`
	ProjectID        domain.ProjectID `json:"projectId"`
	Title            string           `json:"title"`
	Source           string           `json:"source"`
	Snippet          string           `json:"snippet,omitempty"`
	MessageCreatedAt *time.Time       `json:"messageCreatedAt,omitempty"`
}

func (e *Threads) SearchThreads(ctx context.Context, query string, projectID domain.ProjectID, requestedLimit int) ([]ThreadSearchMatch, error) {
	needle := strings.ToLower(strings.TrimSpace(query))
	if needle == "" {
		return nil, nil
	}
	limit := requestedLimit
	if requestedLimit <= 0 || requestedLimit > 100 {
		limit = 20
	}
	search := e.store.ThreadSearch()
	threads, err := search.List(ctx, projectID)
	if err != nil || len(threads) == 0 {
		return nil, err
	}
	matches := make([]ThreadSearchMatch, 0, min(len(threads), limit))
	seen := make(map[domain.ThreadID]bool, limit)
	needleSize := utf8.RuneCountInString(needle)
	match := func(sh store.SearchableThread, source, text string, at *time.Time) bool {
		if seen[sh.ID] || text == "" {
			return false
		}
		lower := strings.ToLower(text)
		pos := strings.Index(lower, needle)
		if pos < 0 {
			return false
		}
		seen[sh.ID] = true
		matches = append(matches, ThreadSearchMatch{
			ThreadID: sh.ID, ProjectID: sh.ProjectID, Title: sh.Title,
			Source: source, MessageCreatedAt: at,
			Snippet: searchSnippet(text, utf8.RuneCountInString(lower[:pos]), needleSize),
		})
		return true
	}
	for _, sh := range threads {
		if match(sh, "title", sh.Title, nil) && len(matches) == limit {
			return matches, nil
		}
	}
	for _, sh := range threads {
		if match(sh, "branch", sh.Branch, nil) && len(matches) == limit {
			return matches, nil
		}
	}
	for _, sh := range threads {
		for _, pr := range sh.PullRequests {
			text := fmt.Sprintf("%s#%d %s %s", pr.Repository, pr.Number, pr.Title, pr.URL)
			if match(sh, "pr", strings.TrimSpace(text), nil) && len(matches) == limit {
				return matches, nil
			}
		}
	}
	for _, sh := range threads {
		if match(sh, "project", sh.ProjectTitle, nil) && len(matches) == limit {
			return matches, nil
		}
	}
	for _, sh := range threads {
		if seen[sh.ID] {
			continue
		}
		proj, found, err := search.Conversation(ctx, sh.ID)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		hidden := domain.HiddenRuns(proj.Runs)
		for _, msg := range slices.Backward(proj.Messages) {
			if !hidden(msg.RunID) && match(sh, string(msg.Role), msg.Text, &msg.CreatedAt) {
				break
			}
		}
		if len(matches) == limit {
			break
		}
	}
	return matches, nil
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
