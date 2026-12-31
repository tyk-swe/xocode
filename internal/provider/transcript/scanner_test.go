package transcript_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/transcript"
)

func initGitRepo(t *testing.T, dir string) string {
	t.Helper()
	runGit := func(cwd string, args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = cwd
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_SYSTEM=/dev/null",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit(dir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# demo\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGit(dir, "add", "README.md")
	runGit(dir, "commit", "-m", "initial")
	canon, err := checkpoint.CanonicalizePath(dir)
	if err != nil {
		t.Fatalf("CanonicalizePath: %v", err)
	}
	return canon
}

func TestScanAndReadClaudeTranscript(t *testing.T) {
	t.Parallel()

	repoDir := initGitRepo(t, t.TempDir())
	subDir := filepath.Join(repoDir, "pkg", "api")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("mkdir subdir: %v", err)
	}

	projectsRoot := filepath.Join(t.TempDir(), "projects")
	slugDir := filepath.Join(projectsRoot, "-demo-repo")
	if err := os.MkdirAll(slugDir, 0o755); err != nil {
		t.Fatalf("mkdir slug dir: %v", err)
	}

	sessionPath := filepath.Join(slugDir, "claude-sess-1.jsonl")
	lines := []string{
		`{not valid json at all`,
		mustJSON(t, map[string]any{
			"type":      "summary",
			"summary":   "Refactor authentication middleware",
			"sessionId": "claude-sess-1",
			"cwd":       subDir,
			"timestamp": "2026-05-01T10:00:00Z",
		}),
		mustJSON(t, map[string]any{
			"type":        "user",
			"sessionId":   "claude-sess-1",
			"cwd":         subDir,
			"isSidechain": true,
			"timestamp":   "2026-05-01T10:00:01Z",
			"message":     map[string]any{"role": "user", "content": "sidechain noise"},
		}),
		mustJSON(t, map[string]any{
			"type":      "user",
			"uuid":      "u1",
			"sessionId": "claude-sess-1",
			"cwd":       subDir,
			"timestamp": "2026-05-01T10:01:00Z",
			"message":   map[string]any{"role": "user", "content": "Split auth middleware into pure functions"},
		}),
		mustJSON(t, map[string]any{
			"type":      "assistant",
			"uuid":      "a1",
			"sessionId": "claude-sess-1",
			"cwd":       subDir,
			"timestamp": "2026-05-01T10:01:30Z",
			"message": map[string]any{
				"role":  "assistant",
				"model": "claude-sonnet-4-6",
				"content": []map[string]any{
					{"type": "thinking", "text": "internal thought"},
					{"type": "text", "text": "I extracted validateToken and parseHeader."},
					{"type": "tool_use", "id": "t1", "name": "Edit"},
				},
			},
		}),
		mustJSON(t, map[string]any{
			"type":      "user",
			"uuid":      "u-tool-result-only",
			"sessionId": "claude-sess-1",
			"cwd":       subDir,
			"timestamp": "2026-05-01T10:01:40Z",
			"message": map[string]any{
				"role": "user",
				"content": []map[string]any{
					{"type": "tool_result", "tool_use_id": "t1", "content": "ok"},
				},
			},
		}),
		`{"type":"assistant","truncated":`,
	}
	rawContent := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(sessionPath, []byte(rawContent), 0o600); err != nil {
		t.Fatalf("write claude session: %v", err)
	}
	beforeHash := sha256.Sum256([]byte(rawContent))

	agentSubPath := filepath.Join(slugDir, "agent-sub-99.jsonl")
	if err := os.WriteFile(agentSubPath, []byte(mustJSON(t, map[string]any{
		"type":      "user",
		"sessionId": "agent-sub-99",
		"cwd":       subDir,
		"message":   map[string]any{"role": "user", "content": "subagent prompt"},
	})+"\n"), 0o600); err != nil {
		t.Fatalf("write agent subfile: %v", err)
	}

	sessions, err := transcript.Scan(t.Context(), domain.DriverClaude, projectsRoot, repoDir, transcript.DefaultBudget())
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(sessions) != 1 {
		t.Fatalf("expected 1 claude session (skipping agent-*.jsonl), got %d: %+v", len(sessions), sessions)
	}
	got := sessions[0]
	if got.SessionID != "claude-sess-1" {
		t.Fatalf("SessionID = %q, want claude-sess-1", got.SessionID)
	}
	if got.Title != "Refactor authentication middleware" {
		t.Fatalf("Title = %q, want summary title", got.Title)
	}
	if got.GitRoot != repoDir {
		t.Fatalf("GitRoot = %q, want %q", got.GitRoot, repoDir)
	}

	tr, err := transcript.ReadTranscript(t.Context(), domain.DriverClaude, projectsRoot, "claude-sess-1", transcript.DefaultBudget())
	if err != nil {
		t.Fatalf("ReadTranscript: %v", err)
	}
	if len(tr.Messages) != 2 {
		t.Fatalf("expected 2 visible messages, got %d: %+v", len(tr.Messages), tr.Messages)
	}
	if tr.Messages[0].Role != domain.MessageRoleUser || tr.Messages[0].Text != "Split auth middleware into pure functions" {
		t.Fatalf("unexpected message[0]: %+v", tr.Messages[0])
	}
	if tr.Messages[1].Role != domain.MessageRoleAssistant || tr.Messages[1].Text != "I extracted validateToken and parseHeader." {
		t.Fatalf("unexpected message[1]: %+v", tr.Messages[1])
	}
	if tr.Model != "claude-sonnet-4-6" {
		t.Fatalf("Model = %q, want claude-sonnet-4-6", tr.Model)
	}
	if tr.Fingerprint == "" {
		t.Fatalf("expected non-empty Fingerprint")
	}

	afterBytes, err := os.ReadFile(sessionPath)
	if err != nil {
		t.Fatalf("read session after scan: %v", err)
	}
	if sha256.Sum256(afterBytes) != beforeHash {
		t.Fatalf("scanner modified original transcript file on disk")
	}
}

