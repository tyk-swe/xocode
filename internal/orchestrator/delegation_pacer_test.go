package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/testkit/check"
	"github.com/tyk-swe/xocode/internal/trace"
)

func TestDelegationPacerAccountKeyGrouping(t *testing.T) {
	t.Parallel()

	reg := provider.NewRegistry()
	a1 := mock.New(mock.WithInstanceID("claude-primary"), mock.WithDriver(domain.DriverClaude))
	a1.SetSessionStoreKey("/creds/shared-claude")
	a2 := mock.New(mock.WithInstanceID("claude-secondary"), mock.WithDriver(domain.DriverClaude))
	a2.SetSessionStoreKey("/creds/shared-claude")
	isolated := mock.New(mock.WithInstanceID("claude-work"), mock.WithDriver(domain.DriverClaude))
	isolated.SetSessionStoreKey("/creds/work-claude")
	otherDriver := mock.New(mock.WithInstanceID("codex-primary"), mock.WithDriver(domain.DriverCodex))
	otherDriver.SetSessionStoreKey("/creds/shared-claude")
	noStore := mock.New(mock.WithInstanceID("acp-local"), mock.WithDriver(domain.DriverACP))

	for _, a := range []*mock.Adapter{a1, a2, isolated, otherDriver, noStore} {
		check.NoError(t, reg.Register(a), "register adapter")
	}

	pacer := newDelegationPacer(reg, pacerConfig{MaxDelegatedLimit: 2}, nil)
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	if pacer.accountKey("claude-primary") != pacer.accountKey("claude-secondary") {
		t.Fatalf("expected shared credential instances to share account key, got %q vs %q",
			pacer.accountKey("claude-primary"), pacer.accountKey("claude-secondary"))
	}
	if pacer.accountKey("claude-primary") == pacer.accountKey("claude-work") {
		t.Fatalf("expected isolated credential instances to have distinct account keys")
	}
	if pacer.accountKey("claude-primary") == pacer.accountKey("codex-primary") {
		t.Fatalf("expected different drivers to have distinct account keys")
	}
	if pacer.accountKey("acp-local") != "instance:acp-local" {
		t.Fatalf("expected fallback instance key, got %q", pacer.accountKey("acp-local"))
	}

	check.NoError(t, pacer.TryAcquireDelegated("claude-primary", delegatedLaunchRequest{
		RunID: "run_1", ThreadID: "child_1", ParentThreadID: "parent_1",
	}, now), "acquire slot 1 on primary")
	check.NoError(t, pacer.TryAcquireDelegated("claude-secondary", delegatedLaunchRequest{
		RunID: "run_2", ThreadID: "child_2", ParentThreadID: "parent_2",
	}, now), "acquire slot 2 on secondary")

	err := pacer.TryAcquireDelegated("claude-primary", delegatedLaunchRequest{
		RunID: "run_3", ThreadID: "child_3", ParentThreadID: "parent_3",
	}, now)
	var deferErr *pacerDeferError
	if !errors.As(err, &deferErr) || deferErr.Reason != pacerReasonCapacity {
		t.Fatalf("expected capacity deferral across shared account, got %v", err)
	}

	check.NoError(t, pacer.TryAcquireDelegated("claude-work", delegatedLaunchRequest{
		RunID: "run_4", ThreadID: "child_4", ParentThreadID: "parent_4",
	}, now), "isolated account should remain unaffected")
}

