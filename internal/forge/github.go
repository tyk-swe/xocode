package forge

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/proc"
)

const (
	ghTimeout     = 30 * time.Second
	ghLookPathTTL = 30 * time.Second
)

type ghLookPathCache struct {
	mu      sync.Mutex
	bin     string
	pathEnv string
	found   bool
	expires time.Time
}

type GitHubClient struct {
	Binary   string
	Accounts *GitHubAccountResolver

	lookPathCache ghLookPathCache
	now           func() time.Time
	lookPath      func(string) (string, error)
}

func NewGitHubClient() *GitHubClient {
	return &GitHubClient{Binary: "gh"}
}

func remoteForPRTarget(target PullRequestIdentity) Remote {
	host, repo := target.Host, target.Repository
	if (host == "" || repo == "") && target.URL != "" {
		if parsed, err := ParsePullRequestURL(target.URL); err == nil {
			host = cmp.Or(host, parsed.Host)
			repo = cmp.Or(repo, parsed.Repository)
		}
	}
	if host == "" && repo == "" {
		return Remote{}
	}
	return Remote{Kind: KindGitHub, Host: host, Repository: repo}
}

func remoteForIssueRef(keyOrURL string) Remote {
	host, scope, _, err := ParseIssueURL(strings.TrimSpace(keyOrURL))
	if err != nil || (host == "" && scope == "") {
		return Remote{}
	}
	return Remote{Kind: KindGitHub, Host: host, Repository: scope}
}

func (g *GitHubClient) runGH(ctx context.Context, cwd string, args ...string) ([]byte, error) {
	return g.runGHWithInput(ctx, cwd, nil, args...)
}

