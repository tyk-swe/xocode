package cli

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

const completionDialTimeout = 300 * time.Millisecond

type completionCandidate struct {
	value string
	desc  string
}

var effortCompletions = []completionCandidate{
	{value: "none", desc: "Disable reasoning effort"},
	{value: "minimal", desc: "Minimal reasoning effort"},
	{value: "low", desc: "Low reasoning effort"},
	{value: "medium", desc: "Medium reasoning effort"},
	{value: "high", desc: "High reasoning effort"},
	{value: "xhigh", desc: "Extra-high reasoning effort"},
	{value: "max", desc: "Maximum reasoning effort"},
	{value: "ultra", desc: "Ultra reasoning effort"},
	{value: "ultrathink", desc: "Ultrathink reasoning effort"},
}

var boolCompletions = []completionCandidate{
	{value: "true", desc: "Enable setting"},
	{value: "false", desc: "Disable setting"},
}

func formatCompletionCandidates(candidates []completionCandidate, toComplete string) []string {
	prefix := strings.ToLower(strings.TrimSpace(toComplete))
	seen := make(map[string]struct{}, len(candidates))
	out := make([]string, 0, len(candidates))
	for _, cand := range candidates {
		val := strings.TrimSpace(cand.value)
		if val == "" {
			continue
		}
		if _, dup := seen[val]; dup {
			continue
		}
		if prefix != "" && !strings.HasPrefix(strings.ToLower(val), prefix) {
			continue
		}
		seen[val] = struct{}{}
		desc := sanitizeCompletionDesc(cand.desc)
		if desc != "" {
			out = append(out, val+"\t"+desc)
		} else {
			out = append(out, val)
		}
	}
	return out
}

