package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/store"
)

const (
	worktreeCleanupSweepInterval = 5 * time.Minute
	worktreeCleanupSweepTimeout  = 2 * time.Minute
	maxOrphanScanEntries         = 4096
	maxOrphanContainerDepth      = 2
)

type OrphanWorktreeReport struct {
	Path    string `json:"path"`
	Cleaned bool   `json:"cleaned"`
	Reason  string `json:"reason,omitempty"`
}

type WorktreeCleanupReport struct {
	RanAt               time.Time              `json:"ranAt,omitempty"`
	Evaluated           int                    `json:"evaluated"`
	Enqueued            int                    `json:"enqueued"`
	PrunedRepos         int                    `json:"prunedRepos"`
	ReclaimedCacheDirs  int                    `json:"reclaimedCacheDirs,omitempty"`
	ReclaimedCacheBytes int64                  `json:"reclaimedCacheBytes,omitempty"`
	OrphansFound        int                    `json:"orphansFound,omitempty"`
	OrphansCleaned      int                    `json:"orphansCleaned,omitempty"`
	Orphans             []OrphanWorktreeReport `json:"orphans,omitempty"`
}

type worktreeCleanupSweeper struct {
	store          *store.Store
	loadProjection func(context.Context, domain.ThreadID) (domain.ThreadProjection, bool, error)
	engine         *orchestrator.Engine
	worktreeCache  *checkpoint.WorktreeCheckoutCache
	rules          config.WorktreeCleanupConfig

	mu     sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
	last   *WorktreeCleanupReport
}

func newWorktreeCleanupSweeper(
	st *store.Store,
	engine *orchestrator.Engine,
	worktreeCache *checkpoint.WorktreeCheckoutCache,
	rules config.WorktreeCleanupConfig,
) *worktreeCleanupSweeper {
	return &worktreeCleanupSweeper{
		store:          st,
		loadProjection: st.Projections().Get,
		engine:         engine,
		worktreeCache:  worktreeCache,
		rules:          rules,
	}
}

func (s *worktreeCleanupSweeper) Start(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.wg.Add(1)
	go s.loop(runCtx)
}

func (s *worktreeCleanupSweeper) Close() {
	s.mu.Lock()
	cancel := s.cancel
	s.cancel = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
}

func (s *worktreeCleanupSweeper) LastReport() *WorktreeCleanupReport {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last == nil {
		return nil
	}
	cp := *s.last
	cp.Orphans = slices.Clone(s.last.Orphans)
	return &cp
}

func (s *worktreeCleanupSweeper) loop(ctx context.Context) {
	defer s.wg.Done()
	ticker := time.NewTicker(worktreeCleanupSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.sweepOnce(ctx)
		}
	}
}

func effectiveWorktreeCleanupRule(cfg config.WorktreeCleanupConfig, proj domain.Project) orchestrator.WorktreeCleanupRule {
	rule := orchestrator.WorktreeCleanupRule{
		Enabled:           cfg.EffectiveEnabled(),
		InactiveAfterDays: cfg.EffectiveInactiveAfterDays(),
		CleanSettled:      cfg.EffectiveCleanSettled(),
		CleanMergedPR:     cfg.EffectiveCleanMergedPR(),
		ProtectDirty:      cfg.EffectiveProtectDirty(),
	}
	if p := proj.WorktreeCleanup; p != nil {
		if p.Enabled != nil {
			rule.Enabled = *p.Enabled
		}
		if p.InactiveAfterDays != nil && *p.InactiveAfterDays > 0 {
			rule.InactiveAfterDays = *p.InactiveAfterDays
		}
		if p.CleanSettled != nil {
			rule.CleanSettled = *p.CleanSettled
		}
		if p.CleanMergedPR != nil {
			rule.CleanMergedPR = *p.CleanMergedPR
		}
		if p.ProtectDirty != nil {
			rule.ProtectDirty = *p.ProtectDirty
		}
	}
	return rule
}

