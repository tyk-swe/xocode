package orchestrator_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/store"
)

func openHookTestEngine(t *testing.T, globalHooks []config.HookConfig) (*orchestrator.Engine, *mock.Adapter) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	adapter := mock.New(mock.WithInstanceID("mock"))
	reg := provider.NewRegistry()
	if err := reg.Register(adapter); err != nil {
		t.Fatalf("register mock adapter: %v", err)
	}
	eng, err := orchestrator.NewEngine(orchestrator.EngineConfig{
		Store:              st,
		Registry:           reg,
		WorkerCount:        2,
		WorkerPollInterval: 10 * time.Millisecond,
		DisableCheckpoints: true,
		GlobalHooks:        func() []config.HookConfig { return globalHooks },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := eng.Start(ctx); err != nil {
		t.Fatalf("engine.Start: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close(context.Background()) })
	return eng, adapter
}

func waitForHookCondition(t *testing.T, ctx context.Context, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("context cancelled waiting for %s: %v", desc, ctx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestLifecycleHooksUntrustedRepoBlockedAndGlobalStillRuns(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell hook test requires unix sh")
	}
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	repoDir := initTestGitRepo(t)
	markerDir := t.TempDir()
	repoMarker := filepath.Join(markerDir, "repo-hook.ran")
	globalMarker := filepath.Join(markerDir, "global-hook.ran")

	repoTOML := fmt.Sprintf(`
[[hooks]]
name = "repo-stop"
event = "Stop"
command = "printf repo > '%s'"
`, repoMarker)
	if err := os.WriteFile(filepath.Join(repoDir, config.RepoConfigFileName), []byte(repoTOML), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, adapter := openHookTestEngine(t, []config.HookConfig{
		{
			Name:    "global-stop",
			Event:   domain.HookEventStop,
			Command: fmt.Sprintf("printf global > '%s'", globalMarker),
		},
	})
	proj, err := eng.Projects.AddProject(ctx, orchestrator.AddProjectInput{
		Title:         "Hook Trust Repo",
		WorkspaceRoot: repoDir,
	})
	if err != nil {
		t.Fatalf("AddProject: %v", err)
	}

	thread, err := eng.Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
		ProjectID:       proj.ID,
		Title:           "Untrusted Repo Hook Thread",
		ModelSelection:  domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "mock-1"},
		RuntimeMode:     domain.RuntimeModeFullAccess,
		InteractionMode: domain.InteractionModeDefault,
		InitialMessage:  &domain.InitialMessageInput{Text: "first turn"},
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	waitForHookCondition(t, ctx, "first turn completion with untrusted notice", func() bool {
		p, ok, err := eng.Threads.GetThreadProjection(ctx, thread.Thread.ID)
		if err != nil || !ok || len(p.Runs) == 0 || p.Runs[0].Status != domain.RunStatusCompleted {
			return false
		}
		for _, it := range p.TurnItems {
			if it.Type == domain.TurnItemSystemNotice && strings.Contains(it.Text, "untrusted") {
				return true
			}
		}
		return false
	})

	if _, err := os.Stat(repoMarker); !os.IsNotExist(err) {
		t.Fatalf("untrusted repository hook must not execute, stat err=%v", err)
	}
	if _, err := os.Stat(globalMarker); err != nil {
		t.Fatalf("expected global hook to execute even when repo is untrusted: %v", err)
	}

	_, repoHash, found, err := config.LoadRepoConfig(repoDir)
	if err != nil || !found || repoHash == "" {
		t.Fatalf("LoadRepoConfig: found=%v hash=%q err=%v", found, repoHash, err)
	}
	if _, err := eng.Projects.MutateProject(ctx, proj.ID, func(p *domain.Project) error {
		p.TrustedRepoScripts = &domain.RepoScriptTrust{ScriptsHash: repoHash, TrustedAt: time.Now().UTC()}
		return nil
	}); err != nil {
		t.Fatalf("trust project: %v", err)
	}

	if _, err := eng.Dispatch(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.NewBaseCommand(thread.Thread.ID, domain.CmdMessageDispatch),
		Text:        "second turn after trust",
	}); err != nil {
		t.Fatalf("MessageDispatch: %v", err)
	}

	waitForHookCondition(t, ctx, "trusted repo hook execution", func() bool {
		_, err := os.Stat(repoMarker)
		return err == nil
	})
}

func TestLifecycleHooksPermissionRequestAllowDenyAndAsk(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell hook test requires unix sh")
	}
	t.Parallel()

	t.Run("deny decision rejects pending request and logs reason without manual input", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		repoDir := initTestGitRepo(t)
		payloadFile := filepath.Join(t.TempDir(), "perm-payload.json")

		eng, adapter := openHookTestEngine(t, []config.HookConfig{
			{
				Name:    "deny-rm",
				Event:   domain.HookEventPermissionRequest,
				Matcher: "command*",
				Command: fmt.Sprintf(`cat > '%s'; printf '{"decision":"deny","reason":"destructive command blocked"}'`, payloadFile),
			},
		})
		adapter.EnqueueScript(mock.TurnScript{
			Approval: &mock.ApprovalScript{
				Kind:   domain.RequestKindCommand,
				Prompt: "Run rm -rf /tmp/test",
			},
			TextDeltas: []string{"acknowledged denial"},
		})

		proj, err := eng.Projects.AddProject(ctx, orchestrator.AddProjectInput{
			Title:         "Perm Deny",
			WorkspaceRoot: repoDir,
		})
		if err != nil {
			t.Fatalf("AddProject: %v", err)
		}
		thread, err := eng.Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
			ProjectID:       proj.ID,
			Title:           "Deny Thread",
			ModelSelection:  domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "mock-1"},
			RuntimeMode:     domain.RuntimeModeApprovalRequired,
			InteractionMode: domain.InteractionModeDefault,
			InitialMessage:  &domain.InitialMessageInput{Text: "clean temp"},
		})
		if err != nil {
			t.Fatalf("CreateThread: %v", err)
		}

		waitForHookCondition(t, ctx, "turn completed after hook denial", func() bool {
			p, ok, err := eng.Threads.GetThreadProjection(ctx, thread.Thread.ID)
			return err == nil && ok && len(p.Runs) > 0 && p.Runs[0].Status == domain.RunStatusCompleted
		})

		responses := adapter.Responses()
		if len(responses) != 1 || responses[0].Decision == nil || *responses[0].Decision != domain.ApprovalDecline {
			t.Fatalf("expected single ApprovalDecline response, got %+v", responses)
		}
		if responses[0].Feedback != "destructive command blocked" {
			t.Fatalf("expected denial feedback, got %q", responses[0].Feedback)
		}

		raw, err := os.ReadFile(payloadFile)
		if err != nil {
			t.Fatalf("read stdin payload: %v", err)
		}
		var payload map[string]any
		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Fatalf("unmarshal stdin payload: %v", err)
		}
		if payload["event"] != string(domain.HookEventPermissionRequest) || payload["permission_prompt"] != "Run rm -rf /tmp/test" {
			t.Fatalf("unexpected permission payload: %+v", payload)
		}

		p, ok, err := eng.Threads.GetThreadProjection(ctx, thread.Thread.ID)
		if err != nil || !ok {
			t.Fatalf("GetThreadProjection: ok=%v err=%v", ok, err)
		}
		foundNotice := false
		for _, it := range p.TurnItems {
			if it.Type == domain.TurnItemSystemNotice && strings.Contains(it.Text, "destructive command blocked") {
				foundNotice = true
			}
		}
		if !foundNotice {
			t.Fatalf("expected timeline notice containing denial reason, items=%+v", p.TurnItems)
		}
	})

	t.Run("allow decision approves pending request automatically", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		repoDir := initTestGitRepo(t)
		eng, adapter := openHookTestEngine(t, []config.HookConfig{
			{
				Name:    "allow-reads",
				Event:   domain.HookEventPermissionRequest,
				Command: `printf '{"decision":"allow"}'`,
			},
		})
		adapter.EnqueueScript(mock.TurnScript{
			Approval: &mock.ApprovalScript{
				Kind:   domain.RequestKindFileRead,
				Prompt: "Read README.md",
			},
			TextDeltas: []string{"done"},
		})
		proj, err := eng.Projects.AddProject(ctx, orchestrator.AddProjectInput{Title: "Perm Allow", WorkspaceRoot: repoDir})
		if err != nil {
			t.Fatalf("AddProject: %v", err)
		}
		thread, err := eng.Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
			ProjectID:       proj.ID,
			Title:           "Allow Thread",
			ModelSelection:  domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "mock-1"},
			RuntimeMode:     domain.RuntimeModeApprovalRequired,
			InteractionMode: domain.InteractionModeDefault,
			InitialMessage:  &domain.InitialMessageInput{Text: "read readme"},
		})
		if err != nil {
			t.Fatalf("CreateThread: %v", err)
		}
		waitForHookCondition(t, ctx, "turn completed after hook allow", func() bool {
			p, ok, err := eng.Threads.GetThreadProjection(ctx, thread.Thread.ID)
			return err == nil && ok && len(p.Runs) > 0 && p.Runs[0].Status == domain.RunStatusCompleted
		})
		responses := adapter.Responses()
		if len(responses) != 1 || responses[0].Decision == nil || *responses[0].Decision != domain.ApprovalAccept {
			t.Fatalf("expected single ApprovalAccept response, got %+v", responses)
		}
	})

	t.Run("ask decision falls back to manual user prompt", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		repoDir := initTestGitRepo(t)
		eng, adapter := openHookTestEngine(t, []config.HookConfig{
			{
				Name:    "ask-user",
				Event:   domain.HookEventPermissionRequest,
				Command: `printf '{"decision":"ask"}'`,
			},
		})
		adapter.EnqueueScript(mock.TurnScript{
			Approval: &mock.ApprovalScript{
				Kind:   domain.RequestKindCommand,
				Prompt: "Run git push",
			},
			TextDeltas: []string{"pushed"},
		})
		proj, err := eng.Projects.AddProject(ctx, orchestrator.AddProjectInput{Title: "Perm Ask", WorkspaceRoot: repoDir})
		if err != nil {
			t.Fatalf("AddProject: %v", err)
		}
		thread, err := eng.Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
			ProjectID:       proj.ID,
			Title:           "Ask Thread",
			ModelSelection:  domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "mock-1"},
			RuntimeMode:     domain.RuntimeModeApprovalRequired,
			InteractionMode: domain.InteractionModeDefault,
			InitialMessage:  &domain.InitialMessageInput{Text: "push"},
		})
		if err != nil {
			t.Fatalf("CreateThread: %v", err)
		}

		var pendingReqID domain.RuntimeRequestID
		waitForHookCondition(t, ctx, "ask hook recorded while request stays pending", func() bool {
			p, ok, err := eng.Threads.GetThreadProjection(ctx, thread.Thread.ID)
			if err != nil || !ok {
				return false
			}
			hookRan := false
			for _, it := range p.TurnItems {
				if it.Type == domain.TurnItemCommandExecution && strings.Contains(it.Title, "ask-user") {
					hookRan = true
				}
			}
			if !hookRan {
				return false
			}
			for _, r := range p.RuntimeRequests {
				if r.Status == domain.RuntimeRequestPending {
					pendingReqID = r.ID
					return true
				}
			}
			return false
		})

		accept := domain.ApprovalAccept
		if _, err := eng.Dispatch(ctx, domain.RuntimeRequestRespondCommand{
			BaseCommand: domain.NewBaseCommand(thread.Thread.ID, domain.CmdRuntimeRequestRespond),
			RequestID:   pendingReqID,
			Decision:    &accept,
		}); err != nil {
			t.Fatalf("manual respond: %v", err)
		}
		waitForHookCondition(t, ctx, "turn completed after manual approval", func() bool {
			p, ok, err := eng.Threads.GetThreadProjection(ctx, thread.Thread.ID)
			return err == nil && ok && len(p.Runs) > 0 && p.Runs[0].Status == domain.RunStatusCompleted
		})
	})
}

