package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gofrs/flock"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/rpc"
	"github.com/tyk-swe/xocode/internal/ssh"
	"github.com/tyk-swe/xocode/internal/tui"
)

func TestTransportErrorsHideRawDialTCPDetails(t *testing.T) {
	t.Parallel()

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	c := &Client{
		home:     t.TempDir(),
		http:     &http.Client{Timeout: time.Second},
		endpoint: rpc.Endpoint{Version: rpc.Version, Port: port, Token: "tok"},
	}
	_, err = c.Request(t.Context(), "status", nil)
	if err == nil {
		t.Fatal("expected transport error against closed port")
	}
	if strings.Contains(err.Error(), "dial tcp") || strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("transport error leaked raw dial details: %q", err.Error())
	}
	var op *net.OpError
	if !errors.As(err, &op) || op.Op != "dial" {
		t.Fatalf("expected wrapped *net.OpError with Op=dial, got %v", err)
	}
}

func TestNextReconnectBackoffIsBounded(t *testing.T) {
	t.Parallel()

	delay := reconnectInitialBackoff
	want := []time.Duration{
		500 * time.Millisecond,
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
		5 * time.Second,
		5 * time.Second,
	}
	for i, expected := range want {
		delay = nextReconnectBackoff(delay, reconnectMaxBackoff)
		if delay != expected {
			t.Fatalf("step %d: got %v, want %v", i, delay, expected)
		}
	}
}

