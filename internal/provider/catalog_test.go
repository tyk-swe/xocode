package provider_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/provider"
)

func TestMergeModelCatalogDeduplicatesAndMarksCustom(t *testing.T) {
	t.Parallel()
	primary := []provider.ModelInfo{
		{
			ID:          "model-a",
			DisplayName: "Model A Live",
			IsDefault:   true,
			Options: []provider.ModelOptionDescriptor{
				{
					ID:    "effort",
					Label: "Reasoning Effort",
					Kind:  provider.ModelOptionSelect,
					Role:  "reasoning",
					Choices: []provider.ModelOptionChoice{
						{ID: "low", Label: "Low"},
						{ID: "high", Label: "High", IsDefault: true},
					},
				},
			},
		},
		{
			ID:          "model-a",
			DisplayName: "Duplicate Should Drop",
		},
	}
	fallback := []provider.ModelInfo{
		{
			ID:            "model-a",
			DisplayName:   "Model A Fallback",
			Description:   "Fallback desc",
			Aliases:       []string{"alias-a"},
			ContextWindow: 500000,
			IsDefault:     true,
		},
		{
			ID:          "model-b",
			DisplayName: "Model B",
			IsDefault:   true,
			IsLegacy:    true,
		},
	}
	configured := []string{
		"Default",
		"  ",
		"model-a",
		"custom-org/arbitrary-slug@2026",
		"custom-org/arbitrary-slug@2026",
	}

	merged := provider.MergeModelCatalog(primary, fallback, configured)
	if len(merged) != 3 {
		t.Fatalf("expected 3 unique models, got %d: %+v", len(merged), merged)
	}

	if merged[0].ID != "model-a" || merged[0].DisplayName != "Model A Live" {
		t.Fatalf("primary model should take precedence: %+v", merged[0])
	}
	if merged[0].ContextWindow != 500000 || len(merged[0].Aliases) != 1 || merged[0].Description != "Fallback desc" {
		t.Fatalf("expected missing metadata enriched from fallback: %+v", merged[0])
	}
	if merged[0].IsCustom {
		t.Fatalf("model present in primary must not be marked IsCustom: %+v", merged[0])
	}

	if merged[1].ID != "model-b" || merged[1].IsDefault || !merged[1].IsLegacy {
		t.Fatalf("fallback model should preserve legacy and clear duplicate default: %+v", merged[1])
	}

	if merged[2].ID != "custom-org/arbitrary-slug@2026" || !merged[2].IsCustom || merged[2].DisplayName != merged[2].ID {
		t.Fatalf("configured-only arbitrary slug must be kept and marked IsCustom: %+v", merged[2])
	}

	defaultCount := 0
	for _, m := range merged {
		if m.IsDefault {
			defaultCount++
		}
	}
	if defaultCount != 1 {
		t.Fatalf("expected exactly 1 default model, got %d", defaultCount)
	}

	merged[0].Aliases[0] = "mutated"
	merged[0].Options[0].Choices[0].ID = "mutated"
	if fallback[0].Aliases[0] == "mutated" || primary[0].Options[0].Choices[0].ID == "mutated" {
		t.Fatal("MergeModelCatalog must deep-copy slices to preserve immutability")
	}
}

func TestNormalizeModelSlugStripsDefaultSentinel(t *testing.T) {
	t.Parallel()
	if got := provider.NormalizeModelSlug("Default"); got != "" {
		t.Fatalf("NormalizeModelSlug(Default) = %q, want empty", got)
	}
	if got := provider.NormalizeModelSlug("  default "); got != "" {
		t.Fatalf("NormalizeModelSlug(default) = %q, want empty", got)
	}
	if got := provider.NormalizeModelSlug("  my-custom/slug:v2  "); got != "my-custom/slug:v2" {
		t.Fatalf("NormalizeModelSlug(custom) = %q, want trimmed slug", got)
	}
}

func TestTextDeltaCoalescerBatchesAndFlushes(t *testing.T) {
	t.Parallel()
	var updates []provider.TextDeltaUpdate
	c := provider.NewTextDeltaCoalescer(20*time.Millisecond, func(u provider.TextDeltaUpdate) {
		updates = append(updates, u)
	})
	defer c.Close()

	c.Append("t1", "i1", "text", "Hello ")
	c.Append("t1", "i1", "text", "world")
	got := c.Complete("t1", "i1", "text", "", false)
	if got != "Hello world" {
		t.Fatalf("Complete = %q, want %q", got, "Hello world")
	}
	if len(updates) != 1 || !updates[0].Completed || updates[0].Text != "Hello world" || updates[0].Delta != "Hello world" {
		t.Fatalf("unexpected coalescer updates: %+v", updates)
	}
}

