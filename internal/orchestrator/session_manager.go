package orchestrator

import (
	"cmp"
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
	maxStreamBatch    = 64
)

type managedSession struct {
	handle        provider.SessionHandle
	instanceID    domain.ProviderInstanceID
	model         string
	policy        provider.RuntimePolicy
	refThreads    map[domain.ThreadID]struct{}
	tools         map[domain.ThreadID]cachedToolGrant
	acpPreGranted bool
	closed        bool
}

type SessionEnvResolver func(ctx context.Context, instanceID domain.ProviderInstanceID, cwd string) (map[string]string, error)

type SessionManager struct {
	tools                    ToolGateway
	sessionEnv               SessionEnvResolver
	engineContext            func() context.Context
	ingestEvents             func(context.Context, []provider.ProviderEvent) error
	recordPersistenceFailure func(error)

	mu           sync.RWMutex
	closed       bool
	shuttingDown bool
	bySession    map[domain.ProviderSessionID]*managedSession
	byThread     map[domain.ThreadID]*managedSession
	detachedGen  map[domain.ThreadID]uint64

	pumpWG sync.WaitGroup
}

func newSessionManager(engine *Engine, tools ToolGateway, sessionEnv SessionEnvResolver) *SessionManager {
	return &SessionManager{
		tools:                    tools,
		sessionEnv:               sessionEnv,
		engineContext:            engine.engineContext,
		ingestEvents:             engine.Runtime.ingestProviderEvents,
		recordPersistenceFailure: engine.recordPersistenceFailure,
		bySession:                make(map[domain.ProviderSessionID]*managedSession),
		byThread:                 make(map[domain.ThreadID]*managedSession),
		detachedGen:              make(map[domain.ThreadID]uint64),
	}
}

func (m *SessionManager) isShuttingDown() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.shuttingDown
}

func (m *SessionManager) GetByThread(threadID domain.ThreadID) (provider.SessionHandle, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ms := m.byThread[threadID]
	if ms == nil || ms.closed {
		return nil, false
	}
	return ms.handle, true
}

func (m *SessionManager) HasActiveProvider(id domain.ProviderInstanceID, driver domain.ProviderDriverKind) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, ms := range m.bySession {
		if ms == nil || ms.closed {
			continue
		}
		if id != "" && ms.instanceID == id {
			return true
		}
		if driver != "" && ms.handle != nil && ms.handle.Driver() == driver {
			return true
		}
	}
	return false
}

func (ms *managedSession) serves(adapter provider.ProviderAdapter, policy provider.RuntimePolicy, model string) bool {
	if ms.closed || ms.instanceID != adapter.InstanceID() || ms.policy.Cwd != policy.Cwd || !slices.Equal(ms.policy.AdditionalDirs, policy.AdditionalDirs) {
		return false
	}
	caps := adapter.Capabilities().Sessions
	if !caps.SupportsModelSwitchInSession && model != "" && ms.model != "" && ms.model != model {
		return false
	}
	return caps.SupportsRuntimeModeSwitchInSession ||
		(ms.policy.RuntimeMode == policy.RuntimeMode && ms.policy.InteractionMode == policy.InteractionMode)
}

func (ms *managedSession) hasMatchingTools(threadID domain.ThreadID, appThread *domain.AppThread) bool {
	if !ms.acpPreGranted || appThread == nil {
		return true
	}
	cached, ok := ms.tools[threadID]
	return ok && toolOverridesEqual(cached.overrides, appThread.ToolOverrides)
}

