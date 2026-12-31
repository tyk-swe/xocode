package transcript_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/config"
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

func sourceOf(p domain.ThreadProjection) transcript.Source {
	return transcript.Source{
		Projection:   p,
		Root:         "/repo",
		ProviderName: func(id domain.ProviderInstanceID) string { return string(id) },
		ModelName:    func(_ domain.ProviderInstanceID, slug string) string { return "Model " + slug },
	}
}

func TestIncrementalSyncMatchesFullBuildAcrossTransitions(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	end := start.Add(3 * time.Second)
	r1 := domain.RunID("run_1")
	r2 := domain.RunID("run_2")
	att1 := domain.RunAttemptID("att_1")
	att2 := domain.RunAttemptID("att_2")
	msg1 := domain.MessageID("msg_1")
	files := domain.CheckpointFileTotals{Count: 1, Additions: 4, Deletions: 2}

	const width, height = 80, 40
	inc := transcript.New(ui.Dark()).SetSize(width, height)

	assertStep := func(name string, p domain.ThreadProjection) {
		t.Helper()
		src := sourceOf(p)
		inc = inc.Sync(src)
		fresh := transcript.New(ui.Dark()).SetSize(width, height).Show(p.Thread.ID, transcript.Build(src))
		if got, want := inc.View(0), fresh.View(0); got != want {
			t.Fatalf("%s: incremental View(0) differs from full Build+Show\ngot:\n%s\nwant:\n%s", name, ansi.Strip(got), ansi.Strip(want))
		}
	}

	p := domain.ThreadProjection{Thread: domain.AppThread{ID: "thr_eq", Title: "Initial"}}
	assertStep("empty", p)

	p.Thread.Title = "Renamed"
	assertStep("metadata-only on empty", p)

	p.Runs = []domain.Run{{ID: r1, Ordinal: 1, Status: domain.RunStatusRunning, StartedAt: &start, ActiveAttemptID: &att1, ProviderInstanceID: "prov_a", ModelSelection: domain.ModelSelection{Model: "m1"}}}
	p.Attempts = []domain.RunAttempt{{ID: att1, RunID: r1, StartedModes: &domain.StartedModes{InteractionMode: domain.InteractionModeDefault}}}
	p.TurnItems = []domain.TurnItem{
		{ID: "u1", RunID: &r1, Type: domain.TurnItemUserMessage, Text: "Investigate", Status: domain.TurnItemStatusCompleted},
		{ID: "a1", RunID: &r1, Type: domain.TurnItemAssistantMessage, Text: "", Status: domain.TurnItemStatusRunning, Streaming: true},
	}
	assertStep("streaming empty reply", p)

	p.TurnItems = slices.Clone(p.TurnItems)
	p.TurnItems[1].Text = "Checking"
	assertStep("streaming first token", p)

	p.TurnItems = slices.Clone(p.TurnItems)
	p.TurnItems[1].Text = "Checking **details** now"
	assertStep("streaming growing reply", p)

	p.TurnItems = slices.Clone(p.TurnItems)
	p.TurnItems[1].Text = "   "
	assertStep("streaming whitespace clears tail", p)

	p.TurnItems = slices.Clone(p.TurnItems)
	p.TurnItems[1].Text = "Checking **details** again"
	assertStep("streaming text reappears", p)

	p.TurnItems = append(slices.Clone(p.TurnItems),
		domain.TurnItem{ID: "th1", RunID: &r1, Type: domain.TurnItemReasoning, Text: "Thinking briefly", Status: domain.TurnItemStatusRunning},
	)
	assertStep("append compact thought", p)

	p.TurnItems = append(slices.Clone(p.TurnItems),
		domain.TurnItem{ID: "w1", RunID: &r1, Type: domain.TurnItemWebSearch, Pattern: "xocode", Status: domain.TurnItemStatusCompleted},
	)
	assertStep("append compact tool after compact thought", p)

	p.TurnItems = append(slices.Clone(p.TurnItems),
		domain.TurnItem{ID: "fr1", RunID: &r1, Type: domain.TurnItemFileRead, FileName: "/repo/a.go", Status: domain.TurnItemStatusCompleted},
	)
	assertStep("single file read", p)

	p.TurnItems = append(slices.Clone(p.TurnItems),
		domain.TurnItem{ID: "fs1", RunID: &r1, Type: domain.TurnItemFileSearch, ToolName: "Grep", Pattern: "Sync", Status: domain.TurnItemStatusCompleted},
	)
	assertStep("explored group merge", p)

	p.TurnItems = append(slices.Clone(p.TurnItems),
		domain.TurnItem{ID: "td1", RunID: &r1, Type: domain.TurnItemTodoList, Steps: []domain.PlanStep{{ID: "1", Text: "Step one", Status: "running"}}, Status: domain.TurnItemStatusCompleted},
	)
	assertStep("first todo list", p)

	p.TurnItems = append(slices.Clone(p.TurnItems),
		domain.TurnItem{ID: "td2", RunID: &r1, Type: domain.TurnItemTodoList, Steps: []domain.PlanStep{{ID: "1", Text: "Step one", Status: "completed"}, {ID: "2", Text: "Step two", Status: "running"}}, Status: domain.TurnItemStatusCompleted},
	)
	assertStep("todo list supersedes earlier todo list", p)

	p.TurnItems = append(slices.Clone(p.TurnItems),
		domain.TurnItem{ID: "prov_a", RunID: &r1, Type: domain.TurnItemAssistantMessage, MessageID: &msg1, Text: "Part A", Status: domain.TurnItemStatusCompleted},
		domain.TurnItem{ID: domain.AssistantMessageItemID(msg1), RunID: &r1, Type: domain.TurnItemAssistantMessage, MessageID: &msg1, Text: "Part A", Status: domain.TurnItemStatusCompleted},
	)
	assertStep("mirrored assistant dedup", p)

	p.Runs = slices.Clone(p.Runs)
	p.Runs[0].Status = domain.RunStatusCompleted
	p.Runs[0].CompletedAt = &end
	p.Checkpoints = []domain.Checkpoint{{ID: "chk_1", RunID: &r1, Status: domain.CheckpointStatusReady, FilesTotal: &files}}
	assertStep("run completed with checkpoint", p)

	_, action := inc.Click(rowOf(t, inc, "1 file +4 -2"))
	if diff, ok := action.(transcript.OpenDiff); !ok || diff.Checkpoint != "chk_1" {
		t.Fatalf("expected OpenDiff for chk_1 after sync, got %#v", action)
	}

	p.Runs = append(slices.Clone(p.Runs), domain.Run{ID: r2, Ordinal: 2, Status: domain.RunStatusRunning, StartedAt: &start, ActiveAttemptID: &att2, ProviderInstanceID: "prov_b", ModelSelection: domain.ModelSelection{Model: "m2"}})
	p.Attempts = append(slices.Clone(p.Attempts), domain.RunAttempt{ID: att2, RunID: r2})
	p.TurnItems = append(slices.Clone(p.TurnItems),
		domain.TurnItem{ID: "u2", RunID: &r2, Type: domain.TurnItemUserMessage, Text: "Continue", Status: domain.TurnItemStatusCompleted},
		domain.TurnItem{ID: "a2", RunID: &r2, Type: domain.TurnItemAssistantMessage, Text: "Second reply", Status: domain.TurnItemStatusRunning, Streaming: true},
	)
	assertStep("new run with switch notice", p)

	p.TurnItems = slices.Clone(p.TurnItems)
	p.TurnItems[len(p.TurnItems)-1].Text = "Second reply updated"
	assertStep("streaming delta on second run", p)

	mutated := p
	mutated.TurnItems = slices.Clone(p.TurnItems)
	inc = inc.Sync(sourceOf(mutated))
	mutated.TurnItems[0].Text = "Mutated caller slice"
	assertStep("caller slice mutation detected", mutated)

	inc = inc.ToggleAll()
	mutated.TurnItems = slices.Clone(mutated.TurnItems)
	mutated.TurnItems[len(mutated.TurnItems)-1].Text = "Second reply after toggle"
	inc = inc.Sync(sourceOf(mutated))
	freshToggled := transcript.New(ui.Dark()).SetSize(width, height).Show(mutated.Thread.ID, transcript.Build(sourceOf(mutated))).ToggleAll()
	if got, want := inc.View(0), freshToggled.View(0); got != want {
		t.Fatalf("toggled view mismatch after tail sync\ngot:\n%s\nwant:\n%s", ansi.Strip(got), ansi.Strip(want))
	}
}

func TestIncrementalSyncAllocationsAreIndependentOfHistorySize(t *testing.T) {
	makeProjection := func(runCount int) domain.ThreadProjection {
		p := domain.ThreadProjection{Thread: domain.AppThread{ID: "thr_perf"}}
		output := strings.Repeat("ok internal/pkg\n", 20)
		for i := range runCount {
			id := domain.RunID(fmt.Sprintf("run-%d", i))
			att := domain.RunAttemptID(fmt.Sprintf("att-%d", i))
			p.Runs = append(p.Runs, domain.Run{ID: id, Ordinal: i + 1, ActiveAttemptID: &att, Status: domain.RunStatusCompleted})
			p.Attempts = append(p.Attempts, domain.RunAttempt{ID: att, RunID: id})
			p.TurnItems = append(p.TurnItems,
				domain.TurnItem{ID: domain.TurnItemID("u-" + id), RunID: &id, Type: domain.TurnItemUserMessage, Text: "check"},
				domain.TurnItem{ID: domain.TurnItemID("c-" + id), RunID: &id, Type: domain.TurnItemCommandExecution, Command: "go test", Output: output},
				domain.TurnItem{ID: domain.TurnItemID("a-" + id), RunID: &id, Type: domain.TurnItemAssistantMessage, Text: "done"},
			)
		}
		return p
	}

	measureDeltaAllocs := func(runCount int) float64 {
		base := makeProjection(runCount)
		withReply := func(text string) transcript.Source {
			next := base
			next.TurnItems = append(slices.Clip(base.TurnItems), domain.TurnItem{
				ID:        "live",
				Type:      domain.TurnItemAssistantMessage,
				Text:      text,
				Streaming: true,
			})
			return sourceOf(next)
		}
		s0, s1 := withReply("Streaming token one"), withReply("Streaming token two")
		m := transcript.New(ui.Dark()).SetSize(100, 30).Sync(sourceOf(base)).Sync(s0)
		i := 0
		return testing.AllocsPerRun(20, func() {
			if i%2 == 0 {
				m = m.Sync(s1)
			} else {
				m = m.Sync(s0)
			}
			i++
		})
	}

	small := measureDeltaAllocs(20)
	large := measureDeltaAllocs(200)
	if large > small+20 {
		t.Fatalf("expected O(1) allocations for tail sync regardless of history size: 20 runs = %.1f allocs, 200 runs = %.1f allocs", small, large)
	}
}

