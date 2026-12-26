package forge

import (
	"cmp"
	"context"
	"fmt"
	"iter"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"golang.org/x/sync/errgroup"
)

type forgejoClient struct {
	api  restAPI
	repo Remote
}

type forgejoUser struct {
	Login string `json:"login"`
}

type forgejoLabel struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type forgejoBranch struct {
	Ref   string `json:"ref"`
	Label string `json:"label"`
	SHA   string `json:"sha"`
	Repo  *struct {
		FullName string `json:"full_name"`
	} `json:"repo"`
}

type forgejoPR struct {
	Number    int            `json:"number"`
	HTMLURL   string         `json:"html_url"`
	Title     string         `json:"title"`
	Body      string         `json:"body"`
	State     string         `json:"state"`
	Draft     bool           `json:"draft"`
	Merged    bool           `json:"merged"`
	Mergeable bool           `json:"mergeable"`
	Flow      int            `json:"flow"`
	User      forgejoUser    `json:"user"`
	Head      forgejoBranch  `json:"head"`
	Base      forgejoBranch  `json:"base"`
	Labels    []forgejoLabel `json:"labels"`
	UpdatedAt string         `json:"updated_at"`
	ClosedAt  *time.Time     `json:"closed_at"`
	MergedAt  *time.Time     `json:"merged_at"`
}

type forgejoStatus struct {
	Context   string `json:"context"`
	Status    string `json:"status"`
	TargetURL string `json:"target_url"`
}

type forgejoCombinedStatus struct {
	Statuses []forgejoStatus `json:"statuses"`
}

type forgejoReview struct {
	ID            int         `json:"id"`
	Body          string      `json:"body"`
	State         string      `json:"state"`
	Dismissed     bool        `json:"dismissed"`
	CommentsCount int         `json:"comments_count"`
	SubmittedAt   string      `json:"submitted_at"`
	User          forgejoUser `json:"user"`
}

type forgejoComment struct {
	ID        int         `json:"id"`
	Body      string      `json:"body"`
	User      forgejoUser `json:"user"`
	CreatedAt string      `json:"created_at"`
}

type forgejoReviewComment struct {
	forgejoComment
	Path             string       `json:"path"`
	Position         int          `json:"position"`
	OriginalPosition int          `json:"original_position"`
	Resolver         *forgejoUser `json:"resolver"`
}

type forgejoIssue struct {
	Number    int            `json:"number"`
	HTMLURL   string         `json:"html_url"`
	Title     string         `json:"title"`
	Body      string         `json:"body"`
	State     string         `json:"state"`
	Labels    []forgejoLabel `json:"labels"`
	Assignees []forgejoUser  `json:"assignees"`
	UpdatedAt string         `json:"updated_at"`
}

type forgejoPREdit struct {
	Title *string `json:"title,omitempty"`
	Body  *string `json:"body,omitempty"`
	Base  *string `json:"base,omitempty"`
	State string  `json:"state,omitempty"`
}

func newForgejoClient(httpClient *http.Client, repo Remote, cred Credential) *forgejoClient {
	return &forgejoClient{
		api: restAPI{
			http: httpClient,
			base: repo.WebURL + "/api/v1",
			kind: KindForgejo,
			authorize: func(r *http.Request) {
				switch {
				case cred.Username != "":
					r.SetBasicAuth(cred.Username, cred.Secret)
				case cred.Secret != "":
					r.Header.Set("Authorization", "token "+cred.Secret)
				}
			},
		},
		repo: repo,
	}
}

func (f *forgejoClient) repoPath() string {
	owner, name, _ := strings.Cut(f.repo.Repository, "/")
	return "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name)
}

func (f *forgejoClient) pullPath(number int) string {
	return fmt.Sprintf("%s/pulls/%d", f.repoPath(), number)
}

func (f *forgejoClient) issuePath(number int) string {
	return fmt.Sprintf("%s/issues/%d", f.repoPath(), number)
}

func (f *forgejoClient) identity(pr forgejoPR) PullRequestIdentity {
	return PullRequestIdentity{Host: f.repo.Host, Repository: f.repo.Repository, Number: pr.Number, URL: pr.HTMLURL}
}

func (f *forgejoClient) Available(context.Context, string) bool { return true }

