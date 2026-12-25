package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/secrets"
)

func TestResolveProviderEnvInjectsIsolationAndResolvedSecrets(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmp := t.TempDir()
	secretStore, err := secrets.New(tmp, nil)
	if err != nil {
		t.Fatalf("secrets.New: %v", err)
	}
	ref, err := secretStore.Put(ctx, "sk-ant-test-secret-value")
	if err != nil {
		t.Fatalf("secretStore.Put: %v", err)
	}

	claudeDir := filepath.Join(tmp, "claude-work")
	env, storeKey, err := ResolveProviderEnv(ctx, config.ProviderInstanceConfig{
		Driver:    domain.DriverClaude,
		ConfigDir: claudeDir,
		SecretEnv: map[string]domain.SecretRef{
			"ANTHROPIC_API_KEY": ref,
		},
	}, secretStore)
	if err != nil {
		t.Fatalf("ResolveProviderEnv claude: %v", err)
	}
	if env["CLAUDE_CONFIG_DIR"] != claudeDir {
		t.Fatalf("expected CLAUDE_CONFIG_DIR=%q, got %q", claudeDir, env["CLAUDE_CONFIG_DIR"])
	}
	if env["ANTHROPIC_API_KEY"] != "sk-ant-test-secret-value" {
		t.Fatalf("expected resolved secret in env, got %q", env["ANTHROPIC_API_KEY"])
	}
	if storeKey == "" {
		t.Fatalf("expected non-empty claude session store key")
	}

	// Codex shadow home creates sessions symlink and shares storeKey with base CODEX_HOME.
	baseCodex := filepath.Join(tmp, "codex-base")
	shadowCodex := filepath.Join(tmp, "codex-shadow")
	if err := os.MkdirAll(filepath.Join(baseCodex, "sessions"), 0o700); err != nil {
		t.Fatalf("mkdir base codex: %v", err)
	}
	_, baseKey, err := ResolveProviderEnv(ctx, config.ProviderInstanceConfig{
		Driver:    domain.DriverCodex,
		ConfigDir: baseCodex,
	}, secretStore)
	if err != nil {
		t.Fatalf("ResolveProviderEnv codex base: %v", err)
	}
	shadowEnv, shadowKey, err := ResolveProviderEnv(ctx, config.ProviderInstanceConfig{
		Driver:     domain.DriverCodex,
		ConfigDir:  baseCodex,
		ShadowHome: shadowCodex,
	}, secretStore)
	if err != nil {
		t.Fatalf("ResolveProviderEnv codex shadow: %v", err)
	}
	if shadowEnv["CODEX_HOME"] != shadowCodex {
		t.Fatalf("expected CODEX_HOME=%q, got %q", shadowCodex, shadowEnv["CODEX_HOME"])
	}
	if baseKey != shadowKey {
		t.Fatalf("expected matching session store keys for base (%q) and shadow (%q)", baseKey, shadowKey)
	}
}

func TestBuildAdaptersSetsNativeSessionStoreKeys(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmp := t.TempDir()
	baseCodex := filepath.Join(tmp, "codex-base")
	shadowCodex := filepath.Join(tmp, "codex-shadow")
	secretStore, err := secrets.New(tmp, nil)
	if err != nil {
		t.Fatalf("secrets.New: %v", err)
	}

	enabled := true
	cfg := config.DefaultConfig(tmp)
	cfg.Providers = map[domain.ProviderInstanceID]config.ProviderInstanceConfig{
		"codex-a": {
			Driver:    domain.DriverCodex,
			Enabled:   &enabled,
			ConfigDir: baseCodex,
		},
		"codex-b": {
			Driver:     domain.DriverCodex,
			Enabled:    &enabled,
			ConfigDir:  baseCodex,
			ShadowHome: shadowCodex,
		},
	}

	adapters, _ := buildAdapters(ctx, cfg, secretStore, nil)
	var keyA, keyB string
	for _, a := range adapters {
		ssp, ok := a.(provider.NativeSessionStoreProvider)
		if !ok {
			t.Fatalf("expected adapter %s to implement NativeSessionStoreProvider", a.InstanceID())
		}
		switch a.InstanceID() {
		case "codex-a":
			keyA = ssp.NativeSessionStoreKey()
		case "codex-b":
			keyB = ssp.NativeSessionStoreKey()
		}
	}
	if keyA == "" || keyA != keyB {
		t.Fatalf("expected matching session store keys for codex-a (%q) and codex-b (%q)", keyA, keyB)
	}
}
