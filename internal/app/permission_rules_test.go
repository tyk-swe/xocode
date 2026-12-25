package app_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
)

func TestAppPermissionRulesEndToEndTrustAndAlwaysAllowAcrossProviders(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	homeDir := t.TempDir()
	repoDir := t.TempDir()

	globalTOML := `
[[permission_rules]]
name = "deny-rm-rf"
action = "deny"
kind = "command"
command_prefix = "rm -rf"
`
	if err := os.WriteFile(config.ConfigPath(homeDir), []byte(globalTOML), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}
	repoTOML := `
[[permission_rules]]
name = "repo-allow-lint"
action = "allow"
kind = "command"
command_prefix = "make lint"

[[permission_rules]]
name = "repo-deny-force-push"
action = "deny"
kind = "command"
command_prefix = "git push --force"
`
	if err := os.WriteFile(config.RepoConfigPath(repoDir), []byte(repoTOML), 0o600); err != nil {
		t.Fatalf("write xocode.toml: %v", err)
	}

	claudeMock := mock.New(mock.WithInstanceID("claude"), mock.WithDriver(domain.DriverClaude))
	codexMock := mock.New(mock.WithInstanceID("codex"), mock.WithDriver(domain.DriverCodex))

	a, err := app.Open(ctx,
		app.WithHomeDir(homeDir),
		app.WithDisableCheckpoints(true),
		app.WithExtraAdapters(claudeMock, codexMock),
	)
	if err != nil {
		t.Fatalf("app.Open: %v", err)
	}
	defer a.Close(ctx)

	proj, _, err := a.EnsureProject(ctx, repoDir)
	if err != nil {
		t.Fatalf("EnsureProject: %v", err)
	}

	rules, err := a.ListPermissionRules(ctx, proj.ID)
	if err != nil {
		t.Fatalf("ListPermissionRules: %v", err)
	}
	if !slices.ContainsFunc(rules, func(r domain.ResolvedPermissionRule) bool {
		return r.Rule.Name == "repo-allow-lint" && r.Untrusted && !r.Active
	}) {
		t.Fatalf("expected repo-allow-lint to start untrusted and inactive, got %+v", rules)
	}
	if !slices.ContainsFunc(rules, func(r domain.ResolvedPermissionRule) bool {
		return r.Rule.Name == "repo-deny-force-push" && r.Active && !r.Untrusted
	}) {
		t.Fatalf("expected repo-deny-force-push to be active immediately without trust, got %+v", rules)
	}

	newThread := func(providerID domain.ProviderInstanceID) domain.ThreadProjection {
		projThread, err := a.CreateThread(ctx, app.CreateThreadInput{
			ProjectID:       proj.ID,
			Title:           "Thread " + string(providerID),
			ModelSelection:  domain.ModelSelection{InstanceID: providerID, Model: "mock-model"},
			RuntimeMode:     domain.RuntimeModeApprovalRequired,
			InteractionMode: domain.InteractionModeDefault,
		})
		if err != nil {
			t.Fatalf("CreateThread(%s): %v", providerID, err)
		}
		return projThread
	}

	ingestCommand := func(tid domain.ThreadID, command string) domain.RuntimeRequestID {
		now := time.Now().UTC()
		itemID := domain.NewTurnItemID()
		reqID := domain.NewRuntimeRequestID()
		nodeID := domain.NewNodeID()
		if err := a.Engine().Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
			Type:      provider.EventTurnItemUpdated,
			ThreadID:  tid,
			Timestamp: now,
			TurnItem: &domain.TurnItem{
				ID:       itemID,
				Type:     domain.TurnItemCommandExecution,
				ThreadID: tid,
				NodeID:   &nodeID,
				Status:   domain.TurnItemStatusRunning,
				Command:  command,
			},
		}); err != nil {
			t.Fatalf("ingest turn item: %v", err)
		}
		if err := a.Engine().Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
			Type:      provider.EventRuntimeRequestUpdate,
			ThreadID:  tid,
			Timestamp: now,
			RuntimeRequest: &domain.RuntimeRequest{
				ID:         reqID,
				ThreadID:   tid,
				NodeID:     nodeID,
				ToolItemID: &itemID,
				Kind:       domain.RequestKindCommand,
				Status:     domain.RuntimeRequestPending,
				Prompt:     "Run command: " + command,
				CreatedAt:  now,
			},
		}); err != nil {
			t.Fatalf("ingest runtime request: %v", err)
		}
		return reqID
	}

	getReq := func(tid domain.ThreadID, reqID domain.RuntimeRequestID) domain.RuntimeRequest {
		p, ok, err := a.GetThread(ctx, tid)
		if err != nil || !ok {
			t.Fatalf("GetThread: ok=%v err=%v", ok, err)
		}
		idx := slices.IndexFunc(p.RuntimeRequests, func(r domain.RuntimeRequest) bool { return r.ID == reqID })
		if idx < 0 {
			t.Fatalf("request %s not found", reqID)
		}
		return p.RuntimeRequests[idx]
	}

	t1 := newThread("claude")
	untrustedReqID := ingestCommand(t1.Thread.ID, "make lint")
	if req := getReq(t1.Thread.ID, untrustedReqID); req.Status != domain.RuntimeRequestPending {
		t.Fatalf("untrusted xocode.toml allow rule must not auto-approve, got %+v", req)
	}

	denyReqID := ingestCommand(t1.Thread.ID, "git push --force origin main")
	if req := getReq(t1.Thread.ID, denyReqID); req.Status != domain.RuntimeRequestResolved || req.Decision == nil || *req.Decision != domain.ApprovalDecline || !strings.Contains(req.Feedback, "repo-deny-force-push") {
		t.Fatalf("expected repo deny rule to auto-decline before trust, got %+v", req)
	}

	if _, err := a.TrustProjectRepoScripts(ctx, proj.ID, false); err != nil {
		t.Fatalf("TrustProjectRepoScripts: %v", err)
	}
	trustedReqID := ingestCommand(t1.Thread.ID, "make lint")
	if req := getReq(t1.Thread.ID, trustedReqID); req.Status != domain.RuntimeRequestResolved || req.Decision == nil || *req.Decision != domain.ApprovalAccept {
		t.Fatalf("expected trusted xocode.toml allow rule to auto-approve, got %+v", req)
	}

	cmdReqID := ingestCommand(t1.Thread.ID, "go test ./...")
	if req := getReq(t1.Thread.ID, cmdReqID); req.Status != domain.RuntimeRequestPending {
		t.Fatalf("expected initial go test prompt to be pending, got %+v", req)
	}
	always := domain.ApprovalAcceptAlways
	if _, err := a.Submit(ctx, domain.RuntimeRequestRespondCommand{
		BaseCommand: domain.BaseCommand{ThreadID: t1.Thread.ID, CommandID: domain.NewCommandID(), Type: domain.CmdRuntimeRequestRespond},
		RequestID:   cmdReqID,
		Decision:    &always,
	}); err != nil {
		t.Fatalf("Submit Always allow: %v", err)
	}

	for _, provID := range []domain.ProviderInstanceID{"claude", "codex"} {
		nextThread := newThread(provID)
		nextReqID := ingestCommand(nextThread.Thread.ID, "go test ./internal/...")
		if req := getReq(nextThread.Thread.ID, nextReqID); req.Status != domain.RuntimeRequestResolved || req.Decision == nil || *req.Decision != domain.ApprovalAccept {
			t.Fatalf("expected saved Always allow rule to auto-approve in new %s thread, got %+v", provID, req)
		}
	}

	savedRule := domain.PermissionRule{Action: domain.PermissionRuleAllow, Kind: domain.RequestKindCommand, CommandPrefix: "go test"}
	if _, err := a.RemovePermissionRule(ctx, proj.ID, domain.PermissionRuleTierProject, savedRule); err != nil {
		t.Fatalf("RemovePermissionRule(project): %v", err)
	}
	afterRemoveThread := newThread("codex")
	afterRemoveReqID := ingestCommand(afterRemoveThread.Thread.ID, "go test ./...")
	if req := getReq(afterRemoveThread.Thread.ID, afterRemoveReqID); req.Status != domain.RuntimeRequestPending {
		t.Fatalf("expected go test to prompt again after removing rule, got %+v", req)
	}

	if _, err := a.AddPermissionRule(ctx, proj.ID, domain.PermissionRuleTierGlobal, domain.PermissionRule{
		Name:          "global-git-status",
		Action:        domain.PermissionRuleAllow,
		Kind:          domain.RequestKindCommand,
		CommandPrefix: "git status",
	}); err != nil {
		t.Fatalf("AddPermissionRule(global): %v", err)
	}
	reloadedCfg, err := config.LoadFromDir(homeDir)
	if err != nil {
		t.Fatalf("LoadFromDir: %v", err)
	}
	if !slices.ContainsFunc(reloadedCfg.PermissionRules, func(r domain.PermissionRule) bool { return r.Name == "global-git-status" }) {
		t.Fatalf("expected global rule persisted to config.toml, got %+v", reloadedCfg.PermissionRules)
	}
	if _, err := a.RemovePermissionRule(ctx, proj.ID, domain.PermissionRuleTierRepo, domain.PermissionRule{Name: "repo-allow-lint"}); err == nil {
		t.Fatal("expected removing repo rule to return error")
	}
	_ = filepath.Join(homeDir, config.ConfigFileName)
}

