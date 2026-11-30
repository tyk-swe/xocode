package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

func TestClassifyVersionAndCompatibility(t *testing.T) {
	t.Parallel()

	cases := []struct {
		raw        string
		wantGen    Generation
		wantStatus provider.CompatibilityStatus
	}{
		{"opencode 2.0.28", GenerationV2, provider.CompatibilitySupported},
		{"2.0.18", GenerationV2, provider.CompatibilitySupported},
		{"2.0.10", GenerationV2, provider.CompatibilityUnsupported},
		{"1.14.20", GenerationV1, provider.CompatibilityGraceful},
		{"1.12.0", GenerationV1, provider.CompatibilityBroken},
	}
	for _, tc := range cases {
		p, ok := ClassifyVersion(tc.raw)
		if !ok {
			t.Fatalf("ClassifyVersion(%q) returned ok=false", tc.raw)
		}
		if p.Generation != tc.wantGen {
			t.Fatalf("ClassifyVersion(%q) gen=%q want %q", tc.raw, p.Generation, tc.wantGen)
		}
		compat := ResolveCompat(p)
		if compat.Status != tc.wantStatus {
			t.Fatalf("ResolveCompat(%q) status=%q want %q", tc.raw, compat.Status, tc.wantStatus)
		}
	}
}

func TestBuildServerEnv(t *testing.T) {
	t.Parallel()

	base := []string{"PATH=/usr/bin", "OPENCODE_SERVER_PASSWORD=legacy"}
	v2Env := BuildServerEnv(base, nil, GenerationV2, "secret-v2")
	var gotV2Pass string
	for _, kv := range v2Env {
		if strings.HasPrefix(kv, "OPENCODE_SERVER_PASSWORD=") {
			t.Fatalf("v2 env must strip OPENCODE_SERVER_PASSWORD, got %q", kv)
		}
		if v, ok := strings.CutPrefix(kv, "OPENCODE_PASSWORD="); ok {
			gotV2Pass = v
		}
	}
	if gotV2Pass != "secret-v2" {
		t.Fatalf("v2 OPENCODE_PASSWORD=%q want secret-v2", gotV2Pass)
	}

	v1Env := BuildServerEnv(base, nil, GenerationV1, "secret-v1")
	var gotV1Pass, gotConfig string
	for _, kv := range v1Env {
		if v, ok := strings.CutPrefix(kv, "OPENCODE_SERVER_PASSWORD="); ok {
			gotV1Pass = v
		}
		if v, ok := strings.CutPrefix(kv, "OPENCODE_CONFIG_CONTENT="); ok {
			gotConfig = v
		}
	}
	if gotV1Pass != "secret-v1" || gotConfig != "{}" {
		t.Fatalf("v1 env pass=%q config=%q want secret-v1 and {}", gotV1Pass, gotConfig)
	}
}

