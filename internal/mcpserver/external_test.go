package mcpserver_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/mcpserver"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/testkit"
	"github.com/tyk-swe/xocode/internal/workflow"
)

func reserveLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve loopback port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func serveExternalHarness(
	t *testing.T,
	cfg mcpserver.Config,
	configure ...func(*testkit.ScenarioHarness, *mcpserver.Backend),
) (*testkit.ScenarioHarness, *mcpserver.Server) {
	t.Helper()
	if cfg.RunDir == "" {
		cfg.RunDir = filepath.Join(t.TempDir(), "run")
	}
	if cfg.ExternalAddr == "" {
		cfg.ExternalAddr = "127.0.0.1:0"
	}
	cfg.Bridge = []string{"xocode", "mcp-bridge"}
	server := mcpserver.New(cfg)
	h := testkit.NewScenarioHarness(t, testkit.WithEngineConfig(func(c *orchestrator.EngineConfig) { c.Tools = server }))
	backend := mcpserver.Backend{
		Engine: h.Engine, Store: h.Store, Registry: h.Registry,
		Providers: func(ctx context.Context) []provider.ProbeResult {
			return []provider.ProbeResult{h.Mock.Probe(ctx)}
		},
		Workflows: workflow.NewRunner(h.Store, nil),
	}
	for _, fn := range configure {
		fn(h, &backend)
	}
	if err := server.Serve(backend); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })
	return h, server
}

func issueExternalToken(t *testing.T, h *testkit.ScenarioHarness, scope domain.ExternalMCPScope, label string) (domain.ExternalMCPToken, string) {
	t.Helper()
	now := time.Now().UTC()
	tok := domain.ExternalMCPToken{
		ID:        domain.NewExternalMCPTokenID(),
		Label:     label,
		Scope:     scope,
		CreatedAt: now,
		ExpiresAt: now.Add(domain.DefaultExternalMCPTokenTTL),
	}
	secret := fmt.Sprintf("xo_mcp_test_%s", tok.ID)
	if err := h.Store.MCPTokens().Create(context.Background(), tok, secret); err != nil {
		t.Fatalf("create external token: %v", err)
	}
	return tok, secret
}

func externalSession(t *testing.T, endpoint, secret string) *mcp.ClientSession {
	t.Helper()
	return agent(t, &mcp.StreamableClientTransport{
		Endpoint:             endpoint,
		HTTPClient:           &http.Client{Transport: bearer("Bearer " + secret)},
		DisableStandaloneSSE: true,
	})
}

func TestExternalMCPStableURLAndScopesAcrossRestart(t *testing.T) {
	t.Parallel()
	addr := reserveLoopbackAddr(t)
	h, srv1 := serveExternalHarness(t, mcpserver.Config{ExternalAddr: addr})
	expectedURL := "http://" + addr + "/mcp"
	if got := srv1.ExternalURL(); got != expectedURL {
		t.Fatalf("ExternalURL = %q, want %q", got, expectedURL)
	}

	thread := h.CreateThread("External Target", withModes(domain.RuntimeModeAuto, domain.InteractionModeDefault)).Thread.ID
	_, readSecret := issueExternalToken(t, h, domain.ExternalMCPScopeReadOnly, "reader")
	_, writeSecret := issueExternalToken(t, h, domain.ExternalMCPScopeWorkspaceWrite, "writer")
	_, fullSecret := issueExternalToken(t, h, domain.ExternalMCPScopeFullAccess, "admin")

	unauthReq, _ := http.NewRequest(http.MethodPost, expectedURL, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	unauthReq.Header.Set("Content-Type", "application/json")
	unauthResp, err := http.DefaultClient.Do(unauthReq)
	if err != nil {
		t.Fatalf("unauth request: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", unauthResp.StatusCode)
	}

	readSess := externalSession(t, expectedURL, readSecret)
	if initRes := readSess.InitializeResult(); initRes == nil || initRes.Capabilities == nil || initRes.Capabilities.Extensions["io.modelcontextprotocol/events"] == nil {
		t.Fatalf("expected io.modelcontextprotocol/events extension in initialize capabilities, got %+v", initRes)
	}

	listed, err := readSess.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools read-only: %v", err)
	}
	names := make([]string, 0, len(listed.Tools))
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
	}
	for _, want := range []string{"xo_project_list", "xo_thread_list", "xo_thread_read", "orchestrator_capabilities"} {
		if !slices.Contains(names, want) {
			t.Fatalf("read-only tools/list missing %q: %v", want, names)
		}
	}
	for _, hidden := range []string{"xo_thread_send", "xo_project_create", "xo_project_clone", "send_to_user", "xo_submit_output", "delegate_task"} {
		if slices.Contains(names, hidden) {
			t.Fatalf("read-only tools/list should hide %q", hidden)
		}
	}

	projects := reply[struct {
		Projects []domain.Project `json:"projects"`
	}](t, readSess, "xo_project_list", map[string]any{})
	if len(projects.Projects) == 0 {
		t.Fatal("expected at least one project")
	}

	threads := reply[struct {
		Threads []struct {
			ThreadID domain.ThreadID `json:"threadId"`
		} `json:"threads"`
	}](t, readSess, "xo_thread_list", map[string]any{"allProjects": true})
	if !slices.ContainsFunc(threads.Threads, func(item struct {
		ThreadID domain.ThreadID `json:"threadId"`
	}) bool {
		return item.ThreadID == thread
	}) {
		t.Fatalf("expected thread %s in xo_thread_list", thread)
	}

	writeErrText, writeFailed := call(t, readSess, "xo_thread_send", map[string]any{"threadId": string(thread), "message": "hi"})
	if !writeFailed || !strings.Contains(writeErrText, string(mcpserver.ErrCodeCapabilityDenied)) {
		t.Fatalf("read-only write call: failed=%v text=%s", writeFailed, writeErrText)
	}

	threadOnlyText, threadOnlyFailed := call(t, readSess, "send_to_user", map[string]any{"message": "hi"})
	if !threadOnlyFailed || !strings.Contains(threadOnlyText, string(mcpserver.ErrCodeThreadCredentialRequired)) {
		t.Fatalf("read-only thread-only call: failed=%v text=%s", threadOnlyFailed, threadOnlyText)
	}

	writeSess := externalSession(t, expectedURL, writeSecret)
	update := map[string]any{"projectId": h.Project.ID, "title": "Updated project"}
	if msg, failed := call(t, readSess, "xo_project_update", update); !failed || !strings.Contains(msg, string(mcpserver.ErrCodeCapabilityDenied)) {
		t.Fatalf("read-only project update: %s", msg)
	}
	updated := reply[domain.Project](t, writeSess, "xo_project_update", update)
	if updated.Title != "Updated project" {
		t.Fatalf("workspace-write project title = %q", updated.Title)
	}
	hostErrText, hostFailed := call(t, writeSess, "xo_project_clone", map[string]any{"url": "https://example.com/a.git", "destinationPath": filepath.Join(t.TempDir(), "clone")})
	if !hostFailed || !strings.Contains(hostErrText, string(mcpserver.ErrCodeCapabilityDenied)) {
		t.Fatalf("workspace-write host call: failed=%v text=%s", hostFailed, hostErrText)
	}

	escalateText, escalateFailed := call(t, writeSess, "xo_thread_launch", map[string]any{
		"projectId":   string(h.Project.ID),
		"title":       "Escalated",
		"runtimeMode": string(domain.RuntimeModeFullAccess),
	})
	if !escalateFailed || !strings.Contains(escalateText, string(mcpserver.ErrCodeRuntimeModeEscalation)) {
		t.Fatalf("workspace-write escalation: failed=%v text=%s", escalateFailed, escalateText)
	}

	launched := reply[struct {
		ThreadID domain.ThreadID `json:"threadId"`
	}](t, writeSess, "xo_thread_launch", map[string]any{
		"projectId":   string(h.Project.ID),
		"title":       "External Launched",
		"runtimeMode": string(domain.RuntimeModeAuto),
	})
	if launched.ThreadID == "" {
		t.Fatal("expected launched threadId")
	}

	fullSess := externalSession(t, expectedURL, fullSecret)
	fullThreadOnlyText, fullThreadOnlyFailed := call(t, fullSess, "xo_submit_output", map[string]any{"json": `{}`})
	if !fullThreadOnlyFailed || !strings.Contains(fullThreadOnlyText, string(mcpserver.ErrCodeThreadCredentialRequired)) {
		t.Fatalf("full-access thread-only call: failed=%v text=%s", fullThreadOnlyFailed, fullThreadOnlyText)
	}

	// Simulate server restart using the same SQLite store and stable ExternalAddr.
	_ = readSess.Close()
	_ = writeSess.Close()
	_ = fullSess.Close()
	if err := srv1.Close(); err != nil {
		t.Fatalf("close srv1: %v", err)
	}

	srv2 := mcpserver.New(mcpserver.Config{
		RunDir:       filepath.Join(t.TempDir(), "run2"),
		Bridge:       []string{"xocode", "mcp-bridge"},
		ExternalAddr: addr,
	})
	if err := srv2.Serve(mcpserver.Backend{
		Engine: h.Engine, Store: h.Store, Registry: h.Registry,
		Providers: func(ctx context.Context) []provider.ProbeResult {
			return []provider.ProbeResult{h.Mock.Probe(ctx)}
		},
		Workflows: workflow.NewRunner(h.Store, nil),
	}); err != nil {
		t.Fatalf("Serve srv2: %v", err)
	}
	t.Cleanup(func() { _ = srv2.Close() })

	if got := srv2.ExternalURL(); got != expectedURL {
		t.Fatalf("restarted ExternalURL = %q, want %q", got, expectedURL)
	}
	restartedSess := externalSession(t, expectedURL, readSecret)
	afterRestart := reply[struct {
		Projects []domain.Project `json:"projects"`
	}](t, restartedSess, "xo_project_list", map[string]any{})
	if len(afterRestart.Projects) == 0 {
		t.Fatal("expected token to remain valid after server restart")
	}
}

