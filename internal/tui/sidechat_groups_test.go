package tui

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
	"github.com/tyk-swe/xocode/internal/tui/transcript"
)

func TestThreadSwitcherCollapsibleGroupsAndTriageOrder(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	pinnedAt := now.Add(-1 * time.Minute)
	group := &domain.ThreadGroup{ID: "grp-auth", Title: "Fix auth"}

	fb := newFakeBackend()
	fb.projects = []domain.Project{{ID: "prj_1", Title: "app", WorkspaceRoot: "/repo"}}
	fb.threads = map[domain.ThreadID]*domain.ThreadProjection{
		"thr_pinned": {
			Thread: domain.AppThread{
				ID: "thr_pinned", ProjectID: "prj_1", Title: "Pinned release",
				ProviderInstanceID: "claude", RuntimeMode: domain.RuntimeModeApprovalRequired,
				InteractionMode: domain.InteractionModeDefault,
				Lineage:         domain.ThreadLineage{RootThreadID: "thr_pinned"},
				PinnedAt:        &pinnedAt, CreatedAt: now.Add(-10 * time.Minute), UpdatedAt: now.Add(-10 * time.Minute),
			},
			UpdatedAt: now.Add(-10 * time.Minute),
		},
		"thr_parent": {
			Thread: domain.AppThread{
				ID: "thr_parent", ProjectID: "prj_1", Title: "Fix auth",
				ProviderInstanceID: "claude", RuntimeMode: domain.RuntimeModeApprovalRequired,
				InteractionMode: domain.InteractionModeDefault,
				Lineage:         domain.ThreadLineage{RootThreadID: "thr_parent"},
				Group:           group,
				CreatedAt:       now.Add(-5 * time.Minute), UpdatedAt: now.Add(-2 * time.Minute),
			},
			UpdatedAt: now.Add(-2 * time.Minute),
		},
		"thr_fork": {
			Thread: domain.AppThread{
				ID: "thr_fork", ProjectID: "prj_1", Title: "Fix auth (fork)",
				ProviderInstanceID: "claude", RuntimeMode: domain.RuntimeModeApprovalRequired,
				InteractionMode: domain.InteractionModeDefault,
				Lineage:         domain.ThreadLineage{RootThreadID: "thr_parent"},
				Group:           group,
				CreatedAt:       now.Add(-4 * time.Minute), UpdatedAt: now.Add(-3 * time.Minute),
			},
			UpdatedAt: now.Add(-3 * time.Minute),
		},
		"thr_other": {
			Thread: domain.AppThread{
				ID: "thr_other", ProjectID: "prj_1", Title: "Docs cleanup",
				ProviderInstanceID: "claude", RuntimeMode: domain.RuntimeModeApprovalRequired,
				InteractionMode: domain.InteractionModeDefault,
				Lineage:         domain.ThreadLineage{RootThreadID: "thr_other"},
				CreatedAt:       now.Add(-8 * time.Minute), UpdatedAt: now.Add(-6 * time.Minute),
			},
			UpdatedAt: now.Add(-6 * time.Minute),
		},
	}

	m := NewModel(fb)
	m.now = func() time.Time { return now }
	m.handleResize(60, 20)
	snap, err := fb.LoadSnapshot(t.Context())
	if err != nil {
		t.Fatalf("LoadSnapshot: %v", err)
	}
	m, _ = m.applySnapshot(snapshotLoadedMsg{snapshot: snap})
	m, _ = m.openThreads()

	items := m.threadItems()
	var keys []string
	for _, it := range items {
		keys = append(keys, it.Key)
	}
	wantKeys := []string{"thr_pinned", threadGroupKeyPrefix + "grp-auth", "thr_parent", "thr_fork", "thr_other"}
	if !slices.Equal(keys, wantKeys) {
		t.Fatalf("initial thread items = %v, want %v", keys, wantKeys)
	}
	if items[1].Hint != "▾" {
		t.Fatalf("expanded group hint = %q, want ▾", items[1].Hint)
	}
	if items[2].SearchOnly || items[3].SearchOnly {
		t.Fatal("expanded group members should be visible in browse mode")
	}

	// Move cursor to the group header and press enter to collapse.
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m = next.(Model)
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)

	if len(m.dialogs) == 0 {
		t.Fatal("toggling a thread group should keep the switcher dialog open")
	}
	if !m.isThreadGroupCollapsed("grp-auth") {
		t.Fatal("expected grp-auth to be collapsed after enter")
	}
	collapsedItems := m.threadItems()
	if collapsedItems[1].Hint != "▸" {
		t.Fatalf("collapsed group hint = %q, want ▸", collapsedItems[1].Hint)
	}
	if !collapsedItems[2].SearchOnly || !collapsedItems[3].SearchOnly {
		t.Fatal("collapsed group members should be SearchOnly in browse mode")
	}

	// Search should still surface collapsed group members.
	top := m.dialogs[len(m.dialogs)-1].(listDialog)
	top.Select = top.WithQuery("fork")
	m.dialogs[len(m.dialogs)-1] = top
	rendered := ansi.Strip(m.render())
	if !strings.Contains(rendered, "Fix auth (fork)") {
		t.Fatalf("expected search to find collapsed member thread:\n%s", rendered)
	}

	// Clear search and press enter again to expand.
	top = m.dialogs[len(m.dialogs)-1].(listDialog)
	top.Select = top.WithQuery("")
	m.dialogs[len(m.dialogs)-1] = top
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m = next.(Model)
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	if m.isThreadGroupCollapsed("grp-auth") {
		t.Fatal("expected grp-auth to expand after second enter")
	}

	// Close switcher and verify cycleThread walks top-level triage order cleanly.
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = next.(Model)
	m.activeThreadID = "thr_pinned"
	m, _ = m.cycleThread(1)
	if m.activeThreadID != "thr_parent" {
		t.Fatalf("cycleThread(1) from pinned = %s, want thr_parent", m.activeThreadID)
	}
	m, _ = m.cycleThread(1)
	if m.activeThreadID != "thr_fork" {
		t.Fatalf("cycleThread(1) from parent = %s, want thr_fork", m.activeThreadID)
	}
	m, _ = m.cycleThread(1)
	if m.activeThreadID != "thr_other" {
		t.Fatalf("cycleThread(1) from fork = %s, want thr_other", m.activeThreadID)
	}
}

