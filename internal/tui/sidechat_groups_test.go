package tui

import (
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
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
