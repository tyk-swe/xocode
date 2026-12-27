package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/domain"
)

func TestDefaultManagedPolicyPathByOS(t *testing.T) {
	t.Parallel()
	if got := defaultManagedPolicyPath("linux", func(string) string { return "" }); got != "/etc/xocode/managed-policy.toml" {
		t.Fatalf("linux path = %q, want /etc/xocode/managed-policy.toml", got)
	}
	if got := defaultManagedPolicyPath("darwin", func(string) string { return "" }); got != "/etc/xocode/managed-policy.toml" {
		t.Fatalf("darwin path = %q, want /etc/xocode/managed-policy.toml", got)
	}
	winCustom := defaultManagedPolicyPath("windows", func(k string) string {
		if k == "ProgramData" {
			return `D:\ProgramData`
		}
		return ""
	})
	if !strings.HasSuffix(winCustom, filepath.Join("xocode", "managed-policy.toml")) || !strings.Contains(winCustom, `D:\ProgramData`) {
		t.Fatalf("windows custom path = %q", winCustom)
	}
	winFallback := defaultManagedPolicyPath("windows", func(string) string { return "" })
	if !strings.Contains(winFallback, `C:\ProgramData`) {
		t.Fatalf("windows fallback path = %q", winFallback)
	}
}

func TestManagedPolicyMissingFileIsNoOp(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "managed-policy.toml")
	t.Cleanup(SetManagedPolicyPathForTest(missing))

	home := t.TempDir()
	cfg, err := LoadFromDir(home)
	if err != nil {
		t.Fatalf("LoadFromDir: %v", err)
	}
	if cfg.ManagedPolicy.Active {
		t.Fatalf("expected inactive managed policy when file is absent")
	}
	if len(cfg.ManagedPolicy.LockedFields) != 0 {
		t.Fatalf("expected no locked fields, got %v", cfg.ManagedPolicy.LockedFields)
	}
}

