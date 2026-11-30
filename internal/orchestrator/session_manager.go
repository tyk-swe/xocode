package orchestrator

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	maxIngestAttempts = 3
	ingestRetryDelay  = 50 * time.Millisecond
)

type managedSession struct {
	handle     provider.SessionHandle
	instanceID domain.ProviderInstanceID
	policy     provider.RuntimePolicy
	refThreads map[domain.ThreadID]struct{}
	tools      map[domain.ThreadID]provider.ToolServer
	closed     bool
}

// SessionManager tracks live provider.SessionHandles, pumps normalized ProviderEvents back
// into the Engine, and guarantees clean teardown on detach or engine shutdown.
type SessionManager struct {
	engine *Engine

	mu        sync.RWMutex
	closed    bool
	bySession map[domain.ProviderSessionID]*managedSession
	byThread  map[domain.ThreadID]*managedSession

	pumpWG sync.WaitGroup
}

func newSessionManager(engine *Engine) *SessionManager {
	return &SessionManager{
		engine:    engine,
		bySession: make(map[domain.ProviderSessionID]*managedSession),
		byThread:  make(map[domain.ThreadID]*managedSession),
	}
}

// GetByThread returns the active live SessionHandle bound to threadID, if any.
func (m *SessionManager) GetByThread(threadID domain.ThreadID) (provider.SessionHandle, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ms, ok := m.byThread[threadID]
	if !ok || ms == nil || ms.closed {
		return nil, false
	}
	return ms.handle, true
}

// GetBySession returns the active live SessionHandle for sessionID, if any.
func (m *SessionManager) GetBySession(sessionID domain.ProviderSessionID) (provider.SessionHandle, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ms, ok := m.bySession[sessionID]
	if !ok || ms == nil || ms.closed {
		return nil, false
	}
	return ms.handle, true
}

func (ms *managedSession) serves(adapter provider.ProviderAdapter, policy provider.RuntimePolicy) bool {
	if ms.closed || ms.instanceID != adapter.InstanceID() || ms.policy.Cwd != policy.Cwd {
		return false
	}
	return adapter.Capabilities().Sessions.SupportsRuntimeModeSwitchInSession ||
		(ms.policy.RuntimeMode == policy.RuntimeMode && ms.policy.InteractionMode == policy.InteractionMode)
}

func (m *SessionManager) ShareSession(
	sourceThreadID, threadID domain.ThreadID,
	adapter provider.ProviderAdapter,
	policy provider.RuntimePolicy,
) (provider.SessionHandle, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ms := m.byThread[sourceThreadID]
	if m.closed || ms == nil || !ms.serves(adapter, policy) {
		return nil, false
	}
	if prev, had := m.byThread[threadID]; had && prev != ms {
		delete(prev.refThreads, threadID)
	}
	ms.refThreads[threadID] = struct{}{}
	m.byThread[threadID] = ms
	return ms.handle, true
}

// EnsureSession returns a reusable live SessionHandle for threadID matching instanceID and cwd,
// or opens a new session via the adapter and starts its normalized event pump.
func (m *SessionManager) EnsureSession(
	ctx context.Context,
	threadID domain.ThreadID,
	adapter provider.ProviderAdapter,
	input provider.OpenSessionInput,
) (provider.SessionHandle, bool, error) {
	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return nil, false, ErrEngineClosed
	}
	existing := m.byThread[threadID]
	if existing != nil && existing.serves(adapter, input.RuntimePolicy) {
		h := existing.handle
		m.mu.RUnlock()
		return h, false, nil
	}
	m.mu.RUnlock()

	// Detach stale session bound to this thread before opening a new one.
	if existing != nil {
		_ = m.DetachThread(ctx, threadID)
	}

	if input.ProviderSessionID == "" {
		input.ProviderSessionID = domain.NewProviderSessionID()
	}

	handle, err := adapter.OpenSession(ctx, input)
	if err != nil {
		return nil, false, fmt.Errorf("open provider session (%s): %w", adapter.InstanceID(), err)
	}

	ms := &managedSession{
		handle:     handle,
		instanceID: adapter.InstanceID(),
		policy:     input.RuntimePolicy,
		refThreads: map[domain.ThreadID]struct{}{threadID: {}},
		tools:      map[domain.ThreadID]provider.ToolServer{},
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = handle.Close(context.Background())
		return nil, false, ErrEngineClosed
	}
	m.bySession[handle.SessionID()] = ms
	m.byThread[threadID] = ms
	m.pumpWG.Add(1)
	m.mu.Unlock()

	go m.pumpEvents(threadID, ms)
	return handle, true, nil
}

