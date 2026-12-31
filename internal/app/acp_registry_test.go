package app

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/acpregistry"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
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

func TestInstallACPRegistryAgentPreservesSecretEnvIsolationAndWiredAdapter(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test binary requires unix")
	}
	t.Parallel()

	envCheckScript := `#!/bin/sh
if [ "$API_TOKEN" != "super-secret-acp-token" ]; then
  echo "missing API_TOKEN=$API_TOKEN" >&2
  exit 1
fi
IFS= read -r _
printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentInfo":{"name":"demo-agent","version":"2.0.0"}}}'
IFS= read -r _
printf '%s\n' '{"jsonrpc":"2.0","id":2,"result":{"sessionId":"ses_ok"}}'
`
	archive := buildTestTarGz(t, "bin/demo-acp", envCheckScript)
	sum := sha256.Sum256(archive)
	platform := acpregistry.HostPlatform()

	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/registry.json":
			idx := acpregistry.Index{
				Version: "1",
				Agents: []acpregistry.Agent{{
					ID:      "demo-agent",
					Name:    "Demo Agent",
					Version: "2.0.0",
					Distribution: acpregistry.Distribution{
						Binary: map[acpregistry.Platform]acpregistry.BinaryTarget{
							platform: {
								Archive: srv.URL + "/demo.tar.gz",
								SHA256:  hex.EncodeToString(sum[:]),
								Cmd:     "./bin/demo-acp",
							},
						},
					},
				}},
			}
			_ = json.NewEncoder(w).Encode(idx)
		case "/demo.tar.gz":
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	home := t.TempDir()
	configDir := filepath.Join(t.TempDir(), "xdg-config")

	a, err := Open(t.Context(),
		WithHomeDir(home),
		WithDisableCheckpoints(true),
		WithACPRegistryClient(acpregistry.Client{HTTP: srv.Client(), IndexURL: srv.URL + "/registry.json"}),
	)
	if err != nil {
		t.Fatalf("open app: %v", err)
	}
	defer func() { _ = a.Close(t.Context()) }()

	secretRef, err := a.secrets.Put(t.Context(), "super-secret-acp-token")
	if err != nil {
		t.Fatalf("secrets.Put: %v", err)
	}
	if _, err := a.UpdateConfig(func(cfg *config.Config) error {
		cfg.Providers["demo-agent"] = config.ProviderInstanceConfig{
			Driver:          domain.DriverACP,
			DisplayName:     "Custom Demo",
			Command:         "/nonexistent/v1",
			SecretEnv:       map[string]domain.SecretRef{"API_TOKEN": secretRef},
			ConfigDir:       configDir,
			DefaultModel:    "demo-model",
			RegistryVersion: "1.0.0",
		}
		return nil
	}); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}

	probe, err := a.InstallACPRegistryAgent(t.Context(), "demo-agent")
	if err != nil {
		t.Fatalf("InstallACPRegistryAgent: %v", err)
	}
	if !probe.Installed || !probe.Available {
		t.Fatalf("expected secret-wired probe to succeed, got %+v", probe)
	}

	reloaded, err := config.LoadFromDir(home)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	got := reloaded.Providers["demo-agent"]
	if got.SecretEnv["API_TOKEN"] != secretRef {
		t.Fatalf("SecretEnv[API_TOKEN] = %q, want %q", got.SecretEnv["API_TOKEN"], secretRef)
	}
	if got.ConfigDir != configDir {
		t.Fatalf("ConfigDir = %q, want %q", got.ConfigDir, configDir)
	}
	if got.RegistryVersion != "2.0.0" {
		t.Fatalf("RegistryVersion = %q, want 2.0.0", got.RegistryVersion)
	}

	preserved := registryProviderConfig(
		config.ProviderInstanceConfig{
			SecretEnv:  map[string]domain.SecretRef{"API_TOKEN": secretRef},
			ConfigDir:  configDir,
			ShadowHome: "/tmp/shadow",
		},
		acpregistry.Agent{ID: "demo-agent", Name: "Demo Agent", Version: "2.0.0"},
		domain.DriverACP,
		acpregistry.Launch{Command: "/bin/demo"},
	)
	if preserved.ShadowHome != "/tmp/shadow" || preserved.ConfigDir != configDir || preserved.SecretEnv["API_TOKEN"] != secretRef {
		t.Fatalf("registryProviderConfig dropped user fields: %+v", preserved)
	}
}

