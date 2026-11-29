package tui

import (
	"io"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"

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

func keyRunes(s string) []tea.KeyMsg {
	msgs := make([]tea.KeyMsg, 0, len(s))
	for _, r := range s {
		msgs = append(msgs, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	return msgs
}

func keySpecial(t tea.KeyType) tea.KeyMsg {
	return tea.KeyMsg{Type: t}
}

func applyKeys(m modelPickerModel, msgs ...tea.KeyMsg) (modelPickerModel, *modelPickerResult, bool) {
	var act modelPickerAction
	for _, msg := range msgs {
		m, act = m.Update(msg)
		if act.Closed {
			return m, act.Result, true
		}
	}
	return m, act.Result, act.Closed
}

func newFullTrueColorTheme() Theme {
	r := lipgloss.NewRenderer(io.Discard)
	r.SetColorProfile(termenv.TrueColor)
	t := DefaultTheme()
	bind := func(s lipgloss.Style) lipgloss.Style { return s.Renderer(r) }

	t.ModalBox = bind(t.ModalBox)
	t.ModalTitle = bind(t.ModalTitle)
	t.SectionHeader = bind(t.SectionHeader)
	t.Bold = bind(t.Bold)
	t.Muted = bind(t.Muted)
	t.Subtle = bind(t.Subtle)
	t.PaletteItem = bind(t.PaletteItem)
	t.PaletteSelected = bind(t.PaletteSelected)
	t.OptionActive = bind(t.OptionActive)
	t.ComposerPill = bind(t.ComposerPill)
	t.ComposerPillActive = bind(t.ComposerPillActive)
	t.ComposerPillInactive = bind(t.ComposerPillInactive)
	t.PermSegment = bind(t.PermSegment)
	t.PermSegmentActive = bind(t.PermSegmentActive)
	t.PermSegmentDanger = bind(t.PermSegmentDanger)
	t.PillFailed = bind(t.PillFailed)
	return t
}

func TestModelPickerOpenAndInitialFocus(t *testing.T) {
	t.Parallel()
	providers := syntheticPickerProviders()
	origOpts := map[string]any{"effort": "high", "fastMode": true}

	t.Run("preserves active selection and requested focus", func(t *testing.T) {
		t.Parallel()
		p := newModelPickerModel(DefaultTheme())
		p.Open(
			providers,
			"synth-claude",
			domain.ModelSelection{
				InstanceID: "synth-claude",
				Model:      "sc-primary",
				Options:    origOpts,
			},
			domain.RuntimeModeAuto,
			pickerFocusEffort,
		)

		if p.Focus() != pickerFocusEffort {
			t.Fatalf("expected focus pickerFocusEffort, got %v", p.Focus())
		}
		if p.SelectedModel() != "sc-primary" {
			t.Fatalf("expected model sc-primary, got %q", p.SelectedModel())
		}
		if p.SelectedRuntimeMode() != domain.RuntimeModeAuto {
			t.Fatalf("expected mode auto, got %q", p.SelectedRuntimeMode())
		}
		opts := p.SelectedOptions()
		if opts["effort"] != "high" || opts["fastMode"] != true {
			t.Fatalf("expected initial options preserved, got %#v", opts)
		}

		_, act := p.Update(keySpecial(tea.KeyEnter))
		res, closed := act.Result, act.Closed
		if !closed || res == nil {
			t.Fatalf("expected confirm on Enter, got res=%v closed=%v", res, closed)
		}
		if res.ProviderChanged {
			t.Fatalf("expected ProviderChanged=false when provider unchanged")
		}
		if res.ProviderID != "synth-claude" || res.Model != "sc-primary" || res.RuntimeMode != domain.RuntimeModeAuto {
			t.Fatalf("unexpected result: %+v", res)
		}
		if res.Options["effort"] != "high" || res.Options["fastMode"] != true {
			t.Fatalf("unexpected result options: %#v", res.Options)
		}
	})

	t.Run("falls back to models focus when effort section unavailable", func(t *testing.T) {
		t.Parallel()
		p := newModelPickerModel(DefaultTheme())
		p.Open(
			providers,
			"synth-acp",
			domain.ModelSelection{InstanceID: "synth-acp", Model: "acp-basic"},
			domain.RuntimeModeApprovalRequired,
			pickerFocusEffort,
		)
		if p.Focus() != pickerFocusModels {
			t.Fatalf("expected fallback to pickerFocusModels when model has no traits, got %v", p.Focus())
		}
	})

	t.Run("esc clears search query first then cancels on second esc", func(t *testing.T) {
		t.Parallel()
		p := newModelPickerModel(DefaultTheme())
		p.Open(
			providers,
			"synth-claude",
			domain.ModelSelection{InstanceID: "synth-claude", Model: "sc-primary"},
			domain.RuntimeModeApprovalRequired,
			pickerFocusModels,
		)
		p, res, closed := applyKeys(p, append(keyRunes("custom"), keySpecial(tea.KeyEsc))...)
		if closed {
			t.Fatalf("expected first Esc to clear filter instead of closing picker")
		}
		if p.searchQuery != "" {
			t.Fatalf("expected search query cleared on first Esc, got %q", p.searchQuery)
		}
		if res != nil {
			t.Fatalf("expected nil result on Esc, got %+v", res)
		}
		p, res, closed = applyKeys(p, keySpecial(tea.KeyEsc))
		if !closed {
			t.Fatalf("expected second Esc to close picker")
		}
		if res != nil {
			t.Fatalf("expected nil result on second Esc, got %+v", res)
		}
		_ = p
	})
}

func TestModelPickerProviderSwitchingAndCapabilityReconciliation(t *testing.T) {
	t.Parallel()
	providers := syntheticPickerProviders()

	p := newModelPickerModel(DefaultTheme())
	p.Open(
		providers,
		"synth-claude",
		domain.ModelSelection{InstanceID: "synth-claude", Model: "sc-primary"},
		domain.RuntimeModeAuto,
		pickerFocusEffort,
	)

	// Edit effort on synth-claude, then switch to synth-codex and confirm edits do not leak.
	p, _, _ = applyKeys(p, keySpecial(tea.KeyDown), keySpecial(tea.KeySpace), keySpecial(tea.KeyLeft), keySpecial(tea.KeyLeft))
	if p.Focus() != pickerFocusProviders {
		t.Fatalf("expected focus on Providers, got %v", p.Focus())
	}

	p, res, closed := applyKeys(p, keySpecial(tea.KeyRight))
	if closed || res != nil {
		t.Fatalf("unexpected close on provider right")
	}

	prov, ok := p.SelectedProvider()
	if !ok || prov.InstanceID != "synth-codex" {
		t.Fatalf("expected selected provider synth-codex, got %+v (ok=%v)", prov.InstanceID, ok)
	}
	if p.SelectedModel() != "cx-nova" {
		t.Fatalf("expected default model cx-nova after switch, got %q", p.SelectedModel())
	}
	if p.SelectedRuntimeMode() != domain.RuntimeModeApprovalRequired {
		t.Fatalf("expected unsupported Auto mode reconciled to Supervised on synth-codex, got %q", p.SelectedRuntimeMode())
	}

	// Enter on Providers advances to Models instead of closing immediately.
	p, act := p.Update(keySpecial(tea.KeyEnter))
	if act.Closed || act.Result != nil {
		t.Fatalf("expected Enter on Providers to move to Models instead of closing")
	}
	if p.Focus() != pickerFocusModels {
		t.Fatalf("expected focus on Models after Enter on Providers, got %v", p.Focus())
	}

	p, act = p.Update(keySpecial(tea.KeyEnter))
	res, closed = act.Result, act.Closed
	if !closed || res == nil {
		t.Fatalf("expected confirm after Enter on Models")
	}
	if !res.ProviderChanged {
		t.Fatalf("expected ProviderChanged=true")
	}
	if res.ProviderID != "synth-codex" || res.Model != "cx-nova" {
		t.Fatalf("unexpected switched result: %+v", res)
	}
	if res.Options["effort"] != "low" || res.Options["serviceTier"] != "default" {
		t.Fatalf("expected codex default options without leaking claude edits, got %#v", res.Options)
	}
}

func TestModelPickerFilteringCustomSlugAndBackspace(t *testing.T) {
	t.Parallel()
	providers := syntheticPickerProviders()

	t.Run("filters by alias and description including j and k characters", func(t *testing.T) {
		t.Parallel()
		p := newModelPickerModel(DefaultTheme())
		p.Open(
			providers,
			"synth-claude",
			domain.ModelSelection{InstanceID: "synth-claude", Model: "sc-primary"},
			domain.RuntimeModeApprovalRequired,
			pickerFocusModels,
		)

		p, _, _ = applyKeys(p, keyRunes("spark")...)
		if p.SelectedModel() != "sc-quick" {
			t.Fatalf("expected alias 'spark' (contains 'k') to match sc-quick, got %q", p.SelectedModel())
		}
		for _, row := range p.visibleModelRows() {
			if row.kind == modelRowCustom {
				t.Fatalf("expected exact alias match not to append custom slug row")
			}
		}

		p, _, _ = applyKeys(p, keySpecial(tea.KeyCtrlU))
		p, _, _ = applyKeys(p, keyRunes("vintage")...)
		if p.SelectedModel() != "sc-legacy-beta" {
			t.Fatalf("expected description search to auto-reveal legacy model sc-legacy-beta, got %q", p.SelectedModel())
		}
	})

	t.Run("custom slug row offered and confirmed for arbitrary slug", func(t *testing.T) {
		t.Parallel()
		p := newModelPickerModel(DefaultTheme())
		p.Open(
			providers,
			"synth-claude",
			domain.ModelSelection{InstanceID: "synth-claude", Model: "sc-primary"},
			domain.RuntimeModeApprovalRequired,
			pickerFocusModels,
		)

		keys := append(keyRunes("org/custom-slug-9x"), keySpecial(tea.KeyBackspace))
		p, _, _ = applyKeys(p, keys...)

		rows := p.visibleModelRows()
		if len(rows) != 1 || rows[0].kind != modelRowCustom {
			t.Fatalf("expected single custom slug row, got %+v", rows)
		}
		if !strings.Contains(rows[0].label, "Use custom model: org/custom-slug-9") {
			t.Fatalf("unexpected custom row label: %q", rows[0].label)
		}

		_, act := p.Update(keySpecial(tea.KeyEnter))
		res, closed := act.Result, act.Closed
		if !closed || res == nil {
			t.Fatalf("expected custom slug confirmation")
		}
		if res.Model != "org/custom-slug-9" {
			t.Fatalf("expected confirmed custom model org/custom-slug-9, got %q", res.Model)
		}
	})
}

func TestModelPickerLegacyShowMoreToggle(t *testing.T) {
	t.Parallel()
	providers := syntheticPickerProviders()

	p := newModelPickerModel(DefaultTheme())
	p.Open(
		providers,
		"synth-claude",
		domain.ModelSelection{InstanceID: "synth-claude", Model: "sc-primary"},
		domain.RuntimeModeApprovalRequired,
		pickerFocusModels,
	)

	initialRows := p.visibleModelRows()
	if len(initialRows) != 3 {
		t.Fatalf("expected 2 current models + 1 Show more row, got %d rows", len(initialRows))
	}
	if initialRows[2].kind != modelRowLegacyToggle || !strings.Contains(initialRows[2].label, "Show more (2 legacy)") {
		t.Fatalf("unexpected legacy toggle row: %+v", initialRows[2])
	}

	p, res, closed := applyKeys(p, keySpecial(tea.KeyDown), keySpecial(tea.KeyDown), keySpecial(tea.KeyEnter))
	if closed || res != nil {
		t.Fatalf("expected Enter on Show more row to expand legacy models without closing")
	}

	expandedRows := p.visibleModelRows()
	if len(expandedRows) != 5 {
		t.Fatalf("expected 4 models + 1 Hide legacy row after expand, got %d", len(expandedRows))
	}
	if p.SelectedModel() != "sc-legacy-alpha" {
		t.Fatalf("expected cursor on first revealed legacy model sc-legacy-alpha, got %q", p.SelectedModel())
	}

	_, act := p.Update(keySpecial(tea.KeyEnter))
	res, closed = act.Result, act.Closed
	if !closed || res == nil || res.Model != "sc-legacy-alpha" {
		t.Fatalf("expected confirming legacy model sc-legacy-alpha, got res=%+v closed=%v", res, closed)
	}
}

func TestModelPickerEffortTraitsAndSpeedOptions(t *testing.T) {
	t.Parallel()
	providers := syntheticPickerProviders()

	t.Run("claude-like effort + ultracode + fastMode", func(t *testing.T) {
		t.Parallel()
		p := newModelPickerModel(DefaultTheme())
		p.Open(
			providers,
			"synth-claude",
			domain.ModelSelection{InstanceID: "synth-claude", Model: "sc-primary"},
			domain.RuntimeModeApprovalRequired,
			pickerFocusEffort,
		)

		p, _, _ = applyKeys(
			p,
			keySpecial(tea.KeyDown),
			keySpecial(tea.KeySpace),
			keySpecial(tea.KeyDown),
			keySpecial(tea.KeyDown),
			keySpecial(tea.KeySpace),
			keySpecial(tea.KeyTab),
		)
		if p.Focus() != pickerFocusSpeed {
			t.Fatalf("expected Tab from Effort to land on Speed, got %v", p.Focus())
		}

		p, res, closed := applyKeys(p, keySpecial(tea.KeyRight), keySpecial(tea.KeyEnter))
		if !closed || res == nil {
			t.Fatalf("expected confirmation")
		}
		if res.Options["effort"] != "high" {
			t.Fatalf("expected effort=high, got %#v", res.Options["effort"])
		}
		if res.Options["ultracode"] != true {
			t.Fatalf("expected ultracode=true, got %#v", res.Options["ultracode"])
		}
		if res.Options["fastMode"] != true {
			t.Fatalf("expected fastMode=true, got %#v", res.Options["fastMode"])
		}
	})

	t.Run("walking past effort to boolean trait does not clobber effort", func(t *testing.T) {
		t.Parallel()
		p := newModelPickerModel(DefaultTheme())
		p.Open(
			providers,
			"synth-claude",
			domain.ModelSelection{InstanceID: "synth-claude", Model: "sc-primary"},
			domain.RuntimeModeApprovalRequired,
			pickerFocusEffort,
		)

		p, res, closed := applyKeys(
			p,
			keySpecial(tea.KeyDown),
			keySpecial(tea.KeyDown),
			keySpecial(tea.KeyDown),
			keySpecial(tea.KeySpace),
			keySpecial(tea.KeyEnter),
		)
		if !closed || res == nil {
			t.Fatalf("expected confirm")
		}
		if res.Options["effort"] != "medium" {
			t.Fatalf("expected effort to remain medium when toggling ultracode, got %#v", res.Options["effort"])
		}
		if res.Options["ultracode"] != true {
			t.Fatalf("expected ultracode=true, got %#v", res.Options["ultracode"])
		}
	})

	t.Run("codex-like effort and 3-tier serviceTier speed control", func(t *testing.T) {
		t.Parallel()
		p := newModelPickerModel(DefaultTheme())
		p.Open(
			providers,
			"synth-codex",
			domain.ModelSelection{InstanceID: "synth-codex", Model: "cx-nova"},
			domain.RuntimeModeApprovalRequired,
			pickerFocusEffort,
		)

		p, _, _ = applyKeys(
			p,
			keySpecial(tea.KeyDown),
			keySpecial(tea.KeyDown),
			keySpecial(tea.KeyTab),
		)
		if p.Focus() != pickerFocusSpeed {
			t.Fatalf("expected focus on Speed, got %v", p.Focus())
		}

		_, res, closed := applyKeys(
			p,
			keySpecial(tea.KeyRight),
			keySpecial(tea.KeyRight),
			keySpecial(tea.KeyEnter),
		)
		if !closed || res == nil {
			t.Fatalf("expected confirm")
		}
		if res.Options["effort"] != "high" {
			t.Fatalf("expected effort=high, got %#v", res.Options["effort"])
		}
		if res.Options["serviceTier"] != "ultrafast" {
			t.Fatalf("expected serviceTier=ultrafast, got %#v", res.Options["serviceTier"])
		}
	})

	t.Run("tab skips empty effort and speed sections", func(t *testing.T) {
		t.Parallel()
		p := newModelPickerModel(DefaultTheme())
		p.Open(
			providers,
			"synth-acp",
			domain.ModelSelection{InstanceID: "synth-acp", Model: "acp-basic"},
			domain.RuntimeModeApprovalRequired,
			pickerFocusModels,
		)

		p, _ = p.Update(keySpecial(tea.KeyTab))
		if p.Focus() != pickerFocusPermissions {
			t.Fatalf("expected Tab on optionless model to skip Effort and Speed straight to Permissions, got %v", p.Focus())
		}
		p, _ = p.Update(keySpecial(tea.KeyShiftTab))
		if p.Focus() != pickerFocusModels {
			t.Fatalf("expected Shift+Tab back to Models, got %v", p.Focus())
		}
	})
}

func TestModelPickerCapabilityGatedPermissions(t *testing.T) {
	t.Parallel()
	providers := syntheticPickerProviders()

	p := newModelPickerModel(DefaultTheme())
	p.Open(
		providers,
		"synth-acp",
		domain.ModelSelection{InstanceID: "synth-acp", Model: "acp-basic"},
		domain.RuntimeModeApprovalRequired,
		pickerFocusPermissions,
	)

	p, res, closed := applyKeys(p, keySpecial(tea.KeyRight), keySpecial(tea.KeyEnter))
	if closed || res != nil {
		t.Fatalf("unsupported Auto-accept edits mode must not confirm; got res=%+v closed=%v", res, closed)
	}
	if !strings.Contains(strings.ToLower(p.statusNotice), "not supported") {
		t.Fatalf("expected unsupported mode warning notice, got %q", p.statusNotice)
	}

	p, res, closed = applyKeys(p, keySpecial(tea.KeyRight), keySpecial(tea.KeyEnter))
	if closed || res != nil {
		t.Fatalf("unsupported Auto mode must not confirm; got res=%+v closed=%v", res, closed)
	}

	p, res, closed = applyKeys(p, keySpecial(tea.KeyRight), keySpecial(tea.KeyEnter))
	if !closed || res == nil {
		t.Fatalf("supported Full access mode should confirm cleanly")
	}
	if res.RuntimeMode != domain.RuntimeModeFullAccess {
		t.Fatalf("expected RuntimeModeFullAccess, got %q", res.RuntimeMode)
	}

	t.Run("empty supported runtime modes allows only Supervised", func(t *testing.T) {
		t.Parallel()
		minimal := []provider.ProbeResult{{
			InstanceID:   "synth-min",
			DisplayName:  "Minimal",
			Available:    true,
			DefaultModel: "m-1",
		}}
		mp := newModelPickerModel(DefaultTheme())
		mp.Open(
			minimal,
			"synth-min",
			domain.ModelSelection{InstanceID: "synth-min", Model: "m-1"},
			domain.RuntimeModeFullAccess,
			pickerFocusPermissions,
		)
		if mp.SelectedRuntimeMode() != domain.RuntimeModeApprovalRequired {
			t.Fatalf("expected fallback to Supervised when supported modes empty, got %q", mp.SelectedRuntimeMode())
		}
		mp, r, c := applyKeys(mp, keySpecial(tea.KeyRight), keySpecial(tea.KeyEnter))
		if c || r != nil {
			t.Fatalf("expected unsupported mode blocked when SupportedRuntimeModes empty")
		}
		_, r, c = applyKeys(mp, keySpecial(tea.KeyLeft), keySpecial(tea.KeyEnter))
		if !c || r == nil || r.RuntimeMode != domain.RuntimeModeApprovalRequired {
			t.Fatalf("expected Supervised confirmed, got res=%+v closed=%v", r, c)
		}
	})
}

func TestModelPickerColumnArrowsSlashShortcutAndEmptyProviders(t *testing.T) {
	t.Parallel()
	providers := syntheticPickerProviders()

	t.Run("left right arrows move across rail models and effort and slash jumps to search", func(t *testing.T) {
		t.Parallel()
		p := newModelPickerModel(DefaultTheme())
		p.Open(
			providers,
			"synth-claude",
			domain.ModelSelection{InstanceID: "synth-claude", Model: "sc-primary"},
			domain.RuntimeModeApprovalRequired,
			pickerFocusModels,
		)

		p, _ = p.Update(keySpecial(tea.KeyLeft))
		if p.Focus() != pickerFocusProviders {
			t.Fatalf("expected Left from Models to focus Providers, got %v", p.Focus())
		}
		p, _ = p.Update(keySpecial(tea.KeyDown))
		if p.Focus() != pickerFocusModels {
			t.Fatalf("expected Down from Providers to focus Models, got %v", p.Focus())
		}
		p, _ = p.Update(keySpecial(tea.KeyRight))
		if p.Focus() != pickerFocusEffort {
			t.Fatalf("expected Right from Models to focus Effort, got %v", p.Focus())
		}
		p, _ = p.Update(keySpecial(tea.KeyLeft))
		if p.Focus() != pickerFocusModels {
			t.Fatalf("expected Left from Effort to return to Models, got %v", p.Focus())
		}

		p, _, _ = applyKeys(p, keySpecial(tea.KeyTab), keySpecial(tea.KeyTab), keySpecial(tea.KeyTab))
		if p.Focus() != pickerFocusPermissions {
			t.Fatalf("expected focus on Permissions, got %v", p.Focus())
		}
		p, _ = p.Update(keySpecial(tea.KeyUp))
		if p.Focus() != pickerFocusSpeed {
			t.Fatalf("expected Up from Permissions to land on Speed when available, got %v", p.Focus())
		}
		p, _ = p.Update(keySpecial(tea.KeyUp))
		if p.Focus() != pickerFocusEffort {
			t.Fatalf("expected Up from Speed to land on Effort, got %v", p.Focus())
		}
		p, _ = p.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'/'}})
		if p.Focus() != pickerFocusModels {
			t.Fatalf("expected '/' from Effort to jump to Models search, got %v", p.Focus())
		}
	})

	t.Run("empty providers renders safely and refuses confirm", func(t *testing.T) {
		t.Parallel()
		p := newModelPickerModel(DefaultTheme())
		p.Open(nil, "", domain.ModelSelection{}, domain.RuntimeModeApprovalRequired, pickerFocusModels)

		p, act := p.Update(keySpecial(tea.KeyEnter))
		if act.Closed || act.Result != nil {
			t.Fatalf("expected Enter with no providers not to confirm")
		}
		out := p.View(80, 24)
		for i, line := range strings.Split(out, "\n") {
			if ansi.StringWidth(line) > 80 {
				t.Fatalf("line %d overflowed width 80", i)
			}
		}
		_, act = p.Update(keySpecial(tea.KeyEsc))
		if !act.Closed || act.Result != nil {
			t.Fatalf("expected Esc to close empty picker")
		}
	})
}

