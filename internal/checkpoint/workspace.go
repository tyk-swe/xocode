package checkpoint

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const defaultRecentCommitsLimit = 100

type WorkspaceGitStatus struct {
	RepoRoot         string `json:"repoRoot,omitempty"`
	Branch           string `json:"branch,omitempty"`
	DetachedHEAD     bool   `json:"detachedHead,omitempty"`
	HeadCommit       string `json:"headCommit,omitempty"`
	BaseBranch       string `json:"baseBranch,omitempty"`
	Upstream         string `json:"upstream,omitempty"`
	Ahead            int    `json:"ahead"`
	Behind           int    `json:"behind"`
	UncommittedFiles int    `json:"uncommittedFiles"`
	Additions        int    `json:"additions"`
	Deletions        int    `json:"deletions"`
	IsWorktree       bool   `json:"isWorktree"`
}

type GitCommitSummary struct {
	SHA         string    `json:"sha"`
	ShortSHA    string    `json:"shortSha"`
	Subject     string    `json:"subject"`
	Author      string    `json:"author"`
	AuthorEmail string    `json:"authorEmail,omitempty"`
	CommittedAt time.Time `json:"committedAt"`
}

func InspectWorkspaceGit(ctx context.Context, workdir string) (WorkspaceGitStatus, error) {
	workspaceDir, err := resolveWorkingDir(ctx, workdir, defaultCommandTimeout)
	if err != nil {
		return WorkspaceGitStatus{}, err
	}
	repoRoot, err := RepoRoot(ctx, workspaceDir)
	if err != nil {
		return WorkspaceGitStatus{}, err
	}

	branch, err := CurrentBranch(ctx, repoRoot)
	if err != nil {
		return WorkspaceGitStatus{}, err
	}
	headOID, headExists, err := resolveHeadCommit(ctx, repoRoot, defaultCommandTimeout)
	if err != nil {
		return WorkspaceGitStatus{}, err
	}
	isWorktree, err := detectIsLinkedWorktree(ctx, repoRoot, defaultCommandTimeout)
	if err != nil {
		return WorkspaceGitStatus{}, err
	}
	baseBranch, err := detectBaseBranch(ctx, repoRoot, defaultCommandTimeout)
	if err != nil {
		return WorkspaceGitStatus{}, err
	}
	upstream, ahead, behind, err := detectUpstreamAheadBehind(ctx, repoRoot, defaultCommandTimeout)
	if err != nil {
		return WorkspaceGitStatus{}, err
	}

	status := WorkspaceGitStatus{
		RepoRoot:     repoRoot,
		Branch:       branch,
		DetachedHEAD: branch == "" && headExists,
		HeadCommit:   headOID,
		BaseBranch:   baseBranch,
		Upstream:     upstream,
		Ahead:        ahead,
		Behind:       behind,
		IsWorktree:   isWorktree,
	}

	dirty, err := hasWorkingTreeChanges(ctx, repoRoot, defaultCommandTimeout)
	if err != nil {
		return WorkspaceGitStatus{}, err
	}
	if dirty {
		diffRes, err := UncommittedDiff(ctx, repoRoot, WithStatOnly(true))
		if err != nil {
			return WorkspaceGitStatus{}, err
		}
		status.UncommittedFiles = len(diffRes.Files)
		status.Additions = diffRes.TotalInsertions
		status.Deletions = diffRes.TotalDeletions
	}

	return status, nil
}

