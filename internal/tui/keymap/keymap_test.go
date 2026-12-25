package keymap_test

import (
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/tui/keymap"
)

func TestRegistryDefaultPreservesBindings(t *testing.T) {
	t.Parallel()

	reg := keymap.Default()
	if reg.LeaderKey() != "ctrl+x" {
		t.Fatalf("LeaderKey = %q, want ctrl+x", reg.LeaderKey())
	}
	if cmd, ok := reg.ForKey(keymap.Global, "ctrl+p"); !ok || cmd.ID != keymap.CommandsOpen {
		t.Fatalf("ForKey(Global, ctrl+p) = (%+v, %v), want %s", cmd, ok, keymap.CommandsOpen)
	}
	if cmd, ok := reg.ForLeader("l"); !ok || cmd.ID != keymap.ThreadsOpen {
		t.Fatalf("ForLeader(l) = (%+v, %v), want %s", cmd, ok, keymap.ThreadsOpen)
	}
	if cmd, ok := reg.ForSlash("vim"); !ok || cmd.ID != keymap.VimToggle {
		t.Fatalf("ForSlash(vim) = (%+v, %v), want %s", cmd, ok, keymap.VimToggle)
	}
	if got := reg.Shortcut(keymap.ThreadsOpen); got != "ctrl+x l" {
		t.Fatalf("Shortcut(threads.open) = %q, want %q", got, "ctrl+x l")
	}
}

func TestRegistryOverridesLeaderAndActions(t *testing.T) {
	t.Parallel()

	reg, err := keymap.New(keymap.Overrides{
		Leader: "CTRL+A",
		Actions: map[keymap.ID]keymap.BindingOverride{
			keymap.CommandsOpen: {Keys: []string{"ctrl+k"}},
			keymap.ThreadNew:    {Keys: []string{"leader+c"}},
			keymap.HelpOpen:     {Disabled: true},
			keymap.InputStash:   {Keys: []string{"none"}},
			keymap.ComposerEditor: {
				Keys: []string{"<leader>e", "alt+i"},
			},
			keymap.TranscriptExpand: {Disabled: true},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if reg.LeaderKey() != "ctrl+a" {
		t.Fatalf("LeaderKey = %q, want ctrl+a", reg.LeaderKey())
	}
	if _, ok := reg.ForKey(keymap.Global, "ctrl+p"); ok {
		t.Fatal("old ctrl+p binding should no longer match")
	}
	if cmd, ok := reg.ForKey(keymap.Global, "ctrl+k"); !ok || cmd.ID != keymap.CommandsOpen {
		t.Fatalf("ForKey(Global, ctrl+k) = (%+v, %v), want %s", cmd, ok, keymap.CommandsOpen)
	}
	if cmd, ok := reg.ForLeader("c"); !ok || cmd.ID != keymap.ThreadNew {
		t.Fatalf("ForLeader(c) = (%+v, %v), want %s", cmd, ok, keymap.ThreadNew)
	}
	if _, ok := reg.ForLeader("n"); ok {
		t.Fatal("old leader n binding should no longer match")
	}
	if got := reg.Shortcut(keymap.ThreadsOpen); got != "ctrl+a l" {
		t.Fatalf("Shortcut(threads.open) = %q, want %q", got, "ctrl+a l")
	}
	if _, ok := reg.ForKey(keymap.Global, "?"); ok {
		t.Fatal("disabled help.open should not match ?")
	}
	if cmd, ok := reg.ForSlash("help"); !ok || cmd.ID != keymap.HelpOpen {
		t.Fatalf("disabled help.open must keep /help slash command, got (%+v, %v)", cmd, ok)
	}
	if _, ok := reg.ForKey(keymap.Composer, "ctrl+s"); ok {
		t.Fatal("disabled input.stash should not match ctrl+s")
	}
	if cmd, ok := reg.ForLeader("e"); !ok || cmd.ID != keymap.ComposerEditor {
		t.Fatalf("ForLeader(e) = (%+v, %v), want %s", cmd, ok, keymap.ComposerEditor)
	}
	if cmd, ok := reg.ForKey(keymap.Composer, "alt+i"); !ok || cmd.ID != keymap.ComposerEditor {
		t.Fatalf("ForKey(Composer, alt+i) = (%+v, %v), want %s", cmd, ok, keymap.ComposerEditor)
	}
}

func TestRegistryValidationErrors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		overrides keymap.Overrides
		wantErr   string
	}{
		{
			name: "unknown action",
			overrides: keymap.Overrides{
				Actions: map[keymap.ID]keymap.BindingOverride{
					"does.not.exist": {Keys: []string{"ctrl+k"}},
				},
			},
			wantErr: "unknown tui.keybinds action",
		},
		{
			name:      "malformed leader",
			overrides: keymap.Overrides{Leader: "bogus+x"},
			wantErr:   "invalid tui.keybinds.leader",
		},
		{
			name:      "ctrl+c leader rejected",
			overrides: keymap.Overrides{Leader: "ctrl+c"},
			wantErr:   "reserved",
		},
		{
			name: "malformed action key",
			overrides: keymap.Overrides{
				Actions: map[keymap.ID]keymap.BindingOverride{
					keymap.CommandsOpen: {Keys: []string{"ctrl+notakey"}},
				},
			},
			wantErr: "invalid tui.keybinds.commands.open",
		},
		{
			name: "duplicate key in same scope",
			overrides: keymap.Overrides{
				Actions: map[keymap.ID]keymap.BindingOverride{
					keymap.CommandsOpen: {Keys: []string{"ctrl+o"}},
				},
			},
			wantErr: "conflicting tui.keybinds in global scope",
		},
		{
			name: "duplicate leader chord",
			overrides: keymap.Overrides{
				Actions: map[keymap.ID]keymap.BindingOverride{
					keymap.ThreadNew: {Keys: []string{"leader+l"}},
				},
			},
			wantErr: "conflicting tui.keybinds leader chord",
		},
		{
			name:      "leader conflicts with existing binding",
			overrides: keymap.Overrides{Leader: "ctrl+p"},
			wantErr:   "binds leader key",
		},
		{
			name: "ctrl+c cannot be bound to another action",
			overrides: keymap.Overrides{
				Actions: map[keymap.ID]keymap.BindingOverride{
					keymap.CommandsOpen: {Keys: []string{"ctrl+c"}},
				},
			},
			wantErr: "reserved",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := keymap.New(tc.overrides)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestRegistryAllowsReusingDisabledKey(t *testing.T) {
	t.Parallel()

	reg, err := keymap.New(keymap.Overrides{
		Leader: "ctrl+p",
		Actions: map[keymap.ID]keymap.BindingOverride{
			keymap.CommandsOpen: {Keys: []string{"ctrl+k"}},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if reg.LeaderKey() != "ctrl+p" {
		t.Fatalf("LeaderKey = %q, want ctrl+p", reg.LeaderKey())
	}
	if cmd, ok := reg.ForKey(keymap.Global, "ctrl+k"); !ok || cmd.ID != keymap.CommandsOpen {
		t.Fatalf("ForKey(Global, ctrl+k) = (%+v, %v), want %s", cmd, ok, keymap.CommandsOpen)
	}
}
