package app

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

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

	adapters, _ := buildAdapters(cfg, secretStore, nil)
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

func TestPrepareProviderLoginNeverLeaksProcessEnvOrSecretEnv(t *testing.T) {
	t.Setenv("XOCODE_DAEMON_SENTINEL", "daemon-only-secret-value")

	ctx := context.Background()
	tmp := t.TempDir()
	secretStore, err := secrets.New(tmp, nil)
	if err != nil {
		t.Fatalf("secrets.New: %v", err)
	}
	secretVal := "sk-ant-resolved-secret-must-not-leak"
	ref, err := secretStore.Put(ctx, secretVal)
	if err != nil {
		t.Fatalf("secretStore.Put: %v", err)
	}

	claudeDir := filepath.Join(tmp, "claude-work")
	enabled := true
	cfg := config.DefaultConfig(tmp)
	cfg.Defaults.Provider = "claude-work"
	cfg.Providers = map[domain.ProviderInstanceID]config.ProviderInstanceConfig{
		"claude-work": {
			Driver:    domain.DriverClaude,
			Enabled:   &enabled,
			ConfigDir: claudeDir,
			Env: map[string]string{
				"ANTHROPIC_BASE_URL": "https://proxy.example.test",
				"LEAKY_API_TOKEN":    "raw-token-must-not-leak",
				"REF_IN_ENV":         "op://vault/item/field",
			},
			SecretEnv: map[string]domain.SecretRef{
				"ANTHROPIC_API_KEY": ref,
			},
		},
	}
	if err := config.Save(cfg); err != nil {
		t.Fatalf("config.Save: %v", err)
	}

	a, err := Open(ctx, WithHomeDir(tmp), WithDisableCheckpoints(true))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = a.Close(context.Background()) }()

	plan, err := a.PrepareProviderLogin(ctx, "claude-work")
	if err != nil {
		t.Fatalf("PrepareProviderLogin: %v", err)
	}
	if plan.Mode != "cli" {
		t.Fatalf("expected mode=cli, got %q", plan.Mode)
	}
	if !slices.Contains(plan.Env, "CLAUDE_CONFIG_DIR="+claudeDir) {
		t.Fatalf("expected CLAUDE_CONFIG_DIR in LoginPlan.Env, got %v", plan.Env)
	}
	if !slices.Contains(plan.Env, "ANTHROPIC_BASE_URL=https://proxy.example.test") {
		t.Fatalf("expected non-secret ANTHROPIC_BASE_URL in LoginPlan.Env, got %v", plan.Env)
	}
	joined := strings.Join(plan.Env, "\n")
	for _, forbidden := range []string{
		"XOCODE_DAEMON_SENTINEL",
		"daemon-only-secret-value",
		"ANTHROPIC_API_KEY",
		secretVal,
		"LEAKY_API_TOKEN",
		"raw-token-must-not-leak",
		"REF_IN_ENV",
		"op://vault/item/field",
		"PATH=",
	} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("LoginPlan.Env must not leak %q, got %v", forbidden, plan.Env)
		}
	}

	if runtime.GOOS != "windows" {
		fakeACP := filepath.Join(tmp, "fake-acp")
		script := "#!/bin/sh\nwhile IFS= read -r line; do\n" +
			"case \"$line\" in\n" +
			"*'\"method\":\"initialize\"'*) echo '{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":1,\"authMethods\":[{\"id\":\"oauth\",\"name\":\"OAuth\",\"type\":\"oauth\"}]}}' ;;\n" +
			"esac\n" +
			"done\n"
		if err := os.WriteFile(fakeACP, []byte(script), 0o755); err != nil {
			t.Fatalf("write fake-acp: %v", err)
		}
		if _, err := a.UpdateConfig(func(c *config.Config) error {
			c.Providers["acp-work"] = config.ProviderInstanceConfig{
				Driver:  domain.DriverACP,
				Enabled: &enabled,
				Command: fakeACP,
				Env: map[string]string{
					"ACP_SAFE_VAR": "1",
				},
				SecretEnv: map[string]domain.SecretRef{
					"ACP_TOKEN": ref,
				},
			}
			return nil
		}); err != nil {
			t.Fatalf("UpdateConfig acp-work: %v", err)
		}
		acpPlan, err := a.PrepareProviderLogin(ctx, "acp-work")
		if err != nil {
			t.Fatalf("PrepareProviderLogin acp-work: %v", err)
		}
		if acpPlan.Mode != "acp" {
			t.Fatalf("expected mode=acp, got %q", acpPlan.Mode)
		}
		if len(acpPlan.Env) != 0 {
			t.Fatalf("expected empty LoginPlan.Env for acp mode, got %v", acpPlan.Env)
		}
		if len(acpPlan.AuthMethods) != 1 || acpPlan.AuthMethods[0].ID != "oauth" {
			t.Fatalf("expected discovered oauth method, got %+v", acpPlan.AuthMethods)
		}
	}
}

