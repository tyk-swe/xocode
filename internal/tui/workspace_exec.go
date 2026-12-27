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
	"strconv"
	"strings"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/proc"
	"github.com/tyk-swe/xocode/internal/tui/composer"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const (
	execOutputLimit = 64 << 10
	execTimeout     = 60 * time.Second
)

type externalProcessFinishedMsg struct {
	kind    string
	workdir string
	err     error
}

type composerEditorFinishedMsg struct {
	origin  viewOrigin
	draft   composer.Draft
	content string
	readErr error
	err     error
	workdir string
}

type workspaceFilesLoadedMsg struct {
	workdir string
	files   []string
}

type execFinishedMsg struct {
	id              uint64
	stdout          string
	stderr          string
	truncatedStdout bool
	truncatedStderr bool
	exitCode        int
	err             error
	duration        time.Duration
}

type filePickerState struct {
	workdir string
	loading bool
	files   []string
}

type execState struct {
	id              uint64
	command         string
	workdir         string
	running         bool
	cancel          context.CancelFunc
	stdout          string
	stderr          string
	truncatedStdout bool
	truncatedStderr bool
	exitCode        int
	err             error
	duration        time.Duration
}

func (m Model) envLookup() func(string) string {
	if m.getenv != nil {
		return m.getenv
	}
	return os.Getenv
}

func (m Model) execRunner() func(*exec.Cmd, tea.ExecCallback) tea.Cmd {
	if m.execProcess != nil {
		return m.execProcess
	}
	return tea.ExecProcess
}

func (m *Model) requireWorkspaceDir() (string, tea.Cmd, bool) {
	dir := strings.TrimSpace(m.activeWorkspaceDir())
	if dir == "" {
		return "", m.setToast(toastError, "No active project or worktree directory"), false
	}
	return dir, nil, true
}

func resolveShell(getenv func(string) string) string {
	if shell := strings.TrimSpace(getenv("SHELL")); shell != "" {
		return shell
	}
	return "/bin/sh"
}

func resolveEditor(getenv func(string) string) (string, []string) {
	for _, key := range []string{"VISUAL", "EDITOR"} {
		if parts := splitCommand(getenv(key)); len(parts) > 0 {
			return parts[0], parts[1:]
		}
	}
	return "vi", nil
}

func splitCommand(raw string) []string {
	var parts []string
	var current strings.Builder
	var quote rune
	inToken := false
	for _, r := range raw {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				current.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote = r
			inToken = true
		case unicode.IsSpace(r):
			if inToken {
				parts = append(parts, current.String())
				current.Reset()
				inToken = false
			}
		default:
			current.WriteRune(r)
			inToken = true
		}
	}
	if inToken {
		parts = append(parts, current.String())
	}
	return parts
}

func editorName(bin string) string {
	base := strings.ToLower(filepath.Base(bin))
	return strings.TrimSuffix(base, ".exe")
}

func supportsPlusLine(bin string) bool {
	switch editorName(bin) {
	case "vi", "vim", "nvim", "neovim", "nano", "emacs", "emacsclient", "hx", "helix", "kak", "micro", "joe", "jed", "less", "more", "mcedit", "pico", "ed", "ex", "mg", "vis":
		return true
	default:
		return false
	}
}

func supportsGotoFlag(bin string) bool {
	switch editorName(bin) {
	case "code", "code-insiders", "codium", "cursor", "windsurf", "zed":
		return true
	default:
		return false
	}
}

func formatEditorArgs(bin string, baseArgs []string, path string, line int) []string {
	args := slices.Clone(baseArgs)
	if line > 0 {
		switch {
		case supportsPlusLine(bin):
			args = append(args, "+"+strconv.Itoa(line), path)
			return args
		case supportsGotoFlag(bin):
			args = append(args, "--goto", fmt.Sprintf("%s:%d", path, line))
			return args
		}
	}
	return append(args, path)
}

func buildShellCmd(getenv func(string) string, dir string, threadID domain.ThreadID) *exec.Cmd {
	shell := resolveShell(getenv)
	cmd := exec.Command(shell)
	cmd.Dir = dir
	cmd.Env = withEnvOverrides(os.Environ(), map[string]string{
		"XOCODE_WORKSPACE": dir,
		"XOCODE_THREAD_ID": string(threadID),
	})
	return cmd
}

