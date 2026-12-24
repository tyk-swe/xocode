package tui

import (
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/tui/composer"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
)

type externalEditorFinishedMsg struct {
	path   string
	draft  composer.Draft
	origin viewOrigin
	err    error
}

func resolveEditorCommand(getenv func(string) string, lookPath func(string) (string, error)) (string, []string, error) {
	raw := cmp.Or(strings.TrimSpace(getenv("VISUAL")), strings.TrimSpace(getenv("EDITOR")))
	if raw == "" {
		return "", nil, fmt.Errorf("No external editor configured (set $VISUAL or $EDITOR)")
	}
	parts, err := splitEditorCommand(raw)
	if err != nil {
		return "", nil, fmt.Errorf("Invalid editor command: %w", err)
	}
	if len(parts) == 0 {
		return "", nil, fmt.Errorf("No external editor configured (set $VISUAL or $EDITOR)")
	}
	resolved, err := lookPath(parts[0])
	if err != nil {
		return "", nil, fmt.Errorf("Editor %q not found: %w", parts[0], err)
	}
	return resolved, parts[1:], nil
}

func splitEditorCommand(raw string) ([]string, error) {
	var args []string
	var cur strings.Builder
	inToken := false
	var quote rune
	escaped := false

	for _, r := range raw {
		if escaped {
			cur.WriteRune(r)
			inToken = true
			escaped = false
			continue
		}
		if quote != 0 {
			if quote == '"' && r == '\\' {
				escaped = true
				continue
			}
			if r == quote {
				quote = 0
				continue
			}
			cur.WriteRune(r)
			continue
		}
		switch {
		case r == '\'' || r == '"':
			quote = r
			inToken = true
		case r == '\\' && runtime.GOOS != "windows":
			escaped = true
			inToken = true
		case unicode.IsSpace(r):
			if inToken {
				args = append(args, cur.String())
				cur.Reset()
				inToken = false
			}
		default:
			cur.WriteRune(r)
			inToken = true
		}
	}
	if escaped {
		return nil, fmt.Errorf("trailing escape")
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated quote")
	}
	if inToken {
		args = append(args, cur.String())
	}
	return args, nil
}

func writeEditorTempFile(seed string) (string, error) {
	file, err := os.CreateTemp("", "xocode-prompt-*.md")
	if err != nil {
		return "", fmt.Errorf("Create temp prompt file: %w", err)
	}
	path := file.Name()
	if _, err := file.WriteString(seed); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return "", fmt.Errorf("Write temp prompt file: %w", err)
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("Close temp prompt file: %w", err)
	}
	return path, nil
}

func (m Model) prepareExternalEditor(sc SlashCommand) (*exec.Cmd, externalEditorFinishedMsg, error) {
	draft := m.composer.Draft()
	seed := draft.Text()
	if sc.Name != "" {
		draft = composer.Plain(sc.Raw)
		seed = sc.Raw
	}
	bin, args, err := resolveEditorCommand(os.Getenv, exec.LookPath)
	if err != nil {
		return nil, externalEditorFinishedMsg{draft: draft}, err
	}
	path, err := writeEditorTempFile(seed)
	if err != nil {
		return nil, externalEditorFinishedMsg{draft: draft}, err
	}
	cmdArgs := make([]string, 0, len(args)+1)
	cmdArgs = append(cmdArgs, args...)
	cmdArgs = append(cmdArgs, path)
	cmd := exec.Command(bin, cmdArgs...)
	if dir := m.activeWorkspaceDir(); dir != "" {
		if info, statErr := os.Stat(dir); statErr == nil && info.IsDir() {
			cmd.Dir = dir
		}
	}
	return cmd, externalEditorFinishedMsg{path: path, draft: draft, origin: m.origin()}, nil
}

func (m Model) openExternalEditor(sc SlashCommand) (Model, tea.Cmd) {
	if !m.enabled(keymap.InputEditor) {
		return m, nil
	}
	cmd, finished, err := m.prepareExternalEditor(sc)
	if err != nil {
		if sc.Name != "" && !finished.draft.Empty() {
			m = m.withComposer(m.composer.Restore(finished.draft))
		}
		return m, m.setToast(toastError, err.Error())
	}
	return m, tea.ExecProcess(cmd, func(runErr error) tea.Msg {
		msg := finished
		msg.err = runErr
		return msg
	})
}

func (m Model) finishExternalEditor(msg externalEditorFinishedMsg) (Model, tea.Cmd) {
	if msg.path != "" {
		defer os.Remove(msg.path)
	}
	if msg.err != nil {
		if msg.origin == m.origin() && m.composer.Empty() && !msg.draft.Empty() {
			m = m.withComposer(m.composer.Restore(msg.draft))
		}
		return m, m.setToast(toastError, "External editor failed: "+msg.err.Error())
	}
	if msg.origin != m.origin() {
		return m, nil
	}
	data, err := os.ReadFile(msg.path)
	if err != nil {
		return m, m.setToast(toastError, "Failed to read edited prompt: "+err.Error())
	}
	return m.withComposer(m.composer.Restore(msg.draft.WithEditedText(string(data)))), nil
}