func TestClassifyProviderPressureSignals(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	explicitReset := now.Add(45 * time.Second)

	cases := []struct {
		name      string
		err       error
		failure   *domain.ProviderFailure
		wantOK    bool
		wantKind  pressureKind
		wantAfter time.Duration
	}{
		{
			name: "adapter_429_with_retry_after_seconds",
			err: &provider.AdapterError{
				Code:      "api_error_429",
				Message:   "HTTP 429 Too Many Requests (Retry-After: 12)",
				Retryable: true,
			},
			wantOK:    true,
			wantKind:  pressureKindRateLimit,
			wantAfter: 12 * time.Second,
		},
		{
			name: "adapter_529_overloaded",
			err: &provider.AdapterError{
				Code:      "api_error_529",
				Message:   "serverOverloaded: please retry",
				Retryable: true,
			},
			wantOK:   true,
			wantKind: pressureKindOverloaded,
		},
		{
			name: "usage_limit_with_reset_at",
			failure: &domain.ProviderFailure{
				Class:   domain.FailureClassUsageLimit,
				Code:    "usage_limit",
				Message: "usage limit exceeded",
				ResetAt: &explicitReset,
			},
			wantOK:    true,
			wantKind:  pressureKindUsageLimit,
			wantAfter: 45 * time.Second,
		},
		{
			name: "retry_after_http_date",
			failure: &domain.ProviderFailure{
				Class:   domain.FailureClassProviderError,
				Code:    "429",
				Message: "rate limit exceeded; Retry-After: Sun, 27 Dec 2026 12:01:30 GMT",
			},
			wantOK:    true,
			wantKind:  pressureKindRateLimit,
			wantAfter: 90 * time.Second,
		},
		{
			name: "auth_error_ignored",
			failure: &domain.ProviderFailure{
				Class:   domain.FailureClassPermissionError,
				Code:    "401",
				Message: "unauthorized: invalid api key",
			},
			wantOK: false,
		},
		{
			name: "context_overflow_ignored",
			err: &provider.AdapterError{
				Code:    provider.FailureContextLengthExceeded,
				Message: "maximum context length exceeded",
			},
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				sig pressureSignal
				ok  bool
			)
			if tc.err != nil {
				sig, ok = classifyProviderError(tc.err, now)
			} else {
				sig, ok = classifyProviderFailure(tc.failure, now)
			}
			if ok != tc.wantOK {
				t.Fatalf("classified=%v, want %v (sig=%+v)", ok, tc.wantOK, sig)
			}
			if !ok {
				return
			}
			if sig.Kind != tc.wantKind {
				t.Fatalf("kind=%q, want %q", sig.Kind, tc.wantKind)
			}
			if tc.wantAfter > 0 {
				if sig.RetryAt == nil {
					t.Fatalf("expected RetryAt to be parsed")
				}
				if got := sig.RetryAt.Sub(now); got != tc.wantAfter {
					t.Fatalf("retryAfter=%s, want %s", got, tc.wantAfter)
				}
			}
		})
	}
}

