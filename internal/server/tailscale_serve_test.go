package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/rpc"
)

func TestParseAndVerifyTailscaleStatus(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		raw      string
		wantCode TailscaleDiagnosticCode
		wantDNS  string
	}{
		{
			name:    "running with https cap",
			raw:     `{"BackendState":"Running","Self":{"DNSName":"Box.Tailnet.ts.net.","CapMap":{"https":[]}}}`,
			wantDNS: "box.tailnet.ts.net",
		},
		{
			name:    "running with full capability uri",
			raw:     `{"BackendState":"Running","Self":{"DNSName":"box.tailnet.ts.net.","CapMap":{"https://tailscale.com/cap/https":[]}}}`,
			wantDNS: "box.tailnet.ts.net",
		},
		{
			name:    "certificate available for this machine",
			raw:     `{"BackendState":"Running","Self":{"DNSName":"box.tailnet.ts.net."},"CertDomains":["box.tailnet.ts.net"]}`,
			wantDNS: "box.tailnet.ts.net",
		},
		{
			name:     "stopped tailnet",
			raw:      `{"BackendState":"Stopped","Self":{"DNSName":"box.tailnet.ts.net.","CapMap":{"https":[]}}}`,
			wantCode: TailscaleDiagStopped,
		},
		{
			name:     "needs login",
			raw:      `{"BackendState":"NeedsLogin","Self":{"DNSName":"box.tailnet.ts.net.","CapMap":{"https":[]}}}`,
			wantCode: TailscaleDiagNeedsLogin,
		},
		{
			name:     "starting state",
			raw:      `{"BackendState":"Starting","Self":{"DNSName":"box.tailnet.ts.net.","CapMap":{"https":[]}}}`,
			wantCode: TailscaleDiagNotRunning,
		},
		{
			name:     "missing dns name",
			raw:      `{"BackendState":"Running","Self":{"DNSName":"","CapMap":{"https":[]}}}`,
			wantCode: TailscaleDiagDNSUnavailable,
		},
		{
			name:     "missing https capability",
			raw:      `{"BackendState":"Running","Self":{"DNSName":"box.tailnet.ts.net.","CapMap":{"funnel":[]}}}`,
			wantCode: TailscaleDiagHTTPSDisabled,
		},
		{
			name:     "invalid json",
			raw:      `{not-json`,
			wantCode: TailscaleDiagInvalidOutput,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st, err := parseTailscaleStatus([]byte(tc.raw))
			if err == nil {
				err = verifyTailscaleStatus(st)
			}
			if tc.wantCode == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if st.DNSName != tc.wantDNS {
					t.Fatalf("DNSName = %q, want %q", st.DNSName, tc.wantDNS)
				}
				return
			}
			var diagErr *TailscaleDiagnosticError
			if !errors.As(err, &diagErr) {
				t.Fatalf("expected TailscaleDiagnosticError(%s), got %v", tc.wantCode, err)
			}
			if diagErr.Code != tc.wantCode {
				t.Fatalf("code = %q, want %q", diagErr.Code, tc.wantCode)
			}
		})
	}
}

