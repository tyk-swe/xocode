package app_test

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/app/choices"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/scheduler"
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

func TestProviderFallbackNoticeCoversSameProviderSubstitutions(t *testing.T) {
	t.Parallel()

	sameModel := (&choices.ProviderFallback{
		Requested:      "claude",
		RequestedModel: "mock-model-1",
		Selected:       "claude",
		SelectedModel:  "mock-model-1",
		Reason:         "hidden by provider configuration",
	}).Notice()
	if sameModel != "" {
		t.Fatalf("expected empty notice for identical provider and model, got %q", sameModel)
	}

	replaced := (&choices.ProviderFallback{
		Requested:      "claude",
		RequestedModel: "mock-model-1",
		Selected:       "claude",
		SelectedModel:  "mock-model-2",
		Reason:         "hidden by provider configuration",
	}).Notice()
	if !strings.Contains(replaced, "claude/mock-model-1") || !strings.Contains(replaced, "hidden by provider configuration") || !strings.Contains(replaced, "claude/mock-model-2") {
		t.Fatalf("unexpected same-provider model notice: %q", replaced)
	}

	acpSessionDefault := (&choices.ProviderFallback{
		Requested:      "acp-agent",
		RequestedModel: "hidden-model",
		Selected:       "acp-agent",
		SelectedModel:  "",
		Reason:         "hidden by provider configuration",
	}).Notice()
	if !strings.Contains(acpSessionDefault, "acp-agent/hidden-model") || !strings.Contains(acpSessionDefault, "acp-agent") {
		t.Fatalf("expected notice when ACP falls back to session default, got %q", acpSessionDefault)
	}
}

