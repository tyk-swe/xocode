package app

import (
	"context"
	"path/filepath"
	"strings"
	"sync"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/vcs"
)

type vcsCoordinator struct {
	store   *store.Store
	engine  *orchestrator.Engine
	watcher *vcs.Watcher

	mu     sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newVCSCoordinator(st *store.Store, engine *orchestrator.Engine, opts ...vcs.Option) *vcsCoordinator {
	return &vcsCoordinator{
		store:   st,
		engine:  engine,
		watcher: vcs.NewWatcher(opts...),
	}
}

func (c *vcsCoordinator) Start(ctx context.Context) {
	if c == nil || c.watcher == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cancel != nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithCancel(ctx)
	if err := c.watcher.Start(runCtx); err != nil {
		cancel()
		return
	}
	c.cancel = cancel
	orchSub := c.engine.SubscribeDeltas()
	vcsCh, unsubVCS := c.watcher.Subscribe()
	c.wg.Add(1)
	go c.loop(runCtx, orchSub, vcsCh, unsubVCS)
}

func (c *vcsCoordinator) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	cancel := c.cancel
	c.cancel = nil
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if c.watcher != nil {
		c.watcher.Close()
	}
	c.wg.Wait()
}

func (c *vcsCoordinator) Pause(repoRoot string) func() {
	if c == nil || c.watcher == nil {
		return func() {}
	}
	return c.watcher.Pause(repoRoot)
}

func (c *vcsCoordinator) Subscribe() (<-chan vcs.Update, func()) {
	if c == nil || c.watcher == nil {
		ch := make(chan vcs.Update)
		close(ch)
		return ch, func() {}
	}
	return c.watcher.Subscribe()
}

func (c *vcsCoordinator) loop(ctx context.Context, orchSub *orchestrator.Subscription, vcsCh <-chan vcs.Update, unsubVCS func()) {
	defer c.wg.Done()
	defer orchSub.Close()
	defer unsubVCS()

	c.syncWorkspaces(ctx)
	orchCh := orchSub.Events()
	for {
		select {
		case <-ctx.Done():
			return
		case live, ok := <-orchCh:
			if !ok {
				orchCh = nil
				continue
			}
			if shouldResyncVCSWorkspaces(live) {
				c.syncWorkspaces(ctx)
			}
		case upd, ok := <-vcsCh:
			if !ok {
				return
			}
			c.syncWorktreeBranch(ctx, upd)
		}
	}
}

func shouldResyncVCSWorkspaces(live orchestrator.LiveEvent) bool {
	if live.ProjectsChanged {
		return true
	}
	switch live.Event.Event.Type {
	case domain.EventThreadCreated,
		domain.EventThreadArchived,
		domain.EventThreadUnarchived,
		domain.EventThreadDeleted,
		domain.EventThreadMetadataUpdated,
		domain.EventThreadSettledUpdated:
		return true
	default:
		return false
	}
}

func (c *vcsCoordinator) syncWorkspaces(ctx context.Context) {
	if c == nil || c.watcher == nil || c.store == nil || ctx.Err() != nil {
		return
	}
	projects, err := c.store.Projects().List(ctx, false)
	if err != nil {
		return
	}
	shells, err := c.store.Projections().ListShells(ctx, store.ThreadListFilter{
		IncludeArchived:  false,
		IncludeSubagents: true,
	})
	if err != nil {
		return
	}
	activeProjects := make(map[domain.ProjectID]struct{}, len(projects))
	dirs := make([]string, 0, len(projects)+len(shells))
	for _, p := range projects {
		activeProjects[p.ID] = struct{}{}
		if root := strings.TrimSpace(p.WorkspaceRoot); root != "" {
			dirs = append(dirs, root)
		}
	}
	for _, s := range shells {
		if s.Settled {
			continue
		}
		if _, active := activeProjects[s.ProjectID]; !active {
			continue
		}
		if wt := strings.TrimSpace(s.WorktreePath); wt != "" {
			dirs = append(dirs, wt)
		}
	}
	c.watcher.SyncWorkspaces(ctx, dirs)
}

func (c *vcsCoordinator) syncWorktreeBranch(ctx context.Context, upd vcs.Update) {
	if c == nil || c.store == nil || c.engine == nil || upd.Status.Branch == "" || ctx.Err() != nil {
		return
	}
	shells, err := c.store.Projections().ListShells(ctx, store.ThreadListFilter{IncludeSubagents: true})
	if err != nil {
		return
	}
	for _, s := range shells {
		if s.Settled || s.WorktreePath == "" || s.Branch == upd.Status.Branch {
			continue
		}
		if sameCanonicalPath(s.WorktreePath, upd.Workdir) {
			_ = c.engine.Threads.SyncThreadBranch(ctx, s.ID, s.WorktreePath, s.Branch, upd.Status.Branch)
		}
	}
}

func sameCanonicalPath(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	ca, errA := checkpoint.CanonicalizePath(a)
	if errA != nil {
		ca = filepath.Clean(a)
	}
	cb, errB := checkpoint.CanonicalizePath(b)
	if errB != nil {
		cb = filepath.Clean(b)
	}
	return ca == cb
}

func (a *App) SubscribeVCS() (<-chan vcs.Update, func()) {
	if a == nil || a.vcs == nil {
		ch := make(chan vcs.Update)
		close(ch)
		return ch, func() {}
	}
	return a.vcs.Subscribe()
}

func (a *App) syncVCSWorkspaces(ctx context.Context) {
	if a == nil || a.vcs == nil {
		return
	}
	a.vcs.syncWorkspaces(ctx)
}