func TestProbeServerURL(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != BasicAuthHeader("pw-123") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/info":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"version":"2.0.28","pid":42}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	if _, err := ProbeServerURL(context.Background(), srv.Client(), srv.URL, "wrong"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected 401 error, got %v", err)
	}
	probed, err := ProbeServerURL(context.Background(), srv.Client(), srv.URL, "pw-123")
	if err != nil {
		t.Fatalf("ProbeServerURL failed: %v", err)
	}
	if probed.Generation != GenerationV2 || probed.Version != "2.0.28" {
		t.Fatalf("got %+v", probed)
	}

	htmlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html>SPA</html>`))
	}))
	defer htmlSrv.Close()
	if _, err := ProbeServerURL(context.Background(), htmlSrv.Client(), htmlSrv.URL, ""); err == nil {
		t.Fatalf("expected error for HTML fallback server")
	}
}

func TestOpenCodeV2LifecycleAndControls(t *testing.T) {
	t.Parallel()

	const password = "v2-secret-password"
	dir := t.TempDir()
	attachment := domain.ChatAttachment{
		Kind: domain.AttachmentKindFile,
		Name: "notes.txt",
		Path: filepath.Join(dir, "notes.txt"),
	}
	if err := os.WriteFile(attachment.Path, []byte("sample notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var (
		mu              sync.Mutex
		registeredMCP   string
		agent           string
		instructions    string
		nativePromptID  string
		steerSeen       bool
		syntheticBefore bool
		replyDeclined   bool
		revertStaged    bool
		revertCommitted bool
		forkCalled      bool
		compactCalled   bool
		sseCh           = make(chan string, 32)
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != BasicAuthHeader(password) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/info":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"version":"2.0.28","pid":99}`))

		case r.Method == http.MethodGet && r.URL.Path == "/api/model":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"providerID":"test","id":"agent-model","name":"Agent model"}]}`))

		case r.Method == http.MethodGet && r.URL.Path == "/api/event":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			w.WriteHeader(http.StatusOK)
			if flusher != nil {
				flusher.Flush()
			}
			for {
				select {
				case <-r.Context().Done():
					return
				case msg, ok := <-sseCh:
					if !ok {
						return
					}
					_, _ = fmt.Fprintf(w, "data: %s\n\n", msg)
					if flusher != nil {
						flusher.Flush()
					}
				}
			}

		case r.Method == http.MethodPost && r.URL.Path == "/api/mcp":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			registeredMCP, _ = body["server"].(string)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))

		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/mcp/"):
			w.WriteHeader(http.StatusNoContent)

		case r.Method == http.MethodPost && r.URL.Path == "/api/session":
			var body struct {
				Model map[string]string `json:"model"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil ||
				body.Model["id"] != "agent-model" || body.Model["providerID"] != "test" {
				t.Errorf("unexpected session model: %+v, err=%v", body.Model, err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"id":"ses_v2_1","location":{"directory":"/tmp"}}}`))

		case r.Method == http.MethodGet && r.URL.Path == "/api/session/ses_v2_1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"id":"ses_v2_1","location":{"directory":"/tmp"}}}`))

		case r.Method == http.MethodPatch && r.URL.Path == "/api/session/ses_v2_1":
			http.Error(w, "session permission update rejected", http.StatusForbidden)

		case r.Method == http.MethodPost && r.URL.Path == "/api/session/ses_v2_1/model":
			var body struct {
				Model map[string]string `json:"model"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Model["providerID"] != "test" {
				t.Errorf("unexpected model switch: %+v, err=%v", body.Model, err)
			}
			if body.Model["id"] == "missing-model" {
				http.Error(w, "requested model is unavailable", http.StatusUnprocessableEntity)
				return
			}
			if body.Model["id"] != "agent-model" {
				t.Errorf("unexpected model switch: %+v", body.Model)
			}
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodPost && r.URL.Path == "/api/session/ses_v2_1/agent":
			var body struct {
				Agent string `json:"agent"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			agent = body.Agent
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)

		case r.Method == http.MethodPut && r.URL.Path == "/api/experimental/session/ses_v2_1/instructions/entries/t3-code":
			var body struct {
				Value string `json:"value"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Value == "reject context" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			mu.Lock()
			instructions = body.Value
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)

		case r.Method == http.MethodPost && r.URL.Path == "/api/session/ses_v2_1/prompt":
			var body struct {
				ID       string `json:"id"`
				Text     string `json:"text"`
				Delivery string `json:"delivery"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if strings.Contains(body.Text, "try unavailable model") {
				t.Error("submitted prompt after model selection failed")
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if strings.Contains(body.Text, "rejected handoff") {
				t.Error("submitted prompt after session instructions were rejected")
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if !strings.Contains(body.Text, attachment.Path) {
				t.Errorf("prompt lost the attached file: %q", body.Text)
			}
			if body.Delivery == "steer" {
				mu.Lock()
				steerSeen = true
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(http.StatusOK)
			mu.Lock()
			selected, note := agent, instructions
			mu.Unlock()
			if strings.Contains(body.Text, "build request") {
				if selected != "build" {
					t.Errorf("build prompt used %q agent", selected)
				}
				sseCh <- `{"type":"session.text.delta","data":{"sessionID":"ses_v2_1","delta":"last text"}}`
				return
			}
			if selected != "plan" || note != "project context" || strings.Contains(body.Text, note) {
				t.Errorf("plan prompt agent=%q instructions=%q text=%q", selected, note, body.Text)
			}
			mu.Lock()
			nativePromptID = body.ID
			mu.Unlock()
			sseCh <- `{"type":"session.text.delta","data":{"sessionID":"another_session","delta":"foreign text"}}`
			sseCh <- `{"type":"session.reasoning.delta","data":{"sessionID":"ses_v2_1","delta":"thinking..."}}`
			sseCh <- `{"type":"session.tool.called","data":{"sessionID":"ses_v2_1","callID":"call_1","tool":"shell"}}`
			sseCh <- `{"type":"permission.asked","data":{"sessionID":"ses_v2_1","requestID":"perm_1","action":"shell","resource":"rm -rf"}}`
			sseCh <- `{"type":"session.tool.success","data":{"sessionID":"ses_v2_1","callID":"call_1","tool":"shell","output":"ok"}}`
			sseCh <- `{"type":"session.text.delta","data":{"sessionID":"ses_v2_1","delta":"hello v2"}}`
			sseCh <- `{"type":"session.step.ended","data":{"sessionID":"ses_v2_1","tokens":{"input":10,"output":5}}}`
			sseCh <- `{"type":"session.execution.succeeded","data":{"sessionID":"ses_v2_1"}}`

		case r.Method == http.MethodPost && r.URL.Path == "/api/session/ses_v2_1/synthetic":
			mu.Lock()
			syntheticBefore = !replyDeclined
			mu.Unlock()
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodPost && r.URL.Path == "/api/permission/perm_1/reply":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["decision"] == "reject" && body["message"] == declinedPermissionMessage {
				mu.Lock()
				replyDeclined = true
				mu.Unlock()
			}
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodGet && r.URL.Path == "/api/session/ses_v2_1/message":
			mu.Lock()
			promptID := nativePromptID
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"data":[{"id":%q,"type":"user","text":"first"},{"id":"msg_t3_steer_ses_v2_1:steering","type":"user","text":"clarification"},{"id":"msg_a1","type":"assistant","content":[{"type":"text","text":"hello v2"}]},{"id":"msg_u2","type":"user","text":"second"}]}`, promptID)

		case r.Method == http.MethodPost && r.URL.Path == "/api/session/ses_v2_1/revert/stage":
			var body struct {
				MessageID string `json:"messageID"`
				Files     *bool  `json:"files"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.MessageID != "msg_u2" || body.Files == nil || *body.Files {
				t.Errorf("rollback must keep the first turn and its steering without editing files: %+v, err=%v", body, err)
			}
			mu.Lock()
			revertStaged = true
			mu.Unlock()
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodPost && r.URL.Path == "/api/session/ses_v2_1/revert/commit":
			mu.Lock()
			revertCommitted = true
			mu.Unlock()
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodPost && r.URL.Path == "/api/session/ses_v2_1/fork":
			mu.Lock()
			forkCalled = true
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"id":"ses_v2_fork","location":{"directory":"/tmp"}}}`))

		case r.Method == http.MethodPost && r.URL.Path == "/api/session/ses_v2_1/compact":
			mu.Lock()
			compactCalled = true
			mu.Unlock()
			w.WriteHeader(http.StatusOK)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	passFile := filepath.Join(dir, "v2_pass.txt")
	fakeBin := filepath.Join(dir, "opencode")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "2.0.28"
  exit 0
fi
printf "%%s|%%s" "$OPENCODE_PASSWORD" "$OPENCODE_SERVER_PASSWORD" > %q
echo "server listening on %s"
sleep 30
`, passFile, srv.URL)
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake opencode v2: %v", err)
	}

	adapter := NewAdapter(Config{
		Binary:         fakeBin,
		ServerPassword: password,
		Env:            []string{"OPENCODE_SERVER_PASSWORD=must_be_stripped"},
		HTTPClient:     srv.Client(),
	})

	ctx := context.Background()
	probe := adapter.Probe(ctx)
	if !probe.Available || probe.Version != "2.0.28" {
		t.Fatalf("unexpected probe: %+v", probe)
	}

	catalog, err := adapter.DiscoverModels(ctx)
	if err != nil || len(catalog.Models) != 1 || catalog.Models[0].ID != "test/agent-model" {
		t.Fatalf("unexpected catalog: %+v err=%v", catalog, err)
	}

	threadID := domain.ThreadID("thr_demo")
	handle, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:          threadID,
		ProviderSessionID: domain.NewProviderSessionID(),
		RuntimePolicy:     provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: "/tmp"},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer func() { _ = handle.Close(ctx) }()

	pt, err := handle.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID:       threadID,
		ModelSelection: domain.ModelSelection{Model: "test/agent-model"},
		RuntimePolicy:  provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: "/tmp"},
		Tools:          &provider.ToolServer{URL: "http://127.0.0.1:9999/mcp", Token: "tok"},
	})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}

	_, resumeErr := handle.ResumeThread(ctx, provider.ResumeThreadInput{
		ThreadID:       threadID,
		ProviderThread: pt,
		RuntimePolicy:  &provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: "/tmp"},
	})
	var permissionErr *HTTPError
	if !errors.As(resumeErr, &permissionErr) || permissionErr.StatusCode != http.StatusForbidden {
		t.Fatalf("ResumeThread should return the permission update failure, got %v", resumeErr)
	}

	modelErr := handle.StartTurn(ctx, provider.StartTurnInput{
		ThreadID:       threadID,
		RunID:          domain.NewRunID(),
		AttemptID:      domain.NewRunAttemptID(),
		ProviderThread: pt,
		Message:        provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "try unavailable model"},
		ModelSelection: domain.ModelSelection{Model: "test/missing-model"},
		RuntimePolicy:  provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, Cwd: "/tmp"},
	})
	var rejectedModel *HTTPError
	if !errors.As(modelErr, &rejectedModel) || rejectedModel.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("StartTurn should return the model switch failure, got %v", modelErr)
	}

	handoffErr := handle.StartTurn(ctx, provider.StartTurnInput{
		ThreadID:       threadID,
		RunID:          domain.NewRunID(),
		AttemptID:      domain.NewRunAttemptID(),
		ProviderThread: pt,
		Message:        provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "rejected handoff"},
		AppContext:     []provider.AppContextNote{{Text: "reject context"}},
		ModelSelection: domain.ModelSelection{Model: "test/agent-model"},
	})
	var rejectedInstructions *HTTPError
	if !errors.As(handoffErr, &rejectedInstructions) || rejectedInstructions.StatusCode != http.StatusForbidden {
		t.Fatalf("StartTurn should return the session instructions failure, got %v", handoffErr)
	}

	turnAttempt := domain.NewRunAttemptID()
	if err := handle.StartTurn(ctx, provider.StartTurnInput{
		ThreadID:       threadID,
		RunID:          domain.NewRunID(),
		AttemptID:      turnAttempt,
		ProviderThread: pt,
		Message:        provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "hi", Attachments: []domain.ChatAttachment{attachment}},
		AppContext:     []provider.AppContextNote{{Text: "project context"}},
		ModelSelection: domain.ModelSelection{Model: "test/agent-model"},
		RuntimePolicy:  provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: domain.InteractionModePlan, Cwd: "/tmp"},
	}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	var gotDelta, gotTerminal, gotUsage bool
	var targetTurn *domain.ProviderTurn
	var reqID domain.RuntimeRequestID
	timeout := time.After(5 * time.Second)
	for !gotTerminal {
		select {
		case ev := <-handle.Events():
			switch ev.Type {
			case provider.EventTurnStarted:
				if ev.ProviderTurn == nil || ev.ProviderTurn.RunAttemptID == nil || *ev.ProviderTurn.RunAttemptID != turnAttempt {
					t.Fatalf("turn start must identify the provider turn for this attempt: %+v", ev.ProviderTurn)
				}
				targetTurn = ev.ProviderTurn
			case provider.EventTextDelta:
				if ev.Delta != "hello v2" {
					t.Fatalf("received text from another session: %q", ev.Delta)
				}
				gotDelta = true
			case provider.EventTokenUsageUpdated:
				if ev.TokenUsage != nil && ev.TokenUsage.InputTokens == 10 {
					gotUsage = true
				}
			case provider.EventRuntimeRequestUpdate:
				if ev.RuntimeRequest != nil {
					reqID = ev.RuntimeRequest.ID
				}
			case provider.EventTurnTerminal:
				gotTerminal = true
			}
		case <-timeout:
			t.Fatal("timed out waiting for v2 turn terminal event")
		}
	}
	if !gotDelta || !gotUsage || reqID == "" {
		t.Fatalf("missing events: delta=%v usage=%v reqID=%q", gotDelta, gotUsage, reqID)
	}

	dec := domain.ApprovalDecline
	if err := handle.RespondToRuntimeRequest(ctx, provider.RespondToRequestInput{
		RequestID: reqID,
		Decision:  &dec,
	}); err != nil {
		t.Fatalf("RespondToRuntimeRequest: %v", err)
	}

	if err := handle.SteerTurn(ctx, provider.SteerTurnInput{
		ThreadID:       threadID,
		ProviderThread: pt,
		Message:        provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "change course", Attachments: []domain.ChatAttachment{attachment}},
	}); err != nil {
		t.Fatalf("SteerTurn: %v", err)
	}

	if _, err := handle.RollbackThread(ctx, provider.RollbackThreadInput{
		ProviderThread: pt,
		Target:         provider.RollbackTarget{Type: "provider_turn", AppRunOrdinal: 3, ProviderTurn: targetTurn},
	}); err != nil {
		t.Fatalf("RollbackThread: %v", err)
	}

	forked, err := handle.ForkThread(ctx, provider.ForkThreadInput{
		SourceProviderThread: pt,
		TargetThreadID:       domain.NewThreadID(),
		RuntimePolicy:        &provider.RuntimePolicy{Cwd: "/tmp"},
	})
	if err != nil {
		t.Fatalf("ForkThread: %v", err)
	}
	if forked.NativeThreadRef == nil || forked.NativeThreadRef.NativeID != "ses_v2_fork" {
		t.Fatalf("fork lost its native session: %+v", forked.NativeThreadRef)
	}

	if err := handle.(provider.ThreadCompactor).CompactThread(ctx, pt); err != nil {
		t.Fatalf("CompactThread: %v", err)
	}

	if err := handle.StartTurn(ctx, provider.StartTurnInput{
		ThreadID:       threadID,
		RunID:          domain.NewRunID(),
		AttemptID:      domain.NewRunAttemptID(),
		ProviderThread: pt,
		Message:        provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "build request", Attachments: []domain.ChatAttachment{attachment}},
		RuntimePolicy:  provider.RuntimePolicy{InteractionMode: domain.InteractionModeDefault, Cwd: "/tmp"},
	}); err != nil {
		t.Fatalf("start build turn: %v", err)
	}
	close(sseCh)
	exitTimeout := time.After(5 * time.Second)
	var lastDelta, exited bool
	for receiving := true; receiving; {
		select {
		case ev, ok := <-handle.Events():
			switch ev.Type {
			case provider.EventTextDelta:
				lastDelta = ev.Delta == "last text"
			case provider.EventSessionExited:
				exited = lastDelta && ev.Failure != nil && ev.Failure.Class == domain.FailureClassTransportError
			}
			receiving = ok
		case <-exitTimeout:
			t.Fatal("event stream ended without closing the provider event channel")
		}
	}
	if !exited {
		t.Fatal("event stream ended without delivering the last delta followed by a transport failure")
	}

	gotEnvBytes, err := os.ReadFile(passFile)
	if err != nil || string(gotEnvBytes) != password+"|" {
		t.Fatalf("v2 env check got %q (err=%v), want %q (OPENCODE_SERVER_PASSWORD stripped)", string(gotEnvBytes), err, password+"|")
	}

	mu.Lock()
	defer mu.Unlock()
	if registeredMCP != "t3-code-thr_demo" {
		t.Fatalf("registeredMCP=%q want t3-code-thr_demo", registeredMCP)
	}
	if !syntheticBefore || !replyDeclined {
		t.Fatalf("decline invariant failed: syntheticBefore=%v replyDeclined=%v", syntheticBefore, replyDeclined)
	}
	if !steerSeen || !revertStaged || !revertCommitted || !forkCalled || !compactCalled {
		t.Fatalf("missing operations: steer=%v stage=%v commit=%v fork=%v compact=%v", steerSeen, revertStaged, revertCommitted, forkCalled, compactCalled)
	}
}

