package mcpserver_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/mcpserver"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/testkit"
)

type pushHookForge struct {
	forge.Client
	mu    sync.Mutex
	calls []forge.CreatePRInput
}

func (f *pushHookForge) Available(context.Context, string) bool { return true }

func (f *pushHookForge) CreatePR(_ context.Context, in forge.CreatePRInput) (forge.CreatePRResult, bool, error) {
	f.mu.Lock()
	f.calls = append(f.calls, in)
	f.mu.Unlock()
	return forge.CreatePRResult{
		PullRequestIdentity: forge.PullRequestIdentity{
			Host:       "github.com",
			Repository: "org/repo",
			Number:     42,
			URL:        "https://github.com/org/repo/pull/42",
		},
	}, true, nil
}

func (f *pushHookForge) Count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func waitForLocalApproval(t *testing.T, h *testkit.ScenarioHarness, threadID domain.ThreadID) domain.RuntimeRequest {
	t.Helper()
	proj := h.WaitFor(threadID, "pending local approval", func(p domain.ThreadProjection) bool {
		return slices.ContainsFunc(p.RuntimeRequests, func(r domain.RuntimeRequest) bool {
			return r.Status == domain.RuntimeRequestPending && r.IsLocalApproval()
		})
	})
	for _, r := range proj.RuntimeRequests {
		if r.Status == domain.RuntimeRequestPending && r.IsLocalApproval() {
			return r
		}
	}
	t.Fatal("pending local approval request not found")
	return domain.RuntimeRequest{}
}

func respondApproval(t *testing.T, h *testkit.ScenarioHarness, threadID domain.ThreadID, reqID domain.RuntimeRequestID, decision domain.ApprovalDecision) {
	t.Helper()
	d := decision
	if _, err := h.Engine.Dispatch(t.Context(), domain.RuntimeRequestRespondCommand{
		BaseCommand: domain.NewBaseCommand(threadID, domain.CmdRuntimeRequestRespond),
		RequestID:   reqID,
		Decision:    &d,
	}); err != nil {
		t.Fatalf("respondApproval(%s): %v", decision, err)
	}
}

