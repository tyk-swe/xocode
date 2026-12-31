package tui

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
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

func TestModelsDialogFoldsOlderModelsIntoOneRow(t *testing.T) {
	t.Parallel()
	fb, m := bootWithSelection(t, domain.ModelSelection{InstanceID: "synth-claude", Model: "sc-primary"})
	m = leader(t, m, 'm')
	if strings.Contains(screen(m), "Synth Legacy") || !strings.Contains(screen(m), "Older models (2)") {
		t.Fatalf("legacy models should start folded into one row:\n%s", screen(m))
	}
	m = typeText(t, m, "vintage")
	if !strings.Contains(screen(m), "Synth Legacy Beta") {
		t.Fatalf("searching a description should reveal a legacy model:\n%s", screen(m))
	}
	m = sendKey(t, m, press(tea.KeyEscape))
	m = leader(t, m, 'm')
	m = clickOn(t, m, "Older models (2)")
	for _, name := range []string{"Synth Legacy Alpha", "Synth Legacy Beta"} {
		if len(m.dialogs) != 1 || !strings.Contains(screen(m), name) {
			t.Fatalf("expanding older models should list %s in the open dialog:\n%s", name, screen(m))
		}
	}
	m = clickOn(t, m, "Synth Legacy Beta")
	if len(fb.modelSelections) != 1 || fb.modelSelections[0].Model != "sc-legacy-beta" {
		t.Fatalf("clicking a model should apply it, got %+v", fb.modelSelections)
	}
}

func TestHomeCanSwitchToALocalAgentWithoutAListedModel(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	for i, p := range fb.providers {
		fb.providers[i].Available = p.Driver == domain.DriverACP
		fb.providers[i].DefaultModel = ""
		fb.providers[i].Models = nil
	}
	m := bootWithOptions(t, fb, 140, 44)
	defer m.Close()
	assertScreen(t, m, []string{"ACP Local"}, []string{"provider add-acp"})
	m = leader(t, m, 'm')
	m = clickOn(t, m, "ACP Local")
	m = sendKey(t, m, press(tea.KeyEnter))
	m = typeText(t, m, "/model custom")
	m = sendKey(t, m, press(tea.KeyEnter))
	m = leader(t, m, 'm')
	m = clickOn(t, m, "Use provider default")
	m = typeText(t, m, "use the local agent")
	sendKey(t, m, press(tea.KeyEnter))
	if len(fb.createdInputs) != 1 || fb.createdInputs[0].ModelSelection.InstanceID != "acp-local" || fb.createdInputs[0].ModelSelection.Model != "" {
		t.Fatalf("expected the local agent to choose its model, got %+v", fb.createdInputs)
	}
}

func TestModelsDialogTabsScopeTheListAndSearchSpansThem(t *testing.T) {
	t.Parallel()
	primary := domain.ModelSelection{InstanceID: "synth-claude", Model: "sc-primary"}
	t.Run("tab switches provider", func(t *testing.T) {
		fb, m := bootWithSelection(t, primary)
		m = leader(t, m, 'm')
		if !strings.Contains(screen(m), "Synth Quick") || strings.Contains(screen(m), "Codex Nova") {
			t.Fatalf("expected only the current provider's models:\n%s", screen(m))
		}
		m = sendKey(t, m, press(tea.KeyTab))
		if !strings.Contains(screen(m), "Codex Nova") || strings.Contains(screen(m), "Synth Quick") {
			t.Fatalf("tab should show only the next provider's models:\n%s", screen(m))
		}
		sendKey(t, m, press(tea.KeyEnter))
		applied(t, fb, domain.ModelSelection{InstanceID: "synth-codex", Model: "cx-nova", Options: map[string]any{"effort": "low", "serviceTier": "default"}})
	})
	t.Run("search from another tab finds every provider", func(t *testing.T) {
		fb, m := bootWithSelection(t, primary)
		m = leader(t, m, 'm')
		m = clickOn(t, m, "SynthCodex")
		if !strings.Contains(screen(m), "Codex Nova") || strings.Contains(screen(m), "Synth Quick") {
			t.Fatalf("clicking a tab should switch to it:\n%s", screen(m))
		}
		m = typeText(t, m, "quick")
		if line := screenLine(m, "Synth Quick"); !strings.Contains(line, "SynthClaude") {
			t.Fatalf("search results should name their provider, got %q", line)
		}
		sendKey(t, m, press(tea.KeyEnter))
		if len(fb.modelSelections) != 1 || fb.modelSelections[0].Model != "sc-quick" {
			t.Fatalf("search should reach models outside the open tab, got %+v", fb.modelSelections)
		}
	})
}

