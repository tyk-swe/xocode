package claude

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/provider"
)

const discoverDefaultTimeout = 8 * time.Second

var claudeEffortLabels = map[string]string{
	"low":        "Low",
	"medium":     "Medium",
	"high":       "High",
	"xhigh":      "Extra High",
	"max":        "Max",
	"ultrathink": "Ultrathink",
}

func buildClaudeEffortOption(levels []string, defaultLevel string) provider.ModelOptionDescriptor {
	choices := make([]provider.ModelOptionChoice, 0, len(levels))
	hasDefault := false
	for _, level := range levels {
		id := strings.ToLower(strings.TrimSpace(level))
		if id == "" {
			continue
		}
		label := claudeEffortLabels[id]
		if label == "" {
			label = provider.CapitalizeID(id)
		}
		isDef := id == defaultLevel
		hasDefault = hasDefault || isDef
		choices = append(choices, provider.ModelOptionChoice{ID: id, Label: label, IsDefault: isDef})
	}
	if !hasDefault && len(choices) > 0 {
		choices[0].IsDefault = true
	}
	return provider.ModelOptionDescriptor{
		ID:      "effort",
		Label:   "Reasoning Effort",
		Kind:    provider.ModelOptionSelect,
		Role:    "reasoning",
		Choices: choices,
	}
}

func claudeFastModeOption() provider.ModelOptionDescriptor {
	return provider.ModelOptionDescriptor{ID: "fastMode", Label: "Fast Mode", Kind: provider.ModelOptionBoolean, Role: "speed"}
}

func claudeUltracodeOption() provider.ModelOptionDescriptor {
	return provider.ModelOptionDescriptor{ID: "ultracode", Label: "Ultracode", Kind: provider.ModelOptionBoolean}
}

func claudeThinkingOption() provider.ModelOptionDescriptor {
	return provider.ModelOptionDescriptor{ID: "thinking", Label: "Extended Thinking", Kind: provider.ModelOptionBoolean, Role: "reasoning", DefaultBool: true}
}

// Source: Anthropic docs (platform.claude.com) and claude CLI v2.1.332 initialize, verified 2026-11-29.
func CuratedModels() []provider.ModelInfo {
	fullEfforts := []string{"low", "medium", "high", "xhigh", "max", "ultrathink"}
	legacySonnetEfforts := []string{"low", "medium", "high", "max", "ultrathink"}
	fullOpts := func(def string) []provider.ModelOptionDescriptor {
		return []provider.ModelOptionDescriptor{buildClaudeEffortOption(fullEfforts, def), claudeFastModeOption(), claudeUltracodeOption()}
	}
	entry := func(id, name, desc string, aliases []string, ctxWin int, isDef, isLegacy bool, opts []provider.ModelOptionDescriptor) provider.ModelInfo {
		return provider.ModelInfo{
			ID:                id,
			DisplayName:       name,
			Description:       desc,
			Aliases:           aliases,
			ContextWindow:     ctxWin,
			IsDefault:         isDef,
			IsLegacy:          isLegacy,
			SupportsReasoning: true,
			SupportsPlanMode:  true,
			Options:           opts,
		}
	}

	return []provider.ModelInfo{
		entry("claude-opus-5-5", "Claude Opus 5.5", "Most capable model for complex coding and reasoning", []string{"opus", "opus-5.5", "claude-opus-5.5"}, 1000000, true, false, fullOpts("medium")),
		entry("claude-sonnet-5-5", "Claude Sonnet 5.5", "Balanced speed and intelligence for everyday coding", []string{"sonnet", "sonnet-5.5", "claude-sonnet-5.5"}, 1000000, false, false, fullOpts("high")),
		entry("claude-fable-5-2", "Claude Fable 5.2", "Frontier model for architecture and deep synthesis", []string{"fable", "fable-5.2", "claude-fable-5.2"}, 1000000, false, false, fullOpts("high")),
		entry("claude-haiku-5-5", "Claude Haiku 5.5", "Fastest lightweight model for quick tasks", []string{"haiku", "haiku-5.5", "claude-haiku-5.5"}, 1000000, false, false, fullOpts("medium")),
		entry("claude-opus-4-8", "Claude Opus 4.8", "Legacy Opus model", nil, 1000000, false, true, fullOpts("medium")),
		entry("claude-sonnet-4-6", "Claude Sonnet 4.6", "Legacy Sonnet model", nil, 200000, false, true, []provider.ModelOptionDescriptor{buildClaudeEffortOption(legacySonnetEfforts, "high")}),
		entry("claude-haiku-4-5", "Claude Haiku 4.5", "Legacy Haiku model", nil, 200000, false, true, []provider.ModelOptionDescriptor{claudeThinkingOption()}),
	}
}

