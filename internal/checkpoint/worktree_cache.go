package checkpoint

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	maxCachedCheckoutsPerRepo = 3
	preparedStageTTL          = 60 * time.Second
	unusedRepoBucketMaxAge    = 30 * 24 * time.Hour
	abandonedStagingMaxAge    = 24 * time.Hour
	abandonedTrashMaxAge      = 10 * time.Minute
	minGitMajorForWarmCache   = 2
	minGitMinorForWarmCache   = 20
)

var ErrCloneUnsupported = errors.New("checkpoint worktree cache: copy-on-write clone unsupported")

func fmtCloneUnsupported(err error) error {
	if err == nil {
		return ErrCloneUnsupported
	}
	return fmt.Errorf("%w: %v", ErrCloneUnsupported, err)
}

var checkoutRelevantConfigKeys = map[string]struct{}{
	"core.autocrlf":               {},
	"core.eol":                    {},
	"core.safecrlf":               {},
	"core.symlinks":               {},
	"core.filemode":               {},
	"core.ignorecase":             {},
	"core.precomposeunicode":      {},
	"core.protecthfs":             {},
	"core.protectntfs":            {},
	"core.longpaths":              {},
	"core.checkroundtripencoding": {},
	"core.workingtreeencoding":    {},
	"core.sparsecheckout":         {},
	"core.sparsecheckoutcone":     {},
	"core.attributesfile":         {},
	"core.hookspath":              {},
	"extensions.objectformat":     {},
	"submodule.recurse":           {},
}

var (
	gitVersionOnce sync.Once
	gitVersionOK   bool
)

func checkGitVersionSupportsWarmCache(ctx context.Context) bool {
	gitVersionOnce.Do(func() {
		res, err := runGitArgs(ctx, "", "worktree.git-version", defaultBaselineTimeout, "--version")
		if err != nil {
			return
		}
		gitVersionOK = parseGitVersionAtLeast(string(res.stdout), minGitMajorForWarmCache, minGitMinorForWarmCache)
	})
	return gitVersionOK
}

func parseGitVersionAtLeast(out string, minMajor, minMinor int) bool {
	for _, field := range strings.Fields(out) {
		parts := strings.Split(field, ".")
		if len(parts) < 2 {
			continue
		}
		major, err1 := strconv.Atoi(parts[0])
		minor, err2 := strconv.Atoi(parts[1])
		if err1 != nil || err2 != nil {
			continue
		}
		return major > minMajor || (major == minMajor && minor >= minMinor)
	}
	return false
}

type cacheEntryMeta struct {
	RepoCommonDir string    `json:"repoCommonDir"`
	Fingerprint   string    `json:"fingerprint"`
	TreeOID       string    `json:"treeOID"`
	CommitOID     string    `json:"commitOID"`
	HashLen       int       `json:"hashLen"`
	CreatedAt     time.Time `json:"createdAt"`
	LastUsedAt    time.Time `json:"lastUsedAt"`
}

type cacheEntryRecord struct {
	dir  string
	meta cacheEntryMeta
}

type preparedWorktreeStage struct {
	repoCommonDir string
	fingerprint   string
	treeOID       string
	hashLen       int
	stageDir      string
	done          chan struct{}
	cancel        context.CancelFunc
	timer         *time.Timer
	err           error
}

type WorktreeCheckoutCache struct {
	rootDir string

	mu            sync.Mutex
	closed        bool
	inUse         map[string]int
	pendingDelete map[string]bool
	activeStaging map[string]struct{}
	populating    map[string]struct{}
	prepared      map[string]*preparedWorktreeStage

	cowProbeOnce sync.Once
	cowSupported bool

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	cloneDirFn     func(ctx context.Context, src, dst string) error
	rewriteIndexFn func(srcIndexPath, dstIndexPath, worktreeDir string, hashLen int) error
	readTreeFn     func(ctx context.Context, worktreeDir, oldTreeOID, newTreeOID string) error
	nowFn          func() time.Time
	populateSync   bool
}

func (c *WorktreeCheckoutCache) now() time.Time {
	if c != nil && c.nowFn != nil {
		return c.nowFn().UTC()
	}
	return time.Now().UTC()
}

func NewWorktreeCheckoutCache(rootDir string) *WorktreeCheckoutCache {
	ctx, cancel := context.WithCancel(context.Background())
	return &WorktreeCheckoutCache{
		rootDir:       filepath.Clean(rootDir),
		inUse:         make(map[string]int),
		pendingDelete: make(map[string]bool),
		activeStaging: make(map[string]struct{}),
		populating:    make(map[string]struct{}),
		prepared:      make(map[string]*preparedWorktreeStage),
		ctx:           ctx,
		cancel:        cancel,
	}
}

func (c *WorktreeCheckoutCache) RootDir() string {
	if c == nil {
		return ""
	}
	return c.rootDir
}

