package orchestrator

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/store"
)

type memoryPermissionRuleManager struct {
	mu            sync.Mutex
	rules         []domain.ResolvedPermissionRule
	workspaceRoot string
}

func (m *memoryPermissionRuleManager) ResolvePermissionRules(_ context.Context, _ domain.ProjectID) ([]domain.ResolvedPermissionRule, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.rules), m.workspaceRoot, nil
}

func (m *memoryPermissionRuleManager) SavePermissionRule(_ context.Context, _ domain.ProjectID, rule domain.PermissionRule) (domain.PermissionRuleTier, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rules = append(m.rules, domain.ResolvedPermissionRule{
		Rule:   rule.Normalized(),
		Tier:   domain.PermissionRuleTierProject,
		Active: true,
	})
	return domain.PermissionRuleTierProject, nil
}

func TestOrchestratorPermissionRulesAutoResolveDenyPrecedenceAndGuardrails(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	reg := provider.NewRegistry()
	mockAdapter := mock.New()
	if err := reg.Register(mockAdapter); err != nil {
		t.Fatalf("Register: %v", err)
	}

	ruleMgr := &memoryPermissionRuleManager{
		workspaceRoot: t.TempDir(),
		rules: []domain.ResolvedPermissionRule{
			{
				Rule:   domain.PermissionRule{Name: "allow-go-test", Action: domain.PermissionRuleAllow, Kind: domain.RequestKindCommand, CommandPrefix: "go test"},
				Tier:   domain.PermissionRuleTierGlobal,
				Active: true,
			},
			{
				Rule:   domain.PermissionRule{Name: "block-rm-rf", Action: domain.PermissionRuleDeny, Kind: domain.RequestKindCommand, CommandPrefix: "rm -rf"},
				Tier:   domain.PermissionRuleTierGlobal,
				Active: true,
			},
			{
				Rule:   domain.PermissionRule{Name: "deny-go-test-race", Action: domain.PermissionRuleDeny, Kind: domain.RequestKindCommand, CommandPrefix: "go test -race"},
				Tier:   domain.PermissionRuleTierProject,
				Active: true,
			},
			{
				Rule:      domain.PermissionRule{Name: "untrusted-lint", Action: domain.PermissionRuleAllow, Kind: domain.RequestKindCommand, CommandPrefix: "make lint"},
				Tier:      domain.PermissionRuleTierRepo,
				Active:    false,
				Untrusted: true,
			},
		},
	}

	now := time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC)
	eng, err := NewEngine(EngineConfig{
		Store:              st,
		Registry:           reg,
		DisableCheckpoints: true,
		Clock:              func() time.Time { return now },
		PermissionRules:    ruleMgr,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close(ctx)

	projID := domain.ProjectID("prj_perm_rules")
	if err := st.Projects().Upsert(ctx, domain.Project{
		ID:            projID,
		Title:         "Perm Rules",
		WorkspaceRoot: ruleMgr.workspaceRoot,
		CreatedAt:     now,
		UpdatedAt:     now,
	}); err != nil {
		t.Fatalf("Upsert project: %v", err)
	}

	seedThread := func(runtimeMode domain.RuntimeMode, interactionMode domain.InteractionMode, ceiling *domain.PermissionCeiling) (domain.ThreadID, domain.RunID, domain.NodeID) {
		tid := domain.NewThreadID()
		rid := domain.NewRunID()
		nid := domain.NewNodeID()
		if err := st.Projections().Upsert(ctx, domain.ThreadProjection{
			Thread: domain.AppThread{
				ID:                 tid,
				ProjectID:          projID,
				Title:              "Perm test",
				ProviderInstanceID: mockAdapter.InstanceID(),
				ModelSelection:     domain.ModelSelection{InstanceID: mockAdapter.InstanceID(), Model: "mock-1"},
				RuntimeMode:        runtimeMode,
				InteractionMode:    interactionMode,
				CreatedAt:          now,
				UpdatedAt:          now,
			},
			Runs: []domain.Run{{
				ID:                rid,
				ThreadID:          tid,
				Ordinal:           1,
				Status:            domain.RunStatusRunning,
				RootNodeID:        &nid,
				PermissionCeiling: ceiling,
				RequestedAt:       now,
			}},
			UpdatedAt: now,
		}, 1); err != nil {
			t.Fatalf("Upsert projection: %v", err)
		}
		return tid, rid, nid
	}

	ingestCommandRequest := func(tid domain.ThreadID, rid domain.RunID, nid domain.NodeID, command string) domain.RuntimeRequestID {
		itemID := domain.NewTurnItemID()
		reqID := domain.NewRuntimeRequestID()
		if err := eng.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
			Type:      provider.EventTurnItemUpdated,
			ThreadID:  tid,
			RunID:     &rid,
			Timestamp: now,
			TurnItem: &domain.TurnItem{
				ID:       itemID,
				Type:     domain.TurnItemCommandExecution,
				ThreadID: tid,
				RunID:    &rid,
				NodeID:   &nid,
				Status:   domain.TurnItemStatusRunning,
				Command:  command,
			},
		}); err != nil {
			t.Fatalf("ingest turn item: %v", err)
		}
		if err := eng.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
			Type:      provider.EventRuntimeRequestUpdate,
			ThreadID:  tid,
			RunID:     &rid,
			Timestamp: now,
			RuntimeRequest: &domain.RuntimeRequest{
				ID:         reqID,
				ThreadID:   tid,
				RunID:      &rid,
				NodeID:     nid,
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

	t.Run("allow rule auto-approves with completed system notice and outbox effect", func(t *testing.T) {
		tid, rid, nid := seedThread(domain.RuntimeModeApprovalRequired, domain.InteractionModeDefault, nil)
		reqID := ingestCommandRequest(tid, rid, nid, "go test ./...")

		proj, ok, err := st.Projections().Get(ctx, tid)
		if err != nil || !ok {
			t.Fatalf("Get projection: ok=%v err=%v", ok, err)
		}
		req := findByID(proj.RuntimeRequests, reqID, func(r domain.RuntimeRequest) domain.RuntimeRequestID { return r.ID })
		if req == nil || req.Status != domain.RuntimeRequestResolved || req.Decision == nil || *req.Decision != domain.ApprovalAccept {
			t.Fatalf("expected auto-allowed resolved request, got %+v", req)
		}
		hasNotice := slices.ContainsFunc(proj.TurnItems, func(it domain.TurnItem) bool {
			return it.Type == domain.TurnItemSystemNotice && it.Status == domain.TurnItemStatusCompleted && strings.Contains(it.Text, "allow-go-test")
		})
		if !hasNotice {
			t.Fatalf("expected completed system notice naming allow-go-test, got items %+v", proj.TurnItems)
		}
	})

	t.Run("deny overrides allow and logs matched deny rule", func(t *testing.T) {
		tid, rid, nid := seedThread(domain.RuntimeModeApprovalRequired, domain.InteractionModeDefault, nil)
		reqID := ingestCommandRequest(tid, rid, nid, "go test -race ./...")

		proj, ok, err := st.Projections().Get(ctx, tid)
		if err != nil || !ok {
			t.Fatalf("Get projection: ok=%v err=%v", ok, err)
		}
		req := findByID(proj.RuntimeRequests, reqID, func(r domain.RuntimeRequest) domain.RuntimeRequestID { return r.ID })
		if req == nil || req.Status != domain.RuntimeRequestResolved || req.Decision == nil || *req.Decision != domain.ApprovalDecline {
			t.Fatalf("expected auto-declined request, got %+v", req)
		}
		if !strings.Contains(req.Feedback, "deny-go-test-race") {
			t.Fatalf("expected decline feedback to name deny-go-test-race, got %q", req.Feedback)
		}
	})

	t.Run("chained command with rm -rf is denied and chained unmatched stays pending", func(t *testing.T) {
		tid, rid, nid := seedThread(domain.RuntimeModeApprovalRequired, domain.InteractionModeDefault, nil)
		deniedID := ingestCommandRequest(tid, rid, nid, "go test ./... && rm -rf /tmp/foo")
		pendingID := ingestCommandRequest(tid, rid, nid, "go test ./... && curl https://example.com")

		proj, _, _ := st.Projections().Get(ctx, tid)
		denied := findByID(proj.RuntimeRequests, deniedID, func(r domain.RuntimeRequest) domain.RuntimeRequestID { return r.ID })
		if denied == nil || denied.Status != domain.RuntimeRequestResolved || denied.Decision == nil || *denied.Decision != domain.ApprovalDecline {
			t.Fatalf("expected chained rm -rf to be auto-declined, got %+v", denied)
		}
		pending := findByID(proj.RuntimeRequests, pendingID, func(r domain.RuntimeRequest) domain.RuntimeRequestID { return r.ID })
		if pending == nil || pending.Status != domain.RuntimeRequestPending {
			t.Fatalf("expected chained unmatched command to remain pending, got %+v", pending)
		}
	})

	t.Run("plan mode and permission ceiling block auto-allow for commands", func(t *testing.T) {
		tidPlan, ridPlan, nidPlan := seedThread(domain.RuntimeModeApprovalRequired, domain.InteractionModePlan, nil)
		planReqID := ingestCommandRequest(tidPlan, ridPlan, nidPlan, "go test ./...")
		projPlan, _, _ := st.Projections().Get(ctx, tidPlan)
		planReq := findByID(projPlan.RuntimeRequests, planReqID, func(r domain.RuntimeRequest) domain.RuntimeRequestID { return r.ID })
		if planReq == nil || planReq.Status != domain.RuntimeRequestPending {
			t.Fatalf("allow rule must never bypass Plan mode, got %+v", planReq)
		}

		ceiling := &domain.PermissionCeiling{RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: domain.InteractionModeDefault}
		tidCeil, ridCeil, nidCeil := seedThread(domain.RuntimeModeFullAccess, domain.InteractionModeDefault, ceiling)
		ceilReqID := ingestCommandRequest(tidCeil, ridCeil, nidCeil, "go test ./...")
		projCeil, _, _ := st.Projections().Get(ctx, tidCeil)
		ceilReq := findByID(projCeil.RuntimeRequests, ceilReqID, func(r domain.RuntimeRequest) domain.RuntimeRequestID { return r.ID })
		if ceilReq == nil || ceilReq.Status != domain.RuntimeRequestPending {
			t.Fatalf("allow rule must respect permission ceiling, got %+v", ceilReq)
		}
	})

	t.Run("untrusted repo allow rule does not auto-approve", func(t *testing.T) {
		tid, rid, nid := seedThread(domain.RuntimeModeApprovalRequired, domain.InteractionModeDefault, nil)
		reqID := ingestCommandRequest(tid, rid, nid, "make lint")
		proj, _, _ := st.Projections().Get(ctx, tid)
		req := findByID(proj.RuntimeRequests, reqID, func(r domain.RuntimeRequest) domain.RuntimeRequestID { return r.ID })
		if req == nil || req.Status != domain.RuntimeRequestPending {
			t.Fatalf("untrusted repo allow rule must not auto-approve, got %+v", req)
		}
	})

	t.Run("Always allow persists normalized rule and auto-approves in a newly created thread", func(t *testing.T) {
		tid1, rid1, nid1 := seedThread(domain.RuntimeModeApprovalRequired, domain.InteractionModeDefault, nil)
		req1ID := ingestCommandRequest(tid1, rid1, nid1, "git status --short")

		always := domain.ApprovalAcceptAlways
		if _, err := eng.Runtime.respondRuntimeRequest(ctx, domain.RuntimeRequestRespondCommand{
			BaseCommand: domain.BaseCommand{ThreadID: tid1, CommandID: domain.NewCommandID(), Type: domain.CmdRuntimeRequestRespond},
			RequestID:   req1ID,
			Decision:    &always,
		}); err != nil {
			t.Fatalf("respondRuntimeRequest(Always): %v", err)
		}

		tid2, rid2, nid2 := seedThread(domain.RuntimeModeApprovalRequired, domain.InteractionModeDefault, nil)
		req2ID := ingestCommandRequest(tid2, rid2, nid2, "git status -sb")
		proj2, _, _ := st.Projections().Get(ctx, tid2)
		req2 := findByID(proj2.RuntimeRequests, req2ID, func(r domain.RuntimeRequest) domain.RuntimeRequestID { return r.ID })
		if req2 == nil || req2.Status != domain.RuntimeRequestResolved || req2.Decision == nil || *req2.Decision != domain.ApprovalAccept {
			t.Fatalf("expected persisted Always allow rule to auto-approve in new thread, got %+v", req2)
		}
	})
}