func TestHintedTailSyncMatchesRebuild(t *testing.T) {
	t.Parallel()
	const width, height = 96, 30
	r1 := domain.RunID("run_1")
	r2 := domain.RunID("run_2")
	att1 := domain.RunAttemptID("att_1")
	planID := domain.PlanID("plan_1")
	start := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)

	inc := transcript.New(ui.Dark()).SetSize(width, height)
	assertStep := func(label string, p domain.ThreadProjection, root string, hint transcript.SyncHint) {
		t.Helper()
		src := sourceOf(p)
		src.Root = root
		src.Hint = hint
		inc = inc.Sync(src)
		fresh := transcript.New(ui.Dark()).SetSize(width, height).Rebuild(src)
		if got, want := inc.View(0), fresh.View(0); got != want {
			t.Fatalf("%s: hinted sync view mismatch\ngot:\n%s\nwant:\n%s", label, ansi.Strip(got), ansi.Strip(want))
		}
	}

	p := domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_hint"},
		Runs: []domain.Run{
			{ID: r1, Ordinal: 1, Status: domain.RunStatusRunning, StartedAt: &start, ActiveAttemptID: &att1, ProviderInstanceID: "prov_a", ModelSelection: domain.ModelSelection{Model: "m1"}},
		},
		Attempts: []domain.RunAttempt{
			{ID: att1, RunID: r1},
		},
		TurnItems: []domain.TurnItem{
			{ID: "u1", RunID: &r1, Type: domain.TurnItemUserMessage, Text: "Run checks", Status: domain.TurnItemStatusCompleted},
		},
	}

	assertStep("hinted sync on invalid initial state falls back", p, "/repo", transcript.SyncHintTailMutate)

	p.TurnItems = append(slices.Clone(p.TurnItems), domain.TurnItem{
		ID: "a1", RunID: &r1, Type: domain.TurnItemAssistantMessage, Text: "Working", Status: domain.TurnItemStatusRunning, Streaming: true,
	})
	assertStep("hinted tail append assistant", p, "/repo", transcript.SyncHintTailAppend)

	p.TurnItems = slices.Clone(p.TurnItems)
	p.TurnItems[len(p.TurnItems)-1].Text = "Working on tests"
	assertStep("hinted tail mutate assistant", p, "/repo", transcript.SyncHintTailMutate)
	assertStep("hinted tail mutate no-op", p, "/repo", transcript.SyncHintTailMutate)

	p.TurnItems = append(slices.Clone(p.TurnItems), domain.TurnItem{
		ID: "c1", RunID: &r1, Type: domain.TurnItemCommandExecution, Command: "go test ./...", Output: "run 1\n", Status: domain.TurnItemStatusRunning,
	})
	assertStep("hinted tail append command", p, "/repo", transcript.SyncHintTailAppend)

	p.TurnItems = slices.Clone(p.TurnItems)
	p.TurnItems[len(p.TurnItems)-1].Output = "run 1\nPASS\n"
	assertStep("hinted tail mutate command output", p, "/repo", transcript.SyncHintTailMutate)

	p.TurnItems = slices.Clone(p.TurnItems)
	p.TurnItems[len(p.TurnItems)-1].Output = "run 1\nPASS\nall green\n"
	assertStep("interleaved unhinted tail mutate after hinted updates", p, "/repo", transcript.SyncHintFull)

	p.TurnItems = slices.Clone(p.TurnItems)
	p.TurnItems[0].Text = "Run checks (edited earlier item)"
	assertStep("unhinted sync catches earlier item mutation after hinted updates", p, "/repo", transcript.SyncHintFull)

	p.TurnItems = append(slices.Clone(p.TurnItems), domain.TurnItem{
		ID: "f1", RunID: &r1, Type: domain.TurnItemFileRead, FileName: "/repo/main.go", Status: domain.TurnItemStatusCompleted,
	})
	assertStep("hinted tail append unsafe type falls back", p, "/repo", transcript.SyncHintTailAppend)

	p.TurnItems = append(slices.Clone(p.TurnItems), domain.TurnItem{
		ID: "a2", RunID: &r1, Type: domain.TurnItemAssistantMessage, Text: "Summary", Status: domain.TurnItemStatusRunning, Streaming: true,
	})
	assertStep("hinted tail append after fallback", p, "/repo", transcript.SyncHintTailAppend)

	p.TurnItems = slices.Clone(p.TurnItems)
	p.TurnItems[len(p.TurnItems)-1].PlanID = &planID
	assertStep("hinted tail mutate rejected by plan id falls back", p, "/repo", transcript.SyncHintTailMutate)

	p.TurnItems = slices.Clone(p.TurnItems)
	p.TurnItems[len(p.TurnItems)-1].PlanID = nil
	p.TurnItems[len(p.TurnItems)-1].Text = "Summary without plan"
	assertStep("hinted tail mutate with changed root falls back", p, "/other-repo", transcript.SyncHintTailMutate)

	p.Thread.ForkedFrom = &domain.ThreadForkOrigin{ThreadID: "thr_parent"}
	assertStep("hinted tail mutate with changed forked flag falls back", p, "/other-repo", transcript.SyncHintTailMutate)

	p.TurnItems = append(slices.Clone(p.TurnItems),
		domain.TurnItem{ID: "a3", RunID: &r1, Type: domain.TurnItemAssistantMessage, Text: "Extra 1", Status: domain.TurnItemStatusCompleted},
		domain.TurnItem{ID: "a4", RunID: &r1, Type: domain.TurnItemAssistantMessage, Text: "Extra 2", Status: domain.TurnItemStatusCompleted},
	)
	assertStep("mismatched hint count falls back", p, "/other-repo", transcript.SyncHintTailAppend)

	end := start.Add(2 * time.Second)
	p.Runs = slices.Clone(p.Runs)
	p.Runs[0].Status = domain.RunStatusCompleted
	p.Runs[0].CompletedAt = &end
	p.Runs = append(p.Runs, domain.Run{ID: r2, Ordinal: 2, Status: domain.RunStatusRunning, StartedAt: &end})
	assertStep("unhinted metadata change after hinted updates", p, "/other-repo", transcript.SyncHintFull)
}

func BenchmarkTailSync(b *testing.B) {
	makeProjection := func(runCount int) domain.ThreadProjection {
		p := domain.ThreadProjection{Thread: domain.AppThread{ID: "thr_bench"}}
		output := strings.Repeat("\x1b[32mok\x1b[0m   internal/example\n", 40)
		for i := range runCount {
			id := domain.RunID(fmt.Sprintf("run-%d", i))
			att := domain.RunAttemptID(fmt.Sprintf("att-%d", i))
			p.Runs = append(p.Runs, domain.Run{ID: id, Ordinal: i + 1, ActiveAttemptID: &att, Status: domain.RunStatusCompleted})
			p.Attempts = append(p.Attempts, domain.RunAttempt{ID: att, RunID: id})
			p.TurnItems = append(p.TurnItems,
				domain.TurnItem{ID: domain.TurnItemID("u-" + id), RunID: &id, Type: domain.TurnItemUserMessage, Text: "Check the build"},
				domain.TurnItem{ID: domain.TurnItemID("c-" + id), RunID: &id, Type: domain.TurnItemCommandExecution, Command: "make check", Output: output},
				domain.TurnItem{ID: domain.TurnItemID("a-" + id), RunID: &id, Type: domain.TurnItemAssistantMessage, Text: "All **checks** passed."},
			)
		}
		return p
	}

	for _, runCount := range []int{20, 200, 300} {
		for _, tc := range []struct {
			name string
			hint transcript.SyncHint
		}{
			{name: "full", hint: transcript.SyncHintFull},
			{name: "hinted", hint: transcript.SyncHintTailMutate},
		} {
			b.Run(fmt.Sprintf("%druns/%s", runCount, tc.name), func(b *testing.B) {
				base := makeProjection(runCount)
				withReply := func(text string) transcript.Source {
					next := base
					next.TurnItems = append(slices.Clip(base.TurnItems), domain.TurnItem{
						ID:        "live",
						Type:      domain.TurnItemAssistantMessage,
						Text:      text,
						Streaming: true,
					})
					src := sourceOf(next)
					src.Hint = tc.hint
					return src
				}
				s0, s1 := withReply("Building"), withReply("Checking")
				m := transcript.New(ui.Dark()).SetSize(100, 30).Sync(sourceOf(base)).Sync(s0)
				b.ReportAllocs()
				b.ResetTimer()
				i := 0
				for b.Loop() {
					if i%2 == 0 {
						m = m.Sync(s1)
					} else {
						m = m.Sync(s0)
					}
					i++
				}
			})
		}
	}
}

