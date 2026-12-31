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
	"os/exec"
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

func TestCLIMultiProviderSessionsAndImport(t *testing.T) {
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

	claudeDir := t.TempDir()
	claudeSlug := filepath.Join(claudeDir, "projects", "-cli-demo")
	if err := os.MkdirAll(claudeSlug, 0o755); err != nil {
		t.Fatalf("mkdir claude slug: %v", err)
	}
	repoJSON, _ := json.Marshal(repoDir)
	claudeBody := `{"type":"summary","summary":"Claude CLI Refactor","sessionId":"claude-cli-1","cwd":` + string(repoJSON) + `,"timestamp":"2026-05-01T10:00:00Z"}` + "\n" +
		`{"type":"user","sessionId":"claude-cli-1","cwd":` + string(repoJSON) + `,"timestamp":"2026-05-01T10:00:01Z","message":{"role":"user","content":"Refactor CLI"}}` + "\n" +
		`{"type":"assistant","sessionId":"claude-cli-1","cwd":` + string(repoJSON) + `,"timestamp":"2026-05-01T10:00:05Z","message":{"role":"assistant","content":[{"type":"text","text":"Done refactoring CLI."}]}}` + "\n"
	if err := os.WriteFile(filepath.Join(claudeSlug, "claude-cli-1.jsonl"), []byte(claudeBody), 0o600); err != nil {
		t.Fatalf("write claude transcript: %v", err)
	}

	codexDir := t.TempDir()
	codexDay := filepath.Join(codexDir, "sessions", "2026", "05", "02")
	if err := os.MkdirAll(codexDay, 0o755); err != nil {
		t.Fatalf("mkdir codex day: %v", err)
	}
	codexBody := `{"timestamp":"2026-05-02T11:00:00Z","type":"session_meta","payload":{"id":"codex-cli-1","cwd":` + string(repoJSON) + `}}` + "\n" +
		`{"timestamp":"2026-05-02T11:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Codex CLI Check"}]}}` + "\n"
	if err := os.WriteFile(filepath.Join(codexDay, "rollout-codex-cli-1.jsonl"), []byte(codexBody), 0o600); err != nil {
		t.Fatalf("write codex transcript: %v", err)
	}

	cfg := config.DefaultConfig(home)
	cc := cfg.Providers["claude"]
	cc.ConfigDir = claudeDir
	cfg.Providers["claude"] = cc
	xc := cfg.Providers["codex"]
	xc.ConfigDir = codexDir
	cfg.Providers["codex"] = xc
	if err := config.Save(cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	mustRunCLI(t, home, nil, "project", "add", repoDir, "--title", "MultiRepo")

	tableOut := mustRunCLI(t, home, nil, "thread", "sessions")
	if !strings.Contains(tableOut, "PROVIDER") || !strings.Contains(tableOut, "MultiRepo") ||
		!strings.Contains(tableOut, "claude-cli-1") || !strings.Contains(tableOut, "codex-cli-1") {
		t.Fatalf("unexpected cross-provider sessions table:\n%s", tableOut)
	}

	importOut := mustRunCLI(t, home, nil, "thread", "import", "claude-cli-1", "--provider", "claude", "--json")
	var imported struct {
		ThreadID     domain.ThreadID `json:"threadId"`
		MessageCount int             `json:"messageCount"`
		Title        string          `json:"title"`
	}
	if err := json.Unmarshal([]byte(importOut), &imported); err != nil {
		t.Fatalf("unmarshal import output: %v\n%s", err, importOut)
	}
	if imported.ThreadID == "" || imported.MessageCount != 2 || imported.Title != "Claude CLI Refactor" {
		t.Fatalf("unexpected imported result: %+v", imported)
	}

	reimportOut := mustRunCLI(t, home, nil, "thread", "import", "claude-cli-1", "--provider", "claude", "--json")
	var reimported struct {
		ThreadID     domain.ThreadID `json:"threadId"`
		MessageCount int             `json:"messageCount"`
	}
	if err := json.Unmarshal([]byte(reimportOut), &reimported); err != nil {
		t.Fatalf("unmarshal reimport output: %v\n%s", err, reimportOut)
	}
	if reimported.ThreadID != imported.ThreadID || reimported.MessageCount != 2 {
		t.Fatalf("expected idempotent reimport of thread %s, got %+v", imported.ThreadID, reimported)
	}
}
