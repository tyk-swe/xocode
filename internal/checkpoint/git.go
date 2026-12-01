package checkpoint

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// CheckpointRefsPrefix is the hidden Git ref namespace used by xocode checkpoints.
	CheckpointRefsPrefix = "refs/xocode/checkpoints"

	defaultCommandTimeout  = 30 * time.Second
	defaultCaptureTimeout  = 30 * time.Second
	defaultBaselineTimeout = 5 * time.Second

	defaultAuthorName  = "xocode"
	defaultAuthorEmail = "xocode@local"
)

// inheritedGitEnvVars are stripped from child git processes so outer Git hooks
// or environment variables cannot redirect checkpoint operations to the wrong repo.
var inheritedGitEnvVars = map[string]struct{}{
	"GIT_DIR":                          {},
	"GIT_WORK_TREE":                    {},
	"GIT_COMMON_DIR":                   {},
	"GIT_INDEX_FILE":                   {},
	"GIT_OBJECT_DIRECTORY":             {},
	"GIT_ALTERNATE_OBJECT_DIRECTORIES": {},
	"GIT_QUARANTINE_PATH":              {},
	"GIT_PREFIX":                       {},
	"GIT_SUPER_PREFIX":                 {},
	"GIT_NAMESPACE":                    {},
}

// scratchIndexConfigFlags keep temporary index operations from interfering with
// the repository's real split-index, fsmonitor daemon, ignorestat cache, or CRLF checks.
var scratchIndexConfigFlags = []string{
	"-c", "core.fsmonitor=false",
	"-c", "sparse.expectFilesOutsideOfPatterns=false",
	"-c", "core.splitIndex=false",
	"-c", "splitIndex.sharedIndexExpire=never",
	"-c", "core.ignorestat=false",
	"-c", "core.safecrlf=false",
}

// RefPrefix returns the hidden ref prefix for a thread: refs/xocode/checkpoints/<thread-id>.
func RefPrefix(threadID string) (string, error) {
	if err := validateThreadID(threadID); err != nil {
		return "", err
	}
	return CheckpointRefsPrefix + "/" + threadID, nil
}

// RefName returns the hidden ref name for a thread checkpoint ordinal:
// refs/xocode/checkpoints/<thread-id>/<ordinal>.
func RefName(threadID string, ordinal int) (string, error) {
	if err := validateThreadID(threadID); err != nil {
		return "", err
	}
	if ordinal < 0 {
		return "", fmt.Errorf("%w: %d", ErrInvalidOrdinal, ordinal)
	}
	return fmt.Sprintf("%s/%s/%d", CheckpointRefsPrefix, threadID, ordinal), nil
}

// ParseRefOrdinal extracts the integer ordinal from a checkpoint ref under
// refs/xocode/checkpoints/<thread-id>/<ordinal>.
func ParseRefOrdinal(threadID, ref string) (int, bool) {
	prefix, err := RefPrefix(threadID)
	if err != nil {
		return 0, false
	}
	prefix += "/"
	if !strings.HasPrefix(ref, prefix) {
		return 0, false
	}
	rest := strings.TrimPrefix(ref, prefix)
	if rest == "" || strings.Contains(rest, "/") {
		return 0, false
	}
	ordinal, err := strconv.Atoi(rest)
	if err != nil || ordinal < 0 {
		return 0, false
	}
	return ordinal, true
}

func validateThreadID(threadID string) error {
	if threadID == "" {
		return fmt.Errorf("%w: empty thread id", ErrInvalidThreadID)
	}
	if strings.HasPrefix(threadID, "-") || strings.HasPrefix(threadID, ".") || strings.HasSuffix(threadID, ".") || strings.HasSuffix(threadID, ".lock") {
		return fmt.Errorf("%w: %q", ErrInvalidThreadID, threadID)
	}
	if strings.Contains(threadID, "..") || strings.Contains(threadID, "@{") {
		return fmt.Errorf("%w: %q", ErrInvalidThreadID, threadID)
	}
	for i := 0; i < len(threadID); i++ {
		c := threadID[i]
		if c <= 0x20 || c == 0x7f || c == '/' || c == '\\' || c == '~' || c == '^' || c == ':' || c == '?' || c == '*' || c == '[' {
			return fmt.Errorf("%w: %q contains disallowed character %q", ErrInvalidThreadID, threadID, c)
		}
	}
	return nil
}