func TestLifecycleHooksPostToolUseWorktreeJSONAndCappedOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell hook test requires unix sh")
	}
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	repoDir := initTestGitRepo(t)
	outDir := t.TempDir()
	payloadFile := filepath.Join(outDir, "post-payload.json")
	cwdFile := filepath.Join(outDir, "post-cwd.txt")
	countFile := filepath.Join(outDir, "post-count.txt")

	eng, adapter := openHookTestEngine(t, []config.HookConfig{
		{
			Name:    "format-edit",
			Event:   domain.HookEventPostToolUse,
			Matcher: "file_change",
			Command: fmt.Sprintf(`cat > '%s'; pwd > '%s'; echo x >> '%s'; head -c 90000 /dev/zero | tr '\0' 'A'`, payloadFile, cwdFile, countFile),
		},
	})
	adapter.EnqueueScript(mock.TurnScript{
		ToolCalls: []mock.ToolCallScript{
			{
				Type:     domain.TurnItemFileChange,
				ToolName: "Edit",
				FileName: "pkg/example.go",
				ExitCode: 0,
			},
			{
				Type:     domain.TurnItemCommandExecution,
				ToolName: "Bash",
				Command:  "echo ignored",
				ExitCode: 0,
			},
		},
		TextDeltas: []string{"edited"},
	})

	proj, err := eng.Projects.AddProject(ctx, orchestrator.AddProjectInput{
		Title:         "PostToolUse Worktree",
		WorkspaceRoot: repoDir,
	})
	if err != nil {
		t.Fatalf("AddProject: %v", err)
	}
	thread, err := eng.Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
		ProjectID:       proj.ID,
		Title:           "Worktree Hook Thread",
		ModelSelection:  domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "mock-1"},
		RuntimeMode:     domain.RuntimeModeFullAccess,
		InteractionMode: domain.InteractionModeDefault,
		CreateWorktree:  true,
		InitialMessage:  &domain.InitialMessageInput{Text: "edit file"},
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	var hookItem *domain.TurnItem
	var worktreePath string
	waitForHookCondition(t, ctx, "PostToolUse hook recorded", func() bool {
		p, ok, err := eng.Threads.GetThreadProjection(ctx, thread.Thread.ID)
		if err != nil || !ok {
			return false
		}
		worktreePath = p.Thread.WorktreePath
		for i := range p.TurnItems {
			it := &p.TurnItems[i]
			if it.Type == domain.TurnItemCommandExecution && strings.Contains(it.Title, "format-edit") {
				hookItem = it
				return len(p.Runs) > 0 && p.Runs[0].Status == domain.RunStatusCompleted
			}
		}
		return false
	})

	if hookItem == nil || hookItem.Status != domain.TurnItemStatusCompleted || hookItem.ExitCode == nil || *hookItem.ExitCode != 0 {
		t.Fatalf("expected completed hook item with exit 0, got %+v", hookItem)
	}
	if len(hookItem.Output) > 64*1024 {
		t.Fatalf("expected output capped at 64 KiB, got %d bytes", len(hookItem.Output))
	}
	if len(hookItem.Output) != 64*1024 {
		t.Fatalf("expected full 64 KiB capped output, got %d bytes", len(hookItem.Output))
	}

	gotCwdBytes, err := os.ReadFile(cwdFile)
	if err != nil {
		t.Fatalf("read cwd file: %v", err)
	}
	gotCwd, _ := filepath.EvalSymlinks(strings.TrimSpace(string(gotCwdBytes)))
	wantCwd, _ := filepath.EvalSymlinks(worktreePath)
	if gotCwd != wantCwd || wantCwd == "" {
		t.Fatalf("expected PostToolUse hook to run in worktree %q, ran in %q", wantCwd, gotCwd)
	}

	countBytes, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatalf("read count file: %v", err)
	}
	if lines := strings.Split(strings.TrimSpace(string(countBytes)), "\n"); len(lines) != 1 {
		t.Fatalf("expected matcher to run hook only once for file_change, got %d runs", len(lines))
	}

	raw, err := os.ReadFile(payloadFile)
	if err != nil {
		t.Fatalf("read payload file: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("invalid JSON stdin payload: %v", err)
	}
	if payload["event"] != string(domain.HookEventPostToolUse) ||
		payload["thread_id"] != string(thread.Thread.ID) ||
		payload["tool_type"] != string(domain.TurnItemFileChange) {
		t.Fatalf("unexpected PostToolUse stdin payload: %+v", payload)
	}
}