func TestHiddenModelExplicitPreservedImplicitNotifiedAndAllHiddenErrors(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "hidden-notices")
	initTestGitRepo(t, repoDir)

	claude := mock.New(mock.WithInstanceID("claude"))
	codex := mock.New(mock.WithInstanceID("codex"))
	cfg := config.DefaultConfig(homeDir)
	cfg.Defaults.Provider = "claude"
	cfg.Defaults.Model = "mock-model-1"
	cfg.Providers = map[domain.ProviderInstanceID]config.ProviderInstanceConfig{
		"claude": {
			Driver:       domain.DriverClaude,
			DefaultModel: "mock-model-1",
			HiddenModels: []string{"mock-model-1"},
		},
		"codex": {
			Driver:       domain.DriverCodex,
			DefaultModel: "mock-model-1",
			HiddenModels: []string{"mock-model-1"},
		},
	}
	check.NoError(t, config.Save(cfg), "Save config")

	a := openTestApp(t, ctx, app.WithHomeDir(homeDir), app.WithExtraAdapters(claude, codex))
	project := ensureProject(t, ctx, a, repoDir)

	warningNotices := func(items []domain.TurnItem) []string {
		var out []string
		for _, item := range items {
			if item.Type == domain.TurnItemSystemNotice && item.NoticeLevel == "warning" {
				out = append(out, item.Text)
			}
		}
		return out
	}

	implicitThread, err := a.CreateThread(ctx, app.CreateThreadInput{
		ProjectID: project.ID,
		Title:     "Implicit hidden default",
	})
	check.NoError(t, err, "CreateThread implicit")
	if implicitThread.Thread.ModelSelection.Model != "mock-model-2" {
		t.Fatalf("implicit thread model = %q, want mock-model-2", implicitThread.Thread.ModelSelection.Model)
	}
	if notices := warningNotices(implicitThread.TurnItems); len(notices) != 1 || !strings.Contains(notices[0], "hidden by provider configuration") {
		t.Fatalf("expected 1 hidden-model warning on implicit CreateThread, got %v", notices)
	}

	explicitThread, err := a.CreateThread(ctx, app.CreateThreadInput{
		ProjectID:      project.ID,
		Title:          "Explicit hidden model",
		ModelSelection: domain.ModelSelection{InstanceID: "claude", Model: "mock-model-1"},
	})
	check.NoError(t, err, "CreateThread explicit")
	if explicitThread.Thread.ModelSelection.Model != "mock-model-1" {
		t.Fatalf("explicit thread model = %q, want mock-model-1 preserved", explicitThread.Thread.ModelSelection.Model)
	}
	if notices := warningNotices(explicitThread.TurnItems); len(notices) != 0 {
		t.Fatalf("expected no warning for explicit hidden model, got %v", notices)
	}

	_, explicitSwitched, err := a.SwitchProvider(ctx, explicitThread.Thread.ID, domain.ModelSelection{
		InstanceID: "codex",
		Model:      "mock-model-1",
	})
	check.NoError(t, err, "SwitchProvider explicit hidden")
	if explicitSwitched.InstanceID != "codex" || explicitSwitched.Model != "mock-model-1" {
		t.Fatalf("explicit SwitchProvider = %+v, want codex/mock-model-1", explicitSwitched)
	}

	_, implicitSwitched, err := a.SwitchProvider(ctx, explicitThread.Thread.ID, domain.ModelSelection{
		InstanceID: "claude",
	})
	check.NoError(t, err, "SwitchProvider implicit hidden")
	if implicitSwitched.InstanceID != "claude" || implicitSwitched.Model != "mock-model-2" {
		t.Fatalf("implicit SwitchProvider = %+v, want claude/mock-model-2", implicitSwitched)
	}
	switchedProj, found, err := a.GetThread(ctx, explicitThread.Thread.ID)
	check.NoError(t, err, "GetThread after SwitchProvider")
	if !found {
		t.Fatal("expected thread after SwitchProvider")
	}
	if notices := warningNotices(switchedProj.TurnItems); len(notices) != 1 || !strings.Contains(notices[0], "hidden by provider configuration") {
		t.Fatalf("expected 1 hidden-model warning after SwitchProvider, got %v", notices)
	}

	explicitFork, err := a.ForkThread(ctx, app.ForkInput{
		SourceThreadID: explicitThread.Thread.ID,
		Title:          "Explicit hidden fork",
		ModelSelection: &domain.ModelSelection{InstanceID: "codex", Model: "mock-model-1"},
	})
	check.NoError(t, err, "ForkThread explicit hidden")
	if explicitFork.Projection.Thread.ModelSelection.Model != "mock-model-1" {
		t.Fatalf("explicit ForkThread model = %q, want mock-model-1", explicitFork.Projection.Thread.ModelSelection.Model)
	}

	implicitFork, err := a.ForkThread(ctx, app.ForkInput{
		SourceThreadID: explicitThread.Thread.ID,
		Title:          "Implicit hidden fork",
		ModelSelection: &domain.ModelSelection{InstanceID: "codex"},
	})
	check.NoError(t, err, "ForkThread implicit hidden")
	if implicitFork.Projection.Thread.ModelSelection.Model != "mock-model-2" {
		t.Fatalf("implicit ForkThread model = %q, want mock-model-2", implicitFork.Projection.Thread.ModelSelection.Model)
	}
	if notices := warningNotices(implicitFork.Projection.TurnItems); !slices.ContainsFunc(notices, func(s string) bool {
		return strings.Contains(s, "codex/mock-model-1") && strings.Contains(s, "codex/mock-model-2")
	}) {
		t.Fatalf("expected hidden-model warning on forked thread, got %v", notices)
	}

	imported, err := a.ImportThreadHandoff(ctx, app.ImportThreadHandoffInput{
		Project: string(project.ID),
		Bundle: app.ThreadHandoffBundle{
			Version:         1,
			Title:           "Imported handoff",
			ModelSelection:  domain.ModelSelection{InstanceID: "codex"},
			RuntimeMode:     domain.RuntimeModeApprovalRequired,
			InteractionMode: domain.InteractionModeDefault,
		},
	})
	check.NoError(t, err, "ImportThreadHandoff")
	if imported.Thread.ModelSelection.Model != "mock-model-2" {
		t.Fatalf("imported thread model = %q, want mock-model-2", imported.Thread.ModelSelection.Model)
	}
	if notices := warningNotices(imported.TurnItems); len(notices) != 1 || !strings.Contains(notices[0], "codex/mock-model-2") {
		t.Fatalf("expected hidden-model warning on imported thread, got %v", notices)
	}

	allHiddenHome := t.TempDir()
	allHiddenCfg := config.DefaultConfig(allHiddenHome)
	allHiddenCfg.Defaults.Provider = "claude"
	allHiddenCfg.Defaults.Model = "mock-model-1"
	allHiddenCfg.Providers = map[domain.ProviderInstanceID]config.ProviderInstanceConfig{
		"claude": {
			Driver:       domain.DriverClaude,
			DefaultModel: "mock-model-1",
			HiddenModels: []string{"mock-model-1", "mock-model-2"},
		},
	}
	check.NoError(t, config.Save(allHiddenCfg), "Save all-hidden config")
	allHiddenApp := openTestApp(t, ctx, app.WithHomeDir(allHiddenHome), app.WithExtraAdapters(mock.New(mock.WithInstanceID("claude"))))
	allHiddenProj := ensureProject(t, ctx, allHiddenApp, repoDir)
	if _, err := allHiddenApp.CreateThread(ctx, app.CreateThreadInput{ProjectID: allHiddenProj.ID, Title: "All hidden"}); err == nil || !strings.Contains(err.Error(), "hidden_models") {
		t.Fatalf("expected actionable all-models-hidden error, got %v", err)
	}
}

