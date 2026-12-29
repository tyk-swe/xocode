package tui

import (
	"cmp"
	"context"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/app/choices"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/composer"
	"github.com/tyk-swe/xocode/internal/tui/transcript"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

const (
	sideChatMinWidth    = 36
	sideChatMaxWidth    = 60
	sideChatChromeLines = 6
)

type sideChatPane struct {
	threadID        domain.ThreadID
	contextThreadID domain.ThreadID
	contextTitle    string
	proj            *domain.ThreadProjection
	activeRunProj   *domain.ThreadProjection
	activeRunID     domain.RunID
	timeline        transcript.Model
	composer        composer.Model
	hasSent         bool
	loading         bool
	openSeq         uint64
}

func activeRunIDFromProjection(proj *domain.ThreadProjection) domain.RunID {
	if proj == nil {
		return ""
	}
	for i := len(proj.Runs) - 1; i >= 0; i-- {
		if domain.IsRunActive(proj.Runs[i].Status) {
			return proj.Runs[i].ID
		}
	}
	return ""
}

func (sc *sideChatPane) setProjection(proj *domain.ThreadProjection) {
	sc.proj = proj
	sc.activeRunProj = proj
	sc.activeRunID = activeRunIDFromProjection(proj)
}

type sideChatOpenedMsg struct {
	contextThreadID domain.ThreadID
	projection      domain.ThreadProjection
	prompt          string
	openSeq         uint64
	resumed         bool
	staleCachedID   domain.ThreadID
	err             error
}

type sideChatClosedMsg struct {
	threadID domain.ThreadID
	err      error
}

type sideChatSentMsg struct {
	threadID    domain.ThreadID
	prompt      string
	prevHasSent bool
	err         error
}

func (m Model) sideChatVisible() bool {
	return m.sideChat != nil && m.diff == nil
}

func (m Model) sideChatContextTitle(contextThreadID domain.ThreadID) string {
	title := string(contextThreadID)
	if m.activeProj != nil && m.activeProj.Thread.ID == contextThreadID {
		return cmp.Or(m.activeProj.Thread.Title, title)
	}
	if shell, ok := m.findThread(contextThreadID); ok {
		return cmp.Or(shell.Title, title)
	}
	return title
}

func (m *Model) rememberSideChat(contextThreadID, threadID domain.ThreadID) {
	if contextThreadID == "" || threadID == "" {
		return
	}
	if m.sideChatThreads == nil {
		m.sideChatThreads = make(map[domain.ThreadID]domain.ThreadID)
	}
	m.sideChatThreads[contextThreadID] = threadID
}

func (m *Model) forgetSideChat(contextThreadID, threadID domain.ThreadID) {
	if m.sideChatThreads == nil || contextThreadID == "" {
		return
	}
	if threadID == "" || m.sideChatThreads[contextThreadID] == threadID {
		delete(m.sideChatThreads, contextThreadID)
	}
}

func (m Model) cachedSideChatID(contextThreadID domain.ThreadID) domain.ThreadID {
	if m.sideChatThreads == nil {
		return ""
	}
	return m.sideChatThreads[contextThreadID]
}

func (m Model) sideChatActiveRunID() domain.RunID {
	if m.sideChat == nil || m.sideChat.loading || m.sideChat.proj == nil {
		return ""
	}
	if m.sideChat.activeRunProj == m.sideChat.proj {
		return m.sideChat.activeRunID
	}
	return activeRunIDFromProjection(m.sideChat.proj)
}

func (m Model) sideChatRunInProgress() bool {
	return m.sideChatActiveRunID() != ""
}

func (m Model) sideChatStopUnresponsive() bool {
	if m.sideChat == nil || m.sideChat.proj == nil {
		return false
	}
	request, found := m.sideChat.proj.StopRequest(m.sideChatActiveRunID())
	return found && request.UnresponsiveAt != nil
}

func (m Model) interruptSideChatRunCmd(reason string) tea.Cmd {
	if m.sideChat == nil || m.sideChat.threadID == "" {
		return nil
	}
	shell := domain.ThreadShell{ID: m.sideChat.threadID}
	if id := m.sideChatActiveRunID(); id != "" {
		shell.ActiveRunID = &id
	}
	cmd, action, err := choices.StopCommand(shell, reason, m.sideChatStopUnresponsive())
	if err != nil {
		return m.setToast(toastError, formatError(err))
	}
	notice := map[string]string{"force stopped": "Force stopped", "interrupted": "Interrupt requested", "stopped": "Side chat stopped"}
	return m.dispatchActionCmd(notice[action], false, cmd)
}

func parseSideChatArgs(raw string) (bool, string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "new" {
		return true, ""
	}
	if rest, ok := strings.CutPrefix(trimmed, "new "); ok {
		return true, strings.TrimSpace(rest)
	}
	if rest, ok := strings.CutPrefix(trimmed, "new\t"); ok {
		return true, strings.TrimSpace(rest)
	}
	return false, trimmed
}

func (m Model) activeThreadLineage() (domain.ThreadLineage, bool) {
	if m.activeProj != nil && m.activeProj.Thread.ID == m.activeThreadID {
		return m.activeProj.Thread.Lineage, true
	}
	if shell, ok := m.findThread(m.activeThreadID); ok {
		return shell.Lineage, true
	}
	return domain.ThreadLineage{}, false
}

func (m Model) openSideChat(raw string) (Model, tea.Cmd) {
	fresh, prompt := parseSideChatArgs(raw)
	return m.openSideChatWithMode(prompt, fresh)
}

func (m Model) openSideChatWithMode(prompt string, fresh bool) (Model, tea.Cmd) {
	if m.diff != nil {
		return m, m.setToast(toastError, "Close diff view before opening side chat")
	}
	if m.activeThreadID == "" {
		return m, m.setToast(toastError, "No active thread for side chat")
	}
	if lineage, ok := m.activeThreadLineage(); ok {
		if lineage.SideChat {
			return m, m.setToast(toastError, "Cannot open a side chat from another side chat")
		}
		if lineage.IsDelegatedTask() {
			return m, m.setToast(toastError, "Cannot open a side chat from a subagent thread")
		}
	}
	trimmed := strings.TrimSpace(prompt)
	if !fresh && m.sideChat != nil && m.sideChat.contextThreadID == m.activeThreadID {
		if m.sideChat.loading {
			return m, nil
		}
		if trimmed != "" {
			return m.sendSideChatPrompt(trimmed)
		}
		return m, nil
	}
	var closeCmd tea.Cmd
	if m.sideChat != nil {
		m, closeCmd = m.closeSideChat()
	}
	sourceID := m.activeThreadID
	var cachedID domain.ThreadID
	if !fresh {
		cachedID = m.cachedSideChatID(sourceID)
	}
	m.sideChatSeq++
	seq := m.sideChatSeq
	m.sideChat = &sideChatPane{
		contextThreadID: sourceID,
		contextTitle:    m.sideChatContextTitle(sourceID),
		timeline:        transcript.New(m.palette),
		composer:        composer.New(m.palette).SetPlaceholder("Ask a side question…"),
		loading:         true,
		openSeq:         seq,
	}
	m.recalculateLayout()
	var scanCmd tea.Cmd
	m, scanCmd = m.syncScanner()
	openCmd := m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		var staleCachedID domain.ThreadID
		if cachedID != "" {
			proj, err := b.GetThread(ctx, cachedID)
			if err == nil && proj.Thread.ID != "" && proj.Thread.DeletedAt == nil {
				return sideChatOpenedMsg{
					contextThreadID: sourceID,
					projection:      proj,
					prompt:          trimmed,
					openSeq:         seq,
					resumed:         true,
				}
			}
			staleCachedID = cachedID
		}
		proj, err := b.ForkThread(ctx, ForkThreadInput{
			SourceThreadID: sourceID,
			SourcePoint:    domain.ThreadForkSourcePoint{Type: "latest_stable"},
			SideChat:       true,
		})
		return sideChatOpenedMsg{
			contextThreadID: sourceID,
			projection:      proj,
			prompt:          trimmed,
			openSeq:         seq,
			staleCachedID:   staleCachedID,
			err:             err,
		}
	})
	return m, tea.Batch(closeCmd, openCmd, scanCmd)
}

