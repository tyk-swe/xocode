package tui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/clipboard"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
)

func testCopyExportModel(t *testing.T, workdir string, writer func(context.Context, string) error) (Model, *fakeBackend) {
	t.Helper()
	fb := newFakeBackend()
	fb.projects[0].WorkspaceRoot = workdir
	fb.threads["thr_1"].Thread.WorktreePath = workdir
	fb.threads["thr_1"].Subagents = nil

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

func TestSlashExportDialogJSONAndSanitizeToggle(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, "repo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	m, _ := testCopyExportModel(t, dir, func(context.Context, string) error { return nil })
	secret := "sk-proj-1234567890abcdefghijklmnop"
	m.activeProj.TurnItems[0].Text = "Use " + secret + " in " + filepath.Join(home, "repo", "a.go")

	m = runSlash(t, m, "/export")
	if len(m.dialogs) != 1 {
		t.Fatalf("expected export form dialog, got %d dialogs", len(m.dialogs))
	}
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyRight))
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyRight))
	m = sendKey(t, m, press(tea.KeyEnter))

	jsonPath := filepath.Join(dir, "implement-tui.json")
	data, err := os.ReadFile(jsonPath)
	if err != nil {
		t.Fatalf("read exported json %s: %v", jsonPath, err)
	}
	if strings.Contains(string(data), secret) || strings.Contains(string(data), filepath.Join(home, "repo")) {
		t.Fatalf("expected sanitized JSON export, got:\n%s", string(data))
	}
	if !strings.Contains(string(data), `"schemaVersion": 1`) || !strings.Contains(string(data), `"sanitized": true`) {
		t.Fatalf("expected portable envelope metadata in:\n%s", string(data))
	}
}

func TestSlashImportDirectFileAndDetectedClaudeSession(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, "work", "demo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir demo: %v", err)
	}

	encoded := strings.NewReplacer("/", "-", "\\", "-", ":", "-").Replace(dir)
	claudeDir := filepath.Join(home, ".claude", "projects", encoded)
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatalf("mkdir claude dir: %v", err)
	}
	claudeFile := filepath.Join(claudeDir, "chat1.jsonl")
	claudePayload := `{"type":"summary","summary":"Detected Claude Chat","sessionId":"cs-1"}` + "\n" +
		`{"type":"user","sessionId":"cs-1","message":{"role":"user","content":"Hello from Claude"}}` + "\n"
	if err := os.WriteFile(claudeFile, []byte(claudePayload), 0o644); err != nil {
		t.Fatalf("write claude file: %v", err)
	}

	m, fb := testCopyExportModel(t, dir, func(context.Context, string) error { return nil })

	jsonFile := filepath.Join(dir, "portable.json")
	if err := os.WriteFile(jsonFile, []byte(`{"info":{"id":"oc-1","title":"Local Import"},"messages":[{"info":{"role":"user"},"parts":[{"type":"text","text":"Hi"}]}]}`), 0o644); err != nil {
		t.Fatalf("write json file: %v", err)
	}
	m = runSlash(t, m, "/import "+jsonFile)
	if m.activeThreadID != "thr_import_1" {
		t.Fatalf("activeThreadID = %q, want thr_import_1", m.activeThreadID)
	}
	if len(fb.importInputs) != 1 || fb.importInputs[0].SourceFormat != "auto" {
		t.Fatalf("unexpected import inputs: %+v", fb.importInputs)
	}

	m = runSlash(t, m, "/import")
	if len(m.dialogs) != 1 {
		t.Fatalf("expected import picker dialog, got %d dialogs", len(m.dialogs))
	}
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))
	if m.activeThreadID != "thr_import_2" {
		t.Fatalf("activeThreadID after claude session import = %q, want thr_import_2", m.activeThreadID)
	}
	if len(fb.importInputs) != 2 || fb.importInputs[1].SourceFormat != "claude" {
		t.Fatalf("expected second import to use claude format, got %+v", fb.importInputs)
	}
}

