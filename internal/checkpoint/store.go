package checkpoint

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Checkpoint struct {
	ThreadID     string
	Ordinal      int
	Ref          string
	CommitOID    string
	TreeOID      string
	ParentOID    string
	HeadOID      string
	RepoRoot     string
	WorkspaceDir string
	CapturedAt   time.Time
}

type CheckpointRefInfo struct {
	ThreadID  string
	Ordinal   int
	Ref       string
	CommitOID string
}

type CaptureOptions struct {
	RepoDir      string
	ThreadID     string
	Ordinal      int
	ParentRef    string
	ExcludePaths []string
	Message      string
	Timeout      time.Duration
	SkipIfExists bool
}

type Store struct {
	CaptureTimeout  time.Duration
	BaselineTimeout time.Duration
	CommandTimeout  time.Duration
	AuthorName      string
	AuthorEmail     string

	privatePaths []string

	locksMu          sync.Mutex
	locks            map[string]*sync.Mutex
	repoMutationHook func(repoRoot string) func()
}

func NewStore(privatePaths ...string) *Store {
	return &Store{
		CaptureTimeout:  defaultCaptureTimeout,
		BaselineTimeout: defaultBaselineTimeout,
		CommandTimeout:  defaultCommandTimeout,
		AuthorName:      defaultAuthorName,
		AuthorEmail:     defaultAuthorEmail,
		privatePaths:    canonicalizePaths(privatePaths),
		locks:           make(map[string]*sync.Mutex),
	}
}

func (s *Store) SetRepoMutationHook(fn func(repoRoot string) func()) {
	s.locksMu.Lock()
	defer s.locksMu.Unlock()
	s.repoMutationHook = fn
}

func (s *Store) privateExcludes(repoRoot string) []string {
	return slices.Collect(func(yield func(string) bool) {
		for _, private := range s.privatePaths {
			rel, err := filepath.Rel(repoRoot, private)
			if err == nil && rel != "." && PathContains(repoRoot, private) && !yield(rel) {
				return
			}
		}
	})
}

func (s *Store) lockRepo(key string) func() {
	s.locksMu.Lock()
	if s.locks == nil {
		s.locks = make(map[string]*sync.Mutex)
	}
	mu, ok := s.locks[key]
	if !ok {
		mu = &sync.Mutex{}
		s.locks[key] = mu
	}
	hook := s.repoMutationHook
	s.locksMu.Unlock()

	mu.Lock()
	var releaseHook func()
	if hook != nil {
		releaseHook = hook(key)
	}
	return func() {
		if releaseHook != nil {
			releaseHook()
		}
		mu.Unlock()
	}
}

func positiveDuration(d, fallback time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return fallback
}

func (s *Store) commandTimeout() time.Duration {
	return positiveDuration(s.CommandTimeout, defaultCommandTimeout)
}
func (s *Store) captureTimeout() time.Duration {
	return positiveDuration(s.CaptureTimeout, defaultCaptureTimeout)
}
func (s *Store) baselineTimeout() time.Duration {
	return positiveDuration(s.BaselineTimeout, defaultBaselineTimeout)
}
func (s *Store) authorName() string  { return cmp.Or(s.AuthorName, defaultAuthorName) }
func (s *Store) authorEmail() string { return cmp.Or(s.AuthorEmail, defaultAuthorEmail) }

func (s *Store) CaptureBaseline(ctx context.Context, repoDir, threadID string, excludePaths ...string) (*Checkpoint, error) {
	return s.Capture(ctx, CaptureOptions{
		RepoDir:      repoDir,
		ThreadID:     threadID,
		Ordinal:      0,
		ExcludePaths: excludePaths,
		Timeout:      s.baselineTimeout(),
		SkipIfExists: true,
	})
}

func (s *Store) previousRef(ctx context.Context, repoDir, threadID string, ordinal int) (string, error) {
	refs, err := s.ListRefs(ctx, repoDir, threadID)
	if err != nil {
		return "", err
	}
	for i := len(refs) - 1; i >= 0; i-- {
		if refs[i].Ordinal < ordinal {
			return refs[i].Ref, nil
		}
	}
	return RefName(threadID, ordinal-1)
}

func (s *Store) CaptureTurn(ctx context.Context, repoDir, threadID string, ordinal int, excludePaths ...string) (*Checkpoint, error) {
	if ordinal < 1 {
		return nil, fmt.Errorf("%w: turn ordinal must be >= 1, got %d", ErrInvalidOrdinal, ordinal)
	}
	parentRef, err := s.previousRef(ctx, repoDir, threadID, ordinal)
	if err != nil {
		return nil, err
	}
	return s.Capture(ctx, CaptureOptions{
		RepoDir:      repoDir,
		ThreadID:     threadID,
		Ordinal:      ordinal,
		ParentRef:    parentRef,
		ExcludePaths: excludePaths,
		Timeout:      s.captureTimeout(),
	})
}

