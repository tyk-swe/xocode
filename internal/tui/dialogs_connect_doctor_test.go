package tui

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/acpregistry"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/proc"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/service"
)

func TestConnectDialogStatesAndInstallFlow(t *testing.T) {
	t.Parallel()

	fb := newFakeBackend()
	for i := range fb.providers {
		fb.providers[i].Available = false
		fb.providers[i].Error = "CLI not found in PATH"
	}
	fb.registryErr = errors.New("network unreachable")

	m := NewModel(fb, WithWorkspaceGit(fb))
	defer m.Close()
	next, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 36})
	m = runCmd(t, next.(Model), m.Init())

	assertScreen(t, m, []string{"unavailable", "/connect", "/doctor"}, nil)

	m = sendKey(t, m, press('p', tea.ModCtrl))
	assertScreen(t, m, []string{"Suggested", "Connect provider"}, nil)
	m = sendKey(t, m, press(tea.KeyEscape))

	m, openCmd := m.openConnect()
	assertScreen(t, m, []string{"Connect provider", "Loading ACP registry"}, nil)

	m = runCmd(t, m, openCmd)
	assertScreen(t, m, []string{"Failed to load ACP registry", "network unreachable", "ctrl+r to retry"}, nil)

	fb.mu.Lock()
	fb.registryErr = nil
	fb.registryAgents = []ACPRegistryAgent{
		{ID: "unsupported-acp", Name: "Unsupported Agent", Version: "0.1.0", Description: "Other OS only", InstallsAs: ""},
		{ID: "demo-acp", Name: "Demo Agent", Version: "1.2.0", Description: "Fast coding agent", InstallsAs: acpregistry.KindBinary},
		{ID: "npx-acp", Name: "NPX Agent", Version: "2.0.0", Description: "Node agent", InstallsAs: acpregistry.KindNPX, Configured: true},
	}
	fb.mu.Unlock()

	m = sendKey(t, m, press('r', tea.ModCtrl))
	assertScreen(t, m, []string{"Demo Agent", "1.2.0", "binary", "NPX Agent", "npx · configured", "Unsupported Agent", "unsupported"}, nil)

	fb.mu.Lock()
	fb.installAgentFn = func(agentID string) (provider.ProbeResult, error) {
		return provider.ProbeResult{}, errors.New("checksum mismatch")
	}
	fb.mu.Unlock()

	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Connect provider", "Install failed: checksum mismatch"}, nil)

	fb.mu.Lock()
	beforeList := fb.listProvidersCalls
	beforeDiscover := fb.discoverModelCalls
	fb.installAgentFn = func(agentID string) (provider.ProbeResult, error) {
		probe := provider.ProbeResult{
			InstanceID:  domain.ProviderInstanceID(agentID),
			Driver:      domain.DriverACP,
			DisplayName: "Demo Agent",
			Installed:   true,
			Available:   true,
		}
		fb.mu.Lock()
		fb.providers = append(fb.providers, probe)
		fb.mu.Unlock()
		return probe, nil
	}
	fb.mu.Unlock()

	m = sendKey(t, m, press(tea.KeyEnter))
	if len(m.dialogs) != 0 {
		t.Fatalf("expected connect dialog to close after install, still have %d dialogs", len(m.dialogs))
	}
	if m.draft.ProviderID != "demo-acp" {
		t.Fatalf("expected draft provider switched to demo-acp, got %q", m.draft.ProviderID)
	}
	assertScreen(t, m, []string{"Connected Demo Agent"}, []string{"unavailable · /connect"})

	fb.mu.Lock()
	listCalls := fb.listProvidersCalls
	discoverCalls := fb.discoverModelCalls
	fb.mu.Unlock()
	if listCalls <= beforeList {
		t.Fatalf("expected ListProviders refresh after install (before=%d, after=%d)", beforeList, listCalls)
	}
	if discoverCalls <= beforeDiscover {
		t.Fatalf("expected DiscoverProviderModels after install (before=%d, after=%d)", beforeDiscover, discoverCalls)
	}
}

func TestConnectSlashAliasesOpenConnectDialog(t *testing.T) {
	t.Parallel()

	t.Run("/connect", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		fb.registryAgents = []ACPRegistryAgent{
			{ID: "demo-acp", Name: "Demo Agent", Version: "1.0.0", InstallsAs: acpregistry.KindUVX},
		}
		m := bootModel(t, fb, 120, 36)
		defer m.Close()

		m = typeText(t, m, "/connect")
		m = sendKey(t, m, press(tea.KeyEnter))
		assertScreen(t, m, []string{"Connect provider", "Demo Agent", "uvx"}, nil)
	})

	for _, cmd := range []string{"/login", "/auth"} {
		t.Run(cmd, func(t *testing.T) {
			t.Parallel()
			fb := newFakeBackend()
			m := bootModel(t, fb, 120, 36)
			defer m.Close()

			m = typeText(t, m, cmd)
			m = sendKey(t, m, press(tea.KeyEnter))
			assertScreen(t, m, []string{"Sign in to provider", "Claude Code", "Codex"}, nil)
		})
	}
}

func TestLogoutNeedsConfirmationForTheChosenProvider(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	var signedOut []domain.ProviderInstanceID
	fb.logoutFn = func(id domain.ProviderInstanceID) (provider.LogoutResult, error) {
		signedOut = append(signedOut, id)
		return provider.LogoutResult{LoggedOut: true}, nil
	}
	m := bootModel(t, fb, 40, 16)
	defer m.Close()
	m = sendKey(t, typeText(t, m, "/login"), press(tea.KeyEnter))
	m = typeText(t, m, "acp-local")
	logout := press('l', tea.ModCtrl)
	m = sendKey(t, m, logout)
	assertScreen(t, m, []string{"Sign out", "acp-local", "Cancel"}, nil)
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(signedOut) != 0 {
		t.Fatalf("default action signed out of %v", signedOut)
	}
	m = sendKey(t, m, logout)
	m = sendKey(t, m, press(tea.KeyDown))
	sendKey(t, m, press(tea.KeyEnter))
	if !slices.Equal(signedOut, []domain.ProviderInstanceID{"acp-local"}) {
		t.Fatalf("expected only the confirmed account to sign out, got %v", signedOut)
	}
}

