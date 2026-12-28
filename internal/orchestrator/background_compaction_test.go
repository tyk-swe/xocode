package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/testkit/check"
)

type bgCompactionTestEnv struct {
	t           *testing.T
	engine      *Engine
	adapter     *mock.Adapter
	secondary   *mock.Adapter
	project     domain.Project
	workspace   string
	compaction  config.CompactionConfig
	compactionM sync.Mutex
}

func newBGCompactionTestEnv(
	t *testing.T,
	withGitRepo bool,
	adapterOpts []mock.Option,
	maxConcurrent int,
	timeout time.Duration,
	extraAdapters ...provider.ProviderAdapter,
) *bgCompactionTestEnv {
	t.Helper()
	ctx := context.Background()

	workspace := t.TempDir()
	if withGitRepo {
		initTestGitRepo(t, workspace)
	}

	dbPath := filepath.Join(t.TempDir(), "state.db")
	st, err := store.Open(ctx, dbPath)
	check.NoError(t, err, "store.Open")

	caps := mock.DefaultCapabilities()
	caps.Context.CanCompactContext = true
	opts := append([]mock.Option{mock.WithCapabilities(caps)}, adapterOpts...)
	adapter := mock.New(opts...)

	reg := provider.NewRegistry()
	check.NoError(t, reg.Register(adapter), "register primary mock adapter")

	var secondary *mock.Adapter
	for _, extra := range extraAdapters {
		check.NoError(t, reg.Register(extra), "register extra adapter")
		if m, ok := extra.(*mock.Adapter); ok && secondary == nil {
			secondary = m
		}
	}

	var cpStore *checkpoint.Store
	disableCP := true
	if withGitRepo {
		cpStore = checkpoint.NewStore()
		disableCP = false
	}

	env := &bgCompactionTestEnv{
		t:         t,
		adapter:   adapter,
		secondary: secondary,
		workspace: workspace,
		compaction: config.CompactionConfig{
			AutoCompactTokens:      100_000,
			BackgroundCompactRatio: new(0.65),
		},
	}

	engine, err := NewEngine(EngineConfig{
		Store:                       st,
		Registry:                    reg,
		Checkpoints:                 cpStore,
		DisableCheckpoints:          disableCP,
		WorkerCount:                 2,
		WorkerPollInterval:          10 * time.Millisecond,
		MaxBackgroundCompactions:    maxConcurrent,
		BackgroundCompactionTimeout: timeout,
		CompactionConfig: func() config.CompactionConfig {
			env.compactionM.Lock()
			defer env.compactionM.Unlock()
			return env.compaction
		},
	})
	check.NoError(t, err, "NewEngine")
	_, err = engine.Start(ctx)
	check.NoError(t, err, "engine.Start")
	env.engine = engine

	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = engine.Close(closeCtx)
		_ = st.Close()
	})

	proj, err := engine.Projects.AddProject(ctx, AddProjectInput{
		Title:         "BG Compaction Repo",
		WorkspaceRoot: workspace,
	})
	check.NoError(t, err, "AddProject")
	env.project = proj

	return env
}

func (env *bgCompactionTestEnv) createThread(title string, instanceID domain.ProviderInstanceID) domain.ThreadProjection {
	env.t.Helper()
	if instanceID == "" {
		instanceID = env.adapter.InstanceID()
	}
	res, err := env.engine.Threads.CreateThread(context.Background(), CreateThreadInput{
		ProjectID:      env.project.ID,
		Title:          title,
		ModelSelection: domain.ModelSelection{InstanceID: instanceID, Model: "mock-model"},
		RuntimeMode:    domain.RuntimeModeFullAccess,
	})
	check.NoError(env.t, err, "CreateThread")
	return res
}

func (env *bgCompactionTestEnv) sendAndWait(ctx context.Context, threadID domain.ThreadID, text string, fresh bool) domain.Run {
	env.t.Helper()
	res, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand:  domain.BaseCommand{ThreadID: threadID},
		Text:         text,
		FreshContext: fresh,
	})
	check.NoError(env.t, err, "SendMessage")
	run, err := env.engine.Runs.WaitForRun(ctx, threadID, *res.RunID)
	check.NoError(env.t, err, "WaitForRun")
	return run
}

