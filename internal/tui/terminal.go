package tui

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/terminal"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const (
	terminalHeaderRows = 2
	terminalFooterRows = 1
	terminalChromeRows = terminalHeaderRows + terminalFooterRows
)

type terminalsLoadedMsg struct {
	threadID domain.ThreadID
	sessions []domain.TerminalSession
	err      error
}

type terminalOpenedMsg struct {
	requestID uint64
	snapshot  domain.TerminalSnapshot
	input     string
	err       error
}

type projectScriptsLoadedMsg struct {
	origin viewOrigin
	name   string
	result ProjectShowResult
	err    error
}

type terminalWriteErrMsg struct {
	threadID   domain.ThreadID
	terminalID domain.TerminalID
	err        error
}

type terminalClosedMsg struct {
	threadID   domain.ThreadID
	terminalID domain.TerminalID
	err        error
}

type terminalScreen struct {
	threadID     domain.ThreadID
	session      domain.TerminalSession
	scrollback   *terminal.Scrollback
	scrollOffset int
	selectMode   bool
	cursorLine   int
	anchorLine   int
	loading      bool
	requestID    uint64
}

func (m Model) terminalViewportSize() (int, int) {
	cols := max(m.width, 40)
	rows := max(m.height-terminalChromeRows, 6)
	return cols, rows
}

func (m Model) threadTerminals(threadID domain.ThreadID) []domain.TerminalSession {
	if threadID == "" || m.terminals == nil {
		return nil
	}
	return m.terminals[threadID]
}

func (m *Model) setThreadTerminals(threadID domain.ThreadID, sessions []domain.TerminalSession) {
	if threadID == "" {
		return
	}
	if m.terminals == nil {
		m.terminals = make(map[domain.ThreadID][]domain.TerminalSession)
	}
	if len(sessions) == 0 {
		delete(m.terminals, threadID)
	} else {
		m.terminals[threadID] = slices.Clone(sessions)
	}
	m.bumpDomain(domainTerminals)
}