func TestSideChatOverlayDraftDiscardSendAndGuardrails(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	fb := newFakeBackend()
	fb.projects = []domain.Project{{ID: "prj_1", Title: "app", WorkspaceRoot: "/repo"}}
	subRel := domain.ThreadRelationshipSubagent
	parentID := domain.ThreadID("thr_primary")
	fb.threads = map[domain.ThreadID]*domain.ThreadProjection{
		"thr_primary": {
			Thread: domain.AppThread{
				ID: "thr_primary", ProjectID: "prj_1", Title: "Primary work",
				ProviderInstanceID: "claude", RuntimeMode: domain.RuntimeModeApprovalRequired,
				InteractionMode: domain.InteractionModeDefault,
				Lineage:         domain.ThreadLineage{RootThreadID: "thr_primary"},
				CreatedAt:       now, UpdatedAt: now,
			},
			UpdatedAt: now,
		},
		"thr_subagent": {
			Thread: domain.AppThread{
				ID: "thr_subagent", ProjectID: "prj_1", Title: "Delegated helper",
				ProviderInstanceID: "claude", RuntimeMode: domain.RuntimeModeApprovalRequired,
				InteractionMode: domain.InteractionModeDefault,
				Lineage: domain.ThreadLineage{
					ParentThreadID:       &parentID,
					RelationshipToParent: &subRel,
					RootThreadID:         "thr_primary",
				},
				CreatedAt: now, UpdatedAt: now,
			},
			UpdatedAt: now,
		},
	}

	m := NewModel(fb)
	m.now = func() time.Time { return now }
	m.handleResize(60, 20)
	snap, err := fb.LoadSnapshot(t.Context())
	if err != nil {
		t.Fatalf("LoadSnapshot: %v", err)
	}
	m, _ = m.applySnapshot(snapshotLoadedMsg{snapshot: snap})
	m.activeThreadID = "thr_primary"
	m.activeProj = fb.threads["thr_primary"]

	// 1. Open side chat, type an unsent draft, verify rendering fits narrow terminal, then discard with esc.
	var cmd tea.Cmd
	m, cmd = m.run(keymap.ThreadSideChat, SlashCommand{})
	if cmd == nil {
		t.Fatal("expected command to open side chat")
	}
	m = drainCmds(t, m, cmd)

	if !m.sideChatVisible() {
		t.Fatal("expected side chat overlay to be visible")
	}
	sideChatID := m.sideChat.threadID
	if slices.ContainsFunc(m.threads, func(s domain.ThreadShell) bool { return s.ID == sideChatID }) {
		t.Fatalf("side chat %s must not appear in m.threads", sideChatID)
	}

	for _, r := range "draft question" {
		next, _ := m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
		m = next.(Model)
	}
	if got := m.sideChat.composer.Value(); got != "draft question" {
		t.Fatalf("side chat draft = %q, want %q", got, "draft question")
	}
	for i, line := range strings.Split(m.sideChatView(), "\n") {
		if w := ansi.StringWidth(line); w > m.sideChatRect.w {
			t.Errorf("sideChatView line %d exceeds sideChatRect.w=%d (got %d): %q", i, m.sideChatRect.w, w, ansi.Strip(line))
		}
	}

	next, closeCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = next.(Model)
	m = drainCmds(t, m, closeCmd)
	if m.sideChatVisible() {
		t.Fatal("expected esc to close side chat overlay")
	}
	if len(fb.deleteCommands) != 1 || fb.deleteCommands[0].ThreadID != sideChatID || !fb.deleteCommands[0].OnlyIfUnused {
		t.Fatalf("expected OnlyIfUnused delete for unused side chat %s, got %+v", sideChatID, fb.deleteCommands)
	}

	// 2. Open side chat with an immediate prompt, then close; verify it is preserved (not deleted).
	m, cmd = m.run(keymap.ThreadSideChat, SlashCommand{Raw: "What does BuildThreadShell return?"})
	m = drainCmds(t, m, cmd)
	if !m.sideChatVisible() {
		t.Fatal("expected side chat overlay to open for immediate prompt")
	}
	usedID := m.sideChat.threadID
	if len(fb.sentMessages) != 1 || fb.sentMessages[0].ThreadID != usedID || fb.sentMessages[0].Text != "What does BuildThreadShell return?" {
		t.Fatalf("unexpected sent messages: %+v", fb.sentMessages)
	}
	next, closeCmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = next.(Model)
	m = drainCmds(t, m, closeCmd)
	if len(fb.deleteCommands) != 1 {
		t.Fatalf("closing a used side chat must not delete it, deleteCommands=%+v", fb.deleteCommands)
	}

	// 3. Block side chat on subagent thread with a clear error toast.
	m.activeThreadID = "thr_subagent"
	m.activeProj = fb.threads["thr_subagent"]
	forksBefore := len(fb.forkInputs)
	m, _ = m.run(keymap.ThreadSideChat, SlashCommand{})
	if m.sideChatVisible() {
		t.Fatal("subagent side chat must be blocked")
	}
	if len(fb.forkInputs) != forksBefore {
		t.Fatal("subagent side chat must not invoke ForkThread")
	}
	if m.toastLevel != toastError || !strings.Contains(strings.ToLower(m.toastText), "subagent") {
		t.Fatalf("expected subagent error toast, got level=%v text=%q", m.toastLevel, m.toastText)
	}

	// 4. Block nested side chat on a side-chat thread with a clear error toast.
	sideProj := fb.threads[usedID]
	m.activeThreadID = usedID
	m.activeProj = sideProj
	m, _ = m.run(keymap.ThreadSideChat, SlashCommand{})
	if m.sideChatVisible() {
		t.Fatal("nested side chat must be blocked")
	}
	if len(fb.forkInputs) != forksBefore {
		t.Fatal("nested side chat must not invoke ForkThread")
	}
	if m.toastLevel != toastError || !strings.Contains(strings.ToLower(m.toastText), "side chat") {
		t.Fatalf("expected nested side chat error toast, got level=%v text=%q", m.toastLevel, m.toastText)
	}
}