func (c *WorktreeCheckoutCache) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	preparedList := make([]*preparedWorktreeStage, 0, len(c.prepared))
	for key, st := range c.prepared {
		delete(c.prepared, key)
		preparedList = append(preparedList, st)
	}
	c.mu.Unlock()

	for _, st := range preparedList {
		if st.timer != nil {
			st.timer.Stop()
		}
		if st.cancel != nil {
			st.cancel()
		}
	}

	c.cancel()
	c.wg.Wait()

	for _, st := range preparedList {
		if st.stageDir != "" {
			_ = os.RemoveAll(st.stageDir)
		}
	}
	return c.Prune(context.Background())
}

func (c *WorktreeCheckoutCache) Prune(ctx context.Context) error {
	if c == nil || strings.TrimSpace(c.rootDir) == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	now := c.now()
	if err := c.sweepAbandonedStaging(ctx, now, 0); err != nil {
		return err
	}
	if err := c.sweepAbandonedTrash(ctx, now); err != nil {
		return err
	}

	reposRoot := filepath.Join(c.rootDir, "repos")
	repoDirs, err := os.ReadDir(reposRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, repoDir := range repoDirs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !repoDir.IsDir() {
			continue
		}
		c.pruneRepoEntries(repoDir.Name())
	}
	return nil
}

func (c *WorktreeCheckoutCache) sweepAbandonedStaging(ctx context.Context, now time.Time, minAge time.Duration) error {
	stagingRoot := filepath.Join(c.rootDir, "staging")
	entries, err := os.ReadDir(stagingRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return nil
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		full := filepath.Join(stagingRoot, entry.Name())
		c.mu.Lock()
		_, active := c.activeStaging[full]
		c.mu.Unlock()
		if active {
			continue
		}
		if minAge > 0 {
			info, err := os.Lstat(full)
			if err != nil || now.Sub(info.ModTime()) < minAge {
				continue
			}
		}
		_ = os.RemoveAll(full)
	}
	return nil
}

func (c *WorktreeCheckoutCache) sweepAbandonedTrash(ctx context.Context, now time.Time) error {
	trashRoot := filepath.Join(c.rootDir, "trash")
	entries, err := os.ReadDir(trashRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return nil
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		full := filepath.Join(trashRoot, entry.Name())
		info, err := os.Lstat(full)
		if err != nil {
			continue
		}
		if now.Sub(info.ModTime()) >= abandonedTrashMaxAge {
			_ = os.RemoveAll(full)
		}
	}
	return nil
}

func (c *WorktreeCheckoutCache) pruneDuringBuild(ctx context.Context, activeRepoHash string) {
	if ctx.Err() != nil {
		return
	}
	now := c.now()
	_ = c.sweepAbandonedStaging(ctx, now, abandonedStagingMaxAge)
	_ = c.sweepAbandonedTrash(ctx, now)

	reposRoot := filepath.Join(c.rootDir, "repos")
	repoDirs, err := os.ReadDir(reposRoot)
	if err != nil {
		return
	}
	for _, repoDir := range repoDirs {
		if ctx.Err() != nil {
			return
		}
		if !repoDir.IsDir() || repoDir.Name() == activeRepoHash {
			continue
		}
		c.pruneRepoEntries(repoDir.Name())
	}
}

