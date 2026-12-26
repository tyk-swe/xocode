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
	"sync/atomic"
	"testing"
	"time"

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
