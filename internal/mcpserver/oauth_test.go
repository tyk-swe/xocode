package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/secrets"
)

func TestOAuthBrokerPKCELoginRefreshAndGatewayRouting(t *testing.T) {
	t.Parallel()

	var (
		mu              sync.Mutex
		registeredID    string
		expectedCode    = "auth-code-123"
		expectedChal    string
		currentAccess   = "access-token-v1"
		refreshedAccess = "access-token-v2"
		refreshCount    atomic.Int32
		tokenCalls      atomic.Int32
	)

	var authSrv *httptest.Server
	authSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resource":              authSrv.URL + "/mcp",
				"authorization_servers": []string{authSrv.URL},
				"scopes_supported":      []string{"mcp:tools"},
			})
		case "/.well-known/oauth-authorization-server":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 authSrv.URL,
				"authorization_endpoint": authSrv.URL + "/authorize",
				"token_endpoint":         authSrv.URL + "/token",
				"registration_endpoint":  authSrv.URL + "/register",
				"scopes_supported":       []string{"mcp:tools"},
			})
		case "/register":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, "bad register", http.StatusBadRequest)
				return
			}
			mu.Lock()
			registeredID = "dyn-client-42"
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"client_id": "dyn-client-42",
			})
		case "/token":
			tokenCalls.Add(1)
			if err := r.ParseForm(); err != nil {
				http.Error(w, "bad form", http.StatusBadRequest)
				return
			}
			grantType := r.FormValue("grant_type")
			switch grantType {
			case "authorization_code":
				verifier := r.FormValue("code_verifier")
				sum := sha256.Sum256([]byte(verifier))
				gotChal := base64.RawURLEncoding.EncodeToString(sum[:])
				mu.Lock()
				wantChal := expectedChal
				mu.Unlock()
				if r.FormValue("code") != expectedCode || gotChal != wantChal {
					http.Error(w, "invalid pkce or code", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  currentAccess,
					"token_type":    "Bearer",
					"expires_in":    120,
					"refresh_token": "refresh-token-1",
				})
			case "refresh_token":
				if r.FormValue("refresh_token") != "refresh-token-1" {
					http.Error(w, "bad refresh token", http.StatusBadRequest)
					return
				}
				refreshCount.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  refreshedAccess,
					"token_type":    "Bearer",
					"expires_in":    3600,
					"refresh_token": "refresh-token-2",
				})
			default:
				http.Error(w, "unsupported grant", http.StatusBadRequest)
			}
		case "/mcp":
			authHeader := r.Header.Get("Authorization")
			if authHeader != "Bearer "+currentAccess && authHeader != "Bearer "+refreshedAccess {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			mcpHandler := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
				srv := mcp.NewServer(&mcp.Implementation{Name: "remote-saas", Version: "1"}, nil)
				mcp.AddTool(srv, &mcp.Tool{Name: "whoami", Description: "return caller token"}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, map[string]string, error) {
					return nil, map[string]string{"auth": authHeader}, nil
				})
				return srv
			}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
			mcpHandler.ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer authSrv.Close()

	now := time.Now().UTC()
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	homeDir := t.TempDir()
	secStore, err := secrets.New(homeDir, nil)
	if err != nil {
		t.Fatalf("secrets.New: %v", err)
	}
	cfg := config.Config{HomeDir: homeDir}
	cfg.MCPServers = map[string]domain.MCPServerConfig{
		"saas": {
			Enabled: true,
			Transport: domain.MCPServerTransport{
				Type:  "http",
				URL:   authSrv.URL + "/mcp",
				OAuth: &domain.MCPOAuthConfig{},
			},
		},
	}

	srv := New(Config{
		RunDir: filepath.Join(homeDir, "run"),
		Gateway: GatewayConfig{
			Clock:      clock,
			HTTPClient: authSrv.Client(),
		},
	})
	if err := srv.Serve(Backend{
		Secrets: secStore,
		Config:  func() config.Config { return cfg },
	}); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	defer func() { _ = srv.Close() }()

	broker := srv.OAuth()
	broker.openBrowser = func(string) error { return nil }

	resolved := secrets.ResolveAgentTools(t.Context(), cfg, nil, nil, secStore)
	if len(resolved.Servers) != 1 {
		t.Fatalf("resolved servers = %d, want 1", len(resolved.Servers))
	}
	saasSrv := resolved.Servers[0]

	if st := broker.Status(saasSrv.ScopeKey, saasSrv.OAuth); st.State != domain.MCPOAuthStateRequired {
		t.Fatalf("initial oauth state = %s, want required", st.State)
	}

	start, err := broker.StartLogin(t.Context(), saasSrv.ScopeKey, saasSrv, true)
	if err != nil {
		t.Fatalf("StartLogin: %v", err)
	}
	parsedAuth, err := url.Parse(start.AuthURL)
	if err != nil {
		t.Fatalf("parse auth url: %v", err)
	}
	if parsedAuth.Query().Get("code_challenge_method") != "S256" {
		t.Fatalf("missing S256 PKCE challenge in auth URL: %s", start.AuthURL)
	}
	mu.Lock()
	expectedChal = parsedAuth.Query().Get("code_challenge")
	mu.Unlock()

	cbResp, err := http.Get(start.CallbackURL + "?code=" + expectedCode + "&state=" + url.QueryEscape(start.State))
	if err != nil {
		t.Fatalf("GET callback: %v", err)
	}
	_ = cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusOK {
		t.Fatalf("callback status = %d, want 200", cbResp.StatusCode)
	}

	outcome := <-start.Done
	if outcome.Err != nil {
		t.Fatalf("login outcome err: %v", outcome.Err)
	}
	if outcome.Status.State != domain.MCPOAuthStateConnected {
		t.Fatalf("login state = %s, want connected", outcome.Status.State)
	}
	mu.Lock()
	gotRegID := registeredID
	mu.Unlock()
	if gotRegID != "dyn-client-42" {
		t.Fatalf("registeredID = %q, want dyn-client-42", gotRegID)
	}

	secretsDir := filepath.Join(homeDir, config.SecretsDirName)
	dirInfo, err := os.Stat(secretsDir)
	if err != nil {
		t.Fatalf("stat secrets dir: %v", err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("secrets dir perms = %o, want 700", dirInfo.Mode().Perm())
	}

	grant, ok := srv.Grant(orchestrator.ToolGrantRequest{SessionID: "sess-1"})
	if !ok || len(grant.UserServers) != 1 {
		t.Fatalf("Grant failed: ok=%v servers=%d", ok, len(grant.UserServers))
	}
	gwURL := grant.UserServers[0].GatewayURL
	if !strings.HasPrefix(gwURL, "http://127.0.0.1:") || !strings.HasSuffix(gwURL, "/mcp/gateway/saas") {
		t.Fatalf("unexpected gateway URL: %s", gwURL)
	}
	if len(grant.UserServers[0].Headers) != 0 || grant.UserServers[0].OAuth != nil {
		t.Fatalf("provider server leaked raw credentials: %+v", grant.UserServers[0])
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
	gwSess, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: gwURL,
		HTTPClient: &http.Client{Transport: authorized{
			header: grant.Authorization(),
			base:   loopbackTransport(),
		}},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("connect gateway: %v", err)
	}
	defer func() { _ = gwSess.Close() }()

	res, err := gwSess.CallTool(t.Context(), &mcp.CallToolParams{Name: "whoami"})
	if err != nil {
		t.Fatalf("CallTool v1: %v", err)
	}
	if res.IsError || !strings.Contains(toolResultText(res), currentAccess) {
		t.Fatalf("unexpected v1 result: %+v", res)
	}

	advance(3 * time.Minute)
	res2, err := gwSess.CallTool(t.Context(), &mcp.CallToolParams{Name: "whoami"})
	if err != nil {
		t.Fatalf("CallTool after expiry: %v", err)
	}
	if res2.IsError || !strings.Contains(toolResultText(res2), refreshedAccess) {
		t.Fatalf("expected refreshed token in result, got: %+v", res2)
	}
	if refreshCount.Load() != 1 {
		t.Fatalf("refreshCount = %d, want 1", refreshCount.Load())
	}

	if err := broker.Logout(saasSrv.ScopeKey); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if st := broker.Status(saasSrv.ScopeKey, saasSrv.OAuth); st.State != domain.MCPOAuthStateRequired {
		t.Fatalf("post-logout state = %s, want required", st.State)
	}
}

func toolResultText(res *mcp.CallToolResult) string {
	var parts []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n")
}
