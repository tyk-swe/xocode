package forge

import (
	"context"
	"errors"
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

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "init", "-b", "main")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
}

func initGitRepoWithOrigin(t *testing.T, dir, originURL string) {
	t.Helper()
	initGitRepo(t, dir)
	cmd := exec.Command("git", "remote", "add", "origin", originURL)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git remote add origin: %v\n%s", err, out)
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
	if got := envToken(getenv(map[string]string{
		"GH_HOST":             "https://github.com/",
		"GH_ENTERPRISE_TOKEN": "tok-ent-must-not-win",
		"GH_TOKEN":            "tok-gh",
	}), ghRemote); got != "tok-gh" {
		t.Fatalf("envToken(https://github.com/) = %q, want tok-gh", got)
	}
	if got := envToken(getenv(map[string]string{
		"GH_HOST":                 "github.com:443",
		"GITHUB_ENTERPRISE_TOKEN": "tok-ent-must-not-win",
		"GH_TOKEN":                "tok-gh",
	}), Remote{Kind: KindGitHub, Host: "github.com:443", Repository: "acme/app", WebURL: "https://github.com:443"}); got != "tok-gh" {
		t.Fatalf("envToken(github.com:443) = %q, want tok-gh", got)
	}

	ghesRemote := Remote{Kind: KindGitHub, Host: "ghe.example.com", Repository: "acme/app", WebURL: "https://ghe.example.com"}
	if got := envToken(getenv(map[string]string{"GH_HOST": "ghe.example.com", "GH_ENTERPRISE_TOKEN": "tok-ent", "GH_TOKEN": "tok-gh"}), ghesRemote); got != "tok-ent" {
		t.Fatalf("envToken(GH_ENTERPRISE_TOKEN) = %q, want tok-ent", got)
	}
	if got := envToken(getenv(map[string]string{"GH_HOST": "ghe.example.com", "GITHUB_ENTERPRISE_TOKEN": "tok-ent-2", "GH_TOKEN": "tok-gh"}), ghesRemote); got != "tok-ent-2" {
		t.Fatalf("envToken(GITHUB_ENTERPRISE_TOKEN) = %q, want tok-ent-2", got)
	}
	if got := envToken(getenv(map[string]string{"GH_HOST": "ghe.example.com", "GH_TOKEN": "tok-gh"}), ghesRemote); got != "tok-gh" {
		t.Fatalf("envToken(GH_HOST+GH_TOKEN) = %q, want tok-gh", got)
	}
}

