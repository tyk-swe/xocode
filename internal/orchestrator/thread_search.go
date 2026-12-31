package orchestrator

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/searchtext"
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

const (
	weightTitle   = 500
	weightBranch  = 400
	weightPR      = 300
	weightProject = 200
	weightMessage = 100

	multiTokenSameFieldBonus = 50
	contiguousPhraseBonus    = 100
	prefixPhraseBonus        = 150
	exactPhraseBonus         = 200
	searchCandidateFloor     = 250
	threadIDFilterChunk      = 500
)

type rankedCandidate struct {
	match      ThreadSearchMatch
	score      int
	updatedAt  time.Time
	msgOrdinal int
}

type metadataField struct {
	source     string
	weight     int
	raw        string
	normalized string
}

type partialMetaMatch struct {
	thread    store.SearchableThread
	metaScore int
}

type partialMetaGroup struct {
	tokens  []string
	threads []partialMetaMatch
}

func (e *Threads) Search(ctx context.Context, in SearchInput) (SearchPage, error) {
	q := searchtext.ParseQuery(in.Query)
	if len(q.Tokens) == 0 || in.Offset < 0 {
		return SearchPage{}, fmt.Errorf("enter a search query and a nonnegative offset")
	}
	limit := in.Limit
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	search := e.store.ThreadSearch()
	filter := store.ThreadListFilter{ProjectID: in.ProjectID, ThreadID: in.ThreadID, IncludeArchived: in.IncludeArchived}

	if in.ThreadID != "" {
		return searchSingleThread(ctx, search, filter, q, in.Offset, limit)
	}
	return searchCrossThreads(ctx, search, filter, q, in.Offset, limit)
}

func searchSingleThread(
	ctx context.Context,
	search *store.ThreadSearchStore,
	filter store.ThreadListFilter,
	q searchtext.Query,
	offset, limit int,
) (SearchPage, error) {
	candidateLimit := max(searchCandidateFloor, (offset+limit)*4+1)
	rows, err := search.SearchMessages(ctx, store.MessageSearchFilter{
		ThreadListFilter: filter,
		Tokens:           q.Tokens,
		Limit:            candidateLimit,
	})
	if err != nil {
		return SearchPage{}, err
	}

	candidates := make([]rankedCandidate, 0, len(rows))
	for _, row := range rows {
		score, ok := scoreMessageText(row.TextLower, q)
		if !ok {
			continue
		}
		at := row.CreatedAt
		candidates = append(candidates, rankedCandidate{
			match: ThreadSearchMatch{
				ThreadID:         row.ThreadID,
				ProjectID:        row.ProjectID,
				Title:            row.ThreadTitle,
				Source:           row.Source,
				MessageID:        row.MessageID,
				MessageCreatedAt: &at,
				Snippet:          snippetFor(row.Text, true, q),
			},
			score:      score,
			msgOrdinal: row.MsgOrdinal,
		})
	}

	slices.SortFunc(candidates, func(a, b rankedCandidate) int {
		if c := cmp.Compare(b.score, a.score); c != 0 {
			return c
		}
		if c := cmp.Compare(b.msgOrdinal, a.msgOrdinal); c != 0 {
			return c
		}
		return cmp.Compare(a.match.MessageID, b.match.MessageID)
	})

	return paginateCandidates(candidates, offset, limit), nil
}

