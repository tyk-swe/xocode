package tui

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/composer"
	"github.com/tyk-swe/xocode/internal/tui/dock"
	"github.com/tyk-swe/xocode/internal/tui/ui"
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
	fb2.threads["thr_1"].Runs = append(fb2.threads["thr_1"].Runs, domain.Run{
		ID:       "run_edit_1",
		ThreadID: "thr_1",
		Ordinal:  2,
		Status:   domain.RunStatusQueued,
	})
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

func TestDraftStoreQuarantinesCorruptFileOnLoadAndAllowsSaves(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	draftsPath := filepath.Join(dir, config.DraftsFileName)
	corruptPayload := `{"version": 1, "threads": {"thr_1": `
	if err := os.WriteFile(draftsPath, []byte(corruptPayload), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	fb := newFakeBackend()
	m := bootWithOptions(t, fb, 120, 36, WithInitialThread("thr_1"), WithDraftsPath(draftsPath))
	defer m.Close()

	if m.toastLevel != toastWarn || !strings.Contains(m.toastText, "Corrupt drafts.json moved to") {
		t.Fatalf("expected corrupt drafts warning toast, got level=%v text=%q", m.toastLevel, m.toastText)
	}
	if !slices.ContainsFunc(m.errorLog, func(e errorLogEntry) bool { return strings.Contains(e.message, "Corrupt drafts.json moved to") }) {
		t.Fatalf("expected corrupt drafts warning recorded in errorLog, got %+v", m.errorLog)
	}

	corruptFiles, err := filepath.Glob(draftsPath + ".*.corrupt")
	if err != nil {
		t.Fatalf("Glob: %v", err)
	}
	if len(corruptFiles) != 1 {
		t.Fatalf("expected 1 quarantined .corrupt file, got %v", corruptFiles)
	}
	backupBytes, err := os.ReadFile(corruptFiles[0])
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", corruptFiles[0], err)
	}
	if string(backupBytes) != corruptPayload {
		t.Fatalf("quarantined backup contents = %q, want %q", string(backupBytes), corruptPayload)
	}

	m = typeText(t, m, "fresh draft after recovery")
	m.Close()

	raw, err := os.ReadFile(draftsPath)
	if err != nil {
		t.Fatalf("expected subsequent save to succeed, ReadFile: %v", err)
	}
	if !strings.Contains(string(raw), "fresh draft after recovery") {
		t.Fatalf("expected new draft saved to drafts.json, got:\n%s", string(raw))
	}
}

func TestDraftStoreQuarantinesCorruptFileOnSaveAndSurfacesWarning(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	draftsPath := filepath.Join(dir, config.DraftsFileName)

	fb := newFakeBackend()
	m := bootWithOptions(t, fb, 120, 36, WithInitialThread("thr_1"), WithDraftsPath(draftsPath))
	defer m.Close()

	corruptPayload := `not-json-at-all`
	if err := os.WriteFile(draftsPath, []byte(corruptPayload), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	m = typeText(t, m, "saved after save-time quarantine")
	m, saveCmd := m.saveDraftsCmd()
	m = runCmd(t, m, saveCmd)

	if m.toastLevel != toastWarn || !strings.Contains(m.toastText, "Corrupt drafts.json moved to") {
		t.Fatalf("expected save-time quarantine warning toast, got level=%v text=%q", m.toastLevel, m.toastText)
	}
	if !slices.ContainsFunc(m.errorLog, func(e errorLogEntry) bool { return strings.Contains(e.message, "Corrupt drafts.json moved to") }) {
		t.Fatalf("expected save-time quarantine warning in errorLog, got %+v", m.errorLog)
	}

	corruptFiles, err := filepath.Glob(draftsPath + ".*.corrupt")
	if err != nil {
		t.Fatalf("Glob: %v", err)
	}
	if len(corruptFiles) != 1 {
		t.Fatalf("expected 1 quarantined .corrupt file, got %v", corruptFiles)
	}
	backupBytes, err := os.ReadFile(corruptFiles[0])
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", corruptFiles[0], err)
	}
	if string(backupBytes) != corruptPayload {
		t.Fatalf("quarantined backup contents = %q, want %q", string(backupBytes), corruptPayload)
	}

	raw, err := os.ReadFile(draftsPath)
	if err != nil {
		t.Fatalf("ReadFile drafts.json: %v", err)
	}
	if !strings.Contains(string(raw), "saved after save-time quarantine") {
		t.Fatalf("expected saved draft in drafts.json, got:\n%s", string(raw))
	}
}

func TestDraftStoreDoesNotQuarantineNonCorruptReadErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	draftsPath := filepath.Join(dir, config.DraftsFileName)
	if err := os.Mkdir(draftsPath, 0o700); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}

	fb := newFakeBackend()
	m := bootWithOptions(t, fb, 120, 36, WithInitialThread("thr_1"), WithDraftsPath(draftsPath))
	defer m.Close()

	if m.toastLevel != toastWarn || !strings.Contains(m.toastText, "Could not load drafts") {
		t.Fatalf("expected load error warning toast, got level=%v text=%q", m.toastLevel, m.toastText)
	}
	if !slices.ContainsFunc(m.errorLog, func(e errorLogEntry) bool { return strings.Contains(e.message, "Could not load drafts") }) {
		t.Fatalf("expected load error recorded in errorLog, got %+v", m.errorLog)
	}
	if info, err := os.Stat(draftsPath); err != nil || !info.IsDir() {
		t.Fatalf("expected non-corrupt draftsPath untouched, err=%v", err)
	}
	corruptFiles, err := filepath.Glob(draftsPath + ".*.corrupt")
	if err != nil {
		t.Fatalf("Glob: %v", err)
	}
	if len(corruptFiles) != 0 {
		t.Fatalf("expected no .corrupt files created on read error, got %v", corruptFiles)
	}
}