func (m Model) handleSideChatOpened(msg sideChatOpenedMsg) (Model, tea.Cmd) {
	if msg.staleCachedID != "" {
		m.forgetSideChat(msg.contextThreadID, msg.staleCachedID)
	}
	stale := m.sideChat == nil || !m.sideChat.loading || m.sideChat.openSeq != msg.openSeq || msg.contextThreadID != m.activeThreadID
	if msg.err != nil {
		if !stale {
			m.sideChat = nil
			m.recalculateLayout()
		}
		return m, m.setToast(toastError, formatErrorWithContext("Side chat failed", msg.err))
	}
	if stale {
		if msg.resumed {
			return m, nil
		}
		return m, m.deleteSideChatIfUnusedCmd(msg.projection.Thread.ID)
	}
	proj := msg.projection
	comp := composer.New(m.palette).SetPlaceholder("Ask a side question…")
	tl := transcript.New(m.palette)
	sc := sideChatPane{
		threadID:        proj.Thread.ID,
		contextThreadID: msg.contextThreadID,
		contextTitle:    m.sideChatContextTitle(msg.contextThreadID),
		timeline:        tl,
		composer:        comp,
		hasSent:         msg.resumed || len(proj.Runs) > 0,
		openSeq:         msg.openSeq,
	}
	sc.setProjection(&proj)
	m.sideChat = &sc
	m.recalculateLayout()
	m.sideChat.timeline = m.sideChat.timeline.Sync(m.transcriptSourceFor(proj, transcript.SyncHintFull))
	if msg.prompt != "" {
		return m.sendSideChatPrompt(msg.prompt)
	}
	return m, nil
}