func newSideChatTestModel(t *testing.T, tuiCfg config.TUIConfig) (Model, *fakeBackend) {
	t.Helper()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	fb := newFakeBackend()
	fb.tuiConfig = tuiCfg
	fb.projects = []domain.Project{{ID: "prj_1", Title: "app", WorkspaceRoot: "/repo"}}
	fb.threads = map[domain.ThreadID]*domain.ThreadProjection{
		"thr_primary": {
			Thread: domain.AppThread{
				ID: "thr_primary", ProjectID: "prj_1", Title: "Primary work",
				ProviderInstanceID: "claude", RuntimeMode: domain.RuntimeModeApprovalRequired,
				InteractionMode: domain.InteractionModeDefault,
				Lineage:         domain.ThreadLineage{RootThreadID: "thr_primary"},
				CreatedAt:       now, UpdatedAt: now,
			},
			UpdatedAt: now,
		},
		"thr_secondary": {
			Thread: domain.AppThread{
				ID: "thr_secondary", ProjectID: "prj_1", Title: "Secondary work",
				ProviderInstanceID: "claude", RuntimeMode: domain.RuntimeModeApprovalRequired,
				InteractionMode: domain.InteractionModeDefault,
				Lineage:         domain.ThreadLineage{RootThreadID: "thr_secondary"},
				CreatedAt:       now, UpdatedAt: now,
			},
			UpdatedAt: now,
		},
	}
	m := NewModel(fb)
	m.now = func() time.Time { return now }
	m.after = func(time.Duration, tea.Msg) tea.Cmd { return nil }
	m.handleResize(100, 28)
	snap, err := fb.LoadSnapshot(t.Context())
	if err != nil {
		t.Fatalf("LoadSnapshot: %v", err)
	}
	m, _ = m.applySnapshot(snapshotLoadedMsg{snapshot: snap})
	m.activeThreadID = "thr_primary"
	m.activeProj = fb.threads["thr_primary"]
	m.recalculateLayout()
	return m, fb
}

