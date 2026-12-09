package forge

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/proc"
)

const ghTimeout = 30 * time.Second

type GitHubClient struct {
	Binary string
}

func NewGitHubClient() *GitHubClient {
	return &GitHubClient{Binary: "gh"}
}

func (g *GitHubClient) runGH(ctx context.Context, cwd string, args ...string) ([]byte, error) {
	return g.runGHWithInput(ctx, cwd, nil, args...)
}

func (g *GitHubClient) runGHWithInput(ctx context.Context, cwd string, stdin []byte, args ...string) ([]byte, error) {
	bin := g.Binary
	if bin == "" {
		bin = "gh"
	}
	runCtx, cancel := context.WithTimeout(ctx, ghTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, bin, args...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	if len(stdin) > 0 {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	proc.KillGroupOnCancel(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return stdout.Bytes(), fmt.Errorf("gh %s: %s", strings.Join(args, " "), msg)
	}
	return stdout.Bytes(), nil
}

func (g *GitHubClient) Available(ctx context.Context, cwd string) bool {
	bin := g.Binary
	if bin == "" {
		bin = "gh"
	}
	if _, err := exec.LookPath(bin); err != nil {
		return false
	}
	if cwd == "" {
		return true
	}
	_, err := g.runGH(ctx, cwd, "repo", "view", "--json", "nameWithOwner")
	return err == nil
}

func prRefArg(target PullRequestIdentity) string {
	if target.URL != "" {
		return target.URL
	}
	if target.Number > 0 {
		return strconv.Itoa(target.Number)
	}
	return ""
}

func appendGHHostArg(args []string, host string) []string {
	if h := strings.TrimSpace(host); h != "" && !strings.EqualFold(h, "github.com") {
		return append(args, "--hostname", h)
	}
	return args
}

func parseGitHubTime(raw string) *time.Time {
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return nil
	}
	return &parsed
}

func parseActionsRunJob(rawLink string) (runID, jobID string) {
	parts := strings.Split(rawLink, "/")
	for i := 0; i < len(parts)-1; i++ {
		if parts[i] == "runs" {
			runID = parts[i+1]
		}
		if parts[i] == "job" || parts[i] == "jobs" {
			jobID = parts[i+1]
		}
	}
	return runID, jobID
}

type ghCheck struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	DetailsURL string `json:"detailsUrl"`
	Context    string `json:"context"`
	State      string `json:"state"`
	TargetURL  string `json:"targetUrl"`
}

func (c ghCheck) run() PullRequestCheck {
	name, link := cmp.Or(c.Name, c.Context), cmp.Or(c.DetailsURL, c.TargetURL)
	if c.Status != "" || c.Conclusion != "" {
		return PullRequestCheck{Name: name, Status: strings.ToLower(c.Status), Conclusion: strings.ToLower(c.Conclusion), URL: link}
	}
	switch state := strings.ToLower(c.State); state {
	case "", "pending", "expected":
		return PullRequestCheck{Name: name, Status: "pending", URL: link}
	default:
		return PullRequestCheck{Name: name, Status: "completed", Conclusion: state, URL: link}
	}
}

func summarizeChecks(checks []ghCheck) (passed, pending int, failed []string, runs []PullRequestCheck) {
	failed = []string{}
	for _, c := range checks {
		run := c.run()
		runs = append(runs, run)
		switch {
		case run.Conclusion == "success" || run.Conclusion == "neutral" || run.Conclusion == "skipped":
			passed++
		case run.Conclusion == "" || run.Status != "completed":
			pending++
		default:
			failed = append(failed, run.Name)
		}
	}
	return passed, pending, failed, runs
}

