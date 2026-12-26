package keymap

import (
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

func TestRegistryCustomLeaderKey(t *testing.T) {
	t.Parallel()

	reg, warnings := NewRegistry(Options{
		LeaderKey: "ctrl+a",
		Rules: []Rule{
			{Key: "leader k", Command: StatusOpen},
			{Key: "ctrl+a j", Command: DiffOpen},
		},
	})
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if reg.LeaderKey() != "ctrl+a" {
		t.Fatalf("LeaderKey() = %q, want ctrl+a", reg.LeaderKey())
	}
	if got := reg.ShortcutFor(ThreadNew); got != "ctrl+a n" {
		t.Fatalf("ShortcutFor(ThreadNew) = %q, want %q", got, "ctrl+a n")
	}
	cmd, ok := reg.ForLeader("k", Context{})
	if !ok || cmd.ID != StatusOpen {
		t.Fatalf("ForLeader(k) = (%v, %v), want %s", cmd.ID, ok, StatusOpen)
	}
	cmd, ok = reg.ForLeader("j", Context{})
	if !ok || cmd.ID != DiffOpen {
		t.Fatalf("ForLeader(j) = (%v, %v), want %s", cmd.ID, ok, DiffOpen)
	}
}

func TestRegistryRebindUnbindAndInterruptFallback(t *testing.T) {
	t.Parallel()

	reg, warnings := NewRegistry(Options{
		Rules: []Rule{
			{Key: "ctrl+p", Command: CommandsOpen, Unbind: true},
			{Key: "ctrl+k", Command: CommandsOpen},
			{Command: ModelsOpen, Unbind: true},
			{Command: AppInterrupt, Unbind: true},
		},
	})
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}

	if _, ok := reg.ForKey(Global, "ctrl+p", Context{}); ok {
		t.Fatal("expected ctrl+p to be unbound")
	}
	if cmd, ok := reg.ForKey(Global, "ctrl+k", Context{}); !ok || cmd.ID != CommandsOpen {
		t.Fatalf("ForKey(ctrl+k) = (%v, %v), want %s", cmd.ID, ok, CommandsOpen)
	}
	if got := reg.ShortcutFor(CommandsOpen); got != "ctrl+k" {
		t.Fatalf("ShortcutFor(CommandsOpen) = %q, want ctrl+k", got)
	}
	if _, ok := reg.ForLeader("m", Context{}); ok {
		t.Fatal("expected models.open leader binding to be removed")
	}
	if got := reg.ShortcutFor(ModelsOpen); got != "" {
		t.Fatalf("ShortcutFor(ModelsOpen) = %q, want empty", got)
	}
	if !reg.IsInterruptKey("ctrl+c") {
		t.Fatal("expected ctrl+c interrupt fallback to remain active when app.interrupt is unassigned")
	}

	reboundInterrupt, warnings := NewRegistry(Options{
		Rules: []Rule{
			{Key: "ctrl+c", Command: AppInterrupt, Unbind: true},
			{Key: "ctrl+q", Command: AppInterrupt},
		},
	})
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if !reboundInterrupt.IsInterruptKey("ctrl+q") {
		t.Fatal("expected rebound interrupt key ctrl+q to match")
	}
	if reboundInterrupt.IsInterruptKey("ctrl+c") {
		t.Fatal("expected unbound ctrl+c not to match when app.interrupt is rebound to ctrl+q")
	}
}

func TestRegistryWhenContextFiltering(t *testing.T) {
	t.Parallel()

	reg := DefaultRegistry()
	emptyCtx := Context{ComposerEmpty: true}
	typingCtx := Context{ComposerEmpty: false}

	for _, tc := range []struct {
		scope Scope
		key   string
		want  ID
	}{
		{Composer, "home", ScrollTop},
		{Composer, "end", ScrollBottom},
		{Composer, "ctrl+u", ScrollHalfUp},
		{Composer, "ctrl+d", ScrollHalfDown},
		{Global, "?", HelpOpen},
	} {
		if cmd, ok := reg.ForKey(tc.scope, tc.key, emptyCtx); !ok || cmd.ID != tc.want {
			t.Fatalf("ForKey(%q, empty) = (%v, %v), want %s", tc.key, cmd.ID, ok, tc.want)
		}
		if _, ok := reg.ForKey(tc.scope, tc.key, typingCtx); ok {
			t.Fatalf("ForKey(%q, typing) should not match when composer is non-empty", tc.key)
		}
	}

	if cmd, ok := reg.ForKey(Composer, "ctrl+g", typingCtx); !ok || cmd.ID != ScrollTop {
		t.Fatalf("ctrl+g should scroll top even while typing, got (%v, %v)", cmd.ID, ok)
	}

	custom, warnings := NewRegistry(Options{
		Rules: []Rule{
			{Key: "alt+x", Command: RunStop, When: "runActive && !diffOpen"},
			{Key: "alt+y", Command: DiffOpen, When: "diffOpen || composerEmpty"},
		},
	})
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if _, ok := custom.ForKey(Global, "alt+x", Context{RunActive: false, DiffOpen: false}); ok {
		t.Fatal("alt+x should not match when runActive is false")
	}
	if _, ok := custom.ForKey(Global, "alt+x", Context{RunActive: true, DiffOpen: true}); ok {
		t.Fatal("alt+x should not match when diffOpen is true")
	}
	if cmd, ok := custom.ForKey(Global, "alt+x", Context{RunActive: true, DiffOpen: false}); !ok || cmd.ID != RunStop {
		t.Fatalf("alt+x with runActive && !diffOpen = (%v, %v), want %s", cmd.ID, ok, RunStop)
	}
	if cmd, ok := custom.ForKey(Global, "alt+y", Context{DiffOpen: true, ComposerEmpty: false}); !ok || cmd.ID != DiffOpen {
		t.Fatalf("alt+y with diffOpen = (%v, %v), want %s", cmd.ID, ok, DiffOpen)
	}
	if _, ok := custom.ForKey(Global, "alt+y", Context{DiffOpen: false, ComposerEmpty: false}); ok {
		t.Fatal("alt+y should not match when both diffOpen and composerEmpty are false")
	}
}

