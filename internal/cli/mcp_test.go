package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/cli"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/server"
)

func TestMCPCLICommands(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	cfg := config.DefaultConfig(homeDir)
	cfg.MCP = config.ExternalMCPConfig{
		BindAddress: "127.0.0.1",
		Port:        port,
	}
	if err := config.Save(cfg); err != nil {
		t.Fatalf("config.Save: %v", err)
	}

	adapters := []provider.ProviderAdapter{mock.New()}

	urlOut := mustRunCLI(t, homeDir, adapters, "mcp", "url", "--json")
	var urlPayload struct {
		Enabled bool   `json:"enabled"`
		URL     string `json:"url"`
	}
	if err := json.Unmarshal([]byte(urlOut), &urlPayload); err != nil {
		t.Fatalf("unmarshal mcp url: %v\n%s", err, urlOut)
	}
	if !urlPayload.Enabled || !strings.HasSuffix(urlPayload.URL, "/mcp") {
		t.Fatalf("unexpected mcp url payload: %+v", urlPayload)
	}

	createOut := mustRunCLI(t, homeDir, adapters, "mcp", "token", "create", "--scope", "workspace-write", "--label", "codex-cli", "--json")
	var created domain.ExternalMCPTokenCreateResult
	if err := json.Unmarshal([]byte(createOut), &created); err != nil {
		t.Fatalf("unmarshal token create: %v\n%s", err, createOut)
	}
	if created.Token.ID == "" || created.Token.Scope != domain.ExternalMCPScopeWorkspaceWrite || created.Token.Label != "codex-cli" || created.Secret == "" {
		t.Fatalf("unexpected created token: %+v", created)
	}

	listOut := mustRunCLI(t, homeDir, adapters, "mcp", "token", "list", "--json")
	var listed []domain.ExternalMCPToken
	if err := json.Unmarshal([]byte(listOut), &listed); err != nil {
		t.Fatalf("unmarshal token list: %v\n%s", err, listOut)
	}
	if len(listed) != 1 || listed[0].ID != created.Token.ID {
		t.Fatalf("unexpected token list: %+v", listed)
	}

	revokeOut := mustRunCLI(t, homeDir, adapters, "mcp", "token", "revoke", string(created.Token.ID), "--json")
	var revoked struct {
		ID      domain.ExternalMCPTokenID `json:"id"`
		Revoked bool                      `json:"revoked"`
	}
	if err := json.Unmarshal([]byte(revokeOut), &revoked); err != nil {
		t.Fatalf("unmarshal token revoke: %v\n%s", err, revokeOut)
	}
	if !revoked.Revoked || revoked.ID != created.Token.ID {
		t.Fatalf("unexpected revoke payload: %+v", revoked)
	}

	listAfterOut := mustRunCLI(t, homeDir, adapters, "mcp", "token", "list", "--json")
	var listedAfter []domain.ExternalMCPToken
	if err := json.Unmarshal([]byte(listAfterOut), &listedAfter); err != nil {
		t.Fatalf("unmarshal token list after revoke: %v\n%s", err, listAfterOut)
	}
	if len(listedAfter) != 0 {
		t.Fatalf("expected 0 active tokens after revoke, got %+v", listedAfter)
	}

	// Verify hidden internal MCP bridge commands remain registered and hidden.
	root := cli.NewRootCommand()
	for _, hiddenName := range []string{app.MCPBridgeCommand, app.ACPMCPCallCommand} {
		cmd, _, err := root.Find([]string{hiddenName})
		if err != nil || cmd == nil || cmd.Name() != hiddenName || !cmd.Hidden {
			t.Fatalf("expected hidden command %q to remain registered, got cmd=%v err=%v", hiddenName, cmd, err)
		}
	}
}

