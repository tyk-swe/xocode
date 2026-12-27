package forge

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"golang.org/x/sync/errgroup"
)

type PullRequestIdentity struct {
	Host       string `json:"host"`
	Repository string `json:"repository"`
	Number     int    `json:"number"`
	URL        string `json:"url"`
}

type CreatePRResult struct {
	PullRequestIdentity
	HeadBranch string `json:"headBranch,omitempty"`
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
	UpdatedAt   string `json:"updatedAt,omitempty"`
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
	Title                  string                           `json:"title"`
	State                  domain.PullRequestState          `json:"state"`
	IsDraft                bool                             `json:"isDraft"`
	Author                 string                           `json:"author,omitempty"`
	HeadBranch             string                           `json:"headBranch"`
	BaseBranch             string                           `json:"baseBranch"`
	HeadSHA                string                           `json:"headSha,omitempty"`
	IsCrossRepository      bool                             `json:"isCrossRepository,omitempty"`
	Mergeability           string                           `json:"mergeability"`
	AutoMergeEnabled       *bool                            `json:"autoMergeEnabled,omitempty"`
	ChecksPassed           int                              `json:"checksPassed"`
	ChecksPending          int                              `json:"checksPending"`
	ChecksFailed           []string                         `json:"checksFailed"`
	ChecksAwaitingApproval []string                         `json:"checksAwaitingApproval,omitempty"`
	UnresolvedThreads      int                              `json:"unresolvedThreads"`
	CommentCount           int                              `json:"commentCount,omitempty"`
	ReviewCount            int                              `json:"reviewCount,omitempty"`
	ReviewDecision         string                           `json:"reviewDecision,omitempty"`
	Viewer                 string                           `json:"viewer,omitempty"`
	Remarks                []domain.PullRequestRemarkDigest `json:"remarks,omitempty"`
	ClosedAt               *time.Time                       `json:"closedAt,omitempty"`
	MergedAt               *time.Time                       `json:"mergedAt,omitempty"`
	Body                   string                           `json:"body,omitempty"`
	CheckRuns              []PullRequestCheck               `json:"checkRuns,omitempty"`
	ReviewThreads          []PullRequestReviewThread        `json:"reviewThreads,omitempty"`
	Comments               []PullRequestReadComment         `json:"comments,omitempty"`
	DiffPatch              string                           `json:"diffPatch,omitempty"`
}

type PullRequestSummary struct {
	Number            int                            `json:"number"`
	Title             string                         `json:"title"`
	URL               string                         `json:"url"`
	Author            string                         `json:"author,omitempty"`
	HeadBranch        string                         `json:"headBranch"`
	BaseBranch        string                         `json:"baseBranch"`
	State             domain.PullRequestState        `json:"state"`
	IsDraft           bool                           `json:"isDraft"`
	IsCrossRepository bool                           `json:"isCrossRepository,omitempty"`
	ReviewDecision    string                         `json:"reviewDecision,omitempty"`
	ChecksState       *domain.PullRequestChecksState `json:"checksState,omitempty"`
	UpdatedAt         string                         `json:"updatedAt"`
}

type PullRequestBatch struct {
	PullRequestIdentity
	Numbers      []int
	HeadBranches []string
}

type openFromBranch func(ctx context.Context, branch string) ([]int, error)