func TestUpdateConfigDoesNotBlockOnOpSecretResolution(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test runs on unix")
	}

	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	opMarker := filepath.Join(tmp, "op-called")
	fakeOp := filepath.Join(binDir, "op")
	if err := os.WriteFile(fakeOp, []byte("#!/bin/sh\ntouch "+opMarker+"\nsleep 30\n"), 0o755); err != nil {
		t.Fatalf("write fake op: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("OP_CONNECT_HOST", "")
	t.Setenv("OP_CONNECT_TOKEN", "")

	ctx := context.Background()
	a, err := Open(ctx, WithHomeDir(tmp), WithDisableCheckpoints(true))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = a.Close(context.Background()) }()

	enabled := true
	done := make(chan error, 1)
	go func() {
		_, err := a.UpdateConfig(func(c *config.Config) error {
			if c.Providers == nil {
				c.Providers = make(map[domain.ProviderInstanceID]config.ProviderInstanceConfig)
			}
			c.Providers["claude-op"] = config.ProviderInstanceConfig{
				Driver:  domain.DriverClaude,
				Enabled: &enabled,
				SecretEnv: map[string]domain.SecretRef{
					"ANTHROPIC_API_KEY": "op://vault/item/field",
				},
			}
			return nil
		})
		done <- err
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("UpdateConfig: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("UpdateConfig hung waiting on op:// secret resolution while holding cfgMu")
	}

	if _, err := os.Stat(opMarker); !os.IsNotExist(err) {
		t.Fatalf("expected UpdateConfig not to invoke op CLI eagerly")
	}
}

func TestLogoutProviderRunsCLIForClaudeWithIsolatedConfigDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test runs on unix")
	}
	t.Parallel()

	ctx := context.Background()
	tmp := t.TempDir()
	claudeDir := filepath.Join(tmp, "claude-iso")
	marker := filepath.Join(tmp, "logout.log")
	fakeClaude := filepath.Join(tmp, "fake-claude")
	script := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo '2.0.0 (Claude Code)'; exit 0; fi\necho \"$*|$CLAUDE_CONFIG_DIR\" >> " + marker + "\nexit 0\n"
	if err := os.WriteFile(fakeClaude, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake-claude: %v", err)
	}

	enabled := true
	cfg := config.DefaultConfig(tmp)
	cfg.Defaults.Provider = "claude-iso"
	cfg.Providers = map[domain.ProviderInstanceID]config.ProviderInstanceConfig{
		"claude-iso": {
			Driver:    domain.DriverClaude,
			Enabled:   &enabled,
			Command:   fakeClaude,
			ConfigDir: claudeDir,
		},
	}
	if err := config.Save(cfg); err != nil {
		t.Fatalf("config.Save: %v", err)
	}

	a, err := Open(ctx, WithHomeDir(tmp), WithDisableCheckpoints(true))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = a.Close(context.Background()) }()

	if _, err := a.LogoutProvider(ctx, "claude-iso"); err != nil {
		t.Fatalf("LogoutProvider: %v", err)
	}
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("read logout marker: %v", err)
	}
	if !strings.Contains(string(data), "auth logout|"+claudeDir) {
		t.Fatalf("expected claude logout invoked with CLAUDE_CONFIG_DIR=%s, got %q", claudeDir, string(data))
	}
}