func TestSideChatResumeFallbackAndFreshFork(t *testing.T) {
	t.Parallel()
	m, fb := newSideChatTestModel(t, config.TUIConfig{})

	m, cmd := m.run(keymap.ThreadSideChat, SlashCommand{})
	m = drainCmds(t, m, cmd)
	unusedID := m.sideChat.threadID
	next, closeCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = drainCmds(t, next.(Model), closeCmd)
	if len(fb.deleteCommands) != 1 || fb.deleteCommands[0].ThreadID != unusedID || !fb.deleteCommands[0].OnlyIfUnused {
		t.Fatalf("expected unused side chat %s to be deleted, got %+v", unusedID, fb.deleteCommands)
	}
	if got := m.cachedSideChatID("thr_primary"); got != "" {
		t.Fatalf("unused side chat must not be cached, got %s", got)
	}

	forksBeforeUsed := len(fb.forkInputs)
	m, cmd = m.run(keymap.ThreadSideChat, SlashCommand{Raw: "Explain this invariant"})
	m = drainCmds(t, m, cmd)
	usedID := m.sideChat.threadID
	if len(fb.forkInputs) != forksBeforeUsed+1 {
		t.Fatalf("expected a new fork after unused discard, forks=%d", len(fb.forkInputs))
	}
	fb.threads[usedID].Messages = []domain.ConversationMessage{
		{ID: "msg_1", Role: domain.MessageRoleUser, Text: "Explain this invariant"},
		{ID: "msg_2", Role: domain.MessageRoleAssistant, Text: "It enforces atomic writes."},
	}
	fb.threads[usedID].TurnItems = append(fb.threads[usedID].TurnItems, domain.TurnItem{
		ID:       "itm_a_1",
		Type:     domain.TurnItemAssistantMessage,
		ThreadID: usedID,
		Ordinal:  len(fb.threads[usedID].TurnItems) + 1,
		Status:   domain.TurnItemStatusCompleted,
		Text:     "It enforces atomic writes.",
	})
	fb.threads[usedID].Runs = []domain.Run{
		{ID: "run_1", ThreadID: usedID, Ordinal: 1, Status: domain.RunStatusCompleted},
	}

	next, closeCmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = drainCmds(t, next.(Model), closeCmd)
	if m.sideChatVisible() {
		t.Fatal("expected side chat to close on esc")
	}
	if len(fb.deleteCommands) != 1 {
		t.Fatalf("closing a used side chat must not delete it, got %+v", fb.deleteCommands)
	}

	forksBeforeReopen := len(fb.forkInputs)
	getCallsBeforeReopen := fb.getThreadCalls
	m, cmd = m.run(keymap.ThreadSideChat, SlashCommand{})
	m = drainCmds(t, m, cmd)
	if !m.sideChatVisible() {
		t.Fatal("expected reopened side chat to be visible")
	}
	if m.sideChat.threadID != usedID {
		t.Fatalf("reopened side chat ID = %s, want %s", m.sideChat.threadID, usedID)
	}
	if len(fb.forkInputs) != forksBeforeReopen {
		t.Fatalf("reopening cached side chat must not call ForkThread, forks=%d want %d", len(fb.forkInputs), forksBeforeReopen)
	}
	if fb.getThreadCalls != getCallsBeforeReopen+1 {
		t.Fatalf("reopening cached side chat must call GetThread, calls=%d want %d", fb.getThreadCalls, getCallsBeforeReopen+1)
	}
	if view := ansi.Strip(m.sideChatView()); !strings.Contains(view, "It enforces atomic writes.") {
		t.Fatalf("expected reopened side chat view to show prior assistant message:\n%s", view)
	}

	forksBeforeCtrlN := len(fb.forkInputs)
	next, freshCmd := m.Update(tea.KeyPressMsg{Code: 'n', Mod: tea.ModCtrl})
	m = drainCmds(t, next.(Model), freshCmd)
	freshCtrlNID := m.sideChat.threadID
	if len(fb.forkInputs) != forksBeforeCtrlN+1 || freshCtrlNID == usedID {
		t.Fatalf("ctrl+n should fork a fresh side chat, got id=%s forks=%d", freshCtrlNID, len(fb.forkInputs))
	}
	next, closeCmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = drainCmds(t, next.(Model), closeCmd)
	if got := m.cachedSideChatID("thr_primary"); got != usedID {
		t.Fatalf("closing unused fresh fork should preserve previous cached side chat %s, got %s", usedID, got)
	}

	forksBeforeSlashNew := len(fb.forkInputs)
	m, cmd = m.run(keymap.ThreadSideChat, SlashCommand{Raw: "new Fresh topic question"})
	m = drainCmds(t, m, cmd)
	slashNewID := m.sideChat.threadID
	if len(fb.forkInputs) != forksBeforeSlashNew+1 || slashNewID == usedID {
		t.Fatalf("/side new should fork a fresh side chat, got id=%s forks=%d", slashNewID, len(fb.forkInputs))
	}
	lastSent := fb.sentMessages[len(fb.sentMessages)-1]
	if lastSent.ThreadID != slashNewID || lastSent.Text != "Fresh topic question" {
		t.Fatalf("expected /side new prompt to send to new fork, got %+v", lastSent)
	}
	next, closeCmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = drainCmds(t, next.(Model), closeCmd)

	deletedAt := time.Now()
	fb.threads[slashNewID].Thread.DeletedAt = &deletedAt
	forksBeforeFallback := len(fb.forkInputs)
	m, cmd = m.run(keymap.ThreadSideChat, SlashCommand{})
	m = drainCmds(t, m, cmd)
	if len(fb.forkInputs) != forksBeforeFallback+1 {
		t.Fatalf("deleted cached side chat should fall back to ForkThread, forks=%d want %d", len(fb.forkInputs), forksBeforeFallback+1)
	}
	if m.sideChat.threadID == slashNewID {
		t.Fatalf("fallback fork should create a new thread ID, still got %s", slashNewID)
	}
}

func TestSideChatFailedSendRestoresPromptAndRollsBackUnused(t *testing.T) {
	t.Parallel()
	m, fb := newSideChatTestModel(t, config.TUIConfig{})

	m, cmd := m.run(keymap.ThreadSideChat, SlashCommand{})
	m = drainCmds(t, m, cmd)
	sideChatID := m.sideChat.threadID

	for _, r := range "important question" {
		next, _ := m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
		m = next.(Model)
	}
	fb.failSend = errors.New("provider unavailable")
	next, sendCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = drainCmds(t, next.(Model), sendCmd)

	if m.toastLevel != toastError || !strings.Contains(m.toastText, "Side chat send failed") {
		t.Fatalf("expected error toast on failed side chat send, got level=%v text=%q", m.toastLevel, m.toastText)
	}
	if got := m.sideChat.composer.Value(); got != "important question" {
		t.Fatalf("failed send must restore prompt, got %q", got)
	}
	if m.sideChat.hasSent {
		t.Fatal("failed send with zero runs must roll back hasSent to false")
	}

	next, sendCmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	for _, r := range "new draft" {
		next, _ = m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
		m = next.(Model)
	}
	m = drainCmds(t, m, sendCmd)
	if got := m.sideChat.composer.Value(); got != "new draft" {
		t.Fatalf("failed send must preserve newly typed text, got %q", got)
	}

	next, closeCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = drainCmds(t, next.(Model), closeCmd)
	if len(fb.deleteCommands) != 1 || fb.deleteCommands[0].ThreadID != sideChatID {
		t.Fatalf("closing side chat after failed first send should delete unused thread %s, got %+v", sideChatID, fb.deleteCommands)
	}
	if got := m.cachedSideChatID("thr_primary"); got != "" {
		t.Fatalf("failed unused side chat must not remain cached, got %s", got)
	}
}

