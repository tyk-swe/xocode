package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
)

func newBenchServer(b *testing.B) (*Server, string, string) {
	b.Helper()
	srv := New(Config{RunDir: b.TempDir()})
	backend := Backend{
		Config: func() config.Config {
			return config.Config{
				EnvironmentID:    "env-bench",
				EnvironmentLabel: "bench",
			}
		},
	}
	if err := srv.Serve(backend); err != nil {
		b.Fatalf("Serve: %v", err)
	}
	b.Cleanup(func() { _ = srv.Close() })
	ts, ok := srv.Grant(orchestrator.ToolGrantRequest{
		SessionID: "sess-bench",
		ThreadID:  "thread-bench",
	})
	if !ok {
		b.Fatal("Grant returned ok=false")
	}
	return srv, ts.URL, ts.Authorization()
}

func BenchmarkStatelessMCPToolsCall(b *testing.B) {
	_, endpoint, auth := newBenchServer(b)
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "xo_environment_read",
			"arguments": map[string]any{},
		},
	})
	if err != nil {
		b.Fatalf("marshal: %v", err)
	}
	client := &http.Client{}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			b.Fatalf("new request: %v", err)
		}
		req.Header.Set("Authorization", auth)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := client.Do(req)
		if err != nil {
			b.Fatalf("do request: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			b.Fatalf("status = %d, want 200", resp.StatusCode)
		}
	}
}

func BenchmarkStatelessMCPToolsList(b *testing.B) {
	_, endpoint, auth := newBenchServer(b)
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/list",
		"params":  map[string]any{},
	})
	if err != nil {
		b.Fatalf("marshal: %v", err)
	}
	client := &http.Client{}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			b.Fatalf("new request: %v", err)
		}
		req.Header.Set("Authorization", auth)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := client.Do(req)
		if err != nil {
			b.Fatalf("do request: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			b.Fatalf("status = %d, want 200", resp.StatusCode)
		}
	}
}

func BenchmarkCallPeerForwarded(b *testing.B) {
	srv, _, _ := newBenchServer(b)
	ctx := context.Background()
	input := domain.PeerMCPCallInput{
		ToolName:  "xo_environment_read",
		Arguments: json.RawMessage(`{}`),
		HopCount:  1,
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		res, err := srv.CallPeerForwarded(ctx, config.PairingScopeReadOnly, input)
		if err != nil {
			b.Fatalf("CallPeerForwarded: %v", err)
		}
		if res.IsError {
			b.Fatalf("CallPeerForwarded returned error: %s", res.Content)
		}
	}
}

