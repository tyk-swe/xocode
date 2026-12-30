package tui

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/composer"
	"github.com/tyk-swe/xocode/internal/tui/dock"
)

func TestDraftStoreRestartRestoresThreadAndQuestionDrafts(t *testing.T) {
	t.Parallel()
	draftsPath := filepath.Join(t.TempDir(), config.DraftsFileName)

	pendingQuestion := domain.RuntimeRequest{
		ID:       "req_q1",
		ThreadID: "thr_2",
		Kind:     domain.RequestKindUserInput,
		Status:   domain.RuntimeRequestPending,
		Questions: []domain.UserInputQuestion{
			{
				ID:                "scope",
				Header:            "Scope",
				Question:          "Which scope should we update?",
				AllowCustomAnswer: true,
				Options: []domain.UserInputQuestionOption{
					{Label: "Backend", Value: "backend"},
					{Label: "Frontend", Value: "frontend"},
				},
			},
			{
				ID:                "notes",
				Header:            "Notes",
				Question:          "Any extra notes?",
				AllowCustomAnswer: true,
			},
		},
	}

	idle := bootWithOptions(t, newFakeBackend(), 120, 36, WithDraftsPath(draftsPath))
	fb1 := newFakeBackend()
	fb1.threads["thr_2"].RuntimeRequests = []domain.RuntimeRequest{pendingQuestion}
	m1 := bootWithOptions(t, fb1, 120, 36, WithInitialThread("thr_1"), WithDraftsPath(draftsPath))
	now := time.Now()
	m1.now = func() time.Time { return now }

	m1 = typeText(t, m1, "First paragraph")
	next, cmd := m1.Update(tea.PasteMsg{Content: "line 1\nline 2\nline 3\nline 4"})
	m1 = runCmd(t, next.(Model), cmd)
	m1.freshContext = true
	m1.editingQueuedRunID = "run_edit_1"
	m1.editingAttachmentIDs = []string{"att_orig"}

	var selectCmd tea.Cmd
	m1, selectCmd = m1.selectThread("thr_2")
	m1 = runCmd(t, m1, selectCmd)
	if _, ok := m1.prompt.(dock.Question); !ok {
		t.Fatalf("expected active Question prompt on thr_2, got %T", m1.prompt)
	}

	now = now.Add(time.Second)
	m1 = sendKey(t, m1, press('1'))
	m1 = typeText(t, m1, "partial custom note")
	m1.Close()
	idle.Close()

	if runtime.GOOS != "windows" {
		info, err := os.Stat(draftsPath)
		if err != nil {
			t.Fatalf("stat drafts file: %v", err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("drafts.json perm = %o, want 0600", got)
		}
	}

	fb2 := newFakeBackend()
	fb2.threads["thr_2"].RuntimeRequests = []domain.RuntimeRequest{pendingQuestion}
	m2 := bootWithOptions(t, fb2, 120, 36, WithInitialThread("thr_1"), WithDraftsPath(draftsPath))
	defer m2.Close()

	wantText := "First paragraphline 1\nline 2\nline 3\nline 4"
	if got := m2.composer.Draft().Text(); got != wantText {
		t.Fatalf("restored thr_1 composer text = %q, want %q", got, wantText)
	}
	if !m2.freshContext {
		t.Fatal("expected thr_1 freshContext to restore")
	}
	if m2.editingQueuedRunID != "run_edit_1" {
		t.Fatalf("restored editingQueuedRunID = %q, want %q", m2.editingQueuedRunID, "run_edit_1")
	}

	m2, selectCmd = m2.selectThread("thr_2")
	m2 = runCmd(t, m2, selectCmd)
	q, ok := m2.prompt.(dock.Question)
	if !ok {
		t.Fatalf("expected restored Question prompt on thr_2, got %T", m2.prompt)
	}
	snap := q.Snapshot()
	if snap.Step != 1 {
		t.Fatalf("restored question step = %d, want 1", snap.Step)
	}
	if len(snap.Answers) < 2 || len(snap.Answers[0].Picked) != 1 || snap.Answers[0].Picked[0] != 0 {
		t.Fatalf("expected first question option 0 picked, got %+v", snap.Answers)
	}
	if !snap.Editing || snap.InputValue != "partial custom note" {
		t.Fatalf("expected second question editing input %q, got editing=%v input=%q", "partial custom note", snap.Editing, snap.InputValue)
	}
}

func TestDraftStoreKeepsPrivateDiffCommentsOnToggleAndQuit(t *testing.T) {
	t.Parallel()
	for _, toggle := range []bool{true, false} {
		path := WithDraftsPath(filepath.Join(t.TempDir(), config.DraftsFileName))
		fb := newFakeBackend()
		m := bootWithOptions(t, fb, 120, 36, WithInitialThread("thr_1"), path)
		m = typeText(t, m, "Pending review")
		m = leader(t, m, 'd')
		m = typeText(t, m, "vc")
		m = typeText(t, m, "Please keep the old behavior")
		m = sendKey(t, m, press('s', tea.ModCtrl))
		if toggle {
			m = leader(t, m, 'd')
			if !strings.Contains(m.composer.Draft().Text(), "Please keep the old behavior") {
				t.Error("toggling the diff closed left feedback outside the composer")
			}
		}
		m.Close()
		reopened := bootWithOptions(t, fb, 120, 36, WithInitialThread("thr_1"), path)
		text := reopened.composer.Draft().Text()
		reopened.Close()
		if !strings.Contains(text, "Pending review") || strings.Count(text, "Please keep the old behavior") != 1 || len(fb.sentMessages) != 0 {
			t.Errorf("expected the unsent draft and one private comment after restart, got %q", text)
		}
	}
}

func TestDraftStorePromotesClipboardImageAcrossRestartAndCleansUpOnSend(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	draftsPath := filepath.Join(dir, config.DraftsFileName)
	attachmentsDir := filepath.Join(dir, config.DraftAttachmentsDirName)
	pngBytes := testPNGBytes(t)

	fb1 := newFakeBackend()
	m1 := bootWithOptions(
		t, fb1, 120, 36,
		WithInitialThread("thr_1"),
		WithDraftsPath(draftsPath),
		WithClipboardImageReader(fakeClipboardReader{data: pngBytes}),
	)

	m1 = typeText(t, m1, "Check screenshot ")
	m1 = sendKey(t, m1, press('v', tea.ModCtrl))

	stagedFiles := m1.composer.Draft().Files()
	if len(stagedFiles) != 1 {
		t.Fatalf("expected 1 staged clipboard image, got %v", stagedFiles)
	}
	tempPath := stagedFiles[0]
	if !m1.clipboard.ownsPath(tempPath) {
		t.Fatalf("expected staged path %q to be owned by clipboardStore", tempPath)
	}

	m1.Close()

	if _, err := os.Stat(tempPath); !os.IsNotExist(err) {
		t.Fatalf("expected ephemeral clipboard file %q to be deleted on Close, err=%v", tempPath, err)
	}

	entries, err := os.ReadDir(attachmentsDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", attachmentsDir, err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 promoted attachment file, got %d", len(entries))
	}
	promotedPath := filepath.Join(attachmentsDir, entries[0].Name())
	if runtime.GOOS != "windows" {
		dirInfo, err := os.Stat(attachmentsDir)
		if err != nil {
			t.Fatalf("stat attachments dir: %v", err)
		}
		if got := dirInfo.Mode().Perm(); got != 0o700 {
			t.Fatalf("draft-attachments perm = %o, want 0700", got)
		}
		fileInfo, err := os.Stat(promotedPath)
		if err != nil {
			t.Fatalf("stat promoted attachment: %v", err)
		}
		if got := fileInfo.Mode().Perm(); got != 0o600 {
			t.Fatalf("promoted attachment perm = %o, want 0600", got)
		}
	}

	switcher := bootWithOptions(t, newFakeBackend(), 120, 36, WithInitialThread("thr_2"), WithDraftsPath(draftsPath))
	switcher, _ = switcher.selectThread("thr_1")
	switcher.Close()

	fb2 := newFakeBackend()
	m2 := bootWithOptions(t, fb2, 120, 36, WithInitialThread("thr_1"), WithDraftsPath(draftsPath))
	defer m2.Close()

	restoredFiles := m2.composer.Draft().Files()
	if len(restoredFiles) != 1 || restoredFiles[0] != promotedPath {
		t.Fatalf("restored attachment files = %v, want [%s]", restoredFiles, promotedPath)
	}
	gotBytes, err := os.ReadFile(restoredFiles[0])
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", restoredFiles[0], err)
	}
	if !bytes.Equal(gotBytes, pngBytes) {
		t.Fatal("promoted clipboard image contents do not match original PNG")
	}

	m2 = sendKey(t, m2, press(tea.KeyEnter))
	if len(fb2.sentMessages) != 1 {
		t.Fatalf("expected 1 sent message, got %d", len(fb2.sentMessages))
	}
	if len(fb2.sentMessages[0].AttachmentPaths) != 1 || fb2.sentMessages[0].AttachmentPaths[0] != promotedPath {
		t.Fatalf("sent attachment paths = %v, want [%s]", fb2.sentMessages[0].AttachmentPaths, promotedPath)
	}

	if _, err := os.Stat(draftsPath); !os.IsNotExist(err) {
		t.Fatalf("expected drafts.json removed after submitting last draft, err=%v", err)
	}
	entriesAfter, err := os.ReadDir(attachmentsDir)
	if err != nil {
		t.Fatalf("ReadDir after send: %v", err)
	}
	if len(entriesAfter) != 0 {
		t.Fatalf("expected promoted attachment garbage-collected after send, still found %d files", len(entriesAfter))
	}
}

