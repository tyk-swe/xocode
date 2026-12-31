package forge

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
)

type ListOptions struct {
	Query, State  string
	Cursor, Limit int
}

type PRRequest struct {
	Target     domain.WorkspaceTarget
	Action, PR string
	ListOptions
	Include                                               []string
	Head, Base                                            string
	Title, Body                                           *string
	Ready                                                 *bool
	Draft                                                 bool
	Generate                                              bool
	Labels, RemoveLabels, Reviewers                       []string
	ReviewThread, Verdict, ExpectedHeadSHA, Method, Check string
	Comments                                              []ReviewLineComment
	Auto                                                  bool
	Tail                                                  int
	Until                                                 domain.PullRequestWatchUntil
}

type PartialReviewError struct {
	PublishedComments int
	PublishedBody     bool
	Err               error
}

func (e *PartialReviewError) Error() string {
	return fmt.Sprintf("review partially submitted (%d inline comments published, body published %t): %v", e.PublishedComments, e.PublishedBody, e.Err)
}

func (e *PartialReviewError) Unwrap() error { return e.Err }

func reviewFailure(comments int, body bool, err error) error {
	if comments == 0 && !body {
		return err
	}
	return &PartialReviewError{PublishedComments: comments, PublishedBody: body, Err: err}
}

type StackStepStatus string

const (
	StackStepCompleted StackStepStatus = "completed"
	StackStepSkipped   StackStepStatus = "skipped"
	StackStepFailed    StackStepStatus = "failed"
)

type StackStep struct {
	Number     int             `json:"number"`
	URL        string          `json:"url,omitempty"`
	Title      string          `json:"title,omitempty"`
	HeadBranch string          `json:"headBranch,omitempty"`
	BaseBranch string          `json:"baseBranch,omitempty"`
	Status     StackStepStatus `json:"status"`
	OldHeadSHA string          `json:"oldHeadSha,omitempty"`
	NewHeadSHA string          `json:"newHeadSha,omitempty"`
	Retargeted string          `json:"retargetedBase,omitempty"`
	Detail     string          `json:"detail,omitempty"`
}

type PRResult struct {
	PublishedComments int                              `json:"publishedComments,omitempty"`
	PublishedBody     bool                             `json:"publishedBody,omitempty"`
	PR                *PullRequestReadResult           `json:"pullRequest,omitempty"`
	Items             []PullRequestSummary             `json:"pullRequests,omitempty"`
	Linked            []domain.ThreadLinkedPullRequest `json:"linked,omitempty"`
	Chains            []Chain                          `json:"chains,omitempty"`
	StackSteps        []StackStep                      `json:"stackSteps,omitempty"`
	Next              *int                             `json:"nextCursor,omitempty"`
	Truncated         bool                             `json:"truncated,omitempty"`
	Logs              []CheckLogEntry                  `json:"logs,omitempty"`
	Reruns            []RerunCheckEntry                `json:"reruns,omitempty"`
	Guide             *store.PRGuideRecord             `json:"guide,omitempty"`
	Head              string                           `json:"currentHeadSha,omitempty"`
	Stale             bool                             `json:"stale,omitempty"`
	URL               string                           `json:"url,omitempty"`
	Outcome           string                           `json:"outcome,omitempty"`
	FallbackNotice    string                           `json:"fallbackNotice,omitempty"`
}

type IssueRequest struct {
	Target                     domain.WorkspaceTarget
	Action, Issue, Title, Body string
	Tracker, Scope             string
	Labels, Assignees          []string
	Update                     *UpdateIssueInput
	Internal                   bool
	ListOptions
}

type IssueResult struct {
	Issue     *IssueItem                 `json:"issue,omitempty"`
	Items     []IssueItem                `json:"issues,omitempty"`
	Linked    []domain.ThreadLinkedIssue `json:"linked,omitempty"`
	Next      *int                       `json:"nextCursor,omitempty"`
	Truncated bool                       `json:"truncated,omitempty"`
	Outcome   string                     `json:"outcome,omitempty"`
}

func Page[T any](cursor, limit int, fetch func(int) ([]T, error)) ([]T, *int, bool, error) {
	const maximum = 100
	if cursor < 0 || cursor >= maximum {
		return nil, nil, false, fmt.Errorf("use a cursor from 0 to 99 and narrow the query after 100 results")
	}
	size := limit
	if size <= 0 {
		size = 30
	}
	items, err := fetch(min(maximum, cursor+min(size, maximum)+1))
	if err != nil {
		return nil, nil, false, err
	}
	start := min(cursor, len(items))
	end := min(start+min(size, maximum), len(items))
	if end < len(items) {
		return items[start:end], &end, true, nil
	}
	return items[start:end], nil, len(items) >= maximum, nil
}

