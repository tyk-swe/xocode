package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofrs/flock"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/cli"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/rpc"
	"github.com/tyk-swe/xocode/internal/server"
	"github.com/tyk-swe/xocode/internal/service"
)

func TestCLIServerCommandsWhileStarting(t *testing.T) {
	home := t.TempDir()
	lock := flock.New(rpc.RunPath(home, "server.lock"))
	if err := os.MkdirAll(filepath.Dir(lock.Path()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := lock.Lock(); err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	if out := mustRunCLI(t, home, nil, "server", "status"); !strings.Contains(out, "starting") {
		t.Fatalf("status during startup: %s", out)
	}
	for _, action := range []string{"stop", "restart"} {
		out, _, err := runCLI(t, home, nil, "server", action)
		if err == nil || !strings.Contains(err.Error(), "starting or stopping") {
			t.Errorf("server %s during startup = %q, %v", action, out, err)
		}
	}
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	if out := mustRunCLI(t, home, nil, "server", "status"); !strings.Contains(out, "stopped") {
		t.Fatalf("status after exit: %s", out)
	}
}

func TestCLIServiceLifecycleAndDoctorHostHealth(t *testing.T) {
	home := t.TempDir()
	svcDir := t.TempDir()

	out, stderr, err := runCLI(t, home, nil, "service", "install", "--no-activate", "--service-dir", svcDir, "--port", "7420")
	if err != nil {
		t.Fatalf("service install: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(out, "xocode.service") || !strings.Contains(out, "service.env") {
		t.Fatalf("unexpected service install output:\n%s", out)
	}

	out, stderr, err = runCLI(t, home, nil, "service", "status", "--no-activate", "--service-dir", svcDir)
	if err != nil {
		t.Fatalf("service status: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(out, "installed=true") {
		t.Fatalf("unexpected service status output:\n%s", out)
	}

	out, stderr, err = runCLI(t, home, nil, "service", "protect", "--no-activate", "--service-dir", svcDir)
	if err != nil {
		t.Fatalf("service protect: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(strings.ToLower(out), "protect") {
		t.Fatalf("unexpected service protect output:\n%s", out)
	}

	out, stderr, err = runCLI(t, home, nil, "service", "uninstall", "--no-activate", "--service-dir", svcDir)
	if err != nil {
		t.Fatalf("service uninstall: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(strings.ToLower(out), "uninstalled") {
		t.Fatalf("unexpected service uninstall output:\n%s", out)
	}

	// Start a server so doctor and trace summary work cleanly against it.
	srv, err := server.Start(context.Background(), home, app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
	if err != nil {
		t.Fatalf("server.Start: %v", err)
	}
	defer srv.Close()

	docOut, stderr, err := runCLI(t, home, nil, "doctor")
	if err != nil {
		t.Fatalf("doctor: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(docOut, "Host Resources:") {
		t.Fatalf("expected Host Resources section in doctor output:\n%s", docOut)
	}

	traceOut, stderr, err := runCLI(t, home, nil, "trace", "summary")
	if err != nil {
		t.Fatalf("trace summary: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(traceOut, "Runs:") {
		t.Fatalf("unexpected trace summary output:\n%s", traceOut)
	}
}

func TestCLIPairAndEnvironmentLink(t *testing.T) {
	remoteHome := t.TempDir()
	localHome := t.TempDir()

	srv, err := server.StartWithConfig(context.Background(), remoteHome, server.ListenConfig{
		Host:       "0.0.0.0",
		RequireTLS: true,
	}, app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
	if err != nil {
		t.Fatalf("server.StartWithConfig: %v", err)
	}
	defer srv.Close()

	pairOut, stderr, err := runCLI(t, remoteHome, nil, "--json", "pair", "--scope", "operate", "--label", "laptop")
	if err != nil {
		t.Fatalf("pair: %v (stderr=%s)", err, stderr)
	}
	var paired struct {
		ID             string `json:"id"`
		Scope          string `json:"scope"`
		Token          string `json:"token"`
		TLSFingerprint string `json:"tlsFingerprint"`
	}
	if err := json.Unmarshal([]byte(pairOut), &paired); err != nil {
		t.Fatalf("parse pair json: %v\n%s", err, pairOut)
	}
	if paired.Token == "" || paired.TLSFingerprint == "" || paired.Scope != "operate" {
		t.Fatalf("unexpected pair payload: %+v", paired)
	}

	ep := srv.Endpoint()
	remoteURL := "https://127.0.0.1:" + strings.Split(ep.DialAddr(), ":")[1]
	deadLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve dead port: %v", err)
	}
	deadURL := "https://" + deadLn.Addr().String()
	_ = deadLn.Close()

	linkOut, stderr, err := runCLI(t, localHome, nil, "environment", "link", "workstation",
		"--url", deadURL, "--url", remoteURL, "--token", paired.Token, "--fingerprint", paired.TLSFingerprint, "--scope", "operate")
	if err != nil {
		t.Fatalf("environment link: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(linkOut, "Linked environment workstation") || !strings.Contains(linkOut, remoteURL) {
		t.Fatalf("unexpected link output:\n%s", linkOut)
	}

	if cfgRaw, err := os.ReadFile(config.ConfigPath(localHome)); err == nil && strings.Contains(string(cfgRaw), paired.Token) {
		t.Fatalf("config.toml must not store raw peer tokens")
	}

	// Execute a CLI command against the linked remote environment via --env.
	remoteDoc, stderr, err := runCLI(t, localHome, nil, "--env", "workstation", "doctor")
	if err != nil {
		t.Fatalf("--env workstation doctor: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(remoteDoc, "Host Resources:") {
		t.Fatalf("unexpected remote doctor output:\n%s", remoteDoc)
	}

	if _, _, err := runCLI(t, localHome, nil, "--env", "workstation", "doctor", "--fix"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("operate token ran remote maintenance or returned the wrong error: %v", err)
	}
	for _, args := range [][]string{{"server", "stop"}, {"config", "set", "runtime_mode", "full-access"}, {"environment", "unlink", "workstation"}} {
		if _, _, err := runCLI(t, localHome, nil, append([]string{"--env", "workstation"}, args...)...); err == nil || !strings.Contains(err.Error(), "--env") {
			t.Fatalf("remote invocation of %v did not reject local operation: %v", args, err)
		}
	}
	listOut, stderr, err := runCLI(t, localHome, nil, "environment", "list")
	if err != nil {
		t.Fatalf("environment list: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(listOut, "workstation") || !strings.Contains(listOut, "connected") {
		t.Fatalf("expected connected workstation in list:\n%s", listOut)
	}
	if strings.Contains(listOut, paired.Token) {
		t.Fatalf("environment list leaked raw pairing token:\n%s", listOut)
	}

	probeOut, stderr, err := runCLI(t, localHome, nil, "environment", "probe", "workstation")
	if err != nil {
		t.Fatalf("environment probe: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(probeOut, "status=connected") {
		t.Fatalf("unexpected probe output:\n%s", probeOut)
	}

	t.Run("remote env prompt without -C or --scratch fails before CreateThread", func(t *testing.T) {
		called := false
		var stdout, stderr bytes.Buffer
		root := cli.NewRootCommand(
			withTestServer(app.WithWorkerCount(2)),
			cli.WithStreams(&stdout, &stderr),
			cli.WithInteractiveCheck(func(io.Reader, io.Writer) bool { return true }),
			cli.WithTUIRunner(func(context.Context, cli.TUIRequest) error {
				called = true
				return nil
			}),
		)
		root.SetArgs([]string{"--home", localHome, "--env", "workstation", "fix tests"})
		err := root.ExecuteContext(context.Background())
		if err == nil {
			t.Fatalf("expected error for remote --env prompt without -C or --scratch")
		}
		if called {
			t.Fatalf("expected TUI runner not to be called")
		}
		if !strings.Contains(err.Error(), "-C") || !strings.Contains(err.Error(), "--scratch") {
			t.Fatalf("expected error instructing user to pass -C or --scratch, got: %v", err)
		}
	})

	t.Run("remote env skips local os.Stat on --add-dir", func(t *testing.T) {
		var gotReq cli.TUIRequest
		called := false
		var stdout, stderr bytes.Buffer
		root := cli.NewRootCommand(
			withTestServer(app.WithWorkerCount(2)),
			cli.WithStreams(&stdout, &stderr),
			cli.WithInteractiveCheck(func(io.Reader, io.Writer) bool { return true }),
			cli.WithTUIRunner(func(_ context.Context, req cli.TUIRequest) error {
				called = true
				gotReq = req
				return nil
			}),
		)
		root.SetArgs([]string{"--home", localHome, "--env", "workstation", "--add-dir", "/remote-only-nonexistent"})
		if err := root.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("expected remote --add-dir to skip local stat, got: %v", err)
		}
		if !called || gotReq.InitialDraft == nil {
			t.Fatalf("expected draft TUI launch, got called=%v req=%+v", called, gotReq)
		}
		if len(gotReq.InitialDraft.AdditionalDirs) != 1 || gotReq.InitialDraft.AdditionalDirs[0] != "/remote-only-nonexistent" {
			t.Fatalf("unexpected remote draft AdditionalDirs: %v", gotReq.InitialDraft.AdditionalDirs)
		}
	})

	unlinkOut, stderr, err := runCLI(t, localHome, nil, "environment", "unlink", "workstation")
	if err != nil {
		t.Fatalf("environment unlink: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(unlinkOut, "remoteRevoked=true") {
		t.Fatalf("expected remoteRevoked=true in unlink output:\n%s", unlinkOut)
	}

	if _, err := client.DialRemote(context.Background(), config.PeerEnvironment{
		Name:           "revoked",
		URL:            remoteURL,
		Token:          paired.Token,
		TLSFingerprint: paired.TLSFingerprint,
	}); err == nil {
		t.Fatalf("expected remote pairing token to be revoked after unlink")
	}
}
func TestCLIProviderAddACPRemotePeerAndAgentEnv(t *testing.T) {
	remoteHome := t.TempDir()
	localHome := t.TempDir()

	srv, err := server.StartWithConfig(context.Background(), remoteHome, server.ListenConfig{
		Host:       "0.0.0.0",
		RequireTLS: true,
	}, app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
	if err != nil {
		t.Fatalf("server.StartWithConfig: %v", err)
	}
	defer srv.Close()

	pairOut, stderr, err := runCLI(t, remoteHome, nil, "--json", "pair", "--scope", "full-access", "--label", "laptop")
	if err != nil {
		t.Fatalf("pair: %v (stderr=%s)", err, stderr)
	}
	var paired struct {
		Token          string `json:"token"`
		TLSFingerprint string `json:"tlsFingerprint"`
	}
	if err := json.Unmarshal([]byte(pairOut), &paired); err != nil {
		t.Fatalf("parse pair json: %v\n%s", err, pairOut)
	}

	ep := srv.Endpoint()
	remoteURL := "https://127.0.0.1:" + strings.Split(ep.DialAddr(), ":")[1]
	if _, stderr, err := runCLI(t, localHome, nil, "environment", "link", "remote-peer",
		"--url", remoteURL, "--token", paired.Token, "--fingerprint", paired.TLSFingerprint, "--scope", "full-access"); err != nil {
		t.Fatalf("environment link: %v (stderr=%s)", err, stderr)
	}

	addOut, stderr, err := runCLI(t, localHome, nil, "provider", "add-acp", "my-agent",
		"--command", "echo", "--agent-env", "FOO=bar", "--env", "remote-peer")
	if err != nil {
		t.Fatalf("provider add-acp --env remote-peer: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(addOut, `Saved ACP provider "my-agent"`) {
		t.Fatalf("unexpected add-acp output:\n%s", addOut)
	}

	remoteCfg, err := config.LoadFromDir(remoteHome)
	if err != nil {
		t.Fatalf("load remote config: %v", err)
	}
	prov, ok := remoteCfg.Providers["my-agent"]
	if !ok {
		t.Fatalf("expected my-agent saved on remote peer, got providers: %+v", remoteCfg.Providers)
	}
	if prov.Env["FOO"] != "bar" {
		t.Fatalf("expected FOO=bar in remote provider env, got %+v", prov.Env)
	}
}

func TestCLISSHHelperSubcommands(t *testing.T) {
	home := t.TempDir()

	portOut, stderr, err := runCLI(t, home, nil, "__ssh-helper", "pick-port")
	if err != nil {
		t.Fatalf("pick-port: %v (stderr=%s)", err, stderr)
	}
	if strings.TrimSpace(portOut) == "" {
		t.Fatalf("expected non-empty port from pick-port")
	}

	verOut, stderr, err := runCLI(t, home, nil, "--json", "__ssh-helper", "version")
	if err != nil {
		t.Fatalf("version: %v (stderr=%s)", err, stderr)
	}
	var ver struct {
		Version  string `json:"version"`
		Protocol int    `json:"protocol"`
		OS       string `json:"os"`
		Arch     string `json:"arch"`
	}
	if err := json.Unmarshal([]byte(verOut), &ver); err != nil {
		t.Fatalf("parse version json: %v\n%s", err, verOut)
	}
	if ver.Version == "" || ver.Protocol <= 0 || ver.OS == "" || ver.Arch == "" {
		t.Fatalf("unexpected version payload: %+v", ver)
	}

	ownedOut, stderr, err := runCLI(t, home, nil, "__ssh-helper", "home-owned")
	if err != nil {
		t.Fatalf("home-owned: %v (stderr=%s)", err, stderr)
	}
	if strings.TrimSpace(ownedOut) != "ok" {
		t.Fatalf("unexpected home-owned output: %q", ownedOut)
	}

	if _, _, err := runCLI(t, home, nil, "__ssh-helper", "runtime-port"); err == nil {
		t.Fatal("expected runtime-port to fail when server is stopped")
	}

	srv, err := server.Start(context.Background(), home, app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
	if err != nil {
		t.Fatalf("server.Start: %v", err)
	}
	defer srv.Close()

	rtOut, stderr, err := runCLI(t, home, nil, "--json", "__ssh-helper", "runtime-port")
	if err != nil {
		t.Fatalf("runtime-port while running: %v (stderr=%s)", err, stderr)
	}
	var ep struct {
		Host    string `json:"host"`
		Port    int    `json:"port"`
		Token   string `json:"token"`
		PID     int    `json:"pid"`
		Version int    `json:"version"`
	}
	if err := json.Unmarshal([]byte(rtOut), &ep); err != nil {
		t.Fatalf("parse runtime-port json: %v\n%s", err, rtOut)
	}
	if ep.Host != "127.0.0.1" || ep.Port != srv.Endpoint().Port || ep.Token != srv.Endpoint().Token {
		t.Fatalf("unexpected runtime-port endpoint: %+v (want port=%d)", ep, srv.Endpoint().Port)
	}

	waitOut, stderr, err := runCLI(t, home, nil, "--json", "__ssh-helper", "wait-ready", "--timeout", "3s")
	if err != nil {
		t.Fatalf("wait-ready: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(waitOut, srv.Endpoint().Token) {
		t.Fatalf("wait-ready output missing server token:\n%s", waitOut)
	}
}

func TestCLIEnvironmentLinkSSHFlags(t *testing.T) {
	home := t.TempDir()

	if _, _, err := runCLI(t, home, nil, "environment", "link", "bad", "--ssh", "devbox", "--url", "https://example.com"); err == nil || !strings.Contains(err.Error(), "cannot be combined") {
		t.Fatalf("expected mutual exclusivity error for --ssh + --url, got: %v", err)
	}
	if _, _, err := runCLI(t, home, nil, "environment", "link", "bad", "--remote-home", "~/.xocode"); err == nil || !strings.Contains(err.Error(), "require --ssh") {
		t.Fatalf("expected error for --remote-home without --ssh, got: %v", err)
	}

	linkOut, stderr, err := runCLI(t, home, nil, "environment", "link", "devbox",
		"--ssh", "devbox-alias", "--remote-home", "~/.xocode-dev", "--binary-url", "https://releases.example.com/v0.1.0", "--no-verify")
	if err != nil {
		t.Fatalf("environment link --ssh --no-verify: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(linkOut, "Linked environment devbox (ssh://devbox-alias)") {
		t.Fatalf("unexpected link output:\n%s", linkOut)
	}

	listOut, stderr, err := runCLI(t, home, nil, "environment", "list")
	if err != nil {
		t.Fatalf("environment list: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(listOut, "devbox") || !strings.Contains(listOut, "ssh://devbox-alias") {
		t.Fatalf("unexpected environment list output:\n%s", listOut)
	}

	if _, stderr, err := runCLI(t, home, nil, "environment", "unlink", "devbox"); err != nil {
		t.Fatalf("environment unlink: %v (stderr=%s)", err, stderr)
	}
}

func TestCLIEnvironmentSSHPeerMigrationProbeAndUnlinkByEnvID(t *testing.T) {
	home := t.TempDir()
	envID := domain.NewEnvironmentID()
	cfg := config.DefaultConfig(home)
	cfg.Peers = map[string]config.PeerEnvironment{
		"legacy-ssh": {
			Name:          "legacy-ssh",
			EnvironmentID: envID,
			SSHTarget:     "127.0.0.1",
			Scope:         config.PairingScopeOperate,
		},
	}
	if err := config.Save(cfg); err != nil {
		t.Fatalf("config.Save: %v", err)
	}

	listOut, stderr, err := runCLI(t, home, nil, "environment", "list")
	if err != nil {
		t.Fatalf("environment list: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(listOut, "legacy-ssh") || !strings.Contains(listOut, "ssh://127.0.0.1") || !strings.Contains(listOut, string(envID)) {
		t.Fatalf("expected migrated legacy SSH peer in list:\n%s", listOut)
	}

	// Unlinking by environment ID succeeds for SSH peers.
	unlinkOut, stderr, err := runCLI(t, home, nil, "environment", "unlink", string(envID))
	if err != nil {
		t.Fatalf("environment unlink by envID: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(unlinkOut, "Unlinked environment legacy-ssh") {
		t.Fatalf("unexpected unlink output:\n%s", unlinkOut)
	}

	afterOut, stderr, err := runCLI(t, home, nil, "environment", "list")
	if err != nil {
		t.Fatalf("environment list after unlink: %v (stderr=%s)", err, stderr)
	}
	if strings.Contains(afterOut, "legacy-ssh") {
		t.Fatalf("expected legacy-ssh to be removed after unlink:\n%s", afterOut)
	}
}

type cliRoundTripFunc func(*http.Request) (*http.Response, error)

func (fn cliRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestCLITailscaleServeStatusServiceAndDoctor(t *testing.T) {
	home := t.TempDir()
	svcDir := t.TempDir()

	var (
		mu         sync.Mutex
		routeProxy string
	)
	runner := func(_ context.Context, args ...string) ([]byte, []byte, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case len(args) >= 2 && args[0] == "status" && args[1] == "--json":
			return []byte(`{"BackendState":"Running","Self":{"DNSName":"devbox.tailnet.ts.net.","CapMap":{"https":[]}}}`), nil, nil
		case len(args) >= 3 && args[0] == "serve" && args[1] == "status" && args[2] == "--json":
			if routeProxy == "" {
				return []byte(`{}`), nil, nil
			}
			raw, _ := json.Marshal(map[string]any{
				"TCP": map[string]any{"443": map[string]any{"HTTPS": true}},
				"Web": map[string]any{
					"devbox.tailnet.ts.net:443": map[string]any{
						"Handlers": map[string]any{"/": map[string]any{"Proxy": routeProxy}},
					},
				},
			})
			return raw, nil, nil
		case len(args) >= 5 && args[0] == "serve" && args[1] == "--bg":
			routeProxy = args[len(args)-1]
			return nil, nil, nil
		case len(args) >= 4 && args[0] == "serve" && args[len(args)-1] == "off":
			routeProxy = ""
			return nil, nil, nil
		default:
			return nil, []byte("unexpected command"), fmt.Errorf("unexpected tailscale command: %v", args)
		}
	}
	httpClient := &http.Client{
		Timeout: 5 * time.Second,
		Transport: cliRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			mu.Lock()
			target := routeProxy
			mu.Unlock()
			if target == "" {
				return nil, fmt.Errorf("no route")
			}
			proxied, err := http.NewRequestWithContext(req.Context(), req.Method, target+req.URL.RequestURI(), req.Body)
			if err != nil {
				return nil, err
			}
			proxied.Header = req.Header.Clone()
			return http.DefaultTransport.RoundTrip(proxied)
		}),
	}

	srv, err := server.StartWithConfig(context.Background(), home, server.ListenConfig{
		TailscaleServe:          true,
		TailscaleRunner:         runner,
		TailscaleHTTPClient:     httpClient,
		TailscaleRepairInterval: 40 * time.Millisecond,
	}, app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
	if err != nil {
		t.Fatalf("server.StartWithConfig: %v", err)
	}
	defer srv.Close()

	statusText, stderr, err := runCLI(t, home, nil, "server", "status")
	if err != nil {
		t.Fatalf("server status: %v (stderr=%s)", err, stderr)
	}
	for _, want := range []string{"Server running (pid", "https://devbox.tailnet.ts.net", "Tailscale Serve:", "healthy", "port 443", "holder ours"} {
		if !strings.Contains(statusText, want) {
			t.Fatalf("expected %q in server status output:\n%s", want, statusText)
		}
	}

	statusJSON, stderr, err := runCLI(t, home, nil, "server", "status", "--json")
	if err != nil {
		t.Fatalf("server status --json: %v (stderr=%s)", err, stderr)
	}
	var srvStatus struct {
		Running        bool                            `json:"running"`
		PID            int                             `json:"pid"`
		PublicURL      string                          `json:"publicUrl"`
		TailscaleServe *app.DoctorTailscaleServeStatus `json:"tailscaleServe"`
	}
	if err := json.Unmarshal([]byte(statusJSON), &srvStatus); err != nil {
		t.Fatalf("unmarshal server status --json: %v\n%s", err, statusJSON)
	}
	if !srvStatus.Running || srvStatus.PublicURL != "https://devbox.tailnet.ts.net" || srvStatus.TailscaleServe == nil || srvStatus.TailscaleServe.Status != "healthy" {
		t.Fatalf("unexpected server status --json payload: %+v", srvStatus)
	}

	svcOut, stderr, err := runCLI(t, home, nil, "service", "status", "--no-activate", "--service-dir", svcDir)
	if err != nil {
		t.Fatalf("service status: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(svcOut, "https://devbox.tailnet.ts.net") {
		t.Fatalf("expected PublicURL in service status output:\n%s", svcOut)
	}

	svcJSON, stderr, err := runCLI(t, home, nil, "service", "status", "--no-activate", "--service-dir", svcDir, "--json")
	if err != nil {
		t.Fatalf("service status --json: %v (stderr=%s)", err, stderr)
	}
	var svcInfo service.Info
	if err := json.Unmarshal([]byte(svcJSON), &svcInfo); err != nil {
		t.Fatalf("unmarshal service status --json: %v\n%s", err, svcJSON)
	}
	if svcInfo.PublicURL != "https://devbox.tailnet.ts.net" {
		t.Fatalf("service.Info.PublicURL = %q, want https://devbox.tailnet.ts.net", svcInfo.PublicURL)
	}

	docOut, stderr, err := runCLI(t, home, nil, "doctor")
	if err != nil {
		t.Fatalf("doctor: %v (stderr=%s)", err, stderr)
	}
	for _, want := range []string{"Tailscale Serve:", "healthy", "https://devbox.tailnet.ts.net", "HTTPS Port:", "443", "Route Holder:", "ours", "Last Check:"} {
		if !strings.Contains(docOut, want) {
			t.Fatalf("expected %q in doctor output:\n%s", want, docOut)
		}
	}

	otherListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen other service: %v", err)
	}
	defer otherListener.Close()
	otherPort := otherListener.Addr().(*net.TCPAddr).Port
	mu.Lock()
	routeProxy = "http://127.0.0.1:" + strconv.Itoa(otherPort)
	mu.Unlock()

	var degradedReport app.DoctorReport
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		docJSON, _, docErr := runCLI(t, home, nil, "doctor", "--json")
		if json.Unmarshal([]byte(docJSON), &degradedReport) == nil &&
			degradedReport.TailscaleServe != nil &&
			degradedReport.TailscaleServe.Status == "degraded" &&
			docErr != nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if degradedReport.Healthy || degradedReport.TailscaleServe == nil || degradedReport.TailscaleServe.Status != "degraded" {
		t.Fatalf("expected degraded doctor report after route takeover, got %+v", degradedReport)
	}

	degradedStatus, _, err := runCLI(t, home, nil, "server", "status")
	if err != nil {
		t.Fatalf("server status while degraded: %v", err)
	}
	if !strings.Contains(degradedStatus, "degraded") || !strings.Contains(degradedStatus, "Last Error:") {
		t.Fatalf("expected degraded status and Last Error in server status:\n%s", degradedStatus)
	}
}
