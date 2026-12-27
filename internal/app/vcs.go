package app

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/vcs"
)

const (
	defaultVCSFetchInterval = config.DefaultVCSFetchIntervalSeconds * time.Second
	maxIdleBackoffShift     = 4
	maxFailureBackoffShift  = 5
)

type vcsCoordinatorOption func(*vcsCoordinator)

func withVCSFetchInterval(d time.Duration) vcsCoordinatorOption {
	return func(c *vcsCoordinator) {
		c.fetchInterval = d
	}
}

func withVCSIdleBackoffAfter(d time.Duration) vcsCoordinatorOption {
	return func(c *vcsCoordinator) {
		if d > 0 {
			c.idleBackoffAfter = d
		}
	}
}

func withVCSMaxIdleBackoff(d time.Duration) vcsCoordinatorOption {
	return func(c *vcsCoordinator) {
		if d > 0 {
			c.maxIdleBackoff = d
		}
	}
}

func withVCSMaxFailureBackoff(d time.Duration) vcsCoordinatorOption {
	return func(c *vcsCoordinator) {
		if d > 0 {
			c.maxFailureBackoff = d
		}
	}
}

func withVCSFetchFunc(fn func(context.Context, string) error) vcsCoordinatorOption {
	return func(c *vcsCoordinator) {
		if fn != nil {
			c.fetchRemote = fn
		}
	}
}

func withVCSFastForwardFunc(fn func(context.Context, string, checkpoint.WorkspaceGitStatus) error) vcsCoordinatorOption {
	return func(c *vcsCoordinator) {
		if fn != nil {
			c.fastForward = fn
		}
	}
}

func withVCSWatcherOptions(opts ...vcs.Option) vcsCoordinatorOption {
	return func(c *vcsCoordinator) {
		c.watcherOpts = append(c.watcherOpts, opts...)
	}
}

type repoFetchLoop struct {
	repoRoot     string
	cancel       context.CancelFunc
	workdirs     []string
	lastActivity time.Time
}

type vcsCoordinator struct {
	store             *store.Store
	engine            *orchestrator.Engine
	watcher           *vcs.Watcher
	watcherOpts       []vcs.Option
	fetchInterval     time.Duration
	idleBackoffAfter  time.Duration
	maxIdleBackoff    time.Duration
	maxFailureBackoff time.Duration
	fetchRemote       func(context.Context, string) error
	fastForward       func(context.Context, string, checkpoint.WorkspaceGitStatus) error
	now               func() time.Time

	mu          sync.Mutex
	runCtx      context.Context
	cancel      context.CancelFunc
	wg          sync.WaitGroup
	pausedRepos map[string]int
	fetchLoops  map[string]*repoFetchLoop
	autoPulling map[string]bool
}

func newVCSCoordinator(st *store.Store, engine *orchestrator.Engine, opts ...vcsCoordinatorOption) *vcsCoordinator {
	c := &vcsCoordinator{
		store:         st,
		engine:        engine,
		fetchInterval: defaultVCSFetchInterval,
		fetchRemote:   checkpoint.FetchRemote,
		fastForward:   checkpoint.FastForwardToUpstream,
		now:           time.Now,
		pausedRepos:   make(map[string]int),
		fetchLoops:    make(map[string]*repoFetchLoop),
		autoPulling:   make(map[string]bool),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	if c.fetchInterval > 0 {
		if c.idleBackoffAfter <= 0 {
			c.idleBackoffAfter = 2 * c.fetchInterval
		}
		if c.maxIdleBackoff <= 0 {
			c.maxIdleBackoff = c.fetchInterval << maxIdleBackoffShift
		}
		if c.maxFailureBackoff <= 0 {
			c.maxFailureBackoff = c.fetchInterval << maxFailureBackoffShift
		}
	}
	c.watcher = vcs.NewWatcher(c.watcherOpts...)
	return c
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
	c.runCtx = runCtx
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
	c.runCtx = nil
	for key, loop := range c.fetchLoops {
		loop.cancel()
		delete(c.fetchLoops, key)
	}
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if c.watcher != nil {
		c.watcher.Close()
	}
	c.wg.Wait()
}

func canonicalKey(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	if canonical, err := checkpoint.CanonicalizePath(trimmed); err == nil {
		return canonical
	}
	return filepath.Clean(trimmed)
}

func (c *vcsCoordinator) Pause(repoRoot string) func() {
	if c == nil || c.watcher == nil {
		return func() {}
	}
	key := canonicalKey(repoRoot)
	if key == "" {
		return func() {}
	}
	c.mu.Lock()
	c.pausedRepos[key]++
	c.mu.Unlock()
	releaseWatcher := c.watcher.Pause(repoRoot)

	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			c.pausedRepos[key]--
			if c.pausedRepos[key] <= 0 {
				delete(c.pausedRepos, key)
			}
			c.mu.Unlock()
			releaseWatcher()
		})
	}
}

