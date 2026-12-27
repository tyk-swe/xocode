package mcpserver

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/sync/singleflight"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/secrets"
	"github.com/tyk-swe/xocode/internal/store"
)

const (
	endpointPath       = "/mcp"
	uploadPathPrefix   = "/attachments/upload/"
	readHeaderTimeout  = 10 * time.Second
	instanceDirPrefix  = "mcp-pid-"
	maxUploadBytes     = domain.MaxFileAttachmentBytes
	completedUploadTTL = 30 * time.Minute
	uploadSweepPeriod  = time.Minute
)

type Config struct {
	RunDir             string
	Bridge             []string
	CompletedUploadTTL time.Duration
	UploadSweepPeriod  time.Duration
	ExternalAddr       string
	AllowLocalWebhooks bool
	EventLeaseDuration time.Duration
	WebhookHTTPClient  *http.Client
	HookClock          func() time.Time
}

type callerKey struct{}

type uploadStore struct {
	mu           sync.Mutex
	baseURL      string
	configDir    string
	items        map[string]pendingUpload
	revoked      map[domain.ProviderSessionID]time.Time
	completedTTL time.Duration
	clock        func() time.Time
}

func newUploadStore() *uploadStore {
	return &uploadStore{
		items:        map[string]pendingUpload{},
		revoked:      map[domain.ProviderSessionID]time.Time{},
		completedTTL: completedUploadTTL,
		clock:        time.Now,
	}
}

func (u *uploadStore) now() time.Time {
	if u.clock != nil {
		return u.clock()
	}
	return time.Now()
}

func (u *uploadStore) completedExpiry(now time.Time) time.Time {
	ttl := u.completedTTL
	if ttl <= 0 {
		ttl = completedUploadTTL
	}
	return now.Add(ttl)
}

func (u *uploadStore) pruneLocked(now time.Time) []pendingUpload {
	var expired []pendingUpload
	for id, item := range u.items {
		if !item.ExpiresAt.After(now) {
			expired = append(expired, item)
			delete(u.items, id)
		}
	}
	for sess, until := range u.revoked {
		if !until.After(now) {
			delete(u.revoked, sess)
		}
	}
	return expired
}

func (u *uploadStore) pruneExpired() {
	u.mu.Lock()
	expired := u.pruneLocked(u.now())
	u.mu.Unlock()
	for _, up := range expired {
		up.remove()
	}
}

func (u *uploadStore) configure(baseURL, configDir string) {
	u.mu.Lock()
	u.baseURL = baseURL
	u.configDir = configDir
	u.mu.Unlock()
}

func (u *uploadStore) clear() {
	u.mu.Lock()
	u.baseURL = ""
	u.configDir = ""
	removed := make([]pendingUpload, 0, len(u.items))
	for _, item := range u.items {
		removed = append(removed, item)
	}
	clear(u.items)
	clear(u.revoked)
	u.mu.Unlock()
	for _, up := range removed {
		up.remove()
	}
}

func (u *uploadStore) prepare(token string, up pendingUpload) (string, bool) {
	u.mu.Lock()
	if u.baseURL == "" {
		u.mu.Unlock()
		return "", false
	}
	expired := u.pruneLocked(u.now())
	u.items[token] = up
	baseURL := u.baseURL
	u.mu.Unlock()
	for _, item := range expired {
		item.remove()
	}
	return baseURL, true
}

func (u *uploadStore) restore(up pendingUpload) {
	now := u.now()
	u.mu.Lock()
	expired := u.pruneLocked(now)
	_, sessionRevoked := u.revoked[up.SessionID]
	keep := u.baseURL != "" && up.ExpiresAt.After(now) && !(up.SessionID != "" && sessionRevoked)
	if keep {
		u.items[up.ID] = up
	}
	u.mu.Unlock()
	for _, item := range expired {
		item.remove()
	}
	if !keep {
		up.remove()
	}
}

func (u *uploadStore) destination(token string) (string, string, bool) {
	now := u.now()
	u.mu.Lock()
	expired := u.pruneLocked(now)
	up, ok := u.items[token]
	configDir := u.configDir
	ready := ok && up.Path == "" && configDir != "" && up.ExpiresAt.After(now)
	u.mu.Unlock()
	for _, item := range expired {
		item.remove()
	}
	return configDir, up.Name, ready
}