func TestBuildProviderLoginPlanAndLogoutForPi(t *testing.T) {
	t.Setenv("XOCODE_PI_SENTINEL", "daemon-only-pi-secret")

	ctx := context.Background()
	tmp := t.TempDir()
	secretStore, err := secrets.New(tmp, nil)
	if err != nil {
		t.Fatalf("secrets.New: %v", err)
	}
	secretVal := "pi-secret-token-must-not-leak"
	ref, err := secretStore.Put(ctx, secretVal)
	if err != nil {
		t.Fatalf("secretStore.Put: %v", err)
	}

	piCfg := config.ProviderInstanceConfig{
		Driver:      domain.DriverPi,
		DisplayName: "Pi",
		Command:     "pi-acp",
		Workdir:     tmp,
		Env: map[string]string{
			"PI_BASE_URL":     "https://pi.example.test",
			"LEAKY_API_TOKEN": "raw-pi-token-must-not-leak",
			"REF_IN_ENV":      "op://vault/item/field",
		},
		SecretEnv: map[string]domain.SecretRef{
			"PI_API_KEY": ref,
		},
	}

	plan, err := BuildProviderLoginPlan(ctx, "pi", piCfg, secretStore)
	if err != nil {
		t.Fatalf("BuildProviderLoginPlan(pi): %v", err)
	}
	if plan.Mode != "cli" {
		t.Fatalf("expected mode=cli, got %q", plan.Mode)
	}
	if plan.Command != "pi" {
		t.Fatalf("expected legacy pi-acp to resolve to pi, got %q", plan.Command)
	}
	if len(plan.Args) != 0 {
		t.Fatalf("expected no hardcoded pi login subcommand args, got %v", plan.Args)
	}
	if strings.TrimSpace(plan.Guidance) == "" {
		t.Fatalf("expected non-empty guidance for Pi login plan")
	}
	if !slices.Contains(plan.Env, "PI_BASE_URL=https://pi.example.test") {
		t.Fatalf("expected safe PI_BASE_URL in LoginPlan.Env, got %v", plan.Env)
	}
	joined := strings.Join(plan.Env, "\n")
	for _, forbidden := range []string{
		"XOCODE_PI_SENTINEL",
		"daemon-only-pi-secret",
		"PI_API_KEY",
		secretVal,
		"LEAKY_API_TOKEN",
		"raw-pi-token-must-not-leak",
		"REF_IN_ENV",
		"op://vault/item/field",
	} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("Pi LoginPlan.Env must not leak %q, got %v", forbidden, plan.Env)
		}
	}

	legacyWithArgs := piCfg
	legacyWithArgs.Args = []string{"--legacy-flag"}
	if _, err := BuildProviderLoginPlan(ctx, "pi-legacy", legacyWithArgs, secretStore); err == nil || !strings.Contains(err.Error(), "pi-acp") {
		t.Fatalf("expected legacy pi-acp args migration error from BuildProviderLoginPlan, got %v", err)
	}
	if _, err := BuildProviderLogoutPlan("pi-legacy", legacyWithArgs); err == nil || !strings.Contains(err.Error(), "pi-acp") {
		t.Fatalf("expected legacy pi-acp args migration error from BuildProviderLogoutPlan, got %v", err)
	}

	logoutPlan, err := BuildProviderLogoutPlan("pi", piCfg)
	if err != nil {
		t.Fatalf("BuildProviderLogoutPlan(pi): %v", err)
	}
	if logoutPlan.Mode != "guidance" {
		t.Fatalf("expected mode=guidance for Pi logout, got %q", logoutPlan.Mode)
	}
	if logoutPlan.Command != "pi" {
		t.Fatalf("expected legacy pi-acp to resolve to pi in logout plan, got %q", logoutPlan.Command)
	}
	if !strings.Contains(logoutPlan.Guidance, "secret_env") {
		t.Fatalf("expected actionable secret_env guidance for Pi logout, got %q", logoutPlan.Guidance)
	}

	if runtime.GOOS != "windows" {
		fakePi := filepath.Join(tmp, "fake-pi")
		if err := os.WriteFile(fakePi, []byte("#!/bin/sh\necho 'pi 1.0.0'\nexit 0\n"), 0o755); err != nil {
			t.Fatalf("write fake-pi: %v", err)
		}
		enabled := true
		cfg := config.DefaultConfig(tmp)
		cfg.Defaults.Provider = "pi-work"
		cfg.Providers = map[domain.ProviderInstanceID]config.ProviderInstanceConfig{
			"pi-work": {
				Driver:  domain.DriverPi,
				Enabled: &enabled,
				Command: fakePi,
			},
		}
		if err := config.Save(cfg); err != nil {
			t.Fatalf("config.Save: %v", err)
		}
		a, err := Open(ctx, WithHomeDir(tmp), WithDisableCheckpoints(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = a.Close(context.Background()) }()

		res, err := a.LogoutProvider(ctx, "pi-work")
		if err != nil {
			t.Fatalf("LogoutProvider(pi-work): %v", err)
		}
		if res.LoggedOut {
			t.Fatalf("expected LoggedOut=false for Pi guidance logout, got %+v", res)
		}
		if strings.TrimSpace(res.Guidance) == "" {
			t.Fatalf("expected non-empty guidance from LogoutProvider(pi-work)")
		}
	}
}

