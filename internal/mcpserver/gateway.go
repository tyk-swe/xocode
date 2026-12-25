package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/sync/singleflight"

	"github.com/tyk-swe/xocode/internal/domain"
)

const (
	gatewayPathPrefix         = "/mcp/gateway/"
	defaultToolCacheTTL       = 15 * time.Minute
	defaultIdleTimeout        = 10 * time.Minute
	defaultIdleSweepInterval  = 1 * time.Minute
	defaultUpstreamDialTimout = 30 * time.Second
)

type GatewayConfig struct {
	ToolCacheTTL      time.Duration
	IdleTimeout       time.Duration
	IdleSweepInterval time.Duration
	Clock             func() time.Time
	HTTPClient        *http.Client
}

type gatewayEntry struct {
	mu          sync.Mutex
	key         string
	fingerprint string
	server      domain.ResolvedMCPServer
	session     *mcp.ClientSession
	inFlight    int
	lastUsed    time.Time
	cachedTools []*mcp.Tool
	cachedAt    time.Time
	lastErr     string
}

type Gateway struct {
	oauth       *OAuthBroker
	cacheTTL    time.Duration
	idleTimeout time.Duration
	sweepEvery  time.Duration
	clock       func() time.Time
	httpClient  *http.Client

	refreshGroup singleflight.Group

	mu        sync.Mutex
	entries   map[string]*gatewayEntry
	stopSweep chan struct{}
	closed    bool
}

func NewGateway(oauth *OAuthBroker, cfg GatewayConfig) *Gateway {
	cacheTTL := cfg.ToolCacheTTL
	if cacheTTL <= 0 {
		cacheTTL = defaultToolCacheTTL
	}
	idleTimeout := cfg.IdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = defaultIdleTimeout
	}
	sweepEvery := cfg.IdleSweepInterval
	if sweepEvery <= 0 {
		sweepEvery = defaultIdleSweepInterval
	}
	clock := cfg.Clock
	if clock == nil {
		clock = time.Now
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 60 * time.Second}
	}
	g := &Gateway{
		oauth:       oauth,
		cacheTTL:    cacheTTL,
		idleTimeout: idleTimeout,
		sweepEvery:  sweepEvery,
		clock:       clock,
		httpClient:  httpClient,
		entries:     map[string]*gatewayEntry{},
		stopSweep:   make(chan struct{}),
	}
	go g.sweepLoop()
	return g
}

func (g *Gateway) now() time.Time {
	return g.clock()
}

func (g *Gateway) sweepLoop() {
	ticker := time.NewTicker(g.sweepEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			g.SweepIdle()
		case <-g.stopSweep:
			return
		}
	}
}

func (g *Gateway) SweepIdle() {
	now := g.now()
	g.mu.Lock()
	list := make([]*gatewayEntry, 0, len(g.entries))
	for _, entry := range g.entries {
		list = append(list, entry)
	}
	g.mu.Unlock()

	for _, entry := range list {
		entry.mu.Lock()
		if entry.session != nil && entry.server.Type == "stdio" && entry.inFlight == 0 && !entry.lastUsed.IsZero() && now.Sub(entry.lastUsed) >= g.idleTimeout {
			sess := entry.session
			entry.session = nil
			entry.mu.Unlock()
			_ = sess.Close()
			continue
		}
		entry.mu.Unlock()
	}
}

func (g *Gateway) Close() {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return
	}
	g.closed = true
	close(g.stopSweep)
	list := make([]*gatewayEntry, 0, len(g.entries))
	for _, entry := range g.entries {
		list = append(list, entry)
	}
	clear(g.entries)
	g.mu.Unlock()

	for _, entry := range list {
		entry.mu.Lock()
		sess := entry.session
		entry.session = nil
		entry.mu.Unlock()
		if sess != nil {
			_ = sess.Close()
		}
	}
}

func (g *Gateway) Invalidate(scopeKey string) {
	g.mu.Lock()
	entry, ok := g.entries[scopeKey]
	if ok {
		delete(g.entries, scopeKey)
	}
	g.mu.Unlock()
	if !ok {
		return
	}
	entry.mu.Lock()
	sess := entry.session
	entry.session = nil
	entry.cachedTools = nil
	entry.cachedAt = time.Time{}
	entry.mu.Unlock()
	if sess != nil {
		_ = sess.Close()
	}
}