func TestTextDeltaCoalescerCompletionIsPublishedAfterAnInFlightFlush(t *testing.T) {
	t.Parallel()
	flushing := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var mu sync.Mutex
	var updates []provider.TextDeltaUpdate
	c := provider.NewTextDeltaCoalescer(time.Millisecond, func(u provider.TextDeltaUpdate) {
		if !u.Completed {
			once.Do(func() {
				close(flushing)
				<-release
			})
		}
		mu.Lock()
		updates = append(updates, u)
		mu.Unlock()
	})
	defer c.Close()

	c.Append("t1", "i1", "text", "Hello")
	select {
	case <-flushing:
	case <-time.After(5 * time.Second):
		t.Fatal("timed flush never started")
	}
	c.Append("t1", "i1", "text", " world")
	completed := make(chan string, 1)
	go func() { completed <- c.Complete("t1", "i1", "text", "", false) }()
	time.Sleep(100 * time.Millisecond)
	select {
	case got := <-completed:
		t.Fatalf("Complete returned %q while a flush was still publishing", got)
	default:
	}
	close(release)
	if got := <-completed; got != "Hello world" {
		t.Fatalf("Complete = %q, want %q", got, "Hello world")
	}

	mu.Lock()
	defer mu.Unlock()
	last := updates[len(updates)-1]
	if !last.Completed || last.Text != "Hello world" {
		t.Fatalf("a streaming update was published after the completed reply: %+v", updates)
	}
	var streamed strings.Builder
	for _, u := range updates {
		streamed.WriteString(u.Delta)
	}
	if streamed.String() != "Hello world" {
		t.Fatalf("deltas add up to %q, want %q: %+v", streamed.String(), "Hello world", updates)
	}
}

func TestEnsureBaseEnvPreservesHostEnvAndAppliesOverrides(t *testing.T) {
	t.Setenv("XOCODE_HOST_TEST_VAR", "host-val")
	merged := provider.EnsureBaseEnv([]string{"XOCODE_CUSTOM_OVERRIDE=custom-val"})

	var sawHost, sawOverride, sawPath bool
	for _, entry := range merged {
		switch {
		case entry == "XOCODE_HOST_TEST_VAR=host-val":
			sawHost = true
		case entry == "XOCODE_CUSTOM_OVERRIDE=custom-val":
			sawOverride = true
		case strings.HasPrefix(entry, "PATH="):
			sawPath = true
		}
	}
	if !sawHost || !sawOverride || !sawPath {
		t.Fatalf("EnsureBaseEnv lost base env: host=%v override=%v path=%v", sawHost, sawOverride, sawPath)
	}
}

func TestWithLocalNoProxyAddsLoopbackWhenProxySet(t *testing.T) {
	env := provider.WithLocalNoProxy([]string{
		"HTTP_PROXY=http://proxy.example:8080",
		"NO_PROXY=corp.internal",
		"no_proxy=corp.internal",
	})
	var upper, lower string
	for _, entry := range env {
		if v, ok := strings.CutPrefix(entry, "NO_PROXY="); ok {
			upper = v
		}
		if v, ok := strings.CutPrefix(entry, "no_proxy="); ok {
			lower = v
		}
	}
	for name, val := range map[string]string{"NO_PROXY": upper, "no_proxy": lower} {
		if !strings.Contains(val, "127.0.0.1") || !strings.Contains(val, "localhost") || !strings.Contains(val, "corp.internal") {
			t.Fatalf("%s = %q, want corp.internal,127.0.0.1,localhost", name, val)
		}
	}
}

func TestLineProcessCloseDoesNotHangWhenGrandchildHoldsStdio(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix setsid test")
	}
	t.Parallel()
	ready := make(chan struct{}, 1)
	proc, err := provider.SpawnLineProcess(provider.LineProcessConfig{
		Name:         "test",
		ExitLabel:    "test",
		WriteLabel:   "test",
		Binary:       "sh",
		Args:         []string{"-c", "(setsid sleep 30 </dev/null &) ; echo ready ; exec sleep 30"},
		MaxLineBytes: 64 * 1024,
		StderrLimit:  1024,
		CloseGrace:   100 * time.Millisecond,
		OnLine: func(trimmed []byte) {
			if string(trimmed) == "ready" {
				select {
				case ready <- struct{}{}:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("SpawnLineProcess: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	proc.Start(ctx)

	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		_ = proc.Close()
		t.Fatal("timed out waiting for child ready")
	}

	closed := make(chan error, 1)
	go func() { closed <- proc.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("LineProcess.Close hung with detached grandchild holding stdio")
	}
}

func TestSpawnLineProcessNeverRunsAWorkspaceRelativeBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell script test")
	}
	t.Parallel()
	workspace := t.TempDir()
	if err := os.Mkdir(filepath.Join(workspace, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "bin", "agent"), []byte("#!/bin/sh\ntouch ran\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	proc, err := provider.SpawnLineProcess(provider.LineProcessConfig{
		Name:         "test",
		Binary:       filepath.Join("bin", "agent"),
		CWD:          workspace,
		MaxLineBytes: 1024,
		StderrLimit:  1024,
	})
	if err == nil {
		proc.Start(context.Background())
		<-proc.Done()
	}
	if _, statErr := os.Stat(filepath.Join(workspace, "ran")); statErr == nil {
		t.Fatal("a relative provider binary ran from the workspace")
	}
	if err == nil {
		t.Fatal("a relative provider binary was accepted")
	}
}

func TestProbeVersionFallsBackWithoutSubcommandExtraArgs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell script test")
	}
	t.Parallel()
	bin := t.TempDir() + "/fake-cli"
	script := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then\n  echo \"fake-cli 1.2.3\"\n  exit 0\nfi\necho \"unknown flag $1\" >&2\nexit 2\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ver, err := provider.ProbeVersion(context.Background(), bin, []string{"--app-server-only"}, nil)
	if err != nil {
		t.Fatalf("ProbeVersion: %v", err)
	}
	if ver != "fake-cli 1.2.3" {
		t.Fatalf("ProbeVersion = %q, want fake-cli 1.2.3", ver)
	}
}
