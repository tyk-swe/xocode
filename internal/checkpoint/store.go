package checkpoint

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Checkpoint describes a captured hidden-ref Git checkpoint snapshot.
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

// CheckpointRefInfo describes an existing checkpoint ref stored in a Git repository.
type CheckpointRefInfo struct {
	ThreadID  string
	Ordinal   int
	Ref       string
	CommitOID string
}

// CaptureOptions configures a checkpoint capture operation.
type CaptureOptions struct {
	RepoDir      string
	ThreadID     string
	Ordinal      int
	ParentRef    string   // Optional ref or commit OID to parent this checkpoint to.
	ExcludePaths []string // Relative paths excluded from snapshot capture.
	Message      string   // Optional commit message override.
	Timeout      time.Duration
	// SkipIfExists returns the existing checkpoint without recapturing when the ref already exists.
	SkipIfExists bool
}

// Store manages hidden-ref Git checkpoints, diffs, and restores with per-repository locking.
type Store struct {
	CaptureTimeout  time.Duration
	BaselineTimeout time.Duration
	CommandTimeout  time.Duration
	AuthorName      string
	AuthorEmail     string

	locksMu sync.Mutex
	locks   map[string]*sync.Mutex
}

// DefaultStore is the shared Store used by package-level convenience functions.
var DefaultStore = NewStore()

// NewStore creates a new Store with sensible defaults.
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

func (s *Store) commandTimeout() time.Duration {
	if s.CommandTimeout > 0 {
		return s.CommandTimeout
	}
	return defaultCommandTimeout
}

func (s *Store) captureTimeout() time.Duration {
	if s.CaptureTimeout > 0 {
		return s.CaptureTimeout
	}
	return defaultCaptureTimeout
}

func (s *Store) baselineTimeout() time.Duration {
	if s.BaselineTimeout > 0 {
		return s.BaselineTimeout
	}
	return defaultBaselineTimeout
}

func (s *Store) authorName() string {
	if s.AuthorName != "" {
		return s.AuthorName
	}
	return defaultAuthorName
}

func (s *Store) authorEmail() string {
	if s.AuthorEmail != "" {
		return s.AuthorEmail
	}
	return defaultAuthorEmail
}

// CaptureBaseline captures the pre-first-turn baseline checkpoint (ordinal 0) for threadID.
// If ordinal 0 already exists, it returns the existing checkpoint without overwriting it.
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

