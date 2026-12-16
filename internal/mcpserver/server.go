package mcpserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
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
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/sync/singleflight"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/secrets"
)

const (
	endpointPath      = "/mcp"
	uploadPathPrefix  = "/attachments/upload/"
	readHeaderTimeout = 10 * time.Second
	instanceDirPrefix = "mcp-pid-"
	maxUploadBytes    = domain.MaxFileAttachmentBytes
)

type Config struct {
	RunDir string
	Bridge []string
}

type callerKey struct{}

type uploadStore struct {
	mu        sync.Mutex
	baseURL   string
	configDir string
	items     map[string]pendingUpload
}

func newUploadStore() *uploadStore {
	return &uploadStore{items: map[string]pendingUpload{}}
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
	clear(u.items)
	u.mu.Unlock()
}

func (u *uploadStore) prepare(token string, up pendingUpload) (string, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.baseURL == "" {
		return "", false
	}
	now := time.Now()
	maps.DeleteFunc(u.items, func(_ string, previous pendingUpload) bool {
		return previous.Path == "" && !previous.ExpiresAt.After(now)
	})
	u.items[token] = up
	return u.baseURL, true
}

func (u *uploadStore) destination(token string) (string, string, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	up, ok := u.items[token]
	return u.configDir, up.Name, ok && up.Path == "" && u.configDir != "" && up.ExpiresAt.After(time.Now())
}

func (u *uploadStore) attachFile(token, path string, size int64) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	up, ok := u.items[token]
	if !ok || up.Path != "" || up.SizeBytes > 0 && up.SizeBytes != size || up.Type == domain.AttachmentKindImage && size > domain.MaxImageAttachmentBytes {
		return false
	}
	up.Path = path
	u.items[token] = up
	return true
}

func (u *uploadStore) claim(owner domain.ThreadID, ids []string) ([]pendingUpload, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	pending := make([]pendingUpload, len(ids))
	for i, id := range ids {
		up, ok := u.items[id]
		if !ok || up.Owner != owner || up.Path == "" {
			return nil, failf(ErrCodeInvalidRequest, "attachment %q is not ready in this thread", id)
		}
		pending[i] = up
	}
	for _, id := range ids {
		delete(u.items, id)
	}
	return pending, nil
}

func (u *uploadStore) discard(owner domain.ThreadID, id string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	up, ok := u.items[id]
	if !ok || up.Owner != owner {
		return false
	}
	delete(u.items, id)
	up.remove()
	return true
}

func (up pendingUpload) remove() {
	if up.Path != "" {
		_ = os.RemoveAll(filepath.Dir(up.Path))
	}
}

type Server struct {
	scratch  singleflight.Group
	cfg      Config
	exposure *exposureTracker
	uploads  *uploadStore
	hooks    *hookStore

	mu        sync.Mutex
	url       string
	configDir string
	http      *http.Server
	backend   Backend
	callers   map[[sha256.Size]byte]InvocationScope
}

func New(cfg Config) *Server {
	return &Server{
		cfg:      cfg,
		exposure: newExposureTracker(),
		uploads:  newUploadStore(),
		hooks:    newHookStore(),
		callers:  map[[sha256.Size]byte]InvocationScope{},
	}
}

func (s *Server) Serve(backend Backend) error {
	contracts, err := toolContracts()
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
	s.hooks.configure(baseURL)

	tools := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		scope, ok := r.Context().Value(callerKey{}).(InvocationScope)
		if !ok {
			return nil
		}
		if hdr := strings.TrimSpace(r.Header.Get(provider.ToolExposureHeader)); hdr == "deferred" || hdr == "deferred-proxy" {
			scope.ExposureMode = hdr
		}
		return newToolServer(backend, scope, s.exposure, s.uploads, s.hooks, contracts, readRPCTarget(r))
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})

	sameOrigin := http.NewCrossOriginProtection()
	mux := http.NewServeMux()
	mux.Handle(endpointPath, sameOrigin.Handler(s.authenticated(tools)))
	mux.Handle(uploadPathPrefix, sameOrigin.Handler(http.HandlerFunc(s.handleUpload)))
	mux.Handle("POST "+hookPathPrefix+"{token}", sameOrigin.Handler(hookEndpoint{backend: backend, hooks: s.hooks}))
	server := &http.Server{Handler: mux, ReadHeaderTimeout: readHeaderTimeout}

	s.mu.Lock()
	s.http = server
	s.url = baseURL + endpointPath
	s.configDir = configDir
	s.backend = backend
	s.mu.Unlock()

	go func() { _ = server.Serve(listener) }()
	return nil
}

type rpcTarget struct {
	Method string `json:"method"`
	Params struct {
		Name string `json:"name"`
	} `json:"params"`
}

func (t rpcTarget) listing() bool { return t.Method == "tools/list" }

func (t rpcTarget) calledTool() string {
	if t.Method != "tools/call" {
		return ""
	}
	return t.Params.Name
}

func readRPCTarget(r *http.Request) rpcTarget {
	if r.Body == nil || r.Method != http.MethodPost {
		return rpcTarget{}
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return rpcTarget{}
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	var target rpcTarget
	if err := json.Unmarshal(body, &target); err != nil {
		return rpcTarget{}
	}
	return target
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
	if backend.Config != nil {
		cfg := backend.Config()
		customInstructions = cfg.CustomInstructions
		resolved = secrets.ResolveAgentTools(context.Background(), cfg, projPtr, req.ToolOverrides, backend.Secrets)
	}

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
		ThreadID:           req.ThreadID,
		ProjectID:          req.ProjectID,
		ProviderInstanceID: req.ProviderInstanceID,
		Driver:             req.Driver,
		IsSubagent:         req.IsSubagent,
		BackgroundWait:     req.BackgroundWait,
		ForgeAvailable:     forgeAvailable,
		IssueTracker:       projPtr != nil && projPtr.IssueTracker != nil,
	}
	s.mu.Lock()
	s.callers[sha256.Sum256([]byte(token))] = scope
	s.mu.Unlock()

	return provider.ToolServer{
		URL:                url,
		Token:              token,
		Bridge:             s.cfg.Bridge,
		ConfigDir:          configDir,
		UserServers:        resolved.Servers,
		DisabledSkills:     resolved.DisabledSkills,
		ToolsFingerprint:   resolved.Fingerprint,
		ForgeAvailable:     forgeAvailable,
		IsSubagent:         req.IsSubagent,
		CustomInstructions: customInstructions,
		Outputs:            outputs,
	}, true
}

func (s *Server) Revoke(session domain.ProviderSessionID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	maps.DeleteFunc(s.callers, func(_ [sha256.Size]byte, c InvocationScope) bool { return c.SessionID == session })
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
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), callerKey{}, from)))
	})
}

func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	server := s.http
	configDir := s.configDir
	s.http, s.url, s.configDir = nil, "", ""
	clear(s.callers)
	s.mu.Unlock()
	s.uploads.clear()
	s.hooks.clear()
	if configDir != "" {
		_ = os.RemoveAll(configDir)
	}
	if server == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := server.Shutdown(ctx); err != nil {
		return errors.Join(err, server.Close())
	}
	return nil
}

func (s *Server) Close() error {
	s.mu.Lock()
	server := s.http
	configDir := s.configDir
	s.http, s.url, s.configDir = nil, "", ""
	clear(s.callers)
	s.mu.Unlock()
	s.uploads.clear()
	s.hooks.clear()
	if configDir != "" {
		_ = os.RemoveAll(configDir)
	}
	if server == nil {
		return nil
	}
	return server.Close()
}
