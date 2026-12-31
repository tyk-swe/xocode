package cli_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/cli"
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

	script := "#!/bin/sh\necho \"$*|$CLAUDE_CONFIG_DIR\" >> " + markerPath + "\nexit 0\n"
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
	if !strings.Contains(logText, "auth login|"+claudeDir) || !strings.Contains(logText, "auth logout|"+claudeDir) {
		t.Fatalf("expected fake-claude login and logout invoked with CLAUDE_CONFIG_DIR=%s, got:\n%s", claudeDir, logText)
	}
}

func TestCLIProviderAddSecretEnvPreservesOpAndSecRefs(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	opRef := "op://vault/item/field"
	secRef := "sec_existing-reference-123"

	mustRunCLI(t, homeDir, nil,
		"provider", "add", "claude-op",
		"--driver", "claude",
		"--secret-env", "ANTHROPIC_API_KEY="+opRef,
		"--secret-env", "EXTRA_SECRET="+secRef,
	)

	cfg, err := config.LoadFromDir(homeDir)
	if err != nil {
		t.Fatalf("config.LoadFromDir: %v", err)
	}
	entry, ok := cfg.Providers["claude-op"]
	if !ok {
		t.Fatalf("expected claude-op in config")
	}
	if got := entry.SecretEnv["ANTHROPIC_API_KEY"]; got != domain.SecretRef(opRef) {
		t.Fatalf("expected ANTHROPIC_API_KEY=%q stored directly, got %q", opRef, got)
	}
	if got := entry.SecretEnv["EXTRA_SECRET"]; got != domain.SecretRef(secRef) {
		t.Fatalf("expected EXTRA_SECRET=%q stored directly, got %q", secRef, got)
	}

	secretsDir := filepath.Join(homeDir, config.SecretsDirName)
	if entries, err := os.ReadDir(secretsDir); err == nil && len(entries) != 0 {
		t.Fatalf("expected no local secret files created for op:// or sec_ refs, found %d", len(entries))
	}

	if _, _, err := runCLI(t, homeDir, nil,
		"provider", "add", "claude-bad-op",
		"--driver", "claude",
		"--secret-env", "ANTHROPIC_API_KEY=op://incomplete",
	); err == nil {
		t.Fatalf("expected error for malformed op:// reference")
	}
}

func TestCLIProviderLoginTerminalAuthRequiresConfirmationAndOmitsSecrets(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake binary test runs on unix")
	}
	t.Parallel()

	homeDir := t.TempDir()
	markerPath := filepath.Join(homeDir, "term-auth.log")
	authCmd := filepath.Join(homeDir, "fake-term-auth")
	if err := os.WriteFile(authCmd, []byte("#!/bin/sh\necho \"$1|$OTHER_SECRET\" >> "+markerPath+"\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write fake-term-auth: %v", err)
	}

	fakeACP := filepath.Join(homeDir, "fake-acp")
	acpScript := "#!/bin/sh\nwhile IFS= read -r line; do\n" +
		"case \"$line\" in\n" +
		"*'\"method\":\"initialize\"'*) echo '{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":1,\"authMethods\":[{\"id\":\"term\",\"name\":\"Terminal Sign In\",\"type\":\"terminal\",\"_meta\":{\"terminal-auth\":{\"command\":\"" + authCmd + "\",\"args\":[\"login-now\"]}}}]}}' ;;\n" +
		"esac\n" +
		"done\n"
	if err := os.WriteFile(fakeACP, []byte(acpScript), 0o755); err != nil {
		t.Fatalf("write fake-acp: %v", err)
	}

	mustRunCLI(t, homeDir, nil,
		"provider", "add", "acp-term",
		"--driver", "acp",
		"--command", fakeACP,
		"--secret-env", "OTHER_SECRET=top-secret-must-not-leak",
	)

	runLoginWithInput := func(input string) (string, error) {
		var stdout, stderr bytes.Buffer
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		root := cli.NewRootCommand(cli.WithStreams(&stdout, &stderr))
		root.SetIn(strings.NewReader(input))
		root.SetArgs([]string{"--home", homeDir, "provider", "login", "acp-term"})
		err := root.ExecuteContext(ctx)
		return stdout.String(), err
	}

	outDecline, err := runLoginWithInput("n\n")
	if err == nil {
		t.Fatalf("expected declined terminal-auth confirmation to fail, stdout:\n%s", outDecline)
	}
	if !strings.Contains(outDecline, authCmd) || !strings.Contains(outDecline, "login-now") {
		t.Fatalf("expected confirmation prompt to show exact command and args, got:\n%s", outDecline)
	}
	if _, statErr := os.Stat(markerPath); !os.IsNotExist(statErr) {
		t.Fatalf("terminal-auth command must not execute when declined")
	}

	outConfirm, err := runLoginWithInput("y\n")
	if err != nil {
		t.Fatalf("expected confirmed terminal-auth to succeed, err=%v\nstdout:\n%s", err, outConfirm)
	}
	logged, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatalf("read term-auth.log: %v", err)
	}
	if strings.TrimSpace(string(logged)) != "login-now|" {
		t.Fatalf("expected terminal-auth invoked with arg and without OTHER_SECRET, got %q", string(logged))
	}
}

