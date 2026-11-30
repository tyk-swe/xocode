package opencode

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	defaultHTTPTimeout  = 30 * time.Second
	silentStreamTimeout = 45 * time.Second
	maxMCPServerNameLen = 64
)

var nonMCPNameCharRe = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)

type HTTPClient struct {
	BaseURL    string
	Password   string
	Generation Generation
	HTTP       *http.Client
}

func NewHTTPClient(baseURL, password string, gen Generation, client *http.Client) *HTTPClient {
	if client == nil {
		client = &http.Client{Timeout: defaultHTTPTimeout}
	}
	return &HTTPClient{
		BaseURL:    strings.TrimRight(baseURL, "/"),
		Password:   password,
		Generation: gen,
		HTTP:       client,
	}
}

type HTTPError struct {
	StatusCode int
	Body       string
}

func (e *HTTPError) Error() string {
	if e.StatusCode == http.StatusUnauthorized {
		return "401 Unauthorized: the OpenCode server rejected the password"
	}
	if strings.TrimSpace(e.Body) != "" {
		return fmt.Sprintf("opencode HTTP %d: %s", e.StatusCode, strings.TrimSpace(e.Body))
	}
	return fmt.Sprintf("opencode HTTP %d", e.StatusCode)
}

func (c *HTTPClient) doJSON(ctx context.Context, method, path string, query url.Values, body any, out any) error {
	var bodyReader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(data)
	}
	u := c.BaseURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, bodyReader)
	if err != nil {
		return err
	}
	if c.Password != "" {
		req.Header.Set("Authorization", BasicAuthHeader(c.Password))
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &HTTPError{StatusCode: resp.StatusCode, Body: string(raw)}
	}
	if out == nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode %s %s: %w", method, path, err)
	}
	return nil
}

type SSEEvent struct {
	Event string
	Data  string
	ID    string
}

func (c *HTTPClient) SubscribeEvents(ctx context.Context, directory string) (<-chan SSEEvent, <-chan error, error) {
	path := "/api/event"
	var query url.Values
	if c.Generation == GenerationV1 {
		path = "/event"
		if strings.TrimSpace(directory) != "" {
			query = url.Values{"directory": {directory}}
		}
	}
	u := c.BaseURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, nil, err
	}
	if c.Password != "" {
		req.Header.Set("Authorization", BasicAuthHeader(c.Password))
	}
	req.Header.Set("Accept", "text/event-stream")

	streamHTTP := &http.Client{Transport: c.HTTP.Transport}
	resp, err := streamHTTP.Do(req)
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		return nil, nil, &HTTPError{StatusCode: resp.StatusCode, Body: string(raw)}
	}

	events := make(chan SSEEvent, 128)
	errs := make(chan error, 1)

	go func() {
		defer func() {
			_ = resp.Body.Close()
			close(events)
			close(errs)
		}()
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
		var cur SSEEvent
		var dataLines []string

		flush := func() bool {
			if len(dataLines) == 0 && cur.Event == "" {
				return true
			}
			cur.Data = strings.Join(dataLines, "\n")
			ev := cur
			cur = SSEEvent{}
			dataLines = nil
			select {
			case events <- ev:
				return true
			case <-ctx.Done():
				return false
			}
		}

		for scanner.Scan() {
			line := scanner.Text()
			if line == "" {
				if !flush() {
					return
				}
				continue
			}
			if strings.HasPrefix(line, ":") {
				continue
			}
			field, val, hasColon := strings.Cut(line, ":")
			if hasColon && strings.HasPrefix(val, " ") {
				val = val[1:]
			}
			switch field {
			case "event":
				cur.Event = val
			case "data":
				dataLines = append(dataLines, val)
			case "id":
				cur.ID = val
			}
		}
		if len(dataLines) > 0 {
			_ = flush()
		}
		if err := scanner.Err(); err != nil && ctx.Err() == nil {
			errs <- err
		}
	}()

	return events, errs, nil
}

func ThreadMCPServerName(threadID string) string {
	sanitized := nonMCPNameCharRe.ReplaceAllString(strings.TrimSpace(threadID), "-")
	sanitized = strings.Trim(sanitized, "-")
	if sanitized == "" {
		sanitized = "thread"
	}
	candidate := "t3-code-" + sanitized
	if len(candidate) <= maxMCPServerNameLen {
		return candidate
	}
	sum := sha256.Sum256([]byte(threadID))
	return "t3-code-" + hex.EncodeToString(sum[:])[:16]
}