func searchCrossThreads(
	ctx context.Context,
	search *store.ThreadSearchStore,
	filter store.ThreadListFilter,
	q searchtext.Query,
	offset, limit int,
) (SearchPage, error) {
	threads, err := search.List(ctx, filter)
	if err != nil {
		return SearchPage{}, err
	}

	byThread := make(map[domain.ThreadID]rankedCandidate)
	var metadataMatchedIDs []domain.ThreadID
	partialGroups := make(map[string]*partialMetaGroup)

	for _, sh := range threads {
		fields := threadMetadataFields(sh)

		bestSingleIdx := -1
		bestSingleScore := -1
		for fi, f := range fields {
			score, ok := scoreTokensInField(f.normalized, q.Tokens, f.weight)
			if !ok {
				continue
			}
			score += multiTokenFieldBonus(f.normalized, q)
			if score > bestSingleScore {
				bestSingleScore = score
				bestSingleIdx = fi
			}
		}

		splitScore := 0
		matchedCount := 0
		var missingTokens []string
		bestSplitFieldIdx := -1
		bestSplitFieldScore := -1

		for _, tok := range q.Tokens {
			tokBestScore := -1
			tokBestField := -1
			for fi, f := range fields {
				qual, ok := searchtext.ScoreField(f.normalized, tok)
				if !ok {
					continue
				}
				candScore := f.weight + qual
				if candScore > tokBestScore {
					tokBestScore = candScore
					tokBestField = fi
				}
			}
			if tokBestField < 0 {
				missingTokens = append(missingTokens, tok)
				continue
			}
			matchedCount++
			splitScore += tokBestScore
			if tokBestScore > bestSplitFieldScore {
				bestSplitFieldScore = tokBestScore
				bestSplitFieldIdx = tokBestField
			}
		}

		if len(missingTokens) == 0 && (bestSingleIdx >= 0 || bestSplitFieldIdx >= 0) {
			chosenIdx := bestSplitFieldIdx
			chosenScore := splitScore
			if bestSingleIdx >= 0 && bestSingleScore >= chosenScore {
				chosenIdx = bestSingleIdx
				chosenScore = bestSingleScore
			}
			bestField := fields[chosenIdx]
			byThread[sh.ID] = rankedCandidate{
				match: ThreadSearchMatch{
					ThreadID:  sh.ID,
					ProjectID: sh.ProjectID,
					Title:     sh.Title,
					Source:    bestField.source,
					Snippet:   snippetFor(bestField.raw, false, q),
				},
				score:     chosenScore,
				updatedAt: sh.UpdatedAt,
			}
			metadataMatchedIDs = append(metadataMatchedIDs, sh.ID)
			continue
		}

		if matchedCount > 0 && len(missingTokens) > 0 {
			key := strings.Join(missingTokens, "\x00")
			grp := partialGroups[key]
			if grp == nil {
				grp = &partialMetaGroup{tokens: missingTokens}
				partialGroups[key] = grp
			}
			grp.threads = append(grp.threads, partialMetaMatch{thread: sh, metaScore: splitScore})
		}
	}

	for _, grp := range partialGroups {
		partialByID := make(map[domain.ThreadID]partialMetaMatch, len(grp.threads))
		ids := make([]domain.ThreadID, 0, len(grp.threads))
		for _, pt := range grp.threads {
			partialByID[pt.thread.ID] = pt
			ids = append(ids, pt.thread.ID)
		}
		subQuery := searchtext.Query{
			Normalized: q.Normalized,
			Tokens:     grp.tokens,
		}
		for start := 0; start < len(ids); start += threadIDFilterChunk {
			chunk := ids[start:min(start+threadIDFilterChunk, len(ids))]
			rows, err := search.SearchMessages(ctx, store.MessageSearchFilter{
				ThreadListFilter: filter,
				Tokens:           grp.tokens,
				IncludeThreadIDs: chunk,
				Limit:            len(chunk),
			})
			if err != nil {
				return SearchPage{}, err
			}
			for _, row := range rows {
				pt, ok := partialByID[row.ThreadID]
				if !ok {
					continue
				}
				msgScore, matched := scoreTokensInField(row.TextLower, grp.tokens, weightMessage)
				if !matched {
					continue
				}
				totalScore := pt.metaScore + msgScore
				if len(q.Tokens) > 1 && strings.Contains(row.TextLower, q.Normalized) {
					totalScore += contiguousPhraseBonus
				}
				at := row.CreatedAt
				cand := rankedCandidate{
					match: ThreadSearchMatch{
						ThreadID:         row.ThreadID,
						ProjectID:        row.ProjectID,
						Title:            row.ThreadTitle,
						Source:           row.Source,
						MessageID:        row.MessageID,
						MessageCreatedAt: &at,
						Snippet:          snippetFor(row.Text, true, subQuery),
					},
					score:     totalScore,
					updatedAt: pt.thread.UpdatedAt,
				}
				mergeCandidate(byThread, cand)
			}
		}
	}

	var excludeIDs []domain.ThreadID
	if len(metadataMatchedIDs) <= threadIDFilterChunk {
		excludeIDs = metadataMatchedIDs
	}
	candidateLimit := max(searchCandidateFloor, (offset+limit)*4+1)
	rows, err := search.SearchMessages(ctx, store.MessageSearchFilter{
		ThreadListFilter: filter,
		Tokens:           q.Tokens,
		ExcludeThreadIDs: excludeIDs,
		Limit:            candidateLimit,
	})
	if err != nil {
		return SearchPage{}, err
	}
	for _, row := range rows {
		score, ok := scoreMessageText(row.TextLower, q)
		if !ok {
			continue
		}
		at := row.CreatedAt
		cand := rankedCandidate{
			match: ThreadSearchMatch{
				ThreadID:         row.ThreadID,
				ProjectID:        row.ProjectID,
				Title:            row.ThreadTitle,
				Source:           row.Source,
				MessageID:        row.MessageID,
				MessageCreatedAt: &at,
				Snippet:          snippetFor(row.Text, true, q),
			},
			score:     score,
			updatedAt: row.ThreadUpdatedAt,
		}
		mergeCandidate(byThread, cand)
	}

	candidates := make([]rankedCandidate, 0, len(byThread))
	for _, cand := range byThread {
		candidates = append(candidates, cand)
	}
	slices.SortFunc(candidates, func(a, b rankedCandidate) int {
		if c := cmp.Compare(b.score, a.score); c != 0 {
			return c
		}
		if !a.updatedAt.Equal(b.updatedAt) {
			if b.updatedAt.After(a.updatedAt) {
				return 1
			}
			return -1
		}
		return cmp.Compare(a.match.ThreadID, b.match.ThreadID)
	})

	return paginateCandidates(candidates, offset, limit), nil
}

