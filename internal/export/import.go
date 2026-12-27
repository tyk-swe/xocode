package export

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
)

type SourceFormat string

const (
	SourceAuto     SourceFormat = "auto"
	SourceXocode   SourceFormat = "xocode"
	SourceClaude   SourceFormat = "claude"
	SourceOpenCode SourceFormat = "opencode"
)

type ParsedSession struct {
	SourceFormat    SourceFormat
	SourceSessionID string
	Title           string
	Cwd             string
	Branch          string
	Messages        []domain.HistoricalMessage
}

func ParseSourceFormat(raw string) (SourceFormat, error) {
	switch SourceFormat(strings.ToLower(strings.TrimSpace(raw))) {
	case "", SourceAuto:
		return SourceAuto, nil
	case SourceXocode:
		return SourceXocode, nil
	case SourceClaude:
		return SourceClaude, nil
	case SourceOpenCode:
		return SourceOpenCode, nil
	default:
		return "", fmt.Errorf("unsupported import format %q (use auto, xocode, claude, or opencode)", raw)
	}
}

func ParseSession(data []byte, format SourceFormat) (ParsedSession, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return ParsedSession{}, errors.New("import payload is empty")
	}
	parsedFormat, err := ParseSourceFormat(string(format))
	if err != nil {
		return ParsedSession{}, err
	}
	if parsedFormat == SourceAuto {
		detected, err := detectSourceFormat(trimmed)
		if err != nil {
			return ParsedSession{}, err
		}
		parsedFormat = detected
	}
	switch parsedFormat {
	case SourceXocode:
		return parseXocodeSession(trimmed)
	case SourceClaude:
		return parseClaudeSession(trimmed)
	case SourceOpenCode:
		return parseOpenCodeSession(trimmed)
	default:
		return ParsedSession{}, fmt.Errorf("unsupported import format %q", parsedFormat)
	}
}

func detectSourceFormat(data []byte) (SourceFormat, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err == nil {
		if _, hasSchema := top["schemaVersion"]; hasSchema {
			if _, hasData := top["data"]; hasData {
				return SourceXocode, nil
			}
		}
		if _, hasThread := top["thread"]; hasThread {
			return SourceXocode, nil
		}
		if _, hasMessages := top["messages"]; hasMessages {
			if _, hasInfo := top["info"]; hasInfo {
				return SourceOpenCode, nil
			}
			if _, hasID := top["id"]; hasID {
				return SourceOpenCode, nil
			}
		}
		if _, hasType := top["type"]; hasType {
			if _, hasMsg := top["message"]; hasMsg {
				return SourceClaude, nil
			}
			if _, hasSummary := top["summary"]; hasSummary {
				return SourceClaude, nil
			}
		}
		return "", errors.New("unrecognized JSON session format; expected a xocode export, OpenCode session JSON, or Claude Code JSONL transcript (specify --from to override)")
	}

	if looksLikeClaudeJSONL(data) {
		return SourceClaude, nil
	}
	return "", errors.New("invalid session payload: expected valid JSON or Claude Code JSONL")
}

func looksLikeClaudeJSONL(data []byte) bool {
	scanner := newLineScanner(data)
	validObjects := 0
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(line, &obj); err != nil {
			return false
		}
		if _, hasType := obj["type"]; hasType {
			validObjects++
		}
	}
	return validObjects > 0
}