func TestDraftsSavedMsgWarnsAndSuppressesDuplicateErrors(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	saveErr := errors.New("disk full")
	next, _ := m.Update(draftsSavedMsg{err: saveErr})
	m = next.(Model)
	if m.toastLevel != toastWarn || !strings.Contains(m.toastText, "Could not save drafts") {
		t.Fatalf("expected warning toast on draftsSavedMsg error, got level=%v text=%q", m.toastLevel, m.toastText)
	}
	firstToastID := m.toastID
	firstLogCount := len(m.errorLog)
	if firstLogCount == 0 || !strings.Contains(m.errorLog[firstLogCount-1].message, "Could not save drafts") {
		t.Fatalf("expected save error logged to errorLog, got %+v", m.errorLog)
	}

	next, _ = m.Update(draftsSavedMsg{err: errors.New("disk full")})
	m = next.(Model)
	if m.toastID != firstToastID || len(m.errorLog) != firstLogCount {
		t.Fatalf("expected duplicate save error suppressed, toastID=%d (want %d) logCount=%d (want %d)", m.toastID, firstToastID, len(m.errorLog), firstLogCount)
	}

	next, _ = m.Update(draftsSavedMsg{})
	m = next.(Model)
	next, _ = m.Update(draftsSavedMsg{err: saveErr})
	m = next.(Model)
	if m.toastID == firstToastID || len(m.errorLog) != firstLogCount+1 {
		t.Fatalf("expected save error to warn again after a successful save, toastID=%d logCount=%d", m.toastID, len(m.errorLog))
	}
}

func TestDraftStoreStaleEditingRunRestoresAsNormalDraftWithWarning(t *testing.T) {
	t.Parallel()
	draftsPath := filepath.Join(t.TempDir(), config.DraftsFileName)

	fb1 := newFakeBackend()
	m1 := bootWithOptions(t, fb1, 120, 36, WithInitialThread("thr_1"), WithDraftsPath(draftsPath))
	m1 = typeText(t, m1, "edited prompt for thr_1")
	m1.editingQueuedRunID = "run_stale_1"
	m1.editingAttachmentIDs = []string{"att_1"}

	var selectCmd tea.Cmd
	m1, selectCmd = m1.selectThread("thr_2")
	m1 = runCmd(t, m1, selectCmd)
	m1 = typeText(t, m1, "edited prompt for thr_2")
	m1.editingQueuedRunID = "run_stale_2"
	m1.editingAttachmentIDs = []string{"att_2"}
	m1.Close()

	fb2 := newFakeBackend()
	fb2.threads["thr_1"].Runs = append(fb2.threads["thr_1"].Runs, domain.Run{
		ID:       "run_stale_1",
		ThreadID: "thr_1",
		Ordinal:  2,
		Status:   domain.RunStatusCompleted,
	})
	m2 := bootWithOptions(t, fb2, 120, 36, WithInitialThread("thr_1"), WithDraftsPath(draftsPath))
	defer m2.Close()

	if got := m2.composer.Value(); got != "edited prompt for thr_1" {
		t.Fatalf("restored thr_1 composer = %q, want %q", got, "edited prompt for thr_1")
	}
	if m2.editingQueuedRunID != "" || len(m2.editingAttachmentIDs) != 0 {
		t.Fatalf("expected stale editingQueuedRunID cleared on load, got run=%q atts=%v", m2.editingQueuedRunID, m2.editingAttachmentIDs)
	}
	if m2.toastLevel != toastWarn || !strings.Contains(m2.toastText, "no longer queued") {
		t.Fatalf("expected stale queued-edit warning toast on load, got level=%v text=%q", m2.toastLevel, m2.toastText)
	}

	m2.clearToast()
	m2, selectCmd = m2.selectThread("thr_2")
	m2 = runCmd(t, m2, selectCmd)
	if got := m2.composer.Value(); got != "edited prompt for thr_2" {
		t.Fatalf("restored thr_2 composer = %q, want %q", got, "edited prompt for thr_2")
	}
	if m2.editingQueuedRunID != "" || len(m2.editingAttachmentIDs) != 0 {
		t.Fatalf("expected stale editingQueuedRunID cleared on thread switch, got run=%q atts=%v", m2.editingQueuedRunID, m2.editingAttachmentIDs)
	}
	if m2.toastLevel != toastWarn || !strings.Contains(m2.toastText, "no longer queued") {
		t.Fatalf("expected stale queued-edit warning toast on thread switch, got level=%v text=%q", m2.toastLevel, m2.toastText)
	}
}