func TestLoginDialogCLIFlowACPMultiMethodPickerAndPostInstallSignIn(t *testing.T) {
	t.Parallel()

	t.Run("a successful CLI login makes the first draft usable", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		for i := range fb.providers {
			fb.providers[i].Available = false
		}
		fb.prepareLoginFn = func(id domain.ProviderInstanceID) (provider.LoginPlan, error) {
			return provider.LoginPlan{InstanceID: id, Mode: "cli", Command: "codex", Args: []string{"login"}}, nil
		}
		m := bootWithOptions(t, fb, 100, 30)
		defer m.Close()
		m.execProcess = func(_ *exec.Cmd, cb tea.ExecCallback) tea.Cmd {
			fb.providers[1].Available = true
			return func() tea.Msg { return cb(nil) }
		}
		m = sendKey(t, typeText(t, m, "/login codex"), press(tea.KeyEnter))
		sendKey(t, typeText(t, m, "Review the build"), press(tea.KeyEnter))
		if len(fb.createdInputs) != 1 || fb.createdInputs[0].ModelSelection.InstanceID != "codex" {
			t.Fatalf("expected first prompt to use the newly available provider, got %+v", fb.createdInputs)
		}
	})

	t.Run("cli login runs via execProcess with isolated env", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		fb.prepareLoginFn = func(id domain.ProviderInstanceID) (provider.LoginPlan, error) {
			return provider.LoginPlan{
				InstanceID: id,
				Mode:       "cli",
				Command:    "claude",
				Args:       []string{"auth", "login"},
				Env:        []string{"CLAUDE_CONFIG_DIR=/tmp/claude-work"},
			}, nil
		}
		var capturedCmd string
		var capturedEnv []string
		m := bootModel(t, fb, 120, 36)
		defer m.Close()
		m.execProcess = func(c *exec.Cmd, cb tea.ExecCallback) tea.Cmd {
			capturedCmd = strings.Join(c.Args, " ")
			capturedEnv = c.Env
			return func() tea.Msg { return cb(nil) }
		}

		m = typeText(t, m, "/login claude")
		m = sendKey(t, m, press(tea.KeyEnter))

		if capturedCmd != "claude auth login" {
			t.Fatalf("expected exec command 'claude auth login', got %q", capturedCmd)
		}
		foundEnv := false
		for _, entry := range capturedEnv {
			if entry == "CLAUDE_CONFIG_DIR=/tmp/claude-work" {
				foundEnv = true
				break
			}
		}
		if !foundEnv {
			t.Fatalf("expected isolated CLAUDE_CONFIG_DIR in exec env")
		}
		assertScreen(t, m, []string{"Finished sign-in for claude"}, nil)
	})

	t.Run("acp multi-method picker authenticates chosen method", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		fb.prepareLoginFn = func(id domain.ProviderInstanceID) (provider.LoginPlan, error) {
			return provider.LoginPlan{
				InstanceID: id,
				Mode:       "acp",
				AuthMethods: []provider.AuthMethodInfo{
					{ID: "oauth-browser", Name: "Browser OAuth", Type: "oauth", Description: "Sign in with browser"},
					{ID: "api-key", Name: "API Key", Type: "env_var", Description: "Use API token"},
				},
			}, nil
		}
		var authedMethod string
		var savedMethod bool
		fb.authenticateFn = func(id domain.ProviderInstanceID, methodID string, saveMethod bool) (provider.AuthResult, provider.ProbeResult, error) {
			authedMethod = methodID
			savedMethod = saveMethod
			return provider.AuthResult{MethodID: methodID}, provider.ProbeResult{
				InstanceID:  id,
				Driver:      domain.DriverACP,
				DisplayName: "ACP Local",
				Installed:   true,
				Available:   true,
			}, nil
		}
		m := bootModel(t, fb, 120, 36)
		defer m.Close()

		m = typeText(t, m, "/login acp-local")
		m = sendKey(t, m, press(tea.KeyEnter))
		assertScreen(t, m, []string{"Sign in to acp-local", "Browser OAuth", "API Key"}, nil)

		m = sendKey(t, m, press(tea.KeyEnter))
		if authedMethod != "oauth-browser" || !savedMethod {
			t.Fatalf("expected oauth-browser with saveMethod=true, got method=%q save=%v", authedMethod, savedMethod)
		}
		assertScreen(t, m, []string{"Signed in to ACP Local"}, nil)
	})

	t.Run("post-install ACP auth triggers sign-in automatically", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		fb.registryAgents = []ACPRegistryAgent{
			{ID: "copilot-acp", Name: "Copilot ACP", Version: "1.0.0", InstallsAs: acpregistry.KindBinary},
		}
		fb.installAgentFn = func(agentID string) (provider.ProbeResult, error) {
			return provider.ProbeResult{
				InstanceID:   domain.ProviderInstanceID(agentID),
				Driver:       domain.DriverACP,
				DisplayName:  "Copilot ACP",
				Installed:    true,
				Available:    false,
				AuthRequired: true,
				AuthMethods: []provider.AuthMethodInfo{
					{ID: "github-oauth", Name: "GitHub OAuth", Type: "oauth"},
					{ID: "github-token", Name: "GitHub Token", Type: "env_var"},
				},
			}, nil
		}
		fb.prepareLoginFn = func(id domain.ProviderInstanceID) (provider.LoginPlan, error) {
			return provider.LoginPlan{
				InstanceID: id,
				Mode:       "acp",
				AuthMethods: []provider.AuthMethodInfo{
					{ID: "github-oauth", Name: "GitHub OAuth", Type: "oauth"},
					{ID: "github-token", Name: "GitHub Token", Type: "env_var"},
				},
			}, nil
		}
		m := bootModel(t, fb, 120, 36)
		defer m.Close()

		m, openCmd := m.openConnect()
		m = runCmd(t, m, openCmd)
		m = sendKey(t, m, press(tea.KeyEnter))
		assertScreen(t, m, []string{"Sign in to copilot-acp", "GitHub OAuth", "GitHub Token"}, nil)
	})

	t.Run("acp terminal-auth requires explicit confirmation before executing command", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		fb.prepareLoginFn = func(id domain.ProviderInstanceID) (provider.LoginPlan, error) {
			return provider.LoginPlan{
				InstanceID: id,
				Mode:       "acp",
				AuthMethods: []provider.AuthMethodInfo{
					{
						ID:      "term-login",
						Name:    "Terminal Sign In",
						Type:    "terminal",
						Command: "gh",
						Args:    []string{"auth", "login", "--web"},
					},
				},
			}, nil
		}
		var executedCmd string
		m := bootModel(t, fb, 120, 36)
		defer m.Close()
		m.execProcess = func(c *exec.Cmd, cb tea.ExecCallback) tea.Cmd {
			executedCmd = strings.Join(c.Args, " ")
			return func() tea.Msg { return cb(nil) }
		}

		m = typeText(t, m, "/login acp-local")
		m = sendKey(t, m, press(tea.KeyEnter))

		if executedCmd != "" {
			t.Fatalf("terminal-auth command must not execute before confirmation, ran %q", executedCmd)
		}
		assertScreen(t, m, []string{"Run acp-local sign-in command?", "gh auth login --web", "Run command", "Cancel"}, nil)

		m = sendKey(t, m, press(tea.KeyEscape))
		if executedCmd != "" {
			t.Fatalf("cancelling confirmation must not execute command, ran %q", executedCmd)
		}

		m = typeText(t, m, "/login acp-local")
		m = sendKey(t, m, press(tea.KeyEnter))
		assertScreen(t, m, []string{"Run acp-local sign-in command?", "Run command", "Cancel"}, nil)

		m = sendKey(t, m, press(tea.KeyDown))
		m = sendKey(t, m, press(tea.KeyEnter))
		if executedCmd != "" {
			t.Fatalf("choosing Cancel must not execute command, ran %q", executedCmd)
		}
		if len(m.dialogs) != 0 {
			t.Fatalf("expected Cancel to close confirmation dialog, got %d open dialogs", len(m.dialogs))
		}

		m = typeText(t, m, "/login acp-local")
		m = sendKey(t, m, press(tea.KeyEnter))
		assertScreen(t, m, []string{"Run acp-local sign-in command?", "gh auth login --web"}, nil)

		m = sendKey(t, m, press(tea.KeyEnter))
		if executedCmd != "gh auth login --web" {
			t.Fatalf("expected confirmed terminal-auth command 'gh auth login --web', got %q", executedCmd)
		}
		assertScreen(t, m, []string{"Finished sign-in for acp-local"}, nil)
	})

	t.Run("pi login shows guidance before launching interactive cli and refreshes models on exit", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		fb.providers = append(fb.providers, provider.ProbeResult{
			InstanceID:  "pi",
			Driver:      domain.DriverPi,
			DisplayName: "Pi",
			Installed:   true,
			Available:   false,
		})
		fb.prepareLoginFn = func(id domain.ProviderInstanceID) (provider.LoginPlan, error) {
			return provider.LoginPlan{
				InstanceID:  id,
				Driver:      domain.DriverPi,
				DisplayName: "Pi",
				Mode:        "cli",
				Command:     "pi",
				Env:         []string{"PI_SAFE_VAR=1"},
				Guidance:    "Opening Pi interactively. Complete sign-in inside Pi, then exit to return to xocode.",
			}, nil
		}
		var capturedCmd string
		var capturedEnv []string
		m := bootModel(t, fb, 120, 36)
		defer m.Close()
		m.execProcess = func(c *exec.Cmd, cb tea.ExecCallback) tea.Cmd {
			capturedCmd = strings.Join(c.Args, " ")
			capturedEnv = c.Env
			fb.providers[len(fb.providers)-1].Available = true
			return func() tea.Msg { return cb(nil) }
		}

		m = typeText(t, m, "/login pi")
		m = sendKey(t, m, press(tea.KeyEnter))
		if capturedCmd != "" {
			t.Fatalf("expected guidance dialog before launching pi, already ran %q", capturedCmd)
		}
		assertScreen(t, m, []string{"Sign in to Pi", "Opening Pi interactively", "Continue", "Cancel"}, nil)

		m = sendKey(t, m, press(tea.KeyEnter))
		if capturedCmd != "pi" {
			t.Fatalf("expected exec command 'pi', got %q", capturedCmd)
		}
		foundEnv := false
		for _, entry := range capturedEnv {
			if entry == "PI_SAFE_VAR=1" {
				foundEnv = true
				break
			}
		}
		if !foundEnv {
			t.Fatalf("expected sanitized PI_SAFE_VAR in exec env")
		}
		assertScreen(t, m, []string{"Finished sign-in for pi"}, nil)
	})

	t.Run("pi logout shows actionable guidance instead of an error", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		fb.providers = []provider.ProbeResult{
			{
				InstanceID:  "pi",
				Driver:      domain.DriverPi,
				DisplayName: "Pi",
				Installed:   true,
				Available:   true,
			},
		}
		fb.logoutFn = func(id domain.ProviderInstanceID) (provider.LogoutResult, error) {
			return provider.LogoutResult{
				LoggedOut: false,
				Guidance:  `Pi manages credentials inside its own CLI or via configured secret_env values. Run "pi" to sign out or switch accounts, or update secret_env in config.toml.`,
				Probe: provider.ProbeResult{
					InstanceID:  id,
					Driver:      domain.DriverPi,
					DisplayName: "Pi",
					Installed:   true,
					Available:   true,
				},
			}, nil
		}
		m := bootModel(t, fb, 120, 36)
		defer m.Close()

		m = typeText(t, m, "/login")
		m = sendKey(t, m, press(tea.KeyEnter))
		assertScreen(t, m, []string{"Sign in to provider", "Pi"}, nil)

		m = sendKey(t, m, press('l', tea.ModCtrl))
		assertScreen(t, m, []string{"Sign out", "pi", "Cancel"}, nil)
		m = sendKey(t, m, press(tea.KeyDown))
		m = sendKey(t, m, press(tea.KeyEnter))
		assertScreen(t, m, []string{"secret_env"}, []string{"Sign out failed"})
	})

	t.Run("device verification modal stays open with browser, copy, and status refresh actions", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		verifyURI := "https://auth.example.test/device/verify?client_id=xocode-acp-client-0123456789&scope=openid+profile+offline_access"
		userCode := "WDJB-MJHT"
		fb.providers = []provider.ProbeResult{
			{
				InstanceID:   "acp-device",
				Driver:       domain.DriverACP,
				DisplayName:  "ACP Device",
				Installed:    true,
				Available:    false,
				AuthRequired: true,
			},
		}
		fb.prepareLoginFn = func(id domain.ProviderInstanceID) (provider.LoginPlan, error) {
			return provider.LoginPlan{
				InstanceID: id,
				Mode:       "acp",
				AuthMethods: []provider.AuthMethodInfo{
					{ID: "device-code", Name: "Device Code", Type: "device"},
				},
			}, nil
		}
		fb.authenticateFn = func(id domain.ProviderInstanceID, methodID string, saveMethod bool) (provider.AuthResult, provider.ProbeResult, error) {
			auth := provider.AuthResult{
				MethodID:        methodID,
				VerificationURI: verifyURI,
				UserCode:        userCode,
				Message:         "Enter the code in your browser to finish signing in.",
			}
			probe := provider.ProbeResult{
				InstanceID:   id,
				Driver:       domain.DriverACP,
				DisplayName:  "ACP Device",
				Installed:    true,
				Available:    false,
				AuthRequired: true,
			}
			return auth, probe, nil
		}

		var openedURLs []string
		var copied []string
		m := bootWithOptions(t, fb, 120, 36,
			WithInitialThread("thr_1"),
			WithBrowserOpener(func(rawURL string) error {
				openedURLs = append(openedURLs, rawURL)
				return nil
			}),
			WithClipboardWriter(func(_ context.Context, text string) error {
				copied = append(copied, text)
				return nil
			}),
		)
		defer m.Close()

		m = typeText(t, m, "/login acp-device")
		m = sendKey(t, m, press(tea.KeyEnter))
		assertScreen(t, m, []string{
			"Complete sign-in: ACP Device",
			"https://auth.example.test/device/verify",
			userCode,
			"Open in browser",
			"Copy sign-in URL",
			"Copy user code",
			"Check sign-in status",
		}, []string{"Signed in to ACP Device"})

		next, _ := m.Update(tea.WindowSizeMsg{Width: 64, Height: 30})
		m = next.(Model)
		assertScreen(t, m, []string{"Complete sign-in: ACP Device", userCode, "Open in browser"}, nil)
		next, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 36})
		m = next.(Model)

		next, _ = m.Update(toastDismissMsg{id: m.toastID})
		m = next.(Model)
		assertScreen(t, m, []string{"Complete sign-in: ACP Device", userCode}, nil)

		m = sendKey(t, m, press(tea.KeyEnter))
		if len(openedURLs) != 1 || openedURLs[0] != verifyURI {
			t.Fatalf("expected browser opener called with %q, got %+v", verifyURI, openedURLs)
		}
		assertScreen(t, m, []string{"Complete sign-in: ACP Device"}, nil)

		m = sendKey(t, m, press(tea.KeyDown))
		m = sendKey(t, m, press(tea.KeyEnter))
		if len(copied) != 1 || copied[0] != verifyURI {
			t.Fatalf("expected sign-in URL copied, got %+v", copied)
		}

		m = sendKey(t, m, press(tea.KeyDown))
		m = sendKey(t, m, press(tea.KeyEnter))
		if len(copied) != 2 || copied[1] != userCode {
			t.Fatalf("expected user code copied, got %+v", copied)
		}

		m = sendKey(t, m, press(tea.KeyDown))
		m = sendKey(t, m, press(tea.KeyEnter))
		assertScreen(t, m, []string{"Complete sign-in: ACP Device"}, []string{"Signed in to ACP Device"})

		fb.mu.Lock()
		fb.providers[0].Available = true
		fb.providers[0].AuthRequired = false
		fb.mu.Unlock()
		m = sendKey(t, m, press(tea.KeyEnter))
		assertScreen(t, m, []string{"Signed in to ACP Device"}, []string{"Complete sign-in: ACP Device"})
	})

	t.Run("unavailable auth result without verification details does not show signed-in toast", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		fb.prepareLoginFn = func(id domain.ProviderInstanceID) (provider.LoginPlan, error) {
			return provider.LoginPlan{
				InstanceID: id,
				Mode:       "acp",
				AuthMethods: []provider.AuthMethodInfo{
					{ID: "oauth", Name: "OAuth", Type: "oauth"},
				},
			}, nil
		}
		fb.authenticateFn = func(id domain.ProviderInstanceID, methodID string, saveMethod bool) (provider.AuthResult, provider.ProbeResult, error) {
			return provider.AuthResult{MethodID: methodID}, provider.ProbeResult{
				InstanceID:   id,
				Driver:       domain.DriverACP,
				DisplayName:  "ACP Pending",
				Installed:    true,
				Available:    false,
				AuthRequired: true,
				Error:        "credentials still missing",
			}, nil
		}
		m := bootModel(t, fb, 120, 36)
		defer m.Close()

		m = typeText(t, m, "/login acp-pending")
		m = sendKey(t, m, press(tea.KeyEnter))
		assertScreen(t, m, []string{"Updated ACP Pending", "credentials still missing"}, []string{"Signed in to ACP Pending"})
	})

	t.Run("acp env_var method shows env var, masks secret input, and stores secret without leaking", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		fb.prepareLoginFn = func(id domain.ProviderInstanceID) (provider.LoginPlan, error) {
			return provider.LoginPlan{
				InstanceID: id,
				Mode:       "acp",
				AuthMethods: []provider.AuthMethodInfo{
					{ID: "oauth-browser", Name: "Browser OAuth", Type: "oauth", Description: "Sign in with browser"},
					{ID: "api-key", Name: "API Key", Type: "env_var", EnvVar: "MY_ACP_API_KEY", Description: "Use API token"},
				},
			}, nil
		}
		var savedEnvVar, savedValue, savedMethodID string
		var savedMethodFlag bool
		fb.setProviderSecretEnvFn = func(id domain.ProviderInstanceID, envVar, value, methodID string, saveMethod bool) (provider.ProbeResult, error) {
			savedEnvVar = envVar
			savedValue = value
			savedMethodID = methodID
			savedMethodFlag = saveMethod
			return provider.ProbeResult{
				InstanceID:  id,
				Driver:      domain.DriverACP,
				DisplayName: "ACP Env",
				Installed:   true,
				Available:   true,
			}, nil
		}

		m := bootModel(t, fb, 120, 36)
		defer m.Close()

		m = typeText(t, m, "/login acp-env")
		m = sendKey(t, m, press(tea.KeyEnter))
		assertScreen(t, m, []string{"Sign in to acp-env", "API Key", "MY_ACP_API_KEY"}, nil)

		m = sendKey(t, m, press(tea.KeyDown))
		m = sendKey(t, m, press(tea.KeyEnter))
		assertScreen(t, m, []string{"Set MY_ACP_API_KEY for acp-env"}, nil)

		rawSecret := "sk-live-do-not-render-or-log-4242"
		m = typeText(t, m, rawSecret)
		assertScreen(t, m, []string{"Set MY_ACP_API_KEY for acp-env"}, []string{rawSecret, "do-not-render"})

		m = sendKey(t, m, press(tea.KeyEnter))
		if savedEnvVar != "MY_ACP_API_KEY" || savedValue != rawSecret || savedMethodID != "api-key" || !savedMethodFlag {
			t.Fatalf("unexpected SetProviderSecretEnv args: envVar=%q value=%q methodID=%q save=%v", savedEnvVar, savedValue, savedMethodID, savedMethodFlag)
		}
		assertScreen(t, m, []string{"Saved MY_ACP_API_KEY and signed in to ACP Env"}, []string{rawSecret})
		for _, entry := range m.errorLog {
			if strings.Contains(entry.message, rawSecret) {
				t.Fatalf("errorLog must never contain raw secret: %q", entry.message)
			}
		}
	})
}

