package forge

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
)

var (
	trackerKeyPattern   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*-[1-9][0-9]*$`)
	trackerScopePattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	jiraSiteName        = regexp.MustCompile(`^[A-Za-z0-9-]+$`)
)

var issueStateAliases = map[string]bool{"open": true, "reopen": true, "closed": false, "close": false}

type IssueTracker interface {
	ListIssues(ctx context.Context, cwd, state, query string, limit int) ([]IssueItem, error)
	ReadIssue(ctx context.Context, cwd, keyOrURL string) (IssueItem, error)
	CreateIssue(ctx context.Context, cwd, title, body string, labels, assignees []string) (IssueItem, error)
	CommentIssue(ctx context.Context, cwd, keyOrURL, body string, internal bool) (IssueItem, error)
	SetIssueState(ctx context.Context, cwd, keyOrURL, state string) (IssueItem, error)
}

type Tracker interface {
	IssueTracker
	Verify(ctx context.Context) error
}

func trackerScope(kind, scope string) (string, error) {
	key := strings.ToUpper(strings.TrimSpace(scope))
	if !trackerScopePattern.MatchString(key) {
		return "", fmt.Errorf("%q is not a %s key like ENG", scope, kind)
	}
	return key, nil
}

func LinearTracker(team string) (domain.IssueTracker, error) {
	key, err := trackerScope("Linear team", team)
	if err != nil {
		return domain.IssueTracker{}, err
	}
	return domain.IssueTracker{Kind: domain.IssueTrackerLinear, Scope: key}, nil
}

func jiraSiteURL(site string) string {
	switch {
	case jiraSiteName.MatchString(site):
		return "https://" + site + ".atlassian.net"
	case strings.Contains(site, "://"):
		return site
	default:
		return "https://" + site
	}
}

func jiraSite(raw string) (*url.URL, error) {
	u, err := url.Parse(jiraSiteURL(strings.TrimSpace(raw)))
	if err != nil || u.Scheme != "https" || !strings.Contains(u.Hostname(), ".") || u.User != nil {
		return nil, fmt.Errorf("%q is not a Jira Cloud site like your-team.atlassian.net", raw)
	}
	return &url.URL{Scheme: u.Scheme, Host: strings.ToLower(u.Host)}, nil
}

func JiraTracker(site, project, email string) (domain.IssueTracker, error) {
	origin, err := jiraSite(site)
	if err != nil {
		return domain.IssueTracker{}, err
	}
	key, err := trackerScope("Jira project", project)
	if err != nil {
		return domain.IssueTracker{}, err
	}
	if !strings.Contains(email, "@") {
		return domain.IssueTracker{}, fmt.Errorf("%q is not the email address of a Jira account", email)
	}
	return domain.IssueTracker{Kind: domain.IssueTrackerJira, Scope: key, Site: origin.String(), Email: strings.TrimSpace(email)}, nil
}

func NewTracker(httpClient *http.Client, tracker domain.IssueTracker, token string) (Tracker, error) {
	switch tracker.Kind {
	case domain.IssueTrackerLinear:
		return newLinearClient(httpClient, linearAPI, tracker.Scope, token), nil
	case domain.IssueTrackerJira:
		site, err := jiraSite(tracker.Site)
		if err != nil {
			return nil, err
		}
		return newJiraClient(httpClient, site, tracker.Scope, tracker.Email, token), nil
	default:
		return nil, fmt.Errorf("unknown issue tracker %q", tracker.Kind)
	}
}

func trackerURLKey(host string, parts []string) string {
	switch {
	case strings.EqualFold(host, linearHost) && len(parts) >= 3 && parts[1] == "issue":
		return parts[2]
	case len(parts) == 2 && parts[0] == "browse":
		return parts[1]
	default:
		return ""
	}
}

func ParseTrackerIssueURL(rawURL string) (host, scope, key string, err error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return "", "", "", fmt.Errorf("invalid issue URL %q", rawURL)
	}
	candidate := trackerURLKey(u.Host, strings.Split(strings.Trim(u.Path, "/"), "/"))
	if !trackerKeyPattern.MatchString(candidate) {
		return "", "", "", fmt.Errorf("URL %q is not a Linear or Jira issue", rawURL)
	}
	key = strings.ToUpper(candidate)
	scope, _, _ = strings.Cut(key, "-")
	return strings.ToLower(u.Host), scope, key, nil
}