func (c *WorktreeCheckoutCache) Prepare(ctx context.Context, repoDir, worktreePath, baseRefHint string) {
	if c == nil || strings.TrimSpace(c.rootDir) == "" || strings.TrimSpace(worktreePath) == "" {
		return
	}
	if !c.supportsCoW() {
		return
	}
	targetPath, err := CanonicalizePath(worktreePath)
	if err != nil {
		return
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	if _, ok := c.prepared[targetPath]; ok {
		c.mu.Unlock()
		return
	}
	stageCtx, stageCancel := context.WithCancel(c.ctx)
	stage := &preparedWorktreeStage{
		done:   make(chan struct{}),
		cancel: stageCancel,
	}
	c.prepared[targetPath] = stage
	c.wg.Add(1)
	c.mu.Unlock()

	go func() {
		defer c.wg.Done()
		defer close(stage.done)
		defer stageCancel()

		dirs, err := resolveRepoDirs(stageCtx, repoDir, defaultCommandTimeout)
		if err != nil {
			stage.err = err
			c.dropPreparedIfSame(targetPath, stage)
			return
		}
		ref := strings.TrimSpace(baseRefHint)
		if ref == "" {
			ref = "HEAD"
		}
		treeOID, _ := resolveTreeOID(stageCtx, dirs.workspaceDir, ref)
		if treeOID == "" && ref != "HEAD" {
			treeOID, _ = resolveTreeOID(stageCtx, dirs.workspaceDir, "HEAD")
		}
		if treeOID == "" {
			stage.err = errors.New("no resolvable tree for pre-staging")
			c.dropPreparedIfSame(targetPath, stage)
			return
		}

		fp, hashLen, safe, err := computeCheckoutFingerprint(stageCtx, dirs.workspaceDir, dirs.commonDir, treeOID)
		if err != nil || !safe {
			stage.err = cmp.Or(err, errors.New("warm cache bypassed"))
			c.dropPreparedIfSame(targetPath, stage)
			return
		}

		entry, release, ok := c.acquireBestEntry(repoCacheKey(dirs.commonDir), fp, treeOID)
		if !ok {
			stage.err = errors.New("no matching cache entry")
			c.dropPreparedIfSame(targetPath, stage)
			return
		}
		defer release()

		stageDir, err := c.cloneEntryToStaging(stageCtx, entry)
		if err != nil {
			stage.err = err
			c.dropPreparedIfSame(targetPath, stage)
			return
		}

		stage.repoCommonDir = dirs.commonDir
		stage.fingerprint = fp
		stage.treeOID = entry.meta.TreeOID
		stage.hashLen = cmp.Or(entry.meta.HashLen, hashLen)
		stage.stageDir = stageDir

		c.mu.Lock()
		if cur, ok := c.prepared[targetPath]; ok && cur == stage && !c.closed {
			stage.timer = time.AfterFunc(preparedStageTTL, func() {
				c.CancelPrepared(targetPath)
			})
		}
		c.mu.Unlock()
	}()
}

func (c *WorktreeCheckoutCache) CancelPrepared(worktreePath string) {
	if c == nil || strings.TrimSpace(worktreePath) == "" {
		return
	}
	targetPath, err := CanonicalizePath(worktreePath)
	if err != nil {
		targetPath = filepath.Clean(worktreePath)
	}
	c.mu.Lock()
	stage, ok := c.prepared[targetPath]
	if ok {
		delete(c.prepared, targetPath)
	}
	c.mu.Unlock()
	if !ok {
		return
	}
	if stage.timer != nil {
		stage.timer.Stop()
	}
	if stage.cancel != nil {
		stage.cancel()
	}
	<-stage.done
	if stage.stageDir != "" {
		c.releaseStagingDir(stage.stageDir)
	}
}

func (c *WorktreeCheckoutCache) dropPreparedIfSame(targetPath string, stage *preparedWorktreeStage) {
	c.mu.Lock()
	if cur, ok := c.prepared[targetPath]; ok && cur == stage {
		delete(c.prepared, targetPath)
	}
	c.mu.Unlock()
}

func (c *WorktreeCheckoutCache) claimPrepared(ctx context.Context, targetPath, repoCommonDir, fingerprint string) (*preparedWorktreeStage, bool) {
	c.mu.Lock()
	stage, ok := c.prepared[targetPath]
	if ok {
		delete(c.prepared, targetPath)
	}
	c.mu.Unlock()
	if !ok {
		return nil, false
	}
	if stage.timer != nil {
		stage.timer.Stop()
	}

	select {
	case <-stage.done:
	case <-ctx.Done():
		if stage.cancel != nil {
			stage.cancel()
		}
		<-stage.done
		if stage.stageDir != "" {
			c.releaseStagingDir(stage.stageDir)
		}
		return nil, false
	}

	if stage.err != nil || stage.stageDir == "" {
		if stage.stageDir != "" {
			c.releaseStagingDir(stage.stageDir)
		}
		return nil, false
	}
	if stage.repoCommonDir != repoCommonDir || stage.fingerprint != fingerprint {
		c.releaseStagingDir(stage.stageDir)
		return nil, false
	}
	return stage, true
}

type warmCreateOutcome struct {
	created       bool
	targetCommit  string
	targetTree    string
	commonDir     string
	fingerprint   string
	hashLen       int
	safe          bool
	shouldRefresh bool
}

func (c *WorktreeCheckoutCache) createWarmWorktree(
	ctx context.Context,
	canonicalRepo, targetPath, targetRef, branchName string,
	createsBranch bool,
) (warmCreateOutcome, error) {
	if c == nil || strings.TrimSpace(c.rootDir) == "" {
		return warmCreateOutcome{}, nil
	}
	if !c.supportsCoW() {
		c.CancelPrepared(targetPath)
		return warmCreateOutcome{}, nil
	}

	dirs, err := resolveRepoDirs(ctx, canonicalRepo, defaultCommandTimeout)
	if err != nil {
		c.CancelPrepared(targetPath)
		return warmCreateOutcome{}, nil
	}
	targetCommit, found, err := resolveCommitRef(ctx, canonicalRepo, targetRef, defaultCommandTimeout)
	if err != nil || !found {
		c.CancelPrepared(targetPath)
		return warmCreateOutcome{}, nil
	}
	targetTree, err := resolveTreeOID(ctx, canonicalRepo, targetCommit)
	if err != nil || targetTree == "" {
		c.CancelPrepared(targetPath)
		return warmCreateOutcome{}, nil
	}

	fp, hashLen, safe, err := computeCheckoutFingerprint(ctx, canonicalRepo, dirs.commonDir, targetTree)
	if err != nil || !safe {
		c.CancelPrepared(targetPath)
		return warmCreateOutcome{}, nil
	}

	outcome := warmCreateOutcome{
		targetCommit: targetCommit,
		targetTree:   targetTree,
		commonDir:    dirs.commonDir,
		fingerprint:  fp,
		hashLen:      hashLen,
		safe:         true,
	}

	var stageDir, cachedTreeOID string
	var stageHashLen int
	if prepared, ok := c.claimPrepared(ctx, targetPath, dirs.commonDir, fp); ok {
		stageDir = prepared.stageDir
		cachedTreeOID = prepared.treeOID
		stageHashLen = cmp.Or(prepared.hashLen, hashLen)
	} else {
		entry, release, ok := c.acquireBestEntry(repoCacheKey(dirs.commonDir), fp, targetTree)
		if !ok {
			outcome.shouldRefresh = true
			return outcome, nil
		}
		clonedDir, cloneErr := c.cloneEntryToStaging(ctx, entry)
		release()
		if cloneErr != nil {
			if ctx.Err() != nil {
				return outcome, ctx.Err()
			}
			return outcome, nil
		}
		stageDir = clonedDir
		cachedTreeOID = entry.meta.TreeOID
		stageHashLen = cmp.Or(entry.meta.HashLen, hashLen)
	}
	defer c.releaseStagingDir(stageDir)

	args := []string{"worktree", "add", "--no-checkout"}
	switch {
	case createsBranch:
		args = append(args, "-b", branchName, "--", targetPath, targetCommit)
	case branchName != "":
		args = append(args, "--", targetPath, branchName)
	default:
		args = append(args, "--detach", "--", targetPath, targetCommit)
	}

	res, err := runGitArgs(ctx, canonicalRepo, "worktree.create-warm", defaultCommandTimeout, args...)
	if err != nil {
		lower := strings.ToLower(string(res.stderr))
		if strings.Contains(lower, "already exists") {
			if strings.Contains(lower, "branch named") {
				return outcome, fmt.Errorf("%w: %s", ErrBranchExists, branchName)
			}
			return outcome, fmt.Errorf("%w: %s", ErrWorktreeExists, targetPath)
		}
		if ctx.Err() != nil {
			return outcome, err
		}
		return outcome, nil
	}

	rollback := func() {
		_ = DiscardWorktree(context.WithoutCancel(ctx), canonicalRepo, WorktreeInfo{
			Path:          targetPath,
			Branch:        branchName,
			CreatedBranch: createsBranch,
		})
	}

	if err := c.materializeStagedWorktree(ctx, stageDir, targetPath, cachedTreeOID, targetTree, stageHashLen); err != nil {
		rollback()
		if ctx.Err() != nil {
			return outcome, ctx.Err()
		}
		return outcome, nil
	}

	outcome.created = true
	outcome.shouldRefresh = cachedTreeOID != targetTree
	return outcome, nil
}

func (c *WorktreeCheckoutCache) materializeStagedWorktree(
	ctx context.Context,
	stageDir, targetPath, cachedTreeOID, targetTreeOID string,
	hashLen int,
) error {
	stagedTreeDir := filepath.Join(stageDir, "tree")
	stagedIndexPath := filepath.Join(stageDir, "index")

	dotGitSrc := filepath.Join(targetPath, ".git")
	dotGitDst := filepath.Join(stagedTreeDir, ".git")
	if err := os.Rename(dotGitSrc, dotGitDst); err != nil {
		return fmt.Errorf("move .git into staged tree: %w", err)
	}
	if err := os.Remove(targetPath); err != nil {
		return fmt.Errorf("remove empty worktree dir: %w", err)
	}
	if err := os.Rename(stagedTreeDir, targetPath); err != nil {
		return fmt.Errorf("rename staged tree to target: %w", err)
	}

	worktreeGitDir, err := resolveWorktreeGitDir(targetPath)
	if err != nil {
		return fmt.Errorf("resolve worktree git dir: %w", err)
	}

	rewriteFn := c.rewriteIndexFn
	if rewriteFn == nil {
		rewriteFn = rewriteIndexStats
	}
	if err := rewriteFn(stagedIndexPath, filepath.Join(worktreeGitDir, "index"), targetPath, hashLen); err != nil {
		return fmt.Errorf("rewrite index stats: %w", err)
	}

	if cachedTreeOID != targetTreeOID {
		readTreeFn := c.readTreeFn
		if readTreeFn == nil {
			readTreeFn = runReadTreeFastForward
		}
		if err := readTreeFn(ctx, targetPath, cachedTreeOID, targetTreeOID); err != nil {
			return fmt.Errorf("read-tree fast-forward: %w", err)
		}
	}
	return nil
}

func runReadTreeFastForward(ctx context.Context, worktreeDir, oldTreeOID, newTreeOID string) error {
	_, err := runGitArgs(ctx, worktreeDir, "worktree.read-tree", defaultCommandTimeout, "read-tree", "-m", "-u", oldTreeOID, newTreeOID)
	return err
}

func resolveWorktreeGitDir(worktreePath string) (string, error) {
	data, err := os.ReadFile(filepath.Join(worktreePath, ".git"))
	if err != nil {
		return "", err
	}
	line := strings.TrimSpace(string(data))
	raw, ok := strings.CutPrefix(line, "gitdir:")
	if !ok {
		return "", fmt.Errorf("unexpected .git file format in %s", worktreePath)
	}
	gitDir := strings.TrimSpace(raw)
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(worktreePath, gitDir)
	}
	return CanonicalizePath(gitDir)
}