func TestDelegationPacerPressureAndRecoveryRampUp(t *testing.T) {
	t.Parallel()

	pacer := newDelegationPacer(nil, pacerConfig{
		MaxDelegatedLimit:      4,
		InitialBackoff:         200 * time.Millisecond,
		MaxBackoff:             2 * time.Second,
		RecoveringPaceInterval: 100 * time.Millisecond,
		SuccessesPerRampStep:   2,
		CapacityRetryDelay:     20 * time.Millisecond,
	}, nil)

	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	const inst = domain.ProviderInstanceID("mock")

	pacer.AcquireForeground(inst, "fg_1", now)
	for i := range 4 {
		check.NoError(t, pacer.TryAcquireDelegated(inst, delegatedLaunchRequest{
			RunID:          domain.RunID(fmt.Sprintf("del_%d", i)),
			ThreadID:       domain.ThreadID(fmt.Sprintf("child_%d", i)),
			ParentThreadID: "parent_1",
		}, now), "acquire steady delegated slot")
	}

	// Observed concurrency is 5 (1 foreground + 4 delegated); pressure reduces delegated limit to 5-2 = 3.
	deferErr := pacer.RecordPressure(inst, pressureSignal{Kind: pressureKindRateLimit, Code: "429"}, now)
	if deferErr.State != pacerStateRecovering || deferErr.DelegatedLimit != 3 || deferErr.Delay != 200*time.Millisecond {
		t.Fatalf("unexpected pressure transition: %+v", deferErr)
	}

	// Foreground turns always bypass holdUntil and capacity.
	pacer.AcquireForeground(inst, "fg_2", now)
	if snap := pacer.Snapshot(inst); snap.ActiveForeground != 2 {
		t.Fatalf("expected 2 active foreground runs, got %d", snap.ActiveForeground)
	}

	// Release active delegated runs so slots are free, but holdUntil still blocks delegated launches.
	for i := range 4 {
		pacer.ReleaseRun(domain.RunID(fmt.Sprintf("del_%d", i)))
	}
	err := pacer.TryAcquireDelegated(inst, delegatedLaunchRequest{
		RunID: "del_next", ThreadID: "child_next", ParentThreadID: "parent_1",
	}, now.Add(50*time.Millisecond))
	var blocked *pacerDeferError
	if !errors.As(err, &blocked) || blocked.Reason != pacerReasonBackoff || blocked.Delay != 150*time.Millisecond {
		t.Fatalf("expected backoff deferral for 150ms, got %v", err)
	}

	// Once holdUntil clears, first launch succeeds and second launch is paced by RecoveringPaceInterval.
	t1 := now.Add(200 * time.Millisecond)
	check.NoError(t, pacer.TryAcquireDelegated(inst, delegatedLaunchRequest{
		RunID: "del_next", ThreadID: "child_next", ParentThreadID: "parent_1",
	}, t1), "first post-backoff launch")

	err = pacer.TryAcquireDelegated(inst, delegatedLaunchRequest{
		RunID: "del_paced", ThreadID: "child_paced", ParentThreadID: "parent_1",
	}, t1.Add(30*time.Millisecond))
	if !errors.As(err, &blocked) || blocked.Reason != pacerReasonPacedInterval || blocked.Delay != 70*time.Millisecond {
		t.Fatalf("expected paced interval deferral for 70ms, got %v", err)
	}

	t2 := t1.Add(100 * time.Millisecond)
	check.NoError(t, pacer.TryAcquireDelegated(inst, delegatedLaunchRequest{
		RunID: "del_paced", ThreadID: "child_paced", ParentThreadID: "parent_1",
	}, t2), "launch after pace interval")

	// Two clean completions ramp delegatedLimit from 3 back to 4 and restore steady state.
	pacer.RecordRunCompleted(inst, "del_next", true, t2)
	if snap := pacer.Snapshot(inst); snap.DelegatedLimit != 3 || snap.State != pacerStateRecovering {
		t.Fatalf("expected recovering limit 3 after 1 clean completion, got %+v", snap)
	}
	pacer.RecordRunCompleted(inst, "del_paced", true, t2)
	if snap := pacer.Snapshot(inst); snap.DelegatedLimit != 4 || snap.State != pacerStateSteady || snap.PaceInterval != 0 {
		t.Fatalf("expected steady limit 4 after 2 clean completions, got %+v", snap)
	}

	// Usage limit with Retry-After enters quota_hold and honors the exact Retry-After timestamp.
	retryAt := t2.Add(5 * time.Second)
	quotaErr := pacer.RecordPressure(inst, pressureSignal{Kind: pressureKindUsageLimit, Code: "usage_limit", RetryAt: &retryAt}, t2)
	if quotaErr.State != pacerStateQuotaHold || quotaErr.Reason != pacerReasonQuotaHold || quotaErr.Delay != 5*time.Second {
		t.Fatalf("expected quota_hold for 5s, got %+v", quotaErr)
	}
}