func (env *bgCompactionTestEnv) waitForReady(ctx context.Context, threadID domain.ThreadID) {
	env.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		env.engine.bgCompaction.mu.Lock()
		st := env.engine.bgCompaction.states[threadID]
		ready := st != nil && st.ready != nil && st.inFlight == nil
		env.engine.bgCompaction.mu.Unlock()
		if ready {
			return
		}
		select {
		case <-ctx.Done():
			env.t.Fatalf("context cancelled waiting for prepared compaction: %v", ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	env.t.Fatalf("timed out waiting for prepared compaction on thread %s", threadID)
}

func (env *bgCompactionTestEnv) waitForIdleSlot(ctx context.Context, threadID domain.ThreadID) {
	env.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		env.engine.bgCompaction.mu.Lock()
		st := env.engine.bgCompaction.states[threadID]
		idle := st == nil || st.inFlight == nil
		env.engine.bgCompaction.mu.Unlock()
		if idle {
			return
		}
		select {
		case <-ctx.Done():
			env.t.Fatalf("context cancelled waiting for idle compaction slot: %v", ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	env.t.Fatalf("timed out waiting for idle compaction slot on thread %s", threadID)
}

type nonPreparedAdapter struct {
	provider.ProviderAdapter
}

func TestBackgroundCompactionTriggersAtThresholdAndAdoptsOnNextTurn(t *testing.T) {
	t.Parallel()

	t.Run("below_threshold_does_not_prepare", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		env := newBGCompactionTestEnv(t, false, nil, 2, 5*time.Second)
		thread := env.createThread("Below threshold", "")

		env.adapter.EnqueueScript(
			mock.TurnScript{
				TextDeltas: []string{"turn 1"},
				TokenUsage: &domain.TokenUsage{UsedTokens: 64_999, InputTokens: 60_000, OutputTokens: 4_999},
			},
			mock.TurnScript{
				TextDeltas: []string{"turn 2"},
			},
		)

		run1 := env.sendAndWait(ctx, thread.Thread.ID, "first turn", false)
		if run1.Status != domain.RunStatusCompleted {
			t.Fatalf("run1 status = %s, want completed", run1.Status)
		}
		run2 := env.sendAndWait(ctx, thread.Thread.ID, "second turn", false)
		if run2.Status != domain.RunStatusCompleted {
			t.Fatalf("run2 status = %s, want completed", run2.Status)
		}

		if got := len(env.adapter.PrepareCompactionCalls()); got != 0 {
			t.Fatalf("PrepareCompaction called %d times below threshold, want 0", got)
		}
		calls := env.adapter.StartCalls()
		if len(calls) != 2 {
			t.Fatalf("StartCalls = %d, want 2", len(calls))
		}
		if calls[0].ProviderThread.ID != calls[1].ProviderThread.ID {
			t.Fatalf("expected turn 2 to stay on live thread %s, got %s", calls[0].ProviderThread.ID, calls[1].ProviderThread.ID)
		}
	})

	t.Run("at_threshold_prepares_in_background_and_adopts_on_next_turn", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		started := make(chan struct{}, 1)
		release := make(chan struct{})
		env := newBGCompactionTestEnv(t, false, []mock.Option{
			mock.WithPrepareCompactionHook(func(ctx context.Context, input provider.PrepareCompactionInput) (provider.PreparedCompaction, error) {
				select {
				case started <- struct{}{}:
				default:
				}
				select {
				case <-release:
				case <-ctx.Done():
					return provider.PreparedCompaction{}, ctx.Err()
				}
				now := time.Now().UTC()
				ptID := domain.NewProviderThreadID()
				tid := input.ThreadID
				return provider.PreparedCompaction{
					ProviderThread: domain.ProviderThread{
						ID:                 ptID,
						Driver:             domain.DriverMock,
						ProviderInstanceID: input.ModelSelection.InstanceID,
						AppThreadID:        &tid,
						Status:             domain.ProviderThreadIdle,
						NativeThreadRef: &domain.ProviderRef{
							Driver:   domain.DriverMock,
							NativeID: "native-compacted-" + string(ptID),
							Strength: domain.NativeRefStrong,
						},
						ForkedFrom: &domain.ProviderThreadForkOrigin{ProviderThreadID: input.SourceProviderThread.ID},
						CreatedAt:  now,
						UpdatedAt:  now,
					},
					Summary: "compacted summary",
				}, nil
			}),
		}, 2, 5*time.Second)

		thread := env.createThread("Active threshold", "")
		env.adapter.EnqueueScript(
			mock.TurnScript{
				TextDeltas: []string{"turn 1 done"},
				TokenUsage: &domain.TokenUsage{UsedTokens: 65_000, InputTokens: 60_000, OutputTokens: 5_000},
			},
			mock.TurnScript{
				TextDeltas: []string{"turn 2 on compacted"},
			},
		)

		run1 := env.sendAndWait(ctx, thread.Thread.ID, "first turn", false)
		if run1.Status != domain.RunStatusCompleted {
			t.Fatalf("run1 status = %s, want completed (must not block on background compaction)", run1.Status)
		}

		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for background compaction to start")
		}

		close(release)
		env.waitForReady(ctx, thread.Thread.ID)

		run2 := env.sendAndWait(ctx, thread.Thread.ID, "second turn", false)
		if run2.Status != domain.RunStatusCompleted {
			t.Fatalf("run2 status = %s, want completed", run2.Status)
		}

		calls := env.adapter.StartCalls()
		if len(calls) != 2 {
			t.Fatalf("StartCalls = %d, want 2", len(calls))
		}
		if calls[0].ProviderThread.ID == calls[1].ProviderThread.ID {
			t.Fatalf("expected turn 2 to adopt compacted provider thread, both used %s", calls[0].ProviderThread.ID)
		}
		if calls[1].ProviderThread.NativeThreadRef == nil || !strings.HasPrefix(calls[1].ProviderThread.NativeThreadRef.NativeID, "native-compacted-") {
			t.Fatalf("expected compacted native thread ID, got %+v", calls[1].ProviderThread.NativeThreadRef)
		}

		proj, found, err := env.engine.Threads.GetThreadProjection(ctx, thread.Thread.ID)
		check.NoError(t, err, "GetThreadProjection")
		if !found {
			t.Fatal("thread projection not found")
		}
		if proj.Thread.ActiveProviderThreadID == nil || *proj.Thread.ActiveProviderThreadID != calls[1].ProviderThread.ID {
			t.Fatalf("ActiveProviderThreadID = %v, want %s", proj.Thread.ActiveProviderThreadID, calls[1].ProviderThread.ID)
		}
		if !slices.ContainsFunc(proj.TurnItems, func(it domain.TurnItem) bool {
			return it.Type == domain.TurnItemCompaction && it.RunID != nil && *it.RunID == run2.ID
		}) {
			t.Fatalf("expected compaction TurnItem recorded on run2")
		}
	})

	t.Run("event_turn_updated_triggers_background_compaction", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		env := newBGCompactionTestEnv(t, false, nil, 2, 5*time.Second)
		thread := env.createThread("TurnUpdated trigger", "")
		tid := thread.Thread.ID

		now := time.Now().UTC()
		runID := domain.NewRunID()
		nodeID := domain.NewNodeID()
		ptID := domain.NewProviderThreadID()
		turnID := domain.NewProviderTurnID()
		err := env.engine.updateThread(ctx, tid, func(change *threadChange) error {
			pt := domain.ProviderThread{
				ID:                 ptID,
				Driver:             domain.DriverMock,
				ProviderInstanceID: env.adapter.InstanceID(),
				AppThreadID:        &tid,
				Status:             domain.ProviderThreadActive,
				NativeThreadRef: &domain.ProviderRef{
					Driver:   domain.DriverMock,
					NativeID: "native-live-turn-updated",
					Strength: domain.NativeRefStrong,
				},
				CreatedAt: now,
				UpdatedAt: now,
			}
			if err := change.emit(domain.EventProviderThreadUpdated, pt, &runID, nil); err != nil {
				return err
			}
			run := domain.Run{
				ID:                 runID,
				ThreadID:           tid,
				Ordinal:            1,
				Status:             domain.RunStatusRunning,
				ProviderInstanceID: env.adapter.InstanceID(),
				ModelSelection:     domain.ModelSelection{InstanceID: env.adapter.InstanceID(), Model: "mock-model"},
				ProviderThreadID:   &ptID,
				RootNodeID:         &nodeID,
				StartedAt:          &now,
			}
			return change.emit(domain.EventRunCreated, run, &runID, &nodeID)
		})
		check.NoError(t, err, "seed active run")

		err = env.engine.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
			Type:             provider.EventTurnUpdated,
			Driver:           domain.DriverMock,
			ThreadID:         tid,
			RunID:            &runID,
			ProviderThreadID: &ptID,
			ProviderTurn: &domain.ProviderTurn{
				ID:               turnID,
				ProviderThreadID: ptID,
				NodeID:           nodeID,
				Status:           domain.ProviderTurnRunning,
				TokenUsage:       &domain.TokenUsage{UsedTokens: 66_000, InputTokens: 60_000, OutputTokens: 6_000},
				StartedAt:        &now,
			},
		})
		check.NoError(t, err, "IngestProviderEvent(EventTurnUpdated)")

		env.waitForReady(ctx, tid)
		if got := len(env.adapter.PrepareCompactionCalls()); got != 1 {
			t.Fatalf("PrepareCompaction calls = %d, want 1", got)
		}
	})
}

