package forge

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"golang.org/x/sync/errgroup"
)

const (
	azureAPIVersion      = "7.1"
	azurePreviewVersion  = "7.1-preview.1"
	azureCommentsVersion = "7.1-preview.4"
	azurePageSize        = 100
	azureBuildPolicy     = "0609b952-1397-4640-95ec-e00a01b2c241"
	azureStatusPolicy    = "cbdc66da-9728-4af8-aada-9a5a32e4a226"
	azureJSONPatch       = "application/json-patch+json"
)

type azureClient struct {
	api  restAPI
	repo Remote
	path []string
}

type azureIdentity struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
	UniqueName  string `json:"uniqueName"`
	IsContainer bool   `json:"isContainer"`
}

func (i azureIdentity) login() string {
	return cmp.Or(i.UniqueName, i.DisplayName)
}

type azureReviewer struct {
	azureIdentity
	Vote       int  `json:"vote"`
	IsRequired bool `json:"isRequired"`
}

type azurePR struct {
	PullRequestID         int             `json:"pullRequestId"`
	Title                 string          `json:"title"`
	Description           string          `json:"description"`
	Status                string          `json:"status"`
	IsDraft               bool            `json:"isDraft"`
	CreatedBy             azureIdentity   `json:"createdBy"`
	SourceRefName         string          `json:"sourceRefName"`
	TargetRefName         string          `json:"targetRefName"`
	MergeStatus           string          `json:"mergeStatus"`
	CreationDate          string          `json:"creationDate"`
	ClosedDate            string          `json:"closedDate"`
	AutoCompleteSetBy     *azureIdentity  `json:"autoCompleteSetBy"`
	Reviewers             []azureReviewer `json:"reviewers"`
	ForkSource            *struct{}       `json:"forkSource"`
	LastMergeSourceCommit struct {
		CommitID string `json:"commitId"`
	} `json:"lastMergeSourceCommit"`
	Repository struct {
		Project struct {
			ID string `json:"id"`
		} `json:"project"`
	} `json:"repository"`
}

type azureIteration struct {
	ID int `json:"id"`
}

type azureStatus struct {
	ID          int    `json:"id"`
	IterationID int    `json:"iterationId"`
	State       string `json:"state"`
	Description string `json:"description"`
	TargetURL   string `json:"targetUrl"`
	Context     struct {
		Name  string `json:"name"`
		Genre string `json:"genre"`
	} `json:"context"`
}

type azurePolicyEvaluation struct {
	EvaluationID string `json:"evaluationId"`
	Status       string `json:"status"`
	Context      struct {
		BuildID             int    `json:"buildId"`
		BuildDefinitionName string `json:"buildDefinitionName"`
		IsExpired           bool   `json:"isExpired"`
	} `json:"context"`
	Configuration struct {
		IsBlocking bool `json:"isBlocking"`
		IsEnabled  bool `json:"isEnabled"`
		IsDeleted  bool `json:"isDeleted"`
		Type       struct {
			ID          string `json:"id"`
			DisplayName string `json:"displayName"`
		} `json:"type"`
		Settings struct {
			DisplayName     string `json:"displayName"`
			StatusName      string `json:"statusName"`
			StatusGenre     string `json:"statusGenre"`
			ManualQueueOnly bool   `json:"manualQueueOnly"`
		} `json:"settings"`
	} `json:"configuration"`
}

type azureCheck struct {
	PullRequestCheck
	state        string
	buildID      int
	evaluationID string
	statusPolicy bool
}

type azurePosition struct {
	Line   int `json:"line"`
	Offset int `json:"offset"`
}

type azureThreadContext struct {
	FilePath       string         `json:"filePath"`
	RightFileStart *azurePosition `json:"rightFileStart,omitempty"`
	RightFileEnd   *azurePosition `json:"rightFileEnd,omitempty"`
	LeftFileStart  *azurePosition `json:"leftFileStart,omitempty"`
	LeftFileEnd    *azurePosition `json:"leftFileEnd,omitempty"`
}

type azureComment struct {
	ID              int           `json:"id"`
	ParentCommentID int           `json:"parentCommentId"`
	Author          azureIdentity `json:"author"`
	Content         string        `json:"content"`
	PublishedDate   string        `json:"publishedDate"`
	CommentType     string        `json:"commentType"`
	IsDeleted       bool          `json:"isDeleted"`
}

type azureThread struct {
	ID            int                 `json:"id"`
	Status        string              `json:"status"`
	IsDeleted     bool                `json:"isDeleted"`
	ThreadContext *azureThreadContext `json:"threadContext"`
	Comments      []azureComment      `json:"comments"`
}

