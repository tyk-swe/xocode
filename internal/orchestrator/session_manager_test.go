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
