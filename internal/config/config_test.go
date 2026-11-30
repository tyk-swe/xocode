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
	dir := t.TempDir()

	// Backward compatibility: older config.toml without new fields loads cleanly.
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
		{
			name: "invalid follow up behavior",
			toml: `[defaults]
follow_up_behavior = "interrupt-everything"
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

func TestProviderInstanceV2FieldsRoundTripAndMerge(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultConfig(dir)
	cfg.Providers["antigravity"] = ProviderInstanceConfig{
		Driver:       domain.DriverAntigravity,
		DisplayName:  "Antigravity",
		BinaryPath:   "/usr/local/bin/agy",
		AuthMethod:   "vertex-ai",
		APIKey:       "test-key",
		GCPProject:   "my-proj",
		GCPLocation:  "us-central1",
		SetupMode:    "managed",
		AgentID:      "agy-agent",
		ExtraArgs:    []string{"--verbose"},
		StateDir:     "/tmp/agy-state",
		DefaultModel: "gemini-4-carbon",
		Options: map[string]any{
			"tier":     "pro",
			"thinking": true,
		},
	}
	cfg.Providers["claude"] = ProviderInstanceConfig{
		Driver:     domain.DriverClaude,
		BinaryPath: "/opt/bin/claude",
		ExtraArgs:  []string{"--debug"},
		Options:    map[string]any{"customFlag": "on"},
	}

	if err := Save(cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := LoadFromDir(dir)
	if err != nil {
		t.Fatalf("LoadFromDir: %v", err)
	}

	agy, ok := loaded.Providers["antigravity"]
	if !ok {
		t.Fatal("expected antigravity provider")
	}
	if agy.BinaryPath != "/usr/local/bin/agy" ||
		agy.AuthMethod != "vertex-ai" ||
		agy.APIKey != "test-key" ||
		agy.GCPProject != "my-proj" ||
		agy.GCPLocation != "us-central1" ||
		agy.SetupMode != "managed" ||
		agy.AgentID != "agy-agent" ||
		agy.StateDir != "/tmp/agy-state" ||
		len(agy.ExtraArgs) != 1 || agy.ExtraArgs[0] != "--verbose" ||
		agy.Options["tier"] != "pro" || agy.Options["thinking"] != true {
		t.Fatalf("unexpected antigravity provider config: %+v", agy)
	}

	claude := loaded.Providers["claude"]
	if claude.Command != "claude" || claude.DefaultModel == "" {
		t.Fatalf("expected claude defaults preserved during merge: %+v", claude)
	}
	if claude.BinaryPath != "/opt/bin/claude" || len(claude.ExtraArgs) != 1 || claude.Options["customFlag"] != "on" {
		t.Fatalf("expected merged v2 fields on claude: %+v", claude)
	}

	acpWithBinaryPath := `[providers.bin-acp]
driver = "acp"
binary_path = "/usr/local/bin/custom-acp"
`
	dir2 := t.TempDir()
	if err := os.WriteFile(ConfigPath(dir2), []byte(acpWithBinaryPath), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	loaded2, err := LoadFromDir(dir2)
	if err != nil {
		t.Fatalf("expected binary_path to satisfy acp command check, got %v", err)
	}
	if loaded2.Providers["bin-acp"].BinaryPath != "/usr/local/bin/custom-acp" {
		t.Fatalf("unexpected bin-acp config: %+v", loaded2.Providers["bin-acp"])
	}
}
