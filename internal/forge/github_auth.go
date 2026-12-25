package forge

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/proc"
)

const defaultGitHubTokenCacheTTL = 5 * time.Minute

type githubRemoteContextKey struct{}

func withGitHubRemote(ctx context.Context, remote Remote) context.Context {
	if remote.Host == "" && remote.Repository == "" && remote.Kind == "" {
		return ctx
	}
	return context.WithValue(ctx, githubRemoteContextKey{}, remote)
}

func githubRemoteFromContext(ctx context.Context) Remote {
	if ctx == nil {
		return Remote{}
	}
	remote, _ := ctx.Value(githubRemoteContextKey{}).(Remote)
	return remote
}

type githubTokenKey struct {
	host    string
	account string
}

type cachedGitHubToken struct {
	token     string
	expiresAt time.Time
}

type GitHubAccountResolver struct {
	Binary   string
	Accounts func() config.GitHubAccountsConfig
	TTL      time.Duration
	Now      func() time.Time

	mu    sync.Mutex
	cache map[githubTokenKey]cachedGitHubToken
}

func NewGitHubAccountResolver(binary string, accounts func() config.GitHubAccountsConfig) *GitHubAccountResolver {
	return &GitHubAccountResolver{
		Binary:   cmp.Or(binary, "gh"),
		Accounts: accounts,
		TTL:      defaultGitHubTokenCacheTTL,
		Now:      time.Now,
		cache:    make(map[githubTokenKey]cachedGitHubToken),
	}
}

func (r *GitHubAccountResolver) accountsConfig() config.GitHubAccountsConfig {
	if r == nil || r.Accounts == nil {
		return config.GitHubAccountsConfig{}
	}
	return r.Accounts()
}

func (r *GitHubAccountResolver) now() time.Time {
	if r != nil && r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *GitHubAccountResolver) ttl() time.Duration {
	if r != nil && r.TTL > 0 {
		return r.TTL
	}
	return defaultGitHubTokenCacheTTL
}

func (r *GitHubAccountResolver) ResolveEnv(ctx context.Context, cwd string, target Remote) (map[string]string, error) {
	if r == nil {
		return nil, nil
	}
	host, account, err := r.ResolveAccount(ctx, cwd, target)
	if err != nil || account == "" {
		return nil, err
	}
	token, err := r.Token(ctx, host, account)
	if err != nil {
		return nil, err
	}
	env := map[string]string{"GH_TOKEN": token}
	if host != "" && !strings.EqualFold(host, "github.com") {
		env["GH_HOST"] = host
	}
	return env, nil
}

func (r *GitHubAccountResolver) ResolveAccount(ctx context.Context, cwd string, target Remote) (string, string, error) {
	if r == nil {
		return "", "", nil
	}
	accounts := r.accountsConfig()
	repoAccount, err := loadRepoGitHubAccount(cwd)
	if err != nil {
		return "", "", err
	}
	if accounts.IsEmpty() && repoAccount == "" {
		return "", "", nil
	}

	var cwdRemote Remote
	var hasCwdRemote bool
	if cwd != "" && (target.Host == "" || target.Repository == "" || repoAccount != "") {
		if raw, err := originRemote(ctx, cwd); err == nil {
			if parsed, err := ParseRemote(raw); err == nil {
				cwdRemote = parsed
				hasCwdRemote = true
			}
		}
	}

	effective := target
	if effective.Host == "" && hasCwdRemote {
		effective.Host = cwdRemote.Host
	}
	if effective.Repository == "" && hasCwdRemote {
		effective.Repository = cwdRemote.Repository
	}
	if effective.Kind == "" && hasCwdRemote && strings.EqualFold(effective.Host, cwdRemote.Host) {
		effective.Kind = cwdRemote.Kind
	}

	if effective.Kind != "" && effective.Kind != KindGitHub {
		return "", "", nil
	}
	host := cmp.Or(strings.TrimSpace(effective.Host), "github.com")

	if repoAccount != "" && repoOverrideApplies(target, cwdRemote, hasCwdRemote) {
		return host, repoAccount, nil
	}

	if repo := strings.TrimSpace(effective.Repository); repo != "" {
		if account, ok := lookupCaseInsensitive(accounts.Repos, repo); ok {
			return host, account, nil
		}
		if owner, _, ok := strings.Cut(repo, "/"); ok && owner != "" {
			if account, ok := lookupCaseInsensitive(accounts.Owners, owner); ok {
				return host, account, nil
			}
		}
	}
	if account, ok := lookupCaseInsensitive(accounts.Hosts, host); ok {
		return host, account, nil
	}
	return "", "", nil
}