func newAzureClient(httpClient *http.Client, repo Remote, cred Credential) *azureClient {
	return &azureClient{
		api: restAPI{
			http: httpClient,
			base: repo.WebURL,
			kind: KindAzureDevOps,
			authorize: func(r *http.Request) {
				if cred.Secret != "" {
					r.SetBasicAuth("", cred.Secret)
				}
			},
		},
		repo: repo,
		path: azureSegments(repo.Repository),
	}
}

func azureUnescape(segment string) string {
	decoded, err := url.PathUnescape(segment)
	if err != nil {
		return segment
	}
	return decoded
}

func azureSegments(path string) []string {
	parts := strings.FieldsFunc(path, func(r rune) bool { return r == '/' })
	segments := make([]string, len(parts))
	for i, part := range parts {
		segments[i] = azureUnescape(part)
	}
	return segments
}

func azureJoin(segments []string) string {
	var b strings.Builder
	for _, s := range segments {
		b.WriteString("/" + url.PathEscape(s))
	}
	return b.String()
}

func azureURL(path, version string, params url.Values) string {
	query := url.Values{"api-version": {version}}
	maps.Copy(query, params)
	return path + "?" + query.Encode()
}

func azureVersioned(path string) string {
	return azureURL(path, azureAPIVersion, nil)
}

func azureList[T any](ctx context.Context, api restAPI, path string) ([]T, error) {
	var page struct {
		Value []T `json:"value"`
	}
	_, err := api.do(ctx, http.MethodGet, path, nil, &page)
	return page.Value, err
}

func azurePaged[T any](ctx context.Context, api restAPI, path, version string, params url.Values) ([]T, error) {
	var all []T
	for skip := 0; ; skip += azurePageSize {
		query := maps.Clone(params)
		query.Set("$top", strconv.Itoa(azurePageSize))
		query.Set("$skip", strconv.Itoa(skip))
		batch, err := azureList[T](ctx, api, azureURL(path, version, query))
		if err != nil {
			return nil, err
		}
		all = append(all, batch...)
		if len(batch) < azurePageSize {
			return all, nil
		}
	}
}

func azureOptional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func azureTime(raw string) *time.Time {
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil || parsed.IsZero() {
		return nil
	}
	return &parsed
}

func (c *azureClient) projectSegments() []string {
	return c.path[:max(len(c.path)-1, 0)]
}

func (c *azureClient) project() string {
	return azureJoin(c.projectSegments())
}

func (c *azureClient) collection() string {
	return azureJoin(c.path[:max(len(c.path)-2, 0)])
}

func (c *azureClient) repoName() string {
	return c.path[len(c.path)-1]
}

func (c *azureClient) repoPath() string {
	return c.project() + "/_apis/git/repositories/" + url.PathEscape(c.repoName())
}

func (c *azureClient) prPath(number int) string {
	return fmt.Sprintf("%s/pullrequests/%d", c.repoPath(), number)
}

func (c *azureClient) prResource(number int, resource string) string {
	return fmt.Sprintf("%s/pullRequests/%d/%s", c.repoPath(), number, resource)
}

func (c *azureClient) identity(number int) PullRequestIdentity {
	return PullRequestIdentity{
		Host: c.repo.Host, Repository: c.repo.Repository, Number: number,
		URL: fmt.Sprintf("%s%s/_git/%s/pullrequest/%d", c.repo.WebURL, c.project(), url.PathEscape(c.repoName()), number),
	}
}

func (c *azureClient) Available(context.Context, string) bool { return true }

func azurePRState(status string) domain.PullRequestState {
	switch status {
	case "completed":
		return domain.PullRequestStateMerged
	case "abandoned":
		return domain.PullRequestStateClosed
	default:
		return domain.PullRequestStateOpen
	}
}

func azureMergeability(mergeStatus string) string {
	switch mergeStatus {
	case "succeeded":
		return "mergeable"
	case "conflicts":
		return "conflicting"
	case "rejectedByPolicy", "failure":
		return "blocked"
	default:
		return "unknown"
	}
}

func azureBranch(ref string) string {
	return strings.TrimPrefix(ref, "refs/heads/")
}

func azureReview(reviewers []azureReviewer) (string, int) {
	voted := slices.DeleteFunc(slices.Clone(reviewers), func(r azureReviewer) bool { return r.Vote == 0 })
	people := len(slices.DeleteFunc(slices.Clone(voted), func(r azureReviewer) bool { return r.IsContainer }))
	switch {
	case slices.ContainsFunc(voted, func(r azureReviewer) bool { return r.Vote < 0 }):
		return "CHANGES_REQUESTED", people
	case len(voted) > 0 && !slices.ContainsFunc(reviewers, func(r azureReviewer) bool { return r.IsRequired && r.Vote <= 0 }):
		return "APPROVED", people
	default:
		return "", people
	}
}