func (c *WorktreeCheckoutCache) populate(outcome warmCreateOutcome) {
	if c == nil || strings.TrimSpace(c.rootDir) == "" || !outcome.safe || !outcome.shouldRefresh {
		return
	}
	if !c.supportsCoW() {
		return
	}
	repoHash := repoCacheKey(outcome.commonDir)
	popKey := repoHash + ":" + outcome.fingerprint + ":" + outcome.targetTree

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	if _, active := c.populating[popKey]; active {
		c.mu.Unlock()
		return
	}
	c.populating[popKey] = struct{}{}
	c.wg.Add(1)
	c.mu.Unlock()

	run := func() {
		defer c.wg.Done()
		defer func() {
			c.mu.Lock()
			delete(c.populating, popKey)
			c.mu.Unlock()
		}()
		_ = c.populateEntry(c.ctx, repoHash, outcome)
	}

	if c.populateSync {
		run()
		return
	}
	go run()
}

func (c *WorktreeCheckoutCache) populateEntry(ctx context.Context, repoHash string, outcome warmCreateOutcome) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	stageDir, err := c.allocateStagingDir("pop")
	if err != nil {
		return err
	}
	released := false
	defer func() {
		if !released {
			c.releaseStagingDir(stageDir)
		}
	}()

	treeDir := filepath.Join(stageDir, "tree")
	indexPath := filepath.Join(stageDir, "index")
	if err := os.MkdirAll(treeDir, 0o755); err != nil {
		return err
	}

	env := map[string]string{
		"GIT_DIR":        outcome.commonDir,
		"GIT_WORK_TREE":  treeDir,
		"GIT_INDEX_FILE": indexPath,
	}
	indexFlags := []string{
		"-c", "core.fsmonitor=false",
		"-c", "core.untrackedCache=false",
		"-c", "core.splitIndex=false",
		"-c", "index.version=2",
	}
	if _, err := runGit(ctx, gitExecOptions{
		op:      "worktree.cache.read-tree",
		dir:     treeDir,
		args:    slices.Concat(indexFlags, []string{"read-tree", outcome.targetTree}),
		env:     env,
		timeout: defaultCommandTimeout,
	}); err != nil {
		return err
	}
	if _, err := runGit(ctx, gitExecOptions{
		op:      "worktree.cache.checkout-index",
		dir:     treeDir,
		args:    slices.Concat(indexFlags, []string{"checkout-index", "-a", "-f"}),
		env:     env,
		timeout: defaultCommandTimeout,
	}); err != nil {
		return err
	}

	// Backdate cached file mtimes slightly so newly written worktree indexes are never racy-git equal.
	backdated := time.Now().Add(-2 * time.Second)
	_ = filepath.WalkDir(treeDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		_ = os.Chtimes(path, backdated, backdated)
		return nil
	})

	now := c.now()
	meta := cacheEntryMeta{
		RepoCommonDir: outcome.commonDir,
		Fingerprint:   outcome.fingerprint,
		TreeOID:       outcome.targetTree,
		CommitOID:     outcome.targetCommit,
		HashLen:       outcome.hashLen,
		CreatedAt:     now,
		LastUsedAt:    now,
	}
	metaBytes, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(stageDir, "meta.json"), metaBytes, 0o644); err != nil {
		return err
	}

	entriesRoot := filepath.Join(c.rootDir, "repos", repoHash, "entries")
	if err := os.MkdirAll(entriesRoot, 0o755); err != nil {
		return err
	}
	entryID := fmt.Sprintf("%d-%s", now.UnixNano(), uuid.NewString()[:8])
	destDir := filepath.Join(entriesRoot, entryID)
	if err := os.Rename(stageDir, destDir); err != nil {
		return err
	}

	c.mu.Lock()
	delete(c.activeStaging, stageDir)
	c.mu.Unlock()
	released = true

	c.pruneRepoEntries(repoHash)
	c.pruneDuringBuild(ctx, repoHash)
	return nil
}