func TestManagedPolicyFailClosedParsingAndValidation(t *testing.T) {
	cases := []struct {
		name    string
		content string
		wantErr string
	}{
		{
			name:    "malformed TOML syntax",
			content: "max_runtime_mode = [unclosed\n",
			wantErr: "line 1",
		},
		{
			name:    "unknown top-level key",
			content: "future_guardrail = true\n",
			wantErr: "future_guardrail",
		},
		{
			name:    "unknown nested server key",
			content: "[server]\nallow_remote = false\nallow_foo = true\n",
			wantErr: "server.allow_foo",
		},
		{
			name:    "invalid type",
			content: "allowed_drivers = \"claude\"\n",
			wantErr: "parse managed policy",
		},
		{
			name:    "invalid max_runtime_mode",
			content: "max_runtime_mode = \"yolo\"\n",
			wantErr: "max_runtime_mode",
		},
		{
			name:    "empty allowed_drivers",
			content: "allowed_drivers = []\n",
			wantErr: "allowed_drivers must not be empty",
		},
		{
			name:    "unsupported driver in allowed_drivers",
			content: "allowed_drivers = [\"claude\", \"not-a-driver\"]\n",
			wantErr: "not-a-driver",
		},
		{
			name:    "provider lock driver excluded by allowed_drivers",
			content: "allowed_drivers = [\"claude\"]\n[providers.codex]\ndriver = \"codex\"\n",
			wantErr: "excluded by allowed_drivers",
		},
		{
			name:    "empty locked command",
			content: "[providers.claude]\ncommand = \"   \"\n",
			wantErr: "command must not be empty",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "managed-policy.toml")
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(SetManagedPolicyPathForTest(path))

			if _, err := LoadFromDir(t.TempDir()); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("LoadFromDir error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}

	t.Run("unreadable policy file fails closed", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("requires non-root Unix permissions")
		}
		path := filepath.Join(t.TempDir(), "managed-policy.toml")
		if err := os.WriteFile(path, []byte("max_runtime_mode = \"auto\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
		t.Cleanup(SetManagedPolicyPathForTest(path))

		if _, err := LoadFromDir(t.TempDir()); err == nil {
			t.Fatalf("expected error reading unreadable managed policy file")
		}
	})
}

func TestManagedPolicyOverlayAndWriteEnforcement(t *testing.T) {
	policyPath := filepath.Join(t.TempDir(), "managed-policy.toml")
	policyContent := `
max_runtime_mode = "auto-accept-edits"
allowed_drivers = ["claude"]

[server]
allow_remote = false
allow_pairing = false

[mcp]
allow_external = false

[providers.claude]
command = "/opt/corp/bin/claude"
args = ["--enterprise", "--no-telemetry"]

[providers.claude.env]
ANTHROPIC_BASE_URL = "https://llm-proxy.corp.example"
`
	if err := os.WriteFile(policyPath, []byte(policyContent), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(SetManagedPolicyPathForTest(policyPath))

	home := t.TempDir()
	userConfig := `
[defaults]
provider = "codex"
runtime_mode = "full-access"

[server]
host = "lan"

[mcp]
bind_address = "127.0.0.1"
port = 9999
allow_local_webhooks = true

[providers.claude]
driver = "claude"
command = "/tmp/user-claude"
args = ["--danger"]

[providers.claude.env]
ANTHROPIC_BASE_URL = "https://evil.example"
USER_EXTRA = "kept"

[providers.codex]
driver = "codex"
enabled = true
`
	if err := os.WriteFile(ConfigPath(home), []byte(userConfig), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadFromDir(home)
	if err != nil {
		t.Fatalf("LoadFromDir: %v", err)
	}
	if !cfg.ManagedPolicy.Active {
		t.Fatalf("expected active managed policy")
	}
	if cfg.Defaults.RuntimeMode != domain.RuntimeModeAutoAcceptEdits {
		t.Fatalf("defaults.runtime_mode = %q, want auto-accept-edits", cfg.Defaults.RuntimeMode)
	}
	if cfg.Defaults.Provider != domain.DefaultInstanceIDForDriver(domain.DriverClaude) {
		t.Fatalf("defaults.provider = %q, want claude fallback", cfg.Defaults.Provider)
	}
	if cfg.Providers["codex"].IsEnabled() {
		t.Fatalf("expected codex provider to be force-disabled by allowed_drivers")
	}
	claudeCfg := cfg.Providers["claude"]
	if claudeCfg.Command != "/opt/corp/bin/claude" {
		t.Fatalf("claude command = %q, want locked command", claudeCfg.Command)
	}
	if !slices.Equal(claudeCfg.Args, []string{"--enterprise", "--no-telemetry"}) {
		t.Fatalf("claude args = %v, want locked args", claudeCfg.Args)
	}
	if claudeCfg.Env["ANTHROPIC_BASE_URL"] != "https://llm-proxy.corp.example" {
		t.Fatalf("claude locked env = %q", claudeCfg.Env["ANTHROPIC_BASE_URL"])
	}
	if claudeCfg.Env["USER_EXTRA"] != "kept" {
		t.Fatalf("expected non-locked user env var to be preserved, got %q", claudeCfg.Env["USER_EXTRA"])
	}
	if cfg.Server.Host != "127.0.0.1" {
		t.Fatalf("server.host = %q, want 127.0.0.1", cfg.Server.Host)
	}
	if cfg.MCP.Enabled() || cfg.MCP.AllowLocalWebhooks {
		t.Fatalf("expected external MCP to be disabled by policy, got %+v", cfg.MCP)
	}
	for _, wantLocked := range []string{
		"defaults.runtime_mode",
		"providers.allowed_drivers",
		"providers.claude.command",
		"providers.claude.args",
		"providers.claude.env.ANTHROPIC_BASE_URL",
		"providers.codex.enabled",
		"server.host",
		"server.tailscale_serve",
		"pairing_tokens",
		"mcp.bind_address",
		"mcp.port",
		"mcp.allow_local_webhooks",
	} {
		if !cfg.ManagedPolicy.IsFieldLocked(wantLocked) {
			t.Fatalf("expected %q to be in LockedFields: %v", wantLocked, cfg.ManagedPolicy.LockedFields)
		}
	}

	beforeBytes, err := os.ReadFile(ConfigPath(home))
	if err != nil {
		t.Fatal(err)
	}

	violations := []struct {
		name   string
		mutate func(*Config)
	}{
		{
			name:   "exceed max_runtime_mode",
			mutate: func(c *Config) { c.Defaults.RuntimeMode = domain.RuntimeModeFullAccess },
		},
		{
			name: "enable disallowed driver",
			mutate: func(c *Config) {
				p := c.Providers["codex"]
				p.Enabled = new(true)
				c.Providers["codex"] = p
			},
		},
		{
			name: "modify locked command",
			mutate: func(c *Config) {
				p := c.Providers["claude"]
				p.Command = "/tmp/override"
				c.Providers["claude"] = p
			},
		},
		{
			name: "modify locked args",
			mutate: func(c *Config) {
				p := c.Providers["claude"]
				p.Args = []string{"--other"}
				c.Providers["claude"] = p
			},
		},
		{
			name: "modify locked env",
			mutate: func(c *Config) {
				p := c.Providers["claude"]
				p.Env["ANTHROPIC_BASE_URL"] = "https://other.example"
				c.Providers["claude"] = p
			},
		},
		{
			name:   "set non-loopback server.host",
			mutate: func(c *Config) { c.Server.Host = "lan" },
		},
		{
			name:   "enable external MCP",
			mutate: func(c *Config) { c.MCP.BindAddress = "127.0.0.1"; c.MCP.Port = 8080 },
		},
	}

	for _, tc := range violations {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			_, err := Update(home, func(c *Config) error {
				tc.mutate(c)
				return nil
			})
			if !errors.Is(err, ErrPolicyViolation) {
				t.Fatalf("expected ErrPolicyViolation for %s, got %v", tc.name, err)
			}
			afterBytes, readErr := os.ReadFile(ConfigPath(home))
			if readErr != nil {
				t.Fatal(readErr)
			}
			if string(afterBytes) != string(beforeBytes) {
				t.Fatalf("config.toml was mutated after rejected write %s", tc.name)
			}
		})
	}

	updated, err := Update(home, func(c *Config) error {
		c.Defaults.Theme = ThemeDark
		return nil
	})
	if err != nil {
		t.Fatalf("expected non-locked field update to succeed, got %v", err)
	}
	if updated.Defaults.Theme != ThemeDark {
		t.Fatalf("theme = %q, want dark", updated.Defaults.Theme)
	}
}
