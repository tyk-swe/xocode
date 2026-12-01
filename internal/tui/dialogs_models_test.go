package tui

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

func syntheticPickerProviders() []provider.ProbeResult {
	claudeLike := provider.ProbeResult{
		InstanceID:   "synth-claude",
		Driver:       domain.DriverClaude,
		DisplayName:  "SynthClaude",
		Installed:    true,
		Available:    true,
		DefaultModel: "sc-primary",
		Capabilities: domain.ProviderCapabilities{
			RuntimePolicy: domain.RuntimePolicyCapabilities{
				Enforcement: domain.RuntimePolicyNative,
				SupportedRuntimeModes: []domain.RuntimeMode{
					domain.RuntimeModeApprovalRequired,
					domain.RuntimeModeAutoAcceptEdits,
					domain.RuntimeModeAuto,
					domain.RuntimeModeFullAccess,
				},
			},
		},
		Models: []provider.ModelInfo{
			{
				ID:                "sc-primary",
				DisplayName:       "Synth Primary",
				Description:       "Flagship reasoning engine",
				Aliases:           []string{"primary", "flagship"},
				ContextWindow:     1_000_000,
				IsDefault:         true,
				SupportsReasoning: true,
				Options: []provider.ModelOptionDescriptor{
					{
						ID:    "effort",
						Label: "Reasoning Effort",
						Kind:  provider.ModelOptionSelect,
						Role:  "reasoning",
						Choices: []provider.ModelOptionChoice{
							{ID: "low", Label: "Low"},
							{ID: "medium", Label: "Medium", IsDefault: true},
							{ID: "high", Label: "High"},
							{ID: "max", Label: "Max"},
						},
					},
					{
						ID:          "fastMode",
						Label:       "Fast Mode",
						Kind:        provider.ModelOptionBoolean,
						Role:        "speed",
						DefaultBool: false,
					},
					{
						ID:          "ultracode",
						Label:       "Ultracode",
						Kind:        provider.ModelOptionBoolean,
						DefaultBool: false,
					},
				},
			},
			{
				ID:                "sc-quick",
				DisplayName:       "Synth Quick",
				Description:       "Lightweight fast responder",
				Aliases:           []string{"quick", "spark"},
				ContextWindow:     200_000,
				SupportsReasoning: true,
				Options: []provider.ModelOptionDescriptor{
					{
						ID:    "effort",
						Label: "Reasoning Effort",
						Kind:  provider.ModelOptionSelect,
						Role:  "reasoning",
						Choices: []provider.ModelOptionChoice{
							{ID: "low", Label: "Low", IsDefault: true},
							{ID: "high", Label: "High"},
						},
					},
				},
			},
			{
				ID:            "sc-legacy-alpha",
				DisplayName:   "Synth Legacy Alpha",
				Description:   "Older generation model for compatibility",
				Aliases:       []string{"legacy-a"},
				ContextWindow: 200_000,
				IsLegacy:      true,
			},
			{
				ID:            "sc-legacy-beta",
				DisplayName:   "Synth Legacy Beta",
				Description:   "Archived vintage checkpoint",
				ContextWindow: 200_000,
				IsLegacy:      true,
			},
		},
	}

	codexLike := provider.ProbeResult{
		InstanceID:   "synth-codex",
		Driver:       domain.DriverCodex,
		DisplayName:  "SynthCodex",
		Installed:    true,
		Available:    true,
		DefaultModel: "cx-nova",
		Capabilities: domain.ProviderCapabilities{
			RuntimePolicy: domain.RuntimePolicyCapabilities{
				Enforcement: domain.RuntimePolicyNative,
				SupportedRuntimeModes: []domain.RuntimeMode{
					domain.RuntimeModeApprovalRequired,
					domain.RuntimeModeAutoAcceptEdits,
					domain.RuntimeModeFullAccess,
				},
			},
		},
		Models: []provider.ModelInfo{
			{
				ID:                "cx-nova",
				DisplayName:       "Codex Nova",
				Description:       "Multi-tier speed reasoning model",
				Aliases:           []string{"nova"},
				ContextWindow:     400_000,
				IsDefault:         true,
				SupportsReasoning: true,
				Options: []provider.ModelOptionDescriptor{
					{
						ID:    "effort",
						Label: "Reasoning Effort",
						Kind:  provider.ModelOptionSelect,
						Role:  "reasoning",
						Choices: []provider.ModelOptionChoice{
							{ID: "low", Label: "Low", IsDefault: true},
							{ID: "medium", Label: "Medium"},
							{ID: "high", Label: "High"},
							{ID: "xhigh", Label: "Extra High"},
						},
					},
					{
						ID:    "serviceTier",
						Label: "Service Tier",
						Kind:  provider.ModelOptionSelect,
						Role:  "speed",
						Choices: []provider.ModelOptionChoice{
							{ID: "default", Label: "Standard", IsDefault: true},
							{ID: "priority", Label: "Fast"},
							{ID: "ultrafast", Label: "Ultrafast"},
						},
					},
				},
			},
		},
	}

	acpLike := provider.ProbeResult{
		InstanceID:   "synth-acp",
		Driver:       domain.DriverACP,
		DisplayName:  "SynthACP",
		Installed:    true,
		Available:    false,
		DefaultModel: "acp-basic",
		Capabilities: domain.ProviderCapabilities{
			RuntimePolicy: domain.RuntimePolicyCapabilities{
				Enforcement: domain.RuntimePolicyClientBoundary,
				SupportedRuntimeModes: []domain.RuntimeMode{
					domain.RuntimeModeApprovalRequired,
					domain.RuntimeModeFullAccess,
				},
			},
		},
		Models: []provider.ModelInfo{
			{
				ID:          "acp-basic",
				DisplayName: "ACP Basic",
				Description: "Minimal agent without extra knobs",
				IsDefault:   true,
			},
		},
	}

	return []provider.ProbeResult{claudeLike, codexLike, acpLike}
}