func (c *azureClient) openFromBranch(ctx context.Context, branch string) ([]int, error) {
	prs, err := azurePaged[azurePR](ctx, c.api, c.repoPath()+"/pullrequests", azureAPIVersion, url.Values{
		"searchCriteria.status": {"active"}, "searchCriteria.sourceRefName": {"refs/heads/" + branch},
	})
	if err != nil {
		return nil, err
	}
	own := []int{}
	for _, pr := range prs {
		if pr.ForkSource == nil {
			own = append(own, pr.PullRequestID)
		}
	}
	return own, nil
}

func (c *azureClient) ReadPRs(ctx context.Context, cwd string, batch PullRequestBatch) ([]PullRequestReadResult, error) {
	return readPRBatch(ctx, cwd, batch, c)
}

func (c *azureClient) readPR(ctx context.Context, cwd string, target PullRequestIdentity) (azurePR, error) {
	number, err := resolvePRNumber(ctx, cwd, "pull request", target.Number, c.openFromBranch)
	if err != nil {
		return azurePR{}, err
	}
	return getJSON[azurePR](ctx, c.api, azureVersioned(c.prPath(number)))
}

func azureStatusName(genre, name string) string {
	if genre == "" {
		return name
	}
	return genre + "/" + name
}

func azureCompleted(name, link, conclusion string) PullRequestCheck {
	return PullRequestCheck{Name: name, URL: link, Status: "completed", Conclusion: conclusion}
}

func (s azureStatus) check() azureCheck {
	name := azureStatusName(s.Context.Genre, s.Context.Name)
	detail := strings.TrimSpace(s.State + " " + s.Description)
	switch s.State {
	case "succeeded":
		return azureCheck{PullRequestCheck: azureCompleted(name, s.TargetURL, "success"), state: detail}
	case "failed", "error":
		return azureCheck{PullRequestCheck: azureCompleted(name, s.TargetURL, "failure"), state: detail}
	case "notApplicable":
		return azureCheck{PullRequestCheck: azureCompleted(name, s.TargetURL, "skipped"), state: detail}
	default:
		return azureCheck{PullRequestCheck: PullRequestCheck{Name: name, URL: s.TargetURL, Status: "pending"}, state: detail}
	}
}

func azurePolicyProgress(e azurePolicyEvaluation, name, link string) PullRequestCheck {
	switch e.Status {
	case "approved":
		return azureCompleted(name, link, "success")
	case "rejected", "broken":
		return azureCompleted(name, link, "failure")
	case "notApplicable":
		return azureCompleted(name, link, "skipped")
	}
	waitsForNobody := e.Status == "queued" && !e.Configuration.IsBlocking && (e.Context.IsExpired || e.Configuration.Settings.ManualQueueOnly)
	if waitsForNobody {
		return azureCompleted(name, link, "skipped")
	}
	return PullRequestCheck{Name: name, URL: link, Status: "pending"}
}

func (c *azureClient) buildURL(buildID int) string {
	if buildID == 0 {
		return ""
	}
	return fmt.Sprintf("%s%s/_build/results?buildId=%d", c.repo.WebURL, c.project(), buildID)
}

func (c *azureClient) policyCheck(e azurePolicyEvaluation, draft bool, posted map[string]azureStatus) (azureCheck, bool) {
	config := e.Configuration
	if !config.IsEnabled || config.IsDeleted {
		return azureCheck{}, false
	}
	switch strings.ToLower(config.Type.ID) {
	case azureBuildPolicy:
		if draft && e.Status == "queued" && e.Context.BuildID == 0 {
			return azureCheck{}, false
		}
		name := cmp.Or(config.Settings.DisplayName, e.Context.BuildDefinitionName, config.Type.DisplayName)
		return azureCheck{
			PullRequestCheck: azurePolicyProgress(e, name, c.buildURL(e.Context.BuildID)),
			state:            e.Status, buildID: e.Context.BuildID, evaluationID: e.EvaluationID,
		}, true
	case azureStatusPolicy:
		name := azureStatusName(config.Settings.StatusGenre, config.Settings.StatusName)
		return azureCheck{PullRequestCheck: azurePolicyProgress(e, name, posted[name].TargetURL), state: e.Status, statusPolicy: true}, true
	default:
		return azureCheck{}, false
	}
}

