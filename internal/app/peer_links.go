package app

import (
	"bytes"
	"cmp"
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
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/ssh"
)

const (
	peerLoopbackProbeTimeout      = 3 * time.Second
	peerRemoteProbeTimeout        = 10 * time.Second
	peerProbeRetryDelay           = 500 * time.Millisecond
	peerRevokeTimeout             = 5 * time.Second
	singleURLPeerRetryMaxAttempts = 3
	singleURLPeerRetryBaseBackoff = 200 * time.Millisecond
	singleURLPeerRetryMaxBackoff  = 1 * time.Second

	PeerStreamErrorTrailer              = "X-Xocode-Stream-Error"
	PeerStreamDisconnectedEventType     = "peer.disconnected"
	defaultSSHTunnelIdleTTL             = 10 * time.Minute
	defaultSSHTunnelReapInterval        = time.Minute
	peerHTTPIdleConnTimeout             = 30 * time.Second
	peerHTTPMaxIdleConnsPerHost         = 16
	defaultPeerHTTPClientPoolMaxEntries = 32
)

var (
	peerProbeRetryBackoff = peerProbeRetryDelay
	peerSingleURLBackoff  = singleURLPeerRetryBaseBackoff
)

type peerStreamDisconnectEvent struct {
	Type  string `json:"type"`
	Error string `json:"error"`
}

func isLoopbackPeerURL(rawURL string) bool {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func peerProbeTimeoutForURL(rawURL string) time.Duration {
	if isLoopbackPeerURL(rawURL) {
		return peerLoopbackProbeTimeout
	}
	return peerRemoteProbeTimeout
}

func isDialTransportError(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

func isTLSError(err error) bool {
	if err == nil {
		return false
	}
	var unknownAuth x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	var certInvalid x509.CertificateInvalidError
	var recordErr tls.RecordHeaderError
	if errors.As(err, &unknownAuth) || errors.As(err, &hostErr) || errors.As(err, &certInvalid) || errors.As(err, &recordErr) {
		return true
	}
	return strings.Contains(err.Error(), "TLS fingerprint mismatch") || strings.Contains(err.Error(), "no TLS certificate")
}

func isTransientPeerTransportError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || isTLSError(err) {
		return false
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		if errors.Is(urlErr.Err, context.Canceled) || isTLSError(urlErr.Err) {
			return false
		}
	}
	var op *net.OpError
	if errors.As(err, &op) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func waitWithContext(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func nextPeerRetryBackoff(current, limit time.Duration) time.Duration {
	if current <= 0 {
		return limit
	}
	next := current * 2
	if limit > 0 && next > limit {
		return limit
	}
	return next
}

func isIdempotentPeerTool(req domain.PeerMCPCallInput) bool {
	name := strings.ToLower(strings.TrimSpace(req.ToolName))
	for _, suffix := range []string{"_list", "_read", "_get", "_status", "_diff", "_search", "_inspect", "_summary"} {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	if len(req.Arguments) == 0 {
		return false
	}
	var args map[string]any
	if err := json.Unmarshal(req.Arguments, &args); err != nil {
		return false
	}
	if v, ok := args["clientRequestId"].(string); ok && strings.TrimSpace(v) != "" {
		return true
	}
	if v, ok := args["idempotencyKey"].(string); ok && strings.TrimSpace(v) != "" {
		return true
	}
	return false
}

type SSHTunnel interface {
	LocalPort() int
	Remote() ssh.RemoteEndpoint
	Alive() bool
	Close() error
}

type SSHTunnelOpener func(ctx context.Context, opts ssh.TunnelOptions) (SSHTunnel, error)

func defaultSSHTunnelOpener(ctx context.Context, opts ssh.TunnelOptions) (SSHTunnel, error) {
	return ssh.OpenTunnel(ctx, opts)
}

type pooledSSHTunnel struct {
	tunnel    SSHTunnel
	configKey string
	lastUsed  time.Time
	active    int
}

type tunnelOpenCall struct {
	done      chan struct{}
	configKey string
	gen       uint64
	err       error
}

type sshTunnelPool struct {
	mu           sync.Mutex
	entries      map[string]*pooledSSHTunnel
	inflight     map[string]*tunnelOpenCall
	gen          map[string]uint64
	opener       SSHTunnelOpener
	idleTTL      time.Duration
	reapInterval time.Duration
	now          func() time.Time
	closed       bool
	stopCh       chan struct{}
	doneCh       chan struct{}
	startOnce    sync.Once
	closeOnce    sync.Once
}

func newSSHTunnelPool(opener SSHTunnelOpener, idleTTL, reapInterval time.Duration) *sshTunnelPool {
	if opener == nil {
		opener = defaultSSHTunnelOpener
	}
	if idleTTL <= 0 {
		idleTTL = defaultSSHTunnelIdleTTL
	}
	if reapInterval <= 0 {
		reapInterval = defaultSSHTunnelReapInterval
	}
	return &sshTunnelPool{
		entries:      make(map[string]*pooledSSHTunnel),
		inflight:     make(map[string]*tunnelOpenCall),
		gen:          make(map[string]uint64),
		opener:       opener,
		idleTTL:      idleTTL,
		reapInterval: reapInterval,
		now:          func() time.Time { return time.Now().UTC() },
	}
}

func sshTunnelConfigKey(link domain.PeerLink) string {
	return strings.Join([]string{
		strings.TrimSpace(link.SSHTarget),
		strings.TrimSpace(link.RemoteHome),
		strings.TrimSpace(link.BinaryURL),
	}, "\x00")
}

func (p *sshTunnelPool) Start(ctx context.Context) {
	if p == nil {
		return
	}
	p.startOnce.Do(func() {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return
		}
		stopCh := make(chan struct{})
		doneCh := make(chan struct{})
		p.stopCh = stopCh
		p.doneCh = doneCh
		interval := p.reapInterval
		p.mu.Unlock()

		go func() {
			defer close(doneCh)
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-stopCh:
					return
				case <-ctx.Done():
					return
				case <-ticker.C:
					p.reapIdle()
				}
			}
		}()
	})
}

func (p *sshTunnelPool) reapIdle() {
	if p == nil {
		return
	}
	now := p.now()
	var toClose []SSHTunnel
	p.mu.Lock()
	for name, entry := range p.entries {
		if !entry.tunnel.Alive() || (entry.active == 0 && now.Sub(entry.lastUsed) >= p.idleTTL) {
			delete(p.entries, name)
			toClose = append(toClose, entry.tunnel)
		}
	}
	p.mu.Unlock()
	for _, tun := range toClose {
		_ = tun.Close()
	}
}

func (p *sshTunnelPool) Acquire(ctx context.Context, link domain.PeerLink) (string, string, func(), error) {
	if p == nil {
		return "", "", nil, fmt.Errorf("SSH tunnel pool is unavailable")
	}
	name := strings.TrimSpace(link.Name)
	target := strings.TrimSpace(link.SSHTarget)
	if name == "" || target == "" {
		return "", "", nil, fmt.Errorf("SSH peer name and target are required")
	}
	cfgKey := sshTunnelConfigKey(link)

	for {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return "", "", nil, fmt.Errorf("SSH tunnel pool is closed")
		}
		var stale SSHTunnel
		if entry, ok := p.entries[name]; ok {
			if entry.configKey == cfgKey && entry.tunnel.Alive() {
				entry.active++
				baseURL := fmt.Sprintf("http://127.0.0.1:%d", entry.tunnel.LocalPort())
				token := strings.TrimSpace(entry.tunnel.Remote().Token)
				p.mu.Unlock()
				return baseURL, token, func() {
					p.mu.Lock()
					defer p.mu.Unlock()
					entry.active--
					entry.lastUsed = p.now()
				}, nil
			}
			delete(p.entries, name)
			stale = entry.tunnel
		}
		if call, ok := p.inflight[name]; ok && call.configKey == cfgKey && call.gen == p.gen[name] {
			p.mu.Unlock()
			if stale != nil {
				_ = stale.Close()
			}
			select {
			case <-call.done:
				if call.err != nil {
					return "", "", nil, call.err
				}
				continue
			case <-ctx.Done():
				return "", "", nil, ctx.Err()
			}
		}
		startGen := p.gen[name]
		call := &tunnelOpenCall{
			done:      make(chan struct{}),
			configKey: cfgKey,
			gen:       startGen,
		}
		p.inflight[name] = call
		opener := p.opener
		p.mu.Unlock()

		if stale != nil {
			_ = stale.Close()
		}

		tun, err := opener(ctx, ssh.TunnelOptions{
			Target:           target,
			RemoteHome:       strings.TrimSpace(link.RemoteHome),
			BinaryURL:        strings.TrimSpace(link.BinaryURL),
			ExpectedProtocol: domain.RPCProtocolVersion,
		})

		var closeLater SSHTunnel
		p.mu.Lock()
		if p.inflight[name] == call {
			delete(p.inflight, name)
		}
		if err != nil {
			call.err = err
		} else if p.closed {
			closeLater = tun
			call.err = fmt.Errorf("SSH tunnel pool is closed")
		} else if p.gen[name] != startGen {
			closeLater = tun
			call.err = fmt.Errorf("SSH peer %q was updated or removed while connecting", name)
		} else {
			if existing, ok := p.entries[name]; ok {
				closeLater = existing.tunnel
			}
			p.entries[name] = &pooledSSHTunnel{
				tunnel:    tun,
				configKey: cfgKey,
				lastUsed:  p.now(),
			}
		}
		close(call.done)
		p.mu.Unlock()

		if closeLater != nil {
			_ = closeLater.Close()
		}
		if call.err != nil {
			return "", "", nil, call.err
		}
	}
}

