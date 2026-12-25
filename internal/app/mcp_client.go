package app

import (
	"cmp"
	"context"
	"crypto/rand"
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
	srv          *http.Server
	ln           net.Listener
	callbackCh   chan mcpOAuthCallbackResult
	closeOnce    sync.Once
}

func (f *pendingMCPOAuthFlow) closeServer() {
	f.closeOnce.Do(func() {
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

type mcpOAuthManager struct {
	mu    sync.Mutex
	flows map[string]*pendingMCPOAuthFlow
}

func newMCPOAuthManager() *mcpOAuthManager {
	return &mcpOAuthManager{flows: make(map[string]*pendingMCPOAuthFlow)}
}

func (m *mcpOAuthManager) put(flow *pendingMCPOAuthFlow) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UTC()
	for id, existing := range m.flows {
		if now.After(existing.expiresAt) {
			existing.closeServer()
			delete(m.flows, id)
		}
	}
	m.flows[flow.id] = flow
}

func (m *mcpOAuthManager) take(id string) (*pendingMCPOAuthFlow, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	flow, ok := m.flows[id]
	if ok {
		delete(m.flows, id)
	}
	return flow, ok
}

func (m *mcpOAuthManager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, flow := range m.flows {
		flow.closeServer()
		delete(m.flows, id)
	}
}

type effectiveMCPServer struct {
	name         string
	cfg          domain.MCPServerConfig
	definedIn    domain.MCPScope
	overriddenIn []domain.MCPScope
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
		}
	}
	if proj != nil {
		for name, ov := range proj.MCPServerOverrides {
			entry, exists := out[name]
			if ov.Transport != nil {
				defined := domain.MCPScopeProject
				var overrides []domain.MCPScope
				if exists {
					defined = entry.definedIn
					overrides = append(overrides, domain.MCPScopeProject)
				}
				out[name] = effectiveMCPServer{
					name:         name,
					cfg:          domain.MCPServerConfig{Enabled: ov.Enabled, Transport: *ov.Transport},
					definedIn:    defined,
					overriddenIn: overrides,
				}
			} else if exists {
				entry.cfg.Enabled = ov.Enabled
				entry.overriddenIn = append(entry.overriddenIn, domain.MCPScopeProject)
				out[name] = entry
			}
		}
	}
	if thread != nil && thread.Thread.ToolOverrides != nil {
		for name, enabled := range thread.Thread.ToolOverrides.MCPServers {
			if entry, ok := out[name]; ok {
				entry.cfg.Enabled = enabled
				entry.overriddenIn = append(entry.overriddenIn, domain.MCPScopeThread)
				out[name] = entry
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
		if _, err := a.engine.Projects.MutateProject(ctx, in.Target.ProjectID, func(p *domain.Project) error {
			if _, ok := p.MCPServerOverrides[name]; !ok {
				return nil
			}
			removed = true
			overrides := make(map[string]domain.MCPServerProjectOverride, len(p.MCPServerOverrides))
			maps.Copy(overrides, p.MCPServerOverrides)
			delete(overrides, name)
			p.MCPServerOverrides = overrides
			return nil
		}); err != nil {
			return false, err
		}
		return removed, nil

	default:
		removed := false
		if _, err := a.UpdateConfig(func(cfg *config.Config) error {
			if _, ok := cfg.MCPServers[name]; !ok {
				return nil
			}
			removed = true
			next := make(map[string]domain.MCPServerConfig, len(cfg.MCPServers))
			maps.Copy(next, cfg.MCPServers)
			delete(next, name)
			cfg.MCPServers = next
			return nil
		}); err != nil {
			return false, err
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
		if len(srv.Env) > 0 {
			env := slices.Clone(os.Environ())
			for _, k := range slices.Sorted(maps.Keys(srv.Env)) {
				env = append(env, k+"="+srv.Env[k])
			}
			cmd.Env = env
		}
		transport = &mcp.CommandTransport{Command: cmd}
	case "http":
		baseTransport := http.DefaultTransport
		if a.http != nil && a.http.Transport != nil {
			baseTransport = a.http.Transport
		}
		probeClient := &http.Client{
			Timeout: timeout,
			Transport: mcpHeaderRoundTripper{
				base:    baseTransport,
				headers: srv.Headers,
			},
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

type mcpHeaderRoundTripper struct {
	base    http.RoundTripper
	headers map[string]string
}

func (rt mcpHeaderRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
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
	meta, err := secrets.DiscoverMCPOAuthMetadata(ctx, a.http, entry.cfg.Transport.URL)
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

	redirectURI := strings.TrimSpace(in.RedirectURL)
	var ln net.Listener
	var srv *http.Server
	callbackCh := make(chan mcpOAuthCallbackResult, 1)
	if redirectURI == "" {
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
			select {
			case callbackCh <- res:
			default:
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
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

	clientID := strings.TrimSpace(entry.cfg.Transport.OAuth.ClientID)
	if clientID == "" {
		clientID, err = secrets.RegisterMCPOAuthClient(ctx, a.http, meta.RegistrationEndpoint, redirectURI)
		if err != nil {
			if ln != nil {
				_ = ln.Close()
			}
			return domain.MCPOAuthStartResult{}, err
		}
	}

	authURL, err := url.Parse(meta.AuthorizationEndpoint)
	if err != nil {
		if ln != nil {
			_ = ln.Close()
		}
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

	expiresAt := time.Now().UTC().Add(defaultMCPOAuthTTL)
	flow := &pendingMCPOAuthFlow{
		id:           flowID,
		serverName:   name,
		serverURL:    entry.cfg.Transport.URL,
		target:       in.Target,
		clientID:     clientID,
		oauthCfg:     entry.cfg.Transport.OAuth,
		meta:         meta,
		redirectURI:  redirectURI,
		state:        state,
		codeVerifier: verifier,
		expiresAt:    expiresAt,
		srv:          srv,
		ln:           ln,
		callbackCh:   callbackCh,
	}
	a.mcpOAuth.put(flow)

	instructions := fmt.Sprintf(
		"Open the authorization URL in a browser. Local callback: %s. For headless or remote sessions, copy the authorization code or redirected callback URL and paste it to complete login.",
		redirectURI,
	)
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

func parseOAuthCodeInput(rawCode, rawState string) (code, state string) {
	trimmed := strings.TrimSpace(rawCode)
	state = strings.TrimSpace(rawState)
	if strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://") {
		if parsed, err := url.Parse(trimmed); err == nil {
			if c := strings.TrimSpace(parsed.Query().Get("code")); c != "" {
				code = c
			}
			if s := strings.TrimSpace(parsed.Query().Get("state")); s != "" && state == "" {
				state = s
			}
			return code, state
		}
	}
	return trimmed, state
}

func (a *App) CompleteMCPOAuth(ctx context.Context, in domain.MCPOAuthCompleteInput) (domain.MCPOAuthStatus, error) {
	flow, ok := a.mcpOAuth.take(strings.TrimSpace(in.FlowID))
	if !ok {
		return domain.MCPOAuthStatus{}, fmt.Errorf("OAuth flow %q not found or already completed", in.FlowID)
	}
	defer flow.closeServer()

	if time.Now().UTC().After(flow.expiresAt) {
		return domain.MCPOAuthStatus{}, fmt.Errorf("OAuth flow expired; start login again")
	}

	code, state := parseOAuthCodeInput(in.Code, in.State)
	if code == "" {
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
			if res.err != "" {
				return domain.MCPOAuthStatus{}, fmt.Errorf("OAuth authorization denied: %s", res.err)
			}
			code = res.code
			state = res.state
		case <-waitCtx.Done():
			return domain.MCPOAuthStatus{}, fmt.Errorf("timed out waiting for OAuth callback: %w", waitCtx.Err())
		}
	}

	if code == "" {
		return domain.MCPOAuthStatus{}, fmt.Errorf("OAuth authorization code is required")
	}
	if state != "" && state != flow.state {
		return domain.MCPOAuthStatus{}, fmt.Errorf("OAuth state mismatch")
	}

	clientSecret, err := a.secrets.ResolveMCPOAuthClientSecret(ctx, flow.oauthCfg)
	if err != nil {
		return domain.MCPOAuthStatus{}, fmt.Errorf("resolve OAuth client secret: %w", err)
	}
	rec, err := secrets.ExchangeMCPOAuthCode(ctx, a.http, flow.meta, flow.clientID, clientSecret, code, flow.redirectURI, flow.codeVerifier)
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

func (a *App) LogoutMCPOAuth(ctx context.Context, in domain.MCPOAuthLogoutInput) (domain.MCPOAuthStatus, error) {
	name, entry, err := a.lookupOAuthTargetServer(ctx, in.Name, in.Target)
	if err != nil {
		return domain.MCPOAuthStatus{}, err
	}
	if rec, ok, err := a.secrets.LoadMCPOAuthToken(name, entry.cfg.Transport.URL); err == nil && ok {
		clientSecret, _ := a.secrets.ResolveMCPOAuthClientSecret(ctx, entry.cfg.Transport.OAuth)
		_ = secrets.RevokeMCPOAuthToken(ctx, a.http, rec, entry.cfg.Transport.OAuth.ClientID, clientSecret)
	}
	if err := a.secrets.DeleteMCPOAuthToken(name, entry.cfg.Transport.URL); err != nil {
		return domain.MCPOAuthStatus{}, err
	}
	return a.secrets.MCPOAuthStatus(name, entry.cfg.Transport), nil
}
