package forge

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

const probeTimeout = 5 * time.Second

type Router struct {
	github      Client
	http        *http.Client
	credentials CredentialLookup

	mu    sync.Mutex
	kinds map[string]Kind
}

func NewRouter(github Client, httpClient *http.Client, credentials CredentialLookup) *Router {
	return &Router{github: github, http: httpClient, credentials: credentials, kinds: map[string]Kind{}}
}

func (r *Router) detect(ctx context.Context, remote Remote) Remote {
	if remote.Kind != "" {
		return remote
	}
	r.mu.Lock()
	kind, cached := r.kinds[remote.WebURL]
	r.mu.Unlock()
	if !cached {
		var definite bool
		kind, definite = r.probe(ctx, remote.WebURL)
		if definite {
			r.mu.Lock()
			r.kinds[remote.WebURL] = kind
			r.mu.Unlock()
		}
	}
	remote.Kind = kind
	return remote
}

func (r *Router) probe(ctx context.Context, webURL string) (Kind, bool) {
	get := func(path string) (*http.Response, []byte, error) {
		probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, webURL+path, nil)
		if err != nil {
			return nil, nil, err
		}
		resp, err := r.http.Do(req)
		if err != nil {
			return nil, nil, err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		return resp, body, err
	}
	gitlab, _, err := get("/api/v4/version")
	if err != nil {
		return KindGitHub, false
	}
	if gitlab.Header.Get("X-Gitlab-Meta") != "" {
		return KindGitLab, true
	}
	forgejo, body, forgejoErr := get("/api/v1/version")
	var version struct {
		Version string `json:"version"`
	}
	if forgejoErr == nil && forgejo.StatusCode == http.StatusOK && json.Unmarshal(body, &version) == nil && version.Version != "" {
		return KindForgejo, true
	}
	return KindGitHub, forgejoErr == nil
}

func (r *Router) cwdRemote(ctx context.Context, cwd string) (Remote, error) {
	raw, err := originRemote(ctx, cwd)
	if err != nil {
		return Remote{}, err
	}
	remote, err := ParseRemote(raw)
	if err != nil {
		return Remote{}, err
	}
	return r.detect(ctx, remote), nil
}

func webOrigin(rawURL string) (string, string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return "", "", fmt.Errorf("invalid URL %q", rawURL)
	}
	return u.Scheme + "://" + u.Host, u.Host, nil
}

func (r *Router) prRemote(ctx context.Context, cwd string, target PullRequestIdentity) (Remote, PullRequestIdentity, error) {
	if target.URL != "" {
		id, kind, err := parsePullRequestURL(target.URL)
		if err != nil {
			return Remote{}, target, err
		}
		origin, host, err := webOrigin(id.URL)
		if err != nil {
			return Remote{}, target, err
		}
		return Remote{Kind: kind, Host: host, Repository: id.Repository, WebURL: origin}, id, nil
	}
	origin, err := r.cwdRemote(ctx, cwd)
	if err != nil {
		origin = Remote{Kind: KindGitHub}
	}
	remote := origin
	if target.Host != "" && !strings.EqualFold(target.Host, origin.Host) {
		remote = r.detect(ctx, Remote{Kind: knownKind(target.Host), Host: target.Host, WebURL: "https://" + target.Host})
	}
	remote.Repository = cmp.Or(target.Repository, origin.Repository)
	if remote.Kind != KindGitHub && remote.Repository == "" {
		return Remote{}, target, errors.New("pass the pull request's url, or its repository and number")
	}
	return remote, PullRequestIdentity{Host: remote.Host, Repository: remote.Repository, Number: target.Number}, nil
}

func gitHubTarget(target PullRequestIdentity, originHost string) PullRequestIdentity {
	if target.URL != "" || target.Repository == "" || target.Number <= 0 {
		return target
	}
	host := cmp.Or(target.Host, originHost, "github.com")
	return PullRequestIdentity{Host: host, Repository: target.Repository, Number: target.Number, URL: fmt.Sprintf("https://%s/%s/pull/%d", host, target.Repository, target.Number)}
}