func BenchmarkTailSyncStreamingShell(b *testing.B) {
	ansiLine := func(i int) string {
		return fmt.Sprintf("\x1b[32mPASS\x1b[0m\tpkg/service/%04d\t0.%03ds\toutput line %d with details\n", i, i%1000, i)
	}
	makeShellSource := func(output string, hint transcript.SyncHint) transcript.Source {
		id := domain.RunID("run-shell")
		att := domain.RunAttemptID("att-shell")
		p := domain.ThreadProjection{
			Thread:   domain.AppThread{ID: "thr_shell_bench"},
			Runs:     []domain.Run{{ID: id, Ordinal: 1, ActiveAttemptID: &att, Status: domain.RunStatusRunning}},
			Attempts: []domain.RunAttempt{{ID: att, RunID: id}},
			TurnItems: []domain.TurnItem{
				{ID: "u1", RunID: &id, Type: domain.TurnItemUserMessage, Text: "Run the test suite"},
				{ID: "sh1", RunID: &id, Type: domain.TurnItemCommandExecution, Command: "go test -v ./...", Output: output, Status: domain.TurnItemStatusRunning},
			},
		}
		src := sourceOf(p)
		src.Hint = hint
		return src
	}

	b.Run("stream_2400_lines", func(b *testing.B) {
		const totalLines = 2400
		const chunkSize = 4
		sources := make([]transcript.Source, 0, totalLines/chunkSize)
		var out strings.Builder
		for i := range totalLines {
			out.WriteString(ansiLine(i))
			if (i+1)%chunkSize == 0 {
				hint := transcript.SyncHintTailMutate
				if len(sources) == 0 {
					hint = transcript.SyncHintFull
				}
				sources = append(sources, makeShellSource(out.String(), hint))
			}
		}
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			m := transcript.New(ui.Dark()).SetSize(100, 30)
			for _, src := range sources {
				m = m.Sync(src)
			}
		}
	})

	for _, baseLines := range []int{100, 1000, 2500} {
		b.Run(fmt.Sprintf("delta_at_%d_lines", baseLines), func(b *testing.B) {
			const batchSize = 64
			var out strings.Builder
			for i := range baseLines {
				out.WriteString(ansiLine(i))
			}
			baseSrc := makeShellSource(out.String(), transcript.SyncHintFull)
			deltas := make([]transcript.Source, batchSize)
			for i := range batchSize {
				out.WriteString(ansiLine(baseLines + i))
				deltas[i] = makeShellSource(out.String(), transcript.SyncHintTailMutate)
			}

			var m transcript.Model
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				slot := i % batchSize
				if slot == 0 {
					b.StopTimer()
					m = transcript.New(ui.Dark()).SetSize(100, 30).Sync(baseSrc)
					b.StartTimer()
				}
				m = m.Sync(deltas[slot])
			}
		})
	}
}

func TestSetPaletteRerendersCachedEntries(t *testing.T) {
	t.Parallel()
	p := domain.ThreadProjection{
		Messages: []domain.ConversationMessage{
			{ID: "m1", Role: domain.MessageRoleAssistant, Text: "# Heading\n\nHere is `code` and **bold** text."},
		},
	}
	m := show(p, 80, 20)
	darkView := m.View(0)
	lightView := m.SetPalette(ui.Light()).View(0)
	if darkView == lightView {
		t.Fatal("expected SetPalette to invalidate cache and re-render transcript with light palette styles")
	}
	if ansi.Strip(darkView) != ansi.Strip(lightView) {
		t.Fatalf("SetPalette should preserve text content:\ndark:\n%s\nlight:\n%s", ansi.Strip(darkView), ansi.Strip(lightView))
	}
}

func TestJumpBarReservesBottomRowWithoutOverwritingContent(t *testing.T) {
	t.Parallel()
	var items []domain.TurnItem
	for i := range 20 {
		items = append(items, item(fmt.Sprintf("a%d", i), domain.TurnItemAssistantMessage, func(it *domain.TurnItem) {
			it.Text = fmt.Sprintf("reply %02d", i)
		}))
	}
	m := show(domain.ThreadProjection{TurnItems: items}, 60, 8)
	atBottomRows := strings.Split(plain(m), "\n")
	if len(atBottomRows) != 8 {
		t.Fatalf("expected 8 rows at bottom, got %d", len(atBottomRows))
	}

	scrolled := m.LineUp(1)
	rows := strings.Split(plain(scrolled), "\n")
	if len(rows) != 8 {
		t.Fatalf("expected 8 rows when scrolled up, got %d", len(rows))
	}
	if !strings.Contains(rows[7], "Jump to latest") {
		t.Fatalf("expected jump bar on bottom row, got %q", rows[7])
	}
	for i := range 7 {
		if strings.Contains(rows[i], "Jump to latest") {
			t.Fatalf("jump bar must only occupy bottom row, found on row %d: %q", i, rows[i])
		}
	}
	if !strings.Contains(strings.Join(rows[:7], "\n"), "reply 18") {
		t.Fatalf("expected visible content above jump bar to remain intact:\n%s", strings.Join(rows[:7], "\n"))
	}

	paged := m.PageUp()
	pagedRows := strings.Split(plain(paged), "\n")
	if !strings.Contains(pagedRows[7], "Jump to latest") {
		t.Fatalf("expected jump bar after PageUp, got %q", pagedRows[7])
	}

	jumped, _ := scrolled.Click(7)
	assertShows(t, plain(jumped), []string{"reply 19"}, []string{"Jump to latest"})
}

func TestDisclosureCuesAndClickableActionHints(t *testing.T) {
	t.Parallel()
	entries := []transcript.Entry{
		{Key: "u1", Block: transcript.User{Text: "ship it", Turn: 1}},
		{Key: "t1", Block: transcript.Tool{Call: transcript.Call{Icon: "→", Label: "Read a.go", Output: "package main", State: transcript.Done}}},
		{Key: "t2", Block: transcript.Tool{Call: transcript.Call{Icon: "→", Label: "Read empty.go", Output: "", State: transcript.Done}}},
		{Key: "e1", Block: transcript.Explored{Calls: []transcript.Call{{Icon: "→", Label: "Read x.go", State: transcript.Done}, {Icon: "→", Label: "Read y.go", State: transcript.Done}}}},
		{Key: "s1", Block: transcript.Subagent{Title: "Worker", Status: "done", Body: "subagent detail", State: transcript.Done}},
		{Key: "n1", Block: transcript.Notice{Text: "Switched provider", Body: "handoff summary"}},
		{Key: "end1", Block: transcript.TurnEnd{Mode: domain.InteractionModeDefault, Model: "m1", Checkpoint: "chk_1", Totals: domain.CheckpointFileTotals{Count: 1, Additions: 3, Deletions: 1}}},
	}
	m := transcript.New(ui.Dark()).SetSize(80, 30).Show("thr", entries)
	view := plain(m)
	assertShows(t, view, []string{
		"actions",
		"+ → Read a.go",
		"   → Read empty.go",
		"+ → Explored: 2 reads",
		"+ ✓ Worker · done",
		"+ Switched provider",
		"1 file +3 -1 · diff",
	}, []string{"+ → Read empty.go", "package main", "subagent detail", "handoff summary"})

	for _, target := range []struct {
		header string
		opened string
		body   string
	}{
		{"Read a.go", "- → Read a.go", "package main"},
		{"Explored: 2 reads", "- → Explored: 2 reads", "Read x.go"},
		{"Worker · done", "- ✓ Worker · done", "subagent detail"},
		{"Switched provider", "- Switched provider", "handoff summary"},
	} {
		m, _ = m.Click(rowOf(t, m, target.header))
		assertShows(t, plain(m), []string{target.opened, target.body}, nil)
	}
}

func TestKeyboardFocusAndToggleSingleExpandableBlock(t *testing.T) {
	t.Parallel()
	entries := []transcript.Entry{
		{Key: "th1", Block: transcript.Thought{Title: "Plan", Text: "thought body", State: transcript.Done}},
		{Key: "t1", Block: transcript.Tool{Call: transcript.Call{Icon: "→", Label: "Read a.go", Output: "tool body", State: transcript.Done}}},
		{Key: "n1", Block: transcript.Notice{Text: "Handoff", Body: "notice body"}},
	}
	m := transcript.New(ui.Dark()).SetSize(80, 24).Show("thr", entries)

	m = m.ToggleFocused()
	assertShows(t, plain(m), []string{"- Handoff", "notice body", "+ → Read a.go", "+ Thought: Plan"}, []string{"tool body", "thought body"})

	m = m.FocusExpandable(-1)
	m = m.ToggleFocused()
	assertShows(t, plain(m), []string{"- Handoff", "notice body", "- → Read a.go", "tool body", "+ Thought: Plan"}, []string{"thought body"})

	m = m.ToggleFocused()
	assertShows(t, plain(m), []string{"- Handoff", "notice body", "+ → Read a.go", "+ Thought: Plan"}, []string{"tool body", "thought body"})
}

