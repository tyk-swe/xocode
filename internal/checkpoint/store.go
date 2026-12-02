package checkpoint

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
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

	locksMu sync.Mutex
	locks   map[string]*sync.Mutex
}

var DefaultStore = NewStore()

func NewStore() *Store {
	return &Store{
		CaptureTimeout:  defaultCaptureTimeout,
		BaselineTimeout: defaultBaselineTimeout,
		CommandTimeout:  defaultCommandTimeout,
		AuthorName:      defaultAuthorName,
		AuthorEmail:     defaultAuthorEmail,
		locks:           make(map[string]*sync.Mutex),
	}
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
	s.locksMu.Unlock()

	mu.Lock()
	return mu.Unlock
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

func (s *Store) Capture(ctx context.Context, opts CaptureOptions) (*Checkpoint, error) {
	ref, err := RefName(opts.ThreadID, opts.Ordinal)
	if err != nil {
		return nil, err
	}
	timeout := positiveDuration(opts.Timeout, s.captureTimeout())
	if ctx == nil {
		ctx = context.Background()
	}
	capCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	dirs, err := resolveRepoDirs(capCtx, opts.RepoDir, timeout)
	if err != nil {
		return nil, err
	}
	workspaceDir, repoRoot := dirs.workspaceDir, dirs.repoRoot

	unlock := s.lockRepo(repoRoot)
	defer unlock()

	if opts.SkipIfExists {
		if existingOID, ok, err := resolveCommitRef(capCtx, repoRoot, ref, timeout); err != nil {
			return nil, err
		} else if ok {
			return s.inspectCheckpointCommit(capCtx, workspaceDir, repoRoot, opts.ThreadID, opts.Ordinal, ref, existingOID, timeout)
		}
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
		headOID, headExists, opts.ExcludePaths, nil, authorEnv, "", timeout,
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

	msg := cmp.Or(opts.Message, fmt.Sprintf("xocode checkpoint ref=%s thread=%s ordinal=%d", ref, opts.ThreadID, opts.Ordinal))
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

	refs, err := s.listRefsInDir(ctx, dirs.repoRoot, threadID, prefix)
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
	if len(deleted) == 0 {
		return nil, nil
	}
	if _, err := runGit(ctx, gitExecOptions{
		op:      "delete-refs",
		dir:     dirs.repoRoot,
		args:    []string{"update-ref", "--stdin"},
		stdin:   stdin.Bytes(),
		timeout: s.commandTimeout(),
	}); err != nil {
		return nil, err
	}
	return deleted, nil
}

func (s *Store) DeleteThreadRefs(ctx context.Context, repoDir, threadID string) ([]string, error) {
	return s.DeleteRefsAfter(ctx, repoDir, threadID, -1)
}

func CaptureBaseline(ctx context.Context, repoDir, threadID string, excludePaths ...string) (*Checkpoint, error) {
	return DefaultStore.CaptureBaseline(ctx, repoDir, threadID, excludePaths...)
}

func CaptureTurn(ctx context.Context, repoDir, threadID string, ordinal int, excludePaths ...string) (*Checkpoint, error) {
	return DefaultStore.CaptureTurn(ctx, repoDir, threadID, ordinal, excludePaths...)
}

func Capture(ctx context.Context, opts CaptureOptions) (*Checkpoint, error) {
	return DefaultStore.Capture(ctx, opts)
}

func HasRef(ctx context.Context, repoDir, ref string) (bool, error) {
	return DefaultStore.HasRef(ctx, repoDir, ref)
}

func ResolveRef(ctx context.Context, repoDir, ref string) (string, error) {
	return DefaultStore.ResolveRef(ctx, repoDir, ref)
}

func ListRefs(ctx context.Context, repoDir, threadID string) ([]CheckpointRefInfo, error) {
	return DefaultStore.ListRefs(ctx, repoDir, threadID)
}

func ListAllCheckpointRefs(ctx context.Context, repoDir string) ([]string, error) {
	return DefaultStore.ListAllCheckpointRefs(ctx, repoDir)
}

func DeleteRef(ctx context.Context, repoDir, ref string) error {
	return DefaultStore.DeleteRef(ctx, repoDir, ref)
}

func DeleteRefsAfter(ctx context.Context, repoDir, threadID string, keepOrdinal int) ([]string, error) {
	return DefaultStore.DeleteRefsAfter(ctx, repoDir, threadID, keepOrdinal)
}

func DeleteThreadRefs(ctx context.Context, repoDir, threadID string) ([]string, error) {
	return DefaultStore.DeleteThreadRefs(ctx, repoDir, threadID)
}