func (m *SessionManager) ShareSession(
	sourceThreadID, threadID domain.ThreadID,
	adapter provider.ProviderAdapter,
	policy provider.RuntimePolicy,
	model string,
) (provider.SessionHandle, bool) {
	var toClose provider.SessionHandle

	m.mu.Lock()
	ms := m.byThread[sourceThreadID]
	if m.closed || ms == nil || !ms.serves(adapter, policy, model) {
		m.mu.Unlock()
		return nil, false
	}
	if prev := m.byThread[threadID]; prev != nil && prev != ms {
		delete(prev.refThreads, threadID)
		if len(prev.refThreads) == 0 && !prev.closed {
			prev.closed = true
			if m.bySession[prev.handle.SessionID()] == prev {
				delete(m.bySession, prev.handle.SessionID())
			}
			toClose = prev.handle
		}
	}
	ms.refThreads[threadID] = struct{}{}
	m.byThread[threadID] = ms
	handle := ms.handle
	m.mu.Unlock()

	if toClose != nil {
		_ = toClose.Close(context.Background())
	}
	return handle, true
}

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
	if existing != nil && existing.serves(adapter, input.RuntimePolicy, input.ModelSelection.Model) && existing.hasMatchingTools(threadID, input.AppThread) {
		h := existing.handle
		m.mu.RUnlock()
		return h, false, nil
	}
	m.mu.RUnlock()

	if existing != nil {
		_ = m.DetachThread(ctx, threadID)
	}

	m.mu.RLock()
	startGen := m.detachedGen[threadID]
	m.mu.RUnlock()

	openInput := input
	openInput.ProviderSessionID = cmp.Or(openInput.ProviderSessionID, domain.NewProviderSessionID())
	if m.sessionEnv != nil && openInput.RuntimePolicy.Cwd != "" {
		resolvedEnv, err := m.sessionEnv(ctx, adapter.InstanceID(), openInput.RuntimePolicy.Cwd)
		if err != nil {
			return nil, false, fmt.Errorf("resolve session environment (%s): %w", adapter.InstanceID(), err)
		}
		if len(resolvedEnv) > 0 {
			merged := maps.Clone(resolvedEnv)
			maps.Copy(merged, openInput.Env)
			openInput.Env = merged
		}
	}
	var preGranted *provider.ToolServer
	if openInput.Tools == nil && m.tools != nil && openInput.AppThread != nil && (adapter.Driver().SpeaksACP() || adapter.Driver() == domain.DriverPi) && adapter.Capabilities().Tools.SupportsMCPTools {
		if granted, ok := m.tools.Grant(ToolGrantRequest{
			SessionID:          openInput.ProviderSessionID,
			ThreadID:           openInput.AppThread.ID,
			ProjectID:          openInput.AppThread.ProjectID,
			Cwd:                openInput.RuntimePolicy.Cwd,
			ProviderInstanceID: openInput.AppThread.ProviderInstanceID,
			Driver:             adapter.Driver(),
			IsSubagent:         openInput.AppThread.Lineage.IsDelegatedTask(),
			BackgroundWait:     adapter.Capabilities().Tools.SupportsBackgroundWait,
			ToolOverrides:      openInput.AppThread.ToolOverrides,
		}); ok {
			preGranted = &granted
			openInput.Tools = preGranted
		}
	}
	handle, err := adapter.OpenSession(ctx, openInput)
	if err != nil {
		if preGranted != nil {
			m.tools.Revoke(openInput.ProviderSessionID)
		}
		return nil, false, fmt.Errorf("open provider session (%s): %w", adapter.InstanceID(), err)
	}

	grantedTools := map[domain.ThreadID]cachedToolGrant{}
	if preGranted != nil {
		grantedTools[threadID] = cachedToolGrant{
			server:    *preGranted,
			overrides: cloneToolOverrides(openInput.AppThread.ToolOverrides),
		}
	}
	ms := &managedSession{
		handle:        handle,
		instanceID:    adapter.InstanceID(),
		model:         openInput.ModelSelection.Model,
		policy:        openInput.RuntimePolicy,
		refThreads:    map[domain.ThreadID]struct{}{threadID: {}},
		tools:         grantedTools,
		acpPreGranted: preGranted != nil,
	}

	var replaced provider.SessionHandle
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		if preGranted != nil {
			m.tools.Revoke(openInput.ProviderSessionID)
		}
		_ = handle.Close(context.Background())
		return nil, false, ErrEngineClosed
	}
	if m.detachedGen[threadID] != startGen {
		m.mu.Unlock()
		if preGranted != nil {
			m.tools.Revoke(openInput.ProviderSessionID)
		}
		_ = handle.Close(context.Background())
		return nil, false, provider.ErrSessionStopped
	}
	if prev := m.byThread[threadID]; prev != nil && prev != ms {
		delete(prev.refThreads, threadID)
		if len(prev.refThreads) == 0 && !prev.closed {
			prev.closed = true
			if m.bySession[prev.handle.SessionID()] == prev {
				delete(m.bySession, prev.handle.SessionID())
			}
			replaced = prev.handle
		}
	}
	m.bySession[handle.SessionID()] = ms
	m.byThread[threadID] = ms
	m.pumpWG.Add(1)
	m.mu.Unlock()

	if replaced != nil {
		_ = replaced.Close(context.Background())
	}

	go m.pumpEvents(threadID, ms)
	return handle, true, nil
}

