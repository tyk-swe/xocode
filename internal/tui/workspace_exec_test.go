package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
)

func bootTestModel(t *testing.T, fb *fakeBackend) Model {
	t.Helper()
	m := NewModel(fb, WithWorkspaceGit(fb), WithInitialThread("thr_1"))
	m = runCmd(t, m, m.Init())
	return m
}

func envMap(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func envLookup(env []string, key string) (string, bool) {
	prefix := key + "="
	for _, entry := range env {
		if val, ok := strings.CutPrefix(entry, prefix); ok {
			return val, true
		}
	}
	return "", false
}

func TestWorkspaceCommandsRegistered(t *testing.T) {
	if cmd, ok := keymap.ForSlash("shell"); !ok || cmd.ID != keymap.ShellOpen {
		t.Fatalf("expected /shell to map to ShellOpen, got %+v (ok=%v)", cmd, ok)
	}
	if cmd, ok := keymap.ForLeader("t"); !ok || cmd.ID != keymap.ShellOpen {
		t.Fatalf("expected ctrl+x t to map to ShellOpen, got %+v (ok=%v)", cmd, ok)
	}
	if cmd, ok := keymap.ForSlash("edit"); !ok || cmd.ID != keymap.EditorOpen {
		t.Fatalf("expected /edit to map to EditorOpen, got %+v (ok=%v)", cmd, ok)
	}
	if cmd, ok := keymap.ForLeader("v"); !ok || cmd.ID != keymap.ComposerEditor {
		t.Fatalf("expected ctrl+x v to map to ComposerEditor, got %+v (ok=%v)", cmd, ok)
	}
	if cmd, ok := keymap.ForSlash("exec"); !ok || cmd.ID != keymap.ExecCommand || !cmd.NeedsArgs {
		t.Fatalf("expected /exec to map to ExecCommand with NeedsArgs, got %+v (ok=%v)", cmd, ok)
	}
}

func TestShellAndEditorResolutionAndArgs(t *testing.T) {
	if got := resolveShell(envMap(nil)); got != "/bin/sh" {
		t.Fatalf("resolveShell fallback = %q, want /bin/sh", got)
	}
	if got := resolveShell(envMap(map[string]string{"SHELL": "/bin/zsh"})); got != "/bin/zsh" {
		t.Fatalf("resolveShell($SHELL) = %q, want /bin/zsh", got)
	}

	bin, args := resolveEditor(envMap(map[string]string{"VISUAL": "code --wait", "EDITOR": "nvim"}))
	if bin != "code" || !slices.Equal(args, []string{"--wait"}) {
		t.Fatalf("resolveEditor($VISUAL) = %q %v, want code [--wait]", bin, args)
	}

	bin, args = resolveEditor(envMap(map[string]string{"EDITOR": `"/opt/my editor/nvim" -u NONE`}))
	if bin != "/opt/my editor/nvim" || !slices.Equal(args, []string{"-u", "NONE"}) {
		t.Fatalf("resolveEditor($EDITOR) = %q %v, want /opt/my editor/nvim [-u NONE]", bin, args)
	}

	bin, args = resolveEditor(envMap(nil))
	if bin != "vi" || len(args) != 0 {
		t.Fatalf("resolveEditor fallback = %q %v, want vi []", bin, args)
	}

	if got := formatEditorArgs("nvim", []string{"-u", "NONE"}, "/repo/main.go", 42); !slices.Equal(got, []string{"-u", "NONE", "+42", "/repo/main.go"}) {
		t.Fatalf("nvim args = %v", got)
	}
	if got := formatEditorArgs("code", []string{"--wait"}, "/repo/main.go", 17); !slices.Equal(got, []string{"--wait", "--goto", "/repo/main.go:17"}) {
		t.Fatalf("code args = %v", got)
	}
	if got := formatEditorArgs("custom-editor", nil, "/repo/main.go", 9); !slices.Equal(got, []string{"/repo/main.go"}) {
		t.Fatalf("unknown editor args = %v", got)
	}
}

func TestResolveEditPathRejectsRelativeEscapeAndAllowsAbsolute(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	absOutside := filepath.Join(outside, "notes.txt")

	inside, err := resolveEditPath(root, "sub/file.go")
	if err != nil {
		t.Fatalf("expected relative path inside workspace to succeed: %v", err)
	}
	if inside != filepath.Join(root, "sub", "file.go") {
		t.Fatalf("inside path = %q, want %q", inside, filepath.Join(root, "sub", "file.go"))
	}

	if _, err := resolveEditPath(root, "../escape.go"); err == nil {
		t.Fatalf("expected ../escape.go to be rejected")
	}
	if _, err := resolveEditPath(root, "a/../../escape.go"); err == nil {
		t.Fatalf("expected nested traversal to be rejected")
	}

	gotAbs, err := resolveEditPath(root, absOutside)
	if err != nil {
		t.Fatalf("expected explicit absolute path to be allowed: %v", err)
	}
	if gotAbs != absOutside {
		t.Fatalf("absolute path = %q, want %q", gotAbs, absOutside)
	}
}

func TestShellHandoffUsesWorktreeEnvAndRefreshesGit(t *testing.T) {
	fb := newFakeBackend()
	m := bootTestModel(t, fb)
	m.getenv = envMap(map[string]string{"SHELL": "/bin/zsh"})

	var launched *exec.Cmd
	m.execProcess = func(c *exec.Cmd, fn tea.ExecCallback) tea.Cmd {
		launched = c
		return func() tea.Msg { return fn(nil) }
	}

	beforeGitHits := fb.gitStatusHits
	m = leader(t, m, 't')

	if launched == nil {
		t.Fatalf("expected ctrl+x t to invoke execProcess")
	}
	if launched.Args[0] != "/bin/zsh" {
		t.Fatalf("shell binary = %q, want /bin/zsh", launched.Args[0])
	}
	if launched.Dir != "/repo/.worktrees/tui" {
		t.Fatalf("shell dir = %q, want /repo/.worktrees/tui", launched.Dir)
	}
	if ws, ok := envLookup(launched.Env, "XOCODE_WORKSPACE"); !ok || ws != "/repo/.worktrees/tui" {
		t.Fatalf("XOCODE_WORKSPACE = %q (ok=%v), want /repo/.worktrees/tui", ws, ok)
	}
	if tid, ok := envLookup(launched.Env, "XOCODE_THREAD_ID"); !ok || tid != "thr_1" {
		t.Fatalf("XOCODE_THREAD_ID = %q (ok=%v), want thr_1", tid, ok)
	}
	if fb.gitStatusHits <= beforeGitHits {
		t.Fatalf("expected git status refresh after shell exit (before=%d after=%d)", beforeGitHits, fb.gitStatusHits)
	}
}

func TestWorkspaceCommandsToastErrorWithoutActiveWorkspace(t *testing.T) {
	m := NewModel(nil)
	var called bool
	m.execProcess = func(c *exec.Cmd, fn tea.ExecCallback) tea.Cmd {
		called = true
		return func() tea.Msg { return fn(nil) }
	}

	for _, sc := range []SlashCommand{
		{Name: "shell"},
		{Name: "edit"},
		{Name: "exec", Raw: "echo hi", Args: []string{"echo", "hi"}},
	} {
		next, cmd := m.executeSlashCommand(sc)
		next = runCmd(t, next, cmd)
		if called {
			t.Fatalf("/%s invoked execProcess without an active workspace", sc.Name)
		}
		if next.toastLevel != toastError || !strings.Contains(next.toastText, "No active project or worktree") {
			t.Fatalf("/%s toast = (%v, %q), want error toast about missing workspace", sc.Name, next.toastLevel, next.toastText)
		}
	}
}

func TestDiffOpenLaunchesEditorAtCursorLineAndRefreshesDiff(t *testing.T) {
	fb := newFakeBackend()
	fb.thrDiffs["thr_1"] = &checkpoint.DiffResult{
		Patch: onePatch("internal/app.go", "@@ -10,2 +10,3 @@\n context\n+added line\n more\n"),
	}
	m := bootTestModel(t, fb)
	m.getenv = envMap(map[string]string{"VISUAL": "nvim"})

	var launched *exec.Cmd
	m.execProcess = func(c *exec.Cmd, fn tea.ExecCallback) tea.Cmd {
		launched = c
		return func() tea.Msg { return fn(nil) }
	}

	m = leader(t, m, 'd')
	if m.diff == nil || !m.diff.loaded {
		t.Fatalf("expected diff viewer to be loaded")
	}
	m = sendKey(t, m, press('j'))

	beforeGitHits := fb.gitStatusHits
	beforeDiffHits := len(fb.diffThreadHits)

	m = sendKey(t, m, press('o'))

	if launched == nil {
		t.Fatalf("expected pressing o in diff view to invoke execProcess")
	}
	wantPath := filepath.Join("/repo/.worktrees/tui", "internal/app.go")
	if !slices.Equal(launched.Args, []string{"nvim", "+11", wantPath}) {
		t.Fatalf("editor args = %v, want [nvim +11 %s]", launched.Args, wantPath)
	}
	if fb.gitStatusHits <= beforeGitHits {
		t.Fatalf("expected git status refresh after diff editor exit")
	}
	if len(fb.diffThreadHits) <= beforeDiffHits {
		t.Fatalf("expected diff refresh after diff editor exit (before=%d after=%d)", beforeDiffHits, len(fb.diffThreadHits))
	}
}

func TestPRDiffRefreshOnEditorReturnAndRetryKeepsPRDiff(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	fb.uncommittedDiff = checkpoint.DiffResult{
		Patch: onePatch("local_only.txt", "@@ -1 +1 @@\n-local-before\n+local-uncommitted\n"),
	}
	callCount := 0
	fb.prFn = func(in forge.PRRequest) (forge.PRResult, error) {
		if in.Action != "diff" {
			return forge.PRResult{}, nil
		}
		callCount++
		pr := forge.PullRequestReadResult{
			PullRequestIdentity: forge.PullRequestIdentity{URL: in.PR},
			HeadSHA:             in.ExpectedHeadSHA,
			DiffPatch:           onePatch("pr_file.go", fmt.Sprintf("@@ -1 +1 @@\n-pr-old\n+pr-rev-%d\n", callCount)),
		}
		return forge.PRResult{PR: &pr}, nil
	}

	m := bootModel(t, fb, 120, 36)
	defer m.Close()
	m.getenv = envMap(map[string]string{"VISUAL": "nvim"})
	m.execProcess = func(c *exec.Cmd, fn tea.ExecCallback) tea.Cmd {
		return func() tea.Msg { return fn(nil) }
	}

	req := forge.PRRequest{Action: "diff", PR: "https://example.org/o/r/pull/42", ExpectedHeadSHA: "head42", Target: m.target()}
	m, open := m.readPR(req)
	m = runCmd(t, m, open)
	assertScreen(t, m, []string{"pr_file.go", "pr-rev-1"}, []string{"local_only.txt", "local-uncommitted"})

	m = sendKey(t, m, press('o'))
	if len(fb.uncommittedDiffWS) != 0 {
		t.Fatalf("expected editor return on PR diff not to call UncommittedDiff, got %d calls", len(fb.uncommittedDiffWS))
	}
	assertScreen(t, m, []string{"pr_file.go", "pr-rev-2"}, []string{"local_only.txt", "local-uncommitted"})

	m = sendKey(t, m, press('R'))
	if len(fb.uncommittedDiffWS) != 0 {
		t.Fatalf("expected retry on PR diff not to call UncommittedDiff, got %d calls", len(fb.uncommittedDiffWS))
	}
	assertScreen(t, m, []string{"pr_file.go", "pr-rev-3"}, []string{"local_only.txt", "local-uncommitted"})
}

func TestEditWithoutArgsOpensFuzzyFilePickerAndLaunchesEditor(t *testing.T) {
	workdir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workdir, "internal"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"README.md", "main.go", filepath.Join("internal", "picker_target.go")} {
		if err := os.WriteFile(filepath.Join(workdir, rel), []byte("package main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	fb := newFakeBackend()
	fb.threads["thr_1"].Thread.WorktreePath = workdir
	m := bootTestModel(t, fb)
	m.getenv = envMap(map[string]string{"EDITOR": "vim"})

	var launched *exec.Cmd
	m.execProcess = func(c *exec.Cmd, fn tea.ExecCallback) tea.Cmd {
		launched = c
		return func() tea.Msg { return fn(nil) }
	}

	next, cmd := m.executeSlashCommand(SlashCommand{Name: "edit"})
	m = runCmd(t, next, cmd)
	if len(m.dialogs) == 0 {
		t.Fatalf("expected /edit with no args to open file picker dialog")
	}

	m = typeText(t, m, "picker")
	m = sendKey(t, m, press(tea.KeyEnter))

	if launched == nil {
		t.Fatalf("expected selecting a file in picker to invoke execProcess")
	}
	wantPath := filepath.Join(workdir, "internal", "picker_target.go")
	if !slices.Equal(launched.Args, []string{"vim", wantPath}) {
		t.Fatalf("editor args = %v, want [vim %s]", launched.Args, wantPath)
	}
}

func TestComposerExternalEditorUpdatesEmptyAndPreservesOnFailure(t *testing.T) {
	fb := newFakeBackend()
	m := bootTestModel(t, fb)
	m.getenv = envMap(map[string]string{"EDITOR": "vim"})
	m = m.withComposer(m.composer.SetValue("initial draft"))

	var tempPath string
	m.execProcess = func(c *exec.Cmd, fn tea.ExecCallback) tea.Cmd {
		tempPath = c.Args[len(c.Args)-1]
		data, err := os.ReadFile(tempPath)
		if err != nil {
			t.Fatalf("read temp prompt file: %v", err)
		}
		if string(data) != "initial draft" {
			t.Fatalf("temp file contents = %q, want %q", string(data), "initial draft")
		}
		if err := os.WriteFile(tempPath, []byte("updated prompt\nsecond line\n"), 0o600); err != nil {
			t.Fatalf("write temp prompt file: %v", err)
		}
		return func() tea.Msg { return fn(nil) }
	}

	m = leader(t, m, 'v')
	if got := m.composer.Value(); got != "updated prompt\nsecond line" {
		t.Fatalf("composer value after edit = %q, want %q", got, "updated prompt\nsecond line")
	}
	if _, err := os.Stat(tempPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected temp file %q to be removed, stat err = %v", tempPath, err)
	}

	m.execProcess = func(c *exec.Cmd, fn tea.ExecCallback) tea.Cmd {
		tempPath = c.Args[len(c.Args)-1]
		if err := os.WriteFile(tempPath, nil, 0o600); err != nil {
			t.Fatalf("truncate temp prompt file: %v", err)
		}
		return func() tea.Msg { return fn(nil) }
	}
	m = leader(t, m, 'v')
	if got := m.composer.Value(); got != "" {
		t.Fatalf("composer value after empty edit = %q, want empty", got)
	}
	m = typeText(t, m, "ok")
	if got := m.composer.Value(); got != "ok" {
		t.Fatalf("composer value after typing into cleared draft = %q, want ok", got)
	}

	m.execProcess = func(c *exec.Cmd, fn tea.ExecCallback) tea.Cmd {
		tempPath = c.Args[len(c.Args)-1]
		return func() tea.Msg { return fn(errors.New("exit status 1")) }
	}
	m = leader(t, m, 'v')
	if got := m.composer.Value(); got != "ok" {
		t.Fatalf("composer value should be preserved on editor error, got %q", got)
	}
	if m.toastLevel != toastError {
		t.Fatalf("expected error toast on editor failure, got (%v, %q)", m.toastLevel, m.toastText)
	}
	if _, err := os.Stat(tempPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected temp file %q to be removed on error, stat err = %v", tempPath, err)
	}
}

func TestExecCommandCapturesOutputExitCodeAndCancelsOnDismiss(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell command test uses POSIX sh syntax")
	}

	workdir := t.TempDir()
	fb := newFakeBackend()
	fb.threads["thr_1"].Thread.WorktreePath = workdir
	m := bootTestModel(t, fb)
	m.getenv = envMap(map[string]string{"SHELL": "/bin/sh"})

	next, cmd := m.executeSlashCommand(SlashCommand{Name: "exec", Raw: "printf 'out-line-1\\nout-line-2\\n'; printf 'err-line-1\\nerr-line-2\\n' >&2; exit 7"})
	m = runCmd(t, next, cmd)

	view := screen(m)
	for _, want := range []string{"exit 7", "out-line-1", "out-line-2", "err-line-1", "err-line-2"} {
		if !strings.Contains(view, want) {
			t.Fatalf("expected exec modal to contain %q, got:\n%s", want, view)
		}
	}
	for _, unwanted := range []string{"out-line-1out-line-2", "err-line-1err-line-2"} {
		if strings.Contains(view, unwanted) {
			t.Fatalf("expected exec modal to preserve newlines instead of concatenating %q, got:\n%s", unwanted, view)
		}
	}

	m = sendKey(t, m, press(tea.KeyEscape))
	if len(m.dialogs) != 0 {
		t.Fatalf("expected esc to dismiss exec modal")
	}

	start := time.Now()
	next, cmd = m.executeSlashCommand(SlashCommand{Name: "exec", Raw: "sleep 30"})
	if len(next.dialogs) == 0 || !next.execRun.running {
		t.Fatalf("expected running exec modal for sleep command")
	}
	done := make(chan tea.Msg, 1)
	go func() {
		done <- cmd()
	}()

	next = sendKey(t, next, press(tea.KeyEscape))
	if len(next.dialogs) != 0 {
		t.Fatalf("expected esc to close running exec modal")
	}

	select {
	case msg := <-done:
		res, ok := msg.(execFinishedMsg)
		if !ok {
			t.Fatalf("expected execFinishedMsg, got %T", msg)
		}
		if res.err == nil {
			t.Fatalf("expected cancelled sleep command to return an error")
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("expected early cancel to terminate process group quickly, took %s", elapsed)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for cancelled /exec process group to exit")
	}
}

func TestExecCommandCapsOutputAndReportsTruncation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell command test uses POSIX sh syntax")
	}

	workdir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cmd := runExecCmd(ctx, envMap(map[string]string{"SHELL": "/bin/sh"}), 1, workdir, "printf '0123456789abcdef'", 8)
	msg := cmd().(execFinishedMsg)
	if msg.stdout != "01234567" {
		t.Fatalf("capped stdout = %q, want %q", msg.stdout, "01234567")
	}
	if !msg.truncatedStdout {
		t.Fatalf("expected truncatedStdout to be true")
	}
}

func TestHelpDialogDocumentsNewCommands(t *testing.T) {
	m := bootTestModel(t, newFakeBackend())
	defer m.Close()
	m, _ = m.openHelp()
	body := strings.Join(m.helpBody(100), "\n")
	for _, want := range []string{"/shell", "ctrl+x t", "/edit", "ctrl+x v", "/exec", "!<command>", "o in diff"} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected help text to document %q", want)
		}
	}
}

