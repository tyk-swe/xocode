package mcpserver

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	endpointPath      = "/mcp"
	readHeaderTimeout = 10 * time.Second
)

type Config struct {
	RunDir string
	Bridge []string
}

type caller struct {
	session domain.ProviderSessionID
	thread  domain.ThreadID
}

type callerKey struct{}

type Server struct {
	cfg Config

	mu      sync.Mutex
	url     string
	http    *http.Server
	callers map[[sha256.Size]byte]caller
}

func New(cfg Config) *Server {
	return &Server{cfg: cfg, callers: map[[sha256.Size]byte]caller{}}
}

func (s *Server) Serve(backend Backend) error {
	if err := clearToolConfigs(s.cfg.RunDir); err != nil {
		return err
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("agent tool server: listen: %w", err)
	}
	schemas := mcp.NewSchemaCache()
	tools := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		from, ok := r.Context().Value(callerKey{}).(caller)
		if !ok {
			return nil
		}
		return newToolServer(backend, from.thread, schemas)
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})

	mux := http.NewServeMux()
	mux.Handle(endpointPath, http.NewCrossOriginProtection().Handler(s.authenticated(tools)))
	server := &http.Server{Handler: mux, ReadHeaderTimeout: readHeaderTimeout}

	s.mu.Lock()
	s.http = server
	s.url = "http://" + listener.Addr().String() + endpointPath
	s.mu.Unlock()

	go func() { _ = server.Serve(listener) }()
	return nil
}

func clearToolConfigs(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("agent tool server: create %s: %w", dir, err)
	}
	stale, err := filepath.Glob(filepath.Join(dir, provider.ToolConfigPattern))
	if err != nil {
		return fmt.Errorf("agent tool server: list %s: %w", dir, err)
	}
	for _, path := range stale {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("agent tool server: remove %s: %w", path, err)
		}
	}
	return nil
}

func (s *Server) Grant(session domain.ProviderSessionID, thread domain.ThreadID) (provider.ToolServer, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.url == "" {
		return provider.ToolServer{}, false
	}
	token := rand.Text()
	s.callers[sha256.Sum256([]byte(token))] = caller{session: session, thread: thread}
	return provider.ToolServer{URL: s.url, Token: token, Bridge: s.cfg.Bridge, ConfigDir: s.cfg.RunDir}, true
}

func (s *Server) Revoke(session domain.ProviderSessionID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	maps.DeleteFunc(s.callers, func(_ [sha256.Size]byte, c caller) bool { return c.session == session })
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

func (s *Server) Close() error {
	s.mu.Lock()
	server := s.http
	s.http, s.url = nil, ""
	clear(s.callers)
	s.mu.Unlock()
	if server == nil {
		return nil
	}
	return server.Close()
}