func buildEditorCmd(getenv func(string) string, dir, path string, line int) *exec.Cmd {
	bin, baseArgs := resolveEditor(getenv)
	args := formatEditorArgs(bin, baseArgs, path, line)
	cmd := exec.Command(bin, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	return cmd
}

func buildExecCmd(ctx context.Context, getenv func(string) string, dir, command string) *exec.Cmd {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "cmd", "/c", command)
	} else {
		cmd = exec.CommandContext(ctx, resolveShell(getenv), "-c", command)
	}
	cmd.Dir = dir
	return cmd
}

func withEnvOverrides(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		key, _, ok := strings.Cut(entry, "=")
		if ok {
			if _, replaced := overrides[key]; replaced {
				continue
			}
		}
		out = append(out, entry)
	}
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		out = append(out, k+"="+overrides[k])
	}
	return out
}

func resolveEditPath(workdir, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) >= 2 && ((trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"') || (trimmed[0] == '\'' && trimmed[len(trimmed)-1] == '\'')) {
		trimmed = strings.TrimSpace(trimmed[1 : len(trimmed)-1])
	}
	if trimmed == "" {
		return "", errors.New("file path is required")
	}
	if filepath.IsAbs(trimmed) {
		return filepath.Clean(trimmed), nil
	}
	cleanRoot := filepath.Clean(workdir)
	target := filepath.Clean(filepath.Join(cleanRoot, trimmed))
	rel, err := filepath.Rel(cleanRoot, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("relative path %q escapes active workspace", trimmed)
	}
	return target, nil
}

func (m Model) openShell() (Model, tea.Cmd) {
	workdir, toastCmd, ok := m.requireWorkspaceDir()
	if !ok {
		return m, toastCmd
	}
	cmd := buildShellCmd(m.envLookup(), workdir, m.activeThreadID)
	return m, m.execRunner()(cmd, func(err error) tea.Msg {
		return externalProcessFinishedMsg{kind: "shell", workdir: workdir, err: err}
	})
}

func (m Model) openEditor(rawPath string) (Model, tea.Cmd) {
	workdir, toastCmd, ok := m.requireWorkspaceDir()
	if !ok {
		return m, toastCmd
	}
	if strings.TrimSpace(rawPath) == "" {
		return m.openFilePicker(workdir)
	}
	target, err := resolveEditPath(workdir, rawPath)
	if err != nil {
		return m, m.setToast(toastError, formatError(err))
	}
	return m.openFileInEditor(workdir, target, 0)
}

func (m Model) openDiffFile() (Model, tea.Cmd) {
	if m.diff == nil {
		return m, nil
	}
	workdir, toastCmd, ok := m.requireWorkspaceDir()
	if !ok {
		return m, toastCmd
	}
	relPath, line, ok := m.diff.view.Target()
	if !ok {
		return m, m.setToast(toastError, "No diff file selected")
	}
	target, err := resolveEditPath(workdir, relPath)
	if err != nil {
		return m, m.setToast(toastError, formatError(err))
	}
	return m.openFileInEditor(workdir, target, line)
}

func (m Model) openFileInEditor(workdir, path string, line int) (Model, tea.Cmd) {
	cmd := buildEditorCmd(m.envLookup(), workdir, path, line)
	return m, m.execRunner()(cmd, func(err error) tea.Msg {
		return externalProcessFinishedMsg{kind: "editor", workdir: workdir, err: err}
	})
}