func TestDoctorDialogRenderingRefreshFixAndConnect(t *testing.T) {
	t.Parallel()

	fb := newFakeBackend()
	fb.doctorReport = DoctorReport{
		ConfigPath:     "/home/user/.xocode/config.toml",
		DBPath:         "/home/user/.xocode/xocode.db",
		DBSizeBytes:    65536,
		IntegrityCheck: "ok",
		Healthy:        true,
		Git: DoctorGitStatus{
			Available: true,
			Version:   "2.45.0",
			Path:      "/usr/bin/git",
		},
		Providers: []DoctorProviderSummary{
			{
				InstanceID:     "claude",
				Driver:         domain.DriverClaude,
				DisplayName:    "Claude",
				Enabled:        true,
				Installed:      false,
				Available:      false,
				ExecutablePath: "/usr/local/bin/claude",
				Error:          "authentication expired",
			},
		},
		ProjectCount:        2,
		ThreadCount:         5,
		ArchivedThreadCount: 1,
		OrphanCheckpointRefs: []OrphanCheckpointRef{
			{Ref: "refs/xocode/checkpoints/thr_old/1", RepoRoot: "/repo"},
		},
	}
	fb.registryAgents = []ACPRegistryAgent{
		{ID: "demo-acp", Name: "Demo Agent", Version: "1.0.0", InstallsAs: acpregistry.KindBinary},
	}

	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	m = typeText(t, m, "/doctor")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{
		"Doctor",
		"Healthy",
		"2.45.0",
		"ok",
		"Claude",
		"authentication expired",
		"Unused checkpoints",
		"Background queue",
		"refresh r",
		"fix f",
		"connect c",
	}, []string{"Orphan refs", "VACUUM", "Pruned outbox", "Pruned refs", "outbox=", "toolItems="})

	m = sendKey(t, m, press('r'))
	m = sendKey(t, m, press('f'))
	assertScreen(t, m, []string{"Maintenance", "Database compacted", "Cleaned queue items", "Cleaned checkpoints", "Maintenance fixes applied"}, []string{"VACUUM", "Pruned outbox", "Pruned refs"})

	fb.mu.Lock()
	calls := append([]bool(nil), fb.doctorCalls...)
	fb.mu.Unlock()
	if len(calls) != 3 || calls[0] || calls[1] || !calls[2] {
		t.Fatalf("expected doctor calls [false, false, true], got %v", calls)
	}

	m = sendKey(t, m, press('c'))
	assertScreen(t, m, []string{"Connect provider", "Demo Agent"}, nil)
}