func (g *Gateway) Status(scopeKey string) domain.MCPGatewayServerStatus {
	g.mu.Lock()
	entry, ok := g.entries[scopeKey]
	g.mu.Unlock()
	if !ok {
		return domain.MCPGatewayServerStatus{}
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	st := domain.MCPGatewayServerStatus{
		Running:     entry.session != nil,
		CachedTools: len(entry.cachedTools),
		LastError:   entry.lastErr,
	}
	if !entry.cachedAt.IsZero() {
		t := entry.cachedAt.UTC()
		st.CachedAt = &t
	}
	if !entry.lastUsed.IsZero() {
		t := entry.lastUsed.UTC()
		st.LastUsedAt = &t
	}
	return st
}

func serverKey(srv domain.ResolvedMCPServer) string {
	if strings.TrimSpace(srv.ScopeKey) != "" {
		return srv.ScopeKey
	}
	return "global:" + srv.Name
}

func serverFingerprint(srv domain.ResolvedMCPServer) string {
	raw, _ := json.Marshal(struct {
		Type       string                 `json:"type"`
		Command    string                 `json:"command,omitempty"`
		Args       []string               `json:"args,omitempty"`
		Env        map[string]string      `json:"env,omitempty"`
		URL        string                 `json:"url,omitempty"`
		Headers    map[string]string      `json:"headers,omitempty"`
		OAuth      *domain.MCPOAuthConfig `json:"oauth,omitempty"`
		StartEager bool                   `json:"startEager,omitempty"`
	}{
		Type:       srv.Type,
		Command:    srv.Command,
		Args:       srv.Args,
		Env:        srv.Env,
		URL:        srv.URL,
		Headers:    srv.Headers,
		OAuth:      srv.OAuth,
		StartEager: srv.StartEager,
	})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

func (g *Gateway) entryFor(srv domain.ResolvedMCPServer) *gatewayEntry {
	key := serverKey(srv)
	fp := serverFingerprint(srv)
	g.mu.Lock()
	entry, ok := g.entries[key]
	var staleSession *mcp.ClientSession
	if !ok {
		entry = &gatewayEntry{key: key, fingerprint: fp, server: srv}
		g.entries[key] = entry
	} else {
		entry.mu.Lock()
		if entry.fingerprint != fp {
			staleSession = entry.session
			entry.session = nil
			entry.cachedTools = nil
			entry.cachedAt = time.Time{}
			entry.lastErr = ""
			entry.fingerprint = fp
		}
		entry.server = srv
		entry.mu.Unlock()
	}
	g.mu.Unlock()
	if staleSession != nil {
		_ = staleSession.Close()
	}
	return entry
}

func (g *Gateway) EnsureStarted(ctx context.Context, srv domain.ResolvedMCPServer) error {
	entry := g.entryFor(srv)
	sess, err := g.ensureSession(ctx, entry)
	if err != nil {
		return err
	}
	tools, listErr := fetchTools(ctx, sess)
	if listErr == nil {
		entry.mu.Lock()
		entry.cachedTools = tools
		entry.cachedAt = g.now()
		entry.lastErr = ""
		entry.mu.Unlock()
	}
	return nil
}

func (g *Gateway) ListTools(ctx context.Context, srv domain.ResolvedMCPServer) ([]*mcp.Tool, error) {
	entry := g.entryFor(srv)
	now := g.now()

	entry.mu.Lock()
	hasCache := entry.cachedTools != nil
	age := now.Sub(entry.cachedAt)
	cached := slices.Clone(entry.cachedTools)
	entry.mu.Unlock()

	if hasCache && age < g.cacheTTL {
		if age >= (g.cacheTTL*3)/4 {
			go func() {
				bgCtx, cancel := context.WithTimeout(context.Background(), defaultUpstreamDialTimout)
				defer cancel()
				_, _ = g.refreshTools(bgCtx, entry)
			}()
		}
		return cached, nil
	}

	if hasCache {
		go func() {
			bgCtx, cancel := context.WithTimeout(context.Background(), defaultUpstreamDialTimout)
			defer cancel()
			_, _ = g.refreshTools(bgCtx, entry)
		}()
		return cached, nil
	}

	return g.refreshTools(ctx, entry)
}

func (g *Gateway) refreshTools(ctx context.Context, entry *gatewayEntry) ([]*mcp.Tool, error) {
	val, err, _ := g.refreshGroup.Do(entry.key, func() (any, error) {
		entry.mu.Lock()
		srv := entry.server
		existing := entry.session
		entry.mu.Unlock()

		var sess *mcp.ClientSession
		ephemeral := false
		if existing != nil {
			sess = existing
		} else {
			var dialErr error
			sess, dialErr = g.dial(ctx, entry.key, srv)
			if dialErr != nil {
				entry.mu.Lock()
				entry.lastErr = dialErr.Error()
				entry.mu.Unlock()
				return nil, dialErr
			}
			if srv.Type == "stdio" && !srv.StartEager {
				ephemeral = true
			} else {
				entry.mu.Lock()
				if entry.session == nil {
					entry.session = sess
					entry.lastUsed = g.now()
				} else {
					ephemeral = true
				}
				entry.mu.Unlock()
			}
		}
		if ephemeral {
			defer func() { _ = sess.Close() }()
		}

		tools, err := fetchTools(ctx, sess)
		if err != nil {
			entry.mu.Lock()
			entry.lastErr = err.Error()
			if !ephemeral && entry.session == sess {
				entry.session = nil
				_ = sess.Close()
			}
			entry.mu.Unlock()
			return nil, err
		}
		entry.mu.Lock()
		entry.cachedTools = tools
		entry.cachedAt = g.now()
		entry.lastErr = ""
		entry.mu.Unlock()
		return tools, nil
	})
	if err != nil {
		return nil, err
	}
	return slices.Clone(val.([]*mcp.Tool)), nil
}

func (g *Gateway) CallTool(ctx context.Context, srv domain.ResolvedMCPServer, name string, args any) (*mcp.CallToolResult, error) {
	entry := g.entryFor(srv)
	sess, err := g.acquireSession(ctx, entry)
	if err != nil {
		return nil, err
	}
	defer g.releaseSession(entry)

	res, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      name,
		Arguments: args,
	})
	if err != nil {
		entry.mu.Lock()
		entry.lastErr = err.Error()
		if entry.session == sess {
			entry.session = nil
			_ = sess.Close()
		}
		entry.mu.Unlock()
		return nil, err
	}
	entry.mu.Lock()
	entry.lastUsed = g.now()
	entry.lastErr = ""
	entry.mu.Unlock()
	return res, nil
}

