package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/buildinfo"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/acp"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/service"
	"github.com/tyk-swe/xocode/internal/tui"
)

func TestPrepareTriageRedactsSecretsAndWritesBundleFiles(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	cfg := config.DefaultConfig(homeDir)
	enabled := true
	cfg.Providers["claude"] = config.ProviderInstanceConfig{
		Driver:       domain.DriverClaude,
		DisplayName:  "Claude Code",
		Enabled:      &enabled,
		Command:      "claude",
		Args:         []string{"--config", "/Users/alice/.claude/settings.json", "--token=sk-ant-api03-secretvalue12345678901234"},
		Env:          map[string]string{"ANTHROPIC_API_KEY": "sk-ant-envsecret99998888777766665555", "CUSTOM_TOKEN": "super-secret-custom-env-val"},
		SecretEnv:    map[string]domain.SecretRef{"OPENAI_API_KEY": "sec_openaikeyrefvalue123456"},
		DefaultModel: "claude-sonnet-4-5",
	}
	cfg.Diagnostics.OTLPEndpoint = "https://traces.example.com/v1/traces?api_key=otlpquerysecret123456"
	cfg.Diagnostics.OTLPHeaders = map[string]string{
		"Authorization": "Bearer otlp-bearer-secret-98765432109876543210",
		"X-API-Key":     "otlp-header-secret-value",
	}
	cfg.TextGeneration = config.TextGenerationConfig{
		Provider:  config.TextGenProviderOpenAI,
		Model:     "gpt-4o-mini",
		APIKeyRef: "sec_textgenapikeyref999",
	}
	cfg.MCPServers = map[string]domain.MCPServerConfig{
		"github": {
			Enabled: true,
			Transport: domain.MCPServerTransport{
				Type: "http",
				URL:  "https://mcp.example.com",
				Env: []domain.MCPServerVariable{
					{Name: "MCP_TOKEN", Value: "ghp_mcpsecretvalue12345678901234567890"},
				},
				Headers: []domain.MCPServerVariable{
					{Name: "Authorization", Value: "Bearer mcp-header-secret-12345678901234567890"},
				},
				OAuth: &domain.MCPOAuthConfig{
					ClientSecret: &domain.MCPServerVariable{
						Name:  "OAUTH_SECRET",
						Value: "mcp-oauth-client-secret-value",
					},
				},
			},
		},
	}
	if err := config.Save(cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	runDir := filepath.Join(homeDir, config.RunDirName)
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatalf("mkdir run dir: %v", err)
	}
	logLines := strings.Join([]string{
		"2026-01-01T00:00:00Z INFO server started",
		"2026-01-01T00:00:01Z ERROR provider failed at /home/bob/project: Authorization: Bearer log-bearer-secret-12345678901234567890",
		"2026-01-01T00:00:02Z ERROR request failed with key sk-proj-logsecret12345678901234567890 and super-secret-custom-env-val",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(runDir, "server.log"), []byte(logLines), 0o600); err != nil {
		t.Fatalf("write server.log: %v", err)
	}

	a, err := app.Open(context.Background(),
		app.WithHomeDir(homeDir),
		app.WithExtraAdapters(mock.New()),
	)
	if err != nil {
		t.Fatalf("open app: %v", err)
	}
	defer a.Close(context.Background())

	bundle, err := a.PrepareTriage(context.Background(), app.TriageBundleInput{
		BuildInfo: buildinfo.Info{
			Version:   "1.2.3",
			Commit:    "abc123def456",
			BuildDate: "2026-01-01T00:00:00Z",
		},
	})
	if err != nil {
		t.Fatalf("PrepareTriage: %v", err)
	}
	defer os.RemoveAll(bundle.Dir)

	if bundle.Summary.BuildInfo.Version != "1.2.3" || bundle.Summary.BuildInfo.Commit != "abc123def456" {
		t.Fatalf("unexpected build info: %+v", bundle.Summary.BuildInfo)
	}
	if bundle.Summary.BuildInfo.OS == "" || bundle.Summary.BuildInfo.Arch == "" {
		t.Fatalf("expected OS and Arch in build info: %+v", bundle.Summary.BuildInfo)
	}

	forbiddenSecrets := []string{
		"sk-ant-api03-secretvalue12345678901234",
		"sk-ant-envsecret99998888777766665555",
		"super-secret-custom-env-val",
		"sec_openaikeyrefvalue123456",
		"otlpquerysecret123456",
		"otlp-bearer-secret-98765432109876543210",
		"otlp-header-secret-value",
		"sec_textgenapikeyref999",
		"ghp_mcpsecretvalue12345678901234567890",
		"mcp-header-secret-12345678901234567890",
		"mcp-oauth-client-secret-value",
		"log-bearer-secret-12345678901234567890",
		"sk-proj-logsecret12345678901234567890",
		"/Users/alice",
		"/home/bob",
	}

	bundleFiles := []string{
		bundle.PlaybookPath,
		bundle.SummaryPath,
		bundle.ContextPath,
		bundle.PromptPath,
	}
	for _, path := range bundleFiles {
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatalf("read %s: %v", path, readErr)
		}
		text := string(raw)
		for _, secret := range forbiddenSecrets {
			if strings.Contains(text, secret) {
				t.Fatalf("file %s leaked secret %q", filepath.Base(path), secret)
			}
		}
	}

	var decoded app.TriageDiagnosticSummary
	summaryRaw, err := os.ReadFile(bundle.SummaryPath)
	if err != nil {
		t.Fatalf("read summary json: %v", err)
	}
	if err := json.Unmarshal(summaryRaw, &decoded); err != nil {
		t.Fatalf("unmarshal summary json: %v", err)
	}
	if len(decoded.RecentErrors) < 2 {
		t.Fatalf("expected server.log errors in recentErrors, got %+v", decoded.RecentErrors)
	}
	if !decoded.LocalPaths.ServerLogExists {
		t.Fatalf("expected ServerLogExists=true")
	}

	playbookRaw, err := os.ReadFile(bundle.PlaybookPath)
	if err != nil {
		t.Fatalf("read playbook: %v", err)
	}
	for _, want := range []string{"tyk-swe/xocode", ".env", "explicit user confirmation"} {
		if !strings.Contains(string(playbookRaw), want) {
			t.Fatalf("expected %q in playbook", want)
		}
	}
}