func TestBackgroundCompactionGuardrails(t *testing.T) {
	t.Parallel()

	t.Run("skips_scheduled_sessions", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		env := newBGCompactionTestEnv(t, false, nil, 2, 5*time.Second)
		thread := env.createThread("Scheduled", "")

		env.adapter.EnqueueScript(mock.TurnScript{
			TextDeltas: []string{"scheduled done"},
			TokenUsage: &domain.TokenUsage{UsedTokens: 80_000},
		})
		res, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
			BaseCommand:     domain.BaseCommand{ThreadID: thread.Thread.ID},
			Text:            "scheduled check",
			FreshContext:    true,
			ScheduledTaskID: "sched_1",
		})
		check.NoError(t, err, "SendMessage scheduled")
		run, err := env.engine.Runs.WaitForRun(ctx, thread.Thread.ID, *res.RunID)
		check.NoError(t, err, "WaitForRun")
		if run.Status != domain.RunStatusCompleted {
			t.Fatalf("status = %s, want completed", run.Status)
		}
		if got := len(env.adapter.PrepareCompactionCalls()); got != 0 {
			t.Fatalf("scheduled session triggered PrepareCompaction %d times, want 0", got)
		}
	})

	t.Run("skips_provider_without_can_compact_or_can_fork", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name       string
			canCompact bool
			canFork    bool
		}{
			{"no_compact", false, true},
			{"no_fork", true, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()

				caps := mock.DefaultCapabilities()
				caps.Context.CanCompactContext = tc.canCompact
				caps.Threads.CanForkThread = tc.canFork
				env := newBGCompactionTestEnv(t, false, []mock.Option{mock.WithCapabilities(caps)}, 2, 5*time.Second)
				thread := env.createThread(tc.name, "")

				env.adapter.EnqueueScript(mock.TurnScript{
					TextDeltas: []string{"ok"},
					TokenUsage: &domain.TokenUsage{UsedTokens: 80_000},
				})
				run := env.sendAndWait(ctx, thread.Thread.ID, "hello", false)
				if run.Status != domain.RunStatusCompleted {
					t.Fatalf("status = %s, want completed", run.Status)
				}
				if got := len(env.adapter.PrepareCompactionCalls()); got != 0 {
					t.Fatalf("PrepareCompaction called %d times, want 0", got)
				}
			})
		}
	})

	t.Run("skips_provider_without_prepared_compaction_interface", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		caps := mock.DefaultCapabilities()
		caps.Context.CanCompactContext = true
		caps.Threads.CanForkThread = true
		inner := mock.New(mock.WithInstanceID("mock-no-prep"), mock.WithCapabilities(caps))
		wrapped := nonPreparedAdapter{ProviderAdapter: inner}

		env := newBGCompactionTestEnv(t, false, nil, 2, 5*time.Second, wrapped)
		thread := env.createThread("No prepared interface", wrapped.InstanceID())

		inner.EnqueueScript(mock.TurnScript{
			TextDeltas: []string{"ok"},
			TokenUsage: &domain.TokenUsage{UsedTokens: 80_000},
		})
		run := env.sendAndWait(ctx, thread.Thread.ID, "hello", false)
		if run.Status != domain.RunStatusCompleted {
			t.Fatalf("status = %s, want completed", run.Status)
		}
		if got := len(inner.PrepareCompactionCalls()); got != 0 {
			t.Fatalf("PrepareCompaction called %d times, want 0", got)
		}
	})
}