func TestFocusIndicatorRendersForExpandableEditShellPlanAndPendingThought(t *testing.T) {
	t.Parallel()

	var editLines, shellLines, planLines []string
	for i := range 30 {
		editLines = append(editLines, fmt.Sprintf("line %02d", i))
		shellLines = append(shellLines, fmt.Sprintf("out %02d", i))
		planLines = append(planLines, fmt.Sprintf("- step %02d", i))
	}

	entries := []transcript.Entry{
		{Key: "th_pending", Block: transcript.Thought{Title: "Analyzing", Text: "pending reasoning detail", State: transcript.Pending}},
		{Key: "edit1", Block: transcript.Edit{Verb: "Edit", Paths: []string{"main.go"}, Edits: []domain.TextEdit{{Path: "main.go", Old: "old\n", New: strings.Join(editLines, "\n") + "\n"}}, State: transcript.Done}},
		{Key: "shell1", Block: transcript.Shell{Command: "go test ./...", Output: strings.Join(shellLines, "\n"), State: transcript.Done}},
		{Key: "plan1", Block: transcript.Plan{Title: "Migration plan", Markdown: strings.Join(planLines, "\n")}},
	}
	base := transcript.New(ui.Dark()).SetSize(80, 120).Show("thr", entries)
	baseView := base.View(0)

	assertShows(t, plain(base), []string{
		"Thinking: Analyzing",
		"+ ← Edit main.go",
		"+ $ go test ./...",
		"+ # Migration plan",
	}, []string{"pending reasoning detail", "line 29", "out 00", "step 29"})

	cases := []struct {
		name           string
		headerContains string
		openedContains string
	}{
		{"pending thought", "Thinking: Analyzing", "pending reasoning detail"},
		{"edit", "← Edit main.go", "line 29"},
		{"shell", "$ go test ./...", "out 00"},
		{"plan", "# Migration plan", "step 29"},
	}

	focused := base
	for _, tc := range cases {
		focused = focused.FocusExpandable(1)
		focusedView := focused.View(0)
		if focusedView == baseView {
			t.Fatalf("%s: expected focused view to differ from unfocused view", tc.name)
		}
		headerRow := rowOf(t, focused, tc.headerContains)
		baseRows := strings.Split(baseView, "\n")
		focusedRows := strings.Split(focusedView, "\n")
		if focusedRows[headerRow] == baseRows[headerRow] {
			t.Fatalf("%s: expected header row %d to show focus styling\nunfocused: %q\nfocused:   %q", tc.name, headerRow, baseRows[headerRow], focusedRows[headerRow])
		}

		opened := focused.ToggleFocused()
		assertShows(t, plain(opened), []string{tc.openedContains}, nil)
		closed := opened.ToggleFocused()
		assertShows(t, plain(closed), nil, []string{tc.openedContains})
	}
}

func TestAnsweredQuestionShowsAttachmentsInTranscript(t *testing.T) {
	t.Parallel()
	reqID := domain.RuntimeRequestID("req_att")
	att1 := domain.ChatAttachment{ID: domain.NewAttachmentID(), Kind: domain.AttachmentKindFile, Name: "stack.txt"}
	att2 := domain.ChatAttachment{ID: domain.NewAttachmentID(), Kind: domain.AttachmentKindImage, Name: "ui.png"}
	questions := []domain.UserInputQuestion{
		{ID: "q1", Header: "Logs", Question: "Share logs?"},
		{ID: "q2", Header: "Screenshot", Question: "Share screenshot?"},
	}
	m := show(domain.ThreadProjection{
		RuntimeRequests: []domain.RuntimeRequest{{
			ID:                reqID,
			Kind:              domain.RequestKindUserInput,
			Status:            domain.RuntimeRequestResolved,
			Questions:         questions,
			Answers:           domain.UserInputAnswers{"q1": "crashed on boot"},
			Attachments:       []domain.ChatAttachment{att1, att2},
			AnswerAttachments: map[string][]string{"q1": {att1.ID}, "q2": {att2.ID}},
		}},
		TurnItems: []domain.TurnItem{
			item("q_att", domain.TurnItemUserInputRequest, func(it *domain.TurnItem) {
				it.RequestID = &reqID
				it.Questions = questions
			}),
		},
	}, 100, 24)
	view := plain(m.FocusExpandable(1).ToggleFocused())
	assertShows(t, view, []string{
		"Answered: Share logs?",
		"Logs: crashed on boot [Attached: stack.txt]",
		"Screenshot: [Attached: ui.png]",
	}, []string{"Question dismissed"})
}

func TestFocusExpandableCyclesOffScreenBlocksAndScrollsHeaderIntoView(t *testing.T) {
	t.Parallel()
	var entries []transcript.Entry
	entries = append(entries, transcript.Entry{
		Key:   "tool_top",
		Block: transcript.Tool{Call: transcript.Call{Icon: "→", Label: "Read top.go", Output: "top output", State: transcript.Done}},
	})
	for i := range 12 {
		entries = append(entries, transcript.Entry{
			Key:   fmt.Sprintf("reply_%d", i),
			Block: transcript.Reply{Text: fmt.Sprintf("spacer reply %02d", i)},
		})
	}
	entries = append(entries, transcript.Entry{
		Key:   "tool_bottom",
		Block: transcript.Tool{Call: transcript.Call{Icon: "→", Label: "Read bottom.go", Output: "bottom output", State: transcript.Done}},
	})

	m := transcript.New(ui.Dark()).SetSize(80, 8).Show("thr", entries)
	assertShows(t, plain(m), []string{"Read bottom.go"}, []string{"Read top.go"})

	m = m.FocusExpandable(1)
	assertShows(t, plain(m), []string{"Read top.go"}, []string{"Read bottom.go"})
	entry, ok := m.FocusedEntry()
	if !ok || entry.Key != "tool_top" {
		t.Fatalf("FocusedEntry() = (%q, %v), want (tool_top, true)", entry.Key, ok)
	}

	m = m.FocusExpandable(1)
	assertShows(t, plain(m), []string{"Read bottom.go"}, []string{"Read top.go"})
	entry, ok = m.FocusedEntry()
	if !ok || entry.Key != "tool_bottom" {
		t.Fatalf("FocusedEntry() = (%q, %v), want (tool_bottom, true)", entry.Key, ok)
	}

	m = m.FocusExpandable(-1)
	assertShows(t, plain(m), []string{"Read top.go"}, []string{"Read bottom.go"})
}

func TestToggleFocusedAutoScrollsExpandedBlockWhileKeepingHeaderVisible(t *testing.T) {
	t.Parallel()
	shortBody := strings.Join([]string{"detail 1", "detail 2", "detail 3"}, "\n")
	var tallLines []string
	for i := range 20 {
		tallLines = append(tallLines, fmt.Sprintf("tall line %02d", i))
	}
	entries := []transcript.Entry{
		{Key: "r1", Block: transcript.Reply{Text: "intro 1"}},
		{Key: "r2", Block: transcript.Reply{Text: "intro 2"}},
		{Key: "r3", Block: transcript.Reply{Text: "intro 3"}},
		{Key: "short_tool", Block: transcript.Tool{Call: transcript.Call{Icon: "→", Label: "Read short.go", Output: shortBody, State: transcript.Done}}},
		{Key: "r4", Block: transcript.Reply{Text: "outro 1"}},
		{Key: "tall_tool", Block: transcript.Tool{Call: transcript.Call{Icon: "→", Label: "Read tall.go", Output: strings.Join(tallLines, "\n"), State: transcript.Done}}},
		{Key: "r5", Block: transcript.Reply{Text: "outro 2"}},
	}

	m := transcript.New(ui.Dark()).SetSize(80, 8).Show("thr", entries).Top()
	m = m.FocusExpandable(1)
	m = m.ToggleFocused()
	assertShows(t, plain(m), []string{"- → Read short.go", "detail 1", "detail 3"}, nil)

	m = m.FocusExpandable(1)
	m = m.ToggleFocused()
	view := plain(m)
	assertShows(t, view, []string{"- → Read tall.go", "tall line 00"}, nil)
	rows := strings.Split(view, "\n")
	if !strings.Contains(rows[0], "Read tall.go") {
		t.Fatalf("expected tall block header to stay clamped at top row, got:\n%s", view)
	}
}

func TestClickTruncationNoticeRowEmitsOpenBlock(t *testing.T) {
	t.Parallel()
	var shellLines, toolLines, editLines []string
	for i := range 420 {
		shellLines = append(shellLines, fmt.Sprintf("shell line %03d", i))
		toolLines = append(toolLines, fmt.Sprintf("tool line %03d", i))
		editLines = append(editLines, fmt.Sprintf("edit line %03d", i))
	}

	t.Run("shell", func(t *testing.T) {
		t.Parallel()
		entries := []transcript.Entry{{
			Key:   "sh1",
			Block: transcript.Shell{Command: "make test", Output: strings.Join(shellLines, "\n"), State: transcript.Done},
		}}
		m := transcript.New(ui.Dark()).SetSize(90, 20).Show("thr", entries)
		m = m.FocusExpandable(1).ToggleFocused()
		view := plain(m)
		assertShows(t, view, []string{"earlier lines · click or alt+i to view"}, []string{"shell line 000"})

		_, action := m.Click(rowOf(t, m, "earlier lines"))
		openBlock, ok := action.(transcript.OpenBlock)
		if !ok || openBlock.Entry.Key != "sh1" {
			t.Fatalf("expected OpenBlock for sh1, got %#v", action)
		}
		_, _, fullText, ok := transcript.BlockText(openBlock.Entry.Block)
		if !ok || !strings.Contains(fullText, "shell line 000") || !strings.Contains(fullText, "shell line 419") {
			t.Fatalf("expected full unsliced shell text, got ok=%v len=%d", ok, len(fullText))
		}

		collapsed, action := m.Click(rowOf(t, m, "$ make test"))
		if action != nil {
			t.Fatalf("clicking header should collapse without emitting action, got %#v", action)
		}
		assertShows(t, plain(collapsed), []string{"+ $ make test"}, []string{"click or alt+i to view"})
	})

	t.Run("tool", func(t *testing.T) {
		t.Parallel()
		entries := []transcript.Entry{{
			Key:   "tl1",
			Block: transcript.Tool{Call: transcript.Call{Icon: "→", Label: "Read big.log", Output: strings.Join(toolLines, "\n"), State: transcript.Done}},
		}}
		m := transcript.New(ui.Dark()).SetSize(90, 20).Show("thr", entries)
		m = m.FocusExpandable(1).ToggleFocused()
		assertShows(t, plain(m), []string{"earlier lines · click or alt+i to view"}, []string{"tool line 000"})

		_, action := m.Click(rowOf(t, m, "earlier lines"))
		openBlock, ok := action.(transcript.OpenBlock)
		if !ok || openBlock.Entry.Key != "tl1" {
			t.Fatalf("expected OpenBlock for tl1, got %#v", action)
		}
	})

	t.Run("edit", func(t *testing.T) {
		t.Parallel()
		entries := []transcript.Entry{{
			Key: "ed1",
			Block: transcript.Edit{
				Verb:  "Edit",
				Paths: []string{"big.go"},
				Edits: []domain.TextEdit{{Path: "big.go", Old: "old\n", New: strings.Join(editLines, "\n") + "\n"}},
				State: transcript.Done,
			},
		}}
		m := transcript.New(ui.Dark()).SetSize(90, 20).Show("thr", entries)
		m = m.FocusExpandable(1).ToggleFocused().Bottom()
		assertShows(t, plain(m), []string{"more lines · click or alt+i to view"}, nil)

		_, action := m.Click(rowOf(t, m, "more lines"))
		openBlock, ok := action.(transcript.OpenBlock)
		if !ok || openBlock.Entry.Key != "ed1" {
			t.Fatalf("expected OpenBlock for ed1, got %#v", action)
		}
	})
}

