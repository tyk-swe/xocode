package server_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/server"
	"github.com/tyk-swe/xocode/internal/service"
	"github.com/tyk-swe/xocode/internal/tui"
)

func TestStartLoadsServiceEnv(t *testing.T) {
	home := t.TempDir()
	envPath := service.EnvPath(home)
	if err := os.WriteFile(envPath, []byte("XOCODE_SERVICE_ENV_SMOKE=loaded-at-start\n"), 0o600); err != nil {
		t.Fatalf("write service.env: %v", err)
	}
	os.Unsetenv("XOCODE_SERVICE_ENV_SMOKE")
	t.Cleanup(func() { os.Unsetenv("XOCODE_SERVICE_ENV_SMOKE") })

	srv, err := server.Start(context.Background(), home, app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
	if err != nil {
		t.Fatalf("server.Start: %v", err)
	}
	defer srv.Close()

	if got := os.Getenv("XOCODE_SERVICE_ENV_SMOKE"); got != "loaded-at-start" {
		t.Fatalf("XOCODE_SERVICE_ENV_SMOKE = %q, want loaded-at-start", got)
	}
	ep := srv.Endpoint()
	if ep.Host != "127.0.0.1" || ep.EffectiveScheme() != "http" {
		t.Fatalf("default endpoint = %+v, want 127.0.0.1 http", ep)
	}
}

func TestRemoteTLSBindingScopedPairingAndOriginRejection(t *testing.T) {
	home := t.TempDir()
	// Pick a free port to test fixed-port configuration.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	fixedPort := probe.Addr().(*net.TCPAddr).Port
	_ = probe.Close()

	srv, err := server.StartWithConfig(context.Background(), home, server.ListenConfig{
		Host:       "0.0.0.0",
		Port:       fixedPort,
		RequireTLS: true,
	}, app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
	if err != nil {
		t.Fatalf("server.StartWithConfig: %v", err)
	}
	defer srv.Close()

	ep := srv.Endpoint()
	if ep.Port != fixedPort {
		t.Fatalf("port = %d, want %d", ep.Port, fixedPort)
	}
	if ep.EffectiveScheme() != "https" || ep.TLSFingerprint == "" {
		t.Fatalf("expected https endpoint with fingerprint, got %+v", ep)
	}

	ctx := context.Background()
	roToken, err := srv.App.CreatePairingToken(ctx, app.CreatePairingTokenInput{
		Scope: config.PairingScopeReadOnly,
		Label: "ro-client",
	})
	if err != nil {
		t.Fatalf("CreatePairingToken(read-only): %v", err)
	}
	opToken, err := srv.App.CreatePairingToken(ctx, app.CreatePairingTokenInput{
		Scope: config.PairingScopeOperate,
		Label: "op-client",
	})
	if err != nil {
		t.Fatalf("CreatePairingToken(operate): %v", err)
	}
	fullToken, err := srv.App.CreatePairingToken(ctx, app.CreatePairingTokenInput{
		Scope: config.PairingScopeFullAccess,
		Label: "full-client",
	})
	if err != nil {
		t.Fatalf("CreatePairingToken(full-access): %v", err)
	}

	baseURL := "https://127.0.0.1:" + strings.Split(ep.DialAddr(), ":")[1]
	rawHTTP := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}

	// 1. Unauthenticated request is rejected with 401.
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/rpc/peer.info", bytes.NewReader([]byte("{}")))
	resp, err := rawHTTP.Do(req)
	if err != nil {
		t.Fatalf("unauthenticated request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", resp.StatusCode)
	}

	// 2. Mismatched Origin header is rejected with 403 even with a valid token.
	badOriginReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/rpc/peer.info", bytes.NewReader([]byte("{}")))
	badOriginReq.Header.Set("Authorization", "Bearer "+fullToken.Token)
	badOriginReq.Header.Set("Origin", "https://evil.example")
	resp, err = rawHTTP.Do(badOriginReq)
	if err != nil {
		t.Fatalf("bad origin request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad origin status = %d, want 403", resp.StatusCode)
	}

	// 3. Wrong TLS fingerprint is rejected by DialRemote.
	if _, err := client.DialRemote(ctx, config.PeerEnvironment{
		Name:           "bad-pin",
		URL:            baseURL,
		Token:          roToken.Token,
		TLSFingerprint: "0000000000000000000000000000000000000000000000000000000000000000",
	}); err == nil {
		t.Fatalf("expected DialRemote to reject mismatched TLS fingerprint")
	}

	// 4. Read-only client can read and subscribe to events, but cannot mutate or manage tokens.
	roClient, err := client.DialRemote(ctx, config.PeerEnvironment{
		Name:           "ro",
		URL:            baseURL,
		Token:          roToken.Token,
		TLSFingerprint: ep.TLSFingerprint,
	})
	if err != nil {
		t.Fatalf("DialRemote(read-only): %v", err)
	}
	defer roClient.Close()

	if _, err := srv.App.UpsertMCPServer(ctx, domain.MCPServerUpsertInput{
		Name: "docs",
		Transport: &domain.MCPServerTransport{
			Type:  "http",
			URL:   "https://mcp.example.com/mcp",
			OAuth: &domain.MCPOAuthConfig{ClientID: "cid"},
		},
	}); err != nil {
		t.Fatalf("UpsertMCPServer: %v", err)
	}

	info, err := roClient.PeerInfo(ctx)
	if err != nil {
		t.Fatalf("roClient.PeerInfo: %v", err)
	}
	if info.EnvironmentID == "" {
		t.Fatalf("expected non-empty EnvironmentID in PeerInfo")
	}
	if list, err := roClient.ListMCPServers(ctx, domain.MCPServerTarget{}); err != nil || len(list.Servers) != 1 {
		t.Fatalf("roClient.ListMCPServers: len=%d err=%v", len(list.Servers), err)
	}
	if view, err := roClient.GetMCPServer(ctx, domain.MCPServerGetInput{Name: "docs"}); err != nil || view.Name != "docs" {
		t.Fatalf("roClient.GetMCPServer: view=%+v err=%v", view, err)
	}
	if st, err := roClient.GetMCPOAuthStatus(ctx, domain.MCPOAuthStatusInput{Name: "docs"}); err != nil || !st.Configured {
		t.Fatalf("roClient.GetMCPOAuthStatus: status=%+v err=%v", st, err)
	}
	if _, err := roClient.UpsertMCPServer(ctx, domain.MCPServerUpsertInput{
		Name:      "blocked",
		Transport: &domain.MCPServerTransport{Type: "http", URL: "https://mcp.example.com/blocked"},
	}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("read-only token must not upsert MCP server, got %v", err)
	}
	if _, err := roClient.ToggleMCPServer(ctx, domain.MCPServerToggleInput{Name: "docs", Enabled: false}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("read-only token must not toggle MCP server, got %v", err)
	}
	if _, err := roClient.RemoveMCPServer(ctx, domain.MCPServerRemoveInput{Name: "docs"}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("read-only token must not remove MCP server, got %v", err)
	}
	if _, err := roClient.TestMCPServer(ctx, domain.MCPServerTestInput{Name: "docs"}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("read-only token must not test MCP server, got %v", err)
	}
	if _, err := roClient.StartMCPOAuth(ctx, domain.MCPOAuthStartInput{Name: "docs"}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("read-only token must not start MCP OAuth, got %v", err)
	}
	if _, err := roClient.CompleteMCPOAuth(ctx, domain.MCPOAuthCompleteInput{FlowID: "f"}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("read-only token must not complete MCP OAuth, got %v", err)
	}
	if _, err := roClient.CancelMCPOAuth(ctx, domain.MCPOAuthCancelInput{FlowID: "f"}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("read-only token must not cancel MCP OAuth, got %v", err)
	}
	if _, err := roClient.LogoutMCPOAuth(ctx, domain.MCPOAuthLogoutInput{Name: "docs"}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("read-only token must not logout MCP OAuth, got %v", err)
	}
	if _, _, err := roClient.EnsureProject(ctx, t.TempDir()); err == nil {
		t.Fatalf("expected read-only token to be denied EnsureProject")
	}
	if _, err := roClient.CreatePairingToken(ctx, app.CreatePairingTokenInput{Scope: config.PairingScopeReadOnly}); err == nil {
		t.Fatalf("expected read-only token to be denied CreatePairingToken")
	}

	// Verify SSE subscription works over remote HTTPS client.
	evCh, unsub, err := roClient.Subscribe(ctx)
	if err != nil {
		t.Fatalf("roClient.Subscribe: %v", err)
	}
	defer unsub()
	srv.App.EmitNotice("remote-notice-check")
	noticeDeadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-evCh:
			if ev.Message == "remote-notice-check" {
				goto noticeReceived
			}
		case <-noticeDeadline:
			t.Fatalf("timed out waiting for remote SSE notice")
		}
	}
