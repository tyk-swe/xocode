package orchestrator

import (
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type ToolGateway interface {
	Grant(domain.ProviderSessionID, domain.ThreadID) (provider.ToolServer, bool)
	Revoke(domain.ProviderSessionID)
}

func (m *SessionManager) ToolsFor(handle provider.SessionHandle, thread domain.AppThread) *provider.ToolServer {
	gateway := m.engine.tools
	if gateway == nil || thread.Lineage.IsDelegatedTask() {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	ms := m.bySession[handle.SessionID()]
	if ms == nil || ms.closed {
		return nil
	}
	if granted, ok := ms.tools[thread.ID]; ok {
		return &granted
	}
	granted, ok := gateway.Grant(handle.SessionID(), thread.ID)
	if !ok {
		return nil
	}
	ms.tools[thread.ID] = granted
	return &granted
}

func (m *SessionManager) revokeTools(ms *managedSession) {
	if m.engine.tools != nil {
		m.engine.tools.Revoke(ms.handle.SessionID())
	}
}