type initializeModelEntry struct {
	Value                    string   `json:"value"`
	ResolvedModel            string   `json:"resolvedModel"`
	DisplayName              string   `json:"displayName"`
	Description              string   `json:"description"`
	SupportsEffort           *bool    `json:"supportsEffort"`
	SupportedEffortLevels    []string `json:"supportedEffortLevels"`
	SupportsAdaptiveThinking bool     `json:"supportsAdaptiveThinking"`
	SupportsFastMode         bool     `json:"supportsFastMode"`
	SupportsAutoMode         bool     `json:"supportsAutoMode"`
	SupportsThinkingOff      bool     `json:"supportsThinkingOff"`
}

type initializeResponsePayload struct {
	Models []initializeModelEntry `json:"models"`
}

func isClaudeFamilyAlias(val string) bool {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "opus", "sonnet", "haiku", "fable", "best", "opusplan":
		return true
	default:
		return false
	}
}

func isFirstPartyClaudeSlug(slug string) bool {
	s := strings.TrimSpace(slug)
	return strings.HasPrefix(s, "claude-") && !strings.Contains(s, "@")
}

func stripModelContextSuffix(slug string) string {
	trimmed := strings.TrimSpace(slug)
	if idx := strings.IndexByte(trimmed, '['); idx > 0 && strings.HasSuffix(trimmed, "]") {
		return strings.TrimSpace(trimmed[:idx])
	}
	return trimmed
}

func isLegacyClaudeSlug(slug string) bool {
	s := strings.ToLower(stripModelContextSuffix(slug))
	if !strings.HasPrefix(s, "claude-") {
		return false
	}
	rest := strings.TrimPrefix(s, "claude-")
	if strings.HasPrefix(rest, "2") || strings.HasPrefix(rest, "3-") || strings.HasPrefix(rest, "3.") {
		return true
	}

	parts := strings.FieldsFunc(rest, func(r rune) bool { return r == '-' || r == '.' })
	if len(parts) < 2 {
		return false
	}

	var minCurrentMinor int
	switch parts[0] {
	case "opus", "sonnet", "haiku":
		minCurrentMinor = 5
	case "fable":
		minCurrentMinor = 2
	default:
		return false
	}

	major, err := strconv.Atoi(parts[1])
	if err != nil {
		return false
	}
	if major != 5 {
		return major < 5
	}

	minor := 0
	if len(parts) >= 3 && len(parts[2]) <= 2 {
		if parsedMinor, err := strconv.Atoi(parts[2]); err == nil {
			minor = parsedMinor
		}
	}
	return minor < minCurrentMinor
}