func (c *azureClient) checks(ctx context.Context, pr azurePR) ([]azureCheck, error) {
	var (
		statuses    []azureStatus
		iterations  []azureIteration
		evaluations []azurePolicyEvaluation
	)
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		var err error
		statuses, err = azureList[azureStatus](gctx, c.api, azureVersioned(c.prResource(pr.PullRequestID, "statuses")))
		return err
	})
	g.Go(func() error {
		var err error
		iterations, err = azureList[azureIteration](gctx, c.api, azureVersioned(c.prResource(pr.PullRequestID, "iterations")))
		return err
	})
	g.Go(func() error {
		var err error
		evaluations, err = azurePaged[azurePolicyEvaluation](gctx, c.api, c.project()+"/_apis/policy/evaluations", azurePreviewVersion, url.Values{
			"artifactId": {fmt.Sprintf("vstfs:///CodeReview/CodeReviewId/%s/%d", pr.Repository.Project.ID, pr.PullRequestID)},
		})
		return err
	})
	if err := g.Wait(); err != nil {
		return nil, err
	}
	current := 0
	for _, it := range iterations {
		current = max(current, it.ID)
	}
	latest := map[string]azureStatus{}
	for _, s := range statuses {
		name := azureStatusName(s.Context.Genre, s.Context.Name)
		if s.IterationID != 0 && s.IterationID != current {
			continue
		}
		if prev, seen := latest[name]; !seen || s.ID > prev.ID {
			latest[name] = s
		}
	}
	policies := make([]azureCheck, 0, len(evaluations))
	for _, e := range evaluations {
		if check, ok := c.policyCheck(e, pr.IsDraft, latest); ok {
			policies = append(policies, check)
		}
	}
	checks := make([]azureCheck, 0, len(latest)+len(policies))
	for _, name := range slices.Sorted(maps.Keys(latest)) {
		if !slices.ContainsFunc(policies, func(p azureCheck) bool { return p.statusPolicy && p.Name == name }) {
			checks = append(checks, latest[name].check())
		}
	}
	return append(checks, policies...), nil
}

func (c *azureClient) ReadPR(ctx context.Context, cwd string, target PullRequestIdentity, include []string) (PullRequestReadResult, error) {
	if slices.Contains(include, "diff") {
		return PullRequestReadResult{}, unsupported(KindAzureDevOps, "reading a pull request's diff, its API returns no patch text, run git diff in the checkout instead")
	}
	pr, err := c.readPR(ctx, cwd, target)
	if err != nil {
		return PullRequestReadResult{}, err
	}
	var (
		checks  []azureCheck
		threads []azureThread
	)
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		var err error
		checks, err = c.checks(gctx, pr)
		return err
	})
	g.Go(func() error {
		var err error
		threads, err = azureList[azureThread](gctx, c.api, azureVersioned(c.prResource(pr.PullRequestID, "threads")))
		return err
	})
	if err := g.Wait(); err != nil {
		return PullRequestReadResult{}, err
	}
	state := azurePRState(pr.Status)
	closedAt := azureTime(pr.ClosedDate)
	decision, reviews := azureReview(pr.Reviewers)
	res := PullRequestReadResult{
		PullRequestIdentity: c.identity(pr.PullRequestID),
		Title:               pr.Title,
		State:               state,
		IsDraft:             pr.IsDraft,
		Author:              pr.CreatedBy.login(),
		HeadBranch:          azureBranch(pr.SourceRefName),
		BaseBranch:          azureBranch(pr.TargetRefName),
		HeadSHA:             pr.LastMergeSourceCommit.CommitID,
		IsCrossRepository:   pr.ForkSource != nil,
		Mergeability:        azureMergeability(pr.MergeStatus),
		AutoMergeEnabled:    new(pr.AutoCompleteSetBy != nil),
		ReviewCount:         reviews,
		ReviewDecision:      decision,
	}
	if state == domain.PullRequestStateClosed {
		res.ClosedAt = closedAt
	}
	if state == domain.PullRequestStateMerged {
		res.MergedAt = closedAt
	}
	for _, check := range checks {
		res.CheckRuns = append(res.CheckRuns, check.PullRequestCheck)
	}
	res.ChecksPassed, res.ChecksPending, res.ChecksFailed = checkTotals(res.CheckRuns)
	applyAzureThreads(&res, threads, slices.Contains(include, "comments"), slices.Contains(include, "threads"))
	if slices.Contains(include, "body") {
		res.Body = pr.Description
	}
	return res, nil
}

func azureReadComment(threadID int, cm azureComment, kind, path string) PullRequestReadComment {
	return PullRequestReadComment{
		ID: fmt.Sprintf("%d:%d", threadID, cm.ID), Author: cm.Author.login(), Body: cm.Content,
		CreatedAt: cm.PublishedDate, Kind: kind, Path: path,
	}
}

func (t azureThread) location() (string, *int) {
	if t.ThreadContext == nil {
		return "", nil
	}
	tc := t.ThreadContext
	path := strings.TrimPrefix(tc.FilePath, "/")
	end := cmp.Or(tc.RightFileEnd, tc.RightFileStart, tc.LeftFileEnd, tc.LeftFileStart)
	if end == nil {
		return path, nil
	}
	return path, &end.Line
}

