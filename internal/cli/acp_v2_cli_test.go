package cli_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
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
	"github.com/tyk-swe/xocode/internal/cli"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

func tarGzSingle(t *testing.T, name, body string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{
		Name:     name,
		Mode:     0o755,
		Size:     int64(len(body)),
		Typeflag: tar.TypeReg,
	}); err != nil {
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

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func runCLIWithOpts(t *testing.T, homeDir string, opts []cli.Option, args ...string) (string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	allOpts := append([]cli.Option{cli.WithStreams(&stdout, &stderr)}, opts...)
	cmd := cli.NewRootCommand(allOpts...)
	cmd.SetArgs(append([]string{"--home", homeDir}, args...))
	err := cmd.ExecuteContext(context.Background())
	return stdout.String(), stderr.String(), err
}

func TestCLIProviderUpdatesAndUpgradePreservesUserConfig(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script binary test")
	}

	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "npx"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	v1Bin := tarGzSingle(t, "bin/agent", "#!/bin/sh\necho v1\n")
	v2Bin := tarGzSingle(t, "bin/agent", "#!/bin/sh\necho v2\n")
	platform := acpregistry.HostPlatform()

	var currentIdx acpregistry.Index
	var baseURL string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/registry.json":
			_ = json.NewEncoder(w).Encode(currentIdx)
		case "/v1.tar.gz":
			_, _ = w.Write(v1Bin)
		case "/v2.tar.gz":
			_, _ = w.Write(v2Bin)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	baseURL = srv.URL

	regClient := acpregistry.Client{HTTP: srv.Client(), IndexURL: baseURL + "/registry.json"}
	opts := []cli.Option{cli.WithACPRegistry(regClient)}

	currentIdx = acpregistry.Index{
		Version: "1",
		Agents: []acpregistry.Agent{
			{
				ID:      "demo-bin",
				Name:    "Demo Bin",
				Version: "1.0.0",
				Distribution: acpregistry.Distribution{
					Binary: map[acpregistry.Platform]acpregistry.BinaryTarget{
						platform: {Archive: baseURL + "/v1.tar.gz", Cmd: "./bin/agent", SHA256: sha256Hex(v1Bin)},
					},
				},
			},
			{
				ID:      "demo-npx",
				Name:    "Demo NPX",
				Version: "1.0.0",
				Distribution: acpregistry.Distribution{
					NPX: &acpregistry.PackageTarget{Package: "@acme/demo@1.0.0", Args: []string{"--acp"}},
				},
			},
		},
	}

	home := t.TempDir()
	for _, id := range []string{"demo-bin", "demo-npx"} {
		if out, stderr, err := runCLIWithOpts(t, home, opts, "provider", "install", id, "-q"); err != nil {
			t.Fatalf("install %s: %v\n%s%s", id, err, out, stderr)
		}
	}

	// Customize user overrides in config.toml.
	cfg, err := config.LoadFromDir(home)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	binCfg := cfg.Providers["demo-bin"]
	binCfg.DisplayName = "My Custom Bin"
	binCfg.DefaultModel = "custom-model"
	binCfg.Models = []string{"custom-model", "other-model"}
	binCfg.Workdir = "/tmp/custom-work"
	binCfg.AuthMethod = "api-key"
	binCfg.Env = map[string]string{"USER_TOKEN": "keep-me"}
	binCfg.SecretEnv = map[string]domain.SecretRef{"API_KEY": "sec_keep_123"}
	binCfg.ConfigDir = "/tmp/custom-config"
	cfg.Providers["demo-bin"] = binCfg
	if err := config.Save(cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	// Publish v2.0.0 in the registry.
	currentIdx = acpregistry.Index{
		Version: "1",
		Agents: []acpregistry.Agent{
			{
				ID:      "demo-bin",
				Name:    "Demo Bin",
				Version: "2.0.0",
				Distribution: acpregistry.Distribution{
					Binary: map[acpregistry.Platform]acpregistry.BinaryTarget{
						platform: {Archive: baseURL + "/v2.tar.gz", Cmd: "./bin/agent", SHA256: sha256Hex(v2Bin)},
					},
				},
			},
			{
				ID:      "demo-npx",
				Name:    "Demo NPX",
				Version: "2.0.0",
				Distribution: acpregistry.Distribution{
					NPX: &acpregistry.PackageTarget{Package: "@acme/demo@2.0.0", Args: []string{"--acp"}},
				},
			},
		},
	}

	out, stderr, err := runCLIWithOpts(t, home, opts, "provider", "updates", "--json")
	if err != nil {
		t.Fatalf("provider updates: %v\n%s%s", err, out, stderr)
	}
	var statuses []acpregistry.UpdateStatus
	if err := json.Unmarshal([]byte(out), &statuses); err != nil {
		t.Fatalf("unmarshal updates: %v\n%s", err, out)
	}
	if len(statuses) != 2 || !statuses[0].UpdateAvailable || !statuses[1].UpdateAvailable {
		t.Fatalf("expected 2 available updates, got %+v", statuses)
	}

	out, stderr, err = runCLIWithOpts(t, home, opts, "provider", "upgrade", "--all", "--json")
	if err != nil {
		t.Fatalf("provider upgrade --all: %v\n%s%s", err, out, stderr)
	}

	updatedCfg, err := config.LoadFromDir(home)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	gotBin := updatedCfg.Providers["demo-bin"]
	if gotBin.RegistryVersion != "2.0.0" || !strings.Contains(gotBin.Command, filepath.Join("demo-bin", "2.0.0")) {
		t.Fatalf("binary provider not upgraded: %+v", gotBin)
	}
	if gotBin.DisplayName != "My Custom Bin" || gotBin.DefaultModel != "custom-model" || len(gotBin.Models) != 2 ||
		gotBin.Workdir != "/tmp/custom-work" || gotBin.AuthMethod != "api-key" || gotBin.Env["USER_TOKEN"] != "keep-me" ||
		gotBin.SecretEnv["API_KEY"] != "sec_keep_123" || gotBin.ConfigDir != "/tmp/custom-config" {
		t.Fatalf("user overrides were not preserved on upgrade: %+v", gotBin)
	}
	gotNpx := updatedCfg.Providers["demo-npx"]
	if gotNpx.RegistryVersion != "2.0.0" || len(gotNpx.Args) < 2 || gotNpx.Args[1] != "@acme/demo@2.0.0" {
		t.Fatalf("npx provider not upgraded: %+v", gotNpx)
	}
}

func TestCLIProviderUpgradeAllSkipsNonRegistryLocalProviders(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script binary test")
	}

	v1Bin := tarGzSingle(t, "bin/agent", "#!/bin/sh\necho v1\n")
	v2Bin := tarGzSingle(t, "bin/agent", "#!/bin/sh\necho v2\n")
	platform := acpregistry.HostPlatform()

	var currentIdx acpregistry.Index
	var baseURL string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/registry.json":
			_ = json.NewEncoder(w).Encode(currentIdx)
		case "/v1.tar.gz":
			_, _ = w.Write(v1Bin)
		case "/v2.tar.gz":
			_, _ = w.Write(v2Bin)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	baseURL = srv.URL

	regClient := acpregistry.Client{HTTP: srv.Client(), IndexURL: baseURL + "/registry.json"}
	opts := []cli.Option{cli.WithACPRegistry(regClient)}

	currentIdx = acpregistry.Index{
		Version: "1",
		Agents: []acpregistry.Agent{
			{
				ID:      "demo-bin",
				Name:    "Demo Bin",
				Version: "1.0.0",
				Distribution: acpregistry.Distribution{
					Binary: map[acpregistry.Platform]acpregistry.BinaryTarget{
						platform: {Archive: baseURL + "/v1.tar.gz", Cmd: "./bin/agent", SHA256: sha256Hex(v1Bin)},
					},
				},
			},
			{
				ID:      "opencode",
				Name:    "OpenCode",
				Version: "2.0.0",
				Distribution: acpregistry.Distribution{
					NPX: &acpregistry.PackageTarget{Package: "opencode@2.0.0", Args: []string{"acp"}},
				},
			},
		},
	}

	home := t.TempDir()
	if out, stderr, err := runCLIWithOpts(t, home, opts, "provider", "install", "demo-bin", "-q"); err != nil {
		t.Fatalf("install demo-bin: %v\n%s%s", err, out, stderr)
	}

	cfg, err := config.LoadFromDir(home)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cfg.Providers["opencode"] = config.ProviderInstanceConfig{
		Driver:      domain.DriverOpenCode,
		DisplayName: "Homebrew OpenCode",
		Command:     "/opt/homebrew/bin/opencode",
		Args:        []string{"acp"},
	}
	if err := config.Save(cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	currentIdx.Agents[0].Version = "2.0.0"
	currentIdx.Agents[0].Distribution.Binary[platform] = acpregistry.BinaryTarget{
		Archive: baseURL + "/v2.tar.gz",
		Cmd:     "./bin/agent",
		SHA256:  sha256Hex(v2Bin),
	}

	out, stderr, err := runCLIWithOpts(t, home, opts, "provider", "updates", "--json")
	if err != nil {
		t.Fatalf("provider updates: %v\n%s%s", err, out, stderr)
	}
	var statuses []acpregistry.UpdateStatus
	if err := json.Unmarshal([]byte(out), &statuses); err != nil {
		t.Fatalf("unmarshal updates: %v\n%s", err, out)
	}
	if len(statuses) != 1 || statuses[0].ID != "demo-bin" {
		t.Fatalf("expected only registry-managed demo-bin in updates, got %+v", statuses)
	}

	out, stderr, err = runCLIWithOpts(t, home, opts, "provider", "upgrade", "--all", "--json")
	if err != nil {
		t.Fatalf("provider upgrade --all: %v\n%s%s", err, out, stderr)
	}

	reloaded, err := config.LoadFromDir(home)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if reloaded.Providers["demo-bin"].RegistryVersion != "2.0.0" {
		t.Fatalf("expected demo-bin upgraded to 2.0.0, got %+v", reloaded.Providers["demo-bin"])
	}
	gotLocal := reloaded.Providers["opencode"]
	if gotLocal.Command != "/opt/homebrew/bin/opencode" || gotLocal.RegistryVersion != "" {
		t.Fatalf("upgrade --all overwrote user-managed local provider: %+v", gotLocal)
	}

	if _, _, err := runCLIWithOpts(t, home, opts, "provider", "upgrade", "opencode"); err == nil {
		t.Fatalf("expected explicit upgrade of non-registry local provider to fail")
	}
}

func TestCLIThreadSessionsAndImportNativeACP(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fake ACP agent requires unix sh")
	}

	home := t.TempDir()
	repoDir := t.TempDir()
	agentScript := filepath.Join(t.TempDir(), "fake-acp.sh")
	script := `#!/bin/sh
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*)
      id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":2,"agentInfo":{"name":"fake-acp","version":"2.0.0"},"agentCapabilities":{"sessionCapabilities":{"list":{},"resume":{}}}}}\n' "$id"
      ;;
    *'"method":"session/list"'*)
      id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessions":[{"sessionId":"native-sess-1","title":"Refactor auth","cwd":"%s"},{"sessionId":"native-sess-2","title":"Fix tests","cwd":"%s"}]}}\n' "$id" "` + repoDir + `" "` + repoDir + `"
      ;;
  esac
done
`
	if err := os.WriteFile(agentScript, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake acp script: %v", err)
	}

	cfg := config.DefaultConfig(home)
	cfg.Providers["fake-acp"] = config.ProviderInstanceConfig{
		Driver:      domain.DriverACP,
		DisplayName: "Fake ACP",
		Command:     agentScript,
	}
	if err := config.Save(cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	mustRunCLI(t, home, nil, "project", "add", repoDir, "--title", "Demo")

	out := mustRunCLI(t, home, nil, "thread", "sessions", "--provider", "fake-acp", "--project", "Demo", "--json")
	var sessions []provider.NativeSessionInfo
	if err := json.Unmarshal([]byte(out), &sessions); err != nil {
		t.Fatalf("unmarshal sessions: %v\n%s", err, out)
	}
	if len(sessions) != 2 || sessions[0].SessionID != "native-sess-1" || sessions[1].SessionID != "native-sess-2" {
		t.Fatalf("unexpected native sessions: %+v", sessions)
	}

	importOut := mustRunCLI(t, home, nil, "thread", "import",
		"native-sess-1",
		"--provider", "fake-acp",
		"--project", "Demo",
		"--title", "Continued Auth Work",
		"--json",
	)
	var imported struct {
		ThreadID        domain.ThreadID `json:"threadId"`
		Title           string          `json:"title"`
		NativeSessionID string          `json:"nativeSessionId"`
	}
	if err := json.Unmarshal([]byte(importOut), &imported); err != nil {
		t.Fatalf("unmarshal imported thread: %v\n%s", err, importOut)
	}
	if imported.ThreadID == "" || imported.Title != "Continued Auth Work" || imported.NativeSessionID != "native-sess-1" {
		t.Fatalf("unexpected imported response: %+v", imported)
	}

	showOut := mustRunCLI(t, home, nil, "thread", "show", string(imported.ThreadID), "--json")
	var proj domain.ThreadProjection
	if err := json.Unmarshal([]byte(showOut), &proj); err != nil {
		t.Fatalf("unmarshal thread show: %v\n%s", err, showOut)
	}
	if proj.Thread.ActiveProviderThreadID == nil {
		t.Fatalf("imported thread missing ActiveProviderThreadID: %+v", proj.Thread)
	}
	var found bool
	for _, pt := range proj.ProviderThreads {
		if pt.ID == *proj.Thread.ActiveProviderThreadID && pt.NativeThreadRef != nil && pt.NativeThreadRef.NativeID == "native-sess-1" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("imported thread missing linked NativeThreadRef=native-sess-1: %+v", proj.ProviderThreads)
	}

	subDir := filepath.Join(repoDir, "nested")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	t.Chdir(repoDir)

	defaultImportOut := mustRunCLI(t, home, nil, "thread", "import",
		"native-sess-default-proj",
		"--provider", "fake-acp",
		"--json",
	)
	var defaultImported struct {
		ThreadID  domain.ThreadID  `json:"threadId"`
		ProjectID domain.ProjectID `json:"projectId"`
	}
	if err := json.Unmarshal([]byte(defaultImportOut), &defaultImported); err != nil {
		t.Fatalf("unmarshal default-project import: %v\n%s", err, defaultImportOut)
	}
	if defaultImported.ThreadID == "" || defaultImported.ProjectID != proj.Thread.ProjectID {
		t.Fatalf("expected default-project import to resolve project %s, got %+v", proj.Thread.ProjectID, defaultImported)
	}

	relCwdOut := mustRunCLI(t, home, nil, "thread", "import",
		"native-sess-rel-cwd",
		"--provider", "fake-acp",
		"--project", "Demo",
		"--cwd", "./nested",
		"--json",
	)
	var relImported struct {
		ThreadID domain.ThreadID `json:"threadId"`
	}
	if err := json.Unmarshal([]byte(relCwdOut), &relImported); err != nil {
		t.Fatalf("unmarshal relative-cwd import: %v\n%s", err, relCwdOut)
	}
	relShowOut := mustRunCLI(t, home, nil, "thread", "show", string(relImported.ThreadID), "--json")
	var relProj domain.ThreadProjection
	if err := json.Unmarshal([]byte(relShowOut), &relProj); err != nil {
		t.Fatalf("unmarshal relative-cwd thread show: %v\n%s", err, relShowOut)
	}
	wantSubDir, err := filepath.EvalSymlinks(subDir)
	if err != nil {
		wantSubDir = subDir
	}
	if relProj.Thread.WorktreePath != wantSubDir {
		t.Fatalf("relative --cwd WorktreePath = %q, want %q", relProj.Thread.WorktreePath, wantSubDir)
	}
}