func TestExternalMCPEventsPollingSSEWebhookLeaseAndRevocation(t *testing.T) {
	t.Parallel()

	type webhookDelivery struct {
		Event     mcpserver.MilestoneEvent
		Signature string
		Timestamp string
		RawBody   []byte
	}
	var (
		whMu         sync.Mutex
		whDeliveries []webhookDelivery
		whNotify     = make(chan struct{}, 16)
	)
	webhookSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var ev mcpserver.MilestoneEvent
		_ = json.Unmarshal(body, &ev)
		whMu.Lock()
		whDeliveries = append(whDeliveries, webhookDelivery{
			Event:     ev,
			Signature: r.Header.Get("X-Xocode-Signature-256"),
			Timestamp: r.Header.Get("X-Xocode-Timestamp"),
			RawBody:   body,
		})
		whMu.Unlock()
		select {
		case whNotify <- struct{}{}:
		default:
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(webhookSrv.Close)

	// First verify webhook URL validation rejects plain HTTP and loopback by default.
	if _, err := mcpserver.ValidateWebhookURL(context.Background(), "http://example.com/hook", false); err == nil {
		t.Fatal("expected plain HTTP webhook URL to be rejected")
	}
	if _, err := mcpserver.ValidateWebhookURL(context.Background(), "https://127.0.0.1:8443/hook", false); err == nil {
		t.Fatal("expected loopback IP webhook URL to be rejected")
	}
	if _, err := mcpserver.ValidateWebhookURL(context.Background(), "https://10.0.0.5/hook", false); err == nil {
		t.Fatal("expected private IP webhook URL to be rejected")
	}

	h, srv := serveExternalHarness(t, mcpserver.Config{
		ExternalAddr:       "127.0.0.1:0",
		AllowLocalWebhooks: true,
		WebhookHTTPClient:  webhookSrv.Client(),
	})
	baseURL := strings.TrimSuffix(srv.ExternalURL(), "/mcp")
	tok, secret := issueExternalToken(t, h, domain.ExternalMCPScopeReadOnly, "bot")

	doJSON := func(method, path string, body any) *http.Response {
		t.Helper()
		var reader io.Reader
		if body != nil {
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
			reader = bytes.NewReader(raw)
		}
		req, err := http.NewRequest(method, baseURL+path, reader)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+secret)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return resp
	}

	// Create polling subscription + webhook subscription.
	pollSubResp := doJSON(http.MethodPost, "/mcp/events/subscriptions", map[string]any{"afterSequence": 0})
	if pollSubResp.StatusCode != http.StatusCreated {
		t.Fatalf("create poll sub status = %d", pollSubResp.StatusCode)
	}
	var pollSub struct {
		SubscriptionID string    `json:"subscriptionId"`
		ExpiresAt      time.Time `json:"expiresAt"`
		BufferSize     int       `json:"bufferSize"`
	}
	_ = json.NewDecoder(pollSubResp.Body).Decode(&pollSub)
	_ = pollSubResp.Body.Close()
	if pollSub.BufferSize != 1000 {
		t.Fatalf("bufferSize = %d, want 1000", pollSub.BufferSize)
	}

	whSubResp := doJSON(http.MethodPost, "/mcp/events/subscriptions", map[string]any{
		"afterSequence": 0,
		"webhook":       map[string]any{"url": webhookSrv.URL + "/hook"},
	})
	if whSubResp.StatusCode != http.StatusCreated {
		t.Fatalf("create webhook sub status = %d", whSubResp.StatusCode)
	}
	var whSub struct {
		SubscriptionID string `json:"subscriptionId"`
		Webhook        struct {
			SigningSecret string `json:"signingSecret"`
		} `json:"webhook"`
	}
	_ = json.NewDecoder(whSubResp.Body).Decode(&whSub)
	_ = whSubResp.Body.Close()
	if whSub.Webhook.SigningSecret == "" {
		t.Fatal("expected webhook signingSecret")
	}

	// Open SSE stream in background.
	sseCtx, sseCancel := context.WithCancel(context.Background())
	t.Cleanup(sseCancel)
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, baseURL+"/mcp/events/subscriptions/"+pollSub.SubscriptionID+"/stream?cursor=0", nil)
	sseReq.Header.Set("Authorization", "Bearer "+secret)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("open SSE stream: %v", err)
	}
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status = %d", sseResp.StatusCode)
	}
	sseLines := make(chan string, 64)
	sseDone := make(chan struct{})
	go func() {
		defer close(sseDone)
		defer sseResp.Body.Close()
		scanner := bufio.NewScanner(sseResp.Body)
		for scanner.Scan() {
			sseLines <- scanner.Text()
		}
	}()

	// Trigger thread creation, run completion, and settle milestones.
	thread := h.CreateThread("Events Thread").Thread.ID
	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"done"}})
	h.Send(thread, "hello events")
	h.WaitFor(thread, "run completed", func(p domain.ThreadProjection) bool {
		return len(p.Runs) > 0 && p.Runs[len(p.Runs)-1].Status == domain.RunStatusCompleted
	})
	if _, err := h.Engine.Dispatch(context.Background(), domain.ThreadSettleSetCommand{
		BaseCommand: domain.NewBaseCommand(thread, domain.CmdThreadSettleSet),
		Settled:     true,
	}); err != nil {
		t.Fatalf("settle thread: %v", err)
	}

	// Verify polling receives ordered milestones.
	var gotTypes []string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		pResp := doJSON(http.MethodGet, "/mcp/events/subscriptions/"+pollSub.SubscriptionID+"/poll?cursor=0&limit=100", nil)
		var polled struct {
			Events     []mcpserver.MilestoneEvent `json:"events"`
			NextCursor int64                      `json:"nextCursor"`
		}
		_ = json.NewDecoder(pResp.Body).Decode(&polled)
		_ = pResp.Body.Close()
		gotTypes = gotTypes[:0]
		for _, ev := range polled.Events {
			gotTypes = append(gotTypes, ev.Type)
		}
		if slices.Contains(gotTypes, "thread.created") && slices.Contains(gotTypes, "run.completed") && slices.Contains(gotTypes, "thread.settled") {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	for _, want := range []string{"thread.created", "run.completed", "thread.settled"} {
		if !slices.Contains(gotTypes, want) {
			t.Fatalf("polled milestones missing %q: %v", want, gotTypes)
		}
	}

	// Verify SSE stream received event lines.
	sawSSEData := false
	sseWait := time.After(3 * time.Second)
	for !sawSSEData {
		select {
		case line := <-sseLines:
			if strings.HasPrefix(line, "data: ") && strings.Contains(line, `"thread.settled"`) {
				sawSSEData = true
			}
		case <-sseWait:
			t.Fatal("timed out waiting for thread.settled on SSE stream")
		}
	}

	// Verify signed webhook deliveries.
	whDeadline := time.Now().Add(5 * time.Second)
	var settledDelivery *webhookDelivery
	for time.Now().Before(whDeadline) && settledDelivery == nil {
		whMu.Lock()
		for i := range whDeliveries {
			if whDeliveries[i].Event.Type == "thread.settled" {
				d := whDeliveries[i]
				settledDelivery = &d
				break
			}
		}
		whMu.Unlock()
		if settledDelivery == nil {
			select {
			case <-whNotify:
			case <-time.After(25 * time.Millisecond):
			}
		}
	}
	if settledDelivery == nil {
		t.Fatal("timed out waiting for signed webhook delivery of thread.settled")
	}
	ts, err := strconv.ParseInt(settledDelivery.Timestamp, 10, 64)
	if err != nil {
		t.Fatalf("parse webhook timestamp %q: %v", settledDelivery.Timestamp, err)
	}
	wantSig := mcpserver.SignWebhookPayload(whSub.Webhook.SigningSecret, ts, settledDelivery.RawBody)
	if settledDelivery.Signature != wantSig {
		t.Fatalf("webhook signature = %q, want %q", settledDelivery.Signature, wantSig)
	}

	// Verify lease renewal extends ExpiresAt.
	renewResp := doJSON(http.MethodPost, "/mcp/events/subscriptions/"+pollSub.SubscriptionID+"/renew", nil)
	if renewResp.StatusCode != http.StatusOK {
		t.Fatalf("renew status = %d", renewResp.StatusCode)
	}
	var renewed struct {
		ExpiresAt time.Time `json:"expiresAt"`
	}
	_ = json.NewDecoder(renewResp.Body).Decode(&renewed)
	_ = renewResp.Body.Close()
	if !renewed.ExpiresAt.After(pollSub.ExpiresAt) {
		t.Fatalf("renewed expiresAt %v did not advance past %v", renewed.ExpiresAt, pollSub.ExpiresAt)
	}

	// Verify revoking token immediately invalidates HTTP requests and terminates the SSE stream.
	revoked, err := srv.RevokeExternalToken(context.Background(), tok.ID)
	if err != nil || !revoked {
		t.Fatalf("RevokeExternalToken: revoked=%v err=%v", revoked, err)
	}
	select {
	case <-sseDone:
	case <-time.After(3 * time.Second):
		t.Fatal("SSE stream was not terminated after token revocation")
	}

	afterRevoke := doJSON(http.MethodGet, "/mcp/events/subscriptions/"+pollSub.SubscriptionID+"/poll", nil)
	_ = afterRevoke.Body.Close()
	if afterRevoke.StatusCode != http.StatusUnauthorized {
		t.Fatalf("poll after revoke status = %d, want 401", afterRevoke.StatusCode)
	}
}