func (g *GitHubClient) runGHWithInput(ctx context.Context, cwd string, stdin []byte, args ...string) ([]byte, error) {
	bin := cmp.Or(g.Binary, "gh")
	var authEnv map[string]string
	if g.Accounts != nil {
		var err error
		authEnv, err = g.Accounts.ResolveEnv(ctx, cwd, githubRemoteFromContext(ctx))
		if err != nil {
			return nil, err
		}
	}
	runCtx, cancel := context.WithTimeout(ctx, ghTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, bin, args...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	if len(authEnv) > 0 {
		cmd.Env = mergeGitHubCommandEnv(os.Environ(), authEnv)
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
		if token := authEnv["GH_TOKEN"]; token != "" {
			msg = redactSecret(msg, token)
		}
		return stdout.Bytes(), fmt.Errorf("gh %s: %s", strings.Join(args, " "), msg)
	}
	return stdout.Bytes(), nil
}

func (g *GitHubClient) binaryAvailable(bin string) bool {
	pathEnv := os.Getenv("PATH")
	nowFn := g.now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()

	g.lookPathCache.mu.Lock()
	if !g.lookPathCache.expires.IsZero() &&
		now.Before(g.lookPathCache.expires) &&
		g.lookPathCache.bin == bin &&
		g.lookPathCache.pathEnv == pathEnv {
		found := g.lookPathCache.found
		g.lookPathCache.mu.Unlock()
		return found
	}
	g.lookPathCache.mu.Unlock()

	lookPathFn := g.lookPath
	if lookPathFn == nil {
		lookPathFn = exec.LookPath
	}
	_, err := lookPathFn(bin)
	found := err == nil

	g.lookPathCache.mu.Lock()
	g.lookPathCache.bin = bin
	g.lookPathCache.pathEnv = pathEnv
	g.lookPathCache.found = found
	g.lookPathCache.expires = now.Add(ghLookPathTTL)
	g.lookPathCache.mu.Unlock()
	return found
}

func (g *GitHubClient) Available(ctx context.Context, cwd string) bool {
	bin := cmp.Or(g.Binary, "gh")
	if !g.binaryAvailable(bin) {
		return false
	}
	if cwd == "" {
		return true
	}
	_, err := g.runGH(ctx, cwd, "repo", "view", "--json", "nameWithOwner")
	return err == nil
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isPositiveASCIIDigits(s string) bool {
	if !isASCIIDigits(s) {
		return false
	}
	n, err := strconv.Atoi(s)
	return err == nil && n > 0
}

func isASCIIAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func hasWhitespace(s string) bool {
	return strings.IndexFunc(s, unicode.IsSpace) >= 0
}

func isDNSLabel(label string) bool {
	if len(label) == 0 || len(label) > 63 {
		return false
	}
	if !isASCIIAlphaNum(label[0]) || !isASCIIAlphaNum(label[len(label)-1]) {
		return false
	}
	for i := range len(label) {
		if !isASCIIAlphaNum(label[i]) && label[i] != '-' {
			return false
		}
	}
	return true
}

func validateGitHubHost(raw string) (string, error) {
	if raw == "" || hasWhitespace(raw) || strings.HasPrefix(raw, "-") || strings.ContainsAny(raw, "/\\?#@") {
		return "", fmt.Errorf("invalid GitHub host %q", raw)
	}
	host := raw
	if strings.Contains(raw, ":") {
		h, port, err := net.SplitHostPort(raw)
		if err != nil || !isASCIIDigits(port) {
			return "", fmt.Errorf("invalid GitHub host %q", raw)
		}
		portNum, err := strconv.Atoi(port)
		if err != nil || portNum < 1 || portNum > 65535 {
			return "", fmt.Errorf("invalid GitHub host %q", raw)
		}
		host = h
	}
	if host == "" || len(host) > 253 || strings.HasPrefix(host, "-") || strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") {
		return "", fmt.Errorf("invalid GitHub host %q", raw)
	}
	if net.ParseIP(host) != nil {
		return raw, nil
	}
	for label := range strings.SplitSeq(host, ".") {
		if !isDNSLabel(label) {
			return "", fmt.Errorf("invalid GitHub host %q", raw)
		}
	}
	return raw, nil
}

func isValidGitHubOwner(owner string) bool {
	if owner == "" || owner == "." || owner == ".." {
		return false
	}
	if !isASCIIAlphaNum(owner[0]) || !isASCIIAlphaNum(owner[len(owner)-1]) {
		return false
	}
	for i := range len(owner) {
		if !isASCIIAlphaNum(owner[i]) && owner[i] != '-' {
			return false
		}
	}
	return true
}

func isValidGitHubRepoName(repo string) bool {
	if repo == "" || repo == "." || repo == ".." || strings.HasPrefix(repo, "-") {
		return false
	}
	for i := range len(repo) {
		b := repo[i]
		if !isASCIIAlphaNum(b) && b != '.' && b != '_' && b != '-' {
			return false
		}
	}
	return true
}

func validateGitHubRepo(raw string) (string, string, error) {
	if raw == "" || hasWhitespace(raw) || strings.ContainsAny(raw, "?#\\") {
		return "", "", fmt.Errorf("invalid GitHub repository %q", raw)
	}
	owner, repo, ok := strings.Cut(raw, "/")
	if !ok || strings.Contains(repo, "/") {
		return "", "", fmt.Errorf("invalid GitHub repository %q", raw)
	}
	if !isValidGitHubOwner(owner) || !isValidGitHubRepoName(repo) {
		return "", "", fmt.Errorf("invalid GitHub repository %q", raw)
	}
	return owner, repo, nil
}

func validateGitHubIssueRef(raw string) (string, error) {
	if raw == "" || hasWhitespace(raw) || strings.HasPrefix(raw, "-") {
		return "", fmt.Errorf("invalid GitHub issue reference %q", raw)
	}
	if isPositiveASCIIDigits(strings.TrimPrefix(raw, "#")) {
		return raw, nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (!strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https")) {
		return "", fmt.Errorf("invalid GitHub issue reference %q", raw)
	}
	if _, err := validateGitHubHost(u.Host); err != nil {
		return "", fmt.Errorf("invalid GitHub issue reference %q", raw)
	}
	host, scope, key, err := ParseIssueURL(raw)
	if err != nil || host == "" || !isPositiveASCIIDigits(key) {
		return "", fmt.Errorf("invalid GitHub issue reference %q", raw)
	}
	if _, _, err := validateGitHubRepo(scope); err != nil {
		return "", fmt.Errorf("invalid GitHub issue reference %q", raw)
	}
	return raw, nil
}

func validateGitHubPRURL(raw string) (string, error) {
	if raw == "" || hasWhitespace(raw) || strings.HasPrefix(raw, "-") {
		return "", fmt.Errorf("invalid GitHub pull request URL %q", raw)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (!strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https")) {
		return "", fmt.Errorf("invalid GitHub pull request URL %q", raw)
	}
	if _, err := validateGitHubHost(u.Host); err != nil {
		return "", fmt.Errorf("invalid GitHub pull request URL %q", raw)
	}
	id, err := ParsePullRequestURL(raw)
	if err != nil || id.Number <= 0 {
		return "", fmt.Errorf("invalid GitHub pull request URL %q", raw)
	}
	if _, _, err := validateGitHubRepo(id.Repository); err != nil {
		return "", fmt.Errorf("invalid GitHub pull request URL %q", raw)
	}
	return raw, nil
}

func prArgs(action string, target PullRequestIdentity) ([]string, error) {
	args := []string{"pr", action}
	ref, err := prRefArg(target)
	if err != nil {
		return nil, err
	}
	if ref != "" {
		args = append(args, ref)
	}
	return appendGHRepoArg(args, target)
}

func appendGHRepoArg(args []string, target PullRequestIdentity) ([]string, error) {
	if target.Host != "" {
		if _, err := validateGitHubHost(target.Host); err != nil {
			return nil, err
		}
	}
	if target.Repository == "" {
		return args, nil
	}
	owner, name, err := validateGitHubRepo(target.Repository)
	if err != nil {
		return nil, err
	}
	repo := owner + "/" + name
	if target.Host != "" && !strings.EqualFold(target.Host, "github.com") {
		repo = target.Host + "/" + repo
	}
	return append(args, "--repo", repo), nil
}

func prRefArg(target PullRequestIdentity) (string, error) {
	if target.URL != "" {
		return validateGitHubPRURL(target.URL)
	}
	if target.Number > 0 {
		return strconv.Itoa(target.Number), nil
	}
	return "", nil
}

func appendGHHostArg(args []string, host string) ([]string, error) {
	if host == "" {
		return args, nil
	}
	validated, err := validateGitHubHost(host)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(validated, "github.com") {
		return append(args, "--hostname", validated), nil
	}
	return args, nil
}

func parseGitHubTime(raw string) *time.Time {
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return nil
	}
	return &parsed
}

func parseActionsRunJob(rawLink string) (runID, jobID string) {
	u, err := url.Parse(strings.TrimSpace(rawLink))
	if err != nil || u.Host == "" {
		return "", ""
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return "", ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i := 0; i < len(parts)-1; i++ {
		if parts[i] == "runs" && isASCIIDigits(parts[i+1]) {
			runID = parts[i+1]
		}
		if (parts[i] == "job" || parts[i] == "jobs") && isASCIIDigits(parts[i+1]) {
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
	CheckSuite *struct {
		WorkflowRun *struct {
			PendingDeploymentRequests *struct {
				Nodes []struct {
					Reviewers *struct {
						TotalCount int `json:"totalCount"`
					} `json:"reviewers"`
				} `json:"nodes"`
			} `json:"pendingDeploymentRequests"`
		} `json:"workflowRun"`
	} `json:"checkSuite"`
}

func (c ghCheck) hasPendingDeploymentReviewers() bool {
	if c.CheckSuite == nil || c.CheckSuite.WorkflowRun == nil || c.CheckSuite.WorkflowRun.PendingDeploymentRequests == nil {
		return false
	}
	for _, req := range c.CheckSuite.WorkflowRun.PendingDeploymentRequests.Nodes {
		if req.Reviewers != nil && req.Reviewers.TotalCount > 0 {
			return true
		}
	}
	return false
}

func (c ghCheck) isAwaitingApproval(run PullRequestCheck) bool {
	if run.Conclusion == "action_required" {
		return true
	}
	return run.Status == "waiting" && c.hasPendingDeploymentReviewers()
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

func summarizeChecks(checks []ghCheck) (passed, pending int, failed, awaitingApproval []string, runs []PullRequestCheck) {
	failed = []string{}
	for _, c := range checks {
		run := c.run()
		runs = append(runs, run)
		switch {
		case c.isAwaitingApproval(run):
			awaitingApproval = append(awaitingApproval, run.Name)
		case run.Conclusion == "success" || run.Conclusion == "neutral" || run.Conclusion == "skipped":
			passed++
		case run.Conclusion == "" || run.Status != "completed":
			pending++
		default:
			failed = append(failed, run.Name)
		}
	}
	return passed, pending, failed, awaitingApproval, runs
}

func (g *GitHubClient) ReadPR(ctx context.Context, cwd string, target PullRequestIdentity, include []string) (PullRequestReadResult, error) {
	ghCtx := withGitHubRemote(ctx, remoteForPRTarget(target))
	args, err := prArgs("view", target)
	if err != nil {
		return PullRequestReadResult{}, err
	}
	args = append(args, "--json", "number,url,title,state,isDraft,isCrossRepository,author,headRefName,baseRefName,headRefOid,mergeable,body,statusCheckRollup,comments,reviews,reviewDecision,closedAt,mergedAt")
	out, err := g.runGH(ghCtx, cwd, args...)
	if err != nil {
		return PullRequestReadResult{}, err
	}
	var raw struct {
		ghPRFields
		Body     string    `json:"body"`
		Checks   []ghCheck `json:"statusCheckRollup"`
		Comments []struct {
			ID        string                 `json:"id"`
			Author    struct{ Login string } `json:"author"`
			Body      string                 `json:"body"`
			CreatedAt string                 `json:"createdAt"`
		} `json:"comments"`
		Reviews []struct {
			ID    string `json:"id"`
			State string `json:"state"`
		} `json:"reviews"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return PullRequestReadResult{}, fmt.Errorf("parse gh pr view: %w", err)
	}
	res := raw.ghPRFields.result(target, raw.Checks, len(raw.Comments), len(raw.Reviews))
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
			threads, err := g.reviewThreads(ghCtx, cwd, res.PullRequestIdentity)
			if err != nil {
				return PullRequestReadResult{}, err
			}
			res.ReviewThreads = threads
			for _, thread := range threads {
				if !thread.IsResolved {
					res.UnresolvedThreads++
				}
			}
		case "diff":
			diffArgs, err := prArgs("diff", res.PullRequestIdentity)
			if err != nil {
				return PullRequestReadResult{}, err
			}
			diffOut, err := g.runGH(ghCtx, cwd, diffArgs...)
			if err != nil {
				return PullRequestReadResult{}, err
			}
			res.DiffPatch = string(diffOut)
		}
	}
	return res, nil
}

type ghThreadCommentNode struct {
	ID, Body, CreatedAt, UpdatedAt string
	Author                         struct{ Login string }
}

type ghReviewThread struct {
	ID, Path               string
	Line                   *int
	IsResolved, IsOutdated bool
	Comments               struct {
		Nodes    []ghThreadCommentNode
		PageInfo struct {
			HasNextPage bool
			EndCursor   string
		}
	}
}

func (t ghReviewThread) thread() PullRequestReviewThread {
	comments := make([]PullRequestReadComment, len(t.Comments.Nodes))
	for i, c := range t.Comments.Nodes {
		comments[i] = PullRequestReadComment{ID: c.ID, Author: c.Author.Login, Body: c.Body, CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt, Kind: "review_comment", Path: t.Path}
	}
	return PullRequestReviewThread{ID: t.ID, Path: t.Path, Line: t.Line, IsResolved: t.IsResolved, IsOutdated: t.IsOutdated, Comments: comments, MoreComments: t.Comments.PageInfo.HasNextPage}
}

func (g *GitHubClient) remainingThreadComments(ctx context.Context, cwd, host, threadID, path, cursor string) ([]PullRequestReadComment, error) {
	const query = `query($id:ID!, $cursor:String) {
		node(id:$id) {
			... on PullRequestReviewThread {
				comments(first:100, after:$cursor) {
					pageInfo { hasNextPage endCursor }
					nodes { id body createdAt updatedAt author { login } }
				}
			}
		}
	}`
	hostArgs, err := appendGHHostArg([]string{"api", "graphql"}, host)
	if err != nil {
		return nil, err
	}
	base := append(hostArgs, "-f", "query="+query, "-f", "id="+threadID)
	var extra []PullRequestReadComment
	for cursor != "" {
		raw, err := g.runGH(ctx, cwd, append(slices.Clone(base), "-f", "cursor="+cursor)...)
		if err != nil {
			return nil, err
		}
		var resp struct {
			Data struct {
				Node *struct {
					Comments *struct {
						Nodes    []ghThreadCommentNode
						PageInfo struct {
							HasNextPage bool
							EndCursor   string
						}
					}
				}
			}
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return nil, fmt.Errorf("read review thread comments: %w", err)
		}
		if resp.Data.Node == nil || resp.Data.Node.Comments == nil {
			return nil, errors.New("missing review thread comments in Git host response")
		}
		for _, c := range resp.Data.Node.Comments.Nodes {
			extra = append(extra, PullRequestReadComment{
				ID: c.ID, Author: c.Author.Login, Body: c.Body, CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt, Kind: "review_comment", Path: path,
			})
		}
		if !resp.Data.Node.Comments.PageInfo.HasNextPage {
			return extra, nil
		}
		next := resp.Data.Node.Comments.PageInfo.EndCursor
		if next == "" || next == cursor {
			return nil, errors.New("incomplete review thread comments, missing next page cursor")
		}
		cursor = next
	}
	return extra, nil
}

func (g *GitHubClient) reviewThreads(ctx context.Context, cwd string, id PullRequestIdentity) ([]PullRequestReviewThread, error) {
	if id.Number <= 0 {
		return nil, fmt.Errorf("review threads need a repository and pull request number")
	}
	owner, repo, err := validateGitHubRepo(id.Repository)
	if err != nil {
		return nil, err
	}
	const query = `query($owner:String!, $repo:String!, $number:Int!, $cursor:String) {
		repository(owner:$owner, name:$repo) {
			pullRequest(number:$number) {
				reviewThreads(first:100, after:$cursor) {
					pageInfo { hasNextPage endCursor }
					nodes { id path line isResolved isOutdated
						comments(first:20) { nodes { id body createdAt updatedAt author { login } } pageInfo { hasNextPage endCursor } }
					}
				}
			}
		}
	}`
	args, err := appendGHHostArg([]string{"api", "graphql"}, id.Host)
	if err != nil {
		return nil, err
	}
	base := append(args, "-f", "query="+query, "-f", "owner="+owner, "-f", "repo="+repo, "-F", fmt.Sprintf("number=%d", id.Number))
	var out []PullRequestReviewThread
	for cursor := ""; ; {
		pageArgs := base
		if cursor != "" {
			pageArgs = append(slices.Clone(base), "-f", "cursor="+cursor)
		}
		raw, err := g.runGH(ctx, cwd, pageArgs...)
		if err != nil {
			return nil, err
		}
		var response struct {
			Data struct {
				Repository struct {
					PullRequest struct {
						ReviewThreads *struct {
							Nodes    []ghReviewThread
							PageInfo struct {
								HasNextPage bool
								EndCursor   string
							}
						}
					}
				}
			}
		}
		if err := json.Unmarshal(raw, &response); err != nil {
			return nil, fmt.Errorf("read review threads: %w", err)
		}
		page := response.Data.Repository.PullRequest.ReviewThreads
		if page == nil {
			return nil, errors.New("missing review threads in Git host response")
		}
		for _, node := range page.Nodes {
			thread := node.thread()
			if node.Comments.PageInfo.HasNextPage {
				if node.Comments.PageInfo.EndCursor == "" {
					return nil, errors.New("incomplete review thread comments, missing next page cursor")
				}
				more, err := g.remainingThreadComments(ctx, cwd, id.Host, node.ID, node.Path, node.Comments.PageInfo.EndCursor)
				if err != nil {
					return nil, err
				}
				thread.Comments = append(thread.Comments, more...)
				thread.MoreComments = false
			}
			out = append(out, thread)
		}
		if !page.PageInfo.HasNextPage {
			return out, nil
		}
		if page.PageInfo.EndCursor == "" || page.PageInfo.EndCursor == cursor {
			return nil, errors.New("incomplete review threads, missing next page cursor")
		}
		cursor = page.PageInfo.EndCursor
	}
}

const pullRequestFragment = `fragment pr on PullRequest {
	number url title state isDraft isCrossRepository headRefName baseRefName headRefOid mergeable reviewDecision closedAt mergedAt
	author { login }
	comments(last: 50) { totalCount nodes { id updatedAt createdAt author { login } } }
	reviews(last: 50) { totalCount nodes { id updatedAt submittedAt state author { login } } }
	reviewThreads(last: 50) { nodes { comments(last: 20) { nodes { id updatedAt createdAt author { login } } } } }
	commits(last: 1) { nodes { commit { statusCheckRollup { contexts(first: 100) { pageInfo { hasNextPage } nodes {
		... on CheckRun { name status conclusion detailsUrl checkSuite { workflowRun { pendingDeploymentRequests(first: 10) { nodes { reviewers(first: 1) { totalCount } } } } } }
		... on StatusContext { context state targetUrl }
	} } } } } }
}`

type ghPRFields struct {
	Number            int                    `json:"number"`
	URL               string                 `json:"url"`
	Title             string                 `json:"title"`
	State             string                 `json:"state"`
	IsDraft           bool                   `json:"isDraft"`
	IsCrossRepository bool                   `json:"isCrossRepository"`
	HeadRefName       string                 `json:"headRefName"`
	BaseRefName       string                 `json:"baseRefName"`
	HeadRefOid        string                 `json:"headRefOid"`
	Mergeable         string                 `json:"mergeable"`
	ReviewDecision    string                 `json:"reviewDecision"`
	ClosedAt          string                 `json:"closedAt"`
	MergedAt          string                 `json:"mergedAt"`
	Author            struct{ Login string } `json:"author"`
}

type ghRemarkNode struct {
	ID          string                 `json:"id"`
	UpdatedAt   string                 `json:"updatedAt"`
	CreatedAt   string                 `json:"createdAt"`
	SubmittedAt string                 `json:"submittedAt"`
	Author      struct{ Login string } `json:"author"`
}

type ghPullRequest struct {
	ghPRFields
	Comments struct {
		TotalCount int            `json:"totalCount"`
		Nodes      []ghRemarkNode `json:"nodes"`
	} `json:"comments"`
	Reviews struct {
		TotalCount int            `json:"totalCount"`
		Nodes      []ghRemarkNode `json:"nodes"`
	} `json:"reviews"`
	ReviewThreads struct {
		Nodes []struct {
			Comments struct {
				Nodes []ghRemarkNode `json:"nodes"`
			} `json:"comments"`
		} `json:"nodes"`
	} `json:"reviewThreads"`
	Commits struct {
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

func (p ghPullRequest) remarks() []domain.PullRequestRemarkDigest {
	hasNodes := p.Comments.Nodes != nil || p.Reviews.Nodes != nil || p.ReviewThreads.Nodes != nil
	if !hasNodes {
		return nil
	}
	out := make([]domain.PullRequestRemarkDigest, 0, len(p.Comments.Nodes)+len(p.Reviews.Nodes))
	add := func(n ghRemarkNode) {
		if n.ID == "" {
			return
		}
		out = append(out, domain.PullRequestRemarkDigest{
			ID:        n.ID,
			Author:    n.Author.Login,
			UpdatedAt: cmp.Or(n.UpdatedAt, n.SubmittedAt, n.CreatedAt),
		})
	}
	for _, n := range p.Comments.Nodes {
		add(n)
	}
	for _, n := range p.Reviews.Nodes {
		add(n)
	}
	for _, t := range p.ReviewThreads.Nodes {
		for _, n := range t.Comments.Nodes {
			add(n)
		}
	}
	return out
}

func (p ghPullRequest) result(host, repository, viewer string) PullRequestReadResult {
	checks := []ghCheck{}
	for _, node := range p.Commits.Nodes {
		checks = append(checks, node.Commit.StatusCheckRollup.Contexts.Nodes...)
	}
	res := p.ghPRFields.result(PullRequestIdentity{Host: host, Repository: repository}, checks, p.Comments.TotalCount, p.Reviews.TotalCount)
	res.Viewer = viewer
	res.Remarks = p.remarks()
	return res
}

func (p ghPRFields) result(fallback PullRequestIdentity, checks []ghCheck, comments, reviews int) PullRequestReadResult {
	id, err := ParsePullRequestURL(p.URL)
	if err != nil {
		id = fallback
		id.Number = p.Number
		id.URL = p.URL
	}
	passed, pending, failed, awaitingApproval, runs := summarizeChecks(checks)
	return PullRequestReadResult{
		PullRequestIdentity:    id,
		Title:                  p.Title,
		State:                  domain.PullRequestState(strings.ToLower(p.State)),
		IsDraft:                p.IsDraft,
		Author:                 p.Author.Login,
		HeadBranch:             p.HeadRefName,
		BaseBranch:             p.BaseRefName,
		HeadSHA:                p.HeadRefOid,
		IsCrossRepository:      p.IsCrossRepository,
		Mergeability:           strings.ToLower(p.Mergeable),
		ChecksPassed:           passed,
		ChecksPending:          pending,
		ChecksFailed:           failed,
		ChecksAwaitingApproval: awaitingApproval,
		CheckRuns:              runs,
		CommentCount:           comments,
		ReviewCount:            reviews,
		ReviewDecision:         p.ReviewDecision,
		ClosedAt:               parseGitHubTime(p.ClosedAt),
		MergedAt:               parseGitHubTime(p.MergedAt),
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
	ghCtx := withGitHubRemote(ctx, remoteForPRTarget(batch.PullRequestIdentity))
	owner, name, err := validateGitHubRepo(batch.Repository)
	if err != nil {
		return nil, err
	}
	host := []string{}
	if batch.Host != "" {
		validatedHost, err := validateGitHubHost(batch.Host)
		if err != nil {
			return nil, err
		}
		host = []string{"--hostname", validatedHost}
	}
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
	query := fmt.Sprintf("query(%s) { viewer { login } repository(owner: $owner, name: $name) { %s } }\n%s",
		strings.Join(variables, ", "), strings.Join(fields, " "), pullRequestFragment)
	args := slices.Concat([]string{"api", "graphql"}, host, []string{"-f", "owner=" + owner, "-f", "name=" + name}, headArgs, []string{"-f", "query=" + query})
	out, runErr := g.runGH(ghCtx, cwd, args...)
	var raw struct {
		Data struct {
			Viewer     struct{ Login string }     `json:"viewer"`
			Repository map[string]json.RawMessage `json:"repository"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &raw); err != nil || raw.Data.Repository == nil {
		return nil, cmp.Or(runErr, err, errors.New("gh api graphql: repository not found"))
	}
	viewer := raw.Data.Viewer.Login
	read := func(pr ghPullRequest) (PullRequestReadResult, bool) {
		result := pr.result(batch.Host, batch.Repository, viewer)
		if !pr.hasMoreChecks() {
			return result, true
		}
		full, err := g.ReadPR(ghCtx, cwd, result.PullRequestIdentity, nil)
		if err != nil {
			return PullRequestReadResult{}, false
		}
		full.Viewer = viewer
		full.Remarks = result.Remarks
		return full, true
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

func appendFlagValues(args []string, flag string, values []string) []string {
	for _, value := range values {
		args = append(args, flag, value)
	}
	return args
}

func ghListArgs(kind, state, query string, limit int, fields string) []string {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	args := []string{kind, "list", "--state", cmp.Or(state, "open"), "--limit", strconv.Itoa(limit), "--json", fields}
	if strings.TrimSpace(query) != "" {
		return append(args, "--search", query)
	}
	return args
}

func (g *GitHubClient) ListPRs(ctx context.Context, cwd, state, query string, limit int) ([]PullRequestSummary, error) {
	args := ghListArgs("pr", state, query, limit, "number,title,url,author,headRefName,baseRefName,state,isDraft,isCrossRepository,reviewDecision,updatedAt")
	out, err := g.runGH(ctx, cwd, args...)
	if err != nil {
		return nil, err
	}
	var raw []struct {
		ghPRFields
		UpdatedAt string `json:"updatedAt"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, fmt.Errorf("parse gh pr list: %w", err)
	}
	res := make([]PullRequestSummary, 0, len(raw))
	for _, item := range raw {
		res = append(res, PullRequestSummary{
			Number:            item.Number,
			Title:             item.Title,
			URL:               item.URL,
			Author:            item.Author.Login,
			HeadBranch:        item.HeadRefName,
			BaseBranch:        item.BaseRefName,
			State:             domain.PullRequestState(strings.ToLower(item.State)),
			IsDraft:           item.IsDraft,
			IsCrossRepository: item.IsCrossRepository,
			ReviewDecision:    item.ReviewDecision,
			UpdatedAt:         item.UpdatedAt,
		})
	}
	return res, nil
}

func (g *GitHubClient) CreatePR(ctx context.Context, in CreatePRInput) (CreatePRResult, bool, error) {
	head := strings.TrimSpace(in.Head)
	if head != "" {
		if err := pushBranch(ctx, in.Cwd, head); err != nil {
			return CreatePRResult{}, false, err
		}
	}
	var fallbackHead string
	if head == "" {
		if inferred, err := headBranch(ctx, in.Cwd, ""); err == nil {
			fallbackHead = inferred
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
	args = appendFlagValues(args, "--label", in.Labels)
	out, err := g.runGH(ctx, in.Cwd, args...)
	if err != nil {
		return CreatePRResult{}, false, err
	}
	prURL := strings.TrimSpace(string(out))
	id, err := ParsePullRequestURL(prURL)
	if err != nil {
		return CreatePRResult{}, false, err
	}
	if head == "" {
		if viewOut, viewErr := g.runGH(ctx, in.Cwd, "pr", "view", id.URL, "--json", "headRefName"); viewErr == nil {
			var viewed struct {
				HeadRefName string `json:"headRefName"`
			}
			if json.Unmarshal(viewOut, &viewed) == nil && strings.TrimSpace(viewed.HeadRefName) != "" {
				head = strings.TrimSpace(viewed.HeadRefName)
			}
		}
		head = cmp.Or(head, fallbackHead)
	}
	return CreatePRResult{PullRequestIdentity: id, HeadBranch: head}, true, nil
}

func (g *GitHubClient) UpdatePR(ctx context.Context, in UpdatePRInput) (PullRequestIdentity, error) {
	ghCtx := withGitHubRemote(ctx, remoteForPRTarget(in.Target))
	ref, err := prRefArg(in.Target)
	if err != nil {
		return PullRequestIdentity{}, err
	}
	if in.Ready != nil {
		readyArgs := []string{"pr", "ready"}
		if ref != "" {
			readyArgs = append(readyArgs, ref)
		}
		if !*in.Ready {
			readyArgs = append(readyArgs, "--undo")
		}
		if _, err := g.runGH(ghCtx, in.Cwd, readyArgs...); err != nil {
			return PullRequestIdentity{}, err
		}
	}
	if in.State == "closed" || in.State == "open" {
		stateRef := ref
		if stateRef == "" {
			viewOut, err := g.runGH(ghCtx, in.Cwd, "pr", "view", "--json", "number")
			if err != nil {
				return PullRequestIdentity{}, err
			}
			var viewed struct {
				Number int `json:"number"`
			}
			if err := json.Unmarshal(viewOut, &viewed); err != nil {
				return PullRequestIdentity{}, fmt.Errorf("resolve current branch pull request number: %w", err)
			}
			if viewed.Number <= 0 {
				return PullRequestIdentity{}, fmt.Errorf("resolve current branch pull request number: no pull request found")
			}
			stateRef = strconv.Itoa(viewed.Number)
			ref = stateRef
		}
		subcmd := "close"
		if in.State == "open" {
			subcmd = "reopen"
		}
		if _, err := g.runGH(ghCtx, in.Cwd, "pr", subcmd, stateRef); err != nil {
			return PullRequestIdentity{}, err
		}
	}
	editArgs := []string{"pr", "edit"}
	if ref != "" {
		editArgs = append(editArgs, ref)
	}
	initialArgs := len(editArgs)
	if in.Title != nil {
		editArgs = append(editArgs, "--title", *in.Title)
	}
	if in.Body != nil {
		editArgs = append(editArgs, "--body", *in.Body)
	}
	if in.Base != nil && strings.TrimSpace(*in.Base) != "" {
		editArgs = append(editArgs, "--base", strings.TrimSpace(*in.Base))
	}
	editArgs = appendFlagValues(editArgs, "--add-label", in.AddLabels)
	editArgs = appendFlagValues(editArgs, "--remove-label", in.RemoveLabels)
	editArgs = appendFlagValues(editArgs, "--add-reviewer", in.RequestReviewers)
	if len(editArgs) > initialArgs {
		if _, err := g.runGH(ghCtx, in.Cwd, editArgs...); err != nil {
			return PullRequestIdentity{}, err
		}
	}
	return in.Target, nil
}

func (g *GitHubClient) RespondPR(ctx context.Context, cwd string, target PullRequestIdentity, reviewThreadID, body string, resolved *bool) (bool, *bool, error) {
	ghCtx := withGitHubRemote(ctx, remoteForPRTarget(target))
	replied := false
	if body != "" {
		if reviewThreadID != "" {
			const replyMut = "mutation($id:ID!,$body:String!){addPullRequestReviewThreadReply(input:{pullRequestReviewThreadId:$id,body:$body}){comment{id}}}"
			replyArgs, err := appendGHHostArg([]string{"api", "graphql"}, target.Host)
			if err != nil {
				return false, nil, err
			}
			replyArgs = append(replyArgs, "-f", "query="+replyMut, "-f", "id="+reviewThreadID, "-f", "body="+body)
			if _, err := g.runGH(ghCtx, cwd, replyArgs...); err != nil {
				return false, nil, err
			}
			replied = true
		} else {
			args, err := prArgs("comment", target)
			if err != nil {
				return false, nil, err
			}
			args = append(args, "--body", body)
			if _, err := g.runGH(ghCtx, cwd, args...); err != nil {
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
		resolveArgs, err := appendGHHostArg([]string{"api", "graphql"}, target.Host)
		if err != nil {
			return replied, nil, err
		}
		resolveArgs = append(resolveArgs, "-f", "query="+mutation, "-f", "id="+reviewThreadID)
		if _, err := g.runGH(ghCtx, cwd, resolveArgs...); err != nil {
			return replied, nil, err
		}
	}
	return replied, resolved, nil
}

func (g *GitHubClient) ReviewPR(ctx context.Context, in ReviewPRInput) (PullRequestIdentity, error) {
	ghCtx := withGitHubRemote(ctx, remoteForPRTarget(in.Target))
	target := in.Target
	if in.ExpectedHeadSHA != "" || (len(in.Comments) > 0 && (target.Repository == "" || target.Number == 0)) {
		cur, err := g.ReadPR(ghCtx, in.Cwd, target, nil)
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
	if len(in.Comments) > 0 || in.ExpectedHeadSHA != "" {
		if target.Repository == "" || target.Number <= 0 {
			return PullRequestIdentity{}, fmt.Errorf("repository and pull request number are required for this pull request review")
		}
		owner, repo, err := validateGitHubRepo(target.Repository)
		if err != nil {
			return PullRequestIdentity{}, err
		}
		event := "COMMENT"
		switch in.Verdict {
		case "approve":
			event = "APPROVE"
		case "request_changes":
			event = "REQUEST_CHANGES"
		}
		payload := map[string]any{
			"event": event,
		}
		if in.Body != "" {
			payload["body"] = in.Body
		}
		if len(in.Comments) > 0 {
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
			payload["comments"] = comments
		}
		if in.ExpectedHeadSHA != "" {
			payload["commit_id"] = in.ExpectedHeadSHA
		}
		rawBody, err := json.Marshal(payload)
		if err != nil {
			return PullRequestIdentity{}, err
		}
		endpoint := fmt.Sprintf("repos/%s/%s/pulls/%d/reviews", url.PathEscape(owner), url.PathEscape(repo), target.Number)
		apiArgs, err := appendGHHostArg([]string{"api", "--method", "POST"}, target.Host)
		if err != nil {
			return PullRequestIdentity{}, err
		}
		apiArgs = append(apiArgs, endpoint, "--input", "-")
		if _, err := g.runGHWithInput(ghCtx, in.Cwd, rawBody, apiArgs...); err != nil {
			return PullRequestIdentity{}, err
		}
		return target, nil
	}
	args, err := prArgs("review", target)
	if err != nil {
		return PullRequestIdentity{}, err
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
	if _, err := g.runGH(ghCtx, in.Cwd, args...); err != nil {
		return PullRequestIdentity{}, err
	}
	return target, nil
}

func (g *GitHubClient) MergePR(ctx context.Context, in MergePRInput) (PullRequestIdentity, *domain.PullRequestState, error) {
	ghCtx := withGitHubRemote(ctx, remoteForPRTarget(in.Target))
	args := []string{"pr", "merge"}
	ref, err := prRefArg(in.Target)
	if err != nil {
		return PullRequestIdentity{}, nil, err
	}
	if ref != "" {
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
	if _, err := g.runGH(ghCtx, in.Cwd, args...); err != nil {
		return PullRequestIdentity{}, nil, mapGitHubMergeError(args, in.ExpectedHeadSHA, err)
	}
	state := domain.PullRequestStateMerged
	if in.Auto {
		state = domain.PullRequestStateOpen
	}
	return in.Target, &state, nil
}

func mapGitHubMergeError(args []string, expectedHeadSHA string, err error) error {
	if err == nil || expectedHeadSHA == "" {
		return err
	}
	msg := strings.TrimPrefix(err.Error(), "gh "+strings.Join(args, " ")+": ")
	if isGitHubHeadMismatchMessage(msg) {
		return fmt.Errorf("PR head moved from %s: %w", expectedHeadSHA, err)
	}
	return err
}

func isGitHubHeadMismatchMessage(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "head branch was modified") ||
		strings.Contains(lower, "expected head") ||
		strings.Contains(lower, "expectedheadoid") ||
		strings.Contains(lower, "head commit does not match") ||
		strings.Contains(lower, "match head commit")
}

type ghCheckLink struct{ Name, State, Link string }

func (g *GitHubClient) CILogs(ctx context.Context, cwd string, target PullRequestIdentity, check string, tailLines int) ([]CheckLogEntry, error) {
	ghCtx := withGitHubRemote(ctx, remoteForPRTarget(target))
	limitLines := tailLines
	if limitLines <= 0 {
		limitLines = 200
	}
	if limitLines > 2000 {
		limitLines = 2000
	}
	args, err := prArgs("checks", target)
	if err != nil {
		return nil, err
	}
	args = append(args, "--json", "name,state,link")
	out, err := g.runGH(ghCtx, cwd, args...)
	if err != nil {
		return nil, err
	}
	var checks []ghCheckLink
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
			logArgs, err := appendGHRepoArg(logArgs, target)
			if err != nil {
				return nil, err
			}
			if rawLog, err := g.runGH(ghCtx, cwd, logArgs...); err == nil {
				log, cut := tailLog(string(rawLog), limitLines)
				logPtr, truncated = &log, cut
			} else {
				detail = fmt.Sprintf("%s, log unavailable: %v", c.State, err)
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
	ghCtx := withGitHubRemote(ctx, remoteForPRTarget(target))
	args, err := prArgs("checks", target)
	if err != nil {
		return nil, err
	}
	args = append(args, "--json", "name,state,link")
	out, err := g.runGH(ghCtx, cwd, args...)
	if err != nil {
		return nil, err
	}
	var checks []ghCheckLink
	if err := json.Unmarshal(out, &checks); err != nil {
		return nil, err
	}
	isFailedState := func(state string) bool {
		switch strings.ToUpper(strings.TrimSpace(state)) {
		case "FAILURE", "ERROR", "CANCELLED", "TIMED_OUT", "STARTUP_FAILURE", "FAIL":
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
			rerunArgs, err := appendGHRepoArg([]string{"run", "rerun", "--job", jobID}, target)
			if err != nil {
				return nil, err
			}
			if _, err := g.runGH(ghCtx, cwd, rerunArgs...); err != nil {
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
			rerunArgs, err := appendGHRepoArg([]string{"run", "rerun", runID, "--failed"}, target)
			if err != nil {
				return nil, err
			}
			if _, err := g.runGH(ghCtx, cwd, rerunArgs...); err != nil {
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
	args := ghListArgs("issue", state, query, limit, "number,title,url,state,labels,assignees,updatedAt")
	out, err := g.runGH(ctx, cwd, args...)
	if err != nil {
		return nil, err
	}
	var raw []ghIssue
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, err
	}
	outItems := make([]IssueItem, 0, len(raw))
	for _, r := range raw {
		outItems = append(outItems, r.item())
	}
	return outItems, nil
}

func (g *GitHubClient) ReadIssue(ctx context.Context, cwd, keyOrURL string) (IssueItem, error) {
	ghCtx := withGitHubRemote(ctx, remoteForIssueRef(keyOrURL))
	ref, err := validateGitHubIssueRef(keyOrURL)
	if err != nil {
		return IssueItem{}, err
	}
	out, err := g.runGH(ghCtx, cwd, "issue", "view", "--json", "number,title,body,url,state,labels,assignees,updatedAt", "--", ref)
	if err != nil {
		return IssueItem{}, err
	}
	var r ghIssue
	if err := json.Unmarshal(out, &r); err != nil {
		return IssueItem{}, err
	}
	return r.item(), nil
}

type ghIssue struct {
	Number    int                      `json:"number"`
	Title     string                   `json:"title"`
	Body      string                   `json:"body"`
	URL       string                   `json:"url"`
	State     string                   `json:"state"`
	Labels    []struct{ Name string }  `json:"labels"`
	Assignees []struct{ Login string } `json:"assignees"`
	UpdatedAt string                   `json:"updatedAt"`
}

func (r ghIssue) item() IssueItem {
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
	}
}

func (g *GitHubClient) CreateIssue(ctx context.Context, cwd, title, body string, labels, assignees []string) (IssueItem, error) {
	args := []string{"issue", "create", "--title", title, "--body", body}
	args = appendFlagValues(args, "--label", labels)
	args = appendFlagValues(args, "--assignee", assignees)
	out, err := g.runGH(ctx, cwd, args...)
	if err != nil {
		return IssueItem{}, err
	}
	issueURL := strings.TrimSpace(string(out))
	host, scope, key, _ := ParseIssueURL(issueURL)
	return IssueItem{Host: host, Scope: scope, Key: key, URL: issueURL, Title: title, Body: body, State: "open"}, nil
}

func (g *GitHubClient) UpdateIssue(ctx context.Context, cwd, keyOrURL string, in UpdateIssueInput) (IssueItem, error) {
	if in.Empty() {
		return IssueItem{}, fmt.Errorf("specify an issue change")
	}
	ghCtx := withGitHubRemote(ctx, remoteForIssueRef(keyOrURL))
	ref, err := validateGitHubIssueRef(keyOrURL)
	if err != nil {
		return IssueItem{}, err
	}
	args := []string{"issue", "edit"}
	if in.Title != nil {
		args = append(args, "--title", *in.Title)
	}
	if in.Body != nil {
		args = append(args, "--body", *in.Body)
	}
	if in.Labels != nil || in.Assignees != nil {
		current, err := g.ReadIssue(ghCtx, cwd, ref)
		if err != nil {
			return IssueItem{}, err
		}
		if in.Labels != nil {
			addLabels, removeLabels := diffStringSet(current.Labels, *in.Labels, false)
			args = appendFlagValues(args, "--add-label", addLabels)
			args = appendFlagValues(args, "--remove-label", removeLabels)
		}
		if in.Assignees != nil {
			addAssignees, removeAssignees := diffStringSet(current.Assignees, *in.Assignees, true)
			args = appendFlagValues(args, "--add-assignee", addAssignees)
			args = appendFlagValues(args, "--remove-assignee", removeAssignees)
		}
	}
	if len(args) > 2 {
		args = append(args, "--", ref)
		if _, err := g.runGH(ghCtx, cwd, args...); err != nil {
			return IssueItem{}, err
		}
	}
	return g.ReadIssue(ghCtx, cwd, ref)
}

func diffStringSet(current, desired []string, trimAt bool) (add, remove []string) {
	normalize := func(s string) string {
		s = strings.TrimSpace(s)
		if trimAt {
			s = strings.TrimPrefix(s, "@")
		}
		return s
	}
	want := make([]string, 0, len(desired))
	for _, d := range desired {
		if n := normalize(d); n != "" && !slices.ContainsFunc(want, func(x string) bool { return strings.EqualFold(x, n) }) {
			want = append(want, n)
		}
	}
	have := make([]string, 0, len(current))
	for _, c := range current {
		if n := normalize(c); n != "" {
			have = append(have, n)
		}
	}
	for _, w := range want {
		if !slices.ContainsFunc(have, func(h string) bool { return strings.EqualFold(h, w) }) {
			add = append(add, w)
		}
	}
	for _, h := range have {
		if !slices.ContainsFunc(want, func(w string) bool { return strings.EqualFold(w, h) }) {
			remove = append(remove, h)
		}
	}
	return add, remove
}

func (g *GitHubClient) CommentIssue(ctx context.Context, cwd, keyOrURL, body string, internal bool) (IssueItem, error) {
	ghCtx := withGitHubRemote(ctx, remoteForIssueRef(keyOrURL))
	if internal {
		return IssueItem{}, unsupported(KindGitHub, "internal-only issue comments")
	}
	ref, err := validateGitHubIssueRef(keyOrURL)
	if err != nil {
		return IssueItem{}, err
	}
	if _, err := g.runGH(ghCtx, cwd, "issue", "comment", "--body", body, "--", ref); err != nil {
		return IssueItem{}, err
	}
	return g.ReadIssue(ghCtx, cwd, ref)
}

func (g *GitHubClient) SetIssueState(ctx context.Context, cwd, keyOrURL, state string) (IssueItem, error) {
	ghCtx := withGitHubRemote(ctx, remoteForIssueRef(keyOrURL))
	ref, err := validateGitHubIssueRef(keyOrURL)
	if err != nil {
		return IssueItem{}, err
	}
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "closed", "close":
		if _, err := g.runGH(ghCtx, cwd, "issue", "close", "--", ref); err != nil {
			return IssueItem{}, err
		}
	case "open", "reopen":
		if _, err := g.runGH(ghCtx, cwd, "issue", "reopen", "--", ref); err != nil {
			return IssueItem{}, err
		}
	default:
		return IssueItem{}, fmt.Errorf("unsupported GitHub issue state %q (expected open or closed)", state)
	}
	return g.ReadIssue(ghCtx, cwd, ref)
}
