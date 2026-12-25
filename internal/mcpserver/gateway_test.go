package mcpserver

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/secrets"
)

func TestStdioMCPHelperProcess(t *testing.T) {
	if os.Getenv("XOCODE_TEST_STDIO_MCP") != "1" {
		return
	}
	counterFile := os.Getenv("XOCODE_TEST_SPAWN_LOG")
	if counterFile != "" {
		f, err := os.OpenFile(counterFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = f.WriteString("spawn\n")
			_ = f.Close()
		}
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "test-stdio-mcp", Version: "1"}, nil)
	type echoIn struct {
		Text string `json:"text"`
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "echo", Description: "echo text"}, func(_ context.Context, _ *mcp.CallToolRequest, in echoIn) (*mcp.CallToolResult, map[string]string, error) {
		return nil, map[string]string{
			"echo": in.Text,
			"env":  os.Getenv("DEMO_SECRET"),
		}, nil
	})
	_ = srv.Run(context.Background(), &mcp.StdioTransport{})
	os.Exit(0)
}

func spawnCount(t *testing.T, logPath string) int {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatalf("read spawn log: %v", err)
	}
	return strings.Count(string(data), "spawn\n")
}

func TestGatewayLazyStdioCacheIdleEvictionAndEagerStart(t *testing.T) {
	t.Parallel()

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	homeDir := t.TempDir()
	lazyLog := filepath.Join(homeDir, "lazy-spawns.log")
	eagerLog := filepath.Join(homeDir, "eager-spawns.log")

	secStore, err := secrets.New(homeDir, nil)
	if err != nil {
		t.Fatalf("secrets.New: %v", err)
	}
	secretRef, err := secStore.Put(t.Context(), "super-secret-value")
	if err != nil {
		t.Fatalf("secrets.Put: %v", err)
	}

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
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

	cfg := config.Config{HomeDir: homeDir}
	cfg.MCPServers = map[string]domain.MCPServerConfig{
		"lazy_srv": {
			Enabled:    true,
			StartEager: false,
			Transport: domain.MCPServerTransport{
				Type:    "stdio",
				Command: exe,
				Args:    []string{"-test.run=^TestStdioMCPHelperProcess$"},
				Env: []domain.MCPServerVariable{
					{Name: "XOCODE_TEST_STDIO_MCP", Value: "1"},
					{Name: "XOCODE_TEST_SPAWN_LOG", Value: lazyLog},
					{Name: "DEMO_SECRET", Sensitive: true, SecretRef: secretRef},
				},
			},
		},
		"eager_srv": {
			Enabled:    true,
			StartEager: true,
			Transport: domain.MCPServerTransport{
				Type:    "stdio",
				Command: exe,
				Args:    []string{"-test.run=^TestStdioMCPHelperProcess$"},
				Env: []domain.MCPServerVariable{
					{Name: "XOCODE_TEST_STDIO_MCP", Value: "1"},
					{Name: "XOCODE_TEST_SPAWN_LOG", Value: eagerLog},
				},
			},
		},
	}

	srv := New(Config{
		RunDir: filepath.Join(homeDir, "run"),
		Gateway: GatewayConfig{
			ToolCacheTTL:      15 * time.Minute,
			IdleTimeout:       10 * time.Minute,
			IdleSweepInterval: 20 * time.Millisecond,
			Clock:             clock,
		},
	})
	if err := srv.Serve(Backend{
		Secrets: secStore,
		Config:  func() config.Config { return cfg },
	}); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	defer func() { _ = srv.Close() }()

	grant, ok := srv.Grant(orchestrator.ToolGrantRequest{SessionID: "sess-lazy"})
	if !ok {
		t.Fatal("Grant returned false")
	}

	if got := spawnCount(t, lazyLog); got != 0 {
		t.Fatalf("lazy server spawned %d times on Grant, want 0", got)
	}
	if got := spawnCount(t, eagerLog); got != 1 {
		t.Fatalf("eager server spawned %d times on Grant, want 1", got)
	}
	if !srv.Gateway().Status("global:eager_srv").Running {
		t.Fatal("expected eager_srv to be running immediately after Grant")
	}
	if srv.Gateway().Status("global:lazy_srv").Running {
		t.Fatal("expected lazy_srv not to be running after Grant")
	}

	var lazyGWURL string
	for _, u := range grant.UserServers {
		if u.Command != "" || len(u.Env) > 0 {
			t.Fatalf("Grant leaked raw stdio config to provider: %+v", u)
		}
		if u.Name == "lazy_srv" {
			lazyGWURL = u.GatewayURL
		}
	}

	// Verify unauthenticated request is rejected.
	unauthResp, err := http.Post(lazyGWURL, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatalf("unauthenticated request error: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", unauthResp.StatusCode)
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
	gwSess, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: lazyGWURL,
		HTTPClient: &http.Client{Transport: authorized{
			header: grant.Authorization(),
			base:   loopbackTransport(),
		}},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("connect lazy gateway: %v", err)
	}
	defer func() { _ = gwSess.Close() }()

	// First tools/list populates the 15-minute cache via ephemeral discovery and closes the lazy process.
	var listed []string
	for tool, err := range gwSess.Tools(t.Context(), nil) {
		if err != nil {
			t.Fatalf("Tools #1: %v", err)
		}
		listed = append(listed, tool.Name)
	}
	if len(listed) != 1 || listed[0] != "echo" {
		t.Fatalf("listed tools = %v, want [echo]", listed)
	}
	if srv.Gateway().Status("global:lazy_srv").Running {
		t.Fatal("expected lazy_srv not to stay running after cold tools/list")
	}
	spawnsAfterColdList := spawnCount(t, lazyLog)

	// Second tools/list within 15m TTL hits cache with zero additional spawns.
	advance(5 * time.Minute)
	for _, err := range gwSess.Tools(t.Context(), nil) {
		if err != nil {
			t.Fatalf("Tools #2: %v", err)
		}
	}
	if got := spawnCount(t, lazyLog); got != spawnsAfterColdList {
		t.Fatalf("cached tools/list caused spawn: got %d, want %d", got, spawnsAfterColdList)
	}

	// First tools/call spawns persistent subprocess and resolves secret env inside daemon.
	res, err := gwSess.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "echo",
		Arguments: map[string]any{"text": "hello"},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	text := toolResultText(res)
	if !strings.Contains(text, "hello") || !strings.Contains(text, "super-secret-value") {
		t.Fatalf("unexpected CallTool output: %s", text)
	}
	if !srv.Gateway().Status("global:lazy_srv").Running {
		t.Fatal("expected lazy_srv to be running after tools/call")
	}
	spawnsAfterCall := spawnCount(t, lazyLog)
	if spawnsAfterCall != spawnsAfterColdList+1 {
		t.Fatalf("spawnsAfterCall = %d, want %d", spawnsAfterCall, spawnsAfterColdList+1)
	}

	// Advance clock by 10+ minutes so idle sweeper evicts lazy_srv.
	advance(11 * time.Minute)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !srv.Gateway().Status("global:lazy_srv").Running {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if srv.Gateway().Status("global:lazy_srv").Running {
		t.Fatal("expected lazy_srv to be evicted after 10 minutes idle")
	}
}
