package secrets

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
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

func TestMCPOAuthDiscoveryURLValidation(t *testing.T) {
	t.Parallel()

	validURLs := []string{
		"https://auth.example.com/authorize",
		"http://localhost:8080/authorize",
		"http://127.0.0.1:9999/token",
		"http://[::1]:8080/register",
	}
	for _, raw := range validURLs {
		if _, err := ValidateMCPOAuthURL(raw); err != nil {
			t.Fatalf("ValidateMCPOAuthURL(%q) unexpected error: %v", raw, err)
		}
	}

	invalidURLs := []string{
		"",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"data:text/html,<script>alert(1)</script>",
		"http://evil.example.com/authorize",
		"http://192.168.1.50/token",
		"http://localhost.evil.com/token",
		"https://user:pass@auth.example.com/token",
		"https://auth.example.com/authorize#frag",
	}
	for _, raw := range invalidURLs {
		if _, err := ValidateMCPOAuthURL(raw); err == nil {
			t.Fatalf("ValidateMCPOAuthURL(%q) succeeded, want error", raw)
		}
	}

	cases := []struct {
		name      string
		prmBody   map[string]any
		asBody    map[string]any
		wantInErr string
	}{
		{
			name:      "prm_file_scheme",
			prmBody:   map[string]any{"authorization_servers": []string{"file:///etc/passwd"}},
			wantInErr: "authorization_servers",
		},
		{
			name:      "prm_javascript_scheme",
			prmBody:   map[string]any{"authorization_servers": []string{"javascript:alert(1)"}},
			wantInErr: "authorization_servers",
		},
		{
			name:      "prm_plaintext_http",
			prmBody:   map[string]any{"authorization_servers": []string{"http://evil.example.com"}},
			wantInErr: "https",
		},
		{
			name: "auth_endpoint_file",
			asBody: map[string]any{
				"authorization_endpoint": "file:///Applications/Calculator.app",
				"token_endpoint":         "https://auth.example.com/token",
			},
			wantInErr: "authorization_endpoint",
		},
		{
			name: "auth_endpoint_javascript",
			asBody: map[string]any{
				"authorization_endpoint": "javascript:alert(1)",
				"token_endpoint":         "https://auth.example.com/token",
			},
			wantInErr: "authorization_endpoint",
		},
		{
			name: "auth_endpoint_plaintext_http",
			asBody: map[string]any{
				"authorization_endpoint": "http://evil.example.com/authorize",
				"token_endpoint":         "https://auth.example.com/token",
			},
			wantInErr: "authorization_endpoint",
		},
		{
			name: "token_endpoint_plaintext_http",
			asBody: map[string]any{
				"authorization_endpoint": "https://auth.example.com/authorize",
				"token_endpoint":         "http://evil.example.com/token",
			},
			wantInErr: "token_endpoint",
		},
		{
			name: "registration_endpoint_plaintext_http",
			asBody: map[string]any{
				"authorization_endpoint": "https://auth.example.com/authorize",
				"token_endpoint":         "https://auth.example.com/token",
				"registration_endpoint":  "http://evil.example.com/register",
			},
			wantInErr: "registration_endpoint",
		},
		{
			name: "revocation_endpoint_file",
			asBody: map[string]any{
				"authorization_endpoint": "https://auth.example.com/authorize",
				"token_endpoint":         "https://auth.example.com/token",
				"revocation_endpoint":    "file:///etc/passwd",
			},
			wantInErr: "revocation_endpoint",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mux := http.NewServeMux()
			if tc.prmBody != nil {
				mux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
					_ = json.NewEncoder(w).Encode(tc.prmBody)
				})
			}
			if tc.asBody != nil {
				mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
					_ = json.NewEncoder(w).Encode(tc.asBody)
				})
			}
			ts := httptest.NewServer(mux)
			defer ts.Close()

			_, err := DiscoverMCPOAuthMetadata(context.Background(), ts.Client(), ts.URL+"/mcp")
			if err == nil {
				t.Fatalf("DiscoverMCPOAuthMetadata succeeded, want error containing %q", tc.wantInErr)
			}
			if !strings.Contains(err.Error(), tc.wantInErr) {
				t.Fatalf("DiscoverMCPOAuthMetadata error = %v, want substring %q", err, tc.wantInErr)
			}
		})
	}

	ctx := context.Background()
	if _, err := RegisterMCPOAuthClient(ctx, nil, "http://evil.example.com/register", "http://127.0.0.1:1/cb"); err == nil {
		t.Fatalf("expected RegisterMCPOAuthClient to reject non-loopback http endpoint")
	}
	if _, err := RefreshMCPOAuthToken(ctx, nil, MCPOAuthTokenRecord{
		RefreshToken:  "ref-1",
		TokenEndpoint: "http://evil.example.com/token",
	}, "cid", ""); err == nil {
		t.Fatalf("expected RefreshMCPOAuthToken to reject non-loopback http endpoint")
	}
	if err := RevokeMCPOAuthToken(ctx, nil, MCPOAuthTokenRecord{
		AccessToken:        "tok-1",
		RevocationEndpoint: "file:///etc/passwd",
	}, "cid", ""); err == nil {
		t.Fatalf("expected RevokeMCPOAuthToken to reject file endpoint")
	}
}