func TestModelsDialogFavoritesPersistAndLead(t *testing.T) {
	t.Parallel()
	fb, m := bootWithSelection(t, domain.ModelSelection{InstanceID: "synth-claude", Model: "sc-primary"})
	quick := domain.ModelRef{InstanceID: "synth-claude", Model: "sc-quick"}
	m = leader(t, m, 'm')
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press('s', tea.ModAlt))
	if !reflect.DeepEqual(fb.favoriteChanges, []favoriteChange{{ref: quick, favorite: true}}) {
		t.Fatalf("alt+s should star the highlighted model, got %+v", fb.favoriteChanges)
	}
	if line := screenLine(m, "Synth Quick"); !strings.Contains(line, "★") {
		t.Fatalf("a starred model should show a star, got %q", line)
	}

	m = sendKey(t, m, press(tea.KeyEscape))
	m = leader(t, m, 'm')
	if line := screenLine(m, "Synth Quick"); !strings.Contains(line, "SynthClaude") || strings.Contains(screen(m), "Older models") {
		t.Fatalf("the dialog should open on the Favorites tab:\n%s", screen(m))
	}
	m = typeText(t, m, "synth")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.modelSelections) != 1 || fb.modelSelections[0].Model != "sc-quick" {
		t.Fatalf("a favorite should rank first in search, got %+v", fb.modelSelections)
	}

	m = leader(t, m, 'm')
	m = typeText(t, m, "org/custom-slug-9")
	m = sendKey(t, m, press('s', tea.ModAlt))
	if len(fb.favoriteChanges) != 1 {
		t.Fatalf("a typed model that no provider lists cannot be starred, got %+v", fb.favoriteChanges)
	}
	m = sendKey(t, m, press(tea.KeyEscape))

	m = leader(t, m, 'm')
	m = sendKey(t, m, press('s', tea.ModAlt))
	if len(fb.favoriteChanges) != 2 || fb.favoriteChanges[1] != (favoriteChange{ref: quick}) || !strings.Contains(screen(m), "No favorites yet") {
		t.Fatalf("alt+s again should unstar it, got %+v\n%s", fb.favoriteChanges, screen(m))
	}
}

func TestModelsDialogRefusesToStarACustomModel(t *testing.T) {
	t.Parallel()
	fb, m := bootWithSelection(t, domain.ModelSelection{InstanceID: "synth-codex", Model: "custom/private-model"})
	m = leader(t, m, 'm')
	m = sendKey(t, m, press('s', tea.ModAlt))
	if len(fb.favoriteChanges) != 0 || !strings.Contains(screen(m), "Only listed models can be favorites") {
		t.Fatalf("the current custom model is not in any catalog and cannot be starred, got %+v\n%s", fb.favoriteChanges, screen(m))
	}
}

func TestModelSearchPutsAnExactTitleFirst(t *testing.T) {
	t.Parallel()
	fb, m := bootWithSelection(t, domain.ModelSelection{InstanceID: "synth-claude", Model: "sc-primary"}, func(fb *fakeBackend) {
		fb.providers[0].Models = append([]provider.ModelInfo{{ID: "sc-quick-plus", DisplayName: "Synth Quick Plus"}}, fb.providers[0].Models...)
	})
	m = leader(t, m, 'm')
	m = typeText(t, m, "synth quick")
	sendKey(t, m, press(tea.KeyEnter))
	if len(fb.modelSelections) != 1 || fb.modelSelections[0].Model != "sc-quick" {
		t.Fatalf("an exact title match should rank first, got %+v", fb.modelSelections)
	}
}

