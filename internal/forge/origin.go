package forge

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var (
	ErrInvalidOrigin = errors.New("untrusted or invalid forge origin")
	cgnatPrefix      = netip.MustParsePrefix("100.64.0.0/10")
)

type trustedOriginKey struct{}

type ipLookupFunc func(ctx context.Context, network, host string) ([]netip.Addr, error)

func withTrustedOrigin(ctx context.Context, origin string) context.Context {
	if origin == "" {
		return ctx
	}
	return context.WithValue(ctx, trustedOriginKey{}, origin)
}

func trustedOriginFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	origin, _ := ctx.Value(trustedOriginKey{}).(string)
	return origin
}

func ConfiguredForgeOrigins(getenv func(string) string) []string {
	if getenv == nil {
		return nil
	}
	raws := []string{
		getenv("GH_HOST"),
		getenv("GITLAB_HOST"),
		getenv("GITEA_CLI_HOST"),
		getenv("GITEA_INSTANCE_URL"),
	}
	var origins []string
	seen := map[string]struct{}{}
	for _, raw := range raws {
		origin, err := normalizeConfiguredOrigin(raw)
		if err != nil {
			continue
		}
		if _, ok := seen[origin]; ok {
			continue
		}
		seen[origin] = struct{}{}
		origins = append(origins, origin)
	}
	return origins
}

func normalizeConfiguredOrigin(raw string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return "", fmt.Errorf("%w: empty origin", ErrInvalidOrigin)
	}
	candidate := trimmed
	if !strings.Contains(candidate, "://") {
		candidate = "https://" + candidate
	}
	u, err := parseWebURL(candidate)
	if err != nil {
		return "", err
	}
	if u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%w: configured origin %q must not include path, query, or fragment", ErrInvalidOrigin, raw)
	}
	return canonicalOrigin(u), nil
}

func parseWebURL(rawURL string) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	u, err := url.Parse(trimmed)
	if err != nil || u.Opaque != "" {
		return nil, fmt.Errorf("%w: invalid URL %q", ErrInvalidOrigin, rawURL)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return nil, fmt.Errorf("%w: unsupported URL scheme %q in %q", ErrInvalidOrigin, u.Scheme, rawURL)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: URL %q must not include userinfo", ErrInvalidOrigin, rawURL)
	}
	if err := validateHost(u.Host); err != nil {
		return nil, fmt.Errorf("%w: invalid host in %q: %v", ErrInvalidOrigin, rawURL, err)
	}
	normalized := *u
	normalized.Scheme = scheme
	return &normalized, nil
}

func validateHost(host string) error {
	if host == "" {
		return errors.New("empty host")
	}
	if strings.ContainsAny(host, " \t\r\n\x00/\\@?#") {
		return errors.New("host contains forbidden characters")
	}
	u := &url.URL{Scheme: "https", Host: host}
	hostname := u.Hostname()
	if hostname == "" {
		return errors.New("empty hostname")
	}
	if host != hostname && host != "["+hostname+"]" {
		splitHost, portStr, err := net.SplitHostPort(host)
		if err != nil || splitHost != hostname || portStr == "" {
			return errors.New("malformed host or port")
		}
		for i := range len(portStr) {
			if portStr[i] < '0' || portStr[i] > '9' {
				return errors.New("non-numeric port")
			}
		}
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			return errors.New("port out of range")
		}
	}
	if addr, err := netip.ParseAddr(hostname); err == nil {
		if addr.Zone() != "" {
			return errors.New("IPv6 zone identifier is not allowed")
		}
		return nil
	}
	return validateDNSName(hostname)
}

func validateDNSName(name string) error {
	if len(name) == 0 || len(name) > 253 {
		return errors.New("invalid hostname length")
	}
	for label := range strings.SplitSeq(name, ".") {
		if len(label) == 0 || len(label) > 63 {
			return errors.New("invalid hostname label")
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return errors.New("hostname label cannot start or end with hyphen")
		}
		for i := range len(label) {
			c := label[i]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-') {
				return errors.New("hostname contains invalid characters")
			}
		}
	}
	return nil
}

func canonicalHostPort(u *url.URL) string {
	scheme := strings.ToLower(u.Scheme)
	hostname := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return net.JoinHostPort(hostname, port)
}

func canonicalOrigin(u *url.URL) string {
	scheme := strings.ToLower(u.Scheme)
	hostname := strings.ToLower(u.Hostname())
	port := u.Port()
	isDefaultPort := (scheme == "https" && port == "443") || (scheme == "http" && port == "80")
	if port == "" || isDefaultPort {
		if strings.Contains(hostname, ":") {
			return scheme + "://[" + hostname + "]"
		}
		return scheme + "://" + hostname
	}
	return scheme + "://" + net.JoinHostPort(hostname, port)
}

func normalizeOrigin(raw string) (string, error) {
	u, err := parseWebURL(raw)
	if err != nil {
		return "", err
	}
	return canonicalOrigin(u), nil
}