func (m Model) openComposerEditor() (Model, tea.Cmd) {
	file, err := os.CreateTemp("", "xocode-prompt-*.md")
	if err != nil {
		return m, m.setToast(toastError, formatErrorWithContext("Could not create temporary prompt file", err))
	}
	tempPath := file.Name()
	draft := m.composer.Draft()
	origin := m.origin()
	if _, err := file.WriteString(draft.Text()); err != nil {
		_ = file.Close()
		_ = os.Remove(tempPath)
		return m, m.setToast(toastError, formatErrorWithContext("Could not write temporary prompt file", err))
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(tempPath)
		return m, m.setToast(toastError, formatErrorWithContext("Could not close temporary prompt file", err))
	}
	workdir := strings.TrimSpace(m.activeWorkspaceDir())
	cmd := buildEditorCmd(m.envLookup(), workdir, tempPath, 0)
	return m, m.execRunner()(cmd, func(err error) tea.Msg {
		defer func() { _ = os.Remove(tempPath) }()
		if err != nil {
			return composerEditorFinishedMsg{origin: origin, err: err, workdir: workdir}
		}
		data, readErr := os.ReadFile(tempPath)
		return composerEditorFinishedMsg{origin: origin, draft: draft, content: string(data), readErr: readErr, workdir: workdir}
	})
}

func (m Model) finishExternalProcess(msg externalProcessFinishedMsg) (Model, tea.Cmd) {
	var cmds []tea.Cmd
	if msg.err != nil {
		cmds = append(cmds, m.setToast(toastError, formatErrorWithContext("Failed to run "+msg.kind, msg.err)))
	}
	m, refreshCmd := m.refreshAfterExternal(msg.workdir)
	if refreshCmd != nil {
		cmds = append(cmds, refreshCmd)
	}
	return m, tea.Batch(cmds...)
}

func (m Model) finishComposerEditor(msg composerEditorFinishedMsg) (Model, tea.Cmd) {
	if msg.origin != m.origin() {
		return m, nil
	}
	var cmds []tea.Cmd
	switch {
	case msg.err != nil:
		cmds = append(cmds, m.setToast(toastError, formatErrorWithContext("External editor failed", msg.err)))
	case msg.readErr != nil:
		cmds = append(cmds, m.setToast(toastError, formatErrorWithContext("Could not read edited prompt", msg.readErr)))
	default:
		prevPaths := m.composer.TempSecretPaths()
		m = m.withComposer(m.composer.Restore(msg.draft.WithEditedText(msg.content)))
		if removed := removedTempSecretPaths(prevPaths, m.composer.TempSecretPaths()); len(removed) > 0 {
			cmds = append(cmds, m.deleteTempSecretsCmd(removed))
		}
	}
	m, refreshCmd := m.refreshAfterExternal(msg.workdir)
	if refreshCmd != nil {
		cmds = append(cmds, refreshCmd)
	}
	return m, tea.Batch(cmds...)
}

func (m Model) refreshAfterExternal(workdir string) (Model, tea.Cmd) {
	var cmds []tea.Cmd
	targetDir := strings.TrimSpace(workdir)
	if targetDir == "" {
		targetDir = strings.TrimSpace(m.activeWorkspaceDir())
	}
	if targetDir != "" {
		cmds = append(cmds, m.loadGitStatusCmd(targetDir))
		var fileCmd tea.Cmd
		m.composer, fileCmd = m.composer.RefreshFiles()
		if fileCmd != nil {
			cmds = append(cmds, fileCmd)
		}
	}
	if m.diff != nil {
		var diffCmd tea.Cmd
		m, diffCmd = m.refreshDiff(true)
		if diffCmd != nil {
			cmds = append(cmds, diffCmd)
		}
	}
	return m, tea.Batch(cmds...)
}

func (m Model) openFilePicker(workdir string) (Model, tea.Cmd) {
	m.filePicker = filePickerState{workdir: workdir, loading: true}
	m.bumpDomain(domainWorkspaceFiles)
	m, cmd := m.openList("Edit file", dialog.Large, listSource{domains: domainWorkspaceFiles, items: Model.filePickerItems})
	scanCmd := func() tea.Msg {
		return workspaceFilesLoadedMsg{workdir: workdir, files: composer.ScanFiles(workdir)}
	}
	return m, tea.Batch(cmd, scanCmd)
}

func (m Model) applyWorkspaceFiles(msg workspaceFilesLoadedMsg) Model {
	if msg.workdir != m.filePicker.workdir {
		return m
	}
	m.filePicker.loading = false
	m.filePicker.files = msg.files
	m.bumpDomain(domainWorkspaceFiles)
	return m
}