func TestCopyPickIncludesShellToolFailureSubagentAndEditBlocksWhileBareCopyStaysReplyOnly(t *testing.T) {
	var copied string
	m, _ := testCopyExportModel(t, t.TempDir(), func(_ context.Context, text string) error {
		copied = text
		return nil
	})

	run1 := domain.RunID("run_1")
	var shellLines []string
	for i := range 430 {
		shellLines = append(shellLines, fmt.Sprintf("\x1b[32mline %03d\x1b[0m", i))
	}
	exitCode := 1
	m.activeProj.TurnItems = []domain.TurnItem{
		{ID: "u1", RunID: &run1, Type: domain.TurnItemUserMessage, Text: "Run checks", Status: domain.TurnItemStatusCompleted},
		{ID: "a1", RunID: &run1, Type: domain.TurnItemAssistantMessage, Text: "Latest reply body", Status: domain.TurnItemStatusCompleted},
		{ID: "sh1", RunID: &run1, Type: domain.TurnItemCommandExecution, Command: "go test ./...", Output: strings.Join(shellLines, "\n"), ExitCode: &exitCode, Status: domain.TurnItemStatusFailed},
		{ID: "tl1", RunID: &run1, Type: domain.TurnItemDynamicTool, ToolName: "fetch_logs", Output: "\x1b[31mtool output line\x1b[0m", Status: domain.TurnItemStatusCompleted},
		{ID: "ed1", RunID: &run1, Type: domain.TurnItemFileChange, FileName: "main.go", Edits: []domain.TextEdit{{Path: "main.go", Old: "oldVal\n", New: "newVal\n"}}, Status: domain.TurnItemStatusCompleted},
		{ID: "sub1", RunID: &run1, Type: domain.TurnItemSubagent, Title: "Audit worker", Prompt: "check logs", Result: "found 2 warnings", Status: domain.TurnItemStatusCompleted},
		{ID: "err1", RunID: &run1, Type: domain.TurnItemError, Text: "provider rate limit exceeded", Status: domain.TurnItemStatusFailed},
	}

	m = runSlash(t, m, "/copy")
	if copied != "Latest reply body" {
		t.Fatalf("bare /copy = %q, want latest reply only", copied)
	}

	items := m.copyPickerItems()
	var hints []string
	for _, it := range items {
		hints = append(hints, it.Hint)
	}
	for _, wantHint := range []string{"Reply", "Shell", "Tool", "Edit", "Error", "Subagent"} {
		if !slices.Contains(hints, wantHint) {
			t.Fatalf("expected hint %q in copyPickerItems, got %v", wantHint, hints)
		}
	}

	for _, tc := range []struct {
		hint     string
		contains []string
		absent   []string
	}{
		{hint: "Shell", contains: []string{"$ go test ./...", "line 000", "line 429", "exit 1"}, absent: []string{"\x1b["}},
		{hint: "Tool", contains: []string{"tool output line"}, absent: []string{"\x1b["}},
		{hint: "Error", contains: []string{"provider rate limit exceeded"}},
		{hint: "Subagent", contains: []string{"found 2 warnings"}},
		{hint: "Edit", contains: []string{"- oldVal", "+ newVal"}},
	} {
		idx := slices.IndexFunc(items, func(it dialog.Item[intent]) bool { return it.Hint == tc.hint })
		if idx < 0 {
			t.Fatalf("missing %s item", tc.hint)
		}
		copied = ""
		next, cmd := items[idx].Intent(m)
		next = runCmd(t, next, cmd)
		for _, want := range tc.contains {
			if !strings.Contains(copied, want) {
				t.Errorf("%s copy missing %q in %q", tc.hint, want, copied)
			}
		}
		for _, unwanted := range tc.absent {
			if strings.Contains(copied, unwanted) {
				t.Errorf("%s copy must not contain %q in %q", tc.hint, unwanted, copied)
			}
		}
		if next.toastLevel != toastSuccess {
			t.Errorf("%s copy toast = (%v, %q), want success", tc.hint, next.toastLevel, next.toastText)
		}
	}
}

func TestTranscriptInspectBlockOpensFullOutputModalAndCopies(t *testing.T) {
	var copied string
	m, _ := testCopyExportModel(t, t.TempDir(), func(_ context.Context, text string) error {
		copied = text
		return nil
	})
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 120, Height: 32})

	run1 := domain.RunID("run_1")
	var shellLines []string
	for i := range 430 {
		shellLines = append(shellLines, fmt.Sprintf("\x1b[33mbuild output %03d\x1b[0m", i))
	}
	m.activeProj.TurnItems = []domain.TurnItem{
		{ID: "sh1", RunID: &run1, Type: domain.TurnItemCommandExecution, Command: "make all", Output: strings.Join(shellLines, "\n"), Status: domain.TurnItemStatusCompleted},
	}
	m = m.rebuildTranscript()

	next, cmd := m.run(keymap.TranscriptInspectBlock, SlashCommand{})
	m = runCmd(t, next, cmd)
	if len(m.dialogs) != 1 {
		t.Fatalf("expected full-output text modal to open, got %d dialogs", len(m.dialogs))
	}
	if _, ok := m.dialogs[0].(textDialog); !ok {
		t.Fatalf("expected textDialog, got %T", m.dialogs[0])
	}

	panel := m.dialogs[0].Panel(m.screenSize()).Content
	if strings.Contains(panel, "\x1b[33m") {
		t.Fatalf("expected modal text to sanitize ANSI escapes")
	}
	plainPanel := ansi.Strip(panel)
	if !strings.Contains(plainPanel, "$ make all") || !strings.Contains(plainPanel, "build output 000") || !strings.Contains(plainPanel, "copy") {
		t.Fatalf("expected modal to show title, earliest unsliced output, and copy action:\n%s", plainPanel)
	}

	m = sendKey(t, m, press('c'))
	if !strings.Contains(copied, "build output 000") || !strings.Contains(copied, "build output 429") {
		t.Fatalf("expected modal copy action to copy full unsliced output, got len=%d", len(copied))
	}
	if strings.Contains(copied, "\x1b[") {
		t.Fatalf("expected copied text to be clean plain text without ANSI escapes")
	}
	if m.toastLevel != toastSuccess || !strings.Contains(m.toastText, "Copied shell") {
		t.Fatalf("toast = (%v, %q), want shell copy success toast", m.toastLevel, m.toastText)
	}
}