func (g *GitHubClient) ReadPR(ctx context.Context, cwd string, target PullRequestIdentity, include []string) (PullRequestReadResult, error) {
	args := []string{"pr", "view"}
	if ref := prRefArg(target); ref != "" {
		args = append(args, ref)
	}
	if target.Repository != "" {
		args = append(args, "--repo", target.Repository)
	}
	args = append(args, "--json", "number,url,title,state,isDraft,author,headRefName,baseRefName,headRefOid,mergeable,body,statusCheckRollup,comments,reviews,reviewDecision,closedAt,mergedAt")
	out, err := g.runGH(ctx, cwd, args...)
	if err != nil {
		return PullRequestReadResult{}, err
	}
	var raw struct {
		Number      int                    `json:"number"`
		URL         string                 `json:"url"`
		Title       string                 `json:"title"`
		State       string                 `json:"state"`
		IsDraft     bool                   `json:"isDraft"`
		Author      struct{ Login string } `json:"author"`
		HeadRefName string                 `json:"headRefName"`
		BaseRefName string                 `json:"baseRefName"`
		HeadRefOid  string                 `json:"headRefOid"`
		Mergeable   string                 `json:"mergeable"`
		Body        string                 `json:"body"`
		Checks      []ghCheck              `json:"statusCheckRollup"`
		Comments    []struct {
			ID        string                 `json:"id"`
			Author    struct{ Login string } `json:"author"`
			Body      string                 `json:"body"`
			CreatedAt string                 `json:"createdAt"`
		} `json:"comments"`
		Reviews []struct {
			ID    string `json:"id"`
			State string `json:"state"`
		} `json:"reviews"`
		ReviewDecision string `json:"reviewDecision"`
		ClosedAt       string `json:"closedAt"`
		MergedAt       string `json:"mergedAt"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return PullRequestReadResult{}, fmt.Errorf("parse gh pr view: %w", err)
	}
	id, err := ParsePullRequestURL(raw.URL)
	if err != nil {
		id = target
		id.Number = raw.Number
		id.URL = raw.URL
	}
	passed, pending, failed, runs := summarizeChecks(raw.Checks)
	res := PullRequestReadResult{
		PullRequestIdentity: id,
		Title:               raw.Title,
		State:               domain.PullRequestState(strings.ToLower(raw.State)),
		IsDraft:             raw.IsDraft,
		Author:              raw.Author.Login,
		HeadBranch:          raw.HeadRefName,
		BaseBranch:          raw.BaseRefName,
		HeadSHA:             raw.HeadRefOid,
		Mergeability:        strings.ToLower(raw.Mergeable),
		ChecksPassed:        passed,
		ChecksPending:       pending,
		ChecksFailed:        failed,
		CheckRuns:           runs,
		CommentCount:        len(raw.Comments),
		ReviewCount:         len(raw.Reviews),
		ReviewDecision:      raw.ReviewDecision,
		ClosedAt:            parseGitHubTime(raw.ClosedAt),
		MergedAt:            parseGitHubTime(raw.MergedAt),
	}
	for _, inc := range include {
		switch inc {
		case "body":
			res.Body = raw.Body
		case "comments":
			for _, c := range raw.Comments {
				res.Comments = append(res.Comments, PullRequestReadComment{
					ID:        c.ID,
					Author:    c.Author.Login,
					Body:      c.Body,
					CreatedAt: c.CreatedAt,
					Kind:      "issue_comment",
				})
			}
		case "threads":
			if owner, repo, ok := strings.Cut(id.Repository, "/"); ok && id.Number > 0 {
				const q = `query($owner:String!, $repo:String!, $number:Int!) {
					repository(owner:$owner, name:$repo) {
						pullRequest(number:$number) {
							reviewThreads(first:100) {
								nodes {
									id
									path
									line
									isResolved
									isOutdated
									comments(first:20) {
										nodes {
											id
											body
											createdAt
											author { login }
										}
										pageInfo { hasNextPage }
									}
								}
							}
						}
					}
				}`
				threadArgs := appendGHHostArg([]string{"api", "graphql"}, id.Host)
				threadArgs = append(threadArgs,
					"-f", "query="+q,
					"-f", "owner="+owner,
					"-f", "repo="+repo,
					"-F", fmt.Sprintf("number=%d", id.Number),
				)
				if tOut, err := g.runGH(ctx, cwd, threadArgs...); err == nil {
					var gq struct {
						Data struct {
							Repository struct {
								PullRequest struct {
									ReviewThreads struct {
										Nodes []struct {
											ID         string `json:"id"`
											Path       string `json:"path"`
											Line       *int   `json:"line"`
											IsResolved bool   `json:"isResolved"`
											IsOutdated bool   `json:"isOutdated"`
											Comments   struct {
												Nodes []struct {
													ID        string                 `json:"id"`
													Body      string                 `json:"body"`
													CreatedAt string                 `json:"createdAt"`
													Author    struct{ Login string } `json:"author"`
												} `json:"nodes"`
												PageInfo struct {
													HasNextPage bool `json:"hasNextPage"`
												} `json:"pageInfo"`
											} `json:"comments"`
										} `json:"nodes"`
									} `json:"reviewThreads"`
								} `json:"pullRequest"`
							} `json:"repository"`
						} `json:"data"`
					}
					if err := json.Unmarshal(tOut, &gq); err == nil {
						for _, n := range gq.Data.Repository.PullRequest.ReviewThreads.Nodes {
							if !n.IsResolved {
								res.UnresolvedThreads++
							}
							tComments := make([]PullRequestReadComment, 0, len(n.Comments.Nodes))
							for _, c := range n.Comments.Nodes {
								tComments = append(tComments, PullRequestReadComment{
									ID:        c.ID,
									Author:    c.Author.Login,
									Body:      c.Body,
									CreatedAt: c.CreatedAt,
									Kind:      "review_comment",
									Path:      n.Path,
								})
							}
							res.ReviewThreads = append(res.ReviewThreads, PullRequestReviewThread{
								ID:           n.ID,
								Path:         n.Path,
								Line:         n.Line,
								IsResolved:   n.IsResolved,
								IsOutdated:   n.IsOutdated,
								Comments:     tComments,
								MoreComments: n.Comments.PageInfo.HasNextPage,
							})
						}
					}
				}
			}
		case "diff":
			diffArgs := []string{"pr", "diff"}
			if ref := prRefArg(id); ref != "" {
				diffArgs = append(diffArgs, ref)
			}
			if diffOut, err := g.runGH(ctx, cwd, diffArgs...); err == nil {
				res.DiffPatch = string(diffOut)
			}
		}
	}
	return res, nil
}

const pullRequestFragment = `fragment pr on PullRequest {
	number url title state isDraft headRefName baseRefName headRefOid mergeable reviewDecision closedAt mergedAt
	author { login }
	comments { totalCount }
	reviews { totalCount }
	commits(last: 1) { nodes { commit { statusCheckRollup { contexts(first: 100) { pageInfo { hasNextPage } nodes {
		... on CheckRun { name status conclusion detailsUrl }
		... on StatusContext { context state targetUrl }
	} } } } } }
}`

type ghPullRequest struct {
	Number         int                      `json:"number"`
	URL            string                   `json:"url"`
	Title          string                   `json:"title"`
	State          string                   `json:"state"`
	IsDraft        bool                     `json:"isDraft"`
	HeadRefName    string                   `json:"headRefName"`
	BaseRefName    string                   `json:"baseRefName"`
	HeadRefOid     string                   `json:"headRefOid"`
	Mergeable      string                   `json:"mergeable"`
	ReviewDecision string                   `json:"reviewDecision"`
	ClosedAt       string                   `json:"closedAt"`
	MergedAt       string                   `json:"mergedAt"`
	Author         struct{ Login string }   `json:"author"`
	Comments       struct{ TotalCount int } `json:"comments"`
	Reviews        struct{ TotalCount int } `json:"reviews"`
	Commits        struct {
		Nodes []struct {
			Commit struct {
				StatusCheckRollup struct {
					Contexts struct {
						PageInfo struct{ HasNextPage bool } `json:"pageInfo"`
						Nodes    []ghCheck                  `json:"nodes"`
					} `json:"contexts"`
				} `json:"statusCheckRollup"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"commits"`
}

func (p ghPullRequest) result(host, repository string) PullRequestReadResult {
	id, err := ParsePullRequestURL(p.URL)
	if err != nil {
		id = PullRequestIdentity{Host: host, Repository: repository, Number: p.Number, URL: p.URL}
	}
	checks := []ghCheck{}
	for _, node := range p.Commits.Nodes {
		checks = append(checks, node.Commit.StatusCheckRollup.Contexts.Nodes...)
	}
	passed, pending, failed, runs := summarizeChecks(checks)
	return PullRequestReadResult{
		PullRequestIdentity: id,
		Title:               p.Title,
		State:               domain.PullRequestState(strings.ToLower(p.State)),
		IsDraft:             p.IsDraft,
		Author:              p.Author.Login,
		HeadBranch:          p.HeadRefName,
		BaseBranch:          p.BaseRefName,
		HeadSHA:             p.HeadRefOid,
		Mergeability:        strings.ToLower(p.Mergeable),
		ChecksPassed:        passed,
		ChecksPending:       pending,
		ChecksFailed:        failed,
		CheckRuns:           runs,
		CommentCount:        p.Comments.TotalCount,
		ReviewCount:         p.Reviews.TotalCount,
		ReviewDecision:      p.ReviewDecision,
		ClosedAt:            parseGitHubTime(p.ClosedAt),
		MergedAt:            parseGitHubTime(p.MergedAt),
	}
}

func (p ghPullRequest) hasMoreChecks() bool {
	for _, node := range p.Commits.Nodes {
		if node.Commit.StatusCheckRollup.Contexts.PageInfo.HasNextPage {
			return true
		}
	}
	return false
}

func (g *GitHubClient) ReadPRs(ctx context.Context, cwd string, batch PullRequestBatch) ([]PullRequestReadResult, error) {
	owner, name, _ := strings.Cut(batch.Repository, "/")
	variables := []string{"$owner: String!", "$name: String!"}
	fields := make([]string, 0, len(batch.Numbers)+len(batch.HeadBranches))
	headArgs := make([]string, 0, 2*len(batch.HeadBranches))
	for i, number := range batch.Numbers {
		fields = append(fields, fmt.Sprintf("n%d: pullRequest(number: %d) { ...pr }", i, number))
	}
	for i, branch := range batch.HeadBranches {
		variables = append(variables, fmt.Sprintf("$h%d: String!", i))
		fields = append(fields, fmt.Sprintf("h%d: ref(qualifiedName: $h%d) { associatedPullRequests(states: [OPEN], first: 5) { nodes { ...pr } } }", i, i))
		headArgs = append(headArgs, "-f", fmt.Sprintf("h%d=refs/heads/%s", i, branch))
	}
	query := fmt.Sprintf("query(%s) { repository(owner: $owner, name: $name) { %s } }\n%s",
		strings.Join(variables, ", "), strings.Join(fields, " "), pullRequestFragment)
	host := []string{}
	if batch.Host != "" {
		host = []string{"--hostname", batch.Host}
	}
	args := slices.Concat([]string{"api", "graphql"}, host, []string{"-f", "owner=" + owner, "-f", "name=" + name}, headArgs, []string{"-f", "query=" + query})
	out, runErr := g.runGH(ctx, cwd, args...)
	var raw struct {
		Data struct {
			Repository map[string]json.RawMessage `json:"repository"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &raw); err != nil || raw.Data.Repository == nil {
		return nil, cmp.Or(runErr, err, errors.New("gh api graphql: repository not found"))
	}
	read := func(pr ghPullRequest) (PullRequestReadResult, bool) {
		result := pr.result(batch.Host, batch.Repository)
		if !pr.hasMoreChecks() {
			return result, true
		}
		full, err := g.ReadPR(ctx, cwd, result.PullRequestIdentity, nil)
		return full, err == nil
	}
	results := []PullRequestReadResult{}
	for i := range batch.Numbers {
		var pr *ghPullRequest
		if json.Unmarshal(raw.Data.Repository[fmt.Sprintf("n%d", i)], &pr) != nil || pr == nil {
			continue
		}
		if result, ok := read(*pr); ok {
			results = append(results, result)
		}
	}
	for i := range batch.HeadBranches {
		var ref struct {
			AssociatedPullRequests struct{ Nodes []ghPullRequest } `json:"associatedPullRequests"`
		}
		_ = json.Unmarshal(raw.Data.Repository[fmt.Sprintf("h%d", i)], &ref)
		for _, pr := range ref.AssociatedPullRequests.Nodes {
			if result, ok := read(pr); ok {
				results = append(results, result)
			}
		}
	}
	return results, nil
}

