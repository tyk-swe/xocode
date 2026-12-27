package forge

import (
	"cmp"
	"context"
	"fmt"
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

type gitLabClient struct {
	api  restAPI
	repo Remote
}

type gitLabUser struct {
	ID       int    `json:"id"`
	Username string `json:"username"`
}

type gitLabMR struct {
	IID                 int        `json:"iid"`
	WebURL              string     `json:"web_url"`
	Title               string     `json:"title"`
	Description         string     `json:"description"`
	State               string     `json:"state"`
	Draft               bool       `json:"draft"`
	Author              gitLabUser `json:"author"`
	ProjectID           int        `json:"project_id"`
	SourceProjectID     int        `json:"source_project_id"`
	SourceBranch        string     `json:"source_branch"`
	TargetBranch        string     `json:"target_branch"`
	SHA                 string     `json:"sha"`
	DetailedMergeStatus string     `json:"detailed_merge_status"`
	HasConflicts        bool       `json:"has_conflicts"`
	UserNotesCount      int        `json:"user_notes_count"`
	UpdatedAt           string     `json:"updated_at"`
	ClosedAt            *time.Time `json:"closed_at"`
	MergedAt            *time.Time `json:"merged_at"`
	DiffRefs            *struct {
		BaseSHA  string `json:"base_sha"`
		StartSHA string `json:"start_sha"`
		HeadSHA  string `json:"head_sha"`
	} `json:"diff_refs"`
	Reviewers    []gitLabUser `json:"reviewers"`
	HeadPipeline *struct {
		ID        int `json:"id"`
		ProjectID int `json:"project_id"`
	} `json:"head_pipeline"`
}

type gitLabNote struct {
	ID         int        `json:"id"`
	Body       string     `json:"body"`
	Author     gitLabUser `json:"author"`
	CreatedAt  string     `json:"created_at"`
	System     bool       `json:"system"`
	Resolvable bool       `json:"resolvable"`
	Resolved   bool       `json:"resolved"`
	Position   *struct {
		NewPath string `json:"new_path"`
		OldPath string `json:"old_path"`
		NewLine *int   `json:"new_line"`
		OldLine *int   `json:"old_line"`
	} `json:"position"`
}

type gitLabReviewer struct {
	State string `json:"state"`
}

type gitLabJob struct {
	ID           int    `json:"id"`
	Name         string `json:"name"`
	Status       string `json:"status"`
	WebURL       string `json:"web_url"`
	AllowFailure bool   `json:"allow_failure"`
	Pipeline     struct {
		ProjectID int `json:"project_id"`
	} `json:"pipeline"`
	DownstreamPipeline *struct {
		WebURL string `json:"web_url"`
	} `json:"downstream_pipeline"`
}

type gitLabIssue struct {
	IID         int          `json:"iid"`
	WebURL      string       `json:"web_url"`
	Title       string       `json:"title"`
	Description string       `json:"description"`
	State       string       `json:"state"`
	Labels      []string     `json:"labels"`
	Assignees   []gitLabUser `json:"assignees"`
	UpdatedAt   string       `json:"updated_at"`
}

func newGitLabClient(httpClient *http.Client, repo Remote, cred Credential) *gitLabClient {
	return &gitLabClient{
		api: restAPI{
			http: httpClient,
			base: repo.WebURL + "/api/v4",
			kind: KindGitLab,
			authorize: func(r *http.Request) {
				if cred.Secret != "" {
					r.Header.Set("Authorization", "Bearer "+cred.Secret)
				}
			},
		},
		repo: repo,
	}
}

func (g *gitLabClient) project() string {
	return "/projects/" + url.PathEscape(g.repo.Repository)
}

func (g *gitLabClient) mrPath(number int) string {
	return fmt.Sprintf("%s/merge_requests/%d", g.project(), number)
}

func (g *gitLabClient) identity(mr gitLabMR) PullRequestIdentity {
	return PullRequestIdentity{Host: g.repo.Host, Repository: g.repo.Repository, Number: mr.IID, URL: mr.WebURL}
}

func (g *gitLabClient) Available(context.Context, string) bool { return true }

func gitLabPRState(state string) domain.PullRequestState {
	switch state {
	case "opened", "locked":
		return domain.PullRequestStateOpen
	case "merged":
		return domain.PullRequestStateMerged
	default:
		return domain.PullRequestStateClosed
	}
}

func gitLabMergeability(mr gitLabMR) string {
	switch {
	case mr.HasConflicts || mr.DetailedMergeStatus == "conflict":
		return "conflicting"
	case mr.DetailedMergeStatus == "mergeable":
		return "mergeable"
	case slices.Contains([]string{"checking", "unchecked", "preparing", "approvals_syncing", ""}, mr.DetailedMergeStatus):
		return "unknown"
	default:
		return "blocked"
	}
}

func gitLabConclusion(s gitLabJob) string {
	switch {
	case s.Status == "success":
		return "success"
	case s.Status == "skipped" || s.Status == "manual" && s.AllowFailure:
		return "skipped"
	case (s.Status == "failed" || s.Status == "canceled") && s.AllowFailure:
		return "neutral"
	case s.Status == "failed":
		return "failure"
	case s.Status == "canceled":
		return "cancelled"
	default:
		return ""
	}
}

func gitLabCheck(s gitLabJob) PullRequestCheck {
	conclusion := gitLabConclusion(s)
	if conclusion == "" {
		return PullRequestCheck{Name: s.Name, URL: s.WebURL, Status: "pending"}
	}
	return PullRequestCheck{Name: s.Name, URL: s.WebURL, Status: "completed", Conclusion: conclusion}
}

func checkFailed(c PullRequestCheck) bool {
	return c.Conclusion == "failure" || c.Conclusion == "cancelled"
}

func gitLabPages[T any](ctx context.Context, api restAPI, path string) ([]T, error) {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	var all []T
	for page := "1"; page != ""; {
		var batch []T
		resp, err := api.do(ctx, http.MethodGet, path+sep+"per_page=100&page="+page, nil, &batch)
		if err != nil {
			return nil, err
		}
		all = append(all, batch...)
		next := strings.TrimSpace(resp.header.Get("X-Next-Page"))
		if next == "" || next == page {
			break
		}
		page = next
	}
	return all, nil
}

func (g *gitLabClient) jobs(ctx context.Context, mr gitLabMR) ([]gitLabJob, error) {
	if mr.HeadPipeline == nil {
		return nil, nil
	}
	pipeline := fmt.Sprintf("/projects/%d/pipelines/%d", mr.HeadPipeline.ProjectID, mr.HeadPipeline.ID)
	var (
		jobs     []gitLabJob
		triggers []gitLabJob
	)
	eg, gctx := errgroup.WithContext(ctx)
	eg.Go(func() error {
		var err error
		jobs, err = gitLabPages[gitLabJob](gctx, g.api, pipeline+"/jobs")
		return err
	})
	eg.Go(func() error {
		var err error
		triggers, err = gitLabPages[gitLabJob](gctx, g.api, pipeline+"/bridges")
		return err
	})
	if err := eg.Wait(); err != nil {
		return nil, err
	}
	return append(jobs, triggers...), nil
}

func jobPath(job gitLabJob, action string) string {
	return fmt.Sprintf("/projects/%d/jobs/%d/%s", job.Pipeline.ProjectID, job.ID, action)
}

func (g *gitLabClient) openFromBranch(ctx context.Context, branch string) ([]int, error) {
	mrs, err := gitLabPages[gitLabMR](ctx, g.api, g.project()+"/merge_requests?state=opened&source_branch="+url.QueryEscape(branch))
	if err != nil {
		return nil, err
	}
	own := []int{}
	for _, mr := range mrs {
		if mr.SourceProjectID == mr.ProjectID {
			own = append(own, mr.IID)
		}
	}
	return own, nil
}

func (g *gitLabClient) readMR(ctx context.Context, cwd string, target PullRequestIdentity) (gitLabMR, error) {
	number, err := resolvePRNumber(ctx, cwd, "merge request", target.Number, g.openFromBranch)
	if err != nil {
		return gitLabMR{}, err
	}
	return getJSON[gitLabMR](ctx, g.api, g.mrPath(number))
}

func (g *gitLabClient) ReadPR(ctx context.Context, cwd string, target PullRequestIdentity, include []string) (PullRequestReadResult, error) {
	mr, err := g.readMR(ctx, cwd, target)
	if err != nil {
		return PullRequestReadResult{}, err
	}
	var (
		pipelineJobs []gitLabJob
		triggers     []gitLabJob
		approvals    struct {
			Approved   bool                        `json:"approved"`
			ApprovedBy []struct{ User gitLabUser } `json:"approved_by"`
		}
		reviewers []gitLabReviewer
	)
	eg, gctx := errgroup.WithContext(ctx)
	if mr.HeadPipeline != nil {
		pipeline := fmt.Sprintf("/projects/%d/pipelines/%d", mr.HeadPipeline.ProjectID, mr.HeadPipeline.ID)
		eg.Go(func() error {
			var err error
			pipelineJobs, err = gitLabPages[gitLabJob](gctx, g.api, pipeline+"/jobs")
			return err
		})
		eg.Go(func() error {
			var err error
			triggers, err = gitLabPages[gitLabJob](gctx, g.api, pipeline+"/bridges")
			return err
		})
	}
	eg.Go(func() error {
		_, err := g.api.do(gctx, http.MethodGet, g.mrPath(mr.IID)+"/approvals", nil, &approvals)
		return err
	})
	eg.Go(func() error {
		_, err := g.api.do(gctx, http.MethodGet, g.mrPath(mr.IID)+"/reviewers", nil, &reviewers)
		return err
	})
	if err := eg.Wait(); err != nil {
		return PullRequestReadResult{}, err
	}
	jobs := append(pipelineJobs, triggers...)
	res := PullRequestReadResult{
		PullRequestIdentity: g.identity(mr),
		Title:               mr.Title,
		State:               gitLabPRState(mr.State),
		IsDraft:             mr.Draft,
		Author:              mr.Author.Username,
		HeadBranch:          mr.SourceBranch,
		BaseBranch:          mr.TargetBranch,
		HeadSHA:             mr.SHA,
		IsCrossRepository:   mr.SourceProjectID != 0 && mr.ProjectID != 0 && mr.SourceProjectID != mr.ProjectID,
		Mergeability:        gitLabMergeability(mr),
		CommentCount:        mr.UserNotesCount,
		ClosedAt:            mr.ClosedAt,
		MergedAt:            mr.MergedAt,
	}
	for _, job := range jobs {
		res.CheckRuns = append(res.CheckRuns, gitLabCheck(job))
	}
	res.ChecksPassed, res.ChecksPending, res.ChecksFailed = checkTotals(res.CheckRuns)
	requestedChanges := len(slices.DeleteFunc(reviewers, func(r gitLabReviewer) bool { return r.State != "requested_changes" }))
	res.ReviewCount = len(approvals.ApprovedBy) + requestedChanges
	switch {
	case requestedChanges > 0:
		res.ReviewDecision = "CHANGES_REQUESTED"
	case approvals.Approved && len(approvals.ApprovedBy) > 0:
		res.ReviewDecision = "APPROVED"
	}
	withComments, withThreads := slices.Contains(include, "comments"), slices.Contains(include, "threads")
	if withComments || withThreads {
		if err := g.addDiscussions(ctx, &res, withComments, withThreads); err != nil {
			return PullRequestReadResult{}, err
		}
	}
	for _, inc := range include {
		switch inc {
		case "body":
			res.Body = mr.Description
		case "diff":
			raw, err := g.api.do(ctx, http.MethodGet, g.mrPath(mr.IID)+"/raw_diffs", nil, nil)
			if err != nil {
				return PullRequestReadResult{}, err
			}
			res.DiffPatch = string(raw.body)
		}
	}
	return res, nil
}

func (g *gitLabClient) ReadPRs(ctx context.Context, cwd string, batch PullRequestBatch) ([]PullRequestReadResult, error) {
	return readPRBatch(ctx, cwd, batch, g)
}

func gitLabComment(n gitLabNote, kind, path string) PullRequestReadComment {
	return PullRequestReadComment{ID: strconv.Itoa(n.ID), Author: n.Author.Username, Body: n.Body, CreatedAt: n.CreatedAt, Kind: kind, Path: path}
}

func (g *gitLabClient) addDiscussions(ctx context.Context, res *PullRequestReadResult, withComments, withThreads bool) error {
	discussions, err := gitLabPages[struct {
		ID    string       `json:"id"`
		Notes []gitLabNote `json:"notes"`
	}](ctx, g.api, g.mrPath(res.Number)+"/discussions")
	if err != nil {
		return err
	}
	for _, d := range discussions {
		notes := slices.DeleteFunc(slices.Clone(d.Notes), func(n gitLabNote) bool { return n.System })
		if len(notes) == 0 {
			continue
		}
		first := notes[0]
		if !first.Resolvable && withComments {
			for _, n := range notes {
				res.Comments = append(res.Comments, gitLabComment(n, "issue_comment", ""))
			}
		}
		if !first.Resolvable {
			continue
		}
		resolved := !slices.ContainsFunc(notes, func(n gitLabNote) bool { return n.Resolvable && !n.Resolved })
		if !resolved {
			res.UnresolvedThreads++
		}
		if !withThreads {
			continue
		}
		path, line := "", (*int)(nil)
		if first.Position != nil {
			path, line = cmp.Or(first.Position.NewPath, first.Position.OldPath), cmp.Or(first.Position.NewLine, first.Position.OldLine)
		}
		comments := make([]PullRequestReadComment, 0, len(notes))
		for _, n := range notes {
			comments = append(comments, gitLabComment(n, "review_comment", path))
		}
		res.ReviewThreads = append(res.ReviewThreads, PullRequestReviewThread{
			ID: d.ID, Path: path, Line: line, IsResolved: resolved, Comments: comments,
		})
	}
	return nil
}

func (g *gitLabClient) ListPRs(ctx context.Context, _ string, state, query string, limit int) ([]PullRequestSummary, error) {
	params := url.Values{
		"state":    {map[string]string{"": "opened", "open": "opened", "closed": "closed", "merged": "merged", "all": "all"}[state]},
		"per_page": {strconv.Itoa(limit)},
		"order_by": {"updated_at"},
	}
	if params.Get("state") == "" {
		return nil, fmt.Errorf("unsupported state %q (expected open, closed, merged, or all)", state)
	}
	if q := strings.TrimSpace(query); q != "" {
		params.Set("search", q)
	}
	var mrs []gitLabMR
	if _, err := g.api.do(ctx, http.MethodGet, g.project()+"/merge_requests?"+params.Encode(), nil, &mrs); err != nil {
		return nil, err
	}
	out := make([]PullRequestSummary, 0, len(mrs))
	for _, mr := range mrs {
		out = append(out, PullRequestSummary{
			Number: mr.IID, Title: mr.Title, URL: mr.WebURL, Author: mr.Author.Username,
			HeadBranch: mr.SourceBranch, BaseBranch: mr.TargetBranch, State: gitLabPRState(mr.State),
			IsDraft: mr.Draft, IsCrossRepository: mr.SourceProjectID != 0 && mr.ProjectID != 0 && mr.SourceProjectID != mr.ProjectID, UpdatedAt: mr.UpdatedAt,
		})
	}
	return out, nil
}

var gitLabDraftPrefix = regexp.MustCompile(`(?i)^\s*((\[draft\]|\(draft\)|draft:)\s*)+`)

func (g *gitLabClient) CreatePR(ctx context.Context, in CreatePRInput) (CreatePRResult, bool, error) {
	head, err := headBranch(ctx, in.Cwd, in.Head)
	if err != nil {
		return CreatePRResult{}, false, err
	}
	if err := pushBranch(ctx, in.Cwd, head); err != nil {
		return CreatePRResult{}, false, err
	}
	base := in.Base
	if base == "" {
		var project struct {
			DefaultBranch string `json:"default_branch"`
		}
		if _, err := g.api.do(ctx, http.MethodGet, g.project(), nil, &project); err != nil {
			return CreatePRResult{}, false, err
		}
		base = project.DefaultBranch
	}
	title := in.Title
	if in.Draft && !gitLabDraftPrefix.MatchString(title) {
		title = "Draft: " + title
	}
	var mr gitLabMR
	if _, err := g.api.do(ctx, http.MethodPost, g.project()+"/merge_requests", map[string]any{
		"source_branch": head, "target_branch": base, "title": title, "description": in.Body, "labels": strings.Join(in.Labels, ","),
	}, &mr); err != nil {
		return CreatePRResult{}, false, err
	}
	return CreatePRResult{PullRequestIdentity: g.identity(mr), HeadBranch: head}, true, nil
}

func (g *gitLabClient) userIDs(ctx context.Context, usernames []string) ([]int, error) {
	ids := make([]int, 0, len(usernames))
	for _, name := range usernames {
		var users []gitLabUser
		if _, err := g.api.do(ctx, http.MethodGet, "/users?username="+url.QueryEscape(strings.TrimPrefix(name, "@")), nil, &users); err != nil {
			return nil, err
		}
		if len(users) == 0 {
			return nil, fmt.Errorf("GitLab user %q not found", name)
		}
		ids = append(ids, users[0].ID)
	}
	return ids, nil
}

func (g *gitLabClient) UpdatePR(ctx context.Context, in UpdatePRInput) (PullRequestIdentity, error) {
	mr, err := g.readMR(ctx, in.Cwd, in.Target)
	if err != nil {
		return PullRequestIdentity{}, err
	}
	update := map[string]any{}
	if in.Title != nil || in.Ready != nil {
		title := mr.Title
		if in.Title != nil {
			title = *in.Title
		}
		draft := mr.Draft
		if in.Ready != nil {
			draft = !*in.Ready
		}
		bare := gitLabDraftPrefix.ReplaceAllString(title, "")
		update["title"] = map[bool]string{false: bare, true: "Draft: " + bare}[draft]
	}
	if in.Body != nil {
		update["description"] = *in.Body
	}
	if in.Base != nil && strings.TrimSpace(*in.Base) != "" {
		update["target_branch"] = strings.TrimSpace(*in.Base)
	}
	switch in.State {
	case "closed":
		update["state_event"] = "close"
	case "open":
		update["state_event"] = "reopen"
	}
	if len(in.AddLabels) > 0 {
		update["add_labels"] = strings.Join(in.AddLabels, ",")
	}
	if len(in.RemoveLabels) > 0 {
		update["remove_labels"] = strings.Join(in.RemoveLabels, ",")
	}
	if len(in.RequestReviewers) > 0 {
		ids, err := g.userIDs(ctx, in.RequestReviewers)
		if err != nil {
			return PullRequestIdentity{}, err
		}
		for _, r := range mr.Reviewers {
			ids = append(ids, r.ID)
		}
		slices.Sort(ids)
		update["reviewer_ids"] = slices.Compact(ids)
	}
	if len(update) == 0 {
		return g.identity(mr), nil
	}
	if _, err := g.api.do(ctx, http.MethodPut, g.mrPath(mr.IID), update, &mr); err != nil {
		return PullRequestIdentity{}, err
	}
	return g.identity(mr), nil
}

func (g *gitLabClient) RespondPR(ctx context.Context, cwd string, target PullRequestIdentity, reviewThreadID, body string, resolved *bool) (bool, *bool, error) {
	number, err := resolvePRNumber(ctx, cwd, "merge request", target.Number, g.openFromBranch)
	if err != nil {
		return false, nil, err
	}
	replied := false
	if body != "" {
		path := g.mrPath(number) + "/notes"
		if reviewThreadID != "" {
			path = g.mrPath(number) + "/discussions/" + url.PathEscape(reviewThreadID) + "/notes"
		}
		if _, err := g.api.do(ctx, http.MethodPost, path, map[string]string{"body": body}, nil); err != nil {
			return false, nil, err
		}
		replied = true
	}
	if reviewThreadID != "" && resolved != nil {
		path := fmt.Sprintf("%s/discussions/%s?resolved=%t", g.mrPath(number), url.PathEscape(reviewThreadID), *resolved)
		if _, err := g.api.do(ctx, http.MethodPut, path, nil, nil); err != nil {
			return replied, nil, err
		}
	}
	return replied, resolved, nil
}

func (g *gitLabClient) ReviewPR(ctx context.Context, in ReviewPRInput) (PullRequestIdentity, error) {
	mr, err := g.readMR(ctx, in.Cwd, in.Target)
	if err != nil {
		return PullRequestIdentity{}, err
	}
	if in.ExpectedHeadSHA != "" && mr.SHA != in.ExpectedHeadSHA {
		return PullRequestIdentity{}, fmt.Errorf("PR head moved from %s to %s", in.ExpectedHeadSHA, mr.SHA)
	}
	if slices.ContainsFunc(in.Comments, func(c ReviewLineComment) bool { return c.StartLine != 0 && c.StartLine != c.Line }) {
		return PullRequestIdentity{}, unsupported(KindGitLab, "multi-line review comments in xocode yet, comment on a single line")
	}
	if len(in.Comments) > 0 && mr.DiffRefs == nil {
		return PullRequestIdentity{}, fmt.Errorf("GitLab has not computed this merge request's diff yet, retry shortly")
	}
	for i, c := range in.Comments {
		oldPath := cmp.Or(strings.TrimSpace(c.OldPath), c.Path)
		position := map[string]any{
			"position_type": "text", "base_sha": mr.DiffRefs.BaseSHA, "start_sha": mr.DiffRefs.StartSHA, "head_sha": mr.DiffRefs.HeadSHA,
			"new_path": c.Path, "old_path": oldPath,
		}
		switch {
		case strings.EqualFold(c.Side, "left"):
			position["old_line"] = cmp.Or(c.OldLine, c.Line)
		case c.OldLine > 0:
			position["old_line"] = c.OldLine
			position["new_line"] = c.Line
		default:
			position["new_line"] = c.Line
		}
		if _, err := g.api.do(ctx, http.MethodPost, g.mrPath(mr.IID)+"/discussions", map[string]any{"body": c.Body, "position": position}, nil); err != nil {
			return PullRequestIdentity{}, reviewFailure(i, false, err)
		}
	}
	if in.Body != "" {
		if _, err := g.api.do(ctx, http.MethodPost, g.mrPath(mr.IID)+"/notes", map[string]string{"body": in.Body}, nil); err != nil {
			return PullRequestIdentity{}, reviewFailure(len(in.Comments), false, err)
		}
	}
	switch in.Verdict {
	case "approve":
		if _, err := g.api.do(ctx, http.MethodPost, g.mrPath(mr.IID)+"/approve", map[string]string{"sha": mr.SHA}, nil); err != nil {
			return PullRequestIdentity{}, reviewFailure(len(in.Comments), in.Body != "", err)
		}
	case "request_changes":
		var out struct {
			Data struct {
				MergeRequestRequestChanges struct {
					Errors []string `json:"errors"`
				} `json:"mergeRequestRequestChanges"`
			} `json:"data"`
			Errors []struct {
				Message string `json:"message"`
			} `json:"errors"`
		}
		gql := restAPI{http: g.api.http, base: g.repo.WebURL + "/api", kind: KindGitLab, authorize: g.api.authorize, trustedOrigin: g.api.trustedOrigin}
		if _, err := gql.do(ctx, http.MethodPost, "/graphql", map[string]any{
			"query":     `mutation($path: ID!, $iid: String!) { mergeRequestRequestChanges(input: {projectPath: $path, iid: $iid}) { errors } }`,
			"variables": map[string]string{"path": g.repo.Repository, "iid": strconv.Itoa(mr.IID)},
		}, &out); err != nil {
			return PullRequestIdentity{}, reviewFailure(len(in.Comments), in.Body != "", err)
		}
		if len(out.Errors) > 0 {
			return PullRequestIdentity{}, reviewFailure(len(in.Comments), in.Body != "", fmt.Errorf("request changes: %s", out.Errors[0].Message))
		}
		if errs := out.Data.MergeRequestRequestChanges.Errors; len(errs) > 0 {
			return PullRequestIdentity{}, reviewFailure(len(in.Comments), in.Body != "", fmt.Errorf("request changes: %s", strings.Join(errs, "; ")))
		}
	}
	return g.identity(mr), nil
}

func (g *gitLabClient) MergePR(ctx context.Context, in MergePRInput) (PullRequestIdentity, *domain.PullRequestState, error) {
	if in.Method == "rebase" {
		return PullRequestIdentity{}, nil, unsupported(KindGitLab, "choosing a rebase merge per merge request, the project's merge method decides")
	}
	params := map[string]any{}
	if in.Method != "" {
		params["squash"] = in.Method == "squash"
	}
	if in.ExpectedHeadSHA != "" {
		params["sha"] = in.ExpectedHeadSHA
	}
	if in.Auto {
		params["auto_merge"] = true
	}
	number, err := resolvePRNumber(ctx, in.Cwd, "merge request", in.Target.Number, g.openFromBranch)
	if err != nil {
		return PullRequestIdentity{}, nil, err
	}
	var mr gitLabMR
	if _, err := g.api.do(ctx, http.MethodPut, g.mrPath(number)+"/merge", params, &mr); err != nil {
		return PullRequestIdentity{}, nil, err
	}
	state := gitLabPRState(mr.State)
	return g.identity(mr), &state, nil
}

func (g *gitLabClient) failingJobs(ctx context.Context, cwd string, target PullRequestIdentity, check string) ([]gitLabJob, error) {
	mr, err := g.readMR(ctx, cwd, target)
	if err != nil {
		return nil, err
	}
	jobs, err := g.jobs(ctx, mr)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(jobs, func(s gitLabJob) bool {
		if check != "" {
			return !strings.EqualFold(s.Name, check)
		}
		return !checkFailed(gitLabCheck(s))
	}), nil
}

func (g *gitLabClient) CILogs(ctx context.Context, cwd string, target PullRequestIdentity, check string, tailLines int) ([]CheckLogEntry, error) {
	jobs, err := g.failingJobs(ctx, cwd, target, check)
	if err != nil {
		return nil, err
	}
	entries := make([]CheckLogEntry, 0, len(jobs))
	for _, job := range jobs {
		jobURL, detail := job.WebURL, job.Status
		if job.DownstreamPipeline != nil {
			detail = job.Status + ", the logs are in the downstream pipeline " + job.DownstreamPipeline.WebURL
		}
		entry := CheckLogEntry{Name: job.Name, URL: &jobURL, Detail: &detail}
		if job.DownstreamPipeline != nil {
			entries = append(entries, entry)
			continue
		}
		if raw, err := g.api.do(ctx, http.MethodGet, jobPath(job, "trace"), nil, nil); err == nil {
			log, truncated := tailLog(string(raw.body), tailLines)
			entry.Log, entry.Truncated = &log, truncated
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func (g *gitLabClient) CIRerun(ctx context.Context, cwd string, target PullRequestIdentity, check string) ([]RerunCheckEntry, error) {
	jobs, err := g.failingJobs(ctx, cwd, target, check)
	if err != nil {
		return nil, err
	}
	if len(jobs) == 0 {
		return nil, fmt.Errorf("no matching check found to rerun")
	}
	entries := make([]RerunCheckEntry, 0, len(jobs))
	for _, job := range jobs {
		if _, err := g.api.do(ctx, http.MethodPost, jobPath(job, "retry"), nil, nil); err != nil {
			msg := err.Error()
			entries = append(entries, RerunCheckEntry{Name: job.Name, Detail: &msg})
			continue
		}
		entries = append(entries, RerunCheckEntry{Name: job.Name, Rerun: true})
	}
	return entries, nil
}

func (g *gitLabClient) issueItem(issue gitLabIssue) IssueItem {
	assignees := make([]string, 0, len(issue.Assignees))
	for _, a := range issue.Assignees {
		assignees = append(assignees, a.Username)
	}
	return IssueItem{
		Host: g.repo.Host, Scope: g.repo.Repository, Key: strconv.Itoa(issue.IID), URL: issue.WebURL,
		Title: issue.Title, Body: issue.Description, State: string(gitLabPRState(issue.State)),
		States: []string{"open", "closed"}, Labels: issue.Labels, Assignees: assignees, UpdatedAt: issue.UpdatedAt,
	}
}

func (g *gitLabClient) issuePath(keyOrURL string) (string, error) {
	key := strings.TrimPrefix(strings.TrimSpace(keyOrURL), "#")
	if _, _, k, err := ParseIssueURL(keyOrURL); err == nil {
		key = k
	}
	if _, err := strconv.Atoi(key); err != nil {
		return "", fmt.Errorf("invalid GitLab issue %q", keyOrURL)
	}
	return g.project() + "/issues/" + key, nil
}

func (g *gitLabClient) ListIssues(ctx context.Context, _ string, state, query string, limit int) ([]IssueItem, error) {
	params := url.Values{
		"state":    {map[string]string{"": "opened", "open": "opened", "closed": "closed", "all": "all"}[state]},
		"per_page": {strconv.Itoa(limit)},
		"order_by": {"updated_at"},
	}
	if params.Get("state") == "" {
		return nil, fmt.Errorf("unsupported GitLab issue state %q (expected open, closed, or all)", state)
	}
	if q := strings.TrimSpace(query); q != "" {
		params.Set("search", q)
	}
	var issues []gitLabIssue
	if _, err := g.api.do(ctx, http.MethodGet, g.project()+"/issues?"+params.Encode(), nil, &issues); err != nil {
		return nil, err
	}
	out := make([]IssueItem, 0, len(issues))
	for _, issue := range issues {
		item := g.issueItem(issue)
		item.Body = ""
		out = append(out, item)
	}
	return out, nil
}

func (g *gitLabClient) ReadIssue(ctx context.Context, _ string, keyOrURL string) (IssueItem, error) {
	path, err := g.issuePath(keyOrURL)
	if err != nil {
		return IssueItem{}, err
	}
	var issue gitLabIssue
	if _, err := g.api.do(ctx, http.MethodGet, path, nil, &issue); err != nil {
		return IssueItem{}, err
	}
	item := g.issueItem(issue)
	item.SupportsInternalNotes = g.requireInternalNotes(ctx) == nil
	return item, nil
}

func (g *gitLabClient) CreateIssue(ctx context.Context, _ string, title, body string, labels, assignees []string) (IssueItem, error) {
	ids, err := g.userIDs(ctx, assignees)
	if err != nil {
		return IssueItem{}, err
	}
	var issue gitLabIssue
	if _, err := g.api.do(ctx, http.MethodPost, g.project()+"/issues", map[string]any{
		"title": title, "description": body, "labels": strings.Join(labels, ","), "assignee_ids": ids,
	}, &issue); err != nil {
		return IssueItem{}, err
	}
	return g.issueItem(issue), nil
}

func (g *gitLabClient) UpdateIssue(ctx context.Context, _ string, keyOrURL string, in UpdateIssueInput) (IssueItem, error) {
	if in.Empty() {
		return IssueItem{}, fmt.Errorf("specify an issue change")
	}
	path, err := g.issuePath(keyOrURL)
	if err != nil {
		return IssueItem{}, err
	}
	payload := map[string]any{}
	if in.Title != nil {
		payload["title"] = *in.Title
	}
	if in.Body != nil {
		payload["description"] = *in.Body
	}
	if in.Labels != nil {
		payload["labels"] = strings.Join(*in.Labels, ",")
	}
	if in.Assignees != nil {
		if len(*in.Assignees) == 0 {
			payload["assignee_ids"] = []int{}
		} else {
			ids, err := g.userIDs(ctx, *in.Assignees)
			if err != nil {
				return IssueItem{}, err
			}
			payload["assignee_ids"] = ids
		}
	}
	var issue gitLabIssue
	if _, err := g.api.do(ctx, http.MethodPut, path, payload, &issue); err != nil {
		return IssueItem{}, err
	}
	return g.issueItem(issue), nil
}

func (g *gitLabClient) CommentIssue(ctx context.Context, cwd, keyOrURL, body string, internal bool) (IssueItem, error) {
	path, err := g.issuePath(keyOrURL)
	if err != nil {
		return IssueItem{}, err
	}
	if internal {
		if err := g.requireInternalNotes(ctx); err != nil {
			return IssueItem{}, err
		}
	}
	if _, err := g.api.do(ctx, http.MethodPost, path+"/notes", map[string]any{"body": body, "internal": internal}, nil); err != nil {
		return IssueItem{}, err
	}
	return g.ReadIssue(ctx, cwd, keyOrURL)
}

func (g *gitLabClient) requireInternalNotes(ctx context.Context) error {
	type access struct {
		AccessLevel int `json:"access_level"`
	}
	var project struct {
		Permissions struct {
			ProjectAccess *access `json:"project_access"`
			GroupAccess   *access `json:"group_access"`
		} `json:"permissions"`
	}
	if _, err := g.api.do(ctx, http.MethodGet, g.project(), nil, &project); err != nil {
		return err
	}
	const planner = 15
	if !slices.ContainsFunc([]*access{project.Permissions.ProjectAccess, project.Permissions.GroupAccess}, func(a *access) bool { return a != nil && a.AccessLevel >= planner }) {
		return unsupported(KindGitLab, "internal notes for this login, which needs at least the Planner role or GitLab posts the note publicly")
	}
	return nil
}

func (g *gitLabClient) SetIssueState(ctx context.Context, _ string, keyOrURL, state string) (IssueItem, error) {
	event := map[string]string{"closed": "close", "close": "close", "open": "reopen", "reopen": "reopen"}[strings.ToLower(strings.TrimSpace(state))]
	if event == "" {
		return IssueItem{}, fmt.Errorf("unsupported GitLab issue state %q (expected open or closed)", state)
	}
	path, err := g.issuePath(keyOrURL)
	if err != nil {
		return IssueItem{}, err
	}
	var issue gitLabIssue
	if _, err := g.api.do(ctx, http.MethodPut, path, map[string]string{"state_event": event}, &issue); err != nil {
		return IssueItem{}, err
	}
	return g.issueItem(issue), nil
}