func (m Model) filePickerItems() []dialog.Item[intent] {
	if m.filePicker.loading && len(m.filePicker.files) == 0 {
		return []dialog.Item[intent]{{
			Category: "Workspace files",
			Title:    "Loading workspace files…",
			Disabled: true,
		}}
	}
	if len(m.filePicker.files) == 0 {
		return []dialog.Item[intent]{{
			Category: "Workspace files",
			Title:    "No workspace files found",
			Disabled: true,
		}}
	}
	workdir := m.filePicker.workdir
	items := make([]dialog.Item[intent], len(m.filePicker.files))
	for i, file := range m.filePicker.files {
		rel := file
		items[i] = dialog.Item[intent]{
			Key:      rel,
			Category: "Workspace files",
			Title:    rel,
			Intent: func(m Model) (Model, tea.Cmd) {
				target, err := resolveEditPath(workdir, rel)
				if err != nil {
					return m, m.setToast(toastError, formatError(err))
				}
				return m.openFileInEditor(workdir, target, 0)
			},
		}
	}
	return items
}

func (m Model) runExecCommand(raw string) (Model, tea.Cmd) {
	command := strings.TrimSpace(raw)
	if command == "" {
		return m, m.setToast(toastError, "Usage: /exec <command>")
	}
	workdir, toastCmd, ok := m.requireWorkspaceDir()
	if !ok {
		return m, toastCmd
	}
	m = m.cancelExec()
	id := m.nextRevision()
	parentCtx := m.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, execTimeout)
	m.execRun = execState{
		id:      id,
		command: command,
		workdir: workdir,
		running: true,
		cancel:  cancel,
	}
	m.bumpDomain(domainExec)
	m = m.openTextWithCloseDomains(
		"Exec",
		dialog.Large,
		domainExec|domainTheme,
		Model.execBody,
		Model.cancelExec,
		modelAction("a", "Attach", Model.attachExecOutput),
	)
	return m, runExecCmd(ctx, m.envLookup(), id, workdir, command, execOutputLimit)
}

func runExecCmd(ctx context.Context, getenv func(string) string, id uint64, workdir, command string, limit int) tea.Cmd {
	return func() tea.Msg {
		start := time.Now()
		cmd := buildExecCmd(ctx, getenv, workdir, command)
		proc.KillGroupOnCancel(cmd)
		stdout := &proc.CappedBuffer{Limit: limit}
		stderr := &proc.CappedBuffer{Limit: limit}
		cmd.Stdout = stdout
		cmd.Stderr = stderr
		err := cmd.Run()
		exitCode := 0
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				exitCode = exitErr.ExitCode()
			} else {
				exitCode = -1
			}
		}
		return execFinishedMsg{
			id:              id,
			stdout:          stdout.String(),
			stderr:          stderr.String(),
			truncatedStdout: stdout.Truncated(),
			truncatedStderr: stderr.Truncated(),
			exitCode:        exitCode,
			err:             err,
			duration:        time.Since(start),
		}
	}
}

func (m Model) finishExecCommand(msg execFinishedMsg) (Model, tea.Cmd) {
	if msg.id != m.execRun.id {
		return m, nil
	}
	if m.execRun.cancel != nil {
		m.execRun.cancel()
		m.execRun.cancel = nil
	}
	m.execRun.running = false
	m.execRun.stdout = msg.stdout
	m.execRun.stderr = msg.stderr
	m.execRun.truncatedStdout = msg.truncatedStdout
	m.execRun.truncatedStderr = msg.truncatedStderr
	m.execRun.exitCode = msg.exitCode
	m.execRun.err = msg.err
	m.execRun.duration = msg.duration
	m.bumpDomain(domainExec)
	return m.refreshAfterExternal(m.execRun.workdir)
}

func (m Model) cancelExec() Model {
	if m.execRun.cancel != nil {
		m.execRun.cancel()
		m.execRun.cancel = nil
	}
	m.execRun.running = false
	m.bumpDomain(domainExec)
	return m
}

func (m Model) attachExecOutput() (Model, tea.Cmd) {
	if m.execRun.running {
		return m, m.setToast(toastInfo, "Command is still running")
	}
	if strings.TrimSpace(m.execRun.command) == "" {
		return m, nil
	}
	label := execReferenceLabel(m.execRun.command)
	formatted := formatExecAttachment(m.execRun)
	m = m.withComposer(m.composer.Reference(label, formatted))
	m = m.popDialog()
	return m, m.setToast(toastInfo, "Attached command output")
}

