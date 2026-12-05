package forge

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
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
	CommentIssue(ctx context.Context, cwd, keyOrURL, body string) (IssueItem, error)
	SetIssueState(ctx context.Context, cwd, keyOrURL, state string) (IssueItem, error)
}

func ParsePullRequestURL(rawURL string) (PullRequestIdentity, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return PullRequestIdentity{}, fmt.Errorf("invalid pull request URL %q", rawURL)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 4 || (parts[2] != "pull" && parts[2] != "pulls") {
		return PullRequestIdentity{}, fmt.Errorf("URL %q is not a pull request", rawURL)
	}
	num, err := strconv.Atoi(parts[3])
	if err != nil || num <= 0 {
		return PullRequestIdentity{}, fmt.Errorf("invalid pull request number in %q", rawURL)
	}
	return PullRequestIdentity{
		Host:       u.Host,
		Repository: parts[0] + "/" + parts[1],
		Number:     num,
		URL:        fmt.Sprintf("https://%s/%s/%s/pull/%d", u.Host, parts[0], parts[1], num),
	}, nil
}

func ParseIssueURL(rawURL string) (host, scope, key string, err error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return "", "", "", fmt.Errorf("invalid issue URL %q", rawURL)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 4 || parts[2] != "issues" {
		return "", "", "", fmt.Errorf("URL %q is not a GitHub issue", rawURL)
	}
	return u.Host, parts[0] + "/" + parts[1], parts[3], nil
}
