package export

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	MaxImportBytes     = 16 << 20
	DefaultHTTPTimeout = 15 * time.Second
	maxHTTPRedirects   = 5
)

type LoadOptions struct {
	MaxBytes             int64
	Timeout              time.Duration
	Stdin                io.Reader
	AllowPrivateNetworks bool
	HTTPClient           *http.Client
}

func LoadSource(ctx context.Context, source string, opts LoadOptions) ([]byte, error) {
	trimmed := strings.TrimSpace(source)
	if trimmed == "" {
		return nil, errors.New("import source path or URL is required")
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = MaxImportBytes
	}
	if trimmed == "-" {
		reader := opts.Stdin
		if reader == nil {
			reader = os.Stdin
		}
		return readBounded(reader, maxBytes, "stdin")
	}
	if strings.Contains(trimmed, "://") {
		return fetchURL(ctx, trimmed, maxBytes, opts)
	}
	f, err := os.Open(trimmed)
	if err != nil {
		return nil, fmt.Errorf("open import file %q: %w", trimmed, err)
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil && info.Size() > maxBytes {
		return nil, fmt.Errorf("import file %q exceeds %d byte limit", trimmed, maxBytes)
	}
	return readBounded(f, maxBytes, trimmed)
}

func fetchURL(ctx context.Context, rawURL string, maxBytes int64, opts LoadOptions) ([]byte, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid import URL %q: %w", rawURL, err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("unsupported URL scheme %q (only http and https are allowed)", parsed.Scheme)
	}
	if strings.TrimSpace(parsed.Host) == "" {
		return nil, fmt.Errorf("import URL %q is missing host", rawURL)
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultHTTPTimeout
	}
	if ctx == nil {
		ctx = context.Background()
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client := opts.HTTPClient
	if client == nil {
		client = newSafeHTTPClient(timeout, opts.AllowPrivateNetworks)
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("create import HTTP request: %w", err)
	}
	req.Header.Set("Accept", "application/json, application/x-ndjson, text/plain;q=0.8")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch import URL %q: %w", rawURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("fetch import URL %q: unexpected HTTP status %s", rawURL, resp.Status)
	}
	if err := validateContentType(resp.Header.Get("Content-Type")); err != nil {
		return nil, fmt.Errorf("fetch import URL %q: %w", rawURL, err)
	}
	if resp.ContentLength > maxBytes {
		return nil, fmt.Errorf("fetch import URL %q: payload size %d exceeds %d byte limit", rawURL, resp.ContentLength, maxBytes)
	}
	return readBounded(resp.Body, maxBytes, rawURL)
}

func validateContentType(header string) error {
	if strings.TrimSpace(header) == "" {
		return nil
	}
	mediaType, _, err := mime.ParseMediaType(header)
	if err != nil {
		return fmt.Errorf("invalid Content-Type %q", header)
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	switch mediaType {
	case "application/json", "application/x-ndjson", "application/ndjson", "application/jsonl", "text/plain", "application/octet-stream":
		return nil
	}
	if strings.HasSuffix(mediaType, "+json") {
		return nil
	}
	return fmt.Errorf("unsupported Content-Type %q (expected JSON or plain text transcript)", mediaType)
}

func newSafeHTTPClient(timeout time.Duration, allowPrivate bool) *http.Client {
	dialer := &net.Dialer{Timeout: timeout}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("no IP addresses resolved for %q", host)
			}
			for _, ip := range ips {
				if !allowPrivate && isDisallowedIP(ip) {
					return nil, fmt.Errorf("refusing connection to private or local address %s (%s)", host, ip)
				}
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].String(), port))
		},
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxHTTPRedirects {
				return fmt.Errorf("stopped after %d redirects", maxHTTPRedirects)
			}
			scheme := strings.ToLower(req.URL.Scheme)
			if scheme != "http" && scheme != "https" {
				return fmt.Errorf("refusing redirect to unsupported scheme %q", req.URL.Scheme)
			}
			return nil
		},
	}
}

func isDisallowedIP(ip netip.Addr) bool {
	addr := ip.Unmap()
	return addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified()
}

func readBounded(r io.Reader, maxBytes int64, label string) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", label, err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("import payload from %s exceeds %d byte limit", label, maxBytes)
	}
	return data, nil
}
