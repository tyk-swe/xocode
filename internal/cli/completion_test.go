package cli_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/app/choices"
	"github.com/tyk-swe/xocode/internal/cli"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/testkit/check"
)

func runComplete(t *testing.T, homeDir string, args ...string) ([]string, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	root := cli.NewRootCommand(cli.WithStreams(&stdout, &stderr))
	fullArgs := append([]string{"__complete", "--home", homeDir}, args...)
	root.SetArgs(fullArgs)
	if err := root.ExecuteContext(ctx); err != nil {
		t.Fatalf("xocode %v: %v\nstdout:\n%s\nstderr:\n%s", fullArgs, err, stdout.String(), stderr.String())
	}

	rawLines := strings.Split(strings.TrimRight(stdout.String(), "\n"), "\n")
	var items []string
	var directive string
	for _, line := range rawLines {
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, ":") {
			directive = line
			continue
		}
		items = append(items, line)
	}
	return items, directive, stderr.String()
}

func completionValues(items []string) []string {
	vals := make([]string, 0, len(items))
	for _, item := range items {
		val, _, _ := strings.Cut(item, "\t")
		vals = append(vals, val)
	}
	return vals
}

type completionAdapter struct {
	*mock.Adapter
	probes atomic.Int32
}

func (a *completionAdapter) Probe(ctx context.Context) provider.ProbeResult {
	a.probes.Add(1)
	return a.Adapter.Probe(ctx)
}