func TestExternalMCPEventLeaseExpiry(t *testing.T) {
	t.Parallel()
	h, srv := serveExternalHarness(t, mcpserver.Config{
		ExternalAddr:       "127.0.0.1:0",
		EventLeaseDuration: 120 * time.Millisecond,
	})
	baseURL := strings.TrimSuffix(srv.ExternalURL(), "/mcp")
	_, secret := issueExternalToken(t, h, domain.ExternalMCPScopeReadOnly, "expiry-bot")

	req, _ := http.NewRequest(http.MethodPost, baseURL+"/mcp/events/subscriptions", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}
	var sub struct {
		SubscriptionID string `json:"subscriptionId"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&sub)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create sub status = %d", resp.StatusCode)
	}

	time.Sleep(250 * time.Millisecond)

	pollReq, _ := http.NewRequest(http.MethodGet, baseURL+"/mcp/events/subscriptions/"+sub.SubscriptionID+"/poll", nil)
	pollReq.Header.Set("Authorization", "Bearer "+secret)
	pollResp, err := http.DefaultClient.Do(pollReq)
	if err != nil {
		t.Fatalf("poll expired sub: %v", err)
	}
	_ = pollResp.Body.Close()
	if pollResp.StatusCode != http.StatusGone && pollResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expired poll status = %d, want 410 or 404", pollResp.StatusCode)
	}
}

func TestExternalMCPBatchRequestsDeferredExposureAndLargePayloads(t *testing.T) {
	t.Parallel()
	h, srv := serveExternalHarness(t, mcpserver.Config{})
	endpoint := srv.ExternalURL()
	thread := h.CreateThread("Batch Target", withModes(domain.RuntimeModeAuto, domain.InteractionModeDefault)).Thread.ID
	_, readSecret := issueExternalToken(t, h, domain.ExternalMCPScopeReadOnly, "ro-batch")
	_, writeSecret := issueExternalToken(t, h, domain.ExternalMCPScopeWorkspaceWrite, "ww-batch")

	postRPC := func(secret, exposure string, body []byte) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+secret)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if exposure != "" {
			req.Header.Set(provider.ToolExposureHeader, exposure)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("post %s: %v", endpoint, err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read response: %v", err)
		}
		return resp.StatusCode, raw
	}

	roBatch, _ := json.Marshal([]map[string]any{
		{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "xo_thread_send",
				"arguments": map[string]any{"threadId": string(thread), "message": "batch-bypass"},
			},
		},
	})
	status, raw := postRPC(readSecret, "", roBatch)
	if status != http.StatusOK || !strings.Contains(string(raw), string(mcpserver.ErrCodeCapabilityDenied)) {
		t.Fatalf("read-only batch call should return capability denied, got status=%d body=%s", status, raw)
	}
	proj, _, err := h.Engine.Threads.GetThreadProjection(context.Background(), thread)
	if err != nil {
		t.Fatalf("GetThreadProjection: %v", err)
	}
	if len(proj.Messages) != 0 {
		t.Fatalf("read-only batch request mutated thread messages: %+v", proj.Messages)
	}

	wwBatch, _ := json.Marshal([]map[string]any{
		{
			"jsonrpc": "2.0",
			"id":      2,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "xo_project_clone",
				"arguments": map[string]any{"url": "https://example.com/a.git", "destinationPath": filepath.Join(t.TempDir(), "clone")},
			},
		},
	})
	status, raw = postRPC(writeSecret, "", wwBatch)
	if status != http.StatusOK || !strings.Contains(string(raw), string(mcpserver.ErrCodeCapabilityDenied)) {
		t.Fatalf("workspace-write batch host call should return capability denied, got status=%d body=%s", status, raw)
	}

	listBatch, _ := json.Marshal([]map[string]any{
		{"jsonrpc": "2.0", "id": 3, "method": "tools/list"},
	})
	status, raw = postRPC(readSecret, "deferred", listBatch)
	if status != http.StatusOK {
		t.Fatalf("batched tools/list status = %d, body=%s", status, raw)
	}
	if strings.Contains(string(raw), `"xo_thread_send"`) {
		t.Fatalf("batched tools/list leaked denied tool to read-only caller: %s", raw)
	}
	if strings.Contains(string(raw), `"xo_project_list"`) {
		t.Fatalf("batched tools/list bypassed deferred exposure filtering: %s", raw)
	}
	if !strings.Contains(string(raw), `"orchestrator_capabilities"`) {
		t.Fatalf("batched tools/list missing direct tool orchestrator_capabilities: %s", raw)
	}

	largeMsg := strings.Repeat("x", (1<<20)+4096)
	largeCall, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "xo_thread_send",
			"arguments": map[string]any{"threadId": string(thread), "message": largeMsg},
		},
	})
	status, raw = postRPC(readSecret, "", largeCall)
	if status != http.StatusOK || !strings.Contains(string(raw), string(mcpserver.ErrCodeCapabilityDenied)) {
		t.Fatalf("oversized read-only call should return capability denied, got status=%d body=%s", status, raw)
	}
	status, raw = postRPC(writeSecret, "", largeCall)
	if status != http.StatusOK || strings.Contains(string(raw), `"isError":true`) || strings.Contains(string(raw), `"error":`) {
		t.Fatalf("oversized workspace-write call failed (possible body truncation): status=%d body=%s", status, raw)
	}
	proj, _, err = h.Engine.Threads.GetThreadProjection(context.Background(), thread)
	if err != nil {
		t.Fatalf("GetThreadProjection after large send: %v", err)
	}
	if len(proj.Messages) == 0 || len(proj.Messages[0].Text) != len(largeMsg) {
		gotLen := 0
		if len(proj.Messages) > 0 {
			gotLen = len(proj.Messages[0].Text)
		}
		t.Fatalf("large message length = %d, want %d", gotLen, len(largeMsg))
	}
}

func TestExternalMCPScopeFailClosedAcrossExposureModesAndBatches(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, srv := serveExternalHarness(t, mcpserver.Config{})
	endpoint := srv.ExternalURL()
	_, readSecret := issueExternalToken(t, h, domain.ExternalMCPScopeReadOnly, "ro-fail-closed")
	_, writeSecret := issueExternalToken(t, h, domain.ExternalMCPScopeWorkspaceWrite, "ww-fail-closed")

	postRPC := func(secret, exposure string, payload any) (int, []byte) {
		t.Helper()
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+secret)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if exposure != "" {
			req.Header.Set(provider.ToolExposureHeader, exposure)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("post %s: %v", endpoint, err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read response: %v", err)
		}
		return resp.StatusCode, raw
	}

	initialProjects, err := h.Store.Projects().List(ctx, false)
	if err != nil {
		t.Fatalf("list initial projects: %v", err)
	}
	cloneDest := filepath.Join(t.TempDir(), "clone-denied")

	// 1. read-only token calling xo_project_create across direct, deferred-proxy (tool_call), and JSON-RPC batch array.
	for _, tc := range []struct {
		name     string
		exposure string
		payload  any
	}{
		{
			name: "direct",
			payload: map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"method":  "tools/call",
				"params": map[string]any{
					"name":      "xo_project_create",
					"arguments": map[string]any{"title": "scope-check-direct"},
				},
			},
		},
		{
			name:     "deferred-proxy tool_call",
			exposure: "deferred-proxy",
			payload: map[string]any{
				"jsonrpc": "2.0",
				"id":      2,
				"method":  "tools/call",
				"params": map[string]any{
					"name": mcpserver.ToolCallName,
					"arguments": map[string]any{
						"name":      "xo_project_create",
						"arguments": map[string]any{"title": "scope-check-deferred"},
					},
				},
			},
		},
		{
			name: "json-rpc batch array",
			payload: []map[string]any{
				{
					"jsonrpc": "2.0",
					"id":      3,
					"method":  "tools/call",
					"params": map[string]any{
						"name":      "xo_project_create",
						"arguments": map[string]any{"title": "scope-check-batch"},
					},
				},
			},
		},
	} {
		status, raw := postRPC(readSecret, tc.exposure, tc.payload)
		if status != http.StatusOK || !strings.Contains(string(raw), string(mcpserver.ErrCodeCapabilityDenied)) {
			t.Fatalf("read-only xo_project_create (%s): expected %s, got status=%d body=%s", tc.name, mcpserver.ErrCodeCapabilityDenied, status, raw)
		}
	}

	// Verify no project was created by any of the read-only attempts.
	afterROProjects, err := h.Store.Projects().List(ctx, false)
	if err != nil {
		t.Fatalf("list projects after read-only attempts: %v", err)
	}
	if len(afterROProjects) != len(initialProjects) {
		t.Fatalf("read-only xo_project_create mutated projects: got %d, want %d", len(afterROProjects), len(initialProjects))
	}

	// 2. Mixed JSON-RPC batch array: allowed read-only call succeeds while forbidden write call returns capability_denied.
	status, raw := postRPC(readSecret, "", []map[string]any{
		{
			"jsonrpc": "2.0",
			"id":      10,
			"method":  "tools/call",
			"params":  map[string]any{"name": "xo_project_list", "arguments": map[string]any{}},
		},
		{
			"jsonrpc": "2.0",
			"id":      11,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "xo_project_create",
				"arguments": map[string]any{"title": "scope-check-mixed-batch"},
			},
		},
	})
	if status != http.StatusOK {
		t.Fatalf("mixed batch status = %d, body=%s", status, raw)
	}
	var batchResponses []struct {
		ID     int             `json:"id"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(raw, &batchResponses); err != nil {
		t.Fatalf("unmarshal mixed batch response: %v (raw=%s)", err, raw)
	}
	if len(batchResponses) != 2 {
		t.Fatalf("mixed batch response count = %d, want 2 (raw=%s)", len(batchResponses), raw)
	}
	for _, item := range batchResponses {
		text := string(item.Result)
		switch item.ID {
		case 10:
			if strings.Contains(text, `"isError":true`) || !strings.Contains(text, string(h.Project.ID)) {
				t.Fatalf("mixed batch allowed xo_project_list failed: %s", text)
			}
		case 11:
			if !strings.Contains(text, string(mcpserver.ErrCodeCapabilityDenied)) {
				t.Fatalf("mixed batch forbidden xo_project_create expected %s, got: %s", mcpserver.ErrCodeCapabilityDenied, text)
			}
		default:
			t.Fatalf("unexpected batch response id %d", item.ID)
		}
	}

	// 3. workspace-write token calling xo_project_clone across direct, deferred-proxy (tool_call), and JSON-RPC batch array.
	cloneArgs := map[string]any{"url": "https://example.com/a.git", "destinationPath": cloneDest}
	for _, tc := range []struct {
		name     string
		exposure string
		payload  any
	}{
		{
			name: "direct",
			payload: map[string]any{
				"jsonrpc": "2.0",
				"id":      20,
				"method":  "tools/call",
				"params":  map[string]any{"name": "xo_project_clone", "arguments": cloneArgs},
			},
		},
		{
			name:     "deferred-proxy tool_call",
			exposure: "deferred-proxy",
			payload: map[string]any{
				"jsonrpc": "2.0",
				"id":      21,
				"method":  "tools/call",
				"params": map[string]any{
					"name":      mcpserver.ToolCallName,
					"arguments": map[string]any{"name": "xo_project_clone", "arguments": cloneArgs},
				},
			},
		},
		{
			name: "json-rpc batch array",
			payload: []map[string]any{
				{
					"jsonrpc": "2.0",
					"id":      22,
					"method":  "tools/call",
					"params":  map[string]any{"name": "xo_project_clone", "arguments": cloneArgs},
				},
			},
		},
	} {
		status, raw := postRPC(writeSecret, tc.exposure, tc.payload)
		if status != http.StatusOK || !strings.Contains(string(raw), string(mcpserver.ErrCodeCapabilityDenied)) {
			t.Fatalf("workspace-write xo_project_clone (%s): expected %s, got status=%d body=%s", tc.name, mcpserver.ErrCodeCapabilityDenied, status, raw)
		}
	}

	// 4. deferred-proxy tool_call preserves thread_credential_required for thread-only tools and allows permitted tools.
	status, raw = postRPC(readSecret, "deferred-proxy", map[string]any{
		"jsonrpc": "2.0",
		"id":      30,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      mcpserver.ToolCallName,
			"arguments": map[string]any{"name": "send_to_user", "arguments": map[string]any{"message": "hi"}},
		},
	})
	if status != http.StatusOK || !strings.Contains(string(raw), string(mcpserver.ErrCodeThreadCredentialRequired)) {
		t.Fatalf("read-only deferred-proxy send_to_user: expected %s, got status=%d body=%s", mcpserver.ErrCodeThreadCredentialRequired, status, raw)
	}
	status, raw = postRPC(readSecret, "deferred-proxy", map[string]any{
		"jsonrpc": "2.0",
		"id":      31,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      mcpserver.ToolCallName,
			"arguments": map[string]any{"name": "xo_project_list", "arguments": map[string]any{}},
		},
	})
	if status != http.StatusOK || strings.Contains(string(raw), `"isError":true`) || !strings.Contains(string(raw), string(h.Project.ID)) {
		t.Fatalf("read-only deferred-proxy xo_project_list should succeed, got status=%d body=%s", status, raw)
	}

	// 5. deferred tool_search filters out forbidden tools for both read-only and workspace-write tokens.
	roDeferredSess := agent(t, &mcp.StreamableClientTransport{
		Endpoint:             endpoint,
		HTTPClient:           &http.Client{Transport: headerTransport{auth: "Bearer " + readSecret, exposure: "deferred"}},
		DisableStandaloneSSE: true,
	})
	roSearch := reply[struct {
		Tools []mcpserver.ListedTool `json:"tools"`
	}](t, roDeferredSess, mcpserver.ToolSearchName, map[string]any{"query": "xo_project_create xo_project_clone xo_project_list"})
	roFound := make([]string, 0, len(roSearch.Tools))
	for _, tool := range roSearch.Tools {
		roFound = append(roFound, tool.Name)
	}
	if slices.Contains(roFound, "xo_project_create") || slices.Contains(roFound, "xo_project_clone") {
		t.Fatalf("read-only tool_search exposed forbidden tools: %v", roFound)
	}
	if !slices.Contains(roFound, "xo_project_list") {
		t.Fatalf("read-only tool_search missing allowed tool xo_project_list: %v", roFound)
	}

	wwDeferredSess := agent(t, &mcp.StreamableClientTransport{
		Endpoint:             endpoint,
		HTTPClient:           &http.Client{Transport: headerTransport{auth: "Bearer " + writeSecret, exposure: "deferred"}},
		DisableStandaloneSSE: true,
	})
	wwSearch := reply[struct {
		Tools []mcpserver.ListedTool `json:"tools"`
	}](t, wwDeferredSess, mcpserver.ToolSearchName, map[string]any{"query": "xo_project_create xo_project_clone"})
	wwFound := make([]string, 0, len(wwSearch.Tools))
	for _, tool := range wwSearch.Tools {
		wwFound = append(wwFound, tool.Name)
	}
	if slices.Contains(wwFound, "xo_project_clone") {
		t.Fatalf("workspace-write tool_search exposed host-only tool xo_project_clone: %v", wwFound)
	}
	if !slices.Contains(wwFound, "xo_project_create") {
		t.Fatalf("workspace-write tool_search missing allowed tool xo_project_create: %v", wwFound)
	}
}

