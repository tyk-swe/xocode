package vcs

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/tyk-swe/xocode/internal/checkpoint"
)

const (
	defaultDebounce          = 250 * time.Millisecond
	maxDefaultInspectWorkers = 4
	subscriberBufferSize     = 32
	relevantOps              = fsnotify.Create | fsnotify.Write | fsnotify.Remove | fsnotify.Rename
)

func defaultMaxConcurrentInspects() int {
	return max(1, min(runtime.NumCPU(), maxDefaultInspectWorkers))
}

type Update struct {
	Workdir string
	Status  checkpoint.WorkspaceGitStatus
}

type Option func(*Watcher)

func WithDebounce(d time.Duration) Option {
	return func(w *Watcher) {
		if d > 0 {
			w.debounce = d
		}
	}
}

func WithInspectFunc(fn func(context.Context, string) (checkpoint.WorkspaceGitStatus, error)) Option {
	return func(w *Watcher) {
		if fn != nil {
			w.inspect = fn
		}
	}
}

func WithResolveFunc(fn func(context.Context, string) (checkpoint.RepoMetadataDirs, error)) Option {
	return func(w *Watcher) {
		if fn != nil {
			w.resolve = fn
		}
	}
}

func WithMaxConcurrentInspects(n int) Option {
	return func(w *Watcher) {
		if n > 0 {
			w.maxConcurrentInspects = n
		}
	}
}

type watchedWorkspace struct {
	workdir           string
	repoRoot          string
	gitDir            string
	commonDir         string
	watchedDirs       map[string]struct{}
	timer             *time.Timer
	queued            bool
	inspecting        bool
	dirtyWhileInspect bool
	pendingAfterPause bool
	hasStatus         bool
	lastStatus        checkpoint.WorkspaceGitStatus
}

type Watcher struct {
	debounce              time.Duration
	maxConcurrentInspects int
	inspect               func(context.Context, string) (checkpoint.WorkspaceGitStatus, error)
	resolve               func(context.Context, string) (checkpoint.RepoMetadataDirs, error)

	mu            sync.Mutex
	ctx           context.Context
	cancel        context.CancelFunc
	fsw           *fsnotify.Watcher
	closed        bool
	workspaces    map[string]*watchedWorkspace
	dirWorkspaces map[string]map[string]struct{}
	pausedRepos   map[string]int
	pendingQueue  []string
	queueNotify   chan struct{}
	wg            sync.WaitGroup

	subMu     sync.Mutex
	subClosed bool
	subs      map[chan Update]struct{}
}

func NewWatcher(opts ...Option) *Watcher {
	w := &Watcher{
		debounce:              defaultDebounce,
		maxConcurrentInspects: defaultMaxConcurrentInspects(),
		inspect:               checkpoint.InspectWorkspaceGit,
		resolve:               checkpoint.ResolveRepoMetadataDirs,
		workspaces:            make(map[string]*watchedWorkspace),
		dirWorkspaces:         make(map[string]map[string]struct{}),
		pausedRepos:           make(map[string]int),
		queueNotify:           make(chan struct{}, 1),
		subs:                  make(map[chan Update]struct{}),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(w)
		}
	}
	return w
}

func (w *Watcher) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.fsw != nil {
		return nil
	}
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	runCtx, cancel := context.WithCancel(ctx)
	w.ctx = runCtx
	w.cancel = cancel
	w.fsw = fsw
	for dir := range w.dirWorkspaces {
		_ = fsw.Add(dir)
	}
	w.wg.Add(1)
	go w.loop(runCtx, fsw)
	for range w.maxConcurrentInspects {
		w.wg.Add(1)
		go w.workerLoop(runCtx)
	}
	return nil
}

func (w *Watcher) Close() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	cancel := w.cancel
	w.cancel = nil
	fsw := w.fsw
	w.fsw = nil
	for _, ws := range w.workspaces {
		if ws.timer != nil {
			ws.timer.Stop()
			ws.timer = nil
		}
	}
	w.pendingQueue = nil
	clear(w.workspaces)
	clear(w.dirWorkspaces)
	w.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if fsw != nil {
		_ = fsw.Close()
	}
	w.wg.Wait()

	w.subMu.Lock()
	w.subClosed = true
	for ch := range w.subs {
		delete(w.subs, ch)
		close(ch)
	}
	w.subMu.Unlock()
}