func writeTestEndpoint(t *testing.T, home string, ep rpc.Endpoint) {
	t.Helper()
	path := rpc.RunPath(home, "server.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(ep)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func newMockEventServer(t *testing.T, dropFirst <-chan struct{}) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var streams atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/status"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		case strings.HasSuffix(r.URL.Path, "/events"):
			n := streams.Add(1)
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.Header().Set(rpc.StateVersionHeader, "1")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			enc := json.NewEncoder(w)
			_ = enc.Encode(rpc.Frame{Sequence: 1, DurableSequence: 1, StateVersion: 1, Event: tui.Event{Type: tui.EventNotice, Message: fmt.Sprintf("stream-%d", n)}})
			if flusher != nil {
				flusher.Flush()
			}
			if n == 1 && dropFirst != nil {
				<-dropFirst
				return
			}
			<-r.Context().Done()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &streams
}

func TestEnsureWaitsForSlowServerAfterLauncherDetaches(t *testing.T) {
	home := t.TempDir()
	srv, _ := newMockEventServer(t, nil)
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	lock := flock.New(rpc.RunPath(home, "server.lock"))
	if err := os.MkdirAll(filepath.Dir(lock.Path()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := lock.Lock(); err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()

	synctest.Test(t, func(t *testing.T) {
		done := make(chan struct{})
		go func() {
			defer close(done)
			c, err := Ensure(t.Context(), home)
			if err != nil {
				t.Error(err)
				return
			}
			defer c.Close()
			if c.PID() != os.Getpid() {
				t.Errorf("connected to a different server (pid %d)", c.PID())
			}
		}()
		time.Sleep(time.Minute)
		writeTestEndpoint(t, home, rpc.Endpoint{Version: rpc.Version, PID: os.Getpid(), Port: port, Token: "tok"})
		<-done
	})
}

func TestSubscribeSinceStopsImmediatelyOnIncompatibleProtocol(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	home := t.TempDir()
	dropFirst := make(chan struct{})
	srv, _ := newMockEventServer(t, dropFirst)
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	writeTestEndpoint(t, home, rpc.Endpoint{Version: rpc.Version, PID: os.Getpid(), Port: port, Token: "tok1"})

	c, err := Dial(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.initialBackoff = 10 * time.Millisecond
	c.maxBackoff = 20 * time.Millisecond

	ch, unsub, err := c.SubscribeSince(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()

	ev := <-ch
	if ev.Type != tui.EventNotice {
		t.Fatalf("expected initial notice, got %+v", ev)
	}

	writeTestEndpoint(t, home, rpc.Endpoint{Version: rpc.Version + 99, PID: os.Getpid(), Port: port, Token: "tok2"})
	close(dropFirst)

	var states []tui.ConnectionState
	for ev := range ch {
		if ev.Type == tui.EventConnectionStatus {
			states = append(states, ev.ConnectionState)
		}
	}
	if len(states) < 2 || states[0] != tui.ConnectionReconnecting || states[len(states)-1] != tui.ConnectionIncompatible {
		t.Fatalf("expected reconnecting then incompatible before stream close, got %+v", states)
	}
}

func TestSubscribeSinceBoundsRelaunchBudgetAndEmitsDisconnected(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	home := t.TempDir()
	dropFirst := make(chan struct{})
	srv, _ := newMockEventServer(t, dropFirst)
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	writeTestEndpoint(t, home, rpc.Endpoint{Version: rpc.Version, PID: os.Getpid(), Port: port, Token: "tok1"})

	c, err := Dial(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.initialBackoff = 5 * time.Millisecond
	c.maxBackoff = 10 * time.Millisecond
	c.relaunchDelay = 5 * time.Millisecond

	var launches atomic.Int32
	c.ensureFn = func(context.Context, string) (*Client, error) {
		launches.Add(1)
		return nil, errors.New("binary failed to start")
	}

	ch, unsub, err := c.SubscribeSince(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()

	<-ch
	_ = os.Remove(rpc.RunPath(home, "server.json"))
	close(dropFirst)

	var sawReconnecting, sawDisconnected bool
	deadline := time.After(3 * time.Second)
	for !sawDisconnected {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatal("channel closed unexpectedly")
			}
			if ev.Type == tui.EventConnectionStatus {
				if ev.ConnectionState == tui.ConnectionReconnecting {
					sawReconnecting = true
				}
				if ev.ConnectionState == tui.ConnectionDisconnected {
					sawDisconnected = true
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for ConnectionDisconnected (launches=%d)", launches.Load())
		}
	}
	if !sawReconnecting {
		t.Fatal("expected ConnectionReconnecting before ConnectionDisconnected")
	}
	time.Sleep(60 * time.Millisecond)
	if got := launches.Load(); got != relaunchMaxAttempts {
		t.Fatalf("expected exactly %d relaunch attempts, got %d", relaunchMaxAttempts, got)
	}
}

func TestSubscribeSinceRelaunchesAndEmitsConnectedAndResync(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	home := t.TempDir()
	dropFirst := make(chan struct{})
	srv, _ := newMockEventServer(t, dropFirst)
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	writeTestEndpoint(t, home, rpc.Endpoint{Version: rpc.Version, PID: os.Getpid(), Port: port, Token: "tok1"})

	c, err := Dial(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.initialBackoff = 5 * time.Millisecond
	c.maxBackoff = 10 * time.Millisecond
	c.relaunchDelay = 5 * time.Millisecond

	var launches atomic.Int32
	c.ensureFn = func(ctx context.Context, h string) (*Client, error) {
		launches.Add(1)
		writeTestEndpoint(t, h, rpc.Endpoint{Version: rpc.Version, PID: os.Getpid(), Port: port, Token: "tok2"})
		return Dial(ctx, h)
	}

	ch, unsub, err := c.SubscribeSince(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()

	<-ch
	_ = os.Remove(rpc.RunPath(home, "server.json"))
	close(dropFirst)

	var sawReconnecting, sawConnected, sawResync bool
	deadline := time.After(3 * time.Second)
	for !(sawReconnecting && sawConnected && sawResync) {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatal("channel closed unexpectedly")
			}
			switch ev.Type {
			case tui.EventConnectionStatus:
				if ev.ConnectionState == tui.ConnectionReconnecting {
					sawReconnecting = true
				}
				if ev.ConnectionState == tui.ConnectionConnected {
					sawConnected = true
				}
			case tui.EventResync:
				sawResync = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for recovery events (reconnecting=%v connected=%v resync=%v launches=%d)", sawReconnecting, sawConnected, sawResync, launches.Load())
		}
	}
	if launches.Load() != 1 {
		t.Fatalf("expected 1 relaunch attempt, got %d", launches.Load())
	}
}

func TestImportNativeSessionAbsolutizesRelativeCwdAndProject(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "work")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	var got app.ImportNativeSessionInput
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)

	port := srv.Listener.Addr().(*net.TCPAddr).Port
	c := &Client{
		home:     t.TempDir(),
		http:     srv.Client(),
		endpoint: rpc.Endpoint{Version: rpc.Version, Port: port, Token: "tok"},
	}

	if _, err := c.ImportNativeSession(t.Context(), app.ImportNativeSessionInput{
		ProviderInstanceID: "fake-acp",
		NativeSessionID:    "ses-1",
		Project:            ".",
		Cwd:                "./work",
	}); err != nil {
		t.Fatalf("ImportNativeSession: %v", err)
	}

	wantDir, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	wantSub := filepath.Join(wantDir, "work")
	if got.Project != wantDir {
		t.Fatalf("wire Project = %q, want %q", got.Project, wantDir)
	}
	if got.Cwd != wantSub {
		t.Fatalf("wire Cwd = %q, want %q", got.Cwd, wantSub)
	}
}

type fakeSSHTunnel struct {
	port   int
	remote ssh.RemoteEndpoint
	alive  atomic.Bool
	closed atomic.Int32
}

func (f *fakeSSHTunnel) LocalPort() int             { return f.port }
func (f *fakeSSHTunnel) Remote() ssh.RemoteEndpoint { return f.remote }
func (f *fakeSSHTunnel) Alive() bool                { return f.alive.Load() }
func (f *fakeSSHTunnel) Close() error {
	f.alive.Store(false)
	f.closed.Add(1)
	return nil
}

func TestDialRemoteSSHOpensReusesAndClosesTunnel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer ssh-secret-tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/status"):
			w.WriteHeader(http.StatusOK)
		default:
			_, _ = w.Write([]byte(`{"Value":{"EnvironmentID":"env_ssh_1"}}`))
		}
	}))
	t.Cleanup(srv.Close)
	port := srv.Listener.Addr().(*net.TCPAddr).Port

	var opens atomic.Int32
	var created []*fakeSSHTunnel
	origOpen := openSSHTunnel
	openSSHTunnel = func(_ context.Context, opts ssh.TunnelOptions) (sshTunnel, error) {
		opens.Add(1)
		if opts.Target != "devbox" || opts.RemoteHome != "~/.xocode-remote" {
			return nil, fmt.Errorf("unexpected opts: %+v", opts)
		}
		ft := &fakeSSHTunnel{
			port: port,
			remote: ssh.RemoteEndpoint{
				Host:    "127.0.0.1",
				Port:    port,
				Token:   "ssh-secret-tok",
				PID:     4242,
				Version: rpc.Version,
			},
		}
		ft.alive.Store(true)
		created = append(created, ft)
		return ft, nil
	}
	t.Cleanup(func() { openSSHTunnel = origOpen })

	c, err := DialRemote(t.Context(), config.PeerEnvironment{
		Name:       "devbox",
		SSHTarget:  "devbox",
		RemoteHome: "~/.xocode-remote",
	})
	if err != nil {
		t.Fatalf("DialRemote SSH: %v", err)
	}
	if opens.Load() != 1 {
		t.Fatalf("expected 1 tunnel open, got %d", opens.Load())
	}
	if c.PID() != 4242 {
		t.Fatalf("PID = %d, want 4242", c.PID())
	}

	created[0].alive.Store(false)
	if err := c.connect(t.Context()); err != nil {
		t.Fatalf("reconnect after tunnel drop: %v", err)
	}
	if opens.Load() != 2 {
		t.Fatalf("expected tunnel re-open after drop, got %d opens", opens.Load())
	}
	if created[0].closed.Load() != 1 {
		t.Fatalf("expected old tunnel to be closed on reconnect, got %d", created[0].closed.Load())
	}

	c.Close()
	if created[1].closed.Load() != 1 {
		t.Fatalf("expected active tunnel to be closed on Client.Close, got %d", created[1].closed.Load())
	}
}

func TestSSHRequestReconnectsOnDeadTunnelAndCompletesOnNewPort(t *testing.T) {
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"Value":[]}`))
	}))
	t.Cleanup(srv1.Close)
	port1 := srv1.Listener.Addr().(*net.TCPAddr).Port

	var srv2Hits atomic.Int32
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv2Hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"Value":[]}`))
	}))
	t.Cleanup(srv2.Close)
	port2 := srv2.Listener.Addr().(*net.TCPAddr).Port

	var opens atomic.Int32
	var tunnels []*fakeSSHTunnel
	origOpen := openSSHTunnel
	openSSHTunnel = func(_ context.Context, _ ssh.TunnelOptions) (sshTunnel, error) {
		n := opens.Add(1)
		port := port1
		if n > 1 {
			port = port2
		}
		ft := &fakeSSHTunnel{
			port: port,
			remote: ssh.RemoteEndpoint{
				Host:    "127.0.0.1",
				Port:    port,
				Token:   "tok",
				PID:     1000 + int(n),
				Version: rpc.Version,
			},
		}
		ft.alive.Store(true)
		tunnels = append(tunnels, ft)
		return ft, nil
	}
	t.Cleanup(func() { openSSHTunnel = origOpen })

	c, err := DialRemote(t.Context(), config.PeerEnvironment{Name: "devbox", SSHTarget: "devbox"})
	if err != nil {
		t.Fatalf("DialRemote: %v", err)
	}
	defer c.Close()

	tunnels[0].alive.Store(false)
	srv1.Close()

	body, err := c.Request(t.Context(), string(rpc.ListProjects), []byte(`{}`))
	if err != nil {
		t.Fatalf("Request after dead tunnel: %v", err)
	}
	_ = body.Close()

	if opens.Load() != 2 {
		t.Fatalf("expected 2 tunnel opens (initial + reconnect), got %d", opens.Load())
	}
	if srv2Hits.Load() != 1 {
		t.Fatalf("expected request to complete on new port, got %d hits", srv2Hits.Load())
	}
	if c.Endpoint().Port != port2 {
		t.Fatalf("endpoint port = %d, want %d", c.Endpoint().Port, port2)
	}
}