func TestImportNativeSessionValidationAndCwdPreservation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fake ACP agent requires unix sh")
	}
	t.Parallel()

	home := t.TempDir()
	projectDir := t.TempDir()
	subDir := filepath.Join(projectDir, "subdir")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("mkdir subdir: %v", err)
	}

	makeAgent := func(name string, supportsResume bool) string {
		scriptPath := filepath.Join(t.TempDir(), name+".sh")
		capsJSON := `{}`
		if supportsResume {
			capsJSON = `{"sessionCapabilities":{"resume":{},"list":{}}}`
		}
		script := `#!/bin/sh
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":2,"agentInfo":{"name":"` + name + `","version":"1.0.0"},"agentCapabilities":` + capsJSON + `}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"probe-sess"}}\n' "$id"
      ;;
  esac
done
`
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatalf("write script %s: %v", name, err)
		}
		return scriptPath
	}

	cfg := config.DefaultConfig(home)
	cfg.Providers["acp-no-resume"] = config.ProviderInstanceConfig{
		Driver:      domain.DriverACP,
		DisplayName: "No Resume ACP",
		Command:     makeAgent("no-resume", false),
	}
	cfg.Providers["acp-resume"] = config.ProviderInstanceConfig{
		Driver:      domain.DriverACP,
		DisplayName: "Resume ACP",
		Command:     makeAgent("resume", true),
	}

	a, err := Open(t.Context(), WithHomeDir(home), WithConfig(cfg), WithDisableCheckpoints(true))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = a.Close(t.Context()) })

	proj, _, err := a.EnsureProject(t.Context(), projectDir)
	if err != nil {
		t.Fatalf("EnsureProject: %v", err)
	}

	if _, err := a.ImportNativeSession(t.Context(), ImportNativeSessionInput{
		ProviderInstanceID: "claude",
		NativeSessionID:    "nonexistent-claude-sess",
		Project:            string(proj.ID),
	}); err == nil || !errors.Is(err, provider.ErrNativeSessionNotFound) {
		t.Fatalf("expected ErrNativeSessionNotFound for missing claude transcript, got %v", err)
	}

	if _, err := a.ImportNativeSession(t.Context(), ImportNativeSessionInput{
		ProviderInstanceID: "acp-no-resume",
		NativeSessionID:    "native-1",
		Project:            string(proj.ID),
	}); err == nil || !strings.Contains(err.Error(), "does not support native session resume") {
		t.Fatalf("expected non-resumable ACP provider rejection, got %v", err)
	}

	if _, err := a.ImportNativeSession(t.Context(), ImportNativeSessionInput{
		ProviderInstanceID: "acp-resume",
		NativeSessionID:    "native-1",
		Project:            string(proj.ID),
		Cwd:                filepath.Join(projectDir, "does-not-exist"),
	}); err == nil {
		t.Fatalf("expected invalid session cwd rejection")
	}

	cmdID := domain.CommandID("cmd_app_import_1")
	imported, err := a.ImportNativeSession(t.Context(), ImportNativeSessionInput{
		CommandID:          cmdID,
		ProviderInstanceID: "acp-resume",
		NativeSessionID:    "native-1",
		Project:            string(proj.ID),
		Cwd:                subDir,
	})
	if err != nil {
		t.Fatalf("ImportNativeSession: %v", err)
	}
	if imported.Thread.WorktreePath == "" || imported.Thread.WorktreeOwned {
		t.Fatalf("expected preserved non-owned WorktreePath for subdir cwd, got path=%q owned=%v", imported.Thread.WorktreePath, imported.Thread.WorktreeOwned)
	}

	replayed, err := a.ImportNativeSession(t.Context(), ImportNativeSessionInput{
		CommandID:          cmdID,
		ProviderInstanceID: "acp-resume",
		NativeSessionID:    "native-1",
		Project:            string(proj.ID),
		Cwd:                subDir,
	})
	if err != nil {
		t.Fatalf("replayed ImportNativeSession: %v", err)
	}
	if replayed.Thread.ID != imported.Thread.ID {
		t.Fatalf("expected idempotent replay to return thread %s, got %s", imported.Thread.ID, replayed.Thread.ID)
	}
}

