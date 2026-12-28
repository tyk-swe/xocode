package orchestrator

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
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

func TestImportNativeThreadMessagesReconcileAndDivergedGuard(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, false)
	t1 := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	initialMsgs := []provider.ImportedMessage{
		{Role: domain.MessageRoleUser, Text: "Hello from CLI", Timestamp: t1},
		{Role: domain.MessageRoleAssistant, Text: "Hi there!", Timestamp: t1.Add(5 * time.Second)},
	}

	first, err := env.engine.Transfers.ImportNativeThread(ctx, ImportNativeThreadInput{
		ProjectID:         env.project.ID,
		Title:             "CLI Session",
		Driver:            env.mockAdapter.Driver(),
		ModelSelection:    domain.ModelSelection{InstanceID: env.mockAdapter.InstanceID(), Model: "mock-v1"},
		NativeSessionID:   "native-reconcile-1",
		RuntimeMode:       domain.RuntimeModeFullAccess,
		InteractionMode:   domain.DefaultInteractionMode,
		Messages:          initialMsgs,
		ImportFingerprint: "fp-v1",
		TranscriptPath:    "/tmp/native-reconcile-1.jsonl",
	})
	if err != nil {
		t.Fatalf("initial ImportNativeThread: %v", err)
	}
	if len(first.Messages) != 2 {
		t.Fatalf("expected 2 imported messages, got %d", len(first.Messages))
	}

	unchanged, err := env.engine.Transfers.ImportNativeThread(ctx, ImportNativeThreadInput{
		ProjectID:         env.project.ID,
		Title:             "CLI Session",
		Driver:            env.mockAdapter.Driver(),
		ModelSelection:    domain.ModelSelection{InstanceID: env.mockAdapter.InstanceID(), Model: "mock-v1"},
		NativeSessionID:   "native-reconcile-1",
		RuntimeMode:       domain.RuntimeModeFullAccess,
		InteractionMode:   domain.DefaultInteractionMode,
		Messages:          initialMsgs,
		ImportFingerprint: "fp-v1",
	})
	if err != nil {
		t.Fatalf("unchanged re-import: %v", err)
	}
	if unchanged.Thread.ID != first.Thread.ID || len(unchanged.Messages) != 2 {
		t.Fatalf("expected unchanged re-import to return same thread with 2 messages, got id=%s msgs=%d", unchanged.Thread.ID, len(unchanged.Messages))
	}

	appendedMsgs := append(append([]provider.ImportedMessage(nil), initialMsgs...),
		provider.ImportedMessage{Role: domain.MessageRoleUser, Text: "Second CLI turn", Timestamp: t1.Add(time.Minute)},
		provider.ImportedMessage{Role: domain.MessageRoleAssistant, Text: "Second CLI reply", Timestamp: t1.Add(65 * time.Second)},
	)
	reconciled, err := env.engine.Transfers.ImportNativeThread(ctx, ImportNativeThreadInput{
		ProjectID:         env.project.ID,
		Title:             "CLI Session",
		Driver:            env.mockAdapter.Driver(),
		ModelSelection:    domain.ModelSelection{InstanceID: env.mockAdapter.InstanceID(), Model: "mock-v1"},
		NativeSessionID:   "native-reconcile-1",
		RuntimeMode:       domain.RuntimeModeFullAccess,
		InteractionMode:   domain.DefaultInteractionMode,
		Messages:          appendedMsgs,
		ImportFingerprint: "fp-v2",
	})
	if err != nil {
		t.Fatalf("incremental re-import: %v", err)
	}
	if reconciled.Thread.ID != first.Thread.ID {
		t.Fatalf("incremental re-import created duplicate thread %s (want %s)", reconciled.Thread.ID, first.Thread.ID)
	}
	if len(reconciled.Messages) != 4 {
		t.Fatalf("expected 4 messages after incremental re-import, got %d", len(reconciled.Messages))
	}
	if reconciled.Messages[2].Text != "Second CLI turn" || reconciled.Messages[3].Text != "Second CLI reply" {
		t.Fatalf("unexpected appended messages: %+v", reconciled.Messages[2:])
	}

	divergedMsgs := []provider.ImportedMessage{
		{Role: domain.MessageRoleUser, Text: "Rewritten history"},
	}
	if _, err := env.engine.Transfers.ImportNativeThread(ctx, ImportNativeThreadInput{
		ProjectID:         env.project.ID,
		Driver:            env.mockAdapter.Driver(),
		ModelSelection:    domain.ModelSelection{InstanceID: env.mockAdapter.InstanceID(), Model: "mock-v1"},
		NativeSessionID:   "native-reconcile-1",
		Messages:          divergedMsgs,
		ImportFingerprint: "fp-rewritten",
	}); !errors.Is(err, ErrImportThreadDiverged) {
		t.Fatalf("expected ErrImportThreadDiverged on rewritten history, got %v", err)
	}

	sent, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.NewBaseCommand(first.Thread.ID, domain.CmdMessageDispatch),
		Text:        "Continue inside xocode",
	})
	if err != nil {
		t.Fatalf("SendMessage on imported thread: %v", err)
	}
	if sent.RunID == nil {
		t.Fatalf("expected non-nil RunID from SendMessage")
	}
	completedProj, err := env.engine.Threads.WaitForCondition(ctx, first.Thread.ID, func(p domain.ThreadProjection) bool {
		for _, r := range p.Runs {
			if r.ID == *sent.RunID && r.Status == domain.RunStatusCompleted {
				return true
			}
		}
		return false
	})
	if err != nil {
		t.Fatalf("WaitForCondition on imported thread: %v", err)
	}
	if completedProj.Thread.ActiveProviderThreadID == nil {
		t.Fatalf("expected active provider thread after follow-up turn")
	}
	var resumedRef string
	for _, pt := range completedProj.ProviderThreads {
		if pt.ID == *completedProj.Thread.ActiveProviderThreadID && pt.NativeThreadRef != nil {
			resumedRef = pt.NativeThreadRef.NativeID
		}
	}
	if resumedRef != "native-reconcile-1" {
		t.Fatalf("expected follow-up turn to preserve and resume native-reconcile-1, got %q", resumedRef)
	}

	moreMsgs := append(append([]provider.ImportedMessage(nil), appendedMsgs...),
		provider.ImportedMessage{Role: domain.MessageRoleUser, Text: "External turn after local run"},
	)
	if _, err := env.engine.Transfers.ImportNativeThread(ctx, ImportNativeThreadInput{
		ProjectID:         env.project.ID,
		Driver:            env.mockAdapter.Driver(),
		ModelSelection:    domain.ModelSelection{InstanceID: env.mockAdapter.InstanceID(), Model: "mock-v1"},
		NativeSessionID:   "native-reconcile-1",
		Messages:          moreMsgs,
		ImportFingerprint: "fp-v3",
	}); !errors.Is(err, ErrImportThreadDiverged) {
		t.Fatalf("expected ErrImportThreadDiverged when thread has local xocode runs, got %v", err)
	}
}