func TestExternalMCPThreadConfigureEnforcesModeCeilingAndModelOptions(t *testing.T) {
	t.Parallel()
	modeOption := provider.ModelOptionDescriptor{
		ID:      "mode",
		Role:    provider.ModelOptionRoleMode,
		Kind:    provider.ModelOptionSelect,
		Choices: []provider.ModelOptionChoice{{ID: "default"}, {ID: "bypassPermissions"}},
	}
	effortOption := provider.ModelOptionDescriptor{
		ID:      "effort",
		Kind:    provider.ModelOptionSelect,
		Choices: []provider.ModelOptionChoice{{ID: "low"}, {ID: "high"}},
	}
	h, srv := serveExternalHarness(t, mcpserver.Config{}, func(h *testkit.ScenarioHarness, b *mcpserver.Backend) {
		b.Providers = func(ctx context.Context) []provider.ProbeResult {
			probe := h.Mock.Probe(ctx)
			for i := range probe.Models {
				probe.Models[i].Options = []provider.ModelOptionDescriptor{modeOption, effortOption}
			}
			return []provider.ProbeResult{probe}
		}
	})
	endpoint := srv.ExternalURL()
	fullThread := h.CreateThread("Full Target", withModes(domain.RuntimeModeFullAccess, domain.InteractionModeDefault)).Thread.ID
	autoThread := h.CreateThread("Auto Target", withModes(domain.RuntimeModeAuto, domain.InteractionModeDefault)).Thread.ID
	_, writeSecret := issueExternalToken(t, h, domain.ExternalMCPScopeWorkspaceWrite, "writer")
	_, fullSecret := issueExternalToken(t, h, domain.ExternalMCPScopeFullAccess, "admin")

	writeSess := externalSession(t, endpoint, writeSecret)
	fullSess := externalSession(t, endpoint, fullSecret)
	instance := string(h.Mock.InstanceID())

	if text, failed := call(t, writeSess, "xo_thread_configure", map[string]any{
		"threadId": string(fullThread),
		"modelSelection": map[string]any{
			"instanceId": instance,
			"model":      "mock-model-1",
			"options":    map[string]any{"effort": "high"},
		},
	}); !failed || !strings.Contains(text, string(mcpserver.ErrCodeRuntimeModeEscalation)) {
		t.Fatalf("workspace-write configured a full-access thread: failed=%v text=%s", failed, text)
	}

	if text, failed := call(t, writeSess, "xo_thread_configure", map[string]any{
		"threadId": string(autoThread),
		"modelSelection": map[string]any{
			"instanceId": instance,
			"model":      "mock-model-1",
			"options":    map[string]any{"mode": "bypassPermissions"},
		},
	}); !failed || !strings.Contains(text, string(mcpserver.ErrCodeRuntimeModeEscalation)) {
		t.Fatalf("workspace-write set ModelOptionRoleMode option: failed=%v text=%s", failed, text)
	}

	if text, failed := call(t, writeSess, "xo_thread_configure", map[string]any{
		"threadId": string(autoThread),
		"modelSelection": map[string]any{
			"instanceId": instance,
			"model":      "mock-model-1",
			"options":    map[string]any{"effort": "high"},
		},
	}); failed {
		t.Fatalf("workspace-write should configure non-mode option on auto thread: %s", text)
	}

	if text, failed := call(t, fullSess, "xo_thread_configure", map[string]any{
		"threadId": string(fullThread),
		"modelSelection": map[string]any{
			"instanceId": instance,
			"model":      "mock-model-1",
			"options":    map[string]any{"mode": "bypassPermissions"},
		},
	}); failed {
		t.Fatalf("full-access should configure full-access thread and mode option: %s", text)
	}
}