func TestSharedMCPServerIsolatesConcurrentCallers(t *testing.T) {
	srv := New(Config{RunDir: t.TempDir(), ExternalAddr: "127.0.0.1:0"})
	backend := Backend{
		Config: func() config.Config {
			return config.Config{
				EnvironmentID:    "env-test",
				EnvironmentLabel: "test",
			}
		},
	}
	if err := srv.Serve(backend); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	topLevel, ok := srv.Grant(orchestrator.ToolGrantRequest{
		SessionID: "sess-top",
		ThreadID:  "thread-top",
	})
	if !ok {
		t.Fatal("Grant top-level returned ok=false")
	}
	subagent, ok := srv.Grant(orchestrator.ToolGrantRequest{
		SessionID:  "sess-sub",
		ThreadID:   "thread-sub",
		IsSubagent: true,
	})
	if !ok {
		t.Fatal("Grant subagent returned ok=false")
	}

	post := func(auth, exposure string, payload any) (int, []byte) {
		t.Helper()
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		req, err := http.NewRequest(http.MethodPost, topLevel.URL, bytes.NewReader(body))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Authorization", auth)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if exposure != "" {
			req.Header.Set(provider.ToolExposureHeader, exposure)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("do request: %v", err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		return resp.StatusCode, raw
	}

	listToolNames := func(auth, exposure string) map[string]bool {
		t.Helper()
		status, raw := post(auth, exposure, map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/list",
			"params":  map[string]any{},
		})
		if status != http.StatusOK {
			t.Fatalf("tools/list status = %d, body = %s", status, raw)
		}
		var resp struct {
			Result struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			} `json:"result"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			t.Fatalf("unmarshal tools/list: %v (raw=%s)", err, raw)
		}
		names := make(map[string]bool, len(resp.Result.Tools))
		for _, tool := range resp.Result.Tools {
			names[tool.Name] = true
		}
		return names
	}

	normalTools := listToolNames(topLevel.Authorization(), "")
	if normalTools[ToolSearchName] || normalTools[ToolCallName] {
		t.Fatalf("normal mode should hide %s and %s", ToolSearchName, ToolCallName)
	}
	if !normalTools["xo_environment_read"] || !normalTools["delegate_task"] {
		t.Fatalf("normal top-level mode missing expected tools")
	}
	if normalTools["pull_request_read"] {
		t.Fatalf("normal mode should hide pull_request_read when forge is unavailable")
	}

	subTools := listToolNames(subagent.Authorization(), "")
	if subTools["delegate_task"] {
		t.Fatalf("subagent should not see delegate_task")
	}
	if !subTools["xo_environment_read"] {
		t.Fatalf("subagent missing xo_environment_read")
	}

	deferredTools := listToolNames(topLevel.Authorization(), "deferred")
	if !deferredTools[ToolSearchName] || deferredTools[ToolCallName] {
		t.Fatalf("deferred mode should expose %s only, got search=%v call=%v", ToolSearchName, deferredTools[ToolSearchName], deferredTools[ToolCallName])
	}

	proxyTools := listToolNames(topLevel.Authorization(), "deferred-proxy")
	if !proxyTools[ToolSearchName] || !proxyTools[ToolCallName] {
		t.Fatalf("deferred-proxy mode should expose %s and %s", ToolSearchName, ToolCallName)
	}

	for _, tc := range []struct {
		name     string
		auth     string
		exposure string
		tool     string
	}{
		{name: "tool_search rejected in normal mode", auth: topLevel.Authorization(), exposure: "", tool: ToolSearchName},
		{name: "tool_call rejected in normal mode", auth: topLevel.Authorization(), exposure: "", tool: ToolCallName},
		{name: "tool_call rejected in deferred mode", auth: topLevel.Authorization(), exposure: "deferred", tool: ToolCallName},
		{name: "disabled tool rejected for subagent", auth: subagent.Authorization(), exposure: "", tool: "delegate_task"},
		{name: "forge tool rejected when unavailable", auth: topLevel.Authorization(), exposure: "", tool: "pull_request_read"},
	} {
		status, raw := post(tc.auth, tc.exposure, map[string]any{
			"jsonrpc": "2.0",
			"id":      2,
			"method":  "tools/call",
			"params":  map[string]any{"name": tc.tool, "arguments": map[string]any{}},
		})
		if status != http.StatusOK || !strings.Contains(string(raw), "unknown tool") {
			t.Fatalf("%s: status=%d body=%s, want unknown tool error", tc.name, status, raw)
		}
	}

	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			auth := topLevel.Authorization()
			exposure := ""
			if idx%3 == 1 {
				auth = subagent.Authorization()
			} else if idx%3 == 2 {
				exposure = "deferred-proxy"
			}
			status, raw := post(auth, exposure, map[string]any{
				"jsonrpc": "2.0",
				"id":      100 + idx,
				"method":  "tools/call",
				"params":  map[string]any{"name": "xo_environment_read", "arguments": map[string]any{}},
			})
			if status != http.StatusOK || !strings.Contains(string(raw), "env-test") {
				t.Errorf("concurrent tools/call %d failed: status=%d body=%s", idx, status, raw)
			}
		}(i)
	}
	wg.Wait()

	for range 5 {
		res, err := srv.CallPeerForwarded(t.Context(), config.PairingScopeReadOnly, domain.PeerMCPCallInput{
			ToolName:  "xo_environment_read",
			Arguments: json.RawMessage(`{}`),
			HopCount:  1,
		})
		if err != nil || res.IsError || !strings.Contains(res.Content, "env-test") {
			t.Fatalf("CallPeerForwarded failed: err=%v isError=%v content=%s", err, res.IsError, res.Content)
		}
	}
}
