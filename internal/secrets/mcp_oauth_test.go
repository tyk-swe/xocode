package secrets

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

func TestMCPOAuthDiscoveryExchangeRefreshAndResolveInjection(t *testing.T) {
	t.Parallel()

	var refreshCalls atomic.Int32
	var revokeCalls atomic.Int32
	var srvURL string

	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"authorization_servers": []string{srvURL + "/auth"},
		})
	})
	mux.HandleFunc("/auth/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 srvURL + "/auth",
			"authorization_endpoint": srvURL + "/auth/authorize",
			"token_endpoint":         srvURL + "/auth/token",
			"revocation_endpoint":    srvURL + "/auth/revoke",
		})
	})
	mux.HandleFunc("/auth/token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		switch r.FormValue("grant_type") {
		case "authorization_code":
			if r.FormValue("code") != "code-123" || r.FormValue("code_verifier") == "" || r.FormValue("client_id") != "client-abc" {
				http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "tok-initial",
				"token_type":    "Bearer",
				"refresh_token": "ref-1",
				"expires_in":    3600,
				"scope":         "mcp:read",
			})
		case "refresh_token":
			refreshCalls.Add(1)
			if r.FormValue("refresh_token") != "ref-1" || r.FormValue("client_secret") != "secret-xyz" {
				http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "tok-refreshed",
				"token_type":    "Bearer",
				"refresh_token": "ref-2",
				"expires_in":    3600,
			})
		default:
			http.Error(w, `{"error":"unsupported_grant_type"}`, http.StatusBadRequest)
		}
	})
	mux.HandleFunc("/auth/revoke", func(w http.ResponseWriter, r *http.Request) {
		revokeCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	})

	ts := httptest.NewServer(mux)
	defer ts.Close()
	srvURL = ts.URL

	st, err := New(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	st.SetHTTPClient(ts.Client())

	secretRef, err := st.Put(context.Background(), "secret-xyz")
	if err != nil {
		t.Fatalf("Put client secret: %v", err)
	}

	ctx := context.Background()
	meta, err := DiscoverMCPOAuthMetadata(ctx, ts.Client(), srvURL+"/mcp")
	if err != nil {
		t.Fatalf("DiscoverMCPOAuthMetadata: %v", err)
	}
	if meta.AuthorizationEndpoint != srvURL+"/auth/authorize" || meta.TokenEndpoint != srvURL+"/auth/token" || meta.RevocationEndpoint != srvURL+"/auth/revoke" {
		t.Fatalf("unexpected discovered metadata: %+v", meta)
	}

	verifier, _, err := GeneratePKCE()
	if err != nil {
		t.Fatalf("GeneratePKCE: %v", err)
	}
	rec, err := ExchangeMCPOAuthCode(ctx, ts.Client(), meta, "client-abc", "secret-xyz", "code-123", "http://127.0.0.1:1234/callback", verifier)
	if err != nil {
		t.Fatalf("ExchangeMCPOAuthCode: %v", err)
	}
	if err := st.SaveMCPOAuthToken("docs", srvURL+"/mcp", rec); err != nil {
		t.Fatalf("SaveMCPOAuthToken: %v", err)
	}

	cfg := config.Config{
		MCPServers: map[string]domain.MCPServerConfig{
			"docs": {
				Enabled: true,
				Transport: domain.MCPServerTransport{
					Type: "http",
					URL:  srvURL + "/mcp",
					OAuth: &domain.MCPOAuthConfig{
						ClientID: "client-abc",
						ClientSecret: &domain.MCPServerVariable{
							Name:      "client_secret",
							SecretRef: secretRef,
							Sensitive: true,
						},
					},
				},
			},
		},
	}

	resolved := ResolveAgentTools(ctx, cfg, nil, nil, st)
	if len(resolved.Errors) != 0 || len(resolved.Servers) != 1 {
		t.Fatalf("expected 1 resolved server, got servers=%+v errors=%+v", resolved.Servers, resolved.Errors)
	}
	if got := resolved.Servers[0].Headers["Authorization"]; got != "Bearer tok-initial" {
		t.Fatalf("expected injected bearer header, got %q", got)
	}

	// Expire token and verify ResolveAgentTools refreshes automatically and persists rotated token.
	rec.ExpiresAt = time.Now().UTC().Add(-1 * time.Minute)
	if err := st.SaveMCPOAuthToken("docs", srvURL+"/mcp", rec); err != nil {
		t.Fatalf("SaveMCPOAuthToken expired: %v", err)
	}

	refreshedResolved := ResolveAgentTools(ctx, cfg, nil, nil, st)
	if len(refreshedResolved.Errors) != 0 || len(refreshedResolved.Servers) != 1 {
		t.Fatalf("expected refreshed server, got servers=%+v errors=%+v", refreshedResolved.Servers, refreshedResolved.Errors)
	}
	if got := refreshedResolved.Servers[0].Headers["Authorization"]; got != "Bearer tok-refreshed" {
		t.Fatalf("expected refreshed bearer header, got %q", got)
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("expected 1 refresh call, got %d", refreshCalls.Load())
	}

	saved, ok, err := st.LoadMCPOAuthToken("docs", srvURL+"/mcp")
	if err != nil || !ok || saved.AccessToken != "tok-refreshed" || saved.RefreshToken != "ref-2" {
		t.Fatalf("expected rotated token persisted, got ok=%v err=%v rec=%+v", ok, err, saved)
	}

	// Revoke and delete token -> ResolveAgentTools must fail closed with OAuth resolution error.
	if err := RevokeMCPOAuthToken(ctx, ts.Client(), saved, "client-abc", "secret-xyz"); err != nil {
		t.Fatalf("RevokeMCPOAuthToken: %v", err)
	}
	if revokeCalls.Load() != 1 {
		t.Fatalf("expected 1 revoke call, got %d", revokeCalls.Load())
	}
	if err := st.DeleteMCPOAuthToken("docs", srvURL+"/mcp"); err != nil {
		t.Fatalf("DeleteMCPOAuthToken: %v", err)
	}
	afterLogout := ResolveAgentTools(ctx, cfg, nil, nil, st)
	if len(afterLogout.Servers) != 0 || len(afterLogout.Errors) != 1 {
		t.Fatalf("expected fail-closed OAuth error after logout, got servers=%+v errors=%+v", afterLogout.Servers, afterLogout.Errors)
	}
	if !strings.Contains(afterLogout.Errors[0].Error(), "OAuth login required") {
		t.Fatalf("unexpected OAuth error: %v", afterLogout.Errors[0])
	}
}