func TestCLIProviderAddHelpValidationAndPiLoginLogout(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()

	helpOut := mustRunCLI(t, homeDir, nil, "provider", "add", "--help")
	for _, want := range []string{"claude", "codex", "pi", "acp"} {
		if !strings.Contains(strings.ToLower(helpOut), want) {
			t.Fatalf("expected provider add --help to mention %q, got:\n%s", want, helpOut)
		}
	}

	_, _, err := runCLI(t, homeDir, nil, "provider", "add", "bad-prov", "--driver", "unknown")
	if err == nil {
		t.Fatalf("expected error for invalid --driver")
	}
	for _, want := range []string{"claude", "codex", "pi", "acp"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("expected invalid --driver error to list %q, got %q", want, err.Error())
		}
	}

	if runtime.GOOS == "windows" {
		return
	}

	markerPath := filepath.Join(homeDir, "pi-login.log")
	fakePi := filepath.Join(homeDir, "fake-pi")
	script := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'pi 1.0.0'; exit 0; fi\necho \"args=$*|safe=$PI_SAFE_VAR|secret=$PI_API_KEY\" >> " + markerPath + "\nexit 0\n"
	if err := os.WriteFile(fakePi, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake-pi: %v", err)
	}

	mustRunCLI(t, homeDir, nil,
		"provider", "add", "pi-work",
		"--driver", "pi",
		"--command", fakePi,
		"--env", "PI_SAFE_VAR=ok",
		"--secret-env", "PI_API_KEY=pi-secret-must-not-leak",
	)

	loginOut, _, err := runCLI(t, homeDir, nil, "provider", "login", "pi-work")
	if err != nil {
		t.Fatalf("provider login pi-work: %v", err)
	}
	if !strings.Contains(loginOut, "Opening Pi interactively") {
		t.Fatalf("expected Pi login guidance in output, got:\n%s", loginOut)
	}
	loggedBytes, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatalf("read pi-login.log: %v", err)
	}
	if strings.TrimSpace(string(loggedBytes)) != "args=|safe=ok|secret=" {
		t.Fatalf("expected fake-pi invoked with no args, PI_SAFE_VAR=ok, and without PI_API_KEY, got %q", string(loggedBytes))
	}

	logoutOut, _, err := runCLI(t, homeDir, nil, "provider", "logout", "pi-work")
	if err != nil {
		t.Fatalf("provider logout pi-work: %v", err)
	}
	if !strings.Contains(logoutOut, "secret_env") {
		t.Fatalf("expected actionable Pi sign-out guidance, got:\n%s", logoutOut)
	}
}
