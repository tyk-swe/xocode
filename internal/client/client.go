package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/rpc"
	"github.com/tyk-swe/xocode/internal/ssh"
	"github.com/tyk-swe/xocode/internal/tui"
	"github.com/tyk-swe/xocode/internal/workflow"
)

var (
	ErrStopped              = errors.New("xocode server is not running")
	ErrIncompatibleProtocol = tui.ErrIncompatibleProtocol
)

const (
	reconnectInitialBackoff = 250 * time.Millisecond
	reconnectMaxBackoff     = 5 * time.Second
	relaunchMaxAttempts     = 3
	relaunchCooldown        = 15 * time.Second
	sshReconnectTimeout     = 30 * time.Second
)

type sshReconnectCall struct {
	done chan struct{}
	err  error
}

type sshTunnel interface {
	LocalPort() int
	Remote() ssh.RemoteEndpoint
	Alive() bool
	Close() error
}

var (
	sshClientVersionMu sync.RWMutex
	sshClientVersion   string
	openSSHTunnel      = func(ctx context.Context, opts ssh.TunnelOptions) (sshTunnel, error) {
		return ssh.OpenTunnel(ctx, opts)
	}
)

func SetSSHClientVersion(v string) {
	sshClientVersionMu.Lock()
	sshClientVersion = strings.TrimSpace(v)
	sshClientVersionMu.Unlock()
}

func currentSSHClientVersion() string {
	sshClientVersionMu.RLock()
	defer sshClientVersionMu.RUnlock()
	return sshClientVersion
}

type Client struct {
	home          string
	remote        bool
	pathPrefix    string
	peer          *config.PeerEnvironment
	tunnel        sshTunnel
	http          *http.Client
	mu            sync.RWMutex
	closed        bool
	endpoint      rpc.Endpoint
	reconnectMu   sync.Mutex
	reconnectCall *sshReconnectCall

	ensureFn       func(context.Context, string) (*Client, error)
	nowFn          func() time.Time
	initialBackoff time.Duration
	maxBackoff     time.Duration
	relaunchDelay  time.Duration
}

