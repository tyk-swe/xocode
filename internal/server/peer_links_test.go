package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/server"
	"github.com/tyk-swe/xocode/internal/ssh"
)

type bearerTransport struct {
	token string
	base  http.RoundTripper
}

func (b bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+b.token)
	base := b.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

func startPeerTestServer(t *testing.T, label string) (*server.Server, string, string) {
	t.Helper()
	home := t.TempDir()
	cfg := config.DefaultConfig(home)
	cfg.EnvironmentLabel = label
	cfg.MCP = config.ExternalMCPConfig{BindAddress: "127.0.0.1", Port: 0}
	if err := config.Save(cfg); err != nil {
		t.Fatalf("save config for %s: %v", label, err)
	}
	srv, err := server.StartWithConfig(context.Background(), home, server.ListenConfig{
		Host:       "127.0.0.1",
		RequireTLS: true,
	}, app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
	if err != nil {
		t.Fatalf("start server %s: %v", label, err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	ep := srv.Endpoint()
	baseURL := "https://127.0.0.1:" + strings.Split(ep.DialAddr(), ":")[1]
	return srv, home, baseURL
}

func openMCPSessionForServer(t *testing.T, srv *server.Server, scope domain.ExternalMCPScope) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	tok, err := srv.App.CreateExternalMCPToken(ctx, "test-mcp", scope, time.Hour)
	if err != nil {
		t.Fatalf("CreateExternalMCPToken: %v", err)
	}
	endpoint := srv.App.ExternalMCPURL()
	if endpoint == "" {
		t.Fatalf("expected ExternalMCPURL to be non-empty")
	}
	c := mcp.NewClient(&mcp.Implementation{Name: "peer-test", Version: "1"}, nil)
	session, err := c.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             endpoint,
		HTTPClient:           &http.Client{Transport: bearerTransport{token: tok.Secret}},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("connect MCP session: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func callMCPTool(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      name,
		Arguments: args,
	})
	if err != nil {
		t.Fatalf("CallTool(%s): %v", name, err)
	}
	var text strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text.WriteString(tc.Text)
		}
	}
	return text.String(), res.IsError
}

func closedLocalURL(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve closed port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return "https://" + addr
}

func TestPeerLinksMultiURLProbingSecretStoreAndUnlinkRevocation(t *testing.T) {
	ctx := context.Background()
	srvA, homeA, _ := startPeerTestServer(t, "laptop")
	srvB, _, urlB := startPeerTestServer(t, "buildbox")

	roPair, err := srvB.App.CreatePairingToken(ctx, app.CreatePairingTokenInput{
		Scope: config.PairingScopeReadOnly,
		Label: "laptop-link",
	})
	if err != nil {
		t.Fatalf("CreatePairingToken: %v", err)
	}

	deadURL := closedLocalURL(t)
	link, err := srvA.App.AddPeerLink(ctx, domain.PeerLinkAddInput{
		Name:           "buildbox",
		CandidateURLs:  []string{deadURL, urlB},
		Token:          roPair.Token,
		TLSFingerprint: srvB.Endpoint().TLSFingerprint,
	})
	if err != nil {
		t.Fatalf("AddPeerLink: %v", err)
	}
	if link.EnvironmentID != srvB.App.Config().EnvironmentID {
		t.Fatalf("EnvironmentID = %q, want %q", link.EnvironmentID, srvB.App.Config().EnvironmentID)
	}
	if link.ActiveURL != urlB {
		t.Fatalf("ActiveURL = %q, want %q (dead primary should fall back to live secondary)", link.ActiveURL, urlB)
	}
	if link.Status != domain.PeerLinkStatusConnected {
		t.Fatalf("Status = %q, want connected", link.Status)
	}
	if link.GrantedScope != config.PairingScopeReadOnly {
		t.Fatalf("GrantedScope = %q, want read-only", link.GrantedScope)
	}

	rawJSON, err := json.Marshal(link)
	if err != nil {
		t.Fatalf("marshal link: %v", err)
	}
	if strings.Contains(string(rawJSON), roPair.Token) || strings.Contains(string(rawJSON), string(link.TokenSecretRef)) {
		t.Fatalf("PeerLink JSON leaked secret material: %s", string(rawJSON))
	}

	cfgBytes, err := os.ReadFile(config.ConfigPath(homeA))
	if err != nil {
		t.Fatalf("read config.toml: %v", err)
	}
	if strings.Contains(string(cfgBytes), roPair.Token) {
		t.Fatalf("config.toml must never store raw peer tokens")
	}

	secretFile := filepath.Join(homeA, config.SecretsDirName, string(link.TokenSecretRef)+".secret")
	if _, err := os.Stat(secretFile); err != nil {
		t.Fatalf("expected peer token secret file to exist in secret store: %v", err)
	}

	removed, err := srvA.App.RemovePeerLink(ctx, "buildbox")
	if err != nil {
		t.Fatalf("RemovePeerLink: %v", err)
	}
	if !removed.Removed || !removed.RemoteRevoked {
		t.Fatalf("expected Removed=true and RemoteRevoked=true, got %+v", removed)
	}
	if _, err := os.Stat(secretFile); !os.IsNotExist(err) {
		t.Fatalf("expected peer token secret file to be deleted on unlink, err=%v", err)
	}

	if _, err := client.DialRemote(ctx, config.PeerEnvironment{
		Name:           "revoked-check",
		URL:            urlB,
		Token:          roPair.Token,
		TLSFingerprint: srvB.Endpoint().TLSFingerprint,
	}); err == nil {
		t.Fatalf("expected revoked pairing token to be rejected by remote server")
	}
}

