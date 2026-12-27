package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/mock"
)

func openPeerLinkTestApp(t *testing.T) *App {
	t.Helper()
	home := t.TempDir()
	a, err := Open(context.Background(), WithHomeDir(home), WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
	if err != nil {
		t.Fatalf("Open app: %v", err)
	}
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	return a
}

func TestPeerProbeTimeoutAdaptsLoopbackVsRemote(t *testing.T) {
	t.Parallel()

	loopbackURLs := []string{
		"http://127.0.0.1:7420",
		"https://[::1]:7420",
		"https://localhost:7420",
		"http://dev.localhost:7420",
	}
	remoteURLs := []string{
		"https://100.64.0.1:7420",
		"https://buildbox.tailnet.ts.net:7420",
		"https://192.168.1.50:7420",
	}
	for _, u := range loopbackURLs {
		got := peerProbeTimeoutForURL(u)
		if got != peerLoopbackProbeTimeout {
			t.Fatalf("peerProbeTimeoutForURL(%q) = %v, want %v", u, got, peerLoopbackProbeTimeout)
		}
		for _, r := range remoteURLs {
			remoteTimeout := peerProbeTimeoutForURL(r)
			if remoteTimeout != peerRemoteProbeTimeout {
				t.Fatalf("peerProbeTimeoutForURL(%q) = %v, want %v", r, remoteTimeout, peerRemoteProbeTimeout)
			}
			if got >= remoteTimeout {
				t.Fatalf("expected loopback timeout (%v) < remote timeout (%v)", got, remoteTimeout)
			}
		}
	}
}

func TestSingleURLPeerRetriesForwardMCPToolAndProxyPeerHTTP(t *testing.T) {
	origBackoff := peerSingleURLBackoff
	origProbeBackoff := peerProbeRetryBackoff
	peerSingleURLBackoff = 5 * time.Millisecond
	peerProbeRetryBackoff = 5 * time.Millisecond
	t.Cleanup(func() {
		peerSingleURLBackoff = origBackoff
		peerProbeRetryBackoff = origProbeBackoff
	})

	var mcpCalls atomic.Int32
	var proxyStatusCalls atomic.Int32
	var proxyWriteCalls atomic.Int32

	peerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/PeerInfo"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Value":{"EnvironmentID":"env_peer_1","EnvironmentLabel":"peer1","GrantedScope":"operate","TokenID":"tok_1"}}`))
		case strings.HasSuffix(r.URL.Path, "/PeerMCPCall"):
			if mcpCalls.Add(1) == 1 {
				if hj, ok := w.(http.Hijacker); ok {
					conn, _, err := hj.Hijack()
					if err == nil {
						_ = conn.Close()
						return
					}
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Value":{"Content":"projects-ok","IsError":false}}`))
		case strings.HasSuffix(r.URL.Path, "/status"):
			if proxyStatusCalls.Add(1) == 1 {
				if hj, ok := w.(http.Hijacker); ok {
					conn, _, err := hj.Hijack()
					if err == nil {
						_ = conn.Close()
						return
					}
				}
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case strings.HasSuffix(r.URL.Path, "/SendPrompt"):
			proxyWriteCalls.Add(1)
			if hj, ok := w.(http.Hijacker); ok {
				conn, _, err := hj.Hijack()
				if err == nil {
					_ = conn.Close()
					return
				}
			}
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(peerSrv.Close)

	ctx := context.Background()
	a := openPeerLinkTestApp(t)
	link, err := a.AddPeerLink(ctx, domain.PeerLinkAddInput{
		Name:          "peer1",
		CandidateURLs: []string{peerSrv.URL},
		Token:         "xop_test_token",
	})
	if err != nil {
		t.Fatalf("AddPeerLink: %v", err)
	}

	mcpRes, err := a.ForwardMCPTool(ctx, domain.PeerMCPCallInput{
		EnvironmentID: link.EnvironmentID,
		ToolName:      "xo_project_list",
		Arguments:     json.RawMessage(`{}`),
		HopCount:      1,
	})
	if err != nil {
		t.Fatalf("ForwardMCPTool should succeed on retry: %v", err)
	}
	if mcpRes.Content != "projects-ok" {
		t.Fatalf("ForwardMCPTool content = %q, want projects-ok", mcpRes.Content)
	}
	if mcpCalls.Load() != 2 {
		t.Fatalf("expected 2 PeerMCPCall attempts, got %d", mcpCalls.Load())
	}
	stored, found, err := a.ResolvePeerLink(ctx, "peer1")
	if err != nil || !found {
		t.Fatalf("ResolvePeerLink: found=%v err=%v", found, err)
	}
	if stored.Status == domain.PeerLinkStatusUnreachable {
		t.Fatalf("expected peer link not to be marked unreachable after retry succeeded, got %+v", stored)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/peer/peer1/status", bytes.NewReader(nil))
	a.ProxyPeerHTTP(ctx, "peer1", "status", config.PairingScopeReadOnly, req, rec)
	if rec.Code != http.StatusOK {
		t.Fatalf("ProxyPeerHTTP(status) code = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if proxyStatusCalls.Load() != 2 {
		t.Fatalf("expected 2 proxy status attempts, got %d", proxyStatusCalls.Load())
	}
	stored, found, err = a.ResolvePeerLink(ctx, "peer1")
	if err != nil || !found || stored.Status == domain.PeerLinkStatusUnreachable {
		t.Fatalf("expected peer link to stay healthy after ProxyPeerHTTP retry, found=%v err=%v status=%q", found, err, stored.Status)
	}

	writeRec := httptest.NewRecorder()
	writeReq := httptest.NewRequest(http.MethodPost, "/v1/peer/peer1/SendPrompt", bytes.NewReader([]byte(`{"text":"hi"}`)))
	a.ProxyPeerHTTP(ctx, "peer1", "SendPrompt", config.PairingScopeOperate, writeReq, writeRec)
	if writeRec.Code != http.StatusBadGateway {
		t.Fatalf("ProxyPeerHTTP(SendPrompt) code = %d, want 502", writeRec.Code)
	}
	if proxyWriteCalls.Load() != 1 {
		t.Fatalf("non-idempotent write after EOF must not retry, got %d attempts", proxyWriteCalls.Load())
	}

	fallback := httptest.NewServer(peerSrv.Config.Handler)
	t.Cleanup(fallback.Close)
	if _, err := a.AddPeerLink(ctx, domain.PeerLinkAddInput{
		Name: link.Name, CandidateURLs: []string{peerSrv.URL, fallback.URL}, Token: "xop_test_token",
	}); err != nil {
		t.Fatalf("link with alternate address: %v", err)
	}
	proxyWriteCalls.Store(0)
	multiReq := httptest.NewRequest(http.MethodPost, "/v1/peer/peer1/SendPrompt", strings.NewReader(`{"text":"hi"}`))
	a.ProxyPeerHTTP(ctx, link.Name, "SendPrompt", config.PairingScopeOperate, multiReq, httptest.NewRecorder())
	if calls := proxyWriteCalls.Load(); calls != 1 {
		t.Fatalf("write replayed across alternate peer addresses after EOF, got %d attempts", calls)
	}
}

func TestProxyPeerHTTPNDJSONAbruptCloseEmitsDisconnectSignal(t *testing.T) {
	peerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/PeerInfo"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Value":{"EnvironmentID":"env_stream_1","EnvironmentLabel":"stream-peer","GrantedScope":"read-only","TokenID":"tok_s"}}`))
		case strings.HasSuffix(r.URL.Path, "/events"):
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "no hijack", http.StatusInternalServerError)
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			firstLine := "{\"Sequence\":1,\"Event\":{\"Type\":\"notice\",\"Message\":\"hello\"}}\n"
			_, _ = rw.WriteString("HTTP/1.1 200 OK\r\n")
			_, _ = rw.WriteString("Content-Type: application/x-ndjson\r\n")
			_, _ = rw.WriteString("Transfer-Encoding: chunked\r\n\r\n")
			_, _ = rw.WriteString("3f\r\n" + firstLine + "\r\n")
			_ = rw.Flush()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(peerSrv.Close)

	ctx := context.Background()
	a := openPeerLinkTestApp(t)
	if _, err := a.AddPeerLink(ctx, domain.PeerLinkAddInput{
		Name:          "stream-peer",
		CandidateURLs: []string{peerSrv.URL},
		Token:         "xop_stream_token",
	}); err != nil {
		t.Fatalf("AddPeerLink: %v", err)
	}

	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.ProxyPeerHTTP(r.Context(), "stream-peer", "events", config.PairingScopeReadOnly, r, w)
	}))
	t.Cleanup(proxySrv.Close)

	resp, err := http.Post(proxySrv.URL, "application/json", nil)
	if err != nil {
		t.Fatalf("POST proxy NDJSON: %v", err)
	}
	defer resp.Body.Close()

	var lines []string
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" {
			lines = append(lines, line)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan proxied NDJSON: %v", err)
	}
	if len(lines) < 2 {
		t.Fatalf("expected original frame plus disconnect event line, got %d lines: %v", len(lines), lines)
	}
	var disconnectEv peerStreamDisconnectEvent
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &disconnectEv); err != nil {
		t.Fatalf("unmarshal disconnect event %q: %v", lines[len(lines)-1], err)
	}
	if disconnectEv.Type != PeerStreamDisconnectedEventType || disconnectEv.Error == "" {
		t.Fatalf("unexpected disconnect event: %+v", disconnectEv)
	}
	if gotTrailer := resp.Trailer.Get(PeerStreamErrorTrailer); gotTrailer == "" {
		t.Fatalf("expected non-empty %s trailer on abrupt upstream NDJSON close", PeerStreamErrorTrailer)
	}
}

func TestWaitRemoteTurnRetriesTransientErrorsAndClassifiesFinalErrors(t *testing.T) {
	t.Parallel()

	t.Run("transient drops exhaust round budget and return unreadable without error", func(t *testing.T) {
		t.Parallel()
		var calls int
		res, err := WaitRemoteTurn(context.Background(), RemoteTurnWaitOptions{
			MaxLostReadRounds: 4,
			RetryBaseBackoff:  time.Millisecond,
			RetryMaxBackoff:   2 * time.Millisecond,
		}, func(context.Context) RemoteTurnAttempt {
			calls++
			return RemoteTurnAttempt{
				StatusCode: 0,
				Err:        io.ErrUnexpectedEOF,
			}
		})
		if err != nil {
			t.Fatalf("expected nil fatal error on unreadable exhaustion, got %v", err)
		}
		if res.Status != RemoteTurnStatusUnreadable {
			t.Fatalf("status = %q, want %q", res.Status, RemoteTurnStatusUnreadable)
		}
		if calls != 4 || res.LostReadRounds != 4 {
			t.Fatalf("calls=%d lostReadRounds=%d, want 4", calls, res.LostReadRounds)
		}
	})

	t.Run("reaching peer resets lost-read counter before fresh drop", func(t *testing.T) {
		t.Parallel()
		var calls int
		res, err := WaitRemoteTurn(context.Background(), RemoteTurnWaitOptions{
			MaxLostReadRounds: 3,
			RetryBaseBackoff:  time.Millisecond,
			RetryMaxBackoff:   2 * time.Millisecond,
		}, func(context.Context) RemoteTurnAttempt {
			calls++
			switch calls {
			case 1, 2:
				return RemoteTurnAttempt{StatusCode: 0, Err: io.EOF}
			case 3:
				return RemoteTurnAttempt{StatusCode: http.StatusOK, ReachedPeer: true, Err: io.ErrUnexpectedEOF}
			case 4:
				return RemoteTurnAttempt{Done: true, ReachedPeer: true, StatusCode: http.StatusOK}
			default:
				return RemoteTurnAttempt{StatusCode: 0, Err: io.EOF}
			}
		})
		if err != nil {
			t.Fatalf("WaitRemoteTurn: %v", err)
		}
		if res.Status != RemoteTurnStatusCompleted || !res.ReachedPeer || calls != 4 {
			t.Fatalf("unexpected result: %+v (calls=%d)", res, calls)
		}
	})

	t.Run("final error fails immediately without retrying", func(t *testing.T) {
		t.Parallel()
		var calls int
		finalErr := errors.New("thread deleted")
		res, err := WaitRemoteTurn(context.Background(), RemoteTurnWaitOptions{
			MaxLostReadRounds: 4,
			RetryBaseBackoff:  time.Millisecond,
		}, func(context.Context) RemoteTurnAttempt {
			calls++
			return RemoteTurnAttempt{
				StatusCode: http.StatusNotFound,
				Err:        finalErr,
			}
		})
		if !errors.Is(err, finalErr) {
			t.Fatalf("err = %v, want %v", err, finalErr)
		}
		if res.Status != RemoteTurnStatusFailed || calls != 1 {
			t.Fatalf("expected immediate failure on final error, status=%q calls=%d", res.Status, calls)
		}
	})
}

func TestAppWaitPeerTurnDoesNotCancelRemoteTurnOnUnreadable(t *testing.T) {
	var waitCalls atomic.Int32
	var cancelCalls atomic.Int32

	peerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/PeerInfo"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Value":{"EnvironmentID":"env_wait_1","EnvironmentLabel":"wait-peer","GrantedScope":"operate","TokenID":"tok_w"}}`))
		case strings.HasSuffix(r.URL.Path, "/WaitThread"):
			waitCalls.Add(1)
			http.Error(w, "temporary gateway drop", http.StatusBadGateway)
		case strings.HasSuffix(r.URL.Path, "/Submit"), strings.HasSuffix(r.URL.Path, "/stop"):
			cancelCalls.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(peerSrv.Close)

	ctx := context.Background()
	a := openPeerLinkTestApp(t)
	link, err := a.AddPeerLink(ctx, domain.PeerLinkAddInput{
		Name:          "wait-peer",
		CandidateURLs: []string{peerSrv.URL},
		Token:         "xop_wait_token",
	})
	if err != nil {
		t.Fatalf("AddPeerLink: %v", err)
	}

	res, err := a.WaitPeerTurn(ctx, PeerTurnWaitInput{
		EnvironmentID: link.EnvironmentID,
		ThreadID:      domain.NewThreadID(),
		Options: RemoteTurnWaitOptions{
			MaxLostReadRounds: 4,
			RetryBaseBackoff:  5 * time.Millisecond,
			RetryMaxBackoff:   10 * time.Millisecond,
		},
	})
	if err != nil {
		t.Fatalf("WaitPeerTurn unexpected fatal err: %v", err)
	}
	if res.Status != RemoteTurnStatusUnreadable {
		t.Fatalf("status = %q, want %q", res.Status, RemoteTurnStatusUnreadable)
	}
	if waitCalls.Load() != 4 {
		t.Fatalf("WaitThread calls = %d, want 4", waitCalls.Load())
	}
	if cancelCalls.Load() != 0 {
		t.Fatalf("remote turn must not be cancelled when reads become unreadable, got %d cancel calls", cancelCalls.Load())
	}
}