func newHTTPClient(tlsFingerprint string, insecureSkipVerify bool) *http.Client {
	transport := &http.Transport{IdleConnTimeout: 30 * time.Second}
	fp := strings.ToLower(strings.TrimSpace(tlsFingerprint))
	if fp != "" {
		transport.TLSClientConfig = &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: true,
			VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
				if len(rawCerts) == 0 {
					return fmt.Errorf("remote server presented no TLS certificate")
				}
				sum := sha256.Sum256(rawCerts[0])
				got := hex.EncodeToString(sum[:])
				if got != fp {
					return fmt.Errorf("remote TLS fingerprint mismatch: got %s, want %s", got, fp)
				}
				return nil
			},
		}
	} else if insecureSkipVerify {
		transport.TLSClientConfig = &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: true,
		}
	}
	return &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func Dial(ctx context.Context, home string) (*Client, error) {
	c := &Client{
		home: home,
		http: newHTTPClient("", false),
	}
	if err := c.connect(ctx); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func DialRemote(ctx context.Context, peer config.PeerEnvironment) (*Client, error) {
	if peer.IsSSH() {
		return dialSSHRemote(ctx, peer)
	}
	parsed, err := url.Parse(strings.TrimSpace(peer.URL))
	if err != nil {
		return nil, fmt.Errorf("parse peer url %q: %w", peer.URL, err)
	}
	scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
	if scheme == "" {
		scheme = "https"
	}
	host := parsed.Hostname()
	if host == "" {
		return nil, fmt.Errorf("peer url %q missing host", peer.URL)
	}
	port := 443
	if scheme == "http" {
		port = 80
	}
	if rawPort := parsed.Port(); rawPort != "" {
		p, err := strconv.Atoi(rawPort)
		if err != nil || p <= 0 || p > 65535 {
			return nil, fmt.Errorf("peer url %q has invalid port %q", peer.URL, rawPort)
		}
		port = p
	}
	ep := rpc.Endpoint{
		Host:           host,
		Scheme:         scheme,
		Port:           port,
		Token:          strings.TrimSpace(peer.Token),
		Version:        rpc.Version,
		TLSFingerprint: strings.TrimSpace(peer.TLSFingerprint),
	}
	c := &Client{
		remote:   true,
		http:     newHTTPClient(peer.TLSFingerprint, peer.InsecureSkipVerify),
		endpoint: ep,
	}
	if err := c.connect(ctx); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func dialSSHRemote(ctx context.Context, peer config.PeerEnvironment) (*Client, error) {
	tun, err := openSSHTunnel(ctx, ssh.TunnelOptions{
		Target:           strings.TrimSpace(peer.SSHTarget),
		RemoteHome:       strings.TrimSpace(peer.RemoteHome),
		BinaryURL:        strings.TrimSpace(peer.BinaryURL),
		ExpectedVersion:  currentSSHClientVersion(),
		ExpectedProtocol: rpc.Version,
	})
	if err != nil {
		return nil, err
	}
	remote := tun.Remote()
	peerCopy := peer
	ep := rpc.Endpoint{
		Host:    "127.0.0.1",
		Scheme:  "http",
		Port:    tun.LocalPort(),
		Token:   remote.Token,
		PID:     remote.PID,
		Version: remote.Version,
	}
	if ep.Version == 0 {
		ep.Version = rpc.Version
	}
	c := &Client{
		remote:   true,
		peer:     &peerCopy,
		tunnel:   tun,
		http:     newHTTPClient("", false),
		endpoint: ep,
	}
	if err := c.connect(ctx); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func (c *Client) isSSHPeer() bool {
	c.mu.RLock()
	peer := c.peer
	c.mu.RUnlock()
	return peer != nil && peer.IsSSH()
}

func (c *Client) ensureSSHTunnel(ctx context.Context) error {
	return c.ensureSSHTunnelReplacing(ctx, nil)
}

func (c *Client) ensureSSHTunnelReplacing(ctx context.Context, failed sshTunnel) error {
	for {
		c.mu.RLock()
		peer := c.peer
		tun := c.tunnel
		closed := c.closed
		c.mu.RUnlock()
		if closed {
			return ErrStopped
		}
		if peer == nil || !peer.IsSSH() {
			return nil
		}
		if tun != nil && tun.Alive() && (failed == nil || tun != failed) {
			return nil
		}

		c.reconnectMu.Lock()
		c.mu.RLock()
		peer = c.peer
		tun = c.tunnel
		closed = c.closed
		c.mu.RUnlock()
		if closed {
			c.reconnectMu.Unlock()
			return ErrStopped
		}
		if peer == nil || !peer.IsSSH() {
			c.reconnectMu.Unlock()
			return nil
		}
		if tun != nil && tun.Alive() && (failed == nil || tun != failed) {
			c.reconnectMu.Unlock()
			return nil
		}
		if call := c.reconnectCall; call != nil {
			c.reconnectMu.Unlock()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-call.done:
				if call.err != nil && errors.Is(call.err, context.Canceled) && ctx.Err() == nil {
					continue
				}
				return call.err
			}
		}
		call := &sshReconnectCall{done: make(chan struct{})}
		c.reconnectCall = call
		c.reconnectMu.Unlock()

		reconnCtx, cancel := context.WithTimeout(ctx, sshReconnectTimeout)
		next, err := openSSHTunnel(reconnCtx, ssh.TunnelOptions{
			Target:           strings.TrimSpace(peer.SSHTarget),
			RemoteHome:       strings.TrimSpace(peer.RemoteHome),
			BinaryURL:        strings.TrimSpace(peer.BinaryURL),
			ExpectedVersion:  currentSSHClientVersion(),
			ExpectedProtocol: rpc.Version,
		})
		cancel()

		if err == nil {
			remote := next.Remote()
			ep := rpc.Endpoint{
				Host:    "127.0.0.1",
				Scheme:  "http",
				Port:    next.LocalPort(),
				Token:   remote.Token,
				PID:     remote.PID,
				Version: remote.Version,
			}
			if ep.Version == 0 {
				ep.Version = rpc.Version
			}
			c.mu.Lock()
			if c.closed {
				c.mu.Unlock()
				_ = next.Close()
				err = ErrStopped
			} else {
				old := c.tunnel
				hc := c.http
				c.tunnel = next
				c.endpoint = ep
				c.mu.Unlock()
				if hc != nil {
					hc.CloseIdleConnections()
				}
				if old != nil {
					_ = old.Close()
				}
			}
		}

		c.reconnectMu.Lock()
		call.err = err
		close(call.done)
		c.reconnectCall = nil
		c.reconnectMu.Unlock()
		return err
	}
}

func (c *Client) DialPeerProxy(ctx context.Context, peerIdentifier string) (*Client, error) {
	trimmed := strings.TrimSpace(peerIdentifier)
	if trimmed == "" {
		return nil, fmt.Errorf("peer identifier is required")
	}
	c.mu.RLock()
	ep := c.endpoint
	c.mu.RUnlock()
	proxied := &Client{
		remote:     true,
		pathPrefix: "peer/" + url.PathEscape(trimmed) + "/",
		http:       newHTTPClient(ep.TLSFingerprint, false),
		endpoint:   ep,
	}
	if err := proxied.connect(ctx); err != nil {
		proxied.Close()
		return nil, err
	}
	return proxied, nil
}
func (c *Client) connect(ctx context.Context) error {
	var e rpc.Endpoint
	if c.remote {
		if err := c.ensureSSHTunnel(ctx); err != nil {
			return err
		}
		c.mu.RLock()
		e = c.endpoint
		c.mu.RUnlock()
	} else {
		data, err := os.ReadFile(rpc.RunPath(c.home, "server.json"))
		if errors.Is(err, os.ErrNotExist) {
			return ErrStopped
		}
		if err != nil {
			return err
		}
		if err := json.Unmarshal(data, &e); err != nil {
			return err
		}
		if e.Port <= 0 {
			return ErrStopped
		}
		if e.EffectiveScheme() == "https" && e.TLSFingerprint != "" {
			c.mu.Lock()
			c.http.CloseIdleConnections()
			c.http = newHTTPClient(e.TLSFingerprint, false)
			c.mu.Unlock()
		}
	}
	timeout := 2 * time.Second
	if c.pathPrefix != "" {
		timeout = sshReconnectTimeout
	}
	ping, stop := context.WithTimeout(ctx, timeout)
	defer stop()
	if e.Version != rpc.Version {
		dialer := net.Dialer{Timeout: 2 * time.Second}
		conn, dialErr := dialer.DialContext(ping, "tcp", e.DialAddr())
		if dialErr != nil {
			var op *net.OpError
			if errors.As(dialErr, &op) && op.Op == "dial" {
				return ErrStopped
			}
			return dialErr
		}
		_ = conn.Close()
		return fmt.Errorf("%w %d (client %d), stop the server with the matching version", ErrIncompatibleProtocol, e.Version, rpc.Version)
	}
	body, err := c.request(ping, e, "status", nil)
	if err != nil {
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			return ErrStopped
		}
		return err
	}
	body.Close()
	c.mu.Lock()
	c.endpoint = e
	c.mu.Unlock()
	return nil
}

func (c *Client) Close() {
	c.mu.Lock()
	c.closed = true
	hc := c.http
	tun := c.tunnel
	c.tunnel = nil
	c.mu.Unlock()
	if hc != nil {
		hc.CloseIdleConnections()
	}
	if tun != nil {
		_ = tun.Close()
	}
}

func (c *Client) PID() int { c.mu.RLock(); defer c.mu.RUnlock(); return c.endpoint.PID }

func (c *Client) Endpoint() rpc.Endpoint { c.mu.RLock(); defer c.mu.RUnlock(); return c.endpoint }

func (c *Client) serverToken() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.endpoint.Token
}