func (s *worktreeCleanupSweeper) sweepOnce(ctx context.Context) WorktreeCleanupReport {
	var report WorktreeCleanupReport
	if s == nil || s.store == nil || s.engine == nil {
		return report
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, worktreeCleanupSweepTimeout)
		defer cancel()
	}
	shells, err := s.store.Projections().ListShells(ctx, store.ThreadListFilter{
		IncludeArchived:  true,
		IncludeSubagents: true,
	})
	if err != nil {
		return report
	}
	projects, err := s.store.Projects().List(ctx, false)
	if err != nil {
		return report
	}
	projByID := make(map[domain.ProjectID]domain.Project, len(projects))
	for _, p := range projects {
		projByID[p.ID] = p
	}
	links, err := s.store.ThreadLinks().ListPullRequestLinks(ctx)
	if err != nil {
		return report
	}
	prsByThread := make(map[domain.ThreadID][]domain.ThreadLinkedPullRequest, len(links))
	for _, link := range links {
		prsByThread[link.ThreadID] = append(prsByThread[link.ThreadID], link.PR)
	}

	now := time.Now().UTC()
	report.RanAt = now
	reposToPrune := make(map[string]struct{})
	var keptIdleShells []domain.ThreadShell
	for _, shell := range shells {
		if ctx.Err() != nil {
			return report
		}
		if !shell.IsIsolatedWorktree() || shell.WorktreeCleanedAt != nil {
			continue
		}
		project, ok := projByID[shell.ProjectID]
		if !ok {
			continue
		}
		rule := effectiveWorktreeCleanupRule(s.rules, project)
		if !rule.Enabled {
			continue
		}
		report.Evaluated++
		prs := prsByThread[shell.ID]
		if !orchestrator.MayBeEligibleForWorktreeCleanup(shell, prs, rule, now) {
			if isKeptIdleWorktreeForCacheReclaim(shell, prs, rule, now) {
				keptIdleShells = append(keptIdleShells, shell)
			}
			continue
		}
		proj, found, err := s.loadProjection(ctx, shell.ID)
		if err != nil || !found {
			continue
		}
		reason, eligible := orchestrator.EvaluateWorktreeCleanup(proj, prs, rule, now)
		if !eligible {
			if isKeptIdleWorktreeForCacheReclaim(shell, prs, rule, now) {
				keptIdleShells = append(keptIdleShells, shell)
			}
			continue
		}
		if err := s.engine.Workspaces.EnqueueWorktreeCleanup(ctx, shell.ID, rule.ProtectDirty, reason); err != nil {
			continue
		}
		report.Enqueued++
		for _, root := range projectRepoRoots(ctx, project) {
			reposToPrune[root] = struct{}{}
		}
	}

	s.reclaimKeptIdleWorktreeCaches(ctx, projects, shells, keptIdleShells, &report)
	s.sweepOrphanWorktrees(ctx, projects, shells, &report, reposToPrune)

	if report.Enqueued > 0 || report.OrphansCleaned > 0 {
		for root := range reposToPrune {
			if ctx.Err() != nil {
				break
			}
			if err := checkpoint.PruneWorktrees(ctx, root); err == nil {
				report.PrunedRepos++
			}
		}
	}
	if s.worktreeCache != nil && ctx.Err() == nil {
		_ = s.worktreeCache.Prune(ctx)
	}
	slices.SortFunc(report.Orphans, func(a, b OrphanWorktreeReport) int {
		return cmp.Compare(a.Path, b.Path)
	})
	stored := report
	stored.Orphans = slices.Clone(report.Orphans)
	s.mu.Lock()
	s.last = &stored
	s.mu.Unlock()
	return report
}

func isThreadShellBusy(shell domain.ThreadShell) bool {
	return shell.Goal.IsActive() ||
		shell.ActiveRunID != nil ||
		shell.RunningTaskCount > 0 ||
		shell.RunningNativeCount > 0 ||
		shell.QueuedRunCount > 0 ||
		shell.PendingRuntimeRequest != nil ||
		shell.ActiveBackgroundWaitCount > 0
}