func sanitizeCompletionDesc(raw string) string {
	s := strings.ReplaceAll(raw, "\t", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

func (s *rootState) dialCompletionClient(cmd *cobra.Command) (context.Context, *client.Client, func(), bool) {
	homeDir, err := s.effectiveHomeDir()
	if err != nil {
		return nil, nil, nil, false
	}
	baseCtx := context.Background()
	if cmd != nil && cmd.Context() != nil {
		baseCtx = cmd.Context()
	}
	ctx, cancel := context.WithTimeout(baseCtx, completionDialTimeout)
	local, err := client.Dial(ctx, homeDir)
	if err != nil {
		cancel()
		return nil, nil, nil, false
	}
	if envName := strings.TrimSpace(s.envName); envName != "" {
		proxied, proxyErr := local.DialPeerProxy(ctx, envName)
		if proxyErr != nil {
			local.Close()
			cancel()
			return nil, nil, nil, false
		}
		return ctx, proxied, func() {
			proxied.Close()
			local.Close()
			cancel()
		}, true
	}
	return ctx, local, func() {
		local.Close()
		cancel()
	}, true
}

type completionSession struct {
	state *rootState
	cmd   *cobra.Command

	dialOnce sync.Once
	ctx      context.Context
	cli      *client.Client
	cleanup  func()

	configOnce sync.Once
	cfg        config.Config
	cfgOK      bool
}

func (s *rootState) newCompletionSession(cmd *cobra.Command) *completionSession {
	return &completionSession{state: s, cmd: cmd}
}

func (s *completionSession) client() (context.Context, *client.Client, bool) {
	s.dialOnce.Do(func() {
		s.ctx, s.cli, s.cleanup, _ = s.state.dialCompletionClient(s.cmd)
	})
	if s.cli == nil {
		return nil, nil, false
	}
	return s.ctx, s.cli, true
}

func (s *completionSession) config() (config.Config, bool) {
	s.configOnce.Do(func() {
		if ctx, c, ok := s.client(); ok {
			if cfg, err := c.Config(ctx); err == nil {
				s.cfg = cfg
				s.cfgOK = true
				return
			}
		}
		homeDir, err := s.state.effectiveHomeDir()
		if err != nil {
			return
		}
		cfg, err := config.LoadFromDir(homeDir)
		if err != nil {
			return
		}
		s.cfg = cfg.WithLocalProviders(cfg.DiscoverLocalProviders())
		s.cfgOK = true
	})
	return s.cfg, s.cfgOK
}

func (s *completionSession) close() {
	if s.cleanup != nil {
		s.cleanup()
		s.cleanup = nil
		s.cli = nil
	}
}

func (s *rootState) completeThreadIDValues(cmd *cobra.Command, toComplete string) ([]string, cobra.ShellCompDirective) {
	sess := s.newCompletionSession(cmd)
	defer sess.close()

	ctx, c, ok := sess.client()
	if !ok {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	unarchive := cmd.Name() == "unarchive"
	shells, err := c.ListThreads(ctx, app.ThreadFilter{IncludeArchived: unarchive})
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	sorted := domain.SortThreadShells(shells)
	candidates := make([]completionCandidate, 0, len(sorted))
	for _, sh := range sorted {
		if unarchive && sh.ArchivedAt == nil {
			continue
		}
		title := truncateText(strings.TrimSpace(sh.Title), 60)
		desc := string(sh.Status)
		if title != "" {
			desc = fmt.Sprintf("%s (%s)", title, sh.Status)
		}
		candidates = append(candidates, completionCandidate{
			value: string(sh.ID),
			desc:  desc,
		})
	}
	return formatCompletionCandidates(candidates, toComplete), cobra.ShellCompDirectiveNoFileComp
}

func (s *rootState) completeThreadIDArg(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	return s.completeThreadIDValues(cmd, toComplete)
}

func (s *rootState) completeThreadIDArgs(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	items, directive := s.completeThreadIDValues(cmd, toComplete)
	if len(args) == 0 || len(items) == 0 {
		return items, directive
	}
	used := make(map[string]struct{}, len(args))
	for _, arg := range args {
		used[strings.TrimSpace(arg)] = struct{}{}
	}
	filtered := make([]string, 0, len(items))
	for _, item := range items {
		val := item
		if idx := strings.IndexByte(item, '\t'); idx >= 0 {
			val = item[:idx]
		}
		if _, dup := used[val]; dup {
			continue
		}
		filtered = append(filtered, item)
	}
	return filtered, directive
}

func (s *rootState) completeThreadIDFlag(cmd *cobra.Command, _ []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	return s.completeThreadIDValues(cmd, toComplete)
}

func (s *rootState) completeCheckpointRollbackArgs(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	if len(args) == 0 {
		return s.completeThreadIDValues(cmd, toComplete)
	}
	if len(args) != 1 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	sess := s.newCompletionSession(cmd)
	defer sess.close()

	ctx, c, ok := sess.client()
	if !ok {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	proj, err := resolveThreadProjection(ctx, c, args[0])
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	candidates := make([]completionCandidate, 0, len(proj.Checkpoints))
	for _, cp := range proj.Checkpoints {
		desc := fmt.Sprintf("#%d %s (%s)", cp.OrdinalWithinScope, cp.Status, shortSHA(cp.CommitSHA))
		candidates = append(candidates, completionCandidate{
			value: string(cp.ID),
			desc:  desc,
		})
	}
	return formatCompletionCandidates(candidates, toComplete), cobra.ShellCompDirectiveNoFileComp
}

func (s *rootState) completeProjectFlag(cmd *cobra.Command, _ []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	sess := s.newCompletionSession(cmd)
	defer sess.close()

	ctx, c, ok := sess.client()
	if !ok {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	projects, err := c.ListProjects(ctx)
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	candidates := make([]completionCandidate, 0, len(projects))
	for _, p := range projects {
		title := strings.TrimSpace(p.Title)
		desc := p.WorkspaceRoot
		if title != "" && p.WorkspaceRoot != "" {
			desc = fmt.Sprintf("%s (%s)", title, p.WorkspaceRoot)
		} else if title != "" {
			desc = title
		}
		candidates = append(candidates, completionCandidate{
			value: string(p.ID),
			desc:  desc,
		})
	}
	return formatCompletionCandidates(candidates, toComplete), cobra.ShellCompDirectiveNoFileComp
}

func completeEnvironmentValues(sess *completionSession, toComplete string) ([]string, cobra.ShellCompDirective) {
	var (
		links []domain.PeerLink
		cfg   config.Config
	)
	if ctx, c, ok := sess.client(); ok {
		var wg sync.WaitGroup
		wg.Go(func() {
			cfg, _ = sess.config()
		})
		links, _ = c.ListPeerLinks(ctx, false)
		wg.Wait()
	} else {
		cfg, _ = sess.config()
	}
	var candidates []completionCandidate
	for _, link := range links {
		candidates = append(candidates, completionCandidate{value: link.Name, desc: link.DisplayTarget()})
	}
	names := slices.Sorted(maps.Keys(cfg.Peers))
	for _, name := range names {
		peer := cfg.Peers[name]
		desc := cmp.Or(strings.TrimSpace(peer.URL), strings.TrimSpace(peer.SSHTarget), "linked peer environment")
		candidates = append(candidates, completionCandidate{
			value: name,
			desc:  desc,
		})
	}
	return formatCompletionCandidates(candidates, toComplete), cobra.ShellCompDirectiveNoFileComp
}

func (s *rootState) completeEnvironmentFlag(cmd *cobra.Command, _ []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	sess := s.newCompletionSession(cmd)
	defer sess.close()
	return completeEnvironmentValues(sess, toComplete)
}

func (s *rootState) completeThreadHandoffArgs(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	switch len(args) {
	case 0:
		return s.completeThreadIDValues(cmd, toComplete)
	case 1:
		sess := s.newCompletionSession(cmd)
		defer sess.close()
		return completeEnvironmentValues(sess, toComplete)
	default:
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
}

func (s *rootState) completeThreadAutoSettleArgs(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	switch len(args) {
	case 0:
		return s.completeThreadIDValues(cmd, toComplete)
	case 1:
		return formatCompletionCandidates([]completionCandidate{
			{value: "default", desc: "Follow global automatic settlement policy"},
			{value: "never", desc: "Exempt thread from automatic settlement"},
		}, toComplete), cobra.ShellCompDirectiveNoFileComp
	default:
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
}

func providerCandidates(sess *completionSession) []completionCandidate {
	var (
		cfg    config.Config
		cfgOK  bool
		probes []provider.ProbeResult
	)
	if ctx, c, ok := sess.client(); ok {
		var wg sync.WaitGroup
		wg.Go(func() {
			cfg, cfgOK = sess.config()
		})
		probes, _ = c.ProviderCatalog(ctx)
		wg.Wait()
	} else {
		cfg, cfgOK = sess.config()
	}
	byID := make(map[domain.ProviderInstanceID]string)
	if cfgOK {
		for id, pcfg := range cfg.Providers {
			desc := cmp.Or(strings.TrimSpace(pcfg.DisplayName), string(pcfg.Driver))
			if !pcfg.IsEnabled() {
				desc = cmp.Or(desc, string(id)) + " (disabled)"
			}
			byID[id] = desc
		}
	}
	for _, probe := range probes {
		if _, exists := byID[probe.InstanceID]; !exists {
			byID[probe.InstanceID] = cmp.Or(strings.TrimSpace(probe.DisplayName), string(probe.Driver))
		}
	}
	ids := slices.Sorted(maps.Keys(byID))
	candidates := make([]completionCandidate, 0, len(ids))
	for _, id := range ids {
		candidates = append(candidates, completionCandidate{
			value: string(id),
			desc:  byID[id],
		})
	}
	return candidates
}

func (s *rootState) completeProviderArg(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	sess := s.newCompletionSession(cmd)
	defer sess.close()
	return formatCompletionCandidates(providerCandidates(sess), toComplete), cobra.ShellCompDirectiveNoFileComp
}

func (s *rootState) completeProviderFlag(cmd *cobra.Command, _ []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	sess := s.newCompletionSession(cmd)
	defer sess.close()
	return formatCompletionCandidates(providerCandidates(sess), toComplete), cobra.ShellCompDirectiveNoFileComp
}

func modelCandidates(sess *completionSession, providerID domain.ProviderInstanceID) []completionCandidate {
	var (
		cfg     config.Config
		catalog []provider.ProbeResult
	)
	if ctx, c, ok := sess.client(); ok {
		var wg sync.WaitGroup
		wg.Go(func() {
			cfg, _ = sess.config()
		})
		catalog, _ = c.ProviderCatalog(ctx)
		wg.Wait()
	} else {
		cfg, _ = sess.config()
	}
	var candidates []completionCandidate
	add := func(id domain.ProviderInstanceID, model, desc string) {
		pcfg := cfg.Providers[id]
		if providerID != "" && id != providerID || !pcfg.IsEnabled() || provider.IsModelHidden(model, pcfg.HiddenModels) {
			return
		}
		candidates = append(candidates, completionCandidate{value: model, desc: cmp.Or(desc, string(id))})
	}
	for _, entry := range catalog {
		for _, m := range entry.Models {
			add(entry.InstanceID, m.ID, m.DisplayName)
		}
		add(entry.InstanceID, entry.DefaultModel, string(entry.InstanceID)+" default")
	}
	for _, id := range slices.Sorted(maps.Keys(cfg.Providers)) {
		pcfg := cfg.Providers[id]
		add(id, pcfg.DefaultModel, string(id)+" default")
		for _, m := range pcfg.Models {
			add(id, m, string(id))
		}
	}
	slices.SortStableFunc(candidates, func(a, b completionCandidate) int { return cmp.Compare(a.value, b.value) })
	return candidates
}

func (s *rootState) completeModelFlag(cmd *cobra.Command, _ []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	var providerID domain.ProviderInstanceID
	if flag := cmd.Flags().Lookup("provider"); flag != nil {
		providerID = domain.ProviderInstanceID(strings.TrimSpace(flag.Value.String()))
	}
	sess := s.newCompletionSession(cmd)
	defer sess.close()
	return formatCompletionCandidates(modelCandidates(sess, providerID), toComplete), cobra.ShellCompDirectiveNoFileComp
}

func completeEffortFlag(_ *cobra.Command, _ []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	return formatCompletionCandidates(effortCompletions, toComplete), cobra.ShellCompDirectiveNoFileComp
}

func completeRuntimeModeFlag(_ *cobra.Command, _ []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	modes := domain.RuntimeModes()
	candidates := make([]completionCandidate, 0, len(modes))
	for _, m := range modes {
		candidates = append(candidates, completionCandidate{
			value: string(m.Mode),
			desc:  m.Description,
		})
	}
	return formatCompletionCandidates(candidates, toComplete), cobra.ShellCompDirectiveNoFileComp
}

func completeInteractionModeFlag(_ *cobra.Command, _ []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	modes := domain.InteractionModes()
	candidates := make([]completionCandidate, 0, len(modes))
	for _, m := range modes {
		candidates = append(candidates, completionCandidate{
			value: string(m.Mode),
			desc:  m.Description,
		})
	}
	return formatCompletionCandidates(candidates, toComplete), cobra.ShellCompDirectiveNoFileComp
}

func completeExportFormatFlag(_ *cobra.Command, _ []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	return formatCompletionCandidates([]completionCandidate{
		{value: "markdown", desc: "Markdown transcript"},
		{value: "md", desc: "Markdown transcript"},
		{value: "json", desc: "Structured JSON projection"},
	}, toComplete), cobra.ShellCompDirectiveNoFileComp
}

func completeDirectoryFlag(_ *cobra.Command, _ []string, _ string) ([]string, cobra.ShellCompDirective) {
	return nil, cobra.ShellCompDirectiveFilterDirs
}

func configKeyCandidates(sess *completionSession) []completionCandidate {
	cfg, _ := sess.config()
	specs := configSetSpecs()
	includeReadOnly := sess.cmd.Name() == "get"
	candidates := make([]completionCandidate, 0, len(specs)+16)
	for _, spec := range specs {
		if spec.readOnly && !includeReadOnly {
			continue
		}
		candidates = append(candidates, completionCandidate{
			value: spec.key,
			desc:  configKeyDescription(spec.key),
		})
	}

	if len(cfg.Providers) > 0 {
		providerIDs := slices.Sorted(maps.Keys(cfg.Providers))
		provFields := providerConfigFieldSpecs()
		for _, id := range providerIDs {
			for _, pf := range provFields {
				if pf.readOnly && !includeReadOnly {
					continue
				}
				candidates = append(candidates, completionCandidate{
					value: fmt.Sprintf("providers.%s.%s", id, pf.field),
					desc:  fmt.Sprintf("Provider %s %s", id, strings.ReplaceAll(pf.field, "_", " ")),
				})
			}
		}
	}
	return candidates
}

func configKeyDescription(key string) string {
	switch key {
	case "defaults.provider":
		return "Default provider instance ID"
	case "defaults.model":
		return "Default model ID"
	case "defaults.fallback_provider":
		return "Fallback provider instance ID"
	case "defaults.fallback_model":
		return "Fallback model ID"
	case "defaults.effort":
		return "Default reasoning effort level"
	case "defaults.fast_mode":
		return "Enable fast mode by default"
	case "defaults.follow_up_behavior":
		return "Follow-up message behavior (steer or queue)"
	case "defaults.runtime_mode":
		return "Default permissions / runtime mode"
	case "defaults.interaction_mode":
		return "Default interaction mode"
	case "defaults.use_worktree":
		return "Isolate new threads in a Git worktree by default"
	case "defaults.auto_checkpoint":
		return "Capture hidden-ref Git checkpoints automatically"
	case "defaults.usage_limit_retry":
		return "Retry runs after usage limit cooldown"
	case "defaults.theme":
		return "TUI color theme (auto, dark, light)"
	case "tui.leader_key":
		return "TUI leader key binding"
	case "tui.send_shortcut":
		return "TUI composer send shortcut"
	case "tui.tool_call_visibility":
		return "TUI tool call visibility mode"
	case "compaction.idle_mode":
		return "Idle context compaction mode"
	case "notifications.method":
		return "Terminal notification transport"
	case "text_generation.provider":
		return "Provider for auxiliary text generation"
	case "vcs.fetch_interval_seconds":
		return "Background Git fetch interval in seconds (0 disables)"
	case "db_path":
		return "SQLite database file path"
	default:
		return "Configuration setting"
	}
}

func completeConfigValue(sess *completionSession, key, toComplete string) ([]string, cobra.ShellCompDirective) {
	normalized := strings.ToLower(strings.TrimSpace(key))
	switch normalized {
	case "defaults.provider", "provider":
		return formatCompletionCandidates(providerCandidates(sess), toComplete), cobra.ShellCompDirectiveNoFileComp
	case "defaults.fallback_provider", "fallback_provider":
		cands := append(providerCandidates(sess), completionCandidate{value: "none", desc: "Clear fallback provider"})
		return formatCompletionCandidates(cands, toComplete), cobra.ShellCompDirectiveNoFileComp
	case "defaults.model", "model":
		var defaultProvider domain.ProviderInstanceID
		if cfg, ok := sess.config(); ok {
			defaultProvider = cfg.Defaults.Provider
		}
		return formatCompletionCandidates(modelCandidates(sess, defaultProvider), toComplete), cobra.ShellCompDirectiveNoFileComp
	case "defaults.fallback_model", "fallback_model":
		var fallbackProvider domain.ProviderInstanceID
		if cfg, ok := sess.config(); ok {
			fallbackProvider = cfg.Defaults.FallbackProvider
		}
		cands := append(modelCandidates(sess, fallbackProvider), completionCandidate{value: "none", desc: "Clear fallback model"})
		return formatCompletionCandidates(cands, toComplete), cobra.ShellCompDirectiveNoFileComp
	case "defaults.effort", "effort":
		cands := append(slices.Clone(effortCompletions), completionCandidate{value: "default", desc: "Use provider default effort"})
		return formatCompletionCandidates(cands, toComplete), cobra.ShellCompDirectiveNoFileComp
	case "defaults.runtime_mode", "runtime_mode":
		return completeRuntimeModeFlag(sess.cmd, nil, toComplete)
	case "defaults.interaction_mode", "interaction_mode":
		return completeInteractionModeFlag(sess.cmd, nil, toComplete)
	case "defaults.follow_up_behavior", "follow_up_behavior":
		return formatCompletionCandidates([]completionCandidate{
			{value: "steer", desc: "Steer the active turn with follow-up messages"},
			{value: "queue", desc: "Queue follow-up messages after the active turn"},
		}, toComplete), cobra.ShellCompDirectiveNoFileComp
	case "defaults.theme", "theme":
		return formatCompletionCandidates([]completionCandidate{
			{value: "auto", desc: "Detect terminal background automatically"},
			{value: "dark", desc: "Dark theme"},
			{value: "light", desc: "Light theme"},
		}, toComplete), cobra.ShellCompDirectiveNoFileComp
	case "tui.send_shortcut":
		return formatCompletionCandidates([]completionCandidate{
			{value: "enter", desc: "Send with Enter"},
			{value: "ctrl+enter", desc: "Send with Ctrl+Enter"},
			{value: "default", desc: "Reset to default send shortcut"},
		}, toComplete), cobra.ShellCompDirectiveNoFileComp
	case "tui.tool_call_visibility":
		return formatCompletionCandidates([]completionCandidate{
			{value: "show_all", desc: "Show all tool calls"},
			{value: "hide_successful", desc: "Hide completed tool calls"},
			{value: "hide_all", desc: "Hide all tool calls"},
			{value: "zen", desc: "Minimal zen mode"},
			{value: "default", desc: "Reset to default visibility"},
		}, toComplete), cobra.ShellCompDirectiveNoFileComp
	case "compaction.idle_mode":
		return formatCompletionCandidates([]completionCandidate{
			{value: string(config.IdleCompactionBeforeCacheExpiry), desc: "Compact before prompt cache expires"},
			{value: string(config.IdleCompactionOnReturn), desc: "Compact when returning to an idle thread"},
			{value: string(config.IdleCompactionNever), desc: "Disable idle compaction"},
		}, toComplete), cobra.ShellCompDirectiveNoFileComp
	case "notifications.method":
		return formatCompletionCandidates([]completionCandidate{
			{value: string(config.NotificationMethodAuto), desc: "Auto-detect terminal notification escape sequence"},
			{value: string(config.NotificationMethodOSC9), desc: "Use OSC 9 notifications"},
			{value: string(config.NotificationMethodOSC777), desc: "Use OSC 777 notifications"},
			{value: string(config.NotificationMethodBEL), desc: "Use terminal bell"},
			{value: string(config.NotificationMethodOff), desc: "Disable notifications"},
		}, toComplete), cobra.ShellCompDirectiveNoFileComp
	case "text_generation.provider":
		return formatCompletionCandidates([]completionCandidate{
			{value: config.TextGenProviderOpenAI, desc: "OpenAI API"},
			{value: config.TextGenProviderAnthropic, desc: "Anthropic API"},
			{value: config.TextGenProviderOpenRouter, desc: "OpenRouter API"},
			{value: config.TextGenProviderOllama, desc: "Local Ollama server"},
			{value: config.TextGenProviderOpenAICompatible, desc: "OpenAI-compatible endpoint"},
		}, toComplete), cobra.ShellCompDirectiveNoFileComp
	case "defaults.fast_mode", "fast_mode",
		"defaults.use_worktree", "use_worktree",
		"defaults.auto_checkpoint", "auto_checkpoint",
		"defaults.usage_limit_retry", "usage_limit_retry",
		"settlement.settle_on_pull_request_terminal",
		"settlement.keep_threads_with_pull_requests",
		"notifications.enabled",
		"notifications.only_when_unfocused",
		"notifications.tmux_passthrough",
		"notifications.on_complete",
		"notifications.on_failure",
		"notifications.on_prompt",
		"server.tailscale_serve",
		"diagnostics.keep_awake",
		"mcp.allow_local_webhooks":
		return formatCompletionCandidates(boolCompletions, toComplete), cobra.ShellCompDirectiveNoFileComp
	case "vcs.fetch_interval_seconds":
		return formatCompletionCandidates([]completionCandidate{
			{value: "0", desc: "Disable background remote fetch"},
			{value: "30", desc: "Fetch every 30 seconds"},
			{value: "60", desc: "Default (fetch every 60 seconds)"},
			{value: "300", desc: "Fetch every 5 minutes"},
		}, toComplete), cobra.ShellCompDirectiveNoFileComp
	case "db_path", "server.tls_cert_file", "server.tls_key_file":
		return nil, cobra.ShellCompDirectiveDefault
	}

	if rest, ok := strings.CutPrefix(key, "providers."); ok {
		parts := strings.SplitN(rest, ".", 2)
		if len(parts) == 2 && strings.TrimSpace(parts[0]) != "" {
			id := domain.ProviderInstanceID(strings.TrimSpace(parts[0]))
			field := strings.ToLower(strings.TrimSpace(parts[1]))
			switch field {
			case "enabled":
				return formatCompletionCandidates(boolCompletions, toComplete), cobra.ShellCompDirectiveNoFileComp
			case "default_model":
				return formatCompletionCandidates(modelCandidates(sess, id), toComplete), cobra.ShellCompDirectiveNoFileComp
			case "workdir":
				return nil, cobra.ShellCompDirectiveFilterDirs
			}
		}
	}

	return nil, cobra.ShellCompDirectiveNoFileComp
}

func (s *rootState) completeConfigGetArgs(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	sess := s.newCompletionSession(cmd)
	defer sess.close()
	return formatCompletionCandidates(configKeyCandidates(sess), toComplete), cobra.ShellCompDirectiveNoFileComp
}

func (s *rootState) completeConfigSetArgs(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	sess := s.newCompletionSession(cmd)
	defer sess.close()
	switch len(args) {
	case 0:
		return formatCompletionCandidates(configKeyCandidates(sess), toComplete), cobra.ShellCompDirectiveNoFileComp
	case 1:
		return completeConfigValue(sess, args[0], toComplete)
	default:
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
}
