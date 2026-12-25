package provider

import (
	"encoding/json"
	"strings"
	"sync"

	"github.com/tyk-swe/xocode/internal/domain"
)

const (
	ToolServerName       = "xo-code"
	ToolDirectServerName = "xo-code-direct"
	ToolExposureHeader   = "xo-tool-exposure"
	ToolExposureEnv      = "XO_TOOL_EXPOSURE"
	ToolServerURLEnv     = "XOCODE_MCP_URL"
	ToolServerTokenEnv   = "XOCODE_MCP_TOKEN"
	ACPMCPBinEnv         = "XOCODE_ACP_MCP_BIN"
	ToolConfigPattern    = "mcp-*.json"

	maxCachedToolOutputs = 64
	maxCachedOutputBytes = 8 * 1024
)

type cachedToolOutput struct {
	toolName string
	argsKey  string
	output   string
}

type ToolOutputCache struct {
	mu      sync.Mutex
	entries []cachedToolOutput
}

func NewToolOutputCache() *ToolOutputCache {
	return &ToolOutputCache{}
}

func (c *ToolOutputCache) Record(toolName string, rawArgs json.RawMessage, output string) {
	if c == nil {
		return
	}
	name := normalizeMCPToolName(toolName)
	text := strings.TrimSpace(output)
	if name == "" || text == "" {
		return
	}
	if len(text) > maxCachedOutputBytes {
		text = text[:maxCachedOutputBytes]
	}
	entry := cachedToolOutput{
		toolName: name,
		argsKey:  canonicalJSONKey(rawArgs),
		output:   text,
	}
	c.mu.Lock()
	if len(c.entries) >= maxCachedToolOutputs {
		copy(c.entries, c.entries[1:])
		c.entries[len(c.entries)-1] = entry
	} else {
		c.entries = append(c.entries, entry)
	}
	c.mu.Unlock()
}

func prepareToolLookup(toolName string, rawInput any) (string, string, bool) {
	name := normalizeMCPToolName(toolName)
	if name == "" {
		return "", "", false
	}
	if rawInput == nil {
		return name, "", false
	}
	encoded, err := json.Marshal(rawInput)
	if err != nil {
		return name, "", false
	}
	key := canonicalJSONKey(encoded)
	if key == "" || key == "null" {
		return name, "", false
	}
	return name, key, true
}

func (c *ToolOutputCache) matchingIndicesLocked(name, wantArgs string, hasArgs bool) []int {
	var matches []int
	for i := range c.entries {
		if c.entries[i].toolName != name {
			continue
		}
		if hasArgs && c.entries[i].argsKey != wantArgs {
			continue
		}
		matches = append(matches, i)
	}
	return matches
}

func (c *ToolOutputCache) Consume(toolName string, rawInput any, observedOutput string) {
	if c == nil {
		return
	}
	name, wantArgs, hasArgs := prepareToolLookup(toolName, rawInput)
	if name == "" {
		return
	}
	wantOut := strings.TrimSpace(observedOutput)
	if len(wantOut) > maxCachedOutputBytes {
		wantOut = wantOut[:maxCachedOutputBytes]
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	matches := c.matchingIndicesLocked(name, wantArgs, hasArgs)
	if len(matches) == 0 {
		return
	}
	if wantOut != "" {
		for _, idx := range matches {
			if c.entries[idx].output == wantOut {
				c.entries = append(c.entries[:idx], c.entries[idx+1:]...)
				return
			}
		}
	}
	if len(matches) == 1 {
		idx := matches[0]
		c.entries = append(c.entries[:idx], c.entries[idx+1:]...)
	}
}

func (c *ToolOutputCache) Take(toolName string, rawInput any) (string, bool) {
	if c == nil {
		return "", false
	}
	name, wantArgs, hasArgs := prepareToolLookup(toolName, rawInput)
	if name == "" {
		return "", false
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	matches := c.matchingIndicesLocked(name, wantArgs, hasArgs)
	if len(matches) == 0 {
		return "", false
	}
	if len(matches) == 1 {
		idx := matches[0]
		out := c.entries[idx].output
		c.entries = append(c.entries[:idx], c.entries[idx+1:]...)
		return out, true
	}
	firstOut := c.entries[matches[0]].output
	allSame := true
	for _, idx := range matches[1:] {
		if c.entries[idx].output != firstOut {
			allSame = false
			break
		}
	}
	if allSame {
		idx := matches[0]
		c.entries = append(c.entries[:idx], c.entries[idx+1:]...)
		return firstOut, true
	}
	for i := len(matches) - 1; i >= 0; i-- {
		idx := matches[i]
		c.entries = append(c.entries[:idx], c.entries[idx+1:]...)
	}
	return "", false
}

func normalizeMCPToolName(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return ""
	}
	if idx := strings.LastIndex(trimmed, "__"); idx >= 0 {
		trimmed = trimmed[idx+2:]
	}
	for _, sep := range []string{":", "/"} {
		if idx := strings.LastIndex(trimmed, sep); idx >= 0 {
			trimmed = trimmed[idx+1:]
		}
	}
	return strings.TrimSpace(trimmed)
}

func canonicalJSONKey(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var v any
	if err := domain.UnmarshalWithNumbers(raw, &v); err != nil {
		return ""
	}
	normalized, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(normalized)
}

type ToolServer struct {
	URL                 string
	Token               string
	Bridge              []string
	ConfigDir           string
	UserServers         []domain.ResolvedMCPServer
	DisabledSkills      []string
	ToolsFingerprint    string
	ExposureMode        string
	ForgeAvailable      bool
	IsSubagent          bool
	ProjectInstructions InstructionBundle
	CustomInstructions  string
	Outputs             *ToolOutputCache
}

func (s ToolServer) Authorization() string {
	return "Bearer " + s.Token
}
