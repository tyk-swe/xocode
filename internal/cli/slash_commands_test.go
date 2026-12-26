package cli_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/testkit/check"
)

func TestCLIThreadStartAndSendCustomSlashCommands(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	repoDir := newCLIRepo(t, "slash-cli")

	writeFile := func(rel, content string) {
		full := filepath.Join(repoDir, rel)
		check.NoError(t, os.MkdirAll(filepath.Dir(full), 0o700), "mkdir")
		check.NoError(t, os.WriteFile(full, []byte(content), 0o600), "write")
	}
	writeFile(".claude/commands/review-pr.md", "---\ndescription: Review PR\nmodel: mock-model-2\n---\nReview PR #$1 with full args: $ARGUMENTS")
	writeFile(".opencode/commands/summarize.md", "Summarize changes concisely.")

	adapter := mock.New(mock.WithInstanceID("mock"))
	adapters := []provider.ProviderAdapter{adapter}

	out := mustRunCLI(t, homeDir, adapters, "--json", "thread", "start", "/review-pr 42 focus on auth", "--project", repoDir, "--provider", "mock", "--wait")
	var started struct {
		Thread domain.AppThread `json:"thread"`
	}
	check.NoError(t, json.Unmarshal([]byte(out), &started), "unmarshal thread start output")

	calls := adapter.StartCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 start call, got %d", len(calls))
	}
	if calls[0].Message.Text != "Review PR #42 with full args: 42 focus on auth" {
		t.Fatalf("unexpected CLI start expanded prompt: %q", calls[0].Message.Text)
	}
	if calls[0].ModelSelection.Model != "mock-model-2" {
		t.Fatalf("expected frontmatter model override mock-model-2, got %q", calls[0].ModelSelection.Model)
	}

	mustRunCLI(t, homeDir, adapters, "thread", "send", string(started.Thread.ID), "/summarize check tests", "--wait")
	calls = adapter.StartCalls()
	if len(calls) != 2 {
		t.Fatalf("expected 2 start calls after send, got %d", len(calls))
	}
	if calls[1].Message.Text != "Summarize changes concisely.\n\ncheck tests" {
		t.Fatalf("unexpected CLI send expanded prompt: %q", calls[1].Message.Text)
	}
}