func TestThreadMutatedMsgPreservesDraftWhenQueuedEditCannotRestore(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.threads["thr_1"].Runs = append(fb.threads["thr_1"].Runs,
		domain.Run{ID: "run_active", ThreadID: "thr_1", Ordinal: 2, Status: domain.RunStatusRunning},
		domain.Run{ID: "run_q", ThreadID: "thr_1", Ordinal: 3, Status: domain.RunStatusQueued, UserMessageID: "msg_q"},
	)
	fb.threads["thr_1"].Messages = append(fb.threads["thr_1"].Messages,
		domain.ConversationMessage{ID: "msg_q", Role: domain.MessageRoleUser, Text: "original queued"},
	)
	m := bootModel(t, fb, 140, 36)
	defer m.Close()

	m = sendKey(t, m, press(tea.KeyUp, tea.ModAlt))
	m = typeText(t, m, " refined")
	fb.failEditQueued = errors.New("run run_q is not queued")
	next, editCmd := m.Update(press(tea.KeyEnter))
	m = next.(Model)

	var selectCmd tea.Cmd
	m, selectCmd = m.selectThread("thr_2")
	m = runCmd(t, m, selectCmd)
	m = runCmd(t, m, editCmd)

	if len(m.recoveryQueue) != 1 {
		t.Fatalf("expected edited prompt queued for recovery when switched away, got recoveryQueue=%+v threadDrafts=%+v", m.recoveryQueue, m.threadDrafts)
	}
	m = sendKey(t, typeText(t, m, "/recover"), press(tea.KeyEnter))
	m = sendKey(t, m, press(tea.KeyEnter))
	if m.ActiveThreadID() != "thr_1" {
		t.Fatalf("expected recovery to switch back to thr_1, got %q", m.ActiveThreadID())
	}
	if got := m.composer.Draft().Text(); got != "original queued refined" {
		t.Fatalf("recovered draft text = %q, want %q", got, "original queued refined")
	}
	if m.editingQueuedRunID != "" || len(m.editingAttachmentIDs) != 0 {
		t.Fatalf("expected recovered draft editingRun cleared, got run=%q atts=%v", m.editingQueuedRunID, m.editingAttachmentIDs)
	}
}

func TestDraftStorePersistsAndClearsNewThreadDraftAcrossRestart(t *testing.T) {
	t.Parallel()
	draftsPath := filepath.Join(t.TempDir(), config.DraftsFileName)

	fb1 := newFakeBackend()
	fb1.projects = append(fb1.projects, domain.Project{ID: "prj_2", Title: "second", WorkspaceRoot: "/repo/second"})
	m1 := bootWithOptions(t, fb1, 120, 36, WithDraftsPath(draftsPath))
	if !m1.draftMode {
		t.Fatal("expected initial model to start in draftMode")
	}

	m1.draft.ProjectID = "prj_2"
	m1.draft.Title = "Harden drafts"
	m1.draft.UseWorktree = true
	m1.draft.Branch = "feat/drafts"
	m1.draft.BaseRef = "main"
	m1 = typeText(t, m1, "persist this new thread prompt")
	m1.Close()

	raw, err := os.ReadFile(draftsPath)
	if err != nil {
		t.Fatalf("ReadFile drafts.json: %v", err)
	}
	var disk persistedDraftFile
	if err := json.Unmarshal(raw, &disk); err != nil {
		t.Fatalf("Unmarshal drafts.json: %v", err)
	}
	if disk.Version != draftFileVersion {
		t.Fatalf("drafts.json version = %d, want %d", disk.Version, draftFileVersion)
	}
	if len(disk.NewThread) == 0 {
		t.Fatalf("expected new_thread persisted in drafts.json, got:\n%s", string(raw))
	}

	fb2 := newFakeBackend()
	fb2.projects = append(fb2.projects, domain.Project{ID: "prj_2", Title: "second", WorkspaceRoot: "/repo/second"})
	m2 := bootWithOptions(t, fb2, 120, 36, WithDraftsPath(draftsPath))
	defer m2.Close()

	if !m2.draftMode {
		t.Fatal("expected restarted model in draftMode")
	}
	if got := m2.composer.Value(); got != "persist this new thread prompt" {
		t.Fatalf("restored new-thread prompt = %q, want %q", got, "persist this new thread prompt")
	}
	if m2.draft.ProjectID != "prj_2" || m2.draft.Title != "Harden drafts" || !m2.draft.UseWorktree || m2.draft.Branch != "feat/drafts" || m2.draft.BaseRef != "main" {
		t.Fatalf("restored draft metadata mismatch: %+v", m2.draft)
	}

	m2 = sendKey(t, m2, press(tea.KeyEnter))
	if len(fb2.createdInputs) != 1 {
		t.Fatalf("expected 1 created thread, got %d", len(fb2.createdInputs))
	}
	if _, err := os.Stat(draftsPath); !os.IsNotExist(err) {
		t.Fatalf("expected drafts.json removed after submitting new thread, err=%v", err)
	}
}