func TestExternalMCPWorkflowSignalEnforcesPermissions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, srv := serveExternalHarness(t, mcpserver.Config{})
	endpoint := srv.ExternalURL()
	_, writeSecret := issueExternalToken(t, h, domain.ExternalMCPScopeWorkspaceWrite, "writer")
	_, fullSecret := issueExternalToken(t, h, domain.ExternalMCPScopeFullAccess, "admin")
	writeSess := externalSession(t, endpoint, writeSecret)
	fullSess := externalSession(t, endpoint, fullSecret)

	runner := workflow.NewRunner(h.Store, nil)
	shellDef, err := workflow.Parse([]byte(`name: deploy-shell
steps:
  - id: gate
    type: wait
    channel: ship
  - id: run_cmd
    type: shell
    cmd: "printf ok"
`), "deploy-shell.yaml")
	if err != nil {
		t.Fatalf("Parse shellDef: %v", err)
	}
	shellRun, err := runner.Start(ctx, shellDef, h.Project.ID, h.RepoDir, nil, "")
	if err != nil {
		t.Fatalf("Start shellRun: %v", err)
	}

	fullAgentDef, err := workflow.Parse([]byte(`name: deploy-full-agent
steps:
  - id: gate
    type: wait
    channel: go
  - id: act
    type: agent
    runtime_mode: full-access
    prompt: "deploy"
`), "deploy-full-agent.yaml")
	if err != nil {
		t.Fatalf("Parse fullAgentDef: %v", err)
	}
	fullAgentRun, err := runner.Start(ctx, fullAgentDef, h.Project.ID, h.RepoDir, nil, "")
	if err != nil {
		t.Fatalf("Start fullAgentRun: %v", err)
	}

	safeDef, err := workflow.Parse([]byte(`name: safe-wait
steps:
  - id: gate
    type: wait
    channel: done
`), "safe-wait.yaml")
	if err != nil {
		t.Fatalf("Parse safeDef: %v", err)
	}
	safeRun, err := runner.Start(ctx, safeDef, h.Project.ID, h.RepoDir, nil, "")
	if err != nil {
		t.Fatalf("Start safeRun: %v", err)
	}

	if text, failed := call(t, writeSess, "xo_workflow", map[string]any{
		"action": "signal", "runId": string(shellRun.ID), "wait": "gate", "value": "go",
	}); !failed || !strings.Contains(text, string(mcpserver.ErrCodeRuntimeModeEscalation)) {
		t.Fatalf("workspace-write signaled shell workflow: failed=%v text=%s", failed, text)
	}
	if text, failed := call(t, writeSess, "xo_workflow", map[string]any{
		"action": "signal", "runId": string(fullAgentRun.ID), "wait": "gate", "value": "go",
	}); !failed || !strings.Contains(text, string(mcpserver.ErrCodeRuntimeModeEscalation)) {
		t.Fatalf("workspace-write signaled full-access agent workflow: failed=%v text=%s", failed, text)
	}
	if text, failed := call(t, writeSess, "xo_workflow", map[string]any{
		"action": "signal", "workflow": "deploy-shell", "channel": "future-channel", "value": "go",
	}); !failed || !strings.Contains(text, string(mcpserver.ErrCodeRuntimeModeEscalation)) {
		t.Fatalf("workspace-write buffered wildcard channel signal: failed=%v text=%s", failed, text)
	}

	safeRes := reply[struct{ Run domain.WorkflowRun }](t, writeSess, "xo_workflow", map[string]any{
		"action": "signal", "runId": string(safeRun.ID), "wait": "gate", "value": "ok",
	})
	if safeRes.Run.Status != domain.WorkflowRunCompleted {
		t.Fatalf("workspace-write safe workflow status = %s, want completed", safeRes.Run.Status)
	}

	fullRes := reply[struct{ Run domain.WorkflowRun }](t, fullSess, "xo_workflow", map[string]any{
		"action": "signal", "runId": string(shellRun.ID), "wait": "gate", "value": "ok",
	})
	if fullRes.Run.Status != domain.WorkflowRunCompleted {
		t.Fatalf("full-access shell workflow status = %s, want completed", fullRes.Run.Status)
	}
}