func TestAppPermissionRulesFailClosedOnInvalidRepoConfigAndNoSilentGlobalEscalation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	homeDir := t.TempDir()
	repoDir := t.TempDir()

	globalTOML := `
[[permission_rules]]
name = "global-allow-go-test"
action = "allow"
kind = "command"
command_prefix = "go test"

[[permission_rules]]
name = "global-deny-rm-rf"
action = "deny"
kind = "command"
command_prefix = "rm -rf"
`
	if err := os.WriteFile(config.ConfigPath(homeDir), []byte(globalTOML), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}

	claudeMock := mock.New(mock.WithInstanceID("claude"), mock.WithDriver(domain.DriverClaude))
	a, err := app.Open(ctx,
		app.WithHomeDir(homeDir),
		app.WithDisableCheckpoints(true),
		app.WithExtraAdapters(claudeMock),
	)
	if err != nil {
		t.Fatalf("app.Open: %v", err)
	}
	defer a.Close(ctx)

	proj, _, err := a.EnsureProject(ctx, repoDir)
	if err != nil {
		t.Fatalf("EnsureProject: %v", err)
	}
	if _, err := a.AddPermissionRule(ctx, proj.ID, domain.PermissionRuleTierProject, domain.PermissionRule{
		Name:          "project-allow-git-status",
		Action:        domain.PermissionRuleAllow,
		Kind:          domain.RequestKindCommand,
		CommandPrefix: "git status",
	}); err != nil {
		t.Fatalf("AddPermissionRule(project): %v", err)
	}

	thread, err := a.CreateThread(ctx, app.CreateThreadInput{
		ProjectID:       proj.ID,
		Title:           "Invalid repo config",
		ModelSelection:  domain.ModelSelection{InstanceID: "claude", Model: "mock-model"},
		RuntimeMode:     domain.RuntimeModeApprovalRequired,
		InteractionMode: domain.InteractionModeDefault,
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	if err := os.WriteFile(config.RepoConfigPath(repoDir), []byte("[[permission_rules]\nbroken toml = [\n"), 0o600); err != nil {
		t.Fatalf("write broken xocode.toml: %v", err)
	}

	ingest := func(command string) domain.RuntimeRequest {
		now := time.Now().UTC()
		itemID := domain.NewTurnItemID()
		reqID := domain.NewRuntimeRequestID()
		nodeID := domain.NewNodeID()
		if err := a.Engine().Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
			Type:      provider.EventTurnItemUpdated,
			ThreadID:  thread.Thread.ID,
			Timestamp: now,
			TurnItem: &domain.TurnItem{
				ID:       itemID,
				Type:     domain.TurnItemCommandExecution,
				ThreadID: thread.Thread.ID,
				NodeID:   &nodeID,
				Status:   domain.TurnItemStatusRunning,
				Command:  command,
			},
		}); err != nil {
			t.Fatalf("ingest turn item: %v", err)
		}
		if err := a.Engine().Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
			Type:      provider.EventRuntimeRequestUpdate,
			ThreadID:  thread.Thread.ID,
			Timestamp: now,
			RuntimeRequest: &domain.RuntimeRequest{
				ID:         reqID,
				ThreadID:   thread.Thread.ID,
				NodeID:     nodeID,
				ToolItemID: &itemID,
				Kind:       domain.RequestKindCommand,
				Status:     domain.RuntimeRequestPending,
				Prompt:     "Run command: " + command,
				CreatedAt:  now,
			},
		}); err != nil {
			t.Fatalf("ingest runtime request: %v", err)
		}
		p, ok, err := a.GetThread(ctx, thread.Thread.ID)
		if err != nil || !ok {
			t.Fatalf("GetThread: ok=%v err=%v", ok, err)
		}
		idx := slices.IndexFunc(p.RuntimeRequests, func(r domain.RuntimeRequest) bool { return r.ID == reqID })
		if idx < 0 {
			t.Fatalf("request %s not found", reqID)
		}
		return p.RuntimeRequests[idx]
	}

	if req := ingest("go test ./..."); req.Status != domain.RuntimeRequestPending {
		t.Fatalf("global allow rule must fail closed when xocode.toml is invalid, got %+v", req)
	}
	if req := ingest("git status"); req.Status != domain.RuntimeRequestPending {
		t.Fatalf("project allow rule must fail closed when xocode.toml is invalid, got %+v", req)
	}
	if req := ingest("rm -rf /tmp/foo"); req.Status != domain.RuntimeRequestResolved || req.Decision == nil || *req.Decision != domain.ApprovalDecline {
		t.Fatalf("global deny rule must remain active when xocode.toml is invalid, got %+v", req)
	}

	missingProjectID := domain.ProjectID("prj_does_not_exist")
	escalatedRule := domain.PermissionRule{
		Name:          "should-not-become-global",
		Action:        domain.PermissionRuleAllow,
		Kind:          domain.RequestKindCommand,
		CommandPrefix: "make build",
	}
	if _, err := a.SavePermissionRule(ctx, missingProjectID, escalatedRule); err == nil {
		t.Fatal("SavePermissionRule must return an error when project save fails instead of falling back to global")
	}
	reloadedCfg, err := config.LoadFromDir(homeDir)
	if err != nil {
		t.Fatalf("LoadFromDir: %v", err)
	}
	if slices.ContainsFunc(reloadedCfg.PermissionRules, func(r domain.PermissionRule) bool {
		return r.CommandPrefix == "make build"
	}) {
		t.Fatalf("failed project save must never silently persist to global config, got %+v", reloadedCfg.PermissionRules)
	}
}