func validateRefArg(ref string) error {
	if ref == "" || strings.HasPrefix(ref, "-") {
		return fmt.Errorf("%w: %q", ErrInvalidRef, ref)
	}
	if strings.ContainsAny(ref, "\x00\n\r") {
		return fmt.Errorf("%w: %q", ErrInvalidRef, ref)
	}
	return nil
}

// CanonicalizePath resolves path to an absolute, cleaned path with symlinks evaluated.
// If the leaf path does not yet exist on disk, the nearest existing ancestor directory
// is canonicalized and the remaining path segments are re-attached.
func CanonicalizePath(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", errors.New("checkpoint: empty path")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)

	resolved, err := filepath.EvalSymlinks(abs)
	if err == nil {
		return filepath.Clean(resolved), nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return abs, nil
	}

	// Walk up until we find an existing ancestor so symlinked parents (e.g. /var -> /private/var)
	// are still canonicalized for not-yet-created worktree paths.
	cur := abs
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolvedAncestor, aerr := filepath.EvalSymlinks(cur); aerr == nil {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, resolvedAncestor)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Clean(filepath.Join(parts...)), nil
		}
	}
}

type gitExecOptions struct {
	op             string
	dir            string
	args           []string
	env            map[string]string
	stdin          []byte
	timeout        time.Duration
	maxStdoutBytes int
	truncateStdout bool
}

type gitExecResult struct {
	stdout          []byte
	stderr          []byte
	exitCode        int
	stdoutTruncated bool
}

type limitedWriter struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if w.limit <= 0 {
		return w.buf.Write(p)
	}
	remaining := w.limit - w.buf.Len()
	if remaining <= 0 {
		w.truncated = true
		return len(p), nil
	}
	if len(p) > remaining {
		_, _ = w.buf.Write(p[:remaining])
		w.truncated = true
		return len(p), nil
	}
	return w.buf.Write(p)
}

func buildGitEnv(extra map[string]string) []string {
	base := os.Environ()
	out := make([]string, 0, len(base)+len(extra)+2)
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if _, strip := inheritedGitEnvVars[k]; strip {
			continue
		}
		if _, overridden := extra[k]; overridden {
			continue
		}
		out = append(out, kv)
	}
	if _, ok := extra["GIT_TERMINAL_PROMPT"]; !ok {
		out = append(out, "GIT_TERMINAL_PROMPT=0")
	}
	for k, v := range extra {
		out = append(out, k+"="+v)
	}
	return out
}

func runGit(ctx context.Context, opts gitExecOptions) (*gitExecResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := opts.timeout
	if timeout <= 0 {
		timeout = defaultCommandTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, "git", opts.args...)
	cmd.Dir = opts.dir
	cmd.Env = buildGitEnv(opts.env)
	configureGitCommand(cmd)

	if opts.stdin != nil {
		cmd.Stdin = bytes.NewReader(opts.stdin)
	}

	var stdoutBuf bytes.Buffer
	var lw *limitedWriter
	if opts.maxStdoutBytes > 0 && opts.truncateStdout {
		lw = &limitedWriter{limit: opts.maxStdoutBytes}
		cmd.Stdout = lw
	} else {
		cmd.Stdout = &stdoutBuf
	}

	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	err := cmd.Run()

	res := &gitExecResult{
		stderr: stderrBuf.Bytes(),
	}
	if lw != nil {
		res.stdout = lw.buf.Bytes()
		res.stdoutTruncated = lw.truncated
	} else {
		res.stdout = stdoutBuf.Bytes()
	}

	if err == nil {
		return res, nil
	}

	// Distinguish timeout from normal non-zero exit.
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return res, &GitError{
			Op:       opts.op,
			Dir:      opts.dir,
			Args:     opts.args,
			ExitCode: -1,
			Stderr:   string(res.stderr),
			Err:      fmt.Errorf("%w: %w", ErrTimeout, context.DeadlineExceeded),
		}
	}
	if errors.Is(runCtx.Err(), context.Canceled) {
		return res, &GitError{
			Op:       opts.op,
			Dir:      opts.dir,
			Args:     opts.args,
			ExitCode: -1,
			Stderr:   string(res.stderr),
			Err:      context.Canceled,
		}
	}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		res.exitCode = exitErr.ExitCode()
		return res, &GitError{
			Op:       opts.op,
			Dir:      opts.dir,
			Args:     opts.args,
			ExitCode: res.exitCode,
			Stderr:   string(res.stderr),
			Err:      exitErr,
		}
	}

	return res, &GitError{
		Op:       opts.op,
		Dir:      opts.dir,
		Args:     opts.args,
		ExitCode: -1,
		Stderr:   string(res.stderr),
		Err:      err,
	}
}