func (p *sshTunnelPool) Invalidate(name string) {
	if p == nil {
		return
	}
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return
	}
	var toClose SSHTunnel
	p.mu.Lock()
	p.gen[trimmed]++
	if entry, ok := p.entries[trimmed]; ok {
		delete(p.entries, trimmed)
		toClose = entry.tunnel
	}
	p.mu.Unlock()
	if toClose != nil {
		_ = toClose.Close()
	}
}

func (p *sshTunnelPool) Close() {
	if p == nil {
		return
	}
	p.closeOnce.Do(func() {
		var toClose []SSHTunnel
		p.mu.Lock()
		p.closed = true
		stopCh := p.stopCh
		doneCh := p.doneCh
		for name, entry := range p.entries {
			delete(p.entries, name)
			toClose = append(toClose, entry.tunnel)
		}
		p.mu.Unlock()

		if stopCh != nil {
			close(stopCh)
		}
		if doneCh != nil {
			<-doneCh
		}
		for _, tun := range toClose {
			_ = tun.Close()
		}
	})
}

func (a *App) migrateLegacySSHPeers(ctx context.Context) error {
	if a.store == nil {
		return nil
	}
	peers := a.Config().Peers
	if len(peers) == 0 {
		return nil
	}
	now := time.Now().UTC()
	for name, peer := range peers {
		if !peer.IsSSH() {
			continue
		}
		peerName := cmp.Or(strings.TrimSpace(peer.Name), strings.TrimSpace(name))
		sshTarget := strings.TrimSpace(peer.SSHTarget)
		if peerName == "" || sshTarget == "" {
			continue
		}
		if _, found, err := a.store.PeerLinks().GetByName(ctx, peerName); err != nil {
			return err
		} else if found {
			continue
		}
		if peer.EnvironmentID != "" {
			if _, found, err := a.store.PeerLinks().GetByEnvironmentID(ctx, peer.EnvironmentID); err != nil {
				return err
			} else if found {
				continue
			}
		}
		linkedAt := peer.LinkedAt
		if linkedAt.IsZero() {
			linkedAt = now
		}
		scope := strings.TrimSpace(peer.Scope)
		if !config.ValidPairingScope(scope) {
			scope = config.PairingScopeOperate
		}
		link := domain.PeerLink{
			EnvironmentID: peer.EnvironmentID,
			Name:          peerName,
			Label:         peerName,
			Transport:     domain.PeerLinkTransportSSH,
			SSHTarget:     sshTarget,
			RemoteHome:    strings.TrimSpace(peer.RemoteHome),
			BinaryURL:     strings.TrimSpace(peer.BinaryURL),
			ActiveURL:     "ssh://" + sshTarget,
			GrantedScope:  scope,
			Status:        domain.PeerLinkStatusUnverified,
			LinkedAt:      linkedAt,
			UpdatedAt:     linkedAt,
		}
		if err := a.store.PeerLinks().Upsert(ctx, link); err != nil {
			return err
		}
	}
	return nil
}

type peerRPCResponse[T any] struct {
	Code  string `json:"Code,omitempty"`
	Value T      `json:"Value"`
	Error string `json:"Error,omitempty"`
}

func normalizeCandidateURLs(raw []string) ([]string, error) {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		parsed, err := url.Parse(trimmed)
		if err != nil || parsed.Hostname() == "" || parsed.User != nil {
			return nil, fmt.Errorf("invalid peer URL %q: expected absolute http or https URL without embedded credentials", item)
		}
		scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
		if scheme != "http" && scheme != "https" {
			return nil, fmt.Errorf("invalid peer URL %q: expected http or https scheme", item)
		}
		normalized := strings.TrimRight(parsed.String(), "/")
		if _, dup := seen[normalized]; dup {
			continue
		}
		seen[normalized] = struct{}{}
		out = append(out, normalized)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("at least one peer URL is required")
	}
	return out, nil
}

type peerHTTPClientKey struct {
	tlsFingerprint     string
	insecureSkipVerify bool
}

func normalizePeerHTTPClientKey(tlsFingerprint string, insecureSkipVerify bool) peerHTTPClientKey {
	fp := strings.ToLower(strings.TrimSpace(tlsFingerprint))
	if fp != "" {
		return peerHTTPClientKey{tlsFingerprint: fp}
	}
	return peerHTTPClientKey{insecureSkipVerify: insecureSkipVerify}
}

