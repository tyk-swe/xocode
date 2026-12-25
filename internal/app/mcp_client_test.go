package app_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/mock"
)

func TestAppClientMCPCRUDScopesRedactionProbeAndOAuth(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Spin up an authenticated HTTP MCP server + OAuth server.
	var expectedBearer = "Bearer oauth-access-secret-999"
	mcpSrv := mcp.NewServer(&mcp.Implementation{Name: "demo-mcp", Version: "1.2.3"}, nil)
	mcp.AddTool(mcpSrv, &mcp.Tool{Name: "ping", Description: "Ping tool"}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "pong"}}}, nil, nil
	})
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpSrv }, nil)

	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != expectedBearer {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mcpHandler.ServeHTTP(w, r)
	})
	hangDone := make(chan struct{})
	mux.HandleFunc("/hang", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-hangDone:
		case <-time.After(10 * time.Second):
		}
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"authorization_endpoint": srvURL + "/authorize",
			"token_endpoint":         srvURL + "/token",
			"revocation_endpoint":    srvURL + "/revoke",
		})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.FormValue("code") != "auth-code-42" {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "oauth-access-secret-999",
			"token_type":    "Bearer",
			"refresh_token": "oauth-refresh-secret-888",
			"expires_in":    3600,
		})
	})
	mux.HandleFunc("/revoke", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	ts := httptest.NewServer(mux)
	defer func() {
		close(hangDone)
		ts.CloseClientConnections()
		ts.Close()
	}()
	srvURL = ts.URL

	a, err := app.Open(ctx,
		app.WithHomeDir(t.TempDir()),
		app.WithExtraAdapters(mock.New()),
		app.WithHTTPClient(ts.Client()),
		app.WithDisableCheckpoints(true),
	)
	if err != nil {
		t.Fatalf("app.Open: %v", err)
	}
	defer func() { _ = a.Close(context.Background()) }()

	// Reject reserved or invalid names.
	if _, err := a.UpsertMCPServer(ctx, domain.MCPServerUpsertInput{
		Name:      domain.ReservedMCPServerName,
		Transport: &domain.MCPServerTransport{Type: "http", URL: srvURL + "/mcp"},
	}); err == nil {
		t.Fatalf("expected reserved server name to be rejected")
	}

	// Upsert an HTTP server with OAuth and a sensitive header; ensure secrets are stored & redacted.
	enabled := true
	created, err := a.UpsertMCPServer(ctx, domain.MCPServerUpsertInput{
		Name:    "docs",
		Enabled: &enabled,
		Transport: &domain.MCPServerTransport{
			Type: "http",
			URL:  srvURL + "/mcp",
			Headers: []domain.MCPServerVariable{
				{Name: "X-Custom-Secret", Value: "super-secret-header-value", Sensitive: true},
				{Name: "X-Public", Value: "visible"},
			},
			OAuth: &domain.MCPOAuthConfig{
				ClientID: "xocode-test-client",
				ClientSecret: &domain.MCPServerVariable{
					Name:      "client_secret",
					Value:     "super-secret-oauth-client",
					Sensitive: true,
				},
			},
		},
		StoreSecrets: true,
	})
	if err != nil {
		t.Fatalf("UpsertMCPServer: %v", err)
	}
	rawJSON, _ := json.Marshal(created)
	if strings.Contains(string(rawJSON), "super-secret-header-value") || strings.Contains(string(rawJSON), "super-secret-oauth-client") {
		t.Fatalf("raw secret leaked in UpsertMCPServer response: %s", rawJSON)
	}
	if len(created.ResolutionErrors) == 0 {
		t.Fatalf("expected OAuth login required resolution error before login")
	}

	// Complete OAuth flow via headless manual code paste.
	started, err := a.StartMCPOAuth(ctx, domain.MCPOAuthStartInput{Name: "docs", NoBrowser: true})
	if err != nil {
		t.Fatalf("StartMCPOAuth: %v", err)
	}
	if !strings.Contains(started.AuthorizationURL, srvURL+"/authorize") {
		t.Fatalf("unexpected authorization URL: %s", started.AuthorizationURL)
	}
	oauthStatus, err := a.CompleteMCPOAuth(ctx, domain.MCPOAuthCompleteInput{
		FlowID: started.FlowID,
		Code:   started.CallbackURL + "?code=auth-code-42&state=" + started.State,
	})
	if err != nil {
		t.Fatalf("CompleteMCPOAuth: %v", err)
	}
	statusJSON, _ := json.Marshal(oauthStatus)
	if strings.Contains(string(statusJSON), "oauth-access-secret-999") || strings.Contains(string(statusJSON), "oauth-refresh-secret-888") {
		t.Fatalf("raw OAuth token leaked in status response: %s", statusJSON)
	}
	if !oauthStatus.Authenticated || !oauthStatus.HasRefreshToken {
		t.Fatalf("expected authenticated OAuth status, got %+v", oauthStatus)
	}

	// Probe authenticated HTTP MCP server -> should succeed and report 1 tool.
	health, err := a.TestMCPServer(ctx, domain.MCPServerTestInput{Name: "docs", TimeoutMs: 3000})
	if err != nil {
		t.Fatalf("TestMCPServer: %v", err)
	}
	if !health.OK || health.ServerName != "demo-mcp" || health.ToolCount != 1 {
		t.Fatalf("expected healthy MCP server with 1 tool, got %+v", health)
	}

	// Register project and thread, verify project/thread scope toggling.
	proj, _, err := a.RegisterProject(ctx, t.TempDir(), "test-proj")
	if err != nil {
		t.Fatalf("RegisterProject: %v", err)
	}
	thread, err := a.CreateThread(ctx, app.CreateThreadInput{
		ProjectID: proj.ID,
		Title:     "mcp-thread",
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	// Disable at project scope, then re-enable at thread scope.
	projView, err := a.ToggleMCPServer(ctx, domain.MCPServerToggleInput{
		Name:    "docs",
		Target:  domain.MCPServerTarget{ProjectID: proj.ID},
		Enabled: false,
	})
	if err != nil || projView.Enabled {
		t.Fatalf("expected project override disabled, got view=%+v err=%v", projView, err)
	}
	threadView, err := a.ToggleMCPServer(ctx, domain.MCPServerToggleInput{
		Name:    "docs",
		Target:  domain.MCPServerTarget{ProjectID: proj.ID, ThreadID: thread.Thread.ID},
		Enabled: true,
	})
	if err != nil || !threadView.Enabled {
		t.Fatalf("expected thread override enabled, got view=%+v err=%v", threadView, err)
	}

	// Verify hanging server respects bounded timeout.
	_, err = a.UpsertMCPServer(ctx, domain.MCPServerUpsertInput{
		Name:      "hanging",
		Transport: &domain.MCPServerTransport{Type: "http", URL: srvURL + "/hang"},
	})
	if err != nil {
		t.Fatalf("UpsertMCPServer hanging: %v", err)
	}
	start := time.Now()
	hangHealth, err := a.TestMCPServer(ctx, domain.MCPServerTestInput{Name: "hanging", TimeoutMs: 250})
	if err != nil {
		t.Fatalf("TestMCPServer hanging error: %v", err)
	}
	if hangHealth.OK || time.Since(start) > 3*time.Second {
		t.Fatalf("expected bounded timeout failure, got health=%+v elapsed=%v", hangHealth, time.Since(start))
	}

	// Logout OAuth and verify unauthenticated status.
	afterLogout, err := a.LogoutMCPOAuth(ctx, domain.MCPOAuthLogoutInput{Name: "docs"})
	if err != nil || afterLogout.Authenticated {
		t.Fatalf("expected unauthenticated after logout, got %+v err=%v", afterLogout, err)
	}
}
