package app

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/acpregistry"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

func buildTestTarGz(t *testing.T, name, body string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func serveTestACPRegistry(t *testing.T) acpregistry.Client {
	t.Helper()
	acpScript := "#!/bin/sh\nIFS= read -r _\nprintf '%s\\n' '{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":1,\"agentInfo\":{\"name\":\"demo-agent\",\"version\":\"1.0.0\"}}}'\nIFS= read -r _\nprintf '%s\\n' '{\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"sessionId\":\"ses_1\"}}'\n"
	archive := buildTestTarGz(t, "bin/demo-acp", acpScript)
	sum := sha256.Sum256(archive)
	platform := acpregistry.HostPlatform()

	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/registry.json":
			idx := acpregistry.Index{
				Version: "1",
				Agents: []acpregistry.Agent{
					{
						ID:          "demo-agent",
						Name:        "Demo Agent",
						Version:     "1.0.0",
						Description: "Test ACP agent",
						Distribution: acpregistry.Distribution{
							Binary: map[acpregistry.Platform]acpregistry.BinaryTarget{
								platform: {
									Archive: srv.URL + "/demo.tar.gz",
									SHA256:  hex.EncodeToString(sum[:]),
									Cmd:     "./bin/demo-acp",
									Args:    []string{"--acp"},
								},
							},
						},
					},
					{
						ID:          "claude",
						Name:        "Claude ACP",
						Version:     "1.0.0",
						Description: "Conflicting driver id",
						Distribution: acpregistry.Distribution{
							Binary: map[acpregistry.Platform]acpregistry.BinaryTarget{
								platform: {
									Archive: srv.URL + "/demo.tar.gz",
									SHA256:  hex.EncodeToString(sum[:]),
									Cmd:     "./bin/demo-acp",
								},
							},
						},
					},
					{
						ID:          "unsupported-agent",
						Name:        "Unsupported Agent",
						Version:     "0.1.0",
						Description: "No distribution for this host",
						Distribution: acpregistry.Distribution{
							Binary: map[acpregistry.Platform]acpregistry.BinaryTarget{
								"plan9-mips": {Archive: srv.URL + "/demo.tar.gz", Cmd: "./bin/demo-acp"},
							},
						},
					},
				},
			}
			_ = json.NewEncoder(w).Encode(idx)
		case "/demo.tar.gz":
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return acpregistry.Client{HTTP: srv.Client(), IndexURL: srv.URL + "/registry.json"}
}

func TestAppACPRegistryListInstallAndDriverGuard(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test binary requires unix")
	}
	t.Parallel()

	home := t.TempDir()
	cfg := config.DefaultConfig(home)
	cfg.Providers = map[domain.ProviderInstanceID]config.ProviderInstanceConfig{
		"claude": {Driver: domain.DriverClaude, DisplayName: "Claude"},
	}
	if err := config.Save(cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	a, err := Open(t.Context(),
		WithHomeDir(home),
		WithDisableCheckpoints(true),
		WithACPRegistryClient(serveTestACPRegistry(t)),
	)
	if err != nil {
		t.Fatalf("open app: %v", err)
	}
	defer func() { _ = a.Close(t.Context()) }()

	agents, err := a.ListACPRegistryAgents(t.Context())
	if err != nil {
		t.Fatalf("ListACPRegistryAgents: %v", err)
	}
	if len(agents) != 3 {
		t.Fatalf("expected 3 agents, got %d", len(agents))
	}
	if agents[0].ID != "demo-agent" || agents[0].InstallsAs != acpregistry.KindBinary || agents[0].Configured {
		t.Fatalf("unexpected demo-agent entry: %+v", agents[0])
	}
	if agents[1].ID != "claude" || !agents[1].Configured {
		t.Fatalf("expected claude marked configured: %+v", agents[1])
	}
	if agents[2].ID != "unsupported-agent" || agents[2].InstallsAs != "" {
		t.Fatalf("expected unsupported-agent to have empty InstallsAs: %+v", agents[2])
	}

	probe, err := a.InstallACPRegistryAgent(t.Context(), "demo-agent")
	if err != nil {
		t.Fatalf("InstallACPRegistryAgent: %v", err)
	}
	if probe.InstanceID != "demo-agent" || !probe.Installed || !probe.Available {
		t.Fatalf("expected installed and available probe, got %+v", probe)
	}

	if _, ok := a.Registry().Get("demo-agent"); !ok {
		t.Fatal("expected demo-agent to be registered dynamically in provider.Registry")
	}

	reloaded, err := config.LoadFromDir(home)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	entry, ok := reloaded.Providers["demo-agent"]
	if !ok || !entry.Driver.SpeaksACP() {
		t.Fatalf("expected demo-agent persisted with ACP driver in config.toml, got %+v", entry)
	}
	if _, err := os.Stat(entry.Command); err != nil {
		t.Fatalf("expected installed binary at %s: %v", entry.Command, err)
	}
	if !strings.HasPrefix(entry.Command, filepath.Join(home, config.AgentsDirName, "demo-agent")) {
		t.Fatalf("expected binary under agents dir, got %s", entry.Command)
	}

	agentsAfter, err := a.ListACPRegistryAgents(t.Context())
	if err != nil {
		t.Fatalf("ListACPRegistryAgents after install: %v", err)
	}
	if !agentsAfter[0].Configured {
		t.Fatalf("expected demo-agent marked configured after install: %+v", agentsAfter[0])
	}

	if _, err := a.InstallACPRegistryAgent(t.Context(), "claude"); err == nil {
		t.Fatal("expected driver conflict error when installing agent matching non-ACP provider id")
	}
	reloaded, err = config.LoadFromDir(home)
	if err != nil {
		t.Fatalf("reload config after conflict: %v", err)
	}
	if reloaded.Providers["claude"].Driver != domain.DriverClaude {
		t.Fatalf("expected claude driver preserved, got %s", reloaded.Providers["claude"].Driver)
	}
}