type pooledPeerHTTPClient struct {
	client   *http.Client
	lastUsed uint64
}

type peerHTTPClientPool struct {
	mu         sync.Mutex
	entries    map[peerHTTPClientKey]*pooledPeerHTTPClient
	maxEntries int
	seq        uint64
	closed     bool
	newClient  func(peerHTTPClientKey) *http.Client
}

func newPeerHTTPClientPool(maxEntries int) *peerHTTPClientPool {
	if maxEntries <= 0 {
		maxEntries = defaultPeerHTTPClientPoolMaxEntries
	}
	return &peerHTTPClientPool{
		entries:    make(map[peerHTTPClientKey]*pooledPeerHTTPClient),
		maxEntries: maxEntries,
		newClient: func(key peerHTTPClientKey) *http.Client {
			return newPeerHTTPClient(key.tlsFingerprint, key.insecureSkipVerify)
		},
	}
}

func (p *peerHTTPClientPool) Get(tlsFingerprint string, insecureSkipVerify bool) *http.Client {
	key := normalizePeerHTTPClientKey(tlsFingerprint, insecureSkipVerify)
	if p == nil {
		return newPeerHTTPClient(key.tlsFingerprint, key.insecureSkipVerify)
	}

	var evicted *http.Client
	p.mu.Lock()
	if p.closed {
		build := p.newClient
		p.mu.Unlock()
		return build(key)
	}
	if entry, ok := p.entries[key]; ok {
		p.seq++
		entry.lastUsed = p.seq
		client := entry.client
		p.mu.Unlock()
		return client
	}
	if len(p.entries) >= p.maxEntries {
		var oldestKey peerHTTPClientKey
		var oldestSeq uint64
		first := true
		for k, entry := range p.entries {
			if first || entry.lastUsed < oldestSeq {
				oldestKey = k
				oldestSeq = entry.lastUsed
				first = false
			}
		}
		if !first {
			evicted = p.entries[oldestKey].client
			delete(p.entries, oldestKey)
		}
	}
	p.seq++
	client := p.newClient(key)
	p.entries[key] = &pooledPeerHTTPClient{
		client:   client,
		lastUsed: p.seq,
	}
	p.mu.Unlock()

	if evicted != nil {
		evicted.CloseIdleConnections()
	}
	return client
}

func (p *peerHTTPClientPool) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.closed = true
	clients := make([]*http.Client, 0, len(p.entries))
	for key, entry := range p.entries {
		delete(p.entries, key)
		clients = append(clients, entry.client)
	}
	p.mu.Unlock()

	for _, client := range clients {
		client.CloseIdleConnections()
	}
}

func (a *App) peerHTTPClient(tlsFingerprint string, insecureSkipVerify bool) *http.Client {
	if a == nil || a.peerHTTPClients == nil {
		return newPeerHTTPClient(tlsFingerprint, insecureSkipVerify)
	}
	return a.peerHTTPClients.Get(tlsFingerprint, insecureSkipVerify)
}