type ProviderCatalogResponse struct {
	All       []CatalogProvider `json:"all"`
	Providers []CatalogProvider `json:"providers"`
	Data      []CatalogProvider `json:"data"`
	Connected []string          `json:"connected"`
	Default   map[string]string `json:"default"`
}

type CatalogProvider struct {
	ID     string                  `json:"id"`
	Name   string                  `json:"name"`
	Models map[string]CatalogModel `json:"models"`
}

type CatalogModel struct {
	ID       string         `json:"id"`
	Name     string         `json:"name"`
	Provider string         `json:"providerID"`
	Variants map[string]any `json:"variants"`
}

func (c *HTTPClient) ListProviders(ctx context.Context, directory string) (ProviderCatalogResponse, error) {
	path := "/api/provider"
	var q url.Values
	if c.Generation == GenerationV1 {
		path = "/provider"
		if directory != "" {
			q = url.Values{"directory": {directory}}
		}
	} else if directory != "" {
		q = url.Values{"location[directory]": {directory}}
	}
	var out ProviderCatalogResponse
	if err := c.doJSON(ctx, http.MethodGet, path, q, nil, &out); err != nil {
		return ProviderCatalogResponse{}, err
	}
	return out, nil
}

func (c *HTTPClient) RegisterRemoteMCP(ctx context.Context, directory, name, mcpURL, token string) error {
	headers := map[string]string{}
	if token != "" {
		headers["Authorization"] = "Bearer " + token
	}
	if c.Generation == GenerationV1 {
		var q url.Values
		if directory != "" {
			q = url.Values{"directory": {directory}}
		}
		payload := map[string]any{
			"name": name,
			"config": map[string]any{
				"type":    "remote",
				"url":     mcpURL,
				"headers": headers,
				"oauth":   false,
			},
		}
		return c.doJSON(ctx, http.MethodPost, "/mcp", q, payload, nil)
	}
	payload := map[string]any{
		"server": name,
		"location": map[string]any{
			"directory": directory,
		},
		"config": map[string]any{
			"type":    "remote",
			"url":     mcpURL,
			"headers": headers,
			"oauth":   false,
		},
	}
	return c.doJSON(ctx, http.MethodPost, "/api/mcp", nil, payload, nil)
}

func (c *HTTPClient) RemoveMCP(ctx context.Context, name string) error {
	if c.Generation == GenerationV1 {
		return nil
	}
	return c.doJSON(ctx, http.MethodDelete, "/api/mcp/"+url.PathEscape(name), nil, nil, nil)
}

type SessionRecord struct {
	ID        string `json:"id"`
	Directory string `json:"directory"`
	Title     string `json:"title"`
}

func (c *HTTPClient) CreateSession(ctx context.Context, directory string, model any, permissions any) (SessionRecord, error) {
	var rec SessionRecord
	if c.Generation == GenerationV1 {
		var q url.Values
		if directory != "" {
			q = url.Values{"directory": {directory}}
		}
		body := map[string]any{}
		if permissions != nil {
			body["permission"] = permissions
		}
		if err := c.doJSON(ctx, http.MethodPost, "/session", q, body, &rec); err != nil {
			return SessionRecord{}, err
		}
		return rec, nil
	}
	body := map[string]any{
		"location": map[string]any{"directory": directory},
	}
	if model != nil {
		body["model"] = model
	}
	if permissions != nil {
		body["permissions"] = permissions
	}
	if err := c.doJSON(ctx, http.MethodPost, "/api/session", nil, body, &rec); err != nil {
		return SessionRecord{}, err
	}
	return rec, nil
}

func (c *HTTPClient) GetSession(ctx context.Context, sessionID, directory string) (SessionRecord, error) {
	var rec SessionRecord
	if c.Generation == GenerationV1 {
		var q url.Values
		if directory != "" {
			q = url.Values{"directory": {directory}}
		}
		if err := c.doJSON(ctx, http.MethodGet, "/session/"+url.PathEscape(sessionID), q, nil, &rec); err != nil {
			return SessionRecord{}, err
		}
		return rec, nil
	}
	if err := c.doJSON(ctx, http.MethodGet, "/api/session/"+url.PathEscape(sessionID), nil, nil, &rec); err != nil {
		return SessionRecord{}, err
	}
	return rec, nil
}