func TestPromptEditorSeedAndAttachment(t *testing.T) {
	m := bootTestModel(t, newFakeBackend())
	defer m.Close()
	file := filepath.Join(t.TempDir(), "notes.txt")
	if err := os.WriteFile(file, []byte("text"), 0600); err != nil {
		t.Fatal(err)
	}
	m = typeText(t, m, "/editor review ")
	draft, err := m.composer.AttachFile(file)
	if err != nil {
		t.Fatal(err)
	}
	m = m.withComposer(draft)
	m.execProcess = func(c *exec.Cmd, fn tea.ExecCallback) tea.Cmd {
		path := c.Args[len(c.Args)-1]
		seed, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append([]byte("edited "), seed...), 0600); err != nil {
			t.Fatal(err)
		}
		return func() tea.Msg { return fn(nil) }
	}
	m = sendKey(t, m, press(tea.KeyEnter))
	if got := m.composer.Value(); got != "edited review [Attached notes.txt]" {
		t.Fatalf("edited slash prompt = %q", got)
	}
	m = sendKey(t, m, press('e', tea.ModAlt))
	if got := m.composer.Value(); got != "edited edited review [Attached notes.txt]" || !slices.Equal(m.composer.Draft().Files(), []string{file}) {
		t.Fatalf("edited shortcut prompt = %q, files = %v", got, m.composer.Draft().Files())
	}
}