func isKeptIdleWorktreeForCacheReclaim(
	shell domain.ThreadShell,
	prs []domain.ThreadLinkedPullRequest,
	rule orchestrator.WorktreeCleanupRule,
	now time.Time,
) bool {
	if !rule.Enabled || shell.DeletedAt != nil || !shell.WorktreeOwned || shell.WorktreeCleanedAt != nil {
		return false
	}
	if strings.TrimSpace(shell.WorktreePath) == "" && len(shell.RepoWorktrees) == 0 {
		return false
	}
	if isThreadShellBusy(shell) {
		return false
	}
	if rule.CleanSettled && shell.SettledAt != nil {
		return true
	}
	if rule.CleanMergedPR && slices.ContainsFunc(prs, func(pr domain.ThreadLinkedPullRequest) bool {
		return pr.State != nil && *pr.State == domain.PullRequestStateMerged
	}) {
		return true
	}
	if rule.InactiveAfterDays > 0 {
		inactiveAfter := time.Duration(rule.InactiveAfterDays * float64(24*time.Hour))
		if shell.ActivityAt.Add(inactiveAfter).Before(now) {
			return true
		}
	}
	return false
}

func (s *worktreeCleanupSweeper) reclaimKeptIdleWorktreeCaches(
	ctx context.Context,
	projects []domain.Project,
	allShells []domain.ThreadShell,
	keptIdleShells []domain.ThreadShell,
	report *WorktreeCleanupReport,
) {
	if len(keptIdleShells) == 0 || ctx.Err() != nil {
		return
	}
	protectedRoots := collectProjectRootPaths(projects)
	activePaths := collectBusyThreadWorktreePaths(allShells)
	seen := make(map[string]struct{})

	for _, shell := range keptIdleShells {
		if ctx.Err() != nil {
			return
		}
		for _, rawPath := range threadWorktreePaths(shell) {
			if ctx.Err() != nil {
				return
			}
			if _, err := os.Stat(rawPath); err != nil {
				continue
			}
			canon, err := checkpoint.CanonicalizePath(rawPath)
			if err != nil {
				continue
			}
			if _, dup := seen[canon]; dup {
				continue
			}
			seen[canon] = struct{}{}
			if pathOverlapsAny(canon, protectedRoots) || pathOverlapsAny(canon, activePaths) {
				continue
			}
			release, ok := s.engine.Workspaces.TryAcquireCacheReclaimLease(canon)
			if !ok {
				continue
			}
			res, err := checkpoint.ReclaimRebuildableWorktreeCaches(ctx, canon, 0)
			release()
			if err != nil {
				continue
			}
			report.ReclaimedCacheDirs += res.RemovedDirs
			report.ReclaimedCacheBytes += res.ReclaimedBytes
		}
	}
}

func collectProjectRootPaths(projects []domain.Project) []string {
	seen := make(map[string]struct{})
	var paths []string
	add := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		canon, err := checkpoint.CanonicalizePath(trimmed)
		if err != nil {
			canon = filepath.Clean(trimmed)
		}
		if _, dup := seen[canon]; dup {
			return
		}
		seen[canon] = struct{}{}
		paths = append(paths, canon)
	}
	for _, p := range projects {
		add(p.WorkspaceRoot)
		for _, repo := range p.Repositories {
			add(repo.Path)
		}
	}
	return paths
}

func collectBusyThreadWorktreePaths(shells []domain.ThreadShell) []string {
	seen := make(map[string]struct{})
	var paths []string
	for _, sh := range shells {
		if sh.DeletedAt != nil || !isThreadShellBusy(sh) {
			continue
		}
		for _, raw := range threadWorktreePaths(sh) {
			canon, err := checkpoint.CanonicalizePath(raw)
			if err != nil {
				canon = filepath.Clean(raw)
			}
			if _, dup := seen[canon]; dup {
				continue
			}
			seen[canon] = struct{}{}
			paths = append(paths, canon)
		}
	}
	return paths
}

func threadWorktreePaths(shell domain.ThreadShell) []string {
	if len(shell.RepoWorktrees) > 0 {
		paths := make([]string, 0, len(shell.RepoWorktrees))
		for _, rw := range shell.RepoWorktrees {
			if p := strings.TrimSpace(rw.WorktreePath); p != "" {
				paths = append(paths, p)
			}
		}
		return paths
	}
	if p := strings.TrimSpace(shell.WorktreePath); p != "" {
		return []string{p}
	}
	return nil
}

type orphanCandidate struct {
	path      string
	container string
}