func UncommittedDiff(ctx context.Context, workdir string, opts ...DiffOption) (DiffResult, error) {
	cfg := resolveDiffConfig(opts)
	repoRoot, err := RepoRoot(ctx, workdir)
	if err != nil {
		return DiffResult{}, err
	}

	headOID, headExists, err := resolveHeadCommit(ctx, repoRoot, defaultCommandTimeout)
	if err != nil {
		return DiffResult{}, err
	}

	tmpDir, err := os.MkdirTemp("", "xocode-diff-index-*")
	if err != nil {
		return DiffResult{}, fmt.Errorf("checkpoint: create temp index dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	tempIndexPath := filepath.Join(tmpDir, "index")
	indexEnv := map[string]string{
		"GIT_INDEX_FILE": tempIndexPath,
	}

	if headExists {
		readArgs := append([]string{"--no-optional-locks"}, scratchIndexConfigFlags...)
		readArgs = append(readArgs, "read-tree", headOID)
		if _, err := runGit(ctx, gitExecOptions{
			op:      "uncommitted-diff.read-tree",
			dir:     repoRoot,
			args:    readArgs,
			env:     indexEnv,
			timeout: defaultCommandTimeout,
		}); err != nil {
			return DiffResult{}, err
		}
	}

	activeExcludes := filterIgnoredExcludePaths(ctx, repoRoot, cfg.excludePaths, defaultCommandTimeout)
	excludeSpecs := normalizeExcludePathspecs(activeExcludes)

	addArgs := append([]string{"--no-optional-locks"}, scratchIndexConfigFlags...)
	addArgs = append(addArgs, "add", "-A", "--", ".")
	addArgs = append(addArgs, excludeSpecs...)
	if _, err := runGit(ctx, gitExecOptions{
		op:      "uncommitted-diff.add",
		dir:     repoRoot,
		args:    addArgs,
		env:     indexEnv,
		timeout: defaultCommandTimeout,
	}); err != nil {
		return DiffResult{}, err
	}

	fromRef := ""
	var diffTargetArgs []string
	if headExists {
		fromRef = "HEAD"
		diffTargetArgs = []string{"--cached", headOID}
	} else {
		diffTargetArgs = []string{"--cached"}
	}

	pathspecs := buildDiffPathspecs(cfg.filePaths, cfg.excludePaths)

	baseArgs := append([]string{"--no-optional-locks"}, scratchIndexConfigFlags...)
	baseArgs = append(baseArgs, buildBaseDiffArgs(cfg.ignoreWhitespace)...)

	numstatArgs := append(append([]string{}, baseArgs...), "--numstat", "-z", "-M")
	numstatArgs = append(numstatArgs, diffTargetArgs...)
	numstatArgs = append(numstatArgs, pathspecs...)

	numstatRes, err := runGit(ctx, gitExecOptions{
		op:      "uncommitted-diff.numstat",
		dir:     repoRoot,
		args:    numstatArgs,
		env:     indexEnv,
		timeout: defaultCommandTimeout,
	})
	if err != nil {
		return DiffResult{}, err
	}

	statusArgs := append(append([]string{}, baseArgs...), "--name-status", "-z", "-M")
	statusArgs = append(statusArgs, diffTargetArgs...)
	statusArgs = append(statusArgs, pathspecs...)

	statusRes, err := runGit(ctx, gitExecOptions{
		op:      "uncommitted-diff.name-status",
		dir:     repoRoot,
		args:    statusArgs,
		env:     indexEnv,
		timeout: defaultCommandTimeout,
	})
	if err != nil {
		return DiffResult{}, err
	}

	files := mergeNumstatAndStatus(parseNumstatZ(numstatRes.stdout), parseNameStatusZ(statusRes.stdout))
	result := DiffResult{
		FromRef:    fromRef,
		ToRef:      "WORKING",
		FromCommit: headOID,
		Files:      files,
	}
	for _, f := range files {
		result.TotalInsertions += f.Insertions
		result.TotalDeletions += f.Deletions
	}

	if !cfg.skipPatch && len(files) > 0 {
		patchArgs := append(append([]string{}, baseArgs...), "--patch", "-M")
		patchArgs = append(patchArgs, diffTargetArgs...)
		patchArgs = append(patchArgs, pathspecs...)

		patchText, truncated, err := runPatchDiff(ctx, repoRoot, patchArgs, indexEnv, cfg.maxPatchBytes)
		if err != nil {
			return DiffResult{}, err
		}
		result.Patch = patchText
		result.Truncated = truncated
	}

	return result, nil
}

func BranchDiff(ctx context.Context, workdir, baseRef string, opts ...DiffOption) (DiffResult, error) {
	cfg := resolveDiffConfig(opts)
	repoRoot, err := RepoRoot(ctx, workdir)
	if err != nil {
		return DiffResult{}, err
	}

	resolvedBaseRef := strings.TrimSpace(baseRef)
	if resolvedBaseRef == "" {
		detected, err := detectBaseBranch(ctx, repoRoot, defaultCommandTimeout)
		if err != nil {
			return DiffResult{}, err
		}
		if detected == "" {
			return DiffResult{}, fmt.Errorf("%w: unable to detect base branch", ErrInvalidRef)
		}
		resolvedBaseRef = detected
	}
	if err := validateRefArg(resolvedBaseRef); err != nil {
		return DiffResult{}, err
	}

	baseOID, ok, err := resolveCommitRef(ctx, repoRoot, resolvedBaseRef, defaultCommandTimeout)
	if err != nil {
		return DiffResult{}, err
	}
	if !ok {
		return DiffResult{}, fmt.Errorf("%w: %s", ErrInvalidRef, resolvedBaseRef)
	}

	headOID, headExists, err := resolveHeadCommit(ctx, repoRoot, defaultCommandTimeout)
	if err != nil {
		return DiffResult{}, err
	}
	if !headExists {
		return DiffResult{
			FromRef: resolvedBaseRef,
			ToRef:   "HEAD",
			Files:   []FileDiffStat{},
		}, nil
	}

	fromOID, err := resolveMergeBase(ctx, repoRoot, baseOID, headOID, defaultCommandTimeout)
	if err != nil {
		return DiffResult{}, err
	}

	return diffTreeRefs(ctx, repoRoot, fromOID, headOID, resolvedBaseRef, "HEAD", fromOID, headOID, cfg)
}

func RecentCommits(ctx context.Context, workdir string, limit int) ([]GitCommitSummary, error) {
	workspaceDir, err := resolveWorkingDir(ctx, workdir, defaultCommandTimeout)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = defaultRecentCommitsLimit
	}

	_, headExists, err := resolveHeadCommit(ctx, workspaceDir, defaultCommandTimeout)
	if err != nil {
		return nil, err
	}
	if !headExists {
		return []GitCommitSummary{}, nil
	}

	res, err := runGit(ctx, gitExecOptions{
		op:  "recent-commits",
		dir: workspaceDir,
		args: []string{
			"--no-optional-locks",
			"log",
			"-n", strconv.Itoa(limit),
			"--format=%H%x1f%h%x1f%s%x1f%an%x1f%ae%x1f%cI%x1e",
			"HEAD",
		},
		timeout: defaultCommandTimeout,
	})
	if err != nil {
		return nil, err
	}

	records := bytes.Split(res.stdout, []byte{0x1e})
	commits := make([]GitCommitSummary, 0, len(records))
	for _, rec := range records {
		trimmed := bytes.TrimSpace(rec)
		if len(trimmed) == 0 {
			continue
		}
		fields := bytes.Split(trimmed, []byte{0x1f})
		if len(fields) < 6 {
			continue
		}
		committedAt, _ := time.Parse(time.RFC3339, strings.TrimSpace(string(fields[5])))
		commits = append(commits, GitCommitSummary{
			SHA:         strings.TrimSpace(string(fields[0])),
			ShortSHA:    strings.TrimSpace(string(fields[1])),
			Subject:     string(fields[2]),
			Author:      string(fields[3]),
			AuthorEmail: string(fields[4]),
			CommittedAt: committedAt,
		})
	}
	return commits, nil
}

func CommitDiff(ctx context.Context, workdir, sha string, opts ...DiffOption) (DiffResult, error) {
	if err := validateRefArg(sha); err != nil {
		return DiffResult{}, err
	}
	cfg := resolveDiffConfig(opts)
	repoRoot, err := RepoRoot(ctx, workdir)
	if err != nil {
		return DiffResult{}, err
	}

	commitOID, ok, err := resolveCommitRef(ctx, repoRoot, sha, defaultCommandTimeout)
	if err != nil {
		return DiffResult{}, err
	}
	if !ok {
		return DiffResult{}, fmt.Errorf("%w: %s", ErrInvalidRef, sha)
	}

	parentOID, hasParent, err := resolveCommitRef(ctx, repoRoot, commitOID+"^", defaultCommandTimeout)
	if err != nil {
		return DiffResult{}, err
	}
	if hasParent {
		return diffTreeRefs(ctx, repoRoot, parentOID, commitOID, parentOID, sha, parentOID, commitOID, cfg)
	}

	emptyTree, err := emptyTreeOID(ctx, repoRoot, defaultCommandTimeout)
	if err != nil {
		return DiffResult{}, err
	}
	return diffTreeRefs(ctx, repoRoot, emptyTree, commitOID, "", sha, "", commitOID, cfg)
}

func ListBranches(ctx context.Context, workdir string) ([]string, error) {
	workspaceDir, err := resolveWorkingDir(ctx, workdir, defaultCommandTimeout)
	if err != nil {
		return nil, err
	}
	res, err := runGit(ctx, gitExecOptions{
		op:  "list-branches",
		dir: workspaceDir,
		args: []string{
			"--no-optional-locks",
			"for-each-ref",
			"--format=%(refname:short)",
			"--sort=-committerdate",
			"refs/heads",
		},
		timeout: defaultCommandTimeout,
	})
	if err != nil {
		return nil, err
	}

	raw := strings.TrimSpace(string(res.stdout))
	if raw == "" {
		return []string{}, nil
	}
	lines := strings.Split(raw, "\n")
	branches := make([]string, 0, len(lines))
	for _, line := range lines {
		name := strings.TrimSpace(line)
		if name != "" {
			branches = append(branches, name)
		}
	}
	return branches, nil
}

func resolveDiffConfig(opts []DiffOption) diffConfig {
	cfg := diffConfig{
		maxPatchBytes: DefaultMaxPatchBytes,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

func diffTreeRefs(
	ctx context.Context,
	repoRoot, fromTree, toTree, fromRef, toRef, fromCommit, toCommit string,
	cfg diffConfig,
) (DiffResult, error) {
	result := DiffResult{
		FromRef:    fromRef,
		ToRef:      toRef,
		FromCommit: fromCommit,
		ToCommit:   toCommit,
		Files:      []FileDiffStat{},
	}
	if fromTree == toTree {
		return result, nil
	}

	pathspecs := buildDiffPathspecs(cfg.filePaths, cfg.excludePaths)
	baseArgs := append([]string{"--no-optional-locks"}, buildBaseDiffArgs(cfg.ignoreWhitespace)...)

	numstatArgs := append(append([]string{}, baseArgs...), "--numstat", "-z", "-M", fromTree, toTree)
	numstatArgs = append(numstatArgs, pathspecs...)
	numstatRes, err := runGit(ctx, gitExecOptions{
		op:      "diff.numstat",
		dir:     repoRoot,
		args:    numstatArgs,
		timeout: defaultCommandTimeout,
	})
	if err != nil {
		return DiffResult{}, err
	}

	statusArgs := append(append([]string{}, baseArgs...), "--name-status", "-z", "-M", fromTree, toTree)
	statusArgs = append(statusArgs, pathspecs...)
	statusRes, err := runGit(ctx, gitExecOptions{
		op:      "diff.name-status",
		dir:     repoRoot,
		args:    statusArgs,
		timeout: defaultCommandTimeout,
	})
	if err != nil {
		return DiffResult{}, err
	}

	files := mergeNumstatAndStatus(parseNumstatZ(numstatRes.stdout), parseNameStatusZ(statusRes.stdout))
	result.Files = files
	for _, f := range files {
		result.TotalInsertions += f.Insertions
		result.TotalDeletions += f.Deletions
	}

	if !cfg.skipPatch && len(files) > 0 {
		patchArgs := append(append([]string{}, baseArgs...), "--patch", "-M", fromTree, toTree)
		patchArgs = append(patchArgs, pathspecs...)
		patchText, truncated, err := runPatchDiff(ctx, repoRoot, patchArgs, nil, cfg.maxPatchBytes)
		if err != nil {
			return DiffResult{}, err
		}
		result.Patch = patchText
		result.Truncated = truncated
	}

	return result, nil
}

func runPatchDiff(
	ctx context.Context,
	repoRoot string,
	args []string,
	env map[string]string,
	maxBytes int,
) (string, bool, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxPatchBytes
	}
	patchRes, err := runGit(ctx, gitExecOptions{
		op:             "diff.patch",
		dir:            repoRoot,
		args:           args,
		env:            env,
		timeout:        defaultCommandTimeout,
		maxStdoutBytes: maxBytes + 1,
		truncateStdout: true,
	})
	if err != nil {
		return "", false, err
	}
	if patchRes.stdoutTruncated || len(patchRes.stdout) > maxBytes {
		return truncateUTF8WithMarker(patchRes.stdout, maxBytes, diffTruncatedMarker), true, nil
	}
	return string(patchRes.stdout), false, nil
}

func detectIsLinkedWorktree(ctx context.Context, repoRoot string, timeout time.Duration) (bool, error) {
	res, err := runGit(ctx, gitExecOptions{
		op:      "detect-worktree",
		dir:     repoRoot,
		args:    []string{"--no-optional-locks", "rev-parse", "--git-dir", "--git-common-dir"},
		timeout: timeout,
	})
	if err != nil {
		return false, err
	}
	lines := strings.Split(strings.TrimSpace(string(res.stdout)), "\n")
	if len(lines) < 2 {
		return false, nil
	}
	resolveGitPath := func(raw string) (string, error) {
		p := strings.TrimSpace(raw)
		if !filepath.IsAbs(p) {
			p = filepath.Join(repoRoot, p)
		}
		return CanonicalizePath(p)
	}
	gitDir, err := resolveGitPath(lines[0])
	if err != nil {
		return false, err
	}
	commonDir, err := resolveGitPath(lines[1])
	if err != nil {
		return false, err
	}
	return gitDir != commonDir, nil
}

func detectBaseBranch(ctx context.Context, repoRoot string, timeout time.Duration) (string, error) {
	res, err := runGit(ctx, gitExecOptions{
		op:      "detect-origin-head",
		dir:     repoRoot,
		args:    []string{"--no-optional-locks", "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"},
		timeout: timeout,
	})
	if err == nil {
		ref := strings.TrimSpace(string(res.stdout))
		if ref != "" {
			if _, ok, rerr := resolveCommitRef(ctx, repoRoot, ref, timeout); rerr == nil && ok {
				return ref, nil
			}
		}
	} else if errors.Is(err, ErrTimeout) || errors.Is(err, context.Canceled) {
		return "", err
	}

	candidates := []string{"main", "origin/main", "master", "origin/master"}
	for _, candidate := range candidates {
		if _, ok, rerr := resolveCommitRef(ctx, repoRoot, candidate, timeout); rerr != nil {
			if errors.Is(rerr, ErrTimeout) || errors.Is(rerr, context.Canceled) {
				return "", rerr
			}
			continue
		} else if ok {
			return candidate, nil
		}
	}
	return "", nil
}

func detectUpstreamAheadBehind(ctx context.Context, repoRoot string, timeout time.Duration) (string, int, int, error) {
	res, err := runGit(ctx, gitExecOptions{
		op:      "detect-upstream",
		dir:     repoRoot,
		args:    []string{"--no-optional-locks", "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}"},
		timeout: timeout,
	})
	if err != nil {
		if errors.Is(err, ErrTimeout) || errors.Is(err, context.Canceled) {
			return "", 0, 0, err
		}
		return "", 0, 0, nil
	}
	upstream := strings.TrimSpace(string(res.stdout))
	if upstream == "" {
		return "", 0, 0, nil
	}

	countRes, err := runGit(ctx, gitExecOptions{
		op:      "ahead-behind",
		dir:     repoRoot,
		args:    []string{"--no-optional-locks", "rev-list", "--left-right", "--count", "@{u}...HEAD"},
		timeout: timeout,
	})
	if err != nil {
		if errors.Is(err, ErrTimeout) || errors.Is(err, context.Canceled) {
			return upstream, 0, 0, err
		}
		return upstream, 0, 0, nil
	}
	fields := strings.Fields(strings.TrimSpace(string(countRes.stdout)))
	if len(fields) != 2 {
		return upstream, 0, 0, nil
	}
	behind, _ := strconv.Atoi(fields[0])
	ahead, _ := strconv.Atoi(fields[1])
	return upstream, ahead, behind, nil
}

func hasWorkingTreeChanges(ctx context.Context, repoRoot string, timeout time.Duration) (bool, error) {
	res, err := runGit(ctx, gitExecOptions{
		op:      "status-porcelain",
		dir:     repoRoot,
		args:    []string{"--no-optional-locks", "-c", "core.fsmonitor=false", "status", "--porcelain=v1", "-uall"},
		timeout: timeout,
	})
	if err != nil {
		return false, err
	}
	return len(bytes.TrimSpace(res.stdout)) > 0, nil
}

func resolveMergeBase(ctx context.Context, repoRoot, baseOID, headOID string, timeout time.Duration) (string, error) {
	res, err := runGit(ctx, gitExecOptions{
		op:      "merge-base",
		dir:     repoRoot,
		args:    []string{"--no-optional-locks", "merge-base", baseOID, headOID},
		timeout: timeout,
	})
	if err == nil {
		if oid := strings.TrimSpace(string(res.stdout)); oid != "" {
			return oid, nil
		}
	} else if errors.Is(err, ErrTimeout) || errors.Is(err, context.Canceled) {
		return "", err
	} else if res.exitCode != 1 {
		return "", err
	}
	return baseOID, nil
}

func emptyTreeOID(ctx context.Context, repoRoot string, timeout time.Duration) (string, error) {
	res, err := runGit(ctx, gitExecOptions{
		op:      "empty-tree",
		dir:     repoRoot,
		args:    []string{"--no-optional-locks", "hash-object", "-t", "tree", "--stdin"},
		stdin:   []byte{},
		timeout: timeout,
	})
	if err != nil {
		return "", err
	}
	oid := strings.TrimSpace(string(res.stdout))
	if oid == "" {
		return "", errors.New("checkpoint: git hash-object returned empty tree oid")
	}
	return oid, nil
}
