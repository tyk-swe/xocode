package cli_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/secrets"
)

func TestCLIProviderAddIsolationAndSecretStore(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	claudeDir := filepath.Join(homeDir, "claude-work")
	codexShadow := filepath.Join(homeDir, "codex-b")
	rawSecret := "sk-ant-super-secret-token-987654"

	out := mustRunCLI(t, homeDir, nil,
		"provider", "add", "claude-work",
		"--driver", "claude",
		"--config-dir", claudeDir,
		"--secret-env", "ANTHROPIC_API_KEY="+rawSecret,
	)
	if !strings.Contains(out, "claude-work") {
		t.Fatalf("expected claude-work in output, got:\n%s", out)
	}

	out2 := mustRunCLI(t, homeDir, nil,
		"provider", "add", "codex-b",
		"--driver", "codex",
		"--shadow-home", codexShadow,
	)
	if !strings.Contains(out2, "codex-b") {
		t.Fatalf("expected codex-b in output, got:\n%s", out2)
	}

	// Verify config.toml NEVER contains the raw secret value.
	cfgPath := filepath.Join(homeDir, "config.toml")
	rawConfigBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config.toml: %v", err)
	}
	rawConfig := string(rawConfigBytes)
	if strings.Contains(rawConfig, rawSecret) {
		t.Fatalf("config.toml must never contain raw secret value!\n%s", rawConfig)
	}
	if !strings.Contains(rawConfig, "sec_") {
		t.Fatalf("expected sec_ reference in config.toml, got:\n%s", rawConfig)
	}

	// Verify parsed config and secret store resolution.
	cfg, err := config.LoadFromDir(homeDir)
	if err != nil {
		t.Fatalf("config.LoadFromDir: %v", err)
	}
	cw, ok := cfg.Providers["claude-work"]
	if !ok {
		t.Fatalf("expected claude-work in parsed config")
	}
	if cw.Driver != domain.DriverClaude || cw.ConfigDir != claudeDir {
		t.Fatalf("unexpected claude-work config: %+v", cw)
	}
	ref := cw.SecretEnv["ANTHROPIC_API_KEY"]
	store, err := secrets.New(homeDir, nil)
	if err != nil {
		t.Fatalf("secrets.New: %v", err)
	}
	resolved, found, err := store.Get(t.Context(), ref)
	if err != nil || !found {
		t.Fatalf("secrets.Get(%q): found=%v err=%v", ref, found, err)
	}
	if resolved != rawSecret {
		t.Fatalf("expected resolved secret %q, got %q", rawSecret, resolved)
	}

	cb, ok := cfg.Providers["codex-b"]
	if !ok {
		t.Fatalf("expected codex-b in parsed config")
	}
	if cb.Driver != domain.DriverCodex || cb.ShadowHome != codexShadow {
		t.Fatalf("unexpected codex-b config: %+v", cb)
	}
}

func TestCLIProviderLoginAndLogoutCLIWrapper(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake binary test runs on unix")
	}
	t.Parallel()

	homeDir := t.TempDir()
	claudeDir := filepath.Join(homeDir, "claude-isolated")
	markerPath := filepath.Join(homeDir, "invocations.log")
	fakeBin := filepath.Join(homeDir, "fake-claude")

	script := "#!/bin/sh\necho \"$1|$CLAUDE_CONFIG_DIR\" >> " + markerPath + "\nexit 0\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake-claude: %v", err)
	}

	mustRunCLI(t, homeDir, nil,
		"provider", "add", "claude-iso",
		"--driver", "claude",
		"--command", fakeBin,
		"--config-dir", claudeDir,
	)

	_, _, err := runCLI(t, homeDir, nil, "provider", "login", "claude-iso")
	if err != nil {
		t.Fatalf("provider login: %v", err)
	}

	_, _, err = runCLI(t, homeDir, nil, "provider", "logout", "claude-iso")
	if err != nil {
		t.Fatalf("provider logout: %v", err)
	}

	logBytes, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatalf("read invocations.log: %v", err)
	}
	logText := string(logBytes)
	if !strings.Contains(logText, "login|"+claudeDir) || !strings.Contains(logText, "logout|"+claudeDir) {
		t.Fatalf("expected fake-claude login and logout invoked with CLAUDE_CONFIG_DIR=%s, got:\n%s", claudeDir, logText)
	}
}
