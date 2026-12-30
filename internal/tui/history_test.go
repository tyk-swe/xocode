package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

func TestHistoryStorePersistenceCorruptionAndCap(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "nested", config.HistoryFileName)
	store := newHistoryStore(path, 5)

	longPrompt := "long " + strings.Repeat("a", 70_000)
	for _, entry := range []historyEntry{
		{Text: "first prompt", Timestamp: 1, ThreadID: "thr_1"},
		{Text: "first prompt", Timestamp: 2, ThreadID: "thr_1"},
		{Text: "   ", Timestamp: 3},
		{Text: "/help", Timestamp: 4},
		{Text: "multi\nline prompt", Timestamp: 5, ThreadID: "thr_2"},
		{Text: longPrompt, Timestamp: 6},
	} {
		if err := store.Append(entry); err != nil {
			t.Fatalf("Append(%q): %v", entry.Text[:min(len(entry.Text), 20)], err)
		}
	}

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open history file: %v", err)
	}
	if _, err := f.WriteString("{corrupt json\n{\"text\":\"truncated\"\n{\"text\":\"after corrupt\"}\n"); err != nil {
		_ = f.Close()
		t.Fatalf("append corrupt lines: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close history file: %v", err)
	}

	reloaded := newHistoryStore(path, 5)
	entries, err := reloaded.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	gotTexts := make([]string, len(entries))
	for i, e := range entries {
		gotTexts[i] = e.Text
	}
	wantTexts := []string{"first prompt", "multi\nline prompt", longPrompt, "after corrupt"}
	if !slices.Equal(gotTexts, wantTexts) {
		t.Fatalf("loaded texts = %q, want %q", gotTexts, wantTexts)
	}

	for i := range 6 {
		if err := reloaded.Append(historyEntry{Text: fmt.Sprintf("capped-%d", i)}); err != nil {
			t.Fatalf("Append capped-%d: %v", i, err)
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 5 {
		t.Fatalf("expected compacted file to hold 5 lines, got %d", len(lines))
	}
	afterCap, err := newHistoryStore(path, 5).Load()
	if err != nil {
		t.Fatalf("Load after cap: %v", err)
	}
	var cappedTexts []string
	for _, e := range afterCap {
		cappedTexts = append(cappedTexts, e.Text)
	}
	wantCapped := []string{"capped-1", "capped-2", "capped-3", "capped-4", "capped-5"}
	if !slices.Equal(cappedTexts, wantCapped) {
		t.Fatalf("capped texts = %q, want %q", cappedTexts, wantCapped)
	}
}

func TestPersistentPromptHistorySurvivesRestartDraftModeAndThreadSwitch(t *testing.T) {
	t.Parallel()
	historyPath := filepath.Join(t.TempDir(), config.HistoryFileName)

	fb1 := newFakeBackend()
	m1 := bootWithOptions(t, fb1, 120, 36, WithHistoryPath(historyPath))
	defer m1.Close()

	m1 = typeText(t, m1, "global prompt alpha")
	m1 = sendKey(t, m1, press(tea.KeyEnter))
	m1 = typeText(t, m1, "global prompt beta")
	m1 = sendKey(t, m1, press(tea.KeyEnter))

	fb1.mu.Lock()
	if proj, ok := fb1.threads[m1.ActiveThreadID()]; ok {
		proj.Runs = append(proj.Runs, domain.Run{ID: "run_busy", ThreadID: m1.ActiveThreadID(), Ordinal: len(proj.Runs) + 1, Status: domain.RunStatusRunning})
	}
	fb1.mu.Unlock()
	var loadCmd tea.Cmd
	m1, loadCmd = m1.startThreadLoad(m1.ActiveThreadID())
	m1 = runCmd(t, m1, loadCmd)
	m1 = typeText(t, m1, "alternate follow-up prompt")
	m1 = leader(t, m1, tea.KeyEnter)

	fb2 := newFakeBackend()
	m2 := bootWithOptions(t, fb2, 120, 36, WithHistoryPath(historyPath))
	defer m2.Close()

	if !m2.IsDraftMode() {
		t.Fatal("expected Home draft mode on restart")
	}
	m2 = sendKey(t, m2, press(tea.KeyUp))
	if m2.composer.Value() != "alternate follow-up prompt" {
		t.Fatalf("expected newest persisted prompt in Home draft, got %q", m2.composer.Value())
	}
	m2 = sendKey(t, m2, press(tea.KeyUp))
	if m2.composer.Value() != "global prompt beta" {
		t.Fatalf("expected second persisted prompt in Home draft, got %q", m2.composer.Value())
	}
	m2 = sendKey(t, m2, press(tea.KeyDown))
	m2 = sendKey(t, m2, press(tea.KeyDown))
	if m2.composer.Value() != "" {
		t.Fatalf("expected empty draft after exiting recall, got %q", m2.composer.Value())
	}

	m2 = leader(t, m2, 'l')
	m2 = typeText(t, m2, "Implement TUI")
	m2 = sendKey(t, m2, press(tea.KeyEnter))
	if m2.ActiveThreadID() != "thr_1" {
		t.Fatalf("expected thr_1 active, got %q", m2.ActiveThreadID())
	}

	threadPrompts := extractUserPrompts(m2.ActiveProjection())
	if len(threadPrompts) == 0 {
		t.Fatal("expected thr_1 fixture to contain user prompts")
	}
	m2 = sendKey(t, m2, press(tea.KeyUp))
	if m2.composer.Value() != threadPrompts[len(threadPrompts)-1] {
		t.Fatalf("expected active thread prompt prioritized first, got %q want %q", m2.composer.Value(), threadPrompts[len(threadPrompts)-1])
	}
	for range len(threadPrompts) {
		m2 = sendKey(t, m2, press(tea.KeyUp))
	}
	if m2.composer.Value() != "alternate follow-up prompt" {
		t.Fatalf("expected global history reachable after active thread prompts, got %q", m2.composer.Value())
	}

	m2 = sendKey(t, m2, press(tea.KeyDown))
	for m2.composer.Value() != "" {
		m2 = sendKey(t, m2, press(tea.KeyDown))
	}
	m2 = typeText(t, m2, "/new")
	m2 = sendKey(t, m2, press(tea.KeyEnter))
	if !m2.IsDraftMode() {
		t.Fatal("expected /new to enter draft mode")
	}
	m2 = sendKey(t, m2, press(tea.KeyUp))
	if m2.composer.Value() != "alternate follow-up prompt" {
		t.Fatalf("expected persistent history retained in /new draft, got %q", m2.composer.Value())
	}
}

func TestStashPickerRestoresAnOlderPromptWithItsPastedText(t *testing.T) {
	t.Parallel()
	m := bootModel(t, newFakeBackend(), 110, 34)
	defer m.Close()
	stash := press('s', tea.ModCtrl)
	m = typeText(t, m, "Review these lines ")
	m = drainMsg(t, m, tea.PasteMsg{Content: "first\nsecond\nthird"})
	m = sendKey(t, m, stash)
	m = sendKey(t, typeText(t, m, "Another task"), stash)
	m = sendKey(t, m, stash)
	assertScreen(t, m, []string{"Review these lines", "Another task"}, nil)
	m = sendKey(t, typeText(t, m, "review"), press(tea.KeyEnter))
	if got := m.composer.Draft().Text(); got != "Review these lines first\nsecond\nthird" {
		t.Fatalf("expected the earlier prompt with its paste, got %q", got)
	}
	m = sendKey(t, m, press(tea.KeyEnter))
	m = sendKey(t, m, stash)
	if got := m.composer.Value(); got != "Another task" {
		t.Fatalf("the one remaining stash should restore directly, got %q", got)
	}
}

func TestHistorySearchPickerViaCtrlRAndSlashHistory(t *testing.T) {
	t.Parallel()
	historyPath := filepath.Join(t.TempDir(), config.HistoryFileName)
	store := newHistoryStore(historyPath, promptHistoryLimit)
	for _, text := range []string{
		"investigate sqlite wal lock",
		"add unit tests for parser",
		"deploy staging cluster",
	} {
		if err := store.Append(historyEntry{Text: text}); err != nil {
			t.Fatalf("seed history: %v", err)
		}
	}

	fb := newFakeBackend()
	m := bootWithOptions(t, fb, 120, 36, WithHistoryPath(historyPath))
	defer m.Close()

	m = typeText(t, m, "unfinished draft")
	m = sendKey(t, m, press('r', tea.ModCtrl))
	if !strings.Contains(screen(m), "Prompt history") {
		t.Fatalf("expected Ctrl+R to open Prompt history dialog, got:\n%s", screen(m))
	}
	m = typeText(t, m, "sqlite")
	m = sendKey(t, m, press(tea.KeyEnter))
	if m.composer.Value() != "investigate sqlite wal lock" {
		t.Fatalf("expected selected prompt inserted into composer, got %q", m.composer.Value())
	}
	m = sendKey(t, m, press(tea.KeyEnter))
	m = sendKey(t, m, press('s', tea.ModCtrl))
	if m.composer.Value() != "unfinished draft" {
		t.Fatalf("history selection lost the original draft, got %q", m.composer.Value())
	}

	m = m.withComposer(m.composer.Reset())
	m = typeText(t, m, "/history parser")
	m = sendKey(t, m, press(tea.KeyEnter))
	if !strings.Contains(screen(m), "Prompt history") {
		t.Fatalf("expected /history to open Prompt history dialog, got:\n%s", screen(m))
	}
	m = sendKey(t, m, press(tea.KeyEnter))
	if m.composer.Value() != "add unit tests for parser" {
		t.Fatalf("expected /history query match inserted into composer, got %q", m.composer.Value())
	}
}

func TestKeymapMovesThreadRenameToLeaderRAndKeepsSlashRename(t *testing.T) {
	t.Parallel()
	historyPath := filepath.Join(t.TempDir(), config.HistoryFileName)
	if err := newHistoryStore(historyPath, promptHistoryLimit).Append(historyEntry{Text: "previous prompt"}); err != nil {
		t.Fatalf("seed history: %v", err)
	}

	fb := newFakeBackend()
	m := bootWithOptions(t, fb, 120, 36, WithInitialThread("thr_1"), WithHistoryPath(historyPath))
	defer m.Close()

	m = sendKey(t, m, press('r', tea.ModCtrl))
	if !strings.Contains(screen(m), "Prompt history") || strings.Contains(screen(m), "Rename thread") {
		t.Fatalf("expected Ctrl+R in composer to open Prompt history, not Rename thread:\n%s", screen(m))
	}
	m = sendKey(t, m, press(tea.KeyEscape))

	m = leader(t, m, 'R')
	if !strings.Contains(screen(m), "Rename thread") {
		t.Fatalf("expected Ctrl+X Shift+R to open Rename thread dialog:\n%s", screen(m))
	}
	m = sendKey(t, m, press(tea.KeyEscape))

	m = typeText(t, m, "/rename Renamed via slash")
	m = sendKey(t, m, press(tea.KeyEnter))
	fb.mu.Lock()
	gotTitle := fb.renamedThreads["thr_1"]
	fb.mu.Unlock()
	if gotTitle != "Renamed via slash" {
		t.Fatalf("expected /rename to rename thread, got %q", gotTitle)
	}

	m = leader(t, m, 'l')
	m = sendKey(t, m, press('r', tea.ModCtrl))
	if strings.Contains(screen(m), "Prompt history") {
		t.Fatalf("expected Ctrl+R inside Threads dialog not to open Prompt history:\n%s", screen(m))
	}
	m = sendKey(t, m, press('m', tea.ModAlt))
	m = sendKey(t, m, press(tea.KeyEnter))
	if !strings.Contains(screen(m), "Rename thread") {
		t.Fatalf("expected Threads dialog rename action to stay intact:\n%s", screen(m))
	}
}
