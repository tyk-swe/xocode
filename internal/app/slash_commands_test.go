package app_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/testkit/check"
)

func writeAppCommandFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, rel)
	check.NoError(t, os.MkdirAll(filepath.Dir(full), 0o700), "mkdir command dir")
	check.NoError(t, os.WriteFile(full, []byte(content), 0o600), "write command file")
}

func TestAppSlashCommandsExpansionAndPerTurnOverrides(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "repo")
	initTestGitRepo(t, repoDir)

	writeAppCommandFile(t, repoDir, ".xocode/commands/review.md", "---\ndescription: Review a PR\nargument-hint: <pr>\nmodel: mock-model-2\nmode: plan\n---\nReview PR #$1 carefully ($ARGUMENTS).")
	writeAppCommandFile(t, repoDir, ".claude/commands/git/commit.md", "---\ndescription: Commit staged changes\n---\nWrite commit message for: $ARGUMENTS")
	writeAppCommandFile(t, repoDir, ".claude/commands/alt-check.md", "---\ndescription: Check on alternate provider\nprovider: mock-alt\nmodel: mock-model-2\nmode: full-access\n---\nAudit $1")
	writeAppCommandFile(t, repoDir, ".xocode/commands/bad-provider.md", "---\nprovider: missing-provider\n---\nShould fail.")
	writeAppCommandFile(t, repoDir, ".xocode/commands/bad-model.md", "---\nmodel: nonexistent-model\n---\nShould fail.")
	writeAppCommandFile(t, repoDir, ".xocode/commands/bad-mode.md", "---\nmode: bogus-mode\n---\nShould fail.")

	primary := mock.New(mock.WithInstanceID("mock"))
	alt := mock.New(mock.WithInstanceID("mock-alt"))
	a := openMockApp(t, ctx, homeDir, primary, app.WithExtraAdapters(alt), app.WithWorkerCount(2))

	project, _, err := a.EnsureProject(ctx, repoDir)
	check.NoError(t, err, "EnsureProject")

	catalog, err := a.SlashCommands(ctx, domain.WorkspaceTarget{ProjectID: project.ID})
	check.NoError(t, err, "SlashCommands")
	if len(catalog.Commands) < 6 {
		t.Fatalf("expected at least 6 custom commands, got %+v", catalog.Commands)
	}

	proj, err := a.CreateThread(ctx, app.CreateThreadInput{
		ProjectID:       project.ID,
		ModelSelection:  domain.ModelSelection{InstanceID: "mock", Model: "mock-model-1"},
		RuntimeMode:     domain.RuntimeModeApprovalRequired,
		InteractionMode: domain.InteractionModeDefault,
		InitialMessage:  `/git:commit "fix login"`,
		Source:          domain.CreationSourceCLI,
	})
	check.NoError(t, err, "CreateThread with nested slash command")
	check.NoError(t, a.WaitThread(ctx, proj.Thread.ID), "WaitThread after create")

	calls := primary.StartCalls()
	if len(calls) != 1 || calls[0].Message.Text != `Write commit message for: "fix login"` {
		t.Fatalf("unexpected initial expanded turn: %+v", calls)
	}

	res, err := a.SendPrompt(ctx, app.MessageInput{
		ThreadID: proj.Thread.ID,
		Text:     "/review 42 extra",
		Source:   domain.CreationSourceTUI,
	})
	check.NoError(t, err, "SendPrompt /review")
	_, _, err = a.WaitForSentMessage(ctx, proj.Thread.ID, res.MessageID)
	check.NoError(t, err, "WaitForSentMessage /review")

	calls = primary.StartCalls()
	if len(calls) != 2 {
		t.Fatalf("expected 2 primary calls, got %d", len(calls))
	}
	if calls[1].Message.Text != "Review PR #42 carefully (42 extra)." {
		t.Fatalf("unexpected expanded /review text: %q", calls[1].Message.Text)
	}
	if calls[1].ModelSelection.Model != "mock-model-2" {
		t.Fatalf("expected per-turn model override mock-model-2, got %q", calls[1].ModelSelection.Model)
	}
	if calls[1].RuntimePolicy.InteractionMode != domain.InteractionModePlan {
		t.Fatalf("expected per-turn interaction mode plan, got %q", calls[1].RuntimePolicy.InteractionMode)
	}

	resAlt, err := a.SendPrompt(ctx, app.MessageInput{
		ThreadID: proj.Thread.ID,
		Text:     "/alt-check auth",
		Source:   domain.CreationSourceTUI,
	})
	check.NoError(t, err, "SendPrompt /alt-check")
	_, _, err = a.WaitForSentMessage(ctx, proj.Thread.ID, resAlt.MessageID)
	check.NoError(t, err, "WaitForSentMessage /alt-check")

	altCalls := alt.StartCalls()
	if len(altCalls) != 1 {
		t.Fatalf("expected 1 alt provider call, got %d", len(altCalls))
	}
	if altCalls[0].Message.Text != "Audit auth" || altCalls[0].ModelSelection.InstanceID != "mock-alt" || altCalls[0].ModelSelection.Model != "mock-model-2" || altCalls[0].RuntimePolicy.RuntimeMode != domain.RuntimeModeFullAccess {
		t.Fatalf("unexpected alt turn: %+v", altCalls[0])
	}

	resNext, err := a.SendPrompt(ctx, app.MessageInput{
		ThreadID: proj.Thread.ID,
		Text:     "plain follow-up",
		Source:   domain.CreationSourceTUI,
	})
	check.NoError(t, err, "SendPrompt plain follow-up")
	_, _, err = a.WaitForSentMessage(ctx, proj.Thread.ID, resNext.MessageID)
	check.NoError(t, err, "WaitForSentMessage plain follow-up")

	calls = primary.StartCalls()
	if len(calls) != 3 {
		t.Fatalf("expected 3 primary calls after follow-up, got %d", len(calls))
	}
	if calls[2].ModelSelection.InstanceID != "mock" || calls[2].ModelSelection.Model != "mock-model-1" || calls[2].RuntimePolicy.InteractionMode != domain.InteractionModeDefault || calls[2].RuntimePolicy.RuntimeMode != domain.RuntimeModeApprovalRequired {
		t.Fatalf("thread defaults were mutated by per-turn overrides: %+v", calls[2])
	}

	for _, tc := range []struct {
		prompt string
		want   string
	}{
		{prompt: "/bad-provider", want: `provider "missing-provider" is not available`},
		{prompt: "/bad-model", want: `model "nonexistent-model" is not available`},
		{prompt: "/bad-mode", want: `invalid mode "bogus-mode"`},
	} {
		_, err := a.SendPrompt(ctx, app.MessageInput{
			ThreadID: proj.Thread.ID,
			Text:     tc.prompt,
			Source:   domain.CreationSourceCLI,
		})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("SendPrompt(%q): got err %v, want substring %q", tc.prompt, err, tc.want)
		}
	}
}
