package forge

import (
	"cmp"
	"context"
	"fmt"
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
	bitbucketHost     = "bitbucket.org"
	bitbucketAPI      = "https://api.bitbucket.org/2.0"
	bitbucketPageSize = "50"
)

var errBitbucketIssues = unsupported(KindBitbucket, "issues, its issue tracker API was removed")

type bitbucketClient struct {
	api  restAPI
	repo Remote
}

type bitbucketAccount struct {
	UUID        string `json:"uuid"`
	AccountID   string `json:"account_id"`
	Nickname    string `json:"nickname"`
	DisplayName string `json:"display_name"`
}

func (a bitbucketAccount) login() string {
	return cmp.Or(a.Nickname, a.DisplayName)
}

type bitbucketEndpoint struct {
	Branch struct {
		Name                 string `json:"name"`
		DefaultMergeStrategy string `json:"default_merge_strategy"`
	} `json:"branch"`
	Commit struct {
		Hash string `json:"hash"`
	} `json:"commit"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

type bitbucketParticipant struct {
	State    string `json:"state"`
	Approved bool   `json:"approved"`
}

func (p bitbucketParticipant) verdict() string {
	if p.State == "" && p.Approved {
		return "approved"
	}
	return p.State
}

type bitbucketPR struct {
	ID      int    `json:"id"`
	Title   string `json:"title"`
	State   string `json:"state"`
	Draft   bool   `json:"draft"`
	Summary struct {
		Raw string `json:"raw"`
	} `json:"summary"`
	Author       bitbucketAccount       `json:"author"`
	Source       bitbucketEndpoint      `json:"source"`
	Destination  bitbucketEndpoint      `json:"destination"`
	CommentCount int                    `json:"comment_count"`
	UpdatedOn    string                 `json:"updated_on"`
	ClosedOn     *time.Time             `json:"closed_on"`
	Reviewers    []bitbucketAccount     `json:"reviewers"`
	Participants []bitbucketParticipant `json:"participants"`
	Links        struct {
		HTML struct {
			Href string `json:"href"`
		} `json:"html"`
	} `json:"links"`
}

type bitbucketStatus struct {
	Key   string `json:"key"`
	Name  string `json:"name"`
	State string `json:"state"`
	URL   string `json:"url"`
}

type bitbucketMergeCheck struct {
	Type     string `json:"type"`
	Status   string `json:"status"`
	Blocking bool   `json:"blocking"`
	Reason   string `json:"reason"`
}

type bitbucketComment struct {
	ID      int `json:"id"`
	Content struct {
		Raw string `json:"raw"`
	} `json:"content"`
	User      bitbucketAccount `json:"user"`
	CreatedOn string           `json:"created_on"`
	Deleted   bool             `json:"deleted"`
	Pending   bool             `json:"pending"`
	Parent    *struct {
		ID int `json:"id"`
	} `json:"parent"`
	Inline *struct {
		Path     string `json:"path"`
		From     *int   `json:"from"`
		To       *int   `json:"to"`
		Outdated bool   `json:"outdated"`
	} `json:"inline"`
	Resolution *struct {
		Type string `json:"type"`
	} `json:"resolution"`
}

func newBitbucketClient(httpClient *http.Client, repo Remote, cred Credential) *bitbucketClient {
	return newBitbucketClientWithLimiter(httpClient, repo, cred, newRateLimiter())
}

func newBitbucketClientWithLimiter(httpClient *http.Client, repo Remote, cred Credential, limiter *rateLimiter) *bitbucketClient {
	if limiter == nil {
		limiter = newRateLimiter()
	}
	return &bitbucketClient{
		api: restAPI{
			http:    httpClient,
			base:    bitbucketAPI,
			kind:    KindBitbucket,
			limiter: limiter,
			authorize: func(r *http.Request) {
				if cred.Secret != "" {
					r.Header.Set("Authorization", "Bearer "+cred.Secret)
				}
			},
		},
		repo: repo,
	}
}

func (b *bitbucketClient) repoPath() string {
	workspace, slug, _ := strings.Cut(b.repo.Repository, "/")
	return "/repositories/" + url.PathEscape(workspace) + "/" + url.PathEscape(slug)
}

func (b *bitbucketClient) prPath(number int) string {
	return fmt.Sprintf("%s/pullrequests/%d", b.repoPath(), number)
}

func (b *bitbucketClient) identity(pr bitbucketPR) PullRequestIdentity {
	return PullRequestIdentity{Host: b.repo.Host, Repository: b.repo.Repository, Number: pr.ID, URL: pr.Links.HTML.Href}
}

func (b *bitbucketClient) Available(context.Context, string) bool { return true }

func bitbucketPages[T any](ctx context.Context, api restAPI, path string, limit int) ([]T, error) {
	var all []T
	for next := path; next != "" && (limit <= 0 || len(all) < limit); {
		var page struct {
			Values []T    `json:"values"`
			Next   string `json:"next"`
		}
		if _, err := api.do(ctx, http.MethodGet, next, nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Values...)
		if page.Next != "" && !strings.HasPrefix(page.Next, api.base+"/") {
			return nil, fmt.Errorf("next Bitbucket page is outside %s: %s", api.base, page.Next)
		}
		next = strings.TrimPrefix(page.Next, api.base)
	}
	if limit > 0 && len(all) > limit {
		return all[:limit], nil
	}
	return all, nil
}

func bbqlString(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

func sameCommit(a, b string) bool {
	n := min(len(a), len(b))
	return n >= 7 && strings.EqualFold(a[:n], b[:n])
}

func bitbucketPRState(state string) domain.PullRequestState {
	switch state {
	case "MERGED":
		return domain.PullRequestStateMerged
	case "DECLINED", "SUPERSEDED":
		return domain.PullRequestStateClosed
	default:
		return domain.PullRequestStateOpen
	}
}

func bitbucketCheck(s bitbucketStatus) PullRequestCheck {
	name := cmp.Or(s.Name, s.Key)
	conclusion := map[string]string{"SUCCESSFUL": "success", "FAILED": "failure", "STOPPED": "cancelled"}[s.State]
	if conclusion == "" {
		return PullRequestCheck{Name: name, URL: s.URL, Status: "pending"}
	}
	return PullRequestCheck{Name: name, URL: s.URL, Status: "completed", Conclusion: conclusion}
}

func latestStatuses(statuses []bitbucketStatus) []bitbucketStatus {
	last := make(map[string]int, len(statuses))
	for i, s := range statuses {
		last[cmp.Or(s.Key, s.Name)] = i
	}
	latest := make([]bitbucketStatus, 0, len(last))
	for i, s := range statuses {
		if last[cmp.Or(s.Key, s.Name)] == i {
			latest = append(latest, s)
		}
	}
	return latest
}

func bitbucketMergeability(checks []bitbucketMergeCheck) string {
	git := slices.IndexFunc(checks, func(c bitbucketMergeCheck) bool { return c.Type == "git_mergeability_check" })
	switch {
	case git >= 0 && checks[git].Reason == "conflicts":
		return "conflicting"
	case slices.ContainsFunc(checks, func(c bitbucketMergeCheck) bool { return c.Blocking }):
		return "blocked"
	case git >= 0 && checks[git].Status == "PASSED":
		return "mergeable"
	default:
		return "unknown"
	}
}

func (b *bitbucketClient) mergeability(ctx context.Context, pr bitbucketPR) string {
	if pr.State != "OPEN" {
		return "unknown"
	}
	var checks struct {
		Values []bitbucketMergeCheck `json:"values"`
	}
	if _, err := b.api.do(ctx, http.MethodGet, b.prPath(pr.ID)+"/mergeability/checks", nil, &checks); err != nil {
		return "unknown"
	}
	return bitbucketMergeability(checks.Values)
}

func (b *bitbucketClient) openFromBranch(ctx context.Context, branch string) ([]int, error) {
	params := url.Values{"state": {"OPEN"}, "q": {"source.branch.name = " + bbqlString(branch)}, "pagelen": {bitbucketPageSize}}
	prs, err := bitbucketPages[bitbucketPR](ctx, b.api, b.repoPath()+"/pullrequests?"+params.Encode(), 0)
	if err != nil {
		return nil, err
	}
	own := []int{}
	for _, pr := range prs {
		if strings.EqualFold(pr.Source.Repository.FullName, b.repo.Repository) {
			own = append(own, pr.ID)
		}
	}
	return own, nil
}

func (b *bitbucketClient) ReadPRs(ctx context.Context, cwd string, batch PullRequestBatch) ([]PullRequestReadResult, error) {
	return readPRBatch(ctx, cwd, batch, b)
}

func (b *bitbucketClient) readPR(ctx context.Context, cwd string, target PullRequestIdentity) (bitbucketPR, error) {
	number, err := resolvePRNumber(ctx, cwd, "pull request", target.Number, b.openFromBranch)
	if err != nil {
		return bitbucketPR{}, err
	}
	return getJSON[bitbucketPR](ctx, b.api, b.prPath(number)+"?fields=%2Bclosed_on")
}

func (b *bitbucketClient) ReadPR(ctx context.Context, cwd string, target PullRequestIdentity, include []string) (PullRequestReadResult, error) {
	pr, err := b.readPR(ctx, cwd, target)
	if err != nil {
		return PullRequestReadResult{}, err
	}
	var (
		statuses     []bitbucketStatus
		mergeability = "unknown"
	)
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		var err error
		statuses, err = bitbucketPages[bitbucketStatus](gctx, b.api, b.prPath(pr.ID)+"/statuses?pagelen="+bitbucketPageSize, 0)
		return err
	})
	if pr.State == "OPEN" {
		g.Go(func() error {
			mergeability = b.mergeability(gctx, pr)
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return PullRequestReadResult{}, err
	}
	state := bitbucketPRState(pr.State)
	checks := make([]PullRequestCheck, 0, len(statuses))
	for _, s := range latestStatuses(statuses) {
		checks = append(checks, bitbucketCheck(s))
	}
	passed, pending, failed := checkTotals(checks)
	res := PullRequestReadResult{
		PullRequestIdentity: b.identity(pr),
		Title:               pr.Title,
		State:               state,
		IsDraft:             pr.Draft,
		Author:              pr.Author.login(),
		HeadBranch:          pr.Source.Branch.Name,
		BaseBranch:          pr.Destination.Branch.Name,
		HeadSHA:             pr.Source.Commit.Hash,
		IsCrossRepository:   pr.Source.Repository.FullName != "" && !strings.EqualFold(pr.Source.Repository.FullName, b.repo.Repository),
		Mergeability:        mergeability,
		CheckRuns:           checks,
		ChecksPassed:        passed,
		ChecksPending:       pending,
		ChecksFailed:        failed,
		CommentCount:        pr.CommentCount,
	}
	switch state {
	case domain.PullRequestStateMerged:
		res.MergedAt = pr.ClosedOn
	case domain.PullRequestStateClosed:
		res.ClosedAt = pr.ClosedOn
	}
	verdicts := make([]string, 0, len(pr.Participants))
	for _, p := range pr.Participants {
		if v := p.verdict(); v != "" {
			verdicts = append(verdicts, v)
		}
	}
	res.ReviewCount = len(verdicts)
	switch {
	case slices.Contains(verdicts, "changes_requested"):
		res.ReviewDecision = "CHANGES_REQUESTED"
	case slices.Contains(verdicts, "approved"):
		res.ReviewDecision = "APPROVED"
	}
	withComments, withThreads := slices.Contains(include, "comments"), slices.Contains(include, "threads")
	if withComments || withThreads {
		if err := b.addComments(ctx, &res, withComments, withThreads); err != nil {
			return PullRequestReadResult{}, err
		}
	}
	for _, inc := range include {
		switch inc {
		case "body":
			res.Body = pr.Summary.Raw
		case "diff":
			raw, err := b.api.do(ctx, http.MethodGet, b.prPath(pr.ID)+"/diff", nil, nil)
			if err != nil {
				return PullRequestReadResult{}, err
			}
			res.DiffPatch = string(raw.body)
		}
	}
	return res, nil
}

func bitbucketReadComment(c bitbucketComment, kind, path string) PullRequestReadComment {
	return PullRequestReadComment{ID: strconv.Itoa(c.ID), Author: c.User.login(), Body: c.Content.Raw, CreatedAt: c.CreatedOn, Kind: kind, Path: path}
}

func (b *bitbucketClient) addComments(ctx context.Context, res *PullRequestReadResult, withComments, withThreads bool) error {
	all, err := bitbucketPages[bitbucketComment](ctx, b.api, b.prPath(res.Number)+"/comments?pagelen="+bitbucketPageSize, 0)
	if err != nil {
		return err
	}
	byID := make(map[int]bitbucketComment, len(all))
	rootOf := make(map[int]int, len(all))
	threadAt := map[int]int{}
	var threads []PullRequestReviewThread
	for _, c := range all {
		byID[c.ID] = c
		rootOf[c.ID] = c.ID
		if c.Parent != nil {
			if root, seen := rootOf[c.Parent.ID]; seen {
				rootOf[c.ID] = root
			}
		}
		if c.Deleted || c.Pending {
			continue
		}
		root := byID[rootOf[c.ID]]
		if root.Inline == nil {
			if withComments {
				res.Comments = append(res.Comments, bitbucketReadComment(c, "issue_comment", ""))
			}
			continue
		}
		at, open := threadAt[root.ID]
		if !open {
			at = len(threads)
			threadAt[root.ID] = at
			threads = append(threads, PullRequestReviewThread{
				ID: strconv.Itoa(root.ID), Path: root.Inline.Path, Line: cmp.Or(root.Inline.To, root.Inline.From),
				IsResolved: root.Resolution != nil, IsOutdated: root.Inline.Outdated,
			})
		}
		threads[at].Comments = append(threads[at].Comments, bitbucketReadComment(c, "review_comment", root.Inline.Path))
	}
	for _, t := range threads {
		if !t.IsResolved {
			res.UnresolvedThreads++
		}
	}
	if withThreads {
		res.ReviewThreads = threads
	}
	return nil
}

func (b *bitbucketClient) ListPRs(ctx context.Context, _ string, state, query string, limit int) ([]PullRequestSummary, error) {
	states, ok := map[string][]string{
		"": {"OPEN"}, "open": {"OPEN"}, "closed": {"DECLINED", "SUPERSEDED"}, "merged": {"MERGED"},
		"all": {"OPEN", "MERGED", "DECLINED", "SUPERSEDED"},
	}[state]
	if !ok {
		return nil, fmt.Errorf("unsupported state %q (expected open, closed, merged, or all)", state)
	}
	wanted := cmp.Or(max(limit, 0), 30)
	params := url.Values{"state": states, "sort": {"-updated_on"}, "pagelen": {strconv.Itoa(min(wanted, 50))}}
	if q := strings.TrimSpace(query); q != "" {
		params.Set("q", fmt.Sprintf("(title ~ %[1]s OR description ~ %[1]s)", bbqlString(q)))
	}
	prs, err := bitbucketPages[bitbucketPR](ctx, b.api, b.repoPath()+"/pullrequests?"+params.Encode(), wanted)
	if err != nil {
		return nil, err
	}
	out := make([]PullRequestSummary, 0, len(prs))
	for _, pr := range prs {
		out = append(out, PullRequestSummary{
			Number: pr.ID, Title: pr.Title, URL: pr.Links.HTML.Href, Author: pr.Author.login(),
			HeadBranch: pr.Source.Branch.Name, BaseBranch: pr.Destination.Branch.Name, State: bitbucketPRState(pr.State),
			IsDraft: pr.Draft, IsCrossRepository: pr.Source.Repository.FullName != "" && !strings.EqualFold(pr.Source.Repository.FullName, b.repo.Repository), UpdatedAt: pr.UpdatedOn,
		})
	}
	return out, nil
}

func bitbucketBranch(name string) map[string]any {
	return map[string]any{"branch": map[string]string{"name": name}}
}

func (b *bitbucketClient) CreatePR(ctx context.Context, in CreatePRInput) (CreatePRResult, bool, error) {
	if len(in.Labels) > 0 {
		return CreatePRResult{}, false, unsupported(KindBitbucket, "labels on pull requests")
	}
	head, err := headBranch(ctx, in.Cwd, in.Head)
	if err != nil {
		return CreatePRResult{}, false, err
	}
	if err := pushBranch(ctx, in.Cwd, head); err != nil {
		return CreatePRResult{}, false, err
	}
	create := map[string]any{"title": in.Title, "description": in.Body, "draft": in.Draft, "source": bitbucketBranch(head)}
	if in.Base != "" {
		create["destination"] = bitbucketBranch(in.Base)
	}
	var pr bitbucketPR
	if _, err := b.api.do(ctx, http.MethodPost, b.repoPath()+"/pullrequests", create, &pr); err != nil {
		return CreatePRResult{}, false, err
	}
	return CreatePRResult{PullRequestIdentity: b.identity(pr), HeadBranch: head}, true, nil
}

func (b *bitbucketClient) reviewerUUIDs(ctx context.Context, names []string) ([]string, error) {
	workspace, _, _ := strings.Cut(b.repo.Repository, "/")
	members, err := bitbucketPages[struct {
		User bitbucketAccount `json:"user"`
	}](ctx, b.api, "/workspaces/"+url.PathEscape(workspace)+"/members?pagelen="+bitbucketPageSize, 0)
	if err != nil {
		return nil, err
	}
	uuids := make([]string, 0, len(names))
	for _, name := range names {
		want := strings.TrimPrefix(strings.TrimSpace(name), "@")
		matches := slices.DeleteFunc(slices.Clone(members), func(m struct {
			User bitbucketAccount `json:"user"`
		}) bool {
			return !strings.EqualFold(m.User.Nickname, want) && m.User.AccountID != want && !strings.EqualFold(m.User.UUID, want)
		})
		if len(matches) != 1 {
			return nil, fmt.Errorf("%d members of Bitbucket workspace %s go by %q, pass their account ID", len(matches), workspace, name)
		}
		uuids = append(uuids, matches[0].User.UUID)
	}
	return uuids, nil
}

func (b *bitbucketClient) UpdatePR(ctx context.Context, in UpdatePRInput) (PullRequestIdentity, error) {
	if len(in.AddLabels) > 0 || len(in.RemoveLabels) > 0 {
		return PullRequestIdentity{}, unsupported(KindBitbucket, "labels on pull requests")
	}
	if in.State == "open" {
		return PullRequestIdentity{}, unsupported(KindBitbucket, "reopening a declined pull request, open a new one from the same branch")
	}
	pr, err := b.readPR(ctx, in.Cwd, in.Target)
	if err != nil {
		return PullRequestIdentity{}, err
	}
	update := map[string]any{}
	if in.Title != nil {
		update["title"] = *in.Title
	}
	if in.Body != nil {
		update["description"] = *in.Body
	}
	if in.Base != nil && strings.TrimSpace(*in.Base) != "" {
		update["destination"] = map[string]any{
			"branch": map[string]string{"name": strings.TrimSpace(*in.Base)},
		}
	}
	if in.Ready != nil {
		update["draft"] = !*in.Ready
	}
	if len(in.RequestReviewers) > 0 {
		added, err := b.reviewerUUIDs(ctx, in.RequestReviewers)
		if err != nil {
			return PullRequestIdentity{}, err
		}
		uuids := slices.Clone(added)
		for _, r := range pr.Reviewers {
			uuids = append(uuids, r.UUID)
		}
		slices.Sort(uuids)
		reviewers := make([]map[string]string, 0, len(uuids))
		for _, uuid := range slices.Compact(uuids) {
			reviewers = append(reviewers, map[string]string{"uuid": uuid})
		}
		update["reviewers"] = reviewers
	}
	if len(update) > 0 {
		var updated bitbucketPR
		if _, err := b.api.do(ctx, http.MethodPut, b.prPath(pr.ID), update, &updated); err != nil {
			return PullRequestIdentity{}, err
		}
		if in.Ready != nil && updated.Draft == *in.Ready {
			return PullRequestIdentity{}, fmt.Errorf("could not change the draft state of pull request %d. Change it in the Bitbucket web UI", pr.ID)
		}
	}
	if in.State == "closed" {
		if _, err := b.api.do(ctx, http.MethodPost, b.prPath(pr.ID)+"/decline", nil, nil); err != nil {
			return PullRequestIdentity{}, err
		}
	}
	return b.identity(pr), nil
}

func (b *bitbucketClient) RespondPR(ctx context.Context, cwd string, target PullRequestIdentity, reviewThreadID, body string, resolved *bool) (bool, *bool, error) {
	thread := 0
	if reviewThreadID != "" {
		id, err := strconv.Atoi(reviewThreadID)
		if err != nil {
			return false, nil, fmt.Errorf("invalid Bitbucket review thread %q, pass the id of the thread's first comment", reviewThreadID)
		}
		thread = id
	}
	number, err := resolvePRNumber(ctx, cwd, "pull request", target.Number, b.openFromBranch)
	if err != nil {
		return false, nil, err
	}
	replied := false
	if body != "" {
		comment := map[string]any{"content": map[string]string{"raw": body}}
		if thread != 0 {
			comment["parent"] = map[string]int{"id": thread}
		}
		if _, err := b.api.do(ctx, http.MethodPost, b.prPath(number)+"/comments", comment, nil); err != nil {
			return false, nil, err
		}
		replied = true
	}
	if thread == 0 || resolved == nil {
		return replied, nil, nil
	}
	method := map[bool]string{true: http.MethodPost, false: http.MethodDelete}[*resolved]
	if _, err := b.api.do(ctx, method, fmt.Sprintf("%s/comments/%d/resolve", b.prPath(number), thread), nil, nil); err != nil {
		return replied, nil, err
	}
	return replied, resolved, nil
}

func bitbucketInline(c ReviewLineComment) map[string]any {
	end, start := "to", "start_to"
	if strings.EqualFold(c.Side, "left") {
		end, start = "from", "start_from"
	}
	inline := map[string]any{"path": c.Path, end: c.Line}
	if c.StartLine != 0 && c.StartLine != c.Line {
		inline[start] = c.StartLine
	}
	return inline
}

func (b *bitbucketClient) ReviewPR(ctx context.Context, in ReviewPRInput) (PullRequestIdentity, error) {
	pr, err := b.readPR(ctx, in.Cwd, in.Target)
	if err != nil {
		return PullRequestIdentity{}, err
	}
	if in.ExpectedHeadSHA != "" && !sameCommit(pr.Source.Commit.Hash, in.ExpectedHeadSHA) {
		return PullRequestIdentity{}, fmt.Errorf("PR head moved from %s to %s", in.ExpectedHeadSHA, pr.Source.Commit.Hash)
	}
	comments := b.prPath(pr.ID) + "/comments"
	for i, c := range in.Comments {
		if _, err := b.api.do(ctx, http.MethodPost, comments, map[string]any{"content": map[string]string{"raw": c.Body}, "inline": bitbucketInline(c)}, nil); err != nil {
			return PullRequestIdentity{}, reviewFailure(i, false, err)
		}
	}
	if in.Body != "" {
		if _, err := b.api.do(ctx, http.MethodPost, comments, map[string]any{"content": map[string]string{"raw": in.Body}}, nil); err != nil {
			return PullRequestIdentity{}, reviewFailure(len(in.Comments), false, err)
		}
	}
	if verdict, ok := map[string]string{"approve": "/approve", "request_changes": "/request-changes"}[in.Verdict]; ok {
		if _, err := b.api.do(ctx, http.MethodPost, b.prPath(pr.ID)+verdict, nil, nil); err != nil {
			return PullRequestIdentity{}, reviewFailure(len(in.Comments), in.Body != "", err)
		}
	}
	return b.identity(pr), nil
}

func (b *bitbucketClient) MergePR(ctx context.Context, in MergePRInput) (PullRequestIdentity, *domain.PullRequestState, error) {
	if in.Auto {
		return PullRequestIdentity{}, nil, unsupported(KindBitbucket, "merging automatically once checks pass")
	}
	strategy, ok := map[string]string{"": "", "merge": "merge_commit", "squash": "squash", "rebase": "rebase_fast_forward"}[in.Method]
	if !ok {
		return PullRequestIdentity{}, nil, fmt.Errorf("unsupported merge method %q (expected merge, squash, or rebase)", in.Method)
	}
	pr, err := b.readPR(ctx, in.Cwd, in.Target)
	if err != nil {
		return PullRequestIdentity{}, nil, err
	}
	if in.ExpectedHeadSHA != "" && !sameCommit(pr.Source.Commit.Hash, in.ExpectedHeadSHA) {
		return PullRequestIdentity{}, nil, fmt.Errorf("PR head moved from %s to %s", in.ExpectedHeadSHA, pr.Source.Commit.Hash)
	}
	params := map[string]string{}
	if s := cmp.Or(strategy, pr.Destination.Branch.DefaultMergeStrategy); s != "" {
		params["merge_strategy"] = s
	}
	var merged bitbucketPR
	if _, err := b.api.do(ctx, http.MethodPost, b.prPath(pr.ID)+"/merge", params, &merged); err != nil {
		return PullRequestIdentity{}, nil, err
	}
	if merged.ID == 0 {
		queued := domain.PullRequestStateOpen
		return b.identity(pr), &queued, nil
	}
	state := bitbucketPRState(merged.State)
	return b.identity(merged), &state, nil
}

func (b *bitbucketClient) CILogs(context.Context, string, PullRequestIdentity, string, int) ([]CheckLogEntry, error) {
	return nil, unsupported(KindBitbucket, "reading CI logs in xocode yet, its pull request checks are commit statuses that link to each run")
}

func (b *bitbucketClient) CIRerun(context.Context, string, PullRequestIdentity, string) ([]RerunCheckEntry, error) {
	return nil, unsupported(KindBitbucket, "rerunning CI in xocode yet, its pull request checks are commit statuses that link to each run")
}

func (b *bitbucketClient) ListIssues(context.Context, string, string, string, int) ([]IssueItem, error) {
	return nil, errBitbucketIssues
}

func (b *bitbucketClient) ReadIssue(context.Context, string, string) (IssueItem, error) {
	return IssueItem{}, errBitbucketIssues
}

func (b *bitbucketClient) CreateIssue(context.Context, string, string, string, []string, []string) (IssueItem, error) {
	return IssueItem{}, errBitbucketIssues
}

func (b *bitbucketClient) UpdateIssue(context.Context, string, string, UpdateIssueInput) (IssueItem, error) {
	return IssueItem{}, errBitbucketIssues
}

func (b *bitbucketClient) CommentIssue(context.Context, string, string, string, bool) (IssueItem, error) {
	return IssueItem{}, errBitbucketIssues
}

func (b *bitbucketClient) SetIssueState(context.Context, string, string, string) (IssueItem, error) {
	return IssueItem{}, errBitbucketIssues
}