func TestClassifyTailscaleCLIErrorRedactsSecrets(t *testing.T) {
	t.Parallel()

	secrets := []string{
		"tskey-auth-k1234567890-supersecret",
		"nodekey:deadbeefcafebabe",
		"Bearer xop_sensitive_token_value",
		"private-corp-host.internal",
	}

	cases := []struct {
		name     string
		err      error
		stderr   string
		wantCode TailscaleDiagnosticCode
	}{
		{
			name:     "binary not found",
			err:      exec.ErrNotFound,
			stderr:   secrets[0],
			wantCode: TailscaleDiagBinaryNotFound,
		},
		{
			name:     "timeout",
			err:      context.DeadlineExceeded,
			stderr:   secrets[1],
			wantCode: TailscaleDiagTimeout,
		},
		{
			name:     "daemon unavailable",
			err:      errors.New("exit status 1"),
			stderr:   "failed to connect to local tailscaled with " + secrets[0],
			wantCode: TailscaleDiagDaemonUnavailable,
		},
		{
			name:     "permission denied",
			err:      errors.New("exit status 1"),
			stderr:   "Access denied: must be run as root or operator on " + secrets[3],
			wantCode: TailscaleDiagPermissionDenied,
		},
		{
			name:     "needs login",
			err:      errors.New("exit status 1"),
			stderr:   "Not logged in; auth key " + secrets[0] + " expired",
			wantCode: TailscaleDiagNeedsLogin,
		},
		{
			name:     "serve disabled",
			err:      errors.New("exit status 1"),
			stderr:   "Serve is not enabled on your tailnet for " + secrets[1],
			wantCode: TailscaleDiagServeDisabled,
		},
		{
			name:     "https disabled",
			err:      errors.New("exit status 1"),
			stderr:   "HTTPS is not enabled for " + secrets[3],
			wantCode: TailscaleDiagHTTPSDisabled,
		},
		{
			name:     "generic failure",
			err:      errors.New("exit status 1"),
			stderr:   "unexpected error with " + secrets[2] + " and " + secrets[0],
			wantCode: TailscaleDiagCommandFailed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			diagErr := classifyTailscaleCLIError(tc.err, []byte(tc.stderr))
			if diagErr.Code != tc.wantCode {
				t.Fatalf("code = %q, want %q", diagErr.Code, tc.wantCode)
			}
			msg := diagErr.Error()
			for _, secret := range secrets {
				if strings.Contains(msg, secret) {
					t.Fatalf("diagnostic error leaked sensitive output %q: %s", secret, msg)
				}
			}
		})
	}
}

func TestClassifyTailscaleServeHolder(t *testing.T) {
	t.Parallel()

	const (
		dnsName   = "devbox.tailnet.ts.net"
		servePort = 443
		localPort = 7420
	)

	cases := []struct {
		name       string
		statusJSON string
		tcpAlive   bool
		want       TailscaleRouteHolder
	}{
		{
			name:       "empty json",
			statusJSON: `{}`,
			want:       TailscaleRouteHolderNone,
		},
		{
			name:       "blank output",
			statusJSON: `   `,
			want:       TailscaleRouteHolderNone,
		},
		{
			name:       "other port only",
			statusJSON: `{"TCP":{"8443":{"HTTPS":true}},"Web":{"devbox.tailnet.ts.net:8443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:9999"}}}}}`,
			tcpAlive:   true,
			want:       TailscaleRouteHolderNone,
		},
		{
			name:       "owned by us",
			statusJSON: `{"TCP":{"443":{"HTTPS":true}},"Web":{"devbox.tailnet.ts.net:443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:7420"}}}}}`,
			want:       TailscaleRouteHolderOurs,
		},
		{
			name:       "owned by us with cert domain placeholder",
			statusJSON: `{"TCP":{"443":{"HTTPS":true}},"Web":{"${TS_CERT_DOMAIN}:443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:7420"}}}}}`,
			want:       TailscaleRouteHolderOurs,
		},
		{
			name:       "dead loopback process",
			statusJSON: `{"TCP":{"443":{"HTTPS":true}},"Web":{"devbox.tailnet.ts.net:443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:19999"}}}}}`,
			tcpAlive:   false,
			want:       TailscaleRouteHolderDead,
		},
		{
			name:       "other live loopback process",
			statusJSON: `{"TCP":{"443":{"HTTPS":true}},"Web":{"devbox.tailnet.ts.net:443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:19999"}}}}}`,
			tcpAlive:   true,
			want:       TailscaleRouteHolderOther,
		},
		{
			name:       "non-loopback proxy target",
			statusJSON: `{"TCP":{"443":{"HTTPS":true}},"Web":{"devbox.tailnet.ts.net:443":{"Handlers":{"/":{"Proxy":"http://10.0.0.5:8080"}}}}}`,
			tcpAlive:   false,
			want:       TailscaleRouteHolderOther,
		},
		{
			name:       "static file handler",
			statusJSON: `{"TCP":{"443":{"HTTPS":true}},"Web":{"devbox.tailnet.ts.net:443":{"Handlers":{"/":{"Path":"/var/www"}}}}}`,
			want:       TailscaleRouteHolderOther,
		},
		{
			name:       "tcp forward conflict on same port",
			statusJSON: `{"TCP":{"443":{"TCPForward":"127.0.0.1:8443"}}}`,
			want:       TailscaleRouteHolderOther,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := classifyTailscaleServeHolder(
				context.Background(),
				[]byte(tc.statusJSON),
				dnsName,
				servePort,
				"/",
				localPort,
				func(context.Context, string) bool { return tc.tcpAlive },
			)
			if err != nil {
				t.Fatalf("classifyTailscaleServeHolder: %v", err)
			}
			if got != tc.want {
				t.Fatalf("holder = %q, want %q", got, tc.want)
			}
		})
	}
}