func TestBuildOfflineTriageBundleCapturesStartupErrorAndRedacts(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	startupErr := errors.New("open /Users/charlie/.xocode/state.db failed: Authorization: Bearer offline-secret-token-123456789012345")

	bundle, err := app.BuildOfflineTriageBundle(context.Background(), homeDir, app.TriageBundleInput{}, startupErr)
	if err != nil {
		t.Fatalf("BuildOfflineTriageBundle: %v", err)
	}
	defer os.RemoveAll(bundle.Dir)

	if !bundle.Summary.Offline {
		t.Fatalf("expected Offline=true")
	}
	if strings.Contains(bundle.Summary.StartupError, "charlie") || strings.Contains(bundle.Summary.StartupError, "offline-secret-token") {
		t.Fatalf("startup error was not redacted: %q", bundle.Summary.StartupError)
	}
	if !strings.Contains(bundle.Prompt, bundle.Dir) {
		t.Fatalf("expected prompt to include bundle dir %q", bundle.Dir)
	}
}

func TestRedactDoctorReportScrubsProcessCommandsAndErrors(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	apiSecret := "sk-ant-" + "api03-procsecret12345678901234"
	customSecret := "custom-child-proc-secret-value"
	bearerSecret := "proc-bearer-secret-98765432109876543210"

	report := app.DoctorReport{
		HomeDir:    homeDir,
		ConfigPath: filepath.Join(homeDir, "config.toml"),
		DBPath:     filepath.Join(homeDir, "state.db"),
		Processes: service.ProcessDiagnostics{
			RootPID:   100,
			Supported: true,
			Error:     "failed reading /Users/alice/.xocode/run/pid: Authorization: Bearer " + bearerSecret,
			Processes: []service.ProcessInfo{
				{
					PID:     101,
					Command: "/Users/alice/bin/agent --api-key=" + apiSecret + " --token=" + customSecret,
				},
				{
					PID:     102,
					Command: "curl https://api.example.com/v1?api_key=queryprocsecret123 /home/bob/work",
				},
			},
		},
	}

	bundle, err := app.WriteRedactedDoctorBundleForTest(report, homeDir, []string{customSecret})
	if err != nil {
		t.Fatalf("WriteRedactedDoctorBundleForTest: %v", err)
	}
	defer os.RemoveAll(bundle.Dir)

	summaryRaw, err := os.ReadFile(bundle.SummaryPath)
	if err != nil {
		t.Fatalf("read summary json: %v", err)
	}
	summaryText := string(summaryRaw)
	for _, forbidden := range []string{
		apiSecret,
		customSecret,
		bearerSecret,
		"queryprocsecret123",
		"/Users/alice",
		"/home/bob",
	} {
		if strings.Contains(summaryText, forbidden) {
			t.Fatalf("diagnostic-summary.json leaked %q:\n%s", forbidden, summaryText)
		}
	}

	var decoded app.TriageDiagnosticSummary
	if err := json.Unmarshal(summaryRaw, &decoded); err != nil {
		t.Fatalf("unmarshal summary json: %v", err)
	}
	if !strings.Contains(decoded.Doctor.Processes.Error, "[REDACTED]") || !strings.Contains(decoded.Doctor.Processes.Error, "/Users/<user>") {
		t.Fatalf("expected redacted process error, got %q", decoded.Doctor.Processes.Error)
	}
	if len(decoded.Doctor.Processes.Processes) != 2 {
		t.Fatalf("expected 2 processes, got %d", len(decoded.Doctor.Processes.Processes))
	}
	if !strings.Contains(decoded.Doctor.Processes.Processes[0].Command, "[REDACTED]") || !strings.Contains(decoded.Doctor.Processes.Processes[0].Command, "/Users/<user>") {
		t.Fatalf("expected redacted first process command, got %q", decoded.Doctor.Processes.Processes[0].Command)
	}
	if !strings.Contains(decoded.Doctor.Processes.Processes[1].Command, "[REDACTED]") || !strings.Contains(decoded.Doctor.Processes.Processes[1].Command, "/home/<user>") {
		t.Fatalf("expected redacted second process command, got %q", decoded.Doctor.Processes.Processes[1].Command)
	}
	if !strings.Contains(report.Processes.Processes[0].Command, apiSecret) {
		t.Fatalf("expected redactDoctorReport not to mutate caller process slice")
	}
}