func TestSSHConcurrentRequestsSerializeSingleReconnect(t *testing.T) {
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv1.Close)
	port1 := srv1.Listener.Addr().(*net.TCPAddr).Port

	var srv2Hits atomic.Int32
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv2Hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv2.Close)
	port2 := srv2.Listener.Addr().(*net.TCPAddr).Port

	var opens atomic.Int32
	var mu sync.Mutex
	var tunnels []*fakeSSHTunnel
	reconnectStarted := make(chan struct{})
	allowReconnect := make(chan struct{})

	origOpen := openSSHTunnel
	openSSHTunnel = func(ctx context.Context, _ ssh.TunnelOptions) (sshTunnel, error) {
		n := opens.Add(1)
		port := port1
		if n > 1 {
			if n == 2 {
				close(reconnectStarted)
				select {
				case <-allowReconnect:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			port = port2
		}
		ft := &fakeSSHTunnel{
			port: port,
			remote: ssh.RemoteEndpoint{
				Host:    "127.0.0.1",
				Port:    port,
				Token:   "tok",
				PID:     2000 + int(n),
				Version: rpc.Version,
			},
		}
		ft.alive.Store(true)
		mu.Lock()
		tunnels = append(tunnels, ft)
		mu.Unlock()
		return ft, nil
	}
	t.Cleanup(func() { openSSHTunnel = origOpen })

	c, err := DialRemote(t.Context(), config.PeerEnvironment{Name: "devbox", SSHTarget: "devbox"})
	if err != nil {
		t.Fatalf("DialRemote: %v", err)
	}
	defer c.Close()

	tunnels[0].alive.Store(false)
	srv1.Close()

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body, reqErr := c.Request(t.Context(), "status", nil)
			if reqErr == nil {
				_ = body.Close()
			}
			errs <- reqErr
		}()
	}

	<-reconnectStarted
	time.Sleep(20 * time.Millisecond)
	close(allowReconnect)
	wg.Wait()
	close(errs)

	for reqErr := range errs {
		if reqErr != nil {
			t.Fatalf("concurrent Request failed: %v", reqErr)
		}
	}
	if opens.Load() != 2 {
		t.Fatalf("expected exactly 1 reconnect open (total 2), got %d", opens.Load())
	}
	if srv2Hits.Load() != workers {
		t.Fatalf("expected %d hits on replacement tunnel, got %d", workers, srv2Hits.Load())
	}
}

