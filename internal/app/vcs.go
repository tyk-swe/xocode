package app

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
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

func withVCSNotices(notices *noticeHub) vcsCoordinatorOption {
	return func(c *vcsCoordinator) {
		c.notices = notices
	}
}

type vcsFetchPolicy struct {
	fetchInterval     time.Duration
	maxIdleBackoff    time.Duration
	maxFailureBackoff time.Duration
}

func (p vcsFetchPolicy) nextFetchDelay(failureStreak, idleStreak int) time.Duration {
	if failureStreak > 0 {
		shift := min(failureStreak, maxFailureBackoffShift)
		d := p.fetchInterval << shift
		if d <= 0 || d > p.maxFailureBackoff {
			return p.maxFailureBackoff
		}
		return d
	}
	if idleStreak > 0 {
		shift := min(idleStreak, maxIdleBackoffShift)
		d := p.fetchInterval << shift
		if d <= 0 || d > p.maxIdleBackoff {
			return p.maxIdleBackoff
		}
		return d
	}
	return p.fetchInterval
}

type vcsHealthEvent struct {
	workdirs  []string
	syncError string
}

type repoSyncHealth struct {
	repoRoot               string
	workdirs               []string
	lastFetchAttempt       time.Time
	lastFetchSuccess       time.Time
	failureStreak          int
	lastFetchError         string
	fetchNoticeSent        bool
	lastAutoPullAt         time.Time
	lastAutoPullError      string
	lastAutoPullSkip       string
	autoPullNoticeSent     bool
	lastAutoPullNoticedErr string
}

func repoSyncError(h *repoSyncHealth) string {
	if h == nil {
		return ""
	}
	if h.lastFetchError != "" {
		return "fetch: " + h.lastFetchError
	}
	if h.lastAutoPullError != "" {
		return "auto-pull: " + h.lastAutoPullError
	}
	return ""
}

func conciseVCSError(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.TrimSpace(strings.ReplaceAll(err.Error(), "\n", " "))
	if len(msg) > 160 {
		return msg[:157] + "..."
	}
	return msg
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
	notices           *noticeHub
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
	repoHealth  map[string]*repoSyncHealth
	healthSubs  map[chan vcsHealthEvent]struct{}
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
		repoHealth:    make(map[string]*repoSyncHealth),
		healthSubs:    make(map[chan vcsHealthEvent]struct{}),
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

func (c *vcsCoordinator) SubscribeHealth() (<-chan vcsHealthEvent, func()) {
	if c == nil {
		ch := make(chan vcsHealthEvent)
		close(ch)
		return ch, func() {}
	}
	ch := make(chan vcsHealthEvent, 16)
	c.mu.Lock()
	c.healthSubs[ch] = struct{}{}
	c.mu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			c.mu.Lock()
			delete(c.healthSubs, ch)
			close(ch)
			c.mu.Unlock()
		})
	}
}

