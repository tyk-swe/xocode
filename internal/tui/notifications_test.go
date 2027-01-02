package tui

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

func mapEnv(vars map[string]string) func(string) string {
	return func(key string) string {
		return vars[key]
	}
}

func collectRawSeqs(cmd tea.Cmd) []string {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	switch m := msg.(type) {
	case tea.RawMsg:
		if s, ok := m.Msg.(string); ok {
			return []string{s}
		}
	case tea.BatchMsg:
		var out []string
		for _, sub := range m {
			out = append(out, collectRawSeqs(sub)...)
		}
		return out
	}
	return nil
}

func updateModel(t *testing.T, m Model, msg tea.Msg) (Model, []string) {
	t.Helper()
	next, cmd := m.Update(msg)
	updated, ok := next.(Model)
	if !ok {
		t.Fatalf("expected Model, got %T", next)
	}
	return updated, collectRawSeqs(cmd)
}

func TestViewEnablesReportFocus(t *testing.T) {
	t.Parallel()
	m := NewModel(nil)
	if !m.View().ReportFocus {
		t.Fatal("expected Model.View() to set ReportFocus = true")
	}
}

func TestAutoDetectNotificationMethod(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		env  map[string]string
		want config.NotificationMethod
	}{
		{name: "ghostty term_program", env: map[string]string{"TERM_PROGRAM": "ghostty"}, want: config.NotificationMethodOSC9},
		{name: "ghostty resources dir inside tmux", env: map[string]string{"TERM_PROGRAM": "tmux", "TMUX": "/tmp/tmux-1000/default,1,0", "GHOSTTY_RESOURCES_DIR": "/usr/share/ghostty"}, want: config.NotificationMethodOSC9},
		{name: "iterm2 term_program", env: map[string]string{"TERM_PROGRAM": "iTerm.app"}, want: config.NotificationMethodOSC9},
		{name: "iterm2 over ssh via lc_terminal", env: map[string]string{"LC_TERMINAL": "iTerm2"}, want: config.NotificationMethodOSC9},
		{name: "iterm2 session id", env: map[string]string{"ITERM_SESSION_ID": "w0t0p0:123"}, want: config.NotificationMethodOSC9},
		{name: "kitty window id", env: map[string]string{"KITTY_WINDOW_ID": "1"}, want: config.NotificationMethodOSC9},
		{name: "kitty term", env: map[string]string{"TERM": "xterm-kitty"}, want: config.NotificationMethodOSC9},
		{name: "warp term_program", env: map[string]string{"TERM_PROGRAM": "WarpTerminal"}, want: config.NotificationMethodOSC9},
		{name: "warp session env", env: map[string]string{"WARP_IS_LOCAL_SHELL_SESSION": "1"}, want: config.NotificationMethodOSC9},
		{name: "wezterm term_program", env: map[string]string{"TERM_PROGRAM": "WezTerm"}, want: config.NotificationMethodOSC9},
		{name: "wezterm pane env", env: map[string]string{"WEZTERM_PANE": "0"}, want: config.NotificationMethodOSC9},
		{name: "plain xterm falls back to bel", env: map[string]string{"TERM": "xterm-256color"}, want: config.NotificationMethodBEL},
		{name: "apple terminal falls back to bel", env: map[string]string{"TERM_PROGRAM": "Apple_Terminal"}, want: config.NotificationMethodBEL},
		{name: "empty env falls back to bel", env: map[string]string{}, want: config.NotificationMethodBEL},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := resolveNotificationMethod(config.NotificationMethodAuto, mapEnv(tc.env))
			if got != tc.want {
				t.Fatalf("resolveNotificationMethod(auto) = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFormatNotificationSequences(t *testing.T) {
	t.Parallel()

	t.Run("osc9 basic", func(t *testing.T) {
		t.Parallel()
		got := formatNotificationSequence(config.NotificationMethodOSC9, "Build API", "Run completed", false)
		want := "\x1b]9;Build API: Run completed\x07"
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("osc777 basic and semicolon sanitization", func(t *testing.T) {
		t.Parallel()
		got := formatNotificationSequence(config.NotificationMethodOSC777, "Fix;parser", "Run failed", false)
		want := "\x1b]777;notify;Fix,parser;Run failed\x07"
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("bel never wrapped in tmux dcs", func(t *testing.T) {
		t.Parallel()
		got := formatNotificationSequence(config.NotificationMethodBEL, "Title", "Body", true)
		if got != "\x07" {
			t.Fatalf("got %q, want %q", got, "\x07")
		}
	})

	t.Run("off emits empty", func(t *testing.T) {
		t.Parallel()
		got := formatNotificationSequence(config.NotificationMethodOff, "Title", "Body", true)
		if got != "" {
			t.Fatalf("got %q, want empty", got)
		}
	})

	t.Run("tmux dcs passthrough wraps osc9 and osc777", func(t *testing.T) {
		t.Parallel()
		got9 := formatNotificationSequence(config.NotificationMethodOSC9, "API", "Run completed", true)
		want9 := "\x1bPtmux;\x1b\x1b]9;API: Run completed\x07\x1b\\"
		if got9 != want9 {
			t.Fatalf("osc9 tmux got %q, want %q", got9, want9)
		}
		got777 := formatNotificationSequence(config.NotificationMethodOSC777, "API", "Run completed", true)
		want777 := "\x1bPtmux;\x1b\x1b]777;notify;API;Run completed\x07\x1b\\"
		if got777 != want777 {
			t.Fatalf("osc777 tmux got %q, want %q", got777, want777)
		}
	})

	t.Run("strips esc bel c0 and c1 control characters", func(t *testing.T) {
		t.Parallel()
		maliciousTitle := "Bad\x1b]9;injected\x07Title\x00\x01\x1b[31mRed\x1b[0m\u009c"
		maliciousBody := "Line1\nLine2\t\x07\x1bEnd\x7f"
		got := formatNotificationSequence(config.NotificationMethodOSC9, maliciousTitle, maliciousBody, false)
		inner := strings.TrimSuffix(strings.TrimPrefix(got, "\x1b]9;"), "\x07")
		if strings.ContainsAny(inner, "\x1b\x07\x00\x01\x7f") || strings.ContainsRune(inner, '\u009c') {
			t.Fatalf("control characters leaked into OSC payload: %q", inner)
		}
		if strings.Contains(inner, "injected") {
			t.Fatalf("OSC injection sequence leaked into payload: %q", inner)
		}
		if !strings.Contains(inner, "Line1 Line2") {
			t.Fatalf("expected whitespace normalization, got %q", inner)
		}
	})

	t.Run("truncates overly long payloads", func(t *testing.T) {
		t.Parallel()
		longTitle := strings.Repeat("T", 150)
		longBody := strings.Repeat("B", 400)
		got := formatNotificationSequence(config.NotificationMethodOSC9, longTitle, longBody, false)
		inner := strings.TrimSuffix(strings.TrimPrefix(got, "\x1b]9;"), "\x07")
		if n := utf8.RuneCountInString(inner); n > maxOSC9PayloadRunes {
			t.Fatalf("OSC 9 payload length = %d runes, want <= %d", n, maxOSC9PayloadRunes)
		}
		if !strings.HasSuffix(inner, "…") {
			t.Fatalf("expected truncated payload to end with ellipsis, got %q", inner)
		}
	})
}

func TestNotificationsStartupHydrationAndFocusGating(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	run1 := domain.RunID("run_1")
	run2 := domain.RunID("run_2")
	run3 := domain.RunID("run_3")

	m := NewModel(nil, WithEnv(mapEnv(map[string]string{"TERM_PROGRAM": "ghostty"})))
	m, raw := updateModel(t, m, snapshotLoadedMsg{
		snapshot: domain.ShellSnapshot{
			Threads: []domain.ThreadShell{
				{
					ID:          "thr_1",
					Title:       "Existing thread",
					LatestRunID: &run1,
					Status:      domain.ShellStatusCompleted,
					PendingRuntimeRequest: &domain.PendingRuntimeRequestSummary{
						ID:        "req_existing",
						Kind:      domain.RequestKindPermission,
						Prompt:    "Run tests?",
						CreatedAt: now,
					},
					UpdatedAt: now,
				},
			},
		},
	})
	if len(raw) != 0 {
		t.Fatalf("expected zero notifications on initial snapshot hydration, got %q", raw)
	}

	m, raw = updateModel(t, m, backendEventMsg{
		ok: true,
		event: Event{
			Type: EventShellUpdated,
			Shell: &domain.ThreadShell{
				ID:          "thr_1",
				Title:       "Existing thread",
				LatestRunID: &run2,
				Status:      domain.ShellStatusCompleted,
				UpdatedAt:   now.Add(time.Second),
			},
		},
	})
	if len(raw) != 0 {
		t.Fatalf("expected focused terminal to suppress notification by default, got %q", raw)
	}

	m, _ = updateModel(t, m, tea.BlurMsg{})

	m, raw = updateModel(t, m, snapshotLoadedMsg{
		snapshot: domain.ShellSnapshot{
			Threads: []domain.ThreadShell{
				{
					ID:          "thr_1",
					Title:       "Existing thread",
					LatestRunID: &run2,
					Status:      domain.ShellStatusCompleted,
					UpdatedAt:   now.Add(time.Second),
				},
			},
		},
	})
	if len(raw) != 0 {
		t.Fatalf("expected previously seen run not to fire retroactively after blur+resync, got %q", raw)
	}

	m, raw = updateModel(t, m, backendEventMsg{
		ok: true,
		event: Event{
			Type: EventShellUpdated,
			Shell: &domain.ThreadShell{
				ID:          "thr_1",
				Title:       "Existing thread",
				LatestRunID: &run3,
				Status:      domain.ShellStatusCompleted,
				UpdatedAt:   now.Add(2 * time.Second),
			},
		},
	})
	if len(raw) != 1 || raw[0] != "\x1b]9;Existing thread: Run completed\x07" {
		t.Fatalf("expected OSC 9 completion notification when blurred, got %q", raw)
	}

	m, _ = updateModel(t, m, tea.FocusMsg{})
	run4 := domain.RunID("run_4")
	_, raw = updateModel(t, m, backendEventMsg{
		ok: true,
		event: Event{
			Type: EventShellUpdated,
			Shell: &domain.ThreadShell{
				ID:          "thr_1",
				Title:       "Existing thread",
				LatestRunID: &run4,
				Status:      domain.ShellStatusFailed,
				LastError:   "exit status 1",
				UpdatedAt:   now.Add(3 * time.Second),
			},
		},
	})
	if len(raw) != 0 {
		t.Fatalf("expected FocusMsg to re-enable suppression, got %q", raw)
	}
}

func TestNotificationsDeduplicateAcrossRepeatedEventsAndResync(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	runFail := domain.RunID("run_fail")
	runPlan := domain.RunID("run_plan")

	b := newFakeBackend()
	m := NewModel(b, WithEnv(mapEnv(map[string]string{
		"TERM_PROGRAM":          "tmux",
		"TMUX":                  "/tmp/tmux-1000/default,1,0",
		"GHOSTTY_RESOURCES_DIR": "/usr/share/ghostty",
	})))
	m, _ = updateModel(t, m, snapshotLoadedMsg{snapshot: domain.ShellSnapshot{}})
	m, _ = updateModel(t, m, tea.BlurMsg{})

	failedShell := domain.ThreadShell{
		ID:          "thr_bg",
		Title:       "Background Worker",
		LatestRunID: &runFail,
		Status:      domain.ShellStatusFailed,
		LastError:   "build failed",
		UpdatedAt:   now,
	}
	m, raw := updateModel(t, m, backendEventMsg{
		ok:    true,
		event: Event{Type: EventShellUpdated, Shell: &failedShell},
	})
	wantFail := "\x1bPtmux;\x1b\x1b]9;Background Worker: Run failed: build failed\x07\x1b\\"
	if len(raw) != 1 || raw[0] != wantFail {
		t.Fatalf("first failed event got %q, want %q", raw, wantFail)
	}

	m, raw = updateModel(t, m, backendEventMsg{
		ok:    true,
		event: Event{Type: EventThreadUpdated, Shell: &failedShell},
	})
	if len(raw) != 0 {
		t.Fatalf("duplicate EventThreadUpdated should not re-emit, got %q", raw)
	}

	m, raw = updateModel(t, m, snapshotLoadedMsg{
		snapshot: domain.ShellSnapshot{Threads: []domain.ThreadShell{failedShell}},
	})
	if len(raw) != 0 {
		t.Fatalf("resync snapshot with same failed run should not re-emit, got %q", raw)
	}

	permReq := domain.RuntimeRequest{
		ID:        "req_perm_1",
		ThreadID:  "thr_active",
		Kind:      domain.RequestKindPermission,
		Status:    domain.RuntimeRequestPending,
		Prompt:    "Approve git push?",
		CreatedAt: now,
	}
	activeProj := domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:              "thr_active",
			Title:           "Active Thread",
			InteractionMode: domain.InteractionModeDefault,
			UpdatedAt:       now,
		},
		RuntimeRequests: []domain.RuntimeRequest{permReq},
		UpdatedAt:       now,
	}
	m.activeThreadID = "thr_active"
	m, raw = updateModel(t, m, backendEventMsg{
		ok:    true,
		event: Event{Type: EventThreadUpdated, Projection: &activeProj},
	})
	wantPerm := "\x1bPtmux;\x1b\x1b]9;Active Thread: Approval required: Approve git push?\x07\x1b\\"
	if len(raw) != 1 || raw[0] != wantPerm {
		t.Fatalf("expected single permission notification across projection+syncPrompt, got %q", raw)
	}

	m, raw = updateModel(t, m, backendEventMsg{
		ok:    true,
		event: Event{Type: EventThreadUpdated, Projection: &activeProj},
	})
	if len(raw) != 0 {
		t.Fatalf("repeated projection for same pending request should not re-emit, got %q", raw)
	}

	planProj := domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:              "thr_plan",
			Title:           "Plan Thread",
			InteractionMode: domain.InteractionModePlan,
			UpdatedAt:       now,
		},
		Runs: []domain.Run{
			{ID: runPlan, ThreadID: "thr_plan", Ordinal: 1, Status: domain.RunStatusCompleted, RequestedAt: now},
		},
		Plans: []domain.PlanArtifact{
			{ID: "pln_1", ThreadID: "thr_plan", RunID: &runPlan, Kind: domain.PlanKindProposedPlan, Status: domain.PlanStatusDraft, Markdown: "# Plan\n1. Ship it"},
		},
		UpdatedAt: now,
	}
	m.activeThreadID = "thr_plan"
	m, raw = updateModel(t, m, backendEventMsg{
		ok:    true,
		event: Event{Type: EventThreadUpdated, Projection: &planProj},
	})
	wantPlan := "\x1bPtmux;\x1b\x1b]9;Plan Thread: Plan ready for review\x07\x1b\\"
	if len(raw) != 1 || raw[0] != wantPlan {
		t.Fatalf("expected single actionable plan notification, got %q", raw)
	}

	m, raw = updateModel(t, m, snapshotLoadedMsg{
		snapshot: domain.ShellSnapshot{Threads: []domain.ThreadShell{domain.BuildThreadShell(planProj)}},
	})
	if len(raw) != 0 {
		t.Fatalf("resync for same actionable plan should not re-emit, got %q", raw)
	}
}

func TestNotificationsPromptKindsAndConfigToggles(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()

	m := NewModel(nil, WithEnv(mapEnv(map[string]string{"TERM": "xterm-256color"})))
	m.defaultConfig.Notifications.Method = config.NotificationMethodOSC777
	m.defaultConfig.Notifications.OnlyWhenUnfocused = new(false)
	m.defaultConfig.Notifications.OnComplete = new(false)
	m, _ = updateModel(t, m, snapshotLoadedMsg{snapshot: domain.ShellSnapshot{}})

	runDone := domain.RunID("run_done")
	m, raw := updateModel(t, m, backendEventMsg{
		ok: true,
		event: Event{
			Type: EventShellUpdated,
			Shell: &domain.ThreadShell{
				ID:          "thr_1",
				Title:       "Quiet Done",
				LatestRunID: &runDone,
				Status:      domain.ShellStatusCompleted,
				UpdatedAt:   now,
			},
		},
	})
	if len(raw) != 0 {
		t.Fatalf("expected on_complete=false to suppress completion notification, got %q", raw)
	}

	m, raw = updateModel(t, m, backendEventMsg{
		ok: true,
		event: Event{
			Type: EventShellUpdated,
			Shell: &domain.ThreadShell{
				ID:    "thr_q",
				Title: "Question Thread",
				PendingRuntimeRequest: &domain.PendingRuntimeRequestSummary{
					ID:        "req_q1",
					Kind:      domain.RequestKindUserInput,
					Prompt:    "Which database?",
					CreatedAt: now,
				},
				UpdatedAt: now,
			},
		},
	})
	wantQ := "\x1b]777;notify;Question Thread;Question: Which database?\x07"
	if len(raw) != 1 || raw[0] != wantQ {
		t.Fatalf("question notification got %q, want %q", raw, wantQ)
	}

	m, raw = updateModel(t, m, backendEventMsg{
		ok: true,
		event: Event{
			Type: EventShellUpdated,
			Shell: &domain.ThreadShell{
				ID:    "thr_s",
				Title: "Secret Thread",
				PendingRuntimeRequest: &domain.PendingRuntimeRequestSummary{
					ID:        "req_s1",
					Kind:      domain.RequestKindSecret,
					Prompt:    "API token",
					CreatedAt: now,
				},
				UpdatedAt: now,
			},
		},
	})
	wantS := "\x1b]777;notify;Secret Thread;Secret required: API token\x07"
	if len(raw) != 1 || raw[0] != wantS {
		t.Fatalf("secret notification got %q, want %q", raw, wantS)
	}
}

func TestNotificationsSuppressedForHiddenTagsAndInheritedChildren(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	parentID := domain.ThreadID("thr_parent")
	subagentID := domain.ThreadID("thr_subagent")
	sideChatID := domain.ThreadID("thr_sidechat")
	visibleID := domain.ThreadID("thr_visible")
	subRel := domain.ThreadRelationshipSubagent
	forkRel := domain.ThreadRelationshipFork

	m := NewModel(nil, WithEnv(mapEnv(map[string]string{"TERM_PROGRAM": "ghostty"})))
	m.defaultConfig.Notifications.Method = config.NotificationMethodOSC9
	m.defaultConfig.Notifications.OnlyWhenUnfocused = new(false)
	m.hiddenTags = []string{"auto"}

	m, _ = updateModel(t, m, snapshotLoadedMsg{
		snapshot: domain.ShellSnapshot{
			Threads: []domain.ThreadShell{
				{ID: parentID, Title: "Auto Parent", Tags: []string{"auto"}, Lineage: domain.ThreadLineage{RootThreadID: parentID}, UpdatedAt: now},
				{ID: subagentID, Title: "Auto Subagent", Lineage: domain.ThreadLineage{ParentThreadID: &parentID, RelationshipToParent: &subRel, RootThreadID: parentID}, UpdatedAt: now},
				{ID: sideChatID, Title: "Auto SideChat", Lineage: domain.ThreadLineage{ParentThreadID: &parentID, RelationshipToParent: &forkRel, RootThreadID: parentID, SideChat: true, SideChatContextThreadID: &parentID}, UpdatedAt: now},
				{ID: visibleID, Title: "Visible Thread", Tags: []string{"manual"}, Lineage: domain.ThreadLineage{RootThreadID: visibleID}, UpdatedAt: now},
			},
		},
	})

	runParent := domain.RunID("run_parent")
	m, raw := updateModel(t, m, backendEventMsg{
		ok: true,
		event: Event{
			Type: EventShellUpdated,
			Shell: &domain.ThreadShell{
				ID:          parentID,
				Title:       "Auto Parent",
				Tags:        []string{"auto"},
				Lineage:     domain.ThreadLineage{RootThreadID: parentID},
				LatestRunID: &runParent,
				Status:      domain.ShellStatusCompleted,
				UpdatedAt:   now,
			},
		},
	})
	if len(raw) != 0 {
		t.Fatalf("expected direct hidden-tag thread notification suppressed, got %q", raw)
	}

	runSub := domain.RunID("run_sub")
	m, raw = updateModel(t, m, backendEventMsg{
		ok: true,
		event: Event{
			Type: EventShellUpdated,
			Shell: &domain.ThreadShell{
				ID:          subagentID,
				Title:       "Auto Subagent",
				Lineage:     domain.ThreadLineage{ParentThreadID: &parentID, RelationshipToParent: &subRel, RootThreadID: parentID},
				LatestRunID: &runSub,
				Status:      domain.ShellStatusCompleted,
				UpdatedAt:   now,
			},
		},
	})
	if len(raw) != 0 {
		t.Fatalf("expected child subagent notification suppressed via parent tag, got %q", raw)
	}

	m, raw = updateModel(t, m, backendEventMsg{
		ok: true,
		event: Event{
			Type: EventShellUpdated,
			Shell: &domain.ThreadShell{
				ID:      sideChatID,
				Title:   "Auto SideChat",
				Lineage: domain.ThreadLineage{ParentThreadID: &parentID, RelationshipToParent: &forkRel, RootThreadID: parentID, SideChat: true, SideChatContextThreadID: &parentID},
				PendingRuntimeRequest: &domain.PendingRuntimeRequestSummary{
					ID:        "req_side",
					Kind:      domain.RequestKindPermission,
					Prompt:    "Allow tool?",
					CreatedAt: now,
				},
				UpdatedAt: now,
			},
		},
	})
	if len(raw) != 0 {
		t.Fatalf("expected side chat notification suppressed via parent tag, got %q", raw)
	}

	sideProj := domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:      sideChatID,
			Title:   "Auto SideChat",
			Lineage: domain.ThreadLineage{ParentThreadID: &parentID, RelationshipToParent: &forkRel, RootThreadID: parentID, SideChat: true, SideChatContextThreadID: &parentID},
		},
		RuntimeRequests: []domain.RuntimeRequest{
			{ID: "req_prompt_side", Kind: domain.RequestKindPermission, Status: domain.RuntimeRequestPending, Prompt: "Run command?"},
		},
	}
	m.activeProj = &sideProj
	m.activeThreadID = sideChatID
	var promptCmd tea.Cmd
	m, promptCmd = m.syncPrompt()
	if seqs := collectRawSeqs(promptCmd); len(seqs) != 0 {
		t.Fatalf("expected observePrompt notification suppressed for inherited hidden side chat, got %q", seqs)
	}

	runVisible := domain.RunID("run_visible")
	m, raw = updateModel(t, m, backendEventMsg{
		ok: true,
		event: Event{
			Type: EventShellUpdated,
			Shell: &domain.ThreadShell{
				ID:          visibleID,
				Title:       "Visible Thread",
				Tags:        []string{"manual"},
				Lineage:     domain.ThreadLineage{RootThreadID: visibleID},
				LatestRunID: &runVisible,
				Status:      domain.ShellStatusCompleted,
				UpdatedAt:   now,
			},
		},
	})
	if len(raw) != 1 || !strings.Contains(raw[0], "Visible Thread") {
		t.Fatalf("expected visible thread notification to emit, got %q", raw)
	}
}
