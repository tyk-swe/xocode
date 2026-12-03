package orchestrator

import (
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type ToolGrantRequest struct {
	SessionID          domain.ProviderSessionID
	ThreadID           domain.ThreadID
	ProjectID          domain.ProjectID
	ProviderInstanceID domain.ProviderInstanceID
	Driver             domain.ProviderDriverKind
	IsSubagent         bool
	ToolOverrides      *domain.ThreadToolOverrides
}

type ToolGateway interface {
	Grant(ToolGrantRequest) (provider.ToolServer, bool)
	Revoke(domain.ProviderSessionID)
}

func (m *SessionManager) ToolsFor(handle provider.SessionHandle, thread domain.AppThread) *provider.ToolServer {
	gateway := m.engine.tools
	if gateway == nil {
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
	granted, ok := gateway.Grant(ToolGrantRequest{
		SessionID:          handle.SessionID(),
		ThreadID:           thread.ID,
		ProjectID:          thread.ProjectID,
		ProviderInstanceID: thread.ProviderInstanceID,
		Driver:             handle.Driver(),
		IsSubagent:         thread.Lineage.IsDelegatedTask(),
		ToolOverrides:      thread.ToolOverrides,
	})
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
