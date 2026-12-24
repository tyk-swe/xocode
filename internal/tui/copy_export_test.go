package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/clipboard"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
)

func testCopyExportModel(t *testing.T, workdir string, writer func(context.Context, string) error) (Model, *fakeBackend) {
	t.Helper()
	fb := newFakeBackend()
	fb.projects[0].WorkspaceRoot = workdir
	fb.threads["thr_1"].Thread.WorktreePath = workdir

	run1 := domain.RunID("run_1")
	fb.threads["thr_1"].TurnItems = []domain.TurnItem{
		{
			ID:     "item_u1",
			RunID:  &run1,
			Type:   domain.TurnItemUserMessage,
			Text:   "Summarize the parser change",
			Status: domain.TurnItemStatusCompleted,
		},
		{
			ID:     "item_r1",
			RunID:  &run1,
			Type:   domain.TurnItemReasoning,
			Title:  "Check AST",
			Text:   "Reviewing parser tokens.",
			Status: domain.TurnItemStatusCompleted,
		},
		{
			ID:     "item_a1",
			RunID:  &run1,
			Type:   domain.TurnItemAssistantMessage,
			Text:   "First assistant reply",
			Status: domain.TurnItemStatusCompleted,
		},
		{
			ID:       "item_p1",
			RunID:    &run1,
			Type:     domain.TurnItemProposedPlan,
			Title:    "Migration Plan",
			Markdown: "1. Add helper\n2. Run tests",
			Status:   domain.TurnItemStatusCompleted,
		},
		{
			ID:     "item_a2",
			RunID:  &run1,
			Type:   domain.TurnItemAssistantMessage,
			Text:   "\x1b[32mLatest **Markdown** reply\x1b[0m\n- item one",
			Status: domain.TurnItemStatusCompleted,
		},
	}

	m := NewModel(fb, WithInitialThread("thr_1"), WithClipboardWriter(writer))
	m = runCmd(t, m, m.Init())
	return m, fb
}

func runSlash(t *testing.T, m Model, input string) Model {
	t.Helper()
	sc, ok := ParseSlashCommand(input)
	if !ok {
		t.Fatalf("ParseSlashCommand(%q) returned false", input)
	}
	next, cmd := m.executeSlashCommand(sc)
	return runCmd(t, next, cmd)
}

func TestCopyAndExportEnabledOnlyWithActiveThreadProjection(t *testing.T) {
	fb := newFakeBackend()
	m := NewModel(fb)

	for _, id := range []keymap.ID{keymap.MessageCopy, keymap.TranscriptCopy, keymap.ThreadExport} {
		if m.enabled(id) {
			t.Errorf("expected %s to be disabled without an active thread", id)
		}
	}

	m.activeThreadID = "thr_1"
	for _, id := range []keymap.ID{keymap.MessageCopy, keymap.TranscriptCopy, keymap.ThreadExport} {
		if m.enabled(id) {
			t.Errorf("expected %s to be disabled without activeProj", id)
		}
	}

	m.activeProj = fb.threads["thr_1"]
	for _, id := range []keymap.ID{keymap.MessageCopy, keymap.TranscriptCopy, keymap.ThreadExport} {
		if !m.enabled(id) {
			t.Errorf("expected %s to be enabled with activeThreadID and activeProj", id)
		}
	}
}

func TestSlashCopyLatestReplyAndFallbackToast(t *testing.T) {
	var copied string
	m, _ := testCopyExportModel(t, t.TempDir(), func(_ context.Context, text string) error {
		copied = text
		return nil
	})

	m = runSlash(t, m, "/copy")
	want := "Latest **Markdown** reply\n- item one"
	if copied != want {
		t.Fatalf("copied = %q, want %q", copied, want)
	}
	if m.toastLevel != toastSuccess || !strings.Contains(m.toastText, "Copied reply") {
		t.Fatalf("toast = (%v, %q), want success toast", m.toastLevel, m.toastText)
	}

	mHostMissing, _ := testCopyExportModel(t, t.TempDir(), func(context.Context, string) error {
		return clipboard.ErrUnavailable
	})
	mHostMissing = runSlash(t, mHostMissing, "/copy")
	if mHostMissing.toastLevel != toastSuccess || !strings.Contains(mHostMissing.toastText, "terminal clipboard") {
		t.Fatalf("toast = (%v, %q), want terminal clipboard success toast", mHostMissing.toastLevel, mHostMissing.toastText)
	}
}