func (c *WorktreeCheckoutCache) supportsCoW() bool {
	if c.cloneDirFn != nil {
		return true
	}
	c.cowProbeOnce.Do(func() {
		stageDir, err := c.allocateStagingDir("probe")
		if err != nil {
			return
		}
		defer c.releaseStagingDir(stageDir)

		srcDir := filepath.Join(stageDir, "src")
		dstDir := filepath.Join(stageDir, "dst")
		if err := os.MkdirAll(srcDir, 0o755); err != nil {
			return
		}
		if err := os.WriteFile(filepath.Join(srcDir, "probe"), []byte("xocode-cow-probe"), 0o644); err != nil {
			return
		}
		c.cowSupported = cloneDirCoW(context.Background(), srcDir, dstDir) == nil
	})
	return c.cowSupported
}

func (c *WorktreeCheckoutCache) allocateStagingDir(prefix string) (string, error) {
	stagingRoot := filepath.Join(c.rootDir, "staging")
	if err := os.MkdirAll(stagingRoot, 0o755); err != nil {
		return "", err
	}
	stageDir := filepath.Join(stagingRoot, prefix+"-"+uuid.NewString())
	if err := os.Mkdir(stageDir, 0o755); err != nil {
		return "", err
	}
	c.mu.Lock()
	c.activeStaging[stageDir] = struct{}{}
	c.mu.Unlock()
	return stageDir, nil
}

