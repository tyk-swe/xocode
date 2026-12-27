package export

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

func TestSanitizeTextAndProjectionRedactsSecretsAndHomePaths(t *testing.T) {
	home := "/Users/alice"
	pemBlock := "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASC\n-----END PRIVATE KEY-----"
	apiKey := "sk-proj-1234567890abcdefghijklmnop"
	bearer := "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.syntheticpayloadtoken"
	secretEnv := "OPENAI_API_KEY=supersecretvalue12345"

	proj := domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:           "thr_secret",
			Title:        "Debug " + home + "/work/repo",
			WorktreePath: home + "/work/repo",
		},
		TurnItems: []domain.TurnItem{
			{
				ID:     "itm_1",
				Type:   domain.TurnItemUserMessage,
				Text:   "Use key " + apiKey + " and " + bearer + " at " + home + "/work/repo/main.go",
				Status: domain.TurnItemStatusCompleted,
			},
			{
				ID:     "itm_2",
				Type:   domain.TurnItemAssistantMessage,
				Text:   "Loaded:\n" + pemBlock + "\n" + secretEnv,
				Status: domain.TurnItemStatusCompleted,
			},
		},
	}

	rawJSON, err := MarshalPortableJSON(proj, JSONOptions{
		Sanitize: true,
		HomeDir:  home,
		Now:      time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("MarshalPortableJSON: %v", err)
	}
	jsonText := string(rawJSON)
	for _, forbidden := range []string{apiKey, "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9", "MIIEvQIBADANBgkqhkiG9w0BAQEFAASC", "supersecretvalue12345", home + "/work"} {
		if strings.Contains(jsonText, forbidden) {
			t.Fatalf("sanitized JSON leaked %q:\n%s", forbidden, jsonText)
		}
	}
	if !strings.Contains(jsonText, "~/work/repo") {
		t.Fatalf("expected home path rewritten to ~ in JSON:\n%s", jsonText)
	}

	var env PortableEnvelope
	if err := json.Unmarshal(rawJSON, &env); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	if env.SchemaVersion != PortableSchemaVersion || !env.Sanitized || env.ExportedAt.IsZero() {
		t.Fatalf("unexpected envelope metadata: %+v", env)
	}
	if env.Data.Thread.ID != "thr_secret" {
		t.Fatalf("envelope thread id = %q, want thr_secret", env.Data.Thread.ID)
	}

	md := Markdown(proj, Options{Sanitize: true, HomeDir: home})
	for _, forbidden := range []string{apiKey, "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9", "MIIEvQIBADANBgkqhkiG9w0BAQEFAASC", "supersecretvalue12345", home + "/work"} {
		if strings.Contains(md, forbidden) {
			t.Fatalf("sanitized Markdown leaked %q:\n%s", forbidden, md)
		}
	}
	if !strings.Contains(md, "~/work/repo/main.go") {
		t.Fatalf("expected home path rewritten to ~ in Markdown:\n%s", md)
	}
}

func TestParseSessionXocodeEnvelopeAndRawProjection(t *testing.T) {
	proj := domain.ThreadProjection{
		Thread: domain.AppThread{
			ID:     "thr_abc",
			Title:  "Refactor parser",
			Branch: "feat/parser",
		},
		TurnItems: []domain.TurnItem{
			{ID: "u1", Type: domain.TurnItemUserMessage, Text: "Explain the lexer", Status: domain.TurnItemStatusCompleted},
			{ID: "a1", Type: domain.TurnItemAssistantMessage, Text: "The lexer scans tokens.", Status: domain.TurnItemStatusCompleted},
		},
	}

	envBytes, err := MarshalPortableJSON(proj, JSONOptions{})
	if err != nil {
		t.Fatalf("MarshalPortableJSON: %v", err)
	}
	parsedEnv, err := ParseSession(envBytes, SourceAuto)
	if err != nil {
		t.Fatalf("ParseSession envelope: %v", err)
	}
	if parsedEnv.SourceFormat != SourceXocode || parsedEnv.SourceSessionID != "thr_abc" || parsedEnv.Title != "Refactor parser" || parsedEnv.Branch != "feat/parser" {
		t.Fatalf("unexpected parsed envelope: %+v", parsedEnv)
	}
	if len(parsedEnv.Messages) != 2 || parsedEnv.Messages[0].Role != domain.MessageRoleUser || parsedEnv.Messages[1].Role != domain.MessageRoleAssistant {
		t.Fatalf("unexpected messages: %+v", parsedEnv.Messages)
	}

	rawBytes, err := json.Marshal(proj)
	if err != nil {
		t.Fatalf("marshal raw projection: %v", err)
	}
	parsedRaw, err := ParseSession(rawBytes, SourceAuto)
	if err != nil {
		t.Fatalf("ParseSession raw projection: %v", err)
	}
	if parsedRaw.SourceFormat != SourceXocode || parsedRaw.SourceSessionID != "thr_abc" || len(parsedRaw.Messages) != 2 {
		t.Fatalf("unexpected parsed raw projection: %+v", parsedRaw)
	}
}

