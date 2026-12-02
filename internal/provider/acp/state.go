package acp

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	toolOutputMaxBytes        = 8 * 1024
	toolOutputTruncatedPrefix = "[Earlier output truncated]\n\n"
)

type ToolCallState struct {
	ToolCallID string
	Name       string
	Title      string
	Kind       string
	Status     string
	Command    string
	Output     string
	Locations  []ToolCallLocation
	Diffs      []ToolCallContent
	RawInput   any
	RawOutput  any
}

func MergeToolCallUpdate(prev *ToolCallState, upd *SessionUpdateEnvelope) *ToolCallState {
	next := &ToolCallState{ToolCallID: upd.ToolCallID}
	if prev != nil {
		*next = *prev
		next.Locations = slices.Clone(prev.Locations)
		next.Diffs = slices.Clone(prev.Diffs)
	}

	if s := derefString(upd.Name); s != "" {
		next.Name = s
	}
	if s := derefString(upd.Title); s != "" {
		next.Title = s
	}
	if s := derefString(upd.Kind); s != "" {
		next.Kind = s
	}
	if s := derefString(upd.Status); s != "" {
		next.Status = NormalizeToolStatus(s)
	} else if next.Status == "" && upd.SessionUpdate == "tool_call" {
		next.Status = "pending"
	}

	if upd.RawInput != nil {
		next.RawInput = upd.RawInput
	}
	if upd.RawOutput != nil {
		next.RawOutput = upd.RawOutput
	}
	if cmd := ExtractToolCommand(next.RawInput, next.Title, next.Kind); cmd != "" {
		next.Command = cmd
	}
	if len(upd.Locations) > 0 {
		next.Locations = mergeLocations(next.Locations, upd.Locations)
	}

	if len(upd.ToolItems) > 0 {
		var textParts []string
		var diffs []ToolCallContent
		for _, item := range upd.ToolItems {
			switch item.Type {
			case "content":
				if item.Content != nil {
					if txt := item.Content.DisplayText(); txt != "" {
						textParts = append(textParts, txt)
					}
				}
			case "diff":
				diffs = append(diffs, item)
				if item.Path != "" {
					next.Locations = mergeLocations(next.Locations, []ToolCallLocation{{Path: item.Path}})
				}
			}
		}
		if len(diffs) > 0 {
			if upd.SessionUpdate == "tool_call_content_chunk" {
				next.Diffs = append(next.Diffs, diffs...)
			} else {
				next.Diffs = diffs
			}
		}
		if len(textParts) > 0 {
			joined := strings.Join(textParts, "\n")
			if upd.SessionUpdate == "tool_call_content_chunk" && next.Output != "" {
				next.Output = BoundToolOutput(next.Output + joined)
			} else {
				next.Output = BoundToolOutput(joined)
			}
		}
	}

	if next.Output == "" && next.RawOutput != nil {
		if rawText := extractRawOutputText(next.RawOutput); rawText != "" {
			next.Output = BoundToolOutput(rawText)
		}
	}
	return next
}

func NormalizeToolStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "pending":
		return "pending"
	case "in_progress", "inprogress", "running":
		return "in_progress"
	case "completed", "done", "succeeded":
		return "completed"
	case "failed", "error":
		return "failed"
	case "cancelled", "canceled":
		return "cancelled"
	default:
		return "in_progress"
	}
}

func IsTerminalToolStatus(status string) bool {
	switch NormalizeToolStatus(status) {
	case "completed", "failed", "cancelled":
		return true
	default:
		return false
	}
}

func ExtractToolCommand(rawInput any, title, kind string) string {
	if m, ok := rawInput.(map[string]any); ok {
		if cmd := stringifyCommandField(m["command"]); cmd != "" {
			return cmd
		}
		if exe, ok := m["executable"].(string); ok && strings.TrimSpace(exe) != "" {
			if args := stringifyCommandField(m["args"]); args != "" {
				return strings.TrimSpace(exe) + " " + args
			}
			return strings.TrimSpace(exe)
		}
	}
	if kind == "execute" {
		if start := strings.IndexByte(title, '`'); start >= 0 {
			rest := title[start+1:]
			if end := strings.IndexByte(rest, '`'); end > 0 {
				return strings.TrimSpace(rest[:end])
			}
		}
	}
	return ""
}

func stringifyCommandField(v any) string {
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val)
	case []any:
		parts := make([]string, 0, len(val))
		for _, item := range val {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				parts = append(parts, strings.TrimSpace(s))
			}
		}
		return strings.Join(parts, " ")
	default:
		return ""
	}
}

func extractRawOutputText(raw any) string {
	switch v := raw.(type) {
	case string:
		return v
	case map[string]any:
		for _, k := range []string{"output", "stdout", "content", "stderr"} {
			if s, ok := v[k].(string); ok && s != "" {
				return s
			}
		}
	}
	return ""
}

func mergeLocations(existing, incoming []ToolCallLocation) []ToolCallLocation {
	seen := make(map[string]struct{}, len(existing)+len(incoming))
	out := make([]ToolCallLocation, 0, len(existing)+len(incoming))
	for _, list := range [][]ToolCallLocation{existing, incoming} {
		for _, loc := range list {
			p := strings.TrimSpace(loc.Path)
			if p == "" {
				continue
			}
			if _, ok := seen[p]; ok {
				continue
			}
			seen[p] = struct{}{}
			out = append(out, ToolCallLocation{Path: p, Line: loc.Line})
		}
	}
	return out
}

func BoundToolOutput(text string) string {
	if len(text) <= toolOutputMaxBytes {
		return text
	}
	if strings.HasPrefix(text, toolOutputTruncatedPrefix) && len(text) <= toolOutputMaxBytes+len(toolOutputTruncatedPrefix) {
		return text
	}
	tail := text[len(text)-toolOutputMaxBytes:]
	for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
		tail = tail[1:]
	}
	return toolOutputTruncatedPrefix + tail
}

func FormatPermissionSummary(req RequestPermissionRequest) string {
	if s := derefString(req.ToolCall.Title); s != "" {
		return s
	}
	if s := strings.TrimSpace(req.Title); s != "" {
		return s
	}
	if s := derefString(req.ToolCall.Kind); s != "" {
		return fmt.Sprintf("Allow %s tool call (%s)", *req.ToolCall.Kind, req.ToolCall.ToolCallID)
	}
	return fmt.Sprintf("Allow tool call %s", req.ToolCall.ToolCallID)
}

func ResolvePermissionDecision(req RequestPermissionRequest, optionID string, declined bool) RequestPermissionResponse {
	if !declined && optionID != "" {
		for _, opt := range req.Options {
			if opt.OptionID == optionID {
				return SelectedPermissionResponse(opt.OptionID)
			}
		}
		return CancelledPermissionResponse()
	}
	if declined {
		if optionID != "" {
			for _, opt := range req.Options {
				if opt.OptionID == optionID && (opt.Kind == PermissionRejectOnce || opt.Kind == PermissionRejectAlways) {
					return SelectedPermissionResponse(opt.OptionID)
				}
			}
		}
		for _, opt := range req.Options {
			if opt.Kind == PermissionRejectOnce {
				return SelectedPermissionResponse(opt.OptionID)
			}
		}
	}
	return CancelledPermissionResponse()
}