func (m Model) sendSideChatPrompt(text string) (Model, tea.Cmd) {
	if m.sideChat == nil || m.sideChat.loading {
		return m, nil
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return m, nil
	}
	sc := *m.sideChat
	prevHasSent := sc.hasSent
	sc.hasSent = true
	sc.composer = sc.composer.Reset()
	m.sideChat = &sc
	m.recalculateLayout()
	threadID := sc.threadID
	return m, m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		err := b.SendMessage(ctx, SendMessageInput{
			ThreadID:     threadID,
			Text:         trimmed,
			DispatchMode: domain.DispatchStartImmediately,
		})
		return sideChatSentMsg{
			threadID:    threadID,
			prompt:      trimmed,
			prevHasSent: prevHasSent,
			err:         err,
		}
	})
}

func (m Model) handleSideChatSent(msg sideChatSentMsg) (Model, tea.Cmd) {
	if msg.err == nil {
		if m.sideChat != nil && m.sideChat.threadID == msg.threadID {
			m.rememberSideChat(m.sideChat.contextThreadID, msg.threadID)
		}
		return m, nil
	}
	if m.sideChat != nil && m.sideChat.threadID == msg.threadID {
		sc := *m.sideChat
		if sc.composer.Empty() && msg.prompt != "" {
			sc.composer = sc.composer.SetValue(msg.prompt)
		}
		if sc.proj == nil || len(sc.proj.Runs) == 0 {
			sc.hasSent = msg.prevHasSent
		}
		m.sideChat = &sc
		m.recalculateLayout()
	}
	return m, m.setToast(toastError, formatErrorWithContext("Side chat send failed", msg.err))
}

func (m Model) deleteSideChatIfUnusedCmd(threadID domain.ThreadID) tea.Cmd {
	if threadID == "" {
		return nil
	}
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		_, err := b.Dispatch(ctx, choices.DeleteThreadIfUnused(threadID))
		return sideChatClosedMsg{threadID: threadID, err: err}
	})
}

func (m Model) closeSideChat() (Model, tea.Cmd) {
	if m.sideChat == nil {
		return m, nil
	}
	sc := m.sideChat
	m.sideChat = nil
	if m.chord == chordInterrupt {
		m.chord = chordNone
	}
	m.recalculateLayout()
	if sc.loading || sc.threadID == "" {
		return m, nil
	}
	unused := !sc.hasSent && (sc.proj == nil || len(sc.proj.Runs) == 0)
	if !unused {
		m.rememberSideChat(sc.contextThreadID, sc.threadID)
		return m, nil
	}
	m.forgetSideChat(sc.contextThreadID, sc.threadID)
	return m, m.deleteSideChatIfUnusedCmd(sc.threadID)
}

func (m Model) handleSideChatEscape() (tea.Model, tea.Cmd) {
	if m.sideChat == nil {
		return m, nil
	}
	if m.sideChat.loading {
		return m.closeSideChat()
	}
	if m.sideChatRunInProgress() {
		if m.chord == chordInterrupt {
			m.chord = chordNone
			return m, m.interruptSideChatRunCmd("Interrupted by user (Esc)")
		}
		next, armCmd := m.arm(chordInterrupt, interruptTimeout)
		return next, tea.Batch(armCmd, next.setToast(toastInfo, "Side chat running · press esc again to interrupt"))
	}
	return m.closeSideChat()
}