func applyAzureThreads(res *PullRequestReadResult, threads []azureThread, withComments, withThreads bool) {
	for _, t := range threads {
		comments := slices.DeleteFunc(slices.Clone(t.Comments), func(cm azureComment) bool { return cm.IsDeleted || cm.CommentType == "system" })
		if t.IsDeleted || len(comments) == 0 {
			continue
		}
		res.CommentCount += len(comments)
		if withComments && t.ThreadContext == nil {
			for _, cm := range comments {
				res.Comments = append(res.Comments, azureReadComment(t.ID, cm, "issue_comment", ""))
			}
		}
		if t.Status == "" || t.Status == "unknown" {
			continue
		}
		resolved := t.Status != "active" && t.Status != "pending"
		if !resolved {
			res.UnresolvedThreads++
		}
		if !withThreads {
			continue
		}
		path, line := t.location()
		threadComments := make([]PullRequestReadComment, 0, len(comments))
		for _, cm := range comments {
			threadComments = append(threadComments, azureReadComment(t.ID, cm, "review_comment", path))
		}
		res.ReviewThreads = append(res.ReviewThreads, PullRequestReviewThread{
			ID: strconv.Itoa(t.ID), Path: path, Line: line, IsResolved: resolved, Comments: threadComments,
		})
	}
}

func (c *azureClient) ListPRs(ctx context.Context, _ string, state, query string, limit int) ([]PullRequestSummary, error) {
	if strings.TrimSpace(query) != "" {
		return nil, unsupported(KindAzureDevOps, "searching pull requests by text, its pull request list has no text filter")
	}
	status := map[string]string{"": "active", "open": "active", "closed": "abandoned", "merged": "completed", "all": "all"}[state]
	if status == "" {
		return nil, fmt.Errorf("unsupported state %q (expected open, closed, merged, or all)", state)
	}
	prs, err := azureList[azurePR](ctx, c.api, azureURL(c.repoPath()+"/pullrequests", azureAPIVersion, url.Values{
		"searchCriteria.status": {status}, "$top": {strconv.Itoa(limit)},
	}))
	if err != nil {
		return nil, err
	}
	out := make([]PullRequestSummary, 0, len(prs))
	for _, pr := range prs {
		decision, _ := azureReview(pr.Reviewers)
		out = append(out, PullRequestSummary{
			Number: pr.PullRequestID, Title: pr.Title, URL: c.identity(pr.PullRequestID).URL, Author: pr.CreatedBy.login(),
			HeadBranch: azureBranch(pr.SourceRefName), BaseBranch: azureBranch(pr.TargetRefName), State: azurePRState(pr.Status),
			IsDraft: pr.IsDraft, IsCrossRepository: pr.ForkSource != nil, ReviewDecision: decision, UpdatedAt: cmp.Or(pr.ClosedDate, pr.CreationDate),
		})
	}
	return out, nil
}

func (c *azureClient) CreatePR(ctx context.Context, in CreatePRInput) (CreatePRResult, bool, error) {
	head, err := headBranch(ctx, in.Cwd, in.Head)
	if err != nil {
		return CreatePRResult{}, false, err
	}
	if err := pushBranch(ctx, in.Cwd, head); err != nil {
		return CreatePRResult{}, false, err
	}
	base, err := c.baseBranch(ctx, in.Base)
	if err != nil {
		return CreatePRResult{}, false, err
	}
	var pr azurePR
	if _, err := c.api.do(ctx, http.MethodPost, azureVersioned(c.repoPath()+"/pullrequests"), map[string]any{
		"sourceRefName": "refs/heads/" + head, "targetRefName": "refs/heads/" + base,
		"title": in.Title, "description": in.Body, "isDraft": in.Draft,
	}, &pr); err != nil {
		return CreatePRResult{}, false, err
	}
	res := CreatePRResult{PullRequestIdentity: c.identity(pr.PullRequestID), HeadBranch: head}
	if err := c.addLabels(ctx, pr.PullRequestID, in.Labels); err != nil {
		return res, true, err
	}
	return res, true, nil
}

func (c *azureClient) baseBranch(ctx context.Context, base string) (string, error) {
	if b := strings.TrimSpace(base); b != "" {
		return azureBranch(b), nil
	}
	var repo struct {
		DefaultBranch string `json:"defaultBranch"`
	}
	if _, err := c.api.do(ctx, http.MethodGet, azureVersioned(c.repoPath()), nil, &repo); err != nil {
		return "", err
	}
	if repo.DefaultBranch == "" {
		return "", errors.New("the repository has no default branch yet, pass base")
	}
	return azureBranch(repo.DefaultBranch), nil
}

func (c *azureClient) addLabels(ctx context.Context, number int, labels []string) error {
	for _, label := range labels {
		if _, err := c.api.do(ctx, http.MethodPost, azureVersioned(c.prResource(number, "labels")), map[string]string{"name": label}, nil); err != nil {
			return err
		}
	}
	return nil
}

