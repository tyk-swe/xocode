package tui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/domain"
)

func TestToolApprovalsDialogListRevokeAndReset(t *testing.T) {
	t.Parallel()
	b := newFakeBackend()
	proj := b.projects[0]
	now := time.Now().UTC().Truncate(time.Second)
	b.toolApprovals = []domain.ProjectToolApproval{
		{ProjectID: proj.ID, ProviderInstanceID: "codex", ToolName: "delegate_task", ThreadID: "thr_1", CreatedAt: now},
		{ProjectID: proj.ID, ProviderInstanceID: "claude", ToolName: "xo_workflow", ThreadID: "thr_2", CreatedAt: now.Add(time.Second)},
	}

	m := bootModel(t, b, 140, 40)
	defer m.Close()

	m = typeText(t, m, "/approvals")
	m = sendKey(t, m, press(tea.KeyEnter))

	view := ansi.Strip(m.View().Content)
	for _, want := range []string{"Tool approvals", "Reset all approvals", "delegate_task", "xo_workflow"} {
		if !strings.Contains(view, want) {
			t.Fatalf("approvals dialog missing %q:\n%s", want, view)
		}
	}

	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))
	confirmView := ansi.Strip(m.View().Content)
	if !strings.Contains(confirmView, "Revoke tool approval") {
		t.Fatalf("expected revoke confirm dialog:\n%s", confirmView)
	}
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))

	if len(b.toolApprovals) != 1 || b.toolApprovals[0].ToolName != "xo_workflow" {
		t.Fatalf("expected delegate_task to be revoked, remaining = %+v", b.toolApprovals)
	}

	m = sendKey(t, m, press(tea.KeyEnter))
	resetView := ansi.Strip(m.View().Content)
	if !strings.Contains(resetView, "Reset all tool approvals") {
		t.Fatalf("expected reset all confirm dialog:\n%s", resetView)
	}
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))

	if len(b.toolApprovals) != 0 {
		t.Fatalf("expected all approvals to be reset, remaining = %+v", b.toolApprovals)
	}
}

func TestToolApprovalsDialogSessionOnlyListRevokeAndReset(t *testing.T) {
	t.Parallel()
	b := newFakeBackend()
	proj := b.projects[0]
	now := time.Now().UTC().Truncate(time.Second)
	b.sessionToolApprovals = []domain.SessionToolApproval{
		{SessionID: "sess_1", ProjectID: proj.ID, ProviderInstanceID: "codex", ToolName: "xo_thread_organize:pin", ThreadID: "thr_1", CreatedAt: now},
		{SessionID: "sess_1", ProjectID: proj.ID, ProviderInstanceID: "codex", ToolName: "xo_workflow:signal", ThreadID: "thr_1", CreatedAt: now.Add(time.Second)},
	}

	m := bootModel(t, b, 140, 40)
	defer m.Close()

	m = typeText(t, m, "/approvals")
	m = sendKey(t, m, press(tea.KeyEnter))

	view := ansi.Strip(m.View().Content)
	for _, want := range []string{"Tool approvals", "Reset all approvals", "xo_thread_organize:pin", "xo_workflow:signal", "session"} {
		if !strings.Contains(view, want) {
			t.Fatalf("session-only approvals dialog missing %q:\n%s", want, view)
		}
	}

	// Revoke first session grant.
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))
	confirmView := ansi.Strip(m.View().Content)
	if !strings.Contains(confirmView, "Revoke tool approval") || !strings.Contains(confirmView, "session") {
		t.Fatalf("expected session revoke confirm dialog:\n%s", confirmView)
	}
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))

	if len(b.sessionToolApprovals) != 1 || b.sessionToolApprovals[0].ToolName != "xo_workflow:signal" {
		t.Fatalf("expected xo_thread_organize:pin to be revoked, remaining = %+v", b.sessionToolApprovals)
	}

	// Reset all remaining session approvals.
	m = sendKey(t, m, press(tea.KeyEnter))
	resetView := ansi.Strip(m.View().Content)
	if !strings.Contains(resetView, "Reset all tool approvals") {
		t.Fatalf("expected reset all confirm dialog:\n%s", resetView)
	}
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))

	if len(b.sessionToolApprovals) != 0 {
		t.Fatalf("expected all session approvals to be reset, remaining = %+v", b.sessionToolApprovals)
	}
}

func TestToolApprovalsDialogMixedSessionAndProjectScopes(t *testing.T) {
	t.Parallel()
	b := newFakeBackend()
	proj := b.projects[0]
	now := time.Now().UTC().Truncate(time.Second)
	b.sessionToolApprovals = []domain.SessionToolApproval{
		{SessionID: "sess_1", ProjectID: proj.ID, ProviderInstanceID: "codex", ToolName: "xo_thread_organize:pin", ThreadID: "thr_1", CreatedAt: now},
	}
	b.toolApprovals = []domain.ProjectToolApproval{
		{ProjectID: proj.ID, ProviderInstanceID: "claude", ToolName: "xo_workflow:signal", ThreadID: "thr_2", CreatedAt: now},
	}

	m := bootModel(t, b, 140, 40)
	defer m.Close()

	m = typeText(t, m, "/approvals")
	m = sendKey(t, m, press(tea.KeyEnter))

	view := ansi.Strip(m.View().Content)
	for _, want := range []string{"Reset all approvals", "xo_thread_organize:pin", "xo_workflow:signal", "session", "project"} {
		if !strings.Contains(view, want) {
			t.Fatalf("mixed approvals dialog missing %q:\n%s", want, view)
		}
	}

	// Revoking session grant leaves project grant intact.
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))
	m = sendKey(t, m, press(tea.KeyDown))
	m = sendKey(t, m, press(tea.KeyEnter))

	if len(b.sessionToolApprovals) != 0 {
		t.Fatalf("expected session grant to be revoked, remaining = %+v", b.sessionToolApprovals)
	}
	if len(b.toolApprovals) != 1 || b.toolApprovals[0].ToolName != "xo_workflow:signal" {
		t.Fatalf("expected project grant to remain intact, remaining = %+v", b.toolApprovals)
	}
}
