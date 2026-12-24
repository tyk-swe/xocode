package tui

import (
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/acpregistry"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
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

	for _, cmd := range []string{"/connect", "/login", "/auth"} {
		t.Run(cmd, func(t *testing.T) {
			t.Parallel()
			fb := newFakeBackend()
			fb.registryAgents = []ACPRegistryAgent{
				{ID: "demo-acp", Name: "Demo Agent", Version: "1.0.0", InstallsAs: acpregistry.KindUVX},
			}
			m := bootModel(t, fb, 120, 36)
			defer m.Close()

			m = typeText(t, m, cmd)
			m = sendKey(t, m, press(tea.KeyEnter))
			assertScreen(t, m, []string{"Connect provider", "Demo Agent", "uvx"}, nil)
		})
	}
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
		"Orphan refs",
		"refresh r",
		"fix f",
		"connect c",
	}, nil)

	m = sendKey(t, m, press('r'))
	m = sendKey(t, m, press('f'))
	assertScreen(t, m, []string{"Maintenance", "VACUUM", "Maintenance fixes applied"}, nil)

	fb.mu.Lock()
	calls := append([]bool(nil), fb.doctorCalls...)
	fb.mu.Unlock()
	if len(calls) != 3 || calls[0] || calls[1] || !calls[2] {
		t.Fatalf("expected doctor calls [false, false, true], got %v", calls)
	}

	m = sendKey(t, m, press('c'))
	assertScreen(t, m, []string{"Connect provider", "Demo Agent"}, nil)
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
	for _, want := range []string{"binary missing", "Connect a provider", "Run doctor", "connect ctrl+g", "doctor ctrl+d"} {
		if !strings.Contains(view, want) {
			t.Fatalf("expected %q in model picker:\n%s", want, view)
		}
	}

	m = sendKey(t, m, press('g', tea.ModCtrl))
	assertScreen(t, m, []string{"Connect provider", "Demo Agent"}, nil)
}