func TestBackgroundCompactionSingleSlotAndGlobalConcurrencyCap(t *testing.T) {
	t.Parallel()

	t.Run("single_slot_per_active_provider_thread", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		var calls atomic.Int32
		release := make(chan struct{})
		env := newBGCompactionTestEnv(t, false, []mock.Option{
			mock.WithPrepareCompactionHook(func(ctx context.Context, input provider.PrepareCompactionInput) (provider.PreparedCompaction, error) {
				calls.Add(1)
				select {
				case <-release:
				case <-ctx.Done():
					return provider.PreparedCompaction{}, ctx.Err()
				}
				now := time.Now().UTC()
				ptID := domain.NewProviderThreadID()
				tid := input.ThreadID
				return provider.PreparedCompaction{
					ProviderThread: domain.ProviderThread{
						ID:                 ptID,
						Driver:             domain.DriverMock,
						ProviderInstanceID: input.ModelSelection.InstanceID,
						AppThreadID:        &tid,
						Status:             domain.ProviderThreadIdle,
						NativeThreadRef:    &domain.ProviderRef{Driver: domain.DriverMock, NativeID: "native-compacted-" + string(ptID), Strength: domain.NativeRefStrong},
						CreatedAt:          now,
						UpdatedAt:          now,
					},
				}, nil
			}),
		}, 2, 5*time.Second)

		thread := env.createThread("Single slot", "")
		tid := thread.Thread.ID
		now := time.Now().UTC()
		runID := domain.NewRunID()
		nodeID := domain.NewNodeID()
		ptID := domain.NewProviderThreadID()
		check.NoError(t, env.engine.updateThread(ctx, tid, func(change *threadChange) error {
			pt := domain.ProviderThread{
				ID:                 ptID,
				Driver:             domain.DriverMock,
				ProviderInstanceID: env.adapter.InstanceID(),
				AppThreadID:        &tid,
				Status:             domain.ProviderThreadActive,
				NativeThreadRef:    &domain.ProviderRef{Driver: domain.DriverMock, NativeID: "native-live-single", Strength: domain.NativeRefStrong},
				CreatedAt:          now,
				UpdatedAt:          now,
			}
			if err := change.emit(domain.EventProviderThreadUpdated, pt, &runID, nil); err != nil {
				return err
			}
			run := domain.Run{
				ID:                 runID,
				ThreadID:           tid,
				Ordinal:            1,
				Status:             domain.RunStatusRunning,
				ProviderInstanceID: env.adapter.InstanceID(),
				ModelSelection:     domain.ModelSelection{InstanceID: env.adapter.InstanceID(), Model: "mock-model"},
				ProviderThreadID:   &ptID,
				RootNodeID:         &nodeID,
				StartedAt:          &now,
			}
			return change.emit(domain.EventRunCreated, run, &runID, &nodeID)
		}))

		for i := range 5 {
			check.NoError(t, env.engine.Runtime.IngestProviderEvent(ctx, provider.ProviderEvent{
				Type:             provider.EventTokenUsageUpdated,
				Driver:           domain.DriverMock,
				ThreadID:         tid,
				RunID:            &runID,
				ProviderThreadID: &ptID,
				TokenUsage:       &domain.TokenUsage{UsedTokens: 65_000 + i*1000},
			}))
		}

		close(release)
		env.waitForReady(ctx, tid)

		if got := calls.Load(); got != 1 {
			t.Fatalf("PrepareCompaction called %d times for one active provider thread, want 1", got)
		}
	})

	t.Run("global_concurrency_cap", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		var (
			inFlight    atomic.Int32
			maxInFlight atomic.Int32
			started     atomic.Int32
		)
		release := make(chan struct{})
		env := newBGCompactionTestEnv(t, false, []mock.Option{
			mock.WithPrepareCompactionHook(func(ctx context.Context, input provider.PrepareCompactionInput) (provider.PreparedCompaction, error) {
				cur := inFlight.Add(1)
				for {
					prev := maxInFlight.Load()
					if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				started.Add(1)
				defer inFlight.Add(-1)
				select {
				case <-release:
				case <-ctx.Done():
					return provider.PreparedCompaction{}, ctx.Err()
				}
				now := time.Now().UTC()
				ptID := domain.NewProviderThreadID()
				tid := input.ThreadID
				return provider.PreparedCompaction{
					ProviderThread: domain.ProviderThread{
						ID:                 ptID,
						Driver:             domain.DriverMock,
						ProviderInstanceID: input.ModelSelection.InstanceID,
						AppThreadID:        &tid,
						Status:             domain.ProviderThreadIdle,
						NativeThreadRef:    &domain.ProviderRef{Driver: domain.DriverMock, NativeID: "native-compacted-" + string(ptID), Strength: domain.NativeRefStrong},
						CreatedAt:          now,
						UpdatedAt:          now,
					},
				}, nil
			}),
		}, 2, 5*time.Second)

		var threadIDs []domain.ThreadID
		for i := range 4 {
			th := env.createThread(fmt.Sprintf("Cap thread %d", i), "")
			threadIDs = append(threadIDs, th.Thread.ID)
			env.adapter.EnqueueScript(mock.TurnScript{
				TextDeltas: []string{"done"},
				TokenUsage: &domain.TokenUsage{UsedTokens: 70_000},
			})
		}

		for _, tid := range threadIDs {
			run := env.sendAndWait(ctx, tid, "work", false)
			if run.Status != domain.RunStatusCompleted {
				t.Fatalf("run status = %s, want completed", run.Status)
			}
		}

		deadline := time.Now().Add(3 * time.Second)
		for started.Load() < 2 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(40 * time.Millisecond)
		if got := maxInFlight.Load(); got > 2 {
			t.Fatalf("max concurrent background compactions = %d, want <= 2", got)
		}

		close(release)
		for _, tid := range threadIDs {
			env.waitForReady(ctx, tid)
		}
		if got := maxInFlight.Load(); got > 2 {
			t.Fatalf("max concurrent background compactions after drain = %d, want <= 2", got)
		}
		if got := started.Load(); got != 4 {
			t.Fatalf("total prepared compactions = %d, want 4", got)
		}
	})
}