func TestSlashCopyWithoutAssistantReplyShowsErrorToast(t *testing.T) {
	m, _ := testCopyExportModel(t, t.TempDir(), func(context.Context, string) error {
		t.Fatal("clipboard writer must not be called when there is no assistant reply")
		return nil
	})
	run1 := domain.RunID("run_1")
	m.activeProj.TurnItems = []domain.TurnItem{
		{ID: "u1", RunID: &run1, Type: domain.TurnItemUserMessage, Text: "Hello", Status: domain.TurnItemStatusCompleted},
	}
	m.activeProj.Messages = nil
	m.activeProj.Plans = nil

	m = runSlash(t, m, "/copy")
	if m.toastLevel != toastError || !strings.Contains(m.toastText, "No assistant reply") {
		t.Fatalf("toast = (%v, %q), want error toast about missing reply", m.toastLevel, m.toastText)
	}
}

func TestSlashCopyAllAndPick(t *testing.T) {
	var copied string
	m, _ := testCopyExportModel(t, t.TempDir(), func(_ context.Context, text string) error {
		copied = text
		return nil
	})

	m = runSlash(t, m, "/copy all")
	if !strings.Contains(copied, "# Implement TUI") || !strings.Contains(copied, "## User\n\nSummarize the parser change") || !strings.Contains(copied, "Latest **Markdown** reply") {
		t.Fatalf("unexpected transcript copied:\n%s", copied)
	}
	if m.toastLevel != toastSuccess || !strings.Contains(m.toastText, "Copied transcript") {
		t.Fatalf("toast = (%v, %q), want transcript success toast", m.toastLevel, m.toastText)
	}

	copied = ""
	m = runSlash(t, m, "/copy pick")
	if len(m.dialogs) != 1 {
		t.Fatalf("expected copy picker dialog to open, got %d dialogs", len(m.dialogs))
	}
	// Move down once from the latest reply to the plan item, then select it.
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))
	if copied != "1. Add helper\n2. Run tests" {
		t.Fatalf("picked copied = %q, want plan markdown", copied)
	}
	if m.toastLevel != toastSuccess || !strings.Contains(m.toastText, "Copied plan") {
		t.Fatalf("toast = (%v, %q), want plan success toast", m.toastLevel, m.toastText)
	}
}

func TestSlashExportDirectAndDialogWithOverwriteGuard(t *testing.T) {
	dir := t.TempDir()
	m, _ := testCopyExportModel(t, dir, func(context.Context, string) error { return nil })

	m = runSlash(t, m, "/export ./notes.md")
	directPath := filepath.Join(dir, "notes.md")
	data, err := os.ReadFile(directPath)
	if err != nil {
		t.Fatalf("read direct export: %v", err)
	}
	if !strings.Contains(string(data), "# Implement TUI") || !strings.Contains(string(data), "Latest **Markdown** reply") {
		t.Fatalf("unexpected direct export content:\n%s", string(data))
	}
	if m.toastLevel != toastSuccess || !strings.Contains(m.toastText, directPath) {
		t.Fatalf("toast = (%v, %q), want export success toast", m.toastLevel, m.toastText)
	}

	// Open prefilled export dialog and submit to create default file.
	m = runSlash(t, m, "/export")
	if len(m.dialogs) != 1 {
		t.Fatalf("expected export form dialog, got %d dialogs", len(m.dialogs))
	}
	m = sendKey(t, m, press(tea.KeyEnter))
	defaultPath := filepath.Join(dir, "implement-tui.md")
	if _, err := os.Stat(defaultPath); err != nil {
		t.Fatalf("expected default export file %s: %v", defaultPath, err)
	}

	// Running /export again and submitting the same path must ask before overwriting.
	if err := os.WriteFile(defaultPath, []byte("sentinel"), 0o644); err != nil {
		t.Fatalf("write sentinel: %v", err)
	}
	m = runSlash(t, m, "/export")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(m.dialogs) != 1 {
		t.Fatalf("expected overwrite confirmation dialog, got %d dialogs", len(m.dialogs))
	}
	gotBeforeConfirm, _ := os.ReadFile(defaultPath)
	if string(gotBeforeConfirm) != "sentinel" {
		t.Fatalf("file was overwritten before confirmation: %q", string(gotBeforeConfirm))
	}

	// Confirm overwrite (second item in dialog).
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))
	gotAfterConfirm, _ := os.ReadFile(defaultPath)
	if !strings.Contains(string(gotAfterConfirm), "# Implement TUI") {
		t.Fatalf("expected file to be overwritten after confirmation, got %q", string(gotAfterConfirm))
	}

	// Writing to an invalid path shows an error toast.
	badPath := filepath.Join(dir, "missing-dir", "out.md")
	m = runSlash(t, m, "/export "+badPath)
	if m.toastLevel != toastError || !strings.Contains(m.toastText, "Export failed") {
		t.Fatalf("toast = (%v, %q), want export failure toast", m.toastLevel, m.toastText)
	}
}