func TestCompletionWithRunningServer(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	repo := newCLIRepo(t, "comp-repo")
	adapter := &completionAdapter{Adapter: mock.New(
		mock.WithInstanceID("mock"),
		mock.WithDisplayName("Mock Agent"),
		mock.WithDefaultScript(mock.TurnScript{TextDeltas: []string{"ok"}}),
	)}
	srv := serveTest(t, home, app.WithExtraAdapters(adapter))
	ctx := t.Context()

	_, err := srv.App.UpdateConfig(func(cfg *config.Config) error {
		enabled := true
		cfg.Providers["custom-acp"] = config.ProviderInstanceConfig{
			Driver:       domain.DriverACP,
			DisplayName:  "Custom ACP",
			Enabled:      &enabled,
			Command:      "/bin/true",
			DefaultModel: "acp-model-1",
			Models:       []string{"acp-model-1", "acp-model-2"},
			HiddenModels: []string{"acp-model-2"},
		}
		cfg.Defaults.Provider = "custom-acp"
		cfg.Defaults.Model = "acp-model-1"
		if cfg.Peers == nil {
			cfg.Peers = make(map[string]config.PeerEnvironment)
		}
		cfg.Peers["staging"] = config.PeerEnvironment{
			Name: "staging",
			URL:  "https://staging.example.test",
		}
		cfg.Peers["prod-ssh"] = config.PeerEnvironment{
			Name:      "prod-ssh",
			SSHTarget: "ops@prod.example.test",
		}
		return nil
	})
	check.NoError(t, err, "update config")

	proj, _, err := srv.App.EnsureProject(ctx, repo)
	check.NoError(t, err, "ensure project")

	created, err := srv.App.CreateThread(ctx, app.CreateThreadInput{
		ProjectID: proj.ID,
		Title:     "Dynamic completion thread",
		ModelSelection: domain.ModelSelection{
			InstanceID: "mock",
			Model:      "mock-model-1",
		},
		Source: domain.CreationSourceCLI,
	})
	check.NoError(t, err, "create thread")
	threadID := string(created.Thread.ID)

	t.Run("thread send completes thread IDs", func(t *testing.T) {
		items, directive, _ := runComplete(t, home, "thread", "send", "")
		if directive != ":4" {
			t.Fatalf("directive = %q, want :4 (NoFileComp)", directive)
		}
		if !slices.Contains(completionValues(items), threadID) {
			t.Fatalf("expected thread ID %q in %v", threadID, items)
		}
	})

	t.Run("checkpoint diff completes thread IDs", func(t *testing.T) {
		items, directive, _ := runComplete(t, home, "checkpoint", "diff", "")
		if directive != ":4" {
			t.Fatalf("directive = %q, want :4", directive)
		}
		if !slices.Contains(completionValues(items), threadID) {
			t.Fatalf("expected thread ID %q in %v", threadID, items)
		}
	})

	t.Run("root --resume completes thread IDs", func(t *testing.T) {
		for _, resumeArgs := range [][]string{{"--resume", ""}, {"--resume="}} {
			items, directive, _ := runComplete(t, home, resumeArgs...)
			if directive != ":4" {
				t.Fatalf("%v directive = %q, want :4", resumeArgs, directive)
			}
			if !slices.Contains(completionValues(items), threadID) {
				t.Fatalf("%v expected thread ID %q in %v", resumeArgs, threadID, items)
			}
		}
	})

	t.Run("root --env completes linked peer environments", func(t *testing.T) {
		peer, linkErr := srv.App.AddPeerLink(ctx, domain.PeerLinkAddInput{Name: "devbox", Transport: domain.PeerLinkTransportSSH, SSHTarget: "dev.example.test", SkipVerify: true})
		check.NoError(t, linkErr, "link peer")
		items, directive, _ := runComplete(t, home, "--env", "")
		if directive != ":4" {
			t.Fatalf("directive = %q, want :4", directive)
		}
		vals := completionValues(items)
		if !slices.Contains(vals, "staging") || !slices.Contains(vals, "prod-ssh") || !slices.Contains(vals, peer.Name) {
			t.Fatalf("missing configured or linked environment in %v", items)
		}
	})

	t.Run("thread start flags complete provider, model, effort, permissions, interaction, project", func(t *testing.T) {
		cached, probeErr := srv.App.ProbeProvider(ctx, adapter.InstanceID())
		check.NoError(t, probeErr, "populate model cache")
		before := adapter.probes.Load()
		items, directive, _ := runComplete(t, home, "thread", "start", "--provider", "")
		vals := completionValues(items)
		if directive != ":4" || !slices.Contains(vals, "mock") || !slices.Contains(vals, "custom-acp") {
			t.Fatalf("--provider items=%v directive=%q", items, directive)
		}

		models, _, _ := runComplete(t, home, "thread", "start", "--provider", string(adapter.InstanceID()), "--model", "")
		if !slices.Contains(completionValues(models), cached.DefaultModel) {
			t.Fatalf("missing cached default %q in %v", cached.DefaultModel, models)
		}
		items, directive, _ = runComplete(t, home, "thread", "start", "--provider", "custom-acp", "--model", "")
		if adapter.probes.Load() != before {
			t.Error("completion probed a provider")
		}
		if directive != ":4" || !slices.Contains(completionValues(items), "acp-model-1") || slices.Contains(completionValues(items), "acp-model-2") {
			t.Fatalf("--model items=%v directive=%q", items, directive)
		}

		items, directive, _ = runComplete(t, home, "thread", "start", "--effort", "")
		if directive != ":4" || !slices.Contains(completionValues(items), "high") {
			t.Fatalf("--effort items=%v directive=%q", items, directive)
		}

		items, directive, _ = runComplete(t, home, "thread", "start", "--permissions", "")
		if directive != ":4" || !slices.Contains(completionValues(items), string(domain.RuntimeModeApprovalRequired)) {
			t.Fatalf("--permissions items=%v directive=%q", items, directive)
		}

		items, directive, _ = runComplete(t, home, "thread", "start", "--interaction", "")
		if directive != ":4" || !slices.Contains(completionValues(items), string(domain.InteractionModePlan)) {
			t.Fatalf("--interaction items=%v directive=%q", items, directive)
		}

		items, directive, _ = runComplete(t, home, "thread", "start", "--project", "")
		if directive != ":4" || !slices.Contains(completionValues(items), string(proj.ID)) {
			t.Fatalf("--project items=%v directive=%q", items, directive)
		}
	})

	t.Run("provider models completes configured provider IDs", func(t *testing.T) {
		items, directive, _ := runComplete(t, home, "provider", "models", "")
		vals := completionValues(items)
		if directive != ":4" || !slices.Contains(vals, "mock") || !slices.Contains(vals, "custom-acp") {
			t.Fatalf("provider models items=%v directive=%q", items, directive)
		}
	})

	t.Run("config set completes keys, expanded provider keys, and context-aware values", func(t *testing.T) {
		items, directive, _ := runComplete(t, home, "config", "set", "")
		if directive != ":4" {
			t.Fatalf("config set key directive = %q, want :4", directive)
		}
		vals := completionValues(items)
		for _, want := range []string{"defaults.provider", "defaults.effort", "providers.custom-acp.default_model", "providers.custom-acp.enabled"} {
			if !slices.Contains(vals, want) {
				t.Fatalf("expected config key %q in %v", want, vals)
			}
		}

		items, directive, _ = runComplete(t, home, "config", "set", "defaults.provider", "")
		if directive != ":4" || !slices.Contains(completionValues(items), "custom-acp") {
			t.Fatalf("config set defaults.provider items=%v directive=%q", items, directive)
		}

		items, directive, _ = runComplete(t, home, "config", "set", "defaults.effort", "")
		if directive != ":4" || !slices.Contains(completionValues(items), "medium") {
			t.Fatalf("config set defaults.effort items=%v directive=%q", items, directive)
		}

		items, directive, _ = runComplete(t, home, "config", "set", "providers.custom-acp.enabled", "")
		vals = completionValues(items)
		if directive != ":4" || !slices.Contains(vals, "true") || !slices.Contains(vals, "false") {
			t.Fatalf("config set providers.custom-acp.enabled items=%v directive=%q", items, directive)
		}
	})

	t.Run("unarchive suggests archived threads", func(t *testing.T) {
		_, archiveErr := srv.App.Submit(ctx, choices.SetArchived(created.Thread.ID, true))
		check.NoError(t, archiveErr, "archive thread")
		items, _, _ := runComplete(t, home, "thread", "unarchive", "")
		if !slices.Contains(completionValues(items), threadID) {
			t.Fatalf("missing archived thread %q in %v", threadID, items)
		}
	})
}