func TestModelPickerViewInvariantsWideAndNarrow(t *testing.T) {
	t.Parallel()
	providers := syntheticPickerProviders()
	theme := newFullTrueColorTheme()

	sizes := []struct {
		name   string
		width  int
		height int
		provID domain.ProviderInstanceID
		model  string
		focus  modelPickerFocus
	}{
		{name: "wide_140x36_claude", width: 140, height: 36, provID: "synth-claude", model: "sc-primary", focus: pickerFocusModels},
		{name: "wide_140x36_codex_speed", width: 140, height: 36, provID: "synth-codex", model: "cx-nova", focus: pickerFocusSpeed},
		{name: "wide_140x36_acp_perms", width: 140, height: 36, provID: "synth-acp", model: "acp-basic", focus: pickerFocusPermissions},
		{name: "narrow_80x24_claude", width: 80, height: 24, provID: "synth-claude", model: "sc-primary", focus: pickerFocusModels},
		{name: "narrow_80x24_codex_effort", width: 80, height: 24, provID: "synth-codex", model: "cx-nova", focus: pickerFocusEffort},
		{name: "narrow_80x24_acp_perms", width: 80, height: 24, provID: "synth-acp", model: "acp-basic", focus: pickerFocusPermissions},
		{name: "compact_60x18", width: 60, height: 18, provID: "synth-claude", model: "sc-primary", focus: pickerFocusModels},
	}

	for _, tc := range sizes {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newModelPickerModel(theme)
			p.Open(
				providers,
				tc.provID,
				domain.ModelSelection{InstanceID: tc.provID, Model: tc.model},
				domain.RuntimeModeApprovalRequired,
				tc.focus,
			)

			out := p.View(tc.width, tc.height)
			if out == "" {
				t.Fatalf("expected non-empty rendered picker")
			}

			lines := strings.Split(out, "\n")
			if len(lines) > tc.height {
				t.Fatalf("rendered height %d exceeds maxHeight %d", len(lines), tc.height)
			}
			for i, line := range lines {
				w := ansi.StringWidth(line)
				if w > tc.width {
					t.Fatalf("line %d width %d exceeds maxWidth %d: %q", i, w, tc.width, ansi.Strip(line))
				}
				assertBalancedCSI(t, line)
			}

			plain := ansi.Strip(out)
			if !strings.Contains(plain, "Enter apply") || !strings.Contains(plain, "Esc cancel") {
				t.Fatalf("expected keyboard hint footer in rendered output:\n%s", plain)
			}
			if tc.width >= 80 && !strings.Contains(plain, "Supervised") {
				t.Fatalf("expected permissions segmented control in rendered output:\n%s", plain)
			}
			if tc.provID == "synth-codex" && tc.width >= 80 && !strings.Contains(plain, "⚡ Fast") {
				t.Fatalf("expected speed toggle in rendered output:\n%s", plain)
			}
		})
	}
}

