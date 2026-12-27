package checkpoint

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	defaultRecentCommitsLimit = 100
	untrackedReadBufBytes     = 32 * 1024
)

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
	dirs, ok, err := discoverGitMetadataDirs(workdir)
	if err != nil {
		return WorkspaceGitStatus{}, err
	}
	if !ok {
		dirs, err = resolveRepoDirs(ctx, workdir, defaultCommandTimeout)
		if err != nil {
			return WorkspaceGitStatus{}, err
		}
	}
	repoRoot := dirs.repoRoot

	porcelain, err := inspectPorcelainV2(ctx, repoRoot, defaultCommandTimeout)
	if err != nil {
		return WorkspaceGitStatus{}, err
	}
	baseBranch, baseOK := detectBaseBranchFromMetadata(dirs.gitDir, dirs.commonDir)
	if !baseOK {
		baseBranch, err = detectBaseBranch(ctx, repoRoot, defaultCommandTimeout)
		if err != nil {
			return WorkspaceGitStatus{}, err
		}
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
		files, additions, deletions, err := inspectDirtySummary(ctx, repoRoot, porcelain, defaultCommandTimeout)
		if err != nil {
			return WorkspaceGitStatus{}, err
		}
		status.UncommittedFiles = files
		status.Additions = additions
		status.Deletions = deletions
	}
	return status, nil
}

func inspectDirtySummary(ctx context.Context, repoRoot string, porcelain porcelainStatus, timeout time.Duration) (int, int, int, error) {
	seen := make(map[string]struct{}, len(porcelain.untrackedPaths))
	var files, additions, deletions int

	addNumstat := func(entries []numstatEntry) {
		for _, entry := range entries {
			if _, ok := seen[entry.path]; ok {
				continue
			}
			seen[entry.path] = struct{}{}
			files++
			additions += entry.insertions
			deletions += entry.deletions
		}
	}

	if porcelain.hasTrackedDirty {
		baseRef := porcelain.headOID
		if baseRef == "" {
			var err error
			baseRef, err = emptyTreeOID(ctx, repoRoot, timeout)
			if err != nil {
				return 0, 0, 0, err
			}
		}
		entries, err := runNumstatDiff(ctx, repoRoot, "dirty-numstat", []string{baseRef}, timeout)
		if err != nil {
			return 0, 0, 0, err
		}
		addNumstat(entries)
	}

	if porcelain.hasStaged {
		targetArgs := []string{"--cached"}
		if porcelain.headOID != "" {
			targetArgs = []string{"--cached", porcelain.headOID}
		}
		entries, err := runNumstatDiff(ctx, repoRoot, "staged-numstat", targetArgs, timeout)
		if err != nil {
			return 0, 0, 0, err
		}
		addNumstat(entries)
	}

	var readBuf []byte
	for _, relPath := range porcelain.untrackedPaths {
		if _, ok := seen[relPath]; ok {
			continue
		}
		fullPath := filepath.Join(repoRoot, filepath.FromSlash(relPath))
		info, err := os.Lstat(fullPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return 0, 0, 0, err
		}
		if info.IsDir() {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			seen[relPath] = struct{}{}
			files++
			additions++
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if readBuf == nil {
			readBuf = make([]byte, untrackedReadBufBytes)
		}
		lines, ok, err := countUntrackedFileLines(ctx, fullPath, readBuf)
		if err != nil {
			return 0, 0, 0, err
		}
		if !ok {
			continue
		}
		seen[relPath] = struct{}{}
		files++
		additions += lines
	}

	return files, additions, deletions, nil
}

func runNumstatDiff(ctx context.Context, repoRoot, op string, targetArgs []string, timeout time.Duration) ([]numstatEntry, error) {
	args := slices.Concat([]string{"--no-optional-locks"}, buildBaseDiffArgs(false), []string{"--numstat", "-z", "-M"}, targetArgs)
	res, err := runGit(ctx, gitExecOptions{
		op:      op,
		dir:     repoRoot,
		args:    args,
		timeout: positiveDuration(timeout, defaultCommandTimeout),
	})
	if err != nil {
		return nil, err
	}
	return parseNumstatZ(res.stdout), nil
}

func countUntrackedFileLines(ctx context.Context, path string, buf []byte) (int, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, false, nil
		}
		return 0, false, err
	}
	defer f.Close()

	var checked, lines int
	var lastByte byte
	var nonEmpty bool

	for {
		if err := ctx.Err(); err != nil {
			return 0, false, err
		}
		n, readErr := f.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if checked < binaryCheckBytes {
				checkLen := min(len(chunk), binaryCheckBytes-checked)
				if bytes.IndexByte(chunk[:checkLen], 0) >= 0 {
					return 0, true, nil
				}
				checked += checkLen
			}
			lines += bytes.Count(chunk, []byte{'\n'})
			lastByte = chunk[n-1]
			nonEmpty = true
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return 0, false, readErr
		}
	}

	if nonEmpty && lastByte != '\n' {
		lines++
	}
	return lines, true, nil
}

type porcelainStatus struct {
	headOID         string
	branch          string
	detached        bool
	upstream        string
	ahead           int
	behind          int
	dirty           bool
	hasTrackedDirty bool
	hasStaged       bool
	untrackedPaths  []string
}