func TestDoctorDialogHostHealthProcessesAndGuardedSignal(t *testing.T) {
	t.Parallel()

	fb := newFakeBackend()
	fb.doctorReport = DoctorReport{
		ConfigPath:     "/home/user/.xocode/config.toml",
		DBPath:         "/home/user/.xocode/xocode.db",
		DBSizeBytes:    32768,
		IntegrityCheck: "ok",
		Healthy:        true,
		Git:            DoctorGitStatus{Available: true, Version: "2.45.0", Path: "/usr/bin/git"},
		Host: DoctorHostHealth{
			CPUCores:             8,
			CPULoad1m:            18.5,
			MemoryTotalBytes:     16 << 30,
			MemoryAvailableBytes: 1 << 30,
			MemoryUsedPercent:    93.8,
			DiskTotalBytes:       100 << 30,
			DiskAvailableBytes:   20 << 30,
			DiskUsedPercent:      80.0,
			Warnings: []DoctorResourceWarning{
				{Resource: "memory", Severity: "warning", Message: "Host memory pressure high: 93.8% used"},
			},
		},
		Processes: service.ProcessDiagnostics{
			RootPID:   1000,
			Supported: true,
			Processes: []service.ProcessInfo{
				{
					PID:         2042,
					ParentPID:   1000,
					StartTimeMs: 1700000123456,
					Command:     "claude --acp --stdio",
					CPUPercent:  74.5,
					RSSBytes:    512 << 20,
					ElapsedMs:   95_000,
					Depth:       1,
					Category:    proc.CategoryProviderRoot,
				},
				{
					PID:         2099,
					ParentPID:   1000,
					StartTimeMs: 1700000129999,
					Command:     "bash -c npm test",
					CPUPercent:  12.0,
					RSSBytes:    64 << 20,
					ElapsedMs:   15_000,
					Depth:       1,
					Category:    proc.CategoryTerminalRoot,
				},
			},
		},
	}
	fb.signalProcessFn = func(in service.SignalProcessInput) (service.SignalProcessResult, error) {
		return service.SignalProcessResult{
			PID:      in.PID,
			Signal:   in.Signal,
			Signaled: true,
			Snapshot: service.ProcessDiagnostics{
				RootPID:   1000,
				Supported: true,
				Processes: []service.ProcessInfo{
					{
						PID:         2099,
						ParentPID:   1000,
						StartTimeMs: 1700000129999,
						Command:     "bash -c npm test",
						CPUPercent:  12.0,
						RSSBytes:    64 << 20,
						ElapsedMs:   16_000,
						Depth:       1,
						Category:    proc.CategoryTerminalRoot,
					},
				},
			},
		}, nil
	}

	m := bootModel(t, fb, 130, 42)
	defer m.Close()

	m = typeText(t, m, "/doctor")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{
		"Doctor",
		"Host",
		"8 cores",
		"Host memory pressure high",
		"Child Processes",
		"pid 2042",
		"provider-root",
		"depth 1",
		"claude",
		"signal s",
	}, []string{"d=1"})

	m = sendKey(t, m, press('s'))
	assertScreen(t, m, []string{"Signal child process", "pid 2042", "claude --acp --stdio"}, nil)

	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{
		"Signal process 2042?",
		"Start: 2023-11-14T22:15:23Z",
		"Cancel",
		"Send SIGTERM",
		"Send SIGKILL",
	}, []string{"1700000123456"})

	fb.mu.Lock()
	callsBeforeConfirm := len(fb.signalProcessCalls)
	fb.mu.Unlock()
	if callsBeforeConfirm != 0 {
		t.Fatalf("expected 0 signal calls before confirmation, got %d", callsBeforeConfirm)
	}

	m = sendKey(t, m, press(tea.KeyEnter))
	fb.mu.Lock()
	callsAfterCancel := len(fb.signalProcessCalls)
	fb.mu.Unlock()
	if callsAfterCancel != 0 {
		t.Fatalf("expected 0 signal calls after immediate Enter (Cancel), got %d", callsAfterCancel)
	}

	m = sendKey(t, m, press('s'))
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Signal process 2042?", "Cancel", "Send SIGTERM"}, nil)
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))

	fb.mu.Lock()
	gotCalls := append([]service.SignalProcessInput(nil), fb.signalProcessCalls...)
	fb.mu.Unlock()
	if len(gotCalls) != 1 {
		t.Fatalf("expected 1 signal call after confirmation, got %d", len(gotCalls))
	}
	if gotCalls[0].PID != 2042 || gotCalls[0].StartTimeMs != 1700000123456 || gotCalls[0].Signal != proc.SignalTerm {
		t.Fatalf("unexpected signal call: %+v", gotCalls[0])
	}
	assertScreen(t, m, []string{"Sent SIGTERM to pid 2042", "1 (root pid 1000", "pid 2099"}, []string{"provider-root"})
}