func screenLine(m Model, label string) string {
	for line := range strings.SplitSeq(screen(m), "\n") {
		if strings.Contains(line, label) {
			return line
		}
	}
	return ""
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
	sendKey(t, m, press(tea.KeyEnter))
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
	m = sendKey(t, m, press(tea.KeyTab, tea.ModShift))
	m = sendKey(t, m, press(tea.KeyTab, tea.ModShift))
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
		sendKey(t, m, press(tea.KeyEnter))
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
		sendKey(t, m, press(tea.KeyEnter))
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
			sendKey(t, m, press(tea.KeyEnter))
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
	sendKey(t, m, press(tea.KeyEnter))
	if len(fb.providerSwitches)+len(fb.modelSelections) != 0 {
		t.Fatalf("nothing can be chosen without providers")
	}

	_, m = bootWithSelection(t, domain.ModelSelection{InstanceID: "synth-claude", Model: "sc-primary"})
	next, _ := m.Update(tea.WindowSizeMsg{Width: 40, Height: 12})
	m = leader(t, next.(Model), 'm')
	assertStrictFrameBounds(t, "models", m.render(), 40, 12)
	m = sendKey(t, m, press(tea.KeyTab))
	assertStrictFrameBounds(t, "models tab", m.render(), 40, 12)
	m = clickOn(t, m, "‹")
	if !strings.Contains(screen(m), "Synth Quick") {
		t.Fatalf("clicking the overflow marker should open the previous hidden tab:\n%s", screen(m))
	}
	m = sendKey(t, m, press('t', tea.ModCtrl))
	assertStrictFrameBounds(t, "effort", m.render(), 40, 12)
}

func TestModelsDialogModeAdjustedProviderSwitch(t *testing.T) {
	t.Parallel()
	fb, m := bootWithSelection(t, domain.ModelSelection{InstanceID: "synth-claude", Model: "sc-primary"}, func(fb *fakeBackend) {
		fb.enforceSwitchMode = true
		fb.threads["thr_1"].Thread.RuntimeMode = domain.RuntimeModeAuto
	})

	m = leader(t, m, 'm')
	m = typeText(t, m, "cx-nova")
	view := screen(m)
	if !strings.Contains(view, "uses Auto-accept edits") || strings.Contains(view, "auto-accept-edits") {
		t.Fatalf("expected plain-language mode hint without raw enum, got:\n%s", view)
	}

	m = sendKey(t, m, press(tea.KeyEnter))
	confirmView := screen(m)
	if !strings.Contains(confirmView, "Confirm switch provider") || !strings.Contains(confirmView, "Auto permissions") || !strings.Contains(confirmView, "accept edits") || strings.Contains(confirmView, "auto-accept-edits") {
		t.Fatalf("expected confirmation dialog with human-readable labels, got:\n%s", confirmView)
	}
	if len(fb.providerSwitchCmds) != 0 || fb.threads["thr_1"].Thread.ProviderInstanceID != "synth-claude" {
		t.Fatalf("provider must not switch before confirmation")
	}

	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.providerSwitchCmds) != 0 || fb.threads["thr_1"].Thread.ProviderInstanceID != "synth-claude" {
		t.Fatalf("cancelling confirmation must leave provider and modes unchanged")
	}

	m = leader(t, m, 'm')
	m = typeText(t, m, "cx-nova")
	m = sendKey(t, m, press(tea.KeyEnter))
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))

	if len(fb.providerSwitchCmds) != 1 {
		t.Fatalf("expected 1 atomic ProviderSwitchCommand, got %+v", fb.providerSwitchCmds)
	}
	cmd := fb.providerSwitchCmds[0]
	if cmd.ModelSelection.InstanceID != "synth-codex" || cmd.RuntimeMode == nil || *cmd.RuntimeMode != domain.RuntimeModeAutoAcceptEdits {
		t.Fatalf("unexpected atomic switch command: %+v", cmd)
	}
	if thread := m.ActiveProjection().Thread; thread.ProviderInstanceID != "synth-codex" || thread.RuntimeMode != domain.RuntimeModeAutoAcceptEdits {
		t.Fatalf("thread after confirmed switch = %+v", thread)
	}
}