func TestDelegationPacerRoundRobinFairnessNoStarvation(t *testing.T) {
	t.Parallel()

	pacer := newDelegationPacer(nil, pacerConfig{
		MaxDelegatedLimit:  2,
		CapacityRetryDelay: 10 * time.Millisecond,
	}, nil)

	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	const inst = domain.ProviderInstanceID("mock")

	// Fill capacity with two initial runs from parent A.
	check.NoError(t, pacer.TryAcquireDelegated(inst, delegatedLaunchRequest{RunID: "a0", ThreadID: "ta0", ParentThreadID: "parent_a"}, now), "a0")
	check.NoError(t, pacer.TryAcquireDelegated(inst, delegatedLaunchRequest{RunID: "a1", ThreadID: "ta1", ParentThreadID: "parent_a"}, now), "a1")

	// Queue bursts from parent A, B, and C.
	queued := []delegatedLaunchRequest{
		{RunID: "a2", ThreadID: "ta2", ParentThreadID: "parent_a"},
		{RunID: "a3", ThreadID: "ta3", ParentThreadID: "parent_a"},
		{RunID: "a4", ThreadID: "ta4", ParentThreadID: "parent_a"},
		{RunID: "b1", ThreadID: "tb1", ParentThreadID: "parent_b"},
		{RunID: "b2", ThreadID: "tb2", ParentThreadID: "parent_b"},
		{RunID: "c1", ThreadID: "tc1", ParentThreadID: "parent_c"},
		{RunID: "c2", ThreadID: "tc2", ParentThreadID: "parent_c"},
	}
	for _, req := range queued {
		if err := pacer.TryAcquireDelegated(inst, req, now); err == nil {
			t.Fatalf("expected %s to be queued at capacity", req.RunID)
		}
	}

	// Release a0; even if parent A tries to grab the slot out of turn, head waiter (a2) goes first,
	// then B, then C, then A, then B, then C, then A.
	pacer.ReleaseRun("a0")
	pacer.ReleaseRun("a1")

	var dispatchOrder []domain.RunID
	remaining := append([]delegatedLaunchRequest(nil), queued...)
	for len(remaining) > 0 {
		grantedAny := false
		for i := 0; i < len(remaining); i++ {
			req := remaining[i]
			if err := pacer.TryAcquireDelegated(inst, req, now); err == nil {
				dispatchOrder = append(dispatchOrder, req.RunID)
				pacer.ReleaseRun(req.RunID)
				remaining = append(remaining[:i], remaining[i+1:]...)
				grantedAny = true
				break
			}
		}
		if !grantedAny {
			t.Fatalf("no waiter made progress; remaining=%+v", remaining)
		}
	}

	wantOrder := []domain.RunID{"a2", "b1", "c1", "a3", "b2", "c2", "a4"}
	if fmt.Sprint(dispatchOrder) != fmt.Sprint(wantOrder) {
		t.Fatalf("dispatch order=%v, want %v", dispatchOrder, wantOrder)
	}
}

func newPacerTestEngine(
	t *testing.T,
	adapters []*mock.Adapter,
	pacerCfg pacerConfig,
	recorder trace.Recorder,
) (*Engine, domain.Project) {
	t.Helper()
	ctx := context.Background()

	workspace := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	check.NoError(t, err, "store.Open")

	reg := provider.NewRegistry()
	for _, a := range adapters {
		check.NoError(t, reg.Register(a), "register adapter")
	}

	engine, err := NewEngine(EngineConfig{
		Store:              st,
		Registry:           reg,
		DisableCheckpoints: true,
		WorkerCount:        4,
		WorkerPollInterval: 5 * time.Millisecond,
		TraceRecorder:      recorder,
	})
	check.NoError(t, err, "NewEngine")
	engine.pacer = newDelegationPacer(reg, pacerCfg, engine.worker.ExpediteThread)
	engine.worker.pacer = engine.pacer
	engine.Runs.pacer = engine.pacer
	engine.Runtime.pacer = engine.pacer
	engine.Threads.pacer = engine.pacer

	_, err = engine.Start(ctx)
	check.NoError(t, err, "engine.Start")

	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = engine.Close(closeCtx)
		_ = st.Close()
	})

	proj, err := engine.Projects.AddProject(ctx, AddProjectInput{
		Title:         "Pacer Test Repo",
		WorkspaceRoot: workspace,
	})
	check.NoError(t, err, "AddProject")
	return engine, proj
}

func createRunningParentThread(t *testing.T, ctx context.Context, engine *Engine, projectID domain.ProjectID, instanceID domain.ProviderInstanceID, title string) domain.ThreadID {
	t.Helper()
	thread, err := engine.Threads.CreateThread(ctx, CreateThreadInput{
		ProjectID:       projectID,
		Title:           title,
		ModelSelection:  domain.ModelSelection{InstanceID: instanceID, Model: "mock-model-1"},
		RuntimeMode:     domain.RuntimeModeAuto,
		InteractionMode: domain.InteractionModeDefault,
	})
	check.NoError(t, err, "CreateThread")
	sent, err := engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: thread.Thread.ID},
		Text:        "parent turn " + title,
	})
	check.NoError(t, err, "SendMessage parent")
	_, err = engine.Threads.WaitForCondition(ctx, thread.Thread.ID, func(proj domain.ThreadProjection) bool {
		r := findRun(&proj, *sent.RunID)
		return r != nil && r.Status == domain.RunStatusRunning
	})
	check.NoError(t, err, "wait parent running")
	return thread.Thread.ID
}