func TestDoctorDialogTriageActionAndSlashCommand(t *testing.T) {
	t.Parallel()

	const expectedPrompt = "Help me triage a xocode issue using /tmp/xocode-triage-123"

	t.Run("pressing t in doctor dialog opens prefilled scratch triage thread", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		fb.doctorReport = DoctorReport{
			IntegrityCheck: "ok",
			Healthy:        false,
		}
		fb.triageBundle = TriageBundle{
			Dir:    "/tmp/xocode-triage-123",
			Prompt: expectedPrompt,
		}

		m := bootModel(t, fb, 120, 36)
		defer m.Close()

		m = typeText(t, m, "/doctor")
		m = sendKey(t, m, press(tea.KeyEnter))
		assertScreen(t, m, []string{"Doctor", "triage t"}, nil)

		m = sendKey(t, m, press('t'))
		if len(m.dialogs) != 0 {
			t.Fatalf("expected doctor dialog to close after pressing t, still have %d dialogs", len(m.dialogs))
		}
		if !m.draftMode || !m.draft.Scratch {
			t.Fatalf("expected scratch draft mode after triage, got draftMode=%v scratch=%v", m.draftMode, m.draft.Scratch)
		}
		if got := m.composer.Value(); got != expectedPrompt {
			t.Fatalf("expected composer prefilled with triage prompt %q, got %q", expectedPrompt, got)
		}
		fb.mu.Lock()
		calls := fb.triageCalls
		fb.mu.Unlock()
		if calls != 1 {
			t.Fatalf("expected 1 PrepareTriage call, got %d", calls)
		}
	})

	t.Run("/triage slash command opens prefilled scratch triage thread", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		fb.triageBundle = TriageBundle{
			Dir:    "/tmp/xocode-triage-456",
			Prompt: expectedPrompt,
		}

		m := bootModel(t, fb, 120, 36)
		defer m.Close()

		m = typeText(t, m, "/triage")
		m = sendKey(t, m, press(tea.KeyEnter))

		if !m.draftMode || !m.draft.Scratch {
			t.Fatalf("expected scratch draft mode after /triage, got draftMode=%v scratch=%v", m.draftMode, m.draft.Scratch)
		}
		if got := m.composer.Value(); got != expectedPrompt {
			t.Fatalf("expected composer prefilled with triage prompt %q, got %q", expectedPrompt, got)
		}
		if !slices.Equal(m.draft.AdditionalDirs, []string{"/tmp/xocode-triage-456"}) {
			t.Fatalf("expected draft AdditionalDirs [/tmp/xocode-triage-456], got %v", m.draft.AdditionalDirs)
		}
		if !slices.Equal(m.activeAdditionalDirs(), []string{"/tmp/xocode-triage-456"}) {
			t.Fatalf("expected activeAdditionalDirs [/tmp/xocode-triage-456], got %v", m.activeAdditionalDirs())
		}

		m = sendKey(t, m, press(tea.KeyEnter))
		fb.mu.Lock()
		created := append([]CreateThreadInput(nil), fb.createdInputs...)
		fb.mu.Unlock()
		if len(created) != 1 {
			t.Fatalf("expected 1 CreateThread call, got %d", len(created))
		}
		if !created[0].Scratch || !slices.Equal(created[0].AdditionalDirs, []string{"/tmp/xocode-triage-456"}) {
			t.Fatalf("expected scratch CreateThread with triage AdditionalDirs, got %+v", created[0])
		}
	})

	t.Run("triage stashes active composer draft and notes it in toast", func(t *testing.T) {
		t.Parallel()
		fb := newFakeBackend()
		fb.triageBundle = TriageBundle{
			Dir:    "/tmp/xocode-triage-789",
			Prompt: expectedPrompt,
		}

		m := bootModel(t, fb, 120, 36)
		defer m.Close()

		const originalDraft = "in-progress work I do not want to lose"
		m = m.withComposer(m.composer.SetValue(originalDraft))
		m, _ = m.applyTriagePrepared(triagePreparedMsg{bundle: fb.triageBundle})

		if got := m.composer.Value(); got != expectedPrompt {
			t.Fatalf("expected triage prompt in composer, got %q", got)
		}
		if !strings.Contains(m.toastText, "stashed") {
			t.Fatalf("expected toast to note stashed draft, got %q", m.toastText)
		}

		m = m.withComposer(m.composer.Reset())
		restored, notice := m.composer.Stash()
		if restored.Value() != originalDraft {
			t.Fatalf("expected stashed draft %q to restore, got %q (notice=%q)", originalDraft, restored.Value(), notice)
		}
	})

	t.Run("falls back to offline triage bundle when backend is nil or PrepareTriage fails", func(t *testing.T) {
		t.Parallel()

		offlineBundle := TriageBundle{
			Dir:          "/tmp/xocode-triage-offline",
			ContextPath:  "/tmp/xocode-triage-offline/diagnostic-context.md",
			SummaryPath:  "/tmp/xocode-triage-offline/diagnostic-summary.json",
			PlaybookPath: "/tmp/xocode-triage-offline/TRIAGE_PLAYBOOK.md",
			PromptPath:   "/tmp/xocode-triage-offline/triage-prompt.txt",
			Offline:      true,
		}

		var offlineCalls int
		mNil := NewModel(nil, WithOfflineTriageBuilder(func(_ context.Context, _ string, _ error) (TriageBundle, error) {
			offlineCalls++
			return offlineBundle, nil
		}))
		defer mNil.Close()
		mNil.after = func(time.Duration, tea.Msg) tea.Cmd { return nil }
		mNil, _ = updateModel(t, mNil, tea.WindowSizeMsg{Width: 120, Height: 36})
		var cmd tea.Cmd
		mNil, cmd = mNil.startTriage()
		mNil = drainCmds(t, mNil, cmd)

		if offlineCalls != 1 {
			t.Fatalf("expected 1 offline triage builder call for nil backend, got %d", offlineCalls)
		}
		assertScreen(t, mNil, []string{"Offline triage bundle", "/tmp/xocode-triage-offline", "xocode triage"}, nil)
		if !strings.Contains(mNil.toastText, "/tmp/xocode-triage-offline") {
			t.Fatalf("expected offline bundle dir in toast, got %q", mNil.toastText)
		}

		fb := newFakeBackend()
		fb.triageErr = errors.New("connection refused")
		var fallbackErr error
		mErr := bootModel(t, fb, 120, 36)
		defer mErr.Close()
		mErr.offlineTriage = func(_ context.Context, _ string, startupErr error) (TriageBundle, error) {
			fallbackErr = startupErr
			return offlineBundle, nil
		}

		mErr = typeText(t, mErr, "/triage")
		mErr = sendKey(t, mErr, press(tea.KeyEnter))
		if fallbackErr == nil || !strings.Contains(fallbackErr.Error(), "connection refused") {
			t.Fatalf("expected backend error passed to offline builder, got %v", fallbackErr)
		}
		assertScreen(t, mErr, []string{"Offline triage bundle", "/tmp/xocode-triage-offline", "diagnostic-context.md"}, nil)
	})
}