func (w *Watcher) Subscribe() (<-chan Update, func()) {
	ch := make(chan Update, subscriberBufferSize)
	w.subMu.Lock()
	if w.subClosed {
		w.subMu.Unlock()
		close(ch)
		return ch, func() {}
	}
	w.subs[ch] = struct{}{}
	w.subMu.Unlock()

	var once sync.Once
	return ch, func() {
		once.Do(func() {
			w.subMu.Lock()
			if _, ok := w.subs[ch]; ok {
				delete(w.subs, ch)
				close(ch)
			}
			w.subMu.Unlock()
		})
	}
}

func (w *Watcher) broadcast(upd Update) {
	w.subMu.Lock()
	defer w.subMu.Unlock()
	if w.subClosed {
		return
	}
	for ch := range w.subs {
		select {
		case ch <- upd:
		default:
		}
	}
}

func (w *Watcher) Watch(ctx context.Context, workdir string) error {
	trimmed := strings.TrimSpace(workdir)
	if trimmed == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	canonical, err := checkpoint.CanonicalizePath(trimmed)
	if err != nil {
		return nil
	}

	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	if _, exists := w.workspaces[canonical]; exists {
		w.mu.Unlock()
		return nil
	}
	w.mu.Unlock()

	meta, err := w.resolve(ctx, canonical)
	if err != nil {
		if errors.Is(err, checkpoint.ErrNotGitRepo) || errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}

	watchDirs := collectGitMetadataDirs(meta.GitDir, meta.CommonDir)

	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	if _, exists := w.workspaces[canonical]; exists {
		return nil
	}
	ws := &watchedWorkspace{
		workdir:     canonical,
		repoRoot:    meta.RepoRoot,
		gitDir:      meta.GitDir,
		commonDir:   meta.CommonDir,
		watchedDirs: make(map[string]struct{}, len(watchDirs)),
	}
	w.workspaces[canonical] = ws
	for _, dir := range watchDirs {
		w.addDirLocked(canonical, ws, dir)
	}
	return nil
}

func (w *Watcher) Unwatch(workdir string) {
	trimmed := strings.TrimSpace(workdir)
	if trimmed == "" {
		return
	}
	canonical, err := checkpoint.CanonicalizePath(trimmed)
	if err != nil {
		canonical = filepath.Clean(trimmed)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.removeWorkspaceLocked(canonical)
}

func (w *Watcher) SyncWorkspaces(ctx context.Context, workdirs []string) {
	desired := make(map[string]struct{}, len(workdirs))
	for _, dir := range workdirs {
		trimmed := strings.TrimSpace(dir)
		if trimmed == "" {
			continue
		}
		canonical, err := checkpoint.CanonicalizePath(trimmed)
		if err != nil {
			continue
		}
		desired[canonical] = struct{}{}
	}

	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	var toRemove []string
	for key := range w.workspaces {
		if _, keep := desired[key]; !keep {
			toRemove = append(toRemove, key)
		}
	}
	for _, key := range toRemove {
		w.removeWorkspaceLocked(key)
	}
	var toAdd []string
	for key := range desired {
		if _, exists := w.workspaces[key]; !exists {
			toAdd = append(toAdd, key)
		}
	}
	w.mu.Unlock()

	for _, dir := range toAdd {
		if ctx != nil && ctx.Err() != nil {
			return
		}
		_ = w.Watch(ctx, dir)
	}
}

func (w *Watcher) Pause(repoRoot string) func() {
	trimmed := strings.TrimSpace(repoRoot)
	if trimmed == "" {
		return func() {}
	}
	key, err := checkpoint.CanonicalizePath(trimmed)
	if err != nil {
		key = filepath.Clean(trimmed)
	}

	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return func() {}
	}
	w.pausedRepos[key]++
	w.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			w.mu.Lock()
			defer w.mu.Unlock()
			if w.closed {
				return
			}
			w.pausedRepos[key]--
			if w.pausedRepos[key] > 0 {
				return
			}
			delete(w.pausedRepos, key)
			for wsKey, ws := range w.workspaces {
				if ws.repoRoot == key && ws.pendingAfterPause {
					ws.pendingAfterPause = false
					w.scheduleWorkspaceLocked(wsKey)
				}
			}
		})
	}
}

func (w *Watcher) WatchedWorkspaces() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]string, 0, len(w.workspaces))
	for key := range w.workspaces {
		out = append(out, key)
	}
	slices.Sort(out)
	return out
}