func execReferenceLabel(command string) string {
	preview := strings.Join(strings.Fields(ui.Sanitize(command)), " ")
	if preview == "" {
		return "Exec"
	}
	return "Exec: " + ui.Truncate(preview, 32)
}

func execStatusText(state execState) string {
	if state.err == nil {
		return fmt.Sprintf("exit 0 · %s", state.duration.Round(time.Millisecond))
	}
	switch {
	case errors.Is(state.err, context.DeadlineExceeded):
		return fmt.Sprintf("timed out after %s", state.duration.Round(time.Millisecond))
	case errors.Is(state.err, context.Canceled):
		return "cancelled"
	default:
		return fmt.Sprintf("exit %d · %s", state.exitCode, state.duration.Round(time.Millisecond))
	}
}

func markdownFence(content string) string {
	longest := 0
	run := 0
	for i := range len(content) {
		if content[i] == '`' {
			run++
			if run > longest {
				longest = run
			}
		} else {
			run = 0
		}
	}
	return strings.Repeat("`", max(3, longest+1))
}

func formatExecAttachment(state execState) string {
	var body strings.Builder
	body.WriteString("$ ")
	body.WriteString(ui.Sanitize(state.command))
	body.WriteByte('\n')
	body.WriteString(execStatusText(state))

	appendSection := func(label, raw string, truncated bool) {
		if raw == "" && !truncated {
			return
		}
		body.WriteString("\n\n")
		body.WriteString(label)
		if truncated {
			body.WriteString(" (truncated)")
		}
		body.WriteString(":\n")
		body.WriteString(strings.TrimRight(ui.Sanitize(raw), "\n"))
	}

	appendSection("stdout", state.stdout, state.truncatedStdout)
	appendSection("stderr", state.stderr, state.truncatedStderr)
	if state.stdout == "" && state.stderr == "" && !state.truncatedStdout && !state.truncatedStderr {
		body.WriteString("\n\n(no output)")
	}

	content := body.String()
	fence := markdownFence(content)
	return fence + "text\n" + content + "\n" + fence
}

func (m Model) execBody(width int) []string {
	state := m.execRun
	muted := ui.Fg(m.palette.Muted)
	strong := ui.Fg(m.palette.Text).Bold(true)
	errStyle := ui.Fg(m.palette.Error)
	okStyle := ui.Fg(m.palette.Success)
	warnStyle := ui.Fg(m.palette.Warning)

	lines := []string{
		strong.Render(ui.Truncate("$ "+ui.Sanitize(state.command), width)),
		muted.Render(ui.Truncate(ui.Sanitize(state.workdir), width)),
	}
	if state.running {
		lines = append(lines, "", muted.Render("Running… (esc to cancel)"))
		return lines
	}

	statusText := execStatusText(state)
	status := okStyle.Render(statusText)
	if state.err != nil {
		if errors.Is(state.err, context.Canceled) {
			status = warnStyle.Render(statusText)
		} else {
			status = errStyle.Render(statusText)
		}
	}
	lines = append(lines, status)

	appendOutput := func(label, body string, truncated bool, styleFn func(string) string) {
		if body == "" && !truncated {
			return
		}
		header := label
		if truncated {
			header += " (truncated)"
		}
		lines = append(lines, "", muted.Bold(true).Render(header))
		clean := strings.TrimRight(ui.SanitizeText(body), "\n")
		for rawLine := range strings.SplitSeq(clean, "\n") {
			for wrapped := range strings.SplitSeq(ansi.Wrap(rawLine, max(width, 1), ""), "\n") {
				lines = append(lines, styleFn(wrapped))
			}
		}
	}

	textStyle := ui.Fg(m.palette.Text)
	appendOutput("stdout", state.stdout, state.truncatedStdout, func(s string) string { return textStyle.Render(s) })
	appendOutput("stderr", state.stderr, state.truncatedStderr, func(s string) string { return errStyle.Render(s) })
	if state.stdout == "" && state.stderr == "" {
		lines = append(lines, "", muted.Render("(no output)"))
	}
	return lines
}
