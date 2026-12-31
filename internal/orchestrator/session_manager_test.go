package orchestrator

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/testkit/check"
)

type envCapturingAdapter struct {
	*mock.Adapter
	mu       sync.Mutex
	captured map[domain.ThreadID]map[string]string
}

func (a *envCapturingAdapter) OpenSession(ctx context.Context, input provider.OpenSessionInput) (provider.SessionHandle, error) {
	a.mu.Lock()
	if a.captured == nil {
		a.captured = make(map[domain.ThreadID]map[string]string)
	}
	a.captured[input.ThreadID] = maps.Clone(input.Env)
	a.mu.Unlock()
	return a.Adapter.OpenSession(ctx, input)
}

func TestRestartSessionResumesConversationInFreshSessionAndRejectsBusyThread(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, false)
	tid := env.createThread("Restart", false).Thread.ID
	send := func(text string) {
		t.Helper()
		_, err := env.engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
			BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdMessageDispatch},
			Text:        text,
		})
		check.NoError(t, err, "SendMessage")
	}
	settle := func() (domain.ProviderSessionID, domain.ProviderThread) {
		t.Helper()
		check.NoError(t, env.engine.WaitThreadSettled(ctx, tid), "WaitThreadSettled")
		handle, live := env.engine.sessions.GetByThread(tid)
		if !live {
			t.Fatal("expected a live provider session after the turn")
		}
		proj, _, err := env.engine.Threads.GetThreadProjection(ctx, tid)
		check.NoError(t, err, "GetThreadProjection")
		return handle.SessionID(), *resolveEffectProviderThread(&proj, nil)
	}
	restart := func() (domain.CommandReceipt, error) {
		return env.engine.Dispatch(ctx, domain.ThreadSessionRestartCommand{
			BaseCommand: domain.BaseCommand{ThreadID: tid, Type: domain.CmdThreadSessionRestart},
		})
	}

	send("first")
	firstSession, firstThread := settle()

	receipt, err := restart()
	check.NoError(t, err, "restart idle thread")
	check.NoError(t, env.engine.WaitForCommandEffects(ctx, receipt.CommandID), "WaitForCommandEffects")

	send("second")
	secondSession, secondThread := settle()
	if secondSession == firstSession {
		t.Fatalf("next turn reused session %s", firstSession)
	}
	if secondThread.NativeThreadRef.NativeID != firstThread.NativeThreadRef.NativeID {
		t.Fatalf("native thread = %s, want resumed %s", secondThread.NativeThreadRef.NativeID, firstThread.NativeThreadRef.NativeID)
	}

	env.mockAdapter.EnqueueScript(mock.TurnScript{WaitForSteer: true})
	send("third")
	_, err = env.engine.Threads.WaitForCondition(ctx, tid, func(p domain.ThreadProjection) bool {
		return CommandPolicy{}.HasRunningProviderTurn(&p, CommandPolicy{}.ActiveRun(&p))
	})
	check.NoError(t, err, "wait for running provider turn")
	if _, err := restart(); !errors.Is(err, ErrActiveRunInProgress) {
		t.Fatalf("restart busy thread = %v, want ErrActiveRunInProgress", err)
	}
}

func TestSessionManagerInjectsIsolatedSessionEnvPerWorkspace(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	adapter := &envCapturingAdapter{Adapter: mock.New(mock.WithInstanceID("mock"))}
	reg := provider.NewRegistry()
	if err := reg.Register(adapter); err != nil {
		t.Fatalf("register adapter: %v", err)
	}

	workDir := filepath.Join(t.TempDir(), "work")
	personalDir := filepath.Join(t.TempDir(), "personal")
	failingDir := filepath.Join(t.TempDir(), "failing")

	engine, err := NewEngine(EngineConfig{
		Store:              st,
		Registry:           reg,
		DisableCheckpoints: true,
		SessionEnv: func(_ context.Context, _ domain.ProviderInstanceID, cwd string) (map[string]string, error) {
			switch cwd {
			case workDir:
				return map[string]string{"GH_TOKEN": "gho_work_token", "GH_HOST": "ghe.corp.local"}, nil
			case personalDir:
				return map[string]string{"GH_TOKEN": "gho_personal_token"}, nil
			case failingDir:
				return nil, errors.New(`GitHub account "missing" on github.com is not authenticated in gh`)
			default:
				return nil, nil
			}
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { _ = engine.Close(context.Background()) })

	workThread := domain.NewThreadID()
	personalThread := domain.NewThreadID()

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _, err := engine.sessions.EnsureSession(ctx, workThread, adapter, provider.OpenSessionInput{
			ThreadID:      workThread,
			RuntimePolicy: provider.RuntimePolicy{Cwd: workDir},
		})
		if err != nil {
			errs <- err
		}
	}()
	go func() {
		defer wg.Done()
		_, _, err := engine.sessions.EnsureSession(ctx, personalThread, adapter, provider.OpenSessionInput{
			ThreadID:      personalThread,
			RuntimePolicy: provider.RuntimePolicy{Cwd: personalDir},
		})
		if err != nil {
			errs <- err
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent EnsureSession: %v", err)
	}

	adapter.mu.Lock()
	gotWork := adapter.captured[workThread]
	gotPersonal := adapter.captured[personalThread]
	adapter.mu.Unlock()

	if gotWork["GH_TOKEN"] != "gho_work_token" || gotWork["GH_HOST"] != "ghe.corp.local" {
		t.Fatalf("work thread env = %+v, want work token + GH_HOST", gotWork)
	}
	if gotPersonal["GH_TOKEN"] != "gho_personal_token" || gotPersonal["GH_HOST"] != "" {
		t.Fatalf("personal thread env = %+v, want personal token without GH_HOST", gotPersonal)
	}

	_, _, err = engine.sessions.EnsureSession(ctx, domain.NewThreadID(), adapter, provider.OpenSessionInput{
		ThreadID:      domain.NewThreadID(),
		RuntimePolicy: provider.RuntimePolicy{Cwd: failingDir},
	})
	if err == nil {
		t.Fatal("expected error when SessionEnv fails")
	}
}