func TestDraftStorePreservesOtherClientsEditsAndClears(t *testing.T) {
	t.Parallel()
	path := WithDraftsPath(filepath.Join(t.TempDir(), config.DraftsFileName))
	png := WithClipboardImageReader(fakeClipboardReader{data: testPNGBytes(t)})
	open := func(id domain.ThreadID) Model {
		return bootWithOptions(t, newFakeBackend(), 120, 36, WithInitialThread(id), path, png)
	}

	first, second := open("thr_1"), open("thr_2")
	first = typeText(t, first, "First ")
	first = sendKey(t, first, press('v', tea.ModCtrl))
	first.Close()
	second = typeText(t, second, "Second")
	second.Close()

	writer, stale := open("thr_1"), open("thr_2")
	files := writer.composer.Draft().Files()
	if len(files) != 1 || !strings.HasPrefix(writer.composer.Value(), "First ") {
		t.Fatalf("first draft lost after second client saved: %q, files %v", writer.composer.Value(), files)
	}
	sending, send := writer.Update(press(tea.KeyEnter))
	sending.(Model).Close()
	stale = typeText(t, stale, " updated")
	stale.Close()
	if _, err := os.Stat(files[0]); err != nil {
		t.Fatalf("another client collected the image before send finished: %v", err)
	}
	runCmd(t, sending.(Model), send)

	restored := open("thr_2")
	defer restored.Close()
	if got := restored.composer.Value(); got != "Second updated" {
		t.Fatalf("second draft = %q", got)
	}
	cleared := open("thr_1")
	defer cleared.Close()
	if !cleared.composer.Empty() {
		t.Fatalf("stale client restored sent draft: %q", cleared.composer.Value())
	}
}