func TestSideChatMouseIsolationAndScrolling(t *testing.T) {
	t.Parallel()
	m, fb := newSideChatTestModel(t, config.TUIConfig{})
	var mainMsgs []domain.ConversationMessage
	for i := range 30 {
		mainMsgs = append(mainMsgs, domain.ConversationMessage{
			ID:   domain.MessageID(fmt.Sprintf("main_%d", i)),
			Role: domain.MessageRoleAssistant,
			Text: fmt.Sprintf("Main thread line %d", i),
		})
	}
	fb.threads["thr_primary"].Messages = mainMsgs
	m.activeProj = fb.threads["thr_primary"]
	m.timeline = m.timeline.Sync(m.transcriptSourceFor(*m.activeProj, transcript.SyncHintFull))
	m.sidebar = sidebarShown
	m.recalculateLayout()

	m, cmd := m.run(keymap.ThreadSideChat, SlashCommand{})
	m = drainCmds(t, m, cmd)
	sideID := m.sideChat.threadID
	var sideMsgs []domain.ConversationMessage
	for i := range 30 {
		sideMsgs = append(sideMsgs, domain.ConversationMessage{
			ID:   domain.MessageID(fmt.Sprintf("side_%d", i)),
			Role: domain.MessageRoleAssistant,
			Text: fmt.Sprintf("Side chat line %d", i),
		})
	}
	fb.threads[sideID].Messages = sideMsgs
	m, _ = m.applySideChatEvent(Event{Type: EventThreadUpdated, ThreadID: sideID, Projection: fb.threads[sideID]})

	mainViewBefore := m.timeline.View(0)
	sidebarScrollBefore := m.sidebarScroll
	sideViewBefore := m.sideChat.timeline.View(0)

	insideX := m.sideChatRect.x + m.sideChatRect.w/2
	insideY := m.sideChatRect.y + 4
	next, _ := m.Update(tea.MouseWheelMsg{X: insideX, Y: insideY, Button: tea.MouseWheelUp})
	m = next.(Model)
	if m.sideChat.timeline.View(0) == sideViewBefore {
		t.Fatal("expected wheel inside sideChatRect to scroll side chat timeline")
	}
	if m.timeline.View(0) != mainViewBefore {
		t.Fatal("wheel inside sideChatRect must not scroll main timeline")
	}

	outsideX := max(m.sideChatRect.x-5, 1)
	outsideY := m.timelineRect.y + 2
	next, _ = m.Update(tea.MouseWheelMsg{X: outsideX, Y: outsideY, Button: tea.MouseWheelUp})
	m = next.(Model)
	if m.timeline.View(0) != mainViewBefore || m.sidebarScroll != sidebarScrollBefore {
		t.Fatal("wheel outside sideChatRect must not scroll background main timeline or sidebar")
	}

	next, _ = m.Update(tea.MouseClickMsg{X: m.statusRect.x + 2, Y: m.statusRect.y, Button: tea.MouseLeft})
	m = next.(Model)
	if len(m.dialogs) != 0 {
		t.Fatalf("left-clicking outside side chat over status bar must not open background dialogs, got %d", len(m.dialogs))
	}
	if m.sideChatVisible() {
		t.Fatal("left-clicking outside idle side chat should dismiss overlay")
	}
}

func TestSideChatSendShortcutCtrlEnter(t *testing.T) {
	t.Parallel()
	m, fb := newSideChatTestModel(t, config.TUIConfig{SendShortcut: config.SendShortcutCtrlEnter})

	m, cmd := m.run(keymap.ThreadSideChat, SlashCommand{})
	m = drainCmds(t, m, cmd)

	for _, r := range "line one" {
		next, _ := m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
		m = next.(Model)
	}
	next, sendCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = drainCmds(t, next.(Model), sendCmd)
	if len(fb.sentMessages) != 0 {
		t.Fatalf("plain enter must not send when send_shortcut is ctrl+enter, got %+v", fb.sentMessages)
	}
	for _, r := range "line two" {
		next, _ = m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
		m = next.(Model)
	}
	if got := m.sideChat.composer.Value(); got != "line one\nline two" {
		t.Fatalf("side chat composer = %q, want multiline draft", got)
	}
	if view := ansi.Strip(m.sideChatView()); !strings.Contains(view, "ctrl+enter send") {
		t.Fatalf("expected footer hint to show ctrl+enter send:\n%s", view)
	}

	next, sendCmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModCtrl})
	m = drainCmds(t, next.(Model), sendCmd)
	if len(fb.sentMessages) != 1 || fb.sentMessages[0].Text != "line one\nline two" {
		t.Fatalf("expected ctrl+enter to send multiline side chat prompt, got %+v", fb.sentMessages)
	}
}