func (m Model) handleSideChatKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m.sideChat == nil {
		return m, nil
	}
	key := msg.String()
	if key == "esc" {
		return m.handleSideChatEscape()
	}
	if m.chord == chordInterrupt {
		m.chord = chordNone
	}
	if m.sideChat.loading {
		return m, nil
	}
	sendKey := m.sendShortcut()
	switch {
	case key == "ctrl+n":
		return m.openSideChatWithMode("", true)
	case key == sendKey:
		if strings.TrimSpace(m.sideChat.composer.Value()) != "" {
			return m.sendSideChatPrompt(m.sideChat.composer.Value())
		}
		return m, nil
	case key == "enter" && sendKey == config.SendShortcutCtrlEnter:
		sc := *m.sideChat
		sc.composer = sc.composer.Newline()
		m.sideChat = &sc
		m.recalculateLayout()
		return m, nil
	case key == "pgup" || key == "pgdown" || key == "alt+up" || key == "alt+down":
		sc := *m.sideChat
		var cmd tea.Cmd
		sc.timeline, cmd = sc.timeline.Scroll(msg)
		m.sideChat = &sc
		return m, cmd
	}
	sc := *m.sideChat
	var cmd tea.Cmd
	sc.composer, cmd = sc.composer.Update(msg)
	m.sideChat = &sc
	m.recalculateLayout()
	return m, cmd
}

func (m Model) handleSideChatMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if m.sideChat == nil {
		return m, nil
	}
	mouse := msg.Mouse()
	if m.sideChatRect.contains(mouse.X, mouse.Y) {
		if _, ok := wheelStep(msg, 1); ok && !m.sideChat.loading {
			sc := *m.sideChat
			var cmd tea.Cmd
			sc.timeline, cmd = sc.timeline.Scroll(msg)
			m.sideChat = &sc
			return m, cmd
		}
		return m, nil
	}
	if isLeftClick(msg) && !m.sideChatRunInProgress() {
		return m.closeSideChat()
	}
	return m, nil
}

func (m Model) handleSideChatPaste(msg tea.PasteMsg) (tea.Model, tea.Cmd) {
	if m.sideChat == nil || m.sideChat.loading {
		return m, nil
	}
	sc := *m.sideChat
	var cmd tea.Cmd
	sc.composer, cmd = sc.composer.Update(msg)
	m.sideChat = &sc
	m.recalculateLayout()
	return m, cmd
}

func (m Model) applySideChatEvent(ev Event) (Model, tea.Cmd) {
	if m.sideChat == nil {
		return m, nil
	}
	sc := *m.sideChat
	switch {
	case ev.Projection != nil:
		proj := *ev.Projection
		sc.setProjection(&proj)
		if len(proj.Runs) > 0 {
			sc.hasSent = true
		}
		sc.timeline = sc.timeline.Sync(m.transcriptSourceFor(proj, transcript.SyncHintFull))
		m.sideChat = &sc
		return m, nil
	case ev.Metadata != nil && sc.proj != nil && len(ev.DomainEvents) == 0:
		proj := *sc.proj
		proj.Thread = *ev.Metadata
		proj.UpdatedAt = ev.Metadata.UpdatedAt
		sc.setProjection(&proj)
		sc.timeline = sc.timeline.Sync(m.transcriptSourceFor(proj, transcript.SyncHintFull))
		m.sideChat = &sc
		return m, nil
	case len(ev.DomainEvents) > 0 && sc.proj != nil:
		proj := *sc.proj
		hint, err := applyDomainEvents(&proj, ev.DomainEvents)
		if err == nil {
			sc.setProjection(&proj)
			if len(proj.Runs) > 0 {
				sc.hasSent = true
			}
			sc.timeline = sc.timeline.Sync(m.transcriptSourceFor(proj, hint))
			m.sideChat = &sc
			return m, nil
		}
	}
	threadID := sc.threadID
	return m, m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		proj, err := b.GetThread(ctx, threadID)
		return sideChatLoadedMsg{threadID: threadID, projection: proj, err: err}
	})
}

type sideChatLoadedMsg struct {
	threadID   domain.ThreadID
	projection domain.ThreadProjection
	err        error
}

func (m Model) handleSideChatLoaded(msg sideChatLoadedMsg) (Model, tea.Cmd) {
	if msg.err != nil || m.sideChat == nil || m.sideChat.threadID != msg.threadID {
		return m, nil
	}
	sc := *m.sideChat
	proj := msg.projection
	sc.setProjection(&proj)
	if len(proj.Runs) > 0 {
		sc.hasSent = true
	}
	sc.timeline = sc.timeline.Sync(m.transcriptSourceFor(proj, transcript.SyncHintFull))
	m.sideChat = &sc
	return m, nil
}

