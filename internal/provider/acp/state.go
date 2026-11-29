package acp

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	toolOutputMaxBytes        = 8 * 1024
	toolOutputTruncatedPrefix = "[Earlier output truncated]\n\n"
)

// ToolCallState holds merged state for a single ACP tool call across `tool_call`
// and `tool_call_update` notifications.
type ToolCallState struct {
	ToolCallID string
	Name       string
	Title      string
	Kind       string // read, edit, delete, move, search, execute, think, fetch, other
	Status     string // pending, in_progress, completed, failed, cancelled
	Command    string
	Output     string
	Locations  []ToolCallLocation
	Diffs      []ToolCallContent
	RawInput   any
	RawOutput  any
}

// MergeToolCallUpdate merges an incoming `tool_call`, `tool_call_update`, or
// `tool_call_content_chunk` into the previously tracked state for that toolCallId.
func MergeToolCallUpdate(prev *ToolCallState, upd *SessionUpdateEnvelope) *ToolCallState {
	next := &ToolCallState{ToolCallID: upd.ToolCallID}
	if prev != nil {
		*next = *prev
		if len(prev.Locations) > 0 {
			next.Locations = append([]ToolCallLocation(nil), prev.Locations...)
		}
		if len(prev.Diffs) > 0 {
			next.Diffs = append([]ToolCallContent(nil), prev.Diffs...)
		}
	}

	if upd.Name != nil && strings.TrimSpace(*upd.Name) != "" {
		next.Name = strings.TrimSpace(*upd.Name)
	}
	if upd.Title != nil && strings.TrimSpace(*upd.Title) != "" {
		next.Title = strings.TrimSpace(*upd.Title)
	}
	if upd.Kind != nil && strings.TrimSpace(*upd.Kind) != "" {
		next.Kind = strings.TrimSpace(*upd.Kind)
	}
	if upd.Status != nil && strings.TrimSpace(*upd.Status) != "" {
		next.Status = NormalizeToolStatus(*upd.Status)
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

// NormalizeToolStatus maps ACP tool call statuses into canonical forms.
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

// IsTerminalToolStatus reports whether a tool call status is finished.
func IsTerminalToolStatus(status string) bool {
	switch NormalizeToolStatus(status) {
	case "completed", "failed", "cancelled":
		return true
	default:
		return false
	}
}

// ExtractToolCommand extracts a command string from rawInput or an execute tool's title.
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
	for _, loc := range existing {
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
	for _, loc := range incoming {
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
	return out
}

// BoundToolOutput keeps the UTF-8-valid tail of cumulative tool output bounded at toolOutputMaxBytes.
func BoundToolOutput(text string) string {
	if len(text) <= toolOutputMaxBytes {
		return text
	}
	if strings.HasPrefix(text, toolOutputTruncatedPrefix) && len(text) <= toolOutputMaxBytes+len(toolOutputTruncatedPrefix) {
		return text
	}
	tail := text[len(text)-toolOutputMaxBytes:]
	// Advance past any partial leading UTF-8 rune bytes.
	for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
		tail = tail[1:]
	}
	return toolOutputTruncatedPrefix + tail
}

// FormatPermissionSummary produces a concise human-readable description of a permission request.
func FormatPermissionSummary(req RequestPermissionRequest) string {
	if req.ToolCall.Title != nil && strings.TrimSpace(*req.ToolCall.Title) != "" {
		return strings.TrimSpace(*req.ToolCall.Title)
	}
	if strings.TrimSpace(req.Title) != "" {
		return strings.TrimSpace(req.Title)
	}
	if req.ToolCall.Kind != nil && strings.TrimSpace(*req.ToolCall.Kind) != "" {
		return fmt.Sprintf("Allow %s tool call (%s)", *req.ToolCall.Kind, req.ToolCall.ToolCallID)
	}
	return fmt.Sprintf("Allow tool call %s", req.ToolCall.ToolCallID)
}

// ResolvePermissionDecision converts a chosen native optionID or decline intent
// into a strict ACP RequestPermissionResponse.
//   - Native optionIDs are passed through unchanged when matching one of req.Options.
//   - If declined with no matching native reject option, returns `cancelled` so every
//     permission request can always be declined.
func ResolvePermissionDecision(req RequestPermissionRequest, optionID string, declined bool) RequestPermissionResponse {
	if !declined && optionID != "" {
		for _, opt := range req.Options {
			if opt.OptionID == optionID {
				return SelectedPermissionResponse(opt.OptionID)
			}
		}
	}
	if declined {
		// If the caller explicitly chose a native reject option ID, pass it through unchanged.
		if optionID != "" {
			for _, opt := range req.Options {
				if opt.OptionID == optionID && (opt.Kind == PermissionRejectOnce || opt.Kind == PermissionRejectAlways) {
					return SelectedPermissionResponse(opt.OptionID)
				}
			}
		}
		// Otherwise prefer a native reject_once option if offered; else cancelled.
		for _, opt := range req.Options {
			if opt.Kind == PermissionRejectOnce {
				return SelectedPermissionResponse(opt.OptionID)
			}
		}
		return CancelledPermissionResponse()
	}
	// If non-declined without a valid option ID, never fabricate an approval; cancel honestly.
	return CancelledPermissionResponse()
}