func TestBackgroundCompactionInvalidation(t *testing.T) {
	t.Parallel()

	t.Run("manual_compact_discards_prepared_copy", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		env := newBGCompactionTestEnv(t, false, nil, 2, 5*time.Second)
		thread := env.createThread("Manual compact invalidation", "")

		env.adapter.EnqueueScript(
			mock.TurnScript{TextDeltas: []string{"turn 1"}, TokenUsage: &domain.TokenUsage{UsedTokens: 70_000}},
			mock.TurnScript{TextDeltas: []string{"manual compact done"}},
			mock.TurnScript{TextDeltas: []string{"turn 3"}},
		)

		env.sendAndWait(ctx, thread.Thread.ID, "first", false)
		env.waitForReady(ctx, thread.Thread.ID)

		env.sendAndWait(ctx, thread.Thread.ID, domain.CompactCommand, false)
		env.sendAndWait(ctx, thread.Thread.ID, "after manual compact", false)

		calls := env.adapter.StartCalls()
		if len(calls) != 3 {
			t.Fatalf("StartCalls = %d, want 3", len(calls))
		}
		if calls[2].ProviderThread.NativeThreadRef != nil && strings.HasPrefix(calls[2].ProviderThread.NativeThreadRef.NativeID, "native-compacted-") {
			t.Fatalf("stale prepared compaction was adopted after manual /compact: %+v", calls[2].ProviderThread)
		}
	})

	t.Run("fresh_context_run_discards_prepared_copy", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		env := newBGCompactionTestEnv(t, false, nil, 2, 5*time.Second)
		thread := env.createThread("Fresh context invalidation", "")

		env.adapter.EnqueueScript(
			mock.TurnScript{TextDeltas: []string{"turn 1"}, TokenUsage: &domain.TokenUsage{UsedTokens: 70_000}},
			mock.TurnScript{TextDeltas: []string{"fresh turn"}},
		)

		env.sendAndWait(ctx, thread.Thread.ID, "first", false)
		env.waitForReady(ctx, thread.Thread.ID)

		env.sendAndWait(ctx, thread.Thread.ID, "start fresh", true)

		calls := env.adapter.StartCalls()
		if len(calls) != 2 {
			t.Fatalf("StartCalls = %d, want 2", len(calls))
		}
		if calls[1].ProviderThread.NativeThreadRef != nil && strings.HasPrefix(calls[1].ProviderThread.NativeThreadRef.NativeID, "native-compacted-") {
			t.Fatalf("stale prepared compaction was adopted on fresh-context run: %+v", calls[1].ProviderThread)
		}
	})

	t.Run("checkpoint_rollback_discards_prepared_copy", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		env := newBGCompactionTestEnv(t, true, nil, 2, 5*time.Second)
		thread := env.createThread("Rollback invalidation", "")

		env.adapter.EnqueueScript(
			mock.TurnScript{TextDeltas: []string{"turn 1"}, TokenUsage: &domain.TokenUsage{UsedTokens: 70_000}},
			mock.TurnScript{TextDeltas: []string{"after rollback"}},
		)

		env.sendAndWait(ctx, thread.Thread.ID, "first", false)
		env.waitForReady(ctx, thread.Thread.ID)

		proj, found, err := env.engine.Threads.GetThreadProjection(ctx, thread.Thread.ID)
		check.NoError(t, err, "GetThreadProjection")
		if !found || len(proj.Checkpoints) == 0 {
			t.Fatalf("expected baseline checkpoint, got %+v", proj.Checkpoints)
		}
		baselineCP := proj.Checkpoints[0]

		_, err = env.engine.Checkpoints.RollbackToCheckpoint(ctx, domain.CheckpointRollbackCommand{
			BaseCommand:  domain.BaseCommand{ThreadID: thread.Thread.ID},
			CheckpointID: baselineCP.ID,
			RestoreFiles: true,
		})
		check.NoError(t, err, "RollbackToCheckpoint")

		_, err = env.engine.Threads.WaitForCondition(ctx, thread.Thread.ID, func(p domain.ThreadProjection) bool {
			return p.Thread.RollbackRequestID == nil
		})
		check.NoError(t, err, "wait for rollback completion")

		env.sendAndWait(ctx, thread.Thread.ID, "after rollback", false)

		calls := env.adapter.StartCalls()
		if len(calls) != 2 {
			t.Fatalf("StartCalls = %d, want 2", len(calls))
		}
		if calls[1].ProviderThread.NativeThreadRef != nil && strings.HasPrefix(calls[1].ProviderThread.NativeThreadRef.NativeID, "native-compacted-") {
			t.Fatalf("stale prepared compaction was adopted after checkpoint rollback: %+v", calls[1].ProviderThread)
		}
	})

	t.Run("provider_switch_discards_prepared_copy", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		secondaryCaps := mock.DefaultCapabilities()
		secondaryCaps.Context.CanCompactContext = true
		secondary := mock.New(
			mock.WithInstanceID("mock-secondary"),
			mock.WithCapabilities(secondaryCaps),
		)
		env := newBGCompactionTestEnv(t, false, nil, 2, 5*time.Second, secondary)
		thread := env.createThread("Provider switch invalidation", "")

		env.adapter.EnqueueScript(
			mock.TurnScript{TextDeltas: []string{"turn 1"}, TokenUsage: &domain.TokenUsage{UsedTokens: 70_000}},
		)
		secondary.EnqueueScript(
			mock.TurnScript{TextDeltas: []string{"turn 2 on secondary"}},
		)

		env.sendAndWait(ctx, thread.Thread.ID, "first", false)
		env.waitForReady(ctx, thread.Thread.ID)

		_, err := env.engine.Transfers.SwitchProvider(ctx, domain.ProviderSwitchCommand{
			BaseCommand:    domain.BaseCommand{ThreadID: thread.Thread.ID},
			ModelSelection: domain.ModelSelection{InstanceID: secondary.InstanceID(), Model: "mock-model"},
		})
		check.NoError(t, err, "SwitchProvider")

		env.sendAndWait(ctx, thread.Thread.ID, "on secondary", false)

		calls := secondary.StartCalls()
		if len(calls) != 1 {
			t.Fatalf("secondary StartCalls = %d, want 1", len(calls))
		}
		if calls[0].ProviderThread.NativeThreadRef != nil && strings.HasPrefix(calls[0].ProviderThread.NativeThreadRef.NativeID, "native-compacted-") {
			t.Fatalf("stale prepared compaction was adopted after provider switch: %+v", calls[0].ProviderThread)
		}
	})
}

