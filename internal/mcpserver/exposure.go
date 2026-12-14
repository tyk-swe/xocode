package mcpserver

import (
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	ToolSearchName      = "tool_search"
	ToolCallName        = "tool_call"
	maxSearchResults    = 10
	maxProxySchemaBytes = 8000
	maxExposureSessions = 256
)

var directTools = map[string]bool{
	"orchestrator_capabilities": true,
	"delegate_task":             true,
	"task_status":               true,
	ToolSearchName:              true,
}

var proxyDirectTools = map[string]bool{
	"orchestrator_capabilities": true,
	"delegate_task":             true,
	"task_status":               true,
	ToolSearchName:              true,
	ToolCallName:                true,
}

type SearchableTool struct {
	Name        string
	Description string
	InputSchema any
	Enabled     bool
}

type ListedTool struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	InputSchema any    `json:"inputSchema,omitempty"`
}

type exposureTracker struct {
	mu     sync.Mutex
	order  []string
	loaded map[string]map[string]bool
}

func newExposureTracker() *exposureTracker {
	return &exposureTracker{loaded: make(map[string]map[string]bool)}
}

func (e *exposureTracker) isListed(sessionID, toolName, mode string) bool {
	switch mode {
	case "deferred-proxy":
		return proxyDirectTools[toolName]
	case "deferred":
		if directTools[toolName] {
			return true
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.loaded[sessionID][toolName]
	default:
		return toolName != ToolSearchName && toolName != ToolCallName
	}
}

func (e *exposureTracker) markLoaded(sessionID string, names []string) {
	if sessionID == "" || len(names) == 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	set, ok := e.loaded[sessionID]
	if !ok {
		set = make(map[string]bool, len(names))
		e.loaded[sessionID] = set
		e.order = append(e.order, sessionID)
		for len(e.order) > maxExposureSessions {
			oldest := e.order[0]
			e.order = e.order[1:]
			delete(e.loaded, oldest)
		}
	}
	for _, name := range names {
		set[name] = true
	}
}

func (e *exposureTracker) search(sessionID, query, mode string, catalog []SearchableTool) []ListedTool {
	terms := tokenizeQuery(query)
	if slices.ContainsFunc(terms, func(t string) bool {
		return t == "remind" || t == "reminder" || t == "reminders"
	}) {
		terms = append(terms, "schedule_task")
	}
	type scored struct {
		tool  SearchableTool
		score int
	}
	var matches []scored
	for _, tool := range catalog {
		if !tool.Enabled || tool.Name == ToolSearchName || tool.Name == ToolCallName {
			continue
		}
		s := scoreTool(tool, terms)
		if s > 0 {
			matches = append(matches, scored{tool: tool, score: s})
		}
	}
	slices.SortStableFunc(matches, func(a, b scored) int {
		return b.score - a.score
	})
	if len(matches) > maxSearchResults {
		matches = matches[:maxSearchResults]
	}
	if mode == "deferred-proxy" {
		results := make([]ListedTool, 0, len(matches))
		for _, m := range matches {
			withSchema := ListedTool{Name: m.tool.Name, Description: m.tool.Description, InputSchema: m.tool.InputSchema}
			if encodedSize(append(slices.Clone(results), withSchema)) <= maxProxySchemaBytes {
				results = append(results, withSchema)
				continue
			}
			compact := ListedTool{Name: m.tool.Name, Description: m.tool.Description}
			if encodedSize(append(slices.Clone(results), compact)) <= maxProxySchemaBytes {
				results = append(results, compact)
				continue
			}
			if len(results) == 0 {
				desc := m.tool.Description
				if len(desc) > 200 {
					desc = desc[:200]
				}
				results = append(results, ListedTool{
					Name:        m.tool.Name,
					Description: desc + " (Truncated: exceeds response budget.)",
				})
			}
			break
		}
		return results
	}
	names := make([]string, 0, len(matches))
	results := make([]ListedTool, 0, len(matches))
	for _, m := range matches {
		names = append(names, m.tool.Name)
		results = append(results, ListedTool{Name: m.tool.Name, Description: m.tool.Description})
	}
	if len(names) > 0 {
		e.markLoaded(sessionID, names)
	}
	return results
}

func tokenizeQuery(query string) []string {
	lower := strings.ToLower(query)
	for _, server := range []string{provider.ToolServerName, provider.ToolDirectServerName} {
		lower = strings.ReplaceAll(lower, "mcp__"+server+"__", "")
	}
	return strings.FieldsFunc(lower, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	})
}

func scoreTool(tool SearchableTool, terms []string) int {
	name := strings.ToLower(tool.Name)
	desc := strings.ToLower(tool.Description)
	total := 0
	for _, term := range terms {
		switch {
		case term == name:
			total += 100
		case strings.Contains(name, term):
			total += 3
		case strings.Contains(desc, term):
			total += 1
		}
	}
	return total
}

func encodedSize(tools []ListedTool) int {
	b, err := json.Marshal(struct {
		Tools []ListedTool `json:"tools"`
	}{Tools: tools})
	if err != nil {
		return maxProxySchemaBytes + 1
	}
	return len(b)
}