func (c *vcsCoordinator) isRepoPausedLocked(repoRoot string, extraDirs ...string) bool {
	if c.pausedRepos[repoRoot] > 0 {
		return true
	}
	for _, dir := range extraDirs {
		if k := canonicalKey(dir); k != "" && c.pausedRepos[k] > 0 {
			return true
		}
	}
	if loop, ok := c.fetchLoops[repoRoot]; ok {
		for _, wd := range loop.workdirs {
			if c.pausedRepos[wd] > 0 {
				return true
			}
		}
	}
	return false
}

func (c *vcsCoordinator) isRepoPaused(repoRoot string, extraDirs ...string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.isRepoPausedLocked(repoRoot, extraDirs...)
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
			c.recordWorkdirActivity(upd.Workdir)
			c.syncWorktreeBranch(ctx, upd)
			c.maybeAutoPull(ctx, upd)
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
	c.syncFetchLoops(ctx, dirs)
}

func (c *vcsCoordinator) syncFetchLoops(ctx context.Context, dirs []string) {
	if c.fetchInterval <= 0 || ctx.Err() != nil {
		return
	}
	desired := make(map[string]map[string]struct{})
	for _, dir := range dirs {
		if ctx.Err() != nil {
			return
		}
		wd := canonicalKey(dir)
		if wd == "" {
			continue
		}
		mainRoot, err := checkpoint.MainRepoRoot(ctx, wd)
		if err != nil {
			continue
		}
		repoKey := canonicalKey(mainRoot)
		if repoKey == "" {
			continue
		}
		set, ok := desired[repoKey]
		if !ok {
			set = make(map[string]struct{})
			desired[repoKey] = set
		}
		set[wd] = struct{}{}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.runCtx == nil {
		return
	}
	for repoKey, loop := range c.fetchLoops {
		if _, keep := desired[repoKey]; !keep {
			loop.cancel()
			delete(c.fetchLoops, repoKey)
		}
	}
	for repoKey, wdSet := range desired {
		workdirs := make([]string, 0, len(wdSet))
		for wd := range wdSet {
			workdirs = append(workdirs, wd)
		}
		if existing, ok := c.fetchLoops[repoKey]; ok {
			existing.workdirs = workdirs
			continue
		}
		loopCtx, loopCancel := context.WithCancel(c.runCtx)
		c.fetchLoops[repoKey] = &repoFetchLoop{
			repoRoot:     repoKey,
			cancel:       loopCancel,
			workdirs:     workdirs,
			lastActivity: c.now(),
		}
		c.wg.Add(1)
		go c.runRepoFetchLoop(loopCtx, repoKey)
	}
}

func (c *vcsCoordinator) recordWorkdirActivity(workdir string) {
	key := canonicalKey(workdir)
	if key == "" {
		return
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	for repoKey, loop := range c.fetchLoops {
		if repoKey == key {
			loop.lastActivity = now
			continue
		}
		for _, wd := range loop.workdirs {
			if wd == key {
				loop.lastActivity = now
				break
			}
		}
	}
}

func (c *vcsCoordinator) isRepoIdle(repoRoot string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	loop, ok := c.fetchLoops[repoRoot]
	if !ok {
		return false
	}
	return c.now().Sub(loop.lastActivity) >= c.idleBackoffAfter
}

func (c *vcsCoordinator) nextFetchDelay(failureStreak, idleStreak int) time.Duration {
	if failureStreak > 0 {
		shift := min(failureStreak, maxFailureBackoffShift)
		d := c.fetchInterval << shift
		if d <= 0 || d > c.maxFailureBackoff {
			return c.maxFailureBackoff
		}
		return d
	}
	if idleStreak > 0 {
		shift := min(idleStreak, maxIdleBackoffShift)
		d := c.fetchInterval << shift
		if d <= 0 || d > c.maxIdleBackoff {
			return c.maxIdleBackoff
		}
		return d
	}
	return c.fetchInterval
}

func (c *vcsCoordinator) runRepoFetchLoop(ctx context.Context, repoRoot string) {
	defer c.wg.Done()
	failureStreak := 0
	idleStreak := 0
	timer := time.NewTimer(c.fetchInterval)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if ctx.Err() != nil {
				return
			}
			if c.isRepoPaused(repoRoot) {
				timer.Reset(c.nextFetchDelay(failureStreak, idleStreak))
				continue
			}
			err := c.fetchRemote(ctx, repoRoot)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				failureStreak++
				idleStreak = 0
			} else {
				failureStreak = 0
				if c.isRepoIdle(repoRoot) {
					idleStreak++
				} else {
					idleStreak = 0
				}
			}
			timer.Reset(c.nextFetchDelay(failureStreak, idleStreak))
		}
	}
}

