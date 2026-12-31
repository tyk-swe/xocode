package tui

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/tui/composer"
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

func TestAdditionalDirsDraftModeCommandsChromeAndThreadCreation(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	primary := t.TempDir()
	extraA := filepath.Join(t.TempDir(), "backend")
	extraB := filepath.Join(t.TempDir(), "shared")
	for _, dir := range []string{extraA, extraB} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	if err := os.WriteFile(filepath.Join(extraA, "api.go"), []byte("package backend\n"), 0o644); err != nil {
		t.Fatalf("write api.go: %v", err)
	}
	canonA, err := filepath.EvalSymlinks(extraA)
	if err != nil {
		t.Fatalf("eval extraA: %v", err)
	}
	canonB, err := filepath.EvalSymlinks(extraB)
	if err != nil {
		t.Fatalf("eval extraB: %v", err)
	}
	for i := range fb.projects {
		fb.projects[i].WorkspaceRoot = primary
	}

	m := bootModel(t, fb, 140, 40)
	var cmd = m.enterDraftMode()
	m = runCmd(t, m, cmd)

	baselineLoc := ansi.Strip(m.draftLocation(100))
	if strings.Contains(baselineLoc, "dir") {
		t.Fatalf("expected no dir badge with zero attached dirs, got %q", baselineLoc)
	}
	if m.composerMeta().AdditionalDirs != 0 {
		t.Fatalf("expected 0 AdditionalDirs in composerMeta, got %d", m.composerMeta().AdditionalDirs)
	}

	sc, _ := ParseSlashCommand("/add-dir " + extraA)
	m, cmd = m.executeSlashCommand(sc)
	m = runCmd(t, m, cmd)
	if !slices.Equal(m.draft.AdditionalDirs, []string{canonA}) {
		t.Fatalf("expected draft.AdditionalDirs [%q], got %v", canonA, m.draft.AdditionalDirs)
	}
	if loc := ansi.Strip(m.draftLocation(100)); !strings.Contains(loc, "+1 dir") {
		t.Fatalf("expected '+1 dir' in draftLocation, got %q", loc)
	}
	if m.composerMeta().AdditionalDirs != 1 {
		t.Fatalf("expected 1 AdditionalDirs in composerMeta, got %d", m.composerMeta().AdditionalDirs)
	}

	m = typeText(t, m, "@backend/api")
	popup := ansi.Strip(strings.Join(m.composer.Popup(80, m.composer.PopupHeight(10)), "\n"))
	if !strings.Contains(popup, "backend/api.go") {
		t.Fatalf("expected composer completion to refresh in draft mode, got:\n%s", popup)
	}
	m.composer = m.composer.Reset()

	sc, _ = ParseSlashCommand("/dirs")
	m, _ = m.executeSlashCommand(sc)
	if len(m.dialogs) == 0 {
		t.Fatal("expected /dirs in draft mode to open dialog")
	}
	if body := strings.Join(m.dirsBody(100), "\n"); !strings.Contains(body, canonA) {
		t.Fatalf("expected %q in /dirs body, got:\n%s", canonA, body)
	}
	m = m.popDialog()

	sc, _ = ParseSlashCommand("/add-dir " + extraB)
	m, cmd = m.executeSlashCommand(sc)
	m = runCmd(t, m, cmd)
	if !slices.Equal(m.draft.AdditionalDirs, []string{canonA, canonB}) {
		t.Fatalf("expected draft.AdditionalDirs [%q %q], got %v", canonA, canonB, m.draft.AdditionalDirs)
	}
	if loc := ansi.Strip(m.draftLocation(100)); !strings.Contains(loc, "+2 dirs") {
		t.Fatalf("expected '+2 dirs' in draftLocation, got %q", loc)
	}
	if details := ansi.Strip(strings.Join(m.composer.Box(120, false, m.composerMeta()).Lines, "\n")); !strings.Contains(details, "+2 dirs") {
		t.Fatalf("expected '+2 dirs' in composer details, got:\n%s", details)
	}

	sc, _ = ParseSlashCommand("/dirs remove " + extraA)
	m, cmd = m.executeSlashCommand(sc)
	m = runCmd(t, m, cmd)
	if !slices.Equal(m.draft.AdditionalDirs, []string{canonB}) {
		t.Fatalf("expected draft.AdditionalDirs [%q] after remove, got %v", canonB, m.draft.AdditionalDirs)
	}
	if loc := ansi.Strip(m.draftLocation(100)); !strings.Contains(loc, "+1 dir") {
		t.Fatalf("expected '+1 dir' in draftLocation after remove, got %q", loc)
	}

	m, cmd = m.submitDraftThread(composer.Plain("hello from draft"), false)
	m = runCmd(t, m, cmd)
	if m.draftMode {
		t.Fatal("expected draft submission to enter active thread")
	}
	if !slices.Equal(m.activeAdditionalDirs(), []string{canonB}) {
		t.Fatalf("expected created thread to preserve AdditionalDirs [%q], got %v", canonB, m.activeAdditionalDirs())
	}
	if header := ansi.Strip(m.threadHeader(120)); !strings.Contains(header, "+1 dir") {
		t.Fatalf("expected '+1 dir' in threadHeader, got %q", header)
	}
	if details := ansi.Strip(strings.Join(m.composer.Box(120, false, m.composerMeta()).Lines, "\n")); !strings.Contains(details, "+1 dir") {
		t.Fatalf("expected '+1 dir' in active thread composer details, got:\n%s", details)
	}
}

func TestDoctorTriageDraftShowsAttachedBundleDirAndAllowsDirsInspection(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	bundleDir := filepath.Join(t.TempDir(), "triage-bundle")
	if err := os.MkdirAll(bundleDir, 0o755); err != nil {
		t.Fatalf("mkdir bundleDir: %v", err)
	}

	m := bootModel(t, fb, 140, 40)
	m, cmd := m.applyTriagePrepared(triagePreparedMsg{
		bundle: TriageBundle{
			Dir:    bundleDir,
			Prompt: "Inspect diagnostics",
		},
	})
	m = runCmd(t, m, cmd)

	if loc := ansi.Strip(m.draftLocation(100)); !strings.Contains(loc, "Private scratch directory · +1 dir") {
		t.Fatalf("expected scratch draft location to show '+1 dir', got %q", loc)
	}
	if details := ansi.Strip(strings.Join(m.composer.Box(120, false, m.composerMeta()).Lines, "\n")); !strings.Contains(details, "+1 dir") {
		t.Fatalf("expected composer details to show '+1 dir' for doctor triage draft, got:\n%s", details)
	}

	sc, _ := ParseSlashCommand("/dirs")
	m, _ = m.executeSlashCommand(sc)
	if len(m.dialogs) == 0 {
		t.Fatal("expected /dirs to open dialog in doctor triage draft")
	}
	if body := strings.Join(m.dirsBody(100), "\n"); !strings.Contains(body, bundleDir) {
		t.Fatalf("expected triage bundle dir %q in /dirs body, got:\n%s", bundleDir, body)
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