func TestMCPOAuthConcurrentRefreshSerializes(t *testing.T) {
	t.Parallel()

	var refreshCalls atomic.Int32
	var usedRef1 atomic.Bool
	var srvURL string

	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		refreshCalls.Add(1)
		time.Sleep(25 * time.Millisecond)
		if r.FormValue("refresh_token") != "ref-1" || !usedRef1.CompareAndSwap(false, true) {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "tok-rotated",
			"token_type":    "Bearer",
			"refresh_token": "ref-2",
			"expires_in":    3600,
		})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()
	srvURL = ts.URL

	st, err := New(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	st.SetHTTPClient(ts.Client())

	initial := MCPOAuthTokenRecord{
		AccessToken:   "tok-expired",
		TokenType:     "Bearer",
		RefreshToken:  "ref-1",
		ExpiresAt:     time.Now().UTC().Add(-1 * time.Minute),
		TokenEndpoint: srvURL + "/token",
		ClientID:      "client-concurrent",
	}
	if err := st.SaveMCPOAuthToken("docs", srvURL+"/mcp", initial); err != nil {
		t.Fatalf("SaveMCPOAuthToken: %v", err)
	}

	path, err := refPath(st.secretsDir, MCPOAuthTokenRef("docs", srvURL+"/mcp"))
	if err != nil {
		t.Fatalf("refPath: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat token file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("token file perm = %o, want 0600", perm)
	}

	cfg := config.Config{
		MCPServers: map[string]domain.MCPServerConfig{
			"docs": {
				Enabled: true,
				Transport: domain.MCPServerTransport{
					Type:  "http",
					URL:   srvURL + "/mcp",
					OAuth: &domain.MCPOAuthConfig{ClientID: "client-concurrent"},
				},
			},
		},
	}

	const workers = 8
	results := make([]ResolvedAgentTools, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx] = ResolveAgentTools(context.Background(), cfg, nil, nil, st)
		}(i)
	}
	wg.Wait()

	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 serialized refresh call, got %d", got)
	}
	for i, res := range results {
		if len(res.Errors) != 0 || len(res.Servers) != 1 {
			t.Fatalf("worker %d failed: servers=%+v errors=%+v", i, res.Servers, res.Errors)
		}
		if got := res.Servers[0].Headers["Authorization"]; got != "Bearer tok-rotated" {
			t.Fatalf("worker %d got Authorization=%q, want Bearer tok-rotated", i, got)
		}
	}

	saved, ok, err := st.LoadMCPOAuthToken("docs", srvURL+"/mcp")
	if err != nil || !ok || saved.AccessToken != "tok-rotated" || saved.RefreshToken != "ref-2" {
		t.Fatalf("unexpected persisted token: ok=%v err=%v rec=%+v", ok, err, saved)
	}
}