func (s *worktreeCleanupSweeper) sweepOrphanWorktrees(
	ctx context.Context,
	projects []domain.Project,
	shells []domain.ThreadShell,
	report *WorktreeCleanupReport,
	reposToPrune map[string]struct{},
) {
	protectedPaths := collectProtectedWorktreePaths(projects, shells)
	baseDirs := collectEnabledWorktreeBaseDirs(ctx, s.rules, projects)
	seenOrphans := make(map[string]struct{})
	containersToTrim := make(map[string]struct{})

	for baseDir, roots := range baseDirs {
		if ctx.Err() != nil {
			return
		}
		candidates := discoverOrphanWorktrees(ctx, baseDir, protectedPaths)
		for _, cand := range candidates {
			if ctx.Err() != nil {
				return
			}
			if _, dup := seenOrphans[cand.path]; dup {
				continue
			}
			seenOrphans[cand.path] = struct{}{}
			report.OrphansFound++

			mainRoot, err := checkpoint.MainRepoRoot(ctx, cand.path)
			if err != nil || mainRoot == cand.path || !slices.Contains(roots, mainRoot) {
				report.Orphans = append(report.Orphans, OrphanWorktreeReport{Path: cand.path, Reason: "cannot confirm project ownership"})
				continue
			}
			dirty, err := checkpoint.IsWorktreeDirty(ctx, cand.path)
			if err != nil {
				report.Orphans = append(report.Orphans, OrphanWorktreeReport{
					Path:    cand.path,
					Cleaned: false,
					Reason:  fmt.Sprintf("dirty-state scan error: %v", err),
				})
				continue
			}
			if dirty.Dirty() {
				report.Orphans = append(report.Orphans, OrphanWorktreeReport{
					Path:    cand.path,
					Cleaned: false,
					Reason:  dirty.Reason,
				})
				continue
			}

			ignored, err := checkpoint.HasIgnoredFiles(ctx, cand.path)
			if err != nil {
				report.Orphans = append(report.Orphans, OrphanWorktreeReport{
					Path:    cand.path,
					Cleaned: false,
					Reason:  fmt.Sprintf("ignored-file scan error: %v", err),
				})
				continue
			}
			if ignored {
				report.Orphans = append(report.Orphans, OrphanWorktreeReport{
					Path:    cand.path,
					Cleaned: false,
					Reason:  "contains gitignored files",
				})
				continue
			}

			if err := checkpoint.RemoveWorktree(ctx, mainRoot, cand.path, false); err != nil {
				report.Orphans = append(report.Orphans, OrphanWorktreeReport{
					Path:    cand.path,
					Cleaned: false,
					Reason:  err.Error(),
				})
				continue
			}

			report.OrphansCleaned++
			report.Orphans = append(report.Orphans, OrphanWorktreeReport{
				Path:    cand.path,
				Cleaned: true,
			})
			reposToPrune[mainRoot] = struct{}{}
			if cand.container != "" {
				containersToTrim[cand.container] = struct{}{}
			}
		}
	}

	for container := range containersToTrim {
		if !pathOverlapsAny(container, protectedPaths) {
			_ = removeEmptyDirTree(container)
		}
	}
}

func collectProtectedWorktreePaths(projects []domain.Project, shells []domain.ThreadShell) []string {
	seen := make(map[string]struct{})
	var paths []string
	add := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		canon, err := checkpoint.CanonicalizePath(trimmed)
		if err != nil {
			canon = filepath.Clean(trimmed)
		}
		if _, dup := seen[canon]; dup {
			return
		}
		seen[canon] = struct{}{}
		paths = append(paths, canon)
	}
	for _, p := range projects {
		add(p.WorkspaceRoot)
		for _, repo := range p.Repositories {
			add(repo.Path)
		}
	}
	for _, sh := range shells {
		if sh.DeletedAt != nil {
			continue
		}
		add(sh.WorktreePath)
		for _, rw := range sh.RepoWorktrees {
			add(rw.WorktreePath)
		}
	}
	return paths
}

func collectEnabledWorktreeBaseDirs(ctx context.Context, cfg config.WorktreeCleanupConfig, projects []domain.Project) map[string][]string {
	dirs := make(map[string][]string)
	for _, p := range projects {
		if !effectiveWorktreeCleanupRule(cfg, p).Enabled {
			continue
		}
		if strings.TrimSpace(p.WorkspaceRoot) == "" {
			continue
		}
		base := orchestrator.ResolveWorktreeBaseDir(p)
		info, err := os.Lstat(base)
		if err != nil || info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
			continue
		}
		canon, err := checkpoint.CanonicalizePath(base)
		if err != nil {
			continue
		}
		dirs[canon] = append(dirs[canon], projectRepoRoots(ctx, p)...)
	}
	return dirs
}