func TestSideChatActiveRunInterruptOnCtrlCAndDoubleEsc(t *testing.T) {
	t.Parallel()
	m, fb := newSideChatTestModel(t, config.TUIConfig{})

	m, cmd := m.run(keymap.ThreadSideChat, SlashCommand{})
	m = drainCmds(t, m, cmd)
	sideID := m.sideChat.threadID
	fb.threads[sideID].Runs = []domain.Run{
		{ID: "run_side_1", ThreadID: sideID, Ordinal: 1, Status: domain.RunStatusRunning},
	}
	m, _ = m.applySideChatEvent(Event{Type: EventThreadUpdated, ThreadID: sideID, Projection: fb.threads[sideID]})

	next, ctrlCCmd := m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	m = drainCmds(t, next.(Model), ctrlCCmd)
	if !m.sideChatVisible() {
		t.Fatal("ctrl+c during active side chat run must interrupt instead of closing immediately")
	}
	if len(fb.interruptedRuns) != 1 || fb.interruptedRuns[0] != "run_side_1" {
		t.Fatalf("expected interrupt command for run_side_1, got %+v", fb.interruptedRuns)
	}

	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = next.(Model)
	if !m.sideChatVisible() {
		t.Fatal("single esc during active side chat run must not close overlay")
	}
	if m.chord != chordInterrupt || !strings.Contains(m.toastText, "press esc again") {
		t.Fatalf("single esc during active side chat run must arm chordInterrupt, chord=%v toast=%q", m.chord, m.toastText)
	}
	if len(fb.interruptedRuns) != 1 {
		t.Fatalf("single esc must not interrupt yet, interruptedRuns=%+v", fb.interruptedRuns)
	}

	next, escCmd2 := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = drainCmds(t, next.(Model), escCmd2)
	if !m.sideChatVisible() {
		t.Fatal("double esc should interrupt active side chat run without closing immediately")
	}
	if len(fb.interruptedRuns) != 2 || fb.interruptedRuns[1] != "run_side_1" {
		t.Fatalf("expected second esc to interrupt run_side_1, got %+v", fb.interruptedRuns)
	}
}

func TestSideChatDiffViewGuardAndLoadingState(t *testing.T) {
	t.Parallel()
	m, fb := newSideChatTestModel(t, config.TUIConfig{})

	m.diff = &diffScreen{}
	if m.enabled(keymap.ThreadSideChat) {
		t.Fatal("ThreadSideChat should be disabled while diff view is open")
	}
	forksBefore := len(fb.forkInputs)
	m, cmd := m.run(keymap.ThreadSideChat, SlashCommand{})
	m = drainCmds(t, m, cmd)
	if m.sideChat != nil {
		t.Fatal("opening side chat while diff view is active must not create a hidden side chat")
	}
	if len(fb.forkInputs) != forksBefore {
		t.Fatalf("opening side chat in diff view must not call ForkThread, forks=%d", len(fb.forkInputs))
	}
	if m.toastLevel != toastError {
		t.Fatalf("expected error toast when opening side chat in diff view, got level=%v text=%q", m.toastLevel, m.toastText)
	}

	m.diff = nil
	m, openCmd := m.run(keymap.ThreadSideChat, SlashCommand{})
	if openCmd == nil {
		t.Fatal("expected async open command for side chat")
	}
	if !m.sideChatVisible() || !m.sideChat.loading {
		t.Fatal("expected side chat overlay to show loading state before ForkThread completes")
	}
	if view := ansi.Strip(m.sideChatView()); !strings.Contains(view, "Opening side chat") {
		t.Fatalf("expected loading state text in sideChatView:\n%s", view)
	}

	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = next.(Model)
	if m.sideChatVisible() {
		t.Fatal("expected esc to cancel loading side chat")
	}
	m = drainCmds(t, m, openCmd)
	if m.sideChatVisible() {
		t.Fatal("late sideChatOpenedMsg after cancelling loading must not reopen overlay")
	}
	if len(fb.deleteCommands) != 1 || !fb.deleteCommands[0].OnlyIfUnused {
		t.Fatalf("late forked thread after cancelled loading should be deleted if unused, got %+v", fb.deleteCommands)
	}
}

