package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/mock"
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
		BuildInfo: app.TriageBuildInfo{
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
