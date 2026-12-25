package forge

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"

	"github.com/tyk-swe/xocode/internal/proc"
)

type Credential struct {
	Username string
	Secret   string
}

type CredentialLookup func(ctx context.Context, dir string, remote Remote) (Credential, error)

var ErrNoCredential = errors.New("no stored credential")

func HostCredentials(getenv func(string) string) CredentialLookup {
	return func(ctx context.Context, dir string, remote Remote) (Credential, error) {
		if token := envToken(getenv, remote); token != "" {
			return Credential{Secret: token}, nil
		}
		return gitCredential(ctx, dir, remote)
	}
}

func envToken(getenv func(string) string, remote Remote) string {
	switch remote.Kind {
	case KindGitHub:
		host := cmp.Or(strings.TrimSpace(getenv("GH_HOST")), "github.com")
		token := cmp.Or(getenv("GH_TOKEN"), getenv("GITHUB_TOKEN"))
		if !isGitHubComHost(host) {
			token = cmp.Or(getenv("GH_ENTERPRISE_TOKEN"), getenv("GITHUB_ENTERPRISE_TOKEN"), token)
		}
		return tokenForHost(remote, host, token)
	case KindGitLab:
		return tokenForHost(remote, cmp.Or(getenv("GITLAB_HOST"), "gitlab.com"), getenv("GITLAB_TOKEN"))
	case KindBitbucket:
		return tokenForHost(remote, "bitbucket.org", getenv("BITBUCKET_TOKEN"))
	case KindAzureDevOps:
		return tokenForHost(remote, "dev.azure.com", getenv("AZURE_DEVOPS_EXT_PAT"))
	case KindForgejo:
		return tokenForHost(remote, cmp.Or(getenv("GITEA_CLI_HOST"), getenv("GITEA_INSTANCE_URL")), getenv("GITEA_TOKEN"))
	default:
		return ""
	}
}

func isGitHubComHost(raw string) bool {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return true
	}
	candidate := trimmed
	if !strings.Contains(candidate, "://") {
		candidate = "https://" + candidate
	}
	u, err := url.Parse(candidate)
	if err != nil {
		return strings.EqualFold(trimmed, "github.com")
	}
	return strings.EqualFold(u.Hostname(), "github.com")
}

func tokenForHost(remote Remote, host, token string) string {
	trimmed := strings.TrimRight(host, "/")
	origin := trimmed
	if !strings.Contains(trimmed, "://") {
		origin = "https://" + trimmed
	}
	if trimmed == "" || !strings.EqualFold(origin, remote.WebURL) {
		return ""
	}
	return token
}

func credentialPath(remote Remote) string {
	if remote.Kind != KindAzureDevOps {
		return ""
	}
	if strings.Count(remote.Repository, "/") < 2 {
		return "path=" + remote.Repository + "\n"
	}
	at := strings.LastIndex(remote.Repository, "/")
	return "path=" + remote.Repository[:at] + "/_git/" + remote.Repository[at+1:] + "\n"
}

func gitCredential(ctx context.Context, dir string, remote Remote) (Credential, error) {
	if strings.ContainsAny(remote.Host+remote.Repository, "\r\n\x00") {
		return Credential{}, fmt.Errorf("refusing to look up a login for %q, its address has a control character", remote.Host)
	}
	scheme, _, _ := strings.Cut(remote.WebURL, "://")
	runCtx, cancel := context.WithTimeout(ctx, ghTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", "credential", "fill")
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(fmt.Sprintf("protocol=%s\nhost=%s\n%s\n", scheme, remote.Host, credentialPath(remote)))
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=false", "SSH_ASKPASS=false", "GCM_INTERACTIVE=never")
	proc.KillGroupOnCancel(cmd)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return Credential{}, fmt.Errorf("%w for %s", ErrNoCredential, remote.Host)
	}
	var cred Credential
	for line := range strings.Lines(stdout.String()) {
		key, value, _ := strings.Cut(strings.TrimRight(line, "\r\n"), "=")
		switch key {
		case "username":
			cred.Username = value
		case "password":
			cred.Secret = value
		}
	}
	if cred.Secret == "" {
		return Credential{}, fmt.Errorf("%w for %s", ErrNoCredential, remote.Host)
	}
	return cred, nil
}