func TestSideChatActiveRunIDParityAndProjectionUpdates(t *testing.T) {
	t.Parallel()
	m, fb := newSideChatTestModel(t, config.TUIConfig{})

	if got := m.sideChatActiveRunID(); got != "" || m.sideChatRunInProgress() {
		t.Fatalf("nil sideChat: activeRunID=%q runInProgress=%v, want empty/false", got, m.sideChatRunInProgress())
	}

	m, cmd := m.run(keymap.ThreadSideChat, SlashCommand{})
	if m.sideChat == nil || !m.sideChat.loading {
		t.Fatal("expected side chat to enter loading state")
	}
	m.sideChat.proj = &domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_loading"},
		Runs:   []domain.Run{{ID: "run_loading", ThreadID: "thr_loading", Ordinal: 1, Status: domain.RunStatusRunning}},
	}
	if got := m.sideChatActiveRunID(); got != "" || m.sideChatRunInProgress() {
		t.Fatalf("loading sideChat: activeRunID=%q runInProgress=%v, want empty/false", got, m.sideChatRunInProgress())
	}

	m = drainCmds(t, m, cmd)
	sideID := m.sideChat.threadID
	baseThread := fb.threads[sideID].Thread

	m.sideChat.proj = nil
	if got := m.sideChatActiveRunID(); got != "" {
		t.Fatalf("nil proj: activeRunID=%q, want empty", got)
	}

	cases := []struct {
		name string
		runs []domain.Run
	}{
		{
			name: "empty runs",
			runs: nil,
		},
		{
			name: "terminal and queued runs only",
			runs: []domain.Run{
				{ID: "run_1", ThreadID: sideID, Ordinal: 1, Status: domain.RunStatusCompleted},
				{ID: "run_2", ThreadID: sideID, Ordinal: 2, Status: domain.RunStatusFailed},
				{ID: "run_3", ThreadID: sideID, Ordinal: 3, Status: domain.RunStatusInterrupted},
				{ID: "run_4", ThreadID: sideID, Ordinal: 4, Status: domain.RunStatusQueued},
			},
		},
		{
			name: "single preparing run",
			runs: []domain.Run{
				{ID: "run_prep", ThreadID: sideID, Ordinal: 1, Status: domain.RunStatusPreparing},
			},
		},
		{
			name: "single starting run",
			runs: []domain.Run{
				{ID: "run_start", ThreadID: sideID, Ordinal: 1, Status: domain.RunStatusStarting},
			},
		},
		{
			name: "single running run",
			runs: []domain.Run{
				{ID: "run_1", ThreadID: sideID, Ordinal: 1, Status: domain.RunStatusCompleted},
				{ID: "run_2", ThreadID: sideID, Ordinal: 2, Status: domain.RunStatusRunning},
			},
		},
		{
			name: "single waiting run",
			runs: []domain.Run{
				{ID: "run_wait", ThreadID: sideID, Ordinal: 1, Status: domain.RunStatusWaiting},
			},
		},
		{
			name: "multiple active runs selects last active",
			runs: []domain.Run{
				{ID: "run_1", ThreadID: sideID, Ordinal: 1, Status: domain.RunStatusRunning},
				{ID: "run_2", ThreadID: sideID, Ordinal: 2, Status: domain.RunStatusWaiting},
				{ID: "run_3", ThreadID: sideID, Ordinal: 3, Status: domain.RunStatusCompleted},
				{ID: "run_4", ThreadID: sideID, Ordinal: 4, Status: domain.RunStatusQueued},
			},
		},
	}

	shellActiveRunID := func(proj domain.ThreadProjection) domain.RunID {
		sh := domain.BuildThreadShell(proj)
		if sh.ActiveRunID != nil {
			return *sh.ActiveRunID
		}
		return ""
	}

	for _, tc := range cases {
		proj := domain.ThreadProjection{
			Thread: baseThread,
			Runs:   slices.Clone(tc.runs),
		}
		want := shellActiveRunID(proj)

		m, _ = m.applySideChatEvent(Event{Type: EventThreadUpdated, ThreadID: sideID, Projection: &proj})
		if got := m.sideChatActiveRunID(); got != want {
			t.Fatalf("%s (cached via applySideChatEvent): sideChatActiveRunID()=%q, want %q", tc.name, got, want)
		}
		if got := m.sideChatRunInProgress(); got != (want != "") {
			t.Fatalf("%s (cached): sideChatRunInProgress()=%v, want %v", tc.name, got, want != "")
		}

		directProj := domain.ThreadProjection{
			Thread: baseThread,
			Runs:   slices.Clone(tc.runs),
		}
		m.sideChat.proj = &directProj
		if got := m.sideChatActiveRunID(); got != want {
			t.Fatalf("%s (direct proj fallback): sideChatActiveRunID()=%q, want %q", tc.name, got, want)
		}
	}

	activeProj := domain.ThreadProjection{
		Thread: baseThread,
		Runs:   []domain.Run{{ID: "run_meta", ThreadID: sideID, Ordinal: 1, Status: domain.RunStatusRunning}},
	}
	m, _ = m.applySideChatEvent(Event{Type: EventThreadUpdated, ThreadID: sideID, Projection: &activeProj})
	updatedMeta := baseThread
	updatedMeta.Title = "Updated side chat title"
	m, _ = m.applySideChatEvent(Event{Type: EventThreadUpdated, ThreadID: sideID, Metadata: &updatedMeta})
	if got := m.sideChatActiveRunID(); got != "run_meta" {
		t.Fatalf("after metadata update: activeRunID=%q, want run_meta", got)
	}

	viewActive := ansi.Strip(m.sideChatView())
	if !strings.Contains(viewActive, "ctrl+c stop") || !strings.Contains(viewActive, "esc×2 interrupt") {
		t.Fatalf("expected active run hints in sideChatView:\n%s", viewActive)
	}
	m.chord = chordInterrupt
	viewChord := ansi.Strip(m.sideChatView())
	if !strings.Contains(viewChord, "esc again to interrupt") {
		t.Fatalf("expected chordInterrupt footer hint in sideChatView:\n%s", viewChord)
	}
	m.chord = chordNone

	completedEv, err := domain.NewDomainEvent(domain.EventRunUpdated, sideID, domain.Run{
		ID:       "run_meta",
		ThreadID: sideID,
		Ordinal:  1,
		Status:   domain.RunStatusCompleted,
	}, m.now())
	if err != nil {
		t.Fatalf("NewDomainEvent: %v", err)
	}
	m, _ = m.applySideChatEvent(Event{Type: EventThreadUpdated, ThreadID: sideID, DomainEvents: []domain.DomainEvent{completedEv}})
	if got := m.sideChatActiveRunID(); got != "" || m.sideChatRunInProgress() {
		t.Fatalf("after completion domain event: activeRunID=%q runInProgress=%v, want empty/false", got, m.sideChatRunInProgress())
	}

	loadedProj := domain.ThreadProjection{
		Thread: baseThread,
		Runs: []domain.Run{
			{ID: "run_meta", ThreadID: sideID, Ordinal: 1, Status: domain.RunStatusCompleted},
			{ID: "run_loaded", ThreadID: sideID, Ordinal: 2, Status: domain.RunStatusWaiting},
		},
	}
	m, _ = m.handleSideChatLoaded(sideChatLoadedMsg{threadID: sideID, projection: loadedProj})
	if got := m.sideChatActiveRunID(); got != "run_loaded" {
		t.Fatalf("after handleSideChatLoaded: activeRunID=%q, want run_loaded", got)
	}

	m.sideChat.loading = true
	m.sideChat.openSeq = 42
	resumedProj := domain.ThreadProjection{
		Thread: baseThread,
		Runs:   []domain.Run{{ID: "run_resumed", ThreadID: sideID, Ordinal: 3, Status: domain.RunStatusRunning}},
	}
	m, _ = m.handleSideChatOpened(sideChatOpenedMsg{
		contextThreadID: m.activeThreadID,
		projection:      resumedProj,
		openSeq:         42,
		resumed:         true,
	})
	if got := m.sideChatActiveRunID(); got != "run_resumed" {
		t.Fatalf("after handleSideChatOpened: activeRunID=%q, want run_resumed", got)
	}
}