func (m Model) sideChatPaneWidth() int {
	preferred := max(sidebarWidth, min(sideChatMaxWidth, m.width/2))
	if m.width <= sidebarDockAbove {
		preferred = max(sideChatMinWidth, min(sideChatMaxWidth, m.width-4))
	}
	return min(max(preferred, 1), m.width)
}

func (m *Model) layoutSideChat() {
	if !m.sideChatVisible() {
		return
	}
	pw := m.sideChatPaneWidth()
	m.sideChatRect = paneRect{x: m.width - pw, w: pw, h: m.height}
	contentW := max(pw-2*sidebarInset, 1)
	sc := *m.sideChat
	maxInputRows := max(min(4, m.height/4), 1)
	sc.composer = sc.composer.Resize(contentW, maxInputRows)
	inputH := sc.composer.InputHeight()
	timelineH := max(m.height-sideChatChromeLines-inputH, 1)
	sc.timeline = sc.timeline.SetSize(contentW, timelineH)
	m.sideChat = &sc
}

func (m Model) sideChatView() string {
	if m.sideChat == nil {
		return ""
	}
	sc := m.sideChat
	width := max(m.sideChatRect.w-2*sidebarInset, 1)
	heading := ui.Fg(m.palette.Text).Bold(true)
	muted := ui.Fg(m.palette.Muted)

	runInProgress := m.sideChatRunInProgress()
	headerHint := "esc close"
	if sc.loading {
		headerHint = "esc cancel"
	} else if runInProgress {
		headerHint = "ctrl+c stop"
	}
	header := alignLeftRight(heading.Render("Side chat"), muted.Render(headerHint), width)
	subtitle := ui.Truncate(muted.Render("from "+oneLine(sc.contextTitle)), width)

	inputH := sc.composer.InputHeight()
	timelineH := max(m.sideChatRect.h-sideChatChromeLines-inputH, 1)
	var bodyLines []string
	switch {
	case sc.loading:
		bodyLines = []string{
			"",
			muted.Render(ui.Truncate(ui.SpinnerFrame(m.scanFrame/2)+" Opening side chat…", width)),
		}
	case sc.proj != nil && (len(sc.proj.Messages) > 0 || len(sc.proj.Runs) > 0):
		bodyLines = strings.Split(sc.timeline.View(m.scanFrame/2), "\n")
	default:
		bodyLines = []string{
			"",
			muted.Render(ui.Truncate("Quick question without leaving this thread.", width)),
			muted.Render(ui.Truncate("Unused side chats delete on close.", width)),
		}
	}
	if len(bodyLines) > timelineH {
		bodyLines = bodyLines[len(bodyLines)-timelineH:]
	}
	for len(bodyLines) < timelineH {
		bodyLines = append(bodyLines, "")
	}
	for i, line := range bodyLines {
		bodyLines[i] = ui.Truncate(line, width)
	}

	divider := ui.Fg(m.palette.Border).Render(strings.Repeat("─", width))
	promptLines := sc.composer.Box(width, true, composer.Meta{}).Lines
	for i, line := range promptLines {
		promptLines[i] = ui.Truncate(line, width)
	}
	sendLabel := "enter"
	if m.sendShortcut() == config.SendShortcutCtrlEnter {
		sendLabel = "ctrl+enter"
	}
	hintText := sendLabel + " send · ctrl+n new · esc close"
	switch {
	case sc.loading:
		hintText = "esc cancel"
	case runInProgress && m.chord == chordInterrupt:
		hintText = "esc again to interrupt"
	case runInProgress:
		hintText = "ctrl+c stop · esc×2 interrupt"
	case !sc.hasSent && (sc.proj == nil || len(sc.proj.Runs) == 0):
		hintText = sendLabel + " send · esc discard"
	}
	footer := ui.Truncate(muted.Render(hintText), width)

	maxBody := max(m.sideChatRect.h-len(promptLines)-5, 1)
	if len(bodyLines) > maxBody {
		bodyLines = bodyLines[len(bodyLines)-maxBody:]
	}
	for len(bodyLines) < maxBody {
		bodyLines = append(bodyLines, "")
	}

	lines := make([]string, 0, m.sideChatRect.h)
	lines = append(lines, "", header, subtitle)
	lines = append(lines, bodyLines...)
	lines = append(lines, divider)
	lines = append(lines, promptLines...)
	lines = append(lines, footer)

	indent := strings.Repeat(" ", sidebarInset)
	for i, line := range lines {
		if ansi.StringWidth(line) > width {
			lines[i] = ui.Truncate(line, width)
		}
	}
	return indent + strings.Join(lines, "\n"+indent)
}