func (c *HTTPClient) MoveSession(ctx context.Context, sessionID, directory string) error {
	if c.Generation == GenerationV1 {
		return c.doJSON(ctx, http.MethodPost, "/experimental/control-plane/move-session", nil, map[string]any{
			"sessionID":   sessionID,
			"destination": map[string]any{"directory": directory},
		}, nil)
	}
	return c.doJSON(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/move", nil, map[string]any{
		"directory": directory,
	}, nil)
}

func (c *HTTPClient) UpdateSessionPermissions(ctx context.Context, sessionID, directory string, permissions any) error {
	if c.Generation == GenerationV1 {
		var q url.Values
		if directory != "" {
			q = url.Values{"directory": {directory}}
		}
		return c.doJSON(ctx, http.MethodPatch, "/session/"+url.PathEscape(sessionID), q, map[string]any{
			"permission": permissions,
		}, nil)
	}
	return c.doJSON(ctx, http.MethodPatch, "/api/session/"+url.PathEscape(sessionID), nil, map[string]any{
		"permissions": permissions,
	}, nil)
}

func (c *HTTPClient) PutSessionInstructions(ctx context.Context, sessionID, value string) error {
	if c.Generation == GenerationV1 {
		return nil
	}
	return c.doJSON(ctx, http.MethodPut, "/api/session/"+url.PathEscape(sessionID)+"/instructions/t3-code", nil, map[string]any{
		"value": value,
	}, nil)
}

func (c *HTTPClient) SwitchModelV2(ctx context.Context, sessionID string, model map[string]any) error {
	if c.Generation == GenerationV1 || len(model) == 0 {
		return nil
	}
	return c.doJSON(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/model", nil, model, nil)
}

func (c *HTTPClient) SwitchAgentV2(ctx context.Context, sessionID, agent string) error {
	if c.Generation == GenerationV1 || strings.TrimSpace(agent) == "" {
		return nil
	}
	return c.doJSON(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/agent", nil, map[string]any{
		"agent": agent,
	}, nil)
}

func (c *HTTPClient) PromptV1(ctx context.Context, sessionID, directory string, payload map[string]any) error {
	var q url.Values
	if directory != "" {
		q = url.Values{"directory": {directory}}
	}
	return c.doJSON(ctx, http.MethodPost, "/session/"+url.PathEscape(sessionID)+"/prompt_async", q, payload, nil)
}

func (c *HTTPClient) PromptV2(ctx context.Context, sessionID string, payload map[string]any) error {
	return c.doJSON(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/prompt", nil, payload, nil)
}

func (c *HTTPClient) SendSyntheticV2(ctx context.Context, sessionID, text string) error {
	return c.doJSON(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/synthetic", nil, map[string]any{
		"text":     text,
		"delivery": "steer",
		"resume":   false,
	}, nil)
}

func (c *HTTPClient) CompactSession(ctx context.Context, sessionID, directory, promptID string) error {
	if c.Generation == GenerationV1 {
		var q url.Values
		if directory != "" {
			q = url.Values{"directory": {directory}}
		}
		return c.doJSON(ctx, http.MethodPost, "/session/"+url.PathEscape(sessionID)+"/summarize", q, map[string]any{}, nil)
	}
	return c.doJSON(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/compact", nil, map[string]any{
		"id": promptID,
	}, nil)
}

func (c *HTTPClient) InterruptSession(ctx context.Context, sessionID, directory string) error {
	if c.Generation == GenerationV1 {
		var q url.Values
		if directory != "" {
			q = url.Values{"directory": {directory}}
		}
		return c.doJSON(ctx, http.MethodPost, "/session/"+url.PathEscape(sessionID)+"/abort", q, map[string]any{}, nil)
	}
	return c.doJSON(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/interrupt", nil, map[string]any{}, nil)
}

func (c *HTTPClient) ReplyPermissionV1(ctx context.Context, requestID, directory, reply, message string) error {
	var q url.Values
	if directory != "" {
		q = url.Values{"directory": {directory}}
	}
	body := map[string]any{"reply": reply}
	if message != "" {
		body["message"] = message
	}
	return c.doJSON(ctx, http.MethodPost, "/permission/"+url.PathEscape(requestID)+"/reply", q, body, nil)
}

func (c *HTTPClient) ReplyPermissionV2(ctx context.Context, sessionID, requestID, decision, message string) error {
	body := map[string]any{
		"sessionID": sessionID,
		"requestID": requestID,
		"decision":  decision,
	}
	if message != "" {
		body["message"] = message
	}
	return c.doJSON(ctx, http.MethodPost, "/api/permission/"+url.PathEscape(requestID)+"/reply", nil, body, nil)
}

func (c *HTTPClient) ReplyQuestionV1(ctx context.Context, requestID, directory string, answers [][]string) error {
	var q url.Values
	if directory != "" {
		q = url.Values{"directory": {directory}}
	}
	return c.doJSON(ctx, http.MethodPost, "/question/"+url.PathEscape(requestID)+"/reply", q, map[string]any{
		"answers": answers,
	}, nil)
}

func (c *HTTPClient) RejectQuestionV1(ctx context.Context, requestID, directory string) error {
	var q url.Values
	if directory != "" {
		q = url.Values{"directory": {directory}}
	}
	return c.doJSON(ctx, http.MethodPost, "/question/"+url.PathEscape(requestID)+"/reject", q, map[string]any{}, nil)
}

func (c *HTTPClient) ReplyFormV2(ctx context.Context, sessionID, formID string, answer map[string]any) error {
	return c.doJSON(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/form/"+url.PathEscape(formID)+"/reply", nil, map[string]any{
		"answer": answer,
	}, nil)
}