func TestOrchestratorDelegationPacerThreeSiblingThreadsSharedAccount(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	adapterA := mock.New(mock.WithInstanceID("shared-a"), mock.WithDriver(domain.DriverClaude))
	adapterA.SetSessionStoreKey("/shared/account-1")
	adapterB := mock.New(mock.WithInstanceID("shared-b"), mock.WithDriver(domain.DriverClaude))
	adapterB.SetSessionStoreKey("/shared/account-1")

	// Parent turns wait for interrupt; child turns take 40ms so concurrency limit is exercised.
	adapterA.EnqueueScript(
		mock.TurnScript{WaitForInterrupt: true},
		mock.TurnScript{WaitForInterrupt: true},
	)
	adapterA.SetTextGenerator(nil)
	adapterB.EnqueueScript(mock.TurnScript{WaitForInterrupt: true})

	engine, proj := newPacerTestEngine(t, []*mock.Adapter{adapterA, adapterB}, pacerConfig{
		MaxDelegatedLimit:  3,
		CapacityRetryDelay: 10 * time.Millisecond,
	}, nil)

	p1 := createRunningParentThread(t, ctx, engine, proj.ID, "shared-a", "Parent 1")
	p2 := createRunningParentThread(t, ctx, engine, proj.ID, "shared-a", "Parent 2")
	p3 := createRunningParentThread(t, ctx, engine, proj.ID, "shared-b", "Parent 3")

	for _, a := range []*mock.Adapter{adapterA, adapterB} {
		for range 12 {
			a.EnqueueScript(mock.TurnScript{
				TextDeltas:   []string{"step1 ", "step2"},
				DelayPerStep: 20 * time.Millisecond,
			})
		}
	}

	var spawned []SpawnSubagentResult
	for i := range 3 {
		for _, pid := range []domain.ThreadID{p1, p2, p3} {
			res, err := engine.Delegation.SpawnSubagent(ctx, domain.DelegatedTaskRequestCommand{
				ParentThreadID: pid,
				Task:           fmt.Sprintf("child-%s-%d", pid, i),
			})
			check.NoError(t, err, "SpawnSubagent")
			spawned = append(spawned, res)
		}
	}

	// Poll pacer snapshot while children run to assert account-wide delegated concurrency never exceeds 3.
	done := make(chan struct{})
	maxObservedDelegated := 0
	var obsMu sync.Mutex
	go func() {
		ticker := time.NewTicker(2 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				snap := engine.pacer.Snapshot("shared-a")
				obsMu.Lock()
				if snap.ActiveDelegated > maxObservedDelegated {
					maxObservedDelegated = snap.ActiveDelegated
				}
				obsMu.Unlock()
			}
		}
	}()

	for _, s := range spawned {
		run, err := engine.Runs.WaitForRun(ctx, s.ChildThreadID, s.ChildRunID)
		check.NoError(t, err, "WaitForRun child")
		if run.Status != domain.RunStatusCompleted {
			t.Fatalf("child %s ended with status %s", s.ChildThreadID, run.Status)
		}
	}
	close(done)

	obsMu.Lock()
	peak := maxObservedDelegated
	obsMu.Unlock()
	if peak > 3 {
		t.Fatalf("expected account-scoped delegated concurrency <= 3, observed %d", peak)
	}
	if snap := engine.pacer.Snapshot("shared-a"); snap.ActiveDelegated != 0 || snap.QueuedWaiters != 0 {
		t.Fatalf("expected clean pacer state after completion, got %+v", snap)
	}
}