func TestDraftStoreNewThreadLoadDoesNotOverwriteTypedComposer(t *testing.T) {
	t.Parallel()
	draftsPath := filepath.Join(t.TempDir(), config.DraftsFileName)

	fb := newFakeBackend()
	m := bootWithOptions(t, fb, 120, 36, WithDraftsPath(draftsPath))
	defer m.Close()

	m = typeText(t, m, "already typed by user")
	savedDraft := m.composer.Reset().SetValue("old disk draft").Draft()
	next, _ := m.Update(draftsLoadedMsg{
		newThread: &newThreadDraft{
			draft: savedDraft,
			meta:  newThreadDraftMeta{title: "Old title"},
		},
	})
	m = next.(Model)

	if got := m.composer.Value(); got != "already typed by user" {
		t.Fatalf("composer overwritten by late draftsLoadedMsg: got %q, want %q", got, "already typed by user")
	}
	if m.draft.Title == "Old title" {
		t.Fatalf("draft metadata overwritten by late draftsLoadedMsg: %+v", m.draft)
	}
}

func TestThreadItemShowsDraftBadgeAndKeyword(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	pendingQ := domain.RuntimeRequest{
		ID:       "req_q_badge",
		ThreadID: "thr_3",
		Kind:     domain.RequestKindUserInput,
		Status:   domain.RuntimeRequestPending,
		Questions: []domain.UserInputQuestion{
			{
				ID:                "q1",
				Header:            "Q1",
				Question:          "Pick one",
				AllowCustomAnswer: true,
				Options: []domain.UserInputQuestionOption{
					{Label: "A", Value: "a"},
				},
			},
		},
	}

	m := bootWithOptions(t, fb, 120, 36, WithInitialThread("thr_1"))
	defer m.Close()

	m = typeText(t, m, "active composer draft")
	m = m.withThreadDraft("thr_2", restore{draft: m.composer.Reset().SetValue("stashed composer draft").Draft()})
	qModel, _ := dock.RestoreQuestion(m.palette, pendingQ, "", dock.QuestionSnapshot{
		ThreadID:  "thr_3",
		RequestID: pendingQ.ID,
		Answers:   []dock.QuestionAnswerSnapshot{{Picked: []int{0}}},
	})
	m.questionDrafts = map[domain.RuntimeRequestID]dock.Question{pendingQ.ID: qModel}
	m.savedQuestionDrafts = map[domain.RuntimeRequestID]dock.QuestionSnapshot{
		"req_saved_4": {ThreadID: "thr_4", RequestID: "req_saved_4", Step: 1},
	}

	shells := []domain.ThreadShell{
		{ID: "thr_1", ProjectID: "prj_1", Title: "First thread"},
		{ID: "thr_2", ProjectID: "prj_1", Title: "Second thread"},
		{
			ID:        "thr_3",
			ProjectID: "prj_1",
			Title:     "Third thread",
			PendingRuntimeRequest: &domain.PendingRuntimeRequestSummary{
				ID:   pendingQ.ID,
				Kind: domain.RequestKindUserInput,
			},
		},
		{ID: "thr_4", ProjectID: "prj_1", Title: "Fourth thread"},
	}

	for _, shell := range shells {
		item := m.threadItem(shell, "Active", "")
		if !strings.Contains(item.Description, "draft") {
			t.Fatalf("thread %s description = %q, want draft badge", shell.ID, item.Description)
		}
		if !strings.Contains(item.Keywords, "draft") {
			t.Fatalf("thread %s keywords = %q, want draft keyword", shell.ID, item.Keywords)
		}
	}

	plainShell := domain.ThreadShell{ID: "thr_clean", ProjectID: "prj_1", Title: "Clean thread"}
	cleanItem := m.threadItem(plainShell, "Active", "")
	if strings.Contains(cleanItem.Description, "draft") {
		t.Fatalf("clean thread description = %q, should not include draft badge", cleanItem.Description)
	}
	if strings.Contains(cleanItem.Keywords, "draft") {
		t.Fatalf("clean thread keywords = %q, should not include draft keyword", cleanItem.Keywords)
	}
}