func TestParseShellCommand(t *testing.T) {
	tests := []struct {
		input   string
		wantCmd string
		wantOK  bool
	}{
		{input: "!git status", wantCmd: "git status", wantOK: true},
		{input: "  !  echo hi  ", wantCmd: "echo hi", wantOK: true},
		{input: "!", wantCmd: "", wantOK: true},
		{input: "  !   ", wantCmd: "", wantOK: true},
		{input: `\!git status`, wantCmd: "", wantOK: false},
		{input: "/exec echo hi", wantCmd: "", wantOK: false},
		{input: "hello !world", wantCmd: "", wantOK: false},
		{input: "", wantCmd: "", wantOK: false},
	}
	for _, tc := range tests {
		gotCmd, gotOK := ParseShellCommand(tc.input)
		if gotCmd != tc.wantCmd || gotOK != tc.wantOK {
			t.Fatalf("ParseShellCommand(%q) = (%q, %v), want (%q, %v)", tc.input, gotCmd, gotOK, tc.wantCmd, tc.wantOK)
		}
	}
}

func TestShellPrefixSubmitAndBackgroundRouting(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell command test uses POSIX sh syntax")
	}

	workdir := t.TempDir()
	fb := newFakeBackend()
	fb.threads["thr_1"].Thread.WorktreePath = workdir
	m := bootTestModel(t, fb)
	defer m.Close()
	m.getenv = envMap(map[string]string{"SHELL": "/bin/sh"})

	m = typeText(t, m, "!")
	m = sendKey(t, m, press(tea.KeyEnter))
	if m.toastLevel != toastError || !strings.Contains(m.toastText, "Usage: !<command>") {
		t.Fatalf("bare ! toast = (%v, %q), want usage error toast", m.toastLevel, m.toastText)
	}
	if len(m.dialogs) != 0 || len(fb.sentMessages) != 0 {
		t.Fatalf("bare ! should neither open dialog nor send message (dialogs=%d sent=%d)", len(m.dialogs), len(fb.sentMessages))
	}

	m = typeText(t, m, "!echo from-submit")
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.sentMessages) != 0 {
		t.Fatalf("expected ! command not to be dispatched to model, got %+v", fb.sentMessages)
	}
	if view := screen(m); !strings.Contains(view, "from-submit") {
		t.Fatalf("expected Exec dialog to show stdout from ! submit, got:\n%s", view)
	}
	m = sendKey(t, m, press(tea.KeyEscape))

	recalled, ok := m.composer.Recall(-1)
	if !ok || recalled.Value() != "!echo from-submit" {
		t.Fatalf("expected ! command in composer history, got (%q, ok=%v)", recalled.Value(), ok)
	}

	m = m.withComposer(m.composer.SetValue("!echo from-bg"))
	next, cmd := m.submitBackgroundOrNext()
	m = runCmd(t, next, cmd)
	if len(fb.sentMessages) != 0 {
		t.Fatalf("expected background submit of ! command not to send to model, got %+v", fb.sentMessages)
	}
	if view := screen(m); !strings.Contains(view, "from-bg") {
		t.Fatalf("expected Exec dialog from background submit, got:\n%s", view)
	}
	m = sendKey(t, m, press(tea.KeyEscape))

	file := filepath.Join(workdir, "notes.txt")
	if err := os.WriteFile(file, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	m = typeText(t, m, "!check ")
	attached, err := m.composer.AttachFile(file)
	if err != nil {
		t.Fatal(err)
	}
	m = m.withComposer(attached)
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(fb.sentMessages) != 1 || !strings.HasPrefix(fb.sentMessages[0].Text, "!check ") {
		t.Fatalf("expected file-attached ! prompt to dispatch to model, got %+v", fb.sentMessages)
	}
	if len(m.dialogs) != 0 {
		t.Fatalf("expected file-attached ! prompt not to open Exec dialog")
	}
}

