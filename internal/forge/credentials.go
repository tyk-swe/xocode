package forge

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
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
	if remote.Kind != KindGitLab {
		return ""
	}
	host := strings.TrimRight(cmp.Or(getenv("GITLAB_HOST"), "gitlab.com"), "/")
	origin := host
	if !strings.Contains(host, "://") {
		origin = "https://" + host
	}
	if !strings.EqualFold(origin, remote.WebURL) {
		return ""
	}
	return getenv("GITLAB_TOKEN")
}

func gitCredential(ctx context.Context, dir string, remote Remote) (Credential, error) {
	scheme, _, _ := strings.Cut(remote.WebURL, "://")
	runCtx, cancel := context.WithTimeout(ctx, ghTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", "credential", "fill")
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(fmt.Sprintf("protocol=%s\nhost=%s\n\n", scheme, remote.Host))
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
