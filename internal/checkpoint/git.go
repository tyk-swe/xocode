package checkpoint

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/proc"
)

const (
	CheckpointRefsPrefix = "refs/xocode/checkpoints"

	defaultCommandTimeout  = 30 * time.Second
	defaultCaptureTimeout  = 30 * time.Second
	defaultBaselineTimeout = 5 * time.Second

	defaultAuthorName  = "xocode"
	defaultAuthorEmail = "xocode@local"
)

// Strip inherited Git env vars so outer hooks or shells cannot redirect operations to another repo.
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

// Keep temporary index operations isolated from the repo's split-index, fsmonitor, ignorestat, and CRLF config.
var scratchIndexConfigFlags = []string{
	"-c", "core.fsmonitor=false",
	"-c", "sparse.expectFilesOutsideOfPatterns=false",
	"-c", "core.splitIndex=false",
	"-c", "splitIndex.sharedIndexExpire=never",
	"-c", "core.ignorestat=false",
	"-c", "core.safecrlf=false",
}

func RefPrefix(threadID string) (string, error) {
	if err := validateThreadID(threadID); err != nil {
		return "", err
	}
	return CheckpointRefsPrefix + "/" + threadID, nil
}

func RefName(threadID string, ordinal int) (string, error) {
	if err := validateThreadID(threadID); err != nil {
		return "", err
	}
	if ordinal < 0 {
		return "", fmt.Errorf("%w: %d", ErrInvalidOrdinal, ordinal)
	}
	return fmt.Sprintf("%s/%s/%d", CheckpointRefsPrefix, threadID, ordinal), nil
}

func RedoRefName(threadID string) (string, error) {
	prefix, err := RefPrefix(threadID)
	if err != nil {
		return "", err
	}
	return prefix + "/redo", nil
}