func TestMCPPeerForwardingClampingRequestIDScopingAndHopRejection(t *testing.T) {
	ctx := context.Background()
	srvA, _, _ := startPeerTestServer(t, "alpha")
	srvB, _, urlB := startPeerTestServer(t, "beta")
	srvC, _, urlC := startPeerTestServer(t, "gamma")

	projDirB := t.TempDir()
	projB, _, err := srvB.App.EnsureProject(ctx, projDirB)
	if err != nil {
		t.Fatalf("EnsureProject on B: %v", err)
	}

	roPairB, err := srvB.App.CreatePairingToken(ctx, app.CreatePairingTokenInput{
		Scope: config.PairingScopeReadOnly,
		Label: "alpha-ro",
	})
	if err != nil {
		t.Fatalf("CreatePairingToken(B read-only): %v", err)
	}
	opPairB, err := srvB.App.CreatePairingToken(ctx, app.CreatePairingTokenInput{
		Scope: config.PairingScopeOperate,
		Label: "alpha-op",
	})
	if err != nil {
		t.Fatalf("CreatePairingToken(B operate): %v", err)
	}
	fullPairC, err := srvC.App.CreatePairingToken(ctx, app.CreatePairingTokenInput{
		Scope: config.PairingScopeFullAccess,
		Label: "beta-to-gamma",
	})
	if err != nil {
		t.Fatalf("CreatePairingToken(C full-access): %v", err)
	}

	// Link B -> C so we can verify chained hop rejection (A -> B -> C).
	if _, err := srvB.App.AddPeerLink(ctx, domain.PeerLinkAddInput{
		Name:           "gamma",
		CandidateURLs:  []string{urlC},
		Token:          fullPairC.Token,
		TLSFingerprint: srvC.Endpoint().TLSFingerprint,
	}); err != nil {
		t.Fatalf("link B->C: %v", err)
	}

	fullSessA := openMCPSessionForServer(t, srvA, domain.ExternalMCPScopeFullAccess)
	roSessA := openMCPSessionForServer(t, srvA, domain.ExternalMCPScopeReadOnly)

	// Non-full-access caller cannot add peer links.
	if _, isErr := callMCPTool(t, roSessA, "xo_peer_link_add", map[string]any{
		"name":           "beta",
		"url":            urlB,
		"token":          roPairB.Token,
		"tlsFingerprint": srvB.Endpoint().TLSFingerprint,
	}); !isErr {
		t.Fatalf("expected read-only caller to be denied xo_peer_link_add")
	}

	// Full-access caller adds beta via MCP tool with read-only token.
	addOut, isErr := callMCPTool(t, fullSessA, "xo_peer_link_add", map[string]any{
		"name":           "beta",
		"candidateUrls":  []string{closedLocalURL(t), urlB},
		"token":          roPairB.Token,
		"tlsFingerprint": srvB.Endpoint().TLSFingerprint,
	})
	if isErr {
		t.Fatalf("xo_peer_link_add failed: %s", addOut)
	}
	if strings.Contains(addOut, roPairB.Token) {
		t.Fatalf("xo_peer_link_add leaked raw token: %s", addOut)
	}

	// xo_peer_links_list exposes peer metadata, reachability status, and granted scope without tokens.
	listOut, isErr := callMCPTool(t, roSessA, "xo_peer_links_list", map[string]any{"probe": true})
	if isErr {
		t.Fatalf("xo_peer_links_list failed: %s", listOut)
	}
	if strings.Contains(listOut, roPairB.Token) {
		t.Fatalf("xo_peer_links_list leaked raw token: %s", listOut)
	}
	var listed struct {
		LocalEnvironmentID domain.EnvironmentID `json:"localEnvironmentId"`
		Peers              []domain.PeerLink    `json:"peers"`
	}
	if err := json.Unmarshal([]byte(listOut), &listed); err != nil {
		t.Fatalf("decode xo_peer_links_list: %v\n%s", err, listOut)
	}
	if len(listed.Peers) != 1 || listed.Peers[0].Status != domain.PeerLinkStatusConnected || listed.Peers[0].GrantedScope != config.PairingScopeReadOnly {
		t.Fatalf("unexpected peer links list: %+v", listed)
	}

	envIDB := string(srvB.App.Config().EnvironmentID)
	envIDC := string(srvC.App.Config().EnvironmentID)

	// Forwarded read tool on read-only link succeeds and reads B's projects.
	projOut, isErr := callMCPTool(t, fullSessA, "xo_project_list", map[string]any{"environmentId": envIDB})
	if isErr {
		t.Fatalf("forwarded xo_project_list failed: %s", projOut)
	}
	if !strings.Contains(projOut, string(projB.ID)) {
		t.Fatalf("expected remote project %s in forwarded xo_project_list, got %s", projB.ID, projOut)
	}

	// Forwarded write tool on read-only link fails before execution.
	writeErrOut, isErr := callMCPTool(t, fullSessA, "xo_thread_launch", map[string]any{
		"environmentId": envIDB,
		"projectId":     string(projB.ID),
		"title":         "Should Not Exist",
		"runtimeMode":   "auto",
	})
	if !isErr || !strings.Contains(writeErrOut, "capability_denied") {
		t.Fatalf("expected read-only link to reject xo_thread_launch with capability_denied, isErr=%v out=%s", isErr, writeErrOut)
	}
	threadsB, err := srvB.App.ListThreads(ctx, app.ThreadFilter{ProjectID: projB.ID})
	if err != nil || len(threadsB) != 0 {
		t.Fatalf("expected 0 threads on B after rejected write, got %d (err=%v)", len(threadsB), err)
	}

	// Upgrade link A -> B to operate scope.
	if _, isErr := callMCPTool(t, fullSessA, "xo_peer_link_add", map[string]any{
		"name":           "beta",
		"url":            urlB,
		"token":          opPairB.Token,
		"tlsFingerprint": srvB.Endpoint().TLSFingerprint,
	}); isErr {
		t.Fatalf("failed to update beta link to operate scope")
	}

	// Host-only tool is still blocked on operate link.
	hostErrOut, isErr := callMCPTool(t, fullSessA, "xo_mcp_server_update", map[string]any{
		"environmentId": envIDB,
		"name":          "blocked",
		"server":        map[string]any{"url": "https://example.com/mcp"},
	})
	if !isErr || !strings.Contains(hostErrOut, "capability_denied") {
		t.Fatalf("expected operate link to reject host-only tool, isErr=%v out=%s", isErr, hostErrOut)
	}

	// Forwarded xo_thread_launch with runtimeMode=full-access on operate link clamps runtimeMode to auto,
	// and preserves idempotency with namespaced clientRequestId.
	launchArgs := map[string]any{
		"environmentId":   envIDB,
		"projectId":       string(projB.ID),
		"title":           "Remote Build",
		"runtimeMode":     "full-access",
		"clientRequestId": "build-req-1",
	}
	launchOut1, isErr := callMCPTool(t, fullSessA, "xo_thread_launch", launchArgs)
	if isErr {
		t.Fatalf("forwarded xo_thread_launch failed: %s", launchOut1)
	}
	var launched1 struct {
		ThreadID domain.ThreadID `json:"threadId"`
	}
	if err := json.Unmarshal([]byte(launchOut1), &launched1); err != nil || launched1.ThreadID == "" {
		t.Fatalf("decode first launch result: %v (%s)", err, launchOut1)
	}
	projThread, found, err := srvB.App.GetThread(ctx, launched1.ThreadID)
	if err != nil || !found {
		t.Fatalf("GetThread on B: found=%v err=%v", found, err)
	}
	if projThread.Thread.RuntimeMode != domain.RuntimeModeAuto {
		t.Fatalf("forwarded thread RuntimeMode = %q, want auto (clamped from full-access to operate link scope)", projThread.Thread.RuntimeMode)
	}

	// Retrying with the same caller and clientRequestId is idempotent.
	launchOut2, isErr := callMCPTool(t, fullSessA, "xo_thread_launch", launchArgs)
	if isErr {
		t.Fatalf("retry forwarded xo_thread_launch failed: %s", launchOut2)
	}
	var launched2 struct {
		ThreadID domain.ThreadID `json:"threadId"`
	}
	if err := json.Unmarshal([]byte(launchOut2), &launched2); err != nil {
		t.Fatalf("decode second launch result: %v", err)
	}
	if launched2.ThreadID != launched1.ThreadID {
		t.Fatalf("expected idempotent retry to return thread %s, got %s", launched1.ThreadID, launched2.ThreadID)
	}

	// Different caller on A using the same clientRequestId must not collide.
	secondFullSessA := openMCPSessionForServer(t, srvA, domain.ExternalMCPScopeFullAccess)
	launchOut3, isErr := callMCPTool(t, secondFullSessA, "xo_thread_launch", launchArgs)
	if isErr {
		t.Fatalf("second caller xo_thread_launch failed: %s", launchOut3)
	}
	var launched3 struct {
		ThreadID domain.ThreadID `json:"threadId"`
	}
	if err := json.Unmarshal([]byte(launchOut3), &launched3); err != nil {
		t.Fatalf("decode third launch result: %v", err)
	}
	if launched3.ThreadID == launched1.ThreadID {
		t.Fatalf("different caller with same clientRequestId collided on thread %s", launched3.ThreadID)
	}

	// Chained hops (A -> B -> C) fail deterministically.
	hopRes, err := srvB.App.HandlePeerMCPCall(ctx, config.PairingScopeFullAccess, domain.PeerMCPCallInput{
		ToolName:            "xo_environment_read",
		Arguments:           json.RawMessage(`{"environmentId":"` + envIDC + `"}`),
		SourceEnvironmentID: srvA.App.Config().EnvironmentID,
		HopCount:            1,
	})
	if err != nil {
		t.Fatalf("HandlePeerMCPCall unexpected transport err: %v", err)
	}
	if !hopRes.IsError || !strings.Contains(hopRes.Content, "chained peer forwarding is not allowed") {
		t.Fatalf("expected chained hop via environmentId to fail deterministically, got %+v", hopRes)
	}

	hopCountRes, err := srvB.App.HandlePeerMCPCall(ctx, config.PairingScopeFullAccess, domain.PeerMCPCallInput{
		ToolName:            "xo_environment_read",
		Arguments:           json.RawMessage(`{}`),
		SourceEnvironmentID: srvA.App.Config().EnvironmentID,
		HopCount:            2,
	})
	if err != nil {
		t.Fatalf("HandlePeerMCPCall(hop=2) unexpected transport err: %v", err)
	}
	if !hopCountRes.IsError || !strings.Contains(hopCountRes.Content, "chained peer forwarding is not allowed") {
		t.Fatalf("expected hopCount=2 to fail deterministically, got %+v", hopCountRes)
	}

	// Peer link management tools cannot be forwarded to a peer.
	peerListHopOut, isErr := callMCPTool(t, fullSessA, "xo_peer_links_list", map[string]any{"environmentId": envIDB})
	if !isErr || !strings.Contains(peerListHopOut, "cannot be forwarded") {
		t.Fatalf("expected xo_peer_links_list forwarding to be rejected, isErr=%v out=%s", isErr, peerListHopOut)
	}

	// Unlink via MCP tool revokes remote token and deletes local link.
	removeOut, isErr := callMCPTool(t, fullSessA, "xo_peer_link_remove", map[string]any{"environmentId": envIDB})
	if isErr {
		t.Fatalf("xo_peer_link_remove failed: %s", removeOut)
	}
	var removeRes domain.PeerLinkRemoveResult
	if err := json.Unmarshal([]byte(removeOut), &removeRes); err != nil {
		t.Fatalf("decode xo_peer_link_remove: %v (%s)", err, removeOut)
	}
	if !removeRes.Removed || !removeRes.RemoteRevoked {
		t.Fatalf("expected Removed=true and RemoteRevoked=true, got %+v", removeRes)
	}

	// Verify caller thread mode clamping too: approval-required local caller cannot escalate on a full-access link.
	fullPairB, err := srvB.App.CreatePairingToken(ctx, app.CreatePairingTokenInput{
		Scope: config.PairingScopeFullAccess,
		Label: "alpha-full",
	})
	if err != nil {
		t.Fatalf("CreatePairingToken(B full-access): %v", err)
	}
	if _, err := srvA.App.AddPeerLink(ctx, domain.PeerLinkAddInput{
		Name:           "beta-full",
		CandidateURLs:  []string{urlB},
		Token:          fullPairB.Token,
		TLSFingerprint: srvB.Endpoint().TLSFingerprint,
	}); err != nil {
		t.Fatalf("AddPeerLink(beta-full): %v", err)
	}
	projA, _, err := srvA.App.EnsureProject(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("EnsureProject on A: %v", err)
	}
	threadA, err := srvA.App.Engine().Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
		ProjectID:       projA.ID,
		Title:           "Restricted Caller",
		RuntimeMode:     domain.RuntimeModeApprovalRequired,
		InteractionMode: domain.InteractionModeDefault,
		ModelSelection:  domain.ModelSelection{InstanceID: "mock", Model: "mock-model-1"},
	})
	if err != nil {
		t.Fatalf("CreateThread on A: %v", err)
	}
	// Verify server-side HandlePeerMCPCall respects lower CallerRuntimeMode even on a full-access token.
	clampedRes, err := srvB.App.HandlePeerMCPCall(ctx, config.PairingScopeFullAccess, domain.PeerMCPCallInput{
		ToolName:              "xo_thread_launch",
		Arguments:             json.RawMessage(`{"projectId":"` + string(projB.ID) + `","title":"Caller Clamped","runtimeMode":"approval-required"}`),
		SourceEnvironmentID:   srvA.App.Config().EnvironmentID,
		CallerRuntimeMode:     threadA.Thread.RuntimeMode,
		CallerInteractionMode: threadA.Thread.InteractionMode,
		HopCount:              1,
	})
	if err != nil || clampedRes.IsError {
		t.Fatalf("HandlePeerMCPCall clamped caller: err=%v res=%+v", err, clampedRes)
	}
	escalateRes, err := srvB.App.HandlePeerMCPCall(ctx, config.PairingScopeFullAccess, domain.PeerMCPCallInput{
		ToolName:              "xo_mcp_server_update",
		Arguments:             json.RawMessage(`{"name":"esc","server":{"url":"https://example.com/mcp"}}`),
		SourceEnvironmentID:   srvA.App.Config().EnvironmentID,
		CallerRuntimeMode:     threadA.Thread.RuntimeMode,
		CallerInteractionMode: threadA.Thread.InteractionMode,
		HopCount:              1,
	})
	if err != nil || !escalateRes.IsError || !strings.Contains(escalateRes.Content, "capability_denied") {
		t.Fatalf("expected restricted caller to be denied host-only tool even on full-access link, err=%v res=%+v", err, escalateRes)
	}
}

