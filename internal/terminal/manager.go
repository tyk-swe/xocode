package terminal

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/tyk-swe/xocode/internal/domain"
)

const (
	defaultPersistDelay = 250 * time.Millisecond
	defaultStopGrace    = 2 * time.Second
	eventSubBuffer      = 128
)

type Option func(*managerConfig)

type managerConfig struct {
	spawner      Spawner
	maxLines     int
	maxBytes     int
	persistDelay time.Duration
	stopGrace    time.Duration
	now          func() time.Time
}

func WithSpawner(spawner Spawner) Option {
	return func(c *managerConfig) {
		if spawner != nil {
			c.spawner = spawner
		}
	}
}

func WithScrollbackLimits(maxLines, maxBytes int) Option {
	return func(c *managerConfig) {
		if maxLines > 0 {
			c.maxLines = maxLines
		}
		if maxBytes > 0 {
			c.maxBytes = maxBytes
		}
	}
}

func WithPersistDelay(d time.Duration) Option {
	return func(c *managerConfig) {
		if d > 0 {
			c.persistDelay = d
		}
	}
}

func WithStopGrace(d time.Duration) Option {
	return func(c *managerConfig) {
		if d > 0 {
			c.stopGrace = d
		}
	}
}

type sessionKey struct {
	threadID domain.ThreadID
	id       domain.TerminalID
}

type managedSession struct {
	mu         sync.Mutex
	meta       domain.TerminalSession
	scrollback *Scrollback
	proc       Process
	readDone   chan struct{}
}

func (s *managedSession) snapshotLocked() domain.TerminalSnapshot {
	meta := s.meta
	meta.LineCount = s.scrollback.LineCount()
	meta.Truncated = s.scrollback.Truncated()
	return domain.TerminalSnapshot{
		Session: meta,
		Lines:   s.scrollback.Lines(),
	}
}

func (s *managedSession) metaLocked() domain.TerminalSession {
	meta := s.meta
	meta.LineCount = s.scrollback.LineCount()
	meta.Truncated = s.scrollback.Truncated()
	return meta
}

type Manager struct {
	spawner      Spawner
	store        *diskStore
	maxLines     int
	maxBytes     int
	persistDelay time.Duration
	stopGrace    time.Duration
	now          func() time.Time

	mu       sync.RWMutex
	sessions map[sessionKey]*managedSession
	nextSeq  map[domain.ThreadID]int
	closed   bool

	dirtyMu     sync.Mutex
	dirty       map[sessionKey]struct{}
	persistWake chan struct{}
	persistDone chan struct{}
	stopCh      chan struct{}

	subsMu sync.Mutex
	subs   map[uint64]chan domain.TerminalEvent
	subSeq uint64

	closeOnce sync.Once
}

