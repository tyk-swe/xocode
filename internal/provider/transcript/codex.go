package transcript

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type codexEnvelope struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

type codexSessionMeta struct {
	ID        string `json:"id"`
	Timestamp string `json:"timestamp"`
	Cwd       string `json:"cwd"`
}

type codexTurnContext struct {
	Cwd   string `json:"cwd"`
	Model string `json:"model"`
}

type codexResponseItem struct {
	ID      string             `json:"id"`
	Type    string             `json:"type"`
	Role    string             `json:"role"`
	Content []codexContentPart `json:"content"`
}

type codexContentPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type codexEventMsg struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

func parseCodexTranscript(
	ctx context.Context,
	path string,
	modTime time.Time,
	maxBytes int64,
	maxLineBytes int,
	includeMessages bool,
) (parsedTranscript, bool) {
	res := parsedTranscript{
		UpdatedAt: modTime.UTC(),
	}
	var (
		firstPrompt   string
		fallbackMsgs  []provider.ImportedMessage
		hasResponseMs bool
	)
	bytesRead, err := readJSONLLines(ctx, path, maxBytes, maxLineBytes, func(line []byte) bool {
		var env codexEnvelope
		if uerr := json.Unmarshal(line, &env); uerr != nil {
			return true
		}
		ts := parseTimestamp(env.Timestamp, modTime)
		if !ts.IsZero() && ts.After(res.UpdatedAt) {
			res.UpdatedAt = ts
		}
		switch env.Type {
		case "session_meta":
			var meta codexSessionMeta
			if json.Unmarshal(env.Payload, &meta) == nil {
				if meta.ID != "" && res.SessionID == "" {
					res.SessionID = strings.TrimSpace(meta.ID)
				}
				if meta.Cwd != "" && res.Cwd == "" {
					res.Cwd = strings.TrimSpace(meta.Cwd)
				}
			}
		case "turn_context":
			var tc codexTurnContext
			if json.Unmarshal(env.Payload, &tc) == nil {
				if tc.Cwd != "" && res.Cwd == "" {
					res.Cwd = strings.TrimSpace(tc.Cwd)
				}
				if tc.Model != "" && res.Model == "" {
					res.Model = strings.TrimSpace(tc.Model)
				}
			}
		case "response_item":
			var item codexResponseItem
			if json.Unmarshal(env.Payload, &item) != nil || item.Type != "message" {
				return true
			}
			role := parseCodexRole(item.Role)
			if role == "" {
				return true
			}
			text := extractCodexContentText(item.Content)
			if text == "" || isCodexBoilerplate(text) {
				return true
			}
			hasResponseMs = true
			if role == domain.MessageRoleUser && firstPrompt == "" {
				firstPrompt = normalizeTitle(text)
			}
			if includeMessages {
				res.Messages = append(res.Messages, provider.ImportedMessage{
					ExternalID: strings.TrimSpace(item.ID),
					Role:       role,
					Text:       text,
					Timestamp:  ts,
				})
			}
		case "event_msg":
			var ev codexEventMsg
			if json.Unmarshal(env.Payload, &ev) != nil {
				return true
			}
			text := strings.TrimSpace(ev.Message)
			if text == "" || isCodexBoilerplate(text) {
				return true
			}
			var role domain.MessageRole
			switch ev.Type {
			case "user_message":
				role = domain.MessageRoleUser
				if firstPrompt == "" {
					firstPrompt = normalizeTitle(text)
				}
			case "agent_message":
				role = domain.MessageRoleAssistant
			default:
				return true
			}
			if includeMessages {
				fallbackMsgs = append(fallbackMsgs, provider.ImportedMessage{
					Role:      role,
					Text:      text,
					Timestamp: ts,
				})
			}
		}
		return true
	})
	res.BytesRead = bytesRead
	if err != nil && res.SessionID == "" && len(res.Messages) == 0 && len(fallbackMsgs) == 0 {
		return res, false
	}
	if includeMessages && !hasResponseMs && len(fallbackMsgs) > 0 {
		res.Messages = fallbackMsgs
	}
	if res.SessionID == "" {
		res.SessionID = strings.TrimSuffix(filepath.Base(path), ".jsonl")
	}
	res.Title = firstPrompt
	if res.Cwd == "" && res.Title == "" && len(res.Messages) == 0 {
		return res, false
	}
	return res, true
}

func parseCodexRole(raw string) domain.MessageRole {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "user":
		return domain.MessageRoleUser
	case "assistant":
		return domain.MessageRoleAssistant
	default:
		return ""
	}
}

func extractCodexContentText(parts []codexContentPart) string {
	var out []string
	for _, p := range parts {
		switch p.Type {
		case "input_text", "output_text", "text", "":
			if t := strings.TrimSpace(p.Text); t != "" {
				out = append(out, t)
			}
		}
	}
	return strings.TrimSpace(strings.Join(out, "\n\n"))
}

func isCodexBoilerplate(text string) bool {
	trimmed := strings.TrimSpace(text)
	return strings.HasPrefix(trimmed, "<environment_context>") ||
		strings.HasPrefix(trimmed, "<INSTRUCTIONS>") ||
		strings.HasPrefix(trimmed, "<permissions instructions>") ||
		strings.HasPrefix(trimmed, "<collaboration_mode>") ||
		strings.HasPrefix(trimmed, "# AGENTS.md instructions")
}