func TestToolCallVisibilityModesAndExploredGrouping(t *testing.T) {
	t.Parallel()
	exitOne := 1
	proj := domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr"},
		TurnItems: []domain.TurnItem{
			item("u1", domain.TurnItemUserMessage, func(it *domain.TurnItem) { it.Text = "Fix the build" }),
			item("th1", domain.TurnItemReasoning, func(it *domain.TurnItem) { it.Text = "Check failing tests first" }),
			item("r_done_1", domain.TurnItemFileRead, func(it *domain.TurnItem) { it.FileName = "/repo/a.go" }),
			item("s_done_1", domain.TurnItemFileSearch, func(it *domain.TurnItem) { it.ToolName, it.Pattern = "Grep", "alpha" }),
			item("c_done", domain.TurnItemCommandExecution, func(it *domain.TurnItem) { it.Command = "go vet ./..." }),
			item("r_done_2", domain.TurnItemFileRead, func(it *domain.TurnItem) { it.FileName = "/repo/b.go" }),
			item("r_fail", domain.TurnItemFileRead, func(it *domain.TurnItem) {
				it.FileName = "/repo/secret.go"
				it.Status = domain.TurnItemStatusFailed
				it.Output = "permission denied"
			}),
			item("s_pending", domain.TurnItemFileSearch, func(it *domain.TurnItem) {
				it.ToolName, it.Pattern = "Grep", "beta"
				it.Status = domain.TurnItemStatusRunning
			}),
			item("c_fail", domain.TurnItemCommandExecution, func(it *domain.TurnItem) {
				it.Command = "go test ./..."
				it.ExitCode = &exitOne
			}),
			item("c_stopped", domain.TurnItemCommandExecution, func(it *domain.TurnItem) {
				it.Command = "sleep 30"
				it.Status = domain.TurnItemStatusInterrupted
			}),
			item("e_done", domain.TurnItemFileChange, func(it *domain.TurnItem) { it.FileName = "/repo/clean.go" }),
			item("e_fail", domain.TurnItemFileChange, func(it *domain.TurnItem) {
				it.FileName = "/repo/broken.go"
				it.Status = domain.TurnItemStatusFailed
			}),
			item("dyn_done", domain.TurnItemDynamicTool, func(it *domain.TurnItem) { it.ToolName = "fetch_ok" }),
			item("dyn_pending", domain.TurnItemDynamicTool, func(it *domain.TurnItem) {
				it.ToolName = "fetch_live"
				it.Status = domain.TurnItemStatusPending
			}),
			item("p1", domain.TurnItemProposedPlan, func(it *domain.TurnItem) { it.Markdown = "Ship the fix" }),
			item("err1", domain.TurnItemError, func(it *domain.TurnItem) { it.Text = "provider hiccup" }),
			item("a1", domain.TurnItemAssistantMessage, func(it *domain.TurnItem) { it.Text = "All done." }),
		},
	}

	renderMode := func(mode string) string {
		src := sourceOf(proj)
		src.ToolCallVisibility = mode
		m := transcript.New(ui.Dark()).SetSize(100, 80).Show("thr", transcript.Build(src)).ToggleAll()
		return plain(m)
	}

	assertShows(t, renderMode(config.ToolCallVisibilityShowAll), []string{
		"Fix the build",
		"Thought: Check failing tests first",
		"Read a.go",
		`Grep "alpha"`,
		"$ go vet ./...",
		"Read b.go",
		"Read secret.go",
		`Grep "beta"`,
		"$ go test ./...",
		"$ sleep 30",
		"Edit clean.go",
		"Edit broken.go",
		"fetch_ok",
		"fetch_live",
		"Ship the fix",
		"provider hiccup",
		"All done.",
	}, nil)

	assertShows(t, renderMode(config.ToolCallVisibilityHideSuccessful), []string{
		"Fix the build",
		"Thought: Check failing tests first",
		"Exploring: 1 read, 1 search",
		"Read secret.go",
		`Grep "beta"`,
		"$ go test ./...",
		"$ sleep 30",
		"Edit broken.go",
		"fetch_live",
		"Ship the fix",
		"provider hiccup",
		"All done.",
	}, []string{
		"Read a.go",
		`Grep "alpha"`,
		"$ go vet ./...",
		"Read b.go",
		"Edit clean.go",
		"fetch_ok",
	})

	assertShows(t, renderMode(config.ToolCallVisibilityHideAll), []string{
		"Fix the build",
		"Thought: Check failing tests first",
		"Exploring: 1 read, 1 search",
		"Read secret.go",
		`Grep "beta"`,
		"$ go test ./...",
		"Edit broken.go",
		"fetch_live",
		"Ship the fix",
		"provider hiccup",
		"All done.",
	}, []string{
		"Read a.go",
		`Grep "alpha"`,
		"$ go vet ./...",
		"Read b.go",
		"$ sleep 30",
		"Edit clean.go",
		"fetch_ok",
	})

	assertShows(t, renderMode(config.ToolCallVisibilityZen), []string{
		"Fix the build",
		"Exploring: 1 read, 1 search",
		"Read secret.go",
		`Grep "beta"`,
		"$ go test ./...",
		"Edit broken.go",
		"fetch_live",
		"Ship the fix",
		"provider hiccup",
		"All done.",
	}, []string{
		"Thought:",
		"Check failing tests first",
		"Read a.go",
		`Grep "alpha"`,
		"$ go vet ./...",
		"Read b.go",
		"$ sleep 30",
		"Edit clean.go",
		"fetch_ok",
	})

	completedProj := domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr"},
		Runs:   []domain.Run{{ID: runID, Ordinal: 1, Status: domain.RunStatusCompleted}},
		TurnItems: []domain.TurnItem{
			item("u1", domain.TurnItemUserMessage, func(it *domain.TurnItem) { it.Text = "Fix the build" }),
			item("th1", domain.TurnItemReasoning, func(it *domain.TurnItem) { it.Text = "Check failing tests first" }),
			item("r_done_1", domain.TurnItemFileRead, func(it *domain.TurnItem) { it.FileName = "/repo/a.go" }),
			item("s_done_1", domain.TurnItemFileSearch, func(it *domain.TurnItem) { it.ToolName, it.Pattern = "Grep", "alpha" }),
			item("c_done", domain.TurnItemCommandExecution, func(it *domain.TurnItem) { it.Command = "go vet ./..." }),
			item("c_stopped", domain.TurnItemCommandExecution, func(it *domain.TurnItem) {
				it.Command = "sleep 30"
				it.Status = domain.TurnItemStatusInterrupted
			}),
			item("c_fail", domain.TurnItemCommandExecution, func(it *domain.TurnItem) {
				it.Command = "go test ./..."
				it.ExitCode = &exitOne
			}),
			item("e_done", domain.TurnItemFileChange, func(it *domain.TurnItem) { it.FileName = "/repo/clean.go" }),
			item("a1", domain.TurnItemAssistantMessage, func(it *domain.TurnItem) { it.Text = "All done." }),
		},
	}
	renderCompleted := func(mode string) string {
		src := sourceOf(completedProj)
		src.ToolCallVisibility = mode
		m := transcript.New(ui.Dark()).SetSize(100, 80).Show("thr", transcript.Build(src))
		return plain(m)
	}
	assertShows(t, renderCompleted(config.ToolCallVisibilityShowAll), []string{"All done."}, []string{"tools hidden", "tool hidden"})
	assertShows(t, renderCompleted(config.ToolCallVisibilityHideSuccessful), []string{"$ go test ./...", "$ sleep 30", "4 tools hidden"}, []string{"$ go vet ./..."})
	assertShows(t, renderCompleted(config.ToolCallVisibilityHideAll), []string{"$ go test ./...", "5 tools hidden"}, []string{"$ go vet ./...", "$ sleep 30"})
	assertShows(t, renderCompleted(config.ToolCallVisibilityZen), []string{"$ go test ./...", "5 tools hidden"}, []string{"Thought:", "$ go vet ./...", "$ sleep 30"})
}