func newSideChatBenchModel(b *testing.B) Model {
	b.Helper()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	fb := newFakeBackend()
	fb.projects = []domain.Project{{ID: "prj_1", Title: "app", WorkspaceRoot: "/repo"}}
	fb.threads = map[domain.ThreadID]*domain.ThreadProjection{
		"thr_primary": {
			Thread: domain.AppThread{
				ID: "thr_primary", ProjectID: "prj_1", Title: "Primary work",
				ProviderInstanceID: "claude", RuntimeMode: domain.RuntimeModeApprovalRequired,
				InteractionMode: domain.InteractionModeDefault,
				Lineage:         domain.ThreadLineage{RootThreadID: "thr_primary"},
				CreatedAt:       now, UpdatedAt: now,
			},
			UpdatedAt: now,
		},
	}
	m := NewModel(fb)
	m.now = func() time.Time { return now }
	m.after = func(time.Duration, tea.Msg) tea.Cmd { return nil }
	m.handleResize(120, 36)
	snap, err := fb.LoadSnapshot(b.Context())
	if err != nil {
		b.Fatalf("LoadSnapshot: %v", err)
	}
	m, _ = m.applySnapshot(snapshotLoadedMsg{snapshot: snap})
	m.activeThreadID = "thr_primary"
	m.activeProj = fb.threads["thr_primary"]
	m.recalculateLayout()

	sideID := domain.ThreadID("thr_side_bench")
	runs := make([]domain.Run, 0, 40)
	msgs := make([]domain.ConversationMessage, 0, 80)
	items := make([]domain.TurnItem, 0, 80)
	for i := range 40 {
		status := domain.RunStatusCompleted
		if i == 39 {
			status = domain.RunStatusRunning
		}
		runID := domain.RunID(fmt.Sprintf("run_%d", i))
		runs = append(runs, domain.Run{ID: runID, ThreadID: sideID, Ordinal: i + 1, Status: status})
		msgs = append(msgs,
			domain.ConversationMessage{ID: domain.MessageID(fmt.Sprintf("u_%d", i)), RunID: &runID, Role: domain.MessageRoleUser, Text: fmt.Sprintf("Question %d", i)},
			domain.ConversationMessage{ID: domain.MessageID(fmt.Sprintf("a_%d", i)), RunID: &runID, Role: domain.MessageRoleAssistant, Text: fmt.Sprintf("Answer %d", i)},
		)
		items = append(items, domain.TurnItem{
			ID:       domain.TurnItemID(fmt.Sprintf("itm_%d", i)),
			Type:     domain.TurnItemAssistantMessage,
			ThreadID: sideID,
			RunID:    &runID,
			Ordinal:  i + 1,
			Status:   domain.TurnItemStatusCompleted,
			Text:     fmt.Sprintf("Answer %d", i),
		})
	}
	proj := domain.ThreadProjection{
		Thread: domain.AppThread{
			ID: sideID, ProjectID: "prj_1", Title: "Bench side chat",
			Tags:               []string{"perf", "sidechat"},
			AdditionalDirs:     []string{"/extra/a", "/extra/b"},
			ProviderInstanceID: "claude",
			RuntimeMode:        domain.RuntimeModeApprovalRequired,
			InteractionMode:    domain.InteractionModeDefault,
			Lineage:            domain.ThreadLineage{RootThreadID: "thr_primary", SideChat: true},
			CreatedAt:          now, UpdatedAt: now,
		},
		Runs:      runs,
		Messages:  msgs,
		TurnItems: items,
		UpdatedAt: now,
	}
	m.sideChat = &sideChatPane{
		contextThreadID: "thr_primary",
		loading:         true,
		openSeq:         1,
	}
	m, _ = m.handleSideChatOpened(sideChatOpenedMsg{
		contextThreadID: "thr_primary",
		projection:      proj,
		openSeq:         1,
		resumed:         true,
	})
	return m
}

func BenchmarkSideChatActiveRunID(b *testing.B) {
	m := newSideChatBenchModel(b)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if m.sideChatActiveRunID() == "" {
			b.Fatal("expected active run ID")
		}
	}
}

func BenchmarkSideChatView(b *testing.B) {
	m := newSideChatBenchModel(b)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if m.sideChatView() == "" {
			b.Fatal("expected non-empty sideChatView")
		}
	}
}

func drainCmds(t *testing.T, m Model, cmd tea.Cmd) Model {
	t.Helper()
	queue := []tea.Cmd{cmd}
	for steps := 0; len(queue) > 0 && steps < 32; steps++ {
		cur := queue[0]
		queue = queue[1:]
		if cur == nil {
			continue
		}
		msg := cur()
		if msg == nil {
			continue
		}
		if batch, ok := msg.(tea.BatchMsg); ok {
			queue = append(queue, batch...)
			continue
		}
		next, nextCmd := m.Update(msg)
		m = next.(Model)
		if nextCmd != nil {
			queue = append(queue, nextCmd)
		}
	}
	return m
}

var _ dialog.Item[intent]