func TestBuiltInToolApprovalPromptingCachingPersistenceAndRevocation(t *testing.T) {
	t.Parallel()
	h, srv := serveHarness(t, filepath.Join(t.TempDir(), "run"))
	parent, tools := runningThread(t, h, "Supervised", withModes(domain.RuntimeModeApprovalRequired, domain.InteractionModeDefault))
	session := agent(t, overHTTP(tools))

	// Read-only tool never prompts.
	if text, failed := call(t, session, "orchestrator_capabilities", map[string]any{}); failed {
		t.Fatalf("read-only tool failed: %s", text)
	}

	// 1. Declining aborts without executing.
	go func() {
		req := waitForLocalApproval(t, h, parent)
		if !strings.Contains(req.Prompt, "delegate_task") {
			t.Errorf("unexpected approval prompt %q", req.Prompt)
		}
		respondApproval(t, h, parent, req.ID, domain.ApprovalDecline)
	}()
	if text, failed := call(t, session, "delegate_task", map[string]any{"task": "declined task"}); !failed || !strings.Contains(strings.ToLower(text), "declined") {
		t.Fatalf("expected declined tool error, got failed=%v text=%q", failed, text)
	}

	// 2. Accept once approves one call; next call prompts again.
	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"ok1"}})
	go func() {
		req := waitForLocalApproval(t, h, parent)
		respondApproval(t, h, parent, req.ID, domain.ApprovalAccept)
	}()
	first := reply[taskReply](t, session, "delegate_task", map[string]any{"task": "once-1"})
	waitForStatus(t, h, parent, first.TaskID, domain.SubagentStatusCompleted)

	// 3. AcceptForSession caches within this session; subsequent call does not prompt.
	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"ok2"}}, mock.TurnScript{TextDeltas: []string{"ok3"}})
	go func() {
		req := waitForLocalApproval(t, h, parent)
		respondApproval(t, h, parent, req.ID, domain.ApprovalAcceptForSession)
	}()
	second := reply[taskReply](t, session, "delegate_task", map[string]any{"task": "session-1"})
	waitForStatus(t, h, parent, second.TaskID, domain.SubagentStatusCompleted)

	third := reply[taskReply](t, session, "delegate_task", map[string]any{"task": "session-2"})
	waitForStatus(t, h, parent, third.TaskID, domain.SubagentStatusCompleted)

	// 4. Starting a new session clears the session cache and prompts again; AcceptAlways persists.
	proj, _, err := h.Engine.Threads.GetThreadProjection(t.Context(), parent)
	if err != nil {
		t.Fatalf("GetThreadProjection: %v", err)
	}
	sess2ID := domain.NewProviderSessionID()
	tools2, ok := srv.Grant(orchestrator.ToolGrantRequest{
		SessionID:          sess2ID,
		ThreadID:           parent,
		ProviderInstanceID: proj.Thread.ModelSelection.InstanceID,
	})
	if !ok {
		t.Fatal("failed to grant second session tools")
	}
	session2 := agent(t, overHTTP(tools2))

	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"ok4"}}, mock.TurnScript{TextDeltas: []string{"ok5"}})
	go func() {
		req := waitForLocalApproval(t, h, parent)
		respondApproval(t, h, parent, req.ID, domain.ApprovalAcceptAlways)
	}()
	fourth := reply[taskReply](t, session2, "delegate_task", map[string]any{"task": "always-1"})
	waitForStatus(t, h, parent, fourth.TaskID, domain.SubagentStatusCompleted)

	// New session should NOT prompt because AcceptAlways persisted to project_tool_approvals.
	srv.Revoke(sess2ID)
	sess3ID := domain.NewProviderSessionID()
	tools3, ok := srv.Grant(orchestrator.ToolGrantRequest{
		SessionID:          sess3ID,
		ThreadID:           parent,
		ProviderInstanceID: proj.Thread.ModelSelection.InstanceID,
	})
	if !ok {
		t.Fatal("failed to grant third session tools")
	}
	session3 := agent(t, overHTTP(tools3))
	fifth := reply[taskReply](t, session3, "delegate_task", map[string]any{"task": "always-2"})
	waitForStatus(t, h, parent, fifth.TaskID, domain.SubagentStatusCompleted)

	// 5. Revoking persisted approval + invalidating cache restores prompting.
	revoked, err := h.Store.ToolApprovals().Revoke(t.Context(), proj.Thread.ProjectID, proj.Thread.ModelSelection.InstanceID, "delegate_task")
	if err != nil || !revoked {
		t.Fatalf("Revoke = %v, %v", revoked, err)
	}
	srv.InvalidateToolApproval(proj.Thread.ProjectID, proj.Thread.ModelSelection.InstanceID, "delegate_task")

	go func() {
		req := waitForLocalApproval(t, h, parent)
		respondApproval(t, h, parent, req.ID, domain.ApprovalDecline)
	}()
	if _, failed := call(t, session3, "delegate_task", map[string]any{"task": "after-revoke"}); !failed {
		t.Fatal("expected prompt and decline after revoking persisted approval")
	}
}