func (m *SessionManager) pumpEvents(defaultThreadID domain.ThreadID, ms *managedSession) {
	defer m.pumpWG.Done()
	exited := false
	events := ms.handle.Events()
	var batch []provider.ProviderEvent
	for ev := range events {
		ev.ThreadID = cmp.Or(ev.ThreadID, defaultThreadID)
		ev.ProviderSessionID = cmp.Or(ev.ProviderSessionID, ms.handle.SessionID())
		stream := isStreamUpdate(ev.Type)
		if len(batch) > 0 && (!stream || batch[0].ThreadID != ev.ThreadID) {
			m.ingest(batch...)
			batch = nil
		}
		switch {
		case stream:
			batch = append(batch, ev)
			if len(batch) == maxStreamBatch || len(events) == 0 {
				m.ingest(batch...)
				batch = nil
			}
		case ev.Type == provider.EventSessionExited:
			exited = true
			m.deliverExit(ms, ev)
			m.markClosed(ms)
		default:
			m.ingest(ev)
		}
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

func isStreamUpdate(kind provider.ProviderEventType) bool {
	switch kind {
	case provider.EventTextDelta, provider.EventReasoningDelta, provider.EventCommandOutputDelta,
		provider.EventMessageUpdated, provider.EventTurnItemUpdated:
		return true
	default:
		return false
	}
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

func (m *SessionManager) ingest(events ...provider.ProviderEvent) {
	ctx := m.engineContext()
	for attempt := 1; ctx.Err() == nil; attempt++ {
		err := m.ingestEvents(ctx, events)
		if err == nil || ctx.Err() != nil {
			return
		}
		if len(events) > 1 {
			for _, ev := range events {
				m.ingest(ev)
			}
			return
		}
		if attempt == maxIngestAttempts {
			ev := events[0]
			m.recordPersistenceFailure(fmt.Errorf("ingest %s for thread %s: %w", ev.Type, ev.ThreadID, err))
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Duration(attempt) * ingestRetryDelay):
		}
	}
}

func (m *SessionManager) unlinkLocked(ms *managedSession) {
	ms.closed = true
	if m.bySession[ms.handle.SessionID()] == ms {
		delete(m.bySession, ms.handle.SessionID())
	}
	for tid := range ms.refThreads {
		if m.byThread[tid] == ms {
			delete(m.byThread, tid)
		}
	}
}

func (m *SessionManager) markClosed(ms *managedSession) {
	m.mu.Lock()
	m.unlinkLocked(ms)
	m.mu.Unlock()
}

func (m *SessionManager) IsShared(threadID domain.ThreadID) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	ms := m.byThread[threadID]
	return ms != nil && !ms.closed && len(ms.refThreads) > 1
}

func (m *SessionManager) DetachThread(ctx context.Context, threadID domain.ThreadID) error {
	var toClose provider.SessionHandle

	m.mu.Lock()
	m.detachedGen[threadID]++
	if ms := m.byThread[threadID]; ms != nil {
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

func (m *SessionManager) DetachSession(ctx context.Context, sessionID domain.ProviderSessionID) error {
	var toClose provider.SessionHandle

	m.mu.Lock()
	if ms := m.bySession[sessionID]; ms != nil && !ms.closed {
		m.unlinkLocked(ms)
		toClose = ms.handle
	}
	m.mu.Unlock()

	if toClose != nil {
		return toClose.Close(ctx)
	}
	return nil
}

func (m *SessionManager) CloseAll(ctx context.Context) {
	m.mu.Lock()
	m.closed = true
	m.shuttingDown = true
	handles := make([]provider.SessionHandle, 0, len(m.bySession))
	for _, ms := range m.bySession {
		if ms != nil && !ms.closed {
			ms.closed = true
			handles = append(handles, ms.handle)
		}
	}
	clear(m.bySession)
	clear(m.byThread)
	m.mu.Unlock()

	for _, h := range handles {
		_ = h.Close(ctx)
	}

	done := make(chan struct{})
	go func() {
		m.pumpWG.Wait()
		close(done)
	}()
	if ctx == nil {
		<-done
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	}
}
