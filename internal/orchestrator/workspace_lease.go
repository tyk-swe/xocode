package orchestrator

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
)

var errWorkspaceLeaseBusy = errors.New("orchestrator: workspace is busy with a rollback")

type workspaceLeaseEntry struct {
	id        string
	path      string
	exclusive bool
}

type workspaceLeases struct {
	mu        sync.Mutex
	entries   []workspaceLeaseEntry
	waiters   chan struct{}
	onRelease func()
}

func newWorkspaceLeases(onRelease func()) *workspaceLeases {
	return &workspaceLeases{
		waiters:   make(chan struct{}),
		onRelease: onRelease,
	}
}

func (l *workspaceLeases) TryAcquireShared(dir string) (func(), bool) {
	if l == nil {
		return func() {}, true
	}
	canonical := canonicalLeasePath(dir)
	if canonical == "" {
		return func() {}, true
	}
	id := string(domain.NewEffectID())
	if !l.tryAcquire(workspaceLeaseEntry{id: id, path: canonical, exclusive: false}) {
		return nil, false
	}
	return func() { l.Release(id) }, true
}

func (l *workspaceLeases) TryAcquireExclusive(key, dir string) (func(), bool) {
	if l == nil {
		return func() {}, true
	}
	canonical := canonicalLeasePath(dir)
	if canonical == "" {
		return func() {}, true
	}
	if key == "" {
		key = string(domain.NewEffectID())
	}
	if !l.tryAcquire(workspaceLeaseEntry{id: key, path: canonical, exclusive: true}) {
		return nil, false
	}
	return func() { l.Release(key) }, true
}

func (l *workspaceLeases) AcquireShared(ctx context.Context, dir string) (func(), error) {
	if l == nil {
		return func() {}, nil
	}
	canonical := canonicalLeasePath(dir)
	if canonical == "" {
		return func() {}, nil
	}
	id := string(domain.NewEffectID())
	if err := l.acquire(ctx, workspaceLeaseEntry{id: id, path: canonical, exclusive: false}); err != nil {
		return nil, err
	}
	return func() { l.Release(id) }, nil
}

func (l *workspaceLeases) AcquireExclusive(ctx context.Context, key, dir string) (func(), error) {
	if l == nil {
		return func() {}, nil
	}
	canonical := canonicalLeasePath(dir)
	if canonical == "" {
		return func() {}, nil
	}
	if key == "" {
		key = string(domain.NewEffectID())
	}
	if err := l.acquire(ctx, workspaceLeaseEntry{id: key, path: canonical, exclusive: true}); err != nil {
		return nil, err
	}
	return func() { l.Release(key) }, nil
}

func (l *workspaceLeases) Release(key string) {
	if l == nil || key == "" {
		return
	}
	l.mu.Lock()
	removed := false
	kept := l.entries[:0]
	for _, e := range l.entries {
		if e.id == key {
			removed = true
			continue
		}
		kept = append(kept, e)
	}
	l.entries = kept
	cb := l.onRelease
	if removed {
		close(l.waiters)
		l.waiters = make(chan struct{})
	}
	l.mu.Unlock()
	if removed && cb != nil {
		cb()
	}
}

func (l *workspaceLeases) tryAcquire(want workspaceLeaseEntry) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.tryAcquireLocked(want)
}

func (l *workspaceLeases) tryAcquireLocked(want workspaceLeaseEntry) bool {
	for _, e := range l.entries {
		if e.id == want.id {
			return true
		}
	}
	for _, e := range l.entries {
		if !e.exclusive && !want.exclusive {
			continue
		}
		if leasePathsOverlap(e.path, want.path) {
			return false
		}
	}
	l.entries = append(l.entries, want)
	return true
}

func (l *workspaceLeases) acquire(ctx context.Context, want workspaceLeaseEntry) error {
	for {
		l.mu.Lock()
		if l.tryAcquireLocked(want) {
			l.mu.Unlock()
			return nil
		}
		ch := l.waiters
		l.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
	}
}

func canonicalDirPath(dir string) string {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return ""
	}
	if canon, err := checkpoint.CanonicalizePath(trimmed); err == nil {
		return canon
	}
	if abs, err := filepath.Abs(trimmed); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(trimmed)
}

func canonicalLeasePath(dir string) string {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return ""
	}
	if root, err := checkpoint.RepoRoot(context.Background(), trimmed); err == nil && root != "" {
		trimmed = root
	}
	return canonicalDirPath(trimmed)
}

func leasePathsOverlap(a, b string) bool {
	return checkpoint.PathContains(a, b) || checkpoint.PathContains(b, a)
}
