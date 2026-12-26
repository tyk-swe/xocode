package app

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/proc"
	"github.com/tyk-swe/xocode/internal/secrets"
)

const (
	defaultMCPProbeTimeout = 5 * time.Second
	maxMCPProbeTimeout     = 15 * time.Second
	defaultMCPOAuthTTL     = 10 * time.Minute
	defaultOAuthWaitTime   = 2 * time.Minute
	maxOAuthWaitTime       = 5 * time.Minute
)

type mcpOAuthCallbackResult struct {
	code  string
	state string
	err   string
}

type pendingMCPOAuthFlow struct {
	id           string
	seq          uint64
	serverName   string
	serverURL    string
	target       domain.MCPServerTarget
	clientID     string
	oauthCfg     *domain.MCPOAuthConfig
	meta         secrets.MCPOAuthMetadata
	redirectURI  string
	state        string
	codeVerifier string
	expiresAt    time.Time
	timer        *time.Timer
	srv          *http.Server
	ln           net.Listener
	callbackCh   chan mcpOAuthCallbackResult
	done         chan struct{}
	closeOnce    sync.Once
}

func (f *pendingMCPOAuthFlow) closeServer() {
	f.closeOnce.Do(func() {
		if f.done != nil {
			close(f.done)
		}
		if f.srv != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			_ = f.srv.Shutdown(ctx)
			cancel()
		}
		if f.ln != nil {
			_ = f.ln.Close()
		}
	})
}

const mcpOAuthServerFlowPrefix = "server:"

func MCPOAuthServerFlowID(serverName string) string {
	return mcpOAuthServerFlowPrefix + strings.TrimSpace(serverName)
}

type mcpOAuthManager struct {
	mu    sync.Mutex
	seq   uint64
	flows map[string]*pendingMCPOAuthFlow
	ttl   time.Duration
}

func newMCPOAuthManager() *mcpOAuthManager {
	return &mcpOAuthManager{
		flows: make(map[string]*pendingMCPOAuthFlow),
		ttl:   defaultMCPOAuthTTL,
	}
}

func (m *mcpOAuthManager) flowTTL() time.Duration {
	m.mu.Lock()
	ttl := m.ttl
	m.mu.Unlock()
	if ttl <= 0 {
		return defaultMCPOAuthTTL
	}
	return ttl
}

func (m *mcpOAuthManager) put(flow *pendingMCPOAuthFlow) {
	var expired []*pendingMCPOAuthFlow
	m.mu.Lock()
	now := time.Now().UTC()
	for id, existing := range m.flows {
		if now.After(existing.expiresAt) {
			if existing.timer != nil {
				existing.timer.Stop()
				existing.timer = nil
			}
			delete(m.flows, id)
			expired = append(expired, existing)
		}
	}
	wait := time.Until(flow.expiresAt)
	if wait < 0 {
		wait = 0
	}
	flow.timer = time.AfterFunc(wait, func() {
		m.expire(flow.id, flow)
	})
	m.seq++
	flow.seq = m.seq
	m.flows[flow.id] = flow
	m.mu.Unlock()

	for _, existing := range expired {
		existing.closeServer()
	}
}

func (m *mcpOAuthManager) expire(id string, target *pendingMCPOAuthFlow) {
	m.mu.Lock()
	if cur, ok := m.flows[id]; ok && cur == target {
		delete(m.flows, id)
		target.timer = nil
	}
	m.mu.Unlock()
	target.closeServer()
}

func (m *mcpOAuthManager) take(id string) (*pendingMCPOAuthFlow, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	flow, ok := m.flows[id]
	if ok {
		if flow.timer != nil {
			flow.timer.Stop()
			flow.timer = nil
		}
		delete(m.flows, id)
	}
	return flow, ok
}

func (m *mcpOAuthManager) resolve(rawFlowID, state string, requireState, stateConflict, consume bool) (*pendingMCPOAuthFlow, error) {
	var expired *pendingMCPOAuthFlow
	m.mu.Lock()

	now := time.Now().UTC()
	var flow *pendingMCPOAuthFlow

	if serverName, ok := strings.CutPrefix(rawFlowID, mcpOAuthServerFlowPrefix); ok {
		var latest *pendingMCPOAuthFlow
		for _, candidate := range m.flows {
			if candidate.serverName != serverName || now.After(candidate.expiresAt) {
				continue
			}
			if state != "" && subtle.ConstantTimeCompare([]byte(candidate.state), []byte(state)) == 1 {
				flow = candidate
				break
			}
			if latest == nil || candidate.seq > latest.seq {
				latest = candidate
			}
		}
		if flow == nil {
			if latest == nil {
				m.mu.Unlock()
				return nil, fmt.Errorf("no pending OAuth login flow for MCP server %q; start login first or pass --flow", serverName)
			}
			if requireState || state != "" {
				m.mu.Unlock()
				if state == "" {
					return nil, fmt.Errorf("OAuth state mismatch: OAuth state is required; paste the full redirected callback URL or pass --state")
				}
				return nil, fmt.Errorf("OAuth state mismatch: verify you pasted the full redirected callback URL or matching --state")
			}
			flow = latest
		}
	} else if rawFlowID == "" && state != "" {
		for _, candidate := range m.flows {
			if now.After(candidate.expiresAt) {
				continue
			}
			if subtle.ConstantTimeCompare([]byte(candidate.state), []byte(state)) == 1 {
				flow = candidate
				break
			}
		}
		if flow == nil {
			m.mu.Unlock()
			return nil, fmt.Errorf("OAuth flow not found or already completed")
		}
	} else {
		var ok bool
		flow, ok = m.flows[rawFlowID]
		if !ok {
			m.mu.Unlock()
			return nil, fmt.Errorf("OAuth flow %q not found or already completed", rawFlowID)
		}
		if now.After(flow.expiresAt) {
			if flow.timer != nil {
				flow.timer.Stop()
				flow.timer = nil
			}
			delete(m.flows, flow.id)
			expired = flow
		}
	}

	if expired != nil {
		m.mu.Unlock()
		expired.closeServer()
		return nil, fmt.Errorf("OAuth flow expired; start login again")
	}

	if stateConflict {
		m.mu.Unlock()
		return nil, fmt.Errorf("OAuth state mismatch: callback URL state does not match --state")
	}
	if requireState && state == "" {
		m.mu.Unlock()
		return nil, fmt.Errorf("OAuth state mismatch: OAuth state is required; paste the full redirected callback URL or pass --state")
	}
	if requireState && subtle.ConstantTimeCompare([]byte(state), []byte(flow.state)) != 1 {
		m.mu.Unlock()
		return nil, fmt.Errorf("OAuth state mismatch: verify you pasted the full redirected callback URL or matching --state")
	}

	if consume {
		if flow.timer != nil {
			flow.timer.Stop()
			flow.timer = nil
		}
		delete(m.flows, flow.id)
	}
	m.mu.Unlock()
	return flow, nil
}