func (u *uploadStore) attachFile(token, path string, size int64) bool {
	now := u.now()
	u.mu.Lock()
	expired := u.pruneLocked(now)
	up, ok := u.items[token]
	attached := false
	if ok && up.Path == "" && up.ExpiresAt.After(now) &&
		(up.SizeBytes == 0 || up.SizeBytes == size) &&
		(up.Type != domain.AttachmentKindImage || size <= domain.MaxImageAttachmentBytes) {
		up.Path = path
		up.ExpiresAt = u.completedExpiry(now)
		u.items[token] = up
		attached = true
	}
	u.mu.Unlock()
	for _, item := range expired {
		item.remove()
	}
	return attached
}

func (u *uploadStore) claim(owner domain.ThreadID, ids []string) ([]pendingUpload, error) {
	now := u.now()
	u.mu.Lock()
	expired := u.pruneLocked(now)
	pending := make([]pendingUpload, len(ids))
	for i, id := range ids {
		up, ok := u.items[id]
		if !ok || up.Owner != owner || up.Path == "" || !up.ExpiresAt.After(now) {
			u.mu.Unlock()
			for _, item := range expired {
				item.remove()
			}
			return nil, failf(ErrCodeInvalidRequest, "attachment %q is not ready in this thread", id)
		}
		pending[i] = up
	}
	for _, id := range ids {
		delete(u.items, id)
	}
	u.mu.Unlock()
	for _, item := range expired {
		item.remove()
	}
	return pending, nil
}

func (u *uploadStore) discard(owner domain.ThreadID, id string) bool {
	u.mu.Lock()
	up, ok := u.items[id]
	if !ok || up.Owner != owner {
		u.mu.Unlock()
		return false
	}
	delete(u.items, id)
	u.mu.Unlock()
	up.remove()
	return true
}

func (u *uploadStore) revokeSession(session domain.ProviderSessionID) {
	if session == "" {
		return
	}
	now := u.now()
	u.mu.Lock()
	u.revoked[session] = u.completedExpiry(now)
	var removed []pendingUpload
	for id, item := range u.items {
		if item.SessionID == session {
			removed = append(removed, item)
			delete(u.items, id)
		}
	}
	u.mu.Unlock()
	for _, up := range removed {
		up.remove()
	}
}

func (up pendingUpload) remove() {
	if up.Path != "" {
		_ = os.RemoveAll(filepath.Dir(up.Path))
	}
}

type Server struct {
	scratch   singleflight.Group
	cfg       Config
	exposure  *exposureTracker
	uploads   *uploadStore
	hooks     *hookStore
	approvals *sessionApprovalCache
	catalog   atomic.Pointer[toolCatalog]

	mu          sync.Mutex
	url         string
	externalURL string
	configDir   string
	http        *http.Server
	external    *http.Server
	events      *eventHub
	backend     Backend
	callers     map[[sha256.Size]byte]InvocationScope
	seenNotices map[domain.ProviderSessionID]map[string]struct{}
	stopSweep   chan struct{}
}

func New(cfg Config) *Server {
	uploads := newUploadStore()
	if cfg.CompletedUploadTTL > 0 {
		uploads.completedTTL = cfg.CompletedUploadTTL
	}
	return &Server{
		cfg:         cfg,
		exposure:    newExposureTracker(),
		uploads:     uploads,
		hooks:       newHookStore(cfg.HookClock),
		approvals:   newSessionApprovalCache(),
		callers:     map[[sha256.Size]byte]InvocationScope{},
		seenNotices: map[domain.ProviderSessionID]map[string]struct{}{},
	}
}

func (s *Server) sharedCatalog() (*toolCatalog, error) {
	if catalog := s.catalog.Load(); catalog != nil {
		return catalog, nil
	}
	contracts, err := toolContracts()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if catalog := s.catalog.Load(); catalog != nil {
		return catalog, nil
	}
	catalog := newToolCatalog(contracts)
	s.catalog.Store(catalog)
	return catalog, nil
}

