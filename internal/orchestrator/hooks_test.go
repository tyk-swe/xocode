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
	"unicode/utf8"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/store"
)

func openHookTestEngine(t *testing.T, globalHooks []config.HookConfig) (*orchestrator.Engine, *mock.Adapter) {
	return openHookTestEngineWithCheckpoints(t, globalHooks, false)
}

func openHookTestEngineWithCheckpoints(t *testing.T, globalHooks []config.HookConfig, enableCheckpoints bool) (*orchestrator.Engine, *mock.Adapter) {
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
		DisableCheckpoints: !enableCheckpoints,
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

func TestLifecycleHooksRepoConfigErrorNoticeAndStopRecovery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell hook test requires unix sh")
	}
	t.Parallel()

	t.Run("invalid xocode.toml surfaces deduplicated error notice without global hooks and concludes run", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		repoDir := initTestGitRepo(t)
		badTOML := "[[hooks]]\nname = \"bad\"\nevent = \"NotARealEvent\"\ncommand = \"true\"\n"
		if err := os.WriteFile(filepath.Join(repoDir, config.RepoConfigFileName), []byte(badTOML), 0o644); err != nil {
			t.Fatal(err)
		}

		eng, adapter := openHookTestEngine(t, nil)
		adapter.EnqueueScript(mock.TurnScript{
			ToolCalls: []mock.ToolCallScript{
				{Type: domain.TurnItemCommandExecution, ToolName: "Bash", Command: "echo one", ExitCode: 0},
				{Type: domain.TurnItemCommandExecution, ToolName: "Bash", Command: "echo two", ExitCode: 0},
			},
			TextDeltas: []string{"finished"},
		})

		proj, err := eng.Projects.AddProject(ctx, orchestrator.AddProjectInput{
			Title:         "Bad Repo Config",
			WorkspaceRoot: repoDir,
		})
		if err != nil {
			t.Fatalf("AddProject: %v", err)
		}
		thread, err := eng.Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
			ProjectID:       proj.ID,
			Title:           "Bad Repo Config Thread",
			ModelSelection:  domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "mock-1"},
			RuntimeMode:     domain.RuntimeModeFullAccess,
			InteractionMode: domain.InteractionModeDefault,
			InitialMessage:  &domain.InitialMessageInput{Text: "run tools"},
		})
		if err != nil {
			t.Fatalf("CreateThread: %v", err)
		}

		waitForHookCondition(t, ctx, "run completed and config error notice recorded", func() bool {
			p, ok, err := eng.Threads.GetThreadProjection(ctx, thread.Thread.ID)
			if err != nil || !ok || len(p.Runs) == 0 || p.Runs[0].Status != domain.RunStatusCompleted {
				return false
			}
			for _, it := range p.TurnItems {
				if it.Type == domain.TurnItemSystemNotice && it.NoticeLevel == "error" && strings.Contains(it.Text, config.RepoConfigFileName) {
					return true
				}
			}
			return false
		})

		p, ok, err := eng.Threads.GetThreadProjection(ctx, thread.Thread.ID)
		if err != nil || !ok {
			t.Fatalf("GetThreadProjection: ok=%v err=%v", ok, err)
		}
		configErrNotices := 0
		for _, it := range p.TurnItems {
			if it.Type == domain.TurnItemSystemNotice && strings.Contains(it.Text, "Failed to load repository hooks") {
				configErrNotices++
			}
		}
		if configErrNotices != 1 {
			t.Fatalf("expected exactly 1 deduplicated config error notice, got %d", configErrNotices)
		}
	})

	t.Run("terminal Stop hook effect failure concludes RunStatusWaiting cleanly", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		repoDir := initTestGitRepo(t)
		gateDir := t.TempDir()
		startedFile := filepath.Join(gateDir, "started")
		releaseFile := filepath.Join(gateDir, "release")
		t.Cleanup(func() { _ = os.WriteFile(releaseFile, []byte("go"), 0o644) })

		eng, adapter := openHookTestEngine(t, []config.HookConfig{
			{
				Name:    "stop-gate",
				Event:   domain.HookEventStop,
				Command: fmt.Sprintf(`touch '%s'; while [ ! -f '%s' ]; do sleep 0.02; done`, startedFile, releaseFile),
			},
		})
		proj, err := eng.Projects.AddProject(ctx, orchestrator.AddProjectInput{
			Title:         "Stop Effect Failure",
			WorkspaceRoot: repoDir,
		})
		if err != nil {
			t.Fatalf("AddProject: %v", err)
		}
		thread, err := eng.Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
			ProjectID:       proj.ID,
			Title:           "Stop Waiting Recovery Thread",
			ModelSelection:  domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "mock-1"},
			RuntimeMode:     domain.RuntimeModeFullAccess,
			InteractionMode: domain.InteractionModeDefault,
			InitialMessage:  &domain.InitialMessageInput{Text: "trigger stop"},
		})
		if err != nil {
			t.Fatalf("CreateThread: %v", err)
		}

		var runID domain.RunID
		waitForHookCondition(t, ctx, "run waiting on stop hook", func() bool {
			if _, statErr := os.Stat(startedFile); statErr != nil {
				return false
			}
			p, ok, err := eng.Threads.GetThreadProjection(ctx, thread.Thread.ID)
			if err != nil || !ok || len(p.Runs) == 0 || p.Runs[0].Status != domain.RunStatusWaiting {
				return false
			}
			runID = p.Runs[0].ID
			return true
		})

		if err := eng.Runs.RecordEffectOutcome(ctx, orchestrator.EffectOutcome{
			EffectID:  domain.NewEffectID(),
			ThreadID:  thread.Thread.ID,
			Type:      domain.EffectLifecycleHookRun,
			HookEvent: domain.HookEventStop,
			Succeeded: false,
			RunID:     &runID,
			Error:     "workspace directory unavailable",
		}); err != nil {
			t.Fatalf("RecordEffectOutcome: %v", err)
		}

		p, ok, err := eng.Threads.GetThreadProjection(ctx, thread.Thread.ID)
		if err != nil || !ok {
			t.Fatalf("GetThreadProjection: ok=%v err=%v", ok, err)
		}
		if p.Runs[0].Status != domain.RunStatusCompleted {
			t.Fatalf("expected waiting run to conclude as completed on Stop hook effect failure, got %s", p.Runs[0].Status)
		}
		sawErrNotice := false
		for _, it := range p.TurnItems {
			if it.Type == domain.TurnItemSystemNotice && it.NoticeLevel == "error" && strings.Contains(it.Text, "workspace directory unavailable") {
				sawErrNotice = true
			}
		}
		if !sawErrNotice {
			t.Fatalf("expected error notice for Stop hook effect failure, items=%+v", p.TurnItems)
		}
	})
}