func (m *mcpOAuthManager) Close() {
	m.mu.Lock()
	flows := make([]*pendingMCPOAuthFlow, 0, len(m.flows))
	for id, flow := range m.flows {
		if flow.timer != nil {
			flow.timer.Stop()
			flow.timer = nil
		}
		flows = append(flows, flow)
		delete(m.flows, id)
	}
	m.mu.Unlock()

	for _, flow := range flows {
		flow.closeServer()
	}
}

type effectiveMCPServer struct {
	name         string
	cfg          domain.MCPServerConfig
	definedIn    domain.MCPScope
	overriddenIn []domain.MCPScope
	scopeEnabled map[domain.MCPScope]bool
}

func (a *App) loadMCPTarget(ctx context.Context, target domain.MCPServerTarget) (config.Config, *domain.Project, *domain.ThreadProjection, error) {
	cfg := a.Config()
	var proj *domain.Project
	var thread *domain.ThreadProjection
	if target.ThreadID != "" {
		tp, err := a.loadThreadProjection(ctx, target.ThreadID)
		if err != nil {
			return cfg, nil, nil, err
		}
		thread = &tp
		if target.ProjectID == "" {
			target.ProjectID = tp.Thread.ProjectID
		}
	}
	if target.ProjectID != "" {
		p, ok, err := a.store.Projects().Get(ctx, target.ProjectID, false)
		if err != nil {
			return cfg, nil, nil, err
		}
		if !ok {
			return cfg, nil, nil, fmt.Errorf("project %s not found", target.ProjectID)
		}
		proj = &p
	}
	return cfg, proj, thread, nil
}

func computeEffectiveMCPServers(cfg config.Config, proj *domain.Project, thread *domain.ThreadProjection) map[string]effectiveMCPServer {
	out := make(map[string]effectiveMCPServer, len(cfg.MCPServers))
	for name, srv := range cfg.MCPServers {
		out[name] = effectiveMCPServer{
			name:      name,
			cfg:       srv,
			definedIn: domain.MCPScopeGlobal,
			scopeEnabled: map[domain.MCPScope]bool{
				domain.MCPScopeGlobal: srv.Enabled,
			},
		}
	}
	if proj != nil {
		for name, entry := range out {
			entry.scopeEnabled[domain.MCPScopeProject] = entry.cfg.Enabled
			out[name] = entry
		}
		for name, ov := range proj.MCPServerOverrides {
			entry, exists := out[name]
			if ov.Transport != nil {
				defined := domain.MCPScopeProject
				var overrides []domain.MCPScope
				scopeEnabled := map[domain.MCPScope]bool{
					domain.MCPScopeProject: ov.Enabled,
				}
				if exists {
					defined = entry.definedIn
					overrides = append(overrides, domain.MCPScopeProject)
					scopeEnabled = maps.Clone(entry.scopeEnabled)
					scopeEnabled[domain.MCPScopeProject] = ov.Enabled
				}
				out[name] = effectiveMCPServer{
					name:         name,
					cfg:          domain.MCPServerConfig{Enabled: ov.Enabled, Transport: *ov.Transport},
					definedIn:    defined,
					overriddenIn: overrides,
					scopeEnabled: scopeEnabled,
				}
			} else if exists {
				entry.cfg.Enabled = ov.Enabled
				entry.overriddenIn = append(entry.overriddenIn, domain.MCPScopeProject)
				entry.scopeEnabled[domain.MCPScopeProject] = ov.Enabled
				out[name] = entry
			}
		}
	}
	if thread != nil {
		for name, entry := range out {
			entry.scopeEnabled[domain.MCPScopeThread] = entry.cfg.Enabled
			out[name] = entry
		}
		if thread.Thread.ToolOverrides != nil {
			for name, enabled := range thread.Thread.ToolOverrides.MCPServers {
				if entry, ok := out[name]; ok {
					entry.cfg.Enabled = enabled
					entry.overriddenIn = append(entry.overriddenIn, domain.MCPScopeThread)
					entry.scopeEnabled[domain.MCPScopeThread] = enabled
					out[name] = entry
				}
			}
		}
	}
	return out
}

func (a *App) buildMCPServerView(entry effectiveMCPServer, errs []domain.MCPServerResolutionErrorView) domain.MCPServerView {
	return domain.MCPServerView{
		Name:             entry.name,
		Enabled:          entry.cfg.Enabled,
		DefinedIn:        entry.definedIn,
		OverriddenIn:     slices.Clone(entry.overriddenIn),
		ScopeEnabled:     maps.Clone(entry.scopeEnabled),
		Transport:        domain.RedactMCPServerTransport(entry.cfg.Transport),
		OAuth:            a.secrets.MCPOAuthStatus(entry.name, entry.cfg.Transport),
		ResolutionErrors: errs,
	}
}