func TestRegistryInvalidRulesWarnAndFallback(t *testing.T) {
	t.Parallel()

	reg, warnings := NewRegistry(Options{
		LeaderKey: "bad leader",
		Rules: []Rule{
			{Key: "ctrl+k", Command: ID("does.not.exist")},
			{Key: "not a valid chord", Command: CommandsOpen},
			{Key: "ctrl+l", Command: CommandsOpen, When: "unknownPredicate"},
			{Key: "ctrl+k", Command: CommandsOpen},
		},
	})
	if len(warnings) != 4 {
		t.Fatalf("expected 4 warnings, got %d: %v", len(warnings), warnings)
	}
	if reg.LeaderKey() != LeaderKey {
		t.Fatalf("expected fallback leader key %q, got %q", LeaderKey, reg.LeaderKey())
	}
	if cmd, ok := reg.ForKey(Global, "ctrl+k", Context{}); !ok || cmd.ID != CommandsOpen {
		t.Fatalf("valid rule after invalid rules should still apply, got (%v, %v)", cmd.ID, ok)
	}
	joined := strings.Join(warnings, "\n")
	for _, want := range []string{"invalid leader_key", "does.not.exist", "invalid key", "unknownPredicate"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected warning containing %q, got:\n%s", want, joined)
		}
	}
}

func TestRegistryCtrlEnterSendShortcutOmitsNewlineBinding(t *testing.T) {
	t.Parallel()

	reg, warnings := NewRegistry(Options{SendShortcut: "ctrl+enter"})
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if _, ok := reg.ForKey(Composer, "ctrl+enter", Context{}); ok {
		t.Fatal("ctrl+enter must not bind to input.newline when send_shortcut is ctrl+enter")
	}
	cmd, ok := reg.Command(InputNewline)
	if !ok {
		t.Fatal("expected InputNewline command")
	}
	if slices.Contains(cmd.Keys, "ctrl+enter") {
		t.Fatalf("InputNewline.Keys must not contain ctrl+enter: %v", cmd.Keys)
	}
	if !slices.Contains(cmd.Keys, "shift+enter") || !slices.Contains(cmd.Keys, "ctrl+j") {
		t.Fatalf("InputNewline.Keys should keep other newline keys: %v", cmd.Keys)
	}
	bgCmd, ok := reg.Command(InputBackground)
	if !ok {
		t.Fatal("expected InputBackground command")
	}
	if slices.Contains(bgCmd.Keys, "ctrl+enter") {
		t.Fatalf("InputBackground.Keys must not contain ctrl+enter: %v", bgCmd.Keys)
	}
	if !slices.Contains(bgCmd.Keys, "alt+n") {
		t.Fatalf("InputBackground.Keys should keep alt+n: %v", bgCmd.Keys)
	}
	if got := reg.ShortcutFor(InputBackground); got != "alt+n" {
		t.Fatalf("ShortcutFor(InputBackground) = %q, want alt+n", got)
	}
}