func TestDraftTrackingStreamingZeroSnapshotAllocs(t *testing.T) {
	dir := t.TempDir()
	draftsPath := filepath.Join(dir, config.DraftsFileName)
	attachPath := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(attachPath, []byte("hello"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	pendingQuestion := domain.RuntimeRequest{
		ID:       "req_stream_q",
		ThreadID: "thr_1",
		Kind:     domain.RequestKindUserInput,
		Status:   domain.RuntimeRequestPending,
		Questions: []domain.UserInputQuestion{
			{
				ID:                "scope",
				Header:            "Scope",
				Question:          "Which scope?",
				MultiSelect:       true,
				AllowCustomAnswer: true,
				Options: []domain.UserInputQuestionOption{
					{Label: "Backend", Value: "backend"},
					{Label: "Frontend", Value: "frontend"},
				},
			},
		},
	}

	fb := newFakeBackend()
	fb.threads["thr_1"].RuntimeRequests = []domain.RuntimeRequest{pendingQuestion}
	m := bootWithOptions(t, fb, 120, 36, WithInitialThread("thr_1"), WithDraftsPath(draftsPath))
	defer m.Close()

	c := m.composer
	c = c.SetValue("line 1\nline 2\nline 3")
	var err error
	c, err = c.AttachFile(attachPath)
	if err != nil {
		t.Fatalf("AttachFile: %v", err)
	}
	c, _ = c.Update(tea.PasteMsg{Content: "p1\np2\np3\np4"})
	m.composer = c

	q, ok := m.prompt.(dock.Question)
	if !ok {
		t.Fatalf("expected active Question prompt, got %T", m.prompt)
	}
	nextPrompt, _ := q.Update(press('1'), dock.Size{Width: 80, Height: 20}, true)
	q = nextPrompt.(dock.Question)
	q, err = q.AttachFile(attachPath)
	if err != nil {
		t.Fatalf("question AttachFile: %v", err)
	}
	m.prompt = q
	m.dirtyThreadDrafts = nil
	m.dirtyQuestionDrafts = nil

	var scheduled int
	m.after = func(_ time.Duration, msg tea.Msg) tea.Cmd {
		if _, ok := msg.(draftSaveTickMsg); ok {
			scheduled++
		}
		return nil
	}

	allocs := testing.AllocsPerRun(100, func() {
		_ = m.captureDraftTracking()
	})
	if allocs != 0 {
		t.Fatalf("captureDraftTracking allocs = %.1f, want 0", allocs)
	}

	compRevBefore := m.composer.Revision()
	qRevBefore := m.prompt.(dock.Question).Revision()

	ev := Event{
		DurableSequence: 42,
		ThreadID:        "thr_1",
		Type:            EventThreadUpdated,
		Projection:      fb.threads["thr_1"],
	}
	next, _ := m.Update(backendEventMsg{event: ev, ok: true})
	m = next.(Model)
	next, _ = m.Update(tea.WindowSizeMsg{Width: 130, Height: 40})
	m = next.(Model)
	next, _ = m.Update(draftsSavedMsg{})
	m = next.(Model)

	if m.composer.Revision() != compRevBefore {
		t.Fatalf("composer revision changed on non-draft updates: %d -> %d", compRevBefore, m.composer.Revision())
	}
	if m.prompt.(dock.Question).Revision() != qRevBefore {
		t.Fatalf("question revision changed on non-draft updates: %d -> %d", qRevBefore, m.prompt.(dock.Question).Revision())
	}
	if scheduled != 0 {
		t.Fatalf("expected 0 scheduled draft saves on streaming/resize/lifecycle events, got %d", scheduled)
	}
	if !m.dirtyDrafts().empty() {
		t.Fatalf("expected no dirty drafts after non-draft updates, got %+v", m.dirtyDrafts())
	}
}

func BenchmarkModelUpdateStreamingWithActiveDrafts(b *testing.B) {
	dir := b.TempDir()
	draftsPath := filepath.Join(dir, config.DraftsFileName)
	attachPath := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(attachPath, []byte("hello"), 0o600); err != nil {
		b.Fatalf("WriteFile: %v", err)
	}

	pendingQuestion := domain.RuntimeRequest{
		ID:       "req_bench_q",
		ThreadID: "thr_1",
		Kind:     domain.RequestKindUserInput,
		Status:   domain.RuntimeRequestPending,
		Questions: []domain.UserInputQuestion{
			{
				ID:                "scope",
				Header:            "Scope",
				Question:          "Which scope?",
				MultiSelect:       true,
				AllowCustomAnswer: true,
				Options: []domain.UserInputQuestionOption{
					{Label: "Backend", Value: "backend"},
					{Label: "Frontend", Value: "frontend"},
				},
			},
		},
	}

	fb := newFakeBackend()
	fb.threads["thr_1"].RuntimeRequests = []domain.RuntimeRequest{pendingQuestion}
	m := NewModel(fb, WithInitialThread("thr_1"), WithDraftsPath(draftsPath))
	m.after = func(time.Duration, tea.Msg) tea.Cmd { return nil }
	next, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 36})
	m = next.(Model)
	m, _ = m.applyThreadProjection(*fb.threads["thr_1"], 0)
	m, _ = m.syncPrompt()

	c := m.composer.SetValue("line 1\nline 2\nline 3")
	var err error
	c, err = c.AttachFile(attachPath)
	if err != nil {
		b.Fatalf("AttachFile: %v", err)
	}
	c, _ = c.Update(tea.PasteMsg{Content: "p1\np2\np3\np4"})
	m.composer = c

	msg := backendEventMsg{
		event: Event{
			DurableSequence: 100,
			ThreadID:        "thr_1",
			Type:            EventThreadUpdated,
			Projection:      fb.threads["thr_1"],
		},
		ok: true,
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_ = m.captureDraftTracking()
		updated, _ := m.Update(msg)
		m = updated.(Model)
	}
}

