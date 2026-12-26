package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/config"
)

func runCLIForPolicyTest(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := NewRootCommand(WithStreams(&stdout, &stderr))
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(context.Background())
	return stdout.String(), stderr.String(), err
}

func TestPolicyValidateCommand(t *testing.T) {
	t.Parallel()

	validPath := filepath.Join(t.TempDir(), "valid-policy.toml")
	validContent := `
max_runtime_mode = "auto-accept-edits"
allowed_drivers = ["claude", "codex"]

[server]
allow_remote = false
allow_pairing = false

[mcp]
allow_external = false

[providers.claude]
command = "/usr/local/bin/claude"
args = ["--strict"]
`
	if err := os.WriteFile(validPath, []byte(validContent), 0o600); err != nil {
		t.Fatal(err)
	}

	stdout, _, err := runCLIForPolicyTest(t, "policy", "validate", validPath)
	if err != nil {
		t.Fatalf("policy validate valid file: %v", err)
	}
	if !strings.Contains(stdout, "Valid managed policy:") || !strings.Contains(stdout, "auto-accept-edits") {
		t.Fatalf("unexpected stdout: %s", stdout)
	}

	jsonOut, _, err := runCLIForPolicyTest(t, "--json", "policy", "validate", validPath)
	if err != nil {
		t.Fatalf("policy validate --json: %v", err)
	}
	var parsed struct {
		Valid  bool                      `json:"valid"`
		Policy config.ManagedPolicyState `json:"policy"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &parsed); err != nil {
		t.Fatalf("unmarshal json: %v\nraw: %s", err, jsonOut)
	}
	if !parsed.Valid || !parsed.Policy.Active || parsed.Policy.MaxRuntimeMode != "auto-accept-edits" {
		t.Fatalf("unexpected json payload: %+v", parsed)
	}

	unknownKeyPath := filepath.Join(t.TempDir(), "unknown-key.toml")
	if err := os.WriteFile(unknownKeyPath, []byte("unsupported_future_key = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLIForPolicyTest(t, "policy", "validate", unknownKeyPath); err == nil || !strings.Contains(err.Error(), "unsupported_future_key") {
		t.Fatalf("expected unknown key error, got %v", err)
	}

	syntaxErrPath := filepath.Join(t.TempDir(), "syntax-err.toml")
	if err := os.WriteFile(syntaxErrPath, []byte("max_runtime_mode = \"auto\"\nbroken = [1, 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLIForPolicyTest(t, "policy", "validate", syntaxErrPath); err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("expected line diagnostic for syntax error, got %v", err)
	}
}

func TestPolicyStatusAndConfigEnforcementCLI(t *testing.T) {
	home := t.TempDir()
	policyPath := filepath.Join(t.TempDir(), "managed-policy.toml")
	t.Cleanup(config.SetManagedPolicyPathForTest(policyPath))

	stdout, _, err := runCLIForPolicyTest(t, "--home", home, "policy", "status")
	if err != nil {
		t.Fatalf("policy status inactive: %v", err)
	}
	if !strings.Contains(stdout, "Managed Policy: inactive") {
		t.Fatalf("expected inactive status, got:\n%s", stdout)
	}

	policyContent := `
max_runtime_mode = "approval-required"
allowed_drivers = ["claude"]

[server]
allow_remote = false
allow_pairing = false

[mcp]
allow_external = false

[providers.claude]
command = "/opt/bin/claude"
`
	if err := os.WriteFile(policyPath, []byte(policyContent), 0o600); err != nil {
		t.Fatal(err)
	}

	stdout, _, err = runCLIForPolicyTest(t, "--home", home, "policy", "status")
	if err != nil {
		t.Fatalf("policy status active: %v", err)
	}
	for _, want := range []string{
		"Managed Policy: active",
		"Max Runtime Mode: approval-required",
		"Allowed Drivers:  claude",
		"Remote Server:    disallowed",
		"Remote Pairing:   disallowed",
		"External MCP:     disallowed",
		"providers.claude.command",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("policy status missing %q in:\n%s", want, stdout)
		}
	}

	jsonOut, _, err := runCLIForPolicyTest(t, "--home", home, "--json", "policy", "status")
	if err != nil {
		t.Fatalf("policy status --json: %v", err)
	}
	var statusPayload config.ManagedPolicyState
	if err := json.Unmarshal([]byte(jsonOut), &statusPayload); err != nil {
		t.Fatalf("unmarshal policy status json: %v\n%s", err, jsonOut)
	}
	if !statusPayload.Active || statusPayload.Source != policyPath || statusPayload.MaxRuntimeMode != "approval-required" {
		t.Fatalf("unexpected policy status json: %+v", statusPayload)
	}

	showOut, _, err := runCLIForPolicyTest(t, "--home", home, "config", "show")
	if err != nil {
		t.Fatalf("config show: %v", err)
	}
	if !strings.Contains(showOut, "Managed Policy:     active") || !strings.Contains(showOut, "[locked by policy]") {
		t.Fatalf("expected locked indicators in config show:\n%s", showOut)
	}

	if _, _, err := runCLIForPolicyTest(t, "--home", home, "config", "set", "defaults.runtime_mode", "full-access"); err == nil || !strings.Contains(err.Error(), "managed policy violation") {
		t.Fatalf("expected policy violation on config set runtime_mode, got %v", err)
	}
	if _, _, err := runCLIForPolicyTest(t, "--home", home, "config", "set", "providers.codex.enabled", "true"); err == nil || !strings.Contains(err.Error(), "managed policy violation") {
		t.Fatalf("expected policy violation on enabling disallowed codex driver, got %v", err)
	}

	if err := os.WriteFile(policyPath, []byte("unknown_policy_key = 123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLIForPolicyTest(t, "--home", home, "policy", "status"); err == nil || !strings.Contains(err.Error(), "unknown_policy_key") {
		t.Fatalf("expected fail-closed error on invalid system policy, got %v", err)
	}
}
