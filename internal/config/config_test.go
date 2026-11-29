package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/tyk-swe/xocode/internal/domain"
)

func TestResolveHomeDirUsesEnvOverride(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(EnvHomeDir, dir)

	got, err := ResolveHomeDir()
	if err != nil {
		t.Fatalf("ResolveHomeDir: %v", err)
	}
	if got != filepath.Clean(dir) {
		t.Fatalf("got %q, want %q", got, dir)
	}
}

func TestLoadFromDirMissingReturnsDefaults(t *testing.T) {
	dir := t.TempDir()
	cfg, err := LoadFromDir(dir)
	if err != nil {
		t.Fatalf("LoadFromDir: %v", err)
	}
	if cfg.HomeDir != dir {
		t.Fatalf("HomeDir = %q, want %q", cfg.HomeDir, dir)
	}
	if cfg.EffectiveDBPath() != filepath.Join(dir, DefaultDBFileName) {
		t.Fatalf("unexpected DBPath: %q", cfg.EffectiveDBPath())
	}
	if _, ok := cfg.Providers["claude"]; !ok {
		t.Fatal("expected default claude provider")
	}
	if _, ok := cfg.Providers["codex"]; !ok {
		t.Fatal("expected default codex provider")
	}
}

func TestSaveAndLoadWithCustomACPProvider(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultConfig(dir)
	cfg.Defaults.Provider = "my-acp"
	cfg.Defaults.Model = "acp-model-1"
	cfg.Defaults.RuntimeMode = domain.RuntimeModeAutoAcceptEdits
	cfg.Defaults.InteractionMode = domain.InteractionModePlan
	cfg.Defaults.UseWorktree = true

	enabled := true
	cfg.Providers["my-acp"] = ProviderInstanceConfig{
		Driver:       domain.DriverACP,
		DisplayName:  "My Custom ACP",
		Enabled:      &enabled,
		Command:      "/usr/local/bin/my-acp",
		Args:         []string{"--stdio"},
		Env:          map[string]string{"FOO": "bar"},
		DefaultModel: "acp-model-1",
	}

	if err := Save(cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}

	loaded, err := LoadFromDir(dir)
	if err != nil {
		t.Fatalf("LoadFromDir: %v", err)
	}
	if loaded.Defaults.Provider != "my-acp" || loaded.Defaults.RuntimeMode != domain.RuntimeModeAutoAcceptEdits {
		t.Fatalf("unexpected defaults: %+v", loaded.Defaults)
	}
	if !loaded.Defaults.UseWorktree {
		t.Fatal("expected UseWorktree=true")
	}
	acp, ok := loaded.Providers["my-acp"]
	if !ok {
		t.Fatal("expected my-acp provider to load")
	}
	if acp.Driver != domain.DriverACP || acp.Command != "/usr/local/bin/my-acp" || acp.Env["FOO"] != "bar" {
		t.Fatalf("unexpected acp config: %+v", acp)
	}
	sel := loaded.DefaultModelSelection()
	if sel.InstanceID != "my-acp" || sel.Model != "acp-model-1" {
		t.Fatalf("unexpected DefaultModelSelection: %+v", sel)
	}
}

func TestLoadValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		toml string
	}{
		{
			name: "invalid runtime mode",
			toml: `[defaults]
runtime_mode = "invalid-mode"
`,
		},
		{
			name: "acp missing command",
			toml: `[providers.bad-acp]
driver = "acp"
`,
		},
		{
			name: "custom missing driver",
			toml: `[providers.unknown]
command = "foo"
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(ConfigPath(dir), []byte(tc.toml), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}
			if _, err := LoadFromDir(dir); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}
