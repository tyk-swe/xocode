package transcript

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type claudeRecord struct {
	Type        string          `json:"type"`
	SessionID   string          `json:"sessionId"`
	UUID        string          `json:"uuid"`
	Cwd         string          `json:"cwd"`
	Timestamp   string          `json:"timestamp"`
	Summary     string          `json:"summary"`
	CustomTitle string          `json:"customTitle"`
	IsSidechain bool            `json:"isSidechain"`
	IsMeta      bool            `json:"isMeta"`
	Message     *claudeMessage  `json:"message"`
	Raw         json.RawMessage `json:"-"`
}

type claudeMessage struct {
	Role    string          `json:"role"`
	Model   string          `json:"model"`
	Content json.RawMessage `json:"content"`
}

type claudeContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func ParseClaude(ctx context.Context, r io.Reader, budget Budget) (provider.NativeSessionTranscript, error) {
	b := budget.normalized()
	parsed, ok := parseClaudeRecords(ctx, r, "", time.Time{}, b.MaxImportBytes, b.MaxLineBytes, true)
	if !ok || len(parsed.Messages) == 0 {
		return provider.NativeSessionTranscript{}, errors.New("claude code transcript contains no user or assistant text messages")
	}
	return provider.NativeSessionTranscript{
		SessionID:   parsed.SessionID,
		Cwd:         parsed.Cwd,
		Title:       parsed.Title,
		Model:       parsed.Model,
		Fingerprint: computeFingerprint(parsed.SessionID, parsed.Messages),
		Messages:    parsed.Messages,
	}, nil
}

func parseClaudeTranscript(
	ctx context.Context,
	path string,
	modTime time.Time,
	maxBytes int64,
	maxLineBytes int,
	includeMessages bool,
) (parsedTranscript, bool) {
	f, err := os.Open(path)
	if err != nil {
		return parsedTranscript{}, false
	}
	defer func() { _ = f.Close() }()
	return parseClaudeRecords(ctx, f, strings.TrimSuffix(filepath.Base(path), ".jsonl"), modTime, maxBytes, maxLineBytes, includeMessages)
}

func parseClaudeRecords(
	ctx context.Context,
	r io.Reader,
	fallbackSessionID string,
	modTime time.Time,
	maxBytes int64,
	maxLineBytes int,
	includeMessages bool,
) (parsedTranscript, bool) {
	res := parsedTranscript{
		UpdatedAt: modTime.UTC(),
	}
	var (
		summaryTitle string
		firstPrompt  string
	)
	bytesRead, err := scanJSONLLines(ctx, r, maxBytes, maxLineBytes, func(line []byte) bool {
		var rec claudeRecord
		if uerr := json.Unmarshal(line, &rec); uerr != nil {
			return true
		}
		if rec.SessionID != "" && res.SessionID == "" {
			res.SessionID = strings.TrimSpace(rec.SessionID)
		}
		if rec.Cwd != "" && res.Cwd == "" {
			res.Cwd = strings.TrimSpace(rec.Cwd)
		}
		if ts := parseTimestamp(rec.Timestamp, time.Time{}); !ts.IsZero() && ts.After(res.UpdatedAt) {
			res.UpdatedAt = ts
		}
		if rec.Type == "summary" && strings.TrimSpace(rec.Summary) != "" {
			summaryTitle = normalizeTitle(rec.Summary)
			return true
		}
		if strings.TrimSpace(rec.CustomTitle) != "" {
			summaryTitle = normalizeTitle(rec.CustomTitle)
		}
		if rec.IsSidechain || rec.IsMeta || rec.Message == nil {
			return true
		}

		role := parseClaudeRole(rec.Type, rec.Message.Role)
		if role == "" {
			return true
		}
		if role == domain.MessageRoleAssistant && res.Model == "" && strings.TrimSpace(rec.Message.Model) != "" {
			res.Model = strings.TrimSpace(rec.Message.Model)
		}
		text := extractClaudeContentText(rec.Message.Content)
		if text == "" || isClaudeBoilerplate(text) {
			return true
		}
		if role == domain.MessageRoleUser && firstPrompt == "" {
			firstPrompt = normalizeTitle(text)
		}
		if includeMessages {
			res.Messages = append(res.Messages, provider.ImportedMessage{
				ExternalID: strings.TrimSpace(rec.UUID),
				Role:       role,
				Text:       text,
				Timestamp:  parseTimestamp(rec.Timestamp, modTime),
			})
		}
		return true
	})
	res.BytesRead = bytesRead
	if err != nil && res.SessionID == "" && len(res.Messages) == 0 {
		return res, false
	}
	if res.SessionID == "" {
		res.SessionID = fallbackSessionID
	}
	if summaryTitle != "" {
		res.Title = summaryTitle
	} else {
		res.Title = firstPrompt
	}
	if res.Cwd == "" && res.Title == "" && len(res.Messages) == 0 {
		return res, false
	}
	return res, true
}

func parseClaudeRole(recordType, msgRole string) domain.MessageRole {
	r := strings.ToLower(strings.TrimSpace(msgRole))
	if r == "" {
		r = strings.ToLower(strings.TrimSpace(recordType))
	}
	switch r {
	case "user":
		return domain.MessageRoleUser
	case "assistant":
		return domain.MessageRoleAssistant
	default:
		return ""
	}
}

func extractClaudeContentText(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	if strings.HasPrefix(trimmed, "\"") {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			return strings.TrimSpace(s)
		}
		return ""
	}
	var blocks []claudeContentBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" {
			if t := strings.TrimSpace(b.Text); t != "" {
				parts = append(parts, t)
			}
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n\n"))
}

func isClaudeBoilerplate(text string) bool {
	trimmed := strings.TrimSpace(text)
	return strings.HasPrefix(trimmed, "<local-command-caveat>") ||
		strings.HasPrefix(trimmed, "<command-name>") ||
		strings.HasPrefix(trimmed, "<local-command-stdout>")
}