func (a *App) ListMCPServers(ctx context.Context, target domain.MCPServerTarget) (domain.MCPServerListResult, error) {
	cfg, proj, thread, err := a.loadMCPTarget(ctx, target)
	if err != nil {
		return domain.MCPServerListResult{}, err
	}
	var overrides *domain.ThreadToolOverrides
	if thread != nil {
		overrides = thread.Thread.ToolOverrides
	}
	resolved := secrets.ResolveAgentTools(ctx, cfg, proj, overrides, a.secrets)
	errsByServer := make(map[string][]domain.MCPServerResolutionErrorView, len(resolved.Errors))
	allErrors := make([]domain.MCPServerResolutionErrorView, 0, len(resolved.Errors))
	for _, resErr := range resolved.Errors {
		view := domain.MCPServerResolutionErrorView{
			Server:    resErr.Server,
			Variable:  resErr.Variable,
			SecretRef: resErr.SecretRef,
			Message:   resErr.Error(),
		}
		errsByServer[resErr.Server] = append(errsByServer[resErr.Server], view)
		allErrors = append(allErrors, view)
	}

	effective := computeEffectiveMCPServers(cfg, proj, thread)
	names := slices.Sorted(maps.Keys(effective))
	views := make([]domain.MCPServerView, 0, len(names))
	activeCount := 0
	for _, name := range names {
		entry := effective[name]
		view := a.buildMCPServerView(entry, errsByServer[name])
		if view.Enabled && len(view.ResolutionErrors) == 0 {
			activeCount++
		}
		views = append(views, view)
	}
	return domain.MCPServerListResult{
		Scope:            target.Scope(),
		Servers:          views,
		ActiveCount:      activeCount,
		ErrorCount:       len(allErrors),
		ResolutionErrors: allErrors,
	}, nil
}

func (a *App) GetMCPServer(ctx context.Context, in domain.MCPServerGetInput) (domain.MCPServerView, error) {
	name, err := domain.ValidateMCPServerName(in.Name)
	if err != nil {
		return domain.MCPServerView{}, err
	}
	list, err := a.ListMCPServers(ctx, in.Target)
	if err != nil {
		return domain.MCPServerView{}, err
	}
	for _, srv := range list.Servers {
		if srv.Name == name {
			return srv, nil
		}
	}
	return domain.MCPServerView{}, fmt.Errorf("MCP server %q not found", name)
}

func (a *App) persistMCPSecrets(
	ctx context.Context,
	vars []domain.MCPServerVariable,
	existing []domain.MCPServerVariable,
	storeSecrets bool,
) ([]domain.MCPServerVariable, error) {
	if len(vars) == 0 {
		return nil, nil
	}
	out := make([]domain.MCPServerVariable, 0, len(vars))
	for _, v := range vars {
		v.Name = strings.TrimSpace(v.Name)
		if v.ValueRedacted && v.Value == "" && v.SecretRef == "" {
			if idx := slices.IndexFunc(existing, func(prev domain.MCPServerVariable) bool {
				return prev.Name == v.Name && domain.IsSensitiveMCPVariable(prev)
			}); idx >= 0 {
				out = append(out, existing[idx])
				continue
			}
			return nil, fmt.Errorf("no stored secret for %q", v.Name)
		}
		if v.SecretRef != "" {
			v.Value = ""
			v.Sensitive = true
			v.ValueRedacted = false
			out = append(out, v)
			continue
		}
		if (v.Sensitive || storeSecrets) && v.Value != "" {
			if a.secrets == nil {
				return nil, fmt.Errorf("secret store is unavailable")
			}
			ref, err := a.secrets.Put(ctx, v.Value)
			if err != nil {
				return nil, fmt.Errorf("store secret for %q: %w", v.Name, err)
			}
			v.SecretRef = ref
			v.Value = ""
			v.Sensitive = true
			v.ValueRedacted = false
		}
		out = append(out, v)
	}
	return out, nil
}

func (a *App) persistMCPTransport(
	ctx context.Context,
	tr domain.MCPServerTransport,
	previous *domain.MCPServerTransport,
	storeSecrets bool,
) (domain.MCPServerTransport, error) {
	validated, err := domain.ValidateMCPServerTransport(tr)
	if err != nil {
		return domain.MCPServerTransport{}, err
	}
	var prevEnv, prevHeaders []domain.MCPServerVariable
	var prevOAuth *domain.MCPOAuthConfig
	if previous != nil {
		if validated.Type == "stdio" && previous.Type == "stdio" && previous.Command == validated.Command {
			prevEnv = previous.Env
		}
		if validated.Type == "http" && previous.Type == "http" && previous.URL == validated.URL {
			prevHeaders = previous.Headers
			prevOAuth = previous.OAuth
		}
	}
	if validated.Env, err = a.persistMCPSecrets(ctx, validated.Env, prevEnv, storeSecrets); err != nil {
		return domain.MCPServerTransport{}, err
	}
	if validated.Headers, err = a.persistMCPSecrets(ctx, validated.Headers, prevHeaders, storeSecrets); err != nil {
		return domain.MCPServerTransport{}, err
	}
	if validated.OAuth != nil && validated.OAuth.ClientSecret != nil {
		var prevSecrets []domain.MCPServerVariable
		if prevOAuth != nil && prevOAuth.ClientSecret != nil {
			prevSecrets = []domain.MCPServerVariable{*prevOAuth.ClientSecret}
		}
		stored, err := a.persistMCPSecrets(ctx, []domain.MCPServerVariable{*validated.OAuth.ClientSecret}, prevSecrets, true)
		if err != nil {
			return domain.MCPServerTransport{}, err
		}
		sec := stored[0]
		validated.OAuth.ClientSecret = &sec
	}
	return validated, nil
}