func TestDoctorDialogUnhealthyFirstRunHostWarningsAndPostFixToast(t *testing.T) {
	t.Parallel()

	fb := newFakeBackend()
	fb.doctorReport = DoctorReport{
		ConfigPath:     "/home/user/.xocode/config.toml",
		DBPath:         "/home/user/.xocode/xocode.db",
		DBSizeBytes:    32768,
		IntegrityCheck: "ok",
		Healthy:        false,
		HealthIssues:   []string{"no enabled providers are available"},
		Git: DoctorGitStatus{
			Available: true,
			Version:   "2.45.0",
			Path:      "/usr/bin/git",
		},
		Providers: []DoctorProviderSummary{
			{
				InstanceID:  "claude",
				Driver:      domain.DriverClaude,
				DisplayName: "Claude",
				Enabled:     true,
				Installed:   false,
				Available:   false,
			},
			{
				InstanceID:  "codex",
				Driver:      domain.DriverCodex,
				DisplayName: "Codex",
				Enabled:     true,
				Installed:   false,
				Available:   false,
			},
		},
		OutboxCounts: map[string]int64{"failed": 2},
		Host: DoctorHostHealth{
			CPUCores: 8,
			Warnings: []DoctorResourceWarning{
				{Resource: "disk", Severity: "warning", Message: "Host disk pressure high: 95.0% used"},
			},
		},
		LastPrune: &DoctorPruneSummary{
			RanAt:            time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC),
			PrunedOutboxRows: 4,
			PrunedToolItems:  3,
			BytesSaved:       1024,
		},
		LastWorktreeCleanup: &DoctorWorktreeCleanupSummary{
			RanAt:          time.Date(2026, 4, 1, 12, 5, 0, 0, time.UTC),
			Evaluated:      3,
			Enqueued:       1,
			OrphansFound:   2,
			OrphansCleaned: 1,
			Orphans: []DoctorOrphanWorktree{
				{Path: "/tmp/wt/thr_clean", Cleaned: true},
				{Path: "/tmp/wt/thr_ignored", Cleaned: false, Reason: "contains gitignored files"},
			},
		},
		Fix: DoctorFixSummary{
			CleanedOrphanWorktrees: 1,
			SkippedOrphanWorktrees: 1,
		},
	}

	m := bootModel(t, fb, 120, 44)
	defer m.Close()

	m = typeText(t, m, "/doctor")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{
		"Issues detected",
		"no enabled providers are available",
		"press c or run /connect",
		"Host disk pressure high: 95.0% used",
		"attention needed",
		"4 queue items, 3 tool outputs",
		"bytes saved",
		"Worktree cleanup",
		"/tmp/wt/thr_ignored",
		"contains gitignored files",
	}, []string{"VACUUM", "Orphan refs", "Pruned outbox", "Pruned refs", "outbox=", "toolItems="})

	m = sendKey(t, m, press('f'))
	assertScreen(t, m, []string{
		"Maintenance finished, but health issues remain",
		"Database compacted",
	}, []string{"Maintenance fixes applied", "VACUUM"})

	m = sendKey(t, m, press(tea.KeyPgDown))
	assertScreen(t, m, []string{
		"Cleaned orphans",
		"Skipped orphans",
	}, nil)
}