func (g *Gateway) ensureSession(ctx context.Context, entry *gatewayEntry) (*mcp.ClientSession, error) {
	entry.mu.Lock()
	if entry.session != nil {
		sess := entry.session
		entry.lastUsed = g.now()
		entry.mu.Unlock()
		return sess, nil
	}
	srv := entry.server
	key := entry.key
	entry.mu.Unlock()

	sess, err := g.dial(ctx, key, srv)
	if err != nil {
		entry.mu.Lock()
		entry.lastErr = err.Error()
		entry.mu.Unlock()
		return nil, err
	}
	entry.mu.Lock()
	if entry.session != nil {
		existing := entry.session
		entry.lastUsed = g.now()
		entry.mu.Unlock()
		_ = sess.Close()
		return existing, nil
	}
	entry.session = sess
	entry.lastUsed = g.now()
	entry.lastErr = ""
	entry.mu.Unlock()
	return sess, nil
}

func (g *Gateway) acquireSession(ctx context.Context, entry *gatewayEntry) (*mcp.ClientSession, error) {
	sess, err := g.ensureSession(ctx, entry)
	if err != nil {
		return nil, err
	}
	entry.mu.Lock()
	entry.inFlight++
	entry.lastUsed = g.now()
	entry.mu.Unlock()
	return sess, nil
}

func (g *Gateway) releaseSession(entry *gatewayEntry) {
	entry.mu.Lock()
	if entry.inFlight > 0 {
		entry.inFlight--
	}
	entry.lastUsed = g.now()
	entry.mu.Unlock()
}

