package forge

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

const probeTimeout = 5 * time.Second

type RouterOption func(*Router)

func WithTrustedOrigins(origins ...string) RouterOption {
	return func(r *Router) {
		for _, raw := range origins {
			if origin, err := normalizeConfiguredOrigin(raw); err == nil {
				r.trustedOrigins[origin] = struct{}{}
			}
		}
	}
}

func WithGetenv(getenv func(string) string) RouterOption {
	return func(r *Router) {
		if getenv != nil {
			r.getenv = getenv
		}
	}
}

func withLookupIP(lookup ipLookupFunc) RouterOption {
	return func(r *Router) {
		if lookup != nil {
			r.lookupIP = lookup
		}
	}
}

type Router struct {
	github         Client
	http           *http.Client
	credentials    CredentialLookup
	limiter        *rateLimiter
	getenv         func(string) string
	lookupIP       ipLookupFunc
	trustedOrigins map[string]struct{}

	mu    sync.Mutex
	kinds map[string]Kind
}

func NewRouter(github Client, httpClient *http.Client, credentials CredentialLookup, opts ...RouterOption) *Router {
	r := &Router{
		github:         github,
		http:           httpClient,
		credentials:    credentials,
		limiter:        newRateLimiter(),
		getenv:         os.Getenv,
		lookupIP:       net.DefaultResolver.LookupNetIP,
		trustedOrigins: map[string]struct{}{},
		kinds:          map[string]Kind{},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	if r.http == nil {
		origins := ConfiguredForgeOrigins(r.getenv)
		for origin := range r.trustedOrigins {
			origins = append(origins, origin)
		}
		r.http = NewHTTPClient(origins...)
	}
	return r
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
	detectCtx := ctx
	if origin, err := normalizeOrigin(remote.WebURL); err == nil {
		detectCtx = withTrustedOrigin(ctx, origin)
	}
	return r.detect(detectCtx, remote), nil
}

func webOrigin(rawURL string) (string, string, error) {
	u, err := parseWebURL(rawURL)
	if err != nil {
		return "", "", err
	}
	return u.Scheme + "://" + u.Host, u.Host, nil
}

func (r *Router) configuredOriginMatches(ctx context.Context, cwd, canonical string) bool {
	if _, ok := r.trustedOrigins[canonical]; ok {
		return true
	}
	for _, origin := range ConfiguredForgeOrigins(r.getenv) {
		if origin == canonical {
			return true
		}
	}
	raw, err := originRemote(ctx, cwd)
	if err != nil {
		return false
	}
	remote, err := ParseRemote(raw)
	if err != nil {
		return false
	}
	repoOrigin, err := normalizeOrigin(remote.WebURL)
	return err == nil && repoOrigin == canonical
}

func (r *Router) validateOrigin(ctx context.Context, cwd, rawOrigin string) (string, bool, error) {
	u, err := parseWebURL(rawOrigin)
	if err != nil {
		return "", false, err
	}
	canonical := canonicalOrigin(u)
	if r.configuredOriginMatches(ctx, cwd, canonical) {
		return canonical, true, nil
	}
	if u.Scheme != "https" {
		return "", false, fmt.Errorf("%w: refusing non-HTTPS forge origin %q", ErrInvalidOrigin, canonical)
	}
	if err := validatePublicHost(ctx, u.Hostname(), r.lookupIP); err != nil {
		return "", false, err
	}
	return canonical, false, nil
}

func (r *Router) prRemote(ctx context.Context, cwd string, target PullRequestIdentity) (Remote, PullRequestIdentity, string, error) {
	if target.URL != "" {
		id, kind, err := parsePullRequestURL(target.URL)
		if err != nil {
			return Remote{}, target, "", err
		}
		origin, host, err := webOrigin(id.URL)
		if err != nil {
			return Remote{}, target, "", err
		}
		canonical, trusted, err := r.validateOrigin(ctx, cwd, origin)
		if err != nil {
			return Remote{}, target, "", err
		}
		trustedOrigin := ""
		if trusted {
			trustedOrigin = canonical
		}
		return Remote{Kind: kind, Host: host, Repository: id.Repository, WebURL: origin}, id, trustedOrigin, nil
	}
	origin, err := r.cwdRemote(ctx, cwd)
	hasOrigin := err == nil
	if !hasOrigin {
		origin = Remote{Kind: KindGitHub}
	}
	remote := origin
	trustedOrigin := ""
	if hasOrigin {
		if canonical, normErr := normalizeOrigin(origin.WebURL); normErr == nil {
			trustedOrigin = canonical
		}
	}
	if target.Host != "" && !strings.EqualFold(target.Host, origin.Host) {
		if err := validateHost(target.Host); err != nil {
			return Remote{}, target, "", fmt.Errorf("%w: invalid host %q: %v", ErrInvalidOrigin, target.Host, err)
		}
		webURL := "https://" + target.Host
		canonical, trusted, err := r.validateOrigin(ctx, cwd, webURL)
		if err != nil {
			return Remote{}, target, "", err
		}
		trustedOrigin = ""
		detectCtx := ctx
		if trusted {
			trustedOrigin = canonical
			detectCtx = withTrustedOrigin(ctx, canonical)
		}
		remote = r.detect(detectCtx, Remote{Kind: knownKind(target.Host), Host: target.Host, WebURL: webURL})
	}
	remote.Repository = cmp.Or(target.Repository, origin.Repository)
	if remote.Kind != KindGitHub && remote.Repository == "" {
		return Remote{}, target, "", errors.New("pass the pull request's url, or its repository and number")
	}
	return remote, PullRequestIdentity{Host: remote.Host, Repository: remote.Repository, Number: target.Number}, trustedOrigin, nil
}

func gitHubTarget(target PullRequestIdentity, originHost string) PullRequestIdentity {
	if target.URL != "" || target.Repository == "" || target.Number <= 0 {
		return target
	}
	host := cmp.Or(target.Host, originHost, "github.com")
	return PullRequestIdentity{Host: host, Repository: target.Repository, Number: target.Number, URL: fmt.Sprintf("https://%s/%s/pull/%d", host, target.Repository, target.Number)}
}

func (r *Router) issueRemote(ctx context.Context, cwd, keyOrURL string) (Remote, string, error) {
	trimmed := strings.TrimSpace(keyOrURL)
	host, scope, _, err := ParseIssueURL(trimmed)
	if err != nil {
		if looksLikeURL(trimmed) {
			return Remote{}, "", err
		}
		remote, cwdErr := r.cwdRemote(ctx, cwd)
		if cwdErr != nil {
			return Remote{}, "", cwdErr
		}
		trustedOrigin, _ := normalizeOrigin(remote.WebURL)
		return remote, trustedOrigin, nil
	}
	origin, _, err := webOrigin(trimmed)
	if err != nil {
		return Remote{}, "", err
	}
	canonical, trusted, err := r.validateOrigin(ctx, cwd, origin)
	if err != nil {
		return Remote{}, "", err
	}
	trustedOrigin := ""
	detectCtx := ctx
	if trusted {
		trustedOrigin = canonical
		detectCtx = withTrustedOrigin(ctx, canonical)
	}
	return r.detect(detectCtx, Remote{Kind: issueKind(host, trimmed), Host: host, Repository: scope, WebURL: origin}), trustedOrigin, nil
}

func (r *Router) client(ctx context.Context, cwd string, remote Remote, trustedOrigin string) (Client, error) {
	if remote.Kind == KindGitHub {
		return r.github, nil
	}
	if remote.Kind == KindBitbucket && !strings.EqualFold(remote.Host, bitbucketHost) {
		return nil, unsupported(remote.Kind, "Bitbucket Data Center in xocode yet, only Bitbucket Cloud")
	}
	cred, err := r.credentials(ctx, cwd, remote)
	if err != nil {
		return nil, credentialHelp(remote, err)
	}
	switch remote.Kind {
	case KindBitbucket:
		c := newBitbucketClientWithLimiter(r.http, remote, cred, r.limiter)
		c.api.trustedOrigin = trustedOrigin
		return c, nil
	case KindForgejo:
		c := newForgejoClient(r.http, remote, cred)
		c.api.limiter = r.limiter
		c.api.trustedOrigin = trustedOrigin
		return c, nil
	case KindAzureDevOps:
		c := newAzureClient(r.http, remote, cred)
		c.api.limiter = r.limiter
		c.api.trustedOrigin = trustedOrigin
		return c, nil
	default:
		c := newGitLabClient(r.http, remote, cred)
		c.api.limiter = r.limiter
		c.api.trustedOrigin = trustedOrigin
		return c, nil
	}
}

var envCredentialHelp = map[Kind]string{
	KindGitHub:      "Set GH_TOKEN (and GH_HOST for GitHub Enterprise) or run gh auth login",
	KindGitLab:      "Set GITLAB_HOST and GITLAB_TOKEN as for glab",
	KindBitbucket:   "Set BITBUCKET_TOKEN to an API token or access token",
	KindForgejo:     "Set GITEA_INSTANCE_URL and GITEA_TOKEN as for gt",
	KindAzureDevOps: "Set AZURE_DEVOPS_EXT_PAT as for az devops",
}

func credentialHelp(remote Remote, err error) error {
	if !errors.Is(err, ErrNoCredential) {
		return err
	}
	return fmt.Errorf("no %s credentials for %s. %s, or let git's credential helper keep a token for this host by pushing over HTTPS once", remote.Kind.Name(), remote.Host, envCredentialHelp[remote.Kind])
}

func (r *Router) forPR(ctx context.Context, cwd string, target PullRequestIdentity) (Client, PullRequestIdentity, error) {
	remote, id, trustedOrigin, err := r.prRemote(ctx, cwd, target)
	if err != nil {
		return nil, target, err
	}
	if remote.Kind == KindGitHub {
		return r.github, gitHubTarget(target, remote.Host), nil
	}
	c, err := r.client(ctx, cwd, remote, trustedOrigin)
	return c, id, err
}

func (r *Router) forCwd(ctx context.Context, cwd string) (Client, error) {
	remote, err := r.cwdRemote(ctx, cwd)
	if err != nil {
		return r.github, nil
	}
	trustedOrigin, _ := normalizeOrigin(remote.WebURL)
	return r.client(ctx, cwd, remote, trustedOrigin)
}

func (r *Router) forIssue(ctx context.Context, cwd, keyOrURL string) (Client, error) {
	remote, trustedOrigin, err := r.issueRemote(ctx, cwd, keyOrURL)
	if err != nil {
		if errors.Is(err, ErrInvalidOrigin) {
			return nil, err
		}
		return r.github, nil
	}
	return r.client(ctx, cwd, remote, trustedOrigin)
}

func (r *Router) Available(ctx context.Context, cwd string) bool {
	remote, err := r.cwdRemote(ctx, cwd)
	if err != nil || remote.Kind == KindGitHub {
		return r.github.Available(ctx, "")
	}
	return true
}

func (r *Router) ReadPR(ctx context.Context, cwd string, target PullRequestIdentity, include []string) (PullRequestReadResult, error) {
	c, id, err := r.forPR(ctx, cwd, target)
	if err != nil {
		return PullRequestReadResult{}, err
	}
	return c.ReadPR(ctx, cwd, id, include)
}

func (r *Router) ReadPRs(ctx context.Context, cwd string, batch PullRequestBatch) ([]PullRequestReadResult, error) {
	remote, _, trustedOrigin, err := r.prRemote(ctx, cwd, batch.PullRequestIdentity)
	if err != nil {
		return nil, err
	}
	if remote.Repository == "" {
		return nil, errors.New("no repository to read pull requests from")
	}
	c, err := r.client(ctx, cwd, remote, trustedOrigin)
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

func (r *Router) CreatePR(ctx context.Context, in CreatePRInput) (CreatePRResult, bool, error) {
	c, err := r.forCwd(ctx, in.Cwd)
	if err != nil {
		return CreatePRResult{}, false, err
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

func (r *Router) UpdateIssue(ctx context.Context, cwd, keyOrURL string, in UpdateIssueInput) (IssueItem, error) {
	c, err := r.forIssue(ctx, cwd, keyOrURL)
	if err != nil {
		return IssueItem{}, err
	}
	return c.UpdateIssue(ctx, cwd, keyOrURL, in)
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
