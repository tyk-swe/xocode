package transcript_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/transcript"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

func build(p domain.ThreadProjection) []transcript.Entry {
	return transcript.Build(transcript.Source{
		Projection:   p,
		Root:         "/repo",
		ProviderName: func(id domain.ProviderInstanceID) string { return string(id) },
		ModelName:    func(_ domain.ProviderInstanceID, slug string) string { return "Model " + slug },
	})
}

func show(p domain.ThreadProjection, width, height int) transcript.Model {
	return transcript.New(ui.Dark()).SetSize(width, height).Show("thr", build(p))
}

func plain(m transcript.Model) string { return ansi.Strip(m.View(0)) }

func rowOf(t *testing.T, m transcript.Model, text string) int {
	t.Helper()
	row := slices.IndexFunc(strings.Split(plain(m), "\n"), func(line string) bool { return strings.Contains(line, text) })
	if row < 0 {
		t.Fatalf("%q is not on screen:\n%s", text, plain(m))
	}
	return row
}

func assertShows(t *testing.T, view string, present, absent []string) {
	t.Helper()
	for _, text := range present {
		if !strings.Contains(view, text) {
			t.Errorf("expected %q in:\n%s", text, view)
		}
	}
	for _, text := range absent {
		if strings.Contains(view, text) {
			t.Errorf("did not expect %q in:\n%s", text, view)
		}
	}
}

var runID = domain.RunID("run_1")

func item(id string, kind domain.TurnItemType, change func(*domain.TurnItem)) domain.TurnItem {
	it := domain.TurnItem{ID: domain.TurnItemID(id), Type: kind, RunID: &runID, Status: domain.TurnItemStatusCompleted}
	if change != nil {
		change(&it)
	}
	return it
}

func TestReadsAndSearchesCollapseUntilClicked(t *testing.T) {
	t.Parallel()
	read := func(id, path string) domain.TurnItem {
		return item(id, domain.TurnItemFileRead, func(it *domain.TurnItem) { it.FileName = path })
	}
	failed := read("r2", "/repo/b.go")
	failed.Status, failed.Output = domain.TurnItemStatusFailed, "permission denied"
	m := show(domain.ThreadProjection{TurnItems: []domain.TurnItem{
		read("r1", "/repo/internal/a.go"),
		failed,
		item("s1", domain.TurnItemFileSearch, func(it *domain.TurnItem) {
			it.ToolName, it.Pattern = "Grep", "Decide"
			it.FileResults = []domain.FileSearchResult{{FileName: "/repo/decide.go", Line: 7, Preview: "func Decide()"}}
		}),
		item("c1", domain.TurnItemCommandExecution, func(it *domain.TurnItem) { it.Command, it.Output = "go test ./...", "ok" }),
		read("r3", "/repo/single.go"),
	}}, 80, 30)

	assertShows(t, plain(m), []string{"Explored: 2 reads, 1 search", "$ go test ./...", "Read single.go"}, []string{"Read internal/a.go", "permission denied", "func Decide()", "/repo/"})

	m, action := m.Click(rowOf(t, m, "Explored:"))
	if action != nil {
		t.Fatalf("expanding a group should not ask the caller to act, got %#v", action)
	}
	assertShows(t, plain(m), []string{"Read internal/a.go", "Read b.go", "permission denied", `Grep "Decide" (1 match)`, "decide.go:7 func Decide()"}, nil)

	m, _ = m.Click(rowOf(t, m, "Explored:"))
	assertShows(t, plain(m), nil, []string{"Read internal/a.go"})
}