func inspectPorcelainV2(ctx context.Context, repoRoot string, timeout time.Duration) (porcelainStatus, error) {
	res, err := runGitArgs(ctx, repoRoot, "status-porcelain-v2", timeout,
		"--no-optional-locks", "-c", "core.fsmonitor=false", "status", "--porcelain=v2", "--branch", "-uall", "-z",
	)
	if err != nil {
		return porcelainStatus{}, err
	}

	var st porcelainStatus
	records := bytes.Split(res.stdout, []byte{0})
	for i := 0; i < len(records); i++ {
		if len(records[i]) == 0 {
			continue
		}
		rec := string(records[i])
		if oid, ok := strings.CutPrefix(rec, "# branch.oid "); ok {
			if oid != "(initial)" {
				st.headOID = oid
			}
			continue
		}
		if head, ok := strings.CutPrefix(rec, "# branch.head "); ok {
			if head == "(detached)" {
				st.detached = true
			} else {
				st.branch = head
			}
			continue
		}
		if up, ok := strings.CutPrefix(rec, "# branch.upstream "); ok {
			st.upstream = up
			continue
		}
		if ab, ok := strings.CutPrefix(rec, "# branch.ab "); ok {
			if fields := strings.Fields(ab); len(fields) == 2 {
				st.ahead, _ = strconv.Atoi(strings.TrimPrefix(fields[0], "+"))
				st.behind, _ = strconv.Atoi(strings.TrimPrefix(fields[1], "-"))
			}
			continue
		}
		if strings.HasPrefix(rec, "# ") {
			continue
		}

		st.dirty = true
		if path, ok := strings.CutPrefix(rec, "? "); ok {
			if path != "" && !strings.HasSuffix(path, "/") {
				st.untrackedPaths = append(st.untrackedPaths, path)
			}
			continue
		}
		if strings.HasPrefix(rec, "1 ") || strings.HasPrefix(rec, "2 ") || strings.HasPrefix(rec, "u ") {
			st.hasTrackedDirty = true
			if len(rec) >= 4 && rec[2] != '.' {
				st.hasStaged = true
			}
			if strings.HasPrefix(rec, "2 ") {
				i++
			}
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

func detectBaseBranchFromMetadata(gitDir, commonDir string) (string, bool) {
	if reftable, err := isReftableRepo(gitDir, commonDir); gitDir == "" || err != nil || reftable {
		return "", false
	}
	if target, state := readRemoteHeadSymref(gitDir, commonDir); state == refMetadataInvalid {
		return "", false
	} else if state == refMetadataResolved && target != "" {
		refState := checkRefInMetadata(gitDir, commonDir, "refs/remotes/"+target)
		if refState == refMetadataInvalid {
			return "", false
		}
		if refState == refMetadataResolved {
			return target, true
		}
	}
	for _, c := range []struct{ ref, name string }{
		{"refs/heads/main", "main"},
		{"refs/remotes/origin/main", "origin/main"},
		{"refs/heads/master", "master"},
		{"refs/remotes/origin/master", "origin/master"},
	} {
		state := checkRefInMetadata(gitDir, commonDir, c.ref)
		if state == refMetadataInvalid {
			return "", false
		}
		if state == refMetadataResolved {
			return c.name, true
		}
	}
	return "", true
}

func readRemoteHeadSymref(gitDir, commonDir string) (string, refMetadataState) {
	relRef := filepath.FromSlash("refs/remotes/origin/HEAD")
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
			return "", refMetadataInvalid
		}
		line := strings.TrimSpace(string(raw))
		rawTarget, ok := strings.CutPrefix(line, "ref:")
		if !ok {
			return "", refMetadataMissing
		}
		refName := strings.TrimSpace(rawTarget)
		if target, ok := strings.CutPrefix(refName, "refs/remotes/"); ok && target != "" && !strings.Contains(target, "..") {
			return target, refMetadataResolved
		}
		return "", refMetadataInvalid
	}
	return "", refMetadataMissing
}

func FetchRemote(ctx context.Context, repoRoot string) error {
	dirs, ok, err := discoverGitMetadataDirs(repoRoot)
	if err != nil {
		return err
	}
	target := dirs.repoRoot
	if !ok {
		target, err = RepoRoot(ctx, repoRoot)
		if err != nil {
			return err
		}
	}
	_, err = runGit(ctx, gitExecOptions{
		op:      "fetch-remote",
		dir:     target,
		args:    []string{"--no-optional-locks", "fetch", "--quiet"},
		env:     map[string]string{"GIT_TERMINAL_PROMPT": "0"},
		timeout: defaultCommandTimeout,
	})
	return err
}

func FastForwardToUpstream(ctx context.Context, repoRoot string, expected WorkspaceGitStatus) error {
	trimmed := strings.TrimSpace(expected.Upstream)
	if err := validateRefArg(trimmed); err != nil {
		return err
	}
	dirs, ok, err := discoverGitMetadataDirs(repoRoot)
	if err != nil {
		return err
	}
	target := dirs.repoRoot
	if !ok {
		target, err = RepoRoot(ctx, repoRoot)
		if err != nil {
			return err
		}
	}
	current, err := inspectPorcelainV2(ctx, target, defaultCommandTimeout)
	if err != nil {
		return err
	}
	if current.dirty || current.branch != expected.Branch || current.headOID != expected.HeadCommit || current.upstream != trimmed || current.ahead != 0 || current.behind <= 0 {
		return fmt.Errorf("workspace changed before fast-forward")
	}
	_, err = runGit(ctx, gitExecOptions{
		op:      "fast-forward-upstream",
		dir:     target,
		args:    []string{"--no-optional-locks", "merge", "--ff-only", "--no-autostash", "--no-overwrite-ignore", "--quiet", "--end-of-options", trimmed},
		env:     map[string]string{"GIT_TERMINAL_PROMPT": "0"},
		timeout: defaultCommandTimeout,
	})
	return err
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
