package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
)

func TestGoalSlashCommandsAndStatusIndicators(t *testing.T) {
	t.Parallel()
	fb := newFakeBackend()
	m := bootModel(t, fb, 140, 40)

	if cmd, ok := keymap.ForSlash("goal"); !ok || cmd.ID != keymap.ThreadGoal {
		t.Fatalf("expected /goal slash command in keymap, got %+v (ok=%v)", cmd, ok)
	}

	sc, ok := ParseSlashCommand("/goal")
	if !ok {
		t.Fatalf("expected /goal to parse as slash command")
	}
	m, cmd := m.executeSlashCommand(sc)
	if cmd == nil {
		t.Fatalf("expected toast cmd when no goal is set")
	}

	sc, _ = ParseSlashCommand("/goal All unit tests pass and go vet is clean")
	m, cmd = m.executeSlashCommand(sc)
	if cmd == nil {
		t.Fatalf("expected dispatch cmd for /goal <criteria>")
	}
	m = runCmd(t, m, cmd)

	goal := m.activeGoal()
	if goal == nil || goal.Status != domain.ThreadGoalActive || goal.Criteria != "All unit tests pass and go vet is clean" {
		t.Fatalf("expected active goal after /goal <criteria>, got %+v", goal)
	}

	header := ansi.Strip(m.threadHeader(100))
	if !strings.Contains(header, "goal 0/10") {
		t.Fatalf("expected goal pill in thread header, got %q", header)
	}
	sidebar := ansi.Strip(m.sidebarView())
	if !strings.Contains(sidebar, "Goal") || !strings.Contains(sidebar, "goal 0/10") || !strings.Contains(sidebar, "All unit tests pass") {
		t.Fatalf("expected Goal section in sidebar, got %q", sidebar)
	}
	status := ansi.Strip(m.statusLine(120))
	if !strings.Contains(status, "goal 0/10") {
		t.Fatalf("expected goal pill in status line, got %q", status)
	}

	sc, _ = ParseSlashCommand("/goal")
	m, _ = m.executeSlashCommand(sc)
	if len(m.dialogs) == 0 {
		t.Fatalf("expected /goal inspect to open dialog")
	}
	bodyHeader := ansi.Strip(m.goalBody(80)[0])
	if strings.Count(bodyHeader, "0/10") != 1 || !strings.Contains(bodyHeader, "0/10 turns") {
		t.Fatalf("expected single turn count in goalBody header, got %q", bodyHeader)
	}
	m.activeProj.Thread.Goal.MaxTurns = 0
	fallbackHeader := ansi.Strip(m.goalBody(80)[0])
	if !strings.Contains(fallbackHeader, "0/10 turns") {
		t.Fatalf("expected MaxTurns <= 0 fallback to default max turns in goalBody, got %q", fallbackHeader)
	}
	m.activeProj.Thread.Goal.MaxTurns = domain.DefaultGoalMaxTurns
	m = m.popDialog()

	sc, _ = ParseSlashCommand("/goal pause")
	m, cmd = m.executeSlashCommand(sc)
	m = runCmd(t, m, cmd)
	if m.activeGoal() == nil || m.activeGoal().Status != domain.ThreadGoalPaused {
		t.Fatalf("expected paused goal after /goal pause, got %+v", m.activeGoal())
	}
	if got := ansi.Strip(goalPill(m.palette, m.activeGoal())); got != " goal paused 0/10 " {
		t.Fatalf("expected paused goal pill, got %q", got)
	}

	sc, _ = ParseSlashCommand("/goal resume")
	m, cmd = m.executeSlashCommand(sc)
	m = runCmd(t, m, cmd)
	if m.activeGoal() == nil || m.activeGoal().Status != domain.ThreadGoalActive {
		t.Fatalf("expected active goal after /goal resume, got %+v", m.activeGoal())
	}

	sc, _ = ParseSlashCommand("/goal clear")
	m, cmd = m.executeSlashCommand(sc)
	m = runCmd(t, m, cmd)
	if m.activeGoal() != nil {
		t.Fatalf("expected nil goal after /goal clear, got %+v", m.activeGoal())
	}

	donePill := ansi.Strip(goalPill(m.palette, &domain.ThreadGoal{
		Status:         domain.ThreadGoalCompleted,
		CompletedTurns: 3,
		MaxTurns:       10,
		UpdatedAt:      time.Now().UTC(),
	}))
	if !strings.Contains(donePill, "goal done 3/10") {
		t.Fatalf("expected completed goal pill, got %q", donePill)
	}
	stoppedPill := ansi.Strip(goalPill(m.palette, &domain.ThreadGoal{
		Status:         domain.ThreadGoalStopped,
		CompletedTurns: 2,
		MaxTurns:       10,
		UpdatedAt:      time.Now().UTC(),
	}))
	if !strings.Contains(stoppedPill, "goal stopped 2/10") {
		t.Fatalf("expected stopped goal pill, got %q", stoppedPill)
	}
}