func TestBackgroundCompactionFailureTimeoutAndFallback(t *testing.T) {
	t.Parallel()

	t.Run("prepare_failure_clears_slot_and_runs_next_turn_on_live_session", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		env := newBGCompactionTestEnv(t, false, []mock.Option{
			mock.WithPrepareCompactionHook(func(context.Context, provider.PrepareCompactionInput) (provider.PreparedCompaction, error) {
				return provider.PreparedCompaction{}, errors.New("compaction exploded")
			}),
		}, 2, 5*time.Second)

		thread := env.createThread("Failure fallback", "")
		env.adapter.EnqueueScript(
			mock.TurnScript{TextDeltas: []string{"turn 1"}, TokenUsage: &domain.TokenUsage{UsedTokens: 70_000}},
			mock.TurnScript{TextDeltas: []string{"turn 2 live"}},
		)

		run1 := env.sendAndWait(ctx, thread.Thread.ID, "first", false)
		if run1.Status != domain.RunStatusCompleted {
			t.Fatalf("run1 status = %s, want completed", run1.Status)
		}
		env.waitForIdleSlot(ctx, thread.Thread.ID)

		run2 := env.sendAndWait(ctx, thread.Thread.ID, "second", false)
		if run2.Status != domain.RunStatusCompleted {
			t.Fatalf("run2 status = %s, want completed", run2.Status)
		}

		calls := env.adapter.StartCalls()
		if len(calls) != 2 {
			t.Fatalf("StartCalls = %d, want 2", len(calls))
		}
		if calls[0].ProviderThread.ID != calls[1].ProviderThread.ID {
			t.Fatalf("expected turn 2 on original live thread %s, got %s", calls[0].ProviderThread.ID, calls[1].ProviderThread.ID)
		}
	})

	t.Run("prepare_timeout_clears_slot_and_runs_next_turn_on_live_session", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		env := newBGCompactionTestEnv(t, false, []mock.Option{
			mock.WithPrepareCompactionHook(func(ctx context.Context, _ provider.PrepareCompactionInput) (provider.PreparedCompaction, error) {
				<-ctx.Done()
				return provider.PreparedCompaction{}, ctx.Err()
			}),
		}, 2, 50*time.Millisecond)

		thread := env.createThread("Timeout fallback", "")
		env.adapter.EnqueueScript(
			mock.TurnScript{TextDeltas: []string{"turn 1"}, TokenUsage: &domain.TokenUsage{UsedTokens: 70_000}},
			mock.TurnScript{TextDeltas: []string{"turn 2 live"}},
		)

		run1 := env.sendAndWait(ctx, thread.Thread.ID, "first", false)
		if run1.Status != domain.RunStatusCompleted {
			t.Fatalf("run1 status = %s, want completed", run1.Status)
		}
		env.waitForIdleSlot(ctx, thread.Thread.ID)

		run2 := env.sendAndWait(ctx, thread.Thread.ID, "second", false)
		if run2.Status != domain.RunStatusCompleted {
			t.Fatalf("run2 status = %s, want completed", run2.Status)
		}

		calls := env.adapter.StartCalls()
		if len(calls) != 2 {
			t.Fatalf("StartCalls = %d, want 2", len(calls))
		}
		if calls[0].ProviderThread.ID != calls[1].ProviderThread.ID {
			t.Fatalf("expected turn 2 on original live thread %s after timeout, got %s", calls[0].ProviderThread.ID, calls[1].ProviderThread.ID)
		}
	})

	t.Run("resume_error_during_swap_falls_back_to_live_session", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		var resumeAttempt atomic.Int32
		env := newBGCompactionTestEnv(t, false, []mock.Option{
			mock.WithResumeHook(func(context.Context) error {
				if resumeAttempt.Add(1) == 1 {
					return errors.New("compacted session corrupted")
				}
				return nil
			}),
		}, 2, 5*time.Second)

		thread := env.createThread("Resume fallback", "")
		env.adapter.EnqueueScript(
			mock.TurnScript{TextDeltas: []string{"turn 1"}, TokenUsage: &domain.TokenUsage{UsedTokens: 70_000}},
			mock.TurnScript{TextDeltas: []string{"turn 2 live fallback"}},
		)

		env.sendAndWait(ctx, thread.Thread.ID, "first", false)
		env.waitForReady(ctx, thread.Thread.ID)

		run2 := env.sendAndWait(ctx, thread.Thread.ID, "second", false)
		if run2.Status != domain.RunStatusCompleted {
			t.Fatalf("run2 status = %s, want completed", run2.Status)
		}

		calls := env.adapter.StartCalls()
		if len(calls) != 2 {
			t.Fatalf("StartCalls = %d, want 2", len(calls))
		}
		if calls[0].ProviderThread.ID != calls[1].ProviderThread.ID {
			t.Fatalf("expected turn 2 to fall back to live thread %s, got %s", calls[0].ProviderThread.ID, calls[1].ProviderThread.ID)
		}
	})
}
