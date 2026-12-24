package orchestrator

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/testkit/check"
)

type titleProvider struct {
	calls   atomic.Int32
	prompts chan string
	release chan struct{}
	reply   string
}

func newTitleProvider(env *orchestratorTestEnv, reply string) *titleProvider {
	p := &titleProvider{prompts: make(chan string, 8), release: make(chan struct{}), reply: reply}
	env.mockAdapter.SetTextGenerator(func(ctx context.Context, req provider.TextRequest) (string, error) {
		p.calls.Add(1)
		p.prompts <- req.Prompt
		select {
		case <-p.release:
			return p.reply, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})
	return p
}

func (env *orchestratorTestEnv) createUntitledThread(ctx context.Context, prompt string) domain.ThreadProjection {
	env.t.Helper()
	input := CreateThreadInput{
		ProjectID:      env.project.ID,
		Title:          prompt,
		GenerateTitle:  true,
		ModelSelection: domain.ModelSelection{InstanceID: env.mockAdapter.InstanceID(), Model: "mock-v1"},
	}
	if prompt != "" {
		input.InitialMessage = &domain.InitialMessageInput{MessageID: domain.NewMessageID(), Text: prompt}
	}
	proj, err := env.engine.Threads.CreateThread(ctx, input)
	if err != nil {
		env.t.Fatalf("CreateThread: %v", err)
	}
	return proj
}

func (env *orchestratorTestEnv) projection(ctx context.Context, threadID domain.ThreadID) domain.ThreadProjection {
	env.t.Helper()
	proj, ok, err := env.engine.Threads.GetThreadProjection(ctx, threadID)
	if err != nil || !ok {
		env.t.Fatalf("GetThreadProjection: ok=%v err=%v", ok, err)
	}
	return proj
}

func (env *orchestratorTestEnv) rename(ctx context.Context, threadID domain.ThreadID, title string) {
	env.t.Helper()
	env.dispatch(ctx, domain.ThreadMetadataUpdateCommand{
		BaseCommand: domain.NewBaseCommand(threadID, domain.CmdThreadMetadataUpdate),
		Title:       &title,
	})
}

func receive(t *testing.T, ctx context.Context, prompts <-chan string) string {
	t.Helper()
	select {
	case prompt := <-prompts:
		return prompt
	case <-ctx.Done():
		t.Fatal("the provider was never asked for a title")
		return ""
	}
}

func TestTheFirstTurnNamesAThreadWithoutCountingAsActivity(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	env := newOrchestratorTestEnv(t, true)
	titles := newTitleProvider(env, "Login Redirect Fix")

	thread := env.createUntitledThread(ctx, "the login page sends people back to /home instead of where they came from").Thread.ID
	prompt := receive(t, ctx, titles.prompts)
	if !strings.Contains(prompt, "sends people back to /home") || !strings.Contains(prompt, "Hello from mock.") {
		t.Fatalf("the title request did not carry the first turn:\n%s", prompt)
	}
	before := env.projection(ctx, thread)
	close(titles.release)

	named, err := env.engine.Threads.WaitForCondition(ctx, thread, func(p domain.ThreadProjection) bool {
		return p.Thread.Title == "Login Redirect Fix"
	})
	check.NoError(t, err, "wait for the generated title")
	if !named.UpdatedAt.Equal(before.UpdatedAt) || !named.Thread.UpdatedAt.Equal(before.Thread.UpdatedAt) {
		t.Fatalf("a generated title counted as activity: updated %s -> %s, thread %s -> %s",
			before.UpdatedAt, named.UpdatedAt, before.Thread.UpdatedAt, named.Thread.UpdatedAt)
	}

	run := sendAndFinish(t, ctx, env, thread, "now cover the signup page too")
	if _, err := env.engine.Runs.WaitForRun(ctx, thread, run); err != nil {
		t.Fatalf("second turn: %v", err)
	}
	check.NoError(t, env.engine.WaitIdle(ctx), "WaitIdle")
	if calls := titles.calls.Load(); calls != 1 {
		t.Fatalf("expected one title request after the first turn only, got %d", calls)
	}
}

func TestATitleTheUserChoseIsNeverReplaced(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	env := newOrchestratorTestEnv(t, false)
	titles := newTitleProvider(env, "Generated Name")

	renamedEarly := env.createUntitledThread(ctx, "").Thread.ID
	env.rename(ctx, renamedEarly, "Mine from the start")
	run := sendAndFinish(t, ctx, env, renamedEarly, "look at the flaky test")
	if _, err := env.engine.Runs.WaitForRun(ctx, renamedEarly, run); err != nil {
		t.Fatalf("first turn: %v", err)
	}

	renamedLate := env.createUntitledThread(ctx, "look at the other flaky test").Thread.ID
	receive(t, ctx, titles.prompts)
	env.rename(ctx, renamedLate, "Mine while you were thinking")
	close(titles.release)
	check.NoError(t, env.engine.WaitIdle(ctx), "WaitIdle")

	for thread, want := range map[domain.ThreadID]string{renamedEarly: "Mine from the start", renamedLate: "Mine while you were thinking"} {
		if got := env.projection(ctx, thread).Thread.Title; got != want {
			t.Fatalf("thread %s title = %q, want the user's %q", thread, got, want)
		}
	}
	if calls := titles.calls.Load(); calls != 1 {
		t.Fatalf("a thread renamed before its first turn ended still asked for a title: %d requests", calls)
	}
}

func TestRegeneratingATitleReportsTheOutcome(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	env := newOrchestratorTestEnv(t, false)
	thread := env.createThread("Named by hand", false).Thread.ID
	run := sendAndFinish(t, ctx, env, thread, "migrate the billing tables")
	if _, err := env.engine.Runs.WaitForRun(ctx, thread, run); err != nil {
		t.Fatalf("first turn: %v", err)
	}
	regenerate := func(threadID domain.ThreadID) error {
		cmd := domain.ThreadTitleRegenerateCommand{BaseCommand: domain.NewBaseCommand(threadID, domain.CmdThreadTitleRegenerate)}
		if _, err := env.engine.Dispatch(ctx, cmd); err != nil {
			return err
		}
		return env.engine.WaitForCommandEffects(ctx, cmd.CommandID)
	}

	env.mockAdapter.SetTextGenerator(func(context.Context, provider.TextRequest) (string, error) {
		return "\"Billing Table Migration.\"\n", nil
	})
	check.NoError(t, regenerate(thread), "regenerate")
	if got := env.projection(ctx, thread).Thread.Title; got != "Billing Table Migration" {
		t.Fatalf("title after regenerating = %q", got)
	}

	env.mockAdapter.SetTextGenerator(func(context.Context, provider.TextRequest) (string, error) {
		return "", errors.New("usage limit reached")
	})
	if err := regenerate(thread); err == nil || !strings.Contains(err.Error(), "usage limit reached") {
		t.Fatalf("a failed regeneration was not reported: %v", err)
	}

	plain := mock.New(mock.WithInstanceID("plain"))
	check.NoError(t, env.engine.Runtime.registry.Register(struct{ provider.ProviderAdapter }{plain}), "register")
	other, err := env.engine.Threads.CreateThread(ctx, CreateThreadInput{
		ProjectID:      env.project.ID,
		Title:          "No titles here",
		ModelSelection: domain.ModelSelection{InstanceID: "plain", Model: "mock-v1"},
	})
	check.NoError(t, err, "CreateThread")
	if err := regenerate(other.Thread.ID); !errors.Is(err, ErrCapabilityUnsupported) {
		t.Fatalf("a provider that cannot generate text was asked for a title: %v", err)
	}
}

type stubTitleTextGen struct {
	canGenerate bool
	calls       atomic.Int32
	lastModel   string
	reply       string
}

func (s *stubTitleTextGen) CanGenerate(domain.ProviderInstanceID) bool {
	return s.canGenerate
}

func (s *stubTitleTextGen) GenerateThreadTitle(_ context.Context, _ domain.ProviderInstanceID, fallbackModel, _ string) (string, error) {
	s.calls.Add(1)
	s.lastModel = fallbackModel
	return s.reply, nil
}

func TestInjectedTextGenHandlesProvidersWithoutNativeTextGenerator(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	env := newOrchestratorTestEnv(t, false)
	stub := &stubTitleTextGen{canGenerate: true, reply: "HTTP Generated Title"}
	env.engine.Threads.textGen = stub

	plain := mock.New(mock.WithInstanceID("plain-acp"))
	check.NoError(t, env.engine.Runtime.registry.Register(struct{ provider.ProviderAdapter }{plain}), "register")
	thread, err := env.engine.Threads.CreateThread(ctx, CreateThreadInput{
		ProjectID:      env.project.ID,
		Title:          "Untitled",
		ModelSelection: domain.ModelSelection{InstanceID: "plain-acp", Model: "flagship-model"},
	})
	check.NoError(t, err, "CreateThread")

	cmd := domain.ThreadTitleRegenerateCommand{BaseCommand: domain.NewBaseCommand(thread.Thread.ID, domain.CmdThreadTitleRegenerate)}
	_, err = env.engine.Dispatch(ctx, cmd)
	check.NoError(t, err, "Dispatch regenerate")
	check.NoError(t, env.engine.WaitForCommandEffects(ctx, cmd.CommandID), "WaitForCommandEffects")

	if got := env.projection(ctx, thread.Thread.ID).Thread.Title; got != "HTTP Generated Title" {
		t.Fatalf("title = %q, want HTTP Generated Title", got)
	}
	if stub.calls.Load() != 1 {
		t.Fatalf("expected 1 injected textgen call, got %d", stub.calls.Load())
	}
}