func isNotGitRepoStderr(stderr string) bool {
	lower := strings.ToLower(stderr)
	return strings.Contains(lower, "not a git repository") ||
		strings.Contains(lower, "must be run in a work tree")
}

func resolveRepoDirs(ctx context.Context, dir string, timeout time.Duration) (workspaceDir, repoRoot string, isWorktree bool, err error) {
	canonical, err := CanonicalizePath(dir)
	if err != nil {
		return "", "", false, err
	}
	info, err := os.Stat(canonical)
	if err != nil {
		return "", "", false, err
	}
	if !info.IsDir() {
		return "", "", false, fmt.Errorf("%w: %s is not a directory", ErrNotGitRepo, canonical)
	}

	res, err := runGit(ctx, gitExecOptions{
		op:      "detect-repo",
		dir:     canonical,
		args:    []string{"--no-optional-locks", "rev-parse", "--is-inside-work-tree", "--show-toplevel", "--git-dir", "--git-common-dir"},
		timeout: timeout,
	})
	if err != nil {
		if errors.Is(err, ErrTimeout) || errors.Is(err, context.Canceled) {
			return "", "", false, err
		}
		if isNotGitRepoStderr(string(res.stderr)) || res.exitCode == 128 {
			return "", "", false, fmt.Errorf("%w: %s", ErrNotGitRepo, canonical)
		}
		return "", "", false, err
	}
	lines := strings.Split(strings.TrimRight(string(res.stdout), "\r\n"), "\n")
	if len(lines) < 4 || strings.TrimSpace(lines[0]) != "true" {
		return "", "", false, fmt.Errorf("%w: %s", ErrNotGitRepo, canonical)
	}
	top := strings.TrimSpace(lines[1])
	if top == "" {
		return "", "", false, fmt.Errorf("%w: %s", ErrNotGitRepo, canonical)
	}
	root, err := CanonicalizePath(top)
	if err != nil {
		return "", "", false, err
	}
	resolveGitPath := func(raw string) (string, error) {
		p := strings.TrimSpace(raw)
		if !filepath.IsAbs(p) {
			p = filepath.Join(canonical, p)
		}
		return CanonicalizePath(p)
	}
	gitDir, err := resolveGitPath(lines[2])
	if err != nil {
		return "", "", false, err
	}
	commonDir, err := resolveGitPath(lines[3])
	if err != nil {
		return "", "", false, err
	}
	return canonical, root, gitDir != commonDir, nil
}

func resolveWorkingDir(ctx context.Context, dir string, timeout time.Duration) (string, error) {
	canonical, _, _, err := resolveRepoDirs(ctx, dir, timeout)
	return canonical, err
}