func (a *App) UpsertMCPServer(ctx context.Context, in domain.MCPServerUpsertInput) (domain.MCPServerView, error) {
	name, err := domain.ValidateMCPServerName(in.Name)
	if err != nil {
		return domain.MCPServerView{}, err
	}
	if in.ProjectID != "" {
		if _, err := a.engine.Projects.MutateProject(ctx, in.ProjectID, func(p *domain.Project) error {
			overrides := make(map[string]domain.MCPServerProjectOverride, len(p.MCPServerOverrides)+1)
			maps.Copy(overrides, p.MCPServerOverrides)
			prev := overrides[name]
			enabled := true
			if in.Enabled != nil {
				enabled = *in.Enabled
			} else if _, exists := overrides[name]; exists {
				enabled = prev.Enabled
			}
			var nextTransport *domain.MCPServerTransport
			if in.Transport != nil {
				persisted, err := a.persistMCPTransport(ctx, *in.Transport, prev.Transport, in.StoreSecrets)
				if err != nil {
					return err
				}
				nextTransport = &persisted
			} else if prev.Transport != nil {
				cp := *prev.Transport
				nextTransport = &cp
			} else if _, existsGlobal := a.Config().MCPServers[name]; !existsGlobal {
				return fmt.Errorf("a new project MCP server requires a transport definition")
			}
			overrides[name] = domain.MCPServerProjectOverride{
				Enabled:   enabled,
				Transport: nextTransport,
			}
			p.MCPServerOverrides = overrides
			return nil
		}); err != nil {
			return domain.MCPServerView{}, err
		}
		return a.GetMCPServer(ctx, domain.MCPServerGetInput{
			Name:   name,
			Target: domain.MCPServerTarget{ProjectID: in.ProjectID},
		})
	}

	if _, err := a.UpdateConfig(func(cfg *config.Config) error {
		next := make(map[string]domain.MCPServerConfig, len(cfg.MCPServers)+1)
		maps.Copy(next, cfg.MCPServers)
		prev, existed := next[name]
		enabled := true
		if in.Enabled != nil {
			enabled = *in.Enabled
		} else if existed {
			enabled = prev.Enabled
		}
		tr := prev.Transport
		if in.Transport != nil {
			var prevPtr *domain.MCPServerTransport
			if existed {
				prevPtr = &prev.Transport
			}
			persisted, err := a.persistMCPTransport(ctx, *in.Transport, prevPtr, in.StoreSecrets)
			if err != nil {
				return err
			}
			tr = persisted
		} else if !existed {
			return fmt.Errorf("a new global MCP server requires a transport definition")
		}
		next[name] = domain.MCPServerConfig{
			Enabled:   enabled,
			Transport: tr,
		}
		cfg.MCPServers = next
		return nil
	}); err != nil {
		return domain.MCPServerView{}, err
	}
	return a.GetMCPServer(ctx, domain.MCPServerGetInput{Name: name})
}

func (a *App) ToggleMCPServer(ctx context.Context, in domain.MCPServerToggleInput) (domain.MCPServerView, error) {
	name, err := domain.ValidateMCPServerName(in.Name)
	if err != nil {
		return domain.MCPServerView{}, err
	}
	switch in.Target.Scope() {
	case domain.MCPScopeThread:
		cfg, proj, thread, err := a.loadMCPTarget(ctx, in.Target)
		if err != nil {
			return domain.MCPServerView{}, err
		}
		effective := computeEffectiveMCPServers(cfg, proj, thread)
		if _, ok := effective[name]; !ok {
			return domain.MCPServerView{}, fmt.Errorf("MCP server %q not found", name)
		}
		next := &domain.ThreadToolOverrides{
			MCPServers: make(map[string]bool),
		}
		if thread.Thread.ToolOverrides != nil {
			maps.Copy(next.MCPServers, thread.Thread.ToolOverrides.MCPServers)
			if len(thread.Thread.ToolOverrides.Skills) > 0 {
				next.Skills = maps.Clone(thread.Thread.ToolOverrides.Skills)
			}
		}
		next.MCPServers[name] = in.Enabled
		if _, err := a.engine.Threads.SetThreadToolOverrides(ctx, in.Target.ThreadID, next); err != nil {
			return domain.MCPServerView{}, err
		}
		return a.GetMCPServer(ctx, domain.MCPServerGetInput{Name: name, Target: in.Target})

	case domain.MCPScopeProject:
		if _, err := a.engine.Projects.MutateProject(ctx, in.Target.ProjectID, func(p *domain.Project) error {
			_, existsGlobal := a.Config().MCPServers[name]
			prev, existsProject := p.MCPServerOverrides[name]
			if !existsGlobal && !existsProject {
				return fmt.Errorf("MCP server %q not found", name)
			}
			overrides := make(map[string]domain.MCPServerProjectOverride, len(p.MCPServerOverrides)+1)
			maps.Copy(overrides, p.MCPServerOverrides)
			overrides[name] = domain.MCPServerProjectOverride{
				Enabled:   in.Enabled,
				Transport: prev.Transport,
			}
			p.MCPServerOverrides = overrides
			return nil
		}); err != nil {
			return domain.MCPServerView{}, err
		}
		return a.GetMCPServer(ctx, domain.MCPServerGetInput{Name: name, Target: in.Target})

	default:
		if _, err := a.UpdateConfig(func(cfg *config.Config) error {
			prev, ok := cfg.MCPServers[name]
			if !ok {
				return fmt.Errorf("MCP server %q not found", name)
			}
			next := make(map[string]domain.MCPServerConfig, len(cfg.MCPServers))
			maps.Copy(next, cfg.MCPServers)
			prev.Enabled = in.Enabled
			next[name] = prev
			cfg.MCPServers = next
			return nil
		}); err != nil {
			return domain.MCPServerView{}, err
		}
		return a.GetMCPServer(ctx, domain.MCPServerGetInput{Name: name})
	}
}

