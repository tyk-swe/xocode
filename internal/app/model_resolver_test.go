package app_test

import (
	"context"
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
	"github.com/tyk-swe/xocode/internal/testkit/check"
	"github.com/tyk-swe/xocode/internal/workflow"
)

type probeOverrideAdapter struct {
	*mock.Adapter
	override func(provider.ProbeResult) provider.ProbeResult
}

func (a *probeOverrideAdapter) Probe(ctx context.Context) provider.ProbeResult {
	res := a.Adapter.Probe(ctx)
	if a.override != nil {
		return a.override(res)
	}
	return res
}

func TestCreateThreadFailsOverOnExhaustedQuotaAndRecordsNotice(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "quota-failover")
	initTestGitRepo(t, repoDir)

	primary := mock.New(mock.WithInstanceID("claude"))
	fallback := mock.New(mock.WithInstanceID("codex"))
	cfg := config.DefaultConfig(homeDir)
	cfg.Defaults.Provider = "claude"
	cfg.Defaults.Model = "mock-model-1"
	cfg.Defaults.FallbackProvider = "codex"
	cfg.Defaults.FallbackModel = "mock-model-2"
	cfg.Providers = map[domain.ProviderInstanceID]config.ProviderInstanceConfig{
		"claude": {Driver: domain.DriverClaude, DefaultModel: "mock-model-1"},
		"codex":  {Driver: domain.DriverCodex, DefaultModel: "mock-model-1"},
	}
	check.NoError(t, config.Save(cfg), "Save config")

	a := openTestApp(t, ctx, app.WithHomeDir(homeDir), app.WithExtraAdapters(primary, fallback))
	project := ensureProject(t, ctx, a, repoDir)

	future := time.Now().UTC().Add(time.Hour)
	check.NoError(t, a.Store().Usage().UpsertProviderQuota(ctx, domain.RateLimitSnapshot{
		ProviderInstanceID: "claude",
		Driver:             domain.DriverClaude,
		LimitID:            "five_hour",
		Windows:            []domain.QuotaWindow{{Name: "five_hour", UsedPercent: 100, ResetsAt: &future}},
		UpdatedAt:          time.Now().UTC(),
	}), "seed exhausted primary quota")

	created, err := a.CreateThread(ctx, app.CreateThreadInput{
		ProjectID:      project.ID,
		Title:          "Quota failover thread",
		InitialMessage: "hello",
	})
	check.NoError(t, err, "CreateThread")
	if created.Thread.ModelSelection.InstanceID != "codex" || created.Thread.ModelSelection.Model != "mock-model-2" {
		t.Fatalf("expected fallback selection codex/mock-model-2, got %+v", created.Thread.ModelSelection)
	}
	hasNotice := slices.ContainsFunc(created.TurnItems, func(item domain.TurnItem) bool {
		return item.Type == domain.TurnItemSystemNotice &&
			item.NoticeLevel == "warning" &&
			strings.Contains(item.Text, "usage limit reached") &&
			strings.Contains(item.Text, "codex/mock-model-2")
	})
	if !hasNotice {
		t.Fatalf("expected warning fallback notice on thread, got items: %+v", created.TurnItems)
	}

	explicitThread, err := a.CreateThread(ctx, app.CreateThreadInput{
		ProjectID:      project.ID,
		Title:          "Explicit override thread",
		ModelSelection: domain.ModelSelection{InstanceID: "claude", Model: "mock-model-1"},
		InitialMessage: "explicit",
	})
	check.NoError(t, err, "CreateThread explicit")
	if explicitThread.Thread.ModelSelection.InstanceID != "claude" || explicitThread.Thread.ModelSelection.Model != "mock-model-1" {
		t.Fatalf("expected explicit override preserved, got %+v", explicitThread.Thread.ModelSelection)
	}
}

