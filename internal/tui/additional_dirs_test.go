package tui

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/tui/keymap"
)

func TestAdditionalDirsSlashCommands(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	primary := t.TempDir()
	extra := filepath.Join(t.TempDir(), "shared-lib")
	if err := os.MkdirAll(extra, 0o755); err != nil {
		t.Fatalf("mkdir extra: %v", err)
	}
	if err := os.WriteFile(filepath.Join(extra, "util.go"), []byte("package shared\n"), 0o644); err != nil {
		t.Fatalf("write util.go: %v", err)
	}
	canonExtra, err := filepath.EvalSymlinks(extra)
	if err != nil {
		t.Fatalf("eval symlinks: %v", err)
	}

	for i := range fb.projects {
		fb.projects[i].WorkspaceRoot = primary
	}
	m := bootModel(t, fb, 140, 40)

	if cmd, ok := keymap.ForSlash("add-dir"); !ok || cmd.ID != keymap.ThreadAddDir {
		t.Fatalf("expected /add-dir in keymap, got %+v (ok=%v)", cmd, ok)
	}
	if cmd, ok := keymap.ForSlash("dirs"); !ok || cmd.ID != keymap.ThreadDirs {
		t.Fatalf("expected /dirs in keymap, got %+v (ok=%v)", cmd, ok)
	}

	sc, ok := ParseSlashCommand("/add-dir " + extra)
	if !ok {
		t.Fatalf("expected /add-dir to parse as slash command")
	}
	m, cmd := m.executeSlashCommand(sc)
	if cmd == nil {
		t.Fatalf("expected dispatch cmd for /add-dir")
	}
	m = runCmd(t, m, cmd)

	if !slices.Equal(m.activeAdditionalDirs(), []string{canonExtra}) {
		t.Fatalf("expected AdditionalDirs [%q], got %v", canonExtra, m.activeAdditionalDirs())
	}

	sc, _ = ParseSlashCommand("/dirs")
	m, _ = m.executeSlashCommand(sc)
	if len(m.dialogs) == 0 {
		t.Fatalf("expected /dirs to open attached directories dialog")
	}
	body := strings.Join(m.dirsBody(100), "\n")
	if !strings.Contains(body, canonExtra) {
		t.Fatalf("expected attached directory %q in /dirs body, got:\n%s", canonExtra, body)
	}
	m = m.popDialog()

	sc, _ = ParseSlashCommand("/add-dir " + filepath.Join(primary, "missing-dir"))
	m, _ = m.executeSlashCommand(sc)
	if !slices.Equal(m.activeAdditionalDirs(), []string{canonExtra}) {
		t.Fatalf("invalid /add-dir must not mutate AdditionalDirs, got %v", m.activeAdditionalDirs())
	}

	sc, _ = ParseSlashCommand("/dirs remove " + extra)
	m, cmd = m.executeSlashCommand(sc)
	if cmd == nil {
		t.Fatalf("expected dispatch cmd for /dirs remove")
	}
	m = runCmd(t, m, cmd)
	if len(m.activeAdditionalDirs()) != 0 {
		t.Fatalf("expected AdditionalDirs empty after /dirs remove, got %v", m.activeAdditionalDirs())
	}
}

func TestAdditionalDirsSlashCommandsInDraftMode(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	primary := t.TempDir()
	extra := filepath.Join(t.TempDir(), "shared-lib")
	if err := os.MkdirAll(extra, 0o755); err != nil {
		t.Fatalf("mkdir extra: %v", err)
	}
	if err := os.WriteFile(filepath.Join(extra, "util.go"), []byte("package shared\n"), 0o644); err != nil {
		t.Fatalf("write util.go: %v", err)
	}
	canonExtra, err := filepath.EvalSymlinks(extra)
	if err != nil {
		t.Fatalf("eval symlinks: %v", err)
	}

	for i := range fb.projects {
		fb.projects[i].WorkspaceRoot = primary
	}
	m := bootModel(t, fb, 140, 40)
	var cmd = m.enterDraftMode()
	m = runCmd(t, m, cmd)
	if !m.draftMode || m.activeThreadID != "" {
		t.Fatalf("expected draft mode without active thread, got draftMode=%v activeThreadID=%q", m.draftMode, m.activeThreadID)
	}
	if !m.enabled(keymap.ThreadAddDir) || !m.enabled(keymap.ThreadDirs) {
		t.Fatalf("expected /add-dir and /dirs to be enabled in draft mode")
	}

	sc, _ := ParseSlashCommand("/add-dir " + extra)
	m, cmd = m.executeSlashCommand(sc)
	if !slices.Equal(m.draft.AdditionalDirs, []string{canonExtra}) {
		t.Fatalf("expected draft AdditionalDirs [%q], got %v", canonExtra, m.draft.AdditionalDirs)
	}
	m = runCmd(t, m, cmd)

	m.composer = m.composer.SetValue("@shared-lib/util")
	popup := strings.Join(m.composer.Popup(80, m.composer.PopupHeight(10)), "\n")
	if !strings.Contains(popup, "shared-lib/util.go") {
		t.Fatalf("expected composer completion to include shared-lib/util.go after draft /add-dir, got:\n%s", popup)
	}

	sc, _ = ParseSlashCommand("/dirs")
	m, _ = m.executeSlashCommand(sc)
	if len(m.dialogs) == 0 {
		t.Fatalf("expected /dirs to open attached directories dialog in draft mode")
	}
	body := strings.Join(m.dirsBody(100), "\n")
	if !strings.Contains(body, canonExtra) {
		t.Fatalf("expected attached directory %q in /dirs body, got:\n%s", canonExtra, body)
	}
	m = m.popDialog()

	sc, _ = ParseSlashCommand("/dirs remove " + extra)
	m, cmd = m.executeSlashCommand(sc)
	if len(m.draft.AdditionalDirs) != 0 {
		t.Fatalf("expected draft AdditionalDirs empty after /dirs remove, got %v", m.draft.AdditionalDirs)
	}
	m = runCmd(t, m, cmd)
	m.composer = m.composer.SetValue("@shared-lib/util")
	popup = strings.Join(m.composer.Popup(80, m.composer.PopupHeight(10)), "\n")
	if strings.Contains(popup, "shared-lib/util.go") {
		t.Fatalf("expected shared-lib/util.go removed from composer completions after /dirs remove, got:\n%s", popup)
	}
}