func (r *Router) issueRemote(ctx context.Context, cwd, keyOrURL string) (Remote, error) {
	host, scope, _, err := ParseIssueURL(keyOrURL)
	if err != nil {
		return r.cwdRemote(ctx, cwd)
	}
	origin, _, err := webOrigin(keyOrURL)
	if err != nil {
		return Remote{}, err
	}
	return r.detect(ctx, Remote{Kind: knownKind(host), Host: host, Repository: scope, WebURL: origin}), nil
}

func (r *Router) client(ctx context.Context, cwd string, remote Remote) (Client, error) {
	switch remote.Kind {
	case KindGitHub:
		return r.github, nil
	case KindGitLab:
		cred, err := r.credentials(ctx, cwd, remote)
		if err != nil {
			return nil, credentialHelp(remote, err)
		}
		return newGitLabClient(r.http, remote, cred), nil
	default:
		return nil, unsupported(remote.Kind, "pull requests or issues in xocode yet")
	}
}

func credentialHelp(remote Remote, err error) error {
	if !errors.Is(err, ErrNoCredential) {
		return err
	}
	return fmt.Errorf("no %s credentials for %s. Set GITLAB_HOST and GITLAB_TOKEN as for glab, or let git's credential helper keep a personal access token for this host by pushing over HTTPS once", remote.Kind.Name(), remote.Host)
}

func (r *Router) forPR(ctx context.Context, cwd string, target PullRequestIdentity) (Client, PullRequestIdentity, error) {
	remote, id, err := r.prRemote(ctx, cwd, target)
	if err != nil {
		return nil, target, err
	}
	if remote.Kind == KindGitHub {
		return r.github, gitHubTarget(target, remote.Host), nil
	}
	c, err := r.client(ctx, cwd, remote)
	return c, id, err
}

func (r *Router) forCwd(ctx context.Context, cwd string) (Client, error) {
	remote, err := r.cwdRemote(ctx, cwd)
	if err != nil {
		return r.github, nil
	}
	return r.client(ctx, cwd, remote)
}

func (r *Router) forIssue(ctx context.Context, cwd, keyOrURL string) (Client, error) {
	remote, err := r.issueRemote(ctx, cwd, keyOrURL)
	if err != nil {
		return r.github, nil
	}
	return r.client(ctx, cwd, remote)
}

func (r *Router) Available(ctx context.Context, cwd string) bool {
	remote, err := r.cwdRemote(ctx, cwd)
	if err != nil || remote.Kind == KindGitHub {
		return r.github.Available(ctx, "")
	}
	return remote.Kind == KindGitLab
}

func (r *Router) ReadPR(ctx context.Context, cwd string, target PullRequestIdentity, include []string) (PullRequestReadResult, error) {
	c, id, err := r.forPR(ctx, cwd, target)
	if err != nil {
		return PullRequestReadResult{}, err
	}
	return c.ReadPR(ctx, cwd, id, include)
}

func (r *Router) ReadPRs(ctx context.Context, cwd string, batch PullRequestBatch) ([]PullRequestReadResult, error) {
	remote, _, err := r.prRemote(ctx, cwd, batch.PullRequestIdentity)
	if err != nil {
		return nil, err
	}
	if remote.Repository == "" {
		return nil, errors.New("no repository to read pull requests from")
	}
	c, err := r.client(ctx, cwd, remote)
	if err != nil {
		return nil, err
	}
	repository := PullRequestIdentity{Host: remote.Host, Repository: remote.Repository}
	return c.ReadPRs(ctx, cwd, PullRequestBatch{PullRequestIdentity: repository, Numbers: batch.Numbers, HeadBranches: batch.HeadBranches})
}

func (r *Router) ListPRs(ctx context.Context, cwd, state, query string, limit int) ([]PullRequestSummary, error) {
	c, err := r.forCwd(ctx, cwd)
	if err != nil {
		return nil, err
	}
	return c.ListPRs(ctx, cwd, state, query, limit)
}

