package composer_test

import (
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/composer"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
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
	t.Parallel()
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
	t.Parallel()
	m, staleScan := newModel().SetRoot(workspace(t, "stale.go"))
	m = rooted(m, workspace(t, "fresh.go"))
	m, _ = m.Update(staleScan())
	m = typeText(m, "@")

	popup := ansi.Strip(strings.Join(m.Popup(60, m.PopupHeight(10)), "\n"))
	if !strings.Contains(popup, "fresh.go") || strings.Contains(popup, "stale.go") {
		t.Fatalf("expected files of the current workspace only, got:\n%s", popup)
	}
}

func TestMentionCompletesFilesFromAdditionalDirsWithPrefix(t *testing.T) {
	t.Parallel()
	primary := workspace(t, "app.go")
	extraParent := t.TempDir()
	backend := filepath.Join(extraParent, "backend")
	if err := os.MkdirAll(filepath.Join(backend, "api"), 0o755); err != nil {
		t.Fatal(err)
	}
	apiFile := filepath.Join(backend, "api", "handler.go")
	if err := os.WriteFile(apiFile, []byte("package api\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	m, scan := newModel().SetRoots(primary, []string{backend})
	if scan != nil {
		m, _ = m.Update(scan())
	}
	m = typeText(m, "inspect @backend/api/hand")

	popup := ansi.Strip(strings.Join(m.Popup(80, m.PopupHeight(10)), "\n"))
	if !strings.Contains(popup, "backend/api/handler.go") {
		t.Fatalf("expected prefixed additional-dir file in popup, got:\n%s", popup)
	}

	m, cmd := m.Accept()
	if cmd != "" {
		t.Fatalf("expected empty command on file completion, got %q", cmd)
	}
	if got := m.Value(); got != "inspect @backend/api/handler.go " {
		t.Fatalf("unexpected display value %q", got)
	}
	if expanded := m.Draft().Text(); expanded != "inspect File "+apiFile+" " {
		t.Fatalf("expected expanded path to point to external file %q, got %q", apiFile, expanded)
	}
}

func TestSlashCompletionRunsCommandsThatNeedNoArguments(t *testing.T) {
	t.Parallel()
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

func TestSlashSuggestionsLeadWithCommonActionsAndFollowTheQuery(t *testing.T) {
	t.Parallel()
	commands := []keymap.Command{
		{Slash: "new-project", Args: strings.Repeat("optional ", 8), SearchOnly: true},
		{Slash: "models", Title: "Switch model"},
		{Slash: "new", Title: "New thread", Suggested: true},
	}
	m := typeText(newModel().WithCommands(commands), "/")
	rows := m.Popup(44, 3)
	if len(rows) < 2 || !strings.Contains(ansi.Strip(rows[0]), "New thread") || !strings.Contains(ansi.Strip(rows[1]), "Switch model") {
		t.Fatalf("expected suggested and common actions with descriptions, got %q", rows)
	}
	if _, cmd := typeText(m.Move(1), "new").Accept(); cmd != "/new" {
		t.Fatalf("the exact match should replace the previous selection, got %q", cmd)
	}
	if _, cmd := typeText(newModel().WithCommands(commands), "/new-p").Accept(); cmd != "/new-project" {
		t.Fatalf("expected the less common command by prefix, got %q", cmd)
	}
}

func TestSlashCompletionMatchesAliasesWithoutDuplicates(t *testing.T) {
	t.Parallel()
	cases := []struct {
		typed string
		want  string
	}{
		{"/ex", "/quit"},
		{"/fast", "/speed"},
		{"/sess", "/threads"},
		{"/roll", "/undo"},
		{"/model", "/models"},
	}
	for _, tc := range cases {
		m := typeText(newModel(), tc.typed)
		if !m.Completing() {
			t.Fatalf("expected popup for %q", tc.typed)
		}
		popup := ansi.Strip(strings.Join(m.Popup(60, m.PopupHeight(10)), "\n"))
		if !strings.Contains(popup, tc.want) {
			t.Fatalf("typing %q should suggest %q, got:\n%s", tc.typed, tc.want, popup)
		}
		if strings.Count(popup, tc.want) != 1 {
			t.Fatalf("typing %q duplicated %q in popup:\n%s", tc.typed, tc.want, popup)
		}
	}
}

func TestRecallWalksHistoryOnlyFromAnEmptyPrompt(t *testing.T) {
	t.Parallel()
	m := newModel().Record(composer.Plain("first")).Record(composer.Plain("second")).Record(composer.Plain("/help"))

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
	t.Parallel()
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
	t.Parallel()
	meta := composer.Meta{Mode: "Build", Model: "model-a"}
	m := newModel().Resize(60, 3)
	empty := len(m.Box(60, false, meta).Lines)
	two := len(m.SetValue("a\nb").Box(60, false, meta).Lines)
	many := len(m.SetValue(strings.Repeat("line\n", 20)).Box(60, false, meta).Lines)
	if two != empty+1 || many != empty+2 {
		t.Fatalf("got heights empty=%d two=%d many=%d", empty, two, many)
	}
}

func paste(m composer.Model, content string) composer.Model {
	m, _ = m.Update(tea.PasteMsg{Content: content})
	return m
}

func press(m composer.Model, key tea.KeyPressMsg) composer.Model {
	m, _ = m.Update(key)
	return m
}

func TestLargePastesAreSummarizedAndExpandedWhenSent(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 151)
	m := typeText(newModel(), "compare ")
	m = paste(m, "one\r\ntwo\rthree\x1b")
	m = typeText(m, " with ")
	m = paste(m, "a\nb\nc")
	m = typeText(m, " and ")
	m = paste(m, long)
	m = paste(m, " short\npaste")

	want := "compare [Pasted ~3 lines] with [Pasted ~3 lines #2] and [Pasted ~1 line] short\npaste"
	if got := m.Draft().Value(); got != want {
		t.Fatalf("expected summaries in the editor, got %q", got)
	}
	sent := "compare one\ntwo\nthree with a\nb\nc and " + long + " short\npaste"
	if got := m.Draft().Text(); got != sent {
		t.Fatalf("expected the pasted content when sent, got %q", got)
	}
}

func TestMovingAcrossPasteLabelsKeepsTheirContentsWhenTyping(t *testing.T) {
	t.Parallel()
	m := paste(typeText(newModel(), "考慮 "), "alpha\nbeta\ngamma")
	m = press(m, tea.KeyPressMsg{Code: tea.KeyLeft})
	m = typeText(m, "these lines ")
	m = press(m, tea.KeyPressMsg{Code: tea.KeyRight})
	m = typeText(m, " please")
	if got := m.Draft().Text(); got != "考慮 these lines alpha\nbeta\ngamma please" {
		t.Fatalf("editing around the summary lost the paste: %q", got)
	}
}

func TestDeletingIntoAPasteSummaryRemovesAllOfIt(t *testing.T) {
	t.Parallel()
	pasted := func() composer.Model { return paste(typeText(newModel(), "see "), "a\nb\nc") }
	left := func(m composer.Model, count int) composer.Model {
		for range count {
			m = press(m, tea.KeyPressMsg{Code: tea.KeyLeft})
		}
		return m
	}
	cases := map[string]struct {
		model composer.Model
		want  string
	}{
		"backspace":       {press(pasted(), tea.KeyPressMsg{Code: tea.KeyBackspace}), "see "},
		"word backward":   {press(typeText(pasted(), "  "), tea.KeyPressMsg{Code: 'w', Mod: tea.ModCtrl}), "see "},
		"delete forward":  {press(left(typeText(pasted(), "!"), 2), tea.KeyPressMsg{Code: tea.KeyDelete}), "see !"},
		"plain backspace": {press(typeText(pasted(), "ok"), tea.KeyPressMsg{Code: tea.KeyBackspace}), "see [Pasted ~3 lines]o"},
	}
	for name, tc := range cases {
		if got := tc.model.Draft().Value(); got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}

func TestStashAndHistoryKeepPastedContent(t *testing.T) {
	t.Parallel()
	m := paste(newModel(), "a\nb\nc")
	m, _ = m.Stash()
	if !m.Empty() {
		t.Fatalf("expected an empty editor after stashing, got %q", m.Value())
	}
	m, _ = m.Stash()
	if got := m.Draft().Text(); got != "a\nb\nc" {
		t.Fatalf("a restored stash lost the paste: %q", got)
	}
	m = m.Record(m.Draft()).Reset()
	m, _ = m.Recall(-1)
	if got := m.Draft(); got.Value() != "[Pasted ~3 lines]" || got.Text() != "a\nb\nc" {
		t.Fatalf("a recalled prompt lost the paste: %q %q", got.Value(), got.Text())
	}
}

func TestPastedFilePathsBecomeAttachments(t *testing.T) {
	t.Parallel()
	root := workspace(t, "diagram.png", "main.go")
	outside := workspace(t, "crash report.log", "shot.PNG")
	image := filepath.Join(root, "diagram.png")
	source := filepath.Join(root, "main.go")
	report := filepath.Join(outside, "crash report.log")
	shot := filepath.Join(outside, "shot.PNG")

	for pasted, want := range map[string]string{
		image:                                 image,
		"'" + report + "'":                    report,
		`"` + report + `"`:                    report,
		strings.ReplaceAll(report, " ", `\ `): report,
		(&url.URL{Scheme: "file", Path: report}).String(): report,
		shot + "\n":                          shot,
		source:                               "",
		outside:                              "",
		filepath.Join(outside, "absent.png"): "",
		"diagram.png":                        "",
		"open " + shot:                       "",
	} {
		draft := paste(rooted(newModel(), root), pasted).Draft()
		if want == "" {
			if len(draft.Files()) != 0 || draft.Text() != pasted {
				t.Errorf("%q should stay text, got %q with files %v", pasted, draft.Text(), draft.Files())
			}
			continue
		}
		label := "[Attached " + filepath.Base(want) + "]"
		if draft.Text() != label || !slices.Equal(draft.Files(), []string{want}) {
			t.Errorf("%q should attach %s, got %q with files %v", pasted, want, draft.Text(), draft.Files())
		}
	}

	m := paste(paste(rooted(newModel(), root), image), image)
	if got := m.Draft().Files(); !slices.Equal(got, []string{image, image}) {
		t.Fatalf("expected both pasted attachments, got %v", got)
	}
	m = press(m, tea.KeyPressMsg{Code: tea.KeyBackspace})
	if got := m.Draft(); got.Value() != "[Attached diagram.png]" || !slices.Equal(got.Files(), []string{image}) {
		t.Fatalf("deleting a chip should drop its attachment, got %q %v", got.Value(), got.Files())
	}
}

func TestQueuedAttachmentsWithTheSameNameStayIndividuallyRemovable(t *testing.T) {
	t.Parallel()
	files := []domain.ChatAttachment{{Name: "log.txt", ID: "first"}, {Name: "log.txt", ID: "second"}}
	first := newModel().Restore(composer.FromMessage("", files[:1]))
	path := filepath.Join(workspace(t, "log.txt"), "log.txt")
	before := paste(press(first, tea.KeyPressMsg{Code: tea.KeyHome}), path)
	order, paths := before.Draft().QueueFiles()
	if !slices.Equal(order, []string{domain.NewAttachmentSlot, "first"}) || !slices.Equal(paths, []string{path}) {
		t.Fatalf("prepended file moved: %v %v", order, paths)
	}
	m := newModel().Restore(composer.FromMessage("", files))
	m = press(press(m, tea.KeyPressMsg{Code: tea.KeyHome}), tea.KeyPressMsg{Code: tea.KeyDelete})
	if kept, _ := m.Draft().QueueFiles(); !slices.Equal(kept, []string{"second"}) {
		t.Fatalf("kept %v", kept)
	}
	saved := strings.TrimSpace(m.Draft().Text())
	reopened := newModel().Restore(composer.FromMessage(saved, files[1:]))
	if reopened.Value() != saved || !press(reopened, tea.KeyPressMsg{Code: tea.KeyBackspace}).Empty() {
		t.Fatal("reopening the edit duplicated the remaining file label")
	}
}

func TestRetypingADeletedChipLabelDoesNotRestoreItsContent(t *testing.T) {
	t.Parallel()
	root := workspace(t)
	notes := filepath.Join(workspace(t, "notes.txt"), "notes.txt")
	chip := func(content string) composer.Model { return paste(rooted(newModel(), root), content) }
	backspace, home, del := tea.KeyPressMsg{Code: tea.KeyBackspace}, tea.KeyPressMsg{Code: tea.KeyHome}, tea.KeyPressMsg{Code: tea.KeyDelete}
	for name, tc := range map[string]struct {
		model composer.Model
		want  string
	}{
		"attachment pasted back":                    {paste(typeText(press(chip(notes), backspace), "see "), "[Attached notes.txt]"), "see [Attached notes.txt]"},
		"attachment typed back":                     {typeText(press(chip(notes), backspace), "see [Attached notes.txt]"), "see [Attached notes.txt]"},
		"text paste typed back":                     {typeText(press(chip("secret\nb\nc"), backspace), "see [Pasted ~3 lines]"), "see [Pasted ~3 lines]"},
		"attachment deleted after typing its label": {press(press(typeText(chip(notes), " see [Attached notes.txt]"), home), del), " see [Attached notes.txt]"},
		"text paste deleted after typing its label": {press(press(typeText(chip("secret\nb\nc"), " see [Pasted ~3 lines]"), home), del), " see [Pasted ~3 lines]"},
	} {
		if got := tc.model.Draft(); got.Value() != tc.want || got.Text() != tc.want || len(got.Files()) != 0 {
			t.Errorf("%s: expected literal text %q without files, got %q sent as %q with files %v", name, tc.want, got.Value(), got.Text(), got.Files())
		}
	}
}

func TestPasteRejectedByAFullComposerLeavesNoHiddenContent(t *testing.T) {
	t.Parallel()
	root := workspace(t)
	notes := filepath.Join(workspace(t, "notes.txt"), "notes.txt")
	full := strings.Repeat("x\n", 9999) + strings.Repeat("y", 40)
	for name, content := range map[string]string{
		"text":       "SECRET\nb\nc\nd\ne\nf",
		"attachment": notes,
	} {
		m := paste(rooted(newModel(), root).Restore(composer.Plain(full)), content)
		if got := m.Draft(); got.Value() != full || got.Text() != full || len(got.Files()) != 0 {
			t.Errorf("%s: a paste the composer could not fit must not be sent, got value changed=%v text changed=%v files %v", name, got.Value() != full, got.Text() != full, got.Files())
		}
	}
}

func TestMultilineHistoryRecallAllowsLineNavigation(t *testing.T) {
	t.Parallel()
	m := newModel().
		Record(composer.Plain("older prompt")).
		Record(composer.Plain("line one\nline two"))

	m, ok := m.Recall(-1)
	if !ok || m.Value() != "line one\nline two" {
		t.Fatalf("expected multiline prompt recalled, got ok=%v value=%q", ok, m.Value())
	}
	if _, ok := m.Recall(-1); ok {
		t.Fatal("Recall(-1) must yield to cursor line movement when not on the first line")
	}
	m = press(m, tea.KeyPressMsg{Code: tea.KeyUp})
	if _, ok := m.Recall(1); ok {
		t.Fatal("Recall(1) must yield to cursor line movement when not on the last line")
	}
	m, ok = m.Recall(-1)
	if !ok || m.Value() != "older prompt" {
		t.Fatalf("Recall(-1) on the first line should step to earlier history, got ok=%v value=%q", ok, m.Value())
	}
}

func TestGitFilesRespectsGitignoreAndAttachFile(t *testing.T) {
	t.Parallel()
	root := workspace(t, ".gitignore", "src/app.go", "ignored.log")
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("ignored.log\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "-C", root, "init", "-q")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}

	m := rooted(newModel(), root)
	m = typeText(m, "@")
	popup := ansi.Strip(strings.Join(m.Popup(60, m.PopupHeight(10)), "\n"))
	if !strings.Contains(popup, "src/app.go") || strings.Contains(popup, "ignored.log") {
		t.Fatalf("expected git ls-files to include src/app.go and exclude ignored.log, got:\n%s", popup)
	}

	m = m.Reset()
	attached, err := m.AttachFile("src/app.go")
	if err != nil {
		t.Fatalf("AttachFile relative: %v", err)
	}
	wantPath := filepath.Join(root, "src", "app.go")
	if !slices.Equal(attached.Draft().Files(), []string{wantPath}) {
		t.Fatalf("expected %s attached, got %v", wantPath, attached.Draft().Files())
	}
	if _, err := m.AttachFile("does-not-exist.txt"); err == nil {
		t.Fatal("expected error for missing file")
	}
}

func TestLargeSingleLinePasteShowsInlineSizeAndSendsAllText(t *testing.T) {
	t.Parallel()
	text := strings.Repeat("z", 32768)
	draft := paste(newModel(), text).Draft()
	if !strings.Contains(draft.Value(), "Inline") || !strings.Contains(draft.Value(), "32768") || draft.Text() != text || len(draft.Files()) != 0 {
		t.Fatalf("paste label %q, sent %d bytes with %d files", draft.Value(), len(draft.Text()), len(draft.Files()))
	}
}

func TestDraftWithoutUnreadableFilesPreservesTextAndReadableAttachments(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	keepPath := filepath.Join(dir, "keep.txt")
	missingPath := filepath.Join(dir, "missing.txt")
	if err := os.WriteFile(keepPath, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}

	draft := composer.FromMessage("check [Attached missing.txt] and [Attached keep.txt]", []domain.ChatAttachment{
		{ID: "att_missing", Name: "missing.txt", Path: missingPath},
		{ID: "att_keep", Name: "keep.txt", Path: keepPath},
	})
	filtered, skipped := draft.WithoutUnreadableFiles()
	if !slices.Equal(skipped, []string{missingPath}) {
		t.Fatalf("expected missing.txt skipped, got %v", skipped)
	}
	if !slices.Equal(filtered.Files(), []string{keepPath}) {
		t.Fatalf("expected keep.txt preserved, got %v", filtered.Files())
	}
	if filtered.Value() != "check and [Attached keep.txt]" {
		t.Fatalf("unexpected filtered value %q", filtered.Value())
	}
	order, paths := filtered.QueueFiles()
	if !slices.Equal(order, []string{"att_keep"}) || len(paths) != 0 {
		t.Fatalf("expected stored attachment id preserved, got order=%v paths=%v", order, paths)
	}

	onlyMissing := composer.FromMessage("plain prompt", []domain.ChatAttachment{
		{ID: "att_missing", Name: "missing.txt", Path: missingPath},
	})
	filteredOnly, skippedOnly := onlyMissing.WithoutUnreadableFiles()
	if !slices.Equal(skippedOnly, []string{missingPath}) || len(filteredOnly.Files()) != 0 || filteredOnly.Value() != "plain prompt" {
		t.Fatalf("unexpected result when only attachment is missing: value=%q files=%v skipped=%v", filteredOnly.Value(), filteredOnly.Files(), skippedOnly)
	}
}

func TestWithEditedTextNormalizesNewlinesAndReanchorsAttachments(t *testing.T) {
	t.Parallel()
	root := workspace(t, "diagram.png")
	outside := workspace(t, "notes.txt")
	diagram := filepath.Join(root, "diagram.png")
	notes := filepath.Join(outside, "notes.txt")

	m := rooted(newModel(), root)
	m = typeText(m, "compare ")
	m = paste(m, "line1\nline2\nline3")
	m = typeText(m, " with ")
	m = paste(m, diagram)
	m = typeText(m, " and ")
	m = paste(m, notes)

	edited := m.Draft().WithEditedText("line1\r\nline2 updated\r\nline3\r\n[Attached notes.txt] before [Attached diagram.png]\r\n")
	wantValue := "line1\nline2 updated\nline3\n[Attached notes.txt] before [Attached diagram.png]"
	if edited.Value() != wantValue || edited.Text() != wantValue {
		t.Fatalf("got value=%q text=%q, want %q", edited.Value(), edited.Text(), wantValue)
	}
	if !slices.Equal(edited.Files(), []string{notes, diagram}) {
		t.Fatalf("expected reordered attachments [%s %s], got %v", notes, diagram, edited.Files())
	}

	restored := newModel().Restore(edited)
	restored = press(restored, tea.KeyPressMsg{Code: tea.KeyBackspace})
	if got := restored.Draft(); got.Value() != "line1\nline2 updated\nline3\n[Attached notes.txt] before " || !slices.Equal(got.Files(), []string{notes}) {
		t.Fatalf("re-anchored chip should erase atomically, got %q files=%v", got.Value(), got.Files())
	}

	twoTrailing := composer.Plain("seed").WithEditedText("keep blank line\r\n\r\n")
	if twoTrailing.Value() != "keep blank line\n" {
		t.Fatalf("expected exactly one trailing newline stripped, got %q", twoTrailing.Value())
	}

	queued := composer.FromMessage("check", []domain.ChatAttachment{
		{Name: "log.txt", ID: "first"},
		{Name: "log.txt", ID: "second"},
	})
	keptSecond := queued.WithEditedText("only [Attached log.txt #2]\n")
	order, paths := keptSecond.QueueFiles()
	if !slices.Equal(order, []string{"second"}) || len(paths) != 0 {
		t.Fatalf("deleting first duplicate label must keep only second stored attachment, got order=%v paths=%v", order, paths)
	}
}

func TestSetPaletteUpdatesStylesAndPreservesDraft(t *testing.T) {
	t.Parallel()
	m := typeText(newModel(), "keep my draft")
	darkFrame := strings.Join(m.Box(60, false, composer.Meta{Mode: "Build", Accent: ui.Dark().Build}).Lines, "\n")
	lightModel := m.SetPalette(ui.Light())
	if lightModel.Value() != "keep my draft" {
		t.Fatalf("SetPalette lost draft: %q", lightModel.Value())
	}
	lightFrame := strings.Join(lightModel.Box(60, false, composer.Meta{Mode: "Build", Accent: ui.Light().Build}).Lines, "\n")
	if darkFrame == lightFrame {
		t.Fatal("expected SetPalette to update rendered composer styles")
	}
}

func TestPrefixFilteredRecallCyclesMatchesAndRestoresDraft(t *testing.T) {
	t.Parallel()
	m := newModel().
		Record(composer.Plain("fix auth bug")).
		Record(composer.Plain("refactor parser")).
		Record(composer.Plain("Fix auth tests"))

	m = typeText(m, "fix")
	m, ok := m.Recall(-1)
	if !ok || m.Value() != "Fix auth tests" {
		t.Fatalf("expected newest prefix match, got ok=%v value=%q", ok, m.Value())
	}
	m, ok = m.Recall(-1)
	if !ok || m.Value() != "fix auth bug" {
		t.Fatalf("expected older prefix match skipping non-matching entry, got ok=%v value=%q", ok, m.Value())
	}
	m, ok = m.Recall(-1)
	if !ok || m.Value() != "fix auth bug" {
		t.Fatalf("expected recall to stay on oldest match, got ok=%v value=%q", ok, m.Value())
	}
	m, ok = m.Recall(1)
	if !ok || m.Value() != "Fix auth tests" {
		t.Fatalf("expected newer prefix match on Down, got ok=%v value=%q", ok, m.Value())
	}
	m, ok = m.Recall(1)
	if !ok || m.Value() != "fix" {
		t.Fatalf("expected original draft restored past newest match, got ok=%v value=%q", ok, m.Value())
	}
	if _, ok := m.Recall(1); ok {
		t.Fatal("expected Down after exiting recall to be unhandled")
	}

	m, ok = m.Recall(-1)
	if !ok || m.Value() != "Fix auth tests" {
		t.Fatalf("expected recall to work again after exit, got ok=%v value=%q", ok, m.Value())
	}
	m = typeText(m, " extra")
	if _, ok := m.Recall(-1); ok {
		t.Fatal("expected editing recalled entry to reset recall state and fail unmatched prefix")
	}
}

func TestMultilineDraftAllowsCursorMovementBeforePrefixRecall(t *testing.T) {
	t.Parallel()
	m := newModel().
		Record(composer.Plain("fix auth\nsecond line full")).
		Record(composer.Plain("unrelated prompt"))

	m = typeText(m, "fix auth")
	m = m.Newline()
	m = typeText(m, "sec")

	if _, ok := m.Recall(-1); ok {
		t.Fatal("Recall(-1) must yield to cursor movement when draft cursor is not on the first line")
	}
	m = press(m, tea.KeyPressMsg{Code: tea.KeyUp})
	m, ok := m.Recall(-1)
	if !ok || m.Value() != "fix auth\nsecond line full" {
		t.Fatalf("expected multiline prefix match from first line, got ok=%v value=%q", ok, m.Value())
	}
	m, ok = m.Recall(1)
	if !ok || m.Value() != "fix auth\nsec" {
		t.Fatalf("expected multiline draft restored on Down from last line, got ok=%v value=%q", ok, m.Value())
	}
}

func TestRedactedSecretPillsNeverExpandAndUndoRestoresRawPaste(t *testing.T) {
	t.Parallel()
	const pill = "[Secret OPENAI_API_KEY: /tmp/secret-1]"
	rawSecret := "OPENAI_API_KEY=" + "sk-proj-" + "abcdefghijklmnopqrstuvwxyz123456"

	m := typeText(newModel(), "use ")

	m = m.InsertRedacted([]composer.RedactedSegment{
		{Text: pill, Raw: rawSecret, Redacted: true, RedactionID: "r0000000000000001", TempPath: "/tmp/secret-1"},
		{Text: " now"},
	})

	draft := m.Draft()
	if draft.Value() != "use "+pill+" now" {
		t.Fatalf("draft.Value() = %q", draft.Value())
	}
	if draft.Text() != "use "+pill+" now" {
		t.Fatalf("draft.Text() = %q, must not expand redacted pill", draft.Text())
	}
	if len(draft.Files()) != 0 {
		t.Fatalf("redacted secret pill must not become a chat file attachment, got %v", draft.Files())
	}

	stashed, _ := m.Stash()
	restored, _ := stashed.Stash()
	if restored.Draft().Text() != "use "+pill+" now" {
		t.Fatalf("stashed/restored text = %q", restored.Draft().Text())
	}

	recorded := restored.Record(restored.Draft()).Reset()
	recalled, ok := recorded.Recall(-1)
	if !ok || recalled.Draft().Text() != "use "+pill+" now" {
		t.Fatalf("recalled text = %q (ok=%v)", recalled.Draft().Text(), ok)
	}

	undone, tempPath, ok := m.UndoLatestRedacted()
	if !ok {
		t.Fatal("expected UndoLatestRedacted to restore pill")
	}
	if tempPath != "/tmp/secret-1" {
		t.Fatalf("tempPath = %q, want /tmp/secret-1", tempPath)
	}
	if undone.Draft().Text() != "use "+rawSecret+" now" {
		t.Fatalf("UndoLatestRedacted text = %q, want %q", undone.Draft().Text(), "use "+rawSecret+" now")
	}

	erased := m.Restore(draft)
	for range len(" now") {
		erased = press(erased, tea.KeyPressMsg{Code: tea.KeyLeft})
	}
	erased = press(erased, tea.KeyPressMsg{Code: tea.KeyBackspace})
	if erased.Draft().Value() != "use  now" {
		t.Fatalf("expected backspace at pill edge to erase whole pill, got %q", erased.Draft().Value())
	}

	recalledForPaste := newModel().
		Record(composer.Plain("fix auth bug")).
		Record(composer.Plain("fix auth tests"))
	recalledForPaste = typeText(recalledForPaste, "fix")
	recalledForPaste, ok = recalledForPaste.Recall(-1)
	if !ok || recalledForPaste.Value() != "fix auth tests" {
		t.Fatalf("expected prefix recall match, got ok=%v value=%q", ok, recalledForPaste.Value())
	}
	recalledForPaste = recalledForPaste.InsertRedacted([]composer.RedactedSegment{
		{Text: " with "},
		{Text: pill, Raw: rawSecret, Redacted: true, RedactionID: "r0000000000000002", TempPath: "/tmp/secret-1"},
	})
	if _, ok := recalledForPaste.Recall(1); ok {
		t.Fatal("InsertRedacted must clear active recall state")
	}
	if _, ok := recalledForPaste.Recall(-1); ok {
		t.Fatal("InsertRedacted must clear recall query so unmatched text does not cycle stale prefix matches")
	}
}

func TestPendingRedactedPillsResolveFailAndUndoInPlace(t *testing.T) {
	t.Parallel()
	raw1 := "OPENAI_API_KEY=" + "sk-proj-" + "abcdefghijklmnopqrstuvwxyz123456"
	raw2 := "GITHUB_TOKEN=" + "ghp_" + "ABCDEFGHIJKLMNOPQRSTUVWXYZ1234567890"

	m := newModel().InsertRedacted([]composer.RedactedSegment{
		{Text: "[Redacting OPENAI_API_KEY…]", Raw: raw1, Redacted: true, RedactionID: "r0000000000000001", Pending: true},
	})
	if !m.HasPendingRedaction() {
		t.Fatal("expected pending redaction")
	}

	// Type after pending pill, move cursor before it, and type prefix.
	m = typeText(m, " suffix")
	for range len(" suffix") + 1 {
		m = press(m, tea.KeyPressMsg{Code: tea.KeyLeft})
	}
	m = typeText(m, "prefix ")
	// Move cursor to between "suf" and "fix".
	for range len(" suf") + 1 {
		m = press(m, tea.KeyPressMsg{Code: tea.KeyRight})
	}

	resolved, ok := m.ResolveRedaction("r0000000000000001", "[Secret OPENAI_API_KEY: /tmp/s1]", "/tmp/s1")
	if !ok {
		t.Fatal("expected ResolveRedaction to succeed")
	}
	if resolved.HasPendingRedaction() {
		t.Fatal("expected pending flag cleared after resolve")
	}
	if got := resolved.Draft().Text(); got != "prefix [Secret OPENAI_API_KEY: /tmp/s1] suffix" {
		t.Fatalf("resolved text = %q", got)
	}
	// Cursor should still be between "suf" and "fix".
	resolved = typeText(resolved, "X")
	if got := resolved.Draft().Text(); got != "prefix [Secret OPENAI_API_KEY: /tmp/s1] sufXfix" {
		t.Fatalf("cursor not preserved across resolve, got %q", got)
	}

	// Insert a second pending pill and mark it failed.
	resolved = resolved.InsertRedacted([]composer.RedactedSegment{
		{Text: " "},
		{Text: "[Redacting GITHUB_TOKEN…]", Raw: raw2, Redacted: true, RedactionID: "r0000000000000002", Pending: true},
	})
	failed, ok := resolved.FailRedaction("r0000000000000002", "[Secret GITHUB_TOKEN: redaction failed]")
	if !ok || !failed.HasFailedRedaction() {
		t.Fatalf("expected FailRedaction to mark pill failed (ok=%v)", ok)
	}

	// Undo restores latest pill (raw2) first, then raw1.
	afterFirstUndo, path2, ok := failed.UndoLatestRedacted()
	if !ok || path2 != "" {
		t.Fatalf("first undo = (path=%q, ok=%v), want empty path and ok=true", path2, ok)
	}
	if afterFirstUndo.HasFailedRedaction() {
		t.Fatal("expected failed flag cleared after undoing failed pill")
	}
	if !strings.Contains(afterFirstUndo.Draft().Text(), raw2) {
		t.Fatalf("expected raw2 restored in place, got %q", afterFirstUndo.Draft().Text())
	}

	afterSecondUndo, path1, ok := afterFirstUndo.UndoLatestRedacted()
	if !ok || path1 != "/tmp/s1" {
		t.Fatalf("second undo = (path=%q, ok=%v), want /tmp/s1 and ok=true", path1, ok)
	}
	if !strings.Contains(afterSecondUndo.Draft().Text(), raw1) || !strings.Contains(afterSecondUndo.Draft().Text(), "prefix ") {
		t.Fatalf("expected raw1 restored with surrounding text preserved, got %q", afterSecondUndo.Draft().Text())
	}
	if _, _, ok := afterSecondUndo.UndoLatestRedacted(); ok {
		t.Fatal("expected no more redacted pills to undo")
	}
}

func TestMentionCompletesDirectoryAndLineRangesAndKeepsScanFilesRegularOnly(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for name, content := range map[string]string{
		"internal/app.go":         "line1\nline2\nline3\nline4\nline5\n",
		"internal/sub/helper.go":  "package sub\n",
		"node_modules/ignored.js": "ignored\n",
	} {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	scanned := composer.ScanFiles(root)
	for _, entry := range scanned {
		if strings.HasSuffix(entry, "/") {
			t.Fatalf("ScanFiles must return regular files only, got directory %q in %v", entry, scanned)
		}
	}

	dirModel := typeText(rooted(newModel(), root), "inspect @internal/sub/")
	dirPopup := ansi.Strip(strings.Join(dirModel.Popup(80, dirModel.PopupHeight(10)), "\n"))
	if !strings.Contains(dirPopup, "internal/sub/") {
		t.Fatalf("expected internal/sub/ in popup, got:\n%s", dirPopup)
	}
	dirModel, _ = dirModel.Accept()
	if got := dirModel.Value(); got != "inspect @internal/sub/ " {
		t.Fatalf("unexpected directory chip display %q", got)
	}
	dirExpanded := dirModel.Draft().Text()
	wantDirHeader := "Directory " + filepath.Join(root, "internal", "sub")
	if !strings.Contains(dirExpanded, wantDirHeader) || !strings.Contains(dirExpanded, "helper.go") {
		t.Fatalf("expected formatted directory ref in %q", dirExpanded)
	}

	for _, tc := range []struct {
		query  string
		suffix string
		want   string
	}{
		{query: "check @internal/app.go#L2-L4", suffix: "#L2-L4", want: "File " + filepath.Join(root, "internal", "app.go") + " (lines 2-4)\n2: line2\n3: line3\n4: line4"},
		{query: "check @internal/app.go#2-3", suffix: "#2-3", want: "File " + filepath.Join(root, "internal", "app.go") + " (lines 2-3)\n2: line2\n3: line3"},
	} {
		m := typeText(rooted(newModel(), root), tc.query)
		popup := ansi.Strip(strings.Join(m.Popup(80, m.PopupHeight(10)), "\n"))
		if !strings.Contains(popup, "internal/app.go") {
			t.Fatalf("expected file match for %q, got:\n%s", tc.query, popup)
		}
		for _, row := range m.Popup(80, m.PopupHeight(10)) {
			stripped := strings.TrimSpace(strings.Trim(ansi.Strip(row), "┃"))
			if strings.HasSuffix(stripped, "/") {
				t.Fatalf("line-range query %q must exclude directories, got row %q", tc.query, stripped)
			}
		}
		m, _ = m.Accept()
		wantDisplay := "check @internal/app.go" + tc.suffix + " "
		if got := m.Value(); got != wantDisplay {
			t.Fatalf("display for %q = %q, want %q", tc.query, got, wantDisplay)
		}
		if got := m.Draft().Text(); got != "check "+tc.want+" " {
			t.Fatalf("expanded text for %q = %q, want %q", tc.query, got, "check "+tc.want+" ")
		}
	}
}

func TestInvalidRangeDoesNotChangeTheReferencedFile(t *testing.T) {
	t.Parallel()
	root := workspace(t, "pkg/main.go")
	m := rooted(newModel(), root)
	query := "review @pkg/main.go#L99"
	accepted, _ := typeText(m, query).Accept()
	if got := accepted.Draft().Text(); got != query {
		t.Fatalf("failed range changed the prompt to %q", got)
	}
	accepted = accepted.WithChoices(nil)
	popup := ansi.Strip(strings.Join(accepted.Popup(100, accepted.PopupHeight(10)), "\n"))
	if !strings.Contains(popup, "line 99") {
		t.Fatalf("missing range error in %q", popup)
	}
	if typeText(rooted(newModel(), root), "@pkg/#L1").Completing() {
		t.Fatal("a directory range suggested a file inside the directory")
	}
}

func TestMentionCompletesDirectoriesFromAdditionalDirsWithPrefix(t *testing.T) {
	t.Parallel()
	primary := workspace(t, "main.go")
	extraParent := t.TempDir()
	backend := filepath.Join(extraParent, "backend")
	apiDir := filepath.Join(backend, "api")
	if err := os.MkdirAll(apiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "handler.go"), []byte("package api\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	m, scan := newModel().SetRoots(primary, []string{backend})
	if scan != nil {
		m, _ = m.Update(scan())
	}
	m = typeText(m, "review @backend/api/")
	popup := ansi.Strip(strings.Join(m.Popup(80, m.PopupHeight(10)), "\n"))
	if !strings.Contains(popup, "backend/api/") {
		t.Fatalf("expected prefixed additional-dir directory in popup, got:\n%s", popup)
	}
	m, _ = m.Accept()
	if got := m.Value(); got != "review @backend/api/ " {
		t.Fatalf("unexpected display %q", got)
	}
	expanded := m.Draft().Text()
	if !strings.Contains(expanded, "Directory "+apiDir) || !strings.Contains(expanded, "handler.go") {
		t.Fatalf("expected external directory ref for %q, got %q", apiDir, expanded)
	}
}

func TestComposerDetailsShowsAdditionalDirBadgeAndPreservesOnNarrowWidth(t *testing.T) {
	t.Parallel()
	m := newModel()
	base := composer.Meta{
		Mode:       "Build",
		Accent:     ui.Dark().Build,
		Model:      "claude-opus-4-6-very-long-model-name",
		Provider:   "Anthropic",
		Permission: "full access",
	}

	zeroLine := ansi.Strip(m.Box(100, false, base).Lines[3])
	if strings.Contains(zeroLine, "dir") {
		t.Fatalf("expected no directory badge when AdditionalDirs is 0, got %q", zeroLine)
	}

	one := base
	one.AdditionalDirs = 1
	oneLine := ansi.Strip(m.Box(100, false, one).Lines[3])
	if !strings.Contains(oneLine, "full access · +1 dir") {
		t.Fatalf("expected '+1 dir' badge alongside permission, got %q", oneLine)
	}

	two := base
	two.AdditionalDirs = 2
	twoLine := ansi.Strip(m.Box(100, false, two).Lines[3])
	if !strings.Contains(twoLine, "full access · +2 dirs") {
		t.Fatalf("expected '+2 dirs' badge alongside permission, got %q", twoLine)
	}

	narrowLine := ansi.Strip(m.Box(48, false, two).Lines[3])
	if strings.Contains(narrowLine, "Anthropic") {
		t.Fatalf("expected provider dropped on narrow width, got %q", narrowLine)
	}
	if !strings.Contains(narrowLine, "full access") || !strings.Contains(narrowLine, "+2 dirs") {
		t.Fatalf("expected permission and dir badge preserved on narrow width, got %q", narrowLine)
	}
}

func TestMentionIndexesAdditionalDirsPastPrimaryFileLimit(t *testing.T) {
	t.Parallel()
	primary := t.TempDir()
	for i := range 5005 {
		name := filepath.Join(primary, "f"+strings.Repeat("0", 4-len(strconv.Itoa(i)))+strconv.Itoa(i)+".txt")
		if err := os.WriteFile(name, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	extraParent := t.TempDir()
	extra := filepath.Join(extraParent, "shared-lib")
	if err := os.MkdirAll(extra, 0o755); err != nil {
		t.Fatal(err)
	}
	extraFile := filepath.Join(extra, "helper.go")
	if err := os.WriteFile(extraFile, []byte("package shared\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	m, scan := newModel().SetRoots(primary, []string{extra})
	if scan == nil {
		t.Fatal("expected scan command from SetRoots")
	}
	m, _ = m.Update(scan())

	rootMention := typeText(m, "@shared-lib/")
	rootPopup := ansi.Strip(strings.Join(rootMention.Popup(80, rootMention.PopupHeight(10)), "\n"))
	if !strings.Contains(rootPopup, "shared-lib/") {
		t.Fatalf("expected attached dir root entry after 5000+ primary files, got:\n%s", rootPopup)
	}

	fileMention := typeText(rootMention.Reset(), "@shared-lib/helper")
	filePopup := ansi.Strip(strings.Join(fileMention.Popup(80, fileMention.PopupHeight(10)), "\n"))
	if !strings.Contains(filePopup, "shared-lib/helper.go") {
		t.Fatalf("expected attached dir file entry after 5000+ primary files, got:\n%s", filePopup)
	}
	fileMention, _ = fileMention.Accept()
	if got := fileMention.Draft().Text(); got != "File "+extraFile+" " {
		t.Fatalf("expected attached file path %q, got %q", extraFile, got)
	}
}

func TestMentionDisambiguatesAdditionalDirCollidingWithPrimaryFolder(t *testing.T) {
	t.Parallel()
	primary := workspace(t, "api/server.go")

	firstOuter := t.TempDir()
	firstExtra := filepath.Join(firstOuter, "shared", "api")
	if err := os.MkdirAll(firstExtra, 0o755); err != nil {
		t.Fatal(err)
	}
	firstFile := filepath.Join(firstExtra, "server.go")
	if err := os.WriteFile(firstFile, []byte("package ext1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	secondOuter := t.TempDir()
	secondExtra := filepath.Join(secondOuter, "shared", "api")
	if err := os.MkdirAll(secondExtra, 0o755); err != nil {
		t.Fatal(err)
	}
	secondFile := filepath.Join(secondExtra, "client.go")
	if err := os.WriteFile(secondFile, []byte("package ext2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	m, scan := newModel().SetRoots(primary, []string{firstExtra, secondExtra})
	if scan == nil {
		t.Fatal("expected scan command from SetRoots")
	}
	m, _ = m.Update(scan())

	m = typeText(m, "@api/server.go")
	m, _ = m.Accept()
	wantPrimaryFile := filepath.Join(primary, "api", "server.go")
	if got := m.Draft().Text(); got != "File "+wantPrimaryFile+" " {
		t.Fatalf("primary file was overwritten: got %q, want %q", got, "File "+wantPrimaryFile+" ")
	}

	m = typeText(m.Reset(), "@api/")
	m, _ = m.Accept()
	wantPrimaryDir := "Directory " + filepath.Join(primary, "api")
	if got := m.Draft().Text(); !strings.Contains(got, wantPrimaryDir) {
		t.Fatalf("primary directory was overwritten: got %q, want prefix %q", got, wantPrimaryDir)
	}

	m = typeText(m.Reset(), "@shared/api/server.go")
	m, _ = m.Accept()
	if got := m.Draft().Text(); got != "File "+firstFile+" " {
		t.Fatalf("expected disambiguated first attached file %q, got %q", firstFile, got)
	}

	m = typeText(m.Reset(), "@shared/api-2/client.go")
	m, _ = m.Accept()
	if got := m.Draft().Text(); got != "File "+secondFile+" " {
		t.Fatalf("expected disambiguated second attached file %q, got %q", secondFile, got)
	}
}

func TestSetRootsResolvesRelativeAdditionalDirsAgainstWorkspaceRoot(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	primary := filepath.Join(parent, "repo")
	shared := filepath.Join(parent, "shared")
	if err := os.MkdirAll(primary, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(primary, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	helperPath := filepath.Join(shared, "helper.go")
	if err := os.WriteFile(helperPath, []byte("package shared\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	m, scan := newModel().SetRoots(primary, []string{"../shared"})
	if scan == nil {
		t.Fatal("expected file scan cmd")
	}
	m, _ = m.Update(scan())
	m = typeText(m, "check @shared/helper")
	popup := ansi.Strip(strings.Join(m.Popup(80, m.PopupHeight(10)), "\n"))
	if !strings.Contains(popup, "shared/helper.go") {
		t.Fatalf("expected relative ../shared file in popup, got:\n%s", popup)
	}
	m, _ = m.Accept()
	expanded := m.Draft().Text()
	if !strings.Contains(expanded, helperPath) {
		t.Fatalf("expected expanded ref for %q, got %q", helperPath, expanded)
	}
}