func repoOverrideApplies(target, cwdRemote Remote, hasCwdRemote bool) bool {
	if target.Repository == "" && target.Host == "" {
		return true
	}
	if !hasCwdRemote {
		return true
	}
	if target.Repository != "" && !strings.EqualFold(target.Repository, cwdRemote.Repository) {
		return false
	}
	if target.Host != "" && cwdRemote.Host != "" && !strings.EqualFold(target.Host, cwdRemote.Host) {
		return false
	}
	return true
}

func loadRepoGitHubAccount(cwd string) (string, error) {
	dir := strings.TrimSpace(cwd)
	if dir == "" {
		return "", nil
	}
	root := findRepoConfigRoot(dir)
	if root == "" {
		return "", nil
	}
	repoCfg, _, found, err := config.LoadRepoConfig(root)
	if err != nil {
		return "", err
	}
	if !found {
		return "", nil
	}
	return strings.TrimSpace(repoCfg.GitHubAccount), nil
}

func findRepoConfigRoot(start string) string {
	dir := filepath.Clean(start)
	for {
		if _, err := os.Stat(config.RepoConfigPath(dir)); err == nil {
			return dir
		}
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return ""
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func lookupCaseInsensitive(m map[string]string, target string) (string, bool) {
	if len(m) == 0 || target == "" {
		return "", false
	}
	if val, ok := m[target]; ok && strings.TrimSpace(val) != "" {
		return strings.TrimSpace(val), true
	}
	for k, v := range m {
		if strings.EqualFold(strings.TrimSpace(k), target) && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v), true
		}
	}
	return "", false
}

func (r *GitHubAccountResolver) Token(ctx context.Context, host, account string) (string, error) {
	host = cmp.Or(strings.TrimSpace(host), "github.com")
	account = strings.TrimSpace(account)
	if account == "" {
		return "", nil
	}
	if err := config.ValidateGitHubAccountName(account); err != nil {
		return "", err
	}
	if _, err := validateGitHubHost(host); err != nil {
		return "", err
	}

	key := githubTokenKey{
		host:    strings.ToLower(host),
		account: strings.ToLower(account),
	}
	now := r.now()

	r.mu.Lock()
	if entry, ok := r.cache[key]; ok && now.Before(entry.expiresAt) {
		r.mu.Unlock()
		return entry.token, nil
	}
	r.mu.Unlock()

	token, err := r.fetchToken(ctx, host, account)
	if err != nil {
		return "", err
	}

	r.mu.Lock()
	if r.cache == nil {
		r.cache = make(map[githubTokenKey]cachedGitHubToken)
	}
	r.cache[key] = cachedGitHubToken{
		token:     token,
		expiresAt: r.now().Add(r.ttl()),
	}
	r.mu.Unlock()
	return token, nil
}

func (r *GitHubAccountResolver) fetchToken(ctx context.Context, host, account string) (string, error) {
	bin := cmp.Or(r.Binary, "gh")
	runCtx, cancel := context.WithTimeout(ctx, ghTimeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, bin, "auth", "token", "--hostname", host, "--user", account)
	cmd.Env = stripGitHubAuthEnv(os.Environ())
	proc.KillGroupOnCancel(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("GitHub account %q on %s is not authenticated in gh; run `gh auth login --hostname %s`", account, host, host)
	}
	token := strings.TrimSpace(stdout.String())
	if token == "" {
		return "", fmt.Errorf("GitHub account %q on %s returned an empty token from gh; run `gh auth login --hostname %s`", account, host, host)
	}
	return token, nil
}

func stripGitHubAuthEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			out = append(out, entry)
			continue
		}
		switch key {
		case "GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GH_HOST":
			continue
		}
		out = append(out, entry)
	}
	return out
}

func mergeGitHubCommandEnv(base []string, overrides map[string]string) []string {
	if len(overrides) == 0 {
		return nil
	}
	stripEnterprise := overrides["GH_HOST"] != ""
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		key, _, ok := strings.Cut(entry, "=")
		if ok {
			if _, replaced := overrides[key]; replaced {
				continue
			}
			if stripEnterprise && key == "GH_ENTERPRISE_TOKEN" {
				continue
			}
		}
		out = append(out, entry)
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}

func redactSecret(text, secret string) string {
	if secret == "" || text == "" {
		return text
	}
	return strings.ReplaceAll(text, secret, "[REDACTED]")
}