func IsLinkedWorktree(ctx context.Context, repoDir string) (bool, error) {
	dirs, err := resolveRepoDirs(ctx, repoDir, defaultCommandTimeout)
	if err != nil {
		return false, err
	}
	return dirs.isWorktree, nil
}

func (s *Store) Capture(ctx context.Context, opts CaptureOptions) (*Checkpoint, error) {
	ref, err := RefName(opts.ThreadID, opts.Ordinal)
	if err != nil {
		return nil, err
	}
	return s.captureToRef(ctx, opts, ref)
}

func (s *Store) CaptureRedo(ctx context.Context, repoDir, threadID string, excludePaths ...string) (*Checkpoint, error) {
	ref, err := RedoRefName(threadID)
	if err != nil {
		return nil, err
	}
	return s.captureToRef(ctx, CaptureOptions{
		RepoDir:      repoDir,
		ThreadID:     threadID,
		Ordinal:      -1,
		ExcludePaths: excludePaths,
		Message:      fmt.Sprintf("xocode redo snapshot ref=%s thread=%s", ref, threadID),
		Timeout:      s.captureTimeout(),
		SkipIfExists: false,
	}, ref)
}

func (s *Store) captureToRef(ctx context.Context, opts CaptureOptions, ref string) (*Checkpoint, error) {
	defaultTimeout := s.captureTimeout()
	if opts.Ordinal == 0 {
		defaultTimeout = s.baselineTimeout()
	}
	timeout := positiveDuration(opts.Timeout, defaultTimeout)
	if ctx == nil {
		ctx = context.Background()
	}
	capCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	dirs, err := resolveRepoDirs(capCtx, opts.RepoDir, timeout)
	if err != nil {
		return nil, err
	}
	unlock := s.lockRepo(dirs.repoRoot)
	defer unlock()

	return s.captureRepo(capCtx, dirs, opts, ref, timeout)
}