// CaptureTurn captures a turn-end checkpoint at ordinal (must be >= 1), parented to
// the previous checkpoint (ordinal - 1) if present.
func (s *Store) CaptureTurn(ctx context.Context, repoDir, threadID string, ordinal int, excludePaths ...string) (*Checkpoint, error) {
	if ordinal < 1 {
		return nil, fmt.Errorf("%w: turn ordinal must be >= 1, got %d", ErrInvalidOrdinal, ordinal)
	}
	parentRef, err := RefName(threadID, ordinal-1)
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

// Capture snapshots the working tree (tracked + untracked non-ignored files) into a hidden Git ref
// using an isolated temporary GIT_INDEX_FILE. The user's real Git index, stash, and active branch
// are never modified.
func (s *Store) Capture(ctx context.Context, opts CaptureOptions) (*Checkpoint, error) {
	ref, err := RefName(opts.ThreadID, opts.Ordinal)
	if err != nil {
		return nil, err
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = s.captureTimeout()
	}

	// Bound the entire capture operation with a single deadline.
	if ctx == nil {
		ctx = context.Background()
	}
	capCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	workspaceDir, err := resolveWorkingDir(capCtx, opts.RepoDir, timeout)
	if err != nil {
		return nil, err
	}

	topRes, err := runGit(capCtx, gitExecOptions{
		op:      "capture.repo-root",
		dir:     workspaceDir,
		args:    []string{"rev-parse", "--show-toplevel"},
		timeout: timeout,
	})
	if err != nil {
		return nil, err
	}
	repoRoot, err := CanonicalizePath(strings.TrimSpace(string(topRes.stdout)))
	if err != nil {
		return nil, err
	}

	unlock := s.lockRepo(repoRoot)
	defer unlock()

	// If SkipIfExists is requested (e.g. baseline capture), return existing checkpoint metadata.
	if opts.SkipIfExists {
		if existingOID, ok, err := resolveCommitRef(capCtx, workspaceDir, ref, timeout); err != nil {
			return nil, err
		} else if ok {
			return s.inspectCheckpointCommit(capCtx, workspaceDir, repoRoot, opts.ThreadID, opts.Ordinal, ref, existingOID, timeout)
		}
	}

	headOID, headExists, err := resolveHeadCommit(capCtx, workspaceDir, timeout)
	if err != nil {
		return nil, err
	}

	// Resolve optional parent checkpoint commit before mutating anything.
	var parentOID string
	if opts.ParentRef != "" {
		if resolved, ok, err := resolveCommitRef(capCtx, workspaceDir, opts.ParentRef, timeout); err != nil {
			return nil, err
		} else if ok {
			parentOID = resolved
		}
	}
	if parentOID == "" && headExists {
		parentOID = headOID
	}

	// Create an isolated temporary directory for GIT_INDEX_FILE.
	// Note: the index file path must NOT exist yet when git first writes to it.
	tmpDir, err := os.MkdirTemp("", "xocode-checkpoint-index-*")
	if err != nil {
		return nil, fmt.Errorf("checkpoint: create temp index dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	tempIndexPath := filepath.Join(tmpDir, "index")
	indexEnv := map[string]string{
		"GIT_INDEX_FILE":      tempIndexPath,
		"GIT_AUTHOR_NAME":     s.authorName(),
		"GIT_AUTHOR_EMAIL":    s.authorEmail(),
		"GIT_COMMITTER_NAME":  s.authorName(),
		"GIT_COMMITTER_EMAIL": s.authorEmail(),
	}

	// Seed the scratch index with HEAD so files outside a subdirectory workspace are preserved.
	if headExists {
		args := append([]string{}, scratchIndexConfigFlags...)
		args = append(args, "read-tree", headOID)
		if _, err := runGit(capCtx, gitExecOptions{
			op:      "capture.read-tree",
			dir:     workspaceDir,
			args:    args,
			env:     indexEnv,
			timeout: timeout,
		}); err != nil {
			return nil, err
		}
	}

	// Filter ignored exclude paths (git add rejects pathspecs pointing to ignored directories).
	activeExcludes := filterIgnoredExcludePaths(capCtx, workspaceDir, opts.ExcludePaths, timeout)
	excludeSpecs := normalizeExcludePathspecs(activeExcludes)

	// Stage all tracked modifications, deletions, and untracked non-ignored files into the scratch index.
	addArgs := append([]string{}, scratchIndexConfigFlags...)
	addArgs = append(addArgs, "add", "-A", "--", ".")
	addArgs = append(addArgs, excludeSpecs...)
	if _, err := runGit(capCtx, gitExecOptions{
		op:      "capture.add",
		dir:     workspaceDir,
		args:    addArgs,
		env:     indexEnv,
		timeout: timeout,
	}); err != nil {
		return nil, err
	}

	// Write the tree object from the scratch index.
	writeTreeArgs := append([]string{}, scratchIndexConfigFlags...)
	writeTreeArgs = append(writeTreeArgs, "write-tree")
	treeRes, err := runGit(capCtx, gitExecOptions{
		op:      "capture.write-tree",
		dir:     workspaceDir,
		args:    writeTreeArgs,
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

	// Build commit message.
	msg := opts.Message
	if msg == "" {
		msg = fmt.Sprintf("xocode checkpoint ref=%s thread=%s ordinal=%d", ref, opts.ThreadID, opts.Ordinal)
	}

	commitArgs := []string{"commit-tree", treeOID}
	if parentOID != "" {
		commitArgs = append(commitArgs, "-p", parentOID)
	}
	commitArgs = append(commitArgs, "-m", msg)

	commitRes, err := runGit(capCtx, gitExecOptions{
		op:      "capture.commit-tree",
		dir:     workspaceDir,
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

	// Publish the hidden ref atomically without touching HEAD, branches, stash, or user index.
	if _, err := runGit(capCtx, gitExecOptions{
		op:      "capture.update-ref",
		dir:     workspaceDir,
		args:    []string{"update-ref", ref, commitOID},
		timeout: timeout,
	}); err != nil {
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
	res, err := runGit(ctx, gitExecOptions{
		op:      "capture.inspect",
		dir:     workspaceDir,
		args:    []string{"-c", "log.showSignature=false", "log", "--no-walk", "--format=%T%x00%P%x00%ct", commitOID},
		timeout: timeout,
	})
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
		fields := strings.Fields(parts[1])
		if len(fields) > 0 {
			parentOID = fields[0]
		}
	}
	if len(parts) >= 3 {
		if sec, err := parseUnixSeconds(parts[2]); err == nil {
			capturedAt = sec
		}
	}
	headOID, _, _ := resolveHeadCommit(ctx, workspaceDir, timeout)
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

func parseUnixSeconds(s string) (time.Time, error) {
	var sec int64
	_, err := fmt.Sscanf(strings.TrimSpace(s), "%d", &sec)
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(sec, 0).UTC(), nil
}

// HasRef reports whether the given checkpoint ref exists in repoDir.
func (s *Store) HasRef(ctx context.Context, repoDir, ref string) (bool, error) {
	workspaceDir, err := resolveWorkingDir(ctx, repoDir, s.commandTimeout())
	if err != nil {
		return false, err
	}
	_, ok, err := resolveCommitRef(ctx, workspaceDir, ref, s.commandTimeout())
	return ok, err
}

// ResolveRef resolves a checkpoint ref to its commit OID, returning ErrCheckpointNotFound if absent.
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

// ListRefs lists all checkpoint refs for threadID sorted in ascending ordinal order.
func (s *Store) ListRefs(ctx context.Context, repoDir, threadID string) ([]CheckpointRefInfo, error) {
	prefix, err := RefPrefix(threadID)
	if err != nil {
		return nil, err
	}
	workspaceDir, err := resolveWorkingDir(ctx, repoDir, s.commandTimeout())
	if err != nil {
		return nil, err
	}

	res, err := runGit(ctx, gitExecOptions{
		op:      "list-refs",
		dir:     workspaceDir,
		args:    []string{"for-each-ref", "--format=%(refname)%00%(objectname)", prefix},
		timeout: s.commandTimeout(),
	})
	if err != nil {
		return nil, err
	}

	var refs []CheckpointRefInfo
	for _, line := range bytes.Split(res.stdout, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		parts := bytes.SplitN(line, []byte{0}, 2)
		if len(parts) != 2 {
			continue
		}
		refName := string(parts[0])
		oid := string(parts[1])
		ordinal, ok := ParseRefOrdinal(threadID, refName)
		if !ok {
			continue
		}
		refs = append(refs, CheckpointRefInfo{
			ThreadID:  threadID,
			Ordinal:   ordinal,
			Ref:       refName,
			CommitOID: oid,
		})
	}
	sort.Slice(refs, func(i, j int) bool {
		return refs[i].Ordinal < refs[j].Ordinal
	})
	return refs, nil
}

func (s *Store) ListAllCheckpointRefs(ctx context.Context, repoDir string) ([]string, error) {
	workspaceDir, err := resolveWorkingDir(ctx, repoDir, s.commandTimeout())
	if err != nil {
		return nil, err
	}
	res, err := runGit(ctx, gitExecOptions{
		op:      "list-all-refs",
		dir:     workspaceDir,
		args:    []string{"for-each-ref", "--format=%(refname)", CheckpointRefsPrefix},
		timeout: s.commandTimeout(),
	})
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

// DeleteRef removes a single hidden checkpoint ref. Deleting a non-existent ref is a no-op.
func (s *Store) DeleteRef(ctx context.Context, repoDir, ref string) error {
	if err := validateRefArg(ref); err != nil {
		return err
	}
	workspaceDir, err := resolveWorkingDir(ctx, repoDir, s.commandTimeout())
	if err != nil {
		return err
	}
	res, err := runGit(ctx, gitExecOptions{
		op:      "delete-ref",
		dir:     workspaceDir,
		args:    []string{"update-ref", "-d", ref},
		timeout: s.commandTimeout(),
	})
	if err != nil {
		// Deleting an already-absent ref is idempotent.
		if res.exitCode == 1 || strings.Contains(strings.ToLower(string(res.stderr)), "cannot lock ref") {
			if _, exists, checkErr := resolveCommitRef(ctx, workspaceDir, ref, s.commandTimeout()); checkErr == nil && !exists {
				return nil
			}
		}
		return err
	}
	return nil
}

// DeleteRefsAfter deletes all checkpoint refs for threadID with ordinal strictly greater
// than keepOrdinal, returning the sorted list of deleted ref names.
func (s *Store) DeleteRefsAfter(ctx context.Context, repoDir, threadID string, keepOrdinal int) ([]string, error) {
	refs, err := s.ListRefs(ctx, repoDir, threadID)
	if err != nil {
		return nil, err
	}
	workspaceDir, err := resolveWorkingDir(ctx, repoDir, s.commandTimeout())
	if err != nil {
		return nil, err
	}
	topRes, err := runGit(ctx, gitExecOptions{
		op:      "delete-refs-after.repo-root",
		dir:     workspaceDir,
		args:    []string{"rev-parse", "--show-toplevel"},
		timeout: s.commandTimeout(),
	})
	if err != nil {
		return nil, err
	}
	repoRoot, err := CanonicalizePath(strings.TrimSpace(string(topRes.stdout)))
	if err != nil {
		return nil, err
	}

	unlock := s.lockRepo(repoRoot)
	defer unlock()

	var deleted []string
	for _, info := range refs {
		if info.Ordinal <= keepOrdinal {
			continue
		}
		if _, err := runGit(ctx, gitExecOptions{
			op:      "delete-ref",
			dir:     workspaceDir,
			args:    []string{"update-ref", "-d", info.Ref},
			timeout: s.commandTimeout(),
		}); err != nil {
			return deleted, err
		}
		deleted = append(deleted, info.Ref)
	}
	return deleted, nil
}

// DeleteThreadRefs deletes all checkpoint refs for threadID.
func (s *Store) DeleteThreadRefs(ctx context.Context, repoDir, threadID string) ([]string, error) {
	return s.DeleteRefsAfter(ctx, repoDir, threadID, -1)
}

// Package-level convenience wrappers using DefaultStore.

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