func TestClientMCPCLICommands(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	adapters := []provider.ProviderAdapter{mock.New()}

	addOut := mustRunCLI(t, homeDir, adapters,
		"mcp", "add", "my-stdio",
		"--command", "echo",
		"--arg", "hello",
		"--env", "PUBLIC_VAR=visible",
		"--env-secret", "API_TOKEN=super-secret-cli-value",
		"--json",
	)
	if strings.Contains(addOut, "super-secret-cli-value") {
		t.Fatalf("raw secret value leaked in mcp add --json output: %s", addOut)
	}
	var added domain.MCPServerView
	if err := json.Unmarshal([]byte(addOut), &added); err != nil {
		t.Fatalf("unmarshal mcp add: %v\n%s", err, addOut)
	}
	if added.Name != "my-stdio" || !added.Enabled || added.Transport.Type != "stdio" || added.Transport.Command != "echo" {
		t.Fatalf("unexpected added server: %+v", added)
	}

	listOut := mustRunCLI(t, homeDir, adapters, "mcp", "list", "--json")
	var listed domain.MCPServerListResult
	if err := json.Unmarshal([]byte(listOut), &listed); err != nil {
		t.Fatalf("unmarshal mcp list: %v\n%s", err, listOut)
	}
	if len(listed.Servers) != 1 || listed.ActiveCount != 1 {
		t.Fatalf("unexpected mcp list: %+v", listed)
	}

	getOut := mustRunCLI(t, homeDir, adapters, "mcp", "get", "my-stdio")
	if strings.Contains(getOut, "super-secret-cli-value") {
		t.Fatalf("raw secret value leaked in mcp get output: %s", getOut)
	}
	if !strings.Contains(getOut, "my-stdio") || !strings.Contains(getOut, "PUBLIC_VAR = visible") || !strings.Contains(getOut, "<secret:") {
		t.Fatalf("expected visible PUBLIC_VAR and redacted secret ref in mcp get output:\n%s", getOut)
	}

	disableOut := mustRunCLI(t, homeDir, adapters, "mcp", "disable", "my-stdio", "--json")
	var disabled domain.MCPServerView
	if err := json.Unmarshal([]byte(disableOut), &disabled); err != nil {
		t.Fatalf("unmarshal mcp disable: %v\n%s", err, disableOut)
	}
	if disabled.Enabled {
		t.Fatalf("expected my-stdio disabled, got %+v", disabled)
	}

	enableOut := mustRunCLI(t, homeDir, adapters, "mcp", "enable", "my-stdio", "--json")
	var enabled domain.MCPServerView
	if err := json.Unmarshal([]byte(enableOut), &enabled); err != nil {
		t.Fatalf("unmarshal mcp enable: %v\n%s", err, enableOut)
	}
	if !enabled.Enabled {
		t.Fatalf("expected my-stdio enabled, got %+v", enabled)
	}

	mustRunCLI(t, homeDir, adapters,
		"mcp", "add", "remote-docs",
		"--url", "https://docs.example.test/mcp",
		"--oauth",
		"--oauth-client-id", "cli-client",
		"--json",
	)
	authStatusOut := mustRunCLI(t, homeDir, adapters, "mcp", "auth", "status", "remote-docs", "--json")
	var oauthStatus domain.MCPOAuthStatus
	if err := json.Unmarshal([]byte(authStatusOut), &oauthStatus); err != nil {
		t.Fatalf("unmarshal auth status: %v\n%s", err, authStatusOut)
	}
	if !oauthStatus.Configured || oauthStatus.Authenticated || oauthStatus.ClientID != "cli-client" {
		t.Fatalf("unexpected oauth status: %+v", oauthStatus)
	}

	rmOut := mustRunCLI(t, homeDir, adapters, "mcp", "remove", "my-stdio", "--json")
	if !strings.Contains(rmOut, `"removed": true`) {
		t.Fatalf("unexpected mcp remove output: %s", rmOut)
	}
}