func (m *SessionManager) pumpEvents(defaultThreadID domain.ThreadID, ms *managedSession) {
	defer m.pumpWG.Done()
	exited := false
	for ev := range ms.handle.Events() {
		if ev.ThreadID == "" {
			ev.ThreadID = defaultThreadID
		}
		if ev.ProviderSessionID == "" {
			ev.ProviderSessionID = ms.handle.SessionID()
		}
		if ev.Type != provider.EventSessionExited {
			m.ingest(ev)
			continue
		}
		exited = true
		m.deliverExit(ms, ev)
		m.markClosed(ms)
	}
	if !exited {
		m.deliverExit(ms, provider.ProviderEvent{
			Type:              provider.EventSessionExited,
			Driver:            ms.handle.Driver(),
			ProviderSessionID: ms.handle.SessionID(),
			ThreadID:          defaultThreadID,
		})
	}
	m.markClosed(ms)
	m.revokeTools(ms)
}

func (m *SessionManager) deliverExit(ms *managedSession, ev provider.ProviderEvent) {
	m.mu.RLock()
	sharers := slices.Collect(maps.Keys(ms.refThreads))
	m.mu.RUnlock()

	m.ingest(ev)
	for _, threadID := range sharers {
		if threadID == ev.ThreadID {
			continue
		}
		shared := ev
		shared.ThreadID = threadID
		shared.RunID = nil
		shared.ProviderThreadID = nil
		shared.ProviderTurnID = nil
		m.ingest(shared)
	}
}

func (m *SessionManager) ingest(ev provider.ProviderEvent) {
	ctx := m.engine.engineContext()
	for attempt := 1; ctx.Err() == nil; attempt++ {
		err := m.engine.IngestProviderEvent(ctx, ev)
		if err == nil || ctx.Err() != nil {
			return
		}
		if attempt == maxIngestAttempts {
			m.engine.recordPersistenceFailure(fmt.Errorf("ingest %s for thread %s: %w", ev.Type, ev.ThreadID, err))
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Duration(attempt) * ingestRetryDelay):
		}
	}
}

func (m *SessionManager) markClosed(ms *managedSession) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ms.closed = true
	if cur, ok := m.bySession[ms.handle.SessionID()]; ok && cur == ms {
		delete(m.bySession, ms.handle.SessionID())
	}
	for tid := range ms.refThreads {
		if cur, ok := m.byThread[tid]; ok && cur == ms {
			delete(m.byThread, tid)
		}
	}
}

// DetachThread unbinds threadID from its live session and closes the session if no other threads share it.
func (m *SessionManager) DetachThread(ctx context.Context, threadID domain.ThreadID) error {
	var toClose provider.SessionHandle

	m.mu.Lock()
	ms, ok := m.byThread[threadID]
	if ok && ms != nil {
		delete(m.byThread, threadID)
		delete(ms.refThreads, threadID)
		if len(ms.refThreads) == 0 && !ms.closed {
			ms.closed = true
			delete(m.bySession, ms.handle.SessionID())
			toClose = ms.handle
		}
	}
	m.mu.Unlock()

	if toClose != nil {
		return toClose.Close(ctx)
	}
	return nil
}

// DetachSession forcibly closes and removes sessionID regardless of thread bindings.
func (m *SessionManager) DetachSession(ctx context.Context, sessionID domain.ProviderSessionID) error {
	var toClose provider.SessionHandle

	m.mu.Lock()
	ms, ok := m.bySession[sessionID]
	if ok && ms != nil && !ms.closed {
		ms.closed = true
		delete(m.bySession, sessionID)
		for tid := range ms.refThreads {
			if cur, exists := m.byThread[tid]; exists && cur == ms {
				delete(m.byThread, tid)
			}
		}
		toClose = ms.handle
	}
	m.mu.Unlock()

	if toClose != nil {
		return toClose.Close(ctx)
	}
	return nil
}

// CloseAll closes all live provider sessions and waits for all event pumps to drain cleanly.
func (m *SessionManager) CloseAll(ctx context.Context) {
	m.mu.Lock()
	m.closed = true
	handles := make([]provider.SessionHandle, 0, len(m.bySession))
	for id, ms := range m.bySession {
		if ms != nil && !ms.closed {
			ms.closed = true
			handles = append(handles, ms.handle)
		}
		delete(m.bySession, id)
	}
	for tid := range m.byThread {
		delete(m.byThread, tid)
	}
	m.mu.Unlock()

	for _, h := range handles {
		_ = h.Close(ctx)
	}
	m.pumpWG.Wait()
}
