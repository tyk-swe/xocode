package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/domain"
)

func TestProviderInstanceIsolationAndSecretEnvConfig(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	raw := `
[providers.claude-work]
driver = "claude"
config_dir = "~/.claude-work"
[providers.claude-work.secret_env]
ANTHROPIC_API_KEY = "sec_claude_work_key"

[providers.codex-backup]
driver = "codex"
shadow_home = "~/.codex-backup"
[providers.codex-backup.secret_env]
OPENAI_API_KEY = "op://vault/codex/key"
`
	cfg, err := parseConfig(homeDir, filepath.Join(homeDir, "config.toml"), []byte(raw))
	if err != nil {
		t.Fatalf("parseConfig failed: %v", err)
	}

	cw, ok := cfg.Providers["claude-work"]
	if !ok {
		t.Fatalf("expected claude-work provider")
	}
	if cw.ConfigDir != "~/.claude-work" {
		t.Fatalf("expected config_dir ~/.claude-work, got %q", cw.ConfigDir)
	}
	if got := cw.SecretEnv["ANTHROPIC_API_KEY"]; got != domain.SecretRef("sec_claude_work_key") {
		t.Fatalf("unexpected claude-work secret_env: %+v", cw.SecretEnv)
	}

	cb, ok := cfg.Providers["codex-backup"]
	if !ok {
		t.Fatalf("expected codex-backup provider")
	}
	if cb.ShadowHome != "~/.codex-backup" {
		t.Fatalf("expected shadow_home ~/.codex-backup, got %q", cb.ShadowHome)
	}
	if got := cb.SecretEnv["OPENAI_API_KEY"]; got != domain.SecretRef("op://vault/codex/key") {
		t.Fatalf("unexpected codex-backup secret_env: %+v", cb.SecretEnv)
	}
}

func TestProviderInstanceRejectsShadowHomeForNonCodex(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	raw := `
[providers.claude-bad]
driver = "claude"
shadow_home = "~/.claude-shadow"
`
	_, err := parseConfig(homeDir, filepath.Join(homeDir, "config.toml"), []byte(raw))
	if err == nil || !strings.Contains(err.Error(), "shadow_home") {
		t.Fatalf("expected shadow_home validation error for non-codex driver, got %v", err)
	}
}

func TestProviderInstanceRejectsInvalidSecretEnvRef(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	raw := `
[providers.copilot]
driver = "acp"
command = "copilot"
[providers.copilot.secret_env]
COPILOT_GITHUB_TOKEN = "ghp_plaintext_token_should_fail"
`
	_, err := parseConfig(homeDir, filepath.Join(homeDir, "config.toml"), []byte(raw))
	if err == nil {
		t.Fatalf("expected error for raw plaintext token in secret_env")
	}
}

func TestLegacyConfigWithoutIsolationFieldsRemainsCompatible(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	legacy := `
[providers.acp-ci]
driver = "acp"
command = "my-agent"
auth_method = "env-token"
`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := LoadFromDir(dir)
	if err != nil {
		t.Fatalf("LoadFromDir legacy config: %v", err)
	}
	inst, ok := cfg.Providers["acp-ci"]
	if !ok {
		t.Fatalf("expected acp-ci provider")
	}
	if inst.AuthMethod != "env-token" {
		t.Fatalf("expected auth_method preserved, got %q", inst.AuthMethod)
	}
	if inst.ConfigDir != "" || inst.ShadowHome != "" || len(inst.SecretEnv) != 0 {
		t.Fatalf("expected zero isolation fields on legacy config, got %+v", inst)
	}
}