func TestRegistryCanonicalizesModifiersAndAliases(t *testing.T) {
	t.Parallel()

	reg, warnings := NewRegistry(Options{
		LeaderKey: "Shift+Control+A",
		Rules: []Rule{
			{Key: "shift+ctrl+p", Command: CommandsOpen},
			{Key: "Option+Control+Shift+G", Command: StatusOpen},
			{Key: "shift+control+a j", Command: DiffOpen},
		},
	})
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}

	wantLeader := tea.KeyPressMsg{Code: 'a', Mod: tea.ModCtrl | tea.ModShift}.String()
	if reg.LeaderKey() != wantLeader {
		t.Fatalf("LeaderKey() = %q, want %q", reg.LeaderKey(), wantLeader)
	}

	wantCmdKey := tea.KeyPressMsg{Code: 'p', Mod: tea.ModCtrl | tea.ModShift}.String()
	if cmd, ok := reg.ForKey(Global, wantCmdKey, Context{}); !ok || cmd.ID != CommandsOpen {
		t.Fatalf("ForKey(%q) = (%v, %v), want %s", wantCmdKey, cmd.ID, ok, CommandsOpen)
	}

	wantStatusKey := tea.KeyPressMsg{Code: 'g', Mod: tea.ModCtrl | tea.ModAlt | tea.ModShift}.String()
	if cmd, ok := reg.ForKey(Global, wantStatusKey, Context{}); !ok || cmd.ID != StatusOpen {
		t.Fatalf("ForKey(%q) = (%v, %v), want %s", wantStatusKey, cmd.ID, ok, StatusOpen)
	}

	if cmd, ok := reg.ForLeader("j", Context{}); !ok || cmd.ID != DiffOpen {
		t.Fatalf("ForLeader(j) = (%v, %v), want %s", cmd.ID, ok, DiffOpen)
	}
}

func TestRegistryLeaderKeyCollisionWarnsAndStripsShadowedBinding(t *testing.T) {
	t.Parallel()

	reg, warnings := NewRegistry(Options{
		LeaderKey: "ctrl+p",
	})
	if len(warnings) != 1 || !strings.Contains(warnings[0], "commands.open") {
		t.Fatalf("expected leader collision warning for commands.open, got %v", warnings)
	}
	if _, ok := reg.ForKey(Global, "ctrl+p", Context{}); ok {
		t.Fatal("shadowed ctrl+p direct binding should be stripped when leader_key is ctrl+p")
	}
	if got := reg.ShortcutFor(CommandsOpen); got != "" {
		t.Fatalf("ShortcutFor(CommandsOpen) = %q, want empty", got)
	}

	resolved, warnings := NewRegistry(Options{
		LeaderKey: "ctrl+p",
		Rules: []Rule{
			{Key: "ctrl+p", Command: CommandsOpen, Unbind: true},
			{Key: "ctrl+k", Command: CommandsOpen},
		},
	})
	if len(warnings) != 0 {
		t.Fatalf("expected no warning after unbinding conflicting key, got %v", warnings)
	}
	if got := resolved.ShortcutFor(CommandsOpen); got != "ctrl+k" {
		t.Fatalf("ShortcutFor(CommandsOpen) = %q, want ctrl+k", got)
	}

	interruptConflict, warnings := NewRegistry(Options{
		LeaderKey: "ctrl+c",
	})
	if len(warnings) != 1 || !strings.Contains(warnings[0], string(AppInterrupt)) {
		t.Fatalf("expected warning for leader_key conflicting with app.interrupt, got %v", warnings)
	}
	if !interruptConflict.IsInterruptKey("ctrl+c") {
		t.Fatal("app.interrupt must remain active when leader_key conflicts with ctrl+c")
	}
}

func TestRegistryForDiffKeyMatchesOnlyExplicitDiffOpenBindings(t *testing.T) {
	t.Parallel()

	reg, warnings := NewRegistry(Options{
		Rules: []Rule{
			{Key: "q", Command: StatusOpen, When: "diffOpen"},
			{Key: "x", Command: DiffOpen, When: "diffOpen && !runActive"},
			{Key: "j", Command: HelpOpen, When: "!diffOpen"},
		},
	})
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}

	if _, ok := reg.ForDiffKey("ctrl+p", Context{DiffOpen: true}); ok {
		t.Fatal("unconditional global binding must not match ForDiffKey")
	}
	if _, ok := reg.ForDiffKey("j", Context{DiffOpen: true}); ok {
		t.Fatal("!diffOpen binding must not match ForDiffKey")
	}
	if _, ok := reg.ForDiffKey("q", Context{DiffOpen: false}); ok {
		t.Fatal("ForDiffKey must not match when DiffOpen is false")
	}
	if cmd, ok := reg.ForDiffKey("q", Context{DiffOpen: true}); !ok || cmd.ID != StatusOpen {
		t.Fatalf("ForDiffKey(q) = (%v, %v), want %s", cmd.ID, ok, StatusOpen)
	}
	if cmd, ok := reg.ForDiffKey("x", Context{DiffOpen: true, RunActive: false}); !ok || cmd.ID != DiffOpen {
		t.Fatalf("ForDiffKey(x, idle) = (%v, %v), want %s", cmd.ID, ok, DiffOpen)
	}
	if _, ok := reg.ForDiffKey("x", Context{DiffOpen: true, RunActive: true}); ok {
		t.Fatal("ForDiffKey(x, runActive) should not match when runActive is true")
	}
}