func TestModelPickerTranslatesFastModeForCodexServiceTier(t *testing.T) {
	provs := syntheticPickerProviders()
	p := newModelPickerModel(DefaultTheme())
	p.Open(
		provs,
		"synth-codex",
		domain.ModelSelection{
			InstanceID: "synth-codex",
			Model:      "cx-nova",
			Options:    map[string]any{"effort": "medium", "fastMode": true},
		},
		domain.RuntimeModeApprovalRequired,
		pickerFocusPermissions,
	)

	// Confirming an unrelated permission change must preserve Fast (serviceTier=priority).
	_, res, closed := applyKeys(
		p,
		keySpecial(tea.KeyRight),
		keySpecial(tea.KeyEnter),
	)
	if !closed || res == nil {
		t.Fatalf("expected modelPickerResult on Enter")
	}
	if res.Options["serviceTier"] != "priority" {
		t.Fatalf("expected fastMode=true translated to serviceTier=priority when opening Codex picker, got %+v", res.Options)
	}
}

func TestModelPickerResolvesAliasAndPreservesCustomOptions(t *testing.T) {
	provs := syntheticPickerProviders()

	// Opening with a catalog alias ("nova" -> "cx-nova") must resolve to the catalog entry
	// instead of creating a bare custom row that strips saved effort/speed options.
	p := newModelPickerModel(DefaultTheme())
	p.Open(
		provs,
		"synth-codex",
		domain.ModelSelection{
			InstanceID: "synth-codex",
			Model:      "nova",
			Options:    map[string]any{"effort": "high", "fastMode": true},
		},
		domain.RuntimeModeApprovalRequired,
		pickerFocusPermissions,
	)
	if p.SelectedModel() != "cx-nova" {
		t.Fatalf("expected alias 'nova' resolved to canonical 'cx-nova', got %q", p.SelectedModel())
	}
	_, res, closed := applyKeys(p, keySpecial(tea.KeyRight), keySpecial(tea.KeyEnter))
	if !closed || res == nil {
		t.Fatalf("expected confirm for resolved alias")
	}
	if res.Model != "cx-nova" || res.Options["effort"] != "high" || res.Options["serviceTier"] != "priority" {
		t.Fatalf("expected alias selection to preserve effort=high and serviceTier=priority, got model=%q opts=%+v", res.Model, res.Options)
	}

	// Opening with an unknown custom model slug must still preserve saved options on unrelated changes.
	p2 := newModelPickerModel(DefaultTheme())
	p2.Open(
		provs,
		"synth-codex",
		domain.ModelSelection{
			InstanceID: "synth-codex",
			Model:      "custom/private-model",
			Options:    map[string]any{"effort": "high", "fastMode": true},
		},
		domain.RuntimeModeApprovalRequired,
		pickerFocusPermissions,
	)
	_, res2, closed2 := applyKeys(p2, keySpecial(tea.KeyRight), keySpecial(tea.KeyEnter))
	if !closed2 || res2 == nil {
		t.Fatalf("expected confirm for custom model")
	}
	if res2.Model != "custom/private-model" || res2.Options["effort"] != "high" || res2.Options["fastMode"] != true {
		t.Fatalf("expected custom model options preserved on unrelated permission change, got model=%q opts=%+v", res2.Model, res2.Options)
	}
}

