package forge

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
)

func initGitRepoWithOrigin(t *testing.T, dir, originURL string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"remote", "add", "origin", originURL},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

func TestEnvTokenSupportsGitHub(t *testing.T) {
	t.Parallel()

	ghRemote, err := ParseRemote("git@github.com:acme/app.git")
	if err != nil {
		t.Fatal(err)
	}
	getenv := func(vals map[string]string) func(string) string {
		return func(k string) string { return vals[k] }
	}
	if got := envToken(getenv(map[string]string{"GH_TOKEN": "tok-gh"}), ghRemote); got != "tok-gh" {
		t.Fatalf("envToken(GH_TOKEN) = %q, want tok-gh", got)
	}
	if got := envToken(getenv(map[string]string{"GITHUB_TOKEN": "tok-github"}), ghRemote); got != "tok-github" {
		t.Fatalf("envToken(GITHUB_TOKEN) = %q, want tok-github", got)
	}
	if got := envToken(getenv(map[string]string{"GH_HOST": "ghe.example.com", "GH_TOKEN": "tok-ghe"}), ghRemote); got != "" {
		t.Fatalf("envToken leaked enterprise token to github.com: %q", got)
	}

	ghesRemote := Remote{Kind: KindGitHub, Host: "ghe.example.com", Repository: "acme/app", WebURL: "https://ghe.example.com"}
	if got := envToken(getenv(map[string]string{"GH_HOST": "ghe.example.com", "GH_ENTERPRISE_TOKEN": "tok-ent", "GH_TOKEN": "tok-gh"}), ghesRemote); got != "tok-ent" {
		t.Fatalf("envToken(GH_ENTERPRISE_TOKEN) = %q, want tok-ent", got)
	}
	if got := envToken(getenv(map[string]string{"GH_HOST": "ghe.example.com", "GH_TOKEN": "tok-gh"}), ghesRemote); got != "tok-gh" {
		t.Fatalf("envToken(GH_HOST+GH_TOKEN) = %q, want tok-gh", got)
	}
}