func (c *vcsCoordinator) emitHealthLocked(h *repoSyncHealth) {
	if len(c.healthSubs) == 0 || h == nil {
		return
	}
	seen := make(map[string]struct{}, len(h.workdirs)+1)
	workdirs := make([]string, 0, len(h.workdirs)+1)
	add := func(dir string) {
		if dir == "" {
			return
		}
		if _, ok := seen[dir]; ok {
			return
		}
		seen[dir] = struct{}{}
		workdirs = append(workdirs, dir)
	}
	add(h.repoRoot)
	for _, wd := range h.workdirs {
		add(wd)
	}
	ev := vcsHealthEvent{
		workdirs:  workdirs,
		syncError: repoSyncError(h),
	}
	for ch := range c.healthSubs {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (c *vcsCoordinator) SetFetchInterval(d time.Duration) {
	if c == nil {
		return
	}
	if d < 0 {
		d = 0
	}
	c.mu.Lock()
	if c.fetchInterval == d {
		c.mu.Unlock()
		return
	}
	c.fetchInterval = d
	if d > 0 {
		c.idleBackoffAfter = 2 * d
		c.maxIdleBackoff = d << maxIdleBackoffShift
		c.maxFailureBackoff = d << maxFailureBackoffShift
	} else {
		c.idleBackoffAfter = 0
		c.maxIdleBackoff = 0
		c.maxFailureBackoff = 0
	}
	for key, loop := range c.fetchLoops {
		loop.cancel()
		delete(c.fetchLoops, key)
	}
	runCtx := c.runCtx
	c.mu.Unlock()

	if runCtx != nil && d > 0 {
		c.syncWorkspaces(runCtx)
	}
}

func (c *vcsCoordinator) SyncErrorForWorkdir(workdir string) string {
	if c == nil {
		return ""
	}
	key := canonicalKey(workdir)
	if key == "" {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if h, ok := c.repoHealth[key]; ok {
		return repoSyncError(h)
	}
	for _, h := range c.repoHealth {
		if slices.Contains(h.workdirs, key) {
			return repoSyncError(h)
		}
	}
	return ""
}

func (c *vcsCoordinator) HealthSnapshot(fallbackInterval time.Duration) DoctorVCSStatus {
	if c == nil {
		secs := int(fallbackInterval.Seconds())
		return DoctorVCSStatus{
			FetchIntervalSeconds: secs,
			Enabled:              secs > 0,
			Repos:                []DoctorVCSRepoHealth{},
		}
	}
	var watchedCount int
	if c.watcher != nil {
		watchedCount = len(c.watcher.WatchedWorkspaces())
	}
	c.mu.Lock()
	secs := int(c.fetchInterval.Seconds())
	repos := make([]DoctorVCSRepoHealth, 0, len(c.repoHealth))
	failing := 0
	for _, h := range c.repoHealth {
		if h.lastFetchError != "" || h.lastAutoPullError != "" {
			failing++
		}
		repos = append(repos, DoctorVCSRepoHealth{
			RepoRoot:           h.repoRoot,
			Workdirs:           slices.Clone(h.workdirs),
			LastFetchAttemptAt: h.lastFetchAttempt,
			LastFetchSuccessAt: h.lastFetchSuccess,
			FailureStreak:      h.failureStreak,
			LastFetchError:     h.lastFetchError,
			LastAutoPullAt:     h.lastAutoPullAt,
			LastAutoPullError:  h.lastAutoPullError,
			LastAutoPullSkip:   h.lastAutoPullSkip,
		})
	}
	c.mu.Unlock()

	slices.SortFunc(repos, func(a, b DoctorVCSRepoHealth) int {
		return cmp.Compare(a.RepoRoot, b.RepoRoot)
	})
	return DoctorVCSStatus{
		FetchIntervalSeconds: secs,
		Enabled:              secs > 0,
		WatchedWorkspaces:    watchedCount,
		TrackedRepos:         len(repos),
		FailingRepos:         failing,
		Repos:                repos,
	}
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

func projectVCSRoots(ctx context.Context, p domain.Project) []string {
	seen := make(map[string]struct{})
	var roots []string
	add := func(path string) {
		key := canonicalKey(path)
		if key == "" {
			return
		}
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		roots = append(roots, key)
	}

	discoveredOK := false
	if root := strings.TrimSpace(p.WorkspaceRoot); root != "" {
		if discovered, err := checkpoint.DiscoverRepositories(ctx, root, p.TrackedFolders, p.IgnoredRepos); err == nil {
			discoveredOK = true
			for _, repo := range discovered {
				add(repo.Path)
			}
		}
	}
	if !discoveredOK || len(p.IgnoredRepos) == 0 {
		for _, repo := range p.Repositories {
			add(repo.Path)
		}
	}
	if len(roots) == 0 && len(p.IgnoredRepos) == 0 {
		add(p.WorkspaceRoot)
	}
	return roots
}

func projectOwnsWorkdir(ctx context.Context, p domain.Project, workdir string) bool {
	if len(p.IgnoredRepos) == 0 && sameCanonicalPath(p.WorkspaceRoot, workdir) {
		return true
	}
	for _, root := range projectVCSRoots(ctx, p) {
		if sameCanonicalPath(root, workdir) {
			return true
		}
	}
	return false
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
	seenDirs := make(map[string]struct{}, len(projects)+len(shells))
	dirs := make([]string, 0, len(projects)+len(shells))
	addDir := func(dir string) {
		trimmed := strings.TrimSpace(dir)
		if trimmed == "" {
			return
		}
		key := canonicalKey(trimmed)
		if key == "" {
			return
		}
		if _, dup := seenDirs[key]; dup {
			return
		}
		seenDirs[key] = struct{}{}
		dirs = append(dirs, key)
	}
	for _, p := range projects {
		activeProjects[p.ID] = struct{}{}
		for _, root := range projectVCSRoots(ctx, p) {
			addDir(root)
		}
	}
	for _, s := range shells {
		if s.Settled {
			continue
		}
		if _, active := activeProjects[s.ProjectID]; !active {
			continue
		}
		addDir(s.WorktreePath)
	}
	c.watcher.SyncWorkspaces(ctx, dirs)
	c.syncFetchLoops(ctx, dirs)
}

func (c *vcsCoordinator) syncFetchLoops(ctx context.Context, dirs []string) {
	if ctx.Err() != nil {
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
	for repoKey := range c.repoHealth {
		if _, keep := desired[repoKey]; !keep {
			delete(c.repoHealth, repoKey)
		}
	}
	for repoKey, wdSet := range desired {
		workdirs := make([]string, 0, len(wdSet))
		for wd := range wdSet {
			workdirs = append(workdirs, wd)
		}
		slices.Sort(workdirs)
		h, ok := c.repoHealth[repoKey]
		if !ok {
			h = &repoSyncHealth{repoRoot: repoKey}
			c.repoHealth[repoKey] = h
		}
		h.workdirs = workdirs
	}
	if c.runCtx == nil {
		return
	}
	if c.fetchInterval <= 0 {
		for repoKey, loop := range c.fetchLoops {
			loop.cancel()
			delete(c.fetchLoops, repoKey)
		}
		return
	}
	policy := c.fetchPolicyLocked()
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
		slices.Sort(workdirs)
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
		go c.runRepoFetchLoop(loopCtx, repoKey, policy)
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

func (c *vcsCoordinator) fetchPolicyLocked() vcsFetchPolicy {
	return vcsFetchPolicy{
		fetchInterval:     c.fetchInterval,
		maxIdleBackoff:    c.maxIdleBackoff,
		maxFailureBackoff: c.maxFailureBackoff,
	}
}

func (c *vcsCoordinator) nextFetchDelay(failureStreak, idleStreak int) time.Duration {
	c.mu.Lock()
	policy := c.fetchPolicyLocked()
	c.mu.Unlock()
	return policy.nextFetchDelay(failureStreak, idleStreak)
}

func (c *vcsCoordinator) ensureRepoHealthLocked(repoRoot string, workdir string) *repoSyncHealth {
	h, ok := c.repoHealth[repoRoot]
	if !ok {
		h = &repoSyncHealth{repoRoot: repoRoot}
		c.repoHealth[repoRoot] = h
	}
	if wd := canonicalKey(workdir); wd != "" && !slices.Contains(h.workdirs, wd) {
		h.workdirs = append(h.workdirs, wd)
		slices.Sort(h.workdirs)
	}
	return h
}

func (c *vcsCoordinator) recordFetchAttempt(repoRoot string) {
	now := c.now()
	c.mu.Lock()
	h := c.ensureRepoHealthLocked(repoRoot, repoRoot)
	h.lastFetchAttempt = now
	c.mu.Unlock()
}

func (c *vcsCoordinator) recordFetchFailure(repoRoot string, failureStreak int, err error) {
	errMsg := conciseVCSError(err)
	slog.Warn("vcs remote fetch failed", "repo", repoRoot, "failure_streak", failureStreak, "err", err)

	var notice string
	c.mu.Lock()
	h := c.ensureRepoHealthLocked(repoRoot, repoRoot)
	prevErr := repoSyncError(h)
	h.failureStreak = failureStreak
	h.lastFetchError = errMsg
	if !h.fetchNoticeSent {
		h.fetchNoticeSent = true
		notice = fmt.Sprintf("VCS fetch failed for %s: %s", filepath.Base(repoRoot), errMsg)
	}
	if repoSyncError(h) != prevErr {
		c.emitHealthLocked(h)
	}
	c.mu.Unlock()

	if notice != "" && c.notices != nil {
		c.notices.Broadcast(notice)
	}
}

func (c *vcsCoordinator) recordFetchSuccess(repoRoot string) {
	now := c.now()
	var recovered bool
	c.mu.Lock()
	h := c.ensureRepoHealthLocked(repoRoot, repoRoot)
	prevErr := repoSyncError(h)
	recovered = h.fetchNoticeSent
	h.lastFetchSuccess = now
	h.failureStreak = 0
	h.lastFetchError = ""
	h.fetchNoticeSent = false
	if repoSyncError(h) != prevErr {
		c.emitHealthLocked(h)
	}
	c.mu.Unlock()

	if recovered {
		slog.Info("vcs remote fetch recovered", "repo", repoRoot)
		if c.notices != nil {
			c.notices.Broadcast(fmt.Sprintf("VCS fetch recovered for %s", filepath.Base(repoRoot)))
		}
	}
}

func (c *vcsCoordinator) recordAutoPullSkip(repoRoot, workdir string, err error) {
	reason := conciseVCSError(err)
	slog.Info("vcs auto-pull skipped", "repo", repoRoot, "workdir", workdir, "reason", err)
	now := c.now()
	c.mu.Lock()
	h := c.ensureRepoHealthLocked(repoRoot, workdir)
	h.lastAutoPullAt = now
	h.lastAutoPullSkip = reason
	c.mu.Unlock()
}

func (c *vcsCoordinator) recordAutoPullFailure(repoRoot, workdir, branch string, err error) {
	errMsg := conciseVCSError(err)
	slog.Warn("vcs auto-pull fast-forward failed", "repo", repoRoot, "workdir", workdir, "branch", branch, "err", err)
	now := c.now()
	var notice string
	c.mu.Lock()
	h := c.ensureRepoHealthLocked(repoRoot, workdir)
	prevErr := repoSyncError(h)
	h.lastAutoPullAt = now
	h.lastAutoPullError = errMsg
	h.lastAutoPullSkip = ""
	if !h.autoPullNoticeSent || h.lastAutoPullNoticedErr != errMsg {
		h.autoPullNoticeSent = true
		h.lastAutoPullNoticedErr = errMsg
		notice = fmt.Sprintf("VCS auto-pull failed for %s (%s): %s", filepath.Base(repoRoot), branch, errMsg)
	}
	if repoSyncError(h) != prevErr {
		c.emitHealthLocked(h)
	}
	c.mu.Unlock()

	if notice != "" && c.notices != nil {
		c.notices.Broadcast(notice)
	}
}

func (c *vcsCoordinator) recordAutoPullSuccess(repoRoot, workdir string) {
	now := c.now()
	var recovered bool
	c.mu.Lock()
	h := c.ensureRepoHealthLocked(repoRoot, workdir)
	prevErr := repoSyncError(h)
	recovered = h.autoPullNoticeSent
	h.lastAutoPullAt = now
	h.lastAutoPullError = ""
	h.lastAutoPullSkip = ""
	h.autoPullNoticeSent = false
	h.lastAutoPullNoticedErr = ""
	if repoSyncError(h) != prevErr {
		c.emitHealthLocked(h)
	}
	c.mu.Unlock()

	if recovered {
		slog.Info("vcs auto-pull recovered", "repo", repoRoot, "workdir", workdir)
		if c.notices != nil {
			c.notices.Broadcast(fmt.Sprintf("VCS auto-pull recovered for %s", filepath.Base(repoRoot)))
		}
	}
}

func (c *vcsCoordinator) runRepoFetchLoop(ctx context.Context, repoRoot string, policy vcsFetchPolicy) {
	defer c.wg.Done()
	failureStreak := 0
	idleStreak := 0
	timer := time.NewTimer(policy.fetchInterval)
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
				timer.Reset(policy.nextFetchDelay(failureStreak, idleStreak))
				continue
			}
			c.recordFetchAttempt(repoRoot)
			err := c.fetchRemote(ctx, repoRoot)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				failureStreak++
				idleStreak = 0
				c.recordFetchFailure(repoRoot, failureStreak, err)
			} else {
				failureStreak = 0
				c.recordFetchSuccess(repoRoot)
				if c.isRepoIdle(repoRoot) {
					idleStreak++
				} else {
					idleStreak = 0
				}
			}
			timer.Reset(policy.nextFetchDelay(failureStreak, idleStreak))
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
		if projectOwnsWorkdir(ctx, projects[i], upd.Workdir) {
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
			c.recordAutoPullSkip(repoKey, upd.Workdir, err)
			return
		}
		if err := c.fastForward(ctx, upd.Workdir, st); err != nil {
			c.recordAutoPullFailure(repoKey, upd.Workdir, st.Branch, err)
			return
		}
		c.recordAutoPullSuccess(repoKey, upd.Workdir)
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

func (a *App) vcsHealthSnapshot(interval time.Duration) DoctorVCSStatus {
	if a == nil || a.vcs == nil {
		secs := int(interval.Seconds())
		return DoctorVCSStatus{
			FetchIntervalSeconds: secs,
			Enabled:              secs > 0,
			Repos:                []DoctorVCSRepoHealth{},
		}
	}
	return a.vcs.HealthSnapshot(interval)
}

func (a *App) vcsSyncError(workdir string) string {
	if a == nil || a.vcs == nil {
		return ""
	}
	return a.vcs.SyncErrorForWorkdir(workdir)
}

func (a *App) subscribeVCSHealth() (<-chan vcsHealthEvent, func()) {
	if a == nil || a.vcs == nil {
		ch := make(chan vcsHealthEvent)
		close(ch)
		return ch, func() {}
	}
	return a.vcs.SubscribeHealth()
}