func (c *Client) Request(ctx context.Context, path string, data []byte) (io.ReadCloser, error) {
	if c.isSSHPeer() {
		if err := c.ensureSSHTunnel(ctx); err != nil {
			return nil, err
		}
	}
	c.mu.RLock()
	e := c.endpoint
	tun := c.tunnel
	c.mu.RUnlock()
	body, err := c.request(ctx, e, path, data)
	if err == nil || !c.isSSHPeer() || ctx.Err() != nil || !isSSHReconnectableError(err) {
		return body, err
	}
	if reconnErr := c.ensureSSHTunnelReplacing(ctx, tun); reconnErr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	if !domain.IsIdempotentPeerRead(path) && !isDialError(err) {
		return nil, err
	}
	c.mu.RLock()
	refreshed := c.endpoint
	c.mu.RUnlock()
	return c.request(ctx, refreshed, path, data)
}

func (c *Client) request(ctx context.Context, e rpc.Endpoint, path string, data []byte) (io.ReadCloser, error) {
	res, err := c.requestResponse(ctx, e, path, data)
	if err != nil {
		return nil, err
	}
	return res.Body, nil
}

func (c *Client) requestResponse(ctx context.Context, e rpc.Endpoint, path string, data []byte) (*http.Response, error) {
	fullPath := c.pathPrefix + strings.TrimPrefix(path, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.URL(fullPath), bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+e.Token)
	req.Header.Set("Content-Type", "application/json")
	c.mu.RLock()
	hc := c.http
	c.mu.RUnlock()
	res, err := hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, formatTransportError(err)
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, fmt.Errorf("xocode server %s: %s", path, res.Status)
	}
	return res, nil
}