func TestLifecycleHooksBlockedStopStillCapturesCheckpoint(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell hook test requires unix sh")
	}
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	repoDir := initTestGitRepo(t)
	eng, adapter := openHookTestEngineWithCheckpoints(t, []config.HookConfig{
		{
			Name:    "mutate-file-during-turn",
			Event:   domain.HookEventPostToolUse,
			Matcher: "file_change",
			Command: `printf "turn edit\n" > turn-change.txt`,
		},
		{
			Name:     "stop-blocker",
			Event:    domain.HookEventStop,
			Command:  `echo "verification failed"; exit 1`,
			Blocking: true,
		},
	}, true)

	adapter.EnqueueScript(mock.TurnScript{
		ToolCalls: []mock.ToolCallScript{
			{
				Type:     domain.TurnItemFileChange,
				ToolName: "Edit",
				FileName: "turn-change.txt",
				ExitCode: 0,
			},
		},
		TextDeltas: []string{"wrote file"},
	})

	proj, err := eng.Projects.AddProject(ctx, orchestrator.AddProjectInput{
		Title:         "Blocked Stop Checkpoint",
		WorkspaceRoot: repoDir,
	})
	if err != nil {
		t.Fatalf("AddProject: %v", err)
	}
	thread, err := eng.Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
		ProjectID:       proj.ID,
		Title:           "Blocked Stop Checkpoint Thread",
		ModelSelection:  domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "mock-1"},
		RuntimeMode:     domain.RuntimeModeFullAccess,
		InteractionMode: domain.InteractionModeDefault,
		InitialMessage:  &domain.InitialMessageInput{Text: "edit file"},
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	var cpID domain.CheckpointID
	waitForHookCondition(t, ctx, "failed run has captured checkpoint", func() bool {
		p, ok, err := eng.Threads.GetThreadProjection(ctx, thread.Thread.ID)
		if err != nil || !ok || len(p.Runs) == 0 {
			return false
		}
		if p.Runs[0].Status != domain.RunStatusFailed || p.Runs[0].CheckpointID == nil {
			return false
		}
		for _, cp := range p.Checkpoints {
			if cp.ID == *p.Runs[0].CheckpointID && cp.Status == domain.CheckpointStatusReady && cp.OrdinalWithinScope > 0 {
				cpID = cp.ID
				return true
			}
		}
		return false
	})

	diff, err := eng.Checkpoints.DiffCheckpoint(ctx, thread.Thread.ID, cpID, false)
	if err != nil {
		t.Fatalf("DiffCheckpoint: %v", err)
	}
	if !strings.Contains(diff.Patch, "turn-change.txt") {
		t.Fatalf("expected checkpoint diff to include turn-change.txt, got patch=%q", diff.Patch)
	}
}

