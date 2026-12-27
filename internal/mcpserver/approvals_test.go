package mcpserver_test

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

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

func respondApproval(t *testing.T, h *testkit.ScenarioHarness, threadID domain.ThreadID, reqID domain.RuntimeRequestID, decision domain.ApprovalDecision, feedback string) {
	t.Helper()
	d := decision
	if _, err := h.Engine.Dispatch(t.Context(), domain.RuntimeRequestRespondCommand{
		BaseCommand: domain.NewBaseCommand(threadID, domain.CmdRuntimeRequestRespond),
		RequestID:   reqID,
		Decision:    &d,
		Feedback:    feedback,
	}); err != nil {
		t.Fatalf("respondApproval(%s): %v", decision, err)
	}
}

func TestBuiltInToolApprovalPromptingCachingPersistenceAndRevocation(t *testing.T) {
	t.Parallel()
	h, srv := serveHarnessManualApprovals(t, filepath.Join(t.TempDir(), "run"))
	parent, tools := runningThread(t, h, "Supervised", withModes(domain.RuntimeModeApprovalRequired, domain.InteractionModeDefault))
	session := agent(t, overHTTP(tools))

	if text, failed := call(t, session, "orchestrator_capabilities", map[string]any{}); failed {
		t.Fatalf("read-only tool failed: %s", text)
	}

	go func() {
		req := waitForLocalApproval(t, h, parent)
		if !strings.Contains(req.Prompt, "delegate_task") {
			t.Errorf("unexpected approval prompt %q", req.Prompt)
		}
		if !req.ResponseCapability.SupportsFeedback {
			t.Errorf("expected SupportsFeedback=true on built-in tool approval request")
		}
		respondApproval(t, h, parent, req.ID, domain.ApprovalDecline, "run tests locally instead")
	}()
	if text, failed := call(t, session, "delegate_task", map[string]any{"task": "declined task"}); !failed ||
		!strings.Contains(strings.ToLower(text), "declined") ||
		!strings.Contains(text, "run tests locally instead") {
		t.Fatalf("expected declined tool error with feedback, got failed=%v text=%q", failed, text)
	}

	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"ok1"}})
	go func() {
		req := waitForLocalApproval(t, h, parent)
		respondApproval(t, h, parent, req.ID, domain.ApprovalAccept, "")
	}()
	first := reply[taskReply](t, session, "delegate_task", map[string]any{"task": "once-1"})
	waitForStatus(t, h, parent, first.TaskID, domain.SubagentStatusCompleted)

	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"ok2"}}, mock.TurnScript{TextDeltas: []string{"ok3"}})
	go func() {
		req := waitForLocalApproval(t, h, parent)
		respondApproval(t, h, parent, req.ID, domain.ApprovalAcceptForSession, "")
	}()
	second := reply[taskReply](t, session, "delegate_task", map[string]any{"task": "session-1"})
	waitForStatus(t, h, parent, second.TaskID, domain.SubagentStatusCompleted)

	third := reply[taskReply](t, session, "delegate_task", map[string]any{"task": "session-2"})
	waitForStatus(t, h, parent, third.TaskID, domain.SubagentStatusCompleted)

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
		respondApproval(t, h, parent, req.ID, domain.ApprovalAcceptAlways, "")
	}()
	fourth := reply[taskReply](t, session2, "delegate_task", map[string]any{"task": "always-1"})
	waitForStatus(t, h, parent, fourth.TaskID, domain.SubagentStatusCompleted)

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

	revoked, err := h.Store.ToolApprovals().Revoke(t.Context(), proj.Thread.ProjectID, proj.Thread.ModelSelection.InstanceID, "delegate_task")
	if err != nil || !revoked {
		t.Fatalf("Revoke = %v, %v", revoked, err)
	}
	srv.InvalidateToolApproval(proj.Thread.ProjectID, proj.Thread.ModelSelection.InstanceID, "delegate_task")

	go func() {
		req := waitForLocalApproval(t, h, parent)
		respondApproval(t, h, parent, req.ID, domain.ApprovalDecline, "")
	}()
	if _, failed := call(t, session3, "delegate_task", map[string]any{"task": "after-revoke"}); !failed {
		t.Fatal("expected prompt and decline after revoking persisted approval")
	}
}