func (c *WorktreeCheckoutCache) releaseStagingDir(stageDir string) {
	if stageDir == "" {
		return
	}
	_ = os.RemoveAll(stageDir)
	c.mu.Lock()
	delete(c.activeStaging, stageDir)
	c.mu.Unlock()
}

func (c *WorktreeCheckoutCache) cloneEntryToStaging(ctx context.Context, entry cacheEntryRecord) (string, error) {
	stageDir, err := c.allocateStagingDir("stage")
	if err != nil {
		return "", err
	}
	cloneFn := c.cloneDirFn
	if cloneFn == nil {
		cloneFn = cloneDirCoW
	}
	if err := cloneFn(ctx, filepath.Join(entry.dir, "tree"), filepath.Join(stageDir, "tree")); err != nil {
		c.releaseStagingDir(stageDir)
		return "", err
	}
	if err := copyFile(filepath.Join(entry.dir, "index"), filepath.Join(stageDir, "index")); err != nil {
		c.releaseStagingDir(stageDir)
		return "", err
	}
	return stageDir, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func (c *WorktreeCheckoutCache) acquireBestEntry(repoHash, fingerprint, targetTreeOID string) (cacheEntryRecord, func(), bool) {
	entriesRoot := filepath.Join(c.rootDir, "repos", repoHash, "entries")
	dirEntries, err := os.ReadDir(entriesRoot)
	if err != nil {
		return cacheEntryRecord{}, nil, false
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	var best cacheEntryRecord
	found := false
	for _, de := range dirEntries {
		if !de.IsDir() {
			continue
		}
		entryDir := filepath.Join(entriesRoot, de.Name())
		if c.pendingDelete[entryDir] {
			continue
		}
		meta, ok := readValidEntryMeta(entryDir)
		if !ok || meta.Fingerprint != fingerprint {
			continue
		}
		if !found {
			best = cacheEntryRecord{dir: entryDir, meta: meta}
			found = true
			continue
		}
		bestExact := best.meta.TreeOID == targetTreeOID
		curExact := meta.TreeOID == targetTreeOID
		if curExact && !bestExact {
			best = cacheEntryRecord{dir: entryDir, meta: meta}
		} else if curExact == bestExact && meta.LastUsedAt.After(best.meta.LastUsedAt) {
			best = cacheEntryRecord{dir: entryDir, meta: meta}
		}
	}
	if !found {
		return cacheEntryRecord{}, nil, false
	}

	c.inUse[best.dir]++
	best.meta.LastUsedAt = c.now()
	if raw, err := json.Marshal(best.meta); err == nil {
		_ = os.WriteFile(filepath.Join(best.dir, "meta.json"), raw, 0o644)
	}

	entryDir := best.dir
	release := func() {
		var shouldRemove bool
		c.mu.Lock()
		c.inUse[entryDir]--
		if c.inUse[entryDir] <= 0 {
			delete(c.inUse, entryDir)
			if c.pendingDelete[entryDir] {
				delete(c.pendingDelete, entryDir)
				shouldRemove = true
			}
		}
		c.mu.Unlock()
		if shouldRemove {
			_ = os.RemoveAll(entryDir)
		}
	}
	return best, release, true
}

func (c *WorktreeCheckoutCache) pruneRepoEntries(repoHash string) {
	bucketDir := filepath.Join(c.rootDir, "repos", repoHash)
	entriesRoot := filepath.Join(bucketDir, "entries")
	dirEntries, err := os.ReadDir(entriesRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			c.maybeRemoveStaleEmptyBucket(repoHash, bucketDir)
		}
		return
	}

	var valid []cacheEntryRecord
	var toDelete []string
	var removeBucket bool
	now := c.now()

	c.mu.Lock()
	bucketPopulating := c.isRepoPopulatingLocked(repoHash)
	bucketInUse := false

	for _, de := range dirEntries {
		entryDir := filepath.Join(entriesRoot, de.Name())
		if !de.IsDir() {
			toDelete = append(toDelete, entryDir)
			continue
		}
		meta, ok := readValidEntryMeta(entryDir)
		if !ok {
			if c.inUse[entryDir] > 0 {
				bucketInUse = true
				c.pendingDelete[entryDir] = true
			} else {
				toDelete = append(toDelete, entryDir)
			}
			continue
		}
		if c.inUse[entryDir] > 0 {
			bucketInUse = true
		}
		valid = append(valid, cacheEntryRecord{dir: entryDir, meta: meta})
	}

	slices.SortFunc(valid, func(a, b cacheEntryRecord) int {
		if a.meta.LastUsedAt.After(b.meta.LastUsedAt) {
			return -1
		}
		if a.meta.LastUsedAt.Before(b.meta.LastUsedAt) {
			return 1
		}
		return strings.Compare(b.dir, a.dir)
	})

	switch {
	case len(valid) == 0:
		if !bucketInUse && !bucketPopulating {
			if info, statErr := os.Lstat(bucketDir); statErr == nil && now.Sub(info.ModTime()) >= unusedRepoBucketMaxAge {
				removeBucket = true
			}
		}
	case isBucketExpired(valid[0].meta, now):
		if !bucketInUse && !bucketPopulating {
			removeBucket = true
		} else {
			for _, evicted := range valid {
				if c.inUse[evicted.dir] > 0 {
					c.pendingDelete[evicted.dir] = true
				} else {
					toDelete = append(toDelete, evicted.dir)
				}
			}
		}
	case len(valid) > maxCachedCheckoutsPerRepo:
		for _, evicted := range valid[maxCachedCheckoutsPerRepo:] {
			if c.inUse[evicted.dir] > 0 {
				c.pendingDelete[evicted.dir] = true
			} else {
				toDelete = append(toDelete, evicted.dir)
			}
		}
	}
	c.mu.Unlock()

	if removeBucket {
		_ = os.RemoveAll(bucketDir)
		return
	}
	for _, dir := range toDelete {
		_ = os.RemoveAll(dir)
	}
}

func (c *WorktreeCheckoutCache) maybeRemoveStaleEmptyBucket(repoHash, bucketDir string) {
	now := c.now()
	c.mu.Lock()
	populating := c.isRepoPopulatingLocked(repoHash)
	c.mu.Unlock()
	if populating {
		return
	}
	if info, err := os.Lstat(bucketDir); err == nil && now.Sub(info.ModTime()) >= unusedRepoBucketMaxAge {
		_ = os.RemoveAll(bucketDir)
	}
}

func (c *WorktreeCheckoutCache) isRepoPopulatingLocked(repoHash string) bool {
	prefix := repoHash + ":"
	for key := range c.populating {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

func isBucketExpired(newest cacheEntryMeta, now time.Time) bool {
	lastUsed := newest.LastUsedAt
	if lastUsed.IsZero() {
		lastUsed = newest.CreatedAt
	}
	if lastUsed.IsZero() {
		return false
	}
	return now.Sub(lastUsed) >= unusedRepoBucketMaxAge
}

func readValidEntryMeta(entryDir string) (cacheEntryMeta, bool) {
	raw, err := os.ReadFile(filepath.Join(entryDir, "meta.json"))
	if err != nil {
		return cacheEntryMeta{}, false
	}
	var meta cacheEntryMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return cacheEntryMeta{}, false
	}
	if meta.Fingerprint == "" || meta.TreeOID == "" {
		return cacheEntryMeta{}, false
	}
	if _, err := os.Stat(filepath.Join(entryDir, "index")); err != nil {
		return cacheEntryMeta{}, false
	}
	if info, err := os.Stat(filepath.Join(entryDir, "tree")); err != nil || !info.IsDir() {
		return cacheEntryMeta{}, false
	}
	return meta, true
}

func repoCacheKey(commonDir string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(commonDir)))
	return hex.EncodeToString(sum[:16])
}