func (s *Store) captureRepo(capCtx context.Context, dirs repoDirs, opts CaptureOptions, ref string, timeout time.Duration) (*Checkpoint, error) {
	workspaceDir, repoRoot := dirs.workspaceDir, dirs.repoRoot
	if opts.SkipIfExists {
		if existingOID, ok, err := resolveCommitRef(capCtx, repoRoot, ref, timeout); err != nil {
			return nil, err
		} else if ok {
			return s.inspectCheckpointCommit(capCtx, workspaceDir, repoRoot, opts.ThreadID, opts.Ordinal, ref, existingOID, timeout)
		}
	}

	submodules, err := listInitializedSubmodules(capCtx, repoRoot, timeout)
	if err != nil {
		return nil, err
	}
	parentExcludes := slices.Concat(opts.ExcludePaths, s.privateExcludes(repoRoot))
	var capturedSubmodules []string
	for _, relPath := range submodules {
		childExcludes, skip := childExcludePaths(relPath, parentExcludes)
		if skip {
			continue
		}
		subDir := filepath.Join(repoRoot, filepath.FromSlash(relPath))
		subDirs, err := resolveRepoDirs(capCtx, subDir, timeout)
		if err != nil {
			return nil, err
		}
		if _, err := s.captureRepo(capCtx, subDirs, CaptureOptions{
			RepoDir:      subDir,
			ThreadID:     opts.ThreadID,
			Ordinal:      opts.Ordinal,
			ParentRef:    opts.ParentRef,
			ExcludePaths: childExcludes,
			SkipIfExists: false,
			Message:      opts.Message,
		}, ref, timeout); err != nil {
			return nil, fmt.Errorf("checkpoint capture submodule %q: %w", relPath, err)
		}
		capturedSubmodules = append(capturedSubmodules, relPath)
	}

	headOID, headExists, err := resolveHeadCommit(capCtx, repoRoot, timeout)
	if err != nil {
		return nil, err
	}

	var parentOID string
	if opts.ParentRef != "" {
		if resolved, ok, err := resolveCommitRef(capCtx, repoRoot, opts.ParentRef, timeout); err != nil {
			return nil, err
		} else if ok {
			parentOID = resolved
		}
	}
	if parentOID == "" && headExists {
		parentOID = headOID
	}

	authorEnv := map[string]string{
		"GIT_AUTHOR_NAME":     s.authorName(),
		"GIT_AUTHOR_EMAIL":    s.authorEmail(),
		"GIT_COMMITTER_NAME":  s.authorName(),
		"GIT_COMMITTER_EMAIL": s.authorEmail(),
	}
	indexEnv, cleanup, err := stageWorkspaceToTempIndex(
		capCtx, repoRoot, "capture", "xocode-checkpoint-index-*",
		headOID, headExists, slices.Concat(opts.ExcludePaths, s.privateExcludes(repoRoot)), nil, authorEnv, "", timeout,
	)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	treeRes, err := runGit(capCtx, gitExecOptions{
		op:      "capture.write-tree",
		dir:     repoRoot,
		args:    slices.Concat(scratchIndexConfigFlags, []string{"write-tree"}),
		env:     indexEnv,
		timeout: timeout,
	})
	if err != nil {
		return nil, err
	}
	treeOID := strings.TrimSpace(string(treeRes.stdout))
	if treeOID == "" {
		return nil, errors.New("checkpoint: git write-tree returned empty tree oid")
	}

	defaultMsg := fmt.Sprintf("xocode checkpoint ref=%s thread=%s ordinal=%d", ref, opts.ThreadID, opts.Ordinal)
	if headOID != "" {
		defaultMsg += " head=" + headOID
	}
	msg := cmp.Or(opts.Message, defaultMsg)
	for _, relPath := range capturedSubmodules {
		msg += "\nsubmodule=" + relPath
	}
	commitArgs := []string{"commit-tree", treeOID}
	if parentOID != "" {
		commitArgs = append(commitArgs, "-p", parentOID)
	}
	commitArgs = append(commitArgs, "-m", msg)

	commitRes, err := runGit(capCtx, gitExecOptions{
		op:      "capture.commit-tree",
		dir:     repoRoot,
		args:    commitArgs,
		env:     indexEnv,
		timeout: timeout,
	})
	if err != nil {
		return nil, err
	}
	commitOID := strings.TrimSpace(string(commitRes.stdout))
	if commitOID == "" {
		return nil, errors.New("checkpoint: git commit-tree returned empty commit oid")
	}

	if _, err := runGitArgs(capCtx, repoRoot, "capture.update-ref", timeout, "update-ref", ref, commitOID); err != nil {
		return nil, err
	}

	return &Checkpoint{
		ThreadID:     opts.ThreadID,
		Ordinal:      opts.Ordinal,
		Ref:          ref,
		CommitOID:    commitOID,
		TreeOID:      treeOID,
		ParentOID:    parentOID,
		HeadOID:      headOID,
		RepoRoot:     repoRoot,
		WorkspaceDir: workspaceDir,
		CapturedAt:   time.Now().UTC(),
	}, nil
}

func listInitializedSubmodules(ctx context.Context, repoRoot string, timeout time.Duration) ([]string, error) {
	gitmodules := filepath.Join(repoRoot, ".gitmodules")
	if _, err := os.Stat(gitmodules); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	res, err := runGitArgs(ctx, repoRoot, "submodule.paths", timeout,
		"config", "--file", gitmodules, "--get-regexp", "--null", `^submodule\..*\.path$`,
	)
	if err != nil {
		if res != nil && res.exitCode == 1 {
			return nil, nil
		}
		return nil, err
	}
	var paths []string
	for entry := range bytes.SplitSeq(res.stdout, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		_, val, ok := bytes.Cut(entry, []byte{'\n'})
		if !ok {
			continue
		}
		rel := strings.TrimSpace(string(val))
		if rel == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(rel), ".git")); err == nil {
			paths = append(paths, rel)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return paths, nil
}

func childExcludePaths(submoduleRel string, parentExcludes []string) ([]string, bool) {
	sub := strings.Trim(filepath.ToSlash(filepath.Clean(submoduleRel)), "/")
	if sub == "" || sub == "." {
		return nil, false
	}
	prefix := sub + "/"
	var child []string
	for _, raw := range parentExcludes {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		p := strings.Trim(filepath.ToSlash(filepath.Clean(trimmed)), "/")
		if p == "" || p == "." {
			continue
		}
		if p == sub || strings.HasPrefix(sub, p+"/") {
			return nil, true
		}
		if rest, ok := strings.CutPrefix(p, prefix); ok && rest != "" {
			child = append(child, rest)
		}
	}
	return child, false
}

