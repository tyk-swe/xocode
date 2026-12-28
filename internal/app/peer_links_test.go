package app

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/ssh"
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

func withConnReuseTrace(ctx context.Context) (context.Context, *atomic.Bool, *atomic.Int32) {
	var reused atomic.Bool
	var gotConnCount atomic.Int32
	traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			gotConnCount.Add(1)
			if info.Reused {
				reused.Store(true)
			}
		},
	})
	return traced, &reused, &gotConnCount
}

func waitForSignal(t *testing.T, ch <-chan struct{}, desc string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", desc)
	}
}

func TestPeerHTTPClientPoolReusesConnectionsAcrossPeerCalls(t *testing.T) {
	t.Run("HTTPS pinned peer reuses single TLS connection across ForwardMCPTool, ProxyPeerHTTP, and WaitPeerTurn", func(t *testing.T) {
		var newConns atomic.Int32
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasSuffix(r.URL.Path, "/PeerInfo"):
				_, _ = w.Write([]byte(`{"Value":{"EnvironmentID":"env_reuse_tls","EnvironmentLabel":"reuse-tls","GrantedScope":"operate","TokenID":"tok_r"}}` + "\n"))
			case strings.HasSuffix(r.URL.Path, "/PeerMCPCall"):
				_, _ = w.Write([]byte(`{"Value":{"Content":"ok","IsError":false}}` + "\n"))
			case strings.HasSuffix(r.URL.Path, "/status"):
				_, _ = w.Write([]byte(`{"ok":true}` + "\n"))
			case strings.HasSuffix(r.URL.Path, "/WaitThread"):
				_, _ = w.Write([]byte(`{"Value":{}}` + "\n"))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				newConns.Add(1)
			}
		}
		srv.StartTLS()
		t.Cleanup(srv.Close)

		ctx := context.Background()
		a := openPeerLinkTestApp(t)
		link, err := a.AddPeerLink(ctx, domain.PeerLinkAddInput{
			Name:           "reuse-tls",
			CandidateURLs:  []string{srv.URL},
			Token:          "xop_reuse_token",
			TLSFingerprint: sha256CertFingerprint(srv),
		})
		if err != nil {
			t.Fatalf("AddPeerLink: %v", err)
		}

		for i := range 2 {
			tracedCtx, reused, count := withConnReuseTrace(ctx)
			res, err := a.ForwardMCPTool(tracedCtx, domain.PeerMCPCallInput{
				EnvironmentID: link.EnvironmentID,
				ToolName:      "xo_project_list",
				Arguments:     json.RawMessage(`{}`),
				HopCount:      1,
			})
			if err != nil {
				t.Fatalf("ForwardMCPTool #%d: %v", i+1, err)
			}
			if res.Content != "ok" {
				t.Fatalf("ForwardMCPTool #%d content = %q, want ok", i+1, res.Content)
			}
			if count.Load() != 1 || !reused.Load() {
				t.Fatalf("ForwardMCPTool #%d expected reused TLS connection (gotConn=%d reused=%v)", i+1, count.Load(), reused.Load())
			}
		}

		for i := range 2 {
			tracedCtx, reused, count := withConnReuseTrace(ctx)
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/peer/reuse-tls/status", nil)
			a.ProxyPeerHTTP(tracedCtx, "reuse-tls", "status", config.PairingScopeReadOnly, req, rec)
			if rec.Code != http.StatusOK {
				t.Fatalf("ProxyPeerHTTP #%d code = %d, want 200", i+1, rec.Code)
			}
			if count.Load() != 1 || !reused.Load() {
				t.Fatalf("ProxyPeerHTTP #%d expected reused TLS connection (gotConn=%d reused=%v)", i+1, count.Load(), reused.Load())
			}
		}

		for i := range 2 {
			tracedCtx, reused, count := withConnReuseTrace(ctx)
			waitRes, err := a.WaitPeerTurn(tracedCtx, PeerTurnWaitInput{
				EnvironmentID: link.EnvironmentID,
				ThreadID:      domain.NewThreadID(),
			})
			if err != nil {
				t.Fatalf("WaitPeerTurn #%d: %v", i+1, err)
			}
			if waitRes.Status != RemoteTurnStatusCompleted {
				t.Fatalf("WaitPeerTurn #%d status = %q, want %q", i+1, waitRes.Status, RemoteTurnStatusCompleted)
			}
			if count.Load() != 1 || !reused.Load() {
				t.Fatalf("WaitPeerTurn #%d expected reused TLS connection (gotConn=%d reused=%v)", i+1, count.Load(), reused.Load())
			}
		}

		if got := newConns.Load(); got != 1 {
			t.Fatalf("expected 1 total TCP/TLS connection across AddPeerLink and sequential peer calls, got %d", got)
		}
	})

	t.Run("SSH peer reuses single loopback connection across ForwardMCPTool and ProxyPeerHTTP", func(t *testing.T) {
		var newConns atomic.Int32
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasSuffix(r.URL.Path, "/PeerInfo"):
				_, _ = w.Write([]byte(`{"Value":{"EnvironmentID":"env_reuse_ssh","EnvironmentLabel":"reuse-ssh","GrantedScope":"full-access","TokenID":"tok_s"}}` + "\n"))
			case strings.HasSuffix(r.URL.Path, "/PeerMCPCall"):
				_, _ = w.Write([]byte(`{"Value":{"Content":"ssh-ok","IsError":false}}` + "\n"))
			case strings.HasSuffix(r.URL.Path, "/status"):
				_, _ = w.Write([]byte(`{"ok":true}` + "\n"))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				newConns.Add(1)
			}
		}
		srv.Start()
		t.Cleanup(srv.Close)

		port := srv.Listener.Addr().(*net.TCPAddr).Port
		a, err := Open(
			context.Background(),
			WithHomeDir(t.TempDir()),
			WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))),
			WithSSHTunnelOpener(func(_ context.Context, _ ssh.TunnelOptions) (SSHTunnel, error) {
				ft := &fakePooledTunnel{
					port: port,
					remote: ssh.RemoteEndpoint{
						Host:    "127.0.0.1",
						Port:    port,
						Token:   "xop_ssh_token",
						Version: domain.RPCProtocolVersion,
					},
				}
				ft.alive.Store(true)
				return ft, nil
			}),
		)
		if err != nil {
			t.Fatalf("Open app: %v", err)
		}
		t.Cleanup(func() { _ = a.Close(context.Background()) })

		ctx := context.Background()
		link, err := a.AddPeerLink(ctx, domain.PeerLinkAddInput{
			Name:      "reuse-ssh",
			Transport: domain.PeerLinkTransportSSH,
			SSHTarget: "reuse-ssh-host",
			Scope:     config.PairingScopeOperate,
		})
		if err != nil {
			t.Fatalf("AddPeerLink(ssh): %v", err)
		}

		for i := range 2 {
			tracedCtx, reused, count := withConnReuseTrace(ctx)
			res, err := a.ForwardMCPTool(tracedCtx, domain.PeerMCPCallInput{
				EnvironmentID: link.EnvironmentID,
				ToolName:      "xo_project_list",
				Arguments:     json.RawMessage(`{}`),
				HopCount:      1,
			})
			if err != nil {
				t.Fatalf("ForwardMCPTool(ssh) #%d: %v", i+1, err)
			}
			if res.Content != "ssh-ok" {
				t.Fatalf("ForwardMCPTool(ssh) #%d content = %q, want ssh-ok", i+1, res.Content)
			}
			if count.Load() != 1 || !reused.Load() {
				t.Fatalf("ForwardMCPTool(ssh) #%d expected reused loopback connection (gotConn=%d reused=%v)", i+1, count.Load(), reused.Load())
			}
		}

		for i := range 2 {
			tracedCtx, reused, count := withConnReuseTrace(ctx)
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/peer/reuse-ssh/PeerInfo", nil)
			a.ProxyPeerHTTP(tracedCtx, "reuse-ssh", "PeerInfo", config.PairingScopeReadOnly, req, rec)
			if rec.Code != http.StatusOK {
				t.Fatalf("ProxyPeerHTTP(ssh PeerInfo) #%d code = %d, want 200", i+1, rec.Code)
			}
			if count.Load() != 1 || !reused.Load() {
				t.Fatalf("ProxyPeerHTTP(ssh PeerInfo) #%d expected reused loopback connection (gotConn=%d reused=%v)", i+1, count.Load(), reused.Load())
			}
		}

		tracedCtx, reused, count := withConnReuseTrace(ctx)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/peer/reuse-ssh/status", nil)
		a.ProxyPeerHTTP(tracedCtx, "reuse-ssh", "status", config.PairingScopeReadOnly, req, rec)
		if rec.Code != http.StatusOK {
			t.Fatalf("ProxyPeerHTTP(ssh status) code = %d, want 200", rec.Code)
		}
		if count.Load() != 1 || !reused.Load() {
			t.Fatalf("ProxyPeerHTTP(ssh status) expected reused loopback connection (gotConn=%d reused=%v)", count.Load(), reused.Load())
		}

		if got := newConns.Load(); got != 1 {
			t.Fatalf("expected 1 total loopback TCP connection across SSH peer calls, got %d", got)
		}
	})
}