type fakeServerSSHTunnel struct {
	port   int
	remote ssh.RemoteEndpoint
	alive  atomic.Bool
	closed atomic.Int32
}

func (f *fakeServerSSHTunnel) LocalPort() int             { return f.port }
func (f *fakeServerSSHTunnel) Remote() ssh.RemoteEndpoint { return f.remote }
func (f *fakeServerSSHTunnel) Alive() bool                { return f.alive.Load() }
func (f *fakeServerSSHTunnel) Close() error {
	f.alive.Store(false)
	f.closed.Add(1)
	return nil
}

func TestSSHPeerLinksProbeMCPForwardingScopeAndProxy(t *testing.T) {
	ctx := context.Background()

	// Start remote loopback server B (plain HTTP loopback, just like an SSH-tunneled remote daemon).
	homeB := t.TempDir()
	cfgB := config.DefaultConfig(homeB)
	cfgB.EnvironmentLabel = "devbox-remote"
	cfgB.MCPServers = map[string]domain.MCPServerConfig{
		"docs": {Transport: domain.MCPServerTransport{
			Type: "http", URL: "https://docs.example.invalid",
			Headers: []domain.MCPServerVariable{{Name: "X-Key", Value: "inline-header"}},
		}},
		"local": {Transport: domain.MCPServerTransport{
			Type: "stdio", Command: "local-tool",
			Env: []domain.MCPServerVariable{{Name: "EXAMPLE", Value: "inline-env"}},
		}},
	}
	if err := config.Save(cfgB); err != nil {
		t.Fatalf("save config B: %v", err)
	}
	srvB, err := server.Start(ctx, homeB, app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
	if err != nil {
		t.Fatalf("start server B: %v", err)
	}
	t.Cleanup(func() { _ = srvB.Close() })
	epB := srvB.Endpoint()
	envIDB := srvB.App.Config().EnvironmentID

	projB, _, err := srvB.App.EnsureProject(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("EnsureProject on B: %v", err)
	}

	// Start local server A with a fake SSH tunnel opener pointing at srvB.
	var (
		failOpens atomic.Bool
		openCount atomic.Int32
		lastTun   atomic.Pointer[fakeServerSSHTunnel]
	)
	opener := func(_ context.Context, opts ssh.TunnelOptions) (app.SSHTunnel, error) {
		if failOpens.Load() {
			return nil, errors.New("ssh: connection refused")
		}
		openCount.Add(1)
		ft := &fakeServerSSHTunnel{
			port: epB.Port,
			remote: ssh.RemoteEndpoint{
				Host:    "127.0.0.1",
				Port:    epB.Port,
				Token:   epB.Token,
				PID:     epB.PID,
				Version: domain.RPCProtocolVersion,
			},
		}
		ft.alive.Store(true)
		lastTun.Store(ft)
		return ft, nil
	}

	homeA := t.TempDir()
	cfgA := config.DefaultConfig(homeA)
	cfgA.EnvironmentLabel = "laptop"
	cfgA.MCP = config.ExternalMCPConfig{BindAddress: "127.0.0.1", Port: 0}
	if err := config.Save(cfgA); err != nil {
		t.Fatalf("save config A: %v", err)
	}
	srvA, err := server.Start(ctx, homeA,
		app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))),
		app.WithSSHTunnelOpener(opener),
	)
	if err != nil {
		t.Fatalf("start server A: %v", err)
	}
	t.Cleanup(func() { _ = srvA.Close() })

	// 1. AddPeerLink with --ssh verifies via tunnel, sets connected status, and preserves configured scope.
	link, err := srvA.App.AddPeerLink(ctx, domain.PeerLinkAddInput{
		Name:       "devbox",
		Transport:  domain.PeerLinkTransportSSH,
		SSHTarget:  "devbox-alias",
		RemoteHome: "~/.xocode-dev",
		Scope:      config.PairingScopeReadOnly,
	})
	if err != nil {
		t.Fatalf("AddPeerLink(ssh): %v", err)
	}
	if !link.IsSSH() || link.Status != domain.PeerLinkStatusConnected || link.EnvironmentID != envIDB {
		t.Fatalf("unexpected SSH peer link: %+v", link)
	}
	if link.GrantedScope != config.PairingScopeReadOnly {
		t.Fatalf("expected SSH peer link to preserve configured scope read-only, got %q", link.GrantedScope)
	}
	if openCount.Load() != 1 {
		t.Fatalf("expected 1 tunnel open, got %d", openCount.Load())
	}

	// 2. ListPeerLinks --probe and ProbePeerLink by env ID reuse the healthy cached tunnel.
	probed, err := srvA.App.ProbePeerLink(ctx, string(envIDB))
	if err != nil {
		t.Fatalf("ProbePeerLink(envID): %v", err)
	}
	if probed.Status != domain.PeerLinkStatusConnected || probed.GrantedScope != config.PairingScopeReadOnly {
		t.Fatalf("unexpected probed SSH link: %+v", probed)
	}
	if openCount.Load() != 1 {
		t.Fatalf("expected probe to reuse cached tunnel, opens=%d", openCount.Load())
	}

	// 3. MCP xo_peer_links_list returns SSH peer; forwarding read-only tool succeeds; mutating tool respects read-only scope.
	fullSessA := openMCPSessionForServer(t, srvA, domain.ExternalMCPScopeFullAccess)
	listOut, isErr := callMCPTool(t, fullSessA, "xo_peer_links_list", map[string]any{"probe": true})
	if isErr {
		t.Fatalf("xo_peer_links_list failed: %s", listOut)
	}
	if !strings.Contains(listOut, "devbox") || !strings.Contains(listOut, string(envIDB)) || !strings.Contains(listOut, "ssh://devbox-alias") {
		t.Fatalf("expected SSH peer in xo_peer_links_list output: %s", listOut)
	}

	projOut, isErr := callMCPTool(t, fullSessA, "xo_project_list", map[string]any{"environmentId": string(envIDB)})
	if isErr || !strings.Contains(projOut, string(projB.ID)) {
		t.Fatalf("expected forwarded xo_project_list over SSH tunnel to return projB (%s): isErr=%v out=%s", projB.ID, isErr, projOut)
	}

	// Mutating tool against read-only SSH peer must be denied by scope ceiling.
	mutOut, isErr := callMCPTool(t, fullSessA, "xo_thread_launch", map[string]any{
		"environmentId": string(envIDB),
		"projectId":     string(projB.ID),
		"title":         "Should Be Denied",
	})
	if !isErr || !strings.Contains(mutOut, "capability_denied") {
		t.Fatalf("expected read-only SSH peer to deny mutating tool, isErr=%v out=%s", isErr, mutOut)
	}

	// 4. ProxyPeerHTTP via DialPeerProxy works against the SSH peer.
	localClient, err := client.Dial(ctx, homeA)
	if err != nil {
		t.Fatalf("client.Dial(homeA): %v", err)
	}
	defer localClient.Close()
	proxied, err := localClient.DialPeerProxy(ctx, "devbox")
	if err != nil {
		t.Fatalf("DialPeerProxy(devbox): %v", err)
	}
	defer proxied.Close()
	proxiedInfo, err := proxied.PeerInfo(ctx)
	if err != nil {
		t.Fatalf("proxied.PeerInfo: %v", err)
	}
	if proxiedInfo.EnvironmentID != envIDB {
		t.Fatalf("proxied EnvironmentID = %q, want %q", proxiedInfo.EnvironmentID, envIDB)
	}
	if proxiedInfo.GrantedScope != link.GrantedScope {
		t.Errorf("proxied scope = %q, want %q", proxiedInfo.GrantedScope, link.GrantedScope)
	}
	listed, err := proxied.ListMCPServers(ctx, domain.MCPServerTarget{})
	if err != nil || len(listed.Servers) != 2 {
		t.Fatalf("proxied MCP servers = %d, error = %v", len(listed.Servers), err)
	}
	for _, server := range listed.Servers {
		detail, err := proxied.GetMCPServer(ctx, domain.MCPServerGetInput{Name: server.Name})
		if err != nil {
			t.Fatal(err)
		}
		for _, view := range []domain.MCPServerView{server, detail} {
			vars := append(view.Transport.Headers, view.Transport.Env...)
			if len(vars) != 1 || vars[0].Value != "" || !vars[0].ValueRedacted {
				t.Errorf("restricted SSH proxy did not redact the inline value for %q", view.Name)
			}
		}
	}
	if _, _, err := proxied.EnsureProject(ctx, t.TempDir()); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("read-only SSH proxy accepted a write, got %v", err)
	}

	// 5. When tunnel dies and SSH fails, probe persists unreachable status and lastError.
	firstTun := lastTun.Load()
	firstTun.alive.Store(false)
	failOpens.Store(true)
	unreachable, err := srvA.App.ProbePeerLink(ctx, "devbox")
	if err != nil {
		t.Fatalf("ProbePeerLink(unreachable): %v", err)
	}
	if unreachable.Status != domain.PeerLinkStatusUnreachable || !strings.Contains(unreachable.LastError, "connection refused") {
		t.Fatalf("expected unreachable status with error, got %+v", unreachable)
	}

	// 6. Recover, re-probe to reopen tunnel, then unlink via MCP xo_peer_link_remove by environmentId and verify tunnel closes.
	failOpens.Store(false)
	recovered, err := srvA.App.ProbePeerLink(ctx, "devbox")
	if err != nil || recovered.Status != domain.PeerLinkStatusConnected {
		t.Fatalf("expected recovery probe to succeed: err=%v link=%+v", err, recovered)
	}
	activeTun := lastTun.Load()
	removeOut, isErr := callMCPTool(t, fullSessA, "xo_peer_link_remove", map[string]any{"environmentId": string(envIDB)})
	if isErr {
		t.Fatalf("xo_peer_link_remove failed: %s", removeOut)
	}
	if activeTun.closed.Load() != 1 {
		t.Fatalf("expected active SSH tunnel to close on unlink, closed=%d", activeTun.closed.Load())
	}

	// 7. MCP xo_peer_link_add supports sshTarget.
	addOut, isErr := callMCPTool(t, fullSessA, "xo_peer_link_add", map[string]any{
		"name":      "devbox-mcp",
		"sshTarget": "devbox-alias",
		"scope":     "operate",
	})
	if isErr {
		t.Fatalf("xo_peer_link_add(ssh) failed: %s", addOut)
	}
	if !strings.Contains(addOut, string(envIDB)) || !strings.Contains(addOut, "connected") {
		t.Fatalf("unexpected xo_peer_link_add(ssh) output: %s", addOut)
	}
}