func (s *Store) inspectCheckpointCommit(
	ctx context.Context,
	workspaceDir, repoRoot, threadID string,
	ordinal int,
	ref, commitOID string,
	timeout time.Duration,
) (*Checkpoint, error) {
	res, err := runGitArgs(ctx, repoRoot, "capture.inspect", timeout,
		"-c", "log.showSignature=false", "log", "--no-walk", "--format=%T%x00%P%x00%ct", commitOID,
	)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(strings.TrimSpace(string(res.stdout)), "\x00")
	var treeOID, parentOID string
	capturedAt := time.Now().UTC()
	if len(parts) >= 1 {
		treeOID = parts[0]
	}
	if len(parts) >= 2 && parts[1] != "" {
		if fields := strings.Fields(parts[1]); len(fields) > 0 {
			parentOID = fields[0]
		}
	}
	if len(parts) >= 3 {
		if sec, err := strconv.ParseInt(strings.TrimSpace(parts[2]), 10, 64); err == nil {
			capturedAt = time.Unix(sec, 0).UTC()
		}
	}
	headOID, _, _ := resolveHeadCommit(ctx, repoRoot, timeout)
	return &Checkpoint{
		ThreadID:     threadID,
		Ordinal:      ordinal,
		Ref:          ref,
		CommitOID:    commitOID,
		TreeOID:      treeOID,
		ParentOID:    parentOID,
		HeadOID:      headOID,
		RepoRoot:     repoRoot,
		WorkspaceDir: workspaceDir,
		CapturedAt:   capturedAt,
	}, nil
}

func (s *Store) HasRef(ctx context.Context, repoDir, ref string) (bool, error) {
	workspaceDir, err := resolveWorkingDir(ctx, repoDir, s.commandTimeout())
	if err != nil {
		return false, err
	}
	_, ok, err := resolveCommitRef(ctx, workspaceDir, ref, s.commandTimeout())
	return ok, err
}

func (s *Store) ResolveRef(ctx context.Context, repoDir, ref string) (string, error) {
	workspaceDir, err := resolveWorkingDir(ctx, repoDir, s.commandTimeout())
	if err != nil {
		return "", err
	}
	oid, ok, err := resolveCommitRef(ctx, workspaceDir, ref, s.commandTimeout())
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("%w: %s", ErrCheckpointNotFound, ref)
	}
	return oid, nil
}

func (s *Store) ListRefs(ctx context.Context, repoDir, threadID string) ([]CheckpointRefInfo, error) {
	prefix, err := RefPrefix(threadID)
	if err != nil {
		return nil, err
	}
	workspaceDir, err := resolveWorkingDir(ctx, repoDir, s.commandTimeout())
	if err != nil {
		return nil, err
	}
	return s.listRefsInDir(ctx, workspaceDir, threadID, prefix)
}

func (s *Store) listRefsInDir(ctx context.Context, workspaceDir, threadID, prefix string) ([]CheckpointRefInfo, error) {
	res, err := runGitArgs(ctx, workspaceDir, "list-refs", s.commandTimeout(),
		"--no-optional-locks", "for-each-ref", "--format=%(refname)%00%(objectname)", prefix,
	)
	if err != nil {
		return nil, err
	}

	var refs []CheckpointRefInfo
	for _, line := range bytes.Split(res.stdout, []byte{'\n'}) {
		refBytes, oidBytes, ok := bytes.Cut(line, []byte{0})
		if !ok {
			continue
		}
		refName := string(refBytes)
		ordinal, ok := ParseRefOrdinal(threadID, refName)
		if !ok {
			continue
		}
		refs = append(refs, CheckpointRefInfo{
			ThreadID:  threadID,
			Ordinal:   ordinal,
			Ref:       refName,
			CommitOID: string(oidBytes),
		})
	}
	slices.SortFunc(refs, func(a, b CheckpointRefInfo) int { return cmp.Compare(a.Ordinal, b.Ordinal) })
	return refs, nil
}

func (s *Store) ListAllCheckpointRefs(ctx context.Context, repoDir string) ([]string, error) {
	workspaceDir, err := resolveWorkingDir(ctx, repoDir, s.commandTimeout())
	if err != nil {
		return nil, err
	}
	res, err := runGitArgs(ctx, workspaceDir, "list-all-refs", s.commandTimeout(),
		"for-each-ref", "--format=%(refname)", CheckpointRefsPrefix,
	)
	if err != nil {
		return nil, err
	}
	var refs []string
	for line := range strings.Lines(string(res.stdout)) {
		if ref := strings.TrimSpace(line); ref != "" {
			refs = append(refs, ref)
		}
	}
	return refs, nil
}