func TestExternalMCPSettleRespectsTrustedRepoSettleScripts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, srv := serveExternalHarness(t, mcpserver.Config{})
	repoTOML := "[[scripts]]\nname = \"cleanup\"\ncommand = \"true\"\nsettle = true\n"
	if err := os.WriteFile(config.RepoConfigPath(h.RepoDir), []byte(repoTOML), 0o600); err != nil {
		t.Fatalf("write xocode.toml: %v", err)
	}
	_, repoHash, found, err := config.LoadRepoConfig(h.RepoDir)
	if err != nil || !found {
		t.Fatalf("LoadRepoConfig: found=%v err=%v", found, err)
	}
	project := h.Project
	project.TrustedRepoScripts = &domain.RepoScriptTrust{ScriptsHash: repoHash, TrustedAt: time.Now().UTC()}
	if err := h.Engine.Projects.UpdateProject(ctx, project); err != nil {
		t.Fatalf("UpdateProject: %v", err)
	}

	target := h.CreateThread("Repo Settle Target", withModes(domain.RuntimeModeAuto, domain.InteractionModeDefault)).Thread.ID
	_, writeSecret := issueExternalToken(t, h, domain.ExternalMCPScopeWorkspaceWrite, "writer")
	_, fullSecret := issueExternalToken(t, h, domain.ExternalMCPScopeFullAccess, "admin")

	writeSess := externalSession(t, srv.ExternalURL(), writeSecret)
	if text, failed := call(t, writeSess, "xo_thread_organize", map[string]any{
		"threadId": string(target), "action": "settle",
	}); !failed || !strings.Contains(text, string(mcpserver.ErrCodeCapabilityDenied)) {
		t.Fatalf("workspace-write settled thread with trusted xocode.toml settle script: failed=%v text=%s", failed, text)
	}

	fullSess := externalSession(t, srv.ExternalURL(), fullSecret)
	if text, failed := call(t, fullSess, "xo_thread_organize", map[string]any{
		"threadId": string(target), "action": "settle",
	}); failed {
		t.Fatalf("full-access could not settle thread with trusted xocode.toml settle script: %s", text)
	}
}