func (w *Watcher) WatchedDirCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.dirWorkspaces)
}

func (w *Watcher) addDirLocked(wsKey string, ws *watchedWorkspace, dir string) {
	cleanDir := filepath.Clean(dir)
	if _, already := ws.watchedDirs[cleanDir]; already {
		return
	}
	set, exists := w.dirWorkspaces[cleanDir]
	if !exists {
		if w.fsw != nil {
			if err := w.fsw.Add(cleanDir); err != nil {
				return
			}
		}
		set = make(map[string]struct{})
		w.dirWorkspaces[cleanDir] = set
	}
	set[wsKey] = struct{}{}
	ws.watchedDirs[cleanDir] = struct{}{}
}

func (w *Watcher) removeWorkspaceLocked(key string) {
	ws, ok := w.workspaces[key]
	if !ok {
		return
	}
	if ws.timer != nil {
		ws.timer.Stop()
		ws.timer = nil
	}
	for dir := range ws.watchedDirs {
		set := w.dirWorkspaces[dir]
		delete(set, key)
		if len(set) == 0 {
			delete(w.dirWorkspaces, dir)
			if w.fsw != nil {
				_ = w.fsw.Remove(dir)
			}
		}
	}
	delete(w.workspaces, key)
}

func (w *Watcher) loop(ctx context.Context, fsw *fsnotify.Watcher) {
	defer w.wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-fsw.Events:
			if !ok {
				return
			}
			w.handleFSEvent(ev)
		case _, ok := <-fsw.Errors:
			if !ok {
				return
			}
		}
	}
}