func mergeCandidate(byThread map[domain.ThreadID]rankedCandidate, cand rankedCandidate) {
	if existing, ok := byThread[cand.match.ThreadID]; ok && existing.score >= cand.score {
		return
	}
	byThread[cand.match.ThreadID] = cand
}

func paginateCandidates(candidates []rankedCandidate, offset, limit int) SearchPage {
	page := SearchPage{Matches: make([]ThreadSearchMatch, 0, limit)}
	if offset >= len(candidates) {
		return page
	}
	end := min(offset+limit, len(candidates))
	for _, cand := range candidates[offset:end] {
		page.Matches = append(page.Matches, cand.match)
	}
	if end < len(candidates) {
		page.Next = offset + limit
	}
	return page
}

func threadMetadataFields(sh store.SearchableThread) []metadataField {
	fields := make([]metadataField, 0, 3+len(sh.PullRequests))
	if sh.Title != "" {
		fields = append(fields, metadataField{
			source:     "title",
			weight:     weightTitle,
			raw:        sh.Title,
			normalized: searchtext.Normalize(sh.Title),
		})
	}
	if sh.Branch != "" {
		fields = append(fields, metadataField{
			source:     "branch",
			weight:     weightBranch,
			raw:        sh.Branch,
			normalized: searchtext.Normalize(sh.Branch),
		})
	}
	for _, pr := range sh.PullRequests {
		text := strings.TrimSpace(fmt.Sprintf("%s#%d %s %s", pr.Repository, pr.Number, pr.Title, pr.URL))
		if text != "" {
			fields = append(fields, metadataField{
				source:     "pr",
				weight:     weightPR,
				raw:        text,
				normalized: searchtext.Normalize(text),
			})
		}
	}
	if sh.ProjectTitle != "" {
		fields = append(fields, metadataField{
			source:     "project",
			weight:     weightProject,
			raw:        sh.ProjectTitle,
			normalized: searchtext.Normalize(sh.ProjectTitle),
		})
	}
	return fields
}

func multiTokenFieldBonus(normalized string, q searchtext.Query) int {
	if len(q.Tokens) <= 1 || q.Normalized == "" {
		return 0
	}
	if normalized == q.Normalized {
		return exactPhraseBonus
	}
	if strings.HasPrefix(normalized, q.Normalized) {
		return prefixPhraseBonus
	}
	if strings.Contains(normalized, q.Normalized) {
		return contiguousPhraseBonus
	}
	return multiTokenSameFieldBonus
}

func scoreTokensInField(normalized string, tokens []string, baseWeight int) (int, bool) {
	total := 0
	for _, tok := range tokens {
		qual, ok := searchtext.ScoreField(normalized, tok)
		if !ok {
			return 0, false
		}
		total += baseWeight + qual
	}
	return total, true
}

func scoreMessageText(normalized string, q searchtext.Query) (int, bool) {
	total, ok := scoreTokensInField(normalized, q.Tokens, weightMessage)
	if !ok {
		return 0, false
	}
	total += multiTokenFieldBonus(normalized, q)
	return total, true
}

func snippetFor(original string, markdown bool, q searchtext.Query) string {
	pos, size, ok := searchtext.FindMatchRange(original, markdown, q)
	if !ok {
		return searchSnippet(original, 0, 0)
	}
	return searchSnippet(original, pos, size)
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
	pos = min(max(0, pos), len(runes)-1)
	size = min(max(0, size), len(runes)-pos)
	padding := max(0, width-size) / 2
	start := min(max(0, pos-padding), len(runes)-width)
	return string(runes[start : start+width])
}