func TestFullAccessPlanModeDoesNotBypassBuiltInToolApproval(t *testing.T) {
	t.Parallel()
	h, _ := serveHarnessManualApprovals(t, filepath.Join(t.TempDir(), "run"))
	threadID, tools := runningThread(t, h, "FullAccessPlan", withModes(domain.RuntimeModeFullAccess, domain.InteractionModePlan))
	session := agent(t, overHTTP(tools))

	prompted := make(chan struct{}, 1)
	go func() {
		req := waitForLocalApproval(t, h, threadID)
		prompted <- struct{}{}
		respondApproval(t, h, threadID, req.ID, domain.ApprovalDecline, "plan mode must prompt")
	}()
	text, failed := call(t, session, "delegate_task", map[string]any{"task": "should prompt in plan mode"})
	if !failed || !strings.Contains(text, "plan mode must prompt") {
		t.Fatalf("expected plan mode built-in tool call to prompt and fail on decline, got failed=%v text=%q", failed, text)
	}
	select {
	case <-prompted:
	case <-time.After(2 * time.Second):
		t.Fatal("full-access plan mode bypassed built-in tool approval")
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
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			fakeForge := &pushHookForge{}
			h, _ := serveHarnessManualApprovals(t, filepath.Join(t.TempDir(), "run"), func(_ *testkit.ScenarioHarness, b *mcpserver.Backend) {
				b.Forge = fakeForge
			})
			initRepoWithPrePushHook(t, h.Project.WorkspaceRoot)

			approveToolsForTest(t, h, "pull_request_create")
			threadID, tools := runningThread(t, h, "PR "+tc.name, withModes(tc.runtime, tc.interaction))
			session := agent(t, overHTTP(tools))

			var promptText string
			go func() {
				req := waitForLocalApproval(t, h, threadID)
				if !req.ResponseCapability.SupportsFeedback {
					t.Errorf("expected SupportsFeedback=true on push-hook approval request")
				}
				promptText = req.Prompt + "\n" + req.Reason
				respondApproval(t, h, threadID, req.ID, domain.ApprovalDecline, "skip pushing until CI is fixed")
			}()
			text, failed := call(t, session, "pull_request_create", map[string]any{
				"title": "Test PR",
				"body":  "Body",
				"base":  "main",
			})
			if !failed || !strings.Contains(text, "skip pushing until CI is fixed") {
				t.Fatalf("expected declined push-hook prompt with feedback, got failed=%v text=%q", failed, text)
			}
			if fakeForge.Count() != 0 {
				t.Fatalf("Forge.CreatePR should not be called when declined, got %d calls", fakeForge.Count())
			}
			if !strings.Contains(promptText, "feature/hook-check") || !strings.Contains(promptText, "pre-push") {
				t.Fatalf("prompt should name target branch and pre-push hook, got %q", promptText)
			}

			go func() {
				req := waitForLocalApproval(t, h, threadID)
				respondApproval(t, h, threadID, req.ID, domain.ApprovalAcceptAlways, "")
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

			persisted, err := h.Store.ToolApprovals().List(t.Context(), h.Project.ID, "")
			if err != nil {
				t.Fatalf("List tool approvals: %v", err)
			}
			for _, p := range persisted {
				if strings.Contains(p.ToolName, "hook") || strings.Contains(p.ToolName, "push") {
					t.Fatalf("push-hook approval must never be persisted, found %+v", p)
				}
			}

			promptedAgain := make(chan struct{}, 1)
			go func() {
				req := waitForLocalApproval(t, h, threadID)
				promptedAgain <- struct{}{}
				respondApproval(t, h, threadID, req.ID, domain.ApprovalDecline, "")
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
		h, _ := serveHarnessManualApprovals(t, filepath.Join(t.TempDir(), "run"), func(_ *testkit.ScenarioHarness, b *mcpserver.Backend) {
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

func TestPullRequestCreateDeniedInPlanModeAndExternalDeferredProxy(t *testing.T) {
	t.Parallel()

	for _, runtimeMode := range []domain.RuntimeMode{domain.RuntimeModeAuto, domain.RuntimeModeFullAccess} {
		t.Run("plan-mode "+string(runtimeMode), func(t *testing.T) {
			t.Parallel()
			fakeForge := &pushHookForge{}
			h, _ := serveHarnessManualApprovals(t, filepath.Join(t.TempDir(), "run"), func(_ *testkit.ScenarioHarness, b *mcpserver.Backend) {
				b.Forge = fakeForge
			})
			approveToolsForTest(t, h, "pull_request_create")
			_, tools := runningThread(t, h, "PR plan", withModes(runtimeMode, domain.InteractionModePlan))
			session := agent(t, overHTTP(tools))

			text, failed := call(t, session, "pull_request_create", map[string]any{
				"title": "Plan PR",
				"body":  "Should be denied",
				"base":  "main",
			})
			if !failed || !strings.Contains(text, string(mcpserver.ErrCodeCapabilityDenied)) {
				t.Fatalf("expected plan-mode pull_request_create denial, got failed=%v text=%q", failed, text)
			}
			if fakeForge.Count() != 0 {
				t.Fatalf("Forge.CreatePR should not be called in plan mode, got %d calls", fakeForge.Count())
			}
		})
	}

	for _, scope := range []domain.ExternalMCPScope{domain.ExternalMCPScopeReadOnly, domain.ExternalMCPScopeWorkspaceWrite} {
		t.Run("external deferred-proxy "+string(scope), func(t *testing.T) {
			t.Parallel()
			fakeForge := &pushHookForge{}
			h, srv := serveExternalHarness(t, mcpserver.Config{}, func(_ *testkit.ScenarioHarness, b *mcpserver.Backend) {
				b.Forge = fakeForge
			})
			_, secret := issueExternalToken(t, h, scope, "proxy-"+string(scope))
			session := agent(t, &mcp.StreamableClientTransport{
				Endpoint: srv.ExternalURL(),
				HTTPClient: &http.Client{
					Transport: headerTransport{
						auth:     "Bearer " + secret,
						exposure: "deferred-proxy",
					},
				},
				DisableStandaloneSSE: true,
			})

			text, failed := call(t, session, mcpserver.ToolCallName, map[string]any{
				"name": "pull_request_create",
				"arguments": map[string]any{
					"title": "External PR",
					"body":  "Should be denied",
					"base":  "main",
				},
			})
			if !failed || !strings.Contains(text, string(mcpserver.ErrCodeCapabilityDenied)) {
				t.Fatalf("expected external %s deferred-proxy denial, got failed=%v text=%q", scope, failed, text)
			}
			if fakeForge.Count() != 0 {
				t.Fatalf("Forge.CreatePR should not be called for external %s token, got %d calls", scope, fakeForge.Count())
			}
		})
	}
}

func TestBuiltInToolApprovalPromptFormatsArgsRedactsSecretsAndCapsLength(t *testing.T) {
	t.Parallel()
	h, _ := serveHarnessManualApprovals(t, filepath.Join(t.TempDir(), "run"))
	threadID, tools := runningThread(t, h, "FormattedPrompt", withModes(domain.RuntimeModeApprovalRequired, domain.InteractionModeDefault))
	session := agent(t, overHTTP(tools))

	var captured domain.RuntimeRequest
	go func() {
		req := waitForLocalApproval(t, h, threadID)
		captured = req
		respondApproval(t, h, threadID, req.ID, domain.ApprovalDecline, "")
	}()
	if _, failed := call(t, session, "xo_thread_organize", map[string]any{
		"action":   "archive",
		"threadId": "thr_123",
	}); !failed {
		t.Fatal("expected declined xo_thread_organize call to fail")
	}

	if !strings.Contains(captured.Prompt, "xo_thread_organize:archive") || !strings.Contains(captured.Prompt, "thr_123") {
		t.Fatalf("prompt missing action or threadId: %q", captured.Prompt)
	}
	if !strings.Contains(captured.Reason, "archive") || !strings.Contains(captured.Reason, "thr_123") {
		t.Fatalf("reason missing action or threadId: %q", captured.Reason)
	}
	var sessionLabel, projectLabel string
	for _, opt := range captured.Options {
		switch opt.Decision {
		case domain.ApprovalAcceptForSession:
			sessionLabel = opt.Label
		case domain.ApprovalAcceptAlways:
			projectLabel = opt.Label
		}
	}
	if !strings.Contains(sessionLabel, "xo_thread_organize:archive") {
		t.Fatalf("session option label should name exact scope key, got %q", sessionLabel)
	}
	if !strings.Contains(projectLabel, "xo_thread_organize:archive") {
		t.Fatalf("project option label should name exact scope key, got %q", projectLabel)
	}

	longReason := strings.Repeat("x", 1200)
	secretVal := "top-secret-token-value-987654"
	var secretReq domain.RuntimeRequest
	go func() {
		req := waitForLocalApproval(t, h, threadID)
		secretReq = req
		respondApproval(t, h, threadID, req.ID, domain.ApprovalDecline, "")
	}()
	if _, failed := call(t, session, "xo_workflow", map[string]any{
		"action": "signal",
		"runId":  "run_42",
		"input": map[string]any{
			"apiToken": secretVal,
			"env":      "prod",
		},
		"reason": longReason,
	}); !failed {
		t.Fatal("expected declined xo_workflow call to fail")
	}
	combined := secretReq.Prompt + "\n" + secretReq.Reason
	if strings.Contains(combined, secretVal) {
		t.Fatalf("approval prompt/reason leaked secret value: %q", combined)
	}
	if !strings.Contains(combined, "<redacted>") {
		t.Fatalf("approval prompt/reason should indicate redaction: %q", combined)
	}
	if !strings.Contains(secretReq.Prompt, "run_42") || !strings.Contains(secretReq.Reason, "run_42") {
		t.Fatalf("approval prompt/reason missing runId: prompt=%q reason=%q", secretReq.Prompt, secretReq.Reason)
	}
	if len(secretReq.Prompt) > 220 {
		t.Fatalf("prompt was not capped: len=%d prompt=%q", len(secretReq.Prompt), secretReq.Prompt)
	}
	if strings.Contains(secretReq.Reason, strings.Repeat("x", 100)) {
		t.Fatalf("long argument value was not truncated in reason: %q", secretReq.Reason)
	}
}

func TestBuiltInToolApprovalActionScopingAndLegacyBareRowIsolation(t *testing.T) {
	t.Parallel()
	h, srv := serveHarnessManualApprovals(t, filepath.Join(t.TempDir(), "run"))
	threadID, tools := runningThread(t, h, "ActionScoping", withModes(domain.RuntimeModeApprovalRequired, domain.InteractionModeDefault))
	session := agent(t, overHTTP(tools))

	// Legacy bare tool_name row must NOT pre-approve action-scoped calls on xo_thread_organize.
	approveToolsForTest(t, h, "xo_thread_organize")

	go func() {
		req := waitForLocalApproval(t, h, threadID)
		if !strings.Contains(req.Prompt, "xo_thread_organize:archive") {
			t.Errorf("expected xo_thread_organize:archive prompt, got %q", req.Prompt)
		}
		respondApproval(t, h, threadID, req.ID, domain.ApprovalDecline, "archive blocked")
	}()
	if text, failed := call(t, session, "xo_thread_organize", map[string]any{
		"action": "archive",
	}); !failed || !strings.Contains(text, "archive blocked") {
		t.Fatalf("legacy bare row must not pre-approve archive, got failed=%v text=%q", failed, text)
	}

	// Legacy bare row remains visible and revocable in store.
	persisted, err := h.Store.ToolApprovals().List(t.Context(), h.Project.ID, "")
	if err != nil {
		t.Fatalf("List tool approvals: %v", err)
	}
	if !slices.ContainsFunc(persisted, func(a domain.ProjectToolApproval) bool { return a.ToolName == "xo_thread_organize" }) {
		t.Fatalf("expected legacy bare xo_thread_organize row to remain listable, got %+v", persisted)
	}
	revoked, err := h.Store.ToolApprovals().Revoke(t.Context(), h.Project.ID, h.Mock.InstanceID(), "xo_thread_organize")
	if err != nil || !revoked {
		t.Fatalf("expected legacy bare row to be revocable, got revoked=%v err=%v", revoked, err)
	}

	// Grant xo_thread_organize:pin for session -> repeated pin succeeds, archive still prompts.
	go func() {
		req := waitForLocalApproval(t, h, threadID)
		respondApproval(t, h, threadID, req.ID, domain.ApprovalAcceptForSession, "")
	}()
	if text, failed := call(t, session, "xo_thread_organize", map[string]any{"action": "pin"}); failed {
		t.Fatalf("first pin failed: %s", text)
	}
	if text, failed := call(t, session, "xo_thread_organize", map[string]any{"action": "pin"}); failed {
		t.Fatalf("second pin should use session grant without prompting: %s", text)
	}

	go func() {
		req := waitForLocalApproval(t, h, threadID)
		respondApproval(t, h, threadID, req.ID, domain.ApprovalDecline, "different action")
	}()
	if text, failed := call(t, session, "xo_thread_organize", map[string]any{"action": "archive"}); !failed || !strings.Contains(text, "different action") {
		t.Fatalf("xo_thread_organize:archive must still prompt after pinning, got failed=%v text=%q", failed, text)
	}

	// Verify session grant listing and single-grant revocation causes pin to prompt again.
	sessionGrants := srv.ListSessionToolApprovals(h.Project.ID, "")
	if len(sessionGrants) != 1 || sessionGrants[0].ToolName != "xo_thread_organize:pin" {
		t.Fatalf("expected 1 session grant for xo_thread_organize:pin, got %+v", sessionGrants)
	}
	if !srv.RevokeSessionToolApproval(sessionGrants[0].SessionID, "xo_thread_organize:pin") {
		t.Fatal("expected RevokeSessionToolApproval to return true")
	}
	if remaining := srv.ListSessionToolApprovals(h.Project.ID, ""); len(remaining) != 0 {
		t.Fatalf("expected 0 session grants after revoke, got %+v", remaining)
	}

	// Grant xo_thread_organize:pin for project -> new session allows pin, still prompts for archive.
	go func() {
		req := waitForLocalApproval(t, h, threadID)
		respondApproval(t, h, threadID, req.ID, domain.ApprovalAcceptAlways, "")
	}()
	if text, failed := call(t, session, "xo_thread_organize", map[string]any{"action": "pin"}); failed {
		t.Fatalf("pin after session revoke failed: %s", text)
	}

	proj, _, err := h.Engine.Threads.GetThreadProjection(t.Context(), threadID)
	if err != nil {
		t.Fatalf("GetThreadProjection: %v", err)
	}
	tools2, ok := srv.Grant(orchestrator.ToolGrantRequest{
		SessionID:          domain.NewProviderSessionID(),
		ThreadID:           threadID,
		ProviderInstanceID: proj.Thread.ModelSelection.InstanceID,
	})
	if !ok {
		t.Fatal("failed to grant second session")
	}
	session2 := agent(t, overHTTP(tools2))
	if text, failed := call(t, session2, "xo_thread_organize", map[string]any{"action": "pin"}); failed {
		t.Fatalf("pin on new session should use persisted project grant: %s", text)
	}
	go func() {
		req := waitForLocalApproval(t, h, threadID)
		respondApproval(t, h, threadID, req.ID, domain.ApprovalDecline, "archive still prompts")
	}()
	if text, failed := call(t, session2, "xo_thread_organize", map[string]any{"action": "archive"}); !failed || !strings.Contains(text, "archive still prompts") {
		t.Fatalf("archive on new session must still prompt, got failed=%v text=%q", failed, text)
	}

	// Granting xo_workflow:signal still prompts for xo_workflow:cancel.
	approveToolsForTest(t, h, "xo_workflow:signal")
	go func() {
		req := waitForLocalApproval(t, h, threadID)
		if !strings.Contains(req.Prompt, "xo_workflow:cancel") {
			t.Errorf("expected xo_workflow:cancel prompt, got %q", req.Prompt)
		}
		respondApproval(t, h, threadID, req.ID, domain.ApprovalDecline, "cancel blocked")
	}()
	if text, failed := call(t, session2, "xo_workflow", map[string]any{"action": "cancel", "runId": "run_99"}); !failed || !strings.Contains(text, "cancel blocked") {
		t.Fatalf("xo_workflow:cancel must prompt even when xo_workflow:signal is approved, got failed=%v text=%q", failed, text)
	}
}

func TestBuiltInToolApprovalReadOnlyMultiActionExemptions(t *testing.T) {
	t.Parallel()
	h, _ := serveHarnessManualApprovals(t, filepath.Join(t.TempDir(), "run"))
	threadID, tools := runningThread(t, h, "ReadOnlyMultiAction", withModes(domain.RuntimeModeApprovalRequired, domain.InteractionModeDefault))
	session := agent(t, overHTTP(tools))

	// xo_goal read paths (omitted action and explicit "read") succeed without prompting.
	if text, failed := call(t, session, "xo_goal", map[string]any{}); failed {
		t.Fatalf("xo_goal with empty action should be read-only, failed: %s", text)
	}
	if text, failed := call(t, session, "xo_goal", map[string]any{"action": "read"}); failed {
		t.Fatalf("xo_goal read should be read-only, failed: %s", text)
	}

	// xo_thread_configure read paths (omitted or null modelSelection) succeed without prompting.
	if text, failed := call(t, session, "xo_thread_configure", map[string]any{}); failed {
		t.Fatalf("xo_thread_configure with empty args should be read-only, failed: %s", text)
	}
	if text, failed := call(t, session, "xo_thread_configure", map[string]any{"modelSelection": nil}); failed {
		t.Fatalf("xo_thread_configure with modelSelection=null should be read-only, failed: %s", text)
	}

	// Mutating xo_goal and xo_thread_configure still prompt with action-scoped keys.
	go func() {
		req := waitForLocalApproval(t, h, threadID)
		if !strings.Contains(req.Prompt, "xo_goal:complete") {
			t.Errorf("expected xo_goal:complete prompt, got %q", req.Prompt)
		}
		respondApproval(t, h, threadID, req.ID, domain.ApprovalDecline, "goal mutate")
	}()
	if text, failed := call(t, session, "xo_goal", map[string]any{"action": "complete", "summary": "done"}); !failed || !strings.Contains(text, "goal mutate") {
		t.Fatalf("mutating xo_goal should prompt, got failed=%v text=%q", failed, text)
	}

	go func() {
		req := waitForLocalApproval(t, h, threadID)
		if !strings.Contains(req.Prompt, "xo_thread_configure:set") {
			t.Errorf("expected xo_thread_configure:set prompt, got %q", req.Prompt)
		}
		respondApproval(t, h, threadID, req.ID, domain.ApprovalDecline, "configure mutate")
	}()
	if text, failed := call(t, session, "xo_thread_configure", map[string]any{
		"modelSelection": map[string]any{
			"instanceId": string(h.Mock.InstanceID()),
			"model":      "mock-model",
		},
	}); !failed || !strings.Contains(text, "configure mutate") {
		t.Fatalf("mutating xo_thread_configure should prompt, got failed=%v text=%q", failed, text)
	}
}