func TestGitHubAccountResolverPrecedenceAndCaseInsensitivity(t *testing.T) {
	t.Parallel()

	accounts := config.GitHubAccountsConfig{
		Hosts: map[string]string{
			"GitHub.COM":        "personal-dev",
			"github.corp.local": "corp-host-dev",
		},
		Owners: map[string]string{
			"Acme-Corp": "work-dev",
		},
		Repos: map[string]string{
			"Acme-Corp/Special-Fork": "contractor-dev",
		},
	}
	resolver := NewGitHubAccountResolver("gh", func() config.GitHubAccountsConfig { return accounts })

	t.Run("repo rule beats owner rule beats host rule case-insensitively", func(t *testing.T) {
		t.Parallel()
		host, acct, err := resolver.ResolveAccount(context.Background(), "", Remote{Kind: KindGitHub, Host: "github.com", Repository: "acme-corp/special-fork"})
		if err != nil || host != "github.com" || acct != "contractor-dev" {
			t.Fatalf("repo precedence: got host=%q acct=%q err=%v", host, acct, err)
		}
		host, acct, err = resolver.ResolveAccount(context.Background(), "", Remote{Kind: KindGitHub, Host: "github.com", Repository: "ACME-CORP/other-repo"})
		if err != nil || host != "github.com" || acct != "work-dev" {
			t.Fatalf("owner precedence: got host=%q acct=%q err=%v", host, acct, err)
		}
		host, acct, err = resolver.ResolveAccount(context.Background(), "", Remote{Kind: KindGitHub, Host: "GITHUB.COM", Repository: "someone-else/side-project"})
		if err != nil || host != "GITHUB.COM" || acct != "personal-dev" {
			t.Fatalf("host precedence: got host=%q acct=%q err=%v", host, acct, err)
		}
		host, acct, err = resolver.ResolveAccount(context.Background(), "", Remote{Kind: KindGitHub, Host: "github.corp.local", Repository: "team/service"})
		if err != nil || host != "github.corp.local" || acct != "corp-host-dev" {
			t.Fatalf("enterprise host precedence: got host=%q acct=%q err=%v", host, acct, err)
		}
	})

	t.Run("xocode.toml github_account overrides config.toml and works from subdirectory", func(t *testing.T) {
		t.Parallel()
		repoDir := filepath.Join(t.TempDir(), "special-fork")
		initGitRepoWithOrigin(t, repoDir, "git@github.com:acme-corp/special-fork.git")
		if err := os.WriteFile(filepath.Join(repoDir, config.RepoConfigFileName), []byte("github_account = \"repo-override-dev\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		subDir := filepath.Join(repoDir, "pkg", "sub")
		if err := os.MkdirAll(subDir, 0o755); err != nil {
			t.Fatal(err)
		}
		host, acct, err := resolver.ResolveAccount(context.Background(), subDir, Remote{})
		if err != nil || host != "github.com" || acct != "repo-override-dev" {
			t.Fatalf("xocode.toml override: got host=%q acct=%q err=%v", host, acct, err)
		}

		// A PR URL targeting a different repository must not inherit cwd's xocode.toml override.
		host, acct, err = resolver.ResolveAccount(context.Background(), repoDir, Remote{Kind: KindGitHub, Host: "github.com", Repository: "other-org/other-repo"})
		if err != nil || host != "github.com" || acct != "personal-dev" {
			t.Fatalf("cross-repo target should ignore cwd xocode.toml: got host=%q acct=%q err=%v", host, acct, err)
		}
	})

	t.Run("non-GitHub remote returns empty account", func(t *testing.T) {
		t.Parallel()
		repoDir := filepath.Join(t.TempDir(), "gitlab-repo")
		initGitRepoWithOrigin(t, repoDir, "git@gitlab.com:acme-corp/web.git")
		host, acct, err := resolver.ResolveAccount(context.Background(), repoDir, Remote{})
		if err != nil || host != "" || acct != "" {
			t.Fatalf("expected empty account for GitLab remote, got host=%q acct=%q err=%v", host, acct, err)
		}
	})
}

func TestGitHubClientAccountInjectionCachingConcurrencyAndErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake gh")
	}

	dir := t.TempDir()
	logFile := filepath.Join(dir, "gh-calls.log")
	ghBin := filepath.Join(dir, "gh")
	script := `#!/bin/sh
if [ "$1" = "auth" ] && [ "$2" = "token" ]; then
  echo "TOKEN_CALL:$* AMBIENT_GH_TOKEN=$GH_TOKEN" >> "` + logFile + `"
  host=""
  user=""
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --hostname) host="$2"; shift 2 ;;
      --user) user="$2"; shift 2 ;;
      *) shift ;;
    esac
  done
  if [ "$user" = "work-dev" ] && [ "$host" = "github.com" ]; then
    echo "gho_work_secret_token"
    exit 0
  fi
  if [ "$user" = "personal-dev" ] && [ "$host" = "github.com" ]; then
    echo "gho_personal_secret_token"
    exit 0
  fi
  if [ "$user" = "corp-dev" ] && [ "$host" = "ghe.corp.local" ]; then
    echo "gho_enterprise_secret_token"
    exit 0
  fi
  echo "no token found for $user on $host" >&2
  exit 1
fi
if [ "$1" = "auth" ] && [ "$2" = "switch" ]; then
  echo "FORBIDDEN_SWITCH:$*" >> "` + logFile + `"
  exit 99
fi
echo "CMD:$* GH_TOKEN=$GH_TOKEN GH_HOST=$GH_HOST" >> "` + logFile + `"
if [ "$1" = "pr" ] && [ "$2" = "list" ]; then
  if [ "$3" = "--search" ] || [ "$*" = *"fail-leak"* ]; then
    echo "api rejected token $GH_TOKEN" >&2
    exit 1
  fi
  echo '[]'
  exit 0
fi
echo '[]'
`
	if err := os.WriteFile(ghBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	// Ensure ambient GH_TOKEN does not interfere with `gh auth token --user`.
	t.Setenv("GH_TOKEN", "gho_ambient_should_not_win")

	workRepo := filepath.Join(dir, "work-repo")
	initGitRepoWithOrigin(t, workRepo, "git@github.com:acme-corp/service.git")

	personalRepo := filepath.Join(dir, "personal-repo")
	initGitRepoWithOrigin(t, personalRepo, "git@github.com:alice/dotfiles.git")

	ghesRepo := filepath.Join(dir, "ghes-repo")
	initGitRepoWithOrigin(t, ghesRepo, "git@ghe.corp.local:internal/core.git")

	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	resolver := NewGitHubAccountResolver(ghBin, func() config.GitHubAccountsConfig {
		return config.GitHubAccountsConfig{
			Hosts: map[string]string{
				"github.com":     "personal-dev",
				"ghe.corp.local": "corp-dev",
			},
			Owners: map[string]string{
				"acme-corp": "work-dev",
			},
		}
	})
	resolver.TTL = time.Minute
	resolver.Now = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}

	client := &GitHubClient{Binary: ghBin, Accounts: resolver}

	// Concurrent requests across personal and work repos must stay isolated.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 4 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, err := client.ListPRs(context.Background(), workRepo, "open", "", 10); err != nil {
				errs <- err
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := client.ListPRs(context.Background(), personalRepo, "open", "", 10); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent ListPRs failed: %v", err)
	}

	// Enterprise repo receives both GH_TOKEN and GH_HOST.
	if _, err := client.ListPRs(context.Background(), ghesRepo, "open", "", 10); err != nil {
		t.Fatalf("enterprise ListPRs failed: %v", err)
	}

	// Advance clock past TTL and verify cache refreshes.
	nowMu.Lock()
	now = now.Add(2 * time.Minute)
	nowMu.Unlock()
	if _, err := client.ListPRs(context.Background(), workRepo, "open", "", 10); err != nil {
		t.Fatalf("post-TTL ListPRs failed: %v", err)
	}

	rawLog, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	logText := string(rawLog)
	if strings.Contains(logText, "FORBIDDEN_SWITCH") {
		t.Fatalf("gh auth switch must never be called:\n%s", logText)
	}
	if !strings.Contains(logText, "GH_TOKEN=gho_work_secret_token GH_HOST=") {
		t.Fatalf("expected work token without GH_HOST in log:\n%s", logText)
	}
	if !strings.Contains(logText, "GH_TOKEN=gho_personal_secret_token GH_HOST=") {
		t.Fatalf("expected personal token without GH_HOST in log:\n%s", logText)
	}
	if !strings.Contains(logText, "GH_TOKEN=gho_enterprise_secret_token GH_HOST=ghe.corp.local") {
		t.Fatalf("expected enterprise token with GH_HOST in log:\n%s", logText)
	}
	if strings.Contains(logText, "AMBIENT_GH_TOKEN=gho_ambient_should_not_win") {
		t.Fatalf("ambient GH_TOKEN was not stripped before gh auth token:\n%s", logText)
	}

	// Error when configured account is not authenticated in gh.
	missingRepo := filepath.Join(dir, "missing-repo")
	initGitRepoWithOrigin(t, missingRepo, "git@github.com:acme-corp/missing.git")
	if err := os.WriteFile(filepath.Join(missingRepo, config.RepoConfigFileName), []byte("github_account = \"missing-user\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = client.ListPRs(context.Background(), missingRepo, "open", "", 10)
	if err == nil {
		t.Fatal("expected error for unauthenticated account")
	}
	if !strings.Contains(err.Error(), "missing-user") || !strings.Contains(err.Error(), "github.com") || !strings.Contains(err.Error(), "gh auth login") {
		t.Fatalf("expected actionable auth error naming user, host, and gh auth login; got: %v", err)
	}

	// Error output from gh must redact the injected token.
	_, err = client.runGH(context.Background(), workRepo, "pr", "list", "--search", "fail-leak")
	if err == nil {
		t.Fatal("expected gh error for fail-leak")
	}
	if strings.Contains(err.Error(), "gho_work_secret_token") {
		t.Fatalf("error leaked raw GH_TOKEN: %v", err)
	}
	if !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("expected redacted token marker in error: %v", err)
	}
}

func TestGitHubAccountResolverSkipsSubprocessWhenUnconfigured(t *testing.T) {
	t.Parallel()

	// Point Binary at a nonexistent executable: if it were invoked, ResolveEnv would fail.
	resolver := NewGitHubAccountResolver(filepath.Join(t.TempDir(), "does-not-exist-gh"), func() config.GitHubAccountsConfig {
		return config.GitHubAccountsConfig{}
	})
	env, err := resolver.ResolveEnv(context.Background(), t.TempDir(), Remote{Kind: KindGitHub, Host: "github.com", Repository: "acme/app"})
	if err != nil {
		t.Fatalf("expected zero subprocess calls when unconfigured, got err: %v", err)
	}
	if len(env) != 0 {
		t.Fatalf("expected empty env when unconfigured, got %+v", env)
	}
}