func TestOrchestratorDelegationPacerPressureRetryAndTraceSpans(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var (
		traceMu sync.Mutex
		records []trace.Record
	)
	recorder := trace.RecorderFunc(func(r trace.Record) {
		traceMu.Lock()
		records = append(records, r)
		traceMu.Unlock()
	})

	adapter := mock.New(mock.WithInstanceID("mock"), mock.WithDriver(domain.DriverClaude))
	adapter.SetSessionStoreKey("/shared/rate-limit-acct")
	// 1st script: parent turn waits.
	// Next 4 scripts: return 429 with Retry-After (> maxEffectRetryAttempts=3) to verify pacer retries do not exhaust maxEffectRetryAttempts!
	// Remaining scripts: succeed cleanly so concurrency ramps back up.
	adapter.EnqueueScript(
		mock.TurnScript{WaitForInterrupt: true},
		mock.TurnScript{StartTurnErr: &provider.AdapterError{Code: "api_error_429", Message: "HTTP 429 rate limit Retry-After: 20ms", Retryable: true}},
		mock.TurnScript{StartTurnErr: &provider.AdapterError{Code: "api_error_429", Message: "HTTP 429 rate limit Retry-After: 20ms", Retryable: true}},
		mock.TurnScript{StartTurnErr: &provider.AdapterError{Code: "api_error_429", Message: "HTTP 429 rate limit Retry-After: 20ms", Retryable: true}},
		mock.TurnScript{StartTurnErr: &provider.AdapterError{Code: "api_error_429", Message: "HTTP 429 rate limit Retry-After: 20ms", Retryable: true}},
		mock.TurnScript{TextDeltas: []string{"recovered-1"}},
		mock.TurnScript{TextDeltas: []string{"recovered-2"}},
		mock.TurnScript{TextDeltas: []string{"recovered-3"}},
		mock.TurnScript{TextDeltas: []string{"recovered-4"}},
	)

	engine, proj := newPacerTestEngine(t, []*mock.Adapter{adapter}, pacerConfig{
		MaxDelegatedLimit:      3,
		InitialBackoff:         20 * time.Millisecond,
		MaxBackoff:             200 * time.Millisecond,
		RecoveringPaceInterval: 15 * time.Millisecond,
		SuccessesPerRampStep:   1,
		CapacityRetryDelay:     10 * time.Millisecond,
	}, recorder)

	parentID := createRunningParentThread(t, ctx, engine, proj.ID, "mock", "Pressure Parent")

	child1, err := engine.Delegation.SpawnSubagent(ctx, domain.DelegatedTaskRequestCommand{
		ParentThreadID: parentID,
		Task:           "rate-limited child",
	})
	check.NoError(t, err, "SpawnSubagent child1")

	run1, err := engine.Runs.WaitForRun(ctx, child1.ChildThreadID, child1.ChildRunID)
	check.NoError(t, err, "WaitForRun child1")
	if run1.Status != domain.RunStatusCompleted {
		t.Fatalf("expected child1 to survive 4 rate-limit retries (> maxEffectRetryAttempts=3), got status %s", run1.Status)
	}

	// Verify structured trace spans were recorded for pacer backoff.
	traceMu.Lock()
	foundPacerSpan := false
	for _, rec := range records {
		if rec.Attributes["pacer_reason"] == string(pacerReasonBackoff) && rec.Attributes["pacer_account"] != "" && rec.WaitMs > 0 {
			foundPacerSpan = true
			break
		}
	}
	traceMu.Unlock()
	if !foundPacerSpan {
		t.Fatalf("expected structured trace span for pacer backoff, got %d records", len(records))
	}

	// Complete two more clean delegated runs to ramp limit back up to steady state (3).
	for i := range 2 {
		c, err := engine.Delegation.SpawnSubagent(ctx, domain.DelegatedTaskRequestCommand{
			ParentThreadID: parentID,
			Task:           fmt.Sprintf("ramp-up child %d", i),
		})
		check.NoError(t, err, "SpawnSubagent ramp-up")
		r, err := engine.Runs.WaitForRun(ctx, c.ChildThreadID, c.ChildRunID)
		check.NoError(t, err, "WaitForRun ramp-up")
		if r.Status != domain.RunStatusCompleted {
			t.Fatalf("expected ramp-up child %d completed, got %s", i, r.Status)
		}
	}

	if snap := engine.pacer.Snapshot("mock"); snap.State != pacerStateSteady || snap.DelegatedLimit != 3 {
		t.Fatalf("expected pacer to ramp back to steady limit 3, got %+v", snap)
	}
}