func TestMCPImportFromInstalledAgents(t *testing.T) {
	claudeDir, codexDir := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	t.Setenv("CODEX_HOME", codexDir)
	writeFile := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	writeFile(filepath.Join(claudeDir, ".claude.json"), `{"mcpServers":{
		"files":{"command":"npx","args":["files-mcp"],"env":{"API_TOKEN":"claude-env-value"}},
		"tracker":{"type":"sse","url":"https://tracker.example.test/mcp","headers":{"Authorization":"Bearer claude-header-value"}},
		"taken":{"command":"other"},
		"inline":{"command":"npx","args":["srv","--token","inline-arg-value"]}
	}}`)
	writeFile(filepath.Join(codexDir, "config.toml"), `
[mcp_servers.search]
command = "search-mcp"
enabled = false
[mcp_servers.search.env]
SEARCH_KEY = "codex-env-value"
[mcp_servers.bearer]
url = "https://bearer.example.test/mcp"
bearer_token_env_var = "BEARER_TOKEN"
`)
	secretValues := []string{"claude-env-value", "claude-header-value", "inline-arg-value", "codex-env-value"}

	homeDir := t.TempDir()
	adapters := []provider.ProviderAdapter{mock.New()}
	mustRunCLI(t, homeDir, adapters, "mcp", "add", "taken", "--command", "echo")

	type importResult struct {
		Imported []struct {
			Name string `json:"name"`
		} `json:"imported"`
		Skipped []struct {
			Name string `json:"name"`
		} `json:"skipped"`
	}
	listServers := func() map[string]domain.MCPServerView {
		t.Helper()
		var listed domain.MCPServerListResult
		if err := json.Unmarshal([]byte(mustRunCLI(t, homeDir, adapters, "mcp", "list", "--json")), &listed); err != nil {
			t.Fatalf("unmarshal mcp list: %v", err)
		}
		out := make(map[string]domain.MCPServerView, len(listed.Servers))
		for _, srv := range listed.Servers {
			out[srv.Name] = srv
		}
		return out
	}

	previewOut := mustRunCLI(t, homeDir, adapters, "mcp", "import", "--dry-run", "--json")
	var preview importResult
	if err := json.Unmarshal([]byte(previewOut), &preview); err != nil {
		t.Fatalf("unmarshal import preview: %v\n%s", err, previewOut)
	}
	var imported, skipped []string
	for _, srv := range preview.Imported {
		imported = append(imported, srv.Name)
	}
	for _, srv := range preview.Skipped {
		skipped = append(skipped, srv.Name)
	}
	if !slices.Equal(imported, []string{"files", "tracker", "search"}) || !slices.Equal(skipped, []string{"inline", "taken", "bearer"}) {
		t.Fatalf("unexpected preview: imported=%v skipped=%v", imported, skipped)
	}
	for _, value := range secretValues {
		if strings.Contains(previewOut, value) {
			t.Fatalf("preview leaked %q:\n%s", value, previewOut)
		}
	}
	if got := listServers(); len(got) != 1 {
		t.Fatalf("dry run changed servers: %+v", got)
	}

	mustRunCLI(t, homeDir, adapters, "mcp", "import")
	servers := listServers()
	if len(servers) != 4 || servers["taken"].Transport.Command != "echo" {
		t.Fatalf("unexpected servers after import: %+v", servers)
	}
	files, tracker, search := servers["files"], servers["tracker"], servers["search"]
	if !files.Enabled || files.Transport.Command != "npx" || !slices.Equal(files.Transport.Args, []string{"files-mcp"}) ||
		len(files.Transport.Env) != 1 || files.Transport.Env[0].Name != "API_TOKEN" || files.Transport.Env[0].SecretRef == "" {
		t.Fatalf("unexpected stdio import: %+v", files)
	}
	if tracker.Transport.Type != "http" || tracker.Transport.URL != "https://tracker.example.test/mcp" ||
		len(tracker.Transport.Headers) != 1 || tracker.Transport.Headers[0].Name != "Authorization" || tracker.Transport.Headers[0].SecretRef == "" {
		t.Fatalf("unexpected http import: %+v", tracker)
	}
	if search.Enabled || search.Transport.Command != "search-mcp" || len(search.Transport.Env) != 1 || search.Transport.Env[0].SecretRef == "" {
		t.Fatalf("unexpected codex import: %+v", search)
	}
	saved, err := os.ReadFile(config.ConfigPath(homeDir))
	if err != nil {
		t.Fatalf("read config.toml: %v", err)
	}
	for _, value := range secretValues {
		if strings.Contains(string(saved), value) {
			t.Fatalf("config.toml contains plaintext %q:\n%s", value, saved)
		}
	}
}