func discoverOrphanWorktrees(ctx context.Context, baseDir string, protectedPaths []string) []orphanCandidate {
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		return nil
	}
	var found []orphanCandidate
	scanned := 0
	for _, entry := range entries {
		if ctx.Err() != nil || scanned >= maxOrphanScanEntries {
			break
		}
		scanned++
		if entry.Type()&fs.ModeSymlink != 0 || !entry.IsDir() {
			continue
		}
		id, managed := strings.CutPrefix(entry.Name(), "thr_")
		if !managed || uuid.Validate(id) != nil {
			continue
		}
		candidate := filepath.Join(baseDir, entry.Name())
		if !checkpoint.PathContains(baseDir, candidate) || candidate == baseDir {
			continue
		}
		if pathOverlapsAny(candidate, protectedPaths) {
			continue
		}
		if isLinkedWorktreeMarker(candidate) {
			found = append(found, orphanCandidate{path: candidate})
			continue
		}
		nested := discoverNestedOrphanWorktrees(ctx, candidate, candidate, protectedPaths, 1, &scanned)
		found = append(found, nested...)
	}
	return found
}

func discoverNestedOrphanWorktrees(
	ctx context.Context,
	container string,
	dir string,
	protectedPaths []string,
	depth int,
	scanned *int,
) []orphanCandidate {
	if depth > maxOrphanContainerDepth || ctx.Err() != nil || *scanned >= maxOrphanScanEntries {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var found []orphanCandidate
	for _, entry := range entries {
		if ctx.Err() != nil || *scanned >= maxOrphanScanEntries {
			break
		}
		*scanned++
		if entry.Type()&fs.ModeSymlink != 0 || !entry.IsDir() || entry.Name() == ".git" {
			continue
		}
		child := filepath.Join(dir, entry.Name())
		if !checkpoint.PathContains(container, child) || child == container {
			continue
		}
		if pathOverlapsAny(child, protectedPaths) {
			continue
		}
		if isLinkedWorktreeMarker(child) {
			found = append(found, orphanCandidate{path: child, container: container})
			continue
		}
		found = append(found, discoverNestedOrphanWorktrees(ctx, container, child, protectedPaths, depth+1, scanned)...)
	}
	return found
}

func isLinkedWorktreeMarker(dir string) bool {
	info, err := os.Lstat(filepath.Join(dir, ".git"))
	if err != nil {
		return false
	}
	return info.Mode().IsRegular()
}

func pathOverlapsAny(candidate string, protected []string) bool {
	for _, p := range protected {
		if checkpoint.PathContains(p, candidate) || checkpoint.PathContains(candidate, p) {
			return true
		}
	}
	return false
}

func removeEmptyDirTree(root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		if entry.Type()&fs.ModeSymlink != 0 {
			continue
		}
		if entry.IsDir() {
			_ = removeEmptyDirTree(filepath.Join(root, entry.Name()))
		}
	}
	return os.Remove(root)
}

func projectRepoRoots(ctx context.Context, p domain.Project) []string {
	seen := make(map[string]struct{})
	var roots []string
	add := func(path string) {
		if strings.TrimSpace(path) == "" {
			return
		}
		root, err := checkpoint.RepoRoot(ctx, path)
		if err != nil || root == "" {
			return
		}
		if _, dup := seen[root]; dup {
			return
		}
		seen[root] = struct{}{}
		roots = append(roots, root)
	}
	add(p.WorkspaceRoot)
	for _, repo := range p.Repositories {
		add(repo.Path)
	}
	if len(roots) == 0 && strings.TrimSpace(p.WorkspaceRoot) != "" {
		if discovered, err := checkpoint.DiscoverRepositories(ctx, p.WorkspaceRoot, p.TrackedFolders, p.IgnoredRepos); err == nil {
			for _, repo := range discovered {
				add(repo.Path)
			}
		}
	}
	return roots
}

func (a *App) SweepWorktreesOnce(ctx context.Context) (WorktreeCleanupReport, error) {
	if a == nil || a.worktreeCleanup == nil {
		return WorktreeCleanupReport{}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return a.worktreeCleanup.sweepOnce(ctx), nil
}
