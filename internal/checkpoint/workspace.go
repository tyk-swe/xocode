package checkpoint

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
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
	dirs, err := resolveRepoDirs(ctx, workdir, defaultCommandTimeout)
	if err != nil {
		return WorkspaceGitStatus{}, err
	}
	repoRoot := dirs.repoRoot

	porcelain, err := inspectPorcelainV2(ctx, repoRoot, defaultCommandTimeout)
	if err != nil {
		return WorkspaceGitStatus{}, err
	}
	baseBranch, err := detectBaseBranch(ctx, repoRoot, defaultCommandTimeout)
	if err != nil {
		return WorkspaceGitStatus{}, err
	}

	status := WorkspaceGitStatus{
		RepoRoot:     repoRoot,
		Branch:       porcelain.branch,
		DetachedHEAD: porcelain.detached,
		HeadCommit:   porcelain.headOID,
		BaseBranch:   baseBranch,
		Upstream:     porcelain.upstream,
		Ahead:        porcelain.ahead,
		Behind:       porcelain.behind,
		IsWorktree:   dirs.isWorktree,
	}

	if porcelain.dirty {
		diffRes, err := uncommittedDiffForRoot(ctx, repoRoot, dirs.commonDir, porcelain.headOID, porcelain.headOID != "", resolveDiffConfig([]DiffOption{WithStatOnly(true)}))
		if err != nil {
			return WorkspaceGitStatus{}, err
		}
		seen := make(map[string]struct{}, len(diffRes.Files))
		for _, f := range diffRes.Files {
			seen[f.Path] = struct{}{}
		}
		staged, stagedErr := stagedDiffForRoot(ctx, repoRoot, porcelain.headOID, porcelain.headOID != "")
		status.UncommittedFiles = len(diffRes.Files)
		status.Additions = diffRes.TotalInsertions
		status.Deletions = diffRes.TotalDeletions
		if stagedErr == nil {
			for _, f := range staged.Files {
				if _, ok := seen[f.Path]; ok {
					continue
				}
				seen[f.Path] = struct{}{}
				status.UncommittedFiles++
				status.Additions += f.Insertions
				status.Deletions += f.Deletions
			}
		}
	}
	return status, nil
}

func stagedDiffForRoot(ctx context.Context, repoRoot, headOID string, headExists bool) (DiffResult, error) {
	targetArgs := []string{"--cached"}
	if headExists {
		targetArgs = []string{"--cached", headOID}
	}
	baseArgs := slices.Concat([]string{"--no-optional-locks"}, buildBaseDiffArgs(false))
	return executeGitDiff(
		ctx, repoRoot, "staged-diff", baseArgs, targetArgs, nil,
		resolveDiffConfig([]DiffOption{WithStatOnly(true)}), defaultCommandTimeout,
		DiffResult{},
	)
}

type porcelainStatus struct {
	headOID  string
	branch   string
	detached bool
	upstream string
	ahead    int
	behind   int
	dirty    bool
}

func inspectPorcelainV2(ctx context.Context, repoRoot string, timeout time.Duration) (porcelainStatus, error) {
	res, err := runGitArgs(ctx, repoRoot, "status-porcelain-v2", timeout,
		"--no-optional-locks", "-c", "core.fsmonitor=false", "status", "--porcelain=v2", "--branch", "-uall",
	)
	if err != nil {
		return porcelainStatus{}, err
	}

	var st porcelainStatus
	for line := range strings.Lines(string(res.stdout)) {
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			continue
		}
		if oid, ok := strings.CutPrefix(line, "# branch.oid "); ok {
			if oid != "(initial)" {
				st.headOID = oid
			}
		} else if head, ok := strings.CutPrefix(line, "# branch.head "); ok {
			if head == "(detached)" {
				st.detached = true
			} else {
				st.branch = head
			}
		} else if up, ok := strings.CutPrefix(line, "# branch.upstream "); ok {
			st.upstream = up
		} else if ab, ok := strings.CutPrefix(line, "# branch.ab "); ok {
			if fields := strings.Fields(ab); len(fields) == 2 {
				st.ahead, _ = strconv.Atoi(strings.TrimPrefix(fields[0], "+"))
				st.behind, _ = strconv.Atoi(strings.TrimPrefix(fields[1], "-"))
			}
		} else if !strings.HasPrefix(line, "# ") {
			st.dirty = true
		}
	}
	if st.headOID == "" {
		st.detached = false
	}
	return st, nil
}