func TestSetProviderSecretEnvStoresSecretRefSavesConfigAndReprobes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test runs on unix")
	}
	t.Parallel()

	ctx := context.Background()
	tmp := t.TempDir()
	fakeACP := filepath.Join(tmp, "fake-acp-env")
	script := "#!/bin/sh\nwhile IFS= read -r line; do\n" +
		"case \"$line\" in\n" +
		"*'\"method\":\"initialize\"'*)\n" +
		"  if [ -n \"$TEST_PROVIDER_API_KEY\" ]; then\n" +
		"    echo '{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":1,\"agentInfo\":{\"name\":\"FakeACP\",\"version\":\"1.0.0\"}}}'\n" +
		"  else\n" +
		"    echo '{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":1,\"authMethods\":[{\"id\":\"api-key\",\"name\":\"API Key\",\"type\":\"env_var\",\"envVar\":\"TEST_PROVIDER_API_KEY\"}]}}'\n" +
		"  fi ;;\n" +
		"*'\"method\":\"authenticate\"'*)\n" +
		"  if [ -n \"$TEST_PROVIDER_API_KEY\" ]; then\n" +
		"    echo '{\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{}}'\n" +
		"  else\n" +
		"    echo '{\"jsonrpc\":\"2.0\",\"id\":2,\"error\":{\"code\":-32000,\"message\":\"Authentication required\"}}'\n" +
		"  fi ;;\n" +
		"*'\"method\":\"session/new\"'*)\n" +
		"  if [ -n \"$TEST_PROVIDER_API_KEY\" ]; then\n" +
		"    echo '{\"jsonrpc\":\"2.0\",\"id\":3,\"result\":{\"sessionId\":\"sess_1\"}}'\n" +
		"  else\n" +
		"    echo '{\"jsonrpc\":\"2.0\",\"id\":3,\"error\":{\"code\":-32000,\"message\":\"Authentication required\"}}'\n" +
		"  fi ;;\n" +
		"esac\n" +
		"done\n"
	if err := os.WriteFile(fakeACP, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake-acp-env: %v", err)
	}

	enabled := true
	cfg := config.DefaultConfig(tmp)
	cfg.Defaults.Provider = "prov-secret"
	cfg.Providers = map[domain.ProviderInstanceID]config.ProviderInstanceConfig{
		"prov-secret": {
			Driver:  domain.DriverACP,
			Enabled: &enabled,
			Command: fakeACP,
		},
	}
	if err := config.Save(cfg); err != nil {
		t.Fatalf("config.Save: %v", err)
	}

	a, err := Open(ctx, WithHomeDir(tmp), WithDisableCheckpoints(true))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = a.Close(context.Background()) }()

	rawSecret := "sk-live-very-secret-token-98765"
	probe, err := a.SetProviderSecretEnv(ctx, SetProviderSecretEnvInput{
		InstanceID: "prov-secret",
		EnvVar:     "TEST_PROVIDER_API_KEY",
		Value:      rawSecret,
		MethodID:   "api-key",
		SaveMethod: true,
	})
	if err != nil {
		t.Fatalf("SetProviderSecretEnv: %v", err)
	}
	if !probe.Available {
		t.Fatalf("expected provider to become available after storing secret, got %+v", probe)
	}

	updated := a.Config().Providers["prov-secret"]
	ref := updated.SecretEnv["TEST_PROVIDER_API_KEY"]
	if !strings.HasPrefix(string(ref), "sec_") {
		t.Fatalf("expected stored SecretEnv ref with sec_ prefix, got %q", ref)
	}
	if updated.AuthMethod != "api-key" {
		t.Fatalf("expected AuthMethod=api-key, got %q", updated.AuthMethod)
	}

	rawConfig, err := os.ReadFile(filepath.Join(tmp, "config.toml"))
	if err != nil {
		t.Fatalf("read config.toml: %v", err)
	}
	if strings.Contains(string(rawConfig), rawSecret) {
		t.Fatalf("config.toml must never contain raw secret value")
	}

	resolved, ok, err := a.secrets.Get(ctx, ref)
	if err != nil || !ok || resolved != rawSecret {
		t.Fatalf("expected secret store to resolve %q, got ok=%v err=%v", ref, ok, err)
	}

	if _, err := a.SetProviderSecretEnv(ctx, SetProviderSecretEnvInput{
		InstanceID: "prov-secret",
		EnvVar:     "TEST_PROVIDER_API_KEY",
		Value:      "sec_../bad-secret-value",
	}); err == nil {
		t.Fatalf("expected invalid secret reference to fail")
	} else if strings.Contains(err.Error(), "bad-secret-value") {
		t.Fatalf("error must not echo secret input, got %q", err.Error())
	}

	if _, err := a.SetProviderSecretEnv(ctx, SetProviderSecretEnvInput{
		InstanceID: "prov-secret",
		EnvVar:     "TEST_PROVIDER_API_KEY",
		Value:      string(ref),
	}); err != nil {
		t.Fatalf("SetProviderSecretEnv with existing sec_ ref: %v", err)
	}
	if got := a.Config().Providers["prov-secret"].SecretEnv["TEST_PROVIDER_API_KEY"]; got != ref {
		t.Fatalf("expected existing ref %q preserved, got %q", ref, got)
	}
}