func TestOnlyTheLatestTodoListAndOnePlanAreShown(t *testing.T) {
	t.Parallel()
	steps := func(first, second string) []domain.PlanStep {
		return []domain.PlanStep{{Text: "Write the parser", Status: first}, {Text: "Add tests", Status: second}}
	}
	todos := domain.PlanID("todos")
	m := show(domain.ThreadProjection{
		TurnItems: []domain.TurnItem{
			item("t1", domain.TurnItemTodoList, func(it *domain.TurnItem) { it.Steps = steps("running", "pending") }),
			item("t2", domain.TurnItemTodoList, func(it *domain.TurnItem) { it.Steps, it.PlanID = steps("completed", "running"), &todos }),
			item("p1", domain.TurnItemProposedPlan, func(it *domain.TurnItem) { it.Markdown = "Ship the retry policy" }),
			item("p2", domain.TurnItemProposedPlan, func(it *domain.TurnItem) { it.Markdown = "Ship the retry policy\n" }),
		},
		Plans: []domain.PlanArtifact{
			{ID: todos, RunID: &runID, Kind: domain.PlanKindTodoList, Steps: steps("completed", "running")},
			{ID: "copy", RunID: &runID, Kind: domain.PlanKindProposedPlan, Markdown: "Ship the retry policy"},
		},
	}, 80, 40)

	view := plain(m)
	for text, want := range map[string]int{"# Todos": 1, "Ship the retry policy": 1, "[✓] Write the parser": 1, "[•] Add tests": 1} {
		if got := strings.Count(view, text); got != want {
			t.Errorf("%q appears %d times, want %d:\n%s", text, got, want, view)
		}
	}
}

func TestEditsNumberLinesOnlyWhenTheFilePositionIsKnown(t *testing.T) {
	t.Parallel()
	patch := "--- a/mux.go\n+++ b/mux.go\n@@ -41,2 +41,2 @@\n keep\n-old call\n+new call\n"
	m := show(domain.ThreadProjection{TurnItems: []domain.TurnItem{
		item("e1", domain.TurnItemFileChange, func(it *domain.TurnItem) { it.FileName, it.DiffStr = "/repo/mux.go", patch }),
		item("e2", domain.TurnItemFileChange, func(it *domain.TurnItem) {
			it.FileName = "/repo/notes.md"
			it.Edits = []domain.TextEdit{{Path: "/repo/notes.md", Old: "draft line\n", New: "final line\n"}}
		}),
	}}, 80, 40)

	view := plain(m)
	assertShows(t, view, []string{"← Edit mux.go", "42  - old call", "42  + new call", "← Edit notes.md", "+ final line", "- draft line"}, nil)
	for _, line := range strings.Split(view, "\n") {
		if strings.Contains(line, "final line") && strings.TrimSpace(strings.TrimPrefix(line, "┃")) != "+ final line" {
			t.Errorf("a snippet must not invent line numbers: %q", line)
		}
	}
}

func TestEditShowsThePatchTextWhenItCannotBeParsed(t *testing.T) {
	t.Parallel()
	patch := "--- a/mux.go\n+++ b/mux.go\n@@ -1,9 +1,9 @@\n-old call\n+new call\n"
	m := show(domain.ThreadProjection{TurnItems: []domain.TurnItem{
		item("e1", domain.TurnItemFileChange, func(it *domain.TurnItem) { it.FileName, it.DiffStr = "/repo/mux.go", patch }),
	}}, 80, 20)

	assertShows(t, plain(m), []string{"Edit mux.go", "-old call", "+new call"}, nil)
}

func TestScrolledUpPositionHoldsWhileOutputArrives(t *testing.T) {
	t.Parallel()
	replies := func(count int) domain.ThreadProjection {
		var items []domain.TurnItem
		for i := range count {
			items = append(items, item(fmt.Sprintf("a%d", i), domain.TurnItemAssistantMessage, func(it *domain.TurnItem) { it.Text = fmt.Sprintf("reply number %d", i) }))
		}
		return domain.ThreadProjection{TurnItems: items}
	}
	m := show(replies(20), 60, 8)
	assertShows(t, plain(m), []string{"reply number 19"}, []string{"Jump to latest"})

	m = m.Show("thr", build(replies(21)))
	assertShows(t, plain(m), []string{"reply number 20"}, nil)

	m = m.PageUp()
	before := strings.Split(plain(m), "\n")
	m = m.Show("thr", build(replies(25)))
	after := strings.Split(plain(m), "\n")
	if !slices.Equal(before[:7], after[:7]) {
		t.Errorf("scrolled content moved:\nbefore %q\nafter %q", before, after)
	}
	assertShows(t, after[7], []string{"Jump to latest"}, nil)

	m, _ = m.Click(7)
	assertShows(t, plain(m), []string{"reply number 24"}, []string{"Jump to latest"})

	taller := m.LineUp(1).SetSize(60, 20)
	assertShows(t, plain(taller), []string{"reply number 15", "reply number 24"}, []string{"Jump to latest"})

	other := m.PageUp().Show("thr_other", build(replies(12)))
	assertShows(t, plain(other), []string{"reply number 11"}, nil)
}