func TestValidateSelectActionsRejectsCollisionsAndAcceptsSharedVerbs(t *testing.T) {
	t.Parallel()

	for _, key := range ReservedReadlineKeys() {
		if !IsReservedReadlineKey(key) {
			t.Fatalf("expected %q to be reported as a reserved readline key", key)
		}
		problems := ValidateSelectActions("TestPicker", []string{key})
		if len(problems) == 0 {
			t.Fatalf("expected ValidateSelectActions to reject reserved readline key %q", key)
		}
	}

	for _, key := range ReservedSelectNavKeys() {
		if !IsReservedSelectNavKey(key) {
			t.Fatalf("expected %q to be reported as a reserved picker navigation key", key)
		}
		problems := ValidateSelectActions("TestPicker", []string{key})
		if len(problems) == 0 {
			t.Fatalf("expected ValidateSelectActions to reject picker navigation key %q", key)
		}
	}

	if problems := ValidateSelectActions("TestPicker", []string{"t"}); len(problems) == 0 {
		t.Fatal("expected ValidateSelectActions to reject plain single-character key")
	}

	if problems := ValidateSelectActions("TestPicker", []string{DialogRefresh, DialogRefresh}); len(problems) == 0 {
		t.Fatal("expected ValidateSelectActions to reject duplicate action keys")
	}

	shared := []string{
		DialogCancel,
		DialogRefresh,
		DialogDoctor,
		DialogConnect,
		DialogResume,
		DialogMoveUp,
		DialogMoveDown,
	}
	if problems := ValidateSelectActions("SharedVerbs", shared); len(problems) != 0 {
		t.Fatalf("expected shared dialog verb keys to pass validation, got: %v", problems)
	}
}

func TestShortcutAndDisplayBindingsShowDirectKeysBeforeLeader(t *testing.T) {
	t.Parallel()

	reg := DefaultRegistry()
	for _, tc := range []struct {
		id           ID
		wantShortcut string
		wantDisplay  []string
	}{
		{ThreadWaiting, "alt+w, ctrl+x w", []string{"alt+w", "ctrl+x w"}},
		{ComposerEditor, "alt+e, ctrl+x v", []string{"alt+e", "ctrl+x v"}},
		{TranscriptToggleBlock, "alt+o, ctrl+x o", []string{"alt+o", "ctrl+x o"}},
		{ThreadsOpen, "ctrl+o, ctrl+x l", []string{"ctrl+o", "ctrl+x l"}},
		{ThreadNew, "ctrl+x n", []string{"ctrl+x n"}},
		{ThreadNext, "ctrl+tab, alt+.", []string{"ctrl+tab", "alt+."}},
	} {
		cmd, ok := reg.Command(tc.id)
		if !ok {
			t.Fatalf("Command(%s) not found", tc.id)
		}
		if got := cmd.Shortcut(); got != tc.wantShortcut {
			t.Fatalf("Command(%s).Shortcut() = %q, want %q", tc.id, got, tc.wantShortcut)
		}
		if got := reg.DisplayBindings(cmd); !slices.Equal(got, tc.wantDisplay) {
			t.Fatalf("DisplayBindings(%s) = %v, want %v", tc.id, got, tc.wantDisplay)
		}
	}
}

func TestSwitcherConsolidationAndLegacyCommandIDs(t *testing.T) {
	t.Parallel()

	reg := DefaultRegistry()
	for _, slash := range []string{"threads", "sessions", "open", "search"} {
		cmd, ok := reg.ForSlash(slash)
		if !ok || cmd.ID != ThreadsOpen {
			t.Fatalf("ForSlash(%q) = (%v, %v), want %s", slash, cmd.ID, ok, ThreadsOpen)
		}
	}

	custom, warnings := NewRegistry(Options{
		Rules: []Rule{
			{Key: "ctrl+o", Command: OpenProject, Unbind: true},
			{Key: "alt+p", Command: OpenProject},
		},
	})
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if _, ok := custom.ForKey(Global, "ctrl+o", Context{}); ok {
		t.Fatal("expected ctrl+o to be unbound via open.open alias")
	}
	if cmd, ok := custom.ForKey(Global, "alt+p", Context{}); !ok || cmd.ID != ThreadsOpen {
		t.Fatalf("ForKey(alt+p) = (%v, %v), want %s", cmd.ID, ok, ThreadsOpen)
	}
	if got := custom.ShortcutFor(OpenProject); got != "alt+p" {
		t.Fatalf("ShortcutFor(OpenProject) = %q, want alt+p", got)
	}
}