func (a *App) RemoveMCPServer(ctx context.Context, in domain.MCPServerRemoveInput) (bool, error) {
	name, err := domain.ValidateMCPServerName(in.Name)
	if err != nil {
		return false, err
	}
	switch in.Target.Scope() {
	case domain.MCPScopeThread:
		_, _, thread, err := a.loadMCPTarget(ctx, in.Target)
		if err != nil {
			return false, err
		}
		if thread.Thread.ToolOverrides == nil {
			return false, nil
		}
		if _, ok := thread.Thread.ToolOverrides.MCPServers[name]; !ok {
			return false, nil
		}
		next := &domain.ThreadToolOverrides{
			MCPServers: maps.Clone(thread.Thread.ToolOverrides.MCPServers),
			Skills:     maps.Clone(thread.Thread.ToolOverrides.Skills),
		}
		delete(next.MCPServers, name)
		if len(next.MCPServers) == 0 {
			next.MCPServers = nil
		}
		if len(next.MCPServers) == 0 && len(next.Skills) == 0 {
			next = nil
		}
		if _, err := a.engine.Threads.SetThreadToolOverrides(ctx, in.Target.ThreadID, next); err != nil {
			return false, err
		}
		return true, nil

	case domain.MCPScopeProject:
		removed := false
		removedURL := ""
		if _, err := a.engine.Projects.MutateProject(ctx, in.Target.ProjectID, func(p *domain.Project) error {
			ov, ok := p.MCPServerOverrides[name]
			if !ok {
				return nil
			}
			removed = true
			if ov.Transport != nil && ov.Transport.Type == "http" {
				removedURL = ov.Transport.URL
			}
			overrides := make(map[string]domain.MCPServerProjectOverride, len(p.MCPServerOverrides))
			maps.Copy(overrides, p.MCPServerOverrides)
			delete(overrides, name)
			p.MCPServerOverrides = overrides
			return nil
		}); err != nil {
			return false, err
		}
		if removed && removedURL != "" && a.secrets != nil {
			globalSrv, existsGlobal := a.Config().MCPServers[name]
			if !existsGlobal || globalSrv.Transport.Type != "http" || globalSrv.Transport.URL != removedURL {
				if err := a.secrets.DeleteMCPOAuthToken(name, removedURL); err != nil {
					return true, err
				}
			}
		}
		return removed, nil

	default:
		removed := false
		removedURL := ""
		if _, err := a.UpdateConfig(func(cfg *config.Config) error {
			prev, ok := cfg.MCPServers[name]
			if !ok {
				return nil
			}
			removed = true
			if prev.Transport.Type == "http" {
				removedURL = prev.Transport.URL
			}
			next := make(map[string]domain.MCPServerConfig, len(cfg.MCPServers))
			maps.Copy(next, cfg.MCPServers)
			delete(next, name)
			cfg.MCPServers = next
			return nil
		}); err != nil {
			return false, err
		}
		if removed && removedURL != "" && a.secrets != nil {
			if err := a.secrets.DeleteMCPOAuthToken(name, removedURL); err != nil {
				return true, err
			}
		}
		return removed, nil
	}
}

func (a *App) resolveSingleMCPServer(ctx context.Context, name string, target domain.MCPServerTarget) (domain.ResolvedMCPServer, *secrets.MCPServerResolutionError, error) {
	cfg, proj, thread, err := a.loadMCPTarget(ctx, target)
	if err != nil {
		return domain.ResolvedMCPServer{}, nil, err
	}
	effective := computeEffectiveMCPServers(cfg, proj, thread)
	entry, ok := effective[name]
	if !ok {
		return domain.ResolvedMCPServer{}, nil, fmt.Errorf("MCP server %q not found", name)
	}
	singleCfg := config.Config{
		MCPServers: map[string]domain.MCPServerConfig{
			name: {Enabled: true, Transport: entry.cfg.Transport},
		},
	}
	resolved := secrets.ResolveAgentTools(ctx, singleCfg, nil, nil, a.secrets)
	if len(resolved.Errors) > 0 {
		resErr := resolved.Errors[0]
		return domain.ResolvedMCPServer{}, &resErr, nil
	}
	if len(resolved.Servers) == 0 {
		return domain.ResolvedMCPServer{}, nil, fmt.Errorf("MCP server %q could not be resolved", name)
	}
	return resolved.Servers[0], nil, nil
}

func (a *App) TestMCPServer(ctx context.Context, in domain.MCPServerTestInput) (domain.MCPHealthStatus, error) {
	name, err := domain.ValidateMCPServerName(in.Name)
	if err != nil {
		return domain.MCPHealthStatus{}, err
	}
	timeout := defaultMCPProbeTimeout
	if in.TimeoutMs > 0 {
		timeout = time.Duration(in.TimeoutMs) * time.Millisecond
	}
	if timeout > maxMCPProbeTimeout {
		timeout = maxMCPProbeTimeout
	}

	started := time.Now().UTC()
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	srv, resErr, err := a.resolveSingleMCPServer(probeCtx, name, in.Target)
	if err != nil {
		return domain.MCPHealthStatus{}, err
	}
	if resErr != nil {
		return domain.MCPHealthStatus{
			OK:        false,
			CheckedAt: time.Now().UTC(),
			LatencyMs: time.Since(started).Milliseconds(),
			Error:     resErr.Error(),
		}, nil
	}

	var transport mcp.Transport
	switch srv.Type {
	case "stdio":
		cmd := exec.CommandContext(probeCtx, srv.Command, srv.Args...)
		proc.KillGroupOnCancel(cmd)
		if len(srv.Env) > 0 {
			env := slices.Clone(os.Environ())
			for _, k := range slices.Sorted(maps.Keys(srv.Env)) {
				env = append(env, k+"="+srv.Env[k])
			}
			cmd.Env = env
		}
		transport = &mcp.CommandTransport{
			Command:           cmd,
			TerminateDuration: 500 * time.Millisecond,
		}
	case "http":
		probeClient, err := a.mcpProbeHTTPClient(timeout, srv.URL, srv.Headers)
		if err != nil {
			return domain.MCPHealthStatus{
				OK:        false,
				CheckedAt: time.Now().UTC(),
				LatencyMs: time.Since(started).Milliseconds(),
				Error:     err.Error(),
			}, nil
		}
		transport = &mcp.StreamableClientTransport{
			Endpoint:   srv.URL,
			HTTPClient: probeClient,
			MaxRetries: -1,
		}
	default:
		return domain.MCPHealthStatus{
			OK:        false,
			CheckedAt: time.Now().UTC(),
			LatencyMs: time.Since(started).Milliseconds(),
			Error:     fmt.Sprintf("unsupported MCP transport %q", srv.Type),
		}, nil
	}

	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "xocode-probe", Version: "1.0.0"}, nil)
	session, err := mcpClient.Connect(probeCtx, transport, nil)
	if err != nil {
		return domain.MCPHealthStatus{
			OK:        false,
			CheckedAt: time.Now().UTC(),
			LatencyMs: time.Since(started).Milliseconds(),
			Error:     err.Error(),
		}, nil
	}
	defer session.Close()

	status := domain.MCPHealthStatus{
		OK:        true,
		CheckedAt: time.Now().UTC(),
		LatencyMs: time.Since(started).Milliseconds(),
	}
	if initRes := session.InitializeResult(); initRes != nil && initRes.ServerInfo != nil {
		status.ServerName = initRes.ServerInfo.Name
		status.ServerVersion = initRes.ServerInfo.Version
	}
	if toolsRes, err := session.ListTools(probeCtx, nil); err == nil && toolsRes != nil {
		status.ToolCount = len(toolsRes.Tools)
	}
	return status, nil
}

func newMCPHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	return &http.Client{
		Timeout:   15 * time.Second,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("stopped after 10 redirects")
			}
			prev := via[len(via)-1]
			scheme := strings.ToLower(req.URL.Scheme)
			if scheme != "http" && scheme != "https" {
				return fmt.Errorf("refusing redirect to unsupported scheme %q", req.URL.Scheme)
			}
			if strings.EqualFold(prev.URL.Scheme, "https") && scheme != "https" {
				return fmt.Errorf("refusing redirect downgrade from https to %s", req.URL.Scheme)
			}
			if !sameHTTPOrigin(prev.URL, req.URL) {
				req.Header.Del("Authorization")
				req.Header.Del("Cookie")
				req.Header.Del("Proxy-Authorization")
				if req.Method != http.MethodGet && req.Method != http.MethodHead {
					return fmt.Errorf("refusing cross-origin redirect from %s to %s", prev.URL.Host, req.URL.Host)
				}
			}
			return nil
		},
	}
}

func (a *App) mcpProbeHTTPClient(timeout time.Duration, endpoint string, headers map[string]string) (*http.Client, error) {
	originURL, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid MCP server URL %q: %w", endpoint, err)
	}
	baseTransport := http.DefaultTransport
	if a.mcpHTTP != nil && a.mcpHTTP.Transport != nil {
		baseTransport = a.mcpHTTP.Transport
	}
	headerNames := make([]string, 0, len(headers))
	for k := range headers {
		headerNames = append(headerNames, k)
	}
	return &http.Client{
		Timeout: timeout,
		Transport: mcpHeaderRoundTripper{
			base:    baseTransport,
			origin:  originURL,
			headers: maps.Clone(headers),
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("stopped after 10 redirects")
			}
			prev := via[len(via)-1]
			scheme := strings.ToLower(req.URL.Scheme)
			if scheme != "http" && scheme != "https" {
				return fmt.Errorf("refusing redirect to unsupported scheme %q", req.URL.Scheme)
			}
			if strings.EqualFold(prev.URL.Scheme, "https") && scheme != "https" {
				return fmt.Errorf("refusing redirect downgrade from https to %s", req.URL.Scheme)
			}
			if !sameHTTPOrigin(originURL, req.URL) {
				req.Header.Del("Authorization")
				req.Header.Del("Cookie")
				req.Header.Del("Proxy-Authorization")
				for _, name := range headerNames {
					req.Header.Del(name)
				}
				return fmt.Errorf("refusing cross-origin redirect from %s to %s", originURL.Host, req.URL.Host)
			}
			return nil
		},
	}, nil
}

func sameHTTPOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	if !strings.EqualFold(a.Scheme, b.Scheme) {
		return false
	}
	if !strings.EqualFold(a.Hostname(), b.Hostname()) {
		return false
	}
	return effectiveHTTPPort(a) == effectiveHTTPPort(b)
}

func effectiveHTTPPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}

type mcpHeaderRoundTripper struct {
	base    http.RoundTripper
	origin  *url.URL
	headers map[string]string
}

func (rt mcpHeaderRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if len(rt.headers) == 0 || !sameHTTPOrigin(rt.origin, req.URL) {
		return rt.base.RoundTrip(req)
	}
	cloned := req.Clone(req.Context())
	for k, v := range rt.headers {
		cloned.Header.Set(k, v)
	}
	return rt.base.RoundTrip(cloned)
}

func (a *App) lookupOAuthTargetServer(ctx context.Context, rawName string, target domain.MCPServerTarget) (string, effectiveMCPServer, error) {
	name, err := domain.ValidateMCPServerName(rawName)
	if err != nil {
		return "", effectiveMCPServer{}, err
	}
	cfg, proj, thread, err := a.loadMCPTarget(ctx, target)
	if err != nil {
		return "", effectiveMCPServer{}, err
	}
	effective := computeEffectiveMCPServers(cfg, proj, thread)
	entry, ok := effective[name]
	if !ok {
		return "", effectiveMCPServer{}, fmt.Errorf("MCP server %q not found", name)
	}
	if entry.cfg.Transport.Type != "http" || entry.cfg.Transport.OAuth == nil {
		return "", effectiveMCPServer{}, fmt.Errorf("MCP server %q does not have OAuth configured", name)
	}
	return name, entry, nil
}

func (a *App) GetMCPOAuthStatus(ctx context.Context, in domain.MCPOAuthStatusInput) (domain.MCPOAuthStatus, error) {
	name, err := domain.ValidateMCPServerName(in.Name)
	if err != nil {
		return domain.MCPOAuthStatus{}, err
	}
	cfg, proj, thread, err := a.loadMCPTarget(ctx, in.Target)
	if err != nil {
		return domain.MCPOAuthStatus{}, err
	}
	effective := computeEffectiveMCPServers(cfg, proj, thread)
	entry, ok := effective[name]
	if !ok {
		return domain.MCPOAuthStatus{}, fmt.Errorf("MCP server %q not found", name)
	}
	return a.secrets.MCPOAuthStatus(name, entry.cfg.Transport), nil
}