func (c *azureClient) identityBase() string {
	host := strings.ToLower(c.repo.Host)
	switch {
	case host == "dev.azure.com":
		return "https://vssps.dev.azure.com" + c.collection()
	case strings.HasSuffix(host, ".visualstudio.com"):
		return "https://vssps.dev.azure.com/" + url.PathEscape(strings.TrimSuffix(host, ".visualstudio.com"))
	default:
		return c.repo.WebURL + c.collection()
	}
}

func (c *azureClient) reviewerIDs(ctx context.Context, pr azurePR, names []string) ([]string, error) {
	ids := make([]string, 0, len(names))
	for _, name := range names {
		identities := restAPI{http: c.api.http, base: c.identityBase(), authorize: c.api.authorize, kind: KindAzureDevOps, trustedOrigin: c.api.trustedOrigin}
		found, err := azureList[azureIdentity](ctx, identities, azureURL("/_apis/identities", azureAPIVersion, url.Values{
			"searchFilter": {"General"}, "filterValue": {strings.TrimPrefix(name, "@")}, "queryMembership": {"None"},
		}))
		if err != nil {
			return nil, err
		}
		if len(found) != 1 {
			return nil, fmt.Errorf("found %d Azure DevOps identities for reviewer %q. Pass their email", len(found), name)
		}
		already := slices.ContainsFunc(pr.Reviewers, func(r azureReviewer) bool { return strings.EqualFold(r.ID, found[0].ID) })
		if !already && !slices.Contains(ids, found[0].ID) {
			ids = append(ids, found[0].ID)
		}
	}
	return ids, nil
}

func (c *azureClient) setVote(ctx context.Context, number int, reviewerID string, vote int) error {
	_, err := c.api.do(ctx, http.MethodPut, azureVersioned(c.prResource(number, "reviewers/"+url.PathEscape(reviewerID))), map[string]any{"id": reviewerID, "vote": vote}, nil)
	return err
}

func (c *azureClient) UpdatePR(ctx context.Context, in UpdatePRInput) (PullRequestIdentity, error) {
	pr, err := c.readPR(ctx, in.Cwd, in.Target)
	if err != nil {
		return PullRequestIdentity{}, err
	}
	reviewers, err := c.reviewerIDs(ctx, pr, in.RequestReviewers)
	if err != nil {
		return PullRequestIdentity{}, err
	}
	id := c.identity(pr.PullRequestID)
	update := map[string]any{}
	if in.Title != nil {
		update["title"] = *in.Title
	}
	if in.Body != nil {
		update["description"] = *in.Body
	}
	if in.Base != nil && strings.TrimSpace(*in.Base) != "" {
		base := strings.TrimPrefix(strings.TrimSpace(*in.Base), "refs/heads/")
		update["targetRefName"] = "refs/heads/" + base
	}
	if in.Ready != nil {
		update["isDraft"] = !*in.Ready
	}
	switch in.State {
	case "closed":
		update["status"] = "abandoned"
	case "open":
		update["status"] = "active"
	}
	if len(update) > 0 {
		if _, err := c.api.do(ctx, http.MethodPatch, azureVersioned(c.prPath(pr.PullRequestID)), update, nil); err != nil {
			return PullRequestIdentity{}, err
		}
	}
	if err := c.addLabels(ctx, pr.PullRequestID, in.AddLabels); err != nil {
		return id, err
	}
	for _, label := range in.RemoveLabels {
		if _, err := c.api.do(ctx, http.MethodDelete, azureVersioned(c.prResource(pr.PullRequestID, "labels/"+url.PathEscape(label))), nil, nil); err != nil {
			return id, err
		}
	}
	for _, reviewer := range reviewers {
		if err := c.setVote(ctx, pr.PullRequestID, reviewer, 0); err != nil {
			return id, err
		}
	}
	return id, nil
}

func (c *azureClient) postThread(ctx context.Context, number int, body string, status string, at *azureThreadContext) error {
	thread := map[string]any{"comments": []map[string]any{{"parentCommentId": 0, "content": body, "commentType": "text"}}}
	if status != "" {
		thread["status"] = status
	}
	if at != nil {
		thread["threadContext"] = at
	}
	_, err := c.api.do(ctx, http.MethodPost, azureVersioned(c.prResource(number, "threads")), thread, nil)
	return err
}