func TestSingleNoticeWhenProviderFallbackAndHiddenModelBothOccur(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "combined-fallback")
	initTestGitRepo(t, repoDir)

	unavailableClaude := &probeOverrideAdapter{
		Adapter: mock.New(mock.WithInstanceID("claude")),
		override: func(res provider.ProbeResult) provider.ProbeResult {
			res.Available = false
			res.Error = "binary missing"
			return res
		},
	}
	codex := mock.New(mock.WithInstanceID("codex"))
	cfg := config.DefaultConfig(homeDir)
	cfg.Providers = map[domain.ProviderInstanceID]config.ProviderInstanceConfig{
		"claude": {Driver: domain.DriverClaude, DefaultModel: "mock-model-1"},
		"codex": {
			Driver:       domain.DriverCodex,
			DefaultModel: "mock-model-1",
			HiddenModels: []string{"mock-model-1"},
		},
	}
	check.NoError(t, config.Save(cfg), "Save config")

	a := openTestApp(t, ctx, app.WithHomeDir(homeDir), app.WithExtraAdapters(unavailableClaude, codex))
	project := ensureProject(t, ctx, a, repoDir)

	created, err := a.CreateThread(ctx, app.CreateThreadInput{
		ProjectID: project.ID,
		Title:     "Combined fallback",
	})
	check.NoError(t, err, "CreateThread combined")
	if created.Thread.ModelSelection.InstanceID != "codex" || created.Thread.ModelSelection.Model != "mock-model-2" {
		t.Fatalf("combined selection = %+v, want codex/mock-model-2", created.Thread.ModelSelection)
	}
	var notices []string
	for _, item := range created.TurnItems {
		if item.Type == domain.TurnItemSystemNotice && item.NoticeLevel == "warning" {
			notices = append(notices, item.Text)
		}
	}
	if len(notices) != 1 || !strings.Contains(notices[0], "codex/mock-model-2") {
		t.Fatalf("expected exactly 1 combined warning notice naming codex/mock-model-2, got %v", notices)
	}
}

func TestNonThreadWorkflowsPropagateFallbackNotice(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	homeDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "non-thread-failover")
	initTestGitRepo(t, repoDir)

	primary := mock.New(mock.WithInstanceID("claude"))
	fallback := mock.New(mock.WithInstanceID("codex"), mock.WithDefaultScript(mock.TurnScript{
		TextDeltas: []string{"feat/failover-branch"},
	}))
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

	fakeForge := &fakeForgeClient{
		prs: map[int]forge.PullRequestReadResult{
			42: {
				PullRequestIdentity: forge.PullRequestIdentity{
					Host:       "github.com",
					Repository: "acme/repo",
					Number:     42,
					URL:        "https://github.com/acme/repo/pull/42",
				},
				Title:     "Add failover notices",
				State:     domain.PullRequestStateOpen,
				HeadSHA:   "abc123",
				DiffPatch: "diff --git a/a.txt b/a.txt\n--- a/a.txt\n+++ b/a.txt\n@@ -1 +1 @@\n-old\n+new\n",
			},
		},
	}

	a := openTestApp(t, ctx, app.WithHomeDir(homeDir), app.WithExtraAdapters(primary, fallback), app.WithForgeClient(fakeForge))
	project := ensureProject(t, ctx, a, repoDir)

	future := time.Now().UTC().Add(time.Hour)
	check.NoError(t, a.Store().Usage().UpsertProviderQuota(ctx, domain.RateLimitSnapshot{
		ProviderInstanceID: "claude",
		Driver:             domain.DriverClaude,
		LimitID:            "five_hour",
		Windows:            []domain.QuotaWindow{{Name: "five_hour", UsedPercent: 100, ResetsAt: &future}},
		UpdatedAt:          time.Now().UTC(),
	}), "seed exhausted primary quota")

	schedRes, err := a.Schedule(ctx, scheduler.Request{
		Action: "create",
		Target: domain.WorkspaceTarget{ProjectID: project.ID},
		Edit: scheduler.Edit{
			Title:    "Failover schedule",
			Prompt:   "check status",
			Schedule: &domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeInterval, EveryMs: int64(time.Hour / time.Millisecond)},
		},
	})
	check.NoError(t, err, "Schedule create")
	if schedRes.Task == nil || schedRes.Task.ModelSelection.InstanceID != "codex" || schedRes.Task.ModelSelection.Model != "mock-model-2" {
		t.Fatalf("unexpected scheduled task selection: %+v", schedRes.Task)
	}
	if !strings.Contains(schedRes.FallbackNotice, "usage limit reached") || !strings.Contains(schedRes.FallbackNotice, "codex/mock-model-2") {
		t.Fatalf("expected FallbackNotice on schedule create, got %q", schedRes.FallbackNotice)
	}

	copyRes, err := a.GenerateCopy(ctx, app.CopyRequest{
		Target:  domain.WorkspaceTarget{ProjectID: project.ID},
		Kind:    app.CopyKindBranch,
		Context: "add failover notices",
	})
	check.NoError(t, err, "GenerateCopy")
	if !strings.Contains(copyRes.FallbackNotice, "usage limit reached") || !strings.Contains(copyRes.FallbackNotice, "codex/mock-model-2") {
		t.Fatalf("expected FallbackNotice on GenerateCopy, got %q", copyRes.FallbackNotice)
	}

	prRes, err := a.PullRequest(ctx, forge.PRRequest{
		Action: "generate",
		Target: domain.WorkspaceTarget{ProjectID: project.ID},
		PR:     "https://github.com/acme/repo/pull/42",
	})
	check.NoError(t, err, "PullRequest generate")
	if !strings.Contains(prRes.FallbackNotice, "usage limit reached") || !strings.Contains(prRes.FallbackNotice, "codex/mock-model-2") {
		t.Fatalf("expected FallbackNotice on PullRequest generate, got %q", prRes.FallbackNotice)
	}
}