func TestScanAndReadCodexTranscriptWithWorktreeGitRoot(t *testing.T) {
	t.Parallel()

	repoDir := initGitRepo(t, t.TempDir())
	wtDir := filepath.Join(t.TempDir(), "wt-feature")
	cmd := exec.Command("git", "worktree", "add", "-b", "feat/codex", wtDir)
	cmd.Dir = repoDir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v\n%s", err, out)
	}

	sessionsRoot := filepath.Join(t.TempDir(), "sessions")
	dayDir := filepath.Join(sessionsRoot, "2026", "05", "02")
	if err := os.MkdirAll(dayDir, 0o755); err != nil {
		t.Fatalf("mkdir day dir: %v", err)
	}

	rolloutPath := filepath.Join(dayDir, "rollout-2026-05-02T12-00-00-codex-uuid-77.jsonl")
	lines := []string{
		mustJSON(t, map[string]any{
			"timestamp": "2026-05-02T12:00:00Z",
			"type":      "session_meta",
			"payload": map[string]any{
				"id":        "codex-uuid-77",
				"timestamp": "2026-05-02T12:00:00Z",
				"cwd":       wtDir,
			},
		}),
		mustJSON(t, map[string]any{
			"timestamp": "2026-05-02T12:00:01Z",
			"type":      "turn_context",
			"payload": map[string]any{
				"cwd":   wtDir,
				"model": "gpt-5.4",
			},
		}),
		mustJSON(t, map[string]any{
			"timestamp": "2026-05-02T12:00:02Z",
			"type":      "response_item",
			"payload": map[string]any{
				"type": "message",
				"role": "user",
				"content": []map[string]any{
					{"type": "input_text", "text": "<environment_context>ignored</environment_context>"},
				},
			},
		}),
		mustJSON(t, map[string]any{
			"timestamp": "2026-05-02T12:00:03Z",
			"type":      "response_item",
			"payload": map[string]any{
				"id":   "item-1",
				"type": "message",
				"role": "user",
				"content": []map[string]any{
					{"type": "input_text", "text": "Fix flaky checkpoint lock test"},
				},
			},
		}),
		mustJSON(t, map[string]any{
			"timestamp": "2026-05-02T12:00:10Z",
			"type":      "response_item",
			"payload": map[string]any{
				"id":   "item-2",
				"type": "message",
				"role": "assistant",
				"content": []map[string]any{
					{"type": "output_text", "text": "Serialized the lock acquisition and verified with -race."},
				},
			},
		}),
	}
	if err := os.WriteFile(rolloutPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write codex rollout: %v", err)
	}

	sessions, err := transcript.Scan(t.Context(), domain.DriverCodex, sessionsRoot, repoDir, transcript.DefaultBudget())
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(sessions) != 1 {
		t.Fatalf("expected 1 codex session matched by worktree main git root, got %d: %+v", len(sessions), sessions)
	}
	if sessions[0].SessionID != "codex-uuid-77" {
		t.Fatalf("SessionID = %q, want codex-uuid-77", sessions[0].SessionID)
	}
	if sessions[0].GitRoot != repoDir {
		t.Fatalf("GitRoot = %q, want main repo root %q", sessions[0].GitRoot, repoDir)
	}
	if sessions[0].Title != "Fix flaky checkpoint lock test" {
		t.Fatalf("Title = %q, want first user prompt", sessions[0].Title)
	}

	tr, err := transcript.ReadTranscript(t.Context(), domain.DriverCodex, sessionsRoot, "codex-uuid-77", transcript.DefaultBudget())
	if err != nil {
		t.Fatalf("ReadTranscript: %v", err)
	}
	if len(tr.Messages) != 2 {
		t.Fatalf("expected 2 messages, got %d: %+v", len(tr.Messages), tr.Messages)
	}
	if tr.Model != "gpt-5.4" {
		t.Fatalf("Model = %q, want gpt-5.4", tr.Model)
	}
}