type fakeTailscaleHarness struct {
	mu           sync.Mutex
	backendState string
	dnsName      string
	capMap       map[string][]any
	routes       map[string]map[string]string
	calls        [][]string
	blockOff     bool
}

func newFakeTailscaleHarness(dnsName string) *fakeTailscaleHarness {
	return &fakeTailscaleHarness{
		backendState: "Running",
		dnsName:      dnsName,
		capMap:       map[string][]any{"https": {}},
		routes:       map[string]map[string]string{},
	}
}

func (f *fakeTailscaleHarness) setRoute(port int, mountPath, proxy string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := fmt.Sprintf("%s:%d", strings.TrimSuffix(f.dnsName, "."), port)
	if f.routes[key] == nil {
		f.routes[key] = map[string]string{}
	}
	f.routes[key][mountPath] = proxy
}

func (f *fakeTailscaleHarness) clearRoute(port int, mountPath string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := fmt.Sprintf("%s:%d", strings.TrimSuffix(f.dnsName, "."), port)
	delete(f.routes[key], mountPath)
	if len(f.routes[key]) == 0 {
		delete(f.routes, key)
	}
}

func (f *fakeTailscaleHarness) routeProxy(port int, mountPath string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := fmt.Sprintf("%s:%d", strings.TrimSuffix(f.dnsName, "."), port)
	return f.routes[key][mountPath]
}

func (f *fakeTailscaleHarness) recordedCalls() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]string, len(f.calls))
	for i, c := range f.calls {
		out[i] = slices.Clone(c)
	}
	return out
}

func (f *fakeTailscaleHarness) runner(ctx context.Context, args ...string) ([]byte, []byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, slices.Clone(args))
	f.mu.Unlock()

	if len(args) >= 2 && args[0] == "status" && args[1] == "--json" {
		f.mu.Lock()
		defer f.mu.Unlock()
		payload := map[string]any{
			"BackendState": f.backendState,
			"Self": map[string]any{
				"DNSName": f.dnsName + ".",
				"CapMap":  f.capMap,
			},
		}
		raw, _ := json.Marshal(payload)
		return raw, nil, nil
	}

	if len(args) >= 3 && args[0] == "serve" && args[1] == "status" && args[2] == "--json" {
		f.mu.Lock()
		defer f.mu.Unlock()
		tcp := map[string]any{}
		web := map[string]any{}
		for hostPort, handlers := range f.routes {
			if len(handlers) == 0 {
				continue
			}
			_, port, _ := net.SplitHostPort(hostPort)
			tcp[port] = map[string]any{"HTTPS": true}
			hmap := map[string]any{}
			for path, proxy := range handlers {
				hmap[path] = map[string]any{"Proxy": proxy}
			}
			web[hostPort] = map[string]any{"Handlers": hmap}
		}
		raw, _ := json.Marshal(map[string]any{"TCP": tcp, "Web": web})
		return raw, nil, nil
	}

	if len(args) >= 4 && args[0] == "serve" && args[len(args)-1] == "off" {
		f.mu.Lock()
		shouldBlock := f.blockOff
		f.mu.Unlock()
		if shouldBlock {
			<-ctx.Done()
			return nil, []byte("context canceled"), ctx.Err()
		}
		port, mount := parseServeFlagArgs(args)
		f.clearRoute(port, mount)
		return nil, nil, nil
	}

	if len(args) >= 5 && args[0] == "serve" && args[1] == "--bg" {
		port, mount := parseServeFlagArgs(args)
		target := args[len(args)-1]
		f.setRoute(port, mount, target)
		return nil, nil, nil
	}

	return nil, []byte("unexpected tailscale command"), errors.New("unexpected command")
}

