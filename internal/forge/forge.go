package forge

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

type PullRequestIdentity struct {
	Host       string `json:"host"`
	Repository string `json:"repository"`
	Number     int    `json:"number"`
	URL        string `json:"url"`
}

type PullRequestCheck struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion,omitempty"`
	URL        string `json:"url,omitempty"`
}

type PullRequestReadComment struct {
	ID          string `json:"id,omitempty"`
	Author      string `json:"author,omitempty"`
	Body        string `json:"body"`
	CreatedAt   string `json:"createdAt"`
	Kind        string `json:"kind,omitempty"`
	Path        string `json:"path,omitempty"`
	ReviewState string `json:"reviewState,omitempty"`
}

type PullRequestReviewThread struct {
	ID           string                   `json:"id"`
	Path         string                   `json:"path"`
	Line         *int                     `json:"line,omitempty"`
	IsResolved   bool                     `json:"isResolved"`
	IsOutdated   bool                     `json:"isOutdated"`
	Comments     []PullRequestReadComment `json:"comments"`
	MoreComments bool                     `json:"moreComments"`
}

type PullRequestReadResult struct {
	PullRequestIdentity
	Title             string                    `json:"title"`
	State             domain.PullRequestState   `json:"state"`
	IsDraft           bool                      `json:"isDraft"`
	Author            string                    `json:"author,omitempty"`
	HeadBranch        string                    `json:"headBranch"`
	BaseBranch        string                    `json:"baseBranch"`
	HeadSHA           string                    `json:"headSha,omitempty"`
	Mergeability      string                    `json:"mergeability"`
	AutoMergeEnabled  *bool                     `json:"autoMergeEnabled,omitempty"`
	ChecksPassed      int                       `json:"checksPassed"`
	ChecksPending     int                       `json:"checksPending"`
	ChecksFailed      []string                  `json:"checksFailed"`
	UnresolvedThreads int                       `json:"unresolvedThreads"`
	CommentCount      int                       `json:"commentCount,omitempty"`
	ReviewCount       int                       `json:"reviewCount,omitempty"`
	ReviewDecision    string                    `json:"reviewDecision,omitempty"`
	ClosedAt          *time.Time                `json:"closedAt,omitempty"`
	MergedAt          *time.Time                `json:"mergedAt,omitempty"`
	Body              string                    `json:"body,omitempty"`
	CheckRuns         []PullRequestCheck        `json:"checkRuns,omitempty"`
	ReviewThreads     []PullRequestReviewThread `json:"reviewThreads,omitempty"`
	Comments          []PullRequestReadComment  `json:"comments,omitempty"`
	DiffPatch         string                    `json:"diffPatch,omitempty"`
}

type PullRequestSummary struct {
	Number         int                            `json:"number"`
	Title          string                         `json:"title"`
	URL            string                         `json:"url"`
	Author         string                         `json:"author,omitempty"`
	HeadBranch     string                         `json:"headBranch"`
	BaseBranch     string                         `json:"baseBranch"`
	State          domain.PullRequestState        `json:"state"`
	IsDraft        bool                           `json:"isDraft"`
	ReviewDecision string                         `json:"reviewDecision,omitempty"`
	ChecksState    *domain.PullRequestChecksState `json:"checksState,omitempty"`
	UpdatedAt      string                         `json:"updatedAt"`
}

type PullRequestBatch struct {
	PullRequestIdentity
	Numbers      []int
	HeadBranches []string
}

type openFromBranch func(ctx context.Context, branch string) ([]int, error)

func branchPRNumber(ctx context.Context, cwd, noun string, open openFromBranch) (int, error) {
	branch, err := gitOutput(ctx, cwd, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return 0, fmt.Errorf("the checkout is not on a branch, pass the %s's url or number", noun)
	}
	own, err := open(ctx, branch)
	if err != nil {
		return 0, err
	}
	if len(own) != 1 {
		return 0, fmt.Errorf("found %d open %ss from branch %s, pass the %s's url or number", len(own), noun, branch, noun)
	}
	return own[0], nil
}