func TestShellPrefixEscapeSendsLiteralBang(t *testing.T) {
	fb := newFakeBackend()
	m := bootTestModel(t, fb)
	defer m.Close()

	m = typeText(t, m, `\!git status`)
	m = sendKey(t, m, press(tea.KeyEnter))
	if len(m.dialogs) != 0 {
		t.Fatalf("expected escaped \\! prompt not to open Exec dialog")
	}
	if len(fb.sentMessages) != 1 || fb.sentMessages[0].Text != "!git status" {
		t.Fatalf("sentMessages = %+v, want single literal !git status message", fb.sentMessages)
	}
	recalled, ok := m.composer.Recall(-1)
	if !ok || recalled.Value() != `\!git status` {
		t.Fatalf("expected escaped prompt in history for safe recall, got (%q, ok=%v)", recalled.Value(), ok)
	}

	m = m.withComposer(m.composer.SetValue(`  \!hello background`))
	next, cmd := m.submitBackgroundOrNext()
	m = runCmd(t, next, cmd)
	if len(fb.sentMessages) != 2 || fb.sentMessages[1].Text != "!hello background" {
		t.Fatalf("background sentMessages = %+v, want literal !hello background", fb.sentMessages)
	}
}

func TestExecAttachInsertsComposerPillAndBlocksWhileRunning(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell command test uses POSIX sh syntax")
	}

	workdir := t.TempDir()
	fb := newFakeBackend()
	fb.threads["thr_1"].Thread.WorktreePath = workdir
	m := bootTestModel(t, fb)
	defer m.Close()
	m.getenv = envMap(map[string]string{"SHELL": "/bin/sh"})

	runningModel, cmd := m.runExecCommand("sleep 30")
	if len(runningModel.dialogs) == 0 || !runningModel.execRun.running {
		t.Fatalf("expected running Exec dialog")
	}
	done := make(chan tea.Msg, 1)
	go func() {
		done <- cmd()
	}()

	runningModel = sendKey(t, runningModel, press('a'))
	if len(runningModel.dialogs) == 0 {
		t.Fatalf("expected attach while running to keep Exec dialog open")
	}
	if runningModel.composer.Value() != "" {
		t.Fatalf("expected composer to remain empty while command is running, got %q", runningModel.composer.Value())
	}
	if runningModel.toastLevel != toastInfo || !strings.Contains(runningModel.toastText, "running") {
		t.Fatalf("expected status toast when attaching during active run, got (%v, %q)", runningModel.toastLevel, runningModel.toastText)
	}

	runningModel = sendKey(t, runningModel, press(tea.KeyEscape))
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for cancelled sleep command")
	}

	next, cmd := m.runExecCommand("printf 'out ```code```\\n'; printf 'err-msg\\n' >&2; exit 3")
	m = runCmd(t, next, cmd)
	if view := screen(m); !strings.Contains(view, "Attach") {
		t.Fatalf("expected Exec dialog footer to show Attach action, got:\n%s", view)
	}

	m = sendKey(t, m, press('a'))
	if len(m.dialogs) != 0 {
		t.Fatalf("expected attaching finished Exec output to close dialog")
	}
	if m.toastLevel != toastInfo || !strings.Contains(m.toastText, "Attached") {
		t.Fatalf("expected confirmation toast after attach, got (%v, %q)", m.toastLevel, m.toastText)
	}
	if !strings.Contains(m.composer.Value(), "[Exec:") {
		t.Fatalf("expected composer value to contain Exec paste pill, got %q", m.composer.Value())
	}
	expanded := m.composer.Draft().Text()
	for _, want := range []string{"````text", "$ printf 'out ```code```", "exit 3", "stdout:", "out ```code```", "stderr:", "err-msg", "\n````"} {
		if !strings.Contains(expanded, want) {
			t.Fatalf("expected expanded composer draft to contain %q, got:\n%s", want, expanded)
		}
	}

	m = m.withComposer(m.composer.Reset())
	next, cmd = m.runExecCommand("true")
	m = runCmd(t, next, cmd)
	m = sendKey(t, m, press('a'))
	emptyExpanded := m.composer.Draft().Text()
	for _, want := range []string{"$ true", "exit 0", "(no output)"} {
		if !strings.Contains(emptyExpanded, want) {
			t.Fatalf("expected empty-output attachment to contain %q, got:\n%s", want, emptyExpanded)
		}
	}

	truncated := formatExecAttachment(execState{
		command:         "seq 1 1000",
		stdout:          "1\n2",
		truncatedStdout: true,
		stderr:          "warn",
		truncatedStderr: true,
		duration:        5 * time.Millisecond,
	})
	for _, want := range []string{"stdout (truncated):", "stderr (truncated):"} {
		if !strings.Contains(truncated, want) {
			t.Fatalf("expected truncated attachment to contain %q, got:\n%s", want, truncated)
		}
	}
}