func (s *Server) Serve(backend Backend) error {
	catalog, err := s.sharedCatalog()
	if err != nil {
		return err
	}
	configDir, err := prepareToolConfigDir(s.cfg.RunDir)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = os.RemoveAll(configDir)
		return fmt.Errorf("agent tool server: listen: %w", err)
	}
	baseURL := "http://" + listener.Addr().String()
	s.uploads.configure(baseURL, configDir)
	var wfStore *store.WorkflowStore
	if backend.Store != nil {
		wfStore = backend.Store.Workflows()
	}
	s.hooks.configure(baseURL, wfStore)

	internalMCP := newSharedToolServer(backend, catalog, s.exposure, s.uploads, s.hooks, s.approvals, false)
	internalTools := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		if _, ok := r.Context().Value(callerKey{}).(InvocationScope); !ok {
			return nil
		}
		return internalMCP
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})

	sameOrigin := http.NewCrossOriginProtection()
	mux := http.NewServeMux()
	mux.Handle(endpointPath, sameOrigin.Handler(s.authenticated(internalTools)))
	mux.Handle(uploadPathPrefix, sameOrigin.Handler(http.HandlerFunc(s.handleUpload)))
	mux.Handle("POST "+hookPathPrefix+"{token}", sameOrigin.Handler(hookEndpoint{backend: backend, hooks: s.hooks}))
	server := &http.Server{Handler: mux, ReadHeaderTimeout: readHeaderTimeout}

	var externalServer *http.Server
	var externalListener net.Listener
	var externalURL string
	var hub *eventHub
	if addr := strings.TrimSpace(s.cfg.ExternalAddr); addr != "" {
		externalListener, err = net.Listen("tcp", addr)
		if err != nil {
			_ = listener.Close()
			_ = os.RemoveAll(configDir)
			return fmt.Errorf("external MCP server: listen %s: %w", addr, err)
		}
		externalURL = formatExternalEndpointURL(externalListener.Addr())
		hub = newEventHub(backend, s.cfg.EventLeaseDuration, s.cfg.AllowLocalWebhooks, s.cfg.WebhookHTTPClient)
		hub.start()

		externalMCP := newSharedToolServer(backend, catalog, s.exposure, s.uploads, s.hooks, s.approvals, true)
		externalTools := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
			if _, ok := r.Context().Value(callerKey{}).(InvocationScope); !ok {
				return nil
			}
			return externalMCP
		}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})

		extMux := http.NewServeMux()
		extMux.Handle(endpointPath, sameOrigin.Handler(s.authenticatedExternal(externalTools)))
		extMux.Handle("POST "+eventsSubscriptionsPath, sameOrigin.Handler(s.authenticatedExternal(http.HandlerFunc(hub.handleCreateSubscription))))
		extMux.Handle("POST "+eventsSubscriptionsPath+"/{id}/renew", sameOrigin.Handler(s.authenticatedExternal(http.HandlerFunc(hub.handleRenewSubscription))))
		extMux.Handle("DELETE "+eventsSubscriptionsPath+"/{id}", sameOrigin.Handler(s.authenticatedExternal(http.HandlerFunc(hub.handleDeleteSubscription))))
		extMux.Handle("GET "+eventsSubscriptionsPath+"/{id}/poll", sameOrigin.Handler(s.authenticatedExternal(http.HandlerFunc(hub.handlePollSubscription))))
		extMux.Handle("GET "+eventsSubscriptionsPath+"/{id}/stream", sameOrigin.Handler(s.authenticatedExternal(http.HandlerFunc(hub.handleStreamSubscription))))
		externalServer = &http.Server{Handler: extMux, ReadHeaderTimeout: readHeaderTimeout}
	}

	stopSweep := make(chan struct{})
	s.mu.Lock()
	s.http = server
	s.external = externalServer
	s.events = hub
	s.url = baseURL + endpointPath
	s.externalURL = externalURL
	s.configDir = configDir
	s.backend = backend
	s.stopSweep = stopSweep
	s.mu.Unlock()

	sweepPeriod := s.cfg.UploadSweepPeriod
	if sweepPeriod <= 0 {
		sweepPeriod = uploadSweepPeriod
	}
	go func() {
		ticker := time.NewTicker(sweepPeriod)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				s.uploads.pruneExpired()
			case <-stopSweep:
				return
			}
		}
	}()
	go func() { _ = server.Serve(listener) }()
	if externalServer != nil && externalListener != nil {
		go func() { _ = externalServer.Serve(externalListener) }()
	}
	return nil
}

func formatExternalEndpointURL(addr net.Addr) string {
	host, port, err := net.SplitHostPort(addr.String())
	if err != nil {
		return "http://" + addr.String() + endpointPath
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return "http://" + net.JoinHostPort(host, port) + endpointPath
}

func (s *Server) ExternalURL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.externalURL
}