func readPRBatch(ctx context.Context, batch PullRequestBatch, open openFromBranch, read func(context.Context, int) (PullRequestReadResult, error)) ([]PullRequestReadResult, error) {
	numbers := slices.Clone(batch.Numbers)
	for _, branch := range batch.HeadBranches {
		own, err := open(ctx, branch)
		if err != nil {
			return nil, err
		}
		numbers = append(numbers, own...)
	}
	slices.Sort(numbers)
	results := []PullRequestReadResult{}
	for _, number := range slices.Compact(numbers) {
		if pr, err := read(ctx, number); err == nil {
			results = append(results, pr)
		}
	}
	return results, nil
}

type CreatePRInput struct {
	Cwd    string
	Head   string
	Base   string
	Title  string
	Body   string
	Draft  bool
	Labels []string
}

type UpdatePRInput struct {
	Cwd              string
	Target           PullRequestIdentity
	Title            *string
	Body             *string
	Ready            *bool
	State            string
	AddLabels        []string
	RemoveLabels     []string
	RequestReviewers []string
}

type ReviewLineComment struct {
	Path      string `json:"path"`
	Line      int    `json:"line"`
	StartLine int    `json:"startLine,omitempty"`
	Side      string `json:"side,omitempty"`
	Body      string `json:"body"`
}

type ReviewPRInput struct {
	Cwd             string
	Target          PullRequestIdentity
	Verdict         string // "approve" | "request_changes" | "comment"
	ExpectedHeadSHA string
	Body            string
	Comments        []ReviewLineComment
}

type MergePRInput struct {
	Cwd             string
	Target          PullRequestIdentity
	ExpectedHeadSHA string
	Method          string
	Auto            bool
}

type CheckLogEntry struct {
	Name      string  `json:"name"`
	URL       *string `json:"url"`
	Log       *string `json:"log"`
	Truncated bool    `json:"truncated"`
	Detail    *string `json:"detail"`
}

type RerunCheckEntry struct {
	Name   string  `json:"name"`
	Rerun  bool    `json:"rerun"`
	Detail *string `json:"detail"`
}

type IssueItem struct {
	Host      string   `json:"host"`
	Scope     string   `json:"scope"`
	Key       string   `json:"key"`
	URL       string   `json:"url"`
	Title     string   `json:"title"`
	Body      string   `json:"body,omitempty"`
	State     string   `json:"state"`
	States    []string `json:"states,omitempty"`
	Labels    []string `json:"labels,omitempty"`
	Assignees []string `json:"assignees,omitempty"`
	UpdatedAt string   `json:"updatedAt,omitempty"`
}

type Client interface {
	Available(ctx context.Context, cwd string) bool
	ReadPR(ctx context.Context, cwd string, target PullRequestIdentity, include []string) (PullRequestReadResult, error)
	ReadPRs(ctx context.Context, cwd string, batch PullRequestBatch) ([]PullRequestReadResult, error)
	ListPRs(ctx context.Context, cwd, state, query string, limit int) ([]PullRequestSummary, error)
	CreatePR(ctx context.Context, in CreatePRInput) (PullRequestIdentity, bool, error)
	UpdatePR(ctx context.Context, in UpdatePRInput) (PullRequestIdentity, error)
	RespondPR(ctx context.Context, cwd string, target PullRequestIdentity, reviewThreadID, body string, resolved *bool) (bool, *bool, error)
	ReviewPR(ctx context.Context, in ReviewPRInput) (PullRequestIdentity, error)
	MergePR(ctx context.Context, in MergePRInput) (PullRequestIdentity, *domain.PullRequestState, error)
	CILogs(ctx context.Context, cwd string, target PullRequestIdentity, check string, tailLines int) ([]CheckLogEntry, error)
	CIRerun(ctx context.Context, cwd string, target PullRequestIdentity, check string) ([]RerunCheckEntry, error)
	ListIssues(ctx context.Context, cwd, state, query string, limit int) ([]IssueItem, error)
	ReadIssue(ctx context.Context, cwd, keyOrURL string) (IssueItem, error)
	CreateIssue(ctx context.Context, cwd, title, body string, labels, assignees []string) (IssueItem, error)
	CommentIssue(ctx context.Context, cwd, keyOrURL, body string, internal bool) (IssueItem, error)
	SetIssueState(ctx context.Context, cwd, keyOrURL, state string) (IssueItem, error)
}
