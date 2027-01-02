package provider_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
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

func TestModelVisibilityFilteringOrderingAndHiddenDefaultReplacement(t *testing.T) {
	t.Parallel()

	catalog := []provider.ModelInfo{
		{ID: "legacy-model", DisplayName: "Legacy", IsLegacy: true},
		{ID: "model-alpha", DisplayName: "Alpha", IsDefault: true},
		{ID: "model-beta", DisplayName: "Beta"},
		{ID: "model-gamma", DisplayName: "Gamma"},
	}

	visible, defModel := provider.ApplyModelVisibility(
		catalog,
		"model-alpha",
		[]string{"model-alpha"},
		[]string{"model-gamma", "model-beta"},
	)
	if len(visible) != 3 {
		t.Fatalf("expected 3 visible models after hiding model-alpha, got %d: %+v", len(visible), visible)
	}
	wantOrder := []string{"model-gamma", "model-beta", "legacy-model"}
	for i, want := range wantOrder {
		if visible[i].ID != want {
			t.Fatalf("visible[%d].ID = %q, want %q (full=%+v)", i, visible[i].ID, want, visible)
		}
	}
	if defModel != "model-gamma" {
		t.Fatalf("default model = %q, want model-gamma after hiding model-alpha", defModel)
	}
	if !visible[0].IsDefault || visible[1].IsDefault || visible[2].IsDefault {
		t.Fatalf("expected only model-gamma marked IsDefault: %+v", visible)
	}

	onlyLegacyFirst := []provider.ModelInfo{
		{ID: "old-1", IsLegacy: true},
		{ID: "current-1"},
	}
	if got := provider.FirstListedModel(onlyLegacyFirst); got != "current-1" {
		t.Fatalf("FirstListedModel = %q, want current-1", got)
	}
	if got := provider.ReplaceHiddenModel("old-1", onlyLegacyFirst[1:], []string{"old-1"}); got != "current-1" {
		t.Fatalf("ReplaceHiddenModel = %q, want current-1", got)
	}
	if got := provider.ReplaceHiddenModel("current-1", onlyLegacyFirst, []string{"old-1"}); got != "current-1" {
		t.Fatalf("ReplaceHiddenModel on visible model = %q, want current-1", got)
	}

	allHidden, emptyDefault := provider.ApplyModelVisibility(
		[]provider.ModelInfo{{ID: "only-model", IsDefault: true}},
		"only-model",
		[]string{"only-model"},
		nil,
	)
	if len(allHidden) != 0 || emptyDefault != "" {
		t.Fatalf("hiding all models should yield empty catalog and default, got models=%+v default=%q", allHidden, emptyDefault)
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

func TestTextDeltaCoalescerIntermediateFlushesEmitDeltaOnly(t *testing.T) {
	t.Parallel()
	var updates []provider.TextDeltaUpdate
	var midStreamText string
	var c *provider.TextDeltaCoalescer
	c = provider.NewTextDeltaCoalescer(time.Hour, func(u provider.TextDeltaUpdate) {
		if !u.Completed {
			midStreamText = c.Text(u.TurnID, u.ItemID, u.Kind)
		}
		updates = append(updates, u)
	})
	defer c.Close()

	c.Append("t1", "i1", "text", "Hello ")
	c.FlushPending("t1")
	c.Append("t1", "i1", "text", "world")
	c.FlushPending("t1")
	c.FlushTurn("t1")

	if len(updates) != 3 {
		t.Fatalf("expected 3 updates (2 intermediate + 1 final), got %d: %+v", len(updates), updates)
	}
	if updates[0].Completed || updates[0].Delta != "Hello " || updates[0].Text != "" {
		t.Fatalf("first intermediate flush = %+v, want empty Text and Delta %q", updates[0], "Hello ")
	}
	if updates[1].Completed || updates[1].Delta != "world" || updates[1].Text != "" {
		t.Fatalf("second intermediate flush = %+v, want empty Text and Delta %q", updates[1], "world")
	}
	if midStreamText != "Hello world" {
		t.Fatalf("coalescer.Text mid-stream = %q, want %q", midStreamText, "Hello world")
	}
	if !updates[2].Completed || updates[2].Text != "Hello world" || updates[2].Delta != "" {
		t.Fatalf("final flush = %+v, want Completed with full Text %q and empty Delta", updates[2], "Hello world")
	}
	if got := c.Text("t1", "i1", "text"); got != "" {
		t.Fatalf("coalescer.Text after FlushTurn = %q, want empty", got)
	}
}

func TestTurnScopeEmitCoalescedSkipsIntermediateTurnItemSnapshots(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	startedAt := now.Add(-time.Second)
	nodeID := domain.NewNodeID()
	scope := provider.TurnScope{
		Driver:           domain.DriverClaude,
		ThreadID:         domain.NewThreadID(),
		RunID:            domain.NewRunID(),
		ProviderThreadID: domain.NewProviderThreadID(),
		ProviderTurnID:   domain.NewProviderTurnID(),
		StartedAt:        startedAt,
	}

	emitter := provider.NewEventEmitter(domain.DriverClaude, domain.NewProviderSessionID(), 16)
	reasonID := domain.NewTurnItemID()
	msgID := domain.NewMessageID()
	assistantItemID := domain.AssistantMessageItemID(msgID)

	scope.EmitCoalescedReasoning(emitter, provider.TextDeltaUpdate{
		TurnID:    scope.ProviderTurnID.String(),
		ItemID:    reasonID.String(),
		Kind:      "thinking",
		Delta:     "step 1",
		Completed: false,
	}, reasonID, &nodeID, "native-r1", 1, domain.TurnItemStatusRunning, &startedAt, now)

	scope.EmitCoalescedAssistant(emitter, provider.TextDeltaUpdate{
		TurnID:    scope.ProviderTurnID.String(),
		ItemID:    assistantItemID.String(),
		Kind:      "text",
		Delta:     "hello ",
		Completed: false,
	}, msgID, assistantItemID, &nodeID, "native-a1", 2, startedAt, &startedAt, true, now)

	scope.EmitCoalescedReasoning(emitter, provider.TextDeltaUpdate{
		TurnID:    scope.ProviderTurnID.String(),
		ItemID:    reasonID.String(),
		Kind:      "thinking",
		Text:      "step 1 done",
		Delta:     " done",
		Completed: true,
	}, reasonID, &nodeID, "native-r1", 1, domain.TurnItemStatusCompleted, &startedAt, now)

	scope.EmitCoalescedAssistant(emitter, provider.TextDeltaUpdate{
		TurnID:    scope.ProviderTurnID.String(),
		ItemID:    assistantItemID.String(),
		Kind:      "text",
		Text:      "hello world",
		Delta:     "world",
		Completed: true,
	}, msgID, assistantItemID, &nodeID, "native-a1", 2, startedAt, &startedAt, true, now)

	emitter.Close()
	var events []provider.ProviderEvent
	for ev := range emitter.Channel() {
		events = append(events, ev)
	}

	if len(events) != 7 {
		t.Fatalf("expected 7 events (2 intermediate deltas + 2 reasoning completion + 3 assistant completion), got %d: %+v", len(events), events)
	}
	if events[0].Type != provider.EventReasoningDelta || events[0].Delta != "step 1" {
		t.Fatalf("events[0] = %+v, want intermediate reasoning delta", events[0])
	}
	if events[1].Type != provider.EventTextDelta || events[1].Delta != "hello " {
		t.Fatalf("events[1] = %+v, want intermediate text delta", events[1])
	}
	if events[2].Type != provider.EventReasoningDelta || events[2].Delta != " done" {
		t.Fatalf("events[2] = %+v, want final reasoning delta", events[2])
	}
	if events[3].Type != provider.EventTurnItemUpdated || events[3].TurnItem == nil ||
		events[3].TurnItem.Text != "step 1 done" || events[3].TurnItem.Streaming ||
		events[3].TurnItem.Ordinal != 1 || events[3].TurnItem.NodeID == nil || *events[3].TurnItem.NodeID != nodeID ||
		events[3].TurnItem.NativeItemRef == nil || events[3].TurnItem.NativeItemRef.NativeID != "native-r1" ||
		events[3].TurnItem.StartedAt == nil || events[3].TurnItem.CompletedAt == nil {
		t.Fatalf("events[3] = %+v, want completed reasoning TurnItemUpdated with full metadata", events[3])
	}
	if events[4].Type != provider.EventTextDelta || events[4].Delta != "world" {
		t.Fatalf("events[4] = %+v, want final text delta", events[4])
	}
	if events[5].Type != provider.EventMessageUpdated || events[5].Message == nil || events[5].Message.Text != "hello world" {
		t.Fatalf("events[5] = %+v, want final MessageUpdated with full text", events[5])
	}
	if events[6].Type != provider.EventTurnItemUpdated || events[6].TurnItem == nil ||
		events[6].TurnItem.Text != "hello world" || events[6].TurnItem.Streaming ||
		events[6].TurnItem.Status != domain.TurnItemStatusCompleted ||
		events[6].TurnItem.Ordinal != 2 || events[6].TurnItem.NodeID == nil || *events[6].TurnItem.NodeID != nodeID ||
		events[6].TurnItem.NativeItemRef == nil || events[6].TurnItem.NativeItemRef.NativeID != "native-a1" ||
		events[6].TurnItem.StartedAt == nil || events[6].TurnItem.CompletedAt == nil {
		t.Fatalf("events[6] = %+v, want completed assistant TurnItemUpdated with full metadata", events[6])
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

func envSliceToMap(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok {
			out[k] = v
		}
	}
	return out
}

func TestWithLocalNoProxyExactFillsEmptyLowercaseNoProxy(t *testing.T) {
	t.Parallel()
	got := envSliceToMap(provider.WithLocalNoProxyExact([]string{"HTTP_PROXY=http://proxy:8080", "no_proxy="}))
	for _, key := range []string{"NO_PROXY", "no_proxy"} {
		if !strings.Contains(got[key], "127.0.0.1") || !strings.Contains(got[key], "localhost") {
			t.Fatalf("%s must bypass the proxy for loopback, got %q", key, got[key])
		}
	}
}
func TestMergeSessionEnvRespectsExplicitProviderGitHubToken(t *testing.T) {
	t.Setenv("GH_HOST", "ghe.stale.local")
	t.Setenv("GH_TOKEN", "gho_ambient_gh")
	t.Setenv("GITHUB_TOKEN", "gho_ambient_github")
	t.Setenv("GH_ENTERPRISE_TOKEN", "gho_ambient_ent")
	t.Setenv("GITHUB_ENTERPRISE_TOKEN", "gho_ambient_ent_2")

	routedGitHubCom := map[string]string{
		"GH_TOKEN": "gho_routed_public",
	}
	gotPublic := envSliceToMap(provider.WithLocalNoProxyExact(provider.MergeSessionEnv([]string{"FOO=bar"}, routedGitHubCom)))
	if gotPublic["FOO"] != "bar" || gotPublic["GH_TOKEN"] != "gho_routed_public" {
		t.Fatalf("MergeSessionEnv public repo missing expected values: FOO=%q GH_TOKEN=%q", gotPublic["FOO"], gotPublic["GH_TOKEN"])
	}
	for _, stripped := range []string{"GH_HOST", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"} {
		if _, present := gotPublic[stripped]; present {
			t.Fatalf("MergeSessionEnv leaked ambient %s=%q", stripped, gotPublic[stripped])
		}
	}

	routed := map[string]string{
		"GH_TOKEN": "gho_routed",
		"GH_HOST":  "ghe.corp.local",
	}
	gotEnterprise := envSliceToMap(provider.MergeSessionEnv([]string{"FOO=bar"}, routed))
	if gotEnterprise["FOO"] != "bar" || gotEnterprise["GH_TOKEN"] != "gho_routed" || gotEnterprise["GH_HOST"] != "ghe.corp.local" {
		t.Fatalf("MergeSessionEnv enterprise repo = FOO:%q GH_TOKEN:%q GH_HOST:%q", gotEnterprise["FOO"], gotEnterprise["GH_TOKEN"], gotEnterprise["GH_HOST"])
	}
	for _, stripped := range []string{"GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"} {
		if _, present := gotEnterprise[stripped]; present {
			t.Fatalf("MergeSessionEnv enterprise repo leaked ambient %s=%q", stripped, gotEnterprise[stripped])
		}
	}

	for _, explicitKey := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"} {
		gotSlice := envSliceToMap(provider.MergeSessionEnv([]string{explicitKey + "=bot_token", "FOO=bar"}, routed))
		if gotSlice[explicitKey] != "bot_token" || gotSlice["GH_TOKEN"] == "gho_routed" || gotSlice["GH_HOST"] == "ghe.corp.local" {
			t.Fatalf("MergeSessionEnv with explicit %s did not suppress routed token: %+v", explicitKey, gotSlice)
		}
		gotMapOverride := provider.MergeSessionEnvMap(map[string]string{explicitKey: "bot_token"}, routed)
		if gotMapOverride[explicitKey] != "bot_token" || gotMapOverride["GH_TOKEN"] == "gho_routed" || gotMapOverride["GH_HOST"] == "ghe.corp.local" {
			t.Fatalf("MergeSessionEnvMap with explicit %s did not suppress routed token: %+v", explicitKey, gotMapOverride)
		}
	}

	gotMap := provider.MergeSessionEnvMap(map[string]string{"FOO": "bar"}, routedGitHubCom)
	if gotMap["GH_TOKEN"] != "gho_routed_public" || gotMap["FOO"] != "bar" {
		t.Fatalf("MergeSessionEnvMap without override = GH_TOKEN:%q FOO:%q", gotMap["GH_TOKEN"], gotMap["FOO"])
	}
	for _, stripped := range []string{"GH_HOST", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"} {
		if _, present := gotMap[stripped]; present {
			t.Fatalf("MergeSessionEnvMap leaked ambient %s=%q", stripped, gotMap[stripped])
		}
	}
}

func BenchmarkTextDeltaCoalescerStreaming(b *testing.B) {
	chunk := strings.Repeat("a", 150)
	const flushes = 400
	now := time.Now().UTC()
	msgID := domain.NewMessageID()
	itemID := domain.AssistantMessageItemID(msgID)
	nodeID := domain.NewNodeID()
	scope := provider.TurnScope{
		Driver:           domain.DriverClaude,
		ThreadID:         domain.NewThreadID(),
		RunID:            domain.NewRunID(),
		ProviderThreadID: domain.NewProviderThreadID(),
		ProviderTurnID:   domain.NewProviderTurnID(),
		StartedAt:        now,
	}

	b.ReportAllocs()
	var totalBytes int64
	for b.Loop() {
		emitter := provider.NewEventEmitter(domain.DriverClaude, domain.NewProviderSessionID(), flushes*2+8)
		c := provider.NewTextDeltaCoalescer(time.Hour, func(u provider.TextDeltaUpdate) {
			scope.EmitCoalescedAssistant(emitter, u, msgID, itemID, &nodeID, "native-1", 1, now, &now, true, now)
		})
		for range flushes {
			c.Append("turn-1", "item-1", "text", chunk)
			c.FlushPending("turn-1")
		}
		c.FlushTurn("turn-1")
		c.Close()
		emitter.Close()
		for ev := range emitter.Channel() {
			raw, err := json.Marshal(ev)
			if err != nil {
				b.Fatal(err)
			}
			totalBytes += int64(len(raw))
		}
	}
	b.ReportMetric(float64(totalBytes)/float64(b.N), "emitted-B/op")
}