func TestPermissionsDialogRuleViewerAddDeleteAndProviderNote(t *testing.T) {
	t.Parallel()

	fb, m := bootWithSelection(t, domain.ModelSelection{InstanceID: "synth-claude", Model: "sc-primary"}, func(fb *fakeBackend) {
		fb.permissionRules = []domain.ResolvedPermissionRule{
			{
				Rule:   domain.PermissionRule{Name: "allow-go-test", Action: domain.PermissionRuleAllow, Kind: domain.RequestKindCommand, CommandPrefix: "go test"},
				Tier:   domain.PermissionRuleTierProject,
				Active: true,
			},
			{
				Rule:   domain.PermissionRule{Name: "deny-rm-rf", Action: domain.PermissionRuleDeny, Kind: domain.RequestKindCommand, CommandPrefix: "rm -rf"},
				Tier:   domain.PermissionRuleTierGlobal,
				Active: true,
			},
			{
				Rule:      domain.PermissionRule{Name: "repo-lint", Action: domain.PermissionRuleAllow, Kind: domain.RequestKindCommand, CommandPrefix: "make lint"},
				Tier:      domain.PermissionRuleTierRepo,
				Active:    false,
				Untrusted: true,
			},
		}
	})

	m = leader(t, m, 'p')
	view := screen(m)
	for _, want := range []string{"Runtime mode", "Supervised", "Project rules", "allow-go-test", "Global rules", "deny-rm-rf", "Repo rules", "repo-lint", "repo · untrusted"} {
		if !strings.Contains(view, want) {
			t.Fatalf("expected /permissions dialog to show %q, got:\n%s", want, view)
		}
	}

	m = sendKey(t, m, press('a', tea.ModAlt))
	formView := screen(m)
	if !strings.Contains(formView, "Add permission rule") {
		t.Fatalf("expected Add permission rule form, got:\n%s", formView)
	}
	m = sendKey(t, m, press(tea.KeyTab))
	m = sendKey(t, m, press(tea.KeyTab))
	m = sendKey(t, m, press(tea.KeyTab))
	m = typeText(t, m, "git status")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.permissionRules) != 4 {
		t.Fatalf("expected 4 rules after adding via form, got %+v", fb.permissionRules)
	}

	m = typeText(t, m, "allow-go-test")
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Permission rule: allow-go-test", "Tier: project", "Action: allow", "Command prefix: go test"}, nil)
	m = sendKey(t, m, press(tea.KeyEsc))
	assertScreen(t, m, []string{"Permissions", "allow-go-test"}, nil)

	m = sendKey(t, m, press('x', tea.ModAlt))
	m = sendKey(t, m, press('x', tea.ModAlt))
	if slices.ContainsFunc(fb.permissionRules, func(r domain.ResolvedPermissionRule) bool { return r.Rule.Name == "allow-go-test" }) {
		t.Fatalf("expected allow-go-test to be deleted, remaining: %+v", fb.permissionRules)
	}

	nilSelect, _ := dialog.NewSelect(m.palette, "Nil intent", dialog.Medium, []dialog.Item[intent]{
		{Key: "noop", Title: "No-op item"},
	})
	m = m.pushDialog(nilSelect)
	m = sendKey(t, m, press(tea.KeyEnter))

	m = sendKey(t, m, press(tea.KeyEsc))
	m = leader(t, m, 'p')
	m = typeText(t, m, "repo-lint")
	m = sendKey(t, m, press('x', tea.ModAlt))
	m = sendKey(t, m, press('x', tea.ModAlt))
	if !strings.Contains(screen(m), "xocode.toml") {
		t.Fatalf("expected deleting repo rule to explain xocode.toml, got:\n%s", screen(m))
	}

	_, mPi := bootWithSelection(t, domain.ModelSelection{InstanceID: "pi", Model: "pi-1"}, func(fb *fakeBackend) {
		fb.providers = append(fb.providers, provider.ProbeResult{
			InstanceID:  "pi",
			Driver:      domain.DriverPi,
			DisplayName: "Pi",
			Installed:   true,
			Available:   true,
			Capabilities: domain.ProviderCapabilities{
				Approvals: domain.ApprovalCapabilities{
					SupportsCommandApproval: true,
				},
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
			Models: []provider.ModelInfo{{ID: "pi-1", DisplayName: "Pi 1"}},
		})
	})
	mPi = leader(t, mPi, 'p')
	if strings.Contains(screen(mPi), "intercepted prompts") {
		t.Fatalf("expected native Pi not to show legacy intercepted-prompts note in /permissions, got:\n%s", screen(mPi))
	}

	_, mKiro := bootWithSelection(t, domain.ModelSelection{InstanceID: "kiro", Model: "kiro-1"}, func(fb *fakeBackend) {
		fb.providers = append(fb.providers, provider.ProbeResult{
			InstanceID:  "kiro",
			Driver:      domain.DriverKiro,
			DisplayName: "Kiro CLI",
			Installed:   true,
			Available:   true,
			Capabilities: domain.ProviderCapabilities{
				RuntimePolicy: domain.RuntimePolicyCapabilities{
					Enforcement:           domain.RuntimePolicyClientBoundary,
					SupportedRuntimeModes: []domain.RuntimeMode{domain.RuntimeModeApprovalRequired},
				},
			},
			Models: []provider.ModelInfo{{ID: "kiro-1", DisplayName: "Kiro 1"}},
		})
	})
	mKiro = leader(t, mKiro, 'p')
	if !strings.Contains(screen(mKiro), "intercepted prompts") {
		t.Fatalf("expected client-boundary provider note in /permissions, got:\n%s", screen(mKiro))
	}
}