func (a *App) StartMCPOAuth(ctx context.Context, in domain.MCPOAuthStartInput) (domain.MCPOAuthStartResult, error) {
	name, entry, err := a.lookupOAuthTargetServer(ctx, in.Name, in.Target)
	if err != nil {
		return domain.MCPOAuthStartResult{}, err
	}
	redirectURI := strings.TrimSpace(in.RedirectURL)
	if redirectURI != "" {
		redirectURI, err = secrets.ValidateMCPOAuthURL(redirectURI)
		if err != nil {
			return domain.MCPOAuthStartResult{}, fmt.Errorf("invalid OAuth redirect URL: %w", err)
		}
	}
	meta, err := secrets.DiscoverMCPOAuthMetadata(ctx, a.mcpHTTP, entry.cfg.Transport.URL)
	if err != nil {
		return domain.MCPOAuthStartResult{}, err
	}
	verifier, challenge, err := secrets.GeneratePKCE()
	if err != nil {
		return domain.MCPOAuthStartResult{}, err
	}
	stateBytes := make([]byte, 16)
	if _, err := rand.Read(stateBytes); err != nil {
		return domain.MCPOAuthStartResult{}, err
	}
	state := hex.EncodeToString(stateBytes)
	flowID := "oauth_" + rand.Text()

	var ln net.Listener
	var srv *http.Server
	var callbackCh chan mcpOAuthCallbackResult
	if redirectURI == "" {
		callbackCh = make(chan mcpOAuthCallbackResult, 1)
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return domain.MCPOAuthStartResult{}, fmt.Errorf("listen for OAuth callback: %w", err)
		}
		redirectURI = fmt.Sprintf("http://%s/callback", ln.Addr().String())
		mux := http.NewServeMux()
		mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			res := mcpOAuthCallbackResult{
				code:  strings.TrimSpace(q.Get("code")),
				state: strings.TrimSpace(q.Get("state")),
				err:   cmp.Or(strings.TrimSpace(q.Get("error_description")), strings.TrimSpace(q.Get("error"))),
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			if subtle.ConstantTimeCompare([]byte(res.state), []byte(state)) != 1 {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprintf(w, "<html><body><h2>Authorization failed</h2><p>Invalid OAuth state. You can close this window and return to xocode.</p></body></html>")
				return
			}
			select {
			case callbackCh <- res:
			default:
			}
			if res.err != "" {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprintf(w, "<html><body><h2>Authorization failed</h2><p>You can close this window and return to xocode.</p></body></html>")
				return
			}
			fmt.Fprintf(w, "<html><body><h2>Authorization received</h2><p>You can close this window and return to xocode.</p></body></html>")
		})
		srv = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		go func() {
			_ = srv.Serve(ln)
		}()
	}

	flow := &pendingMCPOAuthFlow{
		id:           flowID,
		serverName:   name,
		serverURL:    entry.cfg.Transport.URL,
		target:       in.Target,
		oauthCfg:     entry.cfg.Transport.OAuth,
		meta:         meta,
		redirectURI:  redirectURI,
		state:        state,
		codeVerifier: verifier,
		srv:          srv,
		ln:           ln,
		callbackCh:   callbackCh,
		done:         make(chan struct{}),
	}
	registered := false
	defer func() {
		if !registered {
			flow.closeServer()
		}
	}()

	clientID := strings.TrimSpace(entry.cfg.Transport.OAuth.ClientID)
	if clientID == "" {
		clientID, err = secrets.RegisterMCPOAuthClient(ctx, a.mcpHTTP, meta.RegistrationEndpoint, redirectURI)
		if err != nil {
			return domain.MCPOAuthStartResult{}, err
		}
	}

	authURL, err := url.Parse(meta.AuthorizationEndpoint)
	if err != nil {
		return domain.MCPOAuthStartResult{}, fmt.Errorf("invalid authorization endpoint %q: %w", meta.AuthorizationEndpoint, err)
	}
	q := authURL.Query()
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	if len(in.Scopes) > 0 {
		q.Set("scope", strings.Join(in.Scopes, " "))
	}
	authURL.RawQuery = q.Encode()

	expiresAt := time.Now().UTC().Add(a.mcpOAuth.flowTTL())
	flow.clientID = clientID
	flow.expiresAt = expiresAt
	a.mcpOAuth.put(flow)
	registered = true

	instructions := fmt.Sprintf(
		"Open the authorization URL in a browser. Local callback: %s. For headless or remote sessions, paste the full redirected callback URL (or code=...&state=...) to complete login.",
		redirectURI,
	)
	if callbackCh == nil {
		instructions = fmt.Sprintf(
			"Open the authorization URL in a browser. Redirect URL: %s. Copy the full redirected callback URL and pass it with --code (or pass --code with --state) to complete login.",
			redirectURI,
		)
	}
	return domain.MCPOAuthStartResult{
		FlowID:           flowID,
		ServerName:       name,
		AuthorizationURL: authURL.String(),
		CallbackURL:      redirectURI,
		State:            state,
		Instructions:     instructions,
		ExpiresAt:        expiresAt,
	}, nil
}

type parsedOAuthCode struct {
	code          string
	state         string
	oauthErr      string
	fromURL       bool
	stateConflict bool
	hasInput      bool
}

func parseOAuthQueryValues(q url.Values, rawState string) parsedOAuthCode {
	state := rawState
	urlState := strings.TrimSpace(q.Get("state"))
	stateConflict := false
	if urlState != "" {
		if state != "" && subtle.ConstantTimeCompare([]byte(urlState), []byte(state)) != 1 {
			stateConflict = true
		} else {
			state = urlState
		}
	}
	return parsedOAuthCode{
		code:          strings.TrimSpace(q.Get("code")),
		state:         state,
		oauthErr:      cmp.Or(strings.TrimSpace(q.Get("error_description")), strings.TrimSpace(q.Get("error"))),
		fromURL:       true,
		stateConflict: stateConflict,
		hasInput:      true,
	}
}

func hasOAuthQueryFields(q url.Values) bool {
	return strings.TrimSpace(q.Get("code")) != "" ||
		strings.TrimSpace(q.Get("state")) != "" ||
		strings.TrimSpace(q.Get("error")) != "" ||
		strings.TrimSpace(q.Get("error_description")) != ""
}

func parseOAuthCodeInput(rawCode, rawState string) parsedOAuthCode {
	trimmed := strings.TrimSpace(rawCode)
	state := strings.TrimSpace(rawState)
	if trimmed == "" {
		return parsedOAuthCode{state: state}
	}
	if strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://") {
		if parsed, err := url.Parse(trimmed); err == nil {
			q := parsed.Query()
			if !hasOAuthQueryFields(q) && parsed.Fragment != "" {
				if fq, err := url.ParseQuery(strings.TrimPrefix(parsed.Fragment, "?")); err == nil && hasOAuthQueryFields(fq) {
					q = fq
				}
			}
			return parseOAuthQueryValues(q, state)
		}
	}
	if strings.HasPrefix(trimmed, "?") || strings.HasPrefix(trimmed, "#") || strings.Contains(trimmed, "=") {
		rawQuery := strings.TrimLeft(trimmed, "?#")
		if q, err := url.ParseQuery(rawQuery); err == nil && hasOAuthQueryFields(q) {
			return parseOAuthQueryValues(q, state)
		}
	}
	return parsedOAuthCode{
		code:     trimmed,
		state:    state,
		hasInput: true,
	}
}