func resolvePRNumber(ctx context.Context, cwd, noun string, number int, open openFromBranch) (int, error) {
	if number != 0 {
		return number, nil
	}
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

const maxPRBatchConcurrency = 6

type branchBatchReader interface {
	openFromBranches(context.Context, []string) ([]int, error)
}

func readPRBatch(ctx context.Context, cwd string, batch PullRequestBatch, client interface {
	openFromBranch(context.Context, string) ([]int, error)
	ReadPR(context.Context, string, PullRequestIdentity, []string) (PullRequestReadResult, error)
}) ([]PullRequestReadResult, error) {
	numbers := slices.Clone(batch.Numbers)
	if len(batch.HeadBranches) > 0 {
		branches := slices.Clone(batch.HeadBranches)
		slices.Sort(branches)
		branches = slices.Compact(branches)
		if batcher, ok := client.(branchBatchReader); ok {
			own, err := batcher.openFromBranches(ctx, branches)
			if err != nil {
				return nil, err
			}
			numbers = append(numbers, own...)
		} else {
			byBranch := make([][]int, len(branches))
			g, gctx := errgroup.WithContext(ctx)
			g.SetLimit(maxPRBatchConcurrency)
			for i, branch := range branches {
				g.Go(func() error {
					if gctx.Err() != nil {
						return gctx.Err()
					}
					own, err := client.openFromBranch(gctx, branch)
					if err != nil {
						return err
					}
					byBranch[i] = own
					return nil
				})
			}
			if err := g.Wait(); err != nil {
				return nil, err
			}
			for _, own := range byBranch {
				numbers = append(numbers, own...)
			}
		}
	}
	slices.Sort(numbers)
	unique := slices.Compact(numbers)
	if len(unique) == 0 {
		return []PullRequestReadResult{}, nil
	}
	type prSlot struct {
		pr PullRequestReadResult
		ok bool
	}
	slots := make([]prSlot, len(unique))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(maxPRBatchConcurrency)
	for i, number := range unique {
		g.Go(func() error {
			if gctx.Err() != nil {
				return nil
			}
			pr, err := client.ReadPR(gctx, cwd, PullRequestIdentity{Number: number}, nil)
			if err != nil {
				var rl *RateLimitError
				if errors.As(err, &rl) {
					return err
				}
				return nil
			}
			slots[i] = prSlot{pr: pr, ok: true}
			return nil
		})
	}
	err := g.Wait()
	results := make([]PullRequestReadResult, 0, len(unique))
	for _, slot := range slots {
		if slot.ok {
			results = append(results, slot.pr)
		}
	}
	if err != nil {
		return results, err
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
	Base             *string
	Ready            *bool
	State            string
	AddLabels        []string
	RemoveLabels     []string
	RequestReviewers []string
}

type ReviewLineComment struct {
	Path      string `json:"path"`
	OldPath   string `json:"oldPath,omitempty"`
	Line      int    `json:"line"`
	OldLine   int    `json:"oldLine,omitempty"`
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
	Host                  string   `json:"host"`
	Scope                 string   `json:"scope"`
	Key                   string   `json:"key"`
	URL                   string   `json:"url"`
	Title                 string   `json:"title"`
	Body                  string   `json:"body,omitempty"`
	State                 string   `json:"state"`
	States                []string `json:"states,omitempty"`
	Labels                []string `json:"labels,omitempty"`
	Assignees             []string `json:"assignees,omitempty"`
	UpdatedAt             string   `json:"updatedAt,omitempty"`
	SupportsInternalNotes bool     `json:"supportsInternalNotes,omitempty"`
}

type Client interface {
	Available(ctx context.Context, cwd string) bool
	ReadPR(ctx context.Context, cwd string, target PullRequestIdentity, include []string) (PullRequestReadResult, error)
	ReadPRs(ctx context.Context, cwd string, batch PullRequestBatch) ([]PullRequestReadResult, error)
	ListPRs(ctx context.Context, cwd, state, query string, limit int) ([]PullRequestSummary, error)
	CreatePR(ctx context.Context, in CreatePRInput) (CreatePRResult, bool, error)
	UpdatePR(ctx context.Context, in UpdatePRInput) (PullRequestIdentity, error)
	RespondPR(ctx context.Context, cwd string, target PullRequestIdentity, reviewThreadID, body string, resolved *bool) (bool, *bool, error)
	ReviewPR(ctx context.Context, in ReviewPRInput) (PullRequestIdentity, error)
	MergePR(ctx context.Context, in MergePRInput) (PullRequestIdentity, *domain.PullRequestState, error)
	CILogs(ctx context.Context, cwd string, target PullRequestIdentity, check string, tailLines int) ([]CheckLogEntry, error)
	CIRerun(ctx context.Context, cwd string, target PullRequestIdentity, check string) ([]RerunCheckEntry, error)
	IssueTracker
}
