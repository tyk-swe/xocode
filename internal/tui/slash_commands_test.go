package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/prompt"
)

func TestCustomSlashCommandsAutocompletePaletteAndExecution(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.slashCommands = prompt.SlashCommandCatalog{
		Commands: []prompt.SlashCommand{
			{
				Name:         "review",
				Description:  "Review a pull request",
				ArgumentHint: "<pr>",
				ExpectsArgs:  true,
				Scope:        prompt.SlashCommandScopeProject,
			},
			{
				Name:        "git:commit",
				Description: "Draft a commit message",
				ExpectsArgs: false,
				Scope:       prompt.SlashCommandScopeProject,
			},
		},
		Diagnostics: []prompt.SlashCommandDiagnostic{
			{
				Path:    "/repo/.xocode/commands/help.md",
				Command: "help",
				Message: "skipped /help (/repo/.xocode/commands/help.md): shadows built-in command",
			},
		},
	}

	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	if !strings.Contains(m.toastText, "shadows built-in command") {
		t.Fatalf("expected diagnostic warning toast, got %q", m.toastText)
	}

	m = typeText(t, m, "/rev")
	screen := ansi.Strip(m.View().Content)
	if !strings.Contains(screen, "/review <pr>") || !strings.Contains(screen, "Review a pull request") {
		t.Fatalf("expected /review <pr> with description in slash popup, got:\n%s", screen)
	}

	m = sendKey(t, m, press(tea.KeyEnter))
	if got := m.composer.Value(); got != "/review " {
		t.Fatalf("expected selecting /review to insert '/review ', got %q", got)
	}
	if len(fb.sentMessages) != 0 {
		t.Fatalf("expected /review with expected args not to dispatch immediately, got %+v", fb.sentMessages)
	}

	m = typeText(t, m, "42")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.sentMessages) != 1 || fb.sentMessages[0].Text != "/review 42" {
		t.Fatalf("expected dispatched message '/review 42', got %+v", fb.sentMessages)
	}

	m = typeText(t, m, "/git:")
	nestedScreen := ansi.Strip(m.View().Content)
	if !strings.Contains(nestedScreen, "/git:commit") || !strings.Contains(nestedScreen, "Draft a commit message") {
		t.Fatalf("expected /git:commit in slash popup, got:\n%s", nestedScreen)
	}
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.sentMessages) != 2 || fb.sentMessages[1].Text != "/git:commit" {
		t.Fatalf("expected /git:commit without expected args to dispatch immediately, got %+v", fb.sentMessages)
	}

	m = typeText(t, m, "save this thought")
	m = sendKey(t, m, press('p', tea.ModCtrl))
	m = typeText(t, m, "Review a pull")
	paletteView := ansi.Strip(m.View().Content)
	if !strings.Contains(paletteView, "Custom") || !strings.Contains(paletteView, "Review a pull request") {
		t.Fatalf("expected Custom category and command in Ctrl+P palette, got:\n%s", paletteView)
	}
	m = sendKey(t, m, press(tea.KeyEnter))
	assertScreen(t, m, []string{"Draft stashed", "ctrl+s"}, nil)
	m = sendKey(t, typeText(t, m, "43"), press(tea.KeyEnter))
	m = sendKey(t, m, press('s', tea.ModCtrl))
	if m.composer.Value() != "save this thought" || len(fb.sentMessages) != 3 || fb.sentMessages[2].Text != "/review 43" {
		t.Fatalf("custom command lost the prompt or sent the wrong message: %q, %+v", m.composer.Value(), fb.sentMessages)
	}
	m = sendKey(t, m, press('c', tea.ModCtrl))

	m = typeText(t, m, "/help")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(m.dialogs) == 0 || !strings.Contains(ansi.Strip(m.View().Content), "Help") {
		t.Fatalf("expected /help to open built-in help dialog")
	}
	if len(fb.sentMessages) != 3 {
		t.Fatalf("expected /help not to dispatch as a user message, got %+v", fb.sentMessages)
	}
}
