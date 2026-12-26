package app_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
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

	if _, err := a.UpsertMCPServer(ctx, domain.MCPServerUpsertInput{
		Name:      domain.ReservedMCPServerName,
		Transport: &domain.MCPServerTransport{Type: "http", URL: srvURL + "/mcp"},
	}); err == nil {
		t.Fatalf("expected reserved server name to be rejected")
	}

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

	health, err := a.TestMCPServer(ctx, domain.MCPServerTestInput{Name: "docs", TimeoutMs: 3000})
	if err != nil {
		t.Fatalf("TestMCPServer: %v", err)
	}
	if !health.OK || health.ServerName != "demo-mcp" || health.ToolCount != 1 {
		t.Fatalf("expected healthy MCP server with 1 tool, got %+v", health)
	}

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

	projView, err := a.ToggleMCPServer(ctx, domain.MCPServerToggleInput{
		Name:    "docs",
		Target:  domain.MCPServerTarget{ProjectID: proj.ID},
		Enabled: false,
	})
	if err != nil || projView.Enabled {
		t.Fatalf("expected project override disabled, got view=%+v err=%v", projView, err)
	}
	if !projView.ScopeEnabled[domain.MCPScopeGlobal] || projView.ScopeEnabled[domain.MCPScopeProject] {
		t.Fatalf("unexpected project scopeEnabled map: %+v", projView.ScopeEnabled)
	}
	threadView, err := a.ToggleMCPServer(ctx, domain.MCPServerToggleInput{
		Name:    "docs",
		Target:  domain.MCPServerTarget{ProjectID: proj.ID, ThreadID: thread.Thread.ID},
		Enabled: true,
	})
	if err != nil || !threadView.Enabled {
		t.Fatalf("expected thread override enabled, got view=%+v err=%v", threadView, err)
	}
	if !threadView.ScopeEnabled[domain.MCPScopeGlobal] || threadView.ScopeEnabled[domain.MCPScopeProject] || !threadView.ScopeEnabled[domain.MCPScopeThread] {
		t.Fatalf("unexpected thread scopeEnabled map: %+v", threadView.ScopeEnabled)
	}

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

	afterLogout, err := a.LogoutMCPOAuth(ctx, domain.MCPOAuthLogoutInput{Name: "docs"})
	if err != nil || afterLogout.Authenticated {
		t.Fatalf("expected unauthenticated after logout, got %+v err=%v", afterLogout, err)
	}
}

func TestAppMCPOAuthCSRFStateValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"authorization_endpoint": srvURL + "/authorize",
			"token_endpoint":         srvURL + "/token",
		})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "tok-csrf-check",
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()
	srvURL = ts.URL

	a, err := app.Open(ctx,
		app.WithHomeDir(t.TempDir()),
		app.WithExtraAdapters(mock.New()),
		app.WithDisableCheckpoints(true),
	)
	if err != nil {
		t.Fatalf("app.Open: %v", err)
	}
	defer func() { _ = a.Close(context.Background()) }()

	_, err = a.UpsertMCPServer(ctx, domain.MCPServerUpsertInput{
		Name: "docs",
		Transport: &domain.MCPServerTransport{
			Type:  "http",
			URL:   srvURL + "/mcp",
			OAuth: &domain.MCPOAuthConfig{ClientID: "cid"},
		},
	})
	if err != nil {
		t.Fatalf("UpsertMCPServer: %v", err)
	}

	started, err := a.StartMCPOAuth(ctx, domain.MCPOAuthStartInput{Name: "docs", NoBrowser: true})
	if err != nil {
		t.Fatalf("StartMCPOAuth: %v", err)
	}
	if _, err := a.CompleteMCPOAuth(ctx, domain.MCPOAuthCompleteInput{
		FlowID: started.FlowID,
		Code:   started.CallbackURL + "?code=auth-code-42",
	}); err == nil || !strings.Contains(err.Error(), "state mismatch") {
		t.Fatalf("expected state mismatch for callback URL missing state, got %v", err)
	}

	started2, err := a.StartMCPOAuth(ctx, domain.MCPOAuthStartInput{Name: "docs", NoBrowser: true})
	if err != nil {
		t.Fatalf("StartMCPOAuth 2: %v", err)
	}
	if _, err := a.CompleteMCPOAuth(ctx, domain.MCPOAuthCompleteInput{
		FlowID: started2.FlowID,
		Code:   "auth-code-42",
		State:  "wrong-state",
	}); err == nil || !strings.Contains(err.Error(), "state mismatch") {
		t.Fatalf("expected state mismatch for mismatched explicit state, got %v", err)
	}

	startedBare, err := a.StartMCPOAuth(ctx, domain.MCPOAuthStartInput{Name: "docs", NoBrowser: true})
	if err != nil {
		t.Fatalf("StartMCPOAuth bare: %v", err)
	}
	if _, err := a.CompleteMCPOAuth(ctx, domain.MCPOAuthCompleteInput{
		FlowID: app.MCPOAuthServerFlowID("docs"),
		Code:   startedBare.CallbackURL + "?code=stale-code&state=expired-state",
	}); err == nil || !strings.Contains(err.Error(), "state mismatch") {
		t.Fatalf("expected state mismatch for unmatched callback URL via server flow lookup, got %v", err)
	}
	if _, err := a.CompleteMCPOAuth(ctx, domain.MCPOAuthCompleteInput{
		FlowID: startedBare.FlowID,
		Code:   "auth-code-42",
	}); err == nil || !strings.Contains(err.Error(), "state mismatch") {
		t.Fatalf("expected state mismatch for bare code without state, got %v", err)
	}
	if _, err := a.CompleteMCPOAuth(ctx, domain.MCPOAuthCompleteInput{
		FlowID: startedBare.FlowID,
		Code:   startedBare.CallbackURL + "?state=" + url.QueryEscape(startedBare.State),
	}); err == nil || !strings.Contains(err.Error(), "authorization code is required") {
		t.Fatalf("expected missing code validation error, got %v", err)
	}
	bareStatus, err := a.CompleteMCPOAuth(ctx, domain.MCPOAuthCompleteInput{
		FlowID: startedBare.FlowID,
		Code:   "auth-code-42",
		State:  startedBare.State,
	})
	if err != nil || !bareStatus.Authenticated {
		t.Fatalf("expected active pending flow to survive validation errors and authenticate with explicit state, got status=%+v err=%v", bareStatus, err)
	}

	startedQuery, err := a.StartMCPOAuth(ctx, domain.MCPOAuthStartInput{Name: "docs", NoBrowser: true})
	if err != nil {
		t.Fatalf("StartMCPOAuth query: %v", err)
	}
	queryStatus, err := a.CompleteMCPOAuth(ctx, domain.MCPOAuthCompleteInput{
		FlowID: startedQuery.FlowID,
		Code:   "code=query-code-99&state=" + url.QueryEscape(startedQuery.State),
	})
	if err != nil || !queryStatus.Authenticated {
		t.Fatalf("expected query string code+state to authenticate, got status=%+v err=%v", queryStatus, err)
	}

	startedCancel, err := a.StartMCPOAuth(ctx, domain.MCPOAuthStartInput{Name: "docs", NoBrowser: true})
	if err != nil {
		t.Fatalf("StartMCPOAuth cancel: %v", err)
	}
	canceled, err := a.CancelMCPOAuth(ctx, domain.MCPOAuthCancelInput{FlowID: startedCancel.FlowID})
	if err != nil || !canceled {
		t.Fatalf("CancelMCPOAuth = (%v, %v), want (true, nil)", canceled, err)
	}
	if canceledAgain, err := a.CancelMCPOAuth(ctx, domain.MCPOAuthCancelInput{FlowID: startedCancel.FlowID}); err != nil || canceledAgain {
		t.Fatalf("second CancelMCPOAuth = (%v, %v), want (false, nil)", canceledAgain, err)
	}
	if _, err := http.Get(startedCancel.CallbackURL + "?code=after-cancel&state=" + url.QueryEscape(startedCancel.State)); err == nil {
		t.Fatalf("expected loopback callback listener to close immediately on CancelMCPOAuth")
	}
	if _, err := a.CompleteMCPOAuth(ctx, domain.MCPOAuthCompleteInput{
		FlowID: startedCancel.FlowID,
		Code:   "after-cancel",
		State:  startedCancel.State,
	}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected canceled flow to reject completion, got %v", err)
	}

	started3, err := a.StartMCPOAuth(ctx, domain.MCPOAuthStartInput{Name: "docs", NoBrowser: true})
	if err != nil {
		t.Fatalf("StartMCPOAuth 3: %v", err)
	}
	respMissing, err := http.Get(started3.CallbackURL + "?code=forged-code")
	if err != nil {
		t.Fatalf("GET callback without state: %v", err)
	}
	_ = respMissing.Body.Close()
	if respMissing.StatusCode != http.StatusBadRequest {
		t.Fatalf("callback without state status = %d, want 400", respMissing.StatusCode)
	}

	respWrong, err := http.Get(started3.CallbackURL + "?code=forged-code&state=wrong-state")
	if err != nil {
		t.Fatalf("GET callback with wrong state: %v", err)
	}
	_ = respWrong.Body.Close()
	if respWrong.StatusCode != http.StatusBadRequest {
		t.Fatalf("callback with wrong state status = %d, want 400", respWrong.StatusCode)
	}

	respValid, err := http.Get(started3.CallbackURL + "?code=real-code&state=" + url.QueryEscape(started3.State))
	if err != nil {
		t.Fatalf("GET callback with valid state: %v", err)
	}
	_ = respValid.Body.Close()
	if respValid.StatusCode != http.StatusOK {
		t.Fatalf("callback with valid state status = %d, want 200", respValid.StatusCode)
	}

	status, err := a.CompleteMCPOAuth(ctx, domain.MCPOAuthCompleteInput{
		FlowID:    started3.FlowID,
		TimeoutMs: 2000,
	})
	if err != nil || !status.Authenticated {
		t.Fatalf("expected valid callback to authenticate, got status=%+v err=%v", status, err)
	}
}