func TestModelPickerMouseInteractionAndOutsideCancel(t *testing.T) {
	t.Parallel()
	providers := syntheticPickerProviders()

	clickAt := func(r paneRect) tea.MouseMsg {
		return tea.MouseMsg{
			X:      r.x + max(r.w/2, 0),
			Y:      r.y,
			Action: tea.MouseActionPress,
			Button: tea.MouseButtonLeft,
		}
	}

	p := newModelPickerModel(DefaultTheme())
	p.Open(
		providers,
		"synth-claude",
		domain.ModelSelection{InstanceID: "synth-claude", Model: "sc-primary"},
		domain.RuntimeModeApprovalRequired,
		pickerFocusModels,
	)

	const screenW, screenH = 120, 32

	// Clicking outside the modal closes without applying.
	outside, act := p.HandleMouse(tea.MouseMsg{X: 0, Y: 0, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft}, screenW, screenH)
	if !act.Closed || act.Result != nil {
		t.Fatalf("expected clicking outside modal to close without result, got %+v", act)
	}
	_ = outside

	// Click provider tab for synth-codex -> switches provider and focuses Models.
	layout := p.computeLayout(screenW, screenH)
	var codexRect paneRect
	for _, hit := range layout.providerRects {
		if hit.idx == 1 {
			codexRect = hit.rect
		}
	}
	if codexRect.w == 0 {
		t.Fatalf("expected provider chip rect for synth-codex")
	}
	p, act = p.HandleMouse(clickAt(codexRect), screenW, screenH)
	if act.Closed {
		t.Fatalf("expected clicking provider chip to keep modal open")
	}
	prov, _ := p.SelectedProvider()
	if prov.InstanceID != "synth-codex" || p.Focus() != pickerFocusModels {
		t.Fatalf("expected synth-codex selected and focus on Models, got prov=%s focus=%v", prov.InstanceID, p.Focus())
	}

	// Click back to synth-claude, select second model row, toggle Ultracode trait, click Fast speed, click Auto-edits, click Apply.
	layout = p.computeLayout(screenW, screenH)
	p, _ = p.HandleMouse(clickAt(layout.providerRects[0].rect), screenW, screenH)

	layout = p.computeLayout(screenW, screenH)
	if len(layout.modelRects) < 3 {
		t.Fatalf("expected at least 3 model rows, got %d", len(layout.modelRects))
	}
	// Click Show more (legacy) row to expand legacy models.
	p, act = p.HandleMouse(clickAt(layout.modelRects[2].rect), screenW, screenH)
	if act.Closed || !p.showLegacy {
		t.Fatalf("expected clicking Show more row to expand legacy rows without closing")
	}

	// Wheel scroll down over model list moves cursor cleanly.
	layout = p.computeLayout(screenW, screenH)
	prevCursor := p.modelCursor
	p, _ = p.HandleMouse(tea.MouseMsg{
		X:      layout.modelListRect.x + 1,
		Y:      layout.modelListRect.y + 1,
		Button: tea.MouseButtonWheelDown,
	}, screenW, screenH)
	if p.modelCursor != prevCursor+1 {
		t.Fatalf("expected wheel down to advance model cursor from %d to %d, got %d", prevCursor, prevCursor+1, p.modelCursor)
	}

	// Click first model row (sc-primary) once to select, then click trait, speed, permission, and Apply button.
	layout = p.computeLayout(screenW, screenH)
	p, _ = p.HandleMouse(clickAt(layout.modelRects[0].rect), screenW, screenH)
	if p.SelectedModel() != "sc-primary" {
		t.Fatalf("expected sc-primary selected on click, got %q", p.SelectedModel())
	}

	layout = p.computeLayout(screenW, screenH)
	// Click High effort (index 2) and Ultracode (index 4).
	p, _ = p.HandleMouse(clickAt(layout.traitRects[2].rect), screenW, screenH)
	p, _ = p.HandleMouse(clickAt(layout.traitRects[4].rect), screenW, screenH)
	// Click Fast speed segment (index 1).
	p, _ = p.HandleMouse(clickAt(layout.speedRects[1].rect), screenW, screenH)
	// Click Auto-accept edits permission segment (index 1).
	p, _ = p.HandleMouse(clickAt(layout.permRects[1].rect), screenW, screenH)

	layout = p.computeLayout(screenW, screenH)
	_, act = p.HandleMouse(clickAt(layout.applyRect), screenW, screenH)
	if !act.Closed || act.Result == nil {
		t.Fatalf("expected Apply button click to confirm and close")
	}
	if act.Result.Model != "sc-primary" ||
		act.Result.Options["effort"] != "high" ||
		act.Result.Options["ultracode"] != true ||
		act.Result.Options["fastMode"] != true ||
		act.Result.RuntimeMode != domain.RuntimeModeAutoAcceptEdits {
		t.Fatalf("unexpected Apply result: %+v", act.Result)
	}
}