func initRepoWithPrePushHook(t *testing.T, dir string) {
	t.Helper()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("checkout", "-b", "feature/hook-check")
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "file.txt")
	run("commit", "-m", "initial")
	hooksDir := filepath.Join(dir, ".git", "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooksDir, "pre-push"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestPullRequestCreatePushHookGate(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "empty.gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	modes := []struct {
		name        string
		runtime     domain.RuntimeMode
		interaction domain.InteractionMode
	}{
		{name: "supervised", runtime: domain.RuntimeModeApprovalRequired, interaction: domain.InteractionModeDefault},
		{name: "auto-accept-edits", runtime: domain.RuntimeModeAutoAcceptEdits, interaction: domain.InteractionModeDefault},
		{name: "auto", runtime: domain.RuntimeModeAuto, interaction: domain.InteractionModeDefault},
		{name: "plan", runtime: domain.RuntimeModeAuto, interaction: domain.InteractionModePlan},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			fakeForge := &pushHookForge{}
			h, _ := serveHarness(t, filepath.Join(t.TempDir(), "run"), func(_ *testkit.ScenarioHarness, b *mcpserver.Backend) {
				b.Forge = fakeForge
			})
			initRepoWithPrePushHook(t, h.Project.WorkspaceRoot)

			approveToolsForTest(t, h, "pull_request_create")
			threadID, tools := runningThread(t, h, "PR "+tc.name, withModes(tc.runtime, tc.interaction))
			session := agent(t, overHTTP(tools))

			// 1. Declining push-hook prompt aborts before Forge.CreatePR is called.
			var promptText string
			go func() {
				req := waitForLocalApproval(t, h, threadID)
				promptText = req.Prompt + "\n" + req.Reason
				respondApproval(t, h, threadID, req.ID, domain.ApprovalDecline)
			}()
			text, failed := call(t, session, "pull_request_create", map[string]any{
				"title": "Test PR",
				"body":  "Body",
				"base":  "main",
			})
			if !failed {
				t.Fatalf("expected declined push-hook prompt to fail, got %q", text)
			}
			if fakeForge.Count() != 0 {
				t.Fatalf("Forge.CreatePR should not be called when declined, got %d calls", fakeForge.Count())
			}
			if !strings.Contains(promptText, "feature/hook-check") || !strings.Contains(promptText, "pre-push") {
				t.Fatalf("prompt should name target branch and pre-push hook, got %q", promptText)
			}

			// 2. Approving even with ApprovalAcceptAlways succeeds once AND never caches/persists.
			go func() {
				req := waitForLocalApproval(t, h, threadID)
				respondApproval(t, h, threadID, req.ID, domain.ApprovalAcceptAlways)
			}()
			if text, failed := call(t, session, "pull_request_create", map[string]any{
				"title": "Test PR",
				"body":  "Body",
				"base":  "main",
			}); failed {
				t.Fatalf("approved pull_request_create failed: %s", text)
			}
			if fakeForge.Count() != 1 {
				t.Fatalf("expected 1 Forge.CreatePR call, got %d", fakeForge.Count())
			}

			// Verify no push-hook approval was persisted.
			persisted, err := h.Store.ToolApprovals().List(t.Context(), h.Project.ID, "")
			if err != nil {
				t.Fatalf("List tool approvals: %v", err)
			}
			for _, p := range persisted {
				if strings.Contains(p.ToolName, "hook") || strings.Contains(p.ToolName, "push") {
					t.Fatalf("push-hook approval must never be persisted, found %+v", p)
				}
			}

			// 3. Second call MUST prompt again even though the first used ApprovalAcceptAlways.
			promptedAgain := make(chan struct{}, 1)
			go func() {
				req := waitForLocalApproval(t, h, threadID)
				promptedAgain <- struct{}{}
				respondApproval(t, h, threadID, req.ID, domain.ApprovalDecline)
			}()
			if _, failed := call(t, session, "pull_request_create", map[string]any{
				"title": "Test PR 2",
				"body":  "Body 2",
				"base":  "main",
			}); !failed {
				t.Fatal("expected second pull_request_create to prompt again and fail on decline")
			}
			select {
			case <-promptedAgain:
			case <-time.After(2 * time.Second):
				t.Fatal("second pull_request_create did not prompt")
			}
		})
	}

	t.Run("full-access skips push-hook prompt", func(t *testing.T) {
		fakeForge := &pushHookForge{}
		h, _ := serveHarness(t, filepath.Join(t.TempDir(), "run"), func(_ *testkit.ScenarioHarness, b *mcpserver.Backend) {
			b.Forge = fakeForge
		})
		initRepoWithPrePushHook(t, h.Project.WorkspaceRoot)
		_, tools := runningThread(t, h, "PR full", withModes(domain.RuntimeModeFullAccess, domain.InteractionModeDefault))
		session := agent(t, overHTTP(tools))
		if text, failed := call(t, session, "pull_request_create", map[string]any{
			"title": "Full access PR",
			"body":  "Body",
			"base":  "main",
		}); failed {
			t.Fatalf("full-access pull_request_create failed: %s", text)
		}
		if fakeForge.Count() != 1 {
			t.Fatalf("expected 1 Forge.CreatePR call, got %d", fakeForge.Count())
		}
	})
}