func LinkPR(ctx context.Context, st *store.Store, tid domain.ThreadID, id PullRequestIdentity, source string) (bool, error) {
	var existing bool
	err := st.WithTx(ctx, func(tx *store.Tx) error {
		links := tx.ThreadLinks()
		current, found, err := links.GetPullRequest(ctx, tid, id.Host, id.Repository, id.Number)
		existing = found
		if err != nil || found && (current.Source != domain.PRLinkAgent || source == domain.PRLinkAgent) {
			return err
		}
		now := time.Now().UTC()
		if found {
			current.Source = source
			current.LinkedAt = &now
			return links.UpsertPullRequest(ctx, tid, current)
		}
		return links.UpsertPullRequest(ctx, tid, domain.ThreadLinkedPullRequest{Host: id.Host, Repository: id.Repository, Number: id.Number, URL: id.URL, Source: source, LinkedAt: &now})
	})
	return existing, err
}

func WatchPR(ctx context.Context, st *store.Store, tid domain.ThreadID, pr PullRequestReadResult, until domain.PullRequestWatchUntil, ceiling *domain.PermissionCeiling) (domain.ThreadLinkedPullRequest, bool, error) {
	var watch domain.ThreadLinkedPullRequest
	var wasWatching bool
	err := st.WithTx(ctx, func(tx *store.Tx) error {
		links := tx.ThreadLinks()
		existing, _, err := links.GetPullRequest(ctx, tid, pr.Host, pr.Repository, pr.Number)
		if err != nil {
			return err
		}
		wasWatching = existing.Watching
		watch = pr.Watch(existing, until, time.Now().UTC())
		if ceiling != nil {
			copied := *ceiling
			watch.WatchPermissionCeiling = &copied
		} else {
			watch.WatchPermissionCeiling = nil
		}
		return links.UpsertPullRequest(ctx, tid, watch)
	})
	return watch, wasWatching, err
}

func UnwatchPR(ctx context.Context, st *store.Store, tid domain.ThreadID, id PullRequestIdentity) (bool, error) {
	var wasWatching bool
	err := st.WithTx(ctx, func(tx *store.Tx) error {
		links := tx.ThreadLinks()
		pr, found, err := links.GetPullRequest(ctx, tid, id.Host, id.Repository, id.Number)
		if err != nil || !found {
			return err
		}
		wasWatching = pr.Watching
		pr.Watching, pr.WatchUntil, pr.WatchStartedAt, pr.WatchPermissionCeiling = false, "", nil, nil
		return links.UpsertPullRequest(ctx, tid, pr)
	})
	return wasWatching, err
}

func IssueLink(url, key string) domain.ThreadLinkedIssue {
	for _, parse := range []func(string) (string, string, string, error){ParseTrackerIssueURL, ParseIssueURL} {
		if host, scope, k, err := parse(url); err == nil {
			return domain.ThreadLinkedIssue{Host: host, Scope: scope, Key: k, URL: url}
		}
	}
	return domain.ThreadLinkedIssue{Key: key, URL: url}
}

func LinkIssue(ctx context.Context, st *store.Store, tid domain.ThreadID, issue domain.ThreadLinkedIssue) (bool, error) {
	var linked bool
	err := st.WithTx(ctx, func(tx *store.Tx) error {
		links := tx.ThreadLinks()
		current, err := links.ListIssues(ctx, tid)
		if err != nil {
			return err
		}
		linked = slices.ContainsFunc(current, func(link domain.ThreadLinkedIssue) bool {
			return link.Host == issue.Host && link.Scope == issue.Scope && link.Key == issue.Key
		})
		if linked {
			return nil
		}
		return links.UpsertIssue(ctx, tid, issue)
	})
	return linked, err
}

type Chain struct {
	Kind       string `json:"kind"`
	Host       string `json:"host"`
	Repository string `json:"repository"`
	Numbers    []int  `json:"numbers"`
}

func Chains(prs []domain.ThreadLinkedPullRequest) []Chain {
	chains := []Chain{}
	for _, stack := range domain.PullRequestStacks(prs) {
		pr := prs[stack[0]]
		chain := Chain{Kind: "derived", Host: pr.Host, Repository: pr.Repository}
		for _, index := range stack {
			chain.Numbers = append(chain.Numbers, prs[index].Number)
		}
		chains = append(chains, chain)
	}
	return chains
}