func (c *vcsCoordinator) maybeAutoPull(ctx context.Context, upd vcs.Update) {
	if c == nil || c.store == nil || ctx.Err() != nil {
		return
	}
	st := upd.Status
	if st.DetachedHEAD || st.Branch == "" || st.Upstream == "" {
		return
	}
	if st.Ahead != 0 || st.Behind <= 0 {
		return
	}
	if st.UncommittedFiles != 0 || st.Additions != 0 || st.Deletions != 0 {
		return
	}
	if !isDefaultBranch(st.Branch, st.BaseBranch, st.Upstream) {
		return
	}

	projects, err := c.store.Projects().List(ctx, false)
	if err != nil {
		return
	}
	var matched *domain.Project
	for i := range projects {
		if sameCanonicalPath(projects[i].WorkspaceRoot, upd.Workdir) {
			matched = &projects[i]
			break
		}
	}
	if matched == nil || matched.DefaultAutoPull == nil || !*matched.DefaultAutoPull {
		return
	}

	repoKey := canonicalKey(st.RepoRoot)
	if repoKey == "" {
		repoKey = canonicalKey(upd.Workdir)
	}
	if repoKey == "" {
		return
	}

	c.mu.Lock()
	if c.runCtx == nil || c.isRepoPausedLocked(repoKey, upd.Workdir) || c.autoPulling[repoKey] {
		c.mu.Unlock()
		return
	}
	c.autoPulling[repoKey] = true
	c.pausedRepos[repoKey]++
	c.wg.Add(1)
	c.mu.Unlock()

	releaseWatcher := c.watcher.Pause(repoKey)
	go func() {
		defer c.wg.Done()
		defer func() {
			c.mu.Lock()
			delete(c.autoPulling, repoKey)
			c.pausedRepos[repoKey]--
			if c.pausedRepos[repoKey] <= 0 {
				delete(c.pausedRepos, repoKey)
			}
			c.mu.Unlock()
			releaseWatcher()
		}()
		if err := c.engine.Workspaces.AssertCheckoutIdle(ctx, upd.Workdir, ""); err != nil {
			return
		}
		_ = c.fastForward(ctx, upd.Workdir, st)
	}()
}

func isDefaultBranch(branch, baseBranch, upstream string) bool {
	if branch == "" || baseBranch == "" {
		return false
	}
	if branch == baseBranch {
		return true
	}
	if strings.TrimPrefix(baseBranch, "origin/") == branch {
		return true
	}
	if upstream != "" && baseBranch == upstream && strings.HasSuffix(upstream, "/"+branch) {
		return true
	}
	return false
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
