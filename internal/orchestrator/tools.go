package orchestrator

import (
	"maps"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type cachedToolGrant struct {
	server    provider.ToolServer
	overrides *domain.ThreadToolOverrides
}

func cloneToolOverrides(o *domain.ThreadToolOverrides) *domain.ThreadToolOverrides {
	if o == nil {
		return nil
	}
	return &domain.ThreadToolOverrides{
		MCPServers: maps.Clone(o.MCPServers),
		Skills:     maps.Clone(o.Skills),
	}
}

func toolOverridesEqual(a, b *domain.ThreadToolOverrides) bool {
	var aMCP, bMCP, aSkills, bSkills map[string]bool
	if a != nil {
		aMCP, aSkills = a.MCPServers, a.Skills
	}
	if b != nil {
		bMCP, bSkills = b.MCPServers, b.Skills
	}
	return maps.Equal(aMCP, bMCP) && maps.Equal(aSkills, bSkills)
}

type ToolGrantRequest struct {
	SessionID          domain.ProviderSessionID
	ThreadID           domain.ThreadID
	ProjectID          domain.ProjectID
	Cwd                string
	ProviderInstanceID domain.ProviderInstanceID
	Driver             domain.ProviderDriverKind
	IsSubagent         bool
	BackgroundWait     bool
	ToolOverrides      *domain.ThreadToolOverrides
}

type ToolGateway interface {
	Grant(ToolGrantRequest) (provider.ToolServer, bool)
	Revoke(domain.ProviderSessionID)
}

func (m *SessionManager) InvalidateTools(threadID domain.ThreadID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ms := m.byThread[threadID]; ms != nil {
		delete(ms.tools, threadID)
	}
}

func (m *SessionManager) ToolsFor(handle provider.SessionHandle, thread domain.AppThread) *provider.ToolServer {
	gateway := m.tools
	if gateway == nil {
		return nil
	}
	ms, granted := m.grantedTools(handle.SessionID(), thread.ID, thread.ToolOverrides)
	if ms == nil || granted != nil {
		return granted
	}
	fresh, ok := gateway.Grant(ToolGrantRequest{
		SessionID:          handle.SessionID(),
		ThreadID:           thread.ID,
		ProjectID:          thread.ProjectID,
		Cwd:                ms.policy.Cwd,
		ProviderInstanceID: thread.ProviderInstanceID,
		Driver:             handle.Driver(),
		IsSubagent:         thread.Lineage.IsDelegatedTask(),
		BackgroundWait:     handle.ProviderSession().Capabilities.Tools.SupportsBackgroundWait,
		ToolOverrides:      thread.ToolOverrides,
	})
	if !ok {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if ms.closed {
		gateway.Revoke(handle.SessionID())
		return nil
	}
	if earlier, ok := ms.tools[thread.ID]; ok && toolOverridesEqual(earlier.overrides, thread.ToolOverrides) {
		return &earlier.server
	}
	ms.tools[thread.ID] = cachedToolGrant{
		server:    fresh,
		overrides: cloneToolOverrides(thread.ToolOverrides),
	}
	return &fresh
}

func (m *SessionManager) grantedTools(sessionID domain.ProviderSessionID, threadID domain.ThreadID, overrides *domain.ThreadToolOverrides) (*managedSession, *provider.ToolServer) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ms := m.bySession[sessionID]
	if ms == nil || ms.closed {
		return nil, nil
	}
	if granted, ok := ms.tools[threadID]; ok && toolOverridesEqual(granted.overrides, overrides) {
		return ms, &granted.server
	}
	return ms, nil
}

func (m *SessionManager) revokeTools(ms *managedSession) {
	if m.tools != nil {
		m.tools.Revoke(ms.handle.SessionID())
	}
}