func newPeerHTTPClient(tlsFingerprint string, insecureSkipVerify bool) *http.Client {
	key := normalizePeerHTTPClientKey(tlsFingerprint, insecureSkipVerify)
	transport := &http.Transport{}
	transport.IdleConnTimeout = peerHTTPIdleConnTimeout
	transport.MaxIdleConnsPerHost = peerHTTPMaxIdleConnsPerHost
	if key.tlsFingerprint != "" {
		fp := key.tlsFingerprint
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
	} else if key.insecureSkipVerify {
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

func peerEndpointURL(baseURL, method string) string {
	return fmt.Sprintf("%s/v%d/%s", strings.TrimRight(baseURL, "/"), domain.RPCProtocolVersion, strings.TrimPrefix(method, "/"))
}

func callPeerRPC[I, O any](ctx context.Context, hc *http.Client, baseURL, token, method string, in I) (O, int, error) {
	var zero O
	payload, err := json.Marshal(in)
	if err != nil {
		return zero, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, peerEndpointURL(baseURL, method), bytes.NewReader(payload))
	if err != nil {
		return zero, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return zero, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		msg := strings.TrimSpace(string(body))
		if msg == "" {
			msg = resp.Status
		}
		return zero, resp.StatusCode, fmt.Errorf("peer %s returned %d: %s", method, resp.StatusCode, msg)
	}
	var decoded peerRPCResponse[O]
	decoder := json.NewDecoder(resp.Body)
	decoder.UseNumber()
	if err := decoder.Decode(&decoded); err != nil {
		return zero, resp.StatusCode, fmt.Errorf("decode peer %s response: %w", method, err)
	}
	if decoded.Error != "" {
		return zero, resp.StatusCode, errors.New(decoded.Error)
	}
	return decoded.Value, resp.StatusCode, nil
}

type peerProbeAttempt struct {
	index int
	url   string
	info  PeerInfo
	err   error
}

func (a *App) probeCandidateURLs(
	ctx context.Context,
	candidates []string,
	token string,
	tlsFingerprint string,
	insecureSkipVerify bool,
) (string, PeerInfo, error) {
	if len(candidates) == 0 {
		return "", PeerInfo{}, fmt.Errorf("no candidate peer URLs configured")
	}
	probeCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	hc := a.peerHTTPClient(tlsFingerprint, insecureSkipVerify)

	results := make(chan peerProbeAttempt, len(candidates))
	var wg sync.WaitGroup
	for i, candidate := range candidates {
		wg.Add(1)
		go func(idx int, target string) {
			defer wg.Done()
			candidateCtx, candidateCancel := context.WithTimeout(probeCtx, peerProbeTimeoutForURL(target))
			defer candidateCancel()
			info, _, err := callPeerRPC[struct{}, PeerInfo](candidateCtx, hc, target, token, "PeerInfo", struct{}{})
			results <- peerProbeAttempt{index: idx, url: target, info: info, err: err}
		}(i, candidate)
	}
	go func() {
		wg.Wait()
		close(results)
	}()

	errs := make([]string, len(candidates))
	for attempt := range results {
		if attempt.err == nil {
			cancel()
			return attempt.url, attempt.info, nil
		}
		errs[attempt.index] = fmt.Sprintf("%s: %v", attempt.url, attempt.err)
	}
	filtered := make([]string, 0, len(errs))
	for _, msg := range errs {
		if msg != "" {
			filtered = append(filtered, msg)
		}
	}
	return "", PeerInfo{}, fmt.Errorf("all peer candidate URLs failed (%s)", strings.Join(filtered, "; "))
}

func orderedProbeURLs(link domain.PeerLink) []string {
	out := make([]string, 0, len(link.CandidateURLs)+1)
	if active := strings.TrimSpace(link.ActiveURL); active != "" {
		out = append(out, active)
	}
	for _, u := range link.CandidateURLs {
		trimmed := strings.TrimSpace(u)
		if trimmed == "" || slices.Contains(out, trimmed) {
			continue
		}
		out = append(out, trimmed)
	}
	return out
}

func (a *App) AddPeerLink(ctx context.Context, in domain.PeerLinkAddInput) (domain.PeerLink, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return domain.PeerLink{}, fmt.Errorf("peer name is required")
	}
	requestedScope := strings.TrimSpace(in.Scope)
	if requestedScope != "" && !config.ValidPairingScope(requestedScope) {
		return domain.PeerLink{}, fmt.Errorf("invalid peer scope %q (expected read-only, operate, or full-access)", requestedScope)
	}
	if in.IsSSH() {
		return a.addSSHPeerLink(ctx, name, requestedScope, in)
	}
	if strings.TrimSpace(in.SSHTarget) != "" || strings.TrimSpace(in.RemoteHome) != "" || strings.TrimSpace(in.BinaryURL) != "" {
		return domain.PeerLink{}, fmt.Errorf("sshTarget, remoteHome, and binaryUrl require ssh transport")
	}
	rawToken := strings.TrimSpace(in.Token)
	if rawToken == "" {
		return domain.PeerLink{}, fmt.Errorf("peer pairing token is required")
	}
	candidates, err := normalizeCandidateURLs(in.CandidateURLs)
	if err != nil {
		return domain.PeerLink{}, err
	}
	if a.secrets == nil {
		return domain.PeerLink{}, fmt.Errorf("secret store is unavailable")
	}

	now := time.Now().UTC()
	localEnvID := a.Config().EnvironmentID
	link := domain.PeerLink{
		Name:               name,
		Label:              name,
		Transport:          domain.PeerLinkTransportHTTP,
		CandidateURLs:      candidates,
		GrantedScope:       cmp.Or(requestedScope, config.PairingScopeOperate),
		TLSFingerprint:     strings.TrimSpace(in.TLSFingerprint),
		InsecureSkipVerify: in.InsecureSkipVerify,
		Status:             domain.PeerLinkStatusUnverified,
		LinkedAt:           now,
		UpdatedAt:          now,
	}

	if !in.SkipVerify {
		activeURL, info, probeErr := a.probeCandidateURLs(ctx, candidates, rawToken, link.TLSFingerprint, link.InsecureSkipVerify)
		if probeErr != nil {
			return domain.PeerLink{}, fmt.Errorf("verify peer %q: %w", name, probeErr)
		}
		if info.EnvironmentID != "" && info.EnvironmentID == localEnvID {
			return domain.PeerLink{}, fmt.Errorf("cannot link environment %q to itself", info.EnvironmentID)
		}
		link.EnvironmentID = info.EnvironmentID
		link.Label = cmp.Or(strings.TrimSpace(info.EnvironmentLabel), name)
		link.ActiveURL = activeURL
		if config.ValidPairingScope(strings.TrimSpace(info.GrantedScope)) {
			link.GrantedScope = strings.TrimSpace(info.GrantedScope)
		}
		link.RemoteTokenID = strings.TrimSpace(info.TokenID)
		link.Status = domain.PeerLinkStatusConnected
		link.LastProbedAt = &now
	}

	if link.EnvironmentID != "" {
		if existingByEnv, found, err := a.store.PeerLinks().GetByEnvironmentID(ctx, link.EnvironmentID); err != nil {
			return domain.PeerLink{}, err
		} else if found && existingByEnv.Name != name {
			return domain.PeerLink{}, fmt.Errorf("peer environment %q is already linked as %q", link.EnvironmentID, existingByEnv.Name)
		}
	}

	existingByName, hadExisting, err := a.store.PeerLinks().GetByName(ctx, name)
	if err != nil {
		return domain.PeerLink{}, err
	}

	secretRef, err := a.secrets.Put(ctx, rawToken)
	if err != nil {
		return domain.PeerLink{}, fmt.Errorf("store peer token: %w", err)
	}
	link.TokenSecretRef = secretRef

	if err := a.store.PeerLinks().Upsert(ctx, link); err != nil {
		_ = a.secrets.Delete(secretRef)
		return domain.PeerLink{}, err
	}
	if hadExisting {
		if existingByName.IsSSH() {
			a.sshTunnels.Invalidate(name)
		}
		if existingByName.TokenSecretRef != "" && existingByName.TokenSecretRef != secretRef {
			_ = a.secrets.Delete(existingByName.TokenSecretRef)
		}
	}
	return link, nil
}

func (a *App) addSSHPeerLink(ctx context.Context, name, requestedScope string, in domain.PeerLinkAddInput) (domain.PeerLink, error) {
	sshTarget := strings.TrimSpace(in.SSHTarget)
	if sshTarget == "" {
		return domain.PeerLink{}, fmt.Errorf("sshTarget is required for ssh peer link")
	}
	hasURL := slices.ContainsFunc(in.CandidateURLs, func(s string) bool { return strings.TrimSpace(s) != "" })
	if hasURL || strings.TrimSpace(in.Token) != "" || strings.TrimSpace(in.TLSFingerprint) != "" || in.InsecureSkipVerify {
		return domain.PeerLink{}, fmt.Errorf("ssh peer links cannot be combined with candidateUrls, token, tlsFingerprint, or insecureSkipVerify")
	}

	now := time.Now().UTC()
	localEnvID := a.Config().EnvironmentID
	link := domain.PeerLink{
		Name:         name,
		Label:        name,
		Transport:    domain.PeerLinkTransportSSH,
		SSHTarget:    sshTarget,
		RemoteHome:   strings.TrimSpace(in.RemoteHome),
		BinaryURL:    strings.TrimSpace(in.BinaryURL),
		ActiveURL:    "ssh://" + sshTarget,
		GrantedScope: cmp.Or(requestedScope, config.PairingScopeOperate),
		Status:       domain.PeerLinkStatusUnverified,
		LinkedAt:     now,
		UpdatedAt:    now,
	}

	a.sshTunnels.Invalidate(name)

	if !in.SkipVerify {
		info, probeErr := a.probeSSHPeerInfo(ctx, link)
		if probeErr != nil {
			a.sshTunnels.Invalidate(name)
			return domain.PeerLink{}, fmt.Errorf("verify peer %q: %w", name, probeErr)
		}
		if info.EnvironmentID != "" && info.EnvironmentID == localEnvID {
			a.sshTunnels.Invalidate(name)
			return domain.PeerLink{}, fmt.Errorf("cannot link environment %q to itself", info.EnvironmentID)
		}
		link.EnvironmentID = info.EnvironmentID
		link.Label = cmp.Or(strings.TrimSpace(info.EnvironmentLabel), name)
		link.Status = domain.PeerLinkStatusConnected
		link.LastProbedAt = &now
	}

	if link.EnvironmentID != "" {
		if existingByEnv, found, err := a.store.PeerLinks().GetByEnvironmentID(ctx, link.EnvironmentID); err != nil {
			a.sshTunnels.Invalidate(name)
			return domain.PeerLink{}, err
		} else if found && existingByEnv.Name != name {
			a.sshTunnels.Invalidate(name)
			return domain.PeerLink{}, fmt.Errorf("peer environment %q is already linked as %q", link.EnvironmentID, existingByEnv.Name)
		}
	}

	existingByName, hadExisting, err := a.store.PeerLinks().GetByName(ctx, name)
	if err != nil {
		a.sshTunnels.Invalidate(name)
		return domain.PeerLink{}, err
	}

	if err := a.store.PeerLinks().Upsert(ctx, link); err != nil {
		a.sshTunnels.Invalidate(name)
		return domain.PeerLink{}, err
	}
	if hadExisting && a.secrets != nil && existingByName.TokenSecretRef != "" {
		_ = a.secrets.Delete(existingByName.TokenSecretRef)
	}
	return link, nil
}

func (a *App) probeSSHPeerInfo(ctx context.Context, link domain.PeerLink) (PeerInfo, error) {
	hc := a.peerHTTPClient("", false)

	baseURL, token, release, err := a.sshTunnels.Acquire(ctx, link)
	if err != nil {
		return PeerInfo{}, err
	}
	defer release()
	probeCtx, cancel := context.WithTimeout(ctx, peerRemoteProbeTimeout)
	info, status, callErr := callPeerRPC[struct{}, PeerInfo](probeCtx, hc, baseURL, token, "PeerInfo", struct{}{})
	cancel()
	if callErr == nil {
		return info, nil
	}
	if status != 0 {
		return PeerInfo{}, callErr
	}

	a.sshTunnels.Invalidate(link.Name)
	baseURL, token, retryRelease, err := a.sshTunnels.Acquire(ctx, link)
	if err != nil {
		return PeerInfo{}, err
	}
	defer retryRelease()
	retryCtx, retryCancel := context.WithTimeout(ctx, peerRemoteProbeTimeout)
	defer retryCancel()
	info, _, retryErr := callPeerRPC[struct{}, PeerInfo](retryCtx, hc, baseURL, token, "PeerInfo", struct{}{})
	if retryErr != nil {
		return PeerInfo{}, retryErr
	}
	return info, nil
}

func (a *App) ListPeerLinks(ctx context.Context, probe bool) ([]domain.PeerLink, error) {
	links, err := a.store.PeerLinks().List(ctx)
	if err != nil {
		return nil, err
	}
	if !probe || len(links) == 0 {
		return links, nil
	}
	out := make([]domain.PeerLink, len(links))
	var wg sync.WaitGroup
	for i, link := range links {
		wg.Add(1)
		go func(idx int, item domain.PeerLink) {
			defer wg.Done()
			probed, probeErr := a.probeStoredPeerLink(ctx, item)
			if probeErr != nil {
				out[idx] = item
				return
			}
			out[idx] = probed
		}(i, link)
	}
	wg.Wait()
	return out, nil
}

func (a *App) ResolvePeerLink(ctx context.Context, identifier string) (domain.PeerLink, bool, error) {
	return a.store.PeerLinks().Resolve(ctx, identifier)
}

func (a *App) ProbePeerLink(ctx context.Context, identifier string) (domain.PeerLink, error) {
	link, found, err := a.store.PeerLinks().Resolve(ctx, identifier)
	if err != nil {
		return domain.PeerLink{}, err
	}
	if !found {
		return domain.PeerLink{}, fmt.Errorf("linked peer environment %q not found", identifier)
	}
	return a.probeStoredPeerLink(ctx, link)
}

func (a *App) probeStoredPeerLink(ctx context.Context, link domain.PeerLink) (domain.PeerLink, error) {
	if link.IsSSH() {
		return a.probeSSHPeerLink(ctx, link)
	}
	token, err := a.loadPeerToken(ctx, link)
	if err != nil {
		now := time.Now().UTC()
		_ = a.store.PeerLinks().UpdateProbeState(ctx, link.Name, "", "", "", "", "", domain.PeerLinkStatusUnreachable, now, err.Error())
		link.Status = domain.PeerLinkStatusUnreachable
		link.LastProbedAt = &now
		link.LastError = err.Error()
		link.UpdatedAt = now
		return link, nil
	}
	urls := orderedProbeURLs(link)
	now := time.Now().UTC()
	activeURL, info, probeErr := a.probeCandidateURLs(ctx, urls, token, link.TLSFingerprint, link.InsecureSkipVerify)
	if probeErr != nil && ctx.Err() == nil {
		if waitErr := waitWithContext(ctx, peerProbeRetryBackoff); waitErr == nil {
			now = time.Now().UTC()
			activeURL, info, probeErr = a.probeCandidateURLs(ctx, urls, token, link.TLSFingerprint, link.InsecureSkipVerify)
		}
	}
	if probeErr != nil {
		_ = a.store.PeerLinks().UpdateProbeState(ctx, link.Name, "", "", "", "", "", domain.PeerLinkStatusUnreachable, now, probeErr.Error())
		link.Status = domain.PeerLinkStatusUnreachable
		link.LastProbedAt = &now
		link.LastError = probeErr.Error()
		link.UpdatedAt = now
		return link, nil
	}
	grantedScope := link.GrantedScope
	if config.ValidPairingScope(strings.TrimSpace(info.GrantedScope)) {
		grantedScope = strings.TrimSpace(info.GrantedScope)
	}
	label := cmp.Or(strings.TrimSpace(info.EnvironmentLabel), link.Label, link.Name)
	remoteTokenID := cmp.Or(strings.TrimSpace(info.TokenID), link.RemoteTokenID)
	envID := cmp.Or(info.EnvironmentID, link.EnvironmentID)
	if err := a.store.PeerLinks().UpdateProbeState(
		ctx, link.Name, envID, label, activeURL, grantedScope, remoteTokenID,
		domain.PeerLinkStatusConnected, now, "",
	); err != nil {
		return domain.PeerLink{}, err
	}
	link.EnvironmentID = envID
	link.Label = label
	link.ActiveURL = activeURL
	link.GrantedScope = grantedScope
	link.RemoteTokenID = remoteTokenID
	link.Status = domain.PeerLinkStatusConnected
	link.LastProbedAt = &now
	link.LastError = ""
	link.UpdatedAt = now
	return link, nil
}

func (a *App) probeSSHPeerLink(ctx context.Context, link domain.PeerLink) (domain.PeerLink, error) {
	now := time.Now().UTC()
	info, probeErr := a.probeSSHPeerInfo(ctx, link)
	if probeErr != nil {
		_ = a.store.PeerLinks().UpdateProbeState(ctx, link.Name, "", "", "", "", "", domain.PeerLinkStatusUnreachable, now, probeErr.Error())
		link.Status = domain.PeerLinkStatusUnreachable
		link.LastProbedAt = &now
		link.LastError = probeErr.Error()
		link.UpdatedAt = now
		return link, nil
	}
	label := cmp.Or(strings.TrimSpace(info.EnvironmentLabel), link.Label, link.Name)
	envID := cmp.Or(info.EnvironmentID, link.EnvironmentID)
	activeURL := "ssh://" + strings.TrimSpace(link.SSHTarget)
	if err := a.store.PeerLinks().UpdateProbeState(
		ctx, link.Name, envID, label, activeURL, "", "",
		domain.PeerLinkStatusConnected, now, "",
	); err != nil {
		return domain.PeerLink{}, err
	}
	link.EnvironmentID = envID
	link.Label = label
	link.ActiveURL = activeURL
	link.Status = domain.PeerLinkStatusConnected
	link.LastProbedAt = &now
	link.LastError = ""
	link.UpdatedAt = now
	return link, nil
}

func (a *App) RemovePeerLink(ctx context.Context, identifier string) (domain.PeerLinkRemoveResult, error) {
	link, found, err := a.store.PeerLinks().Resolve(ctx, identifier)
	if err != nil {
		return domain.PeerLinkRemoveResult{}, err
	}
	if !found {
		return domain.PeerLinkRemoveResult{Removed: false}, nil
	}

	res := domain.PeerLinkRemoveResult{
		Removed:       true,
		EnvironmentID: link.EnvironmentID,
		Name:          link.Name,
	}

	if link.IsSSH() {
		a.sshTunnels.Invalidate(link.Name)
	} else {
		if token, tokenErr := a.loadPeerToken(ctx, link); tokenErr == nil && token != "" {
			revokeCtx, cancel := context.WithTimeout(ctx, peerRevokeTimeout)
			revoked, revokeErr := a.revokeRemotePeerToken(revokeCtx, link, token)
			cancel()
			res.RemoteRevoked = revoked
			if revokeErr != nil {
				res.RemoteRevokeError = revokeErr.Error()
			}
		} else if tokenErr != nil {
			res.RemoteRevokeError = tokenErr.Error()
		}

		if a.secrets != nil && link.TokenSecretRef != "" {
			if delErr := a.secrets.Delete(link.TokenSecretRef); delErr != nil {
				return domain.PeerLinkRemoveResult{}, fmt.Errorf("delete peer secret: %w", delErr)
			}
		}
	}
	if _, _, err := a.store.PeerLinks().Delete(ctx, link.Name); err != nil {
		return domain.PeerLinkRemoveResult{}, err
	}
	a.removeLegacyPeerFromConfig(link)
	return res, nil
}

func (a *App) removeLegacyPeerFromConfig(link domain.PeerLink) {
	peers := a.Config().Peers
	if len(peers) == 0 {
		return
	}
	hasMatch := false
	for key, peer := range peers {
		if key == link.Name || peer.Name == link.Name || (link.EnvironmentID != "" && peer.EnvironmentID == link.EnvironmentID) {
			hasMatch = true
			break
		}
	}
	if !hasMatch {
		return
	}
	_, _ = a.UpdateConfig(func(cfg *config.Config) error {
		for key, peer := range cfg.Peers {
			if key == link.Name || peer.Name == link.Name || (link.EnvironmentID != "" && peer.EnvironmentID == link.EnvironmentID) {
				delete(cfg.Peers, key)
			}
		}
		return nil
	})
}

func (a *App) revokeRemotePeerToken(ctx context.Context, link domain.PeerLink, token string) (bool, error) {
	hc := a.peerHTTPClient(link.TLSFingerprint, link.InsecureSkipVerify)

	var errs []string
	for _, target := range orderedProbeURLs(link) {
		revoked, status, err := callPeerRPC[struct{}, bool](ctx, hc, target, token, "RevokeCurrentPairingToken", struct{}{})
		if err == nil {
			return revoked, nil
		}
		if status == http.StatusUnauthorized {
			return false, fmt.Errorf("remote token already invalid or revoked")
		}
		errs = append(errs, fmt.Sprintf("%s: %v", target, err))
	}
	return false, fmt.Errorf("revoke remote token failed (%s)", strings.Join(errs, "; "))
}

func (a *App) loadPeerToken(ctx context.Context, link domain.PeerLink) (string, error) {
	if a.secrets == nil {
		return "", fmt.Errorf("secret store is unavailable")
	}
	token, ok, err := a.secrets.Get(ctx, link.TokenSecretRef)
	if err != nil {
		return "", fmt.Errorf("read peer token secret: %w", err)
	}
	if !ok || strings.TrimSpace(token) == "" {
		return "", fmt.Errorf("peer token secret for %q is missing", link.Name)
	}
	return strings.TrimSpace(token), nil
}

func (a *App) resolveReachablePeerURL(ctx context.Context, link domain.PeerLink, token string) (string, error) {
	urls := orderedProbeURLs(link)
	if len(urls) == 0 {
		return "", fmt.Errorf("peer %q has no candidate URLs", link.Name)
	}
	if len(urls) == 1 && link.ActiveURL != "" {
		return link.ActiveURL, nil
	}
	if link.ActiveURL != "" && link.Status == domain.PeerLinkStatusConnected {
		return link.ActiveURL, nil
	}
	activeURL, info, err := a.probeCandidateURLs(ctx, urls, token, link.TLSFingerprint, link.InsecureSkipVerify)
	now := time.Now().UTC()
	if err != nil {
		_ = a.store.PeerLinks().UpdateProbeState(ctx, link.Name, "", "", "", "", "", domain.PeerLinkStatusUnreachable, now, err.Error())
		return "", err
	}
	_ = a.store.PeerLinks().UpdateProbeState(
		ctx, link.Name, info.EnvironmentID, info.EnvironmentLabel, activeURL, info.GrantedScope, info.TokenID,
		domain.PeerLinkStatusConnected, now, "",
	)
	return activeURL, nil
}

func (a *App) ForwardMCPTool(ctx context.Context, req domain.PeerMCPCallInput) (domain.PeerMCPCallResult, error) {
	targetID := strings.TrimSpace(string(req.EnvironmentID))
	if targetID == "" {
		return domain.PeerMCPCallResult{}, fmt.Errorf("target environmentId is required")
	}
	link, found, err := a.store.PeerLinks().Resolve(ctx, targetID)
	if err != nil {
		return domain.PeerMCPCallResult{}, err
	}
	if !found {
		return domain.PeerMCPCallResult{}, fmt.Errorf("linked peer environment %q not found", targetID)
	}
	if link.IsSSH() {
		return a.forwardMCPToolSSH(ctx, link, req)
	}
	token, err := a.loadPeerToken(ctx, link)
	if err != nil {
		return domain.PeerMCPCallResult{}, err
	}
	hc := a.peerHTTPClient(link.TLSFingerprint, link.InsecureSkipVerify)

	primaryURL, err := a.resolveReachablePeerURL(ctx, link, token)
	if err != nil {
		return domain.PeerMCPCallResult{}, fmt.Errorf("connect to peer %q: %w", link.Name, err)
	}
	callInput := req
	callInput.EnvironmentID = ""

	res, status, callErr := callPeerRPC[domain.PeerMCPCallInput, domain.PeerMCPCallResult](ctx, hc, primaryURL, token, "PeerMCPCall", callInput)
	if callErr == nil {
		return res, nil
	}
	if status != 0 {
		return domain.PeerMCPCallResult{}, callErr
	}

	remaining := slices.DeleteFunc(orderedProbeURLs(link), func(u string) bool { return u == primaryURL })
	if len(remaining) == 0 {
		if ctx.Err() == nil && isTransientPeerTransportError(callErr) && (isDialTransportError(callErr) || isIdempotentPeerTool(req)) {
			delay := peerSingleURLBackoff
			for attempt := 1; attempt < singleURLPeerRetryMaxAttempts; attempt++ {
				if waitErr := waitWithContext(ctx, delay); waitErr != nil {
					return domain.PeerMCPCallResult{}, fmt.Errorf("forward MCP tool %q to peer %q: %w", req.ToolName, link.Name, waitErr)
				}
				delay = nextPeerRetryBackoff(delay, singleURLPeerRetryMaxBackoff)
				res, status, callErr = callPeerRPC[domain.PeerMCPCallInput, domain.PeerMCPCallResult](ctx, hc, primaryURL, token, "PeerMCPCall", callInput)
				if callErr == nil {
					return res, nil
				}
				if status != 0 {
					return domain.PeerMCPCallResult{}, callErr
				}
				if ctx.Err() != nil || !isTransientPeerTransportError(callErr) || (!isDialTransportError(callErr) && !isIdempotentPeerTool(req)) {
					break
				}
			}
		}
		if ctx.Err() == nil {
			now := time.Now().UTC()
			_ = a.store.PeerLinks().UpdateProbeState(ctx, link.Name, "", "", "", "", "", domain.PeerLinkStatusUnreachable, now, callErr.Error())
		}
		return domain.PeerMCPCallResult{}, fmt.Errorf("forward MCP tool %q to peer %q: %w", req.ToolName, link.Name, callErr)
	}
	if !isDialTransportError(callErr) && !isIdempotentPeerTool(req) {
		return domain.PeerMCPCallResult{}, callErr
	}
	fallbackURL, info, probeErr := a.probeCandidateURLs(ctx, remaining, token, link.TLSFingerprint, link.InsecureSkipVerify)
	now := time.Now().UTC()
	if probeErr != nil {
		_ = a.store.PeerLinks().UpdateProbeState(ctx, link.Name, "", "", "", "", "", domain.PeerLinkStatusUnreachable, now, probeErr.Error())
		return domain.PeerMCPCallResult{}, fmt.Errorf("forward MCP tool %q to peer %q: %w", req.ToolName, link.Name, probeErr)
	}
	_ = a.store.PeerLinks().UpdateProbeState(
		ctx, link.Name, info.EnvironmentID, info.EnvironmentLabel, fallbackURL, info.GrantedScope, info.TokenID,
		domain.PeerLinkStatusConnected, now, "",
	)
	res, _, retryErr := callPeerRPC[domain.PeerMCPCallInput, domain.PeerMCPCallResult](ctx, hc, fallbackURL, token, "PeerMCPCall", callInput)
	if retryErr != nil {
		return domain.PeerMCPCallResult{}, retryErr
	}
	return res, nil
}

func (a *App) forwardMCPToolSSH(ctx context.Context, link domain.PeerLink, req domain.PeerMCPCallInput) (domain.PeerMCPCallResult, error) {
	hc := a.peerHTTPClient("", false)

	baseURL, token, release, err := a.sshTunnels.Acquire(ctx, link)
	if err != nil {
		now := time.Now().UTC()
		_ = a.store.PeerLinks().UpdateProbeState(ctx, link.Name, "", "", "", "", "", domain.PeerLinkStatusUnreachable, now, err.Error())
		return domain.PeerMCPCallResult{}, fmt.Errorf("connect to peer %q: %w", link.Name, err)
	}
	defer release()
	callInput := req
	callInput.EnvironmentID = ""

	res, status, callErr := callPeerRPC[domain.PeerMCPCallInput, domain.PeerMCPCallResult](ctx, hc, baseURL, token, "PeerMCPCall", callInput)
	if callErr == nil {
		return res, nil
	}
	if status != 0 || ctx.Err() != nil || (!isDialTransportError(callErr) && !isIdempotentPeerTool(req)) {
		return domain.PeerMCPCallResult{}, callErr
	}

	a.sshTunnels.Invalidate(link.Name)
	baseURL, token, retryRelease, err := a.sshTunnels.Acquire(ctx, link)
	if err != nil {
		now := time.Now().UTC()
		_ = a.store.PeerLinks().UpdateProbeState(ctx, link.Name, "", "", "", "", "", domain.PeerLinkStatusUnreachable, now, err.Error())
		return domain.PeerMCPCallResult{}, fmt.Errorf("forward MCP tool %q to peer %q: %w", req.ToolName, link.Name, err)
	}
	defer retryRelease()
	res, _, retryErr := callPeerRPC[domain.PeerMCPCallInput, domain.PeerMCPCallResult](ctx, hc, baseURL, token, "PeerMCPCall", callInput)
	if retryErr != nil {
		now := time.Now().UTC()
		_ = a.store.PeerLinks().UpdateProbeState(ctx, link.Name, "", "", "", "", "", domain.PeerLinkStatusUnreachable, now, retryErr.Error())
		return domain.PeerMCPCallResult{}, retryErr
	}
	return res, nil
}

func (a *App) HandlePeerMCPCall(ctx context.Context, grantedScope string, in domain.PeerMCPCallInput) (domain.PeerMCPCallResult, error) {
	if a.tools == nil {
		return domain.PeerMCPCallResult{}, fmt.Errorf("MCP tool server is unavailable")
	}
	return a.tools.CallPeerForwarded(ctx, grantedScope, in)
}

func (a *App) ProxyPeerHTTP(ctx context.Context, identifier, subPath, requiredScope string, r *http.Request, w http.ResponseWriter) {
	link, found, err := a.store.PeerLinks().Resolve(ctx, identifier)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !found {
		http.Error(w, fmt.Sprintf("linked peer environment %q not found", identifier), http.StatusNotFound)
		return
	}
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if link.IsSSH() {
		if !config.PairingScopeAllows(link.GrantedScope, requiredScope) {
			http.Error(w, "insufficient SSH peer scope", http.StatusForbidden)
			return
		}
		a.proxySSHPeerHTTP(ctx, link, subPath, r, bodyBytes, w)
		return
	}
	token, err := a.loadPeerToken(ctx, link)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	hc := a.peerHTTPClient(link.TLSFingerprint, link.InsecureSkipVerify)

	targetURL, err := a.resolveReachablePeerURL(ctx, link, token)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	doProxy := func(baseURL string) (*http.Response, error) {
		endpoint := peerEndpointURL(baseURL, subPath)
		if r.URL.RawQuery != "" {
			endpoint += "?" + r.URL.RawQuery
		}
		upstreamReq, reqErr := http.NewRequestWithContext(ctx, r.Method, endpoint, bytes.NewReader(bodyBytes))
		if reqErr != nil {
			return nil, reqErr
		}
		upstreamReq.Header.Set("Authorization", "Bearer "+token)
		if ct := r.Header.Get("Content-Type"); ct != "" {
			upstreamReq.Header.Set("Content-Type", ct)
		}
		return hc.Do(upstreamReq)
	}

	resp, err := doProxy(targetURL)
	if err != nil {
		remaining := slices.DeleteFunc(orderedProbeURLs(link), func(u string) bool { return u == targetURL })
		if len(remaining) > 0 && (isDialTransportError(err) || domain.IsIdempotentPeerRead(subPath)) {
			fallbackURL, info, probeErr := a.probeCandidateURLs(ctx, remaining, token, link.TLSFingerprint, link.InsecureSkipVerify)
			if probeErr == nil {
				now := time.Now().UTC()
				_ = a.store.PeerLinks().UpdateProbeState(
					ctx, link.Name, info.EnvironmentID, info.EnvironmentLabel, fallbackURL, info.GrantedScope, info.TokenID,
					domain.PeerLinkStatusConnected, now, "",
				)
				resp, err = doProxy(fallbackURL)
			}
		} else if ctx.Err() == nil && isTransientPeerTransportError(err) && (isDialTransportError(err) || domain.IsIdempotentPeerRead(subPath)) {
			delay := peerSingleURLBackoff
			for attempt := 1; attempt < singleURLPeerRetryMaxAttempts; attempt++ {
				if waitErr := waitWithContext(ctx, delay); waitErr != nil {
					err = waitErr
					break
				}
				delay = nextPeerRetryBackoff(delay, singleURLPeerRetryMaxBackoff)
				resp, err = doProxy(targetURL)
				if err == nil {
					break
				}
				if ctx.Err() != nil || !isTransientPeerTransportError(err) || (!isDialTransportError(err) && !domain.IsIdempotentPeerRead(subPath)) {
					break
				}
			}
			if err != nil && ctx.Err() == nil {
				now := time.Now().UTC()
				_ = a.store.PeerLinks().UpdateProbeState(ctx, link.Name, "", "", "", "", "", domain.PeerLinkStatusUnreachable, now, err.Error())
			}
		} else if ctx.Err() == nil {
			now := time.Now().UTC()
			_ = a.store.PeerLinks().UpdateProbeState(ctx, link.Name, "", "", "", "", "", domain.PeerLinkStatusUnreachable, now, err.Error())
		}
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	writeProxiedResponse(ctx, w, resp)
}

func (a *App) proxySSHPeerHTTP(ctx context.Context, link domain.PeerLink, subPath string, r *http.Request, bodyBytes []byte, w http.ResponseWriter) {
	hc := a.peerHTTPClient("", false)

	doProxy := func(baseURL, token string) (*http.Response, error) {
		endpoint := peerEndpointURL(baseURL, subPath)
		if r.URL.RawQuery != "" {
			endpoint += "?" + r.URL.RawQuery
		}
		upstreamReq, reqErr := http.NewRequestWithContext(ctx, r.Method, endpoint, bytes.NewReader(bodyBytes))
		if reqErr != nil {
			return nil, reqErr
		}
		upstreamReq.Header.Set("Authorization", "Bearer "+token)
		if ct := r.Header.Get("Content-Type"); ct != "" {
			upstreamReq.Header.Set("Content-Type", ct)
		}
		return hc.Do(upstreamReq)
	}

	baseURL, token, release, err := a.sshTunnels.Acquire(ctx, link)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer release()
	resp, err := doProxy(baseURL, token)
	if err != nil && ctx.Err() == nil && (isDialTransportError(err) || domain.IsIdempotentPeerRead(subPath)) {
		a.sshTunnels.Invalidate(link.Name)
		if retryURL, retryToken, retryRelease, acqErr := a.sshTunnels.Acquire(ctx, link); acqErr == nil {
			defer retryRelease()
			resp, err = doProxy(retryURL, retryToken)
		}
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK && link.GrantedScope != config.PairingScopeFullAccess {
		switch subPath {
		case "PeerInfo":
			writeScopedPeerRPC(w, resp.Body, func(info PeerInfo) PeerInfo {
				info.GrantedScope = link.GrantedScope
				return info
			})
			return
		case "GetMCPServer":
			writeScopedPeerRPC(w, resp.Body, redactPeerMCPServer)
			return
		case "ListMCPServers":
			writeScopedPeerRPC(w, resp.Body, func(list domain.MCPServerListResult) domain.MCPServerListResult {
				for i, view := range list.Servers {
					list.Servers[i] = redactPeerMCPServer(view)
				}
				return list
			})
			return
		}
	}
	writeProxiedResponse(ctx, w, resp)
}

func redactPeerMCPServer(view domain.MCPServerView) domain.MCPServerView {
	view.Transport = domain.RedactMCPTransportLiterals(view.Transport)
	return view
}

func writeScopedPeerRPC[T any](w http.ResponseWriter, body io.Reader, restrict func(T) T) {
	var reply peerRPCResponse[T]
	if err := json.NewDecoder(body).Decode(&reply); err != nil {
		http.Error(w, "invalid SSH peer response", http.StatusBadGateway)
		return
	}
	reply.Value = restrict(reply.Value)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(reply)
}

func writeProxiedResponse(ctx context.Context, w http.ResponseWriter, resp *http.Response) {
	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	isNDJSON := strings.Contains(resp.Header.Get("Content-Type"), "ndjson")
	if isNDJSON {
		w.Header().Add("Trailer", PeerStreamErrorTrailer)
	}
	w.WriteHeader(resp.StatusCode)
	if flusher, ok := w.(http.Flusher); ok && isNDJSON {
		buf := make([]byte, 4096)
		wroteBytes := false
		endsWithNewline := true
		for {
			n, readErr := resp.Body.Read(buf)
			if n > 0 {
				wroteBytes = true
				endsWithNewline = buf[n-1] == '\n'
				_, _ = w.Write(buf[:n])
				flusher.Flush()
			}
			if readErr != nil {
				if ctx.Err() == nil && (!errors.Is(readErr, io.EOF) || (wroteBytes && !endsWithNewline)) {
					errMsg := readErr.Error()
					if errors.Is(readErr, io.EOF) {
						errMsg = "unexpected EOF on upstream NDJSON stream"
					}
					if wroteBytes && !endsWithNewline {
						_, _ = w.Write([]byte("\n"))
					}
					if line, marshalErr := json.Marshal(peerStreamDisconnectEvent{
						Type:  PeerStreamDisconnectedEventType,
						Error: errMsg,
					}); marshalErr == nil {
						_, _ = w.Write(append(line, '\n'))
						flusher.Flush()
					}
					w.Header().Set(PeerStreamErrorTrailer, errMsg)
				}
				break
			}
		}
		return
	}
	_, _ = io.Copy(w, resp.Body)
}