func UncommittedDiff(ctx context.Context, workdir string, opts ...DiffOption) (DiffResult, error) {
	dirs, err := resolveRepoDirs(ctx, workdir, defaultCommandTimeout)
	if err != nil {
		return DiffResult{}, err
	}
	headOID, headExists, err := resolveHeadCommit(ctx, dirs.repoRoot, defaultCommandTimeout)
	if err != nil {
		return DiffResult{}, err
	}
	return uncommittedDiffForRoot(ctx, dirs.repoRoot, dirs.commonDir, headOID, headExists, resolveDiffConfig(opts))
}

func uncommittedDiffForRoot(ctx context.Context, repoRoot, commonDir, headOID string, headExists bool, cfg diffConfig) (DiffResult, error) {
	indexEnv, cleanup, err := stageWorkspaceToTempIndex(
		ctx, repoRoot, "uncommitted-diff", "xocode-diff-index-*",
		headOID, headExists, cfg.excludePaths, []string{"--no-optional-locks"}, nil,
		filepath.Join(commonDir, "objects"), defaultCommandTimeout,
	)
	if err != nil {
		return DiffResult{}, err
	}
	defer cleanup()

	fromRef := ""
	targetArgs := []string{"--cached"}
	if headExists {
		fromRef = "HEAD"
		targetArgs = []string{"--cached", headOID}
	}
	baseArgs := slices.Concat([]string{"--no-optional-locks"}, scratchIndexConfigFlags, buildBaseDiffArgs(cfg.ignoreWhitespace))
	return executeGitDiff(
		ctx, repoRoot, "uncommitted-diff", baseArgs, targetArgs, indexEnv, cfg, defaultCommandTimeout,
		DiffResult{FromRef: fromRef, ToRef: "WORKING", FromCommit: headOID},
	)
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
		return DiffResult{FromRef: resolvedBaseRef, ToRef: "HEAD", Files: []FileDiffStat{}}, nil
	}

	fromOID, err := resolveMergeBase(ctx, repoRoot, baseOID, headOID, defaultCommandTimeout)
	if err != nil {
		return DiffResult{}, err
	}
	return diffTreeRefs(ctx, repoRoot, fromOID, headOID, resolvedBaseRef, "HEAD", fromOID, headOID, cfg, defaultCommandTimeout)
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

	res, err := runGitArgs(ctx, workspaceDir, "recent-commits", defaultCommandTimeout,
		"--no-optional-locks", "log", "-n", strconv.Itoa(limit),
		"--format=%H%x1f%h%x1f%s%x1f%an%x1f%ae%x1f%cI%x1e", "HEAD",
	)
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

	firstParent, err := readCommitFirstParent(ctx, repoRoot, commitOID, defaultCommandTimeout)
	if err != nil {
		return DiffResult{}, err
	}
	if firstParent != "" {
		parentOID, hasParent, err := resolveCommitRef(ctx, repoRoot, firstParent, defaultCommandTimeout)
		if err != nil {
			return DiffResult{}, err
		}
		if !hasParent {
			return DiffResult{}, fmt.Errorf("%w: parent commit %s for %s is not available locally", ErrInvalidRef, firstParent, sha)
		}
		return diffTreeRefs(ctx, repoRoot, parentOID, commitOID, parentOID, sha, parentOID, commitOID, cfg, defaultCommandTimeout)
	}

	emptyTree, err := emptyTreeOID(ctx, repoRoot, defaultCommandTimeout)
	if err != nil {
		return DiffResult{}, err
	}
	return diffTreeRefs(ctx, repoRoot, emptyTree, commitOID, "", sha, "", commitOID, cfg, defaultCommandTimeout)
}

func readCommitFirstParent(ctx context.Context, repoRoot, commitOID string, timeout time.Duration) (string, error) {
	res, err := runGitArgs(ctx, repoRoot, "commit-parent", timeout, "--no-optional-locks", "cat-file", "commit", commitOID)
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(string(res.stdout)) {
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			break
		}
		if parent, ok := strings.CutPrefix(trimmed, "parent "); ok {
			return strings.TrimSpace(parent), nil
		}
	}
	return "", nil
}