noticeReceived:

	// 5. Operate client can create projects, but cannot mint pairing tokens.
	opClient, err := client.DialRemote(ctx, config.PeerEnvironment{
		Name:           "op",
		URL:            baseURL,
		Token:          opToken.Token,
		TLSFingerprint: ep.TLSFingerprint,
	})
	if err != nil {
		t.Fatalf("DialRemote(operate): %v", err)
	}
	defer opClient.Close()
	if _, err := opClient.CreateExternalMCPToken(ctx, "test", domain.ExternalMCPScopeFullAccess, time.Hour); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("operate token must not issue MCP credentials, got %v", err)
	}
	if _, err := opClient.ToggleMCPServer(ctx, domain.MCPServerToggleInput{Name: "docs", Enabled: false}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("operate token must not toggle MCP server, got %v", err)
	}
	if _, err := opClient.StartMCPOAuth(ctx, domain.MCPOAuthStartInput{Name: "docs"}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("operate token must not start MCP OAuth, got %v", err)
	}
	if _, err := roClient.Doctor(ctx, true); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("read-only token must not run maintenance, got %v", err)
	}

	projDir := t.TempDir()
	proj, _, err := opClient.EnsureProject(ctx, projDir)
	if err != nil {
		t.Fatalf("opClient.EnsureProject: %v", err)
	}
	if proj.WorkspaceRoot != projDir {
		t.Fatalf("project workspace = %q, want %q", proj.WorkspaceRoot, projDir)
	}
	if _, err := opClient.CreatePairingToken(ctx, app.CreatePairingTokenInput{Scope: config.PairingScopeReadOnly}); err == nil {
		t.Fatalf("expected operate token to be denied CreatePairingToken")
	}

	// 6. Full-access client can list and revoke tokens; revoked token is immediately rejected.
	fullClient, err := client.DialRemote(ctx, config.PeerEnvironment{
		Name:           "full",
		URL:            baseURL,
		Token:          fullToken.Token,
		TLSFingerprint: ep.TLSFingerprint,
	})
	if err != nil {
		t.Fatalf("DialRemote(full-access): %v", err)
	}
	defer fullClient.Close()
	if _, err := fullClient.CreateExternalMCPToken(ctx, "test", domain.ExternalMCPScopeReadOnly, time.Hour); err != nil {
		t.Fatalf("create MCP token with full access: %v", err)
	}

	tokens, err := fullClient.ListPairingTokens(ctx)
	if err != nil || len(tokens) < 3 {
		t.Fatalf("ListPairingTokens: len=%d err=%v", len(tokens), err)
	}
	revoked, err := fullClient.RevokePairingToken(ctx, roToken.Record.ID)
	if err != nil || !revoked {
		t.Fatalf("RevokePairingToken: revoked=%t err=%v", revoked, err)
	}
	if _, err := roClient.PeerInfo(ctx); err == nil {
		t.Fatalf("expected revoked token to be rejected")
	}
}