func TestToolCallVisibilitySyncParity(t *testing.T) {
	t.Parallel()
	proj := domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr"},
		Runs:   []domain.Run{{ID: runID, Ordinal: 1, Status: domain.RunStatusRunning}},
		TurnItems: []domain.TurnItem{
			item("u1", domain.TurnItemUserMessage, func(it *domain.TurnItem) { it.Text = "Run checks" }),
			item("th1", domain.TurnItemReasoning, func(it *domain.TurnItem) { it.Text = "Running suite" }),
			item("c1", domain.TurnItemCommandExecution, func(it *domain.TurnItem) {
				it.Command = "go test ./..."
				it.Status = domain.TurnItemStatusRunning
			}),
		},
	}

	srcFor := func(p domain.ThreadProjection, mode string, hint transcript.SyncHint) transcript.Source {
		src := sourceOf(p)
		src.ToolCallVisibility = mode
		src.Hint = hint
		return src
	}

	m := transcript.New(ui.Dark()).SetSize(80, 30).Sync(srcFor(proj, config.ToolCallVisibilityShowAll, transcript.SyncHintFull))
	assertShows(t, plain(m), []string{"Run checks", "Running suite", "$ go test ./..."}, nil)

	m = m.Sync(srcFor(proj, config.ToolCallVisibilityHideSuccessful, transcript.SyncHintFull))
	assertShows(t, plain(m), []string{"$ go test ./..."}, nil)

	proj.TurnItems[2].Status = domain.TurnItemStatusCompleted
	m = m.Sync(srcFor(proj, config.ToolCallVisibilityHideSuccessful, transcript.SyncHintTailMutate))
	rebuilt := transcript.New(ui.Dark()).SetSize(80, 30).Rebuild(srcFor(proj, config.ToolCallVisibilityHideSuccessful, transcript.SyncHintFull))
	if plain(m) != plain(rebuilt) {
		t.Fatalf("incremental Sync after completing shell diverged from Rebuild:\nSync:\n%s\nRebuild:\n%s", plain(m), plain(rebuilt))
	}
	assertShows(t, plain(m), []string{"Run checks", "Running suite"}, []string{"$ go test ./..."})

	proj.TurnItems = append(proj.TurnItems, item("c2", domain.TurnItemCommandExecution, func(it *domain.TurnItem) {
		it.Command = "go vet ./..."
		it.Status = domain.TurnItemStatusCompleted
	}))
	m = m.Sync(srcFor(proj, config.ToolCallVisibilityHideSuccessful, transcript.SyncHintTailAppend))
	rebuilt = transcript.New(ui.Dark()).SetSize(80, 30).Rebuild(srcFor(proj, config.ToolCallVisibilityHideSuccessful, transcript.SyncHintFull))
	if plain(m) != plain(rebuilt) {
		t.Fatalf("incremental Sync after appending completed shell diverged from Rebuild:\nSync:\n%s\nRebuild:\n%s", plain(m), plain(rebuilt))
	}

	m = m.Sync(srcFor(proj, config.ToolCallVisibilityZen, transcript.SyncHintFull))
	assertShows(t, plain(m), []string{"Run checks"}, []string{"Running suite", "$ go test ./...", "$ go vet ./..."})

	proj.TurnItems = append(proj.TurnItems, item("c3", domain.TurnItemCommandExecution, func(it *domain.TurnItem) {
		it.Command = "golangci-lint run"
		it.Status = domain.TurnItemStatusRunning
	}))
	m = m.Sync(srcFor(proj, config.ToolCallVisibilityZen, transcript.SyncHintTailAppend))
	rebuilt = transcript.New(ui.Dark()).SetSize(80, 30).Rebuild(srcFor(proj, config.ToolCallVisibilityZen, transcript.SyncHintFull))
	if plain(m) != plain(rebuilt) {
		t.Fatalf("incremental Sync after appending pending shell in zen diverged from Rebuild:\nSync:\n%s\nRebuild:\n%s", plain(m), plain(rebuilt))
	}
	assertShows(t, plain(m), []string{"$ golangci-lint run"}, []string{"Running suite", "$ go test ./...", "$ go vet ./..."})

	exitOne := 1
	proj.TurnItems[4].Status = domain.TurnItemStatusCompleted
	proj.TurnItems[4].ExitCode = &exitOne
	m = m.Sync(srcFor(proj, config.ToolCallVisibilityZen, transcript.SyncHintTailMutate))
	rebuilt = transcript.New(ui.Dark()).SetSize(80, 30).Rebuild(srcFor(proj, config.ToolCallVisibilityZen, transcript.SyncHintFull))
	if plain(m) != plain(rebuilt) {
		t.Fatalf("incremental Sync after failing shell in zen diverged from Rebuild:\nSync:\n%s\nRebuild:\n%s", plain(m), plain(rebuilt))
	}
	assertShows(t, plain(m), []string{"$ golangci-lint run"}, nil)

	proj.Runs[0].Status = domain.RunStatusCompleted
	m = m.Sync(srcFor(proj, config.ToolCallVisibilityZen, transcript.SyncHintFull))
	rebuilt = transcript.New(ui.Dark()).SetSize(80, 30).Rebuild(srcFor(proj, config.ToolCallVisibilityZen, transcript.SyncHintFull))
	if plain(m) != plain(rebuilt) {
		t.Fatalf("Sync after run completion in zen diverged from Rebuild:\nSync:\n%s\nRebuild:\n%s", plain(m), plain(rebuilt))
	}
	assertShows(t, plain(m), []string{"$ golangci-lint run", "2 tools hidden"}, []string{"Running suite", "$ go test ./...", "$ go vet ./..."})

	m = m.Sync(srcFor(proj, config.ToolCallVisibilityHideAll, transcript.SyncHintFull))
	assertShows(t, plain(m), []string{"Running suite", "$ golangci-lint run", "2 tools hidden"}, []string{"$ go test ./...", "$ go vet ./..."})

	m = m.Sync(srcFor(proj, config.ToolCallVisibilityShowAll, transcript.SyncHintFull))
	assertShows(t, plain(m), []string{"Run checks", "Running suite", "$ go test ./...", "$ go vet ./...", "$ golangci-lint run"}, []string{"tools hidden"})
}

func TestOverflowRolloverHandoffTitleIncludesTokenCap(t *testing.T) {
	t.Parallel()
	m := show(domain.ThreadProjection{
		TurnItems: []domain.TurnItem{
			item("h_overflow", domain.TurnItemHandoff, func(it *domain.TurnItem) {
				it.HandoffStrategy = domain.HandoffFullThreadSummary
				it.Reason = domain.HandoffReasonContextOverflow
				it.HandoffTokenCap = 4000
				it.Summary = "Summarized earlier turns."
			}),
		},
	}, 100, 24)
	view := plain(m)
	assertShows(t, view, []string{
		"Context overflow rollover (summarized to 4,000-token cap)",
	}, []string{"Context handed off"})
}

func TestStreamingShellIncrementalWrapParity(t *testing.T) {
	t.Parallel()

	makeProj := func(output string, status domain.TurnItemStatus, exitCode *int) domain.ThreadProjection {
		id := domain.RunID("run-sh")
		att := domain.RunAttemptID("att-sh")
		return domain.ThreadProjection{
			Thread:   domain.AppThread{ID: "thr-sh"},
			Runs:     []domain.Run{{ID: id, Ordinal: 1, ActiveAttemptID: &att, Status: domain.RunStatusRunning}},
			Attempts: []domain.RunAttempt{{ID: att, RunID: id}},
			TurnItems: []domain.TurnItem{
				{ID: "u1", RunID: &id, Type: domain.TurnItemUserMessage, Text: "Run tests"},
				{
					ID:       "sh1",
					RunID:    &id,
					Type:     domain.TurnItemCommandExecution,
					Command:  "go test -v ./...",
					Output:   output,
					Status:   status,
					ExitCode: exitCode,
				},
			},
		}
	}

	assertMatchesFresh := func(t *testing.T, label string, m transcript.Model, p domain.ThreadProjection, width, height int, open bool, palette ui.Palette) {
		t.Helper()
		fresh := transcript.New(palette).SetSize(width, height).Show(p.Thread.ID, build(p))
		if open {
			fresh = fresh.FocusExpandable(1).ToggleFocused()
		}
		if m.View(0) != fresh.View(0) {
			t.Fatalf("%s: incremental view diverged from fresh Show:\n--- incremental ---\n%s\n--- fresh ---\n%s", label, plain(m), plain(fresh))
		}
	}

	chunks := []struct {
		name     string
		output   string
		status   domain.TurnItemStatus
		exitCode *int
	}{
		{name: "ansi_only_start", output: "\x1b[32m", status: domain.TurnItemStatusRunning},
		{name: "ansi_completed_plain", output: "\x1b[32mstarting\x1b[0m", status: domain.TurnItemStatusRunning},
		{name: "trailing_newline_trim", output: "\x1b[32mstarting\x1b[0m\n", status: domain.TurnItemStatusRunning},
		{name: "double_trailing_newline", output: "\x1b[32mstarting\x1b[0m\n\n", status: domain.TurnItemStatusRunning},
		{name: "crlf_partial_cr", output: "\x1b[32mstarting\x1b[0m\n\nline with \ttab\r", status: domain.TurnItemStatusRunning},
		{name: "crlf_completed", output: "\x1b[32mstarting\x1b[0m\n\nline with \ttab\r\nsecond\r\n", status: domain.TurnItemStatusRunning},
		{name: "split_ansi_start", output: "\x1b[32mstarting\x1b[0m\n\nline with \ttab\r\nsecond\r\n\x1b[3", status: domain.TurnItemStatusRunning},
		{name: "split_ansi_end", output: "\x1b[32mstarting\x1b[0m\n\nline with \ttab\r\nsecond\r\n\x1b[31mred error\x1b[0m\n", status: domain.TurnItemStatusRunning},
		{
			name:   "long_wrapped_line_part1",
			output: "\x1b[32mstarting\x1b[0m\n\nline with \ttab\r\nsecond\r\n\x1b[31mred error\x1b[0m\n    " + strings.Repeat("alpha ", 12),
			status: domain.TurnItemStatusRunning,
		},
		{
			name:   "long_wrapped_line_part2",
			output: "\x1b[32mstarting\x1b[0m\n\nline with \ttab\r\nsecond\r\n\x1b[31mred error\x1b[0m\n    " + strings.Repeat("alpha ", 24) + "\n",
			status: domain.TurnItemStatusRunning,
		},
	}

	var bulk strings.Builder
	bulk.WriteString(chunks[len(chunks)-1].output)
	for i := range 430 {
		fmt.Fprintf(&bulk, "\x1b[36m[%03d]\x1b[0m\t%s\r\n", i, strings.Repeat("word ", (i%5)+1))
		if i == 15 || i == 429 {
			chunks = append(chunks, struct {
				name     string
				output   string
				status   domain.TurnItemStatus
				exitCode *int
			}{
				name:   fmt.Sprintf("stream_%d_lines", i+1),
				output: bulk.String(),
				status: domain.TurnItemStatusRunning,
			})
		}
	}

	exitFail := 2
	chunks = append(chunks,
		struct {
			name     string
			output   string
			status   domain.TurnItemStatus
			exitCode *int
		}{
			name:     "non_prefix_rewrite",
			output:   "\x1b[33mrewritten output\x1b[0m\nline 2\nline 3\n",
			status:   domain.TurnItemStatusRunning,
			exitCode: nil,
		},
		struct {
			name     string
			output   string
			status   domain.TurnItemStatus
			exitCode *int
		}{
			name:     "append_after_rewrite_and_exit",
			output:   "\x1b[33mrewritten output\x1b[0m\nline 2\nline 3\nfinal line\n",
			status:   domain.TurnItemStatusCompleted,
			exitCode: &exitFail,
		},
	)

	width, height := 64, 24
	palette := ui.Dark()
	firstProj := makeProj("", domain.TurnItemStatusRunning, nil)
	m := transcript.New(palette).SetSize(width, height).Sync(sourceOf(firstProj))

	for _, step := range chunks {
		p := makeProj(step.output, step.status, step.exitCode)
		src := sourceOf(p)
		src.Hint = transcript.SyncHintTailMutate
		m = m.Sync(src)
		assertMatchesFresh(t, step.name, m, p, width, height, false, palette)
	}

	last := chunks[len(chunks)-1]
	lastProj := makeProj(last.output, last.status, last.exitCode)

	resizedWidth := 48
	m = m.SetSize(resizedWidth, height)
	assertMatchesFresh(t, "after_resize", m, lastProj, resizedWidth, height, false, palette)

	light := ui.Light()
	m = m.SetPalette(light)
	assertMatchesFresh(t, "after_palette", m, lastProj, resizedWidth, height, false, light)
}

