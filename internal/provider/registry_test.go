package provider_test

import (
	"context"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
)

func TestRegistryRegisterListAndProbeAll(t *testing.T) {
	t.Parallel()
	reg := provider.NewRegistry()
	a1 := mock.New(mock.WithInstanceID("zeta"), mock.WithDisplayName("Zeta"))
	a2 := mock.New(mock.WithInstanceID("alpha"), mock.WithDisplayName("Alpha"))

	if err := reg.Register(a1); err != nil {
		t.Fatalf("Register a1: %v", err)
	}
	if err := reg.Register(a2); err != nil {
		t.Fatalf("Register a2: %v", err)
	}

	listed := reg.List()
	if len(listed) != 2 || listed[0].InstanceID() != "alpha" || listed[1].InstanceID() != "zeta" {
		t.Fatalf("expected sorted list [alpha zeta], got %+v", listed)
	}

	probes := reg.ProbeAll(context.Background())
	if len(probes) != 2 || !probes[0].Available || probes[0].InstanceID != "alpha" {
		t.Fatalf("unexpected ProbeAll results: %+v", probes)
	}

	if _, err := reg.MustGet(domain.ProviderInstanceID("missing")); err == nil {
		t.Fatal("expected error for missing provider")
	}

	reg.Unregister("alpha")
	if _, ok := reg.Get("alpha"); ok {
		t.Fatal("expected alpha to be unregistered")
	}
}

func TestLineProcessExitsPromptlyWithInheritedPipes(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix shell required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var lines []string
	proc, err := provider.SpawnLineProcess(provider.LineProcessConfig{
		Name:         "test-line-proc",
		ExitLabel:    "test-line-proc",
		WriteLabel:   "test",
		Binary:       "/bin/sh",
		Args:         []string{"-c", `(sleep 3 </dev/null &) ; printf 'hello\n' ; exit 0`},
		MaxLineBytes: 64 * 1024,
		StderrLimit:  4096,
		DrainGrace:   100 * time.Millisecond,
		OnLine:       func(trimmed []byte) { lines = append(lines, string(trimmed)) },
	})
	if err != nil {
		t.Fatalf("SpawnLineProcess: %v", err)
	}
	proc.Start(ctx)

	select {
	case <-proc.Done():
	case <-time.After(1500 * time.Millisecond):
		_ = proc.Close()
		t.Fatal("LineProcess hung waiting for EOF from grandchild holding inherited pipes")
	}
	if len(lines) != 1 || lines[0] != "hello" {
		t.Fatalf("expected buffered stdout drained before exit, got %v (exitErr=%v)", lines, proc.CurrentExitError())
	}
}

func TestExpiringPendingRequestsPreservesAnAcceptedResponse(t *testing.T) {
	t.Parallel()
	emitter := provider.NewEventEmitter(domain.DriverMock, domain.NewProviderSessionID(), 8)
	requests := provider.NewRuntimeRequests(new(sync.Mutex), emitter)
	scope := provider.TurnScope{Driver: domain.DriverMock, ThreadID: domain.NewThreadID(), ProviderTurnID: domain.NewProviderTurnID()}
	pending := requests.Open(scope, 1, nil, provider.RequestSpec{Kind: domain.RequestKindCommand}, func(string) bool { return true })
	opened := (<-emitter.Channel()).RuntimeRequest
	decision := domain.ApprovalAccept
	input := provider.RespondToRequestInput{RequestID: opened.ID, Decision: &decision}
	if err := requests.Respond(input, "mock"); err != nil {
		t.Fatal(err)
	}
	requests.Cancel(domain.RuntimeRequestExpired, nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result, err := pending.Wait(ctx)
	if err != nil || result.Decision == nil || *result.Decision != decision {
		t.Fatalf("lost accepted decision: %+v, %v", result, err)
	}
	emitter.Close()
	var statuses []domain.RuntimeRequestStatus
	var items []domain.TurnItemStatus
	for ev := range emitter.Channel() {
		if req := ev.RuntimeRequest; req != nil {
			statuses = append(statuses, req.Status)
		}
		if item := ev.TurnItem; item != nil {
			items = append(items, item.Status)
		}
	}
	if !slices.Equal(statuses, []domain.RuntimeRequestStatus{domain.RuntimeRequestResolved}) ||
		!slices.Equal(items, []domain.TurnItemStatus{domain.TurnItemStatusWaiting, domain.TurnItemStatusCompleted}) {
		t.Fatalf("accepted approval produced request updates %v and item updates %v", statuses, items)
	}
}