func bootWithSelection(t *testing.T, selection domain.ModelSelection, prepare ...func(*fakeBackend)) (*fakeBackend, Model) {
	t.Helper()
	fb := newFakeBackend()
	fb.providers = syntheticPickerProviders()
	thread := &fb.threads["thr_1"].Thread
	thread.ProviderInstanceID = selection.InstanceID
	thread.ModelSelection = selection
	thread.RuntimeMode = domain.RuntimeModeApprovalRequired
	for _, change := range prepare {
		change(fb)
	}
	m := bootModel(t, fb, 140, 44)
	t.Cleanup(m.Close)
	return fb, m
}

func applied(t *testing.T, fb *fakeBackend, want domain.ModelSelection) {
	t.Helper()
	got := append(slices.Clone(fb.providerSwitches), fb.modelSelections...)
	if len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Fatalf("applied selections = %+v, want only %+v", got, want)
	}
}

func TestModelsDialogAppliesTheChosenModel(t *testing.T) {
	t.Parallel()
	primary := domain.ModelSelection{
		InstanceID: "synth-claude", Model: "sc-primary",
		Options: map[string]any{"effort": "high", "fastMode": true},
	}
	codex := func(model string) domain.ModelSelection {
		return domain.ModelSelection{InstanceID: "synth-codex", Model: model, Options: map[string]any{"effort": "high", "fastMode": true}}
	}
	cases := []struct {
		name    string
		current domain.ModelSelection
		query   string
		want    domain.ModelSelection
	}{
		{
			name: "current model keeps its options", current: primary,
			want: domain.ModelSelection{InstanceID: "synth-claude", Model: "sc-primary", Options: map[string]any{"effort": "high", "fastMode": true, "ultracode": false}},
		},
		{
			name: "alias search applies the catalog model", current: primary, query: "spark",
			want: domain.ModelSelection{InstanceID: "synth-claude", Model: "sc-quick", Options: map[string]any{"effort": "high"}},
		},
		{
			name: "another provider starts from its own defaults", current: primary, query: "cx-nova",
			want: domain.ModelSelection{InstanceID: "synth-codex", Model: "cx-nova", Options: map[string]any{"effort": "low", "serviceTier": "default"}},
		},
		{
			name: "unknown slug is offered to the current provider first", current: primary, query: "org/custom-slug-9",
			want: domain.ModelSelection{InstanceID: "synth-claude", Model: "org/custom-slug-9"},
		},
		{
			name: "saved alias and fast mode become catalog values", current: codex("nova"),
			want: domain.ModelSelection{InstanceID: "synth-codex", Model: "cx-nova", Options: map[string]any{"effort": "high", "serviceTier": "priority"}},
		},
		{
			name: "unlisted model keeps its saved options", current: codex("custom/private-model"),
			want: codex("custom/private-model"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fb, m := bootWithSelection(t, tc.current)
			m = leader(t, m, 'm')
			m = typeText(t, m, tc.query)
			m = sendKey(t, m, press(tea.KeyEnter))
			applied(t, fb, tc.want)
			if len(m.dialogs) != 0 {
				t.Fatalf("choosing a model should close the dialog:\n%s", screen(m))
			}
		})
	}
}

