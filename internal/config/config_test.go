package config

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/testkit/check"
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

func TestLocalProvidersRespectConfiguredInstances(t *testing.T) {
	home, bin := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	for _, command := range []string{"opencode", "kiro-cli", "agy", "cursor-agent"} {
		check.NoError(t, os.WriteFile(filepath.Join(bin, command+ext), nil, 0o700))
	}
	check.NoError(t, os.Link(filepath.Join(bin, "cursor-agent"+ext), filepath.Join(bin, "agent"+ext)))
	raw := `[defaults]
provider = "kiro"
[providers.opencode]
enabled = false
[providers.personal]
driver = "acp"
command = "agent"
enabled = false
[providers.antigravity-acp]
driver = "acp"
command = "wrapper"
`
	check.NoError(t, os.WriteFile(ConfigPath(home), []byte(raw), 0o600))
	cfg, err := LoadFromDir(home)
	check.NoError(t, err)
	got := cfg.WithLocalProviders(cfg.DiscoverLocalProviders())
	if p := got.Providers[got.Defaults.Provider]; p.Command != "kiro-cli" || got.Defaults.Model != "" {
		t.Fatalf("expected the local default agent to choose its model, got %+v", got.DefaultModelSelection())
	}
	if got.Providers["opencode"].IsEnabled() {
		t.Fatal("the disabled agent was rediscovered")
	}
	if _, exists := got.Providers["cursor"]; exists {
		t.Fatal("a second name for the disabled agent re-enabled it")
	}
	if p := got.Providers["antigravity-acp"]; p.Command != "wrapper" || p.Driver != domain.DriverACP || len(p.Args) != 0 {
		t.Fatalf("local launch settings leaked into an explicit instance: %+v", p)
	}
	if _, exists := got.Providers["pi"]; exists {
		t.Fatal("pi should not be offered when pi binary is absent")
	}
	check.NoError(t, os.WriteFile(filepath.Join(bin, "pi"+ext), nil, 0o700))
	discovered := cfg.DiscoverLocalProviders()
	if p, ok := discovered["pi"]; !ok || p.Driver != domain.DriverPi || p.Command != "pi" {
		t.Fatalf("expected native pi to be discovered without pi-acp, got %+v (ok=%v)", p, ok)
	}
	if gotDriver := ACPDriver("cursor"); gotDriver != domain.DriverCursor {
		t.Fatalf("ACPDriver(cursor) = %q, want %q", gotDriver, domain.DriverCursor)
	}
	if gotDriver := ACPDriver("pi"); gotDriver != domain.DriverACP {
		t.Fatalf("ACPDriver(pi) = %q, want %q", gotDriver, domain.DriverACP)
	}
	// Verify cursor discovers under DriverCursor when not shadowed by an existing alias.
	emptyCfg := DefaultConfig(t.TempDir())
	if p, ok := emptyCfg.DiscoverLocalProviders()["cursor"]; !ok || p.Driver != domain.DriverCursor || p.Command != "cursor-agent" {
		t.Fatalf("expected cursor to discover with DriverCursor, got %+v (ok=%v)", p, ok)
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
		{
			name: "unknown config key",
			toml: `[defaults]
runtimeMode = "auto"
`,
		},
		{
			name: "unsupported driver",
			toml: `[providers.weird]
driver = "bogus"
`,
		},
		{
			name: "unknown default provider",
			toml: `[defaults]
provider = "nonexistent"
`,
		},
		{
			name: "disabled default provider",
			toml: `[defaults]
provider = "codex"

[providers.codex]
enabled = false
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

func TestSweepAbandonedTempFilesRemovesOnlyStaleAtomicWriteTemps(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	now := time.Now()
	stale := now.Add(-2 * AbandonedTempFileAge)
	write := func(rel string, mtime time.Time) string {
		t.Helper()
		path := filepath.Join(home, rel)
		check.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700), "mkdir")
		check.NoError(t, os.WriteFile(path, []byte("x"), 0o600), "write")
		check.NoError(t, os.Chtimes(path, mtime, mtime), "chtimes")
		return path
	}
	removedPaths := []string{
		write("config.toml.123.tmp", stale),
		write("history.jsonl.4.tmp", stale),
		write(filepath.Join(RunDirName, "server-77.tmp"), stale),
		write(filepath.Join(RunDirName, "drafts.json.9.tmp"), stale),
		write(filepath.Join(SecretsDirName, ".mcp-oauth-5.tmp"), stale),
		write(filepath.Join(DraftAttachmentsDirName, "abc.png.8.tmp"), stale),
		write(filepath.Join(TerminalsDirName, "thread-1", "term.log.6.tmp"), stale),
		write(filepath.Join(TerminalsDirName, "thread-1", "term.json.2.tmp"), stale),
	}
	keptPaths := []string{
		write("config.toml.999.tmp", now),
		write(filepath.Join(RunDirName, "server-88.tmp"), now),
		write("config.toml", stale),
		write("notes.tmp", stale),
		write(filepath.Join(RunDirName, "server.json"), stale),
		write(filepath.Join(SecretsDirName, "token.secret"), stale),
		write(filepath.Join(TerminalsDirName, "thread-1", "term.log"), stale),
	}
	staleDir := filepath.Join(home, "config.toml.dir.tmp")
	check.NoError(t, os.Mkdir(staleDir, 0o700), "mkdir dir")
	check.NoError(t, os.Chtimes(staleDir, stale, stale), "chtimes dir")
	keptPaths = append(keptPaths, staleDir)

	if got := SweepAbandonedTempFiles(home, now.Add(-AbandonedTempFileAge)); got != len(removedPaths) {
		t.Fatalf("SweepAbandonedTempFiles removed %d files, want %d", got, len(removedPaths))
	}
	for _, path := range removedPaths {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("stale temp %s survived the sweep: %v", path, err)
		}
	}
	for _, path := range keptPaths {
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("sweep removed %s: %v", path, err)
		}
	}
}

func TestResolveHomeDirTrimsAndExpandsTilde(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no user home dir")
	}
	t.Setenv(EnvHomeDir, "  ~/.xocode-custom  ")
	got, err := ResolveHomeDir()
	if err != nil {
		t.Fatalf("ResolveHomeDir: %v", err)
	}
	want := filepath.Join(home, ".xocode-custom")
	if got != want {
		t.Fatalf("ResolveHomeDir = %q, want %q", got, want)
	}
}

func TestSaveRejectsInvalidConfig(t *testing.T) {
	t.Parallel()
	cfg := DefaultConfig(t.TempDir())
	cfg.Defaults.RuntimeMode = domain.RuntimeMode("bogus")
	if err := Save(cfg); err == nil {
		t.Fatal("expected Save to reject invalid config")
	}
}

func TestLoadDisabledImplicitDefaultProviderFallsBackAndSaves(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	raw := "[providers.claude]\nenabled = false\n"
	if err := os.WriteFile(ConfigPath(dir), []byte(raw), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := LoadFromDir(dir)
	if err != nil {
		t.Fatalf("LoadFromDir: %v", err)
	}
	if cfg.Defaults.Provider != "codex" {
		t.Fatalf("Defaults.Provider = %q, want codex fallback", cfg.Defaults.Provider)
	}
	if cfg.Defaults.Model != cfg.Providers["codex"].DefaultModel {
		t.Fatalf("Defaults.Model = %q, want %q", cfg.Defaults.Model, cfg.Providers["codex"].DefaultModel)
	}
	if err := Save(cfg); err != nil {
		t.Fatalf("Save after loading disabled-claude config: %v", err)
	}

	allDisabledDir := t.TempDir()
	allDisabled := "[providers.claude]\nenabled = false\n\n[providers.codex]\nenabled = false\n"
	if err := os.WriteFile(ConfigPath(allDisabledDir), []byte(allDisabled), 0o600); err != nil {
		t.Fatalf("write all-disabled config: %v", err)
	}
	cfgAll, err := LoadFromDir(allDisabledDir)
	if err != nil {
		t.Fatalf("LoadFromDir all disabled: %v", err)
	}
	if cfgAll.Defaults.Provider != "" || cfgAll.Defaults.Model != "" {
		t.Fatalf("expected empty defaults when all providers disabled, got %+v", cfgAll.Defaults)
	}
	if err := Save(cfgAll); err != nil {
		t.Fatalf("Save all-disabled config: %v", err)
	}
}

func TestSettlementConfig(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(ConfigPath(dir), []byte(`
[settlement]
after_days = 2.5
settle_on_pull_request_terminal = false
keep_threads_with_pull_requests = true
`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	loaded, err := LoadFromDir(dir)
	if err != nil {
		t.Fatalf("LoadFromDir: %v", err)
	}
	if loaded.Settlement.EffectiveAfterDays() != 2.5 || loaded.Settlement.EffectiveSettleOnPullRequestTerminal() || !loaded.Settlement.KeepThreadsWithPullRequests {
		t.Fatalf("unexpected settlement config: %+v", loaded.Settlement)
	}
	if err := Save(loaded); err != nil {
		t.Fatalf("Save: %v", err)
	}
	reloaded, err := LoadFromDir(dir)
	if err != nil {
		t.Fatalf("LoadFromDir after save: %v", err)
	}
	if reloaded.Settlement.EffectiveAfterDays() != 2.5 || reloaded.Settlement.EffectiveSettleOnPullRequestTerminal() || !reloaded.Settlement.KeepThreadsWithPullRequests {
		t.Fatalf("settlement config did not round-trip: %+v", reloaded.Settlement)
	}
}

func TestSettlementAfterDaysMustBePositive(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(ConfigPath(dir), []byte(`
[settlement]
after_days = 0
`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if _, err := LoadFromDir(dir); err == nil {
		t.Fatal("expected nonpositive settlement.after_days to be rejected")
	}
}

func TestConfigCloneIsolatesMutations(t *testing.T) {
	t.Parallel()
	orig := DefaultConfig(t.TempDir())
	orig.Defaults.UsageLimitRetry = new(true)
	orig.DisabledSkills = []string{"skill-a"}
	orig.MCPServers = map[string]domain.MCPServerConfig{
		"demo": {
			Transport: domain.MCPServerTransport{
				Args:    []string{"--flag"},
				Env:     []domain.MCPServerVariable{{Name: "K", Value: "V"}},
				Headers: []domain.MCPServerVariable{{Name: "X-Test", Value: "1"}},
				OAuth: &domain.MCPOAuthConfig{
					ClientID:     "cid",
					ClientSecret: &domain.MCPServerVariable{Name: "SECRET", Value: "s1"},
				},
			},
		},
	}
	prov := orig.Providers["claude"]
	prov.Enabled = new(true)
	prov.Args = []string{"--verbose"}
	prov.Models = []string{"m1"}
	prov.Env = map[string]string{"A": "1"}
	orig.Providers["claude"] = prov

	cloned := orig.Clone()
	*cloned.Defaults.AutoCheckpoint = false
	*cloned.Defaults.UsageLimitRetry = false
	*cloned.Settlement.AfterDays = 99
	*cloned.Settlement.SettleOnPullRequestTerminal = false
	*cloned.Notifications.Enabled = false
	*cloned.Notifications.OnlyWhenUnfocused = false
	*cloned.Notifications.TmuxPassthrough = false
	*cloned.Notifications.OnComplete = false
	*cloned.Notifications.OnFailure = false
	*cloned.Notifications.OnPrompt = false
	cloned.DisabledSkills[0] = "changed"
	cloned.MCPServers["demo"].Transport.Args[0] = "--mutated"
	cloned.MCPServers["demo"].Transport.Env[0].Value = "MUTATED"
	cloned.MCPServers["demo"].Transport.Headers[0].Value = "2"
	cloned.MCPServers["demo"].Transport.OAuth.ClientSecret.Value = "s2"
	clonedProv := cloned.Providers["claude"]
	*clonedProv.Enabled = false
	clonedProv.Args[0] = "--mutated"
	clonedProv.Models[0] = "m2"
	clonedProv.Env["A"] = "2"
	cloned.Providers["claude"] = clonedProv

	if !orig.Defaults.AutoCheckpointEnabled() || !orig.Defaults.UsageLimitRetryEnabled() {
		t.Fatalf("Defaults pointers mutated: %+v", orig.Defaults)
	}
	if orig.Settlement.EffectiveAfterDays() != 7 || !orig.Settlement.EffectiveSettleOnPullRequestTerminal() {
		t.Fatalf("Settlement pointers mutated: %+v", orig.Settlement)
	}
	if !orig.Notifications.IsEnabled() ||
		!orig.Notifications.EffectiveOnlyWhenUnfocused() ||
		!orig.Notifications.EffectiveTmuxPassthrough() ||
		!orig.Notifications.EffectiveOnComplete() ||
		!orig.Notifications.EffectiveOnFailure() ||
		!orig.Notifications.EffectiveOnPrompt() {
		t.Fatalf("Notifications pointers mutated: %+v", orig.Notifications)
	}
	if orig.DisabledSkills[0] != "skill-a" {
		t.Fatalf("DisabledSkills mutated: %v", orig.DisabledSkills)
	}
	if orig.MCPServers["demo"].Transport.Args[0] != "--flag" ||
		orig.MCPServers["demo"].Transport.Env[0].Value != "V" ||
		orig.MCPServers["demo"].Transport.Headers[0].Value != "1" ||
		orig.MCPServers["demo"].Transport.OAuth.ClientSecret.Value != "s1" {
		t.Fatalf("MCPServers mutated: %+v", orig.MCPServers["demo"])
	}
	origProv := orig.Providers["claude"]
	if !origProv.IsEnabled() || origProv.Args[0] != "--verbose" || origProv.Models[0] != "m1" || origProv.Env["A"] != "1" {
		t.Fatalf("Providers mutated: %+v", origProv)
	}
}

func TestUpdateSerializesConcurrentOfflineConfigEdits(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const workers = 8
	start := make(chan struct{})
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			<-start
			id := domain.ProviderInstanceID(fmt.Sprintf("acp-%d", i))
			_, err := Update(dir, func(cfg *Config) error {
				cfg.Providers[id] = ProviderInstanceConfig{
					Driver:  domain.DriverACP,
					Command: "echo",
				}
				return nil
			})
			errs <- err
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		check.NoError(t, err, "Update")
	}
	loaded, err := LoadFromDir(dir)
	check.NoError(t, err, "LoadFromDir")
	for i := range workers {
		id := domain.ProviderInstanceID(fmt.Sprintf("acp-%d", i))
		if _, ok := loaded.Providers[id]; !ok {
			t.Fatalf("missing provider %s after concurrent Update", id)
		}
	}
}

func TestTextGenerationConfigLoadValidateAndModelPrecedence(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	raw := `[text_generation]
provider = "OpenRouter"
base_url = "https://openrouter.ai/api/v1"
api_key_env = "OPENROUTER_API_KEY"
model = "openai/gpt-4o-mini"

[text_generation.models]
default = "anthropic/claude-haiku-4-5"
thread_title = "google/gemini-2.5-flash"
pr_guide = "openai/gpt-4.1-mini"
commit = "openai/gpt-4o-mini"
branch = "openai/gpt-4o-mini"
pr_copy = "anthropic/claude-sonnet-4"
`
	check.NoError(t, os.WriteFile(ConfigPath(dir), []byte(raw), 0o600))

	cfg, err := LoadFromDir(dir)
	check.NoError(t, err, "LoadFromDir")
	if cfg.TextGeneration.Provider != TextGenProviderOpenRouter {
		t.Fatalf("provider = %q, want %q", cfg.TextGeneration.Provider, TextGenProviderOpenRouter)
	}
	if got := cfg.TextGeneration.ModelFor("thread_title"); got != "google/gemini-2.5-flash" {
		t.Fatalf("thread_title model = %q", got)
	}
	if got := cfg.TextGeneration.ModelFor("pr_guide"); got != "openai/gpt-4.1-mini" {
		t.Fatalf("pr_guide model = %q", got)
	}
	if got := cfg.TextGeneration.ModelFor("pr_copy"); got != "anthropic/claude-sonnet-4" {
		t.Fatalf("pr_copy model = %q", got)
	}
	if got := cfg.TextGeneration.ModelFor("unknown"); got != "anthropic/claude-haiku-4-5" {
		t.Fatalf("fallback default model = %q", got)
	}

	invalidCases := []struct {
		name string
		cfg  TextGenerationConfig
	}{
		{name: "unknown provider", cfg: TextGenerationConfig{Provider: "bogus"}},
		{name: "openai-compatible missing base_url", cfg: TextGenerationConfig{Provider: TextGenProviderOpenAICompatible}},
		{name: "invalid base_url", cfg: TextGenerationConfig{Provider: TextGenProviderOllama, BaseURL: "not-a-url"}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			c := DefaultConfig(t.TempDir())
			c.TextGeneration = tc.cfg
			if err := Validate(c); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestExternalMCPConfigRoundTripAndValidation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := DefaultConfig(dir)
	if cfg.MCP.Enabled() {
		t.Fatal("external MCP should be disabled by default")
	}
	cfg.MCP = ExternalMCPConfig{
		BindAddress:        "127.0.0.1",
		Port:               4319,
		AllowLocalWebhooks: true,
	}
	if !cfg.MCP.Enabled() || cfg.MCP.ListenAddr() != "127.0.0.1:4319" {
		t.Fatalf("unexpected ExternalMCPConfig: %+v addr=%q", cfg.MCP, cfg.MCP.ListenAddr())
	}
	check.NoError(t, Save(cfg), "Save")
	loaded, err := LoadFromDir(dir)
	check.NoError(t, err, "LoadFromDir")
	if loaded.MCP != cfg.MCP {
		t.Fatalf("loaded.MCP = %+v, want %+v", loaded.MCP, cfg.MCP)
	}

	badPort := cfg
	badPort.MCP.Port = 70000
	if err := Validate(badPort); err == nil {
		t.Fatal("expected invalid port error")
	}

	badBind := cfg
	badBind.MCP.BindAddress = "127.0.0.1:4319"
	if err := Validate(badBind); err == nil {
		t.Fatal("expected bind_address with port error")
	}
}

func TestNotificationsConfig(t *testing.T) {
	t.Parallel()

	t.Run("defaults preserved when omitted", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		check.NoError(t, os.WriteFile(ConfigPath(dir), []byte("[defaults]\nprovider = \"claude\"\n"), 0o600))
		loaded, err := LoadFromDir(dir)
		check.NoError(t, err)
		n := loaded.Notifications
		if !n.IsEnabled() || n.EffectiveMethod() != NotificationMethodAuto ||
			!n.EffectiveOnlyWhenUnfocused() || !n.EffectiveTmuxPassthrough() ||
			!n.EffectiveOnComplete() || !n.EffectiveOnFailure() || !n.EffectiveOnPrompt() {
			t.Fatalf("unexpected default notifications config: %+v", n)
		}
	})

	t.Run("explicit settings round-trip", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		raw := `[notifications]
enabled = true
method = "osc777"
only_when_unfocused = false
tmux_passthrough = false
on_complete = true
on_failure = false
on_prompt = true
`
		check.NoError(t, os.WriteFile(ConfigPath(dir), []byte(raw), 0o600))
		loaded, err := LoadFromDir(dir)
		check.NoError(t, err)
		n := loaded.Notifications
		if !n.IsEnabled() || n.EffectiveMethod() != NotificationMethodOSC777 ||
			n.EffectiveOnlyWhenUnfocused() || n.EffectiveTmuxPassthrough() ||
			!n.EffectiveOnComplete() || n.EffectiveOnFailure() || !n.EffectiveOnPrompt() {
			t.Fatalf("unexpected loaded notifications config: %+v", n)
		}
		check.NoError(t, Save(loaded))
		reloaded, err := LoadFromDir(dir)
		check.NoError(t, err)
		rn := reloaded.Notifications
		if !rn.IsEnabled() || rn.EffectiveMethod() != NotificationMethodOSC777 ||
			rn.EffectiveOnlyWhenUnfocused() || rn.EffectiveTmuxPassthrough() ||
			!rn.EffectiveOnComplete() || rn.EffectiveOnFailure() || !rn.EffectiveOnPrompt() {
			t.Fatalf("notifications config did not round-trip: %+v", rn)
		}
	})

	t.Run("invalid method rejected on load and validate", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		check.NoError(t, os.WriteFile(ConfigPath(dir), []byte("[notifications]\nmethod = \"desktop-sound\"\n"), 0o600))
		if _, err := LoadFromDir(dir); err == nil {
			t.Fatal("expected invalid notifications.method to be rejected by LoadFromDir")
		}
		cfg := DefaultConfig(dir)
		cfg.Notifications.Method = "invalid"
		if err := Validate(cfg); err == nil {
			t.Fatal("expected invalid notifications.method to be rejected by Validate")
		}
	})
}

func TestDefaultsThemeParsingAndValidation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	cfg, err := LoadFromDir(dir)
	check.NoError(t, err, "LoadFromDir missing")
	if cfg.Defaults.Theme != ThemeAuto || cfg.Defaults.EffectiveTheme() != ThemeAuto {
		t.Fatalf("default theme = %q, want %q", cfg.Defaults.Theme, ThemeAuto)
	}

	omittedTOML := `[defaults]
provider = "claude"
`
	check.NoError(t, os.WriteFile(ConfigPath(dir), []byte(omittedTOML), 0o600))
	cfg, err = LoadFromDir(dir)
	check.NoError(t, err, "LoadFromDir omitted theme")
	if cfg.Defaults.Theme != ThemeAuto {
		t.Fatalf("omitted theme = %q, want %q", cfg.Defaults.Theme, ThemeAuto)
	}

	for _, mode := range []string{ThemeAuto, ThemeDark, ThemeLight} {
		cfg.Defaults.Theme = mode
		check.NoError(t, Save(cfg), "Save "+mode)
		loaded, err := LoadFromDir(dir)
		check.NoError(t, err, "LoadFromDir "+mode)
		if loaded.Defaults.Theme != mode {
			t.Fatalf("round-trip theme = %q, want %q", loaded.Defaults.Theme, mode)
		}
	}

	invalidTOML := `[defaults]
theme = "solarized"
`
	check.NoError(t, os.WriteFile(ConfigPath(dir), []byte(invalidTOML), 0o600))
	if _, err := LoadFromDir(dir); err == nil || !strings.Contains(err.Error(), "defaults.theme") {
		t.Fatalf("expected defaults.theme error, got %v", err)
	}

	invalidCfg := DefaultConfig(dir)
	invalidCfg.Defaults.Theme = "invalid"
	if err := Validate(invalidCfg); err == nil || !strings.Contains(err.Error(), "defaults.theme") {
		t.Fatalf("expected Validate error for invalid theme, got %v", err)
	}
}

func TestInitAndDefaultSaveKeepProviderImplicit(t *testing.T) {
	t.Parallel()

	initDir := t.TempDir()
	initialized, err := Init(initDir, false)
	check.NoError(t, err, "Init")
	if initialized.HasExplicitDefaultProvider() {
		t.Fatalf("Init returned explicit default provider: %+v", initialized.Explicit)
	}
	reloaded, err := LoadFromDir(initDir)
	check.NoError(t, err, "LoadFromDir after Init")
	if !reloaded.Explicit.Tracked || reloaded.Explicit.Provider || reloaded.HasExplicitDefaultProvider() {
		t.Fatalf("expected implicit provider after Init reload, got %+v", reloaded.Explicit)
	}
	if reloaded.Explicit.Model || reloaded.HasExplicitDefaultModel() {
		t.Fatalf("expected implicit model after Init reload, got %+v", reloaded.Explicit)
	}

	saveDir := t.TempDir()
	check.NoError(t, Save(DefaultConfig(saveDir)), "Save DefaultConfig")
	reloadedSave, err := LoadFromDir(saveDir)
	check.NoError(t, err, "LoadFromDir after Save(DefaultConfig)")
	if reloadedSave.Explicit.Provider || reloadedSave.HasExplicitDefaultProvider() {
		t.Fatalf("expected implicit provider after Save(DefaultConfig), got %+v", reloadedSave.Explicit)
	}

	explicitClaude := DefaultConfig(t.TempDir())
	explicitClaude.Explicit = GlobalExplicit{Tracked: true, Provider: true}
	check.NoError(t, Save(explicitClaude), "Save explicit claude")
	loadedClaude, err := LoadFromDir(explicitClaude.HomeDir)
	check.NoError(t, err, "LoadFromDir explicit claude")
	if !loadedClaude.Explicit.Provider || !loadedClaude.HasExplicitDefaultProvider() || loadedClaude.Defaults.Provider != "claude" {
		t.Fatalf("expected explicit claude default preserved, got provider=%q explicit=%+v", loadedClaude.Defaults.Provider, loadedClaude.Explicit)
	}
}

func TestMergeProviderConfigPreservesRegistryVersion(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	raw := `[providers.opencode]
driver = "opencode"
registry_version = "1.4.2"
`
	check.NoError(t, os.WriteFile(ConfigPath(dir), []byte(raw), 0o600))
	loaded, err := LoadFromDir(dir)
	check.NoError(t, err, "LoadFromDir")
	got, ok := loaded.Providers["opencode"]
	if !ok {
		t.Fatalf("expected opencode provider in loaded config")
	}
	if got.RegistryVersion != "1.4.2" {
		t.Fatalf("RegistryVersion = %q, want %q", got.RegistryVersion, "1.4.2")
	}
	if got.Command != "opencode" {
		t.Fatalf("expected preset command preserved, got %q", got.Command)
	}
}

func TestCompactionConfigDefaultsAndValidation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	cfg, err := LoadFromDir(dir)
	check.NoError(t, err, "LoadFromDir missing config")
	if cfg.Compaction.EffectiveAutoCompactTokens() != DefaultAutoCompactTokens ||
		cfg.Compaction.EffectiveBackgroundCompactRatio() != DefaultBackgroundCompactRatio ||
		cfg.Compaction.EffectiveBackgroundCompactTokens() != 65_000 ||
		cfg.Compaction.EffectiveIdleMode() != IdleCompactionBeforeCacheExpiry ||
		cfg.Compaction.EffectiveIdleLead() != 2*time.Minute ||
		cfg.Compaction.EffectiveHandoffTokenCap() != DefaultHandoffTokenCap {
		t.Fatalf("unexpected default compaction config: %+v", cfg.Compaction)
	}

	validTOML := `[compaction]
auto_compact_tokens = 250000
background_compact_ratio = 0.7
idle_mode = "on_return"
idle_lead_seconds = 300
handoff_token_cap = 8192
`
	check.NoError(t, os.WriteFile(ConfigPath(dir), []byte(validTOML), 0o600))
	cfg, err = LoadFromDir(dir)
	check.NoError(t, err, "LoadFromDir valid compaction")
	if cfg.Compaction.EffectiveAutoCompactTokens() != 250000 ||
		cfg.Compaction.EffectiveBackgroundCompactRatio() != 0.7 ||
		cfg.Compaction.EffectiveBackgroundCompactTokens() != 175_000 ||
		cfg.Compaction.EffectiveIdleMode() != IdleCompactionOnReturn ||
		cfg.Compaction.EffectiveIdleLead() != 5*time.Minute ||
		cfg.Compaction.EffectiveHandoffTokenCap() != 8192 {
		t.Fatalf("unexpected parsed compaction config: %+v", cfg.Compaction)
	}

	cloned := cfg.Clone()
	*cloned.Compaction.IdleLeadSeconds = 999
	*cloned.Compaction.BackgroundCompactRatio = 0.5
	if cfg.Compaction.EffectiveIdleLead() != 5*time.Minute || cfg.Compaction.EffectiveBackgroundCompactRatio() != 0.7 {
		t.Fatalf("Clone did not isolate Compaction pointers: %+v", cfg.Compaction)
	}

	zeroLeadCfg := DefaultConfig(dir)
	zeroLeadCfg.Compaction.IdleLeadSeconds = new(0)
	if err := Validate(zeroLeadCfg); err == nil || !strings.Contains(err.Error(), "compaction.idle_lead_seconds") {
		t.Fatalf("expected Validate to reject idle_lead_seconds=0, got %v", err)
	}

	for _, tc := range []struct {
		name string
		toml string
		want string
	}{
		{"tokens too low", "[compaction]\nauto_compact_tokens = 50000\n", "compaction.auto_compact_tokens"},
		{"tokens too high", "[compaction]\nauto_compact_tokens = 2000000\n", "compaction.auto_compact_tokens"},
		{"ratio zero", "[compaction]\nbackground_compact_ratio = 0\n", "compaction.background_compact_ratio"},
		{"ratio negative", "[compaction]\nbackground_compact_ratio = -0.2\n", "compaction.background_compact_ratio"},
		{"ratio above one", "[compaction]\nbackground_compact_ratio = 1.2\n", "compaction.background_compact_ratio"},
		{"invalid mode", "[compaction]\nidle_mode = \"always\"\n", "compaction.idle_mode"},
		{"zero lead", "[compaction]\nidle_lead_seconds = 0\n", "compaction.idle_lead_seconds"},
		{"negative lead", "[compaction]\nidle_lead_seconds = -5\n", "compaction.idle_lead_seconds"},
		{"handoff cap too low", "[compaction]\nhandoff_token_cap = 512\n", "compaction.handoff_token_cap"},
		{"handoff cap too high", "[compaction]\nhandoff_token_cap = 100000\n", "compaction.handoff_token_cap"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sub := t.TempDir()
			check.NoError(t, os.WriteFile(ConfigPath(sub), []byte(tc.toml), 0o600))
			if _, err := LoadFromDir(sub); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}
}
func TestTUIConfigParsingValidationAndRoundTrip(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	cfg, err := LoadFromDir(dir)
	check.NoError(t, err, "LoadFromDir missing")
	if cfg.TUI.EffectiveLeaderKey() != DefaultLeaderKey {
		t.Fatalf("default leader key = %q, want %q", cfg.TUI.EffectiveLeaderKey(), DefaultLeaderKey)
	}
	if cfg.TUI.EffectiveSendShortcut() != SendShortcutEnter {
		t.Fatalf("default send shortcut = %q, want %q", cfg.TUI.EffectiveSendShortcut(), SendShortcutEnter)
	}
	if cfg.TUI.EffectiveToolCallVisibility() != ToolCallVisibilityShowAll {
		t.Fatalf("default tool_call_visibility = %q, want %q", cfg.TUI.EffectiveToolCallVisibility(), ToolCallVisibilityShowAll)
	}

	raw := `[tui]
leader_key = "Ctrl+A"
send_shortcut = "Ctrl+Enter"
tool_call_visibility = "Hide_Successful"
hidden_tags = ["  auto  ", "", "ci", "auto", "bad\nline"]

[[tui.keybindings]]
key = "ctrl+k"
command = "commands.open"

[[tui.keybindings]]
key = "ctrl+p"
command = "commands.open"
unbind = true

[[tui.keybindings]]
key = "alt+d"
command = "diff.open"
when = "!diffOpen && composerEmpty"
`
	check.NoError(t, os.WriteFile(ConfigPath(dir), []byte(raw), 0o600))
	loaded, err := LoadFromDir(dir)
	check.NoError(t, err, "LoadFromDir tui")
	if loaded.TUI.EffectiveLeaderKey() != "ctrl+a" {
		t.Fatalf("leader_key = %q, want ctrl+a", loaded.TUI.EffectiveLeaderKey())
	}
	if loaded.TUI.EffectiveSendShortcut() != SendShortcutCtrlEnter {
		t.Fatalf("send_shortcut = %q, want %q", loaded.TUI.EffectiveSendShortcut(), SendShortcutCtrlEnter)
	}
	if loaded.TUI.EffectiveToolCallVisibility() != ToolCallVisibilityHideSuccessful {
		t.Fatalf("tool_call_visibility = %q, want %q", loaded.TUI.EffectiveToolCallVisibility(), ToolCallVisibilityHideSuccessful)
	}
	if !slices.Equal(loaded.TUI.HiddenTags, []string{"auto", "ci"}) {
		t.Fatalf("hidden_tags = %v, want [auto ci]", loaded.TUI.HiddenTags)
	}
	if len(loaded.TUI.Keybindings) != 3 {
		t.Fatalf("len(Keybindings) = %d, want 3", len(loaded.TUI.Keybindings))
	}
	if loaded.TUI.Keybindings[1].Unbind != true || loaded.TUI.Keybindings[2].When != "!diffOpen && composerEmpty" {
		t.Fatalf("unexpected keybindings: %+v", loaded.TUI.Keybindings)
	}

	cloned := loaded.Clone()
	cloned.TUI.HiddenTags[0] = "changed"
	if loaded.TUI.HiddenTags[0] != "auto" {
		t.Fatalf("Clone did not isolate TUI.HiddenTags slice")
	}
	cloned.TUI.Keybindings[0].Key = "ctrl+z"
	if loaded.TUI.Keybindings[0].Key != "ctrl+k" {
		t.Fatalf("Clone did not isolate TUI.Keybindings slice")
	}

	check.NoError(t, Save(loaded), "Save tui")
	reloaded, err := LoadFromDir(dir)
	check.NoError(t, err, "LoadFromDir round-trip")
	if reloaded.TUI.LeaderKey != "ctrl+a" || reloaded.TUI.SendShortcut != SendShortcutCtrlEnter || reloaded.TUI.ToolCallVisibility != ToolCallVisibilityHideSuccessful || !slices.Equal(reloaded.TUI.HiddenTags, []string{"auto", "ci"}) || len(reloaded.TUI.Keybindings) != 3 {
		t.Fatalf("round-trip mismatch: %+v", reloaded.TUI)
	}

	check.NoError(t, os.WriteFile(ConfigPath(dir), []byte("[tui]\nsend_shortcut = \"alt+enter\"\n"), 0o600))
	if _, err := LoadFromDir(dir); err == nil || !strings.Contains(err.Error(), "tui.send_shortcut") {
		t.Fatalf("expected tui.send_shortcut error, got %v", err)
	}

	check.NoError(t, os.WriteFile(ConfigPath(dir), []byte("[tui]\nleader_key = \"ctrl+x y\"\n"), 0o600))
	if _, err := LoadFromDir(dir); err == nil || !strings.Contains(err.Error(), "tui.leader_key") {
		t.Fatalf("expected tui.leader_key error, got %v", err)
	}

	check.NoError(t, os.WriteFile(ConfigPath(dir), []byte("[tui]\nleader_key = \"Shift+Control+A\"\n"), 0o600))
	canonical, err := LoadFromDir(dir)
	check.NoError(t, err, "LoadFromDir canonical leader_key")
	if canonical.TUI.LeaderKey != "ctrl+shift+a" || canonical.TUI.EffectiveLeaderKey() != "ctrl+shift+a" {
		t.Fatalf("canonical leader_key = %q (effective %q), want ctrl+shift+a", canonical.TUI.LeaderKey, canonical.TUI.EffectiveLeaderKey())
	}

	check.NoError(t, os.WriteFile(ConfigPath(dir), []byte("[tui]\nleader_key = \"ctrl++a\"\n"), 0o600))
	if _, err := LoadFromDir(dir); err == nil || !strings.Contains(err.Error(), "tui.leader_key") {
		t.Fatalf("expected tui.leader_key error for empty modifier segment, got %v", err)
	}

	invalidCfg := DefaultConfig(dir)
	invalidCfg.TUI.SendShortcut = "shift+enter"
	if err := Validate(invalidCfg); err == nil || !strings.Contains(err.Error(), "tui.send_shortcut") {
		t.Fatalf("expected Validate error for invalid send_shortcut, got %v", err)
	}

	check.NoError(t, os.WriteFile(ConfigPath(dir), []byte("[tui]\ntool_call_visibility = \"quiet\"\n"), 0o600))
	if _, err := LoadFromDir(dir); err == nil || !strings.Contains(err.Error(), "tui.tool_call_visibility") {
		t.Fatalf("expected tui.tool_call_visibility error, got %v", err)
	}

	invalidVisCfg := DefaultConfig(dir)
	invalidVisCfg.TUI.ToolCallVisibility = "quiet"
	if err := Validate(invalidVisCfg); err == nil || !strings.Contains(err.Error(), "tui.tool_call_visibility") {
		t.Fatalf("expected Validate error for invalid tool_call_visibility, got %v", err)
	}
}

func TestGitHubAccountsConfigParseValidateCloneAndRoundTrip(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	raw := `
[github.accounts.hosts]
"github.com" = "personal-dev"
"github.corp.local" = "corp-dev"

[github.accounts.owners]
acme-corp = "work-dev"
"github.corp.local/corp-org" = "corp-org-dev"

[github.accounts.repos]
"acme-corp/special-fork" = "contractor-dev"
"github.corp.local/corp-org/service" = "corp-service-dev"
`
	check.NoError(t, os.WriteFile(ConfigPath(dir), []byte(raw), 0o600))
	cfg, err := LoadFromDir(dir)
	check.NoError(t, err, "LoadFromDir")

	if got := cfg.GitHub.Accounts.Hosts["github.com"]; got != "personal-dev" {
		t.Fatalf("hosts[github.com] = %q, want personal-dev", got)
	}
	if got := cfg.GitHub.Accounts.Owners["acme-corp"]; got != "work-dev" {
		t.Fatalf("owners[acme-corp] = %q, want work-dev", got)
	}
	if got := cfg.GitHub.Accounts.Owners["github.corp.local/corp-org"]; got != "corp-org-dev" {
		t.Fatalf("owners[github.corp.local/corp-org] = %q, want corp-org-dev", got)
	}
	if got := cfg.GitHub.Accounts.Repos["acme-corp/special-fork"]; got != "contractor-dev" {
		t.Fatalf("repos[acme-corp/special-fork] = %q, want contractor-dev", got)
	}
	if got := cfg.GitHub.Accounts.Repos["github.corp.local/corp-org/service"]; got != "corp-service-dev" {
		t.Fatalf("repos[github.corp.local/corp-org/service] = %q, want corp-service-dev", got)
	}

	cloned := cfg.Clone()
	cloned.GitHub.Accounts.Owners["acme-corp"] = "mutated"
	if cfg.GitHub.Accounts.Owners["acme-corp"] != "work-dev" {
		t.Fatalf("Clone aliased GitHub.Accounts.Owners: got %q", cfg.GitHub.Accounts.Owners["acme-corp"])
	}

	roundTripDir := t.TempDir()
	cfg.HomeDir = roundTripDir
	check.NoError(t, Save(cfg), "Save")
	reloaded, err := LoadFromDir(roundTripDir)
	check.NoError(t, err, "LoadFromDir roundtrip")
	if reloaded.GitHub.Accounts.Repos["acme-corp/special-fork"] != "contractor-dev" ||
		reloaded.GitHub.Accounts.Repos["github.corp.local/corp-org/service"] != "corp-service-dev" ||
		reloaded.GitHub.Accounts.Owners["acme-corp"] != "work-dev" ||
		reloaded.GitHub.Accounts.Owners["github.corp.local/corp-org"] != "corp-org-dev" ||
		reloaded.GitHub.Accounts.Hosts["github.corp.local"] != "corp-dev" {
		t.Fatalf("round-trip lost GitHub accounts: %+v", reloaded.GitHub.Accounts)
	}

	for _, tc := range []struct {
		name    string
		toml    string
		wantErr string
	}{
		{
			name:    "invalid repo format",
			toml:    "[github.accounts.repos]\n\"missing-slash\" = \"user1\"\n",
			wantErr: "expected owner/repo",
		},
		{
			name:    "invalid repo too many slashes",
			toml:    "[github.accounts.repos]\n\"a/b/c/d\" = \"user1\"\n",
			wantErr: "expected owner/repo",
		},
		{
			name:    "invalid owner scheme",
			toml:    "[github.accounts.owners]\n\"https://github.com/acme\" = \"user1\"\n",
			wantErr: "expected owner or host/owner",
		},
		{
			name:    "invalid account flag",
			toml:    "[github.accounts.owners]\nacme = \"--evil\"\n",
			wantErr: "invalid GitHub account name",
		},
		{
			name:    "case-insensitive duplicate owner",
			toml:    "[github.accounts.owners]\nAcme = \"u1\"\nacme = \"u2\"\n",
			wantErr: "duplicate github.accounts.owners",
		},
		{
			name:    "invalid host with slash",
			toml:    "[github.accounts.hosts]\n\"https://github.com\" = \"u1\"\n",
			wantErr: "expected a GitHub hostname",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := Parse(t.TempDir(), []byte(tc.toml)); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Parse(%s): got err=%v, want substring %q", tc.name, err, tc.wantErr)
			}
		})
	}
}

func TestSSHPeerEnvironmentParseAndValidation(t *testing.T) {
	t.Parallel()

	raw := `
[peers.devbox]
name = "devbox"
ssh_target = "devbox-alias"
remote_home = "~/.xocode-dev"
binary_url = "https://releases.example.com/xocode/v0.1.0"
`
	cfg, err := Parse(t.TempDir(), []byte(raw))
	if err != nil {
		t.Fatalf("Parse valid SSH peer: %v", err)
	}
	peer, ok := cfg.Peers["devbox"]
	if !ok {
		t.Fatal("expected devbox peer")
	}
	if !peer.IsSSH() || peer.SSHTarget != "devbox-alias" || peer.RemoteHome != "~/.xocode-dev" || peer.BinaryURL != "https://releases.example.com/xocode/v0.1.0" {
		t.Fatalf("unexpected SSH peer: %+v", peer)
	}

	for _, tc := range []struct {
		name    string
		toml    string
		wantErr string
	}{
		{
			name:    "ssh target starting with dash",
			toml:    "[peers.bad]\nssh_target = \"-oProxyCommand=evil\"\n",
			wantErr: "invalid ssh_target",
		},
		{
			name:    "ssh target with whitespace",
			toml:    "[peers.bad]\nssh_target = \"host extra\"\n",
			wantErr: "invalid ssh_target",
		},
		{
			name:    "invalid binary_url scheme",
			toml:    "[peers.bad]\nssh_target = \"devbox\"\nbinary_url = \"ftp://example.com/bin\"\n",
			wantErr: "invalid binary_url",
		},
		{
			name:    "missing url and ssh_target",
			toml:    "[peers.empty]\nname = \"empty\"\n",
			wantErr: "requires a url or ssh_target",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := Parse(t.TempDir(), []byte(tc.toml)); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Parse(%s): got err=%v, want substring %q", tc.name, err, tc.wantErr)
			}
		})
	}
}

func TestFallbackAndModelVisibilityConfigRoundTripAndClone(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	raw := `
[defaults]
provider = "claude"
model = "mock-second"
fallback_provider = "codex"
fallback_model = "mock-backup"

[providers.claude]
driver = "claude"
hidden_models = ["legacy-1", "legacy-1", "  legacy-2  ", ""]
model_order = ["mock-first", "mock-second", "mock-first"]
`
	check.NoError(t, os.WriteFile(ConfigPath(dir), []byte(raw), 0o600))
	cfg, err := LoadFromDir(dir)
	check.NoError(t, err, "LoadFromDir")

	if cfg.Defaults.FallbackProvider != "codex" || cfg.Defaults.FallbackModel != "mock-backup" {
		t.Fatalf("unexpected fallback defaults: %+v", cfg.Defaults)
	}
	claudeCfg := cfg.Providers["claude"]
	if !slices.Equal(claudeCfg.HiddenModels, []string{"legacy-1", "legacy-2"}) {
		t.Fatalf("HiddenModels = %v, want [legacy-1 legacy-2]", claudeCfg.HiddenModels)
	}
	if !slices.Equal(claudeCfg.ModelOrder, []string{"mock-first", "mock-second"}) {
		t.Fatalf("ModelOrder = %v, want [mock-first mock-second]", claudeCfg.ModelOrder)
	}

	cloned := cfg.Clone()
	cloned.Providers["claude"].HiddenModels[0] = "mutated"
	cloned.Providers["claude"].ModelOrder[0] = "mutated"
	if cfg.Providers["claude"].HiddenModels[0] != "legacy-1" || cfg.Providers["claude"].ModelOrder[0] != "mock-first" {
		t.Fatal("Clone aliased HiddenModels or ModelOrder slices")
	}

	roundTripDir := t.TempDir()
	cfg.HomeDir = roundTripDir
	check.NoError(t, Save(cfg), "Save")
	reloaded, err := LoadFromDir(roundTripDir)
	check.NoError(t, err, "LoadFromDir roundtrip")
	if reloaded.Defaults.FallbackProvider != "codex" || reloaded.Defaults.FallbackModel != "mock-backup" {
		t.Fatalf("round-trip lost fallback defaults: %+v", reloaded.Defaults)
	}
	if !slices.Equal(reloaded.Providers["claude"].HiddenModels, []string{"legacy-1", "legacy-2"}) {
		t.Fatalf("round-trip lost HiddenModels: %v", reloaded.Providers["claude"].HiddenModels)
	}
	if !slices.Equal(reloaded.Providers["claude"].ModelOrder, []string{"mock-first", "mock-second"}) {
		t.Fatalf("round-trip lost ModelOrder: %v", reloaded.Providers["claude"].ModelOrder)
	}
}
