package transcript

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type piRecord struct {
	Type      string     `json:"type"`
	ID        string     `json:"id"`
	ParentID  string     `json:"parentId"`
	Timestamp string     `json:"timestamp"`
	Cwd       string     `json:"cwd"`
	Name      string     `json:"name"`
	Provider  string     `json:"provider"`
	ModelID   string     `json:"modelId"`
	Message   *piMessage `json:"message"`
}

type piMessage struct {
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	Timestamp int64           `json:"timestamp"`
}

type piEntry struct {
	id       string
	parentID string
	msg      *provider.ImportedMessage
}

func parsePiTranscript(
	ctx context.Context,
	path string,
	modTime time.Time,
	maxBytes int64,
	maxLineBytes int,
	includeMessages bool,
) (parsedTranscript, bool) {
	res := parsedTranscript{
		SessionID: path,
		UpdatedAt: modTime.UTC(),
	}
	var (
		hasHeader   bool
		sessionName string
		firstPrompt string
		entries     []piEntry
	)
	bytesRead, err := readJSONLLines(ctx, path, maxBytes, maxLineBytes, func(line []byte) bool {
		var rec piRecord
		if uerr := json.Unmarshal(line, &rec); uerr != nil {
			return true
		}
		ts := parseTimestamp(rec.Timestamp, modTime)
		if !ts.IsZero() && ts.After(res.UpdatedAt) {
			res.UpdatedAt = ts
		}
		switch rec.Type {
		case "session":
			hasHeader = true
			if rec.ID != "" && res.AlternateID == "" {
				res.AlternateID = strings.TrimSpace(rec.ID)
			}
			if rec.Cwd != "" && res.Cwd == "" {
				res.Cwd = strings.TrimSpace(rec.Cwd)
			}
		case "session_info":
			if name := normalizeTitle(rec.Name); name != "" {
				sessionName = name
			}
		case "model_change":
			if rec.ModelID != "" {
				if rec.Provider != "" {
					res.Model = strings.TrimSpace(rec.Provider) + "/" + strings.TrimSpace(rec.ModelID)
				} else {
					res.Model = strings.TrimSpace(rec.ModelID)
				}
			}
		case "message":
			var imported *provider.ImportedMessage
			if rec.Message != nil {
				role := parsePiRole(rec.Message.Role)
				if role != "" {
					text := extractClaudeContentText(rec.Message.Content)
					if text != "" {
						if role == domain.MessageRoleUser && firstPrompt == "" {
							firstPrompt = normalizeTitle(text)
						}
						msgTS := parseEpochMillis(rec.Message.Timestamp, ts)
						if msgTS.After(res.UpdatedAt) {
							res.UpdatedAt = msgTS
						}
						if includeMessages {
							imported = &provider.ImportedMessage{
								ExternalID: strings.TrimSpace(rec.ID),
								Role:       role,
								Text:       text,
								Timestamp:  msgTS,
							}
						}
					}
				}
			}
			if includeMessages {
				entries = append(entries, piEntry{
					id:       strings.TrimSpace(rec.ID),
					parentID: strings.TrimSpace(rec.ParentID),
					msg:      imported,
				})
			}
		default:
			if includeMessages && strings.TrimSpace(rec.ID) != "" {
				entries = append(entries, piEntry{
					id:       strings.TrimSpace(rec.ID),
					parentID: strings.TrimSpace(rec.ParentID),
				})
			}
		}
		return true
	})
	res.BytesRead = bytesRead
	if err != nil && !hasHeader && len(entries) == 0 {
		return res, false
	}
	if !hasHeader && res.Cwd == "" && firstPrompt == "" && len(entries) == 0 {
		return res, false
	}
	if includeMessages && len(entries) > 0 {
		res.Messages = resolvePiActiveBranchMessages(entries)
	}
	if sessionName != "" {
		res.Title = sessionName
	} else {
		res.Title = firstPrompt
	}
	return res, true
}

func resolvePiActiveBranchMessages(entries []piEntry) []provider.ImportedMessage {
	byID := make(map[string]piEntry, len(entries))
	hasTree := false
	for _, e := range entries {
		if e.id != "" {
			byID[e.id] = e
			if e.parentID != "" {
				hasTree = true
			}
		}
	}
	if !hasTree {
		out := make([]provider.ImportedMessage, 0, len(entries))
		for _, e := range entries {
			if e.msg != nil {
				out = append(out, *e.msg)
			}
		}
		return out
	}

	leaf := entries[len(entries)-1]
	var branch []provider.ImportedMessage
	visited := make(map[string]struct{}, len(entries))
	cur := leaf
	for {
		if cur.id != "" {
			if _, seen := visited[cur.id]; seen {
				break
			}
			visited[cur.id] = struct{}{}
		}
		if cur.msg != nil {
			branch = append(branch, *cur.msg)
		}
		if cur.parentID == "" {
			break
		}
		parent, ok := byID[cur.parentID]
		if !ok {
			break
		}
		cur = parent
	}
	slices.Reverse(branch)
	return branch
}

func parsePiRole(raw string) domain.MessageRole {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "user":
		return domain.MessageRoleUser
	case "assistant":
		return domain.MessageRoleAssistant
	default:
		return ""
	}
}