func TestListAndImportNativeSessionsMultiProvider(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("find git: %v", err)
	}
	binDir := t.TempDir()
	if err := os.Symlink(gitPath, filepath.Join(binDir, filepath.Base(gitPath))); err != nil {
		t.Fatalf("symlink git: %v", err)
	}
	t.Setenv("PATH", binDir)

	home := t.TempDir()
	repoDir := t.TempDir()
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_SYSTEM=/dev/null",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# demo\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "init")

	subDir := filepath.Join(repoDir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}

	claudeDir := t.TempDir()
	claudeSlug := filepath.Join(claudeDir, "projects", "-demo")
	if err := os.MkdirAll(claudeSlug, 0o755); err != nil {
		t.Fatalf("mkdir claude slug: %v", err)
	}
	claudeFile := filepath.Join(claudeSlug, "claude-s1.jsonl")
	claudeInitial := `{"type":"user","sessionId":"claude-s1","cwd":` + jsonQuote(subDir) + `,"timestamp":"2026-05-01T10:00:00Z","message":{"role":"user","content":"Audit auth flow"}}` + "\n" +
		`{"type":"assistant","sessionId":"claude-s1","cwd":` + jsonQuote(subDir) + `,"timestamp":"2026-05-01T10:00:10Z","message":{"role":"assistant","content":[{"type":"text","text":"Auth flow looks clean."}]}}` + "\n"
	if err := os.WriteFile(claudeFile, []byte(claudeInitial), 0o600); err != nil {
		t.Fatalf("write claude file: %v", err)
	}

	codexDir := t.TempDir()
	codexDay := filepath.Join(codexDir, "sessions", "2026", "05", "02")
	if err := os.MkdirAll(codexDay, 0o755); err != nil {
		t.Fatalf("mkdir codex day: %v", err)
	}
	codexFile := filepath.Join(codexDay, "rollout-codex-s1.jsonl")
	codexBody := `{"timestamp":"2026-05-02T11:00:00Z","type":"session_meta","payload":{"id":"codex-s1","cwd":` + jsonQuote(repoDir) + `}}` + "\n" +
		`{"timestamp":"2026-05-02T11:00:05Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Add codex tests"}]}}` + "\n" +
		`{"timestamp":"2026-05-02T11:00:15Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Added codex tests."}]}}` + "\n"
	if err := os.WriteFile(codexFile, []byte(codexBody), 0o600); err != nil {
		t.Fatalf("write codex file: %v", err)
	}

	piDir := t.TempDir()
	piSub := filepath.Join(piDir, "sessions", "demo")
	if err := os.MkdirAll(piSub, 0o755); err != nil {
		t.Fatalf("mkdir pi sessions: %v", err)
	}
	piFile := filepath.Join(piSub, "2026-05-03_pi-s1.jsonl")
	piBody := `{"type":"session","version":3,"id":"pi-s1","timestamp":"2026-05-03T12:00:00Z","cwd":` + jsonQuote(repoDir) + `}` + "\n" +
		`{"type":"message","id":"m1","timestamp":"2026-05-03T12:00:05Z","message":{"role":"user","content":"Review pi parser"}}` + "\n" +
		`{"type":"message","id":"m2","parentId":"m1","timestamp":"2026-05-03T12:00:15Z","message":{"role":"assistant","content":"Pi parser reviewed."}}` + "\n"
	if err := os.WriteFile(piFile, []byte(piBody), 0o600); err != nil {
		t.Fatalf("write pi file: %v", err)
	}

	cfg := config.DefaultConfig(home)
	claudeCfg := cfg.Providers["claude"]
	claudeCfg.ConfigDir = claudeDir
	cfg.Providers["claude"] = claudeCfg
	codexCfg := cfg.Providers["codex"]
	codexCfg.ConfigDir = codexDir
	cfg.Providers["codex"] = codexCfg
	cfg.Providers["pi"] = config.ProviderInstanceConfig{
		Driver:      domain.DriverPi,
		DisplayName: "Pi",
		Command:     "pi",
		ConfigDir:   piDir,
	}

	a, err := Open(t.Context(), WithHomeDir(home), WithConfig(cfg), WithDisableCheckpoints(true))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = a.Close(t.Context()) })

	proj, _, err := a.EnsureProject(t.Context(), repoDir)
	if err != nil {
		t.Fatalf("EnsureProject: %v", err)
	}

	listed, err := a.ListNativeSessions(t.Context(), ListNativeSessionsInput{})
	if err != nil {
		t.Fatalf("ListNativeSessions (cross-provider): %v", err)
	}
	if len(listed) != 3 {
		t.Fatalf("expected 3 sessions across claude/codex/pi, got %d: %+v", len(listed), listed)
	}
	for _, s := range listed {
		if s.ProjectID != proj.ID {
			t.Fatalf("session %s (%s) ProjectID = %q, want %q", s.SessionID, s.ProviderInstanceID, s.ProjectID, proj.ID)
		}
		if s.GitRoot != proj.WorkspaceRoot {
			t.Fatalf("session %s GitRoot = %q, want %q", s.SessionID, s.GitRoot, proj.WorkspaceRoot)
		}
	}

	importedClaude, err := a.ImportNativeSession(t.Context(), ImportNativeSessionInput{
		ProviderInstanceID: "claude",
		NativeSessionID:    "claude-s1",
	})
	if err != nil {
		t.Fatalf("ImportNativeSession(claude): %v", err)
	}
	if importedClaude.Thread.ProjectID != proj.ID || len(importedClaude.Messages) != 2 {
		t.Fatalf("unexpected imported claude thread: project=%s msgs=%d", importedClaude.Thread.ProjectID, len(importedClaude.Messages))
	}

	claudeUpdated := claudeInitial +
		`{"type":"user","sessionId":"claude-s1","cwd":` + jsonQuote(subDir) + `,"timestamp":"2026-05-01T10:05:00Z","message":{"role":"user","content":"Follow up in CLI"}}` + "\n"
	if err := os.WriteFile(claudeFile, []byte(claudeUpdated), 0o600); err != nil {
		t.Fatalf("append claude turn: %v", err)
	}
	reimportedClaude, err := a.ImportNativeSession(t.Context(), ImportNativeSessionInput{
		ProviderInstanceID: "claude",
		NativeSessionID:    "claude-s1",
	})
	if err != nil {
		t.Fatalf("re-import claude: %v", err)
	}
	if reimportedClaude.Thread.ID != importedClaude.Thread.ID || len(reimportedClaude.Messages) != 3 {
		t.Fatalf("expected incremental append on thread %s with 3 messages, got id=%s msgs=%d", importedClaude.Thread.ID, reimportedClaude.Thread.ID, len(reimportedClaude.Messages))
	}

	importedCodex, err := a.ImportNativeSession(t.Context(), ImportNativeSessionInput{
		ProviderInstanceID: "codex",
		NativeSessionID:    "codex-s1",
	})
	if err != nil {
		t.Fatalf("ImportNativeSession(codex): %v", err)
	}
	if importedCodex.Thread.ProjectID != proj.ID || len(importedCodex.Messages) != 2 {
		t.Fatalf("unexpected imported codex thread: project=%s msgs=%d", importedCodex.Thread.ProjectID, len(importedCodex.Messages))
	}

	importedPi, err := a.ImportNativeSession(t.Context(), ImportNativeSessionInput{
		ProviderInstanceID: "pi",
		NativeSessionID:    "pi-s1",
	})
	if err != nil {
		t.Fatalf("ImportNativeSession(pi): %v", err)
	}
	if importedPi.Thread.ProjectID != proj.ID || len(importedPi.Messages) != 2 {
		t.Fatalf("unexpected imported pi thread: project=%s msgs=%d", importedPi.Thread.ProjectID, len(importedPi.Messages))
	}
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