func parseXocodeSession(data []byte) (ParsedSession, error) {
	var probe struct {
		SchemaVersion int             `json:"schemaVersion"`
		Data          json.RawMessage `json:"data"`
		Thread        json.RawMessage `json:"thread"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return ParsedSession{}, fmt.Errorf("parse xocode session JSON: %w", err)
	}

	var proj domain.ThreadProjection
	switch {
	case probe.SchemaVersion > 0 || len(bytes.TrimSpace(probe.Data)) > 0:
		if probe.SchemaVersion > PortableSchemaVersion {
			return ParsedSession{}, fmt.Errorf("unsupported xocode export schemaVersion %d (max supported: %d)", probe.SchemaVersion, PortableSchemaVersion)
		}
		if len(bytes.TrimSpace(probe.Data)) == 0 {
			return ParsedSession{}, errors.New("xocode portable export envelope is missing \"data\"")
		}
		if err := json.Unmarshal(probe.Data, &proj); err != nil {
			return ParsedSession{}, fmt.Errorf("decode xocode export data: %w", err)
		}
	case len(bytes.TrimSpace(probe.Thread)) > 0:
		if err := json.Unmarshal(data, &proj); err != nil {
			return ParsedSession{}, fmt.Errorf("decode raw xocode thread projection: %w", err)
		}
	default:
		return ParsedSession{}, errors.New("xocode JSON payload must contain either a portable envelope (schemaVersion + data) or a thread projection (thread)")
	}

	messages := extractProjectionMessages(proj)
	if len(messages) == 0 {
		return ParsedSession{}, errors.New("xocode session contains no user or assistant messages")
	}

	title := strings.TrimSpace(proj.Thread.Title)
	if title == "" {
		title = deriveTitleFromMessages(messages)
	}
	return ParsedSession{
		SourceFormat:    SourceXocode,
		SourceSessionID: strings.TrimSpace(string(proj.Thread.ID)),
		Title:           title,
		Cwd:             strings.TrimSpace(proj.Thread.WorktreePath),
		Branch:          strings.TrimSpace(proj.Thread.Branch),
		Messages:        messages,
	}, nil
}

func extractProjectionMessages(proj domain.ThreadProjection) []domain.HistoricalMessage {
	var messages []domain.HistoricalMessage
	for _, h := range proj.ContextHandoffs {
		if h.History == nil {
			continue
		}
		for _, msg := range h.History.Messages {
			if msg.Role != domain.MessageRoleUser && msg.Role != domain.MessageRoleAssistant {
				continue
			}
			text := strings.TrimSpace(msg.Text)
			if text == "" {
				continue
			}
			messages = append(messages, normalizeHistoricalMessage(msg.Role, text, msg.ItemID))
		}
	}

	hidden := domain.HiddenRuns(proj.Runs)
	turnAdded := 0
	for _, item := range proj.TurnItems {
		if hidden(item.RunID) {
			continue
		}
		switch item.Type {
		case domain.TurnItemUserMessage:
			if text := strings.TrimSpace(item.Text); text != "" {
				messages = append(messages, normalizeHistoricalMessage(domain.MessageRoleUser, text, item.ID))
				turnAdded++
			}
		case domain.TurnItemAssistantMessage, domain.TurnItemSendToUser:
			if text := strings.TrimSpace(item.Text); text != "" {
				messages = append(messages, normalizeHistoricalMessage(domain.MessageRoleAssistant, text, item.ID))
				turnAdded++
			}
		}
	}

	if turnAdded == 0 {
		for _, msg := range proj.Messages {
			if hidden(msg.RunID) {
				continue
			}
			if msg.Role != domain.MessageRoleUser && msg.Role != domain.MessageRoleAssistant {
				continue
			}
			if text := strings.TrimSpace(msg.Text); text != "" {
				messages = append(messages, normalizeHistoricalMessage(msg.Role, text, domain.TurnItemID(msg.ID)))
			}
		}
	}

	return messages
}

type claudeRecord struct {
	Type      string         `json:"type"`
	SessionID string         `json:"sessionId"`
	UUID      string         `json:"uuid"`
	Cwd       string         `json:"cwd"`
	GitBranch string         `json:"gitBranch"`
	Summary   string         `json:"summary"`
	IsMeta    bool           `json:"isMeta"`
	Message   *claudeMessage `json:"message"`
}

type claudeMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

func parseClaudeSession(data []byte) (ParsedSession, error) {
	scanner := newLineScanner(data)
	var (
		sessionID string
		cwd       string
		branch    string
		summary   string
		messages  []domain.HistoricalMessage
		lineNum   int
		parsedAny bool
	)

	for scanner.Scan() {
		lineNum++
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var rec claudeRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			return ParsedSession{}, fmt.Errorf("parse Claude Code JSONL line %d: %w", lineNum, err)
		}
		parsedAny = true
		if sessionID == "" && strings.TrimSpace(rec.SessionID) != "" {
			sessionID = strings.TrimSpace(rec.SessionID)
		}
		if cwd == "" && strings.TrimSpace(rec.Cwd) != "" {
			cwd = strings.TrimSpace(rec.Cwd)
		}
		if branch == "" && strings.TrimSpace(rec.GitBranch) != "" {
			branch = strings.TrimSpace(rec.GitBranch)
		}
		if rec.Type == "summary" && strings.TrimSpace(rec.Summary) != "" {
			summary = strings.TrimSpace(rec.Summary)
			continue
		}
		if rec.IsMeta || rec.Message == nil {
			continue
		}
		roleStr := strings.ToLower(strings.TrimSpace(cmp.Or(rec.Message.Role, rec.Type)))
		var role domain.MessageRole
		switch roleStr {
		case "user":
			role = domain.MessageRoleUser
		case "assistant":
			role = domain.MessageRoleAssistant
		default:
			continue
		}
		text := extractClaudeContentText(rec.Message.Content)
		if text == "" {
			continue
		}
		messages = append(messages, normalizeHistoricalMessage(role, text, domain.TurnItemID(strings.TrimSpace(rec.UUID))))
	}
	if err := scanner.Err(); err != nil {
		return ParsedSession{}, fmt.Errorf("read Claude Code JSONL: %w", err)
	}
	if !parsedAny || len(messages) == 0 {
		return ParsedSession{}, errors.New("Claude Code transcript contains no user or assistant text messages (expected JSONL entries with type \"user\"/\"assistant\" and message.content)")
	}

	title := summary
	if title == "" {
		title = deriveTitleFromMessages(messages)
	}
	return ParsedSession{
		SourceFormat:    SourceClaude,
		SourceSessionID: sessionID,
		Title:           title,
		Cwd:             cwd,
		Branch:          branch,
		Messages:        messages,
	}, nil
}

func extractClaudeContentText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var direct string
	if err := json.Unmarshal(trimmed, &direct); err == nil {
		return strings.TrimSpace(direct)
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(trimmed, &blocks); err != nil {
		return ""
	}
	var parts []string
	for _, block := range blocks {
		if block.Type != "" && block.Type != "text" {
			continue
		}
		if text := strings.TrimSpace(block.Text); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n")
}

type openCodeSession struct {
	ID        string            `json:"id"`
	Title     string            `json:"title"`
	Directory string            `json:"directory"`
	Info      *openCodeInfo     `json:"info"`
	Messages  []openCodeMessage `json:"messages"`
}

type openCodeInfo struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Directory string `json:"directory"`
}

type openCodeMessage struct {
	ID      string           `json:"id"`
	Role    string           `json:"role"`
	Content json.RawMessage  `json:"content"`
	Info    *openCodeMsgInfo `json:"info"`
	Parts   []openCodePart   `json:"parts"`
}

type openCodeMsgInfo struct {
	ID   string `json:"id"`
	Role string `json:"role"`
}

type openCodePart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func parseOpenCodeSession(data []byte) (ParsedSession, error) {
	var raw openCodeSession
	if err := json.Unmarshal(data, &raw); err != nil {
		return ParsedSession{}, fmt.Errorf("parse OpenCode session JSON: %w", err)
	}
	if raw.Info == nil && len(raw.Messages) == 0 {
		return ParsedSession{}, errors.New("OpenCode session JSON must contain \"info\" or \"messages\"")
	}

	var sessionID, title, cwd string
	if raw.Info != nil {
		sessionID = strings.TrimSpace(raw.Info.ID)
		title = strings.TrimSpace(raw.Info.Title)
		cwd = strings.TrimSpace(raw.Info.Directory)
	}
	sessionID = cmp.Or(sessionID, strings.TrimSpace(raw.ID))
	title = cmp.Or(title, strings.TrimSpace(raw.Title))
	cwd = cmp.Or(cwd, strings.TrimSpace(raw.Directory))

	var messages []domain.HistoricalMessage
	for _, msg := range raw.Messages {
		roleStr := strings.TrimSpace(msg.Role)
		msgID := strings.TrimSpace(msg.ID)
		if msg.Info != nil {
			roleStr = cmp.Or(strings.TrimSpace(msg.Info.Role), roleStr)
			msgID = cmp.Or(strings.TrimSpace(msg.Info.ID), msgID)
		}
		var role domain.MessageRole
		switch strings.ToLower(roleStr) {
		case "user":
			role = domain.MessageRoleUser
		case "assistant":
			role = domain.MessageRoleAssistant
		default:
			continue
		}

		var parts []string
		for _, part := range msg.Parts {
			if part.Type != "" && part.Type != "text" {
				continue
			}
			if text := strings.TrimSpace(part.Text); text != "" {
				parts = append(parts, text)
			}
		}
		text := strings.Join(parts, "\n")
		if text == "" {
			text = extractClaudeContentText(msg.Content)
		}
		if text == "" {
			continue
		}
		messages = append(messages, normalizeHistoricalMessage(role, text, domain.TurnItemID(msgID)))
	}

	if len(messages) == 0 {
		return ParsedSession{}, errors.New("OpenCode session contains no user or assistant text messages")
	}
	if title == "" {
		title = deriveTitleFromMessages(messages)
	}
	return ParsedSession{
		SourceFormat:    SourceOpenCode,
		SourceSessionID: sessionID,
		Title:           title,
		Cwd:             cwd,
		Messages:        messages,
	}, nil
}

func normalizeHistoricalMessage(role domain.MessageRole, text string, itemID domain.TurnItemID) domain.HistoricalMessage {
	kind := domain.TurnItemUserMessage
	if role == domain.MessageRoleAssistant {
		kind = domain.TurnItemAssistantMessage
	}
	return domain.HistoricalMessage{
		Role:   role,
		Text:   text,
		ItemID: itemID,
		Status: domain.TurnItemStatusCompleted,
		Kind:   kind,
	}
}

func deriveTitleFromMessages(messages []domain.HistoricalMessage) string {
	for _, msg := range messages {
		if msg.Role != domain.MessageRoleUser {
			continue
		}
		line := strings.TrimSpace(firstNonEmptyLine(msg.Text))
		if line == "" {
			continue
		}
		runes := []rune(line)
		if len(runes) > 72 {
			return strings.TrimSpace(string(runes[:72])) + "..."
		}
		return line
	}
	return "Imported Session"
}

func firstNonEmptyLine(text string) string {
	for line := range strings.SplitSeq(text, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func newLineScanner(data []byte) *bufio.Scanner {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), MaxImportBytes)
	return scanner
}