func (w *Watcher) handleFSEvent(ev fsnotify.Event) {
	if ev.Op&relevantOps == 0 || ev.Name == "" {
		return
	}
	evPath := filepath.Clean(ev.Name)
	parent := filepath.Dir(evPath)
	base := filepath.Base(evPath)

	var newlyCreatedDirs []string
	if ev.Op&fsnotify.Create != 0 {
		if info, err := os.Stat(evPath); err == nil && info.IsDir() {
			newlyCreatedDirs = walkExistingDirs(evPath)
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}

	affected := make(map[string]struct{})
	for wsKey := range w.dirWorkspaces[parent] {
		affected[wsKey] = struct{}{}
	}
	for wsKey := range w.dirWorkspaces[evPath] {
		affected[wsKey] = struct{}{}
	}

	for wsKey := range affected {
		ws := w.workspaces[wsKey]
		if ws == nil {
			continue
		}
		if parent == ws.gitDir || parent == ws.commonDir {
			if base == "reftable" {
				for _, d := range newlyCreatedDirs {
					w.addDirLocked(wsKey, ws, d)
				}
				w.scheduleWorkspaceLocked(wsKey)
				continue
			}
			if base == "refs" {
				for _, d := range newlyCreatedDirs {
					w.addDirLocked(wsKey, ws, d)
				}
				continue
			}
			if parent == ws.gitDir && isPerWorktreeGitRootFile(base) {
				w.scheduleWorkspaceLocked(wsKey)
				continue
			}
			if isSharedGitRootFile(base) {
				w.scheduleWorkspaceLocked(wsKey)
			}
			continue
		}

		gitRefs := filepath.Join(ws.gitDir, "refs")
		commonRefs := filepath.Join(ws.commonDir, "refs")
		if parent == gitRefs || (ws.commonDir != "" && parent == commonRefs) {
			if base == "heads" || base == "remotes" {
				for _, d := range newlyCreatedDirs {
					w.addDirLocked(wsKey, ws, d)
				}
				w.scheduleWorkspaceLocked(wsKey)
			}
			continue
		}

		gitHeads := filepath.Join(ws.gitDir, "refs", "heads")
		commonHeads := filepath.Join(ws.commonDir, "refs", "heads")
		gitRemotes := filepath.Join(gitRefs, "remotes")
		commonRemotes := filepath.Join(commonRefs, "remotes")
		inGitHeads := isSameOrSubdir(parent, gitHeads)
		inCommonHeads := ws.commonDir != "" && isSameOrSubdir(parent, commonHeads)
		inGitRemotes := isSameOrSubdir(parent, gitRemotes)
		inCommonRemotes := ws.commonDir != "" && isSameOrSubdir(parent, commonRemotes)
		if inGitHeads || inCommonHeads || inGitRemotes || inCommonRemotes {
			for _, d := range newlyCreatedDirs {
				w.addDirLocked(wsKey, ws, d)
			}
			isDirCreate := len(newlyCreatedDirs) > 0
			if inGitHeads {
				if shouldScheduleForBranchRef(ws, gitHeads, evPath, isDirCreate) {
					w.scheduleWorkspaceLocked(wsKey)
				}
				continue
			}
			if inCommonHeads {
				if shouldScheduleForBranchRef(ws, commonHeads, evPath, isDirCreate) {
					w.scheduleWorkspaceLocked(wsKey)
				}
				continue
			}
			if inGitRemotes {
				if shouldScheduleForRemoteRef(ws, gitRemotes, evPath, isDirCreate) {
					w.scheduleWorkspaceLocked(wsKey)
				}
				continue
			}
			if shouldScheduleForRemoteRef(ws, commonRemotes, evPath, isDirCreate) {
				w.scheduleWorkspaceLocked(wsKey)
			}
			continue
		}

		gitReftable := filepath.Join(ws.gitDir, "reftable")
		commonReftable := filepath.Join(ws.commonDir, "reftable")
		if isSameOrSubdir(parent, gitReftable) || (ws.commonDir != "" && isSameOrSubdir(parent, commonReftable)) {
			for _, d := range newlyCreatedDirs {
				w.addDirLocked(wsKey, ws, d)
			}
			w.scheduleWorkspaceLocked(wsKey)
		}
	}
}

func (w *Watcher) scheduleWorkspaceLocked(key string) {
	if w.closed || w.ctx == nil {
		return
	}
	ws := w.workspaces[key]
	if ws == nil {
		return
	}
	if ws.inspecting {
		ws.dirtyWhileInspect = true
		return
	}
	if ws.queued {
		return
	}
	if ws.timer != nil {
		ws.timer.Reset(w.debounce)
		return
	}
	runCtx := w.ctx
	ws.timer = time.AfterFunc(w.debounce, func() {
		w.onDebounce(runCtx, key)
	})
}

func (w *Watcher) onDebounce(runCtx context.Context, key string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || runCtx.Err() != nil {
		return
	}
	ws := w.workspaces[key]
	if ws == nil {
		return
	}
	ws.timer = nil
	if w.pausedRepos[ws.repoRoot] > 0 {
		ws.pendingAfterPause = true
		return
	}
	if ws.inspecting {
		ws.dirtyWhileInspect = true
		return
	}
	if ws.queued {
		return
	}
	ws.queued = true
	w.pendingQueue = append(w.pendingQueue, key)
	w.signalQueueLocked()
}

func (w *Watcher) signalQueueLocked() {
	select {
	case w.queueNotify <- struct{}{}:
	default:
	}
}

func (w *Watcher) workerLoop(runCtx context.Context) {
	defer w.wg.Done()
	for {
		key, workdir, ok := w.dequeueInspect(runCtx)
		if !ok {
			return
		}
		w.runInspect(runCtx, key, workdir)
	}
}

func (w *Watcher) dequeueInspect(runCtx context.Context) (string, string, bool) {
	for {
		w.mu.Lock()
		if w.closed || runCtx.Err() != nil {
			w.mu.Unlock()
			return "", "", false
		}
		for len(w.pendingQueue) > 0 {
			key := w.pendingQueue[0]
			w.pendingQueue[0] = ""
			w.pendingQueue = w.pendingQueue[1:]
			if len(w.pendingQueue) == 0 {
				w.pendingQueue = nil
			}
			ws := w.workspaces[key]
			if ws == nil {
				continue
			}
			ws.queued = false
			if w.pausedRepos[ws.repoRoot] > 0 {
				ws.pendingAfterPause = true
				continue
			}
			if ws.inspecting {
				ws.dirtyWhileInspect = true
				continue
			}
			ws.inspecting = true
			workdir := ws.workdir
			if len(w.pendingQueue) > 0 {
				w.signalQueueLocked()
			}
			w.mu.Unlock()
			return key, workdir, true
		}
		w.mu.Unlock()

		select {
		case <-runCtx.Done():
			return "", "", false
		case <-w.queueNotify:
		}
	}
}

func (w *Watcher) runInspect(runCtx context.Context, key, workdir string) {
	status, err := w.inspect(runCtx, workdir)

	w.mu.Lock()
	ws := w.workspaces[key]
	if ws == nil || w.closed || runCtx.Err() != nil {
		w.mu.Unlock()
		return
	}
	ws.inspecting = false
	emit := false
	if err == nil && (!ws.hasStatus || status != ws.lastStatus) {
		ws.hasStatus = true
		ws.lastStatus = status
		emit = true
	}
	if ws.dirtyWhileInspect {
		ws.dirtyWhileInspect = false
		w.scheduleWorkspaceLocked(key)
	}
	w.mu.Unlock()

	if emit {
		w.broadcast(Update{Workdir: workdir, Status: status})
	}
}

func isPerWorktreeGitRootFile(name string) bool {
	switch name {
	case "HEAD", "HEAD.lock", "index", "index.lock":
		return true
	default:
		return false
	}
}

func isSharedGitRootFile(name string) bool {
	switch name {
	case "packed-refs", "packed-refs.lock", "reftable":
		return true
	default:
		return false
	}
}

func shouldScheduleForBranchRef(ws *watchedWorkspace, headsRoot, evPath string, isDirCreate bool) bool {
	if !ws.hasStatus {
		return true
	}
	rel, err := filepath.Rel(headsRoot, evPath)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return true
	}
	refName := strings.TrimSuffix(filepath.ToSlash(rel), ".lock")
	if refName == "" {
		return true
	}
	if ws.lastStatus.Branch == refName || ws.lastStatus.BaseBranch == refName {
		return true
	}
	if isDirCreate {
		prefix := refName + "/"
		return strings.HasPrefix(ws.lastStatus.Branch, prefix) || strings.HasPrefix(ws.lastStatus.BaseBranch, prefix)
	}
	return false
}