func TestModelsDialogHidesLegacyModelsUntilAsked(t *testing.T) {
	t.Parallel()
	fb, m := bootWithSelection(t, domain.ModelSelection{InstanceID: "synth-claude", Model: "sc-primary"})
	m = leader(t, m, 'm')
	if strings.Contains(screen(m), "Synth Legacy") {
		t.Fatalf("legacy models should start hidden:\n%s", screen(m))
	}
	m = typeText(t, m, "vintage")
	if !strings.Contains(screen(m), "Synth Legacy Beta") {
		t.Fatalf("searching a description should reveal a legacy model:\n%s", screen(m))
	}
	m = sendKey(t, m, press(tea.KeyEscape))
	m = leader(t, m, 'm')
	m = sendKey(t, m, press('l', tea.ModCtrl))
	for _, name := range []string{"Synth Legacy Alpha", "Synth Legacy Beta"} {
		if !strings.Contains(screen(m), name) {
			t.Fatalf("ctrl+l should list %s:\n%s", name, screen(m))
		}
	}
	m = clickOn(t, m, "Synth Legacy Beta")
	if len(fb.modelSelections) != 1 || fb.modelSelections[0].Model != "sc-legacy-beta" {
		t.Fatalf("clicking a model should apply it, got %+v", fb.modelSelections)
	}
}

func TestModelsDialogRefreshKeepsTheHighlightedModel(t *testing.T) {
	t.Parallel()
	fb, m := bootWithSelection(t, domain.ModelSelection{InstanceID: "synth-claude", Model: "sc-primary"})
	m = leader(t, m, 'm')
	m = sendKey(t, m, press(tea.KeyDown))

	refreshing, _ := m.Update(press('r', tea.ModCtrl))
	if !strings.Contains(screen(refreshing.(Model)), "Discovering models") {
		t.Fatalf("expected a discovery indicator:\n%s", screen(refreshing.(Model)))
	}

	updated := syntheticPickerProviders()[0]
	updated.Models = append([]provider.ModelInfo{{ID: "sc-live-new", DisplayName: "Synth Live New"}}, updated.Models...)
	fb.discoveredProviders = map[domain.ProviderInstanceID]provider.ProbeResult{updated.InstanceID: updated}
	m = sendKey(t, m, press('r', tea.ModCtrl))
	if !strings.Contains(screen(m), "Synth Live New") || strings.Contains(screen(m), "Discovering models") {
		t.Fatalf("expected the discovered model in the open dialog:\n%s", screen(m))
	}
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.modelSelections) != 1 || fb.modelSelections[0].Model != "sc-quick" {
		t.Fatalf("refresh should keep the highlighted model, got %+v", fb.modelSelections)
	}
}

func TestModelsDialogBlocksProviderSwitchDuringARun(t *testing.T) {
	t.Parallel()
	fb, m := bootWithSelection(t, domain.ModelSelection{InstanceID: "synth-claude", Model: "sc-primary"}, func(fb *fakeBackend) {
		fb.providers[2].Error = "acp-cli not found on PATH"
		fb.threads["thr_1"].Runs = append(fb.threads["thr_1"].Runs, domain.Run{
			ID: "run_active", ThreadID: "thr_1", Ordinal: 2, Status: domain.RunStatusRunning,
		})
	})
	m = leader(t, m, 'm')
	if !strings.Contains(screen(m), "acp-cli not found on PATH") {
		t.Fatalf("expected the offline provider's error:\n%s", screen(m))
	}
	m = typeText(t, m, "nova")
	if !strings.Contains(screen(m), "stop the run first") {
		t.Fatalf("expected the reason the model cannot be chosen:\n%s", screen(m))
	}
	m = sendKey(t, m, press(tea.KeyEnter))
	m = clickOn(t, m, "Codex Nova")
	if len(fb.providerSwitches)+len(fb.modelSelections) != 0 {
		t.Fatalf("no selection may change provider during a run: switches=%+v sets=%+v", fb.providerSwitches, fb.modelSelections)
	}
	m = sendKey(t, m, press(tea.KeyEscape))
	m = typeText(t, m, "/provider synth-codex cx-nova")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.providerSwitches) != 0 || !strings.Contains(screen(m), "Stop the run before switching provider") {
		t.Fatalf("the slash command must be blocked too, got %+v\n%s", fb.providerSwitches, screen(m))
	}
}