func (m *Model) upsertTerminalSession(sess domain.TerminalSession, removed bool) {
	if sess.ThreadID == "" || sess.ID == "" {
		return
	}
	existing := slices.Clone(m.threadTerminals(sess.ThreadID))
	idx := slices.IndexFunc(existing, func(s domain.TerminalSession) bool { return s.ID == sess.ID })
	if removed {
		if idx >= 0 {
			existing = slices.Delete(existing, idx, idx+1)
		}
		m.setThreadTerminals(sess.ThreadID, existing)
		return
	}
	if idx >= 0 {
		existing[idx] = sess
	} else {
		existing = append(existing, sess)
	}
	slices.SortFunc(existing, func(a, b domain.TerminalSession) int {
		if a.Status != b.Status {
			if a.Status == domain.TerminalStatusRunning {
				return -1
			}
			return 1
		}
		if c := b.UpdatedAt.Compare(a.UpdatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	m.setThreadTerminals(sess.ThreadID, existing)
}

func (m Model) terminalContext() context.Context {
	if m.ctx != nil {
		return m.ctx
	}
	return context.Background()
}

func (m Model) loadTerminalsCmd(threadID domain.ThreadID) tea.Cmd {
	if m.backend == nil || threadID == "" {
		return nil
	}
	backend := m.backend
	ctx := m.terminalContext()
	return func() tea.Msg {
		sessions, err := backend.ListTerminals(ctx, threadID)
		return terminalsLoadedMsg{threadID: threadID, sessions: sessions, err: err}
	}
}

func (m Model) openPersistentTerminal(terminalID domain.TerminalID, createNew bool) (Model, tea.Cmd) {
	return m.openTerminal(domain.TerminalOpenInput{TerminalID: terminalID, CreateNew: createNew}, "")
}

func (m Model) openTerminal(in domain.TerminalOpenInput, input string) (Model, tea.Cmd) {
	workdir, toastCmd, ok := m.requireWorkspaceDir()
	if !ok {
		return m, toastCmd
	}
	if m.backend == nil {
		return m, m.setToast(toastError, "Terminal backend is unavailable")
	}
	threadID := m.activeThreadID
	if threadID == "" {
		return m, m.setToast(toastError, "Open or create a thread before starting a persistent terminal")
	}
	cols, rows := m.terminalViewportSize()
	reqID := m.nextRevision()
	m.terminal = &terminalScreen{
		threadID:   threadID,
		scrollback: terminal.NewScrollback(terminal.DefaultMaxLines, terminal.DefaultMaxBytes),
		loading:    true,
		requestID:  reqID,
	}
	in.ThreadID, in.Workdir, in.Shell = threadID, workdir, resolveShell(m.envLookup())
	in.Cols, in.Rows = cols, rows
	backend := m.backend
	ctx := m.terminalContext()
	return m, func() tea.Msg {
		snap, err := backend.OpenTerminal(ctx, in)
		return terminalOpenedMsg{requestID: reqID, snapshot: snap, input: input, err: err}
	}
}

func (m Model) handleRunCommand(name string) (Model, tea.Cmd) {
	if m.activeThreadID == "" {
		return m, m.setToast(toastError, "Open or create a thread before running a project script")
	}
	projectID := m.activeProjectID()
	if projectID == "" {
		return m, m.setToast(toastError, "No active project")
	}
	origin := m.origin()
	return m, m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		res, err := b.ShowProject(ctx, projectID)
		return projectScriptsLoadedMsg{origin: origin, name: name, result: res, err: err}
	})
}

func (m Model) applyProjectScripts(msg projectScriptsLoadedMsg) (Model, tea.Cmd) {
	if msg.origin != m.origin() {
		return m, nil
	}
	if msg.err != nil {
		return m, m.setToast(toastError, formatErrorWithContext("Failed to load project scripts", msg.err))
	}
	scripts := msg.result.Settings.RunnableScripts()
	match := func(s config.ResolvedProjectScript) bool {
		return msg.name == "" || strings.TrimSpace(s.Name) == msg.name
	}
	i := slices.IndexFunc(scripts, match)
	switch {
	case i >= 0 && msg.name == "":
		return m.openScriptPicker(scripts)
	case i >= 0:
		return m.startProjectScript(scripts[i])
	case slices.ContainsFunc(msg.result.Settings.Scripts, match):
		return m, m.setToast(toastError, fmt.Sprintf("Repository scripts are not trusted · review xocode.toml and run `xocode project trust %s`", msg.result.Project.ID))
	case len(scripts) == 0:
		return m, m.setToast(toastError, "No scripts configured for this project")
	}
	names := make([]string, len(scripts))
	for i, s := range scripts {
		names[i] = s.Name
	}
	return m, m.setToast(toastError, ui.Sanitize(fmt.Sprintf("Unknown script %q (available: %s)", msg.name, strings.Join(names, ", "))))
}

func (m Model) openScriptPicker(scripts []config.ResolvedProjectScript) (Model, tea.Cmd) {
	items := make([]dialog.Item[intent], len(scripts))
	for i, script := range scripts {
		items[i] = dialog.Item[intent]{
			Key:         script.Name,
			Title:       ui.Sanitize(script.Name),
			Description: ui.Sanitize(script.Command),
			Intent: func(m Model) (Model, tea.Cmd) {
				return m.popDialog().startProjectScript(script)
			},
		}
	}
	return m.openList("Run script", dialog.Medium, listSource{
		items: func(Model) []dialog.Item[intent] { return items },
	})
}

func (m Model) startProjectScript(script config.ResolvedProjectScript) (Model, tea.Cmd) {
	return m.openTerminal(domain.TerminalOpenInput{CreateNew: true, Label: script.Name}, script.Command+"\n")
}

func (m Model) handleShellCommand(args []string) (Model, tea.Cmd) {
	if len(args) > 0 {
		switch strings.ToLower(strings.TrimSpace(args[0])) {
		case "new":
			return m.openPersistentTerminal("", true)
		case "list", "ls", "switch":
			return m.openTerminalSwitcher()
		}
	}
	return m.openPersistentTerminal("", false)
}

func (m Model) applyTerminalOpened(msg terminalOpenedMsg) (Model, tea.Cmd) {
	var run tea.Cmd
	if msg.err == nil && msg.input != "" {
		run = m.terminalInputCmd(msg.snapshot.Session.ThreadID, msg.snapshot.Session.ID, msg.input)
	}
	if m.terminal == nil || m.terminal.requestID != msg.requestID {
		return m, run
	}
	if msg.err != nil {
		m.terminal = nil
		return m, m.setToast(toastError, formatErrorWithContext("Failed to open terminal", msg.err))
	}
	sb := terminal.NewScrollback(terminal.DefaultMaxLines, terminal.DefaultMaxBytes)
	if len(msg.snapshot.Lines) > 0 {
		sb.Append(strings.Join(msg.snapshot.Lines, "\n"))
	}
	selectMode := msg.snapshot.Session.Status != domain.TerminalStatusRunning
	cursor := sb.LineCount()
	if cursor <= 0 {
		cursor = 1
	}
	m.terminal = &terminalScreen{
		threadID:   msg.snapshot.Session.ThreadID,
		session:    msg.snapshot.Session,
		scrollback: sb,
		selectMode: selectMode,
		cursorLine: cursor,
		requestID:  msg.requestID,
	}
	m.upsertTerminalSession(msg.snapshot.Session, false)
	return m, tea.Batch(run, m.loadTerminalsCmd(msg.snapshot.Session.ThreadID))
}

func (m Model) applyTerminalEvent(ev *domain.TerminalEvent) (Model, tea.Cmd) {
	if ev == nil {
		return m, nil
	}
	m.upsertTerminalSession(ev.Session, ev.Removed)
	if m.terminal == nil || m.terminal.threadID != ev.ThreadID || m.terminal.session.ID != ev.TerminalID {
		return m, nil
	}
	if ev.Removed {
		m.terminal = nil
		return m, m.setToast(toastInfo, "Terminal closed")
	}
	ts := *m.terminal
	ts.session = ev.Session
	if ev.Output != "" && ts.scrollback != nil {
		ts.scrollback.Append(ev.Output)
		if !ts.selectMode {
			ts.cursorLine = max(ts.scrollback.LineCount(), 1)
		}
	}
	if ev.Session.Status != domain.TerminalStatusRunning && !ts.selectMode {
		ts.selectMode = true
		ts.cursorLine = max(ts.scrollback.LineCount(), 1)
	}
	m.terminal = &ts
	return m, nil
}

func (m Model) detachTerminal() (Model, tea.Cmd) {
	if m.terminal == nil {
		return m, nil
	}
	workdir := m.terminal.session.Workdir
	m.terminal = nil
	return m.refreshAfterExternal(workdir)
}

func (m Model) resizeActiveTerminalCmd() tea.Cmd {
	if m.backend == nil || m.terminal == nil || m.terminal.loading || m.terminal.session.Status != domain.TerminalStatusRunning {
		return nil
	}
	cols, rows := m.terminalViewportSize()
	if cols == m.terminal.session.Cols && rows == m.terminal.session.Rows {
		return nil
	}
	m.terminal.session.Cols = cols
	m.terminal.session.Rows = rows
	backend := m.backend
	ctx := m.terminalContext()
	threadID := m.terminal.threadID
	termID := m.terminal.session.ID
	return func() tea.Msg {
		_ = backend.ResizeTerminal(ctx, domain.TerminalResizeInput{
			ThreadID:   threadID,
			TerminalID: termID,
			Cols:       cols,
			Rows:       rows,
		})
		return nil
	}
}

func (m Model) writeTerminalCmd(data string) tea.Cmd {
	if m.backend == nil || m.terminal == nil || data == "" || m.terminal.session.Status != domain.TerminalStatusRunning {
		return nil
	}
	return m.terminalInputCmd(m.terminal.threadID, m.terminal.session.ID, data)
}

func (m Model) terminalInputCmd(threadID domain.ThreadID, termID domain.TerminalID, data string) tea.Cmd {
	backend := m.backend
	ctx := m.terminalContext()
	return func() tea.Msg {
		err := backend.WriteTerminal(ctx, domain.TerminalWriteInput{
			ThreadID:   threadID,
			TerminalID: termID,
			Data:       data,
		})
		if err != nil {
			return terminalWriteErrMsg{threadID: threadID, terminalID: termID, err: err}
		}
		return nil
	}
}

func (m Model) closeTerminalCmd(threadID domain.ThreadID, termID domain.TerminalID) tea.Cmd {
	if m.backend == nil || threadID == "" || termID == "" {
		return nil
	}
	backend := m.backend
	ctx := m.terminalContext()
	return func() tea.Msg {
		err := backend.CloseTerminal(ctx, domain.TerminalCloseInput{
			ThreadID:   threadID,
			TerminalID: termID,
		})
		return terminalClosedMsg{threadID: threadID, terminalID: termID, err: err}
	}
}

func (m Model) handleTerminalCtrlC() (Model, tea.Cmd) {
	if m.terminal == nil {
		return m, nil
	}
	if !m.terminal.selectMode && m.terminal.session.Status == domain.TerminalStatusRunning {
		return m, m.writeTerminalCmd("\x03")
	}
	return m.detachTerminal()
}

func (m Model) handleTerminalPaste(msg tea.PasteMsg) (Model, tea.Cmd) {
	if m.terminal == nil || m.terminal.selectMode || m.terminal.session.Status != domain.TerminalStatusRunning {
		return m, nil
	}
	return m, m.writeTerminalCmd(msg.Content)
}

func (m Model) handleTerminalMouse(msg tea.MouseMsg) (Model, tea.Cmd) {
	if m.terminal == nil {
		return m, nil
	}
	switch msg.(type) {
	case tea.MouseWheelMsg:
		mouse := msg.Mouse()
		ts := *m.terminal
		lines := ts.scrollback.LineCount()
		_, viewH := m.terminalViewportSize()
		maxOffset := max(lines-viewH, 0)
		if mouse.Button == tea.MouseWheelUp {
			ts.scrollOffset = min(ts.scrollOffset+3, maxOffset)
		} else if mouse.Button == tea.MouseWheelDown {
			ts.scrollOffset = max(ts.scrollOffset-3, 0)
		}
		m.terminal = &ts
	}
	return m, nil
}

func (m Model) handleTerminalKey(msg tea.KeyPressMsg) (Model, tea.Cmd) {
	if m.terminal == nil {
		return m, nil
	}
	key := msg.String()
	if m.terminal.loading {
		if key == "esc" || key == `ctrl+\` {
			return m.detachTerminal()
		}
		return m, nil
	}

	if key == `ctrl+\` {
		return m.detachTerminal()
	}
	if key == "alt+t" {
		return m.openTerminalSwitcher()
	}
	if key == "alt+n" {
		return m.openPersistentTerminal("", true)
	}

	running := m.terminal.session.Status == domain.TerminalStatusRunning
	if running && !m.terminal.selectMode {
		if key == "alt+v" {
			ts := *m.terminal
			ts.selectMode = true
			ts.anchorLine = 0
			ts.cursorLine = max(ts.scrollback.LineCount(), 1)
			m.terminal = &ts
			return m, nil
		}
		if seq := encodeTerminalKey(msg); seq != "" {
			if m.terminal.scrollOffset > 0 {
				ts := *m.terminal
				ts.scrollOffset = 0
				m.terminal = &ts
			}
			return m, m.writeTerminalCmd(seq)
		}
		return m, nil
	}

	return m.handleTerminalSelectKey(key)
}

func (m Model) handleTerminalSelectKey(key string) (Model, tea.Cmd) {
	ts := *m.terminal
	total := ts.scrollback.LineCount()
	_, viewH := m.terminalViewportSize()
	if total == 0 {
		switch key {
		case "esc", "q":
			if ts.session.Status == domain.TerminalStatusRunning {
				ts.selectMode = false
				m.terminal = &ts
				return m, nil
			}
			return m.detachTerminal()
		case "i":
			if ts.session.Status == domain.TerminalStatusRunning {
				ts.selectMode = false
				m.terminal = &ts
				return m, nil
			}
		case "s":
			return m.openTerminalSwitcher()
		case "n":
			return m.openPersistentTerminal("", true)
		}
		return m, nil
	}

	ts.cursorLine = clampLine(ts.cursorLine, total)
	stepHalf := max(viewH/2, 1)

	switch key {
	case "j", "down":
		ts.cursorLine = clampLine(ts.cursorLine+1, total)
	case "k", "up":
		ts.cursorLine = clampLine(ts.cursorLine-1, total)
	case "pgdown", "ctrl+d":
		ts.cursorLine = clampLine(ts.cursorLine+stepHalf, total)
	case "pgup", "ctrl+u":
		ts.cursorLine = clampLine(ts.cursorLine-stepHalf, total)
	case "g", "home":
		ts.cursorLine = 1
	case "G", "end":
		ts.cursorLine = total
	case "v", " ":
		if ts.anchorLine == 0 {
			ts.anchorLine = ts.cursorLine
		} else {
			ts.anchorLine = 0
		}
	case "a", "enter":
		m.terminal = &ts
		return m.attachTerminalSelection()
	case "s":
		m.terminal = &ts
		return m.openTerminalSwitcher()
	case "n":
		m.terminal = &ts
		return m.openPersistentTerminal("", true)
	case "i":
		if ts.session.Status == domain.TerminalStatusRunning {
			ts.selectMode = false
			ts.anchorLine = 0
			ts.scrollOffset = 0
			m.terminal = &ts
			return m, nil
		}
	case "esc", "q":
		if key == "esc" && ts.anchorLine != 0 {
			ts.anchorLine = 0
			m.terminal = &ts
			return m, nil
		}
		if key == "esc" && ts.session.Status == domain.TerminalStatusRunning {
			ts.selectMode = false
			ts.anchorLine = 0
			ts.scrollOffset = 0
			m.terminal = &ts
			return m, nil
		}
		return m.detachTerminal()
	}

	ts.scrollOffset = ensureLineVisible(ts.cursorLine, total, viewH, ts.scrollOffset)
	m.terminal = &ts
	return m, nil
}

func (m Model) terminalSelectionBounds() (int, int) {
	if m.terminal == nil || m.terminal.scrollback == nil {
		return 0, 0
	}
	total := m.terminal.scrollback.LineCount()
	if total == 0 {
		return 0, 0
	}
	cursor := clampLine(m.terminal.cursorLine, total)
	if m.terminal.anchorLine <= 0 {
		return cursor, cursor
	}
	anchor := clampLine(m.terminal.anchorLine, total)
	if anchor <= cursor {
		return anchor, cursor
	}
	return cursor, anchor
}

func (m Model) attachTerminalSelection() (Model, tea.Cmd) {
	if m.terminal == nil || m.terminal.scrollback == nil {
		return m, nil
	}
	start, end := m.terminalSelectionBounds()
	if start == 0 || end == 0 {
		return m, m.setToast(toastInfo, "No terminal output to attach")
	}
	normalized, start, end := terminal.NormalizeRange(m.terminal.scrollback.Lines(), start, end)
	sess := m.terminal.session
	label := cmp.Or(strings.TrimSpace(sess.Label), string(sess.ID))
	ref := domain.TerminalReference{
		TerminalID:    sess.ID,
		TerminalLabel: label,
		LineStart:     start,
		LineEnd:       end,
	}
	pillLabel := terminalReferenceLabel(ref)
	formatted := formatTerminalAttachment(ref, normalized)
	nextComposer, added := m.composer.TerminalReference(ref, pillLabel, formatted)
	if !added {
		return m, m.setToast(toastInfo, "Terminal lines already attached")
	}
	m = m.withComposer(nextComposer)
	m, refreshCmd := m.detachTerminal()
	return m, tea.Batch(refreshCmd, m.setToast(toastInfo, "Attached "+pillLabel))
}

func terminalReferenceLabel(ref domain.TerminalReference) string {
	label := ui.Truncate(strings.Join(strings.Fields(ui.Sanitize(ref.TerminalLabel)), " "), 24)
	if label == "" {
		label = "Terminal"
	}
	if ref.LineStart == ref.LineEnd {
		return fmt.Sprintf("%s L%d", label, ref.LineStart)
	}
	return fmt.Sprintf("%s L%d-L%d", label, ref.LineStart, ref.LineEnd)
}

func formatTerminalAttachment(ref domain.TerminalReference, normalizedText string) string {
	var body strings.Builder
	body.WriteString("Terminal: ")
	body.WriteString(ui.Sanitize(ref.TerminalLabel))
	if ref.TerminalID != "" {
		body.WriteString(" (")
		body.WriteString(string(ref.TerminalID))
		body.WriteByte(')')
	}
	if ref.LineStart == ref.LineEnd {
		fmt.Fprintf(&body, " line %d", ref.LineStart)
	} else {
		fmt.Fprintf(&body, " lines %d-%d", ref.LineStart, ref.LineEnd)
	}
	body.WriteByte('\n')
	fence := markdownFence(normalizedText)
	body.WriteString(fence)
	body.WriteString("text\n")
	body.WriteString(normalizedText)
	body.WriteByte('\n')
	body.WriteString(fence)
	return body.String()
}

func (m Model) openTerminalSwitcher() (Model, tea.Cmd) {
	if m.activeThreadID == "" {
		return m, m.setToast(toastError, "No active thread")
	}
	m, dialogCmd := m.openList("Terminals", dialog.Medium, listSource{
		domains: domainTerminals,
		items:   Model.terminalSwitcherItems,
	})
	return m, tea.Batch(dialogCmd, m.loadTerminalsCmd(m.activeThreadID))
}

func (m Model) terminalSwitcherItems() []dialog.Item[intent] {
	sessions := m.threadTerminals(m.activeThreadID)
	items := make([]dialog.Item[intent], 0, len(sessions)*2+1)
	items = append(items, dialog.Item[intent]{
		Key:         "new-terminal",
		Category:    "Actions",
		Title:       "New persistent terminal",
		Description: "Start a fresh shell in this thread workspace",
		Intent: func(m Model) (Model, tea.Cmd) {
			m = m.popDialog()
			return m.openPersistentTerminal("", true)
		},
	})
	for _, sess := range sessions {
		s := sess
		category := "Running"
		detail := fmt.Sprintf("pid %d · %d lines", s.PID, s.LineCount)
		if s.Status != domain.TerminalStatusRunning {
			category = "Exited"
			detail = fmt.Sprintf("exit %d · %d lines", s.ExitCode, s.LineCount)
		}
		activeMark := ""
		if m.terminal != nil && m.terminal.session.ID == s.ID {
			activeMark = " (attached)"
		}
		items = append(items, dialog.Item[intent]{
			Key:         "attach:" + string(s.ID),
			Category:    category,
			Title:       cmp.Or(s.Label, string(s.ID)) + activeMark,
			Description: detail,
			Intent: func(m Model) (Model, tea.Cmd) {
				m = m.popDialog()
				return m.openPersistentTerminal(s.ID, false)
			},
		})
		items = append(items, dialog.Item[intent]{
			Key:         "close:" + string(s.ID),
			Category:    "Close",
			Title:       "Close " + cmp.Or(s.Label, string(s.ID)),
			Description: "Terminate process and remove scrollback",
			Intent: func(m Model) (Model, tea.Cmd) {
				m = m.popDialog()
				if m.terminal != nil && m.terminal.session.ID == s.ID {
					m.terminal = nil
				}
				return m, m.closeTerminalCmd(s.ThreadID, s.ID)
			},
		})
	}
	return items
}

func (m Model) drawTerminal(buf *lipgloss.Canvas) {
	if m.terminal == nil {
		return
	}
	w, h := m.width, m.height
	ts := m.terminal
	muted := ui.Fg(m.palette.Muted)
	strong := ui.Fg(m.palette.Text).Bold(true)

	label := cmp.Or(ts.session.Label, "Terminal")
	statusBadge := pill("running", m.palette.Success, m.palette.Element)
	if ts.loading {
		statusBadge = pill("opening", m.palette.Build, m.palette.Selected)
	} else if ts.session.Status != domain.TerminalStatusRunning {
		statusBadge = pill(fmt.Sprintf("exit %d", ts.session.ExitCode), m.palette.Muted, m.palette.Element)
	}

	left := strong.Render(ui.Sanitize(label)) + " " + statusBadge
	if ts.session.PID > 0 && ts.session.Status == domain.TerminalStatusRunning {
		left += " " + muted.Render(fmt.Sprintf("pid %d", ts.session.PID))
	}
	if ts.selectMode {
		left += " " + pill("SELECT", m.palette.Warning, m.palette.Element)
	}
	sessions := m.threadTerminals(ts.threadID)
	if len(sessions) > 1 {
		idx := slices.IndexFunc(sessions, func(s domain.TerminalSession) bool { return s.ID == ts.session.ID })
		if idx >= 0 {
			left += " " + muted.Render(fmt.Sprintf("[%d/%d]", idx+1, len(sessions)))
		}
	}
	right := muted.Render(ui.Truncate(ui.Sanitize(ts.session.Workdir), max(w/3, 12)))
	paneRect{x: 0, y: 0, w: w, h: 1}.draw(buf, " "+alignLeftRight(left, right, max(w-2, 1)), m.palette.Panel)

	lines := ts.scrollback.Lines()
	total := len(lines)
	infoLeft := fmt.Sprintf("%d lines", total)
	if ts.scrollback.Truncated() {
		infoLeft += " (capped)"
	}
	if ts.selectMode && total > 0 {
		start, end := m.terminalSelectionBounds()
		if start == end {
			infoLeft += fmt.Sprintf(" · L%d", start)
		} else {
			infoLeft += fmt.Sprintf(" · Selected L%d-L%d (%d lines)", start, end, end-start+1)
		}
	}
	paneRect{x: 0, y: 1, w: w, h: 1}.draw(buf, " "+muted.Render(ui.Truncate(infoLeft, max(w-2, 1))), m.palette.Panel)

	bodyH := max(h-terminalChromeRows, 1)
	var bodyLines []string
	if ts.loading {
		bodyLines = []string{muted.Render("Starting persistent terminal…")}
	} else if total == 0 {
		bodyLines = []string{muted.Render("(waiting for terminal output)")}
	} else {
		maxOffset := max(total-bodyH, 0)
		offset := min(max(ts.scrollOffset, 0), maxOffset)
		endIdx := total - offset
		startIdx := max(endIdx-bodyH, 0)
		selStart, selEnd := m.terminalSelectionBounds()
		gutterW := len(strconv.Itoa(total))
		textStyle := ui.Fg(m.palette.Text)
		cursorStyle := lipgloss.NewStyle().Foreground(m.palette.Text).Background(m.palette.Selected).Bold(true)
		rangeStyle := lipgloss.NewStyle().Foreground(m.palette.Text).Background(m.palette.Element)
		for i := startIdx; i < endIdx; i++ {
			lineNum := i + 1
			clean := terminal.NormalizeLine(lines[i])
			if ts.selectMode {
				prefix := fmt.Sprintf("%*d │ ", gutterW, lineNum)
				avail := max(w-len(prefix)-1, 1)
				rendered := prefix + ui.Truncate(clean, avail)
				switch {
				case lineNum == clampLine(ts.cursorLine, total):
					bodyLines = append(bodyLines, cursorStyle.Width(w).Render(rendered))
				case ts.anchorLine > 0 && lineNum >= selStart && lineNum <= selEnd:
					bodyLines = append(bodyLines, rangeStyle.Width(w).Render(rendered))
				default:
					bodyLines = append(bodyLines, muted.Render(prefix)+textStyle.Render(ui.Truncate(clean, avail)))
				}
			} else {
				bodyLines = append(bodyLines, textStyle.Render(ui.Truncate(clean, max(w-1, 1))))
			}
		}
	}
	paneRect{x: 0, y: terminalHeaderRows, w: w, h: bodyH}.draw(buf, strings.Join(bodyLines, "\n"), m.palette.Screen)

	var hints []string
	if ts.session.Status == domain.TerminalStatusRunning && !ts.selectMode {
		hints = []string{
			keyHint(m.palette, `ctrl+\`, "detach"),
			keyHint(m.palette, "alt+v", "select/attach"),
			keyHint(m.palette, "alt+t", "sessions"),
			keyHint(m.palette, "alt+n", "new"),
		}
	} else {
		hints = []string{
			keyHint(m.palette, "j/k", "move"),
			keyHint(m.palette, "v", "select range"),
			keyHint(m.palette, "a", "attach to draft"),
			keyHint(m.palette, "s", "sessions"),
			keyHint(m.palette, "n", "new"),
		}
		if ts.session.Status == domain.TerminalStatusRunning {
			hints = append(hints, keyHint(m.palette, "i", "live"))
		}
		hints = append(hints, keyHint(m.palette, "esc", "detach"))
	}
	paneRect{x: 0, y: h - 1, w: w, h: 1}.draw(buf, " "+ui.Truncate(strings.Join(hints, "  "), max(w-2, 1)), m.palette.Panel)
}

func clampLine(line, total int) int {
	if total <= 0 {
		return 0
	}
	if line < 1 {
		return 1
	}
	if line > total {
		return total
	}
	return line
}

func ensureLineVisible(line, total, viewH, offset int) int {
	if total <= viewH || viewH <= 0 {
		return 0
	}
	maxOffset := total - viewH
	offset = min(max(offset, 0), maxOffset)
	endLine := total - offset
	startLine := endLine - viewH + 1
	if line < startLine {
		return min(total-(line+viewH-1), maxOffset)
	}
	if line > endLine {
		return max(total-line, 0)
	}
	return offset
}

func encodeTerminalKey(msg tea.KeyPressMsg) string {
	switch msg.String() {
	case "enter":
		return "\r"
	case "backspace":
		return "\x7f"
	case "tab":
		return "\t"
	case "shift+tab":
		return "\x1b[Z"
	case "esc":
		return "\x1b"
	case "up":
		return "\x1b[A"
	case "down":
		return "\x1b[B"
	case "right":
		return "\x1b[C"
	case "left":
		return "\x1b[D"
	case "home":
		return "\x1b[H"
	case "end":
		return "\x1b[F"
	case "delete":
		return "\x1b[3~"
	case "pgup":
		return "\x1b[5~"
	case "pgdown":
		return "\x1b[6~"
	case "space":
		return " "
	}
	if strings.HasPrefix(msg.String(), "ctrl+") && len(msg.String()) == len("ctrl+a") {
		ch := msg.String()[len("ctrl+")]
		if ch >= 'a' && ch <= 'z' {
			return string(rune(ch - 'a' + 1))
		}
	}
	if msg.Text != "" {
		return msg.Text
	}
	return ""
}