func TestOpenCodeV1ManagedSpawnAndForkRollback(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	attachment := domain.ChatAttachment{Kind: domain.AttachmentKindFile, Name: "file.txt", Path: filepath.Join(dir, "file.txt")}
	var (
		mu         sync.Mutex
		forkCalled bool
		sseCh      = make(chan string, 16)
	)
	var expectedPass string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		pass := expectedPass
		mu.Unlock()
		if pass != "" && r.Header.Get("Authorization") != BasicAuthHeader(pass) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.URL.Path == "/global/health":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"healthy":true,"version":"1.14.20"}`))
		case r.URL.Path == "/event":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			w.WriteHeader(http.StatusOK)
			if flusher != nil {
				flusher.Flush()
			}
			for {
				select {
				case <-r.Context().Done():
					return
				case msg := <-sseCh:
					_, _ = fmt.Fprintf(w, "data: %s\n\n", msg)
					if flusher != nil {
						flusher.Flush()
					}
				}
			}
		case r.Method == http.MethodPost && r.URL.Path == "/session":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"ses_v1_1","directory":"/tmp"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/session/ses_v1_1/prompt_async":
			var body struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil ||
				len(body.Parts) == 0 || !strings.Contains(body.Parts[0].Text, attachment.Path) {
				t.Errorf("v1 prompt lost the attached file: %+v, err=%v", body.Parts, err)
			}
			w.WriteHeader(http.StatusOK)
			sseCh <- `{"type":"message.part.delta","properties":{"sessionID":"ses_v1_1","delta":"hello v1"}}`
			sseCh <- `{"type":"session.status","properties":{"sessionID":"ses_v1_1","status":{"type":"idle"}}}`
		case r.Method == http.MethodGet && r.URL.Path == "/session/ses_v1_1/message":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"info":{"id":"m1","role":"user"},"parts":[{"type":"text","text":"hi"}]}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/session/ses_v1_forked/message":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodPost && r.URL.Path == "/session/ses_v1_1/fork":
			mu.Lock()
			forkCalled = true
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"ses_v1_forked","directory":"/tmp"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	passFile := filepath.Join(dir, "pass.txt")
	fakeBin := filepath.Join(dir, "opencode")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "1.14.20"
  exit 0
fi
printf "%%s" "$OPENCODE_SERVER_PASSWORD" > %q
echo "server listening on %s"
sleep 30
`, passFile, srv.URL)
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake opencode: %v", err)
	}

	adapter := NewAdapter(Config{
		Binary:         fakeBin,
		ServerPassword: "managed-v1-password",
		HTTPClient:     srv.Client(),
	})
	mu.Lock()
	expectedPass = "managed-v1-password"
	mu.Unlock()

	ctx := context.Background()
	probe := adapter.Probe(ctx)
	if !probe.Available || probe.Version != "1.14.20" {
		t.Fatalf("unexpected v1 probe: %+v", probe)
	}

	threadID := domain.NewThreadID()
	handle, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:          threadID,
		ProviderSessionID: domain.NewProviderSessionID(),
		RuntimePolicy:     provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, Cwd: dir},
	})
	if err != nil {
		t.Fatalf("OpenSession v1: %v", err)
	}
	defer func() { _ = handle.Close(ctx) }()

	gotPassBytes, err := os.ReadFile(passFile)
	if err != nil || string(gotPassBytes) != "managed-v1-password" {
		t.Fatalf("OPENCODE_SERVER_PASSWORD=%q err=%v", string(gotPassBytes), err)
	}

	pt, err := handle.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID:      threadID,
		RuntimePolicy: provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, Cwd: dir},
	})
	if err != nil {
		t.Fatalf("EnsureThread v1: %v", err)
	}

	if err := handle.StartTurn(ctx, provider.StartTurnInput{
		ThreadID:       threadID,
		RunID:          domain.NewRunID(),
		AttemptID:      domain.NewRunAttemptID(),
		ProviderThread: pt,
		Message:        provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "hi", Attachments: []domain.ChatAttachment{attachment}},
		RuntimePolicy:  provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeFullAccess, Cwd: dir},
	}); err != nil {
		t.Fatalf("StartTurn v1: %v", err)
	}

	var gotV1Delta, gotV1Done bool
	timeout := time.After(5 * time.Second)
	for !gotV1Done {
		select {
		case ev := <-handle.Events():
			if ev.Type == provider.EventTextDelta && ev.Delta == "hello v1" {
				gotV1Delta = true
			}
			if ev.Type == provider.EventTurnTerminal {
				gotV1Done = true
			}
		case <-timeout:
			t.Fatal("timed out waiting for v1 turn terminal")
		}
	}
	if !gotV1Delta {
		t.Fatal("missing v1 assistant delta")
	}

	rolled, err := handle.RollbackThread(ctx, provider.RollbackThreadInput{
		ProviderThread: pt,
		Target:         provider.RollbackTarget{Type: "thread_start"},
	})
	if err != nil {
		t.Fatalf("RollbackThread v1: %v", err)
	}
	if rolled.ProviderThread.NativeThreadRef == nil || rolled.ProviderThread.NativeThreadRef.NativeID != "ses_v1_forked" {
		t.Fatalf("expected forked session id, got %+v", rolled.ProviderThread.NativeThreadRef)
	}
	mu.Lock()
	defer mu.Unlock()
	if !forkCalled {
		t.Fatal("expected v1 rollback to call /fork")
	}
}