func TestModelPickerLiveRefreshActiveRunGuardAndOfflineDiagnostic(t *testing.T) {
	t.Parallel()
	providers := syntheticPickerProviders()
	providers[2].Error = "acp-cli not found on PATH"

	p := newModelPickerModel(DefaultTheme())
	p.Open(
		providers,
		"synth-claude",
		domain.ModelSelection{InstanceID: "synth-claude", Model: "sc-primary"},
		domain.RuntimeModeApprovalRequired,
		pickerFocusModels,
	)
	p.SetRuntimeState(true, true)

	// Header shows Discovering... while live discovery is in flight.
	if !strings.Contains(ansi.Strip(p.View(100, 28)), "Discovering…") {
		t.Fatalf("expected Discovering indicator while discovering=true")
	}

	// Ctrl+R triggers RefreshRequested without closing.
	p, act := p.Update(keySpecial(tea.KeyCtrlR))
	if act.Closed || !act.RefreshRequested {
		t.Fatalf("expected Ctrl+R to request refresh without closing, got %+v", act)
	}

	// UpdateProviders while open merges newly discovered models and preserves selection.
	updated := cloneProbeResults(providers)
	updated[0].Models = append([]provider.ModelInfo{{
		ID:          "sc-live-new",
		DisplayName: "Synth Live New",
	}}, updated[0].Models...)
	p.UpdateProviders(updated, false)
	if p.SelectedModel() != "sc-primary" {
		t.Fatalf("expected UpdateProviders to preserve selected model sc-primary, got %q", p.SelectedModel())
	}
	if !strings.Contains(ansi.Strip(p.View(100, 28)), "Synth Live New") {
		t.Fatalf("expected newly discovered model visible immediately after UpdateProviders")
	}

	// Active run blocks cross-provider switch with clear warning, but still allows same-provider model change.
	p, _ = p.Update(keySpecial(tea.KeyLeft))
	p, _ = p.Update(keySpecial(tea.KeyRight)) // switch to synth-codex
	p, _ = p.Update(keySpecial(tea.KeyEnter)) // move to Models
	p, act = p.Update(keySpecial(tea.KeyEnter))
	if act.Closed || act.Result != nil {
		t.Fatalf("expected cross-provider switch blocked while active run is in progress")
	}
	if !strings.Contains(strings.ToLower(p.statusNotice), "active") {
		t.Fatalf("expected active-run warning in statusNotice, got %q", p.statusNotice)
	}

	// Switch to unavailable provider synth-acp and verify diagnostic detail is displayed when activeRun is false.
	p.SetRuntimeState(false, false)
	p, _ = p.Update(keySpecial(tea.KeyLeft))
	p, _ = p.Update(keySpecial(tea.KeyRight))
	plain := ansi.Strip(p.View(100, 28))
	if !strings.Contains(plain, "acp-cli not found on PATH") {
		t.Fatalf("expected offline provider diagnostic in preview line:\n%s", plain)
	}
}
