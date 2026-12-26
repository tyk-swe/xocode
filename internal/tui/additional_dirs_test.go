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