func resolveTreeOID(ctx context.Context, repoDir, ref string) (string, error) {
	if err := validateRefArg(ref); err != nil {
		return "", err
	}
	res, err := runGitArgs(ctx, repoDir, "worktree.resolve-tree", defaultCommandTimeout, "rev-parse", "--verify", "--quiet", ref+"^{tree}")
	if err != nil {
		return "", err
	}
	oid := strings.TrimSpace(string(res.stdout))
	if oid == "" {
		return "", fmt.Errorf("empty tree oid for %q", ref)
	}
	return oid, nil
}

func computeCheckoutFingerprint(ctx context.Context, repoDir, commonDir, treeOID string) (string, int, bool, error) {
	if !checkGitVersionSupportsWarmCache(ctx) {
		return "", 0, false, nil
	}

	cfgRes, err := runGitArgs(ctx, repoDir, "worktree.cache.config", defaultCommandTimeout, "--no-optional-locks", "config", "--list", "--null")
	if err != nil {
		return "", 0, false, err
	}

	var configPairs []string
	var attributesFile string
	var hooksPath string
	hashLen := sha1.Size
	configuredFilters := make(map[string]struct{})

	for _, entry := range bytes.Split(cfgRes.stdout, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		key, val, hasVal := strings.Cut(string(entry), "\n")
		lowerKey := strings.ToLower(strings.TrimSpace(key))
		if lowerKey == "" {
			continue
		}
		if filterName, ok := parseFilterDriverConfigKey(lowerKey); ok && strings.TrimSpace(val) != "" {
			configuredFilters[filterName] = struct{}{}
		}
		if lowerKey == "core.sparsecheckout" || lowerKey == "submodule.recurse" {
			switch strings.ToLower(strings.TrimSpace(val)) {
			case "false", "no", "off", "0":
			default:
				return "", 0, false, nil
			}
		}
		if lowerKey == "core.attributesfile" {
			attributesFile = strings.TrimSpace(val)
		}
		if lowerKey == "core.hookspath" {
			hooksPath = strings.TrimSpace(val)
		}
		if lowerKey == "extensions.objectformat" && strings.EqualFold(strings.TrimSpace(val), "sha256") {
			hashLen = sha256.Size
		}
		if _, relevant := checkoutRelevantConfigKeys[lowerKey]; relevant {
			if hasVal {
				configPairs = append(configPairs, lowerKey+"="+val)
			} else {
				configPairs = append(configPairs, lowerKey)
			}
		}
	}

	if hasExecutablePostCheckoutHook(repoDir, commonDir, hooksPath) {
		return "", 0, false, nil
	}

	h := sha256.New()
	h.Write([]byte("xocode-worktree-cache-v1\x00"))
	for _, pair := range configPairs {
		h.Write([]byte("cfg:"))
		h.Write([]byte(pair))
		h.Write([]byte{0})
	}

	globalAttrPath := resolveGlobalAttributesPath(attributesFile)
	globalAttrData, globalAttrPresent := hashOptionalFile(h, "global-attr", globalAttrPath)
	infoAttrData, infoAttrPresent := hashOptionalFile(h, "info-attr", filepath.Join(commonDir, "info", "attributes"))

	if len(configuredFilters) > 0 {
		if globalAttrPresent && attributesUseConfiguredFilter(globalAttrData, configuredFilters) {
			return "", 0, false, nil
		}
		if infoAttrPresent && attributesUseConfiguredFilter(infoAttrData, configuredFilters) {
			return "", 0, false, nil
		}
	}

	treeAttrBlobs, err := hashTreeGitAttributes(ctx, repoDir, treeOID, h)
	if err != nil {
		return "", 0, false, err
	}
	if len(configuredFilters) > 0 {
		for _, blobOID := range treeAttrBlobs {
			res, err := runGitArgs(ctx, repoDir, "worktree.cache.cat-file", defaultCommandTimeout, "--no-optional-locks", "cat-file", "blob", blobOID)
			if err != nil {
				return "", 0, false, err
			}
			if attributesUseConfiguredFilter(res.stdout, configuredFilters) {
				return "", 0, false, nil
			}
		}
	}

	return hex.EncodeToString(h.Sum(nil)), hashLen, true, nil
}