func TestQuotaFailoverVerificationGuardsSkipUnhealthyFallback(t *testing.T) {
	t.Parallel()
	future := time.Now().UTC().Add(time.Hour)
	past := time.Now().UTC().Add(-time.Minute)

	cases := []struct {
		name             string
		fallbackEnabled  bool
		fallbackProbeMod func(provider.ProbeResult) provider.ProbeResult
		primaryQuota     domain.RateLimitSnapshot
		fallbackQuota    *domain.RateLimitSnapshot
	}{
		{
			name:            "primary window already reset",
			fallbackEnabled: true,
			primaryQuota: domain.RateLimitSnapshot{
				ProviderInstanceID: "claude",
				Driver:             domain.DriverClaude,
				LimitID:            "five_hour",
				Windows:            []domain.QuotaWindow{{Name: "five_hour", UsedPercent: 100, ResetsAt: &past}},
				UpdatedAt:          time.Now().UTC(),
			},
		},
		{
			name:            "fallback provider disabled",
			fallbackEnabled: false,
			primaryQuota: domain.RateLimitSnapshot{
				ProviderInstanceID: "claude",
				Driver:             domain.DriverClaude,
				LimitID:            "five_hour",
				Windows:            []domain.QuotaWindow{{Name: "five_hour", UsedPercent: 100, ResetsAt: &future}},
				UpdatedAt:          time.Now().UTC(),
			},
		},
		{
			name:            "fallback provider unauthenticated",
			fallbackEnabled: true,
			fallbackProbeMod: func(res provider.ProbeResult) provider.ProbeResult {
				res.AuthRequired = true
				return res
			},
			primaryQuota: domain.RateLimitSnapshot{
				ProviderInstanceID: "claude",
				Driver:             domain.DriverClaude,
				LimitID:            "five_hour",
				Windows:            []domain.QuotaWindow{{Name: "five_hour", UsedPercent: 100, ResetsAt: &future}},
				UpdatedAt:          time.Now().UTC(),
			},
		},
		{
			name:            "fallback provider unavailable",
			fallbackEnabled: true,
			fallbackProbeMod: func(res provider.ProbeResult) provider.ProbeResult {
				res.Available = false
				return res
			},
			primaryQuota: domain.RateLimitSnapshot{
				ProviderInstanceID: "claude",
				Driver:             domain.DriverClaude,
				LimitID:            "five_hour",
				Windows:            []domain.QuotaWindow{{Name: "five_hour", UsedPercent: 100, ResetsAt: &future}},
				UpdatedAt:          time.Now().UTC(),
			},
		},
		{
			name:            "fallback provider itself exhausted",
			fallbackEnabled: true,
			primaryQuota: domain.RateLimitSnapshot{
				ProviderInstanceID: "claude",
				Driver:             domain.DriverClaude,
				LimitID:            "five_hour",
				Windows:            []domain.QuotaWindow{{Name: "five_hour", UsedPercent: 100, ResetsAt: &future}},
				UpdatedAt:          time.Now().UTC(),
			},
			fallbackQuota: &domain.RateLimitSnapshot{
				ProviderInstanceID: "codex",
				Driver:             domain.DriverCodex,
				LimitID:            "five_hour",
				Windows:            []domain.QuotaWindow{{Name: "five_hour", UsedPercent: 100, ResetsAt: &future}},
				UpdatedAt:          time.Now().UTC(),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			homeDir := t.TempDir()
			repoDir := filepath.Join(t.TempDir(), "repo")
			initTestGitRepo(t, repoDir)

			primary := mock.New(mock.WithInstanceID("claude"))
			fallbackBase := mock.New(mock.WithInstanceID("codex"))
			var fallbackAdapter provider.ProviderAdapter = fallbackBase
			if tc.fallbackProbeMod != nil {
				fallbackAdapter = &probeOverrideAdapter{Adapter: fallbackBase, override: tc.fallbackProbeMod}
			}

			enabled := tc.fallbackEnabled
			cfg := config.DefaultConfig(homeDir)
			cfg.Defaults.Provider = "claude"
			cfg.Defaults.Model = "mock-model-1"
			cfg.Defaults.FallbackProvider = "codex"
			cfg.Defaults.FallbackModel = "mock-model-2"
			cfg.Providers = map[domain.ProviderInstanceID]config.ProviderInstanceConfig{
				"claude": {Driver: domain.DriverClaude, DefaultModel: "mock-model-1"},
				"codex":  {Driver: domain.DriverCodex, Enabled: &enabled, DefaultModel: "mock-model-1"},
			}
			check.NoError(t, config.Save(cfg), "Save config")

			a := openTestApp(t, ctx, app.WithHomeDir(homeDir), app.WithExtraAdapters(primary, fallbackAdapter))
			project := ensureProject(t, ctx, a, repoDir)
			check.NoError(t, a.Store().Usage().UpsertProviderQuota(ctx, tc.primaryQuota), "seed primary quota")
			if tc.fallbackQuota != nil {
				check.NoError(t, a.Store().Usage().UpsertProviderQuota(ctx, *tc.fallbackQuota), "seed fallback quota")
			}

			created, err := a.CreateThread(ctx, app.CreateThreadInput{
				ProjectID: project.ID,
				Title:     tc.name,
			})
			check.NoError(t, err, "CreateThread")
			if created.Thread.ModelSelection.InstanceID != "claude" || created.Thread.ModelSelection.Model != "mock-model-1" {
				t.Fatalf("expected primary selection preserved, got %+v", created.Thread.ModelSelection)
			}
		})
	}
}

