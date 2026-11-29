package composer_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/tui/composer"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

func newModel() composer.Model {
	return composer.New(ui.Dark()).Resize(60, 6)
}

func typeText(m composer.Model, text string) composer.Model {
	for _, r := range text {
		m, _ = m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	return m
}

func workspace(t *testing.T, files ...string) string {
	t.Helper()
	root := t.TempDir()
	for _, file := range files {
		path := filepath.Join(root, file)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func rooted(m composer.Model, root string) composer.Model {
	m, scan := m.SetRoot(root)
	if scan != nil {
		m, _ = m.Update(scan())
	}
	return m
}

func TestMentionCompletesAtTheCursorAndKeepsTheRestOfThePrompt(t *testing.T) {
	root := workspace(t, "internal/router.go", "node_modules/router.js", ".git/router")
	m := typeText(rooted(newModel(), root), "check @rout please")
	for range len(" please") {
		m, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyLeft})
	}

	popup := ansi.Strip(strings.Join(m.Popup(60, m.PopupHeight(10)), "\n"))
	if !strings.Contains(popup, "internal/router.go") || strings.Contains(popup, "node_modules") || strings.Contains(popup, ".git") {
		t.Fatalf("expected only project files, got:\n%s", popup)
	}
	m, command := m.Accept()
	m = typeText(m, "now ")
	if command != "" || m.Value() != "check @internal/router.go now  please" {
		t.Fatalf("got command %q and prompt %q", command, m.Value())
	}
}

func TestFilesFromAPreviousWorkspaceAreIgnored(t *testing.T) {
	m, staleScan := newModel().SetRoot(workspace(t, "stale.go"))
	m = rooted(m, workspace(t, "fresh.go"))
	m, _ = m.Update(staleScan())
	m = typeText(m, "@")

	popup := ansi.Strip(strings.Join(m.Popup(60, m.PopupHeight(10)), "\n"))
	if !strings.Contains(popup, "fresh.go") || strings.Contains(popup, "stale.go") {
		t.Fatalf("expected files of the current workspace only, got:\n%s", popup)
	}
}

func TestSlashCompletionRunsCommandsThatNeedNoArguments(t *testing.T) {
	m, command := typeText(newModel(), "/hel").Accept()
	if command != "/help" || m.Value() != "" {
		t.Fatalf("got command %q and prompt %q", command, m.Value())
	}

	m, command = typeText(newModel(), "/stee").Accept()
	if command != "" || m.Value() != "/steer " {
		t.Fatalf("a command needing arguments must wait for them, got command %q and prompt %q", command, m.Value())
	}

	dismissed := typeText(newModel(), "/hel").Dismiss()
	if dismissed.Completing() || dismissed.Value() != "/hel" {
		t.Fatalf("dismissing must close the popup and keep the text, got %q", dismissed.Value())
	}
}

func TestRecallWalksHistoryOnlyFromAnEmptyPrompt(t *testing.T) {
	m := newModel().Record("first").Record("second").Record("/help")

	m, ok := m.Recall(-1)
	if !ok || m.Value() != "second" {
		t.Fatalf("got %q", m.Value())
	}
	m, _ = m.Recall(-1)
	if m.Value() != "first" {
		t.Fatalf("got %q", m.Value())
	}
	m, _ = m.Recall(1)
	m, _ = m.Recall(1)
	if m.Value() != "" {
		t.Fatalf("expected the empty prompt past the newest entry, got %q", m.Value())
	}
	if draft, ok := typeText(m, "draft").Recall(-1); ok || draft.Value() != "draft" {
		t.Fatalf("history must not replace a draft, got %q", draft.Value())
	}
}

func TestStashRestoresTheDraft(t *testing.T) {
	m, _ := typeText(newModel(), "keep me").Stash()
	if m.Value() != "" {
		t.Fatalf("got %q", m.Value())
	}
	m, _ = m.Stash()
	if m.Value() != "keep me" {
		t.Fatalf("got %q", m.Value())
	}
}

func TestBoxGrowsWithThePromptUpToTheLimit(t *testing.T) {
	meta := composer.Meta{Mode: "Build", Model: "model-a"}
	m := newModel().Resize(60, 3)
	empty := len(m.Box(60, false, meta).Lines)
	two := len(m.SetValue("a\nb").Box(60, false, meta).Lines)
	many := len(m.SetValue(strings.Repeat("line\n", 20)).Box(60, false, meta).Lines)
	if two != empty+1 || many != empty+2 {
		t.Fatalf("got heights empty=%d two=%d many=%d", empty, two, many)
	}
}