func TestMaterializeTriageBundleWritesLocalFilesAndRewritesPrompt(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	remoteBundle, err := app.BuildOfflineTriageBundle(context.Background(), homeDir, app.TriageBundleInput{}, errors.New("remote error"))
	if err != nil {
		t.Fatalf("BuildOfflineTriageBundle: %v", err)
	}
	defer os.RemoveAll(remoteBundle.Dir)

	if remoteBundle.Files == nil || remoteBundle.Files.Context == "" || remoteBundle.Files.Summary == "" {
		t.Fatalf("expected inline redacted files in TriageBundle, got %+v", remoteBundle.Files)
	}

	localBundle, err := app.MaterializeTriageBundle(remoteBundle)
	if err != nil {
		t.Fatalf("MaterializeTriageBundle: %v", err)
	}
	defer os.RemoveAll(localBundle.Dir)

	if localBundle.Dir == remoteBundle.Dir {
		t.Fatalf("expected materialized bundle in a new local dir, got same %q", localBundle.Dir)
	}
	if !strings.Contains(localBundle.Prompt, localBundle.Dir) || strings.Contains(localBundle.Prompt, remoteBundle.Dir) {
		t.Fatalf("expected prompt rewritten to local dir %q, got:\n%s", localBundle.Dir, localBundle.Prompt)
	}
	for _, p := range []string{localBundle.PlaybookPath, localBundle.ContextPath, localBundle.SummaryPath, localBundle.PromptPath} {
		data, readErr := os.ReadFile(p)
		if readErr != nil {
			t.Fatalf("read materialized file %s: %v", p, readErr)
		}
		if len(data) == 0 {
			t.Fatalf("expected non-empty materialized file %s", p)
		}
	}

	legacyRemote := remoteBundle
	legacyRemote.Files = nil
	legacyLocal, err := app.MaterializeTriageBundle(legacyRemote)
	if err != nil {
		t.Fatalf("MaterializeTriageBundle without inline files: %v", err)
	}
	defer os.RemoveAll(legacyLocal.Dir)
	if _, err := os.Stat(legacyLocal.SummaryPath); err != nil {
		t.Fatalf("expected fallback summary written for legacy server: %v", err)
	}
}

func TestTriageScratchThreadAdditionalDirsAllowACPClientFSReads(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	a, err := app.Open(context.Background(),
		app.WithHomeDir(homeDir),
		app.WithExtraAdapters(mock.New()),
	)
	if err != nil {
		t.Fatalf("open app: %v", err)
	}
	defer a.Close(context.Background())

	bundle, err := a.PrepareTriage(context.Background(), app.TriageBundleInput{})
	if err != nil {
		t.Fatalf("PrepareTriage: %v", err)
	}
	defer os.RemoveAll(bundle.Dir)

	backend := app.NewTUIBackend(a)
	proj, err := backend.CreateThread(context.Background(), tui.CreateThreadInput{
		Scratch:        true,
		Title:          "Triage diagnostics",
		AdditionalDirs: []string{bundle.Dir},
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	if !slices.Contains(proj.Thread.AdditionalDirs, bundle.Dir) {
		t.Fatalf("expected scratch thread AdditionalDirs to contain %q, got %v", bundle.Dir, proj.Thread.AdditionalDirs)
	}

	scratchProject, err := a.ResolveProject(context.Background(), string(proj.Thread.ProjectID))
	if err != nil {
		t.Fatalf("ResolveProject(%s): %v", proj.Thread.ProjectID, err)
	}

	clientFS := &acp.ClientFS{
		RootDir:        scratchProject.WorkspaceRoot,
		AdditionalDirs: proj.Thread.AdditionalDirs,
	}
	resp, rpcErr := clientFS.ReadTextFile(acp.ReadTextFileRequest{Path: bundle.ContextPath})
	if rpcErr != nil {
		t.Fatalf("expected ACP ClientFS to read triage context %q, got error: %+v", bundle.ContextPath, rpcErr)
	}
	if !strings.Contains(resp.Content, "xocode Diagnostic Context") {
		t.Fatalf("unexpected diagnostic context content: %q", resp.Content)
	}

	outsideFile := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret"), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	if _, rpcErr := clientFS.ReadTextFile(acp.ReadTextFileRequest{Path: outsideFile}); rpcErr == nil {
		t.Fatalf("expected ACP ClientFS to reject read outside scratch root and triage bundle dir")
	}
}