func TestLifecycleHooksPreToolUseAndPermissionRequestOrdering(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell hook test requires unix sh")
	}
	t.Parallel()

	runCase := func(
		t *testing.T,
		preCmd string,
		permCmd string,
		wantDecision domain.ApprovalDecision,
		wantFeedback string,
		wantPermExecuted bool,
	) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		repoDir := initTestGitRepo(t)
		gateDir := t.TempDir()
		gateStarted := filepath.Join(gateDir, "gate-started")
		gateRelease := filepath.Join(gateDir, "gate-release")
		permRan := filepath.Join(gateDir, "perm-ran")
		t.Cleanup(func() { _ = os.WriteFile(gateRelease, []byte("go"), 0o644) })

		eng, adapter := openHookTestEngine(t, []config.HookConfig{
			{
				Name:    "lane-gate",
				Event:   domain.HookEventPreToolUse,
				Matcher: "GateTool",
				Command: fmt.Sprintf(`touch '%s'; while [ ! -f '%s' ]; do sleep 0.02; done`, gateStarted, gateRelease),
			},
			{
				Name:    "pre-check",
				Event:   domain.HookEventPreToolUse,
				Matcher: "Bash",
				Command: preCmd,
			},
			{
				Name:    "perm-check",
				Event:   domain.HookEventPermissionRequest,
				Matcher: "Bash",
				Command: fmt.Sprintf(`touch '%s'; %s`, permRan, permCmd),
			},
		})

		proj, err := eng.Projects.AddProject(ctx, orchestrator.AddProjectInput{
			Title:         "Pre+Perm Ordering",
			WorkspaceRoot: repoDir,
		})
		if err != nil {
			t.Fatalf("AddProject: %v", err)
		}
		thread, err := eng.Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
			ProjectID:       proj.ID,
			Title:           "Ordering Thread",
			ModelSelection:  domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "mock-1"},
			RuntimeMode:     domain.RuntimeModeApprovalRequired,
			InteractionMode: domain.InteractionModeDefault,
		})
		if err != nil {
			t.Fatalf("CreateThread: %v", err)
		}

		gateItemID := domain.NewTurnItemID()
		if err := eng.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
			Type:     provider.EventTurnItemUpdated,
			ThreadID: thread.Thread.ID,
			TurnItem: &domain.TurnItem{
				ID:       gateItemID,
				Type:     domain.TurnItemDynamicTool,
				ThreadID: thread.Thread.ID,
				ToolName: "GateTool",
				Status:   domain.TurnItemStatusRunning,
			},
		}); err != nil {
			t.Fatalf("ingest gate tool: %v", err)
		}
		waitForHookCondition(t, ctx, "lane gate running", func() bool {
			_, err := os.Stat(gateStarted)
			return err == nil
		})

		toolItemID := domain.NewTurnItemID()
		reqID := domain.NewRuntimeRequestID()
		nodeID := domain.NewNodeID()
		if err := eng.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
			Type:     provider.EventTurnItemUpdated,
			ThreadID: thread.Thread.ID,
			TurnItem: &domain.TurnItem{
				ID:       toolItemID,
				Type:     domain.TurnItemCommandExecution,
				ThreadID: thread.Thread.ID,
				ToolName: "Bash",
				Command:  "rm -rf /tmp/demo",
				Status:   domain.TurnItemStatusRunning,
			},
		}); err != nil {
			t.Fatalf("ingest bash tool: %v", err)
		}
		if err := eng.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
			Type:     provider.EventRuntimeRequestUpdate,
			ThreadID: thread.Thread.ID,
			RuntimeRequest: &domain.RuntimeRequest{
				ID:         reqID,
				ThreadID:   thread.Thread.ID,
				NodeID:     nodeID,
				ToolItemID: &toolItemID,
				Kind:       domain.RequestKindCommand,
				Status:     domain.RuntimeRequestPending,
				Prompt:     "Run rm -rf /tmp/demo",
				CreatedAt:  time.Now().UTC(),
			},
		}); err != nil {
			t.Fatalf("ingest runtime request: %v", err)
		}

		if err := os.WriteFile(gateRelease, []byte("go"), 0o644); err != nil {
			t.Fatal(err)
		}

		var resolved domain.RuntimeRequest
		waitForHookCondition(t, ctx, "linked runtime request resolved", func() bool {
			p, ok, err := eng.Threads.GetThreadProjection(ctx, thread.Thread.ID)
			if err != nil || !ok {
				return false
			}
			for _, r := range p.RuntimeRequests {
				if r.ID == reqID && r.Status == domain.RuntimeRequestResolved {
					resolved = r
					return true
				}
			}
			return false
		})

		if resolved.Decision == nil || *resolved.Decision != wantDecision {
			t.Fatalf("expected decision %q, got %+v", wantDecision, resolved.Decision)
		}
		if wantFeedback != "" && resolved.Feedback != wantFeedback {
			t.Fatalf("expected feedback %q, got %q", wantFeedback, resolved.Feedback)
		}
		_, permErr := os.Stat(permRan)
		if wantPermExecuted && permErr != nil {
			t.Fatalf("expected PermissionRequest hook to execute, stat err=%v", permErr)
		}
		if !wantPermExecuted && !os.IsNotExist(permErr) {
			t.Fatalf("expected PermissionRequest hook to be skipped after PreToolUse denial, stat err=%v", permErr)
		}
	}

	t.Run("PreToolUse exit 0 without decision lets PermissionRequest run and decide", func(t *testing.T) {
		t.Parallel()
		runCase(
			t,
			`true`,
			`printf '{"decision":"deny","reason":"blocked by permission hook"}'`,
			domain.ApprovalDecline,
			"blocked by permission hook",
			true,
		)
	})

	t.Run("PreToolUse explicit allow does not bypass matching PermissionRequest hook", func(t *testing.T) {
		t.Parallel()
		runCase(
			t,
			`printf '{"decision":"allow"}'`,
			`printf '{"decision":"deny","reason":"permission hook overrides pre allow"}'`,
			domain.ApprovalDecline,
			"permission hook overrides pre allow",
			true,
		)
	})

	t.Run("PreToolUse deny resolves linked request and skips PermissionRequest hook", func(t *testing.T) {
		t.Parallel()
		runCase(
			t,
			`printf '{"decision":"deny","reason":"blocked by pre hook"}'`,
			`printf '{"decision":"allow"}'`,
			domain.ApprovalDecline,
			"blocked by pre hook",
			false,
		)
	})
}

