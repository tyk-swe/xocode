package forge

import (
	"fmt"
	"net/url"
	"strings"
)

type Kind string

const (
	KindGitHub      Kind = "github"
	KindGitLab      Kind = "gitlab"
	KindBitbucket   Kind = "bitbucket"
	KindAzureDevOps Kind = "azure-devops"
	KindForgejo     Kind = "forgejo"
	KindLinear      Kind = "linear"
	KindJira        Kind = "jira"
)

func (k Kind) Name() string {
	switch k {
	case KindGitHub:
		return "GitHub"
	case KindGitLab:
		return "GitLab"
	case KindBitbucket:
		return "Bitbucket"
	case KindAzureDevOps:
		return "Azure DevOps"
	case KindForgejo:
		return "Forgejo"
	case KindLinear:
		return "Linear"
	case KindJira:
		return "Jira"
	default:
		return "this host"
	}
}

type Remote struct {
	Kind       Kind
	Host       string
	Repository string
	WebURL     string
}

func knownKind(host string) Kind {
	h := strings.ToLower(host)
	switch {
	case h == "github.com":
		return KindGitHub
	case h == "gitlab.com":
		return KindGitLab
	case h == bitbucketHost || h == "ssh.bitbucket.org":
		return KindBitbucket
	case h == "dev.azure.com" || h == "ssh.dev.azure.com" || strings.HasSuffix(h, ".visualstudio.com"):
		return KindAzureDevOps
	case h == "codeberg.org":
		return KindForgejo
	default:
		return ""
	}
}

func ParseRemote(raw string) (Remote, error) {
	scheme, host, path, err := splitRemote(strings.TrimSpace(raw))
	if err != nil {
		return Remote{}, err
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	if strings.HasPrefix(path, "v3/") && (strings.EqualFold(host, "ssh.dev.azure.com") || strings.HasSuffix(strings.ToLower(host), "visualstudio.com")) {
		parts := strings.Split(strings.TrimPrefix(path, "v3/"), "/")
		if len(parts) != 3 {
			return Remote{}, fmt.Errorf("unrecognized Azure DevOps remote %q", raw)
		}
		return Remote{Kind: KindAzureDevOps, Host: "dev.azure.com", Repository: strings.Join(parts, "/"), WebURL: "https://dev.azure.com"}, nil
	}
	if prefix, repo, ok := strings.Cut(path, "/_git/"); ok {
		return Remote{Kind: KindAzureDevOps, Host: host, Repository: azureRemoteRepo(host, prefix, repo), WebURL: scheme + "://" + host}, nil
	}
	if repo, ok := strings.CutPrefix(path, "_git/"); ok && strings.HasSuffix(strings.ToLower(host), ".visualstudio.com") && repo != "" && !strings.Contains(repo, "/") {
		return Remote{Kind: KindAzureDevOps, Host: host, Repository: repo + "/" + repo, WebURL: scheme + "://" + host}, nil
	}
	if strings.Count(path, "/") < 1 {
		return Remote{}, fmt.Errorf("remote %q has no owner/repository path", raw)
	}
	if strings.EqualFold(host, "ssh.bitbucket.org") {
		return Remote{Kind: KindBitbucket, Host: bitbucketHost, Repository: path, WebURL: "https://" + bitbucketHost}, nil
	}
	return Remote{Kind: knownKind(host), Host: host, Repository: path, WebURL: scheme + "://" + host}, nil
}

func azureRemoteRepo(host, prefix, repo string) string {
	trimmedPrefix := strings.Trim(prefix, "/")
	trimmedRepo := strings.Trim(repo, "/")
	if strings.EqualFold(host, "dev.azure.com") && trimmedRepo != "" && !strings.Contains(trimmedRepo, "/") {
		parts := strings.Split(trimmedPrefix, "/")
		if len(parts) == 2 && strings.EqualFold(parts[1], "DefaultCollection") {
			return parts[0] + "/" + trimmedRepo + "/" + trimmedRepo
		}
		if len(parts) == 1 && parts[0] != "" {
			return parts[0] + "/" + trimmedRepo + "/" + trimmedRepo
		}
	}
	if strings.HasSuffix(strings.ToLower(host), ".visualstudio.com") && trimmedRepo != "" && !strings.Contains(trimmedRepo, "/") {
		if trimmedPrefix == "" || strings.EqualFold(trimmedPrefix, "DefaultCollection") {
			return trimmedRepo + "/" + trimmedRepo
		}
	}
	if trimmedPrefix == "" {
		return trimmedRepo
	}
	return trimmedPrefix + "/" + trimmedRepo
}

func splitRemote(raw string) (scheme, host, path string, err error) {
	if strings.Contains(raw, "://") {
		u, perr := url.Parse(raw)
		if perr != nil || u.Host == "" {
			return "", "", "", fmt.Errorf("invalid remote URL %q", raw)
		}
		switch u.Scheme {
		case "http", "https":
			return u.Scheme, u.Host, u.Path, nil
		default:
			return "https", u.Hostname(), u.Path, nil
		}
	}
	userHost, p, ok := strings.Cut(raw, ":")
	if !ok || p == "" {
		return "", "", "", fmt.Errorf("invalid remote URL %q", raw)
	}
	_, h, found := strings.Cut(userHost, "@")
	if !found {
		h = userHost
	}
	return "https", h, p, nil
}