func isPublicAddr(addr netip.Addr) bool {
	unmapped := addr.Unmap()
	if !unmapped.IsValid() {
		return false
	}
	if unmapped.IsLoopback() || unmapped.IsPrivate() || unmapped.IsLinkLocalUnicast() ||
		unmapped.IsLinkLocalMulticast() || unmapped.IsMulticast() || unmapped.IsUnspecified() {
		return false
	}
	if !unmapped.IsGlobalUnicast() || cgnatPrefix.Contains(unmapped) {
		return false
	}
	return true
}

func isLocalhostName(hostname string) bool {
	h := strings.ToLower(hostname)
	return h == "localhost" || strings.HasSuffix(h, ".localhost")
}

func validatePublicHost(ctx context.Context, hostname string, lookup ipLookupFunc) error {
	if isLocalhostName(hostname) {
		return fmt.Errorf("%w: refusing untrusted localhost host %q", ErrInvalidOrigin, hostname)
	}
	if addr, err := netip.ParseAddr(hostname); err == nil {
		if !isPublicAddr(addr) {
			return fmt.Errorf("%w: refusing untrusted non-public host %q", ErrInvalidOrigin, hostname)
		}
		return nil
	}
	if lookup == nil {
		return nil
	}
	lookupCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	addrs, err := lookup(lookupCtx, "ip", hostname)
	if err != nil {
		return nil
	}
	for _, addr := range addrs {
		if !isPublicAddr(addr) {
			return fmt.Errorf("%w: host %q resolved to non-public address %s", ErrInvalidOrigin, hostname, addr.Unmap())
		}
	}
	return nil
}

func validatePublicControl(_ string, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("%w: invalid resolved address %q: %v", ErrInvalidOrigin, address, err)
	}
	if !isPublicAddr(ap.Addr()) {
		return fmt.Errorf("%w: refusing connection to non-public address %s", ErrInvalidOrigin, ap.Addr().Unmap())
	}
	return nil
}

func isOriginInSet(origin string, set map[string]struct{}) bool {
	_, ok := set[origin]
	return ok
}

func originDialAddr(origin string) (string, bool) {
	u, err := parseWebURL(origin)
	if err != nil {
		return "", false
	}
	return canonicalHostPort(u), true
}

func normalizeDialAddr(addr string) (string, bool) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", false
	}
	return net.JoinHostPort(strings.ToLower(host), port), true
}

func isDialAddressTrusted(ctx context.Context, addr string, staticDialAddrs map[string]struct{}) bool {
	normalized, ok := normalizeDialAddr(addr)
	if !ok {
		return false
	}
	if _, trusted := staticDialAddrs[normalized]; trusted {
		return true
	}
	if ctxOrigin := trustedOriginFromContext(ctx); ctxOrigin != "" {
		if dialAddr, ok := originDialAddr(ctxOrigin); ok && dialAddr == normalized {
			return true
		}
	}
	return false
}

func NewHTTPClient(trustedOrigins ...string) *http.Client {
	staticOrigins := map[string]struct{}{}
	staticDialAddrs := map[string]struct{}{}
	for _, raw := range trustedOrigins {
		origin, err := normalizeConfiguredOrigin(raw)
		if err != nil {
			continue
		}
		staticOrigins[origin] = struct{}{}
		if dialAddr, ok := originDialAddr(origin); ok {
			staticDialAddrs[dialAddr] = struct{}{}
		}
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialer := &net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}
		if !isDialAddressTrusted(ctx, addr, staticDialAddrs) {
			dialer.Control = validatePublicControl
		}
		return dialer.DialContext(ctx, network, addr)
	}

	return &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			prev := via[len(via)-1]
			targetURL, err := parseWebURL(req.URL.String())
			if err != nil {
				return fmt.Errorf("%w: invalid redirect target: %v", ErrInvalidOrigin, err)
			}
			if strings.EqualFold(prev.URL.Scheme, "https") && !strings.EqualFold(targetURL.Scheme, "https") {
				return fmt.Errorf("%w: refusing redirect downgrade from https to %s", ErrInvalidOrigin, targetURL.Scheme)
			}
			if canonicalHostPort(prev.URL) != canonicalHostPort(targetURL) {
				return fmt.Errorf("%w: refusing cross-host redirect from %s to %s", ErrInvalidOrigin, prev.URL.Host, targetURL.Host)
			}
			req.Header.Del("Authorization")
			targetOrigin := canonicalOrigin(targetURL)
			ctxTrusted := trustedOriginFromContext(req.Context())
			trusted := isOriginInSet(targetOrigin, staticOrigins) || (ctxTrusted != "" && ctxTrusted == targetOrigin)
			if !trusted {
				if targetURL.Scheme != "https" {
					return fmt.Errorf("%w: refusing redirect to non-HTTPS origin %q", ErrInvalidOrigin, targetOrigin)
				}
				if err := validatePublicHost(req.Context(), targetURL.Hostname(), nil); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

func looksLikeURL(raw string) bool {
	if strings.Contains(raw, "://") {
		return true
	}
	scheme, _, ok := strings.Cut(raw, ":")
	if !ok || scheme == "" {
		return false
	}
	for i := range len(scheme) {
		c := scheme[i]
		if i == 0 && !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return false
		}
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}