func TestScanAndReadPiTranscriptActiveBranchAndHeaderLookup(t *testing.T) {
	t.Parallel()

	repoDir := initGitRepo(t, t.TempDir())
	sessionsRoot := filepath.Join(t.TempDir(), "sessions")
	projSlug := filepath.Join(sessionsRoot, "--repo--")
	if err := os.MkdirAll(projSlug, 0o755); err != nil {
		t.Fatalf("mkdir pi sessions dir: %v", err)
	}

	piPath := filepath.Join(projSlug, "2026-05-03_pi-header-uuid.jsonl")
	lines := []string{
		mustJSON(t, map[string]any{
			"type":      "session",
			"version":   3,
			"id":        "pi-header-uuid",
			"timestamp": "2026-05-03T09:00:00Z",
			"cwd":       repoDir,
		}),
		mustJSON(t, map[string]any{
			"type":      "session_info",
			"id":        "e0",
			"timestamp": "2026-05-03T09:00:01Z",
			"name":      "Pi parser work",
		}),
		mustJSON(t, map[string]any{
			"type":      "message",
			"id":        "e1",
			"parentId":  "e0",
			"timestamp": "2026-05-03T09:01:00Z",
			"message":   map[string]any{"role": "user", "content": "Add JSONL parser"},
		}),
		mustJSON(t, map[string]any{
			"type":      "message",
			"id":        "e2-abandoned",
			"parentId":  "e1",
			"timestamp": "2026-05-03T09:01:30Z",
			"message":   map[string]any{"role": "assistant", "content": "Old abandoned branch reply"},
		}),
		mustJSON(t, map[string]any{
			"type":      "message",
			"id":        "e2-active",
			"parentId":  "e1",
			"timestamp": "2026-05-03T09:02:00Z",
			"message": map[string]any{
				"role":    "assistant",
				"content": []map[string]any{{"type": "text", "text": "Implemented streaming JSONL parser."}},
			},
		}),
	}
	if err := os.WriteFile(piPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write pi session: %v", err)
	}
	canonPiPath, err := checkpoint.CanonicalizePath(piPath)
	if err != nil {
		t.Fatalf("CanonicalizePath: %v", err)
	}

	sessions, err := transcript.Scan(t.Context(), domain.DriverPi, sessionsRoot, repoDir, transcript.DefaultBudget())
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(sessions) != 1 {
		t.Fatalf("expected 1 pi session, got %d: %+v", len(sessions), sessions)
	}
	if sessions[0].SessionID != canonPiPath {
		t.Fatalf("Pi SessionID = %q, want canonical path %q", sessions[0].SessionID, canonPiPath)
	}
	if sessions[0].Title != "Pi parser work" {
		t.Fatalf("Title = %q, want Pi parser work", sessions[0].Title)
	}

	tr, err := transcript.ReadTranscript(t.Context(), domain.DriverPi, sessionsRoot, "pi-header-uuid", transcript.DefaultBudget())
	if err != nil {
		t.Fatalf("ReadTranscript by header UUID: %v", err)
	}
	if tr.SessionID != canonPiPath {
		t.Fatalf("resolved Pi SessionID = %q, want %q", tr.SessionID, canonPiPath)
	}
	if len(tr.Messages) != 2 {
		t.Fatalf("expected 2 messages on active branch (excluding abandoned branch), got %d: %+v", len(tr.Messages), tr.Messages)
	}
	if tr.Messages[1].Text != "Implemented streaming JSONL parser." {
		t.Fatalf("expected active branch assistant reply, got %q", tr.Messages[1].Text)
	}
}