func TestManagedPolicyTUIReadOnlyIndicators(t *testing.T) {
	t.Parallel()
	policy, err := config.ParseManagedPolicy("/etc/xocode/managed-policy.toml", []byte(`
max_runtime_mode = "auto-accept-edits"
allowed_drivers = ["claude"]

[server]
allow_remote = false
`))
	if err != nil {
		t.Fatalf("ParseManagedPolicy: %v", err)
	}

	_, m := bootWithSelection(t, domain.ModelSelection{InstanceID: "claude", Model: "claude-sonnet-4-6"}, func(fb *fakeBackend) {
		fb.managedPolicy = policy
	})

	items := m.permissionItems()
	var sawLockedFullAccess, sawAllowedSupervised bool
	for _, it := range items {
		if it.Key == string(domain.RuntimeModeFullAccess) {
			sawLockedFullAccess = it.Disabled && it.Hint == "locked by policy"
		}
		if it.Key == string(domain.RuntimeModeApprovalRequired) {
			sawAllowedSupervised = !it.Disabled
		}
	}
	if !sawLockedFullAccess || !sawAllowedSupervised {
		t.Fatalf("expected full-access disabled with 'locked by policy' and approval-required enabled; items=%+v", items)
	}

	lines := statusBody(m, 100)
	rendered := strings.Join(lines, "\n")
	for _, want := range []string{"Managed policy (read-only)", "/etc/xocode/managed-policy.toml", "auto-accept-edits", "locked by policy"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("status dialog missing %q in:\n%s", want, rendered)
		}
	}
}