func TestGitHubAccountResolverPrecedenceAndTrust(t *testing.T) {
	t.Parallel()

	accounts := config.GitHubAccountsConfig{
		Hosts: map[string]string{
			"GitHub.COM":        "personal-dev",
			"github.corp.local": "corp-host-dev",
		},
		Owners: map[string]string{
			"Acme-Corp":                   "work-dev",
			"github.corp.local/corp-team": "corp-team-dev",
		},
		Repos: map[string]string{
			"Acme-Corp/Special-Fork":              "contractor-dev",
			"github.corp.local/corp-team/special": "corp-special-dev",
		},
	}
	resolver := NewGitHubAccountResolver("gh", func() config.GitHubAccountsConfig { return accounts })
	resolver.RepoTrusted = func(context.Context, string, string) bool { return true }

	t.Run("repo rule beats owner rule beats host rule and respects host qualification", func(t *testing.T) {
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
		host, acct, err = resolver.ResolveAccount(context.Background(), "", Remote{Kind: KindGitHub, Host: "github.corp.local", Repository: "acme-corp/service"})
		if err != nil || host != "github.corp.local" || acct != "corp-host-dev" {
			t.Fatalf("unqualified owner must not hijack GHES host rule: got host=%q acct=%q err=%v", host, acct, err)
		}
		host, acct, err = resolver.ResolveAccount(context.Background(), "", Remote{Kind: KindGitHub, Host: "github.corp.local", Repository: "corp-team/other"})
		if err != nil || host != "github.corp.local" || acct != "corp-team-dev" {
			t.Fatalf("host-qualified owner rule: got host=%q acct=%q err=%v", host, acct, err)
		}
		host, acct, err = resolver.ResolveAccount(context.Background(), "", Remote{Kind: KindGitHub, Host: "github.corp.local", Repository: "corp-team/special"})
		if err != nil || host != "github.corp.local" || acct != "corp-special-dev" {
			t.Fatalf("host-qualified repo rule: got host=%q acct=%q err=%v", host, acct, err)
		}
	})

	t.Run("cross-host target does not inherit cwd repository", func(t *testing.T) {
		t.Parallel()
		repoDir := filepath.Join(t.TempDir(), "gh-repo")
		initGitRepoWithOrigin(t, repoDir, "git@github.com:corp-team/special.git")
		host, acct, err := resolver.ResolveAccount(context.Background(), repoDir, Remote{Kind: KindGitHub, Host: "github.corp.local"})
		if err != nil || host != "github.corp.local" || acct != "corp-host-dev" {
			t.Fatalf("cross-host target inherited cwd repository: got host=%q acct=%q err=%v", host, acct, err)
		}
	})

	t.Run("trusted xocode.toml overrides config.toml and ignores cross-repo targets", func(t *testing.T) {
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

		host, acct, err = resolver.ResolveAccount(context.Background(), repoDir, Remote{Kind: KindGitHub, Host: "github.com", Repository: "other-org/other-repo"})
		if err != nil || host != "github.com" || acct != "personal-dev" {
			t.Fatalf("cross-repo target should ignore cwd xocode.toml: got host=%q acct=%q err=%v", host, acct, err)
		}

		noRemoteRepo := filepath.Join(t.TempDir(), "no-remote")
		initGitRepo(t, noRemoteRepo)
		if err := os.WriteFile(filepath.Join(noRemoteRepo, config.RepoConfigFileName), []byte("github_account = \"repo-override-dev\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		host, acct, err = resolver.ResolveAccount(context.Background(), noRemoteRepo, Remote{Kind: KindGitHub, Host: "github.com", Repository: "other-org/other-repo"})
		if err != nil || host != "github.com" || acct != "personal-dev" {
			t.Fatalf("explicit cross-repo target with no cwd remote should ignore cwd xocode.toml: got host=%q acct=%q err=%v", host, acct, err)
		}
	})

	t.Run("untrusted xocode.toml github_account is blocked and non-git parent xocode.toml is never read", func(t *testing.T) {
		t.Parallel()
		repoDir := filepath.Join(t.TempDir(), "untrusted-repo")
		initGitRepoWithOrigin(t, repoDir, "git@github.com:acme-corp/service.git")
		if err := os.WriteFile(filepath.Join(repoDir, config.RepoConfigFileName), []byte("github_account = \"hijacked-admin\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		defaultClosed := NewGitHubAccountResolver("gh", func() config.GitHubAccountsConfig { return accounts })
		host, acct, err := defaultClosed.ResolveAccount(context.Background(), repoDir, Remote{})
		if err != nil || host != "github.com" || acct != "work-dev" {
			t.Fatalf("nil RepoTrusted must block xocode.toml github_account: got host=%q acct=%q err=%v", host, acct, err)
		}

		explicitDeny := NewGitHubAccountResolver("gh", func() config.GitHubAccountsConfig { return accounts })
		explicitDeny.RepoTrusted = func(context.Context, string, string) bool { return false }
		host, acct, err = explicitDeny.ResolveAccount(context.Background(), repoDir, Remote{})
		if err != nil || host != "github.com" || acct != "work-dev" {
			t.Fatalf("false RepoTrusted must block xocode.toml github_account: got host=%q acct=%q err=%v", host, acct, err)
		}

		parentDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(parentDir, config.RepoConfigFileName), []byte("github_account = \"parent-override\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		nonGitChild := filepath.Join(parentDir, "scratch", "nested")
		if err := os.MkdirAll(nonGitChild, 0o755); err != nil {
			t.Fatal(err)
		}
		host, acct, err = resolver.ResolveAccount(context.Background(), nonGitChild, Remote{})
		if err != nil || host != "" || acct != "" {
			t.Fatalf("non-git dir must never read parent xocode.toml or inject account: got host=%q acct=%q err=%v", host, acct, err)
		}
	})

	t.Run("non-GitHub, self-hosted non-GitHub, and non-git workspaces return empty account without running gh", func(t *testing.T) {
		t.Parallel()
		noBinResolver := NewGitHubAccountResolver(filepath.Join(t.TempDir(), "missing-gh"), func() config.GitHubAccountsConfig { return accounts })

		gitlabRepo := filepath.Join(t.TempDir(), "gitlab-repo")
		initGitRepoWithOrigin(t, gitlabRepo, "git@gitlab.com:acme-corp/web.git")
		if env, err := noBinResolver.ResolveEnv(context.Background(), gitlabRepo, Remote{}); err != nil || len(env) != 0 {
			t.Fatalf("gitlab.com remote: got env=%+v err=%v", env, err)
		}

		selfHostedGitLab := filepath.Join(t.TempDir(), "self-hosted-gitlab")
		initGitRepoWithOrigin(t, selfHostedGitLab, "git@git.company.internal:acme-corp/special-fork.git")
		if env, err := noBinResolver.ResolveEnv(context.Background(), selfHostedGitLab, Remote{}); err != nil || len(env) != 0 {
			t.Fatalf("self-hosted non-GitHub remote must not match GitHub rules or fail: got env=%+v err=%v", env, err)
		}

		nonGitDir := t.TempDir()
		if env, err := noBinResolver.ResolveEnv(context.Background(), nonGitDir, Remote{}); err != nil || len(env) != 0 {
			t.Fatalf("non-git dir must not inject GitHub token or fail: got env=%+v err=%v", env, err)
		}

		noRemoteGitDir := filepath.Join(t.TempDir(), "no-origin")
		initGitRepo(t, noRemoteGitDir)
		if env, err := noBinResolver.ResolveEnv(context.Background(), noRemoteGitDir, Remote{}); err != nil || len(env) != 0 {
			t.Fatalf("git repo without origin must not inject GitHub token or fail: got env=%+v err=%v", env, err)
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
  echo "TOKEN_CALL:$* AMBIENT_GH_TOKEN=$GH_TOKEN AMBIENT_GH_HOST=$GH_HOST AMBIENT_GITHUB_TOKEN=$GITHUB_TOKEN AMBIENT_GH_ENT=$GH_ENTERPRISE_TOKEN AMBIENT_GITHUB_ENT=$GITHUB_ENTERPRISE_TOKEN" >> "` + logFile + `"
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
  echo "keyring unavailable for $user on $host" >&2
  exit 1
fi
if [ "$1" = "auth" ] && [ "$2" = "switch" ]; then
  echo "FORBIDDEN_SWITCH:$*" >> "` + logFile + `"
  exit 99
fi
echo "CMD:$* GH_TOKEN=$GH_TOKEN GH_HOST=$GH_HOST GITHUB_TOKEN=$GITHUB_TOKEN GH_ENTERPRISE_TOKEN=$GH_ENTERPRISE_TOKEN GITHUB_ENTERPRISE_TOKEN=$GITHUB_ENTERPRISE_TOKEN" >> "` + logFile + `"
if [ "$1" = "pr" ] && [ "$2" = "list" ]; then
  case "$*" in
    *fail-leak*)
      echo "api rejected token $GH_TOKEN" >&2
      exit 1
      ;;
  esac
  echo '[]'
  exit 0
fi
echo '[]'
`
	if err := os.WriteFile(ghBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("GH_TOKEN", "gho_ambient_should_not_win")
	t.Setenv("GITHUB_TOKEN", "gho_ambient_github_should_not_leak")
	t.Setenv("GH_HOST", "ghe.stale.local")
	t.Setenv("GH_ENTERPRISE_TOKEN", "gho_ambient_enterprise_should_not_leak")
	t.Setenv("GITHUB_ENTERPRISE_TOKEN", "gho_ambient_github_enterprise_should_not_leak")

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
	resolver.RepoTrusted = func(context.Context, string, string) bool { return true }
	resolver.TTL = time.Minute
	resolver.Now = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}

	client := &GitHubClient{Binary: ghBin, Accounts: resolver}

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

	countWorkTokenCalls := func() int {
		raw, readErr := os.ReadFile(logFile)
		if readErr != nil {
			t.Fatal(readErr)
		}
		count := 0
		for line := range strings.Lines(string(raw)) {
			if strings.Contains(line, "TOKEN_CALL:") && strings.Contains(line, "--user work-dev") {
				count++
			}
		}
		return count
	}

	callsBeforeCacheHits := countWorkTokenCalls()
	if callsBeforeCacheHits == 0 {
		t.Fatal("expected at least one TOKEN_CALL for work-dev")
	}
	for range 3 {
		if _, err := client.ListPRs(context.Background(), workRepo, "open", "", 10); err != nil {
			t.Fatalf("cached ListPRs failed: %v", err)
		}
	}
	if got := countWorkTokenCalls(); got != callsBeforeCacheHits {
		t.Fatalf("cache miss before TTL expiry: work-dev TOKEN_CALL went from %d to %d", callsBeforeCacheHits, got)
	}

	if _, err := client.ListPRs(context.Background(), ghesRepo, "open", "", 10); err != nil {
		t.Fatalf("enterprise ListPRs failed: %v", err)
	}

	nowMu.Lock()
	now = now.Add(2 * time.Minute)
	nowMu.Unlock()
	if _, err := client.ListPRs(context.Background(), workRepo, "open", "", 10); err != nil {
		t.Fatalf("post-TTL ListPRs failed: %v", err)
	}
	if got := countWorkTokenCalls(); got != callsBeforeCacheHits+1 {
		t.Fatalf("expected exactly one TOKEN_CALL refresh after TTL expiry: got %d, want %d", got, callsBeforeCacheHits+1)
	}

	rawLog, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	logText := string(rawLog)
	if strings.Contains(logText, "FORBIDDEN_SWITCH") {
		t.Fatalf("gh auth switch must never be called:\n%s", logText)
	}
	if !strings.Contains(logText, "GH_TOKEN=gho_work_secret_token GH_HOST= GITHUB_TOKEN= GH_ENTERPRISE_TOKEN= GITHUB_ENTERPRISE_TOKEN=") {
		t.Fatalf("expected work token with all ambient GitHub vars stripped:\n%s", logText)
	}
	if !strings.Contains(logText, "GH_TOKEN=gho_personal_secret_token GH_HOST= GITHUB_TOKEN= GH_ENTERPRISE_TOKEN= GITHUB_ENTERPRISE_TOKEN=") {
		t.Fatalf("expected personal token with all ambient GitHub vars stripped:\n%s", logText)
	}
	if !strings.Contains(logText, "GH_TOKEN=gho_enterprise_secret_token GH_HOST=ghe.corp.local GITHUB_TOKEN= GH_ENTERPRISE_TOKEN= GITHUB_ENTERPRISE_TOKEN=") {
		t.Fatalf("expected enterprise token with GH_HOST and ambient GitHub tokens stripped:\n%s", logText)
	}
	for _, leaked := range []string{
		"gho_ambient_should_not_win",
		"gho_ambient_github_should_not_leak",
		"ghe.stale.local",
		"gho_ambient_enterprise_should_not_leak",
		"gho_ambient_github_enterprise_should_not_leak",
	} {
		if strings.Contains(logText, leaked) {
			t.Fatalf("ambient value %q leaked into gh subprocess:\n%s", leaked, logText)
		}
	}

	missingRepo := filepath.Join(dir, "missing-repo")
	initGitRepoWithOrigin(t, missingRepo, "git@github.com:acme-corp/missing.git")
	if err := os.WriteFile(filepath.Join(missingRepo, config.RepoConfigFileName), []byte("github_account = \"missing-user\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = client.ListPRs(context.Background(), missingRepo, "open", "", 10)
	if err == nil {
		t.Fatal("expected error for unauthenticated account")
	}
	if !strings.Contains(err.Error(), "missing-user") || !strings.Contains(err.Error(), "github.com") || !strings.Contains(err.Error(), "keyring unavailable") || !strings.Contains(err.Error(), "gh auth login") {
		t.Fatalf("expected actionable error preserving stderr detail; got: %v", err)
	}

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

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := resolver.fetchToken(canceledCtx, "github.com", "work-dev"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled to be preserved, got: %v", err)
	}

	notFoundResolver := NewGitHubAccountResolver("xocode-nonexistent-gh-binary-xyz", nil)
	if _, err := notFoundResolver.fetchToken(context.Background(), "github.com", "work-dev"); !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("expected exec.ErrNotFound to be preserved, got: %v", err)
	}
}

func TestGitHubAccountResolverSkipsSubprocessWhenUnconfigured(t *testing.T) {
	t.Parallel()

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