func forgejoPages[P, T any](ctx context.Context, api restAPI, path string, rows func(P) []T) iter.Seq2[T, error] {
	sep := map[bool]string{false: "?", true: "&"}[strings.Contains(path, "?")]
	return func(yield func(T, error) bool) {
		for page, seen := 1, 0; ; page++ {
			var batch P
			resp, err := api.do(ctx, http.MethodGet, fmt.Sprintf("%s%slimit=50&page=%d", path, sep, page), nil, &batch)
			if err != nil {
				var zero T
				yield(zero, err)
				return
			}
			items := rows(batch)
			for _, item := range items {
				if !yield(item, nil) {
					return
				}
			}
			seen += len(items)
			total, err := strconv.Atoi(resp.header.Get("X-Total-Count"))
			if len(items) == 0 || err != nil || seen >= total {
				return
			}
		}
	}
}

func forgejoList[T any](ctx context.Context, api restAPI, path string) iter.Seq2[T, error] {
	return forgejoPages(ctx, api, path, func(rows []T) []T { return rows })
}

func collectAll[T any](seq iter.Seq2[T, error]) ([]T, error) {
	var all []T
	for item, err := range seq {
		if err != nil {
			return nil, err
		}
		all = append(all, item)
	}
	return all, nil
}

func forgejoPRState(pr forgejoPR) domain.PullRequestState {
	switch {
	case pr.Merged:
		return domain.PullRequestStateMerged
	case pr.State == "closed":
		return domain.PullRequestStateClosed
	default:
		return domain.PullRequestStateOpen
	}
}

const forgejoAGitFlow = 1

func forgejoHeadBranch(pr forgejoPR) string {
	if strings.HasPrefix(pr.Head.Ref, "refs/pull/") && pr.Head.Label != "" && pr.Head.Repo != nil && pr.Flow != forgejoAGitFlow {
		return pr.Head.Label
	}
	return pr.Head.Ref
}

func forgejoMergeability(pr forgejoPR) string {
	if pr.Mergeable {
		return "mergeable"
	}
	return "unknown"
}

func (f *forgejoClient) openFromBranch(ctx context.Context, branch string) ([]int, error) {
	return f.openFromBranches(ctx, []string{branch})
}

func (f *forgejoClient) openFromBranches(ctx context.Context, branches []string) ([]int, error) {
	if len(branches) == 0 {
		return nil, nil
	}
	want := make(map[string]struct{}, len(branches))
	for _, branch := range branches {
		want[branch] = struct{}{}
	}
	own := []int{}
	for pr, err := range forgejoList[forgejoPR](ctx, f.api, f.repoPath()+"/pulls?state=open") {
		if err != nil {
			return nil, err
		}
		if _, match := want[forgejoHeadBranch(pr)]; match && pr.Head.Repo != nil && strings.EqualFold(pr.Head.Repo.FullName, f.repo.Repository) {
			own = append(own, pr.Number)
		}
	}
	return own, nil
}

func (f *forgejoClient) ReadPRs(ctx context.Context, cwd string, batch PullRequestBatch) ([]PullRequestReadResult, error) {
	return readPRBatch(ctx, cwd, batch, f)
}

func (f *forgejoClient) readPR(ctx context.Context, cwd string, target PullRequestIdentity) (forgejoPR, error) {
	number, err := resolvePRNumber(ctx, cwd, "pull request", target.Number, f.openFromBranch)
	if err != nil {
		return forgejoPR{}, err
	}
	return getJSON[forgejoPR](ctx, f.api, f.pullPath(number))
}

func forgejoConclusion(status string) string {
	switch status {
	case "success":
		return "success"
	case "failure", "error":
		return "failure"
	case "warning":
		return "neutral"
	case "skipped":
		return "skipped"
	default:
		return ""
	}
}

func (f *forgejoClient) check(s forgejoStatus) PullRequestCheck {
	link := s.TargetURL
	if strings.HasPrefix(link, "/") {
		link = f.repo.WebURL + link
	}
	conclusion := forgejoConclusion(s.Status)
	if conclusion == "" {
		return PullRequestCheck{Name: s.Context, URL: link, Status: "pending"}
	}
	return PullRequestCheck{Name: s.Context, URL: link, Status: "completed", Conclusion: conclusion}
}

func checkTotals(checks []PullRequestCheck) (passed, pending int, failed []string) {
	failed = []string{}
	for _, c := range checks {
		switch {
		case c.Status == "pending":
			pending++
		case checkFailed(c):
			failed = append(failed, c.Name)
		default:
			passed++
		}
	}
	return passed, pending, failed
}

func forgejoSubmitted(r forgejoReview) bool {
	return r.State != "PENDING" && r.State != "REQUEST_REVIEW"
}