func startTLSServerWithUniqueCert(t *testing.T, handler http.Handler, onConnState func(net.Conn, http.ConnState)) (*httptest.Server, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate TLS key: %v", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		t.Fatalf("generate cert serial: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create self-signed cert: %v", err)
	}
	sum := sha256.Sum256(der)
	fp := hex.EncodeToString(sum[:])

	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{der},
			PrivateKey:  key,
		}},
	}
	if onConnState != nil {
		srv.Config.ConnState = onConnState
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, fp
}

func TestPeerHTTPClientPoolIsolatesTLSPoliciesAndBoundsGrowth(t *testing.T) {
	t.Run("pinned fingerprint never reuses insecure or mismatched fingerprint connection", func(t *testing.T) {
		var newConnsA atomic.Int32
		newTLSServer := func(envID string, counter *atomic.Int32) (*httptest.Server, string) {
			var onState func(net.Conn, http.ConnState)
			if counter != nil {
				onState = func(_ net.Conn, state http.ConnState) {
					if state == http.StateNew {
						counter.Add(1)
					}
				}
			}
			return startTLSServerWithUniqueCert(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, "/PeerInfo"):
					_, _ = w.Write([]byte(`{"Value":{"EnvironmentID":"` + envID + `","EnvironmentLabel":"` + envID + `","GrantedScope":"operate","TokenID":"tok"}}` + "\n"))
				case strings.HasSuffix(r.URL.Path, "/PeerMCPCall"):
					_, _ = w.Write([]byte(`{"Value":{"Content":"ok","IsError":false}}` + "\n"))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}), onState)
		}

		srvA, fpA := newTLSServer("env_tls_a", &newConnsA)
		_, fpB := newTLSServer("env_tls_b", nil)
		if fpA == fpB {
			t.Fatal("expected distinct TLS fingerprints for test servers")
		}

		ctx := context.Background()
		a := openPeerLinkTestApp(t)

		if _, err := a.AddPeerLink(ctx, domain.PeerLinkAddInput{
			Name:               "peer-insecure",
			CandidateURLs:      []string{srvA.URL},
			Token:              "xop_tok_insecure",
			InsecureSkipVerify: true,
		}); err != nil {
			t.Fatalf("AddPeerLink(insecure): %v", err)
		}
		if _, err := a.ForwardMCPTool(ctx, domain.PeerMCPCallInput{
			EnvironmentID: "peer-insecure",
			ToolName:      "xo_project_list",
			Arguments:     json.RawMessage(`{}`),
		}); err != nil {
			t.Fatalf("ForwardMCPTool(insecure): %v", err)
		}
		if got := newConnsA.Load(); got != 1 {
			t.Fatalf("expected 1 connection after insecure peer call, got %d", got)
		}

		if _, err := a.AddPeerLink(ctx, domain.PeerLinkAddInput{
			Name:           "peer-wrong-pin",
			CandidateURLs:  []string{srvA.URL},
			Token:          "xop_tok_wrong",
			TLSFingerprint: fpB,
			SkipVerify:     true,
		}); err != nil {
			t.Fatalf("AddPeerLink(wrong-pin): %v", err)
		}
		if _, err := a.ForwardMCPTool(ctx, domain.PeerMCPCallInput{
			EnvironmentID: "peer-wrong-pin",
			ToolName:      "xo_project_list",
			Arguments:     json.RawMessage(`{}`),
		}); err == nil || !strings.Contains(err.Error(), "TLS fingerprint mismatch") {
			t.Fatalf("expected TLS fingerprint mismatch for wrong pin against warm host, got %v", err)
		}

		if _, err := a.AddPeerLink(ctx, domain.PeerLinkAddInput{
			Name:           "peer-pinned-a",
			CandidateURLs:  []string{srvA.URL},
			Token:          "xop_tok_pinned",
			TLSFingerprint: fpA,
			SkipVerify:     true,
		}); err != nil {
			t.Fatalf("AddPeerLink(pinned-a): %v", err)
		}
		connsBeforePinnedA := newConnsA.Load()
		var firstPinConnReused atomic.Bool
		var firstPinGotConns atomic.Int32
		tracedFirstPin := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) {
				if firstPinGotConns.Add(1) == 1 && info.Reused {
					firstPinConnReused.Store(true)
				}
			},
		})
		if _, err := a.ForwardMCPTool(tracedFirstPin, domain.PeerMCPCallInput{
			EnvironmentID: "peer-pinned-a",
			ToolName:      "xo_project_list",
			Arguments:     json.RawMessage(`{}`),
		}); err != nil {
			t.Fatalf("ForwardMCPTool(pinned-a): %v", err)
		}
		if firstPinConnReused.Load() || newConnsA.Load() != connsBeforePinnedA+1 {
			t.Fatalf("pinned peer must open its own connection instead of reusing insecureSkipVerify connection (firstReused=%v connsBefore=%d connsAfter=%d)", firstPinConnReused.Load(), connsBeforePinnedA, newConnsA.Load())
		}

		if _, err := a.AddPeerLink(ctx, domain.PeerLinkAddInput{
			Name:               "peer-pinned-a-upper",
			CandidateURLs:      []string{srvA.URL},
			Token:              "xop_tok_pinned_upper",
			TLSFingerprint:     "  " + strings.ToUpper(fpA) + "  ",
			InsecureSkipVerify: true,
			SkipVerify:         true,
		}); err != nil {
			t.Fatalf("AddPeerLink(pinned-a-upper): %v", err)
		}
		tracedNormPin, reusedNormPin, _ := withConnReuseTrace(ctx)
		if _, err := a.ForwardMCPTool(tracedNormPin, domain.PeerMCPCallInput{
			EnvironmentID: "peer-pinned-a-upper",
			ToolName:      "xo_project_list",
			Arguments:     json.RawMessage(`{}`),
		}); err != nil {
			t.Fatalf("ForwardMCPTool(pinned-a-upper): %v", err)
		}
		if !reusedNormPin.Load() {
			t.Fatalf("normalized fingerprint policy should reuse pooled pinned connection")
		}
	})

	t.Run("bounded pool evicts least-recently-used policy and closes its idle connections", func(t *testing.T) {
		closed1 := make(chan struct{}, 4)
		newServer := func(onClose chan struct{}) (*httptest.Server, string) {
			var onState func(net.Conn, http.ConnState)
			if onClose != nil {
				onState = func(_ net.Conn, state http.ConnState) {
					if state == http.StateClosed {
						select {
						case onClose <- struct{}{}:
						default:
						}
					}
				}
			}
			return startTLSServerWithUniqueCert(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("ok"))
			}), onState)
		}

		srv1, fp1 := newServer(closed1)
		srv2, fp2 := newServer(nil)
		srv3, fp3 := newServer(nil)

		pool := newPeerHTTPClientPool(2)
		t.Cleanup(pool.Close)

		doGet := func(fp, url string) {
			resp, err := pool.Get(fp, false).Get(url)
			if err != nil {
				t.Fatalf("GET %s: %v", url, err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}

		doGet(fp1, srv1.URL)
		doGet(fp2, srv2.URL)
		doGet(fp2, srv2.URL)
		doGet(fp3, srv3.URL)

		waitForSignal(t, closed1, "evicted LRU client idle connection to close")
	})
}

