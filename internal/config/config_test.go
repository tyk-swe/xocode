package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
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
	t.Parallel()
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
	if cfg.Defaults.Model == "" {
		t.Fatal("expected non-empty default model")
	}
	defaultProv, ok := cfg.Providers[cfg.Defaults.Provider]
	if !ok {
		t.Fatalf("default provider %q missing from Providers map", cfg.Defaults.Provider)
	}
	if cfg.Defaults.Model != defaultProv.DefaultModel {
		t.Fatalf("Defaults.Model (%q) must agree with default provider's DefaultModel (%q)", cfg.Defaults.Model, defaultProv.DefaultModel)
	}
	for id, prov := range cfg.Providers {
		if prov.DefaultModel == "" {
			t.Fatalf("built-in provider %q must have non-empty DefaultModel", id)
		}
	}
	if cfg.Defaults.FollowUpBehavior != FollowUpBehaviorSteer {
		t.Fatalf("Defaults.FollowUpBehavior = %q, want %q", cfg.Defaults.FollowUpBehavior, FollowUpBehaviorSteer)
	}
}

func TestDefaultsEffortFastModeAndFollowUpBehavior(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	legacyTOML := `[defaults]
provider = "claude"
model = "custom-model"
runtime_mode = "approval-required"
interaction_mode = "default"
`
	if err := os.WriteFile(ConfigPath(dir), []byte(legacyTOML), 0o600); err != nil {
		t.Fatalf("write legacy config: %v", err)
	}
	legacyLoaded, err := LoadFromDir(dir)
	if err != nil {
		t.Fatalf("LoadFromDir(legacy): %v", err)
	}
	if legacyLoaded.Defaults.FollowUpBehavior != FollowUpBehaviorSteer || legacyLoaded.Defaults.Effort != "" || legacyLoaded.Defaults.FastMode {
		t.Fatalf("unexpected legacy defaults: %+v", legacyLoaded.Defaults)
	}
	if sel := legacyLoaded.DefaultModelSelection(); sel.Options != nil {
		t.Fatalf("expected nil Options when effort/fastMode unset, got %+v", sel.Options)
	}

	// Round-trip save/load with new fields populated.
	cfg := DefaultConfig(dir)
	cfg.Defaults.Effort = "high"
	cfg.Defaults.FastMode = true
	cfg.Defaults.FollowUpBehavior = FollowUpBehaviorQueue
	if err := Save(cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := LoadFromDir(dir)
	if err != nil {
		t.Fatalf("LoadFromDir: %v", err)
	}
	if loaded.Defaults.Effort != "high" || !loaded.Defaults.FastMode || loaded.Defaults.FollowUpBehavior != FollowUpBehaviorQueue {
		t.Fatalf("unexpected round-tripped defaults: %+v", loaded.Defaults)
	}
	sel := loaded.DefaultModelSelection()
	if sel.Options["effort"] != "high" || sel.Options["fastMode"] != true {
		t.Fatalf("expected DefaultModelSelection to propagate effort & fastMode, got %+v", sel.Options)
	}
}

func TestSaveAndLoadWithCustomACPProvider(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
		{
			name: "invalid follow up behavior",
			toml: `[defaults]
follow_up_behavior = "interrupt-everything"
`,
		},
		{
			name: "invalid effort",
			toml: `[defaults]
effort = "turbo-max"
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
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

func TestLoadFromDirDerivesModelAndNormalizesEffort(t *testing.T) {
	t.Parallel()

	t.Run("provider override derives that provider default model", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		raw := `[defaults]
provider = "codex"
effort = " HIGH "
`
		if err := os.WriteFile(ConfigPath(dir), []byte(raw), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		cfg, err := LoadFromDir(dir)
		if err != nil {
			t.Fatalf("LoadFromDir: %v", err)
		}
		wantModel := cfg.Providers["codex"].DefaultModel
		if cfg.Defaults.Model != wantModel {
			t.Fatalf("Defaults.Model = %q, want codex default %q", cfg.Defaults.Model, wantModel)
		}
		if sel := cfg.DefaultModelSelection(); sel.InstanceID != "codex" || sel.Model != wantModel {
			t.Fatalf("DefaultModelSelection = %+v, want codex/%s", sel, wantModel)
		}
		if cfg.Defaults.Effort != "high" {
			t.Fatalf("Defaults.Effort = %q, want high", cfg.Defaults.Effort)
		}
	})

	t.Run("provider default_model update propagates when defaults.model omitted", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		raw := `[providers.claude]
default_model = "custom-claude-default"
`
		if err := os.WriteFile(ConfigPath(dir), []byte(raw), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		cfg, err := LoadFromDir(dir)
		if err != nil {
			t.Fatalf("LoadFromDir: %v", err)
		}
		if cfg.Defaults.Model != "custom-claude-default" {
			t.Fatalf("Defaults.Model = %q, want custom-claude-default", cfg.Defaults.Model)
		}
	})

	t.Run("custom provider without default_model does not inherit claude model", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		raw := `[defaults]
provider = "my-acp"

[providers.my-acp]
driver = "acp"
command = "my-acp"
`
		if err := os.WriteFile(ConfigPath(dir), []byte(raw), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		cfg, err := LoadFromDir(dir)
		if err != nil {
			t.Fatalf("LoadFromDir: %v", err)
		}
		if cfg.Defaults.Model != "" {
			t.Fatalf("Defaults.Model = %q, want empty", cfg.Defaults.Model)
		}
	})

	t.Run("save creates private home directory and leaves no temp files", func(t *testing.T) {
		t.Parallel()
		home := filepath.Join(t.TempDir(), "xocode-home")
		cfg := DefaultConfig(home)
		if err := Save(cfg); err != nil {
			t.Fatalf("Save: %v", err)
		}
		if runtime.GOOS != "windows" {
			dirInfo, err := os.Stat(home)
			if err != nil {
				t.Fatalf("stat home: %v", err)
			}
			if perm := dirInfo.Mode().Perm(); perm != 0o700 {
				t.Fatalf("home dir perm = %o, want 700", perm)
			}
			fileInfo, err := os.Stat(ConfigPath(home))
			if err != nil {
				t.Fatalf("stat config: %v", err)
			}
			if perm := fileInfo.Mode().Perm(); perm != 0o600 {
				t.Fatalf("config file perm = %o, want 600", perm)
			}
		}
		entries, err := os.ReadDir(home)
		if err != nil {
			t.Fatalf("readdir home: %v", err)
		}
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".tmp") {
				t.Fatalf("unexpected temp file left behind: %s", entry.Name())
			}
		}
	})
}