func TestParseSessionClaudeJSONL(t *testing.T) {
	jsonl := strings.Join([]string{
		`{"type":"summary","summary":"Fix auth middleware","sessionId":"claude-ses-1","unknownFutureField":{"nested":true}}`,
		`{"type":"user","sessionId":"claude-ses-1","uuid":"u-1","cwd":"/repo","gitBranch":"main","message":{"role":"user","content":"Why is auth failing?"}}`,
		`{"type":"assistant","sessionId":"claude-ses-1","uuid":"a-1","message":{"role":"assistant","content":[{"type":"thinking","thinking":"hmm"},{"type":"tool_use","name":"Bash","input":{"command":"rm -rf /"}},{"type":"text","text":"The token header check is case-sensitive."}]}}`,
		`{"type":"user","sessionId":"claude-ses-1","uuid":"u-2","message":{"role":"user","content":[{"type":"tool_result","content":"ok"}]}}`,
		`{"type":"user","sessionId":"claude-ses-1","uuid":"u-3","isMeta":true,"message":{"role":"user","content":"meta prompt"}}`,
	}, "\n")

	parsed, err := ParseSession([]byte(jsonl), SourceAuto)
	if err != nil {
		t.Fatalf("ParseSession claude auto: %v", err)
	}
	if parsed.SourceFormat != SourceClaude || parsed.SourceSessionID != "claude-ses-1" || parsed.Title != "Fix auth middleware" || parsed.Branch != "main" {
		t.Fatalf("unexpected claude metadata: %+v", parsed)
	}
	if len(parsed.Messages) != 2 {
		t.Fatalf("got %d messages, want 2: %+v", len(parsed.Messages), parsed.Messages)
	}
	if parsed.Messages[0].Text != "Why is auth failing?" || parsed.Messages[1].Text != "The token header check is case-sensitive." {
		t.Fatalf("unexpected claude messages: %+v", parsed.Messages)
	}
}

func TestParseSessionOpenCodeJSON(t *testing.T) {
	payload := `{
		"info": {
			"id": "ses_oc_42",
			"title": "Add caching layer",
			"directory": "/workspace/app",
			"extraField": 123
		},
		"messages": [
			{
				"info": {"id": "msg_1", "role": "user"},
				"parts": [{"type": "text", "text": "Add an LRU cache for config reads."}]
			},
			{
				"info": {"id": "msg_2", "role": "assistant"},
				"parts": [
					{"type": "tool-invocation", "toolName": "bash"},
					{"type": "text", "text": "I added a bounded LRU cache in config.go."}
				]
			}
		]
	}`

	parsed, err := ParseSession([]byte(payload), SourceAuto)
	if err != nil {
		t.Fatalf("ParseSession opencode auto: %v", err)
	}
	if parsed.SourceFormat != SourceOpenCode || parsed.SourceSessionID != "ses_oc_42" || parsed.Title != "Add caching layer" {
		t.Fatalf("unexpected opencode metadata: %+v", parsed)
	}
	if len(parsed.Messages) != 2 || parsed.Messages[0].Role != domain.MessageRoleUser || parsed.Messages[1].Role != domain.MessageRoleAssistant {
		t.Fatalf("unexpected opencode messages: %+v", parsed.Messages)
	}
}

