package export

import (
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

func TestMarkdownRendersMetadataMessagesPlansAndFiltersHiddenRuns(t *testing.T) {
	created := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	updated := time.Date(2026, 4, 1, 10, 5, 0, 0, time.UTC)
	run1 := domain.RunID("run_1")
	runHidden := domain.RunID("run_hidden")
	msgID := domain.MessageID("msg_1")
	exitCode := 0

	proj := domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:                 "thr_123",
			Title:              "Fix Login Flow",
			ProviderInstanceID: "claude",
			ModelSelection:     domain.ModelSelection{InstanceID: "claude", Model: "claude-sonnet-4"},
			Branch:             "fix/login",
			CreatedAt:          created,
			UpdatedAt:          updated,
		},
		Runs: []domain.Run{
			{ID: run1, ThreadID: "thr_123", Ordinal: 1, Status: domain.RunStatusCompleted},
			{ID: runHidden, ThreadID: "thr_123", Ordinal: 2, Status: domain.RunStatusRolledBack},
		},
		TurnItems: []domain.TurnItem{
			{
				ID:     "item_user_1",
				RunID:  &run1,
				Type:   domain.TurnItemUserMessage,
				Text:   "Please inspect auth.go",
				Status: domain.TurnItemStatusCompleted,
				Attachments: []domain.ChatAttachment{
					{Name: "trace.log"},
				},
			},
			{
				ID:     "item_thought_1",
				RunID:  &run1,
				Type:   domain.TurnItemReasoning,
				Title:  "Check token validation",
				Text:   "Let's inspect the JWT expiry check.",
				Status: domain.TurnItemStatusCompleted,
			},
			{
				ID:       "item_shell_1",
				RunID:    &run1,
				Type:     domain.TurnItemCommandExecution,
				Command:  "go test ./...",
				Output:   "ok  auth\n```nested```",
				ExitCode: &exitCode,
				Status:   domain.TurnItemStatusCompleted,
			},
			{
				ID:        "item_assistant_1",
				RunID:     &run1,
				MessageID: &msgID,
				Type:      domain.TurnItemAssistantMessage,
				Text:      "\x1b[32mHere is the fix:\x1b[0m\n\n```go\nfunc ok() {\n\treturn\n}\n```",
				Status:    domain.TurnItemStatusCompleted,
			},
			{
				ID:        domain.AssistantMessageItemID(msgID),
				RunID:     &run1,
				MessageID: &msgID,
				Type:      domain.TurnItemAssistantMessage,
				Text:      "duplicate mirrored message should be skipped",
				Status:    domain.TurnItemStatusCompleted,
			},
			{
				ID:       "item_plan_1",
				RunID:    &run1,
				Type:     domain.TurnItemProposedPlan,
				Title:    "Auth Plan",
				Markdown: "1. Update validator\n2. Add test",
				Status:   domain.TurnItemStatusCompleted,
			},
			{
				ID:     "item_hidden_1",
				RunID:  &runHidden,
				Type:   domain.TurnItemAssistantMessage,
				Text:   "This rolled-back reply must not appear",
				Status: domain.TurnItemStatusCompleted,
			},
		},
	}

	base := Markdown(proj, Options{})
	for _, want := range []string{
		"# Fix Login Flow",
		"- **Thread ID:** `thr_123`",
		"- **Provider:** claude (`claude-sonnet-4`)",
		"- **Branch:** `fix/login`",
		"## User\n\nPlease inspect auth.go\n\nAttachments: `trace.log`",
		"## Assistant\n\nHere is the fix:\n\n```go\nfunc ok() {\n\treturn\n}\n```",
		"### Plan: Auth Plan\n\n1. Update validator\n2. Add test",
	} {
		if !strings.Contains(base, want) {
			t.Errorf("base markdown missing %q\nfull output:\n%s", want, base)
		}
	}
	for _, unwanted := range []string{
		"\x1b[",
		"duplicate mirrored message",
		"rolled-back reply",
		"Check token validation",
		"go test ./...",
	} {
		if strings.Contains(base, unwanted) {
			t.Errorf("base markdown unexpectedly contained %q\nfull output:\n%s", unwanted, base)
		}
	}

	full := Markdown(proj, Options{IncludeTools: true, IncludeThoughts: true})
	for _, want := range []string{
		"<summary>Thought: Check token validation</summary>",
		"Let's inspect the JWT expiry check.",
		"### Tool: Shell",
		"go test ./...",
		"````\nok  auth\n```nested```\n````",
	} {
		if !strings.Contains(full, want) {
			t.Errorf("full markdown missing %q\nfull output:\n%s", want, full)
		}
	}
}

func TestMarkdownFallsBackToMessagesWhenNoTurnItems(t *testing.T) {
	run1 := domain.RunID("run_1")
	runHidden := domain.RunID("run_hidden")
	proj := domain.ThreadProjection{
		Thread: domain.AppThread{ID: "thr_fallback"},
		Runs: []domain.Run{
			{ID: run1, Status: domain.RunStatusCompleted},
			{ID: runHidden, Status: domain.RunStatusRolledBack},
		},
		Messages: []domain.ConversationMessage{
			{ID: "m1", RunID: &run1, Role: domain.MessageRoleUser, Text: "Hello"},
			{ID: "m2", RunID: &run1, Role: domain.MessageRoleAssistant, Text: "World"},
			{ID: "m3", RunID: &runHidden, Role: domain.MessageRoleAssistant, Text: "Hidden"},
		},
	}

	md := Markdown(proj, Options{})
	if !strings.Contains(md, "# Thread thr_fallback") {
		t.Fatalf("expected fallback title, got:\n%s", md)
	}
	if !strings.Contains(md, "## User\n\nHello") || !strings.Contains(md, "## Assistant\n\nWorld") {
		t.Fatalf("expected fallback user and assistant messages, got:\n%s", md)
	}
	if strings.Contains(md, "Hidden") {
		t.Fatalf("expected hidden message to be excluded, got:\n%s", md)
	}
}

func TestDefaultFilename(t *testing.T) {
	cases := []struct {
		title string
		id    domain.ThreadID
		want  string
	}{
		{title: "Fix Login & Auth Flow!", id: "thr_1", want: "fix-login-auth-flow.md"},
		{title: "   ", id: "thr_42", want: "thr-42.md"},
		{title: "!!!", id: "thr_abc", want: "thr-abc.md"},
	}
	for _, tc := range cases {
		got := DefaultFilename(domain.ThreadProjection{
			Thread: domain.AppThread{ID: tc.id, Title: tc.title},
		})
		if got != tc.want {
			t.Errorf("DefaultFilename(%q, %q) = %q, want %q", tc.title, tc.id, got, tc.want)
		}
	}
}