func forgejoReviewDecision(reviews []forgejoReview) string {
	latest := map[string]string{}
	for _, r := range reviews {
		if !r.Dismissed && (r.State == "APPROVED" || r.State == "REQUEST_CHANGES") {
			latest[r.User.Login] = r.State
		}
	}
	verdicts := slices.Collect(maps.Values(latest))
	switch {
	case slices.Contains(verdicts, "REQUEST_CHANGES"):
		return "CHANGES_REQUESTED"
	case slices.Contains(verdicts, "APPROVED"):
		return "APPROVED"
	default:
		return ""
	}
}

func (f *forgejoClient) ReadPR(ctx context.Context, cwd string, target PullRequestIdentity, include []string) (PullRequestReadResult, error) {
	pr, err := f.readPR(ctx, cwd, target)
	if err != nil {
		return PullRequestReadResult{}, err
	}
	var (
		statuses     []forgejoStatus
		reviews      []forgejoReview
		conversation []forgejoComment
	)
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		var err error
		statuses, err = collectAll(forgejoPages(gctx, f.api, f.repoPath()+"/commits/"+url.PathEscape(pr.Head.SHA)+"/status",
			func(c forgejoCombinedStatus) []forgejoStatus { return c.Statuses }))
		return err
	})
	g.Go(func() error {
		var err error
		reviews, err = collectAll(forgejoList[forgejoReview](gctx, f.api, f.pullPath(pr.Number)+"/reviews"))
		return err
	})
	g.Go(func() error {
		var err error
		conversation, err = collectAll(forgejoList[forgejoComment](gctx, f.api, f.issuePath(pr.Number)+"/comments"))
		return err
	})
	if err := g.Wait(); err != nil {
		return PullRequestReadResult{}, err
	}
	checks := make([]PullRequestCheck, 0, len(statuses))
	for _, s := range statuses {
		checks = append(checks, f.check(s))
	}
	passed, pending, failed := checkTotals(checks)
	submitted := slices.DeleteFunc(slices.Clone(reviews), func(r forgejoReview) bool { return !forgejoSubmitted(r) })
	inline := 0
	for _, r := range submitted {
		inline += r.CommentsCount
	}
	res := PullRequestReadResult{
		PullRequestIdentity: f.identity(pr),
		Title:               pr.Title,
		State:               forgejoPRState(pr),
		IsDraft:             pr.Draft,
		Author:              pr.User.Login,
		HeadBranch:          forgejoHeadBranch(pr),
		BaseBranch:          pr.Base.Ref,
		HeadSHA:             pr.Head.SHA,
		IsCrossRepository:   pr.Head.Repo != nil && pr.Head.Repo.FullName != "" && !strings.EqualFold(pr.Head.Repo.FullName, f.repo.Repository),
		Mergeability:        forgejoMergeability(pr),
		CheckRuns:           checks,
		ChecksPassed:        passed,
		ChecksPending:       pending,
		ChecksFailed:        failed,
		CommentCount:        len(conversation) + inline,
		ReviewCount:         len(submitted),
		ReviewDecision:      forgejoReviewDecision(reviews),
		ClosedAt:            pr.ClosedAt,
		MergedAt:            pr.MergedAt,
	}
	for _, inc := range include {
		switch inc {
		case "body":
			res.Body = pr.Body
		case "comments":
			res.Comments = forgejoConversation(conversation, reviews)
		case "threads":
			threads, err := f.threads(ctx, pr.Number, reviews)
			if err != nil {
				return PullRequestReadResult{}, err
			}
			res.ReviewThreads = threads
			res.UnresolvedThreads = len(slices.DeleteFunc(slices.Clone(threads), func(t PullRequestReviewThread) bool { return t.IsResolved }))
		case "diff":
			raw, err := f.api.do(ctx, http.MethodGet, f.pullPath(pr.Number)+".diff", nil, nil)
			if err != nil {
				return PullRequestReadResult{}, err
			}
			res.DiffPatch = string(raw.body)
		}
	}
	return res, nil
}

func forgejoReadComment(c forgejoComment, kind, path string) PullRequestReadComment {
	return PullRequestReadComment{ID: strconv.Itoa(c.ID), Author: c.User.Login, Body: c.Body, CreatedAt: c.CreatedAt, Kind: kind, Path: path}
}