func parseServeFlagArgs(args []string) (int, string) {
	port := 443
	mount := "/"
	for _, a := range args {
		if raw, ok := strings.CutPrefix(a, "--https="); ok {
			if p, err := strconv.Atoi(raw); err == nil {
				port = p
			}
		}
		if raw, ok := strings.CutPrefix(a, "--set-path="); ok {
			mount = raw
		}
	}
	return port, mount
}

func (f *fakeTailscaleHarness) proxyHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			port := 443
			if rawPort := req.URL.Port(); rawPort != "" {
				p, err := strconv.Atoi(rawPort)
				if err != nil {
					return nil, err
				}
				port = p
			}
			target := f.routeProxy(port, "/")
			if target == "" {
				return nil, fmt.Errorf("no tailscale route for port %d", port)
			}
			cloned := req.Clone(req.Context())
			targetURL, err := http.NewRequestWithContext(req.Context(), req.Method, target+req.URL.RequestURI(), req.Body)
			if err != nil {
				return nil, err
			}
			targetURL.Header = cloned.Header
			return http.DefaultTransport.RoundTrip(targetURL)
		}),
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func TestManagedTailscaleServeStoppedTailnetFailsFastWithoutSelfSignedCert(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	harness := newFakeTailscaleHarness("devbox.tailnet.ts.net")
	harness.backendState = "Stopped"

	_, err := StartWithConfig(context.Background(), home, ListenConfig{
		TailscaleServe:  true,
		TailscaleRunner: harness.runner,
	}, app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
	if err == nil {
		t.Fatalf("expected startup to fail when tailnet is stopped")
	}
	var diagErr *TailscaleDiagnosticError
	if !errors.As(err, &diagErr) || diagErr.Code != TailscaleDiagStopped {
		t.Fatalf("expected TailscaleDiagStopped, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(home, "run", "tls", "server.crt")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected no self-signed certificate to be created, stat err = %v", statErr)
	}
}

func TestManagedTailscaleServeRefusesOverwriteLiveOtherApp(t *testing.T) {
	t.Parallel()

	otherListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen other app: %v", err)
	}
	defer otherListener.Close()
	otherPort := otherListener.Addr().(*net.TCPAddr).Port

	harness := newFakeTailscaleHarness("devbox.tailnet.ts.net")
	otherProxy := fmt.Sprintf("http://127.0.0.1:%d", otherPort)
	harness.setRoute(443, "/", otherProxy)

	home := t.TempDir()
	_, err = StartWithConfig(context.Background(), home, ListenConfig{
		TailscaleServe:  true,
		TailscaleRunner: harness.runner,
	}, app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
	if err == nil {
		t.Fatalf("expected port conflict error when another live app holds the route")
	}
	var diagErr *TailscaleDiagnosticError
	if !errors.As(err, &diagErr) || diagErr.Code != TailscaleDiagPortConflict {
		t.Fatalf("expected TailscaleDiagPortConflict, got %v", err)
	}
	if !strings.Contains(diagErr.Error(), "--tailscale-serve-port") {
		t.Fatalf("expected error to suggest --tailscale-serve-port, got %q", diagErr.Error())
	}
	if got := harness.routeProxy(443, "/"); got != otherProxy {
		t.Fatalf("existing live route was modified: got %q, want %q", got, otherProxy)
	}
	for _, call := range harness.recordedCalls() {
		if slices.Contains(call, "reset") || slices.Contains(call, "--bg") {
			t.Fatalf("unexpected mutating tailscale command on conflict: %v", call)
		}
	}
}

func TestManagedTailscaleServeReclaimsDeadRouteProbesRepairsAndCleansUp(t *testing.T) {
	t.Parallel()

	deadProbe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve dead port: %v", err)
	}
	deadPort := deadProbe.Addr().(*net.TCPAddr).Port
	_ = deadProbe.Close()

	harness := newFakeTailscaleHarness("devbox.tailnet.ts.net")
	harness.setRoute(443, "/", fmt.Sprintf("http://127.0.0.1:%d", deadPort))
	harness.setRoute(8443, "/", "http://127.0.0.1:9999")

	home := t.TempDir()
	srv, err := StartWithConfig(context.Background(), home, ListenConfig{
		TailscaleServe:          true,
		TailscaleRunner:         harness.runner,
		TailscaleHTTPClient:     harness.proxyHTTPClient(),
		TailscaleRepairInterval: 50 * time.Millisecond,
	}, app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
	if err != nil {
		t.Fatalf("StartWithConfig: %v", err)
	}

	ep := srv.Endpoint()
	if ep.Host != "127.0.0.1" || ep.EffectiveScheme() != "http" {
		t.Fatalf("expected loopback http listener, got %+v", ep)
	}
	if ep.PublicURL != "https://devbox.tailnet.ts.net" {
		t.Fatalf("PublicURL = %q, want https://devbox.tailnet.ts.net", ep.PublicURL)
	}
	if ep.TLSFingerprint != "" {
		t.Fatalf("expected empty TLSFingerprint for managed Tailscale Serve, got %q", ep.TLSFingerprint)
	}
	wantTarget := fmt.Sprintf("http://127.0.0.1:%d", ep.Port)
	if got := harness.routeProxy(443, "/"); got != wantTarget {
		t.Fatalf("reclaimed route = %q, want %q", got, wantTarget)
	}

	harness.clearRoute(443, "/")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if harness.routeProxy(443, "/") == wantTarget {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if got := harness.routeProxy(443, "/"); got != wantTarget {
		_ = srv.Close()
		t.Fatalf("repair loop did not restore dropped route: got %q, want %q", got, wantTarget)
	}

	if err := srv.Close(); err != nil {
		t.Fatalf("srv.Close: %v", err)
	}
	if got := harness.routeProxy(443, "/"); got != "" {
		t.Fatalf("expected owned route on port 443 to be removed on shutdown, still %q", got)
	}
	if got := harness.routeProxy(8443, "/"); got != "http://127.0.0.1:9999" {
		t.Fatalf("other app route on port 8443 was touched on shutdown: got %q", got)
	}
	for _, call := range harness.recordedCalls() {
		if slices.Contains(call, "reset") {
			t.Fatalf("tailscale serve reset must never be called: %v", call)
		}
	}
}

func TestManagedTailscaleServeShutdownLeavesOtherAppUntouched(t *testing.T) {
	t.Parallel()

	otherListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen other app: %v", err)
	}
	defer otherListener.Close()
	otherProxy := fmt.Sprintf("http://127.0.0.1:%d", otherListener.Addr().(*net.TCPAddr).Port)

	harness := newFakeTailscaleHarness("devbox.tailnet.ts.net")
	home := t.TempDir()
	srv, err := StartWithConfig(context.Background(), home, ListenConfig{
		TailscaleServe:          true,
		TailscaleServePort:      8443,
		TailscaleRunner:         harness.runner,
		TailscaleHTTPClient:     harness.proxyHTTPClient(),
		TailscaleRepairInterval: time.Hour,
	}, app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
	if err != nil {
		t.Fatalf("StartWithConfig: %v", err)
	}
	if got := srv.Endpoint().PublicURL; got != "https://devbox.tailnet.ts.net:8443" {
		_ = srv.Close()
		t.Fatalf("PublicURL = %q, want https://devbox.tailnet.ts.net:8443", got)
	}

	harness.setRoute(8443, "/", otherProxy)
	if err := srv.Close(); err != nil {
		t.Fatalf("srv.Close: %v", err)
	}
	if got := harness.routeProxy(8443, "/"); got != otherProxy {
		t.Fatalf("shutdown removed route owned by another app: got %q, want %q", got, otherProxy)
	}
}

func TestManagedTailscaleServeShutdownBoundedWhenTailscaleHangs(t *testing.T) {
	t.Parallel()

	harness := newFakeTailscaleHarness("devbox.tailnet.ts.net")
	home := t.TempDir()
	srv, err := StartWithConfig(context.Background(), home, ListenConfig{
		TailscaleServe:          true,
		TailscaleRunner:         harness.runner,
		TailscaleHTTPClient:     harness.proxyHTTPClient(),
		TailscaleRepairInterval: time.Hour,
	}, app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
	if err != nil {
		t.Fatalf("StartWithConfig: %v", err)
	}

	harness.mu.Lock()
	harness.blockOff = true
	harness.mu.Unlock()

	start := time.Now()
	_ = srv.Close()
	elapsed := time.Since(start)
	if elapsed > 5*time.Second {
		t.Fatalf("shutdown exceeded 5s graceful shutdown timeout: %v", elapsed)
	}
}

func TestManagedTailscaleServeProbeFailureRollsBackRoute(t *testing.T) {
	t.Parallel()

	harness := newFakeTailscaleHarness("devbox.tailnet.ts.net")
	failingClient := &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("connection refused")
		}),
	}

	home := t.TempDir()
	_, err := StartWithConfig(context.Background(), home, ListenConfig{
		TailscaleServe:      true,
		TailscaleRunner:     harness.runner,
		TailscaleHTTPClient: failingClient,
	}, app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
	if err == nil {
		t.Fatalf("expected startup to fail when HTTPS probe fails")
	}
	var diagErr *TailscaleDiagnosticError
	if !errors.As(err, &diagErr) || diagErr.Code != TailscaleDiagProbeFailed {
		t.Fatalf("expected TailscaleDiagProbeFailed, got %v", err)
	}
	if got := harness.routeProxy(443, "/"); got != "" {
		t.Fatalf("expected failed probe to roll back route, still %q", got)
	}
}

func TestManagedTailscaleServeEnforcesRemoteModeAuthorization(t *testing.T) {
	t.Parallel()

	harness := newFakeTailscaleHarness("devbox.tailnet.ts.net")
	home := t.TempDir()
	srv, err := StartWithConfig(context.Background(), home, ListenConfig{
		TailscaleServe:          true,
		AllowedOrigins:          []string{"https://app.example.com"},
		TailscaleRunner:         harness.runner,
		TailscaleHTTPClient:     harness.proxyHTTPClient(),
		TailscaleRepairInterval: time.Hour,
	}, app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
	if err != nil {
		t.Fatalf("StartWithConfig: %v", err)
	}
	defer srv.Close()

	roToken, err := srv.App.CreatePairingToken(context.Background(), app.CreatePairingTokenInput{
		Scope: config.PairingScopeReadOnly,
		Label: "ts-client",
	})
	if err != nil {
		t.Fatalf("CreatePairingToken: %v", err)
	}

	proxyClient := harness.proxyHTTPClient()
	targetURL := fmt.Sprintf("%s/v%d/%s", srv.Endpoint().PublicURL, rpc.Version, rpc.PeerInfo)

	reqNoOrigin, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, targetURL, strings.NewReader("{}"))
	reqNoOrigin.Header.Set("Authorization", "Bearer "+roToken.Token)
	resp, err := proxyClient.Do(reqNoOrigin)
	if err != nil {
		t.Fatalf("request without origin: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("missing origin in managed Tailscale Serve remote mode: status = %d, want 403", resp.StatusCode)
	}

	reqAllowedOrigin, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, targetURL, strings.NewReader("{}"))
	reqAllowedOrigin.Header.Set("Authorization", "Bearer "+roToken.Token)
	reqAllowedOrigin.Header.Set("Origin", "https://app.example.com")
	resp, err = proxyClient.Do(reqAllowedOrigin)
	if err != nil {
		t.Fatalf("request with allowed origin: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("allowed origin with valid pairing token: status = %d, want 200", resp.StatusCode)
	}
}

func TestManagedPolicyBlocksManagedTailscaleServe(t *testing.T) {
	policyPath := filepath.Join(t.TempDir(), "managed-policy.toml")
	policyContent := "[server]\nallow_remote = false\n"
	if err := os.WriteFile(policyPath, []byte(policyContent), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(config.SetManagedPolicyPathForTest(policyPath))

	home := t.TempDir()
	_, err := StartWithConfig(context.Background(), home, ListenConfig{
		TailscaleServe: true,
		TailscaleRunner: func(context.Context, ...string) ([]byte, []byte, error) {
			t.Fatalf("tailscale runner must not be called when remote is disallowed by policy")
			return nil, nil, nil
		},
	}, app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
	if !errors.Is(err, config.ErrPolicyViolation) {
		t.Fatalf("expected ErrPolicyViolation, got %v", err)
	}
}

func TestTailscaleServeManagerTeardownRespectsContextDuringBlockedRepair(t *testing.T) {
	t.Parallel()

	harness := newFakeTailscaleHarness("devbox.tailnet.ts.net")
	var blockRepair atomic.Bool
	repairEntered := make(chan struct{})
	releaseRepair := make(chan struct{})
	var enteredOnce sync.Once

	runner := func(ctx context.Context, args ...string) ([]byte, []byte, error) {
		if blockRepair.Load() {
			enteredOnce.Do(func() { close(repairEntered) })
			<-releaseRepair
			return nil, []byte("context canceled"), context.Canceled
		}
		return harness.runner(ctx, args...)
	}

	mgr := newTailscaleServeManager(tailscaleServeOptions{
		Runner:    runner,
		LocalPort: 7420,
	})
	if _, err := mgr.Enable(context.Background()); err != nil {
		t.Fatalf("Enable: %v", err)
	}

	blockRepair.Store(true)
	repairDone := make(chan struct{})
	go func() {
		defer close(repairDone)
		mgr.repairOnce(context.Background())
	}()
	t.Cleanup(func() {
		close(releaseRepair)
		<-repairDone
	})

	select {
	case <-repairEntered:
	case <-time.After(2 * time.Second):
		t.Fatalf("repairOnce did not enter runner")
	}

	teardownCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	teardownErr := make(chan error, 1)
	go func() {
		teardownErr <- mgr.Teardown(teardownCtx)
	}()

	select {
	case err := <-teardownErr:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Teardown error = %v, want context.DeadlineExceeded", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatalf("Teardown stalled past its context timeout while repairOnce was blocked")
	}

	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if err := mgr.Teardown(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Teardown with canceled context = %v, want context.Canceled", err)
	}
}

func TestTailscaleServeManagerProbeHTTPSDoesNotBlockOnRepair(t *testing.T) {
	t.Parallel()

	harness := newFakeTailscaleHarness("devbox.tailnet.ts.net")
	var blockRepair atomic.Bool
	repairEntered := make(chan struct{})
	releaseRepair := make(chan struct{})
	var enteredOnce sync.Once

	runner := func(ctx context.Context, args ...string) ([]byte, []byte, error) {
		if blockRepair.Load() {
			enteredOnce.Do(func() { close(repairEntered) })
			<-releaseRepair
			return nil, []byte("context canceled"), context.Canceled
		}
		return harness.runner(ctx, args...)
	}

	envID := domain.EnvironmentID("env-test-123")
	var probedURL atomic.Value
	httpClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			probedURL.Store(req.URL.String())
			body, err := json.Marshal(rpc.Response[app.PeerInfo]{
				Value: app.PeerInfo{EnvironmentID: envID},
			})
			if err != nil {
				return nil, err
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(string(body))),
			}, nil
		}),
	}

	mgr := newTailscaleServeManager(tailscaleServeOptions{
		Runner:     runner,
		HTTPClient: httpClient,
		LocalPort:  7420,
	})
	if _, err := mgr.Enable(context.Background()); err != nil {
		t.Fatalf("Enable: %v", err)
	}

	blockRepair.Store(true)
	repairDone := make(chan struct{})
	go func() {
		defer close(repairDone)
		mgr.repairOnce(context.Background())
	}()
	t.Cleanup(func() {
		close(releaseRepair)
		<-repairDone
	})

	select {
	case <-repairEntered:
	case <-time.After(2 * time.Second):
		t.Fatalf("repairOnce did not enter runner")
	}

	probeCtx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()
	probeErr := make(chan error, 1)
	go func() {
		probeErr <- mgr.ProbeHTTPS(probeCtx, "local-token", envID, nil)
	}()

	select {
	case err := <-probeErr:
		if err != nil {
			t.Fatalf("ProbeHTTPS failed while repairOnce was blocked: %v", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatalf("ProbeHTTPS blocked behind repairOnce CLI subprocess")
	}

	gotURL, _ := probedURL.Load().(string)
	if !strings.HasPrefix(gotURL, "https://devbox.tailnet.ts.net/") {
		t.Fatalf("ProbeHTTPS requested %q, want prefix https://devbox.tailnet.ts.net/", gotURL)
	}
}

func TestTailscaleServeManagerSerializesCLIOperations(t *testing.T) {
	t.Parallel()

	harness := newFakeTailscaleHarness("devbox.tailnet.ts.net")
	var inFlight atomic.Int32
	var maxConcurrent atomic.Int32
	var totalCalls atomic.Int32

	runner := func(ctx context.Context, args ...string) ([]byte, []byte, error) {
		current := inFlight.Add(1)
		totalCalls.Add(1)
		for {
			prev := maxConcurrent.Load()
			if current <= prev || maxConcurrent.CompareAndSwap(prev, current) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
		defer inFlight.Add(-1)
		return harness.runner(ctx, args...)
	}

	mgr := newTailscaleServeManager(tailscaleServeOptions{
		Runner:    runner,
		LocalPort: 7420,
	})
	if _, err := mgr.Enable(context.Background()); err != nil {
		t.Fatalf("Enable: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for range 4 {
			if _, err := mgr.Enable(context.Background()); err != nil {
				t.Errorf("Enable: %v", err)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for range 4 {
			mgr.repairOnce(context.Background())
		}
	}()
	go func() {
		defer wg.Done()
		for range 4 {
			if err := mgr.Teardown(context.Background()); err != nil {
				t.Errorf("Teardown: %v", err)
			}
		}
	}()
	wg.Wait()

	if totalCalls.Load() == 0 {
		t.Fatalf("expected CLI runner invocations")
	}
	if got := maxConcurrent.Load(); got != 1 {
		t.Fatalf("max concurrent CLI operations = %d, want 1", got)
	}
}