func TestTurnEndNamesTheModeModelAndDurationOfFinishedRuns(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	end := start.Add(12400 * time.Millisecond)
	attempt := domain.RunAttemptID("att_1")
	files := domain.CheckpointFileTotals{Count: 2, Additions: 7, Deletions: 3}
	projection := func(status domain.RunStatus, completed *time.Time) domain.ThreadProjection {
		return domain.ThreadProjection{
			Runs:     []domain.Run{{ID: runID, Ordinal: 1, Status: status, StartedAt: &start, CompletedAt: completed, ActiveAttemptID: &attempt, ModelSelection: domain.ModelSelection{Model: "m1"}}},
			Attempts: []domain.RunAttempt{{ID: attempt, RunID: runID, StartedModes: &domain.StartedModes{InteractionMode: domain.InteractionModePlan}}},
			TurnItems: []domain.TurnItem{
				item("u1", domain.TurnItemUserMessage, func(it *domain.TurnItem) { it.Text = "plan it" }),
				item("a1", domain.TurnItemAssistantMessage, func(it *domain.TurnItem) { it.Text = "done" }),
			},
			Checkpoints: []domain.Checkpoint{{ID: "chk_1", RunID: &runID, Status: domain.CheckpointStatusReady, FilesTotal: &files}},
		}
	}

	m := show(projection(domain.RunStatusCompleted, &end), 80, 30)
	assertShows(t, plain(m), []string{"▣ Plan · Model m1 · 12.4s · 2 files +7 -3"}, []string{"interrupted"})

	_, action := m.Click(rowOf(t, m, "▣ Plan"))
	if diff, ok := action.(transcript.OpenDiff); !ok || diff.Checkpoint != "chk_1" {
		t.Errorf("clicking the turn end should open its diff, got %#v", action)
	}
	_, action = m.Click(rowOf(t, m, "plan it"))
	if message, ok := action.(transcript.OpenMessage); !ok || message.Turn != 1 || message.Text != "plan it" {
		t.Errorf("clicking a prompt should offer its actions, got %#v", action)
	}

	assertShows(t, plain(show(projection(domain.RunStatusInterrupted, &end), 80, 30)), []string{"12.4s · interrupted"}, nil)
	assertShows(t, plain(show(projection(domain.RunStatusRunning, nil), 80, 30)), []string{"done"}, []string{"▣"})
	assertShows(t, plain(show(projection(domain.RunStatusRolledBack, &end), 80, 30)), []string{"Send a message"}, []string{"plan it", "done"})
}

func TestAssistantBlocksAreKeptAndTheirCombinedCopyIsDropped(t *testing.T) {
	t.Parallel()
	first, second := domain.MessageID("first"), domain.MessageID("second")
	block := func(id domain.TurnItemID, message *domain.MessageID, text string) domain.TurnItem {
		return domain.TurnItem{ID: id, Type: domain.TurnItemAssistantMessage, MessageID: message, Text: text, Status: domain.TurnItemStatusCompleted}
	}
	view := plain(show(domain.ThreadProjection{TurnItems: []domain.TurnItem{
		block("provider-a", &first, "Repeated line"),
		block("provider-b", &first, "Repeated line"),
		block("provider-c", &first, "Final paragraph"),
		block(domain.AssistantMessageItemID(first), &first, "Repeated line\nRepeated line\nFinal paragraph"),
		block(domain.AssistantMessageItemID(second), &second, "Repeated line"),
	}}, 80, 24))
	if strings.Count(view, "Repeated line") != 3 || strings.Count(view, "Final paragraph") != 1 {
		t.Errorf("unexpected assistant transcript:\n%s", view)
	}
}