type transportError struct {
	msg string
	err error
}

func (e *transportError) Error() string { return e.msg }
func (e *transportError) Unwrap() error { return e.err }

func formatTransportError(err error) error {
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return &transportError{msg: "Cannot reach the xocode server; it may have stopped", err: err}
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return &transportError{msg: "Request to the xocode server timed out", err: err}
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return &transportError{msg: "Lost connection to the xocode server", err: err}
	}
	return &transportError{msg: "Unable to reach the xocode server", err: err}
}

func isDialError(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

func isSSHReconnectableError(err error) bool {
	return isDialError(err) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func (c *Client) openEventStream(ctx context.Context, path string) (io.ReadCloser, int64, error) {
	if c.isSSHPeer() {
		if err := c.ensureSSHTunnel(ctx); err != nil {
			return nil, 0, err
		}
	}
	c.mu.RLock()
	e := c.endpoint
	tun := c.tunnel
	c.mu.RUnlock()
	res, err := c.requestResponse(ctx, e, path, nil)
	if err != nil && c.isSSHPeer() && ctx.Err() == nil && isSSHReconnectableError(err) {
		if reconnErr := c.ensureSSHTunnelReplacing(ctx, tun); reconnErr == nil {
			c.mu.RLock()
			refreshed := c.endpoint
			c.mu.RUnlock()
			res, err = c.requestResponse(ctx, refreshed, path, nil)
		} else if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
	}
	if err != nil {
		return nil, 0, err
	}
	var stateVer int64
	if raw := res.Header.Get(rpc.StateVersionHeader); raw != "" {
		if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil && parsed > 0 {
			stateVer = parsed
		}
	}
	return res.Body, stateVer, nil
}

type Event = tui.Event

const (
	EventThreadUpdated = tui.EventThreadUpdated
	EventResync        = tui.EventResync
)

var _ tui.Backend = (*UI)(nil)

type UI struct {
	*Client
	cfgMu sync.RWMutex
	cfg   config.Config
}

func (c *Client) TUIBackend(ctx context.Context) (*UI, error) {
	cfg, err := c.Config(ctx)
	return &UI{Client: c, cfg: cfg}, err
}

func (u *UI) DefaultConfig() config.Config {
	u.cfgMu.RLock()
	defer u.cfgMu.RUnlock()
	return u.cfg.Clone()
}

func (u *UI) SetTheme(ctx context.Context, theme string) error {
	normalized := strings.ToLower(strings.TrimSpace(theme))
	if !config.ValidTheme(normalized) {
		return fmt.Errorf("invalid theme %q (expected auto, dark, or light)", theme)
	}
	for range 16 {
		snap, err := rpc.ConfigForEdit.Invoke(ctx, u.Client, rpc.Empty{})
		if err != nil {
			return err
		}
		var cfg config.Config
		if _, err := toml.Decode(snap.Data, &cfg); err != nil {
			return err
		}
		if cfg.Providers == nil {
			cfg.Providers = make(map[domain.ProviderInstanceID]config.ProviderInstanceConfig)
		}
		cfg.Defaults.Theme = normalized
		var data strings.Builder
		if err := toml.NewEncoder(&data).Encode(cfg); err != nil {
			return err
		}
		_, err = rpc.SaveConfig.Invoke(ctx, u.Client, rpc.SaveConfigInput{
			Data:         data.String(),
			ExpectedHash: snap.Hash,
		})
		if errors.Is(err, config.ErrConfigConflict) {
			continue
		}
		if err != nil {
			return err
		}
		u.cfgMu.Lock()
		u.cfg.Defaults.Theme = normalized
		u.cfgMu.Unlock()
		return nil
	}
	return config.ErrConfigConflict
}

func (u *UI) SetToolCallVisibility(ctx context.Context, visibility string) error {
	normalized := strings.ToLower(strings.TrimSpace(visibility))
	if !config.ValidToolCallVisibility(normalized) {
		return fmt.Errorf("invalid tui.tool_call_visibility %q (expected show_all, hide_successful, hide_all, or zen)", visibility)
	}
	for range 16 {
		snap, err := rpc.ConfigForEdit.Invoke(ctx, u.Client, rpc.Empty{})
		if err != nil {
			return err
		}
		var cfg config.Config
		if _, err := toml.Decode(snap.Data, &cfg); err != nil {
			return err
		}
		if cfg.Providers == nil {
			cfg.Providers = make(map[domain.ProviderInstanceID]config.ProviderInstanceConfig)
		}
		cfg.TUI.ToolCallVisibility = normalized
		var data strings.Builder
		if err := toml.NewEncoder(&data).Encode(cfg); err != nil {
			return err
		}
		_, err = rpc.SaveConfig.Invoke(ctx, u.Client, rpc.SaveConfigInput{
			Data:         data.String(),
			ExpectedHash: snap.Hash,
		})
		if errors.Is(err, config.ErrConfigConflict) {
			continue
		}
		if err != nil {
			return err
		}
		u.cfgMu.Lock()
		u.cfg.TUI.ToolCallVisibility = normalized
		u.cfgMu.Unlock()
		return nil
	}
	return config.ErrConfigConflict
}

func (u *UI) SetHiddenTags(ctx context.Context, tags []string) error {
	normalized, err := domain.NormalizeThreadTags(tags)
	if err != nil {
		return err
	}
	for range 16 {
		snap, err := rpc.ConfigForEdit.Invoke(ctx, u.Client, rpc.Empty{})
		if err != nil {
			return err
		}
		var cfg config.Config
		if _, err := toml.Decode(snap.Data, &cfg); err != nil {
			return err
		}
		if cfg.Providers == nil {
			cfg.Providers = make(map[domain.ProviderInstanceID]config.ProviderInstanceConfig)
		}
		cfg.TUI.HiddenTags = normalized
		var data strings.Builder
		if err := toml.NewEncoder(&data).Encode(cfg); err != nil {
			return err
		}
		_, err = rpc.SaveConfig.Invoke(ctx, u.Client, rpc.SaveConfigInput{
			Data:         data.String(),
			ExpectedHash: snap.Hash,
		})
		if errors.Is(err, config.ErrConfigConflict) {
			continue
		}
		if err != nil {
			return err
		}
		u.cfgMu.Lock()
		u.cfg.TUI.HiddenTags = normalized
		u.cfgMu.Unlock()
		return nil
	}
	return config.ErrConfigConflict
}

func (c *Client) Subscribe(ctx context.Context) (<-chan tui.Event, func(), error) {
	return c.SubscribeSince(ctx, 0)
}

func (c *Client) SubscribeSince(ctx context.Context, since int64) (<-chan tui.Event, func(), error) {
	watch, cancel := context.WithCancel(ctx)
	initialPath := "events"
	if since > 0 {
		initialPath = fmt.Sprintf("events?since=%d", since)
	}
	body, stateVer, err := c.openEventStream(watch, initialPath)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	token := c.serverToken()
	cursor := since
	if since == 0 {
		stateVer = 0
	}
	updateCursor := func(ev tui.Event, seq int64, frameState int64) {
		if ev.Type == tui.EventResync {
			if seq >= 0 {
				cursor = seq
			}
			if frameState > 0 {
				stateVer = frameState
			}
			return
		}
		if seq > cursor {
			cursor = seq
		}
	}
	out := make(chan tui.Event, 16)
	done := make(chan struct{})
	emit := func(ev tui.Event) bool {
		select {
		case out <- ev:
			return true
		case <-watch.Done():
			return false
		}
	}
	initialDelay := c.initialBackoff
	if initialDelay <= 0 {
		initialDelay = reconnectInitialBackoff
	}
	maxDelay := c.maxBackoff
	if maxDelay <= 0 {
		maxDelay = reconnectMaxBackoff
	}
	cooldown := c.relaunchDelay
	if cooldown <= 0 {
		cooldown = relaunchCooldown
	}
	ensure := c.ensureFn
	if ensure == nil {
		ensure = Ensure
	}
	now := c.nowFn
	if now == nil {
		now = time.Now
	}
	go func() {
		defer close(done)
		defer close(out)
		for {
			readEvents(watch, body, out, updateCursor)
			if watch.Err() != nil {
				return
			}
			if !emit(tui.Event{
				Type:            tui.EventConnectionStatus,
				ConnectionState: tui.ConnectionReconnecting,
				Message:         "Server disconnected, reconnecting",
			}) {
				return
			}
			delay := initialDelay
			stoppedChecks := 0
			relaunchAttempts := 0
			var lastRelaunchAt time.Time
			disconnectedNotified := false
			for {
				timer := time.NewTimer(delay)
				select {
				case <-watch.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
				delay = nextReconnectBackoff(delay, maxDelay)

				err := c.connect(watch)
				if errors.Is(err, ErrIncompatibleProtocol) {
					emit(tui.Event{
						Type:            tui.EventConnectionStatus,
						ConnectionState: tui.ConnectionIncompatible,
						Message:         err.Error(),
						Err:             err,
					})
					return
				}
				if !c.remote && errors.Is(err, ErrStopped) {
					stoppedChecks++
					canRelaunch := stoppedChecks >= 2 &&
						relaunchAttempts < relaunchMaxAttempts &&
						(lastRelaunchAt.IsZero() || now().Sub(lastRelaunchAt) >= cooldown)
					if canRelaunch {
						relaunchAttempts++
						lastRelaunchAt = now()
						launched, launchErr := ensure(watch, c.home)
						if launched != nil {
							launched.Close()
						}
						if errors.Is(launchErr, ErrIncompatibleProtocol) {
							emit(tui.Event{
								Type:            tui.EventConnectionStatus,
								ConnectionState: tui.ConnectionIncompatible,
								Message:         launchErr.Error(),
								Err:             launchErr,
							})
							return
						}
						if launchErr == nil {
							err = c.connect(watch)
						} else if relaunchAttempts >= relaunchMaxAttempts && !disconnectedNotified {
							disconnectedNotified = true
							if !emit(tui.Event{
								Type:            tui.EventConnectionStatus,
								ConnectionState: tui.ConnectionDisconnected,
								Message:         "Unable to restart the xocode server automatically",
								Err:             launchErr,
							}) {
								return
							}
						}
					} else if relaunchAttempts >= relaunchMaxAttempts && !disconnectedNotified {
						disconnectedNotified = true
						if !emit(tui.Event{
							Type:            tui.EventConnectionStatus,
							ConnectionState: tui.ConnectionDisconnected,
							Message:         "Unable to restart the xocode server automatically",
						}) {
							return
						}
					}
				}
				if err != nil {
					if errors.Is(err, ErrIncompatibleProtocol) {
						emit(tui.Event{
							Type:            tui.EventConnectionStatus,
							ConnectionState: tui.ConnectionIncompatible,
							Message:         err.Error(),
							Err:             err,
						})
						return
					}
					continue
				}
				nextToken := c.serverToken()
				reconnectPath := "events"
				if nextToken == token && cursor > 0 {
					if stateVer > 0 {
						reconnectPath = fmt.Sprintf("events?since=%d&state=%d", cursor, stateVer)
					} else {
						reconnectPath = fmt.Sprintf("events?since=%d", cursor)
					}
				}
				next, nextStateVer, err := c.openEventStream(watch, reconnectPath)
				if err == nil {
					if nextToken != token {
						token = nextToken
						cursor = 0
						stateVer = 0
					} else if stateVer == 0 && cursor > 0 {
						stateVer = nextStateVer
					}
					body = next
					if !emit(tui.Event{
						Type:            tui.EventConnectionStatus,
						ConnectionState: tui.ConnectionConnected,
					}) {
						body.Close()
						return
					}
					if !emit(tui.Event{Type: tui.EventResync}) {
						body.Close()
						return
					}
					break
				}
			}
		}
	}()
	return out, func() { cancel(); <-done }, nil
}

func nextReconnectBackoff(current, limit time.Duration) time.Duration {
	if current <= 0 {
		return reconnectInitialBackoff
	}
	next := current * 2
	if next > limit {
		return limit
	}
	return next
}

func readEvents(ctx context.Context, body io.ReadCloser, out chan<- tui.Event, onFrame func(tui.Event, int64, int64)) {
	defer body.Close()
	decoder := json.NewDecoder(body)
	for expected := uint64(1); ; expected++ {
		var frame rpc.Frame
		if decoder.Decode(&frame) != nil || frame.Sequence != expected {
			return
		}
		ev := frame.Event
		if ev.DurableSequence == 0 && frame.DurableSequence > 0 {
			ev.DurableSequence = frame.DurableSequence
		}
		if onFrame != nil {
			onFrame(ev, frame.DurableSequence, frame.StateVersion)
		}
		select {
		case <-ctx.Done():
			return
		case out <- ev:
		}
	}
}

func absolute(path string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return path
	}
	if strings.HasPrefix(trimmed, "file://") {
		if u, err := url.Parse(trimmed); err == nil && u.Scheme == "file" && (u.Host == "" || strings.EqualFold(u.Host, "localhost")) && u.Path != "" {
			trimmed = filepath.FromSlash(u.Path)
		}
	}
	if trimmed == "~" || strings.HasPrefix(trimmed, "~/") || (os.PathSeparator != '/' && strings.HasPrefix(trimmed, "~"+string(os.PathSeparator))) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if trimmed == "~" {
				trimmed = home
			} else {
				trimmed = filepath.Join(home, trimmed[2:])
			}
		}
	}
	if filepath.IsAbs(trimmed) {
		return filepath.Clean(trimmed)
	}
	if resolved, err := filepath.Abs(trimmed); err == nil {
		return resolved
	}
	return path
}

func absolutePaths(paths []string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = absolute(p)
	}
	return out
}

func projectQuery(value string) string {
	trimmed := strings.TrimSpace(value)
	explicitPath := filepath.IsAbs(trimmed) ||
		trimmed == "." || trimmed == ".." || trimmed == "~" ||
		strings.HasPrefix(trimmed, "./") || strings.HasPrefix(trimmed, "../") ||
		strings.HasPrefix(trimmed, "~/") || strings.HasPrefix(trimmed, "file://") ||
		(os.PathSeparator != '/' && (strings.HasPrefix(trimmed, "."+string(os.PathSeparator)) ||
			strings.HasPrefix(trimmed, ".."+string(os.PathSeparator)) ||
			strings.HasPrefix(trimmed, "~"+string(os.PathSeparator))))
	if explicitPath {
		return absolute(trimmed)
	}
	if fi, err := os.Stat(trimmed); err == nil && fi.IsDir() {
		return absolute(trimmed)
	}
	return value
}

func workflowName(value string) string {
	if workflow.IsYAMLFile(value) {
		return absolute(value)
	}
	return value
}

func projectQueries(values []string) []string {
	queries := make([]string, len(values))
	for i, v := range values {
		queries[i] = projectQuery(v)
	}
	return queries
}