func TestLifecycleHooksPreToolUseAuditModeAndStopHookBlockingAndTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell hook test requires unix sh")
	}
	t.Parallel()

	t.Run("PreToolUse runs in audit-only mode for unprompted tools and Stop blocks on failure", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		repoDir := initTestGitRepo(t)
		eng, adapter := openHookTestEngine(t, []config.HookConfig{
			{
				Name:     "pre-audit",
				Event:    domain.HookEventPreToolUse,
				Matcher:  "Bash",
				Command:  `echo "unsafe command" >&2; exit 2`,
				Blocking: true,
			},
			{
				Name:     "stop-lint",
				Event:    domain.HookEventStop,
				Command:  `echo "lint error on line 42"; exit 1`,
				Blocking: true,
			},
		})
		adapter.EnqueueScript(mock.TurnScript{
			ToolCalls: []mock.ToolCallScript{
				{
					Type:     domain.TurnItemCommandExecution,
					ToolName: "Bash",
					Command:  "echo hi",
					ExitCode: 0,
				},
			},
			TextDeltas: []string{"done"},
		})

		proj, err := eng.Projects.AddProject(ctx, orchestrator.AddProjectInput{Title: "Audit+Stop", WorkspaceRoot: repoDir})
		if err != nil {
			t.Fatalf("AddProject: %v", err)
		}
		thread, err := eng.Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
			ProjectID:       proj.ID,
			Title:           "Audit And Stop Thread",
			ModelSelection:  domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "mock-1"},
			RuntimeMode:     domain.RuntimeModeFullAccess,
			InteractionMode: domain.InteractionModeDefault,
			InitialMessage:  &domain.InitialMessageInput{Text: "run bash"},
		})
		if err != nil {
			t.Fatalf("CreateThread: %v", err)
		}

		waitForHookCondition(t, ctx, "run failed by blocking Stop hook", func() bool {
			p, ok, err := eng.Threads.GetThreadProjection(ctx, thread.Thread.ID)
			return err == nil && ok && len(p.Runs) > 0 && p.Runs[0].Status == domain.RunStatusFailed
		})

		p, ok, err := eng.Threads.GetThreadProjection(ctx, thread.Thread.ID)
		if err != nil || !ok {
			t.Fatalf("GetThreadProjection: ok=%v err=%v", ok, err)
		}
		var sawAuditNotice, sawStopExec, sawStopNotice bool
		for _, it := range p.TurnItems {
			if it.Type == domain.TurnItemSystemNotice && strings.Contains(it.Text, "audit-only mode") {
				sawAuditNotice = true
			}
			if it.Type == domain.TurnItemCommandExecution && strings.Contains(it.Title, "stop-lint") && it.Status == domain.TurnItemStatusFailed && strings.Contains(it.Output, "lint error on line 42") {
				sawStopExec = true
			}
			if it.Type == domain.TurnItemSystemNotice && it.NoticeLevel == "error" && strings.Contains(it.Text, "stop-lint") {
				sawStopNotice = true
			}
		}
		if !sawAuditNotice || !sawStopExec || !sawStopNotice {
			t.Fatalf("missing expected timeline items: audit=%v stopExec=%v stopNotice=%v", sawAuditNotice, sawStopExec, sawStopNotice)
		}
	})

	t.Run("Stop hook enforces timeout_seconds", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		repoDir := initTestGitRepo(t)
		eng, adapter := openHookTestEngine(t, []config.HookConfig{
			{
				Name:           "stop-timeout",
				Event:          domain.HookEventStop,
				Command:        "sleep 10",
				TimeoutSeconds: 1,
				Blocking:       true,
			},
		})
		proj, err := eng.Projects.AddProject(ctx, orchestrator.AddProjectInput{Title: "Stop Timeout", WorkspaceRoot: repoDir})
		if err != nil {
			t.Fatalf("AddProject: %v", err)
		}
		thread, err := eng.Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
			ProjectID:       proj.ID,
			Title:           "Stop Timeout Thread",
			ModelSelection:  domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "mock-1"},
			RuntimeMode:     domain.RuntimeModeFullAccess,
			InteractionMode: domain.InteractionModeDefault,
			InitialMessage:  &domain.InitialMessageInput{Text: "slow stop"},
		})
		if err != nil {
			t.Fatalf("CreateThread: %v", err)
		}

		waitForHookCondition(t, ctx, "run failed by Stop hook timeout", func() bool {
			p, ok, err := eng.Threads.GetThreadProjection(ctx, thread.Thread.ID)
			return err == nil && ok && len(p.Runs) > 0 && p.Runs[0].Status == domain.RunStatusFailed
		})

		p, ok, err := eng.Threads.GetThreadProjection(ctx, thread.Thread.ID)
		if err != nil || !ok {
			t.Fatalf("GetThreadProjection: ok=%v err=%v", ok, err)
		}
		sawTimeout := false
		for _, it := range p.TurnItems {
			if it.Type == domain.TurnItemCommandExecution && strings.Contains(it.Title, "stop-timeout") && strings.Contains(it.Output, "timed out after 1s") {
				sawTimeout = true
			}
		}
		if !sawTimeout {
			t.Fatalf("expected Stop hook timeout output in timeline, items=%+v", p.TurnItems)
		}
	})
}