func TestOrchestratorForegroundBypassesDelegationCapacityAndRecovery(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	adapter := mock.New(mock.WithInstanceID("mock"), mock.WithDriver(domain.DriverClaude))
	adapter.SetSessionStoreKey("/shared/fg-acct")
	// 1st script: parent thread holds open.
	// 2nd script: delegated child 1 holds open (occupying the sole delegated slot).
	// 3rd script: foreground thread prompt completes immediately.
	adapter.EnqueueScript(
		mock.TurnScript{WaitForInterrupt: true},
		mock.TurnScript{WaitForInterrupt: true},
		mock.TurnScript{TextDeltas: []string{"foreground reply"}},
	)

	engine, proj := newPacerTestEngine(t, []*mock.Adapter{adapter}, pacerConfig{
		MaxDelegatedLimit:      1,
		InitialBackoff:         5 * time.Second,
		MaxBackoff:             10 * time.Second,
		RecoveringPaceInterval: time.Second,
		CapacityRetryDelay:     50 * time.Millisecond,
	}, nil)

	parentID := createRunningParentThread(t, ctx, engine, proj.ID, "mock", "Parent With Burst")

	// Spawn 2 delegated tasks; child1 takes the only delegated slot and child2 is queued.
	child1, err := engine.Delegation.SpawnSubagent(ctx, domain.DelegatedTaskRequestCommand{
		ParentThreadID: parentID,
		Task:           "active child",
	})
	check.NoError(t, err, "SpawnSubagent child1")
	_, err = engine.Threads.WaitForCondition(ctx, child1.ChildThreadID, func(p domain.ThreadProjection) bool {
		r := findRun(&p, child1.ChildRunID)
		return r != nil && r.Status == domain.RunStatusRunning
	})
	check.NoError(t, err, "wait child1 running")

	// Also put the account into a 5-second quota hold!
	holdUntil := time.Now().UTC().Add(5 * time.Second)
	engine.pacer.RecordPressure("mock", pressureSignal{
		Kind:    pressureKindUsageLimit,
		Code:    "usage_limit",
		RetryAt: &holdUntil,
	}, time.Now().UTC())

	child2, err := engine.Delegation.SpawnSubagent(ctx, domain.DelegatedTaskRequestCommand{
		ParentThreadID: parentID,
		Task:           "queued child behind quota hold",
	})
	check.NoError(t, err, "SpawnSubagent child2")

	// Send an interactive foreground prompt on a separate thread sharing the same account.
	fgThread, err := engine.Threads.CreateThread(ctx, CreateThreadInput{
		ProjectID:       proj.ID,
		Title:           "Interactive Foreground",
		ModelSelection:  domain.ModelSelection{InstanceID: "mock", Model: "mock-model-1"},
		RuntimeMode:     domain.RuntimeModeAuto,
		InteractionMode: domain.InteractionModeDefault,
	})
	check.NoError(t, err, "CreateThread fg")

	start := time.Now()
	fgSent, err := engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{ThreadID: fgThread.Thread.ID},
		Text:        "urgent interactive prompt",
	})
	check.NoError(t, err, "SendMessage fg")

	fgRun, err := engine.Runs.WaitForRun(ctx, fgThread.Thread.ID, *fgSent.RunID)
	check.NoError(t, err, "WaitForRun fg")
	if fgRun.Status != domain.RunStatusCompleted {
		t.Fatalf("expected foreground run completed, got %s", fgRun.Status)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("foreground turn took %s; expected immediate execution without waiting for 5s quota hold", elapsed)
	}

	// Verify queued child2 is still waiting (not yet started) while foreground already finished.
	child2Proj, ok, err := engine.Threads.GetThreadProjection(ctx, child2.ChildThreadID)
	check.NoError(t, err, "GetThreadProjection child2")
	if !ok {
		t.Fatalf("child2 projection missing")
	}
	if r := findRun(&child2Proj, child2.ChildRunID); r == nil || r.Status != domain.RunStatusStarting {
		t.Fatalf("expected child2 to remain deferred in starting state, got %+v", r)
	}
}