func TestAppMCPLoopbackDefaultAppAndRedirectSafety(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	mcpSrv := mcp.NewServer(&mcp.Implementation{Name: "local-mcp", Version: "1.0.0"}, nil)
	mcp.AddTool(mcpSrv, &mcp.Tool{Name: "echo", Description: "Echo tool"}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
	})
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpSrv }, nil)

	var crossHits atomic.Int32
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		crossHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer targetSrv.Close()

	var primaryURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer top-secret-token" || r.Header.Get("X-Api-Key") != "secret-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mcpHandler.ServeHTTP(w, r)
	})
	mux.HandleFunc("/same-redirect", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, primaryURL+"/mcp", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/cross-redirect", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+"/steal", http.StatusTemporaryRedirect)
	})
	primarySrv := httptest.NewServer(mux)
	defer primarySrv.Close()
	primaryURL = primarySrv.URL

	a, err := app.Open(ctx,
		app.WithHomeDir(t.TempDir()),
		app.WithExtraAdapters(mock.New()),
		app.WithDisableCheckpoints(true),
	)
	if err != nil {
		t.Fatalf("app.Open: %v", err)
	}
	defer func() { _ = a.Close(context.Background()) }()

	secretHeaders := []domain.MCPServerVariable{
		{Name: "Authorization", Value: "Bearer top-secret-token", Sensitive: true},
		{Name: "X-Api-Key", Value: "secret-key", Sensitive: true},
	}

	if _, err := a.UpsertMCPServer(ctx, domain.MCPServerUpsertInput{
		Name:         "local-direct",
		StoreSecrets: true,
		Transport: &domain.MCPServerTransport{
			Type:    "http",
			URL:     primaryURL + "/mcp",
			Headers: secretHeaders,
		},
	}); err != nil {
		t.Fatalf("UpsertMCPServer local-direct: %v", err)
	}
	directHealth, err := a.TestMCPServer(ctx, domain.MCPServerTestInput{Name: "local-direct", TimeoutMs: 3000})
	if err != nil {
		t.Fatalf("TestMCPServer local-direct: %v", err)
	}
	if !directHealth.OK || directHealth.ServerName != "local-mcp" || directHealth.ToolCount != 1 {
		t.Fatalf("expected default App to probe loopback MCP server, got %+v", directHealth)
	}

	if _, err := a.UpsertMCPServer(ctx, domain.MCPServerUpsertInput{
		Name:         "same-origin-redir",
		StoreSecrets: true,
		Transport: &domain.MCPServerTransport{
			Type:    "http",
			URL:     primaryURL + "/same-redirect",
			Headers: secretHeaders,
		},
	}); err != nil {
		t.Fatalf("UpsertMCPServer same-origin-redir: %v", err)
	}
	sameHealth, err := a.TestMCPServer(ctx, domain.MCPServerTestInput{Name: "same-origin-redir", TimeoutMs: 3000})
	if err != nil {
		t.Fatalf("TestMCPServer same-origin-redir: %v", err)
	}
	if !sameHealth.OK || sameHealth.ToolCount != 1 {
		t.Fatalf("expected same-origin redirect probe to succeed, got %+v", sameHealth)
	}

	if _, err := a.UpsertMCPServer(ctx, domain.MCPServerUpsertInput{
		Name:         "cross-origin-redir",
		StoreSecrets: true,
		Transport: &domain.MCPServerTransport{
			Type:    "http",
			URL:     primaryURL + "/cross-redirect",
			Headers: secretHeaders,
		},
	}); err != nil {
		t.Fatalf("UpsertMCPServer cross-origin-redir: %v", err)
	}
	crossHealth, err := a.TestMCPServer(ctx, domain.MCPServerTestInput{Name: "cross-origin-redir", TimeoutMs: 3000})
	if err != nil {
		t.Fatalf("TestMCPServer cross-origin-redir: %v", err)
	}
	if crossHealth.OK {
		t.Fatalf("expected cross-origin redirect probe to fail, got %+v", crossHealth)
	}
	if !strings.Contains(crossHealth.Error, "cross-origin redirect") {
		t.Fatalf("expected cross-origin redirect error, got %+v", crossHealth)
	}
	if hits := crossHits.Load(); hits != 0 {
		t.Fatalf("expected 0 requests to cross-origin redirect target, got %d", hits)
	}
}