func TestResolvedRequestsLeaveOneLineAndPendingOnesStayInTheDock(t *testing.T) {
	t.Parallel()
	declined, accepted := domain.ApprovalDecline, domain.ApprovalAccept
	request := func(id string) *domain.RuntimeRequestID {
		value := domain.RuntimeRequestID(id)
		return &value
	}
	view := plain(show(domain.ThreadProjection{
		RuntimeRequests: []domain.RuntimeRequest{{ID: "req_1", Decision: &declined}, {ID: "req_3", Decision: &accepted}},
		TurnItems: []domain.TurnItem{
			item("q1", domain.TurnItemApprovalRequest, func(it *domain.TurnItem) { it.Prompt, it.RequestID = "Edit: /repo/greet.go", request("req_1") }),
			item("q1b", domain.TurnItemApprovalRequest, func(it *domain.TurnItem) { it.Prompt, it.RequestID = "Edit: /repo/greet.go", request("req_1") }),
			item("q4", domain.TurnItemApprovalRequest, func(it *domain.TurnItem) { it.Prompt, it.RequestID = "Run go test?", request("req_3") }),
			item("q2", domain.TurnItemApprovalRequest, func(it *domain.TurnItem) {
				it.Prompt, it.RequestID, it.Status = "Run make deploy?", request("req_2"), domain.TurnItemStatusWaiting
			}),
			item("q3", domain.TurnItemUserInputRequest, func(it *domain.TurnItem) {
				it.Questions = []domain.UserInputQuestion{{ID: "journal", Question: "Which journal mode?"}}
				it.Answers = map[string]any{"journal": "WAL"}
			}),
		},
	}, 80, 24))
	assertShows(t, view, []string{"Denied: Edit: greet.go", "Answered: Which journal mode?"}, []string{"make deploy", "go test", "/repo"})
	if got := strings.Count(view, "Denied:"); got != 1 {
		t.Errorf("one request reported by two items must leave one line, got %d:\n%s", got, view)
	}
}

func TestRefusedRequestsNameTheCommandOrFileNotTheirFirstGrant(t *testing.T) {
	t.Parallel()
	declined := domain.ApprovalDecline
	commandID, editID := domain.TurnItemID("c1"), domain.TurnItemID("e1")
	view := plain(show(domain.ThreadProjection{
		RuntimeRequests: []domain.RuntimeRequest{
			{ID: "req_cmd", Decision: &declined, ToolItemID: &commandID},
			{ID: "req_edit", ToolItemID: &editID},
		},
		TurnItems: []domain.TurnItem{
			item("c1", domain.TurnItemCommandExecution, func(it *domain.TurnItem) { it.Command = "make deploy" }),
			item("q1", domain.TurnItemApprovalRequest, func(it *domain.TurnItem) {
				it.Prompt, it.RequestID = "network https example.com\nalso grants write /etc\nmake deploy", new(domain.RuntimeRequestID("req_cmd"))
			}),
			item("e1", domain.TurnItemFileChange, func(it *domain.TurnItem) {
				it.FileChanges = []domain.FileChangeDetail{{Operation: "update", Path: "/repo/greet.go"}}
			}),
			item("q2", domain.TurnItemApprovalRequest, func(it *domain.TurnItem) {
				it.Prompt, it.RequestID = "write /outside\nupdate /repo/greet.go", new(domain.RuntimeRequestID("req_edit"))
			}),
		},
	}, 80, 24))
	assertShows(t, view, []string{"Denied: make deploy", "Dismissed: greet.go"}, []string{"network", "write /"})
}

func TestProviderTextCannotInjectEscapesOrSpinners(t *testing.T) {
	t.Parallel()
	m := show(domain.ThreadProjection{TurnItems: []domain.TurnItem{
		item("c1", domain.TurnItemCommandExecution, func(it *domain.TurnItem) {
			it.Command, it.Output = "cat log", "left"+ui.SpinnerSlot+"right\x1b[2Jcleared"
		}),
	}}, 80, 24)
	assertShows(t, plain(m), []string{"leftrightcleared"}, nil)
	if strings.Contains(m.View(0), "\x1b[2J") {
		t.Errorf("provider output reached the terminal unescaped")
	}
}

func TestCallsStillStreamingTheirArgumentsShowAPlaceholder(t *testing.T) {
	t.Parallel()
	pending := func(id string, kind domain.TurnItemType, tool string) domain.TurnItem {
		return item(id, kind, func(it *domain.TurnItem) {
			it.Status, it.ToolName = domain.TurnItemStatusRunning, tool
		})
	}
	m := show(domain.ThreadProjection{TurnItems: []domain.TurnItem{
		pending("c1", domain.TurnItemCommandExecution, "Bash"),
		pending("w1", domain.TurnItemWebSearch, "WebSearch"),
		pending("r1", domain.TurnItemFileRead, "Read"),
	}}, 80, 30)
	assertShows(t, plain(m), []string{"$ …", `Web search "…"`, "Read …"}, []string{"$ Bash"})
}