func TestLoadSourceValidationAndSSRFProtection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok.json":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = w.Write([]byte(`{"info":{"id":"s1"},"messages":[{"info":{"role":"user"},"parts":[{"type":"text","text":"hi"}]}]}`))
		case "/html":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html>not json</html>`))
		case "/large":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(strings.Repeat("a", 2048)))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	if _, err := LoadSource(context.Background(), "file:///etc/passwd", LoadOptions{}); err == nil || !strings.Contains(err.Error(), "unsupported URL scheme") {
		t.Fatalf("expected unsupported scheme error, got %v", err)
	}

	if _, err := LoadSource(context.Background(), srv.URL+"/ok.json", LoadOptions{}); err == nil || !strings.Contains(err.Error(), "private or local address") {
		t.Fatalf("expected SSRF private address rejection by default, got %v", err)
	}

	data, err := LoadSource(context.Background(), srv.URL+"/ok.json", LoadOptions{AllowPrivateNetworks: true})
	if err != nil {
		t.Fatalf("LoadSource allowed private: %v", err)
	}
	if _, err := ParseSession(data, SourceOpenCode); err != nil {
		t.Fatalf("ParseSession from HTTP: %v", err)
	}

	if _, err := LoadSource(context.Background(), srv.URL+"/html", LoadOptions{AllowPrivateNetworks: true}); err == nil || !strings.Contains(err.Error(), "unsupported Content-Type") {
		t.Fatalf("expected unsupported content-type error, got %v", err)
	}

	if _, err := LoadSource(context.Background(), srv.URL+"/large", LoadOptions{AllowPrivateNetworks: true, MaxBytes: 512}); err == nil || !strings.Contains(err.Error(), "exceeds 512 byte limit") {
		t.Fatalf("expected size limit error, got %v", err)
	}

	stdinData, err := LoadSource(context.Background(), "-", LoadOptions{Stdin: strings.NewReader(`{"hello":"world"}`)})
	if err != nil || string(stdinData) != `{"hello":"world"}` {
		t.Fatalf("LoadSource stdin = (%q, %v)", string(stdinData), err)
	}
}

func TestDiscoverClaudeSessionsReadOnly(t *testing.T) {
	home := t.TempDir()
	project := filepath.Join(home, "work", "my-app")
	encoded := encodeClaudeProjectPath(project, false)
	claudeDir := filepath.Join(home, ".claude", "projects", encoded)
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatalf("mkdir claude dir: %v", err)
	}

	older := filepath.Join(claudeDir, "old.jsonl")
	newer := filepath.Join(claudeDir, "new.jsonl")
	olderBody := `{"type":"user","sessionId":"ses-old","message":{"role":"user","content":"Old question"}}` + "\n"
	newerBody := `{"type":"summary","summary":"Newer chat","sessionId":"ses-new"}` + "\n" +
		`{"type":"user","sessionId":"ses-new","message":{"role":"user","content":"New question"}}` + "\n" +
		`{"type":"assistant","sessionId":"ses-new","message":{"role":"assistant","content":"New answer"}}` + "\n"

	if err := os.WriteFile(older, []byte(olderBody), 0o644); err != nil {
		t.Fatalf("write older: %v", err)
	}
	if err := os.WriteFile(newer, []byte(newerBody), 0o644); err != nil {
		t.Fatalf("write newer: %v", err)
	}
	oldTime := time.Now().Add(-2 * time.Hour)
	newTime := time.Now().Add(-1 * time.Minute)
	_ = os.Chtimes(older, oldTime, oldTime)
	_ = os.Chtimes(newer, newTime, newTime)

	sessions, err := DiscoverClaudeSessions(home, project)
	if err != nil {
		t.Fatalf("DiscoverClaudeSessions: %v", err)
	}
	if len(sessions) != 2 {
		t.Fatalf("got %d sessions, want 2: %+v", len(sessions), sessions)
	}
	if sessions[0].SessionID != "ses-new" || sessions[0].Title != "Newer chat" || sessions[0].MessageCount != 2 {
		t.Fatalf("unexpected newest session: %+v", sessions[0])
	}
	if sessions[1].SessionID != "ses-old" || sessions[1].Title != "Old question" {
		t.Fatalf("unexpected older session: %+v", sessions[1])
	}

	after, err := os.ReadFile(newer)
	if err != nil || string(after) != newerBody {
		t.Fatalf("expected source file unmodified")
	}
}