func (s *Store) DeleteRef(ctx context.Context, repoDir, ref string) error {
	if err := validateRefArg(ref); err != nil {
		return err
	}
	workspaceDir, err := resolveWorkingDir(ctx, repoDir, s.commandTimeout())
	if err != nil {
		return err
	}
	res, err := runGitArgs(ctx, workspaceDir, "delete-ref", s.commandTimeout(), "update-ref", "-d", ref)
	if err != nil {
		if res.exitCode == 1 || strings.Contains(strings.ToLower(string(res.stderr)), "cannot lock ref") {
			if _, exists, checkErr := resolveCommitRef(ctx, workspaceDir, ref, s.commandTimeout()); checkErr == nil && !exists {
				return nil
			}
		}
		return err
	}
	return nil
}

func (s *Store) DeleteRefsAfter(ctx context.Context, repoDir, threadID string, keepOrdinal int) ([]string, error) {
	prefix, err := RefPrefix(threadID)
	if err != nil {
		return nil, err
	}
	dirs, err := resolveRepoDirs(ctx, repoDir, s.commandTimeout())
	if err != nil {
		return nil, err
	}

	unlock := s.lockRepo(dirs.repoRoot)
	defer unlock()

	return s.deleteRefsAfterRepo(ctx, dirs.repoRoot, threadID, prefix, keepOrdinal)
}

func (s *Store) deleteRefsAfterRepo(ctx context.Context, repoRoot, threadID, prefix string, keepOrdinal int) ([]string, error) {
	timeout := s.commandTimeout()
	submodules, err := listInitializedSubmodules(ctx, repoRoot, timeout)
	if err != nil {
		return nil, err
	}
	for _, relPath := range submodules {
		subDir := filepath.Join(repoRoot, filepath.FromSlash(relPath))
		if _, err := s.deleteRefsAfterRepo(ctx, subDir, threadID, prefix, keepOrdinal); err != nil &&
			!errors.Is(err, ErrNotGitRepo) && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	refs, err := s.listRefsInDir(ctx, repoRoot, threadID, prefix)
	if err != nil {
		return nil, err
	}

	var deleted []string
	var stdin bytes.Buffer
	for _, info := range refs {
		if info.Ordinal <= keepOrdinal {
			continue
		}
		deleted = append(deleted, info.Ref)
		stdin.WriteString("delete ")
		stdin.WriteString(info.Ref)
		stdin.WriteByte('\n')
	}
	if keepOrdinal < 0 {
		if redoRef, err := RedoRefName(threadID); err == nil {
			if _, exists, checkErr := resolveCommitRef(ctx, repoRoot, redoRef, timeout); checkErr == nil && exists {
				deleted = append(deleted, redoRef)
				stdin.WriteString("delete ")
				stdin.WriteString(redoRef)
				stdin.WriteByte('\n')
			}
		}
	}
	if len(deleted) == 0 {
		return nil, nil
	}
	if _, err := runGit(ctx, gitExecOptions{
		op:      "delete-refs",
		dir:     repoRoot,
		args:    []string{"update-ref", "--stdin"},
		stdin:   stdin.Bytes(),
		timeout: timeout,
	}); err != nil {
		return nil, err
	}
	return deleted, nil
}

func (s *Store) DeleteRedoRef(ctx context.Context, repoDir, threadID string) error {
	redoRef, err := RedoRefName(threadID)
	if err != nil {
		return err
	}
	dirs, err := resolveRepoDirs(ctx, repoDir, s.commandTimeout())
	if err != nil {
		return err
	}

	unlock := s.lockRepo(dirs.repoRoot)
	defer unlock()

	return s.deleteRefRecursive(ctx, dirs.repoRoot, redoRef)
}

func (s *Store) deleteRefRecursive(ctx context.Context, repoRoot, ref string) error {
	timeout := s.commandTimeout()
	submodules, err := listInitializedSubmodules(ctx, repoRoot, timeout)
	if err != nil {
		return err
	}
	for _, relPath := range submodules {
		subDir := filepath.Join(repoRoot, filepath.FromSlash(relPath))
		if err := s.deleteRefRecursive(ctx, subDir, ref); err != nil &&
			!errors.Is(err, ErrNotGitRepo) && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if _, exists, err := resolveCommitRef(ctx, repoRoot, ref, timeout); err != nil {
		return err
	} else if !exists {
		return nil
	}
	return s.DeleteRef(ctx, repoRoot, ref)
}

func (s *Store) DeleteThreadRefs(ctx context.Context, repoDir, threadID string) ([]string, error) {
	return s.DeleteRefsAfter(ctx, repoDir, threadID, -1)
}