func TestDraftStoreFaultTolerantDecodingPreservesUnreadableEntries(t *testing.T) {
	t.Parallel()
	draftsPath := filepath.Join(t.TempDir(), config.DraftsFileName)

	initial := `{
  "version": 1,
  "threads": {
    "thr_1": {
      "draft": {
        "value": "valid thr_1 draft"
      }
    },
    "thr_bad_type": "not-an-object",
    "thr_bad_span": {
      "draft": {
        "value": "short",
        "pastes": [{"at": 999, "label": "out-of-bounds"}]
      }
    },
    "thr_future": {
      "future_v2_field": "preserve-me"
    }
  },
  "questions": {
    "req_bad": {
      "request_id": "",
      "step": -5
    }
  }
}`
	if err := os.WriteFile(draftsPath, []byte(initial), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	fb := newFakeBackend()
	m := bootWithOptions(t, fb, 120, 36, WithInitialThread("thr_1"), WithDraftsPath(draftsPath))
	if got := m.composer.Value(); got != "valid thr_1 draft" {
		t.Fatalf("loaded thr_1 draft = %q, want %q", got, "valid thr_1 draft")
	}

	m = sendKey(t, m, press(tea.KeyEnter))
	m.Close()

	raw, err := os.ReadFile(draftsPath)
	if err != nil {
		t.Fatalf("ReadFile after save: %v", err)
	}
	var saved persistedDraftFile
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatalf("Unmarshal saved drafts: %v", err)
	}
	if _, exists := saved.Threads["thr_1"]; exists {
		t.Fatal("expected submitted thr_1 draft to be deleted")
	}
	for _, key := range []string{"thr_bad_type", "thr_bad_span", "thr_future"} {
		if _, exists := saved.Threads[key]; !exists {
			t.Fatalf("expected unreadable thread entry %q to be preserved on disk", key)
		}
	}
	if _, exists := saved.Questions["req_bad"]; !exists {
		t.Fatal("expected unreadable question entry req_bad to be preserved on disk")
	}
}