func TestOpenBrowserURLValidation(t *testing.T) {
	t.Parallel()

	for _, valid := range []string{
		"https://auth.example.com/authorize?state=123",
		"http://127.0.0.1:43210/callback",
		"http://localhost:8080/login",
	} {
		if _, err := cli.ValidateBrowserURLForTest(valid); err != nil {
			t.Fatalf("ValidateBrowserURLForTest(%q) unexpected error: %v", valid, err)
		}
	}

	for _, invalid := range []string{
		"",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"data:text/html,<script>alert(1)</script>",
		"ftp://example.com/file",
		"https://user:pass@example.com/auth",
		"https://example.com/auth\nmalicious",
	} {
		if err := cli.OpenBrowserURLForTest(invalid); err == nil {
			t.Fatalf("OpenBrowserURLForTest(%q) succeeded, want error", invalid)
		}
	}
}

func TestCLIMCPOAuthLoginBareCodeCustomRedirectAndCodeFlag(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	var mu sync.Mutex
	var lastRedirectURI string
	var lastCodeVerifier string
	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"authorization_endpoint": srvURL + "/authorize",
			"token_endpoint":         srvURL + "/token",
		})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		mu.Lock()
		lastRedirectURI = r.FormValue("redirect_uri")
		lastCodeVerifier = r.FormValue("code_verifier")
		mu.Unlock()
		if r.FormValue("code") == "" || r.FormValue("code_verifier") == "" {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "cli-oauth-token",
			"token_type":    "Bearer",
			"refresh_token": "cli-oauth-refresh",
			"expires_in":    3600,
		})
	})
	oauthSrv := httptest.NewServer(mux)
	t.Cleanup(oauthSrv.Close)
	srvURL = oauthSrv.URL

	homeDir := t.TempDir()
	srv, err := server.Start(ctx, homeDir,
		app.WithExtraAdapters(mock.New()),
		app.WithHTTPClient(oauthSrv.Client()),
		app.WithDisableCheckpoints(true),
	)
	if err != nil {
		t.Fatalf("server.Start: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	runWithOpts := func(extra []cli.Option, args ...string) (string, string, error) {
		var stdout, stderr bytes.Buffer
		opts := append([]cli.Option{
			withTestServer(),
			cli.WithStreams(&stdout, &stderr),
		}, extra...)
		cmd := cli.NewRootCommand(opts...)
		cmd.SetArgs(append([]string{"--home", homeDir}, args...))
		err := cmd.ExecuteContext(ctx)
		return stdout.String(), stderr.String(), err
	}

	if out, stderr, err := runWithOpts(nil,
		"mcp", "add", "docs",
		"--url", srvURL+"/mcp",
		"--oauth",
		"--oauth-client-id", "cli-client",
		"--json",
	); err != nil {
		t.Fatalf("mcp add: %v\n%s%s", err, out, stderr)
	}

	out, stderr, err := runWithOpts([]cli.Option{
		cli.WithStdin(strings.NewReader("bare-code-123\n")),
		cli.WithInteractiveCheck(func(io.Reader, io.Writer) bool { return true }),
	}, "mcp", "auth", "login", "docs", "--no-browser", "--json")
	if err == nil || !strings.Contains(err.Error(), "state mismatch") {
		t.Fatalf("expected bare code without state to fail with state mismatch, got err=%v out=%s stderr=%s", err, out, stderr)
	}

	pr, pw := io.Pipe()
	type cliRes struct {
		out    string
		stderr string
		err    error
	}
	resCh := make(chan cliRes, 1)
	var stderrBuf bytes.Buffer
	var stderrMu sync.Mutex
	stderrWriter := &lockedWriter{mu: &stderrMu, w: &stderrBuf}
	go func() {
		var stdout bytes.Buffer
		cmd := cli.NewRootCommand(
			withTestServer(),
			cli.WithStreams(&stdout, stderrWriter),
			cli.WithStdin(pr),
			cli.WithInteractiveCheck(func(io.Reader, io.Writer) bool { return true }),
		)
		cmd.SetArgs([]string{"--home", homeDir, "mcp", "auth", "login", "docs", "--no-browser"})
		runErr := cmd.ExecuteContext(ctx)
		stderrMu.Lock()
		se := stderrBuf.String()
		stderrMu.Unlock()
		resCh <- cliRes{out: stdout.String(), stderr: se, err: runErr}
	}()

	var authState string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		stderrMu.Lock()
		se := stderrBuf.String()
		stderrMu.Unlock()
		if idx := strings.Index(se, "state="); idx >= 0 {
			rest := se[idx+len("state="):]
			if end := strings.IndexAny(rest, "& \r\n"); end >= 0 {
				authState = rest[:end]
			} else {
				authState = rest
			}
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if authState == "" {
		_ = pw.Close()
		t.Fatalf("did not observe authorization URL state in CLI stderr")
	}

	_, _ = io.WriteString(pw, "bare-code-without-state\n")
	_, _ = io.WriteString(pw, "code=retried-code-123&state="+url.QueryEscape(authState)+"\n")
	_ = pw.Close()

	interactiveRes := <-resCh
	if interactiveRes.err != nil {
		t.Fatalf("interactive retry login failed: %v\nstdout:\n%s\nstderr:\n%s", interactiveRes.err, interactiveRes.out, interactiveRes.stderr)
	}
	if !strings.Contains(interactiveRes.stderr, "state mismatch") || !strings.Contains(interactiveRes.out, "Authenticated: true") {
		t.Fatalf("expected retry error on stderr and authenticated status on stdout, got stdout=%q stderr=%q", interactiveRes.out, interactiveRes.stderr)
	}

	if _, _, err := runWithOpts(nil, "mcp", "auth", "logout", "docs", "--json"); err != nil {
		t.Fatalf("mcp auth logout: %v", err)
	}

	start := time.Now()
	_, customStderr, err := runWithOpts([]cli.Option{
		cli.WithInteractiveCheck(func(io.Reader, io.Writer) bool { return false }),
	}, "mcp", "auth", "login", "docs", "--redirect-url", "https://app.example.com/cb", "--timeout", "10s")
	if err == nil || !strings.Contains(err.Error(), "no local callback listener") {
		t.Fatalf("expected immediate error for custom --redirect-url without code, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("custom --redirect-url blocked for %v, expected immediate return", elapsed)
	}
	customState := ""
	if idx := strings.Index(customStderr, "state="); idx >= 0 {
		rest := customStderr[idx+len("state="):]
		if end := strings.IndexAny(rest, "& \r\n"); end >= 0 {
			customState = rest[:end]
		} else {
			customState = rest
		}
	}
	if customState == "" {
		t.Fatalf("expected authorization URL state in custom redirect stderr:\n%s", customStderr)
	}

	out, stderr, err = runWithOpts(nil, "mcp", "auth", "login", "docs", "--code", "manual-code-456", "--state", customState, "--json")
	if err != nil {
		t.Fatalf("mcp auth login --code --state failed: %v\n%s%s", err, out, stderr)
	}
	var status2 domain.MCPOAuthStatus
	if err := json.Unmarshal([]byte(out), &status2); err != nil {
		t.Fatalf("unmarshal --code status: %v\n%s", err, out)
	}
	if !status2.Authenticated {
		t.Fatalf("expected authenticated after --code --state, got %+v", status2)
	}
	mu.Lock()
	gotRedirect := lastRedirectURI
	gotVerifier := lastCodeVerifier
	mu.Unlock()
	if gotRedirect != "https://app.example.com/cb" || gotVerifier == "" {
		t.Fatalf("expected original flow redirect_uri & verifier, got redirect=%q verifier=%q", gotRedirect, gotVerifier)
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