func TestModelOptionDialogsChangeOneSetting(t *testing.T) {
	t.Parallel()
	t.Run("effort dialog keeps the other options", func(t *testing.T) {
		fb, m := bootWithSelection(t, domain.ModelSelection{
			InstanceID: "synth-claude", Model: "sc-primary",
			Options: map[string]any{"effort": "high", "fastMode": true},
		})
		m = typeText(t, m, "/effort")
		m = sendKey(t, m, press(tea.KeyEnter))
		for range 3 {
			m = sendKey(t, m, press(tea.KeyDown))
		}
		m = sendKey(t, m, press(tea.KeyEnter))
		applied(t, fb, domain.ModelSelection{
			InstanceID: "synth-claude", Model: "sc-primary",
			Options: map[string]any{"effort": "high", "fastMode": true, "ultracode": true},
		})
	})
	t.Run("speed dialog starts on the saved speed", func(t *testing.T) {
		fb, m := bootWithSelection(t, domain.ModelSelection{
			InstanceID: "synth-codex", Model: "cx-nova",
			Options: map[string]any{"effort": "medium", "fastMode": true},
		})
		m = typeText(t, m, "/speed")
		m = sendKey(t, m, press(tea.KeyEnter))
		m = sendKey(t, m, press(tea.KeyDown))
		m = sendKey(t, m, press(tea.KeyEnter))
		applied(t, fb, domain.ModelSelection{
			InstanceID: "synth-codex", Model: "cx-nova",
			Options: map[string]any{"effort": "medium", "serviceTier": "ultrafast"},
		})
	})
	t.Run("effort for a highlighted model applies both", func(t *testing.T) {
		fb, m := bootWithSelection(t, domain.ModelSelection{InstanceID: "synth-claude", Model: "sc-primary"})
		m = leader(t, m, 'm')
		m = sendKey(t, m, press(tea.KeyDown))
		m = sendKey(t, m, press('t', tea.ModCtrl))
		m = sendKey(t, m, press(tea.KeyDown))
		m = sendKey(t, m, press(tea.KeyEnter))
		applied(t, fb, domain.ModelSelection{
			InstanceID: "synth-claude", Model: "sc-quick",
			Options: map[string]any{"effort": "high"},
		})
		if len(m.dialogs) != 0 {
			t.Fatalf("expected no dialog left open:\n%s", screen(m))
		}
	})
	t.Run("unknown speed leaves the selection alone", func(t *testing.T) {
		fb, m := bootWithSelection(t, domain.ModelSelection{InstanceID: "synth-codex", Model: "cx-nova"})
		m = typeText(t, m, "/speed warp")
		m = sendKey(t, m, press(tea.KeyEnter))
		if len(fb.modelSelections) != 0 || !strings.Contains(screen(m), "Unknown speed") {
			t.Fatalf("expected a rejected speed, got %+v\n%s", fb.modelSelections, screen(m))
		}
	})
}

func TestPermissionsDialogOffersOnlySupportedModes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		instance domain.ProviderInstanceID
		modes    []domain.RuntimeMode
		downs    int
		want     []domain.RuntimeMode
	}{
		{name: "skips an unsupported mode", instance: "synth-codex", downs: 2, want: []domain.RuntimeMode{domain.RuntimeModeFullAccess}},
		{name: "provider without a list stays supervised", instance: "synth-claude", modes: []domain.RuntimeMode{}, downs: 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fb, m := bootWithSelection(t, domain.ModelSelection{InstanceID: tc.instance}, func(fb *fakeBackend) {
				if tc.modes != nil {
					fb.providers[0].Capabilities.RuntimePolicy.SupportedRuntimeModes = tc.modes
				}
			})
			m = leader(t, m, 'p')
			for range tc.downs {
				m = sendKey(t, m, press(tea.KeyDown))
			}
			m = sendKey(t, m, press(tea.KeyEnter))
			if !slices.Equal(fb.runtimeModeSets, tc.want) {
				t.Fatalf("runtime modes set = %v, want %v", fb.runtimeModeSets, tc.want)
			}
		})
	}
}

func TestModelDialogsSurviveMissingProvidersAndSmallScreens(t *testing.T) {
	t.Parallel()
	fb, m := bootWithSelection(t, domain.ModelSelection{InstanceID: "gone", Model: "gone-model"}, func(fb *fakeBackend) {
		fb.providers = nil
	})
	m = leader(t, m, 'm')
	if !strings.Contains(screen(m), "No provider available") {
		t.Fatalf("expected an empty state:\n%s", screen(m))
	}
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.providerSwitches)+len(fb.modelSelections) != 0 {
		t.Fatalf("nothing can be chosen without providers")
	}

	_, m = bootWithSelection(t, domain.ModelSelection{InstanceID: "synth-claude", Model: "sc-primary"})
	next, _ := m.Update(tea.WindowSizeMsg{Width: 40, Height: 12})
	m = leader(t, next.(Model), 'm')
	assertStrictFrameBounds(t, "models", m.render(), 40, 12)
	m = sendKey(t, m, press('t', tea.ModCtrl))
	assertStrictFrameBounds(t, "effort", m.render(), 40, 12)
}
