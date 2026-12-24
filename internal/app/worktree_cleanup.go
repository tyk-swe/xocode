package app

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/store"
)

const worktreeCleanupSweepInterval = 5 * time.Minute

type WorktreeCleanupReport struct {
	Evaluated   int `json:"evaluated"`
	Enqueued    int `json:"enqueued"`
	PrunedRepos int `json:"prunedRepos"`
}

type worktreeCleanupSweeper struct {
	store  *store.Store
	engine *orchestrator.Engine
	rules  config.WorktreeCleanupConfig

	mu     sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newWorktreeCleanupSweeper(st *store.Store, engine *orchestrator.Engine, rules config.WorktreeCleanupConfig) *worktreeCleanupSweeper {
	return &worktreeCleanupSweeper{
		store:  st,
		engine: engine,
		rules:  rules,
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
	reposToPrune := make(map[string]struct{})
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
		proj, found, err := s.store.Projections().Get(ctx, shell.ID)
		if err != nil || !found {
			continue
		}
		reason, eligible := orchestrator.EvaluateWorktreeCleanup(proj, prsByThread[shell.ID], rule, now)
		if !eligible {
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

	if report.Enqueued > 0 {
		for root := range reposToPrune {
			if ctx.Err() != nil {
				break
			}
			if err := checkpoint.PruneWorktrees(ctx, root); err == nil {
				report.PrunedRepos++
			}
		}
	}
	return report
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