func (a *App) CompleteMCPOAuth(ctx context.Context, in domain.MCPOAuthCompleteInput) (domain.MCPOAuthStatus, error) {
	parsed := parseOAuthCodeInput(in.Code, in.State)
	rawFlowID := strings.TrimSpace(in.FlowID)

	var flow *pendingMCPOAuthFlow
	var err error
	code := parsed.code
	state := parsed.state

	if !parsed.hasInput {
		flow, err = a.mcpOAuth.resolve(rawFlowID, state, false, false, false)
		if err != nil {
			return domain.MCPOAuthStatus{}, err
		}
		if time.Now().UTC().After(flow.expiresAt) {
			a.mcpOAuth.expire(flow.id, flow)
			return domain.MCPOAuthStatus{}, fmt.Errorf("OAuth flow expired; start login again")
		}
		if flow.callbackCh == nil {
			return domain.MCPOAuthStatus{}, fmt.Errorf("no local callback listener is running for custom redirect URL %q; pass the full callback URL or --code with --state", flow.redirectURI)
		}
		wait := defaultOAuthWaitTime
		if in.TimeoutMs > 0 {
			wait = time.Duration(in.TimeoutMs) * time.Millisecond
		}
		if wait > maxOAuthWaitTime {
			wait = maxOAuthWaitTime
		}
		waitCtx, cancel := context.WithTimeout(ctx, wait)
		defer cancel()
		select {
		case res := <-flow.callbackCh:
			taken, ok := a.mcpOAuth.take(flow.id)
			if !ok {
				return domain.MCPOAuthStatus{}, fmt.Errorf("OAuth flow %q not found or already completed", flow.id)
			}
			flow = taken
			defer flow.closeServer()
			if res.err != "" {
				return domain.MCPOAuthStatus{}, fmt.Errorf("OAuth authorization denied: %s", res.err)
			}
			code = res.code
			state = res.state
		case <-flow.done:
			return domain.MCPOAuthStatus{}, fmt.Errorf("OAuth flow %q expired, was canceled, or was completed elsewhere", flow.id)
		case <-waitCtx.Done():
			return domain.MCPOAuthStatus{}, fmt.Errorf("timed out waiting for OAuth callback: %w", waitCtx.Err())
		}
	} else {
		if code == "" && parsed.oauthErr == "" {
			if _, err := a.mcpOAuth.resolve(rawFlowID, state, true, parsed.stateConflict, false); err != nil {
				return domain.MCPOAuthStatus{}, err
			}
			return domain.MCPOAuthStatus{}, fmt.Errorf("OAuth authorization code is required; paste the full redirected callback URL or code with --state")
		}
		flow, err = a.mcpOAuth.resolve(rawFlowID, state, true, parsed.stateConflict, true)
		if err != nil {
			return domain.MCPOAuthStatus{}, err
		}
		defer flow.closeServer()
		if parsed.oauthErr != "" {
			return domain.MCPOAuthStatus{}, fmt.Errorf("OAuth authorization denied: %s", parsed.oauthErr)
		}
	}

	if code == "" {
		return domain.MCPOAuthStatus{}, fmt.Errorf("OAuth authorization code is required; paste the full redirected callback URL or code with --state")
	}
	if parsed.stateConflict || subtle.ConstantTimeCompare([]byte(state), []byte(flow.state)) != 1 {
		return domain.MCPOAuthStatus{}, fmt.Errorf("OAuth state mismatch: verify you pasted the full redirected callback URL or matching --state")
	}

	clientSecret, err := a.secrets.ResolveMCPOAuthClientSecret(ctx, flow.oauthCfg)
	if err != nil {
		return domain.MCPOAuthStatus{}, fmt.Errorf("resolve OAuth client secret: %w", err)
	}
	rec, err := secrets.ExchangeMCPOAuthCode(ctx, a.mcpHTTP, flow.meta, flow.clientID, clientSecret, code, flow.redirectURI, flow.codeVerifier)
	if err != nil {
		return domain.MCPOAuthStatus{}, err
	}
	if err := a.secrets.SaveMCPOAuthToken(flow.serverName, flow.serverURL, rec); err != nil {
		return domain.MCPOAuthStatus{}, err
	}
	return a.GetMCPOAuthStatus(ctx, domain.MCPOAuthStatusInput{
		Name:   flow.serverName,
		Target: flow.target,
	})
}

func (a *App) CancelMCPOAuth(_ context.Context, in domain.MCPOAuthCancelInput) (bool, error) {
	flowID := strings.TrimSpace(in.FlowID)
	if flowID == "" {
		return false, nil
	}
	flow, ok := a.mcpOAuth.take(flowID)
	if !ok {
		return false, nil
	}
	flow.closeServer()
	return true, nil
}

func (a *App) LogoutMCPOAuth(ctx context.Context, in domain.MCPOAuthLogoutInput) (domain.MCPOAuthStatus, error) {
	name, entry, err := a.lookupOAuthTargetServer(ctx, in.Name, in.Target)
	if err != nil {
		return domain.MCPOAuthStatus{}, err
	}
	if rec, ok, err := a.secrets.LoadMCPOAuthToken(name, entry.cfg.Transport.URL); err == nil && ok {
		clientSecret, _ := a.secrets.ResolveMCPOAuthClientSecret(ctx, entry.cfg.Transport.OAuth)
		_ = secrets.RevokeMCPOAuthToken(ctx, a.mcpHTTP, rec, entry.cfg.Transport.OAuth.ClientID, clientSecret)
	}
	if err := a.secrets.DeleteMCPOAuthToken(name, entry.cfg.Transport.URL); err != nil {
		return domain.MCPOAuthStatus{}, err
	}
	return a.secrets.MCPOAuthStatus(name, entry.cfg.Transport), nil
}