func (s *Server) RevokeExternalToken(ctx context.Context, id domain.ExternalMCPTokenID) (bool, error) {
	s.mu.Lock()
	backend := s.backend
	hub := s.events
	s.mu.Unlock()
	if backend.Store == nil {
		return false, fmt.Errorf("external MCP token store is unavailable")
	}
	revoked, err := backend.Store.MCPTokens().Revoke(ctx, id, time.Now().UTC())
	if err != nil {
		return false, err
	}
	if hub != nil {
		hub.revokeToken(id)
	}
	return revoked, nil
}

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	token := strings.TrimPrefix(r.URL.Path, uploadPathPrefix)
	configDir, name, ok := s.uploads.destination(token)
	if !ok {
		http.Error(w, "unknown or consumed upload token", http.StatusNotFound)
		return
	}
	dir, err := os.MkdirTemp(configDir, "upload-*")
	if err != nil {
		http.Error(w, "failed to create upload directory", http.StatusInternalServerError)
		return
	}
	path := filepath.Join(dir, name)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		_ = os.RemoveAll(dir)
		http.Error(w, "failed to create upload", http.StatusBadRequest)
		return
	}
	n, err := io.Copy(file, io.LimitReader(r.Body, maxUploadBytes+1))
	closeErr := file.Close()
	if err != nil || closeErr != nil || n == 0 || n > maxUploadBytes || !s.uploads.attachFile(token, path, n) {
		_ = os.RemoveAll(dir)
		http.Error(w, "empty, wrong size, duplicate or oversized upload", http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"uploaded":true}`))
}

func prepareToolConfigDir(dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("agent tool server: create %s: %w", dir, err)
	}
	staleLegacy, err := filepath.Glob(filepath.Join(dir, provider.ToolConfigPattern))
	if err != nil {
		return "", fmt.Errorf("agent tool server: list %s: %w", dir, err)
	}
	for _, path := range staleLegacy {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("agent tool server: remove %s: %w", path, err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", fmt.Errorf("agent tool server: read %s: %w", dir, err)
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), instanceDirPrefix) {
			continue
		}
		rest := strings.TrimPrefix(entry.Name(), instanceDirPrefix)
		pidStr, _, _ := strings.Cut(rest, "-")
		pid, parseErr := strconv.Atoi(pidStr)
		if parseErr != nil || !processAlive(pid) {
			_ = os.RemoveAll(filepath.Join(dir, entry.Name()))
		}
	}
	instanceDir, err := os.MkdirTemp(dir, fmt.Sprintf("%s%d-", instanceDirPrefix, os.Getpid()))
	if err != nil {
		return "", fmt.Errorf("agent tool server: create instance dir in %s: %w", dir, err)
	}
	return instanceDir, nil
}

func (s *Server) Grant(req orchestrator.ToolGrantRequest) (provider.ToolServer, bool) {
	s.mu.Lock()
	url := s.url
	configDir := s.configDir
	backend := s.backend
	s.mu.Unlock()
	if url == "" {
		return provider.ToolServer{}, false
	}

	var projPtr *domain.Project
	if backend.Engine != nil && req.ProjectID != "" {
		if p, ok, err := backend.Store.Projects().Get(context.Background(), req.ProjectID, false); err == nil && ok {
			projPtr = &p
		}
	}
	forgeAvailable := false
	if backend.Forge != nil {
		root := ""
		if projPtr != nil {
			root = projPtr.WorkspaceRoot
		}
		forgeAvailable = backend.Forge.Available(context.Background(), root)
	}

	var resolved secrets.ResolvedAgentTools
	var customInstructions string
	var globalInstructions string
	var serverErrors map[string]string
	if backend.Config != nil {
		cfg := backend.Config()
		globalInstructions = cfg.CustomInstructions
		resolved = secrets.ResolveAgentTools(context.Background(), cfg, projPtr, req.ToolOverrides, backend.Secrets)
		if len(resolved.Errors) > 0 {
			serverErrors = make(map[string]string, len(resolved.Errors))
			diagLines := make([]string, 0, len(resolved.Errors))
			for _, resErr := range resolved.Errors {
				serverErrors[resErr.Server] = resErr.Error()
				diagLines = append(diagLines, resErr.Error())
			}
			customInstructions = "MCP server configuration error (excluded until fixed): " + strings.Join(diagLines, "; ")
		}
	}

	workspaceRoot := ""
	if projPtr != nil {
		workspaceRoot = projPtr.WorkspaceRoot
	}
	resolvedInstructions, instrErr := config.ResolveInstructions(config.ResolveInstructionsInput{
		WorkspaceRoot:      workspaceRoot,
		Cwd:                req.Cwd,
		GlobalInstructions: globalInstructions,
	})
	if instrErr != nil {
		diag := "Project instructions error: " + instrErr.Error()
		if customInstructions != "" {
			customInstructions += "\n\n" + diag
		} else {
			customInstructions = diag
		}
	}
	if backend.Engine != nil && req.ThreadID != "" {
		if len(resolved.Errors) > 0 {
			diagLines := make([]string, 0, len(resolved.Errors))
			for _, resErr := range resolved.Errors {
				diagLines = append(diagLines, resErr.Error())
			}
			s.emitStartupNotice(backend.Engine, req.SessionID, req.ThreadID, "warning", "MCP server configuration error (excluded until fixed): "+strings.Join(diagLines, "; "))
		}
		if instrErr != nil {
			s.emitStartupNotice(backend.Engine, req.SessionID, req.ThreadID, "error", "Project instructions error: "+instrErr.Error())
		}
		if len(resolvedInstructions.Warnings) > 0 {
			warnLines := make([]string, 0, len(resolvedInstructions.Warnings))
			for _, warn := range resolvedInstructions.Warnings {
				warnLines = append(warnLines, warn.Message)
			}
			s.emitStartupNotice(backend.Engine, req.SessionID, req.ThreadID, "warning", "Project instructions warning: "+strings.Join(warnLines, "; "))
		}
	}
	projectBundle := resolvedInstructions.ToProviderBundle()

	granted := make([]string, len(resolved.Servers))
	for i, server := range resolved.Servers {
		granted[i] = server.Name
	}
	token := rand.Text()
	outputs := provider.NewToolOutputCache()
	scope := InvocationScope{
		scratch:            &s.scratch,
		secrets:            &secretRequests{requests: make(map[string]*secretRequest)},
		outputs:            outputs,
		SessionID:          req.SessionID,
		GrantedServers:     granted,
		ServerErrors:       serverErrors,
		ThreadID:           req.ThreadID,
		ProjectID:          req.ProjectID,
		ProviderInstanceID: req.ProviderInstanceID,
		Driver:             req.Driver,
		IsSubagent:         req.IsSubagent,
		BackgroundWait:     req.BackgroundWait,
		ForgeAvailable:     forgeAvailable,
		IssueTracker:       projPtr != nil && projPtr.HasIssueTrackers(),
	}
	s.mu.Lock()
	s.callers[sha256.Sum256([]byte(token))] = scope
	s.mu.Unlock()

	return provider.ToolServer{
		URL:                 url,
		Token:               token,
		Bridge:              s.cfg.Bridge,
		ConfigDir:           configDir,
		UserServers:         resolved.Servers,
		DisabledSkills:      resolved.DisabledSkills,
		ToolsFingerprint:    resolved.Fingerprint,
		ForgeAvailable:      forgeAvailable,
		IsSubagent:          req.IsSubagent,
		ProjectInstructions: projectBundle,
		CustomInstructions:  customInstructions,
		Outputs:             outputs,
	}, true
}

func (s *Server) emitStartupNotice(engine *orchestrator.Engine, sessionID domain.ProviderSessionID, threadID domain.ThreadID, level, text string) {
	key := string(threadID) + "\x00" + level + "\x00" + text
	s.mu.Lock()
	if s.seenNotices == nil {
		s.seenNotices = map[domain.ProviderSessionID]map[string]struct{}{}
	}
	sessionSeen := s.seenNotices[sessionID]
	if sessionSeen == nil {
		sessionSeen = map[string]struct{}{}
		s.seenNotices[sessionID] = sessionSeen
	}
	if _, already := sessionSeen[key]; already {
		s.mu.Unlock()
		return
	}
	sessionSeen[key] = struct{}{}
	s.mu.Unlock()

	_ = engine.Threads.RecordSystemNotice(context.Background(), threadID, nil, level, text)
}

func (s *Server) Revoke(session domain.ProviderSessionID) {
	s.mu.Lock()
	maps.DeleteFunc(s.callers, func(_ [sha256.Size]byte, c InvocationScope) bool { return c.SessionID == session })
	delete(s.seenNotices, session)
	s.mu.Unlock()
	s.uploads.revokeSession(session)
	s.approvals.revokeSession(session)
}

func (s *Server) ListSessionToolApprovals(projectID domain.ProjectID, providerInstanceID domain.ProviderInstanceID) []domain.SessionToolApproval {
	return s.approvals.list(projectID, providerInstanceID)
}

func (s *Server) RevokeSessionToolApproval(sessionID domain.ProviderSessionID, toolName string) bool {
	return s.approvals.revokeSessionTool(sessionID, toolName)
}

func (s *Server) InvalidateToolApproval(projectID domain.ProjectID, providerInstanceID domain.ProviderInstanceID, toolName string) {
	s.approvals.revokeProjectTool(projectID, providerInstanceID, toolName)
}

func (s *Server) ResetToolApprovals(projectID domain.ProjectID, providerInstanceID domain.ProviderInstanceID) {
	s.approvals.resetProjectTools(projectID, providerInstanceID)
}

func exposureModeFromRequest(r *http.Request) string {
	if hdr := strings.TrimSpace(r.Header.Get(provider.ToolExposureHeader)); hdr == "deferred" || hdr == "deferred-proxy" {
		return hdr
	}
	return ""
}

func (s *Server) authenticated(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		s.mu.Lock()
		from, known := s.callers[sha256.Sum256([]byte(token))]
		s.mu.Unlock()
		if !bearer || !known {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if hdr := exposureModeFromRequest(r); hdr != "" {
			from.ExposureMode = hdr
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), callerKey{}, from)))
	})
}

func (s *Server) authenticatedExternal(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secret, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !bearer || strings.TrimSpace(secret) == "" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		s.mu.Lock()
		backend := s.backend
		s.mu.Unlock()
		if backend.Store == nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		tok, ok, err := backend.Store.MCPTokens().LookupBySecret(r.Context(), secret, time.Now().UTC())
		if err != nil || !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		forgeAvailable := backend.Forge != nil && backend.Forge.Available(r.Context(), "")
		scope := InvocationScope{
			scratch:         &s.scratch,
			ExternalScope:   tok.Scope,
			ExternalTokenID: tok.ID,
			ForgeAvailable:  forgeAvailable,
			ExposureMode:    exposureModeFromRequest(r),
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), callerKey{}, scope)))
	})
}

func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	server := s.http
	external := s.external
	hub := s.events
	configDir := s.configDir
	stopSweep := s.stopSweep
	s.http, s.external, s.events, s.url, s.externalURL, s.configDir, s.stopSweep = nil, nil, nil, "", "", "", nil
	clear(s.callers)
	s.mu.Unlock()
	if stopSweep != nil {
		close(stopSweep)
	}
	if hub != nil {
		hub.close()
	}
	s.uploads.clear()
	s.hooks.clear()
	s.approvals.clear()
	if configDir != "" {
		_ = os.RemoveAll(configDir)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var errs []error
	if server != nil {
		if err := server.Shutdown(ctx); err != nil {
			errs = append(errs, err, server.Close())
		}
	}
	if external != nil {
		if err := external.Shutdown(ctx); err != nil {
			errs = append(errs, err, external.Close())
		}
	}
	return errors.Join(errs...)
}

func (s *Server) Close() error {
	s.mu.Lock()
	server := s.http
	external := s.external
	hub := s.events
	configDir := s.configDir
	stopSweep := s.stopSweep
	s.http, s.external, s.events, s.url, s.externalURL, s.configDir, s.stopSweep = nil, nil, nil, "", "", "", nil
	clear(s.callers)
	s.mu.Unlock()
	if stopSweep != nil {
		close(stopSweep)
	}
	if hub != nil {
		hub.close()
	}
	s.uploads.clear()
	s.hooks.clear()
	s.approvals.clear()
	if configDir != "" {
		_ = os.RemoveAll(configDir)
	}
	var errs []error
	if server != nil {
		errs = append(errs, server.Close())
	}
	if external != nil {
		errs = append(errs, external.Close())
	}
	return errors.Join(errs...)
}