func (g *GitHubClient) ListPRs(ctx context.Context, cwd, state, query string, limit int) ([]PullRequestSummary, error) {
	if state == "" {
		state = "open"
	}
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	args := []string{"pr", "list", "--state", state, "--limit", strconv.Itoa(limit),
		"--json", "number,title,url,author,headRefName,baseRefName,state,isDraft,reviewDecision,updatedAt"}
	if strings.TrimSpace(query) != "" {
		args = append(args, "--search", query)
	}
	out, err := g.runGH(ctx, cwd, args...)
	if err != nil {
		return nil, err
	}
	var raw []struct {
		Number         int                    `json:"number"`
		Title          string                 `json:"title"`
		URL            string                 `json:"url"`
		Author         struct{ Login string } `json:"author"`
		HeadRefName    string                 `json:"headRefName"`
		BaseRefName    string                 `json:"baseRefName"`
		State          string                 `json:"state"`
		IsDraft        bool                   `json:"isDraft"`
		ReviewDecision string                 `json:"reviewDecision"`
		UpdatedAt      string                 `json:"updatedAt"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, fmt.Errorf("parse gh pr list: %w", err)
	}
	res := make([]PullRequestSummary, 0, len(raw))
	for _, item := range raw {
		res = append(res, PullRequestSummary{
			Number:         item.Number,
			Title:          item.Title,
			URL:            item.URL,
			Author:         item.Author.Login,
			HeadBranch:     item.HeadRefName,
			BaseBranch:     item.BaseRefName,
			State:          domain.PullRequestState(strings.ToLower(item.State)),
			IsDraft:        item.IsDraft,
			ReviewDecision: item.ReviewDecision,
			UpdatedAt:      item.UpdatedAt,
		})
	}
	return res, nil
}

func (g *GitHubClient) CreatePR(ctx context.Context, in CreatePRInput) (PullRequestIdentity, bool, error) {
	head := strings.TrimSpace(in.Head)
	if head != "" {
		if err := pushBranch(ctx, in.Cwd, head); err != nil {
			return PullRequestIdentity{}, false, err
		}
	}
	args := []string{"pr", "create", "--title", in.Title, "--body", in.Body}
	if head != "" {
		args = append(args, "--head", head)
	}
	if in.Base != "" {
		args = append(args, "--base", in.Base)
	}
	if in.Draft {
		args = append(args, "--draft")
	}
	for _, label := range in.Labels {
		args = append(args, "--label", label)
	}
	out, err := g.runGH(ctx, in.Cwd, args...)
	if err != nil {
		return PullRequestIdentity{}, false, err
	}
	prURL := strings.TrimSpace(string(out))
	id, err := ParsePullRequestURL(prURL)
	if err != nil {
		return PullRequestIdentity{}, false, err
	}
	return id, true, nil
}

func (g *GitHubClient) UpdatePR(ctx context.Context, in UpdatePRInput) (PullRequestIdentity, error) {
	ref := prRefArg(in.Target)
	if in.Ready != nil {
		readyArgs := []string{"pr", "ready"}
		if ref != "" {
			readyArgs = append(readyArgs, ref)
		}
		if !*in.Ready {
			readyArgs = append(readyArgs, "--undo")
		}
		if _, err := g.runGH(ctx, in.Cwd, readyArgs...); err != nil {
			return PullRequestIdentity{}, err
		}
	}
	if in.State == "closed" {
		if _, err := g.runGH(ctx, in.Cwd, "pr", "close", ref); err != nil {
			return PullRequestIdentity{}, err
		}
	} else if in.State == "open" {
		if _, err := g.runGH(ctx, in.Cwd, "pr", "reopen", ref); err != nil {
			return PullRequestIdentity{}, err
		}
	}
	editArgs := []string{"pr", "edit"}
	if ref != "" {
		editArgs = append(editArgs, ref)
	}
	hasEdit := false
	if in.Title != nil {
		editArgs = append(editArgs, "--title", *in.Title)
		hasEdit = true
	}
	if in.Body != nil {
		editArgs = append(editArgs, "--body", *in.Body)
		hasEdit = true
	}
	for _, l := range in.AddLabels {
		editArgs = append(editArgs, "--add-label", l)
		hasEdit = true
	}
	for _, l := range in.RemoveLabels {
		editArgs = append(editArgs, "--remove-label", l)
		hasEdit = true
	}
	for _, r := range in.RequestReviewers {
		editArgs = append(editArgs, "--add-reviewer", r)
		hasEdit = true
	}
	if hasEdit {
		if _, err := g.runGH(ctx, in.Cwd, editArgs...); err != nil {
			return PullRequestIdentity{}, err
		}
	}
	return in.Target, nil
}

func (g *GitHubClient) RespondPR(ctx context.Context, cwd string, target PullRequestIdentity, reviewThreadID, body string, resolved *bool) (bool, *bool, error) {
	replied := false
	if body != "" {
		if reviewThreadID != "" {
			const replyMut = "mutation($id:ID!,$body:String!){addPullRequestReviewThreadReply(input:{pullRequestReviewThreadId:$id,body:$body}){comment{id}}}"
			replyArgs := appendGHHostArg([]string{"api", "graphql"}, target.Host)
			replyArgs = append(replyArgs, "-f", "query="+replyMut, "-f", "id="+reviewThreadID, "-f", "body="+body)
			if _, err := g.runGH(ctx, cwd, replyArgs...); err != nil {
				return false, nil, err
			}
			replied = true
		} else {
			args := []string{"pr", "comment"}
			if ref := prRefArg(target); ref != "" {
				args = append(args, ref)
			}
			if target.Repository != "" {
				args = append(args, "--repo", target.Repository)
			}
			args = append(args, "--body", body)
			if _, err := g.runGH(ctx, cwd, args...); err != nil {
				return false, nil, err
			}
			replied = true
		}
	}
	if reviewThreadID != "" && resolved != nil {
		mutation := "mutation($id:ID!){resolveReviewThread(input:{threadId:$id}){thread{isResolved}}}"
		if !*resolved {
			mutation = "mutation($id:ID!){unresolveReviewThread(input:{threadId:$id}){thread{isResolved}}}"
		}
		resolveArgs := appendGHHostArg([]string{"api", "graphql"}, target.Host)
		resolveArgs = append(resolveArgs, "-f", "query="+mutation, "-f", "id="+reviewThreadID)
		if _, err := g.runGH(ctx, cwd, resolveArgs...); err != nil {
			return replied, nil, err
		}
	}
	return replied, resolved, nil
}

func (g *GitHubClient) ReviewPR(ctx context.Context, in ReviewPRInput) (PullRequestIdentity, error) {
	target := in.Target
	if in.ExpectedHeadSHA != "" || (len(in.Comments) > 0 && (target.Repository == "" || target.Number == 0)) {
		cur, err := g.ReadPR(ctx, in.Cwd, target, nil)
		if err != nil {
			return PullRequestIdentity{}, err
		}
		if in.ExpectedHeadSHA != "" && cur.HeadSHA != "" && cur.HeadSHA != in.ExpectedHeadSHA {
			return PullRequestIdentity{}, fmt.Errorf("PR head moved from %s to %s", in.ExpectedHeadSHA, cur.HeadSHA)
		}
		if target.Repository == "" {
			target.Repository = cur.Repository
		}
		if target.Number == 0 {
			target.Number = cur.Number
		}
		if target.URL == "" {
			target.URL = cur.URL
		}
	}
	if len(in.Comments) > 0 {
		if target.Repository == "" || target.Number == 0 {
			return PullRequestIdentity{}, fmt.Errorf("repository and pull request number are required for inline review comments")
		}
		event := "COMMENT"
		switch in.Verdict {
		case "approve":
			event = "APPROVE"
		case "request_changes":
			event = "REQUEST_CHANGES"
		}
		type apiComment struct {
			Path      string `json:"path"`
			Line      int    `json:"line"`
			Side      string `json:"side"`
			StartLine int    `json:"start_line,omitempty"`
			StartSide string `json:"start_side,omitempty"`
			Body      string `json:"body"`
		}
		comments := make([]apiComment, 0, len(in.Comments))
		for _, c := range in.Comments {
			side := strings.ToUpper(strings.TrimSpace(c.Side))
			if side == "" {
				side = "RIGHT"
			}
			ac := apiComment{
				Path: c.Path,
				Line: c.Line,
				Side: side,
				Body: c.Body,
			}
			if c.StartLine > 0 {
				ac.StartLine = c.StartLine
				ac.StartSide = side
			}
			comments = append(comments, ac)
		}
		payload := map[string]any{
			"event":    event,
			"body":     in.Body,
			"comments": comments,
		}
		if in.ExpectedHeadSHA != "" {
			payload["commit_id"] = in.ExpectedHeadSHA
		}
		rawBody, err := json.Marshal(payload)
		if err != nil {
			return PullRequestIdentity{}, err
		}
		endpoint := fmt.Sprintf("repos/%s/pulls/%d/reviews", target.Repository, target.Number)
		apiArgs := appendGHHostArg([]string{"api", "--method", "POST"}, target.Host)
		apiArgs = append(apiArgs, endpoint, "--input", "-")
		if _, err := g.runGHWithInput(ctx, in.Cwd, rawBody, apiArgs...); err != nil {
			return PullRequestIdentity{}, err
		}
		return target, nil
	}
	args := []string{"pr", "review"}
	if ref := prRefArg(target); ref != "" {
		args = append(args, ref)
	}
	if target.Repository != "" {
		args = append(args, "--repo", target.Repository)
	}
	switch in.Verdict {
	case "approve":
		args = append(args, "--approve")
	case "request_changes":
		args = append(args, "--request-changes")
	default:
		args = append(args, "--comment")
	}
	if in.Body != "" {
		args = append(args, "--body", in.Body)
	}
	if _, err := g.runGH(ctx, in.Cwd, args...); err != nil {
		return PullRequestIdentity{}, err
	}
	return target, nil
}

func (g *GitHubClient) MergePR(ctx context.Context, in MergePRInput) (PullRequestIdentity, *domain.PullRequestState, error) {
	if in.ExpectedHeadSHA != "" {
		cur, err := g.ReadPR(ctx, in.Cwd, in.Target, nil)
		if err != nil {
			return PullRequestIdentity{}, nil, err
		}
		if cur.HeadSHA != "" && cur.HeadSHA != in.ExpectedHeadSHA {
			return PullRequestIdentity{}, nil, fmt.Errorf("PR head moved from %s to %s", in.ExpectedHeadSHA, cur.HeadSHA)
		}
	}
	args := []string{"pr", "merge"}
	if ref := prRefArg(in.Target); ref != "" {
		args = append(args, ref)
	}
	if in.ExpectedHeadSHA != "" {
		args = append(args, "--match-head-commit", in.ExpectedHeadSHA)
	}
	switch in.Method {
	case "squash":
		args = append(args, "--squash")
	case "rebase":
		args = append(args, "--rebase")
	case "merge":
		args = append(args, "--merge")
	}
	if in.Auto {
		args = append(args, "--auto")
	}
	if _, err := g.runGH(ctx, in.Cwd, args...); err != nil {
		return PullRequestIdentity{}, nil, err
	}
	state := domain.PullRequestStateMerged
	if in.Auto {
		state = domain.PullRequestStateOpen
	}
	return in.Target, &state, nil
}

func (g *GitHubClient) CILogs(ctx context.Context, cwd string, target PullRequestIdentity, check string, tailLines int) ([]CheckLogEntry, error) {
	if tailLines <= 0 {
		tailLines = 200
	}
	if tailLines > 2000 {
		tailLines = 2000
	}
	out, err := g.runGH(ctx, cwd, "pr", "checks", prRefArg(target), "--json", "name,state,link")
	if err != nil {
		return nil, err
	}
	var checks []struct {
		Name  string `json:"name"`
		State string `json:"state"`
		Link  string `json:"link"`
	}
	if err := json.Unmarshal(out, &checks); err != nil {
		return nil, err
	}
	entries := make([]CheckLogEntry, 0, len(checks))
	for _, c := range checks {
		if check != "" && !strings.EqualFold(c.Name, check) {
			continue
		}
		if check == "" && strings.EqualFold(c.State, "SUCCESS") {
			continue
		}
		urlCopy := c.Link
		detail := c.State
		var logPtr *string
		truncated := false
		if runID, jobID := parseActionsRunJob(c.Link); runID != "" {
			logArgs := []string{"run", "view", runID, "--log-failed"}
			if jobID != "" {
				logArgs = []string{"run", "view", "--job", jobID, "--log"}
			}
			if rawLog, err := g.runGH(ctx, cwd, logArgs...); err == nil {
				lines := strings.Split(strings.TrimRight(string(rawLog), "\n"), "\n")
				if len(lines) > tailLines {
					lines = lines[len(lines)-tailLines:]
					truncated = true
				}
				joined := strings.Join(lines, "\n")
				logPtr = &joined
			}
		}
		entries = append(entries, CheckLogEntry{
			Name:      c.Name,
			URL:       &urlCopy,
			Log:       logPtr,
			Truncated: truncated,
			Detail:    &detail,
		})
	}
	return entries, nil
}

func (g *GitHubClient) CIRerun(ctx context.Context, cwd string, target PullRequestIdentity, check string) ([]RerunCheckEntry, error) {
	args := []string{"pr", "checks"}
	if ref := prRefArg(target); ref != "" {
		args = append(args, ref)
	}
	if target.Repository != "" {
		args = append(args, "--repo", target.Repository)
	}
	args = append(args, "--json", "name,state,link")
	out, err := g.runGH(ctx, cwd, args...)
	if err != nil {
		return nil, err
	}
	var checks []struct {
		Name  string `json:"name"`
		State string `json:"state"`
		Link  string `json:"link"`
	}
	if err := json.Unmarshal(out, &checks); err != nil {
		return nil, err
	}
	isFailedState := func(state string) bool {
		switch strings.ToUpper(strings.TrimSpace(state)) {
		case "FAILURE", "ERROR", "CANCELLED", "TIMED_OUT", "ACTION_REQUIRED", "STARTUP_FAILURE", "FAIL":
			return true
		default:
			return false
		}
	}
	seen := make(map[string]bool)
	entries := make([]RerunCheckEntry, 0)
	for _, c := range checks {
		if check != "" {
			if !strings.EqualFold(c.Name, check) {
				continue
			}
		} else if !isFailedState(c.State) {
			continue
		}
		runID, jobID := parseActionsRunJob(c.Link)
		if check != "" && jobID != "" {
			if seen["job:"+jobID] {
				continue
			}
			seen["job:"+jobID] = true
			rerunArgs := []string{"run", "rerun", "--job", jobID}
			if target.Repository != "" {
				rerunArgs = append(rerunArgs, "--repo", target.Repository)
			}
			if _, err := g.runGH(ctx, cwd, rerunArgs...); err != nil {
				msg := err.Error()
				entries = append(entries, RerunCheckEntry{Name: c.Name, Rerun: false, Detail: &msg})
			} else {
				entries = append(entries, RerunCheckEntry{Name: c.Name, Rerun: true})
			}
			continue
		}
		if runID != "" {
			if seen["run:"+runID] {
				continue
			}
			seen["run:"+runID] = true
			rerunArgs := []string{"run", "rerun", runID, "--failed"}
			if target.Repository != "" {
				rerunArgs = append(rerunArgs, "--repo", target.Repository)
			}
			if _, err := g.runGH(ctx, cwd, rerunArgs...); err != nil {
				msg := err.Error()
				entries = append(entries, RerunCheckEntry{Name: c.Name, Rerun: false, Detail: &msg})
			} else {
				entries = append(entries, RerunCheckEntry{Name: c.Name, Rerun: true})
			}
			continue
		}
		msg := "check link does not reference a GitHub Actions run"
		entries = append(entries, RerunCheckEntry{Name: c.Name, Rerun: false, Detail: &msg})
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("no matching check found to rerun")
	}
	return entries, nil
}

func (g *GitHubClient) ListIssues(ctx context.Context, cwd, state, query string, limit int) ([]IssueItem, error) {
	if state == "" {
		state = "open"
	}
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	args := []string{"issue", "list", "--state", state, "--limit", strconv.Itoa(limit),
		"--json", "number,title,url,state,labels,assignees,updatedAt"}
	if strings.TrimSpace(query) != "" {
		args = append(args, "--search", query)
	}
	out, err := g.runGH(ctx, cwd, args...)
	if err != nil {
		return nil, err
	}
	var raw []struct {
		Number    int                      `json:"number"`
		Title     string                   `json:"title"`
		URL       string                   `json:"url"`
		State     string                   `json:"state"`
		Labels    []struct{ Name string }  `json:"labels"`
		Assignees []struct{ Login string } `json:"assignees"`
		UpdatedAt string                   `json:"updatedAt"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, err
	}
	outItems := make([]IssueItem, 0, len(raw))
	for _, r := range raw {
		host, scope, key, _ := ParseIssueURL(r.URL)
		if key == "" {
			key = strconv.Itoa(r.Number)
		}
		labels := make([]string, 0, len(r.Labels))
		for _, l := range r.Labels {
			labels = append(labels, l.Name)
		}
		assignees := make([]string, 0, len(r.Assignees))
		for _, a := range r.Assignees {
			assignees = append(assignees, a.Login)
		}
		outItems = append(outItems, IssueItem{
			Host:      host,
			Scope:     scope,
			Key:       key,
			URL:       r.URL,
			Title:     r.Title,
			State:     strings.ToLower(r.State),
			States:    []string{"open", "closed"},
			Labels:    labels,
			Assignees: assignees,
			UpdatedAt: r.UpdatedAt,
		})
	}
	return outItems, nil
}