func TestStreamingShellToggleAndOpenBlockFullOutput(t *testing.T) {
	t.Parallel()

	id := domain.RunID("run-toggle")
	att := domain.RunAttemptID("att-toggle")
	makeProj := func(output string) domain.ThreadProjection {
		return domain.ThreadProjection{
			Thread:   domain.AppThread{ID: "thr-toggle"},
			Runs:     []domain.Run{{ID: id, Ordinal: 1, ActiveAttemptID: &att, Status: domain.RunStatusRunning}},
			Attempts: []domain.RunAttempt{{ID: att, RunID: id}},
			TurnItems: []domain.TurnItem{
				{ID: "sh1", RunID: &id, Type: domain.TurnItemCommandExecution, Command: "make test", Output: output, Status: domain.TurnItemStatusRunning},
			},
		}
	}

	var out strings.Builder
	for i := range 5 {
		fmt.Fprintf(&out, "\x1b[32mline %03d\x1b[0m\n", i)
	}
	m := transcript.New(ui.Dark()).SetSize(90, 24).Sync(sourceOf(makeProj(out.String())))

	for i := 5; i < 450; i++ {
		fmt.Fprintf(&out, "\x1b[32mline %03d\x1b[0m\n", i)
		if (i+1)%25 == 0 {
			src := sourceOf(makeProj(out.String()))
			src.Hint = transcript.SyncHintTailMutate
			m = m.Sync(src)
		}
	}

	assertShows(t, plain(m), []string{"(440 earlier lines)", "line 449"}, []string{"line 000", "click or alt+i to view"})

	m = m.FocusExpandable(1).ToggleFocused()
	openView := plain(m)
	assertShows(t, openView, []string{"(50 earlier lines · click or alt+i to view)"}, []string{"line 000"})

	freshOpen := transcript.New(ui.Dark()).SetSize(90, 24).Show("thr-toggle", build(makeProj(out.String()))).FocusExpandable(1).ToggleFocused()
	if m.View(0) != freshOpen.View(0) {
		t.Fatalf("toggled open view diverged from fresh Show:\n--- streamed ---\n%s\n--- fresh ---\n%s", openView, plain(freshOpen))
	}

	_, action := m.Click(rowOf(t, m, "earlier lines"))
	openBlock, ok := action.(transcript.OpenBlock)
	if !ok || openBlock.Entry.Key != "sh1" {
		t.Fatalf("expected OpenBlock for sh1, got %#v", action)
	}
	_, _, fullText, ok := transcript.BlockText(openBlock.Entry.Block)
	if !ok || !strings.Contains(fullText, "line 000") || !strings.Contains(fullText, "line 449") {
		t.Fatalf("expected full unsliced output from BlockText, got ok=%v len=%d", ok, len(fullText))
	}

	for i := 450; i < 460; i++ {
		fmt.Fprintf(&out, "\x1b[32mline %03d\x1b[0m\n", i)
	}
	src := sourceOf(makeProj(out.String()))
	src.Hint = transcript.SyncHintTailMutate
	m = m.Sync(src)
	m = m.Top()
	assertShows(t, plain(m), []string{"(60 earlier lines · click or alt+i to view)"}, []string{"line 000"})

	collapsed, action := m.Click(rowOf(t, m, "$ make test"))
	if action != nil {
		t.Fatalf("clicking header should collapse without emitting action, got %#v", action)
	}
	assertShows(t, plain(collapsed), []string{"+ $ make test", "(450 earlier lines)"}, []string{"click or alt+i to view"})
}

func TestStreamingShellIncrementalDoesNotRewrapPrefix(t *testing.T) {
	ansiLine := func(i int) string {
		return fmt.Sprintf("\x1b[32mPASS\x1b[0m\tpkg/service/%04d\t0.%03ds\toutput line %d\n", i, i%1000, i)
	}
	makeSrc := func(output string, hint transcript.SyncHint) transcript.Source {
		id := domain.RunID("run-reg")
		att := domain.RunAttemptID("att-reg")
		p := domain.ThreadProjection{
			Thread:   domain.AppThread{ID: "thr-reg"},
			Runs:     []domain.Run{{ID: id, Ordinal: 1, ActiveAttemptID: &att, Status: domain.RunStatusRunning}},
			Attempts: []domain.RunAttempt{{ID: att, RunID: id}},
			TurnItems: []domain.TurnItem{
				{ID: "sh1", RunID: &id, Type: domain.TurnItemCommandExecution, Command: "go test ./...", Output: output, Status: domain.TurnItemStatusRunning},
			},
		}
		src := sourceOf(p)
		src.Hint = hint
		return src
	}

	measureDeltaAllocs := func(baseLines int) float64 {
		var out strings.Builder
		for i := range baseLines {
			out.WriteString(ansiLine(i))
		}
		m := transcript.New(ui.Dark()).SetSize(100, 30).Sync(makeSrc(out.String(), transcript.SyncHintFull))
		deltas := make([]transcript.Source, 16)
		for i := range deltas {
			out.WriteString(ansiLine(baseLines + i))
			deltas[i] = makeSrc(out.String(), transcript.SyncHintTailMutate)
		}
		idx := 0
		return testing.AllocsPerRun(5, func() {
			m = m.Sync(deltas[idx])
			idx++
		})
	}

	allocsSmall := measureDeltaAllocs(100)
	allocsLarge := measureDeltaAllocs(2500)
	if allocsLarge > allocsSmall*2 {
		t.Fatalf("incremental tail update appears to re-wrap full prefix: allocs at 100 lines = %.0f, at 2500 lines = %.0f", allocsSmall, allocsLarge)
	}

	measureToggleAllocs := func(baseLines int) float64 {
		var out strings.Builder
		for i := range baseLines {
			out.WriteString(ansiLine(i))
		}
		m := transcript.New(ui.Dark()).SetSize(100, 30).Sync(makeSrc(out.String(), transcript.SyncHintFull)).FocusExpandable(1)
		return testing.AllocsPerRun(4, func() {
			m = m.ToggleFocused()
		})
	}

	toggleSmall := measureToggleAllocs(500)
	toggleLarge := measureToggleAllocs(3000)
	if toggleLarge > toggleSmall*2 {
		t.Fatalf("toggling shell block appears to re-wrap full output: allocs at 500 lines = %.0f, at 3000 lines = %.0f", toggleSmall, toggleLarge)
	}
}

func TestTurnItemErrorStripsInternalOrchestratorPrefix(t *testing.T) {
	t.Parallel()
	m := show(domain.ThreadProjection{TurnItems: []domain.TurnItem{
		item("err_1", domain.TurnItemError, func(it *domain.TurnItem) {
			it.Status = domain.TurnItemStatusFailed
			it.Failure = &domain.ProviderFailure{
				Class:   domain.FailureClassProviderError,
				Message: `orchestrator: workspace folder is unreachable: "/moved/app" is missing`,
			}
		}),
	}}, 100, 20)

	view := plain(m)
	assertShows(t, view, []string{`"/moved/app" is missing`}, []string{"orchestrator:"})
}

func TestUsageLimitFailureShowsWhenTheThreadResumes(t *testing.T) {
	t.Parallel()
	completed := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	resetAt := completed.Add(time.Hour)
	p := domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr"},
		Runs:   []domain.Run{{ID: runID, Ordinal: 1, Status: domain.RunStatusFailed, CompletedAt: &completed}},
		TurnItems: []domain.TurnItem{item("err_1", domain.TurnItemError, func(it *domain.TurnItem) {
			it.Failure = &domain.ProviderFailure{Class: domain.FailureClassUsageLimit, Message: "usage limit reached", ResetAt: &resetAt}
		})},
	}
	source := sourceOf(p)
	source.Now = completed
	m := transcript.New(ui.Dark()).SetSize(100, 20).Sync(source)
	when := resetAt.Local().Format("Jan 2 15:04")
	assertShows(t, plain(m), []string{"Auto-resumes at " + when}, []string{"Resets at"})

	source.Projection.Runs = []domain.Run{p.Runs[0]}
	source.Projection.Runs[0].UsageLimitRetryCancelled = true
	assertShows(t, plain(m.Sync(source)), []string{"Resets at " + when}, []string{"Auto-resumes at"})
}