func TestSSHRequestRetriesIdempotentReadOnEOFButNotWrite(t *testing.T) {
	var srv1ReadHits atomic.Int32
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/status") {
			w.WriteHeader(http.StatusOK)
			return
		}
		srv1ReadHits.Add(1)
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
				return
			}
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv1.Close)
	port1 := srv1.Listener.Addr().(*net.TCPAddr).Port

	var srv2WriteHits atomic.Int32
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/ListProjects") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Value":[]}`))
			return
		}
		srv2WriteHits.Add(1)
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
				return
			}
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv2.Close)
	port2 := srv2.Listener.Addr().(*net.TCPAddr).Port

	var srv3Hits atomic.Int32
	srv3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv3Hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv3.Close)
	port3 := srv3.Listener.Addr().(*net.TCPAddr).Port

	ports := []int{port1, port2, port3}
	var opens atomic.Int32
	origOpen := openSSHTunnel
	openSSHTunnel = func(_ context.Context, _ ssh.TunnelOptions) (sshTunnel, error) {
		idx := int(opens.Add(1)) - 1
		if idx >= len(ports) {
			idx = len(ports) - 1
		}
		port := ports[idx]
		ft := &fakeSSHTunnel{
			port: port,
			remote: ssh.RemoteEndpoint{
				Host:    "127.0.0.1",
				Port:    port,
				Token:   "tok",
				PID:     3000 + idx,
				Version: rpc.Version,
			},
		}
		ft.alive.Store(true)
		return ft, nil
	}
	t.Cleanup(func() { openSSHTunnel = origOpen })

	c, err := DialRemote(t.Context(), config.PeerEnvironment{Name: "devbox", SSHTarget: "devbox"})
	if err != nil {
		t.Fatalf("DialRemote: %v", err)
	}
	defer c.Close()

	body, err := c.Request(t.Context(), string(rpc.ListProjects), []byte(`{}`))
	if err != nil {
		t.Fatalf("idempotent read should recover and retry on EOF: %v", err)
	}
	_ = body.Close()
	if opens.Load() != 2 || srv1ReadHits.Load() != 1 {
		t.Fatalf("expected 1 read hit on srv1 and reconnect to srv2, opens=%d srv1Hits=%d", opens.Load(), srv1ReadHits.Load())
	}

	if _, err := c.Request(t.Context(), string(rpc.SendPrompt), []byte(`{"text":"hello"}`)); err == nil {
		t.Fatalf("non-idempotent write after EOF must return error without retrying")
	}
	if opens.Load() != 3 {
		t.Fatalf("expected tunnel to be refreshed after EOF, opens=%d", opens.Load())
	}
	if srv2WriteHits.Load() != 1 || srv3Hits.Load() != 0 {
		t.Fatalf("expected write not to retry on srv3, srv2Hits=%d srv3Hits=%d", srv2WriteHits.Load(), srv3Hits.Load())
	}
}

func TestSSHOpenEventStreamReconnectsAndRespectsCancellation(t *testing.T) {
	srv1, _ := newMockEventServer(t, nil)
	port1 := srv1.Listener.Addr().(*net.TCPAddr).Port
	srv2, srv2Streams := newMockEventServer(t, nil)
	port2 := srv2.Listener.Addr().(*net.TCPAddr).Port

	var opens atomic.Int32
	var tunnels []*fakeSSHTunnel
	blockThird := make(chan struct{})
	origOpen := openSSHTunnel
	openSSHTunnel = func(ctx context.Context, _ ssh.TunnelOptions) (sshTunnel, error) {
		n := opens.Add(1)
		if n == 3 {
			select {
			case <-blockThird:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		port := port1
		if n > 1 {
			port = port2
		}
		ft := &fakeSSHTunnel{
			port: port,
			remote: ssh.RemoteEndpoint{
				Host:    "127.0.0.1",
				Port:    port,
				Token:   "tok",
				PID:     4000 + int(n),
				Version: rpc.Version,
			},
		}
		ft.alive.Store(true)
		tunnels = append(tunnels, ft)
		return ft, nil
	}
	t.Cleanup(func() { openSSHTunnel = origOpen })

	c, err := DialRemote(t.Context(), config.PeerEnvironment{Name: "devbox", SSHTarget: "devbox"})
	if err != nil {
		t.Fatalf("DialRemote: %v", err)
	}
	defer c.Close()

	tunnels[0].alive.Store(false)
	srv1.Close()

	ch, unsub, err := c.Subscribe(t.Context())
	if err != nil {
		t.Fatalf("Subscribe after dead SSH tunnel: %v", err)
	}
	ev := <-ch
	if ev.Type != tui.EventNotice {
		t.Fatalf("expected notice event from replacement tunnel, got %+v", ev)
	}
	unsub()
	if srv2Streams.Load() != 1 {
		t.Fatalf("expected event stream on replacement tunnel, got %d", srv2Streams.Load())
	}

	tunnels[1].alive.Store(false)
	shortCtx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	_, err = c.Request(shortCtx, "status", nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded during blocked SSH reconnect, got %v", err)
	}
	close(blockThird)
}

type delayedPeerStatus struct{}

func (delayedPeerStatus) RoundTrip(req *http.Request) (*http.Response, error) {
	select {
	case <-req.Context().Done():
		return nil, req.Context().Err()
	case <-time.After(3 * time.Second):
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	}
}

func TestPeerProxyAllowsTimeForTunnelBootstrap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &Client{
			remote: true, pathPrefix: "peer/devbox/",
			http:     &http.Client{Transport: delayedPeerStatus{}},
			endpoint: rpc.Endpoint{Port: 1234, Version: rpc.Version},
		}
		if err := c.connect(t.Context()); err != nil {
			t.Fatalf("connect through delayed peer proxy: %v", err)
		}
	})
}