func TestDraftStoreExcludesRedactedSecretSegments(t *testing.T) {
	t.Parallel()
	draftsPath := filepath.Join(t.TempDir(), config.DraftsFileName)

	fb1 := newFakeBackend()
	m1 := bootWithOptions(t, fb1, 120, 36, WithInitialThread("thr_1"), WithDraftsPath(draftsPath))

	m1 = m1.withComposer(m1.composer.InsertRedacted([]composer.RedactedSegment{
		{Text: "Use token "},
		{Text: "[Redacted API Key -> /tmp/secret-123]", Redacted: true, Raw: "raw-undo-value", TempPath: "/tmp/secret-123"},
		{Text: " for staging"},
	}))
	m1.Close()

	raw, err := os.ReadFile(draftsPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if strings.Contains(string(raw), "Redacted API Key") || strings.Contains(string(raw), "secret-123") || strings.Contains(string(raw), "raw-undo-value") {
		t.Fatalf("expected redacted secret segment excluded from drafts.json, got:\n%s", string(raw))
	}

	fb2 := newFakeBackend()
	m2 := bootWithOptions(t, fb2, 120, 36, WithInitialThread("thr_1"), WithDraftsPath(draftsPath))
	defer m2.Close()

	if got := m2.composer.Value(); got != "Use token for staging" {
		t.Fatalf("restored sanitized draft = %q, want %q", got, "Use token for staging")
	}

	m2 = m2.withComposer(m2.composer.Reset().InsertRedacted([]composer.RedactedSegment{
		{Text: "[Redacted Secret -> /tmp/only-secret]", Redacted: true},
	}))
	m2.Close()

	if _, err := os.Stat(draftsPath); !os.IsNotExist(err) {
		t.Fatalf("expected draft containing only redacted secret not to be persisted, err=%v", err)
	}
}

func TestDraftStoreDropsMissingAttachmentWithNotice(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	draftsPath := filepath.Join(dir, config.DraftsFileName)
	missingFile := filepath.Join(dir, "vanished.png")
	if err := os.WriteFile(missingFile, testPNGBytes(t), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	fb1 := newFakeBackend()
	m1 := bootWithOptions(t, fb1, 120, 36, WithInitialThread("thr_1"), WithDraftsPath(draftsPath))
	m1 = typeText(t, m1, "Inspect this ")
	nextComp, err := m1.composer.AttachFile(missingFile)
	if err != nil {
		t.Fatalf("AttachFile: %v", err)
	}
	m1 = m1.withComposer(nextComp)
	m1.Close()

	if err := os.Remove(missingFile); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	fb2 := newFakeBackend()
	m2 := bootWithOptions(t, fb2, 120, 36, WithInitialThread("thr_1"), WithDraftsPath(draftsPath))
	defer m2.Close()

	if len(m2.composer.Draft().Files()) != 0 {
		t.Fatalf("expected missing attachment dropped, got %v", m2.composer.Draft().Files())
	}
	if !strings.Contains(m2.composer.Value(), "Inspect this") {
		t.Fatalf("expected prompt text preserved after dropping missing attachment, got %q", m2.composer.Value())
	}
	if !strings.Contains(m2.toastText, "Dropped missing draft attachment") {
		t.Fatalf("expected non-blocking missing attachment notice, got toast=%q", m2.toastText)
	}
}

func TestDraftStoreDebouncesTypingAndClearsImmediately(t *testing.T) {
	t.Parallel()
	draftsPath := filepath.Join(t.TempDir(), config.DraftsFileName)

	fb := newFakeBackend()
	m := bootWithOptions(t, fb, 120, 36, WithInitialThread("thr_1"), WithDraftsPath(draftsPath))
	defer m.Close()

	var ticks []draftSaveTickMsg
	m.after = func(_ time.Duration, msg tea.Msg) tea.Cmd {
		if tick, ok := msg.(draftSaveTickMsg); ok {
			ticks = append(ticks, tick)
		}
		return nil
	}

	m = typeText(t, m, "hello")
	if len(ticks) < 5 {
		t.Fatalf("expected debounced tick scheduled per edit, got %d", len(ticks))
	}
	if _, err := os.Stat(draftsPath); !os.IsNotExist(err) {
		t.Fatalf("expected drafts.json not written before debounce fires, err=%v", err)
	}

	stale, cmd := m.Update(ticks[0])
	m = runCmd(t, stale.(Model), cmd)
	if _, err := os.Stat(draftsPath); !os.IsNotExist(err) {
		t.Fatalf("expected stale debounce tick ignored, err=%v", err)
	}

	latest, cmd := m.Update(ticks[len(ticks)-1])
	m = runCmd(t, latest.(Model), cmd)
	raw, err := os.ReadFile(draftsPath)
	if err != nil {
		t.Fatalf("expected drafts.json written after latest debounce tick: %v", err)
	}
	if !strings.Contains(string(raw), "hello") {
		t.Fatalf("expected saved draft to contain hello, got:\n%s", string(raw))
	}

	m = sendKey(t, m, press('c', tea.ModCtrl))
	if _, err := os.Stat(draftsPath); !os.IsNotExist(err) {
		t.Fatalf("expected clearing composer via ctrl+c to remove drafts.json immediately, err=%v", err)
	}
}