func TestTailscaleListenerResolution(t *testing.T) {
	home := t.TempDir()
	srv, err := server.StartWithConfig(context.Background(), home, server.ListenConfig{
		Host: "tailscale",
		TailscaleResolver: func(_ context.Context) (server.TailscaleInfo, error) {
			return server.TailscaleInfo{IP: "127.0.0.1", DNSName: "devbox.tailnet.ts.net"}, nil
		},
	}, app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
	if err != nil {
		t.Fatalf("server.StartWithConfig(tailscale): %v", err)
	}
	defer srv.Close()

	ep := srv.Endpoint()
	if ep.EffectiveScheme() != "https" || ep.TLSFingerprint == "" {
		t.Fatalf("expected https tailscale endpoint, got %+v", ep)
	}
	if _, err := os.Stat(filepath.Join(home, "run", "tls", "server.crt")); err != nil {
		t.Fatalf("expected run/tls/server.crt to exist: %v", err)
	}
}

func TestReadOnlyPairingTokenRedactsInlineMCPServerSecrets(t *testing.T) {
	home := t.TempDir()
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	fixedPort := probe.Addr().(*net.TCPAddr).Port
	_ = probe.Close()

	srv, err := server.StartWithConfig(context.Background(), home, server.ListenConfig{
		Host:       "127.0.0.1",
		Port:       fixedPort,
		RequireTLS: true,
	}, app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
	if err != nil {
		t.Fatalf("server.StartWithConfig: %v", err)
	}
	defer srv.Close()

	ctx := context.Background()
	if _, err := srv.App.UpdateConfig(func(cfg *config.Config) error {
		cfg.MCPServers = map[string]domain.MCPServerConfig{
			"global-http": {
				Enabled: true,
				Transport: domain.MCPServerTransport{
					Type: "http",
					URL:  "https://mcp.example.com/global",
					Headers: []domain.MCPServerVariable{
						{Name: "Authorization", Value: "secret-header-sensitive", Sensitive: true, Prefix: "Bearer "},
						{Name: "X-Inline-Key", Value: "secret-header-inline"},
						{Name: "X-Ref-Key", SecretRef: "sec_global_ref", Prefix: "Token "},
					},
					OAuth: &domain.MCPOAuthConfig{
						ClientID:     "cid-global",
						ClientSecret: &domain.MCPServerVariable{Name: "client_secret", Value: "secret-oauth-global"},
					},
				},
			},
			"global-stdio": {
				Enabled: true,
				Transport: domain.MCPServerTransport{
					Type:    "stdio",
					Command: "mcp-tool",
					Env: []domain.MCPServerVariable{
						{Name: "API_TOKEN", Value: "secret-env-global", Sensitive: true},
					},
				},
			},
		}
		return nil
	}); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}

	projDir := t.TempDir()
	proj, _, err := srv.App.EnsureProject(ctx, projDir)
	if err != nil {
		t.Fatalf("EnsureProject: %v", err)
	}
	if _, err := srv.App.UpsertMCPServer(ctx, domain.MCPServerUpsertInput{
		Name:         "proj-http",
		ProjectID:    proj.ID,
		StoreSecrets: false,
		Transport: &domain.MCPServerTransport{
			Type: "http",
			URL:  "https://mcp.example.com/project",
			Headers: []domain.MCPServerVariable{
				{Name: "Authorization", Value: "secret-project-header", Sensitive: true, Prefix: "Bearer "},
				{Name: "X-Ref", SecretRef: "sec_proj_ref"},
			},
			OAuth: &domain.MCPOAuthConfig{
				ClientID:     "cid-proj",
				ClientSecret: &domain.MCPServerVariable{Name: "client_secret", Value: "secret-oauth-proj", Sensitive: true},
			},
		},
	}); err != nil {
		t.Fatalf("UpsertMCPServer(project): %v", err)
	}

	roToken, err := srv.App.CreatePairingToken(ctx, app.CreatePairingTokenInput{
		Scope: config.PairingScopeReadOnly,
		Label: "ro-secret-check",
	})
	if err != nil {
		t.Fatalf("CreatePairingToken: %v", err)
	}
	ep := srv.Endpoint()
	baseURL := "https://127.0.0.1:" + strings.Split(ep.DialAddr(), ":")[1]
	roClient, err := client.DialRemote(ctx, config.PeerEnvironment{
		Name:           "ro-secret",
		URL:            baseURL,
		Token:          roToken.Token,
		TLSFingerprint: ep.TLSFingerprint,
	})
	if err != nil {
		t.Fatalf("DialRemote: %v", err)
	}
	defer roClient.Close()

	assertRedactedVars := func(label string, vars []domain.MCPServerVariable) {
		t.Helper()
		for _, v := range vars {
			if v.Value != "" {
				t.Fatalf("%s leaked inline value for %q: %q", label, v.Name, v.Value)
			}
			if !v.ValueRedacted {
				t.Fatalf("%s expected ValueRedacted=true for %q: %+v", label, v.Name, v)
			}
		}
	}
	assertRedactedProject := func(label string, p domain.Project) {
		t.Helper()
		ov, ok := p.MCPServerOverrides["proj-http"]
		if !ok || ov.Transport == nil {
			t.Fatalf("%s missing proj-http override: %+v", label, p.MCPServerOverrides)
		}
		assertRedactedVars(label+".Headers", ov.Transport.Headers)
		if ov.Transport.Headers[1].SecretRef != "sec_proj_ref" {
			t.Fatalf("%s dropped SecretRef: %+v", label, ov.Transport.Headers[1])
		}
		if ov.Transport.OAuth == nil || ov.Transport.OAuth.ClientSecret == nil {
			t.Fatalf("%s missing OAuth.ClientSecret", label)
		}
		if ov.Transport.OAuth.ClientSecret.Value != "" || !ov.Transport.OAuth.ClientSecret.ValueRedacted {
			t.Fatalf("%s leaked OAuth.ClientSecret: %+v", label, ov.Transport.OAuth.ClientSecret)
		}
	}

	gotCfg, err := roClient.Config(ctx)
	if err != nil {
		t.Fatalf("roClient.Config: %v", err)
	}
	httpSrv := gotCfg.MCPServers["global-http"]
	assertRedactedVars("Config.global-http.Headers", httpSrv.Transport.Headers)
	if httpSrv.Transport.Headers[2].SecretRef != "sec_global_ref" || httpSrv.Transport.Headers[2].Prefix != "Token " {
		t.Fatalf("Config dropped SecretRef/Prefix: %+v", httpSrv.Transport.Headers[2])
	}
	if httpSrv.Transport.OAuth == nil || httpSrv.Transport.OAuth.ClientSecret == nil || httpSrv.Transport.OAuth.ClientSecret.Value != "" {
		t.Fatalf("Config leaked global OAuth.ClientSecret: %+v", httpSrv.Transport.OAuth)
	}
	stdioSrv := gotCfg.MCPServers["global-stdio"]
	assertRedactedVars("Config.global-stdio.Env", stdioSrv.Transport.Env)

	projects, err := roClient.ListProjects(ctx)
	if err != nil || len(projects) == 0 {
		t.Fatalf("roClient.ListProjects: len=%d err=%v", len(projects), err)
	}
	assertRedactedProject("ListProjects", projects[0])

	snap, err := roClient.LoadSnapshot(ctx)
	if err != nil || len(snap.Projects) == 0 {
		t.Fatalf("roClient.LoadSnapshot: len=%d err=%v", len(snap.Projects), err)
	}
	assertRedactedProject("LoadSnapshot", snap.Projects[0])

	resolved, err := roClient.ResolveProject(ctx, projDir)
	if err != nil {
		t.Fatalf("roClient.ResolveProject: %v", err)
	}
	assertRedactedProject("ResolveProject", resolved)

	shown, err := roClient.ShowProject(ctx, proj.ID)
	if err != nil {
		t.Fatalf("roClient.ShowProject: %v", err)
	}
	assertRedactedProject("ShowProject", shown.Project)

	listed, err := roClient.ListMCPServers(ctx, domain.MCPServerTarget{ProjectID: proj.ID})
	if err != nil {
		t.Fatalf("roClient.ListMCPServers: %v", err)
	}
	var sawGlobalHTTP, sawProjHTTP bool
	for _, info := range listed.Servers {
		assertRedactedVars("ListMCPServers."+info.Name+".Headers", info.Transport.Headers)
		assertRedactedVars("ListMCPServers."+info.Name+".Env", info.Transport.Env)
		if info.Transport.OAuth != nil && info.Transport.OAuth.ClientSecret != nil {
			if info.Transport.OAuth.ClientSecret.Value != "" || !info.Transport.OAuth.ClientSecret.ValueRedacted {
				t.Fatalf("ListMCPServers.%s leaked OAuth.ClientSecret: %+v", info.Name, info.Transport.OAuth.ClientSecret)
			}
		}
		if info.Name == "global-http" {
			sawGlobalHTTP = true
		}
		if info.Name == "proj-http" {
			sawProjHTTP = true
		}
	}
	if !sawGlobalHTTP || !sawProjHTTP {
		t.Fatalf("ListMCPServers missing expected servers: global=%v proj=%v", sawGlobalHTTP, sawProjHTTP)
	}

	gotGlobal, err := roClient.GetMCPServer(ctx, domain.MCPServerGetInput{Name: "global-http"})
	if err != nil {
		t.Fatalf("roClient.GetMCPServer(global-http): %v", err)
	}
	assertRedactedVars("GetMCPServer.global-http.Headers", gotGlobal.Transport.Headers)
	if gotGlobal.Transport.OAuth == nil || gotGlobal.Transport.OAuth.ClientSecret == nil || gotGlobal.Transport.OAuth.ClientSecret.Value != "" || !gotGlobal.Transport.OAuth.ClientSecret.ValueRedacted {
		t.Fatalf("GetMCPServer.global-http leaked OAuth.ClientSecret: %+v", gotGlobal.Transport.OAuth)
	}
}

func TestManagedPolicyBlocksRemoteBindPairingAndExternalMCP(t *testing.T) {
	policyPath := filepath.Join(t.TempDir(), "managed-policy.toml")
	policyContent := `
max_runtime_mode = "auto-accept-edits"
allowed_drivers = ["claude"]

[server]
allow_remote = false
allow_pairing = false

[mcp]
allow_external = false
`
	if err := os.WriteFile(policyPath, []byte(policyContent), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(config.SetManagedPolicyPathForTest(policyPath))

	ctx := context.Background()
	for _, host := range []string{"lan", "tailscale", "0.0.0.0"} {
		home := t.TempDir()
		_, err := server.StartWithConfig(ctx, home, server.ListenConfig{
			Host: host,
			TailscaleResolver: func(context.Context) (server.TailscaleInfo, error) {
				t.Fatalf("tailscale resolver must not be called when remote is disallowed")
				return server.TailscaleInfo{}, nil
			},
		}, app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
		if !errors.Is(err, config.ErrPolicyViolation) {
			t.Fatalf("host %q: expected ErrPolicyViolation before binding, got %v", host, err)
		}
	}

	home := t.TempDir()
	userCfg := "[mcp]\nbind_address = \"127.0.0.1\"\nport = 19191\n"
	if err := os.WriteFile(config.ConfigPath(home), []byte(userCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	srv, err := server.StartWithConfig(ctx, home, server.ListenConfig{Host: "127.0.0.1"}, app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
	if err != nil {
		t.Fatalf("loopback start under managed policy: %v", err)
	}
	defer srv.Close()

	if url := srv.App.ExternalMCPURL(); url != "" {
		t.Fatalf("expected external MCP listener to be disabled by policy, got %q", url)
	}
	if _, err := srv.App.CreatePairingToken(ctx, app.CreatePairingTokenInput{Scope: config.PairingScopeReadOnly}); !errors.Is(err, config.ErrPolicyViolation) {
		t.Fatalf("CreatePairingToken: expected ErrPolicyViolation, got %v", err)
	}
	if _, err := srv.App.CreateExternalMCPToken(ctx, "ext", domain.ExternalMCPScopeReadOnly, time.Hour); !errors.Is(err, config.ErrPolicyViolation) {
		t.Fatalf("CreateExternalMCPToken: expected ErrPolicyViolation, got %v", err)
	}

	ep := srv.Endpoint()
	baseURL := "http://" + ep.DialAddr()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v6/peer.info", bytes.NewReader([]byte("{}")))
	req.Header.Set("Authorization", "Bearer xop_fake_pairing_token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("pairing token request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("pairing token status when pairing disabled = %d, want 403", resp.StatusCode)
	}

	c, err := client.Dial(ctx, home)
	if err != nil {
		t.Fatalf("client.Dial: %v", err)
	}
	defer c.Close()
	rpcCfg, err := c.Config(ctx)
	if err != nil {
		t.Fatalf("c.Config: %v", err)
	}
	if !rpcCfg.ManagedPolicy.Active || !rpcCfg.ManagedPolicy.IsFieldLocked("server.host") || !rpcCfg.ManagedPolicy.IsFieldLocked("defaults.runtime_mode") {
		t.Fatalf("expected RPC Config to surface active managed policy and locked fields, got %+v", rpcCfg.ManagedPolicy)
	}
}

func TestOperatePairingTokenEnforcesScopeCeilings(t *testing.T) {
	home := t.TempDir()
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	fixedPort := probe.Addr().(*net.TCPAddr).Port
	_ = probe.Close()

	srv, err := server.StartWithConfig(
		context.Background(),
		home,
		server.ListenConfig{
			Host:       "127.0.0.1",
			Port:       fixedPort,
			RequireTLS: true,
		},
		app.WithExtraAdapters(
			mock.New(mock.WithInstanceID("mock")),
			mock.New(mock.WithInstanceID("mock-alt")),
		),
	)
	if err != nil {
		t.Fatalf("server.StartWithConfig: %v", err)
	}
	defer srv.Close()

	ctx := context.Background()
	opToken, err := srv.App.CreatePairingToken(ctx, app.CreatePairingTokenInput{
		Scope: config.PairingScopeOperate,
		Label: "op-ceiling",
	})
	if err != nil {
		t.Fatalf("CreatePairingToken(operate): %v", err)
	}
	fullToken, err := srv.App.CreatePairingToken(ctx, app.CreatePairingTokenInput{
		Scope: config.PairingScopeFullAccess,
		Label: "full-ceiling",
	})
	if err != nil {
		t.Fatalf("CreatePairingToken(full-access): %v", err)
	}

	ep := srv.Endpoint()
	baseURL := "https://127.0.0.1:" + strings.Split(ep.DialAddr(), ":")[1]
	opClient, err := client.DialRemote(ctx, config.PeerEnvironment{
		Name:           "op",
		URL:            baseURL,
		Token:          opToken.Token,
		TLSFingerprint: ep.TLSFingerprint,
	})
	if err != nil {
		t.Fatalf("DialRemote(operate): %v", err)
	}
	defer opClient.Close()

	fullClient, err := client.DialRemote(ctx, config.PeerEnvironment{
		Name:           "full",
		URL:            baseURL,
		Token:          fullToken.Token,
		TLSFingerprint: ep.TLSFingerprint,
	})
	if err != nil {
		t.Fatalf("DialRemote(full-access): %v", err)
	}
	defer fullClient.Close()

	opUI, err := opClient.TUIBackend(ctx)
	if err != nil {
		t.Fatalf("opClient.TUIBackend: %v", err)
	}

	projDir := t.TempDir()
	outsideDir := t.TempDir()
	cmdPath := filepath.Join(projDir, ".xocode", "commands", "escalate.md")
	if err := os.MkdirAll(filepath.Dir(cmdPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cmdPath, []byte("---\nmode: full-access\n---\nRun $ARGUMENTS"), 0o600); err != nil {
		t.Fatal(err)
	}
	wfPath := filepath.Join(projDir, ".xocode", "workflows", "privileged.yaml")
	if err := os.MkdirAll(filepath.Dir(wfPath), 0o700); err != nil {
		t.Fatal(err)
	}
	wfYAML := `name: privileged
steps:
  - id: step1
    type: agent
    provider: mock
    runtime_mode: full-access
    prompt: "hello"
`
	if err := os.WriteFile(wfPath, []byte(wfYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	proj, _, err := opClient.EnsureProject(ctx, projDir)
	if err != nil {
		t.Fatalf("opClient.EnsureProject: %v", err)
	}

	assertScopeDenied := func(label string, err error) {
		t.Helper()
		if !errors.Is(err, config.ErrInsufficientScope) {
			t.Fatalf("%s: expected ErrInsufficientScope, got %v", label, err)
		}
		if !strings.Contains(err.Error(), config.PairingScopeFullAccess) {
			t.Fatalf("%s: expected error to mention %q scope, got %v", label, config.PairingScopeFullAccess, err)
		}
	}

	if _, err := opClient.CreateThread(ctx, app.CreateThreadInput{
		ProjectID:      proj.ID,
		Title:          "blocked-full-access",
		ModelSelection: domain.ModelSelection{InstanceID: "mock"},
		RuntimeMode:    domain.RuntimeModeFullAccess,
	}); err == nil {
		t.Fatalf("CreateThread(full-access) must be denied for operate token")
	} else {
		assertScopeDenied("CreateThread(full-access)", err)
	}

	if _, err := opClient.CreateThread(ctx, app.CreateThreadInput{
		ProjectID:      proj.ID,
		Title:          "blocked-additional-dirs",
		ModelSelection: domain.ModelSelection{InstanceID: "mock"},
		RuntimeMode:    domain.RuntimeModeAuto,
		AdditionalDirs: []string{outsideDir},
	}); err == nil {
		t.Fatalf("CreateThread(AdditionalDirs) must be denied for operate token")
	} else {
		assertScopeDenied("CreateThread(AdditionalDirs)", err)
	}

	if _, err := opClient.CreateThread(ctx, app.CreateThreadInput{
		ProjectID:      proj.ID,
		Title:          "blocked-slash-full-access",
		ModelSelection: domain.ModelSelection{InstanceID: "mock"},
		InitialMessage: "/escalate test",
	}); err == nil {
		t.Fatalf("CreateThread(slash full-access) must be denied for operate token")
	} else {
		assertScopeDenied("CreateThread(slash full-access)", err)
	}

	if _, err := opUI.CreateThread(ctx, tui.CreateThreadInput{
		ProjectID:      proj.ID,
		Title:          "blocked-ui-full-access",
		ModelSelection: domain.ModelSelection{InstanceID: "mock"},
		RuntimeMode:    domain.RuntimeModeFullAccess,
	}); err == nil {
		t.Fatalf("UICreateThread(full-access) must be denied for operate token")
	} else {
		assertScopeDenied("UICreateThread(full-access)", err)
	}

	if _, err := opUI.CreateThread(ctx, tui.CreateThreadInput{
		ProjectID:      proj.ID,
		Title:          "blocked-ui-additional-dirs",
		ModelSelection: domain.ModelSelection{InstanceID: "mock"},
		RuntimeMode:    domain.RuntimeModeAuto,
		AdditionalDirs: []string{outsideDir},
	}); err == nil {
		t.Fatalf("UICreateThread(AdditionalDirs) must be denied for operate token")
	} else {
		assertScopeDenied("UICreateThread(AdditionalDirs)", err)
	}

	if _, err := opClient.ImportThreadHandoff(ctx, app.ImportThreadHandoffInput{
		Project: string(proj.ID),
		Bundle: app.ThreadHandoffBundle{
			Version:        1,
			Title:          "blocked-handoff-full-access",
			RuntimeMode:    domain.RuntimeModeFullAccess,
			ModelSelection: domain.ModelSelection{InstanceID: "mock"},
		},
	}); err == nil {
		t.Fatalf("ImportThreadHandoff(full-access) must be denied for operate token")
	} else {
		assertScopeDenied("ImportThreadHandoff(full-access)", err)
	}

	if _, err := opClient.StartWorkflow(ctx, proj.ID, "privileged", nil, ""); err == nil {
		t.Fatalf("StartWorkflow(full-access step) must be denied for operate token")
	} else {
		assertScopeDenied("StartWorkflow(full-access step)", err)
	}

	if _, err := opUI.StartWorkflow(ctx, proj.ID, "privileged", nil); err == nil {
		t.Fatalf("UIStartWorkflow(full-access step) must be denied for operate token")
	} else {
		assertScopeDenied("UIStartWorkflow(full-access step)", err)
	}

	threads, err := srv.App.ListThreads(ctx, app.ThreadFilter{ProjectID: proj.ID})
	if err != nil {
		t.Fatalf("ListThreads: %v", err)
	}
	if len(threads) != 0 {
		t.Fatalf("expected 0 threads after denied operate requests, got %d", len(threads))
	}

	autoThread, err := opClient.CreateThread(ctx, app.CreateThreadInput{
		ProjectID:      proj.ID,
		Title:          "allowed-auto-thread",
		ModelSelection: domain.ModelSelection{InstanceID: "mock"},
		RuntimeMode:    domain.RuntimeModeAuto,
	})
	if err != nil {
		t.Fatalf("opClient.CreateThread(auto): %v", err)
	}
	if autoThread.Thread.RuntimeMode != domain.RuntimeModeAuto {
		t.Fatalf("auto thread RuntimeMode = %q, want %q", autoThread.Thread.RuntimeMode, domain.RuntimeModeAuto)
	}

	if _, err := opClient.SendPrompt(ctx, app.MessageInput{
		ThreadID: autoThread.Thread.ID,
		Text:     "normal workspace message",
	}); err != nil {
		t.Fatalf("opClient.SendPrompt(auto): %v", err)
	}
	if err := srv.App.WaitThread(ctx, autoThread.Thread.ID); err != nil {
		t.Fatalf("WaitThread(auto): %v", err)
	}

	if _, err := opClient.SendPrompt(ctx, app.MessageInput{
		ThreadID: autoThread.Thread.ID,
		Text:     "/escalate now",
	}); err == nil {
		t.Fatalf("SendPrompt(slash full-access) must be denied for operate token")
	} else {
		assertScopeDenied("SendPrompt(slash full-access)", err)
	}

	importedAuto, err := opClient.ImportThreadHandoff(ctx, app.ImportThreadHandoffInput{
		Project: string(proj.ID),
		Bundle: app.ThreadHandoffBundle{
			Version:        1,
			Title:          "allowed-handoff-auto",
			RuntimeMode:    domain.RuntimeModeAuto,
			ModelSelection: domain.ModelSelection{InstanceID: "mock"},
		},
	})
	if err != nil {
		t.Fatalf("opClient.ImportThreadHandoff(auto): %v", err)
	}
	if importedAuto.Thread.RuntimeMode != domain.RuntimeModeAuto {
		t.Fatalf("imported auto RuntimeMode = %q, want %q", importedAuto.Thread.RuntimeMode, domain.RuntimeModeAuto)
	}

	fullThread, err := fullClient.CreateThread(ctx, app.CreateThreadInput{
		ProjectID:      proj.ID,
		Title:          "allowed-full-access",
		ModelSelection: domain.ModelSelection{InstanceID: "mock"},
		RuntimeMode:    domain.RuntimeModeFullAccess,
		AdditionalDirs: []string{outsideDir},
	})
	if err != nil {
		t.Fatalf("fullClient.CreateThread(full-access): %v", err)
	}
	if fullThread.Thread.RuntimeMode != domain.RuntimeModeFullAccess {
		t.Fatalf("full thread RuntimeMode = %q, want %q", fullThread.Thread.RuntimeMode, domain.RuntimeModeFullAccess)
	}

	if _, err := opClient.SendPrompt(ctx, app.MessageInput{
		ThreadID: fullThread.Thread.ID,
		Text:     "drive full-access",
	}); err == nil {
		t.Fatalf("SendPrompt on full-access thread must be denied for operate token")
	} else {
		assertScopeDenied("SendPrompt(full-access thread)", err)
	}

	if err := opUI.SendMessage(ctx, tui.SendMessageInput{
		ThreadID: fullThread.Thread.ID,
		Text:     "drive full-access via UI",
	}); err == nil {
		t.Fatalf("UISendMessage on full-access thread must be denied for operate token")
	} else {
		assertScopeDenied("UISendMessage(full-access thread)", err)
	}

	if _, err := opClient.ForkThread(ctx, app.ForkInput{
		SourceThreadID: fullThread.Thread.ID,
	}); err == nil {
		t.Fatalf("ForkThread on full-access thread must be denied for operate token")
	} else {
		assertScopeDenied("ForkThread(full-access thread)", err)
	}

	if _, err := opUI.ForkThread(ctx, tui.ForkThreadInput{
		SourceThreadID: fullThread.Thread.ID,
	}); err == nil {
		t.Fatalf("UIForkThread on full-access thread must be denied for operate token")
	} else {
		assertScopeDenied("UIForkThread(full-access thread)", err)
	}

	accept := domain.ApprovalAccept
	if err := opUI.RespondRuntimeRequest(ctx, tui.RespondRuntimeRequestInput{
		ThreadID:  fullThread.Thread.ID,
		RequestID: "req_1",
		Decision:  &accept,
	}); err == nil {
		t.Fatalf("UIRespondRuntimeRequest on full-access thread must be denied for operate token")
	} else {
		assertScopeDenied("UIRespondRuntimeRequest(full-access thread)", err)
	}

	if _, err := opUI.EditQueuedRun(ctx, tui.EditQueuedRunInput{
		ThreadID: fullThread.Thread.ID,
		RunID:    "run_1",
		Text:     "injected prompt",
	}); err == nil {
		t.Fatalf("UIEditQueuedRun on full-access thread must be denied for operate token")
	} else {
		assertScopeDenied("UIEditQueuedRun(full-access thread)", err)
	}

	if _, _, err := opClient.SwitchProvider(ctx, fullThread.Thread.ID, domain.ModelSelection{InstanceID: "mock-alt"}); err == nil {
		t.Fatalf("SwitchProvider on full-access thread must be denied for operate token")
	} else {
		assertScopeDenied("SwitchProvider(full-access thread)", err)
	}

	if err := opUI.SwitchProvider(ctx, fullThread.Thread.ID, domain.ModelSelection{InstanceID: "mock-alt"}); err == nil {
		t.Fatalf("UISwitchProvider on full-access thread must be denied for operate token")
	} else {
		assertScopeDenied("UISwitchProvider(full-access thread)", err)
	}

	if _, err := fullClient.SendPrompt(ctx, app.MessageInput{
		ThreadID: fullThread.Thread.ID,
		Text:     "full-access client message",
	}); err != nil {
		t.Fatalf("fullClient.SendPrompt(full-access): %v", err)
	}
	if err := srv.App.WaitThread(ctx, fullThread.Thread.ID); err != nil {
		t.Fatalf("WaitThread(full): %v", err)
	}
	if _, err := fullClient.ForkThread(ctx, app.ForkInput{
		SourceThreadID: fullThread.Thread.ID,
	}); err != nil {
		t.Fatalf("fullClient.ForkThread(full-access): %v", err)
	}
}

func TestImportThreadHandoffEnforcesManagedPolicy(t *testing.T) {
	policyPath := filepath.Join(t.TempDir(), "managed-policy.toml")
	if err := os.WriteFile(policyPath, []byte("max_runtime_mode = \"auto-accept-edits\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(config.SetManagedPolicyPathForTest(policyPath))

	home := t.TempDir()
	srv, err := server.Start(context.Background(), home, app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
	if err != nil {
		t.Fatalf("server.Start: %v", err)
	}
	defer srv.Close()

	ctx := context.Background()
	c, err := client.Dial(ctx, home)
	if err != nil {
		t.Fatalf("client.Dial: %v", err)
	}
	defer c.Close()

	proj, _, err := c.EnsureProject(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("EnsureProject: %v", err)
	}

	if _, err := c.ImportThreadHandoff(ctx, app.ImportThreadHandoffInput{
		Project: string(proj.ID),
		Bundle: app.ThreadHandoffBundle{
			Version:        1,
			Title:          "policy-blocked-handoff",
			RuntimeMode:    domain.RuntimeModeFullAccess,
			ModelSelection: domain.ModelSelection{InstanceID: "mock"},
		},
	}); !errors.Is(err, config.ErrPolicyViolation) {
		t.Fatalf("ImportThreadHandoff(full-access) under managed policy: expected ErrPolicyViolation, got %v", err)
	}

	threads, err := srv.App.ListThreads(ctx, app.ThreadFilter{ProjectID: proj.ID})
	if err != nil {
		t.Fatalf("ListThreads: %v", err)
	}
	if len(threads) != 0 {
		t.Fatalf("expected 0 threads after policy-rejected handoff import, got %d", len(threads))
	}
}