func TestAppCloseClosesPooledPeerIdleConnections(t *testing.T) {
	tlsClosed := make(chan struct{}, 4)
	tlsSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/PeerInfo"):
			_, _ = w.Write([]byte(`{"Value":{"EnvironmentID":"env_close_tls","EnvironmentLabel":"close-tls","GrantedScope":"operate","TokenID":"tok_ct"}}` + "\n"))
		case strings.HasSuffix(r.URL.Path, "/PeerMCPCall"):
			_, _ = w.Write([]byte(`{"Value":{"Content":"ok","IsError":false}}` + "\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	tlsSrv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			select {
			case tlsClosed <- struct{}{}:
			default:
			}
		}
	}
	tlsSrv.StartTLS()
	t.Cleanup(tlsSrv.Close)

	sshClosed := make(chan struct{}, 4)
	sshSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/PeerInfo"):
			_, _ = w.Write([]byte(`{"Value":{"EnvironmentID":"env_close_ssh","EnvironmentLabel":"close-ssh","GrantedScope":"operate","TokenID":"tok_cs"}}` + "\n"))
		case strings.HasSuffix(r.URL.Path, "/PeerMCPCall"):
			_, _ = w.Write([]byte(`{"Value":{"Content":"ok","IsError":false}}` + "\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	sshSrv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			select {
			case sshClosed <- struct{}{}:
			default:
			}
		}
	}
	sshSrv.Start()
	t.Cleanup(sshSrv.Close)

	sshPort := sshSrv.Listener.Addr().(*net.TCPAddr).Port
	a, err := Open(
		context.Background(),
		WithHomeDir(t.TempDir()),
		WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))),
		WithSSHTunnelOpener(func(_ context.Context, _ ssh.TunnelOptions) (SSHTunnel, error) {
			ft := &fakePooledTunnel{
				port: sshPort,
				remote: ssh.RemoteEndpoint{
					Host:    "127.0.0.1",
					Port:    sshPort,
					Token:   "xop_close_ssh",
					Version: domain.RPCProtocolVersion,
				},
			}
			ft.alive.Store(true)
			return ft, nil
		}),
	)
	if err != nil {
		t.Fatalf("Open app: %v", err)
	}

	ctx := context.Background()
	tlsLink, err := a.AddPeerLink(ctx, domain.PeerLinkAddInput{
		Name:           "close-tls",
		CandidateURLs:  []string{tlsSrv.URL},
		Token:          "xop_close_tls",
		TLSFingerprint: sha256CertFingerprint(tlsSrv),
	})
	if err != nil {
		t.Fatalf("AddPeerLink(tls): %v", err)
	}
	sshLink, err := a.AddPeerLink(ctx, domain.PeerLinkAddInput{
		Name:      "close-ssh",
		Transport: domain.PeerLinkTransportSSH,
		SSHTarget: "close-ssh-host",
	})
	if err != nil {
		t.Fatalf("AddPeerLink(ssh): %v", err)
	}

	if _, err := a.ForwardMCPTool(ctx, domain.PeerMCPCallInput{
		EnvironmentID: tlsLink.EnvironmentID,
		ToolName:      "xo_project_list",
		Arguments:     json.RawMessage(`{}`),
	}); err != nil {
		t.Fatalf("ForwardMCPTool(tls): %v", err)
	}
	if _, err := a.ForwardMCPTool(ctx, domain.PeerMCPCallInput{
		EnvironmentID: sshLink.EnvironmentID,
		ToolName:      "xo_project_list",
		Arguments:     json.RawMessage(`{}`),
	}); err != nil {
		t.Fatalf("ForwardMCPTool(ssh): %v", err)
	}

	select {
	case <-tlsClosed:
		t.Fatal("TLS idle connection closed prematurely before App.Close")
	case <-sshClosed:
		t.Fatal("SSH loopback idle connection closed prematurely before App.Close")
	default:
	}

	if err := a.Close(ctx); err != nil {
		t.Fatalf("App.Close: %v", err)
	}

	waitForSignal(t, tlsClosed, "pooled TLS idle connection to close on App.Close")
	waitForSignal(t, sshClosed, "pooled SSH loopback idle connection to close on App.Close")
}