func remoteQualifiedBaseBranch(baseBranch string) string {
	if baseBranch == "" || strings.Contains(baseBranch, "/") {
		return baseBranch
	}
	return "origin/" + baseBranch
}

func shouldScheduleForRemoteRef(ws *watchedWorkspace, remotesRoot, evPath string, isDirCreate bool) bool {
	if !ws.hasStatus {
		return true
	}
	rel, err := filepath.Rel(remotesRoot, evPath)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return true
	}
	refName := strings.TrimSuffix(filepath.ToSlash(rel), ".lock")
	if refName == "" || strings.HasSuffix(refName, "/HEAD") {
		return true
	}
	upstream := ws.lastStatus.Upstream
	remoteBase := remoteQualifiedBaseBranch(ws.lastStatus.BaseBranch)
	if upstream == "" && remoteBase == "" {
		return true
	}
	if refName == upstream || (remoteBase != "" && refName == remoteBase) {
		return true
	}
	if isDirCreate {
		prefix := refName + "/"
		return strings.HasPrefix(upstream, prefix) || (remoteBase != "" && strings.HasPrefix(remoteBase, prefix))
	}
	return false
}

func collectGitMetadataDirs(gitDir, commonDir string) []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(dir string) {
		clean := filepath.Clean(dir)
		if clean == "" {
			return
		}
		if _, ok := seen[clean]; ok {
			return
		}
		info, err := os.Stat(clean)
		if err != nil || !info.IsDir() {
			return
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	addRoot := func(root string) {
		if root == "" {
			return
		}
		add(root)
		add(filepath.Join(root, "refs"))
		for _, d := range walkExistingDirs(filepath.Join(root, "refs", "heads")) {
			add(d)
		}
		for _, d := range walkExistingDirs(filepath.Join(root, "refs", "remotes")) {
			add(d)
		}
		for _, d := range walkExistingDirs(filepath.Join(root, "reftable")) {
			add(d)
		}
	}
	addRoot(gitDir)
	if commonDir != "" && commonDir != gitDir {
		addRoot(commonDir)
	}
	return out
}

func walkExistingDirs(root string) []string {
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return nil
	}
	var dirs []string
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			dirs = append(dirs, filepath.Clean(path))
		}
		return nil
	})
	return dirs
}

func isSameOrSubdir(path, root string) bool {
	if root == "" {
		return false
	}
	cleanPath := filepath.Clean(path)
	cleanRoot := filepath.Clean(root)
	if cleanPath == cleanRoot {
		return true
	}
	return strings.HasPrefix(cleanPath, cleanRoot+string(filepath.Separator))
}