func (c *azureClient) RespondPR(ctx context.Context, cwd string, target PullRequestIdentity, reviewThreadID, body string, resolved *bool) (bool, *bool, error) {
	number, err := resolvePRNumber(ctx, cwd, "pull request", target.Number, c.openFromBranch)
	if err != nil {
		return false, nil, err
	}
	if reviewThreadID == "" {
		if body == "" {
			return false, nil, nil
		}
		return true, nil, c.postThread(ctx, number, body, "", nil)
	}
	threadID, err := strconv.Atoi(reviewThreadID)
	if err != nil {
		return false, nil, fmt.Errorf("invalid Azure DevOps thread %q", reviewThreadID)
	}
	threadPath := c.prResource(number, "threads/"+strconv.Itoa(threadID))
	if body != "" {
		var thread azureThread
		if _, err := c.api.do(ctx, http.MethodGet, azureVersioned(threadPath), nil, &thread); err != nil {
			return false, nil, err
		}
		if len(thread.Comments) == 0 {
			return false, nil, fmt.Errorf("thread %d has no comment to reply to", threadID)
		}
		if _, err := c.api.do(ctx, http.MethodPost, azureVersioned(threadPath+"/comments"), map[string]any{
			"content": body, "parentCommentId": thread.Comments[0].ID, "commentType": "text",
		}, nil); err != nil {
			return false, nil, err
		}
	}
	if resolved == nil {
		return body != "", nil, nil
	}
	status := map[bool]string{true: "fixed", false: "active"}[*resolved]
	if _, err := c.api.do(ctx, http.MethodPatch, azureVersioned(threadPath), map[string]string{"status": status}, nil); err != nil {
		return body != "", nil, err
	}
	return body != "", resolved, nil
}

func (c *azureClient) currentUserID(ctx context.Context) (string, error) {
	var data struct {
		AuthenticatedUser struct {
			ID string `json:"id"`
		} `json:"authenticatedUser"`
	}
	if _, err := c.api.do(ctx, http.MethodGet, azureURL(c.collection()+"/_apis/connectionData", azurePreviewVersion, nil), nil, &data); err != nil {
		return "", err
	}
	if data.AuthenticatedUser.ID == "" {
		return "", errors.New("could not identify the signed-in Azure DevOps user")
	}
	return data.AuthenticatedUser.ID, nil
}

func azureLineContext(comment ReviewLineComment) *azureThreadContext {
	start := &azurePosition{Line: cmp.Or(comment.StartLine, comment.Line), Offset: 1}
	end := &azurePosition{Line: comment.Line, Offset: 1}
	path := "/" + strings.TrimPrefix(comment.Path, "/")
	if strings.EqualFold(comment.Side, "left") {
		return &azureThreadContext{FilePath: path, LeftFileStart: start, LeftFileEnd: end}
	}
	return &azureThreadContext{FilePath: path, RightFileStart: start, RightFileEnd: end}
}

func (c *azureClient) voter(ctx context.Context, verdict string) (string, int, error) {
	vote, votes := map[string]int{"approve": 10, "request_changes": -5}[verdict]
	if !votes {
		return "", 0, nil
	}
	me, err := c.currentUserID(ctx)
	return me, vote, err
}

func (c *azureClient) ReviewPR(ctx context.Context, in ReviewPRInput) (PullRequestIdentity, error) {
	pr, err := c.readPR(ctx, in.Cwd, in.Target)
	if err != nil {
		return PullRequestIdentity{}, err
	}
	if head := pr.LastMergeSourceCommit.CommitID; in.ExpectedHeadSHA != "" && head != in.ExpectedHeadSHA {
		return PullRequestIdentity{}, fmt.Errorf("PR head moved from %s to %s", in.ExpectedHeadSHA, head)
	}
	reviewer, vote, err := c.voter(ctx, in.Verdict)
	if err != nil {
		return PullRequestIdentity{}, err
	}
	for i, comment := range in.Comments {
		if err := c.postThread(ctx, pr.PullRequestID, comment.Body, "active", azureLineContext(comment)); err != nil {
			return PullRequestIdentity{}, reviewFailure(i, false, err)
		}
	}
	if in.Body != "" {
		if err := c.postThread(ctx, pr.PullRequestID, in.Body, "", nil); err != nil {
			return PullRequestIdentity{}, reviewFailure(len(in.Comments), false, err)
		}
	}
	if reviewer != "" {
		if err := c.setVote(ctx, pr.PullRequestID, reviewer, vote); err != nil {
			return PullRequestIdentity{}, reviewFailure(len(in.Comments), in.Body != "", err)
		}
	}
	return c.identity(pr.PullRequestID), nil
}