func TestDoctorDialogRendersTailscaleServeSection(t *testing.T) {
	t.Parallel()

	fb := newFakeBackend()
	fb.doctorReport = DoctorReport{
		ConfigPath:     "/home/user/.xocode/config.toml",
		DBPath:         "/home/user/.xocode/xocode.db",
		DBSizeBytes:    16384,
		IntegrityCheck: "ok",
		Healthy:        false,
		HealthIssues: []string{
			"Tailscale Serve degraded: Tailscale Serve: HTTPS port 443 is now owned by another live service. Restart xocode with --tailscale-serve-port <port> or free the conflicting route",
		},
		Git: DoctorGitStatus{
			Available: true,
			Version:   "2.45.0",
			Path:      "/usr/bin/git",
		},
		TailscaleServe: &DoctorTailscaleServeStatus{
			Enabled:       true,
			Status:        "degraded",
			PublicURL:     "https://devbox.tailnet.ts.net",
			ServePort:     443,
			RouteHolder:   "other",
			LastCheckAt:   time.Date(2026, 4, 2, 15, 4, 5, 0, time.UTC),
			LastHealthyAt: time.Date(2026, 4, 2, 14, 0, 0, 0, time.UTC),
			LastError:     "Tailscale Serve: HTTPS port 443 is now owned by another live service. Restart xocode with --tailscale-serve-port <port> or free the conflicting route",
			LastErrorCode: "tailscale_serve_port_conflict",
		},
		Providers: []DoctorProviderSummary{
			{
				InstanceID:  "claude",
				Driver:      domain.DriverClaude,
				DisplayName: "Claude",
				Enabled:     true,
				Installed:   true,
				Available:   true,
			},
		},
	}

	m := bootModel(t, fb, 120, 44)
	defer m.Close()

	m = typeText(t, m, "/doctor")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{
		"Tailscale Serve",
		"degraded",
		"https://devbox.tailnet.ts.net",
		"443",
		"other",
		"2026-04-02T15:04:05Z",
		"--tailscale-serve-port",
	}, nil)
}

