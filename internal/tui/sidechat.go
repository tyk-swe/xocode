package tui

import (
	"cmp"
	"context"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/app/choices"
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
	timeline        transcript.Model
	composer        composer.Model
	hasSent         bool
}

type sideChatOpenedMsg struct {
	contextThreadID domain.ThreadID
	projection      domain.ThreadProjection
	prompt          string
	err             error
}

type sideChatClosedMsg struct {
	threadID domain.ThreadID
	err      error
}

type sideChatSentMsg struct {
	threadID domain.ThreadID
	err      error
}

func (m Model) sideChatVisible() bool {
	return m.sideChat != nil && m.diff == nil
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

func (m Model) openSideChat(prompt string) (Model, tea.Cmd) {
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
	if m.sideChat != nil && m.sideChat.contextThreadID == m.activeThreadID {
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
	openCmd := m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		proj, err := b.ForkThread(ctx, ForkThreadInput{
			SourceThreadID: sourceID,
			SourcePoint:    domain.ThreadForkSourcePoint{Type: "latest_stable"},
			SideChat:       true,
		})
		return sideChatOpenedMsg{
			contextThreadID: sourceID,
			projection:      proj,
			prompt:          trimmed,
			err:             err,
		}
	})
	return m, tea.Batch(closeCmd, openCmd)
}

func (m Model) handleSideChatOpened(msg sideChatOpenedMsg) (Model, tea.Cmd) {
	if msg.err != nil {
		return m, m.setToast(toastError, formatErrorWithContext("Side chat failed", msg.err))
	}
	if msg.contextThreadID != m.activeThreadID {
		threadID := msg.projection.Thread.ID
		return m, m.deleteSideChatIfUnusedCmd(threadID)
	}
	contextTitle := string(msg.contextThreadID)
	if m.activeProj != nil && m.activeProj.Thread.ID == msg.contextThreadID {
		contextTitle = cmp.Or(m.activeProj.Thread.Title, contextTitle)
	} else if shell, ok := m.findThread(msg.contextThreadID); ok {
		contextTitle = cmp.Or(shell.Title, contextTitle)
	}
	proj := msg.projection
	comp := composer.New(m.palette).SetPlaceholder("Ask a side question…")
	tl := transcript.New(m.palette)
	m.sideChat = &sideChatPane{
		threadID:        proj.Thread.ID,
		contextThreadID: msg.contextThreadID,
		contextTitle:    contextTitle,
		proj:            &proj,
		timeline:        tl,
		composer:        comp,
		hasSent:         len(proj.Runs) > 0,
	}
	m.recalculateLayout()
	m.sideChat.timeline = m.sideChat.timeline.Sync(m.transcriptSourceFor(proj, transcript.SyncHintFull))
	if msg.prompt != "" {
		return m.sendSideChatPrompt(msg.prompt)
	}
	return m, nil
}

func (m Model) sendSideChatPrompt(text string) (Model, tea.Cmd) {
	if m.sideChat == nil {
		return m, nil
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return m, nil
	}
	sc := *m.sideChat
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
		return sideChatSentMsg{threadID: threadID, err: err}
	})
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
	m.recalculateLayout()
	unused := !sc.hasSent && (sc.proj == nil || len(sc.proj.Runs) == 0)
	if !unused {
		return m, nil
	}
	return m, m.deleteSideChatIfUnusedCmd(sc.threadID)
}

func (m Model) handleSideChatKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m.sideChat == nil {
		return m, nil
	}
	key := msg.String()
	switch key {
	case "esc":
		return m.closeSideChat()
	case "enter":
		if strings.TrimSpace(m.sideChat.composer.Value()) != "" {
			return m.sendSideChatPrompt(m.sideChat.composer.Value())
		}
		return m, nil
	case "pgup", "pgdown", "alt+up", "alt+down":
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

func (m Model) handleSideChatPaste(msg tea.PasteMsg) (tea.Model, tea.Cmd) {
	if m.sideChat == nil {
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
		sc.proj = &proj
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
		sc.proj = &proj
		sc.timeline = sc.timeline.Sync(m.transcriptSourceFor(proj, transcript.SyncHintFull))
		m.sideChat = &sc
		return m, nil
	case len(ev.DomainEvents) > 0 && sc.proj != nil:
		proj := *sc.proj
		hint, err := applyDomainEvents(&proj, ev.DomainEvents)
		if err == nil {
			sc.proj = &proj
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
	sc.proj = &proj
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

	header := alignLeftRight(heading.Render("Side chat"), muted.Render("esc close"), width)
	subtitle := ui.Truncate(muted.Render("from "+oneLine(sc.contextTitle)), width)

	inputH := sc.composer.InputHeight()
	timelineH := max(m.sideChatRect.h-sideChatChromeLines-inputH, 1)
	var bodyLines []string
	if sc.proj != nil && (len(sc.proj.Messages) > 0 || len(sc.proj.Runs) > 0) {
		bodyLines = strings.Split(sc.timeline.View(m.scanFrame/2), "\n")
	} else {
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
	hintText := "enter send · esc close"
	if !sc.hasSent && (sc.proj == nil || len(sc.proj.Runs) == 0) {
		hintText = "enter send · esc discard"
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