func TestHiddenModelsFilteredOrderedAndReplacedInCatalogsAndNewThreads(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "hidden-models")
	initTestGitRepo(t, repoDir)

	primary := mock.New(mock.WithInstanceID("claude"))
	cfg := config.DefaultConfig(homeDir)
	cfg.Defaults.Provider = "claude"
	cfg.Defaults.Model = "mock-model-1"
	cfg.Providers = map[domain.ProviderInstanceID]config.ProviderInstanceConfig{
		"claude": {
			Driver:       domain.DriverClaude,
			DefaultModel: "mock-model-1",
			Models:       []string{"mock-model-3"},
			HiddenModels: []string{"mock-model-1"},
			ModelOrder:   []string{"mock-model-3", "mock-model-2"},
		},
	}
	check.NoError(t, config.Save(cfg), "Save config")

	a := openTestApp(t, ctx, app.WithHomeDir(homeDir), app.WithExtraAdapters(primary))
	project := ensureProject(t, ctx, a, repoDir)

	discovered, _, err := a.DiscoverProviderModelsFor(ctx, "claude")
	check.NoError(t, err, "DiscoverProviderModelsFor")
	gotIDs := make([]string, len(discovered.Models))
	for i, m := range discovered.Models {
		gotIDs[i] = m.ID
	}
	if !slices.Equal(gotIDs, []string{"mock-model-3", "mock-model-2"}) {
		t.Fatalf("discovered models = %v, want [mock-model-3 mock-model-2]", gotIDs)
	}
	if discovered.DefaultModel != "mock-model-3" {
		t.Fatalf("discovered DefaultModel = %q, want mock-model-3", discovered.DefaultModel)
	}

	created, err := a.CreateThread(ctx, app.CreateThreadInput{
		ProjectID: project.ID,
		Title:     "Hidden default replacement",
	})
	check.NoError(t, err, "CreateThread")
	if created.Thread.ModelSelection.Model != "mock-model-3" {
		t.Fatalf("new thread model = %q, want mock-model-3 (replaced hidden default)", created.Thread.ModelSelection.Model)
	}
}

func TestWorkflowAgentLaunchFailsOverOnExhaustedQuota(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "workflow-failover")
	initTestGitRepo(t, repoDir)

	primary := mock.New(mock.WithInstanceID("claude"))
	fallback := mock.New(mock.WithInstanceID("codex"))
	fallback.EnqueueScript(mock.TurnScript{TextDeltas: []string{"fallback workflow done"}})

	cfg := config.DefaultConfig(homeDir)
	cfg.Defaults.Provider = "claude"
	cfg.Defaults.Model = "mock-model-1"
	cfg.Defaults.FallbackProvider = "codex"
	cfg.Defaults.FallbackModel = "mock-model-2"
	cfg.Providers = map[domain.ProviderInstanceID]config.ProviderInstanceConfig{
		"claude": {Driver: domain.DriverClaude, DefaultModel: "mock-model-1"},
		"codex":  {Driver: domain.DriverCodex, DefaultModel: "mock-model-1"},
	}
	check.NoError(t, config.Save(cfg), "Save config")

	a := openTestApp(t, ctx, app.WithHomeDir(homeDir), app.WithExtraAdapters(primary, fallback))
	project := ensureProject(t, ctx, a, repoDir)

	future := time.Now().UTC().Add(time.Hour)
	check.NoError(t, a.Store().Usage().UpsertProviderQuota(ctx, domain.RateLimitSnapshot{
		ProviderInstanceID: "claude",
		Driver:             domain.DriverClaude,
		LimitID:            "five_hour",
		Windows:            []domain.QuotaWindow{{Name: "five_hour", UsedPercent: 100, ResetsAt: &future}},
		UpdatedAt:          time.Now().UTC(),
	}), "seed primary quota")

	def := workflow.Definition{
		Name: "failover-flow",
		Steps: []workflow.StepSpec{
			{ID: "step-1", Type: workflow.StepTypeAgent, Prompt: "Run step"},
		},
	}
	run, err := a.Workflows().Start(ctx, def, project.ID, repoDir, nil, "")
	check.NoError(t, err, "start workflow")
	if run.Status != domain.WorkflowRunCompleted {
		t.Fatalf("workflow status = %s, want completed", run.Status)
	}
	if len(primary.StartCalls()) != 0 {
		t.Fatalf("expected primary adapter not called, got %d calls", len(primary.StartCalls()))
	}
	if len(fallback.StartCalls()) != 1 {
		t.Fatalf("expected 1 fallback adapter call, got %d", len(fallback.StartCalls()))
	}
	detail, ok, err := a.Workflows().GetRun(ctx, run.ID)
	check.NoError(t, err, "GetRun")
	if !ok || len(detail.Steps) != 1 || detail.Steps[0].ThreadID == nil {
		t.Fatalf("unexpected workflow detail: %+v", detail)
	}
	proj, found, err := a.GetThread(ctx, *detail.Steps[0].ThreadID)
	check.NoError(t, err, "GetThread")
	if !found {
		t.Fatalf("workflow step thread %s not found", *detail.Steps[0].ThreadID)
	}
	if proj.Thread.ModelSelection.InstanceID != "codex" || proj.Thread.ModelSelection.Model != "mock-model-2" {
		t.Fatalf("workflow step model = %+v, want codex/mock-model-2", proj.Thread.ModelSelection)
	}
	hasNotice := slices.ContainsFunc(proj.TurnItems, func(item domain.TurnItem) bool {
		return item.Type == domain.TurnItemSystemNotice && item.NoticeLevel == "warning" && strings.Contains(item.Text, "usage limit reached")
	})
	if !hasNotice {
		t.Fatalf("expected fallback warning notice on workflow thread, got %+v", proj.TurnItems)
	}
}
