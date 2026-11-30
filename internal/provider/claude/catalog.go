package claude

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"runtime"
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
			label = strings.ToUpper(id[:1]) + id[1:]
		}
		isDef := id == defaultLevel
		if isDef {
			hasDefault = true
		}
		choices = append(choices, provider.ModelOptionChoice{
			ID:        id,
			Label:     label,
			IsDefault: isDef,
		})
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
	return provider.ModelOptionDescriptor{
		ID:          "fastMode",
		Label:       "Fast Mode",
		Kind:        provider.ModelOptionBoolean,
		Role:        "speed",
		DefaultBool: false,
	}
}

func claudeUltracodeOption() provider.ModelOptionDescriptor {
	return provider.ModelOptionDescriptor{
		ID:          "ultracode",
		Label:       "Ultracode",
		Kind:        provider.ModelOptionBoolean,
		DefaultBool: false,
	}
}

func claudeThinkingOption() provider.ModelOptionDescriptor {
	return provider.ModelOptionDescriptor{
		ID:          "thinking",
		Label:       "Extended Thinking",
		Kind:        provider.ModelOptionBoolean,
		Role:        "reasoning",
		DefaultBool: true,
	}
}

// CuratedModels returns the static Claude fallback catalog.
// Source: Anthropic docs (platform.claude.com) and claude CLI v2.1.332 initialize, verified 2026-11-29.
func CuratedModels() []provider.ModelInfo {
	fullEfforts := []string{"low", "medium", "high", "xhigh", "max", "ultrathink"}
	legacySonnetEfforts := []string{"low", "medium", "high", "max", "ultrathink"}

	return []provider.ModelInfo{
		{
			ID:                "claude-opus-5-5",
			DisplayName:       "Claude Opus 5.5",
			Description:       "Most capable model for complex coding and reasoning",
			Aliases:           []string{"opus", "opus-5.5", "claude-opus-5.5"},
			ContextWindow:     1000000,
			IsDefault:         true,
			SupportsReasoning: true,
			SupportsPlanMode:  true,
			Options: []provider.ModelOptionDescriptor{
				buildClaudeEffortOption(fullEfforts, "medium"),
				claudeFastModeOption(),
				claudeUltracodeOption(),
			},
		},
		{
			ID:                "claude-sonnet-5-5",
			DisplayName:       "Claude Sonnet 5.5",
			Description:       "Balanced speed and intelligence for everyday coding",
			Aliases:           []string{"sonnet", "sonnet-5.5", "claude-sonnet-5.5"},
			ContextWindow:     1000000,
			SupportsReasoning: true,
			SupportsPlanMode:  true,
			Options: []provider.ModelOptionDescriptor{
				buildClaudeEffortOption(fullEfforts, "high"),
				claudeFastModeOption(),
				claudeUltracodeOption(),
			},
		},
		{
			ID:                "claude-fable-5-2",
			DisplayName:       "Claude Fable 5.2",
			Description:       "Frontier model for architecture and deep synthesis",
			Aliases:           []string{"fable", "fable-5.2", "claude-fable-5.2"},
			ContextWindow:     1000000,
			SupportsReasoning: true,
			SupportsPlanMode:  true,
			Options: []provider.ModelOptionDescriptor{
				buildClaudeEffortOption(fullEfforts, "high"),
				claudeFastModeOption(),
				claudeUltracodeOption(),
			},
		},
		{
			ID:                "claude-haiku-5-5",
			DisplayName:       "Claude Haiku 5.5",
			Description:       "Fastest lightweight model for quick tasks",
			Aliases:           []string{"haiku", "haiku-5.5", "claude-haiku-5.5"},
			ContextWindow:     1000000,
			SupportsReasoning: true,
			SupportsPlanMode:  true,
			Options: []provider.ModelOptionDescriptor{
				buildClaudeEffortOption(fullEfforts, "medium"),
				claudeFastModeOption(),
				claudeUltracodeOption(),
			},
		},
		{
			ID:                "claude-opus-4-8",
			DisplayName:       "Claude Opus 4.8",
			Description:       "Legacy Opus model",
			ContextWindow:     1000000,
			IsLegacy:          true,
			SupportsReasoning: true,
			SupportsPlanMode:  true,
			Options: []provider.ModelOptionDescriptor{
				buildClaudeEffortOption(fullEfforts, "medium"),
				claudeFastModeOption(),
				claudeUltracodeOption(),
			},
		},
		{
			ID:                "claude-sonnet-4-6",
			DisplayName:       "Claude Sonnet 4.6",
			Description:       "Legacy Sonnet model",
			ContextWindow:     200000,
			IsLegacy:          true,
			SupportsReasoning: true,
			SupportsPlanMode:  true,
			Options: []provider.ModelOptionDescriptor{
				buildClaudeEffortOption(legacySonnetEfforts, "high"),
			},
		},
		{
			ID:                "claude-haiku-4-5",
			DisplayName:       "Claude Haiku 4.5",
			Description:       "Legacy Haiku model",
			ContextWindow:     200000,
			IsLegacy:          true,
			SupportsReasoning: true,
			SupportsPlanMode:  true,
			Options: []provider.ModelOptionDescriptor{
				claudeThinkingOption(),
			},
		},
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

func isLegacyClaudeSlug(slug string) bool {
	s := strings.ToLower(strings.TrimSpace(slug))
	if !strings.HasPrefix(s, "claude-") {
		return false
	}
	rest := strings.TrimPrefix(s, "claude-")
	if strings.HasPrefix(rest, "2") || strings.HasPrefix(rest, "3-") || strings.HasPrefix(rest, "3.") {
		return true
	}

	parts := strings.FieldsFunc(rest, func(r rune) bool {
		return r == '-' || r == '.'
	})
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
	if major < 5 {
		return true
	}
	if major > 5 {
		return false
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
			hasUltrathink := false
			for _, lvl := range levels {
				if strings.EqualFold(strings.TrimSpace(lvl), "ultrathink") {
					hasUltrathink = true
					break
				}
			}
			if !hasUltrathink {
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
		if hasCurated {
			for _, opt := range curatedMeta.Options {
				if opt.ID == "ultracode" {
					options = append(options, claudeUltracodeOption())
					break
				}
			}
		}
		if entry.SupportsThinkingOff && len(entry.SupportedEffortLevels) == 0 {
			options = append(options, claudeThinkingOption())
		}

		supportsReasoning := len(entry.SupportedEffortLevels) > 0 ||
			entry.SupportsAdaptiveThinking ||
			(entry.SupportsEffort != nil && *entry.SupportsEffort) ||
			entry.SupportsThinkingOff

		info := provider.ModelInfo{
			ID:                id,
			DisplayName:       displayName,
			Description:       strings.TrimSpace(entry.Description),
			Aliases:           aliases,
			SupportsReasoning: supportsReasoning,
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

func hasClaudeManagedMcpConfig() bool {
	var path string
	switch runtime.GOOS {
	case "darwin":
		path = "/Library/Application Support/ClaudeCode/managed-mcp.json"
	case "windows":
		path = `C:\Program Files\ClaudeCode\managed-mcp.json`
	default:
		path = "/etc/claude-code/managed-mcp.json"
	}
	_, err := os.Stat(path)
	return err == nil
}

func buildDiscoveryCLIArgs(extraArgs []string, managedMcpConfig bool) []string {
	args := make([]string, 0, len(extraArgs)+14)
	args = append(args, extraArgs...)
	args = append(args,
		"--print",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		"--no-session-persistence",
		"--settings", `{"disableAllHooks":true}`,
	)
	if !managedMcpConfig {
		args = append(args, "--strict-mcp-config")
	}
	args = append(args, "--mcp-config", `{"mcpServers":{}}`)
	return args
}

func isolatedDiscoveryEnv(baseEnv []string) []string {
	src := prepareClaudeEnv(baseEnv, "")
	overrides := map[string]string{
		"ENABLE_CLAUDEAI_MCP_SERVERS":       "false",
		"CLAUDE_CODE_AUTO_CONNECT_IDE":      "0",
		"CLAUDE_CODE_IDE_SKIP_AUTO_INSTALL": "1",
	}
	out := make([]string, 0, len(src)+len(overrides))
	for _, entry := range src {
		key, _, hasEq := strings.Cut(entry, "=")
		if hasEq {
			if key == "FORCE_CODE_TERMINAL" {
				continue
			}
			if _, overridden := overrides[key]; overridden {
				continue
			}
		}
		out = append(out, entry)
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}

func (a *Adapter) fallbackCatalog() provider.ModelCatalog {
	models := provider.MergeModelCatalog(nil, CuratedModels(), a.cfg.Models)
	return provider.ModelCatalog{
		Models:       models,
		DefaultModel: provider.ResolveDefaultModel(models, a.cfg.DefaultModel),
		Source:       "fallback",
	}
}

func (a *Adapter) DiscoverModels(ctx context.Context) (provider.ModelCatalog, error) {
	discoverCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		discoverCtx, cancel = context.WithTimeout(ctx, discoverDefaultTimeout)
		defer cancel()
	}

	models, defaultSlug, err := discoverClaudeModelsLive(discoverCtx, a.cfg)
	if err != nil || len(models) == 0 {
		return a.fallbackCatalog(), nil
	}

	merged := provider.MergeModelCatalog(models, nil, a.cfg.Models)
	defModel := NormalizeModel(a.cfg.DefaultModel)
	if defModel == "" {
		defModel = provider.ResolveDefaultModel(merged, defaultSlug)
	}
	return provider.ModelCatalog{
		Models:       merged,
		DefaultModel: defModel,
		Source:       "live",
	}, nil
}

func discoverClaudeModelsLive(ctx context.Context, cfg Config) ([]provider.ModelInfo, string, error) {
	bin := strings.TrimSpace(cfg.Binary)
	if bin == "" {
		bin = "claude"
	}
	args := buildDiscoveryCLIArgs(cfg.ExtraArgs, hasClaudeManagedMcpConfig())

	probeDir, dirErr := os.MkdirTemp("", "xocode-claude-probe-*")
	if dirErr == nil {
		defer func() { _ = os.RemoveAll(probeDir) }()
	}

	cmd := exec.CommandContext(ctx, bin, args...)
	if probeDir != "" {
		cmd.Dir = probeDir
	}
	cmd.Env = isolatedDiscoveryEnv(prepareClaudeEnv(cfg.Env, cfg.HomePath))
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

	wait, err := provider.StartTerminatedWithParent(cmd)
	if err != nil {
		return nil, "", fmt.Errorf("spawn claude discovery: %w", err)
	}
	defer func() {
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = wait()
	}()

	const reqID = "probe_init_1"
	frameBytes, err := json.Marshal(NewControlRequestFrame(reqID, ControlRequestBody{Subtype: "initialize"}))
	if err != nil {
		return nil, "", fmt.Errorf("marshal claude initialize request: %w", err)
	}
	frameBytes = append(frameBytes, '\n')
	if _, err := stdin.Write(frameBytes); err != nil {
		return nil, "", fmt.Errorf("write claude initialize request: %w", err)
	}

	type readResult struct {
		payload json.RawMessage
		err     error
	}
	resCh := make(chan readResult, 1)
	go func() {
		reader := bufio.NewReaderSize(stdout, 64*1024)
		for {
			line, readErr := readBoundedLine(reader, MaxIncomingLineBytes)
			if len(line) > 0 {
				trimmed := bytes.TrimSpace(line)
				if len(trimmed) > 0 {
					frame, parseErr := ParseFrame(trimmed)
					if parseErr == nil && frame.ControlResponse != nil && frame.ControlResponse.Response.RequestID == reqID {
						resp := frame.ControlResponse.Response
						if resp.Subtype == "error" {
							resCh <- readResult{err: fmt.Errorf("claude initialize error: %s", resp.Error)}
							return
						}
						resCh <- readResult{payload: resp.Response}
						return
					}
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