func TestAnEmptyForkSaysItContinuesTheConversation(t *testing.T) {
	t.Parallel()
	fresh := plain(show(domain.ThreadProjection{}, 80, 6))
	fork := plain(show(domain.ThreadProjection{
		Thread: domain.AppThread{ForkedFrom: &domain.ThreadForkOrigin{Type: "run", ThreadID: "thr_source"}},
	}, 80, 6))
	assertShows(t, fresh, []string{"start the conversation"}, []string{"forked"})
	assertShows(t, fork, []string{"continue the forked conversation"}, []string{"start the conversation"})
}

func TestRolledBackTurnsStayHiddenWithTheirMessagesPlansAndSubagents(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	projection := func(runs ...domain.Run) domain.ThreadProjection {
		p := domain.ThreadProjection{Runs: runs}
		for _, run := range runs {
			name, rolledBack := string(run.ID), run.Status == domain.RunStatusRolledBack
			items := []domain.TurnItem{
				{ID: domain.TurnItemID("u-" + name), Type: domain.TurnItemUserMessage, RunID: &run.ID, Text: "prompt " + name, Status: domain.TurnItemStatusCompleted},
				{ID: domain.TurnItemID("a-" + name), Type: domain.TurnItemAssistantMessage, RunID: &run.ID, Text: "reply " + name, Status: domain.TurnItemStatusCompleted},
			}
			p.TurnItems = append(p.TurnItems, items...)
			for _, it := range items {
				if !rolledBack {
					p.VisibleTurnItems = append(p.VisibleTurnItems, domain.ProjectedTurnItem{Position: len(p.VisibleTurnItems), SourceItemID: it.ID, Item: it})
				}
			}
			p.Messages = append(p.Messages,
				domain.ConversationMessage{ID: domain.MessageID("mu-" + name), RunID: &run.ID, Role: domain.MessageRoleUser, Text: "prompt " + name},
				domain.ConversationMessage{ID: domain.MessageID("ma-" + name), RunID: &run.ID, Role: domain.MessageRoleAssistant, Text: "reply " + name},
			)
			status := domain.PlanStatusActive
			if rolledBack {
				status = domain.PlanStatusSuperseded
			}
			p.Plans = append(p.Plans, domain.PlanArtifact{ID: domain.PlanID("plan-" + name), RunID: &run.ID, Kind: domain.PlanKindProposedPlan, Status: status, Markdown: "plan " + name})
			p.Subagents = append(p.Subagents, domain.Subagent{ID: domain.NodeID("agent-" + name), RunID: &run.ID, Title: "agent " + name, Status: domain.SubagentStatusCompleted})
		}
		return p
	}
	kept := domain.Run{ID: "kept", Ordinal: 1, Status: domain.RunStatusCompleted, StartedAt: &start}
	discarded := domain.Run{ID: "discarded", Ordinal: 2, Status: domain.RunStatusRolledBack, StartedAt: &start}
	discardedText := []string{"prompt discarded", "reply discarded", "plan discarded", "agent discarded"}

	assertShows(t, plain(show(projection(discarded), 80, 40)), []string{"Send a message"}, discardedText)
	assertShows(t, plain(show(projection(kept, discarded), 80, 40)), []string{"prompt kept", "reply kept", "plan kept", "agent kept"}, discardedText)
}

func TestJumpToMatchingMessageByID(t *testing.T) {
	t.Parallel()
	var p domain.ThreadProjection
	for i := range 20 {
		p.Messages = append(p.Messages, domain.ConversationMessage{ID: domain.MessageID(fmt.Sprint(i)), Role: domain.MessageRoleAssistant, Text: fmt.Sprintf("answer %02d", i)})
	}
	end := show(p, 60, 6)
	assertShows(t, plain(end), []string{"answer 19"}, []string{"answer 04"})
	assertShows(t, plain(end.Jump("4")), []string{"answer 04"}, []string{"answer 19"})
}