func sha256CertFingerprint(srv *httptest.Server) string {
	sum := sha256.Sum256(srv.Certificate().Raw)
	return hex.EncodeToString(sum[:])
}

func openPeerLinkBenchApp(b *testing.B, opts ...Option) *App {
	b.Helper()
	allOpts := append([]Option{
		WithHomeDir(b.TempDir()),
		WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))),
	}, opts...)
	a, err := Open(context.Background(), allOpts...)
	if err != nil {
		b.Fatalf("Open app: %v", err)
	}
	b.Cleanup(func() { _ = a.Close(context.Background()) })
	return a
}

func BenchmarkPeerForwardMCPToolTLS(b *testing.B) {
	var newConns atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/PeerInfo"):
			_, _ = w.Write([]byte(`{"Value":{"EnvironmentID":"env_bench_tls","EnvironmentLabel":"bench-tls","GrantedScope":"operate","TokenID":"tok_b"}}` + "\n"))
		case strings.HasSuffix(r.URL.Path, "/PeerMCPCall"):
			_, _ = w.Write([]byte(`{"Value":{"Content":"ok","IsError":false}}` + "\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.StartTLS()
	b.Cleanup(srv.Close)

	ctx := context.Background()
	a := openPeerLinkBenchApp(b)
	link, err := a.AddPeerLink(ctx, domain.PeerLinkAddInput{
		Name:           "bench-tls",
		CandidateURLs:  []string{srv.URL},
		Token:          "xop_bench_token",
		TLSFingerprint: sha256CertFingerprint(srv),
	})
	if err != nil {
		b.Fatalf("AddPeerLink: %v", err)
	}

	req := domain.PeerMCPCallInput{
		EnvironmentID: link.EnvironmentID,
		ToolName:      "xo_project_list",
		Arguments:     json.RawMessage(`{}`),
		HopCount:      1,
	}
	if _, err := a.ForwardMCPTool(ctx, req); err != nil {
		b.Fatalf("warmup ForwardMCPTool: %v", err)
	}

	newConns.Store(0)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := a.ForwardMCPTool(ctx, req); err != nil {
			b.Fatalf("ForwardMCPTool: %v", err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(newConns.Load())/float64(b.N), "conns/op")
}

func BenchmarkPeerProxyHTTPTLS(b *testing.B) {
	var newConns atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/PeerInfo"):
			_, _ = w.Write([]byte(`{"Value":{"EnvironmentID":"env_bench_proxy","EnvironmentLabel":"bench-proxy","GrantedScope":"operate","TokenID":"tok_p"}}` + "\n"))
		case strings.HasSuffix(r.URL.Path, "/status"):
			_, _ = w.Write([]byte(`{"ok":true}` + "\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.StartTLS()
	b.Cleanup(srv.Close)

	ctx := context.Background()
	a := openPeerLinkBenchApp(b)
	if _, err := a.AddPeerLink(ctx, domain.PeerLinkAddInput{
		Name:           "bench-proxy",
		CandidateURLs:  []string{srv.URL},
		Token:          "xop_bench_token",
		TLSFingerprint: sha256CertFingerprint(srv),
	}); err != nil {
		b.Fatalf("AddPeerLink: %v", err)
	}

	warmupRec := httptest.NewRecorder()
	warmupReq := httptest.NewRequest(http.MethodPost, "/v1/peer/bench-proxy/status", nil)
	a.ProxyPeerHTTP(ctx, "bench-proxy", "status", config.PairingScopeReadOnly, warmupReq, warmupRec)
	if warmupRec.Code != http.StatusOK {
		b.Fatalf("warmup ProxyPeerHTTP: code=%d", warmupRec.Code)
	}

	newConns.Store(0)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/peer/bench-proxy/status", nil)
		a.ProxyPeerHTTP(ctx, "bench-proxy", "status", config.PairingScopeReadOnly, req, rec)
		if rec.Code != http.StatusOK {
			b.Fatalf("ProxyPeerHTTP: code=%d", rec.Code)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(newConns.Load())/float64(b.N), "conns/op")
}

func BenchmarkPeerForwardMCPToolSSHLoopback(b *testing.B) {
	var newConns atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/PeerInfo"):
			_, _ = w.Write([]byte(`{"Value":{"EnvironmentID":"env_bench_ssh","EnvironmentLabel":"bench-ssh","GrantedScope":"operate","TokenID":"tok_s"}}` + "\n"))
		case strings.HasSuffix(r.URL.Path, "/PeerMCPCall"):
			_, _ = w.Write([]byte(`{"Value":{"Content":"ok","IsError":false}}` + "\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.Start()
	b.Cleanup(srv.Close)

	port := srv.Listener.Addr().(*net.TCPAddr).Port
	a := openPeerLinkBenchApp(b, WithSSHTunnelOpener(func(_ context.Context, _ ssh.TunnelOptions) (SSHTunnel, error) {
		ft := &fakePooledTunnel{
			port: port,
			remote: ssh.RemoteEndpoint{
				Host:    "127.0.0.1",
				Port:    port,
				Token:   "xop_ssh_token",
				Version: domain.RPCProtocolVersion,
			},
		}
		ft.alive.Store(true)
		return ft, nil
	}))

	ctx := context.Background()
	link, err := a.AddPeerLink(ctx, domain.PeerLinkAddInput{
		Name:      "bench-ssh",
		Transport: domain.PeerLinkTransportSSH,
		SSHTarget: "bench-ssh-host",
	})
	if err != nil {
		b.Fatalf("AddPeerLink(ssh): %v", err)
	}

	req := domain.PeerMCPCallInput{
		EnvironmentID: link.EnvironmentID,
		ToolName:      "xo_project_list",
		Arguments:     json.RawMessage(`{}`),
		HopCount:      1,
	}
	if _, err := a.ForwardMCPTool(ctx, req); err != nil {
		b.Fatalf("warmup ForwardMCPTool(ssh): %v", err)
	}

	newConns.Store(0)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := a.ForwardMCPTool(ctx, req); err != nil {
			b.Fatalf("ForwardMCPTool(ssh): %v", err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(newConns.Load())/float64(b.N), "conns/op")
}