func IsGitRepo(ctx context.Context, dir string) (bool, error) {
	_, err := resolveWorkingDir(ctx, dir, defaultCommandTimeout)
	if err != nil {
		if errors.Is(err, ErrNotGitRepo) || errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func RepoRoot(ctx context.Context, dir string) (string, error) {
	_, root, _, err := resolveRepoDirs(ctx, dir, defaultCommandTimeout)
	return root, err
}

// CurrentBranch returns the short name of the currently checked out branch in dir.
// It returns an empty string (with nil error) when HEAD is detached.
// It works on unborn repositories (before the initial commit) and returns ErrNotGitRepo
// if dir is not inside a Git working tree.
func CurrentBranch(ctx context.Context, dir string) (string, error) {
	canonical, err := resolveWorkingDir(ctx, dir, defaultCommandTimeout)
	if err != nil {
		return "", err
	}
	res, err := runGit(ctx, gitExecOptions{
		op:   "current-branch",
		dir:  canonical,
		args: []string{"symbolic-ref", "--quiet", "--short", "HEAD"},
	})
	if err == nil {
		return strings.TrimSpace(string(res.stdout)), nil
	}
	if errors.Is(err, ErrTimeout) || errors.Is(err, context.Canceled) {
		return "", err
	}
	// symbolic-ref exits 1 when HEAD is detached; confirm HEAD itself is valid.
	if res.exitCode == 1 {
		return "", nil
	}
	return "", err
}

func HeadCommit(ctx context.Context, dir string) (string, error) {
	commit, ok, err := resolveHeadCommit(ctx, dir, defaultCommandTimeout)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("checkpoint: %s has no commit to branch from", dir)
	}
	return commit, nil
}

func resolveHeadCommit(ctx context.Context, dir string, timeout time.Duration) (string, bool, error) {
	res, err := runGit(ctx, gitExecOptions{
		op:      "resolve-head",
		dir:     dir,
		args:    []string{"rev-parse", "--verify", "--quiet", "HEAD^{commit}"},
		timeout: timeout,
	})
	if err == nil {
		oid := strings.TrimSpace(string(res.stdout))
		return oid, oid != "", nil
	}
	if errors.Is(err, ErrTimeout) || errors.Is(err, context.Canceled) {
		return "", false, err
	}
	// Exit code 1 means unborn HEAD (no commits yet).
	if res.exitCode == 1 {
		return "", false, nil
	}
	return "", false, err
}

func resolveCommitRef(ctx context.Context, dir, ref string, timeout time.Duration) (string, bool, error) {
	if err := validateRefArg(ref); err != nil {
		return "", false, err
	}
	res, err := runGit(ctx, gitExecOptions{
		op:      "resolve-ref",
		dir:     dir,
		args:    []string{"rev-parse", "--verify", "--quiet", ref + "^{commit}"},
		timeout: timeout,
	})
	if err == nil {
		oid := strings.TrimSpace(string(res.stdout))
		return oid, oid != "", nil
	}
	if errors.Is(err, ErrTimeout) || errors.Is(err, context.Canceled) {
		return "", false, err
	}
	if res.exitCode == 1 || res.exitCode == 128 {
		return "", false, nil
	}
	return "", false, err
}

func normalizeExcludePathspecs(excludePaths []string) []string {
	if len(excludePaths) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(excludePaths))
	out := make([]string, 0, len(excludePaths))
	for _, p := range excludePaths {
		clean := strings.TrimSpace(p)
		clean = filepath.ToSlash(clean)
		clean = strings.TrimPrefix(clean, "./")
		clean = strings.TrimRight(clean, "/")
		if clean == "" || clean == "." {
			continue
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, ":(exclude,literal)"+clean)
	}
	return out
}

// filterIgnoredExcludePaths filters out paths that git already ignores, because
// `git add` rejects pathspecs targeting ignored directories.
func filterIgnoredExcludePaths(ctx context.Context, dir string, excludePaths []string, timeout time.Duration) []string {
	if len(excludePaths) == 0 {
		return nil
	}
	cleaned := make([]string, 0, len(excludePaths))
	var stdinBuf bytes.Buffer
	for _, p := range excludePaths {
		c := strings.TrimRight(strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(p)), "./"), "/")
		if c == "" || c == "." {
			continue
		}
		cleaned = append(cleaned, c)
		stdinBuf.WriteString("./")
		stdinBuf.WriteString(c)
		stdinBuf.WriteByte(0)
	}
	if len(cleaned) == 0 {
		return nil
	}
	res, err := runGit(ctx, gitExecOptions{
		op:      "check-ignore",
		dir:     dir,
		args:    []string{"check-ignore", "--no-index", "-z", "--stdin"},
		stdin:   stdinBuf.Bytes(),
		timeout: timeout,
	})
	if err != nil && res.exitCode != 1 {
		return cleaned
	}
	ignored := make(map[string]struct{})
	for _, item := range bytes.Split(res.stdout, []byte{0}) {
		if len(item) > 0 {
			ignored[strings.TrimPrefix(string(item), "./")] = struct{}{}
		}
	}
	kept := make([]string, 0, len(cleaned))
	for _, c := range cleaned {
		if _, isIgnored := ignored[c]; !isIgnored {
			kept = append(kept, c)
		}
	}
	return kept
}