func TestCompletionWithStoppedDaemonDoesNotAutoStart(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	cfg := config.DefaultConfig(home)
	enabled := true
	cfg.Providers["custom-acp"] = config.ProviderInstanceConfig{
		Driver:       domain.DriverACP,
		DisplayName:  "Custom ACP",
		Enabled:      &enabled,
		Command:      "/bin/true",
		DefaultModel: "acp-model-a",
		Models:       []string{"acp-model-a", "acp-model-b"},
	}
	cfg.Peers = map[string]config.PeerEnvironment{
		"remote-box": {Name: "remote-box", URL: "https://remote.example.test"},
	}
	check.NoError(t, config.Save(cfg), "save offline config")

	items, directive, _ := runComplete(t, home, "thread", "send", "")
	if len(items) != 0 || directive != ":4" {
		t.Fatalf("stopped thread send: items=%v directive=%q, want empty and :4", items, directive)
	}

	items, directive, _ = runComplete(t, home, "checkpoint", "diff", "")
	if len(items) != 0 || directive != ":4" {
		t.Fatalf("stopped checkpoint diff: items=%v directive=%q, want empty and :4", items, directive)
	}

	items, directive, _ = runComplete(t, home, "--resume", "")
	if len(items) != 0 || directive != ":4" {
		t.Fatalf("stopped --resume: items=%v directive=%q, want empty and :4", items, directive)
	}

	items, directive, _ = runComplete(t, home, "--env", "")
	if directive != ":4" || !slices.Contains(completionValues(items), "remote-box") {
		t.Fatalf("offline --env: items=%v directive=%q", items, directive)
	}

	items, directive, _ = runComplete(t, home, "provider", "models", "")
	if directive != ":4" || !slices.Contains(completionValues(items), "custom-acp") {
		t.Fatalf("offline provider models: items=%v directive=%q", items, directive)
	}

	items, directive, _ = runComplete(t, home, "thread", "start", "--provider", "custom-acp", "--model", "")
	if directive != ":4" || !slices.Contains(completionValues(items), "acp-model-b") {
		t.Fatalf("offline --model: items=%v directive=%q", items, directive)
	}

	items, directive, _ = runComplete(t, home, "config", "set", "")
	vals := completionValues(items)
	if directive != ":4" || !slices.Contains(vals, "defaults.provider") || !slices.Contains(vals, "providers.custom-acp.default_model") {
		t.Fatalf("offline config set keys: items=%v directive=%q", items, directive)
	}

	keys, _, _ := runComplete(t, home, "config", "get", "")
	if !slices.Contains(completionValues(keys), "defaults.provider") {
		t.Fatalf("missing defaults.provider in %v", keys)
	}
	for _, key := range completionValues(keys) {
		if _, _, err := runCLI(t, home, nil, "config", "get", key); err != nil {
			t.Fatalf("suggested unreadable key %q: %v", key, err)
		}
	}
	if _, err := client.Dial(t.Context(), home); err == nil {
		t.Fatalf("expected daemon to remain stopped after tab completion")
	}
}

func TestCompletionWithInvalidConfigFallsBackToStaticChoices(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	check.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("not = [valid toml"), 0o600), "write broken config")

	items, directive, _ := runComplete(t, home, "config", "set", "")
	if directive != ":4" || !slices.Contains(completionValues(items), "defaults.effort") {
		t.Fatalf("invalid config key completion: items=%v directive=%q", items, directive)
	}

	items, directive, _ = runComplete(t, home, "thread", "start", "--effort", "")
	if directive != ":4" || !slices.Contains(completionValues(items), "high") {
		t.Fatalf("invalid config --effort completion: items=%v directive=%q", items, directive)
	}
}