func forgejoConversation(conversation []forgejoComment, reviews []forgejoReview) []PullRequestReadComment {
	out := make([]PullRequestReadComment, 0, len(conversation)+len(reviews))
	for _, c := range conversation {
		out = append(out, forgejoReadComment(c, "issue_comment", ""))
	}
	reviewStates := map[string]string{"APPROVED": "APPROVED", "REQUEST_CHANGES": "CHANGES_REQUESTED", "COMMENT": "COMMENTED"}
	for _, r := range reviews {
		if strings.TrimSpace(r.Body) == "" || !forgejoSubmitted(r) {
			continue
		}
		out = append(out, PullRequestReadComment{
			ID: strconv.Itoa(r.ID), Author: r.User.Login, Body: r.Body, CreatedAt: r.SubmittedAt, Kind: "review",
			ReviewState: cmp.Or(reviewStates[r.State], r.State),
		})
	}
	slices.SortStableFunc(out, func(a, b PullRequestReadComment) int { return strings.Compare(a.CreatedAt, b.CreatedAt) })
	return out
}

func (f *forgejoClient) threads(ctx context.Context, number int, reviews []forgejoReview) ([]PullRequestReviewThread, error) {
	type anchor struct {
		path             string
		newLine, oldLine int
	}
	var threads []PullRequestReviewThread
	for _, r := range reviews {
		if r.CommentsCount == 0 || !forgejoSubmitted(r) {
			continue
		}
		var comments []forgejoReviewComment
		if _, err := f.api.do(ctx, http.MethodGet, fmt.Sprintf("%s/reviews/%d/comments", f.pullPath(number), r.ID), nil, &comments); err != nil {
			return nil, err
		}
		conversations := map[anchor][]forgejoReviewComment{}
		var order []anchor
		for _, c := range comments {
			at := anchor{c.Path, c.Position, c.OriginalPosition}
			if _, seen := conversations[at]; !seen {
				order = append(order, at)
			}
			conversations[at] = append(conversations[at], c)
		}
		for _, at := range order {
			notes := conversations[at]
			read := make([]PullRequestReadComment, 0, len(notes))
			for _, c := range notes {
				read = append(read, forgejoReadComment(c.forgejoComment, "review_comment", at.path))
			}
			threads = append(threads, PullRequestReviewThread{
				ID:         fmt.Sprintf("%d/%d", r.ID, notes[0].ID),
				Path:       at.path,
				Line:       new(cmp.Or(at.newLine, at.oldLine)),
				IsResolved: slices.ContainsFunc(notes, func(c forgejoReviewComment) bool { return c.Resolver != nil }),
				Comments:   read,
			})
		}
	}
	return threads, nil
}

var forgejoListStates = map[string]struct {
	query string
	only  domain.PullRequestState
}{
	"":       {query: "open"},
	"open":   {query: "open"},
	"closed": {query: "closed", only: domain.PullRequestStateClosed},
	"merged": {query: "closed", only: domain.PullRequestStateMerged},
	"all":    {query: "all"},
}

