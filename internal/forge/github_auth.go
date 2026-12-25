package forge

import (
	"bytes"
	"cmp"
	"context"
	"errors"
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
	Binary      string
	Accounts    func() config.GitHubAccountsConfig
	RepoTrusted func(ctx context.Context, repoRoot, trustHash string) bool
	TTL         time.Duration
	Now         func() time.Time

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
	repoAccount, err := r.loadRepoGitHubAccount(ctx, cwd)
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
	sameHost := hasCwdRemote && (target.Host == "" || strings.EqualFold(target.Host, cwdRemote.Host))
	if effective.Host == "" && hasCwdRemote {
		effective.Host = cwdRemote.Host
	}
	if effective.Repository == "" && sameHost {
		effective.Repository = cwdRemote.Repository
	}
	if effective.Kind == "" && sameHost {
		effective.Kind = cwdRemote.Kind
	}

	if effective.Kind != "" && effective.Kind != KindGitHub {
		return "", "", nil
	}

	repo := strings.TrimSpace(effective.Repository)
	host := strings.TrimSpace(effective.Host)
	if host == "" {
		if effective.Kind == KindGitHub && repo != "" {
			host = "github.com"
		} else {
			return "", "", nil
		}
	}

	if repoAccount != "" && repoOverrideApplies(target, cwdRemote, hasCwdRemote) {
		return host, repoAccount, nil
	}

	isGitHubCom := strings.EqualFold(host, "github.com")
	if repo != "" {
		if account, ok := lookupCaseInsensitive(accounts.Repos, host+"/"+repo); ok {
			return host, account, nil
		}
		if isGitHubCom {
			if account, ok := lookupCaseInsensitive(accounts.Repos, repo); ok {
				return host, account, nil
			}
		}
		if owner, _, ok := strings.Cut(repo, "/"); ok && owner != "" {
			if account, ok := lookupCaseInsensitive(accounts.Owners, host+"/"+owner); ok {
				return host, account, nil
			}
			if isGitHubCom {
				if account, ok := lookupCaseInsensitive(accounts.Owners, owner); ok {
					return host, account, nil
				}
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
		return false
	}
	if target.Repository != "" && !strings.EqualFold(target.Repository, cwdRemote.Repository) {
		return false
	}
	if target.Host != "" && !strings.EqualFold(target.Host, cwdRemote.Host) {
		return false
	}
	return true
}

func (r *GitHubAccountResolver) loadRepoGitHubAccount(ctx context.Context, cwd string) (string, error) {
	dir := strings.TrimSpace(cwd)
	if dir == "" {
		return "", nil
	}
	root := findGitRepoRoot(dir)
	if root == "" {
		return "", nil
	}
	repoCfg, trustHash, found, err := config.LoadRepoConfig(root)
	if err != nil {
		return "", err
	}
	if !found {
		return "", nil
	}
	account := strings.TrimSpace(repoCfg.GitHubAccount)
	if account == "" {
		return "", nil
	}
	if r.RepoTrusted == nil || trustHash == "" || !r.RepoTrusted(ctx, root, trustHash) {
		return "", nil
	}
	return account, nil
}

func findGitRepoRoot(start string) string {
	abs, err := filepath.Abs(start)
	if err != nil {
		return ""
	}
	for cur := abs; ; {
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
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
	resolvedHost := cmp.Or(strings.TrimSpace(host), "github.com")
	resolvedAccount := strings.TrimSpace(account)
	if resolvedAccount == "" {
		return "", nil
	}
	if err := config.ValidateGitHubAccountName(resolvedAccount); err != nil {
		return "", err
	}
	if _, err := validateGitHubHost(resolvedHost); err != nil {
		return "", err
	}

	key := githubTokenKey{
		host:    strings.ToLower(resolvedHost),
		account: strings.ToLower(resolvedAccount),
	}
	now := r.now()

	r.mu.Lock()
	if entry, ok := r.cache[key]; ok && now.Before(entry.expiresAt) {
		r.mu.Unlock()
		return entry.token, nil
	}
	r.mu.Unlock()

	token, err := r.fetchToken(ctx, resolvedHost, resolvedAccount)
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
		if ctx.Err() != nil {
			return "", fmt.Errorf("resolve GitHub token for %q on %s: %w", account, host, ctx.Err())
		}
		if errors.Is(err, exec.ErrNotFound) {
			return "", fmt.Errorf("resolve GitHub token for %q on %s: %w", account, host, err)
		}
		if runCtx.Err() != nil {
			return "", fmt.Errorf("resolve GitHub token for %q on %s: %w", account, host, runCtx.Err())
		}
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return "", fmt.Errorf("GitHub account %q on %s failed in gh (%s); run `gh auth login --hostname %s`: %w", account, host, detail, host, err)
		}
		return "", fmt.Errorf("GitHub account %q on %s is not authenticated in gh; run `gh auth login --hostname %s`: %w", account, host, host, err)
	}
	token := strings.TrimSpace(stdout.String())
	if token == "" {
		return "", fmt.Errorf("GitHub account %q on %s returned an empty token from gh; run `gh auth login --hostname %s`", account, host, host)
	}
	return token, nil
}

func isGitHubAuthEnvKey(key string) bool {
	switch key {
	case "GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "GH_HOST":
		return true
	default:
		return false
	}
}

func stripGitHubAuthEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, ok := strings.Cut(entry, "=")
		if ok && isGitHubAuthEnvKey(key) {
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
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		key, _, ok := strings.Cut(entry, "=")
		if ok {
			if _, replaced := overrides[key]; replaced {
				continue
			}
			if isGitHubAuthEnvKey(key) {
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