func TestModelPickerRecoveryActionsForUnavailableProvider(t *testing.T) {
	t.Parallel()

	fb := newFakeBackend()
	for i := range fb.providers {
		fb.providers[i].Available = false
		fb.providers[i].Error = "binary missing"
	}
	fb.registryAgents = []ACPRegistryAgent{
		{ID: "demo-acp", Name: "Demo Agent", Version: "1.0.0", InstallsAs: acpregistry.KindBinary},
	}

	m := NewModel(fb, WithWorkspaceGit(fb))
	defer m.Close()
	next, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 36})
	m = runCmd(t, next.(Model), m.Init())

	m = leader(t, m, 'm')
	view := screen(m)
	for _, want := range []string{"binary missing", "Connect a provider", "Run doctor", "connect alt+c", "doctor alt+h"} {
		if !strings.Contains(view, want) {
			t.Fatalf("expected %q in model picker:\n%s", want, view)
		}
	}

	m = sendKey(t, m, press('c', tea.ModAlt))
	assertScreen(t, m, []string{"Connect provider", "Demo Agent"}, nil)
}

func TestDoctorDialogDisplaysProviderCompatibilityAndRemediation(t *testing.T) {
	t.Parallel()

	section := doctorProvidersSection(DoctorReport{
		Providers: []DoctorProviderSummary{
			{
				InstanceID:         "claude",
				Driver:             domain.DriverClaude,
				DisplayName:        "Claude Code",
				Enabled:            true,
				Installed:          true,
				Available:          false,
				Version:            "0.5.0 (Claude Code)",
				Compatibility:      provider.CompatibilityUnsupported,
				PolicyDetail:       "Claude CLI 0.5.0 is unsupported",
				Remediation:        "Run `xocode provider upgrade claude` to upgrade.",
				PackageManagerHint: "Homebrew install detected; run `brew update && brew upgrade claude-code`.",
			},
		},
	})
	if len(section.rows) == 0 {
		t.Fatal("expected provider rows in doctor section")
	}
	got := section.rows[0].value
	for _, want := range []string{"unsupported", "Claude CLI 0.5.0 is unsupported", "xocode provider upgrade claude"} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected %q in TUI doctor provider row %q", want, got)
		}
	}
}

func TestDoctorDialogRendersVCSSyncHealth(t *testing.T) {
	t.Parallel()

	fb := newFakeBackend()
	fb.doctorReport = DoctorReport{
		ConfigPath:     "/home/user/.xocode/config.toml",
		DBPath:         "/home/user/.xocode/xocode.db",
		IntegrityCheck: "ok",
		Healthy:        true,
		Git:            DoctorGitStatus{Available: true, Version: "2.45.0", Path: "/usr/bin/git"},
		VCS: DoctorVCSStatus{
			FetchIntervalSeconds: 60,
			Enabled:              true,
			TrackedRepos:         2,
			FailingRepos:         1,
			Repos: []DoctorVCSRepoHealth{
				{
					RepoRoot:           "/workspace/repo-ok",
					LastFetchSuccessAt: time.Now().UTC(),
				},
				{
					RepoRoot:          "/workspace/repo-broken",
					FailureStreak:     3,
					LastFetchError:    "remote origin unreachable",
					LastAutoPullError: "fast-forward refused",
				},
			},
		},
		Providers: []DoctorProviderSummary{
			{InstanceID: "claude", Driver: domain.DriverClaude, DisplayName: "Claude", Enabled: true, Installed: true, Available: true},
		},
	}

	m := bootModel(t, fb, 120, 44)
	defer m.Close()

	m = typeText(t, m, "/doctor")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{
		"VCS sync",
		"enabled (60s interval)",
		"2 (1 failing)",
		"repo-ok",
		"fetch ok",
		"repo-broken",
		"fetch failing (streak 3)",
		"remote origin unreachable",
		"fast-forward refused",
	}, nil)
}