func (f *forgejoClient) ListPRs(ctx context.Context, _ string, state, query string, limit int) ([]PullRequestSummary, error) {
	filter, ok := forgejoListStates[state]
	if !ok {
		return nil, fmt.Errorf("unsupported state %q (expected open, closed, merged, or all)", state)
	}
	if strings.TrimSpace(query) != "" {
		return nil, unsupported(KindForgejo, "searching pull requests by text, list them without a query")
	}
	out := make([]PullRequestSummary, 0, limit)
	for pr, err := range forgejoList[forgejoPR](ctx, f.api, f.repoPath()+"/pulls?sort=recentupdate&state="+filter.query) {
		if err != nil {
			return nil, err
		}
		if pr.Number == 0 || (filter.only != "" && forgejoPRState(pr) != filter.only) {
			continue
		}
		out = append(out, PullRequestSummary{
			Number: pr.Number, Title: pr.Title, URL: pr.HTMLURL, Author: pr.User.Login,
			HeadBranch: forgejoHeadBranch(pr), BaseBranch: pr.Base.Ref, State: forgejoPRState(pr),
			IsDraft: pr.Draft, IsCrossRepository: pr.Head.Repo != nil && pr.Head.Repo.FullName != "" && !strings.EqualFold(pr.Head.Repo.FullName, f.repo.Repository), UpdatedAt: pr.UpdatedAt,
		})
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

var forgejoDraftPrefix = regexp.MustCompile(`(?i)^((wip:|\[wip\])\s*)+`)

func forgejoTitle(title string, draft bool) string {
	bare := forgejoDraftPrefix.ReplaceAllString(title, "")
	if draft {
		return "WIP: " + bare
	}
	return bare
}

func forgejoDraftMismatch(pr forgejoPR, draft bool) error {
	switch {
	case pr.Draft == draft:
		return nil
	case draft:
		return fmt.Errorf("pull request %d is not a draft, this Forgejo server does not treat a WIP: title prefix as work in progress", pr.Number)
	default:
		return fmt.Errorf("pull request %d is still a draft, its title keeps a work-in-progress prefix this Forgejo server is configured with, edit the title by hand", pr.Number)
	}
}

func forgejoUsernames(names []string) []string {
	out := make([]string, 0, len(names))
	for _, n := range names {
		out = append(out, strings.TrimPrefix(n, "@"))
	}
	return out
}

func (f *forgejoClient) addLabels(ctx context.Context, number int, names []string) error {
	var applied []forgejoLabel
	if _, err := f.api.do(ctx, http.MethodPost, f.issuePath(number)+"/labels", map[string][]string{"labels": names}, &applied); err != nil {
		return err
	}
	missing := slices.DeleteFunc(slices.Clone(names), func(name string) bool {
		return slices.ContainsFunc(applied, func(l forgejoLabel) bool { return l.Name == name })
	})
	if len(missing) > 0 {
		return fmt.Errorf("%s has no label named %s", f.repo.Repository, strings.Join(missing, ", "))
	}
	return nil
}

func (f *forgejoClient) defaultBranch(ctx context.Context, base string) (string, error) {
	if base != "" {
		return base, nil
	}
	var repo struct {
		DefaultBranch string `json:"default_branch"`
	}
	_, err := f.api.do(ctx, http.MethodGet, f.repoPath(), nil, &repo)
	return repo.DefaultBranch, err
}

func (f *forgejoClient) CreatePR(ctx context.Context, in CreatePRInput) (CreatePRResult, bool, error) {
	head, err := headBranch(ctx, in.Cwd, in.Head)
	if err != nil {
		return CreatePRResult{}, false, err
	}
	if err := pushBranch(ctx, in.Cwd, head); err != nil {
		return CreatePRResult{}, false, err
	}
	base, err := f.defaultBranch(ctx, in.Base)
	if err != nil {
		return CreatePRResult{}, false, err
	}
	var pr forgejoPR
	if _, err := f.api.do(ctx, http.MethodPost, f.repoPath()+"/pulls", map[string]string{
		"head": head, "base": base, "title": map[bool]string{false: in.Title, true: forgejoTitle(in.Title, true)}[in.Draft], "body": in.Body,
	}, &pr); err != nil {
		return CreatePRResult{}, false, err
	}
	res := CreatePRResult{PullRequestIdentity: f.identity(pr), HeadBranch: head}
	if in.Draft {
		if err := forgejoDraftMismatch(pr, true); err != nil {
			return res, true, err
		}
	}
	if len(in.Labels) > 0 {
		if err := f.addLabels(ctx, pr.Number, in.Labels); err != nil {
			return res, true, fmt.Errorf("could not label it: %w", err)
		}
	}
	return res, true, nil
}

func forgejoEditedTitle(pr forgejoPR, in UpdatePRInput) *string {
	switch {
	case in.Ready != nil:
		return new(forgejoTitle(*cmp.Or(in.Title, &pr.Title), !*in.Ready))
	case in.Title != nil:
		return new(forgejoTitle(*in.Title, pr.Draft))
	default:
		return nil
	}
}

func (f *forgejoClient) UpdatePR(ctx context.Context, in UpdatePRInput) (PullRequestIdentity, error) {
	pr, err := f.readPR(ctx, in.Cwd, in.Target)
	if err != nil {
		return PullRequestIdentity{}, err
	}
	var base *string
	if in.Base != nil && strings.TrimSpace(*in.Base) != "" {
		trimmed := strings.TrimSpace(*in.Base)
		base = &trimmed
	}
	edit := forgejoPREdit{
		Title: forgejoEditedTitle(pr, in),
		Body:  in.Body,
		Base:  base,
		State: map[string]string{"closed": "closed", "open": "open"}[in.State],
	}
	if edit != (forgejoPREdit{}) {
		if _, err := f.api.do(ctx, http.MethodPatch, f.pullPath(pr.Number), edit, &pr); err != nil {
			return PullRequestIdentity{}, err
		}
	}
	if in.Ready != nil {
		if err := forgejoDraftMismatch(pr, !*in.Ready); err != nil {
			return PullRequestIdentity{}, err
		}
	}
	if len(in.AddLabels) > 0 {
		if err := f.addLabels(ctx, pr.Number, in.AddLabels); err != nil {
			return PullRequestIdentity{}, err
		}
	}
	for _, label := range pr.Labels {
		if !slices.Contains(in.RemoveLabels, label.Name) {
			continue
		}
		if _, err := f.api.do(ctx, http.MethodDelete, fmt.Sprintf("%s/labels/%d", f.issuePath(pr.Number), label.ID), nil, nil); err != nil {
			return PullRequestIdentity{}, err
		}
	}
	if len(in.RequestReviewers) > 0 {
		if _, err := f.api.do(ctx, http.MethodPost, f.pullPath(pr.Number)+"/requested_reviewers", map[string][]string{"reviewers": forgejoUsernames(in.RequestReviewers)}, nil); err != nil {
			return PullRequestIdentity{}, err
		}
	}
	return f.identity(pr), nil
}

func parseForgejoThread(id string) (review, comment int, err error) {
	r, c, _ := strings.Cut(id, "/")
	review, rerr := strconv.Atoi(r)
	comment, cerr := strconv.Atoi(c)
	if rerr != nil || cerr != nil {
		return 0, 0, fmt.Errorf("invalid Forgejo review thread id %q, pass the id ReadPR returned", id)
	}
	return review, comment, nil
}

func (f *forgejoClient) RespondPR(ctx context.Context, cwd string, target PullRequestIdentity, reviewThreadID, body string, resolved *bool) (bool, *bool, error) {
	if reviewThreadID != "" && resolved != nil {
		return false, nil, unsupported(KindForgejo, "resolving review threads through its API")
	}
	if body == "" {
		return false, nil, nil
	}
	number, err := resolvePRNumber(ctx, cwd, "pull request", target.Number, f.openFromBranch)
	if err != nil {
		return false, nil, err
	}
	if reviewThreadID == "" {
		_, err := f.api.do(ctx, http.MethodPost, f.issuePath(number)+"/comments", map[string]string{"body": body}, nil)
		return err == nil, nil, err
	}
	reviewID, commentID, err := parseForgejoThread(reviewThreadID)
	if err != nil {
		return false, nil, err
	}
	reviewComments := fmt.Sprintf("%s/reviews/%d/comments", f.pullPath(number), reviewID)
	var first forgejoReviewComment
	if _, err := f.api.do(ctx, http.MethodGet, fmt.Sprintf("%s/%d", reviewComments, commentID), nil, &first); err != nil {
		return false, nil, err
	}
	_, err = f.api.do(ctx, http.MethodPost, reviewComments, map[string]any{
		"path": first.Path, "body": body, "new_position": first.Position, "old_position": first.OriginalPosition,
	}, nil)
	return err == nil, nil, err
}

func (f *forgejoClient) ReviewPR(ctx context.Context, in ReviewPRInput) (PullRequestIdentity, error) {
	if slices.ContainsFunc(in.Comments, func(c ReviewLineComment) bool { return c.StartLine != 0 && c.StartLine != c.Line }) {
		return PullRequestIdentity{}, unsupported(KindForgejo, "multi-line review comments, comment on a single line")
	}
	pr, err := f.readPR(ctx, in.Cwd, in.Target)
	if err != nil {
		return PullRequestIdentity{}, err
	}
	if in.ExpectedHeadSHA != "" && pr.Head.SHA != in.ExpectedHeadSHA {
		return PullRequestIdentity{}, fmt.Errorf("PR head moved from %s to %s", in.ExpectedHeadSHA, pr.Head.SHA)
	}
	type lineComment struct {
		Path        string `json:"path"`
		Body        string `json:"body"`
		NewPosition int    `json:"new_position"`
		OldPosition int    `json:"old_position"`
	}
	comments := make([]lineComment, 0, len(in.Comments))
	for _, c := range in.Comments {
		if strings.EqualFold(c.Side, "left") {
			comments = append(comments, lineComment{Path: c.Path, Body: c.Body, OldPosition: c.Line})
			continue
		}
		comments = append(comments, lineComment{Path: c.Path, Body: c.Body, NewPosition: c.Line})
	}
	event := cmp.Or(map[string]string{"approve": "APPROVED", "request_changes": "REQUEST_CHANGES"}[in.Verdict], "COMMENT")
	if _, err := f.api.do(ctx, http.MethodPost, f.pullPath(pr.Number)+"/reviews", map[string]any{
		"event": event, "body": in.Body, "commit_id": pr.Head.SHA, "comments": comments,
	}, nil); err != nil {
		return PullRequestIdentity{}, err
	}
	return f.identity(pr), nil
}

func (f *forgejoClient) mergeStyle(ctx context.Context, method string) (string, error) {
	if method != "" {
		return method, nil
	}
	var repo struct {
		DefaultMergeStyle string `json:"default_merge_style"`
	}
	_, err := f.api.do(ctx, http.MethodGet, f.repoPath(), nil, &repo)
	return repo.DefaultMergeStyle, err
}

func (f *forgejoClient) MergePR(ctx context.Context, in MergePRInput) (PullRequestIdentity, *domain.PullRequestState, error) {
	number, err := resolvePRNumber(ctx, in.Cwd, "pull request", in.Target.Number, f.openFromBranch)
	if err != nil {
		return PullRequestIdentity{}, nil, err
	}
	if in.Auto && in.ExpectedHeadSHA != "" {
		var pr forgejoPR
		if _, err := f.api.do(ctx, http.MethodGet, f.pullPath(number), nil, &pr); err != nil {
			return PullRequestIdentity{}, nil, err
		}
		if pr.Head.SHA != in.ExpectedHeadSHA {
			return PullRequestIdentity{}, nil, fmt.Errorf("PR head moved from %s to %s", in.ExpectedHeadSHA, pr.Head.SHA)
		}
	}
	style, err := f.mergeStyle(ctx, in.Method)
	if err != nil {
		return PullRequestIdentity{}, nil, err
	}
	merge := struct {
		Do                     string `json:"Do"`
		HeadCommitID           string `json:"head_commit_id,omitempty"`
		MergeWhenChecksSucceed bool   `json:"merge_when_checks_succeed,omitempty"`
	}{style, in.ExpectedHeadSHA, in.Auto}
	if _, err := f.api.do(ctx, http.MethodPost, f.pullPath(number)+"/merge", merge, nil); err != nil {
		return PullRequestIdentity{}, nil, err
	}
	var pr forgejoPR
	if _, err := f.api.do(ctx, http.MethodGet, f.pullPath(number), nil, &pr); err != nil {
		return PullRequestIdentity{}, nil, err
	}
	state := forgejoPRState(pr)
	return f.identity(pr), &state, nil
}

func (f *forgejoClient) CILogs(context.Context, string, PullRequestIdentity, string, int) ([]CheckLogEntry, error) {
	return nil, unsupported(KindForgejo, "reading CI logs in xocode yet, open the check's URL instead")
}

func (f *forgejoClient) CIRerun(context.Context, string, PullRequestIdentity, string) ([]RerunCheckEntry, error) {
	return nil, unsupported(KindForgejo, "rerunning CI in xocode yet, rerun it from the check's URL instead")
}

func (f *forgejoClient) issueItem(issue forgejoIssue) IssueItem {
	labels := make([]string, 0, len(issue.Labels))
	for _, l := range issue.Labels {
		labels = append(labels, l.Name)
	}
	assignees := make([]string, 0, len(issue.Assignees))
	for _, a := range issue.Assignees {
		assignees = append(assignees, a.Login)
	}
	return IssueItem{
		Host: f.repo.Host, Scope: f.repo.Repository, Key: strconv.Itoa(issue.Number), URL: issue.HTMLURL,
		Title: issue.Title, Body: issue.Body, State: issue.State, States: []string{"open", "closed"},
		Labels: labels, Assignees: assignees, UpdatedAt: issue.UpdatedAt,
	}
}

func forgejoIssueNumber(keyOrURL string) (int, error) {
	key := strings.TrimPrefix(strings.TrimSpace(keyOrURL), "#")
	if _, _, k, err := ParseIssueURL(keyOrURL); err == nil {
		key = k
	}
	number, err := strconv.Atoi(key)
	if err != nil {
		return 0, fmt.Errorf("invalid Forgejo issue %q", keyOrURL)
	}
	return number, nil
}

func (f *forgejoClient) ListIssues(ctx context.Context, _ string, state, query string, limit int) ([]IssueItem, error) {
	params := url.Values{
		"type":  {"issues"},
		"sort":  {"recentupdate"},
		"state": {map[string]string{"": "open", "open": "open", "closed": "closed", "all": "all"}[state]},
	}
	if params.Get("state") == "" {
		return nil, fmt.Errorf("unsupported Forgejo issue state %q (expected open, closed, or all)", state)
	}
	if q := strings.TrimSpace(query); q != "" {
		params.Set("q", q)
	}
	out := make([]IssueItem, 0, limit)
	for issue, err := range forgejoList[forgejoIssue](ctx, f.api, f.repoPath()+"/issues?"+params.Encode()) {
		if err != nil {
			return nil, err
		}
		item := f.issueItem(issue)
		item.Body = ""
		out = append(out, item)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (f *forgejoClient) ReadIssue(ctx context.Context, _ string, keyOrURL string) (IssueItem, error) {
	number, err := forgejoIssueNumber(keyOrURL)
	if err != nil {
		return IssueItem{}, err
	}
	var issue forgejoIssue
	if _, err := f.api.do(ctx, http.MethodGet, f.issuePath(number), nil, &issue); err != nil {
		return IssueItem{}, err
	}
	return f.issueItem(issue), nil
}

func (f *forgejoClient) CreateIssue(ctx context.Context, cwd string, title, body string, labels, assignees []string) (IssueItem, error) {
	var issue forgejoIssue
	if _, err := f.api.do(ctx, http.MethodPost, f.repoPath()+"/issues", map[string]any{
		"title": title, "body": body, "assignees": forgejoUsernames(assignees),
	}, &issue); err != nil {
		return IssueItem{}, err
	}
	if len(labels) == 0 {
		return f.issueItem(issue), nil
	}
	if err := f.addLabels(ctx, issue.Number, labels); err != nil {
		return f.issueItem(issue), fmt.Errorf("created %s but could not label it: %w", issue.HTMLURL, err)
	}
	return f.ReadIssue(ctx, cwd, strconv.Itoa(issue.Number))
}

func (f *forgejoClient) replaceLabels(ctx context.Context, number int, names []string) error {
	if names == nil {
		names = []string{}
	}
	var applied []forgejoLabel
	if _, err := f.api.do(ctx, http.MethodPut, f.issuePath(number)+"/labels", map[string][]string{"labels": names}, &applied); err != nil {
		return err
	}
	missing := slices.DeleteFunc(slices.Clone(names), func(name string) bool {
		return slices.ContainsFunc(applied, func(l forgejoLabel) bool { return l.Name == name })
	})
	if len(missing) > 0 {
		return fmt.Errorf("%s has no label named %s", f.repo.Repository, strings.Join(missing, ", "))
	}
	return nil
}

func (f *forgejoClient) UpdateIssue(ctx context.Context, cwd, keyOrURL string, in UpdateIssueInput) (IssueItem, error) {
	if in.Empty() {
		return IssueItem{}, fmt.Errorf("specify an issue change")
	}
	number, err := forgejoIssueNumber(keyOrURL)
	if err != nil {
		return IssueItem{}, err
	}
	payload := map[string]any{}
	if in.Title != nil {
		payload["title"] = *in.Title
	}
	if in.Body != nil {
		payload["body"] = *in.Body
	}
	if in.Assignees != nil {
		payload["assignees"] = forgejoUsernames(*in.Assignees)
	}
	if len(payload) > 0 {
		if _, err := f.api.do(ctx, http.MethodPatch, f.issuePath(number), payload, nil); err != nil {
			return IssueItem{}, err
		}
	}
	if in.Labels != nil {
		if err := f.replaceLabels(ctx, number, *in.Labels); err != nil {
			return IssueItem{}, err
		}
	}
	return f.ReadIssue(ctx, cwd, strconv.Itoa(number))
}

func (f *forgejoClient) CommentIssue(ctx context.Context, cwd, keyOrURL, body string, internal bool) (IssueItem, error) {
	if internal {
		return IssueItem{}, unsupported(KindForgejo, "internal issue comments, every comment is visible to anyone who can read the issue")
	}
	number, err := forgejoIssueNumber(keyOrURL)
	if err != nil {
		return IssueItem{}, err
	}
	if _, err := f.api.do(ctx, http.MethodPost, f.issuePath(number)+"/comments", map[string]string{"body": body}, nil); err != nil {
		return IssueItem{}, err
	}
	return f.ReadIssue(ctx, cwd, keyOrURL)
}

func (f *forgejoClient) SetIssueState(ctx context.Context, _ string, keyOrURL, state string) (IssueItem, error) {
	want := map[string]string{"closed": "closed", "close": "closed", "open": "open", "reopen": "open"}[strings.ToLower(strings.TrimSpace(state))]
	if want == "" {
		return IssueItem{}, fmt.Errorf("unsupported Forgejo issue state %q (expected open or closed)", state)
	}
	number, err := forgejoIssueNumber(keyOrURL)
	if err != nil {
		return IssueItem{}, err
	}
	var issue forgejoIssue
	if _, err := f.api.do(ctx, http.MethodPatch, f.issuePath(number), map[string]string{"state": want}, &issue); err != nil {
		return IssueItem{}, err
	}
	return f.issueItem(issue), nil
}