func (r *Router) CreatePR(ctx context.Context, in CreatePRInput) (PullRequestIdentity, bool, error) {
	c, err := r.forCwd(ctx, in.Cwd)
	if err != nil {
		return PullRequestIdentity{}, false, err
	}
	return c.CreatePR(ctx, in)
}

func (r *Router) UpdatePR(ctx context.Context, in UpdatePRInput) (PullRequestIdentity, error) {
	c, id, err := r.forPR(ctx, in.Cwd, in.Target)
	if err != nil {
		return PullRequestIdentity{}, err
	}
	in.Target = id
	return c.UpdatePR(ctx, in)
}

func (r *Router) RespondPR(ctx context.Context, cwd string, target PullRequestIdentity, reviewThreadID, body string, resolved *bool) (bool, *bool, error) {
	c, id, err := r.forPR(ctx, cwd, target)
	if err != nil {
		return false, nil, err
	}
	return c.RespondPR(ctx, cwd, id, reviewThreadID, body, resolved)
}

func (r *Router) ReviewPR(ctx context.Context, in ReviewPRInput) (PullRequestIdentity, error) {
	c, id, err := r.forPR(ctx, in.Cwd, in.Target)
	if err != nil {
		return PullRequestIdentity{}, err
	}
	in.Target = id
	return c.ReviewPR(ctx, in)
}

func (r *Router) MergePR(ctx context.Context, in MergePRInput) (PullRequestIdentity, *domain.PullRequestState, error) {
	c, id, err := r.forPR(ctx, in.Cwd, in.Target)
	if err != nil {
		return PullRequestIdentity{}, nil, err
	}
	in.Target = id
	return c.MergePR(ctx, in)
}

func (r *Router) CILogs(ctx context.Context, cwd string, target PullRequestIdentity, check string, tailLines int) ([]CheckLogEntry, error) {
	c, id, err := r.forPR(ctx, cwd, target)
	if err != nil {
		return nil, err
	}
	return c.CILogs(ctx, cwd, id, check, tailLines)
}

func (r *Router) CIRerun(ctx context.Context, cwd string, target PullRequestIdentity, check string) ([]RerunCheckEntry, error) {
	c, id, err := r.forPR(ctx, cwd, target)
	if err != nil {
		return nil, err
	}
	return c.CIRerun(ctx, cwd, id, check)
}

func (r *Router) ListIssues(ctx context.Context, cwd, state, query string, limit int) ([]IssueItem, error) {
	c, err := r.forCwd(ctx, cwd)
	if err != nil {
		return nil, err
	}
	return c.ListIssues(ctx, cwd, state, query, limit)
}

func (r *Router) ReadIssue(ctx context.Context, cwd, keyOrURL string) (IssueItem, error) {
	c, err := r.forIssue(ctx, cwd, keyOrURL)
	if err != nil {
		return IssueItem{}, err
	}
	return c.ReadIssue(ctx, cwd, keyOrURL)
}

func (r *Router) CreateIssue(ctx context.Context, cwd, title, body string, labels, assignees []string) (IssueItem, error) {
	c, err := r.forCwd(ctx, cwd)
	if err != nil {
		return IssueItem{}, err
	}
	return c.CreateIssue(ctx, cwd, title, body, labels, assignees)
}

func (r *Router) CommentIssue(ctx context.Context, cwd, keyOrURL, body string, internal bool) (IssueItem, error) {
	c, err := r.forIssue(ctx, cwd, keyOrURL)
	if err != nil {
		return IssueItem{}, err
	}
	return c.CommentIssue(ctx, cwd, keyOrURL, body, internal)
}

func (r *Router) SetIssueState(ctx context.Context, cwd, keyOrURL, state string) (IssueItem, error) {
	c, err := r.forIssue(ctx, cwd, keyOrURL)
	if err != nil {
		return IssueItem{}, err
	}
	return c.SetIssueState(ctx, cwd, keyOrURL, state)
}