func TestScanEnforcesFileCountByteAndTimeoutBudgets(t *testing.T) {
	t.Parallel()

	projectsRoot := filepath.Join(t.TempDir(), "projects")
	slugDir := filepath.Join(projectsRoot, "budget-test")
	if err := os.MkdirAll(slugDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	baseTime := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	for i := range 5 {
		p := filepath.Join(slugDir, fmt.Sprintf("sess-%d.jsonl", i))
		line := mustJSON(t, map[string]any{
			"type":      "user",
			"sessionId": fmt.Sprintf("sess-%d", i),
			"cwd":       projectsRoot,
			"timestamp": baseTime.Add(time.Duration(i) * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": fmt.Sprintf("Prompt %d %s", i, strings.Repeat("x", 200))},
		}) + "\n"
		if err := os.WriteFile(p, []byte(line), 0o600); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
		mt := baseTime.Add(time.Duration(i) * time.Minute)
		_ = os.Chtimes(p, mt, mt)
	}

	b := transcript.DefaultBudget()
	b.MaxFiles = 2
	limited, err := transcript.Scan(t.Context(), domain.DriverClaude, projectsRoot, "", b)
	if err != nil {
		t.Fatalf("Scan(MaxFiles=2): %v", err)
	}
	if len(limited) != 2 {
		t.Fatalf("expected 2 sessions under MaxFiles=2, got %d", len(limited))
	}
	if limited[0].SessionID != "sess-4" || limited[1].SessionID != "sess-3" {
		t.Fatalf("expected newest 2 sessions (sess-4, sess-3), got %+v", limited)
	}

	bBytes := transcript.DefaultBudget()
	bBytes.MaxTotalScanBytes = 400
	byteLimited, err := transcript.Scan(t.Context(), domain.DriverClaude, projectsRoot, "", bBytes)
	if err != nil {
		t.Fatalf("Scan(MaxTotalScanBytes=400): %v", err)
	}
	if len(byteLimited) >= 5 {
		t.Fatalf("expected MaxTotalScanBytes=400 to stop before scanning all 5 files, got %d", len(byteLimited))
	}

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	canceledRes, err := transcript.Scan(canceledCtx, domain.DriverClaude, projectsRoot, "", transcript.DefaultBudget())
	if err != nil {
		t.Fatalf("Scan(canceled): unexpected error %v", err)
	}
	if len(canceledRes) != 0 {
		t.Fatalf("expected 0 sessions for already-canceled context, got %d", len(canceledRes))
	}

	if _, err := transcript.ReadTranscript(t.Context(), domain.DriverClaude, projectsRoot, "does-not-exist", transcript.DefaultBudget()); !errors.Is(err, provider.ErrNativeSessionNotFound) {
		t.Fatalf("expected ErrNativeSessionNotFound, got %v", err)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(b)
}