func (g *Gateway) dial(ctx context.Context, key string, srv domain.ResolvedMCPServer) (*mcp.ClientSession, error) {
	client := mcp.NewClient(implementation, nil)
	switch srv.Type {
	case "stdio":
		if strings.TrimSpace(srv.Command) == "" {
			return nil, fmt.Errorf("MCP server %q has empty command", srv.Name)
		}
		cmd := exec.Command(srv.Command, srv.Args...)
		if len(srv.Env) > 0 {
			env := os.Environ()
			for _, k := range slices.Sorted(maps.Keys(srv.Env)) {
				env = append(env, k+"="+srv.Env[k])
			}
			cmd.Env = env
		}
		sess, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
		if err != nil {
			return nil, fmt.Errorf("start stdio MCP server %q: %w", srv.Name, err)
		}
		return sess, nil

	case "http":
		if strings.TrimSpace(srv.URL) == "" {
			return nil, fmt.Errorf("MCP server %q has empty URL", srv.Name)
		}
		baseTransport := g.httpClient.Transport
		if baseTransport == nil {
			baseTransport = http.DefaultTransport
		}
		rt := &gatewayHTTPTransport{
			base:    baseTransport,
			headers: maps.Clone(srv.Headers),
			oauth:   g.oauth,
			key:     key,
			srv:     srv,
		}
		sess, err := client.Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint:             srv.URL,
			HTTPClient:           &http.Client{Transport: rt, Timeout: g.httpClient.Timeout},
			DisableStandaloneSSE: true,
		}, nil)
		if err != nil {
			return nil, fmt.Errorf("connect HTTP MCP server %q: %w", srv.Name, err)
		}
		return sess, nil

	default:
		return nil, fmt.Errorf("unsupported MCP transport %q for server %q", srv.Type, srv.Name)
	}
}

func fetchTools(ctx context.Context, sess *mcp.ClientSession) ([]*mcp.Tool, error) {
	var tools []*mcp.Tool
	for tool, err := range sess.Tools(ctx, nil) {
		if err != nil {
			return nil, err
		}
		cp := *tool
		tools = append(tools, &cp)
	}
	return tools, nil
}

type gatewayHTTPTransport struct {
	base    http.RoundTripper
	headers map[string]string
	oauth   *OAuthBroker
	key     string
	srv     domain.ResolvedMCPServer
}

func (t *gatewayHTTPTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	signed := req.Clone(req.Context())
	for k, v := range t.headers {
		signed.Header.Set(k, v)
	}
	useOAuth := t.oauth != nil && t.srv.OAuth != nil
	if useOAuth {
		tok, err := t.oauth.AccessToken(req.Context(), t.key, t.srv, false)
		if err != nil {
			return nil, err
		}
		signed.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := t.base.RoundTrip(signed)
	if err != nil || !useOAuth || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	_ = resp.Body.Close()
	refreshed, refreshErr := t.oauth.AccessToken(req.Context(), t.key, t.srv, true)
	if refreshErr != nil {
		return nil, refreshErr
	}
	retry := req.Clone(req.Context())
	if req.GetBody != nil {
		body, bodyErr := req.GetBody()
		if bodyErr != nil {
			return nil, bodyErr
		}
		retry.Body = body
	}
	for k, v := range t.headers {
		retry.Header.Set(k, v)
	}
	retry.Header.Set("Authorization", "Bearer "+refreshed)
	return t.base.RoundTrip(retry)
}

func (g *Gateway) HTTPHandler() http.Handler {
	return mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		scope, ok := r.Context().Value(callerKey{}).(InvocationScope)
		if !ok {
			return nil
		}
		name := strings.TrimSpace(strings.TrimPrefix(r.URL.Path, gatewayPathPrefix))
		srv, granted := scope.ResolvedServers[name]
		if !granted {
			return nil
		}
		target := readRPCTarget(r)
		return g.newProxyServer(r.Context(), srv, target)
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
}

func (g *Gateway) newProxyServer(ctx context.Context, srv domain.ResolvedMCPServer, target rpcTarget) *mcp.Server {
	proxy := mcp.NewServer(&mcp.Implementation{Name: srv.Name, Version: "1"}, nil)
	handler := func(callCtx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		res, err := g.CallTool(callCtx, srv, req.Params.Name, req.Params.Arguments)
		if err != nil {
			return errorToolResult(failf(ErrCodeOrchestrationError, "MCP server %q tool %q failed: %v", srv.Name, req.Params.Name, err)), nil
		}
		return res, nil
	}

	if called := target.calledTool(); called != "" {
		proxy.AddTool(&mcp.Tool{
			Name:        called,
			InputSchema: map[string]any{"type": "object", "additionalProperties": true},
		}, handler)
		return proxy
	}

	if target.listing() {
		tools, err := g.ListTools(ctx, srv)
		if err != nil {
			return proxy
		}
		for _, tool := range tools {
			cp := *tool
			proxy.AddTool(&cp, handler)
		}
		return proxy
	}

	return proxy
}