func (g *GitHubClient) ReadIssue(ctx context.Context, cwd, keyOrURL string) (IssueItem, error) {
	out, err := g.runGH(ctx, cwd, "issue", "view", keyOrURL, "--json", "number,title,body,url,state,labels,assignees,updatedAt")
	if err != nil {
		return IssueItem{}, err
	}
	var r struct {
		Number    int                      `json:"number"`
		Title     string                   `json:"title"`
		Body      string                   `json:"body"`
		URL       string                   `json:"url"`
		State     string                   `json:"state"`
		Labels    []struct{ Name string }  `json:"labels"`
		Assignees []struct{ Login string } `json:"assignees"`
		UpdatedAt string                   `json:"updatedAt"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return IssueItem{}, err
	}
	host, scope, key, _ := ParseIssueURL(r.URL)
	if key == "" {
		key = strconv.Itoa(r.Number)
	}
	labels := make([]string, 0, len(r.Labels))
	for _, l := range r.Labels {
		labels = append(labels, l.Name)
	}
	assignees := make([]string, 0, len(r.Assignees))
	for _, a := range r.Assignees {
		assignees = append(assignees, a.Login)
	}
	return IssueItem{
		Host:      host,
		Scope:     scope,
		Key:       key,
		URL:       r.URL,
		Title:     r.Title,
		Body:      r.Body,
		State:     strings.ToLower(r.State),
		States:    []string{"open", "closed"},
		Labels:    labels,
		Assignees: assignees,
		UpdatedAt: r.UpdatedAt,
	}, nil
}

func (g *GitHubClient) CreateIssue(ctx context.Context, cwd, title, body string, labels, assignees []string) (IssueItem, error) {
	args := []string{"issue", "create", "--title", title, "--body", body}
	for _, l := range labels {
		args = append(args, "--label", l)
	}
	for _, a := range assignees {
		args = append(args, "--assignee", a)
	}
	out, err := g.runGH(ctx, cwd, args...)
	if err != nil {
		return IssueItem{}, err
	}
	issueURL := strings.TrimSpace(string(out))
	host, scope, key, _ := ParseIssueURL(issueURL)
	return IssueItem{Host: host, Scope: scope, Key: key, URL: issueURL, Title: title, Body: body, State: "open"}, nil
}

func (g *GitHubClient) CommentIssue(ctx context.Context, cwd, keyOrURL, body string, internal bool) (IssueItem, error) {
	if internal {
		return IssueItem{}, unsupported(KindGitHub, "internal-only issue comments")
	}
	if _, err := g.runGH(ctx, cwd, "issue", "comment", keyOrURL, "--body", body); err != nil {
		return IssueItem{}, err
	}
	return g.ReadIssue(ctx, cwd, keyOrURL)
}

func (g *GitHubClient) SetIssueState(ctx context.Context, cwd, keyOrURL, state string) (IssueItem, error) {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "closed", "close":
		if _, err := g.runGH(ctx, cwd, "issue", "close", keyOrURL); err != nil {
			return IssueItem{}, err
		}
	case "open", "reopen":
		if _, err := g.runGH(ctx, cwd, "issue", "reopen", keyOrURL); err != nil {
			return IssueItem{}, err
		}
	default:
		return IssueItem{}, fmt.Errorf("unsupported GitHub issue state %q (expected open or closed)", state)
	}
	return g.ReadIssue(ctx, cwd, keyOrURL)
}