func TestLifecycleHooksCappedOutputPreservesValidUTF8(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell hook test requires unix sh")
	}
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	repoDir := initTestGitRepo(t)
	utf8File := filepath.Join(t.TempDir(), "multibyte.txt")
	if err := os.WriteFile(utf8File, []byte(strings.Repeat("한", 25000)), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, adapter := openHookTestEngine(t, []config.HookConfig{
		{
			Name:    "utf8-output",
			Event:   domain.HookEventStop,
			Command: fmt.Sprintf(`cat '%s'`, utf8File),
		},
	})
	proj, err := eng.Projects.AddProject(ctx, orchestrator.AddProjectInput{
		Title:         "UTF8 Output",
		WorkspaceRoot: repoDir,
	})
	if err != nil {
		t.Fatalf("AddProject: %v", err)
	}
	thread, err := eng.Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
		ProjectID:       proj.ID,
		Title:           "UTF8 Hook Output Thread",
		ModelSelection:  domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "mock-1"},
		RuntimeMode:     domain.RuntimeModeFullAccess,
		InteractionMode: domain.InteractionModeDefault,
		InitialMessage:  &domain.InitialMessageInput{Text: "emit utf8"},
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	var hookItem *domain.TurnItem
	waitForHookCondition(t, ctx, "utf8 hook recorded", func() bool {
		p, ok, err := eng.Threads.GetThreadProjection(ctx, thread.Thread.ID)
		if err != nil || !ok || len(p.Runs) == 0 || p.Runs[0].Status != domain.RunStatusCompleted {
			return false
		}
		for i := range p.TurnItems {
			if p.TurnItems[i].Type == domain.TurnItemCommandExecution && strings.Contains(p.TurnItems[i].Title, "utf8-output") {
				hookItem = &p.TurnItems[i]
				return true
			}
		}
		return false
	})

	if hookItem == nil {
		t.Fatal("expected hook execution item")
	}
	if len(hookItem.Output) > 64*1024 || len(hookItem.Output) < 64*1024-4 {
		t.Fatalf("expected output near 64 KiB cap, got %d bytes", len(hookItem.Output))
	}
	if !utf8.ValidString(hookItem.Output) {
		t.Fatalf("capped hook output split a UTF-8 rune at boundary (len=%d)", len(hookItem.Output))
	}
}