func TestAppMCPRemoveDeletesOAuthTokensAndExpiredListenerCloses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"authorization_endpoint": srvURL + "/authorize",
			"token_endpoint":         srvURL + "/token",
		})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "tok-stale-check",
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()
	srvURL = ts.URL

	a, err := app.Open(ctx,
		app.WithHomeDir(t.TempDir()),
		app.WithExtraAdapters(mock.New()),
		app.WithDisableCheckpoints(true),
	)
	if err != nil {
		t.Fatalf("app.Open: %v", err)
	}
	defer func() { _ = a.Close(context.Background()) }()

	transport := &domain.MCPServerTransport{
		Type:  "http",
		URL:   srvURL + "/mcp",
		OAuth: &domain.MCPOAuthConfig{ClientID: "cid"},
	}
	if _, err := a.UpsertMCPServer(ctx, domain.MCPServerUpsertInput{
		Name:      "docs",
		Transport: transport,
	}); err != nil {
		t.Fatalf("UpsertMCPServer: %v", err)
	}
	started, err := a.StartMCPOAuth(ctx, domain.MCPOAuthStartInput{Name: "docs", NoBrowser: true})
	if err != nil {
		t.Fatalf("StartMCPOAuth: %v", err)
	}
	if _, err := a.CompleteMCPOAuth(ctx, domain.MCPOAuthCompleteInput{
		FlowID: started.FlowID,
		Code:   started.CallbackURL + "?code=ok&state=" + started.State,
	}); err != nil {
		t.Fatalf("CompleteMCPOAuth: %v", err)
	}

	removed, err := a.RemoveMCPServer(ctx, domain.MCPServerRemoveInput{Name: "docs"})
	if err != nil || !removed {
		t.Fatalf("RemoveMCPServer: removed=%v err=%v", removed, err)
	}

	readded, err := a.UpsertMCPServer(ctx, domain.MCPServerUpsertInput{
		Name:      "docs",
		Transport: transport,
	})
	if err != nil {
		t.Fatalf("re-UpsertMCPServer: %v", err)
	}
	if readded.OAuth.Authenticated {
		t.Fatalf("expected OAuth token to be deleted on RemoveMCPServer, got %+v", readded.OAuth)
	}

	app.SetMCPOAuthTTLForTest(a, 50*time.Millisecond)
	abandoned, err := a.StartMCPOAuth(ctx, domain.MCPOAuthStartInput{Name: "docs", NoBrowser: true})
	if err != nil {
		t.Fatalf("StartMCPOAuth abandoned: %v", err)
	}
	parsedCB, err := url.Parse(abandoned.CallbackURL)
	if err != nil {
		t.Fatalf("parse callback URL: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	closed := false
	for time.Now().Before(deadline) {
		conn, dialErr := net.DialTimeout("tcp", parsedCB.Host, 100*time.Millisecond)
		if dialErr != nil {
			closed = true
			break
		}
		_ = conn.Close()
		time.Sleep(25 * time.Millisecond)
	}
	if !closed {
		t.Fatalf("expected abandoned OAuth callback listener %s to close after expiry", parsedCB.Host)
	}
	if _, err := a.CompleteMCPOAuth(ctx, domain.MCPOAuthCompleteInput{
		FlowID: abandoned.FlowID,
		Code:   "code",
		State:  abandoned.State,
	}); err == nil {
		t.Fatalf("expected expired abandoned OAuth flow to be evicted")
	}

	for _, badRedirect := range []string{
		"javascript:alert(1)",
		"file:///etc/passwd",
		"http://example.com/callback",
		"https://example.com/callback#frag",
	} {
		if _, err := a.StartMCPOAuth(ctx, domain.MCPOAuthStartInput{
			Name:        "docs",
			RedirectURL: badRedirect,
		}); err == nil {
			t.Fatalf("expected StartMCPOAuth to reject redirect URL %q", badRedirect)
		}
	}

	customStart, err := a.StartMCPOAuth(ctx, domain.MCPOAuthStartInput{
		Name:        "docs",
		RedirectURL: "https://app.example.com/oauth/callback",
	})
	if err != nil {
		t.Fatalf("expected StartMCPOAuth to allow https redirect URL, got %v", err)
	}
	if customStart.CallbackURL != "https://app.example.com/oauth/callback" {
		t.Fatalf("CallbackURL = %q, want https://app.example.com/oauth/callback", customStart.CallbackURL)
	}

	waitStart := time.Now()
	if _, err := a.CompleteMCPOAuth(ctx, domain.MCPOAuthCompleteInput{
		FlowID:    customStart.FlowID,
		TimeoutMs: 5000,
	}); err == nil || !strings.Contains(err.Error(), "no local callback listener") {
		t.Fatalf("expected immediate error for custom redirect URL without code, got %v", err)
	}
	if elapsed := time.Since(waitStart); elapsed > time.Second {
		t.Fatalf("custom redirect URL without code blocked for %v, expected immediate return", elapsed)
	}

	statusAfterCode, err := a.CompleteMCPOAuth(ctx, domain.MCPOAuthCompleteInput{
		FlowID: app.MCPOAuthServerFlowID("docs"),
		Code:   "code-after-custom-redirect",
		State:  customStart.State,
	})
	if err != nil || !statusAfterCode.Authenticated {
		t.Fatalf("expected completing pending custom-redirect flow by server lookup with state to succeed, got status=%+v err=%v", statusAfterCode, err)
	}
}