func ResolveOriginBaseBranch(ctx context.Context, repoRoot string) (string, error) {
	res, err := runGitArgs(ctx, repoRoot, "resolve-origin-base", defaultCommandTimeout,
		"--no-optional-locks", "for-each-ref", "--format=%(refname)%00%(symref:short)%00%(objecttype)",
		"refs/remotes/origin/HEAD",
		"refs/remotes/origin/main",
		"refs/remotes/origin/master",
	)
	if err != nil {
		if isContextError(err) {
			return "", err
		}
		return "", nil
	}
	present := make(map[string]bool)
	var originHeadTarget string
	for line := range strings.Lines(string(res.stdout)) {
		parts := strings.SplitN(strings.TrimRight(line, "\r\n"), "\x00", 3)
		if len(parts) < 3 {
			continue
		}
		refName, symref, objType := parts[0], parts[1], parts[2]
		if refName == "refs/remotes/origin/HEAD" && symref != "" {
			originHeadTarget = symref
		}
		if objType == "commit" || objType == "tag" {
			present[refName] = true
		}
	}
	if originHeadTarget != "" {
		if present["refs/remotes/"+originHeadTarget] {
			return originHeadTarget, nil
		}
		if _, ok, rerr := resolveCommitRef(ctx, repoRoot, originHeadTarget, defaultCommandTimeout); rerr != nil {
			if isContextError(rerr) {
				return "", rerr
			}
		} else if ok {
			return originHeadTarget, nil
		}
	}
	for _, c := range []struct{ ref, name string }{
		{"refs/remotes/origin/main", "origin/main"},
		{"refs/remotes/origin/master", "origin/master"},
	} {
		if present[c.ref] {
			return c.name, nil
		}
	}
	return "", nil
}

func detectBaseBranch(ctx context.Context, repoRoot string, timeout time.Duration) (string, error) {
	res, err := runGitArgs(ctx, repoRoot, "detect-base-branch", timeout,
		"--no-optional-locks", "for-each-ref", "--format=%(refname)%00%(symref:short)%00%(objecttype)",
		"refs/remotes/origin/HEAD",
		"refs/heads/main",
		"refs/remotes/origin/main",
		"refs/heads/master",
		"refs/remotes/origin/master",
	)
	if err != nil {
		if isContextError(err) {
			return "", err
		}
		return "", nil
	}

	present := make(map[string]bool)
	var originHeadTarget string
	for line := range strings.Lines(string(res.stdout)) {
		parts := strings.SplitN(strings.TrimRight(line, "\r\n"), "\x00", 3)
		if len(parts) < 3 {
			continue
		}
		refName, symref, objType := parts[0], parts[1], parts[2]
		if refName == "refs/remotes/origin/HEAD" && symref != "" {
			originHeadTarget = symref
		}
		if objType == "commit" || objType == "tag" {
			present[refName] = true
		}
	}

	if originHeadTarget != "" {
		if present["refs/remotes/"+originHeadTarget] {
			return originHeadTarget, nil
		}
		if _, ok, rerr := resolveCommitRef(ctx, repoRoot, originHeadTarget, timeout); rerr != nil {
			if isContextError(rerr) {
				return "", rerr
			}
		} else if ok {
			return originHeadTarget, nil
		}
	}

	for _, c := range []struct{ ref, name string }{
		{"refs/heads/main", "main"},
		{"refs/remotes/origin/main", "origin/main"},
		{"refs/heads/master", "master"},
		{"refs/remotes/origin/master", "origin/master"},
	} {
		if present[c.ref] {
			return c.name, nil
		}
	}
	return "", nil
}

func resolveMergeBase(ctx context.Context, repoRoot, baseOID, headOID string, timeout time.Duration) (string, error) {
	res, err := runGitArgs(ctx, repoRoot, "merge-base", timeout, "--no-optional-locks", "merge-base", baseOID, headOID)
	if err == nil {
		if oid := strings.TrimSpace(string(res.stdout)); oid != "" {
			return oid, nil
		}
	} else if isContextError(err) || res.exitCode != 1 {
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