func parseInitializeModels(raw json.RawMessage) ([]provider.ModelInfo, string, error) {
	var payload initializeResponsePayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, "", fmt.Errorf("decode claude initialize payload: %w", err)
	}

	curated := CuratedModels()
	curatedByID := make(map[string]provider.ModelInfo, len(curated))
	for _, m := range curated {
		curatedByID[m.ID] = m
	}

	var defaultSlug string
	discovered := make([]provider.ModelInfo, 0, len(payload.Models))

	for _, entry := range payload.Models {
		val := strings.TrimSpace(entry.Value)
		resolved := strings.TrimSpace(entry.ResolvedModel)
		if strings.EqualFold(val, "default") {
			if resolved != "" && !strings.EqualFold(resolved, "default") {
				defaultSlug = resolved
			}
			continue
		}

		id := val
		var aliases []string
		if isClaudeFamilyAlias(val) && isFirstPartyClaudeSlug(resolved) {
			id = resolved
			aliases = []string{val}
		} else if id == "" {
			id = resolved
		}
		if id == "" || strings.EqualFold(id, "default") {
			continue
		}

		curatedMeta, hasCurated := curatedByID[id]
		if !hasCurated {
			if stripped := stripModelContextSuffix(id); stripped != id {
				curatedMeta, hasCurated = curatedByID[stripped]
			}
		}
		if !hasCurated && resolved != "" {
			curatedMeta, hasCurated = curatedByID[resolved]
		}
		displayName := strings.TrimSpace(entry.DisplayName)
		if displayName == "" {
			if hasCurated {
				displayName = curatedMeta.DisplayName
			} else {
				displayName = id
			}
		}

		var options []provider.ModelOptionDescriptor
		if len(entry.SupportedEffortLevels) > 0 {
			levels := append([]string(nil), entry.SupportedEffortLevels...)
			if !slices.ContainsFunc(levels, func(lvl string) bool { return strings.EqualFold(strings.TrimSpace(lvl), "ultrathink") }) {
				levels = append(levels, "ultrathink")
			}
			defEffort := "medium"
			if hasCurated {
				for _, opt := range curatedMeta.Options {
					if opt.ID == "effort" {
						for _, ch := range opt.Choices {
							if ch.IsDefault {
								defEffort = ch.ID
								break
							}
						}
					}
				}
			}
			options = append(options, buildClaudeEffortOption(levels, defEffort))
		}
		if entry.SupportsFastMode {
			options = append(options, claudeFastModeOption())
		}
		if hasCurated && slices.ContainsFunc(curatedMeta.Options, func(opt provider.ModelOptionDescriptor) bool { return opt.ID == "ultracode" }) {
			options = append(options, claudeUltracodeOption())
		}
		if entry.SupportsThinkingOff && len(entry.SupportedEffortLevels) == 0 {
			options = append(options, claudeThinkingOption())
		}

		info := provider.ModelInfo{
			ID:                id,
			DisplayName:       displayName,
			Description:       strings.TrimSpace(entry.Description),
			Aliases:           aliases,
			SupportsReasoning: len(entry.SupportedEffortLevels) > 0 || entry.SupportsAdaptiveThinking || (entry.SupportsEffort != nil && *entry.SupportsEffort) || entry.SupportsThinkingOff,
			SupportsPlanMode:  true,
			Options:           options,
		}
		if hasCurated {
			info.ContextWindow = curatedMeta.ContextWindow
			info.IsLegacy = curatedMeta.IsLegacy
			if len(info.Aliases) == 0 && len(curatedMeta.Aliases) > 0 {
				info.Aliases = append([]string(nil), curatedMeta.Aliases...)
			}
			if info.Description == "" {
				info.Description = curatedMeta.Description
			}
		} else {
			info.IsLegacy = isLegacyClaudeSlug(id)
		}
		discovered = append(discovered, info)
	}

	if defaultSlug != "" {
		for i := range discovered {
			if discovered[i].ID == defaultSlug {
				discovered[i].IsDefault = true
				discovered[i].IsLegacy = false
				break
			}
		}
	}

	return discovered, defaultSlug, nil
}

func isolatedDiscoveryEnv(baseEnv []string) []string {
	return provider.MergeEnv(provider.EnsureBaseEnv(baseEnv), map[string]string{
		"ENABLE_CLAUDEAI_MCP_SERVERS":       "false",
		"CLAUDE_CODE_AUTO_CONNECT_IDE":      "0",
		"CLAUDE_CODE_IDE_SKIP_AUTO_INSTALL": "1",
	})
}

func (a *Adapter) fallbackCatalog() provider.ModelCatalog {
	return provider.FallbackCatalog(CuratedModels(), a.cfg.Models, a.cfg.DefaultModel)
}

