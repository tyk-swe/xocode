package keymap

import (
	"slices"
	"strings"
	"testing"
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
}