func NewManager(storageDir string, opts ...Option) *Manager {
	cfg := managerConfig{
		spawner:      DefaultSpawner(),
		maxLines:     DefaultMaxLines,
		maxBytes:     DefaultMaxBytes,
		persistDelay: defaultPersistDelay,
		stopGrace:    defaultStopGrace,
		now:          time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	m := &Manager{
		spawner:      cfg.spawner,
		store:        newDiskStore(storageDir, cfg.maxLines, cfg.maxBytes),
		maxLines:     cfg.maxLines,
		maxBytes:     cfg.maxBytes,
		persistDelay: cfg.persistDelay,
		stopGrace:    cfg.stopGrace,
		now:          cfg.now,
		sessions:     make(map[sessionKey]*managedSession),
		nextSeq:      make(map[domain.ThreadID]int),
		dirty:        make(map[sessionKey]struct{}),
		persistWake:  make(chan struct{}, 1),
		persistDone:  make(chan struct{}),
		stopCh:       make(chan struct{}),
		subs:         make(map[uint64]chan domain.TerminalEvent),
	}

	m.loadPersisted()
	go m.persistWorker()
	return m
}

func (m *Manager) loadPersisted() {
	if m.store == nil {
		return
	}
	loaded, err := m.store.LoadAll()
	if err != nil {
		return
	}
	now := m.now().UTC()
	for _, item := range loaded {
		sb := NewScrollback(m.maxLines, m.maxBytes)
		sb.Append(item.log)
		meta := item.meta
		meta.Status = domain.TerminalStatusExited
		meta.PID = 0
		if meta.ExitedAt == nil {
			exited := meta.UpdatedAt
			if exited.IsZero() {
				exited = now
			}
			meta.ExitedAt = &exited
		}
		meta.LineCount = sb.LineCount()
		meta.Truncated = sb.Truncated()
		key := sessionKey{threadID: meta.ThreadID, id: meta.ID}
		m.sessions[key] = &managedSession{
			meta:       meta,
			scrollback: sb,
		}
		m.nextSeq[meta.ThreadID]++
	}
}

func (m *Manager) List(threadID domain.ThreadID) []domain.TerminalSession {
	m.mu.RLock()
	var list []*managedSession
	for k, s := range m.sessions {
		if k.threadID == threadID {
			list = append(list, s)
		}
	}
	m.mu.RUnlock()

	out := make([]domain.TerminalSession, 0, len(list))
	for _, s := range list {
		s.mu.Lock()
		out = append(out, s.metaLocked())
		s.mu.Unlock()
	}
	slices.SortFunc(out, func(a, b domain.TerminalSession) int {
		if a.Status != b.Status {
			if a.Status == domain.TerminalStatusRunning {
				return -1
			}
			return 1
		}
		if c := b.UpdatedAt.Compare(a.UpdatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return out
}

func (m *Manager) OpenOrAttach(ctx context.Context, in domain.TerminalOpenInput) (domain.TerminalSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return domain.TerminalSnapshot{}, err
	}
	if in.ThreadID == "" {
		return domain.TerminalSnapshot{}, fmt.Errorf("thread id is required")
	}

	cols := in.Cols
	if cols <= 0 {
		cols = DefaultCols
	}
	rows := in.Rows
	if rows <= 0 {
		rows = DefaultRows
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return domain.TerminalSnapshot{}, ErrManagerClosed
	}

	if in.TerminalID != "" {
		sess, ok := m.sessions[sessionKey{threadID: in.ThreadID, id: in.TerminalID}]
		m.mu.Unlock()
		if !ok {
			return domain.TerminalSnapshot{}, ErrSessionNotFound
		}
		return m.attachSession(sess, cols, rows), nil
	}

	if !in.CreateNew {
		if sess := m.findRunningLocked(in.ThreadID); sess != nil {
			m.mu.Unlock()
			return m.attachSession(sess, cols, rows), nil
		}
	}

	m.nextSeq[in.ThreadID]++
	seq := m.nextSeq[in.ThreadID]
	m.mu.Unlock()

	label := strings.TrimSpace(in.Label)
	if label == "" {
		label = fmt.Sprintf("Terminal #%d", seq)
	}
	shell := ResolveShell(in.Shell, nil)
	env := make(map[string]string, len(in.Env)+2)
	maps.Copy(env, in.Env)
	if in.Workdir != "" {
		env["XOCODE_WORKSPACE"] = in.Workdir
	}
	env["XOCODE_THREAD_ID"] = string(in.ThreadID)

	proc, err := m.spawner.Spawn(SpawnOptions{
		Shell:   shell,
		Workdir: in.Workdir,
		Env:     env,
		Cols:    cols,
		Rows:    rows,
	})
	if err != nil {
		return domain.TerminalSnapshot{}, err
	}

	now := m.now().UTC()
	id := domain.TerminalID("term_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12])
	sess := &managedSession{
		meta: domain.TerminalSession{
			ID:        id,
			ThreadID:  in.ThreadID,
			Label:     label,
			Workdir:   in.Workdir,
			Shell:     shell,
			PID:       proc.PID(),
			Status:    domain.TerminalStatusRunning,
			Cols:      cols,
			Rows:      rows,
			CreatedAt: now,
			UpdatedAt: now,
		},
		scrollback: NewScrollback(m.maxLines, m.maxBytes),
		proc:       proc,
		readDone:   make(chan struct{}),
	}

	key := sessionKey{threadID: in.ThreadID, id: id}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = proc.Stop(m.stopGrace)
		return domain.TerminalSnapshot{}, ErrManagerClosed
	}
	m.sessions[key] = sess
	m.mu.Unlock()

	m.markDirty(key)
	sess.mu.Lock()
	snap := sess.snapshotLocked()
	sess.mu.Unlock()

	m.publish(domain.TerminalEvent{
		ThreadID:   in.ThreadID,
		TerminalID: id,
		Session:    snap.Session,
	})

	go m.readLoop(key, sess, proc)
	return snap, nil
}

func (m *Manager) findRunningLocked(threadID domain.ThreadID) *managedSession {
	var best *managedSession
	var bestUpdated time.Time
	for k, s := range m.sessions {
		if k.threadID != threadID {
			continue
		}
		s.mu.Lock()
		running := s.meta.Status == domain.TerminalStatusRunning
		updated := s.meta.UpdatedAt
		s.mu.Unlock()
		if !running {
			continue
		}
		if best == nil || updated.After(bestUpdated) {
			best = s
			bestUpdated = updated
		}
	}
	return best
}

func (m *Manager) attachSession(sess *managedSession, cols, rows int) domain.TerminalSnapshot {
	sess.mu.Lock()
	proc := sess.proc
	running := sess.meta.Status == domain.TerminalStatusRunning && proc != nil
	if running && cols > 0 && rows > 0 && (sess.meta.Cols != cols || sess.meta.Rows != rows) {
		sess.meta.Cols = cols
		sess.meta.Rows = rows
	}
	snap := sess.snapshotLocked()
	sess.mu.Unlock()

	if running && cols > 0 && rows > 0 {
		_ = proc.Resize(cols, rows)
	}
	return snap
}

func (m *Manager) Write(in domain.TerminalWriteInput) error {
	if in.Data == "" {
		return nil
	}
	sess, ok := m.getSession(in.ThreadID, in.TerminalID)
	if !ok {
		return ErrSessionNotFound
	}
	sess.mu.Lock()
	proc := sess.proc
	status := sess.meta.Status
	sess.mu.Unlock()
	if status != domain.TerminalStatusRunning || proc == nil {
		return ErrSessionExited
	}
	_, err := proc.Write([]byte(in.Data))
	return err
}

func (m *Manager) Resize(in domain.TerminalResizeInput) error {
	if in.Cols <= 0 || in.Rows <= 0 {
		return nil
	}
	sess, ok := m.getSession(in.ThreadID, in.TerminalID)
	if !ok {
		return ErrSessionNotFound
	}
	sess.mu.Lock()
	proc := sess.proc
	status := sess.meta.Status
	if status == domain.TerminalStatusRunning {
		sess.meta.Cols = in.Cols
		sess.meta.Rows = in.Rows
	}
	sess.mu.Unlock()
	if status != domain.TerminalStatusRunning || proc == nil {
		return nil
	}
	return proc.Resize(in.Cols, in.Rows)
}

func (m *Manager) CloseSession(threadID domain.ThreadID, id domain.TerminalID) error {
	key := sessionKey{threadID: threadID, id: id}
	m.mu.Lock()
	sess, ok := m.sessions[key]
	if ok {
		delete(m.sessions, key)
	}
	m.mu.Unlock()
	if !ok {
		return ErrSessionNotFound
	}
	m.unmarkDirty(key)

	sess.mu.Lock()
	proc := sess.proc
	readDone := sess.readDone
	meta := sess.metaLocked()
	sess.mu.Unlock()

	var stopErr error
	if proc != nil {
		stopErr = proc.Stop(m.stopGrace)
		if readDone != nil {
			<-readDone
		}
	}
	removeErr := m.store.RemoveSession(threadID, id)

	meta.Status = domain.TerminalStatusExited
	m.publish(domain.TerminalEvent{
		ThreadID:   threadID,
		TerminalID: id,
		Session:    meta,
		Removed:    true,
	})
	if stopErr != nil {
		return stopErr
	}
	return removeErr
}

func (m *Manager) CloseThread(threadID domain.ThreadID) error {
	if threadID == "" {
		return nil
	}
	m.mu.Lock()
	var removed []*managedSession
	var keys []sessionKey
	for k, s := range m.sessions {
		if k.threadID == threadID {
			removed = append(removed, s)
			keys = append(keys, k)
			delete(m.sessions, k)
		}
	}
	delete(m.nextSeq, threadID)
	m.mu.Unlock()

	for _, k := range keys {
		m.unmarkDirty(k)
	}

	var firstErr error
	for _, sess := range removed {
		sess.mu.Lock()
		proc := sess.proc
		readDone := sess.readDone
		sess.mu.Unlock()
		if proc != nil {
			if err := proc.Stop(m.stopGrace); err != nil && firstErr == nil {
				firstErr = err
			}
			if readDone != nil {
				<-readDone
			}
		}
	}
	if err := m.store.RemoveThread(threadID); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

func (m *Manager) Flush() {
	m.dirtyMu.Lock()
	keys := make([]sessionKey, 0, len(m.dirty))
	for k := range m.dirty {
		keys = append(keys, k)
	}
	clear(m.dirty)
	m.dirtyMu.Unlock()

	for _, key := range keys {
		m.persistSession(key)
	}
}

func (m *Manager) Close() error {
	var closeErr error
	m.closeOnce.Do(func() {
		m.mu.Lock()
		m.closed = true
		sessions := make([]*managedSession, 0, len(m.sessions))
		keys := make([]sessionKey, 0, len(m.sessions))
		for k, s := range m.sessions {
			sessions = append(sessions, s)
			keys = append(keys, k)
		}
		m.mu.Unlock()

		for _, sess := range sessions {
			sess.mu.Lock()
			proc := sess.proc
			readDone := sess.readDone
			sess.mu.Unlock()
			if proc != nil {
				if err := proc.Stop(m.stopGrace); err != nil && closeErr == nil {
					closeErr = err
				}
				if readDone != nil {
					<-readDone
				}
			}
		}

		close(m.stopCh)
		<-m.persistDone

		for _, key := range keys {
			m.persistSession(key)
		}

		m.subsMu.Lock()
		for id, ch := range m.subs {
			close(ch)
			delete(m.subs, id)
		}
		m.subsMu.Unlock()
	})
	return closeErr
}

func (m *Manager) Subscribe() (<-chan domain.TerminalEvent, func()) {
	ch := make(chan domain.TerminalEvent, eventSubBuffer)
	m.subsMu.Lock()
	m.mu.RLock()
	closed := m.closed
	m.mu.RUnlock()
	if closed {
		m.subsMu.Unlock()
		close(ch)
		return ch, func() {}
	}
	m.subSeq++
	id := m.subSeq
	m.subs[id] = ch
	m.subsMu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			m.subsMu.Lock()
			if existing, ok := m.subs[id]; ok {
				delete(m.subs, id)
				close(existing)
			}
			m.subsMu.Unlock()
		})
	}
	return ch, unsub
}

func (m *Manager) publish(ev domain.TerminalEvent) {
	m.subsMu.Lock()
	defer m.subsMu.Unlock()
	for _, ch := range m.subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (m *Manager) getSession(threadID domain.ThreadID, id domain.TerminalID) (*managedSession, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	sess, ok := m.sessions[sessionKey{threadID: threadID, id: id}]
	return sess, ok
}

func (m *Manager) readLoop(key sessionKey, sess *managedSession, proc Process) {
	defer close(sess.readDone)
	buf := make([]byte, 4096)
	for {
		n, err := proc.Read(buf)
		if n > 0 {
			chunk := string(buf[:n])
			now := m.now().UTC()
			sess.mu.Lock()
			sess.scrollback.Append(chunk)
			sess.meta.UpdatedAt = now
			meta := sess.metaLocked()
			sess.mu.Unlock()

			m.markDirty(key)
			m.publish(domain.TerminalEvent{
				ThreadID:   key.threadID,
				TerminalID: key.id,
				Session:    meta,
				Output:     chunk,
			})
		}
		if err != nil {
			break
		}
	}

	exitCode, _ := proc.Wait()
	_ = proc.Close()

	now := m.now().UTC()
	sess.mu.Lock()
	sess.meta.Status = domain.TerminalStatusExited
	sess.meta.ExitCode = exitCode
	sess.meta.UpdatedAt = now
	sess.meta.ExitedAt = &now
	sess.proc = nil
	meta := sess.metaLocked()
	sess.mu.Unlock()

	m.persistSession(key)
	m.publish(domain.TerminalEvent{
		ThreadID:   key.threadID,
		TerminalID: key.id,
		Session:    meta,
	})
}

func (m *Manager) markDirty(key sessionKey) {
	if m.store == nil {
		return
	}
	m.dirtyMu.Lock()
	m.dirty[key] = struct{}{}
	m.dirtyMu.Unlock()
	select {
	case m.persistWake <- struct{}{}:
	default:
	}
}

func (m *Manager) unmarkDirty(key sessionKey) {
	m.dirtyMu.Lock()
	delete(m.dirty, key)
	m.dirtyMu.Unlock()
}

func (m *Manager) persistWorker() {
	defer close(m.persistDone)
	var timer *time.Timer
	var timerCh <-chan time.Time
	for {
		select {
		case <-m.stopCh:
			if timer != nil {
				timer.Stop()
			}
			return
		case <-m.persistWake:
			if timer == nil {
				timer = time.NewTimer(m.persistDelay)
				timerCh = timer.C
			}
		case <-timerCh:
			timer = nil
			timerCh = nil
			m.Flush()
		}
	}
}

func (m *Manager) persistSession(key sessionKey) {
	if m.store == nil {
		return
	}
	sess, ok := m.getSession(key.threadID, key.id)
	if !ok {
		return
	}
	sess.mu.Lock()
	meta := sess.metaLocked()
	raw := sess.scrollback.RawText()
	sess.mu.Unlock()
	_ = m.store.Save(meta, raw)
}
