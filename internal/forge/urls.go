package forge

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

type pullRequestShape struct {
	kind   Kind
	marker []string
}

var pullRequestShapes = []pullRequestShape{
	{KindGitLab, []string{"-", "merge_requests"}},
	{KindAzureDevOps, []string{"pullrequest"}},
	{KindBitbucket, []string{"pull-requests"}},
	{KindForgejo, []string{"pulls"}},
	{KindGitHub, []string{"pull"}},
}

func ParsePullRequestURL(rawURL string) (PullRequestIdentity, error) {
	id, _, err := parsePullRequestURL(rawURL)
	return id, err
}

func parsePullRequestURL(rawURL string) (PullRequestIdentity, Kind, error) {
	u, err := parseWebURL(rawURL)
	if err != nil {
		return PullRequestIdentity{}, "", fmt.Errorf("invalid pull request URL %q: %w", rawURL, err)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	for _, shape := range pullRequestShapes {
		at := markerIndex(parts, shape.marker)
		if at < 2 || at+len(shape.marker) >= len(parts) {
			continue
		}
		num, err := strconv.Atoi(parts[at+len(shape.marker)])
		if err != nil || num <= 0 {
			return PullRequestIdentity{}, "", fmt.Errorf("invalid pull request number in %q", rawURL)
		}
		repo := parts[:at]
		if shape.kind == KindAzureDevOps {
			gitAt := slices.Index(repo, "_git")
			if gitAt < 0 || gitAt != len(repo)-2 {
				continue
			}
			if gitAt == 0 && !strings.HasSuffix(strings.ToLower(u.Host), ".visualstudio.com") {
				continue
			}
			prefix := strings.Join(repo[:gitAt], "/")
			repo = strings.Split(azureRemoteRepo(u.Host, prefix, repo[gitAt+1]), "/")
		}
		if shape.kind == KindGitHub && len(repo) != 2 {
			continue
		}
		kind := shape.kind
		if kind == KindForgejo && knownKind(u.Host) == KindGitHub {
			kind = KindGitHub
		}
		prefix := u.Scheme + "://" + u.Host + "/" + strings.Join(parts[:at], "/")
		return PullRequestIdentity{
			Host:       u.Host,
			Repository: strings.Join(repo, "/"),
			Number:     num,
			URL:        prefix + "/" + pullRequestPath(kind, num),
		}, kind, nil
	}
	return PullRequestIdentity{}, "", fmt.Errorf("URL %q is not a pull request", rawURL)
}

func PullRequestRef(rawURL string, number int) string {
	if _, kind, err := parsePullRequestURL(rawURL); err == nil && kind == KindGitLab {
		return "!" + strconv.Itoa(number)
	}
	return "#" + strconv.Itoa(number)
}

func pullRequestPath(kind Kind, number int) string {
	switch kind {
	case KindGitLab:
		return "-/merge_requests/" + strconv.Itoa(number)
	case KindAzureDevOps:
		return "pullrequest/" + strconv.Itoa(number)
	case KindBitbucket:
		return "pull-requests/" + strconv.Itoa(number)
	case KindForgejo:
		return "pulls/" + strconv.Itoa(number)
	default:
		return "pull/" + strconv.Itoa(number)
	}
}

func markerIndex(parts, marker []string) int {
	for i := len(parts) - len(marker); i >= 0; i-- {
		if slices.Equal(parts[i:i+len(marker)], marker) {
			return i
		}
	}
	return -1
}

func issueKind(host, rawURL string) Kind {
	if strings.Contains(rawURL, "/_workitems/edit/") {
		return KindAzureDevOps
	}
	return knownKind(host)
}

func ParseIssueURL(rawURL string) (host, scope, key string, err error) {
	u, err := parseWebURL(rawURL)
	if err != nil {
		return "", "", "", fmt.Errorf("invalid issue URL %q: %w", rawURL, err)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	for _, marker := range [][]string{{"-", "issues"}, {"-", "work_items"}, {"_workitems", "edit"}, {"issues"}} {
		at := markerIndex(parts, marker)
		if at < 1 || at+len(marker) >= len(parts) {
			continue
		}
		if _, err := strconv.Atoi(parts[at+len(marker)]); err != nil {
			continue
		}
		return u.Host, strings.Join(parts[:at], "/"), parts[at+len(marker)], nil
	}
	return "", "", "", fmt.Errorf("URL %q is not an issue", rawURL)
}