func TestInlineFindHighlightsStepsWrapsAndAutoExpandsCollapsedBlocks(t *testing.T) {
	t.Parallel()
	var shellLines []string
	shellLines = append(shellLines, "early_shell_NEEDLE_hidden_in_collapsed_tail")
	for i := range 18 {
		shellLines = append(shellLines, fmt.Sprintf("shell log line %02d", i))
	}
	var planLines []string
	for i := range 20 {
		planLines = append(planLines, fmt.Sprintf("Plan detail line %02d", i))
	}
	planLines = append(planLines, "Deep plan NEEDLE marker")

	m := show(domain.ThreadProjection{TurnItems: []domain.TurnItem{
		item("reply_1", domain.TurnItemAssistantMessage, func(it *domain.TurnItem) {
			it.Text = "First reply mentions Needle once."
		}),
		item("tool_1", domain.TurnItemDynamicTool, func(it *domain.TurnItem) {
			it.ToolName = "inspect_env"
			it.Output = "collapsed tool output with NEEDLE inside"
		}),
		item("read_1", domain.TurnItemFileRead, func(it *domain.TurnItem) {
			it.FileName = "/repo/alpha.go"
		}),
		item("search_1", domain.TurnItemFileSearch, func(it *domain.TurnItem) {
			it.ToolName = "Grep"
			it.Pattern = "needle"
			it.FileResults = []domain.FileSearchResult{{FileName: "/repo/beta.go", Line: 9, Preview: "explored needle hit"}}
		}),
		item("shell_1", domain.TurnItemCommandExecution, func(it *domain.TurnItem) {
			it.Command = "go test ./..."
			it.Output = strings.Join(shellLines, "\n")
		}),
		item("plan_1", domain.TurnItemProposedPlan, func(it *domain.TurnItem) {
			it.Title = "Rollout"
			it.Markdown = strings.Join(planLines, "\n")
		}),
		item("sub_1", domain.TurnItemSubagent, func(it *domain.TurnItem) {
			it.Title = "Worker"
			it.Result = "subagent hidden needle result"
		}),
	}}, 90, 20)

	// Verify collapsed blocks are initially hidden.
	assertShows(t, plain(m), nil, []string{"collapsed tool output with NEEDLE inside", "early_shell_NEEDLE_hidden_in_collapsed_tail", "subagent hidden needle result"})

	m = m.OpenFind("needle")
	if !m.FindOpen() {
		t.Fatal("expected FindOpen() to be true")
	}
	q, cur, total := m.FindStatus()
	if q != "needle" || cur != 1 || total < 6 {
		t.Fatalf("FindStatus() = (%q, %d, %d), want query=needle, cur=1, total>=6", q, cur, total)
	}
	assertShows(t, plain(m), []string{fmt.Sprintf("1/%d", total), "prev", "next", "esc"}, nil)

	// Active match in Reply should be highlighted with ANSI styling distinct from plain text.
	rawView := m.View(0)
	if !strings.Contains(rawView, "\x1b[") {
		t.Fatal("expected ANSI highlight escape sequences in find view")
	}

	// Step through every match using Enter and verify wrap-around + auto-expand of collapsed blocks.
	seenTool := false
	seenShell := false
	seenPlan := false
	seenSubagent := false
	for step := 2; step <= total; step++ {
		var handled bool
		m, _, handled = m.HandleFindKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		if !handled {
			t.Fatalf("expected Enter to be handled at step %d", step)
		}
		_, cur, _ = m.FindStatus()
		if cur != step {
			t.Fatalf("after Enter, active = %d, want %d", cur, step)
		}
		screen := plain(m)
		if strings.Contains(screen, "collapsed tool output with NEEDLE inside") {
			seenTool = true
		}
		if strings.Contains(screen, "early_shell_NEEDLE_hidden_in_collapsed_tail") {
			seenShell = true
		}
		if strings.Contains(screen, "Deep plan NEEDLE marker") {
			seenPlan = true
		}
		if strings.Contains(screen, "subagent hidden needle result") {
			seenSubagent = true
		}
	}
	if !seenTool || !seenShell || !seenPlan || !seenSubagent {
		t.Fatalf("expected stepping to auto-expand collapsed blocks: tool=%v shell=%v plan=%v subagent=%v", seenTool, seenShell, seenPlan, seenSubagent)
	}

	// Next Enter wraps from last match back to 1/total.
	m, _, _ = m.HandleFindKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	if _, cur, _ = m.FindStatus(); cur != 1 {
		t.Fatalf("expected wrap-around to 1, got %d", cur)
	}

	// Shift+Enter wraps backward from 1 to total.
	m, _, _ = m.HandleFindKey(tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModShift})
	if _, cur, _ = m.FindStatus(); cur != total {
		t.Fatalf("expected Shift+Enter wrap-around to %d, got %d", total, cur)
	}

	// Tab switches to navigate mode where n/N step forward and backward.
	m, _, _ = m.HandleFindKey(tea.KeyPressMsg{Code: tea.KeyTab})
	if m.FindEditing() {
		t.Fatal("expected Tab to switch find bar to navigate mode")
	}
	m, _, handled := m.HandleFindKey(tea.KeyPressMsg{Code: 'n', Text: "n"})
	if !handled {
		t.Fatal("expected 'n' to be handled in navigate mode")
	}
	if _, cur, _ = m.FindStatus(); cur != 1 {
		t.Fatalf("expected 'n' to wrap to 1, got %d", cur)
	}
	m, _, handled = m.HandleFindKey(tea.KeyPressMsg{Code: 'N', Text: "N"})
	if !handled {
		t.Fatal("expected 'N' to be handled in navigate mode")
	}
	if _, cur, _ = m.FindStatus(); cur != total {
		t.Fatalf("expected 'N' to wrap back to %d, got %d", total, cur)
	}

	// Esc closes the find bar.
	m, _, _ = m.HandleFindKey(tea.KeyPressMsg{Code: tea.KeyEscape})
	if m.FindOpen() {
		t.Fatal("expected Esc to close find bar")
	}
}

func TestInlineFindRecomputesOnStreamingAndClearsOnThreadSwitch(t *testing.T) {
	t.Parallel()
	entries := []transcript.Entry{
		{Key: "r1", Block: transcript.Reply{Text: "initial signal alpha"}},
	}
	m := transcript.New(ui.Dark()).SetSize(80, 16).Show("thr_a", entries)
	m = m.OpenFind("signal")
	if _, cur, total := m.FindStatus(); cur != 1 || total != 1 {
		t.Fatalf("initial FindStatus = (%d, %d), want (1, 1)", cur, total)
	}

	// Streaming tail update adds a second occurrence.
	updated, ok := m.UpdateTail("thr_a", true, &transcript.Entry{
		Key:   "r1",
		Block: transcript.Reply{Text: "initial signal alpha\nstreaming signal beta"},
	})
	if !ok {
		t.Fatal("expected UpdateTail to succeed")
	}
	m = updated
	if _, cur, total := m.FindStatus(); cur != 1 || total != 2 {
		t.Fatalf("after streaming UpdateTail FindStatus = (%d, %d), want (1, 2)", cur, total)
	}

	// Switching threads clears the inline find bar.
	m = m.Show("thr_b", []transcript.Entry{{Key: "r2", Block: transcript.Reply{Text: "other thread signal"}}})
	if m.FindOpen() {
		t.Fatal("expected thread switch to close and clear inline find bar")
	}
}

func TestInlineFindOpenFindAtTargetsSpecificItemAndExploredGroup(t *testing.T) {
	t.Parallel()
	m := show(domain.ThreadProjection{TurnItems: []domain.TurnItem{
		item("reply_1", domain.TurnItemAssistantMessage, func(it *domain.TurnItem) {
			it.Text = "First target_hit in reply"
		}),
		item("read_1", domain.TurnItemFileRead, func(it *domain.TurnItem) {
			it.FileName = "/repo/first.go"
		}),
		item("search_2", domain.TurnItemFileSearch, func(it *domain.TurnItem) {
			it.ToolName = "Grep"
			it.Pattern = "target_hit"
			it.FileResults = []domain.FileSearchResult{{FileName: "/repo/hit.go", Line: 4, Preview: "second target_hit in explored"}}
		}),
	}}, 90, 16)

	m = m.OpenFindAt("target_hit", "search_2", 0)
	_, cur, total := m.FindStatus()
	if cur < 2 || total < 2 {
		t.Fatalf("expected OpenFindAt(search_2) to land on explored match >= 2, got %d/%d", cur, total)
	}
	assertShows(t, plain(m), []string{"second target_hit in explored"}, nil)
}

func TestStepTurnJumpsBetweenPromptBoundaries(t *testing.T) {
	t.Parallel()
	var entries []transcript.Entry
	for turn := range 3 {
		entries = append(entries, transcript.Entry{Key: fmt.Sprintf("user_%d", turn), Block: transcript.User{Text: fmt.Sprintf("prompt %d", turn), Turn: turn + 1}})
		for i := range 6 {
			entries = append(entries, transcript.Entry{Key: fmt.Sprintf("reply_%d_%d", turn, i), Block: transcript.Reply{Text: fmt.Sprintf("answer %d line %d", turn, i)}})
		}
	}
	m := transcript.New(ui.Dark()).SetSize(80, 6).Show("thr", entries)
	assertShows(t, plain(m), []string{"answer 2 line 5"}, []string{"prompt 2"})

	m = m.StepTurn(-1)
	top := rowOf(t, m, "prompt 2")
	if top > 1 {
		t.Fatalf("previous turn should put prompt 2 at the top:\n%s", plain(m))
	}
	m = m.StepTurn(-1)
	if rowOf(t, m, "prompt 1") != top {
		t.Fatalf("second previous turn should put prompt 1 at the top:\n%s", plain(m))
	}
	m = m.StepTurn(-1).StepTurn(-1)
	if rowOf(t, m, "prompt 0") != top {
		t.Fatalf("previous turn should stop at the first prompt:\n%s", plain(m))
	}
	m = m.StepTurn(1)
	if rowOf(t, m, "prompt 1") != top {
		t.Fatalf("next turn should put prompt 1 at the top:\n%s", plain(m))
	}
}