func parseFilterDriverConfigKey(lowerKey string) (string, bool) {
	rest, ok := strings.CutPrefix(lowerKey, "filter.")
	if !ok {
		return "", false
	}
	for _, suffix := range []string{".smudge", ".clean", ".process"} {
		if name, matched := strings.CutSuffix(rest, suffix); matched {
			return name, name != ""
		}
	}
	return "", false
}

func attributesUseConfiguredFilter(data []byte, configuredFilters map[string]struct{}) bool {
	for _, rawLine := range bytes.Split(data, []byte{'\n'}) {
		line := strings.TrimSpace(string(rawLine))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		for _, tok := range fields[1:] {
			driver, ok := strings.CutPrefix(tok, "filter=")
			if !ok {
				continue
			}
			if _, exists := configuredFilters[strings.ToLower(strings.TrimSpace(driver))]; exists {
				return true
			}
		}
	}
	return false
}

func hasExecutablePostCheckoutHook(repoDir, commonDir, hooksPath string) bool {
	hooksDir := filepath.Join(commonDir, "hooks")
	if hooksPath != "" {
		expanded := expandTildePath(hooksPath)
		if filepath.IsAbs(expanded) {
			hooksDir = expanded
		} else {
			hooksDir = filepath.Join(repoDir, expanded)
		}
	}
	info, err := os.Stat(filepath.Join(hooksDir, "post-checkout"))
	if err != nil || info.IsDir() {
		return false
	}
	return info.Mode()&0o111 != 0
}

func resolveGlobalAttributesPath(configured string) string {
	if configured != "" {
		return expandTildePath(configured)
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, "git", "attributes")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".config", "git", "attributes")
	}
	return ""
}

func expandTildePath(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, "~\\") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

func hashOptionalFile(h io.Writer, label, path string) ([]byte, bool) {
	_, _ = h.Write([]byte(label + ":"))
	if path == "" {
		_, _ = h.Write([]byte("absent\x00"))
		return nil, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		_, _ = h.Write([]byte("absent\x00"))
		return nil, false
	}
	_, _ = h.Write([]byte("present:"))
	_, _ = h.Write(data)
	_, _ = h.Write([]byte{0})
	return data, true
}

func hashTreeGitAttributes(ctx context.Context, repoDir, treeOID string, h io.Writer) ([]string, error) {
	res, err := runGitArgs(ctx, repoDir, "worktree.cache.ls-tree", defaultCommandTimeout, "--no-optional-locks", "ls-tree", "-r", "-z", treeOID)
	if err != nil {
		return nil, err
	}
	var attrEntries []string
	var blobOIDs []string
	for _, rec := range bytes.Split(res.stdout, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		meta, path, ok := strings.Cut(string(rec), "\t")
		if !ok {
			continue
		}
		if path == ".gitattributes" || strings.HasSuffix(path, "/.gitattributes") {
			attrEntries = append(attrEntries, path+"\x00"+meta)
			if fields := strings.Fields(meta); len(fields) >= 3 && fields[1] == "blob" {
				blobOIDs = append(blobOIDs, fields[2])
			}
		}
	}
	slices.Sort(attrEntries)
	for _, entry := range attrEntries {
		_, _ = h.Write([]byte("tree-attr:"))
		_, _ = h.Write([]byte(entry))
		_, _ = h.Write([]byte{0})
	}
	return blobOIDs, nil
}