func (c *HTTPClient) CancelFormV2(ctx context.Context, sessionID, formID, message string) error {
	body := map[string]any{}
	if message != "" {
		body["message"] = message
	}
	return c.doJSON(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/form/"+url.PathEscape(formID)+"/cancel", nil, body, nil)
}

func (c *HTTPClient) RevertV2(ctx context.Context, sessionID, messageID string) error {
	stageErr := c.doJSON(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/revert/stage", nil, map[string]any{
		"messageID": messageID,
		"files":     false,
	}, nil)
	if stageErr != nil {
		return stageErr
	}
	if err := c.doJSON(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/revert/commit", nil, map[string]any{}, nil); err != nil {
		_ = c.doJSON(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/revert/clear", nil, map[string]any{}, nil)
		return err
	}
	return nil
}

func (c *HTTPClient) ForkSession(ctx context.Context, sessionID, directory, beforeMessageID string) (SessionRecord, error) {
	var rec SessionRecord
	if c.Generation == GenerationV1 {
		var q url.Values
		if directory != "" {
			q = url.Values{"directory": {directory}}
		}
		body := map[string]any{}
		if beforeMessageID != "" {
			body["messageID"] = beforeMessageID
		}
		if err := c.doJSON(ctx, http.MethodPost, "/session/"+url.PathEscape(sessionID)+"/fork", q, body, &rec); err != nil {
			return SessionRecord{}, err
		}
		return rec, nil
	}
	body := map[string]any{}
	if beforeMessageID != "" {
		body["before"] = beforeMessageID
	}
	if err := c.doJSON(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/fork", nil, body, &rec); err != nil {
		return SessionRecord{}, err
	}
	return rec, nil
}

type StoredMessage struct {
	ID    string `json:"id"`
	Role  string `json:"role"`
	Text  string `json:"text"`
	Parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"parts"`
	Info *struct {
		ID   string `json:"id"`
		Role string `json:"role"`
	} `json:"info"`
}

func (c *HTTPClient) ListMessages(ctx context.Context, sessionID, directory string) ([]StoredMessage, error) {
	if c.Generation == GenerationV1 {
		var q url.Values
		if directory != "" {
			q = url.Values{"directory": {directory}}
		}
		var msgs []StoredMessage
		if err := c.doJSON(ctx, http.MethodGet, "/session/"+url.PathEscape(sessionID)+"/message", q, nil, &msgs); err != nil {
			return nil, err
		}
		return msgs, nil
	}
	var page struct {
		Data []StoredMessage `json:"data"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/api/session/"+url.PathEscape(sessionID)+"/message", nil, nil, &page); err != nil {
		return nil, err
	}
	return page.Data, nil
}

func (m StoredMessage) MessageID() string {
	if m.ID != "" {
		return m.ID
	}
	if m.Info != nil {
		return m.Info.ID
	}
	return ""
}

func (m StoredMessage) MessageRole() string {
	if m.Role != "" {
		return m.Role
	}
	if m.Info != nil {
		return m.Info.Role
	}
	return ""
}

func (m StoredMessage) MessageText() string {
	if m.Text != "" {
		return m.Text
	}
	var b strings.Builder
	for _, p := range m.Parts {
		if p.Type == "text" || p.Type == "" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

func IsUnauthorizedError(err error) bool {
	var he *HTTPError
	return errors.As(err, &he) && he.StatusCode == http.StatusUnauthorized
}
