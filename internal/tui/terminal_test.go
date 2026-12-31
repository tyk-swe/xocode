package tui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/domain"
)

func TestPersistentTerminalDetachSwitchThreadAndReattachSamePID(t *testing.T) {
	t.Parallel()

	fb := newFakeBackend()
	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	m, cmd := m.executeSlashCommand(SlashCommand{Name: "shell"})
	m = runCmd(t, m, cmd)
	if m.terminal == nil || m.terminal.session.PID <= 0 {
		t.Fatalf("expected /shell to attach to a live terminal, got %+v", m.terminal)
	}
	origID := m.terminal.session.ID
	origPID := m.terminal.session.PID

	m = drainMsg(t, m, backendEventMsg{
		ok: true,
		event: Event{
			Type:     EventTerminalUpdated,
			ThreadID: "thr_1",
			Terminal: &domain.TerminalEvent{
				ThreadID:   "thr_1",
				TerminalID: origID,
				Session:    m.terminal.session,
				Output:     "server listening on :3000\n",
			},
		},
	})
	fb.mu.Lock()
	fb.terminals["thr_1"][0].Lines = []string{"server listening on :3000"}
	fb.mu.Unlock()

	m = sendKey(t, m, tea.KeyPressMsg{Code: '\\', Mod: tea.ModCtrl})
	if m.terminal != nil {
		t.Fatalf("expected ctrl+\\ to detach terminal")
	}

	assertScreen(t, m, []string{"term 1 running"}, nil)

	m, cmd = m.selectThread("thr_2")
	m = runCmd(t, m, cmd)
	if m.activeThreadID != "thr_2" {
		t.Fatalf("activeThreadID = %q, want thr_2", m.activeThreadID)
	}

	m, cmd = m.selectThread("thr_1")
	m = runCmd(t, m, cmd)
	m, cmd = m.executeSlashCommand(SlashCommand{Name: "shell"})
	m = runCmd(t, m, cmd)

	if m.terminal == nil {
		t.Fatalf("expected reattach to open terminal screen")
	}
	if m.terminal.session.ID != origID || m.terminal.session.PID != origPID {
		t.Fatalf("reattached to (%s, pid=%d), want (%s, pid=%d)", m.terminal.session.ID, m.terminal.session.PID, origID, origPID)
	}
	if !strings.Contains(strings.Join(m.terminal.scrollback.Lines(), "\n"), "server listening on :3000") {
		t.Fatalf("expected preserved scrollback on reattach, got %v", m.terminal.scrollback.Lines())
	}
}

func TestTerminalLineRangeSelectAttachNormalizesANSIAndDeduplicates(t *testing.T) {
	t.Parallel()

	fb := newFakeBackend()
	now := time.Now().UTC()
	fb.terminals = map[domain.ThreadID][]domain.TerminalSnapshot{
		"thr_1": {
			{
				Session: domain.TerminalSession{
					ID:        "term_err",
					ThreadID:  "thr_1",
					Label:     "Terminal #1",
					Workdir:   "/repo/.worktrees/tui",
					Shell:     "/bin/sh",
					PID:       4242,
					Status:    domain.TerminalStatusRunning,
					LineCount: 4,
					CreatedAt: now,
					UpdatedAt: now,
				},
				Lines: []string{
					"starting build...",
					"\x1b[31mFAIL\x1b[0m pkg/api",
					"\x1b[1mpanic:\x1b[0m nil pointer dereference",
					"exit status 2",
				},
			},
		},
	}

	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	m, cmd := m.executeSlashCommand(SlashCommand{Name: "shell"})
	m = runCmd(t, m, cmd)
	if m.terminal == nil {
		t.Fatalf("expected terminal attached")
	}

	m = sendKey(t, m, tea.KeyPressMsg{Code: 'v', Mod: tea.ModAlt})
	if !m.terminal.selectMode {
		t.Fatalf("expected alt+v to enter select mode")
	}
	m = sendKey(t, m, press('g'))
	m = sendKey(t, m, press('j'))
	m = sendKey(t, m, press('v'))
	m = sendKey(t, m, press('j'))
	m = sendKey(t, m, press('a'))

	if m.terminal != nil {
		t.Fatalf("expected attach action to detach terminal back to composer")
	}
	val := m.composer.Value()
	if !strings.Contains(val, "[Terminal #1 L2-L3]") {
		t.Fatalf("composer value = %q, want [Terminal #1 L2-L3]", val)
	}
	expanded := m.composer.Draft().Text()
	if strings.Contains(expanded, "\x1b[") {
		t.Fatalf("expected ANSI escape sequences stripped from attached text, got %q", expanded)
	}
	if !strings.Contains(expanded, "Terminal: Terminal #1 (term_err) lines 2-3") {
		t.Fatalf("missing structured header in expanded text: %q", expanded)
	}
	if !strings.Contains(expanded, "FAIL pkg/api\npanic: nil pointer dereference") {
		t.Fatalf("missing normalized lines in expanded text: %q", expanded)
	}

	m, cmd = m.executeSlashCommand(SlashCommand{Name: "shell"})
	m = runCmd(t, m, cmd)
	m = sendKey(t, m, tea.KeyPressMsg{Code: 'v', Mod: tea.ModAlt})
	m = sendKey(t, m, press('g'))
	m = sendKey(t, m, press('j'))
	m = sendKey(t, m, press('v'))
	m = sendKey(t, m, press('j'))
	m = sendKey(t, m, press('a'))

	if !strings.Contains(m.toastText, "already attached") {
		t.Fatalf("expected deduplication toast, got %q", m.toastText)
	}
	if strings.Count(m.composer.Value(), "[Terminal #1 L2-L3]") != 1 {
		t.Fatalf("expected deduplicated pill count 1, got value %q", m.composer.Value())
	}
}

func TestTerminalSwitcherListsRunningAndExitedSessions(t *testing.T) {
	t.Parallel()

	fb := newFakeBackend()
	now := time.Now().UTC()
	fb.terminals = map[domain.ThreadID][]domain.TerminalSnapshot{
		"thr_1": {
			{
				Session: domain.TerminalSession{
					ID:        "term_live",
					ThreadID:  "thr_1",
					Label:     "Dev server",
					Workdir:   "/repo/.worktrees/tui",
					PID:       7001,
					Status:    domain.TerminalStatusRunning,
					LineCount: 2,
					CreatedAt: now,
					UpdatedAt: now,
				},
				Lines: []string{"ready", "listening"},
			},
			{
				Session: domain.TerminalSession{
					ID:        "term_old",
					ThreadID:  "thr_1",
					Label:     "Old build",
					Workdir:   "/repo/.worktrees/tui",
					Status:    domain.TerminalStatusExited,
					ExitCode:  1,
					LineCount: 1,
					CreatedAt: now.Add(-time.Minute),
					UpdatedAt: now.Add(-time.Minute),
				},
				Lines: []string{"compile error"},
			},
		},
	}

	m := bootModel(t, fb, 120, 36)
	defer m.Close()

	assertScreen(t, m, []string{"term 2 (1 live)"}, nil)

	m, cmd := m.executeSlashCommand(SlashCommand{Name: "shell", Args: []string{"list"}})
	m = runCmd(t, m, cmd)
	if len(m.dialogs) == 0 {
		t.Fatalf("expected /shell list to open terminal switcher dialog")
	}
	assertScreen(t, m, []string{"Terminals", "Dev server", "Old build"}, nil)
}
