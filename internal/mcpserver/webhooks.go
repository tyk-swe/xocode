package mcpserver

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	webhookTimeout = 10 * time.Second
)

func ValidateWebhookURL(ctx context.Context, rawURL string, allowLocal bool) (*url.URL, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, fmt.Errorf("invalid webhook URL %q", rawURL)
	}
	if parsed.User != nil {
		return nil, fmt.Errorf("webhook URL must not contain userinfo")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if !allowLocal && scheme != "https" {
		return nil, fmt.Errorf("webhook URL must use https (got %q)", parsed.Scheme)
	}
	if allowLocal && scheme != "https" && scheme != "http" {
		return nil, fmt.Errorf("webhook URL must use http or https (got %q)", parsed.Scheme)
	}
	host := parsed.Hostname()
	if host == "" {
		return nil, fmt.Errorf("webhook URL missing host")
	}
	if allowLocal {
		return parsed, nil
	}
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return nil, fmt.Errorf("webhook URL host %q is a loopback address", host)
	}
	if ip := net.ParseIP(host); ip != nil {
		if isDisallowedWebhookIP(ip) {
			return nil, fmt.Errorf("webhook URL IP %s is not allowed", ip.String())
		}
		return parsed, nil
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupIPAddr(lookupCtx, host)
	if err != nil {
		return nil, fmt.Errorf("resolve webhook host %q: %w", host, err)
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("webhook host %q resolved to no IP addresses", host)
	}
	for _, addr := range addrs {
		if isDisallowedWebhookIP(addr.IP) {
			return nil, fmt.Errorf("webhook host %q resolved to disallowed IP %s", host, addr.IP.String())
		}
	}
	return parsed, nil
}

func isDisallowedWebhookIP(ip net.IP) bool {
	return ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsUnspecified()
}

func newWebhookHTTPClient(allowLocal bool) *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if allowLocal {
				return dialer.DialContext(ctx, network, addr)
			}
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if ip := net.ParseIP(host); ip != nil {
				if isDisallowedWebhookIP(ip) {
					return nil, fmt.Errorf("webhook IP %s is not allowed", ip.String())
				}
				return dialer.DialContext(ctx, network, addr)
			}
			addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			for _, ipAddr := range addrs {
				if isDisallowedWebhookIP(ipAddr.IP) {
					return nil, fmt.Errorf("webhook host %q resolved to disallowed IP %s", host, ipAddr.IP.String())
				}
			}
			if len(addrs) == 0 {
				return nil, fmt.Errorf("webhook host %q resolved to no addresses", host)
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(addrs[0].IP.String(), port))
		},
	}
	return &http.Client{
		Timeout:   webhookTimeout,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func SignWebhookPayload(secret string, timestamp int64, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(timestamp, 10)))
	mac.Write([]byte("."))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func deliverWebhookEvent(ctx context.Context, client *http.Client, targetURL, secret, subID string, ev MilestoneEvent) error {
	body, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	ts := time.Now().UTC().Unix()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Xocode-Event-Id", ev.ID)
	req.Header.Set("X-Xocode-Event-Sequence", strconv.FormatInt(ev.Sequence, 10))
	req.Header.Set("X-Xocode-Subscription-Id", subID)
	req.Header.Set("X-Xocode-Timestamp", strconv.FormatInt(ts, 10))
	if secret != "" {
		req.Header.Set("X-Xocode-Signature-256", SignWebhookPayload(secret, ts, body))
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("webhook returned HTTP %d", resp.StatusCode)
	}
	return nil
}
