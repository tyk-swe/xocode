package orchestrator

import (
	"context"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

func TestImportNativeThreadResumesNativeSessionOnNextTurn(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, false)

	proj, err := env.engine.Transfers.ImportNativeThread(ctx, ImportNativeThreadInput{
		ProjectID:       env.project.ID,
		Title:           "Imported Native Session",
		Driver:          env.mockAdapter.Driver(),
		ModelSelection:  domain.ModelSelection{InstanceID: env.mockAdapter.InstanceID(), Model: "mock-v1"},
		NativeSessionID: "acp-native-sess-99",
		RuntimeMode:     domain.RuntimeModeFullAccess,
		InteractionMode: domain.DefaultInteractionMode,
	})
	if err != nil {
		t.Fatalf("ImportNativeThread: %v", err)
	}

	if proj.Thread.ActiveProviderThreadID == nil {
		t.Fatalf("expected imported thread to have ActiveProviderThreadID")
	}
	var linked *domain.ProviderThread
	for i := range proj.ProviderThreads {
		if proj.ProviderThreads[i].ID == *proj.Thread.ActiveProviderThreadID {
			linked = &proj.ProviderThreads[i]
			break
		}
	}
	if linked == nil {
		t.Fatalf("active provider thread missing from projection")
	}
	if linked.NativeThreadRef == nil || linked.NativeThreadRef.NativeID != "acp-native-sess-99" {
		t.Fatalf("expected NativeThreadRef.NativeID=acp-native-sess-99, got %+v", linked.NativeThreadRef)
	}
	if linked.Status != domain.ProviderThreadIdle {
		t.Fatalf("expected ProviderThreadIdle, got %s", linked.Status)
	}

	if _, err := env.engine.Transfers.ImportNativeThread(ctx, ImportNativeThreadInput{
		ProjectID:       env.project.ID,
		Driver:          env.mockAdapter.Driver(),
		ModelSelection:  domain.ModelSelection{InstanceID: env.mockAdapter.InstanceID(), Model: "mock-v1"},
		NativeSessionID: "   ",
	}); err == nil {
		t.Fatalf("expected empty NativeSessionID to fail")
	}

	cmdID := domain.CommandID("cmd_import_native_idempotent")
	first, err := env.engine.Transfers.ImportNativeThread(ctx, ImportNativeThreadInput{
		CommandID:       cmdID,
		ProjectID:       env.project.ID,
		Title:           "Idempotent Import",
		Driver:          env.mockAdapter.Driver(),
		ModelSelection:  domain.ModelSelection{InstanceID: env.mockAdapter.InstanceID(), Model: "mock-v1"},
		NativeSessionID: "acp-native-sess-idem",
		RuntimeMode:     domain.RuntimeModeApprovalRequired,
		InteractionMode: domain.DefaultInteractionMode,
	})
	if err != nil {
		t.Fatalf("first idempotent ImportNativeThread: %v", err)
	}
	second, err := env.engine.Transfers.ImportNativeThread(ctx, ImportNativeThreadInput{
		CommandID:       cmdID,
		ProjectID:       env.project.ID,
		Title:           "Idempotent Import",
		Driver:          env.mockAdapter.Driver(),
		ModelSelection:  domain.ModelSelection{InstanceID: env.mockAdapter.InstanceID(), Model: "mock-v1"},
		NativeSessionID: "acp-native-sess-idem",
		RuntimeMode:     domain.RuntimeModeApprovalRequired,
		InteractionMode: domain.DefaultInteractionMode,
	})
	if err != nil {
		t.Fatalf("second idempotent ImportNativeThread: %v", err)
	}
	if first.Thread.ID != second.Thread.ID {
		t.Fatalf("idempotent retry returned different thread ID: first=%s second=%s", first.Thread.ID, second.Thread.ID)
	}
}