func TestExternalMCPPollWakesImmediatelyOnDeleteRevokeAndShutdown(t *testing.T) {
	t.Parallel()
	h, srv := serveExternalHarness(t, mcpserver.Config{ExternalAddr: "127.0.0.1:0"})
	baseURL := strings.TrimSuffix(srv.ExternalURL(), "/mcp")

	createSub := func(secret string) string {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, baseURL+"/mcp/events/subscriptions", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+secret)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("create sub: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create sub status = %d", resp.StatusCode)
		}
		var out struct {
			SubscriptionID string `json:"subscriptionId"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out.SubscriptionID
	}

	startLongPoll := func(secret, subID string) <-chan int {
		ch := make(chan int, 1)
		go func() {
			req, _ := http.NewRequest(http.MethodGet, baseURL+"/mcp/events/subscriptions/"+subID+"/poll?waitMs=30000", nil)
			req.Header.Set("Authorization", "Bearer "+secret)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				ch <- -1
				return
			}
			_ = resp.Body.Close()
			ch <- resp.StatusCode
		}()
		time.Sleep(50 * time.Millisecond)
		return ch
	}

	awaitStatus := func(label string, ch <-chan int, want int) {
		t.Helper()
		select {
		case got := <-ch:
			if got != want {
				t.Fatalf("%s: poll status = %d, want %d", label, got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: long-poll did not wake up promptly", label)
		}
	}

	tok1, secret1 := issueExternalToken(t, h, domain.ExternalMCPScopeReadOnly, "poll-del-revoke")
	subDel := createSub(secret1)
	delCh := startLongPoll(secret1, subDel)
	delReq, _ := http.NewRequest(http.MethodDelete, baseURL+"/mcp/events/subscriptions/"+subDel, nil)
	delReq.Header.Set("Authorization", "Bearer "+secret1)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatalf("delete sub: %v", err)
	}
	_ = delResp.Body.Close()
	awaitStatus("delete subscription", delCh, http.StatusGone)

	subRevoke := createSub(secret1)
	revCh := startLongPoll(secret1, subRevoke)
	if revoked, err := srv.RevokeExternalToken(context.Background(), tok1.ID); err != nil || !revoked {
		t.Fatalf("RevokeExternalToken: revoked=%v err=%v", revoked, err)
	}
	awaitStatus("revoke token", revCh, http.StatusGone)

	_, secret2 := issueExternalToken(t, h, domain.ExternalMCPScopeReadOnly, "poll-shutdown")
	subShutdown := createSub(secret2)
	shutCh := startLongPoll(secret2, subShutdown)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Server.Shutdown blocked on long-poll: %v", err)
	}
	awaitStatus("server shutdown", shutCh, http.StatusGone)
}

func TestExternalMCPIssueLinksEnforceCallerCeiling(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, srv := serveExternalHarness(t, mcpserver.Config{})
	endpoint := srv.ExternalURL()

	fullThread := h.CreateThread("Full Target", withModes(domain.RuntimeModeFullAccess, domain.InteractionModeDefault)).Thread.ID
	autoThread := h.CreateThread("Auto Target", withModes(domain.RuntimeModeAuto, domain.InteractionModeDefault)).Thread.ID
	_, writeSecret := issueExternalToken(t, h, domain.ExternalMCPScopeWorkspaceWrite, "writer")
	_, fullSecret := issueExternalToken(t, h, domain.ExternalMCPScopeFullAccess, "admin")

	writeSess := externalSession(t, endpoint, writeSecret)
	fullSess := externalSession(t, endpoint, fullSecret)

	existingURL := "https://github.com/example/repo/issues/1"
	otherURL := "https://github.com/example/repo/issues/2"

	if text, failed := call(t, fullSess, "link_issue", map[string]any{
		"threadId": string(fullThread), "url": existingURL,
	}); failed {
		t.Fatalf("full-access link_issue on full-access thread failed: %s", text)
	}

	for _, tc := range []struct {
		tool string
		url  string
	}{
		{"link_issue", otherURL},
		{"unlink_issue", existingURL},
	} {
		if text, failed := call(t, writeSess, tc.tool, map[string]any{
			"threadId": string(fullThread), "url": tc.url,
		}); !failed || !strings.Contains(text, string(mcpserver.ErrCodeRuntimeModeEscalation)) {
			t.Fatalf("workspace-write %s on full-access thread = (failed=%v, %s), want %s", tc.tool, failed, text, mcpserver.ErrCodeRuntimeModeEscalation)
		}
	}

	fullIssues, err := h.Store.ThreadLinks().ListIssues(ctx, fullThread)
	if err != nil {
		t.Fatalf("ListIssues: %v", err)
	}
	if len(fullIssues) != 1 || fullIssues[0].URL != existingURL {
		t.Fatalf("blocked external calls mutated full-access thread issue links: %+v", fullIssues)
	}

	if text, failed := call(t, writeSess, "link_issue", map[string]any{
		"threadId": string(autoThread), "url": otherURL,
	}); failed {
		t.Fatalf("workspace-write link_issue on auto thread failed: %s", text)
	}
	if text, failed := call(t, writeSess, "unlink_issue", map[string]any{
		"threadId": string(autoThread), "url": otherURL,
	}); failed {
		t.Fatalf("workspace-write unlink_issue on auto thread failed: %s", text)
	}

	if text, failed := call(t, fullSess, "unlink_issue", map[string]any{
		"threadId": string(fullThread), "url": existingURL,
	}); failed {
		t.Fatalf("full-access unlink_issue on full-access thread failed: %s", text)
	}
}