func TestDraftTrackingComposerMutationsIncrementRevisionAndPersist(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	draftsPath := filepath.Join(dir, config.DraftsFileName)
	attachPath := filepath.Join(dir, "sample.txt")
	if err := os.WriteFile(attachPath, []byte("sample"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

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

	rev := m.composer.Revision()
	m = typeText(t, m, "a")
	if m.composer.Revision() <= rev {
		t.Fatalf("typing did not increment revision: %d", m.composer.Revision())
	}
	if len(ticks) != 1 {
		t.Fatalf("expected 1 debounce tick after typing, got %d", len(ticks))
	}

	rev = m.composer.Revision()
	next, _ := m.Update(tea.PasteMsg{Content: "l1\nl2\nl3\nl4"})
	m = next.(Model)
	if m.composer.Revision() <= rev {
		t.Fatalf("paste did not increment revision: %d", m.composer.Revision())
	}
	if len(ticks) != 2 {
		t.Fatalf("expected 2 debounce ticks after paste, got %d", len(ticks))
	}

	rev = m.composer.Revision()
	filesBefore := m.composer.FileCount()
	next, _ = m.Update(clipboardImageMsg{path: attachPath})
	m = next.(Model)
	if m.composer.Revision() <= rev {
		t.Fatalf("file attach did not increment revision: %d", m.composer.Revision())
	}
	if m.composer.FileCount() != filesBefore+1 {
		t.Fatalf("FileCount = %d, want %d", m.composer.FileCount(), filesBefore+1)
	}
	if len(ticks) != 3 {
		t.Fatalf("expected 3 debounce ticks after file attach, got %d", len(ticks))
	}

	m = m.withComposer(m.composer.InsertRedacted([]composer.RedactedSegment{
		{Text: "[Redacting secret…]", Redacted: true, RedactionID: "red_1", Pending: true},
	}))
	rev = m.composer.Revision()
	next, _ = m.Update(secretPasteRedactedMsg{
		threadID: "thr_1",
		resolved: []resolvedSecretWrite{{redactionID: "red_1", label: "[Redacted API Key -> /tmp/s]", tempPath: "/tmp/s"}},
	})
	m = next.(Model)
	if m.composer.Revision() <= rev {
		t.Fatalf("redact resolution did not increment revision: %d", m.composer.Revision())
	}
	if len(ticks) != 4 {
		t.Fatalf("expected 4 debounce ticks after redact resolution, got %d", len(ticks))
	}

	savedModel, saveCmd := m.Update(ticks[len(ticks)-1])
	m = runCmd(t, savedModel.(Model), saveCmd)
	if !m.dirtyDrafts().empty() {
		t.Fatalf("expected dirty drafts cleared after save, got %+v", m.dirtyDrafts())
	}

	rev = m.composer.Revision()
	m = sendKey(t, m, press('c', tea.ModCtrl))
	if m.composer.Revision() <= rev {
		t.Fatalf("reset did not increment revision: %d", m.composer.Revision())
	}
	if _, err := os.Stat(draftsPath); !os.IsNotExist(err) {
		t.Fatalf("expected drafts.json removed on reset, err=%v", err)
	}

	rev = m.composer.Revision()
	prevTicks := len(ticks)
	next, _ = m.Update(press('s', tea.ModCtrl))
	m = next.(Model)
	if m.composer.Revision() <= rev {
		t.Fatalf("restore did not increment revision: %d", m.composer.Revision())
	}
	if len(ticks) <= prevTicks {
		t.Fatalf("expected debounce tick scheduled on restore, ticks=%d prev=%d", len(ticks), prevTicks)
	}
}

func TestDraftTrackingQuestionMutationsIncrementRevisionAndPersist(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	draftsPath := filepath.Join(dir, config.DraftsFileName)
	attachPath := filepath.Join(dir, "spec.png")
	if err := os.WriteFile(attachPath, testPNGBytes(t), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	pendingQuestion := domain.RuntimeRequest{
		ID:       "req_mut_q",
		ThreadID: "thr_1",
		Kind:     domain.RequestKindUserInput,
		Status:   domain.RuntimeRequestPending,
		Questions: []domain.UserInputQuestion{
			{
				ID:                "scope",
				Header:            "Scope",
				Question:          "Which scope?",
				MultiSelect:       true,
				AllowCustomAnswer: true,
				Options: []domain.UserInputQuestionOption{
					{Label: "Backend", Value: "backend"},
					{Label: "Frontend", Value: "frontend"},
				},
			},
			{
				ID:                "notes",
				Header:            "Notes",
				Question:          "Extra notes?",
				AllowCustomAnswer: true,
			},
		},
	}

	fb := newFakeBackend()
	fb.threads["thr_1"].RuntimeRequests = []domain.RuntimeRequest{pendingQuestion}
	m := bootWithOptions(t, fb, 120, 36, WithInitialThread("thr_1"), WithDraftsPath(draftsPath))
	defer m.Close()

	now := time.Now().Add(time.Second)
	m.now = func() time.Time { return now }

	var ticks []draftSaveTickMsg
	m.after = func(_ time.Duration, msg tea.Msg) tea.Cmd {
		if tick, ok := msg.(draftSaveTickMsg); ok {
			ticks = append(ticks, tick)
		}
		return nil
	}

	qRev := func() uint64 { return m.prompt.(dock.Question).Revision() }

	rev := qRev()
	prevTicks := len(ticks)
	next, _ := m.Update(press('1'))
	m = next.(Model)
	if qRev() <= rev {
		t.Fatalf("option pick did not increment question revision: %d", qRev())
	}
	if len(ticks) <= prevTicks {
		t.Fatalf("expected debounce tick on option pick")
	}

	rev = qRev()
	prevTicks = len(ticks)
	next, _ = m.Update(press(tea.KeyTab))
	m = next.(Model)
	if qRev() <= rev {
		t.Fatalf("step change did not increment question revision: %d", qRev())
	}
	if len(ticks) <= prevTicks {
		t.Fatalf("expected debounce tick on step change")
	}

	rev = qRev()
	prevTicks = len(ticks)
	m = typeText(t, m, "x")
	if qRev() <= rev {
		t.Fatalf("custom input did not increment question revision: %d", qRev())
	}
	if len(ticks) <= prevTicks {
		t.Fatalf("expected debounce tick on custom input")
	}

	rev = qRev()
	prevTicks = len(ticks)
	next, _ = m.Update(clipboardImageMsg{path: attachPath, questionRequestID: "req_mut_q"})
	m = next.(Model)
	if qRev() <= rev {
		t.Fatalf("attachment add did not increment question revision: %d", qRev())
	}
	if len(ticks) <= prevTicks {
		t.Fatalf("expected debounce tick on attachment add")
	}

	next, _ = m.Update(press(tea.KeyBackspace))
	m = next.(Model)
	rev = qRev()
	prevTicks = len(ticks)
	next, _ = m.Update(press(tea.KeyBackspace))
	m = next.(Model)
	if qRev() <= rev {
		t.Fatalf("attachment remove did not increment question revision: %d", qRev())
	}
	if len(ticks) <= prevTicks {
		t.Fatalf("expected debounce tick on attachment remove")
	}

	savedModel, saveCmd := m.Update(ticks[len(ticks)-1])
	m = runCmd(t, savedModel.(Model), saveCmd)
	raw, err := os.ReadFile(draftsPath)
	if err != nil {
		t.Fatalf("ReadFile drafts.json: %v", err)
	}
	if !strings.Contains(string(raw), "req_mut_q") {
		t.Fatalf("expected saved question draft in drafts.json, got:\n%s", string(raw))
	}
}

func TestDraftStoreSaveSkipsLockWhenCleanAndEncodesOnlyDirtyEntries(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	draftsPath := filepath.Join(dir, config.DraftsFileName)
	store := newDraftStore(draftsPath)
	clip := newClipboardStore(fakeClipboardReader{data: testPNGBytes(t)})
	defer clip.close()

	stagedImg, err := clip.stageImage(t.Context())
	if err != nil {
		t.Fatalf("stageImage: %v", err)
	}
	cleanDraft := composer.New(ui.Dark())
	cleanDraft, err = cleanDraft.AttachFile(stagedImg)
	if err != nil {
		t.Fatalf("AttachFile: %v", err)
	}

	initialState := draftSnapshotState{
		threads: map[domain.ThreadID]restore{
			"thr_clean": {draft: cleanDraft.Draft()},
			"thr_dirty": {draft: composer.Plain("before")},
		},
		questions: map[domain.RuntimeRequestID]dock.QuestionSnapshot{
			"req_clean": {
				ThreadID:  "thr_clean",
				RequestID: "req_clean",
				Step:      1,
			},
		},
	}
	if _, err := store.Save(initialState, draftDirtySet{all: true}, clip); err != nil {
		t.Fatalf("initial Save: %v", err)
	}

	lockErr := config.WithLock(dir, func(string) error {
		done := make(chan error, 1)
		go func() {
			_, err := store.Save(initialState, draftDirtySet{}, clip)
			done <- err
		}()
		select {
		case err := <-done:
			return err
		case <-time.After(2 * time.Second):
			t.Fatal("draftStore.Save blocked on config.WithLock when no entries were dirty")
			return nil
		}
	})
	if lockErr != nil {
		t.Fatalf("clean Save returned error: %v", lockErr)
	}

	promotedPath := store.promoted[stagedImg]
	if promotedPath == "" {
		t.Fatal("expected stagedImg to be promoted")
	}
	if err := os.Remove(promotedPath); err != nil {
		t.Fatalf("Remove promotedPath: %v", err)
	}

	dirtyOnlyState := draftSnapshotState{
		threads: map[domain.ThreadID]restore{
			"thr_dirty": {draft: composer.Plain("after")},
		},
	}
	dirtySet := draftDirtySet{
		threads: map[domain.ThreadID]uint64{"thr_dirty": 1},
	}
	if _, err := store.Save(dirtyOnlyState, dirtySet, clip); err != nil {
		t.Fatalf("dirty Save: %v", err)
	}

	if store.promoted[stagedImg] != promotedPath {
		t.Fatalf("expected clean entry promotion cache untouched (no re-stat), got %q want %q", store.promoted[stagedImg], promotedPath)
	}
	raw, err := os.ReadFile(draftsPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var saved persistedDraftFile
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if _, ok := saved.Threads["thr_clean"]; !ok {
		t.Fatal("expected clean thread thr_clean preserved")
	}
	if !strings.Contains(string(saved.Threads["thr_dirty"]), "after") {
		t.Fatalf("expected thr_dirty updated, got %s", string(saved.Threads["thr_dirty"]))
	}
	if _, ok := saved.Questions["req_clean"]; !ok {
		t.Fatal("expected clean question req_clean preserved")
	}
	attName, ok := store.attachmentName(promotedPath)
	if !ok {
		t.Fatalf("attachmentName(%q) failed", promotedPath)
	}
	if _, kept := store.previous.attachments[attName]; !kept {
		t.Fatalf("expected clean thread attachment %q retained in previous.attachments", attName)
	}
}

func TestDraftStoreGCAttachmentsUsesInMemoryPayloadAndPreservesOtherProcess(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	draftsPath := filepath.Join(dir, config.DraftsFileName)
	runDir := filepath.Join(dir, config.RunDirName)

	store := newDraftStore(draftsPath)
	if err := os.MkdirAll(store.attachmentsDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	attA := "aaa111.png"
	attB := "bbb222.png"
	pathA := filepath.Join(store.attachmentsDir, attA)
	pathB := filepath.Join(store.attachmentsDir, attB)
	if err := os.WriteFile(pathA, testPNGBytes(t), 0o600); err != nil {
		t.Fatalf("WriteFile A: %v", err)
	}
	if err := os.WriteFile(pathB, testPNGBytes(t), 0o600); err != nil {
		t.Fatalf("WriteFile B: %v", err)
	}

	otherRaw, err := json.Marshal(persistedThreadDraft{
		Draft: composer.DraftSnapshot{
			Value:  "[Attached a.png]",
			Pastes: []composer.PasteSnapshot{{At: 0, Label: "[Attached a.png]", File: pathA}},
		},
	})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	payload, err := store.writeLocked(persistedDraftFile{
		Version: draftFileVersion,
		Threads: map[string]json.RawMessage{"thr_other": otherRaw},
	}, runDir)
	if err != nil {
		t.Fatalf("writeLocked: %v", err)
	}

	if err := os.WriteFile(draftsPath, []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatalf("overwrite drafts.json: %v", err)
	}

	store.gcAttachmentsLocked(map[string]struct{}{attA: {}, attB: {}}, payload)

	if _, err := os.Stat(pathA); err != nil {
		t.Fatalf("expected attA preserved via in-memory payload, err=%v", err)
	}
	if _, err := os.Stat(pathB); !os.IsNotExist(err) {
		t.Fatalf("expected unreferenced attB deleted, err=%v", err)
	}

	clip := newClipboardStore(fakeClipboardReader{data: testPNGBytes(t)})
	defer clip.close()
	stagedImg, err := clip.stageImage(t.Context())
	if err != nil {
		t.Fatalf("stageImage: %v", err)
	}
	comp := composer.New(ui.Dark())
	comp, err = comp.AttachFile(stagedImg)
	if err != nil {
		t.Fatalf("AttachFile: %v", err)
	}

	storeA := newDraftStore(draftsPath)
	storeB := newDraftStore(draftsPath)
	if _, err := storeA.Save(draftSnapshotState{
		threads: map[domain.ThreadID]restore{"thr_other": {draft: comp.Draft()}},
	}, draftDirtySet{threads: map[domain.ThreadID]uint64{"thr_other": 1}}, clip); err != nil {
		t.Fatalf("storeA Save: %v", err)
	}
	if _, err := storeB.Save(draftSnapshotState{
		threads: map[domain.ThreadID]restore{"thr_local": {draft: comp.Draft()}},
	}, draftDirtySet{threads: map[domain.ThreadID]uint64{"thr_local": 1}}, clip); err != nil {
		t.Fatalf("storeB Save: %v", err)
	}
	promoted := storeB.promoted[stagedImg]
	if _, err := storeB.Save(draftSnapshotState{}, draftDirtySet{threads: map[domain.ThreadID]uint64{"thr_local": 2}}, clip); err != nil {
		t.Fatalf("storeB clear Save: %v", err)
	}
	if _, err := os.Stat(promoted); err != nil {
		t.Fatalf("expected attachment referenced by other process preserved, err=%v", err)
	}
}

func TestDraftStoreDirtySaveOverCorruptFileRewritesCleanEntries(t *testing.T) {
	t.Parallel()
	draftsPath := filepath.Join(t.TempDir(), config.DraftsFileName)
	store := newDraftStore(draftsPath)
	if _, err := store.Save(draftSnapshotState{
		threads: map[domain.ThreadID]restore{
			"thr_clean": {draft: composer.Plain("untouched")},
			"thr_dirty": {draft: composer.Plain("before")},
		},
		newThread: &newThreadDraft{draft: composer.Plain("unsent new thread")},
	}, draftDirtySet{all: true}, nil); err != nil {
		t.Fatalf("initial Save: %v", err)
	}
	if err := os.WriteFile(draftsPath, []byte("{"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	quarantined, err := store.Save(draftSnapshotState{
		threads: map[domain.ThreadID]restore{"thr_dirty": {draft: composer.Plain("after")}},
	}, draftDirtySet{threads: map[domain.ThreadID]uint64{"thr_dirty": 1}}, nil)
	if err != nil {
		t.Fatalf("dirty Save: %v", err)
	}
	if backup, err := os.ReadFile(quarantined); err != nil || string(backup) != "{" {
		t.Fatalf("quarantined backup %q = %q, err=%v", quarantined, backup, err)
	}
	raw, err := os.ReadFile(draftsPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	for _, want := range []string{"untouched", "after", "unsent new thread"} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("drafts.json lost %q:\n%s", want, raw)
		}
	}
}