func (c *azureClient) MergePR(ctx context.Context, in MergePRInput) (PullRequestIdentity, *domain.PullRequestState, error) {
	strategy, known := map[string]string{"": "", "merge": "noFastForward", "squash": "squash", "rebase": "rebase"}[in.Method]
	if !known {
		return PullRequestIdentity{}, nil, fmt.Errorf("unsupported merge method %q (expected merge, squash, or rebase)", in.Method)
	}
	pr, err := c.readPR(ctx, in.Cwd, in.Target)
	if err != nil {
		return PullRequestIdentity{}, nil, err
	}
	head := pr.LastMergeSourceCommit.CommitID
	if in.ExpectedHeadSHA != "" && head != in.ExpectedHeadSHA {
		return PullRequestIdentity{}, nil, fmt.Errorf("PR head moved from %s to %s", in.ExpectedHeadSHA, head)
	}
	update := map[string]any{}
	if strategy != "" {
		update["completionOptions"] = map[string]string{"mergeStrategy": strategy}
	}
	if in.Auto {
		me, err := c.currentUserID(ctx)
		if err != nil {
			return PullRequestIdentity{}, nil, err
		}
		update["autoCompleteSetBy"] = map[string]string{"id": me}
	} else {
		update["status"] = "completed"
		update["lastMergeSourceCommit"] = map[string]string{"commitId": cmp.Or(in.ExpectedHeadSHA, head)}
	}
	var merged azurePR
	if _, err := c.api.do(ctx, http.MethodPatch, azureVersioned(c.prPath(pr.PullRequestID)), update, &merged); err != nil {
		return PullRequestIdentity{}, nil, err
	}
	state := azurePRState(merged.Status)
	return c.identity(pr.PullRequestID), &state, nil
}

func (c *azureClient) matchingChecks(ctx context.Context, cwd string, target PullRequestIdentity, check string) ([]azureCheck, error) {
	pr, err := c.readPR(ctx, cwd, target)
	if err != nil {
		return nil, err
	}
	checks, err := c.checks(ctx, pr)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(checks, func(ch azureCheck) bool {
		if check != "" {
			return !strings.EqualFold(ch.Name, check)
		}
		return !checkFailed(ch.PullRequestCheck)
	}), nil
}

func (c *azureClient) buildLog(ctx context.Context, buildID, tailLines int) (string, bool, error) {
	build := fmt.Sprintf("%s/_apis/build/builds/%d", c.project(), buildID)
	var timeline struct {
		Records []struct {
			Type   string `json:"type"`
			Result string `json:"result"`
			Log    *struct {
				ID int `json:"id"`
			} `json:"log"`
		} `json:"records"`
	}
	if _, err := c.api.do(ctx, http.MethodGet, azureVersioned(build+"/timeline"), nil, &timeline); err != nil {
		return "", false, err
	}
	var lines []string
	for _, record := range timeline.Records {
		if record.Type != "Task" || record.Result != "failed" || record.Log == nil {
			continue
		}
		logged, err := azureList[string](ctx, c.api, azureVersioned(fmt.Sprintf("%s/logs/%d", build, record.Log.ID)))
		if err != nil {
			return "", false, err
		}
		lines = append(lines, logged...)
	}
	if len(lines) == 0 {
		return "", false, errors.New("no failed task logged any output")
	}
	log, truncated := tailLog(strings.Join(lines, "\n"), tailLines)
	return log, truncated, nil
}

func (c *azureClient) CILogs(ctx context.Context, cwd string, target PullRequestIdentity, check string, tailLines int) ([]CheckLogEntry, error) {
	checks, err := c.matchingChecks(ctx, cwd, target, check)
	if err != nil {
		return nil, err
	}
	entries := make([]CheckLogEntry, 0, len(checks))
	for _, ch := range checks {
		detail := ch.state
		entry := CheckLogEntry{Name: ch.Name, URL: azureOptional(ch.URL), Detail: &detail}
		if ch.buildID != 0 {
			if log, truncated, err := c.buildLog(ctx, ch.buildID, tailLines); err == nil {
				entry.Log, entry.Truncated = &log, truncated
			}
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func (c *azureClient) CIRerun(ctx context.Context, cwd string, target PullRequestIdentity, check string) ([]RerunCheckEntry, error) {
	checks, err := c.matchingChecks(ctx, cwd, target, check)
	if err != nil {
		return nil, err
	}
	if len(checks) == 0 {
		return nil, fmt.Errorf("no matching check found to rerun")
	}
	entries := make([]RerunCheckEntry, 0, len(checks))
	for _, ch := range checks {
		if ch.evaluationID == "" {
			detail := "Azure DevOps only requeues build policies, this check is a status another service posts"
			entries = append(entries, RerunCheckEntry{Name: ch.Name, Detail: &detail})
			continue
		}
		path := azureURL(c.project()+"/_apis/policy/evaluations/"+url.PathEscape(ch.evaluationID), azurePreviewVersion, nil)
		if _, err := c.api.do(ctx, http.MethodPatch, path, nil, nil); err != nil {
			msg := err.Error()
			entries = append(entries, RerunCheckEntry{Name: ch.Name, Detail: &msg})
			continue
		}
		entries = append(entries, RerunCheckEntry{Name: ch.Name, Rerun: true})
	}
	return entries, nil
}