func (a *Adapter) DiscoverModels(ctx context.Context) (provider.ModelCatalog, error) {
	discoverCtx, cancel := provider.WithDefaultTimeout(ctx, discoverDefaultTimeout)
	defer cancel()

	cfg := a.cfg
	if env, err := a.resolvedEnv(discoverCtx); err == nil {
		cfg.Env = env
		cfg.EnvResolver = nil
		cfg.RevealSecret = nil
	} else {
		return a.fallbackCatalog(), nil
	}
	models, defaultSlug, err := discoverClaudeModelsLive(discoverCtx, cfg)
	if err != nil || len(models) == 0 {
		return a.fallbackCatalog(), nil
	}
	return provider.LiveCatalog(models, a.cfg.Models, a.cfg.DefaultModel, defaultSlug), nil
}

func discoverClaudeModelsLive(ctx context.Context, cfg Config) ([]provider.ModelInfo, string, error) {
	bin, err := provider.ResolveExecutable(cmp.Or(strings.TrimSpace(cfg.Binary), "claude"))
	if err != nil {
		return nil, "", err
	}
	args := make([]string, 0, len(cfg.ExtraArgs)+14)
	args = append(args, cfg.ExtraArgs...)
	args = append(args,
		"--print",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		"--no-session-persistence",
		"--settings", `{"disableAllHooks":true}`,
		"--strict-mcp-config",
		"--mcp-config", `{"mcpServers":{}}`,
	)

	resolvedEnv, err := provider.ResolveEnvSlice(ctx, cfg.Env, cfg.RevealSecret)
	if err != nil {
		return nil, "", err
	}

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = isolatedDiscoveryEnv(resolvedEnv)
	provider.IsolateProcessGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, "", fmt.Errorf("claude discovery stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, "", fmt.Errorf("claude discovery stdout pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return nil, "", fmt.Errorf("spawn claude discovery: %w", err)
	}

	readDone := make(chan struct{})
	readerStarted := false
	defer func() {
		_ = stdin.Close()
		_ = stdout.Close()
		if readerStarted {
			<-readDone
		}
		waitDone := make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(waitDone)
		}()
		if !provider.WaitClosed(waitDone, 250*time.Millisecond) {
			provider.TerminateProcessGroup(cmd, waitDone)
			provider.WaitClosed(waitDone, 2*time.Second)
		}
	}()

	const reqID = "probe_init_1"
	frameBytes, err := json.Marshal(NewControlRequestFrame(reqID, ControlRequestBody{Subtype: "initialize"}))
	if err != nil {
		return nil, "", fmt.Errorf("marshal claude initialize request: %w", err)
	}
	if _, err := stdin.Write(append(frameBytes, '\n')); err != nil {
		return nil, "", fmt.Errorf("write claude initialize request: %w", err)
	}

	type readResult struct {
		payload json.RawMessage
		err     error
	}
	resCh := make(chan readResult, 1)
	readerStarted = true
	go func() {
		defer close(readDone)
		reader := bufio.NewReaderSize(stdout, 64*1024)
		for {
			line, readErr := provider.ReadBoundedLine(reader, MaxIncomingLineBytes)
			if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
				if frame, parseErr := ParseFrame(trimmed); parseErr == nil && frame.ControlResponse != nil && frame.ControlResponse.Response.RequestID == reqID {
					resp := frame.ControlResponse.Response
					if resp.Subtype == "error" {
						resCh <- readResult{err: fmt.Errorf("claude initialize error: %s", resp.Error)}
						return
					}
					resCh <- readResult{payload: resp.Response}
					return
				}
			}
			if readErr != nil {
				resCh <- readResult{err: readErr}
				return
			}
		}
	}()

	select {
	case <-ctx.Done():
		return nil, "", ctx.Err()
	case res := <-resCh:
		if res.err != nil {
			return nil, "", res.err
		}
		return parseInitializeModels(res.payload)
	}
}