func ParseRefOrdinal(threadID, ref string) (int, bool) {
	prefix, err := RefPrefix(threadID)
	if err != nil {
		return 0, false
	}
	rest, ok := strings.CutPrefix(ref, prefix+"/")
	if !ok || rest == "" || strings.Contains(rest, "/") {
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
	if strings.HasPrefix(threadID, "-") || strings.HasPrefix(threadID, ".") ||
		strings.HasSuffix(threadID, ".") || strings.HasSuffix(threadID, ".lock") ||
		strings.Contains(threadID, "..") || strings.Contains(threadID, "@{") {
		return fmt.Errorf("%w: %q", ErrInvalidThreadID, threadID)
	}
	for i := 0; i < len(threadID); i++ {
		c := threadID[i]
		if c <= 0x20 || c == 0x7f || strings.IndexByte("/\\~^:?*[", c) >= 0 {
			return fmt.Errorf("%w: %q contains disallowed character %q", ErrInvalidThreadID, threadID, c)
		}
	}
	return nil
}

func validateRefArg(ref string) error {
	if ref == "" || strings.HasPrefix(ref, "-") || strings.ContainsAny(ref, "\x00\n\r") {
		return fmt.Errorf("%w: %q", ErrInvalidRef, ref)
	}
	return nil
}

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
			slices.Reverse(tail)
			return filepath.Clean(filepath.Join(append([]string{resolvedAncestor}, tail...)...)), nil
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

func runGitArgs(ctx context.Context, dir, op string, timeout time.Duration, args ...string) (*gitExecResult, error) {
	return runGit(ctx, gitExecOptions{op: op, dir: dir, args: args, timeout: timeout})
}

type gitOpObserverKey struct{}

func withGitOpObserver(ctx context.Context, observe func(op string)) context.Context {
	return context.WithValue(ctx, gitOpObserverKey{}, observe)
}

func runGit(ctx context.Context, opts gitExecOptions) (*gitExecResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if observe, ok := ctx.Value(gitOpObserverKey{}).(func(string)); ok && observe != nil {
		observe(opts.op)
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
	proc.KillGroupOnCancel(cmd)

	if opts.stdin != nil {
		cmd.Stdin = bytes.NewReader(opts.stdin)
	}

	var stdoutBuf, stderrBuf bytes.Buffer
	var lw *limitedWriter
	if opts.maxStdoutBytes > 0 && opts.truncateStdout {
		lw = &limitedWriter{limit: opts.maxStdoutBytes}
		cmd.Stdout = lw
	} else {
		cmd.Stdout = &stdoutBuf
	}
	cmd.Stderr = &stderrBuf

	err := cmd.Run()
	res := &gitExecResult{stderr: stderrBuf.Bytes()}
	if lw != nil {
		res.stdout, res.stdoutTruncated = lw.buf.Bytes(), lw.truncated
	} else {
		res.stdout = stdoutBuf.Bytes()
	}
	if err == nil {
		return res, nil
	}

	gitErr := &GitError{
		Op:       opts.op,
		Dir:      opts.dir,
		Args:     opts.args,
		ExitCode: -1,
		Stderr:   string(res.stderr),
		Err:      err,
	}
	var exitErr *exec.ExitError
	switch {
	case errors.Is(runCtx.Err(), context.DeadlineExceeded):
		gitErr.Err = fmt.Errorf("%w: %w", ErrTimeout, context.DeadlineExceeded)
	case errors.Is(runCtx.Err(), context.Canceled):
		gitErr.Err = context.Canceled
	case errors.As(err, &exitErr):
		res.exitCode = exitErr.ExitCode()
		gitErr.ExitCode = res.exitCode
		gitErr.Err = exitErr
	}
	return res, gitErr
}

func isContextError(err error) bool {
	return errors.Is(err, ErrTimeout) || errors.Is(err, context.Canceled)
}

func isNotGitRepoStderr(stderr string) bool {
	lower := strings.ToLower(stderr)
	return strings.Contains(lower, "not a git repository") ||
		strings.Contains(lower, "must be run in a work tree")
}

type RepoMetadataDirs struct {
	WorkspaceDir string
	RepoRoot     string
	GitDir       string
	CommonDir    string
	IsWorktree   bool
}

type repoDirs struct {
	workspaceDir string
	repoRoot     string
	gitDir       string
	commonDir    string
	isWorktree   bool
}

func resolveRepoDirs(ctx context.Context, dir string, timeout time.Duration) (repoDirs, error) {
	canonical, err := CanonicalizePath(dir)
	if err != nil {
		return repoDirs{}, err
	}
	info, err := os.Stat(canonical)
	if err != nil {
		return repoDirs{}, err
	}
	if !info.IsDir() {
		return repoDirs{}, fmt.Errorf("%w: %s is not a directory", ErrNotGitRepo, canonical)
	}

	res, err := runGitArgs(ctx, canonical, "detect-repo", timeout,
		"--no-optional-locks", "rev-parse", "--is-inside-work-tree", "--show-toplevel", "--git-dir", "--git-common-dir",
	)
	if err != nil {
		if isContextError(err) {
			return repoDirs{}, err
		}
		if isNotGitRepoStderr(string(res.stderr)) {
			return repoDirs{}, fmt.Errorf("%w: %s", ErrNotGitRepo, canonical)
		}
		return repoDirs{}, err
	}
	lines := strings.Split(strings.TrimRight(string(res.stdout), "\r\n"), "\n")
	if len(lines) < 4 || strings.TrimSpace(lines[0]) != "true" || strings.TrimSpace(lines[1]) == "" {
		return repoDirs{}, fmt.Errorf("%w: %s", ErrNotGitRepo, canonical)
	}
	root, err := CanonicalizePath(strings.TrimSpace(lines[1]))
	if err != nil {
		return repoDirs{}, err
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
		return repoDirs{}, err
	}
	commonDir, err := resolveGitPath(lines[3])
	if err != nil {
		return repoDirs{}, err
	}
	return repoDirs{
		workspaceDir: canonical,
		repoRoot:     root,
		gitDir:       gitDir,
		commonDir:    commonDir,
		isWorktree:   gitDir != commonDir,
	}, nil
}

func ResolveRepoMetadataDirs(ctx context.Context, dir string) (RepoMetadataDirs, error) {
	dirs, ok, err := discoverGitMetadataDirs(dir)
	if err != nil {
		return RepoMetadataDirs{}, err
	}
	if !ok {
		dirs, err = resolveRepoDirs(ctx, dir, defaultCommandTimeout)
		if err != nil {
			return RepoMetadataDirs{}, err
		}
	}
	return RepoMetadataDirs{
		WorkspaceDir: dirs.workspaceDir,
		RepoRoot:     dirs.repoRoot,
		GitDir:       dirs.gitDir,
		CommonDir:    dirs.commonDir,
		IsWorktree:   dirs.isWorktree,
	}, nil
}

func resolveWorkingDir(ctx context.Context, dir string, timeout time.Duration) (string, error) {
	dirs, err := resolveRepoDirs(ctx, dir, timeout)
	return dirs.workspaceDir, err
}

func IsGitRepo(ctx context.Context, dir string) (bool, error) {
	if _, err := resolveWorkingDir(ctx, dir, defaultCommandTimeout); err != nil {
		if errors.Is(err, ErrNotGitRepo) || errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func RepoRoot(ctx context.Context, dir string) (string, error) {
	dirs, err := resolveRepoDirs(ctx, dir, defaultCommandTimeout)
	return dirs.repoRoot, err
}

func MainRepoRoot(ctx context.Context, dir string) (string, error) {
	dirs, ok, err := discoverGitMetadataDirs(dir)
	if err != nil {
		return "", err
	}
	if !ok {
		dirs, err = resolveRepoDirs(ctx, dir, defaultCommandTimeout)
		if err != nil {
			return "", err
		}
	}
	if dirs.isWorktree && filepath.Base(dirs.commonDir) == ".git" {
		return CanonicalizePath(filepath.Dir(dirs.commonDir))
	}
	return dirs.repoRoot, nil
}

func CurrentBranch(ctx context.Context, dir string) (string, error) {
	dirs, ok, err := discoverGitMetadataDirs(dir)
	if err != nil {
		return "", err
	}
	if ok {
		if branch, resolved := readCurrentBranchFromMetadata(dirs.gitDir, dirs.commonDir); resolved {
			return branch, nil
		}
	}
	canonical, err := resolveWorkingDir(ctx, dir, defaultCommandTimeout)
	if err != nil {
		return "", err
	}
	res, err := runGitArgs(ctx, canonical, "current-branch", 0, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err == nil {
		return strings.TrimSpace(string(res.stdout)), nil
	}
	if !isContextError(err) && res.exitCode == 1 {
		return "", nil
	}
	return "", err
}

func discoverGitMetadataDirs(dir string) (repoDirs, bool, error) {
	canonical, err := CanonicalizePath(dir)
	if err != nil {
		return repoDirs{}, false, err
	}
	info, err := os.Stat(canonical)
	if err != nil {
		return repoDirs{}, false, err
	}
	if !info.IsDir() {
		return repoDirs{}, false, fmt.Errorf("%w: %s is not a directory", ErrNotGitRepo, canonical)
	}

	cur := canonical
	for {
		dotGit := filepath.Join(cur, ".git")
		gitInfo, statErr := os.Stat(dotGit)
		if statErr == nil {
			if canonical == dotGit || strings.HasPrefix(canonical, dotGit+string(filepath.Separator)) {
				return repoDirs{}, false, fmt.Errorf("%w: %s", ErrNotGitRepo, canonical)
			}
			if gitInfo.IsDir() {
				if _, headErr := os.Stat(filepath.Join(dotGit, "HEAD")); headErr != nil {
					return repoDirs{}, false, nil
				}
				gitDir, cerr := CanonicalizePath(dotGit)
				if cerr != nil {
					return repoDirs{}, false, nil
				}
				return repoDirs{
					workspaceDir: canonical,
					repoRoot:     cur,
					gitDir:       gitDir,
					commonDir:    gitDir,
					isWorktree:   false,
				}, true, nil
			}
			raw, readErr := os.ReadFile(dotGit)
			if readErr != nil {
				return repoDirs{}, false, nil
			}
			line := strings.TrimSpace(string(raw))
			rawGitDir, hasPrefix := strings.CutPrefix(line, "gitdir:")
			if !hasPrefix {
				return repoDirs{}, false, nil
			}
			rawGitDir = strings.TrimSpace(rawGitDir)
			if rawGitDir == "" {
				return repoDirs{}, false, nil
			}
			if !filepath.IsAbs(rawGitDir) {
				rawGitDir = filepath.Join(cur, rawGitDir)
			}
			gitDir, cerr := CanonicalizePath(rawGitDir)
			if cerr != nil {
				return repoDirs{}, false, nil
			}
			if _, headErr := os.Stat(filepath.Join(gitDir, "HEAD")); headErr != nil {
				return repoDirs{}, false, nil
			}
			commonDir := gitDir
			if commonRaw, commonErr := os.ReadFile(filepath.Join(gitDir, "commondir")); commonErr == nil {
				commonPath := strings.TrimSpace(string(commonRaw))
				if commonPath != "" {
					if !filepath.IsAbs(commonPath) {
						commonPath = filepath.Join(gitDir, commonPath)
					}
					if resolvedCommon, rcErr := CanonicalizePath(commonPath); rcErr == nil {
						commonDir = resolvedCommon
					} else {
						return repoDirs{}, false, nil
					}
				}
			} else if !errors.Is(commonErr, os.ErrNotExist) {
				return repoDirs{}, false, nil
			}
			return repoDirs{
				workspaceDir: canonical,
				repoRoot:     cur,
				gitDir:       gitDir,
				commonDir:    commonDir,
				isWorktree:   gitDir != commonDir,
			}, true, nil
		}
		if !errors.Is(statErr, os.ErrNotExist) {
			return repoDirs{}, false, nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return repoDirs{}, false, fmt.Errorf("%w: %s", ErrNotGitRepo, canonical)
		}
		cur = parent
	}
}

func isHexOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

func readCurrentBranchFromMetadata(gitDir, commonDir string) (string, bool) {
	if reftable, err := isReftableRepo(gitDir, commonDir); err != nil || reftable {
		return "", false
	}
	rawHead, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return "", false
	}
	headLine := strings.TrimSpace(string(rawHead))
	if headLine == "" {
		return "", false
	}
	if !strings.HasPrefix(headLine, "ref:") {
		if isHexOID(headLine) {
			return "", true
		}
		return "", false
	}
	refName := strings.TrimSpace(strings.TrimPrefix(headLine, "ref:"))
	if refName == "" || refName == "refs/heads/.invalid" || strings.Contains(refName, "..") {
		return "", false
	}
	branch, ok := strings.CutPrefix(refName, "refs/heads/")
	if !ok || branch == "" {
		return "", false
	}
	state := checkRefInMetadata(gitDir, commonDir, refName)
	if state == refMetadataInvalid {
		return "", false
	}
	return branch, true
}

type refMetadataState int

const (
	refMetadataMissing refMetadataState = iota
	refMetadataResolved
	refMetadataInvalid
)

func checkRefInMetadata(gitDir, commonDir, refName string) refMetadataState {
	relRef := filepath.FromSlash(refName)
	candidates := []string{filepath.Join(gitDir, relRef)}
	if commonDir != "" && commonDir != gitDir {
		candidates = append(candidates, filepath.Join(commonDir, relRef))
	}
	for _, refPath := range candidates {
		raw, err := os.ReadFile(refPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return refMetadataInvalid
		}
		content := strings.TrimSpace(string(raw))
		if isHexOID(content) {
			return refMetadataResolved
		}
		return refMetadataInvalid
	}

	packedDir := commonDir
	if packedDir == "" {
		packedDir = gitDir
	}
	rawPacked, err := os.ReadFile(filepath.Join(packedDir, "packed-refs"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return refMetadataMissing
		}
		return refMetadataInvalid
	}
	for line := range strings.Lines(string(rawPacked)) {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "^") {
			continue
		}
		oid, name, found := strings.Cut(trimmed, " ")
		if !found {
			continue
		}
		if strings.TrimSpace(name) == refName {
			if isHexOID(oid) {
				return refMetadataResolved
			}
			return refMetadataInvalid
		}
	}
	return refMetadataMissing
}

func RefContains(ctx context.Context, dir, ref, commit string) bool {
	canonical, err := resolveWorkingDir(ctx, dir, defaultCommandTimeout)
	if err != nil {
		return false
	}
	_, err = runGitArgs(ctx, canonical, "ref-contains", 0, "--no-optional-locks", "merge-base", "--is-ancestor", "--end-of-options", commit, ref)
	return err == nil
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
	return revParseCommit(ctx, dir, "resolve-head", "HEAD", timeout, 1)
}

func resolveCommitRef(ctx context.Context, dir, ref string, timeout time.Duration) (string, bool, error) {
	if err := validateRefArg(ref); err != nil {
		return "", false, err
	}
	return revParseCommit(ctx, dir, "resolve-ref", ref, timeout, 1, 128)
}

func revParseCommit(ctx context.Context, dir, op, ref string, timeout time.Duration, missingCodes ...int) (string, bool, error) {
	res, err := runGitArgs(ctx, dir, op, timeout, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err == nil {
		oid := strings.TrimSpace(string(res.stdout))
		return oid, oid != "", nil
	}
	if !isContextError(err) && slices.Contains(missingCodes, res.exitCode) {
		return "", false, nil
	}
	return "", false, err
}

func stageWorkspaceToTempIndex(
	ctx context.Context,
	dir, opPrefix, tempPattern, headOID string,
	headExists bool,
	excludePaths []string,
	prefixFlags []string,
	extraEnv map[string]string,
	alternateObjectsDir string,
	timeout time.Duration,
) (map[string]string, func(), error) {
	tmpDir, err := os.MkdirTemp("", tempPattern)
	if err != nil {
		return nil, nil, fmt.Errorf("checkpoint: create temp index dir: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(tmpDir) }

	indexEnv := make(map[string]string, len(extraEnv)+2)
	maps.Copy(indexEnv, extraEnv)
	indexEnv["GIT_INDEX_FILE"] = filepath.Join(tmpDir, "index")

	if alternateObjectsDir != "" {
		tmpObjects := filepath.Join(tmpDir, "objects")
		if err := os.MkdirAll(filepath.Join(tmpObjects, "info"), 0o700); err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("checkpoint: create temp objects dir: %w", err)
		}
		if err := os.WriteFile(filepath.Join(tmpObjects, "info", "alternates"), []byte(alternateObjectsDir+"\n"), 0o600); err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("checkpoint: write temp alternates: %w", err)
		}
		indexEnv["GIT_OBJECT_DIRECTORY"] = tmpObjects
	}

	baseFlags := slices.Concat(prefixFlags, scratchIndexConfigFlags)
	sparse := isSparseCheckout(ctx, dir, timeout)
	if headExists {
		if _, err := runGit(ctx, gitExecOptions{
			op:      opPrefix + ".read-tree",
			dir:     dir,
			args:    slices.Concat(baseFlags, []string{"read-tree", headOID}),
			env:     indexEnv,
			timeout: timeout,
		}); err != nil {
			cleanup()
			return nil, nil, err
		}
		if sparse {
			if err := preserveSkipWorktreeBits(ctx, dir, opPrefix, indexEnv, baseFlags, timeout); err != nil {
				cleanup()
				return nil, nil, err
			}
		}
	}

	nestedRepos, err := listUntrackedNestedGitRepos(ctx, dir, indexEnv, baseFlags, timeout)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	allExcludes := slices.Concat(filterIgnoredExcludePaths(ctx, dir, excludePaths, timeout), nestedRepos)
	excludeSpecs := normalizeExcludePathspecs(allExcludes)
	addArgs := []string{"add", "-A"}
	if sparse {
		addArgs = append(addArgs, "--sparse")
	}
	addArgs = append(addArgs, "--", ".")
	if _, err := runGit(ctx, gitExecOptions{
		op:      opPrefix + ".add",
		dir:     dir,
		args:    slices.Concat(baseFlags, addArgs, excludeSpecs),
		env:     indexEnv,
		timeout: timeout,
	}); err != nil {
		cleanup()
		return nil, nil, err
	}

	return indexEnv, cleanup, nil
}

func preserveSkipWorktreeBits(
	ctx context.Context,
	dir, opPrefix string,
	indexEnv map[string]string,
	baseFlags []string,
	timeout time.Duration,
) error {
	realRes, err := runGit(ctx, gitExecOptions{
		op:      opPrefix + ".list-skip-worktree",
		dir:     dir,
		args:    []string{"--no-optional-locks", "-c", "advice.sparseIndexExpanded=false", "ls-files", "-t", "-z"},
		timeout: timeout,
	})
	if err != nil {
		return err
	}
	var skipPaths []string
	for entry := range bytes.SplitSeq(realRes.stdout, []byte{0}) {
		if len(entry) > 2 && entry[0] == 'S' && entry[1] == ' ' {
			skipPaths = append(skipPaths, string(entry[2:]))
		}
	}
	if len(skipPaths) == 0 {
		return nil
	}

	tempRes, err := runGit(ctx, gitExecOptions{
		op:      opPrefix + ".list-temp-index",
		dir:     dir,
		args:    slices.Concat(baseFlags, []string{"ls-files", "-z"}),
		env:     indexEnv,
		timeout: timeout,
	})
	if err != nil {
		return err
	}
	inTemp := make(map[string]struct{})
	for entry := range bytes.SplitSeq(tempRes.stdout, []byte{0}) {
		if len(entry) > 0 {
			inTemp[string(entry)] = struct{}{}
		}
	}

	var stdinBuf bytes.Buffer
	for _, p := range skipPaths {
		if _, ok := inTemp[p]; ok {
			stdinBuf.WriteString(p)
			stdinBuf.WriteByte(0)
		}
	}
	if stdinBuf.Len() == 0 {
		return nil
	}
	_, err = runGit(ctx, gitExecOptions{
		op:      opPrefix + ".apply-skip-worktree",
		dir:     dir,
		args:    slices.Concat(baseFlags, []string{"update-index", "--skip-worktree", "-z", "--stdin"}),
		env:     indexEnv,
		stdin:   stdinBuf.Bytes(),
		timeout: timeout,
	})
	return err
}

func listUntrackedNestedGitRepos(
	ctx context.Context,
	dir string,
	indexEnv map[string]string,
	baseFlags []string,
	timeout time.Duration,
) ([]string, error) {
	res, err := runGit(ctx, gitExecOptions{
		op:      "stage.list-untracked",
		dir:     dir,
		args:    slices.Concat(baseFlags, []string{"ls-files", "--others", "--exclude-standard", "-z"}),
		env:     indexEnv,
		timeout: timeout,
	})
	if err != nil {
		return nil, err
	}
	var nested []string
	for _, entry := range bytes.Split(res.stdout, []byte{0}) {
		if len(entry) == 0 || entry[len(entry)-1] != '/' {
			continue
		}
		rel := strings.TrimRight(string(entry), "/")
		if rel == "" {
			continue
		}
		if _, statErr := os.Stat(filepath.Join(dir, filepath.FromSlash(rel), ".git")); statErr == nil {
			nested = append(nested, rel)
		}
	}
	return nested, nil
}

func cleanRelativePath(p string) string {
	return strings.TrimRight(strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(p)), "./"), "/")
}

func normalizeExcludePathspecs(excludePaths []string) []string {
	if len(excludePaths) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(excludePaths))
	out := make([]string, 0, len(excludePaths))
	for _, p := range excludePaths {
		clean := cleanRelativePath(p)
		if clean == "" || clean == "." {
			continue
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, ":(top,exclude,literal)"+clean)
	}
	return out
}

// Filter out already-ignored exclude paths because `git add` rejects pathspecs targeting ignored directories.
func filterIgnoredExcludePaths(ctx context.Context, dir string, excludePaths []string, timeout time.Duration) []string {
	if len(excludePaths) == 0 {
		return nil
	}
	cleaned := make([]string, 0, len(excludePaths))
	var stdinBuf bytes.Buffer
	for _, p := range excludePaths {
		c := cleanRelativePath(p)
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
